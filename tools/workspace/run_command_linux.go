//go:build linux

package workspace

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

const prSetDumpable = 4

var dumpableOnce sync.Once

// setProcAttr configures process-group isolation for child commands on Linux
// and sets PR_SET_DUMPABLE=0 once on the host process to block same-UID ptrace
// and /proc/<pid>/mem inspection by spawned children.
//
// Note: os.Root confines Go file operations only and is not a child-process
// sandbox; PR_SET_DUMPABLE is Linux-only. Untrusted workloads should run inside
// an external container or OS sandbox.
func setProcAttr(cmd *exec.Cmd) {
	dumpableOnce.Do(func() {
		_, _, _ = syscall.Syscall6(syscall.SYS_PRCTL, prSetDumpable, 0, 0, 0, 0, 0)
	})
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
