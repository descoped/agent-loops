package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

// CheckerConfig configures an independent read-only LLM Checker verifier.
// When using SingleProvider without Router, enforcing Maker != Checker model distinctness is the caller's responsibility.
type CheckerConfig struct {
	Name           string
	Router         *agentloops.Router
	SingleProvider llmclient.Provider
	TurnSelector   agentloops.TurnSelector
	Instructions   agentloops.Trusted
	Tools          []agentloops.Tool
	Budget         agentloops.Budget
	KillSwitch     agentloops.KillSwitch
	TraceSink      agentloops.TraceSink
}

// Checker verifies an Artifact in a clean, independent LLM conversation with read-only tools only.
type Checker struct {
	cfg CheckerConfig
}

// NewChecker constructs a Checker, failing closed if any tool grants Write, Exec, or Egress access.
func NewChecker(cfg CheckerConfig) (*Checker, error) {
	if (cfg.Router == nil) == (cfg.SingleProvider == nil) {
		return nil, errors.New("checker requires exactly one of Router or SingleProvider")
	}
	if cfg.Instructions.IsEmpty() {
		return nil, errors.New("checker requires non-empty Trusted instructions")
	}
	if cfg.TurnSelector == nil {
		if cfg.Router == nil {
			return nil, errors.New("checker requires TurnSelector when using SingleProvider")
		}
		cfg.TurnSelector = agentloops.StaticTurn(cfg.Router.CheckerRole(), 1024)
	}
	if strings.TrimSpace(cfg.Name) == "" {
		cfg.Name = "checker"
	}
	if err := validateReadOnlyTools(cfg.Tools); err != nil {
		return nil, err
	}
	cfg.Tools = slices.Clone(cfg.Tools)
	return &Checker{cfg: cfg}, nil
}

func (c *Checker) Name() string { return c.cfg.Name }

func (c *Checker) Verify(ctx context.Context, artifact agentloops.Artifact, facts agentloops.FactReader) (agentloops.Verdict, error) {
	if err := validateReadOnlyTools(c.cfg.Tools); err != nil {
		return agentloops.Verdict{}, err
	}
	artJSON, err := json.Marshal(artifact)
	if err != nil {
		return agentloops.Verdict{}, fmt.Errorf("marshal artifact: %w", err)
	}
	untrusted := []agentloops.Untrusted{{
		Source:  "maker-artifact",
		Content: string(artJSON),
		Media:   slices.Clone(artifact.Media),
	}}
	if facts != nil && len(artifact.Citations) > 0 {
		cited, err := facts.Query(ctx, agentloops.FactQuery{IDs: artifact.Citations})
		if err != nil {
			return agentloops.Verdict{}, fmt.Errorf("query cited facts: %w", err)
		}
		factsJSON, err := json.Marshal(cited)
		if err != nil {
			return agentloops.Verdict{}, fmt.Errorf("marshal cited facts: %w", err)
		}
		untrusted = append(untrusted, agentloops.Untrusted{
			Source:  "cited-facts",
			Content: string(factsJSON),
		})
	}

	// The verdict comes from the checker model: a tool that also serves the maker must not end this loop with its result.
	tools := make([]agentloops.Tool, len(c.cfg.Tools))
	for i, t := range c.cfg.Tools {
		tools[i] = agentloops.WrapTool(t, clearFinal)
	}
	runID := c.cfg.Name
	if sr, ok := agentloops.SharedRunFromContext(ctx); ok && sr.RunID != "" {
		runID = sr.RunID
	}
	res := agentloops.RunLoop(ctx, agentloops.LoopConfig{
		Name:           c.cfg.Name,
		Router:         c.cfg.Router,
		SingleProvider: c.cfg.SingleProvider,
		TurnSelector:   c.cfg.TurnSelector,
		Tools:          tools,
		ArtifactSchema: verdictArtifactSchema(),
		Budget:         c.cfg.Budget,
		KillSwitch:     c.cfg.KillSwitch,
		TraceSink:      c.cfg.TraceSink,
	}, agentloops.RunRequest{
		RunID: runID,
		Prompt: agentloops.Prompt{
			Instructions: c.cfg.Instructions,
			Task:         "Verify the artifact against the cited facts and return a structured verdict JSON object with passed, summary, and issues.",
			Context:      untrusted,
		},
	})

	switch res.StopReason {
	case agentloops.StopCompleted:
		verdict, err := parseVerdictJSON(res.Artifact.Content, c.cfg.Name)
		if err != nil {
			return agentloops.Verdict{}, err
		}
		return verdict, nil
	case agentloops.StopMaxTurns, agentloops.StopMaxTokens:
		return agentloops.Verdict{}, fmt.Errorf("%w: %s", agentloops.ErrCheckerBudgetExhausted, res.StopReason)
	case agentloops.StopKillSwitched:
		if res.Err != nil {
			return agentloops.Verdict{}, res.Err
		}
		return agentloops.Verdict{}, agentloops.ErrKilled
	case agentloops.StopTimeout:
		if res.Err != nil {
			return agentloops.Verdict{}, res.Err
		}
		return agentloops.Verdict{}, agentloops.ErrWallClock
	case agentloops.StopInterrupted:
		if res.Err != nil {
			return agentloops.Verdict{}, res.Err
		}
		return agentloops.Verdict{}, agentloops.ErrInterrupted
	case agentloops.StopShortCircuited, agentloops.StopNeedsApproval, agentloops.StopVerificationFailed, agentloops.StopError:
		if res.Err != nil {
			return agentloops.Verdict{}, res.Err
		}
		return agentloops.Verdict{}, fmt.Errorf("checker stopped with %s", res.StopReason)
	default:
		return agentloops.Verdict{}, fmt.Errorf("checker stopped with unexpected reason %q", res.StopReason)
	}
}

func clearFinal(ctx context.Context, input json.RawMessage, next func(context.Context, json.RawMessage) (agentloops.ToolOutput, error)) (agentloops.ToolOutput, error) {
	out, err := next(ctx, input)
	out.Final = false
	return out, err
}

func validateReadOnlyTools(tools []agentloops.Tool) error {
	for i, t := range tools {
		if t == nil {
			return fmt.Errorf("checker tool[%d] is nil", i)
		}
		if !t.Access().IsReadOnly() {
			return fmt.Errorf("checker refuses non-read-only tool %q (access=%d)", t.Definition().Name, t.Access())
		}
	}
	return nil
}

func verdictArtifactSchema() *agentloops.ArtifactSchema {
	return &agentloops.ArtifactSchema{
		Name:        "submit_verdict",
		Description: "Return the structured verification verdict.",
		Format:      "json",
		Schema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"passed", "summary", "issues"},
			"properties": map[string]any{
				"passed":  map[string]any{"type": "boolean"},
				"summary": map[string]any{"type": "string"},
				"issues": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []string{"severity", "code", "message"},
						"properties": map[string]any{
							"severity":     map[string]any{"type": "string", "enum": []string{"error", "warning"}},
							"code":         map[string]any{"type": "string"},
							"message":      map[string]any{"type": "string"},
							"evidence_ref": map[string]any{"type": "string"},
						},
					},
				},
			},
		},
	}
}

type checkerVerdictPayload struct {
	Passed  *bool              `json:"passed"`
	Summary string             `json:"summary"`
	Issues  []agentloops.Issue `json:"issues"`
}

func parseVerdictJSON(raw, verifierName string) (agentloops.Verdict, error) {
	var p checkerVerdictPayload
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return agentloops.Verdict{}, fmt.Errorf("decode checker verdict: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return agentloops.Verdict{}, errors.New("decode checker verdict: unexpected trailing data")
	}
	if p.Passed == nil {
		return agentloops.Verdict{}, errors.New("checker verdict missing required field \"passed\"")
	}
	return agentloops.Verdict{
		Passed:   *p.Passed,
		Verifier: verifierName,
		Summary:  p.Summary,
		Issues:   p.Issues,
	}, nil
}
