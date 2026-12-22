// Package health provides opt-in pre-flight catalog reconciliation for
// agent-loops Routers backed by llmclient.LlmProvider.ListModels and
// llmclient.ReconcileCatalog.
//
// ReconcileRouter is strictly opt-in: it is never called implicitly during
// NewRouter, preserving zero-network startup, offline cassette determinism,
// and minimal serverless cold starts. It never mutates the Router's catalog.
package health

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

// ProfileStatus is the truthful tri-state outcome of reconciling one profile.
type ProfileStatus string

const (
	// StatusReconciled indicates ListModels succeeded and the profile's catalog
	// was compared against the platform's live model list.
	StatusReconciled ProfileStatus = "reconciled"
	// StatusUnsupported indicates the provider does not support ListModels (for
	// example Gemini Vertex gcp_adc or ReplayProvider). It neither fails health
	// checks nor falsely claims catalog verification.
	StatusUnsupported ProfileStatus = "unsupported"
	// StatusError indicates ListModels failed (for example auth 401/403,
	// transport timeout, cancellation, parse failure, or a closed provider).
	StatusError ProfileStatus = "error"
)

// CapabilityMismatch records a disagreement between a catalog ModelSpec's
// declared capabilities and a non-nil capability published by the provider's
// ModelInfo.
type CapabilityMismatch struct {
	Model      string
	Capability llmclient.ProviderCapability
	CatalogHas bool
	Published  bool
}

// ProfileReport holds the catalog reconciliation outcome for a single profile.
type ProfileReport struct {
	ProfileID            string
	ProviderKind         llmclient.ProviderKind
	AuthMode             llmclient.ProviderAuthMode
	Status               ProfileStatus
	Reason               string
	Err                  error
	ListedCount          int
	UnlistedReferenced   []string
	Unlisted             []string
	Uncataloged          []string
	CapabilityMismatches []CapabilityMismatch
}

// Blocking reports whether this profile failed health validation: either
// StatusError, or StatusReconciled with at least one active role/fallback model
// missing from the provider's model list.
func (p ProfileReport) Blocking() bool {
	switch p.Status {
	case StatusError:
		return true
	case StatusReconciled:
		return len(p.UnlistedReferenced) > 0
	case StatusUnsupported:
		return false
	default:
		return true
	}
}

// Report aggregates per-profile catalog reconciliation results for a Router.
type Report struct {
	Profiles []ProfileReport
}

// OK reports true iff at least one profile was checked, no profile is in
// StatusError, and no reconciled profile is missing an active role/fallback
// model. StatusUnsupported profiles and informational drift (Uncataloged or
// unreferenced Unlisted models) do not cause OK to return false.
func (r Report) OK() bool {
	if len(r.Profiles) == 0 {
		return false
	}
	for _, p := range r.Profiles {
		if p.Blocking() {
			return false
		}
	}
	return true
}

// ReconcileRouter calls ListModels on each provider configured on router and
// reconciles the results against the router's catalog and active roles.
//
// Active role targets and fallbacks missing from a reconciled provider's model
// list are surfaced in ProfileReport.UnlistedReferenced (blocking). Newly
// listed provider models not in the catalog appear in Uncataloged
// (informational), and non-nil capability disagreements appear in
// CapabilityMismatches.
func ReconcileRouter(ctx context.Context, router *agentloops.Router) Report {
	if router == nil {
		return Report{}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	profiles := router.Profiles()
	catalog := router.Catalog()
	referencedByProfile := collectReferencedModels(router.Roles(), catalog, profiles)

	report := Report{
		Profiles: make([]ProfileReport, 0, len(profiles)),
	}
	for _, prof := range profiles {
		report.Profiles = append(report.Profiles, reconcileProfile(ctx, router, prof, catalog, referencedByProfile[prof.ID()]))
	}
	return report
}

func collectReferencedModels(
	roles map[string]agentloops.RoleConfig,
	catalog []llmclient.ModelSpec,
	profiles []*llmclient.ProviderProfile,
) map[string]map[string]struct{} {
	out := make(map[string]map[string]struct{}, len(profiles))
	for _, name := range slices.Sorted(maps.Keys(roles)) {
		rc := roles[name]
		targets := make([]string, 0, 1+len(rc.Fallback))
		targets = append(targets, rc.Target)
		targets = append(targets, rc.Fallback...)
		for _, target := range targets {
			route, err := llmclient.ResolveModelRoute(target, catalog, profiles)
			if err != nil {
				continue
			}
			if out[route.ProfileID] == nil {
				out[route.ProfileID] = map[string]struct{}{}
			}
			out[route.ProfileID][route.CanonicalModel] = struct{}{}
		}
	}
	return out
}

func reconcileProfile(
	ctx context.Context,
	router *agentloops.Router,
	prof *llmclient.ProviderProfile,
	catalog []llmclient.ModelSpec,
	referenced map[string]struct{},
) ProfileReport {
	pr := ProfileReport{
		ProfileID:    prof.ID(),
		ProviderKind: prof.Kind(),
	}
	prov, ok := router.Provider(prof.ID())
	if !ok || prov == nil {
		pr.Status = StatusError
		pr.Reason = "provider missing for profile"
		return pr
	}
	pr.AuthMode = prov.AuthMode()

	listed, err := prov.ListModels(ctx)
	if err != nil {
		if isUnsupportedListModels(prov, err) {
			pr.Status = StatusUnsupported
			pr.Reason = err.Error()
			pr.Err = err
			return pr
		}
		pr.Status = StatusError
		pr.Reason = err.Error()
		pr.Err = err
		return pr
	}

	profileCatalog := filterCatalogForProfile(prof, catalog)
	rec := llmclient.ReconcileCatalog(prof.Kind(), profileCatalog, listed)

	unlistedRef := make([]string, 0)
	for _, id := range rec.Unlisted {
		if _, active := referenced[id]; active {
			unlistedRef = append(unlistedRef, id)
		}
	}

	pr.Status = StatusReconciled
	pr.ListedCount = len(listed)
	pr.UnlistedReferenced = unlistedRef
	pr.Unlisted = rec.Unlisted
	pr.Uncataloged = rec.Uncataloged
	pr.CapabilityMismatches = findCapabilityMismatches(prof.Kind(), profileCatalog, listed)
	return pr
}

func isUnsupportedListModels(prov llmclient.LlmProvider, err error) bool {
	perr, ok := errors.AsType[*llmclient.LlmProviderError](err)
	if !ok {
		return false
	}
	switch perr.Kind {
	case llmclient.ErrKindCapabilityUnsupported:
		return true
	case llmclient.ErrKindConfiguration:
		msg := strings.ToLower(perr.Message)
		if strings.Contains(msg, "closed") {
			return false
		}
		if prov.Kind() == llmclient.ProviderKindGemini && prov.AuthMode() == llmclient.AuthModeGCPADC {
			return true
		}
		return strings.Contains(msg, "not supported") || strings.Contains(msg, "does not support")
	case llmclient.ErrKindCancelled, llmclient.ErrKindRateLimited, llmclient.ErrKindTransient,
		llmclient.ErrKindUpstreamTimeout, llmclient.ErrKindHTTP, llmclient.ErrKindContextExceeded,
		llmclient.ErrKindFiltered, llmclient.ErrKindStatus, llmclient.ErrKindParse, llmclient.ErrKindInternal:
		return false
	}
	return false
}

func filterCatalogForProfile(prof *llmclient.ProviderProfile, catalog []llmclient.ModelSpec) []llmclient.ModelSpec {
	serves := prof.Serves()
	if len(serves) == 0 {
		return catalog
	}
	out := make([]llmclient.ModelSpec, 0, len(catalog))
	for _, spec := range catalog {
		if spec.Provider == prof.Kind().CatalogProvider() && !slices.Contains(serves, spec.ID) {
			continue
		}
		out = append(out, spec)
	}
	return out
}

func findCapabilityMismatches(kind llmclient.ProviderKind, catalog []llmclient.ModelSpec, listed []llmclient.ModelInfo) []CapabilityMismatch {
	catKey := kind.CatalogProvider()
	byID := make(map[string]llmclient.ModelSpec, len(catalog))
	for _, spec := range catalog {
		if spec.Provider == catKey {
			byID[spec.ID] = spec
		}
	}
	mismatches := make([]CapabilityMismatch, 0)
	for _, info := range listed {
		spec, ok := byID[info.ID]
		if !ok {
			continue
		}
		mismatches = checkCap(mismatches, spec, llmclient.CapabilityToolUse, info.ToolUse)
		mismatches = checkCap(mismatches, spec, llmclient.CapabilityStructuredOutputs, info.StructuredOutputs)
		mismatches = checkCap(mismatches, spec, llmclient.CapabilityWebSearch, info.WebSearch)
		mismatches = checkCap(mismatches, spec, llmclient.CapabilityCodeExecution, info.CodeExecution)
	}
	slices.SortFunc(mismatches, func(a, b CapabilityMismatch) int {
		if c := cmp.Compare(a.Model, b.Model); c != 0 {
			return c
		}
		return cmp.Compare(string(a.Capability), string(b.Capability))
	})
	return mismatches
}

func checkCap(dst []CapabilityMismatch, spec llmclient.ModelSpec, capKey llmclient.ProviderCapability, published *bool) []CapabilityMismatch {
	if published == nil {
		return dst
	}
	has := spec.Capabilities.Has(capKey)
	if has == *published {
		return dst
	}
	return append(dst, CapabilityMismatch{
		Model:      spec.ID,
		Capability: capKey,
		CatalogHas: has,
		Published:  *published,
	})
}
