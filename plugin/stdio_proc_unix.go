//go:build unix

package plugin

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// setProcAttr isolates the child subprocess in its own process group so timeout
// or cancellation terminates the child and all of its descendants.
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

// reapProcessGroup terminates any surviving members of the plugin's process
// group after cmd.Run returns so daemonized grandchildren cannot outlive an
// invocation that exited cleanly.
func reapProcessGroup(cmd *exec.Cmd) {
	_ = killProcessGroup(cmd)
}
