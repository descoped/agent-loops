// Package gcpauth provides pure-Go (CGO_ENABLED=0) GCP Application Default
// Credentials (ADC) token TTL guards and automatic OAuth2 token rotation for
// Vertex AI providers backed by github.com/descoped/llm-client/go.
//
// llm-client takes a static snapshot access token in NewGCPADCCredential so
// its wire core remains free of cloud SDKs and background goroutines. On GCP
// Cloud Run Jobs and GCE, metadata-server tokens can arrive with short
// remaining TTLs (~5 minutes) and long-running loops outlive a single token.
// RefreshingProvider wraps an oauth2.TokenSource and rotates the underlying
// Vertex llmclient.Provider cleanly across calls while preserving shared
// ClientOptions (Limiter, RetryPolicy, Observer, TraceContext, TLS options).
package gcpauth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	llmclient "github.com/descoped/llm-client/go"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	// DefaultCloudPlatformScope is the OAuth2 scope required by Vertex AI.
	DefaultCloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"
	// DefaultRefreshLead triggers token refresh this duration before token expiry.
	DefaultRefreshLead = 3 * time.Minute
)

// ErrClosed is returned when a call is made after RefreshingProvider.Close.
var ErrClosed = errors.New("gcpauth provider closed")

var (
	_ llmclient.Provider = (*RefreshingProvider)(nil)
	_ llmclient.Chat     = (*refreshingChat)(nil)
)

// DefaultTokenSource returns a Google Application Default Credentials OAuth2
// token source scoped to scopes (or DefaultCloudPlatformScope when omitted).
func DefaultTokenSource(ctx context.Context, scopes ...string) (oauth2.TokenSource, error) {
	if len(scopes) == 0 {
		scopes = []string{DefaultCloudPlatformScope}
	}
	return google.DefaultTokenSource(ctx, scopes...)
}

// ValidateTokenTTL fetches a token from ts and verifies that it is non-empty,
// carries a non-zero Expiry, and remains valid for at least minRemaining.
// Useful as a pre-flight guard before starting a bounded non-refreshing run
// (for example, minRemaining >= Budget.MaxWallClock + 5*time.Minute).
func ValidateTokenTTL(ts oauth2.TokenSource, minRemaining time.Duration) error {
	return validateTokenTTLAt(ts, minRemaining, time.Now)
}

func validateTokenTTLAt(ts oauth2.TokenSource, minRemaining time.Duration, now func() time.Time) error {
	if ts == nil {
		return errors.New("gcpauth: token source must not be nil")
	}
	if minRemaining <= 0 {
		return errors.New("gcpauth: minRemaining must be positive")
	}
	tok, err := ts.Token()
	if err != nil {
		return fmt.Errorf("gcpauth: fetch token: %w", err)
	}
	if tok == nil || strings.TrimSpace(tok.AccessToken) == "" {
		return errors.New("gcpauth: token source returned empty access token")
	}
	if tok.Expiry.IsZero() {
		return errors.New("gcpauth: token expiry is unset; cannot verify remaining TTL")
	}
	remaining := tok.Expiry.Sub(now())
	if remaining < minRemaining {
		return fmt.Errorf("gcpauth: token remaining TTL %s is less than required %s", remaining.Round(time.Second), minRemaining)
	}
	return nil
}

// Config configures a RefreshingProvider for Vertex AI (ProviderKindGemini + gcp_adc).
type Config struct {
	// Profile must have Kind() == llmclient.ProviderKindGemini.
	Profile *llmclient.ProviderProfile
	// Project is the validated GCP project ID passed to NewGCPADCCredential.
	Project string
	// Location is the validated GCP region or "global" passed to NewGCPADCCredential.
	Location string
	// TokenSource supplies OAuth2 access tokens (e.g., from DefaultTokenSource).
	// Note: oauth2.TokenSource.Token() does not take a context; bound its
	// underlying HTTP transport timeout if metadata-server stalls must time out.
	TokenSource oauth2.TokenSource
	// ClientOptions are forwarded verbatim to every rotated llmclient.Provider
	// so shared Limiter, RetryPolicy, Observer, TraceContext, and TLS settings
	// persist across rotations. If ClientIdentity is set, keep it open until
	// RefreshingProvider.Close so subsequent rotations can rebuild the transport.
	ClientOptions llmclient.ClientOptions
	// RefreshLead rotates the underlying provider this duration before token
	// Expiry. Zero uses DefaultRefreshLead (3m); negative values are rejected.
	// Tokens with a zero Expiry are never scheduled for refresh (unlike
	// ValidateTokenTTL, which rejects unset expiry).
	RefreshLead time.Duration
	// Now overrides time.Now for deterministic expiry tests.
	Now func() time.Time
}

type providerLease struct {
	provider  llmclient.Provider
	expiry    time.Time
	tokenHash [sha256.Size]byte
	active    atomic.Int64
	retired   atomic.Bool
	closeOnce sync.Once
}

func (l *providerLease) closeProvider() {
	l.closeOnce.Do(func() {
		if l.provider != nil {
			_ = l.provider.Close()
		}
	})
}

func (l *providerLease) release() {
	if l.active.Add(-1) == 0 && l.retired.Load() {
		l.closeProvider()
	}
}

func (l *providerLease) retire() {
	l.retired.Store(true)
	if l.active.Load() == 0 {
		l.closeProvider()
	}
}

// RefreshingProvider implements llmclient.Provider for Vertex AI, rotating the
// underlying gcp_adc Provider whenever the OAuth2 access token approaches expiry.
// In-flight calls finish cleanly on their acquired lease before the retired
// provider is closed and its secret bytes are wiped.
type RefreshingProvider struct {
	llmclient.NoCalls

	profile       *llmclient.ProviderProfile
	project       string
	location      string
	tokenSource   oauth2.TokenSource
	clientOptions llmclient.ClientOptions
	refreshLead   time.Duration
	now           func() time.Time
	capabilities  llmclient.ChatCapabilitySet
	minOutTokens  uint32

	mu      sync.RWMutex
	current *providerLease
	closed  bool
}

// NewRefreshingVertexProvider validates cfg, fetches an initial OAuth2 token,
// and builds the initial Vertex llmclient.Provider so configuration or
// credential failures surface immediately at startup.
func NewRefreshingVertexProvider(cfg Config) (*RefreshingProvider, error) {
	if cfg.Profile == nil || cfg.Profile.Kind() != llmclient.ProviderKindGemini {
		return nil, errors.New("gcpauth: Profile must be non-nil with ProviderKindGemini")
	}
	if cfg.TokenSource == nil {
		return nil, errors.New("gcpauth: TokenSource must not be nil")
	}
	if cfg.RefreshLead < 0 {
		return nil, errors.New("gcpauth: RefreshLead must be non-negative")
	}
	lead := cfg.RefreshLead
	if lead == 0 {
		lead = DefaultRefreshLead
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	p := &RefreshingProvider{
		profile:       cfg.Profile,
		project:       strings.TrimSpace(cfg.Project),
		location:      strings.TrimSpace(cfg.Location),
		tokenSource:   cfg.TokenSource,
		clientOptions: cfg.ClientOptions,
		refreshLead:   lead,
		now:           nowFn,
	}

	lease, err := p.buildLease(nil)
	if err != nil {
		return nil, err
	}
	chat, ok := lease.provider.Chat()
	if !ok {
		lease.closeProvider()
		return nil, errors.New("gcpauth: underlying Vertex provider unexpectedly lacks Chat capability")
	}
	p.capabilities = chat.Capabilities()
	p.minOutTokens = chat.MinOutputTokens()
	p.current = lease
	return p, nil
}

// Name returns the configured provider profile ID.
func (p *RefreshingProvider) Name() string { return p.profile.ID() }

// Kind returns ProviderKindGemini.
func (p *RefreshingProvider) Kind() llmclient.ProviderKind { return llmclient.ProviderKindGemini }

// AuthMode returns AuthModeGCPADC.
func (p *RefreshingProvider) AuthMode() llmclient.ProviderAuthMode { return llmclient.AuthModeGCPADC }

// Chat returns a token-refreshing llmclient.Chat backed by this provider.
func (p *RefreshingProvider) Chat() (llmclient.Chat, bool) {
	return &refreshingChat{p: p}, true
}

// ListModels delegates to the active Vertex provider lease.
func (p *RefreshingProvider) ListModels(ctx context.Context) ([]llmclient.ModelInfo, error) {
	lease, err := p.acquireLease(ctx)
	if err != nil {
		return nil, err
	}
	defer lease.release()
	return lease.provider.ListModels(ctx)
}

// Close marks the provider closed and immediately closes the active underlying
// Vertex provider so its secret bytes are wiped (matching llmclient.Provider.Close
// semantics; unlike rotation, Close does not wait for in-flight calls to drain).
func (p *RefreshingProvider) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	cur := p.current
	p.current = nil
	p.mu.Unlock()

	if cur != nil {
		cur.retired.Store(true)
		cur.closeProvider()
	}
	return nil
}

// String returns a secret-free summary of the provider.
func (p *RefreshingProvider) String() string {
	if p == nil {
		return "<gcpauth.RefreshingProvider nil>"
	}
	return fmt.Sprintf("<gcpauth.RefreshingProvider id=%q kind=%s auth=%s project=%q location=%q>",
		p.profile.ID(), llmclient.ProviderKindGemini, llmclient.AuthModeGCPADC, p.project, p.location)
}

func (p *RefreshingProvider) GoString() string { return p.String() }
func (p *RefreshingProvider) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(p.String()))
}
func (p *RefreshingProvider) LogValue() slog.Value { return slog.StringValue(p.String()) }
func (p *RefreshingProvider) MarshalJSON() ([]byte, error) {
	return nil, errors.New("gcpauth.RefreshingProvider cannot be serialized to JSON")
}
func (p *RefreshingProvider) MarshalText() ([]byte, error) {
	return nil, errors.New("gcpauth.RefreshingProvider cannot be serialized to text")
}

func (p *RefreshingProvider) needsRefresh(lease *providerLease, now time.Time) bool {
	if lease == nil {
		return true
	}
	if lease.expiry.IsZero() {
		return false
	}
	return !now.Add(p.refreshLead).Before(lease.expiry)
}

func (p *RefreshingProvider) acquireLease(ctx context.Context) (*providerLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, llmclient.NewCancelledError()
	}
	now := p.now()

	p.mu.RLock()
	if p.closed {
		p.mu.RUnlock()
		return nil, ErrClosed
	}
	if cur := p.current; cur != nil && !p.needsRefresh(cur, now) {
		cur.active.Add(1)
		p.mu.RUnlock()
		return cur, nil
	}
	p.mu.RUnlock()

	// Single-flight refresh under write lock.
	p.mu.Lock()
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return nil, llmclient.NewCancelledError()
	}
	if p.closed {
		p.mu.Unlock()
		return nil, ErrClosed
	}
	now = p.now()
	if cur := p.current; cur != nil && !p.needsRefresh(cur, now) {
		cur.active.Add(1)
		p.mu.Unlock()
		return cur, nil
	}

	next, err := p.buildLease(p.current)
	if err != nil {
		p.mu.Unlock()
		return nil, err
	}
	if next == p.current {
		// TokenSource returned the same unexpired token; keep the active provider and transport.
		next.active.Add(1)
		p.mu.Unlock()
		return next, nil
	}

	old := p.current
	p.current = next
	next.active.Add(1)
	p.mu.Unlock()

	if old != nil {
		old.retire()
	}
	return next, nil
}

func (p *RefreshingProvider) buildLease(existing *providerLease) (*providerLease, error) {
	tok, err := p.tokenSource.Token()
	if err != nil {
		return nil, fmt.Errorf("gcpauth: fetch oauth2 token: %w", err)
	}
	if tok == nil || strings.TrimSpace(tok.AccessToken) == "" {
		return nil, errors.New("gcpauth: token source returned empty access token")
	}
	now := p.now()
	if !tok.Expiry.IsZero() && !now.Before(tok.Expiry) {
		return nil, errors.New("gcpauth: token source returned expired access token")
	}

	hash := sha256.Sum256([]byte(tok.AccessToken))
	if existing != nil && existing.tokenHash == hash {
		existing.expiry = tok.Expiry
		return existing, nil
	}

	accessToken := tok.AccessToken
	cred, err := llmclient.NewGCPADCCredential(p.project, p.location, &accessToken)
	if err != nil {
		return nil, fmt.Errorf("gcpauth: build gcp_adc credential: %w", err)
	}
	defer func() { _ = cred.Close() }()

	prov, err := llmclient.CreateProvider(p.profile, cred, p.clientOptions)
	if err != nil {
		return nil, fmt.Errorf("gcpauth: create Vertex provider: %w", err)
	}
	return &providerLease{
		provider:  prov,
		expiry:    tok.Expiry,
		tokenHash: hash,
	}, nil
}

type refreshingChat struct {
	p *RefreshingProvider
}

func (c *refreshingChat) Capabilities() llmclient.ChatCapabilitySet {
	return c.p.capabilities.Clone()
}

func (c *refreshingChat) MinOutputTokens() uint32 {
	return c.p.minOutTokens
}

func (c *refreshingChat) Dispatch(ctx context.Context, req llmclient.LlmRequest) (*llmclient.LlmResponse, error) {
	lease, err := c.p.acquireLease(ctx)
	if err != nil {
		return nil, err
	}
	defer lease.release()

	chat, ok := lease.provider.Chat()
	if !ok {
		return nil, errors.New("gcpauth: active Vertex provider lacks Chat capability")
	}
	return chat.Dispatch(ctx, req)
}

func (c *refreshingChat) DispatchStream(ctx context.Context, req llmclient.LlmRequest) (*llmclient.ChunkStream, error) {
	lease, err := c.p.acquireLease(ctx)
	if err != nil {
		return nil, err
	}
	chat, ok := lease.provider.Chat()
	if !ok {
		lease.release()
		return nil, errors.New("gcpauth: active Vertex provider lacks Chat capability")
	}
	inner, err := chat.DispatchStream(ctx, req)
	if err != nil {
		lease.release()
		return nil, err
	}
	// Hold the ref-counted lease until the stream is drained or closed so a
	// concurrent token rotation cannot close the retired provider mid-stream.
	return llmclient.NewChunkStream(ctx, func(yield func(llmclient.StreamingChunk, error) bool) {
		defer lease.release()
		defer func() { _ = inner.Close() }()
		for {
			chunk, ok, nextErr := inner.Next()
			if nextErr != nil {
				yield(nil, nextErr)
				return
			}
			if !ok {
				return
			}
			if !yield(chunk, nil) {
				return
			}
		}
	}), nil
}
