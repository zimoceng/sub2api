//go:build unit

package handler

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

type p1StickyGatewayCache struct {
	service.GatewayCache
	mu       sync.Mutex
	bindings map[string]int64
	setCalls int
}

func newP1StickyGatewayCache() *p1StickyGatewayCache {
	return &p1StickyGatewayCache{
		bindings: make(map[string]int64),
	}
}

func (c *p1StickyGatewayCache) key(groupID int64, sessionHash string) string {
	return fmt.Sprintf("%d:%s", groupID, sessionHash)
}

func (c *p1StickyGatewayCache) GetSessionAccountID(_ context.Context, groupID int64, sessionHash string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id, ok := c.bindings[c.key(groupID, sessionHash)]; ok {
		return id, nil
	}
	return 0, service.ErrStickySessionNotFound
}

func (c *p1StickyGatewayCache) SetSessionAccountID(_ context.Context, groupID int64, sessionHash string, accountID int64, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bindings[c.key(groupID, sessionHash)] = accountID
	c.setCalls++
	return nil
}

func (c *p1StickyGatewayCache) RefreshSessionTTL(_ context.Context, _ int64, _ string, _ time.Duration) error {
	return nil
}

func (c *p1StickyGatewayCache) DeleteSessionAccountID(_ context.Context, groupID int64, sessionHash string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.bindings, c.key(groupID, sessionHash))
	return nil
}

func (c *p1StickyGatewayCache) bind(groupID int64, sessionHash string, accountID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bindings[c.key(groupID, "openai:"+sessionHash)] = accountID
}

func (c *p1StickyGatewayCache) getBound(groupID int64, sessionHash string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bindings[c.key(groupID, "openai:"+sessionHash)]
}

func (c *p1StickyGatewayCache) getSetCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.setCalls
}

type p1ScriptedUpstream struct {
	mu           sync.Mutex
	callsByAcc   map[int64]int
	sequence     []int64
	respondFn    func(accountID int64, callNum int, req *http.Request) (*http.Response, error)
}

func newP1ScriptedUpstream(fn func(accountID int64, callNum int, req *http.Request) (*http.Response, error)) *p1ScriptedUpstream {
	return &p1ScriptedUpstream{
		callsByAcc: make(map[int64]int),
		respondFn:  fn,
	}
}

func (u *p1ScriptedUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.callsByAcc[accountID]++
	callNum := u.callsByAcc[accountID]
	u.sequence = append(u.sequence, accountID)
	u.mu.Unlock()
	return u.respondFn(accountID, callNum, req)
}

func (u *p1ScriptedUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func (u *p1ScriptedUpstream) callSequence() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]int64, len(u.sequence))
	copy(out, u.sequence)
	return out
}

func p1OKResponsesSSE(respID string) *http.Response {
	sse := fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\ndata: [DONE]\n\n", respID)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}
}

func p1OKResponsesJSON(respID string) *http.Response {
	body := fmt.Sprintf(`{"id":%q,"object":"response","status":"completed","model":"gpt-5.4","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":5}}`, respID)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func p1ErrorResponse(status int, msg string) *http.Response {
	body := fmt.Sprintf(`{"error":{"message":%q,"type":"server_error"}}`, msg)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestOpenAIP1DefenseB_AcquireOpenAIAccountSlot_PreservesStickyBindingAllBranches(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(7101)
	sessionHash := "p1-slot-preserve"

	oauthAcc := &service.Account{
		ID:          46,
		Name:        "oauth-46",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 2,
	}

	buildHandler := func(gwCache *p1StickyGatewayCache, slotCache *p0CountingSlotCache) *OpenAIGatewayHandler {
		cfg := &config.Config{}
		cfg.RunMode = config.RunModeSimple
		cfg.Default.RateMultiplier = 1
		repo := &p0MutableAccountRepo{accounts: []service.Account{*oauthAcc}}
		concurrencySvc := service.NewConcurrencyService(slotCache)
		billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
		t.Cleanup(billingCacheSvc.Stop)
		gw := service.NewOpenAIGatewayService(
			repo, nil, nil, nil, nil, nil, gwCache, cfg, nil, concurrencySvc,
			service.NewBillingService(cfg, nil),
			service.NewRateLimitService(repo, nil, cfg, nil, nil),
			billingCacheSvc, nil, &service.DeferredService{},
			nil, nil, nil, nil, nil, nil, nil,
		)
		return &OpenAIGatewayHandler{
			gatewayService:      gw,
			billingCacheService: billingCacheSvc,
			concurrencyHelper:   NewConcurrencyHelper(concurrencySvc, SSEPingFormatNone, time.Second),
		}
	}

	t.Run("WaitPlan fastAcquired with PreserveStickyBinding=true does not overwrite sticky #24", func(t *testing.T) {
		gwCache := newP1StickyGatewayCache()
		gwCache.bind(groupID, sessionHash, 24)
		slotCache := newP0CountingSlotCache()
		slotCache.acquireAccountSlotFn = func(context.Context, int64, int, string) (bool, error) {
			return true, nil
		}
		h := buildHandler(gwCache, slotCache)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		streamStarted := false
		sel := &service.AccountSelectionResult{
			Account:               oauthAcc,
			Acquired:              false,
			PreserveStickyBinding: true,
			WaitPlan: &service.AccountWaitPlan{
				AccountID:      oauthAcc.ID,
				MaxConcurrency: oauthAcc.Concurrency,
				Timeout:        2 * time.Second,
				MaxWaiting:     1,
			},
		}
		rel, res := h.acquireOpenAIAccountSlot(c, &groupID, sessionHash, sel, false, &streamStarted, zap.NewNop(), nil)
		require.Equal(t, openAISlotAcquireOK, res)
		if rel != nil {
			rel()
		}
		require.Equal(t, int64(24), gwCache.getBound(groupID, sessionHash), "fastAcquired with PreserveStickyBinding=true must NOT overwrite sticky #24")
		require.Equal(t, 0, gwCache.getSetCalls())
	})

	t.Run("WaitPlan wait-wakeup with PreserveStickyBinding=true does not overwrite sticky #24", func(t *testing.T) {
		gwCache := newP1StickyGatewayCache()
		gwCache.bind(groupID, sessionHash, 24)
		slotCache := newP0CountingSlotCache()
		var attempts atomic.Int32
		slotCache.acquireAccountSlotFn = func(context.Context, int64, int, string) (bool, error) {
			// 1st attempt: fastAcquired fails -> enters wait queue; 2nd attempt inside wait succeeds.
			return attempts.Add(1) >= 2, nil
		}
		h := buildHandler(gwCache, slotCache)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		streamStarted := false
		sel := &service.AccountSelectionResult{
			Account:               oauthAcc,
			Acquired:              false,
			PreserveStickyBinding: true,
			WaitPlan: &service.AccountWaitPlan{
				AccountID:      oauthAcc.ID,
				MaxConcurrency: oauthAcc.Concurrency,
				Timeout:        2 * time.Second,
				MaxWaiting:     1,
			},
		}
		rel, res := h.acquireOpenAIAccountSlot(c, &groupID, sessionHash, sel, false, &streamStarted, zap.NewNop(), nil)
		require.Equal(t, openAISlotAcquireOK, res)
		if rel != nil {
			rel()
		}
		require.Equal(t, int64(24), gwCache.getBound(groupID, sessionHash), "WaitPlan wakeup with PreserveStickyBinding=true must NOT overwrite sticky #24")
		require.Equal(t, 0, gwCache.getSetCalls())
	})

	t.Run("WaitPlan fastAcquired and wait-wakeup with PreserveStickyBinding=false still bind #46", func(t *testing.T) {
		for _, fastSucceeds := range []bool{true, false} {
			gwCache := newP1StickyGatewayCache()
			gwCache.bind(groupID, sessionHash, 24)
			slotCache := newP0CountingSlotCache()
			var attempts atomic.Int32
			slotCache.acquireAccountSlotFn = func(context.Context, int64, int, string) (bool, error) {
				if fastSucceeds {
					return true, nil
				}
				return attempts.Add(1) >= 2, nil
			}
			h := buildHandler(gwCache, slotCache)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			streamStarted := false
			sel := &service.AccountSelectionResult{
				Account:               oauthAcc,
				Acquired:              false,
				PreserveStickyBinding: false,
				WaitPlan: &service.AccountWaitPlan{
					AccountID:      oauthAcc.ID,
					MaxConcurrency: oauthAcc.Concurrency,
					Timeout:        2 * time.Second,
					MaxWaiting:     1,
				},
			}
			rel, res := h.acquireOpenAIAccountSlot(c, &groupID, sessionHash, sel, false, &streamStarted, zap.NewNop(), nil)
			require.Equal(t, openAISlotAcquireOK, res)
			if rel != nil {
				rel()
			}
			require.Equal(t, int64(46), gwCache.getBound(groupID, sessionHash), "fastSucceeds=%v: normal non-preserved admission must bind #46", fastSucceeds)
		}
	})
}

func TestOpenAIP1DefenseB_Responses_EndToEnd_503SpilloverPreservesAPIKeySticky(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now()
	groupID := int64(7201)
	const sessionID = "codex-p1-session-503"
	sessionHash := service.DeriveSessionHashFromSeed(sessionID)

	newTestStack := func(
		t *testing.T,
		continuityEnabled bool,
		waitPlanOnOAuth bool,
		upstreamFn func(accountID int64, callNum int, req *http.Request) (*http.Response, error),
	) (*OpenAIGatewayHandler, *p1StickyGatewayCache, *p1ScriptedUpstream, *service.APIKey) {
		apiKeyAcc := service.Account{
			ID:          24,
			Name:        "openai-apikey-24",
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeAPIKey,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 4,
			Priority:    1,
			GroupIDs:    []int64{groupID},
			Credentials: map[string]any{"api_key": "sk-apikey-24"},
		}
		oauthAcc := service.Account{
			ID:          46,
			Name:        "openai-oauth-46",
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 2,
			Priority:    2,
			GroupIDs:    []int64{groupID},
			Credentials: map[string]any{
				"access_token":       "eyJhbGciOiJub25lIn0.eyJodHRwczovL2FwaS5vcGVuYWkuY29tL2F1dGgiOnsiY2hhdGdwdF9hY2NvdW50X2lkIjoiYWNjdC00NiJ9fQ.sig",
				"chatgpt_account_id": "acct-46",
			},
			Extra: map[string]any{
				"codex_5h_used_percent":  10.0,
				"codex_5h_reset_at":      now.Add(2 * time.Hour).UTC().Format(time.RFC3339),
				"codex_usage_updated_at": now.Add(-1 * time.Minute).UTC().Format(time.RFC3339),
			},
		}

		repo := &p0MutableAccountRepo{accounts: []service.Account{apiKeyAcc, oauthAcc}}
		gwCache := newP1StickyGatewayCache()
		gwCache.bind(groupID, sessionHash, 24)

		slotCache := newP0CountingSlotCache()
		slotCache.acquireUserSlotFn = func(context.Context, int64, int, string) (bool, error) { return true, nil }
		var oauthAcquireCalls atomic.Int32
		slotCache.acquireAccountSlotFn = func(_ context.Context, accountID int64, _ int, _ string) (bool, error) {
			if waitPlanOnOAuth && accountID == 46 {
				// 1st call inside scheduler fails -> returns WaitPlan; 2nd call inside handler fast-path fails -> enters wait; 3rd succeeds!
				return oauthAcquireCalls.Add(1) >= 3, nil
			}
			return true, nil
		}

		cfg := &config.Config{}
		cfg.RunMode = config.RunModeSimple
		cfg.Default.RateMultiplier = 1
		cfg.Gateway.Scheduling.LoadBatchEnabled = true
		cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
		cfg.Gateway.Scheduling.StickySessionWaitTimeout = 2 * time.Second
		cfg.Gateway.Scheduling.FallbackWaitTimeout = 2 * time.Second
		cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
		cont := service.DefaultOpenAISessionContinuityConfig()
		cont.Enabled = continuityEnabled
		cfg.Gateway.OpenAISessionContinuity = cont

		concurrencySvc := service.NewConcurrencyService(slotCache)
		upstream := newP1ScriptedUpstream(upstreamFn)
		billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
		t.Cleanup(billingCacheSvc.Stop)
		gw := service.NewOpenAIGatewayService(
			repo, nil, nil, nil, nil, nil, gwCache, cfg, nil, concurrencySvc,
			service.NewBillingService(cfg, nil),
			service.NewRateLimitService(repo, nil, cfg, nil, nil),
			billingCacheSvc, upstream, &service.DeferredService{},
			nil, nil, nil, nil, nil, nil, nil,
		)
		h := &OpenAIGatewayHandler{
			gatewayService:      gw,
			billingCacheService: billingCacheSvc,
			apiKeyService:       &service.APIKeyService{},
			concurrencyHelper:   NewConcurrencyHelper(concurrencySvc, SSEPingFormatNone, time.Second),
			maxAccountSwitches:  3,
		}
		apiKey := &service.APIKey{
			ID:      7201,
			GroupID: &groupID,
			User:    &service.User{ID: 8201, Status: service.StatusActive},
			Group:   &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
		}
		return h, gwCache, upstream, apiKey
	}

	invokeResponses := func(h *OpenAIGatewayHandler, apiKey *service.APIKey, body []byte) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Header.Set("session-id", sessionID)
		c.Set(string(middleware.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 4})
		h.Responses(c)
		return w
	}

	t.Run("Turn 1 503 spillover to OAuth preserves sticky #24 and Turn 2 returns to #24", func(t *testing.T) {
		h, gwCache, upstream, apiKey := newTestStack(t, true, false, func(accountID int64, callNum int, _ *http.Request) (*http.Response, error) {
			if accountID == 24 && callNum == 1 {
				return p1ErrorResponse(http.StatusServiceUnavailable, "upstream 503"), nil
			}
			if accountID == 46 {
				return p1OKResponsesSSE("resp_oauth_46"), nil
			}
			return p1OKResponsesJSON("resp_apikey_24_turn2"), nil
		})

		reqBody := []byte(`{"model":"gpt-5.4","stream":false,"input":"hello"}`)
		w1 := invokeResponses(h, apiKey, reqBody)
		require.Equal(t, http.StatusOK, w1.Code, "body=%s", w1.Body.String())
		require.Equal(t, []int64{24, 46}, upstream.callSequence())
		require.Equal(t, int64(24), gwCache.getBound(groupID, sessionHash), "Turn 1 transient 503 spillover must preserve sticky binding on #24")

		// Turn 2: goes straight back to API-Key #24!
		w2 := invokeResponses(h, apiKey, reqBody)
		require.Equal(t, http.StatusOK, w2.Code, "body=%s", w2.Body.String())
		require.Equal(t, []int64{24, 46, 24}, upstream.callSequence(), "Turn 2 must return to API-Key #24")
		require.Equal(t, int64(24), gwCache.getBound(groupID, sessionHash))
	})

	t.Run("WaitPlan spillover without ProfitGate still preserves sticky #24 in handler", func(t *testing.T) {
		h, gwCache, upstream, apiKey := newTestStack(t, true, true, func(accountID int64, callNum int, _ *http.Request) (*http.Response, error) {
			if accountID == 24 && callNum == 1 {
				return p1ErrorResponse(http.StatusServiceUnavailable, "upstream 503"), nil
			}
			return p1OKResponsesSSE("resp_oauth_wait_46"), nil
		})

		reqBody := []byte(`{"model":"gpt-5.4","stream":false,"input":"hello"}`)
		w := invokeResponses(h, apiKey, reqBody)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.Equal(t, []int64{24, 46}, upstream.callSequence())
		require.Equal(t, int64(24), gwCache.getBound(groupID, sessionHash), "WaitPlan spillover in acquireOpenAIAccountSlot must NOT overwrite sticky #24")
	})

	t.Run("429 on API-Key migrates sticky to OAuth #46", func(t *testing.T) {
		h, gwCache, upstream, apiKey := newTestStack(t, true, false, func(accountID int64, callNum int, _ *http.Request) (*http.Response, error) {
			if accountID == 24 && callNum == 1 {
				return p1ErrorResponse(http.StatusTooManyRequests, "rate limited"), nil
			}
			return p1OKResponsesSSE("resp_oauth_46_after_429"), nil
		})

		reqBody := []byte(`{"model":"gpt-5.4","stream":false,"input":"hello"}`)
		w := invokeResponses(h, apiKey, reqBody)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.Equal(t, []int64{24, 46}, upstream.callSequence())
		require.Equal(t, int64(46), gwCache.getBound(groupID, sessionHash), "non-5xx 429 must migrate sticky to #46")
	})

	t.Run("Continuity.Enabled=false preserves upstream overwrite on 503", func(t *testing.T) {
		h, gwCache, upstream, apiKey := newTestStack(t, false, false, func(accountID int64, callNum int, _ *http.Request) (*http.Response, error) {
			if accountID == 24 && callNum == 1 {
				return p1ErrorResponse(http.StatusServiceUnavailable, "upstream 503"), nil
			}
			return p1OKResponsesSSE("resp_oauth_46_off"), nil
		})

		reqBody := []byte(`{"model":"gpt-5.4","stream":false,"input":"hello"}`)
		w := invokeResponses(h, apiKey, reqBody)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.Equal(t, []int64{24, 46}, upstream.callSequence())
		require.Equal(t, int64(46), gwCache.getBound(groupID, sessionHash), "Continuity.Enabled=false must retain upstream overwrite behavior")
	})
}

func TestOpenAIP1DefenseB_ResponsesWebSocket_503SpilloverPreservesAPIKeySticky(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now()
	groupID := int64(7301)
	const sessionID = "ws-p1-session-503"
	sessionHash := service.DeriveSessionHashFromSeed(sessionID)

	apiKeyAcc := service.Account{
		ID:          24,
		Name:        "ws-apikey-24",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 4,
		Priority:    1,
		GroupIDs:    []int64{groupID},
		Credentials: map[string]any{"api_key": "sk-ws-24"},
		Extra: map[string]any{
			"openai_apikey_responses_websockets_v2_enabled": true,
			"openai_apikey_responses_websockets_v2_mode":    service.OpenAIWSIngressModeCtxPool,
		},
	}
	oauthAcc := service.Account{
		ID:          46,
		Name:        "ws-oauth-46",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 2,
		Priority:    2,
		GroupIDs:    []int64{groupID},
		Credentials: map[string]any{
			"access_token":       "eyJhbGciOiJub25lIn0.eyJodHRwczovL2FwaS5vcGVuYWkuY29tL2F1dGgiOnsiY2hhdGdwdF9hY2NvdW50X2lkIjoiYWNjdC00NiJ9fQ.sig",
			"chatgpt_account_id": "acct-46",
		},
		Extra: map[string]any{
			"codex_5h_used_percent":  10.0,
			"codex_5h_reset_at":      now.Add(2 * time.Hour).UTC().Format(time.RFC3339),
			"codex_usage_updated_at": now.Add(-1 * time.Minute).UTC().Format(time.RFC3339),
		},
	}

	cfg := &config.Config{}
	cfg.RunMode = config.RunModeSimple
	cfg.Default.RateMultiplier = 1
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.IngressModeDefault = service.OpenAIWSIngressModeHTTPBridge
	cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = true
	cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3
	cfg.Gateway.Scheduling.LoadBatchEnabled = true
	cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
	cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
	cont := service.DefaultOpenAISessionContinuityConfig()
	cont.Enabled = true
	cfg.Gateway.OpenAISessionContinuity = cont

	repo := &p0MutableAccountRepo{accounts: []service.Account{apiKeyAcc, oauthAcc}}
	gwCache := newP1StickyGatewayCache()
	gwCache.bind(groupID, sessionHash, 24)

	slotCache := newP0CountingSlotCache()
	slotCache.acquireUserSlotFn = func(context.Context, int64, int, string) (bool, error) { return true, nil }
	slotCache.acquireAccountSlotFn = func(context.Context, int64, int, string) (bool, error) { return true, nil }
	concurrencySvc := service.NewConcurrencyService(slotCache)

	upstream := newP1ScriptedUpstream(func(accountID int64, callNum int, _ *http.Request) (*http.Response, error) {
		if accountID == 24 && callNum == 1 {
			return p1ErrorResponse(http.StatusServiceUnavailable, "ws bridge upstream 503"), nil
		}
		return p1OKResponsesSSE("resp_ws_oauth_46"), nil
	})

	billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCacheSvc.Stop)
	gw := service.NewOpenAIGatewayService(
		repo, nil, nil, nil, nil, nil, gwCache, cfg, nil, concurrencySvc,
		service.NewBillingService(cfg, nil),
		service.NewRateLimitService(repo, nil, cfg, nil, nil),
		billingCacheSvc, upstream, &service.DeferredService{},
		nil, nil, nil, nil, nil, nil, nil,
	)

	h := &OpenAIGatewayHandler{
		gatewayService:      gw,
		billingCacheService: billingCacheSvc,
		apiKeyService:       &service.APIKeyService{},
		concurrencyHelper:   NewConcurrencyHelper(concurrencySvc, SSEPingFormatNone, time.Second),
		maxAccountSwitches:  3,
	}

	apiKey := &service.APIKey{
		ID:      7301,
		GroupID: &groupID,
		User:    &service.User{ID: 8301, Status: service.StatusActive},
		Group:   &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Request.Header.Set("session-id", sessionID)
		c.Set(string(middleware.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 4})
		c.Next()
	})
	router.GET("/openai/v1/responses", h.ResponsesWebSocket)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/openai/v1/responses"
	conn := dialOpenAIWSUserSlotTestClient(t, wsURL)
	writeOpenAIWSUserSlotTestMessage(t, conn, `{"type":"response.create","model":"gpt-5.4","input":[{"role":"user","content":"ws-turn-1"}]}`)
	event, err := readOpenAIWSUserSlotTestEvent(conn)
	require.NoError(t, err)
	require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
	require.Equal(t, []int64{24, 46}, upstream.callSequence(), "WS must fail over from #24 (503) to #46")
	require.Equal(t, int64(24), gwCache.getBound(groupID, sessionHash), "ResponsesWebSocket spillover must NOT overwrite durable sticky #24")
}

type p1AccountRepo struct {
	*p0MutableAccountRepo
}

func (r *p1AccountRepo) ListModelAvailabilityCandidates(_ context.Context, _ *int64, platforms []string, _ bool) ([]service.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	platformSet := make(map[string]struct{}, len(platforms))
	for _, p := range platforms {
		platformSet[p] = struct{}{}
	}
	out := make([]service.Account, 0, len(r.accounts))
	for i := range r.accounts {
		if len(platformSet) > 0 {
			if _, ok := platformSet[r.accounts[i].Platform]; !ok {
				continue
			}
		}
		out = append(out, r.accounts[i])
	}
	return out, nil
}

func TestOpenAIP1DefenseA_Responses_DrainingOAuthHeavyColdStartReturns503WithoutHealthPenalty(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now()
	groupID := int64(7401)

	oauthDraining := service.Account{
		ID:          46,
		Name:        "draining-oauth-46",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Priority:    1,
		GroupIDs:    []int64{groupID},
		Credentials: map[string]any{
			"access_token":       "eyJhbGciOiJub25lIn0.eyJodHRwczovL2FwaS5vcGVuYWkuY29tL2F1dGgiOnsiY2hhdGdwdF9hY2NvdW50X2lkIjoiYWNjdC00NiJ9fQ.sig",
			"chatgpt_account_id": "acct-46",
		},
		Extra: map[string]any{
			"codex_5h_used_percent":  45.0,
			"codex_5h_reset_at":      now.Add(2 * time.Hour).UTC().Format(time.RFC3339),
			"codex_usage_updated_at": now.Add(-1 * time.Minute).UTC().Format(time.RFC3339),
		},
	}

	repo := &p1AccountRepo{p0MutableAccountRepo: &p0MutableAccountRepo{accounts: []service.Account{oauthDraining}}}
	gwCache := newP1StickyGatewayCache()
	slotCache := newP0CountingSlotCache()
	slotCache.acquireUserSlotFn = func(context.Context, int64, int, string) (bool, error) { return true, nil }
	// Account 46 is at full concurrency, so selection falls into FallbackWait.
	slotCache.acquireAccountSlotFn = func(context.Context, int64, int, string) (bool, error) { return false, nil }

	cfg := &config.Config{}
	cfg.RunMode = config.RunModeSimple
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.Scheduling.LoadBatchEnabled = true
	cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
	cfg.Gateway.Scheduling.FallbackWaitTimeout = 2 * time.Second
	cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
	cont := service.DefaultOpenAISessionContinuityConfig()
	cont.Enabled = true
	cfg.Gateway.OpenAISessionContinuity = cont

	concurrencySvc := service.NewConcurrencyService(slotCache)
	upstream := newP1ScriptedUpstream(func(int64, int, *http.Request) (*http.Response, error) {
		t.Fatal("upstream must NOT be invoked when draining OAuth rejects heavy cold-start fallback wait")
		return nil, nil
	})
	billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCacheSvc.Stop)
	gw := service.NewOpenAIGatewayService(
		repo, nil, nil, nil, nil, nil, gwCache, cfg, nil, concurrencySvc,
		service.NewBillingService(cfg, nil),
		service.NewRateLimitService(repo, nil, cfg, nil, nil),
		billingCacheSvc, upstream, &service.DeferredService{},
		nil, nil, nil, nil, nil, nil, nil,
	)

	h := &OpenAIGatewayHandler{
		gatewayService:      gw,
		billingCacheService: billingCacheSvc,
		apiKeyService:       &service.APIKeyService{},
		concurrencyHelper:   NewConcurrencyHelper(concurrencySvc, SSEPingFormatNone, time.Second),
		maxAccountSwitches:  3,
	}

	apiKey := &service.APIKey{
		ID:      7401,
		GroupID: &groupID,
		User:    &service.User{ID: 8401, Status: service.StatusActive},
		Group:   &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
	}

	// Heavy cold-start payload (>= 24576 bytes).
	heavyBody := []byte(`{"model":"gpt-5.4","stream":false,"input":"` + strings.Repeat("x", 26000) + `"}`)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(heavyBody))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 4})

	h.Responses(c)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, "body=%s", w.Body.String())
	require.Empty(t, upstream.callSequence())
	require.False(t, gw.IsOpenAIAccountRuntimeBlocked(&oauthDraining), "fallback queue rejection must not runtime-block account")
	require.Zero(t, repo.tempCalls.Load(), "fallback queue rejection must not temp-unschedule account")
}
