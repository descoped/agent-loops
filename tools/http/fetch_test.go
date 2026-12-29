package httptool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	agentloops "github.com/descoped/agent-loops"
)

func TestFetchToolAccessAndSchema(t *testing.T) {
	tool, err := NewFetchTool()
	if err != nil {
		t.Fatalf("NewFetchTool: %v", err)
	}
	if tool.Definition().Name != "http_fetch" {
		t.Fatalf("Name = %q, want %q", tool.Definition().Name, "http_fetch")
	}

	wantAccess := agentloops.AccessEgress | agentloops.AccessUntrustedInput
	if tool.Access() != wantAccess {
		t.Fatalf("Access() = %v, want %v", tool.Access(), wantAccess)
	}
	if tool.Access().IsReadOnly() {
		t.Fatal("http_fetch must never report IsReadOnly() == true")
	}

	schema, ok := tool.Definition().InputSchema.(map[string]any)
	if !ok {
		t.Fatalf("InputSchema is %T, want map[string]any", tool.Definition().InputSchema)
	}
	if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("schema must set additionalProperties: false, got %+v", schema)
	}

	// Unknown JSON fields rejected as recoverable error.
	out, err := tool.Execute(context.Background(), json.RawMessage(`{"url":"https://example.com","extra":true}`))
	if err != nil || !out.IsError {
		t.Fatalf("expected recoverable error for unknown field, got out=%+v err=%v", out, err)
	}
}

func TestFetchToolOptionValidation(t *testing.T) {
	cases := []struct {
		name string
		opt  Option
	}{
		{name: "zero timeout", opt: WithTimeout(0)},
		{name: "negative timeout", opt: WithTimeout(-time.Second)},
		{name: "zero max bytes", opt: WithMaxResponseBytes(0)},
		{name: "negative max redirects", opt: WithMaxRedirects(-1)},
		{name: "empty allowed hosts", opt: WithAllowedHosts()},
		{name: "blank allowed host", opt: WithAllowedHosts("example.com", "   ")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewFetchTool(tc.opt); err == nil {
				t.Fatalf("NewFetchTool(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestIsBlockedIP(t *testing.T) {
	blockedDefault := []string{
		// Loopback
		"127.0.0.1",
		"127.255.255.254",
		"::1",
		// Private RFC 1918 & IPv6 ULA
		"10.0.0.1",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.1.1",
		"fc00::1",
		"fd12:3456:789a::1",
		// Link-local & cloud IMDS
		"169.254.169.254",
		"169.254.0.1",
		"fe80::1",
		"fe80::1%eth0",
		// Azure platform services & deprecated IPv6 site-local
		"168.63.129.16",
		"::ffff:168.63.129.16",
		"fec0::1",
		"feff::1",
		// IPv4-mapped & IPv4-compatible IPv6
		"::ffff:169.254.169.254",
		"::ffff:127.0.0.1",
		"::ffff:10.0.0.1",
		"::ffff:192.168.1.1",
		"::ffff:100.64.0.1",
		"::7f00:1",
		"::a9fe:a9fe",
		// Carrier-grade NAT
		"100.64.0.1",
		"100.127.255.254",
		// Unspecified
		"0.0.0.0",
		"0.1.2.3",
		"::",
		// Multicast
		"224.0.0.1",
		"ff02::1",
		"ff01::1",
		// Documentation / benchmark / reserved / broadcast / 6to4 / NAT64
		"192.0.0.1",
		"192.0.2.1",
		"192.88.99.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"240.0.0.1",
		"255.255.255.255",
		"2001:db8::1",
		"3fff::1",
		"5f00::1",
		"64:ff9b::169.254.169.254",
	}

	for _, raw := range blockedDefault {
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("ParseAddr(%q): %v", raw, err)
		}
		if !isBlockedIP(ip, false) {
			t.Errorf("isBlockedIP(%q, false) = false, want true", raw)
		}
	}

	if !isBlockedIP(netip.Addr{}, false) {
		t.Error("isBlockedIP(invalid, false) = false, want true")
	}

	allowedPublic := []string{
		"93.184.216.34",
		"1.1.1.1",
		"8.8.8.8",
		"168.63.129.17",
		"2606:2800:220:1:248:1893:25c8:1946",
		"2001:4860:4860::8888",
		"::ffff:93.184.216.34",
	}
	for _, raw := range allowedPublic {
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("ParseAddr(%q): %v", raw, err)
		}
		if isBlockedIP(ip, false) {
			t.Errorf("isBlockedIP(%q, false) = true, want false (public IP)", raw)
		}
	}

	// With allowLoopback=true, loopback is permitted but private/IMDS remain blocked.
	for _, raw := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1"} {
		ip := netip.MustParseAddr(raw)
		if isBlockedIP(ip, true) {
			t.Errorf("isBlockedIP(%q, true) = true, want false", raw)
		}
	}
	for _, raw := range []string{"169.254.169.254", "::ffff:169.254.169.254", "::7f00:1", "::a9fe:a9fe", "192.88.99.1", "10.0.0.1", "192.168.1.1", "100.64.0.1", "fc00::1", "fe80::1", "0.0.0.0"} {
		ip := netip.MustParseAddr(raw)
		if !isBlockedIP(ip, true) {
			t.Errorf("isBlockedIP(%q, true) = false, want true", raw)
		}
	}
}

func TestSSRFBlocksLoopbackSchemesAndProxyByDefault(t *testing.T) {
	var httpHits atomic.Int32
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpHits.Add(1)
		_, _ = w.Write([]byte("should never be reached"))
	}))
	defer httpSrv.Close()

	var tlsHits atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tlsHits.Add(1)
		_, _ = w.Write([]byte("should never be reached"))
	}))
	defer tlsSrv.Close()

	// Default tool blocks HTTP, loopback IP, localhost DNS -> loopback dial, non-HTTPS schemes, and userinfo.
	defaultTool, err := NewFetchTool()
	if err != nil {
		t.Fatalf("NewFetchTool: %v", err)
	}

	tlsURL, err := url.Parse(tlsSrv.URL)
	if err != nil {
		t.Fatalf("parse tlsSrv.URL: %v", err)
	}
	localhostTLSURL := "https://localhost:" + tlsURL.Port() + "/"

	blockedURLs := []string{
		httpSrv.URL,
		tlsSrv.URL,
		localhostTLSURL,
		"file:///etc/hosts",
		"gopher://example.com/",
		"ftp://example.com/resource",
		"https://ada:secret@example.com/private",
	}
	for _, target := range blockedURLs {
		raw, _ := json.Marshal(map[string]any{"url": target})
		out, execErr := defaultTool.Execute(context.Background(), raw)
		if execErr != nil {
			t.Fatalf("Execute(%q) unexpected hard error: %v", target, execErr)
		}
		if !out.IsError {
			t.Fatalf("Execute(%q) succeeded (out=%+v), want blocked DomainError", target, out)
		}
	}

	// Even with HTTP enabled for testing, loopback remains blocked at both URL validation and dial time (localhost).
	httpOnlyTool, err := NewFetchTool(WithAllowHTTPForTesting(true))
	if err != nil {
		t.Fatalf("NewFetchTool(allowHTTP): %v", err)
	}
	httpURL, err := url.Parse(httpSrv.URL)
	if err != nil {
		t.Fatalf("parse httpSrv.URL: %v", err)
	}
	for _, target := range []string{httpSrv.URL, "http://localhost:" + httpURL.Port() + "/"} {
		raw, _ := json.Marshal(map[string]any{"url": target})
		out, execErr := httpOnlyTool.Execute(context.Background(), raw)
		if execErr != nil {
			t.Fatalf("Execute(%q) unexpected hard error: %v", target, execErr)
		}
		if !out.IsError {
			t.Fatalf("Execute(%q) succeeded (out=%+v), want blocked DomainError", target, out)
		}
	}

	if got := httpHits.Load(); got != 0 {
		t.Fatalf("loopback HTTP server received %d requests, want 0", got)
	}
	if got := tlsHits.Load(); got != 0 {
		t.Fatalf("loopback TLS server received %d requests, want 0", got)
	}

	// Proxy environment variables must be ignored (Transport.Proxy == nil).
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		_, _ = w.Write([]byte("proxied"))
	}))
	defer proxySrv.Close()
	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("direct"))
	}))
	defer targetSrv.Close()

	directTool, err := NewFetchTool(WithAllowHTTPForTesting(true), WithAllowLoopbackForTesting(true))
	if err != nil {
		t.Fatalf("NewFetchTool direct: %v", err)
	}
	raw, _ := json.Marshal(map[string]any{"url": targetSrv.URL})
	out, err := directTool.Execute(context.Background(), raw)
	if err != nil || out.IsError {
		t.Fatalf("direct fetch failed: out=%+v err=%v", out, err)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("proxy server received %d requests, want 0 (Transport.Proxy must be nil)", proxyHits.Load())
	}
}

func TestRedirectBlockingAndValidation(t *testing.T) {
	var finalHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redir-ok":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/hop1":
			http.Redirect(w, r, "/hop2", http.StatusFound)
		case "/hop2":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/redir-imds":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case "/redir-other-host":
			http.Redirect(w, r, "http://other.example.com/", http.StatusFound)
		case "/final":
			finalHits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("reached final"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Default maxRedirects=0 fails closed on any redirect.
	noRedirTool, err := NewFetchTool(WithAllowHTTPForTesting(true), WithAllowLoopbackForTesting(true))
	if err != nil {
		t.Fatalf("NewFetchTool noRedir: %v", err)
	}
	raw, _ := json.Marshal(map[string]any{"url": srv.URL + "/redir-ok"})
	out, err := noRedirTool.Execute(context.Background(), raw)
	if err != nil || !out.IsError {
		t.Fatalf("expected redirect to be blocked by default, got out=%+v err=%v", out, err)
	}
	if finalHits.Load() != 0 {
		t.Fatalf("/final received %d hits, want 0 when redirects disabled", finalHits.Load())
	}

	// WithMaxRedirects(1) allows a single valid redirect, blocks >1 hops, IMDS redirects, and non-allowlisted host redirects.
	srvURL, _ := url.Parse(srv.URL)
	redirTool, err := NewFetchTool(
		WithAllowHTTPForTesting(true),
		WithAllowLoopbackForTesting(true),
		WithMaxRedirects(1),
		WithAllowedHosts(srvURL.Hostname()),
	)
	if err != nil {
		t.Fatalf("NewFetchTool redir: %v", err)
	}

	out, err = redirTool.Execute(context.Background(), raw)
	if err != nil || out.IsError {
		t.Fatalf("expected single valid redirect to succeed, got out=%+v err=%v", out, err)
	}
	var res FetchResult
	if err := json.Unmarshal([]byte(out.Content), &res); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if res.StatusCode != http.StatusOK || res.Body != "reached final" {
		t.Fatalf("unexpected redirect result: %+v", res)
	}

	for _, path := range []string{"/hop1", "/redir-imds", "/redir-other-host"} {
		reqRaw, _ := json.Marshal(map[string]any{"url": srv.URL + path})
		out, err = redirTool.Execute(context.Background(), reqRaw)
		if err != nil || !out.IsError {
			t.Fatalf("expected %s to fail closed, got out=%+v err=%v", path, out, err)
		}
	}

	// Verify CheckRedirect blocks HTTPS -> HTTP downgrade when allowHTTPForTesting is false.
	f := &fetcher{cfg: fetchConfig{timeout: DefaultTimeout, maxResponseBytes: DefaultMaxResponseBytes, maxRedirects: 2}}
	f.client = f.buildHTTPClient()
	downgradeReq, _ := http.NewRequest(http.MethodGet, "http://example.com/downgrade", nil)
	originReq, _ := http.NewRequest(http.MethodGet, "https://example.com/start", nil)
	if err := f.client.CheckRedirect(downgradeReq, []*http.Request{originReq}); err == nil {
		t.Fatal("expected CheckRedirect to reject https -> http downgrade")
	}
}

func TestFetchHappyPathHostAllowlistTruncationAndMethods(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "custom-agent/1.0" {
			http.Error(w, "bad ua", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write([]byte("hello Ada"))
		case "/missing":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("not here"))
		case "/utf8":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("ééééé")) // 10 bytes (five 2-byte UTF-8 runes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	srvURL, _ := url.Parse(srv.URL)
	tool, err := NewFetchTool(
		WithAllowHTTPForTesting(true),
		WithAllowLoopbackForTesting(true),
		WithAllowedHosts(strings.ToUpper(srvURL.Hostname())),
		WithMaxResponseBytes(5),
		WithUserAgent("custom-agent/1.0"),
	)
	if err != nil {
		t.Fatalf("NewFetchTool: %v", err)
	}

	// GET happy path (truncated at 5 bytes).
	raw, _ := json.Marshal(map[string]any{"url": srv.URL + "/ok"})
	out, err := tool.Execute(context.Background(), raw)
	if err != nil || out.IsError {
		t.Fatalf("GET /ok failed: out=%+v err=%v", out, err)
	}
	var res FetchResult
	if err := json.Unmarshal([]byte(out.Content), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.StatusCode != http.StatusOK || res.Body != "hello" || !res.Truncated || !strings.Contains(res.ContentType, "text/plain") {
		t.Fatalf("unexpected GET /ok result: %+v", res)
	}

	// HEAD happy path.
	rawHead, _ := json.Marshal(map[string]any{"url": srv.URL + "/ok", "method": "HEAD"})
	out, err = tool.Execute(context.Background(), rawHead)
	if err != nil || out.IsError {
		t.Fatalf("HEAD /ok failed: out=%+v err=%v", out, err)
	}
	res = FetchResult{}
	if err := json.Unmarshal([]byte(out.Content), &res); err != nil {
		t.Fatalf("unmarshal HEAD: %v", err)
	}
	if res.StatusCode != http.StatusOK || res.Body != "" || res.Truncated {
		t.Fatalf("unexpected HEAD /ok result: %+v", res)
	}

	// Non-2xx returns status_code and body cleanly (not an error).
	raw404, _ := json.Marshal(map[string]any{"url": srv.URL + "/missing"})
	out, err = tool.Execute(context.Background(), raw404)
	if err != nil || out.IsError {
		t.Fatalf("GET /missing failed: out=%+v err=%v", out, err)
	}
	res = FetchResult{}
	if err := json.Unmarshal([]byte(out.Content), &res); err != nil {
		t.Fatalf("unmarshal 404: %v", err)
	}
	if res.StatusCode != http.StatusNotFound || res.Body != "not h" || !res.Truncated {
		t.Fatalf("unexpected 404 result: %+v", res)
	}

	// UTF-8-safe truncation (5-byte limit splits third 2-byte rune -> 4 bytes "éé").
	rawUTF8, _ := json.Marshal(map[string]any{"url": srv.URL + "/utf8"})
	out, err = tool.Execute(context.Background(), rawUTF8)
	if err != nil || out.IsError {
		t.Fatalf("GET /utf8 failed: out=%+v err=%v", out, err)
	}
	res = FetchResult{}
	if err := json.Unmarshal([]byte(out.Content), &res); err != nil {
		t.Fatalf("unmarshal utf8: %v", err)
	}
	if !res.Truncated || res.Body != "éé" || !utf8.ValidString(res.Body) {
		t.Fatalf("expected UTF-8-safe truncation to \"éé\", got %+v", res)
	}

	// Host not in allowlist rejected.
	rawDisallowed, _ := json.Marshal(map[string]any{"url": "http://localhost:" + srvURL.Port() + "/ok"})
	out, err = tool.Execute(context.Background(), rawDisallowed)
	if err != nil || !out.IsError {
		t.Fatalf("expected non-allowlisted host to be rejected, got out=%+v err=%v", out, err)
	}

	// Userinfo rejected even with testing flags enabled.
	rawUserInfo, _ := json.Marshal(map[string]any{"url": "http://ada:pw@" + srvURL.Host + "/ok"})
	out, err = tool.Execute(context.Background(), rawUserInfo)
	if err != nil || !out.IsError {
		t.Fatalf("expected userinfo URL to be rejected, got out=%+v err=%v", out, err)
	}

	// Unsupported HTTP method rejected.
	rawPost, _ := json.Marshal(map[string]any{"url": srv.URL + "/ok", "method": "POST"})
	out, err = tool.Execute(context.Background(), rawPost)
	if err != nil || !out.IsError {
		t.Fatalf("expected POST method to be rejected, got out=%+v err=%v", out, err)
	}
}

func TestHeaderProviderRequiresAllowedHosts(t *testing.T) {
	_, err := NewFetchTool(WithHeaderProvider(func(_ context.Context, _ string) (http.Header, error) {
		return http.Header{"Authorization": {"Bearer secret-token"}}, nil
	}))
	if err == nil {
		t.Fatal("NewFetchTool(WithHeaderProvider) without WithAllowedHosts succeeded, want error")
	}
}

func TestHeaderProviderInjectionValidationAndRedirectStripping(t *testing.T) {
	const secretToken = "ghp_super_secret_token_value"

	var targetAuth, targetCustom, targetHostSeen string
	var targetFinalAuth, targetFinalCustom string
	var targetFinalReached bool
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hop":
			targetAuth = r.Header.Get("Authorization")
			targetCustom = r.Header.Get("X-Custom-Token")
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			targetFinalReached = true
			targetFinalAuth = r.Header.Get("Authorization")
			targetFinalCustom = r.Header.Get("X-Custom-Token")
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("target final ok"))
		default:
			targetAuth = r.Header.Get("Authorization")
			targetCustom = r.Header.Get("X-Custom-Token")
			targetHostSeen = r.Host
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("target ok"))
		}
	}))
	defer targetSrv.Close()

	var bounceSrv *httptest.Server
	var sameOriginAuth, sameOriginCustom string
	var bounceBackAuth, bounceBackCustom string
	var bounceBackReached bool
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth":
			if r.Header.Get("Authorization") != "Bearer "+secretToken || r.Header.Get("X-Custom-Token") != "custom-secret" {
				http.Error(w, "missing auth", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/redir-same":
			http.Redirect(w, r, "/same-final", http.StatusFound)
		case "/same-final":
			sameOriginAuth = r.Header.Get("Authorization")
			sameOriginCustom = r.Header.Get("X-Custom-Token")
			_, _ = w.Write([]byte("same ok"))
		case "/redir-cross":
			http.Redirect(w, r, targetSrv.URL+"/landed", http.StatusFound)
		case "/redir-cross-chain":
			http.Redirect(w, r, targetSrv.URL+"/hop", http.StatusFound)
		case "/redir-bounce":
			http.Redirect(w, r, bounceSrv.URL+"/back", http.StatusFound)
		case "/bounce-target":
			bounceBackReached = true
			bounceBackAuth = r.Header.Get("Authorization")
			bounceBackCustom = r.Header.Get("X-Custom-Token")
			_, _ = w.Write([]byte("bounced"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer originSrv.Close()

	bounceSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, originSrv.URL+"/bounce-target", http.StatusFound)
	}))
	defer bounceSrv.Close()

	originURL, _ := url.Parse(originSrv.URL)
	targetURL, _ := url.Parse(targetSrv.URL)
	bounceURL, _ := url.Parse(bounceSrv.URL)

	var seenHosts []string
	tool, err := NewFetchTool(
		WithAllowHTTPForTesting(true),
		WithAllowLoopbackForTesting(true),
		WithMaxRedirects(3),
		WithAllowedHosts(originURL.Host, targetURL.Host, bounceURL.Host),
		WithHeaderProvider(func(_ context.Context, host string) (http.Header, error) {
			seenHosts = append(seenHosts, host)
			return http.Header{
				"Authorization":  {"Bearer " + secretToken},
				"X-Custom-Token": {"custom-secret"},
				"Accept":         {"application/vnd.github+json"},
			}, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewFetchTool: %v", err)
	}

	// Happy path: headers attached to allowlisted host, normalized host passed to provider.
	rawAuth, _ := json.Marshal(map[string]any{"url": originSrv.URL + "/auth"})
	out, err := tool.Execute(context.Background(), rawAuth)
	if err != nil || out.IsError {
		t.Fatalf("GET /auth failed: out=%+v err=%v", out, err)
	}
	if len(seenHosts) != 1 || seenHosts[0] != strings.ToLower(originURL.Hostname()) {
		t.Fatalf("HeaderProvider hosts = %v, want [%q]", seenHosts, strings.ToLower(originURL.Hostname()))
	}
	if strings.Contains(out.Content, secretToken) {
		t.Fatalf("tool output leaked secret token: %q", out.Content)
	}

	// Same-origin redirect preserves injected headers.
	rawSame, _ := json.Marshal(map[string]any{"url": originSrv.URL + "/redir-same"})
	out, err = tool.Execute(context.Background(), rawSame)
	if err != nil || out.IsError {
		t.Fatalf("GET /redir-same failed: out=%+v err=%v", out, err)
	}
	if sameOriginAuth != "Bearer "+secretToken || sameOriginCustom != "custom-secret" {
		t.Fatalf("same-origin redirect dropped headers: auth=%q custom=%q", sameOriginAuth, sameOriginCustom)
	}

	// Cross-origin redirect (different port on 127.0.0.1) MUST strip all injected headers.
	rawCross, _ := json.Marshal(map[string]any{"url": originSrv.URL + "/redir-cross"})
	out, err = tool.Execute(context.Background(), rawCross)
	if err != nil || out.IsError {
		t.Fatalf("GET /redir-cross failed: out=%+v err=%v", out, err)
	}
	if targetHostSeen == "" {
		t.Fatal("expected cross-origin redirect to reach targetSrv")
	}
	if targetAuth != "" || targetCustom != "" {
		t.Fatalf("cross-origin redirect leaked headers: auth=%q custom=%q", targetAuth, targetCustom)
	}

	// Two-hop cross-origin redirect chain (A -> B/hop -> B/final) MUST strip all
	// injected headers on B/final too (even though net/http re-copies A's headers).
	rawChain, _ := json.Marshal(map[string]any{"url": originSrv.URL + "/redir-cross-chain"})
	out, err = tool.Execute(context.Background(), rawChain)
	if err != nil || out.IsError {
		t.Fatalf("GET /redir-cross-chain failed: out=%+v err=%v", out, err)
	}
	if !targetFinalReached {
		t.Fatal("expected two-hop chain to reach targetSrv /final")
	}
	if targetFinalAuth != "" || targetFinalCustom != "" {
		t.Fatalf("two-hop cross-origin chain leaked headers at B/final: auth=%q custom=%q", targetFinalAuth, targetFinalCustom)
	}

	// Two-hop cross-origin bounce (A -> B -> A) MUST NOT re-attach A's injected
	// headers after passing through an untrusted intermediate origin B.
	rawBounce, _ := json.Marshal(map[string]any{"url": originSrv.URL + "/redir-bounce"})
	out, err = tool.Execute(context.Background(), rawBounce)
	if err != nil || out.IsError {
		t.Fatalf("GET /redir-bounce failed: out=%+v err=%v", out, err)
	}
	if !bounceBackReached {
		t.Fatal("expected A -> B -> A bounce redirect to reach originSrv /bounce-target")
	}
	if bounceBackAuth != "" || bounceBackCustom != "" {
		t.Fatalf("cross-origin A -> B -> A bounce leaked headers: auth=%q custom=%q", bounceBackAuth, bounceBackCustom)
	}

	// Provider attempting to override Host header fails closed.
	badHostTool, err := NewFetchTool(
		WithAllowHTTPForTesting(true),
		WithAllowLoopbackForTesting(true),
		WithAllowedHosts(originURL.Host),
		WithHeaderProvider(func(_ context.Context, _ string) (http.Header, error) {
			return http.Header{"host": {"evil.example.com"}}, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewFetchTool badHost: %v", err)
	}
	out, err = badHostTool.Execute(context.Background(), rawAuth)
	if err != nil || !out.IsError || !strings.Contains(out.Content, "Host") {
		t.Fatalf("expected Host override refusal, got out=%+v err=%v", out, err)
	}

	// Provider error must NOT leak raw error string (which may carry secrets).
	errTool, err := NewFetchTool(
		WithAllowHTTPForTesting(true),
		WithAllowLoopbackForTesting(true),
		WithAllowedHosts(originURL.Host),
		WithHeaderProvider(func(_ context.Context, _ string) (http.Header, error) {
			return nil, errors.New("vault fetch failed for " + secretToken)
		}),
	)
	if err != nil {
		t.Fatalf("NewFetchTool errTool: %v", err)
	}
	out, err = errTool.Execute(context.Background(), rawAuth)
	if err != nil || !out.IsError {
		t.Fatalf("expected DomainError on provider failure, got out=%+v err=%v", out, err)
	}
	if strings.Contains(out.Content, secretToken) {
		t.Fatalf("HeaderProvider error leaked secret into tool output: %q", out.Content)
	}
}
