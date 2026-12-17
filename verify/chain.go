package verify

import (
	"context"
	"errors"
	"fmt"
	"strings"

	agentloops "github.com/descoped/agent-loops"
)

// ChainOption configures a Chain verifier.
type ChainOption func(*Chain)

// WithChainName overrides the default chain verifier name ("chain").
func WithChainName(name string) ChainOption {
	return func(c *Chain) {
		if s := strings.TrimSpace(name); s != "" {
			c.name = s
		}
	}
}

// WithStopOnFailure stops running subsequent verifiers after the first failing verdict.
func WithStopOnFailure(stop bool) ChainOption {
	return func(c *Chain) { c.stopOnFailure = stop }
}

// Chain composes multiple Verifiers in order (mechanical verifiers first, then LLM checkers).
// Every verifier must pass; a later Passing verdict can never override an earlier failure,
// and any non-nil error fails closed immediately.
type Chain struct {
	name          string
	verifiers     []agentloops.Verifier
	stopOnFailure bool
}

// NewChain constructs a composite Verifier running verifiers in order.
func NewChain(verifiers []agentloops.Verifier, opts ...ChainOption) (*Chain, error) {
	if len(verifiers) == 0 {
		return nil, errors.New("verify chain requires at least one verifier")
	}
	copied := make([]agentloops.Verifier, len(verifiers))
	for i, v := range verifiers {
		if v == nil {
			return nil, fmt.Errorf("verify chain verifier[%d] is nil", i)
		}
		copied[i] = v
	}
	c := &Chain{name: "chain", verifiers: copied}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c, nil
}

func (c *Chain) Name() string { return c.name }

func (c *Chain) Verify(ctx context.Context, artifact agentloops.Artifact, facts agentloops.FactReader) (agentloops.Verdict, error) {
	passed := true
	var issues []agentloops.Issue
	var summaries []string

	for _, v := range c.verifiers {
		if ctx != nil && ctx.Err() != nil {
			return agentloops.Verdict{}, ctx.Err()
		}
		verdict, err := v.Verify(ctx, artifact, facts)
		if err != nil {
			return agentloops.Verdict{}, fmt.Errorf("%s: %w", v.Name(), err)
		}
		if !verdict.Passed {
			passed = false
		}
		issues = append(issues, verdict.Issues...)
		if s := strings.TrimSpace(verdict.Summary); s != "" {
			summaries = append(summaries, fmt.Sprintf("%s: %s", v.Name(), s))
		}
		if !verdict.Passed && c.stopOnFailure {
			break
		}
	}

	summary := "all verifiers passed"
	if len(summaries) > 0 {
		summary = strings.Join(summaries, "; ")
	} else if !passed {
		summary = "verification failed"
	}
	return agentloops.Verdict{
		Passed:   passed,
		Verifier: c.name,
		Summary:  summary,
		Issues:   issues,
	}, nil
}
