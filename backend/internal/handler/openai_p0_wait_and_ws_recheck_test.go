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
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

type p0MutableAccountRepo struct {
	service.AccountRepository
	mu           sync.Mutex
	accounts     []service.Account
	getByIDCalls atomic.Int64
	tempCalls    atomic.Int64
}

func (r *p0MutableAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	r.getByIDCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			cp := r.accounts[i]
			if cp.Extra != nil {
				extraCopy := make(map[string]any, len(cp.Extra))
				for k, v := range cp.Extra {
					extraCopy[k] = v
				}
				cp.Extra = extraCopy
			}
			return &cp, nil
		}
	}
	return nil, service.ErrAccountNotFound
}

func (r *p0MutableAccountRepo) ListSchedulableByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]service.Account, 0, len(r.accounts))
	for i := range r.accounts {
		if r.accounts[i].Platform == platform {
			cp := r.accounts[i]
			if cp.Extra != nil {
				extraCopy := make(map[string]any, len(cp.Extra))
				for k, v := range cp.Extra {
					extraCopy[k] = v
				}
				cp.Extra = extraCopy
			}
			out = append(out, cp)
		}
	}
	return out, nil
}

func (r *p0MutableAccountRepo) ListSchedulableByGroupIDAndPlatform(ctx context.Context, _ int64, platform string) ([]service.Account, error) {
	return r.ListSchedulableByPlatform(ctx, platform)
}

func (r *p0MutableAccountRepo) ListSchedulableUngroupedByPlatform(ctx context.Context, platform string) ([]service.Account, error) {
	return r.ListSchedulableByPlatform(ctx, platform)
}

func (r *p0MutableAccountRepo) SetTempUnschedulable(_ context.Context, id int64, until time.Time, reason string) error {
	r.tempCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			u := until
			r.accounts[i].TempUnschedulableUntil = &u
			r.accounts[i].TempUnschedulableReason = reason
		}
	}
	return nil
}

func (r *p0MutableAccountRepo) SetRateLimited(context.Context, int64, time.Time) error { return nil }
func (r *p0MutableAccountRepo) SetError(context.Context, int64, string) error          { return nil }
func (r *p0MutableAccountRepo) ClearRateLimit(context.Context, int64) error            { return nil }
func (r *p0MutableAccountRepo) SetOverloaded(context.Context, int64, time.Time) error  { return nil }
func (r *p0MutableAccountRepo) UpdateExtra(context.Context, int64, map[string]any) error {
	return nil
}

func (r *p0MutableAccountRepo) mutate(id int64, fn func(a *service.Account)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			fn(&r.accounts[i])
		}
	}
}

type p0CountingSlotCache struct {
	concurrencyCacheMock
	mu              sync.Mutex
	accountAcquires map[int64]int
	accountReleases map[int64]int
	userAcquires    atomic.Int64
	userReleases    atomic.Int64
}

func newP0CountingSlotCache() *p0CountingSlotCache {
	return &p0CountingSlotCache{
		accountAcquires: make(map[int64]int),
		accountReleases: make(map[int64]int),
	}
}

func (c *p0CountingSlotCache) AcquireUserSlot(ctx context.Context, userID int64, maxConcurrency int, requestID string) (bool, error) {
	acquired, err := c.concurrencyCacheMock.AcquireUserSlot(ctx, userID, maxConcurrency, requestID)
	if err == nil && acquired {
		c.userAcquires.Add(1)
	}
	return acquired, err
}

func (c *p0CountingSlotCache) ReleaseUserSlot(ctx context.Context, userID int64, requestID string) error {
	c.userReleases.Add(1)
	return c.concurrencyCacheMock.ReleaseUserSlot(ctx, userID, requestID)
}

func (c *p0CountingSlotCache) AcquireAccountSlot(ctx context.Context, accountID int64, maxConcurrency int, requestID string) (bool, error) {
	acquired, err := c.concurrencyCacheMock.AcquireAccountSlot(ctx, accountID, maxConcurrency, requestID)
	if err == nil && acquired {
		c.mu.Lock()
		c.accountAcquires[accountID]++
		c.mu.Unlock()
	}
	return acquired, err
}

func (c *p0CountingSlotCache) ReleaseAccountSlot(ctx context.Context, accountID int64, requestID string) error {
	c.mu.Lock()
	c.accountReleases[accountID]++
	c.mu.Unlock()
	return c.concurrencyCacheMock.ReleaseAccountSlot(ctx, accountID, requestID)
}

func (c *p0CountingSlotCache) accountCounts(accountID int64) (acquires, releases int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.accountAcquires[accountID], c.accountReleases[accountID]
}

type p0CaptureUpstream struct {
	mu         sync.Mutex
	accountIDs []int64
}

func (u *p0CaptureUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.accountIDs = append(u.accountIDs, accountID)
	u.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"id":"resp_p0_ok","object":"response","status":"completed","model":"gpt-5.4","output":[],"usage":{"input_tokens":5,"output_tokens":3}}`,
		)),
	}, nil
}

func (u *p0CaptureUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func (u *p0CaptureUpstream) calledAccountIDs() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...)
}

func TestAcquireResponsesAccountSlot_WaitPlanWakeupRecheck(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(601)

	makeHandler := func(repo *p0MutableAccountRepo, cache *p0CountingSlotCache) *OpenAIGatewayHandler {
		cfg := &config.Config{}
		gw := service.NewOpenAIGatewayService(
			repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil,
			service.NewBillingService(cfg, nil),
			service.NewRateLimitService(repo, nil, cfg, nil, nil),
			nil, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
		)
		return &OpenAIGatewayHandler{
			gatewayService:    gw,
			concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, time.Second),
		}
	}

	t.Run("schedulable=false during wait releases slot and requests reselection", func(t *testing.T) {
		acc := service.Account{
			ID:          61001,
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 1,
		}
		repo := &p0MutableAccountRepo{accounts: []service.Account{acc}}
		cache := newP0CountingSlotCache()
		var attempts atomic.Int32
		cache.acquireAccountSlotFn = func(_ context.Context, _ int64, _ int, _ string) (bool, error) {
			n := attempts.Add(1)
			if n == 1 {
				// First fast-path TryAcquire fails -> forces WaitPlan queue entry.
				return false, nil
			}
			// Simulate account becoming unschedulable while queued before wakeup succeeds.
			repo.mutate(acc.ID, func(a *service.Account) {
				a.Schedulable = false
			})
			return true, nil
		}

		h := makeHandler(repo, cache)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		streamStarted := false

		selection := &service.AccountSelectionResult{
			Account:  &acc,
			Acquired: false,
			WaitPlan: &service.AccountWaitPlan{
				AccountID:      acc.ID,
				MaxConcurrency: 1,
				Timeout:        2 * time.Second,
				MaxWaiting:     2,
			},
		}

		release, status := h.acquireResponsesAccountSlot(c, &groupID, "", selection, false, &streamStarted, zap.NewNop())
		require.Equal(t, openAISlotAcquireAccountIneligible, status)
		require.Nil(t, release)
		require.Zero(t, w.Body.Len(), "ineligible wait wakeup must not write HTTP response so caller can reselect")
		acquires, releases := cache.accountCounts(acc.ID)
		require.Equal(t, 1, acquires)
		require.Equal(t, 1, releases, "acquired slot must be released immediately on ineligible wakeup (zero leak)")
	})

	t.Run("5h crossing 65% during wait releases slot and requests reselection", func(t *testing.T) {
		acc := service.Account{
			ID:          61002,
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 1,
			Extra: map[string]any{
				"auto_pause_5h_threshold": 0.65,
				"codex_5h_used_percent":   40.0,
			},
		}
		repo := &p0MutableAccountRepo{accounts: []service.Account{acc}}
		cache := newP0CountingSlotCache()
		var attempts atomic.Int32
		cache.acquireAccountSlotFn = func(_ context.Context, _ int64, _ int, _ string) (bool, error) {
			if attempts.Add(1) == 1 {
				return false, nil
			}
			repo.mutate(acc.ID, func(a *service.Account) {
				a.Extra["codex_usage_updated_at"] = time.Now().UTC().Format(time.RFC3339)
				a.Extra["codex_5h_used_percent"] = 66.0
				a.Extra["codex_5h_reset_at"] = time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
			})
			return true, nil
		}

		h := makeHandler(repo, cache)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		streamStarted := false

		selection := &service.AccountSelectionResult{
			Account:  &acc,
			Acquired: false,
			WaitPlan: &service.AccountWaitPlan{
				AccountID:      acc.ID,
				MaxConcurrency: 1,
				Timeout:        2 * time.Second,
				MaxWaiting:     2,
			},
		}

		release, status := h.acquireResponsesAccountSlot(c, &groupID, "", selection, false, &streamStarted, zap.NewNop())
		require.Equal(t, openAISlotAcquireAccountIneligible, status)
		require.Nil(t, release)
		acquires, releases := cache.accountCounts(acc.ID)
		require.Equal(t, 1, acquires)
		require.Equal(t, 1, releases, "slot must be released with zero leak")
	})

	t.Run("non-waiting fast acquire does not issue redundant DB GetByID", func(t *testing.T) {
		acc := service.Account{
			ID:          61003,
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 2,
		}
		repo := &p0MutableAccountRepo{accounts: []service.Account{acc}}
		cache := newP0CountingSlotCache()
		cache.acquireAccountSlotFn = func(_ context.Context, _ int64, _ int, _ string) (bool, error) {
			return true, nil
		}

		h := makeHandler(repo, cache)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		streamStarted := false

		selection := &service.AccountSelectionResult{
			Account:  &acc,
			Acquired: false,
			WaitPlan: &service.AccountWaitPlan{AccountID: acc.ID, MaxConcurrency: 2, Timeout: time.Second, MaxWaiting: 2},
		}
		release, status := h.acquireResponsesAccountSlot(c, &groupID, "", selection, false, &streamStarted, zap.NewNop())
		require.Equal(t, openAISlotAcquireOK, status)
		require.NotNil(t, release)
		require.Zero(t, repo.getByIDCalls.Load(), "fast non-waiting acquire must not trigger redundant DB recheck")
		release()
	})
}

func TestOpenAIResponses_WaitPlanWakeupIneligibleReselectsHealthyAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)

	groupID := int64(602)
	acc1 := service.Account{
		ID:          62001,
		Name:        "busy-then-over-quota",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Priority:    1,
		Credentials: map[string]any{"api_key": "sk-busy-1"},
		Extra: map[string]any{
			"auto_pause_5h_threshold": 0.65,
			"codex_5h_used_percent":   30.0,
		},
	}
	acc2 := service.Account{
		ID:          62002,
		Name:        "healthy-backup",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 2,
		Priority:    5,
		Credentials: map[string]any{"api_key": "sk-healthy-2"},
	}

	repo := &p0MutableAccountRepo{accounts: []service.Account{acc1, acc2}}
	cache := newP0CountingSlotCache()
	var acc1AcquireCalls atomic.Int32
	cache.acquireUserSlotFn = func(context.Context, int64, int, string) (bool, error) {
		return true, nil
	}
	cache.acquireAccountSlotFn = func(_ context.Context, accountID int64, _ int, _ string) (bool, error) {
		if accountID == acc1.ID {
			n := acc1AcquireCalls.Add(1)
			// 1st call: scheduler tryAcquireAccountSlot fails -> returns WaitPlan for acc1.
			// 2nd call: handler TryAcquireAccountSlot fast-path fails -> enters WaitPlan wait.
			if n <= 2 {
				return false, nil
			}
			// 3rd call: inside AcquireAccountSlotWithWaitTimeout -> acc1 crossed 65% during wait!
			repo.mutate(acc1.ID, func(a *service.Account) {
				a.Extra["codex_usage_updated_at"] = time.Now().UTC().Format(time.RFC3339)
				a.Extra["codex_5h_used_percent"] = 66.0
				a.Extra["codex_5h_reset_at"] = time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
			})
			return true, nil
		}
		return true, nil
	}

	cfg := &config.Config{}
	cfg.RunMode = config.RunModeSimple
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.Scheduling.LoadBatchEnabled = false
	cfg.Gateway.Scheduling.FallbackWaitTimeout = 2 * time.Second
	cfg.Gateway.Scheduling.FallbackMaxWaiting = 5

	concurrencySvc := service.NewConcurrencyService(cache)
	upstream := &p0CaptureUpstream{}
	billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCacheSvc.Stop)
	gw := service.NewOpenAIGatewayService(
		repo, nil, nil, nil, nil, nil, nil, cfg, nil, concurrencySvc,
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
		ID:      2602,
		GroupID: &groupID,
		User:    &service.User{ID: 1602, Status: service.StatusActive},
		Group:   &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	body := []byte(`{"model":"gpt-5.4","stream":false,"input":"hello"}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 2})

	h.Responses(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.Equal(t, []int64{acc2.ID}, upstream.calledAccountIDs(),
		"acc1 must never be forwarded after crossing 65%% during wait; request must seamlessly reselect acc2")

	acc1Acq, acc1Rel := cache.accountCounts(acc1.ID)
	require.Equal(t, 1, acc1Acq)
	require.Equal(t, 1, acc1Rel, "acc1 slot must be released with zero leak")

	acc2Acq, acc2Rel := cache.accountCounts(acc2.ID)
	require.Equal(t, 1, acc2Acq)
	require.Equal(t, 1, acc2Rel, "acc2 slot must be released after request completes")
}

func TestRecordOpenAIWaitRecheckReject_Bounded(t *testing.T) {
	failed := make(map[int64]struct{})
	count := 0
	for i := int64(1); i < int64(maxOpenAIWaitRecheckAttempts); i++ {
		require.True(t, recordOpenAIWaitRecheckReject(failed, i, &count))
		require.Contains(t, failed, i)
	}
	require.False(t, recordOpenAIWaitRecheckReject(failed, int64(maxOpenAIWaitRecheckAttempts), &count))
	require.Equal(t, maxOpenAIWaitRecheckAttempts, count)
}

func TestOpenAIResponsesWebSocket_BeforeTurnRechecksAccountEligibility(t *testing.T) {
	runCase := func(t *testing.T, useHTTPBridge bool, mutateBeforeTurn2 func(repo *p0MutableAccountRepo, accountID int64)) {
		t.Helper()
		gin.SetMode(gin.TestMode)

		var upstreamMessages atomic.Int32
		upstreamWS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := coderws.Accept(w, r, &coderws.AcceptOptions{CompressionMode: coderws.CompressionContextTakeover})
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			for {
				_, _, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				turn := upstreamMessages.Add(1)
				completed := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_ws_p0_%d","model":"gpt-5.1","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`, turn)
				if err := conn.Write(r.Context(), coderws.MessageText, []byte(completed)); err != nil {
					return
				}
			}
		}))
		t.Cleanup(upstreamWS.Close)

		var httpBridgeUpstream *p0BridgeSSEUpstream
		if useHTTPBridge {
			httpBridgeUpstream = &p0BridgeSSEUpstream{upstreamMessages: &upstreamMessages}
		}

		groupID := int64(6301)
		accountID := int64(63951)
		acc := service.Account{
			ID:          accountID,
			Name:        "openai-ws-p0-recheck",
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeAPIKey,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 5,
			Priority:    1,
			Credentials: map[string]any{
				"api_key":  "sk-ws-p0",
				"base_url": upstreamWS.URL,
			},
			Extra: map[string]any{
				"openai_apikey_responses_websockets_v2_enabled": true,
				"openai_apikey_responses_websockets_v2_mode":    service.OpenAIWSIngressModeCtxPool,
				"auto_pause_5h_threshold":                       0.65,
				"codex_5h_used_percent":                         20.0,
			},
		}

		cfg := &config.Config{}
		cfg.RunMode = config.RunModeSimple
		cfg.Default.RateMultiplier = 1
		cfg.Security.URLAllowlist.Enabled = false
		cfg.Security.URLAllowlist.AllowInsecureHTTP = true
		cfg.Gateway.OpenAIWS.Enabled = true
		cfg.Gateway.OpenAIWS.APIKeyEnabled = true
		cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
		cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
		cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
		cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
		cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3
		if useHTTPBridge {
			cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = true
			cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1
		}

		repo := &p0MutableAccountRepo{accounts: []service.Account{acc}}
		rateLimitSvc := service.NewRateLimitService(repo, nil, cfg, nil, nil)
		billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
		t.Cleanup(billingCacheSvc.Stop)

		cache := newP0CountingSlotCache()
		cache.acquireUserSlotFn = func(context.Context, int64, int, string) (bool, error) { return true, nil }
		cache.acquireAccountSlotFn = func(context.Context, int64, int, string) (bool, error) { return true, nil }
		concurrencySvc := service.NewConcurrencyService(cache)

		var httpUp service.HTTPUpstream
		if httpBridgeUpstream != nil {
			httpUp = httpBridgeUpstream
		}
		gatewaySvc := service.NewOpenAIGatewayService(
			repo, nil, nil, nil, nil, nil, nil, cfg, nil, concurrencySvc,
			service.NewBillingService(cfg, nil), rateLimitSvc, billingCacheSvc, httpUp,
			&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
		)

		h := &OpenAIGatewayHandler{
			gatewayService:      gatewaySvc,
			billingCacheService: billingCacheSvc,
			apiKeyService:       &service.APIKeyService{},
			concurrencyHelper:   NewConcurrencyHelper(concurrencySvc, SSEPingFormatNone, time.Second),
			maxAccountSwitches:  1,
		}

		apiKey := &service.APIKey{
			ID:      6951,
			GroupID: &groupID,
			User:    &service.User{ID: 6851, Status: service.StatusActive},
			Group:   &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
		}
		router := gin.New()
		router.Use(func(c *gin.Context) {
			c.Set(string(middleware.ContextKeyAPIKey), apiKey)
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 2})
			c.Next()
		})
		router.GET("/openai/v1/responses", h.ResponsesWebSocket)
		server := httptest.NewServer(router)
		t.Cleanup(server.Close)

		wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/openai/v1/responses"
		conn := dialOpenAIWSUserSlotTestClient(t, wsURL)

		// Turn 1 succeeds normally.
		writeOpenAIWSUserSlotTestMessage(t, conn, `{"type":"response.create","model":"gpt-5.1","input":[{"role":"user","content":"turn-1"}]}`)
		event, err := readOpenAIWSUserSlotTestEvent(conn)
		require.NoError(t, err)
		require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
		require.Equal(t, int32(1), upstreamMessages.Load())

		// Mutate account in DB before Turn 2.
		mutateBeforeTurn2(repo, accountID)

		// Turn 2 must be rejected in BeforeTurn, never reach upstream, and release all slots!
		writeOpenAIWSUserSlotTestMessage(t, conn, `{"type":"response.create","model":"gpt-5.1","previous_response_id":"resp_ws_p0_1","input":[{"role":"user","content":"turn-2"}]}`)
		_, err = readOpenAIWSUserSlotTestEvent(conn)
		require.Equal(t, coderws.StatusTryAgainLater, coderws.CloseStatus(err), "expected TryAgainLater close on ineligible account, got %v", err)
		require.Equal(t, int32(1), upstreamMessages.Load(), "turn 2 must NOT reach upstream once account is ineligible")

		require.Eventually(t, func() bool {
			accAcq, accRel := cache.accountCounts(accountID)
			return accAcq == accRel && cache.userAcquires.Load() == cache.userReleases.Load()
		}, 2*time.Second, 10*time.Millisecond, "all user and account slots must be released with zero leak")
		accAcq, accRel := cache.accountCounts(accountID)
		require.GreaterOrEqual(t, accAcq, 2, "turn 1 and turn 2 should both have acquired an account slot before turn 2 rejected")
		require.Equal(t, accAcq, accRel, "account slot leak detected")
		require.Equal(t, cache.userAcquires.Load(), cache.userReleases.Load(), "user slot leak detected")
	}

	t.Run("native WS rejects turn 2 when schedulable becomes false", func(t *testing.T) {
		runCase(t, false, func(repo *p0MutableAccountRepo, accountID int64) {
			repo.mutate(accountID, func(a *service.Account) {
				a.Schedulable = false
			})
		})
	})

	t.Run("native WS rejects turn 2 when 5h quota reaches 65%", func(t *testing.T) {
		runCase(t, false, func(repo *p0MutableAccountRepo, accountID int64) {
			repo.mutate(accountID, func(a *service.Account) {
				a.Extra["codex_usage_updated_at"] = time.Now().UTC().Format(time.RFC3339)
				a.Extra["codex_5h_used_percent"] = 66.0
				a.Extra["codex_5h_reset_at"] = time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
			})
		})
	})

	t.Run("http_bridge WS rejects turn 2 when 5h quota reaches 65%", func(t *testing.T) {
		runCase(t, true, func(repo *p0MutableAccountRepo, accountID int64) {
			repo.mutate(accountID, func(a *service.Account) {
				a.Extra["codex_usage_updated_at"] = time.Now().UTC().Format(time.RFC3339)
				a.Extra["codex_5h_used_percent"] = 66.0
				a.Extra["codex_5h_reset_at"] = time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
			})
		})
	})
}

type p0BridgeSSEUpstream struct {
	upstreamMessages *atomic.Int32
}

func (u *p0BridgeSSEUpstream) Do(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	turn := u.upstreamMessages.Add(1)
	sse := fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ws_p0_%d\",\"model\":\"gpt-5.1\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: [DONE]\n\n", turn)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}, nil
}

func (u *p0BridgeSSEUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func TestOpenAIResponsesWebSocket_BeforeTurnTurn1ZeroRedundantDBAnd1013NoHealthPenalty(t *testing.T) {
	// Direct unit check: 1013 account-ineligible close must never penalize account health.
	ineligibleErr := newOpenAIWSTurnAccountIneligibleError("quota_auto_pause_5h")
	require.False(t, shouldReportOpenAIWSProxyAccountFailure(ineligibleErr))
	var closeErr *service.OpenAIWSClientCloseError
	require.ErrorAs(t, ineligibleErr, &closeErr)
	require.Equal(t, coderws.StatusTryAgainLater, closeErr.StatusCode())

	gin.SetMode(gin.TestMode)

	var upstreamMessages atomic.Int32
	upstreamWS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, &coderws.AcceptOptions{CompressionMode: coderws.CompressionContextTakeover})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			_, _, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			turn := upstreamMessages.Add(1)
			completed := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_ws_l2_%d","model":"gpt-5.1","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`, turn)
			if err := conn.Write(r.Context(), coderws.MessageText, []byte(completed)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(upstreamWS.Close)

	groupID := int64(6401)
	accountID := int64(64951)
	acc := service.Account{
		ID:          accountID,
		Name:        "openai-ws-l2-turn1",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 5,
		Priority:    1,
		Credentials: map[string]any{
			"api_key":  "sk-ws-l2",
			"base_url": upstreamWS.URL,
		},
		Extra: map[string]any{
			"openai_apikey_responses_websockets_v2_enabled": true,
			"openai_apikey_responses_websockets_v2_mode":    service.OpenAIWSIngressModeCtxPool,
			"auto_pause_5h_threshold":                       0.65,
			"codex_5h_used_percent":                         20.0,
		},
	}

	cfg := &config.Config{}
	cfg.RunMode = config.RunModeSimple
	cfg.Default.RateMultiplier = 1
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3

	repo := &p0MutableAccountRepo{accounts: []service.Account{acc}}
	rateLimitSvc := service.NewRateLimitService(repo, nil, cfg, nil, nil)
	billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCacheSvc.Stop)

	cache := newP0CountingSlotCache()
	cache.acquireUserSlotFn = func(context.Context, int64, int, string) (bool, error) { return true, nil }
	cache.acquireAccountSlotFn = func(context.Context, int64, int, string) (bool, error) { return true, nil }
	concurrencySvc := service.NewConcurrencyService(cache)

	gatewaySvc := service.NewOpenAIGatewayService(
		repo, nil, nil, nil, nil, nil, nil, cfg, nil, concurrencySvc,
		service.NewBillingService(cfg, nil), rateLimitSvc, billingCacheSvc, nil,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
	)

	h := &OpenAIGatewayHandler{
		gatewayService:      gatewaySvc,
		billingCacheService: billingCacheSvc,
		apiKeyService:       &service.APIKeyService{},
		concurrencyHelper:   NewConcurrencyHelper(concurrencySvc, SSEPingFormatNone, time.Second),
		maxAccountSwitches:  1,
	}

	apiKey := &service.APIKey{
		ID:      6961,
		GroupID: &groupID,
		User:    &service.User{ID: 6861, Status: service.StatusActive},
		Group:   &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 2})
		c.Next()
	})
	router.GET("/openai/v1/responses", h.ResponsesWebSocket)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/openai/v1/responses"
	conn := dialOpenAIWSUserSlotTestClient(t, wsURL)

	// Turn 1: must NOT issue a redundant GetByID inside BeforeTurn(turn=1).
	writeOpenAIWSUserSlotTestMessage(t, conn, `{"type":"response.create","model":"gpt-5.1","input":[{"role":"user","content":"turn-1"}]}`)
	event, err := readOpenAIWSUserSlotTestEvent(conn)
	require.NoError(t, err)
	require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
	getByIDAfterTurn1 := repo.getByIDCalls.Load()
	require.Zero(t, getByIDAfterTurn1, "turn 1 must NOT perform redundant DB GetByID in BeforeTurn")

	// Turn 2: DB marks quota exceeded; BeforeTurn(turn=2) MUST issue GetByID and close 1013.
	repo.mutate(accountID, func(a *service.Account) {
		a.Extra["codex_usage_updated_at"] = time.Now().UTC().Format(time.RFC3339)
		a.Extra["codex_5h_used_percent"] = 66.0
		a.Extra["codex_5h_reset_at"] = time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
	})
	writeOpenAIWSUserSlotTestMessage(t, conn, `{"type":"response.create","model":"gpt-5.1","previous_response_id":"resp_ws_l2_1","input":[{"role":"user","content":"turn-2"}]}`)
	_, err = readOpenAIWSUserSlotTestEvent(conn)
	require.Equal(t, coderws.StatusTryAgainLater, coderws.CloseStatus(err))
	require.GreaterOrEqual(t, repo.getByIDCalls.Load(), int64(1), "turn 2 must recheck DB via GetByID")
	require.Equal(t, int32(1), upstreamMessages.Load())
}

func TestOpenAIResponsesWebSocket_BeforeTurnRefreshesCurrentAccountForHTTPBridgeAndAfterTurn(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var upstreamMessages atomic.Int32
	bridgeUpstream := &p0BridgeCodexHeaderUpstream{
		upstreamMessages: &upstreamMessages,
		turn2Headers: http.Header{
			"Content-Type":                         []string{"text/event-stream"},
			"x-codex-secondary-used-percent":       []string{"66"},
			"x-codex-secondary-window-minutes":     []string{"300"},
			"x-codex-secondary-reset-after-seconds": []string{"7200"},
			"x-codex-primary-used-percent":         []string{"40"},
			"x-codex-primary-window-minutes":       []string{"10080"},
			"x-codex-primary-reset-after-seconds":  []string{"432000"},
		},
	}

	groupID := int64(6402)
	accountID := int64(64952)
	acc := service.Account{
		ID:          accountID,
		Name:        "openai-ws-h2-refresh",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 5,
		Priority:    1,
		Credentials: map[string]any{
			"access_token":       "tok-ws-h2",
			"chatgpt_account_id": "acct-ws-h2",
		},
		Extra: map[string]any{
			"openai_oauth_responses_websockets_v2_enabled": true,
			"openai_oauth_responses_websockets_v2_mode":    service.OpenAIWSIngressModeHTTPBridge,
			"auto_pause_5h_threshold":                      0.65,
			"codex_5h_used_percent":                        20.0,
		},
	}

	cfg := &config.Config{}
	cfg.RunMode = config.RunModeSimple
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = true
	cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1

	repo := &p0MutableAccountRepo{accounts: []service.Account{acc}}
	rateLimitSvc := service.NewRateLimitService(repo, nil, cfg, nil, nil)
	billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCacheSvc.Stop)

	cache := newP0CountingSlotCache()
	cache.acquireUserSlotFn = func(context.Context, int64, int, string) (bool, error) { return true, nil }
	cache.acquireAccountSlotFn = func(context.Context, int64, int, string) (bool, error) { return true, nil }
	concurrencySvc := service.NewConcurrencyService(cache)

	gatewaySvc := service.NewOpenAIGatewayService(
		repo, nil, nil, nil, nil, nil, nil, cfg, nil, concurrencySvc,
		service.NewBillingService(cfg, nil), rateLimitSvc, billingCacheSvc, bridgeUpstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
	)
	rateLimitSvc.SetAccountRuntimeBlocker(gatewaySvc)

	h := &OpenAIGatewayHandler{
		gatewayService:      gatewaySvc,
		billingCacheService: billingCacheSvc,
		apiKeyService:       &service.APIKeyService{},
		concurrencyHelper:   NewConcurrencyHelper(concurrencySvc, SSEPingFormatNone, time.Second),
		maxAccountSwitches:  1,
	}

	apiKey := &service.APIKey{
		ID:      6962,
		GroupID: &groupID,
		User:    &service.User{ID: 6862, Status: service.StatusActive},
		Group:   &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 2})
		c.Next()
	})
	router.GET("/openai/v1/responses", h.ResponsesWebSocket)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/openai/v1/responses"
	conn := dialOpenAIWSUserSlotTestClient(t, wsURL)

	// Turn 1 succeeds on initial account (threshold 0.65).
	writeOpenAIWSUserSlotTestMessage(t, conn, `{"type":"response.create","model":"gpt-5.1","input":[{"role":"user","content":"turn-1"}]}`)
	event, err := readOpenAIWSUserSlotTestEvent(conn)
	require.NoError(t, err)
	require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())

	// Admin raises threshold in DB from 0.65 to 0.90 before Turn 2.
	repo.mutate(accountID, func(a *service.Account) {
		a.Extra["auto_pause_5h_threshold"] = 0.90
	})

	// Turn 2 returns 5h=66% headers: because BeforeTurn refreshed currentAccount to 0.90
	// and passed it to http_bridge & AfterTurn, the account must NOT be runtime-blocked or locked!
	writeOpenAIWSUserSlotTestMessage(t, conn, `{"type":"response.create","model":"gpt-5.1","previous_response_id":"resp_ws_h2_1","input":[{"role":"user","content":"turn-2"}]}`)
	event, err = readOpenAIWSUserSlotTestEvent(conn)
	require.NoError(t, err)
	require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
	require.Equal(t, int32(2), upstreamMessages.Load())
	require.False(t, gatewaySvc.IsOpenAIAccountRuntimeBlocked(&acc),
		"http_bridge & AfterTurn must use BeforeTurn's refreshed account (threshold=0.90) and not mis-lock at 66%")
	require.Zero(t, repo.tempCalls.Load())
}

type p0BridgeCodexHeaderUpstream struct {
	upstreamMessages *atomic.Int32
	turn2Headers     http.Header
}

func (u *p0BridgeCodexHeaderUpstream) Do(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	turn := u.upstreamMessages.Add(1)
	hdr := http.Header{"Content-Type": []string{"text/event-stream"}}
	if turn >= 2 && u.turn2Headers != nil {
		hdr = u.turn2Headers.Clone()
	}
	sse := fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ws_h2_%d\",\"model\":\"gpt-5.1\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: [DONE]\n\n", turn)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     hdr,
		Body:       io.NopCloser(strings.NewReader(sse)),
	}, nil
}

func (u *p0BridgeCodexHeaderUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func TestGrokVoice_WaitRecheckExhaustedReturns503(t *testing.T) {
	gin.SetMode(gin.TestMode)

	groupID := int64(6501)
	accounts := make([]service.Account, 0, 4)
	for i := 0; i < 4; i++ {
		accounts = append(accounts, service.Account{
			ID:          int64(65101 + i),
			Name:        fmt.Sprintf("grok-voice-%d", i+1),
			Platform:    service.PlatformGrok,
			Type:        service.AccountTypeAPIKey,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 1,
			Priority:    i + 1,
			Credentials: map[string]any{"api_key": fmt.Sprintf("xai-voice-%d", i+1)},
		})
	}

	repo := &p0MutableAccountRepo{accounts: accounts}
	cache := newP0CountingSlotCache()
	var attemptsByAcc sync.Map
	cache.acquireAccountSlotFn = func(_ context.Context, accountID int64, _ int, _ string) (bool, error) {
		val, _ := attemptsByAcc.LoadOrStore(accountID, &atomic.Int32{})
		n := val.(*atomic.Int32).Add(1)
		// 1st call: scheduler tryAcquireAccountSlot fails -> returns WaitPlan.
		// 2nd call: handler TryAcquireAccountSlot fast-path fails -> enters WaitPlan wait.
		if n <= 2 {
			return false, nil
		}
		// 3rd call: inside wait wakeup -> account became unschedulable in DB!
		repo.mutate(accountID, func(a *service.Account) {
			a.Schedulable = false
		})
		return true, nil
	}

	cfg := &config.Config{}
	cfg.RunMode = config.RunModeSimple
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.Scheduling.LoadBatchEnabled = false
	cfg.Gateway.Scheduling.FallbackWaitTimeout = 2 * time.Second
	cfg.Gateway.Scheduling.FallbackMaxWaiting = 5

	concurrencySvc := service.NewConcurrencyService(cache)
	billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCacheSvc.Stop)
	gw := service.NewOpenAIGatewayService(
		repo, nil, nil, nil, nil, nil, nil, cfg, nil, concurrencySvc,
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
		ID:      6971,
		GroupID: &groupID,
		User:    &service.User{ID: 6871, Status: service.StatusActive},
		Group:   &service.Group{ID: groupID, Platform: service.PlatformGrok, Status: service.StatusActive},
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	body := []byte(`{"input":"hello voice","voice":"alloy"}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/tts", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 2})

	h.GrokVoice(c, "tts")

	require.Equal(t, http.StatusServiceUnavailable, w.Code,
		"GrokVoice loop exhaustion with last==nil must return 503 instead of empty 200 OK; body=%s", w.Body.String())
	require.Contains(t, w.Body.String(), "No available Grok accounts")
}
