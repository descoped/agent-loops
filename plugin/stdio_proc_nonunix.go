//go:build !unix

package plugin

import (
	"errors"
	"os"
	"os/exec"
	"time"
)

// setProcAttr configures bounded termination on non-Unix platforms.
func setProcAttr(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd == nil || cmd.Process == nil {
			return nil
		}
		err := cmd.Process.Kill()
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
}

// reapProcessGroup is a no-op on non-Unix platforms without process-group kill.
func reapProcessGroup(_ *exec.Cmd) {}
