//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func newCodexCompressionAccount(accountType string, extra map[string]any) *Account {
	return &Account{ID: 41, Platform: PlatformOpenAI, Type: accountType, Extra: extra}
}

func codexCompressionEnabledAccount() *Account {
	return newCodexCompressionAccount(AccountTypeOAuth, map[string]any{"codex_request_compression": true})
}

func newCodexUpstreamTestRequest(t *testing.T, target string, body []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, target, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("content-type", "application/json")
	return req
}

func decodeZstd(t *testing.T, compressed []byte) []byte {
	t.Helper()
	decoder, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer decoder.Close()
	decoded, err := decoder.DecodeAll(compressed, nil)
	require.NoError(t, err)
	return decoded
}

func readRequestBody(t *testing.T, body io.Reader) []byte {
	t.Helper()
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	return data
}

func codexCompressionTestBody() []byte {
	return []byte(`{"model":"gpt-5.4","input":[` +
		strings.Repeat(`{"type":"message","role":"user","content":[{"type":"input_text","text":"hello world"}]},`, 200) +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"done"}]}],"stream":true}`)
}

func TestApplyCodexRequestCompressionCompressesCodexResponses(t *testing.T) {
	body := codexCompressionTestBody()
	req := newCodexUpstreamTestRequest(t, chatgptCodexURL, body)

	require.NoError(t, applyCodexRequestCompression(req, codexCompressionEnabledAccount()))

	require.Equal(t, "zstd", req.Header.Get("Content-Encoding"))
	require.Equal(t, "application/json", req.Header.Get("content-type"))
	wire := readRequestBody(t, req.Body)
	require.Less(t, len(wire), len(body)/4)
	require.Equal(t, int64(len(wire)), req.ContentLength)
	require.Equal(t, body, decodeZstd(t, wire))

	// Retries replay the compressed body, consistent with the header.
	replay, err := req.GetBody()
	require.NoError(t, err)
	require.Equal(t, wire, readRequestBody(t, replay))
}

func TestApplyCodexRequestCompressionSkipsWhenNotApplicable(t *testing.T) {
	body := codexCompressionTestBody()
	tests := []struct {
		name    string
		account *Account
		target  string
		prepare func(req *http.Request)
	}{
		{name: "nil account", account: nil, target: chatgptCodexURL},
		{name: "switch missing", account: newCodexCompressionAccount(AccountTypeOAuth, nil), target: chatgptCodexURL},
		{
			name:    "switch off",
			account: newCodexCompressionAccount(AccountTypeOAuth, map[string]any{"codex_request_compression": false}),
			target:  chatgptCodexURL,
		},
		{
			name:    "non-boolean switch",
			account: newCodexCompressionAccount(AccountTypeOAuth, map[string]any{"codex_request_compression": "true"}),
			target:  chatgptCodexURL,
		},
		{
			name:    "API key account",
			account: newCodexCompressionAccount(AccountTypeAPIKey, map[string]any{"codex_request_compression": true}),
			target:  chatgptCodexURL,
		},
		{name: "compact sub-path", account: codexCompressionEnabledAccount(), target: chatgptCodexURL + "/compact"},
		{name: "platform API", account: codexCompressionEnabledAccount(), target: openaiPlatformAPIURL},
		{name: "custom base URL", account: codexCompressionEnabledAccount(), target: "https://relay.example.com/backend-api/codex/responses"},
		{
			name:    "already encoded",
			account: codexCompressionEnabledAccount(),
			target:  chatgptCodexURL,
			prepare: func(req *http.Request) { req.Header.Set("Content-Encoding", "gzip") },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newCodexUpstreamTestRequest(t, tt.target, body)
			wantEncoding := ""
			if tt.prepare != nil {
				tt.prepare(req)
				wantEncoding = req.Header.Get("Content-Encoding")
			}

			require.NoError(t, applyCodexRequestCompression(req, tt.account))

			require.Equal(t, wantEncoding, req.Header.Get("Content-Encoding"))
			require.Equal(t, int64(len(body)), req.ContentLength)
			require.Equal(t, body, readRequestBody(t, req.Body))
		})
	}
}

func TestApplyCodexRequestCompressionSkipsEmptyBody(t *testing.T) {
	req := newCodexUpstreamTestRequest(t, chatgptCodexURL, nil)
	require.NoError(t, applyCodexRequestCompression(req, codexCompressionEnabledAccount()))
	require.Empty(t, req.Header.Get("Content-Encoding"))
}

func TestApplyCodexRequestCompressionSupportsSetupTokenAccounts(t *testing.T) {
	account := newCodexCompressionAccount(AccountTypeSetupToken, map[string]any{"codex_request_compression": true})
	require.True(t, account.IsCodexRequestCompressionEnabled())

	req := newCodexUpstreamTestRequest(t, chatgptCodexURL, codexCompressionTestBody())
	require.NoError(t, applyCodexRequestCompression(req, account))
	require.Equal(t, "zstd", req.Header.Get("Content-Encoding"))
}

// codexCompressionCaptureUpstream records the last request it receives.
type codexCompressionCaptureUpstream struct {
	header http.Header
	body   []byte
	length int64
}

func (u *codexCompressionCaptureUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.header = req.Header.Clone()
	u.length = req.ContentLength
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	u.body = body
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
}

func (u *codexCompressionCaptureUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func TestDoOpenAIUpstreamSendsCompressedCodexPassthroughBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := codexCompressionEnabledAccount()
	account.Credentials = map[string]any{"chatgpt_account_id": "account-compression"}
	body := codexCompressionTestBody()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))

	upstream := &codexCompressionCaptureUpstream{}
	svc := &OpenAIGatewayService{httpUpstream: upstream}

	req, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, body, "oauth-token")
	require.NoError(t, err)
	// The builder leaves the body untouched; compression happens on send.
	require.Empty(t, req.Header.Get("Content-Encoding"))

	resp, err := svc.doOpenAIUpstream(req, "", account)
	require.NoError(t, err)
	_ = resp.Body.Close()

	require.Equal(t, "zstd", upstream.header.Get("Content-Encoding"))
	require.Equal(t, int64(len(upstream.body)), upstream.length)
	require.Equal(t, body, decodeZstd(t, upstream.body))
}

func TestDoOpenAIUpstreamKeepsCodexBodyWhenAccountSwitchOff(t *testing.T) {
	account := newCodexCompressionAccount(AccountTypeOAuth, nil)
	body := codexCompressionTestBody()
	upstream := &codexCompressionCaptureUpstream{}
	svc := &OpenAIGatewayService{httpUpstream: upstream}

	resp, err := svc.doOpenAIUpstream(newCodexUpstreamTestRequest(t, chatgptCodexURL, body), "", account)
	require.NoError(t, err)
	_ = resp.Body.Close()

	require.Empty(t, upstream.header.Get("Content-Encoding"))
	require.Equal(t, body, upstream.body)
}

func TestAccountHasExplicitCodexRequestCompressionSetting(t *testing.T) {
	var nilAccount *Account
	enabled, explicit := nilAccount.HasExplicitCodexRequestCompressionSetting()
	require.False(t, enabled)
	require.False(t, explicit)

	enabled, explicit = newCodexCompressionAccount(AccountTypeOAuth, nil).HasExplicitCodexRequestCompressionSetting()
	require.False(t, enabled)
	require.False(t, explicit)

	enabled, explicit = newCodexCompressionAccount(AccountTypeOAuth, map[string]any{"codex_request_compression": "true"}).HasExplicitCodexRequestCompressionSetting()
	require.False(t, enabled)
	require.False(t, explicit)

	enabled, explicit = newCodexCompressionAccount(AccountTypeOAuth, map[string]any{"codex_request_compression": false}).HasExplicitCodexRequestCompressionSetting()
	require.False(t, enabled)
	require.True(t, explicit)

	enabled, explicit = newCodexCompressionAccount(AccountTypeOAuth, map[string]any{"codex_request_compression": true}).HasExplicitCodexRequestCompressionSetting()
	require.True(t, enabled)
	require.True(t, explicit)
}

func TestDoOpenAIUpstreamGlobalDefaultCodexRequestCompression(t *testing.T) {
	body := codexCompressionTestBody()
	cfgEnabled := &config.Config{}
	cfgEnabled.Gateway.OpenAICodexRequestCompressionDefault = true

	t.Run("global default true compresses unconfigured OAuth account", func(t *testing.T) {
		account := newCodexCompressionAccount(AccountTypeOAuth, nil)
		upstream := &codexCompressionCaptureUpstream{}
		svc := &OpenAIGatewayService{cfg: cfgEnabled, httpUpstream: upstream}

		resp, err := svc.doOpenAIUpstream(newCodexUpstreamTestRequest(t, chatgptCodexURL, body), "", account)
		require.NoError(t, err)
		_ = resp.Body.Close()

		require.Equal(t, "zstd", upstream.header.Get("Content-Encoding"))
		require.Equal(t, int64(len(upstream.body)), upstream.length)
		require.Less(t, len(upstream.body), len(body)/4)
		require.Equal(t, body, decodeZstd(t, upstream.body))
	})

	t.Run("global default true compresses unconfigured SetupToken account", func(t *testing.T) {
		account := newCodexCompressionAccount(AccountTypeSetupToken, nil)
		upstream := &codexCompressionCaptureUpstream{}
		svc := &OpenAIGatewayService{cfg: cfgEnabled, httpUpstream: upstream}

		resp, err := svc.doOpenAIUpstream(newCodexUpstreamTestRequest(t, chatgptCodexURL, body), "", account)
		require.NoError(t, err)
		_ = resp.Body.Close()

		require.Equal(t, "zstd", upstream.header.Get("Content-Encoding"))
		require.Equal(t, body, decodeZstd(t, upstream.body))
	})

	t.Run("explicit account false overrides global default true", func(t *testing.T) {
		account := newCodexCompressionAccount(AccountTypeOAuth, map[string]any{"codex_request_compression": false})
		upstream := &codexCompressionCaptureUpstream{}
		svc := &OpenAIGatewayService{cfg: cfgEnabled, httpUpstream: upstream}

		resp, err := svc.doOpenAIUpstream(newCodexUpstreamTestRequest(t, chatgptCodexURL, body), "", account)
		require.NoError(t, err)
		_ = resp.Body.Close()

		require.Empty(t, upstream.header.Get("Content-Encoding"))
		require.Equal(t, int64(len(body)), upstream.length)
		require.Equal(t, body, upstream.body)
	})

	t.Run("compact sub-path is never compressed even with global default true", func(t *testing.T) {
		account := newCodexCompressionAccount(AccountTypeOAuth, nil)
		upstream := &codexCompressionCaptureUpstream{}
		svc := &OpenAIGatewayService{cfg: cfgEnabled, httpUpstream: upstream}

		resp, err := svc.doOpenAIUpstream(newCodexUpstreamTestRequest(t, chatgptCodexURL+"/compact", body), "", account)
		require.NoError(t, err)
		_ = resp.Body.Close()

		require.Empty(t, upstream.header.Get("Content-Encoding"))
		require.Equal(t, int64(len(body)), upstream.length)
		require.Equal(t, body, upstream.body)
	})

	t.Run("API key account is never compressed even with global default true", func(t *testing.T) {
		account := newCodexCompressionAccount(AccountTypeAPIKey, map[string]any{"codex_request_compression": true})
		upstream := &codexCompressionCaptureUpstream{}
		svc := &OpenAIGatewayService{cfg: cfgEnabled, httpUpstream: upstream}

		resp, err := svc.doOpenAIUpstream(newCodexUpstreamTestRequest(t, chatgptCodexURL, body), "", account)
		require.NoError(t, err)
		_ = resp.Body.Close()

		require.Empty(t, upstream.header.Get("Content-Encoding"))
		require.Equal(t, int64(len(body)), upstream.length)
		require.Equal(t, body, upstream.body)
	})

	t.Run("preserves Content-Encoding zstd and Content-Length through Rust TLS bridge request preparation", func(t *testing.T) {
		var gotEncoding string
		var gotContentLength int64
		var gotHeaderOrder string
		var gotBody []byte

		bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotEncoding = r.Header.Get("Content-Encoding")
			gotContentLength = r.ContentLength
			gotHeaderOrder = r.Header.Get(httpclient.HeaderBridgeHeaderOrder)
			var readErr error
			gotBody, readErr = io.ReadAll(r.Body)
			require.NoError(t, readErr)
			w.WriteHeader(http.StatusOK)
		}))
		defer bridgeSrv.Close()

		t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
		t.Setenv(httpclient.EnvOpenAIRustTLSBridgeAuth, "zstd-bridge-secret")
		t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com")
		t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex")

		account := newCodexCompressionAccount(AccountTypeOAuth, nil)
		req := newCodexUpstreamTestRequest(t, chatgptCodexURL, body)
		req.Header.Set("Authorization", "Bearer tok-zstd")
		req.Header.Set("User-Agent", CodexCanonicalUserAgent())
		req.Header.Set("Originator", "codex_cli_rs")
		req.Header.Set("Accept", "text/event-stream")

		require.NoError(t, applyCodexRequestCompressionWithDefault(req, account, true))

		bridgeReq, handled, err := httpclient.PrepareRustTLSBridgeRequestWithAccountTag(req, "", "sub2api-41")
		require.NoError(t, err)
		require.True(t, handled)
		require.Equal(t, "zstd", bridgeReq.Header.Get("Content-Encoding"))
		require.Equal(t, req.ContentLength, bridgeReq.ContentLength)
		require.Contains(t, bridgeReq.Header.Get(httpclient.HeaderBridgeHeaderOrder), "content-type,content-encoding,originator")

		resp, err := httpclient.GetRustTLSBridgeClient(0).Do(bridgeReq)
		require.NoError(t, err)
		_ = resp.Body.Close()

		require.Equal(t, "zstd", gotEncoding)
		require.Equal(t, int64(len(gotBody)), gotContentLength)
		require.Positive(t, gotContentLength)
		require.Less(t, gotContentLength, int64(len(body)/4))
		require.Contains(t, gotHeaderOrder, "content-type,content-encoding,originator")
		require.Equal(t, body, decodeZstd(t, gotBody))
	})
}
