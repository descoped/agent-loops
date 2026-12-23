package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

// DecisionRule pairs a typed llmclient.Question with deterministic pass/fail
// criteria evaluated against the provider's calibrated Answer.
type DecisionRule struct {
	// Question must be a YesNoQuestion, ChoiceQuestion, or ScoreQuestion.
	Question llmclient.Question
	// ExpectYes sets the passing polarity for YesNoQuestion: when true,
	// Probability >= MinProbability passes; when false, (1 - Probability) >= MinProbability passes.
	ExpectYes bool
	// MinProbability sets the minimum passing probability for YesNoQuestion in (0, 1].
	// Defaults to 0.5 when 0.
	MinProbability float64
	// AllowedChoices lists passing option names for ChoiceQuestion (required for ChoiceQuestion).
	AllowedChoices []string
	// MinScore sets the minimum passing score on the 0..len(Levels)-1 scale for ScoreQuestion.
	MinScore float64
	// MinConfidence optionally requires Answer.Confidence >= MinConfidence (0 disables).
	MinConfidence float64
	// FailureMessage overrides the issue description when this rule fails.
	FailureMessage string
}

// DecisionVerifierConfig configures a single-call typed rubric verifier backed
// by llmclient.Decider (openai, openrouter, or system_one).
type DecisionVerifierConfig struct {
	Name            string
	Decider         llmclient.Decider
	Provider        llmclient.Provider
	Model           string
	Rules           []DecisionRule
	ProviderOptions map[string]any
	// IncludeMedia forwards Artifact.Media ImageBlocks via llmclient.PartsState
	// when the Decider advertises StateParts capability (failing closed otherwise
	// or if non-image media blocks such as PDFs are attached).
	IncludeMedia bool
}

// DecisionVerifier implements agentloops.Verifier using one typed Decider.Decide
// call instead of a multi-turn chat loop.
type DecisionVerifier struct {
	name            string
	decider         llmclient.Decider
	model           string
	rules           []DecisionRule
	questions       []llmclient.Question
	providerOptions map[string]any
	includeMedia    bool
}

var _ agentloops.Verifier = (*DecisionVerifier)(nil)

// NewDecisionVerifier validates cfg against the Decider's capabilities fail-closed.
func NewDecisionVerifier(cfg DecisionVerifierConfig) (*DecisionVerifier, error) {
	if (cfg.Decider == nil) == (cfg.Provider == nil) {
		return nil, errors.New("decision verifier requires exactly one of Decider or Provider")
	}
	decider := cfg.Decider
	if decider == nil {
		d, ok := cfg.Provider.Decider()
		if !ok {
			return nil, fmt.Errorf("provider %q (%q) does not support decisions", cfg.Provider.Name(), cfg.Provider.Kind())
		}
		decider = d
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, errors.New("decision verifier requires non-empty Model")
	}
	if len(cfg.Rules) == 0 {
		return nil, errors.New("decision verifier requires at least one rule")
	}
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "decision"
	}

	caps := decider.Capabilities()
	if cfg.IncludeMedia && !caps.StateParts {
		return nil, errors.New("decision verifier IncludeMedia requires decider StateParts capability")
	}

	rules := make([]DecisionRule, len(cfg.Rules))
	questions := make([]llmclient.Question, len(cfg.Rules))
	seenIDs := make(map[string]struct{}, len(cfg.Rules))

	for i, rule := range cfg.Rules {
		if rule.Question == nil {
			return nil, fmt.Errorf("rule[%d]: question must not be nil", i)
		}
		qid := strings.TrimSpace(rule.Question.QuestionID())
		if qid == "" {
			return nil, fmt.Errorf("rule[%d]: question ID must not be empty", i)
		}
		if _, dup := seenIDs[qid]; dup {
			return nil, fmt.Errorf("rule[%d]: duplicate question ID %q", i, qid)
		}
		seenIDs[qid] = struct{}{}

		if !caps.QuestionTypes.Has(rule.Question.QuestionType()) {
			return nil, fmt.Errorf("rule %q: decider does not support question type %q", qid, rule.Question.QuestionType())
		}
		if math.IsNaN(rule.MinConfidence) || rule.MinConfidence < 0 || rule.MinConfidence > 1 {
			return nil, fmt.Errorf("rule %q: MinConfidence must be in [0, 1]", qid)
		}

		cloned := rule
		cloned.AllowedChoices = slices.Clone(rule.AllowedChoices)

		switch q := rule.Question.(type) {
		case llmclient.YesNoQuestion:
			if (q.TrueMeans != nil || q.FalseMeans != nil) && !caps.YesNoDefinitions {
				return nil, fmt.Errorf("rule %q: decider does not support YesNo TrueMeans/FalseMeans definitions", qid)
			}
			if math.IsNaN(cloned.MinProbability) || cloned.MinProbability < 0 || cloned.MinProbability > 1 {
				return nil, fmt.Errorf("rule %q: MinProbability must be in [0, 1]", qid)
			}
			if cloned.MinProbability == 0 {
				cloned.MinProbability = 0.5
			}
		case llmclient.ChoiceQuestion:
			if len(q.Options) < 2 {
				return nil, fmt.Errorf("rule %q: ChoiceQuestion requires at least 2 options", qid)
			}
			if len(cloned.AllowedChoices) == 0 {
				return nil, fmt.Errorf("rule %q: ChoiceQuestion requires at least one AllowedChoices entry", qid)
			}
			validOpts := make(map[string]struct{}, len(q.Options))
			for _, opt := range q.Options {
				validOpts[opt.Name] = struct{}{}
			}
			for _, allowed := range cloned.AllowedChoices {
				if _, ok := validOpts[allowed]; !ok {
					return nil, fmt.Errorf("rule %q: allowed choice %q is not in question options", qid, allowed)
				}
			}
		case llmclient.ScoreQuestion:
			if len(q.Levels) < 2 {
				return nil, fmt.Errorf("rule %q: ScoreQuestion requires at least 2 levels", qid)
			}
			maxScore := float64(len(q.Levels) - 1)
			if math.IsNaN(cloned.MinScore) || cloned.MinScore < 0 || cloned.MinScore > maxScore {
				return nil, fmt.Errorf("rule %q: MinScore must be in [0, %.0f]", qid, maxScore)
			}
		default:
			return nil, fmt.Errorf("rule %q: unsupported question type %T", qid, rule.Question)
		}

		rules[i] = cloned
		questions[i] = rule.Question
	}

	return &DecisionVerifier{
		name:            name,
		decider:         decider,
		model:           model,
		rules:           rules,
		questions:       questions,
		providerOptions: maps.Clone(cfg.ProviderOptions),
		includeMedia:    cfg.IncludeMedia,
	}, nil
}

// Name returns the verifier name.
func (v *DecisionVerifier) Name() string { return v.name }

// Verify evaluates artifact (and any cited facts) against all configured rules
// in a single Decider.Decide call.
func (v *DecisionVerifier) Verify(ctx context.Context, artifact agentloops.Artifact, facts agentloops.FactReader) (agentloops.Verdict, error) {
	state, err := v.buildState(ctx, artifact, facts)
	if err != nil {
		return agentloops.Verdict{}, err
	}

	resp, err := v.decider.Decide(ctx, llmclient.DecisionRequest{
		Model:           v.model,
		State:           state,
		Questions:       slices.Clone(v.questions),
		ProviderOptions: maps.Clone(v.providerOptions),
	})
	if err != nil {
		return agentloops.Verdict{}, err
	}
	if resp == nil {
		return agentloops.Verdict{}, errors.New("decider returned nil response")
	}

	if sr, ok := agentloops.SharedRunFromContext(ctx); ok && sr.Tracker != nil && resp.Usage != nil {
		in := resp.Usage.InputTokens
		sr.Tracker.RecordTurn(&llmclient.TokenUsage{
			InputTokens:  &in,
			OutputTokens: resp.Usage.OutputTokens,
			CachedTokens: resp.Usage.CachedInputTokens,
		})
	}

	var issues []agentloops.Issue
	for _, rule := range v.rules {
		qid := rule.Question.QuestionID()
		ans, ok := resp.Answer(qid)
		if !ok {
			issues = append(issues, agentloops.Issue{
				Severity: "error",
				Code:     "decision_missing",
				Message:  fmt.Sprintf("question %q missing from decision response", qid),
			})
			continue
		}
		if issue := evaluateDecisionRule(rule, ans); issue != nil {
			issues = append(issues, *issue)
		}
	}

	if len(issues) == 0 {
		return agentloops.Verdict{
			Verifier: v.name,
			Passed:   true,
			Summary:  fmt.Sprintf("all %d decision rules passed", len(v.rules)),
		}, nil
	}
	return agentloops.Verdict{
		Verifier: v.name,
		Passed:   false,
		Summary:  fmt.Sprintf("%d of %d decision rules failed", len(issues), len(v.rules)),
		Issues:   issues,
	}, nil
}

func (v *DecisionVerifier) buildState(ctx context.Context, artifact agentloops.Artifact, facts agentloops.FactReader) (llmclient.DecisionState, error) {
	artJSON, err := json.Marshal(artifact)
	if err != nil {
		return nil, fmt.Errorf("marshal artifact: %w", err)
	}
	partsText := []string{
		agentloops.FormatUntrusted(agentloops.Untrusted{
			Source:  "maker-artifact",
			Content: string(artJSON),
			Media:   slices.Clone(artifact.Media),
		}),
	}
	if facts != nil && len(artifact.Citations) > 0 {
		cited, err := facts.Query(ctx, agentloops.FactQuery{IDs: artifact.Citations})
		if err != nil {
			return nil, fmt.Errorf("query cited facts: %w", err)
		}
		factsJSON, err := json.Marshal(cited)
		if err != nil {
			return nil, fmt.Errorf("marshal cited facts: %w", err)
		}
		partsText = append(partsText, agentloops.FormatUntrusted(agentloops.Untrusted{
			Source:  "cited-facts",
			Content: string(factsJSON),
		}))
	}
	text := strings.Join(partsText, "\n\n")

	if v.includeMedia && len(artifact.Media) > 0 {
		parts := make([]llmclient.StatePart, 0, 1+len(artifact.Media))
		parts = append(parts, llmclient.TextPart{Text: text})
		for i, mb := range artifact.Media {
			img, ok := mb.(llmclient.ImageBlock)
			if !ok {
				return nil, fmt.Errorf("decision verifier only supports ImageBlock media, got %T at index %d", mb, i)
			}
			parts = append(parts, llmclient.ImagePart(img))
		}
		return llmclient.PartsState{Parts: parts}, nil
	}
	return llmclient.TextState{Text: text}, nil
}

func evaluateDecisionRule(rule DecisionRule, ans llmclient.Answer) *agentloops.Issue {
	qid := rule.Question.QuestionID()
	failMsg := func(fallback string) string {
		if strings.TrimSpace(rule.FailureMessage) != "" {
			return rule.FailureMessage
		}
		return fallback
	}

	switch a := ans.(type) {
	case llmclient.RefusedAnswer:
		return &agentloops.Issue{
			Severity: "error",
			Code:     "decision_refused",
			Message:  failMsg(fmt.Sprintf("decision question %q was refused by provider", qid)),
		}
	case llmclient.YesNoAnswer:
		if _, ok := rule.Question.(llmclient.YesNoQuestion); !ok {
			return &agentloops.Issue{Severity: "error", Code: "decision_type_mismatch", Message: fmt.Sprintf("question %q returned unexpected YesNoAnswer", qid)}
		}
		if a.Probability == nil {
			return &agentloops.Issue{Severity: "error", Code: "decision_missing_value", Message: failMsg(fmt.Sprintf("question %q returned nil probability", qid))}
		}
		if issue := checkConfidence(qid, rule.MinConfidence, a.Confidence, failMsg); issue != nil {
			return issue
		}
		effective := *a.Probability
		if !rule.ExpectYes {
			effective = 1 - effective
		}
		if effective < rule.MinProbability {
			return &agentloops.Issue{
				Severity: "error",
				Code:     "decision_failed",
				Message:  failMsg(fmt.Sprintf("question %q probability %.3f below required %.3f (expect_yes=%v)", qid, effective, rule.MinProbability, rule.ExpectYes)),
			}
		}
		return nil
	case llmclient.ChoiceAnswer:
		if _, ok := rule.Question.(llmclient.ChoiceQuestion); !ok {
			return &agentloops.Issue{Severity: "error", Code: "decision_type_mismatch", Message: fmt.Sprintf("question %q returned unexpected ChoiceAnswer", qid)}
		}
		if a.Choice == nil {
			return &agentloops.Issue{Severity: "error", Code: "decision_missing_value", Message: failMsg(fmt.Sprintf("question %q returned nil choice", qid))}
		}
		if issue := checkConfidence(qid, rule.MinConfidence, a.Confidence, failMsg); issue != nil {
			return issue
		}
		if !slices.Contains(rule.AllowedChoices, *a.Choice) {
			return &agentloops.Issue{
				Severity: "error",
				Code:     "decision_failed",
				Message:  failMsg(fmt.Sprintf("question %q picked %q, allowed %v", qid, *a.Choice, rule.AllowedChoices)),
			}
		}
		return nil
	case llmclient.ScoreAnswer:
		if _, ok := rule.Question.(llmclient.ScoreQuestion); !ok {
			return &agentloops.Issue{Severity: "error", Code: "decision_type_mismatch", Message: fmt.Sprintf("question %q returned unexpected ScoreAnswer", qid)}
		}
		if a.Score == nil {
			return &agentloops.Issue{Severity: "error", Code: "decision_missing_value", Message: failMsg(fmt.Sprintf("question %q returned nil score", qid))}
		}
		if issue := checkConfidence(qid, rule.MinConfidence, a.Confidence, failMsg); issue != nil {
			return issue
		}
		if *a.Score < rule.MinScore {
			return &agentloops.Issue{
				Severity: "error",
				Code:     "decision_failed",
				Message:  failMsg(fmt.Sprintf("question %q score %.3f below minimum %.3f", qid, *a.Score, rule.MinScore)),
			}
		}
		return nil
	default:
		return &agentloops.Issue{
			Severity: "error",
			Code:     "decision_unknown_answer",
			Message:  fmt.Sprintf("question %q returned unsupported answer %T", qid, ans),
		}
	}
}

func checkConfidence(qid string, minConf float64, conf *float64, failMsg func(string) string) *agentloops.Issue {
	if minConf <= 0 {
		return nil
	}
	if conf == nil || *conf < minConf {
		got := "nil"
		if conf != nil {
			got = fmt.Sprintf("%.3f", *conf)
		}
		return &agentloops.Issue{
			Severity: "error",
			Code:     "decision_low_confidence",
			Message:  failMsg(fmt.Sprintf("question %q confidence %s below minimum %.3f", qid, got, minConf)),
		}
	}
	return nil
}
