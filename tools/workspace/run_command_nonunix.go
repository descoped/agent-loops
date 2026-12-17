//go:build !unix

package workspace

import (
	"os/exec"
	"time"
)

// setProcAttr configures bounded termination on non-Unix platforms.
//
// Note: os.Root confines Go file operations only and is not a child-process
// sandbox; Unix process-group kill and Linux PR_SET_DUMPABLE are unavailable
// on this platform.
func setProcAttr(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd == nil || cmd.Process == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = 2 * time.Second
}
