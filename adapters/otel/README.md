# `adapters/otel`

Pure-Go OpenTelemetry instrumentation for `descoped/agent-loops`, pairing orchestration spans and low-cardinality `io.descoped.agent_loops.*` metrics with `github.com/descoped/llm-client/otel/go` (`gen_ai.*` CLIENT spans and metrics).

## Design Rules

- **API-only adapter:** Depends only on the OpenTelemetry Go API and `llm-client/otel/go` — zero OTLP, Prometheus, or cloud SDK exporters. Hosts configure exporters in `main()`.
- **Zero metric double-counting:** `llm-client/otel/go` owns all `gen_ai.*` and `io.descoped.llm_client.*` telemetry; `adapters/otel` owns only `agent.*` internal spans and `io.descoped.agent_loops.*` metrics.
- **No prompts or secrets:** Only allowlisted operational attributes are recorded. High-cardinality IDs (`agent.run.id`) appear on spans only, never on metric labels (compatible with Prometheus/Grafana and GCP Cloud Monitoring).

## Wiring

```go
ins, err := oteladapter.New(oteladapter.Options{
    TracerProvider: tp,
    MeterProvider:  mp,
})
routerCfg.Observer = ins.Observer()
routerCfg.TraceContext = ins.TraceContext()
loopCfg.SpanStarter = ins.SpanStarter()
loopCfg.TraceSink = ins.WrapTraceSink(baseSink, loopCfg.Name)
```

## One-Shot Serverless Jobs

In AWS Lambda, ECS Fargate Spot, GCP Cloud Run Jobs, GitHub Actions, or CLI runs, always flush exporters before exiting:

```go
flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
defer cancel()
_ = tp.Shutdown(flushCtx)
_ = mp.Shutdown(flushCtx)
```

A companion Grafana dashboard is provided in `grafana/agent-loops.json`.
