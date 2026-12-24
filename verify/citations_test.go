package verify_test

import (
	"context"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/store"
	"github.com/descoped/agent-loops/verify"
	llmclient "github.com/descoped/llm-client/go"
)

func ptrStr(s string) *string { return &s }
func ptrU64(v uint64) *uint64 { return &v }

func TestExtractCitationsRuneSafeAndDedup(t *testing.T) {
	// Multi-byte Norwegian UTF-8 characters verify rune-based (not byte-based) slicing.
	text := "Øverst i Ålesund: sikkerhetsoppdatering."
	// Runes: "Øverst i Ålesund" is runes [0:16].
	msgs := []llmclient.Message{
		llmclient.UserMessage("ignored user message"),
		{
			Role: llmclient.RoleAssistant,
			Content: []llmclient.ContentBlock{
				llmclient.TextBlock{
					Text: text,
					Citations: []llmclient.Citation{
						{URL: ptrStr("https://docs.descoped.io/security"), Title: ptrStr("Security"), Start: ptrU64(0), End: ptrU64(16), Page: ptrU64(2)},
						// Exact duplicate should be deduplicated.
						{URL: ptrStr("https://docs.descoped.io/security"), Title: ptrStr("Security"), Start: ptrU64(0), End: ptrU64(16), Page: ptrU64(2)},
						// Out-of-range end offset must not panic; span text stays empty.
						{FileID: ptrStr("file-1"), ContainerID: ptrStr("cnt-1"), Start: ptrU64(5), End: ptrU64(999)},
					},
				},
			},
		},
	}

	got := verify.ExtractCitations(msgs)
	if len(got) != 2 {
		t.Fatalf("expected 2 deduplicated citations, got %d: %+v", len(got), got)
	}
	if got[0].Text != "Øverst i Ålesund" || got[0].URL != "https://docs.descoped.io/security" || got[0].Page == nil || *got[0].Page != 2 {
		t.Fatalf("unexpected first extracted citation: %+v", got[0])
	}
	if got[1].FileID != "file-1" || got[1].ContainerID != "cnt-1" || got[1].Text != "" {
		t.Fatalf("unexpected second extracted citation: %+v", got[1])
	}

	vPass := verify.VerifyCitations(got, verify.CitationPolicy{
		AllowedDomains: []string{"descoped.io"},
		MinCitations:   1,
		RequireHTTPS:   true,
	})
	if !vPass.Passed {
		t.Fatalf("expected policy pass, got %+v", vPass)
	}

	vFail := verify.VerifyCitations(got, verify.CitationPolicy{
		BlockedDomains: []string{"descoped.io"},
	})
	if vFail.Passed || len(vFail.Issues) != 1 || vFail.Issues[0].Code != "blocked_citation_domain" {
		t.Fatalf("expected blocked_citation_domain, got %+v", vFail)
	}
}

func TestCitationPolicyVerifier(t *testing.T) {
	ctx := context.Background()
	facts := store.NewMemoryFactStore()
	_ = facts.Append(ctx,
		agentloops.Fact{ID: "f-ok", Subject: "s", Predicate: "p", Object: "o", Source: "https://go.dev/doc/go1.26"},
		agentloops.Fact{ID: "f-bad", Subject: "s", Predicate: "p", Object: "o", Source: "http://evil.example/post"},
	)

	v := verify.NewCitationPolicyVerifier(verify.CitationPolicy{
		AllowedDomains: []string{"go.dev", "descoped.io"},
		MinCitations:   1,
		RequireHTTPS:   true,
	})

	// Pass with direct URL + allowed FactStore URL source.
	res, err := v.Verify(ctx, agentloops.Artifact{
		Citations: []string{"https://blog.descoped.io/news", "f-ok"},
	}, facts)
	if err != nil || !res.Passed {
		t.Fatalf("expected pass, got verdict=%+v err=%v", res, err)
	}

	// Fail on insecure http:// scheme from cited FactStore source.
	res2, err := v.Verify(ctx, agentloops.Artifact{
		Citations: []string{"f-bad"},
	}, facts)
	if err != nil || res2.Passed || len(res2.Issues) != 1 || res2.Issues[0].Code != "insecure_citation_scheme" {
		t.Fatalf("expected insecure_citation_scheme, got verdict=%+v err=%v", res2, err)
	}

	// Fail on disallowed domain.
	res3, err := v.Verify(ctx, agentloops.Artifact{
		Citations: []string{"https://untrusted.org/a"},
	}, nil)
	if err != nil || res3.Passed || len(res3.Issues) != 1 || res3.Issues[0].Code != "disallowed_citation_domain" {
		t.Fatalf("expected disallowed_citation_domain, got verdict=%+v err=%v", res3, err)
	}

	// Fail on MinCitations not met.
	res4, err := v.Verify(ctx, agentloops.Artifact{}, nil)
	if err != nil || res4.Passed || len(res4.Issues) != 1 || res4.Issues[0].Code != "insufficient_citations" {
		t.Fatalf("expected insufficient_citations, got verdict=%+v err=%v", res4, err)
	}

	// A repeated URL counts once.
	twice := verify.NewCitationPolicyVerifier(verify.CitationPolicy{MinCitations: 2})
	resTwice, err := twice.Verify(ctx, agentloops.Artifact{Citations: []string{"https://go.dev/a", "https://go.dev/a"}}, nil)
	if err != nil || resTwice.Passed || resTwice.Issues[0].Code != "insufficient_citations" {
		t.Fatalf("expected insufficient_citations for a repeated URL, got verdict=%+v err=%v", resTwice, err)
	}

	// Fail closed on unresolved fact ID (must NOT count toward MinCitations).
	res5, err := v.Verify(ctx, agentloops.Artifact{Citations: []string{"no-such-fact"}}, facts)
	if err != nil || res5.Passed || len(res5.Issues) < 2 {
		t.Fatalf("expected unknown_citation + insufficient_citations, got verdict=%+v err=%v", res5, err)
	}
	// Fail closed when facts is nil and fact IDs are cited.
	res6, err := v.Verify(ctx, agentloops.Artifact{Citations: []string{"f-ok"}}, nil)
	if err != nil || res6.Passed || res6.Issues[0].Code != "missing_fact_reader" {
		t.Fatalf("expected missing_fact_reader, got verdict=%+v err=%v", res6, err)
	}
	// Fail closed on non-HTTP schemes (ftp://, javascript:).
	for _, bad := range []string{"ftp://evil.example/x", "javascript:alert(1)"} {
		resBad, err := v.Verify(ctx, agentloops.Artifact{Citations: []string{bad}}, facts)
		if err != nil || resBad.Passed {
			t.Fatalf("expected %q to fail closed, got verdict=%+v err=%v", bad, resBad, err)
		}
	}
	// Consistent MinCitations counting across direct URL + resolved non-URL fact.
	_ = facts.Append(ctx, agentloops.Fact{ID: "f-local", Subject: "s", Predicate: "p", Object: "o", Source: "local-file"})
	v2 := verify.NewCitationPolicyVerifier(verify.CitationPolicy{AllowedDomains: []string{"descoped.io"}, MinCitations: 2, RequireHTTPS: true})
	resMixed, err := v2.Verify(ctx, agentloops.Artifact{Citations: []string{"https://descoped.io/a", "f-local"}}, facts)
	if err != nil || !resMixed.Passed {
		t.Fatalf("expected 1 URL + 1 resolved non-URL fact to satisfy MinCitations=2, got verdict=%+v err=%v", resMixed, err)
	}
}
