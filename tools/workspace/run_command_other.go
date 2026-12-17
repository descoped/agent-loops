//go:build unix && !linux

package workspace

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// setProcAttr configures process-group isolation for child commands on non-Linux
// Unix platforms so cancellation and timeout terminate the entire process group.
//
// Note: os.Root confines Go file operations only and is not a child-process
// sandbox, and PR_SET_DUMPABLE=0 is Linux-only. Untrusted workloads should run
// inside an external container or OS sandbox.
func setProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return killProcessGroup(cmd)
	}
	cmd.WaitDelay = 2 * time.Second
}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
