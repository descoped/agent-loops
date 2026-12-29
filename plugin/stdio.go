package plugin

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

const (
	// DefaultStdioTimeout is the default per-invocation timeout for stdio plugins.
	DefaultStdioTimeout = 30 * time.Second
	// DefaultStdioMaxOutputBytes is the default stdout/stderr byte cap for stdio plugins.
	DefaultStdioMaxOutputBytes = 256 * 1024

	maxErrStderrSnippet = 1024
)

var (
	defaultEnvAllowlist = []string{"PATH", "TMPDIR", "LANG", "LC_ALL"}

	errStdoutLimitExceeded = errors.New("plugin stdout exceeded limit")
)

// StdioOption configures a stdio subprocess plugin host.
type StdioOption func(*stdioConfig)

type stdioConfig struct {
	args           []string
	workDir        string
	timeout        time.Duration
	maxOutputBytes int
	envAllowlist   []string
	extraEnv       []string
}

// WithArgs sets fixed command-line arguments passed directly to the plugin binary.
func WithArgs(args ...string) StdioOption {
	return func(c *stdioConfig) {
		c.args = slices.Clone(args)
	}
}

// WithWorkDir sets the working directory for the plugin subprocess.
func WithWorkDir(dir string) StdioOption {
	return func(c *stdioConfig) {
		c.workDir = dir
	}
}

// WithTimeout sets the per-invocation timeout for the plugin subprocess.
func WithTimeout(d time.Duration) StdioOption {
	return func(c *stdioConfig) {
		c.timeout = d
	}
}

// WithMaxOutputBytes sets the maximum stdout and stderr bytes read per invocation.
// Plugins returning base64-encoded media blocks should raise this cap alongside
// Budget.MaxToolMediaBytes (base64 expands raw binary payloads by ~4/3).
func WithMaxOutputBytes(n int) StdioOption {
	return func(c *stdioConfig) {
		c.maxOutputBytes = n
	}
}

// WithEnvAllowlist adds environment variable names that may be inherited from
// the host process alongside the minimal default allowlist (PATH, TMPDIR, LANG, LC_ALL).
// On Windows, allowlist TEMP/TMP explicitly if plugins need a temp directory.
// Up to 1 KiB of plugin stderr may appear in process error messages, so avoid
// exposing sensitive credentials to untrusted plugins.
func WithEnvAllowlist(keys ...string) StdioOption {
	return func(c *stdioConfig) {
		c.envAllowlist = append(c.envAllowlist, keys...)
	}
}

// WithExtraEnv adds explicit KEY=VALUE pairs to the plugin subprocess environment.
// Extra entries override any inherited allowlisted variable with the same key.
// Up to 1 KiB of plugin stderr may appear in process error messages, so avoid
// passing sensitive credentials to untrusted plugins.
func WithExtraEnv(kv ...string) StdioOption {
	return func(c *stdioConfig) {
		c.extraEnv = append(c.extraEnv, kv...)
	}
}

type stdioRunner struct {
	binary string
	cfg    stdioConfig
}

func newStdioRunner(binary string, opts []StdioOption) (*stdioRunner, error) {
	if strings.TrimSpace(binary) == "" {
		return nil, errors.New("plugin binary must not be empty")
	}
	if strings.ContainsRune(binary, 0) {
		return nil, errors.New("plugin binary must not contain NUL byte")
	}
	cfg := stdioConfig{
		timeout:        DefaultStdioTimeout,
		maxOutputBytes: DefaultStdioMaxOutputBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.timeout <= 0 {
		return nil, errors.New("plugin timeout must be positive")
	}
	if cfg.maxOutputBytes <= 0 {
		return nil, errors.New("plugin maxOutputBytes must be positive")
	}
	if strings.ContainsRune(cfg.workDir, 0) {
		return nil, errors.New("plugin workDir must not contain NUL byte")
	}
	for i, arg := range cfg.args {
		if strings.ContainsRune(arg, 0) {
			return nil, fmt.Errorf("plugin arg[%d] must not contain NUL byte", i)
		}
	}
	for i, key := range cfg.envAllowlist {
		if key == "" || strings.TrimSpace(key) != key || strings.ContainsAny(key, "=\x00") {
			return nil, fmt.Errorf("plugin env allowlist[%d] %q is invalid", i, key)
		}
	}
	for i, kv := range cfg.extraEnv {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || strings.TrimSpace(k) != k || strings.ContainsRune(kv, 0) {
			return nil, fmt.Errorf("plugin extra env[%d] must be a valid KEY=VALUE pair", i)
		}
	}
	return &stdioRunner{binary: binary, cfg: cfg}, nil
}

func (r *stdioRunner) buildEnv() []string {
	keys := make([]string, 0, len(defaultEnvAllowlist)+len(r.cfg.envAllowlist)+len(r.cfg.extraEnv))
	vals := make(map[string]string, len(defaultEnvAllowlist)+len(r.cfg.envAllowlist)+len(r.cfg.extraEnv))
	set := func(k, v string) {
		if _, exists := vals[k]; !exists {
			keys = append(keys, k)
		}
		vals[k] = v
	}

	for _, k := range defaultEnvAllowlist {
		if v, ok := os.LookupEnv(k); ok {
			set(k, v)
		}
	}
	for _, k := range r.cfg.envAllowlist {
		if v, ok := os.LookupEnv(k); ok {
			set(k, v)
		}
	}
	for _, kv := range r.cfg.extraEnv {
		k, v, _ := strings.Cut(kv, "=")
		set(k, v)
	}

	// Return a non-nil slice so exec.Cmd never falls back to inheriting os.Environ().
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+vals[k])
	}
	return env
}

// invoke runs the plugin subprocess once for req.
// It returns timedOut=true with err=nil only when the per-invocation timeout
// expires while the caller's ctx is still live.
func (r *stdioRunner) invoke(ctx context.Context, req Request) (Response, bool, error) {
	if ctx == nil {
		return Response{}, false, errors.New("context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return Response{}, false, err
	}

	reqBytes, err := json.Marshal(req)
	if err != nil {
		return Response{}, false, fmt.Errorf("encode plugin request: %w", err)
	}

	cmdCtx, cancel := context.WithTimeout(ctx, r.cfg.timeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, r.binary, r.cfg.args...)
	cmd.Dir = r.cfg.workDir
	cmd.Env = r.buildEnv()
	cmd.Stdin = bytes.NewReader(reqBytes)
	setProcAttr(cmd)

	stdoutBuf := &strictLimitedBuffer{
		limit:    r.cfg.maxOutputBytes,
		onExceed: cancel,
	}
	stderrBuf := &discardLimitedBuffer{
		limit: r.cfg.maxOutputBytes,
	}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := cmd.Run()
	reapProcessGroup(cmd)
	if ctx.Err() != nil {
		return Response{}, false, ctx.Err()
	}
	if stdoutBuf.exceeded.Load() {
		return Response{}, false, fmt.Errorf("plugin stdout exceeded limit of %d bytes", r.cfg.maxOutputBytes)
	}
	if cmdCtx.Err() != nil {
		return Response{}, true, nil
	}
	if runErr != nil {
		return Response{}, false, formatExecError(runErr, stderrBuf.String())
	}

	resp, err := DecodeResponse(stdoutBuf.buf.Bytes())
	if err != nil {
		return Response{}, false, err
	}
	return resp, false, nil
}

func formatExecError(runErr error, stderr string) error {
	snippet := strings.TrimSpace(stderr)
	if len(snippet) > maxErrStderrSnippet {
		snippet = strings.ToValidUTF8(snippet[:maxErrStderrSnippet], "") + "..."
	}
	if snippet != "" {
		return fmt.Errorf("plugin process failed: %w (stderr: %s)", runErr, snippet)
	}
	return fmt.Errorf("plugin process failed: %w", runErr)
}

type strictLimitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded atomic.Bool
	onExceed func()
}

func (b *strictLimitedBuffer) Write(p []byte) (int, error) {
	if b.exceeded.Load() {
		return 0, errStdoutLimitExceeded
	}
	if b.buf.Len()+len(p) > b.limit {
		b.exceeded.Store(true)
		if b.onExceed != nil {
			b.onExceed()
		}
		return 0, errStdoutLimitExceeded
	}
	return b.buf.Write(p)
}

type discardLimitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *discardLimitedBuffer) Write(p []byte) (int, error) {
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
	return strings.ToValidUTF8(b.buf.String(), "\uFFFD")
}

// NewStdioTool validates a subprocess tool plugin via OpDescribeTool and returns
// an agentloops.Tool bound to the host-assigned access mask.
func NewStdioTool(ctx context.Context, binary string, access agentloops.Access, opts ...StdioOption) (agentloops.Tool, error) {
	runner, err := newStdioRunner(binary, opts)
	if err != nil {
		return nil, err
	}
	resp, timedOut, err := runner.invoke(ctx, Request{
		Version: ProtocolVersion,
		Op:      OpDescribeTool,
	})
	if err != nil {
		return nil, fmt.Errorf("describe plugin tool: %w", err)
	}
	if timedOut {
		return nil, fmt.Errorf("describe plugin tool timed out after %s", runner.cfg.timeout)
	}
	if !resp.OK {
		return nil, fmt.Errorf("describe plugin tool failed: %s", cmp.Or(strings.TrimSpace(resp.Error), "unknown error"))
	}
	if resp.Tool == nil {
		return nil, errors.New("describe plugin tool returned nil tool manifest")
	}
	name := strings.TrimSpace(resp.Tool.Name)
	if name == "" {
		return nil, errors.New("describe plugin tool returned empty tool name")
	}
	if resp.Tool.InputSchema == nil {
		return nil, fmt.Errorf("describe plugin tool %q returned nil input_schema", name)
	}
	return &stdioTool{
		def: llmclient.ToolDefinition{
			Name:        name,
			Description: resp.Tool.Description,
			InputSchema: resp.Tool.InputSchema,
		},
		access: access,
		runner: runner,
	}, nil
}

type stdioTool struct {
	def    llmclient.ToolDefinition
	access agentloops.Access
	runner *stdioRunner
}

var _ agentloops.Tool = (*stdioTool)(nil)

func (t *stdioTool) Definition() llmclient.ToolDefinition { return t.def }
func (t *stdioTool) Access() agentloops.Access            { return t.access }

func (t *stdioTool) Execute(ctx context.Context, input json.RawMessage) (agentloops.ToolOutput, error) {
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage(`{}`)
	}
	resp, timedOut, err := t.runner.invoke(ctx, Request{
		Version: ProtocolVersion,
		Op:      OpExecuteTool,
		Input:   input,
	})
	if err != nil {
		return agentloops.ToolOutput{}, err
	}
	if timedOut {
		return agentloops.ToolOutput{
			Content: fmt.Sprintf("plugin timed out after %s", t.runner.cfg.timeout),
			IsError: true,
		}, nil
	}
	if !resp.OK {
		return agentloops.ToolOutput{}, fmt.Errorf("plugin tool %q failed: %s", t.def.Name, cmp.Or(strings.TrimSpace(resp.Error), "unknown error"))
	}
	if resp.Output == nil {
		return agentloops.ToolOutput{}, fmt.Errorf("plugin tool %q returned ok without output", t.def.Name)
	}
	if err := CheckMediaAccess(*resp.Output, t.access); err != nil {
		return agentloops.ToolOutput{}, fmt.Errorf("plugin tool %q: %w", t.def.Name, err)
	}
	return *resp.Output, nil
}

// NewStdioVerifier validates a subprocess verifier plugin via OpDescribeVerifier
// and returns an agentloops.Verifier that fails closed on any protocol, timeout,
// or process error.
func NewStdioVerifier(ctx context.Context, binary string, opts ...StdioOption) (agentloops.Verifier, error) {
	runner, err := newStdioRunner(binary, opts)
	if err != nil {
		return nil, err
	}
	resp, timedOut, err := runner.invoke(ctx, Request{
		Version: ProtocolVersion,
		Op:      OpDescribeVerifier,
	})
	if err != nil {
		return nil, fmt.Errorf("describe plugin verifier: %w", err)
	}
	if timedOut {
		return nil, fmt.Errorf("describe plugin verifier timed out after %s", runner.cfg.timeout)
	}
	if !resp.OK {
		return nil, fmt.Errorf("describe plugin verifier failed: %s", cmp.Or(strings.TrimSpace(resp.Error), "unknown error"))
	}
	if resp.Verifier == nil {
		return nil, errors.New("describe plugin verifier returned nil verifier manifest")
	}
	name := strings.TrimSpace(resp.Verifier.Name)
	if name == "" {
		return nil, errors.New("describe plugin verifier returned empty verifier name")
	}
	return &stdioVerifier{
		name:   name,
		runner: runner,
	}, nil
}

type stdioVerifier struct {
	name   string
	runner *stdioRunner
}

var _ agentloops.Verifier = (*stdioVerifier)(nil)

func (v *stdioVerifier) Name() string { return v.name }

func (v *stdioVerifier) Verify(ctx context.Context, artifact agentloops.Artifact, facts agentloops.FactReader) (agentloops.Verdict, error) {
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

	resp, timedOut, err := v.runner.invoke(ctx, Request{
		Version:  ProtocolVersion,
		Op:       OpVerify,
		Artifact: &artifact,
		Facts:    cited,
	})
	if err != nil {
		return agentloops.Verdict{}, err
	}
	if timedOut {
		return agentloops.Verdict{}, fmt.Errorf("plugin verifier %q timed out after %s", v.name, v.runner.cfg.timeout)
	}
	if !resp.OK {
		return agentloops.Verdict{}, fmt.Errorf("plugin verifier %q failed: %s", v.name, cmp.Or(strings.TrimSpace(resp.Error), "unknown error"))
	}
	if resp.Verdict == nil {
		return agentloops.Verdict{}, fmt.Errorf("plugin verifier %q returned ok without verdict", v.name)
	}
	verdict := *resp.Verdict
	verdict.Verifier = v.name
	return verdict, nil
}
