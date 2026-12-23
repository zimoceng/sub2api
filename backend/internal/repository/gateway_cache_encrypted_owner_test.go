package repository

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type encryptedOwnerRedisHook struct {
	mu            sync.Mutex
	mgetKeyCounts []int
	setBatchSizes []int
	mgetDeadlines []time.Duration
	setDeadlines  []time.Duration
}

func (h *encryptedOwnerRedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *encryptedOwnerRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "mget" {
			h.mu.Lock()
			h.mgetKeyCounts = append(h.mgetKeyCounts, len(cmd.Args())-1)
			if deadline, ok := ctx.Deadline(); ok {
				h.mgetDeadlines = append(h.mgetDeadlines, time.Until(deadline))
			}
			h.mu.Unlock()
		}
		return next(ctx, cmd)
	}
}

func (h *encryptedOwnerRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		setCount := 0
		for _, cmd := range cmds {
			if cmd.Name() == "set" {
				setCount++
			}
		}
		if setCount > 0 {
			h.mu.Lock()
			h.setBatchSizes = append(h.setBatchSizes, setCount)
			if deadline, ok := ctx.Deadline(); ok {
				h.setDeadlines = append(h.setDeadlines, time.Until(deadline))
			}
			h.mu.Unlock()
		}
		return next(ctx, cmds)
	}
}

func TestGatewayCacheEncryptedContentOwners_RoundTripAndFiltering(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	cache, ok := NewGatewayCache(client).(service.OpenAIEncryptedContentOwnerCache)
	require.True(t, ok, "gatewayCache must implement OpenAIEncryptedContentOwnerCache")

	ctx := context.Background()

	// Empty / invalid inputs are safe no-ops.
	require.NoError(t, cache.BindEncryptedContentOwners(ctx, nil, 101, time.Minute))
	require.NoError(t, cache.BindEncryptedContentOwners(ctx, []string{"", "   "}, 101, time.Minute))
	require.NoError(t, cache.BindEncryptedContentOwners(ctx, []string{"d1"}, 0, time.Minute))
	got, err := cache.GetEncryptedContentOwners(ctx, []string{"", " "})
	require.NoError(t, err)
	require.Empty(t, got)

	// Deduplicated batch write with explicit TTL.
	require.NoError(t, cache.BindEncryptedContentOwners(
		ctx,
		[]string{"digest_a", " digest_a ", "", "digest_b"},
		42,
		5*time.Minute,
	))
	require.True(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"digest_a"))
	require.True(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"digest_b"))
	require.Greater(t, mr.TTL(openAIEncryptedContentOwnerPrefix+"digest_a"), 4*time.Minute)

	// Default TTL fallback when ttl <= 0 must be 24h (Milestone 3A).
	require.Equal(t, 24*time.Hour, openAIEncryptedContentOwnerDefaultTTL)
	require.NoError(t, cache.BindEncryptedContentOwners(ctx, []string{"digest_default_ttl"}, 99, 0))
	ttl := mr.TTL(openAIEncryptedContentOwnerPrefix + "digest_default_ttl")
	require.Greater(t, ttl, 23*time.Hour)
	require.LessOrEqual(t, ttl, openAIEncryptedContentOwnerDefaultTTL)

	// Inject invalid / non-positive values directly into Redis to verify defensive parsing.
	require.NoError(t, mr.Set(openAIEncryptedContentOwnerPrefix+"digest_zero", "0"))
	require.NoError(t, mr.Set(openAIEncryptedContentOwnerPrefix+"digest_neg", "-7"))
	require.NoError(t, mr.Set(openAIEncryptedContentOwnerPrefix+"digest_bad", "not-a-number"))

	owners, err := cache.GetEncryptedContentOwners(ctx, []string{
		"digest_a",
		"digest_missing",
		"digest_b",
		"digest_default_ttl",
		"digest_zero",
		"digest_neg",
		"digest_bad",
	})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{
		"digest_a":           42,
		"digest_b":           42,
		"digest_default_ttl": 99,
	}, owners)
}

func TestGatewayCacheEncryptedContentOwners_Chunked64AndTailCap512(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook := &encryptedOwnerRedisHook{}
	client.AddHook(hook)

	cache, ok := NewGatewayCache(client).(service.OpenAIEncryptedContentOwnerCache)
	require.True(t, ok)

	// 1. 90 条 digest（> 64）应按 64 + 26 分片全部落盘并 100% 命中，尾部 65-90 条不可截断。
	digests90 := make([]string, 90)
	for i := range digests90 {
		digests90[i] = fmt.Sprintf("digest_%03d", i)
	}
	ctx := context.Background()

	require.NoError(t, cache.BindEncryptedContentOwners(ctx, digests90, 77, time.Minute))
	require.Equal(t, []int{openAIEncryptedContentOwnerBatchSize, 26}, hook.setBatchSizes)
	require.True(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"digest_000"))
	require.True(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"digest_063"))
	require.True(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"digest_064"))
	require.True(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"digest_089"))

	owners, err := cache.GetEncryptedContentOwners(ctx, digests90)
	require.NoError(t, err)
	require.Equal(t, []int{openAIEncryptedContentOwnerBatchSize, 26}, hook.mgetKeyCounts)
	require.Len(t, owners, 90)
	for _, d := range digests90 {
		require.Equal(t, int64(77), owners[d], "digest %s must survive chunked round-trip", d)
	}

	// 2. 超过 512 条安全护栏时，优先保留尾部最新的 512 条（最新推理/compaction）。
	digests600 := make([]string, 600)
	for i := range digests600 {
		digests600[i] = fmt.Sprintf("long_%04d", i)
	}
	require.NoError(t, cache.BindEncryptedContentOwners(ctx, digests600, 88, time.Minute))
	require.False(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"long_0000"), "oldest head entry beyond 512 cap must be dropped")
	require.False(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"long_0087"), "entry 87 beyond tail-512 window must be dropped")
	require.True(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"long_0088"), "tail-512 boundary entry must be kept")
	require.True(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"long_0599"), "newest tail entry must be kept")

	owners600, err := cache.GetEncryptedContentOwners(ctx, digests600)
	require.NoError(t, err)
	require.Len(t, owners600, openAIEncryptedContentOwnerMaxDigests)
	require.NotContains(t, owners600, "long_0000")
	require.Equal(t, int64(88), owners600["long_0088"])
	require.Equal(t, int64(88), owners600["long_0599"])
}

func TestGatewayCacheEncryptedContentOwners_EnforcesTimeoutCapEvenWithLongParentDeadline(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook := &encryptedOwnerRedisHook{}
	client.AddHook(hook)

	cache, ok := NewGatewayCache(client).(service.OpenAIEncryptedContentOwnerCache)
	require.True(t, ok)

	// 模拟上游长流式请求传入 10 分钟 deadline：cache 层必须无条件封顶写/读超时。
	longCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	require.NoError(t, cache.BindEncryptedContentOwners(longCtx, []string{"cap_d1"}, 123, time.Minute))
	owners, err := cache.GetEncryptedContentOwners(longCtx, []string{"cap_d1"})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"cap_d1": 123}, owners)

	hook.mu.Lock()
	defer hook.mu.Unlock()
	require.Len(t, hook.setDeadlines, 1)
	require.Greater(t, hook.setDeadlines[0], time.Duration(0))
	require.LessOrEqual(t, hook.setDeadlines[0], openAIEncryptedContentOwnerWriteTimeout)
	require.Len(t, hook.mgetDeadlines, 1)
	require.Greater(t, hook.mgetDeadlines[0], time.Duration(0))
	require.LessOrEqual(t, hook.mgetDeadlines[0], openAIEncryptedContentOwnerReadTimeout)
}

func TestGatewayCacheEncryptedContentOwners_NilClientReturnsError(t *testing.T) {
	cache := &gatewayCache{}
	require.Error(t, cache.BindEncryptedContentOwners(context.Background(), []string{"d1"}, 1, time.Minute))
	_, err := cache.GetEncryptedContentOwners(context.Background(), []string{"d1"})
	require.Error(t, err)
}
