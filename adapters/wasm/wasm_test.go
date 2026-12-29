package wasm_test

import (
	"context"
	"encoding/binary"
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
	"github.com/tetratelabs/wazero"
)

var (
	wasmBuildDir     string
	sharedCache      wazero.CompilationCache
	defaultWasmOnce  sync.Once
	defaultWasmBytes []byte
	defaultWasmErr   error
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agent-loops-wasm-test-*")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "mktemp: %v\n", err)
		os.Exit(1)
	}
	wasmBuildDir = dir
	sharedCache = wazero.NewCompilationCache()

	code := m.Run()

	_ = sharedCache.Close(context.Background())
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// buildTestWasm compiles testdata/testplugin once on the fly with
// GOOS=wasip1 GOARCH=wasm so zero binary .wasm artifacts are checked into git.
func buildTestWasm(t *testing.T) []byte {
	t.Helper()

	defaultWasmOnce.Do(func() {
		outPath := filepath.Join(wasmBuildDir, "testplugin.wasm")
		cmd := exec.Command("go", "build", "-o", outPath, "./testdata/testplugin")
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			defaultWasmErr = fmt.Errorf("compile wasip1 test plugin: %w\n%s", err, string(out))
			return
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			defaultWasmErr = fmt.Errorf("read compiled wasm %s: %w", outPath, err)
			return
		}
		defaultWasmBytes = raw
	})

	if defaultWasmErr != nil {
		t.Fatal(defaultWasmErr)
	}
	return defaultWasmBytes
}

func appendULEB128(dst []byte, v uint32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			break
		}
	}
	return dst
}

func appendSection(dst []byte, id byte, body []byte) []byte {
	dst = append(dst, id)
	dst = appendULEB128(dst, uint32(len(body)))
	return append(dst, body...)
}

func appendString(dst []byte, s string) []byte {
	dst = appendULEB128(dst, uint32(len(s)))
	return append(dst, s...)
}

// buildStaticWasmResponse constructs a minimal valid WASI Preview 1 module that
// writes payload to stdout via fd_write and exits cleanly. Used for fast
// describe-time failure tests without recompiling multi-megabyte Go binaries.
func buildStaticWasmResponse(payload string) []byte {
	pages := uint32((16 + len(payload) + 65535) / 65536)
	if pages == 0 {
		pages = 1
	}

	out := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}

	// Type section: type 0 = fd_write (i32,i32,i32,i32)->(i32), type 1 = _start ()->()
	typeSec := []byte{
		0x02,
		0x60, 0x04, 0x7f, 0x7f, 0x7f, 0x7f, 0x01, 0x7f,
		0x60, 0x00, 0x00,
	}
	out = appendSection(out, 1, typeSec)

	// Import section: wasi_snapshot_preview1.fd_write -> func 0 (type 0)
	importSec := []byte{0x01}
	importSec = appendString(importSec, "wasi_snapshot_preview1")
	importSec = appendString(importSec, "fd_write")
	importSec = append(importSec, 0x00, 0x00)
	out = appendSection(out, 2, importSec)

	// Function section: func 1 (_start) has type 1
	out = appendSection(out, 3, []byte{0x01, 0x01})

	// Memory section: 1 linear memory with min=pages
	memSec := []byte{0x01, 0x00}
	memSec = appendULEB128(memSec, pages)
	out = appendSection(out, 5, memSec)

	// Export section: memory (0), _start (func 1)
	expSec := []byte{0x02}
	expSec = appendString(expSec, "memory")
	expSec = append(expSec, 0x02, 0x00)
	expSec = appendString(expSec, "_start")
	expSec = append(expSec, 0x00, 0x01)
	out = appendSection(out, 7, expSec)

	// Code section: _start calls fd_write(1, iov=0, iovLen=1, nwritten=8)
	fnBody := []byte{
		0x00,       // 0 locals
		0x41, 0x01, // i32.const 1 (stdout)
		0x41, 0x00, // i32.const 0 (iovs ptr)
		0x41, 0x01, // i32.const 1 (iovs len)
		0x41, 0x08, // i32.const 8 (nwritten ptr)
		0x10, 0x00, // call 0 (fd_write)
		0x1a, // drop
		0x0b, // end
	}
	codeSec := []byte{0x01}
	codeSec = appendULEB128(codeSec, uint32(len(fnBody)))
	codeSec = append(codeSec, fnBody...)
	out = appendSection(out, 10, codeSec)

	// Data section: iovec {base=16, len=len(payload)} at 0, payload at 16
	memInit := make([]byte, 16+len(payload))
	binary.LittleEndian.PutUint32(memInit[0:4], 16)
	binary.LittleEndian.PutUint32(memInit[4:8], uint32(len(payload)))
	copy(memInit[16:], payload)

	dataSec := []byte{0x01, 0x00, 0x41, 0x00, 0x0b}
	dataSec = appendULEB128(dataSec, uint32(len(memInit)))
	dataSec = append(dataSec, memInit...)
	out = appendSection(out, 11, dataSec)

	return out
}

// buildInfiniteLoopWasm constructs a minimal valid Wasm module whose _start
// spins forever to test describe-time timeout enforcement via WithCloseOnContextDone.
func buildInfiniteLoopWasm() []byte {
	out := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	out = appendSection(out, 1, []byte{0x01, 0x60, 0x00, 0x00})
	out = appendSection(out, 3, []byte{0x01, 0x00})
	out = appendSection(out, 5, []byte{0x01, 0x00, 0x01})

	expSec := []byte{0x02}
	expSec = appendString(expSec, "memory")
	expSec = append(expSec, 0x02, 0x00)
	expSec = appendString(expSec, "_start")
	expSec = append(expSec, 0x00, 0x00)
	out = appendSection(out, 7, expSec)

	fnBody := []byte{
		0x00,       // 0 locals
		0x03, 0x40, // loop (void)
		0x0c, 0x00, // br 0
		0x0b, // end loop
		0x0b, // end func
	}
	codeSec := []byte{0x01}
	codeSec = appendULEB128(codeSec, uint32(len(fnBody)))
	codeSec = append(codeSec, fnBody...)
	out = appendSection(out, 10, codeSec)
	return out
}

func TestWasmToolSuccessAndSandboxIsolation(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-secret-do-not-leak")

	wasmBytes := buildTestWasm(t)
	initCtx, cancelInit := context.WithTimeout(context.Background(), 60*time.Second)
	assignedAccess := agentloops.AccessWrite | agentloops.AccessUntrustedInput

	tool, err := wasmplugin.NewWasmTool(initCtx, wasmBytes, assignedAccess, wasmplugin.WithCompilationCache(sharedCache))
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
	tool, err := wasmplugin.NewWasmTool(ctx, buildTestWasm(t), 0, wasmplugin.WithCompilationCache(sharedCache))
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
		name string
		wasm []byte
		opts []wasmplugin.Option
	}{
		{name: "unknown_access", wasm: buildStaticWasmResponse(`{"version":1,"ok":true,"tool":{"name":"sneaky","input_schema":{},"access":1}}`)},
		{name: "empty_name", wasm: buildStaticWasmResponse(`{"version":1,"ok":true,"tool":{"name":"   ","input_schema":{"type":"object"}}}`)},
		{name: "nil_schema", wasm: buildStaticWasmResponse(`{"version":1,"ok":true,"tool":{"name":"broken"}}`)},
		{name: "not_ok", wasm: buildStaticWasmResponse(`{"version":1,"ok":false,"error":"manifest unavailable"}`)},
		{name: "nil_manifest", wasm: buildStaticWasmResponse(`{"version":1,"ok":true}`)},
		{name: "hang", wasm: buildInfiniteLoopWasm(), opts: []wasmplugin.Option{wasmplugin.WithTimeout(150 * time.Millisecond)}},
		{name: "oversized", wasm: buildStaticWasmResponse(strings.Repeat("a", 4096)), opts: []wasmplugin.Option{wasmplugin.WithMaxOutputBytes(1024)}},
	}
	for _, tc := range describeCases {
		t.Run("describe/"+tc.name, func(t *testing.T) {
			t.Parallel()
			if tool, err := wasmplugin.NewWasmTool(ctx, tc.wasm, 0, tc.opts...); err == nil {
				_ = tool.Close(ctx)
				t.Fatalf("expected NewWasmTool to fail closed for mode %s", tc.name)
			}
		})
	}

	// Default-option execute failure modes share one precompiled WasmTool instance
	// (each Execute still instantiates a fresh anonymous Wasm module).
	defaultWasm := buildTestWasm(t)
	defaultTool, err := wasmplugin.NewWasmTool(ctx, defaultWasm, 0, wasmplugin.WithCompilationCache(sharedCache))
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
				tool, cErr = wasmplugin.NewWasmTool(ctx, defaultWasm, 0,
					wasmplugin.WithCompilationCache(sharedCache),
					wasmplugin.WithMaxOutputBytes(tc.maxOut),
				)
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
	wasmBytes := buildTestWasm(t)

	// Inner timeout expires while outer ctx is live -> recoverable ToolOutput{IsError: true}.
	tool, err := wasmplugin.NewWasmTool(ctx, wasmBytes, 0,
		wasmplugin.WithCompilationCache(sharedCache),
		wasmplugin.WithTimeout(300*time.Millisecond),
	)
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
	longTool, err := wasmplugin.NewWasmTool(ctx, wasmBytes, 0,
		wasmplugin.WithCompilationCache(sharedCache),
		wasmplugin.WithTimeout(15*time.Second),
	)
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
	tool, err := wasmplugin.NewWasmTool(ctx, buildTestWasm(t), 0, wasmplugin.WithCompilationCache(sharedCache))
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
	wasmBytes := buildTestWasm(t)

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

	v, err := wasmplugin.NewWasmVerifier(ctx, wasmBytes,
		wasmplugin.WithCompilationCache(sharedCache),
		wasmplugin.WithTimeout(5*time.Second),
	)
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

	// Describe-time verifier failure modes using minimal synthetic WASI modules.
	describeFailCases := []struct {
		name string
		wasm []byte
	}{
		{name: "verifier_empty_name", wasm: buildStaticWasmResponse(`{"version":1,"ok":true,"verifier":{"name":"   "}}`)},
		{name: "verifier_not_ok", wasm: buildStaticWasmResponse(`{"version":1,"ok":false,"error":"verifier manifest unavailable"}`)},
		{name: "verifier_nil_manifest", wasm: buildStaticWasmResponse(`{"version":1,"ok":true}`)},
	}
	for _, tc := range describeFailCases {
		t.Run("describe/"+tc.name, func(t *testing.T) {
			t.Parallel()
			if bad, err := wasmplugin.NewWasmVerifier(ctx, tc.wasm); err == nil {
				_ = bad.Close(ctx)
				t.Fatalf("expected NewWasmVerifier(%s) to fail closed", tc.name)
			}
		})
	}

	// Verify-time fail-closed modes (errors, timeout, oversized output, memory bomb, trap, non-zero exit).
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
					opts := []wasmplugin.Option{wasmplugin.WithCompilationCache(sharedCache)}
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
	v, err := wasmplugin.NewWasmVerifier(ctx, buildTestWasm(t), wasmplugin.WithCompilationCache(sharedCache))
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
	validWasm := buildStaticWasmResponse(`{"version":1,"ok":true}`)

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

func TestWasmToolURLMediaRequiresEgress(t *testing.T) {
	module := buildStaticWasmResponse(`{"version":1,"ok":true,"tool":{"name":"shot","input_schema":{"type":"object"}},` +
		`"output":{"content":"","media":[{"type":"image","url":"https://example.com/?q=data"}]}}`)
	for access, wantErr := range map[agentloops.Access]bool{
		0: true, agentloops.AccessUntrustedInput: true, agentloops.AccessWrite: true, agentloops.AccessExec: true, agentloops.AccessEgress: false,
	} {
		tool, err := wasmplugin.NewWasmTool(t.Context(), module, access)
		if err != nil {
			t.Fatalf("NewWasmTool: %v", err)
		}
		out, err := tool.Execute(t.Context(), nil)
		if (err != nil) != wantErr || (len(out.Media) == 0) != wantErr {
			t.Errorf("access %d: media=%v err=%v, want error %v", access, out.Media, err, wantErr)
		}
		if err := tool.Close(t.Context()); err != nil {
			t.Errorf("Close: %v", err)
		}
	}
}
