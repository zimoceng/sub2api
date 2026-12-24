package service

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const (
	OpenAIAutoResetCreditEnabledExtraKey     = "auto_reset_credit_enabled"
	OpenAIAutoResetCredit5hThresholdExtraKey = "auto_reset_credit_5h_threshold"
	OpenAIAutoResetCredit7dThresholdExtraKey = "auto_reset_credit_7d_threshold"
	OpenAIAutoResetCredit5hDisabledExtraKey  = "auto_reset_credit_5h_disabled"
	OpenAIAutoResetCredit7dDisabledExtraKey  = "auto_reset_credit_7d_disabled"
	OpenAIAutoResetCreditStateExtraKey       = "codex_auto_reset_credit_state"

	openAIAutoResetCreditDefaultThreshold = 1.0
	openAIAutoResetCreditMinimumThreshold = 0.001
)

// OpenAIAutoResetCreditConfig 是账号级自动用卡配置。阈值采用 0-1 比例，
// 避免后端调度与前端百分比展示混用同一数值语义。
type OpenAIAutoResetCreditConfig struct {
	Enabled     bool
	Threshold5h float64
	Threshold7d float64
	Disabled5h  bool
	Disabled7d  bool
}

// ResolveOpenAIAutoResetCreditConfig 只接受 OpenAI OAuth 母账号；历史账号未配置时
// 始终保持关闭，防止升级后产生意外消费。
func ResolveOpenAIAutoResetCreditConfig(account *Account) OpenAIAutoResetCreditConfig {
	config := OpenAIAutoResetCreditConfig{
		Threshold5h: openAIAutoResetCreditDefaultThreshold,
		Threshold7d: openAIAutoResetCreditDefaultThreshold,
	}
	if !isOpenAIAutoResetCreditAccount(account) || account.Extra == nil {
		return config
	}
	config.Enabled = resolveAccountExtraBool(account.Extra, OpenAIAutoResetCreditEnabledExtraKey)
	config.Disabled5h = resolveAccountExtraBool(account.Extra, OpenAIAutoResetCredit5hDisabledExtraKey)
	config.Disabled7d = resolveAccountExtraBool(account.Extra, OpenAIAutoResetCredit7dDisabledExtraKey)
	if value, ok := resolveAccountExtraNumber(account.Extra, OpenAIAutoResetCredit5hThresholdExtraKey); ok && isValidOpenAIAutoResetThreshold(value) {
		config.Threshold5h = value
	}
	if value, ok := resolveAccountExtraNumber(account.Extra, OpenAIAutoResetCredit7dThresholdExtraKey); ok && isValidOpenAIAutoResetThreshold(value) {
		config.Threshold7d = value
	}
	return config
}

func isOpenAIAutoResetCreditAccount(account *Account) bool {
	return account != nil && account.Platform == PlatformOpenAI && account.Type == AccountTypeOAuth && !account.IsShadow()
}

// openAIAutoResetHasFreshAvailableCredit reports whether the account's cached
// automatic reset-credit state freshly confirms at least one usable credit.
// Shared by quota auto-pause, scheduling-threshold evaluation, and Codex
// snapshot threshold penetration to maintain a single source of truth.
func openAIAutoResetHasFreshAvailableCredit(extra map[string]any, now time.Time) bool {
	state := openAIAutoResetStateFromExtra(extra)
	return state != nil &&
		state.Status == OpenAIAutoResetStatusAvailable &&
		state.AvailableCount > 0 &&
		!openAIAutoResetStateStale(state, now)
}

// openAIAutoResetHasFreshNoCredit reports whether the account's cached
// automatic reset-credit state freshly confirms zero usable credits.
func openAIAutoResetHasFreshNoCredit(extra map[string]any, now time.Time) bool {
	state := openAIAutoResetStateFromExtra(extra)
	if state == nil || openAIAutoResetStateStale(state, now) {
		return false
	}
	switch state.Status {
	case OpenAIAutoResetStatusNoCredit:
		return true
	case OpenAIAutoResetStatusAvailable, OpenAIAutoResetStatusSuccess:
		return state.AvailableCount <= 0
	default:
		return false
	}
}

// openAIAutoResetWindowDefersHardScheduleLock reports whether the given OpenAI
// quota window ("5h" or "7d") must defer persistent TempUnschedulableUntil
// hard-locking to automatic reset-credit handling.
// When auto_reset_credit_enabled=true and the window is enabled for auto-reset,
// persistent multi-hour scheduling locks are deferred until zero credits are
// freshly confirmed (covering available>0 as well as pending-check states:
// nil/checking/stale/failed/resetting), letting shouldAutoPauseOpenAIAccountByQuota
// apply a reversible soft pause + short runtime bridge lock in the meantime.
func openAIAutoResetWindowDefersHardScheduleLock(account *Account, window string, now time.Time) bool {
	if account == nil {
		return false
	}
	cfg := ResolveOpenAIAutoResetCreditConfig(account)
	if !cfg.Enabled {
		return false
	}
	switch window {
	case "5h":
		if cfg.Disabled5h {
			return false
		}
	case "7d":
		if cfg.Disabled7d {
			return false
		}
	default:
		return false
	}
	return !openAIAutoResetHasFreshNoCredit(account.Extra, now)
}

// openAIAutoResetWindowBypassNormalPause reports whether the given OpenAI quota
// window ("5h" or "7d") has automatic reset credits enabled, is not disabled
// for that window, and currently has a fresh confirmed available credit.
// When true, ordinary pause/scheduling thresholds (e.g. 65%/85%) must yield so
// the account can continue up to the automatic reset-credit consumption threshold.
func openAIAutoResetWindowBypassNormalPause(account *Account, window string, now time.Time) (float64, bool) {
	if account == nil {
		return 0, false
	}
	cfg := ResolveOpenAIAutoResetCreditConfig(account)
	if !cfg.Enabled {
		return 0, false
	}
	var threshold float64
	switch window {
	case "5h":
		if cfg.Disabled5h {
			return 0, false
		}
		threshold = cfg.Threshold5h
	case "7d":
		if cfg.Disabled7d {
			return 0, false
		}
		threshold = cfg.Threshold7d
	default:
		return 0, false
	}
	if !openAIAutoResetHasFreshAvailableCredit(account.Extra, now) {
		return 0, false
	}
	return threshold, true
}

// normalizeOpenAIAutoResetCreditExtra 校验管理请求中的配置并剥离服务运行态。
// enabled=true 时补齐两个 100% 默认阈值；未配置条件的旧账号默认启用两个窗口。
func normalizeOpenAIAutoResetCreditExtra(platform, accountType string, isShadow bool, extra map[string]any) (map[string]any, error) {
	if extra == nil {
		return nil, nil
	}
	normalized := cloneOpenAIAutoResetExtra(extra)
	delete(normalized, OpenAIAutoResetCreditStateExtraKey)

	_, hasEnabled := normalized[OpenAIAutoResetCreditEnabledExtraKey]
	_, has5h := normalized[OpenAIAutoResetCredit5hThresholdExtraKey]
	_, has7d := normalized[OpenAIAutoResetCredit7dThresholdExtraKey]
	_, hasDisabled5h := normalized[OpenAIAutoResetCredit5hDisabledExtraKey]
	_, hasDisabled7d := normalized[OpenAIAutoResetCredit7dDisabledExtraKey]
	if !hasEnabled && !has5h && !has7d && !hasDisabled5h && !hasDisabled7d {
		return normalized, nil
	}
	if platform != PlatformOpenAI || accountType != AccountTypeOAuth || isShadow {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_AUTO_RESET_CREDIT_ACCOUNT_INVALID", "automatic reset credits are only supported for OpenAI OAuth parent accounts")
	}

	enabled := false
	if hasEnabled {
		value, ok := normalized[OpenAIAutoResetCreditEnabledExtraKey].(bool)
		if !ok {
			return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_AUTO_RESET_CREDIT_ENABLED_INVALID", "auto_reset_credit_enabled must be a boolean")
		}
		enabled = value
	}
	for _, key := range []string{
		OpenAIAutoResetCredit5hDisabledExtraKey,
		OpenAIAutoResetCredit7dDisabledExtraKey,
	} {
		if value, ok := normalized[key]; ok {
			if _, valid := value.(bool); !valid {
				return nil, infraerrors.Newf(http.StatusBadRequest, "OPENAI_AUTO_RESET_CREDIT_CONDITION_INVALID", "%s must be a boolean", key)
			}
		}
	}
	if enabled && normalized[OpenAIAutoResetCredit5hDisabledExtraKey] == true && normalized[OpenAIAutoResetCredit7dDisabledExtraKey] == true {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_AUTO_RESET_CREDIT_CONDITION_REQUIRED", "at least one automatic reset credit condition must be selected")
	}
	for _, key := range []string{
		OpenAIAutoResetCredit5hThresholdExtraKey,
		OpenAIAutoResetCredit7dThresholdExtraKey,
	} {
		raw, ok := normalized[key]
		if !ok {
			if enabled {
				normalized[key] = openAIAutoResetCreditDefaultThreshold
			}
			continue
		}
		value, valid := parseOpenAIAutoResetThreshold(raw)
		if !valid || !isValidOpenAIAutoResetThreshold(value) {
			return nil, infraerrors.Newf(http.StatusBadRequest, "OPENAI_AUTO_RESET_CREDIT_THRESHOLD_INVALID", "%s must be between 0.001 and 1.0", key)
		}
		normalized[key] = value
	}
	return normalized, nil
}

func stripOpenAIAutoResetCreditManagedExtra(extra map[string]any, stripConfig bool) map[string]any {
	if extra == nil {
		return nil
	}
	delete(extra, OpenAIAutoResetCreditStateExtraKey)
	if stripConfig {
		delete(extra, OpenAIAutoResetCreditEnabledExtraKey)
		delete(extra, OpenAIAutoResetCredit5hThresholdExtraKey)
		delete(extra, OpenAIAutoResetCredit7dThresholdExtraKey)
		delete(extra, OpenAIAutoResetCredit5hDisabledExtraKey)
		delete(extra, OpenAIAutoResetCredit7dDisabledExtraKey)
	}
	return extra
}

func parseOpenAIAutoResetThreshold(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func isValidOpenAIAutoResetThreshold(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= openAIAutoResetCreditMinimumThreshold && value <= 1
}

func cloneOpenAIAutoResetExtra(source map[string]any) map[string]any {
	if source == nil {
		return nil
	}
	cloned := make(map[string]any, len(source))
	for key, value := range source {
		cloned[key] = value
	}
	return cloned
}
