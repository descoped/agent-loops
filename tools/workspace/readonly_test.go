package workspace_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/tools/workspace"
)

func toolByName(t *testing.T, tools []agentloops.Tool, name string) agentloops.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Definition().Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil
}

func TestReadOnlyAccessFlagsAndSchemas(t *testing.T) {
	dir := t.TempDir()

	trusted, err := workspace.NewReadOnly(dir, false)
	if err != nil {
		t.Fatalf("NewReadOnly trusted: %v", err)
	}
	defer func() { _ = trusted.Close() }()

	if trusted.Access() != 0 || !trusted.Access().IsReadOnly() {
		t.Fatalf("trusted Access() = %v, want 0 (read-only)", trusted.Access())
	}
	for _, tool := range trusted.Tools() {
		if tool.Access() != 0 || !tool.Access().IsReadOnly() {
			t.Fatalf("trusted tool %q Access() = %v, want 0", tool.Definition().Name, tool.Access())
		}
		schema, ok := tool.Definition().InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("tool %q InputSchema is %T, want map[string]any", tool.Definition().Name, tool.Definition().InputSchema)
		}
		if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
			t.Fatalf("tool %q must set additionalProperties: false, got %+v", tool.Definition().Name, schema)
		}
	}

	untrusted, err := workspace.NewReadOnly(dir, true)
	if err != nil {
		t.Fatalf("NewReadOnly untrusted: %v", err)
	}
	defer func() { _ = untrusted.Close() }()

	if untrusted.Access() != agentloops.AccessUntrustedInput || !untrusted.Access().IsReadOnly() {
		t.Fatalf("untrusted Access() = %v, want AccessUntrustedInput (read-only)", untrusted.Access())
	}
	for _, tool := range untrusted.Tools() {
		if tool.Access() != agentloops.AccessUntrustedInput || !tool.Access().IsReadOnly() {
			t.Fatalf("untrusted tool %q Access() = %v, want AccessUntrustedInput", tool.Definition().Name, tool.Access())
		}
	}

	// Unknown JSON fields rejected as recoverable ToolOutput{IsError: true}.
	rf := toolByName(t, trusted.Tools(), "read_file")
	out, err := rf.Execute(context.Background(), json.RawMessage(`{"path":"a.txt","extra":1}`))
	if err != nil || !out.IsError {
		t.Fatalf("expected recoverable error for unknown field, got out=%+v err=%v", out, err)
	}
}

func TestReadOnlyToolsHappyPathAndCaps(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	files := map[string][]byte{
		"b.txt":           []byte("line1\nline2 Ada\nline3\n"),
		"a.txt":           []byte("hello Ada\nsecond line\n"),
		"sub/c.txt":       []byte("nested Ada match\n"),
		"sub/bin.dat":     {0x00, 0x01, 'A', 'd', 'a', 0x00},
		"sub/big.txt":     []byte(strings.Repeat("Ada\n", 40)),
		"utf8.txt":        []byte("ééééé"),
		"bad_utf8.bin":    {0xff, 0xfe, 'a', 'b'},
		"empty_dir/.keep": []byte("keep"),
	}
	for rel, data := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	ws, err := workspace.NewReadOnly(root, true,
		workspace.WithMaxFileBytes(32),
		workspace.WithMaxEntries(4),
		workspace.WithMaxMatches(2),
	)
	if err != nil {
		t.Fatalf("NewReadOnly: %v", err)
	}
	defer func() { _ = ws.Close() }()

	tools := ws.Tools()
	readFile := toolByName(t, tools, "read_file")
	listFiles := toolByName(t, tools, "list_files")
	searchText := toolByName(t, tools, "search_text")

	// read_file happy path.
	res, err := readFile.Execute(ctx, json.RawMessage(`{"path":"a.txt"}`))
	if err != nil || res.IsError {
		t.Fatalf("read_file a.txt failed: out=%+v err=%v", res, err)
	}
	var rfOut struct {
		Path      string `json:"path"`
		Content   string `json:"content"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(res.Content), &rfOut); err != nil {
		t.Fatalf("decode read_file: %v", err)
	}
	if rfOut.Path != "a.txt" || rfOut.Content != "hello Ada\nsecond line\n" || rfOut.Truncated {
		t.Fatalf("unexpected read_file output: %+v", rfOut)
	}

	// read_file truncation at maxFileBytes.
	res, err = readFile.Execute(ctx, json.RawMessage(`{"path":"sub/big.txt"}`))
	if err != nil || res.IsError {
		t.Fatalf("read_file big.txt failed: out=%+v err=%v", res, err)
	}
	if err := json.Unmarshal([]byte(res.Content), &rfOut); err != nil {
		t.Fatalf("decode truncated read_file: %v", err)
	}
	if !rfOut.Truncated || len(rfOut.Content) != 32 {
		t.Fatalf("expected truncated 32-byte output, got truncated=%v len=%d", rfOut.Truncated, len(rfOut.Content))
	}

	// read_file UTF-8 multi-byte boundary safety (both odd and even cut boundaries).
	for _, capBytes := range []int{4, 5} {
		wsSmall, err := workspace.NewReadOnly(root, false, workspace.WithMaxFileBytes(capBytes))
		if err != nil {
			t.Fatalf("NewReadOnly small(%d): %v", capBytes, err)
		}
		res, err = toolByName(t, wsSmall.Tools(), "read_file").Execute(ctx, json.RawMessage(`{"path":"utf8.txt"}`))
		_ = wsSmall.Close()
		if err != nil || res.IsError {
			t.Fatalf("read_file utf8.txt cap=%d failed: out=%+v err=%v", capBytes, res, err)
		}
		if err := json.Unmarshal([]byte(res.Content), &rfOut); err != nil {
			t.Fatalf("decode utf8 read_file: %v", err)
		}
		if !rfOut.Truncated || rfOut.Content != "éé" {
			t.Fatalf("expected valid UTF-8 truncation 'éé' for cap=%d, got %+v", capBytes, rfOut)
		}
	}

	// read_file rejects binary data (NUL bytes) and invalid UTF-8 as recoverable DomainError.
	for _, binPath := range []string{"sub/bin.dat", "bad_utf8.bin"} {
		arg, _ := json.Marshal(map[string]string{"path": binPath})
		res, err = readFile.Execute(ctx, arg)
		if err != nil || !res.IsError {
			t.Fatalf("read_file(%q) expected recoverable error for binary/non-UTF-8, got out=%+v err=%v", binPath, res, err)
		}
	}

	// read_file rejects directories cleanly as recoverable domain error.
	res, err = readFile.Execute(ctx, json.RawMessage(`{"path":"sub"}`))
	if err != nil || !res.IsError {
		t.Fatalf("read_file directory expected recoverable error, got out=%+v err=%v", res, err)
	}

	// list_files capped at maxEntries=4 and lexicographically sorted.
	res, err = listFiles.Execute(ctx, json.RawMessage(`{}`))
	if err != nil || res.IsError {
		t.Fatalf("list_files failed: out=%+v err=%v", res, err)
	}
	var lfOut struct {
		Entries   []string `json:"entries"`
		Truncated bool     `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(res.Content), &lfOut); err != nil {
		t.Fatalf("decode list_files: %v", err)
	}
	if !lfOut.Truncated || len(lfOut.Entries) != 4 || !slices.IsSorted(lfOut.Entries) {
		t.Fatalf("unexpected list_files output: %+v", lfOut)
	}

	// list_files in subdir without truncation.
	res, err = listFiles.Execute(ctx, json.RawMessage(`{"dir":"sub"}`))
	if err != nil || res.IsError {
		t.Fatalf("list_files sub failed: out=%+v err=%v", res, err)
	}
	if err := json.Unmarshal([]byte(res.Content), &lfOut); err != nil {
		t.Fatalf("decode list_files sub: %v", err)
	}
	wantSub := []string{"sub/big.txt", "sub/bin.dat", "sub/c.txt"}
	if lfOut.Truncated || !slices.Equal(lfOut.Entries, wantSub) {
		t.Fatalf("list_files sub got %+v, want %v (truncated=false)", lfOut, wantSub)
	}

	// search_text skips binary and oversized files, returns deterministic sorted matches capped at maxMatches=2.
	res, err = searchText.Execute(ctx, json.RawMessage(`{"query":"Ada"}`))
	if err != nil || res.IsError {
		t.Fatalf("search_text failed: out=%+v err=%v", res, err)
	}
	var stOut struct {
		Matches     []workspace.Match `json:"matches"`
		Truncated   bool              `json:"truncated"`
		NotSearched []string          `json:"not_searched"`
	}
	if err := json.Unmarshal([]byte(res.Content), &stOut); err != nil {
		t.Fatalf("decode search_text: %v", err)
	}
	if !stOut.Truncated || len(stOut.Matches) != 2 {
		t.Fatalf("expected 2 truncated matches, got %+v", stOut)
	}
	if stOut.Matches[0].Path != "a.txt" || stOut.Matches[0].Line != 1 || stOut.Matches[1].Path != "b.txt" || stOut.Matches[1].Line != 2 {
		t.Fatalf("unexpected deterministic matches: %+v", stOut.Matches)
	}

	// search_text in sub skips bin.dat (binary), reports big.txt (> 32 bytes) and matches only sub/c.txt.
	res, err = searchText.Execute(ctx, json.RawMessage(`{"query":"Ada","dir":"sub"}`))
	if err != nil || res.IsError {
		t.Fatalf("search_text sub failed: out=%+v err=%v", res, err)
	}
	if err := json.Unmarshal([]byte(res.Content), &stOut); err != nil {
		t.Fatalf("decode search_text sub: %v", err)
	}
	if stOut.Truncated || len(stOut.Matches) != 1 || stOut.Matches[0].Path != "sub/c.txt" || stOut.Matches[0].Line != 1 {
		t.Fatalf("unexpected sub search matches: %+v", stOut)
	}
	if !slices.Equal(stOut.NotSearched, []string{"sub/big.txt"}) {
		t.Fatalf("not_searched = %v, want the oversized text file only", stOut.NotSearched)
	}

	// search_text rejects empty query cleanly.
	res, err = searchText.Execute(ctx, json.RawMessage(`{"query":""}`))
	if err != nil || !res.IsError {
		t.Fatalf("expected recoverable error on empty query, got out=%+v err=%v", res, err)
	}
}

func TestReadOnlyPathTraversalAndSymlinkEscape(t *testing.T) {
	ctx := context.Background()
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("top-secret-outside-token\n"), 0o600); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "inside.txt"), []byte("hello inside\n"), 0o600); err != nil {
		t.Fatalf("write inside: %v", err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(root, "escape.txt")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(root, "escape_dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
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

	// Path traversal inputs must return recoverable ToolOutput{IsError: true}.
	badPaths := []string{
		"../secret.txt",
		"sub/../../secret.txt",
		"/etc/hosts",
		"",
		".",
		`a\b`,
		"escape.txt",
		"escape_dir/secret.txt",
	}
	for _, p := range badPaths {
		rawArg, _ := json.Marshal(map[string]string{"path": p})
		res, err := readFile.Execute(ctx, rawArg)
		if err != nil {
			t.Errorf("read_file(%q) returned infra error %v, want recoverable ToolOutput{IsError:true}", p, err)
			continue
		}
		if !res.IsError {
			t.Errorf("read_file(%q) unexpectedly succeeded: %s", p, res.Content)
		}
		if strings.Contains(res.Content, "top-secret-outside-token") {
			t.Errorf("read_file(%q) leaked outside secret!", p)
		}
	}

	// list_files rejects traversal and escaping symlink directories.
	for _, d := range []string{"..", "/etc", "escape_dir"} {
		rawArg, _ := json.Marshal(map[string]string{"dir": d})
		res, err := listFiles.Execute(ctx, rawArg)
		if err != nil || !res.IsError {
			t.Errorf("list_files(%q) expected recoverable error, got out=%+v err=%v", d, res, err)
		}
	}

	// list_files on "." must only include inside.txt (not escaping symlinks).
	res, err := listFiles.Execute(ctx, json.RawMessage(`{}`))
	if err != nil || res.IsError {
		t.Fatalf("list_files root failed: out=%+v err=%v", res, err)
	}
	var lfOut struct {
		Entries []string `json:"entries"`
	}
	if err := json.Unmarshal([]byte(res.Content), &lfOut); err != nil {
		t.Fatalf("decode list_files: %v", err)
	}
	if !slices.Equal(lfOut.Entries, []string{"inside.txt"}) {
		t.Fatalf("list_files leaked symlinks: %v", lfOut.Entries)
	}

	// search_text must never read through escaping symlinks.
	res, err = searchText.Execute(ctx, json.RawMessage(`{"query":"top-secret-outside-token"}`))
	if err != nil || res.IsError {
		t.Fatalf("search_text failed: out=%+v err=%v", res, err)
	}
	var stOut struct {
		Matches []workspace.Match `json:"matches"`
	}
	if err := json.Unmarshal([]byte(res.Content), &stOut); err != nil {
		t.Fatalf("decode search_text: %v", err)
	}
	if len(stOut.Matches) != 0 {
		t.Fatalf("search_text leaked matches through symlink: %+v", stOut.Matches)
	}
}
