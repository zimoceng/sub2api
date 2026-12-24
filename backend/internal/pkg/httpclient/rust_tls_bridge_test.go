package httpclient

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRustTLSBridge_SharedHTTPClientRoutesCodexModelsAndBypassesOthers(t *testing.T) {
	var bridgeHits atomic.Int32
	var bridgeHost string

	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridgeHits.Add(1)
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/backend-api/codex/models", r.URL.Path)
		require.Equal(t, "client_version=0.114.0", r.URL.RawQuery)
		require.Equal(t, bridgeHost, r.Host)
		require.Equal(t, "https://chatgpt.com/backend-api/codex/models?client_version=0.114.0", r.Header.Get(HeaderBridgeTargetURL))
		require.Equal(t, "http://u:p@198.51.100.5:8080", r.Header.Get(HeaderBridgeProxyURL))
		require.Equal(t, "models-secret", r.Header.Get(HeaderBridgeAuth))
		require.Equal(t, "Bearer models-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"models":[]}`))
	}))
	defer bridgeSrv.Close()

	parsedBridge, err := url.Parse(bridgeSrv.URL)
	require.NoError(t, err)
	bridgeHost = parsedBridge.Host

	t.Setenv(EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(EnvOpenAIRustTLSBridgeAuth, "models-secret")
	t.Setenv(EnvOpenAIRustTLSBridgeHosts, "")
	t.Setenv(EnvOpenAIRustTLSBridgePathPrefix, "")

	client, err := GetClient(Options{
		ProxyURL:              "http://u:p@198.51.100.5:8080",
		Timeout:               5 * time.Second,
		ResponseHeaderTimeout: 3 * time.Second,
	})
	require.NoError(t, err)

	origURL := "https://chatgpt.com/backend-api/codex/models?client_version=0.114.0"
	req, err := http.NewRequest(http.MethodGet, origURL, nil)
	require.NoError(t, err)
	req.Host = "chatgpt.com"
	req.Header.Set("Authorization", "Bearer models-token")

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, `{"models":[]}`, string(body))
	require.Equal(t, int32(1), bridgeHits.Load())

	// Original request must remain untouched.
	require.Equal(t, origURL, req.URL.String())
	require.Equal(t, "chatgpt.com", req.Host)
	require.Empty(t, req.Header.Get(HeaderBridgeTargetURL))
	require.Empty(t, req.Header.Get(HeaderBridgeAuth))
	require.Empty(t, req.Header.Get(HeaderBridgeProxyURL))

	// Non-matching path on chatgpt.com does not route to the bridge.
	nonMatchReq, err := http.NewRequest(http.MethodGet, "https://chatgpt.com/cdn-cgi/trace", nil)
	require.NoError(t, err)
	cloned, handled, err := PrepareRustTLSBridgeRequest(nonMatchReq, "")
	require.NoError(t, err)
	require.False(t, handled)
	require.Nil(t, cloned)
}

func TestRustTLSBridge_SanitizesSpoofedBridgeAccountIDAndSetsExplicitTag(t *testing.T) {
	t.Setenv(EnvOpenAIRustTLSBridgeURL, "http://127.0.0.1:8090")
	t.Setenv(EnvOpenAIRustTLSBridgeAuth, "bridge-secret")
	t.Setenv(EnvOpenAIRustTLSBridgeHosts, "")
	t.Setenv(EnvOpenAIRustTLSBridgePathPrefix, "")

	req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
	require.NoError(t, err)
	req.Header["x-bridge-account-id"] = []string{"spoofed-lower"}
	req.Header.Add(HeaderBridgeAccountID, "spoofed-canonical")
	req.Header["x-bridge-custom"] = []string{"spoofed-custom"}
	req.Header["x-bridge-auth"] = []string{"spoofed-auth"}
	req.Header.Set("Authorization", "Bearer keep-me")

	// Without an explicit account tag, all spoofed X-Bridge-* headers are stripped.
	clonedNoTag, handled, err := PrepareRustTLSBridgeRequest(req, "socks5://u:p@198.51.100.8:1080")
	require.NoError(t, err)
	require.True(t, handled)
	require.Empty(t, clonedNoTag.Header.Values(HeaderBridgeAccountID))
	require.Empty(t, clonedNoTag.Header["x-bridge-account-id"])
	require.Empty(t, clonedNoTag.Header["x-bridge-custom"])
	require.Equal(t, []string{"bridge-secret"}, clonedNoTag.Header.Values(HeaderBridgeAuth))
	require.Equal(t, "socks5h://u:p@198.51.100.8:1080", clonedNoTag.Header.Get(HeaderBridgeProxyURL))
	require.Equal(t, "Bearer keep-me", clonedNoTag.Header.Get("Authorization"))

	// With an explicit internal account tag, spoofed headers are stripped first
	// and only the sanitized internal X-Bridge-Account-Id is attached.
	clonedWithTag, handled, err := PrepareRustTLSBridgeRequestWithAccountTag(req, "", "  sub2api-77  ")
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, []string{"sub2api-77"}, clonedWithTag.Header.Values(HeaderBridgeAccountID))
	require.Empty(t, clonedWithTag.Header["x-bridge-account-id"])
	require.Empty(t, clonedWithTag.Header["x-bridge-custom"])

	// CRLF-containing tag is safely ignored rather than injected.
	clonedBadTag, handled, err := PrepareRustTLSBridgeRequestWithAccountTag(req, "", "sub2api-77\r\nX-Injected: 1")
	require.NoError(t, err)
	require.True(t, handled)
	require.Empty(t, clonedBadTag.Header.Values(HeaderBridgeAccountID))

	// Original caller request headers remain untouched.
	require.Equal(t, []string{"spoofed-lower"}, req.Header["x-bridge-account-id"])
	require.Equal(t, []string{"spoofed-custom"}, req.Header["x-bridge-custom"])
}

func TestRustTLSBridge_SharedHTTPClientRoutesCodexPATWhoami(t *testing.T) {
	var bridgeHits atomic.Int32
	var bridgeHost string

	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridgeHits.Add(1)
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/api/accounts/v1/user-auth-credential/whoami", r.URL.Path)
		require.Equal(t, bridgeHost, r.Host)
		require.Equal(t, "https://auth.openai.com/api/accounts/v1/user-auth-credential/whoami", r.Header.Get(HeaderBridgeTargetURL))
		require.Equal(t, "socks5h://pat:pass@198.51.100.9:1080", r.Header.Get(HeaderBridgeProxyURL))
		require.Equal(t, "whoami-secret", r.Header.Get(HeaderBridgeAuth))
		require.Empty(t, r.Header.Values(HeaderBridgeAccountID), "spoofed X-Bridge-Account-Id must be stripped")
		require.Equal(t, "Bearer at-test-pat-token", r.Header.Get("Authorization"))
		require.Equal(t, "application/json", r.Header.Get("Accept"))
		require.Equal(t, "codex_cli_rs", r.Header.Get("originator"))
		require.Empty(t, r.Header.Get("Accept-Encoding"))

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"email":"pat@example.com","chatgpt_account_id":"acct-pat"}`))
	}))
	defer bridgeSrv.Close()

	parsedBridge, err := url.Parse(bridgeSrv.URL)
	require.NoError(t, err)
	bridgeHost = parsedBridge.Host

	t.Setenv(EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(EnvOpenAIRustTLSBridgeAuth, "whoami-secret")
	t.Setenv(EnvOpenAIRustTLSBridgeHosts, "chatgpt.com,auth.openai.com")
	t.Setenv(EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex,/oauth/token,/api/accounts/v1/user-auth-credential/whoami")

	client, err := GetClient(Options{
		ProxyURL:              "socks5://pat:pass@198.51.100.9:1080",
		Timeout:               5 * time.Second,
		ResponseHeaderTimeout: 3 * time.Second,
	})
	require.NoError(t, err)

	origURL := "https://auth.openai.com/api/accounts/v1/user-auth-credential/whoami"
	req, err := http.NewRequest(http.MethodGet, origURL, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer at-test-pat-token")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("originator", "codex_cli_rs")
	req.Header["x-bridge-account-id"] = []string{"spoofed-pat-tag"}

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, `{"email":"pat@example.com","chatgpt_account_id":"acct-pat"}`, string(body))
	require.Equal(t, int32(1), bridgeHits.Load())

	// Original request must remain untouched.
	require.Equal(t, origURL, req.URL.String())
	require.Empty(t, req.Header.Get(HeaderBridgeTargetURL))
	require.Equal(t, []string{"spoofed-pat-tag"}, req.Header["x-bridge-account-id"])
}

func TestRustTLSBridge_ContextBridgeAccountIDPropagationAndSpoofSanitization(t *testing.T) {
	require.Empty(t, BridgeAccountIDFromContext(nil))
	require.Empty(t, BridgeAccountIDFromContext(context.Background()))

	ctxWithTag := WithBridgeAccountID(context.Background(), "  sub2api-42  ")
	require.Equal(t, "sub2api-42", BridgeAccountIDFromContext(ctxWithTag))

	// Invalid CRLF tag is ignored and does not overwrite valid context tag.
	require.Equal(t, "sub2api-42", BridgeAccountIDFromContext(WithBridgeAccountID(ctxWithTag, "sub2api-99\r\nX-Injected: 1")))
	require.Empty(t, BridgeAccountIDFromContext(WithBridgeAccountID(nil, "bad\ntag")))

	var gotTags []string
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.LessOrEqual(t, len(r.Header.Values(HeaderBridgeAccountID)), 1)
		gotTags = append(gotTags, r.Header.Get(HeaderBridgeAccountID))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer bridgeSrv.Close()

	t.Setenv(EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(EnvOpenAIRustTLSBridgeAuth, "ctx-tag-secret")
	t.Setenv(EnvOpenAIRustTLSBridgeHosts, "chatgpt.com")
	t.Setenv(EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex")

	// 1. Shared httpclient.GetClient picks up BridgeAccountIDFromContext and strips spoofed header.
	client, err := GetClient(Options{Timeout: 5 * time.Second, ResponseHeaderTimeout: 3 * time.Second})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctxWithTag, http.MethodGet, "https://chatgpt.com/backend-api/codex/models", nil)
	require.NoError(t, err)
	req.Header["x-bridge-account-id"] = []string{"spoofed-tag"}
	resp, err := client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	// 2. Explicit accountTag overrides context tag when both are present.
	explicitReq, err := http.NewRequestWithContext(ctxWithTag, http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
	require.NoError(t, err)
	clonedExplicit, handled, err := PrepareRustTLSBridgeRequestWithAccountTag(explicitReq, "", "sub2api-99")
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, "sub2api-99", clonedExplicit.Header.Get(HeaderBridgeAccountID))

	require.Equal(t, []string{"sub2api-42"}, gotTags)
}

func TestRustTLSBridge_SharedHTTPClientDoesNotFollowRedirectsOutOfBridge(t *testing.T) {
	var outsideHits atomic.Int32
	outsideSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outsideHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("leaked-direct"))
	}))
	defer outsideSrv.Close()

	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", outsideSrv.URL+"/escape")
		w.WriteHeader(http.StatusFound)
	}))
	defer bridgeSrv.Close()

	t.Setenv(EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(EnvOpenAIRustTLSBridgeAuth, "redir-secret")
	t.Setenv(EnvOpenAIRustTLSBridgeHosts, "chatgpt.com")
	t.Setenv(EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex")

	client, err := GetClient(Options{Timeout: 5 * time.Second, ResponseHeaderTimeout: 3 * time.Second})
	require.NoError(t, err)

	// Bridged request MUST NOT follow 3xx out of the bridge.
	req, err := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/codex/models", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	require.Zero(t, outsideHits.Load(), "bridged 3xx must never follow redirect out of Rust TLS bridge")

	// Non-bridged plain HTTP request MUST still follow ordinary redirects.
	plainRedirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/done", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok-followed"))
	}))
	defer plainRedirSrv.Close()

	plainReq, err := http.NewRequest(http.MethodGet, plainRedirSrv.URL+"/start", nil)
	require.NoError(t, err)
	plainResp, err := client.Do(plainReq)
	require.NoError(t, err)
	plainBody, err := io.ReadAll(plainResp.Body)
	require.NoError(t, err)
	_ = plainResp.Body.Close()
	require.Equal(t, http.StatusOK, plainResp.StatusCode)
	require.Equal(t, "ok-followed", string(plainBody))
}

func TestRustTLSBridge_HeaderOrderHintsAcrossAll5EndpointClasses(t *testing.T) {
	t.Setenv(EnvOpenAIRustTLSBridgeURL, "http://127.0.0.1:8090/bridge")
	t.Setenv(EnvOpenAIRustTLSBridgeAuth, "order-secret")
	t.Setenv(EnvOpenAIRustTLSBridgeHosts, "chatgpt.com,auth.openai.com")
	t.Setenv(
		EnvOpenAIRustTLSBridgePathPrefix,
		"/backend-api/codex,/backend-api/wham,/backend-api/referrals,/backend-api/accounts,/backend-api/subscriptions,/backend-api/settings,/oauth/token,/api/accounts/v1/user-auth-credential/whoami",
	)

	cases := []struct {
		name      string
		method    string
		targetURL string
		headers   http.Header
		wantOrder string
	}{
		{
			name:      "codex_responses_full_and_extra_custom",
			method:    http.MethodPost,
			targetURL: "https://chatgpt.com/backend-api/codex/responses",
			headers: http.Header{
				"User-Agent":             {"codex_cli_rs/0.179.0"},
				"Authorization":          {"Bearer tok"},
				"Chatgpt-Account-Id":     {"acct-1"},
				"Originator":             {"codex_cli_rs"},
				"Content-Encoding":       {"zstd"},
				"Content-Type":           {"application/json"},
				"Accept":                 {"text/event-stream"},
				"X-Codex-Beta-Features":  {"f1"},
				"X-Codex-Turn-State":     {"ts-1"},
				"X-Codex-Turn-Metadata":  {`{"k":"v"}`},
				"X-Codex-Window-Id":      {"win:0"},
				"X-Client-Request-Id":    {"req-1"},
				"Thread-Id":              {"thr-1"},
				"session_id":             {"legacy-sid"},
				"Session-Id":             {"sid-1"},
				"Openai-Beta":            {"responses=experimental"},
				"Version":                {"0.179.0"},
				"X-Zebra-Custom":         {"z"},
				"X-Alpha-Custom":         {"a"},
				"X-Codex-Parent-Thread":  {"p"},
				"Connection":             {"keep-alive, X-Custom-Hop"},
				"Keep-Alive":             {"timeout=5"},
				"X-Custom-Hop":           {"hop-val"},
				"Host":                   {"chatgpt.com"},
				"Te":                     {"trailers"},
				"Transfer-Encoding":      {"chunked"},
				"Proxy-Authorization":    {"Basic secret"},
				"x-bridge-header-order":  {"spoofed-order"},
				"X-Bridge-Header-Order":  {"spoofed-canonical"},
				"x-bridge-account-id":    {"spoofed-acct"},
			},
			wantOrder: "version,openai-beta,session-id,session_id,thread-id,x-client-request-id,x-codex-window-id,x-codex-turn-metadata,x-codex-turn-state,x-codex-beta-features,accept,content-type,content-encoding,originator,chatgpt-account-id,authorization,user-agent,x-alpha-custom,x-codex-parent-thread,x-zebra-custom",
		},
		{
			name:      "codex_responses_compact_subset_never_fabricates_missing",
			method:    http.MethodPost,
			targetURL: "https://chatgpt.com/backend-api/codex/responses/compact",
			headers: http.Header{
				"User-Agent":    {"codex_cli_rs/0.179.0"},
				"Authorization": {"Bearer tok"},
				"Content-Type":  {"application/json"},
				"Accept":        {"application/json"},
				"Version":       {"0.179.0"},
			},
			wantOrder: "version,accept,content-type,authorization,user-agent",
		},
		{
			name:      "codex_models",
			method:    http.MethodGet,
			targetURL: "https://chatgpt.com/backend-api/codex/models?client_version=0.179.0",
			headers: http.Header{
				"User-Agent":         {"codex_cli_rs/0.179.0"},
				"Version":            {"0.179.0"},
				"Originator":         {"codex_cli_rs"},
				"If-None-Match":      {`"etag-1"`},
				"Accept":             {"application/json"},
				"Chatgpt-Account-Id": {"acct-1"},
				"Authorization":      {"Bearer tok"},
			},
			wantOrder: "authorization,chatgpt-account-id,accept,if-none-match,originator,version,user-agent",
		},
		{
			name:      "wham_usage",
			method:    http.MethodGet,
			targetURL: "https://chatgpt.com/backend-api/wham/usage",
			headers: http.Header{
				"User-Agent":         {"codex_cli_rs/0.179.0"},
				"X-Openai-Fedramp":   {"true"},
				"Accept":             {"application/json"},
				"Originator":         {"codex_cli_rs"},
				"Chatgpt-Account-Id": {"acct-1"},
				"Authorization":      {"Bearer tok"},
			},
			wantOrder: "authorization,chatgpt-account-id,originator,accept,x-openai-fedramp,user-agent",
		},
		{
			name:      "referrals_eligibility_subset",
			method:    http.MethodGet,
			targetURL: "https://chatgpt.com/backend-api/referrals/invite/eligibility",
			headers: http.Header{
				"User-Agent":         {"codex_cli_rs/0.179.0"},
				"Accept":             {"application/json"},
				"Originator":         {"codex_cli_rs"},
				"Chatgpt-Account-Id": {"acct-1"},
				"Authorization":      {"Bearer tok"},
			},
			wantOrder: "authorization,chatgpt-account-id,originator,accept,user-agent",
		},
		{
			name:      "accounts_check",
			method:    http.MethodGet,
			targetURL: "https://chatgpt.com/backend-api/accounts/check/v4-2023-04-27",
			headers: http.Header{
				"User-Agent":         {"codex_cli_rs/0.179.0"},
				"Accept":             {"application/json"},
				"Originator":         {"codex_cli_rs"},
				"Chatgpt-Account-Id": {"acct-1"},
				"Authorization":      {"Bearer tok"},
			},
			wantOrder: "authorization,chatgpt-account-id,originator,accept,user-agent",
		},
		{
			name:      "subscriptions",
			method:    http.MethodGet,
			targetURL: "https://chatgpt.com/backend-api/subscriptions?account_id=acct-1",
			headers: http.Header{
				"User-Agent":         {"codex_cli_rs/0.179.0"},
				"Accept":             {"application/json"},
				"Originator":         {"codex_cli_rs"},
				"Chatgpt-Account-Id": {"acct-1"},
				"Authorization":      {"Bearer tok"},
			},
			wantOrder: "authorization,chatgpt-account-id,originator,accept,user-agent",
		},
		{
			name:      "settings_patch",
			method:    http.MethodPatch,
			targetURL: "https://chatgpt.com/backend-api/settings/account_user_setting",
			headers: http.Header{
				"User-Agent":         {"codex_cli_rs/0.179.0"},
				"Content-Type":       {"application/json"},
				"Accept":             {"application/json"},
				"Originator":         {"codex_cli_rs"},
				"Chatgpt-Account-Id": {"acct-1"},
				"Authorization":      {"Bearer tok"},
			},
			wantOrder: "authorization,chatgpt-account-id,originator,accept,content-type,user-agent",
		},
		{
			name:      "oauth_token_refresh",
			method:    http.MethodPost,
			targetURL: "https://auth.openai.com/oauth/token",
			headers: http.Header{
				"User-Agent":   {"codex_cli_rs/0.179.0"},
				"originator":   {"codex_cli_rs"},
				"Content-Type": {"application/json"},
			},
			wantOrder: "content-type,originator,user-agent",
		},
		{
			name:      "oauth_token_exchange_omits_suppressed_empty_user_agent",
			method:    http.MethodPost,
			targetURL: "https://auth.openai.com/oauth/token",
			headers: http.Header{
				"Content-Type": {"application/x-www-form-urlencoded"},
				"User-Agent":   {""},
			},
			wantOrder: "content-type",
		},
		{
			name:      "other_endpoint_deterministic_alpha_order",
			method:    http.MethodGet,
			targetURL: "https://auth.openai.com/api/accounts/v1/user-auth-credential/whoami",
			headers: http.Header{
				"originator":    {"codex_cli_rs"},
				"Authorization": {"Bearer pat"},
				"Accept":        {"application/json"},
			},
			wantOrder: "accept,authorization,originator",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, tc.targetURL, nil)
			require.NoError(t, err)
			for k, vals := range tc.headers {
				req.Header[k] = append([]string(nil), vals...)
			}
			origSpoofLower := append([]string(nil), req.Header["x-bridge-header-order"]...)

			cloned, handled, err := PrepareRustTLSBridgeRequestWithAccountTag(req, "", "sub2api-5")
			require.NoError(t, err)
			require.True(t, handled)
			require.Equal(t, []string{tc.wantOrder}, cloned.Header.Values(HeaderBridgeHeaderOrder))
			require.Empty(t, cloned.Header["x-bridge-header-order"], "non-canonical spoofed X-Bridge-Header-Order must be stripped")
			if len(origSpoofLower) > 0 {
				require.Equal(t, origSpoofLower, req.Header["x-bridge-header-order"], "caller request must not be mutated")
			}
		})
	}
}

func TestRustTLSBridge_HeaderOrderDeduplicatesCapsAt64AndRefreshes(t *testing.T) {
	t.Setenv(EnvOpenAIRustTLSBridgeURL, "http://127.0.0.1:8090")
	t.Setenv(EnvOpenAIRustTLSBridgeAuth, "cap-secret")
	t.Setenv(EnvOpenAIRustTLSBridgeHosts, "chatgpt.com")
	t.Setenv(EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex")

	req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
	require.NoError(t, err)
	// Duplicate non-canonical keys for authorization + 70 extra custom headers.
	req.Header["authorization"] = []string{"Bearer dup1"}
	req.Header["Authorization"] = []string{"Bearer dup2"}
	req.Header.Set("Version", "0.179.0")
	req.Header.Set("User-Agent", "codex_cli_rs/0.179.0")
	for i := 0; i < 70; i++ {
		req.Header.Set(fmt.Sprintf("X-Extra-%02d", i), "v")
	}

	cloned, handled, err := PrepareRustTLSBridgeRequestWithAccountTag(req, "", "sub2api-9")
	require.NoError(t, err)
	require.True(t, handled)

	parts := strings.Split(cloned.Header.Get(HeaderBridgeHeaderOrder), ",")
	require.Len(t, parts, maxBridgeHeaderOrderEntries)
	require.Equal(t, []string{"version", "authorization", "user-agent"}, parts[:3])
	require.Equal(t, "x-extra-00", parts[3])
	require.Equal(t, "x-extra-60", parts[63])

	// Verify deduplication: every entry must be unique.
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		_, dup := seen[p]
		require.False(t, dup, "duplicate entry in X-Bridge-Header-Order: %s", p)
		seen[p] = struct{}{}
	}

	// Verify ApplyRustTLSBridgeHeaderOrder refreshes cleanly after mutating headers.
	h := http.Header{
		"Origin":                {"https://chatgpt.com"},
		"Authorization":         {"Bearer tok"},
		"x-bridge-header-order": {"stale-value"},
	}
	ApplyRustTLSBridgeHeaderOrder(h, "/backend-api/accounts/check")
	require.Equal(t, "authorization,origin", h.Get(HeaderBridgeHeaderOrder))
	h.Del("Origin")
	h.Set("Originator", "codex_cli_rs")
	h.Set("Accept", "application/json")
	h.Set("User-Agent", "codex_cli_rs/0.179.0")
	ApplyRustTLSBridgeHeaderOrder(h, "/backend-api/accounts/check")
	require.Equal(t, []string{"authorization,originator,accept,user-agent"}, h.Values(HeaderBridgeHeaderOrder))
	require.Empty(t, h["x-bridge-header-order"])

	// Empty header map must not emit an empty X-Bridge-Header-Order header.
	emptyReq, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
	require.NoError(t, err)
	emptyCloned, handled, err := PrepareRustTLSBridgeRequestWithAccountTag(emptyReq, "", "")
	require.NoError(t, err)
	require.True(t, handled)
	require.Empty(t, emptyCloned.Header.Values(HeaderBridgeHeaderOrder))
}
