package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// openAICodexTurnStateHeader 是 Codex 的回合状态头。上游在响应头中铸造该
// 不透明 blob，客户端在同一回合的后续请求中原样回带（codex-rs 侧从
// /responses SSE、/responses/compact JSON 与 WS 握手三种响应中捕获，见
// codex-api/src/sse/responses.rs 与 endpoint/compact.rs）。
const openAICodexTurnStateHeader = "x-codex-turn-state"

const (
	openAICodexTurnStateOriginTTL             = openaiStickySessionTTL
	openAICodexTurnStateOriginWriteTimeout    = 2 * time.Second
	openAICodexTurnStateOriginReadTimeout     = 500 * time.Millisecond
	openAICodexTurnStateOriginMaxAsyncPersist = 32
)

// OpenAICodexTurnStateOriginCache 是 GatewayCache 的可选 Redis 子接口，
// 用于多副本共享 Codex x-codex-turn-state 不可变内容键 (seed, sha256(turnState))
// 到铸造账号 ID 的映射。不修改 GatewayCache 主接口，保持所有既有测试 mock 向后兼容。
type OpenAICodexTurnStateOriginCache interface {
	BindCodexTurnStateOrigin(ctx context.Context, originKey string, accountID int64, ttl time.Duration) error
	GetCodexTurnStateOrigin(ctx context.Context, originKey string) (int64, error)
	DeleteCodexTurnStateOrigin(ctx context.Context, originKey string) error
}

// turn-state blob 是上游在"出站身份"（含 #5553 指纹收敛改写后的
// installation/session/thread 标识）下铸造的，同账号回放自洽；跨账号回放
// （failover 换号后客户端仍回带旧账号的 blob）是代理链独有、真实 Codex
// 永远不会产生的矛盾信号。溯源表按不可变内容键 (seed, sha256(turnState))
// 记录每个 blob 对应的唯一铸造账号，出站守卫据此剥离已知异账号的回带值。
type openAICodexTurnStateOrigin struct {
	accountID int64
	expiresAt time.Time
}

const openAICodexTurnStateBodyFallbackKey = "openai_codex_turn_state_body_fallback"

func (s *OpenAIGatewayService) openAICodexTurnStateOriginTTL() time.Duration {
	if s != nil {
		if ttl := s.openAIWSSessionStickyTTL(); ttl > 0 {
			return ttl
		}
	}
	return openAICodexTurnStateOriginTTL
}

func (s *OpenAIGatewayService) codexTurnStateOriginPersistSem() chan struct{} {
	s.openaiCodexTurnStatePersistSemOnce.Do(func() {
		if s.openaiCodexTurnStatePersistSem == nil {
			s.openaiCodexTurnStatePersistSem = make(chan struct{}, openAICodexTurnStateOriginMaxAsyncPersist)
		}
	})
	return s.openaiCodexTurnStatePersistSem
}

// waitCodexTurnStatePersistForTest 等待已派发的异步 Redis turn_state 归属持久化全部完成，
// 仅用于单测确定性校验。
func (s *OpenAIGatewayService) waitCodexTurnStatePersistForTest() {
	if s == nil {
		return
	}
	s.openaiCodexTurnStatePersistWG.Wait()
}

// extractOpenAICodexTurnStatePromptCacheKey 从客户端原始请求体提取合法字符串型 prompt_cache_key。
func extractOpenAICodexTurnStatePromptCacheKey(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	res := gjson.GetBytes(body, "prompt_cache_key")
	if res.Type != gjson.String {
		return ""
	}
	return strings.TrimSpace(res.String())
}

// rememberOpenAICodexTurnStateBodyFallback 记录客户端原始请求体中的 prompt_cache_key，
// 作为未携带 session-id/session_id 请求头时的 turn-state 溯源兜底键。
// 必须在按账号指纹收敛/namespace 改写 body 之前调用，确保跨账号 failover 以及
// relay / stage / guard 全链路使用一致的客户端原始键口径。
func rememberOpenAICodexTurnStateBodyFallback(c *gin.Context, body []byte) {
	if c == nil {
		return
	}
	c.Set(openAICodexTurnStateBodyFallbackKey, extractOpenAICodexTurnStatePromptCacheKey(body))
}

func rememberOpenAICodexTurnStateBodyFallbackIfUnset(c *gin.Context, body []byte) {
	if c == nil {
		return
	}
	if _, exists := c.Get(openAICodexTurnStateBodyFallbackKey); exists {
		return
	}
	rememberOpenAICodexTurnStateBodyFallback(c, body)
}

func rememberOpenAICodexTurnStateBodyFallbackValueIfUnset(c *gin.Context, promptCacheKey string) {
	if c == nil {
		return
	}
	if _, exists := c.Get(openAICodexTurnStateBodyFallbackKey); exists {
		return
	}
	c.Set(openAICodexTurnStateBodyFallbackKey, strings.TrimSpace(promptCacheKey))
}

// openAICodexTurnStateSeed 返回溯源表键：API Key + 客户端原始会话标识。
// 客户端会话标识优先取自请求头（与指纹收敛的 thread 派生同源，见
// extractClientSessionID）；请求头为空时兜底使用已记录的原始请求体
// prompt_cache_key，确保同一下游会话的记录/守卫两侧使用同一键。
// 无会话标识时返回空串，表示不做跟踪（保持透传现状）。
func openAICodexTurnStateSeed(c *gin.Context) string {
	return openAICodexTurnStateSeedWithBody(c, nil)
}

// openAICodexTurnStateSeedWithBody 与 openAICodexTurnStateSeed 一致；当请求头为空且
// gin context 尚未记录原始请求体兜底键时，可回退读取传入 body 的 prompt_cache_key。
func openAICodexTurnStateSeedWithBody(c *gin.Context, body []byte) string {
	if c == nil || c.Request == nil {
		return ""
	}
	sessionID := extractClientSessionID(c.Request.Header)
	if sessionID == "" {
		if raw, exists := c.Get(openAICodexTurnStateBodyFallbackKey); exists {
			if fallback, ok := raw.(string); ok {
				sessionID = strings.TrimSpace(fallback)
			}
		} else if len(body) > 0 {
			sessionID = extractOpenAICodexTurnStatePromptCacheKey(body)
		}
	}
	if sessionID == "" {
		return ""
	}
	return strconv.FormatInt(getAPIKeyIDFromContext(c), 10) + "\x00" + sessionID
}

// openAICodexTurnStateSeedWithFallback 与 openAICodexTurnStateSeed 一致；当请求头为空且
// gin context 尚未记录原始请求体兜底键时，可回退使用调用方传入的 fallbackSessionID。
func openAICodexTurnStateSeedWithFallback(c *gin.Context, fallbackSessionID string) string {
	if c == nil || c.Request == nil {
		return ""
	}
	sessionID := extractClientSessionID(c.Request.Header)
	if sessionID == "" {
		if raw, exists := c.Get(openAICodexTurnStateBodyFallbackKey); exists {
			if fallback, ok := raw.(string); ok {
				sessionID = strings.TrimSpace(fallback)
			}
		} else {
			sessionID = strings.TrimSpace(fallbackSessionID)
		}
	}
	if sessionID == "" {
		return ""
	}
	return strconv.FormatInt(getAPIKeyIDFromContext(c), 10) + "\x00" + sessionID
}

// openAICodexTurnStateOriginKey 构造不可变内容键：(seed, sha256(turnState))。
// 每个上游铸造的 turn_state blob 终身只归属铸造它的单一账号，不同账号铸造的
// blob 拥有天然正交的键，互不覆写，也不存在多副本热 L1 陈旧错判或并发写乱序回滚。
func openAICodexTurnStateOriginKey(seed, turnState string) string {
	trimmedState := strings.TrimSpace(turnState)
	if strings.TrimSpace(seed) == "" || trimmedState == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmedState))
	return seed + "\x00" + hex.EncodeToString(sum[:])
}

// relayOpenAICodexTurnState 将上游响应中的 turn-state 显式写入下游响应头，
// 并记录铸造账号。必须在响应头提交点调用（WriteHeader 之前、且确认本次
// 上游响应就是将要写回客户端的响应之后）。上游无该头时主动清除 writer 上
// 可能残留的上一 failover attempt 的值——否则换号后旧账号的 blob 会粘到
// 新账号的响应上，这正是本文件要防止的跨账号矛盾。
func (s *OpenAIGatewayService) relayOpenAICodexTurnState(c *gin.Context, account *Account, upstream http.Header) {
	if c == nil || c.Writer == nil {
		return
	}
	canonical := http.CanonicalHeaderKey(openAICodexTurnStateHeader)
	state := extractOpenAICodexTurnState(upstream)
	if state == "" {
		c.Writer.Header().Del(canonical)
		return
	}
	c.Writer.Header().Set(canonical, state)
	s.noteOpenAICodexTurnStateProvenance(c, account, state)
}

// stageOpenAICodexTurnState 将上游 turn-state 暂存到延迟提交的响应头集合
// （首输出守卫路径先缓存头、见到首个输出事件才提交）。此处**不**记录铸造
// 账号：该 attempt 仍可能在首输出超时后 failover，暂存头会被整体丢弃，
// 客户端从未收到该 blob。溯源必须在真正提交时记录，见
// noteStagedOpenAICodexTurnStateCommitted。
func stageOpenAICodexTurnState(dst *http.Header, upstream http.Header) {
	if dst == nil {
		return
	}
	canonical := http.CanonicalHeaderKey(openAICodexTurnStateHeader)
	state := extractOpenAICodexTurnState(upstream)
	if state == "" {
		if *dst != nil {
			dst.Del(canonical)
		}
		return
	}
	if *dst == nil {
		*dst = http.Header{}
	}
	dst.Set(canonical, state)
}

// noteStagedOpenAICodexTurnStateCommitted 在暂存响应头真正写入下游时记录
// 铸造账号——只有此刻客户端才确定收到了该 blob，溯源表才与客户端持有的
// 值一致（否则被 failover 丢弃的 attempt 会污染溯源，导致后续误剥离）。
func (s *OpenAIGatewayService) noteStagedOpenAICodexTurnStateCommitted(c *gin.Context, account *Account, staged http.Header) {
	state := extractOpenAICodexTurnState(staged)
	if state == "" {
		return
	}
	s.noteOpenAICodexTurnStateProvenance(c, account, state)
}

func extractOpenAICodexTurnState(upstream http.Header) string {
	if upstream == nil {
		return ""
	}
	return strings.TrimSpace(upstream.Get(openAICodexTurnStateHeader))
}

// noteOpenAICodexTurnStateProvenance 按不可变内容键 (seed, sha256(turnState))
// 记录该 blob 的铸造账号。
// 同步写入进程内 L1；若 GatewayCache 实现 OpenAICodexTurnStateOriginCache，
// 通过有界非阻塞异步信号量（32 槽位 + 独立 2s 超时）落盘 Redis，实现多副本互通。
func (s *OpenAIGatewayService) noteOpenAICodexTurnStateProvenance(c *gin.Context, account *Account, turnState string) {
	if s == nil || account == nil || account.ID <= 0 {
		return
	}
	originKey := openAICodexTurnStateOriginKey(openAICodexTurnStateSeed(c), turnState)
	if originKey == "" {
		return
	}
	ttl := s.openAICodexTurnStateOriginTTL()
	s.openaiCodexTurnStateOrigins.Store(originKey, openAICodexTurnStateOrigin{
		accountID: account.ID,
		expiresAt: time.Now().Add(ttl),
	})
	s.sweepOpenAICodexTurnStateOrigins()

	originCache, ok := s.cache.(OpenAICodexTurnStateOriginCache)
	if !ok || originCache == nil {
		return
	}
	sem := s.codexTurnStateOriginPersistSem()
	select {
	case sem <- struct{}{}:
		s.openaiCodexTurnStatePersistWG.Add(1)
		go func(keyCopy string, ownerID int64, writeTTL time.Duration) {
			defer func() {
				<-sem
				s.openaiCodexTurnStatePersistWG.Done()
			}()
			writeCtx, cancel := context.WithTimeout(context.Background(), openAICodexTurnStateOriginWriteTimeout)
			defer cancel()
			_ = originCache.BindCodexTurnStateOrigin(writeCtx, keyCopy, ownerID, writeTTL)
		}(originKey, account.ID, ttl)
	default:
		// 异步写槽位满载时优雅降级为仅 L1，不阻塞响应转发、不泄漏 goroutine。
	}
}

// guardOpenAICodexTurnStateEcho 出站守卫：客户端回带的 turn-state 若已知由
// 其他账号铸造则剥离，同账号或无溯源记录时保持原样。只剥离、不注入——
// /responses 路径的客户端是真实 Codex，会按自身回合语义自行回带；服务端
// 注入是 Claude 兼容桥（无法回带的客户端）的专属行为。
func (s *OpenAIGatewayService) guardOpenAICodexTurnStateEcho(c *gin.Context, account *Account, h http.Header) {
	s.guardOpenAICodexTurnStateEchoWithBody(c, account, h, nil)
}

func (s *OpenAIGatewayService) guardOpenAICodexTurnStateEchoWithBody(c *gin.Context, account *Account, h http.Header, body []byte) {
	if s == nil || h == nil || account == nil {
		return
	}
	turnState := extractOpenAICodexTurnState(h)
	if turnState == "" {
		return
	}
	seed := openAICodexTurnStateSeedWithBody(c, body)
	s.guardOpenAICodexTurnStateEchoForKey(c, account, h, openAICodexTurnStateOriginKey(seed, turnState))
}

func (s *OpenAIGatewayService) guardOpenAICodexTurnStateEchoWithFallback(c *gin.Context, account *Account, h http.Header, fallbackSessionID string) {
	if s == nil || h == nil || account == nil {
		return
	}
	turnState := extractOpenAICodexTurnState(h)
	if turnState == "" {
		return
	}
	seed := openAICodexTurnStateSeedWithFallback(c, fallbackSessionID)
	s.guardOpenAICodexTurnStateEchoForKey(c, account, h, openAICodexTurnStateOriginKey(seed, turnState))
}

func (s *OpenAIGatewayService) guardOpenAICodexTurnStateEchoForKey(c *gin.Context, account *Account, h http.Header, originKey string) {
	if s == nil || h == nil || account == nil || originKey == "" {
		return
	}
	now := time.Now()
	if raw, ok := s.openaiCodexTurnStateOrigins.Load(originKey); ok {
		origin, valid := raw.(openAICodexTurnStateOrigin)
		if valid && (origin.expiresAt.IsZero() || !now.After(origin.expiresAt)) {
			if origin.accountID > 0 && origin.accountID != account.ID {
				h.Del(openAICodexTurnStateHeader)
			}
			return
		}
		s.openaiCodexTurnStateOrigins.Delete(originKey)
	}

	originCache, ok := s.cache.(OpenAICodexTurnStateOriginCache)
	if !ok || originCache == nil {
		return
	}
	parentCtx := context.Background()
	if c != nil && c.Request != nil && c.Request.Context() != nil {
		parentCtx = c.Request.Context()
	}
	readCtx, cancel := context.WithTimeout(parentCtx, openAICodexTurnStateOriginReadTimeout)
	ownerID, err := originCache.GetCodexTurnStateOrigin(readCtx, originKey)
	cancel()
	if err != nil || ownerID <= 0 {
		// Fail-Open：Redis 故障、超时或未命中时不误删客户端合法 turn-state。
		return
	}
	s.openaiCodexTurnStateOrigins.Store(originKey, openAICodexTurnStateOrigin{
		accountID: ownerID,
		expiresAt: time.Now().Add(s.openAICodexTurnStateOriginTTL()),
	})
	s.sweepOpenAICodexTurnStateOrigins()
	if ownerID != account.ID {
		h.Del(openAICodexTurnStateHeader)
	}
}

// guardOpenAICodexClientTurnState 对来自客户端请求头的 x-codex-turn-state 执行
// 跨账号回带守卫；已知由其他账号铸造时返回空串，避免写入发往当前账号的上游 WS 握手头。
// 同账号由 stateStore.GetSessionTurnState 按 account.ID 隔离读取的本号 state 不经此函数，
// 不会被误删。
func (s *OpenAIGatewayService) guardOpenAICodexClientTurnState(c *gin.Context, account *Account, turnState string, body []byte) string {
	state := strings.TrimSpace(turnState)
	if state == "" {
		return ""
	}
	h := http.Header{}
	h.Set(openAICodexTurnStateHeader, state)
	s.guardOpenAICodexTurnStateEchoWithBody(c, account, h, body)
	return strings.TrimSpace(h.Get(openAICodexTurnStateHeader))
}

// sweepOpenAICodexTurnStateOrigins 机会式清扫过期溯源记录：每 256 次写入
// 全量遍历一轮，防止仅靠读侧惰性删除导致的慢泄漏（会话键无上界）。
func (s *OpenAIGatewayService) sweepOpenAICodexTurnStateOrigins() {
	if s.openaiCodexTurnStateWrites.Add(1)%256 != 0 {
		return
	}
	now := time.Now()
	s.openaiCodexTurnStateOrigins.Range(func(key, value any) bool {
		origin, ok := value.(openAICodexTurnStateOrigin)
		if !ok || (!origin.expiresAt.IsZero() && now.After(origin.expiresAt)) {
			s.openaiCodexTurnStateOrigins.Delete(key)
		}
		return true
	})
}
