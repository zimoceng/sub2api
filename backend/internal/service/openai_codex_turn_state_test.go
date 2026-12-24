package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newTurnStateTestContext(t *testing.T, apiKeyID int64, sessionID string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	if sessionID != "" {
		c.Request.Header.Set("session_id", sessionID)
	}
	if apiKeyID > 0 {
		c.Set("api_key", &APIKey{ID: apiKeyID})
	}
	return c, rec
}

func TestOpenAICodexTurnStateSeed(t *testing.T) {
	c, _ := newTurnStateTestContext(t, 7, "sess-1")
	require.Equal(t, "7\x00sess-1", openAICodexTurnStateSeed(c))

	// 连字符形式优先（Codex CLI 标准头）
	c.Request.Header.Set("session-id", "sess-hyphen")
	require.Equal(t, "7\x00sess-hyphen", openAICodexTurnStateSeed(c))

	// 无会话标识 → 不跟踪
	cNoSession, _ := newTurnStateTestContext(t, 7, "")
	require.Empty(t, openAICodexTurnStateSeed(cNoSession))

	require.Empty(t, openAICodexTurnStateSeed(nil))
}

func TestOpenAICodexTurnStateSeed_PromptCacheKeyFallback(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","prompt_cache_key":"pc-session-123","input":"hi"}`)

	t.Run("header_takes_precedence_over_prompt_cache_key", func(t *testing.T) {
		c, _ := newTurnStateTestContext(t, 7, "hdr-sess-1")
		rememberOpenAICodexTurnStateBodyFallback(c, body)
		require.Equal(t, "7\x00hdr-sess-1", openAICodexTurnStateSeed(c))
		require.Equal(t, "7\x00hdr-sess-1", openAICodexTurnStateSeedWithBody(c, body))
	})

	t.Run("body_fallback_used_when_session_header_absent", func(t *testing.T) {
		c, _ := newTurnStateTestContext(t, 7, "")
		require.Equal(t, "7\x00pc-session-123", openAICodexTurnStateSeedWithBody(c, body))

		rememberOpenAICodexTurnStateBodyFallback(c, body)
		require.Equal(t, "7\x00pc-session-123", openAICodexTurnStateSeed(c))

		// Even if body is subsequently rewritten by per-account fingerprint convergence,
		// remembered client prompt_cache_key stays authoritative across relay/stage/guard.
		rewrittenBody := []byte(`{"model":"gpt-5.4","prompt_cache_key":"acct-b-rewritten-uuid"}`)
		require.Equal(t, "7\x00pc-session-123", openAICodexTurnStateSeedWithBody(c, rewrittenBody))
	})

	t.Run("non_string_prompt_cache_key_ignored", func(t *testing.T) {
		c, _ := newTurnStateTestContext(t, 7, "")
		require.Empty(t, openAICodexTurnStateSeedWithBody(c, []byte(`{"prompt_cache_key":12345}`)))
		require.Empty(t, openAICodexTurnStateSeedWithBody(c, []byte(`{"prompt_cache_key":null}`)))
	})

	t.Run("cross_account_failover_strips_turn_state_without_session_header", func(t *testing.T) {
		svc := &OpenAIGatewayService{}

		// Turn 1 on Account 42 (no session-id header, only prompt_cache_key in body)
		c1, _ := newTurnStateTestContext(t, 9, "")
		rememberOpenAICodexTurnStateBodyFallback(c1, body)
		upstreamA := http.Header{}
		upstreamA.Set("x-codex-turn-state", "blob-account-42")
		svc.relayOpenAICodexTurnState(c1, &Account{ID: 42}, upstreamA)

		// Turn 2 on Account 42 keeps turn_state
		c2Same, _ := newTurnStateTestContext(t, 9, "")
		rememberOpenAICodexTurnStateBodyFallback(c2Same, body)
		hSame := http.Header{"X-Codex-Turn-State": []string{"blob-account-42"}}
		svc.guardOpenAICodexTurnStateEchoWithBody(c2Same, &Account{ID: 42}, hSame, []byte(`{"prompt_cache_key":"acct-42-rewritten"}`))
		require.Equal(t, "blob-account-42", hSame.Get("x-codex-turn-state"))

		// Turn 2 fails over to Account 43: old turn_state MUST be stripped even without session-id header
		c2Failover, _ := newTurnStateTestContext(t, 9, "")
		rememberOpenAICodexTurnStateBodyFallback(c2Failover, body)
		hFailover := http.Header{"X-Codex-Turn-State": []string{"blob-account-42"}}
		svc.guardOpenAICodexTurnStateEchoWithBody(c2Failover, &Account{ID: 43}, hFailover, []byte(`{"prompt_cache_key":"acct-43-rewritten"}`))
		require.Empty(t, hFailover.Get("x-codex-turn-state"))

		// Direct guard call without prior remember() still falls back to body prompt_cache_key
		c2Direct, _ := newTurnStateTestContext(t, 9, "")
		hDirect := http.Header{"X-Codex-Turn-State": []string{"blob-account-42"}}
		svc.guardOpenAICodexTurnStateEchoWithBody(c2Direct, &Account{ID: 43}, hDirect, body)
		require.Empty(t, hDirect.Get("x-codex-turn-state"))

		// Staged commit also uses the same prompt_cache_key fallback seed
		c3, _ := newTurnStateTestContext(t, 9, "")
		rememberOpenAICodexTurnStateBodyFallback(c3, body)
		var staged http.Header
		stageOpenAICodexTurnState(&staged, http.Header{"X-Codex-Turn-State": []string{"blob-account-43"}})
		svc.noteStagedOpenAICodexTurnStateCommitted(c3, &Account{ID: 43}, staged)
		hAfterStage := http.Header{"X-Codex-Turn-State": []string{"blob-account-43"}}
		svc.guardOpenAICodexTurnStateEchoWithBody(c3, &Account{ID: 42}, hAfterStage, body)
		require.Empty(t, hAfterStage.Get("x-codex-turn-state"))
	})
}

func TestRelayOpenAICodexTurnState_SetsHeaderAndRecordsProvenance(t *testing.T) {
	svc := &OpenAIGatewayService{}
	account := &Account{ID: 42}
	c, _ := newTurnStateTestContext(t, 7, "sess-relay")

	upstream := http.Header{}
	upstream.Set("x-codex-turn-state", "blob-A")
	svc.relayOpenAICodexTurnState(c, account, upstream)

	require.Equal(t, "blob-A", c.Writer.Header().Get("X-Codex-Turn-State"))

	raw, ok := svc.openaiCodexTurnStateOrigins.Load(openAICodexTurnStateOriginKey("7\x00sess-relay", "blob-A"))
	require.True(t, ok)
	origin, ok := raw.(openAICodexTurnStateOrigin)
	require.True(t, ok)
	require.Equal(t, int64(42), origin.accountID)
	require.True(t, origin.expiresAt.After(time.Now()))
}

func TestRelayOpenAICodexTurnState_ClearsStaleValueWhenUpstreamAbsent(t *testing.T) {
	svc := &OpenAIGatewayService{}
	c, _ := newTurnStateTestContext(t, 7, "sess-stale")
	// 模拟上一 failover attempt 残留的值
	c.Writer.Header().Set("X-Codex-Turn-State", "blob-old")

	svc.relayOpenAICodexTurnState(c, &Account{ID: 43}, http.Header{})

	require.Empty(t, c.Writer.Header().Get("X-Codex-Turn-State"))
	_, ok := svc.openaiCodexTurnStateOrigins.Load(openAICodexTurnStateOriginKey("7\x00sess-stale", "blob-old"))
	require.False(t, ok)
}

func TestStageOpenAICodexTurnState_StagedHeaders(t *testing.T) {
	svc := &OpenAIGatewayService{}
	c, _ := newTurnStateTestContext(t, 9, "sess-staged")

	// nil 集合 + 上游有值 → 创建集合并写入，但此刻还不记录溯源
	var staged http.Header
	upstream := http.Header{}
	upstream.Set("x-codex-turn-state", "blob-B")
	stageOpenAICodexTurnState(&staged, upstream)
	require.NotNil(t, staged)
	require.Equal(t, "blob-B", staged.Get("X-Codex-Turn-State"))
	originKey := openAICodexTurnStateOriginKey("9\x00sess-staged", "blob-B")
	_, noted := svc.openaiCodexTurnStateOrigins.Load(originKey)
	require.False(t, noted, "暂存阶段不得记录溯源：该 attempt 仍可能 failover 丢弃")

	// 真正提交时才记录
	svc.noteStagedOpenAICodexTurnStateCommitted(c, &Account{ID: 44}, staged)
	raw, ok := svc.openaiCodexTurnStateOrigins.Load(originKey)
	require.True(t, ok)
	origin, ok := raw.(openAICodexTurnStateOrigin)
	require.True(t, ok)
	require.Equal(t, int64(44), origin.accountID)

	// 上游无值 → 清除已暂存的值；nil 集合保持 nil
	stageOpenAICodexTurnState(&staged, http.Header{})
	require.Empty(t, staged.Get("X-Codex-Turn-State"))
	var nilStaged http.Header
	stageOpenAICodexTurnState(&nilStaged, http.Header{})
	require.Nil(t, nilStaged)
}

// 首输出超时导致 attempt 被丢弃时，溯源不得被该 attempt 污染——否则后续
// 请求会把客户端持有的合法 blob 误判成跨账号回带而剥离。
func TestStagedTurnState_AbandonedAttemptDoesNotPoisonProvenance(t *testing.T) {
	svc := &OpenAIGatewayService{}
	c, _ := newTurnStateTestContext(t, 11, "sess-abandoned")

	// 账号 A 的 attempt 暂存了 blob，但从未提交（首输出超时 → failover）
	var staged http.Header
	upstreamA := http.Header{}
	upstreamA.Set("x-codex-turn-state", "blob-A")
	stageOpenAICodexTurnState(&staged, upstreamA)

	// 账号 B 接手并真正提交
	svc.relayOpenAICodexTurnState(c, &Account{ID: 52}, upstreamA)

	// 客户端回带的 blob 来自 B，出站到 B 时不得被剥离
	h := http.Header{}
	h.Set("x-codex-turn-state", "blob-A")
	svc.guardOpenAICodexTurnStateEcho(c, &Account{ID: 52}, h)
	require.Equal(t, "blob-A", h.Get("x-codex-turn-state"))

	raw, ok := svc.openaiCodexTurnStateOrigins.Load(openAICodexTurnStateOriginKey("11\x00sess-abandoned", "blob-A"))
	require.True(t, ok)
	origin, ok := raw.(openAICodexTurnStateOrigin)
	require.True(t, ok)
	require.Equal(t, int64(52), origin.accountID)
}

func TestNoteStagedOpenAICodexTurnStateCommitted_NoopWithoutState(t *testing.T) {
	svc := &OpenAIGatewayService{}
	c, _ := newTurnStateTestContext(t, 12, "sess-nostate")

	svc.noteStagedOpenAICodexTurnStateCommitted(c, &Account{ID: 60}, nil)
	svc.noteStagedOpenAICodexTurnStateCommitted(c, &Account{ID: 60}, http.Header{"X-Request-Id": []string{"rid"}})

	count := 0
	svc.openaiCodexTurnStateOrigins.Range(func(_, _ any) bool {
		count++
		return true
	})
	require.Zero(t, count)
}

func TestGuardOpenAICodexTurnStateEcho(t *testing.T) {
	newOutbound := func(state string) http.Header {
		h := http.Header{}
		if state != "" {
			h.Set("x-codex-turn-state", state)
		}
		return h
	}

	t.Run("same_account_keeps_echo", func(t *testing.T) {
		svc := &OpenAIGatewayService{}
		c, _ := newTurnStateTestContext(t, 7, "sess-g1")
		upstream := http.Header{}
		upstream.Set("x-codex-turn-state", "blob-A")
		svc.relayOpenAICodexTurnState(c, &Account{ID: 42}, upstream)

		h := newOutbound("blob-A")
		svc.guardOpenAICodexTurnStateEcho(c, &Account{ID: 42}, h)
		require.Equal(t, "blob-A", h.Get("x-codex-turn-state"))
	})

	t.Run("foreign_account_strips_echo", func(t *testing.T) {
		svc := &OpenAIGatewayService{}
		c, _ := newTurnStateTestContext(t, 7, "sess-g2")
		upstream := http.Header{}
		upstream.Set("x-codex-turn-state", "blob-A")
		svc.relayOpenAICodexTurnState(c, &Account{ID: 42}, upstream)

		// failover 换到账号 43：blob 由 42 铸造，必须剥离
		h := newOutbound("blob-A")
		svc.guardOpenAICodexTurnStateEcho(c, &Account{ID: 43}, h)
		require.Empty(t, h.Get("x-codex-turn-state"))
	})

	t.Run("no_provenance_passthrough", func(t *testing.T) {
		svc := &OpenAIGatewayService{}
		c, _ := newTurnStateTestContext(t, 7, "sess-g3")
		h := newOutbound("blob-unknown")
		svc.guardOpenAICodexTurnStateEcho(c, &Account{ID: 43}, h)
		require.Equal(t, "blob-unknown", h.Get("x-codex-turn-state"))
	})

	t.Run("expired_provenance_passthrough_and_pruned", func(t *testing.T) {
		svc := &OpenAIGatewayService{}
		c, _ := newTurnStateTestContext(t, 7, "sess-g4")
		originKey := openAICodexTurnStateOriginKey("7\x00sess-g4", "blob-A")
		svc.openaiCodexTurnStateOrigins.Store(originKey, openAICodexTurnStateOrigin{
			accountID: 42,
			expiresAt: time.Now().Add(-time.Minute),
		})
		h := newOutbound("blob-A")
		svc.guardOpenAICodexTurnStateEcho(c, &Account{ID: 43}, h)
		require.Equal(t, "blob-A", h.Get("x-codex-turn-state"))
		_, ok := svc.openaiCodexTurnStateOrigins.Load(originKey)
		require.False(t, ok)
	})

	t.Run("no_session_seed_noop", func(t *testing.T) {
		svc := &OpenAIGatewayService{}
		c, _ := newTurnStateTestContext(t, 7, "")
		h := newOutbound("blob-A")
		svc.guardOpenAICodexTurnStateEcho(c, &Account{ID: 43}, h)
		require.Equal(t, "blob-A", h.Get("x-codex-turn-state"))
	})

	t.Run("no_echo_noop", func(t *testing.T) {
		svc := &OpenAIGatewayService{}
		c, _ := newTurnStateTestContext(t, 7, "sess-g5")
		h := newOutbound("")
		svc.guardOpenAICodexTurnStateEcho(c, &Account{ID: 43}, h)
		require.Empty(t, h.Get("x-codex-turn-state"))
	})
}

func TestSweepOpenAICodexTurnStateOrigins_PrunesExpiredEntries(t *testing.T) {
	svc := &OpenAIGatewayService{}
	svc.openaiCodexTurnStateOrigins.Store("expired", openAICodexTurnStateOrigin{
		accountID: 1,
		expiresAt: time.Now().Add(-time.Minute),
	})
	svc.openaiCodexTurnStateOrigins.Store("alive", openAICodexTurnStateOrigin{
		accountID: 2,
		expiresAt: time.Now().Add(time.Hour),
	})

	// 计数器推进到触发清扫的边界
	svc.openaiCodexTurnStateWrites.Store(255)
	svc.sweepOpenAICodexTurnStateOrigins()

	_, expiredOK := svc.openaiCodexTurnStateOrigins.Load("expired")
	require.False(t, expiredOK)
	_, aliveOK := svc.openaiCodexTurnStateOrigins.Load("alive")
	require.True(t, aliveOK)
}

func TestWriteOpenAIPassthroughResponseHeaders_RelaysAndClearsTurnState(t *testing.T) {
	// filter=nil 走 content-type 兜底分支；turn-state 强制放行不依赖 filter。
	dst := http.Header{}
	src := http.Header{}
	src.Set("X-Codex-Turn-State", "blob-P")
	writeOpenAIPassthroughResponseHeaders(dst, src, nil)
	require.Equal(t, "blob-P", dst.Get("X-Codex-Turn-State"))

	// 上游缺失时清除残留（failover 换号防串扰）
	writeOpenAIPassthroughResponseHeaders(dst, http.Header{"Content-Type": []string{"application/json"}}, nil)
	require.Empty(t, dst.Get("X-Codex-Turn-State"))
}

func TestWriteOpenAIPassthroughResponseHeaders_RelaysReasoningIncluded(t *testing.T) {
	dst := http.Header{}
	src := http.Header{}
	src.Set("X-Reasoning-Included", "1")

	writeOpenAIPassthroughResponseHeaders(
		dst,
		src,
		responseheaders.CompileHeaderFilter(config.ResponseHeaderConfig{}),
	)
	require.Equal(t, "1", dst.Get("X-Reasoning-Included"))
}

func TestEnsureOpenAIRemoteCompactionV2BetaFeature(t *testing.T) {
	t.Run("absent_sets_feature", func(t *testing.T) {
		h := http.Header{}
		ensureOpenAIRemoteCompactionV2BetaFeature(h)
		require.Equal(t, "remote_compaction_v2", h.Get("x-codex-beta-features"))
	})

	t.Run("present_unchanged", func(t *testing.T) {
		h := http.Header{}
		h.Set("x-codex-beta-features", "responses_websockets_v2, remote_compaction_v2")
		ensureOpenAIRemoteCompactionV2BetaFeature(h)
		require.Equal(t, "responses_websockets_v2, remote_compaction_v2", h.Get("x-codex-beta-features"))
	})

	t.Run("other_tokens_merged", func(t *testing.T) {
		h := http.Header{}
		h.Set("x-codex-beta-features", "responses_websockets_v2")
		ensureOpenAIRemoteCompactionV2BetaFeature(h)
		require.Equal(t, "responses_websockets_v2,remote_compaction_v2", h.Get("x-codex-beta-features"))
	})

	t.Run("multi_line_values_merged_single_line", func(t *testing.T) {
		h := http.Header{}
		h.Add("x-codex-beta-features", "feature_a")
		h.Add("x-codex-beta-features", "feature_b")
		ensureOpenAIRemoteCompactionV2BetaFeature(h)
		require.Equal(t, []string{"feature_a,feature_b,remote_compaction_v2"}, h.Values("x-codex-beta-features"))
	})
}

// 对齐真实 Codex：该头是会话级常量，挂在 OAuth 的每个请求上，而不是只在
// 压缩回合出现（codex-rs build_model_client_beta_features_header）。
func TestApplyOpenAICodexBetaFeatures(t *testing.T) {
	oauthAccount := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	apiKeyAccount := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}

	t.Run("oauth_plain_request_gets_default_codex_shape", func(t *testing.T) {
		c, _ := newTurnStateTestContext(t, 7, "sess-beta")
		h := http.Header{}
		applyOpenAICodexBetaFeatures(c, oauthAccount, h)
		require.Equal(t, "remote_compaction_v2", h.Get("x-codex-beta-features"),
			"OAuth 的普通请求也必须带会话级 beta 头")
	})

	t.Run("client_declared_header_preserved", func(t *testing.T) {
		c, _ := newTurnStateTestContext(t, 7, "sess-beta")
		h := http.Header{}
		h.Set("x-codex-beta-features", "some_other_feature")
		applyOpenAICodexBetaFeatures(c, oauthAccount, h)
		require.Equal(t, "some_other_feature", h.Get("x-codex-beta-features"),
			"客户端显式声明的能力集不得被网关改写（非空即视为用户已关闭 v2）")
	})

	t.Run("native_v2_forces_feature_even_when_client_trimmed_it", func(t *testing.T) {
		c, _ := newTurnStateTestContext(t, 7, "sess-beta")
		MarkOpenAINativeCompactionV2(c)
		h := http.Header{}
		h.Set("x-codex-beta-features", "some_other_feature")
		applyOpenAICodexBetaFeatures(c, oauthAccount, h)
		require.Contains(t, h.Get("x-codex-beta-features"), "remote_compaction_v2",
			"body 带 compaction_trigger 是实锤，必须确保 v2 在列")
		require.Contains(t, h.Get("x-codex-beta-features"), "some_other_feature")
	})

	t.Run("native_v2_applies_to_non_oauth_too", func(t *testing.T) {
		c, _ := newTurnStateTestContext(t, 7, "sess-beta")
		MarkOpenAINativeCompactionV2(c)
		h := http.Header{}
		applyOpenAICodexBetaFeatures(c, apiKeyAccount, h)
		require.Equal(t, "remote_compaction_v2", h.Get("x-codex-beta-features"))
	})

	t.Run("non_oauth_plain_request_untouched", func(t *testing.T) {
		c, _ := newTurnStateTestContext(t, 7, "sess-beta")
		h := http.Header{}
		applyOpenAICodexBetaFeatures(c, apiKeyAccount, h)
		require.Empty(t, h.Get("x-codex-beta-features"),
			"非 Codex 后端不做会话级注入")
	})

	t.Run("nil_account_plain_request_untouched", func(t *testing.T) {
		c, _ := newTurnStateTestContext(t, 7, "sess-beta")
		h := http.Header{}
		applyOpenAICodexBetaFeatures(c, nil, h)
		require.Empty(t, h.Get("x-codex-beta-features"))
	})
}

// WS 握手与 HTTP 出站必须给出同一份会话级 beta 头：真实 Codex 的
// build_websocket_headers 复用 build_responses_headers（client.rs），
// 两侧不一致还会让预热连接与实际请求落进不同的连接池兼容分桶。
func TestBuildOpenAIWSHeaders_CarriesSessionBetaFeatures(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &OpenAIGatewayService{}
	decision := OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}

	build := func(t *testing.T, account *Account, clientBeta string) http.Header {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		if clientBeta != "" {
			c.Request.Header.Set("x-codex-beta-features", clientBeta)
		}
		headers, _, err := svc.buildOpenAIWSHeaders(
			context.Background(), c, account, "test-token", decision,
			true, "", "", "", "gpt-5.6-codex", "",
		)
		require.NoError(t, err)
		return headers
	}

	oauthAccount := &Account{
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "test-account"},
	}

	headers := build(t, oauthAccount, "")
	require.Equal(t, "remote_compaction_v2", headers.Get("x-codex-beta-features"),
		"WS 握手也必须带会话级 beta 头")

	declared := build(t, oauthAccount, "some_other_feature")
	require.Equal(t, []string{"some_other_feature"}, declared.Values("x-codex-beta-features"),
		"客户端已声明时原样保留")

	apiKeyHeaders := build(t, &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, "")
	require.Empty(t, apiKeyHeaders.Get("x-codex-beta-features"),
		"非 Codex 后端不注入")
}

type stubTurnStateOriginGatewayCache struct {
	stubGatewayCache
	mu             sync.Mutex
	origins        map[string]int64
	bindDelay      time.Duration
	bindDelayByKey map[string]time.Duration
	getDelay       time.Duration
	bindErr        error
	getErr         error
	bindCalls      atomic.Int32
	getCalls       atomic.Int32
	deleteCalls    atomic.Int32
}

var _ OpenAICodexTurnStateOriginCache = (*stubTurnStateOriginGatewayCache)(nil)

func newStubTurnStateOriginGatewayCache() *stubTurnStateOriginGatewayCache {
	return &stubTurnStateOriginGatewayCache{
		origins: make(map[string]int64),
	}
}

func (c *stubTurnStateOriginGatewayCache) BindCodexTurnStateOrigin(ctx context.Context, originKey string, accountID int64, _ time.Duration) error {
	c.bindCalls.Add(1)
	c.mu.Lock()
	delay := c.bindDelay
	if keyDelay, ok := c.bindDelayByKey[originKey]; ok {
		delay = keyDelay
	}
	retErr := c.bindErr
	c.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if retErr != nil {
		return retErr
	}
	c.mu.Lock()
	if c.origins == nil {
		c.origins = make(map[string]int64)
	}
	c.origins[originKey] = accountID
	c.mu.Unlock()
	return nil
}

func (c *stubTurnStateOriginGatewayCache) GetCodexTurnStateOrigin(ctx context.Context, seed string) (int64, error) {
	c.getCalls.Add(1)
	c.mu.Lock()
	delay := c.getDelay
	retErr := c.getErr
	c.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if retErr != nil {
		return 0, retErr
	}
	c.mu.Lock()
	ownerID := c.origins[seed]
	c.mu.Unlock()
	return ownerID, nil
}

func (c *stubTurnStateOriginGatewayCache) DeleteCodexTurnStateOrigin(_ context.Context, seed string) error {
	c.deleteCalls.Add(1)
	c.mu.Lock()
	delete(c.origins, seed)
	c.mu.Unlock()
	return nil
}

func TestTurnStateOriginRedis_MultiReplicaStripKeepL1BackfillAndZeroHotPathOverhead(t *testing.T) {
	sharedCache := newStubTurnStateOriginGatewayCache()
	pod1 := &OpenAIGatewayService{cache: sharedCache}
	pod2 := &OpenAIGatewayService{cache: sharedCache}

	accountA := &Account{ID: 101}
	accountB := &Account{ID: 202}

	// Zero hot-path overhead: no x-codex-turn-state or no seed -> 0 Redis calls.
	cNoHeader, _ := newTurnStateTestContext(t, 7, "sess-zero")
	pod2.guardOpenAICodexTurnStateEcho(cNoHeader, accountB, http.Header{})
	cNoSeed, _ := newTurnStateTestContext(t, 7, "")
	pod2.guardOpenAICodexTurnStateEcho(cNoSeed, accountB, http.Header{"X-Codex-Turn-State": []string{"blob-any"}})
	require.Zero(t, sharedCache.getCalls.Load(), "must not query Redis without turn-state header and session seed")

	// Staged attempt that is never committed must NOT write to Redis.
	var staged http.Header
	stageOpenAICodexTurnState(&staged, http.Header{"X-Codex-Turn-State": []string{"blob-abandoned"}})
	pod1.waitCodexTurnStatePersistForTest()
	require.Zero(t, sharedCache.bindCalls.Load(), "staged turn-state must not persist to Redis before commit")

	// Pod 1 records Account A provenance -> persisted asynchronously to shared Redis.
	c1, _ := newTurnStateTestContext(t, 7, "sess-replica")
	upstreamA := http.Header{}
	upstreamA.Set("x-codex-turn-state", "blob-A")
	pod1.relayOpenAICodexTurnState(c1, accountA, upstreamA)
	pod1.waitCodexTurnStatePersistForTest()
	require.Equal(t, int32(1), sharedCache.bindCalls.Load())

	// Pod 2 has cold L1: queries Redis once, strips for Account B, and backfills Pod 2 L1.
	c2B, _ := newTurnStateTestContext(t, 7, "sess-replica")
	hForB := http.Header{"X-Codex-Turn-State": []string{"blob-A"}}
	pod2.guardOpenAICodexTurnStateEcho(c2B, accountB, hForB)
	require.Empty(t, hForB.Get("x-codex-turn-state"), "cold Pod 2 must strip foreign turn-state via Redis")
	require.Equal(t, int32(1), sharedCache.getCalls.Load())

	// Subsequent checks on Pod 2 hit warm L1 with 0 Redis calls (keep for Account A, strip for Account B).
	c2A, _ := newTurnStateTestContext(t, 7, "sess-replica")
	hForA := http.Header{"X-Codex-Turn-State": []string{"blob-A"}}
	pod2.guardOpenAICodexTurnStateEcho(c2A, accountA, hForA)
	require.Equal(t, "blob-A", hForA.Get("x-codex-turn-state"), "same Account A must keep turn-state")
	require.Equal(t, int32(1), sharedCache.getCalls.Load(), "warm L1 must incur 0 Redis reads")

	hForB2 := http.Header{"X-Codex-Turn-State": []string{"blob-A"}}
	pod2.guardOpenAICodexTurnStateEcho(c2B, accountB, hForB2)
	require.Empty(t, hForB2.Get("x-codex-turn-state"))
	require.Equal(t, int32(1), sharedCache.getCalls.Load(), "warm L1 must incur 0 Redis reads")

	// Expired L1 on Pod 2 falls through to Redis and refreshes L1.
	pod2.openaiCodexTurnStateOrigins.Store(openAICodexTurnStateOriginKey("7\x00sess-replica", "blob-A"), openAICodexTurnStateOrigin{
		accountID: accountB.ID,
		expiresAt: time.Now().Add(-time.Minute),
	})
	hAfterExpire := http.Header{"X-Codex-Turn-State": []string{"blob-A"}}
	pod2.guardOpenAICodexTurnStateEcho(c2B, accountB, hAfterExpire)
	require.Empty(t, hAfterExpire.Get("x-codex-turn-state"), "expired L1 must re-read fresh provenance from Redis")
	require.Equal(t, int32(2), sharedCache.getCalls.Load())

	// Prompt-cache-key fallback (no session-id header) also works across replicas.
	body := []byte(`{"model":"gpt-5.4","prompt_cache_key":"pc-replica-99"}`)
	c1PC, _ := newTurnStateTestContext(t, 9, "")
	rememberOpenAICodexTurnStateBodyFallback(c1PC, body)
	pod1.relayOpenAICodexTurnState(c1PC, accountA, upstreamA)
	pod1.waitCodexTurnStatePersistForTest()

	c2PC, _ := newTurnStateTestContext(t, 9, "")
	hPCB := http.Header{"X-Codex-Turn-State": []string{"blob-A"}}
	pod2.guardOpenAICodexTurnStateEchoWithBody(c2PC, accountB, hPCB, body)
	require.Empty(t, hPCB.Get("x-codex-turn-state"))

	hPCA := http.Header{"X-Codex-Turn-State": []string{"blob-A"}}
	pod2.guardOpenAICodexTurnStateEchoWithBody(c2PC, accountA, hPCA, body)
	require.Equal(t, "blob-A", hPCA.Get("x-codex-turn-state"))
}

func TestTurnStateOriginRedis_SlowWriteNonBlockingAndReadTimeoutFailOpen(t *testing.T) {
	// 1. Slow Redis write (300ms): noteOpenAICodexTurnStateProvenance must return immediately
	//    (L1 updated synchronously, Redis persisted asynchronously).
	slowCache := newStubTurnStateOriginGatewayCache()
	slowCache.bindDelay = 300 * time.Millisecond
	pod1 := &OpenAIGatewayService{cache: slowCache}

	c1, _ := newTurnStateTestContext(t, 11, "sess-slow-write")
	start := time.Now()
	pod1.noteOpenAICodexTurnStateProvenance(c1, &Account{ID: 101}, "blob-A")
	elapsed := time.Since(start)
	require.Less(t, elapsed, 150*time.Millisecond, "async Redis persist must not block hot path")

	// L1 is immediately effective on Pod 1 before Redis finishes.
	hL1 := http.Header{"X-Codex-Turn-State": []string{"blob-A"}}
	pod1.guardOpenAICodexTurnStateEcho(c1, &Account{ID: 202}, hL1)
	require.Empty(t, hL1.Get("x-codex-turn-state"))

	// After async persist completes, Redis holds the origin.
	pod1.waitCodexTurnStatePersistForTest()
	ownerID, err := slowCache.GetCodexTurnStateOrigin(context.Background(), openAICodexTurnStateOriginKey("11\x00sess-slow-write", "blob-A"))
	require.NoError(t, err)
	require.Equal(t, int64(101), ownerID)

	// 2. Slow Redis read (> 500ms timeout cap): cold Pod 2 must Fail-Open without false stripping.
	slowCache.mu.Lock()
	slowCache.getDelay = 800 * time.Millisecond
	slowCache.mu.Unlock()
	pod2 := &OpenAIGatewayService{cache: slowCache}
	c2, _ := newTurnStateTestContext(t, 11, "sess-slow-write")
	hSlowRead := http.Header{"X-Codex-Turn-State": []string{"blob-A"}}
	readStart := time.Now()
	pod2.guardOpenAICodexTurnStateEcho(c2, &Account{ID: 202}, hSlowRead)
	readElapsed := time.Since(readStart)
	require.Equal(t, "blob-A", hSlowRead.Get("x-codex-turn-state"), "Redis read timeout must Fail-Open")
	require.Less(t, readElapsed, 750*time.Millisecond, "read must respect 500ms timeout cap")

	// 3. Redis read error: Fail-Open without false stripping.
	errCache := newStubTurnStateOriginGatewayCache()
	errCache.getErr = errors.New("redis connection reset")
	pod3 := &OpenAIGatewayService{cache: errCache}
	hErrRead := http.Header{"X-Codex-Turn-State": []string{"blob-A"}}
	pod3.guardOpenAICodexTurnStateEcho(c2, &Account{ID: 202}, hErrRead)
	require.Equal(t, "blob-A", hErrRead.Get("x-codex-turn-state"), "Redis read error must Fail-Open")
}

func TestBuildOpenAIWSHeaders_GuardsForeignClientTurnStateAndPreservesAccountScopedState(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sharedCache := newStubTurnStateOriginGatewayCache()
	pod1 := &OpenAIGatewayService{cache: sharedCache}
	pod2 := &OpenAIGatewayService{cache: sharedCache}

	accountA := &Account{
		ID:          501,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "acct-a"},
	}
	accountB := &Account{
		ID:          502,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "acct-b"},
	}
	decision := OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}

	cOrigin, _ := newTurnStateTestContext(t, 33, "sess-ws-hdr")
	pod1.noteOpenAICodexTurnStateProvenance(cOrigin, accountA, "blob-from-A")
	pod1.waitCodexTurnStatePersistForTest()

	// Client echoes Account A's turn-state on Account B -> stripped by buildOpenAIWSHeaders.
	cClient, _ := newTurnStateTestContext(t, 33, "sess-ws-hdr")
	cClient.Request.Header.Set(openAIWSTurnStateHeader, "blob-from-A")
	hdrB, _, err := pod2.buildOpenAIWSHeaders(
		context.Background(), cClient, accountB, "tok-b", decision,
		true, "blob-from-A", "", "", "gpt-5.4", "",
	)
	require.NoError(t, err)
	require.Empty(t, hdrB.Get(openAIWSTurnStateHeader), "foreign client turn-state must be stripped for Account B")

	// Client echoes Account A's turn-state on Account A -> preserved.
	hdrA, _, err := pod2.buildOpenAIWSHeaders(
		context.Background(), cClient, accountA, "tok-a", decision,
		true, "blob-from-A", "", "", "gpt-5.4", "",
	)
	require.NoError(t, err)
	require.Equal(t, "blob-from-A", hdrA.Get(openAIWSTurnStateHeader), "same-account turn-state must be preserved")

	// Account-scoped turn-state retrieved from stateStore (differs from client header) -> NOT stripped.
	hdrBOwn, _, err := pod2.buildOpenAIWSHeaders(
		context.Background(), cClient, accountB, "tok-b", decision,
		true, "blob-own-B", "", "", "gpt-5.4", "",
	)
	require.NoError(t, err)
	require.Equal(t, "blob-own-B", hdrBOwn.Get(openAIWSTurnStateHeader), "account-isolated stateStore turn-state must not be stripped")
}

func TestOpenAIWSV2_TurnStateProvenanceAndCrossAccountEchoGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newWSCfg := func() *config.Config {
		cfg := &config.Config{}
		cfg.Security.URLAllowlist.Enabled = false
		cfg.Security.URLAllowlist.AllowInsecureHTTP = true
		cfg.Gateway.OpenAIWS.Enabled = true
		cfg.Gateway.OpenAIWS.OAuthEnabled = true
		cfg.Gateway.OpenAIWS.APIKeyEnabled = true
		cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
		cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 2
		cfg.Gateway.OpenAIWS.MinIdlePerAccount = 0
		cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 0
		return cfg
	}

	completedEvent := func(id string) []byte {
		return []byte(`{"type":"response.completed","response":{"id":"` + id + `","model":"gpt-5.4","usage":{"input_tokens":2,"output_tokens":1}}}`)
	}

	sharedCache := newStubTurnStateOriginGatewayCache()
	groupID := int64(9)
	const apiKeyID = int64(71)

	accountA := &Account{
		ID:          601,
		Name:        "ws-v2-acct-a",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "tok-a", "chatgpt_account_id": "acct-ws-a"},
		Extra:       map[string]any{"responses_websockets_v2_enabled": true},
	}
	accountB := &Account{
		ID:          602,
		Name:        "ws-v2-acct-b",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "tok-b", "chatgpt_account_id": "acct-ws-b"},
		Extra:       map[string]any{"responses_websockets_v2_enabled": true},
	}

	// Pod 1: Account A WSv2 handshake mints x-codex-turn-state -> records provenance in L1 + Redis.
	cfg1 := newWSCfg()
	handshakeA := http.Header{}
	handshakeA.Set(openAIWSTurnStateHeader, "blob-wsv2-A")
	dialer1 := &openAIWSCaptureDialer{
		conn:      &openAIWSCaptureConn{events: [][]byte{completedEvent("resp_wsv2_a")}},
		handshake: handshakeA,
	}
	pool1 := newOpenAIWSConnPool(cfg1)
	pool1.setClientDialerForTest(dialer1)
	defer pool1.Close()
	pod1 := &OpenAIGatewayService{
		cfg:                cfg1,
		httpUpstream:       &httpUpstreamRecorder{},
		cache:              sharedCache,
		openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg1),
		toolCorrector:      NewCodexToolCorrector(),
		openaiWSPool:       pool1,
		openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
	}

	reqBody := []byte(`{"model":"gpt-5.4","stream":false,"input":[{"type":"message","role":"user","content":"hello"}]}`)
	c1, rec1 := newTurnStateTestContext(t, apiKeyID, "sess-wsv2-e2e")
	c1.Set("api_key", &APIKey{ID: apiKeyID, GroupID: &groupID})
	res1, err := pod1.Forward(context.Background(), c1, accountA, reqBody)
	require.NoError(t, err)
	require.NotNil(t, res1)
	require.Equal(t, "blob-wsv2-A", rec1.Header().Get("X-Codex-Turn-State"))
	pod1.waitCodexTurnStatePersistForTest()

	// Pod 2 (cold L1, sharing Redis): client echoes blob-wsv2-A.
	// 2a. Routed to Account B -> stripped from upstream WS handshake headers!
	cfg2 := newWSCfg()
	dialer2B := &openAIWSCaptureDialer{
		conn: &openAIWSCaptureConn{events: [][]byte{completedEvent("resp_wsv2_b")}},
	}
	pool2B := newOpenAIWSConnPool(cfg2)
	pool2B.setClientDialerForTest(dialer2B)
	defer pool2B.Close()
	pod2B := &OpenAIGatewayService{
		cfg:                cfg2,
		httpUpstream:       &httpUpstreamRecorder{},
		cache:              sharedCache,
		openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg2),
		toolCorrector:      NewCodexToolCorrector(),
		openaiWSPool:       pool2B,
		openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
	}

	c2B, _ := newTurnStateTestContext(t, apiKeyID, "sess-wsv2-e2e")
	c2B.Set("api_key", &APIKey{ID: apiKeyID, GroupID: &groupID})
	c2B.Request.Header.Set(openAIWSTurnStateHeader, "blob-wsv2-A")
	_, err = pod2B.Forward(context.Background(), c2B, accountB, reqBody)
	require.NoError(t, err)
	require.Empty(t, dialer2B.lastHeaders.Get(openAIWSTurnStateHeader), "WSv2 must strip foreign turn-state from Account A when routing to Account B")

	// 2b. Account B has its own account-scoped state in stateStore -> foreign client blob-wsv2-A is stripped,
	//     and Account B's own stateStore blob is preserved and sent!
	dialer2BOwn := &openAIWSCaptureDialer{
		conn: &openAIWSCaptureConn{events: [][]byte{completedEvent("resp_wsv2_b_own")}},
	}
	pool2BOwn := newOpenAIWSConnPool(cfg2)
	pool2BOwn.setClientDialerForTest(dialer2BOwn)
	defer pool2BOwn.Close()
	stateStore2BOwn := NewOpenAIWSStateStore(sharedCache)
	pod2BOwn := &OpenAIGatewayService{
		cfg:                cfg2,
		httpUpstream:       &httpUpstreamRecorder{},
		cache:              sharedCache,
		openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg2),
		toolCorrector:      NewCodexToolCorrector(),
		openaiWSPool:       pool2BOwn,
		openaiWSStateStore: stateStore2BOwn,
	}
	c2BOwn, _ := newTurnStateTestContext(t, apiKeyID, "sess-wsv2-e2e")
	c2BOwn.Set("api_key", &APIKey{ID: apiKeyID, GroupID: &groupID})
	c2BOwn.Request.Header.Set(openAIWSTurnStateHeader, "blob-wsv2-A")
	scope, _ := resolveOpenAIWSExecutionScope(c2BOwn, reqBody, apiKeyID)
	if scope == "" {
		scope = pod2BOwn.GenerateSessionHash(c2BOwn, reqBody)
	}
	stateStore2BOwn.BindSessionTurnState(groupID, accountB.ID, scope, "blob-own-B", time.Hour)
	_, err = pod2BOwn.Forward(context.Background(), c2BOwn, accountB, reqBody)
	require.NoError(t, err)
	require.Equal(t, "blob-own-B", dialer2BOwn.lastHeaders.Get(openAIWSTurnStateHeader), "Account B's own account-scoped stateStore turn-state must not be stripped")

	// 2c. Routed to Account A on cold Pod 2 -> blob-wsv2-A is preserved!
	dialer2A := &openAIWSCaptureDialer{
		conn: &openAIWSCaptureConn{events: [][]byte{completedEvent("resp_wsv2_a2")}},
	}
	pool2A := newOpenAIWSConnPool(cfg2)
	pool2A.setClientDialerForTest(dialer2A)
	defer pool2A.Close()
	pod2A := &OpenAIGatewayService{
		cfg:                cfg2,
		httpUpstream:       &httpUpstreamRecorder{},
		cache:              sharedCache,
		openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg2),
		toolCorrector:      NewCodexToolCorrector(),
		openaiWSPool:       pool2A,
		openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
	}
	c2A, _ := newTurnStateTestContext(t, apiKeyID, "sess-wsv2-e2e")
	c2A.Set("api_key", &APIKey{ID: apiKeyID, GroupID: &groupID})
	c2A.Request.Header.Set(openAIWSTurnStateHeader, "blob-wsv2-A")
	_, err = pod2A.Forward(context.Background(), c2A, accountA, reqBody)
	require.NoError(t, err)
	require.Equal(t, "blob-wsv2-A", dialer2A.lastHeaders.Get(openAIWSTurnStateHeader), "WSv2 must preserve same-account turn-state on Account A")

	// 2d. WS -> HTTP interoperability: HTTP echo guard on Pod 2 also strips blob-wsv2-A for Account B.
	hHTTP := http.Header{"X-Codex-Turn-State": []string{"blob-wsv2-A"}}
	pod2A.guardOpenAICodexTurnStateEcho(c2B, accountB, hHTTP)
	require.Empty(t, hHTTP.Get(openAIWSTurnStateHeader), "WSv2 provenance must interoperate with HTTP echo guard across pods")
}

func TestOpenAIWSIngressNativeAndPassthrough_TurnStateProvenanceAndCrossAccountEchoGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)

	runWSTurn := func(
		t *testing.T,
		svc *OpenAIGatewayService,
		account *Account,
		apiKeyID int64,
		groupID int64,
		sessionID string,
		clientTurnState string,
		firstPayload string,
	) {
		t.Helper()
		serverErrCh := make(chan error, 1)
		wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := coderws.Accept(w, r, &coderws.AcceptOptions{
				CompressionMode: coderws.CompressionContextTakeover,
			})
			if err != nil {
				serverErrCh <- err
				return
			}
			defer func() { _ = conn.CloseNow() }()

			rec := httptest.NewRecorder()
			ginCtx, _ := gin.CreateTestContext(rec)
			req := r.Clone(r.Context())
			req.Header = req.Header.Clone()
			req.Header.Set("User-Agent", "codex_cli_rs/0.179.0")
			if sessionID != "" {
				req.Header.Set("session-id", sessionID)
			}
			if clientTurnState != "" {
				req.Header.Set(openAIWSTurnStateHeader, clientTurnState)
			}
			ginCtx.Request = req
			ginCtx.Set("api_key", &APIKey{ID: apiKeyID, GroupID: &groupID})

			readCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			_, firstMsg, readErr := conn.Read(readCtx)
			cancel()
			if readErr != nil {
				serverErrCh <- readErr
				return
			}
			serverErrCh <- svc.ProxyResponsesWebSocketFromClient(r.Context(), ginCtx, conn, account, "oauth-token", firstMsg, nil)
		}))
		defer wsServer.Close()

		dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
		clientConn, _, err := coderws.Dial(dialCtx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
		cancelDial()
		require.NoError(t, err)
		defer func() { _ = clientConn.CloseNow() }()

		writeCtx, cancelWrite := context.WithTimeout(context.Background(), 3*time.Second)
		require.NoError(t, clientConn.Write(writeCtx, coderws.MessageText, []byte(firstPayload)))
		cancelWrite()

		readCtx, cancelRead := context.WithTimeout(context.Background(), 3*time.Second)
		_, evt, readErr := clientConn.Read(readCtx)
		cancelRead()
		require.NoError(t, readErr)
		require.NotEmpty(t, gjson.GetBytes(evt, "response.id").String())
		_ = clientConn.Close(coderws.StatusNormalClosure, "done")

		select {
		case srvErr := <-serverErrCh:
			if srvErr != nil {
				require.Contains(t, srvErr.Error(), "StatusNormalClosure")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ingress websocket turn")
		}
	}

	newIngressCfg := func(defaultMode string) *config.Config {
		cfg := &config.Config{}
		cfg.Security.URLAllowlist.Enabled = false
		cfg.Security.URLAllowlist.AllowInsecureHTTP = true
		cfg.Gateway.OpenAIWS.Enabled = true
		cfg.Gateway.OpenAIWS.OAuthEnabled = true
		cfg.Gateway.OpenAIWS.APIKeyEnabled = true
		cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
		cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
		cfg.Gateway.OpenAIWS.IngressModeDefault = defaultMode
		cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 2
		cfg.Gateway.OpenAIWS.MinIdlePerAccount = 0
		cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 0
		cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
		cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
		cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3
		return cfg
	}

	completed := func(id string) []byte {
		return []byte(`{"type":"response.completed","response":{"id":"` + id + `","model":"gpt-5.4","usage":{"input_tokens":1,"output_tokens":1}}}`)
	}

	t.Run("native_ws_ctx_pool", func(t *testing.T) {
		sharedCache := newStubTurnStateOriginGatewayCache()
		groupID := int64(15)
		const apiKeyID = int64(81)
		const sessionID = "sess-ingress-native-1"
		payload := `{"type":"response.create","model":"gpt-5.4","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`

		accountA := &Account{
			ID: 701, Name: "ingress-native-a", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true, Concurrency: 1,
			Credentials: map[string]any{"access_token": "tok-a", "chatgpt_account_id": "acct-na"},
			Extra:       map[string]any{"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeCtxPool},
		}
		accountB := &Account{
			ID: 702, Name: "ingress-native-b", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true, Concurrency: 1,
			Credentials: map[string]any{"access_token": "tok-b", "chatgpt_account_id": "acct-nb"},
			Extra:       map[string]any{"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeCtxPool},
		}

		// Pod 1 (Account A): handshake returns x-codex-turn-state -> provenance recorded in L1 + Redis.
		cfg1 := newIngressCfg(OpenAIWSIngressModeCtxPool)
		handshakeA := http.Header{}
		handshakeA.Set(openAIWSTurnStateHeader, "blob-native-A")
		dialerA := &openAIWSCaptureDialer{
			conn:      &openAIWSCaptureConn{events: [][]byte{completed("resp_native_a")}},
			handshake: handshakeA,
		}
		pool1 := newOpenAIWSConnPool(cfg1)
		pool1.setClientDialerForTest(dialerA)
		defer pool1.Close()
		pod1 := &OpenAIGatewayService{
			cfg:                cfg1,
			httpUpstream:       &httpUpstreamRecorder{},
			cache:              sharedCache,
			openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg1),
			toolCorrector:      NewCodexToolCorrector(),
			openaiWSPool:       pool1,
			openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
		}
		runWSTurn(t, pod1, accountA, apiKeyID, groupID, sessionID, "", payload)
		pod1.waitCodexTurnStatePersistForTest()

		// Pod 2 (cold L1, Account B): client echoes blob-native-A -> stripped from upstream WS handshake!
		cfg2 := newIngressCfg(OpenAIWSIngressModeCtxPool)
		dialer2B := &openAIWSCaptureDialer{conn: &openAIWSCaptureConn{events: [][]byte{completed("resp_native_b")}}}
		pool2B := newOpenAIWSConnPool(cfg2)
		pool2B.setClientDialerForTest(dialer2B)
		defer pool2B.Close()
		pod2B := &OpenAIGatewayService{
			cfg:                cfg2,
			httpUpstream:       &httpUpstreamRecorder{},
			cache:              sharedCache,
			openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg2),
			toolCorrector:      NewCodexToolCorrector(),
			openaiWSPool:       pool2B,
			openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
		}
		runWSTurn(t, pod2B, accountB, apiKeyID, groupID, sessionID, "blob-native-A", payload)
		require.Empty(t, dialer2B.lastHeaders.Get(openAIWSTurnStateHeader), "native WS ctx_pool must strip foreign Account A turn-state on Account B")

		// Pod 2 (Account A): client echoes blob-native-A -> preserved!
		dialer2A := &openAIWSCaptureDialer{conn: &openAIWSCaptureConn{events: [][]byte{completed("resp_native_a2")}}}
		pool2A := newOpenAIWSConnPool(cfg2)
		pool2A.setClientDialerForTest(dialer2A)
		defer pool2A.Close()
		pod2A := &OpenAIGatewayService{
			cfg:                cfg2,
			httpUpstream:       &httpUpstreamRecorder{},
			cache:              sharedCache,
			openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg2),
			toolCorrector:      NewCodexToolCorrector(),
			openaiWSPool:       pool2A,
			openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
		}
		runWSTurn(t, pod2A, accountA, apiKeyID, groupID, sessionID, "blob-native-A", payload)
		require.Equal(t, "blob-native-A", dialer2A.lastHeaders.Get(openAIWSTurnStateHeader), "native WS ctx_pool must preserve same-account turn-state on Account A")
	})

	t.Run("wsv2_passthrough_with_prompt_cache_key_fallback", func(t *testing.T) {
		sharedCache := newStubTurnStateOriginGatewayCache()
		groupID := int64(16)
		const apiKeyID = int64(82)
		// No session-id header; exercises prompt_cache_key fallback in WSv2 passthrough!
		payload := `{"type":"response.create","model":"gpt-5.4","stream":false,"prompt_cache_key":"pc-passthrough-e2e","input":[{"type":"message","role":"user","content":"hi"}]}`

		accountA := &Account{
			ID: 711, Name: "ingress-pt-a", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true, Concurrency: 1,
			Credentials: map[string]any{"access_token": "tok-a", "chatgpt_account_id": "acct-pta"},
			Extra:       map[string]any{"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModePassthrough},
		}
		accountB := &Account{
			ID: 712, Name: "ingress-pt-b", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true, Concurrency: 1,
			Credentials: map[string]any{"access_token": "tok-b", "chatgpt_account_id": "acct-ptb"},
			Extra:       map[string]any{"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModePassthrough},
		}

		// Pod 1 (Account A): handshake returns x-codex-turn-state -> provenance recorded in L1 + Redis.
		cfg1 := newIngressCfg(OpenAIWSIngressModePassthrough)
		handshakeA := http.Header{}
		handshakeA.Set(openAIWSTurnStateHeader, "blob-pt-A")
		dialer1A := &openAIWSCaptureDialer{
			conn:      &openAIWSCaptureConn{events: [][]byte{completed("resp_pt_a")}},
			handshake: handshakeA,
		}
		pod1 := &OpenAIGatewayService{
			cfg:                       cfg1,
			httpUpstream:              &httpUpstreamRecorder{},
			cache:                     sharedCache,
			openaiWSResolver:          NewOpenAIWSProtocolResolver(cfg1),
			toolCorrector:             NewCodexToolCorrector(),
			openaiWSPassthroughDialer: dialer1A,
		}
		runWSTurn(t, pod1, accountA, apiKeyID, groupID, "", "", payload)
		pod1.waitCodexTurnStatePersistForTest()

		// Pod 2 (cold L1, Account B): client echoes blob-pt-A -> stripped from upstream WS handshake!
		cfg2 := newIngressCfg(OpenAIWSIngressModePassthrough)
		dialer2B := &openAIWSCaptureDialer{conn: &openAIWSCaptureConn{events: [][]byte{completed("resp_pt_b")}}}
		pod2B := &OpenAIGatewayService{
			cfg:                       cfg2,
			httpUpstream:              &httpUpstreamRecorder{},
			cache:                     sharedCache,
			openaiWSResolver:          NewOpenAIWSProtocolResolver(cfg2),
			toolCorrector:             NewCodexToolCorrector(),
			openaiWSPassthroughDialer: dialer2B,
		}
		runWSTurn(t, pod2B, accountB, apiKeyID, groupID, "", "blob-pt-A", payload)
		require.Empty(t, dialer2B.lastHeaders.Get(openAIWSTurnStateHeader), "WSv2 passthrough must strip foreign Account A turn-state on Account B")

		// Pod 2 (Account A): client echoes blob-pt-A -> preserved!
		dialer2A := &openAIWSCaptureDialer{conn: &openAIWSCaptureConn{events: [][]byte{completed("resp_pt_a2")}}}
		pod2A := &OpenAIGatewayService{
			cfg:                       cfg2,
			httpUpstream:              &httpUpstreamRecorder{},
			cache:                     sharedCache,
			openaiWSResolver:          NewOpenAIWSProtocolResolver(cfg2),
			toolCorrector:             NewCodexToolCorrector(),
			openaiWSPassthroughDialer: dialer2A,
		}
		runWSTurn(t, pod2A, accountA, apiKeyID, groupID, "", "blob-pt-A", payload)
		require.Equal(t, "blob-pt-A", dialer2A.lastHeaders.Get(openAIWSTurnStateHeader), "WSv2 passthrough must preserve same-account turn-state on Account A")
	})
}

func TestOpenAICodexTurnStateOriginKey_ContentAddressedAndOrthogonal(t *testing.T) {
	require.Empty(t, openAICodexTurnStateOriginKey("", "blob-A"))
	require.Empty(t, openAICodexTurnStateOriginKey("   ", "blob-A"))
	require.Empty(t, openAICodexTurnStateOriginKey("7\x00sess-1", ""))
	require.Empty(t, openAICodexTurnStateOriginKey("7\x00sess-1", "   "))

	k1 := openAICodexTurnStateOriginKey("7\x00sess-1", "blob-A")
	k1Trim := openAICodexTurnStateOriginKey("7\x00sess-1", "  blob-A  ")
	k2 := openAICodexTurnStateOriginKey("7\x00sess-1", "blob-B")
	kOtherSeed := openAICodexTurnStateOriginKey("7\x00sess-2", "blob-A")

	require.Equal(t, k1, k1Trim, "turn_state whitespace trimming must be canonical")
	require.NotEqual(t, k1, k2, "different blobs under the same seed must have orthogonal keys")
	require.NotEqual(t, k1, kOtherSeed, "same blob under different seeds must remain isolated")
	require.NotContains(t, k1, "blob-A", "content-addressed key must hash turn_state rather than embed plaintext")
}

// 对抗回归 1（High #1 + Medium #3）：
// 多副本热 L1：Pod1(A, blob_A) -> Pod2(B, blob_B) -> Pod1(路由 B 带 blob_B 必须保留)
// -> Pod1(路由 A 带 blob_B 必须剥离)，且同 seed 并发乱序异步写 Redis 绝不回滚。
func TestTurnStateOrigin_MultiReplicaWarmL1Adversarial_NoStaleStripOrLeak(t *testing.T) {
	sharedCache := newStubTurnStateOriginGatewayCache()
	pod1 := &OpenAIGatewayService{cache: sharedCache}
	pod2 := &OpenAIGatewayService{cache: sharedCache}

	accountA := &Account{ID: 1001}
	accountB := &Account{ID: 2002}
	const apiKeyID = int64(55)
	const sessionID = "sess-warm-l1-adversarial"

	// Step 1: Pod 1 serves Account A and relays blob_A (Pod 1 L1 is now warm with blob_A -> A).
	cPod1A, _ := newTurnStateTestContext(t, apiKeyID, sessionID)
	pod1.relayOpenAICodexTurnState(cPod1A, accountA, http.Header{"X-Codex-Turn-State": []string{"blob_A"}})
	pod1.waitCodexTurnStatePersistForTest()

	// Step 2: Failover happens on Pod 2 -> Account B mints blob_B (persisted to Redis; Pod 1 L1 STILL holds blob_A -> A).
	cPod2B, _ := newTurnStateTestContext(t, apiKeyID, sessionID)
	pod2.relayOpenAICodexTurnState(cPod2B, accountB, http.Header{"X-Codex-Turn-State": []string{"blob_B"}})
	pod2.waitCodexTurnStatePersistForTest()

	// Step 3: Next turn lands back on Pod 1 (warm L1!) routed to Account B with blob_B -> MUST KEEP blob_B!
	// Under the old seed-only L1 key, Pod 1 would have hit stale (seed -> A) and falsely stripped blob_B.
	cPod1RouteB, _ := newTurnStateTestContext(t, apiKeyID, sessionID)
	hRouteB := http.Header{"X-Codex-Turn-State": []string{"blob_B"}}
	pod1.guardOpenAICodexTurnStateEcho(cPod1RouteB, accountB, hRouteB)
	require.Equal(t, "blob_B", hRouteB.Get("x-codex-turn-state"), "Pod 1 warm L1 for blob_A must NOT falsely strip blob_B on Account B")
	require.Equal(t, int32(1), sharedCache.getCalls.Load(), "Pod 1 missed L1 on blob_B and read authoritative owner from Redis once")

	// Step 4: Subsequent turn on Pod 1 routed to Account A carrying blob_B -> MUST STRIP blob_B with 0 extra Redis reads!
	cPod1RouteA, _ := newTurnStateTestContext(t, apiKeyID, sessionID)
	hRouteAWithBlobB := http.Header{"X-Codex-Turn-State": []string{"blob_B"}}
	pod1.guardOpenAICodexTurnStateEcho(cPod1RouteA, accountA, hRouteAWithBlobB)
	require.Empty(t, hRouteAWithBlobB.Get("x-codex-turn-state"), "Pod 1 must strip blob_B when routed to Account A")
	require.Equal(t, int32(1), sharedCache.getCalls.Load(), "blob_B backfilled into Pod 1 L1 must serve subsequent checks with 0 Redis reads")

	// Step 5: Old blob_A on Pod 1 still behaves accurately: stripped for B, kept for A (0 extra Redis reads).
	hRouteBWithBlobA := http.Header{"X-Codex-Turn-State": []string{"blob_A"}}
	pod1.guardOpenAICodexTurnStateEcho(cPod1RouteB, accountB, hRouteBWithBlobA)
	require.Empty(t, hRouteBWithBlobA.Get("x-codex-turn-state"), "old blob_A must still be stripped when routed to Account B")

	hRouteAWithBlobA := http.Header{"X-Codex-Turn-State": []string{"blob_A"}}
	pod1.guardOpenAICodexTurnStateEcho(cPod1RouteA, accountA, hRouteAWithBlobA)
	require.Equal(t, "blob_A", hRouteAWithBlobA.Get("x-codex-turn-state"), "old blob_A must still be kept when routed to Account A")
	require.Equal(t, int32(1), sharedCache.getCalls.Load(), "all hot L1 hits must incur 0 extra Redis reads")

	// Step 6: Concurrent out-of-order async Redis persists under the same seed never overwrite each other.
	oooCache := newStubTurnStateOriginGatewayCache()
	oooSeed := "55\x00sess-ooo-race"
	keySlowA := openAICodexTurnStateOriginKey(oooSeed, "blob_slow_A")
	keyFastB := openAICodexTurnStateOriginKey(oooSeed, "blob_fast_B")
	oooCache.bindDelayByKey = map[string]time.Duration{
		keySlowA: 120 * time.Millisecond,
		keyFastB: 0,
	}
	svcOOO := &OpenAIGatewayService{cache: oooCache}
	cOOO, _ := newTurnStateTestContext(t, apiKeyID, "sess-ooo-race")
	svcOOO.noteOpenAICodexTurnStateProvenance(cOOO, accountA, "blob_slow_A")
	svcOOO.noteOpenAICodexTurnStateProvenance(cOOO, accountB, "blob_fast_B")
	svcOOO.waitCodexTurnStatePersistForTest()

	ownerSlowA, err := oooCache.GetCodexTurnStateOrigin(context.Background(), keySlowA)
	require.NoError(t, err)
	require.Equal(t, accountA.ID, ownerSlowA, "delayed write for blob_slow_A must retain Account A")
	ownerFastB, err := oooCache.GetCodexTurnStateOrigin(context.Background(), keyFastB)
	require.NoError(t, err)
	require.Equal(t, accountB.ID, ownerFastB, "fast write for blob_fast_B must retain Account B without rollback")
}

// 对抗回归 2（Medium #2 入站原生 WS 隔离）：
// HTTP 在 Account A 下发 blob_A 后，Account B 入站原生 WS 收到未下发给客户端的
// handshakeTurnState = blob_B 并登记；客户端随后仍携带 blob_A 访问 Account B 时，
// 必须剥离 blob_A（绝不被 blob_B 覆盖！）。
func TestTurnStateOrigin_NativeWSIngressDoesNotOverwriteHTTPBlobAProvenance(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sharedCache := newStubTurnStateOriginGatewayCache()
	groupID := int64(22)
	const apiKeyID = int64(88)
	const sessionID = "sess-http-then-native-ws"

	accountA := &Account{
		ID: 801, Name: "http-acct-a", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"access_token": "tok-a", "chatgpt_account_id": "acct-a"},
		Extra:       map[string]any{"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeCtxPool},
	}
	accountB := &Account{
		ID: 802, Name: "ws-acct-b", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"access_token": "tok-b", "chatgpt_account_id": "acct-b"},
		Extra:       map[string]any{"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeCtxPool},
	}

	// Step 1: HTTP response on Account A delivers blob_A to client.
	httpSvc := &OpenAIGatewayService{cache: sharedCache}
	cHTTP, _ := newTurnStateTestContext(t, apiKeyID, sessionID)
	httpSvc.relayOpenAICodexTurnState(cHTTP, accountA, http.Header{"X-Codex-Turn-State": []string{"blob_A"}})
	httpSvc.waitCodexTurnStatePersistForTest()

	// Step 2: Account B handles an inbound native WS turn whose upstream handshake mints blob_B
	// (never sent back as an HTTP response header to the upgraded WS client) and records provenance.
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModeCtxPool
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 2
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3

	completed := func(id string) []byte {
		return []byte(`{"type":"response.completed","response":{"id":"` + id + `","model":"gpt-5.4","usage":{"input_tokens":1,"output_tokens":1}}}`)
	}

	handshakeB := http.Header{}
	handshakeB.Set(openAIWSTurnStateHeader, "blob_B")
	dialerB1 := &openAIWSCaptureDialer{
		conn:      &openAIWSCaptureConn{events: [][]byte{completed("resp_ws_b1")}},
		handshake: handshakeB,
	}
	poolB1 := newOpenAIWSConnPool(cfg)
	poolB1.setClientDialerForTest(dialerB1)
	defer poolB1.Close()
	wsSvcB1 := &OpenAIGatewayService{
		cfg:                cfg,
		httpUpstream:       &httpUpstreamRecorder{},
		cache:              sharedCache,
		openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg),
		toolCorrector:      NewCodexToolCorrector(),
		openaiWSPool:       poolB1,
		openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
	}

	runNativeWSTurn := func(svc *OpenAIGatewayService, acct *Account, clientTurnState string) {
		t.Helper()
		serverErrCh := make(chan error, 1)
		wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := coderws.Accept(w, r, &coderws.AcceptOptions{
				CompressionMode: coderws.CompressionContextTakeover,
			})
			if err != nil {
				serverErrCh <- err
				return
			}
			defer func() { _ = conn.CloseNow() }()

			rec := httptest.NewRecorder()
			ginCtx, _ := gin.CreateTestContext(rec)
			req := r.Clone(r.Context())
			req.Header = req.Header.Clone()
			req.Header.Set("User-Agent", "codex_cli_rs/0.179.0")
			req.Header.Set("session-id", sessionID)
			if clientTurnState != "" {
				req.Header.Set(openAIWSTurnStateHeader, clientTurnState)
			}
			ginCtx.Request = req
			ginCtx.Set("api_key", &APIKey{ID: apiKeyID, GroupID: &groupID})

			readCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			_, firstMsg, readErr := conn.Read(readCtx)
			cancel()
			if readErr != nil {
				serverErrCh <- readErr
				return
			}
			serverErrCh <- svc.ProxyResponsesWebSocketFromClient(r.Context(), ginCtx, conn, acct, "oauth-token", firstMsg, nil)
		}))
		defer wsServer.Close()

		dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
		clientConn, _, err := coderws.Dial(dialCtx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
		cancelDial()
		require.NoError(t, err)
		defer func() { _ = clientConn.CloseNow() }()

		payload := `{"type":"response.create","model":"gpt-5.4","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`
		writeCtx, cancelWrite := context.WithTimeout(context.Background(), 3*time.Second)
		require.NoError(t, clientConn.Write(writeCtx, coderws.MessageText, []byte(payload)))
		cancelWrite()

		readCtx, cancelRead := context.WithTimeout(context.Background(), 3*time.Second)
		_, evt, readErr := clientConn.Read(readCtx)
		cancelRead()
		require.NoError(t, readErr)
		require.NotEmpty(t, gjson.GetBytes(evt, "response.id").String())
		_ = clientConn.Close(coderws.StatusNormalClosure, "done")

		select {
		case srvErr := <-serverErrCh:
			if srvErr != nil {
				require.Contains(t, srvErr.Error(), "StatusNormalClosure")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for native ws turn")
		}
	}

	// Turn on Account B connects with no client turn_state; upstream WS handshake returns blob_B.
	runNativeWSTurn(wsSvcB1, accountB, "")
	wsSvcB1.waitCodexTurnStatePersistForTest()

	// Step 3: Client still holds blob_A (never received blob_B) and sends blob_A to Account B.
	// BOTH HTTP guard AND subsequent native WS ingress on Account B MUST strip blob_A!
	cHTTPForB, _ := newTurnStateTestContext(t, apiKeyID, sessionID)
	hHTTPForB := http.Header{"X-Codex-Turn-State": []string{"blob_A"}}
	wsSvcB1.guardOpenAICodexTurnStateEcho(cHTTPForB, accountB, hHTTPForB)
	require.Empty(t, hHTTPForB.Get("x-codex-turn-state"), "HTTP guard on Account B must strip blob_A even after WS recorded blob_B")

	dialerB2 := &openAIWSCaptureDialer{
		conn: &openAIWSCaptureConn{events: [][]byte{completed("resp_ws_b2")}},
	}
	poolB2 := newOpenAIWSConnPool(cfg)
	poolB2.setClientDialerForTest(dialerB2)
	defer poolB2.Close()
	wsSvcB2 := &OpenAIGatewayService{
		cfg:                cfg,
		httpUpstream:       &httpUpstreamRecorder{},
		cache:              sharedCache,
		openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg),
		toolCorrector:      NewCodexToolCorrector(),
		openaiWSPool:       poolB2,
		openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
	}
	runNativeWSTurn(wsSvcB2, accountB, "blob_A")
	require.Empty(t, dialerB2.lastHeaders.Get(openAIWSTurnStateHeader), "native WS ingress on Account B must strip foreign blob_A rather than letting blob_B overwrite provenance")

	// Meanwhile, blob_A on Account A is still preserved and blob_B on Account A is stripped.
	hHTTPForAWithBlobA := http.Header{"X-Codex-Turn-State": []string{"blob_A"}}
	wsSvcB2.guardOpenAICodexTurnStateEcho(cHTTPForB, accountA, hHTTPForAWithBlobA)
	require.Equal(t, "blob_A", hHTTPForAWithBlobA.Get("x-codex-turn-state"))

	hHTTPForAWithBlobB := http.Header{"X-Codex-Turn-State": []string{"blob_B"}}
	wsSvcB2.guardOpenAICodexTurnStateEcho(cHTTPForB, accountA, hHTTPForAWithBlobB)
	require.Empty(t, hHTTPForAWithBlobB.Get("x-codex-turn-state"))
}

type openAIWSFailWriteConn struct {
	openAIWSCaptureConn
	writeErr error
}

func (c *openAIWSFailWriteConn) WriteJSON(_ context.Context, _ any) error {
	if c.writeErr != nil {
		return c.writeErr
	}
	return errors.New("simulated ws write failure")
}

type openAIWSCustomConnDialer struct {
	mu          sync.Mutex
	conn        openAIWSClientConn
	handshake   http.Header
	lastHeaders http.Header
	dialCount   int
}

func (d *openAIWSCustomConnDialer) Dial(
	_ context.Context,
	_ string,
	headers http.Header,
	_ string,
) (openAIWSClientConn, int, http.Header, error) {
	d.mu.Lock()
	d.lastHeaders = cloneHeader(headers)
	d.dialCount++
	respHeaders := cloneHeader(d.handshake)
	conn := d.conn
	d.mu.Unlock()
	return conn, 0, respHeaders, nil
}

// 对抗回归 3（Medium #2 forwardOpenAIWSV2 延迟提交）：
// forwardOpenAIWSV2 在 pool.Acquire 拿到 handshakeTurnState 后、首个下游写出之前
// 触发 failover 失败时，c.Writer.Header().Get("X-Codex-Turn-State") 必须为空，
// 且不得向 L1 或 Redis 写入任何 provenance；仅在真正向客户端写出后才写头并记账。
func TestForwardOpenAIWSV2_DefersTurnStateHeaderAndProvenanceUntilFirstDownstreamWrite(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newCfg := func() *config.Config {
		cfg := &config.Config{}
		cfg.Security.URLAllowlist.Enabled = false
		cfg.Security.URLAllowlist.AllowInsecureHTTP = true
		cfg.Gateway.OpenAIWS.Enabled = true
		cfg.Gateway.OpenAIWS.OAuthEnabled = true
		cfg.Gateway.OpenAIWS.APIKeyEnabled = true
		cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
		cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 2
		cfg.Gateway.OpenAIWS.MinIdlePerAccount = 0
		cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 0
		return cfg
	}

	groupID := int64(31)
	const apiKeyID = int64(91)
	accountA := &Account{
		ID:          901,
		Name:        "wsv2-defer-acct-a",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "tok-a", "chatgpt_account_id": "acct-defer-a"},
		Extra:       map[string]any{"responses_websockets_v2_enabled": true},
	}
	decision := OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}

	assertNoHeaderAndNoProvenance := func(t *testing.T, svc *OpenAIGatewayService, cache *stubTurnStateOriginGatewayCache, rec *httptest.ResponseRecorder, sessionID, state string) {
		t.Helper()
		svc.waitCodexTurnStatePersistForTest()
		require.Empty(t, rec.Header().Get("X-Codex-Turn-State"), "failover before downstream write must NOT set X-Codex-Turn-State response header")
		originKey := openAICodexTurnStateOriginKey("91\x00"+sessionID, state)
		_, inL1 := svc.openaiCodexTurnStateOrigins.Load(originKey)
		require.False(t, inL1, "failover before downstream write must NOT write L1 provenance")
		require.Zero(t, cache.bindCalls.Load(), "failover before downstream write must NOT persist provenance to Redis")
	}

	t.Run("write_json_failover_before_downstream_write", func(t *testing.T) {
		cfg := newCfg()
		sharedCache := newStubTurnStateOriginGatewayCache()
		handshake := http.Header{http.CanonicalHeaderKey(openAIWSTurnStateHeader): []string{"blob-fail-write"}}
		dialer := &openAIWSCustomConnDialer{
			conn:      &openAIWSFailWriteConn{writeErr: errors.New("write broken pipe")},
			handshake: handshake,
		}
		pool := newOpenAIWSConnPool(cfg)
		pool.setClientDialerForTest(dialer)
		defer pool.Close()

		svc := &OpenAIGatewayService{
			cfg:                cfg,
			cache:              sharedCache,
			openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg),
			toolCorrector:      NewCodexToolCorrector(),
			openaiWSPool:       pool,
			openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
		}

		c, rec := newTurnStateTestContext(t, apiKeyID, "sess-fail-write")
		c.Set("api_key", &APIKey{ID: apiKeyID, GroupID: &groupID})
		reqBody := map[string]any{"model": "gpt-5.4", "stream": true, "input": []any{map[string]any{"type": "message", "role": "user", "content": "hi"}}}
		res, err := svc.forwardOpenAIWSV2(
			context.Background(), c, accountA, reqBody, "", "", "tok-a",
			decision, true, true, "gpt-5.4", "gpt-5.4", time.Now(), 1, "", nil,
		)
		require.Error(t, err)
		require.Nil(t, res)
		assertNoHeaderAndNoProvenance(t, svc, sharedCache, rec, "sess-fail-write", "blob-fail-write")
	})

	t.Run("stream_eof_after_buffered_non_token_event_before_first_write", func(t *testing.T) {
		cfg := newCfg()
		sharedCache := newStubTurnStateOriginGatewayCache()
		handshake := http.Header{http.CanonicalHeaderKey(openAIWSTurnStateHeader): []string{"blob-fail-eof"}}
		dialer := &openAIWSCaptureDialer{
			conn: &openAIWSCaptureConn{
				events: [][]byte{
					[]byte(`{"type":"response.created","response":{"id":"resp_buf_only","model":"gpt-5.4"}}`),
				},
			},
			handshake: handshake,
		}
		pool := newOpenAIWSConnPool(cfg)
		pool.setClientDialerForTest(dialer)
		defer pool.Close()

		svc := &OpenAIGatewayService{
			cfg:                cfg,
			cache:              sharedCache,
			openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg),
			toolCorrector:      NewCodexToolCorrector(),
			openaiWSPool:       pool,
			openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
		}

		c, rec := newTurnStateTestContext(t, apiKeyID, "sess-fail-eof")
		c.Set("api_key", &APIKey{ID: apiKeyID, GroupID: &groupID})
		reqBody := map[string]any{"model": "gpt-5.4", "stream": true, "input": []any{map[string]any{"type": "message", "role": "user", "content": "hi"}}}
		res, err := svc.forwardOpenAIWSV2(
			context.Background(), c, accountA, reqBody, "", "", "tok-a",
			decision, true, true, "gpt-5.4", "gpt-5.4", time.Now(), 1, "", nil,
		)
		require.Error(t, err)
		require.Nil(t, res)
		require.False(t, c.Writer.Written(), "buffered non-token event must not flush downstream before failover")
		assertNoHeaderAndNoProvenance(t, svc, sharedCache, rec, "sess-fail-eof", "blob-fail-eof")
	})

	t.Run("retryable_error_event_failover_before_first_write", func(t *testing.T) {
		cfg := newCfg()
		sharedCache := newStubTurnStateOriginGatewayCache()
		handshake := http.Header{http.CanonicalHeaderKey(openAIWSTurnStateHeader): []string{"blob-fail-err"}}
		dialer := &openAIWSCaptureDialer{
			conn: &openAIWSCaptureConn{
				events: [][]byte{
					[]byte(`{"type":"error","error":{"type":"server_error","code":"server_is_overloaded","message":"overloaded"}}`),
				},
			},
			handshake: handshake,
		}
		pool := newOpenAIWSConnPool(cfg)
		pool.setClientDialerForTest(dialer)
		defer pool.Close()

		svc := &OpenAIGatewayService{
			cfg:                cfg,
			cache:              sharedCache,
			openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg),
			toolCorrector:      NewCodexToolCorrector(),
			openaiWSPool:       pool,
			openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
		}

		c, rec := newTurnStateTestContext(t, apiKeyID, "sess-fail-err")
		c.Set("api_key", &APIKey{ID: apiKeyID, GroupID: &groupID})
		reqBody := map[string]any{"model": "gpt-5.4", "stream": false, "input": []any{map[string]any{"type": "message", "role": "user", "content": "hi"}}}
		res, err := svc.forwardOpenAIWSV2(
			context.Background(), c, accountA, reqBody, "", "", "tok-a",
			decision, true, false, "gpt-5.4", "gpt-5.4", time.Now(), 1, "", nil,
		)
		require.Error(t, err)
		require.Nil(t, res)
		assertNoHeaderAndNoProvenance(t, svc, sharedCache, rec, "sess-fail-err", "blob-fail-err")
	})

	t.Run("streaming_commits_header_and_provenance_on_first_downstream_write", func(t *testing.T) {
		cfg := newCfg()
		sharedCache := newStubTurnStateOriginGatewayCache()
		handshake := http.Header{http.CanonicalHeaderKey(openAIWSTurnStateHeader): []string{"blob-stream-ok"}}
		dialer := &openAIWSCaptureDialer{
			conn: &openAIWSCaptureConn{
				events: [][]byte{
					[]byte(`{"type":"response.created","response":{"id":"resp_stream_ok","model":"gpt-5.4"}}`),
					[]byte(`{"type":"response.output_text.delta","delta":"hello"}`),
					[]byte(`{"type":"response.completed","response":{"id":"resp_stream_ok","model":"gpt-5.4","usage":{"input_tokens":2,"output_tokens":1}}}`),
				},
			},
			handshake: handshake,
		}
		pool := newOpenAIWSConnPool(cfg)
		pool.setClientDialerForTest(dialer)
		defer pool.Close()

		svc := &OpenAIGatewayService{
			cfg:                cfg,
			cache:              sharedCache,
			openaiWSResolver:   NewOpenAIWSProtocolResolver(cfg),
			toolCorrector:      NewCodexToolCorrector(),
			openaiWSPool:       pool,
			openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
		}

		c, rec := newTurnStateTestContext(t, apiKeyID, "sess-stream-ok")
		c.Set("api_key", &APIKey{ID: apiKeyID, GroupID: &groupID})
		reqBody := map[string]any{"model": "gpt-5.4", "stream": true, "input": []any{map[string]any{"type": "message", "role": "user", "content": "hi"}}}
		res, err := svc.forwardOpenAIWSV2(
			context.Background(), c, accountA, reqBody, "", "", "tok-a",
			decision, true, true, "gpt-5.4", "gpt-5.4", time.Now(), 1, "", nil,
		)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, "blob-stream-ok", rec.Header().Get("X-Codex-Turn-State"))
		svc.waitCodexTurnStatePersistForTest()

		originKey := openAICodexTurnStateOriginKey("91\x00sess-stream-ok", "blob-stream-ok")
		raw, inL1 := svc.openaiCodexTurnStateOrigins.Load(originKey)
		require.True(t, inL1)
		require.Equal(t, accountA.ID, raw.(openAICodexTurnStateOrigin).accountID)
		ownerID, err := sharedCache.GetCodexTurnStateOrigin(context.Background(), originKey)
		require.NoError(t, err)
		require.Equal(t, accountA.ID, ownerID)
	})
}
