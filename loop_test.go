package agentloops_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

type funcTool struct {
	def    llmclient.ToolDefinition
	access agentloops.Access
	fn     func(ctx context.Context, input json.RawMessage) (agentloops.ToolOutput, error)
}

func (t funcTool) Definition() llmclient.ToolDefinition { return t.def }
func (t funcTool) Access() agentloops.Access            { return t.access }
func (t funcTool) Execute(ctx context.Context, input json.RawMessage) (agentloops.ToolOutput, error) {
	return t.fn(ctx, input)
}

type toggleKillSwitch struct {
	halted atomic.Bool
	reason string
}

func (k *toggleKillSwitch) Check(_ context.Context) (agentloops.KillStatus, error) {
	return agentloops.KillStatus{Halted: k.halted.Load(), Reason: k.reason}, nil
}

type compactorFunc func(ctx context.Context, messages []llmclient.Message, tc agentloops.TurnContext) ([]llmclient.Message, error)

func (f compactorFunc) Compact(ctx context.Context, messages []llmclient.Message, tc agentloops.TurnContext) ([]llmclient.Message, error) {
	return f(ctx, messages, tc)
}

func testArtifactSchema() *agentloops.ArtifactSchema {
	return &agentloops.ArtifactSchema{
		Name:        "emit_report",
		Description: "Emit the final report.",
		Format:      "markdown",
		Schema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"content"},
			"properties": map[string]any{
				"content": map[string]any{"type": "string"},
			},
		},
	}
}

func TestLoopAppendOnlyAndStructuredFinalize(t *testing.T) {
	prov := newStubProvider("oai", llmclient.ProviderKindOpenAI,
		llmclient.CapabilityToolUse, llmclient.CapabilityStructuredOutputs)

	prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
		switch callIdx {
		case 0:
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "call-1", Name: "lookup", Input: map[string]any{"id": "42"}}},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(20), OutputTokens: u64Ptr(10)},
				ModelID:      req.Model,
			}, nil
		case 1:
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Draft complete."}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(40), OutputTokens: u64Ptr(12)},
				ModelID:      req.Model,
			}, nil
		case 2:
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"Final report for Ada","citations":["doc/42"],"metadata":{"author":"Ada"}}`}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(60), OutputTokens: u64Ptr(18)},
				ModelID:      req.Model,
				UpstreamRoute: &llmclient.UpstreamRoute{
					SettledCostUSD: strPtr("0.0042"),
				},
			}, nil
		default:
			t.Fatalf("unexpected call %d", callIdx)
			return nil, nil
		}
	}

	tool := agentloops.NewTypedTool("lookup", "Look up an item", map[string]any{"type": "object"}, 0,
		func(_ context.Context, in struct {
			ID string `json:"id"`
		}) (map[string]string, error) {
			return map[string]string{"item": "Item-" + in.ID}, nil
		})

	sink := &memTraceSink{}
	var seenPhases []agentloops.TurnPhase
	selector := agentloops.TurnSelectorFunc(func(_ context.Context, tc agentloops.TurnContext) (agentloops.TurnTarget, error) {
		seenPhases = append(seenPhases, tc.Phase)
		return agentloops.TurnTarget{ModelOrAlias: "m-fast", MaxTokens: 256}, nil
	})

	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		Name:           "report-loop",
		SingleProvider: prov,
		TurnSelector:   selector,
		Tools:          []agentloops.Tool{tool},
		ArtifactSchema: testArtifactSchema(),
		Budget:         agentloops.Budget{MaxTurns: 5},
		TraceSink:      sink,
	}, agentloops.RunRequest{
		RunID:    "run-1",
		ThreadID: "thread-1",
		Prompt:   agentloops.Prompt{Instructions: agentloops.TrustedString("Be concise."), Task: "Generate report"},
	})

	if res.StopReason != agentloops.StopCompleted || res.Err != nil {
		t.Fatalf("expected completed, got stop=%s err=%v", res.StopReason, res.Err)
	}
	if res.Artifact.Format != "markdown" || res.Artifact.Content != "Final report for Ada" || len(res.Artifact.Citations) != 1 || res.Artifact.Metadata["author"] != "Ada" {
		t.Fatalf("unexpected artifact: %+v", res.Artifact)
	}
	if !reflect.DeepEqual(seenPhases, []agentloops.TurnPhase{agentloops.TurnPhaseInitial, agentloops.TurnPhaseToolFollowup, agentloops.TurnPhaseFinalize}) {
		t.Fatalf("unexpected phases: %+v", seenPhases)
	}

	calls := prov.recordedCalls()
	if len(calls) != 3 {
		t.Fatalf("expected 3 calls, got %d", len(calls))
	}
	// Verify append-only: identical system message and identical tool definitions across all turns including finalize!
	for i := 1; i < len(calls); i++ {
		if !reflect.DeepEqual(calls[0].Messages[0], calls[i].Messages[0]) {
			t.Fatalf("system message drifted on call %d", i)
		}
		if !reflect.DeepEqual(calls[0].Tools, calls[i].Tools) {
			t.Fatalf("tools drifted on call %d", i)
		}
		// Previous call's messages must be an exact prefix of call i's messages.
		if len(calls[i].Messages) <= len(calls[i-1].Messages) {
			t.Fatalf("call %d messages did not grow", i)
		}
		for j := range calls[i-1].Messages {
			bPrev, _ := json.Marshal(calls[i-1].Messages[j])
			bCur, _ := json.Marshal(calls[i].Messages[j])
			if string(bPrev) != string(bCur) {
				t.Fatalf("prefix message %d mutated between call %d and %d", j, i-1, i)
			}
		}
	}
	// Verify finalize turn appended fixed user message + set ResponseFormatJSONSchema + ToolChoiceNone{}.
	finCall := calls[2]
	lastMsg := finCall.Messages[len(finCall.Messages)-1]
	if lastMsg.Role != llmclient.RoleUser || lastMsg.Content[0].(llmclient.TextBlock).Text != "Return the final artifact." {
		t.Fatalf("unexpected finalize user prompt: %+v", lastMsg)
	}
	if _, ok := finCall.ResponseFormat.(llmclient.ResponseFormatJSONSchema); !ok {
		t.Fatalf("expected ResponseFormatJSONSchema on finalize turn, got %T", finCall.ResponseFormat)
	}
	if _, ok := finCall.ToolChoice.(llmclient.ToolChoiceNone); !ok {
		t.Fatalf("expected ToolChoiceNone on finalize turn, got %T", finCall.ToolChoice)
	}

	// Verify SettledCostUSD was traced and sink closed.
	if !sink.closed.Load() {
		t.Fatal("expected trace sink to be closed")
	}
	var sawCost bool
	for _, ev := range sink.snapshot() {
		if ev.SettledCostUSD == "0.0042" {
			sawCost = true
		}
	}
	if !sawCost {
		t.Fatal("expected SettledCostUSD in TraceTurnEnd")
	}
}

func TestLoopCoerceViaToolUseFinalizeAndEarlyCall(t *testing.T) {
	t.Run("finalize turn coerces via tool_use when structured_outputs unsupported", func(t *testing.T) {
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic, llmclient.CapabilityToolUse)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "All done"}},
					FinishReason: llmclient.FinishReasonEndTurn{},
					Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)},
					ModelID:      req.Model,
				}, nil
			}
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "fin-1", Name: "emit_report", Input: map[string]any{"summary": "Ada summary"}}},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(20), OutputTokens: u64Ptr(8)},
				ModelID:      req.Model,
			}, nil
		}

		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector:   agentloops.StaticTurn("m-ant", 128),
			ArtifactSchema: testArtifactSchema(),
			Budget:         agentloops.Budget{MaxTurns: 4},
		}, agentloops.RunRequest{RunID: "run-coerce", Prompt: agentloops.Prompt{Task: "Summarize"}})

		if res.StopReason != agentloops.StopCompleted || res.Err != nil {
			t.Fatalf("expected completed, got stop=%s err=%v", res.StopReason, res.Err)
		}
		if res.Artifact.Format != "markdown" || !strings.Contains(res.Artifact.Content, `"summary":"Ada summary"`) {
			t.Fatalf("unexpected coerced artifact: %+v", res.Artifact)
		}
		calls := prov.recordedCalls()
		if len(calls) != 2 {
			t.Fatalf("expected 2 calls, got %d", len(calls))
		}
		// Coerce tool must already exist on turn 0 AND stay identical on finalize turn.
		if len(calls[0].Tools) != 1 || calls[0].Tools[0].Name != "emit_report" {
			t.Fatalf("expected coerce tool on turn 0, got %+v", calls[0].Tools)
		}
		if !reflect.DeepEqual(calls[0].Tools, calls[1].Tools) {
			t.Fatal("tools must be identical between turn 0 and finalize turn")
		}
		tc, ok := calls[1].ToolChoice.(llmclient.ToolChoiceTool)
		if !ok || tc.Name != "emit_report" {
			t.Fatalf("expected ToolChoiceTool(emit_report), got %#v", calls[1].ToolChoice)
		}
	})

	t.Run("early model call to coerce tool completes immediately", func(t *testing.T) {
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic, llmclient.CapabilityToolUse)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "early-1", Name: "emit_report", Input: map[string]any{"content": "Early finish"}}},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(6)},
				ModelID:      req.Model,
			}, nil
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector:   agentloops.StaticTurn("m-ant", 128),
			ArtifactSchema: testArtifactSchema(),
			Budget:         agentloops.Budget{MaxTurns: 4},
		}, agentloops.RunRequest{RunID: "run-early", Prompt: agentloops.Prompt{Task: "Summarize"}})

		if res.StopReason != agentloops.StopCompleted || res.Artifact.Content != "Early finish" {
			t.Fatalf("unexpected early coerce result: stop=%s art=%+v err=%v", res.StopReason, res.Artifact, res.Err)
		}
		if len(prov.recordedCalls()) != 1 {
			t.Fatalf("expected 1 call, got %d", len(prov.recordedCalls()))
		}
	})
}

func TestLoopCompactorStripsThinkingAndResetsTokenEstimate(t *testing.T) {
	prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
	sig := "sig-opaque-1"
	prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
		if callIdx == 0 {
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{
					llmclient.ThinkingBlock{Text: "deep thought", Signature: &sig},
					llmclient.RedactedThinkingBlock{Data: "redacted-xyz"},
					llmclient.ToolUseBlock{ID: "t1", Name: "echo", Input: map[string]any{"v": "a"}, Signature: &sig},
				},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(450), OutputTokens: u64Ptr(50)}, // total=500; without compaction reset next turn would exceed MaxTotalTokens=800!
				ModelID:      req.Model,
			}, nil
		}
		return &llmclient.LlmResponse{
			Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "compacted answer"}},
			FinishReason: llmclient.FinishReasonEndTurn{},
			Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(30), OutputTokens: u64Ptr(10)},
			ModelID:      req.Model,
		}, nil
	}

	echoTool := funcTool{
		def: llmclient.ToolDefinition{Name: "echo", Description: "echo", InputSchema: map[string]any{"type": "object"}},
		fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
			return agentloops.ToolOutput{Content: "ok"}, nil
		},
	}
	compactor := compactorFunc(func(_ context.Context, msgs []llmclient.Message, _ agentloops.TurnContext) ([]llmclient.Message, error) {
		// Return messages still containing thinking/redacted blocks to prove RunLoop strips them.
		return append(msgs, llmclient.UserMessage("summary boundary")), nil
	})
	sink := &memTraceSink{}

	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		SingleProvider: prov,
		TurnSelector:   agentloops.StaticTurn("m-ant", 100),
		Tools:          []agentloops.Tool{echoTool},
		Budget:         agentloops.Budget{MaxTurns: 4, MaxTotalTokens: 800},
		Compactor:      compactor,
		TraceSink:      sink,
	}, agentloops.RunRequest{
		RunID:  "run-compact",
		Prompt: agentloops.Prompt{Instructions: agentloops.TrustedString("Pinned system."), Task: "Start"},
	})

	if res.StopReason != agentloops.StopCompleted || res.Artifact.Content != "compacted answer" {
		t.Fatalf("expected completed after compaction, got stop=%s art=%+v err=%v", res.StopReason, res.Artifact, res.Err)
	}
	calls := prov.recordedCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(calls))
	}
	// System and tools must stay identical; call 1 messages must contain zero ThinkingBlock/RedactedThinkingBlock or ToolUseBlock.Signature.
	if !reflect.DeepEqual(calls[0].Messages[0], calls[1].Messages[0]) || !reflect.DeepEqual(calls[0].Tools, calls[1].Tools) {
		t.Fatal("system and tools must remain identical across compaction")
	}
	for _, m := range calls[1].Messages {
		for _, block := range m.Content {
			switch b := block.(type) {
			case llmclient.ThinkingBlock, llmclient.RedactedThinkingBlock:
				t.Fatalf("compacted turn leaked thinking block: %#v", b)
			case llmclient.ToolUseBlock:
				if b.Signature != nil {
					t.Fatalf("compacted turn leaked tool signature: %q", *b.Signature)
				}
			}
		}
	}
	var sawCompact bool
	for _, ev := range sink.snapshot() {
		if ev.Kind == agentloops.TraceCompaction {
			sawCompact = true
		}
	}
	if !sawCompact {
		t.Fatal("expected TraceCompaction event")
	}
}

func TestLoopEntryHistorySameKindCheck(t *testing.T) {
	sig := "sig-1"
	opaqueCases := []struct {
		name string
		msgs []llmclient.Message
	}{
		{"thinking block", []llmclient.Message{
			llmclient.UserMessage("hi"),
			{Role: llmclient.RoleAssistant, Content: []llmclient.ContentBlock{llmclient.ThinkingBlock{Text: "hmm"}}},
			llmclient.UserMessage("continue"),
		}},
		{"redacted thinking block", []llmclient.Message{
			llmclient.UserMessage("hi"),
			{Role: llmclient.RoleAssistant, Content: []llmclient.ContentBlock{llmclient.RedactedThinkingBlock{Data: "abc"}}},
			llmclient.UserMessage("continue"),
		}},
		{"signed tool use block", []llmclient.Message{
			llmclient.UserMessage("hi"),
			{Role: llmclient.RoleAssistant, Content: []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "1", Name: "t", Signature: &sig}}},
			llmclient.ToolResultMessage("1", "ok"),
		}},
	}

	pCompat1 := mustProfile(t, llmclient.ProviderProfileParams{ID: "c1", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr("http://127.0.0.1:8001"), Serves: []string{"m1"}})
	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{pCompat1},
		Catalog:  []llmclient.ModelSpec{{Provider: "openai", ID: "m1", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()}},
		Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m1", MaxTokens: 64}},
	}

	for _, tc := range opaqueCases {
		t.Run(tc.name, func(t *testing.T) {
			prov := newStubProvider("c1", llmclient.ProviderKindOpenAICompatible)
			r, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{"c1": prov}, nil, "r")
			if err != nil {
				t.Fatalf("NewRouterFromProviders: %v", err)
			}

			// Missing MessagesProviderKind -> rejected before turn 0.
			res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
				Router: r, TurnSelector: agentloops.StaticTurn("worker", 64), Budget: agentloops.Budget{MaxTurns: 2},
			}, agentloops.RunRequest{RunID: "r1", Messages: tc.msgs})
			if res.StopReason != agentloops.StopError || len(prov.recordedCalls()) != 0 {
				t.Fatalf("expected pre-turn-0 StopError on missing kind, got stop=%s calls=%d", res.StopReason, len(prov.recordedCalls()))
			}

			// Mismatched MessagesProviderKind -> rejected.
			res = agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
				Router: r, TurnSelector: agentloops.StaticTurn("worker", 64), Budget: agentloops.Budget{MaxTurns: 2},
			}, agentloops.RunRequest{RunID: "r2", Messages: tc.msgs, MessagesProviderKind: llmclient.ProviderKindAnthropic})
			if res.StopReason != agentloops.StopError || len(prov.recordedCalls()) != 0 {
				t.Fatalf("expected pre-turn-0 StopError on mismatched kind, got stop=%s calls=%d", res.StopReason, len(prov.recordedCalls()))
			}

			// Mismatched MessagesProfileID on openai_compatible -> rejected.
			res = agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
				Router: r, TurnSelector: agentloops.StaticTurn("worker", 64), Budget: agentloops.Budget{MaxTurns: 2},
			}, agentloops.RunRequest{RunID: "r3", Messages: tc.msgs, MessagesProviderKind: llmclient.ProviderKindOpenAICompatible, MessagesProfileID: "other"})
			if res.StopReason != agentloops.StopError || len(prov.recordedCalls()) != 0 {
				t.Fatalf("expected pre-turn-0 StopError on mismatched profile_id, got stop=%s calls=%d", res.StopReason, len(prov.recordedCalls()))
			}

			// Matching kind + profile_id -> succeeds.
			res = agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
				Router: r, TurnSelector: agentloops.StaticTurn("worker", 64), Budget: agentloops.Budget{MaxTurns: 2},
			}, agentloops.RunRequest{RunID: "r4", Messages: tc.msgs, MessagesProviderKind: llmclient.ProviderKindOpenAICompatible, MessagesProfileID: "c1"})
			if res.StopReason != agentloops.StopCompleted || len(prov.recordedCalls()) != 1 {
				t.Fatalf("expected completed on matching kind+profile, got stop=%s err=%v", res.StopReason, res.Err)
			}
		})
	}
}

func TestLoopSameKindMultiModelSucceedsAndMidSwitchFailsClosed(t *testing.T) {
	pOAI := mustProfile(t, llmclient.ProviderProfileParams{ID: "oai", Kind: llmclient.ProviderKindOpenAI})
	pAnt := mustProfile(t, llmclient.ProviderProfileParams{ID: "ant", Kind: llmclient.ProviderKindAnthropic})
	catalog := []llmclient.ModelSpec{
		{Provider: "openai", ID: "m-fast", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse)},
		{Provider: "openai", ID: "m-strong", ContextWindow: 64000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse)},
		{Provider: "anthropic", ID: "m-ant", ContextWindow: 64000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse)},
	}
	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{pOAI, pAnt},
		Catalog:  catalog,
		Roles: map[string]agentloops.RoleConfig{
			"fast":   {Target: "m-fast", MaxTokens: 128},
			"strong": {Target: "m-strong", MaxTokens: 128},
			"ant":    {Target: "m-ant", MaxTokens: 128},
		},
	}

	tool := funcTool{
		def: llmclient.ToolDefinition{Name: "ping", Description: "ping", InputSchema: map[string]any{"type": "object"}},
		fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
			return agentloops.ToolOutput{Content: "pong"}, nil
		},
	}

	t.Run("same-kind multi-model succeeds", func(t *testing.T) {
		oaiProv := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		oaiProv.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "1", Name: "ping"}},
					FinishReason: llmclient.FinishReasonToolUse{},
					ModelID:      req.Model,
				}, nil
			}
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "done-" + req.Model}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				ModelID:      req.Model,
			}, nil
		}
		r, _ := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{"oai": oaiProv, "ant": newStubProvider("ant", llmclient.ProviderKindAnthropic)}, nil, "r")
		sel := agentloops.TurnSelectorFunc(func(_ context.Context, tc agentloops.TurnContext) (agentloops.TurnTarget, error) {
			if tc.TurnIndex == 0 {
				return agentloops.TurnTarget{ModelOrAlias: "fast"}, nil
			}
			return agentloops.TurnTarget{ModelOrAlias: "strong"}, nil
		})
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			Router: r, TurnSelector: sel, Tools: []agentloops.Tool{tool}, Budget: agentloops.Budget{MaxTurns: 4},
		}, agentloops.RunRequest{RunID: "r-same", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopCompleted || res.Artifact.Content != "done-m-strong" {
			t.Fatalf("expected same-kind multi-model success, got stop=%s art=%+v err=%v", res.StopReason, res.Artifact, res.Err)
		}
	})

	t.Run("mid-conversation ProviderKind switch fails closed", func(t *testing.T) {
		oaiProv := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		oaiProv.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "1", Name: "ping"}},
				FinishReason: llmclient.FinishReasonToolUse{},
				ModelID:      req.Model,
			}, nil
		}
		antProv := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		r, _ := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{"oai": oaiProv, "ant": antProv}, nil, "r")
		sel := agentloops.TurnSelectorFunc(func(_ context.Context, tc agentloops.TurnContext) (agentloops.TurnTarget, error) {
			if tc.TurnIndex == 0 {
				return agentloops.TurnTarget{ModelOrAlias: "fast"}, nil
			}
			return agentloops.TurnTarget{ModelOrAlias: "ant"}, nil
		})
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			Router: r, TurnSelector: sel, Tools: []agentloops.Tool{tool}, Budget: agentloops.Budget{MaxTurns: 4},
		}, agentloops.RunRequest{RunID: "r-switch", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopError || len(antProv.recordedCalls()) != 0 {
			t.Fatalf("expected fail-closed StopError without calling anthropic, got stop=%s antCalls=%d", res.StopReason, len(antProv.recordedCalls()))
		}
	})
}

func TestLoopPreDispatchClampStopsWithoutDispatch(t *testing.T) {
	prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
	prov.minOut = 50
	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		SingleProvider: prov,
		TurnSelector:   agentloops.StaticTurn("m1", 200),
		Budget:         agentloops.Budget{MaxTurns: 3, MaxTotalTokens: 30}, // remaining < MinOutputTokens(50)
	}, agentloops.RunRequest{RunID: "run-clamp", Prompt: agentloops.Prompt{Task: "Hello world"}})

	if res.StopReason != agentloops.StopMaxTokens {
		t.Fatalf("expected StopMaxTokens, got %s (err=%v)", res.StopReason, res.Err)
	}
	if len(prov.recordedCalls()) != 0 {
		t.Fatalf("Dispatch must not be called when ClampMaxTokens fails, got %d calls", len(prov.recordedCalls()))
	}
}

func TestLoopToolResilienceSequentialTruncationAndInfraError(t *testing.T) {
	t.Run("sequential execution, unknown tool, bad JSON, ToolOutput IsError, truncation", func(t *testing.T) {
		var order []string
		var inFlight atomic.Int32
		var overlap atomic.Bool

		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{
						llmclient.ToolUseBlock{ID: "u1", Name: "unknown_tool", Input: map[string]any{}},
						llmclient.ToolUseBlock{ID: "u2", Name: "strict_tool", Input: map[string]any{"bad_field": 1}},
						llmclient.ToolUseBlock{ID: "u3", Name: "strict_tool", Input: map[string]any{"nan": math.NaN()}},
						llmclient.ToolUseBlock{ID: "u4", Name: "dom_err_tool", Input: map[string]any{}},
						llmclient.ToolUseBlock{ID: "u5", Name: "big_tool", Input: map[string]any{}},
					},
					FinishReason: llmclient.FinishReasonToolUse{},
					ModelID:      req.Model,
				}, nil
			}
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "recovered"}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				ModelID:      req.Model,
			}, nil
		}

		strictTool := agentloops.NewTypedTool("strict_tool", "strict", map[string]any{"type": "object"}, 0,
			func(_ context.Context, in struct {
				Name string `json:"name"`
			}) (string, error) {
				return in.Name, nil
			})
		domErrTool := funcTool{
			def: llmclient.ToolDefinition{Name: "dom_err_tool", Description: "dom err", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				if inFlight.Add(1) > 1 {
					overlap.Store(true)
				}
				time.Sleep(5 * time.Millisecond)
				order = append(order, "dom_err_tool")
				inFlight.Add(-1)
				return agentloops.ToolOutput{Content: "file not found", IsError: true}, nil
			},
		}
		bigTool := funcTool{
			def: llmclient.ToolDefinition{Name: "big_tool", Description: "big", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				if inFlight.Add(1) > 1 {
					overlap.Store(true)
				}
				order = append(order, "big_tool")
				inFlight.Add(-1)
				return agentloops.ToolOutput{Content: "HEAD" + strings.Repeat("æ", 96) + "TAIL"}, nil
			},
		}

		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector:   agentloops.StaticTurn("m1", 128),
			Tools:          []agentloops.Tool{strictTool, domErrTool, bigTool},
			Budget:         agentloops.Budget{MaxTurns: 4, MaxToolOutputBytes: 80},
		}, agentloops.RunRequest{RunID: "run-tools", Prompt: agentloops.Prompt{Task: "run tools"}})

		if res.StopReason != agentloops.StopCompleted || res.Artifact.Content != "recovered" {
			t.Fatalf("expected recovered completion, got stop=%s art=%+v err=%v", res.StopReason, res.Artifact, res.Err)
		}
		if overlap.Load() || !reflect.DeepEqual(order, []string{"dom_err_tool", "big_tool"}) {
			t.Fatalf("tools must run sequentially in order; overlap=%v order=%v", overlap.Load(), order)
		}

		calls := prov.recordedCalls()
		toolMsg := calls[1].Messages[len(calls[1].Messages)-1]
		if len(toolMsg.Content) != 5 {
			t.Fatalf("expected 5 ToolResultBlocks, got %d", len(toolMsg.Content))
		}
		for i := range 4 {
			rb := toolMsg.Content[i].(llmclient.ToolResultBlock)
			if !rb.IsError {
				t.Fatalf("block %d expected IsError=true, got %+v", i, rb)
			}
		}
		bigBlock := toolMsg.Content[4].(llmclient.ToolResultBlock)
		const bigMarker = "\n...[truncated: 200 bytes in total]...\n"
		if bigBlock.IsError || len(bigBlock.Output) > 80 || !strings.Contains(bigBlock.Output, bigMarker) ||
			!strings.HasPrefix(bigBlock.Output, "HEAD") || !strings.HasSuffix(bigBlock.Output, "TAIL") || !utf8.ValidString(bigBlock.Output) {
			t.Fatalf("expected head, marker and tail in <= 80 bytes, got %q (len=%d)", bigBlock.Output, len(bigBlock.Output))
		}
	})

	t.Run("non-nil infra error from tool stops with StopError", func(t *testing.T) {
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "t1", Name: "boom"}},
				FinishReason: llmclient.FinishReasonToolUse{},
				ModelID:      req.Model,
			}, nil
		}
		boom := funcTool{
			def: llmclient.ToolDefinition{Name: "boom", Description: "boom", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				return agentloops.ToolOutput{}, errors.New("disk offline")
			},
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Tools: []agentloops.Tool{boom}, Budget: agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "r-boom", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopError {
			t.Fatalf("expected StopError on infra tool error, got %s", res.StopReason)
		}
	})
}

func TestLoopFilteredAndTruncatedToolRetry(t *testing.T) {
	t.Run("FinishReasonFiltered traces safety_category and returns StopError", func(t *testing.T) {
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			return &llmclient.LlmResponse{
				FinishReason: llmclient.FinishReasonFiltered{Reason: llmclient.SafetyCategorySafety{}},
				ModelID:      req.Model,
			}, nil
		}
		sink := &memTraceSink{}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Budget: agentloops.Budget{MaxTurns: 3}, TraceSink: sink,
		}, agentloops.RunRequest{RunID: "r-filt", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopError {
			t.Fatalf("expected StopError, got %s", res.StopReason)
		}
		var sawSafety bool
		for _, ev := range sink.snapshot() {
			if ev.Details != nil && ev.Details["safety_category"] == "safety" {
				sawSafety = true
			}
		}
		if !sawSafety {
			t.Fatal("expected safety_category in trace event")
		}
	})

	t.Run("FinishReasonMaxTokens mid-tool retries once without executing truncated tool", func(t *testing.T) {
		var executed atomic.Bool
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "trunc-1", Name: "write", Input: map[string]any{"partial": true}}},
					FinishReason: llmclient.FinishReasonMaxTokens{},
					ModelID:      req.Model,
				}, nil
			}
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "concise answer"}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				ModelID:      req.Model,
			}, nil
		}
		tool := funcTool{
			def: llmclient.ToolDefinition{Name: "write", Description: "write", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				executed.Store(true)
				return agentloops.ToolOutput{Content: "done"}, nil
			},
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Tools: []agentloops.Tool{tool}, Budget: agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "r-trunc", Prompt: agentloops.Prompt{Task: "go"}})
		if executed.Load() {
			t.Fatal("truncated tool call must never be executed")
		}
		if res.StopReason != agentloops.StopCompleted || res.Artifact.Content != "concise answer" {
			t.Fatalf("expected retry completion, got stop=%s art=%+v err=%v", res.StopReason, res.Artifact, res.Err)
		}
	})
}

func TestLoopKillSwitchAndTraceRequiredAndSharedRun(t *testing.T) {
	t.Run("kill switch halts before turn", func(t *testing.T) {
		ks := &toggleKillSwitch{reason: "operator halt"}
		ks.halted.Store(true)
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), KillSwitch: ks, Budget: agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "r-ks1", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopKillSwitched || len(prov.recordedCalls()) != 0 {
			t.Fatalf("expected StopKillSwitched before dispatch, got stop=%s calls=%d", res.StopReason, len(prov.recordedCalls()))
		}
	})

	t.Run("kill switch halts before tool call", func(t *testing.T) {
		ks := &toggleKillSwitch{reason: "mid-turn halt"}
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			ks.halted.Store(true)
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "1", Name: "t"}},
				FinishReason: llmclient.FinishReasonToolUse{},
				ModelID:      req.Model,
			}, nil
		}
		var ran atomic.Bool
		tool := funcTool{
			def: llmclient.ToolDefinition{Name: "t", Description: "t", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				ran.Store(true)
				return agentloops.ToolOutput{}, nil
			},
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Tools: []agentloops.Tool{tool}, KillSwitch: ks, Budget: agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "r-ks2", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopKillSwitched || ran.Load() {
			t.Fatalf("expected StopKillSwitched before tool execution, got stop=%s ran=%v", res.StopReason, ran.Load())
		}
	})

	t.Run("kill switch watcher halts blocked dispatch", func(t *testing.T) {
		ks := &toggleKillSwitch{reason: "watcher halt"}
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		prov.handler = func(ctx context.Context, _ llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			<-ctx.Done()
			return nil, llmclient.NewCancelledError()
		}
		go func() {
			time.Sleep(15 * time.Millisecond)
			ks.halted.Store(true)
		}()
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), KillSwitch: ks,
			Budget: agentloops.Budget{MaxTurns: 3, KillSwitchPoll: agentloops.Duration(5 * time.Millisecond)},
		}, agentloops.RunRequest{RunID: "r-ks3", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopKillSwitched {
			t.Fatalf("expected StopKillSwitched from watcher, got %s (err=%v)", res.StopReason, res.Err)
		}
	})

	t.Run("TraceRequired promotes StopCompleted to StopError on flush failure", func(t *testing.T) {
		sink := &memTraceSink{closeErr: errors.New("disk full")}
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Budget: agentloops.Budget{MaxTurns: 2},
			TraceSink: sink, TraceRequired: true,
		}, agentloops.RunRequest{RunID: "r-trace-req", Prompt: agentloops.Prompt{Task: "hi"}})
		if res.StopReason != agentloops.StopError {
			t.Fatalf("expected StopError when TraceRequired flush fails, got %s", res.StopReason)
		}
	})

	t.Run("SharedRunFromContext shares tracker and skips parent FlushTrace", func(t *testing.T) {
		sink := &memTraceSink{}
		tracker := agentloops.NewBudgetTracker(agentloops.Budget{MaxTurns: 2, CheckerReserve: agentloops.Reserve{Turns: 1}})
		tracker.RecordTurn(&llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)}) // 1 turn used; only checker can use turn 2.
		ctx := agentloops.WithSharedRun(context.Background(), agentloops.SharedRun{
			Tracker: tracker, RunID: "shared-run", ThreadID: "shared-thread", TraceSink: sink, IsChecker: true,
		})
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		res := agentloops.RunLoop(ctx, agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Budget: agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "ignored", Prompt: agentloops.Prompt{Task: "verify"}})
		if res.StopReason != agentloops.StopCompleted || res.RunID != "shared-run" || res.Usage.Turns != 2 {
			t.Fatalf("unexpected shared run result: %+v", res)
		}
		if sink.closed.Load() {
			t.Fatal("shared child loop must not close parent's TraceSink")
		}
	})
}

func TestLoopNeverTracesCredentials(t *testing.T) {
	const secretKey = "sk-super-secret-loop-key-12345"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","model":"ada-1","choices":[{"index":0,"message":{"role":"assistant","content":"safe output"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11}}`))
	}))
	defer srv.Close()

	prof := mustProfile(t, llmclient.ProviderProfileParams{ID: "local", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr(srv.URL), Serves: []string{"ada-1"}})
	cred, _ := llmclient.NewAPIKeyCredential(secretKey)
	sink := &memTraceSink{}
	r, err := agentloops.NewRouter(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		Catalog:  []llmclient.ModelSpec{{Provider: "openai", ID: "ada-1", ContextWindow: 16000, MaxOutput: 2048, Capabilities: llmclient.NewChatCapabilitySet()}},
		Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "ada-1", MaxTokens: 64}},
	}, map[string]*llmclient.ProviderCredential{"local": cred}, sink, "run-sec")
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		Router: r, TurnSelector: agentloops.StaticTurn("worker", 64), Budget: agentloops.Budget{MaxTurns: 2}, TraceSink: sink,
	}, agentloops.RunRequest{RunID: "run-sec", Prompt: agentloops.Prompt{Task: "hello"}})
	_ = r.Close()

	if res.StopReason != agentloops.StopCompleted {
		t.Fatalf("expected completed, got %s err=%v", res.StopReason, res.Err)
	}
	for _, ev := range sink.snapshot() {
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), secretKey) {
			t.Fatalf("credential leaked into trace: %s", raw)
		}
	}
}

func TestLoopEndToEndCassetteReplay(t *testing.T) {
	// Record a real 2-turn tool loop using RecordingProvider, then replay offline via NewRouterFromProviders + ReplayProvider!
	var mu sync.Mutex
	recordStub := newStubProvider("oai", llmclient.ProviderKindOpenAI)
	recordStub.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		if callIdx == 0 {
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "c1", Name: "greet", Input: map[string]any{"name": "Ada"}}},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(25), OutputTokens: u64Ptr(10)},
				ModelID:      req.Model,
			}, nil
		}
		return &llmclient.LlmResponse{
			Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Cassette says: Hello, Ada!"}},
			FinishReason: llmclient.FinishReasonEndTurn{},
			Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(45), OutputTokens: u64Ptr(9)},
			ModelID:      req.Model,
		}, nil
	}

	prof := mustProfile(t, llmclient.ProviderProfileParams{ID: "oai", Kind: llmclient.ProviderKindOpenAI, Serves: []string{"m-oai"}})
	rcfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		Catalog:  []llmclient.ModelSpec{{Provider: "openai", ID: "m-oai", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse)}},
		Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m-oai", MaxTokens: 128, RequireToolUse: true}},
	}
	greetTool := agentloops.NewTypedTool("greet", "Greet a person", map[string]any{"type": "object"}, 0,
		func(_ context.Context, in struct {
			Name string `json:"name"`
		}) (map[string]string, error) {
			return map[string]string{"greeting": "Hello, " + in.Name + "!"}, nil
		})
	runReq := agentloops.RunRequest{
		RunID:  "run-cassette",
		Prompt: agentloops.Prompt{Instructions: agentloops.TrustedString("Use greet."), Task: "Greet Ada"},
	}

	recorder := llmclient.NewRecordingProvider(recordStub)
	recRouter, err := agentloops.NewRouterFromProviders(rcfg, map[string]llmclient.Provider{"oai": recorder}, nil, "rec")
	if err != nil {
		t.Fatalf("record router: %v", err)
	}
	recRes := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		Router: recRouter, TurnSelector: agentloops.StaticTurn("worker", 128), Tools: []agentloops.Tool{greetTool}, Budget: agentloops.Budget{MaxTurns: 4},
	}, runReq)
	if recRes.StopReason != agentloops.StopCompleted {
		t.Fatalf("record run failed: stop=%s err=%v", recRes.StopReason, recRes.Err)
	}

	cassette := recorder.IntoCassette("greet-ada")
	rawCassette, err := json.Marshal(cassette)
	if err != nil {
		t.Fatalf("marshal cassette: %v", err)
	}
	var roundTripped llmclient.LlmCassette
	if err := json.Unmarshal(rawCassette, &roundTripped); err != nil {
		t.Fatalf("unmarshal cassette: %v", err)
	}

	replay := llmclient.NewReplayProvider(llmclient.ProviderKindOpenAI, roundTripped)
	repRouter, err := agentloops.NewRouterFromProviders(rcfg, map[string]llmclient.Provider{"oai": replay}, nil, "rep")
	if err != nil {
		t.Fatalf("replay router: %v", err)
	}
	repRes := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		Router: repRouter, TurnSelector: agentloops.StaticTurn("worker", 128), Tools: []agentloops.Tool{greetTool}, Budget: agentloops.Budget{MaxTurns: 4},
	}, runReq)
	if repRes.StopReason != agentloops.StopCompleted || repRes.Artifact.Content != "Cassette says: Hello, Ada!" {
		t.Fatalf("replay run mismatch: stop=%s art=%+v err=%v", repRes.StopReason, repRes.Artifact, repRes.Err)
	}
	_ = repRouter.Close()
}

func TestLoopTurn0CrossVendorFallbackPinsSubsequentTurnsAndFinalize(t *testing.T) {
	pOAI := mustProfile(t, llmclient.ProviderProfileParams{ID: "oai", Kind: llmclient.ProviderKindOpenAI, Serves: []string{"m-oai"}})
	pAnt := mustProfile(t, llmclient.ProviderProfileParams{ID: "ant", Kind: llmclient.ProviderKindAnthropic, Serves: []string{"m-ant"}})
	catalog := []llmclient.ModelSpec{
		{Provider: "openai", ID: "m-oai", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse, llmclient.CapabilityStructuredOutputs)},
		{Provider: "anthropic", ID: "m-ant", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse)},
	}
	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{pOAI, pAnt},
		Catalog:  catalog,
		Roles: map[string]agentloops.RoleConfig{
			"worker": {Target: "m-oai", Fallback: []string{"m-ant"}, MaxTokens: 128, RequireToolUse: true},
		},
	}

	oaiProv := newStubProvider("oai", llmclient.ProviderKindOpenAI,
		llmclient.CapabilityToolUse, llmclient.CapabilityStructuredOutputs)
	oaiProv.handler = func(_ context.Context, _ llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
		return nil, llmclient.NewRateLimitedError(nil)
	}
	antProv := newStubProvider("ant", llmclient.ProviderKindAnthropic,
		llmclient.CapabilityToolUse) // no structured_outputs
	antProv.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
		switch callIdx {
		case 0:
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "t1", Name: "lookup", Input: map[string]any{"k": "ada"}}},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(15), OutputTokens: u64Ptr(8)},
				ModelID:      req.Model,
			}, nil
		case 1:
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "ready to finalize"}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(30), OutputTokens: u64Ptr(6)},
				ModelID:      req.Model,
			}, nil
		case 2:
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "fin-1", Name: "emit_report", Input: map[string]any{"content": "Pinned fallback artifact"}}},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(45), OutputTokens: u64Ptr(10)},
				ModelID:      req.Model,
			}, nil
		default:
			t.Fatalf("unexpected anthropic call %d", callIdx)
			return nil, nil
		}
	}

	r, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{"oai": oaiProv, "ant": antProv}, nil, "r-fb")
	if err != nil {
		t.Fatalf("NewRouterFromProviders: %v", err)
	}
	lookup := funcTool{
		def: llmclient.ToolDefinition{Name: "lookup", Description: "lookup", InputSchema: map[string]any{"type": "object"}},
		fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
			return agentloops.ToolOutput{Content: "found"}, nil
		},
	}
	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		Router: r, TurnSelector: agentloops.StaticTurn("worker", 128), Tools: []agentloops.Tool{lookup},
		ArtifactSchema: testArtifactSchema(), Budget: agentloops.Budget{MaxTurns: 5},
	}, agentloops.RunRequest{RunID: "run-fb-pin", Prompt: agentloops.Prompt{Task: "Do work"}})

	if res.StopReason != agentloops.StopCompleted || res.Artifact.Content != "Pinned fallback artifact" {
		t.Fatalf("expected pinned fallback completion, got stop=%s art=%+v err=%v", res.StopReason, res.Artifact, res.Err)
	}
	if res.ProviderKind != llmclient.ProviderKindAnthropic || res.ProfileID != "ant" {
		t.Fatalf("expected active provider anthropic/ant, got %s/%s", res.ProviderKind, res.ProfileID)
	}
	// OpenAI was called ONLY once on turn 0; turns 1 and 2 went directly to Anthropic without retrying OpenAI.
	if len(oaiProv.recordedCalls()) != 1 {
		t.Fatalf("expected exactly 1 OpenAI attempt (turn 0), got %d", len(oaiProv.recordedCalls()))
	}
	antCalls := antProv.recordedCalls()
	if len(antCalls) != 3 {
		t.Fatalf("expected 3 Anthropic calls (turn 0, turn 1, finalize), got %d", len(antCalls))
	}
	// Coerce tool must have been included from turn 0 and remain identical across all calls.
	if len(antCalls[0].Tools) != 2 || antCalls[0].Tools[1].Name != "emit_report" {
		t.Fatalf("expected emit_report in turn-0 tools, got %+v", antCalls[0].Tools)
	}
	if !reflect.DeepEqual(antCalls[0].Tools, antCalls[2].Tools) {
		t.Fatal("tools must stay identical between turn 0 and finalize")
	}
}

func TestLoopArtifactPreservesCustomFieldsWithContentKey(t *testing.T) {
	prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
	rawJSON := `{"title":"Quarterly Report","content":"Summary body","sections":["intro","metrics"]}`
	prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
		if callIdx == 0 {
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "done"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
			}, nil
		}
		return &llmclient.LlmResponse{
			Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: rawJSON}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
		}, nil
	}
	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 128), ArtifactSchema: testArtifactSchema(), Budget: agentloops.Budget{MaxTurns: 3},
	}, agentloops.RunRequest{RunID: "run-custom-json", Prompt: agentloops.Prompt{Task: "report"}})

	if res.StopReason != agentloops.StopCompleted || res.Artifact.Content != rawJSON {
		t.Fatalf("expected full raw JSON preserved when extra keys exist, got stop=%s art=%+v err=%v", res.StopReason, res.Artifact, res.Err)
	}
}

func TestLoopRunEndEmittedWithNonCancelledContext(t *testing.T) {
	var runEndSawLiveCtx atomic.Bool
	sink := &memTraceSink{
		emitHook: func(ctx context.Context, ev agentloops.TraceEvent) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if ev.Kind == agentloops.TraceRunEnd {
				runEndSawLiveCtx.Store(true)
			}
			return nil
		},
	}
	ks := &toggleKillSwitch{reason: "halt now"}
	prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
	prov.handler = func(ctx context.Context, _ llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
		<-ctx.Done()
		return nil, llmclient.NewCancelledError()
	}
	go func() {
		time.Sleep(15 * time.Millisecond)
		ks.halted.Store(true)
	}()

	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), KillSwitch: ks, TraceSink: sink,
		Budget: agentloops.Budget{MaxTurns: 2, KillSwitchPoll: agentloops.Duration(5 * time.Millisecond)},
	}, agentloops.RunRequest{RunID: "run-ctx-end", Prompt: agentloops.Prompt{Task: "wait"}})

	if res.StopReason != agentloops.StopKillSwitched {
		t.Fatalf("expected StopKillSwitched, got %s", res.StopReason)
	}
	if !runEndSawLiveCtx.Load() {
		t.Fatal("expected TraceRunEnd to be emitted with a non-cancelled context")
	}
}

func TestLoopExplicitMessagesProviderKindMismatchWithoutOpaqueBlocks(t *testing.T) {
	prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Budget: agentloops.Budget{MaxTurns: 2},
	}, agentloops.RunRequest{
		RunID:                "run-explicit-kind",
		Messages:             []llmclient.Message{llmclient.UserMessage("plain text history")},
		MessagesProviderKind: llmclient.ProviderKindAnthropic,
	})
	if res.StopReason != agentloops.StopError || len(prov.recordedCalls()) != 0 {
		t.Fatalf("expected pre-turn-0 StopError on explicit MessagesProviderKind mismatch, got stop=%s calls=%d", res.StopReason, len(prov.recordedCalls()))
	}
}

func TestLoopPerToolTimeoutRecoversWhileOuterWallClockHalts(t *testing.T) {
	t.Run("per-tool timeout returns IsError tool result and recovers", func(t *testing.T) {
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "slow-1", Name: "slow"}}, FinishReason: llmclient.FinishReasonToolUse{}, ModelID: req.Model,
				}, nil
			}
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "recovered from timeout"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
			}, nil
		}
		slow := funcTool{
			def: llmclient.ToolDefinition{Name: "slow", Description: "slow", InputSchema: map[string]any{"type": "object"}},
			fn: func(ctx context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				<-ctx.Done()
				return agentloops.ToolOutput{}, ctx.Err()
			},
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Tools: []agentloops.Tool{slow},
			Budget: agentloops.Budget{MaxTurns: 3, ToolTimeout: agentloops.Duration(15 * time.Millisecond), MaxWallClock: agentloops.Duration(2 * time.Second)},
		}, agentloops.RunRequest{RunID: "run-tool-to", Prompt: agentloops.Prompt{Task: "call slow"}})

		if res.StopReason != agentloops.StopCompleted || res.Artifact.Content != "recovered from timeout" {
			t.Fatalf("expected recovery after tool timeout, got stop=%s art=%+v err=%v", res.StopReason, res.Artifact, res.Err)
		}
		calls := prov.recordedCalls()
		lastMsg := calls[1].Messages[len(calls[1].Messages)-1]
		rb := lastMsg.Content[0].(llmclient.ToolResultBlock)
		if !rb.IsError || rb.Output != "tool timed out" {
			t.Fatalf("expected timeout error tool result, got %+v", rb)
		}
	})

	t.Run("outer wall-clock expiry during tool execution halts with StopTimeout", func(t *testing.T) {
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "slow-2", Name: "slow"}}, FinishReason: llmclient.FinishReasonToolUse{}, ModelID: req.Model,
			}, nil
		}
		slow := funcTool{
			def: llmclient.ToolDefinition{Name: "slow", Description: "slow", InputSchema: map[string]any{"type": "object"}},
			fn: func(ctx context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				<-ctx.Done()
				return agentloops.ToolOutput{}, ctx.Err()
			},
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Tools: []agentloops.Tool{slow},
			Budget: agentloops.Budget{MaxTurns: 3, MaxWallClock: agentloops.Duration(20 * time.Millisecond), ToolTimeout: agentloops.Duration(5 * time.Second)},
		}, agentloops.RunRequest{RunID: "run-wall-to", Prompt: agentloops.Prompt{Task: "call slow"}})

		if res.StopReason != agentloops.StopTimeout {
			t.Fatalf("expected StopTimeout on outer wall-clock expiry, got %s (err=%v)", res.StopReason, res.Err)
		}
	})
}

func TestLoopCompactorCoalescesConsecutiveUserMessages(t *testing.T) {
	prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
	prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
		if callIdx == 0 {
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "1", Name: "noop"}},
				FinishReason: llmclient.FinishReasonToolUse{},
				ModelID:      req.Model,
			}, nil
		}
		return &llmclient.LlmResponse{
			Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "coalesced ok"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
		}, nil
	}
	noop := funcTool{
		def: llmclient.ToolDefinition{Name: "noop", Description: "noop", InputSchema: map[string]any{"type": "object"}},
		fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
			return agentloops.ToolOutput{Content: "ok"}, nil
		},
	}
	compactor := compactorFunc(func(_ context.Context, _ []llmclient.Message, _ agentloops.TurnContext) ([]llmclient.Message, error) {
		return []llmclient.Message{
			llmclient.UserMessage("part one"),
			{Role: llmclient.RoleAssistant, Content: []llmclient.ContentBlock{llmclient.ThinkingBlock{Text: "only thinking"}}},
			llmclient.UserMessage("part two"),
		}, nil
	})
	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Tools: []agentloops.Tool{noop},
		Compactor: compactor, Budget: agentloops.Budget{MaxTurns: 3},
	}, agentloops.RunRequest{RunID: "run-coalesce", Prompt: agentloops.Prompt{Task: "go"}})

	if res.StopReason != agentloops.StopCompleted {
		t.Fatalf("expected completed, got stop=%s err=%v", res.StopReason, res.Err)
	}
	calls := prov.recordedCalls()
	if len(calls[1].Messages) != 1 || calls[1].Messages[0].Role != llmclient.RoleUser {
		t.Fatalf("expected coalesced single user message, got %+v", calls[1].Messages)
	}
	blocks := calls[1].Messages[0].Content
	if len(blocks) != 2 || blocks[0].(llmclient.TextBlock).Text != "part one" || blocks[1].(llmclient.TextBlock).Text != "part two" {
		t.Fatalf("expected preserved content blocks in order, got %+v", blocks)
	}
}

func TestLoopAcceptUntrustedExecLint(t *testing.T) {
	mkTool := func(name string, access agentloops.Access) agentloops.Tool {
		return funcTool{
			def:    llmclient.ToolDefinition{Name: name, Description: name, InputSchema: map[string]any{"type": "object"}},
			access: access,
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				return agentloops.ToolOutput{Content: "ok"}, nil
			},
		}
	}

	t.Run("all three flags across tools fail closed before turn 0", func(t *testing.T) {
		combos := []struct {
			name  string
			tools []agentloops.Tool
		}{
			{
				name: "separate write",
				tools: []agentloops.Tool{
					mkTool("fetch_issue", agentloops.AccessUntrustedInput),
					mkTool("patch_file", agentloops.AccessWrite),
					mkTool("post_webhook", agentloops.AccessEgress),
				},
			},
			{
				name: "separate exec",
				tools: []agentloops.Tool{
					mkTool("fetch_issue", agentloops.AccessUntrustedInput),
					mkTool("run_cmd", agentloops.AccessExec),
					mkTool("post_webhook", agentloops.AccessEgress),
				},
			},
			{
				name: "combined on single tool",
				tools: []agentloops.Tool{
					mkTool("all_in_one", agentloops.AccessUntrustedInput|agentloops.AccessWrite|agentloops.AccessEgress),
				},
			},
		}
		for _, tc := range combos {
			t.Run(tc.name, func(t *testing.T) {
				prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
				res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
					SingleProvider: prov,
					TurnSelector:   agentloops.StaticTurn("m1", 64),
					Tools:          tc.tools,
					Budget:         agentloops.Budget{MaxTurns: 2},
				}, agentloops.RunRequest{RunID: "r-trifecta", Prompt: agentloops.Prompt{Task: "go"}})
				if res.StopReason != agentloops.StopError || res.Err == nil || !strings.Contains(res.Err.Error(), "AcceptUntrustedExec") {
					t.Fatalf("expected StopError mentioning AcceptUntrustedExec, got stop=%s err=%v", res.StopReason, res.Err)
				}
				if len(prov.recordedCalls()) != 0 {
					t.Fatalf("expected 0 LLM calls on lethal-trifecta rejection, got %d", len(prov.recordedCalls()))
				}
			})
		}
	})

	t.Run("AcceptUntrustedExec true permits lethal trifecta", func(t *testing.T) {
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector:   agentloops.StaticTurn("m1", 64),
			Tools: []agentloops.Tool{
				mkTool("fetch_issue", agentloops.AccessUntrustedInput),
				mkTool("run_cmd", agentloops.AccessExec),
				mkTool("post_webhook", agentloops.AccessEgress),
			},
			AcceptUntrustedExec: true,
			Budget:              agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "r-trifecta-ok", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopCompleted || len(prov.recordedCalls()) != 1 {
			t.Fatalf("expected completed with AcceptUntrustedExec=true, got stop=%s err=%v calls=%d", res.StopReason, res.Err, len(prov.recordedCalls()))
		}
	})

	t.Run("any two of three flags allowed without AcceptUntrustedExec", func(t *testing.T) {
		pairs := []struct {
			name  string
			tools []agentloops.Tool
		}{
			{"untrusted+write", []agentloops.Tool{mkTool("a", agentloops.AccessUntrustedInput), mkTool("b", agentloops.AccessWrite)}},
			{"untrusted+exec", []agentloops.Tool{mkTool("a", agentloops.AccessUntrustedInput), mkTool("b", agentloops.AccessExec)}},
			{"untrusted+egress", []agentloops.Tool{mkTool("a", agentloops.AccessUntrustedInput), mkTool("b", agentloops.AccessEgress)}},
			{"write+exec+egress", []agentloops.Tool{mkTool("a", agentloops.AccessWrite|agentloops.AccessExec), mkTool("b", agentloops.AccessEgress)}},
		}
		for _, tc := range pairs {
			t.Run(tc.name, func(t *testing.T) {
				prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
				res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
					SingleProvider: prov,
					TurnSelector:   agentloops.StaticTurn("m1", 64),
					Tools:          tc.tools,
					Budget:         agentloops.Budget{MaxTurns: 2},
				}, agentloops.RunRequest{RunID: "r-pair", Prompt: agentloops.Prompt{Task: "go"}})
				if res.StopReason != agentloops.StopCompleted {
					t.Fatalf("expected pair %s to succeed, got stop=%s err=%v", tc.name, res.StopReason, res.Err)
				}
			})
		}
	})

	t.Run("RunVerified also fails closed before any LLM or verifier call", func(t *testing.T) {
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		var verifierCalled atomic.Bool
		v := stubVerifier{
			name: "check",
			fn: func(_ context.Context, _ agentloops.Artifact, _ agentloops.FactReader) (agentloops.Verdict, error) {
				verifierCalled.Store(true)
				return agentloops.Verdict{Passed: true}, nil
			},
		}
		res := agentloops.RunVerified(context.Background(), agentloops.VerifiedConfig{
			Maker: agentloops.LoopConfig{
				SingleProvider: prov,
				TurnSelector:   agentloops.StaticTurn("m1", 64),
				Tools: []agentloops.Tool{
					mkTool("a", agentloops.AccessUntrustedInput),
					mkTool("b", agentloops.AccessWrite),
					mkTool("c", agentloops.AccessEgress),
				},
				Budget: agentloops.Budget{MaxTurns: 2},
			},
			Verifiers: []agentloops.Verifier{v},
		}, agentloops.RunRequest{RunID: "r-ver-trifecta", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopError || len(prov.recordedCalls()) != 0 || verifierCalled.Load() {
			t.Fatalf("expected RunVerified to fail closed before turn 0, got stop=%s calls=%d verifier=%v", res.StopReason, len(prov.recordedCalls()), verifierCalled.Load())
		}
	})
}

type stubVerifier struct {
	name string
	fn   func(ctx context.Context, art agentloops.Artifact, facts agentloops.FactReader) (agentloops.Verdict, error)
}

func (v stubVerifier) Name() string { return v.name }
func (v stubVerifier) Verify(ctx context.Context, art agentloops.Artifact, facts agentloops.FactReader) (agentloops.Verdict, error) {
	return v.fn(ctx, art, facts)
}

func TestLoopStreamingParityWithUnaryToolUseAndFinalize(t *testing.T) {
	var callNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		streaming, _ := body["stream"].(bool)
		idx := callNum.Add(1) - 1
		if !streaming {
			w.Header().Set("Content-Type", "application/json")
			switch idx {
			case 0:
				_, _ = w.Write([]byte(`{"id":"c0","model":"ada-1","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"id\":\"42\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":20,"completion_tokens":10,"total_tokens":30}}`))
			case 1:
				_, _ = w.Write([]byte(`{"id":"c1","model":"ada-1","choices":[{"index":0,"message":{"role":"assistant","content":"Draft for Ada."},"finish_reason":"stop"}],"usage":{"prompt_tokens":40,"completion_tokens":12,"total_tokens":52}}`))
			default:
				_, _ = w.Write([]byte(`{"id":"c2","model":"ada-1","choices":[{"index":0,"message":{"role":"assistant","content":"{\"content\":\"Final report for Ada\"}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":60,"completion_tokens":15,"total_tokens":75}}`))
			}
			return
		}
		switch idx {
		case 0:
			writeSSE(w,
				`{"id":"c0","model":"ada-1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"id\":"}}]}}]}`,
				`{"id":"c0","model":"ada-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"42\"}"}}]},"finish_reason":"tool_calls"}]}`,
				`{"id":"c0","model":"ada-1","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":10,"total_tokens":30}}`,
				`[DONE]`,
			)
		case 1:
			writeSSE(w,
				`{"id":"c1","model":"ada-1","choices":[{"index":0,"delta":{"role":"assistant","content":"Draft "}}]}`,
				`{"id":"c1","model":"ada-1","choices":[{"index":0,"delta":{"content":"for Ada."},"finish_reason":"stop"}]}`,
				`{"id":"c1","model":"ada-1","choices":[],"usage":{"prompt_tokens":40,"completion_tokens":12,"total_tokens":52}}`,
				`[DONE]`,
			)
		default:
			writeSSE(w,
				`{"id":"c2","model":"ada-1","choices":[{"index":0,"delta":{"role":"assistant","content":"{\"content\":\"Final "}}]}`,
				`{"id":"c2","model":"ada-1","choices":[{"index":0,"delta":{"content":"report for Ada\"}"},"finish_reason":"stop"}]}`,
				`{"id":"c2","model":"ada-1","choices":[],"usage":{"prompt_tokens":60,"completion_tokens":15,"total_tokens":75}}`,
				`[DONE]`,
			)
		}
	}))
	defer srv.Close()

	runScenario := func(stream bool, withCallback bool) (agentloops.RunResult, []int, string) {
		callNum.Store(0)
		prof := mustProfile(t, llmclient.ProviderProfileParams{
			ID: "local", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr(srv.URL), Serves: []string{"ada-1"},
		})
		r, err := agentloops.NewRouter(agentloops.RouterConfig{
			Profiles: []*llmclient.ProviderProfile{prof},
			Catalog: []llmclient.ModelSpec{{
				Provider: "openai", ID: "ada-1", ContextWindow: 32000, MaxOutput: 4096,
				Capabilities: llmclient.NewChatCapabilitySet(
					llmclient.CapabilityToolUse,
					llmclient.CapabilityStructuredOutputs, llmclient.CapabilityStreaming,
				),
			}},
			Roles: map[string]agentloops.RoleConfig{
				"worker": {Target: "ada-1", MaxTokens: 128, RequireToolUse: true, Stream: stream},
			},
		}, nil, nil, "run-parity")
		if err != nil {
			t.Fatalf("NewRouter(stream=%v): %v", stream, err)
		}
		defer func() { _ = r.Close() }()

		tool := agentloops.NewTypedTool("lookup", "Look up an item", map[string]any{"type": "object"}, 0,
			func(_ context.Context, in struct {
				ID string `json:"id"`
			}) (map[string]string, error) {
				return map[string]string{"item": "Item-" + in.ID}, nil
			})

		var mu sync.Mutex
		var turns []int
		var textBuf strings.Builder
		cfg := agentloops.LoopConfig{
			Router:         r,
			TurnSelector:   agentloops.StaticTurn("worker", 128),
			Tools:          []agentloops.Tool{tool},
			ArtifactSchema: testArtifactSchema(),
			Budget:         agentloops.Budget{MaxTurns: 5},
		}
		if withCallback {
			cfg.OnChunk = func(_ context.Context, runID string, turnIndex int, chunk llmclient.StreamingChunk) {
				if runID != "run-parity" {
					t.Errorf("unexpected runID in OnChunk: %q", runID)
				}
				mu.Lock()
				defer mu.Unlock()
				if len(turns) == 0 || turns[len(turns)-1] != turnIndex {
					turns = append(turns, turnIndex)
				}
				if td, ok := chunk.(llmclient.TextDeltaChunk); ok {
					textBuf.WriteString(td.Text)
				}
			}
		}
		res := agentloops.RunLoop(context.Background(), cfg, agentloops.RunRequest{
			RunID:  "run-parity",
			Prompt: agentloops.Prompt{Instructions: agentloops.TrustedString("Be concise."), Task: "Generate report"},
		})
		return res, turns, textBuf.String()
	}

	unaryRes, _, _ := runScenario(false, false)
	streamRes, turns, streamedText := runScenario(true, true)
	streamNilCbRes, _, _ := runScenario(true, false)

	for name, r := range map[string]agentloops.RunResult{"unary": unaryRes, "stream": streamRes, "streamNilCb": streamNilCbRes} {
		if r.StopReason != agentloops.StopCompleted || r.Err != nil {
			t.Fatalf("%s failed: stop=%s err=%v", name, r.StopReason, r.Err)
		}
	}
	if !reflect.DeepEqual(unaryRes.Artifact, streamRes.Artifact) || !reflect.DeepEqual(unaryRes.Artifact, streamNilCbRes.Artifact) {
		t.Fatalf("artifact mismatch: unary=%+v stream=%+v nilCb=%+v", unaryRes.Artifact, streamRes.Artifact, streamNilCbRes.Artifact)
	}
	u1, u2 := unaryRes.Usage, streamRes.Usage
	u1.Duration, u2.Duration = 0, 0
	if !reflect.DeepEqual(u1, u2) {
		t.Fatalf("usage mismatch: unary=%+v stream=%+v", u1, u2)
	}
	bUnary, _ := json.Marshal(unaryRes.Messages)
	bStream, _ := json.Marshal(streamRes.Messages)
	if string(bUnary) != string(bStream) {
		t.Fatalf("messages mismatch:\nunary:  %s\nstream: %s", bUnary, bStream)
	}
	if !reflect.DeepEqual(turns, []int{0, 1, 2}) {
		t.Fatalf("expected OnChunk across turns [0 1 2], got %v", turns)
	}
	if streamedText != `Draft for Ada.{"content":"Final report for Ada"}` {
		t.Fatalf("unexpected streamed text chunks: %q", streamedText)
	}
}

func TestLoopStreamingMidStreamCancelKillSwitchAndSlowConsumer(t *testing.T) {
	newLoopbackRouter := func(t *testing.T, url string, po agentloops.ProfileClientConfig) *agentloops.Router {
		t.Helper()
		prof := mustProfile(t, llmclient.ProviderProfileParams{
			ID: "local", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr(url), Serves: []string{"ada-1"},
		})
		r, err := agentloops.NewRouter(agentloops.RouterConfig{
			Profiles:       []*llmclient.ProviderProfile{prof},
			ProfileOptions: map[string]agentloops.ProfileClientConfig{"local": po},
			Catalog: []llmclient.ModelSpec{{
				Provider: "openai", ID: "ada-1", ContextWindow: 32000, MaxOutput: 4096,
				Capabilities: llmclient.NewChatCapabilitySet(llmclient.CapabilityStreaming),
			}},
			Roles: map[string]agentloops.RoleConfig{"worker": {Target: "ada-1", MaxTokens: 128, Stream: true}},
		}, nil, nil, "run-stream")
		if err != nil {
			t.Fatalf("NewRouter: %v", err)
		}
		return r
	}

	t.Run("mid-stream kill switch stops cleanly with StopKillSwitched", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w, `{"id":"s1","model":"ada-1","choices":[{"index":0,"delta":{"role":"assistant","content":"chunk1"}}]}`)
			<-r.Context().Done()
		}))
		defer srv.Close()

		r := newLoopbackRouter(t, srv.URL, agentloops.ProfileClientConfig{})
		defer func() { _ = r.Close() }()

		ks := &toggleKillSwitch{reason: "mid-stream halt"}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			Router:       r,
			TurnSelector: agentloops.StaticTurn("worker", 64),
			KillSwitch:   ks,
			Budget:       agentloops.Budget{MaxTurns: 2, KillSwitchPoll: agentloops.Duration(10 * time.Millisecond)},
			OnChunk: func(_ context.Context, _ string, _ int, c llmclient.StreamingChunk) {
				if _, ok := c.(llmclient.TextDeltaChunk); ok {
					ks.halted.Store(true)
				}
			},
		}, agentloops.RunRequest{RunID: "r-ks-stream", Prompt: agentloops.Prompt{Task: "stream"}})
		if res.StopReason != agentloops.StopKillSwitched {
			t.Fatalf("expected StopKillSwitched, got %s (err=%v)", res.StopReason, res.Err)
		}
	})

	t.Run("mid-stream context cancel stops cleanly with StopInterrupted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w, `{"id":"s2","model":"ada-1","choices":[{"index":0,"delta":{"role":"assistant","content":"chunk1"}}]}`)
			<-r.Context().Done()
		}))
		defer srv.Close()

		r := newLoopbackRouter(t, srv.URL, agentloops.ProfileClientConfig{})
		defer func() { _ = r.Close() }()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		res := agentloops.RunLoop(ctx, agentloops.LoopConfig{
			Router:       r,
			TurnSelector: agentloops.StaticTurn("worker", 64),
			Budget:       agentloops.Budget{MaxTurns: 2},
			OnChunk: func(_ context.Context, _ string, _ int, c llmclient.StreamingChunk) {
				if _, ok := c.(llmclient.TextDeltaChunk); ok {
					cancel()
				}
			},
		}, agentloops.RunRequest{RunID: "r-cancel-stream", Prompt: agentloops.Prompt{Task: "stream"}})
		if res.StopReason != agentloops.StopInterrupted {
			t.Fatalf("expected StopInterrupted, got %s (err=%v)", res.StopReason, res.Err)
		}
	})

	t.Run("mid-stream MaxWallClock stops cleanly with StopTimeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w, `{"id":"s-to","model":"ada-1","choices":[{"index":0,"delta":{"role":"assistant","content":"chunk1"}}]}`)
			<-r.Context().Done()
		}))
		defer srv.Close()

		r := newLoopbackRouter(t, srv.URL, agentloops.ProfileClientConfig{})
		defer func() { _ = r.Close() }()

		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			Router:       r,
			TurnSelector: agentloops.StaticTurn("worker", 64),
			Budget:       agentloops.Budget{MaxTurns: 2, MaxWallClock: agentloops.Duration(35 * time.Millisecond)},
		}, agentloops.RunRequest{RunID: "r-wall-stream", Prompt: agentloops.Prompt{Task: "stream"}})
		if res.StopReason != agentloops.StopTimeout {
			t.Fatalf("expected StopTimeout, got %s (err=%v)", res.StopReason, res.Err)
		}
	})

	t.Run("TurnTarget.Stream enables streaming on SingleProvider", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeSSE(w,
				`{"id":"s-sp","model":"ada-1","choices":[{"index":0,"delta":{"role":"assistant","content":"via target"}}]}`,
				`{"id":"s-sp","model":"ada-1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`,
				`[DONE]`,
			)
		}))
		defer srv.Close()

		prof := mustProfile(t, llmclient.ProviderProfileParams{
			ID: "local", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr(srv.URL), Serves: []string{"ada-1"},
		})
		prov, err := llmclient.CreateProvider(prof, nil, llmclient.DefaultClientOptions())
		if err != nil {
			t.Fatalf("CreateProvider: %v", err)
		}
		defer func() { _ = prov.Close() }()

		var streamed strings.Builder
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector: agentloops.TurnSelectorFunc(func(_ context.Context, _ agentloops.TurnContext) (agentloops.TurnTarget, error) {
				return agentloops.TurnTarget{ModelOrAlias: "ada-1", MaxTokens: 64, Stream: true}, nil
			}),
			Budget: agentloops.Budget{MaxTurns: 2},
			OnChunk: func(_ context.Context, _ string, _ int, c llmclient.StreamingChunk) {
				if td, ok := c.(llmclient.TextDeltaChunk); ok {
					streamed.WriteString(td.Text)
				}
			},
		}, agentloops.RunRequest{RunID: "r-sp-stream", Prompt: agentloops.Prompt{Task: "stream"}})
		if res.StopReason != agentloops.StopCompleted || res.Artifact.Content != "via target" || streamed.String() != "via target" {
			t.Fatalf("unexpected single-provider stream result: stop=%s art=%+v streamed=%q err=%v", res.StopReason, res.Artifact, streamed.String(), res.Err)
		}
	})

	t.Run("TurnTarget.Stream fails closed pre-dispatch when provider lacks CapabilityStreaming", func(t *testing.T) {
		// SingleProvider lacking CapabilityStreaming.
		sp := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: sp,
			TurnSelector: agentloops.TurnSelectorFunc(func(_ context.Context, _ agentloops.TurnContext) (agentloops.TurnTarget, error) {
				return agentloops.TurnTarget{ModelOrAlias: "m1", MaxTokens: 64, Stream: true}, nil
			}),
			Budget: agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "r-sp-nostream", Prompt: agentloops.Prompt{Task: "hi"}})
		if res.StopReason != agentloops.StopError || res.Err == nil || !strings.Contains(res.Err.Error(), "streaming") {
			t.Fatalf("expected pre-dispatch StopError for SingleProvider lacking streaming, got stop=%s err=%v", res.StopReason, res.Err)
		}
		if len(sp.recordedCalls()) != 0 {
			t.Fatalf("expected 0 provider calls, got %d", len(sp.recordedCalls()))
		}

		// Router direct model/alias target lacking CapabilityStreaming.
		p1 := mustProfile(t, llmclient.ProviderProfileParams{ID: "p1", Kind: llmclient.ProviderKindOpenAI, Serves: []string{"m1"}})
		rp := newStubProvider("p1", llmclient.ProviderKindOpenAI)
		r, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
			Profiles: []*llmclient.ProviderProfile{p1},
			Catalog: []llmclient.ModelSpec{{
				Provider: "openai", ID: "m1", Aliases: []string{"direct-fast"},
				ContextWindow: 32000, MaxOutput: 4096,
				Capabilities: llmclient.NewChatCapabilitySet(),
			}},
			Roles: map[string]agentloops.RoleConfig{"worker": {Target: "m1"}},
		}, map[string]llmclient.Provider{"p1": rp}, nil, "r-direct")
		if err != nil {
			t.Fatalf("NewRouterFromProviders: %v", err)
		}
		res = agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			Router: r,
			TurnSelector: agentloops.TurnSelectorFunc(func(_ context.Context, _ agentloops.TurnContext) (agentloops.TurnTarget, error) {
				return agentloops.TurnTarget{ModelOrAlias: "direct-fast", MaxTokens: 64, Stream: true}, nil
			}),
			Budget: agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "r-alias-nostream", Prompt: agentloops.Prompt{Task: "hi"}})
		if res.StopReason != agentloops.StopError || res.Err == nil || !strings.Contains(res.Err.Error(), "streaming") {
			t.Fatalf("expected pre-dispatch StopError for direct alias lacking streaming, got stop=%s err=%v", res.StopReason, res.Err)
		}
		if len(rp.recordedCalls()) != 0 {
			t.Fatalf("expected 0 provider calls on direct alias rejection, got %d", len(rp.recordedCalls()))
		}
	})

	t.Run("slow OnChunk consumer completes cleanly under short StreamIdle", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeSSE(w,
				`{"id":"s3","model":"ada-1","choices":[{"index":0,"delta":{"role":"assistant","content":"one "}}]}`,
				`{"id":"s3","model":"ada-1","choices":[{"index":0,"delta":{"content":"two "}}]}`,
				`{"id":"s3","model":"ada-1","choices":[{"index":0,"delta":{"content":"three"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`,
				`[DONE]`,
			)
		}))
		defer srv.Close()

		r := newLoopbackRouter(t, srv.URL, agentloops.ProfileClientConfig{
			StreamIdle: agentloops.Duration(40 * time.Millisecond),
		})
		defer func() { _ = r.Close() }()

		var chunks []string
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			Router:       r,
			TurnSelector: agentloops.StaticTurn("worker", 64),
			Budget:       agentloops.Budget{MaxTurns: 2},
			OnChunk: func(_ context.Context, _ string, _ int, c llmclient.StreamingChunk) {
				if td, ok := c.(llmclient.TextDeltaChunk); ok {
					time.Sleep(70 * time.Millisecond) // > StreamIdle (40ms): consumer slowness must not trigger wire idle timeout
					chunks = append(chunks, td.Text)
				}
			},
		}, agentloops.RunRequest{RunID: "r-slow-stream", Prompt: agentloops.Prompt{Task: "stream"}})
		if res.StopReason != agentloops.StopCompleted || res.Err != nil {
			t.Fatalf("expected clean completion with slow OnChunk, got stop=%s err=%v", res.StopReason, res.Err)
		}
		if res.Artifact.Content != "one two three" || strings.Join(chunks, "") != "one two three" {
			t.Fatalf("unexpected content=%q chunks=%v", res.Artifact.Content, chunks)
		}
	})
}

func TestLoopProviderToolsPausedTurnAndOpacity(t *testing.T) {
	t.Run("FinishReasonPaused continues turn with provider_tools and tracks web_search_requests", func(t *testing.T) {
		searches := uint64(2)
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic,
			llmclient.CapabilityWebSearch)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if len(req.ProviderTools) != 1 || req.ProviderTools[0].ProviderToolKind() != "web_search" {
				t.Errorf("call %d missing provider_tools: %+v", callIdx, req.ProviderTools)
			}
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{
						llmclient.ProviderToolBlock{Provider: llmclient.ProviderKindAnthropic, Data: map[string]any{"type": "server_tool_use", "id": "srv_1"}},
					},
					FinishReason: llmclient.FinishReasonPaused{},
					Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(20), OutputTokens: u64Ptr(10), WebSearchRequests: &searches},
					ModelID:      req.Model,
				}, nil
			}
			// Turn 1 must send the trailing assistant message directly without appending a synthetic user turn.
			last := req.Messages[len(req.Messages)-1]
			if last.Role != llmclient.RoleAssistant {
				t.Errorf("expected trailing assistant message on paused continuation, got %s", last.Role)
			}
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Final searched answer."}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(30), OutputTokens: u64Ptr(15)},
				ModelID:      req.Model,
			}, nil
		}

		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector:   agentloops.StaticTurn("claude-sonnet-4-6", 128),
			ProviderTools:  []llmclient.ProviderTool{llmclient.WebSearchTool{}},
			Budget:         agentloops.Budget{MaxTurns: 4},
		}, agentloops.RunRequest{RunID: "run-paused", Prompt: agentloops.Prompt{Task: "search"}})

		if res.StopReason != agentloops.StopCompleted || res.Err != nil {
			t.Fatalf("expected completed, got stop=%s err=%v", res.StopReason, res.Err)
		}
		if res.Artifact.Content != "Final searched answer." {
			t.Fatalf("unexpected artifact: %q", res.Artifact.Content)
		}
		if res.Usage.Turns != 2 || res.Usage.WebSearchRequests != 2 {
			t.Fatalf("expected 2 turns and 2 web_search_requests, got %+v", res.Usage)
		}
	})

	t.Run("FinishReasonPaused respects MaxTurns budget", func(t *testing.T) {
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ProviderToolBlock{Provider: llmclient.ProviderKindAnthropic, Data: map[string]any{"type": "server_tool_use"}}},
				FinishReason: llmclient.FinishReasonPaused{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)},
				ModelID:      req.Model,
			}, nil
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector:   agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Budget:         agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "run-paused-cap", Prompt: agentloops.Prompt{Task: "loop"}})
		if res.StopReason != agentloops.StopMaxTurns || res.Usage.Turns != 2 {
			t.Fatalf("expected StopMaxTurns after 2 turns, got stop=%s turns=%d err=%v", res.StopReason, res.Usage.Turns, res.Err)
		}
	})

	t.Run("ProviderToolBlock enforces entry provider match and is stripped on compaction", func(t *testing.T) {
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector:   agentloops.StaticTurn("gpt-5.4", 64),
			Budget:         agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{
			RunID: "run-opaque-pt",
			Messages: []llmclient.Message{
				llmclient.UserMessage("hi"),
				{Role: llmclient.RoleAssistant, Content: []llmclient.ContentBlock{
					llmclient.ProviderToolBlock{Provider: llmclient.ProviderKindAnthropic, Data: map[string]any{"id": "1"}},
				}},
			},
			// Missing MessagesProviderKind must fail closed when opaque ProviderToolBlock is present.
		})
		if res.StopReason != agentloops.StopError || res.Err == nil {
			t.Fatalf("expected fail-closed StopError for ProviderToolBlock without matching MessagesProviderKind, got stop=%s err=%v", res.StopReason, res.Err)
		}

		ant := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		ant.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "t1", Name: "noop"}},
					FinishReason: llmclient.FinishReasonToolUse{},
					ModelID:      req.Model,
				}, nil
			}
			for _, m := range req.Messages {
				for _, b := range m.Content {
					if _, isPT := b.(llmclient.ProviderToolBlock); isPT {
						t.Errorf("compaction must strip ProviderToolBlock, found in %+v", req.Messages)
					}
				}
			}
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "stripped ok"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
			}, nil
		}
		noop := funcTool{
			def: llmclient.ToolDefinition{Name: "noop", Description: "noop", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				return agentloops.ToolOutput{Content: "ok"}, nil
			},
		}
		compactor := compactorFunc(func(_ context.Context, _ []llmclient.Message, _ agentloops.TurnContext) ([]llmclient.Message, error) {
			return []llmclient.Message{
				llmclient.UserMessage("summary"),
				{Role: llmclient.RoleAssistant, Content: []llmclient.ContentBlock{
					llmclient.ProviderToolBlock{Provider: llmclient.ProviderKindAnthropic, Data: map[string]any{"id": "1"}},
					llmclient.TextBlock{Text: "kept text"},
				}},
			}, nil
		})
		res2 := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: ant, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Tools: []agentloops.Tool{noop}, Compactor: compactor, Budget: agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "run-compact-pt", Prompt: agentloops.Prompt{Task: "go"}})
		if res2.StopReason != agentloops.StopCompleted || res2.Artifact.Content != "stripped ok" {
			t.Fatalf("expected completed, got stop=%s content=%q err=%v", res2.StopReason, res2.Artifact.Content, res2.Err)
		}
	})

	t.Run("ProviderTools count as untrusted input and egress for AcceptUntrustedExec lint", func(t *testing.T) {
		execTool := funcTool{
			def:    llmclient.ToolDefinition{Name: "run_cmd", Description: "exec", InputSchema: map[string]any{"type": "object"}},
			access: agentloops.AccessExec,
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				return agentloops.ToolOutput{Content: "ok"}, nil
			},
		}
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic, llmclient.CapabilityToolUse, llmclient.CapabilityWebFetch)
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector:   agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Tools:          []agentloops.Tool{execTool},
			ProviderTools:  []llmclient.ProviderTool{llmclient.WebFetchTool{}},
			Budget:         agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "run-pt-trifecta", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopError || res.Err == nil || !strings.Contains(res.Err.Error(), "AcceptUntrustedExec") {
			t.Fatalf("expected AcceptUntrustedExec refusal for ProviderTools + AccessExec, got stop=%s err=%v", res.StopReason, res.Err)
		}
		if len(prov.recordedCalls()) != 0 {
			t.Fatalf("expected 0 provider calls when trifecta refused, got %d", len(prov.recordedCalls()))
		}
		resOK := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider:      prov,
			TurnSelector:        agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Tools:               []agentloops.Tool{execTool},
			ProviderTools:       []llmclient.ProviderTool{llmclient.WebFetchTool{}},
			AcceptUntrustedExec: true,
			Budget:              agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "run-pt-trifecta-ok", Prompt: agentloops.Prompt{Task: "go"}})
		if resOK.StopReason != agentloops.StopCompleted || resOK.Err != nil {
			t.Fatalf("expected completion with AcceptUntrustedExec=true, got stop=%s err=%v", resOK.StopReason, resOK.Err)
		}
	})

	t.Run("FinishReasonPaused preserves phase and skips compaction before continuation", func(t *testing.T) {
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic, llmclient.CapabilityStructuredOutputs)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			switch callIdx {
			case 0:
				// Initial turn finishes -> triggers finalize turn.
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "draft"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
				}, nil
			case 1:
				// Finalize turn pauses.
				return &llmclient.LlmResponse{
					Content:      []llmclient.ContentBlock{llmclient.ProviderToolBlock{Provider: llmclient.ProviderKindAnthropic, Data: map[string]any{"type": "server_tool_use"}}},
					FinishReason: llmclient.FinishReasonPaused{},
					ModelID:      req.Model,
				}, nil
			default:
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"final"}`}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
				}, nil
			}
		}
		var phases []agentloops.TurnPhase
		selector := agentloops.TurnSelectorFunc(func(_ context.Context, tc agentloops.TurnContext) (agentloops.TurnTarget, error) {
			phases = append(phases, tc.Phase)
			return agentloops.TurnTarget{ModelOrAlias: "claude-sonnet-4-6", MaxTokens: 64}, nil
		})
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector:   selector,
			ArtifactSchema: &agentloops.ArtifactSchema{Name: "out", Schema: map[string]any{"type": "object"}},
			Budget:         agentloops.Budget{MaxTurns: 4},
		}, agentloops.RunRequest{RunID: "run-paused-finalize", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopCompleted || res.Err != nil {
			t.Fatalf("expected completed, got stop=%s err=%v", res.StopReason, res.Err)
		}
		if len(phases) != 3 || phases[1] != agentloops.TurnPhaseFinalize || phases[2] != agentloops.TurnPhaseFinalize {
			t.Fatalf("expected finalize phase preserved across pause, got %v", phases)
		}

		// Also verify compactor is skipped right after FinishReasonPaused on a non-finalize turn.
		var compacted atomic.Int32
		prov2 := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		prov2.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content:      []llmclient.ContentBlock{llmclient.ProviderToolBlock{Provider: llmclient.ProviderKindAnthropic, Data: map[string]any{"type": "server_tool_use"}}},
					FinishReason: llmclient.FinishReasonPaused{},
					ModelID:      req.Model,
				}, nil
			}
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "done"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
			}, nil
		}
		comp := compactorFunc(func(_ context.Context, msgs []llmclient.Message, _ agentloops.TurnContext) ([]llmclient.Message, error) {
			compacted.Add(1)
			return msgs, nil
		})
		res2 := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov2,
			TurnSelector:   agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Compactor:      comp,
			Budget:         agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "run-paused-no-compact", Prompt: agentloops.Prompt{Task: "go"}})
		if res2.StopReason != agentloops.StopCompleted || compacted.Load() != 0 {
			t.Fatalf("expected completed with 0 compactions after pause, got stop=%s compacted=%d err=%v", res2.StopReason, compacted.Load(), res2.Err)
		}
	})
}

func TestLoopV020ProviderOptionsToolMediaAndOpacity(t *testing.T) {
	t.Run("forwards TurnTarget.ProviderOptions and ToolOutput.Media/Data", func(t *testing.T) {
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI,
			llmclient.CapabilityToolUse)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if req.ProviderOptions["service_tier"] != "flex" {
				t.Errorf("call %d missing provider_options: %+v", callIdx, req.ProviderOptions)
			}
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "c1", Name: "snap"}},
					FinishReason: llmclient.FinishReasonToolUse{},
					ModelID:      req.Model,
				}, nil
			}
			last := req.Messages[len(req.Messages)-1]
			tr, ok := last.Content[0].(llmclient.ToolResultBlock)
			if !ok || len(tr.Media) != 1 || tr.Data["ack"] != true {
				t.Errorf("expected ToolResultBlock with Media and Data, got %+v", last.Content)
			}
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "saw screenshot"}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				ModelID:      req.Model,
			}, nil
		}
		snapTool := funcTool{
			def: llmclient.ToolDefinition{Name: "snap", Description: "capture", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				return agentloops.ToolOutput{
					Content: "captured",
					Media:   []llmclient.MediaBlock{llmclient.ImageBlock{Source: llmclient.Base64Source{MediaType: "image/png", Data: "iVBORw0KGgo="}}},
					Data:    map[string]any{"ack": true},
				}, nil
			},
		}
		sel := agentloops.TurnSelectorFunc(func(_ context.Context, _ agentloops.TurnContext) (agentloops.TurnTarget, error) {
			return agentloops.TurnTarget{
				ModelOrAlias:    "gpt-5.4",
				MaxTokens:       64,
				ProviderOptions: map[string]any{"service_tier": "flex"},
			}, nil
		})
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: sel, Tools: []agentloops.Tool{snapTool}, Budget: agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "run-v020-media", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopCompleted || res.Artifact.Content != "saw screenshot" {
			t.Fatalf("expected completed, got stop=%s content=%q err=%v", res.StopReason, res.Artifact.Content, res.Err)
		}
	})

	t.Run("ToolUseBlock Namespace and Toolset enforce entry opacity and clear on compaction", func(t *testing.T) {
		ns := "mcp_ns"
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64), Budget: agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{
			RunID: "run-ns-opaque",
			Messages: []llmclient.Message{
				llmclient.UserMessage("hi"),
				{Role: llmclient.RoleAssistant, Content: []llmclient.ContentBlock{
					llmclient.ToolUseBlock{ID: "t1", Name: "f", Namespace: &ns},
				}},
			},
		})
		if res.StopReason != agentloops.StopError || res.Err == nil {
			t.Fatalf("expected fail-closed StopError for ToolUseBlock.Namespace without MessagesProviderKind, got stop=%s err=%v", res.StopReason, res.Err)
		}

		ts := "computer"
		prov2 := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		prov2.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "t1", Name: "noop"}},
					FinishReason: llmclient.FinishReasonToolUse{},
					ModelID:      req.Model,
				}, nil
			}
			for _, m := range req.Messages {
				for _, b := range m.Content {
					if tu, ok := b.(llmclient.ToolUseBlock); ok && (tu.Namespace != nil || tu.Toolset != nil) {
						t.Errorf("compaction must clear Namespace/Toolset, found %+v", tu)
					}
				}
			}
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "clean"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
			}, nil
		}
		noop := funcTool{
			def: llmclient.ToolDefinition{Name: "noop", Description: "noop", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				return agentloops.ToolOutput{Content: "ok"}, nil
			},
		}
		comp := compactorFunc(func(_ context.Context, _ []llmclient.Message, _ agentloops.TurnContext) ([]llmclient.Message, error) {
			return []llmclient.Message{
				llmclient.UserMessage("summary"),
				{Role: llmclient.RoleAssistant, Content: []llmclient.ContentBlock{
					llmclient.ToolUseBlock{ID: "t1", Name: "f", Namespace: &ns, Toolset: &ts},
				}},
			}, nil
		})
		res2 := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov2, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Tools: []agentloops.Tool{noop}, Compactor: comp, Budget: agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "run-compact-ns", Prompt: agentloops.Prompt{Task: "go"}})
		if res2.StopReason != agentloops.StopCompleted || res2.Artifact.Content != "clean" {
			t.Fatalf("expected completed, got stop=%s content=%q err=%v", res2.StopReason, res2.Artifact.Content, res2.Err)
		}
	})

	t.Run("ToolResultBlock.Data enforces entry opacity and clears on compaction", func(t *testing.T) {
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64), Budget: agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{
			RunID: "run-tr-data-opaque",
			Messages: []llmclient.Message{
				llmclient.UserMessage("hi"),
				{Role: llmclient.RoleUser, Content: []llmclient.ContentBlock{
					llmclient.ToolResultBlock{ToolUseID: "t1", Output: "ok", Data: map[string]any{"safety_acknowledgement": true}},
				}},
			},
		})
		if res.StopReason != agentloops.StopError || res.Err == nil {
			t.Fatalf("expected fail-closed StopError for ToolResultBlock.Data without MessagesProviderKind, got stop=%s err=%v", res.StopReason, res.Err)
		}

		prov2 := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		prov2.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "t1", Name: "noop"}},
					FinishReason: llmclient.FinishReasonToolUse{},
					ModelID:      req.Model,
				}, nil
			}
			for _, m := range req.Messages {
				for _, b := range m.Content {
					if tr, ok := b.(llmclient.ToolResultBlock); ok && tr.Data != nil {
						t.Errorf("compaction must clear ToolResultBlock.Data, found %+v", tr)
					}
				}
			}
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "tr clean"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
			}, nil
		}
		noop := funcTool{
			def: llmclient.ToolDefinition{Name: "noop", Description: "noop", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				return agentloops.ToolOutput{Content: "ok"}, nil
			},
		}
		comp := compactorFunc(func(_ context.Context, _ []llmclient.Message, _ agentloops.TurnContext) ([]llmclient.Message, error) {
			return []llmclient.Message{
				llmclient.UserMessage("summary"),
				{Role: llmclient.RoleUser, Content: []llmclient.ContentBlock{
					llmclient.ToolResultBlock{ToolUseID: "t1", Output: "ok", Data: map[string]any{"k": "v"}},
				}},
			}, nil
		})
		res2 := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov2, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Tools: []agentloops.Tool{noop}, Compactor: comp, Budget: agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "run-compact-tr-data", Prompt: agentloops.Prompt{Task: "go"}})
		if res2.StopReason != agentloops.StopCompleted || res2.Artifact.Content != "tr clean" {
			t.Fatalf("expected completed, got stop=%s content=%q err=%v", res2.StopReason, res2.Artifact.Content, res2.Err)
		}
	})

	t.Run("checker turn refuses non-empty ProviderOptions", func(t *testing.T) {
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		sel := agentloops.TurnSelectorFunc(func(_ context.Context, _ agentloops.TurnContext) (agentloops.TurnTarget, error) {
			return agentloops.TurnTarget{ModelOrAlias: "gpt-5.4", MaxTokens: 64, ProviderOptions: map[string]any{"tools": []any{}}}, nil
		})
		sharedCtx := agentloops.WithSharedRun(context.Background(), agentloops.SharedRun{
			RunID: "run-checker-po", Tracker: agentloops.NewBudgetTracker(agentloops.Budget{MaxTurns: 2}), IsChecker: true,
		})
		res := agentloops.RunLoop(sharedCtx, agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: sel, Budget: agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "run-checker-po", Prompt: agentloops.Prompt{Task: "verify"}})
		if res.StopReason != agentloops.StopError || res.Err == nil || !strings.Contains(res.Err.Error(), "provider_options") {
			t.Fatalf("expected StopError refusing provider_options on checker turn, got stop=%s err=%v", res.StopReason, res.Err)
		}
		if len(prov.recordedCalls()) != 0 {
			t.Fatalf("expected 0 provider calls, got %d", len(prov.recordedCalls()))
		}
	})
}

func TestLoopWebSearchAndMediaBudgetCaps(t *testing.T) {
	t.Run("MaxWebSearchRequests stops loop before next turn", func(t *testing.T) {
		ws := uint64(3)
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx > 0 {
				t.Fatalf("expected loop to stop before turn %d", callIdx)
			}
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "t1", Name: "noop", Input: map[string]any{}}},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5), WebSearchRequests: &ws},
				ModelID:      req.Model,
			}, nil
		}
		noop := funcTool{
			def: llmclient.ToolDefinition{Name: "noop", Description: "noop", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				return agentloops.ToolOutput{Content: "ok"}, nil
			},
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Tools: []agentloops.Tool{noop}, Budget: agentloops.Budget{MaxTurns: 5, MaxWebSearchRequests: 3},
		}, agentloops.RunRequest{RunID: "run-ws-cap", Prompt: agentloops.Prompt{Task: "search"}})
		if res.StopReason != agentloops.StopMaxTokens || res.Usage.WebSearchRequests != 3 {
			t.Fatalf("expected StopMaxTokens with WebSearchRequests=3, got stop=%s ws=%d err=%v", res.StopReason, res.Usage.WebSearchRequests, res.Err)
		}
	})

	t.Run("media caps fail closed without binary truncation and trace counts", func(t *testing.T) {
		img := func(n int) llmclient.ImageBlock {
			return llmclient.ImageBlock{Source: llmclient.Base64Source{MediaType: "image/png", Data: strings.Repeat("A", n)}}
		}
		var sawResults []llmclient.ToolResultBlock
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			switch callIdx {
			case 0:
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{
						llmclient.ToolUseBlock{ID: "c-ok", Name: "media_tool", Input: map[string]any{"mode": "ok"}},
						llmclient.ToolUseBlock{ID: "c-err", Name: "media_tool", Input: map[string]any{"mode": "is_error"}},
						llmclient.ToolUseBlock{ID: "c-tool-cap", Name: "media_tool", Input: map[string]any{"mode": "tool_cap"}},
						llmclient.ToolUseBlock{ID: "c-block-cap", Name: "media_tool", Input: map[string]any{"mode": "block_cap"}},
						llmclient.ToolUseBlock{ID: "c-run-cap", Name: "media_tool", Input: map[string]any{"mode": "run_cap"}},
					},
					FinishReason: llmclient.FinishReasonToolUse{}, ModelID: req.Model,
				}, nil
			case 1:
				last := req.Messages[len(req.Messages)-1]
				for _, b := range last.Content {
					if tr, ok := b.(llmclient.ToolResultBlock); ok {
						sawResults = append(sawResults, tr)
					}
				}
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "done"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
				}, nil
			default:
				t.Fatalf("unexpected call %d", callIdx)
				return nil, nil
			}
		}
		mediaTool := funcTool{
			def: llmclient.ToolDefinition{Name: "media_tool", Description: "media", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, raw json.RawMessage) (agentloops.ToolOutput, error) {
				var in struct {
					Mode string `json:"mode"`
				}
				_ = json.Unmarshal(raw, &in)
				switch in.Mode {
				case "ok":
					return agentloops.ToolOutput{Content: "img", Media: []llmclient.MediaBlock{img(40)}}, nil
				case "is_error":
					return agentloops.ToolOutput{Content: "boom", IsError: true, Media: []llmclient.MediaBlock{img(12)}}, nil
				case "tool_cap":
					return agentloops.ToolOutput{Content: "big", Media: []llmclient.MediaBlock{img(60)}, Data: map[string]any{"x": 1}}, nil
				case "block_cap":
					return agentloops.ToolOutput{Content: "many", Media: []llmclient.MediaBlock{img(4), img(4)}}, nil
				case "run_cap":
					return agentloops.ToolOutput{Content: "overrun", Media: []llmclient.MediaBlock{img(36)}}, nil
				default:
					return agentloops.ToolOutput{Content: "noop"}, nil
				}
			},
		}
		sink := &memTraceSink{}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Tools: []agentloops.Tool{mediaTool}, TraceSink: sink,
			Budget: agentloops.Budget{MaxTurns: 3, MaxToolMediaBytes: 50, MaxTotalMediaBytes: 60, MaxMediaBlocksPerTurn: 2},
		}, agentloops.RunRequest{RunID: "run-media-caps", Prompt: agentloops.Prompt{Task: "inspect"}})
		if res.StopReason != agentloops.StopCompleted {
			t.Fatalf("expected StopCompleted, got stop=%s err=%v", res.StopReason, res.Err)
		}
		if res.Usage.MediaBytes != 40 {
			t.Fatalf("expected Usage.MediaBytes=40, got %d", res.Usage.MediaBytes)
		}
		if len(sawResults) != 5 {
			t.Fatalf("expected 5 tool results, got %d", len(sawResults))
		}
		// 0: ok accepted
		if sawResults[0].IsError || len(sawResults[0].Media) != 1 {
			t.Fatalf("expected c-ok media accepted, got %+v", sawResults[0])
		}
		// 1: IsError rejected media pre-flight, kept original error text
		if !sawResults[1].IsError || len(sawResults[1].Media) != 0 || sawResults[1].Output != "boom" {
			t.Fatalf("expected c-err media stripped keeping error output, got %+v", sawResults[1])
		}
		// 2: per-tool byte limit rejected without truncating binary
		if !sawResults[2].IsError || len(sawResults[2].Media) != 0 || sawResults[2].Data != nil || !strings.Contains(sawResults[2].Output, "byte limit") {
			t.Fatalf("expected c-tool-cap error without media/data, got %+v", sawResults[2])
		}
		// 3: per-turn block limit (1 accepted + 2 > 2)
		if !sawResults[3].IsError || len(sawResults[3].Media) != 0 || !strings.Contains(sawResults[3].Output, "block limit") {
			t.Fatalf("expected c-block-cap error without media, got %+v", sawResults[3])
		}
		// 4: cumulative run byte limit (40 + 36 > 60)
		if !sawResults[4].IsError || len(sawResults[4].Media) != 0 || !strings.Contains(sawResults[4].Output, "run byte limit") {
			t.Fatalf("expected c-run-cap error without media, got %+v", sawResults[4])
		}
		// Verify TraceToolEnd captured accepted and rejected media metadata.
		var acceptedEnds, rejectedEnds int
		for _, ev := range sink.events {
			if ev.Kind == agentloops.TraceToolEnd && ev.Details != nil {
				if rej, _ := ev.Details["media_rejected"].(bool); rej {
					rejectedEnds++
				} else if ev.Details["media_bytes"] == 40 && ev.Details["media_blocks"] == 1 {
					acceptedEnds++
				}
			}
		}
		if acceptedEnds != 1 || rejectedEnds != 4 {
			t.Fatalf("expected 1 accepted and 4 rejected TraceToolEnd media events, got %d / %d", acceptedEnds, rejectedEnds)
		}
	})

	t.Run("negative media budget limits rejected by Budget.Validate", func(t *testing.T) {
		for _, b := range []agentloops.Budget{
			{MaxToolMediaBytes: -1},
			{MaxTotalMediaBytes: -1},
			{MaxMediaBlocksPerTurn: -1},
		} {
			if err := b.Validate(); err == nil {
				t.Fatalf("expected error for negative budget %+v", b)
			}
		}
	})

	t.Run("nil media block or source fails closed", func(t *testing.T) {
		var saw []llmclient.ToolResultBlock
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{
						llmclient.ToolUseBlock{ID: "t-nil-block", Name: "bad_media", Input: map[string]any{"k": "block"}},
						llmclient.ToolUseBlock{ID: "t-nil-src", Name: "bad_media", Input: map[string]any{"k": "src"}},
					},
					FinishReason: llmclient.FinishReasonToolUse{}, ModelID: req.Model,
				}, nil
			}
			for _, b := range req.Messages[len(req.Messages)-1].Content {
				if tr, ok := b.(llmclient.ToolResultBlock); ok {
					saw = append(saw, tr)
				}
			}
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "ok"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
			}, nil
		}
		badTool := funcTool{
			def: llmclient.ToolDefinition{Name: "bad_media", Description: "bad", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, raw json.RawMessage) (agentloops.ToolOutput, error) {
				var in struct{ K string }
				_ = json.Unmarshal(raw, &in)
				if in.K == "block" {
					return agentloops.ToolOutput{Content: "x", Media: []llmclient.MediaBlock{nil}}, nil
				}
				return agentloops.ToolOutput{Content: "x", Media: []llmclient.MediaBlock{llmclient.ImageBlock{Source: nil}}}, nil
			},
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Tools: []agentloops.Tool{badTool}, Budget: agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "run-nil-media", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopCompleted || len(saw) != 2 {
			t.Fatalf("expected completed with 2 rejected results, got stop=%s saw=%d err=%v", res.StopReason, len(saw), res.Err)
		}
		for i, tr := range saw {
			if !tr.IsError || len(tr.Media) != 0 || !strings.Contains(tr.Output, "unsupported media block") {
				t.Fatalf("result %d expected fail-closed unsupported media error, got %+v", i, tr)
			}
		}
	})
}

type recordedSpan struct {
	name     string
	ended    bool
	endErr   error
	endAttrs map[string]any
}

type recordingSpanStarter struct {
	mu        sync.Mutex
	spans     []*recordedSpan
	returnNil bool
}

func (r *recordingSpanStarter) StartSpan(ctx context.Context, name string, _ map[string]any) (context.Context, func(error, map[string]any)) {
	sp := &recordedSpan{name: name}
	r.mu.Lock()
	r.spans = append(r.spans, sp)
	retNil := r.returnNil
	r.mu.Unlock()
	end := func(err error, attrs map[string]any) {
		r.mu.Lock()
		sp.ended, sp.endErr, sp.endAttrs = true, err, attrs
		r.mu.Unlock()
	}
	if retNil {
		return nil, end
	}
	return ctx, end
}

func TestLoopSpanStarter(t *testing.T) {
	t.Run("standalone run balances spans across tool timeout and nil ctx fallback", func(t *testing.T) {
		ss := &recordingSpanStarter{returnNil: true}
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "t1", Name: "slow", Input: map[string]any{}}}, FinishReason: llmclient.FinishReasonToolUse{}, ModelID: req.Model,
				}, nil
			}
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "done"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
			}, nil
		}
		slow := funcTool{
			def: llmclient.ToolDefinition{Name: "slow", Description: "slow", InputSchema: map[string]any{"type": "object"}},
			fn: func(ctx context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				<-ctx.Done()
				return agentloops.ToolOutput{}, ctx.Err()
			},
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			Name: "span-test", SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64),
			Tools: []agentloops.Tool{slow}, SpanStarter: ss,
			Budget: agentloops.Budget{MaxTurns: 3, ToolTimeout: agentloops.Duration(10 * time.Millisecond)},
		}, agentloops.RunRequest{RunID: "run-span-1", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopCompleted {
			t.Fatalf("expected StopCompleted, got %s (%v)", res.StopReason, res.Err)
		}
		var runs, turns, tools int
		for _, sp := range ss.spans {
			if !sp.ended {
				t.Fatalf("span %q was not ended", sp.name)
			}
			switch sp.name {
			case "agent.run":
				runs++
			case "agent.turn":
				turns++
			case "agent.tool":
				tools++
				if sp.endAttrs["outcome"] != "timeout" {
					t.Fatalf("expected timeout outcome, got %+v", sp.endAttrs)
				}
			}
		}
		if runs != 1 || turns != 2 || tools != 1 {
			t.Fatalf("unexpected span counts: run=%d turn=%d tool=%d", runs, turns, tools)
		}
	})

	t.Run("shared run skips agent.run and ends spans on fatal tool error", func(t *testing.T) {
		ss := &recordingSpanStarter{}
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "t1", Name: "boom", Input: map[string]any{}}}, FinishReason: llmclient.FinishReasonToolUse{}, ModelID: req.Model,
			}, nil
		}
		boom := funcTool{
			def: llmclient.ToolDefinition{Name: "boom", Description: "boom", InputSchema: map[string]any{"type": "object"}},
			fn: func(_ context.Context, _ json.RawMessage) (agentloops.ToolOutput, error) {
				return agentloops.ToolOutput{}, errors.New("fatal infra")
			},
		}
		sharedCtx := agentloops.WithSharedRun(context.Background(), agentloops.SharedRun{
			RunID: "run-span-2", Tracker: agentloops.NewBudgetTracker(agentloops.Budget{MaxTurns: 2}), SpanStarter: ss,
		})
		res := agentloops.RunLoop(sharedCtx, agentloops.LoopConfig{
			Name: "shared-span", SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64),
			Tools: []agentloops.Tool{boom}, Budget: agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "run-span-2", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopError {
			t.Fatalf("expected StopError, got %s", res.StopReason)
		}
		for _, sp := range ss.spans {
			if !sp.ended {
				t.Fatalf("span %q not ended on fatal tool error", sp.name)
			}
			if sp.name == "agent.run" {
				t.Fatal("shared RunLoop must not open a second agent.run span")
			}
		}
	})
}

func TestLoopContainerIDProviderToolAccessAndTypedToolOptions(t *testing.T) {
	t.Run("Anthropic CodeExecutionTool carries ContainerID across paused and follow-up turns", func(t *testing.T) {
		var seenContainers []string
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			got := ""
			for _, pt := range req.ProviderTools {
				if ce, ok := pt.(llmclient.CodeExecutionTool); ok && ce.Container != nil {
					got = *ce.Container
				}
			}
			seenContainers = append(seenContainers, got)
			switch callIdx {
			case 0:
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{
						llmclient.ProviderToolBlock{Provider: "anthropic", Data: map[string]any{"container": map[string]any{"id": "cnt-123"}}},
					},
					FinishReason: llmclient.FinishReasonPaused{}, ModelID: req.Model,
				}, nil
			case 1:
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "analysis complete"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
				}, nil
			default:
				t.Fatalf("unexpected call %d", callIdx)
				return nil, nil
			}
		}
		origPT := []llmclient.ProviderTool{llmclient.CodeExecutionTool{}}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			ProviderTools: origPT, Budget: agentloops.Budget{MaxTurns: 4},
		}, agentloops.RunRequest{RunID: "run-cnt", Prompt: agentloops.Prompt{Task: "run code"}})
		if res.StopReason != agentloops.StopCompleted || res.ContainerID != "cnt-123" {
			t.Fatalf("expected completed with ContainerID=cnt-123, got stop=%s cid=%q err=%v", res.StopReason, res.ContainerID, res.Err)
		}
		if len(seenContainers) != 2 || seenContainers[0] != "" || seenContainers[1] != "cnt-123" {
			t.Fatalf("expected container continuity [\"\", \"cnt-123\"], got %v", seenContainers)
		}
		if origPT[0].(llmclient.CodeExecutionTool).Container != nil {
			t.Fatal("cfg.ProviderTools must not be mutated")
		}
	})

	t.Run("Gemini CodeExecutionTool never receives Container", func(t *testing.T) {
		prov := newStubProvider("gem", llmclient.ProviderKindGemini)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			for _, pt := range req.ProviderTools {
				if ce, ok := pt.(llmclient.CodeExecutionTool); ok && ce.Container != nil {
					t.Fatalf("gemini must never receive Container, got %q", *ce.Container)
				}
			}
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content: []llmclient.ContentBlock{
						llmclient.ProviderToolBlock{Provider: "openai", Data: map[string]any{"container_id": "cnt-ignore"}},
					},
					FinishReason: llmclient.FinishReasonPaused{}, ModelID: req.Model,
				}, nil
			}
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "ok"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
			}, nil
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("gemini-2.5-pro", 64),
			ProviderTools: []llmclient.ProviderTool{llmclient.CodeExecutionTool{}}, Budget: agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "run-gem-cnt", Prompt: agentloops.Prompt{Task: "run"}})
		if res.StopReason != agentloops.StopCompleted {
			t.Fatalf("expected StopCompleted, got %s (%v)", res.StopReason, res.Err)
		}
	})

	t.Run("granular ProviderToolAccess allows ToolSearchTool with write tool and blocks non-RO on checker", func(t *testing.T) {
		if agentloops.ProviderToolAccess(llmclient.ToolSearchTool{}) != 0 {
			t.Fatal("ToolSearchTool should have 0 access")
		}
		if agentloops.ProviderToolAccess(llmclient.FileSearchTool{}) != agentloops.AccessUntrustedInput {
			t.Fatal("FileSearchTool should be AccessUntrustedInput")
		}
		if agentloops.ProviderToolAccess(llmclient.CodeExecutionTool{}) != agentloops.AccessExec {
			t.Fatal("CodeExecutionTool should be AccessExec")
		}
		if agentloops.ProviderToolAccess(llmclient.MCPTool{}).IsReadOnly() || agentloops.ProviderToolAccess(nil).IsReadOnly() {
			t.Fatal("MCPTool and nil provider tools must fail closed as non-read-only")
		}

		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "ok"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
			}, nil
		}
		writeTool := agentloops.NewTypedTool("write", "write", map[string]any{"type": "object"}, agentloops.AccessWrite,
			func(_ context.Context, _ struct{}) (string, error) { return "ok", nil },
			agentloops.WithStrict(false), agentloops.WithDeferLoading(true),
		)
		def := writeTool.Definition()
		if def.Strict == nil || *def.Strict || def.DeferLoading == nil || !*def.DeferLoading {
			t.Fatalf("unexpected WithStrict/WithDeferLoading definition: %+v", def)
		}
		// ToolSearchTool (0) + writeTool (AccessWrite) has no untrusted+egress -> allowed without AcceptUntrustedExec.
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Tools: []agentloops.Tool{writeTool}, ProviderTools: []llmclient.ProviderTool{llmclient.ToolSearchTool{}},
			Budget: agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "run-ts-write", Prompt: agentloops.Prompt{Task: "go"}})
		if res.StopReason != agentloops.StopCompleted {
			t.Fatalf("expected StopCompleted for ToolSearchTool + write tool, got %s (%v)", res.StopReason, res.Err)
		}

		// WebSearchTool (UntrustedInput|Egress) + CodeExecutionTool (Exec) requires AcceptUntrustedExec.
		resTri := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			ProviderTools: []llmclient.ProviderTool{llmclient.WebSearchTool{}, llmclient.CodeExecutionTool{}},
			Budget:        agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "run-pt-trifecta", Prompt: agentloops.Prompt{Task: "go"}})
		if resTri.StopReason != agentloops.StopError || resTri.Err == nil || !strings.Contains(resTri.Err.Error(), "AcceptUntrustedExec") {
			t.Fatalf("expected AcceptUntrustedExec error for WebSearchTool+CodeExecutionTool, got stop=%s err=%v", resTri.StopReason, resTri.Err)
		}

		// Checker refuses non-RO ProviderTool (WebSearchTool).
		sharedCtx := agentloops.WithSharedRun(context.Background(), agentloops.SharedRun{
			RunID: "run-chk-pt", Tracker: agentloops.NewBudgetTracker(agentloops.Budget{MaxTurns: 2}), IsChecker: true,
		})
		resChk := agentloops.RunLoop(sharedCtx, agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			ProviderTools: []llmclient.ProviderTool{llmclient.WebSearchTool{}}, Budget: agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "run-chk-pt", Prompt: agentloops.Prompt{Task: "verify"}})
		if resChk.StopReason != agentloops.StopError || resChk.Err == nil || !strings.Contains(resChk.Err.Error(), "non-read-only") {
			t.Fatalf("expected checker refusal of WebSearchTool, got stop=%s err=%v", resChk.StopReason, resChk.Err)
		}
	})
}

func TestLoopMultimodalPromptAndCaps(t *testing.T) {
	img := llmclient.ImageBlock{Source: llmclient.Base64Source{MediaType: "image/png", Data: strings.Repeat("A", 32)}}

	t.Run("Untrusted.Media attaches to user turn and counts against Usage.MediaBytes", func(t *testing.T) {
		var sawBlocks []llmclient.ContentBlock
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			sawBlocks = req.Messages[len(req.Messages)-1].Content
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "looks clean"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
			}, nil
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Budget: agentloops.Budget{MaxTurns: 2, MaxTotalMediaBytes: 64},
		}, agentloops.RunRequest{
			RunID: "run-mm-prompt",
			Prompt: agentloops.Prompt{
				Instructions: agentloops.TrustedString("Inspect screenshot."),
				Task:         "Check contrast.",
				Context:      []agentloops.Untrusted{{Source: "screenshot.png", Content: "rendered page", Media: []llmclient.MediaBlock{img}}},
			},
		})
		if res.StopReason != agentloops.StopCompleted || res.Usage.MediaBytes != 32 {
			t.Fatalf("expected StopCompleted with MediaBytes=32, got stop=%s bytes=%d err=%v", res.StopReason, res.Usage.MediaBytes, res.Err)
		}
		if len(sawBlocks) != 3 {
			t.Fatalf("expected task + framed untrusted text + image block in order, got %d blocks", len(sawBlocks))
		}
		if tb, ok := sawBlocks[1].(llmclient.TextBlock); !ok || !strings.Contains(tb.Text, "media_sha256=") {
			t.Fatalf("expected framed Untrusted block with media_sha256 at index 1, got %+v", sawBlocks[1])
		}
		if _, ok := sawBlocks[2].(llmclient.ImageBlock); !ok {
			t.Fatalf("expected ImageBlock immediately after its Untrusted frame at index 2, got %T", sawBlocks[2])
		}
	})

	t.Run("oversized prompt media fails closed before turn 0", func(t *testing.T) {
		prov := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("claude-sonnet-4-6", 64),
			Budget: agentloops.Budget{MaxTurns: 2, MaxTotalMediaBytes: 16},
		}, agentloops.RunRequest{
			RunID:  "run-mm-over",
			Prompt: agentloops.Prompt{Task: "Check.", Context: []agentloops.Untrusted{{Source: "big.png", Media: []llmclient.MediaBlock{img}}}},
		})
		if res.StopReason != agentloops.StopError || len(prov.recordedCalls()) != 0 {
			t.Fatalf("expected StopError before turn 0, got stop=%s calls=%d err=%v", res.StopReason, len(prov.recordedCalls()), res.Err)
		}
	})
}

type noChatProvider struct {
	llmclient.NoCalls
}

func (p *noChatProvider) Close() error                         { return nil }
func (p *noChatProvider) Name() string                         { return "system-one" }
func (p *noChatProvider) Kind() llmclient.ProviderKind         { return llmclient.ProviderKindSystemOne }
func (p *noChatProvider) AuthMode() llmclient.ProviderAuthMode { return llmclient.AuthModeAPIKey }
func (p *noChatProvider) ListModels(context.Context) ([]llmclient.ModelInfo, error) {
	return nil, nil
}

func TestLoopV040Contracts(t *testing.T) {
	t.Run("FinishReasonMalformedOutput fails closed and executes no tool calls", func(t *testing.T) {
		var toolRan bool
		tool := agentloops.NewTypedTool("ping", "ping", map[string]any{"type": "object"}, 0,
			func(context.Context, struct{}) (string, error) {
				toolRan = true
				return "pong", nil
			})
		prov := newStubProvider("gem", llmclient.ProviderKindGemini)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			return &llmclient.LlmResponse{
				Content: []llmclient.ContentBlock{
					llmclient.ToolUseBlock{ID: "call-1", Name: "ping", Input: map[string]any{}},
				},
				FinishReason: llmclient.FinishReasonMalformedOutput{},
				ModelID:      req.Model,
			}, nil
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector:   agentloops.StaticTurn("gemini-2.5-pro", 64),
			Tools:          []agentloops.Tool{tool},
			Budget:         agentloops.Budget{MaxTurns: 3},
		}, agentloops.RunRequest{RunID: "run-malformed", Prompt: agentloops.Prompt{Task: "ping"}})
		if res.StopReason != agentloops.StopError || res.Err == nil || !strings.Contains(res.Err.Error(), "malformed") {
			t.Fatalf("expected StopError on malformed output, got stop=%s err=%v", res.StopReason, res.Err)
		}
		if toolRan {
			t.Fatal("tool must never execute when provider returns FinishReasonMalformedOutput")
		}
	})

	t.Run("non-chat provider fails closed in Router and SingleProvider", func(t *testing.T) {
		pSys := mustProfile(t, llmclient.ProviderProfileParams{ID: "s1", Kind: llmclient.ProviderKindSystemOne})
		_, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
			Profiles: []*llmclient.ProviderProfile{pSys},
			Catalog: []llmclient.ModelSpec{{
				Provider:      "system_one",
				ID:            "decider-1",
				ContextWindow: 8192,
				MaxOutput:     1024,
				Capabilities:  llmclient.NewChatCapabilitySet(),
			}},
			Roles: map[string]agentloops.RoleConfig{"worker": {Target: "decider-1", MaxTokens: 64}},
		}, map[string]llmclient.Provider{"s1": &noChatProvider{}}, nil, "")
		if err == nil || !strings.Contains(err.Error(), "does not support chat") {
			t.Fatalf("expected Router startup refusal for non-chat provider, got err=%v", err)
		}

		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: &noChatProvider{},
			TurnSelector:   agentloops.StaticTurn("decider-1", 64),
			Budget:         agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "run-no-chat", Prompt: agentloops.Prompt{Task: "hi"}})
		if res.StopReason != agentloops.StopError || res.Err == nil || !strings.Contains(res.Err.Error(), "does not support chat") {
			t.Fatalf("expected SingleProvider refusal for non-chat provider, got stop=%s err=%v", res.StopReason, res.Err)
		}
	})

	t.Run("nil and partial TokenUsage counts do not panic and record turns cleanly", func(t *testing.T) {
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
		prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
			if callIdx == 0 {
				return &llmclient.LlmResponse{
					Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "ok"}},
					FinishReason: llmclient.FinishReasonEndTurn{},
					Usage:        nil,
					ModelID:      req.Model,
				}, nil
			}
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "ok"}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{OutputTokens: u64Ptr(7)},
				ModelID:      req.Model,
			}, nil
		}
		res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: prov,
			TurnSelector:   agentloops.StaticTurn("gpt-5", 64),
			Budget:         agentloops.Budget{MaxTurns: 2},
		}, agentloops.RunRequest{RunID: "run-nil-usage", Prompt: agentloops.Prompt{Task: "hi"}})
		if res.StopReason != agentloops.StopCompleted || res.Usage.Turns != 1 || res.Usage.TotalTokens() != 0 {
			t.Fatalf("unexpected nil-usage result: stop=%s usage=%+v err=%v", res.StopReason, res.Usage, res.Err)
		}

		// When a provider omits Usage across multiple turns, byte estimation remains
		// active so MaxTotalTokens still enforces a ceiling instead of running unbounded.
		noopTool := agentloops.NewTypedTool("echo", "echo", map[string]any{"type": "object"}, 0,
			func(context.Context, struct{}) (string, error) { return strings.Repeat("x", 400), nil })
		nilUsageProv := newStubProvider("compat", llmclient.ProviderKindOpenAI)
		nilUsageProv.handler = func(_ context.Context, req llmclient.LlmRequest, idx int) (*llmclient.LlmResponse, error) {
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "call-" + strings.Repeat("a", idx+1), Name: "echo", Input: map[string]any{}}},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        nil,
				ModelID:      req.Model,
			}, nil
		}
		resCap := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
			SingleProvider: nilUsageProv,
			TurnSelector:   agentloops.StaticTurn("gpt-5", 64),
			Tools:          []agentloops.Tool{noopTool},
			Budget:         agentloops.Budget{MaxTurns: 10, MaxTotalTokens: 120},
		}, agentloops.RunRequest{RunID: "run-nil-usage-cap", Prompt: agentloops.Prompt{Task: "loop"}})
		if resCap.StopReason != agentloops.StopMaxTokens {
			t.Fatalf("expected StopMaxTokens via byte estimate when Usage is nil, got stop=%s turns=%d err=%v", resCap.StopReason, resCap.Usage.Turns, resCap.Err)
		}
	})
}
