package agentloops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	llmclient "github.com/descoped/llm-client/go"
)

// ResolvedRoute binds a role or model alias to its canonical model, profile, spec, provider, and chat.
type ResolvedRoute struct {
	CanonicalModel string
	ProfileID      string
	ProviderKind   llmclient.ProviderKind
	Spec           llmclient.ModelSpec
	Provider       llmclient.Provider
	Chat           llmclient.Chat
}

// Router resolves roles/aliases fail-closed and dispatches with bounded failover.
type Router struct {
	cfg       RouterConfig
	providers map[string]llmclient.Provider
	creds     map[string]*llmclient.ProviderCredential
	sink      TraceSink
	runID     string
	obs       *routerObserver
	closeOnce sync.Once
	closeErr  error
}

// NewRouter constructs providers via llmclient.CreateProvider and validates all routes fail-closed.
// Passing nil sink and empty runID creates a process-wide reusable Router whose per-run
// RunID, ThreadID, and TraceSink are resolved from SharedRunFromContext on each call.
func NewRouter(cfg RouterConfig, creds map[string]*llmclient.ProviderCredential, sink TraceSink, runID string) (*Router, error) {
	if err := validateRouterConfig(cfg); err != nil {
		return nil, err
	}
	r := &Router{cfg: cfg, providers: make(map[string]llmclient.Provider, len(cfg.Profiles)), sink: sink, runID: runID, obs: &routerObserver{sink: sink, runID: runID, ext: cfg.Observer}}
	ok := false
	defer func() {
		if !ok {
			_ = r.Close()
		}
	}()
	for _, p := range cfg.Profiles {
		cred := creds[p.ID()]
		if cred == nil && !p.AllowsAuthless() {
			return nil, fmt.Errorf("missing credential for profile %q", p.ID())
		}
		opts, po := llmclient.DefaultClientOptions(), cfg.ProfileOptions[p.ID()]
		opts.UnaryDeadline, opts.AwaitingResponse, opts.StreamIdle = cmp.Or(po.UnaryDeadline.Std(), opts.UnaryDeadline), cmp.Or(po.AwaitingResponse.Std(), opts.AwaitingResponse), cmp.Or(po.StreamIdle.Std(), opts.StreamIdle)
		opts.RetryPolicy, opts.Limiter, opts.Observer = cmp.Or(po.RetryPolicy, opts.RetryPolicy), po.Limiter, r.obs
		opts.TrustAnchorsPEM, opts.ClientIdentity, opts.TraceContext = po.TrustAnchorsPEM, po.ClientIdentity, cfg.TraceContext
		prov, err := llmclient.CreateProvider(p, cred, opts)
		if err != nil {
			return nil, fmt.Errorf("create provider %q: %w", p.ID(), err)
		}
		r.providers[p.ID()] = prov
	}
	if err := r.validateStartup(); err != nil {
		return nil, err
	}
	r.creds = make(map[string]*llmclient.ProviderCredential, len(cfg.Profiles))
	for _, p := range cfg.Profiles {
		if c := creds[p.ID()]; c != nil {
			r.creds[p.ID()] = c
		}
	}
	ok = true
	return r, nil
}

// NewRouterFromProviders builds a Router over pre-built providers using identical startup validation.
func NewRouterFromProviders(cfg RouterConfig, providers map[string]llmclient.Provider, sink TraceSink, runID string) (*Router, error) {
	if err := validateRouterConfig(cfg); err != nil {
		return nil, err
	}
	if cfg.Observer != nil || cfg.TraceContext != nil || len(cfg.ProfileOptions) > 0 {
		return nil, errors.New("NewRouterFromProviders cannot apply Observer, TraceContext or ProfileOptions; configure them when constructing providers")
	}
	r := &Router{cfg: cfg, providers: make(map[string]llmclient.Provider, len(cfg.Profiles)), sink: sink, runID: runID}
	for _, p := range cfg.Profiles {
		if providers[p.ID()] == nil {
			return nil, fmt.Errorf("missing provider for profile %q", p.ID())
		}
		if got := providers[p.ID()].Kind(); got != p.Kind() {
			return nil, fmt.Errorf("profile %q is of kind %q but its provider is of kind %q", p.ID(), p.Kind(), got)
		}
		r.providers[p.ID()] = providers[p.ID()]
	}
	if err := r.validateStartup(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Router) validateStartup() error {
	if err := llmclient.RefuseAmbiguousRoutes(r.cfg.Catalog, r.cfg.Profiles); err != nil {
		return fmt.Errorf("ambiguous routes: %w", err)
	}
	roleModels := make(map[string][]string, len(r.cfg.Roles))
	for _, name := range slices.Sorted(maps.Keys(r.cfg.Roles)) {
		role := r.cfg.Roles[name]
		for _, target := range append([]string{role.Target}, role.Fallback...) {
			res, err := r.resolveDirect(target)
			if err != nil {
				return fmt.Errorf("role %q target %q: %w", name, target, err)
			}
			if role.ReasoningEffort != "" && len(res.Spec.SupportedReasoning) > 0 && !slices.Contains(res.Spec.SupportedReasoning, role.ReasoningEffort) {
				return fmt.Errorf("role %q target %q does not support reasoning %q", name, target, role.ReasoningEffort)
			}
			if res.Spec.MaxOutput > 0 && role.MaxTokens > 0 && uint64(role.MaxTokens) > res.Spec.MaxOutput {
				return fmt.Errorf("role %q max_tokens %d exceeds target %q max_output %d", name, role.MaxTokens, target, res.Spec.MaxOutput)
			}
			caps := res.Chat.Capabilities()
			if role.RequireToolUse && !caps.Has(llmclient.CapabilityToolUse) {
				return fmt.Errorf("role %q target %q lacks tool_use capability", name, target)
			}
			if role.Stream && !caps.Has(llmclient.CapabilityStreaming) {
				return fmt.Errorf("role %q target %q lacks streaming capability", name, target)
			}
			roleModels[name] = append(roleModels[name], res.CanonicalModel)
		}
	}
	if !r.cfg.DistinctCheckerEnabled() {
		return nil
	}
	authoring := map[string]struct{}{}
	for i, ar := range append([]string{r.cfg.EffectiveMakerRole()}, r.cfg.AuthoringRoles...) {
		models, ok := roleModels[ar]
		if !ok && i > 0 {
			return fmt.Errorf("authoring role %q not found in roles", ar)
		}
		for _, m := range models {
			authoring[m] = struct{}{}
		}
	}
	// Single-role routers without a default "checker" role are allowed; an explicitly named checker_role must exist.
	checkerRole := r.cfg.EffectiveCheckerRole()
	checkerModels, hasChecker := roleModels[checkerRole]
	if !hasChecker && strings.TrimSpace(r.cfg.CheckerRole) != "" {
		return fmt.Errorf("checker role %q not found in roles", checkerRole)
	}
	for _, m := range checkerModels {
		if _, dup := authoring[m]; dup {
			return fmt.Errorf("checker role %q shares canonical model %q with authoring role", checkerRole, m)
		}
	}
	return nil
}

func (r *Router) resolveDirect(modelOrAlias string) (ResolvedRoute, error) {
	route, err := llmclient.ResolveModelRoute(modelOrAlias, r.cfg.Catalog, r.cfg.Profiles)
	if err != nil {
		return ResolvedRoute{}, err
	}
	pi := slices.IndexFunc(r.cfg.Profiles, func(p *llmclient.ProviderProfile) bool { return p.ID() == route.ProfileID })
	if pi < 0 {
		return ResolvedRoute{}, fmt.Errorf("profile %q not configured", route.ProfileID)
	}
	kind := r.cfg.Profiles[pi].Kind()
	si := slices.IndexFunc(r.cfg.Catalog, func(s llmclient.ModelSpec) bool {
		return s.Provider == kind.CatalogProvider() && s.ID == route.CanonicalModel
	})
	if si < 0 {
		return ResolvedRoute{}, fmt.Errorf("model spec %q/%q missing", kind.CatalogProvider(), route.CanonicalModel)
	}
	prov := r.providers[route.ProfileID]
	chat, ok := prov.Chat()
	if !ok {
		return ResolvedRoute{}, fmt.Errorf("profile %q (%q) does not support chat", route.ProfileID, kind)
	}
	return ResolvedRoute{route.CanonicalModel, route.ProfileID, kind, r.cfg.Catalog[si], prov, chat}, nil
}

func (r *Router) resolveCandidates(roleOrModel string, kind llmclient.ProviderKind, profileID string) ([]ResolvedRoute, error) {
	targets := []string{roleOrModel}
	if role, ok := r.cfg.Roles[roleOrModel]; ok {
		targets = append([]string{role.Target}, role.Fallback...)
	}
	out := make([]ResolvedRoute, 0, len(targets))
	for i, t := range targets {
		res, err := r.resolveDirect(t)
		if err != nil {
			if i == 0 {
				return nil, err
			}
			continue
		}
		if kind == "" || sameFamily(res, kind, profileID) {
			out = append(out, res)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no candidate for %q matches active provider (%q/%q)", roleOrModel, kind, profileID)
	}
	return out, nil
}

func sameFamily(r ResolvedRoute, kind llmclient.ProviderKind, profileID string) bool {
	return r.ProviderKind == kind && (kind != llmclient.ProviderKindOpenAICompatible || r.ProfileID == profileID)
}

// Resolve maps a configured role name (via its primary Target) or direct model/alias to a ResolvedRoute.
func (r *Router) Resolve(roleOrModel string) (ResolvedRoute, error) {
	if role, ok := r.cfg.Roles[roleOrModel]; ok {
		return r.resolveDirect(role.Target)
	}
	return r.resolveDirect(roleOrModel)
}

// RoleConfig returns the configured RoleConfig for role, if defined.
func (r *Router) RoleConfig(role string) (RoleConfig, bool) {
	rc, ok := r.cfg.Roles[role]
	return rc, ok
}

// Profiles returns a shallow copy of the router's configured provider profiles.
func (r *Router) Profiles() []*llmclient.ProviderProfile { return slices.Clone(r.cfg.Profiles) }

// Catalog returns a copy of the router's configured model catalog.
func (r *Router) Catalog() []llmclient.ModelSpec {
	out := slices.Clone(r.cfg.Catalog)
	for i := range out {
		out[i].Aliases = slices.Clone(out[i].Aliases)
		out[i].SupportedReasoning = slices.Clone(out[i].SupportedReasoning)
	}
	return out
}

// Provider returns the Provider bound to profileID, if configured.
// Intended for read-only introspection (such as health.ReconcileRouter); calling
// Chat/Dispatch directly on the returned provider bypasses Router failover,
// budgets, kill switch, and trace attribution.
func (r *Router) Provider(profileID string) (llmclient.Provider, bool) {
	p, ok := r.providers[profileID]
	return p, ok
}

// Roles returns a copy of the router's configured role definitions.
func (r *Router) Roles() map[string]RoleConfig {
	out := make(map[string]RoleConfig, len(r.cfg.Roles))
	for k, v := range r.cfg.Roles {
		v.Fallback = slices.Clone(v.Fallback)
		out[k] = v
	}
	return out
}

// CheckerRole returns the configured checker role name (default "checker").
func (r *Router) CheckerRole() string { return r.cfg.EffectiveCheckerRole() }

// DistinctCheckerEnabled reports whether Maker != Checker role enforcement is active.
func (r *Router) DistinctCheckerEnabled() bool { return r.cfg.DistinctCheckerEnabled() }

// DispatchRole dispatches req to role (or direct model/alias) with bounded failover.
func (r *Router) DispatchRole(ctx context.Context, role string, req llmclient.LlmRequest, turnIndex int) (*llmclient.LlmResponse, llmclient.ProviderKind, error) {
	return r.dispatchRole(ctx, role, req, turnIndex, false, nil)
}

// DispatchRoleStream streams req to role (or direct model/alias) with pre-first-chunk failover.
func (r *Router) DispatchRoleStream(ctx context.Context, role string, req llmclient.LlmRequest, turnIndex int, onChunk func(llmclient.StreamingChunk)) (*llmclient.LlmResponse, llmclient.ProviderKind, error) {
	return r.dispatchRole(ctx, role, req, turnIndex, true, onChunk)
}

func (r *Router) dispatchRole(ctx context.Context, role string, req llmclient.LlmRequest, turnIndex int, stream bool, onChunk func(llmclient.StreamingChunk)) (*llmclient.LlmResponse, llmclient.ProviderKind, error) {
	candidates, err := r.resolveCandidates(role, "", "")
	if err != nil {
		return nil, "", err
	}
	if turnIndex > 0 && len(candidates) > 1 {
		p := candidates[0]
		candidates = slices.DeleteFunc(candidates, func(fb ResolvedRoute) bool { return !sameFamily(fb, p.ProviderKind, p.ProfileID) })
	}
	resp, route, err := r.dispatchCandidates(ctx, candidates, req, turnIndex, stream, onChunk)
	return resp, route.ProviderKind, err
}

func (r *Router) dispatchCandidates(ctx context.Context, candidates []ResolvedRoute, req llmclient.LlmRequest, turnIndex int, stream bool, onChunk func(llmclient.StreamingChunk)) (*llmclient.LlmResponse, ResolvedRoute, error) {
	var prev ResolvedRoute
	var lastErr error
	var quotaProfiles map[string]struct{}
	sink, runID, threadID := resolveTraceTarget(ctx, r.sink, r.runID)
	for i, c := range candidates {
		if _, exhausted := quotaProfiles[c.ProfileID]; exhausted {
			continue
		}
		if lastErr != nil && sink != nil {
			_ = sink.Emit(ctx, TraceEvent{
				RunID: runID, ThreadID: threadID, TurnIndex: turnIndex, Kind: TraceRouteFallback, Timestamp: time.Now().UTC(), Model: c.CanonicalModel, ProviderKind: c.ProviderKind,
				Details: fallbackDetails(prev, c, lastErr),
			})
		}
		candReq := req
		if i > 0 && !sameFamily(c, candidates[0].ProviderKind, candidates[0].ProfileID) {
			candReq.ProviderOptions = nil
		}
		candReq.Model = c.CanonicalModel
		resp, emitted, err := dispatchOne(ctx, c.Chat, candReq, stream, onChunk)
		if err == nil {
			return resp, c, nil
		}
		prev, lastErr = c, err
		if perr, ok := errors.AsType[*llmclient.LlmProviderError](err); ok && perr.Kind == llmclient.ErrKindRateLimited && perr.RateLimitReason == llmclient.RateLimitReasonQuota {
			if quotaProfiles == nil {
				quotaProfiles = map[string]struct{}{}
			}
			quotaProfiles[c.ProfileID] = struct{}{}
		}
		if _, ok := failoverKind(err); emitted || !ok {
			return nil, c, err
		}
	}
	return nil, prev, lastErr
}

func fallbackDetails(prev, next ResolvedRoute, err error) map[string]any {
	kind, _ := failoverKind(err)
	d := map[string]any{"from_model": prev.CanonicalModel, "from_profile": prev.ProfileID, "to_model": next.CanonicalModel, "to_profile": next.ProfileID, "error_kind": string(kind)}
	if perr, ok := errors.AsType[*llmclient.LlmProviderError](err); ok {
		if perr.RateLimitReason != "" {
			d["rate_limit_reason"] = string(perr.RateLimitReason)
		}
		if perr.RetryAfterSeconds != nil {
			d["retry_after_seconds"] = *perr.RetryAfterSeconds
		}
		if perr.Status != 0 {
			d["http_status"] = perr.Status
		}
		if perr.Phase != "" {
			d["timeout_phase"] = string(perr.Phase)
		}
	}
	return d
}

func resolveTraceTarget(ctx context.Context, defSink TraceSink, defRunID string) (TraceSink, string, string) {
	sr, _ := SharedRunFromContext(ctx)
	return cmp.Or(sr.TraceSink, defSink), cmp.Or(sr.RunID, defRunID), sr.ThreadID
}

func dispatchOne(ctx context.Context, chat llmclient.Chat, req llmclient.LlmRequest, stream bool, onChunk func(llmclient.StreamingChunk)) (*llmclient.LlmResponse, bool, error) {
	if !stream {
		resp, err := chat.Dispatch(ctx, req)
		return resp, false, err
	}
	cs, err := chat.DispatchStream(ctx, req)
	if err != nil {
		return nil, false, err
	}
	emitted := false
	resp, err := llmclient.CollectStream(cs, func(chunk llmclient.StreamingChunk) {
		emitted = true
		if onChunk != nil {
			onChunk(chunk)
		}
	})
	return resp, emitted, err
}

func failoverKind(err error) (llmclient.LlmProviderErrorKind, bool) {
	perr, ok := errors.AsType[*llmclient.LlmProviderError](err)
	if !ok {
		return "", false
	}
	switch perr.Kind {
	case llmclient.ErrKindRateLimited, llmclient.ErrKindTransient, llmclient.ErrKindUpstreamTimeout, llmclient.ErrKindHTTP:
		return perr.Kind, true
	case llmclient.ErrKindCancelled, llmclient.ErrKindConfiguration, llmclient.ErrKindCapabilityUnsupported,
		llmclient.ErrKindContextExceeded, llmclient.ErrKindFiltered, llmclient.ErrKindStatus, llmclient.ErrKindParse, llmclient.ErrKindInternal:
		return perr.Kind, false
	}
	return perr.Kind, false
}

// TraceDropped returns the number of observer trace events dropped due to a full channel buffer.
func (r *Router) TraceDropped() uint64 {
	if r.obs == nil {
		return 0
	}
	return r.obs.dropped.Load()
}

// Close stops and drains the observer goroutine, closes all providers, and wipes all owned credentials.
func (r *Router) Close() error {
	r.closeOnce.Do(func() {
		if r.obs != nil {
			r.obs.close()
		}
		var errs []error
		for _, p := range r.providers {
			errs = append(errs, p.Close())
		}
		for _, c := range r.creds {
			errs = append(errs, c.Close())
		}
		r.closeErr = errors.Join(errs...)
	})
	return r.closeErr
}

type queuedTrace struct {
	sink TraceSink
	ev   TraceEvent
}

type routerObserver struct {
	mu      sync.Mutex
	sink    TraceSink
	runID   string
	ext     llmclient.LlmObserver
	ch      chan queuedTrace
	dropped atomic.Uint64
	closed  bool
	done    chan struct{}
}

func (o *routerObserver) enqueue(sink TraceSink, ev TraceEvent) {
	if sink == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		o.dropped.Add(1)
		return
	}
	if o.ch == nil {
		ch, done := make(chan queuedTrace, 256), make(chan struct{})
		o.ch, o.done = ch, done
		go func() {
			defer close(done)
			for item := range ch {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = item.sink.Emit(ctx, item.ev)
				cancel()
			}
		}()
	}
	select {
	case o.ch <- queuedTrace{sink: sink, ev: ev}:
	default:
		o.dropped.Add(1)
	}
}

func (o *routerObserver) close() {
	o.mu.Lock()
	already, done := o.closed, o.done
	if !already {
		o.closed = true
		if o.ch != nil {
			close(o.ch)
		}
	}
	o.mu.Unlock()
	if !already && done != nil {
		<-done
	}
}

func (o *routerObserver) emit(ctx context.Context, ev TraceEvent) {
	sr, _ := SharedRunFromContext(ctx)
	ev.RunID, ev.ThreadID = cmp.Or(sr.RunID, o.runID), sr.ThreadID
	if sr.TraceSink != nil {
		emitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = sr.TraceSink.Emit(emitCtx, ev)
		cancel()
		return
	}
	o.enqueue(o.sink, ev)
}

func (o *routerObserver) callExt(fn func()) {
	defer func() {
		if recover() != nil {
			o.dropped.Add(1)
		}
	}()
	fn()
}

func (o *routerObserver) OnAttemptEnd(ctx context.Context, ev llmclient.AttemptEndEvent) {
	if o.ext != nil {
		o.callExt(func() { o.ext.OnAttemptEnd(ctx, ev) })
	}
	o.emit(ctx, TraceEvent{
		Kind: TraceLlmAttempt, Timestamp: time.Now().UTC(), Model: ev.Model, ProviderKind: ev.ProviderKind,
		Details: map[string]any{"call_id": ev.CallID, "operation": string(ev.Operation), "provider": ev.Provider, "attempt": ev.Attempt, "http_status": ev.HTTPStatus, "duration_ms": ev.DurationMs, "queued_ms": ev.QueuedMs, "safe_headers": maps.Clone(ev.SafeHeaders), "retry": ev.Retry},
	})
}

func (o *routerObserver) OnCallEnd(ctx context.Context, ev llmclient.CallEndEvent) {
	if o.ext != nil {
		o.callExt(func() { o.ext.OnCallEnd(ctx, ev) })
	}
	var u *Usage
	if ev.Usage != nil {
		u = &Usage{InputTokens: u64(ev.Usage.InputTokens), CachedInputTokens: u64(ev.Usage.CachedTokens), OutputTokens: u64(ev.Usage.OutputTokens), WebSearchRequests: u64(ev.Usage.WebSearchRequests)}
	}
	o.emit(ctx, TraceEvent{
		Kind: TraceLlmCall, Timestamp: time.Now().UTC(), Model: ev.Model, ProviderKind: ev.ProviderKind, Usage: u,
		Details: map[string]any{"call_id": ev.CallID, "operation": string(ev.Operation), "provider": ev.Provider, "outcome": string(ev.Outcome), "duration_ms": ev.DurationMs, "attempts": ev.Attempts, "ttft_ms": ev.TTFTMs, "error_kind": string(ev.ErrorKind), "timeout_phase": string(ev.TimeoutPhase)},
	})
}
