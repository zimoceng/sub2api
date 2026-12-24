package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIWSStateStore_BindGetDeleteResponseAccount(t *testing.T) {
	cache := &stubGatewayCache{}
	store := NewOpenAIWSStateStore(cache)
	ctx := context.Background()
	groupID := int64(7)

	require.NoError(t, store.BindResponseAccount(ctx, groupID, "resp_abc", 101, time.Minute))

	accountID, err := store.GetResponseAccount(ctx, groupID, "resp_abc")
	require.NoError(t, err)
	require.Equal(t, int64(101), accountID)

	require.NoError(t, store.DeleteResponseAccount(ctx, groupID, "resp_abc"))
	accountID, err = store.GetResponseAccount(ctx, groupID, "resp_abc")
	require.NoError(t, err)
	require.Zero(t, accountID)
}

func TestOpenAIWSStateStore_HTTPResponseOwnerPersistsAcrossStoreInstances(t *testing.T) {
	cache := &stubGatewayCache{}
	ctx := context.Background()
	groupID := int64(8)
	writer := NewOpenAIWSStateStore(cache)

	require.NoError(t, writer.BindHTTPResponseOwner(ctx, groupID, "resp_owned", 201, 301, time.Minute))
	userID, apiKeyID, found, err := writer.GetHTTPResponseOwner(ctx, groupID, "resp_owned")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(201), userID)
	require.Equal(t, int64(301), apiKeyID)

	reader := NewOpenAIWSStateStore(cache)
	userID, apiKeyID, found, err = reader.GetHTTPResponseOwner(ctx, groupID, "resp_owned")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(201), userID)
	require.Equal(t, int64(301), apiKeyID)
}

func TestOpenAIWSStateStore_ResponseConnTTL(t *testing.T) {
	store := NewOpenAIWSStateStore(nil)
	store.BindResponseConn("resp_conn", "conn_1", 30*time.Millisecond)

	connID, ok := store.GetResponseConn("resp_conn")
	require.True(t, ok)
	require.Equal(t, "conn_1", connID)

	time.Sleep(60 * time.Millisecond)
	_, ok = store.GetResponseConn("resp_conn")
	require.False(t, ok)
}

func TestOpenAIWSStateStore_SessionTurnStateTTL(t *testing.T) {
	store := NewOpenAIWSStateStore(nil)
	store.BindSessionTurnState(9, 101, "session_hash_1", "turn_state_1", 30*time.Millisecond)

	state, ok := store.GetSessionTurnState(9, 101, "session_hash_1")
	require.True(t, ok)
	require.Equal(t, "turn_state_1", state)

	// group 隔离
	_, ok = store.GetSessionTurnState(10, 101, "session_hash_1")
	require.False(t, ok)

	time.Sleep(60 * time.Millisecond)
	_, ok = store.GetSessionTurnState(9, 101, "session_hash_1")
	require.False(t, ok)
}

func TestOpenAIWSStateStore_SessionTurnStateAccountIsolation(t *testing.T) {
	store := NewOpenAIWSStateStore(nil)
	const (
		groupID     int64 = 9
		accountA    int64 = 101
		accountB    int64 = 202
		sessionHash       = "shared_session_hash"
	)

	store.BindSessionTurnState(groupID, accountA, sessionHash, "turn_state_account_a", time.Minute)

	// 账号 A 读取命中，账号 B 在同一 (groupID, sessionHash) 下必须为空，杜绝跨账号串号
	gotA, okA := store.GetSessionTurnState(groupID, accountA, sessionHash)
	require.True(t, okA)
	require.Equal(t, "turn_state_account_a", gotA)

	gotB, okB := store.GetSessionTurnState(groupID, accountB, sessionHash)
	require.False(t, okB)
	require.Empty(t, gotB)

	// 账号 B 独立写入后互不覆盖
	store.BindSessionTurnState(groupID, accountB, sessionHash, "turn_state_account_b", time.Minute)
	gotA, okA = store.GetSessionTurnState(groupID, accountA, sessionHash)
	require.True(t, okA)
	require.Equal(t, "turn_state_account_a", gotA)
	gotB, okB = store.GetSessionTurnState(groupID, accountB, sessionHash)
	require.True(t, okB)
	require.Equal(t, "turn_state_account_b", gotB)

	// 删除账号 A 不影响账号 B
	store.DeleteSessionTurnState(groupID, accountA, sessionHash)
	_, okA = store.GetSessionTurnState(groupID, accountA, sessionHash)
	require.False(t, okA)
	gotB, okB = store.GetSessionTurnState(groupID, accountB, sessionHash)
	require.True(t, okB)
	require.Equal(t, "turn_state_account_b", gotB)
}

func TestOpenAIWSStateStore_SessionConnTTL(t *testing.T) {
	store := NewOpenAIWSStateStore(nil)
	store.BindSessionConn(9, "session_hash_conn_1", "conn_1", 30*time.Millisecond)

	connID, ok := store.GetSessionConn(9, "session_hash_conn_1")
	require.True(t, ok)
	require.Equal(t, "conn_1", connID)

	// group 隔离
	_, ok = store.GetSessionConn(10, "session_hash_conn_1")
	require.False(t, ok)

	time.Sleep(60 * time.Millisecond)
	_, ok = store.GetSessionConn(9, "session_hash_conn_1")
	require.False(t, ok)
}

func TestOpenAIWSStateStore_GetResponseAccount_NoStaleAfterCacheMiss(t *testing.T) {
	cache := &stubGatewayCache{sessionBindings: map[string]int64{}}
	store := NewOpenAIWSStateStore(cache)
	ctx := context.Background()
	groupID := int64(17)
	responseID := "resp_cache_stale"
	cacheKey := openAIWSResponseAccountCacheKey(responseID)

	cache.sessionBindings[cacheKey] = 501
	accountID, err := store.GetResponseAccount(ctx, groupID, responseID)
	require.NoError(t, err)
	require.Equal(t, int64(501), accountID)

	delete(cache.sessionBindings, cacheKey)
	accountID, err = store.GetResponseAccount(ctx, groupID, responseID)
	require.NoError(t, err)
	require.Zero(t, accountID, "上游缓存失效后不应继续命中本地陈旧映射")
}

func TestOpenAIWSStateStore_MaybeCleanupRemovesExpiredIncrementally(t *testing.T) {
	raw := NewOpenAIWSStateStore(nil)
	store, ok := raw.(*defaultOpenAIWSStateStore)
	require.True(t, ok)

	expiredAt := time.Now().Add(-time.Minute)
	total := 2048
	store.responseToConnMu.Lock()
	for i := 0; i < total; i++ {
		store.responseToConn[fmt.Sprintf("resp_%d", i)] = openAIWSConnBinding{
			connID:    "conn_incremental",
			expiresAt: expiredAt,
		}
	}
	store.responseToConnMu.Unlock()

	store.lastCleanupUnixNano.Store(time.Now().Add(-2 * openAIWSStateStoreCleanupInterval).UnixNano())
	store.maybeCleanup()

	store.responseToConnMu.RLock()
	remainingAfterFirst := len(store.responseToConn)
	store.responseToConnMu.RUnlock()
	require.Less(t, remainingAfterFirst, total, "单轮 cleanup 应至少有进展")
	require.Greater(t, remainingAfterFirst, 0, "增量清理不要求单轮清空全部键")

	for i := 0; i < 8; i++ {
		store.lastCleanupUnixNano.Store(time.Now().Add(-2 * openAIWSStateStoreCleanupInterval).UnixNano())
		store.maybeCleanup()
	}

	store.responseToConnMu.RLock()
	remaining := len(store.responseToConn)
	store.responseToConnMu.RUnlock()
	require.Zero(t, remaining, "多轮 cleanup 后应逐步清空全部过期键")
}

func TestEnsureBindingCapacity_EvictsOneWhenMapIsFull(t *testing.T) {
	bindings := map[string]int{
		"a": 1,
		"b": 2,
	}

	ensureBindingCapacity(bindings, "c", 2)
	bindings["c"] = 3

	require.Len(t, bindings, 2)
	require.Equal(t, 3, bindings["c"])
}

func TestEnsureBindingCapacity_DoesNotEvictWhenUpdatingExistingKey(t *testing.T) {
	bindings := map[string]int{
		"a": 1,
		"b": 2,
	}

	ensureBindingCapacity(bindings, "a", 2)
	bindings["a"] = 9

	require.Len(t, bindings, 2)
	require.Equal(t, 9, bindings["a"])
}

type openAIWSStateStoreTimeoutProbeCache struct {
	setHasDeadline    bool
	getHasDeadline    bool
	deleteHasDeadline bool
	setDeadlineDelta  time.Duration
	getDeadlineDelta  time.Duration
	delDeadlineDelta  time.Duration
}

func (c *openAIWSStateStoreTimeoutProbeCache) GetSessionAccountID(ctx context.Context, _ int64, _ string) (int64, error) {
	if deadline, ok := ctx.Deadline(); ok {
		c.getHasDeadline = true
		c.getDeadlineDelta = time.Until(deadline)
	}
	return 123, nil
}

func (c *openAIWSStateStoreTimeoutProbeCache) SetSessionAccountID(ctx context.Context, _ int64, _ string, _ int64, _ time.Duration) error {
	if deadline, ok := ctx.Deadline(); ok {
		c.setHasDeadline = true
		c.setDeadlineDelta = time.Until(deadline)
	}
	return errors.New("set failed")
}

func (c *openAIWSStateStoreTimeoutProbeCache) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}

func (c *openAIWSStateStoreTimeoutProbeCache) DeleteSessionAccountID(ctx context.Context, _ int64, _ string) error {
	if deadline, ok := ctx.Deadline(); ok {
		c.deleteHasDeadline = true
		c.delDeadlineDelta = time.Until(deadline)
	}
	return nil
}

func (c *openAIWSStateStoreTimeoutProbeCache) SetGrokVideoPendingBilling(_ context.Context, _ string, _ []byte, _ time.Duration) error {
	return nil
}
func (c *openAIWSStateStoreTimeoutProbeCache) GetGrokVideoPendingBilling(_ context.Context, _ string) ([]byte, error) {
	return nil, nil
}
func (c *openAIWSStateStoreTimeoutProbeCache) ClaimGrokVideoBilled(_ context.Context, _ string, _ time.Duration) (bool, error) {
	return true, nil
}

func (c *openAIWSStateStoreTimeoutProbeCache) ReleaseGrokVideoBilled(_ context.Context, _ string) error {
	return nil
}

func (c *openAIWSStateStoreTimeoutProbeCache) SetReasoningContent(_ context.Context, _ string, _ string, _ time.Duration) error {
	return nil
}
func (c *openAIWSStateStoreTimeoutProbeCache) GetReasoningContent(_ context.Context, _ string) (string, error) {
	return "", ErrReasoningContentNotFound
}

func TestOpenAIWSStateStore_RedisOpsUseShortTimeout(t *testing.T) {
	probe := &openAIWSStateStoreTimeoutProbeCache{}
	store := NewOpenAIWSStateStore(probe)
	ctx := context.Background()
	groupID := int64(5)

	err := store.BindResponseAccount(ctx, groupID, "resp_timeout_probe", 11, time.Minute)
	require.Error(t, err)

	accountID, getErr := store.GetResponseAccount(ctx, groupID, "resp_timeout_probe")
	require.NoError(t, getErr)
	require.Equal(t, int64(11), accountID, "本地缓存命中应优先返回已绑定账号")

	require.NoError(t, store.DeleteResponseAccount(ctx, groupID, "resp_timeout_probe"))

	require.True(t, probe.setHasDeadline, "SetSessionAccountID 应携带独立超时上下文")
	require.True(t, probe.deleteHasDeadline, "DeleteSessionAccountID 应携带独立超时上下文")
	require.False(t, probe.getHasDeadline, "GetSessionAccountID 本用例应由本地缓存命中，不触发 Redis 读取")
	require.Greater(t, probe.setDeadlineDelta, 2*time.Second)
	require.LessOrEqual(t, probe.setDeadlineDelta, 3*time.Second)
	require.Greater(t, probe.delDeadlineDelta, 2*time.Second)
	require.LessOrEqual(t, probe.delDeadlineDelta, 3*time.Second)

	probe2 := &openAIWSStateStoreTimeoutProbeCache{}
	store2 := NewOpenAIWSStateStore(probe2)
	accountID2, err2 := store2.GetResponseAccount(ctx, groupID, "resp_cache_only")
	require.NoError(t, err2)
	require.Equal(t, int64(123), accountID2)
	require.True(t, probe2.getHasDeadline, "GetSessionAccountID 在缓存未命中时应携带独立超时上下文")
	require.Greater(t, probe2.getDeadlineDelta, 2*time.Second)
	require.LessOrEqual(t, probe2.getDeadlineDelta, 3*time.Second)
}

func TestWithOpenAIWSStateStoreRedisTimeout_WithParentContext(t *testing.T) {
	ctx, cancel := withOpenAIWSStateStoreRedisTimeout(context.Background())
	defer cancel()
	require.NotNil(t, ctx)
	_, ok := ctx.Deadline()
	require.True(t, ok, "应附加短超时")
}

type stubEncryptedContentOwnerGatewayCache struct {
	stubGatewayCache

	mu             sync.Mutex
	owners         map[string]int64
	bindCalls      int
	getCalls       int
	lastBindArgs   []string
	lastBindTTL    time.Duration
	lastGetArgs    []string
	lastBindCtxErr error
	lastBindDelta  time.Duration
	lastGetDelta   time.Duration
	bindErr        error
	getErr         error
	bindDelay      time.Duration
	getDelay       time.Duration
}

func newStubEncryptedContentOwnerGatewayCache() *stubEncryptedContentOwnerGatewayCache {
	return &stubEncryptedContentOwnerGatewayCache{
		owners: make(map[string]int64),
	}
}

func (c *stubEncryptedContentOwnerGatewayCache) BindEncryptedContentOwners(ctx context.Context, digests []string, ownerAccountID int64, ttl time.Duration) error {
	c.mu.Lock()
	delay := c.bindDelay
	c.mu.Unlock()
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			c.mu.Lock()
			c.lastBindCtxErr = ctx.Err()
			c.mu.Unlock()
			return ctx.Err()
		case <-timer.C:
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bindCalls++
	c.lastBindArgs = append([]string(nil), digests...)
	c.lastBindTTL = ttl
	c.lastBindCtxErr = ctx.Err()
	if deadline, ok := ctx.Deadline(); ok {
		c.lastBindDelta = time.Until(deadline)
	}
	if c.bindErr != nil {
		return c.bindErr
	}
	for _, d := range digests {
		c.owners[d] = ownerAccountID
	}
	return nil
}

func (c *stubEncryptedContentOwnerGatewayCache) GetEncryptedContentOwners(ctx context.Context, digests []string) (map[string]int64, error) {
	c.mu.Lock()
	c.getCalls++
	c.lastGetArgs = append([]string(nil), digests...)
	if deadline, ok := ctx.Deadline(); ok {
		c.lastGetDelta = time.Until(deadline)
	}
	delay := c.getDelay
	getErr := c.getErr
	c.mu.Unlock()

	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if getErr != nil {
		return nil, getErr
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(digests))
	for _, d := range digests {
		if id, ok := c.owners[d]; ok && id > 0 {
			out[d] = id
		}
	}
	return out, nil
}

func TestOpenAIWSStateStore_EncryptedContentOwners_TwoTierBackfillAndTimeouts(t *testing.T) {
	sharedCache := newStubEncryptedContentOwnerGatewayCache()
	replicaA := NewOpenAIWSStateStore(sharedCache)
	replicaB := NewOpenAIWSStateStore(sharedCache)

	// Even when the downstream request ctx is already canceled, Bind must still
	// persist to L1 and Redis under a short bounded timeout.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	replicaA.BindEncryptedContentOwners(canceledCtx, []string{"d1", "d2", "d1"}, 101, time.Hour)
	waitOpenAIWSStateStoreEncryptedOwnerPersistForTest(replicaA)

	sharedCache.mu.Lock()
	require.Equal(t, 1, sharedCache.bindCalls)
	require.Equal(t, []string{"d1", "d2"}, sharedCache.lastBindArgs)
	require.NoError(t, sharedCache.lastBindCtxErr, "write must detach from client cancel")
	require.Greater(t, sharedCache.lastBindDelta, time.Duration(0))
	require.LessOrEqual(t, sharedCache.lastBindDelta, openAIEncryptedContentOwnerWriteTimeout)
	sharedCache.mu.Unlock()

	// Replica A hits L1 directly with zero Redis reads.
	ownersA := replicaA.GetEncryptedContentOwners(context.Background(), []string{"d1", "d2"})
	require.Equal(t, map[string]int64{"d1": 101, "d2": 101}, ownersA)
	sharedCache.mu.Lock()
	require.Equal(t, 0, sharedCache.getCalls)
	sharedCache.mu.Unlock()

	// Replica B misses L1 -> single Redis MGET with <=500ms timeout -> backfills L1.
	ownersB := replicaB.GetEncryptedContentOwners(context.Background(), []string{"d1", "d2", "d_unknown"})
	require.Equal(t, map[string]int64{"d1": 101, "d2": 101}, ownersB)
	sharedCache.mu.Lock()
	require.Equal(t, 1, sharedCache.getCalls)
	require.Equal(t, []string{"d1", "d2", "d_unknown"}, sharedCache.lastGetArgs)
	require.Greater(t, sharedCache.lastGetDelta, time.Duration(0))
	require.LessOrEqual(t, sharedCache.lastGetDelta, openAIEncryptedContentOwnerReadTimeout)
	sharedCache.mu.Unlock()

	// Subsequent read on Replica B for d1/d2 hits backfilled L1 with zero Redis I/O.
	ownersB2 := replicaB.GetEncryptedContentOwners(context.Background(), []string{"d1", "d2"})
	require.Equal(t, map[string]int64{"d1": 101, "d2": 101}, ownersB2)
	sharedCache.mu.Lock()
	require.Equal(t, 1, sharedCache.getCalls, "backfilled L1 entries must avoid repeat Redis queries")
	sharedCache.mu.Unlock()

	// Partial L1 hit + partial miss only queries missing digests in Redis.
	sharedCache.mu.Lock()
	sharedCache.owners["d3"] = 202
	sharedCache.mu.Unlock()
	ownersB3 := replicaB.GetEncryptedContentOwners(context.Background(), []string{"d1", "d3"})
	require.Equal(t, map[string]int64{"d1": 101, "d3": 202}, ownersB3)
	sharedCache.mu.Lock()
	require.Equal(t, 2, sharedCache.getCalls)
	require.Equal(t, []string{"d3"}, sharedCache.lastGetArgs)
	sharedCache.mu.Unlock()
}

func TestOpenAIWSStateStore_EncryptedContentOwners_TTLExpiryCleanupAndFailOpen(t *testing.T) {
	t.Run("L1 TTL expiry and incremental cleanup", func(t *testing.T) {
		raw := NewOpenAIWSStateStore(nil)
		store, ok := raw.(*defaultOpenAIWSStateStore)
		require.True(t, ok)

		store.BindEncryptedContentOwners(context.Background(), []string{"d_exp"}, 55, 25*time.Millisecond)
		require.Equal(t, map[string]int64{"d_exp": 55}, store.GetEncryptedContentOwners(context.Background(), []string{"d_exp"}))

		time.Sleep(45 * time.Millisecond)
		require.Empty(t, store.GetEncryptedContentOwners(context.Background(), []string{"d_exp"}))

		store.lastCleanupUnixNano.Store(time.Now().Add(-2 * openAIWSStateStoreCleanupInterval).UnixNano())
		store.maybeCleanup()
		store.encryptedContentOwnersMu.RLock()
		require.Empty(t, store.encryptedContentOwners)
		store.encryptedContentOwnersMu.RUnlock()
	})

	t.Run("Redis error and timeout fail open while preserving L1 hits", func(t *testing.T) {
		errCache := newStubEncryptedContentOwnerGatewayCache()
		errCache.bindErr = errors.New("redis write down")
		errCache.getErr = errors.New("redis read down")
		store := NewOpenAIWSStateStore(errCache)

		// Best-effort write still populates L1 even when Redis fails.
		store.BindEncryptedContentOwners(context.Background(), []string{"d_local"}, 88, time.Minute)
		got := store.GetEncryptedContentOwners(context.Background(), []string{"d_local", "d_remote_err"})
		require.Equal(t, map[string]int64{"d_local": 88}, got)

		// Slow Redis read hits read timeout and fails open without blocking long.
		slowCache := newStubEncryptedContentOwnerGatewayCache()
		slowCache.owners["d_slow"] = 99
		slowCache.getDelay = 2 * time.Second
		slowStore := NewOpenAIWSStateStore(slowCache)
		shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		started := time.Now()
		slowOwners := slowStore.GetEncryptedContentOwners(shortCtx, []string{"d_slow"})
		require.Empty(t, slowOwners)
		require.Less(t, time.Since(started), 400*time.Millisecond)
	})

	t.Run("L1 capacity stays bounded at max entries", func(t *testing.T) {
		raw := NewOpenAIWSStateStore(nil)
		store, ok := raw.(*defaultOpenAIWSStateStore)
		require.True(t, ok)

		future := time.Now().Add(time.Hour)
		store.encryptedContentOwnersMu.Lock()
		for i := 0; i < openAIWSStateStoreMaxEntriesPerMap; i++ {
			store.encryptedContentOwners[fmt.Sprintf("k_%d", i)] = openAIEncryptedContentOwnerBinding{
				ownerAccountID: 1,
				expiresAt:      future,
			}
		}
		store.encryptedContentOwnersMu.Unlock()

		store.BindEncryptedContentOwners(context.Background(), []string{"k_overflow_1", "k_overflow_2"}, 2, time.Hour)

		store.encryptedContentOwnersMu.RLock()
		size := len(store.encryptedContentOwners)
		_, hasNew1 := store.encryptedContentOwners["k_overflow_1"]
		_, hasNew2 := store.encryptedContentOwners["k_overflow_2"]
		store.encryptedContentOwnersMu.RUnlock()

		require.Equal(t, openAIWSStateStoreMaxEntriesPerMap, size)
		require.True(t, hasNew1)
		require.True(t, hasNew2)
	})
}

func TestOpenAIWSStateStore_SessionTurnStateRejectsNonPositiveAccountID(t *testing.T) {
	store := NewOpenAIWSStateStore(nil)

	// L-1: accountID <= 0 必须返回空键且不写入、不读取、不串号。
	require.Empty(t, openAIWSSessionTurnStateKey(7, 0, "sess_hash"))
	require.Empty(t, openAIWSSessionTurnStateKey(7, -1, "sess_hash"))
	require.NotEmpty(t, openAIWSSessionTurnStateKey(7, 1, "sess_hash"))

	store.BindSessionTurnState(7, 0, "sess_hash", "bad-zero-state", time.Minute)
	store.BindSessionTurnState(7, -5, "sess_hash", "bad-neg-state", time.Minute)

	gotZero, okZero := store.GetSessionTurnState(7, 0, "sess_hash")
	require.False(t, okZero)
	require.Empty(t, gotZero)

	gotNeg, okNeg := store.GetSessionTurnState(7, -5, "sess_hash")
	require.False(t, okNeg)
	require.Empty(t, gotNeg)

	// 正常账号不受影响
	store.BindSessionTurnState(7, 42, "sess_hash", "good-state-42", time.Minute)
	store.DeleteSessionTurnState(7, 0, "sess_hash")
	store.DeleteSessionTurnState(7, -5, "sess_hash")
	gotGood, okGood := store.GetSessionTurnState(7, 42, "sess_hash")
	require.True(t, okGood)
	require.Equal(t, "good-state-42", gotGood)
}

func TestOpenAIWSStateStore_EncryptedContentOwners_AsyncPersistNonBlockingAndCanceledCtx(t *testing.T) {
	// M-2: 慢速阻塞 Redis（300ms）下 BindEncryptedContentOwners 必须同步写 L1 并在 <20ms 返回，
	// 同时在后台完成持久化，且请求 ctx 已取消时依然落盘成功。
	slowCache := newStubEncryptedContentOwnerGatewayCache()
	slowCache.bindDelay = 300 * time.Millisecond
	store := NewOpenAIWSStateStore(slowCache)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	started := time.Now()
	store.BindEncryptedContentOwners(canceledCtx, []string{"async_d1", "async_d2"}, 303, time.Hour)
	elapsed := time.Since(started)
	require.Less(t, elapsed, 20*time.Millisecond, "BindEncryptedContentOwners must not block streaming hot path on slow Redis")

	// L1 必须立刻可见（0 竞态）。
	gotLocal := store.GetEncryptedContentOwners(context.Background(), []string{"async_d1", "async_d2"})
	require.Equal(t, map[string]int64{"async_d1": 303, "async_d2": 303}, gotLocal)

	// 等待后台有界异步任务完成，验证即使请求 ctx 已取消也成功落盘 Redis。
	waitOpenAIWSStateStoreEncryptedOwnerPersistForTest(store)
	slowCache.mu.Lock()
	require.Equal(t, 1, slowCache.bindCalls)
	require.NoError(t, slowCache.lastBindCtxErr)
	require.Equal(t, int64(303), slowCache.owners["async_d1"])
	require.Equal(t, int64(303), slowCache.owners["async_d2"])
	slowCache.mu.Unlock()
}

func TestOpenAIWSStateStore_EncryptedContentOwners_MultiChunk80PlusDigests(t *testing.T) {
	// H-2: 100 条 digest（> 64）跨副本冷 L1 读写 100% 命中，包含尾部 65-100 条。
	sharedCache := newStubEncryptedContentOwnerGatewayCache()
	replicaA := NewOpenAIWSStateStore(sharedCache)
	replicaB := NewOpenAIWSStateStore(sharedCache)

	digests := make([]string, 100)
	for i := range digests {
		digests[i] = fmt.Sprintf("chunk_digest_%03d", i)
	}
	replicaA.BindEncryptedContentOwners(context.Background(), digests, 505, time.Hour)
	waitOpenAIWSStateStoreEncryptedOwnerPersistForTest(replicaA)

	owners := replicaB.GetEncryptedContentOwners(context.Background(), digests)
	require.Len(t, owners, 100)
	for i, d := range digests {
		require.Equal(t, int64(505), owners[d], "digest index %d (%s) must be resolved on cold replica", i, d)
	}
}

func TestOpenAIWSStateStore_EncryptedContentOwners_DefaultTTL24hAndL1Backfill2h(t *testing.T) {
	require.Equal(t, 24*time.Hour, openAIEncryptedContentOwnerDefaultTTL)
	require.Equal(t, 2*time.Hour, openAIEncryptedContentOwnerL1BackfillTTL)

	sharedCache := newStubEncryptedContentOwnerGatewayCache()
	writerRaw := NewOpenAIWSStateStore(sharedCache)
	writer, ok := writerRaw.(*defaultOpenAIWSStateStore)
	require.True(t, ok)

	// ttl <= 0 must default to 24h in both L1 and Redis write.
	beforeWrite := time.Now()
	writer.BindEncryptedContentOwners(context.Background(), []string{"d_24h"}, 707, 0)
	waitOpenAIWSStateStoreEncryptedOwnerPersistForTest(writerRaw)

	sharedCache.mu.Lock()
	require.Equal(t, 24*time.Hour, sharedCache.lastBindTTL)
	sharedCache.mu.Unlock()

	writer.encryptedContentOwnersMu.RLock()
	l1Binding, exists := writer.encryptedContentOwners["d_24h"]
	writer.encryptedContentOwnersMu.RUnlock()
	require.True(t, exists)
	require.Equal(t, int64(707), l1Binding.ownerAccountID)
	l1Remaining := l1Binding.expiresAt.Sub(beforeWrite)
	require.Greater(t, l1Remaining, 23*time.Hour+55*time.Minute)
	require.LessOrEqual(t, l1Remaining, 24*time.Hour+5*time.Second)

	// Cold replica回源命中 Redis 后回填 L1 的 TTL 应为 2h。
	readerRaw := NewOpenAIWSStateStore(sharedCache)
	reader, ok := readerRaw.(*defaultOpenAIWSStateStore)
	require.True(t, ok)

	beforeRead := time.Now()
	owners := reader.GetEncryptedContentOwners(context.Background(), []string{"d_24h"})
	require.Equal(t, map[string]int64{"d_24h": 707}, owners)

	reader.encryptedContentOwnersMu.RLock()
	backfillBinding, exists := reader.encryptedContentOwners["d_24h"]
	reader.encryptedContentOwnersMu.RUnlock()
	require.True(t, exists)
	backfillRemaining := backfillBinding.expiresAt.Sub(beforeRead)
	require.Greater(t, backfillRemaining, 115*time.Minute)
	require.LessOrEqual(t, backfillRemaining, 2*time.Hour+5*time.Second)
}

type stubHandoffCheckpointGatewayCache struct {
	stubGatewayCache
	mu             sync.Mutex
	checkpoints    map[string]string
	locks          map[string]time.Time
	bindDelay      time.Duration
	claimDelay     time.Duration
	bindCalls      int
	getCalls       int
	claimCalls     int
	lastBindTTL    time.Duration
	lastBindCtxErr error
	lastClaimTTL   time.Duration
	lastClaimDelta time.Duration
	getErr         error
	claimErr       error
}

func newStubHandoffCheckpointGatewayCache() *stubHandoffCheckpointGatewayCache {
	return &stubHandoffCheckpointGatewayCache{
		checkpoints: make(map[string]string),
		locks:       make(map[string]time.Time),
	}
}

func (c *stubHandoffCheckpointGatewayCache) BindHandoffCheckpoint(ctx context.Context, compactionDigest, summary string, ttl time.Duration) error {
	if c.bindDelay > 0 {
		time.Sleep(c.bindDelay)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bindCalls++
	c.lastBindTTL = ttl
	c.lastBindCtxErr = ctx.Err()
	c.checkpoints[compactionDigest] = summary
	return nil
}

func (c *stubHandoffCheckpointGatewayCache) GetHandoffCheckpoint(_ context.Context, compactionDigest string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getCalls++
	if c.getErr != nil {
		return "", c.getErr
	}
	return c.checkpoints[compactionDigest], nil
}

func (c *stubHandoffCheckpointGatewayCache) TryClaimHandoffCheckpointGeneration(ctx context.Context, compactionDigest string, ttl time.Duration) (bool, error) {
	c.mu.Lock()
	delay := c.claimDelay
	c.mu.Unlock()
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timer.C:
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.claimCalls++
	c.lastClaimTTL = ttl
	if deadline, ok := ctx.Deadline(); ok {
		c.lastClaimDelta = time.Until(deadline)
	}
	if c.claimErr != nil {
		return false, c.claimErr
	}
	if c.locks == nil {
		c.locks = make(map[string]time.Time)
	}
	now := time.Now()
	if exp, ok := c.locks[compactionDigest]; ok && now.Before(exp) {
		return false, nil
	}
	c.locks[compactionDigest] = now.Add(ttl)
	return true, nil
}

func TestOpenAIWSStateStore_HandoffCheckpoint_AsyncPersistBackfillAndFailOpen(t *testing.T) {
	sharedCache := newStubHandoffCheckpointGatewayCache()
	sharedCache.bindDelay = 120 * time.Millisecond

	writerRaw := NewOpenAIWSStateStore(sharedCache)
	writer, ok := writerRaw.(*defaultOpenAIWSStateStore)
	require.True(t, ok)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	writer.BindHandoffCheckpoint(canceledCtx, "comp_digest_1", "checkpoint summary v1", 0)
	elapsed := time.Since(start)
	require.Less(t, elapsed, 40*time.Millisecond, "BindHandoffCheckpoint must write L1 synchronously without blocking on slow Redis")
	require.Equal(t, "checkpoint summary v1", writer.GetHandoffCheckpoint(context.Background(), "comp_digest_1"))

	waitOpenAIWSStateStoreHandoffCheckpointPersistForTest(writerRaw)
	sharedCache.mu.Lock()
	require.Equal(t, 1, sharedCache.bindCalls)
	require.NoError(t, sharedCache.lastBindCtxErr)
	require.Equal(t, 24*time.Hour, sharedCache.lastBindTTL)
	require.Equal(t, "checkpoint summary v1", sharedCache.checkpoints["comp_digest_1"])
	sharedCache.mu.Unlock()

	// Cold replica misses L1, hits Redis, and backfills L1 with 2h TTL.
	readerRaw := NewOpenAIWSStateStore(sharedCache)
	reader, ok := readerRaw.(*defaultOpenAIWSStateStore)
	require.True(t, ok)

	beforeRead := time.Now()
	got := reader.GetHandoffCheckpoint(context.Background(), "comp_digest_1")
	require.Equal(t, "checkpoint summary v1", got)
	require.Equal(t, "checkpoint summary v1", reader.GetHandoffCheckpoint(context.Background(), "comp_digest_1"))

	sharedCache.mu.Lock()
	require.Equal(t, 1, sharedCache.getCalls, "second read must hit backfilled L1 without touching Redis")
	sharedCache.mu.Unlock()

	reader.handoffCheckpointsMu.RLock()
	bf, exists := reader.handoffCheckpoints["comp_digest_1"]
	reader.handoffCheckpointsMu.RUnlock()
	require.True(t, exists)
	bfRem := bf.expiresAt.Sub(beforeRead)
	require.Greater(t, bfRem, 115*time.Minute)
	require.LessOrEqual(t, bfRem, 2*time.Hour+5*time.Second)

	// Redis read error fails open cleanly to "".
	sharedCache.mu.Lock()
	sharedCache.getErr = errors.New("redis unavailable")
	sharedCache.mu.Unlock()
	require.Empty(t, reader.GetHandoffCheckpoint(context.Background(), "comp_digest_missing"))
}

func TestOpenAIWSStateStore_HandoffCheckpoint_BoundedCapacityAndIncrementalCleanup(t *testing.T) {
	raw := NewOpenAIWSStateStore(nil)
	store, ok := raw.(*defaultOpenAIWSStateStore)
	require.True(t, ok)

	expiredAt := time.Now().Add(-time.Minute)
	store.handoffCheckpointsMu.Lock()
	for i := 0; i < openAIHandoffCheckpointMaxEntries; i++ {
		store.handoffCheckpoints[fmt.Sprintf("ckpt_%04d", i)] = openAIHandoffCheckpointBinding{
			summary:   "old",
			expiresAt: expiredAt,
		}
	}
	store.handoffCheckpointsMu.Unlock()

	// Adding beyond 4096 must keep map strictly bounded at 4096.
	store.BindHandoffCheckpoint(context.Background(), "ckpt_new", "fresh", time.Hour)
	store.handoffCheckpointsMu.RLock()
	require.Equal(t, openAIHandoffCheckpointMaxEntries, len(store.handoffCheckpoints))
	store.handoffCheckpointsMu.RUnlock()

	// Incremental maybeCleanup must sweep expired handoff checkpoints.
	for i := 0; i < 16; i++ {
		store.lastCleanupUnixNano.Store(time.Now().Add(-2 * openAIWSStateStoreCleanupInterval).UnixNano())
		store.maybeCleanup()
	}
	store.handoffCheckpointsMu.RLock()
	remaining := len(store.handoffCheckpoints)
	_, hasFresh := store.handoffCheckpoints["ckpt_new"]
	store.handoffCheckpointsMu.RUnlock()
	require.Equal(t, 1, remaining)
	require.True(t, hasFresh)
}

func TestOpenAIWSStateStore_HandoffCheckpoint_DistributedSingleflightClaimAndFailOpen(t *testing.T) {
	// Nil cache fails open to local singleflight.
	nilStore := NewOpenAIWSStateStore(nil)
	require.True(t, nilStore.TryClaimHandoffCheckpointGeneration(context.Background(), "digest_nil_cache", time.Minute))
	require.False(t, nilStore.TryClaimHandoffCheckpointGeneration(context.Background(), "   ", time.Minute))

	// Shared Redis cache: Pod A claims, Pod B is rejected; <=500ms timeout cap enforced.
	sharedCache := newStubHandoffCheckpointGatewayCache()
	podA := NewOpenAIWSStateStore(sharedCache)
	podB := NewOpenAIWSStateStore(sharedCache)

	longCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	require.True(t, podA.TryClaimHandoffCheckpointGeneration(longCtx, "digest_shared_1", 0))
	require.False(t, podB.TryClaimHandoffCheckpointGeneration(longCtx, "digest_shared_1", 60*time.Second))

	sharedCache.mu.Lock()
	require.Equal(t, 2, sharedCache.claimCalls)
	require.Greater(t, sharedCache.lastClaimDelta, time.Duration(0))
	require.LessOrEqual(t, sharedCache.lastClaimDelta, openAIHandoffCheckpointLockTimeout)
	sharedCache.claimErr = errors.New("redis down")
	sharedCache.mu.Unlock()

	// Redis error fails open -> returns true so local singleflight handles dedup.
	require.True(t, podB.TryClaimHandoffCheckpointGeneration(context.Background(), "digest_shared_1", time.Minute))

	// Slow Redis exceeding 500ms cap fails open cleanly without hanging.
	slowCache := newStubHandoffCheckpointGatewayCache()
	slowCache.claimDelay = 2 * time.Second
	slowStore := NewOpenAIWSStateStore(slowCache)
	start := time.Now()
	require.True(t, slowStore.TryClaimHandoffCheckpointGeneration(context.Background(), "digest_slow", time.Minute))
	require.Less(t, time.Since(start), 900*time.Millisecond)
}
