package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	openAIWSResponseAccountCachePrefix         = "openai:response:"
	openAIHTTPResponseOwnerUserPrefix          = "openai:http-response-owner:user:"
	openAIHTTPResponseOwnerKeyPrefix           = "openai:http-response-owner:key:"
	openAIWSStateStoreCleanupInterval          = time.Minute
	openAIWSStateStoreCleanupMaxPerMap         = 512
	openAIWSStateStoreMaxEntriesPerMap         = 65536
	openAIWSStateStoreRedisTimeout             = 3 * time.Second
	openAIEncryptedContentOwnerDefaultTTL      = 24 * time.Hour
	openAIEncryptedContentOwnerL1BackfillTTL   = 2 * time.Hour
	openAIEncryptedContentOwnerWriteTimeout    = 2 * time.Second
	openAIEncryptedContentOwnerReadTimeout     = 500 * time.Millisecond
	openAIEncryptedContentOwnerMaxDigests      = 512
	openAIEncryptedContentOwnerMaxAsyncPersist = 32
	openAIHandoffCheckpointMaxEntries          = 4096
	openAIHandoffCheckpointMaxBytes            = 8192
	openAIHandoffCheckpointDefaultTTL          = 24 * time.Hour
	openAIHandoffCheckpointL1BackfillTTL       = 2 * time.Hour
	openAIHandoffCheckpointWriteTimeout        = 2 * time.Second
	openAIHandoffCheckpointReadTimeout         = 500 * time.Millisecond
	openAIHandoffCheckpointMaxAsyncPersist     = 16
	openAIHandoffCheckpointLockDefaultTTL      = 60 * time.Second
	openAIHandoffCheckpointLockTimeout         = 500 * time.Millisecond
)

type openAIWSAccountBinding struct {
	accountID int64
	expiresAt time.Time
}

type openAIHTTPResponseOwnerBinding struct {
	userID    int64
	apiKeyID  int64
	expiresAt time.Time
}

type openAIWSConnBinding struct {
	connID    string
	expiresAt time.Time
}

type openAIWSTurnStateBinding struct {
	turnState string
	expiresAt time.Time
}

type openAIWSSessionConnBinding struct {
	connID    string
	expiresAt time.Time
}

// openAIWSInvalidEncryptedBinding 记录一个会话中已被上游判定失效的
// encrypted_content 摘要（invalid_encrypted_content lineage）。
type openAIWSInvalidEncryptedBinding struct {
	digests   map[string]struct{}
	expiresAt time.Time
}

// openAIEncryptedContentOwnerBinding 记录单条 encrypted_content 摘要对应的
// 规范签发账号 ID 及本地 L1 缓存过期时间。
type openAIEncryptedContentOwnerBinding struct {
	ownerAccountID int64
	expiresAt      time.Time
}

// openAIHandoffCheckpointBinding 记录单条 compaction 密文摘要对应的明文交班摘要及 L1 过期时间。
type openAIHandoffCheckpointBinding struct {
	summary   string
	expiresAt time.Time
}

// OpenAIEncryptedContentOwnerCache 是 GatewayCache 的可选 Redis 子接口，
// 用于多副本共享 OpenAI encrypted_content 摘要 -> 规范签发账号归属映射。
// 不修改 GatewayCache 主接口，保持所有既有测试 mock 向后兼容。
type OpenAIEncryptedContentOwnerCache interface {
	BindEncryptedContentOwners(ctx context.Context, digests []string, ownerAccountID int64, ttl time.Duration) error
	GetEncryptedContentOwners(ctx context.Context, digests []string) (map[string]int64, error)
}

// OpenAIHandoffCheckpointCache 是 GatewayCache 的可选 Redis 子接口，
// 用于多副本共享 OpenAI compaction 密文摘要 -> 明文交班摘要映射及分布式单飞锁。
// 不修改 GatewayCache 主接口，保持所有既有测试 mock 向后兼容。
type OpenAIHandoffCheckpointCache interface {
	BindHandoffCheckpoint(ctx context.Context, compactionDigest, summary string, ttl time.Duration) error
	GetHandoffCheckpoint(ctx context.Context, compactionDigest string) (string, error)
	TryClaimHandoffCheckpointGeneration(ctx context.Context, compactionDigest string, ttl time.Duration) (bool, error)
}

// openAIWSInvalidEncryptedDigestsPerSession 是单会话摘要集合的存储自保护上限。
// 超出后新增摘要被忽略，仅退化为"该项下次仍触发一次上游拒绝后的常规 recovery"，
// 不影响正确性。
const openAIWSInvalidEncryptedDigestsPerSession = 512

// OpenAIWSStateStore 管理 WSv2 的粘连状态。
// - response_id -> account_id 用于续链路由
// - response_id -> conn_id 用于连接内上下文复用
//
// response_id -> account_id 优先走 GatewayCache（Redis），同时维护本地热缓存。
// response_id -> conn_id 仅在本进程内有效。
type OpenAIWSStateStore interface {
	BindResponseAccount(ctx context.Context, groupID int64, responseID string, accountID int64, ttl time.Duration) error
	GetResponseAccount(ctx context.Context, groupID int64, responseID string) (int64, error)
	DeleteResponseAccount(ctx context.Context, groupID int64, responseID string) error
	BindHTTPResponseOwner(ctx context.Context, groupID int64, responseID string, userID, apiKeyID int64, ttl time.Duration) error
	GetHTTPResponseOwner(ctx context.Context, groupID int64, responseID string) (userID, apiKeyID int64, found bool, err error)

	BindResponseConn(responseID, connID string, ttl time.Duration)
	GetResponseConn(responseID string) (string, bool)
	DeleteResponseConn(responseID string)

	BindSessionTurnState(groupID, accountID int64, sessionHash, turnState string, ttl time.Duration)
	GetSessionTurnState(groupID, accountID int64, sessionHash string) (string, bool)
	DeleteSessionTurnState(groupID, accountID int64, sessionHash string)

	BindSessionConn(groupID int64, sessionHash, connID string, ttl time.Duration)
	GetSessionConn(groupID int64, sessionHash string) (string, bool)
	DeleteSessionConn(groupID int64, sessionHash string)

	// invalid_encrypted_content lineage：按会话记录已被上游拒绝的
	// encrypted_content 摘要，后续 turn 进场时仅剥离命中项，避免同一失效
	// 密文随客户端历史反复触发"整包被拒→剥离→重试/重连"。仅进程内有效。
	MarkSessionInvalidEncryptedContent(groupID int64, sessionHash string, digests []string, ttl time.Duration)
	GetSessionInvalidEncryptedContentDigests(groupID int64, sessionHash string) map[string]struct{}
	// HasAnySessionInvalidEncryptedContent 是热路径快速探测：全局无记录时
	// 调用方可跳过会话哈希计算与摘要匹配。
	HasAnySessionInvalidEncryptedContent() bool

	// encrypted_content 事前归属追踪：记录每条密文摘要的规范签发账号 ID，
	// 供跨账号切换发前主动预剥离使用。先读写进程内有界 L1 缓存，未命中时
	// 可选回源 OpenAIEncryptedContentOwnerCache（Redis）并回填 L1。
	BindEncryptedContentOwners(ctx context.Context, digests []string, ownerAccountID int64, ttl time.Duration)
	GetEncryptedContentOwners(ctx context.Context, digests []string) map[string]int64

	// compaction 交班摘要缓存：记录 compaction 密文摘要对应的明文交班摘要，
	// 供跨账号切换剥离他号 compaction 时原地无缝注入。先读写有界 L1（4096），
	// 未命中时回源 OpenAIHandoffCheckpointCache（Redis）并回填 L1（2h）。
	BindHandoffCheckpoint(ctx context.Context, compactionDigest, summary string, ttl time.Duration)
	GetHandoffCheckpoint(ctx context.Context, compactionDigest string) string
	// TryClaimHandoffCheckpointGeneration 尝试在多副本 Redis 中认领单飞锁，
	// 避免多副本并发为同一 compactionDigest 重复发起后台交班请求；
	// Redis 不可用或出错时 Fail-Open 返回 true，由本机 openaiHandoffInFlight 兜底。
	TryClaimHandoffCheckpointGeneration(ctx context.Context, compactionDigest string, ttl time.Duration) bool
}

type defaultOpenAIWSStateStore struct {
	cache GatewayCache

	responseToAccountMu  sync.RWMutex
	responseToAccount    map[string]openAIWSAccountBinding
	responseOwnerMu      sync.RWMutex
	responseOwners       map[string]openAIHTTPResponseOwnerBinding
	responseToConnMu     sync.RWMutex
	responseToConn       map[string]openAIWSConnBinding
	sessionToTurnStateMu sync.RWMutex
	sessionToTurnState   map[string]openAIWSTurnStateBinding
	sessionToConnMu      sync.RWMutex
	sessionToConn        map[string]openAIWSSessionConnBinding

	sessionInvalidEncryptedMu sync.RWMutex
	sessionInvalidEncrypted   map[string]openAIWSInvalidEncryptedBinding

	encryptedContentOwnersMu sync.RWMutex
	encryptedContentOwners   map[string]openAIEncryptedContentOwnerBinding

	encOwnerPersistSemOnce sync.Once
	encOwnerPersistSem     chan struct{}
	encOwnerPersistWG      sync.WaitGroup

	handoffCheckpointsMu sync.RWMutex
	handoffCheckpoints   map[string]openAIHandoffCheckpointBinding

	handoffPersistSemOnce sync.Once
	handoffPersistSem     chan struct{}
	handoffPersistWG      sync.WaitGroup

	lastCleanupUnixNano atomic.Int64
}

// NewOpenAIWSStateStore 创建默认 WS 状态存储。
func NewOpenAIWSStateStore(cache GatewayCache) OpenAIWSStateStore {
	store := &defaultOpenAIWSStateStore{
		cache:                   cache,
		responseToAccount:       make(map[string]openAIWSAccountBinding, 256),
		responseOwners:          make(map[string]openAIHTTPResponseOwnerBinding, 256),
		responseToConn:          make(map[string]openAIWSConnBinding, 256),
		sessionToTurnState:      make(map[string]openAIWSTurnStateBinding, 256),
		sessionToConn:           make(map[string]openAIWSSessionConnBinding, 256),
		sessionInvalidEncrypted: make(map[string]openAIWSInvalidEncryptedBinding),
		encryptedContentOwners:  make(map[string]openAIEncryptedContentOwnerBinding),
		encOwnerPersistSem:      make(chan struct{}, openAIEncryptedContentOwnerMaxAsyncPersist),
		handoffCheckpoints:      make(map[string]openAIHandoffCheckpointBinding),
		handoffPersistSem:       make(chan struct{}, openAIHandoffCheckpointMaxAsyncPersist),
	}
	store.lastCleanupUnixNano.Store(time.Now().UnixNano())
	return store
}

func (s *defaultOpenAIWSStateStore) handoffCheckpointPersistSem() chan struct{} {
	s.handoffPersistSemOnce.Do(func() {
		if s.handoffPersistSem == nil {
			s.handoffPersistSem = make(chan struct{}, openAIHandoffCheckpointMaxAsyncPersist)
		}
	})
	return s.handoffPersistSem
}

// waitHandoffCheckpointPersistForTest 等待已派发的异步 Redis 交班摘要持久化全部完成，仅用于单测确定性校验。
func (s *defaultOpenAIWSStateStore) waitHandoffCheckpointPersistForTest() {
	if s == nil {
		return
	}
	s.handoffPersistWG.Wait()
}

func waitOpenAIWSStateStoreHandoffCheckpointPersistForTest(store OpenAIWSStateStore) {
	if ds, ok := store.(*defaultOpenAIWSStateStore); ok {
		ds.waitHandoffCheckpointPersistForTest()
	}
}

func (s *defaultOpenAIWSStateStore) encryptedContentOwnerPersistSem() chan struct{} {
	s.encOwnerPersistSemOnce.Do(func() {
		if s.encOwnerPersistSem == nil {
			s.encOwnerPersistSem = make(chan struct{}, openAIEncryptedContentOwnerMaxAsyncPersist)
		}
	})
	return s.encOwnerPersistSem
}

// waitEncryptedOwnerPersistForTest 等待已派发的异步 Redis 归属持久化全部完成，仅用于单测确定性校验。
func (s *defaultOpenAIWSStateStore) waitEncryptedOwnerPersistForTest() {
	if s == nil {
		return
	}
	s.encOwnerPersistWG.Wait()
}

func waitOpenAIWSStateStoreEncryptedOwnerPersistForTest(store OpenAIWSStateStore) {
	if ds, ok := store.(*defaultOpenAIWSStateStore); ok {
		ds.waitEncryptedOwnerPersistForTest()
	}
}

func (s *defaultOpenAIWSStateStore) BindHTTPResponseOwner(ctx context.Context, groupID int64, responseID string, userID, apiKeyID int64, ttl time.Duration) error {
	id := normalizeOpenAIWSResponseID(responseID)
	if id == "" || userID <= 0 || apiKeyID <= 0 {
		return nil
	}
	ttl = normalizeOpenAIWSTTL(ttl)
	s.maybeCleanup()

	mapKey := openAIWSResponseAccountMapKey(groupID, id)
	s.responseOwnerMu.Lock()
	ensureBindingCapacity(s.responseOwners, mapKey, openAIWSStateStoreMaxEntriesPerMap)
	s.responseOwners[mapKey] = openAIHTTPResponseOwnerBinding{
		userID: userID, apiKeyID: apiKeyID, expiresAt: time.Now().Add(ttl),
	}
	s.responseOwnerMu.Unlock()

	if s.cache == nil {
		return nil
	}
	cacheCtx, cancel := withOpenAIWSStateStoreRedisTimeout(ctx)
	defer cancel()
	if err := s.cache.SetSessionAccountID(cacheCtx, groupID, openAIHTTPResponseOwnerCacheKey(openAIHTTPResponseOwnerUserPrefix, id), userID, ttl); err != nil {
		return err
	}
	return s.cache.SetSessionAccountID(cacheCtx, groupID, openAIHTTPResponseOwnerCacheKey(openAIHTTPResponseOwnerKeyPrefix, id), apiKeyID, ttl)
}

func (s *defaultOpenAIWSStateStore) GetHTTPResponseOwner(ctx context.Context, groupID int64, responseID string) (int64, int64, bool, error) {
	id := normalizeOpenAIWSResponseID(responseID)
	if id == "" {
		return 0, 0, false, nil
	}
	s.maybeCleanup()

	now := time.Now()
	mapKey := openAIWSResponseAccountMapKey(groupID, id)
	s.responseOwnerMu.RLock()
	if binding, ok := s.responseOwners[mapKey]; ok && now.Before(binding.expiresAt) {
		s.responseOwnerMu.RUnlock()
		return binding.userID, binding.apiKeyID, true, nil
	}
	s.responseOwnerMu.RUnlock()

	if s.cache == nil {
		return 0, 0, false, nil
	}
	cacheCtx, cancel := withOpenAIWSStateStoreRedisTimeout(ctx)
	defer cancel()
	userID, err := s.cache.GetSessionAccountID(cacheCtx, groupID, openAIHTTPResponseOwnerCacheKey(openAIHTTPResponseOwnerUserPrefix, id))
	if err != nil || userID <= 0 {
		return 0, 0, false, err
	}
	apiKeyID, err := s.cache.GetSessionAccountID(cacheCtx, groupID, openAIHTTPResponseOwnerCacheKey(openAIHTTPResponseOwnerKeyPrefix, id))
	if err != nil || apiKeyID <= 0 {
		return 0, 0, false, err
	}

	s.responseOwnerMu.Lock()
	ensureBindingCapacity(s.responseOwners, mapKey, openAIWSStateStoreMaxEntriesPerMap)
	s.responseOwners[mapKey] = openAIHTTPResponseOwnerBinding{
		userID: userID, apiKeyID: apiKeyID, expiresAt: now.Add(time.Minute),
	}
	s.responseOwnerMu.Unlock()
	return userID, apiKeyID, true, nil
}

func (s *defaultOpenAIWSStateStore) BindResponseAccount(ctx context.Context, groupID int64, responseID string, accountID int64, ttl time.Duration) error {
	id := normalizeOpenAIWSResponseID(responseID)
	if id == "" || accountID <= 0 {
		return nil
	}
	ttl = normalizeOpenAIWSTTL(ttl)
	s.maybeCleanup()

	expiresAt := time.Now().Add(ttl)
	mapKey := openAIWSResponseAccountMapKey(groupID, id)
	s.responseToAccountMu.Lock()
	ensureBindingCapacity(s.responseToAccount, mapKey, openAIWSStateStoreMaxEntriesPerMap)
	s.responseToAccount[mapKey] = openAIWSAccountBinding{accountID: accountID, expiresAt: expiresAt}
	s.responseToAccountMu.Unlock()

	if s.cache == nil {
		return nil
	}
	cacheKey := openAIWSResponseAccountCacheKey(id)
	cacheCtx, cancel := withOpenAIWSStateStoreRedisTimeout(ctx)
	defer cancel()
	return s.cache.SetSessionAccountID(cacheCtx, groupID, cacheKey, accountID, ttl)
}

func cleanupExpiredHTTPResponseOwnerBindings(bindings map[string]openAIHTTPResponseOwnerBinding, now time.Time, maxScan int) {
	if len(bindings) == 0 || maxScan <= 0 {
		return
	}
	scanned := 0
	for key, binding := range bindings {
		if now.After(binding.expiresAt) {
			delete(bindings, key)
		}
		scanned++
		if scanned >= maxScan {
			break
		}
	}
}

func (s *defaultOpenAIWSStateStore) GetResponseAccount(ctx context.Context, groupID int64, responseID string) (int64, error) {
	id := normalizeOpenAIWSResponseID(responseID)
	if id == "" {
		return 0, nil
	}
	s.maybeCleanup()

	now := time.Now()
	mapKey := openAIWSResponseAccountMapKey(groupID, id)
	s.responseToAccountMu.RLock()
	if binding, ok := s.responseToAccount[mapKey]; ok {
		if now.Before(binding.expiresAt) {
			accountID := binding.accountID
			s.responseToAccountMu.RUnlock()
			return accountID, nil
		}
	}
	s.responseToAccountMu.RUnlock()

	if s.cache == nil {
		return 0, nil
	}

	cacheKey := openAIWSResponseAccountCacheKey(id)
	cacheCtx, cancel := withOpenAIWSStateStoreRedisTimeout(ctx)
	defer cancel()
	accountID, err := s.cache.GetSessionAccountID(cacheCtx, groupID, cacheKey)
	if err != nil || accountID <= 0 {
		// 缓存读取失败不阻断主流程，按未命中降级。
		return 0, nil
	}
	return accountID, nil
}

func (s *defaultOpenAIWSStateStore) DeleteResponseAccount(ctx context.Context, groupID int64, responseID string) error {
	id := normalizeOpenAIWSResponseID(responseID)
	if id == "" {
		return nil
	}
	s.responseToAccountMu.Lock()
	delete(s.responseToAccount, openAIWSResponseAccountMapKey(groupID, id))
	s.responseToAccountMu.Unlock()

	if s.cache == nil {
		return nil
	}
	cacheCtx, cancel := withOpenAIWSStateStoreRedisTimeout(ctx)
	defer cancel()
	return s.cache.DeleteSessionAccountID(cacheCtx, groupID, openAIWSResponseAccountCacheKey(id))
}

func (s *defaultOpenAIWSStateStore) BindResponseConn(responseID, connID string, ttl time.Duration) {
	id := normalizeOpenAIWSResponseID(responseID)
	conn := strings.TrimSpace(connID)
	if id == "" || conn == "" {
		return
	}
	ttl = normalizeOpenAIWSTTL(ttl)
	s.maybeCleanup()

	s.responseToConnMu.Lock()
	ensureBindingCapacity(s.responseToConn, id, openAIWSStateStoreMaxEntriesPerMap)
	s.responseToConn[id] = openAIWSConnBinding{
		connID:    conn,
		expiresAt: time.Now().Add(ttl),
	}
	s.responseToConnMu.Unlock()
}

func (s *defaultOpenAIWSStateStore) GetResponseConn(responseID string) (string, bool) {
	id := normalizeOpenAIWSResponseID(responseID)
	if id == "" {
		return "", false
	}
	s.maybeCleanup()

	now := time.Now()
	s.responseToConnMu.RLock()
	binding, ok := s.responseToConn[id]
	s.responseToConnMu.RUnlock()
	if !ok || now.After(binding.expiresAt) || strings.TrimSpace(binding.connID) == "" {
		return "", false
	}
	return binding.connID, true
}

func (s *defaultOpenAIWSStateStore) DeleteResponseConn(responseID string) {
	id := normalizeOpenAIWSResponseID(responseID)
	if id == "" {
		return
	}
	s.responseToConnMu.Lock()
	delete(s.responseToConn, id)
	s.responseToConnMu.Unlock()
}

func (s *defaultOpenAIWSStateStore) BindSessionTurnState(groupID, accountID int64, sessionHash, turnState string, ttl time.Duration) {
	key := openAIWSSessionTurnStateKey(groupID, accountID, sessionHash)
	state := strings.TrimSpace(turnState)
	if key == "" || state == "" {
		return
	}
	ttl = normalizeOpenAIWSTTL(ttl)
	s.maybeCleanup()

	s.sessionToTurnStateMu.Lock()
	ensureBindingCapacity(s.sessionToTurnState, key, openAIWSStateStoreMaxEntriesPerMap)
	s.sessionToTurnState[key] = openAIWSTurnStateBinding{
		turnState: state,
		expiresAt: time.Now().Add(ttl),
	}
	s.sessionToTurnStateMu.Unlock()
}

func (s *defaultOpenAIWSStateStore) GetSessionTurnState(groupID, accountID int64, sessionHash string) (string, bool) {
	key := openAIWSSessionTurnStateKey(groupID, accountID, sessionHash)
	if key == "" {
		return "", false
	}
	s.maybeCleanup()

	now := time.Now()
	s.sessionToTurnStateMu.RLock()
	binding, ok := s.sessionToTurnState[key]
	s.sessionToTurnStateMu.RUnlock()
	if !ok || now.After(binding.expiresAt) || strings.TrimSpace(binding.turnState) == "" {
		return "", false
	}
	return binding.turnState, true
}

func (s *defaultOpenAIWSStateStore) DeleteSessionTurnState(groupID, accountID int64, sessionHash string) {
	key := openAIWSSessionTurnStateKey(groupID, accountID, sessionHash)
	if key == "" {
		return
	}
	s.sessionToTurnStateMu.Lock()
	delete(s.sessionToTurnState, key)
	s.sessionToTurnStateMu.Unlock()
}

func (s *defaultOpenAIWSStateStore) BindSessionConn(groupID int64, sessionHash, connID string, ttl time.Duration) {
	key := openAIWSSessionKey(groupID, sessionHash)
	conn := strings.TrimSpace(connID)
	if key == "" || conn == "" {
		return
	}
	ttl = normalizeOpenAIWSTTL(ttl)
	s.maybeCleanup()

	s.sessionToConnMu.Lock()
	ensureBindingCapacity(s.sessionToConn, key, openAIWSStateStoreMaxEntriesPerMap)
	s.sessionToConn[key] = openAIWSSessionConnBinding{
		connID:    conn,
		expiresAt: time.Now().Add(ttl),
	}
	s.sessionToConnMu.Unlock()
}

func (s *defaultOpenAIWSStateStore) GetSessionConn(groupID int64, sessionHash string) (string, bool) {
	key := openAIWSSessionKey(groupID, sessionHash)
	if key == "" {
		return "", false
	}
	s.maybeCleanup()

	now := time.Now()
	s.sessionToConnMu.RLock()
	binding, ok := s.sessionToConn[key]
	s.sessionToConnMu.RUnlock()
	if !ok || now.After(binding.expiresAt) || strings.TrimSpace(binding.connID) == "" {
		return "", false
	}
	return binding.connID, true
}

func (s *defaultOpenAIWSStateStore) DeleteSessionConn(groupID int64, sessionHash string) {
	key := openAIWSSessionKey(groupID, sessionHash)
	if key == "" {
		return
	}
	s.sessionToConnMu.Lock()
	delete(s.sessionToConn, key)
	s.sessionToConnMu.Unlock()
}

func (s *defaultOpenAIWSStateStore) MarkSessionInvalidEncryptedContent(groupID int64, sessionHash string, digests []string, ttl time.Duration) {
	key := openAIWSSessionKey(groupID, sessionHash)
	if key == "" || len(digests) == 0 {
		return
	}
	ttl = normalizeOpenAIWSTTL(ttl)
	s.maybeCleanup()

	now := time.Now()
	overflowed := 0
	s.sessionInvalidEncryptedMu.Lock()
	ensureBindingCapacity(s.sessionInvalidEncrypted, key, openAIWSStateStoreMaxEntriesPerMap)
	binding, ok := s.sessionInvalidEncrypted[key]
	if !ok || now.After(binding.expiresAt) || binding.digests == nil {
		binding = openAIWSInvalidEncryptedBinding{digests: make(map[string]struct{}, len(digests))}
	}
	for _, digest := range digests {
		digest = strings.TrimSpace(digest)
		if digest == "" {
			continue
		}
		if len(binding.digests) >= openAIWSInvalidEncryptedDigestsPerSession {
			if _, exists := binding.digests[digest]; !exists {
				overflowed++
			}
			continue
		}
		binding.digests[digest] = struct{}{}
	}
	binding.expiresAt = now.Add(ttl)
	s.sessionInvalidEncrypted[key] = binding
	s.sessionInvalidEncryptedMu.Unlock()

	// HasAny/Get 在每个 OpenAI 请求热路径上抢同一把锁，日志 IO 必须在锁外。
	if overflowed > 0 {
		logOpenAIWSModeInfo(
			"invalid_encrypted_lineage_capacity_overflow dropped_digests=%d capacity=%d",
			overflowed,
			openAIWSInvalidEncryptedDigestsPerSession,
		)
	}
}

func (s *defaultOpenAIWSStateStore) GetSessionInvalidEncryptedContentDigests(groupID int64, sessionHash string) map[string]struct{} {
	key := openAIWSSessionKey(groupID, sessionHash)
	if key == "" {
		return nil
	}
	s.maybeCleanup()

	now := time.Now()
	s.sessionInvalidEncryptedMu.RLock()
	defer s.sessionInvalidEncryptedMu.RUnlock()
	binding, ok := s.sessionInvalidEncrypted[key]
	if !ok || now.After(binding.expiresAt) || len(binding.digests) == 0 {
		return nil
	}
	digests := make(map[string]struct{}, len(binding.digests))
	for digest := range binding.digests {
		digests[digest] = struct{}{}
	}
	return digests
}

func (s *defaultOpenAIWSStateStore) HasAnySessionInvalidEncryptedContent() bool {
	s.sessionInvalidEncryptedMu.RLock()
	defer s.sessionInvalidEncryptedMu.RUnlock()
	return len(s.sessionInvalidEncrypted) > 0
}

func (s *defaultOpenAIWSStateStore) BindEncryptedContentOwners(ctx context.Context, digests []string, ownerAccountID int64, ttl time.Duration) {
	if s == nil || ownerAccountID <= 0 || len(digests) == 0 {
		return
	}
	normalized := normalizeOpenAIEncryptedContentDigests(digests)
	if len(normalized) == 0 {
		return
	}
	if ttl <= 0 {
		ttl = openAIEncryptedContentOwnerDefaultTTL
	}
	s.maybeCleanup()

	expiresAt := time.Now().Add(ttl)
	s.encryptedContentOwnersMu.Lock()
	if s.encryptedContentOwners == nil {
		s.encryptedContentOwners = make(map[string]openAIEncryptedContentOwnerBinding, len(normalized))
	}
	for _, digest := range normalized {
		ensureBindingCapacity(s.encryptedContentOwners, digest, openAIWSStateStoreMaxEntriesPerMap)
		s.encryptedContentOwners[digest] = openAIEncryptedContentOwnerBinding{
			ownerAccountID: ownerAccountID,
			expiresAt:      expiresAt,
		}
	}
	s.encryptedContentOwnersMu.Unlock()

	ownerCache, ok := s.cache.(OpenAIEncryptedContentOwnerCache)
	if !ok || ownerCache == nil {
		return
	}
	// L1 内存写入已在上方同步生效；Redis 持久化采用有界非阻塞异步派发，
	// 避免慢速/故障 Redis 在 SSE/WS 流式热路径上造成最长 2s 的同步卡顿。
	// 使用独立的 context.Background() + 2s 超时，确保客户端断开导致请求 ctx 取消时仍能落盘。
	sem := s.encryptedContentOwnerPersistSem()
	select {
	case sem <- struct{}{}:
		s.encOwnerPersistWG.Add(1)
		go func(digestsCopy []string, ownerID int64, writeTTL time.Duration) {
			defer func() {
				<-sem
				s.encOwnerPersistWG.Done()
			}()
			writeCtx, cancel := context.WithTimeout(context.Background(), openAIEncryptedContentOwnerWriteTimeout)
			defer cancel()
			_ = ownerCache.BindEncryptedContentOwners(writeCtx, digestsCopy, ownerID, writeTTL)
		}(normalized, ownerAccountID, ttl)
	default:
		// 异步写槽位满载时优雅降级为仅 L1，不阻塞流式转发、不泄漏 goroutine。
	}
}

func (s *defaultOpenAIWSStateStore) GetEncryptedContentOwners(ctx context.Context, digests []string) map[string]int64 {
	if s == nil || len(digests) == 0 {
		return nil
	}
	normalized := normalizeOpenAIEncryptedContentDigests(digests)
	if len(normalized) == 0 {
		return nil
	}
	s.maybeCleanup()

	now := time.Now()
	var result map[string]int64
	var missing []string
	s.encryptedContentOwnersMu.RLock()
	for _, digest := range normalized {
		if binding, ok := s.encryptedContentOwners[digest]; ok && binding.ownerAccountID > 0 && now.Before(binding.expiresAt) {
			if result == nil {
				result = make(map[string]int64, len(normalized))
			}
			result[digest] = binding.ownerAccountID
		} else {
			missing = append(missing, digest)
		}
	}
	s.encryptedContentOwnersMu.RUnlock()

	if len(missing) == 0 {
		return result
	}

	ownerCache, ok := s.cache.(OpenAIEncryptedContentOwnerCache)
	if !ok || ownerCache == nil {
		return result
	}
	parentCtx := ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	readCtx, cancel := context.WithTimeout(parentCtx, openAIEncryptedContentOwnerReadTimeout)
	remoteOwners, _ := ownerCache.GetEncryptedContentOwners(readCtx, missing)
	cancel()
	if len(remoteOwners) == 0 {
		return result
	}

	backfillExpiry := time.Now().Add(openAIEncryptedContentOwnerL1BackfillTTL)
	s.encryptedContentOwnersMu.Lock()
	if s.encryptedContentOwners == nil {
		s.encryptedContentOwners = make(map[string]openAIEncryptedContentOwnerBinding, len(remoteOwners))
	}
	for _, digest := range missing {
		ownerID := remoteOwners[digest]
		if ownerID <= 0 {
			continue
		}
		if result == nil {
			result = make(map[string]int64, len(remoteOwners))
		}
		result[digest] = ownerID
		ensureBindingCapacity(s.encryptedContentOwners, digest, openAIWSStateStoreMaxEntriesPerMap)
		s.encryptedContentOwners[digest] = openAIEncryptedContentOwnerBinding{
			ownerAccountID: ownerID,
			expiresAt:      backfillExpiry,
		}
	}
	s.encryptedContentOwnersMu.Unlock()
	return result
}

func truncateOpenAIUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		cut = i
	}
	if cut < len(s) {
		_, size := utf8.DecodeRuneInString(s[cut:])
		if cut+size <= maxBytes {
			cut += size
		}
	}
	return s[:cut]
}

func (s *defaultOpenAIWSStateStore) BindHandoffCheckpoint(ctx context.Context, compactionDigest, summary string, ttl time.Duration) {
	if s == nil {
		return
	}
	digest := strings.TrimSpace(compactionDigest)
	trimmedSummary := strings.TrimSpace(truncateOpenAIUTF8Bytes(strings.TrimSpace(summary), openAIHandoffCheckpointMaxBytes))
	if digest == "" || trimmedSummary == "" {
		return
	}
	if ttl <= 0 {
		ttl = openAIHandoffCheckpointDefaultTTL
	}
	s.maybeCleanup()

	expiresAt := time.Now().Add(ttl)
	s.handoffCheckpointsMu.Lock()
	if s.handoffCheckpoints == nil {
		s.handoffCheckpoints = make(map[string]openAIHandoffCheckpointBinding, 16)
	}
	ensureBindingCapacity(s.handoffCheckpoints, digest, openAIHandoffCheckpointMaxEntries)
	s.handoffCheckpoints[digest] = openAIHandoffCheckpointBinding{
		summary:   trimmedSummary,
		expiresAt: expiresAt,
	}
	s.handoffCheckpointsMu.Unlock()

	ckptCache, ok := s.cache.(OpenAIHandoffCheckpointCache)
	if !ok || ckptCache == nil {
		return
	}
	sem := s.handoffCheckpointPersistSem()
	select {
	case sem <- struct{}{}:
		s.handoffPersistWG.Add(1)
		go func(d, sum string, writeTTL time.Duration) {
			defer func() {
				<-sem
				s.handoffPersistWG.Done()
			}()
			writeCtx, cancel := context.WithTimeout(context.Background(), openAIHandoffCheckpointWriteTimeout)
			defer cancel()
			_ = ckptCache.BindHandoffCheckpoint(writeCtx, d, sum, writeTTL)
		}(digest, trimmedSummary, ttl)
	default:
		// 异步写槽位满载时优雅降级为仅 L1，不阻塞调用方、不泄漏 goroutine。
	}
}

func (s *defaultOpenAIWSStateStore) GetHandoffCheckpoint(ctx context.Context, compactionDigest string) string {
	if s == nil {
		return ""
	}
	digest := strings.TrimSpace(compactionDigest)
	if digest == "" {
		return ""
	}
	s.maybeCleanup()

	now := time.Now()
	s.handoffCheckpointsMu.RLock()
	if binding, ok := s.handoffCheckpoints[digest]; ok && binding.summary != "" && now.Before(binding.expiresAt) {
		summary := binding.summary
		s.handoffCheckpointsMu.RUnlock()
		return summary
	}
	s.handoffCheckpointsMu.RUnlock()

	ckptCache, ok := s.cache.(OpenAIHandoffCheckpointCache)
	if !ok || ckptCache == nil {
		return ""
	}
	parentCtx := ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	readCtx, cancel := context.WithTimeout(parentCtx, openAIHandoffCheckpointReadTimeout)
	remoteSummary, err := ckptCache.GetHandoffCheckpoint(readCtx, digest)
	cancel()
	if err != nil {
		return ""
	}
	trimmedSummary := strings.TrimSpace(truncateOpenAIUTF8Bytes(strings.TrimSpace(remoteSummary), openAIHandoffCheckpointMaxBytes))
	if trimmedSummary == "" {
		return ""
	}

	backfillExpiry := time.Now().Add(openAIHandoffCheckpointL1BackfillTTL)
	s.handoffCheckpointsMu.Lock()
	if s.handoffCheckpoints == nil {
		s.handoffCheckpoints = make(map[string]openAIHandoffCheckpointBinding, 16)
	}
	ensureBindingCapacity(s.handoffCheckpoints, digest, openAIHandoffCheckpointMaxEntries)
	s.handoffCheckpoints[digest] = openAIHandoffCheckpointBinding{
		summary:   trimmedSummary,
		expiresAt: backfillExpiry,
	}
	s.handoffCheckpointsMu.Unlock()
	return trimmedSummary
}

func (s *defaultOpenAIWSStateStore) TryClaimHandoffCheckpointGeneration(ctx context.Context, compactionDigest string, ttl time.Duration) bool {
	if s == nil {
		return true
	}
	digest := strings.TrimSpace(compactionDigest)
	if digest == "" {
		return false
	}
	ckptCache, ok := s.cache.(OpenAIHandoffCheckpointCache)
	if !ok || ckptCache == nil {
		return true
	}
	if ttl <= 0 {
		ttl = openAIHandoffCheckpointLockDefaultTTL
	}
	parentCtx := ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	lockCtx, cancel := context.WithTimeout(parentCtx, openAIHandoffCheckpointLockTimeout)
	claimed, err := ckptCache.TryClaimHandoffCheckpointGeneration(lockCtx, digest, ttl)
	cancel()
	if err != nil {
		// Redis 不可用或超时：Fail-Open 回退本机 openaiHandoffInFlight。
		return true
	}
	return claimed
}

func normalizeOpenAIEncryptedContentDigests(digests []string) []string {
	if len(digests) == 0 {
		return nil
	}
	if len(digests) <= openAIEncryptedContentOwnerMaxDigests {
		seen := make(map[string]struct{}, len(digests))
		out := make([]string, 0, len(digests))
		for _, raw := range digests {
			d := strings.TrimSpace(raw)
			if d == "" {
				continue
			}
			if _, dup := seen[d]; dup {
				continue
			}
			seen[d] = struct{}{}
			out = append(out, d)
		}
		return out
	}
	seen := make(map[string]struct{}, openAIEncryptedContentOwnerMaxDigests)
	out := make([]string, 0, openAIEncryptedContentOwnerMaxDigests)
	for i := len(digests) - 1; i >= 0; i-- {
		d := strings.TrimSpace(digests[i])
		if d == "" {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
		if len(out) >= openAIEncryptedContentOwnerMaxDigests {
			break
		}
	}
	for l, r := 0, len(out)-1; l < r; l, r = l+1, r-1 {
		out[l], out[r] = out[r], out[l]
	}
	return out
}

func (s *defaultOpenAIWSStateStore) maybeCleanup() {
	if s == nil {
		return
	}
	now := time.Now()
	last := time.Unix(0, s.lastCleanupUnixNano.Load())
	if now.Sub(last) < openAIWSStateStoreCleanupInterval {
		return
	}
	if !s.lastCleanupUnixNano.CompareAndSwap(last.UnixNano(), now.UnixNano()) {
		return
	}

	// 增量限额清理，避免高规模下一次性全量扫描导致长时间阻塞。
	s.responseToAccountMu.Lock()
	cleanupExpiredAccountBindings(s.responseToAccount, now, openAIWSStateStoreCleanupMaxPerMap)
	s.responseToAccountMu.Unlock()

	s.responseOwnerMu.Lock()
	cleanupExpiredHTTPResponseOwnerBindings(s.responseOwners, now, openAIWSStateStoreCleanupMaxPerMap)
	s.responseOwnerMu.Unlock()

	s.responseToConnMu.Lock()
	cleanupExpiredConnBindings(s.responseToConn, now, openAIWSStateStoreCleanupMaxPerMap)
	s.responseToConnMu.Unlock()

	s.sessionToTurnStateMu.Lock()
	cleanupExpiredTurnStateBindings(s.sessionToTurnState, now, openAIWSStateStoreCleanupMaxPerMap)
	s.sessionToTurnStateMu.Unlock()

	s.sessionToConnMu.Lock()
	cleanupExpiredSessionConnBindings(s.sessionToConn, now, openAIWSStateStoreCleanupMaxPerMap)
	s.sessionToConnMu.Unlock()

	s.sessionInvalidEncryptedMu.Lock()
	cleanupExpiredInvalidEncryptedBindings(s.sessionInvalidEncrypted, now, openAIWSStateStoreCleanupMaxPerMap)
	s.sessionInvalidEncryptedMu.Unlock()

	s.encryptedContentOwnersMu.Lock()
	cleanupExpiredEncryptedContentOwnerBindings(s.encryptedContentOwners, now, openAIWSStateStoreCleanupMaxPerMap)
	s.encryptedContentOwnersMu.Unlock()

	s.handoffCheckpointsMu.Lock()
	cleanupExpiredHandoffCheckpointBindings(s.handoffCheckpoints, now, openAIWSStateStoreCleanupMaxPerMap)
	s.handoffCheckpointsMu.Unlock()
}

func cleanupExpiredHandoffCheckpointBindings(bindings map[string]openAIHandoffCheckpointBinding, now time.Time, maxScan int) {
	if len(bindings) == 0 || maxScan <= 0 {
		return
	}
	scanned := 0
	for key, binding := range bindings {
		if now.After(binding.expiresAt) {
			delete(bindings, key)
		}
		scanned++
		if scanned >= maxScan {
			break
		}
	}
}

func cleanupExpiredEncryptedContentOwnerBindings(bindings map[string]openAIEncryptedContentOwnerBinding, now time.Time, maxScan int) {
	if len(bindings) == 0 || maxScan <= 0 {
		return
	}
	scanned := 0
	for key, binding := range bindings {
		if now.After(binding.expiresAt) {
			delete(bindings, key)
		}
		scanned++
		if scanned >= maxScan {
			break
		}
	}
}

func cleanupExpiredInvalidEncryptedBindings(bindings map[string]openAIWSInvalidEncryptedBinding, now time.Time, maxScan int) {
	if len(bindings) == 0 || maxScan <= 0 {
		return
	}
	scanned := 0
	for key, binding := range bindings {
		if now.After(binding.expiresAt) {
			delete(bindings, key)
		}
		scanned++
		if scanned >= maxScan {
			break
		}
	}
}

func cleanupExpiredAccountBindings(bindings map[string]openAIWSAccountBinding, now time.Time, maxScan int) {
	if len(bindings) == 0 || maxScan <= 0 {
		return
	}
	scanned := 0
	for key, binding := range bindings {
		if now.After(binding.expiresAt) {
			delete(bindings, key)
		}
		scanned++
		if scanned >= maxScan {
			break
		}
	}
}

func cleanupExpiredConnBindings(bindings map[string]openAIWSConnBinding, now time.Time, maxScan int) {
	if len(bindings) == 0 || maxScan <= 0 {
		return
	}
	scanned := 0
	for key, binding := range bindings {
		if now.After(binding.expiresAt) {
			delete(bindings, key)
		}
		scanned++
		if scanned >= maxScan {
			break
		}
	}
}

func cleanupExpiredTurnStateBindings(bindings map[string]openAIWSTurnStateBinding, now time.Time, maxScan int) {
	if len(bindings) == 0 || maxScan <= 0 {
		return
	}
	scanned := 0
	for key, binding := range bindings {
		if now.After(binding.expiresAt) {
			delete(bindings, key)
		}
		scanned++
		if scanned >= maxScan {
			break
		}
	}
}

func cleanupExpiredSessionConnBindings(bindings map[string]openAIWSSessionConnBinding, now time.Time, maxScan int) {
	if len(bindings) == 0 || maxScan <= 0 {
		return
	}
	scanned := 0
	for key, binding := range bindings {
		if now.After(binding.expiresAt) {
			delete(bindings, key)
		}
		scanned++
		if scanned >= maxScan {
			break
		}
	}
}

func ensureBindingCapacity[T any](bindings map[string]T, incomingKey string, maxEntries int) {
	if len(bindings) < maxEntries || maxEntries <= 0 {
		return
	}
	if _, exists := bindings[incomingKey]; exists {
		return
	}
	// 固定上限保护：淘汰任意一项，优先保证内存有界。
	for key := range bindings {
		delete(bindings, key)
		return
	}
}

func normalizeOpenAIWSResponseID(responseID string) string {
	return strings.TrimSpace(responseID)
}

func openAIWSResponseAccountCacheKey(responseID string) string {
	sum := sha256.Sum256([]byte(responseID))
	return openAIWSResponseAccountCachePrefix + hex.EncodeToString(sum[:])
}

func openAIHTTPResponseOwnerCacheKey(prefix, responseID string) string {
	sum := sha256.Sum256([]byte(responseID))
	return prefix + hex.EncodeToString(sum[:])
}

// openAIWSResponseAccountMapKey 本地热缓存按分组隔离的 key，与 Redis 层保持一致，避免跨组命中。
func openAIWSResponseAccountMapKey(groupID int64, responseID string) string {
	return fmt.Sprintf("%d:%s", groupID, responseID)
}

func normalizeOpenAIWSTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return time.Hour
	}
	return ttl
}

func openAIWSSessionKey(groupID int64, sessionHash string) string {
	hash := strings.TrimSpace(sessionHash)
	if hash == "" {
		return ""
	}
	return fmt.Sprintf("%d:%s", groupID, hash)
}

func openAIWSSessionTurnStateKey(groupID, accountID int64, sessionHash string) string {
	hash := strings.TrimSpace(sessionHash)
	if hash == "" || accountID <= 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d:%s", groupID, accountID, hash)
}

func withOpenAIWSStateStoreRedisTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, openAIWSStateStoreRedisTimeout)
}
