// Package otel instruments descoped/agent-loops with OpenTelemetry spans and
// low-cardinality metrics, composing cleanly with github.com/descoped/llm-client/otel/go
// without metric double-counting or prompt/secret leakage.
//
// This package depends only on the OpenTelemetry API and llm-client/otel/go;
// host binaries configure OTLP or cloud SDK exporters and must call
// TracerProvider.Shutdown and MeterProvider.Shutdown before exiting one-shot jobs.
package otel

import (
	"cmp"
	"context"
	"errors"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/lifecycle"
	llmclient "github.com/descoped/llm-client/go"
	llmclientotel "github.com/descoped/llm-client/otel/go"
	otelapi "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	// Version is reported as the instrumentation scope version.
	Version = "0.1.0"

	scopeName = "github.com/descoped/agent-loops/adapters/otel"
	prefix    = "io.descoped.agent_loops."
)

var (
	runDurationBuckets  = []float64{0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1200, 3600}
	toolDurationBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300}
	countBuckets        = []float64{0, 1, 2, 3, 5, 8, 12, 20, 40, 80}
)

// Options configures Instrumentation. Nil providers fall back to OpenTelemetry globals.
type Options struct {
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
	// ProviderNames maps profile IDs to gen_ai.provider.name overrides for llm-client/otel/go.
	ProviderNames map[string]string
}

// Instrumentation wires agent-loops orchestration spans/metrics together with
// llm-client/otel/go LLM CLIENT spans/metrics.
type Instrumentation struct {
	llmObs *llmclientotel.Observer
	tracer trace.Tracer

	runs           metric.Int64Counter
	runDuration    metric.Float64Histogram
	runTurns       metric.Int64Histogram
	runRevisions   metric.Int64Histogram
	toolDuration   metric.Float64Histogram
	verifyRuns     metric.Int64Counter
	routeFallbacks metric.Int64Counter
	claims         metric.Int64Counter
	traceDropped   metric.Int64Counter
}

var _ agentloops.SpanStarter = (*Instrumentation)(nil)

// New builds Instrumentation backed by opts (or OpenTelemetry globals when nil).
func New(opts Options) (*Instrumentation, error) {
	tp := opts.TracerProvider
	if tp == nil {
		tp = otelapi.GetTracerProvider()
	}
	mp := opts.MeterProvider
	if mp == nil {
		mp = otelapi.GetMeterProvider()
	}
	llmObs, err := llmclientotel.NewObserver(llmclientotel.Options{
		TracerProvider: tp,
		MeterProvider:  mp,
		ProviderNames:  opts.ProviderNames,
	})
	if err != nil {
		return nil, err
	}
	ins := &Instrumentation{
		llmObs: llmObs,
		tracer: tp.Tracer(scopeName, trace.WithInstrumentationVersion(Version)),
	}
	meter := mp.Meter(scopeName, metric.WithInstrumentationVersion(Version))

	for _, c := range []struct {
		target      *metric.Int64Counter
		name        string
		unit        string
		description string
	}{
		{&ins.runs, prefix + "runs", "{run}", "Completed agent-loops runs by stop reason."},
		{&ins.verifyRuns, prefix + "verify.runs", "{verification}", "Verifier invocations by verifier name and outcome."},
		{&ins.routeFallbacks, prefix + "route.fallbacks", "{fallback}", "Router failover transitions by profile and reason."},
		{&ins.claims, prefix + "claims", "{claim}", "Idempotent run claim attempts by outcome."},
		{&ins.traceDropped, prefix + "trace.dropped", "{event}", "Observer trace events dropped due to queue overflow or panic recovery."},
	} {
		if *c.target, err = meter.Int64Counter(c.name, metric.WithUnit(c.unit), metric.WithDescription(c.description)); err != nil {
			return nil, err
		}
	}
	for _, h := range []struct {
		target      *metric.Float64Histogram
		name        string
		buckets     []float64
		description string
	}{
		{&ins.runDuration, prefix + "run.duration", runDurationBuckets, "End-to-end duration of an agent-loops run."},
		{&ins.toolDuration, prefix + "tool.duration", toolDurationBuckets, "Duration of individual tool executions."},
	} {
		if *h.target, err = meter.Float64Histogram(h.name, metric.WithUnit("s"), metric.WithDescription(h.description), metric.WithExplicitBucketBoundaries(h.buckets...)); err != nil {
			return nil, err
		}
	}
	for _, h := range []struct {
		target      *metric.Int64Histogram
		name        string
		unit        string
		description string
	}{
		{&ins.runTurns, prefix + "run.turns", "{turn}", "LLM turns consumed per run."},
		{&ins.runRevisions, prefix + "run.revisions", "{revision}", "Maker-Checker revisions performed per run."},
	} {
		if *h.target, err = meter.Int64Histogram(h.name, metric.WithUnit(h.unit), metric.WithDescription(h.description), metric.WithExplicitBucketBoundaries(countBuckets...)); err != nil {
			return nil, err
		}
	}
	return ins, nil
}

// Observer returns the llm-client/otel/go LlmObserver to attach to agentloops.RouterConfig.Observer.
func (i *Instrumentation) Observer() llmclient.LlmObserver { return i.llmObs }

// TraceContext returns a callback for agentloops.RouterConfig.TraceContext that
// injects the active OpenTelemetry span context into W3C traceparent and
// tracestate headers on each outgoing LLM HTTP attempt.
func (i *Instrumentation) TraceContext() func(context.Context) *llmclient.TraceContext {
	prop := propagation.TraceContext{}
	return func(ctx context.Context) *llmclient.TraceContext {
		if ctx == nil {
			return nil
		}
		carrier := propagation.MapCarrier{}
		prop.Inject(ctx, carrier)
		tp := carrier.Get("traceparent")
		if tp == "" {
			return nil
		}
		return &llmclient.TraceContext{
			Traceparent: tp,
			Tracestate:  carrier.Get("tracestate"),
		}
	}
}

// SpanStarter returns i as an agentloops.SpanStarter to attach to agentloops.LoopConfig.SpanStarter.
func (i *Instrumentation) SpanStarter() agentloops.SpanStarter { return i }

// StartSpan implements agentloops.SpanStarter, creating SpanKindInternal orchestration spans
// with strictly allowlisted non-secret attributes and emitting low-cardinality orchestration metrics.
func (i *Instrumentation) StartSpan(ctx context.Context, name string, attrs map[string]any) (context.Context, func(error, map[string]any)) {
	started := time.Now()
	loopName := strAttr(attrs, "loop")
	sctx, span := i.tracer.Start(ctx, name,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(safeStartAttrs(name, attrs)...),
	)
	return sctx, func(err error, endAttrs map[string]any) {
		dur := time.Since(started).Seconds()
		span.SetAttributes(safeEndAttrs(name, endAttrs)...)
		switch name {
		case "agent.run":
			stopReason := cmp.Or(strAttr(endAttrs, "stop_reason"), "unknown")
			unverified := boolAttr(endAttrs, "unverified")
			runAttrs := metric.WithAttributes(
				attribute.String("agent.loop.name", loopName),
				attribute.String("agent.stop_reason", stopReason),
				attribute.Bool("agent.unverified", unverified),
			)
			i.runs.Add(sctx, 1, runAttrs)
			i.runDuration.Record(sctx, dur, metric.WithAttributes(
				attribute.String("agent.loop.name", loopName),
				attribute.String("agent.stop_reason", stopReason),
			))
			i.runTurns.Record(sctx, int64Attr(endAttrs, "turns"), metric.WithAttributes(
				attribute.String("agent.loop.name", loopName),
				attribute.String("agent.stop_reason", stopReason),
			))
			i.runRevisions.Record(sctx, int64Attr(endAttrs, "revisions"), metric.WithAttributes(
				attribute.String("agent.loop.name", loopName),
				attribute.String("agent.stop_reason", stopReason),
			))
			if dropped := int64Attr(endAttrs, "trace_dropped"); dropped > 0 {
				i.traceDropped.Add(sctx, dropped, metric.WithAttributes(attribute.String("agent.loop.name", loopName)))
			}
			if err != nil || stopReason == string(agentloops.StopError) {
				span.SetStatus(codes.Error, "run failed")
			}
		case "agent.tool":
			toolName := strAttr(attrs, "tool")
			outcome := cmp.Or(strAttr(endAttrs, "outcome"), "ok")
			i.toolDuration.Record(sctx, dur, metric.WithAttributes(
				attribute.String("agent.loop.name", loopName),
				attribute.String("agent.tool.name", toolName),
				attribute.String("agent.tool.outcome", outcome),
			))
			if err != nil {
				span.SetStatus(codes.Error, "tool error")
			}
		case "agent.verify":
			verifier := cmp.Or(strAttr(endAttrs, "verifier"), strAttr(attrs, "verifier"))
			outcome := cmp.Or(strAttr(endAttrs, "outcome"), "error")
			i.verifyRuns.Add(sctx, 1, metric.WithAttributes(
				attribute.String("agent.loop.name", loopName),
				attribute.String("agent.verifier.name", verifier),
				attribute.String("agent.verifier.outcome", outcome),
			))
			if err != nil {
				span.SetStatus(codes.Error, "verifier error")
			}
		case "agent.turn", "agent.revision":
			if err != nil {
				span.SetStatus(codes.Error, name+" error")
			}
		}
		span.End()
	}
}

// ClaimRun wraps lifecycle.ClaimRun in an agent.claim span and records the
// io.descoped.agent_loops.claims counter without emitting raw claim keys.
func (i *Instrumentation) ClaimRun(ctx context.Context, st agentloops.StateStore, loopName, key, runID string, ttl time.Duration, now func() time.Time) (lifecycle.Claim, error) {
	sctx, span := i.tracer.Start(ctx, "agent.claim",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("agent.loop.name", loopName),
			attribute.Float64("agent.claim.ttl_s", ttl.Seconds()),
		),
	)
	defer span.End()

	claim, err := lifecycle.ClaimRun(sctx, st, key, runID, ttl, now)
	outcome := "claimed"
	switch {
	case err == nil:
	case errors.Is(err, lifecycle.ErrClaimed):
		outcome = "already_claimed"
	default:
		outcome = "error"
		span.SetStatus(codes.Error, "claim error")
	}
	span.SetAttributes(attribute.String("agent.claim.outcome", outcome))
	i.claims.Add(sctx, 1, metric.WithAttributes(
		attribute.String("agent.loop.name", loopName),
		attribute.String("agent.claim.outcome", outcome),
	))
	return claim, err
}

// WrapTraceSink decorates inner (which may be nil) to record point span events
// (route_fallback, compaction, kill_switch) on the active span in ctx and emit
// the route.fallbacks metric. LLM attempt/call events are intentionally ignored
// because llm-client/otel/go owns all gen_ai.* telemetry.
func (i *Instrumentation) WrapTraceSink(inner agentloops.TraceSink, loopName string) agentloops.TraceSink {
	return &traceSinkBridge{ins: i, inner: inner, loopName: loopName}
}

type traceSinkBridge struct {
	ins      *Instrumentation
	inner    agentloops.TraceSink
	loopName string
}

func (b *traceSinkBridge) Emit(ctx context.Context, ev agentloops.TraceEvent) error {
	span := trace.SpanFromContext(ctx)
	switch ev.Kind {
	case agentloops.TraceRouteFallback:
		fromProf, toProf := strAttr(ev.Details, "from_profile"), strAttr(ev.Details, "to_profile")
		errKind, rlReason := strAttr(ev.Details, "error_kind"), strAttr(ev.Details, "rate_limit_reason")
		attrs := []attribute.KeyValue{
			attribute.String("from_model", strAttr(ev.Details, "from_model")),
			attribute.String("from_profile", fromProf),
			attribute.String("to_model", strAttr(ev.Details, "to_model")),
			attribute.String("to_profile", toProf),
			attribute.String("error.type", errKind),
		}
		if rlReason != "" {
			attrs = append(attrs, attribute.String("rate_limit.reason", rlReason))
		}
		if ra := int64Attr(ev.Details, "retry_after_seconds"); ra > 0 {
			attrs = append(attrs, attribute.Int64("retry_after_s", ra))
		}
		if span.IsRecording() {
			span.AddEvent("agent.route_fallback", trace.WithAttributes(attrs...))
		}
		b.ins.routeFallbacks.Add(ctx, 1, metric.WithAttributes(
			attribute.String("agent.loop.name", b.loopName),
			attribute.String("from_profile", fromProf),
			attribute.String("to_profile", toProf),
			attribute.String("error.type", errKind),
			attribute.String("rate_limit.reason", rlReason),
		))
	case agentloops.TraceCompaction:
		if span.IsRecording() {
			span.AddEvent("agent.compaction", trace.WithAttributes(attribute.Int("agent.turn.index", ev.TurnIndex)))
		}
	case agentloops.TraceKillSwitch:
		if span.IsRecording() {
			span.AddEvent("agent.kill_switch", trace.WithAttributes(attribute.Int("agent.turn.index", ev.TurnIndex)))
		}
	case agentloops.TraceRunStart, agentloops.TraceRunEnd, agentloops.TraceTurnStart, agentloops.TraceTurnEnd,
		agentloops.TraceToolStart, agentloops.TraceToolEnd, agentloops.TraceVerifyStart, agentloops.TraceVerifyEnd,
		agentloops.TraceLlmAttempt, agentloops.TraceLlmCall, agentloops.TraceStateSaved:
	}
	if b.inner != nil {
		return b.inner.Emit(ctx, ev)
	}
	return nil
}

func (b *traceSinkBridge) Close(ctx context.Context) error {
	if b.inner != nil {
		return b.inner.Close(ctx)
	}
	return nil
}

func safeStartAttrs(name string, m map[string]any) []attribute.KeyValue {
	if len(m) == 0 {
		return nil
	}
	var out []attribute.KeyValue
	if v := strAttr(m, "loop"); v != "" {
		out = append(out, attribute.String("agent.loop.name", v))
	}
	switch name {
	case "agent.run":
		if v := strAttr(m, "run_id"); v != "" {
			out = append(out, attribute.String("agent.run.id", v))
		}
	case "agent.revision":
		out = append(out,
			attribute.Int64("agent.revision.index", int64Attr(m, "revision")),
			attribute.Bool("agent.revision.is_retry", boolAttr(m, "is_retry")),
		)
	case "agent.turn":
		out = append(out,
			attribute.Int64("agent.turn.index", int64Attr(m, "turn")),
			attribute.String("agent.turn.phase", strAttr(m, "phase")),
			attribute.String("agent.turn.target", strAttr(m, "target")),
			attribute.Bool("agent.turn.is_checker", boolAttr(m, "is_checker")),
			attribute.Int64("agent.turn.clamped_max_tokens", int64Attr(m, "clamped_max_tokens")),
		)
	case "agent.tool":
		out = append(out, attribute.String("agent.tool.name", strAttr(m, "tool")))
	case "agent.verify":
		out = append(out, attribute.String("agent.verifier.name", strAttr(m, "verifier")))
	}
	return out
}

func safeEndAttrs(name string, m map[string]any) []attribute.KeyValue {
	if len(m) == 0 {
		return nil
	}
	var out []attribute.KeyValue
	switch name {
	case "agent.run":
		out = append(out,
			attribute.String("agent.stop_reason", strAttr(m, "stop_reason")),
			attribute.Int64("agent.exit_code", int64Attr(m, "exit_code")),
			attribute.Bool("agent.unverified", boolAttr(m, "unverified")),
			attribute.Int64("agent.trace_dropped", int64Attr(m, "trace_dropped")),
			attribute.Int64("agent.usage.turns", int64Attr(m, "turns")),
			attribute.Int64("agent.usage.tool_calls", int64Attr(m, "tool_calls")),
			attribute.Int64("agent.usage.revisions", int64Attr(m, "revisions")),
		)
	case "agent.turn":
		if v := strAttr(m, "finish_reason"); v != "" {
			out = append(out, attribute.String("agent.turn.finish_reason", v))
		}
		out = append(out, attribute.Bool("agent.turn.paused", boolAttr(m, "paused")))
	case "agent.tool":
		out = append(out,
			attribute.String("agent.tool.outcome", strAttr(m, "outcome")),
			attribute.Int64("agent.tool.output_bytes", int64Attr(m, "output_bytes")),
			attribute.Bool("agent.tool.truncated", boolAttr(m, "truncated")),
			attribute.Int64("agent.tool.media_bytes", int64Attr(m, "media_bytes")),
		)
	case "agent.verify":
		if v := strAttr(m, "verifier"); v != "" {
			out = append(out, attribute.String("agent.verifier.name", v))
		}
		out = append(out,
			attribute.Bool("agent.verifier.passed", boolAttr(m, "passed")),
			attribute.Int64("agent.verifier.issue_count", int64Attr(m, "issues")),
			attribute.String("agent.verifier.outcome", strAttr(m, "outcome")),
		)
	}
	return out
}

func strAttr(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func boolAttr(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

func int64Attr(m map[string]any, key string) int64 {
	switch v := m[key].(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case uint32:
		return int64(v)
	case uint64:
		return int64(v)
	default:
		return 0
	}
}
