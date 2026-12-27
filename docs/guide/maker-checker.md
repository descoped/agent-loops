---
title: "Maker-checker verification"
description: "Verify Maker artifacts with deterministic and LLM verifiers, fresh revisions, and approval gates."
order: 8
section: "Safety & verification"
---

# Maker-checker verification

`RunVerified` runs a Maker loop, passes its [artifact](../glossary.md#artifact) to independent
[verifiers](../glossary.md#verifier), and starts a bounded [revision](../glossary.md#revision) when a verifier rejects
it.
The verifiers do not receive the conversation of the Maker, so its reasoning cannot influence the review. All passes
share one [budget](../glossary.md#budget), [kill switch](../glossary.md#kill-switch) and
[trace sink](../glossary.md#trace-sink).

## Execution flow

```mermaid
flowchart TD
    Start["RunVerified(ctx, cfg, req)"] --> Maker["RunLoop: Maker or Revision"]
    Maker -->|"StopReason != completed"| ExitMaker["Return Maker StopReason"]
    Maker -->|"completed"| Verify["Run all cfg.Verifiers in order"]
    Verify -->|"Verifier returns error"| Classify["Map error to StopReason"]
    Classify --> ExitErr["Return error StopReason"]
    Verify -->|"All verdicts passed"| Gate{"cfg.NeedsGate?"}
    Gate -->|"true"| Approve["StopNeedsApproval (exit 2)"]
    Gate -->|"false"| Done["StopCompleted (exit 0)"]
    Verify -->|"Any verdict failed"| RevCheck{"rev >= Budget.MaxRevisions?"}
    RevCheck -->|"yes"| FailVer["StopVerificationFailed (exit 5)"]
    RevCheck -->|"no"| NextRev["Clear history + append failed verdicts as Untrusted"]
    NextRev --> Maker
```

`RunVerified` returns `StopError` before the first turn when:

- `req.RunID` is blank
- `cfg.Verifiers` is empty or contains a `nil` entry
- `cfg.Maker.Budget` is invalid (a negative limit, or a `CheckerReserve` that is not less than the total)

The Maker loop then applies the startup requirements of `RunLoop`; see [Running a loop](./loops.md).

## Configuration

`VerifiedConfig` is defined in [maker_checker.go](../../maker_checker.go):

```go
type VerifiedConfig struct {
    Maker     LoopConfig
    Verifiers []Verifier
    Facts     FactReader
    Revision  TurnSelector
    NeedsGate bool
}
```

| Field | Purpose |
| --- | --- |
| `Maker` | `LoopConfig` of the first Maker pass and the revisions. Its budget, kill switch and trace sink apply to the whole run. |
| `Verifiers` | `Verifier` implementations, run in order after each completed Maker pass. |
| `Facts` | Optional `FactReader` passed to every verifier. |
| `Revision` | Optional `TurnSelector` that replaces `Maker.TurnSelector` in revisions. |
| `NeedsGate` | When `true`, returns `StopNeedsApproval` instead of `StopCompleted` after all verifiers pass. |

`RunVerified` runs every verifier in each round, also after a failed verdict, so a revision receives all issues at once.
To skip an LLM checker after a deterministic verifier has failed, combine them in a [`Chain`](#chain) with
`WithStopOnFailure(true)`.

## Shared budget and CheckerReserve

Maker, revisions and nested LLM verifiers draw on one `BudgetTracker` and stop on one guard. `Budget.CheckerReserve`
withholds turns and tokens from the Maker so that the checker can still run; see
[Guards, budgets, and kill switches](./guards-and-budgets.md#checker-reserve-and-shared-runs).

An LLM `Checker` normally needs at least two turns per round: one or more working turns and the finalize turn that
returns the verdict. A `DecisionVerifier` needs one turn. Deterministic verifiers need none.

## Fresh-conversation revisions

Each revision starts a new conversation, without the message history and thinking blocks of the previous pass.
`cfg.Revision` can therefore select another model or provider family.

When one or more verifiers return `Passed: false` and `rev < Budget.MaxRevisions`:

1. `RunVerified` increments `Usage.Revisions`.
2. If `cfg.Revision` is non-nil, it replaces `Maker.TurnSelector` for the revision pass.
3. It clears `Messages`, `MessagesProviderKind`, and `MessagesProfileID` of the request.
4. It keeps the original `req.Prompt` and appends the failed verdicts of the last round as JSON in an
   [untrusted context](../glossary.md#untrusted-context) block with source `"verification-issues/revision-<rev>"`.

The revision does not receive the rejected artifact. Put instructions and the task in `req.Prompt`, because
`req.Messages` does not reach a revision. Side effects of tools, such as edited files, remain.

## Verifier contract and error handling

Every verifier implements `agentloops.Verifier`:

```go
type Verifier interface {
    Name() string
    Verify(ctx context.Context, artifact Artifact, facts FactReader) (Verdict, error)
}
```

A `Verdict` carries `Passed`, `Verifier`, `Summary`, and optional `Issues` (`Severity`, `Code`, `Message`,
`EvidenceRef`). Return `Passed: false` for a defect in the artifact and an error when the verification itself fails.

On an error, `RunVerified` emits `verify_end` with `"error": true` and stops. It runs no further verifier and no
revision:

| Verifier error | `RunResult.StopReason` | `RunResult.Unverified` | Exit code |
| --- | --- | --- | --- |
| `ErrCheckerBudgetExhausted` | `StopVerificationFailed` | `true` | `5` |
| Any other verifier error | `StopError` | `false` | `1` |

`Unverified: true` means that the Maker completed but no verdict was reached within the budget. Guard and cancellation
errors (`ErrKilled`, `ErrWallClock`, and outer context cancellation) map through the shared guard
to `StopKillSwitched`, `StopTimeout`, and `StopInterrupted`; see
[Guards, budgets, and kill switches](./guards-and-budgets.md) and
[Running a loop](./loops.md#stop-reasons-and-exit-codes).

When a verifier still returns `Passed: false` after the last allowed revision, `RunVerified` returns
`StopVerificationFailed` with `Unverified: false` and the `Verdicts` of the last round. `RunResult.Artifact` is valid
only with `StopCompleted` or `StopNeedsApproval`.

### Custom verifier

A verifier in ordinary Go code checks rules that need no LLM:

```go
type maxLength struct{ limit int }

func (maxLength) Name() string { return "max-length" }

func (v maxLength) Verify(
    _ context.Context, artifact agentloops.Artifact, _ agentloops.FactReader,
) (agentloops.Verdict, error) {
    if n := utf8.RuneCountInString(artifact.Content); n > v.limit {
        return agentloops.Verdict{
            Summary: "artifact is too long",
            Issues: []agentloops.Issue{{
                Severity: "error",
                Code:     "too_long",
                Message:  fmt.Sprintf("%d characters, maximum is %d", n, v.limit),
            }},
        }, nil
    }
    return agentloops.Verdict{Passed: true, Summary: "length is within the limit"}, nil
}
```

`RunVerified` sets an empty `Verdict.Verifier` to `Name()`. The model reads the issues in the next revision, so state in
`Message` what must change.

## Built-in verifiers

Package `github.com/descoped/agent-loops/verify` provides these verifiers:

| Verifier | LLM usage | Checks |
| --- | --- | --- |
| [`FactVerifier`](#factverifier) | None | Citations exist in the fact store |
| [`CitationPolicyVerifier`](#citationpolicyverifier) | None | Cited URLs match a domain and scheme policy |
| [`Checker`](#checker) | Conversation with read-only tools | Artifact against your instructions, facts and files |
| [`DecisionVerifier`](#decisionverifier) | One decision call | Typed questions with pass thresholds |
| [`Chain`](#chain) | That of its members | Several verifiers as one |

### FactVerifier

`FactVerifier` ([verify/facts.go](../../verify/facts.go)) checks that every citation ID in `Artifact.Citations` exists
in the `FactReader`.

```go
fv := verify.NewFactVerifier(
    verify.WithFactVerifierName("facts"),
    verify.WithRequireCitations(true),
)
```

- Returns an error if `facts` is `nil`.
- Reports `missing_citations` when `WithRequireCitations(true)` is set and `Artifact.Citations` is empty.
- Reports `invalid_citation` for blank citation entries.
- Reports `unknown_citation`, with the ID in `EvidenceRef`, for each ID that is not in the store.

It does not compare the text of the artifact with the content of the facts. Use a `Checker` or `DecisionVerifier` for
that.

### CitationPolicyVerifier

`CitationPolicyVerifier` ([verify/citations.go](../../verify/citations.go)) checks the URLs in `Artifact.Citations`
against a policy. It resolves a citation that is not a URL as a fact ID and checks the `Source` of the fact when that is
a URL.

```go
cv := verify.NewCitationPolicyVerifier(verify.CitationPolicy{
    AllowedDomains: []string{"go.dev", "example.com"},
    MinCitations:   1,
    RequireHTTPS:   true,
})
```

| `CitationPolicy` field | Rule |
| --- | --- |
| `Name` | Verifier name. Default: `"citations"`. |
| `AllowedDomains` | If not empty, the host must be one of these domains or a subdomain. |
| `BlockedDomains` | The host must not be one of these domains or a subdomain. Applied before `AllowedDomains`. |
| `MinCitations` | Minimum number of citations that are URLs or known facts. |
| `RequireHTTPS` | Rejects `http` URLs. Other schemes are always rejected. |

Issue codes: `invalid_citation`, `unknown_citation`, `missing_fact_reader`, `insufficient_citations`,
`invalid_citation_url`, `insecure_citation_scheme`, `disallowed_citation_scheme`, `blocked_citation_domain` and
`disallowed_citation_domain`. The verifier does not request the URLs.

Provider tools such as web search return citations on the text blocks of the conversation instead of in
`Artifact.Citations`. `verify.ExtractCitations(res.Messages)` collects them after a run, and
`verify.VerifyCitations(citations, policy)` applies the same policy to them.

### Checker

`Checker` ([verify/checker.go](../../verify/checker.go)) runs an independent LLM conversation using read-only tools to
inspect the Maker's artifact and cited facts.

```go
checker, err := verify.NewChecker(verify.CheckerConfig{
    Name:         "checker",
    Router:       router,
    TurnSelector: agentloops.StaticTurn("checker", 512),
    Instructions: checkerInstructions,
    Tools:        roTools,
})
```

**Restrictions**

- `NewChecker` and `Verify` refuse a `nil` tool and any tool with `AccessWrite`, `AccessExec` or `AccessEgress`.
- The artifact and the cited facts reach the model as `Untrusted` context with the sources `"maker-artifact"` and
  `"cited-facts"`. Only `Instructions` reaches the system message.
- A tool result with `ToolOutput.Final` does not end the checker loop: the verdict always comes from the model.
- Inside `RunVerified`, checker turns cannot set `TurnTarget.ProviderOptions`.
- `StopMaxTurns` and `StopMaxTokens` of the checker loop become `ErrCheckerBudgetExhausted`.

**Defaults and verdict schema**

- Requires non-empty `Trusted` `Instructions` and exactly one of `Router` or `SingleProvider`.
- Defaults `Name` to `"checker"`; when `Router` is set and `TurnSelector` is `nil`, defaults to
  `StaticTurn(Router.CheckerRole(), 1024)`.
- The verdict follows the internal `submit_verdict` JSON schema: `passed`, `summary` and `issues`. Each issue has a
  `severity` (`"error"` or `"warning"`), `code`, `message` and optional `evidence_ref`. Unknown fields, trailing data
  or a missing `passed` field are an error.

**Budget**

Inside `RunVerified`, the shared budget, kill switch and trace sink of the run apply. `CheckerConfig.Budget` then sets
only `ToolTimeout` and `MaxToolOutputBytes` for the tools of the checker. Outside `RunVerified`, `CheckerConfig.Budget`,
`KillSwitch` and `TraceSink` apply in full.

### Visual checker

`Checker` sends the images and PDFs in `Artifact.Media` to the model, next to the artifact text. The Maker loop never
sets `Artifact.Media`, so attach the media in a wrapping verifier:

```go
type visualChecker struct {
    checker *verify.Checker
    render  func(context.Context, agentloops.Artifact) ([]llmclient.MediaBlock, error)
}

func (v visualChecker) Name() string { return v.checker.Name() }

func (v visualChecker) Verify(
    ctx context.Context, artifact agentloops.Artifact, facts agentloops.FactReader,
) (agentloops.Verdict, error) {
    media, err := v.render(ctx, artifact)
    if err != nil {
        return agentloops.Verdict{}, err
    }
    artifact.Media = media
    return v.checker.Verify(ctx, artifact, facts)
}
```

A media block is an `llmclient.ImageBlock` or `llmclient.DocumentBlock`, with base64 data or a URL. The media limits of
the shared budget apply: at most `MaxMediaBlocksPerTurn` blocks per check, and every round counts towards
`MaxTotalMediaBytes`. Exceeding a limit is a verifier error and stops the run with `StopError`. The media in this
example does not become part of `RunResult.Artifact`.

### DecisionVerifier

`DecisionVerifier` ([verify/decision.go](../../verify/decision.go)) sends the artifact and its cited facts with a list
of typed questions in one decision call. Go code compares the answers with your thresholds. The provider must support
decisions: `openai`, `openrouter` or `system_one`.

```go
dv, err := verify.NewDecisionVerifier(verify.DecisionVerifierConfig{
    Router:   router, // enforces a model other than the Maker's
    Provider: provider,
    Model:    "gpt-5.4",
    Rules: []verify.DecisionRule{
        {
            Question: llmclient.YesNoQuestion{
                ID: "grounded", Instructions: "Do the cited facts support every claim?",
            },
            ExpectYes:      true,
            MinProbability: 0.8,
        },
        {
            Question: llmclient.ScoreQuestion{
                ID: "clarity", Instructions: "Rate the clarity.",
                Levels: []string{"poor", "acceptable", "good"},
            },
            MinScore:       1,
            FailureMessage: "Rewrite the summary in short, clear sentences.",
        },
    },
})
```

| Question | A rule passes when |
| --- | --- |
| `YesNoQuestion` | The probability of the expected answer (`ExpectYes`) is at least `MinProbability`. With `MinProbability: 0`, it must exceed 0.5. |
| `ChoiceQuestion` | The chosen option is in `AllowedChoices`, which is required. |
| `ScoreQuestion` | The score is at least `MinScore`. The scale runs from 0 to `len(Levels)-1`, and `MinScore` must be positive. |

- `MinConfidence` adds a minimum for the confidence of the answer. An answer without a confidence value then fails.
- A missing or refused answer fails its rule. The constructor rejects question types that the provider does not support.
- Set exactly one of `Provider` and `Decider`. `Model` is required and goes to the provider unchanged, so use a model
  ID, not a catalog alias.
- With `Router` set and the distinct-checker rule enabled, the constructor refuses a model that any role except the
  checker role uses. Without `Router`, use a different model yourself.
- The call counts as one turn and its tokens count towards the shared budget. It has no router failover; a provider
  error stops the run with `StopError`.
- `IncludeMedia: true` sends the images in `Artifact.Media`. The constructor returns an error if the provider does not
  support images, as with `system_one`. A PDF is a verifier error. These images do not count towards the media limits.

### Chain

`Chain` ([verify/chain.go](../../verify/chain.go)) composes multiple verifiers into one `Verifier`:

```go
chain, err := verify.NewChain(
    []agentloops.Verifier{fv, checker},
    verify.WithChainName("digest-checks"),
    verify.WithStopOnFailure(true),
)
```

- Default name is `"chain"`.
- Runs verifiers in order and merges their issues and summaries into one verdict.
- Every verifier must pass; a later passing verdict never overrides an earlier failure.
- An error stops the chain and is returned.
- With `WithStopOnFailure(true)`, skips subsequent verifiers after the first `Passed: false` verdict. Put deterministic
  verifiers first to save the tokens of the LLM checker.

## Enforcing Maker != Checker in the router

By default, `RouterConfig.RequireDistinctChecker` is `true` (see [Router and profiles](./router.md)). At startup,
`Router` collects every canonical model referenced by `MakerRole` (default `"maker"`) and `AuthoringRoles` (such as
`"revision"`), and rejects the configuration if `CheckerRole` (default `"checker"`) shares any canonical model with
them. Fallback targets count too. Inside `RunVerified`, the `TurnSelector` of a `Checker` must then also
select `Router.CheckerRole()`; another role or model ID stops the run with `StopError`.

The comparison uses canonical model IDs. The same model under a second ID, for example through OpenRouter, counts as a
different model.

When using `SingleProvider` without `Router`, enforcing distinct models between Maker and Checker is the caller's
responsibility.

## Next steps

- Persist verified outputs behind human or external review with
  [Claims and approval checkpoints](./claims-and-checkpoints.md).
- Run out-of-process or sandboxed verifiers with [Plugins: stdio, MCP, and WASM](./plugins.md).
