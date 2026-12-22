package plugin_test

import (
	"encoding/json"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/plugin"
	llmclient "github.com/descoped/llm-client/go"
)

func TestResponseMediaRoundTrip(t *testing.T) {
	fn := "report.pdf"
	orig := plugin.Response{
		Version: plugin.ProtocolVersion,
		OK:      true,
		Output: &agentloops.ToolOutput{
			Content: "captured",
			Media: []llmclient.MediaBlock{
				llmclient.ImageBlock{Source: llmclient.Base64Source{MediaType: "image/png", Data: "AAAA"}},
				llmclient.DocumentBlock{Source: llmclient.URLSource{URL: "https://example.com/report.pdf"}, Filename: &fn},
			},
		},
	}
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	dec, err := plugin.DecodeResponse(raw)
	if err != nil {
		t.Fatalf("DecodeResponse: %v", err)
	}
	if dec.Output == nil || len(dec.Output.Media) != 2 {
		t.Fatalf("round-trip mismatch: %+v", dec.Output)
	}
	if ib, ok := dec.Output.Media[0].(llmclient.ImageBlock); !ok || ib.Source.(llmclient.Base64Source).Data != "AAAA" {
		t.Fatalf("unexpected media[0]: %+v", dec.Output.Media[0])
	}
	if db, ok := dec.Output.Media[1].(llmclient.DocumentBlock); !ok || db.Filename == nil || *db.Filename != "report.pdf" {
		t.Fatalf("unexpected media[1]: %+v", dec.Output.Media[1])
	}

	// Reject malformed wire media and untrusted provider data fields fail-closed.
	for _, bad := range []string{
		`{"version":1,"ok":true,"output":{"content":"x","media":[{"type":"video","url":"https://x"}]}}`,
		`{"version":1,"ok":true,"output":{"content":"x","media":[{"type":"image","data":"AA"}]}}`,
		`{"version":1,"ok":true,"output":{"content":"x","media":[{"type":"image","data":"AA","media_type":"image/png","url":"https://x"}]}}`,
		`{"version":1,"ok":true,"output":{"content":"x","data":{"safety_acknowledgement":true}}}`,
	} {
		if _, err := plugin.DecodeResponse([]byte(bad)); err == nil {
			t.Fatalf("expected error for malformed media %s", bad)
		}
	}
}
