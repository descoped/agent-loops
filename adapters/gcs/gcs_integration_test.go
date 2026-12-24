//go:build integration

package gcs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/lifecycle"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
)

func newIntegrationClient(t *testing.T) (*storage.Client, string, string) {
	t.Helper()

	bucket := strings.TrimSpace(os.Getenv("AGENT_LOOPS_GCS_TEST_BUCKET"))
	if bucket == "" {
		t.Skip("set AGENT_LOOPS_GCS_TEST_BUCKET to run live GCS integration tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := storage.NewClient(ctx)
	if err != nil {
		t.Fatalf("storage.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	basePrefix := strings.Trim(strings.TrimSpace(os.Getenv("AGENT_LOOPS_GCS_TEST_PREFIX")), "/")
	if basePrefix == "" {
		basePrefix = "agent-loops-it"
	}
	prefix := basePrefix
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_LOOPS_GCS_TEST_EXACT_PREFIX")), "true") {
		var nonce [6]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			t.Fatalf("rand.Read: %v", err)
		}
		prefix = basePrefix + "/" + hex.EncodeToString(nonce[:])
	}

	t.Cleanup(func() {
		cleanupPrefix(t, client, bucket, prefix)
	})
	return client, bucket, prefix
}

func cleanupPrefix(t *testing.T, client *storage.Client, bucket, prefix string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	bh := client.Bucket(bucket)
	it := bh.Objects(ctx, &storage.Query{Prefix: prefix + "/"})
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return
		}
		if err != nil {
			t.Logf("cleanup list %s/%s: %v", bucket, prefix, err)
			return
		}
		if err := bh.Object(attrs.Name).Delete(ctx); err != nil && !errors.Is(err, storage.ErrObjectNotExist) {
			t.Logf("cleanup delete %s: %v", attrs.Name, err)
		}
	}
}

func TestIntegrationStateStoreClaimAndCheckpoint(t *testing.T) {
	client, bucket, prefix := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	st, err := NewStateStore(client, bucket, WithPrefix(prefix))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	if _, err := st.Load(ctx, "missing/doc"); !errors.Is(err, agentloops.ErrNotFound) {
		t.Fatalf("Load missing = %v, want ErrNotFound", err)
	}

	v1, err := st.Save(ctx, agentloops.Document{Key: "cas/doc", Content: []byte(`{"step":1}`)})
	if err != nil || v1 == "" {
		t.Fatalf("Save create: ver=%q err=%v", v1, err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "cas/doc", Content: []byte(`{"step":0}`)}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("duplicate create = %v, want ErrVersionConflict", err)
	}
	doc, err := st.Load(ctx, "cas/doc")
	if err != nil || string(doc.Content) != `{"step":1}` || doc.Version != v1 {
		t.Fatalf("Load after create: doc=%+v err=%v", doc, err)
	}
	v2, err := st.Save(ctx, agentloops.Document{Key: "cas/doc", Content: []byte(`{"step":2}`), Version: v1})
	if err != nil || v2 == "" || v2 == v1 {
		t.Fatalf("CAS update: v2=%q v1=%q err=%v", v2, v1, err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "cas/doc", Content: []byte(`{"step":3}`), Version: v1}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("stale CAS update = %v, want ErrVersionConflict", err)
	}

	const racers = 10
	var wins, claimed atomic.Int32
	var wg sync.WaitGroup
	errCh := make(chan error, racers)
	for i := range racers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, cerr := lifecycle.ClaimRun(ctx, st, "concurrent-run", fmt.Sprintf("run-%d", id), 5*time.Minute, nil)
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

	art := agentloops.Artifact{Format: "markdown", Content: "# Weekly Release Notes"}
	artHash := lifecycle.HashArtifact(art)
	cp := lifecycle.ApprovalCheckpoint{
		RunID:        "run-approval-1",
		ArtifactHash: artHash,
		StateKey:     "cas/doc",
		StateVersion: v2,
		CreatedAt:    time.Now().UTC(),
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}
	rawCP, _ := json.Marshal(cp)
	if _, err := st.Save(ctx, agentloops.Document{Key: "checkpoints/run-approval-1", Content: rawCP}); err != nil {
		t.Fatalf("Save checkpoint: %v", err)
	}
	loadedDoc, err := st.Load(ctx, "checkpoints/run-approval-1")
	if err != nil {
		t.Fatalf("Load checkpoint: %v", err)
	}
	var loadedCP lifecycle.ApprovalCheckpoint
	if err := json.Unmarshal(loadedDoc.Content, &loadedCP); err != nil {
		t.Fatalf("unmarshal checkpoint: %v", err)
	}
	if err := lifecycle.CheckResume(time.Now().UTC(), loadedCP, v2, artHash); err != nil {
		t.Fatalf("valid CheckResume: %v", err)
	}
	tamperedHash := lifecycle.HashArtifact(agentloops.Artifact{Format: "markdown", Content: "# Tampered"})
	if err := lifecycle.CheckResume(time.Now().UTC(), loadedCP, v2, tamperedHash); !errors.Is(err, lifecycle.ErrArtifactMismatch) {
		t.Fatalf("tampered CheckResume = %v, want ErrArtifactMismatch", err)
	}
	if err := lifecycle.CheckResume(time.Now().UTC(), loadedCP, v1, artHash); !errors.Is(err, lifecycle.ErrCheckpointDrift) {
		t.Fatalf("drifted CheckResume = %v, want ErrCheckpointDrift", err)
	}
}

func TestIntegrationKillSwitchFactsAndTraceSink(t *testing.T) {
	client, bucket, prefix := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	ks, err := NewKillSwitch(client, bucket, DefaultKillSwitchKey, WithPrefix(prefix))
	if err != nil {
		t.Fatalf("NewKillSwitch: %v", err)
	}
	st, err := ks.Check(ctx)
	if err != nil || st.Halted {
		t.Fatalf("absent KillSwitch = (%+v, err=%v), want Halted=false", st, err)
	}

	sentinelKey := joinPrefix(prefix, DefaultKillSwitchKey)
	bh := client.Bucket(bucket)
	if strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_LOOPS_GCS_TEST_SKIP_KILLSWITCH_WRITE")), "true") {
		w := bh.Object(sentinelKey).NewWriter(ctx)
		w.ChunkSize = 0
		_, _ = w.Write([]byte("should be denied"))
		putErr := w.Close()
		if putErr == nil {
			t.Fatal("restricted service account succeeded in writing control/KILLSWITCH")
		}
		gerr, ok := errors.AsType[*googleapi.Error](putErr)
		if !ok || gerr.Code != http.StatusForbidden {
			t.Fatalf("restricted write error = %v, want HTTP 403 googleapi.Error", putErr)
		}
	} else {
		w := bh.Object(sentinelKey).NewWriter(ctx)
		w.ChunkSize = 0
		if _, err := w.Write([]byte("maintenance pause")); err != nil {
			t.Fatalf("write killswitch: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("close killswitch: %v", err)
		}
		st, err = ks.Check(ctx)
		if err != nil || !st.Halted || st.Reason != "maintenance pause" {
			t.Fatalf("active KillSwitch = (%+v, err=%v), want Halted=true Reason=%q", st, err, "maintenance pause")
		}
		if err := bh.Object(sentinelKey).Delete(ctx); err != nil {
			t.Fatalf("delete killswitch: %v", err)
		}
		st, err = ks.Check(ctx)
		if err != nil || st.Halted {
			t.Fatalf("cleared KillSwitch = (%+v, err=%v), want Halted=false", st, err)
		}
	}

	fs, err := NewFactStore(client, bucket, WithPrefix(prefix))
	if err != nil {
		t.Fatalf("NewFactStore: %v", err)
	}
	baseTime := time.Now().UTC().Truncate(time.Second)
	for i := range 3 {
		err := fs.Append(ctx, agentloops.Fact{
			ID:         fmt.Sprintf("fact-%d", i+1),
			Subject:    "repo-a",
			Predicate:  "finding",
			Object:     fmt.Sprintf("finding %d", i+1),
			Source:     "integration",
			ObservedAt: baseTime.Add(time.Duration(i) * time.Second),
		})
		if err != nil {
			t.Fatalf("FactStore.Append(%d): %v", i+1, err)
		}
	}
	facts, err := fs.Query(ctx, agentloops.FactQuery{Subject: "repo-a"})
	if err != nil || len(facts) != 3 {
		t.Fatalf("FactStore.Query = (%d facts, %v), want 3", len(facts), err)
	}

	sink, err := NewTraceSink(client, bucket, "run-trace-1", WithPrefix(prefix), WithSegmentEvents(2))
	if err != nil {
		t.Fatalf("NewTraceSink: %v", err)
	}
	for i := range 3 {
		if err := sink.Emit(ctx, agentloops.TraceEvent{
			RunID:     "run-trace-1",
			TurnIndex: i,
			Kind:      agentloops.TraceTurnEnd,
			Timestamp: baseTime.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("TraceSink.Emit(%d): %v", i, err)
		}
	}
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("TraceSink.Close: %v", err)
	}

	var traceKeys []string
	it := bh.Objects(ctx, &storage.Query{Prefix: joinPrefix(prefix, "traces/")})
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatalf("list traces: %v", err)
		}
		if strings.Contains(attrs.Name, "/run-trace-1/") {
			traceKeys = append(traceKeys, attrs.Name)
		}
	}
	if len(traceKeys) < 2 {
		t.Fatalf("expected >= 2 trace segments for run-trace-1, got %d (%v)", len(traceKeys), traceKeys)
	}
	totalEvents := 0
	for _, key := range traceKeys {
		r, err := bh.Object(key).NewReader(ctx)
		if err != nil {
			t.Fatalf("read trace segment %s: %v", key, err)
		}
		raw, readErr := io.ReadAll(r)
		_ = r.Close()
		if readErr != nil {
			t.Fatalf("ReadAll trace segment: %v", readErr)
		}
		sc := bufio.NewScanner(bytes.NewReader(raw))
		for sc.Scan() {
			var ev agentloops.TraceEvent
			if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
				t.Fatalf("unmarshal trace event: %v", err)
			}
			totalEvents++
		}
	}
	if totalEvents != 3 {
		t.Fatalf("decoded %d trace events across segments, want 3", totalEvents)
	}
}
