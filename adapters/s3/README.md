# `adapters/s3`

Pure-Go (`CGO_ENABLED=0`) AWS S3 and Cloudflare R2 implementations of `agentloops.StateStore`, `agentloops.FactStore`, `agentloops.TraceSink`, and `agentloops.KillSwitch` for $0-idle serverless deployments (AWS Lambda, ECS Fargate Spot, GitHub Actions).

## Guarantees

- **Atomic CAS (`StateStore`):** Single-part `PutObject` with `If-None-Match: "*"` (create) and `If-Match: <etag>` (CAS update). Maps S3 error codes `PreconditionFailed`, `ConditionalRequestConflict`, and `NoSuchKey` (on non-empty `Version`) to `agentloops.ErrVersionConflict` while preserving bucket/IAM errors (`NoSuchBucket`, `AccessDenied`). `Save` and `FactStore.Append` make one attempt whatever the client's retry setting, so a lost HTTP response on a succeeded write is not retried into `412`. Leave the client's retries on: reads, the kill switch check among them, use them.
- **IAM-enforced immutable `KillSwitch`:** Polls a single sentinel key (default `control/KILLSWITCH`, prefixed by `WithPrefix` to `<prefix>/control/KILLSWITCH`) via direct `GetObject`. Grant the agent runtime role `s3:GetObject` plus `s3:ListBucket` scoped with an `s3:prefix` condition to the sentinel key — and never `s3:PutObject` or `s3:DeleteObject` — so S3 returns `404 NoSuchKey` (running) instead of `403 AccessDenied` when the sentinel is absent. Only `NoSuchKey` counts as running; `200` means halted; every other error (including `404 NoSuchBucket`, `403`, `5xx`, timeout) fails closed as halted.
- **Preemption-safe `TraceSink`:** Buffers JSONL and flushes immutable create-only segment objects (`If-None-Match: "*"`) keyed with a per-sink nonce on byte/event thresholds and on `Close`, so resumed runs with the same `runID` never collide with earlier segments and failed `Close` flushes remain retryable. A `412` on a segment that was committed but whose response was lost moves the sink to the next part number; events of that flush may be written twice.
- **Contention-free `FactStore`:** Appends sharded create-only JSONL objects (`If-None-Match: "*"`) safe for concurrent multi-repo sweeps. `Query` issues one `GetObject` per shard in writer-UTC lexical order (suitable for bounded sweeps; compact shards periodically for high-append workloads).

## Cloudflare R2

Configure `*s3.Client` with `BaseEndpoint` pointing at your R2 endpoint and `UsePathStyle: true`, then pass it directly to `NewStateStore`, `NewFactStore`, `NewTraceSink`, and `NewKillSwitch`.

## Live Integration Smoke Test

`s3_integration_test.go` (`//go:build integration`) verifies `StateStore` CAS, 10-way concurrent `lifecycle.ClaimRun`, `ApprovalCheckpoint`/`CheckResume`, `KillSwitch`, sharded `FactStore`, and segmented `TraceSink` against a real AWS S3 bucket, Cloudflare R2, or local S3-compatible emulator (MinIO/RustFS/LocalStack), cleaning up all objects written under its unique test prefix:

```bash
AGENT_LOOPS_S3_TEST_BUCKET=your-scratch-bucket \
AWS_REGION=eu-west-1 \
GOWORK=off go test -tags=integration -v -race ./...
```

Optional environment variables: `AGENT_LOOPS_S3_TEST_ENDPOINT`, `AGENT_LOOPS_S3_TEST_PATH_STYLE=true`, `AGENT_LOOPS_S3_TEST_PREFIX`, `AGENT_LOOPS_S3_TEST_EXACT_PREFIX=true`, `AGENT_LOOPS_S3_TEST_REGION`, and `AGENT_LOOPS_S3_TEST_SKIP_KILLSWITCH_WRITE=true` (verifies a read-only Agent IAM role gets `AccessDenied` when writing `control/KILLSWITCH`). See [deploy/aws/README.md](../../deploy/aws/README.md) for IAM policies, container blueprints and the live Lambda and Fargate checks with `cmd/smoke-worker`.
