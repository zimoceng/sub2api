package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/tidwall/gjson"
)

const (
	defaultOpenAISoftDrain5hThreshold     = 0.40
	defaultOpenAISoftDrain7dThreshold     = 0.70
	defaultOpenAIMaxActiveHeavySessions   = 1
	defaultOpenAIHeavySessionTTLSeconds   = 900
	defaultOpenAIHeavyInputBytesThreshold = 24576
	defaultOpenAIHeavyToolsThreshold      = 4
	defaultOpenAIHighReasoningMinBytes    = 4096
	defaultOpenAIHandoffWarn5hThreshold                = 0.55
	defaultOpenAIHandoffSummaryMaxTokens               = 800
	defaultOpenAIHandoffCacheTTLSeconds                = 86400
	defaultOpenAIOAuthHeavyColdStartFallbackMaxWaiting = 1

	defaultOpenAIHeavyTrackerMaxAccounts           = 4096
	defaultOpenAIHeavyTrackerMaxSessionsPerAccount = 64
	defaultOpenAIMaxDeepScanBodyBytes              = 256 * 1024

	openAIHeavySessionWriteTimeout        = 1 * time.Second
	openAIHeavySessionReadTimeout         = 150 * time.Millisecond
	openAIHeavySessionMaxAsyncPersist     = 32
	openAIHeavySessionLocalOverlayWindow  = 2 * time.Second
	openAIHeavySessionMaxLocalOverlaySize = 1024

	openAIHeavySessionStoreBackendMemory = "memory"
	openAIHeavySessionStoreBackendRedis  = "redis"

	openAIContinuityTierHeavyFreshRunway = 0
	openAIContinuityTierHeavyFreshBusy   = 1
	openAIContinuityTierHeavyDraining    = 2

	openAIContinuityTierLightDraining = 0
	openAIContinuityTierLightFresh    = 1
)

// DefaultOpenAISessionContinuityConfig returns the default Milestone 1
// session-continuity configuration (disabled by default for zero upstream drift).
func DefaultOpenAISessionContinuityConfig() config.GatewayOpenAISessionContinuityConfig {
	return config.GatewayOpenAISessionContinuityConfig{
		Enabled:                  false,
		SoftDrain5hThreshold:     defaultOpenAISoftDrain5hThreshold,
		SoftDrain7dThreshold:     defaultOpenAISoftDrain7dThreshold,
		MaxActiveHeavySessions:   defaultOpenAIMaxActiveHeavySessions,
		HeavySessionTTLSeconds:   defaultOpenAIHeavySessionTTLSeconds,
		HeavyInputBytesThreshold: defaultOpenAIHeavyInputBytesThreshold,
		HeavyToolsThreshold:      defaultOpenAIHeavyToolsThreshold,
		HandoffCheckpointEnabled:              false,
		HandoffWarn5hThreshold:                defaultOpenAIHandoffWarn5hThreshold,
		HandoffSummaryMaxTokens:               defaultOpenAIHandoffSummaryMaxTokens,
		HandoffCacheTTLSeconds:                defaultOpenAIHandoffCacheTTLSeconds,
		OAuthHeavyColdStartFallbackMaxWaiting: defaultOpenAIOAuthHeavyColdStartFallbackMaxWaiting,
		PreserveAPIKeyStickyOn5xxSpillover:    true,
	}
}

func openAIHandoffWarn5hThreshold(cfg config.GatewayOpenAISessionContinuityConfig) float64 {
	if math.IsNaN(cfg.HandoffWarn5hThreshold) || math.IsInf(cfg.HandoffWarn5hThreshold, 0) ||
		cfg.HandoffWarn5hThreshold <= 0 || cfg.HandoffWarn5hThreshold >= openAIHandoffHardCeiling5h {
		return defaultOpenAIHandoffWarn5hThreshold
	}
	return cfg.HandoffWarn5hThreshold
}

func openAIHandoffSummaryMaxTokens(cfg config.GatewayOpenAISessionContinuityConfig) int {
	if cfg.HandoffSummaryMaxTokens < 128 || cfg.HandoffSummaryMaxTokens > 4096 {
		return defaultOpenAIHandoffSummaryMaxTokens
	}
	return cfg.HandoffSummaryMaxTokens
}

func openAIHandoffCacheTTL(cfg config.GatewayOpenAISessionContinuityConfig) time.Duration {
	if cfg.HandoffCacheTTLSeconds < 60 || cfg.HandoffCacheTTLSeconds > 604800 {
		return time.Duration(defaultOpenAIHandoffCacheTTLSeconds) * time.Second
	}
	return time.Duration(cfg.HandoffCacheTTLSeconds) * time.Second
}

// OpenAIWorkloadClass classifies an incoming OpenAI request for continuity scheduling.
type OpenAIWorkloadClass string

const (
	OpenAIWorkloadUnknown OpenAIWorkloadClass = ""
	OpenAIWorkloadLight   OpenAIWorkloadClass = "light"
	OpenAIWorkloadHeavy   OpenAIWorkloadClass = "heavy"
)

// OpenAIWorkloadProfile captures the zero-copy classification result for one request.
type OpenAIWorkloadProfile struct {
	Class              OpenAIWorkloadClass `json:"class"`
	InputBytes         int                 `json:"input_bytes"`
	ToolCount          int                 `json:"tool_count"`
	HasReasoningOrComp bool                `json:"has_reasoning_or_comp"`
	RequireCompact     bool                `json:"require_compact"`
	Reason             string              `json:"reason"`
}

type openAIWorkloadProfileCtxKey struct{}

// WithOpenAIWorkloadClassification attaches a request's workload classification to ctx.
func WithOpenAIWorkloadClassification(ctx context.Context, profile OpenAIWorkloadProfile) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, openAIWorkloadProfileCtxKey{}, profile)
}

// OpenAIWorkloadFromContext retrieves the workload classification attached to ctx.
func OpenAIWorkloadFromContext(ctx context.Context) OpenAIWorkloadProfile {
	if ctx == nil {
		return OpenAIWorkloadProfile{}
	}
	profile, _ := ctx.Value(openAIWorkloadProfileCtxKey{}).(OpenAIWorkloadProfile)
	return profile
}

// OpenAIRequestContinuityState carries per-logical-request continuity state
// across multi-attempt failover loops so that:
//  1. Pre-request sticky origin is captured once before Attempt 1 mutates Redis sticky.
//  2. Logical request selection metrics are recorded at most once per logical turn.
//  3. Cold-start switch tokens are only recorded when a pre-existing sticky session
//     actually switched to a different final account.
type OpenAIRequestContinuityState struct {
	mu                     sync.Mutex
	initialStickyCaptured  bool
	initialStickyAccountID int64
	lastSelectedAccountID  int64
	lastStickyHit          bool
	lastWorkload           OpenAIWorkloadProfile
	lastSessionHash        string
	recorded               bool
}

type openAIRequestContinuityStateCtxKey struct{}

// WithOpenAIRequestContinuityState attaches a fresh per-logical-request continuity
// state carrier to ctx before a handler's selection/failover retry loop.
func WithOpenAIRequestContinuityState(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, openAIRequestContinuityStateCtxKey{}, &OpenAIRequestContinuityState{})
}

// OpenAIRequestContinuityStateFromContext retrieves the per-logical-request
// continuity state carrier from ctx, or nil if the caller did not attach one.
func OpenAIRequestContinuityStateFromContext(ctx context.Context) *OpenAIRequestContinuityState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(openAIRequestContinuityStateCtxKey{}).(*OpenAIRequestContinuityState)
	return state
}

// CaptureInitialStickyOnce records the pre-request sticky account ID on the first
// selection attempt (before Attempt 1 writes anything to Redis sticky) and returns
// the canonical initial sticky account ID for all attempts of this logical turn.
func (st *OpenAIRequestContinuityState) CaptureInitialStickyOnce(prevStickyAccountID int64) int64 {
	if st == nil {
		return prevStickyAccountID
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.initialStickyCaptured {
		st.initialStickyAccountID = prevStickyAccountID
		st.initialStickyCaptured = true
	}
	return st.initialStickyAccountID
}

// InitialStickyAccountID reports the captured pre-request sticky account ID and
// whether it has already been captured.
func (st *OpenAIRequestContinuityState) InitialStickyAccountID() (int64, bool) {
	if st == nil {
		return 0, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.initialStickyAccountID, st.initialStickyCaptured
}

// RecordTentativeSelection saves the latest candidate selection metadata so
// completion recording can observe the winning attempt's workload and sticky status.
func (st *OpenAIRequestContinuityState) RecordTentativeSelection(
	accountID int64,
	stickyHit bool,
	workload OpenAIWorkloadProfile,
	sessionHash string,
) {
	if st == nil {
		return
	}
	st.mu.Lock()
	st.lastSelectedAccountID = accountID
	st.lastStickyHit = stickyHit
	st.lastWorkload = workload
	st.lastSessionHash = sessionHash
	st.mu.Unlock()
}

// LastWorkload returns the workload profile from the most recent selection attempt.
func (st *OpenAIRequestContinuityState) LastWorkload() OpenAIWorkloadProfile {
	if st == nil {
		return OpenAIWorkloadProfile{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.lastWorkload
}

// TryClaimLogicalRecord claims the single logical selection recording slot for this
// request/turn. Returns true on the first call, false on subsequent calls.
func (st *OpenAIRequestContinuityState) TryClaimLogicalRecord() bool {
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.recorded {
		return false
	}
	st.recorded = true
	return true
}

// AdvanceForNextTurnAfterFailover resets the logical recording state when a
// multi-turn WebSocket connection fails over AFTER at least one turn already
// completed on previousCompletedAccountID. If no turn has completed yet
// (e.g. Turn 1 failed before succeeding), the original Turn-1 pre-request sticky
// origin is preserved untouched.
func (st *OpenAIRequestContinuityState) AdvanceForNextTurnAfterFailover(previousCompletedAccountID int64) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.recorded {
		return
	}
	st.initialStickyAccountID = previousCompletedAccountID
	st.initialStickyCaptured = true
	st.lastSelectedAccountID = 0
	st.lastStickyHit = false
	st.recorded = false
}

// ClassifyOpenAIWorkload classifies an OpenAI (or Anthropic-on-OpenAI /v1/messages)
// request payload using zero-copy gjson in a single top-level pass without
// unmarshaling or mutating body.
//
// A request is classified as Heavy if ANY of the following holds:
//  1. requireCompact == true
//  2. previousResponseID (argument or payload field) is non-empty
//  3. cfg.HeavyInputBytesThreshold > 0 && len(body) >= cfg.HeavyInputBytesThreshold
//  4. cfg.HeavyToolsThreshold > 0 && len(tools) >= cfg.HeavyToolsThreshold
//  5. Anthropic extended thinking enabled: thinking.type in {"enabled", "adaptive"}
//     (or thinking.budget_tokens > 0 when not disabled)
//  6. input contains any item with type "reasoning", "compaction",
//     "compaction_summary", or "compaction_trigger"; OR Anthropic messages[].content[]
//     contains any block with type "thinking" or "redacted_thinking"
//     (deep array traversal is skipped when len(body) > 256 KiB to avoid scanning
//     giant base64 image payloads when HeavyInputBytesThreshold == 0)
//  7. reasoning.effort / reasoning_effort is "high" or "xhigh", OR Anthropic
//     output_config.effort is "high" or "max", AND len(body) >= 4096
//
// Otherwise it is classified as Light.
func ClassifyOpenAIWorkload(
	body []byte,
	cfg config.GatewayOpenAISessionContinuityConfig,
	previousResponseID string,
	requireCompact bool,
) OpenAIWorkloadProfile {
	profile := OpenAIWorkloadProfile{
		Class:          OpenAIWorkloadLight,
		InputBytes:     len(body),
		RequireCompact: requireCompact,
		Reason:         "light",
	}

	if requireCompact {
		profile.Class = OpenAIWorkloadHeavy
		profile.Reason = "require_compact"
		return profile
	}
	if strings.TrimSpace(previousResponseID) != "" {
		profile.Class = OpenAIWorkloadHeavy
		profile.Reason = "previous_response_id"
		return profile
	}
	if cfg.HeavyInputBytesThreshold > 0 && len(body) >= cfg.HeavyInputBytesThreshold {
		profile.Class = OpenAIWorkloadHeavy
		profile.Reason = "input_bytes"
		return profile
	}
	if len(body) == 0 {
		return profile
	}

	root := parseRawJSONView(body)
	if !root.Exists() || !root.IsObject() {
		return profile
	}

	type topLevelFields struct {
		eventType       string
		responseObj     gjson.Result
		prevResponseID  gjson.Result
		tools           gjson.Result
		thinking        gjson.Result
		reasoning       gjson.Result
		reasoningEffort gjson.Result
		outputConfig    gjson.Result
		input           gjson.Result
		messages        gjson.Result
	}
	scanTopLevel := func(obj gjson.Result) topLevelFields {
		var f topLevelFields
		obj.ForEach(func(key, val gjson.Result) bool {
			switch key.Str {
			case "type":
				f.eventType = val.String()
			case "response":
				f.responseObj = val
			case "previous_response_id":
				f.prevResponseID = val
			case "tools":
				f.tools = val
			case "thinking":
				f.thinking = val
			case "reasoning":
				f.reasoning = val
			case "reasoning_effort":
				f.reasoningEffort = val
			case "output_config":
				f.outputConfig = val
			case "input":
				f.input = val
			case "messages":
				f.messages = val
			}
			return true
		})
		return f
	}

	fields := scanTopLevel(root)
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(fields.eventType)), "response.") &&
		fields.responseObj.Exists() && fields.responseObj.IsObject() {
		fields = scanTopLevel(fields.responseObj)
	}

	if fields.prevResponseID.Exists() && strings.TrimSpace(fields.prevResponseID.String()) != "" {
		profile.Class = OpenAIWorkloadHeavy
		profile.Reason = "previous_response_id"
		return profile
	}

	if fields.tools.IsArray() {
		profile.ToolCount = int(fields.tools.Get("#").Int())
		if cfg.HeavyToolsThreshold > 0 && profile.ToolCount >= cfg.HeavyToolsThreshold {
			profile.Class = OpenAIWorkloadHeavy
			profile.Reason = "tools"
			return profile
		}
	}

	if fields.thinking.Exists() && fields.thinking.IsObject() {
		thinkingType := strings.ToLower(strings.TrimSpace(fields.thinking.Get("type").String()))
		budgetTokens := fields.thinking.Get("budget_tokens")
		if thinkingType == "adaptive" ||
			(thinkingType == "enabled" && (!budgetTokens.Exists() || budgetTokens.Int() > 0)) ||
			(thinkingType == "" && budgetTokens.Int() > 0) {
			profile.Class = OpenAIWorkloadHeavy
			profile.Reason = "thinking"
			return profile
		}
	}

	if len(body) <= defaultOpenAIMaxDeepScanBodyBytes {
		if fields.input.Exists() {
			checkInputItem := func(item gjson.Result) bool {
				switch strings.ToLower(strings.TrimSpace(item.Get("type").String())) {
				case "reasoning", "compaction", "compaction_summary", "compaction_trigger":
					profile.HasReasoningOrComp = true
					return true
				}
				return false
			}
			if fields.input.IsArray() {
				fields.input.ForEach(func(_, item gjson.Result) bool {
					return !checkInputItem(item)
				})
			} else if fields.input.IsObject() {
				checkInputItem(fields.input)
			}
			if profile.HasReasoningOrComp {
				profile.Class = OpenAIWorkloadHeavy
				profile.Reason = "reasoning_history"
				return profile
			}
		}

		if fields.messages.IsArray() {
			fields.messages.ForEach(func(_, msg gjson.Result) bool {
				content := msg.Get("content")
				if content.IsArray() {
					content.ForEach(func(_, block gjson.Result) bool {
						switch strings.ToLower(strings.TrimSpace(block.Get("type").String())) {
						case "thinking", "redacted_thinking":
							profile.HasReasoningOrComp = true
							return false
						}
						return true
					})
				}
				return !profile.HasReasoningOrComp
			})
			if profile.HasReasoningOrComp {
				profile.Class = OpenAIWorkloadHeavy
				profile.Reason = "reasoning_history"
				return profile
			}
		}
	}

	if len(body) >= defaultOpenAIHighReasoningMinBytes {
		effort := ""
		if fields.reasoning.Exists() && fields.reasoning.IsObject() {
			effort = strings.ToLower(strings.TrimSpace(fields.reasoning.Get("effort").String()))
		}
		if effort == "" && fields.reasoningEffort.Exists() {
			effort = strings.ToLower(strings.TrimSpace(fields.reasoningEffort.String()))
		}
		if effort == "high" || effort == "xhigh" {
			profile.Class = OpenAIWorkloadHeavy
			profile.Reason = "high_reasoning_effort"
			return profile
		}
		if fields.outputConfig.Exists() && fields.outputConfig.IsObject() {
			outEffort := strings.ToLower(strings.TrimSpace(fields.outputConfig.Get("effort").String()))
			if outEffort == "high" || outEffort == "max" {
				profile.Class = OpenAIWorkloadHeavy
				profile.Reason = "high_reasoning_effort"
				return profile
			}
		}
	}

	return profile
}

// openAIQuotaDrainStatus evaluates the 5h soft-drain status for an OpenAI
// account (backward-compatible 5h-only wrapper over openAIQuotaDrainStatusWith7d).
func openAIQuotaDrainStatus(
	ctx context.Context,
	account *Account,
	softDrain5h float64,
	now time.Time,
) (draining bool, util5h float64, has5h bool) {
	return openAIQuotaDrainStatusWith7d(ctx, account, softDrain5h, 0, now)
}

// openAIQuotaDrainStatusWith7d evaluates the dual-window (5h & 7d) soft-drain
// status for an OpenAI OAuth account. API Key accounts, non-OpenAI accounts,
// stale/reset/missing snapshots, disabled thresholds, and windows where
// hardStop <= softDrain (anti-deadlock) are ignored independently per window.
// When both windows have usable signals, draining = draining5h || draining7d
// and util = max(util5h, util7d) so Tier 3 overflow ordering never ranks a
// near-7d-exhausted account ahead of a healthier draining account.
func openAIQuotaDrainStatusWith7d(
	ctx context.Context,
	account *Account,
	softDrain5h float64,
	softDrain7d float64,
	now time.Time,
) (draining bool, util float64, hasSignal bool) {
	if account == nil || !account.IsOpenAIOAuthLike() || len(account.Extra) == 0 {
		return false, 0, false
	}
	if now.IsZero() {
		now = time.Now()
	}

	valid5h := !math.IsNaN(softDrain5h) && !math.IsInf(softDrain5h, 0) && softDrain5h > 0 && softDrain5h < 1
	valid7d := !math.IsNaN(softDrain7d) && !math.IsInf(softDrain7d, 0) && softDrain7d > 0 && softDrain7d < 1
	if !valid5h && !valid7d {
		return false, 0, false
	}

	hardStop5h, hardStop7d := resolveOpenAIQuotaAutoPauseThresholds(ctx, account)
	disabled5h := resolveAccountExtraBool(account.Extra, "auto_pause_5h_disabled")
	disabled7d := resolveAccountExtraBool(account.Extra, "auto_pause_7d_disabled")

	check5h := valid5h && (disabled5h || hardStop5h <= 0 || hardStop5h > softDrain5h)
	check7d := valid7d && (disabled7d || hardStop7d <= 0 || hardStop7d > softDrain7d)
	if !check5h && !check7d {
		return false, 0, false
	}

	stale := openAICodexSnapshotStaleForPause(account.Extra, now)
	window5h, window7d := openAICanonicalQuotaWindows(account.Extra, now)

	var draining5h, has5h bool
	var util5h float64
	if check5h && (!stale || openAIQuotaWindowResetPending(account.Extra, "5h", now)) && window5h.hasUsed && !window5h.reset {
		util5h = clamp01(window5h.usedPercent / 100.0)
		has5h = true
		draining5h = util5h >= softDrain5h
	}

	var draining7d, has7d bool
	var util7d float64
	if check7d && (!stale || openAIQuotaWindowResetPending(account.Extra, "7d", now)) && window7d.hasUsed && !window7d.reset {
		util7d = clamp01(window7d.usedPercent / 100.0)
		has7d = true
		draining7d = util7d >= softDrain7d
	}

	if !has5h && !has7d {
		return false, 0, false
	}
	switch {
	case has5h && has7d:
		util = math.Max(util5h, util7d)
	case has5h:
		util = util5h
	default:
		util = util7d
	}
	return draining5h || draining7d, util, true
}

// GatewayActiveHeavySessionStore is an optional GatewayCache sub-interface backed
// by Redis ZSET for cross-replica active heavy session slot tracking without
// modifying the core GatewayCache interface.
type GatewayActiveHeavySessionStore interface {
	TouchActiveHeavySession(ctx context.Context, accountID int64, sessionHash string, ttl time.Duration, now time.Time) error
	ReleaseActiveHeavySession(ctx context.Context, accountID int64, sessionHash string) error
	BatchCountActiveHeavySessionsExcluding(ctx context.Context, accountIDs []int64, selfSessionHash string, now time.Time) (map[int64]int, error)
}

type distributedHeavySessionStoreHolder struct {
	store GatewayActiveHeavySessionStore
}

type heavySessionPersistOpKind uint8

const (
	heavySessionPersistTouch heavySessionPersistOpKind = iota + 1
	heavySessionPersistRelease
)

type heavySessionPersistOp struct {
	kind        heavySessionPersistOpKind
	accountID   int64
	sessionHash string
	ttl         time.Duration
	now         time.Time
	seq         uint64
}

// heavySessionLocalOverlay tracks an unsettled local Touch/Release mutation for
// a short bounded window (<=2s) so same-pod bursts immediately observe local
// updates while Redis async persistence is in flight, without double-counting
// once persisted and without holding stale L1 counts after cross-replica moves.
type heavySessionLocalOverlay struct {
	addedAccountID   int64
	removedAccountID int64
	sessionExpiresAt int64
	removedExpiresAt int64
	overlayExpiresAt int64
	seq              uint64
}

// openAIActiveHeavySessionTracker tracks distinct active heavy sticky sessions per
// account with bounded memory, sliding TTL expiry, a reverse index so moving a
// session to a new account immediately releases its prior account slot, and an
// optional distributed Redis ZSET backing store.
type openAIActiveHeavySessionTracker struct {
	mu                    sync.RWMutex
	maxAccounts           int
	maxSessionsPerAccount int
	accounts              map[int64]map[string]int64 // accountID -> sessionHash -> expiresAtUnixNano
	sessionAccount        map[string]int64           // reverse index: sessionHash -> current accountID

	distStore       atomic.Pointer[distributedHeavySessionStoreHolder]
	persistSemOnce  sync.Once
	persistSem      chan struct{}
	persistWG       sync.WaitGroup
	persistSeq      uint64
	inFlightPersist map[string]struct{}
	pendingPersist  map[string]heavySessionPersistOp
	localOverlays   map[string]heavySessionLocalOverlay
}

func newOpenAIActiveHeavySessionTracker(maxAccounts, maxSessionsPerAccount int) *openAIActiveHeavySessionTracker {
	if maxAccounts <= 0 {
		maxAccounts = defaultOpenAIHeavyTrackerMaxAccounts
	}
	if maxSessionsPerAccount <= 0 {
		maxSessionsPerAccount = defaultOpenAIHeavyTrackerMaxSessionsPerAccount
	}
	return &openAIActiveHeavySessionTracker{
		maxAccounts:           maxAccounts,
		maxSessionsPerAccount: maxSessionsPerAccount,
		accounts:              make(map[int64]map[string]int64),
		sessionAccount:        make(map[string]int64),
		persistSem:            make(chan struct{}, openAIHeavySessionMaxAsyncPersist),
		inFlightPersist:       make(map[string]struct{}),
		pendingPersist:        make(map[string]heavySessionPersistOp),
		localOverlays:         make(map[string]heavySessionLocalOverlay),
	}
}

// attachDistributedStore idempotently and thread-safely attaches an optional
// distributed Redis ZSET heavy session store to the tracker.
func (t *openAIActiveHeavySessionTracker) attachDistributedStore(store GatewayActiveHeavySessionStore) {
	if t == nil || store == nil {
		return
	}
	if cur := t.distStore.Load(); cur != nil && cur.store != nil {
		return
	}
	t.distStore.CompareAndSwap(nil, &distributedHeavySessionStoreHolder{store: store})
}

func (t *openAIActiveHeavySessionTracker) distributedStore() GatewayActiveHeavySessionStore {
	if t == nil {
		return nil
	}
	if h := t.distStore.Load(); h != nil {
		return h.store
	}
	return nil
}

func (t *openAIActiveHeavySessionTracker) hasDistributedStore() bool {
	return t.distributedStore() != nil
}

func (t *openAIActiveHeavySessionTracker) heavySessionPersistSem() chan struct{} {
	t.persistSemOnce.Do(func() {
		if t.persistSem == nil {
			t.persistSem = make(chan struct{}, openAIHeavySessionMaxAsyncPersist)
		}
	})
	return t.persistSem
}

// waitHeavySessionPersistForTest blocks until all dispatched async heavy-session
// persistence tasks have completed. Used by unit tests for deterministic assertions.
func (t *openAIActiveHeavySessionTracker) waitHeavySessionPersistForTest() {
	if t == nil {
		return
	}
	t.persistWG.Wait()
}

func (t *openAIActiveHeavySessionTracker) setLocalOverlayLocked(sessionHash string, ov heavySessionLocalOverlay, wallNowNano int64) {
	if t.localOverlays == nil {
		t.localOverlays = make(map[string]heavySessionLocalOverlay, 8)
	}
	if _, exists := t.localOverlays[sessionHash]; !exists && len(t.localOverlays) >= openAIHeavySessionMaxLocalOverlaySize {
		for h, existing := range t.localOverlays {
			if existing.overlayExpiresAt <= wallNowNano {
				delete(t.localOverlays, h)
			}
		}
		if len(t.localOverlays) >= openAIHeavySessionMaxLocalOverlaySize {
			var oldestHash string
			var oldestExp int64
			first := true
			for h, existing := range t.localOverlays {
				if first || existing.overlayExpiresAt < oldestExp {
					oldestHash = h
					oldestExp = existing.overlayExpiresAt
					first = false
				}
			}
			if !first {
				delete(t.localOverlays, oldestHash)
			}
		}
	}
	t.localOverlays[sessionHash] = ov
}

// enqueuePersistLocked dispatches op asynchronously without ever blocking the
// caller. Concurrent updates for the same sessionHash are coalesced and executed
// strictly in order by the single in-flight worker for that sessionHash.
func (t *openAIActiveHeavySessionTracker) enqueuePersistLocked(store GatewayActiveHeavySessionStore, op heavySessionPersistOp) {
	if store == nil {
		return
	}
	if t.inFlightPersist == nil {
		t.inFlightPersist = make(map[string]struct{}, 8)
	}
	if t.pendingPersist == nil {
		t.pendingPersist = make(map[string]heavySessionPersistOp, 8)
	}
	if _, active := t.inFlightPersist[op.sessionHash]; active {
		t.pendingPersist[op.sessionHash] = op
		return
	}
	sem := t.heavySessionPersistSem()
	select {
	case sem <- struct{}{}:
		t.inFlightPersist[op.sessionHash] = struct{}{}
		t.persistWG.Add(1)
		go t.runPersistLoop(store, sem, op)
	default:
		// 异步写槽位满载时优雅降级为仅 L1 + 2s local overlay，绝不阻塞热路径或泄漏 goroutine。
	}
}

func (t *openAIActiveHeavySessionTracker) runPersistLoop(
	store GatewayActiveHeavySessionStore,
	sem chan struct{},
	initialOp heavySessionPersistOp,
) {
	defer func() {
		<-sem
		t.persistWG.Done()
	}()
	cur := initialOp
	for {
		writeCtx, cancel := context.WithTimeout(context.Background(), openAIHeavySessionWriteTimeout)
		var err error
		switch cur.kind {
		case heavySessionPersistTouch:
			err = store.TouchActiveHeavySession(writeCtx, cur.accountID, cur.sessionHash, cur.ttl, cur.now)
		case heavySessionPersistRelease:
			err = store.ReleaseActiveHeavySession(writeCtx, cur.accountID, cur.sessionHash)
		}
		cancel()

		t.mu.Lock()
		if err == nil {
			if ov, ok := t.localOverlays[cur.sessionHash]; ok && ov.seq == cur.seq {
				delete(t.localOverlays, cur.sessionHash)
			}
		}
		next, hasNext := t.pendingPersist[cur.sessionHash]
		if !hasNext {
			delete(t.inFlightPersist, cur.sessionHash)
			t.mu.Unlock()
			return
		}
		delete(t.pendingPersist, cur.sessionHash)
		t.mu.Unlock()
		cur = next
	}
}

func (t *openAIActiveHeavySessionTracker) deleteFromAccountLocked(accountID int64, sessionHash string) {
	if sessions := t.accounts[accountID]; len(sessions) > 0 {
		delete(sessions, sessionHash)
		if len(sessions) == 0 {
			delete(t.accounts, accountID)
		}
	}
	if owner, ok := t.sessionAccount[sessionHash]; ok && owner == accountID {
		delete(t.sessionAccount, sessionHash)
	}
}

// Touch records or refreshes (accountID, sessionHash) with a sliding TTL.
// If sessionHash was previously tracked on a different account, that old slot is
// atomically released before inserting into accountID.
func (t *openAIActiveHeavySessionTracker) Touch(accountID int64, sessionHash string, ttl time.Duration, now time.Time) {
	t.touchWithPrevAccountAndSync(accountID, 0, sessionHash, ttl, now, true)
}

// touchWithPrevAccountAndSync records or refreshes (accountID, sessionHash) and
// also cleans up prevAccountID in L1 when migrating across accounts. When
// syncDistributed is false (e.g. session continuity master switch disabled),
// only L1 memory is updated for passive baseline metrics with zero Redis writes.
func (t *openAIActiveHeavySessionTracker) touchWithPrevAccountAndSync(
	accountID, prevAccountID int64,
	sessionHash string,
	ttl time.Duration,
	now time.Time,
	syncDistributed bool,
) {
	if t == nil || accountID <= 0 || ttl <= 0 {
		return
	}
	sessionHash = strings.TrimSpace(sessionHash)
	if sessionHash == "" {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowNano := now.UnixNano()
	expiresAt := now.Add(ttl).UnixNano()
	var store GatewayActiveHeavySessionStore
	if syncDistributed {
		store = t.distributedStore()
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	oldAccID, hadOld := t.sessionAccount[sessionHash]
	oldExp := int64(0)
	if hadOld {
		if oldSessions := t.accounts[oldAccID]; oldSessions != nil {
			oldExp = oldSessions[sessionHash]
		}
	}
	wasActiveOnSame := hadOld && oldAccID == accountID && oldExp > nowNano
	wasActiveOnOther := hadOld && oldAccID != accountID && oldExp > nowNano

	if hadOld && oldAccID != accountID {
		t.deleteFromAccountLocked(oldAccID, sessionHash)
	}
	if prevAccountID > 0 && prevAccountID != accountID && (!hadOld || oldAccID != prevAccountID) {
		if prevSessions := t.accounts[prevAccountID]; prevSessions != nil {
			if prevExp := prevSessions[sessionHash]; prevExp > nowNano && !wasActiveOnOther {
				oldAccID = prevAccountID
				oldExp = prevExp
				wasActiveOnOther = true
			}
		}
		t.deleteFromAccountLocked(prevAccountID, sessionHash)
	}

	sessions := t.accounts[accountID]
	if sessions == nil {
		if len(t.accounts) >= t.maxAccounts {
			t.sweepExpiredLocked(nowNano)
		}
		if len(t.accounts) >= t.maxAccounts {
			t.evictOldestAccountLocked()
		}
		sessions = make(map[string]int64, 4)
		t.accounts[accountID] = sessions
	}

	if _, exists := sessions[sessionHash]; !exists && len(sessions) >= t.maxSessionsPerAccount {
		for hash, exp := range sessions {
			if exp <= nowNano {
				delete(sessions, hash)
				if owner, ok := t.sessionAccount[hash]; ok && owner == accountID {
					delete(t.sessionAccount, hash)
				}
			}
		}
		if len(sessions) >= t.maxSessionsPerAccount {
			var oldestHash string
			var oldestExp int64
			first := true
			for hash, exp := range sessions {
				if first || exp < oldestExp {
					oldestHash = hash
					oldestExp = exp
					first = false
				}
			}
			if !first {
				delete(sessions, oldestHash)
				if owner, ok := t.sessionAccount[oldestHash]; ok && owner == accountID {
					delete(t.sessionAccount, oldestHash)
				}
			}
		}
	}

	sessions[sessionHash] = expiresAt
	t.sessionAccount[sessionHash] = accountID

	if store != nil {
		wallNowNano := time.Now().UnixNano()
		t.persistSeq++
		seq := t.persistSeq

		prevOv, hasPrev := t.localOverlays[sessionHash]
		if hasPrev && prevOv.overlayExpiresAt <= wallNowNano {
			hasPrev = false
		}
		var nextOv heavySessionLocalOverlay
		needOverlay := false
		if hasPrev {
			nextOv = prevOv
			if nextOv.removedAccountID == accountID {
				nextOv.addedAccountID = 0
				nextOv.removedAccountID = 0
			} else {
				nextOv.addedAccountID = accountID
				nextOv.sessionExpiresAt = expiresAt
				needOverlay = true
			}
		} else if !wasActiveOnSame {
			nextOv = heavySessionLocalOverlay{
				addedAccountID:   accountID,
				sessionExpiresAt: expiresAt,
			}
			if wasActiveOnOther {
				nextOv.removedAccountID = oldAccID
				nextOv.removedExpiresAt = oldExp
			}
			needOverlay = true
		}
		if needOverlay {
			nextOv.overlayExpiresAt = wallNowNano + int64(openAIHeavySessionLocalOverlayWindow)
			nextOv.seq = seq
			t.setLocalOverlayLocked(sessionHash, nextOv, wallNowNano)
		} else if hasPrev {
			delete(t.localOverlays, sessionHash)
		}

		t.enqueuePersistLocked(store, heavySessionPersistOp{
			kind:        heavySessionPersistTouch,
			accountID:   accountID,
			sessionHash: sessionHash,
			ttl:         ttl,
			now:         now,
			seq:         seq,
		})
	}
}

func (t *openAIActiveHeavySessionTracker) recordReleaseLocked(store GatewayActiveHeavySessionStore, accountID int64, sessionHash string, oldExp int64) {
	if store == nil {
		return
	}
	wallNowNano := time.Now().UnixNano()
	t.persistSeq++
	seq := t.persistSeq

	prevOv, hasPrev := t.localOverlays[sessionHash]
	if hasPrev && prevOv.overlayExpiresAt <= wallNowNano {
		hasPrev = false
	}
	if hasPrev && prevOv.addedAccountID == accountID {
		if prevOv.removedAccountID > 0 {
			prevOv.addedAccountID = 0
			prevOv.sessionExpiresAt = 0
			prevOv.overlayExpiresAt = wallNowNano + int64(openAIHeavySessionLocalOverlayWindow)
			prevOv.seq = seq
			t.setLocalOverlayLocked(sessionHash, prevOv, wallNowNano)
		} else {
			delete(t.localOverlays, sessionHash)
		}
	} else if oldExp > 0 {
		ov := heavySessionLocalOverlay{
			removedAccountID: accountID,
			removedExpiresAt: oldExp,
			overlayExpiresAt: wallNowNano + int64(openAIHeavySessionLocalOverlayWindow),
			seq:              seq,
		}
		t.setLocalOverlayLocked(sessionHash, ov, wallNowNano)
	}

	t.enqueuePersistLocked(store, heavySessionPersistOp{
		kind:        heavySessionPersistRelease,
		accountID:   accountID,
		sessionHash: sessionHash,
		seq:         seq,
	})
}

// Delete removes sessionHash from accountID (e.g. when a session switches to another account).
func (t *openAIActiveHeavySessionTracker) Delete(accountID int64, sessionHash string) {
	t.deleteWithSync(accountID, sessionHash, true)
}

func (t *openAIActiveHeavySessionTracker) deleteWithSync(accountID int64, sessionHash string, syncDistributed bool) {
	if t == nil || accountID <= 0 {
		return
	}
	sessionHash = strings.TrimSpace(sessionHash)
	if sessionHash == "" {
		return
	}
	var store GatewayActiveHeavySessionStore
	if syncDistributed {
		store = t.distributedStore()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	oldExp := int64(0)
	if sessions := t.accounts[accountID]; sessions != nil {
		oldExp = sessions[sessionHash]
	}
	t.deleteFromAccountLocked(accountID, sessionHash)
	t.recordReleaseLocked(store, accountID, sessionHash, oldExp)
}

// ReleaseOtherAccount removes sessionHash from any previously tracked account
// other than currentAccountID (preserving a Heavy slot if the session stayed on
// currentAccountID during a Light turn, while releasing it immediately on switch).
func (t *openAIActiveHeavySessionTracker) ReleaseOtherAccount(currentAccountID int64, sessionHash string) {
	t.releaseOtherAccountWithSync(currentAccountID, sessionHash, true)
}

func (t *openAIActiveHeavySessionTracker) releaseOtherAccountWithSync(currentAccountID int64, sessionHash string, syncDistributed bool) {
	if t == nil {
		return
	}
	sessionHash = strings.TrimSpace(sessionHash)
	if sessionHash == "" {
		return
	}
	var store GatewayActiveHeavySessionStore
	if syncDistributed {
		store = t.distributedStore()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if oldAccID, ok := t.sessionAccount[sessionHash]; ok && oldAccID != currentAccountID {
		oldExp := int64(0)
		if sessions := t.accounts[oldAccID]; sessions != nil {
			oldExp = sessions[sessionHash]
		}
		t.deleteFromAccountLocked(oldAccID, sessionHash)
		t.recordReleaseLocked(store, oldAccID, sessionHash, oldExp)
	}
}

// RefreshIfTracked extends the sliding TTL for (accountID, sessionHash) only if
// the session is currently actively tracked on accountID.
func (t *openAIActiveHeavySessionTracker) RefreshIfTracked(accountID int64, sessionHash string, ttl time.Duration, now time.Time) bool {
	return t.refreshIfTrackedWithSync(accountID, sessionHash, ttl, now, true)
}

func (t *openAIActiveHeavySessionTracker) refreshIfTrackedWithSync(accountID int64, sessionHash string, ttl time.Duration, now time.Time, syncDistributed bool) bool {
	if t == nil || accountID <= 0 || ttl <= 0 {
		return false
	}
	sessionHash = strings.TrimSpace(sessionHash)
	if sessionHash == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowNano := now.UnixNano()
	expiresAt := now.Add(ttl).UnixNano()
	var store GatewayActiveHeavySessionStore
	if syncDistributed {
		store = t.distributedStore()
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	sessions := t.accounts[accountID]
	if exp, ok := sessions[sessionHash]; ok && exp > nowNano {
		sessions[sessionHash] = expiresAt
		t.sessionAccount[sessionHash] = accountID
		if store != nil {
			wallNowNano := time.Now().UnixNano()
			t.persistSeq++
			seq := t.persistSeq
			if ov, hasOv := t.localOverlays[sessionHash]; hasOv && ov.overlayExpiresAt > wallNowNano && ov.addedAccountID == accountID {
				ov.sessionExpiresAt = expiresAt
				ov.overlayExpiresAt = wallNowNano + int64(openAIHeavySessionLocalOverlayWindow)
				ov.seq = seq
				t.localOverlays[sessionHash] = ov
			}
			t.enqueuePersistLocked(store, heavySessionPersistOp{
				kind:        heavySessionPersistTouch,
				accountID:   accountID,
				sessionHash: sessionHash,
				ttl:         ttl,
				now:         now,
				seq:         seq,
			})
		}
		return true
	}
	return false
}

func (t *openAIActiveHeavySessionTracker) sweepExpiredLocked(nowNano int64) {
	for accountID, sessions := range t.accounts {
		for hash, exp := range sessions {
			if exp <= nowNano {
				delete(sessions, hash)
				if owner, ok := t.sessionAccount[hash]; ok && owner == accountID {
					delete(t.sessionAccount, hash)
				}
			}
		}
		if len(sessions) == 0 {
			delete(t.accounts, accountID)
		}
	}
}

func (t *openAIActiveHeavySessionTracker) evictOldestAccountLocked() {
	var victimID int64
	var victimMaxExp int64
	first := true
	for accountID, sessions := range t.accounts {
		var maxExp int64
		for _, exp := range sessions {
			if exp > maxExp {
				maxExp = exp
			}
		}
		if first || maxExp < victimMaxExp {
			victimID = accountID
			victimMaxExp = maxExp
			first = false
		}
	}
	if !first {
		for hash := range t.accounts[victimID] {
			if owner, ok := t.sessionAccount[hash]; ok && owner == victimID {
				delete(t.sessionAccount, hash)
			}
		}
		delete(t.accounts, victimID)
	}
}

// CountExcluding returns the count of non-expired heavy sessions on accountID
// excluding selfSessionHash so a session never double-counts itself.
func (t *openAIActiveHeavySessionTracker) CountExcluding(accountID int64, selfSessionHash string, now time.Time) int {
	if t == nil || accountID <= 0 {
		return 0
	}
	self := strings.TrimSpace(selfSessionHash)
	nowNano := now.UnixNano()

	t.mu.RLock()
	defer t.mu.RUnlock()

	return t.countExcludingLocked(accountID, self, nowNano)
}

func (t *openAIActiveHeavySessionTracker) countExcludingLocked(accountID int64, self string, nowNano int64) int {
	sessions := t.accounts[accountID]
	if len(sessions) == 0 {
		return 0
	}
	count := 0
	for hash, exp := range sessions {
		if exp > nowNano && (self == "" || hash != self) {
			count++
		}
	}
	return count
}

func (t *openAIActiveHeavySessionTracker) countBatchL1(uniqueIDs []int64, self string, now time.Time) map[int64]int {
	nowNano := now.UnixNano()
	counts := make(map[int64]int, len(uniqueIDs))
	t.mu.RLock()
	for _, accID := range uniqueIDs {
		counts[accID] = t.countExcludingLocked(accID, self, nowNano)
	}
	t.mu.RUnlock()
	return counts
}

// BatchCountExcluding returns active heavy session counts for accountIDs
// excluding selfSessionHash. When a distributed store is attached, it issues a
// single batched lookup capped at 150ms and merges unsettled local overlays
// (<=2s) before clamping >=0; on error or timeout it strictly fails open to L1.
func (t *openAIActiveHeavySessionTracker) BatchCountExcluding(
	ctx context.Context,
	accountIDs []int64,
	selfSessionHash string,
	now time.Time,
) map[int64]int {
	if t == nil || len(accountIDs) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(accountIDs))
	uniqueIDs := make([]int64, 0, len(accountIDs))
	for _, id := range accountIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	self := strings.TrimSpace(selfSessionHash)

	store := t.distributedStore()
	if store == nil {
		return t.countBatchL1(uniqueIDs, self, now)
	}

	parentCtx := ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	readCtx, cancel := context.WithTimeout(parentCtx, openAIHeavySessionReadTimeout)
	remoteCounts, err := store.BatchCountActiveHeavySessionsExcluding(readCtx, uniqueIDs, self, now)
	cancel()
	if err != nil {
		return t.countBatchL1(uniqueIDs, self, now)
	}

	counts := make(map[int64]int, len(uniqueIDs))
	for _, id := range uniqueIDs {
		c := remoteCounts[id]
		if c < 0 {
			c = 0
		}
		counts[id] = c
	}

	nowNano := now.UnixNano()
	wallNowNano := time.Now().UnixNano()
	t.mu.RLock()
	for hash, ov := range t.localOverlays {
		if ov.overlayExpiresAt <= wallNowNano {
			continue
		}
		if self != "" && hash == self {
			continue
		}
		if ov.removedAccountID > 0 {
			if _, wanted := counts[ov.removedAccountID]; wanted {
				if ov.removedExpiresAt == 0 || ov.removedExpiresAt > nowNano {
					counts[ov.removedAccountID]--
				}
			}
		}
		if ov.addedAccountID > 0 && ov.sessionExpiresAt > nowNano {
			if _, wanted := counts[ov.addedAccountID]; wanted {
				counts[ov.addedAccountID]++
			}
		}
	}
	t.mu.RUnlock()

	for id, c := range counts {
		if c < 0 {
			counts[id] = 0
		}
	}
	return counts
}

// SnapshotActiveCounts returns the number of accounts with active heavy sessions
// and total active heavy session slots at now.
func (t *openAIActiveHeavySessionTracker) SnapshotActiveCounts(now time.Time) (trackedAccounts, activeHeavySessions int) {
	if t == nil {
		return 0, 0
	}
	nowNano := now.UnixNano()

	t.mu.RLock()
	defer t.mu.RUnlock()

	for _, sessions := range t.accounts {
		active := 0
		for _, exp := range sessions {
			if exp > nowNano {
				active++
			}
		}
		if active > 0 {
			trackedAccounts++
			activeHeavySessions += active
		}
	}
	return trackedAccounts, activeHeavySessions
}

type openAISessionContinuityCandidateMeta struct {
	priority    int
	tier        int
	draining    bool
	drainUtil   float64
	activeHeavy int
}

// openAISessionContinuityTierWithCount computes the continuity tier and metadata
// for one candidate account using a pre-fetched active heavy session count:
//   - Heavy: 0 = Fresh Runway, 1 = Fresh but Busy, 2 = Draining Overflow
//   - Light: 0 = Drain Harvester, 1 = Fresh Fallback
func openAISessionContinuityTierWithCount(
	ctx context.Context,
	account *Account,
	workloadClass OpenAIWorkloadClass,
	softDrain5h float64,
	softDrain7d float64,
	maxActiveHeavy int,
	activeHeavy int,
	now time.Time,
) openAISessionContinuityCandidateMeta {
	draining, drainUtil, _ := openAIQuotaDrainStatusWith7d(ctx, account, softDrain5h, softDrain7d, now)
	if activeHeavy < 0 {
		activeHeavy = 0
	}
	meta := openAISessionContinuityCandidateMeta{
		priority:    openAIAccountSchedulingPriority(account),
		draining:    draining,
		drainUtil:   drainUtil,
		activeHeavy: activeHeavy,
	}
	switch workloadClass {
	case OpenAIWorkloadHeavy:
		if draining {
			meta.tier = openAIContinuityTierHeavyDraining
		} else if maxActiveHeavy > 0 && activeHeavy >= maxActiveHeavy {
			meta.tier = openAIContinuityTierHeavyFreshBusy
		} else {
			meta.tier = openAIContinuityTierHeavyFreshRunway
		}
	case OpenAIWorkloadLight:
		if draining {
			meta.tier = openAIContinuityTierLightDraining
		} else {
			meta.tier = openAIContinuityTierLightFresh
		}
	default:
		meta.tier = 0
	}
	return meta
}

func isContinuityMetaBetter(
	a, b openAISessionContinuityCandidateMeta,
	workloadClass OpenAIWorkloadClass,
) (decided bool, aBetter bool) {
	if a.priority != b.priority {
		return true, a.priority < b.priority
	}
	if a.tier != b.tier {
		return true, a.tier < b.tier
	}
	if workloadClass == OpenAIWorkloadHeavy && a.tier == openAIContinuityTierHeavyDraining {
		if a.drainUtil != b.drainUtil {
			return true, a.drainUtil < b.drainUtil
		}
		if a.activeHeavy != b.activeHeavy {
			return true, a.activeHeavy < b.activeHeavy
		}
	}
	return false, false
}

// reorderAccountsBySessionContinuity stably reorders accounts by (Priority, ContinuityTier)
// while strictly preserving priority bands and existing tie-break order within each band.
func reorderAccountsBySessionContinuity(
	ctx context.Context,
	accounts []*Account,
	workloadClass OpenAIWorkloadClass,
	selfSessionHash string,
	cfg config.GatewayOpenAISessionContinuityConfig,
	tracker *openAIActiveHeavySessionTracker,
	now time.Time,
) {
	if !cfg.Enabled || workloadClass == OpenAIWorkloadUnknown || len(accounts) <= 1 {
		return
	}
	var activeHeavyMap map[int64]int
	if tracker != nil && workloadClass == OpenAIWorkloadHeavy {
		accountIDs := make([]int64, 0, len(accounts))
		for _, acc := range accounts {
			if acc != nil && acc.ID > 0 {
				accountIDs = append(accountIDs, acc.ID)
			}
		}
		activeHeavyMap = tracker.BatchCountExcluding(ctx, accountIDs, selfSessionHash, now)
	}
	type item struct {
		account *Account
		meta    openAISessionContinuityCandidateMeta
	}
	items := make([]item, len(accounts))
	for i, acc := range accounts {
		activeHeavy := 0
		if acc != nil {
			activeHeavy = activeHeavyMap[acc.ID]
		}
		items[i] = item{
			account: acc,
			meta: openAISessionContinuityTierWithCount(
				ctx, acc, workloadClass,
				cfg.SoftDrain5hThreshold, cfg.SoftDrain7dThreshold, cfg.MaxActiveHeavySessions, activeHeavy, now,
			),
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if decided, better := isContinuityMetaBetter(items[i].meta, items[j].meta, workloadClass); decided {
			return better
		}
		return false
	})
	for i := range items {
		accounts[i] = items[i].account
	}
}

// reorderAccountsBySessionContinuityForFallbackWait stably reorders Legacy Layer 3
// fallback candidates by (Priority, ContinuityTier) and applies a lightweight atomic
// round-robin rotation within contiguous runs that tie on Priority, ContinuityMeta,
// WaitingCount, upstream rate order, OAuth/API-Key kind, and compact tier so
// concurrent storms fan out across peers instead of piling onto the first account.
func reorderAccountsBySessionContinuityForFallbackWait(
	ctx context.Context,
	accounts []*Account,
	workloadClass OpenAIWorkloadClass,
	selfSessionHash string,
	cfg config.GatewayOpenAISessionContinuityConfig,
	tracker *openAIActiveHeavySessionTracker,
	now time.Time,
	waitingCountOf func(*Account) int,
	rateOrder openAILegacyUpstreamRateOrder,
	requireCompact bool,
	rrCursor *atomic.Uint64,
) {
	if !cfg.Enabled || workloadClass == OpenAIWorkloadUnknown || len(accounts) <= 1 {
		return
	}
	var activeHeavyMap map[int64]int
	if tracker != nil && workloadClass == OpenAIWorkloadHeavy {
		accountIDs := make([]int64, 0, len(accounts))
		for _, acc := range accounts {
			if acc != nil && acc.ID > 0 {
				accountIDs = append(accountIDs, acc.ID)
			}
		}
		activeHeavyMap = tracker.BatchCountExcluding(ctx, accountIDs, selfSessionHash, now)
	}
	type item struct {
		account *Account
		meta    openAISessionContinuityCandidateMeta
	}
	items := make([]item, len(accounts))
	for i, acc := range accounts {
		activeHeavy := 0
		if acc != nil {
			activeHeavy = activeHeavyMap[acc.ID]
		}
		items[i] = item{
			account: acc,
			meta: openAISessionContinuityTierWithCount(
				ctx, acc, workloadClass,
				cfg.SoftDrain5hThreshold, cfg.SoftDrain7dThreshold, cfg.MaxActiveHeavySessions, activeHeavy, now,
			),
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if decided, better := isContinuityMetaBetter(items[i].meta, items[j].meta, workloadClass); decided {
			return better
		}
		return false
	})
	if rrCursor != nil {
		sameBand := func(a, b item) bool {
			if a.account == nil || b.account == nil {
				return false
			}
			if a.meta.priority != b.meta.priority || a.meta.tier != b.meta.tier {
				return false
			}
			if workloadClass == OpenAIWorkloadHeavy && a.meta.tier == openAIContinuityTierHeavyDraining {
				if a.meta.drainUtil != b.meta.drainUtil || a.meta.activeHeavy != b.meta.activeHeavy {
					return false
				}
			}
			if a.account.IsOpenAIOAuthLike() != b.account.IsOpenAIOAuthLike() {
				return false
			}
			if waitingCountOf != nil && waitingCountOf(a.account) != waitingCountOf(b.account) {
				return false
			}
			if rateOrder.enabled && rateOrder.compare(a.account, b.account) != 0 {
				return false
			}
			if requireCompact && openAICompactSupportTier(a.account) != openAICompactSupportTier(b.account) {
				return false
			}
			return true
		}
		for i := 0; i < len(items); {
			j := i + 1
			for j < len(items) && sameBand(items[i], items[j]) {
				j++
			}
			runLen := j - i
			if runLen > 1 {
				offset := int((rrCursor.Add(1) - 1) % uint64(runLen))
				if offset > 0 {
					rotated := make([]item, runLen)
					copy(rotated, items[i+offset:j])
					copy(rotated[runLen-offset:], items[i:i+offset])
					copy(items[i:j], rotated)
				}
			}
			i = j
		}
	}
	for i := range items {
		accounts[i] = items[i].account
	}
}

// reorderAccountWithLoadBySessionContinuity stably reorders legacy load-aware candidates
// by (Priority, ContinuityTier) while strictly preserving priority bands and existing
// load/LRU/shuffle order within each tier.
func reorderAccountWithLoadBySessionContinuity(
	ctx context.Context,
	candidates []accountWithLoad,
	workloadClass OpenAIWorkloadClass,
	selfSessionHash string,
	cfg config.GatewayOpenAISessionContinuityConfig,
	tracker *openAIActiveHeavySessionTracker,
	now time.Time,
) {
	if !cfg.Enabled || workloadClass == OpenAIWorkloadUnknown || len(candidates) <= 1 {
		return
	}
	var activeHeavyMap map[int64]int
	if tracker != nil && workloadClass == OpenAIWorkloadHeavy {
		accountIDs := make([]int64, 0, len(candidates))
		for _, cand := range candidates {
			if cand.account != nil && cand.account.ID > 0 {
				accountIDs = append(accountIDs, cand.account.ID)
			}
		}
		activeHeavyMap = tracker.BatchCountExcluding(ctx, accountIDs, selfSessionHash, now)
	}
	type item struct {
		candidate accountWithLoad
		meta      openAISessionContinuityCandidateMeta
	}
	items := make([]item, len(candidates))
	for i, cand := range candidates {
		activeHeavy := 0
		if cand.account != nil {
			activeHeavy = activeHeavyMap[cand.account.ID]
		}
		items[i] = item{
			candidate: cand,
			meta: openAISessionContinuityTierWithCount(
				ctx, cand.account, workloadClass,
				cfg.SoftDrain5hThreshold, cfg.SoftDrain7dThreshold, cfg.MaxActiveHeavySessions, activeHeavy, now,
			),
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if decided, better := isContinuityMetaBetter(items[i].meta, items[j].meta, workloadClass); decided {
			return better
		}
		return false
	})
	for i := range items {
		candidates[i] = items[i].candidate
	}
}

// buildContinuityOpenAISelectionOrder constructs the priority-band-preserving,
// continuity-tiered selection order for the advanced scheduler.
func buildContinuityOpenAISelectionOrder(
	ctx context.Context,
	pool []openAIAccountCandidateScore,
	req OpenAIAccountScheduleRequest,
	plan openAIAccountLoadPlan,
	cfg config.GatewayOpenAISessionContinuityConfig,
	tracker *openAIActiveHeavySessionTracker,
	now time.Time,
) []openAIAccountCandidateScore {
	if len(pool) == 0 || plan.topK <= 0 {
		return nil
	}

	var stickyLead []openAIAccountCandidateScore
	remaining := pool
	if req.StickyWeighted && (req.StickyPreviousAccountID > 0 || req.StickyAccountID > 0) {
		poolTopK := plan.topK
		if poolTopK > len(pool) {
			poolTopK = len(pool)
		}
		topKRanked := selectTopKOpenAICandidates(pool, poolTopK)
		stickySeen := make(map[int64]struct{}, 2)
		for _, stickyID := range []int64{req.StickyPreviousAccountID, req.StickyAccountID} {
			if stickyID <= 0 {
				continue
			}
			if _, dup := stickySeen[stickyID]; dup {
				continue
			}
			for _, cand := range topKRanked {
				if cand.account != nil && cand.account.ID == stickyID {
					stickyLead = append(stickyLead, cand)
					stickySeen[stickyID] = struct{}{}
					break
				}
			}
		}
		if len(stickyLead) > 0 {
			remaining = make([]openAIAccountCandidateScore, 0, len(pool)-len(stickyLead))
			for _, cand := range pool {
				if cand.account != nil {
					if _, isSticky := stickySeen[cand.account.ID]; isSticky {
						continue
					}
				}
				remaining = append(remaining, cand)
			}
		}
	}

	var activeHeavyMap map[int64]int
	if tracker != nil && req.Workload.Class == OpenAIWorkloadHeavy && len(remaining) > 0 {
		accountIDs := make([]int64, 0, len(remaining))
		for _, cand := range remaining {
			if cand.account != nil && cand.account.ID > 0 {
				accountIDs = append(accountIDs, cand.account.ID)
			}
		}
		activeHeavyMap = tracker.BatchCountExcluding(ctx, accountIDs, req.SessionHash, now)
	}

	type annotated struct {
		candidate openAIAccountCandidateScore
		meta      openAISessionContinuityCandidateMeta
	}
	items := make([]annotated, len(remaining))
	for i, cand := range remaining {
		activeHeavy := 0
		if cand.account != nil {
			activeHeavy = activeHeavyMap[cand.account.ID]
		}
		items[i] = annotated{
			candidate: cand,
			meta: openAISessionContinuityTierWithCount(
				ctx, cand.account, req.Workload.Class,
				cfg.SoftDrain5hThreshold, cfg.SoftDrain7dThreshold, cfg.MaxActiveHeavySessions, activeHeavy, now,
			),
		}
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].meta.priority != items[j].meta.priority {
			return items[i].meta.priority < items[j].meta.priority
		}
		return items[i].meta.tier < items[j].meta.tier
	})

	out := make([]openAIAccountCandidateScore, 0, len(pool))
	out = append(out, stickyLead...)

	for start := 0; start < len(items); {
		end := start + 1
		for end < len(items) &&
			items[end].meta.priority == items[start].meta.priority &&
			items[end].meta.tier == items[start].meta.tier {
			end++
		}
		group := items[start:end]
		if req.Workload.Class == OpenAIWorkloadHeavy && group[0].meta.tier == openAIContinuityTierHeavyDraining {
			sort.SliceStable(group, func(i, j int) bool {
				if group[i].meta.drainUtil != group[j].meta.drainUtil {
					return group[i].meta.drainUtil < group[j].meta.drainUtil
				}
				if group[i].meta.activeHeavy != group[j].meta.activeHeavy {
					return group[i].meta.activeHeavy < group[j].meta.activeHeavy
				}
				return isOpenAIAccountCandidateBetter(group[i].candidate, group[j].candidate)
			})
			for _, g := range group {
				out = append(out, g.candidate)
			}
		} else {
			bucket := make([]openAIAccountCandidateScore, len(group))
			for i, g := range group {
				bucket[i] = g.candidate
			}
			groupTopK := plan.topK
			if groupTopK > len(bucket) {
				groupTopK = len(bucket)
			}
			ranked := selectTopKOpenAICandidates(bucket, groupTopK)
			primary := buildOpenAIWeightedSelectionOrder(ranked, req)
			out = append(out, primary...)
			if groupTopK < len(bucket) {
				selected := make(map[int64]struct{}, len(primary))
				for _, c := range primary {
					if c.account != nil {
						selected[c.account.ID] = struct{}{}
					}
				}
				overflow := make([]openAIAccountCandidateScore, 0, len(bucket)-len(primary))
				for _, c := range bucket {
					if c.account != nil {
						if _, ok := selected[c.account.ID]; !ok {
							overflow = append(overflow, c)
						}
					}
				}
				sort.Slice(overflow, func(i, j int) bool {
					return isOpenAIAccountCandidateBetter(overflow[i], overflow[j])
				})
				out = append(out, overflow...)
			}
		}
		start = end
	}

	return out
}

// OpenAISessionContinuityMetricsSnapshot is the read-only observability snapshot
// exposed by GET /api/v1/admin/ops/openai-scheduler/continuity.
type OpenAISessionContinuityMetricsSnapshot struct {
	Enabled                  bool    `json:"enabled"`
	SoftDrain5hThreshold     float64 `json:"soft_drain_5h_threshold"`
	SoftDrain7dThreshold     float64 `json:"soft_drain_7d_threshold"`
	MaxActiveHeavySessions   int     `json:"max_active_heavy_sessions"`
	HeavySessionTTLSeconds   int     `json:"heavy_session_ttl_seconds"`
	HeavyInputBytesThreshold int     `json:"heavy_input_bytes_threshold"`
	HeavyToolsThreshold      int     `json:"heavy_tools_threshold"`

	TotalOpenAISelections   int64   `json:"total_openai_selections"`
	ExistingStickyAttempts  int64   `json:"existing_sticky_attempts"`
	MidwaySwitchTotal       int64   `json:"midway_switch_total"`
	FailoverSwitchTotal     int64   `json:"failover_switch_total"`
	SessionMidwaySwitchRate float64 `json:"session_midway_switch_rate"`

	CacheColdStartTokensOnSwitch int64 `json:"cache_cold_start_tokens_on_switch"`
	SwitchObservedResponses      int64 `json:"switch_observed_responses"`

	EncryptedStripEventsTotal          int64   `json:"encrypted_strip_events_total"`
	EncryptedStripItemsTotal           int64   `json:"encrypted_strip_items_total"`
	ProactiveEncryptedStripEventsTotal int64   `json:"proactive_encrypted_strip_events_total"`
	ProactiveEncryptedStripItemsTotal  int64   `json:"proactive_encrypted_strip_items_total"`
	ReactiveEncryptedStripEventsTotal  int64   `json:"reactive_encrypted_strip_events_total"`
	ReactiveEncryptedStripItemsTotal   int64   `json:"reactive_encrypted_strip_items_total"`
	EncryptedContentStripRate          float64 `json:"encrypted_content_strip_rate"`

	DrainSelectLightTotal         int64 `json:"drain_select_light_total"`
	DrainSelectStickyTotal        int64 `json:"drain_select_sticky_total"`
	DrainSelectHeavyFallbackTotal int64 `json:"drain_select_heavy_fallback_total"`
	DrainCompletedTokens          int64 `json:"drain_completed_tokens"`

	HeavyRequestsTotal       int64  `json:"heavy_requests_total"`
	LightRequestsTotal       int64  `json:"light_requests_total"`
	TrackedHeavyAccounts     int    `json:"tracked_heavy_accounts"`
	ActiveHeavySessions      int    `json:"active_heavy_sessions"`
	HeavySessionStoreBackend string `json:"heavy_session_store_backend"`

	HandoffCheckpointEnabled        bool    `json:"handoff_checkpoint_enabled"`
	HandoffWarn5hThreshold          float64 `json:"handoff_warn_5h_threshold"`
	HandoffCheckpointGeneratedTotal int64   `json:"handoff_checkpoint_generated_total"`
	HandoffCheckpointInjectedTotal  int64   `json:"handoff_checkpoint_injected_total"`
	HandoffCheckpointFailedTotal    int64   `json:"handoff_checkpoint_failed_total"`
}

// DefaultOpenAISessionContinuityMetricsSnapshot returns a zero-traffic snapshot
// populated with default configuration values.
func DefaultOpenAISessionContinuityMetricsSnapshot() OpenAISessionContinuityMetricsSnapshot {
	cfg := DefaultOpenAISessionContinuityConfig()
	return OpenAISessionContinuityMetricsSnapshot{
		Enabled:                  cfg.Enabled,
		SoftDrain5hThreshold:     cfg.SoftDrain5hThreshold,
		SoftDrain7dThreshold:     cfg.SoftDrain7dThreshold,
		MaxActiveHeavySessions:   cfg.MaxActiveHeavySessions,
		HeavySessionTTLSeconds:   cfg.HeavySessionTTLSeconds,
		HeavyInputBytesThreshold: cfg.HeavyInputBytesThreshold,
		HeavyToolsThreshold:      cfg.HeavyToolsThreshold,
		HeavySessionStoreBackend: openAIHeavySessionStoreBackendMemory,
		HandoffCheckpointEnabled: cfg.HandoffCheckpointEnabled,
		HandoffWarn5hThreshold:   cfg.HandoffWarn5hThreshold,
	}
}

// RenderPrometheus renders the snapshot in Prometheus text exposition format (0.0.4)
// using only Go stdlib (no external Prometheus dependency).
func (s OpenAISessionContinuityMetricsSnapshot) RenderPrometheus() string {
	var b strings.Builder
	b.Grow(2048)

	enabledVal := 0
	if s.Enabled {
		enabledVal = 1
	}

	writeGaugeInt := func(name, help string, value int64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %d\n", name, help, name, name, value)
	}
	writeGaugeFloat := func(name, help string, value float64) {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			value = 0
		}
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %s\n", name, help, name, name, strconv.FormatFloat(value, 'f', -1, 64))
	}
	writeCounterInt := func(name, help string, value int64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, value)
	}

	writeGaugeInt("sub2api_openai_session_continuity_enabled", "Whether OpenAI session-continuity scheduling is enabled (1=enabled, 0=passive baseline).", int64(enabledVal))
	writeGaugeFloat("sub2api_openai_session_continuity_soft_drain_5h_threshold", "Configured 5h soft-drain watermark ratio [0, 1].", s.SoftDrain5hThreshold)
	writeGaugeFloat("sub2api_openai_session_continuity_soft_drain_7d_threshold", "Configured 7d soft-drain watermark ratio [0, 1).", s.SoftDrain7dThreshold)
	writeGaugeInt("sub2api_openai_session_continuity_max_active_heavy_sessions", "Configured soft cap of active heavy sessions per account.", int64(s.MaxActiveHeavySessions))

	writeCounterInt("sub2api_openai_session_continuity_selections_total", "Total successful OpenAI account selections observed.", s.TotalOpenAISelections)
	writeCounterInt("sub2api_openai_session_continuity_existing_sticky_attempts_total", "Total OpenAI account selections with a prior sticky account.", s.ExistingStickyAttempts)
	writeCounterInt("sub2api_openai_session_continuity_midway_switch_total", "Total mid-session account switches where selected account differed from prior sticky account.", s.MidwaySwitchTotal)
	writeCounterInt("sub2api_openai_session_continuity_failover_switch_total", "Total upstream failover account switches recorded.", s.FailoverSwitchTotal)
	writeGaugeFloat("sub2api_openai_session_continuity_session_midway_switch_rate", "Ratio of midway_switch_total to existing_sticky_attempts.", s.SessionMidwaySwitchRate)

	writeCounterInt("sub2api_openai_session_continuity_cache_cold_start_tokens_on_switch_total", "Cumulative uncached input tokens (input_tokens - cache_read_input_tokens) on switched turns.", s.CacheColdStartTokensOnSwitch)
	writeCounterInt("sub2api_openai_session_continuity_switch_observed_responses_total", "Total completed responses observed on switched turns.", s.SwitchObservedResponses)

	writeCounterInt("sub2api_openai_session_continuity_encrypted_strip_events_total", "Total encrypted reasoning/compaction strip events (proactive + reactive).", s.EncryptedStripEventsTotal)
	writeCounterInt("sub2api_openai_session_continuity_encrypted_strip_items_total", "Total encrypted reasoning/compaction items stripped (proactive + reactive).", s.EncryptedStripItemsTotal)
	writeCounterInt("sub2api_openai_session_continuity_proactive_encrypted_strip_events_total", "Total proactive pre-request encrypted reasoning/compaction strip events.", s.ProactiveEncryptedStripEventsTotal)
	writeCounterInt("sub2api_openai_session_continuity_proactive_encrypted_strip_items_total", "Total encrypted reasoning/compaction items proactively stripped before upstream send.", s.ProactiveEncryptedStripItemsTotal)
	writeCounterInt("sub2api_openai_session_continuity_reactive_encrypted_strip_events_total", "Total reactive encrypted reasoning/compaction strip events triggered after upstream rejection.", s.ReactiveEncryptedStripEventsTotal)
	writeCounterInt("sub2api_openai_session_continuity_reactive_encrypted_strip_items_total", "Total encrypted reasoning/compaction items reactively stripped after upstream rejection.", s.ReactiveEncryptedStripItemsTotal)
	writeGaugeFloat("sub2api_openai_session_continuity_encrypted_content_strip_rate", "Ratio of encrypted_strip_events_total to total_openai_selections.", s.EncryptedContentStripRate)

	fmt.Fprintf(&b, "# HELP sub2api_openai_session_continuity_drain_select_total Total selections targeting draining OpenAI OAuth accounts by kind.\n")
	fmt.Fprintf(&b, "# TYPE sub2api_openai_session_continuity_drain_select_total counter\n")
	fmt.Fprintf(&b, "sub2api_openai_session_continuity_drain_select_total{kind=\"light\"} %d\n", s.DrainSelectLightTotal)
	fmt.Fprintf(&b, "sub2api_openai_session_continuity_drain_select_total{kind=\"sticky\"} %d\n", s.DrainSelectStickyTotal)
	fmt.Fprintf(&b, "sub2api_openai_session_continuity_drain_select_total{kind=\"heavy_fallback\"} %d\n", s.DrainSelectHeavyFallbackTotal)
	writeCounterInt("sub2api_openai_session_continuity_drain_completed_tokens_total", "Cumulative input+output tokens completed on draining accounts.", s.DrainCompletedTokens)

	fmt.Fprintf(&b, "# HELP sub2api_openai_session_continuity_workload_requests_total Total OpenAI selections classified by workload class.\n")
	fmt.Fprintf(&b, "# TYPE sub2api_openai_session_continuity_workload_requests_total counter\n")
	fmt.Fprintf(&b, "sub2api_openai_session_continuity_workload_requests_total{class=\"heavy\"} %d\n", s.HeavyRequestsTotal)
	fmt.Fprintf(&b, "sub2api_openai_session_continuity_workload_requests_total{class=\"light\"} %d\n", s.LightRequestsTotal)

	writeGaugeInt("sub2api_openai_session_continuity_tracked_heavy_accounts", "Current number of accounts holding at least one active heavy session slot.", int64(s.TrackedHeavyAccounts))
	writeGaugeInt("sub2api_openai_session_continuity_active_heavy_sessions", "Current total number of active heavy session slots tracked.", int64(s.ActiveHeavySessions))
	heavyStoreRedisVal := int64(0)
	if s.HeavySessionStoreBackend == openAIHeavySessionStoreBackendRedis {
		heavyStoreRedisVal = 1
	}
	writeGaugeInt("sub2api_openai_session_continuity_heavy_session_store_redis", "Whether active heavy session tracking uses distributed Redis ZSET backing (1=redis, 0=memory).", heavyStoreRedisVal)

	handoffEnabledVal := int64(0)
	if s.HandoffCheckpointEnabled {
		handoffEnabledVal = 1
	}
	writeGaugeInt("sub2api_openai_session_continuity_handoff_checkpoint_enabled", "Whether opt-in proactive handoff checkpoint generation and injection is enabled (1=enabled, 0=disabled).", handoffEnabledVal)
	writeGaugeFloat("sub2api_openai_session_continuity_handoff_warn_5h_threshold", "Configured 5h utilization warning ratio (0, 0.95) that triggers proactive handoff checkpoint generation.", s.HandoffWarn5hThreshold)
	writeCounterInt("sub2api_openai_session_continuity_handoff_checkpoint_generated_total", "Total proactive handoff checkpoint summaries generated and cached.", s.HandoffCheckpointGeneratedTotal)
	writeCounterInt("sub2api_openai_session_continuity_handoff_checkpoint_injected_total", "Total turns where a cached handoff checkpoint summary was injected in place of a stripped foreign compaction item.", s.HandoffCheckpointInjectedTotal)
	writeCounterInt("sub2api_openai_session_continuity_handoff_checkpoint_failed_total", "Total proactive handoff checkpoint background generation attempts that failed or aborted fail-closed.", s.HandoffCheckpointFailedTotal)

	return b.String()
}

type openAISessionContinuityCoordinator struct {
	tracker *openAIActiveHeavySessionTracker

	totalOpenAISelections              atomic.Int64
	existingStickyAttempts             atomic.Int64
	midwaySwitchTotal                  atomic.Int64
	failoverSwitchTotal                atomic.Int64
	cacheColdStartTokensOnSwitch       atomic.Int64
	switchObservedResponses            atomic.Int64
	proactiveEncryptedStripEventsTotal atomic.Int64
	proactiveEncryptedStripItemsTotal  atomic.Int64
	reactiveEncryptedStripEventsTotal  atomic.Int64
	reactiveEncryptedStripItemsTotal   atomic.Int64
	drainSelectLightTotal              atomic.Int64
	drainSelectStickyTotal             atomic.Int64
	drainSelectHeavyFallback           atomic.Int64
	drainCompletedTokens               atomic.Int64
	heavyRequestsTotal                 atomic.Int64
	lightRequestsTotal                 atomic.Int64
	handoffCheckpointGeneratedTotal    atomic.Int64
	handoffCheckpointInjectedTotal     atomic.Int64
	handoffCheckpointFailedTotal       atomic.Int64
}

func newOpenAISessionContinuityCoordinator() *openAISessionContinuityCoordinator {
	return &openAISessionContinuityCoordinator{
		tracker: newOpenAIActiveHeavySessionTracker(
			defaultOpenAIHeavyTrackerMaxAccounts,
			defaultOpenAIHeavyTrackerMaxSessionsPerAccount,
		),
	}
}

func heavySessionTTLFromConfig(cfg config.GatewayOpenAISessionContinuityConfig) time.Duration {
	if cfg.HeavySessionTTLSeconds > 0 {
		return time.Duration(cfg.HeavySessionTTLSeconds) * time.Second
	}
	return time.Duration(defaultOpenAIHeavySessionTTLSeconds) * time.Second
}

func (c *openAISessionContinuityCoordinator) touchHeavySession(
	accountID int64,
	sessionHash string,
	cfg config.GatewayOpenAISessionContinuityConfig,
	now time.Time,
) {
	if c == nil || c.tracker == nil || accountID <= 0 || strings.TrimSpace(sessionHash) == "" {
		return
	}
	c.tracker.touchWithPrevAccountAndSync(accountID, 0, sessionHash, heavySessionTTLFromConfig(cfg), now, cfg.Enabled)
}

func (c *openAISessionContinuityCoordinator) recordFailoverSwitch() {
	if c == nil {
		return
	}
	c.failoverSwitchTotal.Add(1)
}

func (c *openAISessionContinuityCoordinator) recordSwitchColdStartTokens(uncachedInputTokens int64) {
	if c == nil {
		return
	}
	if uncachedInputTokens < 0 {
		uncachedInputTokens = 0
	}
	c.cacheColdStartTokensOnSwitch.Add(uncachedInputTokens)
	c.switchObservedResponses.Add(1)
}

func (c *openAISessionContinuityCoordinator) recordProactiveEncryptedStrip(itemsStripped int) {
	if c == nil || itemsStripped <= 0 {
		return
	}
	c.proactiveEncryptedStripEventsTotal.Add(1)
	c.proactiveEncryptedStripItemsTotal.Add(int64(itemsStripped))
}

func (c *openAISessionContinuityCoordinator) recordEncryptedStrip(itemsStripped int) {
	if c == nil || itemsStripped <= 0 {
		return
	}
	c.reactiveEncryptedStripEventsTotal.Add(1)
	c.reactiveEncryptedStripItemsTotal.Add(int64(itemsStripped))
}

func (c *openAISessionContinuityCoordinator) recordDrainTokens(totalTokens int64) {
	if c == nil || totalTokens <= 0 {
		return
	}
	c.drainCompletedTokens.Add(totalTokens)
}

func (c *openAISessionContinuityCoordinator) recordHandoffCheckpointGenerated() {
	if c == nil {
		return
	}
	c.handoffCheckpointGeneratedTotal.Add(1)
}

func (c *openAISessionContinuityCoordinator) recordHandoffCheckpointInjected() {
	if c == nil {
		return
	}
	c.handoffCheckpointInjectedTotal.Add(1)
}

func (c *openAISessionContinuityCoordinator) recordHandoffCheckpointFailed() {
	if c == nil {
		return
	}
	c.handoffCheckpointFailedTotal.Add(1)
}

func (c *openAISessionContinuityCoordinator) updateTrackerForSelection(
	prevStickyAccountID int64,
	selectedAccount *Account,
	midwaySwitch bool,
	workload OpenAIWorkloadProfile,
	sessionHash string,
	cfg config.GatewayOpenAISessionContinuityConfig,
	now time.Time,
) {
	if c == nil || c.tracker == nil || selectedAccount == nil || !selectedAccount.IsOpenAI() {
		return
	}
	trimmedSession := strings.TrimSpace(sessionHash)
	if trimmedSession == "" {
		return
	}
	if workload.Class == OpenAIWorkloadHeavy {
		prevAccID := int64(0)
		if midwaySwitch && prevStickyAccountID > 0 && prevStickyAccountID != selectedAccount.ID {
			prevAccID = prevStickyAccountID
		}
		c.tracker.touchWithPrevAccountAndSync(selectedAccount.ID, prevAccID, trimmedSession, heavySessionTTLFromConfig(cfg), now, cfg.Enabled)
		return
	}
	if midwaySwitch && prevStickyAccountID > 0 && prevStickyAccountID != selectedAccount.ID {
		c.tracker.deleteWithSync(prevStickyAccountID, trimmedSession, cfg.Enabled)
	}
	c.tracker.releaseOtherAccountWithSync(selectedAccount.ID, trimmedSession, cfg.Enabled)
}

func (c *openAISessionContinuityCoordinator) recordSelectionCounters(
	prevStickyAccountID int64,
	selectedAccountID int64,
	stickyHit bool,
	draining bool,
	workloadClass OpenAIWorkloadClass,
) (midwaySwitch bool) {
	if c == nil || selectedAccountID <= 0 || workloadClass == OpenAIWorkloadUnknown {
		return false
	}

	c.totalOpenAISelections.Add(1)
	switch workloadClass {
	case OpenAIWorkloadHeavy:
		c.heavyRequestsTotal.Add(1)
	case OpenAIWorkloadLight:
		c.lightRequestsTotal.Add(1)
	}

	if prevStickyAccountID > 0 {
		c.existingStickyAttempts.Add(1)
		if selectedAccountID != prevStickyAccountID {
			midwaySwitch = true
			c.midwaySwitchTotal.Add(1)
		}
	}

	if draining {
		if stickyHit {
			c.drainSelectStickyTotal.Add(1)
		} else if workloadClass == OpenAIWorkloadLight {
			c.drainSelectLightTotal.Add(1)
		} else if workloadClass == OpenAIWorkloadHeavy {
			c.drainSelectHeavyFallback.Add(1)
		}
	}

	return midwaySwitch
}

func (c *openAISessionContinuityCoordinator) recordSelection(
	ctx context.Context,
	prevStickyAccountID int64,
	selectedAccount *Account,
	stickyHit bool,
	workload OpenAIWorkloadProfile,
	sessionHash string,
	cfg config.GatewayOpenAISessionContinuityConfig,
	now time.Time,
) (midwaySwitch bool, draining bool) {
	if c == nil || selectedAccount == nil || !selectedAccount.IsOpenAI() || workload.Class == OpenAIWorkloadUnknown {
		return false, false
	}

	draining, _, _ = openAIQuotaDrainStatusWith7d(ctx, selectedAccount, cfg.SoftDrain5hThreshold, cfg.SoftDrain7dThreshold, now)
	midwaySwitch = c.recordSelectionCounters(prevStickyAccountID, selectedAccount.ID, stickyHit, draining, workload.Class)
	c.updateTrackerForSelection(prevStickyAccountID, selectedAccount, midwaySwitch, workload, sessionHash, cfg, now)

	return midwaySwitch, draining
}

func (c *openAISessionContinuityCoordinator) snapshot(
	cfg config.GatewayOpenAISessionContinuityConfig,
	now time.Time,
) OpenAISessionContinuityMetricsSnapshot {
	snap := OpenAISessionContinuityMetricsSnapshot{
		Enabled:                  cfg.Enabled,
		SoftDrain5hThreshold:     cfg.SoftDrain5hThreshold,
		SoftDrain7dThreshold:     cfg.SoftDrain7dThreshold,
		MaxActiveHeavySessions:   cfg.MaxActiveHeavySessions,
		HeavySessionTTLSeconds:   cfg.HeavySessionTTLSeconds,
		HeavyInputBytesThreshold: cfg.HeavyInputBytesThreshold,
		HeavyToolsThreshold:      cfg.HeavyToolsThreshold,
		HeavySessionStoreBackend: openAIHeavySessionStoreBackendMemory,
		HandoffCheckpointEnabled: cfg.HandoffCheckpointEnabled,
		HandoffWarn5hThreshold:   openAIHandoffWarn5hThreshold(cfg),
	}
	if c == nil {
		return snap
	}

	// Read numerators before denominators so concurrent increments never produce
	// a transient midway switch ratio > 1.0 or inconsistent strip breakdown.
	midwaySwitches := c.midwaySwitchTotal.Load()
	existingSticky := c.existingStickyAttempts.Load()
	proactiveStripEvents := c.proactiveEncryptedStripEventsTotal.Load()
	proactiveStripItems := c.proactiveEncryptedStripItemsTotal.Load()
	reactiveStripEvents := c.reactiveEncryptedStripEventsTotal.Load()
	reactiveStripItems := c.reactiveEncryptedStripItemsTotal.Load()
	stripEvents := proactiveStripEvents + reactiveStripEvents
	stripItems := proactiveStripItems + reactiveStripItems
	totalSelections := c.totalOpenAISelections.Load()

	snap.TotalOpenAISelections = totalSelections
	snap.ExistingStickyAttempts = existingSticky
	snap.MidwaySwitchTotal = midwaySwitches
	snap.FailoverSwitchTotal = c.failoverSwitchTotal.Load()
	if existingSticky > 0 {
		rate := float64(midwaySwitches) / float64(existingSticky)
		if rate > 1.0 {
			rate = 1.0
		}
		snap.SessionMidwaySwitchRate = rate
	}

	snap.CacheColdStartTokensOnSwitch = c.cacheColdStartTokensOnSwitch.Load()
	snap.SwitchObservedResponses = c.switchObservedResponses.Load()

	snap.ProactiveEncryptedStripEventsTotal = proactiveStripEvents
	snap.ProactiveEncryptedStripItemsTotal = proactiveStripItems
	snap.ReactiveEncryptedStripEventsTotal = reactiveStripEvents
	snap.ReactiveEncryptedStripItemsTotal = reactiveStripItems
	snap.EncryptedStripEventsTotal = stripEvents
	snap.EncryptedStripItemsTotal = stripItems
	if totalSelections > 0 {
		snap.EncryptedContentStripRate = float64(stripEvents) / float64(totalSelections)
	}

	snap.DrainSelectLightTotal = c.drainSelectLightTotal.Load()
	snap.DrainSelectStickyTotal = c.drainSelectStickyTotal.Load()
	snap.DrainSelectHeavyFallbackTotal = c.drainSelectHeavyFallback.Load()
	snap.DrainCompletedTokens = c.drainCompletedTokens.Load()

	snap.HeavyRequestsTotal = c.heavyRequestsTotal.Load()
	snap.LightRequestsTotal = c.lightRequestsTotal.Load()
	snap.TrackedHeavyAccounts, snap.ActiveHeavySessions = c.tracker.SnapshotActiveCounts(now)
	if c.tracker != nil && c.tracker.hasDistributedStore() {
		snap.HeavySessionStoreBackend = openAIHeavySessionStoreBackendRedis
	}
	snap.HandoffCheckpointGeneratedTotal = c.handoffCheckpointGeneratedTotal.Load()
	snap.HandoffCheckpointInjectedTotal = c.handoffCheckpointInjectedTotal.Load()
	snap.HandoffCheckpointFailedTotal = c.handoffCheckpointFailedTotal.Load()

	return snap
}

func (s *OpenAIGatewayService) continuityCoordinator() *openAISessionContinuityCoordinator {
	if s == nil {
		return nil
	}
	s.openaiContinuityOnce.Do(func() {
		if s.openaiContinuity == nil {
			s.openaiContinuity = newOpenAISessionContinuityCoordinator()
		}
	})
	if s.cache != nil {
		if store, ok := s.cache.(GatewayActiveHeavySessionStore); ok && store != nil {
			s.openaiContinuity.tracker.attachDistributedStore(store)
		}
	}
	return s.openaiContinuity
}

func (s *OpenAIGatewayService) waitHeavySessionPersistForTest() {
	if s == nil {
		return
	}
	if coord := s.continuityCoordinator(); coord != nil && coord.tracker != nil {
		coord.tracker.waitHeavySessionPersistForTest()
	}
}

func (s *OpenAIGatewayService) openAISessionContinuityConfig() config.GatewayOpenAISessionContinuityConfig {
	if s == nil || s.cfg == nil {
		return DefaultOpenAISessionContinuityConfig()
	}
	cfg := s.cfg.Gateway.OpenAISessionContinuity
	if cfg == (config.GatewayOpenAISessionContinuityConfig{}) {
		return DefaultOpenAISessionContinuityConfig()
	}
	if cfg.HandoffWarn5hThreshold == 0 {
		cfg.HandoffWarn5hThreshold = defaultOpenAIHandoffWarn5hThreshold
	}
	if cfg.HandoffSummaryMaxTokens == 0 {
		cfg.HandoffSummaryMaxTokens = defaultOpenAIHandoffSummaryMaxTokens
	}
	if cfg.HandoffCacheTTLSeconds == 0 {
		cfg.HandoffCacheTTLSeconds = defaultOpenAIHandoffCacheTTLSeconds
	}
	if cfg.OAuthHeavyColdStartFallbackMaxWaiting == 0 {
		cfg.OAuthHeavyColdStartFallbackMaxWaiting = defaultOpenAIOAuthHeavyColdStartFallbackMaxWaiting
	}
	return cfg
}

// ClassifyOpenAIWorkload classifies an incoming OpenAI request using the gateway's
// configured workload thresholds.
func (s *OpenAIGatewayService) ClassifyOpenAIWorkload(
	body []byte,
	previousResponseID string,
	requireCompact bool,
) OpenAIWorkloadProfile {
	return ClassifyOpenAIWorkload(body, s.openAISessionContinuityConfig(), previousResponseID, requireCompact)
}

// SnapshotOpenAISessionContinuityMetrics returns a thread-safe snapshot of all
// session-continuity scheduler configuration and runtime metrics.
func (s *OpenAIGatewayService) SnapshotOpenAISessionContinuityMetrics() OpenAISessionContinuityMetricsSnapshot {
	cfg := s.openAISessionContinuityConfig()
	if s == nil {
		return (&openAISessionContinuityCoordinator{}).snapshot(cfg, time.Now())
	}
	return s.continuityCoordinator().snapshot(cfg, time.Now())
}

// RecordOpenAISwitchColdStartTokens records uncached input tokens incurred on a
// switched OpenAI turn (input_tokens - cache_read_input_tokens, clamped >= 0).
func (s *OpenAIGatewayService) RecordOpenAISwitchColdStartTokens(uncachedInputTokens int64) {
	if s == nil {
		return
	}
	s.continuityCoordinator().recordSwitchColdStartTokens(uncachedInputTokens)
}

// RecordOpenAIProactiveEncryptedContentStrip records a proactive pre-request
// encrypted reasoning/compaction strip event and the number of stripped items.
func (s *OpenAIGatewayService) RecordOpenAIProactiveEncryptedContentStrip(itemsStripped int) {
	if s == nil {
		return
	}
	s.continuityCoordinator().recordProactiveEncryptedStrip(itemsStripped)
}

// RecordOpenAIEncryptedContentStrip records a reactive encrypted
// reasoning/compaction strip event and the number of stripped items.
func (s *OpenAIGatewayService) RecordOpenAIEncryptedContentStrip(itemsStripped int) {
	if s == nil {
		return
	}
	s.continuityCoordinator().recordEncryptedStrip(itemsStripped)
}

// RecordOpenAIDrainTokens records completed input+output tokens served by a
// draining OpenAI OAuth account.
func (s *OpenAIGatewayService) RecordOpenAIDrainTokens(totalTokens int64) {
	if s == nil {
		return
	}
	s.continuityCoordinator().recordDrainTokens(totalTokens)
}

// RecordOpenAIHandoffCheckpointGenerated records one generated and cached
// proactive handoff checkpoint summary.
func (s *OpenAIGatewayService) RecordOpenAIHandoffCheckpointGenerated() {
	if s == nil {
		return
	}
	s.continuityCoordinator().recordHandoffCheckpointGenerated()
}

// RecordOpenAIHandoffCheckpointInjected records one turn where a cached
// handoff checkpoint summary was injected during cross-account pre-strip.
func (s *OpenAIGatewayService) RecordOpenAIHandoffCheckpointInjected() {
	if s == nil {
		return
	}
	s.continuityCoordinator().recordHandoffCheckpointInjected()
}

// RecordOpenAIHandoffCheckpointFailed records one failed or fail-closed
// proactive handoff checkpoint generation attempt.
func (s *OpenAIGatewayService) RecordOpenAIHandoffCheckpointFailed() {
	if s == nil {
		return
	}
	s.continuityCoordinator().recordHandoffCheckpointFailed()
}

// TouchOpenAIActiveHeavySession records or refreshes an active heavy session
// slot for (accountID, sessionHash), releasing any prior account holding sessionHash.
func (s *OpenAIGatewayService) TouchOpenAIActiveHeavySession(accountID int64, sessionHash string) {
	if s == nil || accountID <= 0 || strings.TrimSpace(sessionHash) == "" {
		return
	}
	s.continuityCoordinator().touchHeavySession(accountID, sessionHash, s.openAISessionContinuityConfig(), time.Now())
}

// RefreshOpenAIActiveHeavySessionIfTracked refreshes an existing heavy session's
// sliding TTL on accountID without promoting a Light-only session to Heavy.
func (s *OpenAIGatewayService) RefreshOpenAIActiveHeavySessionIfTracked(accountID int64, sessionHash string) bool {
	if s == nil || accountID <= 0 || strings.TrimSpace(sessionHash) == "" {
		return false
	}
	coord := s.continuityCoordinator()
	if coord == nil || coord.tracker == nil {
		return false
	}
	cfg := s.openAISessionContinuityConfig()
	return coord.tracker.refreshIfTrackedWithSync(accountID, sessionHash, heavySessionTTLFromConfig(cfg), time.Now(), cfg.Enabled)
}

func (s *OpenAIGatewayService) lookupPreviousResponseOwnerAccountID(ctx context.Context, groupID *int64, previousResponseID string) int64 {
	if s == nil {
		return 0
	}
	responseID := strings.TrimSpace(previousResponseID)
	if responseID == "" {
		return 0
	}
	store := s.getOpenAIWSStateStore()
	if store == nil {
		return 0
	}
	accountID, err := store.GetResponseAccount(ctx, derefGroupID(groupID), responseID)
	if err != nil || accountID <= 0 {
		return 0
	}
	return accountID
}

func (s *OpenAIGatewayService) resolvePreRequestStickyAccountID(
	ctx context.Context,
	groupID *int64,
	previousResponseID string,
	sessionHash string,
) int64 {
	if s == nil {
		return 0
	}
	if prevRespOwnerID := s.lookupPreviousResponseOwnerAccountID(ctx, groupID, previousResponseID); prevRespOwnerID > 0 {
		return prevRespOwnerID
	}
	if strings.TrimSpace(sessionHash) != "" && s.cache != nil {
		if accID, err := s.getStickySessionAccountID(ctx, groupID, sessionHash); err == nil && accID > 0 {
			return accID
		}
	}
	return 0
}

// RecordOpenAISessionContinuityCompletion records the logical request selection
// metrics (once per logical request/turn when OpenAIRequestContinuityState is
// attached to ctx), cold-start tokens on genuine mid-session switches, and drain
// completed tokens.
func (s *OpenAIGatewayService) RecordOpenAISessionContinuityCompletion(
	ctx context.Context,
	account *Account,
	decision OpenAIAccountScheduleDecision,
	result *OpenAIForwardResult,
	recordColdStart bool,
) {
	if s == nil || account == nil || !account.IsOpenAI() || result == nil {
		return
	}
	coord := s.continuityCoordinator()
	state := OpenAIRequestContinuityStateFromContext(ctx)

	var switchedMidConversation bool
	if state != nil {
		initialStickyID, _ := state.InitialStickyAccountID()
		workloadClass := decision.WorkloadClass
		if workloadClass == OpenAIWorkloadUnknown {
			workloadClass = state.LastWorkload().Class
		}
		if workloadClass == OpenAIWorkloadUnknown {
			workloadClass = OpenAIWorkloadFromContext(ctx).Class
		}
		if workloadClass != OpenAIWorkloadUnknown && state.TryClaimLogicalRecord() {
			stickyHit := (decision.StickyPreviousHit || decision.StickySessionHit) &&
				initialStickyID > 0 && account.ID == initialStickyID
			coord.recordSelectionCounters(
				initialStickyID,
				account.ID,
				stickyHit,
				decision.SelectedAccountDraining,
				workloadClass,
			)
			switchedMidConversation = initialStickyID > 0 && account.ID != initialStickyID
		}
	} else {
		switchedMidConversation = decision.MidwaySwitch
	}

	if recordColdStart && switchedMidConversation {
		uncached := int64(result.Usage.InputTokens - result.Usage.CacheReadInputTokens)
		if uncached < 0 {
			uncached = 0
		}
		coord.recordSwitchColdStartTokens(uncached)
	}
	if decision.SelectedAccountDraining {
		coord.recordDrainTokens(int64(result.Usage.InputTokens + result.Usage.OutputTokens))
	}
}

func (s *OpenAIGatewayService) recordOpenAISessionContinuitySelection(
	ctx context.Context,
	prevStickyAccountID int64,
	selectedAccount *Account,
	decision *OpenAIAccountScheduleDecision,
	workload OpenAIWorkloadProfile,
	sessionHash string,
) {
	if s == nil || selectedAccount == nil || !selectedAccount.IsOpenAI() || workload.Class == OpenAIWorkloadUnknown {
		return
	}
	stickyHit := decision != nil && (decision.StickyPreviousHit || decision.StickySessionHit)
	cfg := s.openAISessionContinuityConfig()
	now := time.Now()
	coord := s.continuityCoordinator()

	if state := OpenAIRequestContinuityStateFromContext(ctx); state != nil {
		effectivePrevStickyID := state.CaptureInitialStickyOnce(prevStickyAccountID)
		midwaySwitch := effectivePrevStickyID > 0 && selectedAccount.ID != effectivePrevStickyID
		draining, _, _ := openAIQuotaDrainStatusWith7d(ctx, selectedAccount, cfg.SoftDrain5hThreshold, cfg.SoftDrain7dThreshold, now)
		coord.updateTrackerForSelection(effectivePrevStickyID, selectedAccount, midwaySwitch, workload, sessionHash, cfg, now)
		state.RecordTentativeSelection(selectedAccount.ID, stickyHit, workload, sessionHash)
		if decision != nil {
			decision.MidwaySwitch = midwaySwitch
			if midwaySwitch {
				decision.PreviousStickyAccountID = effectivePrevStickyID
			} else {
				decision.PreviousStickyAccountID = 0
			}
			decision.SelectedAccountDraining = draining
			decision.WorkloadClass = workload.Class
		}
		return
	}

	midwaySwitch, draining := coord.recordSelection(
		ctx, prevStickyAccountID, selectedAccount, stickyHit, workload, sessionHash, cfg, now,
	)
	if decision != nil {
		decision.MidwaySwitch = midwaySwitch
		if midwaySwitch {
			decision.PreviousStickyAccountID = prevStickyAccountID
		} else {
			decision.PreviousStickyAccountID = 0
		}
		decision.SelectedAccountDraining = draining
		decision.WorkloadClass = workload.Class
	}
}

func (s *OpenAIGatewayService) recordLegacySessionContinuitySelection(
	ctx context.Context,
	prevStickyAccountID int64,
	selection *AccountSelectionResult,
	workload OpenAIWorkloadProfile,
	sessionHash string,
) {
	if s == nil || selection == nil || selection.Account == nil || !selection.Account.IsOpenAI() || workload.Class == OpenAIWorkloadUnknown {
		return
	}
	cfg := s.openAISessionContinuityConfig()
	now := time.Now()
	coord := s.continuityCoordinator()

	if state := OpenAIRequestContinuityStateFromContext(ctx); state != nil {
		effectivePrevStickyID := state.CaptureInitialStickyOnce(prevStickyAccountID)
		midwaySwitch := effectivePrevStickyID > 0 && selection.Account.ID != effectivePrevStickyID
		draining, _, _ := openAIQuotaDrainStatusWith7d(ctx, selection.Account, cfg.SoftDrain5hThreshold, cfg.SoftDrain7dThreshold, now)
		coord.updateTrackerForSelection(effectivePrevStickyID, selection.Account, midwaySwitch, workload, sessionHash, cfg, now)
		state.RecordTentativeSelection(selection.Account.ID, selection.stickySessionHit, workload, sessionHash)
		selection.midwaySwitch = midwaySwitch
		if midwaySwitch {
			selection.previousStickyAccountID = effectivePrevStickyID
		} else {
			selection.previousStickyAccountID = 0
		}
		selection.selectedAccountDraining = draining
		selection.workloadClass = workload.Class
		return
	}

	midwaySwitch, draining := coord.recordSelection(
		ctx, prevStickyAccountID, selection.Account, selection.stickySessionHit, workload, sessionHash, cfg, now,
	)
	selection.midwaySwitch = midwaySwitch
	if midwaySwitch {
		selection.previousStickyAccountID = prevStickyAccountID
	} else {
		selection.previousStickyAccountID = 0
	}
	selection.selectedAccountDraining = draining
	selection.workloadClass = workload.Class
}

// resolveOpenAIFallbackWaitCap computes the effective FallbackWait queue cap for
// a candidate account under session-continuity scheduling (P1-4 Defense A).
//
// Semantics of cfg.OAuthHeavyColdStartFallbackMaxWaiting:
//   - >= 1: explicit per-OAuth-account max waiters for single high-risk requests.
//   - 0: normalized to the default cap of 1 (defaultOpenAIOAuthHeavyColdStartFallbackMaxWaiting).
//   - < 0: disables the cap and inherits baseMaxWaiting (fallback_max_waiting) with guarded=false.
//
// When session continuity is disabled, the account is not an OpenAI OAuth-like
// account, or OAuthHeavyColdStartFallbackMaxWaiting < 0, baseMaxWaiting is
// returned unchanged with guarded=false.
//
// Otherwise:
//   - Dual high-risk (Heavy cold-start AND Soft-Drain): returns (0, true) so
//     primary FallbackWait passes skip draining OAuths in favor of Fresh OAuths
//     and API-Key accounts (callers may still permit a single bounded 1-waiter
//     last-resort fallback if the entire pool is draining and empty-queued).
//   - Single high-risk (Heavy cold-start OR Soft-Drain): caps waiting to
//     min(baseMaxWaiting, heavyCap) (default heavyCap=1) with guarded=true.
//   - Fresh OAuth + non-Heavy (or same-account sticky hit): returns
//     (baseMaxWaiting, false).
func resolveOpenAIFallbackWaitCap(
	ctx context.Context,
	cfg config.GatewayOpenAISessionContinuityConfig,
	account *Account,
	workload OpenAIWorkloadProfile,
	stickyAccountID int64,
	baseMaxWaiting int,
	now time.Time,
) (effectiveMaxWaiting int, guarded bool) {
	if !cfg.Enabled || account == nil || !account.IsOpenAIOAuthLike() {
		return baseMaxWaiting, false
	}
	if cfg.OAuthHeavyColdStartFallbackMaxWaiting < 0 {
		return baseMaxWaiting, false
	}
	heavyCap := cfg.OAuthHeavyColdStartFallbackMaxWaiting
	if heavyCap == 0 {
		heavyCap = defaultOpenAIOAuthHeavyColdStartFallbackMaxWaiting
	}

	draining, _, _ := openAIQuotaDrainStatusWith7d(ctx, account, cfg.SoftDrain5hThreshold, cfg.SoftDrain7dThreshold, now)
	isHeavyColdStart := workload.Class == OpenAIWorkloadHeavy && (stickyAccountID <= 0 || stickyAccountID != account.ID)

	if isHeavyColdStart && draining {
		return 0, true
	}
	if isHeavyColdStart || draining {
		effective := heavyCap
		if baseMaxWaiting > 0 && effective > baseMaxWaiting {
			effective = baseMaxWaiting
		}
		return effective, true
	}
	return baseMaxWaiting, false
}

// openAIDrainingFallbackCandidate tracks the single best empty-queue Draining
// OAuth account skipped by Defense A so that if the entire pool contains only
// Draining OAuth accounts (e.g. a small OAuth-only pool or after an API-Key
// 503 failover), the scheduler can still admit at most 1 bounded waiter
// instead of returning spurious 503s.
type openAIDrainingFallbackCandidate struct {
	account            *Account
	effectiveStickyID  int64
	drainUtil          float64
	alreadyDBRechecked bool
}

func pickBetterDrainingFallback(
	current *openAIDrainingFallbackCandidate,
	account *Account,
	effectiveStickyID int64,
	drainUtil float64,
	alreadyDBRechecked bool,
) *openAIDrainingFallbackCandidate {
	if account == nil {
		return current
	}
	if current == nil || drainUtil < current.drainUtil ||
		(drainUtil == current.drainUtil && account.ID < current.account.ID) {
		return &openAIDrainingFallbackCandidate{
			account:            account,
			effectiveStickyID:  effectiveStickyID,
			drainUtil:          drainUtil,
			alreadyDBRechecked: alreadyDBRechecked,
		}
	}
	return current
}

const (
	openAIAPIKey5xxSpilloverMaxAccounts    = 4096
	openAIAPIKey5xxSpilloverWindowTTL      = 60 * time.Second
	openAIAPIKey5xxSpilloverMaxConsecutive = 2
)

type openAIAPIKey5xxSpilloverEntry struct {
	count           int
	lastSpilloverAt time.Time
}

// openAIAPIKey5xxSpilloverTracker tracks consecutive transient-5xx sticky
// spillover attempts per API-Key account within a sliding 60s window (bounded
// to 4096 accounts). Once an API-Key suffers >=2 consecutive 5xx spillovers
// without any intervening 2xx response, Defense B stops preserving sticky
// binding so sessions migrate away from a persistently failing pool-mode
// API-Key instead of looping indefinitely.
type openAIAPIKey5xxSpilloverTracker struct {
	activeCount atomic.Int64
	mu          sync.Mutex
	entries     map[int64]openAIAPIKey5xxSpilloverEntry
}

func newOpenAIAPIKey5xxSpilloverTracker() *openAIAPIKey5xxSpilloverTracker {
	return &openAIAPIKey5xxSpilloverTracker{
		entries: make(map[int64]openAIAPIKey5xxSpilloverEntry, 16),
	}
}

func (t *openAIAPIKey5xxSpilloverTracker) RecordAndAllowPreserve(accountID int64, now time.Time) bool {
	if t == nil || accountID <= 0 {
		return true
	}
	if now.IsZero() {
		now = time.Now()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = make(map[int64]openAIAPIKey5xxSpilloverEntry, 16)
	}
	entry, exists := t.entries[accountID]
	if exists && now.Sub(entry.lastSpilloverAt) >= openAIAPIKey5xxSpilloverWindowTTL {
		exists = false
		delete(t.entries, accountID)
	}
	if !exists && len(t.entries) >= openAIAPIKey5xxSpilloverMaxAccounts {
		for id, e := range t.entries {
			if now.Sub(e.lastSpilloverAt) >= openAIAPIKey5xxSpilloverWindowTTL {
				delete(t.entries, id)
			}
		}
		if len(t.entries) >= openAIAPIKey5xxSpilloverMaxAccounts {
			var oldestID int64
			var oldestAt time.Time
			first := true
			for id, e := range t.entries {
				if first || e.lastSpilloverAt.Before(oldestAt) {
					oldestID = id
					oldestAt = e.lastSpilloverAt
					first = false
				}
			}
			if !first {
				delete(t.entries, oldestID)
			}
		}
	}
	newCount := 1
	if exists {
		newCount = entry.count + 1
	}
	t.entries[accountID] = openAIAPIKey5xxSpilloverEntry{
		count:           newCount,
		lastSpilloverAt: now,
	}
	t.activeCount.Store(int64(len(t.entries)))
	return newCount < openAIAPIKey5xxSpilloverMaxConsecutive
}

func (t *openAIAPIKey5xxSpilloverTracker) Reset(accountID int64) {
	if t == nil || accountID <= 0 || t.activeCount.Load() == 0 {
		return
	}
	t.mu.Lock()
	if _, ok := t.entries[accountID]; ok {
		delete(t.entries, accountID)
		t.activeCount.Store(int64(len(t.entries)))
	}
	t.mu.Unlock()
}

func (s *OpenAIGatewayService) apiKey5xxSpilloverTracker() *openAIAPIKey5xxSpilloverTracker {
	if s == nil {
		return nil
	}
	s.openaiAPIKey5xxSpilloverOnce.Do(func() {
		s.openaiAPIKey5xxSpillover = newOpenAIAPIKey5xxSpilloverTracker()
	})
	return s.openaiAPIKey5xxSpillover
}

// ResetOpenAIAPIKey5xxSpilloverStreak clears an account's consecutive
// transient-5xx spillover count after any successful 2xx upstream response.
func (s *OpenAIGatewayService) ResetOpenAIAPIKey5xxSpilloverStreak(accountID int64) {
	if s == nil || accountID <= 0 {
		return
	}
	s.apiKey5xxSpilloverTracker().Reset(accountID)
}

// OpenAITransient5xxFailoverTracker records account IDs that failed over during
// the current request due to a transient upstream 5xx status (500/502/503/504).
// Safe for concurrent use across goroutines.
type OpenAITransient5xxFailoverTracker struct {
	mu                     sync.RWMutex
	accounts               map[int64]struct{}
	stickySpilloverResults map[int64]bool
}

type openAITransient5xxFailoverTrackerCtxKey struct{}

// WithOpenAITransient5xxFailoverTracker attaches a fresh transient-5xx failover
// tracker to ctx if one is not already present.
func WithOpenAITransient5xxFailoverTracker(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(openAITransient5xxFailoverTrackerCtxKey{}).(*OpenAITransient5xxFailoverTracker); ok {
		return ctx
	}
	return context.WithValue(ctx, openAITransient5xxFailoverTrackerCtxKey{}, &OpenAITransient5xxFailoverTracker{})
}

// NoteOpenAITransient5xxFailoverAccount records accountID as having failed over
// due to a transient upstream 5xx error within ctx. If ctx has no tracker yet,
// a derived context carrying a new tracker is returned.
func NoteOpenAITransient5xxFailoverAccount(ctx context.Context, accountID int64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if accountID <= 0 {
		return ctx
	}
	tracker, ok := ctx.Value(openAITransient5xxFailoverTrackerCtxKey{}).(*OpenAITransient5xxFailoverTracker)
	if !ok || tracker == nil {
		tracker = &OpenAITransient5xxFailoverTracker{}
		ctx = context.WithValue(ctx, openAITransient5xxFailoverTrackerCtxKey{}, tracker)
	}
	tracker.mu.Lock()
	if tracker.accounts == nil {
		tracker.accounts = make(map[int64]struct{}, 2)
	}
	tracker.accounts[accountID] = struct{}{}
	tracker.mu.Unlock()
	return ctx
}

// IsOpenAITransient5xxFailoverAccount reports whether accountID failed over due
// to a transient upstream 5xx error during this request.
func IsOpenAITransient5xxFailoverAccount(ctx context.Context, accountID int64) bool {
	if ctx == nil || accountID <= 0 {
		return false
	}
	tracker, ok := ctx.Value(openAITransient5xxFailoverTrackerCtxKey{}).(*OpenAITransient5xxFailoverTracker)
	if !ok || tracker == nil {
		return false
	}
	tracker.mu.RLock()
	_, exists := tracker.accounts[accountID]
	tracker.mu.RUnlock()
	return exists
}

func openAITransient5xxFailoverTrackerFromContext(ctx context.Context) *OpenAITransient5xxFailoverTracker {
	if ctx == nil {
		return nil
	}
	tracker, _ := ctx.Value(openAITransient5xxFailoverTrackerCtxKey{}).(*OpenAITransient5xxFailoverTracker)
	return tracker
}

func (t *OpenAITransient5xxFailoverTracker) resolveStickySpilloverDecision(accountID int64, evaluate func() bool) bool {
	if t == nil || accountID <= 0 {
		return evaluate()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if decision, ok := t.stickySpilloverResults[accountID]; ok {
		return decision
	}
	decision := evaluate()
	if t.stickySpilloverResults == nil {
		t.stickySpilloverResults = make(map[int64]bool, 2)
	}
	t.stickySpilloverResults[accountID] = decision
	return decision
}

func hasOpenAITransient5xxFailoverAccounts(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	tracker, ok := ctx.Value(openAITransient5xxFailoverTrackerCtxKey{}).(*OpenAITransient5xxFailoverTracker)
	if !ok || tracker == nil {
		return false
	}
	tracker.mu.RLock()
	hasAny := len(tracker.accounts) > 0
	tracker.mu.RUnlock()
	return hasAny
}

// IsOpenAITransient5xxFailoverError reports whether err is (or wraps) a
// non-credential, non-billing UpstreamFailoverError whose HTTP status is
// 500, 502, 503, or 504. Overload 529, auth 401/403, rate-limit 429,
// payment/balance errors, and 4xx errors return false.
func IsOpenAITransient5xxFailoverError(err error) bool {
	if err == nil {
		return false
	}
	var failoverErr *UpstreamFailoverError
	if !errors.As(err, &failoverErr) || failoverErr == nil {
		return false
	}
	if failoverErr.IsCredentialFailure() {
		return false
	}
	if failoverErr.Reason == OpenAIImagesInsufficientBalanceReason ||
		failoverErr.ClientStatusCode == http.StatusPaymentRequired {
		return false
	}
	switch failoverErr.StatusCode {
	case http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// shouldPreserveAPIKeyStickyOn5xxSpillover reports whether spilling over from a
// previously bound healthy OpenAI API-Key account onto an OpenAI OAuth account
// after a transient 5xx failover should keep the durable sticky binding on the
// API-Key account (P1-4 Defense B).
func shouldPreserveAPIKeyStickyOn5xxSpillover(
	ctx context.Context,
	cfg config.GatewayOpenAISessionContinuityConfig,
	stickyAccountID int64,
	excludedIDs map[int64]struct{},
	requestedModel string,
	selectedAccount *Account,
	accountLookup func(ctx context.Context, accountID int64) *Account,
	runtimeBlockedCheck func(account *Account, requestedModel string) bool,
	schedulingThresholdBlockedCheck func(ctx context.Context, account *Account) bool,
	proxyStreamQuarantinedCheck func(ctx context.Context, account *Account) bool,
) bool {
	if !cfg.Enabled || !cfg.PreserveAPIKeyStickyOn5xxSpillover {
		return false
	}
	if stickyAccountID <= 0 || selectedAccount == nil || selectedAccount.ID <= 0 || selectedAccount.ID == stickyAccountID {
		return false
	}
	if excludedIDs == nil {
		return false
	}
	if _, excluded := excludedIDs[stickyAccountID]; !excluded {
		return false
	}
	if !IsOpenAITransient5xxFailoverAccount(ctx, stickyAccountID) {
		return false
	}
	if !selectedAccount.IsOpenAIOAuthLike() {
		return false
	}
	if accountLookup == nil {
		return false
	}
	stickyAcc := accountLookup(ctx, stickyAccountID)
	if stickyAcc == nil || stickyAcc.Platform != PlatformOpenAI || stickyAcc.Type != AccountTypeAPIKey {
		return false
	}
	if !stickyAcc.IsSchedulableForModelWithContext(ctx, requestedModel) {
		return false
	}
	if runtimeBlockedCheck != nil && runtimeBlockedCheck(stickyAcc, requestedModel) {
		return false
	}
	if schedulingThresholdBlockedCheck != nil && schedulingThresholdBlockedCheck(ctx, stickyAcc) {
		return false
	}
	if proxyStreamQuarantinedCheck != nil && proxyStreamQuarantinedCheck(ctx, stickyAcc) {
		return false
	}
	return true
}

func (s *OpenAIGatewayService) lookupOpenAIAccountForStickyPreservation(ctx context.Context, accountID int64) *Account {
	if s == nil || accountID <= 0 {
		return nil
	}
	if s.schedulerSnapshot != nil {
		if acc, err := s.schedulerSnapshot.GetAccount(ctx, accountID); err == nil && acc != nil {
			return acc
		}
		return nil
	}
	if s.accountRepo != nil {
		if acc, err := s.accountRepo.GetByID(ctx, accountID); err == nil && acc != nil {
			return acc
		}
	}
	return nil
}

func (s *OpenAIGatewayService) shouldPreserveAPIKeyStickyOn5xxSpillover(
	ctx context.Context,
	stickyAccountID int64,
	excludedIDs map[int64]struct{},
	requestedModel string,
	selectedAccount *Account,
) bool {
	if s == nil {
		return false
	}
	if !shouldPreserveAPIKeyStickyOn5xxSpillover(
		ctx,
		s.openAISessionContinuityConfig(),
		stickyAccountID,
		excludedIDs,
		requestedModel,
		selectedAccount,
		s.lookupOpenAIAccountForStickyPreservation,
		func(acc *Account, model string) bool {
			return s.isOpenAIAccountRuntimeBlocked(acc) || s.isOpenAIAccountModelRuntimeBlocked(acc, model)
		},
		s.isOpenAIAccountBlockedBySchedulingThreshold,
		s.isOpenAIProxyStreamQuarantined,
	) {
		return false
	}
	reqTracker := openAITransient5xxFailoverTrackerFromContext(ctx)
	return reqTracker.resolveStickySpilloverDecision(stickyAccountID, func() bool {
		return s.apiKey5xxSpilloverTracker().RecordAndAllowPreserve(stickyAccountID, time.Now())
	})
}
