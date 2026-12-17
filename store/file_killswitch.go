package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	agentloops "github.com/descoped/agent-loops"
)

const defaultKillReason = "kill switch active"

var _ agentloops.KillSwitch = (*FileKillSwitch)(nil)

// FileKillSwitch halts execution whenever a configured sentinel file exists.
// Any non-NotExist read error (such as a directory or permission failure) is returned
// so the caller fails closed.
type FileKillSwitch struct {
	path string
}

// NewFileKillSwitch creates a FileKillSwitch watching path.
func NewFileKillSwitch(path string) *FileKillSwitch {
	return &FileKillSwitch{path: path}
}

// Check inspects the sentinel file. Absence means unhalted; presence means halted;
// any other read error is returned so callers fail closed.
func (k *FileKillSwitch) Check(ctx context.Context) (agentloops.KillStatus, error) {
	if err := ctx.Err(); err != nil {
		return agentloops.KillStatus{}, err
	}
	if strings.TrimSpace(k.path) == "" {
		return agentloops.KillStatus{}, errors.New("kill switch path must not be empty")
	}
	data, err := os.ReadFile(k.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return agentloops.KillStatus{Halted: false}, nil
		}
		return agentloops.KillStatus{}, fmt.Errorf("read kill switch %q: %w", k.path, err)
	}
	reason := strings.TrimSpace(string(data))
	if reason == "" {
		reason = defaultKillReason
	}
	return agentloops.KillStatus{Halted: true, Reason: reason}, nil
}
