package workspace_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/tools/workspace"
	llmclient "github.com/descoped/llm-client/go"
)

func TestReadMediaTool(t *testing.T) {
	dir := t.TempDir()
	// Minimal valid PNG magic header + PDF header.
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}
	pdfBytes := []byte("%PDF-1.7\n%test\n")
	if err := os.WriteFile(filepath.Join(dir, "shot.png"), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "doc.pdf"), pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fake.png"), []byte("not actually a png"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.pdf"), append([]byte("%PDF-1.7\n"), make([]byte, 200)...), 0o600); err != nil {
		t.Fatal(err)
	}

	ro, err := workspace.NewReadOnly(dir, true, workspace.WithMaxMediaBytes(128))
	if err != nil {
		t.Fatalf("NewReadOnly: %v", err)
	}
	defer func() { _ = ro.Close() }()

	tool := ro.ReadMediaTool()
	if tool.Access() != agentloops.AccessUntrustedInput || !tool.Access().IsReadOnly() {
		t.Fatalf("unexpected access: %d", tool.Access())
	}

	// PNG succeeds with ImageBlock.
	out, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"shot.png"}`))
	if err != nil || out.IsError || len(out.Media) != 1 {
		t.Fatalf("read PNG got out=%+v err=%v", out, err)
	}
	if ib, ok := out.Media[0].(llmclient.ImageBlock); !ok || ib.Source.(llmclient.Base64Source).MediaType != "image/png" {
		t.Fatalf("unexpected PNG block: %+v", out.Media[0])
	}

	// PDF succeeds with DocumentBlock + Filename.
	outPDF, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"doc.pdf"}`))
	if err != nil || outPDF.IsError || len(outPDF.Media) != 1 {
		t.Fatalf("read PDF got out=%+v err=%v", outPDF, err)
	}
	if db, ok := outPDF.Media[0].(llmclient.DocumentBlock); !ok || db.Filename == nil || *db.Filename != "doc.pdf" {
		t.Fatalf("unexpected PDF block: %+v", outPDF.Media[0])
	}

	// Magic-byte mismatch, unsupported ext, oversized file, and path traversal fail as recoverable errors.
	for _, tc := range []struct {
		path string
		want string
	}{
		{"fake.png", "does not match"},
		{"notes.txt", "unsupported media"},
		{"big.pdf", "exceeds max media size"},
		{"../escape.png", "invalid"},
	} {
		o, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"`+tc.path+`"}`))
		if err != nil || !o.IsError || len(o.Media) != 0 || !strings.Contains(strings.ToLower(o.Content), tc.want) {
			t.Fatalf("path %q got out=%+v err=%v, want IsError containing %q", tc.path, o, err, tc.want)
		}
	}
}
