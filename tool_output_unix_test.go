//go:build unix

package agentloops_test

import (
	"context"
	"strings"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/tools/workspace"
	llmclient "github.com/descoped/llm-client/go"
)

// With the default limits, the model receives the error at the end of a build log that is longer than both the limit
// of run_command and the lower limit of RunLoop.
func TestLongCommandOutputKeepsItsTailInTheLoop(t *testing.T) {
	ws, err := workspace.NewReadWrite(t.TempDir(), false, workspace.WithAllowedCommands("awk"))
	if err != nil {
		t.Fatalf("NewReadWrite: %v", err)
	}
	defer func() { _ = ws.Close() }()

	prov := newStubProvider("oai", llmclient.ProviderKindOpenAI)
	prov.handler = func(_ context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error) {
		if callIdx > 0 {
			return &llmclient.LlmResponse{
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "read"}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				ModelID:      req.Model,
			}, nil
		}
		return &llmclient.LlmResponse{
			Content: []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "u1", Name: "run_command", Input: map[string]any{
				"command": "awk",
				"args":    []any{`BEGIN { print "BUILD START"; for (i = 0; i < 20000; i++) print "compiling"; print "ERROR: Foo.java:12"; exit 1 }`},
			}}},
			FinishReason: llmclient.FinishReasonToolUse{},
			ModelID:      req.Model,
		}, nil
	}

	res := agentloops.RunLoop(context.Background(), agentloops.LoopConfig{
		SingleProvider: prov,
		TurnSelector:   agentloops.StaticTurn("m1", 128),
		Tools:          ws.Tools(),
		Budget:         agentloops.Budget{MaxTurns: 3},
	}, agentloops.RunRequest{RunID: "run-long-log", Prompt: agentloops.Prompt{Task: "build"}})
	if res.StopReason != agentloops.StopCompleted {
		t.Fatalf("stop = %s, err = %v", res.StopReason, res.Err)
	}

	messages := prov.recordedCalls()[1].Messages
	block := messages[len(messages)-1].Content[0].(llmclient.ToolResultBlock)
	if block.IsError || len(block.Output) > agentloops.DefaultMaxToolOutputBytes {
		t.Fatalf("unexpected tool result: error = %v, %d bytes", block.IsError, len(block.Output))
	}
	for _, want := range []string{`"exit_code":1`, "BUILD START", "ERROR: Foo.java:12", `"stdout_bytes":200031`} {
		if !strings.Contains(block.Output, want) {
			t.Fatalf("the model does not receive %q; end of the result: %q", want, block.Output[len(block.Output)-200:])
		}
	}
}
