package agentloops_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/schedule"
	"github.com/descoped/agent-loops/store"
	"github.com/descoped/agent-loops/verify"
	llmclient "github.com/descoped/llm-client/go"
)

type queueProvider struct {
	llmclient.NoCalls
	kind  llmclient.ProviderKind
	caps  llmclient.ChatCapabilitySet
	mu    sync.Mutex
	reqs  []llmclient.LlmRequest
	resps []llmclient.LlmResponse
}

func (p *queueProvider) Name() string                              { return "queue" }
func (p *queueProvider) Kind() llmclient.ProviderKind              { return p.kind }
func (p *queueProvider) AuthMode() llmclient.ProviderAuthMode      { return llmclient.AuthModeUnspecified }
func (p *queueProvider) Chat() (llmclient.Chat, bool)              { return p, true }
func (p *queueProvider) Capabilities() llmclient.ChatCapabilitySet { return p.caps.Clone() }
func (p *queueProvider) MinOutputTokens() uint32                   { return 1 }
func (p *queueProvider) Dispatch(_ context.Context, req llmclient.LlmRequest) (*llmclient.LlmResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, req)
	if len(p.resps) == 0 {
		return nil, llmclient.NewInternalError("no queued responses")
	}
	r := p.resps[0]
	p.resps = p.resps[1:]
	return &r, nil
}
func (p *queueProvider) DispatchStream(_ context.Context, _ llmclient.LlmRequest) (*llmclient.ChunkStream, error) {
	return nil, llmclient.NewCapabilityUnsupportedError(llmclient.CapabilityStreaming)
}
func (p *queueProvider) ListModels(_ context.Context) ([]llmclient.ModelInfo, error) { return nil, nil }
func (p *queueProvider) Close() error                                                { return nil }

func makeMakerCheckerRouter(t *testing.T, anth, oai llmclient.Provider) *agentloops.Router {
	t.Helper()
	cfgJSON := `{
		"profiles": [
			{"id": "anth", "kind": "anthropic"},
			{"id": "oai", "kind": "openai"}
		],
		"catalog": [
			{"provider": "anthropic", "id": "claude-sonnet-4-6", "aliases": ["maker-model"], "context_window": 200000, "max_output": 8192, "capabilities": ["tool_use", "structured_outputs"]},
			{"provider": "openai", "id": "gpt-5.4-mini", "aliases": ["rev-model"], "context_window": 128000, "max_output": 8192, "capabilities": ["tool_use", "structured_outputs"]},
			{"provider": "openai", "id": "gpt-5.4", "aliases": ["checker-model"], "context_window": 128000, "max_output": 8192, "capabilities": ["tool_use", "structured_outputs"]}
		],
		"roles": {
			"maker": {"target": "maker-model", "max_tokens": 512},
			"revision": {"target": "rev-model", "max_tokens": 512},
			"checker": {"target": "checker-model", "max_tokens": 512}
		},
		"authoring_roles": ["revision"]
	}`
	rc, err := agentloops.ParseRouterConfig([]byte(cfgJSON))
	if err != nil {
		t.Fatalf("ParseRouterConfig: %v", err)
	}
	r, err := agentloops.NewRouterFromProviders(rc, map[string]llmclient.Provider{
		"anth": anth,
		"oai":  oai,
	}, nil, "test-run")
	if err != nil {
		t.Fatalf("NewRouterFromProviders: %v", err)
	}
	return r
}

func digestSchema() *agentloops.ArtifactSchema {
	return &agentloops.ArtifactSchema{
		Name:        "digest_artifact",
		Description: "Digest with fact citations",
		Format:      "markdown",
		Schema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"content", "citations"},
			"properties": map[string]any{
				"content":   map[string]any{"type": "string"},
				"citations": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
		},
	}
}

func TestRunVerifiedCrossVendorRevisionAndNeedsGate(t *testing.T) {
	caps := llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse, llmclient.CapabilityStructuredOutputs)
	sig := "sig-1"
	anth := &queueProvider{
		kind: llmclient.ProviderKindAnthropic,
		caps: caps,
		resps: []llmclient.LlmResponse{
			// Maker rev 0 turn 0 (with thinking block that must NOT leak into cross-vendor revision!)
			{
				ModelID: "claude-sonnet-4-6",
				Content: []llmclient.ContentBlock{
					llmclient.ThinkingBlock{Text: "private reasoning", Signature: &sig},
					llmclient.TextBlock{Text: "Draft ready."},
				},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(60), OutputTokens: u64Ptr(20)},
			},
			// Maker rev 0 finalize -> cites unknown fact f-999
			{
				ModelID:      "claude-sonnet-4-6",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"# Digest v1","citations":["f-999"]}`}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(80), OutputTokens: u64Ptr(25)},
			},
		},
	}
	oai := &queueProvider{
		kind: llmclient.ProviderKindOpenAI,
		caps: caps,
		resps: []llmclient.LlmResponse{
			// Checker rev 0 -> returns Passed=true (must NOT override FactVerifier failure!)
			{
				ModelID:      "gpt-5.4",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Prose looks coherent."}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(40), OutputTokens: u64Ptr(10)},
			},
			{
				ModelID:      "gpt-5.4",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"passed":true,"summary":"prose ok","issues":[]}`}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(50), OutputTokens: u64Ptr(12)},
			},
			// Revision rev 1 (cross-vendor on openai/gpt-5.4-mini!) -> fixes citation to f-1
			{
				ModelID:      "gpt-5.4-mini",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Fixed citation."}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(70), OutputTokens: u64Ptr(15)},
			},
			{
				ModelID:      "gpt-5.4-mini",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"# Digest v2","citations":["f-1"]}`}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(85), OutputTokens: u64Ptr(20)},
			},
			// Checker rev 1 -> Passed=true
			{
				ModelID:      "gpt-5.4",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "All facts verified."}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(45), OutputTokens: u64Ptr(10)},
			},
			{
				ModelID:      "gpt-5.4",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"passed":true,"summary":"all verified","issues":[]}`}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(55), OutputTokens: u64Ptr(12)},
			},
		},
	}

	router := makeMakerCheckerRouter(t, anth, oai)
	defer func() { _ = router.Close() }()

	facts := store.NewMemoryFactStore()
	_ = facts.Append(context.Background(), agentloops.Fact{ID: "f-1", Subject: "repo", Predicate: "release", Object: "v0.1.0", Source: "changelog"})
	sink := store.NewMemoryTraceSink()

	chk, err := verify.NewChecker(verify.CheckerConfig{
		Router:       router,
		TurnSelector: agentloops.StaticTurn("checker", 256),
		Instructions: agentloops.TrustedString("Verify claims."),
	})
	if err != nil {
		t.Fatalf("NewChecker: %v", err)
	}

	res := agentloops.RunVerified(context.Background(), agentloops.VerifiedConfig{
		Maker: agentloops.LoopConfig{
			Name:           "digest",
			Router:         router,
			TurnSelector:   agentloops.StaticTurn("maker", 256),
			ArtifactSchema: digestSchema(),
			Budget: agentloops.Budget{
				MaxTurns:       12,
				MaxTotalTokens: 20000,
				MaxRevisions:   1,
				CheckerReserve: agentloops.Reserve{Tokens: 2000, Turns: 4},
			},
			TraceSink:     sink,
			TraceRequired: true,
		},
		Verifiers: []agentloops.Verifier{
			verify.NewFactVerifier(verify.WithRequireCitations(true)),
			chk,
		},
		Facts:     facts,
		Revision:  agentloops.StaticTurn("revision", 256),
		NeedsGate: true,
	}, agentloops.RunRequest{
		RunID: "run-verified-1",
		Prompt: agentloops.Prompt{
			Instructions: agentloops.TrustedString("Write a cited digest."),
			Task:         "Summarize the release.",
		},
	})

	if res.StopReason != agentloops.StopNeedsApproval || res.Err != nil {
		t.Fatalf("expected StopNeedsApproval, got stop=%s err=%v", res.StopReason, res.Err)
	}
	if res.Artifact.Content != "# Digest v2" || len(res.Artifact.Citations) != 1 || res.Artifact.Citations[0] != "f-1" {
		t.Fatalf("unexpected final artifact: %+v", res.Artifact)
	}
	if res.Usage.Revisions != 1 || res.Usage.Turns != 8 {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}
	if len(res.Verdicts) != 2 || !res.Verdicts[0].Passed || !res.Verdicts[1].Passed {
		t.Fatalf("expected res.Verdicts to reflect only final-revision passing verdicts, got %+v", res.Verdicts)
	}
	if !sink.Closed() {
		t.Fatal("expected TraceSink closed on RunVerified completion")
	}

	// Verify revision request on openai had NO Anthropic thinking blocks and framed issues as Untrusted in user turn.
	revReq := oai.reqs[2]
	if revReq.Model != "gpt-5.4-mini" {
		t.Fatalf("expected revision to use gpt-5.4-mini, got %q", revReq.Model)
	}
	revSys := revReq.Messages[0].Content[0].(llmclient.TextBlock).Text
	revUser := revReq.Messages[1].Content[0].(llmclient.TextBlock).Text
	if strings.Contains(revSys, "f-999") {
		t.Fatalf("verification issues must NEVER enter SystemMessage: %s", revSys)
	}
	if !strings.Contains(revUser, `<untrusted source="verification-issues/revision-1"`) || !strings.Contains(revUser, "f-999") {
		t.Fatalf("expected revision issues framed as Untrusted in user turn: %s", revUser)
	}
}

func TestRunVerifiedMaxRevisionsExhausted(t *testing.T) {
	caps := llmclient.NewChatCapabilitySet(llmclient.CapabilityStructuredOutputs)
	anth := &queueProvider{
		kind: llmclient.ProviderKindAnthropic,
		caps: caps,
		resps: []llmclient.LlmResponse{
			{ModelID: "claude-sonnet-4-6", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "done"}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
			{ModelID: "claude-sonnet-4-6", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"bad","citations":["missing"]}`}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
		},
	}
	oai := &queueProvider{kind: llmclient.ProviderKindOpenAI, caps: caps}
	router := makeMakerCheckerRouter(t, anth, oai)
	defer func() { _ = router.Close() }()

	res := agentloops.RunVerified(context.Background(), agentloops.VerifiedConfig{
		Maker: agentloops.LoopConfig{
			Name:           "digest",
			Router:         router,
			TurnSelector:   agentloops.StaticTurn("maker", 128),
			ArtifactSchema: digestSchema(),
			Budget:         agentloops.Budget{MaxTurns: 6, MaxTotalTokens: 10000, MaxRevisions: 0},
		},
		Verifiers: []agentloops.Verifier{verify.NewFactVerifier(verify.WithRequireCitations(true))},
		Facts:     store.NewMemoryFactStore(),
	}, agentloops.RunRequest{
		RunID:  "run-max-rev",
		Prompt: agentloops.Prompt{Instructions: agentloops.TrustedString("Write."), Task: "Go."},
	})

	if res.StopReason != agentloops.StopVerificationFailed || res.Unverified {
		t.Fatalf("expected StopVerificationFailed (Unverified=false), got stop=%s unverified=%v err=%v", res.StopReason, res.Unverified, res.Err)
	}
}

func TestRunVerifiedCheckerBudgetExhaustedSetsUnverified(t *testing.T) {
	caps := llmclient.NewChatCapabilitySet(llmclient.CapabilityStructuredOutputs)
	anth := &queueProvider{
		kind: llmclient.ProviderKindAnthropic,
		caps: caps,
		resps: []llmclient.LlmResponse{
			{ModelID: "claude-sonnet-4-6", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "done"}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
			{ModelID: "claude-sonnet-4-6", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"ok","citations":[]}`}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
		},
	}
	// Checker needs 2 turns (check + finalize) but total MaxTurns=3 leaves only 1 turn for Checker!
	oai := &queueProvider{
		kind: llmclient.ProviderKindOpenAI,
		caps: caps,
		resps: []llmclient.LlmResponse{
			{ModelID: "gpt-5.4", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "checking..."}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
		},
	}
	router := makeMakerCheckerRouter(t, anth, oai)
	defer func() { _ = router.Close() }()

	chk, err := verify.NewChecker(verify.CheckerConfig{
		Router:       router,
		TurnSelector: agentloops.StaticTurn("checker", 128),
		Instructions: agentloops.TrustedString("Check."),
	})
	if err != nil {
		t.Fatalf("NewChecker: %v", err)
	}

	res := agentloops.RunVerified(context.Background(), agentloops.VerifiedConfig{
		Maker: agentloops.LoopConfig{
			Name:           "digest",
			Router:         router,
			TurnSelector:   agentloops.StaticTurn("maker", 128),
			ArtifactSchema: digestSchema(),
			Budget: agentloops.Budget{
				MaxTurns:       3,
				MaxTotalTokens: 10000,
				CheckerReserve: agentloops.Reserve{Turns: 1, Tokens: 1000},
			},
		},
		Verifiers: []agentloops.Verifier{chk},
		Facts:     store.NewMemoryFactStore(),
	}, agentloops.RunRequest{
		RunID:  "run-checker-exhausted",
		Prompt: agentloops.Prompt{Instructions: agentloops.TrustedString("Write."), Task: "Go."},
	})

	if res.StopReason != agentloops.StopVerificationFailed || !res.Unverified || !errors.Is(res.Err, agentloops.ErrCheckerBudgetExhausted) {
		t.Fatalf("expected StopVerificationFailed with Unverified=true & ErrCheckerBudgetExhausted, got stop=%s unverified=%v err=%v", res.StopReason, res.Unverified, res.Err)
	}
}

func TestRunVerifiedPreservesRevisionInTurnSchedule(t *testing.T) {
	caps := llmclient.NewChatCapabilitySet(llmclient.CapabilityStructuredOutputs)
	anth := &queueProvider{
		kind: llmclient.ProviderKindAnthropic,
		caps: caps,
		resps: []llmclient.LlmResponse{
			{ModelID: "claude-sonnet-4-6", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "v1"}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
			{ModelID: "claude-sonnet-4-6", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"v1","citations":["bad"]}`}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
		},
	}
	oai := &queueProvider{
		kind: llmclient.ProviderKindOpenAI,
		caps: caps,
		resps: []llmclient.LlmResponse{
			{ModelID: "gpt-5.4-mini", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "v2"}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
			{ModelID: "gpt-5.4-mini", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"v2","citations":["f-1"]}`}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
		},
	}
	router := makeMakerCheckerRouter(t, anth, oai)
	defer func() { _ = router.Close() }()

	facts := store.NewMemoryFactStore()
	_ = facts.Append(context.Background(), agentloops.Fact{ID: "f-1", Subject: "a", Predicate: "b", Object: "c", Source: "s"})

	var loopData schedule.LoopData
	rawLoop := `{
		"name": "sched-rev",
		"budget": {"max_turns": 8, "max_total_tokens": 10000, "max_revisions": 1},
		"turn_schedule": {
			"default_role": "maker",
			"default_max_tokens": 128,
			"rules": [{"min_revision": 1, "model_or_alias": "revision", "max_tokens": 128}]
		}
	}`
	loopData, err := schedule.ParseLoopData([]byte(rawLoop))
	if err != nil {
		t.Fatalf("ParseLoopData: %v", err)
	}
	var sawRevPhase bool
	wrappedSelector := agentloops.TurnSelectorFunc(func(ctx context.Context, tc agentloops.TurnContext) (agentloops.TurnTarget, error) {
		if tc.Revision == 1 && tc.TurnIndex == 0 && tc.Phase == agentloops.TurnPhaseRevision {
			sawRevPhase = true
		}
		return loopData.TurnSchedule.SelectTurn(ctx, tc)
	})
	_ = json.Valid([]byte(rawLoop))

	res := agentloops.RunVerified(context.Background(), agentloops.VerifiedConfig{
		Maker: agentloops.LoopConfig{
			Name:           loopData.Name,
			Router:         router,
			TurnSelector:   wrappedSelector,
			ArtifactSchema: digestSchema(),
			Budget:         loopData.Budget,
		},
		Verifiers: []agentloops.Verifier{verify.NewFactVerifier(verify.WithRequireCitations(true))},
		Facts:     facts,
	}, agentloops.RunRequest{
		RunID:  "run-sched-rev",
		Prompt: agentloops.Prompt{Instructions: agentloops.TrustedString("Write."), Task: "Go."},
	})

	if res.StopReason != agentloops.StopCompleted || !sawRevPhase {
		t.Fatalf("expected StopCompleted via TurnSchedule revision rule (sawRevPhase=%v), got stop=%s err=%v", sawRevPhase, res.StopReason, res.Err)
	}
	if len(oai.reqs) != 2 || oai.reqs[0].Model != "gpt-5.4-mini" {
		t.Fatalf("expected revision rule to route to gpt-5.4-mini, got %d reqs", len(oai.reqs))
	}
}

func TestRunVerifiedRefusesCheckerUsingMakerRole(t *testing.T) {
	caps := llmclient.NewChatCapabilitySet(llmclient.CapabilityStructuredOutputs)
	anth := &queueProvider{
		kind: llmclient.ProviderKindAnthropic,
		caps: caps,
		resps: []llmclient.LlmResponse{
			{ModelID: "claude-sonnet-4-6", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "draft"}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
			{ModelID: "claude-sonnet-4-6", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"draft","citations":[]}`}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
		},
	}
	oai := &queueProvider{kind: llmclient.ProviderKindOpenAI, caps: caps}
	router := makeMakerCheckerRouter(t, anth, oai)
	defer func() { _ = router.Close() }()

	badChecker, err := verify.NewChecker(verify.CheckerConfig{
		Router:       router,
		TurnSelector: agentloops.StaticTurn("maker", 128),
		Instructions: agentloops.TrustedString("Check."),
	})
	if err != nil {
		t.Fatalf("NewChecker: %v", err)
	}

	res := agentloops.RunVerified(context.Background(), agentloops.VerifiedConfig{
		Maker: agentloops.LoopConfig{
			Name:           "digest",
			Router:         router,
			TurnSelector:   agentloops.StaticTurn("maker", 128),
			ArtifactSchema: digestSchema(),
			Budget:         agentloops.Budget{MaxTurns: 6, MaxTotalTokens: 10000},
		},
		Verifiers: []agentloops.Verifier{badChecker},
		Facts:     store.NewMemoryFactStore(),
	}, agentloops.RunRequest{
		RunID:  "run-bad-checker-role",
		Prompt: agentloops.Prompt{Instructions: agentloops.TrustedString("Write."), Task: "Go."},
	})

	if res.StopReason != agentloops.StopError || res.Err == nil || !strings.Contains(res.Err.Error(), `checker must use router checker role "checker"`) {
		t.Fatalf("expected StopError refusing maker role in checker, got stop=%s err=%v", res.StopReason, res.Err)
	}
}

func TestRunVerifiedWebSearchCapPreservesCheckerTurn(t *testing.T) {
	caps := llmclient.NewChatCapabilitySet(llmclient.CapabilityStructuredOutputs)
	ws := uint64(3)
	anth := &queueProvider{
		kind: llmclient.ProviderKindAnthropic,
		caps: caps,
		resps: []llmclient.LlmResponse{
			{ModelID: "claude-sonnet-4-6", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "draft"}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
			{ModelID: "claude-sonnet-4-6", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"draft","citations":[]}`}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5), WebSearchRequests: &ws}},
		},
	}
	oai := &queueProvider{
		kind: llmclient.ProviderKindOpenAI,
		caps: caps,
		resps: []llmclient.LlmResponse{
			{ModelID: "gpt-5.4", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "looks good"}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
			{ModelID: "gpt-5.4", Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"passed":true,"summary":"verified","issues":[]}`}}, FinishReason: llmclient.FinishReasonEndTurn{}, Usage: &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}},
		},
	}
	router := makeMakerCheckerRouter(t, anth, oai)
	defer func() { _ = router.Close() }()

	checker, err := verify.NewChecker(verify.CheckerConfig{
		Router:       router,
		TurnSelector: agentloops.StaticTurn("checker", 128),
		Instructions: agentloops.TrustedString("Verify draft."),
	})
	if err != nil {
		t.Fatalf("NewChecker: %v", err)
	}

	res := agentloops.RunVerified(context.Background(), agentloops.VerifiedConfig{
		Maker: agentloops.LoopConfig{
			Name:           "ws-verified",
			Router:         router,
			TurnSelector:   agentloops.StaticTurn("maker", 128),
			ArtifactSchema: digestSchema(),
			Budget:         agentloops.Budget{MaxTurns: 6, MaxTotalTokens: 10000, MaxWebSearchRequests: 3, CheckerReserve: agentloops.Reserve{Turns: 2, Tokens: 1000}},
		},
		Verifiers: []agentloops.Verifier{checker},
		Facts:     store.NewMemoryFactStore(),
	}, agentloops.RunRequest{
		RunID:  "run-ws-checker",
		Prompt: agentloops.Prompt{Instructions: agentloops.TrustedString("Write."), Task: "Go."},
	})

	if res.StopReason != agentloops.StopCompleted || res.Usage.WebSearchRequests != 3 {
		t.Fatalf("expected StopCompleted with checker unaffected by maker web-search cap, got stop=%s ws=%d err=%v", res.StopReason, res.Usage.WebSearchRequests, res.Err)
	}
	if len(oai.reqs) != 2 {
		t.Fatalf("expected checker to run 2 turns, got %d", len(oai.reqs))
	}
}

type passingVerifier struct{}

func (passingVerifier) Name() string { return "passing" }
func (passingVerifier) Verify(context.Context, agentloops.Artifact, agentloops.FactReader) (agentloops.Verdict, error) {
	return agentloops.Verdict{Passed: true}, nil
}

func TestRunVerifiedReturnsMakerContainerID(t *testing.T) {
	prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
	prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
		return &llmclient.LlmResponse{
			Content: []llmclient.ContentBlock{
				llmclient.ProviderToolBlock{Provider: "anthropic", Data: map[string]any{"container": map[string]any{"id": "cnt-1"}}},
				llmclient.TextBlock{Text: "done"},
			},
			FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
		}, nil
	}
	res := agentloops.RunVerified(context.Background(), agentloops.VerifiedConfig{
		Maker: agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			ProviderTools: []llmclient.ProviderTool{llmclient.CodeExecutionTool{}}, Budget: agentloops.Budget{MaxTurns: 2},
		},
		Verifiers: []agentloops.Verifier{passingVerifier{}},
	}, agentloops.RunRequest{RunID: "run-cnt", Prompt: agentloops.Prompt{Task: "run code"}})
	if res.StopReason != agentloops.StopCompleted || res.ContainerID != "cnt-1" {
		t.Fatalf("expected completed with ContainerID=cnt-1, got stop=%s cid=%q err=%v", res.StopReason, res.ContainerID, res.Err)
	}
}
