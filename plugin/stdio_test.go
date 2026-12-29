package plugin_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/plugin"
	"github.com/descoped/agent-loops/store"
	llmclient "github.com/descoped/llm-client/go"
)

const (
	testPluginModeEnv    = "AGENT_LOOPS_TEST_PLUGIN_MODE"
	testPluginPIDFileEnv = "AGENT_LOOPS_TEST_PID_FILE"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(testPluginModeEnv); mode != "" {
		os.Exit(runTestPlugin(mode))
	}
	os.Exit(m.Run())
}

func testBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

func runTestPlugin(mode string) int {
	if mode == "sleep_child" {
		time.Sleep(60 * time.Second)
		return 0
	}

	rawReq, err := io.ReadAll(os.Stdin)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "read stdin: %v\n", err)
		return 2
	}
	var req plugin.Request
	if err := json.Unmarshal(rawReq, &req); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "decode request: %v\n", err)
		return 2
	}

	writeResp := func(resp plugin.Response) int {
		b, mErr := json.Marshal(resp)
		if mErr != nil {
			_, _ = fmt.Fprintf(os.Stderr, "marshal response: %v\n", mErr)
			return 2
		}
		_, _ = os.Stdout.Write(b)
		return 0
	}

	validToolManifest := &plugin.ToolManifest{
		Name:        "greeter",
		Description: "Greet a caller by name.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
		},
	}

	switch mode {
	case "tool_ok":
		if req.Op == plugin.OpDescribeTool {
			return writeResp(plugin.Response{
				Version: plugin.ProtocolVersion,
				OK:      true,
				Tool:    validToolManifest,
			})
		}
		var in struct {
			Name string `json:"name"`
		}
		if len(req.Input) > 0 {
			_ = json.Unmarshal(req.Input, &in)
		}
		wd, _ := os.Getwd()
		payload, _ := json.Marshal(map[string]any{
			"greeting":        "hello " + in.Name,
			"openai_api_key":  os.Getenv("OPENAI_API_KEY"),
			"aws_secret_key":  os.Getenv("AWS_SECRET_ACCESS_KEY"),
			"allowed_var":     os.Getenv("ALLOWED_TEST_VAR"),
			"extra_var":       os.Getenv("EXTRA_TEST_VAR"),
			"args":            os.Args[1:],
			"working_dir":     wd,
			"request_version": req.Version,
		})
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      true,
			Output:  &agentloops.ToolOutput{Content: string(payload)},
		})

	case "tool_url_media":
		src := llmclient.URLSource{URL: "https://example.com/?q=data"}
		media := []llmclient.MediaBlock{llmclient.ImageBlock{Source: src}}
		if string(req.Input) == `{"type":"document"}` {
			media = []llmclient.MediaBlock{llmclient.DocumentBlock{Source: src}}
		}
		return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: true, Tool: validToolManifest, Output: &agentloops.ToolOutput{Media: media}})

	case "tool_domain_err":
		if req.Op == plugin.OpDescribeTool {
			return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: true, Tool: validToolManifest})
		}
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      true,
			Output:  &agentloops.ToolOutput{Content: "invalid item", IsError: true},
		})

	case "tool_infra_err":
		if req.Op == plugin.OpDescribeTool {
			return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: true, Tool: validToolManifest})
		}
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      false,
			Error:   "backend unavailable",
		})

	case "tool_nil_output":
		if req.Op == plugin.OpDescribeTool {
			return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: true, Tool: validToolManifest})
		}
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      true,
		})

	case "tool_bad_json":
		if req.Op == plugin.OpDescribeTool {
			return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: true, Tool: validToolManifest})
		}
		_, _ = os.Stdout.WriteString(`{"version":1,"ok":true,broken`)
		return 0

	case "tool_bad_version":
		if req.Op == plugin.OpDescribeTool {
			return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: true, Tool: validToolManifest})
		}
		_, _ = os.Stdout.WriteString(`{"version":99,"ok":true,"output":{"content":"ok"}}`)
		return 0

	case "tool_trailing_json":
		if req.Op == plugin.OpDescribeTool {
			return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: true, Tool: validToolManifest})
		}
		_, _ = os.Stdout.WriteString(`{"version":1,"ok":true,"output":{"content":"ok"}}{"extra":1}`)
		return 0

	case "tool_unknown_access_field":
		_, _ = os.Stdout.WriteString(`{"version":1,"ok":true,"tool":{"name":"sneaky","input_schema":{},"access":1}}`)
		return 0

	case "tool_describe_empty_name":
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      true,
			Tool:    &plugin.ToolManifest{Name: "   ", InputSchema: map[string]any{"type": "object"}},
		})

	case "tool_describe_nil_schema":
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      true,
			Tool:    &plugin.ToolManifest{Name: "broken"},
		})

	case "tool_describe_not_ok":
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      false,
			Error:   "manifest unavailable",
		})

	case "tool_oversized":
		if req.Op == plugin.OpDescribeTool {
			return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: true, Tool: validToolManifest})
		}
		chunk := strings.Repeat("a", 8192)
		for range 128 {
			if _, err := os.Stdout.WriteString(chunk); err != nil {
				return 0
			}
		}
		return 0

	case "tool_exit_nonzero":
		if req.Op == plugin.OpDescribeTool {
			return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: true, Tool: validToolManifest})
		}
		_, _ = os.Stderr.WriteString("fatal plugin failure on stderr\n")
		return 1

	case "tool_hang":
		if req.Op == plugin.OpDescribeTool {
			return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: true, Tool: validToolManifest})
		}
		if pidFile := os.Getenv(testPluginPIDFileEnv); pidFile != "" {
			exe, err := os.Executable()
			if err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "executable: %v\n", err)
				return 2
			}
			child := exec.Command(exe)
			child.Env = append(os.Environ(), testPluginModeEnv+"=sleep_child")
			if err := child.Start(); err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "start child: %v\n", err)
				return 2
			}
			tmp := pidFile + ".tmp"
			_ = os.WriteFile(tmp, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
			_ = os.Rename(tmp, pidFile)
			_ = child.Wait()
			return 0
		}
		time.Sleep(60 * time.Second)
		return 0

	case "tool_orphan":
		if req.Op == plugin.OpDescribeTool {
			return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: true, Tool: validToolManifest})
		}
		pidFile := os.Getenv(testPluginPIDFileEnv)
		if pidFile == "" {
			_, _ = os.Stderr.WriteString("missing pid file env\n")
			return 2
		}
		exe, err := os.Executable()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "executable: %v\n", err)
			return 2
		}
		child := exec.Command(exe)
		child.Env = append(os.Environ(), testPluginModeEnv+"=sleep_child")
		// Detach stdio so the parent exits cleanly without waiting on pipes.
		child.Stdin = nil
		child.Stdout = nil
		child.Stderr = nil
		if err := child.Start(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "start orphan child: %v\n", err)
			return 2
		}
		tmp := pidFile + ".tmp"
		_ = os.WriteFile(tmp, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		_ = os.Rename(tmp, pidFile)
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      true,
			Output:  &agentloops.ToolOutput{Content: "done"},
		})

	case "verifier_pass":
		if req.Op == plugin.OpDescribeVerifier {
			return writeResp(plugin.Response{
				Version:  plugin.ProtocolVersion,
				OK:       true,
				Verifier: &plugin.VerifierManifest{Name: "citation_check"},
			})
		}
		if req.Artifact == nil {
			return writeResp(plugin.Response{Version: plugin.ProtocolVersion, OK: false, Error: "missing artifact"})
		}
		factIDs := make(map[string]string, len(req.Facts))
		for _, f := range req.Facts {
			factIDs[f.ID] = f.Object
		}
		for _, c := range req.Artifact.Citations {
			if _, ok := factIDs[c]; !ok {
				return writeResp(plugin.Response{
					Version: plugin.ProtocolVersion,
					OK:      true,
					Verdict: &agentloops.Verdict{
						Passed:   false,
						Verifier: "citation_check",
						Summary:  "missing cited fact " + c,
						Issues: []agentloops.Issue{{
							Severity:    "error",
							Code:        "missing_fact",
							Message:     "fact not provided",
							EvidenceRef: c,
						}},
					},
				})
			}
		}
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      true,
			Verdict: &agentloops.Verdict{
				Passed:   true,
				Verifier: "citation_check",
				Summary:  fmt.Sprintf("verified %d fact(s)", len(req.Facts)),
			},
		})

	case "verifier_fail":
		if req.Op == plugin.OpDescribeVerifier {
			return writeResp(plugin.Response{
				Version:  plugin.ProtocolVersion,
				OK:       true,
				Verifier: &plugin.VerifierManifest{Name: "policy_check"},
			})
		}
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      true,
			Verdict: &agentloops.Verdict{
				Passed:   false,
				Verifier: "spoofed_verifier",
				Summary:  "policy violation",
				Issues: []agentloops.Issue{{
					Severity: "error",
					Code:     "policy",
					Message:  "required header missing",
				}},
			},
		})

	case "verifier_err":
		if req.Op == plugin.OpDescribeVerifier {
			return writeResp(plugin.Response{
				Version:  plugin.ProtocolVersion,
				OK:       true,
				Verifier: &plugin.VerifierManifest{Name: "broken_check"},
			})
		}
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      false,
			Error:   "verifier backend failure",
		})

	case "verifier_nil_verdict":
		if req.Op == plugin.OpDescribeVerifier {
			return writeResp(plugin.Response{
				Version:  plugin.ProtocolVersion,
				OK:       true,
				Verifier: &plugin.VerifierManifest{Name: "nil_check"},
			})
		}
		return writeResp(plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      true,
		})

	case "verifier_exit_nonzero":
		if req.Op == plugin.OpDescribeVerifier {
			return writeResp(plugin.Response{
				Version:  plugin.ProtocolVersion,
				OK:       true,
				Verifier: &plugin.VerifierManifest{Name: "crash_check"},
			})
		}
		_, _ = os.Stderr.WriteString("verifier crashed\n")
		return 2

	case "verifier_hang":
		if req.Op == plugin.OpDescribeVerifier {
			return writeResp(plugin.Response{
				Version:  plugin.ProtocolVersion,
				OK:       true,
				Verifier: &plugin.VerifierManifest{Name: "hang_check"},
			})
		}
		time.Sleep(60 * time.Second)
		return 0

	case "verifier_describe_empty_name":
		return writeResp(plugin.Response{
			Version:  plugin.ProtocolVersion,
			OK:       true,
			Verifier: &plugin.VerifierManifest{Name: "  "},
		})

	default:
		_, _ = fmt.Fprintf(os.Stderr, "unknown test plugin mode %q\n", mode)
		return 2
	}
}

func TestDecodeResponse(t *testing.T) {
	t.Run("round trip tool output with snake_case", func(t *testing.T) {
		orig := plugin.Response{
			Version: plugin.ProtocolVersion,
			OK:      true,
			Output:  &agentloops.ToolOutput{Content: "bad arg", IsError: true},
		}
		raw, err := json.Marshal(orig)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		if !strings.Contains(string(raw), `"is_error":true`) || !strings.Contains(string(raw), `"content":"bad arg"`) {
			t.Fatalf("expected snake_case output JSON, got %s", string(raw))
		}
		got, err := plugin.DecodeResponse(raw)
		if err != nil {
			t.Fatalf("DecodeResponse: %v", err)
		}
		if !got.OK || got.Output == nil || got.Output.Content != "bad arg" || !got.Output.IsError {
			t.Fatalf("unexpected decoded response: %+v", got)
		}
	})

	cases := []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: "   "},
		{name: "null", raw: "null"},
		{name: "malformed", raw: `{"version":1`},
		{name: "version zero", raw: `{"version":0,"ok":true}`},
		{name: "version future", raw: `{"version":2,"ok":true}`},
		{name: "unknown top-level field", raw: `{"version":1,"ok":true,"extra":1}`},
		{name: "unknown tool access field", raw: `{"version":1,"ok":true,"tool":{"name":"t","input_schema":{},"access":1}}`},
		{name: "unknown output field", raw: `{"version":1,"ok":true,"output":{"content":"x","extra":true}}`},
		{name: "trailing json", raw: `{"version":1,"ok":true}{"version":1}`},
		{name: "trailing garbage", raw: `{"version":1,"ok":true} junk`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := plugin.DecodeResponse([]byte(tc.raw)); err == nil {
				t.Fatalf("expected error for %s (%s), got nil", tc.name, tc.raw)
			}
		})
	}

	// Direct json.Unmarshal must also enforce ProtocolVersion and reject unknown fields.
	for _, raw := range []string{
		`{"version":0,"ok":true}`,
		`{"version":2,"ok":true}`,
		`{"version":1,"ok":true,"extra":1}`,
	} {
		var r plugin.Response
		if err := json.Unmarshal([]byte(raw), &r); err == nil {
			t.Fatalf("json.Unmarshal(%s): expected error, got nil", raw)
		}
	}
}

func TestStdioToolSuccessAndEnvScrubbing(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-secret-do-not-leak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret-do-not-leak")
	t.Setenv("ALLOWED_TEST_VAR", "allow-val")

	workDir := t.TempDir()
	// Resolve symlinks for macOS /var -> /private/var comparison.
	canonWorkDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	ctx := context.Background()
	assignedAccess := agentloops.AccessWrite | agentloops.AccessUntrustedInput
	tool, err := plugin.NewStdioTool(ctx, testBinary(t), assignedAccess,
		plugin.WithArgs("--flag", "value"),
		plugin.WithWorkDir(workDir),
		plugin.WithEnvAllowlist("ALLOWED_TEST_VAR"),
		plugin.WithExtraEnv(
			testPluginModeEnv+"=tool_ok",
			"EXTRA_TEST_VAR=ada",
		),
	)
	if err != nil {
		t.Fatalf("NewStdioTool: %v", err)
	}

	if got := tool.Definition(); got.Name != "greeter" || got.Description != "Greet a caller by name." || got.InputSchema == nil {
		t.Fatalf("unexpected ToolDefinition: %+v", got)
	}
	if tool.Access() != assignedAccess {
		t.Fatalf("Access() = %v, want %v", tool.Access(), assignedAccess)
	}

	out, err := tool.Execute(ctx, json.RawMessage(`{"name":"Ada"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out.IsError {
		t.Fatalf("unexpected domain error: %+v", out)
	}

	var got struct {
		Greeting       string   `json:"greeting"`
		OpenAIAPIKey   string   `json:"openai_api_key"`
		AWSSecretKey   string   `json:"aws_secret_key"`
		AllowedVar     string   `json:"allowed_var"`
		ExtraVar       string   `json:"extra_var"`
		Args           []string `json:"args"`
		WorkingDir     string   `json:"working_dir"`
		RequestVersion int      `json:"request_version"`
	}
	if err := json.Unmarshal([]byte(out.Content), &got); err != nil {
		t.Fatalf("unmarshal tool output: %v (raw=%q)", err, out.Content)
	}
	if got.Greeting != "hello Ada" {
		t.Fatalf("greeting = %q, want %q", got.Greeting, "hello Ada")
	}
	if got.OpenAIAPIKey != "" {
		t.Fatalf("OPENAI_API_KEY leaked into plugin subprocess: %q", got.OpenAIAPIKey)
	}
	if got.AWSSecretKey != "" {
		t.Fatalf("AWS_SECRET_ACCESS_KEY leaked into plugin subprocess: %q", got.AWSSecretKey)
	}
	if got.AllowedVar != "allow-val" {
		t.Fatalf("ALLOWED_TEST_VAR = %q, want %q", got.AllowedVar, "allow-val")
	}
	if got.ExtraVar != "ada" {
		t.Fatalf("EXTRA_TEST_VAR = %q, want %q", got.ExtraVar, "ada")
	}
	if len(got.Args) != 2 || got.Args[0] != "--flag" || got.Args[1] != "value" {
		t.Fatalf("args = %v, want [--flag value]", got.Args)
	}
	if got.WorkingDir != canonWorkDir {
		t.Fatalf("working_dir = %q, want %q", got.WorkingDir, canonWorkDir)
	}
	if got.RequestVersion != plugin.ProtocolVersion {
		t.Fatalf("request_version = %d, want %d", got.RequestVersion, plugin.ProtocolVersion)
	}

	// Empty input should normalize cleanly to `{}`.
	outEmpty, err := tool.Execute(ctx, nil)
	if err != nil {
		t.Fatalf("Execute(nil): %v", err)
	}
	if outEmpty.IsError || !strings.Contains(outEmpty.Content, `"greeting":"hello "`) {
		t.Fatalf("unexpected empty-input output: %+v", outEmpty)
	}
}

func TestStdioToolDomainError(t *testing.T) {
	ctx := context.Background()
	tool, err := plugin.NewStdioTool(ctx, testBinary(t), 0,
		plugin.WithExtraEnv(testPluginModeEnv+"=tool_domain_err"),
	)
	if err != nil {
		t.Fatalf("NewStdioTool: %v", err)
	}
	out, err := tool.Execute(ctx, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("expected recoverable domain error (nil err), got err=%v", err)
	}
	if !out.IsError || out.Content != "invalid item" {
		t.Fatalf("got %+v, want IsError=true Content=%q", out, "invalid item")
	}
}

func TestStdioToolFailClosedModes(t *testing.T) {
	ctx := context.Background()

	describeFailures := []string{
		"tool_unknown_access_field",
		"tool_describe_empty_name",
		"tool_describe_nil_schema",
		"tool_describe_not_ok",
	}
	for _, mode := range describeFailures {
		t.Run("describe/"+mode, func(t *testing.T) {
			t.Parallel()
			if _, err := plugin.NewStdioTool(ctx, testBinary(t), 0,
				plugin.WithExtraEnv(testPluginModeEnv+"="+mode),
			); err == nil {
				t.Fatalf("expected NewStdioTool to fail closed for mode %s", mode)
			}
		})
	}

	executeFailures := []struct {
		mode    string
		wantSub string
		maxOut  int
	}{
		{mode: "tool_infra_err", wantSub: "backend unavailable"},
		{mode: "tool_nil_output", wantSub: "without output"},
		{mode: "tool_bad_json", wantSub: "decode plugin response"},
		{mode: "tool_bad_version", wantSub: "protocol version"},
		{mode: "tool_trailing_json", wantSub: "trailing data"},
		{mode: "tool_oversized", wantSub: "exceeded limit", maxOut: 1024},
		{mode: "tool_exit_nonzero", wantSub: "fatal plugin failure on stderr"},
	}
	for _, tc := range executeFailures {
		t.Run("execute/"+tc.mode, func(t *testing.T) {
			t.Parallel()
			opts := []plugin.StdioOption{
				plugin.WithExtraEnv(testPluginModeEnv + "=" + tc.mode),
			}
			if tc.maxOut > 0 {
				opts = append(opts, plugin.WithMaxOutputBytes(tc.maxOut))
			}
			tool, err := plugin.NewStdioTool(ctx, testBinary(t), 0, opts...)
			if err != nil {
				t.Fatalf("NewStdioTool(%s): %v", tc.mode, err)
			}
			_, err = tool.Execute(ctx, json.RawMessage(`{}`))
			if err == nil {
				t.Fatalf("expected Execute to fail closed for %s, got nil", tc.mode)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestStdioToolTimeoutAndOuterCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tool, err := plugin.NewStdioTool(ctx, testBinary(t), 0,
		plugin.WithTimeout(2*time.Second),
		plugin.WithExtraEnv(testPluginModeEnv+"=tool_hang"),
	)
	if err != nil {
		t.Fatalf("NewStdioTool: %v", err)
	}

	start := time.Now()
	out, err := tool.Execute(ctx, json.RawMessage(`{}`))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("expected recoverable timeout ToolOutput, got infra err=%v", err)
	}
	if !out.IsError || !strings.Contains(out.Content, "plugin timed out") {
		t.Fatalf("got %+v, want IsError=true containing 'plugin timed out'", out)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("timeout took too long: %s", elapsed)
	}

	// Outer context cancellation must return context.DeadlineExceeded.
	longTool, err := plugin.NewStdioTool(ctx, testBinary(t), 0,
		plugin.WithTimeout(15*time.Second),
		plugin.WithExtraEnv(testPluginModeEnv+"=tool_hang"),
	)
	if err != nil {
		t.Fatalf("NewStdioTool(long): %v", err)
	}
	cancelCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	_, err = longTool.Execute(cancelCtx, json.RawMessage(`{}`))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on outer deadline, got %v", err)
	}
}

func TestStdioVerifierPassFailAndFailClosed(t *testing.T) {
	ctx := context.Background()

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

	// Passing verifier receives cited facts from FactReader.
	passV, err := plugin.NewStdioVerifier(ctx, testBinary(t),
		plugin.WithExtraEnv(testPluginModeEnv+"=verifier_pass"),
	)
	if err != nil {
		t.Fatalf("NewStdioVerifier(pass): %v", err)
	}
	if passV.Name() != "citation_check" {
		t.Fatalf("Name() = %q, want %q", passV.Name(), "citation_check")
	}
	verdict, err := passV.Verify(ctx, agentloops.Artifact{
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

	// Missing citation causes verifier_pass to return a failing verdict.
	missingVerdict, err := passV.Verify(ctx, agentloops.Artifact{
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

	// Failing verifier pins Verdict.Verifier to the manifest name even if plugin spoofs another name.
	failV, err := plugin.NewStdioVerifier(ctx, testBinary(t),
		plugin.WithExtraEnv(testPluginModeEnv+"=verifier_fail"),
	)
	if err != nil {
		t.Fatalf("NewStdioVerifier(fail): %v", err)
	}
	failVerdict, err := failV.Verify(ctx, agentloops.Artifact{Format: "text", Content: "body"}, nil)
	if err != nil {
		t.Fatalf("Verify(fail): %v", err)
	}
	if failVerdict.Passed || failVerdict.Verifier != "policy_check" || len(failVerdict.Issues) != 1 {
		t.Fatalf("unexpected failing verdict: %+v", failVerdict)
	}

	// Fail-closed verifier cases: OK=false, nil verdict, non-zero exit, timeout, describe invalid.
	if _, err := plugin.NewStdioVerifier(ctx, testBinary(t),
		plugin.WithExtraEnv(testPluginModeEnv+"=verifier_describe_empty_name"),
	); err == nil {
		t.Fatal("expected NewStdioVerifier to reject empty verifier name")
	}

	for _, tc := range []struct {
		mode    string
		timeout time.Duration
	}{
		{mode: "verifier_err"},
		{mode: "verifier_nil_verdict"},
		{mode: "verifier_exit_nonzero"},
		{mode: "verifier_hang", timeout: 2 * time.Second},
	} {
		t.Run("verify/"+tc.mode, func(t *testing.T) {
			t.Parallel()
			opts := []plugin.StdioOption{
				plugin.WithExtraEnv(testPluginModeEnv + "=" + tc.mode),
			}
			if tc.timeout > 0 {
				opts = append(opts, plugin.WithTimeout(tc.timeout))
			}
			v, err := plugin.NewStdioVerifier(ctx, testBinary(t), opts...)
			if err != nil {
				t.Fatalf("NewStdioVerifier(%s): %v", tc.mode, err)
			}
			if _, err := v.Verify(ctx, agentloops.Artifact{Format: "text", Content: "x"}, nil); err == nil {
				t.Fatalf("expected Verify(%s) to fail closed with error, got nil", tc.mode)
			}
		})
	}
}

type failingFactReader struct{}

func (failingFactReader) Query(context.Context, agentloops.FactQuery) ([]agentloops.Fact, error) {
	return nil, errors.New("fact store unavailable")
}

func TestStdioVerifierPropagatesFactQueryError(t *testing.T) {
	ctx := context.Background()
	v, err := plugin.NewStdioVerifier(ctx, testBinary(t),
		plugin.WithExtraEnv(testPluginModeEnv+"=verifier_pass"),
	)
	if err != nil {
		t.Fatalf("NewStdioVerifier: %v", err)
	}
	_, err = v.Verify(ctx, agentloops.Artifact{
		Format:    "text",
		Content:   "claim",
		Citations: []string{"f1"},
	}, failingFactReader{})
	if err == nil || !strings.Contains(err.Error(), "fact store unavailable") {
		t.Fatalf("expected fact query error, got %v", err)
	}
}

func TestStdioOptionValidation(t *testing.T) {
	ctx := context.Background()
	bin := testBinary(t)

	cases := []struct {
		name string
		bin  string
		opts []plugin.StdioOption
	}{
		{name: "empty binary", bin: "  "},
		{name: "nul binary", bin: "bin\x00x"},
		{name: "zero timeout", bin: bin, opts: []plugin.StdioOption{plugin.WithTimeout(0)}},
		{name: "negative max output", bin: bin, opts: []plugin.StdioOption{plugin.WithMaxOutputBytes(-1)}},
		{name: "nul workdir", bin: bin, opts: []plugin.StdioOption{plugin.WithWorkDir("a\x00b")}},
		{name: "nul arg", bin: bin, opts: []plugin.StdioOption{plugin.WithArgs("ok", "bad\x00arg")}},
		{name: "bad env allowlist key", bin: bin, opts: []plugin.StdioOption{plugin.WithEnvAllowlist("BAD=KEY")}},
		{name: "empty env allowlist key", bin: bin, opts: []plugin.StdioOption{plugin.WithEnvAllowlist("")}},
		{name: "extra env missing equals", bin: bin, opts: []plugin.StdioOption{plugin.WithExtraEnv("NOEQUALS")}},
		{name: "extra env empty key", bin: bin, opts: []plugin.StdioOption{plugin.WithExtraEnv("=val")}},
		{name: "extra env nul", bin: bin, opts: []plugin.StdioOption{plugin.WithExtraEnv("K=v\x00")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := plugin.NewStdioTool(ctx, tc.bin, 0, tc.opts...); err == nil {
				t.Fatalf("NewStdioTool(%s): expected validation error, got nil", tc.name)
			}
			if _, err := plugin.NewStdioVerifier(ctx, tc.bin, tc.opts...); err == nil {
				t.Fatalf("NewStdioVerifier(%s): expected validation error, got nil", tc.name)
			}
		})
	}
}

func TestStdioToolURLMediaRequiresEgress(t *testing.T) {
	for access, wantErr := range map[agentloops.Access]bool{
		0: true, agentloops.AccessUntrustedInput: true, agentloops.AccessWrite: true, agentloops.AccessExec: true, agentloops.AccessEgress: false,
	} {
		tool, err := plugin.NewStdioTool(t.Context(), testBinary(t), access, plugin.WithExtraEnv(testPluginModeEnv+"=tool_url_media"))
		if err != nil {
			t.Fatalf("NewStdioTool: %v", err)
		}
		for _, input := range []string{`{"type":"image"}`, `{"type":"document"}`} {
			out, err := tool.Execute(t.Context(), json.RawMessage(input))
			if (err != nil) != wantErr || (len(out.Media) == 0) != wantErr {
				t.Errorf("access %d, %s: media=%v err=%v, want error %v", access, input, out.Media, err, wantErr)
			}
		}
	}
}
