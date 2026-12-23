package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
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
	sig := "sig-maker-fix"
	costMaker := "0.0024"
	costChk := "0.0012"

	anthRec := llmclient.NewRecordingProvider(&scriptedReplaySource{
		kind: llmclient.ProviderKindAnthropic,
		caps: caps,
		resps: []llmclient.LlmResponse{
			// Turn 0: Maker inspects add.go
			{
				ModelID: "claude-sonnet-4-6",
				Content: []llmclient.ContentBlock{
					llmclient.ThinkingBlock{Text: "Inspect add.go to locate the off-by-one bug.", Signature: &sig, Provider: llmclient.ProviderKindAnthropic},
					llmclient.ToolUseBlock{ID: "call-read-add", Name: "read_file", Input: map[string]any{"path": "add.go"}},
				},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(240), OutputTokens: u64Ptr(40)},
			},
			// Turn 1: Maker fixes the off-by-one bug via edit_file
			{
				ModelID: "claude-sonnet-4-6",
				Content: []llmclient.ContentBlock{
					llmclient.ToolUseBlock{
						ID:   "call-edit-add",
						Name: "edit_file",
						Input: map[string]any{
							"path":        "add.go",
							"target":      "return a + b + 1",
							"replacement": "return a + b",
						},
					},
				},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(310), OutputTokens: u64Ptr(52)},
			},
			// Turn 2: Maker runs `go test ./...` via run_command
			{
				ModelID: "claude-sonnet-4-6",
				Content: []llmclient.ContentBlock{
					llmclient.ToolUseBlock{
						ID:   "call-go-test",
						Name: "run_command",
						Input: map[string]any{
							"command": "go",
							"args":    []string{"test", "-count=1", "./..."},
						},
					},
				},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(360), OutputTokens: u64Ptr(38)},
			},
			// Turn 3: Maker summarizes fix
			{
				ModelID:      "claude-sonnet-4-6",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Fixed the off-by-one bug in add.go and verified go test ./... passes."}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(420), OutputTokens: u64Ptr(28)},
			},
			// Turn 4: Finalize turn returns structured markdown summary with fact citation
			{
				ModelID:       "claude-sonnet-4-6",
				Content:       []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"content":"# Code Maintenance Summary\n\n- Fixed the off-by-one defect in ` + "`Add(a, b)`" + ` inside ` + "`add.go`" + ` (` + "`return a + b + 1`" + ` -> ` + "`return a + b`" + `) per fact-bug-1.\n- Verified ` + "`go test ./...`" + ` exits 0 in the isolated git worktree.\n","citations":["fact-bug-1"]}`}},
				FinishReason:  llmclient.FinishReasonEndTurn{},
				Usage:         &llmclient.TokenUsage{InputTokens: u64Ptr(460), OutputTokens: u64Ptr(64)},
				UpstreamRoute: &llmclient.UpstreamRoute{SettledCostUSD: &costMaker},
			},
		},
	})

	oaiRec := llmclient.NewRecordingProvider(&scriptedReplaySource{
		kind: llmclient.ProviderKindOpenAI,
		caps: caps,
		resps: []llmclient.LlmResponse{
			// Checker Turn 0: inspects actual worktree patch via read-only git_diff
			{
				ModelID: "gpt-5.4",
				Content: []llmclient.ContentBlock{
					llmclient.ToolUseBlock{
						ID:    "call-git-diff",
						Name:  "git_diff",
						Input: map[string]any{},
					},
				},
				FinishReason: llmclient.FinishReasonToolUse{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(220), OutputTokens: u64Ptr(22)},
			},
			// Checker Turn 1: reviews git_diff output
			{
				ModelID:      "gpt-5.4",
				Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Inspected git_diff: add.go replaces `return a + b + 1` with `return a + b` cleanly."}},
				FinishReason: llmclient.FinishReasonEndTurn{},
				Usage:        &llmclient.TokenUsage{InputTokens: u64Ptr(310), OutputTokens: u64Ptr(26)},
			},
			// Checker Turn 2: finalize structured verdict
			{
				ModelID:       "gpt-5.4",
				Content:       []llmclient.ContentBlock{llmclient.TextBlock{Text: `{"passed":true,"summary":"git_diff confirms add.go fixes the off-by-one defect cleanly and matches the summary","issues":[]}`}},
				FinishReason:  llmclient.FinishReasonEndTurn{},
				Usage:         &llmclient.TokenUsage{InputTokens: u64Ptr(350), OutputTokens: u64Ptr(36)},
				UpstreamRoute: &llmclient.UpstreamRoute{SettledCostUSD: &costChk},
			},
		},
	})

	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	worktreeDir := filepath.Join(tmp, "worktree")
	if err := initSampleRepo(ctx, repoDir); err != nil {
		t.Fatalf("initSampleRepo: %v", err)
	}

	fixedNow := func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
	_, cleanup, err := runMaintenance(ctx, maintenanceOptions{
		StateDir:       filepath.Join(tmp, "state"),
		RepoDir:        repoDir,
		WorktreeDir:    worktreeDir,
		Branch:         "fix/add-off-by-one",
		IdempotencyKey: "maintenance-calc-add-1",
		RunID:          "run-maintenance-1",
		Now:            fixedNow,
		Providers: map[string]llmclient.Provider{
			"anthropic": anthRec,
			"openai":    oaiRec,
		},
		NormalizeCmdOutput: true,
	})
	defer func() { _ = cleanup(ctx) }()
	if err != nil {
		t.Fatalf("record runMaintenance: %v", err)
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
	writeCas(filepath.Join("cassettes", "anthropic.json"), anthRec.IntoCassette("local-code-maintenance-anthropic"))
	writeCas(filepath.Join("cassettes", "openai.json"), oaiRec.IntoCassette("local-code-maintenance-openai"))
}

func TestLocalCodeMaintenanceEndToEndOffline(t *testing.T) {
	if os.Getenv("RECORD_CASSETTES") == "1" {
		recordCassettes(t)
		return
	}

	ctx := context.Background()
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	repoDir := filepath.Join(tmp, "repo")
	worktreeDir := filepath.Join(tmp, "worktree")

	if err := initSampleRepo(ctx, repoDir); err != nil {
		t.Fatalf("initSampleRepo: %v", err)
	}

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	providers, err := loadReplayProviders()
	if err != nil {
		t.Fatalf("loadReplayProviders: %v", err)
	}

	out, cleanup, err := runMaintenance(ctx, maintenanceOptions{
		StateDir:           stateDir,
		RepoDir:            repoDir,
		WorktreeDir:        worktreeDir,
		Branch:             "fix/add-off-by-one",
		IdempotencyKey:     "maintenance-calc-add-1",
		RunID:              "run-maintenance-1",
		Now:                clock,
		Providers:          providers,
		NormalizeCmdOutput: true,
	})
	if err != nil {
		_ = cleanup(ctx)
		t.Fatalf("runMaintenance: %v", err)
	}

	if out.Result.StopReason != agentloops.StopNeedsApproval {
		_ = cleanup(ctx)
		t.Fatalf("expected StopNeedsApproval, got %s", out.Result.StopReason)
	}
	if len(out.Result.Artifact.Citations) != 1 || out.Result.Artifact.Citations[0] != "fact-bug-1" {
		_ = cleanup(ctx)
		t.Fatalf("unexpected citations: %+v", out.Result.Artifact.Citations)
	}
	if len(out.Result.Verdicts) != 2 {
		_ = cleanup(ctx)
		t.Fatalf("expected 2 verdicts (fact_verifier + checker), got %d: %+v", len(out.Result.Verdicts), out.Result.Verdicts)
	}
	for _, v := range out.Result.Verdicts {
		if !v.Passed {
			_ = cleanup(ctx)
			t.Fatalf("expected passing verdict for %s, got %+v", v.Verifier, v)
		}
	}

	// Verify the bug in the isolated worktree is genuinely fixed while main repo stays clean.
	patchedAdd, err := os.ReadFile(filepath.Join(worktreeDir, "add.go"))
	if err != nil {
		_ = cleanup(ctx)
		t.Fatalf("read worktree add.go: %v", err)
	}
	if strings.Contains(string(patchedAdd), "a + b + 1") || !strings.Contains(string(patchedAdd), "return a + b") {
		_ = cleanup(ctx)
		t.Fatalf("worktree add.go was not fixed:\n%s", string(patchedAdd))
	}
	origAdd, err := os.ReadFile(filepath.Join(repoDir, "add.go"))
	if err != nil {
		_ = cleanup(ctx)
		t.Fatalf("read original repo add.go: %v", err)
	}
	if !strings.Contains(string(origAdd), "return a + b + 1") {
		_ = cleanup(ctx)
		t.Fatalf("original repo add.go should remain untouched:\n%s", string(origAdd))
	}

	// Confirm `go test ./...` passes directly on the edited worktree.
	testCmd := exec.Command("go", "test", "-count=1", "./...")
	testCmd.Dir = worktreeDir
	testCmd.Env = append(os.Environ(), "GOWORK=off")
	if testOut, err := testCmd.CombinedOutput(); err != nil {
		_ = cleanup(ctx)
		t.Fatalf("go test on edited worktree failed: %v\n%s", err, string(testOut))
	}

	// Clean up the worktree and verify it was removed.
	if err := cleanup(ctx); err != nil {
		t.Fatalf("cleanup worktree: %v", err)
	}
	if _, err := os.Stat(worktreeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected worktreeDir %s to be removed, stat err=%v", worktreeDir, err)
	}

	// Verify ApprovalCheckpoint persisted via FSStateStore CAS passes CheckResume.
	fsStore, err := store.NewFSStateStore(filepath.Join(stateDir, "state"))
	if err != nil {
		t.Fatalf("NewFSStateStore: %v", err)
	}
	doc, err := fsStore.Load(ctx, out.StateKey)
	if err != nil {
		t.Fatalf("Load persisted summary: %v", err)
	}
	approvedHash := lifecycle.HashArtifact(out.Result.Artifact)
	if err := lifecycle.CheckResume(now.Add(10*time.Minute), out.Checkpoint, doc.Version, approvedHash); err != nil {
		t.Fatalf("CheckResume valid failed: %v", err)
	}
	if err := lifecycle.CheckResume(now.Add(48*time.Hour), out.Checkpoint, doc.Version, approvedHash); !errors.Is(err, lifecycle.ErrCheckpointExpired) {
		t.Fatalf("expected ErrCheckpointExpired, got %v", err)
	}
	if err := lifecycle.CheckResume(now.Add(10*time.Minute), out.Checkpoint, "drifted-version", approvedHash); !errors.Is(err, lifecycle.ErrCheckpointDrift) {
		t.Fatalf("expected ErrCheckpointDrift, got %v", err)
	}
	if err := lifecycle.CheckResume(now.Add(10*time.Minute), out.Checkpoint, doc.Version, "tampered-hash"); !errors.Is(err, lifecycle.ErrArtifactMismatch) {
		t.Fatalf("expected ErrArtifactMismatch, got %v", err)
	}

	// Verify JSONL trace proves Maker ran read_file/edit_file/run_command and
	// read-only Checker inspected git_diff during verification.
	traceBytes, err := os.ReadFile(out.TracePath)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var checkerStarted, checkerRanGitDiff bool
	seenTools := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(traceBytes)), "\n") {
		var ev agentloops.TraceEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("decode trace line %q: %v", line, err)
		}
		if ev.Kind == agentloops.TraceToolStart {
			seenTools[ev.ToolName] = true
			if checkerStarted && ev.ToolName == "git_diff" {
				checkerRanGitDiff = true
			}
		}
		if ev.Kind == agentloops.TraceVerifyStart && ev.Message == "checker" {
			checkerStarted = true
		}
	}
	for _, toolName := range []string{"read_file", "edit_file", "run_command", "git_diff"} {
		if !seenTools[toolName] {
			t.Fatalf("trace missing tool_start for %q", toolName)
		}
	}
	if !checkerRanGitDiff {
		t.Fatalf("expected read-only checker to invoke git_diff after verify_start:\n%s", string(traceBytes))
	}

	// Duplicate run with same idempotency key short-circuits with 0 LLM tokens.
	providers2, err := loadReplayProviders()
	if err != nil {
		t.Fatalf("loadReplayProviders 2: %v", err)
	}
	dupOut, dupCleanup, err := runMaintenance(ctx, maintenanceOptions{
		StateDir:           stateDir,
		RepoDir:            repoDir,
		WorktreeDir:        filepath.Join(tmp, "worktree-dup"),
		Branch:             "fix/add-off-by-one-dup",
		IdempotencyKey:     "maintenance-calc-add-1",
		RunID:              "run-maintenance-2",
		Now:                clock,
		Providers:          providers2,
		NormalizeCmdOutput: true,
	})
	defer func() { _ = dupCleanup(ctx) }()
	if err != nil {
		t.Fatalf("duplicate runMaintenance: %v", err)
	}
	if dupOut.Result.StopReason != agentloops.StopShortCircuited || dupOut.Result.Usage.TotalTokens() != 0 {
		t.Fatalf("expected StopShortCircuited with 0 tokens, got stop=%s tokens=%d", dupOut.Result.StopReason, dupOut.Result.Usage.TotalTokens())
	}
}

func TestLiveConfigAndHelpers(t *testing.T) {
	rc, err := parseRouterConfig(true)
	if err != nil {
		t.Fatalf("parseRouterConfig(live=true): %v", err)
	}
	if !rc.Roles["maker"].Stream {
		t.Fatal("expected maker role to enable Stream in --live mode")
	}
	if rc.Roles["checker"].Stream {
		t.Fatal("expected checker role to keep Stream=false")
	}

	rcOffline, err := parseRouterConfig(false)
	if err != nil {
		t.Fatalf("parseRouterConfig(live=false): %v", err)
	}
	if rcOffline.Roles["maker"].Stream {
		t.Fatal("expected maker role to keep Stream=false in offline replay mode")
	}

	// Missing API keys fail closed.
	if _, err := loadLiveCredentials(func(string) string { return "" }); err == nil {
		t.Fatal("expected error when ANTHROPIC_API_KEY is missing")
	}
	if _, err := loadLiveCredentials(func(k string) string {
		if k == "ANTHROPIC_API_KEY" {
			return "test-anth-key"
		}
		return ""
	}); err == nil {
		t.Fatal("expected error when OPENAI_API_KEY is missing")
	}

	creds, err := loadLiveCredentials(func(k string) string {
		switch k {
		case "ANTHROPIC_API_KEY":
			return "test-anth-key"
		case "OPENAI_API_KEY":
			return "test-oai-key"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("loadLiveCredentials valid: %v", err)
	}
	for id, c := range creds {
		if strings.Contains(c.String(), "test-") {
			t.Fatalf("credential %s leaked secret in String()", id)
		}
		if err := c.Close(); err != nil {
			t.Fatalf("close credential %s: %v", id, err)
		}
	}

	// Streaming chunk printer formats text deltas and tool starts cleanly.
	var buf bytes.Buffer
	cb := printStreamChunk(&buf)
	cb(context.Background(), "run-1", 0, llmclient.TextDeltaChunk{Text: "Checking add.go..."})
	cb(context.Background(), "run-1", 0, llmclient.ToolUseStartChunk{ID: "call-1", Name: "edit_file"})
	if got := buf.String(); !strings.Contains(got, "Checking add.go...") || !strings.Contains(got, "[tool:edit_file]") {
		t.Fatalf("unexpected stream output: %q", got)
	}
}

func u64Ptr(v uint64) *uint64 { return &v }
