package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaivideo"
	"github.com/Wei-Shaw/sub2api/internal/platform/liveattestation"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/cespare/xxhash/v2"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const (
	// ChatGPT internal API for OAuth accounts
	chatgptCodexURL = "https://chatgpt.com/backend-api/codex/responses"
	// OpenAI Platform API for API Key accounts (fallback)
	openaiPlatformAPIURL            = "https://api.openai.com/v1/responses"
	openaiPlatformAPIInputTokensURL = "https://api.openai.com/v1/responses/input_tokens"
	openaiStickySessionTTL          = time.Hour // 粘性会话TTL
	// 与真实 Codex CLI 的 User-Agent 结构对齐：
	// {originator}/{version} ({OS} {OS_version}; {arch}) {terminal}
	// 缺少 OS/架构/终端后缀的形态易被上游指纹识别为非官方客户端。
	// 该后缀是 UA 形态的唯一定义处，buildCodexCLIUserAgent 按运行时版本号复用它。
	codexCLIUserAgentSuffix = " (Ubuntu 22.4.0; x86_64) xterm-256color"
	// codexCLIUserAgent 是编译期兜底 UA；运行时优先使用由后台版本号拼出的规范 UA。
	// 版本段必须来自 codexCLIVersion：UA 与 version 头是同一个版本声明的两个出口，
	// 各自硬编码会漂移成互相矛盾的身份。
	codexCLIUserAgent = openai.CodexDefaultOriginator + "/" + codexCLIVersion + codexCLIUserAgentSuffix
	// codex_cli_only 拒绝时单个请求头日志长度上限（字符）
	codexCLIOnlyHeaderValueMaxBytes = 256

	// OpenAI WS Mode 失败后的重连次数上限（不含首次尝试）。
	// 与 Codex 客户端保持一致：失败后最多重连 5 次。
	openAIWSReconnectRetryLimit = 5
	// 上游错误体只需要提取错误 JSON/日志摘要，默认 512KiB 避免错误风暴叠加大请求体。
	openAIUpstreamErrorBodyReadLimit int64 = 512 << 10
	// OpenAI WS Mode 重连退避默认值（可由配置覆盖）。
	openAIWSRetryBackoffInitialDefault = 120 * time.Millisecond
	openAIWSRetryBackoffMaxDefault     = 2 * time.Second
	openAIWSRetryJitterRatioDefault    = 0.2
	openAICompactSessionSeedKey        = "openai_compact_session_seed"
	openAIUpstreamEndpointContextKey   = "openai_actual_upstream_endpoint"
	// codexCLIVersion 是网关对上游声明的 Codex 客户端版本，同时供 codexCLIUserAgent
	// 与 version 头使用。上游 /backend-api/codex 会按客户端身份进行风控分层，
	// 陈旧版本可能被优先丢弃（HTTP 200 + 流内 server_is_overloaded）；非官方客户端配不出
	// 官方身份时整体回退到本常量，因此它必须跟随官方 CLI 的当前发布版本，
	// 落后多个版本会让这些请求稳定落在被优先丢弃的一侧。
	codexCLIVersion = "0.177.3"
	// Codex 限额快照仅用于后台展示/诊断，不需要每个成功请求都立即落库。
	openAICodexSnapshotPersistMinInterval = 30 * time.Second
	// 配额自动暂停时，超过该时长仍未刷新的 used% 快照视为陈旧，不再据此暂停账号。
	// 被暂停的账号收不到流量，其快照永远不会从上游响应头刷新；该兜底让账号在快照
	// 陈旧时放行一次请求，从而通过正常响应头自愈，而无需等待整个窗口（5h/7d）重置。
	openAICodexAutoPauseStaleAfter = 2 * time.Hour
)

// OpenAI allowed headers whitelist (for non-passthrough).
var openaiAllowedHeaders = map[string]bool{
	"content-type":             true,
	"conversation_id":          true,
	"openai-beta":              true,
	"user-agent":               true,
	"originator":               true,
	"session_id":               true,
	"session-id":               true,
	"thread-id":                true,
	"x-client-request-id":      true,
	"x-codex-parent-thread-id": true,
	"x-openai-subagent":        true,
	"x-codex-beta-features":    true,
	"x-codex-installation-id":  true,
	"x-codex-turn-state":       true,
	"x-codex-turn-metadata":    true,
	"x-codex-window-id":        true,
	responsesLiteHeaderKey:     true,
}

// OpenAI passthrough allowed headers whitelist.
// 透传模式下仅放行这些低风险请求头，避免将非标准/环境噪声头传给上游触发风控。
var openaiPassthroughAllowedHeaders = map[string]bool{
	"accept":                   true,
	"content-type":             true,
	"conversation_id":          true,
	"openai-beta":              true,
	"user-agent":               true,
	"originator":               true,
	"session_id":               true,
	"session-id":               true,
	"thread-id":                true,
	"x-client-request-id":      true,
	"x-codex-parent-thread-id": true,
	"x-openai-subagent":        true,
	"x-codex-beta-features":    true,
	"x-codex-installation-id":  true,
	"x-codex-turn-state":       true,
	"x-codex-turn-metadata":    true,
	"x-codex-window-id":        true,
	responsesLiteHeaderKey:     true,
}

// codex_cli_only 拒绝时记录的请求头白名单（仅用于诊断日志，不参与上游透传）
var codexCLIOnlyDebugHeaderWhitelist = []string{
	"User-Agent",
	"Content-Type",
	"Accept",
	"Accept-Language",
	"OpenAI-Beta",
	"Originator",
	"Session_ID",
	"Conversation_ID",
	"X-Request-ID",
	"X-Client-Request-ID",
	"X-Forwarded-For",
	"X-Real-IP",
}

// OpenAICodexUsageSnapshot represents Codex API usage limits from response headers
type OpenAICodexUsageSnapshot struct {
	PrimaryUsedPercent          *float64 `json:"primary_used_percent,omitempty"`
	PrimaryResetAfterSeconds    *int     `json:"primary_reset_after_seconds,omitempty"`
	PrimaryWindowMinutes        *int     `json:"primary_window_minutes,omitempty"`
	SecondaryUsedPercent        *float64 `json:"secondary_used_percent,omitempty"`
	SecondaryResetAfterSeconds  *int     `json:"secondary_reset_after_seconds,omitempty"`
	SecondaryWindowMinutes      *int     `json:"secondary_window_minutes,omitempty"`
	PrimaryOverSecondaryPercent *float64 `json:"primary_over_secondary_percent,omitempty"`
	UpdatedAt                   string   `json:"updated_at,omitempty"`
}

// NormalizedCodexLimits contains normalized 5h/7d rate limit data
type NormalizedCodexLimits struct {
	Used5hPercent   *float64
	Reset5hSeconds  *int
	Window5hMinutes *int
	Used7dPercent   *float64
	Reset7dSeconds  *int
	Window7dMinutes *int
}

// Normalize converts primary/secondary fields to canonical 5h/7d fields.
// Strategy: Compare window_minutes to determine which is 5h vs 7d.
// Returns nil if snapshot is nil or has no useful data.
func (s *OpenAICodexUsageSnapshot) Normalize() *NormalizedCodexLimits {
	if s == nil {
		return nil
	}

	result := &NormalizedCodexLimits{}

	primaryMins := 0
	secondaryMins := 0
	hasPrimaryWindow := false
	hasSecondaryWindow := false

	if s.PrimaryWindowMinutes != nil {
		primaryMins = *s.PrimaryWindowMinutes
		hasPrimaryWindow = true
	}
	if s.SecondaryWindowMinutes != nil {
		secondaryMins = *s.SecondaryWindowMinutes
		hasSecondaryWindow = true
	}

	// Determine mapping based on window_minutes
	use5hFromPrimary := false
	use7dFromPrimary := false

	if hasPrimaryWindow && hasSecondaryWindow {
		// Both known: smaller window is 5h, larger is 7d
		if primaryMins < secondaryMins {
			use5hFromPrimary = true
		} else {
			use7dFromPrimary = true
		}
	} else if hasPrimaryWindow {
		// Only primary known: classify by threshold (<=360 min = 6h -> 5h window)
		if primaryMins <= 360 {
			use5hFromPrimary = true
		} else {
			use7dFromPrimary = true
		}
	} else if hasSecondaryWindow {
		// Only secondary known: classify by threshold
		if secondaryMins <= 360 {
			// 5h from secondary, so primary (if any data) is 7d
			use7dFromPrimary = true
		} else {
			// 7d from secondary, so primary (if any data) is 5h
			use5hFromPrimary = true
		}
	} else {
		// No window_minutes: fall back to legacy assumption (primary=7d, secondary=5h)
		use7dFromPrimary = true
	}

	// Assign values
	if use5hFromPrimary {
		result.Used5hPercent = s.PrimaryUsedPercent
		result.Reset5hSeconds = s.PrimaryResetAfterSeconds
		result.Window5hMinutes = s.PrimaryWindowMinutes
		result.Used7dPercent = s.SecondaryUsedPercent
		result.Reset7dSeconds = s.SecondaryResetAfterSeconds
		result.Window7dMinutes = s.SecondaryWindowMinutes
	} else if use7dFromPrimary {
		result.Used7dPercent = s.PrimaryUsedPercent
		result.Reset7dSeconds = s.PrimaryResetAfterSeconds
		result.Window7dMinutes = s.PrimaryWindowMinutes
		result.Used5hPercent = s.SecondaryUsedPercent
		result.Reset5hSeconds = s.SecondaryResetAfterSeconds
		result.Window5hMinutes = s.SecondaryWindowMinutes
	}

	return result
}

// OpenAIUsage represents OpenAI API response usage
type OpenAIUsage struct {
	InputTokens                 int `json:"input_tokens"`
	ImageInputTokens            int `json:"image_input_tokens,omitempty"`
	ImageCacheReadTokens        int `json:"image_cache_read_tokens,omitempty"`
	OutputTokens                int `json:"output_tokens"`
	CacheCreationInputTokens    int `json:"cache_creation_input_tokens,omitempty"`
	CacheCreation5mTokens       int `json:"cache_creation_5m_tokens,omitempty"`
	CacheCreation1hTokens       int `json:"cache_creation_1h_tokens,omitempty"`
	CacheCreation30mInputTokens int `json:"cache_creation_30m_input_tokens,omitempty"`
	CacheCreation12hInputTokens int `json:"cache_creation_12h_input_tokens,omitempty"`
	CacheReadInputTokens        int `json:"cache_read_input_tokens,omitempty"`
	ImageOutputTokens           int `json:"image_output_tokens,omitempty"`

	// Per-turn service-tier metadata for multi-turn loops (e.g. server-side video_read)
	// so each turn is priced using its own credential-resolved tier.
	RequestedServiceTier  string `json:"-"`
	ObservedServiceTier   string `json:"-"`
	HasTurnServiceTier    bool   `json:"-"`
	BillingServiceTier    string `json:"-"`
	HasBillingServiceTier bool   `json:"-"`

	cacheCreationInputTokensPresent bool
}

// OpenAIForwardResult represents the result of forwarding
type OpenAIForwardResult struct {
	RequestID  string
	ResponseID string
	// UpstreamHeaders 是直接上游的响应头，用于按账户配置解析上游请求标识。
	UpstreamHeaders http.Header
	Usage           OpenAIUsage
	// TurnUsages preserves per-turn usage slices for server-side multi-turn loops
	// (such as video_read) so context-tier pricing evaluates each turn individually
	// while Usage retains the client-facing aggregate totals.
	TurnUsages []OpenAIUsage
	Model      string // 原始模型（用于响应和日志显示）
	// BillingModel is the model used for cost calculation.
	// When non-empty, CalculateCost uses this instead of Model.
	// This is set by the Anthropic Messages conversion path where
	// the mapped upstream model differs from the client-facing model.
	BillingModel string
	// UpstreamModel is the actual model sent to the upstream provider after mapping.
	// Empty when no mapping was applied (requested model was used as-is).
	UpstreamModel string
	// UpstreamResponseModel is captured from the raw successful upstream
	// response before any client-facing rewrite or protocol conversion.
	UpstreamResponseModel         string
	UpstreamResponseModelConflict bool
	// UpstreamResponseServiceTier is the tier the upstream reports having used
	// (response service_tier: "priority" / "default" / "flex" / ...); "" when not declared.
	UpstreamResponseServiceTier string
	// UpstreamEndpoint is the actual upstream API path used for this request.
	// It avoids guessing when one downstream protocol can use multiple upstream endpoints.
	UpstreamEndpoint string
	// ServiceTier is the final tier sent upstream after policy rewriting.
	// The upstream response declaration remains separate above and is reconciled
	// at usage-recording time, where the credential protocol is available.
	ServiceTier *string
	// ReasoningEffort is extracted from request body (reasoning.effort) or derived from model suffix
	// after group policy rewriting and model-family remapping.
	// Stored for usage records display; nil means not provided / not applicable.
	ReasoningEffort *string
	// RequestedReasoningEffort is the client-requested effort before mapping.
	// Empty/nil means it should fall back to ReasoningEffort at persistence.
	RequestedReasoningEffort *string
	Stream                   bool
	OpenAIWSMode             bool
	// UpstreamTerminalEvent is the normalized terminal event observed on an
	// upstream Responses WebSocket turn. Empty preserves legacy/non-WS success.
	UpstreamTerminalEvent string
	ResponseHeaders       http.Header
	Duration              time.Duration
	FirstTokenMs          *int
	ClientDisconnect      bool
	ImageCount            int
	// ImageEndpoint 标记请求来自专用图片端点；分组 image_count_billing 开关
	// 只对这类请求生效，混合 Responses/Chat/WS 请求仍按 token 计费。
	ImageEndpoint      bool
	ImageSize          string
	ImageInputSize     string
	ImageOutputSize    string
	ImageOutputSizes   []string
	ImageSizeSource    string
	ImageSizeBreakdown map[string]int
	VideoCount         int
	VideoResolution    string
	// VideoDurationSeconds 是提交时请求的生成时长（xAI 按输出秒数计费），已归一化到 1-15 秒。
	VideoDurationSeconds int
	// WebSearchCalls 是 Codex alpha/search 网页搜索调用次数（每次成功请求为 1）。
	// 上游不返回 usage 字段，>0 时走按次计费（分组单价 × 次数 × 倍率）。
	WebSearchCalls int
	// SearchCount is Grok-native web_search / tool search call count (per 1k pricing).
	SearchCount int
	// AudioUsage carries Voice billing units when present.
	AudioUsage *AudioUsage

	wsReplayInput                []json.RawMessage
	wsReplayInputExists          bool
	wsReplayOutputsComplete      bool
	wsAccountFailoverReplayInput []json.RawMessage
}

// SucceededForScheduling reports whether this result is an upstream success
// that may clear model-scoped transient state. The zero value remains a success
// for existing non-WS callers.
func (r *OpenAIForwardResult) SucceededForScheduling() bool {
	if r == nil || !r.OpenAIWSMode || r.UpstreamTerminalEvent == "" {
		return true
	}
	switch r.UpstreamTerminalEvent {
	case "response.completed", "response.done":
		return true
	default:
		return false
	}
}

const openAIResponsesUpstreamEndpoint = "/v1/responses"

// stampOpenAIResponsesUpstreamEndpoint records that this attempt hit the
// Responses API. OpenCode Go / CN accounts cannot derive that from inbound
// path (DeriveUpstreamEndpoint falls back to the client URL).
func stampOpenAIResponsesUpstreamEndpoint(c *gin.Context, result *OpenAIForwardResult) {
	SetActualOpenAIUpstreamEndpoint(c, openAIResponsesUpstreamEndpoint)
	if result == nil {
		return
	}
	if strings.TrimSpace(result.UpstreamEndpoint) == "" {
		result.UpstreamEndpoint = openAIResponsesUpstreamEndpoint
	}
}

// SetActualOpenAIUpstreamEndpoint records the endpoint selected by the current
// forwarding attempt. It covers error paths where no OpenAIForwardResult is
// available for usage and operations logging.
func SetActualOpenAIUpstreamEndpoint(c *gin.Context, endpoint string) {
	if c == nil {
		return
	}
	if endpoint = strings.TrimSpace(endpoint); endpoint != "" {
		c.Set(openAIUpstreamEndpointContextKey, endpoint)
	}
}

// ClearActualOpenAIUpstreamEndpoint 清理当前转发尝试记录的端点。
// Handler 会在账号 failover 尝试间复用同一个 Gin context，因此每次尝试
// 都必须从无残留状态开始。
func ClearActualOpenAIUpstreamEndpoint(c *gin.Context) {
	if c == nil {
		return
	}
	c.Set(openAIUpstreamEndpointContextKey, "")
}

// GetActualOpenAIUpstreamEndpoint returns the endpoint recorded by the latest
// forwarding attempt in this request.
func GetActualOpenAIUpstreamEndpoint(c *gin.Context) string {
	if c == nil {
		return ""
	}
	value, exists := c.Get(openAIUpstreamEndpointContextKey)
	if !exists {
		return ""
	}
	endpoint, _ := value.(string)
	return strings.TrimSpace(endpoint)
}

type OpenAIWSRetryMetricsSnapshot struct {
	RetryAttemptsTotal            int64 `json:"retry_attempts_total"`
	RetryBackoffMsTotal           int64 `json:"retry_backoff_ms_total"`
	RetryExhaustedTotal           int64 `json:"retry_exhausted_total"`
	NonRetryableFastFallbackTotal int64 `json:"non_retryable_fast_fallback_total"`
}

type OpenAICompatibilityFallbackMetricsSnapshot struct {
	SessionHashLegacyReadFallbackTotal int64   `json:"session_hash_legacy_read_fallback_total"`
	SessionHashLegacyReadFallbackHit   int64   `json:"session_hash_legacy_read_fallback_hit"`
	SessionHashLegacyDualWriteTotal    int64   `json:"session_hash_legacy_dual_write_total"`
	SessionHashLegacyReadHitRate       float64 `json:"session_hash_legacy_read_hit_rate"`

	MetadataLegacyFallbackIsMaxTokensOneHaikuTotal int64 `json:"metadata_legacy_fallback_is_max_tokens_one_haiku_total"`
	MetadataLegacyFallbackThinkingEnabledTotal     int64 `json:"metadata_legacy_fallback_thinking_enabled_total"`
	MetadataLegacyFallbackPrefetchedStickyAccount  int64 `json:"metadata_legacy_fallback_prefetched_sticky_account_total"`
	MetadataLegacyFallbackPrefetchedStickyGroup    int64 `json:"metadata_legacy_fallback_prefetched_sticky_group_total"`
	MetadataLegacyFallbackSingleAccountRetryTotal  int64 `json:"metadata_legacy_fallback_single_account_retry_total"`
	MetadataLegacyFallbackAccountSwitchCountTotal  int64 `json:"metadata_legacy_fallback_account_switch_count_total"`
	MetadataLegacyFallbackTotal                    int64 `json:"metadata_legacy_fallback_total"`
}

type openAIWSRetryMetrics struct {
	retryAttempts            atomic.Int64
	retryBackoffMs           atomic.Int64
	retryExhausted           atomic.Int64
	nonRetryableFastFallback atomic.Int64
}

const (
	// codexSnapshotSpikeDeltaPercent: 5h/7d 水位相对上次落盘值向上跳变 >= 5% 时穿透 30s 节流立即落盘。
	codexSnapshotSpikeDeltaPercent = 5.0
	// codexSnapshotResetDropPercent: 5h/7d 水位相对上次落盘值大幅回落 >= 20%（且确认窗口重置）时穿透节流立即落盘。
	codexSnapshotResetDropPercent = 20.0
	// codexSnapshotWindowResetAdvanceMin: 判定新快照属于下一重置周期所需的 resetAt 最小前移量，
	// 用于吸收上下游时钟/取整抖动并拦截同窗口迟到低水位响应。
	codexSnapshotWindowResetAdvanceMin = time.Minute
	// openAICodexThresholdBridgeBlockDuration: UpdateExtra 落盘前/PG SetTempUnschedulable 落盘后
	// 仅使用短周期内存桥接锁封堵并发穿透窗口，绝不写入数小时/数天的长周期内存锁。
	openAICodexThresholdBridgeBlockDuration = 10 * time.Second
)

type codexSnapshotMetrics struct {
	used5h    float64
	has5h     bool
	resetAt5h time.Time
	used7d    float64
	has7d     bool
	resetAt7d time.Time
	thresh5h  float64 // effective 5h threshold in (0, 100]; <=0 means disabled
	thresh7d  float64 // effective 7d threshold in (0, 100]; <=0 means disabled
}

type codexSnapshotPersistJob struct {
	baseCtx             context.Context
	accountID           int64
	evalAccount         *Account
	updates             map[string]any
	metrics             codexSnapshotMetrics
	now                 time.Time
	thresholdBreached   bool
	bridgeBlockGen      uint64
	primaryIs5h         bool
	primaryIs5hExplicit bool
	primaryIs5hSet      bool
}

type codexSnapshotThrottleEntry struct {
	hasLast         bool
	lastPersistTime time.Time
	hasLast5h       bool
	last5h          float64
	lastResetAt5h   time.Time
	hasLast7d       bool
	last7d          float64
	lastResetAt7d   time.Time

	inFlight          bool
	inFlightAt        time.Time
	hasInFlight5h     bool
	inFlight5h        float64
	inFlightResetAt5h time.Time
	hasInFlight7d     bool
	inFlight7d        float64
	inFlightResetAt7d time.Time

	pending *codexSnapshotPersistJob
}

type accountWriteThrottle struct {
	minInterval      time.Duration
	mu               sync.Mutex
	lastByID         map[int64]time.Time
	codexByID        map[int64]*codexSnapshotThrottleEntry
	lastEvictAt      time.Time
	lastCodexEvictAt time.Time
}

func newAccountWriteThrottle(minInterval time.Duration) *accountWriteThrottle {
	return &accountWriteThrottle{
		minInterval: minInterval,
		lastByID:    make(map[int64]time.Time),
		codexByID:   make(map[int64]*codexSnapshotThrottleEntry),
	}
}

func (t *accountWriteThrottle) evictMinInterval() time.Duration {
	if t != nil && t.minInterval > 30*time.Second {
		return t.minInterval
	}
	return 30 * time.Second
}

func (t *accountWriteThrottle) Allow(id int64, now time.Time) bool {
	if t == nil || id <= 0 || t.minInterval <= 0 {
		return true
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if last, ok := t.lastByID[id]; ok && now.Sub(last) < t.minInterval {
		return false
	}
	t.lastByID[id] = now

	if len(t.lastByID) > 4096 && (t.lastEvictAt.IsZero() || now.Sub(t.lastEvictAt) >= t.evictMinInterval()) {
		t.lastEvictAt = now
		cutoff := now.Add(-4 * t.minInterval)
		for accountID, writtenAt := range t.lastByID {
			if writtenAt.Before(cutoff) {
				delete(t.lastByID, accountID)
			}
		}
	}

	return true
}

// codexWindowIsRealReset reports whether a >=20% utilization drop indicates a
// genuine window rollover rather than an out-of-order lower-watermark response
// from the same window.
func codexWindowIsRealReset(curResetAt, baseResetAt time.Time) bool {
	if curResetAt.IsZero() && baseResetAt.IsZero() {
		return true
	}
	if !curResetAt.IsZero() && !baseResetAt.IsZero() {
		return curResetAt.Sub(baseResetAt) > codexSnapshotWindowResetAdvanceMin
	}
	return false
}

// codexWindowShouldAdvance reports whether an incoming reading for one window
// (5h or 7d) should replace the baseline/pending reading for that same window.
// Within the same window it strictly preserves the monotonic high watermark;
// across a genuine window rollover (resetAt advanced by >1m) it accepts the new
// window even when utilization dropped.
func codexWindowShouldAdvance(
	curHas bool, curUsed float64, curResetAt time.Time,
	baseHas bool, baseUsed float64, baseResetAt time.Time,
) bool {
	if !curHas {
		return false
	}
	if !baseHas {
		return true
	}
	if !curResetAt.IsZero() && !baseResetAt.IsZero() {
		if curResetAt.Sub(baseResetAt) > codexSnapshotWindowResetAdvanceMin {
			return true
		}
		if baseResetAt.Sub(curResetAt) > codexSnapshotWindowResetAdvanceMin {
			return false
		}
		return curUsed >= baseUsed
	}
	if curUsed >= baseUsed {
		return true
	}
	if curResetAt.IsZero() && baseResetAt.IsZero() && baseUsed-curUsed >= codexSnapshotResetDropPercent {
		return true
	}
	return false
}

func windowShouldBypassCodexThrottle(
	hasCur bool, cur float64, curResetAt time.Time,
	hasBase bool, base float64, baseResetAt time.Time,
	thresh float64,
) bool {
	if !hasCur {
		return false
	}
	if !hasBase {
		return true
	}
	// 迟到的旧周期响应绝不穿透节流
	if !curResetAt.IsZero() && !baseResetAt.IsZero() && baseResetAt.Sub(curResetAt) > codexSnapshotWindowResetAdvanceMin {
		return false
	}
	// 向上陡增 >= 5% 立即穿透
	if cur-base >= codexSnapshotSpikeDeltaPercent {
		return true
	}
	// 向下大幅回落 >= 20%：仅在新 resetAt 明确晚于基准 resetAt（>1m）或两者均无有效 resetAt 时判定为真实窗口重置
	if base-cur >= codexSnapshotResetDropPercent && codexWindowIsRealReset(curResetAt, baseResetAt) {
		return true
	}
	// 越过有效阈值，或处于高危区继续攀升时立即穿透；同水位不重复穿透
	if thresh > 0 && thresh <= 100 && cur >= thresh && (base < thresh || cur > base) {
		return true
	}
	return false
}

func codexSnapshotShouldPersist(
	minInterval time.Duration,
	now time.Time,
	hasBase bool,
	baseTime time.Time,
	hasBase5h bool,
	base5h float64,
	baseResetAt5h time.Time,
	hasBase7d bool,
	base7d float64,
	baseResetAt7d time.Time,
	metrics codexSnapshotMetrics,
) bool {
	if minInterval <= 0 || !hasBase {
		return true
	}
	if now.Sub(baseTime) >= minInterval {
		return true
	}
	if windowShouldBypassCodexThrottle(metrics.has5h, metrics.used5h, metrics.resetAt5h, hasBase5h, base5h, baseResetAt5h, metrics.thresh5h) {
		return true
	}
	if windowShouldBypassCodexThrottle(metrics.has7d, metrics.used7d, metrics.resetAt7d, hasBase7d, base7d, baseResetAt7d, metrics.thresh7d) {
		return true
	}
	return false
}

var (
	codex5hCanonicalKeys = [...]string{
		"codex_5h_used_percent",
		"codex_5h_reset_after_seconds",
		"codex_5h_window_minutes",
		"codex_5h_reset_at",
	}
	codex7dCanonicalKeys = [...]string{
		"codex_7d_used_percent",
		"codex_7d_reset_after_seconds",
		"codex_7d_window_minutes",
		"codex_7d_reset_at",
	}
	codexPrimaryRawKeys = [...]string{
		"codex_primary_used_percent",
		"codex_primary_reset_after_seconds",
		"codex_primary_window_minutes",
	}
	codexSecondaryRawKeys = [...]string{
		"codex_secondary_used_percent",
		"codex_secondary_reset_after_seconds",
		"codex_secondary_window_minutes",
	}
)

func isCodexWindowScopedExtraKey(key string) bool {
	switch key {
	case "codex_5h_used_percent", "codex_5h_reset_after_seconds", "codex_5h_window_minutes", "codex_5h_reset_at",
		"codex_7d_used_percent", "codex_7d_reset_after_seconds", "codex_7d_window_minutes", "codex_7d_reset_at",
		"codex_primary_used_percent", "codex_primary_reset_after_seconds", "codex_primary_window_minutes",
		"codex_secondary_used_percent", "codex_secondary_reset_after_seconds", "codex_secondary_window_minutes":
		return true
	default:
		return false
	}
}

// codexUpdatesPrimaryIs5h mirrors OpenAICodexUsageSnapshot.Normalize to identify
// whether codex_primary_* belongs to the 5h window (true) or the 7d window (false).
// The second return value reports whether window_minutes explicitly determined
// the orientation (true) vs. falling back to legacy primary=7d (false).
func codexUpdatesPrimaryIs5h(updates map[string]any) (primaryIs5h bool, explicit bool) {
	pMin, hasP := resolveAccountExtraNumber(updates, "codex_primary_window_minutes")
	sMin, hasS := resolveAccountExtraNumber(updates, "codex_secondary_window_minutes")
	if hasP && hasS {
		return pMin < sMin, true
	}
	if hasP {
		return pMin <= 360, true
	}
	if hasS {
		return sMin > 360, true
	}
	return false, false
}

func codexJobPrimaryIs5h(job *codexSnapshotPersistJob) (primaryIs5h bool, explicit bool) {
	if job == nil {
		return false, false
	}
	if job.primaryIs5hSet {
		return job.primaryIs5h, job.primaryIs5hExplicit
	}
	return codexUpdatesPrimaryIs5h(job.updates)
}

func copyCodexWindowExtraKeysMapped(dst, src map[string]any, window string, srcPrimaryIs5h, dstPrimaryIs5h bool) {
	if len(src) == 0 {
		return
	}
	var canonical, srcRaw, dstRaw []string
	if window == "5h" {
		canonical = codex5hCanonicalKeys[:]
		if srcPrimaryIs5h {
			srcRaw = codexPrimaryRawKeys[:]
		} else {
			srcRaw = codexSecondaryRawKeys[:]
		}
		if dstPrimaryIs5h {
			dstRaw = codexPrimaryRawKeys[:]
		} else {
			dstRaw = codexSecondaryRawKeys[:]
		}
	} else {
		canonical = codex7dCanonicalKeys[:]
		if srcPrimaryIs5h {
			srcRaw = codexSecondaryRawKeys[:]
		} else {
			srcRaw = codexPrimaryRawKeys[:]
		}
		if dstPrimaryIs5h {
			dstRaw = codexSecondaryRawKeys[:]
		} else {
			dstRaw = codexPrimaryRawKeys[:]
		}
	}
	for _, k := range canonical {
		if v, ok := src[k]; ok {
			dst[k] = v
		}
	}
	for i := range srcRaw {
		if v, ok := src[srcRaw[i]]; ok {
			dst[dstRaw[i]] = v
		}
	}
}

func deleteCodexWindowExtraKeys(updates map[string]any, window string, primaryIs5h bool) {
	if len(updates) == 0 {
		return
	}
	var canonical, raw []string
	if window == "5h" {
		canonical = codex5hCanonicalKeys[:]
		if primaryIs5h {
			raw = codexPrimaryRawKeys[:]
		} else {
			raw = codexSecondaryRawKeys[:]
		}
	} else {
		canonical = codex7dCanonicalKeys[:]
		if primaryIs5h {
			raw = codexSecondaryRawKeys[:]
		} else {
			raw = codexPrimaryRawKeys[:]
		}
	}
	for _, k := range canonical {
		delete(updates, k)
	}
	for _, k := range raw {
		delete(updates, k)
	}
}

// sanitizeRegressedCodexWindowAgainstBase strips same-window lower-watermark
// keys from a newly accepted job so an out-of-order stale reading on one window
// (paired with a legitimate spike on the other window) cannot overwrite a higher
// committed, in-flight, or pending watermark in DB.
// Stripped window metrics are cleared (has5h/has7d = false) rather than forged
// with baseline values so a subsequent DB write never falsely commits an
// unpersisted in-flight watermark into entry.last*.
func sanitizeRegressedCodexWindowAgainstBase(
	job *codexSnapshotPersistJob,
	hasBase5h bool, base5h float64, baseResetAt5h time.Time,
	hasBase7d bool, base7d float64, baseResetAt7d time.Time,
) {
	if job == nil {
		return
	}
	strip5h := hasBase5h && job.metrics.has5h && !codexWindowShouldAdvance(
		job.metrics.has5h, job.metrics.used5h, job.metrics.resetAt5h,
		hasBase5h, base5h, baseResetAt5h,
	)
	strip7d := hasBase7d && job.metrics.has7d && !codexWindowShouldAdvance(
		job.metrics.has7d, job.metrics.used7d, job.metrics.resetAt7d,
		hasBase7d, base7d, baseResetAt7d,
	)
	if !strip5h && !strip7d {
		return
	}
	// Precompute orientation once on the unmodified map before mutating keys
	// so stripping one slot never corrupts slot classification for the other
	// (e.g. dual short windows 120m/300m).
	primaryIs5h, explicit := codexJobPrimaryIs5h(job)
	job.primaryIs5h = primaryIs5h
	job.primaryIs5hExplicit = explicit
	job.primaryIs5hSet = true

	if len(job.updates) > 0 {
		cloned := make(map[string]any, len(job.updates))
		for k, v := range job.updates {
			cloned[k] = v
		}
		if strip5h {
			deleteCodexWindowExtraKeys(cloned, "5h", primaryIs5h)
		}
		if strip7d {
			deleteCodexWindowExtraKeys(cloned, "7d", primaryIs5h)
		}
		delete(cloned, "codex_primary_over_secondary_percent")
		job.updates = cloned
	}
	if job.evalAccount != nil && len(job.evalAccount.Extra) > 0 {
		clonedAcc := *job.evalAccount
		clonedExtra := make(map[string]any, len(job.evalAccount.Extra))
		for k, v := range job.evalAccount.Extra {
			clonedExtra[k] = v
		}
		if strip5h {
			deleteCodexWindowExtraKeys(clonedExtra, "5h", primaryIs5h)
		}
		if strip7d {
			deleteCodexWindowExtraKeys(clonedExtra, "7d", primaryIs5h)
		}
		delete(clonedExtra, "codex_primary_over_secondary_percent")
		clonedAcc.Extra = clonedExtra
		job.evalAccount = &clonedAcc
	}
	if strip5h {
		job.metrics.has5h = false
		job.metrics.used5h = 0
		job.metrics.resetAt5h = time.Time{}
	}
	if strip7d {
		job.metrics.has7d = false
		job.metrics.used7d = 0
		job.metrics.resetAt7d = time.Time{}
	}
	breached5h := job.metrics.has5h && job.metrics.thresh5h > 0 && job.metrics.thresh5h <= 100 && job.metrics.used5h >= job.metrics.thresh5h
	breached7d := job.metrics.has7d && job.metrics.thresh7d > 0 && job.metrics.thresh7d <= 100 && job.metrics.used7d >= job.metrics.thresh7d
	job.thresholdBreached = breached5h || breached7d
}

// mergeCodexSnapshotPersistJobs coalesces an incoming job into an existing
// pending job while independently maintaining per-window (5h / 7d) monotonic
// high watermarks within the same reset cycle and preserving consistent
// primary/secondary raw-key orientation.
func mergeCodexSnapshotPersistJobs(existing, incoming *codexSnapshotPersistJob) *codexSnapshotPersistJob {
	if existing == nil {
		return incoming
	}
	if incoming == nil {
		return existing
	}

	take5h := codexWindowShouldAdvance(
		incoming.metrics.has5h, incoming.metrics.used5h, incoming.metrics.resetAt5h,
		existing.metrics.has5h, existing.metrics.used5h, existing.metrics.resetAt5h,
	)
	take7d := codexWindowShouldAdvance(
		incoming.metrics.has7d, incoming.metrics.used7d, incoming.metrics.resetAt7d,
		existing.metrics.has7d, existing.metrics.used7d, existing.metrics.resetAt7d,
	)

	existingPrimaryIs5h, existingExplicit := codexJobPrimaryIs5h(existing)
	incomingPrimaryIs5h, incomingExplicit := codexJobPrimaryIs5h(incoming)
	targetPrimaryIs5h := existingPrimaryIs5h
	targetExplicit := existingExplicit
	if incomingExplicit {
		targetPrimaryIs5h = incomingPrimaryIs5h
		targetExplicit = true
	} else if !existingExplicit {
		targetPrimaryIs5h = incomingPrimaryIs5h
	}

	mergedUpdates := make(map[string]any, len(existing.updates)+len(incoming.updates))
	for k, v := range existing.updates {
		if !isCodexWindowScopedExtraKey(k) && k != "codex_primary_over_secondary_percent" {
			mergedUpdates[k] = v
		}
	}
	for k, v := range incoming.updates {
		if !isCodexWindowScopedExtraKey(k) && k != "codex_primary_over_secondary_percent" {
			mergedUpdates[k] = v
		}
	}
	if take5h && take7d {
		if incomingPrimaryIs5h == targetPrimaryIs5h {
			if v, ok := incoming.updates["codex_primary_over_secondary_percent"]; ok {
				mergedUpdates["codex_primary_over_secondary_percent"] = v
			}
		}
	} else if !take5h && !take7d {
		if existingPrimaryIs5h == targetPrimaryIs5h {
			if v, ok := existing.updates["codex_primary_over_secondary_percent"]; ok {
				mergedUpdates["codex_primary_over_secondary_percent"] = v
			}
		}
	}
	if take5h {
		copyCodexWindowExtraKeysMapped(mergedUpdates, incoming.updates, "5h", incomingPrimaryIs5h, targetPrimaryIs5h)
	} else {
		copyCodexWindowExtraKeysMapped(mergedUpdates, existing.updates, "5h", existingPrimaryIs5h, targetPrimaryIs5h)
	}
	if take7d {
		copyCodexWindowExtraKeysMapped(mergedUpdates, incoming.updates, "7d", incomingPrimaryIs5h, targetPrimaryIs5h)
	} else {
		copyCodexWindowExtraKeysMapped(mergedUpdates, existing.updates, "7d", existingPrimaryIs5h, targetPrimaryIs5h)
	}

	mergedMetrics := existing.metrics
	if incoming.metrics.thresh5h > 0 {
		mergedMetrics.thresh5h = incoming.metrics.thresh5h
	}
	if incoming.metrics.thresh7d > 0 {
		mergedMetrics.thresh7d = incoming.metrics.thresh7d
	}
	if take5h {
		mergedMetrics.has5h = incoming.metrics.has5h
		mergedMetrics.used5h = incoming.metrics.used5h
		mergedMetrics.resetAt5h = incoming.metrics.resetAt5h
	}
	if take7d {
		mergedMetrics.has7d = incoming.metrics.has7d
		mergedMetrics.used7d = incoming.metrics.used7d
		mergedMetrics.resetAt7d = incoming.metrics.resetAt7d
	}

	mergedNow := existing.now
	if incoming.now.After(mergedNow) {
		mergedNow = incoming.now
	}
	baseCtx := incoming.baseCtx
	if baseCtx == nil {
		baseCtx = existing.baseCtx
	}
	bridgeGen := existing.bridgeBlockGen
	if incoming.bridgeBlockGen != 0 {
		bridgeGen = incoming.bridgeBlockGen
	}

	breached5h := mergedMetrics.has5h && mergedMetrics.thresh5h > 0 && mergedMetrics.thresh5h <= 100 && mergedMetrics.used5h >= mergedMetrics.thresh5h
	breached7d := mergedMetrics.has7d && mergedMetrics.thresh7d > 0 && mergedMetrics.thresh7d <= 100 && mergedMetrics.used7d >= mergedMetrics.thresh7d
	thresholdBreached := breached5h || breached7d
	if !thresholdBreached {
		if (!take5h && existing.thresholdBreached) || (!take7d && existing.thresholdBreached) || (take5h && take7d && incoming.thresholdBreached) {
			thresholdBreached = true
		}
	}

	var evalAccount *Account
	if incoming.evalAccount != nil {
		evalAccount = cloneAccountWithCodexUpdates(incoming.evalAccount, mergedUpdates, mergedNow)
	} else if existing.evalAccount != nil {
		evalAccount = cloneAccountWithCodexUpdates(existing.evalAccount, mergedUpdates, mergedNow)
	}

	return &codexSnapshotPersistJob{
		baseCtx:             baseCtx,
		accountID:           incoming.accountID,
		evalAccount:         evalAccount,
		updates:             mergedUpdates,
		metrics:             mergedMetrics,
		now:                 mergedNow,
		thresholdBreached:   thresholdBreached,
		bridgeBlockGen:      bridgeGen,
		primaryIs5h:         targetPrimaryIs5h,
		primaryIs5hExplicit: targetExplicit,
		primaryIs5hSet:      true,
	}
}

// TryBeginCodexSnapshot evaluates state-aware Codex snapshot throttling and
// serializes per-account DB writes via in-flight coalescing.
//
// Returns:
//   - accepted: whether this snapshot should be persisted (immediately or after the in-flight write finishes);
//   - startWorker: whether the caller must launch the per-account persist worker goroutine.
func (t *accountWriteThrottle) TryBeginCodexSnapshot(
	id int64,
	now time.Time,
	metrics codexSnapshotMetrics,
	job *codexSnapshotPersistJob,
) (accepted bool, startWorker bool) {
	if t == nil || id <= 0 {
		return true, true
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.codexByID == nil {
		t.codexByID = make(map[int64]*codexSnapshotThrottleEntry)
	}
	entry := t.codexByID[id]

	// Layer baseline: committed -> inFlight -> pending so we never drop a window
	// and never duplicate identical watermarks during an in-flight write.
	var (
		hasBase       bool
		baseTime      time.Time
		hasBase5h     bool
		base5h        float64
		baseResetAt5h time.Time
		hasBase7d     bool
		base7d        float64
		baseResetAt7d time.Time
	)
	if entry != nil {
		if entry.hasLast {
			hasBase = true
			baseTime = entry.lastPersistTime
			hasBase5h = entry.hasLast5h
			base5h = entry.last5h
			baseResetAt5h = entry.lastResetAt5h
			hasBase7d = entry.hasLast7d
			base7d = entry.last7d
			baseResetAt7d = entry.lastResetAt7d
		}
		if entry.inFlight {
			hasBase = true
			baseTime = entry.inFlightAt
			if entry.hasInFlight5h {
				hasBase5h = true
				base5h = entry.inFlight5h
				baseResetAt5h = entry.inFlightResetAt5h
			}
			if entry.hasInFlight7d {
				hasBase7d = true
				base7d = entry.inFlight7d
				baseResetAt7d = entry.inFlightResetAt7d
			}
		}
		if entry.pending != nil {
			hasBase = true
			baseTime = entry.pending.now
			if entry.pending.metrics.has5h {
				hasBase5h = true
				base5h = entry.pending.metrics.used5h
				baseResetAt5h = entry.pending.metrics.resetAt5h
			}
			if entry.pending.metrics.has7d {
				hasBase7d = true
				base7d = entry.pending.metrics.used7d
				baseResetAt7d = entry.pending.metrics.resetAt7d
			}
		}
	}

	if !codexSnapshotShouldPersist(
		t.minInterval, now, hasBase, baseTime,
		hasBase5h, base5h, baseResetAt5h,
		hasBase7d, base7d, baseResetAt7d,
		metrics,
	) {
		return false, false
	}

	// Sanitize regressed windows against the full layered baseline (last + inFlight + pending)
	// before accepting or merging. If every window carried by this job was stripped (or the
	// snapshot had no window readings at all), drop it completely instead of refreshing
	// codex_usage_updated_at on stale data.
	if job != nil {
		sanitizeRegressedCodexWindowAgainstBase(job, hasBase5h, base5h, baseResetAt5h, hasBase7d, base7d, baseResetAt7d)
		if !job.metrics.has5h && !job.metrics.has7d {
			return false, false
		}
		metrics = job.metrics
	} else {
		valid5h := metrics.has5h && !(hasBase5h && !codexWindowShouldAdvance(metrics.has5h, metrics.used5h, metrics.resetAt5h, hasBase5h, base5h, baseResetAt5h))
		valid7d := metrics.has7d && !(hasBase7d && !codexWindowShouldAdvance(metrics.has7d, metrics.used7d, metrics.resetAt7d, hasBase7d, base7d, baseResetAt7d))
		if !valid5h && !valid7d {
			return false, false
		}
	}

	if entry == nil {
		entry = &codexSnapshotThrottleEntry{}
		t.codexByID[id] = entry
	}

	if entry.inFlight {
		if job != nil {
			if entry.pending != nil {
				entry.pending = mergeCodexSnapshotPersistJobs(entry.pending, job)
			} else {
				entry.pending = job
			}
		}
		return true, false
	}

	entry.inFlight = true
	entry.inFlightAt = now
	entry.hasInFlight5h = metrics.has5h
	entry.inFlight5h = metrics.used5h
	entry.inFlightResetAt5h = metrics.resetAt5h
	entry.hasInFlight7d = metrics.has7d
	entry.inFlight7d = metrics.used7d
	entry.inFlightResetAt7d = metrics.resetAt7d

	if len(t.codexByID) > 4096 && (t.lastCodexEvictAt.IsZero() || now.Sub(t.lastCodexEvictAt) >= t.evictMinInterval()) {
		t.lastCodexEvictAt = now
		evictAfter := 4 * t.minInterval
		if evictAfter < 2*time.Minute {
			evictAfter = 2 * time.Minute
		}
		cutoff := now.Add(-evictAfter)
		for accountID, item := range t.codexByID {
			if accountID == id || item == nil || item.inFlight || item.pending != nil {
				continue
			}
			if !item.hasLast || item.lastPersistTime.Before(cutoff) {
				delete(t.codexByID, accountID)
			}
		}
	}

	return true, true
}

// SetPendingBridgeBlockGen attaches a short runtime bridge-lock generation to
// an already-queued pending job under the throttle mutex without racing the
// active persist worker.
func (t *accountWriteThrottle) SetPendingBridgeBlockGen(id int64, gen uint64) {
	if t == nil || id <= 0 || gen == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if entry := t.codexByID[id]; entry != nil && entry.pending != nil {
		entry.pending.bridgeBlockGen = gen
	}
}

// FinishCodexSnapshot records the outcome of an in-flight persist job.
// On success (persistErr == nil), last5h/last7d/lastPersistTime are committed.
// On failure, committed state is left untouched so subsequent requests retry immediately.
// If a newer snapshot was coalesced while this job ran, it is popped and returned to run next.
func (t *accountWriteThrottle) FinishCodexSnapshot(id int64, job *codexSnapshotPersistJob, persistErr error) *codexSnapshotPersistJob {
	if t == nil || id <= 0 {
		return nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	entry := t.codexByID[id]
	if entry == nil {
		return nil
	}

	if persistErr == nil && job != nil {
		entry.hasLast = true
		entry.lastPersistTime = job.now
		if job.metrics.has5h {
			entry.hasLast5h = true
			entry.last5h = job.metrics.used5h
			entry.lastResetAt5h = job.metrics.resetAt5h
		}
		if job.metrics.has7d {
			entry.hasLast7d = true
			entry.last7d = job.metrics.used7d
			entry.lastResetAt7d = job.metrics.resetAt7d
		}
	}

	if entry.pending != nil {
		next := entry.pending
		entry.pending = nil
		entry.inFlight = true
		entry.inFlightAt = next.now
		entry.hasInFlight5h = next.metrics.has5h
		entry.inFlight5h = next.metrics.used5h
		entry.inFlightResetAt5h = next.metrics.resetAt5h
		entry.hasInFlight7d = next.metrics.has7d
		entry.inFlight7d = next.metrics.used7d
		entry.inFlightResetAt7d = next.metrics.resetAt7d
		return next
	}

	entry.inFlight = false
	entry.hasInFlight5h = false
	entry.inFlight5h = 0
	entry.inFlightResetAt5h = time.Time{}
	entry.hasInFlight7d = false
	entry.inFlight7d = 0
	entry.inFlightResetAt7d = time.Time{}
	return nil
}

var defaultOpenAICodexSnapshotPersistThrottle = newAccountWriteThrottle(openAICodexSnapshotPersistMinInterval)

// ErrNoAvailableCompactAccounts indicates a legacy /responses/compact request
// needs compact support but no compatible account is available.
var ErrNoAvailableCompactAccounts = errors.New("no available accounts support /responses/compact")

// OpenAIGatewayService handles OpenAI API gateway operations
type OpenAIGatewayService struct {
	accountRepo             AccountRepository
	usageLogRepo            UsageLogRepository
	usageBillingRepo        UsageBillingRepository
	userRepo                UserRepository
	userSubRepo             UserSubscriptionRepository
	cache                   GatewayCache
	cfg                     *config.Config
	codexDetector           CodexClientRestrictionDetector
	schedulerSnapshot       *SchedulerSnapshotService
	concurrencyService      *ConcurrencyService
	billingService          *BillingService
	rateLimitService        *RateLimitService
	billingCacheService     *BillingCacheService
	userGroupRateResolver   *userGroupRateResolver
	httpUpstream            HTTPUpstream
	pluginManager           *PluginManager
	deferredService         *DeferredService
	openAITokenProvider     *OpenAITokenProvider
	grokTokenProvider       *GrokTokenProvider
	toolCorrector           *CodexToolCorrector
	openaiWSResolver        OpenAIWSProtocolResolver
	resolver                *ModelPricingResolver
	channelService          *ChannelService
	balanceNotifyService    *BalanceNotifyService
	settingService          *SettingService
	userPlatformQuotaRepo   UserPlatformQuotaRepository
	proxyRepo               ProxyRepository
	liveAttestation         liveattestation.Provider
	liveAttestationCipher   SecretEncryptor
	requestTimezoneResolver *OpenAIRequestTimezoneResolver

	openaiWSPoolOnce               sync.Once
	openaiWSStateStoreOnce         sync.Once
	openaiSchedulerOnce            sync.Once
	openaiContinuityOnce           sync.Once
	openaiAPIKey5xxSpilloverOnce   sync.Once
	openaiProxyStreamCircuitOnce   sync.Once
	openaiWSPassthroughDialerOnce  sync.Once
	openaiModelTransientOnce       sync.Once
	openaiVideoStoreOnce           sync.Once
	agentIdentityTaskMu            sync.Mutex
	openaiWSPool                   *openAIWSConnPool
	openaiWSStateStore             OpenAIWSStateStore
	openaiScheduler                OpenAIAccountScheduler
	openaiContinuity               *openAISessionContinuityCoordinator
	openaiAPIKey5xxSpillover       *openAIAPIKey5xxSpilloverTracker
	openaiFallbackWaitRR           atomic.Uint64
	openaiWSPassthroughDialer      openAIWSClientDialer
	openaiWSSessionPreemptions     openAIWSSessionPreemptRegistry
	openaiAccountStats             *openAIAccountRuntimeStats
	openaiModelTransient           *openAIAccountModelTransientState
	openaiVideoStore               *openaivideo.Store
	openaiVideoOptInCache          openAIVideoGroupOptInCache
	openaiProxyStreamCircuit       *openAIProxyStreamCircuit
	openaiProxyStreamFailOpenLogAt atomic.Int64

	openaiWSFallbackUntil               sync.Map // key: int64(accountID), value: time.Time
	openaiAccountRuntimeBlockUntil      sync.Map // key: int64(accountID), value: time.Time
	openaiAccountRuntimeBlockLocks      sync.Map // key: int64(accountID), value: *sync.Mutex
	openaiAccountRuntimeBlockGeneration sync.Map // key: int64(accountID), value: uint64
	openaiAccountRuntimeBlockSequence   atomic.Uint64
	openaiOAuth429RetryStartedAt        sync.Map // key: int64(accountID), value: time.Time
	grokCredentialMutationLocks         sync.Map // key: int64(accountID), value: *sync.Mutex
	openaiOAuth429WindowStartUnixNano   atomic.Int64
	openaiOAuth429WindowCount           atomic.Int64
	openaiWSRetryMetrics                openAIWSRetryMetrics
	responseHeaderFilter                *responseheaders.CompiledHeaderFilter
	codexSnapshotThrottleOnce           sync.Once
	codexSnapshotThrottle               *accountWriteThrottle
	modelAvailabilityDiagCache          modelAvailabilityDiagnosisCache
	openAIModelsCache                   openAIModelsCache
	openaiCompatSessionResponses        sessionMemoryCache
	openaiCompatAnthropicDigestSessions sessionMemoryCache
	// openaiCodexTurnStateOrigins: 不可变内容键 (seed, sha256(turnState)) → openAICodexTurnStateOrigin，
	// 记录每个 x-codex-turn-state blob 的铸造账号，供出站守卫
	// 剥离跨账号回带（openai_codex_turn_state.go）。
	openaiCodexTurnStateOrigins        sync.Map
	openaiCodexTurnStateWrites         atomic.Uint64
	openaiCodexTurnStatePersistSemOnce sync.Once
	openaiCodexTurnStatePersistSem     chan struct{}
	openaiCodexTurnStatePersistWG      sync.WaitGroup

	// Milestone 3B: opt-in Proactive Handoff Checkpoint 后台单飞、失败冷却与有界并发控制
	openaiHandoffInFlight    sync.Map // key: compaction digest (string), value: struct{}
	openaiHandoffFailedMu    sync.RWMutex
	openaiHandoffFailedUntil map[string]time.Time
	openaiHandoffSemOnce     sync.Once
	openaiHandoffSem         chan struct{}
	openaiHandoffWG          sync.WaitGroup
	openaiHandoffUpstreamURL string // 测试注入专用；为空时固定走 chatgptCodexURL

	openaiCodexPassiveSignalMu     sync.Mutex
	openaiCodexPassiveSignalClosed bool
	openaiCodexPassiveSignal       *openAICodexPassiveSignalReporter
}

// NewOpenAIGatewayService creates a new OpenAIGatewayService
func NewOpenAIGatewayService(
	accountRepo AccountRepository,
	usageLogRepo UsageLogRepository,
	usageBillingRepo UsageBillingRepository,
	userRepo UserRepository,
	userSubRepo UserSubscriptionRepository,
	userGroupRateRepo UserGroupRateRepository,
	cache GatewayCache,
	cfg *config.Config,
	schedulerSnapshot *SchedulerSnapshotService,
	concurrencyService *ConcurrencyService,
	billingService *BillingService,
	rateLimitService *RateLimitService,
	billingCacheService *BillingCacheService,
	httpUpstream HTTPUpstream,
	deferredService *DeferredService,
	openAITokenProvider *OpenAITokenProvider,
	grokTokenProvider *GrokTokenProvider,
	resolver *ModelPricingResolver,
	channelService *ChannelService,
	balanceNotifyService *BalanceNotifyService,
	settingService *SettingService,
	userPlatformQuotaRepo UserPlatformQuotaRepository,
) *OpenAIGatewayService {
	// enforceCodexIdentityHeaders 是 HTTP / 透传 / WS / 探针 等出站路径共用的纯函数收口点，
	// 拿不到配置，故在此发布进程级开关快照。配置取反义，零值即「强制统一出口开启」。
	if cfg != nil {
		SetCodexIdentityEnforcementEnabled(!cfg.Gateway.DisableCodexIdentityEnforcement)
	}
	svc := &OpenAIGatewayService{
		accountRepo:         accountRepo,
		usageLogRepo:        usageLogRepo,
		usageBillingRepo:    usageBillingRepo,
		userRepo:            userRepo,
		userSubRepo:         userSubRepo,
		cache:               cache,
		cfg:                 cfg,
		codexDetector:       NewOpenAICodexClientRestrictionDetector(cfg),
		schedulerSnapshot:   schedulerSnapshot,
		concurrencyService:  concurrencyService,
		billingService:      billingService,
		rateLimitService:    rateLimitService,
		billingCacheService: billingCacheService,
		userGroupRateResolver: newUserGroupRateResolver(
			userGroupRateRepo,
			nil,
			resolveUserGroupRateCacheTTL(cfg),
			nil,
			"service.openai_gateway",
		),
		httpUpstream:            httpUpstream,
		deferredService:         deferredService,
		openAITokenProvider:     openAITokenProvider,
		grokTokenProvider:       grokTokenProvider,
		toolCorrector:           NewCodexToolCorrector(),
		openaiWSResolver:        NewOpenAIWSProtocolResolver(cfg),
		resolver:                resolver,
		channelService:          channelService,
		balanceNotifyService:    balanceNotifyService,
		settingService:          settingService,
		userPlatformQuotaRepo:   userPlatformQuotaRepo,
		liveAttestation:         liveattestation.NewProvider(),
		liveAttestationCipher:   newLiveAttestationCipher(cfg),
		requestTimezoneResolver: NewOpenAIRequestTimezoneResolver(nil, DefaultOpenAIRequestTimezone),
		responseHeaderFilter:    compileResponseHeaderFilter(cfg),
		codexSnapshotThrottle:   newAccountWriteThrottle(openAICodexSnapshotPersistMinInterval),
		openaiModelTransient:    newOpenAIAccountModelTransientState(openAIModelTransientDefaultMax),
	}
	if rateLimitService != nil {
		rateLimitService.SetAccountRuntimeBlocker(svc)
	}
	if openAITokenProvider != nil {
		openAITokenProvider.SetAccountRuntimeBlocker(svc)
	}
	svc.logOpenAIWSModeBootstrap()
	return svc
}

// SetRequestTimezoneResolver attaches a ProxyLatencyCache-backed timezone
// resolver to OpenAIGatewayService (used by DI wiring so NewOpenAIGatewayService
// keeps a backwards-compatible signature).
func (s *OpenAIGatewayService) SetRequestTimezoneResolver(resolver *OpenAIRequestTimezoneResolver) {
	if s != nil && resolver != nil {
		s.requestTimezoneResolver = resolver
	}
}

// SetProxyRepository attaches a ProxyRepository to OpenAIGatewayService for
// fail-closed background proxy resolution (e.g. proactive handoff checkpoints)
// without breaking NewOpenAIGatewayService's backwards-compatible signature.
func (s *OpenAIGatewayService) SetProxyRepository(repo ProxyRepository) {
	if s != nil {
		s.proxyRepo = repo
	}
}

// ResolveChannelMapping 解析渠道级模型映射（代理到 ChannelService）
func (s *OpenAIGatewayService) ResolveChannelMapping(ctx context.Context, groupID int64, model string) ChannelMappingResult {
	if s.channelService == nil {
		return ChannelMappingResult{MappedModel: model}
	}
	return s.channelService.ResolveChannelMapping(ctx, groupID, model)
}

// IsModelRestricted 检查模型是否被渠道限制（代理到 ChannelService）
func (s *OpenAIGatewayService) IsModelRestricted(ctx context.Context, groupID int64, model string) bool {
	if s.channelService == nil {
		return false
	}
	return s.channelService.IsModelRestricted(ctx, groupID, model)
}

// ResolveChannelMappingAndRestrict 解析渠道映射。
// 模型限制检查已移至调度阶段，restricted 始终返回 false。
func (s *OpenAIGatewayService) ResolveChannelMappingAndRestrict(ctx context.Context, groupID *int64, model string) (ChannelMappingResult, bool) {
	if s.channelService == nil {
		return ChannelMappingResult{MappedModel: model}, false
	}
	return s.channelService.ResolveChannelMappingAndRestrict(ctx, groupID, model)
}

// isCodexImageGenerationBridgeEnabled 决定是否为 Codex 客户端自动注入 hosted
// image_generation 工具。该工具是 OpenAI Responses 专属能力，Kimi / DeepSeek /
// MiniMax 等经 OpenAI 网关转发的原生 Responses 上游不识别，注入后会被 400 拒绝，
// 因此非 OpenAI 平台账号一律不桥接，后续再按账号 → 渠道 → 全局的优先级取开关。
func (s *OpenAIGatewayService) isCodexImageGenerationBridgeEnabled(ctx context.Context, account *Account, apiKey *APIKey) bool {
	if account == nil || account.Platform != PlatformOpenAI {
		return false
	}
	if override := account.CodexImageGenerationBridgeOverride(); override != nil {
		return *override
	}
	if s != nil && s.channelService != nil && apiKey != nil && apiKey.GroupID != nil {
		ch, err := s.channelService.GetChannelForGroup(ctx, *apiKey.GroupID)
		if err != nil {
			slog.Warn("failed to resolve codex image generation bridge channel override", "group_id", *apiKey.GroupID, "error", err)
		} else if override := ch.CodexImageGenerationBridgeOverride(PlatformOpenAI); override != nil {
			return *override
		}
	}
	return s != nil && s.cfg != nil && s.cfg.Gateway.CodexImageGenerationBridgeEnabled
}

func (s *OpenAIGatewayService) checkChannelPricingRestriction(ctx context.Context, groupID *int64, requestedModel string) bool {
	if groupID == nil || s.channelService == nil || requestedModel == "" {
		return false
	}
	if openAICompositePoolActive(ctx) {
		return checkCompositePoolChannelPricingRestriction(ctx, func(candCtx context.Context) bool {
			return s.checkChannelPricingRestriction(candCtx, groupID, requestedModel)
		})
	}
	mapping := s.channelService.ResolveChannelMapping(ctx, *groupID, requestedModel)
	billingModel := billingModelForRestriction(mapping.BillingModelSource, requestedModel, mapping.MappedModel)
	if billingModel == "" {
		return false
	}
	return s.channelService.IsModelRestricted(ctx, *groupID, billingModel)
}

func (s *OpenAIGatewayService) isUpstreamModelRestrictedByChannel(ctx context.Context, groupID int64, account *Account, requestedModel string, requireCompact bool) bool {
	if s.channelService == nil || account == nil {
		return false
	}
	poolActive := openAICompositePoolActive(ctx)
	if compactForwardModel, ok := openAIForwardModelFromContext(ctx); ok {
		if !poolActive {
			requestedModel = compactForwardModel.model
		}
		requireCompact = compactForwardModel.useCompactModelMapping
	}
	if poolActive && account.Platform != "" {
		ctx = WithResolvedTargetPlatform(ctx, account.Platform)
		if mapping := s.channelService.ResolveChannelMapping(ctx, groupID, requestedModel); mapping.Mapped {
			requestedModel = mapping.MappedModel
		}
	}
	var upstreamModel string
	if account.Platform == PlatformAntigravity {
		upstreamModel = mapAntigravityModel(account, requestedModel)
	} else {
		upstreamModel = resolveOpenAIAccountUpstreamModelForRequest(account, requestedModel, requireCompact)
	}
	if upstreamModel == "" {
		return false
	}
	return s.channelService.IsModelRestricted(ctx, groupID, upstreamModel)
}

func (s *OpenAIGatewayService) needsUpstreamChannelRestrictionCheck(ctx context.Context, groupID *int64) bool {
	if groupID == nil || s.channelService == nil {
		return false
	}
	ch, err := s.channelService.GetChannelForGroup(ctx, *groupID)
	if err != nil {
		slog.Warn("failed to check openai channel upstream restriction", "group_id", *groupID, "error", err)
		return false
	}
	if ch == nil || !ch.RestrictModels {
		return false
	}
	return ch.BillingModelSource == BillingModelSourceUpstream
}

// ReplaceModelInBody 替换请求体中的 JSON model 字段（通用 gjson/sjson 实现）。
func (s *OpenAIGatewayService) ReplaceModelInBody(body []byte, newModel string) []byte {
	return ReplaceModelInBody(body, newModel)
}

func (s *OpenAIGatewayService) getCodexSnapshotThrottle() *accountWriteThrottle {
	if s == nil {
		return defaultOpenAICodexSnapshotPersistThrottle
	}
	s.codexSnapshotThrottleOnce.Do(func() {
		if s.codexSnapshotThrottle == nil {
			s.codexSnapshotThrottle = newAccountWriteThrottle(openAICodexSnapshotPersistMinInterval)
		}
	})
	return s.codexSnapshotThrottle
}

func (s *OpenAIGatewayService) billingDeps() *billingDeps {
	return &billingDeps{
		accountRepo:           s.accountRepo,
		userRepo:              s.userRepo,
		userSubRepo:           s.userSubRepo,
		billingCacheService:   s.billingCacheService,
		deferredService:       s.deferredService,
		balanceNotifyService:  s.balanceNotifyService,
		userPlatformQuotaRepo: s.userPlatformQuotaRepo,
	}
}

// CloseOpenAIWSPool 关闭 OpenAI WebSocket 连接池、后台 worker 和会话缓存清理 timer。
// 应在应用优雅关闭时调用。
func (s *OpenAIGatewayService) CloseOpenAIWSPool() {
	if s == nil {
		return
	}
	s.closeCodexPassiveSignalReporter()
	s.openaiCompatSessionResponses.Close()
	s.openaiCompatAnthropicDigestSessions.Close()
	if s.openaiWSPool != nil {
		s.openaiWSPool.Close()
	}
	if store := s.VideoStore(); store != nil {
		store.Stop()
	}
}

func (s *OpenAIGatewayService) InvalidateAgentIdentityWSConnections(accountID int64) {
	if pool := s.getOpenAIWSConnPool(); pool != nil {
		pool.ClearAccount(accountID)
	}
}

func (s *OpenAIGatewayService) logOpenAIWSModeBootstrap() {
	if s == nil || s.cfg == nil {
		return
	}
	wsCfg := s.cfg.Gateway.OpenAIWS
	logOpenAIWSModeInfo(
		"bootstrap enabled=%v oauth_enabled=%v apikey_enabled=%v force_http=%v responses_websockets_v2=%v responses_websockets=%v payload_log_sample_rate=%.3f event_flush_batch_size=%d event_flush_interval_ms=%d prewarm_cooldown_ms=%d retry_backoff_initial_ms=%d retry_backoff_max_ms=%d retry_jitter_ratio=%.3f retry_total_budget_ms=%d ws_read_limit_bytes=%d",
		wsCfg.Enabled,
		wsCfg.OAuthEnabled,
		wsCfg.APIKeyEnabled,
		wsCfg.ForceHTTP,
		wsCfg.ResponsesWebsocketsV2,
		wsCfg.ResponsesWebsockets,
		wsCfg.PayloadLogSampleRate,
		wsCfg.EventFlushBatchSize,
		wsCfg.EventFlushIntervalMS,
		wsCfg.PrewarmCooldownMS,
		wsCfg.RetryBackoffInitialMS,
		wsCfg.RetryBackoffMaxMS,
		wsCfg.RetryJitterRatio,
		wsCfg.RetryTotalBudgetMS,
		openAIWSMessageReadLimitBytes,
	)
}

func (s *OpenAIGatewayService) getCodexClientRestrictionDetector() CodexClientRestrictionDetector {
	if s != nil && s.codexDetector != nil {
		return s.codexDetector
	}
	var cfg *config.Config
	if s != nil {
		cfg = s.cfg
	}
	return NewOpenAICodexClientRestrictionDetector(cfg)
}

func (s *OpenAIGatewayService) getOpenAIWSProtocolResolver() OpenAIWSProtocolResolver {
	if s != nil && s.openaiWSResolver != nil {
		return s.openaiWSResolver
	}
	var cfg *config.Config
	if s != nil {
		cfg = s.cfg
	}
	return NewOpenAIWSProtocolResolver(cfg)
}

func classifyOpenAIWSReconnectReason(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	var fallbackErr *openAIWSFallbackError
	if !errors.As(err, &fallbackErr) || fallbackErr == nil {
		return "", false
	}
	reason := strings.TrimSpace(fallbackErr.Reason)
	if reason == "" {
		return "", false
	}

	baseReason := strings.TrimPrefix(reason, "prewarm_")

	switch baseReason {
	case "policy_violation",
		"message_too_big",
		"upgrade_required",
		"ws_unsupported",
		"auth_failed",
		"invalid_encrypted_content",
		"previous_response_not_found":
		return reason, false
	}

	switch baseReason {
	case "read_event",
		"write_request",
		"write",
		"acquire_timeout",
		"acquire_conn",
		"conn_queue_full",
		"dial_failed",
		"upstream_5xx",
		"event_error",
		"error_event",
		"upstream_error_event",
		"ws_connection_limit_reached",
		"missing_final_response":
		return reason, true
	default:
		return reason, false
	}
}

func resolveOpenAIWSFallbackErrorResponse(err error) (statusCode int, errType string, clientMessage string, upstreamMessage string, ok bool) {
	if err == nil {
		return 0, "", "", "", false
	}
	var fallbackErr *openAIWSFallbackError
	if !errors.As(err, &fallbackErr) || fallbackErr == nil {
		return 0, "", "", "", false
	}

	reason := strings.TrimSpace(fallbackErr.Reason)
	reason = strings.TrimPrefix(reason, "prewarm_")
	if reason == "" {
		return 0, "", "", "", false
	}

	var dialErr *openAIWSDialError
	if fallbackErr.Err != nil && errors.As(fallbackErr.Err, &dialErr) && dialErr != nil {
		if dialErr.StatusCode > 0 {
			statusCode = dialErr.StatusCode
		}
		if dialErr.Err != nil {
			upstreamMessage = sanitizeUpstreamErrorMessage(strings.TrimSpace(dialErr.Err.Error()))
		}
	}

	switch reason {
	case "invalid_encrypted_content":
		if statusCode == 0 {
			statusCode = http.StatusBadRequest
		}
		errType = "invalid_request_error"
		if upstreamMessage == "" {
			upstreamMessage = "encrypted content could not be verified"
		}
	case "previous_response_not_found":
		if statusCode == 0 {
			statusCode = http.StatusBadRequest
		}
		errType = "invalid_request_error"
		if upstreamMessage == "" {
			upstreamMessage = "previous response not found"
		}
	case "upgrade_required":
		if statusCode == 0 {
			statusCode = http.StatusUpgradeRequired
		}
	case "ws_unsupported":
		if statusCode == 0 {
			statusCode = http.StatusBadRequest
		}
	case "auth_failed":
		if statusCode == 0 {
			statusCode = http.StatusUnauthorized
		}
	case "upstream_rate_limited":
		if statusCode == 0 {
			statusCode = http.StatusTooManyRequests
		}
	default:
		if statusCode == 0 {
			return 0, "", "", "", false
		}
	}

	if upstreamMessage == "" && fallbackErr.Err != nil {
		upstreamMessage = sanitizeUpstreamErrorMessage(strings.TrimSpace(fallbackErr.Err.Error()))
	}
	if upstreamMessage == "" {
		switch reason {
		case "upgrade_required":
			upstreamMessage = "upstream websocket upgrade required"
		case "ws_unsupported":
			upstreamMessage = "upstream websocket not supported"
		case "auth_failed":
			upstreamMessage = "upstream authentication failed"
		case "upstream_rate_limited":
			upstreamMessage = "upstream rate limit exceeded, please retry later"
		default:
			upstreamMessage = "Upstream request failed"
		}
	}

	if errType == "" {
		if statusCode == http.StatusTooManyRequests {
			errType = "rate_limit_error"
		} else {
			errType = "upstream_error"
		}
	}
	clientMessage = upstreamMessage
	return statusCode, errType, clientMessage, upstreamMessage, true
}

func (s *OpenAIGatewayService) writeOpenAIWSFallbackErrorResponse(c *gin.Context, account *Account, wsErr error) bool {
	if c == nil || c.Writer == nil || c.Writer.Written() {
		return false
	}
	statusCode, errType, clientMessage, upstreamMessage, ok := resolveOpenAIWSFallbackErrorResponse(wsErr)
	if !ok {
		return false
	}
	if strings.TrimSpace(clientMessage) == "" {
		clientMessage = "Upstream request failed"
	}
	if strings.TrimSpace(upstreamMessage) == "" {
		upstreamMessage = clientMessage
	}

	setOpsUpstreamError(c, statusCode, upstreamMessage, "")
	if account != nil {
		proxyID, proxyName := opsUpstreamWSProxyAttribution(account)
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            proxyID,
			ProxyName:          proxyName,
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: statusCode,
			Kind:               "ws_error",
			Message:            upstreamMessage,
		})
	}
	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"type":    errType,
			"message": clientMessage,
		},
	})
	return true
}

func (s *OpenAIGatewayService) openAIWSRetryBackoff(attempt int) time.Duration {
	if attempt <= 0 {
		return 0
	}

	initial := openAIWSRetryBackoffInitialDefault
	maxBackoff := openAIWSRetryBackoffMaxDefault
	jitterRatio := openAIWSRetryJitterRatioDefault
	if s != nil && s.cfg != nil {
		wsCfg := s.cfg.Gateway.OpenAIWS
		if wsCfg.RetryBackoffInitialMS > 0 {
			initial = time.Duration(wsCfg.RetryBackoffInitialMS) * time.Millisecond
		}
		if wsCfg.RetryBackoffMaxMS > 0 {
			maxBackoff = time.Duration(wsCfg.RetryBackoffMaxMS) * time.Millisecond
		}
		if wsCfg.RetryJitterRatio >= 0 {
			jitterRatio = wsCfg.RetryJitterRatio
		}
	}
	if initial <= 0 {
		return 0
	}
	if maxBackoff <= 0 {
		maxBackoff = initial
	}
	if maxBackoff < initial {
		maxBackoff = initial
	}
	if jitterRatio < 0 {
		jitterRatio = 0
	}
	if jitterRatio > 1 {
		jitterRatio = 1
	}

	shift := attempt - 1
	if shift < 0 {
		shift = 0
	}
	backoff := initial
	if shift > 0 {
		backoff = initial * time.Duration(1<<shift)
	}
	if backoff > maxBackoff {
		backoff = maxBackoff
	}
	if jitterRatio <= 0 {
		return backoff
	}
	jitter := time.Duration(float64(backoff) * jitterRatio)
	if jitter <= 0 {
		return backoff
	}
	delta := time.Duration(rand.Int63n(int64(jitter)*2+1)) - jitter
	withJitter := backoff + delta
	if withJitter < 0 {
		return 0
	}
	return withJitter
}

func (s *OpenAIGatewayService) openAIWSRetryTotalBudget() time.Duration {
	if s != nil && s.cfg != nil {
		ms := s.cfg.Gateway.OpenAIWS.RetryTotalBudgetMS
		if ms <= 0 {
			return 0
		}
		return time.Duration(ms) * time.Millisecond
	}
	return 0
}

func (s *OpenAIGatewayService) recordOpenAIWSRetryAttempt(backoff time.Duration) {
	if s == nil {
		return
	}
	s.openaiWSRetryMetrics.retryAttempts.Add(1)
	if backoff > 0 {
		s.openaiWSRetryMetrics.retryBackoffMs.Add(backoff.Milliseconds())
	}
}

func (s *OpenAIGatewayService) recordOpenAIWSRetryExhausted() {
	if s == nil {
		return
	}
	s.openaiWSRetryMetrics.retryExhausted.Add(1)
}

func (s *OpenAIGatewayService) recordOpenAIWSNonRetryableFastFallback() {
	if s == nil {
		return
	}
	s.openaiWSRetryMetrics.nonRetryableFastFallback.Add(1)
}

func (s *OpenAIGatewayService) SnapshotOpenAIWSRetryMetrics() OpenAIWSRetryMetricsSnapshot {
	if s == nil {
		return OpenAIWSRetryMetricsSnapshot{}
	}
	return OpenAIWSRetryMetricsSnapshot{
		RetryAttemptsTotal:            s.openaiWSRetryMetrics.retryAttempts.Load(),
		RetryBackoffMsTotal:           s.openaiWSRetryMetrics.retryBackoffMs.Load(),
		RetryExhaustedTotal:           s.openaiWSRetryMetrics.retryExhausted.Load(),
		NonRetryableFastFallbackTotal: s.openaiWSRetryMetrics.nonRetryableFastFallback.Load(),
	}
}

func SnapshotOpenAICompatibilityFallbackMetrics() OpenAICompatibilityFallbackMetricsSnapshot {
	legacyReadFallbackTotal, legacyReadFallbackHit, legacyDualWriteTotal := openAIStickyCompatStats()
	isMaxTokensOneHaiku, thinkingEnabled, prefetchedStickyAccount, prefetchedStickyGroup, singleAccountRetry, accountSwitchCount := RequestMetadataFallbackStats()

	readHitRate := float64(0)
	if legacyReadFallbackTotal > 0 {
		readHitRate = float64(legacyReadFallbackHit) / float64(legacyReadFallbackTotal)
	}
	metadataFallbackTotal := isMaxTokensOneHaiku + thinkingEnabled + prefetchedStickyAccount + prefetchedStickyGroup + singleAccountRetry + accountSwitchCount

	return OpenAICompatibilityFallbackMetricsSnapshot{
		SessionHashLegacyReadFallbackTotal: legacyReadFallbackTotal,
		SessionHashLegacyReadFallbackHit:   legacyReadFallbackHit,
		SessionHashLegacyDualWriteTotal:    legacyDualWriteTotal,
		SessionHashLegacyReadHitRate:       readHitRate,

		MetadataLegacyFallbackIsMaxTokensOneHaikuTotal: isMaxTokensOneHaiku,
		MetadataLegacyFallbackThinkingEnabledTotal:     thinkingEnabled,
		MetadataLegacyFallbackPrefetchedStickyAccount:  prefetchedStickyAccount,
		MetadataLegacyFallbackPrefetchedStickyGroup:    prefetchedStickyGroup,
		MetadataLegacyFallbackSingleAccountRetryTotal:  singleAccountRetry,
		MetadataLegacyFallbackAccountSwitchCountTotal:  accountSwitchCount,
		MetadataLegacyFallbackTotal:                    metadataFallbackTotal,
	}
}

func (s *OpenAIGatewayService) detectCodexClientRestriction(c *gin.Context, account *Account, body []byte) CodexClientRestrictionDetectionResult {
	// 安全默认：即便缺 settingService（仅测试/误配可达）也保持指纹门为默认种子，
	// 避免零值 policy（nil 信号）让指纹门失败开放。有 settingService 时整体覆盖为全局策略。
	policy := CodexRestrictionPolicy{EngineFingerprintSignals: openai.DefaultEngineFingerprintSignals}
	if account != nil && account.IsCodexCLIOnlyEnabled() && s != nil && s.settingService != nil {
		ctx := context.Background()
		if c != nil && c.Request != nil {
			ctx = c.Request.Context()
		}
		policy = s.settingService.GetCodexRestrictionPolicy(ctx)
	}
	return s.getCodexClientRestrictionDetector().Detect(c, account, policy, body)
}

func getAPIKeyIDFromContext(c *gin.Context) int64 {
	if c == nil {
		return 0
	}
	v, exists := c.Get("api_key")
	if !exists {
		return 0
	}
	apiKey, ok := v.(*APIKey)
	if !ok || apiKey == nil {
		return 0
	}
	return apiKey.ID
}

// isolateOpenAISessionID 将 apiKeyID 混入 session 标识符，
// 确保不同 API Key 的用户即使使用相同的原始 session_id/conversation_id，
// 到达上游的标识符也不同，防止跨用户会话碰撞。
func isolateOpenAISessionID(apiKeyID int64, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	h := xxhash.New()
	_, _ = fmt.Fprintf(h, "k%d:", apiKeyID)
	_, _ = h.WriteString(raw)
	return fmt.Sprintf("%016x", h.Sum64())
}

func logCodexCLIOnlyDetection(ctx context.Context, c *gin.Context, account *Account, apiKeyID int64, result CodexClientRestrictionDetectionResult, body []byte) {
	if !result.Enabled {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	accountID := int64(0)
	if account != nil {
		accountID = account.ID
	}
	fields := []zap.Field{
		zap.String("component", "service.openai_gateway"),
		zap.Int64("account_id", accountID),
		zap.Bool("codex_cli_only_enabled", result.Enabled),
		zap.Bool("codex_official_client_match", result.Matched),
		zap.String("reject_reason", result.Reason),
	}
	if apiKeyID > 0 {
		fields = append(fields, zap.Int64("api_key_id", apiKeyID))
	}
	if !result.Matched {
		fields = appendCodexCLIOnlyRejectedRequestFields(fields, c, body)
	}
	log := logger.FromContext(ctx).With(fields...)
	if result.Matched {
		log.Info("OpenAI codex_cli_only 放行请求")
		return
	}
	log.Warn("OpenAI codex_cli_only 拒绝非官方客户端请求")
}

func appendCodexCLIOnlyRejectedRequestFields(fields []zap.Field, c *gin.Context, body []byte) []zap.Field {
	if c == nil || c.Request == nil {
		return fields
	}

	req := c.Request
	requestModel, requestStream, promptCacheKey := extractOpenAIRequestMetaFromBody(body)
	fields = append(fields,
		zap.String("request_method", strings.TrimSpace(req.Method)),
		zap.String("request_path", strings.TrimSpace(req.URL.Path)),
		zap.String("request_query", strings.TrimSpace(req.URL.RawQuery)),
		zap.String("request_host", strings.TrimSpace(req.Host)),
		zap.String("request_client_ip", strings.TrimSpace(ip.GetClientIP(c))),
		zap.String("request_remote_addr", strings.TrimSpace(req.RemoteAddr)),
		zap.String("request_user_agent", strings.TrimSpace(req.Header.Get("User-Agent"))),
		zap.String("request_content_type", strings.TrimSpace(req.Header.Get("Content-Type"))),
		zap.Int64("request_content_length", req.ContentLength),
		zap.Bool("request_stream", requestStream),
	)
	if requestModel != "" {
		fields = append(fields, zap.String("request_model", requestModel))
	}
	if promptCacheKey != "" {
		fields = append(fields, zap.String("request_prompt_cache_key_sha256", hashSensitiveValueForLog(promptCacheKey)))
	}

	if headers := snapshotCodexCLIOnlyHeaders(req.Header); len(headers) > 0 {
		fields = append(fields, zap.Any("request_headers", headers))
	}
	fields = append(fields, zap.Int("request_body_size", len(body)))
	return fields
}

func snapshotCodexCLIOnlyHeaders(header http.Header) map[string]string {
	if len(header) == 0 {
		return nil
	}
	result := make(map[string]string, len(codexCLIOnlyDebugHeaderWhitelist))
	for _, key := range codexCLIOnlyDebugHeaderWhitelist {
		value := strings.TrimSpace(header.Get(key))
		if value == "" {
			continue
		}
		result[strings.ToLower(key)] = truncateString(value, codexCLIOnlyHeaderValueMaxBytes)
	}
	return result
}

func hashSensitiveValueForLog(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

// GetAccessToken gets the access token for an OpenAI account
func (s *OpenAIGatewayService) GetAccessToken(ctx context.Context, account *Account) (string, string, error) {
	if account.IsShadow() {
		credAccount, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return "", "", err
		}
		account = credAccount
	}
	switch account.Type {
	case AccountTypeOAuth:
		if account.IsOpenAIAgentIdentity() {
			return "", OpenAIAuthModeAgentIdentity, nil
		}
		if account.Platform == PlatformGrok {
			if s.grokTokenProvider != nil {
				accessToken, err := s.grokTokenProvider.GetAccessToken(ctx, account)
				if err != nil {
					return "", "", err
				}
				return accessToken, "oauth", nil
			}
			accessToken := account.GetGrokAccessToken()
			if accessToken == "" {
				return "", "", errors.New("access_token not found in credentials")
			}
			return accessToken, "oauth", nil
		}
		// 使用 TokenProvider 获取缓存的 token
		if s.openAITokenProvider != nil {
			accessToken, err := s.openAITokenProvider.GetAccessToken(ctx, account)
			if err != nil {
				return "", "", err
			}
			return accessToken, "oauth", nil
		}
		// 降级：TokenProvider 未配置时直接从账号读取
		accessToken := account.GetOpenAIAccessToken()
		if accessToken == "" {
			return "", "", errors.New("access_token not found in credentials")
		}
		return accessToken, "oauth", nil
	case AccountTypeSetupToken:
		if !account.IsOpenAIOAuthLike() {
			return "", "", fmt.Errorf("unsupported account type: %s", account.Type)
		}
		// OpenAI setup tokens are inference-only bearer credentials. They use the
		// Codex OAuth forwarding protocol but have no refresh-token lifecycle.
		accessToken := account.GetOpenAIAccessToken()
		if accessToken == "" {
			return "", "", errors.New("access_token not found in credentials")
		}
		return accessToken, "oauth", nil
	case AccountTypeAPIKey:
		if account.Platform == PlatformGrok {
			apiKey := strings.TrimSpace(account.GetCredential("api_key"))
			if apiKey == "" {
				return "", "", errors.New("api_key not found in credentials")
			}
			return apiKey, "apikey", nil
		}
		apiKey := strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
		if apiKey == "" {
			return "", "", errors.New("api_key not found in credentials")
		}
		return apiKey, "apikey", nil
	default:
		return "", "", fmt.Errorf("unsupported account type: %s", account.Type)
	}
}
