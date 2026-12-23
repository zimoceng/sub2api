package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/imroc/req/v3"
)

const (
	openAIOAuthBridgeResponseHeaderTimeout = 60 * time.Second
	openAIOAuthBridgeRequestTimeout        = 120 * time.Second
	openAIOAuthBridgeMaxBodyBytes          = 1 << 20
	openAIOAuthBridgeMaxErrorSnippetBytes  = 4096
)

// NewOpenAIOAuthClient creates a new OpenAI OAuth client
func NewOpenAIOAuthClient() service.OpenAIOAuthClient {
	return &openaiOAuthService{tokenURL: openai.TokenURL}
}

type openaiOAuthService struct {
	tokenURL string
}

func encodeWHATWGFormValue(value string) string {
	encoded := url.QueryEscape(value)
	encoded = strings.ReplaceAll(encoded, "~", "%7E")
	return strings.ReplaceAll(encoded, "%2A", "*")
}

func encodeOpenAIOAuthCodeExchangeForm(clientID, code, redirectURI, codeVerifier string) string {
	return "grant_type=authorization_code" +
		"&client_id=" + encodeWHATWGFormValue(clientID) +
		"&code=" + encodeWHATWGFormValue(code) +
		"&redirect_uri=" + encodeWHATWGFormValue(redirectURI) +
		"&code_verifier=" + encodeWHATWGFormValue(codeVerifier)
}

func (s *openaiOAuthService) ExchangeCode(ctx context.Context, code, codeVerifier, redirectURI, proxyURL, clientID string) (*openai.TokenResponse, error) {
	if redirectURI == "" {
		redirectURI = openai.DefaultRedirectURI
	}
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		clientID = openai.ClientID
	}

	formBody := encodeOpenAIOAuthCodeExchangeForm(clientID, code, redirectURI, codeVerifier)
	// Official Codex login OAuthClient sends WHATWG-ordered form body with ONLY
	// Content-Type: application/x-www-form-urlencoded (no User-Agent, no originator,
	// no Accept: application/json).
	if tokenResp, handled, err := s.tryDoRustTLSBridge(
		ctx,
		[]byte(formBody),
		"application/x-www-form-urlencoded",
		proxyURL,
		openAIOAuthBridgeAccountTag("oauth-code-", code),
		"",
		"",
		true,
		"OPENAI_OAUTH_TOKEN_EXCHANGE_FAILED",
		"token exchange failed",
	); handled {
		return tokenResp, err
	}

	client, err := createOpenAICodeExchangeReqClient(proxyURL)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_CLIENT_INIT_FAILED", "create HTTP client: %v", err)
	}

	var tokenResp openai.TokenResponse

	resp, err := client.R().
		SetContext(ctx).
		SetHeader("Content-Type", "application/x-www-form-urlencoded").
		SetBodyString(formBody).
		SetSuccessResult(&tokenResp).
		Post(s.tokenURL)

	if err != nil {
		if shouldReturnOpenAINoProxyHint(ctx, proxyURL, err) {
			return nil, newOpenAINoProxyHintError(err)
		}
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_REQUEST_FAILED", "request failed: %v", err)
	}

	if !resp.IsSuccessState() {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_TOKEN_EXCHANGE_FAILED", "token exchange failed: status %d, body: %s", resp.StatusCode, resp.String())
	}

	return &tokenResp, nil
}

func (s *openaiOAuthService) RefreshToken(ctx context.Context, refreshToken, proxyURL string) (*openai.TokenResponse, error) {
	return s.RefreshTokenWithClientID(ctx, refreshToken, proxyURL, "")
}

func (s *openaiOAuthService) RefreshTokenWithClientID(ctx context.Context, refreshToken, proxyURL string, clientID string) (*openai.TokenResponse, error) {
	// 调用方应始终传入正确的 client_id；为兼容旧数据，未指定时默认使用 OpenAI ClientID
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		clientID = openai.ClientID
	}
	return s.refreshTokenWithClientID(ctx, refreshToken, proxyURL, clientID)
}

func (s *openaiOAuthService) refreshTokenWithClientID(ctx context.Context, refreshToken, proxyURL, clientID string) (*openai.TokenResponse, error) {
	refreshReason := openai.CodexRefreshReasonFromContext(ctx)
	if refreshReason == "" {
		refreshReason = "forced"
	}
	// Exact official Codex CLI RefreshRequest JSON field order (no scope field).
	refreshRequest := struct {
		ClientID      string `json:"client_id"`
		GrantType     string `json:"grant_type"`
		RefreshReason string `json:"refresh_reason"`
		RefreshToken  string `json:"refresh_token"`
	}{
		ClientID:      clientID,
		GrantType:     "refresh_token",
		RefreshReason: refreshReason,
		RefreshToken:  refreshToken,
	}
	refreshBody, err := json.Marshal(refreshRequest)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_OAUTH_ENCODE_FAILED", "encode refresh payload: %v", err)
	}

	authUA, authOriginator := service.ResolveCodexAuthIdentity(openai.CodexUserAgentFromContext(ctx))
	accountTag := httpclient.BridgeAccountIDFromContext(ctx)
	if accountTag == "" {
		accountTag = openAIOAuthBridgeAccountTag("oauth-rt-", refreshToken)
	}
	if tokenResp, handled, err := s.tryDoRustTLSBridge(
		ctx,
		refreshBody,
		"application/json",
		proxyURL,
		accountTag,
		authUA,
		authOriginator,
		false,
		"OPENAI_OAUTH_TOKEN_REFRESH_FAILED",
		"token refresh failed",
	); handled {
		return tokenResp, err
	}

	client, err := createOpenAIReqClient(proxyURL)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_CLIENT_INIT_FAILED", "create HTTP client: %v", err)
	}

	var tokenResp openai.TokenResponse

	resp, err := client.R().
		SetContext(ctx).
		SetHeader("User-Agent", authUA).
		SetHeader("originator", authOriginator).
		SetHeader("Content-Type", "application/json").
		SetBodyBytes(refreshBody).
		SetSuccessResult(&tokenResp).
		Post(s.tokenURL)

	if err != nil {
		if shouldReturnOpenAINoProxyHint(ctx, proxyURL, err) {
			return nil, newOpenAINoProxyHintError(err)
		}
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_REQUEST_FAILED", "request failed: %v", err)
	}

	if !resp.IsSuccessState() {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_TOKEN_REFRESH_FAILED", "token refresh failed: status %d, body: %s", resp.StatusCode, resp.String())
	}

	return &tokenResp, nil
}

func (s *openaiOAuthService) tryDoRustTLSBridge(
	ctx context.Context,
	bodyBytes []byte,
	contentType string,
	proxyURL string,
	accountTag string,
	authUA string,
	authOriginator string,
	omitUserAgent bool,
	failureReason string,
	failureLabel string,
) (*openai.TokenResponse, bool, error) {
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(baseCtx, openAIOAuthBridgeRequestTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.tokenURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, false, nil
	}
	httpReq.Header.Set("Content-Type", contentType)
	if omitUserAgent {
		// Explicit empty User-Agent instructs Go net/http to omit the header
		// completely on the wire (never injecting Go-http-client/1.1).
		httpReq.Header["User-Agent"] = []string{""}
	} else {
		if authUA != "" {
			httpReq.Header.Set("User-Agent", authUA)
		}
		if authOriginator != "" {
			httpReq.Header.Set("originator", authOriginator)
		}
	}

	bridgeReq, handled, err := httpclient.PrepareRustTLSBridgeRequestWithAccountTag(httpReq, proxyURL, accountTag)
	if !handled {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_CLIENT_INIT_FAILED", "create HTTP client: %v", err)
	}

	client := httpclient.GetRustTLSBridgeClient(openAIOAuthBridgeResponseHeaderTimeout)
	resp, err := client.Do(bridgeReq)
	if err != nil {
		if shouldReturnOpenAINoProxyHint(ctx, proxyURL, err) {
			return nil, true, newOpenAINoProxyHintError(err)
		}
		return nil, true, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_REQUEST_FAILED", "request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, openAIOAuthBridgeMaxBodyBytes))
	if readErr != nil {
		if shouldReturnOpenAINoProxyHint(ctx, proxyURL, readErr) {
			return nil, true, newOpenAINoProxyHintError(readErr)
		}
		return nil, true, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_REQUEST_FAILED", "request failed: %v", readErr)
	}

	body, decompErr := decodeOpenAIOAuthResponseBody(rawBody, resp.Header.Get("Content-Encoding"))

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		errBody := body
		if decompErr != nil {
			errBody = rawBody
		}
		if len(errBody) > openAIOAuthBridgeMaxErrorSnippetBytes {
			errBody = errBody[:openAIOAuthBridgeMaxErrorSnippetBytes]
		}
		return nil, true, infraerrors.Newf(
			http.StatusBadGateway,
			failureReason,
			"%s: status %d, body: %s",
			failureLabel,
			resp.StatusCode,
			string(errBody),
		)
	}

	if decompErr != nil {
		return nil, true, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_REQUEST_FAILED", "request failed: decode response body: %v", decompErr)
	}

	var tokenResp openai.TokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return nil, true, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_REQUEST_FAILED", "request failed: decode token response: %v", err)
	}

	return &tokenResp, true, nil
}

func decodeOpenAIOAuthResponseBody(rawBody []byte, contentEncoding string) ([]byte, error) {
	ce := strings.ToLower(strings.TrimSpace(contentEncoding))
	if len(rawBody) == 0 || (ce != "gzip" && ce != "x-gzip") {
		return rawBody, nil
	}
	gr, err := gzip.NewReader(bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	defer func() { _ = gr.Close() }()
	return io.ReadAll(io.LimitReader(gr, openAIOAuthBridgeMaxBodyBytes))
}

func openAIOAuthBridgeAccountTag(prefix, secret string) string {
	hashPrefix := sha256HexPrefix(secret, 16)
	if hashPrefix == "" {
		return ""
	}
	return prefix + hashPrefix
}

func sha256HexPrefix(value string, hexLen int) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || hexLen <= 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	encoded := hex.EncodeToString(sum[:])
	if hexLen >= len(encoded) {
		return encoded
	}
	return encoded[:hexLen]
}

func createOpenAIReqClient(proxyURL string) (*req.Client, error) {
	return getSharedReqClient(reqClientOptions{
		ProxyURL: proxyURL,
		Timeout:  120 * time.Second,
	})
}

func createOpenAICodeExchangeReqClient(proxyURL string) (*req.Client, error) {
	return getSharedReqClient(reqClientOptions{
		ProxyURL:             proxyURL,
		Timeout:              120 * time.Second,
		OmitDefaultUserAgent: true,
	})
}

func shouldReturnOpenAINoProxyHint(ctx context.Context, proxyURL string, err error) bool {
	if strings.TrimSpace(proxyURL) != "" || err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	return !errors.Is(err, context.Canceled)
}

func newOpenAINoProxyHintError(cause error) error {
	return infraerrors.New(
		http.StatusBadGateway,
		"OPENAI_OAUTH_PROXY_REQUIRED",
		"OpenAI OAuth request failed: no proxy is configured and this server could not reach OpenAI directly. Select a proxy that can access OpenAI, then retry; if the authorization code has expired, regenerate the authorization URL.",
	).WithCause(cause)
}
