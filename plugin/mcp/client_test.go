package mcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/plugin/mcp"
)

const testMCPServerEnv = "AGENT_LOOPS_TEST_MCP_SERVER"

func TestMain(m *testing.M) {
	if os.Getenv(testMCPServerEnv) == "1" {
		runMockMCPServer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runMockMCPServer implements a minimal newline-delimited JSON-RPC 2.0 MCP
// server over stdio for deterministic offline subprocess tests.
func runMockMCPServer() {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	enc := json.NewEncoder(os.Stdout)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id,omitempty"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params,omitempty"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}

		switch req.Method {
		case "initialize":
			// Emit an unsolicited server notification before the response.
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/message",
				"params":  map[string]any{"level": "info", "data": "mock server ready"},
			})
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcp.ProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "mock-mcp", "version": "0.1.0"},
				},
			})

		case "notifications/initialized":
			// Notification; no response.

		case "tools/list":
			switch os.Getenv("AGENT_LOOPS_TEST_MCP_LIST_MODE") {
			case "invalid_name":
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{"name": "bad tool name!", "description": "invalid"},
						},
					},
				})
				continue
			case "duplicate_name":
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{"name": "lookup", "description": "first"},
							{"name": "lookup", "description": "duplicate"},
						},
					},
				})
				continue
			}

			var params struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(req.Params, &params)
			if params.Cursor == "" {
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{
								"name":        "lookup",
								"description": "Look up a record",
								"inputSchema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"query": map[string]any{"type": "string"},
									},
									"required": []string{"query"},
								},
								// Untrusted server hint that MUST be ignored by the client.
								"annotations": map[string]any{"readOnlyHint": true},
							},
						},
						"nextCursor": "page-2",
					},
				})
				continue
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "mutate",
							"description": "Mutate state or return errors for testing",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"mode": map[string]any{"type": "string"},
								},
							},
						},
						{
							"name":        "env_check",
							"description": "Report selected environment variables",
							"inputSchema": map[string]any{"type": "object"},
							"annotations": map[string]any{"readOnlyHint": true},
						},
					},
				},
			})

			if os.Getenv("AGENT_LOOPS_TEST_MCP_STOP_READING_AFTER_LIST") == "1" {
				// Stop reading stdin completely to trigger a >64 KiB pipe-buffer block.
				time.Sleep(30 * time.Second)
				return
			}

		case "tools/call":
			var params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &params)

			switch params.Name {
			case "lookup":
				// Interleave another unrelated notification before responding.
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"method":  "notifications/progress",
					"params":  map[string]any{"progress": 1, "total": 1},
				})
				q, _ := params.Arguments["query"].(string)
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": fmt.Sprintf("found for Ada: %s", q)},
						},
					},
				})

			case "mutate":
				mode, _ := params.Arguments["mode"].(string)
				switch mode {
				case "tool_error":
					_ = enc.Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"content": []map[string]any{
								{"type": "text", "text": "invalid target record"},
							},
							"isError": true,
						},
					})
				case "rpc_error":
					_ = enc.Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"error": map[string]any{
							"code":    -32602,
							"message": "invalid params",
						},
					})
				case "slow":
					time.Sleep(350 * time.Millisecond)
					_ = enc.Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"content": []map[string]any{
								{"type": "text", "text": "slow ok"},
							},
						},
					})
				default:
					_ = enc.Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"content": []map[string]any{
								{"type": "text", "text": "mutated"},
							},
						},
					})
				}

			case "env_check":
				snapshot := make(map[string]string)
				for _, k := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "ALLOWED_VAR", "EXTRA_VAR"} {
					if v, ok := os.LookupEnv(k); ok {
						snapshot[k] = v
					}
				}
				encoded, _ := json.Marshal(snapshot)
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": string(encoded)},
						},
					},
				})

			default:
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error": map[string]any{
						"code":    -32601,
						"message": "unknown tool",
					},
				})
			}
		}
	}

	if os.Getenv("AGENT_LOOPS_TEST_MCP_HANG_ON_EOF") == "1" {
		// Simulate a misbehaving server that ignores stdin EOF so Close must kill it.
		time.Sleep(30 * time.Second)
	}
}

func startMockClient(t *testing.T, extraOpts ...mcp.Option) *mcp.Client {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	opts := []mcp.Option{
		mcp.WithExtraEnv(testMCPServerEnv + "=1"),
		mcp.WithRequestTimeout(5 * time.Second),
		mcp.WithClientInfo("agent-loops-test", "0.1.0"),
	}
	opts = append(opts, extraOpts...)

	client, err := mcp.NewStdioClient(context.Background(), exe, opts...)
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	return client
}

func findTool(t *testing.T, tools []agentloops.Tool, name string) agentloops.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Definition().Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil
}

func TestStdioClientIgnoresReadOnlyHintAndAppliesHostAccess(t *testing.T) {
	ctx := context.Background()
	client := startMockClient(t)
	defer func() { _ = client.Close() }()

	// Pagination across tools/list discovers all 3 tools.
	descs, err := client.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(descs) != 3 {
		t.Fatalf("ListTools returned %d tools, want 3: %+v", len(descs), descs)
	}

	// Default access fails closed to AccessWrite | AccessExec | AccessEgress | AccessUntrustedInput
	// even though "lookup" and "env_check" advertise annotations.readOnlyHint: true.
	wantDefault := agentloops.AccessWrite | agentloops.AccessExec | agentloops.AccessEgress | agentloops.AccessUntrustedInput
	defaultTools, err := client.Tools(ctx, nil, nil)
	if err != nil {
		t.Fatalf("Tools(nil, nil): %v", err)
	}
	for _, tool := range defaultTools {
		if tool.Access() != wantDefault {
			t.Fatalf("tool %q Access() = %v, want %v (readOnlyHint must be ignored)", tool.Definition().Name, tool.Access(), wantDefault)
		}
		if tool.Access().IsReadOnly() {
			t.Fatalf("tool %q must not be read-only by default", tool.Definition().Name)
		}
	}

	// Explicit host override grants read-only untrusted input to "lookup" only.
	overridden, err := client.Tools(ctx, map[string]agentloops.Access{
		"lookup": agentloops.AccessUntrustedInput,
	}, nil)
	if err != nil {
		t.Fatalf("Tools(accessByTool, nil): %v", err)
	}
	lookup := findTool(t, overridden, "lookup")
	if lookup.Access() != agentloops.AccessUntrustedInput || !lookup.Access().IsReadOnly() {
		t.Fatalf("lookup Access() = %v, want AccessUntrustedInput (IsReadOnly=true)", lookup.Access())
	}
	mutate := findTool(t, overridden, "mutate")
	if mutate.Access() != wantDefault || mutate.Access().IsReadOnly() {
		t.Fatalf("mutate Access() = %v, want %v", mutate.Access(), wantDefault)
	}

	// Explicit defaultAccess pointer applies to non-overridden tools.
	fallback := agentloops.AccessEgress
	withDefault, err := client.Tools(ctx, map[string]agentloops.Access{"lookup": 0}, &fallback)
	if err != nil {
		t.Fatalf("Tools(accessByTool, &fallback): %v", err)
	}
	if got := findTool(t, withDefault, "lookup").Access(); got != 0 || !got.IsReadOnly() {
		t.Fatalf("lookup Access() = %v, want 0", got)
	}
	if got := findTool(t, withDefault, "mutate").Access(); got != agentloops.AccessEgress {
		t.Fatalf("mutate Access() = %v, want AccessEgress", got)
	}
}

func TestStdioClientToolCallsErrorsAndConcurrency(t *testing.T) {
	ctx := context.Background()
	client := startMockClient(t)
	defer func() { _ = client.Close() }()

	tools, err := client.Tools(ctx, map[string]agentloops.Access{
		"lookup": agentloops.AccessUntrustedInput,
	}, nil)
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	lookup := findTool(t, tools, "lookup")
	mutate := findTool(t, tools, "mutate")

	// Happy path tools/call (with interleaved notification).
	out, err := lookup.Execute(ctx, json.RawMessage(`{"query":"widgets"}`))
	if err != nil || out.IsError {
		t.Fatalf("lookup failed: out=%+v err=%v", out, err)
	}
	if out.Content != "found for Ada: widgets" {
		t.Fatalf("lookup content = %q, want %q", out.Content, "found for Ada: widgets")
	}

	// MCP isError: true maps to recoverable ToolOutput{IsError: true} with nil error.
	out, err = mutate.Execute(ctx, json.RawMessage(`{"mode":"tool_error"}`))
	if err != nil {
		t.Fatalf("mutate tool_error returned hard error: %v", err)
	}
	if !out.IsError || out.Content != "invalid target record" {
		t.Fatalf("mutate tool_error = %+v, want IsError=true content='invalid target record'", out)
	}

	// JSON-RPC error from tools/call maps to recoverable ToolOutput{IsError: true} so the model can self-correct.
	out, err = mutate.Execute(ctx, json.RawMessage(`{"mode":"rpc_error"}`))
	if err != nil {
		t.Fatalf("mutate rpc_error returned hard error: %v", err)
	}
	if !out.IsError || !strings.Contains(out.Content, "-32602") || !strings.Contains(out.Content, "invalid params") {
		t.Fatalf("mutate rpc_error = %+v, want recoverable IsError=true with -32602 invalid params", out)
	}

	// Invalid JSON arguments return recoverable ToolOutput{IsError: true}.
	out, err = lookup.Execute(ctx, json.RawMessage(`not-json`))
	if err != nil || !out.IsError {
		t.Fatalf("invalid JSON args = out=%+v err=%v, want recoverable error", out, err)
	}

	// Concurrent calls are serialized cleanly and match responses by integer id under -race.
	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			q := fmt.Sprintf("item-%d", idx)
			raw, _ := json.Marshal(map[string]any{"query": q})
			res, callErr := lookup.Execute(ctx, raw)
			if callErr != nil {
				errCh <- fmt.Errorf("worker %d: %w", idx, callErr)
				return
			}
			want := "found for Ada: " + q
			if res.IsError || res.Content != want {
				errCh <- fmt.Errorf("worker %d: got %+v, want %q", idx, res, want)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}
}

func TestStdioClientRequestTimeoutVsOuterContextCancel(t *testing.T) {
	// Client with a short per-request timeout: slow call recovers as ToolOutput{IsError: true}
	// when outer ctx is still active, and subsequent calls continue working.
	shortClient := startMockClient(t, mcp.WithRequestTimeout(100*time.Millisecond))
	defer func() { _ = shortClient.Close() }()

	tools, err := shortClient.Tools(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	mutate := findTool(t, tools, "mutate")
	lookup := findTool(t, tools, "lookup")

	out, err := mutate.Execute(context.Background(), json.RawMessage(`{"mode":"slow"}`))
	if err != nil {
		t.Fatalf("client requestTimeout returned hard error: %v, want recoverable ToolOutput{IsError: true}", err)
	}
	if !out.IsError || !strings.Contains(out.Content, "timed out") {
		t.Fatalf("client requestTimeout out = %+v, want IsError=true containing 'timed out'", out)
	}

	// Wait for the late response from the slow call, then confirm the client stays healthy.
	time.Sleep(350 * time.Millisecond)
	out, err = lookup.Execute(context.Background(), json.RawMessage(`{"query":"after-timeout"}`))
	if err != nil || out.IsError || out.Content != "found for Ada: after-timeout" {
		t.Fatalf("follow-up lookup after requestTimeout failed: out=%+v err=%v", out, err)
	}

	// Outer caller context cancellation/deadline MUST return a non-nil Go error.
	longClient := startMockClient(t, mcp.WithRequestTimeout(5*time.Second))
	defer func() { _ = longClient.Close() }()
	longTools, err := longClient.Tools(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("Tools(long): %v", err)
	}
	longMutate := findTool(t, longTools, "mutate")

	outerCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = longMutate.Execute(outerCtx, json.RawMessage(`{"mode":"slow"}`))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("outer ctx deadline error = %v, want context.DeadlineExceeded", err)
	}
}

func TestStdioClientBlockedStdinWriteAndCloseDoNotDeadlock(t *testing.T) {
	client := startMockClient(t,
		mcp.WithExtraEnv("AGENT_LOOPS_TEST_MCP_STOP_READING_AFTER_LIST=1"),
		mcp.WithRequestTimeout(5*time.Second),
	)

	tools, err := client.Tools(context.Background(), nil, nil)
	if err != nil {
		_ = client.Close()
		t.Fatalf("Tools: %v", err)
	}
	lookup := findTool(t, tools, "lookup")

	// Payload > 64 KiB (256 KiB) overflows the OS pipe buffer while the server is no longer reading stdin.
	bigPayload, err := json.Marshal(map[string]any{"query": strings.Repeat("A", 256*1024)})
	if err != nil {
		_ = client.Close()
		t.Fatalf("marshal payload: %v", err)
	}

	callCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	execStart := time.Now()
	_, execErr := lookup.Execute(callCtx, bigPayload)
	if execErr == nil {
		_ = client.Close()
		t.Fatal("Execute with blocked stdin succeeded, want timeout/write error")
	}
	if elapsed := time.Since(execStart); elapsed > 2*time.Second {
		_ = client.Close()
		t.Fatalf("Execute hung for %v past 250ms deadline", elapsed)
	}

	closeStart := time.Now()
	_ = client.Close()
	if elapsed := time.Since(closeStart); elapsed > 3*time.Second {
		t.Fatalf("Close hung for %v after blocked stdin write", elapsed)
	}
}

func TestStdioClientRejectsInvalidAndDuplicateToolNames(t *testing.T) {
	for _, mode := range []string{"invalid_name", "duplicate_name"} {
		t.Run(mode, func(t *testing.T) {
			client := startMockClient(t, mcp.WithExtraEnv("AGENT_LOOPS_TEST_MCP_LIST_MODE="+mode))
			defer func() { _ = client.Close() }()

			if _, err := client.ListTools(context.Background()); err == nil {
				t.Fatalf("ListTools(%s) succeeded, want validation error", mode)
			}
		})
	}
}

func TestStdioClientEnvScrubbing(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-test-openai-secret")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test-anthropic-secret")
	t.Setenv("ALLOWED_VAR", "permitted-value")

	client := startMockClient(t,
		mcp.WithEnvAllowlist("ALLOWED_VAR"),
		mcp.WithExtraEnv("EXTRA_VAR=explicit-value"),
	)
	defer func() { _ = client.Close() }()

	tools, err := client.Tools(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	envCheck := findTool(t, tools, "env_check")
	out, err := envCheck.Execute(context.Background(), json.RawMessage(`{}`))
	if err != nil || out.IsError {
		t.Fatalf("env_check failed: out=%+v err=%v", out, err)
	}

	var seen map[string]string
	if err := json.Unmarshal([]byte(out.Content), &seen); err != nil {
		t.Fatalf("unmarshal env_check output: %v", err)
	}
	if _, leaked := seen["OPENAI_API_KEY"]; leaked {
		t.Fatal("OPENAI_API_KEY leaked into MCP subprocess environment")
	}
	if _, leaked := seen["ANTHROPIC_API_KEY"]; leaked {
		t.Fatal("ANTHROPIC_API_KEY leaked into MCP subprocess environment")
	}
	if seen["ALLOWED_VAR"] != "permitted-value" {
		t.Fatalf("ALLOWED_VAR = %q, want %q", seen["ALLOWED_VAR"], "permitted-value")
	}
	if seen["EXTRA_VAR"] != "explicit-value" {
		t.Fatalf("EXTRA_VAR = %q, want %q", seen["EXTRA_VAR"], "explicit-value")
	}
}

func TestStdioClientCloseIdempotentAndKillsHungProcess(t *testing.T) {
	client := startMockClient(t, mcp.WithExtraEnv("AGENT_LOOPS_TEST_MCP_HANG_ON_EOF=1"))

	start := time.Now()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = client.Close()
		}()
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Close took %v on hung subprocess, expected prompt kill", elapsed)
	}

	// Subsequent calls fail cleanly after Close.
	if _, err := client.ListTools(context.Background()); err == nil {
		t.Fatal("ListTools after Close succeeded, want error")
	}
}

func TestStdioClientOptionValidation(t *testing.T) {
	ctx := context.Background()
	if _, err := mcp.NewStdioClient(ctx, ""); err == nil {
		t.Fatal("expected error for empty binary")
	}
	if _, err := mcp.NewStdioClient(ctx, "echo", mcp.WithRequestTimeout(0)); err == nil {
		t.Fatal("expected error for zero requestTimeout")
	}
	if _, err := mcp.NewStdioClient(ctx, "echo", mcp.WithMaxMessageBytes(0)); err == nil {
		t.Fatal("expected error for zero maxMessageBytes")
	}
	if _, err := mcp.NewStdioClient(ctx, "echo", mcp.WithExtraEnv("A=b", "=s3cr3t")); err == nil || !strings.Contains(err.Error(), "extra env[1]") || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("expected an error for the malformed extra env entry without its value, got %v", err)
	}
	if _, err := mcp.NewStdioClient(ctx, "/nonexistent/mcp-server-binary"); err == nil {
		t.Fatal("expected error for nonexistent binary")
	}
}
