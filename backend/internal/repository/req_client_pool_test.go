package repository

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/servertiming"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func forceHTTPVersion(t *testing.T, client *req.Client) string {
	t.Helper()
	transport := client.GetTransport()
	field := reflect.ValueOf(transport).Elem().FieldByName("forceHttpVersion")
	require.True(t, field.IsValid(), "forceHttpVersion field not found")
	require.True(t, field.CanAddr(), "forceHttpVersion field not addressable")
	return reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().String()
}

func TestGetSharedReqClient_ForceHTTP2SeparatesCache(t *testing.T) {
	sharedReqClients = sync.Map{}
	base := reqClientOptions{
		ProxyURL: "http://proxy.local:8080",
		Timeout:  time.Second,
	}
	clientDefault, err := getSharedReqClient(base)
	require.NoError(t, err)

	force := base
	force.ForceHTTP2 = true
	clientForce, err := getSharedReqClient(force)
	require.NoError(t, err)

	require.NotSame(t, clientDefault, clientForce)
	require.NotEqual(t, buildReqClientKey(base), buildReqClientKey(force))
}

func TestGetSharedReqClient_ReuseCachedClient(t *testing.T) {
	sharedReqClients = sync.Map{}
	opts := reqClientOptions{
		ProxyURL: "http://proxy.local:8080",
		Timeout:  2 * time.Second,
	}
	first, err := getSharedReqClient(opts)
	require.NoError(t, err)
	second, err := getSharedReqClient(opts)
	require.NoError(t, err)
	require.Same(t, first, second)
}

func TestGetSharedReqClient_IgnoresNonClientCache(t *testing.T) {
	sharedReqClients = sync.Map{}
	opts := reqClientOptions{
		ProxyURL: " http://proxy.local:8080 ",
		Timeout:  3 * time.Second,
	}
	key := buildReqClientKey(opts)
	sharedReqClients.Store(key, "invalid")

	client, err := getSharedReqClient(opts)
	require.NoError(t, err)

	require.NotNil(t, client)
	loaded, ok := sharedReqClients.Load(key)
	require.True(t, ok)
	require.IsType(t, "invalid", loaded)
}

func TestGetSharedReqClient_ImpersonateAndProxy(t *testing.T) {
	sharedReqClients = sync.Map{}
	opts := reqClientOptions{
		ProxyURL:    "  http://proxy.local:8080  ",
		Timeout:     4 * time.Second,
		Impersonate: true,
	}
	client, err := getSharedReqClient(opts)
	require.NoError(t, err)

	require.NotNil(t, client)
	require.Equal(t, "http://proxy.local:8080|4s|true|false", buildReqClientKey(opts))
}

func TestGetSharedReqClient_InvalidProxyURL(t *testing.T) {
	sharedReqClients = sync.Map{}
	opts := reqClientOptions{
		ProxyURL: "://missing-scheme",
		Timeout:  time.Second,
	}
	_, err := getSharedReqClient(opts)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid proxy URL")
}

func TestGetSharedReqClient_ProxyURLMissingHost(t *testing.T) {
	sharedReqClients = sync.Map{}
	opts := reqClientOptions{
		ProxyURL: "http://",
		Timeout:  time.Second,
	}
	_, err := getSharedReqClient(opts)
	require.Error(t, err)
	require.Contains(t, err.Error(), "proxy URL missing host")
}

func TestCreateOpenAIReqClient_Timeout120Seconds(t *testing.T) {
	sharedReqClients = sync.Map{}
	client, err := createOpenAIReqClient("http://proxy.local:8080")
	require.NoError(t, err)
	require.Equal(t, 120*time.Second, client.GetClient().Timeout)
}

func TestCreateGeminiReqClient_ForceHTTP2Disabled(t *testing.T) {
	sharedReqClients = sync.Map{}
	client, err := createGeminiReqClient("http://proxy.local:8080")
	require.NoError(t, err)
	require.Equal(t, "", forceHTTPVersion(t, client))
}

func TestInstrumentReqClientRecordsDependency(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	collector := servertiming.New(time.Now())
	ctx := servertiming.WithCollector(context.Background(), collector)
	client := instrumentReqClient(req.C())
	response, err := client.R().SetContext(ctx).Get(server.URL)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, response.StatusCode)

	header := collector.HeaderValue(time.Now(), "bypass")
	require.True(t, strings.Contains(header, "dep_http;dur="), header)
}

func TestGetSharedReqClient_ImpersonateUsesFirefoxFingerprint(t *testing.T) {
	sharedReqClients = sync.Map{}
	client, err := getSharedReqClient(reqClientOptions{Timeout: time.Second, Impersonate: true})
	require.NoError(t, err)
	// chatgpt.com 的 Cloudflare 会质询 req 内置的 Chrome/120 伪装，必须保持 Firefox 指纹。
	require.Contains(t, client.Headers.Get("User-Agent"), "Firefox/")
	require.NotContains(t, client.Headers.Get("User-Agent"), "Chrome/")
}

func TestReqClientPool_SanitizePrivacyBridgeRequestHeadersCompleteCodexIdentity(t *testing.T) {
	customMacUA := "codex_cli_rs/" + service.CodexCanonicalClientVersion() + " (Mac OS 15.3.1; arm64) iTerm.app"
	wantUA, wantOriginator := service.ResolveCodexAuthIdentity(customMacUA)

	ctx := openai.WithCodexUserAgent(context.Background(), customMacUA)
	ctx = openai.WithCodexChatGPTAccountID(ctx, "acct-sanitize-1")

	h := http.Header{
		"Authorization":             {"Bearer tok-1"},
		"Content-Type":              {"application/json"},
		"User-Agent":                {"Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:132.0) Gecko/20100101 Firefox/132.0"},
		"Accept":                    {"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"},
		"Accept-Language":           {"zh-CN,zh;q=0.9"},
		"Accept-Encoding":           {"gzip, deflate, br"},
		"Origin":                    {"https://chatgpt.com"},
		"Referer":                   {"https://chatgpt.com/"},
		"Sec-Fetch-Site":            {"same-origin"},
		"Sec-Fetch-Mode":            {"cors"},
		"Sec-Fetch-Dest":            {"empty"},
		"Sec-Fetch-User":            {"?1"},
		"Upgrade-Insecure-Requests": {"1"},
		"Priority":                  {"u=0, i"},
		"Te":                        {"trailers"},
		"Dnt":                       {"1"},
		"Cookie":                    {"__cf_bm=secret"},
	}

	sanitizePrivacyBridgeRequestHeaders(h, ctx)

	for _, stripped := range []string{
		"Origin", "Referer", "Accept-Language", "Accept-Encoding",
		"Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest", "Sec-Fetch-User",
		"Upgrade-Insecure-Requests", "Priority", "Te", "Dnt", "Cookie",
	} {
		require.Empty(t, h.Get(stripped), "browser header must be stripped: %s", stripped)
	}
	require.Equal(t, "Bearer tok-1", h.Get("Authorization"))
	require.Equal(t, "application/json", h.Get("Content-Type"))
	require.Equal(t, wantUA, h.Get("User-Agent"))
	require.Equal(t, wantOriginator, h.Get("Originator"))
	require.Equal(t, "application/json", h.Get("Accept"))
	require.Equal(t, "acct-sanitize-1", h.Get("ChatGPT-Account-ID"))

	// Explicit ChatGPT-Account-ID / Originator on request are preserved (never overwritten by ctx),
	// whether stored under canonical or non-canonical map keys.
	hExplicit := make(http.Header)
	hExplicit.Set("Authorization", "Bearer tok-2")
	hExplicit.Set("ChatGPT-Account-ID", "acct-explicit")
	hExplicit["originator"] = []string{"codex_cli_rs"}
	sanitizePrivacyBridgeRequestHeaders(hExplicit, ctx)
	require.Equal(t, "acct-explicit", hExplicit.Get("ChatGPT-Account-ID"))
	require.Equal(t, "codex_cli_rs", hExplicit["originator"][0])
	require.Equal(t, "application/json", hExplicit.Get("Accept"))
	require.Equal(t, wantUA, hExplicit.Get("User-Agent"))

	// Non-canonical lowercase chatgpt-account-id is also recognized and preserved (no duplicate header).
	hLower := http.Header{
		"authorization":      {"Bearer tok-3"},
		"chatgpt-account-id": {"acct-lower"},
	}
	sanitizePrivacyBridgeRequestHeaders(hLower, ctx)
	require.Equal(t, []string{"acct-lower"}, hLower["chatgpt-account-id"])
	require.Empty(t, hLower.Get("ChatGPT-Account-ID"), "must not inject a duplicate canonical ChatGPT-Account-ID header")
}

func TestReqClientPool_CreatePrivacyReqClient_KeepFirefoxFalseVsTrue(t *testing.T) {
	sharedReqClients = sync.Map{}
	customUA := "codex_cli_rs/" + service.CodexCanonicalClientVersion() + " (Ubuntu 24.4.0; x86_64) ghostty"
	wantUA, wantOriginator := service.ResolveCodexAuthIdentity(customUA)

	t.Run("KEEP_FIREFOX=false routes all endpoints with complete Codex headers and post-sanitize header order", func(t *testing.T) {
		sharedReqClients = sync.Map{}
		type captured struct {
			path        string
			ua          string
			originator  string
			accept      string
			accountID   string
			headerOrder string
			origin      string
			referer     string
			secFetch    string
		}
		var seen []captured
		bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = append(seen, captured{
				path:        r.URL.Path,
				ua:          r.Header.Get("User-Agent"),
				originator:  r.Header.Get("Originator"),
				accept:      r.Header.Get("Accept"),
				accountID:   r.Header.Get("ChatGPT-Account-ID"),
				headerOrder: r.Header.Get(httpclient.HeaderBridgeHeaderOrder),
				origin:      r.Header.Get("Origin"),
				referer:     r.Header.Get("Referer"),
				secFetch:    r.Header.Get("Sec-Fetch-Mode"),
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer bridgeSrv.Close()

		t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
		t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "privacy-align-secret")
		t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com")
		t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/wham,/backend-api/referrals,/backend-api/accounts,/backend-api/subscriptions,/backend-api/settings")
		t.Setenv(EnvOpenAIPrivacyKeepFirefox, "false")

		client, err := CreatePrivacyReqClient("")
		require.NoError(t, err)

		ctx := openai.WithCodexUserAgent(context.Background(), customUA)
		ctx = openai.WithCodexChatGPTAccountID(ctx, "acct-pool-1")
		ctx = httpclient.WithBridgeAccountID(ctx, "sub2api-55")

		for _, target := range []string{
			"https://chatgpt.com/backend-api/accounts/check/v4-2023-04-27",
			"https://chatgpt.com/backend-api/subscriptions?account_id=acct-pool-1",
			"https://chatgpt.com/backend-api/settings/account_user_setting",
		} {
			reqBuilder := client.R().
				SetContext(ctx).
				SetHeader("Authorization", "Bearer tok-pool").
				SetHeader("Origin", "https://chatgpt.com").
				SetHeader("Referer", "https://chatgpt.com/").
				SetHeader("sec-fetch-mode", "cors")
			if strings.Contains(target, "/settings/") {
				reqBuilder.SetHeader("Content-Type", "application/json")
				resp, reqErr := reqBuilder.Patch(target)
				require.NoError(t, reqErr)
				require.True(t, resp.IsSuccessState())
			} else {
				resp, reqErr := reqBuilder.Get(target)
				require.NoError(t, reqErr)
				require.True(t, resp.IsSuccessState())
			}
		}

		require.Len(t, seen, 3)
		for i, rec := range seen {
			require.Equal(t, wantUA, rec.ua, rec.path)
			require.Equal(t, wantOriginator, rec.originator, rec.path)
			require.Equal(t, "application/json", rec.accept, rec.path)
			require.Equal(t, "acct-pool-1", rec.accountID, rec.path)
			require.Empty(t, rec.origin, rec.path)
			require.Empty(t, rec.referer, rec.path)
			require.Empty(t, rec.secFetch, rec.path)
			if i == 2 {
				require.Equal(t, "authorization,chatgpt-account-id,originator,accept,content-type,user-agent", rec.headerOrder)
			} else {
				require.Equal(t, "authorization,chatgpt-account-id,originator,accept,user-agent", rec.headerOrder)
			}
		}
	})

	t.Run("KEEP_FIREFOX=true bridges only wham and referrals while keeping Firefox on accounts/subscriptions/settings", func(t *testing.T) {
		sharedReqClients = sync.Map{}
		var bridgedPaths []string
		bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bridgedPaths = append(bridgedPaths, r.URL.Path)
			require.Equal(t, wantUA, r.Header.Get("User-Agent"))
			require.Equal(t, wantOriginator, r.Header.Get("Originator"))
			require.Equal(t, "application/json", r.Header.Get("Accept"))
			require.Equal(t, "acct-keepff", r.Header.Get("ChatGPT-Account-ID"))
			require.Empty(t, r.Header.Get("Accept-Language"))
			require.Empty(t, r.Header.Get("Sec-Fetch-Dest"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer bridgeSrv.Close()

		t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
		t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "keepff-pool-secret")
		t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com")
		t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/wham,/backend-api/referrals,/backend-api/accounts,/backend-api/subscriptions,/backend-api/settings")
		t.Setenv(EnvOpenAIPrivacyKeepFirefox, "true")

		client, err := CreatePrivacyReqClient("")
		require.NoError(t, err)

		ctx := openai.WithCodexUserAgent(context.Background(), customUA)
		ctx = openai.WithCodexChatGPTAccountID(ctx, "acct-keepff")

		// /wham and /referrals MUST route through Rust bridge.
		for _, target := range []string{
			"https://chatgpt.com/backend-api/wham/usage",
			"https://chatgpt.com/backend-api/referrals/invite/eligibility",
		} {
			resp, reqErr := client.R().
				SetContext(ctx).
				SetHeader("Authorization", "Bearer tok-ff").
				Get(target)
			require.NoError(t, reqErr, target)
			require.True(t, resp.IsSuccessState(), target)
		}
		require.Equal(t, []string{"/backend-api/wham/usage", "/backend-api/referrals/invite/eligibility"}, bridgedPaths)

		// Non-wham/non-referrals endpoints MUST bypass bridge and retain Firefox headers.
		var localSeen []struct {
			path     string
			ua       string
			secFetch string
		}
		localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			localSeen = append(localSeen, struct {
				path     string
				ua       string
				secFetch string
			}{
				path:     r.URL.Path,
				ua:       r.Header.Get("User-Agent"),
				secFetch: r.Header.Get("Sec-Fetch-Dest"),
			})
			w.WriteHeader(http.StatusOK)
		}))
		defer localSrv.Close()

		for _, p := range []string{
			"/backend-api/accounts/check/v4-2023-04-27",
			"/backend-api/subscriptions",
			"/backend-api/settings/account_user_setting",
		} {
			_, reqErr := client.R().SetContext(ctx).Get(localSrv.URL + p)
			require.NoError(t, reqErr, p)
		}
		require.Len(t, localSeen, 3)
		for _, rec := range localSeen {
			require.Contains(t, rec.ua, "Firefox/", rec.path)
			require.NotEmpty(t, rec.secFetch, rec.path)
		}
		require.Len(t, bridgedPaths, 2, "accounts/subscriptions/settings must not hit bridge when KEEP_FIREFOX=true")
	})
}
