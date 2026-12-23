package service

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func continuityTestOAuthAccount(id int64, priority int, used5hPercent float64, now time.Time) Account {
	return Account{
		ID:          id,
		Name:        fmt.Sprintf("oauth-%d", id),
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    priority,
		Concurrency: 2,
		Extra: map[string]any{
			"codex_5h_used_percent":  used5hPercent,
			"codex_5h_reset_at":      now.Add(2 * time.Hour).UTC().Format(time.RFC3339),
			"codex_usage_updated_at": now.Add(-5 * time.Minute).UTC().Format(time.RFC3339),
		},
	}
}

func continuityTestAPIKeyAccount(id int64, priority int) Account {
	return Account{
		ID:          id,
		Name:        fmt.Sprintf("apikey-%d", id),
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    priority,
		Concurrency: 5,
	}
}

func newContinuityAdvancedTestService(
	accounts []Account,
	cache *schedulerTestGatewayCache,
	continuityCfg config.GatewayOpenAISessionContinuityConfig,
	stickyWeighted bool,
) *OpenAIGatewayService {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()

	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.LBTopK = 7
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Priority = 1.0
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Load = 1.0
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Queue = 0.7
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.ErrorRate = 0.8
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.TTFT = 0.5
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.PreviousResponse = 5.0
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.SessionSticky = 3.0
	cfg.Gateway.OpenAISessionContinuity = continuityCfg

	settingValues := map[string]string{
		openAIAdvancedSchedulerSettingKey: "true",
	}
	if stickyWeighted {
		settingValues[SettingKeyOpenAIAdvancedSchedulerStickyWeightedEnabled] = "true"
	}
	settingSvc := &SettingService{
		settingRepo: &openAIAdvancedSchedulerSettingRepoStub{values: settingValues},
	}
	rateLimitSvc := &RateLimitService{
		settingService: settingSvc,
		cfg:            cfg,
	}
	return &OpenAIGatewayService{
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
		cache:              cache,
		cfg:                cfg,
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
		rateLimitService:   rateLimitSvc,
	}
}

func newContinuityLegacyTestService(
	accounts []Account,
	cache *schedulerTestGatewayCache,
	continuityCfg config.GatewayOpenAISessionContinuityConfig,
	loadBatchEnabled bool,
) *OpenAIGatewayService {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()

	cfg := &config.Config{}
	cfg.Gateway.Scheduling.LoadBatchEnabled = loadBatchEnabled
	cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
	cfg.Gateway.Scheduling.StickySessionWaitTimeout = 5 * time.Second
	cfg.Gateway.Scheduling.FallbackWaitTimeout = 5 * time.Second
	cfg.Gateway.Scheduling.FallbackMaxWaiting = 10
	cfg.Gateway.OpenAISessionContinuity = continuityCfg

	return &OpenAIGatewayService{
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
		cache:              cache,
		cfg:                cfg,
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
	}
}

func TestSessionContinuity_WorkloadClassifier(t *testing.T) {
	cfg := DefaultOpenAISessionContinuityConfig()

	t.Run("require_compact triggers heavy", func(t *testing.T) {
		p := ClassifyOpenAIWorkload([]byte(`{"model":"gpt-5.4","input":"hi"}`), cfg, "", true)
		require.Equal(t, OpenAIWorkloadHeavy, p.Class)
		require.True(t, p.RequireCompact)
		require.Equal(t, "require_compact", p.Reason)
	})

	t.Run("explicit previous_response_id arg triggers heavy", func(t *testing.T) {
		p := ClassifyOpenAIWorkload([]byte(`{"model":"gpt-5.4","input":"hi"}`), cfg, "resp_abc123", false)
		require.Equal(t, OpenAIWorkloadHeavy, p.Class)
		require.Equal(t, "previous_response_id", p.Reason)
	})

	t.Run("body previous_response_id including WS envelope triggers heavy", func(t *testing.T) {
		wsBody := []byte(`{"type":"response.create","response":{"model":"gpt-5.4","previous_response_id":"resp_ws_1","input":"ok"}}`)
		p := ClassifyOpenAIWorkload(wsBody, cfg, "", false)
		require.Equal(t, OpenAIWorkloadHeavy, p.Class)
		require.Equal(t, "previous_response_id", p.Reason)
	})

	t.Run("large input bytes triggers heavy", func(t *testing.T) {
		large := []byte(`{"model":"gpt-5.4","input":"` + strings.Repeat("a", cfg.HeavyInputBytesThreshold) + `"}`)
		p := ClassifyOpenAIWorkload(large, cfg, "", false)
		require.Equal(t, OpenAIWorkloadHeavy, p.Class)
		require.Equal(t, "input_bytes", p.Reason)
		require.GreaterOrEqual(t, p.InputBytes, cfg.HeavyInputBytesThreshold)
	})

	t.Run("tools count at threshold triggers heavy while below stays light", func(t *testing.T) {
		fourTools := []byte(`{"model":"gpt-5.4","tools":[{"name":"a"},{"name":"b"},{"name":"c"},{"name":"d"}],"input":"hi"}`)
		pHeavy := ClassifyOpenAIWorkload(fourTools, cfg, "", false)
		require.Equal(t, OpenAIWorkloadHeavy, pHeavy.Class)
		require.Equal(t, 4, pHeavy.ToolCount)
		require.Equal(t, "tools", pHeavy.Reason)

		threeTools := []byte(`{"model":"gpt-5.4","tools":[{"name":"a"},{"name":"b"},{"name":"c"}],"input":"hi"}`)
		pLight := ClassifyOpenAIWorkload(threeTools, cfg, "", false)
		require.Equal(t, OpenAIWorkloadLight, pLight.Class)
		require.Equal(t, 3, pLight.ToolCount)
		require.Equal(t, "light", pLight.Reason)
	})

	t.Run("input reasoning or compaction items trigger heavy", func(t *testing.T) {
		for _, itemType := range []string{"reasoning", "compaction", "compaction_summary", "compaction_trigger"} {
			body := []byte(fmt.Sprintf(`{"model":"gpt-5.4","input":[{"type":"message","role":"user"},{"type":%q,"encrypted_content":"abc"}]}`, itemType))
			p := ClassifyOpenAIWorkload(body, cfg, "", false)
			require.Equal(t, OpenAIWorkloadHeavy, p.Class, "itemType=%s", itemType)
			require.True(t, p.HasReasoningOrComp)
			require.Equal(t, "reasoning_history", p.Reason)
		}
	})

	t.Run("anthropic messages extended thinking and output_config effort trigger heavy", func(t *testing.T) {
		enabledThinking := []byte(`{"model":"claude-opus-4","thinking":{"type":"enabled","budget_tokens":8192},"messages":[{"role":"user","content":"hi"}]}`)
		pEnabled := ClassifyOpenAIWorkload(enabledThinking, cfg, "", false)
		require.Equal(t, OpenAIWorkloadHeavy, pEnabled.Class)
		require.Equal(t, "thinking", pEnabled.Reason)

		adaptiveThinking := []byte(`{"model":"claude-opus-4","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`)
		pAdaptive := ClassifyOpenAIWorkload(adaptiveThinking, cfg, "", false)
		require.Equal(t, OpenAIWorkloadHeavy, pAdaptive.Class)
		require.Equal(t, "thinking", pAdaptive.Reason)

		disabledThinking := []byte(`{"model":"claude-opus-4","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`)
		require.Equal(t, OpenAIWorkloadLight, ClassifyOpenAIWorkload(disabledThinking, cfg, "", false).Class)

		smallOutputEffort := []byte(`{"model":"claude-opus-4","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`)
		require.Equal(t, OpenAIWorkloadLight, ClassifyOpenAIWorkload(smallOutputEffort, cfg, "", false).Class)

		for _, effort := range []string{"high", "max"} {
			largeOutputEffort := []byte(fmt.Sprintf(`{"model":"claude-opus-4","output_config":{"effort":%q},"messages":[{"role":"user","content":"%s"}]}`, effort, strings.Repeat("y", 5000)))
			p := ClassifyOpenAIWorkload(largeOutputEffort, cfg, "", false)
			require.Equal(t, OpenAIWorkloadHeavy, p.Class, "effort=%s", effort)
			require.Equal(t, "high_reasoning_effort", p.Reason)
		}

		for _, blockType := range []string{"thinking", "redacted_thinking"} {
			msgThinking := []byte(fmt.Sprintf(`{"model":"claude-opus-4","messages":[{"role":"assistant","content":[{"type":%q,"thinking":"chain"},{"type":"text","text":"ok"}]}]}`, blockType))
			p := ClassifyOpenAIWorkload(msgThinking, cfg, "", false)
			require.Equal(t, OpenAIWorkloadHeavy, p.Class, "blockType=%s", blockType)
			require.True(t, p.HasReasoningOrComp)
			require.Equal(t, "reasoning_history", p.Reason)
		}
	})

	t.Run("large body safety when HeavyInputBytesThreshold is disabled", func(t *testing.T) {
		noBytesCfg := cfg
		noBytesCfg.HeavyInputBytesThreshold = 0
		giantBase64 := strings.Repeat("A", 600*1024)

		// Giant base64 payload without top-level heavy markers skips deep array traversal cleanly.
		giantLight := []byte(`{"model":"claude-opus-4","messages":[{"role":"user","content":[{"type":"image","data":"` + giantBase64 + `"},{"type":"thinking","thinking":"deep"}]}]}`)
		pLight := ClassifyOpenAIWorkload(giantLight, noBytesCfg, "", false)
		require.Equal(t, OpenAIWorkloadLight, pLight.Class)
		require.False(t, pLight.HasReasoningOrComp)

		// Top-level thinking/tools still classify as Heavy even on giant bodies.
		giantHeavyThinking := []byte(`{"model":"claude-opus-4","messages":[{"role":"user","content":"` + giantBase64 + `"}],"thinking":{"type":"enabled","budget_tokens":4096}}`)
		pHeavyThinking := ClassifyOpenAIWorkload(giantHeavyThinking, noBytesCfg, "", false)
		require.Equal(t, OpenAIWorkloadHeavy, pHeavyThinking.Class)
		require.Equal(t, "thinking", pHeavyThinking.Reason)

		giantHeavyTools := []byte(`{"model":"gpt-5.4","input":"` + giantBase64 + `","tools":[{"name":"a"},{"name":"b"},{"name":"c"},{"name":"d"}]}`)
		pHeavyTools := ClassifyOpenAIWorkload(giantHeavyTools, noBytesCfg, "", false)
		require.Equal(t, OpenAIWorkloadHeavy, pHeavyTools.Class)
		require.Equal(t, 4, pHeavyTools.ToolCount)
		require.Equal(t, "tools", pHeavyTools.Reason)
	})

	t.Run("high/xhigh reasoning effort requires >= 4096 bytes", func(t *testing.T) {
		smallHigh := []byte(`{"model":"gpt-5.4","reasoning":{"effort":"HIGH"},"input":"short"}`)
		require.Equal(t, OpenAIWorkloadLight, ClassifyOpenAIWorkload(smallHigh, cfg, "", false).Class)

		mediumLarge := []byte(`{"model":"gpt-5.4","reasoning":{"effort":"medium"},"input":"` + strings.Repeat("x", 5000) + `"}`)
		require.Equal(t, OpenAIWorkloadLight, ClassifyOpenAIWorkload(mediumLarge, cfg, "", false).Class)

		largeHigh := []byte(`{"model":"gpt-5.4","reasoning":{"effort":"High"},"input":"` + strings.Repeat("x", 5000) + `"}`)
		pHigh := ClassifyOpenAIWorkload(largeHigh, cfg, "", false)
		require.Equal(t, OpenAIWorkloadHeavy, pHigh.Class)
		require.Equal(t, "high_reasoning_effort", pHigh.Reason)

		largeXHigh := []byte(`{"model":"gpt-5.4","reasoning":{"effort":"xhigh"},"input":"` + strings.Repeat("x", 5000) + `"}`)
		pXHigh := ClassifyOpenAIWorkload(largeXHigh, cfg, "", false)
		require.Equal(t, OpenAIWorkloadHeavy, pXHigh.Class)
		require.Equal(t, "high_reasoning_effort", pXHigh.Reason)
	})

	t.Run("empty or short prompt classifies as light and round-trips via context", func(t *testing.T) {
		require.Equal(t, OpenAIWorkloadLight, ClassifyOpenAIWorkload(nil, cfg, "", false).Class)
		p := ClassifyOpenAIWorkload([]byte(`{"model":"gpt-5.4","input":"hello"}`), cfg, "", false)
		require.Equal(t, OpenAIWorkloadLight, p.Class)

		ctx := WithOpenAIWorkloadClassification(context.Background(), p)
		require.Equal(t, p, OpenAIWorkloadFromContext(ctx))
		require.Equal(t, OpenAIWorkloadUnknown, OpenAIWorkloadFromContext(context.Background()).Class)
	})
}

func TestSessionContinuity_QuotaDrainStatus(t *testing.T) {
	now := time.Now().UTC()
	ctxWithHard65 := withOpenAIQuotaAutoPauseSettings(context.Background(), OpsOpenAIAccountQuotaAutoPauseSettings{
		DefaultThreshold5h: 0.65,
		DefaultThreshold7d: 0.85,
	})

	t.Run("fresh vs draining OAuth account", func(t *testing.T) {
		fresh := continuityTestOAuthAccount(1, 50, 15, now)
		draining, util, ok := openAIQuotaDrainStatus(ctxWithHard65, &fresh, 0.40, now)
		require.True(t, ok)
		require.False(t, draining)
		require.InDelta(t, 0.15, util, 1e-9)

		drain := continuityTestOAuthAccount(2, 50, 40, now)
		draining, util, ok = openAIQuotaDrainStatus(ctxWithHard65, &drain, 0.40, now)
		require.True(t, ok)
		require.True(t, draining)
		require.InDelta(t, 0.40, util, 1e-9)
	})

	t.Run("API key, stale, reset, missing, disabled threshold, and hardStop<=softDrain return false", func(t *testing.T) {
		apiKey := continuityTestAPIKeyAccount(3, 100)
		draining, util, ok := openAIQuotaDrainStatus(ctxWithHard65, &apiKey, 0.40, now)
		require.False(t, ok)
		require.False(t, draining)
		require.Equal(t, 0.0, util)

		// Reset window
		resetAcc := continuityTestOAuthAccount(4, 50, 55, now)
		resetAcc.Extra["codex_5h_reset_at"] = now.Add(-1 * time.Minute).Format(time.RFC3339)
		draining, _, ok = openAIQuotaDrainStatus(ctxWithHard65, &resetAcc, 0.40, now)
		require.False(t, ok)
		require.False(t, draining)

		// Stale snapshot (>2h) with no future reset_at
		staleAcc := continuityTestOAuthAccount(5, 50, 55, now)
		delete(staleAcc.Extra, "codex_5h_reset_at")
		staleAcc.Extra["codex_usage_updated_at"] = now.Add(-3 * time.Hour).Format(time.RFC3339)
		draining, _, ok = openAIQuotaDrainStatus(ctxWithHard65, &staleAcc, 0.40, now)
		require.False(t, ok)
		require.False(t, draining)

		// Invalid/disabled softDrain thresholds
		validDrain := continuityTestOAuthAccount(6, 50, 55, now)
		for _, bad := range []float64{0, -0.1, 1.0, 1.2, math.NaN(), math.Inf(1)} {
			draining, _, ok = openAIQuotaDrainStatus(ctxWithHard65, &validDrain, bad, now)
			require.False(t, ok, "softDrain=%v", bad)
			require.False(t, draining)
		}

		// Misconfigured per-account hardStop <= softDrain
		misconfigured := continuityTestOAuthAccount(7, 50, 55, now)
		misconfigured.Extra["auto_pause_5h_threshold"] = 0.35
		draining, _, ok = openAIQuotaDrainStatus(ctxWithHard65, &misconfigured, 0.40, now)
		require.False(t, ok)
		require.False(t, draining)
	})
}

func TestSessionContinuity_ActiveHeavySessionTracker(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ttl := 15 * time.Minute

	t.Run("self-exclusion and sliding TTL expiry", func(t *testing.T) {
		tracker := newOpenAIActiveHeavySessionTracker(16, 8)
		tracker.Touch(10, "sess-a", ttl, now)
		tracker.Touch(10, "sess-b", ttl, now.Add(5*time.Minute))

		require.Equal(t, 1, tracker.CountExcluding(10, "sess-a", now.Add(6*time.Minute)))
		require.Equal(t, 2, tracker.CountExcluding(10, "sess-c", now.Add(6*time.Minute)))

		// Refresh sess-a at +10m so it expires at +25m; sess-b expires at +20m.
		tracker.Touch(10, "sess-a", ttl, now.Add(10*time.Minute))
		require.Equal(t, 1, tracker.CountExcluding(10, "sess-c", now.Add(21*time.Minute)))
		require.Equal(t, 0, tracker.CountExcluding(10, "sess-a", now.Add(21*time.Minute)))

		// After +25m both expired.
		require.Equal(t, 0, tracker.CountExcluding(10, "sess-c", now.Add(25*time.Minute)))
		accts, active := tracker.SnapshotActiveCounts(now.Add(25 * time.Minute))
		require.Equal(t, 0, accts)
		require.Equal(t, 0, active)
	})

	t.Run("bounded memory caps enforced", func(t *testing.T) {
		tracker := newOpenAIActiveHeavySessionTracker(3, 2)
		for accID := int64(1); accID <= 10; accID++ {
			for s := 0; s < 5; s++ {
				tracker.Touch(accID, fmt.Sprintf("s-%d-%d", accID, s), ttl, now.Add(time.Duration(accID*10+int64(s))*time.Second))
			}
		}
		accts, active := tracker.SnapshotActiveCounts(now.Add(2 * time.Minute))
		require.LessOrEqual(t, accts, 3)
		require.LessOrEqual(t, active, 6)
	})

	t.Run("concurrent goroutine safety", func(t *testing.T) {
		tracker := newOpenAIActiveHeavySessionTracker(32, 16)
		var wg sync.WaitGroup
		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for i := 0; i < 100; i++ {
					accID := int64((worker+i)%10 + 1)
					hash := fmt.Sprintf("w%d-s%d", worker, i%8)
					ts := now.Add(time.Duration(i) * time.Second)
					tracker.Touch(accID, hash, ttl, ts)
					_ = tracker.CountExcluding(accID, hash, ts)
					_, _ = tracker.SnapshotActiveCounts(ts)
				}
			}(g)
		}
		wg.Wait()
		accts, active := tracker.SnapshotActiveCounts(now.Add(100 * time.Second))
		require.Greater(t, accts, 0)
		require.Greater(t, active, 0)
	})
}

func TestSessionContinuity_DisabledZeroRegressionAndPassiveBaseline(t *testing.T) {
	now := time.Now().UTC()

	// Verify exact zero-value OpenAIAccountSchedulerMetricsSnapshot compatibility when advanced scheduler is off.
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	zeroSvc := &OpenAIGatewayService{}
	zeroSvc.RecordOpenAIAccountSwitch()
	require.Equal(t, OpenAIAccountSchedulerMetricsSnapshot{}, zeroSvc.SnapshotOpenAIAccountSchedulerMetrics())
	require.Equal(t, int64(1), zeroSvc.SnapshotOpenAISessionContinuityMetrics().FailoverSwitchTotal)

	// Legacy path with enabled=false: draining account (never used) still beats fresh account (recently used)
	// via standard upstream LRU ordering, while passive metrics STILL observe the selection and drain state!
	recent := now.Add(-1 * time.Minute)
	drainingAcc := continuityTestOAuthAccount(101, 50, 55, now) // LastUsedAt == nil (preferred by upstream LRU)
	freshAcc := continuityTestOAuthAccount(102, 50, 10, now)
	freshAcc.LastUsedAt = &recent

	disabledCfg := DefaultOpenAISessionContinuityConfig()
	disabledCfg.Enabled = false

	cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
	svc := newContinuityLegacyTestService([]Account{drainingAcc, freshAcc}, cache, disabledCfg, false)

	heavyCtx := WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{
		Class:  OpenAIWorkloadHeavy,
		Reason: "input_bytes",
	})
	selection, decision, err := svc.SelectAccountWithScheduler(
		heavyCtx, nil, "", "sess-disabled-1", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false,
	)
	require.NoError(t, err)
	require.NotNil(t, selection)
	// Upstream LRU picks never-used account 101 even though it's draining (55%) because continuity is disabled.
	require.Equal(t, int64(101), selection.Account.ID)
	require.True(t, decision.SelectedAccountDraining)
	require.Equal(t, OpenAIWorkloadHeavy, decision.WorkloadClass)

	// Passive baseline metrics recorded even while enabled=false!
	snap := svc.SnapshotOpenAISessionContinuityMetrics()
	require.False(t, snap.Enabled)
	require.Equal(t, int64(1), snap.TotalOpenAISelections)
	require.Equal(t, int64(1), snap.HeavyRequestsTotal)
	require.Equal(t, int64(1), snap.DrainSelectHeavyFallbackTotal)
}

func TestSessionContinuity_AdvancedScheduler(t *testing.T) {
	now := time.Now().UTC()
	ctxBase := withOpenAIQuotaAutoPauseSettings(context.Background(), OpsOpenAIAccountQuotaAutoPauseSettings{
		DefaultThreshold5h: 0.65,
		DefaultThreshold7d: 0.85,
	})
	heavyCtx := WithOpenAIWorkloadClassification(ctxBase, OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "tools"})
	lightCtx := WithOpenAIWorkloadClassification(ctxBase, OpenAIWorkloadProfile{Class: OpenAIWorkloadLight, Reason: "light"})

	enabledCfg := DefaultOpenAISessionContinuityConfig()
	enabledCfg.Enabled = true

	t.Run("new heavy skips draining for fresh; new light harvests draining", func(t *testing.T) {
		draining := continuityTestOAuthAccount(1, 50, 50, now)
		fresh := continuityTestOAuthAccount(2, 50, 10, now)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
		svc := newContinuityAdvancedTestService([]Account{draining, fresh}, cache, enabledCfg, false)

		// New Heavy -> picks Fresh (2)
		selHeavy, decHeavy, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-heavy-1", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(2), selHeavy.Account.ID)
		require.False(t, decHeavy.SelectedAccountDraining)
		require.False(t, decHeavy.MidwaySwitch)

		// New Light -> picks Draining (1) to harvest fragment quota
		selLight, decLight, err := svc.SelectAccountWithScheduler(lightCtx, nil, "", "sess-light-1", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(1), selLight.Account.ID)
		require.True(t, decLight.SelectedAccountDraining)

		snap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.True(t, snap.Enabled)
		require.Equal(t, int64(2), snap.TotalOpenAISelections)
		require.Equal(t, int64(1), snap.HeavyRequestsTotal)
		require.Equal(t, int64(1), snap.LightRequestsTotal)
		require.Equal(t, int64(1), snap.DrainSelectLightTotal)
	})

	t.Run("sticky stays on draining up to hard-stop then switches cleanly with midway_switch metric", func(t *testing.T) {
		draining := continuityTestOAuthAccount(10, 50, 55, now) // draining (55% < 65% hard-stop)
		fresh := continuityTestOAuthAccount(11, 50, 10, now)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:sess-sticky-1": 10}}
		svc := newContinuityAdvancedTestService([]Account{draining, fresh}, cache, enabledCfg, false)

		// Turn 1: Sticky stays on Draining account 10
		sel1, dec1, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-sticky-1", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(10), sel1.Account.ID)
		require.True(t, dec1.StickySessionHit)
		require.True(t, dec1.SelectedAccountDraining)
		require.False(t, dec1.MidwaySwitch)

		// Account 10 crosses hard-stop (66% >= 65%)
		hardPaused := continuityTestOAuthAccount(10, 50, 66, now)
		svc.accountRepo = schedulerTestOpenAIAccountRepo{accounts: []Account{hardPaused, fresh}}

		// Turn 2: Sticky hard-paused -> seamless switch to Fresh account 11
		sel2, dec2, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-sticky-1", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(11), sel2.Account.ID)
		require.False(t, dec2.StickySessionHit)
		require.True(t, dec2.MidwaySwitch)
		require.Equal(t, int64(10), dec2.PreviousStickyAccountID)

		snap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.Equal(t, int64(2), snap.ExistingStickyAttempts)
		require.Equal(t, int64(1), snap.MidwaySwitchTotal)
		require.InDelta(t, 0.5, snap.SessionMidwaySwitchRate, 1e-9)
		require.Equal(t, int64(1), snap.DrainSelectStickyTotal)
	})

	t.Run("all draining overflows to lowest 5h with zero 503 and respects priority band over API key", func(t *testing.T) {
		drainHigh := continuityTestOAuthAccount(20, 50, 58, now)
		drainLow := continuityTestOAuthAccount(21, 50, 42, now)
		drainMid := continuityTestOAuthAccount(22, 50, 50, now)
		emergencyAPIKey := continuityTestAPIKeyAccount(24, 100) // lower priority (100 > 50)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
		svc := newContinuityAdvancedTestService([]Account{drainHigh, emergencyAPIKey, drainMid, drainLow}, cache, enabledCfg, false)

		sel, dec, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-overflow-1", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		// Draining OAuth at priority 50 strictly beats Fresh API Key at priority 100, and lowest 5h (42%) wins!
		require.Equal(t, int64(21), sel.Account.ID)
		require.True(t, dec.SelectedAccountDraining)

		snap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.Equal(t, int64(1), snap.DrainSelectHeavyFallbackTotal)
	})

	t.Run("max_active_heavy_sessions spreads concurrent heavy sessions across fresh accounts", func(t *testing.T) {
		freshA := continuityTestOAuthAccount(30, 50, 10, now)
		freshB := continuityTestOAuthAccount(31, 50, 15, now)
		drainingC := continuityTestOAuthAccount(32, 50, 50, now)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
		svc := newContinuityAdvancedTestService([]Account{freshA, freshB, drainingC}, cache, enabledCfg, false)

		// Pre-occupy freshA with heavy session S1
		svc.continuityCoordinator().touchHeavySession(30, "sess-s1", enabledCfg, now)

		// New Heavy session S2 must skip Fresh-Busy (30) and pick Fresh-Runway (31)
		selS2, _, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-s2", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(31), selS2.Account.ID)

		// Now both 30 and 31 are Fresh-Busy (activeHeavy=1). Heavy session S3 overflows to Fresh-Busy (30 or 31), NEVER Draining (32) and NEVER 503!
		selS3, _, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-s3", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Contains(t, []int64{30, 31}, selS3.Account.ID)
	})

	t.Run("sticky weighted preserves sticky account even when draining", func(t *testing.T) {
		draining := continuityTestOAuthAccount(40, 50, 52, now)
		fresh := continuityTestOAuthAccount(41, 50, 10, now)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:sess-sw-1": 40}}
		svc := newContinuityAdvancedTestService([]Account{draining, fresh}, cache, enabledCfg, true)

		sel, dec, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-sw-1", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(40), sel.Account.ID)
		require.True(t, dec.StickySessionHit)
		require.False(t, dec.MidwaySwitch)
	})
}

func TestSessionContinuity_LegacyScheduler(t *testing.T) {
	now := time.Now().UTC()
	ctxBase := withOpenAIQuotaAutoPauseSettings(context.Background(), OpsOpenAIAccountQuotaAutoPauseSettings{
		DefaultThreshold5h: 0.65,
		DefaultThreshold7d: 0.85,
	})
	heavyCtx := WithOpenAIWorkloadClassification(ctxBase, OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "input_bytes"})
	lightCtx := WithOpenAIWorkloadClassification(ctxBase, OpenAIWorkloadProfile{Class: OpenAIWorkloadLight, Reason: "light"})

	enabledCfg := DefaultOpenAISessionContinuityConfig()
	enabledCfg.Enabled = true

	for _, loadBatch := range []bool{true, false} {
		modeName := fmt.Sprintf("load_batch=%v", loadBatch)
		t.Run(modeName, func(t *testing.T) {
			t.Run("new heavy picks fresh; new light harvests draining; sticky stays on draining until hard-stop", func(t *testing.T) {
				recent := now.Add(-1 * time.Minute)
				draining := continuityTestOAuthAccount(50, 50, 50, now) // LastUsedAt == nil
				fresh := continuityTestOAuthAccount(51, 50, 10, now)
				fresh.LastUsedAt = &recent // Would lose under plain LRU, MUST win for Heavy under continuity!

				cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:sess-legacy-sticky": 50}}
				svc := newContinuityLegacyTestService([]Account{draining, fresh}, cache, enabledCfg, loadBatch)

				// 1. Existing sticky session stays on Draining (50)
				selSticky, decSticky, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-legacy-sticky", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
				require.NoError(t, err)
				require.Equal(t, int64(50), selSticky.Account.ID)
				require.True(t, decSticky.StickySessionHit)
				require.True(t, decSticky.SelectedAccountDraining)
				require.False(t, decSticky.MidwaySwitch)

				// 2. New Heavy session skips Draining (50) and picks Fresh (51)
				selHeavy, decHeavy, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-legacy-new-heavy", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
				require.NoError(t, err)
				require.Equal(t, int64(51), selHeavy.Account.ID)
				require.False(t, decHeavy.SelectedAccountDraining)

				// 3. New Light session prefers Draining (50) over Fresh (51)
				selLight, decLight, err := svc.SelectAccountWithScheduler(lightCtx, nil, "", "sess-legacy-new-light", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
				require.NoError(t, err)
				require.Equal(t, int64(50), selLight.Account.ID)
				require.True(t, decLight.SelectedAccountDraining)

				// 4. Hard-pause account 50 (66% >= 65%) -> sticky switches to 51 and records midway_switch
				hardPaused := continuityTestOAuthAccount(50, 50, 66, now)
				svc.accountRepo = schedulerTestOpenAIAccountRepo{accounts: []Account{hardPaused, fresh}}
				selSwitched, decSwitched, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-legacy-sticky", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
				require.NoError(t, err)
				require.Equal(t, int64(51), selSwitched.Account.ID)
				require.True(t, decSwitched.MidwaySwitch)
				require.Equal(t, int64(50), decSwitched.PreviousStickyAccountID)
			})

			t.Run("all draining picks lowest 5h and preserves priority band over API key", func(t *testing.T) {
				drain58 := continuityTestOAuthAccount(60, 50, 58, now)
				drain42 := continuityTestOAuthAccount(61, 50, 42, now)
				apiKey := continuityTestAPIKeyAccount(62, 100)
				cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
				svc := newContinuityLegacyTestService([]Account{drain58, apiKey, drain42}, cache, enabledCfg, loadBatch)

				sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, nil, "sess-legacy-overflow", "gpt-5.4", nil)
				require.NoError(t, err)
				require.Equal(t, int64(61), sel.Account.ID)
			})

			t.Run("max_active_heavy_sessions spreads concurrent heavy sessions across fresh accounts", func(t *testing.T) {
				freshA := continuityTestOAuthAccount(70, 50, 10, now)
				freshB := continuityTestOAuthAccount(71, 50, 15, now)
				recent := now.Add(-1 * time.Minute)
				freshB.LastUsedAt = &recent
				cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
				svc := newContinuityLegacyTestService([]Account{freshA, freshB}, cache, enabledCfg, loadBatch)

				svc.continuityCoordinator().touchHeavySession(70, "sess-busy-1", enabledCfg, now)

				sel, err := svc.SelectAccountWithLoadAwareness(heavyCtx, nil, "sess-busy-2", "gpt-5.4", nil)
				require.NoError(t, err)
				require.Equal(t, int64(71), sel.Account.ID)
			})
		})
	}
}

func TestSessionContinuity_MetricsAndPrometheusRendering(t *testing.T) {
	now := time.Now().UTC()
	cfg := DefaultOpenAISessionContinuityConfig()
	cfg.Enabled = true

	draining := continuityTestOAuthAccount(80, 50, 50, now)
	fresh := continuityTestOAuthAccount(81, 50, 10, now)
	cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:sess-m1": 80}}
	svc := newContinuityAdvancedTestService([]Account{draining, fresh}, cache, cfg, false)

	ctxBase := withOpenAIQuotaAutoPauseSettings(context.Background(), OpsOpenAIAccountQuotaAutoPauseSettings{
		DefaultThreshold5h: 0.65,
	})
	heavyCtx := WithOpenAIWorkloadClassification(ctxBase, OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "tools"})
	lightCtx := WithOpenAIWorkloadClassification(ctxBase, OpenAIWorkloadProfile{Class: OpenAIWorkloadLight, Reason: "light"})

	// 1. Sticky hit on draining (80)
	_, _, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-m1", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)

	// 2. Light request harvests draining (80)
	_, _, err = svc.SelectAccountWithScheduler(lightCtx, nil, "", "sess-m2", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)

	// 3. Hard-pause 80 -> sticky switch to 81
	svc.accountRepo = schedulerTestOpenAIAccountRepo{accounts: []Account{continuityTestOAuthAccount(80, 50, 70, now), fresh}}
	_, dec, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-m1", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.True(t, dec.MidwaySwitch)

	// 4. Record cold-start tokens, drain tokens, failover switch, and encrypted strip via lineage stripper
	svc.RecordOpenAISwitchColdStartTokens(42000)
	svc.RecordOpenAISwitchColdStartTokens(-50) // clamped to 0
	svc.RecordOpenAIDrainTokens(1500)
	svc.RecordOpenAIAccountSwitch()

	payload := []byte(`{"model":"gpt-5.4","input":[{"type":"reasoning","encrypted_content":"enc-secret-1"},{"type":"compaction","encrypted_content":"enc-secret-2"}]}`)
	digests := collectOpenAIEncryptedContentDigestsRaw(payload)
	invalidSet := make(map[string]struct{}, len(digests))
	for _, d := range digests {
		invalidSet[d] = struct{}{}
	}
	_, stripped := svc.stripSessionInvalidEncryptedContentLogged(payload, invalidSet, "test_strip", 81, 1)
	require.Equal(t, 2, stripped)

	snap := svc.SnapshotOpenAISessionContinuityMetrics()
	require.True(t, snap.Enabled)
	require.Equal(t, int64(3), snap.TotalOpenAISelections)
	require.Equal(t, int64(2), snap.ExistingStickyAttempts)
	require.Equal(t, int64(1), snap.MidwaySwitchTotal)
	require.Equal(t, int64(1), snap.FailoverSwitchTotal)
	require.InDelta(t, 0.5, snap.SessionMidwaySwitchRate, 1e-9)
	require.Equal(t, int64(42000), snap.CacheColdStartTokensOnSwitch)
	require.Equal(t, int64(2), snap.SwitchObservedResponses)
	require.Equal(t, int64(1), snap.EncryptedStripEventsTotal)
	require.Equal(t, int64(2), snap.EncryptedStripItemsTotal)
	require.InDelta(t, 1.0/3.0, snap.EncryptedContentStripRate, 1e-9)
	require.Equal(t, int64(1), snap.DrainSelectStickyTotal)
	require.Equal(t, int64(1), snap.DrainSelectLightTotal)
	require.Equal(t, int64(0), snap.DrainSelectHeavyFallbackTotal)
	require.Equal(t, int64(1500), snap.DrainCompletedTokens)
	require.Equal(t, int64(2), snap.HeavyRequestsTotal)
	require.Equal(t, int64(1), snap.LightRequestsTotal)
	// Switching sess-m1 from account 80 -> 81 releases the abandoned slot on 80.
	require.Equal(t, 1, snap.TrackedHeavyAccounts)
	require.Equal(t, 1, snap.ActiveHeavySessions)
	require.Equal(t, 0, svc.continuityCoordinator().tracker.CountExcluding(80, "", time.Now()))
	require.Equal(t, 1, svc.continuityCoordinator().tracker.CountExcluding(81, "other-sess", time.Now()))

	prom := snap.RenderPrometheus()
	require.Contains(t, prom, "sub2api_openai_session_continuity_enabled 1\n")
	require.Contains(t, prom, "sub2api_openai_session_continuity_session_midway_switch_rate 0.5\n")
	require.Contains(t, prom, "sub2api_openai_session_continuity_cache_cold_start_tokens_on_switch_total 42000\n")
	require.Contains(t, prom, "sub2api_openai_session_continuity_encrypted_strip_events_total 1\n")
	require.Contains(t, prom, "sub2api_openai_session_continuity_encrypted_strip_items_total 2\n")
	require.Contains(t, prom, `sub2api_openai_session_continuity_drain_select_total{kind="light"} 1`+"\n")
	require.Contains(t, prom, `sub2api_openai_session_continuity_drain_select_total{kind="sticky"} 1`+"\n")
	require.Contains(t, prom, "sub2api_openai_session_continuity_drain_completed_tokens_total 1500\n")
	require.Contains(t, prom, `sub2api_openai_session_continuity_workload_requests_total{class="heavy"} 2`+"\n")
	require.True(t, strings.HasSuffix(prom, "\n"))
}

func assertHeavyTrackerReverseIndexConsistent(t *testing.T, tracker *openAIActiveHeavySessionTracker) {
	t.Helper()
	tracker.mu.RLock()
	defer tracker.mu.RUnlock()
	totalInAccounts := 0
	for accID, sessions := range tracker.accounts {
		require.NotEmpty(t, sessions, "empty account map must be deleted")
		for hash := range sessions {
			totalInAccounts++
			owner, ok := tracker.sessionAccount[hash]
			require.True(t, ok, "reverse index missing hash=%s", hash)
			require.Equal(t, accID, owner, "reverse index owner mismatch for hash=%s", hash)
		}
	}
	require.Equal(t, totalInAccounts, len(tracker.sessionAccount), "reverse index must match total tracked sessions")
}

func TestSessionContinuity_H1_MultiAttemptFailoverState(t *testing.T) {
	now := time.Now().UTC()
	cfg := DefaultOpenAISessionContinuityConfig()
	cfg.Enabled = true

	t.Run("brand-new session hitting 429 on attempt 1 then succeeding on account B records zero midway switch and zero cold start", func(t *testing.T) {
		accA := continuityTestOAuthAccount(101, 50, 10, now)
		accB := continuityTestOAuthAccount(102, 50, 15, now)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
		svc := newContinuityAdvancedTestService([]Account{accA, accB}, cache, cfg, false)

		reqCtx := WithOpenAIRequestContinuityState(
			WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "tools"}),
		)

		// Attempt 1: selects A and binds Redis sticky to A; upstream then hits 429.
		sel1, dec1, err := svc.SelectAccountWithScheduler(reqCtx, nil, "", "sess-h1-new", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotNil(t, sel1)
		firstID := sel1.Account.ID
		require.False(t, dec1.MidwaySwitch)
		require.Equal(t, firstID, cache.sessionBindings["openai:sess-h1-new"])

		// Logical metrics MUST NOT be double-counted before completion.
		midSnap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.Equal(t, int64(0), midSnap.TotalOpenAISelections)
		require.Equal(t, int64(0), midSnap.ExistingStickyAttempts)
		require.Equal(t, int64(0), midSnap.MidwaySwitchTotal)

		// Upstream 429 failover -> record platform switch and exclude firstID.
		svc.RecordOpenAIPlatformAccountSwitch(sel1.Account.Platform)
		excluded := map[int64]struct{}{firstID: {}}

		// Attempt 2: Redis now has firstID bound, but continuity state remembers initialSticky=0!
		sel2, dec2, err := svc.SelectAccountWithScheduler(reqCtx, nil, "", "sess-h1-new", "gpt-5.4", excluded, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotNil(t, sel2)
		require.NotEqual(t, firstID, sel2.Account.ID)
		require.False(t, dec2.MidwaySwitch, "brand-new turn-1 failover must not be treated as midway_switch")

		// Attempt 2 succeeds on Account B.
		svc.RecordOpenAISessionContinuityCompletion(reqCtx, sel2.Account, dec2, &OpenAIForwardResult{
			Usage: OpenAIUsage{InputTokens: 20000, OutputTokens: 500, CacheReadInputTokens: 0},
		}, true)

		snap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.Equal(t, int64(1), snap.TotalOpenAISelections)
		require.Equal(t, int64(1), snap.HeavyRequestsTotal)
		require.Equal(t, int64(0), snap.ExistingStickyAttempts)
		require.Equal(t, int64(0), snap.MidwaySwitchTotal)
		require.Equal(t, int64(0), snap.CacheColdStartTokensOnSwitch)
		require.Equal(t, int64(0), snap.SwitchObservedResponses)
		require.Equal(t, int64(1), snap.FailoverSwitchTotal)
		require.Equal(t, 1, snap.TrackedHeavyAccounts)
		require.Equal(t, 1, snap.ActiveHeavySessions)
		require.Equal(t, 0, svc.continuityCoordinator().tracker.CountExcluding(firstID, "", time.Now()))
	})

	t.Run("existing sticky on A hitting 429 then B hitting 502 then C succeeding records exactly once with cold-start tokens", func(t *testing.T) {
		accA := continuityTestOAuthAccount(201, 50, 10, now)
		accB := continuityTestOAuthAccount(202, 50, 12, now)
		accC := continuityTestOAuthAccount(203, 50, 14, now)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:sess-h1-exist": 201}}
		svc := newContinuityAdvancedTestService([]Account{accA, accB, accC}, cache, cfg, false)

		reqCtx := WithOpenAIRequestContinuityState(
			WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "input_bytes"}),
		)

		// Attempt 1: hits sticky A -> upstream 429
		sel1, dec1, err := svc.SelectAccountWithScheduler(reqCtx, nil, "", "sess-h1-exist", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(201), sel1.Account.ID)
		require.False(t, dec1.MidwaySwitch)
		svc.RecordOpenAIPlatformAccountSwitch(sel1.Account.Platform)

		// Attempt 2: picks B (or C) -> upstream 502
		excluded := map[int64]struct{}{201: {}}
		sel2, dec2, err := svc.SelectAccountWithScheduler(reqCtx, nil, "", "sess-h1-exist", "gpt-5.4", excluded, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotEqual(t, int64(201), sel2.Account.ID)
		require.True(t, dec2.MidwaySwitch)
		require.Equal(t, int64(201), dec2.PreviousStickyAccountID)
		svc.RecordOpenAIPlatformAccountSwitch(sel2.Account.Platform)

		// Attempt 3: picks remaining account -> succeeds
		excluded[sel2.Account.ID] = struct{}{}
		sel3, dec3, err := svc.SelectAccountWithScheduler(reqCtx, nil, "", "sess-h1-exist", "gpt-5.4", excluded, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotEqual(t, int64(201), sel3.Account.ID)
		require.NotEqual(t, sel2.Account.ID, sel3.Account.ID)
		require.True(t, dec3.MidwaySwitch)
		require.Equal(t, int64(201), dec3.PreviousStickyAccountID)

		svc.RecordOpenAISessionContinuityCompletion(reqCtx, sel3.Account, dec3, &OpenAIForwardResult{
			Usage: OpenAIUsage{InputTokens: 50000, OutputTokens: 1200, CacheReadInputTokens: 8000},
		}, true)

		snap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.Equal(t, int64(1), snap.TotalOpenAISelections)
		require.Equal(t, int64(1), snap.HeavyRequestsTotal)
		require.Equal(t, int64(1), snap.ExistingStickyAttempts)
		require.Equal(t, int64(1), snap.MidwaySwitchTotal)
		require.InDelta(t, 1.0, snap.SessionMidwaySwitchRate, 1e-9)
		require.Equal(t, int64(42000), snap.CacheColdStartTokensOnSwitch)
		require.Equal(t, int64(1), snap.SwitchObservedResponses)
		require.Equal(t, int64(2), snap.FailoverSwitchTotal)
		require.Equal(t, 1, snap.TrackedHeavyAccounts)
		require.Equal(t, 1, snap.ActiveHeavySessions)
		require.Equal(t, 0, svc.continuityCoordinator().tracker.CountExcluding(201, "", time.Now()))
		require.Equal(t, 0, svc.continuityCoordinator().tracker.CountExcluding(sel2.Account.ID, "", time.Now()))
		require.Equal(t, 1, svc.continuityCoordinator().tracker.CountExcluding(sel3.Account.ID, "other", time.Now()))
	})

	t.Run("legacy path brand-new multi-attempt failover avoids double counting and false midway switch", func(t *testing.T) {
		accA := continuityTestOAuthAccount(211, 50, 10, now)
		accB := continuityTestOAuthAccount(212, 50, 15, now)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
		svc := newContinuityLegacyTestService([]Account{accA, accB}, cache, cfg, false)

		reqCtx := WithOpenAIRequestContinuityState(
			WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "tools"}),
		)
		sel1, _, err := svc.SelectAccountWithScheduler(reqCtx, nil, "", "sess-h1-legacy", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		svc.RecordOpenAIPlatformAccountSwitch(sel1.Account.Platform)

		sel2, dec2, err := svc.SelectAccountWithScheduler(reqCtx, nil, "", "sess-h1-legacy", "gpt-5.4", map[int64]struct{}{sel1.Account.ID: {}}, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.False(t, dec2.MidwaySwitch)

		svc.RecordOpenAISessionContinuityCompletion(reqCtx, sel2.Account, dec2, &OpenAIForwardResult{
			Usage: OpenAIUsage{InputTokens: 12000, CacheReadInputTokens: 0},
		}, true)

		snap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.Equal(t, int64(1), snap.TotalOpenAISelections)
		require.Equal(t, int64(0), snap.ExistingStickyAttempts)
		require.Equal(t, int64(0), snap.MidwaySwitchTotal)
		require.Equal(t, int64(0), snap.CacheColdStartTokensOnSwitch)
		require.Equal(t, int64(1), snap.FailoverSwitchTotal)
	})

	t.Run("WS multi-turn AdvanceForNextTurnAfterFailover records turn-5 switch from established account", func(t *testing.T) {
		accA := continuityTestOAuthAccount(221, 50, 10, now)
		accB := continuityTestOAuthAccount(222, 50, 15, now)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
		svc := newContinuityAdvancedTestService([]Account{accA, accB}, cache, cfg, false)

		wsCtx := WithOpenAIRequestContinuityState(context.Background())
		turn1Ctx := WithOpenAIWorkloadClassification(wsCtx, OpenAIWorkloadProfile{Class: OpenAIWorkloadLight, Reason: "light"})
		sel1, dec1, err := svc.SelectAccountWithScheduler(turn1Ctx, nil, "", "sess-ws-mt", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		svc.RecordOpenAISessionContinuityCompletion(wsCtx, sel1.Account, dec1, &OpenAIForwardResult{
			Usage: OpenAIUsage{InputTokens: 200, OutputTokens: 50},
		}, true)

		// Turn 5 fails over to another account with a grown Heavy payload.
		OpenAIRequestContinuityStateFromContext(wsCtx).AdvanceForNextTurnAfterFailover(sel1.Account.ID)
		svc.RecordOpenAIPlatformAccountSwitch(sel1.Account.Platform)
		turn5Ctx := WithOpenAIWorkloadClassification(wsCtx, OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "input_bytes"})
		sel2, dec2, err := svc.SelectAccountWithScheduler(turn5Ctx, nil, "", "sess-ws-mt", "gpt-5.4", map[int64]struct{}{sel1.Account.ID: {}}, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.True(t, dec2.MidwaySwitch)
		require.Equal(t, sel1.Account.ID, dec2.PreviousStickyAccountID)
		svc.RecordOpenAISessionContinuityCompletion(wsCtx, sel2.Account, dec2, &OpenAIForwardResult{
			Usage: OpenAIUsage{InputTokens: 60000, OutputTokens: 1000, CacheReadInputTokens: 5000},
		}, true)

		snap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.Equal(t, int64(2), snap.TotalOpenAISelections)
		require.Equal(t, int64(1), snap.LightRequestsTotal)
		require.Equal(t, int64(1), snap.HeavyRequestsTotal)
		require.Equal(t, int64(1), snap.ExistingStickyAttempts)
		require.Equal(t, int64(1), snap.MidwaySwitchTotal)
		require.Equal(t, int64(55000), snap.CacheColdStartTokensOnSwitch)
	})
}

func TestSessionContinuity_H2_TrackerSlotReleaseAndReverseIndex(t *testing.T) {
	now := time.Now().UTC()
	ttl := 15 * time.Minute

	t.Run("multi-hop or profit-veto Touch(A,S1) then Touch(B,S1) atomically releases A slot", func(t *testing.T) {
		tracker := newOpenAIActiveHeavySessionTracker(3, 2)
		tracker.Touch(1, "sess-s1", ttl, now)
		require.Equal(t, 1, tracker.CountExcluding(1, "other", now))
		assertHeavyTrackerReverseIndexConsistent(t, tracker)

		tracker.Touch(2, "sess-s1", ttl, now.Add(time.Second))
		require.Equal(t, 0, tracker.CountExcluding(1, "", now.Add(time.Second)))
		require.Equal(t, 1, tracker.CountExcluding(2, "other", now.Add(time.Second)))
		accts, active := tracker.SnapshotActiveCounts(now.Add(time.Second))
		require.Equal(t, 1, accts)
		require.Equal(t, 1, active)
		assertHeavyTrackerReverseIndexConsistent(t, tracker)

		// Exercise per-account cap eviction and oldest-account eviction while preserving reverse index invariant.
		tracker.Touch(2, "sess-s2", ttl, now.Add(2*time.Second))
		tracker.Touch(2, "sess-s3", ttl, now.Add(3*time.Second)) // evicts sess-s1 (oldest)
		assertHeavyTrackerReverseIndexConsistent(t, tracker)
		tracker.Touch(3, "sess-s4", ttl, now.Add(4*time.Second))
		tracker.Touch(4, "sess-s5", ttl, now.Add(5*time.Second))
		tracker.Touch(5, "sess-s6", ttl, now.Add(6*time.Second)) // evicts oldest account
		assertHeavyTrackerReverseIndexConsistent(t, tracker)
	})

	t.Run("heavy session switching accounts on a Light turn immediately releases old account slot", func(t *testing.T) {
		cfg := DefaultOpenAISessionContinuityConfig()
		cfg.Enabled = true
		ctxBase := withOpenAIQuotaAutoPauseSettings(context.Background(), OpsOpenAIAccountQuotaAutoPauseSettings{
			DefaultThreshold5h: 0.65,
		})
		heavyCtx := WithOpenAIWorkloadClassification(ctxBase, OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "tools"})
		lightCtx := WithOpenAIWorkloadClassification(ctxBase, OpenAIWorkloadProfile{Class: OpenAIWorkloadLight, Reason: "light"})

		accA := continuityTestOAuthAccount(301, 50, 20, now)
		accB := continuityTestOAuthAccount(302, 50, 10, now)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
		svc := newContinuityAdvancedTestService([]Account{accA, accB}, cache, cfg, false)

		// Turn 1 (Heavy): lands on one account (say accA or accB)
		sel1, _, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-h2-light-switch", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		firstID := sel1.Account.ID
		require.Equal(t, 1, svc.continuityCoordinator().tracker.CountExcluding(firstID, "other", time.Now()))

		// Turn 2 (Light) staying on the same account preserves its Heavy slot!
		sel2, _, err := svc.SelectAccountWithScheduler(lightCtx, nil, "", "sess-h2-light-switch", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, firstID, sel2.Account.ID)
		require.Equal(t, 1, svc.continuityCoordinator().tracker.CountExcluding(firstID, "other", time.Now()))

		// Turn 3 (Light) forced off firstID (hard-paused / excluded) -> old account's Heavy slot MUST be released immediately!
		sel3, dec3, err := svc.SelectAccountWithScheduler(lightCtx, nil, "", "sess-h2-light-switch", "gpt-5.4", map[int64]struct{}{firstID: {}}, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotEqual(t, firstID, sel3.Account.ID)
		require.True(t, dec3.MidwaySwitch)
		require.Equal(t, 0, svc.continuityCoordinator().tracker.CountExcluding(firstID, "", time.Now()))
		accts, active := svc.continuityCoordinator().tracker.SnapshotActiveCounts(time.Now())
		require.Equal(t, 0, accts)
		require.Equal(t, 0, active)
		assertHeavyTrackerReverseIndexConsistent(t, svc.continuityCoordinator().tracker)
	})
}

func TestSessionContinuity_M1_LargePoolProbeBudgetCap(t *testing.T) {
	now := time.Now().UTC()
	cfg := DefaultOpenAISessionContinuityConfig()
	cfg.Enabled = true

	// Build a large pool (120 accounts > openAIAccountSelectionProbeLimit=64).
	accounts := make([]Account, 0, 120)
	for i := int64(1); i <= 120; i++ {
		used := 10.0
		if i%2 == 0 {
			used = 50.0 // draining
		}
		accounts = append(accounts, continuityTestOAuthAccount(i, 50, used, now))
	}
	cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
	svc := newContinuityAdvancedTestService(accounts, cache, cfg, false)
	concCache := &upstreamCostTrackingConcurrencyCache{rejectAcquire: true}
	svc.concurrencyService = NewConcurrencyService(concCache)

	heavyCtx := WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "tools"})
	sel, _, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "", "sess-m1-large", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.NotNil(t, sel) // falls back to wait plan once probes exhaust
	require.Equal(t, openAIAccountSelectionProbeLimit, concCache.totalAcquires(),
		"continuity candidate expansion must enforce probe budget cap (%d)", openAIAccountSelectionProbeLimit)
}

func TestSessionContinuity_M2_WSTurnHeavyRefresh(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ttl := 15 * time.Minute
	tracker := newOpenAIActiveHeavySessionTracker(16, 8)

	// Untracked Light-only session must not be promoted to Heavy by RefreshIfTracked.
	require.False(t, tracker.RefreshIfTracked(10, "sess-light-only", ttl, now))
	require.Equal(t, 0, tracker.CountExcluding(10, "", now))

	// Active Heavy session refreshed at +12m stays alive at +20m (past initial +15m expiry).
	tracker.Touch(10, "sess-ws-heavy", ttl, now)
	require.True(t, tracker.RefreshIfTracked(10, "sess-ws-heavy", ttl, now.Add(12*time.Minute)))
	require.Equal(t, 1, tracker.CountExcluding(10, "other", now.Add(20*time.Minute)))
	require.Equal(t, 0, tracker.CountExcluding(10, "other", now.Add(28*time.Minute)))
}

func TestSessionContinuity_L1_CrossPlatformAndNonTextIsolation(t *testing.T) {
	now := time.Now().UTC()
	cfg := DefaultOpenAISessionContinuityConfig()
	cfg.Enabled = true

	acc := continuityTestOAuthAccount(401, 50, 10, now)
	cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
	svc := newContinuityAdvancedTestService([]Account{acc}, cache, cfg, false)

	// Non-OpenAI failover and non-text switch must NOT increment continuity failover_switch_total.
	svc.RecordOpenAIPlatformAccountSwitch(PlatformGrok)
	svc.RecordOpenAISchedulerAccountSwitchOnly()

	// Non-text OpenAI selection (no workload attached -> OpenAIWorkloadUnknown) must NOT increment total_openai_selections.
	_, _, err := svc.SelectAccountWithScheduler(context.Background(), nil, "", "sess-img-1", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)

	snap := svc.SnapshotOpenAISessionContinuityMetrics()
	require.Equal(t, int64(0), snap.FailoverSwitchTotal)
	require.Equal(t, int64(0), snap.TotalOpenAISelections)
	require.Equal(t, int64(0), snap.HeavyRequestsTotal)
	require.Equal(t, int64(0), snap.LightRequestsTotal)
}

func TestSessionContinuity_L2_PreviousResponseStickyAlignment(t *testing.T) {
	cfg := DefaultOpenAISessionContinuityConfig()
	cfg.Enabled = true
	heavyCtx := WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "previous_response_id"})

	t.Run("previous_response_id hit on B does not trigger false midway_switch when sessionHash points to A", func(t *testing.T) {
		accA := continuityTestAPIKeyAccount(501, 50)
		accB := continuityTestAPIKeyAccount(502, 50)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:sess-l2-a": 501}}
		svc := newContinuityAdvancedTestService([]Account{accA, accB}, cache, cfg, false)

		store := svc.getOpenAIWSStateStore()
		require.NoError(t, store.BindResponseAccount(context.Background(), 0, "resp_owner_b", 502, time.Hour))

		sel, dec, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "resp_owner_b", "sess-l2-a", "gpt-5.4", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(502), sel.Account.ID)
		require.True(t, dec.StickyPreviousHit)
		require.False(t, dec.MidwaySwitch)

		snap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.Equal(t, int64(1), snap.ExistingStickyAttempts)
		require.Equal(t, int64(0), snap.MidwaySwitchTotal)
	})

	t.Run("excluded previous_response_id owner P with empty sessionHash records P as PreviousStickyAccountID", func(t *testing.T) {
		accP := continuityTestAPIKeyAccount(511, 50)
		accC := continuityTestAPIKeyAccount(512, 50)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
		svc := newContinuityAdvancedTestService([]Account{accP, accC}, cache, cfg, false)

		store := svc.getOpenAIWSStateStore()
		require.NoError(t, store.BindResponseAccount(context.Background(), 0, "resp_owner_p", 511, time.Hour))

		sel, dec, err := svc.SelectAccountWithScheduler(heavyCtx, nil, "resp_owner_p", "", "gpt-5.4", map[int64]struct{}{511: {}}, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, int64(512), sel.Account.ID)
		require.False(t, dec.StickyPreviousHit)
		require.True(t, dec.MidwaySwitch)
		require.Equal(t, int64(511), dec.PreviousStickyAccountID)

		snap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.Equal(t, int64(1), snap.ExistingStickyAttempts)
		require.Equal(t, int64(1), snap.MidwaySwitchTotal)
	})
}

func TestSessionContinuity_L3_L4_L5_AndNits(t *testing.T) {
	now := time.Now().UTC()

	t.Run("L3: zero encrypted strip items does not record event and cross-mode sanitizer counts exact items", func(t *testing.T) {
		svc := &OpenAIGatewayService{}
		svc.RecordOpenAIEncryptedContentStrip(0)
		svc.RecordOpenAIEncryptedContentStrip(-2)
		snap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.Equal(t, int64(0), snap.EncryptedStripEventsTotal)
		require.Equal(t, int64(0), snap.EncryptedStripItemsTotal)

		body := []byte(`{"model":"gpt-5.4","input":[` +
			`{"type":"message","role":"user","content":"hi"},` +
			`{"type":"reasoning","id":"r1","encrypted_content":"e1"},` +
			`{"type":"reasoning","id":"r2","encrypted_content":"e2"},` +
			`{"type":"reasoning","id":"r3","encrypted_content":"e3"}` +
			`]}`)
		_, strippedCount, err := SanitizeOpenAICrossModeFailoverReasoningCount(body)
		require.NoError(t, err)
		require.Equal(t, 3, strippedCount)
	})

	t.Run("L4 and Nit: midway switch ratio clamped <= 1.0 and Prometheus guards NaN/Inf", func(t *testing.T) {
		coord := newOpenAISessionContinuityCoordinator()
		coord.existingStickyAttempts.Store(2)
		coord.midwaySwitchTotal.Store(5) // simulate impossible transient skew
		snap := coord.snapshot(DefaultOpenAISessionContinuityConfig(), now)
		require.LessOrEqual(t, snap.SessionMidwaySwitchRate, 1.0)

		badSnap := OpenAISessionContinuityMetricsSnapshot{
			SoftDrain5hThreshold:      math.NaN(),
			SessionMidwaySwitchRate:   math.Inf(1),
			EncryptedContentStripRate: math.Inf(-1),
		}
		prom := badSnap.RenderPrometheus()
		require.NotContains(t, prom, "NaN")
		require.NotContains(t, prom, "Inf")
		require.Contains(t, prom, "sub2api_openai_session_continuity_soft_drain_5h_threshold 0\n")
		require.Contains(t, prom, "sub2api_openai_session_continuity_session_midway_switch_rate 0\n")
		require.Contains(t, prom, "sub2api_openai_session_continuity_encrypted_content_strip_rate 0\n")
	})

	t.Run("L5: StickyWeighted respects top-K quality gate and does not promote severely degraded sticky account", func(t *testing.T) {
		cfg := DefaultOpenAISessionContinuityConfig()
		cfg.Enabled = true

		fresh1 := continuityTestOAuthAccount(601, 50, 10, now)
		fresh2 := continuityTestOAuthAccount(602, 50, 12, now)
		degradedSticky := continuityTestOAuthAccount(603, 50, 52, now)
		healthySticky := continuityTestOAuthAccount(604, 50, 52, now)

		pool := []openAIAccountCandidateScore{
			{account: &fresh1, score: 10.0},
			{account: &fresh2, score: 9.5},
			{account: &degradedSticky, score: 1.0}, // severely degraded -> outside top-2!
		}
		reqDegraded := OpenAIAccountScheduleRequest{
			Platform:        PlatformOpenAI,
			StickyWeighted:  true,
			StickyAccountID: 603,
			Workload:        OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy},
		}
		orderDegraded := buildContinuityOpenAISelectionOrder(context.Background(), pool, reqDegraded, openAIAccountLoadPlan{topK: 2}, cfg, nil, now)
		require.NotEmpty(t, orderDegraded)
		require.NotEqual(t, int64(603), orderDegraded[0].account.ID, "degraded sticky outside top-K must not be promoted to out[0]")

		// Healthy draining sticky inside top-2 (score boosted by +SessionSticky) IS promoted to out[0].
		poolHealthy := []openAIAccountCandidateScore{
			{account: &fresh1, score: 10.0},
			{account: &fresh2, score: 9.5},
			{account: &healthySticky, score: 12.0}, // inside top-2!
		}
		reqHealthy := OpenAIAccountScheduleRequest{
			Platform:        PlatformOpenAI,
			StickyWeighted:  true,
			StickyAccountID: 604,
			Workload:        OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy},
		}
		orderHealthy := buildContinuityOpenAISelectionOrder(context.Background(), poolHealthy, reqHealthy, openAIAccountLoadPlan{topK: 2}, cfg, nil, now)
		require.NotEmpty(t, orderHealthy)
		require.Equal(t, int64(604), orderHealthy[0].account.ID, "healthy draining sticky inside top-K must be promoted to out[0]")
	})

	t.Run("N1: same-account WS retry after initial switch does not double-count cold-start tokens", func(t *testing.T) {
		cfg := DefaultOpenAISessionContinuityConfig()
		cfg.Enabled = true

		accA := continuityTestOAuthAccount(701, 50, 10, now)
		accX := continuityTestOAuthAccount(702, 50, 10, now)
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:sess-n1": accX.ID}}
		svc := newContinuityAdvancedTestService([]Account{accA, accX}, cache, cfg, false)

		reqCtx := WithOpenAIRequestContinuityState(
			WithOpenAIWorkloadClassification(context.Background(), OpenAIWorkloadProfile{Class: OpenAIWorkloadHeavy, Reason: "tools"}),
		)
		// Initial sticky account X is excluded, so Turn 1 switches X -> A.
		sel, dec, err := svc.SelectAccountWithScheduler(reqCtx, nil, "", "sess-n1", "gpt-5.4", map[int64]struct{}{accX.ID: {}}, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.Equal(t, accA.ID, sel.Account.ID)

		// First completion claims the logical record and counts cold-start tokens once.
		svc.RecordOpenAISessionContinuityCompletion(reqCtx, sel.Account, dec, &OpenAIForwardResult{
			Usage: OpenAIUsage{InputTokens: 40000, CacheReadInputTokens: 5000, OutputTokens: 300},
		}, true)
		// Simulated same-account WS reconnect retry (same state, recordColdStart=true) must NOT double-count.
		svc.RecordOpenAISessionContinuityCompletion(reqCtx, sel.Account, dec, &OpenAIForwardResult{
			Usage: OpenAIUsage{InputTokens: 42000, CacheReadInputTokens: 0, OutputTokens: 200},
		}, true)

		snap := svc.SnapshotOpenAISessionContinuityMetrics()
		require.Equal(t, int64(1), snap.TotalOpenAISelections)
		require.Equal(t, int64(1), snap.MidwaySwitchTotal)
		require.Equal(t, int64(1), snap.SwitchObservedResponses)
		require.Equal(t, int64(35000), snap.CacheColdStartTokensOnSwitch)
	})
}

func TestSessionContinuity_Milestone2_ProactiveVsReactiveEncryptedStripSplit(t *testing.T) {
	svc := &OpenAIGatewayService{}

	// Non-positive item counts must be ignored for both proactive and reactive counters.
	svc.RecordOpenAIProactiveEncryptedContentStrip(0)
	svc.RecordOpenAIProactiveEncryptedContentStrip(-3)
	svc.RecordOpenAIEncryptedContentStrip(0)
	svc.RecordOpenAIEncryptedContentStrip(-1)
	zeroSnap := svc.SnapshotOpenAISessionContinuityMetrics()
	require.Zero(t, zeroSnap.ProactiveEncryptedStripEventsTotal)
	require.Zero(t, zeroSnap.ProactiveEncryptedStripItemsTotal)
	require.Zero(t, zeroSnap.ReactiveEncryptedStripEventsTotal)
	require.Zero(t, zeroSnap.ReactiveEncryptedStripItemsTotal)
	require.Zero(t, zeroSnap.EncryptedStripEventsTotal)
	require.Zero(t, zeroSnap.EncryptedStripItemsTotal)

	// Record independent proactive and reactive strip events.
	svc.RecordOpenAIProactiveEncryptedContentStrip(2)
	svc.RecordOpenAIProactiveEncryptedContentStrip(3)
	svc.RecordOpenAIEncryptedContentStrip(4)

	snap := svc.SnapshotOpenAISessionContinuityMetrics()
	require.Equal(t, int64(2), snap.ProactiveEncryptedStripEventsTotal)
	require.Equal(t, int64(5), snap.ProactiveEncryptedStripItemsTotal)
	require.Equal(t, int64(1), snap.ReactiveEncryptedStripEventsTotal)
	require.Equal(t, int64(4), snap.ReactiveEncryptedStripItemsTotal)
	require.Equal(t, snap.ProactiveEncryptedStripEventsTotal+snap.ReactiveEncryptedStripEventsTotal, snap.EncryptedStripEventsTotal)
	require.Equal(t, snap.ProactiveEncryptedStripItemsTotal+snap.ReactiveEncryptedStripItemsTotal, snap.EncryptedStripItemsTotal)
	require.Equal(t, int64(3), snap.EncryptedStripEventsTotal)
	require.Equal(t, int64(9), snap.EncryptedStripItemsTotal)

	prom := snap.RenderPrometheus()
	require.Contains(t, prom, "sub2api_openai_session_continuity_encrypted_strip_events_total 3\n")
	require.Contains(t, prom, "sub2api_openai_session_continuity_encrypted_strip_items_total 9\n")
	require.Contains(t, prom, "sub2api_openai_session_continuity_proactive_encrypted_strip_events_total 2\n")
	require.Contains(t, prom, "sub2api_openai_session_continuity_proactive_encrypted_strip_items_total 5\n")
	require.Contains(t, prom, "sub2api_openai_session_continuity_reactive_encrypted_strip_events_total 1\n")
	require.Contains(t, prom, "sub2api_openai_session_continuity_reactive_encrypted_strip_items_total 4\n")
}
