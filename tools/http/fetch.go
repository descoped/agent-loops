// Package httptool provides an SSRF-guarded HTTP fetch tool for agent-loops.
//
// It enforces HTTPS-only URLs, disables redirects and proxy environment
// variables by default, validates every resolved IP address at dial time via
// net.Dialer.Control, and always marks itself with AccessEgress | AccessUntrustedInput.
package httptool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	agentloops "github.com/descoped/agent-loops"
)

const (
	// DefaultTimeout is the default end-to-end request timeout.
	DefaultTimeout = 15 * time.Second
	// DefaultMaxResponseBytes is the default maximum response body size returned to the caller.
	DefaultMaxResponseBytes = 64 * 1024
	// DefaultMaxRedirects is the default maximum number of HTTP redirects followed (0 = fail closed).
	DefaultMaxRedirects = 0
	// DefaultUserAgent is the default User-Agent header sent on outbound requests. It has no version.
	DefaultUserAgent = "agent-loops-http-fetch"
)

// blockedPrefixes enumerates non-public, special-purpose, reserved, and
// potentially internal IPv4 and IPv6 ranges per IANA/RFC 6890.
var blockedPrefixes = []netip.Prefix{
	// IPv4 special-purpose ranges.
	netip.MustParsePrefix("0.0.0.0/8"),        // Unspecified / "this network"
	netip.MustParsePrefix("10.0.0.0/8"),       // RFC 1918 private
	netip.MustParsePrefix("100.64.0.0/10"),    // RFC 6598 carrier-grade NAT
	netip.MustParsePrefix("127.0.0.0/8"),      // Loopback
	netip.MustParsePrefix("168.63.129.16/32"), // Azure platform services (WireServer); a public address that is internal to Azure
	netip.MustParsePrefix("169.254.0.0/16"),   // Link-local & cloud IMDS
	netip.MustParsePrefix("172.16.0.0/12"),    // RFC 1918 private
	netip.MustParsePrefix("192.0.0.0/24"),     // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),     // TEST-NET-1 documentation
	netip.MustParsePrefix("192.88.99.0/24"),   // 6to4 relay anycast (deprecated)
	netip.MustParsePrefix("192.168.0.0/16"),   // RFC 1918 private
	netip.MustParsePrefix("198.18.0.0/15"),    // Benchmarking
	netip.MustParsePrefix("198.51.100.0/24"),  // TEST-NET-2 documentation
	netip.MustParsePrefix("203.0.113.0/24"),   // TEST-NET-3 documentation
	netip.MustParsePrefix("224.0.0.0/4"),      // Multicast
	netip.MustParsePrefix("240.0.0.0/4"),      // Reserved & broadcast (255.255.255.255/32)

	// IPv6 special-purpose ranges.
	netip.MustParsePrefix("::/96"),          // IPv4-compatible IPv6 (deprecated, includes ::/128)
	netip.MustParsePrefix("::1/128"),        // Loopback
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64 well-known prefix
	netip.MustParsePrefix("64:ff9b:1::/48"), // NAT64 local-use prefix
	netip.MustParsePrefix("100::/64"),       // Discard-only
	netip.MustParsePrefix("2001::/23"),      // IETF protocol assignments (Teredo, benchmarking, ORCHID)
	netip.MustParsePrefix("2001:db8::/32"),  // Documentation
	netip.MustParsePrefix("2002::/16"),      // 6to4
	netip.MustParsePrefix("3fff::/20"),      // Documentation (RFC 9637)
	netip.MustParsePrefix("5f00::/16"),      // Segment routing identifiers (RFC 9602)
	netip.MustParsePrefix("fc00::/7"),       // Unique local address (ULA)
	netip.MustParsePrefix("fe80::/10"),      // Link-local unicast
	netip.MustParsePrefix("fec0::/10"),      // Site-local unicast (deprecated by RFC 3879)
	netip.MustParsePrefix("ff00::/8"),       // Multicast
}

// Option configures the http_fetch tool.
type Option func(*fetchConfig)

// HeaderProvider returns host-managed HTTP headers (such as Authorization or
// vendor API version headers) for a validated, allowlisted target hostname.
// The host argument is the normalized lowercase hostname without port or
// trailing dot (for example "api.github.com").
//
// Returned header values are attached immediately before dispatch and never
// enter LLM context, tool outputs, or error messages.
type HeaderProvider func(ctx context.Context, host string) (http.Header, error)

type allowedHostEntry struct {
	raw     string
	hasPort bool
}

type fetchConfig struct {
	timeout                 time.Duration
	maxResponseBytes        int
	maxRedirects            int
	allowedHostsRaw         []string
	allowlistSet            bool
	userAgent               string
	headerProvider          HeaderProvider
	allowHTTPForTesting     bool
	allowLoopbackForTesting bool
}

type injectedHeadersContextKey struct{}

// WithTimeout sets the per-request timeout.
func WithTimeout(d time.Duration) Option {
	return func(c *fetchConfig) {
		c.timeout = d
	}
}

// WithMaxResponseBytes sets the maximum number of response body bytes returned.
func WithMaxResponseBytes(n int) Option {
	return func(c *fetchConfig) {
		c.maxResponseBytes = n
	}
}

// WithMaxRedirects sets the maximum number of HTTP redirects to follow (0 disables redirects).
func WithMaxRedirects(n int) Option {
	return func(c *fetchConfig) {
		c.maxRedirects = n
	}
}

// WithAllowedHosts restricts requests (and any redirects) to the specified hosts
// (matched case-insensitively on hostname, or host:port when a port is included).
func WithAllowedHosts(hosts ...string) Option {
	return func(c *fetchConfig) {
		c.allowlistSet = true
		c.allowedHostsRaw = append([]string(nil), hosts...)
	}
}

// WithUserAgent sets the User-Agent header sent with requests.
func WithUserAgent(ua string) Option {
	return func(c *fetchConfig) {
		c.userAgent = ua
	}
}

// WithHeaderProvider injects host-managed HTTP headers for allowlisted hosts
// immediately before dispatch. NewFetchTool fails closed if WithHeaderProvider
// is configured without WithAllowedHosts.
//
// Any injected headers (along with Authorization, Proxy-Authorization, Cookie,
// and Cookie2) are automatically stripped on cross-origin redirects.
func WithHeaderProvider(fn HeaderProvider) Option {
	return func(c *fetchConfig) {
		c.headerProvider = fn
	}
}

// WithAllowHTTPForTesting allows plain http:// URLs. Intended strictly for
// offline unit tests using loopback httptest servers.
func WithAllowHTTPForTesting(allow bool) Option {
	return func(c *fetchConfig) {
		c.allowHTTPForTesting = allow
	}
}

// WithAllowLoopbackForTesting allows dialing loopback addresses (127.0.0.0/8, ::1).
// All other private/link-local/special ranges remain blocked. Intended strictly
// for offline unit tests using loopback httptest servers.
func WithAllowLoopbackForTesting(allow bool) Option {
	return func(c *fetchConfig) {
		c.allowLoopbackForTesting = allow
	}
}

type fetchInput struct {
	URL    string `json:"url"`
	Method string `json:"method,omitempty"`
}

// FetchResult is the JSON payload returned by http_fetch.
type FetchResult struct {
	StatusCode  int    `json:"status_code"`
	ContentType string `json:"content_type"`
	Body        string `json:"body"`
	Truncated   bool   `json:"truncated"`
}

type blockedError struct {
	msg string
}

func (e *blockedError) Error() string { return e.msg }

// NewFetchTool constructs an SSRF-guarded http_fetch tool.
// Its Access() mask is always AccessEgress | AccessUntrustedInput.
func NewFetchTool(opts ...Option) (agentloops.Tool, error) {
	cfg := fetchConfig{
		timeout:          DefaultTimeout,
		maxResponseBytes: DefaultMaxResponseBytes,
		maxRedirects:     DefaultMaxRedirects,
		userAgent:        DefaultUserAgent,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.timeout <= 0 {
		return nil, errors.New("timeout must be positive")
	}
	if cfg.maxResponseBytes <= 0 {
		return nil, errors.New("maxResponseBytes must be positive")
	}
	if cfg.maxRedirects < 0 {
		return nil, errors.New("maxRedirects must be non-negative")
	}
	if cfg.headerProvider != nil && !cfg.allowlistSet {
		return nil, errors.New("WithHeaderProvider requires WithAllowedHosts")
	}

	var allowlist []allowedHostEntry
	if cfg.allowlistSet {
		if len(cfg.allowedHostsRaw) == 0 {
			return nil, errors.New("allowed hosts list must not be empty when configured")
		}
		allowlist = make([]allowedHostEntry, 0, len(cfg.allowedHostsRaw))
		for _, raw := range cfg.allowedHostsRaw {
			entry, err := parseAllowedHost(raw)
			if err != nil {
				return nil, err
			}
			allowlist = append(allowlist, entry)
		}
	}

	f := &fetcher{
		cfg:       cfg,
		allowlist: allowlist,
	}
	f.client = f.buildHTTPClient()

	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url": map[string]any{
				"type":        "string",
				"description": "Target URL to fetch (https only by default).",
			},
			"method": map[string]any{
				"type":        "string",
				"enum":        []string{"GET", "HEAD"},
				"description": "HTTP method (GET or HEAD; defaults to GET).",
			},
		},
		"required":             []string{"url"},
		"additionalProperties": false,
	}

	return agentloops.NewTypedTool(
		"http_fetch",
		"Fetch a remote URL over HTTPS with SSRF protections, returning status code, content type, and a size-capped body.",
		schema,
		agentloops.AccessEgress|agentloops.AccessUntrustedInput,
		f.fetch,
	), nil
}

type fetcher struct {
	cfg       fetchConfig
	allowlist []allowedHostEntry
	client    *http.Client
}

func (f *fetcher) buildHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: f.cfg.timeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return &blockedError{msg: fmt.Sprintf("blocked target address %q: invalid address", address)}
			}
			if isBlockedIP(ap.Addr(), f.cfg.allowLoopbackForTesting) {
				return &blockedError{msg: fmt.Sprintf("blocked target IP %s: non-public address is forbidden", ap.Addr().Unmap())}
			}
			return nil
		},
	}

	transport := &http.Transport{
		// Explicitly nil so HTTP_PROXY/HTTPS_PROXY environment variables cannot bypass dial-time IP checks.
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		ForceAttemptHTTP2:      true,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 64 * 1024,
		TLSHandshakeTimeout:    min(f.cfg.timeout, 10*time.Second),
		ResponseHeaderTimeout:  f.cfg.timeout,
	}

	return &http.Client{
		Timeout:   f.cfg.timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if f.cfg.maxRedirects == 0 {
				return &blockedError{msg: "redirects are disabled"}
			}
			if len(via) > f.cfg.maxRedirects {
				return &blockedError{msg: fmt.Sprintf("stopped after %d redirects", f.cfg.maxRedirects)}
			}
			if err := f.validateURL(req.URL); err != nil {
				return &blockedError{msg: fmt.Sprintf("blocked redirect target: %s", err.Error())}
			}
			if len(via) > 0 && !allSameOrigin(via, req.URL) {
				stripSensitiveRedirectHeaders(req)
			}
			return nil
		},
	}
}

func (f *fetcher) fetch(ctx context.Context, in fetchInput) (FetchResult, error) {
	rawURL := strings.TrimSpace(in.URL)
	if rawURL == "" {
		return FetchResult{}, agentloops.DomainError("url must not be empty")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return FetchResult{}, agentloops.DomainError(fmt.Sprintf("invalid url: %v", err))
	}
	if err := f.validateURL(parsed); err != nil {
		return FetchResult{}, agentloops.DomainError(err.Error())
	}

	method := strings.TrimSpace(in.Method)
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodHead {
		return FetchResult{}, agentloops.DomainError(fmt.Sprintf("unsupported method %q: only GET and HEAD are allowed", method))
	}

	req, err := http.NewRequestWithContext(ctx, method, parsed.String(), nil)
	if err != nil {
		return FetchResult{}, agentloops.DomainError(fmt.Sprintf("build request: %v", err))
	}
	if f.cfg.userAgent != "" {
		req.Header.Set("User-Agent", f.cfg.userAgent)
	}
	if f.cfg.headerProvider != nil {
		req, err = f.applyInjectedHeaders(ctx, req, parsed)
		if err != nil {
			return FetchResult{}, err
		}
	}

	resp, err := f.client.Do(req)
	if err != nil {
		var blk *blockedError
		if errors.As(err, &blk) {
			return FetchResult{}, agentloops.DomainError(blk.msg)
		}
		if ctx.Err() != nil {
			return FetchResult{}, ctx.Err()
		}
		return FetchResult{}, agentloops.DomainError(fmt.Sprintf("http request failed: %v", err))
	}
	defer func() { _ = resp.Body.Close() }()

	result := FetchResult{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
	}
	if method == http.MethodHead {
		return result, nil
	}

	limit := int64(f.cfg.maxResponseBytes)
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return FetchResult{}, ctx.Err()
		}
		return FetchResult{}, agentloops.DomainError(fmt.Sprintf("read response body: %v", err))
	}
	if len(data) > f.cfg.maxResponseBytes {
		result.Truncated = true
		data = trimIncompleteUTF8(data[:f.cfg.maxResponseBytes])
	}
	result.Body = string(data)
	return result, nil
}

func (f *fetcher) validateURL(u *url.URL) error {
	if u == nil {
		return errors.New("url is nil")
	}
	if u.User != nil {
		return errors.New("embedded credentials (userinfo) in URL are forbidden")
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
		// Allowed.
	case "http":
		if !f.cfg.allowHTTPForTesting {
			return errors.New("http scheme is forbidden; only https is allowed")
		}
	default:
		return fmt.Errorf("scheme %q is forbidden; only https is allowed", u.Scheme)
	}

	host := u.Hostname()
	if host == "" {
		return errors.New("url must include a host")
	}

	if len(f.allowlist) > 0 && !f.hostAllowed(u) {
		return fmt.Errorf("host %q is not in the allowed hosts list", u.Host)
	}

	// Reject literal non-public IPs upfront as well as at dial time.
	if ip, err := netip.ParseAddr(host); err == nil {
		if isBlockedIP(ip, f.cfg.allowLoopbackForTesting) {
			return fmt.Errorf("blocked target IP %s: non-public address is forbidden", ip.Unmap())
		}
	}
	return nil
}

func (f *fetcher) hostAllowed(u *url.URL) bool {
	urlHostLower := strings.ToLower(u.Host)
	hostnameLower := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	for _, entry := range f.allowlist {
		if entry.hasPort {
			if urlHostLower == entry.raw {
				return true
			}
			continue
		}
		if hostnameLower == entry.raw {
			return true
		}
	}
	return false
}

func parseAllowedHost(raw string) (allowedHostEntry, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return allowedHostEntry{}, errors.New("allowed host entry must not be empty")
	}
	lower := strings.ToLower(trimmed)
	if host, port, err := net.SplitHostPort(lower); err == nil {
		if host == "" || port == "" {
			return allowedHostEntry{}, fmt.Errorf("invalid allowed host %q", raw)
		}
		return allowedHostEntry{raw: lower, hasPort: true}, nil
	}
	// Strip optional brackets around a bare IPv6 literal without port.
	if strings.HasPrefix(lower, "[") && strings.HasSuffix(lower, "]") {
		lower = lower[1 : len(lower)-1]
	}
	lower = strings.TrimSuffix(lower, ".")
	if lower == "" {
		return allowedHostEntry{}, fmt.Errorf("invalid allowed host %q", raw)
	}
	return allowedHostEntry{raw: lower, hasPort: false}, nil
}

// isBlockedIP reports whether ip must be refused by the SSRF guard.
// It unmaps IPv4-mapped IPv6 addresses before checking special/non-public ranges.
func isBlockedIP(ip netip.Addr, allowLoopback bool) bool {
	if !ip.IsValid() {
		return true
	}
	// Any zoned IPv6 address (e.g. fe80::1%en0) is scoped/non-global.
	if ip.Zone() != "" {
		return true
	}
	ip = ip.Unmap()
	if ip.IsLoopback() {
		return !allowLoopback
	}
	if ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() ||
		!ip.IsGlobalUnicast() {
		return true
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func (f *fetcher) applyInjectedHeaders(ctx context.Context, req *http.Request, parsed *url.URL) (*http.Request, error) {
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	hdrs, err := f.cfg.headerProvider(ctx, host)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Never leak provider error details, which could contain secret material.
		return nil, agentloops.DomainError("host header provider failed")
	}
	if len(hdrs) == 0 {
		return req, nil
	}
	injected := make([]string, 0, len(hdrs))
	for k, vals := range hdrs {
		if strings.TrimSpace(k) == "" {
			return nil, agentloops.DomainError("host header provider returned empty header name")
		}
		ck := http.CanonicalHeaderKey(k)
		if ck == "Host" {
			return nil, agentloops.DomainError("host header provider cannot override Host header")
		}
		req.Header.Del(ck)
		for _, v := range vals {
			req.Header.Add(ck, v)
		}
		injected = append(injected, ck)
	}
	return req.WithContext(context.WithValue(req.Context(), injectedHeadersContextKey{}, injected)), nil
}

func allSameOrigin(via []*http.Request, target *url.URL) bool {
	if len(via) == 0 {
		return true
	}
	origin := via[0].URL
	for _, prev := range via[1:] {
		if !sameOrigin(origin, prev.URL) {
			return false
		}
	}
	return sameOrigin(origin, target)
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(effectiveHostPort(a), effectiveHostPort(b))
}

func effectiveHostPort(u *url.URL) string {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}

func stripSensitiveRedirectHeaders(req *http.Request) {
	for _, k := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Cookie2"} {
		req.Header.Del(k)
	}
	if injected, ok := req.Context().Value(injectedHeadersContextKey{}).([]string); ok {
		for _, k := range injected {
			req.Header.Del(k)
		}
	}
}

func trimIncompleteUTF8(b []byte) []byte {
	limit := min(len(b), utf8.UTFMax-1)
	for i := 1; i <= limit; i++ {
		tail := b[len(b)-i:]
		if utf8.RuneStart(tail[0]) {
			if !utf8.FullRune(tail) {
				return b[:len(b)-i]
			}
			return b
		}
	}
	return b
}
