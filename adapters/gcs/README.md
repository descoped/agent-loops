# `adapters/gcs`

Pure-Go (`CGO_ENABLED=0`) Google Cloud Storage implementations of `agentloops.StateStore`, `agentloops.FactStore`, `agentloops.TraceSink`, and `agentloops.KillSwitch` for $0-idle GCP Cloud Run Jobs and serverless deployments.

## Guarantees

- **Atomic CAS (`StateStore`):** Maps `Document.Version` to GCS's monotonic `Generation` (read directly from `NewReader` attributes with zero extra `Attrs` RPC). `Version == ""` uses `storage.Conditions{DoesNotExist: true}` (`ifGenerationMatch=0`); `Version != ""` uses `storage.Conditions{GenerationMatch: gen}` with single-shot uploads (`ChunkSize = 0`); HTTP `412 Precondition Failed` maps to `agentloops.ErrVersionConflict` (zero ABA). Note that `ChunkSize = 0` disables resumable uploads and client-side upload retries (relevant near `HardMaxDocumentBytes` = 32 MiB), and an ambiguous commit (lost response after GCS writes) fails closed as `ErrVersionConflict` on retry (for `lifecycle.ClaimRun`, no duplicate worker runs until the lease expires).
- **IAM-enforced immutable `KillSwitch`:** Polls a single sentinel object (default `control/KILLSWITCH`, prefixed by `WithPrefix`) via direct `NewReader`, and confirms bucket existence via `Bucket.Attrs` on `storage.ErrObjectNotExist` (because `cloud.google.com/go/storage` maps missing buckets to `ErrObjectNotExist` as well). Grant the agent service account `storage.objects.get` ONLY on the sentinel object (never `create` or `delete`) plus `storage.buckets.get` on the bucket. Only an absent sentinel in an existing bucket counts as running; `200 OK` means halted; every other error (`403`, missing bucket, `5xx`, timeout) fails closed as halted.
- **Preemption-safe `TraceSink`:** Buffers JSONL and flushes immutable create-only segment objects (`DoesNotExist: true`) keyed with a per-sink nonce on byte/event thresholds and on `Close`, designed for GCS's 1-write/sec per-object limit and Cloud Run Jobs' 10-second `SIGTERM` grace window. Failed `Close` flushes retain the buffered tail and remain retryable, and a `412` on a previously committed segment advances to the next part number so the sink never wedges.
- **Contention-free `FactStore`:** Appends sharded create-only JSONL objects (`DoesNotExist: true`) safe for concurrent multi-repo sweeps without hitting per-object write limits.

## Live Integration Smoke Test

`gcs_integration_test.go` (`//go:build integration`) verifies `StateStore` CAS, 10-way concurrent `lifecycle.ClaimRun`, `ApprovalCheckpoint`/`CheckResume`, `KillSwitch` (including `AGENT_LOOPS_GCS_TEST_SKIP_KILLSWITCH_WRITE=true`), sharded `FactStore`, and segmented `TraceSink` against a real GCS bucket, cleaning up all objects under its unique test prefix:

```bash
AGENT_LOOPS_GCS_TEST_BUCKET=your-scratch-bucket \
GOWORK=off go test -tags=integration -v -race ./...
```

Optional environment variables: `AGENT_LOOPS_GCS_TEST_PREFIX`, `AGENT_LOOPS_GCS_TEST_EXACT_PREFIX=true`, `AGENT_LOOPS_GCS_TEST_SKIP_KILLSWITCH_WRITE=true`, and the standard GCS SDK `STORAGE_EMULATOR_HOST` for running against a local emulator (e.g., `fake-gcs-server`).
