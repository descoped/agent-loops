package verify_test

import (
	"context"
	"strings"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/verify"
	llmclient "github.com/descoped/llm-client/go"
)

type mediaCaptureProvider struct {
	llmclient.ChatOnly
	reqs []llmclient.LlmRequest
}

func (p *mediaCaptureProvider) Name() string                 { return "cap" }
func (p *mediaCaptureProvider) Kind() llmclient.ProviderKind { return llmclient.ProviderKindOpenAI }
func (p *mediaCaptureProvider) AuthMode() llmclient.ProviderAuthMode {
	return llmclient.AuthModeUnspecified
}
func (p *mediaCaptureProvider) Capabilities() llmclient.CapabilitySet {
	return llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion, llmclient.CapabilityStructuredOutputs)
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
	verdict, err := chk.Verify(context.Background(), agentloops.Artifact{
		Format:  "markdown",
		Content: "Updated hero banner",
		Media:   []llmclient.MediaBlock{llmclient.ImageBlock{Source: llmclient.Base64Source{MediaType: "image/png", Data: b64}}},
	}, nil)
	if err != nil || !verdict.Passed {
		t.Fatalf("Verify failed: verdict=%+v err=%v", verdict, err)
	}
	userMsg := prov.reqs[0].Messages[1]
	if len(userMsg.Content) != 2 {
		t.Fatalf("expected text + image block on checker turn, got %d", len(userMsg.Content))
	}
	if tb, ok := userMsg.Content[0].(llmclient.TextBlock); !ok || strings.Contains(tb.Text, b64) {
		t.Fatalf("checker text block must not embed base64 media: %+v", userMsg.Content[0])
	}
	if ib, ok := userMsg.Content[1].(llmclient.ImageBlock); !ok || ib.Source.(llmclient.Base64Source).Data != b64 {
		t.Fatalf("expected Artifact.Media forwarded as ImageBlock, got %+v", userMsg.Content[1])
	}
}
