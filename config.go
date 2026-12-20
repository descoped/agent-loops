package agentloops

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	llmclient "github.com/descoped/llm-client/go"
)

type RouterConfig struct {
	Profiles               []*llmclient.ProviderProfile   `json:"profiles"`
	ProfileOptions         map[string]ProfileClientConfig `json:"profile_options,omitempty"`
	Catalog                []llmclient.ModelSpec          `json:"catalog"`
	Roles                  map[string]RoleConfig          `json:"roles"`
	RequireDistinctChecker *bool                          `json:"require_distinct_checker,omitempty"`
	MakerRole              string                         `json:"maker_role,omitempty"`
	CheckerRole            string                         `json:"checker_role,omitempty"`
	AuthoringRoles         []string                       `json:"authoring_roles,omitempty"`
}

type ProfileClientConfig struct {
	UnaryDeadline    Duration              `json:"unary_deadline,omitempty"`
	AwaitingResponse Duration              `json:"awaiting_response,omitempty"`
	StreamIdle       Duration              `json:"stream_idle,omitempty"`
	RetryPolicy      llmclient.RetryPolicy `json:"-"`
	Limiter          llmclient.Limiter     `json:"-"`
}

type RoleConfig struct {
	Target          string                    `json:"target"`
	Fallback        []string                  `json:"fallback,omitempty"`
	MaxTokens       uint32                    `json:"max_tokens,omitempty"`
	ReasoningEffort llmclient.ReasoningEffort `json:"reasoning_effort,omitempty"`
	RequireToolUse  bool                      `json:"require_tool_use,omitempty"`
	Stream          bool                      `json:"stream,omitempty"`
}

func (c RouterConfig) DistinctCheckerEnabled() bool {
	return c.RequireDistinctChecker == nil || *c.RequireDistinctChecker
}
func (c RouterConfig) EffectiveMakerRole() string {
	return cmp.Or(strings.TrimSpace(c.MakerRole), "maker")
}
func (c RouterConfig) EffectiveCheckerRole() string {
	return cmp.Or(strings.TrimSpace(c.CheckerRole), "checker")
}

type LoopData struct {
	Name         string       `json:"name"`
	Budget       Budget       `json:"budget"`
	TurnSchedule TurnSchedule `json:"turn_schedule"`
	StateKeys    []string     `json:"state_keys,omitempty"`
}

type TurnRule struct {
	MinTurn         *int                      `json:"min_turn,omitempty"`
	MaxTurn         *int                      `json:"max_turn,omitempty"`
	MinRevision     *int                      `json:"min_revision,omitempty"`
	Phase           TurnPhase                 `json:"phase,omitempty"`
	ModelOrAlias    string                    `json:"model_or_alias,omitempty"`
	MaxTokens       uint32                    `json:"max_tokens,omitempty"`
	ReasoningEffort llmclient.ReasoningEffort `json:"reasoning_effort,omitempty"`
	PromptCaching   *bool                     `json:"prompt_caching,omitempty"`
}

type TurnSchedule struct {
	DefaultRole      string                    `json:"default_role"`
	DefaultMaxTokens uint32                    `json:"default_max_tokens"`
	DefaultReasoning llmclient.ReasoningEffort `json:"default_reasoning,omitempty"`
	PromptCaching    bool                      `json:"prompt_caching,omitempty"`
	Rules            []TurnRule                `json:"rules,omitempty"`
}

func (s TurnSchedule) SelectTurn(_ context.Context, tc TurnContext) (TurnTarget, error) {
	if strings.TrimSpace(s.DefaultRole) == "" {
		return TurnTarget{}, errors.New("turn_schedule.default_role must not be empty")
	}
	t := TurnTarget{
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

func ParseRouterConfig(data []byte) (RouterConfig, error) {
	return DecodeRouterConfig(bytes.NewReader(data))
}

func DecodeRouterConfig(r io.Reader) (RouterConfig, error) {
	var cfg RouterConfig
	if err := decodeStrictJSON(r, &cfg); err != nil {
		return RouterConfig{}, err
	}
	if err := validateRouterConfig(cfg); err != nil {
		return RouterConfig{}, err
	}
	return cfg, nil
}

func ParseLoopData(data []byte) (LoopData, error) { return DecodeLoopData(bytes.NewReader(data)) }

func DecodeLoopData(r io.Reader) (LoopData, error) {
	var ld LoopData
	if err := decodeStrictJSON(r, &ld); err != nil {
		return LoopData{}, err
	}
	if err := validateBudget(ld.Budget); err != nil {
		return LoopData{}, err
	}
	if err := validateTurnSchedule(ld.TurnSchedule); err != nil {
		return LoopData{}, err
	}
	return ld, nil
}

func decodeStrictJSON(r io.Reader, dst any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("decode json: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("decode json trailing data: %w", cmp.Or(err, errors.New("unexpected trailing data")))
	}
	return nil
}

func validateRouterConfig(cfg RouterConfig) error {
	if len(cfg.Profiles) == 0 || len(cfg.Catalog) == 0 {
		return errors.New("router config requires profiles and catalog entries")
	}
	seen := make(map[string]struct{}, len(cfg.Profiles))
	for _, p := range cfg.Profiles {
		if p == nil {
			return errors.New("router config contains nil profile")
		}
		if _, dup := seen[p.ID()]; dup {
			return fmt.Errorf("duplicate profile id %q", p.ID())
		}
		seen[p.ID()] = struct{}{}
	}
	for id, po := range cfg.ProfileOptions {
		if _, ok := seen[id]; !ok {
			return fmt.Errorf("profile_options references unknown profile id %q", id)
		}
		if po.UnaryDeadline < 0 || po.AwaitingResponse < 0 || po.StreamIdle < 0 {
			return fmt.Errorf("profile_options %q durations must not be negative", id)
		}
	}
	for name, role := range cfg.Roles {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(role.Target) == "" {
			return fmt.Errorf("role %q must have non-empty name and target", name)
		}
		if role.ReasoningEffort != "" && !role.ReasoningEffort.IsValid() {
			return fmt.Errorf("role %q has invalid reasoning_effort %q", name, role.ReasoningEffort)
		}
		for i, fb := range role.Fallback {
			if strings.TrimSpace(fb) == "" {
				return fmt.Errorf("role %q fallback[%d] must not be empty", name, i)
			}
		}
	}
	return nil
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
		if r.MinTurn != nil && r.MaxTurn != nil && *r.MinTurn > *r.MaxTurn {
			return fmt.Errorf("turn_schedule.rules[%d] min_turn exceeds max_turn", i)
		}
	}
	return nil
}

func validateBudget(b Budget) error {
	if b.MaxTurns < 0 || b.MaxToolCalls < 0 || b.MaxToolOutputBytes < 0 || b.MaxRevisions < 0 ||
		b.CheckerReserve.Turns < 0 || b.MaxWallClock < 0 || b.ToolTimeout < 0 || b.KillSwitchPoll < 0 {
		return errors.New("budget limits must not be negative")
	}
	if b.MaxTurns > 0 && b.CheckerReserve.Turns >= b.MaxTurns {
		return errors.New("checker_reserve.turns must be less than max_turns")
	}
	if b.MaxTotalTokens > 0 && b.CheckerReserve.Tokens >= b.MaxTotalTokens {
		return errors.New("checker_reserve.tokens must be less than max_total_tokens")
	}
	return nil
}
