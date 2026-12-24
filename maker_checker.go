package agentloops

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ErrCheckerBudgetExhausted signals that an LLM verifier ran out of shared budget before producing a verdict.
var ErrCheckerBudgetExhausted = errors.New("checker budget exhausted")

// VerifiedConfig configures a Maker -> Verifiers -> Revision loop sharing one budget and guard context.
type VerifiedConfig struct {
	Maker     LoopConfig
	Verifiers []Verifier
	Facts     FactReader
	Revision  TurnSelector
	NeedsGate bool
}

// RunVerified runs Maker, verifies its artifact through all Verifiers, and triggers fresh-conversation
// revisions with failed verdict issues framed as Untrusted context up to Budget.MaxRevisions.
func RunVerified(ctx context.Context, cfg VerifiedConfig, req RunRequest) (res RunResult) {
	ctx = cmp.Or(ctx, context.Background())
	res.RunID = req.RunID
	fail := func(r StopReason, err error) RunResult { res.StopReason, res.Err = r, err; return res }
	if strings.TrimSpace(req.RunID) == "" {
		return fail(StopError, errors.New("run_id is required"))
	}
	if len(cfg.Verifiers) == 0 || slices.Contains(cfg.Verifiers, nil) {
		return fail(StopError, errors.New("at least one non-nil verifier is required"))
	}
	if err := cfg.Maker.Budget.Validate(); err != nil {
		return fail(StopError, err)
	}
	tracker := NewBudgetTracker(cfg.Maker.Budget)
	sink, spans, ks := cfg.Maker.TraceSink, cfg.Maker.SpanStarter, cfg.Maker.KillSwitch
	gctx, _, stopGuard := StartGuard(ctx, cfg.Maker.Budget, ks)
	gctx, endRunSpan := startSpan(gctx, spans, "agent.run", map[string]any{"loop": cfg.Maker.Name, "run_id": req.RunID})
	emit := func(ev TraceEvent) { emitTrace(gctx, sink, req.RunID, req.ThreadID, ev) }
	sharedCtx := func(base context.Context, isChecker bool, rev int) context.Context {
		return WithSharedRun(base, SharedRun{
			Tracker: tracker, RunID: req.RunID, ThreadID: req.ThreadID,
			TraceSink: sink, SpanStarter: spans, KillSwitch: ks, IsChecker: isChecker, Revision: rev,
		})
	}
	emit(TraceEvent{Kind: TraceRunStart, Message: cfg.Maker.Name})
	defer func() {
		res.RunID, res.Usage = req.RunID, tracker.Usage()
		if cfg.Maker.Router != nil {
			res.TraceDropped = cfg.Maker.Router.TraceDropped()
		}
		finishTraceRun(ctx, gctx, sink, req.RunID, req.ThreadID, stopGuard, cfg.Maker.TraceRequired, &res)
		endRunSpan(res.Err, runSpanAttrs(cfg.Maker.Name, res))
	}()

	var prevFailed []Verdict
	for rev := 0; ; rev++ {
		if r, err, stopped := checkRunLive(gctx, ks, sink, req.RunID, req.ThreadID, 0); stopped {
			return fail(r, err)
		}
		var failed []Verdict
		var stopVerified bool
		func() {
			revCtx, endRevSpan := startSpan(gctx, spans, "agent.revision", map[string]any{"loop": cfg.Maker.Name, "revision": rev, "is_retry": rev > 0})
			var revErr error
			defer func() { endRevSpan(revErr, nil) }()
			stopWith := func(r StopReason, err error) { revErr, stopVerified = err, true; res = fail(r, err) }

			makerCfg, makerReq := cfg.Maker, req
			if rev > 0 {
				makerCfg.TurnSelector = cmp.Or(cfg.Revision, makerCfg.TurnSelector)
				// Revisions start a fresh conversation (no prior vendor history or thinking blocks)
				// and frame prior verification issues as Untrusted user context.
				makerReq.Messages, makerReq.MessagesProviderKind, makerReq.MessagesProfileID = nil, "", ""
				makerReq.Prompt.Context = append(slices.Clone(req.Prompt.Context), Untrusted{
					Source: "verification-issues/revision-" + strconv.Itoa(rev), Content: formatFailedVerdicts(prevFailed),
				})
			}
			makerRes := RunLoop(sharedCtx(revCtx, false, rev), makerCfg, makerReq)
			res.Artifact, res.Messages, res.ProviderKind, res.ProfileID, res.ContainerID = makerRes.Artifact, makerRes.Messages, makerRes.ProviderKind, makerRes.ProfileID, makerRes.ContainerID
			if makerRes.StopReason != StopCompleted {
				stopWith(makerRes.StopReason, makerRes.Err)
				return
			}
			verifyCtx := sharedCtx(revCtx, true, rev)
			res.Verdicts = nil
			for _, v := range cfg.Verifiers {
				if r, err, stopped := checkRunLive(gctx, ks, sink, req.RunID, req.ThreadID, 0); stopped {
					stopWith(r, err)
					return
				}
				emit(TraceEvent{Kind: TraceVerifyStart, Message: v.Name()})
				vSpanCtx, endVerifySpan := startSpan(verifyCtx, spans, "agent.verify", map[string]any{"loop": cfg.Maker.Name, "verifier": v.Name()})
				verdict, err := v.Verify(vSpanCtx, makerRes.Artifact, cfg.Facts)
				if err != nil {
					outcome := "error"
					if errors.Is(err, ErrCheckerBudgetExhausted) {
						outcome = "budget_exhausted"
					}
					endVerifySpan(err, map[string]any{"outcome": outcome})
					emit(TraceEvent{Kind: TraceVerifyEnd, Message: err.Error(), Details: map[string]any{"verifier": v.Name(), "error": true}})
					r, unverified := classifyVerifyError(gctx, err)
					res.Unverified = unverified
					stopWith(r, fmt.Errorf("verifier %q: %w", v.Name(), err))
					return
				}
				verdict.Verifier = cmp.Or(verdict.Verifier, v.Name())
				vOutcome := "passed"
				if !verdict.Passed {
					vOutcome, failed = "failed", append(failed, verdict)
				}
				endVerifySpan(nil, map[string]any{"verifier": verdict.Verifier, "passed": verdict.Passed, "issues": len(verdict.Issues), "outcome": vOutcome})
				emit(TraceEvent{Kind: TraceVerifyEnd, Message: verdict.Summary, Details: map[string]any{"verifier": verdict.Verifier, "passed": verdict.Passed, "issues": len(verdict.Issues)}})
				res.Verdicts = append(res.Verdicts, verdict)
			}
		}()
		if stopVerified {
			return res
		}
		if len(failed) == 0 {
			res.StopReason = StopCompleted
			if cfg.NeedsGate {
				res.StopReason = StopNeedsApproval
			}
			return res
		}
		if rev >= cfg.Maker.Budget.MaxRevisions {
			res.StopReason = StopVerificationFailed
			return res
		}
		prevFailed = failed
		tracker.RecordRevision()
	}
}

func classifyVerifyError(ctx context.Context, err error) (StopReason, bool) {
	if errors.Is(err, ErrCheckerBudgetExhausted) {
		return StopVerificationFailed, true
	}
	if r, ok := StopReasonFromContext(ctx); ok {
		return r, false
	}
	switch {
	case errors.Is(err, ErrKilled):
		return StopKillSwitched, false
	case errors.Is(err, ErrWallClock):
		return StopTimeout, false
	case errors.Is(err, ErrInterrupted):
		return StopInterrupted, false
	default:
		return StopError, false
	}
}

func formatFailedVerdicts(verdicts []Verdict) string {
	if raw, err := json.Marshal(verdicts); err == nil {
		return string(raw)
	}
	return "verification failed"
}
