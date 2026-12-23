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
	// Observer attaches an optional external llmclient.LlmObserver (for example, llmclient/otel/go)
	// invoked synchronously with the caller's context alongside any TraceSink.
	Observer llmclient.LlmObserver `json:"-"`
	// TraceContext optionally supplies W3C traceparent/tracestate headers on each outgoing LLM HTTP attempt.
	TraceContext func(ctx context.Context) *llmclient.TraceContext `json:"-"`
}

type ProfileClientConfig struct {
	UnaryDeadline    Duration                  `json:"unary_deadline,omitempty"`
	AwaitingResponse Duration                  `json:"awaiting_response,omitempty"`
	StreamIdle       Duration                  `json:"stream_idle,omitempty"`
	RetryPolicy      llmclient.RetryPolicy     `json:"-"`
	Limiter          llmclient.Limiter         `json:"-"`
	TrustAnchorsPEM  *string                   `json:"-"`
	ClientIdentity   *llmclient.ClientIdentity `json:"-"` // read once during NewRouter; caller remains responsible for Close()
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

// Validate checks that all budget limits and checker reserves are coherent.
func (b Budget) Validate() error {
	if b.MaxTurns < 0 || b.MaxToolCalls < 0 || b.MaxToolOutputBytes < 0 || b.MaxToolMediaBytes < 0 ||
		b.MaxTotalMediaBytes < 0 || b.MaxMediaBlocksPerTurn < 0 || b.MaxRevisions < 0 ||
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
