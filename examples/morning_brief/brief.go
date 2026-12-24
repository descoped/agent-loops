package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/store"
	llmclient "github.com/descoped/llm-client/go"
)

//go:embed prompts/maker.txt frontpage.json cassettes/anthropic.json
var embeddedFS embed.FS

const (
	picksPerBrief = 5
	maxWhyRunes   = 240
)

type briefConfig struct {
	StateDir  string
	Date      string
	Interests string // one brief per date and interests
	Provider  llmclient.Provider
	Model     string
	Stories   func(context.Context) ([]story, error)
}

type pick struct {
	ID  string `json:"id"`
	Why string `json:"why"`
}

type picks struct {
	Picks []pick `json:"picks"`
}

func picksSchema() *agentloops.ArtifactSchema {
	return &agentloops.ArtifactSchema{
		Name:        "morning_brief",
		Description: "The chosen stories, best match first.",
		Schema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"picks"},
			"properties": map[string]any{
				"picks": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []string{"id", "why"},
						"properties": map[string]any{
							"id":  map[string]any{"type": "string"},
							"why": map[string]any{"type": "string"},
						},
					},
				},
			},
		},
	}
}

// writeBrief returns today's brief. The model only chooses stories and says why; ordinary code fetches the stories,
// checks every choice and writes the titles and links. A second run with the same date and interests returns the saved
// brief without a model call. Two runs at the same moment both call the model, and only the first one saves;
// lifecycle.ClaimRun prevents that where runs can overlap.
func writeBrief(ctx context.Context, cfg briefConfig) (string, agentloops.RunResult, error) {
	name := fmt.Sprintf("%s-%.4x", cfg.Date, sha256.Sum256([]byte(cfg.Interests)))
	runID := "morning-brief-" + name
	fail := func(err error) (string, agentloops.RunResult, error) {
		return "", agentloops.RunResult{RunID: runID, StopReason: agentloops.StopError}, err
	}
	state, err := store.NewFSStateStore(filepath.Join(cfg.StateDir, "state"))
	if err != nil {
		return fail(err)
	}
	key := "briefs/" + name + ".txt"
	saved, err := state.Load(ctx, key)
	if err == nil {
		return string(saved.Content), agentloops.RunResult{RunID: runID, StopReason: agentloops.StopShortCircuited}, nil
	}
	if !errors.Is(err, agentloops.ErrNotFound) {
		return fail(fmt.Errorf("load brief: %w", err))
	}

	stories, err := cfg.Stories(ctx)
	if err != nil {
		return fail(err)
	}
	if len(stories) < picksPerBrief {
		return fail(fmt.Errorf("the front page has %d stories, need at least %d", len(stories), picksPerBrief))
	}
	list, err := json.MarshalIndent(stories, "", " ")
	if err != nil {
		return fail(err)
	}
	instructions, err := agentloops.LoadTrustedFS(embeddedFS, "prompts/maker.txt")
	if err != nil {
		return fail(err)
	}
	trace, err := store.NewJSONLTraceSink(filepath.Join(cfg.StateDir, "trace-"+name+".jsonl"))
	if err != nil {
		return fail(err)
	}

	res := agentloops.RunVerified(ctx, agentloops.VerifiedConfig{
		Maker: agentloops.LoopConfig{
			Name:           "morning-brief",
			SingleProvider: cfg.Provider,
			TurnSelector:   agentloops.StaticTurn(cfg.Model, 4096),
			ArtifactSchema: picksSchema(),
			Budget: agentloops.Budget{
				MaxTurns:       6,
				MaxTotalTokens: 60_000,
				MaxWallClock:   agentloops.Duration(5 * time.Minute),
				MaxRevisions:   2,
			},
			KillSwitch: store.NewFileKillSwitch(filepath.Join(cfg.StateDir, "KILL")),
			TraceSink:  trace,
		},
		Verifiers: []agentloops.Verifier{picksVerifier{stories: byID(stories)}},
	}, agentloops.RunRequest{
		RunID: runID,
		Prompt: agentloops.Prompt{
			Instructions: instructions,
			Task:         "My interests: " + cfg.Interests,
			Context:      []agentloops.Untrusted{{Source: "hacker-news-front-page", Content: string(list)}},
		},
	})
	if res.StopReason != agentloops.StopCompleted {
		return "", res, errors.Join(res.Err, verdictErrors(res.Verdicts))
	}

	var chosen picks
	if err := json.Unmarshal([]byte(res.Artifact.Content), &chosen); err != nil {
		return "", res, fmt.Errorf("decode picks: %w", err)
	}
	text := render(cfg.Date, chosen, byID(stories))
	if _, err := state.Save(ctx, agentloops.Document{Key: key, Content: []byte(text)}); err != nil {
		return "", res, fmt.Errorf("save brief: %w", err)
	}
	return text, res, nil
}

func byID(stories []story) map[string]story {
	m := make(map[string]story, len(stories))
	for _, s := range stories {
		m[s.ID] = s
	}
	return m
}

func render(date string, chosen picks, stories map[string]story) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Morning brief, %s\n", date)
	for i, p := range chosen.Picks {
		s := stories[p.ID]
		fmt.Fprintf(&b, "\n%d. %s\n   %s\n   %s\n", i+1, s.Title, oneLine(p.Why), s.URL)
	}
	return b.String()
}

func verdictErrors(verdicts []agentloops.Verdict) error {
	var errs []error
	for _, v := range verdicts {
		for _, issue := range v.Issues {
			errs = append(errs, fmt.Errorf("%s: %s", v.Verifier, issue.Message))
		}
	}
	return errors.Join(errs...)
}

// picksVerifier checks the model's choices without a model. When it fails, RunVerified sends the issues back to the
// model for a revision.
type picksVerifier struct{ stories map[string]story }

func (picksVerifier) Name() string { return "picks" }

func (v picksVerifier) Verify(_ context.Context, artifact agentloops.Artifact, _ agentloops.FactReader) (agentloops.Verdict, error) {
	var issues []agentloops.Issue
	report := func(code, ref, format string, args ...any) {
		issues = append(issues, agentloops.Issue{Severity: "error", Code: code, Message: fmt.Sprintf(format, args...), EvidenceRef: ref})
	}
	var chosen picks
	if err := json.Unmarshal([]byte(artifact.Content), &chosen); err != nil {
		report("invalid_json", "", "the answer does not match the schema: %v", err)
	} else if len(chosen.Picks) != picksPerBrief {
		report("wrong_count", "", "choose exactly %d stories, not %d", picksPerBrief, len(chosen.Picks))
	}
	seen := make(map[string]bool, len(chosen.Picks))
	for _, p := range chosen.Picks {
		if _, ok := v.stories[p.ID]; !ok {
			report("unknown_story", p.ID, "%q is not the id of a story on the front page", p.ID)
		}
		if seen[p.ID] {
			report("duplicate_story", p.ID, "story %q is chosen more than once", p.ID)
		}
		seen[p.ID] = true
		if n := utf8.RuneCountInString(p.Why); strings.TrimSpace(p.Why) == "" || n > maxWhyRunes {
			report("bad_reason", p.ID, "the reason for %q must have 1 to %d characters, not %d", p.ID, maxWhyRunes, n)
		}
	}
	summary := "every choice is a story on the front page"
	if len(issues) > 0 {
		summary = fmt.Sprintf("%d problems", len(issues))
	}
	return agentloops.Verdict{Passed: len(issues) == 0, Verifier: v.Name(), Summary: summary, Issues: issues}, nil
}
