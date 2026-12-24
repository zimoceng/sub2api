package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestOpenAIPrivacyService_BridgeModeEmitsCompleteCodexHeadersWithoutBrowserMix(t *testing.T) {
	type captured struct {
		method      string
		path        string
		auth        string
		userAgent   string
		originator  string
		accept      string
		contentType string
		accountID   string
		ctxAcctID   string
		origin      string
		referer     string
		secMode     string
		secSite     string
		secDest     string
	}
	var seen []captured

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/accounts/check/v4-2023-04-27":
			_, _ = io.WriteString(w, `{"accounts":{"acct-bridge-1":{"account":{"account_id":"acct-bridge-1","plan_type":"plus","is_default":true}}}}`)
		case "/backend-api/subscriptions":
			_, _ = io.WriteString(w, `{"plan_type":"plus","active_until":"2026-12-31T00:00:00Z"}`)
		case "/backend-api/settings/account_user_setting":
			_, _ = io.WriteString(w, `{"ok":true}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	oldAccounts, oldSubs, oldSettings := chatGPTAccountsCheckURL, chatGPTSubscriptionsURL, openAISettingsURL
	chatGPTAccountsCheckURL = srv.URL + "/backend-api/accounts/check/v4-2023-04-27"
	chatGPTSubscriptionsURL = srv.URL + "/backend-api/subscriptions"
	openAISettingsURL = srv.URL + "/backend-api/settings/account_user_setting"
	t.Cleanup(func() {
		chatGPTAccountsCheckURL = oldAccounts
		chatGPTSubscriptionsURL = oldSubs
		openAISettingsURL = oldSettings
	})

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, "http://127.0.0.1:8090")
	t.Setenv(envOpenAIPrivacyKeepFirefox, "false")

	personaUA := "codex_cli_rs/" + CodexCanonicalClientVersion() + " (Mac OS 15.3.1; arm64) iTerm.app"
	wantUA, wantOriginator := ResolveCodexAuthIdentity(personaUA)

	factory := func(string) (*req.Client, error) {
		c := req.C().SetTimeout(5 * time.Second)
		c.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
			return func(r *http.Request) (*http.Response, error) {
				seen = append(seen, captured{
					method:      r.Method,
					path:        r.URL.Path,
					auth:        r.Header.Get("Authorization"),
					userAgent:   r.Header.Get("User-Agent"),
					originator:  r.Header.Get("Originator"),
					accept:      r.Header.Get("Accept"),
					contentType: r.Header.Get("Content-Type"),
					accountID:   r.Header.Get("ChatGPT-Account-ID"),
					ctxAcctID:   openai.CodexChatGPTAccountIDFromContext(r.Context()),
					origin:      r.Header.Get("Origin"),
					referer:     r.Header.Get("Referer"),
					secMode:     r.Header.Get("sec-fetch-mode"),
					secSite:     r.Header.Get("sec-fetch-site"),
					secDest:     r.Header.Get("sec-fetch-dest"),
				})
				return rt.RoundTrip(r)
			}
		})
		return c, nil
	}

	account := &Account{
		ID:       301,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"chatgpt_account_id": "acct-bridge-1",
			"user_agent":         personaUA,
		},
	}
	ctx := withOpenAICodexAccountContext(context.Background(), account)

	// 1. accounts/check
	info := fetchChatGPTAccountInfo(ctx, factory, "tok-bridge", "", "acct-bridge-1")
	require.NotNil(t, info)
	require.Equal(t, "plus", info.PlanType)

	// 2. subscriptions (uses explicit accountID even if ctx lacked ChatGPT-Account-ID)
	subCtx := openai.WithCodexUserAgent(context.Background(), personaUA)
	expires := fetchChatGPTSubscriptionExpiresAt(subCtx, factory, "tok-bridge", "", "acct-sub-explicit")
	require.Equal(t, "2026-12-31T00:00:00Z", expires)

	// 3. settings (disableOpenAITraining)
	mode := disableOpenAITraining(ctx, factory, "tok-bridge", "")
	require.Equal(t, PrivacyModeTrainingOff, mode)

	require.Len(t, seen, 3)

	// Verify accounts/check
	require.Equal(t, http.MethodGet, seen[0].method)
	require.Equal(t, "/backend-api/accounts/check/v4-2023-04-27", seen[0].path)
	require.Equal(t, "Bearer tok-bridge", seen[0].auth)
	require.Equal(t, wantUA, seen[0].userAgent)
	require.Equal(t, wantOriginator, seen[0].originator)
	require.Equal(t, "application/json", seen[0].accept)
	require.Equal(t, "acct-bridge-1", seen[0].accountID)
	require.Empty(t, seen[0].origin)
	require.Empty(t, seen[0].referer)
	require.Empty(t, seen[0].secMode)

	// Verify subscriptions
	require.Equal(t, http.MethodGet, seen[1].method)
	require.Equal(t, "/backend-api/subscriptions", seen[1].path)
	require.Equal(t, "Bearer tok-bridge", seen[1].auth)
	require.Equal(t, wantUA, seen[1].userAgent)
	require.Equal(t, wantOriginator, seen[1].originator)
	require.Equal(t, "application/json", seen[1].accept)
	require.Equal(t, "acct-sub-explicit", seen[1].accountID)
	require.Equal(t, "acct-sub-explicit", seen[1].ctxAcctID, "fetchChatGPTSubscriptionExpiresAt must propagate accountID into ctx")
	require.Empty(t, seen[1].origin)
	require.Empty(t, seen[1].referer)

	// Verify settings
	require.Equal(t, http.MethodPatch, seen[2].method)
	require.Equal(t, "/backend-api/settings/account_user_setting", seen[2].path)
	require.Equal(t, "Bearer tok-bridge", seen[2].auth)
	require.Equal(t, wantUA, seen[2].userAgent)
	require.Equal(t, wantOriginator, seen[2].originator)
	require.Equal(t, "application/json", seen[2].accept)
	require.Equal(t, "application/json", seen[2].contentType)
	require.Equal(t, "acct-bridge-1", seen[2].accountID)
	require.Empty(t, seen[2].origin)
	require.Empty(t, seen[2].referer)
	require.Empty(t, seen[2].secMode)
	require.Empty(t, seen[2].secSite)
	require.Empty(t, seen[2].secDest)
}

func TestOpenAIPrivacyService_KeepFirefoxTruePreservesBrowserHeaders(t *testing.T) {
	var seen []struct {
		path       string
		userAgent  string
		originator string
		accountID  string
		origin     string
		referer    string
		secMode    string
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, struct {
			path       string
			userAgent  string
			originator string
			accountID  string
			origin     string
			referer    string
			secMode    string
		}{
			path:       r.URL.Path,
			userAgent:  r.Header.Get("User-Agent"),
			originator: r.Header.Get("Originator"),
			accountID:  r.Header.Get("ChatGPT-Account-ID"),
			origin:     r.Header.Get("Origin"),
			referer:    r.Header.Get("Referer"),
			secMode:    r.Header.Get("sec-fetch-mode"),
		})
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/accounts/check/v4-2023-04-27":
			_, _ = io.WriteString(w, `{"accounts":{"acct-ff":{"account":{"account_id":"acct-ff","plan_type":"plus","is_default":true}}}}`)
		case "/backend-api/subscriptions":
			_, _ = io.WriteString(w, `{"plan_type":"plus","active_until":"2026-12-31T00:00:00Z"}`)
		case "/backend-api/settings/account_user_setting":
			_, _ = io.WriteString(w, `{"ok":true}`)
		}
	}))
	defer srv.Close()

	oldAccounts, oldSubs, oldSettings := chatGPTAccountsCheckURL, chatGPTSubscriptionsURL, openAISettingsURL
	chatGPTAccountsCheckURL = srv.URL + "/backend-api/accounts/check/v4-2023-04-27"
	chatGPTSubscriptionsURL = srv.URL + "/backend-api/subscriptions"
	openAISettingsURL = srv.URL + "/backend-api/settings/account_user_setting"
	t.Cleanup(func() {
		chatGPTAccountsCheckURL = oldAccounts
		chatGPTSubscriptionsURL = oldSubs
		openAISettingsURL = oldSettings
	})

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, "http://127.0.0.1:8090")
	t.Setenv(envOpenAIPrivacyKeepFirefox, "true")

	factory := func(string) (*req.Client, error) {
		return req.C().SetTimeout(5 * time.Second).ImpersonateFirefox(), nil
	}

	ctx := openai.WithCodexChatGPTAccountID(context.Background(), "acct-ff")
	require.NotNil(t, fetchChatGPTAccountInfo(ctx, factory, "tok-ff", "", "acct-ff"))
	require.Equal(t, "2026-12-31T00:00:00Z", fetchChatGPTSubscriptionExpiresAt(ctx, factory, "tok-ff", "", "acct-ff"))
	require.Equal(t, PrivacyModeTrainingOff, disableOpenAITraining(ctx, factory, "tok-ff", ""))

	require.Len(t, seen, 3)
	for _, rec := range seen {
		require.Contains(t, rec.userAgent, "Firefox/", rec.path)
		require.Empty(t, rec.originator, rec.path)
		require.Empty(t, rec.accountID, rec.path)
		require.Equal(t, "https://chatgpt.com", rec.origin, rec.path)
		require.Equal(t, "https://chatgpt.com/", rec.referer, rec.path)
	}
	require.Equal(t, "cors", seen[2].secMode)
}
