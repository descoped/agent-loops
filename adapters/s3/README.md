# `adapters/s3`

Pure-Go (`CGO_ENABLED=0`) AWS S3 and Cloudflare R2 implementations of `agentloops.StateStore`, `agentloops.FactStore`, `agentloops.TraceSink`, and `agentloops.KillSwitch` for $0-idle serverless deployments (AWS Lambda, ECS Fargate Spot, GitHub Actions).

## Guarantees

- **Atomic CAS (`StateStore`):** Single-part `PutObject` with `If-None-Match: "*"` (create) and `If-Match: <etag>` (CAS update). Maps HTTP `412 PreconditionFailed`, HTTP `409 ConditionalRequestConflict`, and HTTP `404` on non-empty `Version` all to `agentloops.ErrVersionConflict`, so `lifecycle.ClaimRun` and `lifecycle.ApprovalCheckpoint` work unchanged.
- **IAM-enforced immutable `KillSwitch`:** Polls a single sentinel key (default `control/KILLSWITCH`) via direct `GetObject`. Put it under an IAM prefix where the runtime role grants `s3:GetObject` only (never `PutObject`/`DeleteObject`). `404` = running, `200` = halted, any other error (`403`, `5xx`, timeout) fails closed as halted.
- **Preemption-safe `TraceSink`:** Buffers JSONL and flushes immutable create-only segment objects (`If-None-Match: "*"`) on byte/event thresholds and on `Close`.
- **Contention-free `FactStore`:** Appends sharded create-only JSONL objects (`If-None-Match: "*"`) safe for concurrent multi-repo sweeps.

## Cloudflare R2

Configure `*s3.Client` with `BaseEndpoint` pointing at your R2 endpoint and `UsePathStyle: true`, then pass it directly to `NewStateStore`, `NewFactStore`, `NewTraceSink`, and `NewKillSwitch`.
