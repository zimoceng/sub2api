package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

const stickySessionPrefix = "sticky_session:"
const openAIResponsesSessionWindowPrefix = "openai_responses_session_window:"
const liveCallPrefix = "live:call:"

type gatewayCache struct {
	rdb *redis.Client
}

func NewGatewayCache(rdb *redis.Client) service.GatewayCache {
	return &gatewayCache{rdb: rdb}
}

// buildSessionKey 构建 session key，包含 groupID 实现分组隔离
// 格式: sticky_session:{groupID}:{sessionHash}
func buildSessionKey(groupID int64, sessionHash string) string {
	return fmt.Sprintf("%s%d:%s", stickySessionPrefix, groupID, sessionHash)
}

func buildOpenAIResponsesSessionWindowKey(groupID int64, sessionHash string) string {
	return fmt.Sprintf("%s%d:%s", openAIResponsesSessionWindowPrefix, groupID, sessionHash)
}

func (c *gatewayCache) GetSessionAccountID(ctx context.Context, groupID int64, sessionHash string) (int64, error) {
	key := buildSessionKey(groupID, sessionHash)
	accountID, err := c.rdb.Get(ctx, key).Int64()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return 0, service.ErrStickySessionNotFound
		}
		return 0, err
	}
	return accountID, nil
}

func (c *gatewayCache) SetSessionAccountID(ctx context.Context, groupID int64, sessionHash string, accountID int64, ttl time.Duration) error {
	key := buildSessionKey(groupID, sessionHash)
	return c.rdb.Set(ctx, key, accountID, ttl).Err()
}

func (c *gatewayCache) RefreshSessionTTL(ctx context.Context, groupID int64, sessionHash string, ttl time.Duration) error {
	key := buildSessionKey(groupID, sessionHash)
	return c.rdb.Expire(ctx, key, ttl).Err()
}

// DeleteSessionAccountID 删除粘性会话与账号的绑定关系。
// 当检测到绑定的账号不可用（如状态错误、禁用、不可调度等）时调用，
// 以便下次请求能够重新选择可用账号。
//
// DeleteSessionAccountID removes the sticky session binding for the given session.
// Called when the bound account becomes unavailable (e.g., error status, disabled,
// or unschedulable), allowing subsequent requests to select a new available account.
func (c *gatewayCache) DeleteSessionAccountID(ctx context.Context, groupID int64, sessionHash string) error {
	key := buildSessionKey(groupID, sessionHash)
	return c.rdb.Del(ctx, key).Err()
}

// compareAndBindStickySessionScript writes the served account unless another
// request rebound the key during the forward. ARGV[1] is the account, ARGV[2]
// the TTL in milliseconds and ARGV[3..] the accounts this request failed over
// from, which it may have written itself. A key already holding the account only
// gets its TTL refreshed; a missing key and one holding a replaceable account
// are written; any other value is left alone and 0 is returned.
var compareAndBindStickySessionScript = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if current == ARGV[1] then
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
  return 1
end
if current == false then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
  return 1
end
for i = 3, #ARGV do
  if current == ARGV[i] then
    redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
    return 1
  end
end
return 0
`)

func (c *gatewayCache) CompareAndBindSessionAccountID(ctx context.Context, groupID int64, sessionHash string, accountID int64, replaceableAccountIDs []int64, ttl time.Duration) (bool, error) {
	if c == nil || c.rdb == nil {
		return false, errors.New("gateway cache unavailable")
	}
	if strings.TrimSpace(sessionHash) == "" || ttl <= 0 {
		return false, errors.New("invalid sticky session bind")
	}
	// The bound values are stored as decimal strings (see SetSessionAccountID).
	args := make([]any, 0, 2+len(replaceableAccountIDs))
	args = append(args, strconv.FormatInt(accountID, 10), ttl.Milliseconds())
	for _, replaceableAccountID := range replaceableAccountIDs {
		args = append(args, strconv.FormatInt(replaceableAccountID, 10))
	}
	n, err := compareAndBindStickySessionScript.Run(
		ctx,
		c.rdb,
		[]string{buildSessionKey(groupID, sessionHash)},
		args...,
	).Int()
	return n == 1, err
}

var claimOpenAIResponsesSessionWindowScript = redis.NewScript(`
local previous = redis.call('GET', KEYS[1])
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return previous
`)

var compareAndRefreshOpenAIResponsesSessionWindowScript = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if current == false or current ~= ARGV[1] then
  return 0
end
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return 1
`)

var compareAndDeleteOpenAIResponsesSessionWindowScript = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if current == false or current ~= ARGV[1] then
  return 0
end
redis.call('DEL', KEYS[1])
return 1
`)

func (c *gatewayCache) ClaimOpenAIResponsesSessionWindow(ctx context.Context, groupID int64, sessionHash string, owner []byte, ttl time.Duration) ([]byte, error) {
	if c == nil || c.rdb == nil {
		return nil, errors.New("gateway cache unavailable")
	}
	if len(owner) == 0 || strings.TrimSpace(sessionHash) == "" || ttl <= 0 {
		return nil, errors.New("invalid OpenAI Responses session-window claim")
	}
	result, err := claimOpenAIResponsesSessionWindowScript.Run(
		ctx,
		c.rdb,
		[]string{buildOpenAIResponsesSessionWindowKey(groupID, sessionHash)},
		owner,
		ttl.Milliseconds(),
	).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	switch value := result.(type) {
	case nil:
		return nil, nil
	case string:
		return []byte(value), nil
	case []byte:
		return append([]byte(nil), value...), nil
	default:
		return nil, fmt.Errorf("unexpected OpenAI Responses session-window claim result %T", result)
	}
}

func (c *gatewayCache) CompareAndRefreshOpenAIResponsesSessionWindow(ctx context.Context, groupID int64, sessionHash string, expected []byte, ttl time.Duration) (bool, error) {
	if c == nil || c.rdb == nil {
		return false, errors.New("gateway cache unavailable")
	}
	if len(expected) == 0 || strings.TrimSpace(sessionHash) == "" || ttl <= 0 {
		return false, errors.New("invalid OpenAI Responses session-window refresh")
	}
	n, err := compareAndRefreshOpenAIResponsesSessionWindowScript.Run(
		ctx,
		c.rdb,
		[]string{buildOpenAIResponsesSessionWindowKey(groupID, sessionHash)},
		expected,
		ttl.Milliseconds(),
	).Int()
	return n == 1, err
}

func (c *gatewayCache) CompareAndDeleteOpenAIResponsesSessionWindow(ctx context.Context, groupID int64, sessionHash string, expected []byte) (bool, error) {
	if c == nil || c.rdb == nil {
		return false, errors.New("gateway cache unavailable")
	}
	if len(expected) == 0 || strings.TrimSpace(sessionHash) == "" {
		return false, errors.New("invalid OpenAI Responses session-window delete")
	}
	n, err := compareAndDeleteOpenAIResponsesSessionWindowScript.Run(
		ctx,
		c.rdb,
		[]string{buildOpenAIResponsesSessionWindowKey(groupID, sessionHash)},
		expected,
	).Int()
	return n == 1, err
}

var _ service.OpenAIWSSessionPreemptionCache = (*gatewayCache)(nil)
var _ service.GatewayStickySessionCompareCache = (*gatewayCache)(nil)
var _ service.OpenAIEncryptedContentOwnerCache = (*gatewayCache)(nil)
var _ service.OpenAIHandoffCheckpointCache = (*gatewayCache)(nil)
var _ service.GatewayActiveHeavySessionStore = (*gatewayCache)(nil)
var _ service.OpenAICodexTurnStateOriginCache = (*gatewayCache)(nil)

const (
	grokVideoPendingBillingPrefix = "grok_video_pending:"
	grokVideoBilledPrefix         = "grok_video_billed:"
)

func (c *gatewayCache) SetGrokVideoPendingBilling(ctx context.Context, key string, payload []byte, ttl time.Duration) error {
	if c == nil || c.rdb == nil {
		return errors.New("gateway cache unavailable")
	}
	key = strings.TrimSpace(key)
	if key == "" || len(payload) == 0 {
		return errors.New("invalid grok video pending billing payload")
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return c.rdb.Set(ctx, grokVideoPendingBillingPrefix+key, payload, ttl).Err()
}

func (c *gatewayCache) GetGrokVideoPendingBilling(ctx context.Context, key string) ([]byte, error) {
	if c == nil || c.rdb == nil {
		return nil, errors.New("gateway cache unavailable")
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, errors.New("invalid grok video pending billing key")
	}
	val, err := c.rdb.Get(ctx, grokVideoPendingBillingPrefix+key).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	return val, nil
}

func (c *gatewayCache) ClaimGrokVideoBilled(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if c == nil || c.rdb == nil {
		return false, errors.New("gateway cache unavailable")
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return false, errors.New("invalid grok video billed key")
	}
	if ttl <= 0 {
		ttl = 48 * time.Hour
	}
	return c.rdb.SetNX(ctx, grokVideoBilledPrefix+key, "1", ttl).Result()
}

func (c *gatewayCache) ReleaseGrokVideoBilled(ctx context.Context, key string) error {
	if c == nil || c.rdb == nil {
		return errors.New("gateway cache unavailable")
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("invalid grok video billed key")
	}
	return c.rdb.Del(ctx, grokVideoBilledPrefix+key).Err()
}

// Compile-time assertion: gatewayCache must implement CyberSessionBlockStore.
var _ service.CyberSessionBlockStore = (*gatewayCache)(nil)
var _ service.LiveCallStore = (*gatewayCache)(nil)
var _ service.GeminiResponsesStateCache = (*gatewayCache)(nil)

const (
	geminiResponsesStatePrefix     = "gemini_responses_state:"
	geminiResponsesStateDefaultTTL = 24 * time.Hour
)

func (c *gatewayCache) SetGeminiResponsesState(ctx context.Context, responseID string, payload []byte, ttl time.Duration) error {
	if c == nil || c.rdb == nil {
		return errors.New("gateway cache unavailable")
	}
	responseID = strings.TrimSpace(responseID)
	if responseID == "" || len(payload) == 0 {
		return nil
	}
	if ttl <= 0 {
		ttl = geminiResponsesStateDefaultTTL
	}
	return c.rdb.Set(ctx, geminiResponsesStatePrefix+responseID, payload, ttl).Err()
}

func (c *gatewayCache) GetGeminiResponsesState(ctx context.Context, responseID string) ([]byte, error) {
	if c == nil || c.rdb == nil {
		return nil, errors.New("gateway cache unavailable")
	}
	responseID = strings.TrimSpace(responseID)
	if responseID == "" {
		return nil, service.ErrGeminiResponsesStateNotFound
	}
	val, err := c.rdb.Get(ctx, geminiResponsesStatePrefix+responseID).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, service.ErrGeminiResponsesStateNotFound
		}
		return nil, err
	}
	return val, nil
}

const reasoningContentPrefix = "reasoning_content:"

// reasoningContentDefaultTTL 是 reasoning 缓存的默认过期时间。Codex 会话可能
// 跨多天恢复，取 7 天；调用方传入非正 TTL 时兜底。
const reasoningContentDefaultTTL = 7 * 24 * time.Hour

// SetReasoningContent 按 reasoning item id 缓存 reasoning 全文。
// itemID 或 content 为空时直接返回 nil（无可缓存内容，属正常情况而非错误）。
func (c *gatewayCache) SetReasoningContent(ctx context.Context, itemID string, content string, ttl time.Duration) error {
	if c == nil || c.rdb == nil {
		return errors.New("gateway cache unavailable")
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" || content == "" {
		return nil
	}
	if ttl <= 0 {
		ttl = reasoningContentDefaultTTL
	}
	return c.rdb.Set(ctx, reasoningContentPrefix+itemID, content, ttl).Err()
}

// GetReasoningContent 返回缓存的 reasoning 全文；未命中返回
// service.ErrReasoningContentNotFound。
func (c *gatewayCache) GetReasoningContent(ctx context.Context, itemID string) (string, error) {
	if c == nil || c.rdb == nil {
		return "", errors.New("gateway cache unavailable")
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return "", service.ErrReasoningContentNotFound
	}
	val, err := c.rdb.Get(ctx, reasoningContentPrefix+itemID).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return "", service.ErrReasoningContentNotFound
		}
		return "", err
	}
	return val, nil
}

const (
	cyberSessionBlockPrefix             = "cyber_session_block:"
	cyberSessionScopePrefix             = "cyber_session_scope:"
	cyberSessionTranscriptLengthsPrefix = "cyber_session_transcript_lengths:"
	cyberSessionRedisCommandMaxKeys     = 128
)

func cyberSessionTranscriptLengthsKey(apiKeyID int64) string {
	return cyberSessionTranscriptLengthsPrefix + strconv.FormatInt(apiKeyID, 10)
}

// SetCyberSessionBlocked writes exact blocks in bounded transactions. The
// transcript length index and the coarse scope are activated only after all
// exact blocks have been stored.
func (c *gatewayCache) SetCyberSessionBlocked(ctx context.Context, block service.CyberSessionBlock, ttl time.Duration) error {
	if len(block.Keys) == 0 {
		return nil
	}
	exactKeys := make([]string, 0, cyberSessionRedisCommandMaxKeys)
	flush := func() error {
		if len(exactKeys) == 0 {
			return nil
		}
		pipe := c.rdb.TxPipeline()
		for _, key := range exactKeys {
			pipe.Set(ctx, cyberSessionBlockPrefix+key, "1", ttl)
		}
		_, err := pipe.Exec(ctx)
		exactKeys = exactKeys[:0]
		return err
	}
	for _, key := range block.Keys {
		if key != "" {
			exactKeys = append(exactKeys, key)
			if len(exactKeys) == cyberSessionRedisCommandMaxKeys {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	if block.ScopeKey == "" {
		return nil
	}
	pipe := c.rdb.TxPipeline()
	if len(block.TranscriptLengths) > 0 {
		lengthsKey := cyberSessionTranscriptLengthsKey(block.APIKeyID)
		members := make([]any, len(block.TranscriptLengths))
		for i, length := range block.TranscriptLengths {
			members[i] = length
		}
		pipe.SAdd(ctx, lengthsKey, members...)
		pipe.Expire(ctx, lengthsKey, ttl)
	}
	pipe.Set(ctx, cyberSessionScopePrefix+block.ScopeKey, "1", ttl)
	_, err := pipe.Exec(ctx)
	return err
}

// cyberSessionTranscriptLengthsScript reads the API key's length index only
// when the source scope is active, keeping inactive sources to one EXISTS.
var cyberSessionTranscriptLengthsScript = redis.NewScript(`
	if redis.call('EXISTS', KEYS[1]) == 0 then
		return {}
	end
	return redis.call('SMEMBERS', KEYS[2])
`)

func (c *gatewayCache) CyberSessionTranscriptLengths(ctx context.Context, apiKeyID int64, scopeKey string) ([]int, error) {
	if scopeKey == "" {
		return nil, nil
	}
	members, err := cyberSessionTranscriptLengthsScript.Run(ctx, c.rdb, []string{
		cyberSessionScopePrefix + scopeKey,
		cyberSessionTranscriptLengthsKey(apiKeyID),
	}).StringSlice()
	if err != nil {
		return nil, err
	}
	lengths := make([]int, 0, len(members))
	for _, member := range members {
		length, err := strconv.Atoi(member)
		if err != nil {
			return nil, fmt.Errorf("invalid cyber transcript length %q: %w", member, err)
		}
		lengths = append(lengths, length)
	}
	return lengths, nil
}

// FindCyberSessionBlocked checks bounded batches in caller order and stops at
// the first blocked key, preserving the original earliest-match behavior.
func (c *gatewayCache) FindCyberSessionBlocked(ctx context.Context, keys []string) (string, error) {
	if len(keys) == 0 {
		return "", nil
	}
	for start := 0; start < len(keys); start += cyberSessionRedisCommandMaxKeys {
		end := start + cyberSessionRedisCommandMaxKeys
		if end > len(keys) {
			end = len(keys)
		}
		redisKeys := make([]string, end-start)
		for i, key := range keys[start:end] {
			redisKeys[i] = cyberSessionBlockPrefix + key
		}
		values, err := c.rdb.MGet(ctx, redisKeys...).Result()
		if err != nil {
			return "", err
		}
		for i, value := range values {
			if value != nil {
				return keys[start+i], nil
			}
		}
	}
	return "", nil
}

var claimLiveControllerScript = redis.NewScript(`
	local key = KEYS[1]
	local target = ARGV[1]
	local owner = ARGV[2]
	local current = redis.call('HGET', key, 'controller')
	if current == false or current == 'closed' then
		return 0
	end
	if target == 'observer' and current ~= 'pending' then
		return 0
	end
	if target == 'proxy' and current ~= 'pending' and current ~= 'observer' and
		(current ~= 'proxy' or redis.call('HGET', key, 'controller_owner') ~= owner) then
		return 0
	end
	redis.call('HSET', key, 'controller', target, 'controller_owner', owner)
	return 1
`)

var markLiveCallClosedScript = redis.NewScript(`
	local key = KEYS[1]
	if redis.call('EXISTS', key) == 0 then
		return 0
	end
	if redis.call('HGET', key, 'controller') == 'closed' then
		return 0
	end
	redis.call('HSET', key, 'controller', 'closed', 'controller_owner', '')
	redis.call('EXPIRE', key, ARGV[1])
	return 1
`)

var releaseLiveControllerScript = redis.NewScript(`
	local key = KEYS[1]
	if redis.call('HGET', key, 'controller') ~= 'proxy' or
		redis.call('HGET', key, 'controller_owner') ~= ARGV[1] then
		return 0
	end
	redis.call('HSET', key, 'controller', 'pending', 'controller_owner', '')
	return 1
`)

func liveCallKey(callHash string) string {
	return liveCallPrefix + callHash
}

func HashLiveCallID(callID string) string {
	sum := sha256.Sum256([]byte(callID))
	return hex.EncodeToString(sum[:])
}

func (c *gatewayCache) SaveLiveCall(ctx context.Context, record *service.LiveCallRecord, ttl time.Duration) error {
	if record == nil || record.CallHash == "" || record.CallID == "" {
		return fmt.Errorf("invalid live call record")
	}
	values := map[string]any{
		"call_id":          record.CallID,
		"account_id":       record.AccountID,
		"api_key_id":       record.APIKeyID,
		"user_id":          record.UserID,
		"group_id":         record.GroupID,
		"subscription_id":  record.SubscriptionID,
		"lease_id":         record.LeaseID,
		"model":            record.Model,
		"created_at":       record.CreatedAt.UnixMilli(),
		"expires_at":       record.ExpiresAt.UnixMilli(),
		"controller":       record.Controller,
		"controller_owner": record.ControllerOwner,
		"user_agent":       record.UserAgent,
		"ip_address":       record.IPAddress,
		"inbound_endpoint": record.InboundEndpoint,
		"attestation":      record.AttestationCiphertext,
	}
	key := liveCallKey(record.CallHash)
	pipe := c.rdb.TxPipeline()
	pipe.HSet(ctx, key, values)
	pipe.Expire(ctx, key, ttl)
	_, err := pipe.Exec(ctx)
	return err
}

func (c *gatewayCache) GetLiveCall(ctx context.Context, callHash string) (*service.LiveCallRecord, error) {
	values, err := c.rdb.HGetAll(ctx, liveCallKey(callHash)).Result()
	if err != nil {
		return nil, err
	}
	if len(values) == 0 {
		return nil, service.ErrLiveCallNotFound
	}
	parseInt := func(field string) int64 {
		value, _ := strconv.ParseInt(values[field], 10, 64)
		return value
	}
	createdAt := time.UnixMilli(parseInt("created_at"))
	expiresAt := time.UnixMilli(parseInt("expires_at"))
	return &service.LiveCallRecord{
		CallID:                values["call_id"],
		CallHash:              callHash,
		AccountID:             parseInt("account_id"),
		APIKeyID:              parseInt("api_key_id"),
		UserID:                parseInt("user_id"),
		GroupID:               parseInt("group_id"),
		SubscriptionID:        parseInt("subscription_id"),
		LeaseID:               values["lease_id"],
		Model:                 values["model"],
		CreatedAt:             createdAt,
		ExpiresAt:             expiresAt,
		Controller:            values["controller"],
		ControllerOwner:       values["controller_owner"],
		UserAgent:             values["user_agent"],
		IPAddress:             values["ip_address"],
		InboundEndpoint:       values["inbound_endpoint"],
		AttestationCiphertext: values["attestation"],
	}, nil
}

func (c *gatewayCache) ClaimLiveController(ctx context.Context, callHash, controller, owner string) (bool, error) {
	result, err := claimLiveControllerScript.Run(ctx, c.rdb, []string{liveCallKey(callHash)}, controller, owner).Int()
	return result == 1, err
}

func (c *gatewayCache) GetLiveController(ctx context.Context, callHash string) (string, error) {
	value, err := c.rdb.HGet(ctx, liveCallKey(callHash), "controller").Result()
	if err == redis.Nil {
		return "", service.ErrLiveCallNotFound
	}
	return value, err
}

func (c *gatewayCache) ReleaseLiveController(ctx context.Context, callHash, owner string) (bool, error) {
	result, err := releaseLiveControllerScript.Run(ctx, c.rdb, []string{liveCallKey(callHash)}, owner).Int()
	return result == 1, err
}

func (c *gatewayCache) MarkLiveCallClosed(ctx context.Context, callHash string, ttl time.Duration) (bool, error) {
	result, err := markLiveCallClosedScript.Run(ctx, c.rdb, []string{liveCallKey(callHash)}, int64(ttl.Seconds())).Int()
	return result == 1, err
}

const (
	openAIEncryptedContentOwnerPrefix       = "openai:enc_owner:"
	openAIEncryptedContentOwnerBatchSize    = 64
	openAIEncryptedContentOwnerMaxDigests   = 512
	openAIEncryptedContentOwnerDefaultTTL   = 24 * time.Hour
	openAIEncryptedContentOwnerWriteTimeout = 2 * time.Second
	openAIEncryptedContentOwnerReadTimeout  = 500 * time.Millisecond
)

func normalizeEncryptedContentOwnerDigests(digests []string) []string {
	if len(digests) == 0 {
		return nil
	}
	if len(digests) <= openAIEncryptedContentOwnerMaxDigests {
		seen := make(map[string]struct{}, len(digests))
		out := make([]string, 0, len(digests))
		for _, raw := range digests {
			digest := strings.TrimSpace(raw)
			if digest == "" {
				continue
			}
			if _, dup := seen[digest]; dup {
				continue
			}
			seen[digest] = struct{}{}
			out = append(out, digest)
		}
		return out
	}
	// 输入超过单次安全护栏时从尾部反向去重，优先保留最新的 512 条（最新推理/compaction 最关键），
	// 再反转为原时间顺序，同时保证内存与扫描严格有界。
	seen := make(map[string]struct{}, openAIEncryptedContentOwnerMaxDigests)
	out := make([]string, 0, openAIEncryptedContentOwnerMaxDigests)
	for i := len(digests) - 1; i >= 0; i-- {
		digest := strings.TrimSpace(digests[i])
		if digest == "" {
			continue
		}
		if _, dup := seen[digest]; dup {
			continue
		}
		seen[digest] = struct{}{}
		out = append(out, digest)
		if len(out) >= openAIEncryptedContentOwnerMaxDigests {
			break
		}
	}
	for l, r := 0, len(out)-1; l < r; l, r = l+1, r-1 {
		out[l], out[r] = out[r], out[l]
	}
	return out
}

func (c *gatewayCache) BindEncryptedContentOwners(ctx context.Context, digests []string, ownerAccountID int64, ttl time.Duration) error {
	if c == nil || c.rdb == nil {
		return errors.New("gateway cache unavailable")
	}
	if ownerAccountID <= 0 || len(digests) == 0 {
		return nil
	}
	normalized := normalizeEncryptedContentOwnerDigests(digests)
	if len(normalized) == 0 {
		return nil
	}
	if ttl <= 0 {
		ttl = openAIEncryptedContentOwnerDefaultTTL
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 无条件封顶写超时，防止调用方携带 10 分钟长请求 deadline 绕过保护；
	// 若调用方 deadline 更短，context.WithTimeout 会自动保留更早的 deadline。
	ctx, cancel := context.WithTimeout(ctx, openAIEncryptedContentOwnerWriteTimeout)
	defer cancel()

	for start := 0; start < len(normalized); start += openAIEncryptedContentOwnerBatchSize {
		end := start + openAIEncryptedContentOwnerBatchSize
		if end > len(normalized) {
			end = len(normalized)
		}
		pipe := c.rdb.Pipeline()
		for _, digest := range normalized[start:end] {
			pipe.Set(ctx, openAIEncryptedContentOwnerPrefix+digest, ownerAccountID, ttl)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (c *gatewayCache) GetEncryptedContentOwners(ctx context.Context, digests []string) (map[string]int64, error) {
	if c == nil || c.rdb == nil {
		return nil, errors.New("gateway cache unavailable")
	}
	if len(digests) == 0 {
		return nil, nil
	}
	normalized := normalizeEncryptedContentOwnerDigests(digests)
	if len(normalized) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 无条件封顶读超时，防止调用方携带长请求 deadline 绕过 500ms 读保护。
	ctx, cancel := context.WithTimeout(ctx, openAIEncryptedContentOwnerReadTimeout)
	defer cancel()

	var result map[string]int64
	for start := 0; start < len(normalized); start += openAIEncryptedContentOwnerBatchSize {
		end := start + openAIEncryptedContentOwnerBatchSize
		if end > len(normalized) {
			end = len(normalized)
		}
		chunk := normalized[start:end]
		keys := make([]string, len(chunk))
		for i, digest := range chunk {
			keys[i] = openAIEncryptedContentOwnerPrefix + digest
		}
		values, err := c.rdb.MGet(ctx, keys...).Result()
		if err != nil {
			return result, err
		}
		for i, rawVal := range values {
			if rawVal == nil || i >= len(chunk) {
				continue
			}
			var ownerID int64
			switch v := rawVal.(type) {
			case string:
				parsed, parseErr := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
				if parseErr == nil {
					ownerID = parsed
				}
			case []byte:
				parsed, parseErr := strconv.ParseInt(strings.TrimSpace(string(v)), 10, 64)
				if parseErr == nil {
					ownerID = parsed
				}
			case int64:
				ownerID = v
			}
			if ownerID <= 0 {
				continue
			}
			if result == nil {
				result = make(map[string]int64, len(normalized))
			}
			result[chunk[i]] = ownerID
		}
	}
	return result, nil
}

const (
	openAIHeavySessionsPrefix              = "openai:heavy_sessions:"
	openAIHeavySessionOwnerPrefix          = "openai:heavy_session_owner:"
	openAIHeavySessionsMaxPerAccount       = 64
	openAIHeavySessionsTTLBufferMs         = int64(60 * 1000)
	openAIHeavySessionsWriteTimeout        = 1 * time.Second
	openAIHeavySessionsReadTimeout         = 150 * time.Millisecond
	openAIHeavySessionsBatchSize           = 64
	openAIHeavySessionsMaxAccountsPerBatch = 512
)

func buildOpenAIHeavySessionsKey(accountID int64) string {
	return openAIHeavySessionsPrefix + strconv.FormatInt(accountID, 10)
}

func buildOpenAIHeavySessionOwnerKey(sessionHash string) string {
	return openAIHeavySessionOwnerPrefix + sessionHash
}

// touchActiveHeavySessionScript 原子更新账号活跃重会话 ZSET 与反向归属键：
//  1. 若反向键存在且指向其他旧账号，先从旧账号 ZSET 原子移除 sessionHash（跨副本释放旧槽位）；
//  2. 清理目标 ZSET 中已过期项（<= nowMs），写入/刷新 sessionHash 的过期时间戳（expireMs）；
//  3. 若 ZCARD > maxPerAccount，按分值由低到高截断保留最新 maxPerAccount 条防异常膨胀；
//  4. 延长目标 ZSET 过期时间至至少 keyTTLMs（ttlMs + 60s），并刷新反向归属键。
var touchActiveHeavySessionScript = redis.NewScript(`
local targetKey = KEYS[1]
local ownerKey = KEYS[2]
local accountID = ARGV[1]
local sessionHash = ARGV[2]
local nowMs = ARGV[3]
local expireMs = ARGV[4]
local keyTTLMs = tonumber(ARGV[5])
local zsetPrefix = ARGV[6]
local maxPerAccount = tonumber(ARGV[7])

local prevAccountID = redis.call('GET', ownerKey)
if prevAccountID ~= false and prevAccountID ~= '' and prevAccountID ~= accountID then
  redis.call('ZREM', zsetPrefix .. prevAccountID, sessionHash)
end

redis.call('ZREMRANGEBYSCORE', targetKey, '-inf', nowMs)
redis.call('ZADD', targetKey, expireMs, sessionHash)

local card = redis.call('ZCARD', targetKey)
if card > maxPerAccount then
  redis.call('ZREMRANGEBYRANK', targetKey, 0, card - maxPerAccount - 1)
end

local curTTL = redis.call('PTTL', targetKey)
if curTTL < keyTTLMs then
  redis.call('PEXPIRE', targetKey, keyTTLMs)
end
redis.call('SET', ownerKey, accountID, 'PX', keyTTLMs)
return 1
`)

// releaseActiveHeavySessionScript 原子释放指定账号的重会话槽位，仅在反向归属键仍指向
// accountID 时才删除反向键，防止并发切号时误删新号归属。
var releaseActiveHeavySessionScript = redis.NewScript(`
local zsetKey = KEYS[1]
local ownerKey = KEYS[2]
local accountID = ARGV[1]
local sessionHash = ARGV[2]

redis.call('ZREM', zsetKey, sessionHash)
local currentOwner = redis.call('GET', ownerKey)
if currentOwner == accountID then
  redis.call('DEL', ownerKey)
end
return 1
`)

func normalizeHeavySessionAccountIDs(accountIDs []int64) []int64 {
	if len(accountIDs) == 0 {
		return nil
	}
	limit := len(accountIDs)
	if limit > openAIHeavySessionsMaxAccountsPerBatch {
		limit = openAIHeavySessionsMaxAccountsPerBatch
	}
	seen := make(map[int64]struct{}, limit)
	out := make([]int64, 0, limit)
	for _, id := range accountIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
		if len(out) >= openAIHeavySessionsMaxAccountsPerBatch {
			break
		}
	}
	return out
}

func (c *gatewayCache) TouchActiveHeavySession(ctx context.Context, accountID int64, sessionHash string, ttl time.Duration, now time.Time) error {
	if c == nil || c.rdb == nil {
		return errors.New("gateway cache unavailable")
	}
	sessionHash = strings.TrimSpace(sessionHash)
	if accountID <= 0 || sessionHash == "" || ttl <= 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 无条件封顶写超时（1s），避免长请求 deadline 绕过保护。
	ctx, cancel := context.WithTimeout(ctx, openAIHeavySessionsWriteTimeout)
	defer cancel()

	nowMs := now.UnixMilli()
	ttlMs := ttl.Milliseconds()
	if ttlMs <= 0 {
		ttlMs = 1
	}
	expireMs := now.Add(ttl).UnixMilli()
	if expireMs <= nowMs {
		expireMs = nowMs + 1
	}
	keyTTLMs := ttlMs + openAIHeavySessionsTTLBufferMs

	return touchActiveHeavySessionScript.Run(
		ctx,
		c.rdb,
		[]string{
			buildOpenAIHeavySessionsKey(accountID),
			buildOpenAIHeavySessionOwnerKey(sessionHash),
		},
		strconv.FormatInt(accountID, 10),
		sessionHash,
		strconv.FormatInt(nowMs, 10),
		strconv.FormatInt(expireMs, 10),
		strconv.FormatInt(keyTTLMs, 10),
		openAIHeavySessionsPrefix,
		strconv.Itoa(openAIHeavySessionsMaxPerAccount),
	).Err()
}

func (c *gatewayCache) ReleaseActiveHeavySession(ctx context.Context, accountID int64, sessionHash string) error {
	if c == nil || c.rdb == nil {
		return errors.New("gateway cache unavailable")
	}
	sessionHash = strings.TrimSpace(sessionHash)
	if accountID <= 0 || sessionHash == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 无条件封顶写超时（1s），避免长请求 deadline 绕过保护。
	ctx, cancel := context.WithTimeout(ctx, openAIHeavySessionsWriteTimeout)
	defer cancel()

	return releaseActiveHeavySessionScript.Run(
		ctx,
		c.rdb,
		[]string{
			buildOpenAIHeavySessionsKey(accountID),
			buildOpenAIHeavySessionOwnerKey(sessionHash),
		},
		strconv.FormatInt(accountID, 10),
		sessionHash,
	).Err()
}

func (c *gatewayCache) BatchCountActiveHeavySessionsExcluding(
	ctx context.Context,
	accountIDs []int64,
	selfSessionHash string,
	now time.Time,
) (map[int64]int, error) {
	if c == nil || c.rdb == nil {
		return nil, errors.New("gateway cache unavailable")
	}
	normalized := normalizeHeavySessionAccountIDs(accountIDs)
	if len(normalized) == 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 无条件封顶读超时（150ms），Redis 抖动时快速 Fail-Open 回退 L1 内存，绝不拖慢选号热路径。
	ctx, cancel := context.WithTimeout(ctx, openAIHeavySessionsReadTimeout)
	defer cancel()

	self := strings.TrimSpace(selfSessionHash)
	nowMs := now.UnixMilli()
	minScore := "(" + strconv.FormatInt(nowMs, 10)
	nowMsFloat := float64(nowMs)

	result := make(map[int64]int, len(normalized))
	for start := 0; start < len(normalized); start += openAIHeavySessionsBatchSize {
		end := start + openAIHeavySessionsBatchSize
		if end > len(normalized) {
			end = len(normalized)
		}
		chunk := normalized[start:end]

		pipe := c.rdb.Pipeline()
		countCmds := make([]*redis.IntCmd, len(chunk))
		var scoreCmds []*redis.FloatCmd
		if self != "" {
			scoreCmds = make([]*redis.FloatCmd, len(chunk))
		}
		for i, accID := range chunk {
			key := buildOpenAIHeavySessionsKey(accID)
			countCmds[i] = pipe.ZCount(ctx, key, minScore, "+inf")
			if self != "" {
				scoreCmds[i] = pipe.ZScore(ctx, key, self)
			}
		}

		_, execErr := pipe.Exec(ctx)
		if execErr != nil && !errors.Is(execErr, redis.Nil) {
			return nil, execErr
		}
		for i, accID := range chunk {
			count, err := countCmds[i].Result()
			if err != nil {
				return nil, err
			}
			if self != "" {
				score, scoreErr := scoreCmds[i].Result()
				if scoreErr != nil && !errors.Is(scoreErr, redis.Nil) {
					return nil, scoreErr
				}
				if scoreErr == nil && score > nowMsFloat && count > 0 {
					count--
				}
			}
			result[accID] = int(count)
		}
	}
	return result, nil
}

const (
	openAIHandoffCheckpointPrefix         = "openai:handoff_ckpt:"
	openAIHandoffCheckpointLockPrefix     = "openai:handoff_lock:"
	openAIHandoffCheckpointLockDefaultTTL = 60 * time.Second
	openAIHandoffCheckpointLockTimeout    = 500 * time.Millisecond
	openAIHandoffCheckpointMaxBytes       = 8192
	openAIHandoffCheckpointDefaultTTL     = 24 * time.Hour
	openAIHandoffCheckpointWriteTimeout   = 2 * time.Second
	openAIHandoffCheckpointReadTimeout    = 500 * time.Millisecond
)

func truncateUTF8Bytes(s string, maxBytes int) string {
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

func (c *gatewayCache) BindHandoffCheckpoint(ctx context.Context, compactionDigest, summary string, ttl time.Duration) error {
	if c == nil || c.rdb == nil {
		return errors.New("gateway cache unavailable")
	}
	digest := strings.TrimSpace(compactionDigest)
	trimmedSummary := strings.TrimSpace(truncateUTF8Bytes(strings.TrimSpace(summary), openAIHandoffCheckpointMaxBytes))
	if digest == "" || trimmedSummary == "" {
		return nil
	}
	if ttl <= 0 {
		ttl = openAIHandoffCheckpointDefaultTTL
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 无条件封顶写超时（2s），防止调用方携带长请求 deadline 绕过保护。
	ctx, cancel := context.WithTimeout(ctx, openAIHandoffCheckpointWriteTimeout)
	defer cancel()

	return c.rdb.Set(ctx, openAIHandoffCheckpointPrefix+digest, trimmedSummary, ttl).Err()
}

func (c *gatewayCache) GetHandoffCheckpoint(ctx context.Context, compactionDigest string) (string, error) {
	if c == nil || c.rdb == nil {
		return "", errors.New("gateway cache unavailable")
	}
	digest := strings.TrimSpace(compactionDigest)
	if digest == "" {
		return "", nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 无条件封顶读超时（500ms），防止调用方携带长请求 deadline 绕过读保护。
	ctx, cancel := context.WithTimeout(ctx, openAIHandoffCheckpointReadTimeout)
	defer cancel()

	val, err := c.rdb.Get(ctx, openAIHandoffCheckpointPrefix+digest).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(truncateUTF8Bytes(strings.TrimSpace(val), openAIHandoffCheckpointMaxBytes)), nil
}

func (c *gatewayCache) TryClaimHandoffCheckpointGeneration(ctx context.Context, compactionDigest string, ttl time.Duration) (bool, error) {
	if c == nil || c.rdb == nil {
		return false, errors.New("gateway cache unavailable")
	}
	digest := strings.TrimSpace(compactionDigest)
	if digest == "" {
		return false, nil
	}
	if ttl <= 0 {
		ttl = openAIHandoffCheckpointLockDefaultTTL
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 无条件封顶分布式单飞锁超时（500ms），避免调用方携带长请求 deadline 绕过保护。
	ctx, cancel := context.WithTimeout(ctx, openAIHandoffCheckpointLockTimeout)
	defer cancel()

	return c.rdb.SetNX(ctx, openAIHandoffCheckpointLockPrefix+digest, "1", ttl).Result()
}

const (
	openAICodexTurnStateOriginPrefix        = "openai:turn_state_origin:"
	openAICodexTurnStateOriginDefaultTTL    = time.Hour
	openAICodexTurnStateOriginWriteTimeout  = 2 * time.Second
	openAICodexTurnStateOriginReadTimeout   = 500 * time.Millisecond
	openAICodexTurnStateOriginDeleteTimeout = 1 * time.Second
)

func buildOpenAICodexTurnStateOriginKey(originKey string) string {
	sum := sha256.Sum256([]byte(originKey))
	return openAICodexTurnStateOriginPrefix + hex.EncodeToString(sum[:])
}

func (c *gatewayCache) BindCodexTurnStateOrigin(ctx context.Context, originKey string, accountID int64, ttl time.Duration) error {
	if c == nil || c.rdb == nil {
		return errors.New("gateway cache unavailable")
	}
	originKey = strings.TrimSpace(originKey)
	if originKey == "" || accountID <= 0 {
		return nil
	}
	if ttl <= 0 {
		ttl = openAICodexTurnStateOriginDefaultTTL
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 无条件封顶写超时（2s），防止调用方携带长请求 deadline 绕过保护。
	ctx, cancel := context.WithTimeout(ctx, openAICodexTurnStateOriginWriteTimeout)
	defer cancel()

	return c.rdb.Set(ctx, buildOpenAICodexTurnStateOriginKey(originKey), accountID, ttl).Err()
}

func (c *gatewayCache) GetCodexTurnStateOrigin(ctx context.Context, originKey string) (int64, error) {
	if c == nil || c.rdb == nil {
		return 0, errors.New("gateway cache unavailable")
	}
	originKey = strings.TrimSpace(originKey)
	if originKey == "" {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 无条件封顶读超时（500ms），防止调用方携带长请求 deadline 绕过读保护。
	ctx, cancel := context.WithTimeout(ctx, openAICodexTurnStateOriginReadTimeout)
	defer cancel()

	raw, err := c.rdb.Get(ctx, buildOpenAICodexTurnStateOriginKey(originKey)).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return 0, nil
		}
		return 0, err
	}
	accountID, parseErr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if parseErr != nil || accountID <= 0 {
		return 0, nil
	}
	return accountID, nil
}

func (c *gatewayCache) DeleteCodexTurnStateOrigin(ctx context.Context, originKey string) error {
	if c == nil || c.rdb == nil {
		return errors.New("gateway cache unavailable")
	}
	originKey = strings.TrimSpace(originKey)
	if originKey == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 无条件封顶删除超时（1s），防止调用方携带长请求 deadline 绕过保护。
	ctx, cancel := context.WithTimeout(ctx, openAICodexTurnStateOriginDeleteTimeout)
	defer cancel()

	return c.rdb.Del(ctx, buildOpenAICodexTurnStateOriginKey(originKey)).Err()
}
