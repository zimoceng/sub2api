package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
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

	t.Run("only draining 7d OAuth allows bounded 1-waiter fallback when queue empty and rejects when waiting>=1", func(t *testing.T) {
		oauthDraining7d := p1TestOAuthAccountWith7d(101, 1, 10, 72, now)
		// Empty queue: H-2 last-resort bounded fallback returns MaxWaiting=1, AllowSpilloverOnQueueFull=true.
		ccEmpty := schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{101: false},
			waitCounts:     map[int64]int{101: 0},
			loadMap:        map[int64]*AccountLoadInfo{101: {AccountID: 101, LoadRate: 100, WaitingCount: 0}},
		}
		svcEmpty := newSvc([]Account{oauthDraining7d}, true, &schedulerTestGatewayCache{}, ccEmpty)
		sel, err := svcEmpty.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "s-drain-only-empty", "gpt-5.4", nil)
		require.NoError(t, err)
		require.NotNil(t, sel)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, int64(101), sel.Account.ID)
		require.Equal(t, 1, sel.WaitPlan.MaxWaiting)
		require.True(t, sel.WaitPlan.AllowSpilloverOnQueueFull)

		// Queue already has 1 waiter: 2nd storm request must be rejected.
		ccFull := schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{101: false},
			waitCounts:     map[int64]int{101: 1},
			loadMap:        map[int64]*AccountLoadInfo{101: {AccountID: 101, LoadRate: 100, WaitingCount: 1}},
		}
		svcFull := newSvc([]Account{oauthDraining7d}, true, &schedulerTestGatewayCache{}, ccFull)
		selFull, errFull := svcFull.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "s-drain-only-full", "gpt-5.4", nil)
		require.Nil(t, selFull)
		require.ErrorIs(t, errFull, ErrNoAvailableAccounts)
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

	t.Run("draining OAuth heavy cold-start allows bounded 1-waiter when sole empty account and rejects when waiting>=1", func(t *testing.T) {
		oauthDraining := p1TestOAuthAccountWith7d(201, 1, 50, 10, now)
		svcEmpty, _ := newNonBatchSvc([]Account{oauthDraining}, true, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{201: false},
			waitCounts:     map[int64]int{201: 0},
		})
		sel, err := svcEmpty.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "nb-drain-empty", "gpt-5.4", nil)
		require.NoError(t, err)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, int64(201), sel.Account.ID)
		require.Equal(t, 1, sel.WaitPlan.MaxWaiting)
		require.True(t, sel.WaitPlan.AllowSpilloverOnQueueFull)

		svcFull, _ := newNonBatchSvc([]Account{oauthDraining}, true, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{201: false},
			waitCounts:     map[int64]int{201: 1},
		})
		selFull, errFull := svcFull.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "nb-drain-full", "gpt-5.4", nil)
		require.Nil(t, selFull)
		require.ErrorIs(t, errFull, ErrNoAvailableAccounts)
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

	t.Run("only draining OAuth allows 1-waiter when empty and rejects waiting>=1 without penalizing runtime stats", func(t *testing.T) {
		oauthDraining7d := p1TestOAuthAccountWith7d(301, 1, 10, 75, now)
		svcEmpty := newAdvSvc([]Account{oauthDraining7d}, true, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{301: false},
			waitCounts:     map[int64]int{301: 0},
			loadMap:        map[int64]*AccountLoadInfo{301: {AccountID: 301, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 0}},
		})
		selEmpty, _, errEmpty := svcEmpty.SelectAccountWithScheduler(heavyCtx, &groupID, "", "adv-drain-empty", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, errEmpty)
		require.NotNil(t, selEmpty.WaitPlan)
		require.Equal(t, int64(301), selEmpty.Account.ID)
		require.Equal(t, 1, selEmpty.WaitPlan.MaxWaiting)
		require.True(t, selEmpty.WaitPlan.AllowSpilloverOnQueueFull)

		svcFull := newAdvSvc([]Account{oauthDraining7d}, true, schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{301: false},
			waitCounts:     map[int64]int{301: 1},
			loadMap:        map[int64]*AccountLoadInfo{301: {AccountID: 301, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 1}},
		})
		sel, _, err := svcFull.SelectAccountWithScheduler(heavyCtx, &groupID, "", "adv-drain-full", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.Nil(t, sel)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
		require.Contains(t, err.Error(), "oauth_fallback_wait_capped=1")
		sched := svcFull.getOpenAIAccountScheduler(context.Background())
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

type p1SnapshotCache struct {
	SchedulerCache
	accounts    []Account
	accountByID map[int64]*Account
}

func newP1SnapshotCache(accounts []Account) *p1SnapshotCache {
	byID := make(map[int64]*Account, len(accounts))
	copied := make([]Account, len(accounts))
	for i := range accounts {
		copied[i] = accounts[i]
		acc := copied[i]
		byID[acc.ID] = &acc
	}
	return &p1SnapshotCache{
		accounts:    copied,
		accountByID: byID,
	}
}

func (c *p1SnapshotCache) GetSnapshot(_ context.Context, _ SchedulerBucket) ([]*Account, bool, error) {
	if c == nil || len(c.accounts) == 0 {
		return nil, false, nil
	}
	out := make([]*Account, len(c.accounts))
	for i := range c.accounts {
		copied := c.accounts[i]
		out[i] = &copied
	}
	return out, true, nil
}

func (c *p1SnapshotCache) GetAccount(_ context.Context, accountID int64) (*Account, error) {
	if c == nil {
		return nil, nil
	}
	if acc, ok := c.accountByID[accountID]; ok && acc != nil {
		copied := *acc
		return &copied, nil
	}
	return nil, nil
}

type p1CountingAccountRepo struct {
	schedulerTestOpenAIAccountRepo
	getByIDCalls   atomic.Int64
	mu             sync.Mutex
	getByIDTargets []int64
}

func (r *p1CountingAccountRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	r.getByIDCalls.Add(1)
	r.mu.Lock()
	r.getByIDTargets = append(r.getByIDTargets, id)
	r.mu.Unlock()
	return r.schedulerTestOpenAIAccountRepo.GetByID(ctx, id)
}

func (r *p1CountingAccountRepo) recordedGetByIDTargets() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]int64, len(r.getByIDTargets))
	copy(out, r.getByIDTargets)
	return out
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
	snapCacheHealthy := newP1SnapshotCache([]Account{apiKeyHealthy, oauth})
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
	snapCacheDisabled := newP1SnapshotCache([]Account{apiKeyDisabled, oauth})
	svcDisabled := newContinuityLegacyTestService([]Account{apiKeyHealthy, oauth}, &schedulerTestGatewayCache{
		sessionBindings: map[string]int64{"openai:" + sessionHash: 24},
	}, contCfg, true)
	svcDisabled.schedulerSnapshot = &SchedulerSnapshotService{cache: snapCacheDisabled}
	require.False(t, svcDisabled.shouldPreserveAPIKeyStickyOn5xxSpillover(ctx, 24, map[int64]struct{}{24: {}}, "gpt-5.4", &oauth))
}

// Regression Test 1 (C-1): 70 saturated/Draining OAuth (priority=50) ahead of
// healthy API-Key #24 (priority=100) must incur <=1 DB GetByID (only #24) and
// never exhaust the 64-probe recheck budget in either Legacy Layer 3 or Advanced.
func TestOpenAIP1C1_70OAuthZeroDBAndProbeBudgetImmunity(t *testing.T) {
	now := time.Now()
	groupID := int64(9201)
	heavyCtx := WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{
		Class:  OpenAIWorkloadHeavy,
		Reason: "input_bytes",
	})

	scenarios := []struct {
		name      string
		makeOAuth func(idx int) (Account, *AccountLoadInfo, int)
	}{
		{
			name: "70_draining_oauth_ahead_of_apikey_24",
			makeOAuth: func(idx int) (Account, *AccountLoadInfo, int) {
				id := int64(1000 + idx)
				acc := p1TestOAuthAccountWith7d(id, 50, 45+float64(idx%10), 20, now)
				acc.GroupIDs = []int64{groupID}
				return acc, &AccountLoadInfo{AccountID: id, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 0}, 0
			},
		},
		{
			name: "70_saturated_fresh_oauth_ahead_of_apikey_24",
			makeOAuth: func(idx int) (Account, *AccountLoadInfo, int) {
				id := int64(2000 + idx)
				acc := p1TestOAuthAccountWith7d(id, 50, 10, 10, now)
				acc.GroupIDs = []int64{groupID}
				return acc, &AccountLoadInfo{AccountID: id, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 1}, 1
			},
		},
		{
			name: "mixed_35_draining_35_saturated_fresh_ahead_of_apikey_24",
			makeOAuth: func(idx int) (Account, *AccountLoadInfo, int) {
				id := int64(3000 + idx)
				if idx < 35 {
					acc := p1TestOAuthAccountWith7d(id, 50, 50, 20, now)
					acc.GroupIDs = []int64{groupID}
					return acc, &AccountLoadInfo{AccountID: id, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 0}, 0
				}
				acc := p1TestOAuthAccountWith7d(id, 50, 10, 10, now)
				acc.GroupIDs = []int64{groupID}
				return acc, &AccountLoadInfo{AccountID: id, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 1}, 1
			},
		},
	}

	for _, sc := range scenarios {
		for _, advanced := range []bool{false, true} {
			engineName := "legacy_layer3"
			if advanced {
				engineName = "advanced_fallback"
			}
			t.Run(sc.name+"/"+engineName, func(t *testing.T) {
				accounts := make([]Account, 0, 71)
				acquireResults := make(map[int64]bool, 71)
				waitCounts := make(map[int64]int, 71)
				loadMap := make(map[int64]*AccountLoadInfo, 71)
				for i := 0; i < 70; i++ {
					acc, li, wc := sc.makeOAuth(i)
					accounts = append(accounts, acc)
					acquireResults[acc.ID] = false
					waitCounts[acc.ID] = wc
					loadMap[acc.ID] = li
				}
				apiKey24 := p1TestAPIKeyAccount(24, 100)
				apiKey24.GroupIDs = []int64{groupID}
				accounts = append(accounts, apiKey24)
				acquireResults[24] = false
				waitCounts[24] = 3
				loadMap[24] = &AccountLoadInfo{AccountID: 24, LoadRate: 100, CurrentConcurrency: 2, WaitingCount: 3}

				contCfg := DefaultOpenAISessionContinuityConfig()
				contCfg.Enabled = true
				repo := &p1CountingAccountRepo{
					schedulerTestOpenAIAccountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts},
				}
				snapCache := newP1SnapshotCache(accounts)
				cc := schedulerTestConcurrencyCache{
					acquireResults: acquireResults,
					waitCounts:     waitCounts,
					loadMap:        loadMap,
				}
				var svc *OpenAIGatewayService
				if advanced {
					svc = newContinuityAdvancedTestService(accounts, &schedulerTestGatewayCache{}, contCfg, false)
				} else {
					svc = newContinuityLegacyTestService(accounts, &schedulerTestGatewayCache{}, contCfg, true)
				}
				svc.accountRepo = repo
				svc.schedulerSnapshot = &SchedulerSnapshotService{cache: snapCache}
				svc.cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
				svc.cfg.Gateway.Scheduling.FallbackWaitTimeout = 10 * time.Second
				svc.cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
				svc.cfg.Gateway.Scheduling.StickySessionWaitTimeout = 10 * time.Second
				svc.concurrencyService = NewConcurrencyService(cc)

				sel, _, err := svc.SelectAccountWithScheduler(heavyCtx, &groupID, "", "c1-storm", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
				require.NoError(t, err, "70 skipped OAuths must NOT exhaust 64 probe budget or fail selection")
				require.NotNil(t, sel)
				require.NotNil(t, sel.WaitPlan)
				require.Equal(t, int64(24), sel.Account.ID, "must skip all 70 OAuths and select API-Key #24")
				require.Equal(t, 100, sel.WaitPlan.MaxWaiting)
				require.False(t, sel.WaitPlan.AllowSpilloverOnQueueFull)
				require.LessOrEqual(t, repo.getByIDCalls.Load(), int64(1), "skipped OAuths must incur 0 DB GetByID calls; got targets=%v", repo.recordedGetByIDTargets())
				for _, targetID := range repo.recordedGetByIDTargets() {
					require.Equal(t, int64(24), targetID, "DB GetByID may only touch selected API-Key #24")
				}
			})
		}
	}

	// Post-DB secondary confirmation: snapshot shows OAuth #46 as Fresh (5h=10%, waiting=0),
	// but DB latest shows OAuth #46 just crossed Soft-Drain (5h=48%) -> must still fall through to #24.
	t.Run("post_db_confirmation_catches_newly_draining_oauth", func(t *testing.T) {
		for _, advanced := range []bool{false, true} {
			snapOAuth := p1TestOAuthAccountWith7d(46, 50, 10, 10, now)
			snapOAuth.GroupIDs = []int64{groupID}
			dbDrainingOAuth := p1TestOAuthAccountWith7d(46, 50, 48, 10, now)
			dbDrainingOAuth.GroupIDs = []int64{groupID}
			apiKey24 := p1TestAPIKeyAccount(24, 100)
			apiKey24.GroupIDs = []int64{groupID}

			contCfg := DefaultOpenAISessionContinuityConfig()
			contCfg.Enabled = true
			repo := &p1CountingAccountRepo{
				schedulerTestOpenAIAccountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{dbDrainingOAuth, apiKey24}},
			}
			snapCache := newP1SnapshotCache([]Account{snapOAuth, apiKey24})
			cc := schedulerTestConcurrencyCache{
				acquireResults: map[int64]bool{46: false, 24: false},
				waitCounts:     map[int64]int{46: 0, 24: 0},
				loadMap: map[int64]*AccountLoadInfo{
					46: {AccountID: 46, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 0},
					24: {AccountID: 24, LoadRate: 100, CurrentConcurrency: 2, WaitingCount: 0},
				},
			}
			var svc *OpenAIGatewayService
			if advanced {
				svc = newContinuityAdvancedTestService([]Account{dbDrainingOAuth, apiKey24}, &schedulerTestGatewayCache{}, contCfg, false)
			} else {
				svc = newContinuityLegacyTestService([]Account{dbDrainingOAuth, apiKey24}, &schedulerTestGatewayCache{}, contCfg, true)
			}
			svc.accountRepo = repo
			svc.schedulerSnapshot = &SchedulerSnapshotService{cache: snapCache}
			svc.cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
			svc.cfg.Gateway.Scheduling.FallbackWaitTimeout = 10 * time.Second
			svc.concurrencyService = NewConcurrencyService(cc)

			sel, _, err := svc.SelectAccountWithScheduler(heavyCtx, &groupID, "", "c1-postdb", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Equal(t, int64(24), sel.Account.ID, "advanced=%v: post-DB confirmation must reject newly draining OAuth #46 and pick #24", advanced)
		}
	})
}

// Regression Test 3 (H-2): All-draining OAuth pool retains bounded 1-waiter
// last-resort fallback (never spurious 503), rejects 2nd storm request when
// waiting>=1, preserves API-Key sticky during #24 503 failover, and Legacy
// Non-LoadBatch skips wait-capped OAuths to find other available accounts.
func TestOpenAIP1H2_AllDrainingFallbackAndNonLoadBatchSkip(t *testing.T) {
	now := time.Now()
	groupID := int64(9203)
	heavyCtx := WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{
		Class:  OpenAIWorkloadHeavy,
		Reason: "input_bytes",
	})
	contCfg := DefaultOpenAISessionContinuityConfig()
	contCfg.Enabled = true

	t.Run("pure_draining_oauth_pool_picks_lowest_util_with_1_waiter_fallback", func(t *testing.T) {
		for _, advanced := range []bool{false, true} {
			drainHigh := p1TestOAuthAccountWith7d(501, 50, 62, 20, now)
			drainHigh.GroupIDs = []int64{groupID}
			drainLow := p1TestOAuthAccountWith7d(502, 50, 45, 20, now)
			drainLow.GroupIDs = []int64{groupID}
			accounts := []Account{drainHigh, drainLow}

			repo := &p1CountingAccountRepo{
				schedulerTestOpenAIAccountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts},
			}
			cc := schedulerTestConcurrencyCache{
				acquireResults: map[int64]bool{501: false, 502: false},
				waitCounts:     map[int64]int{501: 0, 502: 0},
				loadMap: map[int64]*AccountLoadInfo{
					501: {AccountID: 501, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 0},
					502: {AccountID: 502, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 0},
				},
			}
			var svc *OpenAIGatewayService
			if advanced {
				svc = newContinuityAdvancedTestService(accounts, &schedulerTestGatewayCache{}, contCfg, false)
			} else {
				svc = newContinuityLegacyTestService(accounts, &schedulerTestGatewayCache{}, contCfg, true)
			}
			svc.accountRepo = repo
			svc.schedulerSnapshot = &SchedulerSnapshotService{cache: newP1SnapshotCache(accounts)}
			svc.cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
			svc.cfg.Gateway.Scheduling.FallbackWaitTimeout = 10 * time.Second
			svc.concurrencyService = NewConcurrencyService(cc)

			sel, _, err := svc.SelectAccountWithScheduler(heavyCtx, &groupID, "", "h2-pure-oauth", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err, "advanced=%v: all-draining empty-queue OAuth pool must not return 503", advanced)
			require.NotNil(t, sel)
			require.NotNil(t, sel.WaitPlan)
			require.Equal(t, int64(502), sel.Account.ID, "must pick lowest utilization draining OAuth #502")
			require.Equal(t, 1, sel.WaitPlan.MaxWaiting)
			require.True(t, sel.WaitPlan.AllowSpilloverOnQueueFull)
			require.Equal(t, int64(1), repo.getByIDCalls.Load(), "must only DB-recheck the single chosen draining fallback")
		}
	})

	t.Run("mixed_pool_apikey_24_503_failover_into_all_draining_oauth_preserves_sticky_and_allows_1_waiter", func(t *testing.T) {
		for _, advanced := range []bool{false, true} {
			sessionHash := "h2-mixed-503"
			apiKey24 := p1TestAPIKeyAccount(24, 10)
			apiKey24.GroupIDs = []int64{groupID}
			drainOAuth := p1TestOAuthAccountWith7d(510, 50, 45, 20, now)
			drainOAuth.GroupIDs = []int64{groupID}
			accounts := []Account{apiKey24, drainOAuth}

			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:" + sessionHash: 24}}
			cc := schedulerTestConcurrencyCache{
				acquireResults: map[int64]bool{510: false},
				waitCounts:     map[int64]int{510: 0},
				loadMap: map[int64]*AccountLoadInfo{
					510: {AccountID: 510, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 0},
				},
			}
			var svc *OpenAIGatewayService
			if advanced {
				svc = newContinuityAdvancedTestService(accounts, cache, contCfg, false)
			} else {
				svc = newContinuityLegacyTestService(accounts, cache, contCfg, true)
			}
			svc.cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
			svc.cfg.Gateway.Scheduling.FallbackWaitTimeout = 10 * time.Second
			svc.concurrencyService = NewConcurrencyService(cc)

			ctx := NoteOpenAITransient5xxFailoverAccount(heavyCtx, 24)
			sel, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", sessionHash, "gpt-5.4", map[int64]struct{}{24: {}}, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err, "advanced=%v: failover from #24 into empty draining OAuth must succeed with 1-waiter fallback", advanced)
			require.NotNil(t, sel)
			require.NotNil(t, sel.WaitPlan)
			require.Equal(t, int64(510), sel.Account.ID)
			require.Equal(t, 1, sel.WaitPlan.MaxWaiting)
			require.True(t, sel.WaitPlan.AllowSpilloverOnQueueFull)
			require.True(t, sel.PreserveStickyBinding, "must preserve sticky #24 on transient 5xx spillover")
			require.Equal(t, int64(24), cache.sessionBindings["openai:"+sessionHash])
		}
	})

	t.Run("draining_fallback_rejects_second_storm_request_when_waiting_is_1", func(t *testing.T) {
		for _, advanced := range []bool{false, true} {
			drainOAuth := p1TestOAuthAccountWith7d(520, 50, 45, 20, now)
			drainOAuth.GroupIDs = []int64{groupID}
			accounts := []Account{drainOAuth}
			repo := &p1CountingAccountRepo{
				schedulerTestOpenAIAccountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts},
			}
			// Even if loadMap is stale (WaitingCount=0), real-time GetAccountWaitingCount=1 must reject with 0 DB hits.
			cc := schedulerTestConcurrencyCache{
				acquireResults: map[int64]bool{520: false},
				waitCounts:     map[int64]int{520: 1},
				loadMap: map[int64]*AccountLoadInfo{
					520: {AccountID: 520, LoadRate: 100, CurrentConcurrency: 1, WaitingCount: 0},
				},
			}
			var svc *OpenAIGatewayService
			if advanced {
				svc = newContinuityAdvancedTestService(accounts, &schedulerTestGatewayCache{}, contCfg, false)
			} else {
				svc = newContinuityLegacyTestService(accounts, &schedulerTestGatewayCache{}, contCfg, true)
			}
			svc.accountRepo = repo
			svc.schedulerSnapshot = &SchedulerSnapshotService{cache: newP1SnapshotCache(accounts)}
			svc.cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
			svc.cfg.Gateway.Scheduling.FallbackWaitTimeout = 10 * time.Second
			svc.concurrencyService = NewConcurrencyService(cc)

			sel, _, err := svc.SelectAccountWithScheduler(heavyCtx, &groupID, "", "h2-drain-second", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
			require.Nil(t, sel)
			require.ErrorIs(t, err, ErrNoAvailableAccounts)
			require.Zero(t, repo.getByIDCalls.Load(), "real-time waiting>=1 rejection must incur 0 DB GetByID calls")
		}
	})

	t.Run("legacy_non_loadbatch_skips_wait_capped_oauth_and_selects_next_account", func(t *testing.T) {
		drainingOAuth := p1TestOAuthAccountWith7d(531, 1, 50, 20, now)
		saturatedFreshOAuth := p1TestOAuthAccountWith7d(532, 2, 10, 10, now)
		apiKey24 := p1TestAPIKeyAccount(24, 3)
		accounts := []Account{drainingOAuth, saturatedFreshOAuth, apiKey24}

		svc := newContinuityLegacyTestService(accounts, &schedulerTestGatewayCache{}, contCfg, false)
		svc.cfg.Gateway.Scheduling.FallbackMaxWaiting = 100
		svc.cfg.Gateway.Scheduling.FallbackWaitTimeout = 10 * time.Second
		svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{531: false, 532: false, 24: false},
			waitCounts:     map[int64]int{531: 0, 532: 1, 24: 4},
		})

		sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, &groupID, "h2-nonbatch-skip", "gpt-5.4", nil)
		require.NoError(t, err)
		require.NotNil(t, sel)
		require.NotNil(t, sel.WaitPlan)
		require.Equal(t, int64(24), sel.Account.ID, "Legacy Non-LoadBatch must skip draining #531 and saturated #532 to pick #24")
		require.Equal(t, 100, sel.WaitPlan.MaxWaiting)
		require.False(t, sel.WaitPlan.AllowSpilloverOnQueueFull)
	})
}

// Regression Test 4 (M-1): Pool-mode API-Key consecutive 503 spillovers stop
// preserving sticky on the 2nd consecutive failure within 60s (allowing migration
// to #46), single-request repeated evaluations do not double-count, and any 2xx
// response immediately clears the streak and restores protection.
func TestOpenAIP1M1_PoolModeAPIKeyConsecutive5xxStreakAnd2xxReset(t *testing.T) {
	now := time.Now()
	groupID := int64(9204)
	sessionHash := "m1-pool-5xx-loop"
	contCfg := DefaultOpenAISessionContinuityConfig()
	contCfg.Enabled = true

	for _, advanced := range []bool{false, true} {
		mode := "legacy"
		if advanced {
			mode = "advanced"
		}
		t.Run(mode, func(t *testing.T) {
			poolAPIKey := p1TestAPIKeyAccount(24, 1)
			poolAPIKey.GroupIDs = []int64{groupID}
			poolAPIKey.Extra = map[string]any{"pool_mode": true}
			oauth46 := p1TestOAuthAccountWith7d(46, 2, 10, 10, now)
			oauth46.GroupIDs = []int64{groupID}
			accounts := []Account{poolAPIKey, oauth46}

			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:" + sessionHash: 24}}
			var svc *OpenAIGatewayService
			if advanced {
				svc = newContinuityAdvancedTestService(accounts, cache, contCfg, false)
			} else {
				svc = newContinuityLegacyTestService(accounts, cache, contCfg, true)
			}

			// Request 1: first transient 503 spillover -> preserves sticky #24.
			ctxReq1 := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
			sel1, _, err := svc.SelectAccountWithScheduler(ctxReq1, &groupID, "", sessionHash, "gpt-5.4", map[int64]struct{}{24: {}}, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Equal(t, int64(46), sel1.Account.ID)
			require.True(t, sel1.PreserveStickyBinding, "1st 503 spillover must preserve sticky #24")
			require.Equal(t, int64(24), cache.sessionBindings["openai:"+sessionHash])
			// Repeated check within the SAME logical request (same ctxReq1) must NOT double-count.
			require.True(t, svc.shouldPreserveAPIKeyStickyOn5xxSpillover(ctxReq1, 24, map[int64]struct{}{24: {}}, "gpt-5.4", &oauth46))

			// Request 2 (within 60s, no intervening 2xx on #24): 2nd consecutive 503 spillover
			// must stop preserving sticky so the session migrates cleanly to #46.
			ctxReq2 := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
			sel2, _, err := svc.SelectAccountWithScheduler(ctxReq2, &groupID, "", sessionHash, "gpt-5.4", map[int64]struct{}{24: {}}, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Equal(t, int64(46), sel2.Account.ID)
			require.False(t, sel2.PreserveStickyBinding, "2nd consecutive 503 spillover within 60s must NOT lock onto broken pool API-Key #24")
			require.Equal(t, int64(46), cache.sessionBindings["openai:"+sessionHash], "sticky binding must migrate to healthy #46")

			// Simulate one successful 2xx response on #24 -> streak resets immediately.
			svc.ReportOpenAIAccountScheduleResult(&poolAPIKey, "gpt-5.4", true, nil)
			cache.sessionBindings["openai:"+sessionHash] = 24

			// Request 3: next isolated transient 503 restores sticky preservation.
			ctxReq3 := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
			sel3, _, err := svc.SelectAccountWithScheduler(ctxReq3, &groupID, "", sessionHash, "gpt-5.4", map[int64]struct{}{24: {}}, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Equal(t, int64(46), sel3.Account.ID)
			require.True(t, sel3.PreserveStickyBinding, "after 2xx reset, next transient 503 must preserve sticky #24 again")
			require.Equal(t, int64(24), cache.sessionBindings["openai:"+sessionHash])
		})
	}

	t.Run("tracker_ttl_expiry_and_bounded_capacity", func(t *testing.T) {
		tr := newOpenAIAPIKey5xxSpilloverTracker()
		t0 := time.Now()
		require.True(t, tr.RecordAndAllowPreserve(24, t0))
		require.False(t, tr.RecordAndAllowPreserve(24, t0.Add(30*time.Second)))
		// Sliding TTL: another failure 40s after the 2nd (70s after 1st) still stays blocked.
		require.False(t, tr.RecordAndAllowPreserve(24, t0.Add(70*time.Second)))
		// Quiet gap >= 60s expires the streak.
		require.True(t, tr.RecordAndAllowPreserve(24, t0.Add(131*time.Second)))
		// Explicit reset clears immediately.
		tr.Reset(24)
		require.True(t, tr.RecordAndAllowPreserve(24, t0.Add(132*time.Second)))

		// Bounded capacity: inserting > 4096 distinct account IDs never exceeds cap.
		for id := int64(1); id <= openAIAPIKey5xxSpilloverMaxAccounts+50; id++ {
			tr.RecordAndAllowPreserve(id, t0.Add(time.Duration(id)*time.Millisecond))
		}
		require.LessOrEqual(t, tr.activeCount.Load(), int64(openAIAPIKey5xxSpilloverMaxAccounts))
	})
}

// Regression Test 5 (H-3 + L-1 + L-2): insufficient-balance 502 / 402 is never
// classified as transient 5xx; proxy-stream-quarantined API-Key never preserves
// sticky binding; and this entire file compiles and passes WITHOUT `-tags unit`.
func TestOpenAIP1L1L2_InsufficientBalanceAndProxyStreamQuarantineGuards(t *testing.T) {
	// L-1: OpenAIImagesInsufficientBalanceReason or ClientStatusCode==402 must return false even with 502/503.
	require.False(t, IsOpenAITransient5xxFailoverError(&UpstreamFailoverError{
		StatusCode:       http.StatusBadGateway,
		Reason:           OpenAIImagesInsufficientBalanceReason,
		ClientStatusCode: http.StatusPaymentRequired,
	}))
	require.False(t, IsOpenAITransient5xxFailoverError(&UpstreamFailoverError{
		StatusCode: http.StatusBadGateway,
		Reason:     OpenAIImagesInsufficientBalanceReason,
	}))
	require.False(t, IsOpenAITransient5xxFailoverError(&UpstreamFailoverError{
		StatusCode:       http.StatusServiceUnavailable,
		ClientStatusCode: http.StatusPaymentRequired,
	}))

	// L-2: Proxy-stream-quarantined API-Key #24 must NOT preserve sticky on 503 spillover.
	now := time.Now()
	groupID := int64(9205)
	sessionHash := "l2-proxy-quarantine"
	proxyID := int64(777)

	apiKey24 := p1TestAPIKeyAccount(24, 1)
	apiKey24.GroupIDs = []int64{groupID}
	apiKey24.ProxyID = &proxyID
	oauth46 := p1TestOAuthAccountWith7d(46, 2, 10, 10, now)
	oauth46.GroupIDs = []int64{groupID}

	contCfg := DefaultOpenAISessionContinuityConfig()
	contCfg.Enabled = true

	for _, advanced := range []bool{false, true} {
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:" + sessionHash: 24}}
		var svc *OpenAIGatewayService
		if advanced {
			svc = newContinuityAdvancedTestService([]Account{apiKey24, oauth46}, cache, contCfg, false)
		} else {
			svc = newContinuityLegacyTestService([]Account{apiKey24, oauth46}, cache, contCfg, true)
		}
		svc.cfg.Gateway.OpenAIProxyStreamCircuit.FailureThreshold = 1
		svc.recordOpenAIProxyStreamDisconnect(&apiKey24, errors.New("unexpected EOF"), "req-1")
		require.True(t, svc.isOpenAIProxyStreamQuarantined(context.Background(), &apiKey24))

		ctx := NoteOpenAITransient5xxFailoverAccount(context.Background(), 24)
		sel, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", sessionHash, "gpt-5.4", map[int64]struct{}{24: {}}, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(46), sel.Account.ID)
		require.False(t, sel.PreserveStickyBinding, "advanced=%v: proxy-stream-quarantined API-Key must NOT preserve sticky binding", advanced)
		require.Equal(t, int64(46), cache.sessionBindings["openai:"+sessionHash])
	}
}

