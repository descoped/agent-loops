package agentloops

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	llmclient "github.com/descoped/llm-client/go"
)

type BudgetTracker struct {
	mu        sync.Mutex
	budget    Budget
	startedAt time.Time
	usage     Usage
}

func NewBudgetTracker(b Budget) *BudgetTracker {
	return &BudgetTracker{budget: b, startedAt: time.Now()}
}
func (t *BudgetTracker) Budget() Budget { return t.budget }

func (t *BudgetTracker) Usage() Usage {
	t.mu.Lock()
	defer t.mu.Unlock()
	u := t.usage
	u.Duration = time.Since(t.startedAt)
	return u
}

func u64(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

func (t *BudgetTracker) RecordTurn(u *llmclient.TokenUsage) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.usage.Turns++
	if u == nil {
		return 0
	}
	in, out := u64(u.InputTokens), u64(u.OutputTokens)
	t.usage.InputTokens, t.usage.OutputTokens = t.usage.InputTokens+in, t.usage.OutputTokens+out
	t.usage.CachedInputTokens, t.usage.WebSearchRequests = t.usage.CachedInputTokens+u64(u.CachedTokens), t.usage.WebSearchRequests+u64(u.WebSearchRequests)
	return in + out
}

func (t *BudgetTracker) RecordToolCall() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.budget.MaxToolCalls > 0 && t.usage.ToolCalls >= t.budget.MaxToolCalls {
		return false
	}
	t.usage.ToolCalls++
	return true
}

func (t *BudgetTracker) RecordRevision() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.usage.Revisions++
}

func (t *BudgetTracker) RecordMedia(bytes int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if bytes < 0 || t.usage.MediaBytes+bytes > t.budget.EffectiveMaxTotalMediaBytes() {
		return false
	}
	t.usage.MediaBytes += bytes
	return true
}

func (t *BudgetTracker) CheckTurn(isChecker bool) (StopReason, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if capTurns, limited := t.turnCapLocked(isChecker); limited && t.usage.Turns >= capTurns {
		return StopMaxTurns, false
	}
	if capTok, limited := t.tokenCapLocked(isChecker); limited && t.usage.TotalTokens() >= capTok ||
		t.budget.MaxOutputTokens > 0 && t.usage.OutputTokens >= t.budget.MaxOutputTokens ||
		!isChecker && t.budget.MaxWebSearchRequests > 0 && t.usage.WebSearchRequests >= t.budget.MaxWebSearchRequests {
		return StopMaxTokens, false
	}
	return "", true
}

// ClampMaxTokens clamps requested max_tokens against remaining budget before Dispatch.
// prevConversationTokens is the previous turn's input+output tokens for the current conversation (0 on turn 0).
func (t *BudgetTracker) ClampMaxTokens(requested uint32, prevConversationTokens uint64, appendedBytes int, minOutput uint32, isChecker bool) (uint32, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if minOutput == 0 {
		minOutput = 1
	}
	limit := uint64(requested)
	if limit == 0 {
		return 0, false
	}
	if capTok, limited := t.tokenCapLocked(isChecker); limited {
		estIn := prevConversationTokens
		if appendedBytes > 0 {
			estIn += uint64(appendedBytes) / 4
		}
		if t.usage.TotalTokens()+estIn >= capTok {
			return 0, false
		}
		limit = min(limit, capTok-t.usage.TotalTokens()-estIn)
	}
	if t.budget.MaxOutputTokens > 0 {
		if t.usage.OutputTokens >= t.budget.MaxOutputTokens {
			return 0, false
		}
		limit = min(limit, t.budget.MaxOutputTokens-t.usage.OutputTokens)
	}
	if limit < uint64(minOutput) {
		return 0, false
	}
	return uint32(min(limit, math.MaxUint32)), true
}

func (t *BudgetTracker) turnCapLocked(isChecker bool) (int, bool) {
	if t.budget.MaxTurns <= 0 {
		return 0, false
	}
	if isChecker || t.budget.CheckerReserve.Turns <= 0 {
		return t.budget.MaxTurns, true
	}
	return max(0, t.budget.MaxTurns-t.budget.CheckerReserve.Turns), true
}

func (t *BudgetTracker) tokenCapLocked(isChecker bool) (uint64, bool) {
	if t.budget.MaxTotalTokens == 0 {
		return 0, false
	}
	if isChecker || t.budget.CheckerReserve.Tokens == 0 {
		return t.budget.MaxTotalTokens, true
	}
	if t.budget.CheckerReserve.Tokens >= t.budget.MaxTotalTokens {
		return 0, true
	}
	return t.budget.MaxTotalTokens - t.budget.CheckerReserve.Tokens, true
}

func StopReasonFromContext(ctx context.Context) (StopReason, bool) {
	if ctx == nil || ctx.Err() == nil {
		return "", false
	}
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, ErrKilled):
		return StopKillSwitched, true
	case errors.Is(cause, ErrWallClock):
		return StopTimeout, true
	default:
		return StopInterrupted, true
	}
}

func CheckKillSwitch(ctx context.Context, ks KillSwitch) (KillStatus, bool) {
	if ks == nil {
		return KillStatus{}, false
	}
	st, err := ks.Check(ctx)
	if err != nil {
		return KillStatus{Halted: true, Reason: "kill switch check failed: " + err.Error()}, true
	}
	return st, st.Halted
}

// StartGuard applies MaxWallClock (ErrWallClock) and polls KillSwitch (ErrKilled on halt or error).
func StartGuard(ctx context.Context, b Budget, ks KillSwitch) (context.Context, context.CancelCauseFunc, func()) {
	guardCtx, cancelTimeout := ctx, func() {}
	if b.MaxWallClock > 0 {
		guardCtx, cancelTimeout = context.WithTimeoutCause(guardCtx, b.MaxWallClock.Std(), ErrWallClock)
	}
	guardCtx, cancelCause := context.WithCancelCause(guardCtx)
	var wg sync.WaitGroup
	stopCh := make(chan struct{})
	if ks != nil {
		wg.Go(func() {
			ticker := time.NewTicker(b.EffectiveKillSwitchPoll())
			defer ticker.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-guardCtx.Done():
					return
				case <-ticker.C:
					if _, halted := CheckKillSwitch(guardCtx, ks); halted {
						cancelCause(ErrKilled)
						return
					}
				}
			}
		})
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(stopCh)
			cancelCause(nil)
			wg.Wait()
			cancelTimeout()
		})
	}
	return guardCtx, cancelCause, stop
}

func EffectiveToolTimeout(ctx context.Context, b Budget) time.Duration {
	timeout := b.ToolTimeout.Std()
	if dl, ok := ctx.Deadline(); ok {
		if rem := max(0, time.Until(dl)); timeout == 0 || rem < timeout {
			return rem
		}
	}
	return timeout
}

func FlushTrace(ctx context.Context, sink TraceSink) error {
	if sink == nil {
		return nil
	}
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return sink.Close(flushCtx)
}

type SharedRun struct {
	Tracker     *BudgetTracker
	RunID       string
	ThreadID    string
	TraceSink   TraceSink
	SpanStarter SpanStarter
	KillSwitch  KillSwitch
	IsChecker   bool
	Revision    int
}

type sharedRunKey struct{}

func WithSharedRun(ctx context.Context, sr SharedRun) context.Context {
	return context.WithValue(ctx, sharedRunKey{}, sr)
}

func SharedRunFromContext(ctx context.Context) (SharedRun, bool) {
	if ctx == nil {
		return SharedRun{}, false
	}
	sr, ok := ctx.Value(sharedRunKey{}).(SharedRun)
	return sr, ok
}

func startSpan(ctx context.Context, ss SpanStarter, name string, attrs map[string]any) (context.Context, func(error, map[string]any)) {
	if ss != nil {
		if sctx, end := ss.StartSpan(ctx, name, attrs); end != nil {
			if sctx != nil {
				return sctx, end
			}
			return ctx, end
		}
	}
	return ctx, func(error, map[string]any) {}
}
