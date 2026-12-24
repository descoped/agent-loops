package gcs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/lifecycle"
	"google.golang.org/api/option"
)

type fakeGCSObject struct {
	data        []byte
	generation  int64
	contentType string
}

type fakeGCSServer struct {
	mu           sync.Mutex
	bucket       string
	objects      map[string]fakeGCSObject
	nextGen      int64
	failNextPut  int
	killSwitchRC int // optional forced status code on control/KILLSWITCH GET
}

func newFakeGCSServer(t *testing.T, bucket string) (*fakeGCSServer, *storage.Client) {
	t.Helper()
	s := &fakeGCSServer{
		bucket:  bucket,
		objects: map[string]fakeGCSObject{},
		nextGen: 100,
	}
	srv := httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(srv.Close)

	client, err := storage.NewClient(
		context.Background(),
		option.WithEndpoint(srv.URL+"/storage/v1/"),
		option.WithoutAuthentication(),
		option.WithHTTPClient(srv.Client()),
	)
	if err != nil {
		t.Fatalf("storage.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return s, client
}

func (s *fakeGCSServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// Upload: POST /upload/storage/v1/b/{bucket}/o?uploadType=multipart&ifGenerationMatch=...
	uploadPrefix := "/upload/storage/v1/b/" + s.bucket + "/o"
	if r.Method == http.MethodPost && r.URL.Path == uploadPrefix {
		s.handleUpload(w, r)
		return
	}

	// Bucket metadata: GET /storage/v1/b/{bucket}
	if r.Method == http.MethodGet && r.URL.Path == "/storage/v1/b/"+s.bucket {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"kind":"storage#bucket","id":%q,"name":%q}`, s.bucket, s.bucket)
		return
	}

	// List: GET /storage/v1/b/{bucket}/o?prefix=...
	listPrefix := "/storage/v1/b/" + s.bucket + "/o"
	if r.Method == http.MethodGet && r.URL.Path == listPrefix {
		s.handleList(w, r)
		return
	}

	// Download (JSON API alt=media or XML API /{bucket}/{object}):
	// cloud.google.com/go/storage NewReader uses GET /{bucket}/{object} or /download/storage/v1/b/{bucket}/o/{object}?alt=media
	var objName string
	switch {
	case strings.HasPrefix(r.URL.Path, "/storage/v1/b/"+s.bucket+"/o/"):
		objName = strings.TrimPrefix(r.URL.Path, "/storage/v1/b/"+s.bucket+"/o/")
	case strings.HasPrefix(r.URL.Path, "/download/storage/v1/b/"+s.bucket+"/o/"):
		objName = strings.TrimPrefix(r.URL.Path, "/download/storage/v1/b/"+s.bucket+"/o/")
	case strings.HasPrefix(r.URL.Path, "/"+s.bucket+"/"):
		objName = strings.TrimPrefix(r.URL.Path, "/"+s.bucket+"/")
	default:
		http.Error(w, `{"error":{"code":404,"message":"bucket not found"}}`, http.StatusNotFound)
		return
	}
	if unescaped, err := url.PathUnescape(objName); err == nil {
		objName = unescaped
	}

	if r.Method == http.MethodGet {
		s.handleGet(w, objName)
		return
	}
	http.Error(w, "unsupported", http.StatusMethodNotAllowed)
}

func (s *fakeGCSServer) handleUpload(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.failNextPut > 0 {
		s.failNextPut--
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":500,"message":"transient upload error"}}`))
		return
	}

	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var name, contentType string
	var payload []byte
	if strings.HasPrefix(mediaType, "multipart/") {
		mr := multipart.NewReader(r.Body, params["boundary"])
		p1, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var meta struct {
			Name        string `json:"name"`
			ContentType string `json:"contentType"`
		}
		if err := json.NewDecoder(p1).Decode(&meta); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		name, contentType = meta.Name, meta.ContentType
		p2, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		payload, err = io.ReadAll(p2)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	} else {
		name = r.URL.Query().Get("name")
		contentType = mediaType
		payload, _ = io.ReadAll(r.Body)
	}

	existing, exists := s.objects[name]
	if rawMatch := r.URL.Query().Get("ifGenerationMatch"); rawMatch != "" {
		wantGen, err := strconv.ParseInt(rawMatch, 10, 64)
		if err != nil {
			http.Error(w, "bad ifGenerationMatch", http.StatusBadRequest)
			return
		}
		var curGen int64
		if exists {
			curGen = existing.generation
		}
		if curGen != wantGen {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = w.Write([]byte(`{"error":{"code":412,"message":"At least one of the pre-conditions you specified did not hold."}}`))
			return
		}
	}

	s.nextGen++
	gen := s.nextGen
	s.objects[name] = fakeGCSObject{data: bytes.Clone(payload), generation: gen, contentType: contentType}

	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc32.Checksum(payload, crc32.MakeTable(crc32.Castagnoli)))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"bucket":      s.bucket,
		"name":        name,
		"generation":  strconv.FormatInt(gen, 10),
		"size":        strconv.Itoa(len(payload)),
		"contentType": contentType,
		"crc32c":      base64.StdEncoding.EncodeToString(crcBuf[:]),
	})
}

func (s *fakeGCSServer) handleGet(w http.ResponseWriter, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if strings.HasSuffix(name, "control/KILLSWITCH") && s.killSwitchRC != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s.killSwitchRC)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"forced status"}}`, s.killSwitchRC)
		return
	}

	obj, ok := s.objects[name]
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"No such object"}}`))
		return
	}
	w.Header().Set("Content-Type", obj.contentType)
	w.Header().Set("X-Goog-Generation", strconv.FormatInt(obj.generation, 10))
	w.Header().Set("X-Goog-Metageneration", "1")
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(obj.data)
}

func (s *fakeGCSServer) handleList(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	prefix := r.URL.Query().Get("prefix")
	var names []string
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			names = append(names, k)
		}
	}
	slices.Sort(names)

	items := make([]map[string]any, 0, len(names))
	for _, name := range names {
		obj := s.objects[name]
		items = append(items, map[string]any{
			"bucket":      s.bucket,
			"name":        name,
			"generation":  strconv.FormatInt(obj.generation, 10),
			"size":        strconv.Itoa(len(obj.data)),
			"contentType": obj.contentType,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
}

func TestStateStoreCASClaimAndValidation(t *testing.T) {
	_, client := newFakeGCSServer(t, "test-bucket")

	if _, err := NewStateStore(nil, "test-bucket"); err == nil {
		t.Fatal("expected error for nil client")
	}
	if _, err := NewStateStore(client, "   "); err == nil {
		t.Fatal("expected error for empty bucket")
	}
	if _, err := NewStateStore(client, "test-bucket", WithPrefix("../bad")); err == nil {
		t.Fatal("expected error for invalid prefix")
	}

	st, err := NewStateStore(client, "test-bucket", WithPrefix("prod"), WithMaxDocumentBytes(1024))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	ctx := context.Background()
	if _, err := st.Load(ctx, "missing"); !errors.Is(err, agentloops.ErrNotFound) {
		t.Fatalf("Load missing = %v, want ErrNotFound", err)
	}

	// Create + duplicate create conflict + Load + CAS update + stale conflict.
	v1, err := st.Save(ctx, agentloops.Document{Key: "runs/r1", Content: []byte(`{"step":1}`)})
	if err != nil || v1 == "" {
		t.Fatalf("Save create: v1=%q err=%v", v1, err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "runs/r1", Content: []byte(`{"step":0}`)}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("duplicate create = %v, want ErrVersionConflict", err)
	}

	doc, err := st.Load(ctx, "runs/r1")
	if err != nil || string(doc.Content) != `{"step":1}` || doc.Version != v1 {
		t.Fatalf("Load after create: doc=%+v err=%v", doc, err)
	}

	v2, err := st.Save(ctx, agentloops.Document{Key: "runs/r1", Content: []byte(`{"step":2}`), Version: v1})
	if err != nil || v2 == "" || v2 == v1 {
		t.Fatalf("CAS update: v2=%q v1=%q err=%v", v2, v1, err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "runs/r1", Content: []byte(`{"step":3}`), Version: v1}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("stale CAS update = %v, want ErrVersionConflict", err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "runs/r1", Content: []byte(`{}`), Version: "not-a-gen"}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("invalid generation version = %v, want ErrVersionConflict", err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "runs/big", Content: make([]byte, 2048)}); err == nil {
		t.Fatal("expected error when document exceeds maxDocBytes")
	}

	// Concurrent ClaimRun: 8 racers -> strictly 1 winner, 7 ErrClaimed.
	const racers = 8
	var wins, claimed atomic.Int32
	var wg sync.WaitGroup
	errCh := make(chan error, racers)
	for i := range racers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, cerr := lifecycle.ClaimRun(ctx, st, "daily-job", fmt.Sprintf("run-%d", id), 5*time.Minute, nil)
			switch {
			case cerr == nil:
				wins.Add(1)
			case errors.Is(cerr, lifecycle.ErrClaimed):
				claimed.Add(1)
			default:
				errCh <- cerr
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for cerr := range errCh {
		t.Fatalf("unexpected ClaimRun error: %v", cerr)
	}
	if wins.Load() != 1 || claimed.Load() != racers-1 {
		t.Fatalf("ClaimRun race: wins=%d claimed=%d, want 1 and %d", wins.Load(), claimed.Load(), racers-1)
	}
}

func TestKillSwitchFailClosedSemantics(t *testing.T) {
	srv, client := newFakeGCSServer(t, "test-bucket")
	ks, err := NewKillSwitch(client, "test-bucket", "", WithPrefix("prod"))
	if err != nil {
		t.Fatalf("NewKillSwitch: %v", err)
	}
	ctx := context.Background()

	// Absent sentinel (ErrObjectNotExist) -> running.
	st, err := ks.Check(ctx)
	if err != nil || st.Halted {
		t.Fatalf("absent kill switch = (%+v, %v), want Halted=false", st, err)
	}

	// Present sentinel -> halted with reason.
	srv.mu.Lock()
	srv.objects["prod/control/KILLSWITCH"] = fakeGCSObject{data: []byte("  paused for incident  \n"), generation: 1, contentType: "text/plain"}
	srv.mu.Unlock()
	st, err = ks.Check(ctx)
	if err != nil || !st.Halted || st.Reason != "paused for incident" {
		t.Fatalf("present kill switch = (%+v, %v), want Halted=true Reason=%q", st, err, "paused for incident")
	}

	// 403 Forbidden -> fail closed as halted with error.
	srv.mu.Lock()
	srv.killSwitchRC = http.StatusForbidden
	srv.mu.Unlock()
	st, err = ks.Check(ctx)
	if err == nil || !st.Halted {
		t.Fatalf("403 kill switch = (%+v, %v), want Halted=true with error", st, err)
	}

	// 500 Internal Server Error -> fail closed as halted with error.
	srv.mu.Lock()
	srv.killSwitchRC = http.StatusInternalServerError
	srv.mu.Unlock()
	st, err = ks.Check(ctx)
	if err == nil || !st.Halted {
		t.Fatalf("500 kill switch = (%+v, %v), want Halted=true with error", st, err)
	}

	// Missing or misnamed bucket -> fail closed as halted with error (never report running).
	badKS, err := NewKillSwitch(client, "nonexistent-bucket", "", WithPrefix("prod"))
	if err != nil {
		t.Fatalf("NewKillSwitch(nonexistent-bucket): %v", err)
	}
	st, err = badKS.Check(ctx)
	if err == nil || !st.Halted {
		t.Fatalf("missing-bucket kill switch = (%+v, %v), want Halted=true with error", st, err)
	}
}

func TestFactStoreAndTraceSink(t *testing.T) {
	srv, client := newFakeGCSServer(t, "test-bucket")
	fixedTime := time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)
	ctx := context.Background()

	fs, err := NewFactStore(client, "test-bucket", WithPrefix("prod"), WithClock(func() time.Time { return fixedTime }))
	if err != nil {
		t.Fatalf("NewFactStore: %v", err)
	}
	if err := fs.Append(ctx,
		agentloops.Fact{ID: "f-1", Subject: "repo-a", Predicate: "status", Object: "green", Source: "ci", ObservedAt: fixedTime},
		agentloops.Fact{ID: "f-2", Subject: "repo-b", Predicate: "status", Object: "red", Source: "ci", ObservedAt: fixedTime},
	); err != nil {
		t.Fatalf("Append(1): %v", err)
	}
	if err := fs.Append(ctx,
		agentloops.Fact{ID: "f-3", Subject: "repo-a", Predicate: "deps", Object: "ok", Source: "renovate", ObservedAt: fixedTime.Add(time.Second)},
	); err != nil {
		t.Fatalf("Append(2): %v", err)
	}

	// A fact that Query could not read back is refused.
	if err := fs.Append(ctx, agentloops.Fact{ID: "big", Object: strings.Repeat("x", 4<<20)}); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("Append of an oversized fact: err=%v, want a refusal", err)
	}
	got, err := fs.Query(ctx, agentloops.FactQuery{Subject: "repo-a"})
	if err != nil || len(got) != 2 {
		t.Fatalf("Query(Subject=repo-a) = (%+v, %v), want 2 facts", got, err)
	}
	gotID, err := fs.Query(ctx, agentloops.FactQuery{IDs: []string{"f-2"}})
	if err != nil || len(gotID) != 1 || gotID[0].ID != "f-2" {
		t.Fatalf("Query(IDs=[f-2]) = (%+v, %v), want f-2", gotID, err)
	}

	// TraceSink: flush on threshold, retryable Close on transient failure, nonce isolation.
	sink, err := NewTraceSink(client, "test-bucket", "run-1", WithPrefix("prod"), WithSegmentEvents(2), WithClock(func() time.Time { return fixedTime }))
	if err != nil {
		t.Fatalf("NewTraceSink: %v", err)
	}
	for i := range 3 {
		if err := sink.Emit(ctx, agentloops.TraceEvent{RunID: "run-1", TurnIndex: i, Kind: agentloops.TraceTurnEnd, Timestamp: fixedTime}); err != nil {
			t.Fatalf("Emit(%d): %v", i, err)
		}
	}

	// Force failure on first Close -> tail retained, retry succeeds.
	srv.mu.Lock()
	srv.failNextPut = 1
	srv.mu.Unlock()
	if err := sink.Close(ctx); err == nil {
		t.Fatal("expected first Close to fail on forced 500")
	}
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("retry Close failed: %v", err)
	}
	if err := sink.Emit(ctx, agentloops.TraceEvent{RunID: "run-1", Kind: agentloops.TraceTurnEnd}); !errors.Is(err, ErrSinkClosed) {
		t.Fatalf("Emit after Close = %v, want ErrSinkClosed", err)
	}

	// Second sink with the same runID uses a distinct nonce and does not collide.
	sink2, err := NewTraceSink(client, "test-bucket", "run-1", WithPrefix("prod"), WithClock(func() time.Time { return fixedTime }))
	if err != nil {
		t.Fatalf("NewTraceSink(2): %v", err)
	}
	if err := sink2.Emit(ctx, agentloops.TraceEvent{RunID: "run-1", TurnIndex: 99, Kind: agentloops.TraceRunEnd, Timestamp: fixedTime}); err != nil {
		t.Fatalf("sink2.Emit: %v", err)
	}
	if err := sink2.Close(ctx); err != nil {
		t.Fatalf("sink2.Close: %v", err)
	}

	// Count total decoded events across all trace segments under prod/traces/2026/12/24/run-1/.
	srv.mu.Lock()
	segCount, evCount := 0, 0
	for k, obj := range srv.objects {
		if strings.HasPrefix(k, "prod/traces/2026/12/24/run-1/") {
			segCount++
			sc := bufio.NewScanner(bytes.NewReader(obj.data))
			for sc.Scan() {
				var ev agentloops.TraceEvent
				if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
					t.Fatalf("unmarshal trace line in %s: %v", k, err)
				}
				evCount++
			}
		}
	}
	srv.mu.Unlock()
	if segCount != 3 || evCount != 4 {
		t.Fatalf("trace segments=%d events=%d, want 3 and 4", segCount, evCount)
	}

	// TraceSink recovers when a previous flush committed part 1 before a lost response
	// (causing 412 on part 1): it advances to part 2 instead of wedging permanently.
	sink3, err := NewTraceSink(client, "test-bucket", "run-lost-resp", WithPrefix("prod"), WithClock(func() time.Time { return fixedTime }))
	if err != nil {
		t.Fatalf("NewTraceSink(3): %v", err)
	}
	// Pre-populate part 1 as if a prior flush succeeded server-side before response loss.
	part1Key := fmt.Sprintf("%s/%s-part-%06d.jsonl", sink3.keyPrefix, sink3.nonce, 1)
	srv.mu.Lock()
	srv.nextGen++
	srv.objects[part1Key] = fakeGCSObject{data: []byte("{\"kind\":\"turn_end\"}\n"), generation: srv.nextGen}
	srv.mu.Unlock()

	if err := sink3.Emit(ctx, agentloops.TraceEvent{RunID: "run-lost-resp", TurnIndex: 0, Kind: agentloops.TraceTurnEnd, Timestamp: fixedTime}); err != nil {
		t.Fatalf("sink3.Emit: %v", err)
	}
	if err := sink3.Close(ctx); err != nil {
		t.Fatalf("sink3.Close should advance past 412 on part 1, got %v", err)
	}
	part2Key := fmt.Sprintf("%s/%s-part-%06d.jsonl", sink3.keyPrefix, sink3.nonce, 2)
	srv.mu.Lock()
	_, hasPart2 := srv.objects[part2Key]
	srv.mu.Unlock()
	if !hasPart2 {
		t.Fatalf("expected trace segment %q to be written after advancing past 412", part2Key)
	}
}
