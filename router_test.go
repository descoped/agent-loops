package agentloops_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/store"
	llmclient "github.com/descoped/llm-client/go"
)

type stubProvider struct {
	llmclient.NoCalls
	name       string
	kind       llmclient.ProviderKind
	caps       llmclient.ChatCapabilitySet
	minOut     uint32
	mu         sync.Mutex
	calls      []llmclient.LlmRequest
	handler    func(ctx context.Context, req llmclient.LlmRequest, callIdx int) (*llmclient.LlmResponse, error)
	closed     atomic.Bool
	closeCount atomic.Int32
}

func newStubProvider(name string, kind llmclient.ProviderKind, caps ...llmclient.ChatCapability) *stubProvider {
	if len(caps) == 0 {
		caps = []llmclient.ChatCapability{
			llmclient.CapabilityToolUse,
			llmclient.CapabilityStructuredOutputs,
		}
	}
	return &stubProvider{name: name, kind: kind, caps: llmclient.NewChatCapabilitySet(caps...), minOut: 1}
}

func (p *stubProvider) Name() string                              { return p.name }
func (p *stubProvider) Kind() llmclient.ProviderKind              { return p.kind }
func (p *stubProvider) AuthMode() llmclient.ProviderAuthMode      { return llmclient.AuthModeUnspecified }
func (p *stubProvider) Chat() (llmclient.Chat, bool)              { return p, true }
func (p *stubProvider) Capabilities() llmclient.ChatCapabilitySet { return p.caps.Clone() }
func (p *stubProvider) MinOutputTokens() uint32                   { return p.minOut }
func (p *stubProvider) Close() error {
	p.closed.Store(true)
	p.closeCount.Add(1)
	return nil
}
func (p *stubProvider) ListModels(_ context.Context) ([]llmclient.ModelInfo, error) {
	return nil, nil
}
func (p *stubProvider) DispatchStream(_ context.Context, _ llmclient.LlmRequest) (*llmclient.ChunkStream, error) {
	return nil, llmclient.NewCapabilityUnsupportedError(llmclient.CapabilityStreaming)
}
func (p *stubProvider) Dispatch(ctx context.Context, req llmclient.LlmRequest) (*llmclient.LlmResponse, error) {
	p.mu.Lock()
	idx := len(p.calls)
	p.calls = append(p.calls, req)
	fn := p.handler
	p.mu.Unlock()
	if p.closed.Load() {
		return nil, llmclient.NewConfigurationError("provider closed")
	}
	if fn == nil {
		return &llmclient.LlmResponse{
			Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "ok"}},
			FinishReason: llmclient.FinishReasonEndTurn{},
			Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(10), OutputTokens: u64Ptr(5)},
			ModelID:      req.Model,
		}, nil
	}
	return fn(ctx, req, idx)
}
func (p *stubProvider) recordedCalls() []llmclient.LlmRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]llmclient.LlmRequest, len(p.calls))
	copy(out, p.calls)
	return out
}

type memTraceSink struct {
	mu       sync.Mutex
	events   []agentloops.TraceEvent
	closed   atomic.Bool
	closeErr error
	emitHook func(ctx context.Context, ev agentloops.TraceEvent) error
}

func (s *memTraceSink) Emit(ctx context.Context, ev agentloops.TraceEvent) error {
	if s.emitHook != nil {
		if err := s.emitHook(ctx, ev); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	return nil
}
func (s *memTraceSink) Close(_ context.Context) error {
	s.closed.Store(true)
	return s.closeErr
}
func (s *memTraceSink) snapshot() []agentloops.TraceEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]agentloops.TraceEvent, len(s.events))
	copy(out, s.events)
	return out
}

func mustProfile(t *testing.T, p llmclient.ProviderProfileParams) *llmclient.ProviderProfile {
	t.Helper()
	prof, err := llmclient.NewProviderProfile(p)
	if err != nil {
		t.Fatalf("NewProviderProfile(%q): %v", p.ID, err)
	}
	return prof
}

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

func TestNewRouterWithLoopbackObserverAndCloseWipesCreds(t *testing.T) {
	const secretKey = "sk-test-secret-do-not-leak-98765"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secretKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "req-ada-1")
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-1",
			"model":"ada-model",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hello from loopback"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}
		}`))
	}))
	defer srv.Close()

	prof := mustProfile(t, llmclient.ProviderProfileParams{
		ID:      "local-oai",
		Kind:    llmclient.ProviderKindOpenAICompatible,
		BaseURL: strPtr(srv.URL),
		Serves:  []string{"ada-model"},
	})
	cred, err := llmclient.NewAPIKeyCredential(secretKey)
	if err != nil {
		t.Fatalf("NewAPIKeyCredential: %v", err)
	}
	sink := &memTraceSink{}
	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		ProfileOptions: map[string]agentloops.ProfileClientConfig{
			"local-oai": {UnaryDeadline: agentloops.Duration(5 * time.Second)},
		},
		Catalog: []llmclient.ModelSpec{
			{
				Provider:      "openai",
				ID:            "ada-model",
				Aliases:       []string{"fast"},
				ContextWindow: 32000,
				MaxOutput:     4096,
				Capabilities:  llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse),
			},
		},
		Roles: map[string]agentloops.RoleConfig{
			"worker": {Target: "fast", MaxTokens: 512, RequireToolUse: true},
		},
	}

	r, err := agentloops.NewRouter(cfg, map[string]*llmclient.ProviderCredential{"local-oai": cred}, sink, "run-obs-1")
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	resp, kind, err := r.DispatchRole(context.Background(), "worker", llmclient.LlmRequest{
		Messages:  []llmclient.Message{llmclient.UserMessage("hi")},
		MaxTokens: 64,
	}, 0)
	if err != nil {
		t.Fatalf("DispatchRole: %v", err)
	}
	if kind != llmclient.ProviderKindOpenAICompatible || resp.Text() != "hello from loopback" {
		t.Fatalf("unexpected response: kind=%s text=%q", kind, resp.Text())
	}

	if err := r.Close(); err != nil {
		t.Fatalf("Router.Close: %v", err)
	}

	// Verify observer events drained and contain zero secret material.
	events := sink.snapshot()
	var sawAttempt, sawCall bool
	for _, ev := range events {
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), secretKey) {
			t.Fatalf("trace event leaked credential: %s", raw)
		}
		if ev.Kind == agentloops.TraceLlmAttempt {
			sawAttempt = true
		}
		if ev.Kind == agentloops.TraceLlmCall {
			sawCall = true
		}
	}
	if !sawAttempt || !sawCall {
		t.Fatalf("expected llm_attempt and llm_call events, got %+v", events)
	}

	// After Close, dispatching must fail closed because provider was closed.
	if _, _, err := r.DispatchRole(context.Background(), "worker", llmclient.LlmRequest{
		Messages:  []llmclient.Message{llmclient.UserMessage("hi again")},
		MaxTokens: 64,
	}, 0); err == nil {
		t.Fatal("expected error dispatching on closed router")
	}

	// Credential must have been wiped on Router.Close() (creating a provider with a closed cred fails).
	if _, err := llmclient.CreateProvider(prof, cred, llmclient.DefaultClientOptions()); err == nil {
		t.Fatal("expected error reusing wiped credential after Router.Close")
	}
}

func TestNewRouterCloseOnlyWipesConfiguredProfileCredentials(t *testing.T) {
	prof := mustProfile(t, llmclient.ProviderProfileParams{ID: "oai", Kind: llmclient.ProviderKindOpenAI, Serves: []string{"m1"}})
	otherProf := mustProfile(t, llmclient.ProviderProfileParams{ID: "unused", Kind: llmclient.ProviderKindOpenAI, Serves: []string{"m2"}})
	usedCred, _ := llmclient.NewAPIKeyCredential("sk-used-key")
	unrelatedCred, _ := llmclient.NewAPIKeyCredential("sk-unrelated-key")
	defer func() { _ = unrelatedCred.Close() }()

	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		Catalog:  []llmclient.ModelSpec{{Provider: "openai", ID: "m1", ContextWindow: 8000, MaxOutput: 1000, Capabilities: llmclient.NewChatCapabilitySet()}},
		Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m1"}},
	}
	r, err := agentloops.NewRouter(cfg, map[string]*llmclient.ProviderCredential{
		"oai":    usedCred,
		"unused": unrelatedCred,
	}, nil, "run-scoped")
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := llmclient.CreateProvider(prof, usedCred, llmclient.DefaultClientOptions()); err == nil {
		t.Fatal("expected used profile credential to be wiped on Close")
	}
	otherProv, err := llmclient.CreateProvider(otherProf, unrelatedCred, llmclient.DefaultClientOptions())
	if err != nil {
		t.Fatalf("unrelated credential must NOT be wiped by Router.Close: %v", err)
	}
	_ = otherProv.Close()
}

func TestNewRouterMissingCredentialAndPartialCleanup(t *testing.T) {
	p1 := mustProfile(t, llmclient.ProviderProfileParams{ID: "p1", Kind: llmclient.ProviderKindOpenAI, Serves: []string{"m1"}})
	p2 := mustProfile(t, llmclient.ProviderProfileParams{ID: "p2", Kind: llmclient.ProviderKindAnthropic, Serves: []string{"m2"}})
	cred1, _ := llmclient.NewAPIKeyCredential("sk-test-1")
	defer func() { _ = cred1.Close() }()

	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{p1, p2},
		Catalog: []llmclient.ModelSpec{
			{Provider: "openai", ID: "m1", ContextWindow: 8000, MaxOutput: 1000, Capabilities: llmclient.NewChatCapabilitySet()},
			{Provider: "anthropic", ID: "m2", ContextWindow: 8000, MaxOutput: 1000, Capabilities: llmclient.NewChatCapabilitySet()},
		},
		Roles: map[string]agentloops.RoleConfig{"worker": {Target: "m1"}},
	}
	sink := &memTraceSink{}
	_, err := agentloops.NewRouter(cfg, map[string]*llmclient.ProviderCredential{"p1": cred1}, sink, "run-missing")
	if err == nil || !strings.Contains(err.Error(), "p2") {
		t.Fatalf("expected missing credential error for p2, got: %v", err)
	}
}

func TestNewRouterFromProvidersValidationMatrix(t *testing.T) {
	pOAI := mustProfile(t, llmclient.ProviderProfileParams{ID: "oai", Kind: llmclient.ProviderKindOpenAI, Serves: []string{"m-oai"}})
	pAnt := mustProfile(t, llmclient.ProviderProfileParams{ID: "ant", Kind: llmclient.ProviderKindAnthropic, Serves: []string{"m-ant"}})

	baseCatalog := []llmclient.ModelSpec{
		{
			Provider: "openai", ID: "m-oai", Aliases: []string{"fast"},
			ContextWindow: 64000, MaxOutput: 2048,
			Capabilities:       llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse),
			SupportedReasoning: []llmclient.ReasoningEffort{llmclient.ReasoningLow, llmclient.ReasoningMedium},
		},
		{
			Provider: "anthropic", ID: "m-ant", Aliases: []string{"check"},
			ContextWindow: 64000, MaxOutput: 0, // 0 skips max_output check
			Capabilities: llmclient.NewChatCapabilitySet(),
		},
	}

	t.Run("ambiguous routes refused", func(t *testing.T) {
		dup1 := mustProfile(t, llmclient.ProviderProfileParams{ID: "oai-1", Kind: llmclient.ProviderKindOpenAI})
		dup2 := mustProfile(t, llmclient.ProviderProfileParams{ID: "oai-2", Kind: llmclient.ProviderKindOpenAI})
		cfg := agentloops.RouterConfig{
			Profiles: []*llmclient.ProviderProfile{dup1, dup2},
			Catalog:  baseCatalog,
			Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m-oai"}},
		}
		_, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{
			"oai-1": newStubProvider("oai-1", llmclient.ProviderKindOpenAI),
			"oai-2": newStubProvider("oai-2", llmclient.ProviderKindOpenAI),
		}, nil, "r")
		if err == nil {
			t.Fatal("expected ambiguous route failure")
		}
	})

	t.Run("no configured provider and unknown alias refused", func(t *testing.T) {
		cfg := agentloops.RouterConfig{
			Profiles: []*llmclient.ProviderProfile{pOAI},
			Catalog:  baseCatalog,
			Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m-oai", Fallback: []string{"m-ant"}}},
		}
		if _, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{
			"oai": newStubProvider("oai", llmclient.ProviderKindOpenAI),
		}, nil, "r"); err == nil {
			t.Fatal("expected failure for unconfigured fallback provider")
		}

		cfg.Roles["worker"] = agentloops.RoleConfig{Target: "nonexistent-alias"}
		if _, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{
			"oai": newStubProvider("oai", llmclient.ProviderKindOpenAI),
		}, nil, "r"); err == nil {
			t.Fatal("expected failure for unknown alias")
		}
	})

	t.Run("supported reasoning and max_output validation", func(t *testing.T) {
		provs := map[string]llmclient.Provider{
			"oai": newStubProvider("oai", llmclient.ProviderKindOpenAI),
			"ant": newStubProvider("ant", llmclient.ProviderKindAnthropic),
		}
		// Unsupported reasoning fails
		cfg := agentloops.RouterConfig{
			Profiles: []*llmclient.ProviderProfile{pOAI, pAnt},
			Catalog:  baseCatalog,
			Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "fast", ReasoningEffort: llmclient.ReasoningHigh}},
		}
		if _, err := agentloops.NewRouterFromProviders(cfg, provs, nil, "r"); err == nil {
			t.Fatal("expected unsupported reasoning error")
		}
		// MaxTokens > MaxOutput fails
		cfg.Roles["worker"] = agentloops.RoleConfig{Target: "fast", MaxTokens: 4096}
		if _, err := agentloops.NewRouterFromProviders(cfg, provs, nil, "r"); err == nil {
			t.Fatal("expected max_output exceeded error")
		}
		// MaxOutput == 0 skips check
		cfg.Roles["worker"] = agentloops.RoleConfig{Target: "check", MaxTokens: 99999}
		if _, err := agentloops.NewRouterFromProviders(cfg, provs, nil, "r"); err != nil {
			t.Fatalf("expected MaxOutput==0 to skip check, got: %v", err)
		}
	})

	t.Run("require_tool_use checked against provider capabilities", func(t *testing.T) {
		cfg := agentloops.RouterConfig{
			Profiles: []*llmclient.ProviderProfile{pAnt},
			Catalog:  baseCatalog,
			Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m-ant", RequireToolUse: true}},
		}
		noTools := newStubProvider("ant", llmclient.ProviderKindAnthropic)
		noTools.caps = llmclient.NewChatCapabilitySet()
		_, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{
			"ant": noTools,
		}, nil, "r")
		if err == nil {
			t.Fatal("expected error when provider lacks tool_use")
		}
	})

	t.Run("zero observer events with ReplayProvider", func(t *testing.T) {
		req := llmclient.LlmRequest{Model: "m-oai", Messages: []llmclient.Message{llmclient.UserMessage("ping")}, MaxTokens: 32}
		digest, err := llmclient.RequestDigest(req)
		if err != nil {
			t.Fatalf("RequestDigest: %v", err)
		}
		replay := llmclient.NewReplayProvider(llmclient.ProviderKindOpenAI, llmclient.LlmCassette{
			Scenario:     "router-replay",
			Capabilities: llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse),
			Entries: []llmclient.CassetteEntry{{
				RequestDigest: digest,
				Response: llmclient.LlmResponse{
					Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "pong"}},
					FinishReason: llmclient.FinishReasonEndTurn{},
					Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(5), OutputTokens: u64Ptr(2)},
					ModelID:      "m-oai",
				},
			}},
		})
		sink := &memTraceSink{}
		cfg := agentloops.RouterConfig{
			Profiles: []*llmclient.ProviderProfile{pOAI},
			Catalog:  baseCatalog,
			Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "fast", RequireToolUse: true}},
		}
		r, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{"oai": replay}, sink, "run-replay")
		if err != nil {
			t.Fatalf("NewRouterFromProviders: %v", err)
		}
		resp, _, err := r.DispatchRole(context.Background(), "worker", req, 0)
		if err != nil || resp.Text() != "pong" {
			t.Fatalf("unexpected replay result: resp=%v err=%v", resp, err)
		}
		if len(sink.snapshot()) != 0 {
			t.Fatalf("expected 0 observer events for NewRouterFromProviders, got %d", len(sink.snapshot()))
		}
		_ = r.Close()
	})
}

func TestRouterDistinctCheckerEnforcement(t *testing.T) {
	pOAI := mustProfile(t, llmclient.ProviderProfileParams{ID: "oai", Kind: llmclient.ProviderKindOpenAI})
	pAnt := mustProfile(t, llmclient.ProviderProfileParams{ID: "ant", Kind: llmclient.ProviderKindAnthropic})
	catalog := []llmclient.ModelSpec{
		{Provider: "openai", ID: "m-a", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
		{Provider: "openai", ID: "m-b", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
		{Provider: "anthropic", ID: "m-c", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
	}
	provs := map[string]llmclient.Provider{
		"oai": newStubProvider("oai", llmclient.ProviderKindOpenAI),
		"ant": newStubProvider("ant", llmclient.ProviderKindAnthropic),
	}

	// Default on: maker fallback overlapping checker fallback fails.
	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{pOAI, pAnt},
		Catalog:  catalog,
		Roles: map[string]agentloops.RoleConfig{
			"maker":   {Target: "m-a", Fallback: []string{"m-b"}},
			"checker": {Target: "m-c", Fallback: []string{"m-b"}},
		},
	}
	if _, err := agentloops.NewRouterFromProviders(cfg, provs, nil, "r"); err == nil {
		t.Fatal("expected distinct checker failure on shared fallback model")
	}

	// AuthoringRoles overlap with checker fails.
	cfg.Roles = map[string]agentloops.RoleConfig{
		"maker":   {Target: "m-a"},
		"planner": {Target: "m-b", Fallback: []string{"m-c"}},
		"checker": {Target: "m-c"},
	}
	cfg.AuthoringRoles = []string{"planner"}
	if _, err := agentloops.NewRouterFromProviders(cfg, provs, nil, "r"); err == nil {
		t.Fatal("expected distinct checker failure on authoring role fallback overlap")
	}

	// Missing authoring role fails.
	cfg.AuthoringRoles = []string{"missing-author"}
	if _, err := agentloops.NewRouterFromProviders(cfg, provs, nil, "r"); err == nil {
		t.Fatal("expected error for missing authoring role")
	}

	// Explicitly named CheckerRole missing from cfg.Roles fails startup.
	cfg.AuthoringRoles = nil
	cfg.CheckerRole = "custom-checker"
	cfg.Roles = map[string]agentloops.RoleConfig{"maker": {Target: "m-a"}}
	if _, err := agentloops.NewRouterFromProviders(cfg, provs, nil, "r"); err == nil {
		t.Fatal("expected error when explicit CheckerRole is missing from roles")
	}
	cfg.CheckerRole = ""

	// Opt-out with RequireDistinctChecker=false allows shared models.
	cfg.AuthoringRoles = nil
	cfg.RequireDistinctChecker = boolPtr(false)
	cfg.Roles = map[string]agentloops.RoleConfig{
		"maker":   {Target: "m-a"},
		"checker": {Target: "m-a"},
	}
	if _, err := agentloops.NewRouterFromProviders(cfg, provs, nil, "r"); err != nil {
		t.Fatalf("expected opt-out to succeed, got: %v", err)
	}
}

func TestRouterExhaustive12KindFailoverMatrix(t *testing.T) {
	p1 := mustProfile(t, llmclient.ProviderProfileParams{ID: "p1", Kind: llmclient.ProviderKindOpenAI, Serves: []string{"m1"}})
	p2 := mustProfile(t, llmclient.ProviderProfileParams{ID: "p2", Kind: llmclient.ProviderKindAnthropic, Serves: []string{"m2"}})
	catalog := []llmclient.ModelSpec{
		{Provider: "openai", ID: "m1", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
		{Provider: "anthropic", ID: "m2", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
	}
	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{p1, p2},
		Catalog:  catalog,
		Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m1", Fallback: []string{"m2"}}},
	}

	shouldFailover := map[llmclient.LlmProviderErrorKind]bool{
		llmclient.ErrKindRateLimited:           true,
		llmclient.ErrKindTransient:             true,
		llmclient.ErrKindUpstreamTimeout:       true,
		llmclient.ErrKindHTTP:                  true,
		llmclient.ErrKindCancelled:             false,
		llmclient.ErrKindConfiguration:         false,
		llmclient.ErrKindCapabilityUnsupported: false,
		llmclient.ErrKindContextExceeded:       false,
		llmclient.ErrKindFiltered:              false,
		llmclient.ErrKindStatus:                false,
		llmclient.ErrKindParse:                 false,
		llmclient.ErrKindInternal:              false,
	}

	for _, kind := range llmclient.AllLlmProviderErrorKinds() {
		t.Run(string(kind), func(t *testing.T) {
			primary := newStubProvider("p1", llmclient.ProviderKindOpenAI)
			primary.handler = func(_ context.Context, _ llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
				return nil, &llmclient.LlmProviderError{Kind: kind, Message: "boom"}
			}
			fallback := newStubProvider("p2", llmclient.ProviderKindAnthropic)
			sink := &memTraceSink{}
			r, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{"p1": primary, "p2": fallback}, sink, "run-fo")
			if err != nil {
				t.Fatalf("NewRouterFromProviders: %v", err)
			}
			resp, gotKind, err := r.DispatchRole(context.Background(), "worker", llmclient.LlmRequest{
				Messages: []llmclient.Message{llmclient.UserMessage("hi")}, MaxTokens: 32,
			}, 0)
			if shouldFailover[kind] {
				if err != nil || gotKind != llmclient.ProviderKindAnthropic || resp == nil {
					t.Fatalf("expected failover for %s, got resp=%v kind=%s err=%v", kind, resp, gotKind, err)
				}
				if len(fallback.recordedCalls()) != 1 {
					t.Fatalf("expected fallback to be called once for %s", kind)
				}
				events := sink.snapshot()
				if len(events) != 1 || events[0].Kind != agentloops.TraceRouteFallback {
					t.Fatalf("expected TraceRouteFallback event, got %+v", events)
				}
			} else {
				if err == nil {
					t.Fatalf("expected error (no failover) for %s", kind)
				}
				if len(fallback.recordedCalls()) != 0 {
					t.Fatalf("fallback must NOT be called for %s", kind)
				}
			}
		})
	}

	t.Run("non-provider error never fails over", func(t *testing.T) {
		primary := newStubProvider("p1", llmclient.ProviderKindOpenAI)
		primary.handler = func(_ context.Context, _ llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
			return nil, errors.New("plain error")
		}
		fallback := newStubProvider("p2", llmclient.ProviderKindAnthropic)
		r, _ := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{"p1": primary, "p2": fallback}, nil, "run-fo")
		if _, _, err := r.DispatchRole(context.Background(), "worker", llmclient.LlmRequest{Messages: []llmclient.Message{llmclient.UserMessage("hi")}, MaxTokens: 32}, 0); err == nil {
			t.Fatal("expected error")
		}
		if len(fallback.recordedCalls()) != 0 {
			t.Fatal("non-provider error must not fail over")
		}
	})
}

func TestRouterFailoverTurn0VsTurnGt0AndOpenAICompatibleProfileID(t *testing.T) {
	pCompat1 := mustProfile(t, llmclient.ProviderProfileParams{ID: "compat-1", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr("http://127.0.0.1:8001"), Serves: []string{"c1", "c1-alt"}})
	pCompat2 := mustProfile(t, llmclient.ProviderProfileParams{ID: "compat-2", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr("http://127.0.0.1:8002"), Serves: []string{"c2"}})
	pAnt := mustProfile(t, llmclient.ProviderProfileParams{ID: "ant", Kind: llmclient.ProviderKindAnthropic, Serves: []string{"a1"}})

	catalog := []llmclient.ModelSpec{
		{Provider: "openai", ID: "c1", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
		{Provider: "openai", ID: "c1-alt", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
		{Provider: "openai", ID: "c2", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
		{Provider: "anthropic", ID: "a1", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
	}
	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{pCompat1, pCompat2, pAnt},
		Catalog:  catalog,
		Roles: map[string]agentloops.RoleConfig{
			"worker": {Target: "c1", Fallback: []string{"a1", "c2", "c1-alt"}},
		},
	}

	c1Prov := newStubProvider("compat-1", llmclient.ProviderKindOpenAICompatible)
	c1Prov.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
		if req.Model == "c1" {
			return nil, llmclient.NewRateLimitedError(nil)
		}
		return &llmclient.LlmResponse{
			Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "from-" + req.Model}},
			FinishReason: llmclient.FinishReasonEndTurn{},
			ModelID:      req.Model,
		}, nil
	}
	c2Prov := newStubProvider("compat-2", llmclient.ProviderKindOpenAICompatible)
	antProv := newStubProvider("ant", llmclient.ProviderKindAnthropic)

	sink := &memTraceSink{}
	r, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{
		"compat-1": c1Prov, "compat-2": c2Prov, "ant": antProv,
	}, sink, "run-turn")
	if err != nil {
		t.Fatalf("NewRouterFromProviders: %v", err)
	}

	// Turn > 0: must skip cross-vendor "a1" AND different-profile openai_compatible "c2", landing on "c1-alt" (same profile).
	resp, kind, err := r.DispatchRole(context.Background(), "worker", llmclient.LlmRequest{
		Messages: []llmclient.Message{llmclient.UserMessage("hi")}, MaxTokens: 32,
	}, 2)
	if err != nil {
		t.Fatalf("turn>0 DispatchRole: %v", err)
	}
	if kind != llmclient.ProviderKindOpenAICompatible || resp.Text() != "from-c1-alt" {
		t.Fatalf("expected same-profile fallback c1-alt, got kind=%s text=%q", kind, resp.Text())
	}
	if len(antProv.recordedCalls()) != 0 || len(c2Prov.recordedCalls()) != 0 {
		t.Fatalf("cross-vendor and cross-profile fallbacks must be skipped on turn>0")
	}

	// Turn == 0: cross-vendor "a1" IS eligible.
	resp0, kind0, err := r.DispatchRole(context.Background(), "worker", llmclient.LlmRequest{
		Messages: []llmclient.Message{llmclient.UserMessage("hi")}, MaxTokens: 32,
	}, 0)
	if err != nil || kind0 != llmclient.ProviderKindAnthropic || resp0 == nil {
		t.Fatalf("expected turn-0 cross-vendor fallback to anthropic, got resp=%v kind=%s err=%v", resp0, kind0, err)
	}
}

func TestRouterObserverOverflowDropsWithoutBlocking(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer srv.Close()

	block := make(chan struct{})
	sink := &memTraceSink{
		emitHook: func(_ context.Context, _ agentloops.TraceEvent) error {
			<-block
			return nil
		},
	}
	prof := mustProfile(t, llmclient.ProviderProfileParams{
		ID: "local", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr(srv.URL), Serves: []string{"m1"},
	})
	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		Catalog:  []llmclient.ModelSpec{{Provider: "openai", ID: "m1", ContextWindow: 8000, MaxOutput: 1000, Capabilities: llmclient.NewChatCapabilitySet()}},
		Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m1"}},
	}
	r, err := agentloops.NewRouter(cfg, nil, sink, "run-drop")
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	// Each call produces 2 observer events (attempt + call); 150 calls = 300 events > 256 buffer.
	for range 150 {
		if _, _, err := r.DispatchRole(context.Background(), "worker", llmclient.LlmRequest{
			Messages: []llmclient.Message{llmclient.UserMessage("hi")}, MaxTokens: 16,
		}, 0); err != nil {
			close(block)
			t.Fatalf("DispatchRole: %v", err)
		}
	}
	if r.TraceDropped() == 0 {
		close(block)
		t.Fatal("expected TraceDropped() > 0 when observer buffer overflows")
	}
	close(block)
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func writeSSE(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for _, ev := range events {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", ev)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func TestRouterStreamingStartupValidationAndNegativeProfileOptions(t *testing.T) {
	p1 := mustProfile(t, llmclient.ProviderProfileParams{ID: "p1", Kind: llmclient.ProviderKindOpenAI, Serves: []string{"m1"}})
	p2 := mustProfile(t, llmclient.ProviderProfileParams{ID: "p2", Kind: llmclient.ProviderKindAnthropic, Serves: []string{"m2"}})
	catalog := []llmclient.ModelSpec{
		{Provider: "openai", ID: "m1", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet(llmclient.CapabilityStreaming)},
		{Provider: "anthropic", ID: "m2", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
	}

	t.Run("primary lacking streaming fails closed at startup", func(t *testing.T) {
		cfg := agentloops.RouterConfig{
			Profiles: []*llmclient.ProviderProfile{p1},
			Catalog:  catalog,
			Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m1", Stream: true}},
		}
		_, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{
			"p1": newStubProvider("p1", llmclient.ProviderKindOpenAI),
		}, nil, "r")
		if err == nil || !strings.Contains(err.Error(), "streaming") {
			t.Fatalf("expected streaming capability error, got %v", err)
		}
	})

	t.Run("fallback lacking streaming fails closed at startup", func(t *testing.T) {
		cfg := agentloops.RouterConfig{
			Profiles: []*llmclient.ProviderProfile{p1, p2},
			Catalog:  catalog,
			Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m1", Fallback: []string{"m2"}, Stream: true}},
		}
		_, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{
			"p1": newStubProvider("p1", llmclient.ProviderKindOpenAI, llmclient.CapabilityStreaming),
			"p2": newStubProvider("p2", llmclient.ProviderKindAnthropic),
		}, nil, "r")
		if err == nil || !strings.Contains(err.Error(), "streaming") {
			t.Fatalf("expected fallback streaming capability error, got %v", err)
		}
	})

	t.Run("ReplayProvider fails closed at startup when role sets stream true", func(t *testing.T) {
		replay := llmclient.NewReplayProvider(llmclient.ProviderKindOpenAI, llmclient.LlmCassette{
			Scenario:     "no-stream",
			Capabilities: llmclient.NewChatCapabilitySet(),
		})
		cfg := agentloops.RouterConfig{
			Profiles: []*llmclient.ProviderProfile{p1},
			Catalog:  catalog,
			Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m1", Stream: true}},
		}
		if _, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{"p1": replay}, nil, "r"); err == nil {
			t.Fatal("expected ReplayProvider with role.Stream=true to fail closed at startup")
		}
	})

	t.Run("negative ProfileClientConfig durations rejected", func(t *testing.T) {
		cases := []agentloops.ProfileClientConfig{
			{UnaryDeadline: agentloops.Duration(-time.Second)},
			{AwaitingResponse: agentloops.Duration(-time.Millisecond)},
			{StreamIdle: agentloops.Duration(-time.Millisecond)},
		}
		for _, po := range cases {
			cfg := agentloops.RouterConfig{
				Profiles:       []*llmclient.ProviderProfile{p1},
				ProfileOptions: map[string]agentloops.ProfileClientConfig{"p1": po},
				Catalog:        catalog,
				Roles:          map[string]agentloops.RoleConfig{"worker": {Target: "m1"}},
			}
			if _, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{
				"p1": newStubProvider("p1", llmclient.ProviderKindOpenAI),
			}, nil, "r"); err == nil {
				t.Fatalf("expected error for negative profile options %+v", po)
			}
		}
	})
}

func TestRouterStreamingFailoverPreVsPostChunk(t *testing.T) {
	newFallbackServer := func(hits *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			writeSSE(w,
				`{"id":"fb-1","model":"m2","choices":[{"index":0,"delta":{"role":"assistant","content":"from "}}]}`,
				`{"id":"fb-1","model":"m2","choices":[{"index":0,"delta":{"content":"fallback"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":4,"total_tokens":15}}`,
				`[DONE]`,
			)
		}))
	}

	buildRouter := func(t *testing.T, primaryURL, fallbackURL string, primaryOpts agentloops.ProfileClientConfig, sink agentloops.TraceSink) *agentloops.Router {
		t.Helper()
		p1 := mustProfile(t, llmclient.ProviderProfileParams{ID: "p1", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr(primaryURL), Serves: []string{"m1"}})
		p2 := mustProfile(t, llmclient.ProviderProfileParams{ID: "p2", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr(fallbackURL), Serves: []string{"m2"}})
		cfg := agentloops.RouterConfig{
			Profiles:       []*llmclient.ProviderProfile{p1, p2},
			ProfileOptions: map[string]agentloops.ProfileClientConfig{"p1": primaryOpts},
			Catalog: []llmclient.ModelSpec{
				{Provider: "openai", ID: "m1", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet(llmclient.CapabilityStreaming)},
				{Provider: "openai", ID: "m2", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet(llmclient.CapabilityStreaming)},
			},
			Roles: map[string]agentloops.RoleConfig{
				"worker": {Target: "m1", Fallback: []string{"m2"}, MaxTokens: 128, Stream: true},
			},
		}
		r, err := agentloops.NewRouter(cfg, nil, sink, "run-stream-fo")
		if err != nil {
			t.Fatalf("NewRouter: %v", err)
		}
		return r
	}

	t.Run("pre-first-chunk 429 fails over cleanly", func(t *testing.T) {
		primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "0")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
		}))
		defer primarySrv.Close()

		var fbHits atomic.Int32
		fbSrv := newFallbackServer(&fbHits)
		defer fbSrv.Close()

		sink := &memTraceSink{}
		r := buildRouter(t, primarySrv.URL, fbSrv.URL, agentloops.ProfileClientConfig{}, sink)
		defer func() { _ = r.Close() }()

		var texts []string
		resp, _, err := r.DispatchRoleStream(context.Background(), "worker", llmclient.LlmRequest{
			Messages: []llmclient.Message{llmclient.UserMessage("hi")}, MaxTokens: 64,
		}, 0, func(c llmclient.StreamingChunk) {
			if td, ok := c.(llmclient.TextDeltaChunk); ok {
				texts = append(texts, td.Text)
			}
		})
		if err != nil {
			t.Fatalf("expected failover to succeed, got err=%v", err)
		}
		if resp.Text() != "from fallback" || strings.Join(texts, "") != "from fallback" {
			t.Fatalf("unexpected streamed fallback output: resp=%q chunks=%v", resp.Text(), texts)
		}
		if fbHits.Load() != 1 {
			t.Fatalf("expected 1 fallback call, got %d", fbHits.Load())
		}
		var sawFallback bool
		for _, ev := range sink.snapshot() {
			if ev.Kind == agentloops.TraceRouteFallback {
				sawFallback = true
			}
		}
		if !sawFallback {
			t.Fatal("expected TraceRouteFallback event")
		}
	})

	t.Run("pre-first-chunk transient 503 and AwaitingResponse timeout fail over", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			opts    agentloops.ProfileClientConfig
			handler http.HandlerFunc
		}{
			{
				name: "503 transient",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":{"message":"unavailable","type":"server_error"}}`))
				},
			},
			{
				name: "AwaitingResponse timeout",
				opts: agentloops.ProfileClientConfig{AwaitingResponse: agentloops.Duration(30 * time.Millisecond)},
				handler: func(w http.ResponseWriter, r *http.Request) {
					select {
					case <-r.Context().Done():
					case <-time.After(500 * time.Millisecond):
						w.WriteHeader(http.StatusOK)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				primarySrv := httptest.NewServer(tc.handler)
				defer primarySrv.Close()
				var fbHits atomic.Int32
				fbSrv := newFallbackServer(&fbHits)
				defer fbSrv.Close()

				r := buildRouter(t, primarySrv.URL, fbSrv.URL, tc.opts, nil)
				defer func() { _ = r.Close() }()

				resp, _, err := r.DispatchRoleStream(context.Background(), "worker", llmclient.LlmRequest{
					Messages: []llmclient.Message{llmclient.UserMessage("hi")}, MaxTokens: 64,
				}, 0, nil)
				if err != nil || resp.Text() != "from fallback" || fbHits.Load() != 1 {
					t.Fatalf("expected failover on %s, got resp=%v err=%v fbHits=%d", tc.name, resp, err, fbHits.Load())
				}
			})
		}
	})

	t.Run("post-chunk mid-stream error never fails over", func(t *testing.T) {
		primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeSSE(w,
				`{"id":"p-1","model":"m1","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}`,
				`{"error":{"message":"upstream reset","type":"server_error","code":503}}`,
			)
		}))
		defer primarySrv.Close()

		var fbHits atomic.Int32
		fbSrv := newFallbackServer(&fbHits)
		defer fbSrv.Close()

		r := buildRouter(t, primarySrv.URL, fbSrv.URL, agentloops.ProfileClientConfig{}, nil)
		defer func() { _ = r.Close() }()

		var gotText string
		_, _, err := r.DispatchRoleStream(context.Background(), "worker", llmclient.LlmRequest{
			Messages: []llmclient.Message{llmclient.UserMessage("hi")}, MaxTokens: 64,
		}, 0, func(c llmclient.StreamingChunk) {
			if td, ok := c.(llmclient.TextDeltaChunk); ok {
				gotText += td.Text
			}
		})
		if err == nil {
			t.Fatal("expected mid-stream error")
		}
		if gotText != "partial" {
			t.Fatalf("expected partial chunk before error, got %q", gotText)
		}
		if fbHits.Load() != 0 {
			t.Fatalf("fallback MUST NOT be called after first chunk emitted, got %d hits", fbHits.Load())
		}
	})
}

func TestRouterProfileRetryPolicyLimiterAndAttemptTrace(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"overloaded","type":"server_error"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"ok-1","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"recovered"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	defer srv.Close()

	retryParams := llmclient.DefaultRetryParams()
	retryParams.BackoffBase = 0
	retryParams.BackoffCeiling = 0
	resilient, err := llmclient.NewResilientRetry(retryParams, 5*time.Second, llmclient.DefaultRetryBudgetParams())
	if err != nil {
		t.Fatalf("NewResilientRetry: %v", err)
	}
	lim, err := llmclient.NewAimdLimiter(llmclient.DefaultAimdParams())
	if err != nil {
		t.Fatalf("NewAimdLimiter: %v", err)
	}

	baseURL := srv.URL
	p, err := llmclient.NewProviderProfile(llmclient.ProviderProfileParams{
		ID: "compat-p", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: &baseURL, Serves: []string{"m1"},
	})
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	sink := &memTraceSink{}
	f := false
	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{p},
		ProfileOptions: map[string]agentloops.ProfileClientConfig{
			"compat-p": {RetryPolicy: resilient, Limiter: lim},
		},
		Catalog:                []llmclient.ModelSpec{{ID: "m1", Provider: llmclient.ProviderKindOpenAICompatible.CatalogProvider()}},
		Roles:                  map[string]agentloops.RoleConfig{"worker": {Target: "m1"}},
		RequireDistinctChecker: &f,
	}
	r, err := agentloops.NewRouter(cfg, nil, sink, "run-resilient")
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	resp, _, err := r.DispatchRole(context.Background(), "worker", llmclient.LlmRequest{
		Messages: []llmclient.Message{llmclient.UserMessage("hi")}, MaxTokens: 32,
	}, 0)
	if err != nil || resp.Text() != "recovered" {
		t.Fatalf("expected ResilientRetry to recover 503, got resp=%v err=%v", resp, err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 HTTP attempts (503 then 200), got %d", hits.Load())
	}
	var attempts []agentloops.TraceEvent
	for _, ev := range sink.snapshot() {
		if ev.Kind == agentloops.TraceLlmAttempt {
			attempts = append(attempts, ev)
		}
	}
	if len(attempts) != 2 {
		t.Fatalf("expected 2 llm_attempt trace events, got %d", len(attempts))
	}
	for i, ev := range attempts {
		if ev.Model != "m1" || ev.ProviderKind != llmclient.ProviderKindOpenAICompatible {
			t.Fatalf("attempt %d missing model/kind: %+v", i, ev)
		}
		if ev.Details["provider"] != "compat-p" || ev.Details["queued_ms"] == nil {
			t.Fatalf("attempt %d missing provider or queued_ms: %+v", i, ev.Details)
		}
	}
}

func TestRouterCrossKindFailoverClearsProviderOptions(t *testing.T) {
	oai := newStubProvider("oai", llmclient.ProviderKindOpenAI)
	oai.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
		if req.ProviderOptions["service_tier"] != "flex" {
			t.Errorf("primary expected service_tier=flex, got %+v", req.ProviderOptions)
		}
		return nil, llmclient.NewTransientError(503, "busy")
	}
	ant := newStubProvider("ant", llmclient.ProviderKindAnthropic)
	ant.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
		if len(req.ProviderOptions) != 0 {
			t.Errorf("cross-kind fallback must not inherit primary ProviderOptions, got %+v", req.ProviderOptions)
		}
		return &llmclient.LlmResponse{
			Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "ant ok"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
		}, nil
	}
	pOai, _ := llmclient.NewProviderProfile(llmclient.ProviderProfileParams{ID: "p-oai", Kind: llmclient.ProviderKindOpenAI, Serves: []string{"gpt-5.4"}})
	pAnt, _ := llmclient.NewProviderProfile(llmclient.ProviderProfileParams{ID: "p-ant", Kind: llmclient.ProviderKindAnthropic, Serves: []string{"claude-sonnet-4-6"}})
	f := false
	r, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
		Profiles:               []*llmclient.ProviderProfile{pOai, pAnt},
		Catalog:                []llmclient.ModelSpec{{ID: "gpt-5.4", Provider: "openai"}, {ID: "claude-sonnet-4-6", Provider: "anthropic"}},
		Roles:                  map[string]agentloops.RoleConfig{"worker": {Target: "gpt-5.4", Fallback: []string{"claude-sonnet-4-6"}}},
		RequireDistinctChecker: &f,
	}, map[string]llmclient.Provider{"p-oai": oai, "p-ant": ant}, nil, "run-po-fb")
	if err != nil {
		t.Fatalf("NewRouterFromProviders: %v", err)
	}
	defer func() { _ = r.Close() }()

	resp, kind, err := r.DispatchRole(context.Background(), "worker", llmclient.LlmRequest{
		Messages:        []llmclient.Message{llmclient.UserMessage("hi")},
		MaxTokens:       64,
		ProviderOptions: map[string]any{"service_tier": "flex"},
	}, 0)
	if err != nil || kind != llmclient.ProviderKindAnthropic || resp.Text() != "ant ok" {
		t.Fatalf("expected clean cross-kind failover, got kind=%s resp=%v err=%v", kind, resp, err)
	}
}

type recordingExtObserver struct {
	mu           sync.Mutex
	panicOnCall  bool
	attemptCtxs  []any
	callCtxs     []any
	attemptCount int
	callCount    int
}

type obsCtxKey struct{}

func (o *recordingExtObserver) OnAttemptEnd(ctx context.Context, _ llmclient.AttemptEndEvent) {
	o.mu.Lock()
	o.attemptCount++
	o.attemptCtxs = append(o.attemptCtxs, ctx.Value(obsCtxKey{}))
	doPanic := o.panicOnCall
	o.mu.Unlock()
	if doPanic {
		panic("observer boom")
	}
}

func (o *recordingExtObserver) OnCallEnd(ctx context.Context, _ llmclient.CallEndEvent) {
	o.mu.Lock()
	o.callCount++
	o.callCtxs = append(o.callCtxs, ctx.Value(obsCtxKey{}))
	doPanic := o.panicOnCall
	o.mu.Unlock()
	if doPanic {
		panic("observer boom")
	}
}

func TestRouterMultiObserverReusableContextAndThreadID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
	}))
	defer srv.Close()

	extObs := &recordingExtObserver{panicOnCall: true}
	prof := mustProfile(t, llmclient.ProviderProfileParams{
		ID: "local", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr(srv.URL), Serves: []string{"m1"},
	})
	cfg := agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		Catalog:  []llmclient.ModelSpec{{Provider: "openai", ID: "m1", ContextWindow: 8000, MaxOutput: 1000, Capabilities: llmclient.NewChatCapabilitySet()}},
		Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m1"}},
		Observer: extObs,
	}
	// Process-wide reusable router with nil sink and empty runID.
	r, err := agentloops.NewRouter(cfg, nil, nil, "")
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	defer func() { _ = r.Close() }()

	// Use store.MemoryTraceSink (rejects Emit after Close) and assert BEFORE r.Close().
	sink1 := store.NewMemoryTraceSink()
	sink2 := store.NewMemoryTraceSink()
	ctx1 := context.WithValue(context.Background(), obsCtxKey{}, "trace-1")
	ctx2 := context.WithValue(context.Background(), obsCtxKey{}, "trace-2")

	res1 := agentloops.RunLoop(ctx1, agentloops.LoopConfig{
		Router: r, TurnSelector: agentloops.StaticTurn("worker", 32), TraceSink: sink1, TraceRequired: true, Budget: agentloops.Budget{MaxTurns: 2},
	}, agentloops.RunRequest{RunID: "run-1", ThreadID: "thr-1", Prompt: agentloops.Prompt{Task: "one"}})
	res2 := agentloops.RunLoop(ctx2, agentloops.LoopConfig{
		Router: r, TurnSelector: agentloops.StaticTurn("worker", 32), TraceSink: sink2, TraceRequired: true, Budget: agentloops.Budget{MaxTurns: 2},
	}, agentloops.RunRequest{RunID: "run-2", ThreadID: "thr-2", Prompt: agentloops.Prompt{Task: "two"}})
	if res1.StopReason != agentloops.StopCompleted || res2.StopReason != agentloops.StopCompleted {
		t.Fatalf("unexpected stop reasons: %s (%v), %s (%v)", res1.StopReason, res1.Err, res2.StopReason, res2.Err)
	}
	if r.TraceDropped() != 4 {
		t.Fatalf("expected 4 panic recoveries recorded in TraceDropped, got %d", r.TraceDropped())
	}

	// External observer received both calls synchronously with caller context despite panicking.
	extObs.mu.Lock()
	if extObs.attemptCount != 2 || extObs.callCount != 2 ||
		!slices.Equal(extObs.attemptCtxs, []any{"trace-1", "trace-2"}) ||
		!slices.Equal(extObs.callCtxs, []any{"trace-1", "trace-2"}) {
		t.Fatalf("external observer mismatch: attempts=%d(%v) calls=%d(%v)", extObs.attemptCount, extObs.attemptCtxs, extObs.callCount, extObs.callCtxs)
	}
	extObs.mu.Unlock()

	// Each closed per-run store.MemoryTraceSink received its own llm_attempt & llm_call
	// events in order BEFORE TraceRunEnd (without closing the shared Router).
	checkSink := func(name string, s *store.MemoryTraceSink, wantRun, wantThread string) {
		t.Helper()
		var gotAttempt, gotCall, sawRunEnd bool
		for _, ev := range s.Events() {
			if ev.RunID != wantRun || ev.ThreadID != wantThread {
				t.Fatalf("%s event %s has run=%q thread=%q, want %q/%q", name, ev.Kind, ev.RunID, ev.ThreadID, wantRun, wantThread)
			}
			switch ev.Kind {
			case agentloops.TraceLlmAttempt:
				if sawRunEnd {
					t.Fatalf("%s received llm_attempt after run_end", name)
				}
				gotAttempt = true
			case agentloops.TraceLlmCall:
				if sawRunEnd {
					t.Fatalf("%s received llm_call after run_end", name)
				}
				gotCall = true
			case agentloops.TraceRunEnd:
				sawRunEnd = true
			case agentloops.TraceRunStart, agentloops.TraceTurnStart, agentloops.TraceTurnEnd,
				agentloops.TraceToolStart, agentloops.TraceToolEnd, agentloops.TraceVerifyStart,
				agentloops.TraceVerifyEnd, agentloops.TraceRouteFallback, agentloops.TraceCompaction,
				agentloops.TraceKillSwitch, agentloops.TraceStateSaved:
			}
		}
		if !gotAttempt || !gotCall || !sawRunEnd {
			t.Fatalf("%s missing events: attempt=%v call=%v runEnd=%v", name, gotAttempt, gotCall, sawRunEnd)
		}
	}
	checkSink("sink1", sink1, "run-1", "thr-1")
	checkSink("sink2", sink2, "run-2", "thr-2")

	// NewRouterFromProviders fails closed when RouterConfig.Observer is set.
	if _, err := agentloops.NewRouterFromProviders(cfg, map[string]llmclient.Provider{"local": newStubProvider("local", llmclient.ProviderKindOpenAICompatible)}, nil, "r"); err == nil {
		t.Fatal("expected NewRouterFromProviders to refuse non-nil RouterConfig.Observer")
	}
}

func TestRouterQuotaSkipsSameProfileAndEnrichesFallbackTrace(t *testing.T) {
	p1 := mustProfile(t, llmclient.ProviderProfileParams{ID: "acct-a", Kind: llmclient.ProviderKindOpenAI, Serves: []string{"m1", "m1-alt"}})
	p2 := mustProfile(t, llmclient.ProviderProfileParams{ID: "acct-b", Kind: llmclient.ProviderKindAnthropic, Serves: []string{"m2"}})
	catalog := []llmclient.ModelSpec{
		{Provider: "openai", ID: "m1", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
		{Provider: "openai", ID: "m1-alt", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
		{Provider: "anthropic", ID: "m2", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewChatCapabilitySet()},
	}
	retryAfter := uint64(45)
	provA := newStubProvider("acct-a", llmclient.ProviderKindOpenAI)
	provA.handler = func(_ context.Context, _ llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
		return nil, llmclient.NewRateLimitedErrorWithReason(llmclient.RateLimitReasonQuota, &retryAfter)
	}
	provB := newStubProvider("acct-b", llmclient.ProviderKindAnthropic)
	provB.handler = func(_ context.Context, req llmclient.LlmRequest, _ int) (*llmclient.LlmResponse, error) {
		return &llmclient.LlmResponse{
			Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "from-b"}}, FinishReason: llmclient.FinishReasonEndTurn{}, ModelID: req.Model,
		}, nil
	}

	sink := &memTraceSink{}
	f := false
	r, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
		Profiles:               []*llmclient.ProviderProfile{p1, p2},
		Catalog:                catalog,
		Roles:                  map[string]agentloops.RoleConfig{"worker": {Target: "m1", Fallback: []string{"m1-alt", "m2"}}},
		RequireDistinctChecker: &f,
	}, map[string]llmclient.Provider{"acct-a": provA, "acct-b": provB}, sink, "run-quota")
	if err != nil {
		t.Fatalf("NewRouterFromProviders: %v", err)
	}
	defer func() { _ = r.Close() }()

	ctx := agentloops.WithSharedRun(context.Background(), agentloops.SharedRun{RunID: "run-quota", ThreadID: "thr-q", TraceSink: sink})
	resp, kind, err := r.DispatchRole(ctx, "worker", llmclient.LlmRequest{
		Messages: []llmclient.Message{llmclient.UserMessage("hi")}, MaxTokens: 32,
	}, 0)
	if err != nil || kind != llmclient.ProviderKindAnthropic || resp.Text() != "from-b" {
		t.Fatalf("expected failover to acct-b, got kind=%s resp=%v err=%v", kind, resp, err)
	}
	// m1-alt on acct-a MUST have been skipped (only 1 call to provA).
	if len(provA.recordedCalls()) != 1 {
		t.Fatalf("expected same-profile fallback m1-alt to be skipped on quota, got %d calls to acct-a", len(provA.recordedCalls()))
	}
	var fbEvents []agentloops.TraceEvent
	for _, ev := range sink.snapshot() {
		if ev.Kind == agentloops.TraceRouteFallback {
			fbEvents = append(fbEvents, ev)
		}
	}
	if len(fbEvents) != 1 {
		t.Fatalf("expected 1 route_fallback event (skipping m1-alt), got %d", len(fbEvents))
	}
	fb := fbEvents[0]
	if fb.ThreadID != "thr-q" || fb.Details["to_profile"] != "acct-b" || fb.Details["rate_limit_reason"] != "quota" || fb.Details["retry_after_seconds"] != uint64(45) {
		t.Fatalf("unexpected fallback trace event: %+v", fb)
	}
}

func TestRouterTraceContextAndPrivateCAWiring(t *testing.T) {
	const wantTP = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	const wantTS = "vendor=agent-loops"

	var mu sync.Mutex
	var gotTP, gotTS string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotTP = r.Header.Get("Traceparent")
		gotTS = r.Header.Get("Tracestate")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`))
	}))
	defer srv.Close()

	prof := mustProfile(t, llmclient.ProviderProfileParams{
		ID:      "local",
		Kind:    llmclient.ProviderKindOpenAICompatible,
		BaseURL: strPtr(srv.URL),
		Serves:  []string{"m1"},
	})
	catalog := []llmclient.ModelSpec{{
		Provider:      "openai",
		ID:            "m1",
		ContextWindow: 16000,
		MaxOutput:     1024,
		Capabilities:  llmclient.NewChatCapabilitySet(),
	}}

	// Invalid TrustAnchorsPEM is forwarded to llmclient.CreateProvider and fails closed.
	badPEM := "not-a-valid-pem"
	if _, err := agentloops.NewRouter(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		ProfileOptions: map[string]agentloops.ProfileClientConfig{
			"local": {TrustAnchorsPEM: &badPEM},
		},
		Catalog: catalog,
		Roles:   map[string]agentloops.RoleConfig{"worker": {Target: "m1", MaxTokens: 32}},
	}, nil, nil, ""); err == nil {
		t.Fatal("expected NewRouter to fail closed on invalid TrustAnchorsPEM")
	}

	// NewRouterFromProviders refuses non-nil TraceContext fail-closed.
	if _, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		Catalog:  catalog,
		Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m1", MaxTokens: 32}},
		TraceContext: func(context.Context) *llmclient.TraceContext {
			return &llmclient.TraceContext{Traceparent: wantTP}
		},
	}, map[string]llmclient.Provider{"local": newStubProvider("local", llmclient.ProviderKindOpenAICompatible)}, nil, ""); err == nil {
		t.Fatal("expected NewRouterFromProviders to refuse non-nil TraceContext")
	}

	// RouterConfig.TraceContext forwards W3C traceparent + tracestate onto outgoing HTTP attempts.
	r, err := agentloops.NewRouter(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		Catalog:  catalog,
		Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m1", MaxTokens: 32}},
		TraceContext: func(context.Context) *llmclient.TraceContext {
			return &llmclient.TraceContext{Traceparent: wantTP, Tracestate: wantTS}
		},
	}, nil, nil, "")
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	defer func() { _ = r.Close() }()

	if _, _, err := r.DispatchRole(context.Background(), "worker", llmclient.LlmRequest{
		Messages: []llmclient.Message{llmclient.UserMessage("ping")}, MaxTokens: 16,
	}, 0); err != nil {
		t.Fatalf("DispatchRole: %v", err)
	}
	mu.Lock()
	tp, ts := gotTP, gotTS
	mu.Unlock()
	if tp != wantTP || ts != wantTS {
		t.Fatalf("wire trace headers = (%q, %q), want (%q, %q)", tp, ts, wantTP, wantTS)
	}
}

func TestNewRouterFromProvidersRefusesProviderOfAnotherKind(t *testing.T) {
	prof := mustProfile(t, llmclient.ProviderProfileParams{ID: "ant", Kind: llmclient.ProviderKindAnthropic})
	_, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		Catalog:  []llmclient.ModelSpec{{Provider: "anthropic", ID: "m-ant", ContextWindow: 64000, MaxOutput: 2048}},
		Roles:    map[string]agentloops.RoleConfig{"worker": {Target: "m-ant"}},
	}, map[string]llmclient.Provider{"ant": newStubProvider("oai", llmclient.ProviderKindOpenAI)}, nil, "r")
	if err == nil || !strings.Contains(err.Error(), "of kind") {
		t.Fatalf("expected a provider kind mismatch error, got %v", err)
	}
}
