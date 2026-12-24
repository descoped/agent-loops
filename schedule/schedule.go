// Package schedule provides declarative JSON turn-selection schedules and loop
// configuration decoding on top of agentloops.TurnSelector and agentloops.Budget.
package schedule

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

// LoopData holds declarative loop metadata, budget, and turn schedule decoded from JSON.
type LoopData struct {
	Name         string            `json:"name"`
	Budget       agentloops.Budget `json:"budget"`
	TurnSchedule TurnSchedule      `json:"turn_schedule"`
	StateKeys    []string          `json:"state_keys,omitempty"`
}

// TurnRule overrides TurnSchedule defaults when turn index, revision, and phase match.
type TurnRule struct {
	MinTurn         *int                      `json:"min_turn,omitempty"`
	MaxTurn         *int                      `json:"max_turn,omitempty"`
	MinRevision     *int                      `json:"min_revision,omitempty"`
	Phase           agentloops.TurnPhase      `json:"phase,omitempty"`
	ModelOrAlias    string                    `json:"model_or_alias,omitempty"`
	MaxTokens       uint32                    `json:"max_tokens,omitempty"`
	ReasoningEffort llmclient.ReasoningEffort `json:"reasoning_effort,omitempty"`
	PromptCaching   *bool                     `json:"prompt_caching,omitempty"`
}

// TurnSchedule implements agentloops.TurnSelector using a default role plus ordered rules.
type TurnSchedule struct {
	DefaultRole      string                    `json:"default_role"`
	DefaultMaxTokens uint32                    `json:"default_max_tokens"`
	DefaultReasoning llmclient.ReasoningEffort `json:"default_reasoning,omitempty"`
	PromptCaching    bool                      `json:"prompt_caching,omitempty"`
	Rules            []TurnRule                `json:"rules,omitempty"`
}

var _ agentloops.TurnSelector = TurnSchedule{}

// SelectTurn evaluates default settings and matching rules in order for tc.
func (s TurnSchedule) SelectTurn(_ context.Context, tc agentloops.TurnContext) (agentloops.TurnTarget, error) {
	if strings.TrimSpace(s.DefaultRole) == "" {
		return agentloops.TurnTarget{}, errors.New("turn_schedule.default_role must not be empty")
	}
	t := agentloops.TurnTarget{
		ModelOrAlias:    s.DefaultRole,
		MaxTokens:       s.DefaultMaxTokens,
		ReasoningEffort: s.DefaultReasoning,
		PromptCaching:   s.PromptCaching,
	}
	for _, r := range s.Rules {
		if (r.MinTurn != nil && tc.TurnIndex < *r.MinTurn) ||
			(r.MaxTurn != nil && tc.TurnIndex > *r.MaxTurn) ||
			(r.MinRevision != nil && tc.Revision < *r.MinRevision) ||
			(r.Phase != "" && tc.Phase != r.Phase) {
			continue
		}
		t.ModelOrAlias = cmp.Or(r.ModelOrAlias, t.ModelOrAlias)
		t.MaxTokens = cmp.Or(r.MaxTokens, t.MaxTokens)
		t.ReasoningEffort = cmp.Or(r.ReasoningEffort, t.ReasoningEffort)
		if r.PromptCaching != nil {
			t.PromptCaching = *r.PromptCaching
		}
	}
	return t, nil
}

// ParseLoopData strictly decodes and validates LoopData from JSON bytes.
func ParseLoopData(data []byte) (LoopData, error) {
	return DecodeLoopData(bytes.NewReader(data))
}

// DecodeLoopData strictly decodes and validates LoopData from r.
// Strict decoding rules (DisallowUnknownFields + rejecting trailing tokens) match
// root decodeStrictJSON.
func DecodeLoopData(r io.Reader) (LoopData, error) {
	var ld LoopData
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ld); err != nil {
		return LoopData{}, fmt.Errorf("decode json: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return LoopData{}, fmt.Errorf("decode json trailing data: %w", cmp.Or(err, errors.New("unexpected trailing data")))
	}
	if err := ld.Budget.Validate(); err != nil {
		return LoopData{}, err
	}
	if err := validateTurnSchedule(ld.TurnSchedule); err != nil {
		return LoopData{}, err
	}
	return ld, nil
}

func validateTurnSchedule(s TurnSchedule) error {
	if strings.TrimSpace(s.DefaultRole) == "" {
		return errors.New("turn_schedule.default_role must not be empty")
	}
	if s.DefaultReasoning != "" && !s.DefaultReasoning.IsValid() {
		return fmt.Errorf("turn_schedule.default_reasoning %q is invalid", s.DefaultReasoning)
	}
	for i, r := range s.Rules {
		if r.ReasoningEffort != "" && !r.ReasoningEffort.IsValid() {
			return fmt.Errorf("turn_schedule.rules[%d] has invalid reasoning_effort %q", i, r.ReasoningEffort)
		}
		switch r.Phase {
		case "", agentloops.TurnPhaseInitial, agentloops.TurnPhaseToolFollowup, agentloops.TurnPhaseFinalize,
			agentloops.TurnPhaseRevision, agentloops.TurnPhaseChecker:
		default:
			return fmt.Errorf("turn_schedule.rules[%d] has unknown phase %q", i, r.Phase)
		}
		if r.MinTurn != nil && r.MaxTurn != nil && *r.MinTurn > *r.MaxTurn {
			return fmt.Errorf("turn_schedule.rules[%d] min_turn exceeds max_turn", i)
		}
	}
	return nil
}
