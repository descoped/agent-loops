package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/lifecycle"
	"github.com/descoped/agent-loops/runtime/awslambda"
)

func TestAWSWorkerFargateModeAndIdempotentClaim(t *testing.T) {
	w, err := newOfflineWorker()
	if err != nil {
		t.Fatalf("newOfflineWorker: %v", err)
	}
	defer func() { _ = w.close() }()

	out, err := w.handleTask(context.Background(), "fargate-1", taskEvent{
		RunKey: "repo-sweep-2026-12-22",
		Task:   "Check alerts.",
	})
	if err != nil {
		t.Fatalf("handleTask(1): %v", err)
	}
	if out.StopReason != agentloops.StopCompleted || out.Tokens == 0 || out.Traces == 0 || out.Summary == "" {
		t.Fatalf("unexpected first run output: %+v", out)
	}

	// Duplicate trigger with the same RunKey short-circuits with 0 LLM tokens.
	dup, err := w.handleTask(context.Background(), "fargate-2", taskEvent{
		RunKey: "repo-sweep-2026-12-22",
		Task:   "Check alerts.",
	})
	if err != nil {
		t.Fatalf("handleTask(2): %v", err)
	}
	if dup.StopReason != agentloops.StopShortCircuited || dup.Tokens != 0 || dup.Detail != lifecycle.ErrCompleted.Error() {
		t.Fatalf("expected StopShortCircuited with 0 tokens, got %+v", dup)
	}

	// Interrupted context before ClaimRun (e.g. tight Lambda deadline or SIGTERM)
	// returns StopInterrupted with ExitCode 6 instead of turning into an error.
	intCtx, cancel := context.WithCancelCause(context.Background())
	cancel(agentloops.ErrInterrupted)
	interrupted, err := w.handleTask(intCtx, "fargate-3", taskEvent{
		RunKey: "repo-sweep-interrupted",
		Task:   "Check alerts.",
	})
	if err != nil {
		t.Fatalf("handleTask(interrupted) returned error: %v", err)
	}
	if interrupted.StopReason != agentloops.StopInterrupted || interrupted.StopReason.ExitCode() != 6 {
		t.Fatalf("interrupted = (%q, exit %d), want (%q, exit 6)", interrupted.StopReason, interrupted.StopReason.ExitCode(), agentloops.StopInterrupted)
	}

	// Interrupted mid-RunLoop (after ClaimRun succeeds, inside Dispatch) also returns
	// StopInterrupted with ExitCode 6.
	midCtx, midCancel := context.WithCancelCause(context.Background())
	defer midCancel(nil)
	w.stateStore = &cancelingStateStore{inner: w.stateStore, onSave: func() { midCancel(agentloops.ErrInterrupted) }}
	midInterrupted, err := w.handleTask(midCtx, "fargate-4", taskEvent{
		RunKey: "repo-sweep-mid-interrupted",
		Task:   "Check alerts.",
	})
	if err != nil {
		t.Fatalf("handleTask(mid-interrupted) returned error: %v", err)
	}
	if midInterrupted.StopReason != agentloops.StopInterrupted || midInterrupted.StopReason.ExitCode() != 6 {
		t.Fatalf("mid-interrupted = (%q, exit %d), want (%q, exit 6)", midInterrupted.StopReason, midInterrupted.StopReason.ExitCode(), agentloops.StopInterrupted)
	}
}

type cancelingStateStore struct {
	inner  agentloops.StateStore
	onSave func()
}

func (c *cancelingStateStore) Load(ctx context.Context, key string) (agentloops.Document, error) {
	return c.inner.Load(ctx, key)
}

func (c *cancelingStateStore) Save(ctx context.Context, doc agentloops.Document) (string, error) {
	ver, err := c.inner.Save(ctx, doc)
	if err == nil && c.onSave != nil {
		c.onSave()
	}
	return ver, err
}

func TestAWSWorkerLambdaWarmReuseMode(t *testing.T) {
	w, err := newOfflineWorker()
	if err != nil {
		t.Fatalf("newOfflineWorker: %v", err)
	}
	defer func() { _ = w.close() }()

	var (
		mu        sync.Mutex
		responses []workerOutput
		seq       atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/2018-06-01/runtime/invocation/next":
			n := seq.Add(1)
			w.Header().Set("Lambda-Runtime-Aws-Request-Id", "lambda-req-"+strconv.Itoa(int(n)))
			w.Header().Set("Lambda-Runtime-Deadline-Ms", strconv.FormatInt(time.Now().Add(30*time.Second).UnixMilli(), 10))
			if n == 1 {
				_, _ = w.Write([]byte(`{"run_key":"warm-1","task":"First warm invocation"}`))
			} else {
				_, _ = w.Write([]byte(`{"run_key":"warm-2","task":"Second warm invocation"}`))
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/response"):
			raw, _ := io.ReadAll(r.Body)
			var out workerOutput
			_ = json.Unmarshal(raw, &out)
			mu.Lock()
			responses = append(responses, out)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	apiAddr := strings.TrimPrefix(srv.URL, "http://")
	err = awslambda.Run(context.Background(), func(ctx context.Context, inv awslambda.Invocation) ([]byte, error) {
		var ev taskEvent
		if err := json.Unmarshal(inv.Payload, &ev); err != nil {
			return nil, err
		}
		out, err := w.handleTask(ctx, inv.RequestID, ev)
		if err != nil {
			return nil, err
		}
		return json.Marshal(out)
	}, awslambda.WithAPI(apiAddr), awslambda.WithMaxInvocations(2))
	if err != nil {
		t.Fatalf("awslambda.Run: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(responses) != 2 {
		t.Fatalf("got %d Lambda responses, want 2", len(responses))
	}
	for i, res := range responses {
		if res.StopReason != agentloops.StopCompleted || res.Tokens == 0 {
			t.Fatalf("warm invocation %d failed: %+v", i+1, res)
		}
	}
}
