package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/tools/workspace"
)

func TestReadWriteAccessFlagsAndSchemas(t *testing.T) {
	dir := t.TempDir()

	// Without WithAllowedCommands, run_command must not be registered (fail closed).
	noExec, err := workspace.NewReadWrite(dir, false, workspace.WithROOptions(workspace.WithMaxFileBytes(16)))
	if err != nil {
		t.Fatalf("NewReadWrite noExec: %v", err)
	}
	defer func() { _ = noExec.Close() }()

	if len(noExec.Tools()) != 5 {
		t.Fatalf("expected 5 tools without allowed commands, got %d", len(noExec.Tools()))
	}
	for _, tool := range noExec.Tools() {
		if tool.Definition().Name == "run_command" {
			t.Fatalf("run_command must not be registered when allowed commands are empty")
		}
	}

	// Trusted with allowed commands.
	trusted, err := workspace.NewReadWrite(dir, false, workspace.WithAllowedCommands("echo"))
	if err != nil {
		t.Fatalf("NewReadWrite trusted: %v", err)
	}
	defer func() { _ = trusted.Close() }()

	if len(trusted.Tools()) != 6 {
		t.Fatalf("expected 6 tools with allowed commands, got %d", len(trusted.Tools()))
	}
	wantTrusted := map[string]agentloops.Access{
		"read_file":   0,
		"list_files":  0,
		"search_text": 0,
		"write_file":  agentloops.AccessWrite,
		"edit_file":   agentloops.AccessWrite,
		"run_command": agentloops.AccessExec,
	}
	for _, tool := range trusted.Tools() {
		name := tool.Definition().Name
		want, ok := wantTrusted[name]
		if !ok {
			t.Fatalf("unexpected tool %q", name)
		}
		if tool.Access() != want {
			t.Fatalf("trusted tool %q Access() = %v, want %v", name, tool.Access(), want)
		}
		schema, ok := tool.Definition().InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("tool %q InputSchema is %T, want map[string]any", name, tool.Definition().InputSchema)
		}
		if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
			t.Fatalf("tool %q must set additionalProperties: false, got %+v", name, schema)
		}
	}

	// Untrusted adds AccessUntrustedInput to every tool.
	untrusted, err := workspace.NewReadWrite(dir, true, workspace.WithAllowedCommands("echo"))
	if err != nil {
		t.Fatalf("NewReadWrite untrusted: %v", err)
	}
	defer func() { _ = untrusted.Close() }()

	for _, tool := range untrusted.Tools() {
		name := tool.Definition().Name
		want := wantTrusted[name] | agentloops.AccessUntrustedInput
		if tool.Access() != want {
			t.Fatalf("untrusted tool %q Access() = %v, want %v", name, tool.Access(), want)
		}
	}

	// Unknown JSON fields rejected as recoverable errors on all new tools.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"write_file", `{"path":"a.txt","content":"hi","extra":1}`},
		{"edit_file", `{"path":"a.txt","target":"a","replacement":"b","extra":1}`},
		{"run_command", `{"command":"echo","extra":1}`},
	} {
		tool := toolByName(t, trusted.Tools(), tc.name)
		out, err := tool.Execute(context.Background(), json.RawMessage(tc.raw))
		if err != nil || !out.IsError {
			t.Fatalf("%s unknown field: expected recoverable error, got out=%+v err=%v", tc.name, out, err)
		}
	}

	// Invalid constructor options fail cleanly.
	if _, err := workspace.NewReadWrite("", false); err == nil {
		t.Fatalf("expected error on empty rootDir")
	}
	if _, err := workspace.NewReadWrite(dir, false, workspace.WithMaxWriteBytes(0)); err == nil {
		t.Fatalf("expected error on non-positive maxWriteBytes")
	}
	if _, err := workspace.NewReadWrite(dir, false, workspace.WithMaxCommandOutputBytes(0)); err == nil {
		t.Fatalf("expected error on non-positive maxCommandOutputBytes")
	}
	if _, err := workspace.NewReadWrite(dir, false, workspace.WithCommandTimeout(0)); err == nil {
		t.Fatalf("expected error on non-positive commandTimeout")
	}
	if _, err := workspace.NewReadWrite(dir, false, workspace.WithAllowedCommands("/bin/echo")); err == nil {
		t.Fatalf("expected error on command with path separator")
	}
	if _, err := workspace.NewReadWrite(dir, false, workspace.WithEnvAllowlist("BAD=KEY")); err == nil {
		t.Fatalf("expected error on env key containing '='")
	}
}

func TestWriteFileHappyPathCapsAndSecurity(t *testing.T) {
	ctx := context.Background()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("original-outside"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "existing_dir"), 0o755); err != nil {
		t.Fatalf("mkdir existing_dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "inside.txt"), []byte("inside"), 0o600); err != nil {
		t.Fatalf("write inside: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "escape.txt")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(root, "escape_dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if err := os.Symlink("inside.txt", filepath.Join(root, "local_link.txt")); err != nil {
		t.Fatalf("local symlink: %v", err)
	}

	ws, err := workspace.NewReadWrite(root, true, workspace.WithMaxWriteBytes(64))
	if err != nil {
		t.Fatalf("NewReadWrite: %v", err)
	}
	defer func() { _ = ws.Close() }()

	tools := ws.Tools()
	writeFile := toolByName(t, tools, "write_file")
	readFile := toolByName(t, tools, "read_file")

	// Create nested file.
	out, err := writeFile.Execute(ctx, json.RawMessage(`{"path":"nested/dir/hello.txt","content":"hello Ada\n"}`))
	if err != nil || out.IsError {
		t.Fatalf("write_file nested failed: out=%+v err=%v", out, err)
	}
	var wfOut struct {
		Path         string `json:"path"`
		BytesWritten int    `json:"bytes_written"`
	}
	if err := json.Unmarshal([]byte(out.Content), &wfOut); err != nil {
		t.Fatalf("decode write_file output: %v", err)
	}
	if wfOut.Path != "nested/dir/hello.txt" || wfOut.BytesWritten != len("hello Ada\n") {
		t.Fatalf("unexpected write_file output: %+v", wfOut)
	}

	// Overwrite existing file atomically and read back via composed read_file.
	out, err = writeFile.Execute(ctx, json.RawMessage(`{"path":"nested/dir/hello.txt","content":"updated Ada\n"}`))
	if err != nil || out.IsError {
		t.Fatalf("write_file overwrite failed: out=%+v err=%v", out, err)
	}
	rfRes, err := readFile.Execute(ctx, json.RawMessage(`{"path":"nested/dir/hello.txt"}`))
	if err != nil || rfRes.IsError {
		t.Fatalf("read_file after write failed: out=%+v err=%v", rfRes, err)
	}
	if !strings.Contains(rfRes.Content, "updated Ada") {
		t.Fatalf("expected updated content, got %s", rfRes.Content)
	}

	// Reject content exceeding maxWriteBytes.
	bigArg, _ := json.Marshal(map[string]string{
		"path":    "too_big.txt",
		"content": strings.Repeat("a", 65),
	})
	out, err = writeFile.Execute(ctx, bigArg)
	if err != nil || !out.IsError {
		t.Fatalf("expected recoverable size-cap error, got out=%+v err=%v", out, err)
	}

	// Reject traversal, absolute, .git metadata, symlinks, and directory targets.
	badPaths := []string{
		"../outside.txt",
		"sub/../../outside.txt",
		"/tmp/evil.txt",
		`a\b.txt`,
		".",
		"",
		".git/config",
		".git/hooks/pre-commit",
		"sub/.git/HEAD",
		"escape.txt",
		"escape_dir/new.txt",
		"local_link.txt",
		"existing_dir",
	}
	for _, p := range badPaths {
		arg, _ := json.Marshal(map[string]string{"path": p, "content": "pwned"})
		out, err = writeFile.Execute(ctx, arg)
		if err != nil {
			t.Errorf("write_file(%q) returned infra error %v, want recoverable DomainError", p, err)
			continue
		}
		if !out.IsError {
			t.Errorf("write_file(%q) unexpectedly succeeded: %s", p, out.Content)
		}
	}

	// Verify outside file was not modified.
	gotOutside, err := os.ReadFile(outsideFile)
	if err != nil || string(gotOutside) != "original-outside" {
		t.Fatalf("outside file changed: got %q err=%v", string(gotOutside), err)
	}

	// Calling after Close returns an infrastructure error (os.ErrClosed).
	if err := ws.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, err = writeFile.Execute(ctx, json.RawMessage(`{"path":"after_close.txt","content":"hi"}`))
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected os.ErrClosed after Close, got %v", err)
	}
}

func TestEditFileHappyPathErrorsAndSecurity(t *testing.T) {
	ctx := context.Background()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("hello Ada"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "doc.txt"), []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatalf("write doc: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "dup.txt"), []byte("Ada\nAda\n"), 0o600); err != nil {
		t.Fatalf("write dup: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin.dat"), []byte{'a', 0x00, 'b'}, 0o600); err != nil {
		t.Fatalf("write bin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "bad_utf8.txt"), []byte{0xff, 0xfe, 'a'}, 0o600); err != nil {
		t.Fatalf("write bad utf8: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "big.txt"), []byte(strings.Repeat("x", 100)), 0o600); err != nil {
		t.Fatalf("write big: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "escape.txt")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(root, "escape_dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := syscall.Mkfifo(filepath.Join(root, "pipe.fifo"), 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
	}

	ws, err := workspace.NewReadWrite(root, false, workspace.WithMaxWriteBytes(64))
	if err != nil {
		t.Fatalf("NewReadWrite: %v", err)
	}
	defer func() { _ = ws.Close() }()

	editFile := toolByName(t, ws.Tools(), "edit_file")

	// Single exact match succeeds.
	out, err := editFile.Execute(ctx, json.RawMessage(`{"path":"doc.txt","target":"beta","replacement":"BETA"}`))
	if err != nil || out.IsError {
		t.Fatalf("edit_file happy path failed: out=%+v err=%v", out, err)
	}
	gotDoc, err := os.ReadFile(filepath.Join(root, "doc.txt"))
	if err != nil || string(gotDoc) != "alpha\nBETA\ngamma\n" {
		t.Fatalf("unexpected doc.txt after edit: %q err=%v", string(gotDoc), err)
	}

	// Failure cases must all return recoverable ToolOutput{IsError: true}.
	cases := []struct {
		name string
		arg  map[string]string
	}{
		{"empty target", map[string]string{"path": "doc.txt", "target": "", "replacement": "x"}},
		{"zero matches", map[string]string{"path": "doc.txt", "target": "missing", "replacement": "x"}},
		{"multiple matches", map[string]string{"path": "dup.txt", "target": "Ada", "replacement": "Grace"}},
		{"binary file", map[string]string{"path": "bin.dat", "target": "a", "replacement": "z"}},
		{"invalid utf8", map[string]string{"path": "bad_utf8.txt", "target": "a", "replacement": "z"}},
		{"file exceeds cap", map[string]string{"path": "big.txt", "target": "xxx", "replacement": "y"}},
		{"edit exceeds cap", map[string]string{"path": "doc.txt", "target": "BETA", "replacement": strings.Repeat("Z", 80)}},
		{"missing file", map[string]string{"path": "nope.txt", "target": "a", "replacement": "b"}},
		{"escaping symlink", map[string]string{"path": "escape.txt", "target": "Ada", "replacement": "Grace"}},
		{"escaping dir symlink", map[string]string{"path": "escape_dir/outside.txt", "target": "Ada", "replacement": "Grace"}},
		{"git metadata", map[string]string{"path": ".git/config", "target": "a", "replacement": "b"}},
	}
	if runtime.GOOS != "windows" {
		cases = append(cases, struct {
			name string
			arg  map[string]string
		}{"fifo non-blocking", map[string]string{"path": "pipe.fifo", "target": "a", "replacement": "b"}})
	}
	for _, tc := range cases {
		raw, _ := json.Marshal(tc.arg)
		out, err := editFile.Execute(ctx, raw)
		if err != nil {
			t.Errorf("%s: returned infra error %v, want recoverable DomainError", tc.name, err)
			continue
		}
		if !out.IsError {
			t.Errorf("%s: expected IsError=true, got %+v", tc.name, out)
		}
	}

	// Ensure outside file remained untouched.
	gotOutside, err := os.ReadFile(outsideFile)
	if err != nil || string(gotOutside) != "hello Ada" {
		t.Fatalf("outside file changed: %q err=%v", string(gotOutside), err)
	}
}

func TestRunCommandAllowlistEnvScrubbingAndOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix command test")
	}
	ctx := context.Background()
	outsideDir := t.TempDir()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(root, "escape_dir")); err != nil {
		t.Fatalf("symlink escape_dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatalf("write note: %v", err)
	}

	t.Setenv("OPENAI_API_KEY", "secret-openai-test-val")
	t.Setenv("ANTHROPIC_API_KEY", "secret-anthropic-test-val")
	t.Setenv("GEMINI_API_KEY", "secret-gemini-test-val")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-aws-test-val")
	t.Setenv("GITHUB_TOKEN", "secret-gh-test-val")
	t.Setenv("AGENT_LOOPS_ALLOWED_ENV", "allowed-visible-val")

	ws, err := workspace.NewReadWrite(root, true,
		workspace.WithAllowedCommands("echo", "env", "pwd", "false"),
		workspace.WithEnvAllowlist("AGENT_LOOPS_ALLOWED_ENV"),
		workspace.WithMaxCommandOutputBytes(40),
	)
	if err != nil {
		t.Fatalf("NewReadWrite: %v", err)
	}
	defer func() { _ = ws.Close() }()

	runCmd := toolByName(t, ws.Tools(), "run_command")

	// Disallowed command rejected.
	for _, bad := range []string{"rm", "sh", "/bin/echo", "../echo", ""} {
		raw, _ := json.Marshal(map[string]any{"command": bad})
		out, err := runCmd.Execute(ctx, raw)
		if err != nil || !out.IsError {
			t.Fatalf("command %q: expected recoverable error, got out=%+v err=%v", bad, out, err)
		}
	}

	// Shell metacharacters are passed literally, never interpreted by a shell.
	out, err := runCmd.Execute(ctx, json.RawMessage(`{"command":"echo","args":["hello; echo PWNED $(id)"]}`))
	if err != nil || out.IsError {
		t.Fatalf("echo failed: out=%+v err=%v", out, err)
	}
	var cmdOut struct {
		ExitCode  int    `json:"exit_code"`
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(out.Content), &cmdOut); err != nil {
		t.Fatalf("decode echo: %v", err)
	}
	if cmdOut.ExitCode != 0 || cmdOut.Stdout != "hello; echo PWNED $(id)\n" || cmdOut.Truncated {
		t.Fatalf("unexpected literal echo output: %+v", cmdOut)
	}

	// Env scrubbing: secrets must not leak, allowlisted env must appear.
	wsEnv, err := workspace.NewReadWrite(root, false,
		workspace.WithAllowedCommands("env"),
		workspace.WithEnvAllowlist("AGENT_LOOPS_ALLOWED_ENV"),
	)
	if err != nil {
		t.Fatalf("NewReadWrite env: %v", err)
	}
	defer func() { _ = wsEnv.Close() }()

	envRes, err := toolByName(t, wsEnv.Tools(), "run_command").Execute(ctx, json.RawMessage(`{"command":"env"}`))
	if err != nil || envRes.IsError {
		t.Fatalf("env failed: out=%+v err=%v", envRes, err)
	}
	if err := json.Unmarshal([]byte(envRes.Content), &cmdOut); err != nil {
		t.Fatalf("decode env: %v", err)
	}
	for _, forbidden := range []string{
		"OPENAI_API_KEY", "secret-openai-test-val",
		"ANTHROPIC_API_KEY", "secret-anthropic-test-val",
		"GEMINI_API_KEY", "secret-gemini-test-val",
		"AWS_SECRET_ACCESS_KEY", "secret-aws-test-val",
		"GITHUB_TOKEN", "secret-gh-test-val",
	} {
		if strings.Contains(cmdOut.Stdout, forbidden) {
			t.Fatalf("scrubbed env leaked %q:\n%s", forbidden, cmdOut.Stdout)
		}
	}
	if !strings.Contains(cmdOut.Stdout, "AGENT_LOOPS_ALLOWED_ENV=allowed-visible-val") {
		t.Fatalf("expected allowlisted env var in output:\n%s", cmdOut.Stdout)
	}

	// Relative dir works inside workspace, rejects traversal/symlinks/files.
	wsPwd, err := workspace.NewReadWrite(root, false, workspace.WithAllowedCommands("pwd"))
	if err != nil {
		t.Fatalf("NewReadWrite pwd: %v", err)
	}
	defer func() { _ = wsPwd.Close() }()
	pwdTool := toolByName(t, wsPwd.Tools(), "run_command")

	pwdRes, err := pwdTool.Execute(ctx, json.RawMessage(`{"command":"pwd","dir":"sub"}`))
	if err != nil || pwdRes.IsError {
		t.Fatalf("pwd sub failed: out=%+v err=%v", pwdRes, err)
	}
	if err := json.Unmarshal([]byte(pwdRes.Content), &cmdOut); err != nil {
		t.Fatalf("decode pwd: %v", err)
	}
	canonSub, _ := filepath.EvalSymlinks(filepath.Join(root, "sub"))
	if strings.TrimSpace(cmdOut.Stdout) != canonSub {
		t.Fatalf("pwd dir = %q, want %q", strings.TrimSpace(cmdOut.Stdout), canonSub)
	}
	for _, badDir := range []string{"..", "/tmp", "escape_dir", "note.txt"} {
		raw, _ := json.Marshal(map[string]any{"command": "pwd", "dir": badDir})
		res, err := pwdTool.Execute(ctx, raw)
		if err != nil || !res.IsError {
			t.Fatalf("pwd dir %q: expected recoverable error, got out=%+v err=%v", badDir, res, err)
		}
	}

	// Non-zero exit code returned as normal ToolOutput with exit_code != 0.
	failRes, err := runCmd.Execute(ctx, json.RawMessage(`{"command":"false"}`))
	if err != nil || failRes.IsError {
		t.Fatalf("false should return ToolOutput with non-zero exit_code, got out=%+v err=%v", failRes, err)
	}
	if err := json.Unmarshal([]byte(failRes.Content), &cmdOut); err != nil {
		t.Fatalf("decode false: %v", err)
	}
	if cmdOut.ExitCode == 0 {
		t.Fatalf("expected non-zero exit_code for false, got %+v", cmdOut)
	}

	// Output truncation capped at maxCommandOutputBytes=40.
	longArg, _ := json.Marshal(map[string]any{
		"command": "echo",
		"args":    []string{strings.Repeat("A", 120)},
	})
	truncRes, err := runCmd.Execute(ctx, longArg)
	if err != nil || truncRes.IsError {
		t.Fatalf("echo long failed: out=%+v err=%v", truncRes, err)
	}
	if err := json.Unmarshal([]byte(truncRes.Content), &cmdOut); err != nil {
		t.Fatalf("decode truncated echo: %v", err)
	}
	if !cmdOut.Truncated || !strings.Contains(cmdOut.Stdout, "...[truncated]") {
		t.Fatalf("expected truncated stdout with marker, got %+v", cmdOut)
	}
}

func TestRunCommandTimeoutAndProcessGroupKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process group test")
	}
	root := t.TempDir()

	ws, err := workspace.NewReadWrite(root, false,
		workspace.WithAllowedCommands("sh"),
		workspace.WithCommandTimeout(300*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewReadWrite: %v", err)
	}
	defer func() { _ = ws.Close() }()

	runCmd := toolByName(t, ws.Tools(), "run_command")

	// Child spawns a background grandchild sleeper, records grandchild PID, and waits.
	pidFile := filepath.Join(root, "grandchild.pid")
	script := `sleep 60 & echo $! > grandchild.pid; wait`
	arg, _ := json.Marshal(map[string]any{
		"command": "sh",
		"args":    []string{"-c", script},
	})

	start := time.Now()
	out, err := runCmd.Execute(context.Background(), arg)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("expected recoverable DomainError on inner timeout, got infra err=%v", err)
	}
	if !out.IsError || !strings.Contains(out.Content, "timed out") {
		t.Fatalf("expected timeout ToolOutput{IsError:true}, got %+v", out)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("timeout took too long (%s); process group kill may have stalled", elapsed)
	}

	assertPIDDead(t, pidFile)

	// Outer context cancellation must also kill the process group and return context.Canceled.
	pidFile2 := filepath.Join(root, "grandchild2.pid")
	script2 := `sleep 60 & echo $! > grandchild2.pid; wait`
	arg2, _ := json.Marshal(map[string]any{
		"command": "sh",
		"args":    []string{"-c", script2},
	})
	wsLong, err := workspace.NewReadWrite(root, false,
		workspace.WithAllowedCommands("sh"),
		workspace.WithCommandTimeout(10*time.Second),
	)
	if err != nil {
		t.Fatalf("NewReadWrite long: %v", err)
	}
	defer func() { _ = wsLong.Close() }()

	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		// Wait briefly for grandchild2.pid to be created before cancelling.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(pidFile2); err == nil && len(strings.TrimSpace(string(data))) > 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		cancel()
	}()

	_, err = toolByName(t, wsLong.Tools(), "run_command").Execute(cancelCtx, arg2)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on outer cancel, got %v", err)
	}
	assertPIDDead(t, pidFile2)
}

func assertPIDDead(t *testing.T, pidFile string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file %s: %v", pidFile, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid grandchild pid %q: %v", string(raw), err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Clean up if the assertion is about to fail so we never leak a sleeper.
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived process-group kill", pid)
}
