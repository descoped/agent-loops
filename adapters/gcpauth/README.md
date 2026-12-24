# `adapters/gcpauth`

Pure-Go (`CGO_ENABLED=0`) GCP Application Default Credentials (ADC) token TTL validation and automatic OAuth2 token rotation for Vertex AI (`ProviderKindGemini` + `gcp_adc`) on `github.com/descoped/llm-client/go`.

## Why this adapter exists

`descoped/llm-client` takes a static access token snapshot in `NewGCPADCCredential` so its wire core stays free of cloud SDKs and background goroutines. On GCP Cloud Run Jobs and GCE, the metadata server caches OAuth2 tokens until ~5 minutes before expiry, so a job can start with a short remaining TTL or run longer than a single 1-hour token.

## Usage

### 1. Pre-flight TTL check for short single-token runs

```go
ts, err := gcpauth.DefaultTokenSource(ctx)
if err != nil {
    return err
}
if err := gcpauth.ValidateTokenTTL(ts, budget.MaxWallClock.Std()+5*time.Minute); err != nil {
    return err
}
```

### 2. Automatic OAuth2 token rotation for long-running Vertex loops

```go
ts, err := gcpauth.DefaultTokenSource(ctx)
if err != nil {
    return err
}
vertexProv, err := gcpauth.NewRefreshingVertexProvider(gcpauth.Config{
    Profile:       vertexProfile, // ProviderKindGemini
    Project:       projectID,
    Location:      "europe-west1",
    TokenSource:   ts,
    ClientOptions: sharedOpts, // preserves Limiter, RetryPolicy, Observer, TraceContext
    RefreshLead:   3 * time.Minute,
})
if err != nil {
    return err
}
defer func() { _ = vertexProv.Close() }()

router, err := agentloops.NewRouterFromProviders(
    routerCfg,
    map[string]llmclient.Provider{vertexProfile.ID(): vertexProv},
    nil,
    "",
)
```

## Security & Lifecycle Guarantees

- **Minimal secret handling:** `RefreshingProvider` hands each OAuth2 access token to `llmclient.NewGCPADCCredential`, builds the underlying `GeminiProvider`, and immediately closes the temporary credential while retaining only a SHA-256 fingerprint for change detection (note that the underlying `oauth2.TokenSource` and Go string runtime may still hold token strings in memory).
- **Ref-counted graceful rotation:** Concurrent callers share a single-flight refresh; in-flight unary (`Dispatch`, `ListModels`) and streaming (`DispatchStream`) calls hold their lease until completion or stream close before the retired `GeminiProvider` is closed and its secret bytes are zeroed.
- **Immediate `Close()`:** Calling `RefreshingProvider.Close()` immediately closes the active underlying provider to wipe secret bytes (matching `llmclient.Provider.Close()` semantics rather than draining in-flight calls); call `Close()` after all callers have finished.
- **Redacted formatting:** `String()`, `GoString()`, `Format()`, and `LogValue()` emit only profile/project/location metadata; `MarshalJSON()` and `MarshalText()` always fail.
