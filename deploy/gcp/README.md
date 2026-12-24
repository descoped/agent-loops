# GCP Serverless Deployment Guide (`agent-loops`)

Reference blueprints for running `agent-loops` at **$0 idle cost** on Google Cloud Run Jobs, paired with `adapters/gcs`, `adapters/gcpauth`, and `adapters/otel`.

> Note: By default `Dockerfile.cloudrun` builds `./examples/aws_worker`, which uses in-memory stores and an offline demo provider so container quick-starts run with zero credentials. Override `TARGET_PKG` with your own worker binary wired to `adapters/gcs`, `adapters/gcpauth`, and `adapters/otel` for production.

## Architecture ($0 Idle)

- **Compute:** Cloud Run Jobs triggered by Cloud Scheduler or Eventarc (zero always-on services, billed per execution second, up to 24 h max task timeout).
- **State, Facts, Traces & Kill Switch:** One private GCS bucket (Uniform Bucket-Level Access enabled, Public Access Prevention enforced) wired through `adapters/gcs`.
- **LLM Authentication:**
  - **Vertex AI (`gemini-*`):** Service Account Workload Identity / GCE metadata server via `adapters/gcpauth.NewRefreshingVertexProvider`, automatically rotating 1-hour OAuth2 tokens while preserving shared `AimdLimiter`, `ResilientRetry`, `Observer`, and `TraceContext`.
  - **Anthropic / OpenAI:** Mounted read-only from Google Secret Manager as Cloud Run Jobs secret volume mounts or environment variables (never baked into images or plain config files).
- **Observability:** Wire `adapters/otel` (`New`, then `SpanStarter()`, `Observer()` and `TraceContext()`) to Google Cloud Trace / Cloud Monitoring OTLP (`telemetry.googleapis.com`) or Grafana Cloud, flushing via `context.WithoutCancel(ctx)` before exit.

## Least-Privilege IAM Boundary (Immutable Kill Switch)

Keep the agent's runtime service account strictly unable to rewrite or delete `control/KILLSWITCH`:

1. **Agent Service Account (`agent-loops-runner@YOUR_PROJECT_ID.iam.gserviceaccount.com`):**
   - Grant `roles/storage.objectUser` on the bucket conditioned via IAM Condition to object names starting with `YOUR_PREFIX/state/`, `YOUR_PREFIX/facts/`, and `YOUR_PREFIX/traces/`:
     ```
     resource.name.startsWith("projects/_/buckets/YOUR_BUCKET_NAME/objects/YOUR_PREFIX/state/") ||
     resource.name.startsWith("projects/_/buckets/YOUR_BUCKET_NAME/objects/YOUR_PREFIX/facts/") ||
     resource.name.startsWith("projects/_/buckets/YOUR_BUCKET_NAME/objects/YOUR_PREFIX/traces/")
     ```
   - Grant a custom role with **only** `storage.objects.get` (never `storage.objects.create` or `storage.objects.delete`) on the exact sentinel object, plus a role with `storage.buckets.get` and `storage.objects.list` on the bucket. `adapters/gcs.KillSwitch` needs the first to distinguish an absent sentinel from a missing bucket and fail closed. `FactStore.Query` needs the second, because a condition on object names does not apply to listing. The condition for the sentinel object:
     ```
     resource.name == "projects/_/buckets/YOUR_BUCKET_NAME/objects/YOUR_PREFIX/control/KILLSWITCH"
     ```
   - Grant `roles/aiplatform.user` on the project when using Vertex AI via `adapters/gcpauth`.
   - Grant `roles/cloudtrace.agent` / `roles/monitoring.metricWriter` (or `roles/telemetry.writer`) if exporting OTel directly to GCP.
2. **Operator Role (separate human/admin principal):**
   - Holds `storage.objects.create` and `storage.objects.delete` on `YOUR_PREFIX/control/KILLSWITCH` to pause or resume loops:
     ```bash
     printf 'maintenance pause' | gcloud storage cp - gs://YOUR_BUCKET_NAME/YOUR_PREFIX/control/KILLSWITCH
     gcloud storage rm gs://YOUR_BUCKET_NAME/YOUR_PREFIX/control/KILLSWITCH
     ```

## SIGTERM & Graceful Shutdown (10-Second Window)

Cloud Run Jobs sends `SIGTERM` followed by `SIGKILL` after **10 seconds** when a task is cancelled or hits its task timeout:

- Wrap the root context with `signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)` and translate cancellation into `agentloops.ErrInterrupted` (`StopInterrupted`, exit code `6`).
- Flush `adapters/gcs.TraceSink.Close(flushCtx)` and `adapters/otel` `Shutdown(flushCtx)` with a bounded `context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)` so the final trace segment and OTel spans land cleanly before `SIGKILL`.
- Configure Cloud Run Jobs `maxRetries: 0` when using `lifecycle.ClaimRun` with strict idempotency, or call `CompleteRun` or `ReleaseRun` at the end of each run: a retry of a completed run short-circuits with 0 LLM tokens, and a retry of a failed run starts immediately.

## Bucket Lifecycle Policy

Add a GCS Object Lifecycle rule to expire `<prefix>/traces/` segments after 30–90 days while keeping `<prefix>/state/` and `<prefix>/facts/` durable.

## Verification

### 1. Local Container Build (Offline, $0)

```bash
docker build -f deploy/gcp/Dockerfile.cloudrun -t agent-loops-cloudrun-local .
docker run --rm agent-loops-cloudrun-local
echo "Exit code: $?" # 0 on StopCompleted, 6 on SIGTERM (StopInterrupted)
```

### 2. Local GCS Emulator (`fake-gcs-server`)

```bash
cd adapters/gcs
STORAGE_EMULATOR_HOST=http://127.0.0.1:4443 \
AGENT_LOOPS_GCS_TEST_BUCKET=agent-loops-local \
GOWORK=off go test -tags=integration -v -race ./...
```

### 3. Live GCS Bucket & Restricted Service Account Check

```bash
cd adapters/gcs
AGENT_LOOPS_GCS_TEST_BUCKET=YOUR_SCRATCH_BUCKET \
AGENT_LOOPS_GCS_TEST_PREFIX=it-smoke \
GOWORK=off go test -tags=integration -v -race ./...
```

With the restricted Agent service account (confirming `403 Forbidden` on `control/KILLSWITCH` write while absent reads return `Halted=false`):

```bash
cd adapters/gcs
AGENT_LOOPS_GCS_TEST_BUCKET=YOUR_SCRATCH_BUCKET \
AGENT_LOOPS_GCS_TEST_PREFIX=YOUR_PREFIX \
AGENT_LOOPS_GCS_TEST_EXACT_PREFIX=true \
AGENT_LOOPS_GCS_TEST_SKIP_KILLSWITCH_WRITE=true \
GOWORK=off go test -tags=integration -v -race ./...
```
