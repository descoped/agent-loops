# AWS Serverless Deployment Guide (`agent-loops`)

Reference blueprints for running `agent-loops` at **$0 idle cost** on AWS Lambda (`provided.al2023`, `arm64`) and AWS ECS Fargate Spot, showing how production hosts wire `adapters/s3` and `adapters/otel`.

> Note: By default `Dockerfile.fargate` and `Dockerfile.lambda` build `./examples/aws_worker`, which uses in-memory stores and an offline demo provider so container quick-starts run with zero credentials. Override `TARGET_PKG` with your own worker binary wired to `adapters/s3` and `adapters/otel` for production, and `TARGET_MODULE` when that binary has its own `go.mod`.

## Files

| File | Purpose |
|---|---|
| `Dockerfile.fargate` | Static `CGO_ENABLED=0` `distroless/static-debian12:nonroot` image for ECS Fargate Spot. |
| `Dockerfile.lambda` | Static `CGO_ENABLED=0` `provided.al2023` image using `runtime/awslambda` (works locally with Lambda RIE and on AWS Lambda). |
| `ecs-task-definition.example.json` | Example ARM64 ECS Fargate Spot task definition (`stopTimeout: 120`, read-only rootfs, SSM secret injection). |
| `s3-lifecycle.example.json` | Example S3 lifecycle policy expiring `<prefix>/traces/*` after 30 days and aborting incomplete multipart uploads. |
| `iam-agent-policy.json` | Least-privilege IAM policy for the ECS Task Role / Lambda Execution Role (read-only immutable `control/KILLSWITCH`). |
| `iam-operator-killswitch-policy.json` | Separate operator IAM policy to activate or clear `control/KILLSWITCH`. |

---

## 1. Local Verification First ($0, No AWS Account Needed)

### Local ECS Fargate Container

```bash
docker build -f deploy/aws/Dockerfile.fargate -t agent-loops-fargate-local .
docker run --rm agent-loops-fargate-local
echo "Exit code: $?" # 0 on StopCompleted, 6 on SIGTERM (StopInterrupted)
```

### Local AWS Lambda (`provided.al2023` + Lambda RIE)

```bash
docker build -f deploy/aws/Dockerfile.lambda -t agent-loops-lambda-local .
docker run --rm -p 9000:8080 agent-loops-lambda-local
```

In a second terminal:

```bash
# First invocation completes and claims run_key
curl -sS -XPOST "http://localhost:9000/2015-03-31/functions/function/invocations" \
  -d '{"run_key":"local-1","task":"Summarize repository status"}'

# Duplicate invocation with the same run_key short-circuits with 0 LLM tokens
# (within one warm sandbox in the default in-memory example; cross-container
# deduplication uses adapters/s3.StateStore in production).
curl -sS -XPOST "http://localhost:9000/2015-03-31/functions/function/invocations" \
  -d '{"run_key":"local-1","task":"Summarize repository status"}'
```

### Local S3-Compatible Emulator (MinIO / RustFS / LocalStack)

```bash
cd adapters/s3
AGENT_LOOPS_S3_TEST_BUCKET=agent-loops-local \
AGENT_LOOPS_S3_TEST_ENDPOINT=http://127.0.0.1:9000 \
AGENT_LOOPS_S3_TEST_PATH_STYLE=true \
AWS_ACCESS_KEY_ID=minioadmin \
AWS_SECRET_ACCESS_KEY=minioadmin \
AWS_REGION=us-east-1 \
GOWORK=off go test -tags=integration -v -race ./...
```

---

## 2. Live AWS S3 & IAM Verification

1. Create a private S3 bucket (Block All Public Access enabled, SSE-S3/KMS, lifecycle rule expiring `<prefix>/traces/*` after 30–90 days).
2. Run the live integration suite against the scratch bucket:

```bash
cd adapters/s3
AGENT_LOOPS_S3_TEST_BUCKET=your-scratch-bucket \
AGENT_LOOPS_S3_TEST_PREFIX=it-smoke \
AWS_REGION=eu-west-1 \
GOWORK=off go test -tags=integration -v -race ./...
```

3. To verify a least-privilege Agent role built from `iam-agent-policy.json` (which must NOT be able to write `control/KILLSWITCH`), run with `AGENT_LOOPS_S3_TEST_SKIP_KILLSWITCH_WRITE=true` and `AGENT_LOOPS_S3_TEST_EXACT_PREFIX=true` (matching `YOUR_PREFIX` in the IAM policy, or grant `it-smoke/*` in the scratch policy). Because the Agent role intentionally lacks `s3:DeleteObject`, clean up scratch objects afterward with a privileged principal or a bucket lifecycle rule. This check explicitly verifies against real AWS S3 that:
   - absent `control/KILLSWITCH` returns `Halted=false` (`404 NoSuchKey`, not `403 AccessDenied`), and
   - `PutObject` on `control/KILLSWITCH` fails specifically with AWS error code `AccessDenied`.

   S3 evaluates the `s3:prefix` condition against the key of a `GetObject`, so every prefix the agent reads must be in it. If an absent object returns `403`, its prefix is missing: the kill switch stops every run, and loading a missing `state/` document fails. Add the prefix and run the check again.

### Lambda and ECS Fargate with the smoke worker

`adapters/s3/cmd/smoke-worker` keeps claims, facts, traces and the kill switch in S3 and calls no LLM. Its provider waits for a set delay before it answers, which gives time to interrupt a run.

```bash
docker build -f deploy/aws/Dockerfile.fargate \
  --build-arg TARGET_MODULE=adapters/s3 --build-arg TARGET_PKG=./cmd/smoke-worker -t smoke-fargate .
docker build --provenance=false -f deploy/aws/Dockerfile.lambda \
  --build-arg TARGET_MODULE=adapters/s3 --build-arg TARGET_PKG=./cmd/smoke-worker -t smoke-lambda .
```

Lambda refuses an image index, so build the image you push without provenance attestations.

Set `AGENT_LOOPS_S3_BUCKET` and `AGENT_LOOPS_S3_PREFIX` on the task and the function. For a local S3-compatible server, add `AGENT_LOOPS_S3_ENDPOINT` and `AGENT_LOOPS_S3_PATH_STYLE=true`.

| Check | Fargate (environment) | Lambda (event) | Expected `stop_reason` | Exit code |
|---|---|---|---|---|
| Complete | `RUN_KEY=a` | `{"run_key":"a"}` | `completed`, 54 tokens | 0 |
| Same key again | `RUN_KEY=a` | `{"run_key":"a"}` | `short_circuited`, 0 tokens | 0 |
| Interrupt | `RUN_KEY=b DELAY=5m`, then `aws ecs stop-task` | `{"run_key":"b","delay":"1h"}`, stops 15 s before the function timeout | `interrupted` | 6 |
| Kill switch | write `control/KILLSWITCH`, then `RUN_KEY=c` | write it, then `{"run_key":"c"}` | `kill_switched` | 3 |

A completed key is permanent: a second run returns `short_circuited`. To repeat a run, use a new key or delete `<prefix>/state/runs/<key>` as an administrator; the example agent and operator roles have no permission to delete it. An interrupted, halted or failed run releases its claim, and the key can be retried immediately. If the process is killed or the release fails, the claim expires after 20 minutes plus the delay. Until then, a retry returns `short_circuited` with exit code 0 and `"detail":"run already claimed"`, although the run is incomplete. After an interrupted run, its trace segment must be under `<prefix>/traces/`.

---

## 3. Production Wiring Checklist

- **S3 client retries:** Keep the SDK's default retries. `adapters/s3` disables them per request for the conditional writes in `StateStore.Save` and `FactStore.Append`, where a retry after a lost response would return a false `412`.
- **Idle connections on Lambda:** S3 closes idle connections while Lambda freezes the execution environment, and the next write on a stale connection fails with `EOF`. Set `IdleConnTimeout` to a few seconds, as in `adapters/s3/cmd/smoke-worker`:
  ```go
  // awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
  cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithHTTPClient(
  	awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) { tr.IdleConnTimeout = 5 * time.Second }),
  ))
  ```
- **ECS Fargate Spot ($0 idle, zero NAT Gateway):**
  - Run tasks on demand via EventBridge Scheduler in a public subnet with `assignPublicIp=ENABLED` (avoids ~$32/mo NAT Gateway idle cost) and a restricted outbound-only security group.
  - Wire `awslambda.WithSignalInterrupt(context.Background())` so Fargate's `SIGTERM` (up to 120 s Spot warning) stops cleanly with `StopInterrupted` (exit code `6`) and flushes `TraceSink` + OTel exporters via `context.WithoutCancel(ctx)`.
  - Fargate has no task timeout: a hung run is billed until the task is stopped. Set `Budget.MaxWallClock` to the maximum run duration, and a claim TTL that exceeds it.
- **AWS Lambda (`provided.al2023`, `arm64`, up to 30 min):**
  - Set the function timeout to the maximum of 1,800 s (5,400 s for asynchronous invocations on Lambda Managed Instances). Lambda bills the actual duration, not the timeout. Use `Budget` to limit a run.
  - Set a `lifecycle.ClaimRun` TTL that exceeds the function timeout. A shorter TTL allows concurrent runs of the same key. The smoke worker computes the TTL from its delay.
  - Build a zip package directly with `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bootstrap . && zip function.zip bootstrap`, or deploy `Dockerfile.lambda`.
  - Initialize a single process-wide `Router` (`NewRouter(cfg, creds, nil, "")`) once on cold start so warm invocations share `*llmclient.AimdLimiter` and HTTP connection pools.
  - `runtime/awslambda.Run` subtracts `DefaultShutdownMargin` (5 s) from `Lambda-Runtime-Deadline-Ms` and cancels with `agentloops.ErrInterrupted` so traces and OTel metrics flush before Lambda freezes the sandbox. For a worker that uses `lifecycle.ClaimRun`, set `awslambda.WithShutdownMargin(15 * time.Second)`: up to 10 s for the trace and 3 s for the claim release. The function timeout must exceed the margin; otherwise every invocation fails with `Runtime.TimeoutTooShort`. The Lambda default timeout is 3 s.
- **Secrets:** Inject LLM API keys (Anthropic, OpenAI, Gemini) via ECS Task Definition `secrets` (AWS Secrets Manager / SSM Parameter Store) or Lambda environment/extension — zero AWS Secrets Manager SDK in Go code. Note that AWS Bedrock is not currently a wire adapter in `descoped/llm-client`.
- **Observability:** Wire `adapters/otel` (`New`, then `SpanStarter()`, `Observer()` and `TraceContext()`) to AWS ADOT Collector, CloudWatch OTLP, or Grafana Cloud, and flush with `Shutdown(flushCtx)` / `ForceFlush(flushCtx)` before exit.
- **Error logging on Lambda:** Lambda does not write handler errors to CloudWatch Logs. Log them in the handler; for scheduled and asynchronous invocations the log is the only record.
- **S3 lifecycle rules:** Exclude `control/` and `state/` from expiration. Expiration deletes `control/KILLSWITCH`, which resumes the loops, and the claims and checkpoints in `state/`.
- **Emergency Kill Switch:** Activate from the operator role with:
  ```bash
  printf 'maintenance pause' | aws s3 cp - s3://YOUR_BUCKET_NAME/YOUR_PREFIX/control/KILLSWITCH
  ```
  Clear with `aws s3 rm s3://YOUR_BUCKET_NAME/YOUR_PREFIX/control/KILLSWITCH`.
