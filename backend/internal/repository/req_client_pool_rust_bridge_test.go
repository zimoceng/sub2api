package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestCreatePrivacyReqClient_RoutesThroughRustTLSBridgeWithoutFirefoxNoise(t *testing.T) {
	var hits atomic.Int32
	wantUA := service.CodexCanonicalUserAgent()

	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		require.Equal(t, "privacy-secret", r.Header.Get(httpclient.HeaderBridgeAuth))
		require.Equal(t, "socks5h://u:p@198.51.100.44:1080", r.Header.Get(httpclient.HeaderBridgeProxyURL))
		require.Equal(t, wantUA, r.Header.Get("User-Agent"))
		require.Empty(t, r.Header.Get("Accept-Encoding"), "bridge transport must not send auto Accept-Encoding")
		require.Empty(t, r.Header.Get("Accept-Language"), "must not inject Firefox Accept-Language")
		require.Empty(t, r.Header.Get("Sec-Fetch-Site"), "must not inject Firefox sec-fetch-*")
		require.Empty(t, r.Header.Get("Sec-Fetch-Mode"))
		require.Empty(t, r.Header.Get("Sec-Fetch-Dest"))
		require.Empty(t, r.Header.Get("Origin"))
		require.Empty(t, r.Header.Get("Referer"))

		// Return gzip-encoded JSON to confirm decompression works seamlessly with req/v3 SetSuccessResult.
		var gzBuf bytes.Buffer
		gw := gzip.NewWriter(&gzBuf)
		_, err := gw.Write([]byte(`{"plan_type":"plus","ok":true}`))
		require.NoError(t, err)
		require.NoError(t, gw.Close())
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(gzBuf.Bytes())
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "privacy-secret")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex,/backend-api/wham,/backend-api/accounts,/backend-api/subscriptions,/backend-api/settings")
	t.Setenv(EnvOpenAIPrivacyKeepFirefox, "")

	client, err := CreatePrivacyReqClient("socks5://u:p@198.51.100.44:1080")
	require.NoError(t, err)

	for _, target := range []string{
		"https://chatgpt.com/backend-api/wham/usage",
		"https://chatgpt.com/backend-api/accounts/check/v4-2023-04-27",
		"https://chatgpt.com/backend-api/subscriptions?account_id=acct-1",
		"https://chatgpt.com/backend-api/settings/account_user_setting?feature=training_allowed&value=false",
	} {
		var result map[string]any
		resp, reqErr := client.R().
			SetContext(context.Background()).
			SetHeader("User-Agent", wantUA).
			SetHeader("Authorization", "Bearer test-token").
			SetSuccessResult(&result).
			Get(target)
		require.NoError(t, reqErr, target)
		require.True(t, resp.IsSuccessState(), target)
		require.Equal(t, "plus", result["plan_type"], target)
	}
	require.Equal(t, int32(4), hits.Load())

	// Invalid proxy fails fast before hitting the bridge.
	_, err = CreatePrivacyReqClient("http://[oauth-initial-proxy-unavailable")
	require.Error(t, err)
}

func TestCreatePrivacyReqClient_KeepFirefoxStillBridgesWhamCleanly(t *testing.T) {
	var bridgeHits atomic.Int32
	wantUA := service.CodexCanonicalUserAgent()

	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridgeHits.Add(1)
		require.Equal(t, "/backend-api/wham/usage", r.URL.Path)
		require.Equal(t, wantUA, r.Header.Get("User-Agent"))
		require.Empty(t, r.Header.Get("Accept-Language"), "wham/* must strip Firefox Accept-Language even under KEEP_FIREFOX")
		require.Empty(t, r.Header.Get("Sec-Fetch-Site"))
		require.Empty(t, r.Header.Get("Accept-Encoding"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"plan_type":"pro"}`)
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "keepff-secret")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/wham,/backend-api/accounts")
	t.Setenv(EnvOpenAIPrivacyKeepFirefox, "true")

	client, err := CreatePrivacyReqClient("")
	require.NoError(t, err)

	var result map[string]any
	resp, err := client.R().
		SetHeader("User-Agent", wantUA).
		SetHeader("Authorization", "Bearer test-token").
		SetSuccessResult(&result).
		Get("https://chatgpt.com/backend-api/wham/usage")
	require.NoError(t, err)
	require.True(t, resp.IsSuccessState())
	require.Equal(t, "pro", result["plan_type"])
	require.Equal(t, int32(1), bridgeHits.Load())

	// Non-wham paths keep Firefox impersonation (checked by hitting local plain HTTP test server).
	var nonWhamUA, nonWhamSecFetch string
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonWhamUA = r.Header.Get("User-Agent")
		nonWhamSecFetch = r.Header.Get("Sec-Fetch-Dest")
		w.WriteHeader(http.StatusOK)
	}))
	defer localSrv.Close()

	_, err = client.R().Get(localSrv.URL + "/backend-api/accounts/check")
	require.NoError(t, err)
	require.Contains(t, nonWhamUA, "Firefox", "non-wham path should preserve Firefox impersonation when KEEP_FIREFOX=true")
	require.NotEmpty(t, nonWhamSecFetch)
	require.Equal(t, int32(1), bridgeHits.Load())
}

func TestProxyProbeService_ParseIPAPIExtractsTimezone(t *testing.T) {
	svc := &proxyProbeService{}
	body := []byte(`{"status":"success","query":"198.51.100.77","city":"Ashburn","region":"VA","regionName":"Virginia","country":"United States","countryCode":"US","timezone":"America/New_York"}`)

	info, latency, err := svc.parseIPAPI(body, 42)
	require.NoError(t, err)
	require.Equal(t, int64(42), latency)
	require.Equal(t, "198.51.100.77", info.IP)
	require.Equal(t, "Ashburn", info.City)
	require.Equal(t, "Virginia", info.Region)
	require.Equal(t, "US", info.CountryCode)
	require.Equal(t, "America/New_York", info.Timezone)
}

func TestCreatePrivacyReqClient_PropagatesBridgeAccountIDFromContext(t *testing.T) {
	var seenTags []string
	wantUA := service.CodexCanonicalUserAgent()

	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenTags = append(seenTags, r.Header.Get(httpclient.HeaderBridgeAccountID))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "privacy-pool-secret")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/wham,/backend-api/accounts,/backend-api/subscriptions,/backend-api/settings")
	t.Setenv(EnvOpenAIPrivacyKeepFirefox, "")

	client, err := CreatePrivacyReqClient("socks5://u:p@198.51.100.45:1080")
	require.NoError(t, err)

	ctx := httpclient.WithBridgeAccountID(context.Background(), "sub2api-77")
	targets := []string{
		"https://chatgpt.com/backend-api/wham/usage",
		"https://chatgpt.com/backend-api/accounts/check/v4-2023-04-27",
		"https://chatgpt.com/backend-api/subscriptions?account_id=acct-77",
		"https://chatgpt.com/backend-api/settings/account_user_setting?feature=training_allowed&value=false",
	}
	for _, target := range targets {
		resp, reqErr := client.R().
			SetContext(ctx).
			SetHeader("User-Agent", wantUA).
			SetHeader("Authorization", "Bearer tok-77").
			Get(target)
		require.NoError(t, reqErr, target)
		require.True(t, resp.IsSuccessState(), target)
	}
	require.Equal(t, []string{"sub2api-77", "sub2api-77", "sub2api-77", "sub2api-77"}, seenTags)
}

func TestGetSharedReqClient_DisablesCookieJarAndBlocksCrossAccountLeakage(t *testing.T) {
	var seenCookies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCookies = append(seenCookies, r.Header.Get("Cookie"))
		http.SetCookie(w, &http.Cookie{Name: "__cf_bm", Value: "acct-a-secret", Path: "/"})
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	for _, opts := range []reqClientOptions{
		{Timeout: 5 * time.Second},
		{Timeout: 5 * time.Second, Impersonate: true},
		{Timeout: 5 * time.Second, RustTLSBridge: true},
		{Timeout: 5 * time.Second, Impersonate: true, RustTLSBridge: true, KeepFirefoxNonWham: true},
		{Timeout: 5 * time.Second, OmitDefaultUserAgent: true},
	} {
		client, err := getSharedReqClient(opts)
		require.NoError(t, err)
		require.Nil(t, client.GetClient().Jar, "shared req.Client MUST disable CookieJar to prevent cross-account cookie contamination")
	}

	client, err := getSharedReqClient(reqClientOptions{Timeout: 5 * time.Second})
	require.NoError(t, err)
	_, err = client.R().Get(srv.URL + "/first")
	require.NoError(t, err)
	_, err = client.R().Get(srv.URL + "/second")
	require.NoError(t, err)
	require.Equal(t, []string{"", ""}, seenCookies, "second account request must never inherit Set-Cookie from first account")
}

func TestCreatePrivacyReqClient_BridgeBlocksRedirectsStripsCookieAndResolvesContextUA(t *testing.T) {
	customPersonaUA := "codex_cli_rs/" + service.CodexCanonicalClientVersion() + " (Mac OS 15.3.1; arm64) iTerm.app"

	var outsideHits atomic.Int32
	outsideSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outsideHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer outsideSrv.Close()

	var gotUA, gotOriginator, gotAccountID, gotHeaderOrder, gotCookie, gotOrigin, gotReferer, gotAccept, gotSecFetch string
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotOriginator = r.Header.Get("Originator")
		gotAccountID = r.Header.Get("ChatGPT-Account-ID")
		gotHeaderOrder = r.Header.Get(httpclient.HeaderBridgeHeaderOrder)
		gotCookie = r.Header.Get("Cookie")
		gotOrigin = r.Header.Get("Origin")
		gotReferer = r.Header.Get("Referer")
		gotAccept = r.Header.Get("Accept")
		gotSecFetch = r.Header.Get("Sec-Fetch-Mode")
		if r.URL.Path == "/backend-api/accounts/redirect" {
			w.Header().Set("Location", outsideSrv.URL+"/escaped")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "bridge-secret")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/accounts,/backend-api/wham,/backend-api/settings")
	t.Setenv(EnvOpenAIPrivacyKeepFirefox, "")

	client, err := CreatePrivacyReqClient("")
	require.NoError(t, err)
	require.Nil(t, client.GetClient().Jar)

	// 1. Privacy request with Origin/Referer/browser Accept/sec-fetch/Cookie and NO explicit User-Agent
	// must strip all browser/cookie headers and emit complete Codex CLI headers from context.
	ctx := openai.WithCodexUserAgent(context.Background(), customPersonaUA)
	ctx = openai.WithCodexChatGPTAccountID(ctx, "acct-ctx-99")
	resp, err := client.R().
		SetContext(ctx).
		SetHeader("Authorization", "Bearer tok-ctx-99").
		SetHeader("Origin", "https://chatgpt.com").
		SetHeader("Referer", "https://chatgpt.com/").
		SetHeader("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8").
		SetHeader("sec-fetch-mode", "cors").
		SetHeader("Cookie", "__cf_bm=leaked").
		Get("https://chatgpt.com/backend-api/accounts/check")
	require.NoError(t, err)
	require.True(t, resp.IsSuccessState())
	require.Equal(t, customPersonaUA, gotUA)
	require.Equal(t, "codex_cli_rs", gotOriginator)
	require.Equal(t, "acct-ctx-99", gotAccountID)
	require.Equal(t, "application/json", gotAccept)
	require.Equal(t, "authorization,chatgpt-account-id,originator,accept,user-agent", gotHeaderOrder)
	require.Empty(t, gotCookie)
	require.Empty(t, gotOrigin)
	require.Empty(t, gotReferer)
	require.Empty(t, gotSecFetch)

	// 2. Upstream 3xx from bridge must NOT escape via redirect policy.
	redirResp, err := client.R().SetContext(ctx).Get("https://chatgpt.com/backend-api/accounts/redirect")
	require.NoError(t, err)
	require.Equal(t, http.StatusFound, redirResp.StatusCode)
	require.Zero(t, outsideHits.Load())
}

func TestCreatePrivacyReqClient_NoBridgePreservesCoherentFirefoxHeaders(t *testing.T) {
	var gotUA, gotOrigin, gotReferer, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotOrigin = r.Header.Get("Origin")
		gotReferer = r.Header.Get("Referer")
		gotAccept = r.Header.Get("Accept")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, "")
	t.Setenv(EnvOpenAIPrivacyKeepFirefox, "")

	client, err := CreatePrivacyReqClient("")
	require.NoError(t, err)
	require.Nil(t, client.GetClient().Jar)

	// Mimic openai_privacy_service.go (sets Origin/Referer/Accept, does NOT set User-Agent).
	resp, err := client.R().
		SetHeader("Origin", "https://chatgpt.com").
		SetHeader("Referer", "https://chatgpt.com/").
		SetHeader("Accept", "application/json").
		Get(srv.URL + "/backend-api/accounts/check")
	require.NoError(t, err)
	require.True(t, resp.IsSuccessState())
	require.Contains(t, gotUA, "Firefox", "non-bridge mode must emit coherent Firefox UA")
	require.NotContains(t, gotUA, "codex_cli_rs", "non-bridge Firefox TLS must never mix Codex CLI UA")
	require.Equal(t, "https://chatgpt.com", gotOrigin)
	require.Equal(t, "https://chatgpt.com/", gotReferer)
	require.Equal(t, "application/json", gotAccept)
}

func TestUnwrapGzipResponseBody_EmptyAndNoContentSafe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		length int64
	}{
		{name: "204_no_content", status: http.StatusNoContent, length: -1},
		{name: "304_not_modified", status: http.StatusNotModified, length: -1},
		{name: "zero_content_length", status: http.StatusOK, length: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode:    tc.status,
				ContentLength: tc.length,
				Header:        http.Header{"Content-Encoding": []string{"gzip"}},
				Body:          io.NopCloser(bytes.NewReader(nil)),
			}
			require.NoError(t, unwrapGzipResponseBody(resp))
		})
	}
}

func TestGetSharedReqClient_OmitDefaultUserAgentDoesNotMutateCallerRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Empty(t, r.Header.Get("User-Agent"))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := getSharedReqClient(reqClientOptions{
		Timeout:              5 * time.Second,
		OmitDefaultUserAgent: true,
	})
	require.NoError(t, err)

	origReq, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	origReq.Header.Set("User-Agent", "req/v3-test")

	resp, err := client.GetTransport().RoundTrip(origReq)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, "req/v3-test", origReq.Header.Get("User-Agent"), "RoundTrip must clone header before mutating User-Agent")
}
