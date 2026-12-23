package repository

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRustTLSBridge_DisabledBypassesBridge(t *testing.T) {
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, "")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "unused-secret")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "")

	svc := NewHTTPUpstream(nil).(*httpUpstreamService)

	req, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		"https://chatgpt.com/backend-api/codex/responses",
		strings.NewReader(`{"model":"gpt-5"}`),
	)
	require.NoError(t, err)
	req.Host = "chatgpt.com"

	resp, handled, err := svc.tryDoRustTLSBridge(req, "http://u:p@198.51.100.1:8080", 1, 1, service.HTTPUpstreamProfileOpenAI)
	require.NoError(t, err)
	require.False(t, handled)
	require.Nil(t, resp)

	// Confirm normal Do still works against a direct HTTP test server when disabled.
	var directHits atomic.Int32
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		require.Empty(t, r.Header.Get(httpclient.HeaderBridgeTargetURL))
		require.Empty(t, r.Header.Get(httpclient.HeaderBridgeAuth))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("direct-ok"))
	}))
	defer directSrv.Close()

	directReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, directSrv.URL+"/v1/responses", nil)
	require.NoError(t, err)
	directResp, err := svc.Do(directReq, "", 1, 1)
	require.NoError(t, err)
	defer func() { _ = directResp.Body.Close() }()
	body, err := io.ReadAll(directResp.Body)
	require.NoError(t, err)
	require.Equal(t, "direct-ok", string(body))
	require.Equal(t, int32(1), directHits.Load())
}

func TestRustTLSBridge_MatchesCodexStreamsSSEAndDoesNotMutateRequest(t *testing.T) {
	rawZstdPayload := []byte("\x28\xb5\x2f\xfd-mock-zstd-body-bytes")
	releaseSecondChunk := make(chan struct{})
	var bridgeHits atomic.Int32

	var bridgeHost string
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridgeHits.Add(1)

		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/backend-api/codex/responses", r.URL.Path)
		require.Equal(t, "foo=bar", r.URL.RawQuery)
		require.Equal(t, bridgeHost, r.Host)

		require.Equal(t, "https://chatgpt.com/backend-api/codex/responses?foo=bar", r.Header.Get(httpclient.HeaderBridgeTargetURL))
		require.Equal(t, "http://proxyuser:proxypass@198.51.100.10:8080", r.Header.Get(httpclient.HeaderBridgeProxyURL))
		require.Equal(t, "secret-bridge-token", r.Header.Get(httpclient.HeaderBridgeAuth))
		require.Equal(t, "sub2api-42", r.Header.Get(httpclient.HeaderBridgeAccountID))
		require.Len(t, r.Header.Values(httpclient.HeaderBridgeAuth), 1)
		require.Len(t, r.Header.Values(httpclient.HeaderBridgeProxyURL), 1)
		require.Len(t, r.Header.Values(httpclient.HeaderBridgeTargetURL), 1)
		require.Len(t, r.Header.Values(httpclient.HeaderBridgeAccountID), 1)

		require.Equal(t, "Bearer test-oauth-token", r.Header.Get("Authorization"))
		require.Equal(t, "codex_cli_rs/0.114.0 (Linux; x86_64)", r.Header.Get("User-Agent"))
		require.Equal(t, "zstd", r.Header.Get("Content-Encoding"))
		require.Empty(t, r.Header.Get("Accept-Encoding"), "DisableCompression must prevent auto Accept-Encoding injection")

		gotBody, readErr := io.ReadAll(r.Body)
		require.NoError(t, readErr)
		require.Equal(t, rawZstdPayload, gotBody)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		require.True(t, ok)

		_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"))
		flusher.Flush()

		<-releaseSecondChunk
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer bridgeSrv.Close()

	parsedBridge, err := url.Parse(bridgeSrv.URL)
	require.NoError(t, err)
	bridgeHost = parsedBridge.Host

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "secret-bridge-token")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "")

	svc := NewHTTPUpstream(nil)
	origURL := "https://chatgpt.com/backend-api/codex/responses?foo=bar"
	req, err := http.NewRequestWithContext(
		service.WithHTTPUpstreamProfile(context.Background(), service.HTTPUpstreamProfileOpenAI),
		http.MethodPost,
		origURL,
		bytes.NewReader(rawZstdPayload),
	)
	require.NoError(t, err)
	req.Host = "chatgpt.com"
	req.Header.Set("Authorization", "Bearer test-oauth-token")
	req.Header.Set("User-Agent", "codex_cli_rs/0.114.0 (Linux; x86_64)")
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("Accept", "text/event-stream")
	// Inject non-canonical spoofed headers to verify sanitization on cloned request only.
	req.Header["x-bridge-auth"] = []string{"spoofed-auth"}
	req.Header["x-bridge-proxy-url"] = []string{"http://evil:9999"}
	req.Header["x-bridge-account-id"] = []string{"spoofed-account"}

	resp, err := svc.Do(req, "http://proxyuser:proxypass@198.51.100.10:8080", 42, 5)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// Verify incremental SSE streaming: first event arrives BEFORE second chunk is released.
	reader := bufio.NewReader(resp.Body)
	firstLine, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n", firstLine)
	blankLine, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "\n", blankLine)

	close(releaseSecondChunk)
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Equal(t, "data: [DONE]\n\n", string(rest))
	require.Equal(t, int32(1), bridgeHits.Load())

	// Verify caller's original request was NEVER mutated (critical for retry/failover).
	require.Equal(t, origURL, req.URL.String())
	require.Equal(t, "https", req.URL.Scheme)
	require.Equal(t, "chatgpt.com", req.URL.Host)
	require.Equal(t, "chatgpt.com", req.Host)
	require.Empty(t, req.Header.Get(httpclient.HeaderBridgeTargetURL))
	require.Empty(t, req.Header.Get(httpclient.HeaderBridgeAuth))
	require.Empty(t, req.Header.Get(httpclient.HeaderBridgeProxyURL))
	require.Empty(t, req.Header.Get(httpclient.HeaderBridgeAccountID))
	require.Equal(t, []string{"spoofed-account"}, req.Header["x-bridge-account-id"])
	require.Equal(t, "Bearer test-oauth-token", req.Header.Get("Authorization"))
	require.Equal(t, "codex_cli_rs/0.114.0 (Linux; x86_64)", req.Header.Get("User-Agent"))
	require.Equal(t, "zstd", req.Header.Get("Content-Encoding"))
}

func TestRustTLSBridge_NonMatchingHostOrPathBypassesBridge(t *testing.T) {
	var bridgeHits atomic.Int32
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridgeHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "secret")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "")

	svc := NewHTTPUpstream(nil).(*httpUpstreamService)

	cases := []struct {
		name string
		url  string
	}{
		{name: "third_party_relay_host", url: "https://relay.example.com/v1/responses"},
		{name: "third_party_with_codex_path", url: "https://relay.example.com/backend-api/codex/responses"},
		{name: "openai_official_api", url: "https://api.openai.com/v1/responses"},
		{name: "chatgpt_trace_probe", url: "https://chatgpt.com/cdn-cgi/trace"},
		{name: "chatgpt_non_codex_prefix_boundary", url: "https://chatgpt.com/backend-api/codex-other/responses"},
		{name: "plain_http_scheme", url: "http://chatgpt.com/backend-api/codex/responses"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, tc.url, strings.NewReader(`{}`))
			require.NoError(t, err)
			resp, handled, err := svc.tryDoRustTLSBridge(req, "", 1, 1, service.HTTPUpstreamProfileOpenAI)
			require.NoError(t, err)
			require.False(t, handled)
			require.Nil(t, resp)
		})
	}
	require.Equal(t, int32(0), bridgeHits.Load())
}

func TestRustTLSBridge_DirectProxySocks5UpgradeAndFailFast(t *testing.T) {
	var lastProxyHeader atomic.Value
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastProxyHeader.Store(r.Header.Get(httpclient.HeaderBridgeProxyURL))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "secret")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "")

	svc := NewHTTPUpstream(nil)

	// 1. Direct (empty proxy) strips any spoofed X-Bridge-Proxy-URL header.
	reqDirect, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	require.NoError(t, err)
	reqDirect.Header["x-bridge-proxy-url"] = []string{"http://spoof:9999"}
	resp, err := svc.Do(reqDirect, "", 1, 1)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, "", lastProxyHeader.Load())

	// 2. socks5:// upgrades to socks5h:// for remote DNS resolution.
	reqSocks, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err = svc.Do(reqSocks, "socks5://u:p@198.51.100.2:1080", 1, 1)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, "socks5h://u:p@198.51.100.2:1080", lastProxyHeader.Load())

	// 3. Invalid proxy URL fails fast instead of falling back to direct.
	reqBadProxy, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err = svc.Do(reqBadProxy, "ftp://invalid-proxy:21", 1, 1)
	require.Error(t, err)
	require.Nil(t, resp)
}

func TestRustTLSBridge_DoWithTLSRoutesThroughBridge(t *testing.T) {
	var bridgeHits atomic.Int32
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridgeHits.Add(1)
		require.Equal(t, "https://chatgpt.com/backend-api/codex/responses", r.Header.Get(httpclient.HeaderBridgeTargetURL))
		require.Equal(t, "tls-test-secret", r.Header.Get(httpclient.HeaderBridgeAuth))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("bridged-tls-ok"))
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "tls-test-secret")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "")

	svc := NewHTTPUpstream(nil)
	req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	require.NoError(t, err)

	resp, err := svc.DoWithTLS(req, "", 1, 1, &tlsfingerprint.Profile{Name: "custom-profile"})
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "bridged-tls-ok", string(body))
	require.Equal(t, int32(1), bridgeHits.Load())
}

func TestRustTLSBridge_CustomHostsPathPrefixesAndHeaderTimeout(t *testing.T) {
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backend-api/wham/slow" {
			time.Sleep(1500 * time.Millisecond)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("custom-ok"))
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "custom-secret")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com,*.example.test")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex,/backend-api/wham")

	cfg := &config.Config{}
	cfg.Gateway.OpenAIResponseHeaderTimeout = 1
	svc := NewHTTPUpstream(cfg)

	req, err := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/wham/usage", nil)
	require.NoError(t, err)
	resp, err := svc.Do(req, "", 1, 1)
	require.NoError(t, err)
	_ = resp.Body.Close()

	// Wildcard host match works.
	reqWildcard, err := http.NewRequest(http.MethodGet, "https://api.example.test/backend-api/codex/models", nil)
	require.NoError(t, err)
	resp, err = svc.Do(reqWildcard, "", 1, 1)
	require.NoError(t, err)
	_ = resp.Body.Close()

	// ResponseHeaderTimeout from OpenAI profile settings is honored.
	reqSlow, err := http.NewRequestWithContext(
		service.WithHTTPUpstreamProfile(context.Background(), service.HTTPUpstreamProfileOpenAI),
		http.MethodGet,
		"https://chatgpt.com/backend-api/wham/slow",
		nil,
	)
	require.NoError(t, err)
	resp, err = svc.Do(reqSlow, "", 1, 1)
	require.Error(t, err)
	require.Nil(t, resp)
}

func TestRustTLSBridge_AccountIDIsolationAndSpoofSanitization(t *testing.T) {
	var seenAccountTags []string
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.LessOrEqual(t, len(r.Header.Values(httpclient.HeaderBridgeAccountID)), 1)
		seenAccountTags = append(seenAccountTags, r.Header.Get(httpclient.HeaderBridgeAccountID))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "acct-iso-secret")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "")

	svc := NewHTTPUpstream(nil)
	const sharedProxy = "socks5://u:p@198.51.100.33:1080"

	// 1. Account 101 via Do (no ChatGPT-Account-Id, spoofed x-bridge-account-id overwritten).
	req1, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	require.NoError(t, err)
	req1.Header["x-bridge-account-id"] = []string{"spoof-1"}
	resp1, err := svc.Do(req1, sharedProxy, 101, 2)
	require.NoError(t, err)
	_ = resp1.Body.Close()

	// 2. Account 202 via DoWithTLS on the same proxy gets its own distinct sub2api-<id> tag.
	req2, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	require.NoError(t, err)
	req2.Header.Set(httpclient.HeaderBridgeAccountID, "spoof-2")
	resp2, err := svc.DoWithTLS(req2, sharedProxy, 202, 2, &tlsfingerprint.Profile{Name: "custom-profile"})
	require.NoError(t, err)
	_ = resp2.Body.Close()

	// 3. Account 0 strips spoofed X-Bridge-Account-Id and omits the header.
	req3, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	require.NoError(t, err)
	req3.Header["x-bridge-account-id"] = []string{"spoof-zero"}
	resp3, err := svc.Do(req3, sharedProxy, 0, 1)
	require.NoError(t, err)
	_ = resp3.Body.Close()

	require.Equal(t, []string{"sub2api-101", "sub2api-202", ""}, seenAccountTags)
}
