package verify

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"strings"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

// ExtractedCitation represents a structured provider citation extracted from
// assistant TextBlock.Citations with Unicode code-point (rune) text slicing.
type ExtractedCitation struct {
	Text        string
	URL         string
	FileID      string
	ContainerID string
	Title       string
	CitedText   string
	Page        *uint64
	Start       *uint64
	End         *uint64
}

// ExtractCitations collects deduplicated citations from assistant TextBlocks
// across messages, safely slicing TextBlock.Text by Unicode code points (runes).
func ExtractCitations(messages []llmclient.Message) []ExtractedCitation {
	type dedupKey struct {
		url, fileID, containerID, title, citedText, text string
		page                                             uint64
		hasPage                                          bool
	}
	seen := map[dedupKey]struct{}{}
	var out []ExtractedCitation
	for _, msg := range messages {
		if msg.Role != llmclient.RoleAssistant {
			continue
		}
		for _, block := range msg.Content {
			tb, ok := block.(llmclient.TextBlock)
			if !ok || len(tb.Citations) == 0 {
				continue
			}
			var runes []rune
			for _, c := range tb.Citations {
				var spanText string
				if c.Start != nil && c.End != nil && *c.Start < *c.End {
					if runes == nil {
						runes = []rune(tb.Text)
					}
					if *c.End <= uint64(len(runes)) {
						spanText = string(runes[*c.Start:*c.End])
					}
				}
				ec := ExtractedCitation{
					Text:        spanText,
					URL:         derefStr(c.URL),
					FileID:      derefStr(c.FileID),
					ContainerID: derefStr(c.ContainerID),
					Title:       derefStr(c.Title),
					CitedText:   derefStr(c.CitedText),
					Page:        cloneUint64Ptr(c.Page),
					Start:       cloneUint64Ptr(c.Start),
					End:         cloneUint64Ptr(c.End),
				}
				k := dedupKey{
					url: ec.URL, fileID: ec.FileID, containerID: ec.ContainerID,
					title: ec.Title, citedText: ec.CitedText, text: ec.Text,
				}
				if ec.Page != nil {
					k.page, k.hasPage = *ec.Page, true
				}
				if _, dup := seen[k]; dup {
					continue
				}
				seen[k] = struct{}{}
				out = append(out, ec)
			}
		}
	}
	return out
}

// CitationPolicy configures mechanical URL/domain citation checks (0 LLM tokens).
type CitationPolicy struct {
	Name           string
	AllowedDomains []string
	BlockedDomains []string
	MinCitations   int
	RequireHTTPS   bool
}

// VerifyCitations mechanically checks extracted citations against policy.
func VerifyCitations(citations []ExtractedCitation, policy CitationPolicy) agentloops.Verdict {
	name := cmp.Or(strings.TrimSpace(policy.Name), "citations")
	var urls []string
	for _, c := range citations {
		if u := strings.TrimSpace(c.URL); u != "" {
			urls = append(urls, u)
		}
	}
	return verifyURLList(name, urls, len(citations), policy)
}

// CitationPolicyVerifier mechanically verifies URL citations in Artifact.Citations
// (and URL sources of cited FactStore records) against domain/scheme rules with 0 LLM tokens.
type CitationPolicyVerifier struct {
	policy CitationPolicy
}

var _ agentloops.Verifier = (*CitationPolicyVerifier)(nil)

// NewCitationPolicyVerifier creates a mechanical CitationPolicyVerifier.
func NewCitationPolicyVerifier(policy CitationPolicy) *CitationPolicyVerifier {
	policy.Name = cmp.Or(strings.TrimSpace(policy.Name), "citations")
	return &CitationPolicyVerifier{policy: policy}
}

func (v *CitationPolicyVerifier) Name() string { return v.policy.Name }

func (v *CitationPolicyVerifier) Verify(ctx context.Context, artifact agentloops.Artifact, facts agentloops.FactReader) (agentloops.Verdict, error) {
	if ctx != nil && ctx.Err() != nil {
		return agentloops.Verdict{}, ctx.Err()
	}
	var urls, factIDs []string
	var issues []agentloops.Issue
	seenFact := map[string]struct{}{}
	for _, raw := range artifact.Citations {
		s := strings.TrimSpace(raw)
		if s == "" {
			issues = append(issues, agentloops.Issue{
				Severity: "error",
				Code:     "invalid_citation",
				Message:  "citation must not be blank",
			})
			continue
		}
		if looksLikeURL(s) {
			urls = append(urls, s)
			continue
		}
		if _, dup := seenFact[s]; !dup {
			seenFact[s] = struct{}{}
			factIDs = append(factIDs, s)
		}
	}
	resolvedFacts := 0
	if len(factIDs) > 0 {
		if facts == nil {
			issues = append(issues, agentloops.Issue{
				Severity: "error",
				Code:     "missing_fact_reader",
				Message:  "cannot verify fact citations without a fact reader",
			})
		} else {
			found, err := facts.Query(ctx, agentloops.FactQuery{IDs: factIDs})
			if err != nil {
				return agentloops.Verdict{}, fmt.Errorf("query cited facts: %w", err)
			}
			byID := make(map[string]agentloops.Fact, len(found))
			for _, f := range found {
				byID[f.ID] = f
			}
			for _, id := range factIDs {
				f, ok := byID[id]
				if !ok {
					issues = append(issues, agentloops.Issue{
						Severity:    "error",
						Code:        "unknown_citation",
						Message:     fmt.Sprintf("citation %q not found in fact store", id),
						EvidenceRef: id,
					})
					continue
				}
				resolvedFacts++
				if src := strings.TrimSpace(f.Source); looksLikeURL(src) {
					urls = append(urls, src)
				}
			}
		}
	}
	// Count only resolved citations (direct URLs + resolved fact records).
	verdict := verifyURLList(v.policy.Name, urls, len(urls)+resolvedFacts-countFactURLs(urls, artifact.Citations), v.policy)
	if len(issues) > 0 {
		verdict.Passed = false
		verdict.Issues = append(issues, verdict.Issues...)
		verdict.Summary = fmt.Sprintf("%d citation policy violation(s)", len(verdict.Issues))
	}
	return verdict, nil
}

func countFactURLs(allURLs, rawCitations []string) int {
	direct := 0
	for _, raw := range rawCitations {
		if looksLikeURL(strings.TrimSpace(raw)) {
			direct++
		}
	}
	return max(0, len(allURLs)-direct)
}

func verifyURLList(name string, urls []string, total int, policy CitationPolicy) agentloops.Verdict {
	var issues []agentloops.Issue
	if policy.MinCitations > 0 && total < policy.MinCitations {
		issues = append(issues, agentloops.Issue{
			Severity: "error",
			Code:     "insufficient_citations",
			Message:  fmt.Sprintf("found %d citation(s), require at least %d", total, policy.MinCitations),
		})
	}
	for _, raw := range urls {
		parsed, err := url.Parse(raw)
		scheme := ""
		if parsed != nil {
			scheme = strings.ToLower(parsed.Scheme)
		}
		if err != nil || scheme == "" {
			issues = append(issues, agentloops.Issue{
				Severity:    "error",
				Code:        "invalid_citation_url",
				Message:     fmt.Sprintf("invalid citation URL %q", raw),
				EvidenceRef: raw,
			})
			continue
		}
		if policy.RequireHTTPS && scheme != "https" {
			issues = append(issues, agentloops.Issue{
				Severity:    "error",
				Code:        "insecure_citation_scheme",
				Message:     fmt.Sprintf("citation %q must use https", raw),
				EvidenceRef: raw,
			})
			continue
		}
		if scheme != "http" && scheme != "https" {
			issues = append(issues, agentloops.Issue{
				Severity:    "error",
				Code:        "disallowed_citation_scheme",
				Message:     fmt.Sprintf("citation %q uses unsupported scheme %q", raw, scheme),
				EvidenceRef: raw,
			})
			continue
		}
		if parsed.Hostname() == "" {
			issues = append(issues, agentloops.Issue{
				Severity:    "error",
				Code:        "invalid_citation_url",
				Message:     fmt.Sprintf("citation URL %q missing host", raw),
				EvidenceRef: raw,
			})
			continue
		}
		host := strings.ToLower(parsed.Hostname())
		if matchesAnyDomain(host, policy.BlockedDomains) {
			issues = append(issues, agentloops.Issue{
				Severity:    "error",
				Code:        "blocked_citation_domain",
				Message:     fmt.Sprintf("citation host %q is blocked", host),
				EvidenceRef: raw,
			})
			continue
		}
		if len(policy.AllowedDomains) > 0 && !matchesAnyDomain(host, policy.AllowedDomains) {
			issues = append(issues, agentloops.Issue{
				Severity:    "error",
				Code:        "disallowed_citation_domain",
				Message:     fmt.Sprintf("citation host %q is not in allowed domains", host),
				EvidenceRef: raw,
			})
		}
	}
	if len(issues) > 0 {
		return agentloops.Verdict{
			Passed:   false,
			Verifier: name,
			Summary:  fmt.Sprintf("%d citation policy violation(s)", len(issues)),
			Issues:   issues,
		}
	}
	return agentloops.Verdict{
		Passed:   true,
		Verifier: name,
		Summary:  fmt.Sprintf("verified %d citation URL(s)", len(urls)),
	}
}

func matchesAnyDomain(host string, domains []string) bool {
	for _, d := range domains {
		d = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d), "."))
		if d == "" {
			continue
		}
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

func looksLikeURL(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	parsed, err := url.Parse(s)
	if err != nil || parsed.Scheme == "" {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "ftp", "file", "javascript", "data", "vbscript", "mailto":
		return true
	default:
		return false
	}
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func cloneUint64Ptr(p *uint64) *uint64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
