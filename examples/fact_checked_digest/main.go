package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/lifecycle"
	"github.com/descoped/agent-loops/store"
	"github.com/descoped/agent-loops/tools/workspace"
	"github.com/descoped/agent-loops/verify"
	llmclient "github.com/descoped/llm-client/go"
)

//go:embed prompts/* workspace/* cassettes/*.json
var embeddedFS embed.FS

const routerConfigJSON = `{
	"profiles": [
		{"id": "anthropic", "kind": "anthropic"},
		{"id": "openai", "kind": "openai"}
	],
	"catalog": [
		{
			"provider": "anthropic",
			"id": "claude-sonnet-4-6",
			"aliases": ["maker-model"],
			"context_window": 200000,
			"max_output": 8192,
			"capabilities": ["tool_use", "structured_outputs"]
		},
		{
			"provider": "openai",
			"id": "gpt-5.4-mini",
			"aliases": ["revision-model"],
			"context_window": 128000,
			"max_output": 8192,
			"capabilities": ["tool_use", "structured_outputs"]
		},
		{
			"provider": "openai",
			"id": "gpt-5.4",
			"aliases": ["checker-model"],
			"context_window": 128000,
			"max_output": 8192,
			"capabilities": ["tool_use", "structured_outputs"]
		}
	],
	"roles": {
		"maker": {"target": "maker-model", "max_tokens": 512, "require_tool_use": true},
		"revision": {"target": "revision-model", "max_tokens": 512, "require_tool_use": true},
		"checker": {"target": "checker-model", "max_tokens": 512, "require_tool_use": true}
	},
	"authoring_roles": ["revision"]
}`

type digestOutcome struct {
	Result     agentloops.RunResult
	Checkpoint lifecycle.ApprovalCheckpoint
	StateKey   string
	TracePath  string
}

func digestArtifactSchema() *agentloops.ArtifactSchema {
	return &agentloops.ArtifactSchema{
		Name:        "fact_checked_digest",
		Description: "Markdown digest with fact store citations.",
		Format:      "markdown",
		Schema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"content", "citations"},
			"properties": map[string]any{
				"content":   map[string]any{"type": "string"},
				"citations": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
		},
	}
}

func loadReplayProviders() (map[string]llmclient.Provider, error) {
	load := func(path string, kind llmclient.ProviderKind) (llmclient.Provider, error) {
		raw, err := fs.ReadFile(embeddedFS, path)
		if err != nil {
			return nil, fmt.Errorf("read cassette %s: %w", path, err)
		}
		var cas llmclient.LlmCassette
		if err := json.Unmarshal(raw, &cas); err != nil {
			return nil, fmt.Errorf("decode cassette %s: %w", path, err)
		}
		return llmclient.NewReplayProvider(kind, cas), nil
	}
	anth, err := load("cassettes/anthropic.json", llmclient.ProviderKindAnthropic)
	if err != nil {
		return nil, err
	}
	oai, err := load("cassettes/openai.json", llmclient.ProviderKindOpenAI)
	if err != nil {
		return nil, err
	}
	return map[string]llmclient.Provider{
		"anthropic": anth,
		"openai":    oai,
	}, nil
}

func seedWorkspace(dir string) error {
	raw, err := fs.ReadFile(embeddedFS, "workspace/notes.md")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "notes.md"), raw, 0o600)
}

func runDigest(
	ctx context.Context,
	stateDir, workspaceDir, idempotencyKey, runID string,
	now func() time.Time,
	providers map[string]llmclient.Provider,
) (out digestOutcome, err error) {
	stateStore, err := store.NewFSStateStore(filepath.Join(stateDir, "state"))
	if err != nil {
		return digestOutcome{}, fmt.Errorf("state store: %w", err)
	}
	claim, err := lifecycle.ClaimRun(ctx, stateStore, idempotencyKey, runID, time.Hour, now)
	if err != nil {
		if errors.Is(err, lifecycle.ErrClaimed) {
			return digestOutcome{
				Result: agentloops.RunResult{RunID: runID, StopReason: agentloops.StopShortCircuited},
			}, nil
		}
		return digestOutcome{}, fmt.Errorf("claim run: %w", err)
	}
	defer func() {
		// The saved draft is this run's result; approval happens outside it. A failed run releases its key for a retry.
		end := lifecycle.CompleteRun
		if err != nil {
			end = lifecycle.ReleaseRun
		}
		err = errors.Join(err, end(ctx, stateStore, claim))
	}()

	factsPath := filepath.Join(stateDir, "facts.jsonl")
	factStore, err := store.NewJSONLFactStore(factsPath)
	if err != nil {
		return digestOutcome{}, fmt.Errorf("fact store: %w", err)
	}
	existingFacts, err := factStore.Query(ctx, agentloops.FactQuery{})
	if err != nil {
		return digestOutcome{}, fmt.Errorf("query facts: %w", err)
	}
	if len(existingFacts) == 0 {
		baseTime := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		if err := factStore.Append(ctx,
			agentloops.Fact{
				ID:         "fact-1",
				Subject:    "release",
				Predicate:  "milestone",
				Object:     "v0.1.0 core loop and zero-dep stores completed",
				Source:     "notes.md",
				ObservedAt: baseTime,
			},
			agentloops.Fact{
				ID:         "fact-2",
				Subject:    "testing",
				Predicate:  "mode",
				Object:     "integration tests execute offline via replay cassettes",
				Source:     "notes.md",
				ObservedAt: baseTime,
			},
		); err != nil {
			return digestOutcome{}, fmt.Errorf("seed facts: %w", err)
		}
	}

	ws, err := workspace.NewReadOnly(workspaceDir, true)
	if err != nil {
		return digestOutcome{}, fmt.Errorf("open workspace: %w", err)
	}
	defer func() { _ = ws.Close() }()

	rc, err := agentloops.ParseRouterConfig([]byte(routerConfigJSON))
	if err != nil {
		return digestOutcome{}, fmt.Errorf("router config: %w", err)
	}
	tracePath := filepath.Join(stateDir, "trace-"+runID+".jsonl")
	traceSink, err := store.NewJSONLTraceSink(tracePath)
	if err != nil {
		return digestOutcome{}, fmt.Errorf("trace sink: %w", err)
	}
	router, err := agentloops.NewRouterFromProviders(rc, providers, traceSink, runID)
	if err != nil {
		_ = traceSink.Close(ctx)
		return digestOutcome{}, fmt.Errorf("router: %w", err)
	}
	defer func() { _ = router.Close() }()

	makerInstructions, err := agentloops.LoadTrustedFS(embeddedFS, "prompts/maker.txt")
	if err != nil {
		return digestOutcome{}, fmt.Errorf("maker prompt: %w", err)
	}
	checkerInstructions, err := agentloops.LoadTrustedFS(embeddedFS, "prompts/checker.txt")
	if err != nil {
		return digestOutcome{}, fmt.Errorf("checker prompt: %w", err)
	}

	checker, err := verify.NewChecker(verify.CheckerConfig{
		Name:         "checker",
		Router:       router,
		TurnSelector: agentloops.StaticTurn("checker", 512),
		Instructions: checkerInstructions,
		Tools:        ws.Tools(),
	})
	if err != nil {
		return digestOutcome{}, fmt.Errorf("checker: %w", err)
	}

	killSwitch := store.NewFileKillSwitch(filepath.Join(stateDir, "KILL"))
	res := agentloops.RunVerified(ctx, agentloops.VerifiedConfig{
		Maker: agentloops.LoopConfig{
			Name:           "fact-checked-digest",
			Router:         router,
			TurnSelector:   agentloops.StaticTurn("maker", 512),
			Tools:          ws.Tools(),
			ArtifactSchema: digestArtifactSchema(),
			Budget: agentloops.Budget{
				MaxTurns:       14,
				MaxTotalTokens: 32000,
				MaxWallClock:   agentloops.Duration(30 * time.Second),
				MaxRevisions:   2,
				CheckerReserve: agentloops.Reserve{Tokens: 4000, Turns: 4},
			},
			KillSwitch:    killSwitch,
			TraceSink:     traceSink,
			TraceRequired: true,
		},
		Verifiers: []agentloops.Verifier{
			verify.NewFactVerifier(verify.WithRequireCitations(true)),
			checker,
		},
		Facts:     factStore,
		Revision:  agentloops.StaticTurn("revision", 512),
		NeedsGate: true,
	}, agentloops.RunRequest{
		RunID:          runID,
		IdempotencyKey: idempotencyKey,
		Prompt: agentloops.Prompt{
			Instructions: makerInstructions,
			Task:         "Read notes.md and write a short release digest citing verified fact IDs.",
		},
	})
	if res.StopReason != agentloops.StopNeedsApproval {
		return digestOutcome{Result: res, TracePath: tracePath}, fmt.Errorf("expected StopNeedsApproval, got %s (%w)", res.StopReason, res.Err)
	}

	stateKey := "digests/" + idempotencyKey + ".md"
	ver, err := stateStore.Save(ctx, agentloops.Document{
		Key:     stateKey,
		Content: []byte(res.Artifact.Content),
	})
	if err != nil {
		return digestOutcome{Result: res, TracePath: tracePath}, fmt.Errorf("save draft state: %w", err)
	}
	ts := now().UTC()
	cp := lifecycle.ApprovalCheckpoint{
		RunID:          runID,
		IdempotencyKey: idempotencyKey,
		ArtifactHash:   lifecycle.HashArtifact(res.Artifact),
		StateKey:       stateKey,
		StateVersion:   ver,
		CreatedAt:      ts,
		ExpiresAt:      ts.Add(24 * time.Hour),
	}
	cpBytes, err := json.Marshal(cp)
	if err != nil {
		return digestOutcome{Result: res, TracePath: tracePath}, fmt.Errorf("marshal checkpoint: %w", err)
	}
	if _, err := stateStore.Save(ctx, agentloops.Document{
		Key:     "checkpoints/" + runID + ".json",
		Content: cpBytes,
	}); err != nil {
		return digestOutcome{Result: res, TracePath: tracePath}, fmt.Errorf("save checkpoint: %w", err)
	}
	return digestOutcome{
		Result:     res,
		Checkpoint: cp,
		StateKey:   stateKey,
		TracePath:  tracePath,
	}, nil
}

func main() {
	tmp, err := os.MkdirTemp("", "agent-loops-digest-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "temp dir: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	wsDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "workspace dir: %v\n", err)
		os.Exit(1)
	}
	if err := seedWorkspace(wsDir); err != nil {
		fmt.Fprintf(os.Stderr, "seed workspace: %v\n", err)
		os.Exit(1)
	}
	providers, err := loadReplayProviders()
	if err != nil {
		fmt.Fprintf(os.Stderr, "load cassettes: %v\n", err)
		os.Exit(1)
	}
	out, err := runDigest(context.Background(), filepath.Join(tmp, "state"), wsDir, "weekly-digest-2026-w51", "run-digest-1", time.Now, providers)
	if err != nil {
		fmt.Fprintf(os.Stderr, "digest failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("stop=%s revisions=%d turns=%d checkpoint=%s\n%s\n",
		out.Result.StopReason, out.Result.Usage.Revisions, out.Result.Usage.Turns, out.Checkpoint.ArtifactHash[:12], out.Result.Artifact.Content)
}
