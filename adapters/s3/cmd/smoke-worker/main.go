// Command smoke-worker tests agent-loops on AWS without an LLM: it keeps
// claims, facts, traces and the kill switch in S3 and uses a local provider that
// waits for a configurable delay before it answers. The delay gives time to test
// a Lambda deadline, SIGTERM and the kill switch in the middle of a run.
//
// It runs as an AWS Lambda custom runtime when AWS_LAMBDA_RUNTIME_API is set and
// as a one-shot task (ECS Fargate, Docker, CLI) otherwise.
//
// Environment:
//
//	AGENT_LOOPS_S3_BUCKET      required
//	AGENT_LOOPS_S3_PREFIX      optional key prefix
//	AGENT_LOOPS_S3_ENDPOINT    optional, for an S3-compatible server
//	AGENT_LOOPS_S3_PATH_STYLE  "true" for path-style addressing
//	RUN_ID, RUN_KEY, DELAY     one-shot mode; a Lambda event carries run_key and delay
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	agentloops "github.com/descoped/agent-loops"
	s3adapter "github.com/descoped/agent-loops/adapters/s3"
	"github.com/descoped/agent-loops/lifecycle"
	"github.com/descoped/agent-loops/runtime/awslambda"
	llmclient "github.com/descoped/llm-client/go"
)

const (
	model    = "smoke-model"
	claimTTL = 20 * time.Minute // longer than maxWall and the longest Lambda timeout
	maxWall  = 15 * time.Minute
	// Lambda freezes the process between invocations, and S3 closes the idle connection meanwhile. A write on such a
	// connection fails with EOF, so a connection that was idle for longer than this is not used again.
	idleConnTimeout = 5 * time.Second
	// With a slow S3, an interrupted run needs up to 13 s: 5 s for the last trace event, 5 s to flush the trace and 3 s to
	// release the claim. A process that Lambda stops before that blocks its key until the claim expires.
	shutdownMargin = 15 * time.Second
)

type event struct {
	RunKey string              `json:"run_key"`
	Delay  agentloops.Duration `json:"delay"`
}

type result struct {
	RunID      string                `json:"run_id"`
	RunKey     string                `json:"run_key"`
	StopReason agentloops.StopReason `json:"stop_reason"`
	Detail     string                `json:"detail,omitempty"`
	Tokens     uint64                `json:"tokens"`
}

// delayProvider answers every request with a fixed text after delay.
type delayProvider struct {
	llmclient.NoCalls
	delay time.Duration
}

func (p delayProvider) Close() error                         { return nil }
func (p delayProvider) Name() string                         { return "smoke" }
func (p delayProvider) Kind() llmclient.ProviderKind         { return llmclient.ProviderKindOpenAI }
func (p delayProvider) AuthMode() llmclient.ProviderAuthMode { return llmclient.AuthModeUnspecified }
func (p delayProvider) Chat() (llmclient.Chat, bool)         { return p, true }
func (p delayProvider) MinOutputTokens() uint32              { return 1 }
func (p delayProvider) Capabilities() llmclient.ChatCapabilitySet {
	return llmclient.NewChatCapabilitySet()
}

func (p delayProvider) ListModels(context.Context) ([]llmclient.ModelInfo, error) {
	return []llmclient.ModelInfo{{ID: model}}, nil
}

func (p delayProvider) Dispatch(ctx context.Context, req llmclient.LlmRequest) (*llmclient.LlmResponse, error) {
	timer := time.NewTimer(p.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case <-timer.C:
	}
	in, out := uint64(42), uint64(12)
	return &llmclient.LlmResponse{
		Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: "Smoke run completed."}},
		FinishReason: llmclient.FinishReasonEndTurn{},
		ModelID:      req.Model,
		Usage:        &llmclient.TokenUsage{InputTokens: &in, OutputTokens: &out},
	}, nil
}

func (p delayProvider) DispatchStream(context.Context, llmclient.LlmRequest) (*llmclient.ChunkStream, error) {
	return nil, llmclient.NewCapabilityUnsupportedError(llmclient.CapabilityStreaming)
}

type worker struct {
	client s3adapter.Client
	bucket string
	opts   []s3adapter.Option
	state  *s3adapter.StateStore
	facts  *s3adapter.FactStore
	kill   *s3adapter.KillSwitch
}

func newWorker(client s3adapter.Client, bucket, prefix string) (*worker, error) {
	w := &worker{client: client, bucket: bucket}
	if prefix != "" {
		w.opts = append(w.opts, s3adapter.WithPrefix(prefix))
	}
	var err error
	if w.state, err = s3adapter.NewStateStore(client, bucket, w.opts...); err != nil {
		return nil, err
	}
	if w.facts, err = s3adapter.NewFactStore(client, bucket, w.opts...); err != nil {
		return nil, err
	}
	if w.kill, err = s3adapter.NewKillSwitch(client, bucket, "", w.opts...); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *worker) handle(ctx context.Context, runID string, ev event) (out result, err error) {
	if ev.RunKey == "" {
		return result{}, errors.New("run_key is required")
	}
	if ev.Delay < 0 {
		return result{}, errors.New("delay must not be negative")
	}
	out = result{RunID: runID, RunKey: ev.RunKey}
	claim, err := lifecycle.ClaimRun(ctx, w.state, ev.RunKey, runID, claimTTL, nil)
	if err != nil {
		if errors.Is(err, lifecycle.ErrClaimed) {
			out.StopReason, out.Detail = agentloops.StopShortCircuited, err.Error()
			return out, nil
		}
		if reason, ok := agentloops.StopReasonFromContext(ctx); ok {
			out.StopReason, out.Detail = reason, err.Error()
			return out, nil
		}
		return result{}, fmt.Errorf("claim run: %w", err)
	}
	defer func() {
		end := lifecycle.ReleaseRun
		if err == nil && out.StopReason == agentloops.StopCompleted {
			end = lifecycle.CompleteRun
		}
		if endErr := end(ctx, w.state, claim); endErr != nil {
			out, err = result{}, errors.Join(err, endErr)
		}
	}()
	sink, err := s3adapter.NewTraceSink(w.client, w.bucket, runID, w.opts...)
	if err != nil {
		return result{}, err
	}
	res := agentloops.RunLoop(ctx, agentloops.LoopConfig{
		Name:           "smoke-worker",
		SingleProvider: delayProvider{delay: ev.Delay.Std()},
		TurnSelector:   agentloops.StaticTurn(model, 256),
		KillSwitch:     w.kill,
		TraceSink:      sink,
		TraceRequired:  true,
		Budget:         agentloops.Budget{MaxTurns: 1, MaxWallClock: agentloops.Duration(maxWall)},
	}, agentloops.RunRequest{
		RunID:          runID,
		IdempotencyKey: ev.RunKey,
		Prompt:         agentloops.Prompt{Task: "Complete the smoke run."},
	})
	out.StopReason, out.Tokens = res.StopReason, res.Usage.TotalTokens()
	if res.Err != nil {
		out.Detail = res.Err.Error()
	}
	if res.StopReason == agentloops.StopError {
		return result{}, res.Err
	}
	if res.StopReason == agentloops.StopCompleted {
		err := w.facts.Append(ctx, agentloops.Fact{
			ID: runID, Subject: ev.RunKey, Predicate: "status", Object: "completed",
			Source: "smoke-worker", ObservedAt: time.Now().UTC(),
		})
		if err != nil {
			return result{}, fmt.Errorf("append fact: %w", err)
		}
	}
	return out, nil
}

func newWorkerFromEnv(ctx context.Context) (*worker, error) {
	bucket := os.Getenv("AGENT_LOOPS_S3_BUCKET")
	if bucket == "" {
		return nil, errors.New("AGENT_LOOPS_S3_BUCKET is required")
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithHTTPClient(
		awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) { tr.IdleConnTimeout = idleConnTimeout }),
	))
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}
	client := awss3.NewFromConfig(cfg, func(o *awss3.Options) {
		o.UsePathStyle = os.Getenv("AGENT_LOOPS_S3_PATH_STYLE") == "true"
		if endpoint := os.Getenv("AGENT_LOOPS_S3_ENDPOINT"); endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
	})
	return newWorker(client, bucket, os.Getenv("AGENT_LOOPS_S3_PREFIX"))
}

func run() int {
	ctx, stop := awslambda.WithSignalInterrupt(context.Background())
	defer stop()

	w, err := newWorkerFromEnv(ctx)
	if err != nil {
		if awslambda.IsLambdaRuntime() {
			_ = awslambda.ReportInitError(ctx, err)
		}
		fmt.Fprintln(os.Stderr, "init:", err)
		return 1
	}

	if awslambda.IsLambdaRuntime() {
		err := awslambda.Run(ctx, func(ctx context.Context, inv awslambda.Invocation) ([]byte, error) {
			var ev event
			if err := json.Unmarshal(inv.Payload, &ev); err != nil {
				return nil, fmt.Errorf("decode event: %w", err)
			}
			out, err := w.handle(ctx, inv.RequestID, ev)
			if err != nil {
				// Lambda gives the error to the caller only, and an asynchronous call has none.
				fmt.Fprintf(os.Stderr, "run_id=%s run_key=%q error: %v\n", inv.RequestID, ev.RunKey, err)
				return nil, err
			}
			raw, err := json.Marshal(out)
			if err == nil {
				fmt.Println(string(raw))
			}
			return raw, err
		}, awslambda.WithShutdownMargin(shutdownMargin))
		if err != nil && !errors.Is(err, agentloops.ErrInterrupted) {
			fmt.Fprintln(os.Stderr, "lambda runtime:", err)
			return 1
		}
		return 0
	}

	var delay time.Duration
	if raw := os.Getenv("DELAY"); raw != "" {
		if delay, err = time.ParseDuration(raw); err != nil {
			fmt.Fprintln(os.Stderr, "DELAY:", err)
			return 1
		}
	}
	id := time.Now().UTC().Format("20060102T150405.000000000Z")
	out, err := w.handle(ctx, cmp.Or(os.Getenv("RUN_ID"), "smoke-"+id), event{
		RunKey: cmp.Or(os.Getenv("RUN_KEY"), "smoke-"+id), Delay: agentloops.Duration(delay),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "run:", err)
		return 1
	}
	_ = json.NewEncoder(os.Stdout).Encode(out)
	return out.StopReason.ExitCode()
}

func main() { os.Exit(run()) }
