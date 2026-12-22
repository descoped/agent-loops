package agentloops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	llmclient "github.com/descoped/llm-client/go"
)

type ToolDomainError struct{ Msg string }

func (e ToolDomainError) Error() string { return e.Msg }
func DomainError(msg string) error      { return ToolDomainError{Msg: msg} }

// ToolOption customizes the llmclient.ToolDefinition built by NewTypedTool.
type ToolOption func(*llmclient.ToolDefinition)

// WithStrict explicitly sets ToolDefinition.Strict (true or false).
func WithStrict(strict bool) ToolOption {
	return func(d *llmclient.ToolDefinition) {
		v := strict
		d.Strict = &v
	}
}

// WithDeferLoading sets ToolDefinition.DeferLoading for use with llmclient.ToolSearchTool.
func WithDeferLoading(deferLoading bool) ToolOption {
	return func(d *llmclient.ToolDefinition) {
		v := deferLoading
		d.DeferLoading = &v
	}
}

// NewTypedTool wraps a typed Go handler with explicit JSON Schema and strict JSON decoding.
func NewTypedTool[In, Out any](name, description string, inputSchema map[string]any, access Access, fn func(ctx context.Context, in In) (Out, error), opts ...ToolOption) Tool {
	def := llmclient.ToolDefinition{Name: name, Description: description, InputSchema: inputSchema}
	for _, opt := range opts {
		if opt != nil {
			opt(&def)
		}
	}
	return &typedTool[In, Out]{def: def, access: access, fn: fn}
}

type typedTool[In, Out any] struct {
	def    llmclient.ToolDefinition
	access Access
	fn     func(ctx context.Context, in In) (Out, error)
}

func (t *typedTool[In, Out]) Definition() llmclient.ToolDefinition { return t.def }
func (t *typedTool[In, Out]) Access() Access                       { return t.access }

func (t *typedTool[In, Out]) Execute(ctx context.Context, raw json.RawMessage) (ToolOutput, error) {
	var in In
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if err := decodeStrictJSON(bytes.NewReader(raw), &in); err != nil {
		return ToolOutput{Content: fmt.Sprintf("invalid arguments for %q: %v", t.def.Name, err), IsError: true}, nil
	}
	out, err := t.fn(ctx, in)
	if err != nil {
		if domErr, ok := errors.AsType[ToolDomainError](err); ok {
			return ToolOutput{Content: domErr.Msg, IsError: true}, nil
		}
		return ToolOutput{}, err
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return ToolOutput{}, fmt.Errorf("encode output for %q: %w", t.def.Name, err)
	}
	return ToolOutput{Content: string(encoded)}, nil
}
