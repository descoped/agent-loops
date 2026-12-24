---
title: "Deployment"
description: "Loops on AWS Lambda, ECS Fargate and Cloud Run jobs: timeouts, interruption, claims and permissions."
order: 15
section: "Operations"
---

# Deployment

A run is a Go function call, so a loop is deployed as part of any Go program: a CLI, a server, a scheduled job or a
serverless function. The library has no server or database of its own.

| Platform | Maximum duration | Interruption signal | Required setting |
|---|---|---|---|
| AWS Lambda | 30 minutes; 90 minutes for asynchronous invocations on Lambda Managed Instances | Deadline of the invocation | Function timeout and shutdown margin |
| Amazon ECS on Fargate | None | `SIGTERM`, then `SIGKILL` after `stopTimeout` (maximum 120 seconds) | `Budget.MaxWallClock` |
| Cloud Run jobs | Task timeout | `SIGTERM`, then `SIGKILL` after 10 seconds | Task timeout |

The Dockerfiles, IAM policies and commands are in [`deploy/aws`](../../deploy/aws/README.md) and
[`deploy/gcp`](../../deploy/gcp/README.md).

## Run lifecycle

A serverless trigger can deliver the same event twice, and a platform can stop a run at any time. A worker handles both
in this order:

1. Claim the idempotency key with `lifecycle.ClaimRun`. Set a TTL slightly above the maximum duration of a run.
2. Run the loop with a context that is cancelled with `agentloops.ErrInterrupted`.
3. Save the result.
4. Call `lifecycle.CompleteRun` for a completed run, and `lifecycle.ReleaseRun` for every other result. A retry of a
   released key starts immediately.

`ErrClaimed` means that another run holds the key, not that the run has completed. See
[Claims and approval checkpoints](claims-and-checkpoints.md).

Keep state, claims and traces in a shared store, such as `adapters/s3` or `adapters/gcs`. The memory and filesystem
stores do not outlive a container. See [State stores and traces](stores.md).

## AWS Lambda

`runtime/awslambda` is a custom runtime for `provided.al2023` without the AWS SDK. `Run` polls for invocations and
cancels the context of the handler with `ErrInterrupted` before the function timeout. The loop then stops with the stop
reason `interrupted`, and the handler has time to flush the trace and release the claim.

```go
import (
	"context"
	"time"

	"github.com/descoped/agent-loops/runtime/awslambda"
)

func main() {
	handler := func(ctx context.Context, inv awslambda.Invocation) ([]byte, error) {
		return runOnce(ctx, inv.Payload) // claim, run, save, complete or release
	}
	if err := awslambda.Run(context.Background(), handler,
		awslambda.WithShutdownMargin(15*time.Second)); err != nil {
		panic(err)
	}
}
```

- **Shutdown margin:** default 5 seconds. Set 15 seconds for a worker that uses claims: up to 10 seconds for the trace
  and 3 seconds for the release of the claim.
- **Function timeout:** set the maximum, 1,800 seconds, and limit a run with its [budget](guards-and-budgets.md). Lambda
  bills the actual duration. The default timeout of 3 seconds is below the margin: every invocation then fails with
  `Runtime.TimeoutTooShort`.
- **Errors:** Lambda does not log handler errors. Log them in the handler.
- **Warm invocations:** create the `Router` once per process. Later invocations reuse its connections and rate limiter.
- **Idle connections:** set `IdleConnTimeout` of the S3 client to a few seconds. S3 closes idle connections while the
  execution environment is frozen, and a write on a stale connection fails with `EOF`.

## Containers

`awslambda.WithSignalInterrupt` cancels the context with `ErrInterrupted` on `SIGTERM` or an interrupt. It works on
every platform that stops a container with a signal.

```go
func main() {
	ctx, stop := awslambda.WithSignalInterrupt(context.Background())
	defer stop()
	res := run(ctx) // agentloops.RunResult
	os.Exit(res.StopReason.ExitCode())
}
```

The [exit code](loops.md#stop-reasons-and-exit-codes) reports the result to the scheduler. An interrupted run exits with
code 6.

- **Amazon ECS on Fargate:** a task has no timeout. Set `Budget.MaxWallClock`; a run without it can continue, and be
  billed, until the task is stopped.
- **Cloud Run jobs:** 10 seconds remain after `SIGTERM`. Limit the flush of traces and spans to 5 seconds. Use
  `adapters/gcpauth` to refresh the access token of a Vertex AI provider during a long run.

## Kill switch permissions

The kill switch stops every loop that uses the same bucket and prefix. Give the role of the agent read access only to
the `control/KILLSWITCH` object, and write access to a separate operator role. An agent then cannot clear its own kill
switch. [`deploy/aws`](../../deploy/aws/README.md) has both policies.

Exclude `control/` and `state/` from the expiration rules of the bucket. Expiration of `control/KILLSWITCH` clears the
kill switch.

## Credentials

Core packages read no environment variables or `.env` files. Load the API keys from the secret store of the platform and
pass them to `NewRouter`. See [Router and profiles](router.md).

## Next steps

- [Observability](observability.md): spans, metrics and flushing.
- [Guards, budgets, and kill switches](guards-and-budgets.md): limits for unattended runs.
