package agentloops

import (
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

// ResolvedRoute binds a role or model alias to its canonical model, profile, spec, and provider.
type ResolvedRoute struct {
	CanonicalModel string
	ProfileID      string
	ProviderKind   llmclient.ProviderKind
	Spec           llmclient.ModelSpec
	Provider       llmclient.LlmProvider
}

// Router resolves roles/aliases fail-closed and dispatches with bounded failover.
type Router struct {
	cfg       RouterConfig
	providers map[string]llmclient.LlmProvider
	creds     map[string]*llmclient.ProviderCredential
	sink      TraceSink
	runID     string
	obs       *routerObserver
	closeOnce sync.Once
	closeErr  error
}

// NewRouter constructs providers via llmclient.CreateProvider and validates all routes fail-closed.
func NewRouter(cfg RouterConfig, creds map[string]*llmclient.ProviderCredential, sink TraceSink, runID string) (*Router, error) {
	if err := validateRouterConfig(cfg); err != nil {
		return nil, err
	}
	r := &Router{cfg: cfg, providers: make(map[string]llmclient.LlmProvider, len(cfg.Profiles)), sink: sink, runID: runID}
	if sink != nil {
		r.obs = newRouterObserver(sink, runID)
	}
	for _, p := range cfg.Profiles {
		cred := creds[p.ID()]
		if cred == nil && !p.AllowsAuthless() {
			_ = r.Close()
			return nil, fmt.Errorf("missing credential for profile %q", p.ID())
		}
		opts := llmclient.DefaultClientOptions()
		opts.UnaryDeadline = cfg.ProfileOptions[p.ID()].UnaryDeadline.Std()
		if r.obs != nil {
			opts.Observer = r.obs
		}
		prov, err := llmclient.CreateProvider(p, cred, opts)
		if err != nil {
			_ = r.Close()
			return nil, fmt.Errorf("create provider %q: %w", p.ID(), err)
		}
		r.providers[p.ID()] = prov
	}
	if err := r.validateStartup(); err != nil {
		_ = r.Close()
		return nil, err
	}
	r.creds = make(map[string]*llmclient.ProviderCredential, len(cfg.Profiles))
	for _, p := range cfg.Profiles {
		if c := creds[p.ID()]; c != nil {
			r.creds[p.ID()] = c
		}
	}
	return r, nil
}

// NewRouterFromProviders builds a Router over pre-built providers using identical startup validation.
func NewRouterFromProviders(cfg RouterConfig, providers map[string]llmclient.LlmProvider, sink TraceSink, runID string) (*Router, error) {
	if err := validateRouterConfig(cfg); err != nil {
		return nil, err
	}
	r := &Router{cfg: cfg, providers: make(map[string]llmclient.LlmProvider, len(cfg.Profiles)), sink: sink, runID: runID}
	for _, p := range cfg.Profiles {
		if providers[p.ID()] == nil {
			return nil, fmt.Errorf("missing provider for profile %q", p.ID())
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
			if role.RequireToolUse && !res.Provider.CapabilitiesFor(res.CanonicalModel).Has(llmclient.CapabilityToolUse) {
				return fmt.Errorf("role %q target %q lacks tool_use capability", name, target)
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
	return ResolvedRoute{route.CanonicalModel, route.ProfileID, kind, r.cfg.Catalog[si], r.providers[route.ProfileID]}, nil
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

// CheckerRole returns the configured checker role name (default "checker").
func (r *Router) CheckerRole() string { return r.cfg.EffectiveCheckerRole() }

// DistinctCheckerEnabled reports whether Maker != Checker role enforcement is active.
func (r *Router) DistinctCheckerEnabled() bool { return r.cfg.DistinctCheckerEnabled() }

// DispatchRole dispatches req to role (or direct model/alias) with bounded failover.
func (r *Router) DispatchRole(ctx context.Context, role string, req llmclient.LlmRequest, turnIndex int) (*llmclient.LlmResponse, llmclient.ProviderKind, error) {
	candidates, err := r.resolveCandidates(role, "", "")
	if err != nil {
		return nil, "", err
	}
	if turnIndex > 0 && len(candidates) > 1 {
		primary := candidates[0]
		filtered := []ResolvedRoute{primary}
		for _, fb := range candidates[1:] {
			if sameFamily(fb, primary.ProviderKind, primary.ProfileID) {
				filtered = append(filtered, fb)
			}
		}
		candidates = filtered
	}
	resp, route, err := r.dispatchCandidates(ctx, candidates, req, turnIndex)
	return resp, route.ProviderKind, err
}

func (r *Router) dispatchCandidates(ctx context.Context, candidates []ResolvedRoute, req llmclient.LlmRequest, turnIndex int) (*llmclient.LlmResponse, ResolvedRoute, error) {
	primary := candidates[0]
	req.Model = primary.CanonicalModel
	resp, err := primary.Provider.Dispatch(ctx, req)
	kind, ok := failoverKind(err)
	if err == nil || !ok || len(candidates) == 1 {
		return resp, primary, err
	}
	prev, lastErr := primary, err
	for _, fb := range candidates[1:] {
		if r.sink != nil {
			_ = r.sink.Emit(ctx, TraceEvent{
				RunID: r.runID, TurnIndex: turnIndex, Kind: TraceRouteFallback, Timestamp: time.Now().UTC(), Model: fb.CanonicalModel, ProviderKind: fb.ProviderKind,
				Details: map[string]any{"from_model": prev.CanonicalModel, "from_profile": prev.ProfileID, "to_model": fb.CanonicalModel, "to_profile": fb.ProfileID, "error_kind": string(kind)},
			})
		}
		req.Model = fb.CanonicalModel
		if resp, err = fb.Provider.Dispatch(ctx, req); err == nil {
			return resp, fb, nil
		}
		prev, lastErr = fb, err
		if kind, ok = failoverKind(err); !ok {
			return nil, fb, err
		}
	}
	return nil, prev, lastErr
}

func failoverKind(err error) (llmclient.LlmProviderErrorKind, bool) {
	var perr *llmclient.LlmProviderError
	if !errors.As(err, &perr) {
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
			if c != nil {
				errs = append(errs, c.Close())
			}
		}
		r.closeErr = errors.Join(errs...)
	})
	return r.closeErr
}

type routerObserver struct {
	sync.RWMutex
	sink    TraceSink
	runID   string
	ch      chan TraceEvent
	dropped atomic.Uint64
	closed  bool
	done    chan struct{}
}

func newRouterObserver(sink TraceSink, runID string) *routerObserver {
	o := &routerObserver{sink: sink, runID: runID, ch: make(chan TraceEvent, 256), done: make(chan struct{})}
	go func() {
		defer close(o.done)
		for ev := range o.ch {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = o.sink.Emit(ctx, ev)
			cancel()
		}
	}()
	return o
}

func (o *routerObserver) enqueue(ev TraceEvent) {
	o.RLock()
	defer o.RUnlock()
	if !o.closed {
		select {
		case o.ch <- ev:
			return
		default:
		}
	}
	o.dropped.Add(1)
}

func (o *routerObserver) close() {
	o.Lock()
	if !o.closed {
		o.closed = true
		close(o.ch)
	}
	o.Unlock()
	<-o.done
}

func (o *routerObserver) OnAttemptEnd(ev llmclient.AttemptEndEvent) {
	o.enqueue(TraceEvent{
		RunID: o.runID, Kind: TraceLlmAttempt, Timestamp: time.Now().UTC(),
		Details: map[string]any{"call_id": ev.CallID, "operation": string(ev.Operation), "attempt": ev.Attempt, "http_status": ev.HTTPStatus, "duration_ms": ev.DurationMs, "safe_headers": maps.Clone(ev.SafeHeaders), "retry": ev.Retry},
	})
}

func (o *routerObserver) OnCallEnd(ev llmclient.CallEndEvent) {
	var u *Usage
	if ev.Usage != nil {
		u = &Usage{InputTokens: ev.Usage.InputTokens, CachedInputTokens: ev.Usage.CachedTokens, OutputTokens: ev.Usage.OutputTokens}
	}
	o.enqueue(TraceEvent{
		RunID: o.runID, Kind: TraceLlmCall, Timestamp: time.Now().UTC(), Model: ev.Model, ProviderKind: ev.ProviderKind, Usage: u,
		Details: map[string]any{"call_id": ev.CallID, "operation": string(ev.Operation), "provider": ev.Provider, "outcome": string(ev.Outcome), "duration_ms": ev.DurationMs, "attempts": ev.Attempts, "ttft_ms": ev.TTFTMs, "error_kind": string(ev.ErrorKind), "timeout_phase": string(ev.TimeoutPhase)},
	})
}
