//go:build unix

package workspace_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/descoped/agent-loops/tools/workspace"
)

func TestReadOnlySkipsAndRejectsFIFOWithoutHanging(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "ok.txt"), []byte("hello Ada\n"), 0o600); err != nil {
		t.Fatalf("write ok.txt: %v", err)
	}
	fifoPath := filepath.Join(root, "named.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if err := os.Symlink("named.fifo", filepath.Join(root, "fifo_link")); err != nil {
		t.Fatalf("symlink fifo: %v", err)
	}

	ws, err := workspace.NewReadOnly(root, true)
	if err != nil {
		t.Fatalf("NewReadOnly: %v", err)
	}
	defer func() { _ = ws.Close() }()

	tools := ws.Tools()
	readFile := toolByName(t, tools, "read_file")
	listFiles := toolByName(t, tools, "list_files")
	searchText := toolByName(t, tools, "search_text")

	// read_file must reject FIFO and symlink-to-FIFO via Stat before Open (no hang).
	for _, p := range []string{"named.fifo", "fifo_link"} {
		arg, _ := json.Marshal(map[string]string{"path": p})
		res, err := readFile.Execute(ctx, arg)
		if err != nil || !res.IsError {
			t.Fatalf("read_file(%q) expected recoverable error, got out=%+v err=%v", p, res, err)
		}
	}

	// list_files skips non-regular FIFO entries and returns only regular files.
	res, err := listFiles.Execute(ctx, json.RawMessage(`{}`))
	if err != nil || res.IsError {
		t.Fatalf("list_files failed: out=%+v err=%v", res, err)
	}
	var lfOut struct {
		Entries []string `json:"entries"`
	}
	if err := json.Unmarshal([]byte(res.Content), &lfOut); err != nil {
		t.Fatalf("decode list_files: %v", err)
	}
	if !slices.Equal(lfOut.Entries, []string{"ok.txt"}) {
		t.Fatalf("list_files got %v, want [ok.txt]", lfOut.Entries)
	}

	// search_text skips FIFO and symlink-to-FIFO without blocking on Open.
	res, err = searchText.Execute(ctx, json.RawMessage(`{"query":"Ada"}`))
	if err != nil || res.IsError {
		t.Fatalf("search_text failed: out=%+v err=%v", res, err)
	}
	var stOut struct {
		Matches []workspace.Match `json:"matches"`
	}
	if err := json.Unmarshal([]byte(res.Content), &stOut); err != nil {
		t.Fatalf("decode search_text: %v", err)
	}
	if len(stOut.Matches) != 1 || stOut.Matches[0].Path != "ok.txt" {
		t.Fatalf("search_text got %+v, want single match in ok.txt", stOut.Matches)
	}
}
