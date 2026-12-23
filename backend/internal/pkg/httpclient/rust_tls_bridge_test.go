package httpclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
