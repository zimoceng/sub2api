package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type openaiOAuthClientStateStub struct {
	exchangeCalled int32
	lastClientID   string
	lastBridgeTag  string
	idToken        string
}

func (s *openaiOAuthClientStateStub) ExchangeCode(ctx context.Context, code, codeVerifier, redirectURI, proxyURL, clientID string) (*openai.TokenResponse, error) {
	atomic.AddInt32(&s.exchangeCalled, 1)
	s.lastClientID = clientID
	s.lastBridgeTag = httpclient.BridgeAccountIDFromContext(ctx)
	return &openai.TokenResponse{
		AccessToken:  "at",
		RefreshToken: "rt",
		IDToken:      s.idToken,
		ExpiresIn:    3600,
	}, nil
}

func (s *openaiOAuthClientStateStub) RefreshToken(ctx context.Context, refreshToken, proxyURL string) (*openai.TokenResponse, error) {
	return nil, errors.New("not implemented")
}

func (s *openaiOAuthClientStateStub) RefreshTokenWithClientID(ctx context.Context, refreshToken, proxyURL string, clientID string) (*openai.TokenResponse, error) {
	return s.RefreshToken(ctx, refreshToken, proxyURL)
}

func TestOpenAIOAuthService_ExchangeCode_StateRequired(t *testing.T) {
	client := &openaiOAuthClientStateStub{}
	svc := NewOpenAIOAuthService(nil, client)
	defer svc.Stop()

	svc.sessionStore.Set("sid", &openai.OAuthSession{
		State:        "expected-state",
		CodeVerifier: "verifier",
		RedirectURI:  openai.DefaultRedirectURI,
		CreatedAt:    time.Now(),
	})

	_, err := svc.ExchangeCode(context.Background(), &OpenAIExchangeCodeInput{
		SessionID: "sid",
		Code:      "auth-code",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "oauth state is required")
	require.Equal(t, int32(0), atomic.LoadInt32(&client.exchangeCalled))
}

func TestOpenAIOAuthService_ExchangeCode_StateMismatch(t *testing.T) {
	client := &openaiOAuthClientStateStub{}
	svc := NewOpenAIOAuthService(nil, client)
	defer svc.Stop()

	svc.sessionStore.Set("sid", &openai.OAuthSession{
		State:        "expected-state",
		CodeVerifier: "verifier",
		RedirectURI:  openai.DefaultRedirectURI,
		CreatedAt:    time.Now(),
	})

	_, err := svc.ExchangeCode(context.Background(), &OpenAIExchangeCodeInput{
		SessionID: "sid",
		Code:      "auth-code",
		State:     "wrong-state",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid oauth state")
	require.Equal(t, int32(0), atomic.LoadInt32(&client.exchangeCalled))
}

func TestOpenAIOAuthService_ExchangeCode_StateMatch(t *testing.T) {
	client := &openaiOAuthClientStateStub{}
	svc := NewOpenAIOAuthService(nil, client)
	defer svc.Stop()

	svc.sessionStore.Set("sid", &openai.OAuthSession{
		State:        "expected-state",
		CodeVerifier: "verifier",
		RedirectURI:  openai.DefaultRedirectURI,
		CreatedAt:    time.Now(),
	})

	info, err := svc.ExchangeCode(context.Background(), &OpenAIExchangeCodeInput{
		SessionID: "sid",
		Code:      "auth-code",
		State:     "expected-state",
	})
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Equal(t, "at", info.AccessToken)
	require.Equal(t, openai.ClientID, info.ClientID)
	require.Equal(t, openai.ClientID, client.lastClientID)
	require.Equal(t, int32(1), atomic.LoadInt32(&client.exchangeCalled))

	_, ok := svc.sessionStore.Get("sid")
	require.False(t, ok)
}

func TestOpenAIOAuthService_ExchangeCode_UnifiesBridgePoolContextAcrossEnrich(t *testing.T) {
	const acctID = "acct-svc-exchange-1"
	client := &openaiOAuthClientStateStub{
		idToken: makeFakeOpenAIIDToken(t, acctID, "user-svc-exchange-1"),
	}
	svc := NewOpenAIOAuthService(nil, client)
	defer svc.Stop()

	var (
		privacyTags      []string
		privacyAcctIDs   []string
		privacyUAs       []string
	)
	svc.SetPrivacyClientFactory(func(string) (*req.Client, error) {
		c := req.C().SetTimeout(5 * time.Second)
		c.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
			return func(r *http.Request) (*http.Response, error) {
				privacyTags = append(privacyTags, httpclient.BridgeAccountIDFromContext(r.Context()))
				privacyAcctIDs = append(privacyAcctIDs, openai.CodexChatGPTAccountIDFromContext(r.Context()))
				privacyUAs = append(privacyUAs, openai.CodexUserAgentFromContext(r.Context()))
				var body string
				switch {
				case strings.Contains(r.URL.Path, "/accounts/check"):
					body = `{"accounts":{"` + acctID + `":{"account":{"account_id":"` + acctID + `","plan_type":"plus","is_default":true}}}}`
				case strings.Contains(r.URL.Path, "/subscriptions"):
					body = `{"plan_type":"plus","active_until":"2026-12-31T00:00:00Z"}`
				default:
					body = `{"ok":true}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}
		})
		return c, nil
	})

	// 1. Cold-start new account: derives oauth-code-<16hex> and propagates identically to ExchangeCode and enrichTokenInfo.
	svc.sessionStore.Set("sid-cold", &openai.OAuthSession{
		State:        "st-cold",
		CodeVerifier: "verifier",
		RedirectURI:  openai.DefaultRedirectURI,
		CreatedAt:    time.Now(),
	})
	_, err := svc.ExchangeCode(context.Background(), &OpenAIExchangeCodeInput{
		SessionID: "sid-cold",
		Code:      "code-cold-001",
		State:     "st-cold",
	})
	require.NoError(t, err)

	wantColdTag := OpenAIOAuthBridgeAccountTag("oauth-code-", "code-cold-001")
	require.Equal(t, wantColdTag, client.lastBridgeTag)
	require.Equal(t, []string{wantColdTag, wantColdTag, wantColdTag}, privacyTags)
	require.Equal(t, []string{acctID, acctID, acctID}, privacyAcctIDs)
	require.Equal(t, []string{CodexCanonicalUserAgent(), CodexCanonicalUserAgent(), CodexCanonicalUserAgent()}, privacyUAs)

	// 2. Existing account context (sub2api-512): preserved across both ExchangeCode and enrichTokenInfo.
	privacyTags = nil
	privacyAcctIDs = nil
	privacyUAs = nil
	customUA := "codex_cli_rs/" + CodexCanonicalClientVersion() + " (Mac OS 15.3.1; arm64) iTerm.app"
	existingCtx := httpclient.WithBridgeAccountID(context.Background(), "sub2api-512")
	existingCtx = openai.WithCodexUserAgent(existingCtx, customUA)

	svc.sessionStore.Set("sid-reauth", &openai.OAuthSession{
		State:        "st-reauth",
		CodeVerifier: "verifier",
		RedirectURI:  openai.DefaultRedirectURI,
		CreatedAt:    time.Now(),
	})
	_, err = svc.ExchangeCode(existingCtx, &OpenAIExchangeCodeInput{
		SessionID: "sid-reauth",
		Code:      "code-reauth-002",
		State:     "st-reauth",
	})
	require.NoError(t, err)
	require.Equal(t, "sub2api-512", client.lastBridgeTag)
	require.Equal(t, []string{"sub2api-512", "sub2api-512", "sub2api-512"}, privacyTags)
	require.Equal(t, []string{acctID, acctID, acctID}, privacyAcctIDs)
	require.Equal(t, []string{customUA, customUA, customUA}, privacyUAs)
}
