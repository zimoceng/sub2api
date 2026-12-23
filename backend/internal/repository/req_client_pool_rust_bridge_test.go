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

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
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
