package repository

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type handoffCheckpointRedisHook struct {
	mu           sync.Mutex
	setDeadlines []time.Duration
	getDeadlines []time.Duration
}

func (h *handoffCheckpointRedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *handoffCheckpointRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		switch cmd.Name() {
		case "set":
			h.mu.Lock()
			if deadline, ok := ctx.Deadline(); ok {
				h.setDeadlines = append(h.setDeadlines, time.Until(deadline))
			}
			h.mu.Unlock()
		case "get":
			h.mu.Lock()
			if deadline, ok := ctx.Deadline(); ok {
				h.getDeadlines = append(h.getDeadlines, time.Until(deadline))
			}
			h.mu.Unlock()
		}
		return next(ctx, cmd)
	}
}

func (h *handoffCheckpointRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestGatewayCacheHandoffCheckpoint_RoundTripNoOpAndTTL(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	cache, ok := NewGatewayCache(client).(service.OpenAIHandoffCheckpointCache)
	require.True(t, ok, "gatewayCache must implement OpenAIHandoffCheckpointCache")

	ctx := context.Background()

	// Empty digest or empty summary are safe no-ops.
	require.NoError(t, cache.BindHandoffCheckpoint(ctx, "", "summary", time.Minute))
	require.NoError(t, cache.BindHandoffCheckpoint(ctx, "   ", "summary", time.Minute))
	require.NoError(t, cache.BindHandoffCheckpoint(ctx, "digest_empty_sum", "   ", time.Minute))
	require.False(t, mr.Exists(openAIHandoffCheckpointPrefix+"digest_empty_sum"))

	gotEmpty, err := cache.GetHandoffCheckpoint(ctx, "   ")
	require.NoError(t, err)
	require.Empty(t, gotEmpty)

	// Missing key returns ("", nil) without error.
	gotMissing, err := cache.GetHandoffCheckpoint(ctx, "digest_not_found")
	require.NoError(t, err)
	require.Empty(t, gotMissing)

	// Explicit TTL roundtrip with multiline summary.
	summary := "Goal: migrate scheduler\nFiles: openai_handoff_checkpoint.go\nNext: run tests"
	require.NoError(t, cache.BindHandoffCheckpoint(ctx, " digest_a ", "  "+summary+"\n", 10*time.Minute))
	require.True(t, mr.Exists(openAIHandoffCheckpointPrefix+"digest_a"))
	ttl := mr.TTL(openAIHandoffCheckpointPrefix + "digest_a")
	require.Greater(t, ttl, 9*time.Minute)
	require.LessOrEqual(t, ttl, 10*time.Minute)

	got, err := cache.GetHandoffCheckpoint(ctx, "digest_a")
	require.NoError(t, err)
	require.Equal(t, summary, got)

	// Default TTL fallback when ttl <= 0 must be 24h.
	require.Equal(t, 24*time.Hour, openAIHandoffCheckpointDefaultTTL)
	require.NoError(t, cache.BindHandoffCheckpoint(ctx, "digest_default_ttl", "checkpoint body", 0))
	defaultTTL := mr.TTL(openAIHandoffCheckpointPrefix + "digest_default_ttl")
	require.Greater(t, defaultTTL, 23*time.Hour)
	require.LessOrEqual(t, defaultTTL, openAIHandoffCheckpointDefaultTTL)

	// Expired key returns ("", nil).
	mr.FastForward(11 * time.Minute)
	gotExpired, err := cache.GetHandoffCheckpoint(ctx, "digest_a")
	require.NoError(t, err)
	require.Empty(t, gotExpired)
}

func TestGatewayCacheHandoffCheckpoint_UTF8SafeTruncationAt8192Bytes(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	cache, ok := NewGatewayCache(client).(service.OpenAIHandoffCheckpointCache)
	require.True(t, ok)

	ctx := context.Background()

	// Construct a string with 3-byte Chinese runes crossing the exact 8192-byte mark
	// (8192 % 3 == 2, so naive byte slicing would split a multi-byte UTF-8 rune!).
	longCJK := "A" + strings.Repeat("汉", 3000) // 1 + 9000 = 9001 bytes
	require.NoError(t, cache.BindHandoffCheckpoint(ctx, "digest_cjk", longCJK, time.Hour))

	stored, err := mr.Get(openAIHandoffCheckpointPrefix + "digest_cjk")
	require.NoError(t, err)
	require.LessOrEqual(t, len(stored), openAIHandoffCheckpointMaxBytes)
	require.Greater(t, len(stored), openAIHandoffCheckpointMaxBytes-4)
	require.True(t, utf8.ValidString(stored), "truncated checkpoint must remain valid UTF-8")

	got, err := cache.GetHandoffCheckpoint(ctx, "digest_cjk")
	require.NoError(t, err)
	require.Equal(t, stored, got)
	require.True(t, utf8.ValidString(got))

	// 4-byte emoji crossing the 8192-byte boundary.
	longEmoji := "XY" + strings.Repeat("🚀", 2500) // 2 + 10000 = 10002 bytes
	require.NoError(t, cache.BindHandoffCheckpoint(ctx, "digest_emoji", longEmoji, time.Hour))
	gotEmoji, err := cache.GetHandoffCheckpoint(ctx, "digest_emoji")
	require.NoError(t, err)
	require.LessOrEqual(t, len(gotEmoji), openAIHandoffCheckpointMaxBytes)
	require.Greater(t, len(gotEmoji), openAIHandoffCheckpointMaxBytes-5)
	require.True(t, utf8.ValidString(gotEmoji))
}

func TestGatewayCacheHandoffCheckpoint_EnforcesTimeoutCapEvenWithLongParentDeadline(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook := &handoffCheckpointRedisHook{}
	client.AddHook(hook)

	cache, ok := NewGatewayCache(client).(service.OpenAIHandoffCheckpointCache)
	require.True(t, ok)

	longCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	require.NoError(t, cache.BindHandoffCheckpoint(longCtx, "cap_digest", "summary", time.Minute))
	got, err := cache.GetHandoffCheckpoint(longCtx, "cap_digest")
	require.NoError(t, err)
	require.Equal(t, "summary", got)

	hook.mu.Lock()
	defer hook.mu.Unlock()
	require.Len(t, hook.setDeadlines, 1)
	require.Greater(t, hook.setDeadlines[0], time.Duration(0))
	require.LessOrEqual(t, hook.setDeadlines[0], openAIHandoffCheckpointWriteTimeout)
	require.Len(t, hook.getDeadlines, 1)
	require.Greater(t, hook.getDeadlines[0], time.Duration(0))
	require.LessOrEqual(t, hook.getDeadlines[0], openAIHandoffCheckpointReadTimeout)
}

func TestGatewayCacheHandoffCheckpoint_NilClientReturnsError(t *testing.T) {
	cache := &gatewayCache{}
	require.Error(t, cache.BindHandoffCheckpoint(context.Background(), "d1", "summary", time.Minute))
	got, err := cache.GetHandoffCheckpoint(context.Background(), "d1")
	require.Error(t, err)
	require.Empty(t, got)
}
