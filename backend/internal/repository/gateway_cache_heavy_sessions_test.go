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

type heavySessionRedisHook struct {
	mu                sync.Mutex
	scriptDeadlines   []time.Duration
	pipelineZCounts   []int
	pipelineZScores   []int
	pipelineDeadlines []time.Duration
}

func (h *heavySessionRedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *heavySessionRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		name := cmd.Name()
		if name == "evalsha" || name == "eval" {
			h.mu.Lock()
			if deadline, ok := ctx.Deadline(); ok {
				h.scriptDeadlines = append(h.scriptDeadlines, time.Until(deadline))
			}
			h.mu.Unlock()
		}
		return next(ctx, cmd)
	}
}

func (h *heavySessionRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		zcountN := 0
		zscoreN := 0
		for _, cmd := range cmds {
			switch cmd.Name() {
			case "zcount":
				zcountN++
			case "zscore":
				zscoreN++
			}
		}
		if zcountN > 0 || zscoreN > 0 {
			h.mu.Lock()
			h.pipelineZCounts = append(h.pipelineZCounts, zcountN)
			h.pipelineZScores = append(h.pipelineZScores, zscoreN)
			if deadline, ok := ctx.Deadline(); ok {
				h.pipelineDeadlines = append(h.pipelineDeadlines, time.Until(deadline))
			}
			h.mu.Unlock()
		}
		return next(ctx, cmds)
	}
}

func TestGatewayCacheHeavySessions_TouchCountSelfExcludeAndExpiry(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	store, ok := NewGatewayCache(client).(service.GatewayActiveHeavySessionStore)
	require.True(t, ok, "gatewayCache must implement GatewayActiveHeavySessionStore")

	ctx := context.Background()
	baseNow := time.Unix(1700000000, 0).UTC()
	ttl := 15 * time.Minute

	// Empty / invalid inputs are safe no-ops.
	require.NoError(t, store.TouchActiveHeavySession(ctx, 0, "s1", ttl, baseNow))
	require.NoError(t, store.TouchActiveHeavySession(ctx, 10, "   ", ttl, baseNow))
	require.NoError(t, store.TouchActiveHeavySession(ctx, 10, "s1", 0, baseNow))
	require.NoError(t, store.ReleaseActiveHeavySession(ctx, 0, "s1"))
	require.NoError(t, store.ReleaseActiveHeavySession(ctx, 10, " "))
	emptyCounts, err := store.BatchCountActiveHeavySessionsExcluding(ctx, []int64{0, -5}, "s1", baseNow)
	require.NoError(t, err)
	require.Empty(t, emptyCounts)

	// Touch S1 at t+0 (expires t+15m) and S2 at t+5m (expires t+20m) on Account 10, S3 on Account 20.
	require.NoError(t, store.TouchActiveHeavySession(ctx, 10, "sess-1", ttl, baseNow))
	require.NoError(t, store.TouchActiveHeavySession(ctx, 10, "sess-2", ttl, baseNow.Add(5*time.Minute)))
	require.NoError(t, store.TouchActiveHeavySession(ctx, 20, "sess-3", ttl, baseNow.Add(5*time.Minute)))

	// Verify key layout and TTL (+60s buffer).
	zsetTTL := mr.TTL(buildOpenAIHeavySessionsKey(10))
	ownerTTL := mr.TTL(buildOpenAIHeavySessionOwnerKey("sess-1"))
	require.Greater(t, zsetTTL, ttl)
	require.LessOrEqual(t, zsetTTL, ttl+time.Minute)
	require.Greater(t, ownerTTL, ttl)
	require.LessOrEqual(t, ownerTTL, ttl+time.Minute)
	ownerVal, err := mr.Get(buildOpenAIHeavySessionOwnerKey("sess-1"))
	require.NoError(t, err)
	require.Equal(t, "10", ownerVal)

	// At t+6m: both sess-1 and sess-2 are active on Account 10; Account 20 has 1; Account 30 has 0.
	countsOther, err := store.BatchCountActiveHeavySessionsExcluding(ctx, []int64{10, 20, 30, 10}, "sess-other", baseNow.Add(6*time.Minute))
	require.NoError(t, err)
	require.Equal(t, map[int64]int{10: 2, 20: 1, 30: 0}, countsOther)

	// Self-session exclusion: querying as sess-1 excludes sess-1 from Account 10 only.
	countsSelf1, err := store.BatchCountActiveHeavySessionsExcluding(ctx, []int64{10, 20, 30}, "sess-1", baseNow.Add(6*time.Minute))
	require.NoError(t, err)
	require.Equal(t, map[int64]int{10: 1, 20: 1, 30: 0}, countsSelf1)

	// Empty selfSessionHash counts all active sessions without ZSCORE commands.
	countsNoSelf, err := store.BatchCountActiveHeavySessionsExcluding(ctx, []int64{10, 20}, "", baseNow.Add(6*time.Minute))
	require.NoError(t, err)
	require.Equal(t, map[int64]int{10: 2, 20: 1}, countsNoSelf)

	// Exact boundary t+15m: sess-1 score == nowMs must be excluded by ZCOUNT (nowMs +inf.
	// Also querying as expired self ("sess-1") must NOT subtract 1 from still-active sess-2!
	countsAt15m, err := store.BatchCountActiveHeavySessionsExcluding(ctx, []int64{10, 20}, "sess-1", baseNow.Add(15*time.Minute))
	require.NoError(t, err)
	require.Equal(t, map[int64]int{10: 1, 20: 1}, countsAt15m)

	// At t+21m: all sessions expired -> 0.
	countsAt21m, err := store.BatchCountActiveHeavySessionsExcluding(ctx, []int64{10, 20}, "sess-other", baseNow.Add(21*time.Minute))
	require.NoError(t, err)
	require.Equal(t, map[int64]int{10: 0, 20: 0}, countsAt21m)
}

func TestGatewayCacheHeavySessions_CrossAccountAtomicMigrationAndConditionalRelease(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	store, ok := NewGatewayCache(client).(service.GatewayActiveHeavySessionStore)
	require.True(t, ok)

	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	ttl := 15 * time.Minute

	// 1. Touch(A=101, S1) -> Account 101 holds S1, owner points to 101.
	require.NoError(t, store.TouchActiveHeavySession(ctx, 101, "sess-move", ttl, now))
	counts, err := store.BatchCountActiveHeavySessionsExcluding(ctx, []int64{101, 102}, "other", now)
	require.NoError(t, err)
	require.Equal(t, map[int64]int{101: 1, 102: 0}, counts)

	// 2. Touch(B=102, S1) -> Atomically clears S1 from Account 101 ZSET, inserts into 102, updates owner -> 102.
	require.NoError(t, store.TouchActiveHeavySession(ctx, 102, "sess-move", ttl, now.Add(time.Second)))
	counts, err = store.BatchCountActiveHeavySessionsExcluding(ctx, []int64{101, 102}, "other", now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, map[int64]int{101: 0, 102: 1}, counts)
	ownerVal, err := mr.Get(buildOpenAIHeavySessionOwnerKey("sess-move"))
	require.NoError(t, err)
	require.Equal(t, "102", ownerVal)

	// 3. Stale ReleaseActiveHeavySession(A=101, S1) must NOT delete owner key pointing to 102 or affect 102 ZSET!
	require.NoError(t, store.ReleaseActiveHeavySession(ctx, 101, "sess-move"))
	require.True(t, mr.Exists(buildOpenAIHeavySessionOwnerKey("sess-move")), "stale release for old account must not delete new owner key")
	ownerVal, err = mr.Get(buildOpenAIHeavySessionOwnerKey("sess-move"))
	require.NoError(t, err)
	require.Equal(t, "102", ownerVal)
	counts, err = store.BatchCountActiveHeavySessionsExcluding(ctx, []int64{101, 102}, "other", now.Add(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, map[int64]int{101: 0, 102: 1}, counts)

	// 4. Legitimate ReleaseActiveHeavySession(B=102, S1) removes S1 from 102 ZSET and deletes reverse owner key.
	require.NoError(t, store.ReleaseActiveHeavySession(ctx, 102, "sess-move"))
	require.False(t, mr.Exists(buildOpenAIHeavySessionOwnerKey("sess-move")), "release by current owner must delete reverse owner key")
	counts, err = store.BatchCountActiveHeavySessionsExcluding(ctx, []int64{101, 102}, "other", now.Add(3*time.Second))
	require.NoError(t, err)
	require.Equal(t, map[int64]int{101: 0, 102: 0}, counts)
}

func TestGatewayCacheHeavySessions_PerAccountCap64Truncation(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	store, ok := NewGatewayCache(client).(service.GatewayActiveHeavySessionStore)
	require.True(t, ok)

	ctx := context.Background()
	baseNow := time.Unix(1700000000, 0).UTC()
	ttl := 15 * time.Minute

	// Insert 70 distinct sessions with monotonically increasing expiration timestamps.
	for i := 0; i < 70; i++ {
		ts := baseNow.Add(time.Duration(i) * time.Second)
		require.NoError(t, store.TouchActiveHeavySession(ctx, 500, fmt.Sprintf("cap-sess-%02d", i), ttl, ts))
	}

	members, err := mr.ZMembers(buildOpenAIHeavySessionsKey(500))
	require.NoError(t, err)
	require.Len(t, members, openAIHeavySessionsMaxPerAccount, "ZSET cardinality must be capped at 64")
	require.NotContains(t, members, "cap-sess-00", "oldest entries beyond 64 must be truncated")
	require.NotContains(t, members, "cap-sess-05", "6th oldest entry must be truncated")
	require.Contains(t, members, "cap-sess-06", "64th newest entry must be retained")
	require.Contains(t, members, "cap-sess-69", "newest entry must be retained")

	counts, err := store.BatchCountActiveHeavySessionsExcluding(ctx, []int64{500}, "other", baseNow.Add(70*time.Second))
	require.NoError(t, err)
	require.Equal(t, 64, counts[500])
}

func TestGatewayCacheHeavySessions_Chunked64AndBatchCap512(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook := &heavySessionRedisHook{}
	client.AddHook(hook)

	store, ok := NewGatewayCache(client).(service.GatewayActiveHeavySessionStore)
	require.True(t, ok)

	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	ttl := 15 * time.Minute

	// Seed accounts across chunk boundaries (1, 64, 65, 90).
	require.NoError(t, store.TouchActiveHeavySession(ctx, 1, "s-a1", ttl, now))
	require.NoError(t, store.TouchActiveHeavySession(ctx, 64, "s-a64", ttl, now))
	require.NoError(t, store.TouchActiveHeavySession(ctx, 65, "s-a65", ttl, now))
	require.NoError(t, store.TouchActiveHeavySession(ctx, 90, "s-a90", ttl, now))
	require.NoError(t, store.TouchActiveHeavySession(ctx, 90, "s-self", ttl, now))

	ids90 := make([]int64, 90)
	for i := range ids90 {
		ids90[i] = int64(i + 1)
	}
	counts, err := store.BatchCountActiveHeavySessionsExcluding(ctx, ids90, "s-self", now)
	require.NoError(t, err)
	require.Len(t, counts, 90)
	require.Equal(t, 1, counts[1])
	require.Equal(t, 1, counts[64])
	require.Equal(t, 1, counts[65])
	require.Equal(t, 1, counts[90], "s-self on account 90 must be excluded, leaving s-a90")
	require.Equal(t, 0, counts[2])

	hook.mu.Lock()
	require.Equal(t, []int{openAIHeavySessionsBatchSize, 26}, hook.pipelineZCounts, "90 accounts must split into 64 + 26 pipelines")
	require.Equal(t, []int{openAIHeavySessionsBatchSize, 26}, hook.pipelineZScores)
	hook.mu.Unlock()

	// Exceeding 512 accounts is capped at first 512 unique valid accounts.
	ids600 := make([]int64, 600)
	for i := range ids600 {
		ids600[i] = int64(i + 1)
	}
	counts600, err := store.BatchCountActiveHeavySessionsExcluding(ctx, ids600, "", now)
	require.NoError(t, err)
	require.Len(t, counts600, openAIHeavySessionsMaxAccountsPerBatch)
	require.Contains(t, counts600, int64(1))
	require.Contains(t, counts600, int64(512))
	require.NotContains(t, counts600, int64(513))
}

func TestGatewayCacheHeavySessions_EnforcesTimeoutCapEvenWithLongParentDeadline(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook := &heavySessionRedisHook{}
	client.AddHook(hook)

	store, ok := NewGatewayCache(client).(service.GatewayActiveHeavySessionStore)
	require.True(t, ok)

	longCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	now := time.Unix(1700000000, 0).UTC()

	require.NoError(t, store.TouchActiveHeavySession(longCtx, 77, "cap-sess", 15*time.Minute, now))
	counts, err := store.BatchCountActiveHeavySessionsExcluding(longCtx, []int64{77}, "other", now)
	require.NoError(t, err)
	require.Equal(t, map[int64]int{77: 1}, counts)
	require.NoError(t, store.ReleaseActiveHeavySession(longCtx, 77, "cap-sess"))

	hook.mu.Lock()
	defer hook.mu.Unlock()
	require.GreaterOrEqual(t, len(hook.scriptDeadlines), 2, "Touch and Release scripts must both carry bounded deadlines")
	for _, d := range hook.scriptDeadlines {
		require.Greater(t, d, time.Duration(0))
		require.LessOrEqual(t, d, openAIHeavySessionsWriteTimeout)
	}
	require.Len(t, hook.pipelineDeadlines, 1)
	require.Greater(t, hook.pipelineDeadlines[0], time.Duration(0))
	require.LessOrEqual(t, hook.pipelineDeadlines[0], openAIHeavySessionsReadTimeout)
}

func TestGatewayCacheHeavySessions_NilClientReturnsError(t *testing.T) {
	cache := &gatewayCache{}
	now := time.Now()
	require.Error(t, cache.TouchActiveHeavySession(context.Background(), 1, "s1", time.Minute, now))
	require.Error(t, cache.ReleaseActiveHeavySession(context.Background(), 1, "s1"))
	_, err := cache.BatchCountActiveHeavySessionsExcluding(context.Background(), []int64{1}, "s1", now)
	require.Error(t, err)
}
