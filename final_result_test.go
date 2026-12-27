package agentloops_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

func toolUseResponse(calls ...llmclient.ContentBlock) *llmclient.LlmResponse {
	return &llmclient.LlmResponse{
		Content:      calls,
		FinishReason: llmclient.FinishReasonToolUse{},
		Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)},
	}
}

func outputTool(name string, runs *int, out agentloops.ToolOutput, err error) agentloops.Tool {
	return funcTool{
		def: llmclient.ToolDefinition{Name: name, InputSchema: map[string]any{"type": "object"}},
		fn: func(context.Context, json.RawMessage) (agentloops.ToolOutput, error) {
			*runs++
			return out, err
		},
	}
}

func finalLoopConfig(prov llmclient.Provider, tools ...agentloops.Tool) agentloops.LoopConfig {
	return agentloops.LoopConfig{
		Name:           "final",
		SingleProvider: prov,
		TurnSelector:   agentloops.StaticTurn("model", 256),
		Tools:          tools,
		Budget:         agentloops.Budget{MaxTurns: 5},
	}
}

var finalRequest = agentloops.RunRequest{RunID: "final", Prompt: agentloops.Prompt{Task: "Hand in the result."}}

// Every case answers the first model call with a call to "submit" and to "other", and ends the turn in the second one.
func TestLoopFinalToolResult(t *testing.T) {
	long := strings.Repeat("x", 2000)
	tests := []struct {
		name       string
		submit     agentloops.ToolOutput
		other      agentloops.ToolOutput
		otherErr   error
		schema     *agentloops.ArtifactSchema
		checker    bool
		maxCalls   int
		wantCalls  int
		wantOther  int
		wantStop   agentloops.StopReason
		wantResult agentloops.Artifact
	}{
		{
			name:   "ends the run after all tools of the turn",
			submit: agentloops.ToolOutput{Content: "accepted", Final: true}, other: agentloops.ToolOutput{Content: "noted"},
			wantCalls: 1, wantOther: 1, wantStop: agentloops.StopCompleted,
			wantResult: agentloops.Artifact{Format: "text", Content: "accepted"},
		},
		{
			name:   "an error of another tool does not keep the run going",
			submit: agentloops.ToolOutput{Content: "accepted", Final: true}, other: agentloops.ToolOutput{Content: "no", IsError: true},
			wantCalls: 1, wantOther: 1, wantStop: agentloops.StopCompleted,
			wantResult: agentloops.Artifact{Format: "text", Content: "accepted"},
		},
		{
			name:   "the last final result of a turn is the artifact",
			submit: agentloops.ToolOutput{Content: "first", Final: true}, other: agentloops.ToolOutput{Content: "second", Final: true},
			wantCalls: 1, wantOther: 1, wantStop: agentloops.StopCompleted,
			wantResult: agentloops.Artifact{Format: "text", Content: "second"},
		},
		{
			name:   "the artifact is not truncated",
			submit: agentloops.ToolOutput{Content: long, Final: true}, other: agentloops.ToolOutput{Content: "noted"},
			wantCalls: 1, wantOther: 1, wantStop: agentloops.StopCompleted,
			wantResult: agentloops.Artifact{Format: "text", Content: long},
		},
		{
			name:   "an error result is never final",
			submit: agentloops.ToolOutput{Content: "refused", IsError: true, Final: true}, other: agentloops.ToolOutput{Content: "noted"},
			wantCalls: 2, wantOther: 1, wantStop: agentloops.StopCompleted,
			wantResult: agentloops.Artifact{Format: "text", Content: "model text"},
		},
		{
			name: "rejected media makes the result an error",
			submit: agentloops.ToolOutput{Content: "accepted", Final: true, Media: []llmclient.MediaBlock{
				llmclient.ImageBlock{Source: llmclient.Base64Source{MediaType: "image/png", Data: strings.Repeat("A", 4096)}},
			}},
			other:     agentloops.ToolOutput{Content: "noted"},
			wantCalls: 2, wantOther: 1, wantStop: agentloops.StopCompleted,
			wantResult: agentloops.Artifact{Format: "text", Content: "model text"},
		},
		{
			name:   "a fatal error of another tool ends the run",
			submit: agentloops.ToolOutput{Content: "accepted", Final: true}, otherErr: errors.New("disk failure"),
			wantCalls: 1, wantOther: 1, wantStop: agentloops.StopError,
		},
		{
			name:   "the tool call limit holds for the other tools",
			submit: agentloops.ToolOutput{Content: "accepted", Final: true}, maxCalls: 1,
			wantCalls: 1, wantOther: 0, wantStop: agentloops.StopMaxTurns,
		},
		{
			name:   "a schema decodes the result without a finalize turn",
			submit: agentloops.ToolOutput{Content: `{"content":"# Report"}`, Final: true}, other: agentloops.ToolOutput{Content: "noted"},
			schema:    testArtifactSchema(),
			wantCalls: 1, wantOther: 1, wantStop: agentloops.StopCompleted,
			wantResult: agentloops.Artifact{Format: "markdown", Content: "# Report"},
		},
		{
			name:   "a schema refuses a result that is not JSON",
			submit: agentloops.ToolOutput{Content: "accepted", Final: true}, other: agentloops.ToolOutput{Content: "noted"},
			schema:    testArtifactSchema(),
			wantCalls: 1, wantOther: 1, wantStop: agentloops.StopError,
		},
		{
			name:   "ignored in a checker run",
			submit: agentloops.ToolOutput{Content: "accepted", Final: true}, other: agentloops.ToolOutput{Content: "noted"},
			checker:   true,
			wantCalls: 2, wantOther: 1, wantStop: agentloops.StopCompleted,
			wantResult: agentloops.Artifact{Format: "text", Content: "model text"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
			prov.handler = func(_ context.Context, _ llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
				if callIdx == 0 {
					return toolUseResponse(llmclient.ToolUseBlock{ID: "1", Name: "submit"}, llmclient.ToolUseBlock{ID: "2", Name: "other"}), nil
				}
				return &llmclient.LlmResponse{Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "model text"}}, FinishReason: llmclient.FinishReasonEndTurn{}}, nil
			}
			var submits, others int
			cfg := finalLoopConfig(prov, outputTool("submit", &submits, tc.submit, nil), outputTool("other", &others, tc.other, tc.otherErr))
			cfg.ArtifactSchema = tc.schema
			cfg.Budget.MaxToolCalls = tc.maxCalls
			cfg.Budget.MaxToolOutputBytes = 1024
			cfg.Budget.MaxToolMediaBytes = 1024
			ctx := context.Background()
			if tc.checker {
				ctx = agentloops.WithSharedRun(ctx, agentloops.SharedRun{RunID: "final", IsChecker: true})
			}

			res := agentloops.RunLoop(ctx, cfg, finalRequest)

			if res.StopReason != tc.wantStop || (res.Err != nil) != (tc.wantStop != agentloops.StopCompleted) {
				t.Fatalf("stop = %s, err = %v, want %s", res.StopReason, res.Err, tc.wantStop)
			}
			if len(prov.calls) != tc.wantCalls || submits != 1 || others != tc.wantOther {
				t.Fatalf("model calls = %d, submit = %d, other = %d, want %d, 1, %d", len(prov.calls), submits, others, tc.wantCalls, tc.wantOther)
			}
			if res.Artifact.Format != tc.wantResult.Format || res.Artifact.Content != tc.wantResult.Content {
				t.Fatalf("artifact = %+v, want %+v", res.Artifact, tc.wantResult)
			}
			if tc.wantStop == agentloops.StopCompleted && tc.wantCalls == 1 {
				if last := res.Messages[len(res.Messages)-1]; last.Role != llmclient.RoleUser || len(last.Content) != 2 {
					t.Fatalf("last message = %+v, want both tool results", last)
				}
			}
		})
	}
}

// A typed tool becomes final through WrapTool. A refusal goes back to the model, which corrects its call.
func TestLoopFinalTypedToolCorrectedAfterRefusal(t *testing.T) {
	type gate struct {
		Reason string `json:"reason"`
	}
	submit := agentloops.WrapTool(
		agentloops.NewTypedTool("submit", "Hand in the gate.", map[string]any{"type": "object"}, 0,
			func(_ context.Context, in gate) (gate, error) {
				if in.Reason == "" {
					return gate{}, agentloops.DomainError("reason is required")
				}
				return in, nil
			}),
		func(ctx context.Context, input json.RawMessage, next func(context.Context, json.RawMessage) (agentloops.ToolOutput, error)) (agentloops.ToolOutput, error) {
			out, err := next(ctx, input)
			out.Final = true
			return out, err
		})
	prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
	prov.handler = func(_ context.Context, _ llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
		input := []map[string]any{{"reason": ""}, {"reason": "tests fail"}}[callIdx]
		return toolUseResponse(llmclient.ToolUseBlock{ID: "1", Name: "submit", Input: input}), nil
	}

	res := agentloops.RunLoop(context.Background(), finalLoopConfig(prov, submit), finalRequest)

	if res.StopReason != agentloops.StopCompleted || res.Err != nil || len(prov.calls) != 2 {
		t.Fatalf("stop = %s, err = %v, model calls = %d, want completed after 2", res.StopReason, res.Err, len(prov.calls))
	}
	if res.Artifact.Content != `{"reason":"tests fail"}` {
		t.Fatalf("artifact = %q", res.Artifact.Content)
	}
}

// RunVerified verifies the final result like any other artifact, and a failed verdict starts a revision.
func TestRunVerifiedVerifiesFinalToolResult(t *testing.T) {
	var submits int
	prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
	prov.handler = func(context.Context, llmclient.LlmRequest, int) (*llmclient.LlmResponse, error) {
		return toolUseResponse(llmclient.ToolUseBlock{ID: "1", Name: "submit"}), nil
	}
	maker := finalLoopConfig(prov, outputTool("submit", &submits, agentloops.ToolOutput{Content: "accepted", Final: true}, nil))
	maker.Budget.MaxRevisions = 1
	var seen []string
	verifier := stubVerifier{name: "second-time", fn: func(_ context.Context, art agentloops.Artifact, _ agentloops.FactReader) (agentloops.Verdict, error) {
		seen = append(seen, art.Content)
		return agentloops.Verdict{Passed: len(seen) == 2}, nil
	}}

	res := agentloops.RunVerified(context.Background(), agentloops.VerifiedConfig{Maker: maker, Verifiers: []agentloops.Verifier{verifier}}, finalRequest)

	if res.StopReason != agentloops.StopCompleted || res.Err != nil || res.Usage.Revisions != 1 || submits != 2 {
		t.Fatalf("stop = %s, err = %v, revisions = %d, submits = %d", res.StopReason, res.Err, res.Usage.Revisions, submits)
	}
	if strings.Join(seen, ",") != "accepted,accepted" {
		t.Fatalf("verifier saw %q", seen)
	}
}
