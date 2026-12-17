//go:build unix

package plugin_test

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

	"github.com/descoped/agent-loops/plugin"
)

func TestStdioToolTimeoutAndCancelKillProcessGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmpDir := t.TempDir()

	// Inner timeout kills child and grandchild process group promptly.
	pidFile1 := filepath.Join(tmpDir, "grandchild1.pid")
	tool, err := plugin.NewStdioTool(ctx, testBinary(t), 0,
		plugin.WithTimeout(2500*time.Millisecond),
		plugin.WithExtraEnv(
			testPluginModeEnv+"=tool_hang",
			testPluginPIDFileEnv+"="+pidFile1,
		),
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
		t.Fatalf("unexpected timeout output: %+v", out)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("timeout took too long (%s); process group kill may have stalled", elapsed)
	}
	assertPIDDead(t, pidFile1)

	// Outer context cancellation also kills child and grandchild process group.
	pidFile2 := filepath.Join(tmpDir, "grandchild2.pid")
	longTool, err := plugin.NewStdioTool(ctx, testBinary(t), 0,
		plugin.WithTimeout(15*time.Second),
		plugin.WithExtraEnv(
			testPluginModeEnv+"=tool_hang",
			testPluginPIDFileEnv+"="+pidFile2,
		),
	)
	if err != nil {
		t.Fatalf("NewStdioTool(long): %v", err)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	go func() {
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			if data, readErr := os.ReadFile(pidFile2); readErr == nil && len(strings.TrimSpace(string(data))) > 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		cancel()
	}()

	_, err = longTool.Execute(cancelCtx, json.RawMessage(`{}`))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on outer cancel, got %v", err)
	}
	assertPIDDead(t, pidFile2)
}

func TestStdioToolExitsZeroReapsOrphanGrandchild(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pidFile := filepath.Join(t.TempDir(), "orphan.pid")

	tool, err := plugin.NewStdioTool(ctx, testBinary(t), 0,
		plugin.WithExtraEnv(
			testPluginModeEnv+"=tool_orphan",
			testPluginPIDFileEnv+"="+pidFile,
		),
	)
	if err != nil {
		t.Fatalf("NewStdioTool: %v", err)
	}

	out, err := tool.Execute(ctx, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out.IsError || out.Content != "done" {
		t.Fatalf("unexpected output: %+v", out)
	}
	assertPIDDead(t, pidFile)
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
		if errors.Is(err, syscall.ESRCH) || isLinuxZombie(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived process-group kill", pid)
}

func isLinuxZombie(pid int) bool {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+2 >= len(s) {
		return false
	}
	fields := strings.Fields(s[idx+1:])
	return len(fields) > 0 && fields[0] == "Z"
}
