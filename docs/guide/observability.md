---
title: "Observability"
description: "OpenTelemetry spans and metrics for runs, turns, tools and verifiers, and the relation to trace events."
order: 14
section: "Operations"
---

# Observability

`agent-loops` has two independent outputs. A [trace sink](../glossary.md#trace-sink) stores the events of a run as an
audit record. `adapters/otel` creates OpenTelemetry spans and metrics for monitoring.

| | Trace sink | `adapters/otel` |
|---|---|---|
| Purpose | Audit record of one run | Monitoring across runs |
| Configuration | `LoopConfig.TraceSink` | `LoopConfig.SpanStarter`, `RouterConfig.Observer`, `RouterConfig.TraceContext` |
| Destination | Memory, JSONL, SQLite, S3 or GCS | Any OpenTelemetry exporter |
| Documentation | [Trace events](stores.md#trace-events-and-flush-guarantees) | The sections below |

## Configuration

```sh
go get github.com/descoped/agent-loops/adapters/otel@latest
```

The adapter depends on the OpenTelemetry API and on `github.com/descoped/llm-client/otel/go`. The program configures the
SDK and the exporter, and passes the providers to `New`. Without providers, `New` uses the OpenTelemetry globals.

```go
import (
	agentloops "github.com/descoped/agent-loops"
	oteladapter "github.com/descoped/agent-loops/adapters/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

func instrument(
	tp trace.TracerProvider, mp metric.MeterProvider,
	router *agentloops.RouterConfig, loop *agentloops.LoopConfig,
) error {
	ins, err := oteladapter.New(oteladapter.Options{TracerProvider: tp, MeterProvider: mp})
	if err != nil {
		return err
	}
	router.Observer = ins.Observer()
	router.TraceContext = ins.TraceContext()
	loop.SpanStarter = ins.SpanStarter()
	loop.TraceSink = ins.WrapTraceSink(loop.TraceSink, loop.Name)
	return nil
}
```

| Method | Result |
|---|---|
| `Observer` | Spans and metrics of each LLM call, from `llm-client/otel/go` |
| `TraceContext` | W3C `traceparent` and `tracestate` headers on each LLM request |
| `SpanStarter` | Spans and metrics of runs, revisions, turns, tools and verifiers |
| `WrapTraceSink` | Span events for route fallbacks, compaction and the kill switch, and the `route.fallbacks` metric |
| `ClaimRun` | `lifecycle.ClaimRun` with a span and the `claims` metric |

## Spans

| Span | Scope | Attributes include |
|---|---|---|
| `agent.run` | One call of `RunLoop` or `RunVerified` | `agent.run.id`, `agent.stop_reason`, `agent.exit_code`, `agent.usage.turns` |
| `agent.revision` | One maker attempt and its verification | `agent.revision.index` |
| `agent.turn` | One model turn | `agent.turn.index`, `agent.turn.phase`, `agent.turn.target` |
| `agent.tool` | One tool call | `agent.tool.name`, `agent.tool.outcome`, `agent.tool.output_bytes` |
| `agent.verify` | One verifier | `agent.verifier.name`, `agent.verifier.passed` |
| `agent.claim` | One claim attempt | `agent.claim.outcome`, `agent.claim.ttl_s` |

The LLM spans of `llm-client` are children of the turn.

## Metrics

All names have the prefix `io.descoped.agent_loops.`.

| Metric | Type | Value |
|---|---|---|
| `runs` | Counter | Runs by stop reason |
| `run.duration` | Histogram, seconds | Duration of a run |
| `run.turns` | Histogram | Turns per run |
| `run.revisions` | Histogram | Revisions per run |
| `tool.duration` | Histogram, seconds | Duration of a tool call |
| `verify.runs` | Counter | Verifier results by verifier and outcome |
| `route.fallbacks` | Counter | Fallbacks by profile and reason |
| `claims` | Counter | Claim attempts by outcome |
| `trace.dropped` | Counter | Trace events that were not delivered to the trace sink |

Tokens and LLM latency are in the metrics of `llm-client`.
[`adapters/otel/grafana/agent-loops.json`](../../adapters/otel/grafana/agent-loops.json) is a Grafana dashboard for
both.

## Recorded data

Attributes come from an allowlist. Prompts, tool arguments, tool output and credentials are never recorded. The run ID
is an attribute of spans only, because a metric label with a value per run creates one time series per run.

## Shutdown

A short process must flush the exporters before it exits. Use a context that is not cancelled with the run:

```go
flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
defer cancel()
err := errors.Join(tp.Shutdown(flushCtx), mp.Shutdown(flushCtx))
```

On AWS Lambda, call `ForceFlush` at the end of each invocation instead. The process handles further invocations, and
`Shutdown` stops the providers permanently.

## Next steps

- [State stores and traces](stores.md): trace events and flush guarantees.
- [Deployment](deployment.md): shutdown time on Lambda and in containers.
