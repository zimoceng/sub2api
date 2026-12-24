package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type turnStateOriginRedisHook struct {
	mu           sync.Mutex
	setDeadlines []time.Duration
	getDeadlines []time.Duration
	delDeadlines []time.Duration
}

func (h *turnStateOriginRedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *turnStateOriginRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			h.mu.Lock()
			switch cmd.Name() {
			case "set":
				h.setDeadlines = append(h.setDeadlines, remaining)
			case "get":
				h.getDeadlines = append(h.getDeadlines, remaining)
			case "del":
				h.delDeadlines = append(h.delDeadlines, remaining)
			}
			h.mu.Unlock()
		}
		return next(ctx, cmd)
	}
}

func (h *turnStateOriginRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestGatewayCacheTurnStateOrigin_RoundTripTTLDeleteAndHashKey(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	cache, ok := NewGatewayCache(client).(service.OpenAICodexTurnStateOriginCache)
	require.True(t, ok, "gatewayCache must implement OpenAICodexTurnStateOriginCache")

	ctx := context.Background()

	// Empty / invalid inputs are safe no-ops.
	require.NoError(t, cache.BindCodexTurnStateOrigin(ctx, "", 42, time.Minute))
	require.NoError(t, cache.BindCodexTurnStateOrigin(ctx, "   ", 42, time.Minute))
	require.NoError(t, cache.BindCodexTurnStateOrigin(ctx, "7\x00sess-invalid-acct", 0, time.Minute))
	require.NoError(t, cache.BindCodexTurnStateOrigin(ctx, "7\x00sess-invalid-acct", -5, time.Minute))
	require.NoError(t, cache.DeleteCodexTurnStateOrigin(ctx, ""))
	gotEmpty, err := cache.GetCodexTurnStateOrigin(ctx, "   ")
	require.NoError(t, err)
	require.Zero(t, gotEmpty)

	// Cache miss returns (0, nil).
	seed := "42\x00secret-session-token-xyz"
	gotMiss, err := cache.GetCodexTurnStateOrigin(ctx, seed)
	require.NoError(t, err)
	require.Zero(t, gotMiss)

	// Bind with explicit TTL and verify SHA-256 hashed Redis key (never exposes raw API key / session ID).
	require.NoError(t, cache.BindCodexTurnStateOrigin(ctx, seed, 101, 5*time.Minute))
	sum := sha256.Sum256([]byte(seed))
	expectedKey := openAICodexTurnStateOriginPrefix + hex.EncodeToString(sum[:])
	require.True(t, mr.Exists(expectedKey))
	for _, k := range mr.Keys() {
		require.NotContains(t, k, "secret-session-token-xyz", "Redis key must never expose plaintext session ID")
	}
	ttl := mr.TTL(expectedKey)
	require.Greater(t, ttl, 4*time.Minute)
	require.LessOrEqual(t, ttl, 5*time.Minute)

	gotID, err := cache.GetCodexTurnStateOrigin(ctx, seed)
	require.NoError(t, err)
	require.Equal(t, int64(101), gotID)

	// Default TTL fallback when ttl <= 0 aligns with openAICodexTurnStateOriginDefaultTTL (1h).
	defaultSeed := "42\x00default-ttl-session"
	require.NoError(t, cache.BindCodexTurnStateOrigin(ctx, defaultSeed, 202, 0))
	defaultKey := buildOpenAICodexTurnStateOriginKey(defaultSeed)
	defaultTTL := mr.TTL(defaultKey)
	require.Greater(t, defaultTTL, 55*time.Minute)
	require.LessOrEqual(t, defaultTTL, openAICodexTurnStateOriginDefaultTTL)

	// TTL expiry removes entry cleanly.
	mr.FastForward(6 * time.Minute)
	gotExpired, err := cache.GetCodexTurnStateOrigin(ctx, seed)
	require.NoError(t, err)
	require.Zero(t, gotExpired)

	// Delete removes active entry cleanly.
	gotDefault, err := cache.GetCodexTurnStateOrigin(ctx, defaultSeed)
	require.NoError(t, err)
	require.Equal(t, int64(202), gotDefault)
	require.NoError(t, cache.DeleteCodexTurnStateOrigin(ctx, defaultSeed))
	require.False(t, mr.Exists(defaultKey))
	gotDeleted, err := cache.GetCodexTurnStateOrigin(ctx, defaultSeed)
	require.NoError(t, err)
	require.Zero(t, gotDeleted)

	// Orthogonal content-addressed originKeys under the same session seed never overwrite each other.
	blobADigest := sha256.Sum256([]byte("blob_A"))
	blobBDigest := sha256.Sum256([]byte("blob_B"))
	originKeyA := "42\x00shared-sess\x00" + hex.EncodeToString(blobADigest[:])
	originKeyB := "42\x00shared-sess\x00" + hex.EncodeToString(blobBDigest[:])
	require.NoError(t, cache.BindCodexTurnStateOrigin(ctx, originKeyA, 1001, 5*time.Minute))
	require.NoError(t, cache.BindCodexTurnStateOrigin(ctx, originKeyB, 2002, 5*time.Minute))
	gotA, err := cache.GetCodexTurnStateOrigin(ctx, originKeyA)
	require.NoError(t, err)
	require.Equal(t, int64(1001), gotA)
	gotB, err := cache.GetCodexTurnStateOrigin(ctx, originKeyB)
	require.NoError(t, err)
	require.Equal(t, int64(2002), gotB)
	for _, k := range mr.Keys() {
		require.NotContains(t, k, "shared-sess", "Redis key must never expose plaintext session ID")
		require.NotContains(t, k, "blob_A", "Redis key must never expose plaintext turn_state")
		require.NotContains(t, k, "blob_B", "Redis key must never expose plaintext turn_state")
	}

	// Defensive parsing for corrupt / non-positive Redis values.
	for _, bad := range []string{"0", "-9", "not-a-number"} {
		badSeed := "42\x00bad-" + bad
		require.NoError(t, mr.Set(buildOpenAICodexTurnStateOriginKey(badSeed), bad))
		parsed, parseErr := cache.GetCodexTurnStateOrigin(ctx, badSeed)
		require.NoError(t, parseErr)
		require.Zero(t, parsed)
	}
}

func TestGatewayCacheTurnStateOrigin_EnforcesTimeoutCapEvenWithLongParentDeadline(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook := &turnStateOriginRedisHook{}
	client.AddHook(hook)

	cache, ok := NewGatewayCache(client).(service.OpenAICodexTurnStateOriginCache)
	require.True(t, ok)

	longCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	seed := "7\x00timeout-cap-sess"
	require.NoError(t, cache.BindCodexTurnStateOrigin(longCtx, seed, 303, time.Minute))
	got, err := cache.GetCodexTurnStateOrigin(longCtx, seed)
	require.NoError(t, err)
	require.Equal(t, int64(303), got)
	require.NoError(t, cache.DeleteCodexTurnStateOrigin(longCtx, seed))

	hook.mu.Lock()
	defer hook.mu.Unlock()
	require.Len(t, hook.setDeadlines, 1)
	require.Greater(t, hook.setDeadlines[0], time.Duration(0))
	require.LessOrEqual(t, hook.setDeadlines[0], openAICodexTurnStateOriginWriteTimeout)
	require.Len(t, hook.getDeadlines, 1)
	require.Greater(t, hook.getDeadlines[0], time.Duration(0))
	require.LessOrEqual(t, hook.getDeadlines[0], openAICodexTurnStateOriginReadTimeout)
	require.Len(t, hook.delDeadlines, 1)
	require.Greater(t, hook.delDeadlines[0], time.Duration(0))
	require.LessOrEqual(t, hook.delDeadlines[0], openAICodexTurnStateOriginDeleteTimeout)
}

func TestGatewayCacheTurnStateOrigin_NilClientReturnsError(t *testing.T) {
	var nilCache *gatewayCache
	require.Error(t, nilCache.BindCodexTurnStateOrigin(context.Background(), "7\x00s", 1, time.Minute))
	_, err := nilCache.GetCodexTurnStateOrigin(context.Background(), "7\x00s")
	require.Error(t, err)
	require.Error(t, nilCache.DeleteCodexTurnStateOrigin(context.Background(), "7\x00s"))

	cache := &gatewayCache{}
	require.Error(t, cache.BindCodexTurnStateOrigin(context.Background(), "7\x00s", 1, time.Minute))
	_, err = cache.GetCodexTurnStateOrigin(context.Background(), "7\x00s")
	require.Error(t, err)
	require.Error(t, cache.DeleteCodexTurnStateOrigin(context.Background(), "7\x00s"))
}
