package agentloops_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

func textResponse(text string, usage *llmclient.TokenUsage) llmclient.LlmResponse {
	return llmclient.LlmResponse{
		ModelID: "m1", FinishReason: llmclient.FinishReasonEndTurn{}, Usage: usage,
		Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: text}},
	}
}

func TestCheckerLoopRefusesNonReadOnlyTools(t *testing.T) {
	for name, access := range map[string]agentloops.Access{
		"write": agentloops.AccessWrite, "exec": agentloops.AccessExec, "egress": agentloops.AccessEgress,
	} {
		prov := newStubProvider("oai", llmclient.ProviderKindOpenAI, llmclient.CapabilityToolUse)
		ctx := agentloops.WithSharedRun(context.Background(), agentloops.SharedRun{
			RunID: "r", Tracker: agentloops.NewBudgetTracker(agentloops.Budget{MaxTurns: 2}), IsChecker: true,
		})
		res := agentloops.RunLoop(ctx, agentloops.LoopConfig{
			SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Budget: agentloops.Budget{MaxTurns: 2},
			Tools: []agentloops.Tool{funcTool{def: llmclient.ToolDefinition{Name: name}, access: access}},
		}, agentloops.RunRequest{RunID: "r", Prompt: agentloops.Prompt{Task: "verify"}})
		if res.StopReason != agentloops.StopError || res.Err == nil || !strings.Contains(res.Err.Error(), "non-read-only") {
			t.Errorf("%s: stop=%s err=%v, want a refusal", name, res.StopReason, res.Err)
		}
		if n := len(prov.recordedCalls()); n != 0 {
			t.Errorf("%s: %d model calls before the refusal", name, n)
		}
	}
}

func TestContextEndDuringKillSwitchCheckKeepsItsStopReason(t *testing.T) {
	blocked := funcKillSwitch(func(ctx context.Context) (agentloops.KillStatus, error) {
		<-ctx.Done()
		return agentloops.KillStatus{}, ctx.Err()
	})
	run := func(ctx context.Context, wall time.Duration) agentloops.RunResult {
		return agentloops.RunLoop(ctx, agentloops.LoopConfig{
			SingleProvider: newStubProvider("oai", llmclient.ProviderKindOpenAI), TurnSelector: agentloops.StaticTurn("m1", 64),
			KillSwitch: blocked,
			Budget:     agentloops.Budget{MaxTurns: 2, MaxWallClock: agentloops.Duration(wall), KillSwitchPoll: agentloops.Duration(time.Hour)},
		}, agentloops.RunRequest{RunID: "r", Prompt: agentloops.Prompt{Task: "go"}})
	}
	if res := run(context.Background(), 20*time.Millisecond); res.StopReason != agentloops.StopTimeout {
		t.Errorf("wall clock: stop=%s err=%v, want timeout", res.StopReason, res.Err)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	time.AfterFunc(20*time.Millisecond, func() { cancel(agentloops.ErrInterrupted) })
	if res := run(ctx, time.Hour); res.StopReason != agentloops.StopInterrupted {
		t.Errorf("interrupt: stop=%s err=%v, want interrupted", res.StopReason, res.Err)
	}
}

func TestStartGuardKeepsTheKillReason(t *testing.T) {
	ks := &toggleKillSwitch{reason: "maintenance"}
	ks.halted.Store(true)
	ctx, _, stop := agentloops.StartGuard(context.Background(), agentloops.Budget{KillSwitchPoll: agentloops.Duration(time.Millisecond)}, ks)
	defer stop()
	<-ctx.Done()
	if cause := context.Cause(ctx); !errors.Is(cause, agentloops.ErrKilled) || !strings.Contains(cause.Error(), "maintenance") {
		t.Fatalf("cause = %v, want ErrKilled with the reason", cause)
	}
}

func TestArtifactWithMalformedFieldsFails(t *testing.T) {
	usage := &llmclient.TokenUsage{InputTokens: u64Ptr(5), OutputTokens: u64Ptr(5)}
	prov := &queueProvider{
		kind: llmclient.ProviderKindOpenAI, caps: llmclient.NewChatCapabilitySet(llmclient.CapabilityStructuredOutputs),
		resps: []llmclient.LlmResponse{textResponse("draft", usage), textResponse(`{"content":"x","citations":[1]}`, usage)},
	}
	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 64), Budget: agentloops.Budget{MaxTurns: 3},
		ArtifactSchema: testArtifactSchema(),
	}, agentloops.RunRequest{RunID: "r", Prompt: agentloops.Prompt{Task: "go"}})
	if res.StopReason != agentloops.StopError || res.Err == nil || !strings.Contains(res.Err.Error(), "decode artifact") {
		t.Fatalf("stop=%s err=%v, want a decode error", res.StopReason, res.Err)
	}
}

func TestRouterFromProvidersRefusesProfileOptions(t *testing.T) {
	cfg := agentloops.RouterConfig{
		Profiles:       []*llmclient.ProviderProfile{mustProfile(t, llmclient.ProviderProfileParams{ID: "p1", Kind: llmclient.ProviderKindOpenAI})},
		ProfileOptions: map[string]agentloops.ProfileClientConfig{"p1": {UnaryDeadline: agentloops.Duration(time.Second)}},
		Catalog:        []llmclient.ModelSpec{{Provider: "openai", ID: "m1", ContextWindow: 32000, MaxOutput: 4096}},
		Roles:          map[string]agentloops.RoleConfig{"worker": {Target: "m1"}},
	}
	provs := map[string]llmclient.Provider{"p1": newStubProvider("p1", llmclient.ProviderKindOpenAI)}
	if _, err := agentloops.NewRouterFromProviders(cfg, provs, nil, ""); err == nil || !strings.Contains(err.Error(), "ProfileOptions") {
		t.Fatalf("err = %v, want a refusal of ProfileOptions", err)
	}
	cfg.ProfileOptions = nil
	if _, err := agentloops.NewRouterFromProviders(cfg, provs, nil, ""); err != nil {
		t.Fatalf("without ProfileOptions: %v", err)
	}
}

// A turn without usage must stay in the input estimate of the next turn: only that turn's messages were never counted.
func TestTurnWithoutUsageStaysInTheInputEstimate(t *testing.T) {
	call := func(id string, usage *llmclient.TokenUsage) llmclient.LlmResponse {
		return llmclient.LlmResponse{
			ModelID: "m1", FinishReason: llmclient.FinishReasonToolUse{}, Usage: usage,
			Content: []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: id, Name: "look", Input: map[string]any{}}},
		}
	}
	prov := &queueProvider{
		kind: llmclient.ProviderKindOpenAI, caps: llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse),
		resps: []llmclient.LlmResponse{
			call("a", &llmclient.TokenUsage{InputTokens: u64Ptr(3000), OutputTokens: u64Ptr(10)}), call("b", nil), textResponse("done", nil),
		},
	}
	look := funcTool{def: llmclient.ToolDefinition{Name: "look"}, fn: func(context.Context, json.RawMessage) (agentloops.ToolOutput, error) {
		return agentloops.ToolOutput{Content: "ok"}, nil
	}}
	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		SingleProvider: prov, TurnSelector: agentloops.StaticTurn("m1", 4000), Tools: []agentloops.Tool{look},
		Budget: agentloops.Budget{MaxTurns: 4, MaxTotalTokens: 8000},
	}, agentloops.RunRequest{RunID: "r", Prompt: agentloops.Prompt{Task: "go"}})
	if res.StopReason != agentloops.StopCompleted || len(prov.reqs) != 3 {
		t.Fatalf("stop=%s err=%v requests=%d", res.StopReason, res.Err, len(prov.reqs))
	}
	// 8000 - 3010 spent - at least 3010 of input leaves less than 1980 for output.
	if got := prov.reqs[2].MaxTokens; got > 1980 {
		t.Fatalf("max_tokens after a turn without usage = %d, want at most 1980", got)
	}
}

func TestFormatUntrustedKeepsTheFrameWhenLoweringChangesLength(t *testing.T) {
	kelvin := "\u212a" // three bytes, one byte in lower case
	for _, content := range []string{
		strings.Repeat(kelvin, 4) + "</untrusted>x",
		strings.Repeat(kelvin, 4) + "</UNTRUSTED>x",
		strings.Repeat(kelvin, 20) + "<b>",
		strings.Repeat("\u0130", 8) + "</untrusted>x",
	} {
		out := agentloops.FormatUntrusted(agentloops.Untrusted{Source: "s", Content: content})
		if n := strings.Count(strings.ToLower(out), "</untrusted"); n != 1 {
			t.Errorf("%q: %d closing tags, want 1", content, n)
		}
	}
}

func TestFormatUntrustedKeepsTheFrameWithATagInTheSource(t *testing.T) {
	out := agentloops.FormatUntrusted(agentloops.Untrusted{Source: "https://example.com/?q=></untrusted>x", Content: "x"})
	if n := strings.Count(out, "</untrusted"); n != 1 {
		t.Errorf("%d closing tags, want 1:\n%s", n, out)
	}
}
