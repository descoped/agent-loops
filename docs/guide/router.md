---
title: "Router and profiles"
description: "Configure provider profiles, model catalogs, role aliases, startup validation, and bounded failover."
order: 3
section: "Basics"
---

# Router and profiles

`Router` maps logical [roles](../glossary.md#role) to models and provider [profiles](../glossary.md#profile), validates
every role target at startup without a network request, and fails over to fallback models on retryable provider errors.

```mermaid
flowchart LR
    Role["Role: maker"] --> Alias["Alias: maker-primary"]
    Alias --> Model["Model: claude-sonnet-4-6"]
    Model --> Profile["Profile: anthropic"]
    Role -. "fallback on retryable error" .-> Alias2["Alias: maker-fallback"]
    Alias2 --> Model2["Model: claude-haiku-4-5"]
    Model2 --> Profile
```

## Quick example

A JSON configuration declares profiles, catalog entries and roles:

```json
{
  "profiles": [
    {"id": "anthropic", "kind": "anthropic"},
    {"id": "openai", "kind": "openai"}
  ],
  "profile_options": {
    "anthropic": {
      "unary_deadline": "60s",
      "awaiting_response": "30s",
      "stream_idle": "20s"
    }
  },
  "catalog": [
    {
      "provider": "anthropic",
      "id": "claude-sonnet-4-6",
      "aliases": ["maker-primary"],
      "context_window": 200000,
      "max_output": 8192,
      "capabilities": ["tool_use", "structured_outputs", "streaming"]
    },
    {
      "provider": "anthropic",
      "id": "claude-haiku-4-5",
      "aliases": ["maker-fallback"],
      "context_window": 200000,
      "max_output": 8192,
      "capabilities": ["tool_use", "structured_outputs", "streaming"]
    },
    {
      "provider": "openai",
      "id": "gpt-5.4",
      "aliases": ["checker-model"],
      "context_window": 128000,
      "max_output": 8192,
      "capabilities": ["tool_use", "structured_outputs", "streaming"]
    }
  ],
  "roles": {
    "maker": {
      "target": "maker-primary",
      "fallback": ["maker-fallback"],
      "max_tokens": 1024,
      "require_tool_use": true
    },
    "checker": {
      "target": "checker-model",
      "max_tokens": 1024,
      "require_tool_use": true
    }
  }
}
```

`NewRouter` builds the providers and returns a `*Router`:

```go
cfg, err := agentloops.ParseRouterConfig(rawJSON)
if err != nil {
    return err
}
anthropicCred, err := llmclient.NewAPIKeyCredential(os.Getenv("ANTHROPIC_API_KEY"))
if err != nil {
    return err
}
openaiCred, err := llmclient.NewAPIKeyCredential(os.Getenv("OPENAI_API_KEY"))
if err != nil {
    return err
}
creds := map[string]*llmclient.ProviderCredential{
    "anthropic": anthropicCred, // keyed by profile ID
    "openai":    openaiCred,
}
router, err := agentloops.NewRouter(cfg, creds, traceSink, runID)
if err != nil {
    return err
}
defer func() { _ = router.Close() }()
```

## Configuration schema

`RouterConfig` is defined in [config.go](../../config.go) and decoded strictly with `ParseRouterConfig` or
`DecodeRouterConfig`. Both reject unknown JSON fields and trailing data after the top-level object.

| JSON field | Go field | Required | Description |
| --- | --- | --- | --- |
| `profiles` | `Profiles` | Yes | Non-empty slice of `*llmclient.ProviderProfile`. Profile IDs must be unique and non-nil. |
| `profile_options` | `ProfileOptions` | No | Per-profile `ProfileClientConfig` keyed by profile ID. An unknown profile ID is an error. |
| `catalog` | `Catalog` | Yes | Non-empty slice of `llmclient.ModelSpec` entries: canonical model IDs, aliases, limits and capabilities. |
| `roles` | `Roles` | No | Map of role names to `RoleConfig` entries. |
| `require_distinct_checker` | `RequireDistinctChecker` | No | Defaults to `true` when omitted. The checker role must share no canonical model with authoring roles. |
| `maker_role` | `MakerRole` | No | Name of the primary Maker role. Defaults to `"maker"`. |
| `checker_role` | `CheckerRole` | No | Name of the Checker role. Defaults to `"checker"`. |
| `authoring_roles` | `AuthoringRoles` | No | Additional authoring role names (such as `"revision"`) whose models must differ from the checker's. Each must exist in `roles`. |
| (Go only) | `Observer` | No | `llmclient.LlmObserver` called next to the trace sink; see [Additional observer](#additional-observer). |
| (Go only) | `TraceContext` | No | Function that returns the W3C `traceparent` and `tracestate` headers of each LLM HTTP attempt. |

### Provider profiles

A profile accepts these JSON fields:

| JSON field | Description |
| --- | --- |
| `id` | Profile ID. The key for credentials and `profile_options`. |
| `kind` | Provider kind: `openai`, `openai_compatible`, `gemini`, `anthropic`, `openrouter` or `system_one`. |
| `base_url` | Base URL of the API. Required for `openai_compatible`. |
| `api_version`, `deployment` | Azure OpenAI settings for `openai_compatible`. Set both or neither. |
| `reasoning_field` | Message field in which an `openai_compatible` server takes reasoning text back. |
| `serves` | Canonical model IDs that the profile serves. Empty: every catalog model of the provider. |

The `provider` of a catalog entry matches the kind of the profile. `openai` and `openai_compatible` both use the
catalog provider `openai`. When two profiles have the same catalog provider, set `serves` so that each model has one
profile; an ambiguous model ID fails startup.

`system_one` profiles have no chat. A role cannot target them; use them with a
[`DecisionVerifier`](./maker-checker.md#decisionverifier).

### Profile timeout options

`ProfileClientConfig` sets three timeouts per profile. Durations are non-negative Go duration strings (`"30s"`,
`"2m"`). An omitted or zero value keeps the `llm-client` default of 600 seconds.

| JSON field | Go field | Applies to |
| --- | --- | --- |
| `unary_deadline` | `UnaryDeadline` | Total time of a non-streaming call, including retries and waits. |
| `awaiting_response` | `AwaitingResponse` | Time until a streaming attempt starts to respond. |
| `stream_idle` | `StreamIdle` | Maximum gap between streaming chunks. |

### Retry, limiter and TLS options

These `ProfileClientConfig` fields have no JSON form. Set them in Go after decoding the configuration:

| Go field | Description |
| --- | --- |
| `RetryPolicy` | `llmclient.RetryPolicy` for failed HTTP attempts. Default: `RateLimitRetry`, which retries only rate limits, at most 6 times. |
| `Limiter` | `llmclient.Limiter` that admits each HTTP attempt. Default: none. |
| `TrustAnchorsPEM` | PEM certificates of a private CA. They replace the system's trusted CAs for this profile. |
| `ClientIdentity` | Client certificate and private key for mutual TLS (mTLS). |

```go
caPEM, err := os.ReadFile("ca.pem")
if err != nil {
    return err
}
identity, err := llmclient.NewClientIdentity(clientCertPEM, clientKeyPEM)
if err != nil {
    return err
}
defer func() { _ = identity.Close() }()

anchors := string(caPEM)
cfg.ProfileOptions = map[string]agentloops.ProfileClientConfig{
    "internal": {TrustAnchorsPEM: &anchors, ClientIdentity: identity},
}
```

`NewRouter` reads `ClientIdentity` once. The caller closes it; the router keeps working. `NewRouter` returns an error
for invalid PEM text and for TLS options on a profile with an `http://` base URL.

### Role configuration

Each entry in `roles` is a `RoleConfig`:

| JSON field | Go field | Description |
| --- | --- | --- |
| `target` | `Target` | Required primary model ID or catalog alias. |
| `fallback` | `Fallback` | Optional ordered list of backup model IDs or aliases (each must be non-empty). |
| `max_tokens` | `MaxTokens` | Default output token limit of a turn in `RunLoop`. Used when the turn sets none. |
| `reasoning_effort` | `ReasoningEffort` | Default `llmclient.ReasoningEffort` of a turn in `RunLoop`. |
| `require_tool_use` | `RequireToolUse` | Requires the `tool_use` capability from the target and all fallbacks at startup. |
| `stream` | `Stream` | Streams the turns of this role in `RunLoop` and requires the `streaming` capability at startup. |

## Construct a router

[router.go](../../router.go) has two constructors:

- `NewRouter(cfg RouterConfig, creds map[string]*llmclient.ProviderCredential, sink TraceSink, runID string)` builds
  the providers with `llmclient.CreateProvider` and attaches an observer to each.
- `NewRouterFromProviders(cfg RouterConfig, providers map[string]llmclient.Provider, sink TraceSink, runID string)`
  uses existing providers, such as `llmclient.NewReplayProvider` for [cassette tests](./testing-and-cassettes.md). It
  runs the same startup validation, and the kind of each provider must match its profile.

`NewRouterFromProviders` attaches no observer, so its calls emit no `TraceLlmAttempt` or `TraceLlmCall` events. It
returns an error when `Observer`, `TraceContext` or `ProfileOptions` is set. Set these options when you construct the
providers.

### Credentials

`creds` maps each profile ID to an `llmclient.ProviderCredential`:

| Constructor | Authentication |
| --- | --- |
| `llmclient.NewAPIKeyCredential(key)` | API key |
| `llmclient.NewOAuthBearerCredential(token)` | OAuth bearer token |
| `llmclient.NewGCPADCCredential(project, location, accessToken)` | Google Cloud access token for Gemini on Vertex AI |

A missing credential is an error, except for `openai_compatible` (without Azure fields) and `system_one` profiles with
a loopback base URL. The router owns the credentials of its profiles after `NewRouter` succeeds, and `Close` wipes
them. When `NewRouter` returns an error, the caller still owns the credentials and must close them.

### Startup validation

Both constructors return an error unless all of these checks pass:

- **Unambiguous models:** each model ID in the catalog resolves to at most one profile.
- **Resolved targets:** each role `target` and `fallback` entry, by model ID or alias, resolves to one profile and one
  catalog entry, and the provider supports chat.
- **Reasoning and output limits:** the catalog entry supports the `reasoning_effort` of the role, and `max_tokens` does
  not exceed its `max_output`. An empty `supported_reasoning` or a zero `max_output` skips the check.
- **Capabilities:** the provider of each target has `tool_use` for `require_tool_use: true` and `streaming` for
  `stream: true`.
- **Distinct checker:** the checker role shares no canonical model with `maker_role` or a role in `authoring_roles`; see
  [Maker-checker verification](./maker-checker.md#enforcing-maker--checker-in-the-router).

Capability checks use the capabilities of the provider, not the `capabilities` of the catalog entry. To compare the
catalog with the models that a provider lists, see [Catalog reconciliation](#catalog-reconciliation).

## Reusable router

A long-running worker can use one router for many runs. Pass a `nil` sink and an empty run ID to `NewRouter`, and set
the trace sink on each run:

```go
router, err := agentloops.NewRouter(cfg, creds, nil, "") // once per process
if err != nil {
    return err
}
defer func() { _ = router.Close() }()

res := agentloops.RunLoop(ctx, agentloops.LoopConfig{ // once per task
    Router:       router,
    TurnSelector: agentloops.StaticTurn("maker", 1024),
    Budget:       budget,
    TraceSink:    sink,
}, agentloops.RunRequest{RunID: runID, Prompt: prompt})
```

`RunLoop` and `RunVerified` put the run ID, thread ID and trace sink in the context as a `SharedRun`. The router reads
them on each call, so concurrent runs keep separate traces. These values override the sink and run ID of the
constructor. For direct calls to the router, set them with `WithSharedRun`:

```go
ctx = agentloops.WithSharedRun(ctx, agentloops.SharedRun{RunID: runID, ThreadID: threadID, TraceSink: sink})
resp, kind, err := router.DispatchRole(ctx, "maker", llmReq, 0)
```

Do not wrap the context of a top-level `RunLoop` this way. `RunLoop` treats a context with a `SharedRun` as a nested
run: it starts no guard and does not close the trace sink.

## Direct resolution and dispatch

Most callers set `LoopConfig.Router` (see [Running a loop](./loops.md)). `Router` also has these methods:

| Method | Result |
| --- | --- |
| `Resolve(roleOrModel)` | `ResolvedRoute{CanonicalModel, ProfileID, ProviderKind, Spec, Provider, Chat}` of the primary target, model ID or alias. |
| `DispatchRole(ctx, role, req, turnIndex)` | Non-streaming call with failover. Returns the response and the provider kind. |
| `DispatchRoleStream(ctx, role, req, turnIndex, onChunk)` | Streaming call with failover before the first chunk. |
| `RoleConfig(role)`, `Roles()` | Configuration of one role, or a copy of all roles. |
| `CheckerRole()`, `DistinctCheckerEnabled()` | Effective checker role name and state of the distinct-checker rule. |
| `Profiles()`, `Catalog()` | Copies of the configured profiles and catalog. |
| `Provider(profileID)` | Provider of a profile, for inspection. Calls on it bypass failover. |

`DispatchRole` and `DispatchRoleStream` set only the model of the request. They do not apply the `max_tokens`,
`reasoning_effort` or `stream` settings of the role, and they check no budget or kill switch.

## Bounded failover and provider pinning

For a role with `fallback` targets, the router tries the target and then each fallback once, in order. Failover starts
after the retry policy of the profile has ended the call.

### Retryable and terminal errors

Failover runs only on an `*llmclient.LlmProviderError` of one of four kinds:

| Error kind | Cause |
| --- | --- |
| `ErrKindRateLimited` | Rate limit, exhausted account quota, or refusal by the `Limiter`. |
| `ErrKindTransient` | Temporary provider failure. |
| `ErrKindUpstreamTimeout` | Expired `unary_deadline`, `awaiting_response` or `stream_idle`. |
| `ErrKindHTTP` | Transport failure. |

All other kinds (`ErrKindCancelled`, `ErrKindConfiguration`, `ErrKindCapabilityUnsupported`, `ErrKindContextExceeded`,
`ErrKindFiltered`, `ErrKindStatus`, `ErrKindParse`, `ErrKindInternal`) and other Go errors return to the caller
immediately. When every candidate fails, the router returns the last error.

### Quota errors

A rate-limit error with `RateLimitReasonQuota` means that the credit or spending limit of the account is reached. The
router then skips the remaining fallbacks on the same profile for that call. Add a fallback on another profile to
continue after a quota error.

### Fallback trace event

Each switch emits a `TraceRouteFallback` event with `from_model`, `from_profile`, `to_model`, `to_profile` and
`error_kind`. When the provider error has them, the event also contains `rate_limit_reason`, `retry_after_seconds`,
`http_status` and `timeout_phase`.

### Pre-first-chunk streaming rule

A streaming call fails over only before the first chunk, so one response never combines the output of two models; see
[Streaming output](./streaming.md#pre-first-chunk-failover).

### Provider family pinning after turn 0

Thinking blocks and tool signatures are valid only for the provider family that produced them. A family is a
`ProviderKind`; for `openai_compatible` it is a single profile.

- Turn 0 can fail over to any family. The router removes `ProviderOptions` from the request when the family changes.
- After turn 0, `RunLoop` uses only targets in the family that answered turn 0.
- `DispatchRole` and `DispatchRoleStream` keep no conversation state. For `turnIndex > 0` they use only fallbacks in
  the family of the primary target, even if a fallback in another family answered turn 0.

## Observer telemetry and cleanup

`NewRouter` attaches an observer that writes two [trace sink](../glossary.md#trace-sink) events:

| Event | Emitted | `Details` |
| --- | --- | --- |
| `TraceLlmAttempt` | After each HTTP attempt | `call_id`, `operation`, `provider`, `attempt`, `http_status`, `duration_ms`, `queued_ms`, `safe_headers`, `retry` |
| `TraceLlmCall` | After each call | `call_id`, `operation`, `provider`, `outcome`, `duration_ms`, `attempts`, `ttft_ms`, `error_kind`, `timeout_phase` |

Both events set `Model` and `ProviderKind`. `TraceLlmCall` also sets `Usage` when the provider reports it.

The delivery depends on the sink:

- **Sink of the run** (`LoopConfig.TraceSink` or `SharedRun.TraceSink`): synchronous, with a timeout of 5 seconds.
- **Sink of the constructor**, used when the context has none: asynchronous, through a buffer of 256 events. When the
  buffer is full, the router drops new events and does not block the call.

`Router.TraceDropped()` returns the number of dropped events since the router was created. `RunResult.TraceDropped`
contains the same counter, so on a reusable router it includes earlier runs.

### Additional observer

`RouterConfig.Observer` adds a second `llmclient.LlmObserver`, such as the OpenTelemetry observer in
[adapters/otel](../../adapters/otel/README.md). It receives the same events as the trace sink, synchronously and with
the context of the caller. It must not block, and it must be safe for concurrent use. The router recovers a panic in
the observer and adds it to `TraceDropped()`.

`RouterConfig.TraceContext` propagates the current trace to the provider through the `traceparent` and `tracestate`
headers.

### Cleanup

Call `Router.Close()` once no run uses the router. It drains the event buffer, closes every provider, including those
passed to `NewRouterFromProviders`, and wipes the credentials of the configured profiles. Repeated calls return the
same result.

## Catalog reconciliation

Startup validation makes no network request, so it cannot detect a retired model. `health.ReconcileRouter` in
[health/reconcile.go](../../health/reconcile.go) calls `ListModels` on each provider and compares the result with the
catalog. It never runs implicitly and does not change the catalog.

```go
report := health.ReconcileRouter(ctx, router)
for _, p := range report.Profiles {
    if p.Blocking() {
        log.Printf("profile %s: %s %s, missing models: %v", p.ProfileID, p.Status, p.Reason, p.UnlistedReferenced)
    }
}
if !report.OK() {
    return errors.New("model catalog check failed")
}
```

Each `ProfileReport` has one status:

| `Status` | Meaning | Blocking |
| --- | --- | --- |
| `StatusReconciled` | The provider returned its model list. | Only if `UnlistedReferenced` is not empty |
| `StatusUnsupported` | The provider cannot list models, such as Gemini on Vertex AI or a `ReplayProvider`. | No |
| `StatusError` | The request failed, for example on an invalid credential or a timeout. | Yes |

A reconciled report contains these differences:

| Field | Content |
| --- | --- |
| `UnlistedReferenced` | Models used by a role target or fallback that the provider does not list. |
| `Unlisted` | All catalog models that the provider does not list. |
| `Uncataloged` | Listed models without a catalog entry. |
| `CapabilityMismatches` | Differences in `tool_use`, `structured_outputs`, `web_search` and `code_execution`, where the provider publishes them. |

`Report.OK()` returns `false` when a profile is blocking or the report has no profiles.
