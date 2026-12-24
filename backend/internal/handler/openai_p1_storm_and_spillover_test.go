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

type p1AtomicSlotCache struct {
	concurrencyCacheMock
	mu                 sync.Mutex
	activeSlots        map[int64]int
	waitingCounts      map[int64]int
	maxObservedWaiting map[int64]int
	totalAcquires      map[int64]int
	totalReleases      map[int64]int
	waitQueueFullHits  atomic.Int64
	userActive         int
	userAcquires       int
	userReleases       int
	holdUntilClosed    chan struct{}
	staleWaitSnapshot  atomic.Bool
}

func newP1AtomicSlotCache(holdUntilClosed chan struct{}) *p1AtomicSlotCache {
	return &p1AtomicSlotCache{
		activeSlots:        make(map[int64]int),
		waitingCounts:      make(map[int64]int),
		maxObservedWaiting: make(map[int64]int),
		totalAcquires:      make(map[int64]int),
		totalReleases:      make(map[int64]int),
		holdUntilClosed:    holdUntilClosed,
	}
}

func (c *p1AtomicSlotCache) isHeld() bool {
	if c.holdUntilClosed == nil {
		return false
	}
	select {
	case <-c.holdUntilClosed:
		return false
	default:
		return true
	}
}

func (c *p1AtomicSlotCache) AcquireUserSlot(_ context.Context, _ int64, maxConcurrency int, _ string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if maxConcurrency > 0 && c.userActive >= maxConcurrency {
		return false, nil
	}
	c.userActive++
	c.userAcquires++
	return true, nil
}

func (c *p1AtomicSlotCache) ReleaseUserSlot(_ context.Context, _ int64, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userActive--
	c.userReleases++
	return nil
}

func (c *p1AtomicSlotCache) AcquireAccountSlot(_ context.Context, accountID int64, maxConcurrency int, _ string) (bool, error) {
	if c.isHeld() {
		return false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if maxConcurrency > 0 && c.activeSlots[accountID] >= maxConcurrency {
		return false, nil
	}
	c.activeSlots[accountID]++
	c.totalAcquires[accountID]++
	return true, nil
}

func (c *p1AtomicSlotCache) ReleaseAccountSlot(_ context.Context, accountID int64, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.activeSlots[accountID]--
	c.totalReleases[accountID]++
	return nil
}

func (c *p1AtomicSlotCache) IncrementAccountWaitCount(_ context.Context, accountID int64, maxWait int) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if maxWait > 0 && c.waitingCounts[accountID] >= maxWait {
		c.waitQueueFullHits.Add(1)
		return false, nil
	}
	c.waitingCounts[accountID]++
	if c.waitingCounts[accountID] > c.maxObservedWaiting[accountID] {
		c.maxObservedWaiting[accountID] = c.waitingCounts[accountID]
	}
	return true, nil
}

func (c *p1AtomicSlotCache) DecrementAccountWaitCount(_ context.Context, accountID int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.waitingCounts[accountID] > 0 {
		c.waitingCounts[accountID]--
	}
	return nil
}

func (c *p1AtomicSlotCache) GetAccountWaitingCount(_ context.Context, accountID int64) (int, error) {
	if c.staleWaitSnapshot.Load() {
		return 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.waitingCounts[accountID], nil
}

func (c *p1AtomicSlotCache) GetAccountsLoadBatch(_ context.Context, accounts []service.AccountWithConcurrency) (map[int64]*service.AccountLoadInfo, error) {
	held := c.isHeld()
	stale := c.staleWaitSnapshot.Load()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[int64]*service.AccountLoadInfo, len(accounts))
	for _, a := range accounts {
		cur := c.activeSlots[a.ID]
		loadRate := 0
		if held {
			cur = a.MaxConcurrency
			loadRate = 100
		} else if a.MaxConcurrency > 0 {
			loadRate = (cur * 100) / a.MaxConcurrency
		}
		waitCount := c.waitingCounts[a.ID]
		if stale {
			waitCount = 0
		}
		out[a.ID] = &service.AccountLoadInfo{
			AccountID:          a.ID,
			CurrentConcurrency: cur,
			WaitingCount:       waitCount,
			LoadRate:           loadRate,
		}
	}
	return out, nil
}

func (c *p1AtomicSlotCache) totalWaiting() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for _, v := range c.waitingCounts {
		total += v
	}
	return total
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
	holdCh := make(chan struct{})
	slotCache := newP1AtomicSlotCache(holdCh)
	// Pre-occupy the single bounded H-2 fallback waiter slot (waitingCount=1) so the
	// 2nd storm request is rejected with 503 and zero health penalty.
	slotCache.waitingCounts[46] = 1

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
		t.Fatal("upstream must NOT be invoked when draining OAuth already has 1 waiter and rejects 2nd heavy cold-start request")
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
	require.Zero(t, slotCache.userActive, "user slot must not leak")
}

// Regression Test 2 (H-1): 10 concurrent Heavy cold-start requests racing on
// 3 full Fresh OAuth accounts (MaxWaiting=1, AllowSpilloverOnQueueFull=true) +
// 1 API-Key #24 (MaxWaiting=100) must smoothly spill over via
// openAISlotAcquireWaitQueueFull with 0 HTTP 429s, 0 slot leaks, and 0 health penalties.
func TestOpenAIP1H1_10ConcurrentTOCTOUSmoothSpilloverZero429(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now()
	groupID := int64(7501)

	makeFreshOAuth := func(id int64) service.Account {
		return service.Account{
			ID:          id,
			Name:        fmt.Sprintf("fresh-oauth-%d", id),
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 1,
			Priority:    1,
			GroupIDs:    []int64{groupID},
			Credentials: map[string]any{
				"access_token":       "eyJhbGciOiJub25lIn0.eyJodHRwczovL2FwaS5vcGVuYWkuY29tL2F1dGgiOnsiY2hhdGdwdF9hY2NvdW50X2lkIjoiYWNjdC10ZXN0In19.sig",
				"chatgpt_account_id": fmt.Sprintf("acct-%d", id),
			},
			Extra: map[string]any{
				"codex_5h_used_percent":  10.0,
				"codex_5h_reset_at":      now.Add(2 * time.Hour).UTC().Format(time.RFC3339),
				"codex_usage_updated_at": now.Add(-1 * time.Minute).UTC().Format(time.RFC3339),
			},
		}
	}
	apiKey24 := service.Account{
		ID:          24,
		Name:        "apikey-24",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 4,
		Priority:    2,
		GroupIDs:    []int64{groupID},
		Credentials: map[string]any{
			"api_key":  "sk-p1-h1-test",
			"base_url": "https://api.openai.com/v1",
		},
	}

	t.Run("acquireOpenAIAccountSlot_respects_AllowSpilloverOnQueueFull_flag", func(t *testing.T) {
		oauth := makeFreshOAuth(101)
		holdCh := make(chan struct{})
		slotCache := newP1AtomicSlotCache(holdCh)
		slotCache.waitingCounts[101] = 1

		cfg := &config.Config{}
		cfg.RunMode = config.RunModeSimple
		cfg.Default.RateMultiplier = 1
		repo := &p0MutableAccountRepo{accounts: []service.Account{oauth}}
		concurrencySvc := service.NewConcurrencyService(slotCache)
		billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
		t.Cleanup(billingCacheSvc.Stop)
		gw := service.NewOpenAIGatewayService(
			repo, nil, nil, nil, nil, nil, newP1StickyGatewayCache(), cfg, nil, concurrencySvc,
			service.NewBillingService(cfg, nil),
			service.NewRateLimitService(repo, nil, cfg, nil, nil),
			billingCacheSvc, nil, &service.DeferredService{},
			nil, nil, nil, nil, nil, nil, nil,
		)
		h := &OpenAIGatewayHandler{
			gatewayService:      gw,
			billingCacheService: billingCacheSvc,
			concurrencyHelper:   NewConcurrencyHelper(concurrencySvc, SSEPingFormatNone, time.Second),
		}

		// AllowSpilloverOnQueueFull=true: returns openAISlotAcquireWaitQueueFull without writing HTTP 429.
		wSpill := httptest.NewRecorder()
		cSpill, _ := gin.CreateTestContext(wSpill)
		cSpill.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		streamStarted := false
		rel, status := h.acquireOpenAIAccountSlot(cSpill, &groupID, "", &service.AccountSelectionResult{
			Account: &oauth,
			WaitPlan: &service.AccountWaitPlan{
				AccountID:                 oauth.ID,
				MaxConcurrency:            oauth.Concurrency,
				Timeout:                   time.Second,
				MaxWaiting:                1,
				AllowSpilloverOnQueueFull: true,
			},
		}, false, &streamStarted, zap.NewNop(), nil)
		require.Nil(t, rel)
		require.Equal(t, openAISlotAcquireWaitQueueFull, status)
		require.Zero(t, wSpill.Body.Len(), "spillover must not write any error response")

		// AllowSpilloverOnQueueFull=false: preserves standard HTTP 429 response.
		w429 := httptest.NewRecorder()
		c429, _ := gin.CreateTestContext(w429)
		c429.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		rel429, status429 := h.acquireOpenAIAccountSlot(c429, &groupID, "", &service.AccountSelectionResult{
			Account: &oauth,
			WaitPlan: &service.AccountWaitPlan{
				AccountID:                 oauth.ID,
				MaxConcurrency:            oauth.Concurrency,
				Timeout:                   time.Second,
				MaxWaiting:                1,
				AllowSpilloverOnQueueFull: false,
			},
		}, false, &streamStarted, zap.NewNop(), nil)
		require.Nil(t, rel429)
		require.Equal(t, openAISlotAcquireFailed, status429)
		require.Equal(t, http.StatusTooManyRequests, w429.Code)
		require.Contains(t, w429.Body.String(), gatewayQueueFullCode)
	})

	t.Run("10_concurrent_responses_fan_out_across_3_oauth_and_apikey_24_with_zero_429", func(t *testing.T) {
		oauth1 := makeFreshOAuth(101)
		oauth2 := makeFreshOAuth(102)
		oauth3 := makeFreshOAuth(103)
		accounts := []service.Account{oauth1, oauth2, oauth3, apiKey24}

		repo := &p1AccountRepo{p0MutableAccountRepo: &p0MutableAccountRepo{accounts: accounts}}
		gwCache := newP1StickyGatewayCache()
		holdCh := make(chan struct{})
		slotCache := newP1AtomicSlotCache(holdCh)
		// Simulate the real TOCTOU window: all 10 concurrent requests observe WaitingCount=0
		// during selection and race directly on atomic IncrementAccountWaitCount(oauth, 1).
		slotCache.staleWaitSnapshot.Store(true)

		cfg := &config.Config{}
		cfg.RunMode = config.RunModeSimple
		cfg.Default.RateMultiplier = 1
		cfg.Security.URLAllowlist.Enabled = false
		cfg.Security.URLAllowlist.AllowInsecureHTTP = true
		cfg.Gateway.Scheduling.LoadBatchEnabled = true
		cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
		cfg.Gateway.Scheduling.FallbackWaitTimeout = 5 * time.Second
		cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
		cont := service.DefaultOpenAISessionContinuityConfig()
		cont.Enabled = true
		cfg.Gateway.OpenAISessionContinuity = cont

		concurrencySvc := service.NewConcurrencyService(slotCache)
		upstream := newP1ScriptedUpstream(func(accountID int64, callNum int, _ *http.Request) (*http.Response, error) {
			if accountID == 24 {
				return p1OKResponsesJSON(fmt.Sprintf("resp_24_%d", callNum)), nil
			}
			return p1OKResponsesSSE(fmt.Sprintf("resp_%d_%d", accountID, callNum)), nil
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
			concurrencyHelper:   NewConcurrencyHelper(concurrencySvc, SSEPingFormatNone, 2*time.Second),
			maxAccountSwitches:  3,
		}

		apiKey := &service.APIKey{
			ID:      7501,
			GroupID: &groupID,
			User:    &service.User{ID: 8501, Status: service.StatusActive},
			Group:   &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
		}

		const concurrency = 10
		heavyBody := []byte(`{"model":"gpt-5.4","stream":false,"input":"` + strings.Repeat("h", 26000) + `"}`)
		startCh := make(chan struct{})
		codes := make([]int, concurrency)
		bodies := make([]string, concurrency)

		var wg sync.WaitGroup
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(heavyBody))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Set(string(middleware.ContextKeyAPIKey), apiKey)
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 20})
				h.Responses(c)
				codes[idx] = w.Code
				bodies[idx] = w.Body.String()
			}(i)
		}

		close(startCh)
		// Wait until all 10 requests have entered wait queues (3 across oauth1..3 + 7 on #24),
		// proving full TOCTOU spillover happened while every account was still full.
		require.Eventually(t, func() bool {
			return slotCache.totalWaiting() == concurrency
		}, 3*time.Second, 5*time.Millisecond, "all 10 requests must enter wait queues via spillover")

		slotCache.staleWaitSnapshot.Store(false)
		// Release the hold so all 10 queued waiters acquire real slots and finish.
		close(holdCh)
		wg.Wait()

		for i := 0; i < concurrency; i++ {
			require.Equal(t, http.StatusOK, codes[i], "req %d got unexpected status %d body=%s", i, codes[i], bodies[i])
		}
		require.Greater(t, slotCache.waitQueueFullHits.Load(), int64(0), "must exercise TOCTOU IncrementAccountWaitCount queue-full spillover")

		slotCache.mu.Lock()
		for _, oauthID := range []int64{101, 102, 103} {
			require.LessOrEqual(t, slotCache.maxObservedWaiting[oauthID], 1, "OAuth %d waiting count must never exceed 1", oauthID)
			require.Zero(t, slotCache.activeSlots[oauthID], "OAuth %d must have 0 leaked active slots", oauthID)
			require.Zero(t, slotCache.waitingCounts[oauthID], "OAuth %d must have 0 leaked waiting slots", oauthID)
			require.Equal(t, slotCache.totalAcquires[oauthID], slotCache.totalReleases[oauthID], "OAuth %d acquire/release mismatch", oauthID)
		}
		require.Zero(t, slotCache.activeSlots[24], "API-Key #24 must have 0 leaked active slots")
		require.Zero(t, slotCache.waitingCounts[24], "API-Key #24 must have 0 leaked waiting slots")
		require.Equal(t, slotCache.totalAcquires[24], slotCache.totalReleases[24], "API-Key #24 acquire/release mismatch")
		require.Zero(t, slotCache.userActive, "must have 0 leaked user slots")
		require.Equal(t, concurrency, slotCache.userAcquires)
		require.Equal(t, concurrency, slotCache.userReleases)
		slotCache.mu.Unlock()

		seq := upstream.callSequence()
		require.Len(t, seq, concurrency)
		counts := make(map[int64]int)
		for _, id := range seq {
			counts[id]++
		}
		require.Equal(t, 1, counts[101], "oauth 101 must serve exactly 1 queued request")
		require.Equal(t, 1, counts[102], "oauth 102 must serve exactly 1 queued request")
		require.Equal(t, 1, counts[103], "oauth 103 must serve exactly 1 queued request")
		require.Equal(t, 7, counts[24], "API-Key #24 must absorb remaining 7 spilled requests")

		require.Zero(t, repo.tempCalls.Load(), "spillover must not temp-unschedule any account")
		for _, acc := range accounts {
			require.False(t, gw.IsOpenAIAccountRuntimeBlocked(&acc), "spillover must not runtime-block account %d", acc.ID)
		}
	})

	t.Run("spillover_budget_exhausted_returns_bounded_429_with_zero_leaks", func(t *testing.T) {
		accounts := make([]service.Account, 0, 7)
		for i := int64(0); i < 7; i++ {
			accounts = append(accounts, makeFreshOAuth(201+i))
		}
		repo := &p1AccountRepo{p0MutableAccountRepo: &p0MutableAccountRepo{accounts: accounts}}
		holdCh := make(chan struct{})
		slotCache := newP1AtomicSlotCache(holdCh)
		slotCache.staleWaitSnapshot.Store(true)
		for i := int64(0); i < 7; i++ {
			slotCache.waitingCounts[201+i] = 1
		}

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
		billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
		t.Cleanup(billingCacheSvc.Stop)
		gw := service.NewOpenAIGatewayService(
			repo, nil, nil, nil, nil, nil, newP1StickyGatewayCache(), cfg, nil, concurrencySvc,
			service.NewBillingService(cfg, nil),
			service.NewRateLimitService(repo, nil, cfg, nil, nil),
			billingCacheSvc, nil, &service.DeferredService{},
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
			ID:      7502,
			GroupID: &groupID,
			User:    &service.User{ID: 8502, Status: service.StatusActive},
			Group:   &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
		}

		heavyBody := []byte(`{"model":"gpt-5.4","stream":false,"input":"` + strings.Repeat("b", 26000) + `"}`)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(heavyBody))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(string(middleware.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 4})

		h.Responses(c)

		require.Equal(t, http.StatusTooManyRequests, w.Code, "body=%s", w.Body.String())
		require.Contains(t, w.Body.String(), "rate_limit_error")
		require.Contains(t, w.Body.String(), gatewayQueueFullCode)
		require.Contains(t, w.Body.String(), "Too many pending requests, please retry later")
		require.Equal(t, int64(maxOpenAIWaitQueueFullAttempts+1), slotCache.waitQueueFullHits.Load(), "must terminate cleanly after bounded spillover attempts")
		require.Zero(t, slotCache.userActive, "must not leak user slot on 429")
	})
}
