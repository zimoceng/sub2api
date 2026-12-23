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
}

func (h *encryptedOwnerRedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *encryptedOwnerRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "mget" {
			h.mu.Lock()
			h.mgetKeyCounts = append(h.mgetKeyCounts, len(cmd.Args())-1)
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

	// Default TTL fallback when ttl <= 0.
	require.NoError(t, cache.BindEncryptedContentOwners(ctx, []string{"digest_default_ttl"}, 99, 0))
	ttl := mr.TTL(openAIEncryptedContentOwnerPrefix + "digest_default_ttl")
	require.Greater(t, ttl, time.Hour)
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

func TestGatewayCacheEncryptedContentOwners_BatchCap64(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook := &encryptedOwnerRedisHook{}
	client.AddHook(hook)

	cache, ok := NewGatewayCache(client).(service.OpenAIEncryptedContentOwnerCache)
	require.True(t, ok)

	digests := make([]string, 90)
	for i := range digests {
		digests[i] = fmt.Sprintf("digest_%03d", i)
	}
	ctx := context.Background()

	require.NoError(t, cache.BindEncryptedContentOwners(ctx, digests, 77, time.Minute))
	require.Equal(t, []int{openAIEncryptedContentOwnerMaxBatch}, hook.setBatchSizes)
	require.True(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"digest_063"))
	require.False(t, mr.Exists(openAIEncryptedContentOwnerPrefix+"digest_064"))

	owners, err := cache.GetEncryptedContentOwners(ctx, digests)
	require.NoError(t, err)
	require.Equal(t, []int{openAIEncryptedContentOwnerMaxBatch}, hook.mgetKeyCounts)
	require.Len(t, owners, openAIEncryptedContentOwnerMaxBatch)
	require.Equal(t, int64(77), owners["digest_000"])
	require.Equal(t, int64(77), owners["digest_063"])
	require.NotContains(t, owners, "digest_064")
}

func TestGatewayCacheEncryptedContentOwners_NilClientReturnsError(t *testing.T) {
	cache := &gatewayCache{}
	require.Error(t, cache.BindEncryptedContentOwners(context.Background(), []string{"d1"}, 1, time.Minute))
	_, err := cache.GetEncryptedContentOwners(context.Background(), []string{"d1"})
	require.Error(t, err)
}
