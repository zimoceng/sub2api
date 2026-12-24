package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type OpenAIOAuthServiceSuite struct {
	suite.Suite
	ctx      context.Context
	srv      *httptest.Server
	svc      *openaiOAuthService
	received chan url.Values
}

func (s *OpenAIOAuthServiceSuite) SetupTest() {
	s.ctx = context.Background()
	s.received = make(chan url.Values, 1)
}

func (s *OpenAIOAuthServiceSuite) TearDownTest() {
	if s.srv != nil {
		s.srv.Close()
		s.srv = nil
	}
}

func (s *OpenAIOAuthServiceSuite) setupServer(handler http.HandlerFunc) {
	s.srv = newLocalTestServer(s.T(), handler)
	s.svc = &openaiOAuthService{tokenURL: s.srv.URL}
}

func (s *OpenAIOAuthServiceSuite) TestExchangeCode_DefaultRedirectURI() {
	errCh := make(chan string, 1)
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			errCh <- "method mismatch"
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
			errCh <- "content-type mismatch: " + got
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, hasUA := r.Header["User-Agent"]; hasUA {
			errCh <- "unexpected user-agent: " + r.Header.Get("User-Agent")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("originator"); got != "" {
			errCh <- "unexpected originator: " + got
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Accept"); got != "" {
			errCh <- "unexpected accept: " + got
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			errCh <- "read body failed"
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wantBody := "grant_type=authorization_code" +
			"&client_id=" + url.QueryEscape(openai.ClientID) +
			"&code=code~1*2" +
			"&redirect_uri=" + url.QueryEscape(openai.DefaultRedirectURI) +
			"&code_verifier=ver~3*4"
		wantBody = strings.ReplaceAll(wantBody, "~", "%7E")
		if string(rawBody) != wantBody {
			errCh <- "form body mismatch: got=" + string(rawBody) + " want=" + wantBody
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"at","refresh_token":"rt","token_type":"bearer","expires_in":3600}`)
	}))

	resp, err := s.svc.ExchangeCode(s.ctx, "code~1*2", "ver~3*4", "", "", "")
	require.NoError(s.T(), err, "ExchangeCode")
	select {
	case msg := <-errCh:
		require.Fail(s.T(), msg)
	default:
	}
	require.Equal(s.T(), "at", resp.AccessToken)
	require.Equal(s.T(), "rt", resp.RefreshToken)
}

func (s *OpenAIOAuthServiceSuite) TestRefreshToken_JSONFormatAndReason() {
	errCh := make(chan string, 1)
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			errCh <- "content-type mismatch: " + got
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Accept"); got != "" {
			errCh <- "unexpected accept header: " + got
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wantUA, wantOriginator := service.CodexCanonicalAuthIdentity()
		if got := r.Header.Get("User-Agent"); got != wantUA {
			errCh <- "user-agent mismatch"
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("originator"); got != wantOriginator {
			errCh <- "originator mismatch"
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			errCh <- "read body failed"
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wantBody := `{"client_id":"` + openai.ClientID + `","grant_type":"refresh_token","refresh_reason":"proactive_expiry","refresh_token":"rt"}`
		if string(rawBody) != wantBody {
			errCh <- "json body mismatch: got=" + string(rawBody) + " want=" + wantBody
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"at2","refresh_token":"rt2","token_type":"bearer","expires_in":3600}`)
	}))

	ctx := openai.WithCodexRefreshReason(s.ctx, "proactive_expiry")
	resp, err := s.svc.RefreshToken(ctx, "rt", "")
	require.NoError(s.T(), err, "RefreshToken")
	select {
	case msg := <-errCh:
		require.Fail(s.T(), msg)
	default:
	}
	require.Equal(s.T(), "at2", resp.AccessToken)
	require.Equal(s.T(), "rt2", resp.RefreshToken)
}

// TestRefreshToken_DefaultsToOpenAIClientID 验证未指定 client_id 时默认使用 OpenAI ClientID，
// 且只发送一次请求（不再盲猜多个 client_id）。
func (s *OpenAIOAuthServiceSuite) TestRefreshToken_DefaultsToOpenAIClientID() {
	var seenClientIDs []string
	var seenReasons []string
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, hasScope := payload["scope"]; hasScope {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		clientID, _ := payload["client_id"].(string)
		reason, _ := payload["refresh_reason"].(string)
		seenClientIDs = append(seenClientIDs, clientID)
		seenReasons = append(seenReasons, reason)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"at","refresh_token":"rt","token_type":"bearer","expires_in":3600}`)
	}))

	resp, err := s.svc.RefreshToken(s.ctx, "rt", "")
	require.NoError(s.T(), err, "RefreshToken")
	require.Equal(s.T(), "at", resp.AccessToken)
	// 只发送了一次请求，使用默认的 OpenAI ClientID 与默认 refresh_reason="forced"
	require.Equal(s.T(), []string{openai.ClientID}, seenClientIDs)
	require.Equal(s.T(), []string{"forced"}, seenReasons)
}

func (s *OpenAIOAuthServiceSuite) TestRefreshToken_UseProvidedClientID() {
	const customClientID = "custom-client-id"
	var seenClientIDs []string
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			ClientID      string `json:"client_id"`
			GrantType     string `json:"grant_type"`
			RefreshReason string `json:"refresh_reason"`
			RefreshToken  string `json:"refresh_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		seenClientIDs = append(seenClientIDs, payload.ClientID)
		if payload.ClientID != customClientID || payload.GrantType != "refresh_token" || payload.RefreshToken != "rt" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"at-custom","refresh_token":"rt-custom","token_type":"bearer","expires_in":3600}`)
	}))

	resp, err := s.svc.RefreshTokenWithClientID(s.ctx, "rt", "", customClientID)
	require.NoError(s.T(), err, "RefreshTokenWithClientID")
	require.Equal(s.T(), "at-custom", resp.AccessToken)
	require.Equal(s.T(), "rt-custom", resp.RefreshToken)
	require.Equal(s.T(), []string{customClientID}, seenClientIDs)
}

func (s *OpenAIOAuthServiceSuite) TestNonSuccessStatus_IncludesBody() {
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "bad")
	}))

	_, err := s.svc.ExchangeCode(s.ctx, "code", "ver", openai.DefaultRedirectURI, "", "")
	require.Error(s.T(), err)
	require.ErrorContains(s.T(), err, "status 400")
	require.ErrorContains(s.T(), err, "bad")
}

func (s *OpenAIOAuthServiceSuite) TestRequestError_ClosedServer() {
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	s.srv.Close()

	_, err := s.svc.ExchangeCode(s.ctx, "code", "ver", openai.DefaultRedirectURI, "", "")
	require.Error(s.T(), err)
	require.ErrorContains(s.T(), err, "request failed")
}

func (s *OpenAIOAuthServiceSuite) TestExchangeCode_RequestErrorWithoutProxyReturnsProxyHint() {
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	s.srv.Close()

	_, err := s.svc.ExchangeCode(s.ctx, "code", "ver", openai.DefaultRedirectURI, "", "")

	require.Error(s.T(), err)
	require.Equal(s.T(), "OPENAI_OAUTH_PROXY_REQUIRED", infraerrors.Reason(err))
	require.Contains(s.T(), infraerrors.Message(err), "no proxy is configured")
}

func (s *OpenAIOAuthServiceSuite) TestContextCancel() {
	started := make(chan struct{})
	block := make(chan struct{})
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-block
	}))

	ctx, cancel := context.WithCancel(s.ctx)

	done := make(chan error, 1)
	go func() {
		_, err := s.svc.ExchangeCode(ctx, "code", "ver", openai.DefaultRedirectURI, "", "")
		done <- err
	}()

	<-started
	cancel()
	close(block)

	err := <-done
	require.Error(s.T(), err)
}

func (s *OpenAIOAuthServiceSuite) TestExchangeCode_UsesProvidedRedirectURI() {
	want := "http://localhost:9999/cb"
	errCh := make(chan string, 1)
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if got := r.PostForm.Get("redirect_uri"); got != want {
			errCh <- "redirect_uri mismatch"
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"at","token_type":"bearer","expires_in":1}`)
	}))

	_, err := s.svc.ExchangeCode(s.ctx, "code", "ver", want, "", "")
	require.NoError(s.T(), err, "ExchangeCode")
	select {
	case msg := <-errCh:
		require.Fail(s.T(), msg)
	default:
	}
}

func (s *OpenAIOAuthServiceSuite) TestExchangeCode_UseProvidedClientID() {
	wantClientID := "custom-exchange-client-id"
	errCh := make(chan string, 1)
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if got := r.PostForm.Get("client_id"); got != wantClientID {
			errCh <- "client_id mismatch"
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"at","token_type":"bearer","expires_in":1}`)
	}))

	_, err := s.svc.ExchangeCode(s.ctx, "code", "ver", openai.DefaultRedirectURI, "", wantClientID)
	require.NoError(s.T(), err, "ExchangeCode")
	select {
	case msg := <-errCh:
		require.Fail(s.T(), msg)
	default:
	}
}

func (s *OpenAIOAuthServiceSuite) TestTokenURL_CanBeOverriddenWithQuery() {
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		s.received <- r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"at","token_type":"bearer","expires_in":1}`)
	}))
	s.svc.tokenURL = s.srv.URL + "?x=1"

	_, err := s.svc.ExchangeCode(s.ctx, "code", "ver", openai.DefaultRedirectURI, "", "")
	require.NoError(s.T(), err, "ExchangeCode")
	select {
	case <-s.received:
	default:
		require.Fail(s.T(), "expected server to receive request")
	}
}

func (s *OpenAIOAuthServiceSuite) TestExchangeCode_SuccessButInvalidJSON() {
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "not-valid-json")
	}))

	_, err := s.svc.ExchangeCode(s.ctx, "code", "ver", openai.DefaultRedirectURI, "", "")
	require.Error(s.T(), err, "expected error for invalid JSON response")
}

func (s *OpenAIOAuthServiceSuite) TestRefreshToken_NonSuccessStatus() {
	s.setupServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "unauthorized")
	}))

	_, err := s.svc.RefreshToken(s.ctx, "rt", "")
	require.Error(s.T(), err, "expected error for non-2xx status")
	require.ErrorContains(s.T(), err, "status 401")
}

func TestNewOpenAIOAuthClient_DefaultTokenURL(t *testing.T) {
	client := NewOpenAIOAuthClient()
	svc, ok := client.(*openaiOAuthService)
	require.True(t, ok)
	require.Equal(t, openai.TokenURL, svc.tokenURL)
}

func TestOpenAIOAuthServiceSuite(t *testing.T) {
	suite.Run(t, new(OpenAIOAuthServiceSuite))
}

func gzipBytesForTest(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, err := gw.Write(plain)
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	return buf.Bytes()
}

func TestOpenAIOAuthService_RustTLSBridge_ExchangeCode(t *testing.T) {
	const (
		rawCode      = "secret-auth-code~987*654321"
		rawVerifier  = "pkce-verifier~xyz*123"
		redirectURI  = "http://localhost:1455/auth/callback"
		customClient = "custom-exchange-client"
		bridgeSecret = "oauth-bridge-secret"
	)

	var hits atomic.Int32
	var gotAccountTag string

	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/oauth/token", r.URL.Path)
		require.Equal(t, openai.TokenURL, r.Header.Get(httpclient.HeaderBridgeTargetURL))
		require.Equal(t, bridgeSecret, r.Header.Get(httpclient.HeaderBridgeAuth))
		require.Equal(t, "socks5h://u:p@198.51.100.21:1080", r.Header.Get(httpclient.HeaderBridgeProxyURL))
		_, hasUA := r.Header["User-Agent"]
		require.False(t, hasUA, "ExchangeCode must omit User-Agent completely on the wire")
		require.Empty(t, r.Header.Get("originator"), "ExchangeCode must omit originator")
		require.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
		require.Empty(t, r.Header.Get("Accept"), "ExchangeCode must omit hardcoded Accept header")
		require.Empty(t, r.Header.Get("Accept-Encoding"))

		gotAccountTag = r.Header.Get(httpclient.HeaderBridgeAccountID)
		require.True(t, strings.HasPrefix(gotAccountTag, "oauth-code-"))
		require.Len(t, gotAccountTag, len("oauth-code-")+16)
		require.NotContains(t, gotAccountTag, rawCode)

		rawBody, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		wantBody := "grant_type=authorization_code" +
			"&client_id=custom-exchange-client" +
			"&code=secret-auth-code%7E987*654321" +
			"&redirect_uri=" + url.QueryEscape(redirectURI) +
			"&code_verifier=pkce-verifier%7Exyz*123"
		require.Equal(t, wantBody, string(rawBody))

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"at-bridged","refresh_token":"rt-bridged","token_type":"Bearer","expires_in":3600}`)
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, bridgeSecret)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com,auth.openai.com")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex,/oauth/token")

	svc := NewOpenAIOAuthClient()
	resp, err := svc.ExchangeCode(
		context.Background(),
		rawCode,
		rawVerifier,
		redirectURI,
		"socks5://u:p@198.51.100.21:1080",
		customClient,
	)
	require.NoError(t, err)
	require.Equal(t, int32(1), hits.Load())
	require.Equal(t, "at-bridged", resp.AccessToken)
	require.Equal(t, "rt-bridged", resp.RefreshToken)
	require.Equal(t, int64(3600), resp.ExpiresIn)
	require.NotEmpty(t, gotAccountTag)
}

func TestOpenAIOAuthService_RustTLSBridge_RefreshTokenPerAccountIsolation(t *testing.T) {
	const (
		rtOne        = "rt-secret-account-alpha-111111"
		rtTwo        = "rt-secret-account-beta-222222"
		customClient = "custom-refresh-client"
		bridgeSecret = "refresh-bridge-secret"
		sharedProxy  = "socks5://proxyu:proxyp@198.51.100.22:1080"
	)

	var seenTags []string
	var seenBodies []string
	wantUA, wantOriginator := service.CodexCanonicalAuthIdentity()

	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/oauth/token", r.URL.Path)
		require.Equal(t, openai.TokenURL, r.Header.Get(httpclient.HeaderBridgeTargetURL))
		require.Equal(t, bridgeSecret, r.Header.Get(httpclient.HeaderBridgeAuth))
		require.Equal(t, "socks5h://proxyu:proxyp@198.51.100.22:1080", r.Header.Get(httpclient.HeaderBridgeProxyURL))
		require.Equal(t, wantUA, r.Header.Get("User-Agent"))
		require.Equal(t, wantOriginator, r.Header.Get("originator"))
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.Empty(t, r.Header.Get("Accept"), "RefreshToken must omit hardcoded Accept header")
		require.Empty(t, r.Header.Get("Accept-Encoding"))

		tag := r.Header.Get(httpclient.HeaderBridgeAccountID)
		require.True(t, strings.HasPrefix(tag, "oauth-rt-"))
		require.Len(t, tag, len("oauth-rt-")+16)
		require.NotContains(t, tag, rtOne)
		require.NotContains(t, tag, rtTwo)
		seenTags = append(seenTags, tag)

		rawBody, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		seenBodies = append(seenBodies, string(rawBody))

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"at-refreshed","refresh_token":"rt-next","token_type":"Bearer","expires_in":7200}`)
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, bridgeSecret)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com,auth.openai.com")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex,/oauth/token")

	svc := NewOpenAIOAuthClient()
	resp1, err := svc.RefreshTokenWithClientID(
		openai.WithCodexRefreshReason(context.Background(), "scheduled"),
		rtOne,
		sharedProxy,
		customClient,
	)
	require.NoError(t, err)
	require.Equal(t, "at-refreshed", resp1.AccessToken)
	require.Equal(t, "rt-next", resp1.RefreshToken)

	resp2, err := svc.RefreshTokenWithClientID(context.Background(), rtTwo, sharedProxy, customClient)
	require.NoError(t, err)
	require.Equal(t, "at-refreshed", resp2.AccessToken)

	require.Equal(t, []string{
		`{"client_id":"custom-refresh-client","grant_type":"refresh_token","refresh_reason":"scheduled","refresh_token":"` + rtOne + `"}`,
		`{"client_id":"custom-refresh-client","grant_type":"refresh_token","refresh_reason":"forced","refresh_token":"` + rtTwo + `"}`,
	}, seenBodies)
	require.Len(t, seenTags, 2)
	require.NotEqual(t, seenTags[0], seenTags[1], "different refresh tokens must isolate into distinct bridge account pools")
}

func TestOpenAIOAuthService_RustTLSBridge_GzipNon2xxAndFailFastProxy(t *testing.T) {
	var hits atomic.Int32
	var mode atomic.Int32

	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch mode.Load() {
		case 1:
			// Gzip-encoded 200 JSON response.
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzipBytesForTest(t, []byte(`{"access_token":"at-gzip","refresh_token":"rt-gzip","token_type":"Bearer","expires_in":1800}`)))
		case 2:
			// Non-2xx gzip-encoded error response on RefreshToken.
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write(gzipBytesForTest(t, []byte(`{"error":"invalid_grant","error_description":"refresh_token_reused"}`)))
		case 3:
			// Non-2xx plain error response on ExchangeCode.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
		case 4:
			// 200 OK with invalid JSON.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "not-valid-json")
		}
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "gzip-test-secret")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com,auth.openai.com")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex,/oauth/token")

	svc := NewOpenAIOAuthClient()

	// 1. Gzip-encoded 200 JSON response decodes cleanly.
	mode.Store(1)
	resp, err := svc.RefreshTokenWithClientID(context.Background(), "rt-gzip-in", "http://u:p@198.51.100.23:8080", "")
	require.NoError(t, err)
	require.Equal(t, "at-gzip", resp.AccessToken)
	require.Equal(t, "rt-gzip", resp.RefreshToken)
	require.Equal(t, int64(1800), resp.ExpiresIn)

	// 2. Non-2xx gzip error response on refresh returns OPENAI_OAUTH_TOKEN_REFRESH_FAILED with decoded body.
	mode.Store(2)
	_, err = svc.RefreshTokenWithClientID(context.Background(), "rt-expired", "http://u:p@198.51.100.23:8080", "")
	require.Error(t, err)
	require.Equal(t, "OPENAI_OAUTH_TOKEN_REFRESH_FAILED", infraerrors.Reason(err))
	require.ErrorContains(t, err, "status 401")
	require.ErrorContains(t, err, "refresh_token_reused")

	// 3. Non-2xx plain error response on exchange returns OPENAI_OAUTH_TOKEN_EXCHANGE_FAILED with body.
	mode.Store(3)
	_, err = svc.ExchangeCode(context.Background(), "bad-code", "ver", "", "http://u:p@198.51.100.23:8080", "")
	require.Error(t, err)
	require.Equal(t, "OPENAI_OAUTH_TOKEN_EXCHANGE_FAILED", infraerrors.Reason(err))
	require.ErrorContains(t, err, "status 400")
	require.ErrorContains(t, err, "invalid_grant")

	// 4. 200 OK invalid JSON returns OPENAI_OAUTH_REQUEST_FAILED (not OPENAI_OAUTH_PROXY_REQUIRED).
	mode.Store(4)
	_, err = svc.ExchangeCode(context.Background(), "code-bad-json", "ver", "", "", "")
	require.Error(t, err)
	require.Equal(t, "OPENAI_OAUTH_REQUEST_FAILED", infraerrors.Reason(err))

	// 5. Invalid proxy fails fast with OPENAI_OAUTH_CLIENT_INIT_FAILED without calling the bridge.
	hitsBefore := hits.Load()
	_, err = svc.ExchangeCode(context.Background(), "code-bad-proxy", "ver", "", "ftp://invalid-proxy:21", "")
	require.Error(t, err)
	require.Equal(t, "OPENAI_OAUTH_CLIENT_INIT_FAILED", infraerrors.Reason(err))
	_, err = svc.RefreshTokenWithClientID(context.Background(), "rt-bad-proxy", "ftp://invalid-proxy:21", "")
	require.Error(t, err)
	require.Equal(t, "OPENAI_OAUTH_CLIENT_INIT_FAILED", infraerrors.Reason(err))
	require.Equal(t, hitsBefore, hits.Load(), "invalid proxy must fail fast and never fall back to direct")

	// 6. Unreachable bridge preserves no-proxy hint vs OPENAI_OAUTH_REQUEST_FAILED semantics.
	bridgeSrv.Close()
	_, err = svc.RefreshTokenWithClientID(context.Background(), "rt-down", "", "")
	require.Error(t, err)
	require.Equal(t, "OPENAI_OAUTH_PROXY_REQUIRED", infraerrors.Reason(err))

	_, err = svc.RefreshTokenWithClientID(context.Background(), "rt-down", "http://u:p@198.51.100.23:8080", "")
	require.Error(t, err)
	require.Equal(t, "OPENAI_OAUTH_REQUEST_FAILED", infraerrors.Reason(err))
}

func TestOpenAIOAuthService_RustTLSBridge_RefreshTokenUnifiedAccountPoolAndContextUA(t *testing.T) {
	const (
		bridgeSecret = "unified-pool-secret"
		sharedProxy  = "socks5://u:p@198.51.100.55:1080"
		customMacUA  = "codex_cli_rs/0.125.0 (Mac OS 15.3.1; arm64) iTerm.app"
	)
	wantUA, wantOrig := service.ResolveCodexAuthIdentity(customMacUA)

	var seen []struct {
		tag         string
		userAgent   string
		hasUA       bool
		originator  string
		headerOrder string
	}
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hasUA := r.Header["User-Agent"]
		seen = append(seen, struct {
			tag         string
			userAgent   string
			hasUA       bool
			originator  string
			headerOrder string
		}{
			tag:         r.Header.Get(httpclient.HeaderBridgeAccountID),
			userAgent:   r.Header.Get("User-Agent"),
			hasUA:       hasUA,
			originator:  r.Header.Get("originator"),
			headerOrder: r.Header.Get(httpclient.HeaderBridgeHeaderOrder),
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"at-unified","refresh_token":"rt-unified","token_type":"Bearer","expires_in":3600}`)
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, bridgeSecret)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com,auth.openai.com")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex,/oauth/token")

	svc := NewOpenAIOAuthClient()
	ctx := httpclient.WithBridgeAccountID(context.Background(), "sub2api-77")
	ctx = openai.WithCodexUserAgent(ctx, customMacUA)
	ctx = openai.WithCodexRefreshReason(ctx, "scheduled")

	// 1. RefreshToken uses unified sub2api-77 pool tag AND account persona/custom UA.
	resp, err := svc.RefreshTokenWithClientID(ctx, "rt-account-77", sharedProxy, "")
	require.NoError(t, err)
	require.Equal(t, "at-unified", resp.AccessToken)

	// 2. ExchangeCode respects unified sub2api-77 pool tag (e.g. re-auth of existing account)
	// while still omitting User-Agent/originator completely on /oauth/token code exchange.
	resp, err = svc.ExchangeCode(ctx, "auth-code-77", "pkce-ver", "", sharedProxy, "")
	require.NoError(t, err)
	require.Equal(t, "at-unified", resp.AccessToken)

	// 3. ExchangeCode without BridgeAccountID in ctx falls back to oauth-code-<16hex>.
	resp, err = svc.ExchangeCode(context.Background(), "auth-code-cold-start", "pkce-ver", "", sharedProxy, "")
	require.NoError(t, err)
	require.Equal(t, "at-unified", resp.AccessToken)

	require.Len(t, seen, 3)
	require.Equal(t, "sub2api-77", seen[0].tag)
	require.Equal(t, wantUA, seen[0].userAgent)
	require.Equal(t, wantOrig, seen[0].originator)
	require.Equal(t, "content-type,originator,user-agent", seen[0].headerOrder)

	require.Equal(t, "sub2api-77", seen[1].tag)
	require.False(t, seen[1].hasUA, "ExchangeCode must omit User-Agent even when ctx carries Codex UA")
	require.Empty(t, seen[1].originator, "ExchangeCode must omit originator")
	require.Equal(t, "content-type", seen[1].headerOrder)

	require.Equal(t, service.OpenAIOAuthBridgeAccountTag("oauth-code-", "auth-code-cold-start"), seen[2].tag)
	require.False(t, seen[2].hasUA)
	require.Empty(t, seen[2].originator)
	require.Equal(t, "content-type", seen[2].headerOrder)
}

func makeTestOpenAIIDTokenForBridge(t *testing.T, acctID, userID string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(map[string]any{
		"email": "coldstart@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": acctID,
			"chatgpt_user_id":    userID,
			"chatgpt_plan_type":  "plus",
		},
	})
	require.NoError(t, err)
	return header + "." + base64.RawURLEncoding.EncodeToString(payloadBytes) + ".sig"
}

func TestOpenAIOAuthService_RustTLSBridge_ColdStartExchangeAndEnrichUnifiedPool(t *testing.T) {
	sharedReqClients = sync.Map{}
	const (
		bridgeSecret = "cold-start-unified-secret"
		rawCode      = "cold-start-code-abc123"
		acctID       = "acct-cold-start-001"
		userID       = "user-cold-start-001"
	)
	idToken := makeTestOpenAIIDTokenForBridge(t, acctID, userID)

	type bridgeCall struct {
		method      string
		path        string
		bridgeTag   string
		headerOrder string
		userAgent   string
		originator  string
		accept      string
		accountID   string
		origin      string
		referer     string
	}

	var (
		mu    sync.Mutex
		calls []bridgeCall
	)
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, bridgeCall{
			method:      r.Method,
			path:        r.URL.Path,
			bridgeTag:   r.Header.Get(httpclient.HeaderBridgeAccountID),
			headerOrder: r.Header.Get(httpclient.HeaderBridgeHeaderOrder),
			userAgent:   r.Header.Get("User-Agent"),
			originator:  r.Header.Get("Originator"),
			accept:      r.Header.Get("Accept"),
			accountID:   r.Header.Get("ChatGPT-Account-ID"),
			origin:      r.Header.Get("Origin"),
			referer:     r.Header.Get("Referer"),
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/oauth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "at-cold-start",
				"refresh_token": "rt-cold-start",
				"id_token":      idToken,
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		case strings.HasPrefix(r.URL.Path, "/backend-api/accounts/check"):
			_, _ = io.WriteString(w, `{"accounts":{"`+acctID+`":{"account":{"account_id":"`+acctID+`","plan_type":"plus","is_default":true}}}}`)
		case r.URL.Path == "/backend-api/subscriptions":
			_, _ = io.WriteString(w, `{"plan_type":"plus","active_until":"2027-01-01T00:00:00Z"}`)
		case r.URL.Path == "/backend-api/settings/account_user_setting":
			_, _ = io.WriteString(w, `{"ok":true}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer bridgeSrv.Close()

	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, bridgeSecret)
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com,auth.openai.com")
	t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/oauth/token,/backend-api/accounts,/backend-api/subscriptions,/backend-api/settings")
	t.Setenv(EnvOpenAIPrivacyKeepFirefox, "false")

	oauthSvc := service.NewOpenAIOAuthService(nil, NewOpenAIOAuthClient())
	defer oauthSvc.Stop()
	oauthSvc.SetPrivacyClientFactory(CreatePrivacyReqClient)

	extractState := func(t *testing.T, authURL string) string {
		t.Helper()
		parsed, err := url.Parse(authURL)
		require.NoError(t, err)
		state := parsed.Query().Get("state")
		require.NotEmpty(t, state)
		return state
	}

	// 1. Cold-start new account: ExchangeCode (/oauth/token) + enrichTokenInfo (accounts/check, subscriptions, settings)
	// MUST all emit the exact same non-empty X-Bridge-Account-Id ("oauth-code-<16hex>"), eliminating auth:<hash> orphan pools.
	authRes1, err := oauthSvc.GenerateAuthURL(context.Background(), nil, "", "")
	require.NoError(t, err)
	tokenInfo1, err := oauthSvc.ExchangeCode(context.Background(), &service.OpenAIExchangeCodeInput{
		SessionID: authRes1.SessionID,
		Code:      rawCode,
		State:     extractState(t, authRes1.AuthURL),
	})
	require.NoError(t, err)
	require.Equal(t, "at-cold-start", tokenInfo1.AccessToken)
	require.Equal(t, "2027-01-01T00:00:00Z", tokenInfo1.SubscriptionExpiresAt)
	require.Equal(t, service.PrivacyModeTrainingOff, tokenInfo1.PrivacyMode)

	wantColdStartTag := service.OpenAIOAuthBridgeAccountTag("oauth-code-", rawCode)
	require.True(t, strings.HasPrefix(wantColdStartTag, "oauth-code-"))
	require.Len(t, wantColdStartTag, len("oauth-code-")+16)

	mu.Lock()
	coldStartCalls := append([]bridgeCall(nil), calls...)
	calls = nil
	mu.Unlock()

	require.Len(t, coldStartCalls, 4, "expected /oauth/token + accounts/check + subscriptions + settings")
	wantCanonicalUA, wantOriginator := service.CodexCanonicalAuthIdentity()
	for i, call := range coldStartCalls {
		require.Equal(t, wantColdStartTag, call.bridgeTag, "call #%d (%s) must share unified pre-DB pool tag", i, call.path)
		require.NotEmpty(t, call.bridgeTag)
		require.False(t, strings.HasPrefix(call.bridgeTag, "auth:"), "must never fall back to auth:* orphan pool")
		if i == 0 {
			require.Equal(t, "/oauth/token", call.path)
			require.Equal(t, "content-type", call.headerOrder)
			require.Empty(t, call.userAgent)
			require.Empty(t, call.originator)
		} else {
			require.Equal(t, wantCanonicalUA, call.userAgent, call.path)
			require.Equal(t, wantOriginator, call.originator, call.path)
			require.Equal(t, "application/json", call.accept, call.path)
			require.Equal(t, acctID, call.accountID, call.path)
			require.Empty(t, call.origin, call.path)
			require.Empty(t, call.referer, call.path)
		}
	}
	require.Equal(t, "authorization,chatgpt-account-id,originator,accept,user-agent", coldStartCalls[1].headerOrder)
	require.Equal(t, "authorization,chatgpt-account-id,originator,accept,user-agent", coldStartCalls[2].headerOrder)
	require.Equal(t, "authorization,chatgpt-account-id,originator,accept,content-type,user-agent", coldStartCalls[3].headerOrder)

	// 2. Existing account re-authorization with sub2api-<id> & persona UA in ctx:
	// ALL 4 calls MUST preserve sub2api-888 throughout ExchangeCode and enrichTokenInfo.
	customPersonaUA := "codex_cli_rs/" + service.CodexCanonicalClientVersion() + " (Mac OS 15.3.1; arm64) iTerm.app"
	existingCtx := httpclient.WithBridgeAccountID(context.Background(), "sub2api-888")
	existingCtx = openai.WithCodexUserAgent(existingCtx, customPersonaUA)

	authRes2, err := oauthSvc.GenerateAuthURL(existingCtx, nil, "", "")
	require.NoError(t, err)
	_, err = oauthSvc.ExchangeCode(existingCtx, &service.OpenAIExchangeCodeInput{
		SessionID: authRes2.SessionID,
		Code:      "reauth-code-999",
		State:     extractState(t, authRes2.AuthURL),
	})
	require.NoError(t, err)

	mu.Lock()
	reauthCalls := append([]bridgeCall(nil), calls...)
	mu.Unlock()

	require.Len(t, reauthCalls, 4)
	for i, call := range reauthCalls {
		require.Equal(t, "sub2api-888", call.bridgeTag, "re-auth call #%d (%s) must preserve sub2api-888", i, call.path)
		if i > 0 {
			require.Equal(t, customPersonaUA, call.userAgent, call.path)
			require.Equal(t, acctID, call.accountID, call.path)
		}
	}
}
