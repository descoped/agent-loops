package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/lifecycle"
	"github.com/descoped/agent-loops/store"
	llmclient "github.com/descoped/llm-client/go"
)

type scriptedReplaySource struct {
	llmclient.NoCalls
	kind  llmclient.ProviderKind
	caps  llmclient.ChatCapabilitySet
	mu    sync.Mutex
	resps []llmclient.LlmResponse
}

func (p *scriptedReplaySource) Name() string                 { return "scripted" }
func (p *scriptedReplaySource) Kind() llmclient.ProviderKind { return p.kind }
func (p *scriptedReplaySource) AuthMode() llmclient.ProviderAuthMode {
	return llmclient.AuthModeUnspecified
}
func (p *scriptedReplaySource) Chat() (llmclient.Chat, bool) { return p, true }

func (p *scriptedReplaySource) Capabilities() llmclient.ChatCapabilitySet { return p.caps.Clone() }
func (p *scriptedReplaySource) MinOutputTokens() uint32                   { return 1 }
func (p *scriptedReplaySource) Dispatch(_ context.Context, _ llmclient.LlmRequest) (*llmclient.LlmResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.resps) == 0 {
		return nil, llmclient.NewInternalError("scripted provider exhausted")
	}
	r := p.resps[0]
	p.resps = p.resps[1:]
	return &r, nil
}
func (p *scriptedReplaySource) DispatchStream(_ context.Context, _ llmclient.LlmRequest) (*llmclient.ChunkStream, error) {
	return nil, llmclient.NewCapabilityUnsupportedError(llmclient.CapabilityStreaming)
}
func (p *scriptedReplaySource) ListModels(_ context.Context) ([]llmclient.ModelInfo, error) {
	return nil, nil
}
func (p *scriptedReplaySource) Close() error { return nil }

func recordCassettes(t *testing.T) {
	t.Helper()
	caps := llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse, llmclient.CapabilityStructuredOutputs)
	sig := "sig-maker-rev0"
	costMaker := "0.0018"
	costRev := "0.0009"
	costChk := "0.0011"

	anthRec := llmclient.NewRecordingProvider(&scriptedReplaySource{
		kind: llmclient.ProviderKindAnthropic,
		caps: caps,
		resps: []llmclient.LlmResponse{
			// Turn 0: Maker calls read_file("notes.md")
			{
				ModelID: "claude-sonnet-4-6",
				Content: []llmclient.ContentBlock{
					llmclient.ThinkingBlock{Text: "Read notes.md first.", Signature: &sig, Provider: llmclient.ProviderKindAnthropic},
					llmclient.ToolUseBlock{ID: "call-read-1", Name: "read_file", Input: map[string]any{"path": "notes.md"}},
				},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(120), OutputTokens: u64Ptr(35)},
			},
			// Turn 1: Maker drafts prose
			{
				ModelID:      "claude-sonnet-4-6",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Drafted initial release digest."}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(180), OutputTokens: u64Ptr(28)},
			},
			// Turn 2: Finalize turn (intentionally cites unknown fact-999 so FactVerifier rejects)
			{
				ModelID:       "claude-sonnet-4-6",
				Content:       []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"# Weekly Digest\n\n- v0.1.0 core loop and stores landed.\n- Unverified claim.\n","citations":["fact-1","fact-999"]}`}},
				FinishReason:  llmclient.FinishReasonEndTurn{},
				Usage:         &llmclient.TokenUsage{InputTokens: u64Ptr(210), OutputTokens: u64Ptr(45)},
				UpstreamRoute: &llmclient.UpstreamRoute{SettledCostUSD: &costMaker},
			},
		},
	})

	oaiRec := llmclient.NewRecordingProvider(&scriptedReplaySource{
		kind: llmclient.ProviderKindOpenAI,
		caps: caps,
		resps: []llmclient.LlmResponse{
			// Round 0 Checker: verifies draft & flags unverified claim
			{
				ModelID:      "gpt-5.4",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Found unverified citation fact-999."}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(140), OutputTokens: u64Ptr(20)},
			},
			{
				ModelID:       "gpt-5.4",
				Content:       []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"passed":false,"summary":"unverified claim","issues":[{"severity":"error","code":"unsupported_claim","message":"Remove unverified claim and cite fact-2 for offline replay tests.","evidence_ref":"fact-999"}]}`}},
				FinishReason:  llmclient.FinishReasonEndTurn{},
				Usage:         &llmclient.TokenUsage{InputTokens: u64Ptr(165), OutputTokens: u64Ptr(42)},
				UpstreamRoute: &llmclient.UpstreamRoute{SettledCostUSD: &costChk},
			},
			// Round 1 Revision (fresh cross-vendor conversation on openai/gpt-5.4-mini)
			{
				ModelID:      "gpt-5.4-mini",
				Content:      []llmclient.ContentBlock{llmclient.ToolUseBlock{ID: "call-read-2", Name: "read_file", Input: map[string]any{"path": "notes.md"}}},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(190), OutputTokens: u64Ptr(24)},
			},
			{
				ModelID:      "gpt-5.4-mini",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Revised digest using only verified facts fact-1 and fact-2."}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(230), OutputTokens: u64Ptr(26)},
			},
			{
				ModelID:       "gpt-5.4-mini",
				Content:       []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"# Weekly Digest\n\n- Release v0.1.0 completed core loop and zero-dep store milestones (fact-1).\n- All integration tests execute offline via replay cassettes (fact-2).\n","citations":["fact-1","fact-2"]}`}},
				FinishReason:  llmclient.FinishReasonEndTurn{},
				Usage:         &llmclient.TokenUsage{InputTokens: u64Ptr(260), OutputTokens: u64Ptr(52)},
				UpstreamRoute: &llmclient.UpstreamRoute{SettledCostUSD: &costRev},
			},
			// Round 1 Checker: verifies revised digest -> Passed=true
			{
				ModelID:      "gpt-5.4",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "All claims match fact-1 and fact-2."}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(160), OutputTokens: u64Ptr(18)},
			},
			{
				ModelID:       "gpt-5.4",
				Content:       []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"passed":true,"summary":"all claims grounded in cited facts","issues":[]}`}},
				FinishReason:  llmclient.FinishReasonEndTurn{},
				Usage:         &llmclient.TokenUsage{InputTokens: u64Ptr(185), OutputTokens: u64Ptr(28)},
				UpstreamRoute: &llmclient.UpstreamRoute{SettledCostUSD: &costChk},
			},
		},
	})

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := seedWorkspace(wsDir); err != nil {
		t.Fatalf("seedWorkspace: %v", err)
	}
	fixedNow := func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
	if _, err := runDigest(context.Background(), filepath.Join(tmp, "state"), wsDir, "weekly-digest-2026-w51", "run-digest-1", fixedNow, map[string]llmclient.Provider{
		"anthropic": anthRec,
		"openai":    oaiRec,
	}); err != nil {
		t.Fatalf("record runDigest: %v", err)
	}

	writeCas := func(path string, cas llmclient.LlmCassette) {
		raw, err := json.MarshalIndent(cas, "", "  ")
		if err != nil {
			t.Fatalf("marshal cassette: %v", err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
			t.Fatalf("write cassette %s: %v", path, err)
		}
	}
	writeCas(filepath.Join("cassettes", "anthropic.json"), anthRec.IntoCassette("fact-checked-digest-anthropic"))
	writeCas(filepath.Join("cassettes", "openai.json"), oaiRec.IntoCassette("fact-checked-digest-openai"))
}

func TestFactCheckedDigestEndToEndOffline(t *testing.T) {
	if os.Getenv("RECORD_CASSETTES") == "1" {
		recordCassettes(t)
		return
	}

	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := seedWorkspace(wsDir); err != nil {
		t.Fatalf("seedWorkspace: %v", err)
	}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	providers, err := loadReplayProviders()
	if err != nil {
		t.Fatalf("loadReplayProviders: %v", err)
	}

	out, err := runDigest(context.Background(), stateDir, wsDir, "weekly-digest-2026-w51", "run-digest-1", clock, providers)
	if err != nil {
		t.Fatalf("runDigest: %v", err)
	}
	if out.Result.StopReason != agentloops.StopNeedsApproval {
		t.Fatalf("expected StopNeedsApproval, got %s", out.Result.StopReason)
	}
	if out.Result.Usage.Revisions != 1 {
		t.Fatalf("expected 1 cross-vendor revision, got %d", out.Result.Usage.Revisions)
	}
	if len(out.Result.Artifact.Citations) != 2 || out.Result.Artifact.Citations[0] != "fact-1" || out.Result.Artifact.Citations[1] != "fact-2" {
		t.Fatalf("unexpected final citations: %+v", out.Result.Artifact.Citations)
	}
	if !strings.Contains(out.Result.Artifact.Content, "v0.1.0") {
		t.Fatalf("unexpected final content: %s", out.Result.Artifact.Content)
	}

	// Verify state persisted via CAS and ApprovalCheckpoint validates cleanly on resume.
	fsStore, err := store.NewFSStateStore(filepath.Join(stateDir, "state"))
	if err != nil {
		t.Fatalf("NewFSStateStore: %v", err)
	}
	doc, err := fsStore.Load(context.Background(), out.StateKey)
	if err != nil {
		t.Fatalf("Load persisted draft: %v", err)
	}
	approvedHash := lifecycle.HashArtifact(out.Result.Artifact)
	if err := lifecycle.CheckResume(now.Add(15*time.Minute), out.Checkpoint, doc.Version, approvedHash); err != nil {
		t.Fatalf("CheckResume valid failed: %v", err)
	}
	if err := lifecycle.CheckResume(now.Add(48*time.Hour), out.Checkpoint, doc.Version, approvedHash); !errors.Is(err, lifecycle.ErrCheckpointExpired) {
		t.Fatalf("expected ErrCheckpointExpired, got %v", err)
	}
	if err := lifecycle.CheckResume(now.Add(15*time.Minute), out.Checkpoint, "drifted-version", approvedHash); !errors.Is(err, lifecycle.ErrCheckpointDrift) {
		t.Fatalf("expected ErrCheckpointDrift, got %v", err)
	}
	if err := lifecycle.CheckResume(now.Add(15*time.Minute), out.Checkpoint, doc.Version, "tampered-hash"); !errors.Is(err, lifecycle.ErrArtifactMismatch) {
		t.Fatalf("expected ErrArtifactMismatch, got %v", err)
	}

	// Verify JSONL trace file was written and contains run_start, verify_end, and run_end.
	traceBytes, err := os.ReadFile(out.TracePath)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	traceStr := string(traceBytes)
	for _, want := range []string{`"kind":"run_start"`, `"kind":"verify_end"`, `"kind":"run_end"`} {
		if !strings.Contains(traceStr, want) {
			t.Fatalf("trace missing %s:\n%s", want, traceStr)
		}
	}

	// Duplicate run with same idempotency key short-circuits via ClaimRun with 0 LLM tokens!
	providers2, err := loadReplayProviders()
	if err != nil {
		t.Fatalf("loadReplayProviders 2: %v", err)
	}
	dupOut, err := runDigest(context.Background(), stateDir, wsDir, "weekly-digest-2026-w51", "run-digest-2", clock, providers2)
	if err != nil {
		t.Fatalf("duplicate runDigest: %v", err)
	}
	if dupOut.Result.StopReason != agentloops.StopShortCircuited || dupOut.Result.Usage.TotalTokens() != 0 {
		t.Fatalf("expected StopShortCircuited with 0 tokens, got stop=%s tokens=%d", dupOut.Result.StopReason, dupOut.Result.Usage.TotalTokens())
	}
}

func u64Ptr(v uint64) *uint64 { return &v }
