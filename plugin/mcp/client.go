// Package mcp provides a zero-dependency stdio JSON-RPC 2.0 Model Context Protocol (MCP)
// client that wraps remote MCP tools as agentloops.Tool instances.
//
// Security invariant: untrusted server annotations (such as readOnlyHint) are
// completely ignored. Tool access flags are strictly assigned by the host via
// accessByTool or defaultAccess, failing closed to AccessWrite | AccessEgress.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

const (
	// ProtocolVersion is the MCP protocol version negotiated during initialize.
	ProtocolVersion = "2024-11-05"
	// DefaultRequestTimeout is the default timeout for each JSON-RPC request.
	DefaultRequestTimeout = 30 * time.Second
	// DefaultMaxMessageBytes is the default maximum size of a single JSON-RPC message line.
	DefaultMaxMessageBytes = 1024 * 1024
	// DefaultClientName is the default clientInfo.name sent during initialize.
	DefaultClientName = "agent-loops"
	// DefaultClientVersion is the default clientInfo.version sent during initialize.
	DefaultClientVersion = "0.1.0"
	// DefaultToolAccess is the fail-closed access mask assigned when no host override is provided.
	DefaultToolAccess = agentloops.AccessWrite | agentloops.AccessEgress

	closeGracePeriod = 250 * time.Millisecond
	maxListPages     = 100
)

var baseEnvKeys = []string{"PATH", "TMPDIR", "LANG", "LC_ALL"}

// Option configures a stdio MCP Client.
type Option func(*clientConfig)

type clientConfig struct {
	args            []string
	workDir         string
	envAllowlist    []string
	extraEnv        []string
	requestTimeout  time.Duration
	maxMessageBytes int
	clientName      string
	clientVersion   string
}

// WithArgs sets command-line arguments passed to the MCP server binary.
func WithArgs(args ...string) Option {
	return func(c *clientConfig) {
		c.args = append([]string(nil), args...)
	}
}

// WithWorkDir sets the working directory of the MCP server subprocess.
func WithWorkDir(dir string) Option {
	return func(c *clientConfig) {
		c.workDir = dir
	}
}

// WithEnvAllowlist allows specific environment variable names from the host
// process to be forwarded into the MCP server subprocess.
func WithEnvAllowlist(keys ...string) Option {
	return func(c *clientConfig) {
		c.envAllowlist = append(c.envAllowlist, keys...)
	}
}

// WithExtraEnv sets explicit KEY=VALUE environment entries for the subprocess.
func WithExtraEnv(kv ...string) Option {
	return func(c *clientConfig) {
		c.extraEnv = append(c.extraEnv, kv...)
	}
}

// WithRequestTimeout sets the per-request timeout for JSON-RPC calls.
func WithRequestTimeout(d time.Duration) Option {
	return func(c *clientConfig) {
		c.requestTimeout = d
	}
}

// WithMaxMessageBytes sets the maximum byte length of a single JSON-RPC frame.
func WithMaxMessageBytes(n int) Option {
	return func(c *clientConfig) {
		c.maxMessageBytes = n
	}
}

// WithClientInfo sets the clientInfo name and version advertised during initialize.
func WithClientInfo(name, version string) Option {
	return func(c *clientConfig) {
		c.clientName = name
		c.clientVersion = version
	}
}

// ToolDescriptor describes a tool advertised by an MCP server via tools/list.
// Server-supplied annotations (such as readOnlyHint) are intentionally omitted.
type ToolDescriptor struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

// Client manages a single stdio MCP server subprocess and JSON-RPC 2.0 session.
type Client struct {
	cmd             *exec.Cmd
	procCancel      context.CancelFunc
	requestTimeout  time.Duration
	maxMessageBytes int

	callMu sync.Mutex // serializes active RPC calls

	writeMu     sync.Mutex // guards stdin writes and close
	stdin       io.WriteCloser
	stdinClosed bool

	mu       sync.Mutex
	nextID   int64
	pending  map[int64]chan rpcResponse
	closed   bool
	fatalErr error

	readDone  chan struct{}
	reapDone  chan struct{}
	closeOnce sync.Once
	closeErr  error
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcIncoming struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcResponse struct {
	Result json.RawMessage
	Error  *rpcError
}

// NewStdioClient spawns binary directly (never via a shell) with a scrubbed
// environment, performs the MCP initialize handshake, and returns a live Client.
func NewStdioClient(ctx context.Context, binary string, opts ...Option) (*Client, error) {
	if strings.TrimSpace(binary) == "" {
		return nil, errors.New("binary must not be empty")
	}

	cfg := clientConfig{
		requestTimeout:  DefaultRequestTimeout,
		maxMessageBytes: DefaultMaxMessageBytes,
		clientName:      DefaultClientName,
		clientVersion:   DefaultClientVersion,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.requestTimeout <= 0 {
		return nil, errors.New("requestTimeout must be positive")
	}
	if cfg.maxMessageBytes <= 0 {
		return nil, errors.New("maxMessageBytes must be positive")
	}
	if strings.TrimSpace(cfg.clientName) == "" {
		return nil, errors.New("clientName must not be empty")
	}

	env, err := buildScrubbedEnv(cfg.envAllowlist, cfg.extraEnv)
	if err != nil {
		return nil, err
	}

	// Use an owned context for subprocess lifetime so canceling the handshake
	// context after NewStdioClient returns does not kill a running server.
	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, binary, cfg.args...)
	cmd.Env = env
	if cfg.workDir != "" {
		cmd.Dir = cfg.workDir
	}
	configureProcAttr(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		procCancel()
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		procCancel()
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		procCancel()
		return nil, fmt.Errorf("start mcp server %q: %w", binary, err)
	}

	c := &Client{
		cmd:             cmd,
		procCancel:      procCancel,
		stdin:           stdin,
		requestTimeout:  cfg.requestTimeout,
		maxMessageBytes: cfg.maxMessageBytes,
		nextID:          1,
		pending:         make(map[int64]chan rpcResponse),
		readDone:        make(chan struct{}),
		reapDone:        make(chan struct{}),
	}

	go c.readAndReap(stdout)

	if err := c.initialize(ctx, cfg.clientName, cfg.clientVersion); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) initialize(ctx context.Context, name, version string) error {
	params := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    name,
			"version": version,
		},
	}
	var initResult struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := c.call(ctx, "initialize", params, &initResult); err != nil {
		return fmt.Errorf("mcp initialize: %w", err)
	}
	if err := c.notify("notifications/initialized", nil); err != nil {
		return fmt.Errorf("mcp notifications/initialized: %w", err)
	}
	return nil
}

// ListTools queries tools/list (following nextCursor pagination if present).
func (c *Client) ListTools(ctx context.Context) ([]ToolDescriptor, error) {
	var all []ToolDescriptor
	seenCursors := make(map[string]struct{})
	var cursor string

	for page := range maxListPages {
		var params any
		if page > 0 {
			params = map[string]any{"cursor": cursor}
		}
		var resp struct {
			Tools      []ToolDescriptor `json:"tools"`
			NextCursor string           `json:"nextCursor,omitempty"`
		}
		if err := c.call(ctx, "tools/list", params, &resp); err != nil {
			return nil, err
		}
		for _, td := range resp.Tools {
			if strings.TrimSpace(td.Name) == "" {
				return nil, errors.New("mcp tools/list returned a tool with an empty name")
			}
			if td.InputSchema == nil {
				td.InputSchema = map[string]any{"type": "object"}
			}
			all = append(all, td)
		}
		if resp.NextCursor == "" {
			return all, nil
		}
		if _, dup := seenCursors[resp.NextCursor]; dup {
			return nil, errors.New("mcp tools/list pagination loop detected")
		}
		seenCursors[resp.NextCursor] = struct{}{}
		cursor = resp.NextCursor
	}
	return nil, fmt.Errorf("mcp tools/list exceeded %d pages", maxListPages)
}

// Tools discovers tools via ListTools and wraps each as an agentloops.Tool.
//
// Any annotations.readOnlyHint reported by the untrusted MCP server is ignored.
// Each tool's Access() mask is taken from accessByTool[name] if present, else
// *defaultAccess if non-nil, else DefaultToolAccess (AccessWrite | AccessEgress).
func (c *Client) Tools(
	ctx context.Context,
	accessByTool map[string]agentloops.Access,
	defaultAccess *agentloops.Access,
) ([]agentloops.Tool, error) {
	descs, err := c.ListTools(ctx)
	if err != nil {
		return nil, err
	}
	tools := make([]agentloops.Tool, 0, len(descs))
	for _, desc := range descs {
		access := DefaultToolAccess
		if a, ok := accessByTool[desc.Name]; ok {
			access = a
		} else if defaultAccess != nil {
			access = *defaultAccess
		}
		schema := cloneMap(desc.InputSchema)
		tools = append(tools, &mcpTool{
			client: c,
			def: llmclient.ToolDefinition{
				Name:        desc.Name,
				Description: desc.Description,
				InputSchema: schema,
			},
			access: access,
		})
	}
	return tools, nil
}

// Close closes stdin, waits briefly for graceful exit, and kills the subprocess
// process group if still running. Close is idempotent and safe for concurrent use.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		if c.fatalErr == nil {
			c.fatalErr = errors.New("mcp client closed")
		}
		c.mu.Unlock()

		c.closeStdin()

		timer := time.NewTimer(closeGracePeriod)
		defer timer.Stop()

		select {
		case <-c.reapDone:
			c.procCancel()
			return
		case <-timer.C:
		}

		killErr := killProcessGroup(c.cmd)
		c.procCancel()
		<-c.reapDone
		c.closeErr = killErr
	})
	return c.closeErr
}

func (c *Client) closeStdin() {
	c.writeMu.Lock()
	if !c.stdinClosed {
		c.stdinClosed = true
		_ = c.stdin.Close()
	}
	c.writeMu.Unlock()
}

func (c *Client) readAndReap(stdout io.Reader) {
	defer close(c.reapDone)

	scanner := bufio.NewScanner(stdout)
	initBuf := min(64*1024, c.maxMessageBytes)
	scanner.Buffer(make([]byte, 0, initBuf), c.maxMessageBytes)

	var scanErr error
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg rpcIncoming
		if err := json.Unmarshal(line, &msg); err != nil {
			scanErr = fmt.Errorf("invalid json-rpc frame from mcp server: %w", err)
			break
		}
		// Ignore server notifications (no id or null id) and server-initiated requests.
		rawID := bytes.TrimSpace(msg.ID)
		if len(rawID) == 0 || bytes.Equal(rawID, []byte("null")) || msg.Method != "" {
			continue
		}
		var id int64
		if err := json.Unmarshal(rawID, &id); err != nil {
			continue
		}
		c.mu.Lock()
		ch, ok := c.pending[id]
		if ok {
			delete(c.pending, id)
		}
		c.mu.Unlock()
		if ok {
			ch <- rpcResponse{Result: msg.Result, Error: msg.Error}
		}
	}
	if scanErr == nil {
		scanErr = scanner.Err()
	}

	c.mu.Lock()
	if c.fatalErr == nil {
		if scanErr != nil {
			c.fatalErr = scanErr
		} else {
			c.fatalErr = errors.New("mcp server closed stdout")
		}
	}
	c.closed = true
	c.mu.Unlock()

	// Unblock any active callers immediately before draining/reaping the child.
	close(c.readDone)

	if scanErr != nil {
		// Stream is corrupt; close stdin so a well-behaved child exits promptly.
		c.closeStdin()
	}

	// Drain remaining stdout so cmd.Wait never races with pipe reads.
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := c.cmd.Wait()

	if waitErr != nil {
		c.mu.Lock()
		if scanErr == nil {
			c.fatalErr = fmt.Errorf("mcp server exited: %w", waitErr)
		}
		c.mu.Unlock()
	}
}

func (c *Client) call(ctx context.Context, method string, params any, out any) error {
	c.callMu.Lock()
	defer c.callMu.Unlock()

	reqCtx, cancel := c.withRequestTimeout(ctx)
	defer cancel()

	c.mu.Lock()
	if c.closed {
		err := c.fatalErr
		c.mu.Unlock()
		return fmt.Errorf("mcp %s: %w", method, err)
	}
	id := c.nextID
	c.nextID++
	ch := make(chan rpcResponse, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	req := rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	if err := c.writeFrame(req); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("mcp %s: write request: %w", method, err)
	}

	select {
	case resp := <-ch:
		return decodeRPCResponse(method, resp, out)
	case <-reqCtx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("mcp %s: %w", method, reqCtx.Err())
	case <-c.readDone:
		select {
		case resp := <-ch:
			return decodeRPCResponse(method, resp, out)
		default:
		}
		c.mu.Lock()
		err := c.fatalErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("mcp server terminated")
		}
		return fmt.Errorf("mcp %s: %w", method, err)
	}
}

func decodeRPCResponse(method string, resp rpcResponse, out any) error {
	if resp.Error != nil {
		return fmt.Errorf("mcp %s: json-rpc error %d: %s", method, resp.Error.Code, resp.Error.Message)
	}
	if out != nil && len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return fmt.Errorf("mcp %s: decode result: %w", method, err)
		}
	}
	return nil
}

func (c *Client) notify(method string, params any) error {
	c.callMu.Lock()
	defer c.callMu.Unlock()

	c.mu.Lock()
	if c.closed {
		err := c.fatalErr
		c.mu.Unlock()
		return fmt.Errorf("mcp %s: %w", method, err)
	}
	c.mu.Unlock()

	note := rpcNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	if err := c.writeFrame(note); err != nil {
		return fmt.Errorf("mcp %s: write notification: %w", method, err)
	}
	return nil
}

func (c *Client) writeFrame(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(data) > c.maxMessageBytes {
		return fmt.Errorf("message size %d exceeds maxMessageBytes %d", len(data), c.maxMessageBytes)
	}
	data = append(data, '\n')

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.stdinClosed {
		return errors.New("mcp stdin closed")
	}
	_, err = c.stdin.Write(data)
	return err
}

func (c *Client) withRequestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= c.requestTimeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.requestTimeout)
}

type mcpTool struct {
	client *Client
	def    llmclient.ToolDefinition
	access agentloops.Access
}

func (t *mcpTool) Definition() llmclient.ToolDefinition { return t.def }
func (t *mcpTool) Access() agentloops.Access            { return t.access }

func (t *mcpTool) Execute(ctx context.Context, input json.RawMessage) (agentloops.ToolOutput, error) {
	args, invalidMsg := decodeToolArgs(t.def.Name, input)
	if invalidMsg != "" {
		return agentloops.ToolOutput{Content: invalidMsg, IsError: true}, nil
	}

	params := map[string]any{
		"name":      t.def.Name,
		"arguments": args,
	}
	var res callToolResult
	if err := t.client.call(ctx, "tools/call", params, &res); err != nil {
		return agentloops.ToolOutput{}, err
	}

	content := extractContentText(res.Content)
	if res.IsError {
		if content == "" {
			content = fmt.Sprintf("mcp tool %q returned an error", t.def.Name)
		}
		return agentloops.ToolOutput{Content: content, IsError: true}, nil
	}
	return agentloops.ToolOutput{Content: content, IsError: false}, nil
}

type callToolResult struct {
	Content []contentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`
}

type contentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

func decodeToolArgs(name string, input json.RawMessage) (map[string]any, string) {
	args := map[string]any{}
	trimmed := bytes.TrimSpace(input)
	if len(trimmed) == 0 {
		return args, ""
	}
	if err := json.Unmarshal(trimmed, &args); err != nil || args == nil {
		return nil, fmt.Sprintf("invalid arguments for %q: expected JSON object", name)
	}
	return args, ""
}

func extractContentText(blocks []contentBlock) string {
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == "text" || b.Text != "" {
			parts = append(parts, b.Text)
			continue
		}
		if raw, err := json.Marshal(b); err == nil {
			parts = append(parts, string(raw))
		}
	}
	return strings.Join(parts, "\n")
}

func buildScrubbedEnv(allowlist, extra []string) ([]string, error) {
	envMap := make(map[string]string, len(baseEnvKeys)+len(allowlist)+len(extra))
	for _, k := range baseEnvKeys {
		if v, ok := os.LookupEnv(k); ok {
			envMap[k] = v
		}
	}
	for _, rawKey := range allowlist {
		k := strings.TrimSpace(rawKey)
		if k == "" {
			continue
		}
		if v, ok := os.LookupEnv(k); ok {
			envMap[k] = v
		}
	}
	for _, kv := range extra {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("invalid extra env entry %q: expected KEY=VALUE", kv)
		}
		envMap[k] = v
	}

	keys := slices.Sorted(maps.Keys(envMap))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out, nil
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return maps.Clone(in)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return maps.Clone(in)
	}
	return out
}
