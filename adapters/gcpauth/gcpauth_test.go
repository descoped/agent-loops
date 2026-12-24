package gcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	llmclient "github.com/descoped/llm-client/go"
	"golang.org/x/oauth2"
)

type stubTokenSource struct {
	mu     sync.Mutex
	tokens []*oauth2.Token
	err    error
	calls  int
}

func (s *stubTokenSource) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	if len(s.tokens) == 0 {
		return nil, errors.New("no token configured")
	}
	tok := s.tokens[0]
	if len(s.tokens) > 1 {
		s.tokens = s.tokens[1:]
	}
	return tok, nil
}

func (s *stubTokenSource) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type countingObserver struct {
	attempts atomic.Int32
	calls    atomic.Int32
}

func (o *countingObserver) OnAttemptEnd(_ context.Context, _ llmclient.AttemptEndEvent) {
	o.attempts.Add(1)
}

func (o *countingObserver) OnCallEnd(_ context.Context, _ llmclient.CallEndEvent) {
	o.calls.Add(1)
}

func newLoopbackVertexServer(t *testing.T, onRequest func(r *http.Request)) (*httptest.Server, *llmclient.ProviderProfile) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onRequest != nil {
			onRequest(r)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.RawQuery, "alt=sse") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"stream-ok\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2}}\n\n"))
			return
		}
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`))
	}))
	t.Cleanup(srv.Close)

	base := srv.URL
	profile, err := llmclient.NewProviderProfile(llmclient.ProviderProfileParams{
		ID:      "vertex-test",
		Kind:    llmclient.ProviderKindGemini,
		BaseURL: &base,
	})
	if err != nil {
		t.Fatalf("NewProviderProfile: %v", err)
	}
	return srv, profile
}

func TestValidateTokenTTL(t *testing.T) {
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	if err := validateTokenTTLAt(nil, 5*time.Minute, now); err == nil {
		t.Fatal("expected error for nil token source")
	}
	if err := validateTokenTTLAt(&stubTokenSource{}, 0, now); err == nil {
		t.Fatal("expected error for non-positive minRemaining")
	}

	// Token with zero Expiry fails closed.
	zeroExp := &stubTokenSource{tokens: []*oauth2.Token{{AccessToken: "secret-tok-1"}}}
	if err := validateTokenTTLAt(zeroExp, 5*time.Minute, now); err == nil {
		t.Fatal("expected error for unset token expiry")
	}

	// Short remaining TTL fails closed without leaking the token.
	short := &stubTokenSource{tokens: []*oauth2.Token{{
		AccessToken: "super-secret-short-token",
		Expiry:      base.Add(4 * time.Minute),
	}}}
	err := validateTokenTTLAt(short, 10*time.Minute, now)
	if err == nil {
		t.Fatal("expected error for insufficient TTL")
	}
	if strings.Contains(err.Error(), "super-secret-short-token") {
		t.Fatalf("error leaked access token: %v", err)
	}

	// Sufficient remaining TTL passes.
	okSrc := &stubTokenSource{tokens: []*oauth2.Token{{
		AccessToken: "valid-token",
		Expiry:      base.Add(45 * time.Minute),
	}}}
	if err := validateTokenTTLAt(okSrc, 10*time.Minute, now); err != nil {
		t.Fatalf("expected valid token TTL to pass, got %v", err)
	}
}

func TestRefreshingProviderRotatesAndPreservesOptions(t *testing.T) {
	var authHeaders []string
	var authMu sync.Mutex
	_, profile := newLoopbackVertexServer(t, func(r *http.Request) {
		authMu.Lock()
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		authMu.Unlock()
	})

	var nowMu sync.Mutex
	currentTime := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return currentTime
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		currentTime = currentTime.Add(d)
		nowMu.Unlock()
	}

	ts := &stubTokenSource{tokens: []*oauth2.Token{
		{AccessToken: "tok-alpha", Expiry: currentTime.Add(10 * time.Minute)},
		{AccessToken: "tok-beta", Expiry: currentTime.Add(70 * time.Minute)},
	}}
	obs := &countingObserver{}

	prov, err := NewRefreshingVertexProvider(Config{
		Profile:     profile,
		Project:     "demo-project",
		Location:    "europe-west1",
		TokenSource: ts,
		ClientOptions: llmclient.ClientOptions{
			Observer: obs,
		},
		RefreshLead: 3 * time.Minute,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("NewRefreshingVertexProvider: %v", err)
	}
	defer func() { _ = prov.Close() }()

	if prov.Name() != "vertex-test" || prov.Kind() != llmclient.ProviderKindGemini || prov.AuthMode() != llmclient.AuthModeGCPADC {
		t.Fatalf("unexpected provider identity: name=%q kind=%q auth=%q", prov.Name(), prov.Kind(), prov.AuthMode())
	}
	if _, ok := prov.Embedder(); ok {
		t.Fatal("Vertex provider should not advertise Embedder")
	}
	if _, ok := prov.Decider(); ok {
		t.Fatal("Vertex provider should not advertise Decider")
	}

	chat, ok := prov.Chat()
	if !ok {
		t.Fatal("expected Chat capability")
	}
	req := llmclient.LlmRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 16,
		Messages:  []llmclient.Message{{Role: llmclient.RoleUser, Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "hi"}}}},
	}

	// Call 1 (t=0, 10m left > 3m lead): uses tok-alpha.
	if _, err := chat.Dispatch(context.Background(), req); err != nil {
		t.Fatalf("Dispatch 1: %v", err)
	}
	// Call 2 (t=5m, 5m left > 3m lead): reuses tok-alpha without extra Token() call.
	advance(5 * time.Minute)
	if _, err := chat.Dispatch(context.Background(), req); err != nil {
		t.Fatalf("Dispatch 2: %v", err)
	}
	if ts.callCount() != 1 {
		t.Fatalf("expected 1 Token() call before refresh lead, got %d", ts.callCount())
	}

	// Call 3 (t=7m, 3m left <= 3m lead): rotates to tok-beta.
	advance(2 * time.Minute)
	if _, err := chat.Dispatch(context.Background(), req); err != nil {
		t.Fatalf("Dispatch 3: %v", err)
	}
	if ts.callCount() != 2 {
		t.Fatalf("expected 2 Token() calls after rotation, got %d", ts.callCount())
	}

	// Call 4 (streaming): also uses tok-beta and works cleanly.
	stream, err := chat.DispatchStream(context.Background(), req)
	if err != nil {
		t.Fatalf("DispatchStream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	chunks := 0
	for {
		_, ok, err := stream.Next()
		if err != nil {
			t.Fatalf("stream.Next: %v", err)
		}
		if !ok {
			break
		}
		chunks++
	}
	if chunks == 0 {
		t.Fatal("expected at least one stream chunk")
	}

	authMu.Lock()
	gotHeaders := append([]string(nil), authHeaders...)
	authMu.Unlock()
	wantHeaders := []string{"Bearer tok-alpha", "Bearer tok-alpha", "Bearer tok-beta", "Bearer tok-beta"}
	if len(gotHeaders) != len(wantHeaders) {
		t.Fatalf("headers = %v, want %v", gotHeaders, wantHeaders)
	}
	for i := range wantHeaders {
		if gotHeaders[i] != wantHeaders[i] {
			t.Fatalf("header[%d] = %q, want %q", i, gotHeaders[i], wantHeaders[i])
		}
	}
	if obs.attempts.Load() != 4 || obs.calls.Load() != 4 {
		t.Fatalf("observer counts: attempts=%d calls=%d, want 4 and 4", obs.attempts.Load(), obs.calls.Load())
	}
}

func TestRefreshingProviderConcurrentRotationAndInFlightDrain(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once

	_, profile := newLoopbackVertexServer(t, func(r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer tok-1" {
			firstOnce.Do(func() { close(firstStarted) })
			<-releaseFirst
		}
	})

	var nowMu sync.Mutex
	currentTime := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return currentTime
	}

	ts := &stubTokenSource{tokens: []*oauth2.Token{
		{AccessToken: "tok-1", Expiry: currentTime.Add(5 * time.Minute)},
		{AccessToken: "tok-2", Expiry: currentTime.Add(65 * time.Minute)},
	}}
	prov, err := NewRefreshingVertexProvider(Config{
		Profile:     profile,
		Project:     "demo-project",
		Location:    "global",
		TokenSource: ts,
		RefreshLead: 2 * time.Minute,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("NewRefreshingVertexProvider: %v", err)
	}
	defer func() { _ = prov.Close() }()

	chat, _ := prov.Chat()
	req := llmclient.LlmRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 16,
		Messages:  []llmclient.Message{{Role: llmclient.RoleUser, Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "hi"}}}},
	}

	// Start an in-flight call on tok-1.
	firstErr := make(chan error, 1)
	go func() {
		_, err := chat.Dispatch(context.Background(), req)
		firstErr <- err
	}()
	<-firstStarted

	// Advance clock past refresh lead and fire 8 concurrent callers.
	nowMu.Lock()
	currentTime = currentTime.Add(4 * time.Minute)
	nowMu.Unlock()

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := chat.Dispatch(context.Background(), req); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Dispatch failed: %v", err)
	}
	if ts.callCount() != 2 {
		t.Fatalf("expected single-flight rotation (2 Token() calls), got %d", ts.callCount())
	}

	// Release the in-flight tok-1 call and verify it completes cleanly before lease cleanup.
	close(releaseFirst)
	if err := <-firstErr; err != nil {
		t.Fatalf("in-flight tok-1 Dispatch failed during rotation: %v", err)
	}
}

func TestRefreshingProviderSecretSafetyAndClose(t *testing.T) {
	_, profile := newLoopbackVertexServer(t, nil)
	ts := &stubTokenSource{tokens: []*oauth2.Token{{
		AccessToken: "ya29.super-secret-never-log",
		Expiry:      time.Now().Add(time.Hour),
	}}}
	prov, err := NewRefreshingVertexProvider(Config{
		Profile:     profile,
		Project:     "demo-project",
		Location:    "europe-west1",
		TokenSource: ts,
	})
	if err != nil {
		t.Fatalf("NewRefreshingVertexProvider: %v", err)
	}

	for _, s := range []string{prov.String(), prov.GoString(), fmt.Sprintf("%+v", prov), prov.LogValue().String()} {
		if strings.Contains(s, "ya29.super-secret-never-log") {
			t.Fatalf("formatted provider leaked access token: %q", s)
		}
	}
	if _, err := json.Marshal(prov); err == nil {
		t.Fatal("expected MarshalJSON to fail")
	}
	if _, err := prov.MarshalText(); err == nil {
		t.Fatal("expected MarshalText to fail")
	}

	if err := prov.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := prov.Close(); err != nil {
		t.Fatalf("second Close should be idempotent, got %v", err)
	}

	chat, _ := prov.Chat()
	_, err = chat.Dispatch(context.Background(), llmclient.LlmRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 16,
		Messages:  []llmclient.Message{{Role: llmclient.RoleUser, Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "hi"}}}},
	})
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("Dispatch after Close = %v, want ErrClosed", err)
	}
}

func TestRefreshingProviderRejectsExpiredTokenAndBadConfig(t *testing.T) {
	_, profile := newLoopbackVertexServer(t, nil)
	now := func() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC) }

	// Non-Gemini profile fails closed.
	anthProfile, _ := llmclient.NewProviderProfile(llmclient.ProviderProfileParams{
		ID:   "anth",
		Kind: llmclient.ProviderKindAnthropic,
	})
	if _, err := NewRefreshingVertexProvider(Config{
		Profile:     anthProfile,
		Project:     "demo-project",
		Location:    "global",
		TokenSource: &stubTokenSource{tokens: []*oauth2.Token{{AccessToken: "tok", Expiry: now().Add(time.Hour)}}},
	}); err == nil {
		t.Fatal("expected error for non-Gemini profile")
	}

	// Already-expired token fails closed.
	if _, err := NewRefreshingVertexProvider(Config{
		Profile:     profile,
		Project:     "demo-project",
		Location:    "global",
		TokenSource: &stubTokenSource{tokens: []*oauth2.Token{{AccessToken: "tok", Expiry: now().Add(-time.Second)}}},
		Now:         now,
	}); err == nil {
		t.Fatal("expected error for expired token")
	}

	// Negative RefreshLead fails closed.
	if _, err := NewRefreshingVertexProvider(Config{
		Profile:     profile,
		Project:     "demo-project",
		Location:    "global",
		TokenSource: &stubTokenSource{tokens: []*oauth2.Token{{AccessToken: "tok", Expiry: now().Add(time.Hour)}}},
		RefreshLead: -time.Second,
		Now:         now,
	}); err == nil {
		t.Fatal("expected error for negative RefreshLead")
	}
}

func TestRefreshingProviderSameTokenReuseAndCancelledContext(t *testing.T) {
	_, profile := newLoopbackVertexServer(t, nil)
	currentTime := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return currentTime }

	// TokenSource returns the exact same still-unexpired token inside the refresh lead window
	// (simulating GCE metadata server caching). Provider should reuse its active lease cleanly.
	ts := &stubTokenSource{tokens: []*oauth2.Token{
		{AccessToken: "same-tok", Expiry: currentTime.Add(2 * time.Minute)},
	}}
	prov, err := NewRefreshingVertexProvider(Config{
		Profile:     profile,
		Project:     "demo-project",
		Location:    "europe-west1",
		TokenSource: ts,
		RefreshLead: 3 * time.Minute,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("NewRefreshingVertexProvider: %v", err)
	}
	defer func() { _ = prov.Close() }()

	chat, _ := prov.Chat()
	req := llmclient.LlmRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 16,
		Messages:  []llmclient.Message{{Role: llmclient.RoleUser, Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "hi"}}}},
	}
	if _, err := chat.Dispatch(context.Background(), req); err != nil {
		t.Fatalf("Dispatch with cached same token: %v", err)
	}

	// Pre-cancelled context returns llmclient cancelled error without hitting network.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = chat.Dispatch(ctx, req)
	perr, ok := errors.AsType[*llmclient.LlmProviderError](err)
	if !ok || perr.Kind != llmclient.ErrKindCancelled {
		t.Fatalf("cancelled Dispatch err = %v, want ErrKindCancelled", err)
	}
}

func TestRefreshingProviderInFlightStreamAcrossRotation(t *testing.T) {
	streamFirstChunkSent := make(chan struct{})
	releaseStreamTail := make(chan struct{})
	var firstOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseStreamTail) }) }
	t.Cleanup(release)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "alt=sse") {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"part-1-\"}]}}]}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			firstOnce.Do(func() { close(streamFirstChunkSent) })
			<-releaseStreamTail
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"part-2\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":4}}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"rotated-ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`))
	}))
	t.Cleanup(srv.Close)

	base := srv.URL
	profile, err := llmclient.NewProviderProfile(llmclient.ProviderProfileParams{
		ID:      "vertex-stream-test",
		Kind:    llmclient.ProviderKindGemini,
		BaseURL: &base,
	})
	if err != nil {
		t.Fatalf("NewProviderProfile: %v", err)
	}

	var nowMu sync.Mutex
	currentTime := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return currentTime
	}

	ts := &stubTokenSource{tokens: []*oauth2.Token{
		{AccessToken: "stream-tok-1", Expiry: currentTime.Add(5 * time.Minute)},
		{AccessToken: "stream-tok-2", Expiry: currentTime.Add(65 * time.Minute)},
	}}
	prov, err := NewRefreshingVertexProvider(Config{
		Profile:     profile,
		Project:     "demo-project",
		Location:    "europe-west1",
		TokenSource: ts,
		RefreshLead: 2 * time.Minute,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("NewRefreshingVertexProvider: %v", err)
	}
	defer func() { _ = prov.Close() }()

	chat, _ := prov.Chat()
	req := llmclient.LlmRequest{
		Model:     "gemini-2.5-flash",
		MaxTokens: 16,
		Messages:  []llmclient.Message{{Role: llmclient.RoleUser, Content: []llmclient.ContentBlock{llmclient.TextBlock{Text: "hi"}}}},
	}

	// Open a stream on stream-tok-1 and read the first chunk.
	stream, err := chat.DispatchStream(context.Background(), req)
	if err != nil {
		t.Fatalf("DispatchStream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	<-streamFirstChunkSent

	// Remember the initial lease so we can assert it stays active until the stream finishes.
	prov.mu.RLock()
	lease1 := prov.current
	prov.mu.RUnlock()
	if lease1.active.Load() != 1 {
		t.Fatalf("expected active lease count 1 while stream is open, got %d", lease1.active.Load())
	}

	// Trigger token rotation while stream-tok-1 is still open.
	nowMu.Lock()
	currentTime = currentTime.Add(4 * time.Minute)
	nowMu.Unlock()

	if _, err := chat.Dispatch(context.Background(), req); err != nil {
		t.Fatalf("unary Dispatch triggering rotation: %v", err)
	}
	if !lease1.retired.Load() {
		t.Fatal("expected lease1 to be marked retired after rotation")
	}
	if lease1.active.Load() != 1 {
		t.Fatalf("expected retired lease1 to remain held by open stream (active=1), got %d", lease1.active.Load())
	}

	// Allow the stream tail to arrive and verify all chunks read cleanly to EOF.
	release()
	var text strings.Builder
	for {
		chunk, ok, err := stream.Next()
		if err != nil {
			t.Fatalf("stream.Next during rotation: %v", err)
		}
		if !ok {
			break
		}
		if td, ok := chunk.(llmclient.TextDeltaChunk); ok {
			text.WriteString(td.Text)
		}
	}
	if got := text.String(); got != "part-1-part-2" {
		t.Fatalf("stream text = %q, want %q", got, "part-1-part-2")
	}
	if lease1.active.Load() != 0 {
		t.Fatalf("expected retired lease1 active count 0 after stream drained, got %d", lease1.active.Load())
	}
}
