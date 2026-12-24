package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// ==================== P0-1 Tests ====================

func TestP0_1_BuildCodexCommonHeaders_MinimalOfficialCLIOnly(t *testing.T) {
	headers := buildCodexCommonHeaders(nil, "tok-abc", "acct-xyz", true)
	require.Equal(t, CodexCanonicalUserAgent(), headers["user-agent"])
	require.True(t, strings.HasPrefix(headers["user-agent"], "codex_cli_rs/"), "must preserve v0.2.30 codex_cli_rs identity")
	require.Equal(t, "Bearer tok-abc", headers["authorization"])
	require.Equal(t, "acct-xyz", headers["chatgpt-account-id"])
	require.Equal(t, "true", headers["x-openai-fedramp"])
	require.Len(t, headers, 4)

	for _, forbidden := range []string{
		"openai-beta", "oai-language", "originator", "accept",
		"sec-fetch-site", "sec-fetch-mode", "sec-fetch-dest", "priority",
	} {
		_, exists := headers[forbidden]
		require.False(t, exists, "forbidden header present: %s", forbidden)
	}

	nonFedRAMP := buildCodexCommonHeaders(nil, "tok-abc", "acct-xyz", false)
	require.Len(t, nonFedRAMP, 3)
	_, hasFedRAMP := nonFedRAMP["x-openai-fedramp"]
	require.False(t, hasFedRAMP)
}

func TestP0_1_PrivacyAndAccountEndpoints_CoherentBrowserDefaultsNoCodexUAOverwrite(t *testing.T) {
	var seen []struct {
		method      string
		path        string
		userAgent   string
		auth        string
		contentType string
		origin      string
		referer     string
		accept      string
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, struct {
			method      string
			path        string
			userAgent   string
			auth        string
			contentType string
			origin      string
			referer     string
			accept      string
		}{
			method:      r.Method,
			path:        r.URL.Path,
			userAgent:   r.Header.Get("User-Agent"),
			auth:        r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			origin:      r.Header.Get("Origin"),
			referer:     r.Header.Get("Referer"),
			accept:      r.Header.Get("Accept"),
		})
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/settings/account_user_setting":
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "/backend-api/accounts/check/v4-2023-04-27":
			_, _ = io.WriteString(w, `{"accounts":{"acct-1":{"account":{"account_id":"acct-1","plan_type":"plus","is_default":true}}}}`)
		case "/backend-api/subscriptions":
			_, _ = io.WriteString(w, `{"plan_type":"plus","active_until":"2026-12-31T00:00:00Z"}`)
		}
	}))
	defer srv.Close()

	oldSettings, oldCheck, oldSubs := openAISettingsURL, chatGPTAccountsCheckURL, chatGPTSubscriptionsURL
	openAISettingsURL = srv.URL + "/backend-api/settings/account_user_setting"
	chatGPTAccountsCheckURL = srv.URL + "/backend-api/accounts/check/v4-2023-04-27"
	chatGPTSubscriptionsURL = srv.URL + "/backend-api/subscriptions"
	t.Cleanup(func() {
		openAISettingsURL = oldSettings
		chatGPTAccountsCheckURL = oldCheck
		chatGPTSubscriptionsURL = oldSubs
	})

	// Mimic Firefox impersonated client (used when KEEP_FIREFOX=true or no Rust bridge):
	// openai_privacy_service MUST NOT overwrite Firefox UA with codex_cli_rs!
	factory := func(string) (*req.Client, error) {
		return req.C().SetTimeout(5 * time.Second).ImpersonateFirefox(), nil
	}

	require.Equal(t, PrivacyModeTrainingOff, disableOpenAITraining(context.Background(), factory, "tok-1", ""))
	acctInfo := fetchChatGPTAccountInfo(context.Background(), factory, "tok-1", "", "acct-1")
	require.NotNil(t, acctInfo)
	require.Equal(t, "plus", acctInfo.PlanType)
	require.Equal(t, "2026-12-31T00:00:00Z", fetchChatGPTSubscriptionExpiresAt(context.Background(), factory, "tok-1", "", "acct-1"))

	require.Len(t, seen, 3)
	for _, rec := range seen {
		require.Contains(t, rec.userAgent, "Firefox", rec.path)
		require.NotContains(t, rec.userAgent, "codex_cli_rs", rec.path)
		require.Equal(t, "Bearer tok-1", rec.auth, rec.path)
		require.Equal(t, "https://chatgpt.com", rec.origin, rec.path)
		require.Equal(t, "https://chatgpt.com/", rec.referer, rec.path)
		require.Equal(t, "application/json", rec.accept, rec.path)
	}
	require.Equal(t, http.MethodPatch, seen[0].method)
	require.Equal(t, "application/json", seen[0].contentType)
}

type p0_1OAuthClientStub struct {
	idToken string
}

func (s *p0_1OAuthClientStub) ExchangeCode(context.Context, string, string, string, string, string) (*openai.TokenResponse, error) {
	return &openai.TokenResponse{AccessToken: "at", RefreshToken: "rt", IDToken: s.idToken, ExpiresIn: 3600}, nil
}

func (s *p0_1OAuthClientStub) RefreshToken(ctx context.Context, rt, proxy string) (*openai.TokenResponse, error) {
	return s.RefreshTokenWithClientID(ctx, rt, proxy, "")
}

func (s *p0_1OAuthClientStub) RefreshTokenWithClientID(context.Context, string, string, string) (*openai.TokenResponse, error) {
	return &openai.TokenResponse{AccessToken: "at-new", RefreshToken: "rt-new", IDToken: s.idToken, ExpiresIn: 3600}, nil
}

func makeFakeOpenAIIDToken(t *testing.T, acctID, userID string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(map[string]any{
		"email": "user@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": acctID,
			"chatgpt_user_id":    userID,
			"chatgpt_plan_type":  "plus",
		},
	})
	require.NoError(t, err)
	return header + "." + base64.RawURLEncoding.EncodeToString(payloadBytes) + ".sig"
}

func TestP0_1_RefreshEnrichment24hThrottle(t *testing.T) {
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	info := &OpenAITokenInfo{ChatGPTAccountID: "throttle-acct-1", ChatGPTUserID: "throttle-user-1"}
	openAIRefreshEnrichLast.Delete("throttle-acct-1|throttle-user-1")
	t.Cleanup(func() { openAIRefreshEnrichLast.Delete("throttle-acct-1|throttle-user-1") })

	// Pure check does not mutate timestamp until enrichment succeeds.
	require.True(t, shouldEnrichOpenAITokenOnRefresh(info, t0))
	require.True(t, shouldEnrichOpenAITokenOnRefresh(info, t0.Add(time.Minute)))
	recordOpenAITokenRefreshEnriched(info, t0)
	require.False(t, shouldEnrichOpenAITokenOnRefresh(info, t0.Add(23*time.Hour+59*time.Minute)))
	require.True(t, shouldEnrichOpenAITokenOnRefresh(info, t0.Add(24*time.Hour)))

	// End-to-end via RefreshTokenWithClientID:
	// 1) Failed enrichment MUST NOT record timestamp so next refresh retries.
	// 2) Successful enrichment records timestamp so second refresh within 24h skips.
	acctID := "e2e-throttle-acct-" + uuid.NewString()
	userID := "e2e-throttle-user"
	t.Cleanup(func() { openAIRefreshEnrichLast.Delete(acctID + "|" + userID) })

	var enrichHits atomic.Int32
	var shouldFail atomic.Bool
	shouldFail.Store(true)
	svc := NewOpenAIOAuthService(nil, &p0_1OAuthClientStub{idToken: makeFakeOpenAIIDToken(t, acctID, userID)})
	defer svc.Stop()
	svc.SetPrivacyClientFactory(func(string) (*req.Client, error) {
		enrichHits.Add(1)
		if shouldFail.Load() {
			return nil, errors.New("transient failure")
		}
		c := req.C().SetTimeout(5 * time.Second)
		c.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
			return func(r *http.Request) (*http.Response, error) {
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

	_, err := svc.RefreshTokenWithClientID(context.Background(), "rt-fail", "", "")
	require.NoError(t, err)
	afterFailHits := enrichHits.Load()
	require.Positive(t, afterFailHits)

	// Because previous enrichment failed, the next refresh MUST retry and succeed.
	shouldFail.Store(false)
	_, err = svc.RefreshTokenWithClientID(context.Background(), "rt-ok-1", "", "")
	require.NoError(t, err)
	afterSuccessHits := enrichHits.Load()
	require.Greater(t, afterSuccessHits, afterFailHits, "failed enrichment must not lock out retries for 24h")

	// Next refresh within 24h must skip enrichment calls.
	_, err = svc.RefreshTokenWithClientID(context.Background(), "rt-ok-2", "", "")
	require.NoError(t, err)
	require.Equal(t, afterSuccessHits, enrichHits.Load(), "second refresh within 24h must skip enrichment calls")

	// Access-token-only branch in RefreshAccountToken MUST also honor the 24h throttle.
	atOnlyAcct := &Account{
		ID:       9101,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":       "at-only",
			"chatgpt_account_id": acctID,
			"chatgpt_user_id":    userID,
		},
	}
	_, err = svc.RefreshAccountToken(context.Background(), atOnlyAcct)
	require.NoError(t, err)
	require.Equal(t, afterSuccessHits, enrichHits.Load(), "access_token-only refresh within 24h must honor throttle")
}

// ==================== P0-2 Tests ====================

func TestP0_2_AllowlistsAndOutboundHeaderProjection(t *testing.T) {
	for name, allowlist := range map[string]map[string]bool{
		"non-passthrough": openaiAllowedHeaders,
		"passthrough":     openaiPassthroughAllowedHeaders,
	} {
		require.False(t, allowlist["accept-language"], "%s must remove accept-language", name)
		for _, want := range []string{"session-id", "thread-id", "x-client-request-id", "x-codex-parent-thread-id", "x-openai-subagent"} {
			require.True(t, allowlist[want], "%s must allow %s", name, want)
		}
	}

	// HTTP projection strips OpenAI-Beta, underscore headers, x-codex-installation-id, accept-language,
	// converts 16-hex keys to canonical UUIDv7, and aligns x-client-request-id == thread-id.
	httpHeaders := http.Header{
		"OpenAI-Beta":             {"responses=experimental"},
		"session_id":              {"0123456789abcdef"},
		"conversation_id":         {"fedcba9876543210"},
		"x-codex-installation-id": {"install-1"},
		"Accept-Language":         {"zh-CN,zh;q=0.9"},
		"x-client-request-id":     {"different-req-id"},
	}
	projectCodexOutboundHeaders(httpHeaders, false)
	require.Empty(t, httpHeaders.Get("OpenAI-Beta"))
	require.Empty(t, httpHeaders.Get("session_id"))
	require.Empty(t, httpHeaders.Get("conversation_id"))
	require.Empty(t, httpHeaders.Get("x-codex-installation-id"))
	require.Empty(t, httpHeaders.Get("accept-language"))

	sid, err := uuid.Parse(httpHeaders.Get("session-id"))
	require.NoError(t, err)
	require.Equal(t, uuid.Version(7), sid.Version())
	tid, err := uuid.Parse(httpHeaders.Get("thread-id"))
	require.NoError(t, err)
	require.Equal(t, uuid.Version(7), tid.Version())
	require.Equal(t, tid.String(), httpHeaders.Get("x-client-request-id"))

	// WebSocket projection preserves OpenAI-Beta while stripping the non-official WS subset.
	wsHeaders := make(http.Header)
	wsHeaders.Set("OpenAI-Beta", "responses_websockets=2026-02-06")
	wsHeaders.Set("session_id", "0123456789abcdef")
	wsHeaders.Set("x-codex-installation-id", "install-1")
	wsHeaders.Set("Accept-Language", "zh-CN")
	projectCodexOutboundHeaders(wsHeaders, true)
	require.Equal(t, "responses_websockets=2026-02-06", wsHeaders.Get("OpenAI-Beta"))
	require.Empty(t, wsHeaders.Get("session_id"))
	require.Empty(t, wsHeaders.Get("x-codex-installation-id"))
	require.Empty(t, wsHeaders.Get("accept-language"))
}

func TestP0_2_UnifiedUUIDv7DomainCompositeAndRelayReconstruction(t *testing.T) {
	account := &Account{
		ID:       88,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"chatgpt_account_id": "acct-uuidv7-test",
		},
	}

	// Anti-regression #1 & #2: canonical identity stays codex_cli_rs, default fingerprint mode stays off.
	require.True(t, strings.HasPrefix(CodexCanonicalUserAgent(), "codex_cli_rs/"))
	require.Equal(t, codexFingerprintOff, account.GetCodexFingerprintMode())

	// Canonical UUIDv7 root session keeps session-id == thread-id == prompt_cache_key and preserves 48-bit timestamp.
	rootV7 := uuid.Must(uuid.NewV7()).String()
	wantMs := codexUUIDv7Millis(rootV7)
	require.Positive(t, wantMs)

	scopedSession := scopeCodexAccountIdentityValue(account, 42, "session", rootV7)
	scopedThread := scopeCodexAccountIdentityValue(account, 42, "thread", rootV7)
	scopedPromptCache := scopeCodexAccountIdentityValue(account, 42, "prompt-cache", rootV7)
	require.Equal(t, scopedSession, scopedThread)
	require.Equal(t, scopedThread, scopedPromptCache)
	require.NotEqual(t, rootV7, scopedThread)
	parsedThread, err := uuid.Parse(scopedThread)
	require.NoError(t, err)
	require.Equal(t, uuid.Version(7), parsedThread.Version())
	require.Equal(t, wantMs, codexUUIDv7Millis(scopedThread), "must preserve original 48-bit UUIDv7 timestamp")

	// Composite window_id "<thread>:<n>" preserves ":<n>" and links to scoped thread.
	scopedWindow := scopeCodexAccountIdentityValue(account, 42, "window", rootV7+":3")
	require.Equal(t, scopedThread+":3", scopedWindow)

	// Composite subagent prompt_cache_key "<source>:<thread>" preserves "<source>:" and links to scoped thread.
	scopedSubagentKey := scopeCodexAccountIdentityValue(account, 42, "prompt-cache", "guardian:"+rootV7)
	require.Equal(t, "guardian:"+scopedThread, scopedSubagentKey)

	// Relay stripping hyphenated headers: reconstructed from staged client_metadata & x-client-request-id == thread-id.
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	body := []byte(`{"model":"gpt-5.6-sol","stream":true,"prompt_cache_key":"` + rootV7 + `","client_metadata":{"x-codex-installation-id":"inst-1","session_id":"` + rootV7 + `","thread_id":"` + rootV7 + `","x-codex-parent-thread-id":"` + rootV7 + `","x-openai-subagent":"review"}}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Set("api_key_id", int64(42))

	scopedBody, changed, err := applyCodexAccountIdentityClientMetadataRaw(body, account, 42, "")
	require.NoError(t, err)
	require.True(t, changed)
	stageCodexConvergenceBodyIdentityRaw(c, account, scopedBody)

	svc := &OpenAIGatewayService{}
	req, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, scopedBody, "tok")
	require.NoError(t, err)
	require.Equal(t, scopedThread, req.Header.Get("session-id"))
	require.Equal(t, scopedThread, req.Header.Get("thread-id"))
	require.Equal(t, scopedThread, req.Header.Get("x-client-request-id"))
	require.Equal(t, scopedThread, req.Header.Get("x-codex-parent-thread-id"))
	require.Equal(t, "review", req.Header.Get("x-openai-subagent"))
	require.Empty(t, req.Header.Get("session_id"))
	require.Empty(t, req.Header.Get("conversation_id"))
	require.Empty(t, req.Header.Get("x-codex-installation-id"))
	require.Empty(t, req.Header.Get("OpenAI-Beta"))
}

// ==================== P1-1 Tests ====================

func TestP1_1_TurnMetadataRustSerdeOrderAndNonHTMLEscaping(t *testing.T) {
	metadata := map[string]any{
		"analytics_enabled":       true,
		"turn_started_at_unix_ms": int64(1789302780858),
		"workspaces": map[string]any{
			"/work/a<b&c>": map[string]any{
				"has_changes":            true,
				"latest_git_commit_hash": "deadbeef",
				"associated_remote_urls": map[string]any{"origin": "https://git.example/a&b"},
			},
		},
		"sandbox":         "seatbelt",
		"thread_id":       "tid-1",
		"session_id":      "sid-1",
		"installation_id": "iid-1",
		"z_custom":        "tail-val",
	}
	encodedBytes, err := marshalCodexTurnMetadata(metadata)
	require.NoError(t, err)
	encoded := string(encodedBytes)

	// Rust serde declaration order: installation_id < session_id < thread_id < sandbox < workspaces < turn_started_at_unix_ms < analytics_enabled < unknown(z_custom).
	idx := func(sub string) int {
		pos := strings.Index(encoded, sub)
		require.GreaterOrEqual(t, pos, 0, "missing %s in %s", sub, encoded)
		return pos
	}
	require.Less(t, idx(`"installation_id"`), idx(`"session_id"`))
	require.Less(t, idx(`"session_id"`), idx(`"thread_id"`))
	require.Less(t, idx(`"thread_id"`), idx(`"sandbox"`))
	require.Less(t, idx(`"sandbox"`), idx(`"workspaces"`))
	require.Less(t, idx(`"workspaces"`), idx(`"turn_started_at_unix_ms"`))
	require.Less(t, idx(`"turn_started_at_unix_ms"`), idx(`"analytics_enabled"`))
	require.Less(t, idx(`"analytics_enabled"`), idx(`"z_custom"`))
	// Nested workspace struct order: associated_remote_urls < latest_git_commit_hash < has_changes.
	require.Less(t, idx(`"associated_remote_urls"`), idx(`"latest_git_commit_hash"`))
	require.Less(t, idx(`"latest_git_commit_hash"`), idx(`"has_changes"`))
	// Non-HTML escaping: <, >, & remain literal (never \u003c / \u0026).
	require.Contains(t, encoded, `/work/a<b&c>`)
	require.Contains(t, encoded, `https://git.example/a&b`)
	require.NotContains(t, encoded, `\u003c`)
	require.NotContains(t, encoded, `\u0026`)

	// rewriteCodexTurnMetadataJSON preserves original key order, int64 precision, and non-HTML escaping.
	raw := `{"sandbox":"a<b>&c","turn_started_at_unix_ms":1789302780858,"session_id":"old-sid","installation_id":"old-iid"}`
	rewritten := rewriteCodexTurnMetadataJSON(raw, false, func(m map[string]any) map[string]any {
		return map[string]any{"session_id": "new-sid", "thread_id": "new-tid"}
	})
	require.Contains(t, rewritten, `"sandbox":"a<b>&c"`)
	require.Contains(t, rewritten, `"turn_started_at_unix_ms":1789302780858`)
	require.Less(t, strings.Index(rewritten, `"sandbox"`), strings.Index(rewritten, `"turn_started_at_unix_ms"`))
	require.Less(t, strings.Index(rewritten, `"turn_started_at_unix_ms"`), strings.Index(rewritten, `"session_id"`))
	require.Contains(t, rewritten, `"session_id":"new-sid"`)
	require.Contains(t, rewritten, `"thread_id":"new-tid"`)
}

// ==================== P1-2 Tests ====================

type stubOpenAI403Counter struct {
	calls int
}

func (s *stubOpenAI403Counter) IncrementOpenAI403Count(context.Context, int64, int) (int64, error) {
	s.calls++
	return int64(s.calls), nil
}

func (s *stubOpenAI403Counter) ResetOpenAI403Count(context.Context, int64) error { return nil }

type stubRateLimitAccountRepo struct {
	AccountRepository
	tempUnschedCalls int
	setErrorCalls    int
}

func (s *stubRateLimitAccountRepo) SetTempUnschedulable(context.Context, int64, time.Time, string) error {
	s.tempUnschedCalls++
	return nil
}

func (s *stubRateLimitAccountRepo) SetError(context.Context, int64, string) error {
	s.setErrorCalls++
	return nil
}

type stubRuntimeBlocker struct {
	blocked int
}

func (s *stubRuntimeBlocker) BlockAccountScheduling(*Account, time.Time, string) {
	s.blocked++
}

func (s *stubRuntimeBlocker) ClearAccountSchedulingBlock(int64) {}

func TestP1_2_Cloudflare403EdgeChallengeExemptionNoBlockAccountScheduling(t *testing.T) {
	require.True(t, isOpenAIEdgeChallenge403([]byte(`<!DOCTYPE html><html><head><title>Just a moment...</title></head></html>`)))
	require.True(t, isOpenAIEdgeChallenge403([]byte(`<html><head><meta http-equiv="refresh" content="5"></head></html>`)))
	require.True(t, isOpenAIEdgeChallenge403([]byte(`Attention Required! | Cloudflare`)))
	require.False(t, isOpenAIEdgeChallenge403([]byte(`{"error":{"message":"cloudflare ray id 123","code":"account_deactivated"}}`)))
	require.False(t, isOpenAIEdgeChallenge403([]byte("")))

	counter := &stubOpenAI403Counter{}
	repo := &stubRateLimitAccountRepo{}
	blocker := &stubRuntimeBlocker{}
	rl := &RateLimitService{
		accountRepo:           repo,
		openAI403CounterCache: counter,
		runtimeBlocker:        blocker,
	}
	account := &Account{ID: 55, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true}
	cfBody := []byte(`<!DOCTYPE html><html><head><title>Just a moment...</title><script src="/cdn-cgi/challenge-platform/h/b/orchestrate/chl_page/v1"></script></head></html>`)

	// Anti-regression #3: handleOpenAI403 MUST return false (ZERO strike, ZERO cooldown, ZERO BlockAccountScheduling).
	shouldDisable := rl.HandleUpstreamError(context.Background(), account, http.StatusForbidden, http.Header{}, cfBody)
	require.False(t, shouldDisable)
	require.Zero(t, counter.calls)
	require.Zero(t, repo.tempUnschedCalls)
	require.Zero(t, repo.setErrorCalls)
	require.Zero(t, blocker.blocked)

	// Verify OpenAIGatewayService fastpath also does NOT block account scheduling!
	gw := &OpenAIGatewayService{rateLimitService: rl}
	gwShouldDisable := gw.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusForbidden, http.Header{}, cfBody)
	require.False(t, gwShouldDisable)
	require.False(t, gw.isOpenAIAccountRuntimeBlocked(account), "edge challenge 403 must never trigger BlockAccountScheduling")

	// Passthrough failover MUST return true for CF 403 edge challenge and CF 1010 bot block,
	// and false for ordinary JSON 403.
	require.True(t, shouldFailoverOpenAIPassthroughResponse(account, http.StatusForbidden, cfBody))
	require.True(t, shouldFailoverOpenAIPassthroughResponse(account, http.StatusForbidden, []byte(`error code: 1010`)))
	require.False(t, shouldFailoverOpenAIPassthroughResponse(account, http.StatusForbidden, []byte(`{"error":{"message":"forbidden","code":"insufficient_permissions"}}`)))
}

// ==================== P1-3 Tests ====================

type stubProxyLatencyCache struct {
	data  map[int64]*ProxyLatencyInfo
	calls atomic.Int32
}

func (s *stubProxyLatencyCache) GetProxyLatencies(_ context.Context, ids []int64) (map[int64]*ProxyLatencyInfo, error) {
	s.calls.Add(1)
	out := make(map[int64]*ProxyLatencyInfo, len(ids))
	for _, id := range ids {
		if info, ok := s.data[id]; ok {
			out[id] = info
		}
	}
	return out, nil
}

func (s *stubProxyLatencyCache) SetProxyLatency(context.Context, int64, *ProxyLatencyInfo) error {
	return nil
}

func TestP1_3_TimezoneResolverCacheOverrideAndFallback(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	proxyID := int64(701)
	cache := &stubProxyLatencyCache{
		data: map[int64]*ProxyLatencyInfo{
			proxyID: {Success: true, Timezone: "America/Chicago"},
		},
	}
	resolver := NewOpenAIRequestTimezoneResolver(cache, "")
	resolver.now = func() time.Time { return now }

	// 1. Default fallback is America/New_York when proxy has no cached timezone.
	missingProxyID := int64(702)
	resFallback := resolver.Resolve(context.Background(), &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ProxyID: &missingProxyID})
	require.Equal(t, "America/New_York", resFallback.Timezone)
	require.True(t, resFallback.Fallback)

	// 2. Cached proxy timezone hits ProxyLatencyCache once and serves from 10-min in-memory cache afterwards.
	acct := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ProxyID: &proxyID}
	callsBefore := cache.calls.Load()
	res1 := resolver.Resolve(context.Background(), acct)
	require.Equal(t, "America/Chicago", res1.Timezone)
	require.Equal(t, "proxy", res1.Source)
	require.Equal(t, callsBefore+1, cache.calls.Load())

	now = now.Add(9 * time.Minute)
	res2 := resolver.Resolve(context.Background(), acct)
	require.Equal(t, "America/Chicago", res2.Timezone)
	require.Equal(t, callsBefore+1, cache.calls.Load(), "must serve from 10-min in-memory cache")

	// After 10 minutes, refreshes from ProxyLatencyCache.
	cache.data[proxyID].Timezone = "America/Los_Angeles"
	now = now.Add(2 * time.Minute)
	res3 := resolver.Resolve(context.Background(), acct)
	require.Equal(t, "America/Los_Angeles", res3.Timezone)
	require.Equal(t, callsBefore+2, cache.calls.Load())

	// 3. Per-account Extra["openai_request_timezone"] override always wins.
	overrideAcct := &Account{
		ID:       3,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  &proxyID,
		Extra:    map[string]any{"openai_request_timezone": "Europe/London"},
	}
	resOverride := resolver.Resolve(context.Background(), overrideAcct)
	require.Equal(t, "Europe/London", resOverride.Timezone)
	require.Equal(t, "override", resOverride.Source)
}

func TestP1_3_StructuredLocalTimeRewriteAntiLeakAndZeroRegexCorruption(t *testing.T) {
	// 2026-12-21 02:30:00 Asia/Shanghai (+08:00) == 2026-12-20 13:30:00 America/New_York (-05:00).
	fixedNow := time.Date(2026, 12, 20, 18, 30, 0, 0, time.UTC)

	body := []byte(`{
		"model": "gpt-5.6-sol",
		"stream": true,
		"tools": [
			{"type": "web_search", "user_location": {"type": "approximate", "country": "CN", "region": "Beijing", "city": "Beijing", "timezone": "Asia/Shanghai"}}
		],
		"web_search_options": {
			"user_location": {"approximate": {"country": "CN", "city": "Shanghai", "timezone": "Asia/Shanghai"}}
		},
		"input": [
			{
				"type": "message",
				"role": "user",
				"content": [
					{"type": "input_text", "text": "<environment_context>\n  <cwd>/repo</cwd>\n  <current_date>2026-12-21</current_date>\n  <current_time>02:30:00</current_time>\n  <timezone>Asia/Shanghai</timezone>\n</environment_context>"}
				]
			},
			{
				"type": "message",
				"role": "user",
				"content": [
					{"type": "input_text", "text": "<environment_context>\n  <cwd>/repo</cwd>\n  <current_date>2026-12-21</current_date>\n  <timezone>Asia/Shanghai</timezone>\n</environment_context>"}
				]
			},
			{
				"type": "message",
				"role": "user",
				"content": "My app logs show {\"timezone\":\"Asia/Shanghai\",\"current_date\":\"2026-12-21\"} and <environment_context><timezone>Asia/Shanghai</timezone></environment_context> in prose."
			},
			{
				"type": "message",
				"role": "assistant",
				"content": "<environment_context>\n  <current_date>2026-12-21</current_date>\n  <timezone>Asia/Shanghai</timezone>\n</environment_context>"
			},
			{
				"type": "message",
				"role": "tool",
				"content": "<environment_context>\n  <current_date>2026-12-21</current_date>\n  <timezone>Asia/Shanghai</timezone>\n</environment_context>"
			}
		]
	}`)

	rewritten := rewriteOpenAILocalTimeContextWithAnchor(body, "America/New_York", fixedNow.UnixMilli())
	require.True(t, gjson.ValidBytes(rewritten))

	// 1. Full clock <environment_context>: instant-preserving conversion across midnight, literal XML (no \u003c).
	env0 := gjson.GetBytes(rewritten, "input.0.content.0.text").String()
	require.Contains(t, env0, "<current_date>2026-12-20</current_date>")
	require.Contains(t, env0, "<current_time>13:30:00</current_time>")
	require.Contains(t, env0, "<timezone>America/New_York</timezone>")
	require.NotContains(t, string(rewritten), `\u003cenvironment_context`)

	// 2. Date+timezone <environment_context> anchored to immutable session UUIDv7 timestamp:
	// converts 2026-12-21 -> 2026-12-20 and NEVER flips later at noon CST (00:00 EST).
	env1 := gjson.GetBytes(rewritten, "input.1.content.0.text").String()
	require.Contains(t, env1, "<current_date>2026-12-20</current_date>")
	require.Contains(t, env1, "<timezone>America/New_York</timezone>")

	// 2b. Without a session UUIDv7 anchor (anchorMs == 0), rewrites ONLY <timezone> and leaves
	// <current_date> untouched so Turn 1 stays 100% Prompt-Cache-stable across local midnight.
	unanchored := rewriteOpenAILocalTimeContext(body, "America/New_York")
	env1Unanchored := gjson.GetBytes(unanchored, "input.1.content.0.text").String()
	require.Contains(t, env1Unanchored, "<current_date>2026-12-21</current_date>")
	require.Contains(t, env1Unanchored, "<timezone>America/New_York</timezone>")

	// 3. Anti-regression #4: user prose/code quoting JSON or XML is NEVER corrupted!
	prose := gjson.GetBytes(rewritten, "input.2.content").String()
	require.Contains(t, prose, `"timezone":"Asia/Shanghai"`)
	require.Contains(t, prose, `<environment_context><timezone>Asia/Shanghai</timezone></environment_context>`)

	// 4. Assistant and tool roles are NEVER rewritten!
	require.Contains(t, gjson.GetBytes(rewritten, "input.3.content").String(), "<timezone>Asia/Shanghai</timezone>")
	require.Contains(t, gjson.GetBytes(rewritten, "input.4.content").String(), "<timezone>Asia/Shanghai</timezone>")

	// 5. Structured user_location paths rewritten AND conflicting geo sibling fields deleted (Low #14)!
	require.Equal(t, "America/New_York", gjson.GetBytes(rewritten, "tools.0.user_location.timezone").String())
	require.False(t, gjson.GetBytes(rewritten, "tools.0.user_location.country").Exists(), "conflicting country=CN must be removed")
	require.False(t, gjson.GetBytes(rewritten, "tools.0.user_location.region").Exists(), "conflicting region=Beijing must be removed")
	require.False(t, gjson.GetBytes(rewritten, "tools.0.user_location.city").Exists(), "conflicting city=Beijing must be removed")
	require.Equal(t, "America/New_York", gjson.GetBytes(rewritten, "web_search_options.user_location.approximate.timezone").String())
	require.False(t, gjson.GetBytes(rewritten, "web_search_options.user_location.approximate.country").Exists())
	require.False(t, gjson.GetBytes(rewritten, "web_search_options.user_location.approximate.city").Exists())
}

func TestP1_3_GatewayForwardAndPassthroughRewriteCodexAndNonCodexTimezone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	proxyID := int64(808)
	validProxy := &Proxy{ID: proxyID, Protocol: "http", Host: "proxy.ashburn.example", Port: 8080, Status: StatusActive}
	latencyCache := &stubProxyLatencyCache{
		data: map[int64]*ProxyLatencyInfo{
			proxyID: {Success: true, Timezone: "America/New_York"},
		},
	}

	for _, tc := range []struct {
		name        string
		passthrough bool
		userAgent   string
	}{
		{name: "forward_codex_cli", passthrough: false, userAgent: "codex_cli_rs/0.177.3 (macOS 15.0; arm64) iTerm2"},
		{name: "forward_non_codex", passthrough: false, userAgent: "OpenAI-Python/1.0"},
		{name: "passthrough_codex_cli", passthrough: true, userAgent: "codex_cli_rs/0.177.3 (macOS 15.0; arm64) iTerm2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid-tz"}},
				Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
			}}
			svc := &OpenAIGatewayService{
				cfg:                     &config.Config{},
				httpUpstream:            upstream,
				toolCorrector:           NewCodexToolCorrector(),
				requestTimezoneResolver: NewOpenAIRequestTimezoneResolver(latencyCache, DefaultOpenAIRequestTimezone),
			}
			account := newTestOAuthAccount(8801, map[string]any{"openai_oauth_passthrough": tc.passthrough})
			account.Status = StatusActive
			account.Schedulable = true
			account.Concurrency = 1
			account.ProxyID = &proxyID
			account.Proxy = validProxy
			account.Credentials = map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-tz-acc"}

			body := []byte(`{"model":"gpt-5.6-sol","stream":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\n  <cwd>/workspace</cwd>\n  <current_date>2026-12-21</current_date>\n  <current_time>02:00:00</current_time>\n  <timezone>Asia/Shanghai</timezone>\n</environment_context>"}]},{"type":"message","role":"user","content":"User prose quoting \"timezone\":\"Asia/Shanghai\" must stay intact."}]}`)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			c.Request.Header.Set("User-Agent", tc.userAgent)
			c.Request.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")

			_, err := svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			require.NotNil(t, upstream.lastReq)
			require.Empty(t, upstream.lastReq.Header.Get("Accept-Language"), "accept-language must not leak outbound")

			envText := gjson.GetBytes(upstream.lastBody, "input.0.content.0.text").String()
			require.Contains(t, envText, "<timezone>America/New_York</timezone>")
			require.Contains(t, envText, "<current_date>2026-12-20</current_date>")
			require.Contains(t, envText, "<current_time>13:00:00</current_time>")
			require.Contains(t, gjson.GetBytes(upstream.lastBody, "input.1.content").String(), `"timezone":"Asia/Shanghai"`)
		})
	}
}

// ==================== P1-4 Tests ====================

type stubGuardProxyRepo struct {
	ProxyRepository
	proxy *Proxy
	err   error
}

func (s *stubGuardProxyRepo) GetByID(context.Context, int64) (*Proxy, error) {
	return s.proxy, s.err
}

func TestP1_4_FailClosedProxyGuardForAllBoundOpenAIOAuthAccounts(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	// Supports both IP and domain proxies.
	require.True(t, IsValidBoundOAuthProxy(&Proxy{ID: 1, Protocol: "socks5", Host: "198.51.100.1", Port: 1080, Status: StatusActive, ExpiresAt: &future}, now))
	require.True(t, IsValidBoundOAuthProxy(&Proxy{ID: 2, Protocol: "http", Host: "proxy.us-east.example.com", Port: 8080, Status: StatusActive}, now))
	// Rejects nil, inactive, expired, direct fallback, empty host, bad port.
	require.False(t, IsValidBoundOAuthProxy(nil, now))
	require.False(t, IsValidBoundOAuthProxy(&Proxy{ID: 3, Host: "1.2.3.4", Port: 8080, Status: StatusDisabled}, now))
	require.False(t, IsValidBoundOAuthProxy(&Proxy{ID: 4, Host: "1.2.3.4", Port: 8080, Status: StatusActive, ExpiresAt: &past}, now))
	require.False(t, IsValidBoundOAuthProxy(&Proxy{ID: 5, Host: "1.2.3.4", Port: 8080, Status: StatusActive, FallbackMode: FallbackModeDirect}, now))
	require.False(t, IsValidBoundOAuthProxy(&Proxy{ID: 6, Host: "", Port: 8080, Status: StatusActive}, now))
	require.False(t, IsValidBoundOAuthProxy(&Proxy{ID: 7, Host: "1.2.3.4", Port: 0, Status: StatusActive}, now))

	pid := int64(99)
	validProxy := &Proxy{ID: pid, Protocol: "socks5", Host: "proxy.example.com", Port: 1080, Status: StatusActive}
	expiredProxy := &Proxy{ID: pid, Protocol: "socks5", Host: "proxy.example.com", Port: 1080, Status: StatusActive, ExpiresAt: &past}

	// Default applies to ALL OpenAI OAuth-like accounts with ProxyID != nil (no extra flag needed).
	acctValid := &Account{ID: 10, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, ProxyID: &pid, Proxy: validProxy}
	require.True(t, acctValid.RequireInitialProxy())
	require.NoError(t, acctValid.ValidateInitialProxy())
	require.True(t, acctValid.IsSchedulable())
	acctValid.GuardInitialProxy()
	require.True(t, acctValid.Proxy.RequireValid)
	require.False(t, validProxy.RequireValid, "GuardInitialProxy must copy shared Proxy without mutating original")
	require.Equal(t, "socks5://proxy.example.com:1080", acctValid.Proxy.URL())

	// Missing proxy leaves Proxy == nil and ProxyID untouched (no phantom &Proxy{} or &0 ProxyID),
	// while ValidateInitialProxy / IsSchedulable / BoundProxyURL all fail closed.
	acctMissing := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, ProxyID: &pid}
	acctMissing.GuardInitialProxy()
	require.Nil(t, acctMissing.Proxy, "GuardInitialProxy must not fabricate a phantom empty Proxy")
	require.NotNil(t, acctMissing.ProxyID)
	require.Equal(t, pid, *acctMissing.ProxyID)
	require.False(t, acctMissing.IsSchedulable())
	require.ErrorIs(t, acctMissing.ValidateInitialProxy(), ErrOAuthInitialProxyUnavailable)
	require.Equal(t, blockedInitialProxyURL, acctMissing.BoundProxyURL())
	_, _, parseErr := proxyurl.Parse(acctMissing.BoundProxyURL())
	require.Error(t, parseErr, "blockedInitialProxyURL must always be rejected by proxyurl.Parse")

	// Explicit oauth_initial_proxy_required with nil ProxyID must NOT mutate ProxyID to &0.
	acctNilProxyID := &Account{
		ID: 111, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true,
		Extra: map[string]any{OAuthInitialProxyRequiredExtraKey: true},
	}
	acctNilProxyID.GuardInitialProxy()
	require.Nil(t, acctNilProxyID.ProxyID, "GuardInitialProxy must never mutate nil ProxyID to &0")
	require.Nil(t, acctNilProxyID.Proxy)
	require.ErrorIs(t, acctNilProxyID.ValidateInitialProxy(), ErrOAuthInitialProxyUnavailable)
	require.Equal(t, blockedInitialProxyURL, acctNilProxyID.BoundProxyURL())

	// Expired proxy also fails closed via both Proxy.URL() and BoundProxyURL().
	acctExpired := &Account{ID: 12, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, ProxyID: &pid, Proxy: expiredProxy}
	acctExpired.GuardInitialProxy()
	require.False(t, acctExpired.IsSchedulable())
	require.Equal(t, blockedInitialProxyURL, acctExpired.Proxy.URL())
	require.Equal(t, blockedInitialProxyURL, acctExpired.BoundProxyURL())

	// SchedulerSnapshotService.hydrateSelectedAccount rejects dead-proxy accounts cleanly.
	snapSvc := &SchedulerSnapshotService{
		cache: &stubHydrateSchedulerCache{accounts: map[int64]*Account{12: acctExpired}},
		cfg:   &config.Config{},
	}
	hydrated, hydrateErr := snapSvc.hydrateSelectedAccount(context.Background(), nil, &Account{ID: 12})
	require.ErrorIs(t, hydrateErr, ErrOAuthInitialProxyUnavailable)
	require.Nil(t, hydrated)

	// Background site 1: OpenAIOAuthService.RefreshAccountToken fails closed when proxy lookup fails.
	oauthSvc := NewOpenAIOAuthService(&stubGuardProxyRepo{err: errors.New("proxy deleted")}, &p0_1OAuthClientStub{})
	defer oauthSvc.Stop()
	_, err := oauthSvc.RefreshAccountToken(context.Background(), &Account{
		ID: 20, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ProxyID: &pid,
		Credentials: map[string]any{"refresh_token": "rt"},
	})
	require.ErrorIs(t, err, ErrOAuthInitialProxyUnavailable)

	// Background site 2: OpenAIQuotaService.QueryUsage fails closed when proxy is expired.
	quotaAccount := &Account{
		ID: 21, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, ProxyID: &pid,
		Credentials: map[string]any{"chatgpt_account_id": "acct-q"},
	}
	quotaRepo := &stubQuotaAccountRepo{accounts: map[int64]*Account{21: quotaAccount}}
	tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(quotaAccount): "tok-q"}}
	var privacyFactoryCalled atomic.Int32
	quotaSvc := NewOpenAIQuotaService(
		quotaRepo,
		&stubGuardProxyRepo{proxy: expiredProxy},
		NewOpenAITokenProvider(quotaRepo, tokenCache, nil),
		func(string) (*req.Client, error) {
			privacyFactoryCalled.Add(1)
			return req.C(), nil
		},
		nil,
	)
	_, err = quotaSvc.QueryUsage(context.Background(), 21)
	require.ErrorIs(t, err, ErrOAuthInitialProxyUnavailable)
	require.Zero(t, privacyFactoryCalled.Load(), "must never invoke upstream client when bound proxy is unavailable")

	// Background site 3: TokenRefreshService.ensureOpenAIPrivacy fails closed (never falls back to direct).
	trs := &TokenRefreshService{
		proxyRepo: &stubGuardProxyRepo{err: errors.New("not found")},
		privacyClientFactory: func(string) (*req.Client, error) {
			privacyFactoryCalled.Add(1)
			return req.C(), nil
		},
	}
	trs.ensureOpenAIPrivacy(context.Background(), &Account{
		ID: 22, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ProxyID: &pid,
		Credentials: map[string]any{"access_token": "tok"},
	})
	require.Zero(t, privacyFactoryCalled.Load(), "ensureOpenAIPrivacy must not call privacy API directly when proxy fails")

	// Background site 4: adminServiceImpl EnsureOpenAIPrivacy & ForceOpenAIPrivacy fail closed.
	adminSvc := &adminServiceImpl{
		proxyRepo: &stubGuardProxyRepo{proxy: expiredProxy},
		privacyClientFactory: func(string) (*req.Client, error) {
			privacyFactoryCalled.Add(1)
			return req.C(), nil
		},
	}
	acctForAdmin := &Account{
		ID: 23, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ProxyID: &pid,
		Credentials: map[string]any{"access_token": "tok"},
	}
	require.Empty(t, adminSvc.EnsureOpenAIPrivacy(context.Background(), acctForAdmin))
	require.Empty(t, adminSvc.ForceOpenAIPrivacy(context.Background(), acctForAdmin))
	require.Zero(t, privacyFactoryCalled.Load(), "admin privacy methods must not fall back to direct when proxy is unavailable")
}

// ==================== Tier-1 Upgrades Tests ====================

func TestTier1_1_SessionAndFullModeUUIDv7Everywhere(t *testing.T) {
	gin.SetMode(gin.TestMode)

	clientV7 := uuid.Must(uuid.NewV7()).String()
	wantClientMs := codexUUIDv7Millis(clientV7)
	require.Greater(t, wantClientMs, int64(1700000000000))

	createdAt := time.Date(2026, 2, 15, 8, 30, 0, 0, time.UTC)

	for _, mode := range []string{"session", "full"} {
		t.Run("mode="+mode, func(t *testing.T) {
			account := newTestOAuthAccount(9001, map[string]any{
				codexFingerprintModeExtraKey: mode,
				codexFingerprintSeedExtraKey: testCodexFingerprintSeed,
			})
			account.CreatedAt = createdAt
			account.Credentials = map[string]any{"chatgpt_account_id": "acct-tier1-v7"}

			// Verify with client UUIDv7 header.
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5.6-sol","stream":true}`)))
			c.Request.Header.Set("session-id", clientV7)
			c.Request.Header.Set("x-codex-turn-metadata", `{"installation_id":"orig","session_id":"orig","thread_id":"orig","turn_id":"orig","window_id":"orig:0"}`)

			ids := resolveCodexFingerprintIDsFromRequest(account, c.Request.Header)
			require.NotNil(t, ids)
			stageCodexFingerprintIDs(c, ids)

			// installationID MUST stay UUIDv4.
			parsedInst, err := uuid.Parse(ids.installationID)
			require.NoError(t, err)
			require.Equal(t, uuid.Version(4), parsedInst.Version(), "installation_id must be UUIDv4")

			// sessionID, threadID, turnID MUST ALL be RFC 9562 UUIDv7 with valid 48-bit ms timestamps.
			for name, val := range map[string]string{
				"sessionID": ids.sessionID,
				"threadID":  ids.threadID,
				"turnID":    ids.turnID,
			} {
				parsed, parseErr := uuid.Parse(val)
				require.NoError(t, parseErr, name)
				require.Equal(t, uuid.Version(7), parsed.Version(), "%s must be UUIDv7 in %s mode", name, mode)
				require.Equal(t, uuid.RFC4122, parsed.Variant(), "%s must be RFC 4122 variant", name)
				require.Equal(t, val, parsed.String(), "%s must be canonical lowercase UUID", name)
				require.Greater(t, codexUUIDv7Millis(val), int64(1700000000000), "%s must carry valid 48-bit Unix ms", name)
			}
			require.Equal(t, createdAt.UnixMilli(), codexUUIDv7Millis(ids.sessionID), "sessionID must preserve account.CreatedAt ms")
			if mode == "session" {
				require.Equal(t, wantClientMs, codexUUIDv7Millis(ids.threadID), "session mode threadID must preserve client UUIDv7 ms")
			} else {
				require.Equal(t, ids.sessionID, ids.threadID, "full mode threadID == sessionID")
			}

			// Verify outbound HTTP request headers after full projection.
			svc := &OpenAIGatewayService{}
			req, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, []byte(`{"model":"gpt-5.6-sol","stream":true}`), "tok")
			require.NoError(t, err)
			for _, hdr := range []string{"session-id", "thread-id", "x-client-request-id"} {
				v := req.Header.Get(hdr)
				require.True(t, isCanonicalUUIDv7(v), "outbound %s=%q must be canonical UUIDv7", hdr, v)
				require.Greater(t, codexUUIDv7Millis(v), int64(1700000000000))
			}
			require.Equal(t, req.Header.Get("thread-id"), req.Header.Get("x-client-request-id"))
			require.Empty(t, req.Header.Get("x-codex-installation-id"))
		})
	}

	// Zero CreatedAt falls back to deterministic 2026 Unix ms window.
	zeroAcct := newTestOAuthAccount(9002, map[string]any{codexFingerprintSeedExtraKey: testCodexFingerprintSeed})
	s1 := resolveConvergedSessionID(zeroAcct, testCodexFingerprintSeed)
	s2 := resolveConvergedSessionID(zeroAcct, testCodexFingerprintSeed)
	require.Equal(t, s1, s2)
	require.True(t, isCanonicalUUIDv7(s1))
	ms := codexUUIDv7Millis(s1)
	require.GreaterOrEqual(t, ms, int64(1767225600000))
	require.Less(t, ms, int64(1767225600000+30*24*3600*1000))

	// canonicalCodexSessionHeaderValue upgrades UUIDv4 and 16-hex to UUIDv7 while preserving UUIDv7 verbatim.
	v4 := uuid.NewString()
	require.Equal(t, uuid.Version(4), uuid.MustParse(v4).Version())
	upgraded := canonicalCodexSessionHeaderValue(v4)
	require.True(t, isCanonicalUUIDv7(upgraded), "UUIDv4 must be upgraded to canonical UUIDv7")
	require.Equal(t, upgraded, canonicalCodexSessionHeaderValue(v4), "upgrade must be deterministic")
	require.Equal(t, clientV7, canonicalCodexSessionHeaderValue(clientV7), "canonical UUIDv7 must pass through verbatim")
}

func TestTier1_2_CompactOutboundHeaderProjection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &OpenAIGatewayService{}
	account := &Account{
		ID:       9010,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"chatgpt_account_id": "acct-compact-proj",
		},
	}

	for _, passthrough := range []bool{false, true} {
		name := "forward"
		if passthrough {
			name = "passthrough"
		}
		t.Run(name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			body := []byte(`{"model":"gpt-5.4","input":[]}`)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", bytes.NewReader(body))
			c.Request.Header.Set("OpenAI-Beta", "responses=experimental, future_feature=v1")
			c.Request.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
			c.Request.Header.Set("X-Codex-Installation-ID", "client-install-id")
			c.Request.Header.Set("session_id", "0123456789abcdef")
			c.Request.Header.Set("conversation_id", "fedcba9876543210")
			c.Request.Header.Set("x-client-request-id", "stale-req-id")

			var req *http.Request
			var err error
			if passthrough {
				req, err = svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, body, "tok")
			} else {
				req, err = svc.buildUpstreamRequest(context.Background(), c, account, body, "tok", false, "prompt-cache-compact", true)
			}
			require.NoError(t, err)
			require.Equal(t, "application/json", req.Header.Get("Accept"))
			require.Empty(t, req.Header.Get("OpenAI-Beta"))
			require.Empty(t, req.Header.Get("session_id"))
			require.Empty(t, req.Header.Get("conversation_id"))
			require.Empty(t, req.Header.Get("Accept-Language"))
			require.Empty(t, req.Header.Get("x-codex-installation-id"))

			sid := req.Header.Get("session-id")
			require.True(t, isCanonicalUUIDv7(sid), "compact session-id=%q must be canonical UUIDv7", sid)
			if tid := req.Header.Get("thread-id"); tid != "" {
				require.True(t, isCanonicalUUIDv7(tid), "compact thread-id=%q must be canonical UUIDv7", tid)
				require.Equal(t, tid, req.Header.Get("x-client-request-id"))
			} else {
				require.True(t, isCanonicalUUIDv7(req.Header.Get("x-client-request-id")))
			}
		})
	}
}

func TestTier1_2_WSForceHTTPFailClosedDialGuard(t *testing.T) {
	var serverHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	dialer := newDefaultOpenAIWSClientDialer()
	for _, val := range []string{"true", "1", "yes", "TRUE", " Yes "} {
		t.Run("env="+val, func(t *testing.T) {
			t.Setenv(EnvOpenAIWSForceHTTP, val)

			conn, status, headers, err := dialer.Dial(context.Background(), wsURL, http.Header{}, "")
			require.ErrorIs(t, err, ErrOpenAIWSForceHTTPBlocked)
			require.Nil(t, conn)
			require.Zero(t, status)
			require.Nil(t, headers)
			require.Zero(t, serverHits.Load(), "fail-closed guard must never emit any network dial")

			// Protocol resolver also fails closed to HTTP SSE even when cfg.ForceHTTP == false.
			cfg := &config.Config{}
			cfg.Gateway.OpenAIWS.Enabled = true
			cfg.Gateway.OpenAIWS.OAuthEnabled = true
			cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
			cfg.Gateway.OpenAIWS.ForceHTTP = false
			resolver := NewOpenAIWSProtocolResolver(cfg)
			acct := &Account{
				ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
				Extra: map[string]any{"responses_websockets_v2_enabled": true},
			}
			decision := resolver.Resolve(acct)
			require.Equal(t, OpenAIUpstreamTransportHTTPSSE, decision.Transport)
			require.Equal(t, "global_force_http", decision.Reason)
		})
	}
}

type tier1CaptureOAuthClient struct {
	lastBridgeTag string
	lastCodexUA   string
	idToken       string
}

func (c *tier1CaptureOAuthClient) ExchangeCode(context.Context, string, string, string, string, string) (*openai.TokenResponse, error) {
	return &openai.TokenResponse{AccessToken: "at", RefreshToken: "rt", IDToken: c.idToken, ExpiresIn: 3600}, nil
}

func (c *tier1CaptureOAuthClient) RefreshToken(ctx context.Context, rt, proxy string) (*openai.TokenResponse, error) {
	return c.RefreshTokenWithClientID(ctx, rt, proxy, "")
}

func (c *tier1CaptureOAuthClient) RefreshTokenWithClientID(ctx context.Context, _, _, _ string) (*openai.TokenResponse, error) {
	c.lastBridgeTag = httpclient.BridgeAccountIDFromContext(ctx)
	c.lastCodexUA = openai.CodexUserAgentFromContext(ctx)
	return &openai.TokenResponse{AccessToken: "at-new", RefreshToken: "rt-new", IDToken: c.idToken, ExpiresIn: 3600}, nil
}

func TestTier1_3_AccountPersonaPoolAll10ValidAndConsistentAcrossAll5Surfaces(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1. Verify ALL 10 persona suffixes pass PairCodexClientIdentity and NormalizeCodexClientIdentityToCLI cleanly,
	//    Ubuntu entries match Rust os_info crate format (no leading-zero patch like 24.04.2 / 22.04.5),
	//    all Linux entries use Rust std::env::consts::ARCH (x86_64 or aarch64, never arm64), and macOS entries keep arm64.
	require.Len(t, codexAccountPersonaSuffixes, 10)
	linuxCount := 0
	linuxAarch64Count := 0
	macOSCount := 0
	for i, suffix := range codexAccountPersonaSuffixes {
		require.NotContains(t, suffix, "Ubuntu 24.04.", "persona[%d] must use Rust os_info Ubuntu 24.4.0 format", i)
		require.NotContains(t, suffix, "Ubuntu 22.04.", "persona[%d] must use Rust os_info Ubuntu 22.4.0 format", i)
		if strings.Contains(suffix, "(Mac OS ") {
			macOSCount++
			require.Contains(t, suffix, "; arm64)", "macOS persona[%d] must keep arm64: %q", i, suffix)
		} else {
			linuxCount++
			require.NotContains(t, suffix, "; arm64)", "Linux persona[%d] must not use arm64 (use aarch64): %q", i, suffix)
			isX86 := strings.Contains(suffix, "; x86_64)")
			isAarch64 := strings.Contains(suffix, "; aarch64)")
			require.True(t, isX86 || isAarch64, "Linux persona[%d] must use x86_64 or aarch64: %q", i, suffix)
			if isAarch64 {
				linuxAarch64Count++
			}
		}
		candidate := "codex_cli_rs/0.179.0" + suffix
		orig, paired, ok := openai.PairCodexClientIdentity(candidate)
		require.True(t, ok, "persona[%d] must pass PairCodexClientIdentity: %q", i, candidate)
		require.Equal(t, openai.CodexCLIOriginator, orig)
		require.Equal(t, candidate, paired)
		normOrig, normUA, changed := openai.NormalizeCodexClientIdentityToCLI(orig, paired)
		require.False(t, changed)
		require.Equal(t, openai.CodexCLIOriginator, normOrig)
		require.Equal(t, candidate, normUA)
	}
	require.Equal(t, 7, linuxCount)
	require.Equal(t, 1, linuxAarch64Count)
	require.Equal(t, 3, macOSCount)

	// 2. Verify nil/anonymous fallback stays 100% compatible with CodexCanonicalUserAgent().
	require.Equal(t, CodexCanonicalUserAgent(), ResolveAccountCodexUserAgent(nil))
	require.Equal(t, CodexCanonicalUserAgent(), ResolveAccountCodexUserAgent(&Account{Type: AccountTypeOAuth}))

	// 3. Print verified deterministic test vector for cross-service parity with account-checker/backend/app/prober.py.
	vectorKey := "seed:" + testCodexFingerprintSeed
	vectorIdx := codexAccountPersonaIndex(vectorKey)
	vectorSuffix := codexAccountPersonaSuffixes[vectorIdx]
	vectorAcct := newTestOAuthAccount(1, map[string]any{codexFingerprintSeedExtraKey: testCodexFingerprintSeed})
	vectorUA := ResolveAccountCodexUserAgent(vectorAcct)
	require.Equal(t, openai.CodexCLIOriginator+"/"+CodexCanonicalClientVersion()+vectorSuffix, vectorUA)
	t.Logf("PERSONA_TEST_VECTOR seed=%s key=%s idx=%d suffix=%q ua=%q", testCodexFingerprintSeed, vectorKey, vectorIdx, vectorSuffix, vectorUA)

	// 4. Verify 50 distinct accounts spread across multiple personas (no 50-account clone UA).
	distinctPersonas := map[string]struct{}{}
	for id := int64(1); id <= 50; id++ {
		ua := ResolveAccountCodexUserAgent(&Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeOAuth})
		distinctPersonas[ua] = struct{}{}
	}
	require.GreaterOrEqual(t, len(distinctPersonas), 7, "50 accounts must diversify across the 10-entry persona pool")

	// 5. Verify ZERO cross-surface UA tearing AND unified sub2api-<id> bridge pool tag across ALL 5 surfaces
	// for BOTH a default seeded OAuth account AND an admin custom macOS override!
	cases := []struct {
		name      string
		accountID int64
		customUA  string
		wantSub   string
	}{
		{
			name:      "deterministic_persona_pool",
			accountID: 7701,
			customUA:  "",
			wantSub:   vectorSuffix,
		},
		{
			name:      "admin_macos_override",
			accountID: 7702,
			customUA:  "codex_cli_rs/0.125.0 (Mac OS 15.3.1; arm64) iTerm.app",
			wantSub:   " (Mac OS 15.3.1; arm64) iTerm.app",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			creds := map[string]any{
				"access_token":       "tok-5surf",
				"refresh_token":      "rt-5surf",
				"chatgpt_account_id": "acct-5surf",
			}
			if tc.customUA != "" {
				creds["user_agent"] = tc.customUA
			}
			account := &Account{
				ID:          tc.accountID,
				Name:        tc.name,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 1,
				Credentials: creds,
				Extra:       map[string]any{codexFingerprintSeedExtraKey: testCodexFingerprintSeed},
			}
			wantUA := ResolveAccountCodexUserAgent(account)
			wantPoolTag := "sub2api-" + strings.TrimPrefix(strings.TrimSpace(httpclient.BridgeAccountIDFromContext(withOpenAIBridgeAccountID(context.Background(), account))), "sub2api-")
			require.Contains(t, wantUA, tc.wantSub)
			require.Equal(t, openai.CodexCLIOriginator+"/"+CodexCanonicalClientVersion()+tc.wantSub, wantUA)

			// Surface 1a & 1b: Inference /responses & /responses/compact
			gw := &OpenAIGatewayService{cfg: &config.Config{}}
			for _, path := range []string{"/v1/responses", "/v1/responses/compact"} {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				body := []byte(`{"model":"gpt-5.6-sol","stream":true,"input":[]}`)
				c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				reqFwd, err := gw.buildUpstreamRequest(context.Background(), c, account, body, "tok-5surf", true, "", true)
				require.NoError(t, err)
				require.Equal(t, wantUA, reqFwd.Header.Get("User-Agent"), "forward "+path)

				reqPT, err := gw.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, body, "tok-5surf")
				require.NoError(t, err)
				require.Equal(t, wantUA, reqPT.Header.Get("User-Agent"), "passthrough "+path)
			}

			// Surface 2: /backend-api/codex/models (UA + bridge pool tag)
			var modelsUA, modelsTag string
			modelsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				modelsUA = r.Header.Get("User-Agent")
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-5.6-sol"}]}`)
			}))
			defer modelsSrv.Close()
			oldModelsURL := chatgptCodexModelsURL
			chatgptCodexModelsURL = modelsSrv.URL + "/backend-api/codex/models"
			t.Cleanup(func() { chatgptCodexModelsURL = oldModelsURL })

			// Also verify fetchOpenAIModelsUpstream stamps BridgeAccountID into req.Context() via bridge intercept test below.
			manifest, err := gw.FetchCodexModelsManifest(context.Background(), account, "", "")
			require.NoError(t, err)
			require.NotNil(t, manifest)
			require.Equal(t, wantUA, modelsUA, "/codex/models UA must match inference")

			// Verify models bridge pool tag directly against a mock Rust bridge server.
			bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				modelsTag = r.Header.Get(httpclient.HeaderBridgeAccountID)
				require.Equal(t, wantUA, r.Header.Get("User-Agent"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-5.6-sol"}]}`)
			}))
			defer bridgeSrv.Close()
			t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, bridgeSrv.URL)
			t.Setenv(httpclient.EnvOpenAIRustTLSBridgeHosts, "chatgpt.com")
			t.Setenv(httpclient.EnvOpenAIRustTLSBridgePathPrefix, "/backend-api/codex")
			chatgptCodexModelsURL = "https://chatgpt.com/backend-api/codex/models"
			gwFresh := &OpenAIGatewayService{cfg: &config.Config{}}
			_, err = gwFresh.FetchCodexModelsManifest(context.Background(), account, "", "")
			require.NoError(t, err)
			require.Equal(t, wantPoolTag, modelsTag, "/codex/models must use sub2api-<id> bridge pool")
			t.Setenv(httpclient.EnvOpenAIRustTLSBridgeURL, "")

			// Surface 3: /backend-api/wham/* (Quota headers + BridgeAccountID on req.Context())
			quotaRepo := &stubQuotaAccountRepo{accounts: map[int64]*Account{account.ID: account}}
			tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "tok-5surf"}}
			var quotaUA, quotaTag string
			quotaFactory := func(string) (*req.Client, error) {
				c := req.C().SetTimeout(5 * time.Second)
				c.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
					return func(r *http.Request) (*http.Response, error) {
						if strings.Contains(r.URL.Path, "/wham/usage") {
							quotaUA = r.Header.Get("User-Agent")
							quotaTag = httpclient.BridgeAccountIDFromContext(r.Context())
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"account_id":"acct-5surf","plan_type":"plus"}`)),
						}, nil
					}
				})
				return c, nil
			}
			quotaSvc := NewOpenAIQuotaService(quotaRepo, nil, NewOpenAITokenProvider(quotaRepo, tokenCache, nil), quotaFactory, nil)
			_, err = quotaSvc.QueryUsage(context.Background(), account.ID)
			require.NoError(t, err)
			require.Equal(t, wantUA, quotaUA, "/wham/usage UA must match inference")
			require.Equal(t, wantPoolTag, quotaTag, "/wham/usage must carry sub2api-<id> in ctx")

			// Surface 4 & 5: OAuth Refresh + accounts/check + subscriptions + settings
			acctID := "acct-5surf-" + tc.name + "-" + uuid.NewString()
			t.Cleanup(func() { openAIRefreshEnrichLast.Delete(acctID + "|u-5surf") })
			oauthStub := &tier1CaptureOAuthClient{idToken: makeFakeOpenAIIDToken(t, acctID, "u-5surf")}
			var privacyCtxUAs []string
			var privacyTags []string
			privacyFactory := func(string) (*req.Client, error) {
				c := req.C().SetTimeout(5 * time.Second)
				c.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
					return func(r *http.Request) (*http.Response, error) {
						privacyCtxUAs = append(privacyCtxUAs, openai.CodexUserAgentFromContext(r.Context()))
						privacyTags = append(privacyTags, httpclient.BridgeAccountIDFromContext(r.Context()))
						var respBody string
						switch {
						case strings.Contains(r.URL.Path, "/accounts/check"):
							respBody = `{"accounts":{"` + acctID + `":{"account":{"account_id":"` + acctID + `","plan_type":"plus","is_default":true}}}}`
						case strings.Contains(r.URL.Path, "/subscriptions"):
							respBody = `{"plan_type":"plus","active_until":"2026-12-31T00:00:00Z"}`
						default:
							respBody = `{"ok":true}`
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(respBody)),
						}, nil
					}
				})
				return c, nil
			}
			oauthSvc := NewOpenAIOAuthService(nil, oauthStub)
			defer oauthSvc.Stop()
			oauthSvc.SetPrivacyClientFactory(privacyFactory)

			_, err = oauthSvc.RefreshAccountToken(context.Background(), account)
			require.NoError(t, err)
			require.Equal(t, wantPoolTag, oauthStub.lastBridgeTag, "OAuth RefreshAccountToken must pass sub2api-<id>")
			require.Equal(t, wantUA, oauthStub.lastCodexUA, "OAuth RefreshAccountToken must pass account UA")
			require.Len(t, privacyCtxUAs, 3, "must hit accounts/check, subscriptions, and settings")
			for i := range privacyCtxUAs {
				require.Equal(t, wantUA, privacyCtxUAs[i], "privacy surface #%d ctx UA must match inference", i)
				require.Equal(t, wantPoolTag, privacyTags[i], "privacy surface #%d must carry sub2api-<id>", i)
			}

			// Verify TokenRefreshService.ensureOpenAIPrivacy and adminServiceImpl.{Ensure,Force}OpenAIPrivacy also unify pool + UA.
			var bgCtxUAs []string
			var bgTags []string
			bgFactory := func(string) (*req.Client, error) {
				c := req.C().SetTimeout(5 * time.Second)
				c.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
					return func(r *http.Request) (*http.Response, error) {
						bgCtxUAs = append(bgCtxUAs, openai.CodexUserAgentFromContext(r.Context()))
						bgTags = append(bgTags, httpclient.BridgeAccountIDFromContext(r.Context()))
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
						}, nil
					}
				})
				return c, nil
			}
			trs := &TokenRefreshService{accountRepo: quotaRepo, privacyClientFactory: bgFactory}
			trs.ensureOpenAIPrivacy(context.Background(), account)
			adminSvc := &adminServiceImpl{accountRepo: quotaRepo, privacyClientFactory: bgFactory}
			require.Equal(t, PrivacyModeTrainingOff, adminSvc.EnsureOpenAIPrivacy(context.Background(), account))
			require.Equal(t, PrivacyModeTrainingOff, adminSvc.ForceOpenAIPrivacy(context.Background(), account))
			require.Equal(t, []string{wantUA, wantUA, wantUA}, bgCtxUAs)
			require.Equal(t, []string{wantPoolTag, wantPoolTag, wantPoolTag}, bgTags)
		})
	}
}

// ==================== Code Review Fixes Regression Tests ====================

func TestReviewFix_NoonCSTPromptCacheStabilityViaSessionUUIDv7Anchor(t *testing.T) {
	// Session started at 2026-12-21 02:30 Asia/Shanghai (2026-12-20 13:30 America/New_York).
	sessionStart := time.Date(2026, 12, 20, 18, 30, 0, 0, time.UTC)
	sessionV7 := deriveStableCodexUUIDv7("test-noon-cst-session", sessionStart.UnixMilli())

	proxyID := int64(818)
	validProxy := &Proxy{ID: proxyID, Protocol: "http", Host: "proxy.ny.example", Port: 8080, Status: StatusActive}
	latencyCache := &stubProxyLatencyCache{
		data: map[int64]*ProxyLatencyInfo{proxyID: {Success: true, Timezone: "America/New_York"}},
	}
	svc := &OpenAIGatewayService{
		cfg:                     &config.Config{},
		requestTimezoneResolver: NewOpenAIRequestTimezoneResolver(latencyCache, DefaultOpenAIRequestTimezone),
	}
	account := newTestOAuthAccount(8818, map[string]any{codexFingerprintModeExtraKey: "session"})
	account.ProxyID = &proxyID
	account.Proxy = validProxy

	body := []byte(`{"model":"gpt-5.6-sol","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\n  <cwd>/repo</cwd>\n  <current_date>2026-12-21</current_date>\n  <timezone>Asia/Shanghai</timezone>\n</environment_context>"}]}]}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("session-id", sessionV7)

	// Rewriting at ANY wall-clock time (including after noon CST / midnight EST) MUST produce
	// byte-identical Turn 1 <environment_context> anchored to sessionV7.
	turn1 := svc.rewriteOpenAILocalTimeForAccount(context.Background(), c, account, body)
	turn20 := svc.rewriteOpenAILocalTimeForAccount(context.Background(), c, account, body)
	require.Equal(t, string(turn1), string(turn20))
	env := gjson.GetBytes(turn1, "input.0.content.0.text").String()
	require.Contains(t, env, "<current_date>2026-12-20</current_date>")
	require.Contains(t, env, "<timezone>America/New_York</timezone>")
}

func TestReviewFix_CodexTurnClockBoundedAndSkipsEphemeralTurnRequest(t *testing.T) {
	// 1. Bounded clock enforces hard cap and evicts expired entries first, then oldest quarter.
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	clock := &codexTurnClock{
		entries:    make(map[string]codexTurnClockEntry),
		maxEntries: 32,
		ttl:        time.Hour,
		now:        func() time.Time { return now },
	}
	for i := 0; i < 200; i++ {
		now = now.Add(time.Second)
		_ = clock.StartedAt("sess-" + uuid.NewString())
		require.LessOrEqual(t, clock.Len(), 32, "codexTurnClock must never exceed maxEntries")
	}

	// 2. Ephemeral "turn" and "request" keys must NEVER be stored in defaultCodexTurnClock.
	account := &Account{
		ID:          9201,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "acct-ephemeral-clock"},
	}
	beforeLen := defaultCodexTurnClock.Len()
	for i := 0; i < 20; i++ {
		turnOut := scopeCodexAccountIdentityValue(account, 1, "turn", "ephemeral-turn-"+uuid.NewString())
		reqOut := scopeCodexAccountIdentityValue(account, 1, "request", "ephemeral-req-"+uuid.NewString())
		require.True(t, isCanonicalUUIDv7(turnOut))
		require.True(t, isCanonicalUUIDv7(reqOut))
	}
	require.Equal(t, beforeLen, defaultCodexTurnClock.Len(), "turn/request keys must never be cached in defaultCodexTurnClock")
}

func TestReviewFix_WindowIDUppercaseAndContextWindowUUIDv7(t *testing.T) {
	account := &Account{
		ID:          9202,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "acct-window-norm"},
	}
	rootV7 := uuid.Must(uuid.NewV7()).String()
	upperV7 := strings.ToUpper(rootV7)

	scopedThread := scopeCodexAccountIdentityValue(account, 5, "thread", rootV7)
	require.Equal(t, scopedThread+":2", scopeCodexAccountIdentityValue(account, 5, "window", upperV7+":2"))
	require.Equal(t, scopedThread+":4", scopeCodexAccountIdentityValue(account, 5, "context_window", upperV7+":4"))

	// Non-composite context_window and fallback window must derive UUIDv7 (not UUIDv4).
	ctxWinOut := scopeCodexAccountIdentityValue(account, 5, "context_window", "opaque-context-window")
	winFallbackOut := scopeCodexAccountIdentityValue(account, 5, "window", "opaque-window")
	require.True(t, isCanonicalUUIDv7(ctxWinOut), "context_window fallback must be UUIDv7")
	require.True(t, isCanonicalUUIDv7(winFallbackOut), "window fallback must be UUIDv7")
}

func TestReviewFix_PromptCacheKeyConvergenceWithoutClientMetadataAndCompactConvergence(t *testing.T) {
	gin.SetMode(gin.TestMode)
	clientV7 := uuid.Must(uuid.NewV7()).String()

	for _, mode := range []string{"session", "full"} {
		for _, passthrough := range []bool{false, true} {
			name := mode + "_forward"
			if passthrough {
				name = mode + "_passthrough"
			}
			t.Run(name, func(t *testing.T) {
				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid-m8"}},
					Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
				}}
				svc := &OpenAIGatewayService{
					cfg:           &config.Config{},
					httpUpstream:  upstream,
					toolCorrector: NewCodexToolCorrector(),
				}
				account := newTestOAuthAccount(9301, map[string]any{
					codexFingerprintModeExtraKey: mode,
					codexFingerprintSeedExtraKey: testCodexFingerprintSeed,
					"openai_oauth_passthrough":   passthrough,
				})
				account.Status = StatusActive
				account.Schedulable = true
				account.Concurrency = 1
				account.Credentials = map[string]any{"access_token": "tok-m8", "chatgpt_account_id": "acct-m8"}

				// 1. /v1/responses with session-id header + body.prompt_cache_key WITHOUT body.client_metadata.
				respBody := []byte(`{"model":"gpt-5.6-sol","stream":true,"prompt_cache_key":"` + clientV7 + `","input":[{"type":"message","role":"user","content":"hi"}]}`)
				c1, _ := gin.CreateTestContext(httptest.NewRecorder())
				c1.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(respBody))
				c1.Request.Header.Set("session-id", clientV7)
				c1.Set("api_key", &APIKey{ID: 77})

				_, err := svc.Forward(context.Background(), c1, account, respBody)
				require.NoError(t, err)
				require.NotNil(t, upstream.lastReq)
				respSessionID := upstream.lastReq.Header.Get("session-id")
				respThreadID := upstream.lastReq.Header.Get("thread-id")
				respWindowID := upstream.lastReq.Header.Get("x-codex-window-id")
				require.True(t, isCanonicalUUIDv7(respSessionID))
				require.True(t, isCanonicalUUIDv7(respThreadID))
				require.Equal(t, respSessionID, gjson.GetBytes(upstream.lastBody, "prompt_cache_key").String(),
					"prompt_cache_key must converge to session-id even when client_metadata is absent")

				// 2. /v1/responses/compact MUST carry identical converged session-id / thread-id / x-codex-window-id
				// WITHOUT injecting client_metadata into compact body.
				compactUpstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid-compact"}},
					Body:       io.NopCloser(strings.NewReader(compactProbeSSESuccessBody)),
				}}
				svc.httpUpstream = compactUpstream
				compactBody := []byte(`{"model":"gpt-5.4","stream":false,"input":[]}`)
				c2, _ := gin.CreateTestContext(httptest.NewRecorder())
				c2.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", bytes.NewReader(compactBody))
				c2.Request.Header.Set("session-id", clientV7)
				c2.Set("api_key", &APIKey{ID: 77})

				_, err = svc.Forward(context.Background(), c2, account, compactBody)
				require.NoError(t, err)
				require.NotNil(t, compactUpstream.lastReq)
				require.Equal(t, respSessionID, compactUpstream.lastReq.Header.Get("session-id"))
				require.Equal(t, respThreadID, compactUpstream.lastReq.Header.Get("thread-id"))
				require.Equal(t, respThreadID, compactUpstream.lastReq.Header.Get("x-client-request-id"))
				require.Equal(t, respWindowID, compactUpstream.lastReq.Header.Get("x-codex-window-id"))
				require.False(t, gjson.GetBytes(compactUpstream.lastBody, "client_metadata").Exists(),
					"compact body must not have client_metadata injected")
			})
		}
	}

	// resolveOpenAICompactSessionID prefers hyphenated session-id and falls back to UUIDv7.
	cPref, _ := gin.CreateTestContext(httptest.NewRecorder())
	cPref.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", nil)
	cPref.Request.Header.Set("session-id", "hyphen-first")
	cPref.Request.Header.Set("session_id", "underscore-second")
	require.Equal(t, "hyphen-first", resolveOpenAICompactSessionID(cPref))

	cFallback, _ := gin.CreateTestContext(httptest.NewRecorder())
	cFallback.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", nil)
	require.True(t, isCanonicalUUIDv7(resolveOpenAICompactSessionID(cFallback)))
}

type stubReferralClientCapture struct {
	lastEligibilityCtx context.Context
	lastInviteCtx      context.Context
}

func (s *stubReferralClientCapture) QueryEligibility(ctx context.Context, _ OpenAIReferralCall) (*OpenAIReferralEligibility, error) {
	s.lastEligibilityCtx = ctx
	capCount := 2
	reqConfirm := true
	return &OpenAIReferralEligibility{
		ShouldShow:                   true,
		RemainingSendCapacity:        &capCount,
		RequiresExplicitConfirmation: &reqConfirm,
	}, nil
}

func (s *stubReferralClientCapture) SendInvite(ctx context.Context, _ OpenAIReferralCall, _ string) error {
	s.lastInviteCtx = ctx
	return nil
}

func TestReviewFix_ReferralsBridgeContextAndSparkShadowParentPoolUnification(t *testing.T) {
	parentID := int64(42)
	parent := &Account{
		ID:          parentID,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 2,
		Credentials: map[string]any{"access_token": "tok-parent", "chatgpt_account_id": "acct-parent"},
		Extra:       map[string]any{codexFingerprintSeedExtraKey: testCodexFingerprintSeed},
	}
	shadow := &Account{
		ID:              200,
		Platform:        PlatformOpenAI,
		Type:            AccountTypeOAuth,
		Status:          StatusActive,
		Schedulable:     true,
		Concurrency:     2,
		ParentAccountID: &parentID,
		QuotaDimension:  QuotaDimensionSpark,
	}
	wantUA := ResolveAccountCodexUserAgent(parent)

	// 1. Referrals attach parent BridgeAccountID and CodexUserAgent to callCtx.
	refCapture := &stubReferralClientCapture{}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{parent.ID: parent, shadow.ID: shadow}}
	tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(parent): "tok-parent"}}
	quotaSvc := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokenCache, nil), func(string) (*req.Client, error) { return req.C(), nil }, refCapture)

	_, err := quotaSvc.QueryReferralEligibility(context.Background(), shadow.ID)
	require.NoError(t, err)
	require.Equal(t, "sub2api-42", httpclient.BridgeAccountIDFromContext(refCapture.lastEligibilityCtx))
	require.Equal(t, wantUA, openai.CodexUserAgentFromContext(refCapture.lastEligibilityCtx))

	_, err = quotaSvc.SendReferralInvite(context.Background(), parent.ID, OpenAIReferralSendRequest{
		Email: "friend@example.com", ProgramID: openAIReferralConsumer, Confirmed: true,
	})
	require.NoError(t, err)
	require.Equal(t, "sub2api-42", httpclient.BridgeAccountIDFromContext(refCapture.lastInviteCtx))
	require.Equal(t, wantUA, openai.CodexUserAgentFromContext(refCapture.lastInviteCtx))

	// 2. Spark shadow inference unifies pool accountID onto parent ID (42),
	// and withOpenAIBridgeAccountID emits parent tag "sub2api-42".
	var gotAccountID int64
	upstream := &httpUpstreamShadowCapture{
		onDo: func(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
			gotAccountID = accountID
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		},
	}
	gw := &OpenAIGatewayService{httpUpstream: upstream}
	req, err := http.NewRequest(http.MethodPost, chatgptCodexURL, strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err := gw.doOpenAIUpstream(req, "", shadow)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, parentID, gotAccountID, "shadow upstream must unify onto parent credential ID")
	require.Equal(t, "sub2api-42", httpclient.BridgeAccountIDFromContext(withOpenAIBridgeAccountID(context.Background(), shadow)))
}

type stubHydrateSchedulerCache struct {
	SchedulerCache
	accounts map[int64]*Account
}

func (s *stubHydrateSchedulerCache) GetAccount(_ context.Context, accountID int64) (*Account, error) {
	return s.accounts[accountID], nil
}

type httpUpstreamShadowCapture struct {
	HTTPUpstream
	onDo func(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error)
}

func (c *httpUpstreamShadowCapture) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	return c.onDo(req, proxyURL, accountID, accountConcurrency)
}

func TestReviewFix_SecondaryPathsHeaderProjectionAndAccountPersona(t *testing.T) {
	account := &Account{
		ID:          9401,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "tok-sec", "chatgpt_account_id": "acct-sec"},
		Extra:       map[string]any{codexFingerprintSeedExtraKey: testCodexFingerprintSeed},
	}
	wantUA := ResolveAccountCodexUserAgent(account)

	// 1. applyOpenAICodexProbeHeaders emits "<uuidv7>:0" for X-Codex-Window-ID.
	probeHdr := http.Header{}
	applyOpenAICodexProbeHeaders(probeHdr)
	winParts := strings.Split(probeHdr.Get("X-Codex-Window-ID"), ":")
	require.Len(t, winParts, 2)
	require.True(t, isCanonicalUUIDv7(winParts[0]), "probe X-Codex-Window-ID prefix must be UUIDv7")
	require.Equal(t, "0", winParts[1])

	// 2. applyLiveUpstreamIdentityHeaders uses account persona UA and UUIDv7 session-id/thread-id.
	liveHdr := http.Header{}
	applyLiveUpstreamIdentityHeaders(liveHdr, account)
	require.Equal(t, wantUA, liveHdr.Get("User-Agent"))
	require.True(t, isCanonicalUUIDv7(liveHdr.Get("session-id")))
	require.True(t, isCanonicalUUIDv7(liveHdr.Get("thread-id")))
	require.Empty(t, liveHdr.Get("OpenAI-Beta"))
}
