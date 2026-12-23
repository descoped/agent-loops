package otel_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	oteladapter "github.com/descoped/agent-loops/adapters/otel"
	"github.com/descoped/agent-loops/lifecycle"
	"github.com/descoped/agent-loops/store"
	"github.com/descoped/agent-loops/verify"
	llmclient "github.com/descoped/llm-client/go"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func strPtr(s string) *string { return &s }

func TestInstrumentationSpanHierarchyMetricsAndPrivacy(t *testing.T) {
	const (
		secretPrompt = "SUPER_SECRET_USER_PROMPT_VALUE"
		secretToolIn = "SECRET_TOOL_ARG_VALUE"
		secretToolOp = "SECRET_TOOL_RESULT_VALUE"
	)

	var calls atomic.Int32
	var tpMu sync.Mutex
	var traceparents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tpMu.Lock()
		traceparents = append(traceparents, r.Header.Get("Traceparent"))
		tpMu.Unlock()
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case body.Model == "maker-m" && n == 1:
			_, _ = w.Write([]byte(`{"id":"1","model":"maker-m","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"tc1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"` + secretToolIn + `\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":20,"completion_tokens":10,"total_tokens":30}}`))
		case body.Model == "maker-m" && n == 2:
			_, _ = w.Write([]byte(`{"id":"2","model":"maker-m","choices":[{"index":0,"message":{"role":"assistant","content":"draft ready"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":8,"total_tokens":38}}`))
		case body.Model == "maker-m" && n == 3:
			_, _ = w.Write([]byte(`{"id":"3","model":"maker-m","choices":[{"index":0,"message":{"role":"assistant","content":"{\"content\":\"final answer\",\"citations\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":35,"completion_tokens":12,"total_tokens":47}}`))
		case body.Model == "checker-m" && n == 4:
			_, _ = w.Write([]byte(`{"id":"4","model":"checker-m","choices":[{"index":0,"message":{"role":"assistant","content":"looks verified"},"finish_reason":"stop"}],"usage":{"prompt_tokens":25,"completion_tokens":6,"total_tokens":31}}`))
		default:
			_, _ = w.Write([]byte(`{"id":"5","model":"checker-m","choices":[{"index":0,"message":{"role":"assistant","content":"{\"passed\":true,\"summary\":\"verified\",\"issues\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":10,"total_tokens":40}}`))
		}
	}))
	defer srv.Close()

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	ins, err := oteladapter.New(oteladapter.Options{
		TracerProvider: tp,
		MeterProvider:  mp,
		ProviderNames:  map[string]string{"local": "local-test"},
	})
	if err != nil {
		t.Fatalf("otel.New: %v", err)
	}

	prof, err := llmclient.NewProviderProfile(llmclient.ProviderProfileParams{
		ID: "local", Kind: llmclient.ProviderKindOpenAICompatible, BaseURL: strPtr(srv.URL), Serves: []string{"maker-m", "checker-m"},
	})
	if err != nil {
		t.Fatalf("NewProviderProfile: %v", err)
	}
	caps := llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse, llmclient.CapabilityStructuredOutputs)
	router, err := agentloops.NewRouter(agentloops.RouterConfig{
		Profiles: []*llmclient.ProviderProfile{prof},
		Catalog: []llmclient.ModelSpec{
			{Provider: "openai", ID: "maker-m", ContextWindow: 32000, MaxOutput: 4096, Capabilities: caps},
			{Provider: "openai", ID: "checker-m", ContextWindow: 32000, MaxOutput: 4096, Capabilities: caps},
		},
		Roles: map[string]agentloops.RoleConfig{
			"maker":   {Target: "maker-m", MaxTokens: 128},
			"checker": {Target: "checker-m", MaxTokens: 128},
		},
		Observer:     ins.Observer(),
		TraceContext: ins.TraceContext(),
	}, nil, nil, "")
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	echoTool := agentloops.NewTypedTool("echo", "echo", map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}, 0,
		func(_ context.Context, _ struct {
			Text string `json:"text"`
		}) (string, error) {
			return secretToolOp, nil
		})

	checker, err := verify.NewChecker(verify.CheckerConfig{
		Router:       router,
		TurnSelector: agentloops.StaticTurn("checker", 128),
		Instructions: agentloops.TrustedString("Verify output."),
	})
	if err != nil {
		t.Fatalf("NewChecker: %v", err)
	}

	memSink := store.NewMemoryTraceSink()
	sink := ins.WrapTraceSink(memSink, "demo-loop")

	res := agentloops.RunVerified(context.Background(), agentloops.VerifiedConfig{
		Maker: agentloops.LoopConfig{
			Name:         "demo-loop",
			Router:       router,
			TurnSelector: agentloops.StaticTurn("maker", 128),
			Tools:        []agentloops.Tool{echoTool},
			ArtifactSchema: &agentloops.ArtifactSchema{
				Name: "out", Format: "text",
				Schema: map[string]any{
					"type": "object", "additionalProperties": false,
					"required":   []string{"content", "citations"},
					"properties": map[string]any{"content": map[string]any{"type": "string"}, "citations": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}},
				},
			},
			Budget:      agentloops.Budget{MaxTurns: 8, MaxTotalTokens: 10000, CheckerReserve: agentloops.Reserve{Turns: 3, Tokens: 1000}},
			TraceSink:   sink,
			SpanStarter: ins.SpanStarter(),
		},
		Verifiers: []agentloops.Verifier{checker},
		Facts:     store.NewMemoryFactStore(),
	}, agentloops.RunRequest{
		RunID:  "run-otel-1",
		Prompt: agentloops.Prompt{Instructions: agentloops.TrustedString("Be helpful."), Task: secretPrompt},
	})
	if res.StopReason != agentloops.StopCompleted {
		t.Fatalf("expected StopCompleted, got stop=%s err=%v", res.StopReason, res.Err)
	}

	spans := exp.GetSpans()
	byID := make(map[trace.SpanID]tracetest.SpanStub, len(spans))
	for _, s := range spans {
		byID[s.SpanContext.SpanID()] = s
	}

	var runSpans, revSpans, turnSpans, toolSpans, verifySpans, llmSpans int
	var runTraceID string
	for _, s := range spans {
		// Privacy: zero prompt/tool-arg/tool-output leakage anywhere in span attributes.
		for _, kv := range s.Attributes {
			val := kv.Value.String()
			for _, forbidden := range []string{secretPrompt, secretToolIn, secretToolOp} {
				if strings.Contains(val, forbidden) {
					t.Fatalf("span %q leaked forbidden content in attr %s=%q", s.Name, kv.Key, val)
				}
			}
		}
		parentName := ""
		if p, ok := byID[s.Parent.SpanID()]; ok {
			parentName = p.Name
		}
		switch {
		case s.Name == "agent.run":
			runSpans++
			runTraceID = s.SpanContext.TraceID().String()
		case s.Name == "agent.revision":
			revSpans++
			if parentName != "agent.run" {
				t.Fatalf("agent.revision parent = %q, want agent.run", parentName)
			}
		case s.Name == "agent.turn":
			turnSpans++
			if parentName != "agent.revision" && parentName != "agent.verify" {
				t.Fatalf("agent.turn parent = %q, want agent.revision or agent.verify", parentName)
			}
		case s.Name == "agent.tool":
			toolSpans++
			if parentName != "agent.turn" {
				t.Fatalf("agent.tool parent = %q, want agent.turn", parentName)
			}
		case s.Name == "agent.verify":
			verifySpans++
			if parentName != "agent.revision" {
				t.Fatalf("agent.verify parent = %q, want agent.revision", parentName)
			}
		case strings.HasPrefix(s.Name, "chat "):
			llmSpans++
			if parentName != "agent.turn" {
				t.Fatalf("llm-client span %q parent = %q, want agent.turn", s.Name, parentName)
			}
		}
	}
	if runSpans != 1 || revSpans != 1 || turnSpans != 5 || toolSpans != 1 || verifySpans != 1 || llmSpans != 5 {
		t.Fatalf("unexpected span counts: run=%d rev=%d turn=%d tool=%d verify=%d llm=%d", runSpans, revSpans, turnSpans, toolSpans, verifySpans, llmSpans)
	}
	tpMu.Lock()
	gotTP := append([]string(nil), traceparents...)
	tpMu.Unlock()
	if len(gotTP) != 5 {
		t.Fatalf("expected 5 outgoing Traceparent headers, got %d", len(gotTP))
	}
	for i, tp := range gotTP {
		if !strings.HasPrefix(tp, "00-"+runTraceID+"-") {
			t.Fatalf("HTTP request %d Traceparent = %q, want prefix 00-%s-", i, tp, runTraceID)
		}
	}

	// Verify metrics split cleanly (no double-counting, no run_id on metrics).
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect metrics: %v", err)
	}
	seenMetrics := map[string]string{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			seenMetrics[m.Name] = sm.Scope.Name
			assertNoHighCardinalityMetricAttrs(t, m)
		}
	}
	if seenMetrics["io.descoped.agent_loops.runs"] != "github.com/descoped/agent-loops/adapters/otel" {
		t.Fatalf("missing agent_loops.runs metric: %+v", seenMetrics)
	}
	if seenMetrics["io.descoped.agent_loops.tool.duration"] != "github.com/descoped/agent-loops/adapters/otel" {
		t.Fatalf("missing agent_loops.tool.duration metric: %+v", seenMetrics)
	}
	if seenMetrics["io.descoped.agent_loops.verify.runs"] != "github.com/descoped/agent-loops/adapters/otel" {
		t.Fatalf("missing agent_loops.verify.runs metric: %+v", seenMetrics)
	}
	if seenMetrics["gen_ai.client.inference.duration"] != "github.com/descoped/llm-client/otel/go" {
		t.Fatalf("missing llm-client gen_ai.client.inference.duration metric: %+v", seenMetrics)
	}
}

func TestClaimRunAndTraceSinkPointEvents(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	ins, err := oteladapter.New(oteladapter.Options{TracerProvider: tp, MeterProvider: mp})
	if err != nil {
		t.Fatalf("otel.New: %v", err)
	}
	st := store.NewMemoryStateStore()
	now := func() time.Time { return time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC) }
	if _, err := ins.ClaimRun(context.Background(), st, "digest", "secret-claim-key", "run-1", time.Minute, now); err != nil {
		t.Fatalf("ClaimRun first: %v", err)
	}
	if _, err := ins.ClaimRun(context.Background(), st, "digest", "secret-claim-key", "run-2", time.Minute, now); !errors.Is(err, lifecycle.ErrClaimed) {
		t.Fatalf("ClaimRun second got %v, want ErrClaimed", err)
	}

	sctx, end := ins.StartSpan(context.Background(), "agent.turn", map[string]any{"loop": "digest", "turn": 0})
	sink := ins.WrapTraceSink(nil, "digest")
	_ = sink.Emit(sctx, agentloops.TraceEvent{
		Kind: agentloops.TraceRouteFallback,
		Details: map[string]any{
			"from_model": "m1", "from_profile": "p1", "to_model": "m2", "to_profile": "p2",
			"error_kind": "rate_limited", "rate_limit_reason": "quota", "retry_after_seconds": uint64(30),
		},
	})
	_ = sink.Emit(sctx, agentloops.TraceEvent{Kind: agentloops.TraceCompaction, TurnIndex: 1})
	_ = sink.Emit(sctx, agentloops.TraceEvent{Kind: agentloops.TraceKillSwitch, TurnIndex: 1})
	end(nil, nil)

	var foundFallback, foundCompact, foundKill bool
	for _, s := range exp.GetSpans() {
		for _, kv := range s.Attributes {
			if strings.Contains(kv.Value.String(), "secret-claim-key") {
				t.Fatalf("claim key leaked in span %q attr %s", s.Name, kv.Key)
			}
		}
		for _, ev := range s.Events {
			switch ev.Name {
			case "agent.route_fallback":
				foundFallback = true
			case "agent.compaction":
				foundCompact = true
			case "agent.kill_switch":
				foundKill = true
			}
		}
	}
	if !foundFallback || !foundCompact || !foundKill {
		t.Fatalf("expected all point span events, got fallback=%v compact=%v kill=%v", foundFallback, foundCompact, foundKill)
	}
}

func assertNoHighCardinalityMetricAttrs(t *testing.T, m metricdata.Metrics) {
	t.Helper()
	checkSet := func(set attribute.Set) {
		for _, kv := range set.ToSlice() {
			if kv.Key == "agent.run.id" || kv.Key == "run_id" || kv.Key == "thread_id" {
				t.Fatalf("metric %q has high-cardinality label %s", m.Name, kv.Key)
			}
		}
	}
	switch d := m.Data.(type) {
	case metricdata.Sum[int64]:
		for _, dp := range d.DataPoints {
			checkSet(dp.Attributes)
		}
	case metricdata.Histogram[float64]:
		for _, dp := range d.DataPoints {
			checkSet(dp.Attributes)
		}
	case metricdata.Histogram[int64]:
		for _, dp := range d.DataPoints {
			checkSet(dp.Attributes)
		}
	}
}
