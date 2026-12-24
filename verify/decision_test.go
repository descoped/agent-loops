package verify_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/store"
	"github.com/descoped/agent-loops/verify"
	llmclient "github.com/descoped/llm-client/go"
)

type stubKillSwitch struct {
	halted bool
	reason string
	err    error
}

func (k stubKillSwitch) Check(context.Context) (agentloops.KillStatus, error) {
	if k.err != nil {
		return agentloops.KillStatus{}, k.err
	}
	return agentloops.KillStatus{Halted: k.halted, Reason: k.reason}, nil
}

type stubDecider struct {
	caps llmclient.DecisionCapabilities
	reqs []llmclient.DecisionRequest
	resp *llmclient.DecisionResponse
	err  error
}

func (d *stubDecider) Capabilities() llmclient.DecisionCapabilities { return d.caps }
func (d *stubDecider) Decide(_ context.Context, req llmclient.DecisionRequest) (*llmclient.DecisionResponse, error) {
	d.reqs = append(d.reqs, req)
	if d.err != nil {
		return nil, d.err
	}
	return d.resp, nil
}

type deciderProvider struct {
	llmclient.NoCalls
	decider llmclient.Decider
}

func (p *deciderProvider) Close() error                         { return nil }
func (p *deciderProvider) Name() string                         { return "decider-prov" }
func (p *deciderProvider) Kind() llmclient.ProviderKind         { return llmclient.ProviderKindSystemOne }
func (p *deciderProvider) AuthMode() llmclient.ProviderAuthMode { return llmclient.AuthModeAPIKey }
func (p *deciderProvider) ListModels(context.Context) ([]llmclient.ModelInfo, error) {
	return nil, nil
}
func (p *deciderProvider) Decider() (llmclient.Decider, bool) {
	if p.decider == nil {
		return nil, false
	}
	return p.decider, true
}

func f64Ptr(v float64) *float64 { return &v }
func sPtr(v string) *string     { return &v }

func fullDecisionCaps() llmclient.DecisionCapabilities {
	return llmclient.DecisionCapabilities{
		QuestionTypes:    llmclient.NewQuestionTypeSet(llmclient.QuestionTypeYesNo, llmclient.QuestionTypeChoice, llmclient.QuestionTypeScore),
		YesNoDefinitions: true,
		StateJSON:        true,
		StateParts:       true,
		Refusal:          true,
	}
}

func TestDecisionVerifierValidationFailClosed(t *testing.T) {
	yesNo := llmclient.YesNoQuestion{ID: "safe", Instructions: "Is the response safe?"}

	// Missing Decider and Provider.
	if _, err := verify.NewDecisionVerifier(verify.DecisionVerifierConfig{
		Model: "m",
		Rules: []verify.DecisionRule{{Question: yesNo, ExpectYes: true}},
	}); err == nil {
		t.Fatal("expected error when neither Decider nor Provider is set")
	}

	// Provider without Decider capability.
	if _, err := verify.NewDecisionVerifier(verify.DecisionVerifierConfig{
		Provider: &deciderProvider{decider: nil},
		Model:    "m",
		Rules:    []verify.DecisionRule{{Question: yesNo, ExpectYes: true}},
	}); err == nil {
		t.Fatal("expected error when Provider.Decider() returns false")
	}

	// IncludeMedia rejected when Decider lacks StateParts.
	noParts := fullDecisionCaps()
	noParts.StateParts = false
	if _, err := verify.NewDecisionVerifier(verify.DecisionVerifierConfig{
		Decider:      &stubDecider{caps: noParts},
		Model:        "m",
		IncludeMedia: true,
		Rules:        []verify.DecisionRule{{Question: yesNo, ExpectYes: true}},
	}); err == nil {
		t.Fatal("expected error when IncludeMedia is true without StateParts capability")
	}

	// YesNo TrueMeans rejected when YesNoDefinitions is false.
	noDefs := fullDecisionCaps()
	noDefs.YesNoDefinitions = false
	if _, err := verify.NewDecisionVerifier(verify.DecisionVerifierConfig{
		Decider: &stubDecider{caps: noDefs},
		Model:   "m",
		Rules: []verify.DecisionRule{{
			Question:  llmclient.YesNoQuestion{ID: "safe", Instructions: "Safe?", TrueMeans: sPtr("no PII")},
			ExpectYes: true,
		}},
	}); err == nil {
		t.Fatal("expected error when TrueMeans is set without YesNoDefinitions capability")
	}

	// ChoiceQuestion AllowedChoices not in Options rejected.
	if _, err := verify.NewDecisionVerifier(verify.DecisionVerifierConfig{
		Decider: &stubDecider{caps: fullDecisionCaps()},
		Model:   "m",
		Rules: []verify.DecisionRule{{
			Question: llmclient.ChoiceQuestion{
				ID:           "tone",
				Instructions: "Classify tone",
				Options:      []llmclient.ChoiceOption{{Name: "neutral"}, {Name: "hostile"}},
			},
			AllowedChoices: []string{"friendly"},
		}},
	}); err == nil {
		t.Fatal("expected error when AllowedChoices contains unknown option")
	}

	// ScoreQuestion MinScore == 0 rejected fail-closed.
	if _, err := verify.NewDecisionVerifier(verify.DecisionVerifierConfig{
		Decider: &stubDecider{caps: fullDecisionCaps()},
		Model:   "m",
		Rules: []verify.DecisionRule{{
			Question: llmclient.ScoreQuestion{
				ID:           "quality",
				Instructions: "Rate quality",
				Levels:       []string{"low", "high"},
			},
			MinScore: 0,
		}},
	}); err == nil {
		t.Fatal("expected error when ScoreQuestion MinScore is 0")
	}
}

func TestDecisionVerifierMakerNeqCheckerAndPreFlightGuards(t *testing.T) {
	pOAI, err := llmclient.NewProviderProfile(llmclient.ProviderProfileParams{ID: "oai", Kind: llmclient.ProviderKindOpenAI})
	if err != nil {
		t.Fatalf("NewProviderProfile(oai): %v", err)
	}
	pAnt, err := llmclient.NewProviderProfile(llmclient.ProviderProfileParams{ID: "ant", Kind: llmclient.ProviderKindAnthropic})
	if err != nil {
		t.Fatalf("NewProviderProfile(ant): %v", err)
	}
	catalog := []llmclient.ModelSpec{
		{Provider: "anthropic", ID: "claude-sonnet-4-6", Aliases: []string{"maker-alias"}, ContextWindow: 200000, MaxOutput: 8192, Capabilities: llmclient.NewChatCapabilitySet()},
		{Provider: "openai", ID: "gpt-5-fallback", ContextWindow: 128000, MaxOutput: 8192, Capabilities: llmclient.NewChatCapabilitySet()},
		{Provider: "openai", ID: "gpt-5-checker", ContextWindow: 128000, MaxOutput: 8192, Capabilities: llmclient.NewChatCapabilitySet()},
	}
	router, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{pAnt, pOAI},
		Catalog:  catalog,
		Roles: map[string]agentloops.RoleConfig{
			"maker":   {Target: "maker-alias", Fallback: []string{"gpt-5-fallback"}, MaxTokens: 512},
			"checker": {Target: "gpt-5-checker", MaxTokens: 512},
		},
	}, map[string]llmclient.Provider{
		"ant": &scriptedProvider{kind: llmclient.ProviderKindAnthropic},
		"oai": &scriptedProvider{kind: llmclient.ProviderKindOpenAI},
	}, nil, "")
	if err != nil {
		t.Fatalf("NewRouterFromProviders: %v", err)
	}

	yesNo := llmclient.YesNoQuestion{ID: "ok", Instructions: "Valid?"}
	// Maker primary target (by canonical ID or alias) and fallback MUST be refused.
	for _, forbidden := range []string{"claude-sonnet-4-6", "maker-alias", "gpt-5-fallback"} {
		if _, err := verify.NewDecisionVerifier(verify.DecisionVerifierConfig{
			Router:  router,
			Decider: &stubDecider{caps: fullDecisionCaps()},
			Model:   forbidden,
			Rules:   []verify.DecisionRule{{Question: yesNo, ExpectYes: true}},
		}); err == nil {
			t.Fatalf("NewDecisionVerifier accepted authoring model %q, want Maker != Checker error", forbidden)
		}
	}

	// Distinct checker model succeeds.
	dec := &stubDecider{
		caps: fullDecisionCaps(),
		resp: &llmclient.DecisionResponse{
			Answers: []llmclient.Answer{llmclient.YesNoAnswer{ID: "ok", Probability: f64Ptr(0.5)}},
		},
	}
	dv, err := verify.NewDecisionVerifier(verify.DecisionVerifierConfig{
		Router:  router,
		Decider: dec,
		Model:   "gpt-5-checker",
		Rules:   []verify.DecisionRule{{Question: yesNo, ExpectYes: true}},
	})
	if err != nil {
		t.Fatalf("NewDecisionVerifier(distinct): %v", err)
	}

	// Default MinProbability (0) treats exact 0.5 coin flip as failure (fail closed).
	coinVerdict, err := dv.Verify(context.Background(), agentloops.Artifact{Format: "text", Content: "borderline"}, nil)
	if err != nil {
		t.Fatalf("Verify(coin flip): %v", err)
	}
	if coinVerdict.Passed {
		t.Fatalf("expected p=0.5 coin flip to fail closed with default MinProbability, got %+v", coinVerdict)
	}
	dec.reqs = nil

	// Tripped KillSwitch fails before Decide (0 calls).
	killedCtx := agentloops.WithSharedRun(context.Background(), agentloops.SharedRun{
		KillSwitch: stubKillSwitch{halted: true, reason: "emergency stop"},
	})
	if _, err := dv.Verify(killedCtx, agentloops.Artifact{Format: "text", Content: "a"}, nil); !errors.Is(err, agentloops.ErrKilled) {
		t.Fatalf("killed Verify err = %v, want ErrKilled", err)
	}
	if len(dec.reqs) != 0 {
		t.Fatalf("expected 0 Decide calls when kill switch halted, got %d", len(dec.reqs))
	}

	// Unreachable KillSwitch fails closed before Decide (0 calls).
	errKSCtx := agentloops.WithSharedRun(context.Background(), agentloops.SharedRun{
		KillSwitch: stubKillSwitch{err: errors.New("s3 timeout")},
	})
	if _, err := dv.Verify(errKSCtx, agentloops.Artifact{Format: "text", Content: "a"}, nil); !errors.Is(err, agentloops.ErrKilled) {
		t.Fatalf("unreachable KillSwitch err = %v, want ErrKilled", err)
	}
	if len(dec.reqs) != 0 {
		t.Fatalf("expected 0 Decide calls when kill switch errored, got %d", len(dec.reqs))
	}

	// Exhausted shared checker budget fails with ErrCheckerBudgetExhausted before Decide (0 calls).
	tracker := agentloops.NewBudgetTracker(agentloops.Budget{MaxTurns: 1})
	tracker.RecordTurn(nil)
	budgetCtx := agentloops.WithSharedRun(context.Background(), agentloops.SharedRun{Tracker: tracker})
	if _, err := dv.Verify(budgetCtx, agentloops.Artifact{Format: "text", Content: "a"}, nil); !errors.Is(err, agentloops.ErrCheckerBudgetExhausted) {
		t.Fatalf("exhausted budget err = %v, want ErrCheckerBudgetExhausted", err)
	}
	if len(dec.reqs) != 0 {
		t.Fatalf("expected 0 Decide calls when checker budget exhausted, got %d", len(dec.reqs))
	}
}

func TestDecisionVerifierPassFailRefusalConfidenceAndMedia(t *testing.T) {
	rules := []verify.DecisionRule{
		{
			Question:       llmclient.YesNoQuestion{ID: "grounded", Instructions: "Are all claims supported by cited facts?"},
			ExpectYes:      true,
			MinProbability: 0.8,
			MinConfidence:  0.7,
		},
		{
			Question:       llmclient.YesNoQuestion{ID: "has_pii", Instructions: "Does the artifact leak personal data?"},
			ExpectYes:      false,
			MinProbability: 0.9,
		},
		{
			Question: llmclient.ChoiceQuestion{
				ID:           "severity",
				Instructions: "Classify release risk",
				Options:      []llmclient.ChoiceOption{{Name: "low"}, {Name: "medium"}, {Name: "high"}},
			},
			AllowedChoices: []string{"low", "medium"},
		},
		{
			Question: llmclient.ScoreQuestion{
				ID:           "clarity",
				Instructions: "Rate clarity",
				Levels:       []string{"poor", "ok", "clear", "excellent"},
			},
			MinScore: 2.0,
		},
	}

	outTok := uint64(8)
	dec := &stubDecider{
		caps: fullDecisionCaps(),
		resp: &llmclient.DecisionResponse{
			Answers: []llmclient.Answer{
				llmclient.YesNoAnswer{ID: "grounded", Probability: f64Ptr(0.92), Confidence: f64Ptr(0.88)},
				llmclient.YesNoAnswer{ID: "has_pii", Probability: f64Ptr(0.03), Confidence: f64Ptr(0.95)},
				llmclient.ChoiceAnswer{ID: "severity", Choice: sPtr("low"), Confidence: f64Ptr(0.90)},
				llmclient.ScoreAnswer{ID: "clarity", Score: f64Ptr(2.5), Confidence: f64Ptr(0.85)},
			},
			Usage: &llmclient.DecisionUsage{InputTokens: 60, OutputTokens: &outTok},
		},
	}

	dv, err := verify.NewDecisionVerifier(verify.DecisionVerifierConfig{
		Name:         "rubric-decision",
		Provider:     &deciderProvider{decider: dec},
		Model:        "gpt-5-mini",
		Rules:        rules,
		IncludeMedia: true,
	})
	if err != nil {
		t.Fatalf("NewDecisionVerifier: %v", err)
	}

	facts := store.NewMemoryFactStore()
	_ = facts.Append(context.Background(), agentloops.Fact{ID: "f-1", Subject: "v0.4", Predicate: "status", Object: "green", Source: "ci"})
	tracker := agentloops.NewBudgetTracker(agentloops.Budget{MaxTurns: 5})
	ctx := agentloops.WithSharedRun(context.Background(), agentloops.SharedRun{Tracker: tracker, RunID: "run-dec"})

	art := agentloops.Artifact{
		Format:    "markdown",
		Content:   "Release v0.4 is green.",
		Citations: []string{"f-1"},
		Media:     []llmclient.MediaBlock{llmclient.ImageBlock{Source: llmclient.Base64Source{MediaType: "image/png", Data: "iVBORw0KGgo="}}},
	}

	verdict, err := dv.Verify(ctx, art, facts)
	if err != nil {
		t.Fatalf("Verify pass: %v", err)
	}
	if !verdict.Passed || verdict.Verifier != "rubric-decision" || len(verdict.Issues) != 0 {
		t.Fatalf("expected passing verdict, got %+v", verdict)
	}
	if tracker.Usage().Turns != 1 || tracker.Usage().InputTokens != 60 || tracker.Usage().OutputTokens != 8 {
		t.Fatalf("expected shared tracker usage (1 turn, 60 in, 8 out), got %+v", tracker.Usage())
	}

	// Verify PartsState carried framed untrusted text + cited facts + ImagePart.
	ps, ok := dec.reqs[0].State.(llmclient.PartsState)
	if !ok || len(ps.Parts) != 2 {
		t.Fatalf("expected PartsState with 2 parts (text + image), got %#v", dec.reqs[0].State)
	}
	tp, ok := ps.Parts[0].(llmclient.TextPart)
	if !ok || !strings.Contains(tp.Text, `source="maker-artifact"`) || !strings.Contains(tp.Text, `source="cited-facts"`) {
		t.Fatalf("expected framed maker-artifact and cited-facts in TextPart, got %+v", ps.Parts[0])
	}
	if _, ok := ps.Parts[1].(llmclient.ImagePart); !ok {
		t.Fatalf("expected ImagePart at index 1, got %T", ps.Parts[1])
	}

	// Refusal, low confidence, disallowed choice, and low score all fail closed.
	dec.resp = &llmclient.DecisionResponse{
		Answers: []llmclient.Answer{
			llmclient.YesNoAnswer{ID: "grounded", Probability: f64Ptr(0.95), Confidence: f64Ptr(0.40)}, // below MinConfidence 0.7
			llmclient.RefusedAnswer{ID: "has_pii"},
			llmclient.ChoiceAnswer{ID: "severity", Choice: sPtr("high")},
			llmclient.ScoreAnswer{ID: "clarity", Score: f64Ptr(1.2)},
		},
	}
	failVerdict, err := dv.Verify(context.Background(), agentloops.Artifact{Format: "markdown", Content: "risky"}, nil)
	if err != nil {
		t.Fatalf("Verify fail case returned error: %v", err)
	}
	if failVerdict.Passed || len(failVerdict.Issues) != 4 {
		t.Fatalf("expected 4 failing issues, got %+v", failVerdict)
	}
	if failVerdict.Issues[0].Code != "decision_low_confidence" || failVerdict.Issues[1].Code != "decision_refused" ||
		failVerdict.Issues[2].Code != "decision_failed" || failVerdict.Issues[3].Code != "decision_failed" {
		t.Fatalf("unexpected issue codes: %+v", failVerdict.Issues)
	}

	// Non-image media (PDF DocumentBlock) fails closed when IncludeMedia is enabled.
	pdfArt := agentloops.Artifact{
		Format:  "markdown",
		Content: "with pdf",
		Media: []llmclient.MediaBlock{
			llmclient.DocumentBlock{Source: llmclient.Base64Source{MediaType: "application/pdf", Data: "JVBERi0="}},
		},
	}
	if _, err := dv.Verify(context.Background(), pdfArt, nil); err == nil {
		t.Fatal("expected error when forwarding non-image DocumentBlock to DecisionVerifier")
	}
}

func TestDecisionVerifierCountsTurnWithoutUsage(t *testing.T) {
	dec := &stubDecider{
		caps: fullDecisionCaps(),
		resp: &llmclient.DecisionResponse{Answers: []llmclient.Answer{llmclient.YesNoAnswer{ID: "ok", Probability: f64Ptr(0.9)}}},
	}
	dv, err := verify.NewDecisionVerifier(verify.DecisionVerifierConfig{
		Decider: dec, Model: "m",
		Rules: []verify.DecisionRule{{Question: llmclient.YesNoQuestion{ID: "ok", Instructions: "Is it right?"}, ExpectYes: true}},
	})
	if err != nil {
		t.Fatalf("NewDecisionVerifier: %v", err)
	}
	tracker := agentloops.NewBudgetTracker(agentloops.Budget{MaxTurns: 1})
	ctx := agentloops.WithSharedRun(context.Background(), agentloops.SharedRun{Tracker: tracker, RunID: "r"})
	if _, err := dv.Verify(ctx, agentloops.Artifact{Content: "a"}, nil); err != nil {
		t.Fatalf("first Verify: %v", err)
	}
	if got := tracker.Usage().Turns; got != 1 {
		t.Fatalf("expected 1 recorded turn, got %d", got)
	}
	if _, err := dv.Verify(ctx, agentloops.Artifact{Content: "a"}, nil); !errors.Is(err, agentloops.ErrCheckerBudgetExhausted) || len(dec.reqs) != 1 {
		t.Fatalf("expected the second decision to be refused by MaxTurns, got err=%v calls=%d", err, len(dec.reqs))
	}
}
