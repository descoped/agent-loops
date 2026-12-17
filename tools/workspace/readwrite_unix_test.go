//go:build unix

package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/descoped/agent-loops/tools/workspace"
)

func TestEditFileRejectsFIFOWithoutBlocking(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "pipe.fifo"), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	ws, err := workspace.NewReadWrite(root, false)
	if err != nil {
		t.Fatalf("NewReadWrite: %v", err)
	}
	defer func() { _ = ws.Close() }()

	editFile := toolByName(t, ws.Tools(), "edit_file")
	out, err := editFile.Execute(ctx, json.RawMessage(`{"path":"pipe.fifo","target":"a","replacement":"b"}`))
	if err != nil {
		t.Fatalf("edit_file FIFO returned infra error %v, want recoverable DomainError", err)
	}
	if !out.IsError {
		t.Fatalf("edit_file FIFO expected IsError=true, got %+v", out)
	}
}

func TestRunCommandTimeoutAndProcessGroupKill(t *testing.T) {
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
