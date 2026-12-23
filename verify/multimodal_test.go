package verify_test

import (
	"context"
	"strings"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/store"
	"github.com/descoped/agent-loops/verify"
	llmclient "github.com/descoped/llm-client/go"
)

type mediaCaptureProvider struct {
	llmclient.NoCalls
	reqs []llmclient.LlmRequest
}

func (p *mediaCaptureProvider) Name() string                 { return "cap" }
func (p *mediaCaptureProvider) Kind() llmclient.ProviderKind { return llmclient.ProviderKindOpenAI }
func (p *mediaCaptureProvider) AuthMode() llmclient.ProviderAuthMode {
	return llmclient.AuthModeUnspecified
}
func (p *mediaCaptureProvider) Chat() (llmclient.Chat, bool) { return p, true }

func (p *mediaCaptureProvider) Capabilities() llmclient.ChatCapabilitySet {
	return llmclient.NewChatCapabilitySet(llmclient.CapabilityStructuredOutputs)
}
func (p *mediaCaptureProvider) MinOutputTokens() uint32 { return 1 }
func (p *mediaCaptureProvider) Close() error            { return nil }
func (p *mediaCaptureProvider) ListModels(context.Context) ([]llmclient.ModelInfo, error) {
	return nil, nil
}
func (p *mediaCaptureProvider) DispatchStream(context.Context, llmclient.LlmRequest) (*llmclient.ChunkStream, error) {
	return nil, llmclient.NewCapabilityUnsupportedError(llmclient.CapabilityStreaming)
}
func (p *mediaCaptureProvider) Dispatch(_ context.Context, req llmclient.LlmRequest) (*llmclient.LlmResponse, error) {
	p.reqs = append(p.reqs, req)
	if len(p.reqs) == 1 {
		return &llmclient.LlmResponse{
			Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "checked image"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
		}, nil
	}
	return &llmclient.LlmResponse{
		Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"passed":true,"summary":"visual ok","issues":[]}`}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
	}, nil
}

func TestVisualCheckerReceivesArtifactMediaWithoutDumpingBase64Text(t *testing.T) {
	prov := &mediaCaptureProvider{}
	chk, err := verify.NewChecker(verify.CheckerConfig{
		SingleProvider: prov,
		TurnSelector:   agentloops.StaticTurn("gpt-5.4", 128),
		Instructions:   agentloops.TrustedString("Inspect rendered screenshot."),
		Budget:         agentloops.Budget{MaxTurns: 4},
	})
	if err != nil {
		t.Fatalf("NewChecker: %v", err)
	}
	b64 := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB"
	facts := store.NewMemoryFactStore()
	_ = facts.Append(context.Background(), agentloops.Fact{ID: "f-1", Subject: "hero", Predicate: "status", Object: "ok", Source: "ui"})
	verdict, err := chk.Verify(context.Background(), agentloops.Artifact{
		Format:    "markdown",
		Content:   "Updated hero banner",
		Citations: []string{"f-1"},
		Media:     []llmclient.MediaBlock{llmclient.ImageBlock{Source: llmclient.Base64Source{MediaType: "image/png", Data: b64}}},
	}, facts)
	if err != nil || !verdict.Passed {
		t.Fatalf("Verify failed: verdict=%+v err=%v", verdict, err)
	}
	userMsg := prov.reqs[0].Messages[1]
	// Order must be: [0]=task, [1]=maker-artifact frame (with media_sha256), [2]=artifact image, [3]=cited-facts frame.
	if len(userMsg.Content) != 4 {
		t.Fatalf("expected 4 ordered blocks on checker turn, got %d", len(userMsg.Content))
	}
	if tb, ok := userMsg.Content[1].(llmclient.TextBlock); !ok || !strings.Contains(tb.Text, `source="maker-artifact"`) || !strings.Contains(tb.Text, "media_sha256=") || strings.Contains(tb.Text, b64) {
		t.Fatalf("checker maker-artifact frame must carry media_sha256 without raw base64: %+v", userMsg.Content[1])
	}
	if ib, ok := userMsg.Content[2].(llmclient.ImageBlock); !ok || ib.Source.(llmclient.Base64Source).Data != b64 {
		t.Fatalf("expected Artifact.Media immediately after maker-artifact frame (before cited-facts), got %+v", userMsg.Content[2])
	}
	if tb, ok := userMsg.Content[3].(llmclient.TextBlock); !ok || !strings.Contains(tb.Text, `source="cited-facts"`) {
		t.Fatalf("expected cited-facts frame after artifact media at index 3, got %+v", userMsg.Content[3])
	}
}
