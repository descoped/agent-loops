package verify

import (
	"context"
	"errors"
	"fmt"
	"strings"

	agentloops "github.com/descoped/agent-loops"
)

// FactOption configures a FactVerifier.
type FactOption func(*FactVerifier)

// WithFactVerifierName overrides the default verifier name ("facts").
func WithFactVerifierName(name string) FactOption {
	return func(f *FactVerifier) {
		if s := strings.TrimSpace(name); s != "" {
			f.name = s
		}
	}
}

// WithRequireCitations fails verification when an artifact has zero citations.
func WithRequireCitations(require bool) FactOption {
	return func(f *FactVerifier) { f.requireCitations = require }
}

// FactVerifier deterministically checks that every citation in Artifact.Citations exists in FactReader.
// It spends zero LLM tokens.
type FactVerifier struct {
	name             string
	requireCitations bool
}

// NewFactVerifier constructs a deterministic citation verifier.
func NewFactVerifier(opts ...FactOption) *FactVerifier {
	f := &FactVerifier{name: "facts"}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	return f
}

func (f *FactVerifier) Name() string { return f.name }

func (f *FactVerifier) Verify(ctx context.Context, artifact agentloops.Artifact, facts agentloops.FactReader) (agentloops.Verdict, error) {
	if ctx != nil && ctx.Err() != nil {
		return agentloops.Verdict{}, ctx.Err()
	}
	if facts == nil {
		return agentloops.Verdict{}, errors.New("fact reader is required")
	}
	if len(artifact.Citations) == 0 {
		if f.requireCitations {
			return agentloops.Verdict{
				Passed:   false,
				Verifier: f.name,
				Summary:  "artifact has no citations",
				Issues: []agentloops.Issue{{
					Severity: "error",
					Code:     "missing_citations",
					Message:  "artifact must include at least one fact citation",
				}},
			}, nil
		}
		return agentloops.Verdict{
			Passed:   true,
			Verifier: f.name,
			Summary:  "no citations to verify",
		}, nil
	}

	var issues []agentloops.Issue
	seen := make(map[string]struct{}, len(artifact.Citations))
	unique := make([]string, 0, len(artifact.Citations))
	for _, rawID := range artifact.Citations {
		id := strings.TrimSpace(rawID)
		if id == "" {
			issues = append(issues, agentloops.Issue{
				Severity: "error",
				Code:     "invalid_citation",
				Message:  "citation id must not be blank",
			})
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}

	if len(unique) > 0 {
		found, err := facts.Query(ctx, agentloops.FactQuery{IDs: unique})
		if err != nil {
			return agentloops.Verdict{}, fmt.Errorf("query facts: %w", err)
		}
		present := make(map[string]struct{}, len(found))
		for _, fact := range found {
			present[fact.ID] = struct{}{}
		}
		for _, id := range unique {
			if _, ok := present[id]; !ok {
				issues = append(issues, agentloops.Issue{
					Severity:    "error",
					Code:        "unknown_citation",
					Message:     fmt.Sprintf("citation %q not found in fact store", id),
					EvidenceRef: id,
				})
			}
		}
	}

	if len(issues) > 0 {
		return agentloops.Verdict{
			Passed:   false,
			Verifier: f.name,
			Summary:  fmt.Sprintf("%d citation verification issue(s)", len(issues)),
			Issues:   issues,
		}, nil
	}
	return agentloops.Verdict{
		Passed:   true,
		Verifier: f.name,
		Summary:  fmt.Sprintf("verified %d citation(s)", len(unique)),
	}, nil
}
