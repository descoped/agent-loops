package health

import (
	"context"
	"slices"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

type stubProvider struct {
	llmclient.ChatOnly
	name     string
	kind     llmclient.ProviderKind
	authMode llmclient.ProviderAuthMode
	caps     llmclient.CapabilitySet
	models   []llmclient.ModelInfo
	listErr  error
}

func (s *stubProvider) Close() error                          { return nil }
func (s *stubProvider) Name() string                          { return s.name }
func (s *stubProvider) Kind() llmclient.ProviderKind          { return s.kind }
func (s *stubProvider) AuthMode() llmclient.ProviderAuthMode  { return s.authMode }
func (s *stubProvider) Capabilities() llmclient.CapabilitySet { return s.caps }
func (s *stubProvider) MinOutputTokens() uint32               { return 1 }
func (s *stubProvider) ListModels(context.Context) ([]llmclient.ModelInfo, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.models, nil
}
func (s *stubProvider) Dispatch(context.Context, llmclient.LlmRequest) (*llmclient.LlmResponse, error) {
	return nil, llmclient.NewConfigurationError("not used")
}
func (s *stubProvider) DispatchStream(context.Context, llmclient.LlmRequest) (*llmclient.ChunkStream, error) {
	return nil, llmclient.NewConfigurationError("not used")
}

func mustProfile(t *testing.T, params llmclient.ProviderProfileParams) *llmclient.ProviderProfile {
	t.Helper()
	p, err := llmclient.NewProviderProfile(params)
	if err != nil {
		t.Fatalf("NewProviderProfile(%q): %v", params.ID, err)
	}
	return p
}

func boolPtr(v bool) *bool    { return &v }
func strPtr(v string) *string { return &v }

func TestReconcileRouterNilFailsClosed(t *testing.T) {
	rep := ReconcileRouter(context.Background(), nil)
	if rep.OK() {
		t.Fatal("ReconcileRouter(nil).OK() = true, want false")
	}
	if len(rep.Profiles) != 0 {
		t.Fatalf("expected 0 profiles, got %d", len(rep.Profiles))
	}
}

func TestReconcileRouterCleanAndInformationalDrift(t *testing.T) {
	pAnt := mustProfile(t, llmclient.ProviderProfileParams{ID: "ant", Kind: llmclient.ProviderKindAnthropic})
	pOAI := mustProfile(t, llmclient.ProviderProfileParams{ID: "oai", Kind: llmclient.ProviderKindOpenAI})

	catalog := []llmclient.ModelSpec{
		{
			Provider:      "anthropic",
			ID:            "claude-sonnet-4-6",
			Aliases:       []string{"sonnet"},
			ContextWindow: 200000,
			MaxOutput:     16000,
			Capabilities:  llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion, llmclient.CapabilityToolUse, llmclient.CapabilityStructuredOutputs),
		},
		{
			// Cataloged but unreferenced by any active role; missing from provider is informational.
			Provider:      "anthropic",
			ID:            "claude-legacy-unused",
			ContextWindow: 100000,
			MaxOutput:     8192,
			Capabilities:  llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion),
		},
		{
			Provider:      "openai",
			ID:            "gpt-5",
			ContextWindow: 200000,
			MaxOutput:     16000,
			Capabilities:  llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion, llmclient.CapabilityToolUse),
		},
	}

	router, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{pAnt, pOAI},
		Catalog:  catalog,
		Roles: map[string]agentloops.RoleConfig{
			"maker":   {Target: "sonnet", MaxTokens: 1024},
			"checker": {Target: "gpt-5", MaxTokens: 1024},
		},
	}, map[string]llmclient.LlmProvider{
		"ant": &stubProvider{
			name:     "anthropic",
			kind:     llmclient.ProviderKindAnthropic,
			authMode: llmclient.AuthModeAPIKey,
			caps:     llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion, llmclient.CapabilityToolUse),
			models: []llmclient.ModelInfo{
				{
					ID:                "claude-sonnet-4-6",
					ToolUse:           boolPtr(true),
					StructuredOutputs: boolPtr(false), // mismatch vs catalog
					WebSearch:         boolPtr(true),  // mismatch vs catalog
				},
				{ID: "claude-opus-4-7"}, // informational uncataloged
			},
		},
		"oai": &stubProvider{
			name:     "openai",
			kind:     llmclient.ProviderKindOpenAI,
			authMode: llmclient.AuthModeAPIKey,
			caps:     llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion, llmclient.CapabilityToolUse),
			models: []llmclient.ModelInfo{
				{ID: "gpt-5", ToolUse: boolPtr(true)},
			},
		},
	}, nil, "")
	if err != nil {
		t.Fatalf("NewRouterFromProviders: %v", err)
	}

	rep := ReconcileRouter(context.Background(), router)
	if !rep.OK() {
		t.Fatalf("Report.OK() = false, want true (report=%+v)", rep)
	}
	if len(rep.Profiles) != 2 {
		t.Fatalf("len(Profiles) = %d, want 2", len(rep.Profiles))
	}

	ant := rep.Profiles[0]
	if ant.Status != StatusReconciled || ant.Blocking() {
		t.Fatalf("unexpected ant status: %+v", ant)
	}
	if ant.ListedCount != 2 {
		t.Fatalf("ant ListedCount = %d, want 2", ant.ListedCount)
	}
	if len(ant.UnlistedReferenced) != 0 {
		t.Fatalf("ant UnlistedReferenced = %v, want empty", ant.UnlistedReferenced)
	}
	if !slices.Equal(ant.Unlisted, []string{"claude-legacy-unused"}) {
		t.Fatalf("ant Unlisted = %v, want [claude-legacy-unused]", ant.Unlisted)
	}
	if !slices.Equal(ant.Uncataloged, []string{"claude-opus-4-7"}) {
		t.Fatalf("ant Uncataloged = %v, want [claude-opus-4-7]", ant.Uncataloged)
	}
	if len(ant.CapabilityMismatches) != 2 {
		t.Fatalf("ant CapabilityMismatches = %+v, want 2 mismatches", ant.CapabilityMismatches)
	}
	if ant.CapabilityMismatches[0].Capability != llmclient.CapabilityStructuredOutputs || !ant.CapabilityMismatches[0].CatalogHas || ant.CapabilityMismatches[0].Published {
		t.Fatalf("unexpected mismatch[0]: %+v", ant.CapabilityMismatches[0])
	}
	if ant.CapabilityMismatches[1].Capability != llmclient.CapabilityWebSearch || ant.CapabilityMismatches[1].CatalogHas || !ant.CapabilityMismatches[1].Published {
		t.Fatalf("unexpected mismatch[1]: %+v", ant.CapabilityMismatches[1])
	}

	oai := rep.Profiles[1]
	if oai.Status != StatusReconciled || len(oai.Unlisted) != 0 || len(oai.Uncataloged) != 0 || len(oai.CapabilityMismatches) != 0 {
		t.Fatalf("unexpected oai report: %+v", oai)
	}
}

func TestReconcileRouterBlockingUnlistedFallbackModel(t *testing.T) {
	pAnt := mustProfile(t, llmclient.ProviderProfileParams{ID: "ant", Kind: llmclient.ProviderKindAnthropic})
	catalog := []llmclient.ModelSpec{
		{Provider: "anthropic", ID: "claude-sonnet-4-6", ContextWindow: 200000, MaxOutput: 16000, Capabilities: llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion)},
		{Provider: "anthropic", ID: "claude-retired-fb", ContextWindow: 200000, MaxOutput: 16000, Capabilities: llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion)},
	}
	router, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{pAnt},
		Catalog:  catalog,
		Roles: map[string]agentloops.RoleConfig{
			"maker": {Target: "claude-sonnet-4-6", Fallback: []string{"claude-retired-fb"}, MaxTokens: 512},
		},
	}, map[string]llmclient.LlmProvider{
		"ant": &stubProvider{
			name:     "anthropic",
			kind:     llmclient.ProviderKindAnthropic,
			authMode: llmclient.AuthModeAPIKey,
			caps:     llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion),
			models:   []llmclient.ModelInfo{{ID: "claude-sonnet-4-6"}},
		},
	}, nil, "")
	if err != nil {
		t.Fatalf("NewRouterFromProviders: %v", err)
	}

	rep := ReconcileRouter(context.Background(), router)
	if rep.OK() {
		t.Fatalf("Report.OK() = true, want false when fallback model is unlisted")
	}
	if !rep.Profiles[0].Blocking() || !slices.Equal(rep.Profiles[0].UnlistedReferenced, []string{"claude-retired-fb"}) {
		t.Fatalf("unexpected profile report: %+v", rep.Profiles[0])
	}
}

func TestReconcileRouterUnsupportedAndErrors(t *testing.T) {
	pGem := mustProfile(t, llmclient.ProviderProfileParams{ID: "gem-vertex", Kind: llmclient.ProviderKindGemini})
	pReplay := mustProfile(t, llmclient.ProviderProfileParams{ID: "replay-oai", Kind: llmclient.ProviderKindOpenAI})
	pErr := mustProfile(t, llmclient.ProviderProfileParams{ID: "ant-revoked", Kind: llmclient.ProviderKindAnthropic})

	catalog := []llmclient.ModelSpec{
		{Provider: "gemini", ID: "gemini-2.5-pro", ContextWindow: 200000, MaxOutput: 16000, Capabilities: llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion)},
		{Provider: "openai", ID: "gpt-5", ContextWindow: 200000, MaxOutput: 16000, Capabilities: llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion)},
		{Provider: "anthropic", ID: "claude-sonnet-4-6", ContextWindow: 200000, MaxOutput: 16000, Capabilities: llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion)},
	}

	replay := llmclient.NewReplayProvider(llmclient.ProviderKindOpenAI, llmclient.LlmCassette{})

	// Unsupported profiles (Gemini Vertex gcp_adc + ReplayProvider) keep Report.OK() == true.
	okRouter, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{pGem, pReplay},
		Catalog:  catalog,
		Roles: map[string]agentloops.RoleConfig{
			"maker":   {Target: "gemini-2.5-pro", MaxTokens: 512},
			"checker": {Target: "gpt-5", MaxTokens: 512},
		},
	}, map[string]llmclient.LlmProvider{
		"gem-vertex": &stubProvider{
			name:     "gemini",
			kind:     llmclient.ProviderKindGemini,
			authMode: llmclient.AuthModeGCPADC,
			caps:     llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion),
			listErr:  llmclient.NewConfigurationError("ListModels is not supported for Gemini Vertex (gcp_adc)"),
		},
		"replay-oai": replay,
	}, nil, "")
	if err != nil {
		t.Fatalf("NewRouterFromProviders(okRouter): %v", err)
	}

	rep := ReconcileRouter(context.Background(), okRouter)
	if !rep.OK() {
		t.Fatalf("expected OK() == true for unsupported profiles, got %+v", rep)
	}
	for _, pr := range rep.Profiles {
		if pr.Status != StatusUnsupported || pr.Blocking() {
			t.Fatalf("profile %q: got status=%q blocking=%v, want unsupported/false", pr.ProfileID, pr.Status, pr.Blocking())
		}
	}

	// Auth failure (401 Status error) and closed provider MUST surface StatusError and fail OK().
	if err := replay.Close(); err != nil {
		t.Fatalf("replay.Close: %v", err)
	}
	errRouter, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{pErr, pReplay},
		Catalog:  catalog,
		Roles: map[string]agentloops.RoleConfig{
			"maker":   {Target: "claude-sonnet-4-6", MaxTokens: 512},
			"checker": {Target: "gpt-5", MaxTokens: 512},
		},
	}, map[string]llmclient.LlmProvider{
		"ant-revoked": &stubProvider{
			name:     "anthropic",
			kind:     llmclient.ProviderKindAnthropic,
			authMode: llmclient.AuthModeAPIKey,
			caps:     llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion),
			listErr:  llmclient.NewStatusError(401, "invalid api key"),
		},
		"replay-oai": replay, // already closed -> ConfigurationError("provider is closed") -> StatusError
	}, nil, "")
	if err != nil {
		t.Fatalf("NewRouterFromProviders(errRouter): %v", err)
	}

	errRep := ReconcileRouter(context.Background(), errRouter)
	if errRep.OK() {
		t.Fatalf("expected OK() == false on auth error and closed provider, got %+v", errRep)
	}
	for _, pr := range errRep.Profiles {
		if pr.Status != StatusError || !pr.Blocking() {
			t.Fatalf("profile %q: got status=%q blocking=%v, want error/true (reason=%q)", pr.ProfileID, pr.Status, pr.Blocking(), pr.Reason)
		}
	}
}

func TestReconcileRouterRespectsProfileServesScoping(t *testing.T) {
	pA := mustProfile(t, llmclient.ProviderProfileParams{
		ID:      "compat-a",
		Kind:    llmclient.ProviderKindOpenAICompatible,
		BaseURL: strPtr("http://127.0.0.1:8001"),
		Serves:  []string{"model-a"},
	})
	pB := mustProfile(t, llmclient.ProviderProfileParams{
		ID:      "compat-b",
		Kind:    llmclient.ProviderKindOpenAICompatible,
		BaseURL: strPtr("http://127.0.0.1:8002"),
		Serves:  []string{"model-b"},
	})
	catalog := []llmclient.ModelSpec{
		{Provider: "openai", ID: "model-a", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion)},
		{Provider: "openai", ID: "model-b", ContextWindow: 32000, MaxOutput: 4096, Capabilities: llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion)},
	}
	router, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{pA, pB},
		Catalog:  catalog,
		Roles: map[string]agentloops.RoleConfig{
			"maker":   {Target: "model-a", MaxTokens: 512},
			"checker": {Target: "model-b", MaxTokens: 512},
		},
	}, map[string]llmclient.LlmProvider{
		"compat-a": &stubProvider{
			name:     "compat-a",
			kind:     llmclient.ProviderKindOpenAICompatible,
			authMode: llmclient.AuthModeAPIKey,
			caps:     llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion),
			models:   []llmclient.ModelInfo{{ID: "model-a"}},
		},
		"compat-b": &stubProvider{
			name:     "compat-b",
			kind:     llmclient.ProviderKindOpenAICompatible,
			authMode: llmclient.AuthModeAPIKey,
			caps:     llmclient.NewCapabilitySet(llmclient.CapabilityBasicCompletion),
			models:   []llmclient.ModelInfo{{ID: "model-b"}},
		},
	}, nil, "")
	if err != nil {
		t.Fatalf("NewRouterFromProviders: %v", err)
	}

	rep := ReconcileRouter(context.Background(), router)
	if !rep.OK() {
		t.Fatalf("expected OK() == true, got %+v", rep)
	}
	for _, pr := range rep.Profiles {
		if len(pr.Unlisted) != 0 || len(pr.UnlistedReferenced) != 0 {
			t.Fatalf("profile %q reported false unlisted models across Serves() boundary: %+v", pr.ProfileID, pr)
		}
	}
}
