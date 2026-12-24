---
title: "Claims and approval checkpoints"
description: "Prevent duplicate runs with compare-and-swap claims and validate approvals before side effects."
order: 9
section: "Safety & verification"
---

# Claims and approval checkpoints

Package `github.com/descoped/agent-loops/lifecycle` coordinates runs in host code, outside the model. A
[claim](../glossary.md#claim) prevents duplicate runs of the same work item. An
[approval checkpoint](../glossary.md#approval-checkpoint) binds a human approval to one artifact and one state version.
Both use a [`StateStore`](./stores.md).

| Control | Failure prevented | API |
| --- | --- | --- |
| Run claim | Duplicate cron jobs or webhook retries that run the same task twice. | `ClaimRun`, `CompleteRun`, `ReleaseRun`, `ErrClaimed`, `ErrCompleted` |
| Approval checkpoint | A side effect without approval, after expiry, or on a changed draft. | `ApprovalCheckpoint`, `HashArtifact`, `CheckResume` |

A run with an approval gate has these steps:

1. Call `ClaimRun` with the key of the work item before the first LLM call. Stop if it returns `ErrClaimed`.
2. Call `RunVerified` with `NeedsGate: true`. A run that passes all verifiers returns `StopNeedsApproval`.
3. Save the draft and an `ApprovalCheckpoint` to the `StateStore`.
4. Call `CompleteRun`, or `ReleaseRun` if the run is incomplete.
5. After the approval, reload the draft and call `CheckResume` before the side effect.

## Atomic run claims

`ClaimRun` ([lifecycle/claim.go](../../lifecycle/claim.go)) writes a lease to `"runs/" + key` in the `StateStore` with
compare-and-swap. One run at a time can hold the key.

```mermaid
stateDiagram-v2
    [*] --> Claimed: ClaimRun
    Claimed --> Completed: CompleteRun
    Claimed --> Released: ReleaseRun
    Claimed --> Expired: ttl elapsed
    Released --> Claimed: ClaimRun
    Expired --> Claimed: ClaimRun
    Completed --> Completed: ClaimRun returns ErrCompleted
```

```go
func handle(
    ctx context.Context, stateStore agentloops.StateStore, key, runID string,
) (res agentloops.RunResult, err error) {
    claim, err := lifecycle.ClaimRun(ctx, stateStore, key, runID, 20*time.Minute, nil)
    if errors.Is(err, lifecycle.ErrClaimed) { // also true for ErrCompleted
        return agentloops.RunResult{RunID: runID, StopReason: agentloops.StopShortCircuited, Err: err}, nil
    }
    if err != nil {
        return agentloops.RunResult{}, fmt.Errorf("claim run: %w", err)
    }
    defer func() {
        end := lifecycle.ReleaseRun
        if err == nil && res.StopReason == agentloops.StopCompleted {
            end = lifecycle.CompleteRun
        }
        err = errors.Join(err, end(ctx, stateStore, claim))
    }()

    res = run(ctx, runID) // RunLoop or RunVerified
    if res.StopReason != agentloops.StopCompleted {
        return res, res.Err
    }
    return res, saveResult(ctx, stateStore, res)
}
```

A gated run ends with `StopNeedsApproval`. Treat it as complete once the draft and the checkpoint are saved.

### Parameters and lease rules

`ClaimRun(ctx, store, key, runID, ttl, now)` requires a non-nil `store`, a non-blank `key` and `runID`, and a positive
`ttl`. `now` defaults to `time.Now` if it is `nil`. `key` must also satisfy the key rules of the
[state store](./stores.md). Use a new `runID` for each attempt.

| Record at `runs/<key>` | Result of `ClaimRun` |
| --- | --- |
| Absent | Creates the claim. |
| Released or expired | Replaces the claim with compare-and-swap. Returns `ErrClaimed` if another run replaces it first. |
| Held and not expired | `ErrClaimed` |
| Completed | `ErrCompleted` |

After an ambiguous store error, such as a lost response, `ClaimRun` loads the record. If the record is its own claim,
the call succeeds.

### End of a claim

| Function | Call it when | Effect |
| --- | --- | --- |
| `CompleteRun(ctx, store, claim)` | The results of the run are saved. | Every later `ClaimRun` with the key returns `ErrCompleted`. |
| `ReleaseRun(ctx, store, claim)` | The run is incomplete: interrupted, halted, over budget or failed. | The next `ClaimRun` with the key succeeds immediately. |

- Both functions also work after `ctx` is cancelled. They have their own timeout of 3 seconds.
- Both return an error that wraps `agentloops.ErrVersionConflict` if the claim expired and another run replaced it. The
  other run may have repeated the work.
- A completed key does not expire. To run it again, delete the document `runs/<key>` from the store or use a new key.

### ErrClaimed and ErrCompleted

`ErrCompleted` wraps `ErrClaimed`, so `errors.Is(err, lifecycle.ErrClaimed)` matches both. The two errors differ in
meaning:

- **`ErrCompleted`:** an earlier run finished the work. No retry is needed.
- **`ErrClaimed` alone:** another run holds the key. It may still be running, or its process was killed and the claim
  has not expired. The work may be incomplete, so do not report it as done.

To make a scheduler or queue retry the second case, test for `ErrCompleted` first and return an error for the rest.

### Claim TTL

A claim is not renewed during the run, so the TTL must cover the whole run. It also limits how long a
killed process blocks the key.

- **Too short:** the claim expires during the run, and a second run starts with the same key.
- **Too long:** after a killed process, the key stays blocked until the claim expires.

Set the TTL slightly above the maximum run duration. The maximum is `Budget.MaxWallClock` plus the time to flush the
trace (up to 5 seconds), save the results and end the claim (up to 3 seconds). If the platform enforces a timeout, use
the platform timeout as the maximum. For Lambda and Fargate values, see
[deploy/aws/README.md](../../deploy/aws/README.md).

## Approval checkpoints

With `NeedsGate: true`, `RunVerified` returns `StopNeedsApproval` instead of `StopCompleted` after all verifiers pass.
Save the artifact, then save a checkpoint:

```go
stateKey := "drafts/" + runID
ver, err := stateStore.Save(ctx, agentloops.Document{
    Key:     stateKey,
    Content: []byte(res.Artifact.Content),
})
if err != nil {
    return err
}

ts := time.Now().UTC()
cp := lifecycle.ApprovalCheckpoint{
    RunID:          runID,
    IdempotencyKey: key,
    ArtifactHash:   lifecycle.HashArtifact(res.Artifact),
    StateKey:       stateKey,
    StateVersion:   ver,
    CreatedAt:      ts,
    ExpiresAt:      ts.Add(24 * time.Hour),
}
raw, err := json.Marshal(cp)
if err != nil {
    return err
}
_, err = stateStore.Save(ctx, agentloops.Document{Key: "checkpoints/" + runID, Content: raw})
```

A `Save` with an empty `Version` fails if the key exists. The run ID in both keys gives every attempt its own documents.

### ApprovalCheckpoint fields

Defined in [lifecycle/checkpoint.go](../../lifecycle/checkpoint.go):

| Field | JSON key | Purpose |
| --- | --- | --- |
| `RunID` | `run_id` | ID of the run that produced the artifact. |
| `IdempotencyKey` | `idempotency_key` | Optional key of the work item, as passed to `ClaimRun`. |
| `ArtifactHash` | `artifact_hash` | Result of `HashArtifact(artifact)`. |
| `StateKey` | `state_key` | `StateStore` key of the saved draft. |
| `StateVersion` | `state_version` | Version that `Save` returned for `StateKey`. |
| `CreatedAt` | `created_at` | Creation time. |
| `ExpiresAt` | `expires_at` | Time from which the checkpoint can no longer be resumed. |
| `Metadata` | `metadata` | Optional string map for the host. |

`HashArtifact` returns the SHA-256 hex digest of the artifact's JSON encoding (`Format`, `Content`, `Citations` and
`Metadata`) and its `Media` blocks. The JSON encoding of an artifact excludes `Media`, so store images and documents
separately if the approver needs them.

## Resume validation with CheckResume

Send the artifact hash to the approver together with the draft, and return it with the approval. Before the side effect,
reload the draft and validate the checkpoint:

```go
doc, err := stateStore.Load(ctx, cp.StateKey)
if err != nil {
    return err
}
if err := lifecycle.CheckResume(time.Now(), cp, doc.Version, approvedArtifactHash); err != nil {
    return err
}
```

`CheckResume(now, cp, currentStateVersion, approvedArtifactHash)` evaluates these checks in order:

| Check | Condition | Error |
| --- | --- | --- |
| Required fields | `ArtifactHash`, `StateVersion` or `ExpiresAt` is missing | Validation error |
| Expiry | `now` is not before `cp.ExpiresAt` | `ErrCheckpointExpired` |
| State drift | `currentStateVersion != cp.StateVersion` | `ErrCheckpointDrift` |
| Artifact integrity | `approvedArtifactHash != cp.ArtifactHash` | `ErrArtifactMismatch` |

On any error, do not execute the side effect. Run the task again or request a new approval.

`CheckResume` compares values and stores nothing, so a second resume of the same checkpoint also passes. To execute the
side effect once, claim a separate key first, such as `"apply/" + cp.RunID`, and call `CompleteRun` after the side
effect.

## Lifecycle stop reasons

| `StopReason` | `ExitCode()` | Use |
| --- | --- | --- |
| `StopShortCircuited` | `0` | Set by the host if `ClaimRun` returns `ErrClaimed` or `ErrCompleted`. `RunLoop` and `RunVerified` never return it. |
| `StopNeedsApproval` | `2` | Returned by `RunVerified` with `NeedsGate: true`. |

`RunResult.Artifact` is valid only if `StopReason` is `StopCompleted` or `StopNeedsApproval`. For all stop reasons, see
[Running a loop](./loops.md#stop-reasons-and-exit-codes).

## Next steps

- Choose a backend in [State stores and traces](./stores.md).
- Test claims and checkpoints with the in-memory stores in [Testing and cassettes](./testing-and-cassettes.md).
