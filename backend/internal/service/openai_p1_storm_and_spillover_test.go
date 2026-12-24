package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func p1TestOAuthAccountWith7d(id int64, priority int, used5hPercent, used7dPercent float64, now time.Time) Account {
	extra := map[string]any{
		"codex_5h_used_percent":  used5hPercent,
		"codex_5h_reset_at":      now.Add(2 * time.Hour).UTC().Format(time.RFC3339),
		"codex_usage_updated_at": now.Add(-5 * time.Minute).UTC().Format(time.RFC3339),
	}
	if used7dPercent > 0 {
		extra["codex_7d_used_percent"] = used7dPercent
		extra["codex_7d_reset_at"] = now.Add(48 * time.Hour).UTC().Format(time.RFC3339)
	}
	return Account{
		ID:          id,
		Name:        fmt.Sprintf("p1-oauth-%d", id),
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    priority,
		Concurrency: 1,
		Extra:       extra,
	}
}

func p1TestAPIKeyAccount(id int64, priority int) Account {
	return Account{
		ID:          id,
		Name:        fmt.Sprintf("p1-apikey-%d", id),
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    priority,
		Concurrency: 2,
	}
}

func TestResolveOpenAIFallbackWaitCap_Matrix(t *testing.T) {
	now := time.Now()
	freshOAuth := p1TestOAuthAccountWith7d(46, 1, 10, 20, now)
	draining5hOAuth := p1TestOAuthAccountWith7d(47, 1, 45, 20, now)
	draining7dOAuth := p1TestOAuthAccountWith7d(48, 1, 10, 72, now)
	apiKey := p1TestAPIKeyAccount(24, 1)

	heavy := OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "input_bytes"}
	light := OpenAIWorkloadProfile{Class: OpenAIWorkloadLight, Reason: "light"}

	enabledCfg := DefaultOpenAISessionContinuityConfig()
	enabledCfg.Enabled = true

	disabledCfg := DefaultOpenAISessionContinuityConfig()
	disabledCfg.Enabled = false

	unlimitedCfg := enabledCfg
	unlimitedCfg.OAuthHeavyColdStartFallbackMaxWaiting = -1

	zeroDefaultCfg := enabledCfg
	zeroDefaultCfg.OAuthHeavyColdStartFallbackMaxWaiting = 0

	customCapCfg := enabledCfg
	customCapCfg.OAuthHeavyColdStartFallbackMaxWaiting = 2

	cases := []struct {
		name         string
		cfg          config.GatewayOpenAISessionContinuityConfig
		acc          *Account
		workload     OpenAIWorkloadProfile
		stickyID     int64
		baseMax      int
		wantMax      int
		wantGuarded  bool
	}{
		{
			name:        "disabled continuity preserves baseMaxWaiting verbatim",
			cfg:         disabledCfg,
			acc:         &draining5hOAuth,
			workload:    heavy,
			stickyID:    0,
			baseMax:     100,
			wantMax:     100,
			wantGuarded: false,
		},
		{
			name:        "negative cap disables guard and preserves baseMaxWaiting",
			cfg:         unlimitedCfg,
			acc:         &draining5hOAuth,
			workload:    heavy,
			stickyID:    0,
			baseMax:     100,
			wantMax:     100,
			wantGuarded: false,
		},
		{
			name:        "api-key account is never capped",
			cfg:         enabledCfg,
			acc:         &apiKey,
			workload:    heavy,
			stickyID:    0,
			baseMax:     100,
			wantMax:     100,
			wantGuarded: false,
		},
		{
			name:        "fresh OAuth heavy cold-start capped to 1",
			cfg:         enabledCfg,
			acc:         &freshOAuth,
			workload:    heavy,
			stickyID:    0,
			baseMax:     100,
			wantMax:     1,
			wantGuarded: true,
		},
		{
			name:        "fresh OAuth heavy cold-start from different sticky capped to 1",
			cfg:         enabledCfg,
			acc:         &freshOAuth,
			workload:    heavy,
			stickyID:    24,
			baseMax:     100,
			wantMax:     1,
			wantGuarded: true,
		},
		{
			name:        "fresh OAuth heavy same-account sticky is NOT capped",
			cfg:         enabledCfg,
			acc:         &freshOAuth,
			workload:    heavy,
			stickyID:    46,
			baseMax:     100,
			wantMax:     100,
			wantGuarded: false,
		},
		{
			name:        "fresh OAuth light cold-start is NOT capped",
			cfg:         enabledCfg,
			acc:         &freshOAuth,
			workload:    light,
			stickyID:    0,
			baseMax:     100,
			wantMax:     100,
			wantGuarded: false,
		},
		{
			name:        "draining 5h OAuth heavy cold-start dual high-risk returns 0",
			cfg:         enabledCfg,
			acc:         &draining5hOAuth,
			workload:    heavy,
			stickyID:    0,
			baseMax:     100,
			wantMax:     0,
			wantGuarded: true,
		},
		{
			name:        "draining 7d OAuth heavy cold-start dual high-risk returns 0",
			cfg:         enabledCfg,
			acc:         &draining7dOAuth,
			workload:    heavy,
			stickyID:    0,
			baseMax:     100,
			wantMax:     0,
			wantGuarded: true,
		},
		{
			name:        "draining 5h OAuth light cold-start single high-risk returns 1",
			cfg:         enabledCfg,
			acc:         &draining5hOAuth,
			workload:    light,
			stickyID:    0,
			baseMax:     100,
			wantMax:     1,
			wantGuarded: true,
		},
		{
			name:        "draining 5h OAuth heavy same-account sticky is single high-risk (not 0)",
			cfg:         enabledCfg,
			acc:         &draining5hOAuth,
			workload:    heavy,
			stickyID:    47,
			baseMax:     100,
			wantMax:     1,
			wantGuarded: true,
		},
		{
			name:        "zero struct literal normalizes to default 1 instead of locking fresh OAuth to 0",
			cfg:         zeroDefaultCfg,
			acc:         &freshOAuth,
			workload:    heavy,
			stickyID:    0,
			baseMax:     100,
			wantMax:     1,
			wantGuarded: true,
		},
		{
			name:        "never exceeds baseMaxWaiting even if configured heavyCap is higher",
			cfg:         customCapCfg,
			acc:         &freshOAuth,
			workload:    heavy,
			stickyID:    0,
			baseMax:     1,
			wantMax:     1,
			wantGuarded: true,
		},
		{
			name:        "custom heavyCap=2 applies when baseMaxWaiting is larger",
			cfg:         customCapCfg,
			acc:         &freshOAuth,
			workload:    heavy,
			stickyID:    0,
			baseMax:     100,
			wantMax:     2,
			wantGuarded: true,
		},
		{
			name:        "uninitialized zero baseMaxWaiting falls back to heavyCap=1 on single high-risk",
			cfg:         enabledCfg,
			acc:         &freshOAuth,
			workload:    heavy,
			stickyID:    0,
			baseMax:     0,
			wantMax:     1,
			wantGuarded: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotMax, gotGuarded := resolveOpenAIFallbackWaitCap(context.Background(), tc.cfg, tc.acc, tc.workload, tc.stickyID, tc.baseMax, now)
			require.Equal(t, tc.wantMax, gotMax)
			require.Equal(t, tc.wantGuarded, gotGuarded)
		})
	}
}

func TestOpenAIP1DefenseA_LegacyLayer3_SkipsSaturatedAndDrainingOAuth(t *testing.T) {
	now := time.Now()
	groupID := int64(9001)
	heavyCtx := WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{
		Class:  OpenAIWorkloadHeavy,
		Reason: "input_bytes",
	})

	newSvc := func(accounts []Account, continuityEnabled bool, cache *schedulerTestGatewayCache, cc schedulerTestConcurrencyCache) *OpenAIGatewayService {
		resetOpenAIAdvancedSchedulerSettingCacheForTest()
		cfg := &config.Config{}
		cfg.Gateway.Scheduling.LoadBatchEnabled = true
		cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
		cfg.Gateway.Scheduling.StickySessionWaitTimeout = 10 * time.Second
		cfg.Gateway.Scheduling.FallbackWaitTimeout = 10 * time.Second
		cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
		cont := DefaultOpenAISessionContinuityConfig()
		cont.Enabled = continuityEnabled
		cfg.Gateway.OpenAISessionContinuity = cont

		return &OpenAIGatewayService{
			accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
			cache:              cache,
			cfg:                cfg,
			concurrencyService: NewConcurrencyService(cc),
		}
	}

	t.Run("disabled continuity keeps FallbackMaxWaiting=100 verbatim", func(t *testing.T) {
		oauth1 := p1TestOAuthAccountWith7d(101, 1, 10, 10, now)
		cc := schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{101: false},
			waitCounts:     map[int64]int{101: 5},
			loadMap:        map[int64]*AccountLoadInfo{101: {AccountID: 101, LoadRate: 100, WaitingCount: 5}},
		}
		svc := newSvc([]Account{oauth1}, false, &schedulerTestGatewayCache{}, cc)
		sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "s-disabled", "gpt-5.4", nil)
		require.NoError(t, err)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, int64(101), sel.Account.ID)
		require.Equal(t, 100, sel.WaitPlan.MaxWaiting)
	})

	t.Run("skips saturated fresh OAuth with waiting=1 and picks next fresh OAuth with MaxWaiting=1", func(t *testing.T) {
		oauth1 := p1TestOAuthAccountWith7d(101, 1, 10, 10, now)
		oauth2 := p1TestOAuthAccountWith7d(102, 2, 15, 10, now)
		cc := schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{101: false, 102: false},
			waitCounts:     map[int64]int{101: 1, 102: 0},
			loadMap: map[int64]*AccountLoadInfo{
				101: {AccountID: 101, LoadRate: 100, WaitingCount: 1},
				102: {AccountID: 102, LoadRate: 100, WaitingCount: 0},
			},
		}
		svc := newSvc([]Account{oauth1, oauth2}, true, &schedulerTestGatewayCache{}, cc)
		sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "s-skip-sat", "gpt-5.4", nil)
		require.NoError(t, err)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, int64(102), sel.Account.ID, "saturated OAuth 101 must be skipped in favor of OAuth 102")
		require.Equal(t, 1, sel.WaitPlan.MaxWaiting)
	})

	t.Run("skips draining 5h OAuth and falls through to API-Key with full FallbackMaxWaiting=100", func(t *testing.T) {
		oauthDraining := p1TestOAuthAccountWith7d(101, 1, 45, 10, now)
		apiKey := p1TestAPIKeyAccount(24, 2)
		cc := schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{101: false, 24: false},
			waitCounts:     map[int64]int{101: 0, 24: 5},
			loadMap: map[int64]*AccountLoadInfo{
				101: {AccountID: 101, LoadRate: 100, WaitingCount: 0},
				24:  {AccountID: 24, LoadRate: 100, WaitingCount: 5},
			},
		}
		svc := newSvc([]Account{oauthDraining, apiKey}, true, &schedulerTestGatewayCache{}, cc)
		sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "s-skip-drain", "gpt-5.4", nil)
		require.NoError(t, err)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, int64(24), sel.Account.ID)
		require.Equal(t, 100, sel.WaitPlan.MaxWaiting, "API-Key accounts must retain full FallbackMaxWaiting")
	})

	t.Run("returns ErrNoAvailableAccounts when only draining 7d OAuth exists", func(t *testing.T) {
		oauthDraining7d := p1TestOAuthAccountWith7d(101, 1, 10, 72, now)
		cc := schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{101: false},
			waitCounts:     map[int64]int{101: 0},
			loadMap:        map[int64]*AccountLoadInfo{101: {AccountID: 101, LoadRate: 100, WaitingCount: 0}},
		}
		svc := newSvc([]Account{oauthDraining7d}, true, &schedulerTestGatewayCache{}, cc)
		sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "s-drain-only", "gpt-5.4", nil)
		require.Nil(t, sel)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
	})

	t.Run("same-account sticky hit stays on StickySessionMaxWaiting=3 untouched", func(t *testing.T) {
		oauth1 := p1TestOAuthAccountWith7d(101, 1, 10, 10, now)
		oauth1.GroupIDs = []int64{groupID}
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:s-sticky-same": 101}}
		cc := schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{101: false},
			waitCounts:     map[int64]int{101: 2},
			loadMap:        map[int64]*AccountLoadInfo{101: {AccountID: 101, LoadRate: 100, WaitingCount: 2}},
		}
		svc := newSvc([]Account{oauth1}, true, cache, cc)
		sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "s-sticky-same", "gpt-5.4", nil)
		require.NoError(t, err)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, int64(101), sel.Account.ID)
		require.Equal(t, 3, sel.WaitPlan.MaxWaiting, "same-account sticky Layer 1 wait plan must stay 3")
	})
}

func TestOpenAIP1DefenseA_LegacyNonLoadBatch_CapsAndRejectsOAuthWait(t *testing.T) {
	now := time.Now()
	groupID := int64(9002)
	heavyCtx := WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{
		Class:  OpenAIWorkloadHeavy,
		Reason: "input_bytes",
	})

	newNonBatchSvc := func(accounts []Account, continuityEnabled bool, cc schedulerTestConcurrencyCache) (*OpenAIGatewayService, *schedulerTestGatewayCache) {
		resetOpenAIAdvancedSchedulerSettingCacheForTest()
		cfg := &config.Config{}
		cfg.Gateway.Scheduling.LoadBatchEnabled = false
		cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
		cfg.Gateway.Scheduling.StickySessionWaitTimeout = 10 * time.Second
		cfg.Gateway.Scheduling.FallbackWaitTimeout = 10 * time.Second
		cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
		cont := DefaultOpenAISessionContinuityConfig()
		cont.Enabled = continuityEnabled
		cfg.Gateway.OpenAISessionContinuity = cont

		cache := &schedulerTestGatewayCache{}
		return &OpenAIGatewayService{
			accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
			cache:              cache,
			cfg:                cfg,
			concurrencyService: NewConcurrencyService(cc),
		}, cache
	}

	t.Run("fresh OAuth heavy cold-start caps WaitPlan to 1 when waiting=0", func(t *testing.T) {
		oauth1 := p1TestOAuthAccountWith7d(201, 1, 10, 10, now)
		svc, _ := newNonBatchSvc([]Account{oauth1}, true, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{201: false},
			waitCounts:     map[int64]int{201: 0},
		})
		sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "nb-1", "gpt-5.4", nil)
		require.NoError(t, err)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, 1, sel.WaitPlan.MaxWaiting)
	})

	t.Run("fresh OAuth heavy cold-start rejects when waiting>=1 without writing sticky", func(t *testing.T) {
		oauth1 := p1TestOAuthAccountWith7d(201, 1, 10, 10, now)
		svc, cache := newNonBatchSvc([]Account{oauth1}, true, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{201: false},
			waitCounts:     map[int64]int{201: 1},
		})
		sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "nb-full", "gpt-5.4", nil)
		require.Nil(t, sel)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
		require.Empty(t, cache.sessionBindings)
	})

	t.Run("draining OAuth heavy cold-start rejects immediately", func(t *testing.T) {
		oauthDraining := p1TestOAuthAccountWith7d(201, 1, 50, 10, now)
		svc, _ := newNonBatchSvc([]Account{oauthDraining}, true, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{201: false},
			waitCounts:     map[int64]int{201: 0},
		})
		sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "nb-drain", "gpt-5.4", nil)
		require.Nil(t, sel)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
	})

	t.Run("disabled continuity keeps FallbackMaxWaiting=100", func(t *testing.T) {
		oauthDraining := p1TestOAuthAccountWith7d(201, 1, 50, 10, now)
		svc, _ := newNonBatchSvc([]Account{oauthDraining}, false, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{201: false},
			waitCounts:     map[int64]int{201: 5},
		})
		sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "nb-off", "gpt-5.4", nil)
		require.NoError(t, err)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, 100, sel.WaitPlan.MaxWaiting)
	})
}

func TestOpenAIP1DefenseA_AdvancedFallbackWait_SkipsSaturatedAndDrainingOAuth(t *testing.T) {
	now := time.Now()
	groupID := int64(9003)
	heavyCtx := WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{
		Class:  OpenAIWorkloadHeavy,
		Reason: "input_bytes",
	})

	newAdvSvc := func(accounts []Account, continuityEnabled bool, cc schedulerTestConcurrencyCache) *OpenAIGatewayService {
		cont := DefaultOpenAISessionContinuityConfig()
		cont.Enabled = continuityEnabled
		svc := newContinuityAdvancedTestService(accounts, &schedulerTestGatewayCache{}, cont, false)
		svc.cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
		svc.cfg.Gateway.Scheduling.FallbackWaitTimeout = 10 * time.Second
		svc.cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
		svc.cfg.Gateway.Scheduling.StickySessionWaitTimeout = 10 * time.Second
		svc.concurrencyService = NewConcurrencyService(cc)
		return svc
	}

	t.Run("disabled continuity keeps FallbackMaxWaiting=100", func(t *testing.T) {
		oauth1 := p1TestOAuthAccountWith7d(301, 1, 10, 10, now)
		svc := newAdvSvc([]Account{oauth1}, false, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{301: false},
			waitCounts:     map[int64]int{301: 4},
			loadMap:        map[int64]*AccountLoadInfo{301: {AccountID: 301, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 4}},
		})
		sel, _, err := svc.SelectAccountWithScheduler(heavyCtx, &groupID, "", "adv-off", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, 100, sel.WaitPlan.MaxWaiting)
	})

	t.Run("skips saturated fresh OAuth and selects next fresh OAuth with MaxWaiting=1", func(t *testing.T) {
		oauth1 := p1TestOAuthAccountWith7d(301, 1, 10, 10, now)
		oauth2 := p1TestOAuthAccountWith7d(302, 2, 15, 10, now)
		svc := newAdvSvc([]Account{oauth1, oauth2}, true, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{301: false, 302: false},
			waitCounts:     map[int64]int{301: 1, 302: 0},
			loadMap: map[int64]*AccountLoadInfo{
				301: {AccountID: 301, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 1},
				302: {AccountID: 302, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 0},
			},
		})
		sel, _, err := svc.SelectAccountWithScheduler(heavyCtx, &groupID, "", "adv-skip-sat", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, int64(302), sel.Account.ID)
		require.Equal(t, 1, sel.WaitPlan.MaxWaiting)
	})

	t.Run("skips draining OAuth and selects API-Key with full FallbackMaxWaiting=100", func(t *testing.T) {
		oauthDraining := p1TestOAuthAccountWith7d(301, 1, 45, 10, now)
		apiKey := p1TestAPIKeyAccount(24, 2)
		svc := newAdvSvc([]Account{oauthDraining, apiKey}, true, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{301: false, 24: false},
			waitCounts:     map[int64]int{301: 0, 24: 3},
			loadMap: map[int64]*AccountLoadInfo{
				301: {AccountID: 301, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 0},
				24:  {AccountID: 24, LoadRate: 100, CurrentConcurrency: 2, WaitingCount: 3},
			},
		})
		sel, _, err := svc.SelectAccountWithScheduler(heavyCtx, &groupID, "", "adv-skip-drain", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, int64(24), sel.Account.ID)
		require.Equal(t, 100, sel.WaitPlan.MaxWaiting)
	})

	t.Run("only draining OAuth returns ErrNoAvailableAccounts without penalizing runtime stats", func(t *testing.T) {
		oauthDraining7d := p1TestOAuthAccountWith7d(301, 1, 10, 75, now)
		svc := newAdvSvc([]Account{oauthDraining7d}, true, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{301: false},
			waitCounts:     map[int64]int{301: 0},
			loadMap:        map[int64]*AccountLoadInfo{301: {AccountID: 301, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 0}},
		})
		sel, _, err := svc.SelectAccountWithScheduler(heavyCtx, &groupID, "", "adv-drain-only", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.Nil(t, sel)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
		require.Contains(t, err.Error(), "oauth_fallback_wait_capped=1")
		sched := svc.getOpenAIAccountScheduler(context.Background())
		require.NotNil(t, sched)
		require.Equal(t, 0, sched.SnapshotMetrics().RuntimeStatsAccountCount, "queue cap skip must not report failure into runtime stats")
	})
}

func TestIsOpenAITransient5xxFailoverError(t *testing.T) {
	for _, code := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		require.True(t, IsOpenAITransient5xxFailoverError(&UpstreamFailoverError{StatusCode: code}), "status %d should be transient 5xx", code)
		require.True(t, IsOpenAITransient5xxFailoverError(fmt.Errorf("wrapped: %w", &UpstreamFailoverError{StatusCode: code})))
	}
	for _, code := range []int{0, 400, 401, 403, 404, 429, 529} {
		require.False(t, IsOpenAITransient5xxFailoverError(&UpstreamFailoverError{StatusCode: code}), "status %d must NOT be transient 5xx", code)
	}
	require.False(t, IsOpenAITransient5xxFailoverError(&UpstreamFailoverError{
		StatusCode: http.StatusServiceUnavailable,
		Stage:      GatewayFailureStageAccountAuth,
	}), "credential failure must not be treated as transient 5xx")
	require.False(t, IsOpenAITransient5xxFailoverError(nil))
	require.False(t, IsOpenAITransient5xxFailoverError(errors.New("plain error")))
}

func TestOpenAIP1DefenseB_PreserveAPIKeyStickyOn5xxSpillover_AllPaths(t *testing.T) {
	now := time.Now()
	groupID := int64(9101)
	sessionHash := "sess-5xx-preserve"
	excluded := map[int64]struct{}{24: {}}

	baseCtx := WithOpenAIWorkloadClassification(WithOpenAITransient5xxFailoverTracker(context.Background()), OpenAIWorkloadProfile{
		Class:  OpenAIWorkloadHeavy,
		Reason: "input_bytes",
	})
	NoteOpenAITransient5xxFailoverAccount(baseCtx, 24)

	contCfg := DefaultOpenAISessionContinuityConfig()
	contCfg.Enabled = true

	apiKey := p1TestAPIKeyAccount(24, 1)
	apiKey.GroupIDs = []int64{groupID}
	oauth := p1TestOAuthAccountWith7d(46, 2, 10, 10, now)
	oauth.GroupIDs = []int64{groupID}
	accounts := []Account{apiKey, oauth}

	t.Run("Legacy LoadBatch Layer 2 immediate acquire preserves sticky #24", func(t *testing.T) {
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:" + sessionHash: 24}}
		svc := newContinuityLegacyTestService(accounts, cache, contCfg, true)
		svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{46: true},
			loadMap:        map[int64]*AccountLoadInfo{46: {AccountID: 46, LoadRate: 0}},
		})

		sel, _, err := svc.SelectAccountWithScheduler(baseCtx, &groupID, "", sessionHash, "gpt-5.4", excluded, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(46), sel.Account.ID)
		require.True(t, sel.Acquired)
		require.True(t, sel.PreserveStickyBinding)
		require.Equal(t, int64(24), cache.sessionBindings["openai:"+sessionHash], "sticky binding must remain on API-Key #24")
	})

	t.Run("Legacy LoadBatch Layer 3 WaitPlan sets PreserveStickyBinding=true and keeps #24", func(t *testing.T) {
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:" + sessionHash: 24}}
		svc := newContinuityLegacyTestService(accounts, cache, contCfg, true)
		svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{46: false},
			waitCounts:     map[int64]int{46: 0},
			loadMap:        map[int64]*AccountLoadInfo{46: {AccountID: 46, LoadRate: 100, WaitingCount: 0}},
		})

		sel, _, err := svc.SelectAccountWithScheduler(baseCtx, &groupID, "", sessionHash, "gpt-5.4", excluded, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(46), sel.Account.ID)
		require.NotNil(t, sel.WaitPlan)
		require.True(t, sel.PreserveStickyBinding)
		require.Equal(t, int64(24), cache.sessionBindings["openai:"+sessionHash])
	})

	t.Run("Legacy Non-LoadBatch immediate acquire and WaitPlan preserve sticky #24", func(t *testing.T) {
		for _, acquireOAuth := range []bool{true, false} {
			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:" + sessionHash: 24}}
			svc := newContinuityLegacyTestService(accounts, cache, contCfg, false)
			svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{
				acquireResults: map[int64]bool{46: acquireOAuth},
				waitCounts:     map[int64]int{46: 0},
			})

			sel, _, err := svc.SelectAccountWithScheduler(baseCtx, &groupID, "", sessionHash, "gpt-5.4", excluded, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Equal(t, int64(46), sel.Account.ID)
			require.Equal(t, acquireOAuth, sel.Acquired)
			require.True(t, sel.PreserveStickyBinding)
			require.Equal(t, int64(24), cache.sessionBindings["openai:"+sessionHash])
		}
	})

	t.Run("Legacy selectAccountForModelWithExclusions preserves sticky #24", func(t *testing.T) {
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:" + sessionHash: 24}}
		svc := newContinuityLegacyTestService(accounts, cache, contCfg, false)

		acc, err := svc.SelectAccountForModelWithExclusions(baseCtx, &groupID, sessionHash, "gpt-5.4", excluded)
		require.NoError(t, err)
		require.Equal(t, int64(46), acc.ID)
		require.Equal(t, int64(24), cache.sessionBindings["openai:"+sessionHash])
	})

	t.Run("Advanced scheduler immediate acquire, WaitPlan, and StickyWeighted preserve sticky #24", func(t *testing.T) {
		for _, stickyWeighted := range []bool{false, true} {
			for _, acquireOAuth := range []bool{true, false} {
				cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:" + sessionHash: 24}}
				svc := newContinuityAdvancedTestService(accounts, cache, contCfg, stickyWeighted)
				svc.cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
				svc.cfg.Gateway.Scheduling.FallbackWaitTimeout = 10 * time.Second
				svc.cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
				svc.cfg.Gateway.Scheduling.StickySessionWaitTimeout = 10 * time.Second
				loadRate := 0
				curConc := 0
				if !acquireOAuth {
					loadRate = 100
					curConc = 1
				}
				svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{
					acquireResults: map[int64]bool{46: acquireOAuth},
					waitCounts:     map[int64]int{46: 0},
					loadMap:        map[int64]*AccountLoadInfo{46: {AccountID: 46, LoadRate: loadRate, CurrentConcurrency: curConc, WaitingCount: 0}},
				})

				sel, _, err := svc.SelectAccountWithScheduler(baseCtx, &groupID, "", sessionHash, "gpt-5.4", excluded, OpenAIUpstreamTransportAny, false)
				require.NoError(t, err)
				require.Equal(t, int64(46), sel.Account.ID)
				require.Equal(t, acquireOAuth, sel.Acquired)
				require.True(t, sel.PreserveStickyBinding, "stickyWeighted=%v acquire=%v", stickyWeighted, acquireOAuth)
				require.Equal(t, int64(24), cache.sessionBindings["openai:"+sessionHash])
			}
		}
	})
}

func TestOpenAIP1DefenseB_NegativeSafetyGuards_AllowsMigration(t *testing.T) {
	now := time.Now()
	groupID := int64(9102)
	sessionHash := "sess-migrate"
	future := now.Add(10 * time.Minute)

	runBothEngines := func(t *testing.T, name string, setup func(t *testing.T) (context.Context, []Account, int64, map[int64]struct{}, config.GatewayOpenAISessionContinuityConfig, func(*OpenAIGatewayService))) {
		t.Run(name, func(t *testing.T) {
			for _, advanced := range []bool{false, true} {
				modeName := "legacy"
				if advanced {
					modeName = "advanced"
				}
				t.Run(modeName, func(t *testing.T) {
					ctx, accounts, stickyID, excluded, contCfg, mutateSvc := setup(t)
					cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:" + sessionHash: stickyID}}
					var svc *OpenAIGatewayService
					if advanced {
						svc = newContinuityAdvancedTestService(accounts, cache, contCfg, false)
					} else {
						svc = newContinuityLegacyTestService(accounts, cache, contCfg, true)
					}
					if mutateSvc != nil {
						mutateSvc(svc)
					}

					sel, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", sessionHash, "gpt-5.4", excluded, OpenAIUpstreamTransportAny, false)
					require.NoError(t, err)
					require.NotNil(t, sel)
					require.NotEqual(t, stickyID, sel.Account.ID)
					require.False(t, sel.PreserveStickyBinding, "sticky binding must NOT be preserved when guard is not met")
					require.Equal(t, sel.Account.ID, cache.sessionBindings["openai:"+sessionHash], "sticky binding must migrate to new account")
				})
			}
		})
	}

	contEnabled := DefaultOpenAISessionContinuityConfig()
	contEnabled.Enabled = true

	runBothEngines(t, "non-5xx failover (401/403/429/529) migrates normally", func(t *testing.T) (context.Context, []Account, int64, map[int64]struct{}, config.GatewayOpenAISessionContinuityConfig, func(*OpenAIGatewayService)) {
		// Tracker exists, but #24 is NOT noted as transient 5xx.
		ctx := WithOpenAITransient5xxFailoverTracker(context.Background())
		return ctx, []Account{p1TestAPIKeyAccount(24, 1), p1TestOAuthAccountWith7d(46, 2, 10, 10, now)}, 24, map[int64]struct{}{24: {}}, contEnabled, nil
	})

	runBothEngines(t, "unschedulable API-Key migrates immediately even after 503", func(t *testing.T) (context.Context, []Account, int64, map[int64]struct{}, config.GatewayOpenAISessionContinuityConfig, func(*OpenAIGatewayService)) {
		ctx := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
		deadAPIKey := p1TestAPIKeyAccount(24, 1)
		deadAPIKey.Schedulable = false
		return ctx, []Account{deadAPIKey, p1TestOAuthAccountWith7d(46, 2, 10, 10, now)}, 24, map[int64]struct{}{24: {}}, contEnabled, nil
	})

	runBothEngines(t, "status=error API-Key migrates immediately even after 503", func(t *testing.T) (context.Context, []Account, int64, map[int64]struct{}, config.GatewayOpenAISessionContinuityConfig, func(*OpenAIGatewayService)) {
		ctx := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
		errAPIKey := p1TestAPIKeyAccount(24, 1)
		errAPIKey.Status = StatusError
		return ctx, []Account{errAPIKey, p1TestOAuthAccountWith7d(46, 2, 10, 10, now)}, 24, map[int64]struct{}{24: {}}, contEnabled, nil
	})

	runBothEngines(t, "rate-limited API-Key migrates immediately even after 503", func(t *testing.T) (context.Context, []Account, int64, map[int64]struct{}, config.GatewayOpenAISessionContinuityConfig, func(*OpenAIGatewayService)) {
		ctx := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
		rlAPIKey := p1TestAPIKeyAccount(24, 1)
		rlAPIKey.RateLimitResetAt = &future
		return ctx, []Account{rlAPIKey, p1TestOAuthAccountWith7d(46, 2, 10, 10, now)}, 24, map[int64]struct{}{24: {}}, contEnabled, nil
	})

	runBothEngines(t, "runtime-blocked API-Key migrates immediately even after 503", func(t *testing.T) (context.Context, []Account, int64, map[int64]struct{}, config.GatewayOpenAISessionContinuityConfig, func(*OpenAIGatewayService)) {
		ctx := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
		apiKey := p1TestAPIKeyAccount(24, 1)
		return ctx, []Account{apiKey, p1TestOAuthAccountWith7d(46, 2, 10, 10, now)}, 24, map[int64]struct{}{24: {}}, contEnabled, func(svc *OpenAIGatewayService) {
			svc.BlockAccountScheduling(&apiKey, time.Now().Add(5*time.Minute), "health_circuit_tripped")
		}
	})

	runBothEngines(t, "OAuth-to-OAuth 503 failover migrates normally", func(t *testing.T) (context.Context, []Account, int64, map[int64]struct{}, config.GatewayOpenAISessionContinuityConfig, func(*OpenAIGatewayService)) {
		ctx := NoteOpenAITransient5xxFailoverAccount(context.Background(), 45)
		return ctx, []Account{p1TestOAuthAccountWith7d(45, 1, 10, 10, now), p1TestOAuthAccountWith7d(46, 2, 10, 10, now)}, 45, map[int64]struct{}{45: {}}, contEnabled, nil
	})

	runBothEngines(t, "API-Key-to-API-Key 503 failover migrates normally", func(t *testing.T) (context.Context, []Account, int64, map[int64]struct{}, config.GatewayOpenAISessionContinuityConfig, func(*OpenAIGatewayService)) {
		ctx := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
		return ctx, []Account{p1TestAPIKeyAccount(24, 1), p1TestAPIKeyAccount(25, 2)}, 24, map[int64]struct{}{24: {}}, contEnabled, nil
	})

	runBothEngines(t, "Continuity.Enabled=false preserves upstream overwrite behavior", func(t *testing.T) (context.Context, []Account, int64, map[int64]struct{}, config.GatewayOpenAISessionContinuityConfig, func(*OpenAIGatewayService)) {
		ctx := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
		contDisabled := DefaultOpenAISessionContinuityConfig()
		contDisabled.Enabled = false
		return ctx, []Account{p1TestAPIKeyAccount(24, 1), p1TestOAuthAccountWith7d(46, 2, 10, 10, now)}, 24, map[int64]struct{}{24: {}}, contDisabled, nil
	})

	runBothEngines(t, "PreserveAPIKeyStickyOn5xxSpillover=false migrates normally", func(t *testing.T) (context.Context, []Account, int64, map[int64]struct{}, config.GatewayOpenAISessionContinuityConfig, func(*OpenAIGatewayService)) {
		ctx := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
		contOff := DefaultOpenAISessionContinuityConfig()
		contOff.Enabled = true
		contOff.PreserveAPIKeyStickyOn5xxSpillover = false
		return ctx, []Account{p1TestAPIKeyAccount(24, 1), p1TestOAuthAccountWith7d(46, 2, 10, 10, now)}, 24, map[int64]struct{}{24: {}}, contOff, nil
	})
}

func TestOpenAIP1DefenseB_EncryptedContentLineage_Turn1SpilloverTurn2Return(t *testing.T) {
	now := time.Now()
	groupID := int64(9103)
	sessionHash := "sess-lineage-5xx"

	contCfg := DefaultOpenAISessionContinuityConfig()
	contCfg.Enabled = true

	apiKey := p1TestAPIKeyAccount(24, 1)
	apiKey.GroupIDs = []int64{groupID}
	oauth := p1TestOAuthAccountWith7d(46, 2, 10, 10, now)
	oauth.GroupIDs = []int64{groupID}

	cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:" + sessionHash: 24}}
	svc := newContinuityLegacyTestService([]Account{apiKey, oauth}, cache, contCfg, true)
	svc.openaiWSStateStore = NewOpenAIWSStateStore(nil)

	// Turn 1: API-Key #24 hit transient 503 -> spills over to OAuth #46.
	turn1Ctx := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
	sel1, _, err := svc.SelectAccountWithScheduler(turn1Ctx, &groupID, "", sessionHash, "gpt-5.4", map[int64]struct{}{24: {}}, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.Equal(t, int64(46), sel1.Account.ID)
	require.True(t, sel1.PreserveStickyBinding)
	require.Equal(t, int64(24), cache.sessionBindings["openai:"+sessionHash], "Turn 1 spillover must keep sticky on #24")

	// OAuth #46 produces encrypted reasoning ciphertext -> recorded with owner = 46.
	const encCipher = "enc_reasoning_issued_by_oauth_46"
	respPayload := []byte(`{"id":"resp_t1","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"` + encCipher + `"}]}`)
	svc.recordOpenAIResponseEncryptedContentOwners(context.Background(), sel1.Account, respPayload)

	owners := svc.getOpenAIWSStateStore().GetEncryptedContentOwners(context.Background(), []string{openAIEncryptedContentDigest(encCipher)})
	require.Equal(t, int64(46), owners[openAIEncryptedContentDigest(encCipher)], "encrypted_content owner must be OAuth #46")

	// Turn 2: Sticky returns automatically to API-Key #24, and Milestone 2 proactively strips #46's ciphertext.
	sel2, dec2, err := svc.SelectAccountWithScheduler(context.Background(), &groupID, "", sessionHash, "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.Equal(t, int64(24), sel2.Account.ID)
	require.True(t, dec2.StickySessionHit)

	turn2Body := []byte(`{"model":"gpt-5.4","input":[{"type":"reasoning","id":"rs_1","encrypted_content":"` + encCipher + `"},{"type":"message","role":"user","content":"next turn"}]}`)
	strippedBody, strippedCount, err := svc.stripForeignOpenAIEncryptedContentRaw(context.Background(), sel2.Account, turn2Body)
	require.NoError(t, err)
	require.Equal(t, 1, strippedCount, "Milestone 2 must proactively strip OAuth #46's encrypted_content when returning to API-Key #24")
	require.NotContains(t, string(strippedBody), encCipher)
	require.Contains(t, string(strippedBody), "next turn")
}

func TestOpenAITransient5xxFailoverTracker_ConcurrentSafety(t *testing.T) {
	ctx := WithOpenAITransient5xxFailoverTracker(context.Background())
	// Idempotent re-wrap returns the same tracker.
	ctx2 := WithOpenAITransient5xxFailoverTracker(ctx)

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(base int64) {
			defer wg.Done()
			for i := int64(1); i <= 50; i++ {
				id := base*100 + i
				NoteOpenAITransient5xxFailoverAccount(ctx, id)
				require.True(t, IsOpenAITransient5xxFailoverAccount(ctx2, id))
			}
		}(int64(g + 1))
	}
	wg.Wait()
	require.False(t, IsOpenAITransient5xxFailoverAccount(ctx, 999999))
	require.False(t, IsOpenAITransient5xxFailoverAccount(context.Background(), 101))
}

func TestOpenAIP1DefenseB_SchedulerSnapshotZeroDBLookupAndUnschedulableCheck(t *testing.T) {
	now := time.Now()
	groupID := int64(9104)
	sessionHash := "sess-snap-5xx"

	apiKeyHealthy := p1TestAPIKeyAccount(24, 1)
	apiKeyHealthy.GroupIDs = []int64{groupID}
	oauth := p1TestOAuthAccountWith7d(46, 2, 10, 10, now)
	oauth.GroupIDs = []int64{groupID}

	contCfg := DefaultOpenAISessionContinuityConfig()
	contCfg.Enabled = true

	// Case 1: schedulerSnapshot reports #24 healthy -> preserves sticky #24 with zero DB hit for #24.
	snapCacheHealthy := &r7SnapshotCache{
		accountByID: map[int64]*Account{
			24: &apiKeyHealthy,
			46: &oauth,
		},
	}
	snapSvcHealthy := &SchedulerSnapshotService{cache: snapCacheHealthy}
	svcHealthy := newContinuityLegacyTestService([]Account{apiKeyHealthy, oauth}, &schedulerTestGatewayCache{
		sessionBindings: map[string]int64{"openai:" + sessionHash: 24},
	}, contCfg, true)
	svcHealthy.schedulerSnapshot = snapSvcHealthy

	ctx := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
	require.True(t, svcHealthy.shouldPreserveAPIKeyStickyOn5xxSpillover(ctx, 24, map[int64]struct{}{24: {}}, "gpt-5.4", &oauth))

	// Case 2: schedulerSnapshot reports #24 schedulable=false -> returns false so sticky migrates!
	apiKeyDisabled := apiKeyHealthy
	apiKeyDisabled.Schedulable = false
	snapCacheDisabled := &r7SnapshotCache{
		accountByID: map[int64]*Account{
			24: &apiKeyDisabled,
			46: &oauth,
		},
	}
	svcDisabled := newContinuityLegacyTestService([]Account{apiKeyHealthy, oauth}, &schedulerTestGatewayCache{
		sessionBindings: map[string]int64{"openai:" + sessionHash: 24},
	}, contCfg, true)
	svcDisabled.schedulerSnapshot = &SchedulerSnapshotService{cache: snapCacheDisabled}
	require.False(t, svcDisabled.shouldPreserveAPIKeyStickyOn5xxSpillover(ctx, 24, map[int64]struct{}{24: {}}, "gpt-5.4", &oauth))
}

