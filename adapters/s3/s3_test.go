package s3_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	agentloops "github.com/descoped/agent-loops"
	s3adapter "github.com/descoped/agent-loops/adapters/s3"
	"github.com/descoped/agent-loops/lifecycle"
)

type fakeObj struct {
	data []byte
	etag string
}

type forcedError struct {
	status int
	code   string
}

// fakeS3Server implements path-style S3 REST XML endpoints (GetObject, PutObject with
// If-None-Match / If-Match, and ListObjectsV2) for offline AWS SDK v2 wire testing.
type fakeS3Server struct {
	mu           sync.Mutex
	objs         map[string]fakeObj
	seq          int
	forceErr     map[string]forcedError // key -> forced HTTP status + S3 error code on next request
	maxListKeys  int
	return409Put atomic.Bool
}

func newFakeS3(t *testing.T) (*fakeS3Server, *awss3.Client) {
	t.Helper()
	f := &fakeS3Server{objs: map[string]fakeObj{}, forceErr: map[string]forcedError{}, maxListKeys: 1000}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	cli := awss3.New(awss3.Options{
		Region:           "us-east-1",
		BaseEndpoint:     aws.String(srv.URL),
		UsePathStyle:     true,
		Credentials:      aws.AnonymousCredentials{},
		RetryMaxAttempts: 1,
	})
	return f, cli
}

func writeS3Error(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, msg)
}

func (f *fakeS3Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	_, key, hasKey := strings.Cut(path, "/")

	f.mu.Lock()
	defer f.mu.Unlock()

	if fe, ok := f.forceErr[key]; ok {
		delete(f.forceErr, key)
		writeS3Error(w, fe.status, fe.code, "forced")
		return
	}

	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
		prefix := r.URL.Query().Get("prefix")
		token := r.URL.Query().Get("continuation-token")
		var keys []string
		for k := range f.objs {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		start := 0
		if token != "" {
			start, _ = strconv.Atoi(token)
		}
		end := min(len(keys), start+f.maxListKeys)
		truncated := end < len(keys)

		type entry struct {
			Key  string `xml:"Key"`
			Size int    `xml:"Size"`
		}
		type listResp struct {
			XMLName               xml.Name `xml:"ListBucketResult"`
			IsTruncated           bool     `xml:"IsTruncated"`
			NextContinuationToken string   `xml:"NextContinuationToken,omitempty"`
			Contents              []entry  `xml:"Contents"`
		}
		resp := listResp{IsTruncated: truncated}
		if truncated {
			resp.NextContinuationToken = strconv.Itoa(end)
		}
		for _, k := range keys[start:end] {
			resp.Contents = append(resp.Contents, entry{Key: k, Size: len(f.objs[k].data)})
		}
		raw, _ := xml.Marshal(resp)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}

	if !hasKey || key == "" {
		writeS3Error(w, http.StatusBadRequest, "InvalidRequest", "missing key")
		return
	}

	switch r.Method {
	case http.MethodGet:
		obj, ok := f.objs[key]
		if !ok {
			writeS3Error(w, http.StatusNotFound, "NoSuchKey", "not found")
			return
		}
		w.Header().Set("ETag", obj.etag)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.data)
	case http.MethodPut:
		if f.return409Put.Swap(false) {
			writeS3Error(w, http.StatusConflict, "ConditionalRequestConflict", "concurrent write conflict")
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
			return
		}
		cur, exists := f.objs[key]
		if r.Header.Get("If-None-Match") == "*" && exists {
			writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "exists")
			return
		}
		if im := r.Header.Get("If-Match"); im != "" {
			if !exists {
				writeS3Error(w, http.StatusNotFound, "NoSuchKey", "deleted")
				return
			}
			if cur.etag != im {
				writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "etag mismatch")
				return
			}
		}
		f.seq++
		sum := sha256.Sum256(append(bytes.Clone(body), byte(f.seq)))
		etag := fmt.Sprintf(`"%s"`, hex.EncodeToString(sum[:8]))
		f.objs[key] = fakeObj{data: body, etag: etag}
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
	default:
		writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method)
	}
}

func TestStateStoreCAS409AndClaimCheckpoint(t *testing.T) {
	ctx := context.Background()
	fake, cli := newFakeS3(t)
	st, err := s3adapter.NewStateStore(cli, "test-bucket", s3adapter.WithPrefix("agents/prod"), s3adapter.WithMaxDocumentBytes(1024))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	// Missing key -> ErrNotFound; invalid keys refused.
	if _, err := st.Load(ctx, "missing"); !errors.Is(err, agentloops.ErrNotFound) {
		t.Fatalf("Load missing got %v, want ErrNotFound", err)
	}
	for _, bad := range []string{"", " ", "/abs", "../escape", "a//b", "a\\b"} {
		if _, err := st.Save(ctx, agentloops.Document{Key: bad, Content: []byte("x")}); err == nil {
			t.Fatalf("expected error for invalid key %q", bad)
		}
	}
	// Oversized document refused pre-flight.
	if _, err := st.Save(ctx, agentloops.Document{Key: "big", Content: make([]byte, 1025)}); err == nil {
		t.Fatal("expected error for oversized document")
	}
	// CAS update on absent key (HTTP 404 on non-empty Version) -> ErrVersionConflict (NOT ErrNotFound).
	if _, err := st.Save(ctx, agentloops.Document{Key: "absent", Content: []byte("x"), Version: `"stale"`}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("CAS on absent key got %v, want ErrVersionConflict", err)
	}

	// Create -> duplicate create conflicts -> CAS update succeeds -> stale CAS conflicts.
	v1, err := st.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("v1")})
	if err != nil || v1 == "" {
		t.Fatalf("initial Save: ver=%q err=%v", v1, err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("dup")}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("duplicate create got %v, want ErrVersionConflict", err)
	}
	// S3 HTTP 409 ConditionalRequestConflict -> ErrVersionConflict.
	fake.return409Put.Store(true)
	if _, err := st.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("race"), Version: v1}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("409 conflict got %v, want ErrVersionConflict", err)
	}
	v2, err := st.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("v2"), Version: v1})
	if err != nil || v2 == v1 {
		t.Fatalf("CAS update: v2=%q err=%v", v2, err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("stale"), Version: v1}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("stale CAS got %v, want ErrVersionConflict", err)
	}
	// 404 NoSuchBucket on CAS Save must NOT masquerade as ErrVersionConflict.
	fake.mu.Lock()
	fake.forceErr["agents/prod/state/doc/a"] = forcedError{status: http.StatusNotFound, code: "NoSuchBucket"}
	fake.mu.Unlock()
	if _, err := st.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("v3"), Version: v2}); err == nil || errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("NoSuchBucket on Save must return non-conflict error, got %v", err)
	}

	doc, err := st.Load(ctx, "doc/a")
	if err != nil || string(doc.Content) != "v2" || doc.Version != v2 {
		t.Fatalf("Load doc/a got %+v err=%v", doc, err)
	}

	// Concurrent ClaimRun race + expired takeover + ApprovalCheckpoint resume.
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	var mu sync.Mutex
	winners := 0
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			_, err := lifecycle.ClaimRun(ctx, st, "weekly-job", fmt.Sprintf("run-%d", i), time.Minute, clock)
			if err == nil {
				mu.Lock()
				winners++
				mu.Unlock()
			} else if !errors.Is(err, lifecycle.ErrClaimed) {
				t.Errorf("unexpected ClaimRun err: %v", err)
			}
		})
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("expected exactly 1 ClaimRun winner, got %d", winners)
	}
	now = now.Add(2 * time.Minute)
	if c2, err := lifecycle.ClaimRun(ctx, st, "weekly-job", "run-takeover", time.Minute, clock); err != nil || c2.RunID != "run-takeover" {
		t.Fatalf("expired takeover failed: %+v err=%v", c2, err)
	}

	art := agentloops.Artifact{Format: "markdown", Content: "ok"}
	h := lifecycle.HashArtifact(art)
	cp := lifecycle.ApprovalCheckpoint{RunID: "run-1", ArtifactHash: h, StateKey: "doc/a", StateVersion: v2, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := lifecycle.CheckResume(now.Add(10*time.Minute), cp, doc.Version, h); err != nil {
		t.Fatalf("CheckResume valid: %v", err)
	}
}

func TestKillSwitch(t *testing.T) {
	ctx := context.Background()
	fake, cli := newFakeS3(t)
	ks, err := s3adapter.NewKillSwitch(cli, "test-bucket", "", s3adapter.WithPrefix("ops"))
	if err != nil {
		t.Fatalf("NewKillSwitch: %v", err)
	}

	// Absent object -> running.
	if st, err := ks.Check(ctx); err != nil || st.Halted {
		t.Fatalf("absent kill switch got (%+v, %v), want running", st, err)
	}
	// Present with reason -> halted.
	fake.mu.Lock()
	fake.objs["ops/control/KILLSWITCH"] = fakeObj{data: []byte("  incident #42 \n"), etag: `"e1"`}
	fake.mu.Unlock()
	if st, err := ks.Check(ctx); err != nil || !st.Halted || st.Reason != "incident #42" {
		t.Fatalf("active kill switch got (%+v, %v)", st, err)
	}
	// Present with empty body -> default reason.
	fake.mu.Lock()
	fake.objs["ops/control/KILLSWITCH"] = fakeObj{data: []byte("   "), etag: `"e2"`}
	fake.mu.Unlock()
	if st, err := ks.Check(ctx); err != nil || !st.Halted || st.Reason != "kill switch active" {
		t.Fatalf("default reason got (%+v, %v)", st, err)
	}
	// 404 NoSuchBucket MUST fail closed as halted (only NoSuchKey means running).
	fake.mu.Lock()
	fake.forceErr["ops/control/KILLSWITCH"] = forcedError{status: http.StatusNotFound, code: "NoSuchBucket"}
	fake.mu.Unlock()
	if st, halted := agentloops.CheckKillSwitch(ctx, ks); !halted || !strings.Contains(st.Reason, "kill switch check failed") {
		t.Fatalf("404 NoSuchBucket must fail closed as halted, got (%+v, %v)", st, halted)
	}
	// 403 IAM revoked -> returns error -> CheckKillSwitch fails closed as halted.
	fake.mu.Lock()
	fake.forceErr["ops/control/KILLSWITCH"] = forcedError{status: http.StatusForbidden, code: "AccessDenied"}
	fake.mu.Unlock()
	if st, halted := agentloops.CheckKillSwitch(ctx, ks); !halted || !strings.Contains(st.Reason, "kill switch check failed") {
		t.Fatalf("403 must fail closed as halted, got (%+v, %v)", st, halted)
	}
}

func TestTraceSinkSegmentedFlushAndFactStoreShards(t *testing.T) {
	ctx := context.Background()
	fake, cli := newFakeS3(t)
	fake.maxListKeys = 1 // force multi-page ListObjectsV2 pagination

	fixedNow := func() time.Time { return time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC) }
	sink, err := s3adapter.NewTraceSink(cli, "test-bucket", "run-99", s3adapter.WithPrefix("app"), s3adapter.WithSegmentEvents(2), s3adapter.WithClock(fixedNow))
	if err != nil {
		t.Fatalf("NewTraceSink: %v", err)
	}
	for i := range 3 {
		if err := sink.Emit(ctx, agentloops.TraceEvent{RunID: "run-99", TurnIndex: i, Kind: agentloops.TraceTurnStart}); err != nil {
			t.Fatalf("Emit %d: %v", i, err)
		}
	}
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sink.Emit(ctx, agentloops.TraceEvent{RunID: "run-99", Kind: agentloops.TraceRunEnd}); !errors.Is(err, s3adapter.ErrSinkClosed) {
		t.Fatalf("Emit after Close got %v, want ErrSinkClosed", err)
	}
	// Should have 2 immutable nonce-prefixed trace segments under app/traces/2026/12/21/run-99/.
	fake.mu.Lock()
	var segs []string
	for k := range fake.objs {
		if strings.HasPrefix(k, "app/traces/2026/12/21/run-99/") && strings.HasSuffix(k, ".jsonl") {
			segs = append(segs, k)
		}
	}
	fake.mu.Unlock()
	if len(segs) != 2 {
		t.Fatalf("expected 2 trace segments, got %d (%v)", len(segs), segs)
	}

	// Resumed sink with the same runID uses a distinct nonce and never collides with earlier segments.
	sink2, err := s3adapter.NewTraceSink(cli, "test-bucket", "run-99", s3adapter.WithPrefix("app"), s3adapter.WithSegmentEvents(2), s3adapter.WithClock(fixedNow))
	if err != nil {
		t.Fatalf("NewTraceSink resumed: %v", err)
	}
	if err := sink2.Emit(ctx, agentloops.TraceEvent{RunID: "run-99", TurnIndex: 3, Kind: agentloops.TraceRunEnd}); err != nil {
		t.Fatalf("resumed Emit: %v", err)
	}
	if err := sink2.Close(ctx); err != nil {
		t.Fatalf("resumed Close: %v", err)
	}
	fake.mu.Lock()
	totalSegs := 0
	for k := range fake.objs {
		if strings.HasPrefix(k, "app/traces/2026/12/21/run-99/") {
			totalSegs++
		}
	}
	fake.mu.Unlock()
	if totalSegs != 3 {
		t.Fatalf("expected 3 total segments across initial + resumed sinks, got %d", totalSegs)
	}

	// Sharded FactStore Append + paginated Query filtering.
	var tick atomic.Int64
	stepNow := func() time.Time { return fixedNow().Add(time.Duration(tick.Add(1)) * time.Second) }
	fs, err := s3adapter.NewFactStore(cli, "test-bucket", s3adapter.WithPrefix("app"), s3adapter.WithClock(stepNow))
	if err != nil {
		t.Fatalf("NewFactStore: %v", err)
	}
	if err := fs.Append(ctx,
		agentloops.Fact{ID: "f1", Subject: "repo-a", Predicate: "version", Object: "1.0", Source: "gh"},
		agentloops.Fact{ID: "f2", Subject: "repo-b", Predicate: "version", Object: "2.0", Source: "gh"},
	); err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	if err := fs.Append(ctx, agentloops.Fact{ID: "f3", Subject: "repo-a", Predicate: "status", Object: "green", Source: "ci"}); err != nil {
		t.Fatalf("Append 2: %v", err)
	}
	// A fact that Query could not read back is refused.
	if err := fs.Append(ctx, agentloops.Fact{ID: "big", Object: strings.Repeat("x", 4<<20)}); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("Append of an oversized fact: err=%v, want a refusal", err)
	}
	got, err := fs.Query(ctx, agentloops.FactQuery{Subject: "repo-a"})
	if err != nil || len(got) != 2 || got[0].ID != "f1" || got[1].ID != "f3" {
		t.Fatalf("Query subject=repo-a got %+v err=%v", got, err)
	}
	gotID, err := fs.Query(ctx, agentloops.FactQuery{IDs: []string{"f2"}, Limit: 1})
	if err != nil || len(gotID) != 1 || gotID[0].ID != "f2" {
		t.Fatalf("Query IDs=[f2] got %+v err=%v", gotID, err)
	}
}

// lostResponseClient commits the first PutObject and then reports a transport error.
type lostResponseClient struct {
	*awss3.Client
	lost bool
}

func (c *lostResponseClient) PutObject(ctx context.Context, in *awss3.PutObjectInput, opts ...func(*awss3.Options)) (*awss3.PutObjectOutput, error) {
	out, err := c.Client.PutObject(ctx, in, opts...)
	if err == nil && !c.lost {
		c.lost = true
		return nil, errors.New("connection reset")
	}
	return out, err
}

func TestTraceSinkAdvancesAfterLostFlushResponse(t *testing.T) {
	f, cli := newFakeS3(t)
	ctx := context.Background()
	sink, err := s3adapter.NewTraceSink(&lostResponseClient{Client: cli}, "test-bucket", "run-lost", s3adapter.WithSegmentEvents(1))
	if err != nil {
		t.Fatalf("NewTraceSink: %v", err)
	}
	if err := sink.Emit(ctx, agentloops.TraceEvent{RunID: "run-lost", TurnIndex: 0}); err == nil {
		t.Fatal("expected the lost response to surface as an error")
	}
	if err := sink.Emit(ctx, agentloops.TraceEvent{RunID: "run-lost", TurnIndex: 1}); err != nil {
		t.Fatalf("Emit after a lost response should go on to the next part: %v", err)
	}
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.objs) != 2 {
		t.Fatalf("expected 2 trace segments, got %d", len(f.objs))
	}
	for key, obj := range f.objs {
		if strings.HasSuffix(key, "-part-000002.jsonl") && bytes.Count(obj.data, []byte("\n")) != 2 {
			t.Fatalf("expected part 2 to hold the retained and the new event, got %q", obj.data)
		}
	}
}

func TestOnlyConditionalWritesSkipClientRetries(t *testing.T) {
	var puts, gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts.Add(1)
			writeS3Error(w, http.StatusInternalServerError, "InternalError", "try again")
			return
		}
		if gets.Add(1) == 1 {
			writeS3Error(w, http.StatusInternalServerError, "InternalError", "try again")
			return
		}
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "absent")
	}))
	defer srv.Close()
	cli := awss3.New(awss3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Credentials:  aws.AnonymousCredentials{},
		Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
			o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
		}),
	})
	ctx := context.Background()

	state, err := s3adapter.NewStateStore(cli, "b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Save(ctx, agentloops.Document{Key: "runs/a", Content: []byte("x")}); err == nil || puts.Load() != 1 {
		t.Fatalf("Save: err=%v after %d attempts, want an error after 1", err, puts.Load())
	}
	facts, err := s3adapter.NewFactStore(cli, "b")
	if err != nil {
		t.Fatal(err)
	}
	puts.Store(0)
	if err := facts.Append(ctx, agentloops.Fact{ID: "f"}); err == nil || puts.Load() != 1 {
		t.Fatalf("Append: err=%v after %d attempts, want an error after 1", err, puts.Load())
	}
	// One failed read must not halt a run.
	ks, err := s3adapter.NewKillSwitch(cli, "b", "")
	if err != nil {
		t.Fatal(err)
	}
	if st, err := ks.Check(ctx); err != nil || st.Halted || gets.Load() != 2 {
		t.Fatalf("Check = %+v, %v after %d attempts, want running after 2", st, err, gets.Load())
	}
}
