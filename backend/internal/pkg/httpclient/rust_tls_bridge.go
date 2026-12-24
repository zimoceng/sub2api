package httpclient

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
)

const (
	// EnvOpenAIRustTLSBridgeURL enables forwarding matching HTTPS requests through
	// a local Rust TLS bridge sidecar (e.g. http://codex-tls-bridge:8090).
	// When empty, the bridge is completely disabled and original behavior is preserved.
	EnvOpenAIRustTLSBridgeURL = "GATEWAY_OPENAI_RUST_TLS_BRIDGE_URL"
	// EnvOpenAIRustTLSBridgeAuth sets the shared secret sent in X-Bridge-Auth.
	EnvOpenAIRustTLSBridgeAuth = "GATEWAY_OPENAI_RUST_TLS_BRIDGE_AUTH"
	// EnvOpenAIRustTLSBridgeHosts configures an optional comma-separated host allowlist
	// (default: chatgpt.com). Supports exact hostnames and "*.example.com" wildcards.
	EnvOpenAIRustTLSBridgeHosts = "GATEWAY_OPENAI_RUST_TLS_BRIDGE_HOSTS"
	// EnvOpenAIRustTLSBridgePathPrefix configures an optional comma-separated path
	// prefix filter (default: /backend-api/codex).
	EnvOpenAIRustTLSBridgePathPrefix = "GATEWAY_OPENAI_RUST_TLS_BRIDGE_PATH_PREFIX"

	HeaderBridgeTargetURL   = "X-Bridge-Target-URL"
	HeaderBridgeProxyURL    = "X-Bridge-Proxy-URL"
	HeaderBridgeAuth        = "X-Bridge-Auth"
	HeaderBridgeAccountID   = "X-Bridge-Account-Id"
	HeaderBridgeHeaderOrder = "X-Bridge-Header-Order"

	maxBridgeHeaderOrderEntries = 64

	defaultRustTLSBridgeHost       = "chatgpt.com"
	defaultRustTLSBridgePathPrefix = "/backend-api/codex"

	rustTLSBridgeMaxIdleConns        = 256
	rustTLSBridgeMaxIdleConnsPerHost = 128
	rustTLSBridgeIdleConnTimeout     = 90 * time.Second
	rustTLSBridgeDialTimeout         = 5 * time.Second
)

type rustTLSBridgeEnvSnapshot struct {
	rawURL        string
	rawAuth       string
	rawHosts      string
	rawPathPrefix string
}

type rustTLSBridgeConfig struct {
	bridgeURL    *url.URL
	basePath     string
	authToken    string
	hosts        []string
	pathPrefixes []string
	parseErr     error
}

var (
	rustTLSBridgeConfigMu    sync.RWMutex
	rustTLSBridgeConfigEnv   rustTLSBridgeEnvSnapshot
	rustTLSBridgeConfigCache *rustTLSBridgeConfig

	rustTLSBridgeTransports sync.Map // map[time.Duration]*http.Transport
	rustTLSBridgeClients    sync.Map // map[time.Duration]*http.Client
)

func loadRustTLSBridgeConfig() *rustTLSBridgeConfig {
	rawURL := strings.TrimSpace(os.Getenv(EnvOpenAIRustTLSBridgeURL))
	if rawURL == "" {
		return nil
	}
	snap := rustTLSBridgeEnvSnapshot{
		rawURL:        rawURL,
		rawAuth:       strings.TrimSpace(os.Getenv(EnvOpenAIRustTLSBridgeAuth)),
		rawHosts:      os.Getenv(EnvOpenAIRustTLSBridgeHosts),
		rawPathPrefix: os.Getenv(EnvOpenAIRustTLSBridgePathPrefix),
	}

	rustTLSBridgeConfigMu.RLock()
	if rustTLSBridgeConfigCache != nil && rustTLSBridgeConfigEnv == snap {
		cfg := rustTLSBridgeConfigCache
		rustTLSBridgeConfigMu.RUnlock()
		return cfg
	}
	rustTLSBridgeConfigMu.RUnlock()

	cfg := parseRustTLSBridgeConfig(snap)

	rustTLSBridgeConfigMu.Lock()
	rustTLSBridgeConfigEnv = snap
	rustTLSBridgeConfigCache = cfg
	rustTLSBridgeConfigMu.Unlock()
	return cfg
}

func parseRustTLSBridgeConfig(snap rustTLSBridgeEnvSnapshot) *rustTLSBridgeConfig {
	cfg := &rustTLSBridgeConfig{
		authToken:    snap.rawAuth,
		hosts:        parseBridgeCSVList(snap.rawHosts, defaultRustTLSBridgeHost, true),
		pathPrefixes: parseBridgeCSVList(snap.rawPathPrefix, defaultRustTLSBridgePathPrefix, false),
	}

	parsed, err := url.Parse(snap.rawURL)
	if err != nil {
		cfg.parseErr = fmt.Errorf("invalid %s: parse failed", EnvOpenAIRustTLSBridgeURL)
		return cfg
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(parsed.Host) == "" {
		cfg.parseErr = fmt.Errorf("invalid %s: must be http(s) URL with non-empty host", EnvOpenAIRustTLSBridgeURL)
		return cfg
	}
	parsed.Scheme = scheme
	cfg.bridgeURL = parsed
	cfg.basePath = strings.TrimRight(parsed.Path, "/")
	return cfg
}

func parseBridgeCSVList(raw, fallback string, lower bool) []string {
	parts := strings.Split(raw, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		if lower {
			item = strings.ToLower(item)
		}
		result = append(result, item)
	}
	if len(result) == 0 && fallback != "" {
		return []string{fallback}
	}
	return result
}

func isRustTLSBridgeRequest(req *http.Request) bool {
	cfg := loadRustTLSBridgeConfig()
	return cfg != nil && cfg.matches(req)
}

func (c *rustTLSBridgeConfig) matches(req *http.Request) bool {
	if c == nil || req == nil || req.URL == nil {
		return false
	}
	if !strings.EqualFold(req.URL.Scheme, "https") {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(req.URL.Hostname()))
	if !bridgeHostMatches(host, c.hosts) {
		return false
	}
	return bridgePathMatches(req.URL.Path, c.pathPrefixes)
}

func bridgeHostMatches(host string, allowlist []string) bool {
	if host == "" {
		return false
	}
	for _, pattern := range allowlist {
		if pattern == "" {
			continue
		}
		if strings.HasPrefix(pattern, "*.") {
			if strings.HasSuffix(host, pattern[1:]) && len(host) > len(pattern)-1 {
				return true
			}
			continue
		}
		if host == pattern {
			return true
		}
	}
	return false
}

func bridgePathMatches(reqPath string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if prefix == "" {
			continue
		}
		if prefix == "*" || prefix == "/" {
			return true
		}
		if strings.HasSuffix(prefix, "/") {
			if strings.HasPrefix(reqPath, prefix) {
				return true
			}
			continue
		}
		if reqPath == prefix || strings.HasPrefix(reqPath, prefix+"/") {
			return true
		}
	}
	return false
}

// PrepareRustTLSBridgeRequest inspects env configuration and, when enabled and
// req matches the configured HTTPS host and path prefix rules, returns a cloned
// request rewritten to target the local Rust TLS bridge without mutating req.
//
// Security notes:
//   - Any pre-existing X-Bridge-* headers on req are stripped before setting.
//   - Invalid non-empty proxyURL fails fast (never silently falls back to direct).
//   - Credentials in proxyURL and X-Bridge-Auth are never logged.
func PrepareRustTLSBridgeRequest(req *http.Request, proxyURL string) (*http.Request, bool, error) {
	return PrepareRustTLSBridgeRequestWithAccountTag(req, proxyURL, "")
}

type bridgeAccountIDContextKey struct{}

// WithBridgeAccountID attaches a sanitized internal Rust TLS bridge account
// pool tag (e.g. "sub2api-42") to ctx so all downstream HTTP clients (shared
// httpclient, privacy req/v3 client, OAuth refresh client, and upstream bridge
// client) unify onto the same per-account connection pool and cookie jar.
func WithBridgeAccountID(ctx context.Context, accountTag string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	tag := sanitizeBridgeAccountTag(accountTag)
	if tag == "" {
		return ctx
	}
	return context.WithValue(ctx, bridgeAccountIDContextKey{}, tag)
}

// BridgeAccountIDFromContext returns the sanitized internal bridge account pool
// tag recorded in ctx, or empty string if none was set.
func BridgeAccountIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if value, ok := ctx.Value(bridgeAccountIDContextKey{}).(string); ok {
		return sanitizeBridgeAccountTag(value)
	}
	return ""
}

// PrepareRustTLSBridgeRequestWithAccountTag behaves like
// PrepareRustTLSBridgeRequest and additionally attaches a sanitized non-secret
// X-Bridge-Account-Id header when accountTag (or BridgeAccountIDFromContext) is
// non-empty so the Rust bridge enforces per-account TCP/TLS/HTTP2 connection-pool
// isolation even when sibling accounts share a proxy or omit ChatGPT-Account-Id.
func PrepareRustTLSBridgeRequestWithAccountTag(req *http.Request, proxyURL string, accountTag string) (*http.Request, bool, error) {
	cfg := loadRustTLSBridgeConfig()
	if cfg == nil || !cfg.matches(req) {
		return nil, false, nil
	}
	if cfg.parseErr != nil {
		return nil, true, cfg.parseErr
	}

	normalizedProxy, _, err := proxyurl.Parse(proxyURL)
	if err != nil {
		return nil, true, err
	}

	if strings.TrimSpace(accountTag) == "" && req != nil {
		accountTag = BridgeAccountIDFromContext(req.Context())
	}

	targetURL := req.URL.String()
	targetPath := req.URL.Path
	cloned := req.Clone(req.Context())
	cloned.RequestURI = ""
	if cloned.Header == nil {
		cloned.Header = make(http.Header)
	}

	// Remove any caller-supplied X-Bridge-* control headers (case-insensitively
	// to cover non-canonical header keys preserved by passthrough paths,
	// including X-Bridge-Account-Id and X-Bridge-Header-Order).
	for key := range cloned.Header {
		if isBridgeControlHeaderKey(key) {
			delete(cloned.Header, key)
		}
	}

	cloned.Header.Set(HeaderBridgeTargetURL, targetURL)
	if normalizedProxy != "" {
		cloned.Header.Set(HeaderBridgeProxyURL, normalizedProxy)
	}
	if cfg.authToken != "" {
		cloned.Header.Set(HeaderBridgeAuth, cfg.authToken)
	}
	if tag := sanitizeBridgeAccountTag(accountTag); tag != "" {
		cloned.Header.Set(HeaderBridgeAccountID, tag)
	}
	ApplyRustTLSBridgeHeaderOrder(cloned.Header, targetPath)

	cloned.URL.Scheme = cfg.bridgeURL.Scheme
	cloned.URL.Host = cfg.bridgeURL.Host
	if cfg.basePath != "" {
		if strings.HasPrefix(cloned.URL.Path, "/") {
			cloned.URL.Path = cfg.basePath + cloned.URL.Path
		} else if cloned.URL.Path == "" {
			cloned.URL.Path = cfg.basePath
		} else {
			cloned.URL.Path = cfg.basePath + "/" + cloned.URL.Path
		}
		cloned.URL.RawPath = ""
	}
	cloned.Host = cfg.bridgeURL.Host

	return cloned, true, nil
}

func isBridgeControlHeaderKey(key string) bool {
	const prefix = "x-bridge-"
	trimmed := strings.TrimSpace(key)
	return len(trimmed) >= len(prefix) && strings.EqualFold(trimmed[:len(prefix)], prefix)
}

func sanitizeBridgeAccountTag(accountTag string) string {
	trimmed := strings.TrimSpace(accountTag)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
		return ""
	}
	return trimmed
}

var (
	bridgeHeaderOrderCodexResponses = []string{
		"version",
		"openai-beta",
		"session-id",
		"session_id",
		"thread-id",
		"x-client-request-id",
		"x-codex-window-id",
		"x-codex-turn-metadata",
		"x-codex-turn-state",
		"x-codex-beta-features",
		"accept",
		"content-type",
		"content-encoding",
		"originator",
		"chatgpt-account-id",
		"authorization",
		"user-agent",
	}
	bridgeHeaderOrderCodexModels = []string{
		"authorization",
		"chatgpt-account-id",
		"accept",
		"if-none-match",
		"originator",
		"version",
		"user-agent",
	}
	bridgeHeaderOrderWhamOrReferrals = []string{
		"authorization",
		"chatgpt-account-id",
		"originator",
		"accept",
		"x-openai-fedramp",
		"user-agent",
	}
	bridgeHeaderOrderChatGPTAccount = []string{
		"authorization",
		"chatgpt-account-id",
		"originator",
		"accept",
		"content-type",
		"user-agent",
	}
	bridgeHeaderOrderOAuthToken = []string{
		"content-type",
		"accept",
		"originator",
		"user-agent",
	}
)

func bridgePreferredHeaderOrderForPath(targetPath string) []string {
	trimmed := strings.TrimRight(strings.TrimSpace(targetPath), "/")
	switch {
	case trimmed == "/backend-api/codex/responses" || trimmed == "/backend-api/codex/responses/compact":
		return bridgeHeaderOrderCodexResponses
	case trimmed == "/backend-api/codex/models" || strings.HasPrefix(trimmed, "/backend-api/codex/models/"):
		return bridgeHeaderOrderCodexModels
	case trimmed == "/backend-api/wham" || strings.HasPrefix(trimmed, "/backend-api/wham/") ||
		trimmed == "/backend-api/referrals" || strings.HasPrefix(trimmed, "/backend-api/referrals/"):
		return bridgeHeaderOrderWhamOrReferrals
	case trimmed == "/backend-api/accounts" || strings.HasPrefix(trimmed, "/backend-api/accounts/") ||
		trimmed == "/backend-api/subscriptions" || strings.HasPrefix(trimmed, "/backend-api/subscriptions/") ||
		trimmed == "/backend-api/settings" || strings.HasPrefix(trimmed, "/backend-api/settings/"):
		return bridgeHeaderOrderChatGPTAccount
	case trimmed == "/oauth/token" || strings.HasPrefix(trimmed, "/oauth/token/"):
		return bridgeHeaderOrderOAuthToken
	default:
		return nil
	}
}

func isBridgeStaticHopByHopHeader(lower string) bool {
	switch lower {
	case "connection",
		"keep-alive",
		"proxy-authenticate",
		"proxy-authorization",
		"proxy-connection",
		"te",
		"trailers",
		"transfer-encoding",
		"upgrade":
		return true
	default:
		return false
	}
}

func extractBridgeConnectionTokens(h http.Header) map[string]struct{} {
	var tokens map[string]struct{}
	for key, vals := range h {
		if !strings.EqualFold(strings.TrimSpace(key), "connection") {
			continue
		}
		for _, val := range vals {
			for _, raw := range strings.Split(val, ",") {
				token := strings.ToLower(strings.TrimSpace(raw))
				if token == "" {
					continue
				}
				if tokens == nil {
					tokens = make(map[string]struct{})
				}
				tokens[token] = struct{}{}
			}
		}
	}
	return tokens
}

func hasNonEmptyHeaderValue(vals []string) bool {
	for _, v := range vals {
		if v != "" {
			return true
		}
	}
	return false
}

func buildBridgeHeaderOrder(h http.Header, targetPath string) string {
	if len(h) == 0 {
		return ""
	}
	connTokens := extractBridgeConnectionTokens(h)
	present := make(map[string]struct{}, len(h))
	for key, vals := range h {
		if len(vals) == 0 {
			continue
		}
		lower := strings.ToLower(strings.TrimSpace(key))
		if lower == "" || strings.ContainsAny(lower, ",\r\n") {
			continue
		}
		if lower == "host" || isBridgeControlHeaderKey(lower) || isBridgeStaticHopByHopHeader(lower) {
			continue
		}
		if _, isConnToken := connTokens[lower]; isConnToken {
			continue
		}
		// In Go net/http, Header["User-Agent"] = []string{""} explicitly suppresses
		// User-Agent on the wire (e.g. OAuth authorization_code exchange). Never emit
		// user-agent in X-Bridge-Header-Order when no non-empty User-Agent will be sent.
		if lower == "user-agent" && !hasNonEmptyHeaderValue(vals) {
			continue
		}
		present[lower] = struct{}{}
	}
	if len(present) == 0 {
		return ""
	}

	preferred := bridgePreferredHeaderOrderForPath(targetPath)
	ordered := make([]string, 0, min(len(present), maxBridgeHeaderOrderEntries))
	for _, name := range preferred {
		if len(ordered) >= maxBridgeHeaderOrderEntries {
			break
		}
		if _, ok := present[name]; ok {
			ordered = append(ordered, name)
			delete(present, name)
		}
	}
	if len(present) > 0 && len(ordered) < maxBridgeHeaderOrderEntries {
		extras := make([]string, 0, len(present))
		for name := range present {
			extras = append(extras, name)
		}
		sort.Strings(extras)
		remaining := maxBridgeHeaderOrderEntries - len(ordered)
		if len(extras) > remaining {
			extras = extras[:remaining]
		}
		ordered = append(ordered, extras...)
	}
	return strings.Join(ordered, ",")
}

// ApplyRustTLSBridgeHeaderOrder strips any pre-existing X-Bridge-Header-Order
// header (case-insensitively) and computes a deterministic comma-separated
// lowercase header-order hint from the headers actually present in h for
// targetPath. Safe to re-invoke after downstream header sanitization.
func ApplyRustTLSBridgeHeaderOrder(h http.Header, targetPath string) {
	if h == nil {
		return
	}
	for key := range h {
		if strings.EqualFold(strings.TrimSpace(key), HeaderBridgeHeaderOrder) {
			delete(h, key)
		}
	}
	if order := buildBridgeHeaderOrder(h, targetPath); order != "" {
		h.Set(HeaderBridgeHeaderOrder, order)
	}
}

// GetRustTLSBridgeTransport returns a shared lightweight local-loopback
// http.Transport tuned for talking to the local Rust TLS bridge sidecar.
// Proxy is explicitly disabled and DisableCompression is true so zstd/gzip
// request/response payloads pass through raw.
func GetRustTLSBridgeTransport(responseHeaderTimeout time.Duration) *http.Transport {
	if responseHeaderTimeout < 0 {
		responseHeaderTimeout = 0
	}
	if cached, ok := rustTLSBridgeTransports.Load(responseHeaderTimeout); ok {
		if tr, ok := cached.(*http.Transport); ok && tr != nil {
			return tr
		}
	}

	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   rustTLSBridgeDialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          rustTLSBridgeMaxIdleConns,
		MaxIdleConnsPerHost:   rustTLSBridgeMaxIdleConnsPerHost,
		IdleConnTimeout:       rustTLSBridgeIdleConnTimeout,
		ResponseHeaderTimeout: responseHeaderTimeout,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
	}

	actual, _ := rustTLSBridgeTransports.LoadOrStore(responseHeaderTimeout, transport)
	if tr, ok := actual.(*http.Transport); ok && tr != nil {
		return tr
	}
	return transport
}

// GetRustTLSBridgeClient returns a shared local-loopback http.Client for the
// Rust TLS bridge. Redirects are not followed by Go so an upstream 3xx cannot
// bypass the bridge or proxy.
func GetRustTLSBridgeClient(responseHeaderTimeout time.Duration) *http.Client {
	if responseHeaderTimeout < 0 {
		responseHeaderTimeout = 0
	}
	if cached, ok := rustTLSBridgeClients.Load(responseHeaderTimeout); ok {
		if client, ok := cached.(*http.Client); ok && client != nil {
			return client
		}
	}

	client := &http.Client{
		Transport: GetRustTLSBridgeTransport(responseHeaderTimeout),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	actual, _ := rustTLSBridgeClients.LoadOrStore(responseHeaderTimeout, client)
	if c, ok := actual.(*http.Client); ok && c != nil {
		return c
	}
	return client
}

type rustTLSBridgeRoundTripper struct {
	base                  http.RoundTripper
	proxyURL              string
	responseHeaderTimeout time.Duration
}

func wrapRustTLSBridgeRoundTripper(base http.RoundTripper, proxyURL string, responseHeaderTimeout time.Duration) http.RoundTripper {
	if base == nil {
		return nil
	}
	return &rustTLSBridgeRoundTripper{
		base:                  base,
		proxyURL:              proxyURL,
		responseHeaderTimeout: responseHeaderTimeout,
	}
}

func (t *rustTLSBridgeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	bridgeReq, handled, err := PrepareRustTLSBridgeRequest(req, t.proxyURL)
	if !handled {
		return t.base.RoundTrip(req)
	}
	if err != nil {
		return nil, err
	}
	return GetRustTLSBridgeTransport(t.responseHeaderTimeout).RoundTrip(bridgeReq)
}
