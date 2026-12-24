package awslambda

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
)

func TestRunSuccessErrorAndDeadlineInterrupt(t *testing.T) {
	type recordedCall struct {
		path    string
		errType string
		body    string
	}
	var (
		mu       sync.Mutex
		recorded []recordedCall
		nextSeq  atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/2018-06-01/runtime/invocation/next":
			n := nextSeq.Add(1)
			switch n {
			case 1:
				w.Header().Set(hdrRequestID, "req-ok-1")
				w.Header().Set(hdrDeadlineMs, strconv.FormatInt(time.Now().Add(30*time.Second).UnixMilli(), 10))
				w.Header().Set(hdrInvokedARN, "arn:aws:lambda:eu-west-1:000000000000:function:worker")
				w.Header().Set(hdrTraceID, "Root=1-test-trace")
				_, _ = w.Write([]byte(`{"task":"digest"}`))
			case 2:
				w.Header().Set(hdrRequestID, "req-err-2")
				w.Header().Set(hdrDeadlineMs, strconv.FormatInt(time.Now().Add(30*time.Second).UnixMilli(), 10))
				_, _ = w.Write([]byte(`{"task":"fail"}`))
			case 3:
				// Deadline is within shutdown margin -> ctx must cancel immediately with ErrInterrupted.
				w.Header().Set(hdrRequestID, "req-deadline-3")
				w.Header().Set(hdrDeadlineMs, strconv.FormatInt(time.Now().Add(5200*time.Millisecond).UnixMilli(), 10))
				_, _ = w.Write([]byte(`{"task":"tight-deadline"}`))
			default:
				http.Error(w, "no more events", http.StatusInternalServerError)
			}
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/2018-06-01/runtime/invocation/"):
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			recorded = append(recorded, recordedCall{
				path:    r.URL.Path,
				errType: r.Header.Get(hdrErrorType),
				body:    string(raw),
			})
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	apiAddr := strings.TrimPrefix(srv.URL, "http://")

	var deadlineReason agentloops.StopReason
	var seenMeta Invocation
	err := Run(context.Background(), func(ctx context.Context, inv Invocation) ([]byte, error) {
		switch inv.RequestID {
		case "req-ok-1":
			seenMeta = inv
			return []byte(`{"status":"completed"}`), nil
		case "req-err-2":
			return nil, errors.New("upstream unavailable")
		case "req-deadline-3":
			<-ctx.Done()
			reason, _ := agentloops.StopReasonFromContext(ctx)
			deadlineReason = reason
			return json.Marshal(map[string]any{"stop_reason": reason})
		default:
			return nil, errors.New("unexpected request")
		}
	}, WithAPI(apiAddr), WithShutdownMargin(5*time.Second), WithMaxInvocations(3))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if seenMeta.InvokedFunctionARN != "arn:aws:lambda:eu-west-1:000000000000:function:worker" ||
		seenMeta.TraceID != "Root=1-test-trace" ||
		string(seenMeta.Payload) != `{"task":"digest"}` {
		t.Fatalf("unexpected Invocation metadata: %+v", seenMeta)
	}
	if deadlineReason != agentloops.StopInterrupted {
		t.Fatalf("deadline StopReason = %q, want %q", deadlineReason, agentloops.StopInterrupted)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 3 {
		t.Fatalf("recorded %d runtime callbacks, want 3: %+v", len(recorded), recorded)
	}
	if recorded[0].path != "/2018-06-01/runtime/invocation/req-ok-1/response" || recorded[0].body != `{"status":"completed"}` {
		t.Fatalf("unexpected callback[0]: %+v", recorded[0])
	}
	if recorded[1].path != "/2018-06-01/runtime/invocation/req-err-2/error" || recorded[1].errType != "FunctionError" || !strings.Contains(recorded[1].body, "upstream unavailable") {
		t.Fatalf("unexpected callback[1]: %+v", recorded[1])
	}
	if recorded[2].path != "/2018-06-01/runtime/invocation/req-deadline-3/response" || !strings.Contains(recorded[2].body, "interrupted") {
		t.Fatalf("unexpected callback[2]: %+v", recorded[2])
	}
}

func TestRunPayloadLimitPanicAndInitError(t *testing.T) {
	var (
		mu       sync.Mutex
		paths    []string
		errTypes []string
	)
	var seq atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2018-06-01/runtime/invocation/next":
			n := seq.Add(1)
			w.Header().Set(hdrRequestID, "req-"+strconv.Itoa(int(n)))
			if n == 1 {
				_, _ = w.Write([]byte("0123456789abcdef")) // > 8 bytes
			} else {
				_, _ = w.Write([]byte(`{}`))
			}
		default:
			mu.Lock()
			paths = append(paths, r.URL.Path)
			errTypes = append(errTypes, r.Header.Get(hdrErrorType))
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer srv.Close()

	apiAddr := strings.TrimPrefix(srv.URL, "http://")

	// ReportInitError posts to /init/error.
	if err := ReportInitError(context.Background(), errors.New("bad config"), WithAPI(apiAddr)); err != nil {
		t.Fatalf("ReportInitError: %v", err)
	}

	// Invocation 1 triggers PayloadTooLarge; invocation 2 triggers ResponseTooLarge;
	// invocation 3 panics and exits Run cleanly.
	err := Run(context.Background(), func(_ context.Context, inv Invocation) ([]byte, error) {
		if inv.RequestID == "req-2" {
			return []byte("0123456789abcdef"), nil
		}
		panic("boom")
	}, WithAPI(apiAddr), WithMaxPayloadBytes(8), WithMaxInvocations(3))
	if err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("expected panic error from Run, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 4 {
		t.Fatalf("got %d callbacks (%v), want 4", len(paths), paths)
	}
	if paths[0] != "/2018-06-01/runtime/init/error" || errTypes[0] != "Runtime.InitError" {
		t.Fatalf("unexpected init error callback: %s %s", paths[0], errTypes[0])
	}
	if paths[1] != "/2018-06-01/runtime/invocation/req-1/error" || errTypes[1] != "PayloadTooLarge" {
		t.Fatalf("unexpected payload limit callback: %s %s", paths[1], errTypes[1])
	}
	if paths[2] != "/2018-06-01/runtime/invocation/req-2/error" || errTypes[2] != "Runtime.ResponseTooLarge" {
		t.Fatalf("unexpected response limit callback: %s %s", paths[2], errTypes[2])
	}
	if paths[3] != "/2018-06-01/runtime/invocation/req-3/error" || errTypes[3] != "Runtime.HandlerPanic" {
		t.Fatalf("unexpected panic callback: %s %s", paths[3], errTypes[3])
	}
}

func TestValidateRuntimeAPIAndOptionValidation(t *testing.T) {
	for _, bad := range []string{
		"",
		"   ",
		"http://127.0.0.1:9001",
		"127.0.0.1:9001/extra",
		"user:pass@127.0.0.1:9001",
		"127.0.0.1:9001?x=1",
		"127.0.0.1:9001#frag",
	} {
		if err := Run(context.Background(), func(context.Context, Invocation) ([]byte, error) { return nil, nil }, WithAPI(bad)); err == nil {
			t.Fatalf("Run(WithAPI(%q)) succeeded, want error", bad)
		}
	}
	if err := Run(context.Background(), nil, WithAPI("127.0.0.1:9001")); err == nil {
		t.Fatal("Run(nil handler) succeeded, want error")
	}
	if err := Run(context.Background(), func(context.Context, Invocation) ([]byte, error) { return nil, nil }, WithAPI("127.0.0.1:9001"), WithShutdownMargin(-time.Second)); err == nil {
		t.Fatal("Run(negative margin) succeeded, want error")
	}
	if err := Run(context.Background(), func(context.Context, Invocation) ([]byte, error) { return nil, nil }, WithAPI("127.0.0.1:9001"), WithMaxPayloadBytes(0)); err == nil {
		t.Fatal("Run(zero maxPayloadBytes) succeeded, want error")
	}
}

func TestIsLambdaRuntimeAndWithSignalInterrupt(t *testing.T) {
	t.Setenv("AWS_LAMBDA_RUNTIME_API", "")
	if IsLambdaRuntime() {
		t.Fatal("IsLambdaRuntime() = true when env empty")
	}
	t.Setenv("AWS_LAMBDA_RUNTIME_API", "127.0.0.1:9001")
	if !IsLambdaRuntime() {
		t.Fatal("IsLambdaRuntime() = false when env set")
	}

	ctx, stop := WithSignalInterrupt(context.Background(), syscall.SIGUSR1)
	defer stop()

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGUSR1); err != nil {
		t.Fatalf("syscall.Kill: %v", err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for signal interrupt")
	}
	if !errors.Is(context.Cause(ctx), agentloops.ErrInterrupted) {
		t.Fatalf("cause = %v, want ErrInterrupted", context.Cause(ctx))
	}
	reason, ok := agentloops.StopReasonFromContext(ctx)
	if !ok || reason != agentloops.StopInterrupted {
		t.Fatalf("StopReasonFromContext = (%q, %v), want (%q, true)", reason, ok, agentloops.StopInterrupted)
	}
}

func TestRunRejectsTimeoutWithinShutdownMargin(t *testing.T) {
	var errType, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/invocation/next") {
			w.Header().Set(hdrRequestID, "req-1")
			w.Header().Set(hdrDeadlineMs, strconv.FormatInt(time.Now().Add(10*time.Second).UnixMilli(), 10))
			_, _ = w.Write([]byte(`{}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		errType, body = r.Header.Get(hdrErrorType), string(raw)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	called := false
	err := Run(context.Background(), func(context.Context, Invocation) ([]byte, error) {
		called = true
		return nil, nil
	}, WithAPI(strings.TrimPrefix(srv.URL, "http://")), WithShutdownMargin(15*time.Second), WithMaxInvocations(1))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if called || errType != "Runtime.TimeoutTooShort" || !strings.Contains(body, "raise the function timeout") {
		t.Fatalf("handler called=%v, error type=%q, body=%s", called, errType, body)
	}
}
