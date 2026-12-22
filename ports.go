package agentloops

import (
	"context"
	"encoding/json"

	llmclient "github.com/descoped/llm-client/go"
)

type Tool interface {
	Definition() llmclient.ToolDefinition
	Access() Access
	Execute(ctx context.Context, input json.RawMessage) (ToolOutput, error)
}

type Verifier interface {
	Name() string
	Verify(ctx context.Context, artifact Artifact, facts FactReader) (Verdict, error)
}

type StateReader interface {
	Load(ctx context.Context, key string) (Document, error)
}

// StateStore persists versioned documents with optimistic concurrency.
// Save with an empty doc.Version creates the key only if absent (returning ErrVersionConflict if it exists).
// Save with a non-empty doc.Version performs compare-and-swap against the stored version.
type StateStore interface {
	StateReader
	Save(ctx context.Context, doc Document) (string, error)
}

type FactReader interface {
	Query(ctx context.Context, q FactQuery) ([]Fact, error)
}

type FactStore interface {
	FactReader
	Append(ctx context.Context, facts ...Fact) error
}

type KillSwitch interface {
	Check(ctx context.Context) (KillStatus, error)
}

type TraceSink interface {
	Emit(ctx context.Context, event TraceEvent) error
	Close(ctx context.Context) error
}

// SpanStarter optionally opens context-propagating orchestration spans around run,
// revision, turn, tool, and verify boundaries so downstream LLM observers nest cleanly.
type SpanStarter interface {
	StartSpan(ctx context.Context, name string, attrs map[string]any) (context.Context, func(err error, attrs map[string]any))
}

type TurnSelector interface {
	SelectTurn(ctx context.Context, tc TurnContext) (TurnTarget, error)
}

type TurnSelectorFunc func(ctx context.Context, tc TurnContext) (TurnTarget, error)

func (f TurnSelectorFunc) SelectTurn(ctx context.Context, tc TurnContext) (TurnTarget, error) {
	return f(ctx, tc)
}

func StaticTurn(modelOrAlias string, maxTokens uint32) TurnSelector {
	return TurnSelectorFunc(func(_ context.Context, _ TurnContext) (TurnTarget, error) {
		return TurnTarget{ModelOrAlias: modelOrAlias, MaxTokens: maxTokens}, nil
	})
}

// ContextCompactor compacts conversation history into a new conversation boundary (no thinking blocks).
type ContextCompactor interface {
	Compact(ctx context.Context, messages []llmclient.Message, tc TurnContext) ([]llmclient.Message, error)
}

type ToolMiddleware func(ctx context.Context, input json.RawMessage, next func(context.Context, json.RawMessage) (ToolOutput, error)) (ToolOutput, error)

func WrapTool(t Tool, mw ToolMiddleware) Tool { return wrappedTool{inner: t, mw: mw} }

type wrappedTool struct {
	inner Tool
	mw    ToolMiddleware
}

func (w wrappedTool) Definition() llmclient.ToolDefinition { return w.inner.Definition() }
func (w wrappedTool) Access() Access                       { return w.inner.Access() }
func (w wrappedTool) Execute(ctx context.Context, input json.RawMessage) (ToolOutput, error) {
	return w.mw(ctx, input, w.inner.Execute)
}
