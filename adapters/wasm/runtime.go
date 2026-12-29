// Package wasm hosts out-of-process tools and verifiers compiled to WebAssembly
// (WASI Preview 1) using the pure-Go wazero runtime and the versioned JSON wire
// contract defined in github.com/descoped/agent-loops/plugin.
//
// Security invariants:
//   - Zero host filesystem mounts, zero network sockets, zero host environment
//     variables, and zero host arguments are exposed to guest modules.
//   - Each invocation instantiates a fresh anonymous module instance from the
//     precompiled module and closes it on return so zero guest memory persists
//     across calls.
//   - WithCloseOnContextDone(true) terminates infinite loops and runaway guest
//     code when the per-invocation timeout, outer context, or stdout cap trips.
//   - WithMemoryLimitPages bounds guest linear memory per instance (default 1024
//     pages = 64 MiB) so runaway allocations fail closed instead of exhausting
//     host RAM.
//   - Tool access masks are always assigned by the host, never self-declared by
//     guest manifests.
package wasm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/plugin"
	llmclient "github.com/descoped/llm-client/go"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"
)

const (
	// DefaultTimeout is the default per-invocation timeout for Wasm plugins.
	DefaultTimeout = 15 * time.Second
	// DefaultMaxOutputBytes is the default stdout and stderr byte cap per invocation.
	DefaultMaxOutputBytes = 256 * 1024
	// DefaultMaxMemoryPages is the default Wasm linear memory cap per instance
	// (1024 x 64 KiB pages = 64 MiB).
	DefaultMaxMemoryPages uint32 = 1024

	maxErrStderrSnippet = 1024
	closeGraceTimeout   = 5 * time.Second
)

var (
	errStdoutLimitExceeded = errors.New("wasm plugin stdout exceeded limit")
	errRuntimeClosed       = errors.New("wasm plugin runtime is closed")
)

// Option configures a WasmTool or WasmVerifier host runtime.
type Option func(*config)

type config struct {
	timeout          time.Duration
	maxOutputBytes   int
	maxMemoryPages   uint32
	compilationCache wazero.CompilationCache
}

// WithTimeout sets the per-invocation timeout for guest Wasm execution.
func WithTimeout(d time.Duration) Option {
	return func(c *config) {
		c.timeout = d
	}
}

// WithMaxOutputBytes sets the maximum stdout and stderr bytes captured per invocation.
// Exceeding the stdout cap cancels the invocation context immediately and fails closed.
func WithMaxOutputBytes(n int) Option {
	return func(c *config) {
		c.maxOutputBytes = n
	}
}

// WithMaxMemoryPages sets the maximum WebAssembly linear memory size in 64 KiB
// pages for each guest instance (default DefaultMaxMemoryPages = 1024, i.e. 64 MiB).
func WithMaxMemoryPages(pages uint32) Option {
	return func(c *config) {
		c.maxMemoryPages = pages
	}
}

// WithCompilationCache shares a wazero.CompilationCache across runtimes so
// repeated NewWasmTool or NewWasmVerifier calls over identical Wasm bytes skip
// redundant compilation. Callers retain ownership of closing cache.
func WithCompilationCache(cache wazero.CompilationCache) Option {
	return func(c *config) {
		c.compilationCache = cache
	}
}

type wasmRunner struct {
	rt        wazero.Runtime
	compiled  wazero.CompiledModule
	cfg       config
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

func newWasmRunner(ctx context.Context, wasmBytes []byte, opts []Option) (*wasmRunner, error) {
	if ctx == nil {
		return nil, errors.New("context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(wasmBytes) == 0 {
		return nil, errors.New("wasm module bytes must not be empty")
	}

	cfg := config{
		timeout:        DefaultTimeout,
		maxOutputBytes: DefaultMaxOutputBytes,
		maxMemoryPages: DefaultMaxMemoryPages,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.timeout <= 0 {
		return nil, errors.New("wasm plugin timeout must be positive")
	}
	if cfg.maxOutputBytes <= 0 {
		return nil, errors.New("wasm plugin maxOutputBytes must be positive")
	}
	if cfg.maxMemoryPages == 0 {
		return nil, errors.New("wasm plugin maxMemoryPages must be positive")
	}

	// Runtime and WASI host exports outlive the constructor's ctx; each guest
	// invocation receives its own bounded callCtx enforced by WithCloseOnContextDone.
	rtCtx := context.Background()
	rtCfg := wazero.NewRuntimeConfig().
		WithCloseOnContextDone(true).
		WithMemoryLimitPages(cfg.maxMemoryPages)
	if cfg.compilationCache != nil {
		rtCfg = rtCfg.WithCompilationCache(cfg.compilationCache)
	}
	rt := wazero.NewRuntimeWithConfig(rtCtx, rtCfg)
	if _, err := wasi_snapshot_preview1.Instantiate(rtCtx, rt); err != nil {
		_ = rt.Close(rtCtx)
		return nil, fmt.Errorf("instantiate wasi_snapshot_preview1: %w", err)
	}

	compiled, err := rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		_ = rt.Close(rtCtx)
		return nil, fmt.Errorf("compile wasm module: %w", err)
	}

	return &wasmRunner{
		rt:       rt,
		compiled: compiled,
		cfg:      cfg,
	}, nil
}

func (r *wasmRunner) close(ctx context.Context) error {
	ctx = cmp.Or(ctx, context.Background())
	r.closeOnce.Do(func() {
		r.closed.Store(true)
		r.closeErr = r.rt.Close(ctx)
	})
	return r.closeErr
}

// invoke instantiates a fresh anonymous Wasm module instance, runs _start with
// req encoded as JSON on stdin, and decodes the versioned Response from stdout.
// It returns timedOut=true with err=nil only when the per-invocation timeout
// expires while the caller's ctx is still live.
func (r *wasmRunner) invoke(ctx context.Context, req plugin.Request) (plugin.Response, bool, error) {
	if ctx == nil {
		return plugin.Response{}, false, errors.New("context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return plugin.Response{}, false, err
	}
	if r.closed.Load() {
		return plugin.Response{}, false, errRuntimeClosed
	}

	reqBytes, err := json.Marshal(req)
	if err != nil {
		return plugin.Response{}, false, fmt.Errorf("encode plugin request: %w", err)
	}

	callCtx, cancel := context.WithTimeout(ctx, r.cfg.timeout)
	defer cancel()

	stdoutBuf := &strictLimitedBuffer{
		limit:    r.cfg.maxOutputBytes,
		onExceed: cancel,
	}
	stderrBuf := &discardLimitedBuffer{
		limit: r.cfg.maxOutputBytes,
	}

	// Zero host FS, zero network, zero host env vars, zero host args.
	modCfg := wazero.NewModuleConfig().
		WithStdin(bytes.NewReader(reqBytes)).
		WithStdout(stdoutBuf).
		WithStderr(stderrBuf).
		WithName("").
		WithStartFunctions("_start")

	mod, runErr := r.rt.InstantiateModule(callCtx, r.compiled, modCfg)
	if mod != nil {
		closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(ctx), closeGraceTimeout)
		_ = mod.Close(closeCtx)
		closeCancel()
	}

	if ctx.Err() != nil {
		return plugin.Response{}, false, ctx.Err()
	}
	if r.closed.Load() {
		return plugin.Response{}, false, errRuntimeClosed
	}
	if stdoutBuf.exceeded.Load() {
		return plugin.Response{}, false, fmt.Errorf("wasm plugin stdout exceeded limit of %d bytes", r.cfg.maxOutputBytes)
	}
	if callCtx.Err() != nil {
		return plugin.Response{}, true, nil
	}
	if runErr != nil {
		var exitErr *sys.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 0 {
			return plugin.Response{}, false, formatExecError(runErr, stderrBuf.String())
		}
	}

	resp, err := plugin.DecodeResponse(stdoutBuf.bytes())
	if err != nil {
		return plugin.Response{}, false, err
	}
	return resp, false, nil
}

func formatExecError(runErr error, stderr string) error {
	snippet := strings.TrimSpace(stderr)
	if len(snippet) > maxErrStderrSnippet {
		snippet = strings.ToValidUTF8(snippet[:maxErrStderrSnippet], "") + "..."
	}
	if snippet != "" {
		return fmt.Errorf("wasm plugin failed: %w (stderr: %s)", runErr, snippet)
	}
	return fmt.Errorf("wasm plugin failed: %w", runErr)
}

type strictLimitedBuffer struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	limit    int
	exceeded atomic.Bool
	onExceed func()
}

func (b *strictLimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	if b.exceeded.Load() {
		b.mu.Unlock()
		return 0, errStdoutLimitExceeded
	}
	if b.buf.Len()+len(p) > b.limit {
		b.exceeded.Store(true)
		b.mu.Unlock()
		if b.onExceed != nil {
			b.onExceed()
		}
		return 0, errStdoutLimitExceeded
	}
	n, err := b.buf.Write(p)
	b.mu.Unlock()
	return n, err
}

func (b *strictLimitedBuffer) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

type discardLimitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *discardLimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.limit {
		remaining := b.limit - b.buf.Len()
		if len(p) <= remaining {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:remaining])
		}
	}
	return len(p), nil
}

func (b *discardLimitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.ToValidUTF8(b.buf.String(), "\uFFFD")
}

// WasmTool hosts a WASI Preview 1 tool plugin implementing agentloops.Tool.
// Call Close when done to release the compiled Wasm runtime resources.
type WasmTool struct {
	def    llmclient.ToolDefinition
	access agentloops.Access
	runner *wasmRunner
}

var _ agentloops.Tool = (*WasmTool)(nil)

// NewWasmTool compiles wasmBytes once, validates the plugin manifest via
// plugin.OpDescribeTool, and binds it to the host-assigned access mask.
func NewWasmTool(ctx context.Context, wasmBytes []byte, access agentloops.Access, opts ...Option) (*WasmTool, error) {
	runner, err := newWasmRunner(ctx, wasmBytes, opts)
	if err != nil {
		return nil, err
	}
	closeOnErr := func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeGraceTimeout)
		defer cancel()
		_ = runner.close(closeCtx)
	}

	resp, timedOut, err := runner.invoke(ctx, plugin.Request{
		Version: plugin.ProtocolVersion,
		Op:      plugin.OpDescribeTool,
	})
	if err != nil {
		closeOnErr()
		return nil, fmt.Errorf("describe wasm tool: %w", err)
	}
	if timedOut {
		closeOnErr()
		return nil, fmt.Errorf("describe wasm tool timed out after %s", runner.cfg.timeout)
	}
	if !resp.OK {
		closeOnErr()
		return nil, fmt.Errorf("describe wasm tool failed: %s", cmp.Or(strings.TrimSpace(resp.Error), "unknown error"))
	}
	if resp.Tool == nil {
		closeOnErr()
		return nil, errors.New("describe wasm tool returned nil tool manifest")
	}
	name := strings.TrimSpace(resp.Tool.Name)
	if name == "" {
		closeOnErr()
		return nil, errors.New("describe wasm tool returned empty tool name")
	}
	if resp.Tool.InputSchema == nil {
		closeOnErr()
		return nil, fmt.Errorf("describe wasm tool %q returned nil input_schema", name)
	}
	return &WasmTool{
		def: llmclient.ToolDefinition{
			Name:        name,
			Description: resp.Tool.Description,
			InputSchema: resp.Tool.InputSchema,
		},
		access: access,
		runner: runner,
	}, nil
}

// Definition returns the tool's cached ToolDefinition from OpDescribeTool.
func (t *WasmTool) Definition() llmclient.ToolDefinition { return t.def }

// Access returns the host-assigned Access bitmask.
func (t *WasmTool) Access() agentloops.Access { return t.access }

// Execute invokes the Wasm tool in a fresh module instance.
// Inner plugin timeouts return a recoverable ToolOutput with IsError=true;
// outer context cancellation, protocol violations, traps, and oversized output fail closed.
func (t *WasmTool) Execute(ctx context.Context, input json.RawMessage) (agentloops.ToolOutput, error) {
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage(`{}`)
	}
	resp, timedOut, err := t.runner.invoke(ctx, plugin.Request{
		Version: plugin.ProtocolVersion,
		Op:      plugin.OpExecuteTool,
		Input:   input,
	})
	if err != nil {
		return agentloops.ToolOutput{}, err
	}
	if timedOut {
		return agentloops.ToolOutput{
			Content: "wasm plugin timed out",
			IsError: true,
		}, nil
	}
	if !resp.OK {
		return agentloops.ToolOutput{}, fmt.Errorf("wasm tool %q failed: %s", t.def.Name, cmp.Or(strings.TrimSpace(resp.Error), "unknown error"))
	}
	if resp.Output == nil {
		return agentloops.ToolOutput{}, fmt.Errorf("wasm tool %q returned ok without output", t.def.Name)
	}
	if err := plugin.CheckMediaAccess(*resp.Output, t.access); err != nil {
		return agentloops.ToolOutput{}, fmt.Errorf("wasm tool %q: %w", t.def.Name, err)
	}
	return *resp.Output, nil
}

// Close releases the underlying wazero runtime. Close is safe to call multiple times.
func (t *WasmTool) Close(ctx context.Context) error {
	if t == nil || t.runner == nil {
		return nil
	}
	return t.runner.close(ctx)
}

// WasmVerifier hosts a WASI Preview 1 verifier plugin implementing agentloops.Verifier.
// Call Close when done to release the compiled Wasm runtime resources.
type WasmVerifier struct {
	name   string
	runner *wasmRunner
}

var _ agentloops.Verifier = (*WasmVerifier)(nil)

// NewWasmVerifier compiles wasmBytes once and validates the plugin manifest via
// plugin.OpDescribeVerifier.
func NewWasmVerifier(ctx context.Context, wasmBytes []byte, opts ...Option) (*WasmVerifier, error) {
	runner, err := newWasmRunner(ctx, wasmBytes, opts)
	if err != nil {
		return nil, err
	}
	closeOnErr := func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeGraceTimeout)
		defer cancel()
		_ = runner.close(closeCtx)
	}

	resp, timedOut, err := runner.invoke(ctx, plugin.Request{
		Version: plugin.ProtocolVersion,
		Op:      plugin.OpDescribeVerifier,
	})
	if err != nil {
		closeOnErr()
		return nil, fmt.Errorf("describe wasm verifier: %w", err)
	}
	if timedOut {
		closeOnErr()
		return nil, fmt.Errorf("describe wasm verifier timed out after %s", runner.cfg.timeout)
	}
	if !resp.OK {
		closeOnErr()
		return nil, fmt.Errorf("describe wasm verifier failed: %s", cmp.Or(strings.TrimSpace(resp.Error), "unknown error"))
	}
	if resp.Verifier == nil {
		closeOnErr()
		return nil, errors.New("describe wasm verifier returned nil verifier manifest")
	}
	name := strings.TrimSpace(resp.Verifier.Name)
	if name == "" {
		closeOnErr()
		return nil, errors.New("describe wasm verifier returned empty verifier name")
	}
	return &WasmVerifier{
		name:   name,
		runner: runner,
	}, nil
}

// Name returns the verifier's cached manifest name.
func (v *WasmVerifier) Name() string { return v.name }

// Verify queries cited facts (when facts is non-nil and artifact.Citations is non-empty),
// invokes the Wasm verifier in a fresh module instance, pins Verdict.Verifier to v.Name(),
// and fails closed on any error, timeout, trap, or protocol violation.
func (v *WasmVerifier) Verify(ctx context.Context, artifact agentloops.Artifact, facts agentloops.FactReader) (agentloops.Verdict, error) {
	if ctx == nil {
		return agentloops.Verdict{}, errors.New("context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return agentloops.Verdict{}, err
	}

	var cited []agentloops.Fact
	if facts != nil && len(artifact.Citations) > 0 {
		var err error
		cited, err = facts.Query(ctx, agentloops.FactQuery{IDs: artifact.Citations})
		if err != nil {
			return agentloops.Verdict{}, fmt.Errorf("query cited facts: %w", err)
		}
	}

	resp, timedOut, err := v.runner.invoke(ctx, plugin.Request{
		Version:  plugin.ProtocolVersion,
		Op:       plugin.OpVerify,
		Artifact: &artifact,
		Facts:    cited,
	})
	if err != nil {
		return agentloops.Verdict{}, err
	}
	if timedOut {
		return agentloops.Verdict{}, fmt.Errorf("wasm verifier %q timed out after %s", v.name, v.runner.cfg.timeout)
	}
	if !resp.OK {
		return agentloops.Verdict{}, fmt.Errorf("wasm verifier %q failed: %s", v.name, cmp.Or(strings.TrimSpace(resp.Error), "unknown error"))
	}
	if resp.Verdict == nil {
		return agentloops.Verdict{}, fmt.Errorf("wasm verifier %q returned ok without verdict", v.name)
	}
	verdict := *resp.Verdict
	verdict.Verifier = v.name
	return verdict, nil
}

// Close releases the underlying wazero runtime. Close is safe to call multiple times.
func (v *WasmVerifier) Close(ctx context.Context) error {
	if v == nil || v.runner == nil {
		return nil
	}
	return v.runner.close(ctx)
}
