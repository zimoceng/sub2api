package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCollectOpenAIEncryptedContentDigestsRaw(t *testing.T) {
	t.Parallel()

	digests := collectOpenAIEncryptedContentDigestsRaw([]byte(`{"input":[
		{"type":"reasoning","encrypted_content":"cipher-a"},
		{"type":"compaction","encrypted_content":"cipher-b"},
		{"type":"input_text","text":"hello"},
		{"type":"reasoning"},
		{"type":"message","encrypted_content":"cipher-alien"}
	]}`))
	// 剥离端处理不了的类型（message）不收摘要，否则该摘要永远命中却剥不掉。
	require.Equal(t, []string{
		openAIEncryptedContentDigest("cipher-a"),
		openAIEncryptedContentDigest("cipher-b"),
	}, digests)

	require.Nil(t, collectOpenAIEncryptedContentDigestsRaw([]byte(`{"model":"gpt-5"}`)))
}

func TestStripOpenAIInvalidEncryptedContentItems(t *testing.T) {
	t.Parallel()

	invalid := map[string]struct{}{
		openAIEncryptedContentDigest("stale-cipher"): {},
	}

	t.Run("only_strips_matching_items", func(t *testing.T) {
		t.Parallel()
		reqBody := map[string]any{
			"input": []any{
				map[string]any{"type": "reasoning", "id": "rs_1", "encrypted_content": "stale-cipher", "summary": []any{}},
				map[string]any{"type": "reasoning", "id": "rs_2", "encrypted_content": "fresh-cipher"},
				map[string]any{"type": "input_text", "text": "hello"},
			},
		}
		stripped := stripOpenAIInvalidEncryptedContentItems(reqBody, invalid)
		require.Equal(t, 1, stripped)
		input, ok := reqBody["input"].([]any)
		require.True(t, ok)
		require.Len(t, input, 3)
		first, ok := input[0].(map[string]any)
		require.True(t, ok)
		_, hasEncrypted := first["encrypted_content"]
		require.False(t, hasEncrypted, "命中项应剥离 encrypted_content")
		require.Equal(t, "rs_1", first["id"], "reasoning 骨架应保留")
		second, ok := input[1].(map[string]any)
		require.True(t, ok)
		require.Equal(t, "fresh-cipher", second["encrypted_content"], "新密文不得误删")
	})

	t.Run("compaction_removed_entirely", func(t *testing.T) {
		t.Parallel()
		reqBody := map[string]any{
			"input": []any{
				map[string]any{"type": "compaction", "encrypted_content": "stale-cipher"},
				map[string]any{"type": "input_text", "text": "hello"},
			},
		}
		stripped := stripOpenAIInvalidEncryptedContentItems(reqBody, invalid)
		require.Equal(t, 1, stripped)
		input, ok := reqBody["input"].([]any)
		require.True(t, ok)
		require.Len(t, input, 1)
		survivor, ok := input[0].(map[string]any)
		require.True(t, ok)
		require.Equal(t, "input_text", survivor["type"])
	})

	t.Run("no_hit_no_change", func(t *testing.T) {
		t.Parallel()
		reqBody := map[string]any{
			"input": []any{
				map[string]any{"type": "reasoning", "encrypted_content": "fresh-cipher"},
			},
		}
		require.Zero(t, stripOpenAIInvalidEncryptedContentItems(reqBody, invalid))
	})
}

func TestStripOpenAIInvalidEncryptedContentFromReplayItems(t *testing.T) {
	t.Parallel()

	invalid := map[string]struct{}{
		openAIEncryptedContentDigest("stale-cipher"): {},
	}

	t.Run("rewrites_hit_items_and_shares_the_rest", func(t *testing.T) {
		t.Parallel()
		original := json.RawMessage(`{"type":"reasoning","id":"rs_1","encrypted_content":"stale-cipher"}`)
		clean := json.RawMessage(`{"type":"input_text","text":"hello"}`)
		compaction := json.RawMessage(`{"type":"compaction","encrypted_content":"stale-cipher"}`)
		items := []json.RawMessage{original, clean, compaction}

		next, stripped := stripOpenAIInvalidEncryptedContentFromReplayItems(items, invalid)
		require.Equal(t, 2, stripped)
		require.Len(t, next, 2, "compaction 命中项应整项删除")
		var rewritten map[string]any
		require.NoError(t, json.Unmarshal(next[0], &rewritten))
		require.Equal(t, "rs_1", rewritten["id"])
		_, hasEncrypted := rewritten["encrypted_content"]
		require.False(t, hasEncrypted)
		// 未命中项正文共享；原命中项正文不被修改（整体替换语义）。
		require.Same(t, &clean[0], &next[1][0])
		require.Contains(t, string(original), "stale-cipher")
	})

	t.Run("miss_returns_original_header", func(t *testing.T) {
		t.Parallel()
		items := []json.RawMessage{json.RawMessage(`{"type":"reasoning","encrypted_content":"fresh-cipher"}`)}
		next, stripped := stripOpenAIInvalidEncryptedContentFromReplayItems(items, invalid)
		require.Zero(t, stripped)
		require.Same(t, &items[0][0], &next[0][0])
	})
}

func TestStripOpenAIInvalidEncryptedContentRaw(t *testing.T) {
	t.Parallel()

	invalid := map[string]struct{}{
		openAIEncryptedContentDigest("stale-cipher"): {},
	}
	payload := []byte(`{"model":"gpt-5","input":[
		{"type":"reasoning","id":"rs_1","encrypted_content":"stale-cipher"},
		{"type":"reasoning","id":"rs_2","encrypted_content":"fresh-cipher"},
		{"type":"input_text","text":"hello"}
	],"stream":true}`)

	stripped, count, err := stripOpenAIInvalidEncryptedContentRaw(payload, invalid)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(stripped, &decoded))
	require.Equal(t, "gpt-5", decoded["model"])
	input, ok := decoded["input"].([]any)
	require.True(t, ok)
	require.Len(t, input, 3)
	first, ok := input[0].(map[string]any)
	require.True(t, ok)
	_, hasEncrypted := first["encrypted_content"]
	require.False(t, hasEncrypted)
	second, ok := input[1].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "fresh-cipher", second["encrypted_content"])

	t.Run("miss_fast_path_returns_original", func(t *testing.T) {
		t.Parallel()
		cleanPayload := []byte(`{"input":[{"type":"reasoning","encrypted_content":"fresh-cipher"}]}`)
		unchanged, count, err := stripOpenAIInvalidEncryptedContentRaw(cleanPayload, invalid)
		require.NoError(t, err)
		require.Zero(t, count)
		require.Same(t, &cleanPayload[0], &unchanged[0], "未命中时应原样返回，不重编码")
	})
}

func TestOpenAIWSStateStoreInvalidEncryptedContentLineage(t *testing.T) {
	t.Parallel()

	t.Run("mark_get_roundtrip_with_merge", func(t *testing.T) {
		t.Parallel()
		store := NewOpenAIWSStateStore(nil)
		require.False(t, store.HasAnySessionInvalidEncryptedContent())
		require.Nil(t, store.GetSessionInvalidEncryptedContentDigests(1, "session-a"))

		store.MarkSessionInvalidEncryptedContent(1, "session-a", []string{"d1", "d2"}, time.Minute)
		store.MarkSessionInvalidEncryptedContent(1, "session-a", []string{"d2", "d3"}, time.Minute)
		require.True(t, store.HasAnySessionInvalidEncryptedContent())

		digests := store.GetSessionInvalidEncryptedContentDigests(1, "session-a")
		require.Len(t, digests, 3)
		for _, digest := range []string{"d1", "d2", "d3"} {
			require.Contains(t, digests, digest)
		}
		// 组隔离：另一组同名会话不可见。
		require.Nil(t, store.GetSessionInvalidEncryptedContentDigests(2, "session-a"))
		// 返回值是拷贝，调用方修改不得影响存储。
		digests["d4"] = struct{}{}
		require.Len(t, store.GetSessionInvalidEncryptedContentDigests(1, "session-a"), 3)
	})

	t.Run("expired_binding_not_returned", func(t *testing.T) {
		t.Parallel()
		raw := NewOpenAIWSStateStore(nil)
		raw.MarkSessionInvalidEncryptedContent(1, "session-b", []string{"d1"}, time.Minute)
		store, ok := raw.(*defaultOpenAIWSStateStore)
		require.True(t, ok)
		store.sessionInvalidEncryptedMu.Lock()
		binding := store.sessionInvalidEncrypted["1:session-b"]
		binding.expiresAt = time.Now().Add(-time.Second)
		store.sessionInvalidEncrypted["1:session-b"] = binding
		store.sessionInvalidEncryptedMu.Unlock()
		require.Nil(t, store.GetSessionInvalidEncryptedContentDigests(1, "session-b"))
	})

	t.Run("per_session_capacity_degrades_gracefully", func(t *testing.T) {
		t.Parallel()
		store := NewOpenAIWSStateStore(nil)
		oversized := make([]string, 0, openAIWSInvalidEncryptedDigestsPerSession+10)
		for i := range openAIWSInvalidEncryptedDigestsPerSession + 10 {
			oversized = append(oversized, openAIEncryptedContentDigest(fmt.Sprintf("cipher-%d", i)))
		}
		store.MarkSessionInvalidEncryptedContent(1, "session-c", oversized, time.Minute)
		digests := store.GetSessionInvalidEncryptedContentDigests(1, "session-c")
		require.Len(t, digests, openAIWSInvalidEncryptedDigestsPerSession)
	})
}

type encryptedPreStripMockUpstream struct {
	mu      sync.Mutex
	handler func(req *http.Request, body []byte, accountID int64) (*http.Response, error)
	bodies  [][]byte
	calls   int
}

func (u *encryptedPreStripMockUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
	}
	u.mu.Lock()
	u.calls++
	u.bodies = append(u.bodies, append([]byte(nil), body...))
	h := u.handler
	u.mu.Unlock()
	return h(req, body, accountID)
}

func (u *encryptedPreStripMockUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func newOpenAIAPIKeyAccountForPreStrip(id int64, passthrough bool) *Account {
	extra := map[string]any{}
	if passthrough {
		extra["openai_passthrough"] = true
	}
	return &Account{
		ID:          id,
		Name:        fmt.Sprintf("openai-acc-%d", id),
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"api_key":  fmt.Sprintf("sk-test-%d", id),
			"base_url": "https://api.openai.com/v1",
		},
		Extra: extra,
	}
}

func newOpenAIGinContextForPreStrip(method, path string, body []byte) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("session_id", "sess-prestrip-001")
	c.Request = req
	return c, rec
}

func makeJSONHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header: http.Header{
			"Content-Type": []string{"application/json"},
			"X-Request-Id": []string{"req_test_json"},
		},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func makeSSEHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
			"X-Request-Id": []string{"req_test_sse"},
		},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func TestOpenAIEncryptedContentOwnerID_ShadowAndPlatform(t *testing.T) {
	t.Parallel()

	parentID := int64(100)
	zeroID := int64(0)

	require.Equal(t, int64(0), openAIEncryptedContentOwnerID(nil))
	require.Equal(t, int64(0), openAIEncryptedContentOwnerID(&Account{ID: 10, Platform: PlatformGrok, Type: AccountTypeAPIKey}))
	require.Equal(t, int64(0), openAIEncryptedContentOwnerID(&Account{ID: 0, Platform: PlatformOpenAI, Type: AccountTypeOAuth}))
	require.Equal(t, int64(100), openAIEncryptedContentOwnerID(&Account{ID: 100, Platform: PlatformOpenAI, Type: AccountTypeOAuth}))
	require.Equal(t, int64(100), openAIEncryptedContentOwnerID(&Account{ID: 200, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &parentID}))
	require.Equal(t, int64(201), openAIEncryptedContentOwnerID(&Account{ID: 201, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &zeroID}))
}

func TestOpenAIEncryptedContentOwnerTTL_AtLeast24h(t *testing.T) {
	t.Parallel()

	// Default config (stickyTTL = 1h < 24h) must clamp up to 24h.
	defaultSvc := &OpenAIGatewayService{}
	require.Equal(t, 24*time.Hour, defaultSvc.openAIEncryptedContentOwnerTTL())

	// Short explicit stickyTTL (e.g. 2h) must still clamp up to 24h.
	shortCfg := &config.Config{}
	shortCfg.Gateway.OpenAIWS.StickySessionTTLSeconds = int((2 * time.Hour).Seconds())
	shortSvc := &OpenAIGatewayService{cfg: shortCfg}
	require.Equal(t, 24*time.Hour, shortSvc.openAIEncryptedContentOwnerTTL())

	// Longer stickyTTL (e.g. 48h) must be preserved via max(stickyTTL, 24h).
	longCfg := &config.Config{}
	longCfg.Gateway.OpenAIWS.StickySessionTTLSeconds = int((48 * time.Hour).Seconds())
	longSvc := &OpenAIGatewayService{cfg: longCfg}
	require.Equal(t, 48*time.Hour, longSvc.openAIEncryptedContentOwnerTTL())
}

func TestCollectOpenAIResponseEncryptedContentDigestsRaw_AllShapes(t *testing.T) {
	t.Parallel()

	t.Run("direct_items", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, []string{openAIEncryptedContentDigest("c1")}, collectOpenAIResponseEncryptedContentDigestsRaw(
			[]byte(`{"type":"reasoning","id":"rs_1","encrypted_content":"c1"}`),
		))
		require.Equal(t, []string{openAIEncryptedContentDigest("c2")}, collectOpenAIResponseEncryptedContentDigestsRaw(
			[]byte(`{"type":"compaction","id":"cmp_1","encrypted_content":"c2"}`),
		))
		require.Equal(t, []string{openAIEncryptedContentDigest("c3")}, collectOpenAIResponseEncryptedContentDigestsRaw(
			[]byte(`{"type":"compaction_summary","encrypted_content":"c3"}`),
		))
		require.Nil(t, collectOpenAIResponseEncryptedContentDigestsRaw(
			[]byte(`{"type":"message","encrypted_content":"ignored"}`),
		))
	})

	t.Run("sse_output_item_done_and_completed", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, []string{openAIEncryptedContentDigest("sse-r1")}, collectOpenAIResponseEncryptedContentDigestsRaw(
			[]byte(`{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","encrypted_content":"sse-r1"}}`),
		))
		// Data frame omitting inline "type" (relies on SSE event: line).
		require.Equal(t, []string{openAIEncryptedContentDigest("sse-r2")}, collectOpenAIResponseEncryptedContentDigestsRaw(
			[]byte(`{"item":{"type":"compaction","encrypted_content":"sse-r2"}}`),
		))
		require.Equal(t, []string{
			openAIEncryptedContentDigest("done-r1"),
			openAIEncryptedContentDigest("done-c1"),
		}, collectOpenAIResponseEncryptedContentDigestsRaw(
			[]byte(`{"type":"response.completed","response":{"id":"resp_1","output":[`+
				`{"type":"reasoning","encrypted_content":"done-r1"},`+
				`{"type":"compaction","encrypted_content":"done-c1"},`+
				`{"type":"reasoning","encrypted_content":"done-r1"},`+
				`{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}}`),
		))
	})

	t.Run("non_streaming_and_compact_json", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, []string{
			openAIEncryptedContentDigest("ns-r1"),
			openAIEncryptedContentDigest("ns-c1"),
		}, collectOpenAIResponseEncryptedContentDigestsRaw(
			[]byte(`{"id":"resp_compact","object":"response.compaction","output":[`+
				`{"type":"reasoning","encrypted_content":"ns-r1"},`+
				`{"type":"compaction","encrypted_content":"ns-c1"}]}`),
		))
	})

	t.Run("ignores_echoed_input_and_non_encrypted_fast_path", func(t *testing.T) {
		t.Parallel()
		require.Nil(t, collectOpenAIResponseEncryptedContentDigestsRaw(
			[]byte(`{"type":"response.created","response":{"input":[{"type":"reasoning","encrypted_content":"echoed-old"}]}}`),
		))
		require.Nil(t, collectOpenAIResponseEncryptedContentDigestsRaw(
			[]byte(`{"type":"response.output_text.delta","delta":"hello"}`),
		))
	})
}

func TestOpenAIEncryptedContentOwnerRecorder_SingleStreamDedup(t *testing.T) {
	sharedCache := newStubEncryptedContentOwnerGatewayCache()
	svc := &OpenAIGatewayService{
		cache:              sharedCache,
		openaiWSStateStore: NewOpenAIWSStateStore(sharedCache),
	}
	accA := newOpenAIAPIKeyAccountForPreStrip(10, false)
	rec := openAIEncryptedContentOwnerRecorder{svc: svc, account: accA}

	itemDone := []byte(`{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","encrypted_content":"dup-cipher"}}`)
	completedSame := []byte(`{"type":"response.completed","response":{"id":"resp_1","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"dup-cipher"}]}}`)
	completedWithNew := []byte(`{"type":"response.completed","response":{"id":"resp_1","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"dup-cipher"},{"type":"compaction","encrypted_content":"new-comp"}]}}`)

	rec.ObserveEvent(context.Background(), "response.output_item.done", itemDone)
	rec.ObserveEvent(context.Background(), "response.completed", completedSame)
	waitOpenAIWSStateStoreEncryptedOwnerPersistForTest(svc.openaiWSStateStore)
	sharedCache.mu.Lock()
	require.Equal(t, 1, sharedCache.bindCalls, "same digest in output_item.done + response.completed must only write once")
	sharedCache.mu.Unlock()

	rec.ObserveEvent(context.Background(), "response.completed", completedWithNew)
	waitOpenAIWSStateStoreEncryptedOwnerPersistForTest(svc.openaiWSStateStore)
	sharedCache.mu.Lock()
	require.Equal(t, 2, sharedCache.bindCalls)
	require.Equal(t, []string{openAIEncryptedContentDigest("new-comp")}, sharedCache.lastBindArgs)
	sharedCache.mu.Unlock()
}

type shadowLookupAccountRepo struct {
	AccountRepository
	accounts map[int64]*Account
}

func (r *shadowLookupAccountRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	if acc, ok := r.accounts[id]; ok {
		return acc, nil
	}
	return nil, ErrAccountNotFound
}

func TestProactiveEncryptedContentPreStrip_EndToEndHTTPStandard(t *testing.T) {
	sharedCache := newStubEncryptedContentOwnerGatewayCache()
	stateStore := NewOpenAIWSStateStore(sharedCache)

	accA := newOpenAIAPIKeyAccountForPreStrip(10, false)
	accB := newOpenAIAPIKeyAccountForPreStrip(20, false)

	upstream := &encryptedPreStripMockUpstream{}
	svc := &OpenAIGatewayService{
		cfg:                &config.Config{},
		cache:              sharedCache,
		openaiWSStateStore: stateStore,
		httpUpstream:       upstream,
	}

	// Step 1: Account A issues reasoning + compaction encrypted_content over SSE.
	sseFromA := "" +
		"event: response.output_item.done\n" +
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"reasoning\",\"id\":\"rs_a1\",\"encrypted_content\":\"cipher-from-A-reasoning\"}}\n\n" +
		"event: response.output_item.done\n" +
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"compaction\",\"id\":\"cmp_a1\",\"encrypted_content\":\"cipher-from-A-compaction\"}}\n\n" +
		"event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_a1\",\"status\":\"completed\",\"output\":[{\"type\":\"reasoning\",\"id\":\"rs_a1\",\"encrypted_content\":\"cipher-from-A-reasoning\"},{\"type\":\"compaction\",\"id\":\"cmp_a1\",\"encrypted_content\":\"cipher-from-A-compaction\"},{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n"

	upstream.handler = func(_ *http.Request, _ []byte, accountID int64) (*http.Response, error) {
		require.Equal(t, int64(10), accountID)
		return makeSSEHTTPResponse(http.StatusOK, sseFromA), nil
	}
	req1Body := []byte(`{"model":"gpt-5.4","stream":true,"input":[{"type":"message","role":"user","content":"turn 1"}]}`)
	c1, _ := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/responses", req1Body)
	_, err := svc.Forward(context.Background(), c1, accA, req1Body)
	require.NoError(t, err)

	// Confirm both digests are bound to Account A (10) in both L1 and shared Redis cache.
	dReasoning := openAIEncryptedContentDigest("cipher-from-A-reasoning")
	dCompaction := openAIEncryptedContentDigest("cipher-from-A-compaction")
	require.Equal(t, map[string]int64{dReasoning: 10, dCompaction: 10}, stateStore.GetEncryptedContentOwners(context.Background(), []string{dReasoning, dCompaction}))

	// Step 2: Turn 2 switches to Account B carrying Account A's reasoning + compaction + normal messages.
	// Account B strictly rejects any encrypted_content with 400 -> proves zero-400 proactive pre-strip!
	immutableTurn2Body := []byte(`{"model":"gpt-5.4","stream":false,"input":[` +
		`{"type":"message","role":"user","content":"keep me 1"},` +
		`{"type":"reasoning","id":"rs_a1","encrypted_content":"cipher-from-A-reasoning","summary":[{"type":"summary_text","text":"sum"}]},` +
		`{"type":"compaction","id":"cmp_a1","encrypted_content":"cipher-from-A-compaction"},` +
		`{"type":"message","role":"user","content":"keep me 2"}` +
		`]}`)
	immutableSnapshot := string(immutableTurn2Body)

	upstream.mu.Lock()
	upstream.bodies = nil
	upstream.calls = 0
	upstream.mu.Unlock()
	upstream.handler = func(_ *http.Request, body []byte, accountID int64) (*http.Response, error) {
		require.Equal(t, int64(20), accountID)
		if bytes.Contains(body, []byte("encrypted_content")) {
			return makeJSONHTTPResponse(http.StatusBadRequest, `{"error":{"code":"invalid_encrypted_content","message":"cannot decrypt"}}`), nil
		}
		return makeJSONHTTPResponse(http.StatusOK, `{"id":"resp_b1","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok from B"}]}],"usage":{"input_tokens":12,"output_tokens":4}}`), nil
	}

	c2, rec2 := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/responses", immutableTurn2Body)
	_, err = svc.Forward(context.Background(), c2, accB, immutableTurn2Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec2.Code)

	upstream.mu.Lock()
	require.Equal(t, 1, upstream.calls, "must succeed on first attempt with zero 400 retries")
	sentToB := upstream.bodies[0]
	upstream.mu.Unlock()

	require.NotContains(t, string(sentToB), "cipher-from-A-reasoning")
	require.NotContains(t, string(sentToB), "cipher-from-A-compaction")
	require.NotContains(t, string(sentToB), "encrypted_content")
	require.Equal(t, "keep me 1", gjson.GetBytes(sentToB, "input.0.content").String())
	require.Equal(t, "reasoning", gjson.GetBytes(sentToB, "input.1.type").String())
	require.Equal(t, "keep me 2", gjson.GetBytes(sentToB, "input.2.content").String())
	require.Equal(t, int64(3), gjson.GetBytes(sentToB, "input.#").Int(), "compaction item must be removed while keeping reasoning skeleton and messages")

	// Immutability & no-blacklist invariants.
	require.Equal(t, immutableSnapshot, string(immutableTurn2Body), "caller canonical body must never be mutated")
	require.False(t, stateStore.HasAnySessionInvalidEncryptedContent(), "proactive foreign strip must never populate session blacklist")

	snap := svc.SnapshotOpenAISessionContinuityMetrics()
	require.Equal(t, int64(1), snap.ProactiveEncryptedStripEventsTotal)
	require.Equal(t, int64(2), snap.ProactiveEncryptedStripItemsTotal)
	require.Equal(t, int64(0), snap.ReactiveEncryptedStripEventsTotal)
	require.Equal(t, int64(0), snap.ReactiveEncryptedStripItemsTotal)
	require.Equal(t, int64(1), snap.EncryptedStripEventsTotal)
	require.Equal(t, int64(2), snap.EncryptedStripItemsTotal)

	// Step 3: Sending the exact same payload back to Account A preserves both ciphertexts intact.
	upstream.mu.Lock()
	upstream.bodies = nil
	upstream.calls = 0
	upstream.mu.Unlock()
	upstream.handler = func(_ *http.Request, _ []byte, accountID int64) (*http.Response, error) {
		require.Equal(t, int64(10), accountID)
		return makeJSONHTTPResponse(http.StatusOK, `{"id":"resp_a2","object":"response","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2}}`), nil
	}
	c3, _ := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/responses", immutableTurn2Body)
	_, err = svc.Forward(context.Background(), c3, accA, immutableTurn2Body)
	require.NoError(t, err)
	upstream.mu.Lock()
	require.Equal(t, 1, upstream.calls)
	sentBackToA := upstream.bodies[0]
	upstream.mu.Unlock()
	require.Contains(t, string(sentBackToA), "cipher-from-A-reasoning")
	require.Contains(t, string(sentBackToA), "cipher-from-A-compaction")

	// Step 4: Shadow account sharing OAuth parent's canonical credential principal must NOT strip parent's ciphertexts.
	parentOAuthID := int64(100)
	parentOAuth := &Account{
		ID:          parentOAuthID,
		Name:        "openai-oauth-parent-100",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":       "oauth-parent-token",
			"chatgpt_account_id": "acct_parent_100",
			"expires_at":         time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	shadowOfParent := &Account{
		ID:              200,
		Name:            "openai-spark-shadow-200",
		Platform:        PlatformOpenAI,
		Type:            AccountTypeOAuth,
		Status:          StatusActive,
		Schedulable:     true,
		ParentAccountID: &parentOAuthID,
	}
	svc.accountRepo = &shadowLookupAccountRepo{
		accounts: map[int64]*Account{parentOAuthID: parentOAuth},
	}
	stateStore.BindEncryptedContentOwners(
		context.Background(),
		[]string{openAIEncryptedContentDigest("cipher-from-oauth-parent-100")},
		openAIEncryptedContentOwnerID(parentOAuth),
		time.Hour,
	)
	shadowReqBody := []byte(`{"model":"gpt-5.4","stream":true,"input":[` +
		`{"type":"reasoning","id":"rs_p100","encrypted_content":"cipher-from-oauth-parent-100"},` +
		`{"type":"message","role":"user","content":"shadow turn"}]}`)

	upstream.mu.Lock()
	upstream.bodies = nil
	upstream.calls = 0
	upstream.mu.Unlock()
	upstream.handler = func(_ *http.Request, _ []byte, accountID int64) (*http.Response, error) {
		require.Equal(t, parentOAuthID, accountID, "shadow transport resolves to parent credential account")
		sse := "event: response.completed\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_shadow\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n"
		return makeSSEHTTPResponse(http.StatusOK, sse), nil
	}
	cShadow, _ := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/responses", shadowReqBody)
	_, err = svc.Forward(context.Background(), cShadow, shadowOfParent, shadowReqBody)
	require.NoError(t, err)
	upstream.mu.Lock()
	require.Equal(t, 1, upstream.calls)
	sentToShadow := upstream.bodies[0]
	upstream.mu.Unlock()
	require.Contains(t, string(sentToShadow), "cipher-from-oauth-parent-100", "shadow account sharing parent OAuth credential must preserve parent's ciphertext")

	// Also verify parent -> unrelated account B DOES strip parent's ciphertext.
	strippedForB, strippedCountForB, stripErr := svc.stripForeignOpenAIEncryptedContentRaw(context.Background(), accB, shadowReqBody)
	require.NoError(t, stripErr)
	require.Equal(t, 1, strippedCountForB)
	require.NotContains(t, string(strippedForB), "cipher-from-oauth-parent-100")

	// Step 5: Unknown ciphertext (ownerID == 0) must pass through untouched (fail-open).
	unknownBody := []byte(`{"model":"gpt-5.4","stream":false,"input":[{"type":"reasoning","id":"rs_unk","encrypted_content":"never-seen-before"}]}`)
	upstream.mu.Lock()
	upstream.bodies = nil
	upstream.calls = 0
	upstream.mu.Unlock()
	upstream.handler = func(_ *http.Request, _ []byte, accountID int64) (*http.Response, error) {
		require.Equal(t, int64(20), accountID)
		return makeJSONHTTPResponse(http.StatusOK, `{"id":"resp_unk","object":"response","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2}}`), nil
	}
	cUnk, _ := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/responses", unknownBody)
	_, err = svc.Forward(context.Background(), cUnk, accB, unknownBody)
	require.NoError(t, err)
	upstream.mu.Lock()
	require.Contains(t, string(upstream.bodies[0]), "never-seen-before")
	upstream.mu.Unlock()
}

func TestProactiveEncryptedContentPreStrip_EndToEndPassthroughAndCompact(t *testing.T) {
	sharedCache := newStubEncryptedContentOwnerGatewayCache()
	stateStore := NewOpenAIWSStateStore(sharedCache)
	upstream := &encryptedPreStripMockUpstream{}
	svc := &OpenAIGatewayService{
		cfg:                &config.Config{},
		cache:              sharedCache,
		openaiWSStateStore: stateStore,
		httpUpstream:       upstream,
	}

	accA := newOpenAIAPIKeyAccountForPreStrip(30, true)
	accB := newOpenAIAPIKeyAccountForPreStrip(40, true)

	// 1. Account A (passthrough) serves non-streaming /v1/responses/compact JSON issuing compaction ciphertext.
	upstream.handler = func(_ *http.Request, _ []byte, accountID int64) (*http.Response, error) {
		require.Equal(t, int64(30), accountID)
		return makeJSONHTTPResponse(http.StatusOK, `{"id":"resp_cmp_30","object":"response.compaction","output":[{"type":"compaction","id":"cmp_30","encrypted_content":"pt-compact-30"}],"usage":{"input_tokens":100,"output_tokens":20}}`), nil
	}
	compactReq := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":"compact me"}]}`)
	cCompact, _ := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/responses/compact", compactReq)
	_, err := svc.Forward(context.Background(), cCompact, accA, compactReq)
	require.NoError(t, err)

	// 2. Account A (passthrough) serves SSE stream issuing reasoning ciphertext.
	upstream.handler = func(_ *http.Request, _ []byte, accountID int64) (*http.Response, error) {
		require.Equal(t, int64(30), accountID)
		sse := "event: response.completed\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_pt_30\",\"status\":\"completed\",\"output\":[{\"type\":\"reasoning\",\"id\":\"rs_30\",\"encrypted_content\":\"pt-reason-30\"},{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hi\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n"
		return makeSSEHTTPResponse(http.StatusOK, sse), nil
	}
	sseReq := []byte(`{"model":"gpt-5.4","stream":true,"input":[{"type":"message","role":"user","content":"hi"}]}`)
	cSSE, _ := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/responses", sseReq)
	_, err = svc.Forward(context.Background(), cSSE, accA, sseReq)
	require.NoError(t, err)

	// 3. Switch to Account B (passthrough) carrying both ciphertexts -> zero-400 pre-strip!
	turn2 := []byte(`{"model":"gpt-5.4","stream":false,"input":[` +
		`{"type":"compaction","id":"cmp_30","encrypted_content":"pt-compact-30"},` +
		`{"type":"reasoning","id":"rs_30","encrypted_content":"pt-reason-30"},` +
		`{"type":"message","role":"user","content":"continue on B"}]}`)
	origCopy := string(turn2)

	upstream.mu.Lock()
	upstream.bodies = nil
	upstream.calls = 0
	upstream.mu.Unlock()
	upstream.handler = func(_ *http.Request, body []byte, accountID int64) (*http.Response, error) {
		require.Equal(t, int64(40), accountID)
		require.NotContains(t, string(body), "encrypted_content", "passthrough path must pre-strip foreign ciphertexts")
		return makeJSONHTTPResponse(http.StatusOK, `{"id":"resp_pt_40","object":"response","status":"completed","output":[],"usage":{"input_tokens":8,"output_tokens":2}}`), nil
	}
	cB, recB := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/responses", turn2)
	_, err = svc.Forward(context.Background(), cB, accB, turn2)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recB.Code)
	require.Equal(t, origCopy, string(turn2), "caller passthrough body must remain immutable")

	upstream.mu.Lock()
	require.Equal(t, 1, upstream.calls)
	require.Contains(t, string(upstream.bodies[0]), "continue on B")
	upstream.mu.Unlock()

	snap := svc.SnapshotOpenAISessionContinuityMetrics()
	require.Equal(t, int64(1), snap.ProactiveEncryptedStripEventsTotal)
	require.Equal(t, int64(2), snap.ProactiveEncryptedStripItemsTotal)
}

func TestProactiveEncryptedContentPreStrip_MixedForeignAndUnknownReactive400UpdatesLineageEntryBody(t *testing.T) {
	stateStore := NewOpenAIWSStateStore(nil)
	upstream := &encryptedPreStripMockUpstream{}
	svc := &OpenAIGatewayService{
		cfg:                &config.Config{},
		openaiWSStateStore: stateStore,
		httpUpstream:       upstream,
	}

	accA := newOpenAIAPIKeyAccountForPreStrip(11, false)
	accB := newOpenAIAPIKeyAccountForPreStrip(22, false)

	// Bind cipher-A to Account A; cipher-unknown remains unregistered (ownerID == 0).
	dA := openAIEncryptedContentDigest("cipher-A")
	dUnknown := openAIEncryptedContentDigest("cipher-unknown")
	stateStore.BindEncryptedContentOwners(context.Background(), []string{dA}, openAIEncryptedContentOwnerID(accA), time.Hour)

	attempt := 0
	upstream.handler = func(_ *http.Request, body []byte, accountID int64) (*http.Response, error) {
		require.Equal(t, int64(22), accountID)
		attempt++
		if attempt == 1 {
			// Proactive strip must have already removed cipher-A, while fail-open kept cipher-unknown.
			require.NotContains(t, string(body), "cipher-A")
			require.Contains(t, string(body), "cipher-unknown")
			return makeJSONHTTPResponse(http.StatusBadRequest, `{"error":{"code":"invalid_encrypted_content","message":"cannot decrypt unknown"}}`), nil
		}
		require.NotContains(t, string(body), "encrypted_content")
		return makeJSONHTTPResponse(http.StatusOK, `{"id":"resp_retry_ok","object":"response","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2}}`), nil
	}

	reqBody := []byte(`{"model":"gpt-5.4","stream":false,"input":[` +
		`{"type":"reasoning","id":"rs_a","encrypted_content":"cipher-A"},` +
		`{"type":"reasoning","id":"rs_u","encrypted_content":"cipher-unknown"},` +
		`{"type":"message","role":"user","content":"hello"}]}`)
	c, _ := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/responses", reqBody)
	_, err := svc.Forward(context.Background(), c, accB, reqBody)
	require.NoError(t, err)
	require.Equal(t, 2, attempt)

	// Because lineageEntryBody was synced after proactive pre-strip, reactive 400 must only blacklist dUnknown, NOT dA!
	sessionHash := svc.GenerateSessionHash(c, reqBody)
	blacklisted := stateStore.GetSessionInvalidEncryptedContentDigests(0, sessionHash)
	require.Contains(t, blacklisted, dUnknown)
	require.NotContains(t, blacklisted, dA, "proactively stripped foreign digest must not be blacklisted by later reactive 400")

	snap := svc.SnapshotOpenAISessionContinuityMetrics()
	require.Equal(t, int64(1), snap.ProactiveEncryptedStripEventsTotal)
	require.Equal(t, int64(1), snap.ProactiveEncryptedStripItemsTotal)
	require.Equal(t, int64(1), snap.ReactiveEncryptedStripEventsTotal)
	require.Equal(t, int64(1), snap.ReactiveEncryptedStripItemsTotal)
	require.Equal(t, int64(2), snap.EncryptedStripEventsTotal)
	require.Equal(t, int64(2), snap.EncryptedStripItemsTotal)
}

func TestProactiveEncryptedContentPreStrip_WSHTTPBridgeAndReplayItems(t *testing.T) {
	sharedCache := newStubEncryptedContentOwnerGatewayCache()
	stateStore := NewOpenAIWSStateStore(sharedCache)
	upstream := &encryptedPreStripMockUpstream{}
	svc := &OpenAIGatewayService{
		cfg:                &config.Config{},
		cache:              sharedCache,
		openaiWSStateStore: stateStore,
		httpUpstream:       upstream,
	}

	accA := newOpenAIAPIKeyAccountForPreStrip(50, false)
	accB := newOpenAIAPIKeyAccountForPreStrip(60, false)

	// 1. WS HTTP bridge turn on Account A emits reasoning + compaction encrypted_content -> auto-bound to A.
	bridgeSSE := "" +
		"event: response.output_item.done\n" +
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"reasoning\",\"id\":\"rs_ws1\",\"encrypted_content\":\"ws-cipher-A-1\"}}\n\n" +
		"event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ws1\",\"status\":\"completed\",\"output\":[{\"type\":\"reasoning\",\"id\":\"rs_ws1\",\"encrypted_content\":\"ws-cipher-A-1\"},{\"type\":\"compaction\",\"id\":\"cmp_ws1\",\"encrypted_content\":\"ws-cipher-A-2\"}],\"usage\":{\"input_tokens\":5,\"output_tokens\":3}}}\n\n"
	upstream.handler = func(_ *http.Request, _ []byte, _ int64) (*http.Response, error) {
		return makeSSEHTTPResponse(http.StatusOK, bridgeSSE), nil
	}

	turnPayload := []byte(`{"type":"response.create","model":"gpt-5.4","input":[{"type":"message","role":"user","content":"ws hi"}]}`)
	c, _ := newOpenAIGinContextForPreStrip(http.MethodGet, "/v1/responses", nil)
	var clientEvents [][]byte
	_, err := svc.proxyOpenAIWSHTTPBridgeTurn(
		context.Background(), c, accA, "sk-test-50", turnPayload, len(turnPayload),
		"gpt-5.4", "", "", "", "", 1, nil,
		func(msg []byte) error {
			clientEvents = append(clientEvents, append([]byte(nil), msg...))
			return nil
		},
	)
	require.NoError(t, err)
	require.NotEmpty(t, clientEvents)

	d1 := openAIEncryptedContentDigest("ws-cipher-A-1")
	d2 := openAIEncryptedContentDigest("ws-cipher-A-2")
	require.Equal(t, map[string]int64{d1: 50, d2: 50}, stateStore.GetEncryptedContentOwners(context.Background(), []string{d1, d2}))

	// 2. Replay items helper targeting Account B strips A's ciphertexts, preserves unknown & messages, does not mutate originals.
	itemForeignReasoning := json.RawMessage(`{"type":"reasoning","id":"rs_ws1","encrypted_content":"ws-cipher-A-1"}`)
	itemForeignCompaction := json.RawMessage(`{"type":"compaction","id":"cmp_ws1","encrypted_content":"ws-cipher-A-2"}`)
	itemUnknownReasoning := json.RawMessage(`{"type":"reasoning","id":"rs_unk","encrypted_content":"ws-unknown"}`)
	itemPlainMsg := json.RawMessage(`{"type":"message","role":"user","content":"still here"}`)
	replayItems := []json.RawMessage{itemForeignReasoning, itemForeignCompaction, itemUnknownReasoning, itemPlainMsg}

	// Same account A keeps original slice untouched.
	sameNext, sameStripped := svc.stripForeignOpenAIEncryptedContentFromReplayItems(context.Background(), accA, replayItems)
	require.Zero(t, sameStripped)
	require.Same(t, &replayItems[0][0], &sameNext[0][0])

	// Foreign account B proactively strips both A items and records metrics.
	foreignNext, foreignStripped := svc.stripForeignOpenAIEncryptedContentFromReplayItems(context.Background(), accB, replayItems)
	require.Equal(t, 2, foreignStripped)
	require.Len(t, foreignNext, 3, "compaction deleted, reasoning stripped, unknown + plain preserved")
	require.NotContains(t, string(foreignNext[0]), "encrypted_content")
	require.Contains(t, string(foreignNext[1]), "ws-unknown")
	require.Same(t, &itemUnknownReasoning[0], &foreignNext[1][0])
	require.Same(t, &itemPlainMsg[0], &foreignNext[2][0])
	require.Contains(t, string(itemForeignReasoning), "ws-cipher-A-1", "original replay item bytes must stay immutable")

	snap := svc.SnapshotOpenAISessionContinuityMetrics()
	require.Equal(t, int64(1), snap.ProactiveEncryptedStripEventsTotal)
	require.Equal(t, int64(2), snap.ProactiveEncryptedStripItemsTotal)
}

func TestProactiveEncryptedContentPreStrip_CursorChatCompletionsResponsesShape(t *testing.T) {
	stateStore := NewOpenAIWSStateStore(nil)
	upstream := &encryptedPreStripMockUpstream{}
	svc := &OpenAIGatewayService{
		cfg:                &config.Config{},
		openaiWSStateStore: stateStore,
		httpUpstream:       upstream,
	}

	accA := newOpenAIAPIKeyAccountForPreStrip(70, false)
	accB := newOpenAIAPIKeyAccountForPreStrip(80, false)
	accB.Extra = map[string]any{"openai_responses_supported": true}

	stateStore.BindEncryptedContentOwners(
		context.Background(),
		[]string{openAIEncryptedContentDigest("cursor-cipher-from-A")},
		openAIEncryptedContentOwnerID(accA),
		time.Hour,
	)

	upstream.handler = func(_ *http.Request, body []byte, accountID int64) (*http.Response, error) {
		require.Equal(t, int64(80), accountID)
		require.NotContains(t, string(body), "cursor-cipher-from-A")
		require.NotContains(t, string(body), "encrypted_content")
		require.Contains(t, string(body), "hello cursor")
		sse := "event: response.completed\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_cur_80\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n"
		return makeSSEHTTPResponse(http.StatusOK, sse), nil
	}

	cursorBody := []byte(`{"model":"gpt-5.4","stream":false,"input":[` +
		`{"type":"reasoning","id":"rs_cur","encrypted_content":"cursor-cipher-from-A"},` +
		`{"type":"message","role":"user","content":"hello cursor"}]}`)
	origSnapshot := string(cursorBody)

	c, rec := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/chat/completions", cursorBody)
	_, err := svc.forwardAsChatCompletions(context.Background(), c, accB, cursorBody, "", "", false)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, origSnapshot, string(cursorBody), "original cursor body must remain immutable")

	snap := svc.SnapshotOpenAISessionContinuityMetrics()
	require.Equal(t, int64(1), snap.ProactiveEncryptedStripEventsTotal)
	require.Equal(t, int64(1), snap.ProactiveEncryptedStripItemsTotal)
}

func TestOpenAIEncryptedContentOwnerRecorder_OutputItemAddedCompactionAndReset(t *testing.T) {
	// L-2: 仅在 response.output_item.added 中出现的 compaction 项必须正确提取并登记归属。
	addedCompaction := []byte(`{"type":"response.output_item.added","output_index":0,"item":{"type":"compaction","id":"cmp_added_1","encrypted_content":"added-only-compaction-cipher"}}`)
	expectedDigest := openAIEncryptedContentDigest("added-only-compaction-cipher")
	require.Equal(t, []string{expectedDigest}, collectOpenAIResponseEncryptedContentDigestsRaw(addedCompaction))

	sharedCache := newStubEncryptedContentOwnerGatewayCache()
	stateStore := NewOpenAIWSStateStore(sharedCache)
	svc := &OpenAIGatewayService{
		cache:              sharedCache,
		openaiWSStateStore: stateStore,
	}
	accA := newOpenAIAPIKeyAccountForPreStrip(91, false)
	rec := openAIEncryptedContentOwnerRecorder{svc: svc, account: accA}

	rec.ObserveEvent(context.Background(), "response.output_item.added", addedCompaction)
	waitOpenAIWSStateStoreEncryptedOwnerPersistForTest(stateStore)
	require.Equal(t, map[string]int64{expectedDigest: 91}, stateStore.GetEncryptedContentOwners(context.Background(), []string{expectedDigest}))
	sharedCache.mu.Lock()
	require.Equal(t, 1, sharedCache.bindCalls)
	sharedCache.mu.Unlock()

	// 同 turn 再次遇到同一 digest 会去重；调用 Reset()（模拟 WSv2 passthrough 终态重置）后 seen 清空，
	// 防止超长连接 map 单调增长，且后续新 turn 可重新登记。
	rec.ObserveEvent(context.Background(), "response.output_item.done", []byte(`{"type":"response.output_item.done","item":{"type":"compaction","id":"cmp_added_1","encrypted_content":"added-only-compaction-cipher"}}`))
	waitOpenAIWSStateStoreEncryptedOwnerPersistForTest(stateStore)
	sharedCache.mu.Lock()
	require.Equal(t, 1, sharedCache.bindCalls)
	sharedCache.mu.Unlock()

	rec.Reset()
	require.Nil(t, rec.seen)

	rec.ObserveEvent(context.Background(), "response.output_item.added", addedCompaction)
	waitOpenAIWSStateStoreEncryptedOwnerPersistForTest(stateStore)
	sharedCache.mu.Lock()
	require.Equal(t, 2, sharedCache.bindCalls)
	sharedCache.mu.Unlock()
}

func TestProactiveEncryptedContentPreStrip_80TurnsColdL1CrossReplica(t *testing.T) {
	// H-2: 80 轮跨副本冷 L1 切号必须 100% 主动预剥离全部 80 条外号密文，0 撞 400，且绝不污染全局会话黑名单。
	sharedCache := newStubEncryptedContentOwnerGatewayCache()
	replicaAStore := NewOpenAIWSStateStore(sharedCache)
	replicaBStore := NewOpenAIWSStateStore(sharedCache)

	accA := newOpenAIAPIKeyAccountForPreStrip(101, false)
	accB := newOpenAIAPIKeyAccountForPreStrip(102, false)

	upstreamA := &encryptedPreStripMockUpstream{}
	svcReplicaA := &OpenAIGatewayService{
		cfg:                &config.Config{},
		cache:              sharedCache,
		openaiWSStateStore: replicaAStore,
		httpUpstream:       upstreamA,
	}

	const turns = 80
	inputItems := make([]string, 0, turns+1)
	for i := 0; i < turns; i++ {
		cipher := fmt.Sprintf("cipher-80-turn-%03d", i)
		itemType := "reasoning"
		if i%10 == 9 {
			itemType = "compaction"
		}
		respJSON := fmt.Sprintf(
			`{"id":"resp_a_%03d","object":"response","status":"completed","output":[{"type":%q,"id":"item_%03d","encrypted_content":%q}],"usage":{"input_tokens":5,"output_tokens":2}}`,
			i, itemType, i, cipher,
		)
		upstreamA.handler = func(_ *http.Request, _ []byte, accountID int64) (*http.Response, error) {
			require.Equal(t, int64(101), accountID)
			return makeJSONHTTPResponse(http.StatusOK, respJSON), nil
		}
		turnReq := []byte(fmt.Sprintf(`{"model":"gpt-5.4","stream":false,"input":[{"type":"message","role":"user","content":"turn %d"}]}`, i))
		cA, _ := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/responses", turnReq)
		_, err := svcReplicaA.Forward(context.Background(), cA, accA, turnReq)
		require.NoError(t, err)

		if itemType == "reasoning" {
			inputItems = append(inputItems, fmt.Sprintf(`{"type":"reasoning","id":"item_%03d","encrypted_content":%q,"summary":[{"type":"summary_text","text":"s%d"}]}`, i, cipher, i))
		} else {
			inputItems = append(inputItems, fmt.Sprintf(`{"type":"compaction","id":"item_%03d","encrypted_content":%q}`, i, cipher))
		}
	}
	waitOpenAIWSStateStoreEncryptedOwnerPersistForTest(replicaAStore)
	inputItems = append(inputItems, `{"type":"message","role":"user","content":"turn 81 after failover"}`)

	// Replica B 冷 L1 切到 Account B，一次性携带全部 80 条历史密文。
	// Account B 对任何残留 encrypted_content 直接返 400。
	upstreamB := &encryptedPreStripMockUpstream{}
	upstreamB.handler = func(_ *http.Request, body []byte, accountID int64) (*http.Response, error) {
		require.Equal(t, int64(102), accountID)
		if bytes.Contains(body, []byte("encrypted_content")) {
			return makeJSONHTTPResponse(http.StatusBadRequest, `{"error":{"code":"invalid_encrypted_content","message":"foreign ciphertext leaked"}}`), nil
		}
		return makeJSONHTTPResponse(http.StatusOK, `{"id":"resp_b_81","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok-81"}]}],"usage":{"input_tokens":20,"output_tokens":5}}`), nil
	}
	svcReplicaB := &OpenAIGatewayService{
		cfg:                &config.Config{},
		cache:              sharedCache,
		openaiWSStateStore: replicaBStore,
		httpUpstream:       upstreamB,
	}

	req81Body := []byte(`{"model":"gpt-5.4","stream":false,"input":[` + strings.Join(inputItems, ",") + `]}`)
	cB, recB := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/responses", req81Body)
	_, err := svcReplicaB.Forward(context.Background(), cB, accB, req81Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recB.Code)

	upstreamB.mu.Lock()
	require.Equal(t, 1, upstreamB.calls, "all 80 foreign ciphertexts must be proactively pre-stripped on cold L1 with zero 400s")
	require.NotContains(t, string(upstreamB.bodies[0]), "encrypted_content")
	require.Contains(t, string(upstreamB.bodies[0]), "turn 81 after failover")
	upstreamB.mu.Unlock()

	require.False(t, replicaBStore.HasAnySessionInvalidEncryptedContent(), "proactive pre-strip must never pollute session invalid blacklist")
	snap := svcReplicaB.SnapshotOpenAISessionContinuityMetrics()
	require.Equal(t, int64(1), snap.ProactiveEncryptedStripEventsTotal)
	require.Equal(t, int64(turns), snap.ProactiveEncryptedStripItemsTotal)
	require.Equal(t, int64(0), snap.ReactiveEncryptedStripEventsTotal)
	require.Equal(t, int64(turns), snap.EncryptedStripItemsTotal)
}

func TestProactiveEncryptedContentPreStrip_WSTurnCombinesPayloadAndReplayMetrics(t *testing.T) {
	// L-3: WS 单回合当前帧与主 replay 序列同时剥离不同外号密文时，精确合并累计 items，
	// 镜像副本（failover mirror）同步剥离但不重复计指标，仅记录 1 次 proactive strip 事件。
	stateStore := NewOpenAIWSStateStore(nil)
	svc := &OpenAIGatewayService{openaiWSStateStore: stateStore}
	accA := newOpenAIAPIKeyAccountForPreStrip(111, false)
	accB := newOpenAIAPIKeyAccountForPreStrip(112, false)

	stateStore.BindEncryptedContentOwners(
		context.Background(),
		[]string{
			openAIEncryptedContentDigest("cur-foreign-1"),
			openAIEncryptedContentDigest("replay-foreign-1"),
			openAIEncryptedContentDigest("replay-foreign-2"),
		},
		openAIEncryptedContentOwnerID(accA),
		time.Hour,
	)

	currentPayload := []byte(`{"type":"response.create","model":"gpt-5.4","input":[` +
		`{"type":"reasoning","id":"rs_cur","encrypted_content":"cur-foreign-1"},` +
		`{"type":"message","role":"user","content":"next"}]}`)
	replayItems := []json.RawMessage{
		json.RawMessage(`{"type":"reasoning","id":"rs_r1","encrypted_content":"replay-foreign-1"}`),
		json.RawMessage(`{"type":"compaction","id":"cmp_r2","encrypted_content":"replay-foreign-2"}`),
		json.RawMessage(`{"type":"message","role":"user","content":"turn 1"}`),
	}
	failoverMirror := []json.RawMessage{
		json.RawMessage(`{"type":"reasoning","id":"rs_r1","encrypted_content":"replay-foreign-1"}`),
		json.RawMessage(`{"type":"compaction","id":"cmp_r2","encrypted_content":"replay-foreign-2"}`),
		json.RawMessage(`{"type":"message","role":"assistant","content":"ok"}`),
	}

	nextPayload, nextReplay, nextMirror, totalStripped := svc.stripForeignOpenAIEncryptedContentForWSTurn(
		context.Background(),
		accB,
		currentPayload,
		"ingress_ws_http_bridge_proactive_foreign_encrypted_strip",
		2,
		replayItems,
		true,
		failoverMirror,
		true,
	)

	require.Equal(t, 3, totalStripped, "1 item in current payload + 2 items in primary replay sequence")
	require.NotContains(t, string(nextPayload), "cur-foreign-1")
	require.Len(t, nextReplay, 2)
	require.NotContains(t, string(nextReplay[0]), "replay-foreign-1")
	require.Len(t, nextMirror, 2)
	require.NotContains(t, string(nextMirror[0]), "replay-foreign-1")

	snap := svc.SnapshotOpenAISessionContinuityMetrics()
	require.Equal(t, int64(1), snap.ProactiveEncryptedStripEventsTotal, "must record exactly one event for the combined turn")
	require.Equal(t, int64(3), snap.ProactiveEncryptedStripItemsTotal, "must count 1+2=3 items without double-counting failover mirror")
	require.Equal(t, int64(1), snap.EncryptedStripEventsTotal)
	require.Equal(t, int64(3), snap.EncryptedStripItemsTotal)
}

func TestProactiveEncryptedContentPreStrip_EndToEndAnthropicMessages(t *testing.T) {
	// M-4: /v1/messages (ForwardAsAnthropic) 流式与非流式双路径：
	// Account A 签发 reasoning encrypted_content（映射为 thinking.signature）->
	// 切到 Account B 时主动预剥离他号密文并计入 proactive strip 指标 ->
	// 切回 Account A 时完整保留。
	for _, tc := range []struct {
		name         string
		clientStream bool
		cipher       string
	}{
		{name: "streaming", clientStream: true, cipher: "anthropic-cipher-stream-A"},
		{name: "buffered_non_streaming", clientStream: false, cipher: "anthropic-cipher-buffered-A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sharedCache := newStubEncryptedContentOwnerGatewayCache()
			stateStore := NewOpenAIWSStateStore(sharedCache)
			upstream := &encryptedPreStripMockUpstream{}
			svc := &OpenAIGatewayService{
				cfg:                &config.Config{},
				cache:              sharedCache,
				openaiWSStateStore: stateStore,
				httpUpstream:       upstream,
			}

			accA := newOpenAIAPIKeyAccountForPreStrip(150, false)
			accA.Extra = map[string]any{"openai_responses_supported": true}
			accB := newOpenAIAPIKeyAccountForPreStrip(160, false)
			accB.Extra = map[string]any{"openai_responses_supported": true}

			// Step 1: Account A issues reasoning encrypted_content via /v1/messages.
			sseFromA := "" +
				"event: response.output_item.added\n" +
				"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_m1\"}}\n\n" +
				"event: response.reasoning_summary_text.delta\n" +
				"data: {\"type\":\"response.reasoning_summary_text.delta\",\"output_index\":0,\"summary_index\":0,\"delta\":\"plan\"}\n\n" +
				"event: response.reasoning_summary_text.done\n" +
				"data: {\"type\":\"response.reasoning_summary_text.done\",\"output_index\":0,\"summary_index\":0,\"text\":\"plan\"}\n\n" +
				"event: response.output_item.done\n" +
				fmt.Sprintf("data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_m1\",\"status\":\"completed\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"plan\"}],\"encrypted_content\":%q}}\n\n", tc.cipher) +
				"event: response.completed\n" +
				fmt.Sprintf("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_m1\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[{\"type\":\"reasoning\",\"id\":\"rs_m1\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"plan\"}],\"encrypted_content\":%q},{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n", tc.cipher)

			upstream.handler = func(_ *http.Request, _ []byte, accountID int64) (*http.Response, error) {
				require.Equal(t, int64(150), accountID)
				return makeSSEHTTPResponse(http.StatusOK, sseFromA), nil
			}
			req1 := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","max_tokens":1024,"stream":%v,"messages":[{"role":"user","content":"first question"}]}`, tc.clientStream))
			c1, rec1 := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/messages", req1)
			_, err := svc.ForwardAsAnthropic(context.Background(), c1, accA, req1, "", "gpt-5.4")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec1.Code)
			require.Contains(t, rec1.Body.String(), tc.cipher, "Anthropic client must receive thinking.signature mapped from encrypted_content")

			digest := openAIEncryptedContentDigest(tc.cipher)
			require.Equal(t, map[string]int64{digest: 150}, stateStore.GetEncryptedContentOwners(context.Background(), []string{digest}))

			// Step 2: Turn 2 switches to Account B carrying thinking.signature -> must proactively pre-strip before upstream send.
			req2 := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","max_tokens":1024,"stream":%v,"messages":[`+
				`{"role":"user","content":"first question"},`+
				`{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":%q},{"type":"text","text":"done"}]},`+
				`{"role":"user","content":"second question"}`+
				`]}`, tc.clientStream, tc.cipher))

			upstream.mu.Lock()
			upstream.bodies = nil
			upstream.calls = 0
			upstream.mu.Unlock()
			upstream.handler = func(_ *http.Request, body []byte, accountID int64) (*http.Response, error) {
				require.Equal(t, int64(160), accountID)
				if len(collectOpenAIEncryptedContentDigestsRaw(body)) > 0 {
					return makeJSONHTTPResponse(http.StatusBadRequest, `{"error":{"code":"invalid_encrypted_content","message":"cannot decrypt"}}`), nil
				}
				sseOK := "event: response.completed\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_m2\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok-from-B\"}]}],\"usage\":{\"input_tokens\":12,\"output_tokens\":4}}}\n\n"
				return makeSSEHTTPResponse(http.StatusOK, sseOK), nil
			}
			c2, rec2 := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/messages", req2)
			_, err = svc.ForwardAsAnthropic(context.Background(), c2, accB, req2, "", "gpt-5.4")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec2.Code)

			upstream.mu.Lock()
			require.Equal(t, 1, upstream.calls)
			require.NotContains(t, string(upstream.bodies[0]), tc.cipher)
			require.NotContains(t, gjson.GetBytes(upstream.bodies[0], "input").Raw, "encrypted_content")
			require.Contains(t, string(upstream.bodies[0]), "second question")
			upstream.mu.Unlock()

			require.False(t, stateStore.HasAnySessionInvalidEncryptedContent(), "proactive strip on /v1/messages must not blacklist session")
			snap := svc.SnapshotOpenAISessionContinuityMetrics()
			require.Equal(t, int64(1), snap.ProactiveEncryptedStripEventsTotal)
			require.Equal(t, int64(1), snap.ProactiveEncryptedStripItemsTotal)

			// Step 3: Switching back to Account A (with full replay / no previous_response_id trim)
			// preserves Account A's own encrypted_content intact and does not increment strip metrics.
			upstream.mu.Lock()
			upstream.bodies = nil
			upstream.calls = 0
			upstream.mu.Unlock()
			upstream.handler = func(_ *http.Request, _ []byte, accountID int64) (*http.Response, error) {
				require.Equal(t, int64(150), accountID)
				sseOK := "event: response.completed\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_m3\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok-from-A\"}]}],\"usage\":{\"input_tokens\":12,\"output_tokens\":4}}}\n\n"
				return makeSSEHTTPResponse(http.StatusOK, sseOK), nil
			}
			c3, rec3 := newOpenAIGinContextForPreStrip(http.MethodPost, "/v1/messages", req2)
			_, err = svc.ForwardAsAnthropic(context.Background(), c3, accA, req2, "return-to-issuer-full-replay", "gpt-5.4")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec3.Code)

			upstream.mu.Lock()
			require.Equal(t, 1, upstream.calls)
			require.Contains(t, string(upstream.bodies[0]), tc.cipher, "returning to issuer Account A must preserve encrypted_content")
			upstream.mu.Unlock()

			snapAfterReturn := svc.SnapshotOpenAISessionContinuityMetrics()
			require.Equal(t, int64(1), snapAfterReturn.ProactiveEncryptedStripEventsTotal)
			require.Equal(t, int64(1), snapAfterReturn.ProactiveEncryptedStripItemsTotal)
		})
	}
}
