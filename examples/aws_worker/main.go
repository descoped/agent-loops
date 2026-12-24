// Command aws_worker is a dual-mode serverless reference worker that runs
// identically as:
//
//   - An AWS Lambda custom runtime (provided.al2023, arm64) when
//     AWS_LAMBDA_RUNTIME_API is set, reusing one process-wide Router across warm
//     invocations and translating Lambda-Runtime-Deadline-Ms into StopInterrupted.
//   - An AWS ECS Fargate Spot one-shot container (or local CLI) when
//     AWS_LAMBDA_RUNTIME_API is unset, trapping SIGTERM/SIGINT into
//     StopInterrupted (exit code 6).
//
// For offline execution without credentials, this example uses an in-memory
// StateStore (which provides per-warm-container idempotency only, not
// cross-container deduplication) and a deterministic local Provider stub so
// arbitrary Lambda event payloads can be tested without cassette digest
// coupling. In production on AWS, swap the memory store/sink/killswitch for
// adapters/s3 (NewStateStore, NewTraceSink, NewKillSwitch) and wire
// agentloops.NewRouter with credentials from AWS Secrets Manager environment
// variables plus adapters/otel for OTLP telemetry.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/lifecycle"
	"github.com/descoped/agent-loops/runtime/awslambda"
	"github.com/descoped/agent-loops/store"
	llmclient "github.com/descoped/llm-client/go"
)

type taskEvent struct {
	RunKey string `json:"run_key"`
	Task   string `json:"task"`
}

type workerOutput struct {
	RunKey     string                `json:"run_key"`
	StopReason agentloops.StopReason `json:"stop_reason"`
	Summary    string                `json:"summary,omitempty"`
	Tokens     uint64                `json:"tokens"`
	Traces     int                   `json:"traces"`
	Detail     string                `json:"detail,omitempty"`
}

// offlineDemoProvider is a minimal offline Provider for runnable examples
// and tests without network access or API keys.
type offlineDemoProvider struct {
	llmclient.NoCalls
}

func (p *offlineDemoProvider) Close() error                         { return nil }
func (p *offlineDemoProvider) Name() string                         { return "offline-demo" }
func (p *offlineDemoProvider) Kind() llmclient.ProviderKind         { return llmclient.ProviderKindOpenAI }
func (p *offlineDemoProvider) AuthMode() llmclient.ProviderAuthMode { return llmclient.AuthModeAPIKey }
func (p *offlineDemoProvider) Chat() (llmclient.Chat, bool)         { return p, true }
func (p *offlineDemoProvider) MinOutputTokens() uint32              { return 1 }
func (p *offlineDemoProvider) Capabilities() llmclient.ChatCapabilitySet {
	return llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse)
}
func (p *offlineDemoProvider) ListModels(context.Context) ([]llmclient.ModelInfo, error) {
	return []llmclient.ModelInfo{{ID: "gpt-5-mini"}}, nil
}
func (p *offlineDemoProvider) Dispatch(_ context.Context, _ llmclient.LlmRequest) (*llmclient.LlmResponse, error) {
	in, out := uint64(42), uint64(12)
	return &llmclient.LlmResponse{
		Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Checked repository status: no pending dependency alerts."}},
		FinishReason: llmclient.FinishReasonEndTurn{},
		Usage:        &llmclient.TokenUsage{InputTokens: &in, OutputTokens: &out},
	}, nil
}
func (p *offlineDemoProvider) DispatchStream(context.Context, llmclient.LlmRequest) (*llmclient.ChunkStream, error) {
	return nil, llmclient.NewConfigurationError("streaming disabled in offline demo")
}

type worker struct {
	router     *agentloops.Router
	stateStore agentloops.StateStore
	killSwitch agentloops.KillSwitch
}

func newOfflineWorker() (*worker, error) {
	prof, err := llmclient.NewProviderProfile(llmclient.ProviderProfileParams{
		ID:   "demo-openai",
		Kind: llmclient.ProviderKindOpenAI,
	})
	if err != nil {
		return nil, err
	}
	catalog := []llmclient.ModelSpec{
		{
			Provider:      "openai",
			ID:            "gpt-5-mini",
			ContextWindow: 128000,
			MaxOutput:     4096,
			Capabilities:  llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse),
		},
	}

	// Reusable process-wide Router (nil sink, empty runID): per-run RunID and
	// TraceSink are supplied via SharedRun on each invocation.
	router, err := agentloops.NewRouterFromProviders(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		Catalog:  catalog,
		Roles: map[string]agentloops.RoleConfig{
			"worker": {Target: "gpt-5-mini", MaxTokens: 256},
		},
	}, map[string]llmclient.Provider{"demo-openai": &offlineDemoProvider{}}, nil, "")
	if err != nil {
		return nil, err
	}
	return &worker{
		router:     router,
		stateStore: store.NewMemoryStateStore(),
		killSwitch: nil,
	}, nil
}

func (w *worker) close() error {
	return w.router.Close()
}

func (w *worker) handleTask(ctx context.Context, runID string, ev taskEvent) (out workerOutput, err error) {
	if ev.RunKey == "" {
		ev.RunKey = "scheduled-" + time.Now().UTC().Format("2006-01-02")
	}
	if ev.Task == "" {
		ev.Task = "Summarize repository maintenance status."
	}

	// Idempotent CAS run claim prevents duplicate triggers from burning tokens.
	// A completed run keeps its key for good; any other ending releases it for a retry.
	// The ttl must exceed the function timeout, so that no second run can start while this one works. The maximum is
	// 30 minutes on demand and 90 for asynchronous calls on Lambda Managed Instances, which need a longer ttl.
	claim, err := lifecycle.ClaimRun(ctx, w.stateStore, ev.RunKey, runID, 35*time.Minute, nil)
	if errors.Is(err, lifecycle.ErrClaimed) {
		return workerOutput{RunKey: ev.RunKey, StopReason: agentloops.StopShortCircuited, Detail: err.Error()}, nil
	}
	if err != nil {
		if reason, ok := agentloops.StopReasonFromContext(ctx); ok {
			return workerOutput{RunKey: ev.RunKey, StopReason: reason}, nil
		}
		return workerOutput{}, fmt.Errorf("claim run: %w", err)
	}
	defer func() {
		end := lifecycle.ReleaseRun
		if err == nil && out.StopReason == agentloops.StopCompleted {
			end = lifecycle.CompleteRun
		}
		if endErr := end(ctx, w.stateStore, claim); endErr != nil {
			out, err = workerOutput{}, errors.Join(err, endErr)
		}
	}()

	sink := store.NewMemoryTraceSink()
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = sink.Close(flushCtx)
	}()

	res := agentloops.RunLoop(ctx, agentloops.LoopConfig{
		Name:         "aws-worker",
		Router:       w.router,
		TurnSelector: agentloops.StaticTurn("worker", 256),
		KillSwitch:   w.killSwitch,
		TraceSink:    sink,
		// No MaxWallClock: this offline provider answers at once, and Lambda stops a run at the function timeout. Set one
		// for a real provider on Fargate, which has no timeout.
		Budget: agentloops.Budget{
			MaxTurns:        2,
			MaxOutputTokens: 256,
			MaxTotalTokens:  4096,
		},
	}, agentloops.RunRequest{
		RunID:          runID,
		IdempotencyKey: ev.RunKey,
		Prompt: agentloops.Prompt{
			Instructions: agentloops.TrustedString("You are a concise maintenance worker."),
			Task:         "Summarize repository maintenance status from the untrusted event payload.",
			Context: []agentloops.Untrusted{{
				Source:  "event",
				Content: ev.Task,
			}},
		},
	})
	// RunLoop populates res.Err alongside non-error StopReasons such as
	// StopInterrupted, StopKillSwitched, and StopMaxTokens; treat only StopError
	// as an unhandled error so Fargate exits with StopReason.ExitCode() (e.g. 6
	// for StopInterrupted) and Lambda returns a structured stop_reason response.
	if res.StopReason == agentloops.StopError {
		return workerOutput{}, res.Err
	}

	return workerOutput{
		RunKey:     ev.RunKey,
		StopReason: res.StopReason,
		Summary:    res.Artifact.Content,
		Tokens:     res.Usage.TotalTokens(),
		Traces:     len(sink.Events()),
	}, nil
}

func run() int {
	w, err := newOfflineWorker()
	if err != nil {
		if awslambda.IsLambdaRuntime() {
			_ = awslambda.ReportInitError(context.Background(), err)
		}
		fmt.Fprintf(os.Stderr, "init worker: %v\n", err)
		return 1
	}
	defer func() { _ = w.close() }()

	ctx, stop := awslambda.WithSignalInterrupt(context.Background())
	defer stop()

	if awslambda.IsLambdaRuntime() {
		// Up to 13 s of clean-up after an interrupt: last trace event 5 s, trace flush 5 s, claim release 3 s.
		err := awslambda.Run(ctx, func(invCtx context.Context, inv awslambda.Invocation) ([]byte, error) {
			var ev taskEvent
			if len(inv.Payload) > 0 {
				if err := json.Unmarshal(inv.Payload, &ev); err != nil {
					return nil, fmt.Errorf("decode event: %w", err)
				}
			}
			out, err := w.handleTask(invCtx, inv.RequestID, ev)
			if err != nil {
				return nil, err
			}
			return json.Marshal(out)
		}, awslambda.WithShutdownMargin(15*time.Second))
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, agentloops.ErrInterrupted) {
			fmt.Fprintf(os.Stderr, "lambda runtime: %v\n", err)
			return 1
		}
		return 0
	}

	// ECS Fargate Spot / local CLI one-shot mode.
	now := time.Now().UTC()
	runID := os.Getenv("RUN_ID")
	if runID == "" {
		runID = "fargate-" + now.Format("20060102T150405Z")
	}
	runKey := os.Getenv("RUN_KEY")
	if runKey == "" {
		runKey = "daily-" + now.Format("2006-01-02")
	}
	out, err := w.handleTask(ctx, runID, taskEvent{
		RunKey: runKey,
		Task:   "Summarize repository maintenance status.",
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "run task: %v\n", err)
		return 1
	}
	enc, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(enc))
	return out.StopReason.ExitCode()
}

func main() {
	os.Exit(run())
}
