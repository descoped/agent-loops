package mcp

import (
	"testing"

	llmclient "github.com/descoped/llm-client/go"
)

func TestExtractContentMapsMCPImageBlocks(t *testing.T) {
	text, media := extractContent([]contentBlock{
		{Type: "text", Text: "captured screenshot"},
		{Type: "image", Data: "iVBORw0KGgo=", MIMEType: "image/png"},
		{Type: "image", Data: "<svg/>", MIMEType: "image/svg+xml"},
	})
	if text == "" || len(media) != 1 {
		t.Fatalf("expected only allowlisted PNG mapped to media (SVG falls through to text), got text=%q media=%d", text, len(media))
	}
	ib, ok := media[0].(llmclient.ImageBlock)
	if !ok {
		t.Fatalf("expected ImageBlock, got %T", media[0])
	}
	src := ib.Source.(llmclient.Base64Source)
	if src.MediaType != "image/png" || src.Data != "iVBORw0KGgo=" {
		t.Fatalf("unexpected image source: %+v", src)
	}
}
