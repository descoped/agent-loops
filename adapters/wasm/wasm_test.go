package wasm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	wasmplugin "github.com/descoped/agent-loops/adapters/wasm"
	"github.com/descoped/agent-loops/plugin"
	"github.com/descoped/agent-loops/store"
)

type wasmBuildEntry struct {
	once sync.Once
	data []byte
	err  error
}

var (
	wasmBuildDir string
	wasmCacheMu  sync.Mutex
	wasmBuildMap = map[string]*wasmBuildEntry{}
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agent-loops-wasm-test-*")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "mktemp: %v\n", err)
		os.Exit(1)
	}
	wasmBuildDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// buildTestWasm compiles testdata/testplugin on the fly with GOOS=wasip1 GOARCH=wasm
// so zero binary .wasm artifacts are checked into git.
func buildTestWasm(t *testing.T, describeMode string) []byte {
	t.Helper()

	wasmCacheMu.Lock()
	entry, ok := wasmBuildMap[describeMode]
	if !ok {
		entry = &wasmBuildEntry{}
		wasmBuildMap[describeMode] = entry
	}
	wasmCacheMu.Unlock()

	entry.once.Do(func() {
		name := "default"
		if describeMode != "" {
			name = describeMode
		}
		outPath := filepath.Join(wasmBuildDir, name+".wasm")

		args := []string{"build", "-o", outPath}
		if describeMode != "" {
			args = append(args, "-ldflags", "-X main.describeMode="+describeMode)
		}
		args = append(args, "./testdata/testplugin")

		cmd := exec.Command("go", args...)
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			entry.err = fmt.Errorf("compile wasip1 test plugin (mode=%q): %w\n%s", describeMode, err, string(out))
			return
		}

		raw, err := os.ReadFile(outPath)
		if err != nil {
			entry.err = fmt.Errorf("read compiled wasm %s: %w", outPath, err)
			return
		}
		entry.data = raw
	})

	if entry.err != nil {
		t.Fatal(entry.err)
	}
	return entry.data
}

func TestWasmToolSuccessAndSandboxIsolation(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-secret-do-not-leak")

	wasmBytes := buildTestWasm(t, "")
	initCtx, cancelInit := context.WithTimeout(context.Background(), 10*time.Second)
	assignedAccess := agentloops.AccessWrite | agentloops.AccessUntrustedInput

	tool, err := wasmplugin.NewWasmTool(initCtx, wasmBytes, assignedAccess)
	if err != nil {
		cancelInit()
		t.Fatalf("NewWasmTool: %v", err)
	}
	// Canceling the constructor context must not tear down the WASI runtime for future calls.
	cancelInit()
	defer func() {
		if err := tool.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	if got := tool.Definition(); got.Name != "greeter" || got.Description == "" || got.InputSchema == nil {
		t.Fatalf("unexpected ToolDefinition: %+v", got)
	}
	if tool.Access() != assignedAccess {
		t.Fatalf("Access() = %v, want %v", tool.Access(), assignedAccess)
	}

	type probeResult struct {
		Greeting        string `json:"greeting"`
		InvocationCount int    `json:"invocation_count"`
		EtcHostsErr     string `json:"etc_hosts_err"`
		EtcHostsLen     int    `json:"etc_hosts_len"`
		OpenAIAPIKey    string `json:"openai_api_key"`
		EnvCount        int    `json:"env_count"`
		ArgsCount       int    `json:"args_count"`
		RequestVersion  int    `json:"request_version"`
	}

	ctx := context.Background()
	for call := 1; call <= 2; call++ {
		out, err := tool.Execute(ctx, json.RawMessage(`{"mode":"echo","name":"Ada"}`))
		if err != nil {
			t.Fatalf("call %d Execute: %v", call, err)
		}
		if out.IsError {
			t.Fatalf("call %d unexpected domain error: %+v", call, out)
		}
		var got probeResult
		if err := json.Unmarshal([]byte(out.Content), &got); err != nil {
			t.Fatalf("call %d unmarshal output: %v (raw=%q)", call, err, out.Content)
		}
		if got.Greeting != "hello Ada" {
			t.Fatalf("call %d greeting = %q, want %q", call, got.Greeting, "hello Ada")
		}
		if got.InvocationCount != 1 {
			t.Fatalf("call %d invocation_count = %d, want 1 (fresh instance per call)", call, got.InvocationCount)
		}
		if got.EtcHostsErr == "" || got.EtcHostsLen != 0 {
			t.Fatalf("call %d host FS leaked /etc/hosts: err=%q len=%d", call, got.EtcHostsErr, got.EtcHostsLen)
		}
		if got.OpenAIAPIKey != "" || got.EnvCount != 0 {
			t.Fatalf("call %d host env leaked: key=%q env_count=%d", call, got.OpenAIAPIKey, got.EnvCount)
		}
		if got.ArgsCount != 0 {
			t.Fatalf("call %d host args leaked: args_count=%d", call, got.ArgsCount)
		}
		if got.RequestVersion != plugin.ProtocolVersion {
			t.Fatalf("call %d request_version = %d, want %d", call, got.RequestVersion, plugin.ProtocolVersion)
		}
	}

	// Nil/empty input normalizes cleanly to `{}`.
	outEmpty, err := tool.Execute(ctx, nil)
	if err != nil {
		t.Fatalf("Execute(nil): %v", err)
	}
	if outEmpty.IsError || !strings.Contains(outEmpty.Content, `"greeting":"hello "`) {
		t.Fatalf("unexpected empty-input output: %+v", outEmpty)
	}

	// Close is idempotent and subsequent invocations fail closed.
	if err := tool.Close(ctx); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := tool.Close(ctx); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := tool.Execute(ctx, json.RawMessage(`{"mode":"echo","name":"Ada"}`)); err == nil {
		t.Fatal("expected Execute after Close to fail closed, got nil")
	}
}

func TestWasmToolDomainError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tool, err := wasmplugin.NewWasmTool(ctx, buildTestWasm(t, ""), 0)
	if err != nil {
		t.Fatalf("NewWasmTool: %v", err)
	}
	defer func() { _ = tool.Close(ctx) }()

	out, err := tool.Execute(ctx, json.RawMessage(`{"mode":"domain_error"}`))
	if err != nil {
		t.Fatalf("expected recoverable domain error (nil err), got %v", err)
	}
	if !out.IsError || out.Content != "invalid item" {
		t.Fatalf("got %+v, want IsError=true Content=%q", out, "invalid item")
	}
}

func TestWasmToolFailClosedModes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	describeCases := []struct {
		mode string
		opts []wasmplugin.Option
	}{
		{mode: "unknown_access"},
		{mode: "empty_name"},
		{mode: "nil_schema"},
		{mode: "not_ok"},
		{mode: "nil_manifest"},
		{mode: "hang", opts: []wasmplugin.Option{wasmplugin.WithTimeout(250 * time.Millisecond)}},
		{mode: "oversized", opts: []wasmplugin.Option{wasmplugin.WithMaxOutputBytes(1024)}},
	}
	for _, tc := range describeCases {
		t.Run("describe/"+tc.mode, func(t *testing.T) {
			t.Parallel()
			wasmBytes := buildTestWasm(t, tc.mode)
			if tool, err := wasmplugin.NewWasmTool(ctx, wasmBytes, 0, tc.opts...); err == nil {
				_ = tool.Close(ctx)
				t.Fatalf("expected NewWasmTool to fail closed for mode %s", tc.mode)
			}
		})
	}

	// Default-option execute failure modes share one precompiled WasmTool instance
	// (each Execute still instantiates a fresh anonymous Wasm module).
	defaultWasm := buildTestWasm(t, "")
	defaultTool, err := wasmplugin.NewWasmTool(ctx, defaultWasm, 0)
	if err != nil {
		t.Fatalf("NewWasmTool(default): %v", err)
	}
	t.Cleanup(func() { _ = defaultTool.Close(ctx) })

	executeCases := []struct {
		mode    string
		wantSub string
		maxOut  int
	}{
		{mode: "infra_error", wantSub: "backend unavailable"},
		{mode: "nil_output", wantSub: "without output"},
		{mode: "bad_json", wantSub: "decode plugin response"},
		{mode: "bad_version", wantSub: "protocol version"},
		{mode: "trailing_json", wantSub: "trailing data"},
		{mode: "oversized_stdout", wantSub: "exceeded limit", maxOut: 1024},
		{mode: "oversized_stderr_fail", wantSub: "wasm plugin failed", maxOut: 2048},
		{mode: "memory_bomb", wantSub: "wasm plugin failed"},
		{mode: "panic_trap", wantSub: "wasm plugin failed"},
		{mode: "exit_nonzero", wantSub: "fatal wasm failure on stderr"},
	}
	for _, tc := range executeCases {
		t.Run("execute/"+tc.mode, func(t *testing.T) {
			t.Parallel()
			tool := defaultTool
			if tc.maxOut > 0 {
				var cErr error
				tool, cErr = wasmplugin.NewWasmTool(ctx, defaultWasm, 0, wasmplugin.WithMaxOutputBytes(tc.maxOut))
				if cErr != nil {
					t.Fatalf("NewWasmTool(%s): %v", tc.mode, cErr)
				}
				defer func() { _ = tool.Close(ctx) }()
			}

			_, err := tool.Execute(ctx, json.RawMessage(`{"mode":"`+tc.mode+`"}`))
			if err == nil {
				t.Fatalf("expected Execute(%s) to fail closed, got nil", tc.mode)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestWasmToolInfiniteLoopTimeoutAndOuterCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wasmBytes := buildTestWasm(t, "")

	// Inner timeout expires while outer ctx is live -> recoverable ToolOutput{IsError: true}.
	tool, err := wasmplugin.NewWasmTool(ctx, wasmBytes, 0, wasmplugin.WithTimeout(300*time.Millisecond))
	if err != nil {
		t.Fatalf("NewWasmTool: %v", err)
	}
	defer func() { _ = tool.Close(ctx) }()

	start := time.Now()
	out, err := tool.Execute(ctx, json.RawMessage(`{"mode":"infinite_loop"}`))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("expected recoverable timeout ToolOutput, got err=%v", err)
	}
	if !out.IsError || out.Content != "wasm plugin timed out" {
		t.Fatalf("got %+v, want IsError=true Content=%q", out, "wasm plugin timed out")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("infinite loop timeout took too long: %s", elapsed)
	}

	// Outer context deadline must return context.DeadlineExceeded.
	longTool, err := wasmplugin.NewWasmTool(ctx, wasmBytes, 0, wasmplugin.WithTimeout(15*time.Second))
	if err != nil {
		t.Fatalf("NewWasmTool(long): %v", err)
	}
	defer func() { _ = longTool.Close(ctx) }()

	cancelCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_, err = longTool.Execute(cancelCtx, json.RawMessage(`{"mode":"infinite_loop"}`))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on outer deadline, got %v", err)
	}
}

func TestWasmToolConcurrentExecution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tool, err := wasmplugin.NewWasmTool(ctx, buildTestWasm(t, ""), 0)
	if err != nil {
		t.Fatalf("NewWasmTool: %v", err)
	}
	defer func() { _ = tool.Close(ctx) }()

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := fmt.Sprintf("Ada-%d", id)
			out, err := tool.Execute(ctx, json.RawMessage(fmt.Sprintf(`{"mode":"echo","name":%q}`, name)))
			if err != nil {
				errs <- fmt.Errorf("worker %d execute: %w", id, err)
				return
			}
			if out.IsError {
				errs <- fmt.Errorf("worker %d domain error: %s", id, out.Content)
				return
			}
			var got struct {
				Greeting        string `json:"greeting"`
				InvocationCount int    `json:"invocation_count"`
			}
			if err := json.Unmarshal([]byte(out.Content), &got); err != nil {
				errs <- fmt.Errorf("worker %d unmarshal: %w", id, err)
				return
			}
			if got.Greeting != "hello "+name || got.InvocationCount != 1 {
				errs <- fmt.Errorf("worker %d unexpected result: %+v", id, got)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestWasmVerifierPassFailSpoofAndFailClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wasmBytes := buildTestWasm(t, "")

	facts := store.NewMemoryFactStore()
	if err := facts.Append(ctx, agentloops.Fact{
		ID:         "fact-1",
		Subject:    "Ada",
		Predicate:  "role",
		Object:     "engineer",
		Source:     "directory",
		ObservedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}); err != nil {
		t.Fatalf("Append fact: %v", err)
	}

	v, err := wasmplugin.NewWasmVerifier(ctx, wasmBytes, wasmplugin.WithTimeout(5*time.Second))
	if err != nil {
		t.Fatalf("NewWasmVerifier: %v", err)
	}

	if v.Name() != "citation_check" {
		t.Fatalf("Name() = %q, want %q", v.Name(), "citation_check")
	}

	// Passing verdict with cited facts queried from FactReader.
	verdict, err := v.Verify(ctx, agentloops.Artifact{
		Format:    "text",
		Content:   "Ada is an engineer.",
		Citations: []string{"fact-1"},
	}, facts)
	if err != nil {
		t.Fatalf("Verify(pass): %v", err)
	}
	if !verdict.Passed || verdict.Verifier != "citation_check" || !strings.Contains(verdict.Summary, "1 fact") {
		t.Fatalf("unexpected passing verdict: %+v", verdict)
	}

	// Missing citation returns a failing verdict.
	missingVerdict, err := v.Verify(ctx, agentloops.Artifact{
		Format:    "text",
		Content:   "Uncited claim.",
		Citations: []string{"fact-missing"},
	}, facts)
	if err != nil {
		t.Fatalf("Verify(missing): %v", err)
	}
	if missingVerdict.Passed || len(missingVerdict.Issues) != 1 || missingVerdict.Issues[0].EvidenceRef != "fact-missing" {
		t.Fatalf("unexpected missing-fact verdict: %+v", missingVerdict)
	}

	// Spoofed verifier name in guest response must be pinned to v.Name().
	spoofVerdict, err := v.Verify(ctx, agentloops.Artifact{
		Format:   "text",
		Content:  "body",
		Metadata: map[string]string{"mode": "spoof_name"},
	}, nil)
	if err != nil {
		t.Fatalf("Verify(spoof): %v", err)
	}
	if spoofVerdict.Passed || spoofVerdict.Verifier != "citation_check" || len(spoofVerdict.Issues) != 1 {
		t.Fatalf("unexpected spoofed verdict (must pin Verifier name): %+v", spoofVerdict)
	}

	// Describe-time verifier failure modes.
	for _, mode := range []string{"verifier_empty_name", "verifier_not_ok", "verifier_nil_manifest"} {
		t.Run("describe/"+mode, func(t *testing.T) {
			t.Parallel()
			if bad, err := wasmplugin.NewWasmVerifier(ctx, buildTestWasm(t, mode)); err == nil {
				_ = bad.Close(ctx)
				t.Fatalf("expected NewWasmVerifier(%s) to fail closed", mode)
			}
		})
	}

	// Verify-time fail-closed modes (errors, timeout, oversized output, trap, non-zero exit).
	t.Run("verify_fail_closed", func(t *testing.T) {
		for _, tc := range []struct {
			mode    string
			timeout time.Duration
			maxOut  int
		}{
			{mode: "infra_error"},
			{mode: "nil_verdict"},
			{mode: "infinite_loop", timeout: 300 * time.Millisecond},
			{mode: "oversized_stdout", maxOut: 1024},
			{mode: "memory_bomb"},
			{mode: "panic_trap"},
			{mode: "exit_nonzero"},
		} {
			t.Run(tc.mode, func(t *testing.T) {
				t.Parallel()
				fv := v
				if tc.timeout > 0 || tc.maxOut > 0 {
					var opts []wasmplugin.Option
					if tc.timeout > 0 {
						opts = append(opts, wasmplugin.WithTimeout(tc.timeout))
					}
					if tc.maxOut > 0 {
						opts = append(opts, wasmplugin.WithMaxOutputBytes(tc.maxOut))
					}
					var cErr error
					fv, cErr = wasmplugin.NewWasmVerifier(ctx, wasmBytes, opts...)
					if cErr != nil {
						t.Fatalf("NewWasmVerifier(%s): %v", tc.mode, cErr)
					}
					defer func() { _ = fv.Close(ctx) }()
				}

				_, err := fv.Verify(ctx, agentloops.Artifact{
					Format:   "text",
					Content:  "x",
					Metadata: map[string]string{"mode": tc.mode},
				}, nil)
				if err == nil {
					t.Fatalf("expected Verify(%s) to fail closed, got nil", tc.mode)
				}
			})
		}
	})

	// Close is idempotent and subsequent Verify fails closed (runs after parallel subtests finish).
	t.Cleanup(func() {
		if err := v.Close(ctx); err != nil {
			t.Errorf("first Close: %v", err)
		}
		if err := v.Close(ctx); err != nil {
			t.Errorf("second Close: %v", err)
		}
		if _, err := v.Verify(ctx, agentloops.Artifact{Format: "text", Content: "x"}, nil); err == nil {
			t.Error("expected Verify after Close to fail closed, got nil")
		}
	})
}

type failingFactReader struct{}

func (failingFactReader) Query(context.Context, agentloops.FactQuery) ([]agentloops.Fact, error) {
	return nil, errors.New("fact store unavailable")
}

func TestWasmVerifierPropagatesFactQueryError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	v, err := wasmplugin.NewWasmVerifier(ctx, buildTestWasm(t, ""))
	if err != nil {
		t.Fatalf("NewWasmVerifier: %v", err)
	}
	defer func() { _ = v.Close(ctx) }()

	_, err = v.Verify(ctx, agentloops.Artifact{
		Format:    "text",
		Content:   "claim",
		Citations: []string{"fact-1"},
	}, failingFactReader{})
	if err == nil || !strings.Contains(err.Error(), "fact store unavailable") {
		t.Fatalf("expected fact query error, got %v", err)
	}
}

func TestWasmOptionAndInputValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	validWasm := buildTestWasm(t, "")

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	cases := []struct {
		name string
		ctx  context.Context
		wasm []byte
		opts []wasmplugin.Option
	}{
		{name: "nil context", ctx: nil, wasm: validWasm},
		{name: "canceled context", ctx: canceledCtx, wasm: validWasm},
		{name: "empty wasm bytes", ctx: ctx, wasm: nil},
		{name: "invalid wasm bytes", ctx: ctx, wasm: []byte("not-a-wasm-binary")},
		{name: "zero timeout", ctx: ctx, wasm: validWasm, opts: []wasmplugin.Option{wasmplugin.WithTimeout(0)}},
		{name: "negative timeout", ctx: ctx, wasm: validWasm, opts: []wasmplugin.Option{wasmplugin.WithTimeout(-time.Second)}},
		{name: "zero max output", ctx: ctx, wasm: validWasm, opts: []wasmplugin.Option{wasmplugin.WithMaxOutputBytes(0)}},
		{name: "negative max output", ctx: ctx, wasm: validWasm, opts: []wasmplugin.Option{wasmplugin.WithMaxOutputBytes(-1)}},
		{name: "zero max memory pages", ctx: ctx, wasm: validWasm, opts: []wasmplugin.Option{wasmplugin.WithMaxMemoryPages(0)}},
	}

	for _, tc := range cases {
		t.Run("tool/"+tc.name, func(t *testing.T) {
			if tool, err := wasmplugin.NewWasmTool(tc.ctx, tc.wasm, 0, tc.opts...); err == nil {
				_ = tool.Close(ctx)
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
		t.Run("verifier/"+tc.name, func(t *testing.T) {
			if v, err := wasmplugin.NewWasmVerifier(tc.ctx, tc.wasm, tc.opts...); err == nil {
				_ = v.Close(ctx)
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}
