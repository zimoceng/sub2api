//go:build unit

package service

import (
	"math"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/stretchr/testify/require"
)

func TestEvaluateAccountSchedulingThreshold_OpenAIChoosesLatestResetWindow(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	wantUntil := now.Add(72 * time.Hour)
	account := &Account{
		Platform: PlatformOpenAI,
		Extra: map[string]any{
			"codex_5h_used_percent": 90.0,
			"codex_5h_reset_at":     now.Add(2 * time.Hour).Format(time.RFC3339),
			"codex_7d_used_percent": 85.0,
			"codex_7d_reset_at":     wantUntil.Format(time.RFC3339),
		},
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{
		PlatformOpenAI: 80,
	}, now)

	require.True(t, decision.ShouldPause)
	require.Equal(t, PlatformOpenAI, decision.Platform)
	require.Equal(t, "7d", decision.Window)
	require.Empty(t, decision.Scope)
	require.Equal(t, 85.0, decision.UsedPercent)
	require.NotNil(t, decision.Until)
	require.True(t, wantUntil.Equal(*decision.Until))
}

func TestEvaluateAccountSchedulingThreshold_OpenAIIgnoresMismatchedCodexSnapshotIdentity(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 13, 8, 50, 0, 0, time.UTC)
	account := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"email":                "CageLeen9208@outlook.com",
			"chatgpt_account_id":   "1f945aa7-d9a9-4369-9542-0c702ff4adb0",
			"workspace_id":         "org-nU4goUxMmureroyswT5oYPv4",
			"chatgpt_workspace_id": "org-nU4goUxMmureroyswT5oYPv4",
		},
		Extra: map[string]any{
			"email":                 "MasonDobies01@outlook.com",
			"name":                  "Paul Clark",
			"workspace_id":          "org-avRk1G4qdXg7qph3cRIraNKf",
			"codex_7d_used_percent": 100.0,
			"codex_7d_reset_at":     now.Add(7 * 24 * time.Hour).Format(time.RFC3339),
		},
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{
		PlatformOpenAI: 99,
	}, now)

	require.False(t, decision.ShouldPause)
}

func TestEvaluateAccountSchedulingThreshold_AnthropicIgnoresExpiredFiveHourWindow(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	expiredEnd := now.Add(-30 * time.Minute)
	wantUntil := now.Add(5 * 24 * time.Hour)
	account := &Account{
		Platform:         PlatformAnthropic,
		SessionWindowEnd: &expiredEnd,
		Extra: map[string]any{
			"session_window_utilization":   0.99,
			"passive_usage_7d_utilization": 0.82,
			"passive_usage_7d_reset":       float64(wantUntil.Unix()),
		},
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{
		PlatformAnthropic: 80,
	}, now)

	require.True(t, decision.ShouldPause)
	require.Equal(t, PlatformAnthropic, decision.Platform)
	require.Equal(t, "7d", decision.Window)
	require.Empty(t, decision.Scope)
	require.Equal(t, 82.0, decision.UsedPercent)
	require.NotNil(t, decision.Until)
	require.True(t, wantUntil.Equal(*decision.Until))
}

func TestEvaluateAnthropicFableSchedulingThreshold_UsesAccountOverrideWithoutPausingAccount(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 29, 1, 0, 0, 0, time.UTC)
	wantUntil := now.Add(4 * 24 * time.Hour)
	account := &Account{
		Platform: PlatformAnthropic,
		Credentials: map[string]any{
			"account_scheduling_threshold": 60,
		},
		Extra: map[string]any{
			"passive_usage_7d_utilization":    0.40,
			"passive_usage_7d_reset":          float64(now.Add(3 * 24 * time.Hour).Unix()),
			"passive_usage_7d_oi_utilization": 0.61,
			"passive_usage_7d_oi_reset":       float64(wantUntil.Unix()),
		},
	}

	thresholds := map[string]int{
		PlatformAnthropic: 100,
	}

	accountDecision := EvaluateAccountSchedulingThreshold(account, thresholds, now)
	require.False(t, accountDecision.ShouldPause)

	decision := evaluateAnthropicFableSchedulingThreshold(account, thresholds, now)

	require.True(t, decision.ShouldPause)
	require.Equal(t, PlatformAnthropic, decision.Platform)
	require.Equal(t, "7d_oi", decision.Window)
	require.Equal(t, anthropicFableRateLimitKey, decision.Scope)
	require.Equal(t, 60, decision.ThresholdPercent)
	require.Equal(t, 61.0, decision.UsedPercent)
	require.NotNil(t, decision.Until)
	require.True(t, wantUntil.Equal(*decision.Until))
}

func TestEvaluateAccountSchedulingThreshold_OpenAIPreservesPercentageSemantics(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	openAIUntil := now.Add(24 * time.Hour)
	openAIAccount := &Account{
		Platform: PlatformOpenAI,
		Extra: map[string]any{
			"codex_5h_used_percent": 1.0,
			"codex_5h_reset_at":     openAIUntil.Format(time.RFC3339),
		},
	}

	candidate := openAIThresholdCandidate(openAIAccount.Extra, "5h", now)
	require.NotNil(t, candidate)
	require.Equal(t, 1.0, candidate.usedPercent)

	openAIDecision := EvaluateAccountSchedulingThreshold(openAIAccount, map[string]int{
		PlatformOpenAI: 90,
	}, now)
	require.False(t, openAIDecision.ShouldPause)

	openAIAccount.Extra["codex_5h_used_percent"] = 91.0
	openAIDecision = EvaluateAccountSchedulingThreshold(openAIAccount, map[string]int{
		PlatformOpenAI: 90,
	}, now)
	require.True(t, openAIDecision.ShouldPause)
	require.Equal(t, 91.0, openAIDecision.UsedPercent)
}

func TestEvaluateAccountSchedulingThreshold_OpenAISkipsStaleSnapshot(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	account := &Account{
		Platform: PlatformOpenAI,
		Extra: map[string]any{
			"codex_usage_updated_at": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"codex_5h_used_percent":  100.0,
			"codex_5h_reset_at":      "invalid",
		},
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{PlatformOpenAI: 90}, now)

	require.False(t, decision.ShouldPause)
}

func TestOpenAIThresholdCandidate_StaleSnapshotFutureReset(t *testing.T) {
	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		reset map[string]any
		want  bool
	}{
		{"absolute future", map[string]any{"codex_5h_reset_at": now.Add(time.Hour).Format(time.RFC3339)}, true},
		{"relative future", map[string]any{"codex_5h_reset_after_seconds": 4 * 3600}, true},
		{"missing", nil, false},
		{"invalid", map[string]any{"codex_5h_reset_at": "invalid"}, false},
		{"past", map[string]any{"codex_5h_reset_at": now.Add(-time.Minute).Format(time.RFC3339)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := map[string]any{"codex_usage_updated_at": now.Add(-3 * time.Hour).Format(time.RFC3339), "codex_5h_used_percent": 99.0}
			for key, value := range tc.reset {
				extra[key] = value
			}
			candidate := openAIThresholdCandidate(extra, "5h", now)
			require.Equal(t, tc.want, candidate != nil)
			if tc.want {
				decision := EvaluateAccountSchedulingThreshold(&Account{Platform: PlatformOpenAI, Extra: extra}, map[string]int{PlatformOpenAI: 95}, now)
				require.True(t, decision.ShouldPause)
				require.NotNil(t, decision.Until)
				require.True(t, now.Before(*decision.Until))
			}
		})
	}
}

func TestResolveOpenAIQuotaUtilization_StaleSnapshotFutureReset(t *testing.T) {
	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		reset map[string]any
		want  bool
	}{
		{"absolute future", map[string]any{"codex_5h_reset_at": now.Add(time.Hour).Format(time.RFC3339)}, true},
		{"relative future", map[string]any{"codex_5h_reset_after_seconds": 4 * 3600}, true},
		{"missing", nil, false},
		{"invalid", map[string]any{"codex_5h_reset_at": "invalid"}, false},
		{"past", map[string]any{"codex_5h_reset_at": now.Add(-time.Minute).Format(time.RFC3339)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := map[string]any{"codex_usage_updated_at": now.Add(-3 * time.Hour).Format(time.RFC3339), "codex_5h_used_percent": 99.0}
			for key, value := range tc.reset {
				extra[key] = value
			}
			utilization, ok := resolveOpenAIQuotaUtilization(extra, "5h", now)
			require.Equal(t, tc.want, ok)
			if ok {
				require.Equal(t, 0.99, utilization)
			}
		})
	}
}

func TestEvaluateAccountSchedulingThreshold_OpenAISkipsResetWindow(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	account := &Account{
		Platform: PlatformOpenAI,
		Extra: map[string]any{
			"codex_usage_updated_at": now.Add(-time.Minute).Format(time.RFC3339),
			"codex_5h_used_percent":  100.0,
			"codex_5h_reset_at":      now.Add(-time.Second).Format(time.RFC3339),
		},
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{PlatformOpenAI: 90}, now)

	require.False(t, decision.ShouldPause)
}

func TestEvaluateAccountSchedulingThreshold_OpenAIPausesFreshExhaustedSnapshot(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	resetAt := now.Add(3 * time.Hour)
	account := &Account{
		Platform: PlatformOpenAI,
		Extra: map[string]any{
			"codex_usage_updated_at": now.Add(-time.Minute).Format(time.RFC3339),
			"codex_5h_used_percent":  100.0,
			"codex_5h_reset_at":      resetAt.Format(time.RFC3339),
		},
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{PlatformOpenAI: 90}, now)

	require.True(t, decision.ShouldPause)
	require.Equal(t, "5h", decision.Window)
	require.Equal(t, 100.0, decision.UsedPercent)
	require.NotNil(t, decision.Until)
	require.True(t, resetAt.Equal(*decision.Until))
}

func TestEvaluateAccountSchedulingThreshold_OpenAIPausesFreshExhaustedSevenDayWindow(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	resetAt := now.Add(5 * 24 * time.Hour)
	account := &Account{
		Platform: PlatformOpenAI,
		Extra: map[string]any{
			"codex_usage_updated_at": now.Add(-time.Minute).Format(time.RFC3339),
			"codex_7d_used_percent":  95.0,
			"codex_7d_reset_at":      resetAt.Format(time.RFC3339),
		},
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{PlatformOpenAI: 90}, now)

	require.True(t, decision.ShouldPause)
	require.Equal(t, "7d", decision.Window)
	require.Equal(t, 95.0, decision.UsedPercent)
	require.NotNil(t, decision.Until)
	require.True(t, resetAt.Equal(*decision.Until))
}

func TestEvaluateAccountSchedulingThreshold_AnthropicPreservesFractionalUtilizationSemantics(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)

	anthropicUntil := now.Add(5 * time.Hour)
	anthropicAccount := &Account{
		Platform:         PlatformAnthropic,
		SessionWindowEnd: &anthropicUntil,
		Extra: map[string]any{
			"session_window_utilization": 0.92,
		},
	}

	anthropicDecision := EvaluateAccountSchedulingThreshold(anthropicAccount, map[string]int{
		PlatformAnthropic: 90,
	}, now)

	require.True(t, anthropicDecision.ShouldPause)
	require.Equal(t, 92.0, anthropicDecision.UsedPercent)
}

func TestEvaluateAccountSchedulingThreshold_AccountOverrideCanLowerOpenAIThreshold(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	wantUntil := now.Add(12 * time.Hour)
	account := &Account{
		Platform: PlatformOpenAI,
		Credentials: map[string]any{
			"account_scheduling_threshold": 80,
		},
		Extra: map[string]any{
			"codex_7d_used_percent": 85.0,
			"codex_7d_reset_at":     wantUntil.Format(time.RFC3339),
		},
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{
		PlatformOpenAI: 90,
	}, now)

	require.True(t, decision.ShouldPause)
	require.Equal(t, PlatformOpenAI, decision.Platform)
	require.Equal(t, 80, decision.ThresholdPercent)
	require.Equal(t, "7d", decision.Window)
	require.Empty(t, decision.Scope)
	require.Equal(t, 85.0, decision.UsedPercent)
	require.NotNil(t, decision.Until)
	require.True(t, wantUntil.Equal(*decision.Until))
}

func TestEvaluateAccountSchedulingThreshold_AccountOverrideHundredDisablesOpenAI(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	account := &Account{
		Platform: PlatformOpenAI,
		Credentials: map[string]any{
			"account_scheduling_threshold": 100,
		},
		Extra: map[string]any{
			"codex_7d_used_percent": 99.0,
			"codex_7d_reset_at":     now.Add(24 * time.Hour).Format(time.RFC3339),
		},
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{
		PlatformOpenAI: 80,
	}, now)

	require.False(t, decision.ShouldPause)
	require.Equal(t, 100, decision.ThresholdPercent)
}

func TestEvaluateAccountSchedulingThreshold_AccountOverrideRoundsDecimalThreshold(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	wantUntil := now.Add(12 * time.Hour)
	account := &Account{
		Platform: PlatformOpenAI,
		Credentials: map[string]any{
			"account_scheduling_threshold": 75.5,
		},
		Extra: map[string]any{
			"codex_7d_used_percent": 80.0,
			"codex_7d_reset_at":     wantUntil.Format(time.RFC3339),
		},
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{
		PlatformOpenAI: 90,
	}, now)

	require.True(t, decision.ShouldPause)
	require.Equal(t, 76, decision.ThresholdPercent)
	require.Equal(t, 80.0, decision.UsedPercent)
	require.NotNil(t, decision.Until)
	require.True(t, wantUntil.Equal(*decision.Until))
}

func TestEvaluateAccountSchedulingThreshold_UnsupportedPlatformsDoNotPause(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		platform  string
		threshold int
		extra     map[string]any
	}{
		{
			name:      "gemini",
			platform:  PlatformGemini,
			threshold: 80,
			extra: map[string]any{
				"gemini_usage_raw": map[string]any{
					"buckets": []any{
						map[string]any{
							"modelId":           "gemini-2.5-pro",
							"remainingFraction": 0.05,
							"resetTime":         now.Add(2 * time.Hour).Format(time.RFC3339),
						},
					},
				},
			},
		},
		{
			name:      "kiro",
			platform:  PlatformKiro,
			threshold: 90,
			extra: map[string]any{
				"kiro_sched_utilization": 99.0,
				"kiro_sched_reset_at":    now.Add(24 * time.Hour).Format(time.RFC3339),
			},
		},
		{
			name:      "antigravity",
			platform:  PlatformAntigravity,
			threshold: 90,
			extra: map[string]any{
				"antigravity_sched_utilization": 92.0,
				"antigravity_sched_reset_at":    now.Add(48 * time.Hour).Format(time.RFC3339),
				"antigravity_sched_scope":       "gemini",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			account := &Account{
				Platform: tc.platform,
				Credentials: map[string]any{
					"account_scheduling_threshold": 1,
				},
				Extra: tc.extra,
			}

			decision := EvaluateAccountSchedulingThreshold(account, map[string]int{
				tc.platform: tc.threshold,
			}, now)

			require.False(t, decision.ShouldPause)
			require.Zero(t, decision.ThresholdPercent)
		})
	}
}

func TestEvaluateAccountSchedulingThreshold_GrokUsesConfiguredThresholds(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	wantUntil := now.Add(2 * time.Hour)
	account := &Account{
		Platform: PlatformGrok,
		Extra: map[string]any{
			"grok_sched_utilization": 92.0,
			"grok_sched_reset_at":    wantUntil.Format(time.RFC3339),
		},
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{
		PlatformGrok: 90,
	}, now)

	require.True(t, decision.ShouldPause)
	require.Equal(t, PlatformGrok, decision.Platform)
	require.Equal(t, 90, decision.ThresholdPercent)
	require.Equal(t, "grok", decision.Scope)
	require.Equal(t, 92.0, decision.UsedPercent)
	require.NotNil(t, decision.Until)
	require.True(t, wantUntil.Equal(*decision.Until))
}

func TestEvaluateAccountSchedulingThreshold_GrokUsesOnlyHeaderQuotaWindow(t *testing.T) {
	t.Parallel()
	// Billing seven_day/thirty_day must not drive pause; only grok_sched_* may.
	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	weeklyEnd := now.Add(3 * time.Hour)
	weeklyPct := 99.0
	headerUntil := now.Add(2 * time.Hour)
	account := &Account{
		Platform: PlatformGrok,
		Extra: map[string]any{
			"grok_sched_utilization": 50.0, // below threshold
			"grok_sched_reset_at":    headerUntil.Format(time.RFC3339),
			grokBillingExtraKey: &xai.BillingSummary{
				UsagePercent: &weeklyPct,
				PeriodEnd:    weeklyEnd.Format(time.RFC3339),
			},
		},
	}
	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{PlatformGrok: 90}, now)
	require.False(t, decision.ShouldPause, "high billing % alone must not pause under scheduling windows")

	account.Extra["grok_sched_utilization"] = 95.0
	decision = EvaluateAccountSchedulingThreshold(account, map[string]int{PlatformGrok: 90}, now)
	require.True(t, decision.ShouldPause)
	require.Equal(t, "grok", decision.Scope)
	require.Equal(t, "quota", decision.Window)
	require.NotNil(t, decision.Until)
	require.True(t, headerUntil.Equal(*decision.Until))
}

// ollamaCloudSnapshotExtra 构造 account.Extra 里 ollama_cloud 用量快照的测试夹具，
// 形状与 DB JSONB 反序列化后的嵌套 map 一致（decodeOllamaCloudUsageSnapshot 走
// marshal/unmarshal 往返，map 形式即生产读取路径）。
func ollamaCloudSnapshotExtra(status string, data map[string]any) map[string]any {
	snapshot := map[string]any{"status": status}
	if data != nil {
		snapshot["data"] = data
	}
	return map[string]any{OllamaCloudUsageSnapshotExtraKey: snapshot}
}

func ollamaCloudUsageWindowFixture(usedPercent float64, resetAt time.Time) map[string]any {
	return map[string]any{
		"used_percent": usedPercent,
		"reset_at":     resetAt.Format(time.RFC3339),
	}
}

func TestEvaluateAccountSchedulingThreshold_OllamaCloud(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	fiveHourReset := now.Add(2 * time.Hour)
	sevenDayReset := now.Add(5 * 24 * time.Hour)
	newSnapshotAccount := func(mode string, extra map[string]any) *Account {
		account := &Account{
			Platform: PlatformOllamaCloud,
			Type:     AccountTypeAPIKey,
			Extra:    extra,
		}
		if mode != "" {
			account.Credentials = map[string]any{"account_mode": mode}
		}
		return account
	}
	okExtra := ollamaCloudSnapshotExtra(OllamaCloudUsageStatusOK, map[string]any{
		"five_hour": ollamaCloudUsageWindowFixture(95, fiveHourReset),
		"seven_day": ollamaCloudUsageWindowFixture(40, sevenDayReset),
	})

	cases := []struct {
		name        string
		account     *Account
		shouldPause bool
		wantWindow  string
		wantUntil   time.Time
	}{
		{
			name:        "legacy pauses at exhausted five hour window",
			account:     newSnapshotAccount("ollama_legacy", okExtra),
			shouldPause: true,
			wantWindow:  "5h",
			wantUntil:   fiveHourReset,
		},
		{
			name:        "mode unset defaults to legacy and pauses",
			account:     newSnapshotAccount("", okExtra),
			shouldPause: true,
			wantWindow:  "5h",
			wantUntil:   fiveHourReset,
		},
		{
			name:        "unknown mode value falls back to legacy and pauses",
			account:     newSnapshotAccount("bogus", okExtra),
			shouldPause: true,
			wantWindow:  "5h",
			wantUntil:   fiveHourReset,
		},
		{
			// 防回归护栏：credits 型是月度美元信用池、没有滚动窗口 reset，
			// 即使快照里解析出 5h/7d 数据也绝不停调。
			name:        "credits never pauses despite fully populated snapshot",
			account:     newSnapshotAccount("ollama_credits", okExtra),
			shouldPause: false,
		},
		{
			name:        "failed snapshot does not pause",
			account:     newSnapshotAccount("ollama_legacy", ollamaCloudSnapshotExtra(OllamaCloudUsageStatusFailed, nil)),
			shouldPause: false,
		},
		{
			name:        "ok snapshot without window data does not pause",
			account:     newSnapshotAccount("ollama_legacy", ollamaCloudSnapshotExtra(OllamaCloudUsageStatusOK, map[string]any{})),
			shouldPause: false,
		},
		{
			// 防回归护栏：A6 纳入白名单后，无快照的账号同样不得停调。
			name:        "missing snapshot does not pause",
			account:     newSnapshotAccount("ollama_legacy", map[string]any{}),
			shouldPause: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			decision := EvaluateAccountSchedulingThreshold(tc.account, map[string]int{
				PlatformOllamaCloud: 80,
			}, now)

			require.Equal(t, tc.shouldPause, decision.ShouldPause)
			if !tc.shouldPause {
				return
			}
			require.Equal(t, PlatformOllamaCloud, decision.Platform)
			require.Equal(t, tc.wantWindow, decision.Window)
			require.Equal(t, PlatformOllamaCloud, decision.Scope)
			require.NotNil(t, decision.Until)
			require.True(t, tc.wantUntil.Equal(*decision.Until))
		})
	}
}

func TestEvaluateAccountSchedulingThreshold_OllamaCloudPicksLatestResetWindow(t *testing.T) {
	t.Parallel()

	// 与 openai/anthropic/kimi 同类取最晚 reset（不是 CN 供应商的最早 reset）。
	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	fiveHourReset := now.Add(2 * time.Hour)
	sevenDayReset := now.Add(5 * 24 * time.Hour)
	account := &Account{
		Platform: PlatformOllamaCloud,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"account_mode": "ollama_legacy",
		},
		Extra: ollamaCloudSnapshotExtra(OllamaCloudUsageStatusOK, map[string]any{
			"five_hour": ollamaCloudUsageWindowFixture(95, fiveHourReset),
			"seven_day": ollamaCloudUsageWindowFixture(90, sevenDayReset),
		}),
	}

	decision := EvaluateAccountSchedulingThreshold(account, map[string]int{
		PlatformOllamaCloud: 80,
	}, now)

	require.True(t, decision.ShouldPause)
	require.Equal(t, "weekly", decision.Window)
	require.Equal(t, PlatformOllamaCloud, decision.Scope)
	require.NotNil(t, decision.Until)
	require.True(t, sevenDayReset.Equal(*decision.Until))
}

func TestEvaluateAccountSchedulingThreshold_OpenAIPerWindowAutoPauseThresholds(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	fiveHourReset := now.Add(2 * time.Hour)
	sevenDayReset := now.Add(5 * 24 * time.Hour)
	globalThresholds := map[string]int{PlatformOpenAI: 65}

	makeAccount := func(extra map[string]any) *Account {
		merged := map[string]any{
			"codex_usage_updated_at": now.Add(-time.Minute).Format(time.RFC3339),
			"codex_5h_reset_at":      fiveHourReset.Format(time.RFC3339),
			"codex_7d_reset_at":      sevenDayReset.Format(time.RFC3339),
		}
		for k, v := range extra {
			merged[k] = v
		}
		return &Account{
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra:    merged,
		}
	}

	t.Run("global 65 with per-window 5h=0.65 and 7d=0.85 does not falsely lock 7d=68%", func(t *testing.T) {
		t.Parallel()
		acc := makeAccount(map[string]any{
			"auto_pause_5h_threshold": 0.65,
			"auto_pause_7d_threshold": 0.85,
			"codex_5h_used_percent":   30.0,
			"codex_7d_used_percent":   68.0,
		})
		decision := EvaluateAccountSchedulingThreshold(acc, globalThresholds, now)
		require.False(t, decision.ShouldPause)
	})

	t.Run("global 65 with per-window 5h=0.65 and 7d=0.85 pauses 7d at 85% with threshold 85", func(t *testing.T) {
		t.Parallel()
		acc := makeAccount(map[string]any{
			"auto_pause_5h_threshold": 0.65,
			"auto_pause_7d_threshold": 0.85,
			"codex_5h_used_percent":   30.0,
			"codex_7d_used_percent":   85.0,
		})
		decision := EvaluateAccountSchedulingThreshold(acc, globalThresholds, now)
		require.True(t, decision.ShouldPause)
		require.Equal(t, "7d", decision.Window)
		require.Equal(t, 85, decision.ThresholdPercent)
		require.Equal(t, 85.0, decision.UsedPercent)
		require.NotNil(t, decision.Until)
		require.True(t, sevenDayReset.Equal(*decision.Until))
	})

	t.Run("global 65 with per-window 5h=0.65 and 7d=0.85 pauses 5h at 65% while 7d=68%", func(t *testing.T) {
		t.Parallel()
		acc := makeAccount(map[string]any{
			"auto_pause_5h_threshold": 0.65,
			"auto_pause_7d_threshold": 0.85,
			"codex_5h_used_percent":   65.0,
			"codex_7d_used_percent":   68.0,
		})
		decision := EvaluateAccountSchedulingThreshold(acc, globalThresholds, now)
		require.True(t, decision.ShouldPause)
		require.Equal(t, "5h", decision.Window)
		require.Equal(t, 65, decision.ThresholdPercent)
		require.Equal(t, 65.0, decision.UsedPercent)
		require.NotNil(t, decision.Until)
		require.True(t, fiveHourReset.Equal(*decision.Until))
	})

	t.Run("percentage notation 65 and 85 normalizes identically to 0.65 and 0.85", func(t *testing.T) {
		t.Parallel()
		acc := makeAccount(map[string]any{
			"auto_pause_5h_threshold": 65,
			"auto_pause_7d_threshold": 85,
			"codex_5h_used_percent":   40.0,
			"codex_7d_used_percent":   75.0,
		})
		require.False(t, EvaluateAccountSchedulingThreshold(acc, globalThresholds, now).ShouldPause)

		acc.Extra["codex_7d_used_percent"] = 85.0
		decision := EvaluateAccountSchedulingThreshold(acc, globalThresholds, now)
		require.True(t, decision.ShouldPause)
		require.Equal(t, "7d", decision.Window)
		require.Equal(t, 85, decision.ThresholdPercent)
	})

	t.Run("per-window disable skips disabled window without suppressing the other window", func(t *testing.T) {
		t.Parallel()
		acc := makeAccount(map[string]any{
			"auto_pause_5h_threshold": 0.65,
			"auto_pause_7d_disabled":  true,
			"codex_5h_used_percent":   30.0,
			"codex_7d_used_percent":   95.0,
		})
		require.False(t, EvaluateAccountSchedulingThreshold(acc, globalThresholds, now).ShouldPause)

		acc.Extra["codex_5h_used_percent"] = 66.0
		decision := EvaluateAccountSchedulingThreshold(acc, globalThresholds, now)
		require.True(t, decision.ShouldPause)
		require.Equal(t, "5h", decision.Window)
		require.Equal(t, 65, decision.ThresholdPercent)
	})

	t.Run("unconfigured per-window auto_pause falls back to global 65 for both 5h and 7d", func(t *testing.T) {
		t.Parallel()
		acc := makeAccount(map[string]any{
			"codex_5h_used_percent": 20.0,
			"codex_7d_used_percent": 68.0,
		})
		decision := EvaluateAccountSchedulingThreshold(acc, globalThresholds, now)
		require.True(t, decision.ShouldPause)
		require.Equal(t, "7d", decision.Window)
		require.Equal(t, 65, decision.ThresholdPercent)
		require.Equal(t, 68.0, decision.UsedPercent)
	})

	t.Run("M-1 invalid >100 threshold falls back to global threshold instead of disabling protection", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, 0.0, normalizeOpenAIAutoPauseThresholdRatio(101))
		require.Equal(t, 0.0, normalizeOpenAIAutoPauseThresholdRatio(150))
		require.Equal(t, 0.0, normalizeOpenAIAutoPauseThresholdRatio(-10))
		require.Equal(t, 0.0, normalizeOpenAIAutoPauseThresholdRatio(0))
		require.Equal(t, 0.0, normalizeOpenAIAutoPauseThresholdRatio(math.NaN()))
		require.Equal(t, 0.0, normalizeOpenAIAutoPauseThresholdRatio(math.Inf(1)))
		require.Equal(t, 1.0, normalizeOpenAIAutoPauseThresholdRatio(100))
		require.Equal(t, 0.996, normalizeOpenAIAutoPauseThresholdRatio(0.996))

		acc := makeAccount(map[string]any{
			"auto_pause_5h_threshold": 150,
			"codex_5h_used_percent":   66.0,
			"codex_7d_used_percent":   20.0,
		})
		decision := EvaluateAccountSchedulingThreshold(acc, globalThresholds, now)
		require.True(t, decision.ShouldPause, ">100 invalid override must fall back to global 65")
		require.Equal(t, "5h", decision.Window)
		require.Equal(t, 65, decision.ThresholdPercent)
	})

	t.Run("M-1 0.996 ratio clamps to 99 instead of rounding to 100 and disabling protection", func(t *testing.T) {
		t.Parallel()
		acc := makeAccount(map[string]any{
			"auto_pause_5h_threshold": 0.996,
			"codex_5h_used_percent":   99.0,
			"codex_7d_used_percent":   10.0,
		})
		decision := EvaluateAccountSchedulingThreshold(acc, globalThresholds, now)
		require.True(t, decision.ShouldPause, "0.996 must clamp to 99 and still enforce pause")
		require.Equal(t, "5h", decision.Window)
		require.Equal(t, 99, decision.ThresholdPercent)
	})

	t.Run("H-1 auto_reset_credit with fresh available credit bypasses ordinary 65% lock on active windows", func(t *testing.T) {
		t.Parallel()
		freshState := map[string]any{
			"status":          OpenAIAutoResetStatusAvailable,
			"available_count": 2,
			"checked_at":      now.Add(-time.Minute).Format(time.RFC3339),
		}
		acc := makeAccount(map[string]any{
			"auto_pause_5h_threshold":                0.65,
			"auto_pause_7d_threshold":                0.85,
			OpenAIAutoResetCreditEnabledExtraKey:     true,
			OpenAIAutoResetCredit5hThresholdExtraKey: 0.90,
			OpenAIAutoResetCredit7dThresholdExtraKey: 0.95,
			OpenAIAutoResetCreditStateExtraKey:       freshState,
			"codex_5h_used_percent":                  70.0,
			"codex_7d_used_percent":                  88.0,
		})
		decision := EvaluateAccountSchedulingThreshold(acc, globalThresholds, now)
		require.False(t, decision.ShouldPause, "fresh reset credits must prevent ordinary 65%/85% scheduling lock")

		// Window disabled in auto_reset_credit still enforces ordinary threshold.
		acc5hDisabled := makeAccount(map[string]any{
			"auto_pause_5h_threshold":                0.65,
			"auto_pause_7d_threshold":                0.85,
			OpenAIAutoResetCreditEnabledExtraKey:     true,
			OpenAIAutoResetCredit5hDisabledExtraKey:  true,
			OpenAIAutoResetCredit7dThresholdExtraKey: 0.95,
			OpenAIAutoResetCreditStateExtraKey:       freshState,
			"codex_5h_used_percent":                  70.0,
			"codex_7d_used_percent":                  88.0,
		})
		decision5h := EvaluateAccountSchedulingThreshold(acc5hDisabled, globalThresholds, now)
		require.True(t, decision5h.ShouldPause, "5h disabled for auto-reset must keep ordinary 65% pause")
		require.Equal(t, "5h", decision5h.Window)
		require.Equal(t, 65, decision5h.ThresholdPercent)

		// Pending-check credit states (nil / checking / stale / failed / resetting) must NOT
		// persist multi-hour TempUnschedulableUntil; shouldAutoPauseOpenAIAccountByQuota owns
		// reversible soft-pausing until credit availability is freshly confirmed.
		for _, tc := range []struct {
			name  string
			state any
		}{
			{name: "nil_state", state: nil},
			{name: "checking", state: map[string]any{"status": OpenAIAutoResetStatusChecking, "checked_at": now.Add(-10 * time.Second).Format(time.RFC3339)}},
			{name: "stale_available", state: map[string]any{"status": OpenAIAutoResetStatusAvailable, "available_count": 2, "checked_at": now.Add(-2 * time.Hour).Format(time.RFC3339)}},
			{name: "stale_no_credit", state: map[string]any{"status": OpenAIAutoResetStatusNoCredit, "available_count": 0, "checked_at": now.Add(-2 * time.Hour).Format(time.RFC3339)}},
			{name: "failed", state: map[string]any{"status": OpenAIAutoResetStatusFailed, "checked_at": now.Add(-time.Minute).Format(time.RFC3339)}},
			{name: "resetting", state: map[string]any{"status": OpenAIAutoResetStatusResetting, "available_count": 1, "checked_at": now.Add(-10 * time.Second).Format(time.RFC3339)}},
		} {
			extra := map[string]any{
				"auto_pause_5h_threshold":                0.65,
				OpenAIAutoResetCreditEnabledExtraKey:     true,
				OpenAIAutoResetCredit5hThresholdExtraKey: 0.90,
				"codex_5h_used_percent":                  66.0,
			}
			if tc.state != nil {
				extra[OpenAIAutoResetCreditStateExtraKey] = tc.state
			}
			decisionPending := EvaluateAccountSchedulingThreshold(makeAccount(extra), globalThresholds, now)
			require.False(t, decisionPending.ShouldPause, "pending-check state %s must defer hard TempUnschedulableUntil lock", tc.name)
		}

		// Freshly confirmed exhausted credit (no_credit or available with count=0) must
		// immediately fall back to ordinary 65% TempUnschedulableUntil pause.
		for _, tc := range []struct {
			name  string
			state map[string]any
		}{
			{
				name: "fresh_no_credit",
				state: map[string]any{
					"status":          OpenAIAutoResetStatusNoCredit,
					"available_count": 0,
					"checked_at":      now.Add(-time.Minute).Format(time.RFC3339),
				},
			},
			{
				name: "fresh_available_zero",
				state: map[string]any{
					"status":          OpenAIAutoResetStatusAvailable,
					"available_count": 0,
					"checked_at":      now.Add(-time.Minute).Format(time.RFC3339),
				},
			},
		} {
			accNoCredit := makeAccount(map[string]any{
				"auto_pause_5h_threshold":                0.65,
				OpenAIAutoResetCreditEnabledExtraKey:     true,
				OpenAIAutoResetCredit5hThresholdExtraKey: 0.90,
				OpenAIAutoResetCreditStateExtraKey:       tc.state,
				"codex_5h_used_percent":                  66.0,
			})
			decisionNoCredit := EvaluateAccountSchedulingThreshold(accNoCredit, globalThresholds, now)
			require.True(t, decisionNoCredit.ShouldPause, "%s state must enforce ordinary threshold", tc.name)
			require.Equal(t, "5h", decisionNoCredit.Window)
		}
	})
}
