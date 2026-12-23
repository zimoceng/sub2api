package service

import (
	"crypto/sha256"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const codexFingerprintConvergenceExtraKey = "codex_experimental_fingerprint_convergence"

// codexFingerprintConvergenceFromExtra reads the convergence projection toggle.
// Default enabled for OpenAI OAuth-like accounts; explicit false/"false"/"0" disables.
func codexFingerprintConvergenceFromExtra(extra map[string]any) bool {
	if extra == nil {
		return true
	}
	v, exists := extra[codexFingerprintConvergenceExtraKey]
	if !exists || v == nil {
		return true
	}
	switch v := v.(type) {
	case bool:
		return v
	case string:
		t := strings.ToLower(strings.TrimSpace(v))
		return t == "true" || t == "1" || t == ""
	case float64:
		return v != 0
	}
	return false
}

func codexFingerprintConvergenceEnabled(account *Account) bool {
	if account == nil || !account.IsOpenAIOAuthLike() {
		return false
	}
	return codexFingerprintConvergenceFromExtra(account.Extra)
}

// codexIdentitySeedKind merges "session" and "prompt-cache" into the "thread"
// seed domain so root-session session-id == thread-id == prompt_cache_key stay
// equal after per-account scoping (mirroring official codex-rs).
func codexIdentitySeedKind(kind string) string {
	switch kind {
	case "session", "prompt-cache":
		return "thread"
	}
	return kind
}

// Additional Codex identity fields carried in client_metadata / x-codex-turn-metadata.
var codexConvergenceIdentityFields = []struct {
	name string
	kind string
}{
	{name: "root_turn_id", kind: "turn"},
	{name: "parent_turn_id", kind: "turn"},
	{name: "parent_thread_id", kind: "thread"},
	{name: "x-codex-parent-thread-id", kind: "thread"},
	{name: "forked_from_thread_id", kind: "thread"},
	{name: "context_window_id", kind: "context_window"},
}

func applyCodexConvergenceIdentityFields(values map[string]any, account *Account, apiKeyID int64) bool {
	if values == nil || !codexFingerprintConvergenceEnabled(account) {
		return false
	}
	changed := false
	for _, field := range codexConvergenceIdentityFields {
		raw, ok := values[field.name].(string)
		if !ok || strings.TrimSpace(raw) == "" {
			continue
		}
		next := scopeCodexAccountIdentityValue(account, apiKeyID, field.kind, raw)
		if next != raw {
			values[field.name] = next
			changed = true
		}
	}
	return changed
}

const codexConvergenceUUIDPattern = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

// Official Codex window_id format: "<thread_uuid>:<window_number>".
var codexConvergenceWindowIDPattern = regexp.MustCompile(`^(` + codexConvergenceUUIDPattern + `):([0-9]+)$`)

// Official Codex subagent prompt_cache_key format: "<source>:<parent_thread_uuid>".
var codexConvergencePromptCacheKeyPattern = regexp.MustCompile(`^([A-Za-z0-9_-]{1,64}):(` + codexConvergenceUUIDPattern + `)$`)

// deriveCodexIdentityCompositeValue preserves composite Codex formats when
// scoping per account: window_id "<thread>:<n>" keeps ":<n>" and subagent
// prompt_cache_key "<source>:<thread>" keeps "<source>:".
func deriveCodexIdentityCompositeValue(account *Account, apiKeyID int64, kind, raw string) (string, bool) {
	switch kind {
	case "window":
		if m := codexConvergenceWindowIDPattern.FindStringSubmatch(raw); m != nil {
			return scopeCodexAccountIdentityValue(account, apiKeyID, "thread", m[1]) + ":" + m[2], true
		}
	case "prompt-cache":
		if m := codexConvergencePromptCacheKeyPattern.FindStringSubmatch(raw); m != nil {
			return m[1] + ":" + scopeCodexAccountIdentityValue(account, apiKeyID, "thread", m[2]), true
		}
	}
	return "", false
}

// deriveCodexConvergenceIdentityValue preserves the 48-bit Unix millisecond
// timestamp and RFC 9562 v7 version/variant bits when deriving from an existing
// canonical lowercase UUIDv7.
func deriveCodexConvergenceIdentityValue(account *Account, seed, raw string) (string, bool) {
	if !codexFingerprintConvergenceEnabled(account) {
		return "", false
	}
	parsed, err := uuid.Parse(raw)
	if err != nil || parsed.Version() != 7 || parsed.String() != raw {
		return "", false
	}
	h := sha256.Sum256([]byte(seed))
	var derived uuid.UUID
	copy(derived[:], h[:16])
	copy(derived[0:6], parsed[0:6]) // preserve 48-bit unix_ts_ms
	derived[6] = (derived[6] & 0x0f) | 0x70
	derived[8] = (derived[8] & 0x3f) | 0x80
	return derived.String(), true
}

// codexUUIDv7Millis extracts the 48-bit Unix millisecond timestamp from a
// canonical UUIDv7, or returns 0 if raw is not a UUIDv7.
func codexUUIDv7Millis(raw string) int64 {
	parsed, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Version() != 7 {
		return 0
	}
	var ms int64
	for _, b := range parsed[0:6] {
		ms = ms<<8 | int64(b)
	}
	return ms
}

// deriveStableCodexUUIDv7 deterministically builds a canonical RFC 9562 UUIDv7
// from seed and unixMs (48-bit millisecond timestamp + SHA-256 derived random bits).
func deriveStableCodexUUIDv7(seed string, unixMs int64) string {
	if unixMs <= 0 {
		unixMs = time.Now().UnixMilli()
	}
	h := sha256.Sum256([]byte(seed))
	var derived uuid.UUID
	copy(derived[:], h[:16])
	derived[0] = byte(unixMs >> 40)
	derived[1] = byte(unixMs >> 32)
	derived[2] = byte(unixMs >> 24)
	derived[3] = byte(unixMs >> 16)
	derived[4] = byte(unixMs >> 8)
	derived[5] = byte(unixMs)
	derived[6] = (derived[6] & 0x0f) | 0x70 // version 7
	derived[8] = (derived[8] & 0x3f) | 0x80 // RFC 4122 variant
	return derived.String()
}

func isCanonicalUUID(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	parsed, err := uuid.Parse(trimmed)
	return err == nil && parsed.String() == trimmed
}

func isCanonicalUUIDv7(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	parsed, err := uuid.Parse(trimmed)
	return err == nil && parsed.Version() == 7 && parsed.Variant() == uuid.RFC4122 && parsed.String() == trimmed
}

// codexTurnClock remembers the first-seen unix ms for non-UUID session/thread
// keys so repeated requests for the same session derive the exact same UUIDv7.
type codexTurnClock struct {
	entries sync.Map // key -> *codexTurnClockEntry
	inserts atomic.Int64
	ttl     time.Duration
	now     func() time.Time
}

type codexTurnClockEntry struct {
	startedAtMs int64
	lastSeen    atomic.Int64
}

var defaultCodexTurnClock = &codexTurnClock{ttl: 6 * time.Hour, now: time.Now}

const codexTurnClockPruneEvery = 4096

func (c *codexTurnClock) StartedAt(key string) int64 {
	now := c.now()
	nowMs := now.UnixMilli()
	fresh := &codexTurnClockEntry{startedAtMs: nowMs}
	fresh.lastSeen.Store(nowMs)
	raw, loaded := c.entries.LoadOrStore(key, fresh)
	entry, ok := raw.(*codexTurnClockEntry)
	if !ok {
		c.entries.Store(key, fresh)
		return nowMs
	}
	if loaded {
		entry.lastSeen.Store(nowMs)
		return entry.startedAtMs
	}
	if c.inserts.Add(1)%codexTurnClockPruneEvery == 0 {
		c.prune(now)
	}
	return entry.startedAtMs
}

func (c *codexTurnClock) prune(now time.Time) {
	cutoff := now.Add(-c.ttl).UnixMilli()
	c.entries.Range(func(k, v any) bool {
		if entry, ok := v.(*codexTurnClockEntry); !ok || entry.lastSeen.Load() < cutoff {
			c.entries.Delete(k)
		}
		return true
	})
}

// canonicalCodexSessionHeaderValue ensures outbound session-id / thread-id /
// x-client-request-id headers are always canonical RFC 9562 UUIDv7 values.
// Any 16-hex isolation key, UUIDv4, or non-UUID caller key is deterministically
// mapped to a canonical UUIDv7.
func canonicalCodexSessionHeaderValue(sessionKey string) string {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" || isCanonicalUUIDv7(sessionKey) {
		return sessionKey
	}
	const canonSeed = "sub2api:codex-session-canon:v1"
	created := defaultCodexTurnClock.StartedAt("session:" + canonSeed + ":" + sessionKey)
	return deriveStableCodexUUIDv7("sub2api:codex-session-id:v3:"+canonSeed+":"+sessionKey, created)
}

var codexConvergenceBodyToHeader = [][2]string{
	{"session_id", "session-id"},
	{"thread_id", "thread-id"},
	{"x-codex-parent-thread-id", "x-codex-parent-thread-id"},
	{"x-openai-subagent", "x-openai-subagent"},
}

const codexConvergenceStagedBodyIdentityContextKey = "codex_convergence_body_identity"

type codexConvergenceStagedBodyIdentity struct {
	accountID int64
	headers   map[string]string
}

func stageCodexConvergenceBodyIdentityMap(c *gin.Context, account *Account, body map[string]any) {
	if !codexFingerprintConvergenceEnabled(account) || body == nil {
		stageCodexConvergenceBodyIdentity(c, account, nil)
		return
	}
	clientMetadata, _ := body["client_metadata"].(map[string]any)
	staged := map[string]string{}
	for _, pair := range codexConvergenceBodyToHeader {
		value, _ := clientMetadata[pair[0]].(string)
		setCodexConvergenceStagedValue(staged, pair[1], value)
	}
	if staged["x-codex-parent-thread-id"] == "" {
		parent, _ := clientMetadata["parent_thread_id"].(string)
		setCodexConvergenceStagedValue(staged, "x-codex-parent-thread-id", parent)
	}
	embedded, _ := clientMetadata[openAIWSTurnMetadataHeader].(string)
	fillCodexConvergenceIdentityFrom(staged, gjson.Parse(embedded))
	stageCodexConvergenceBodyIdentity(c, account, staged)
}

func stageCodexConvergenceBodyIdentityRaw(c *gin.Context, account *Account, body []byte) {
	if !codexFingerprintConvergenceEnabled(account) || len(body) == 0 {
		stageCodexConvergenceBodyIdentity(c, account, nil)
		return
	}
	clientMetadata := gjson.GetBytes(body, "client_metadata")
	staged := map[string]string{}
	fillCodexConvergenceIdentityFrom(staged, clientMetadata)
	fillCodexConvergenceIdentityFrom(staged, codexConvergenceEmbeddedMetadata(clientMetadata))
	stageCodexConvergenceBodyIdentity(c, account, staged)
}

func codexConvergenceMetadataString(metadata gjson.Result, name string) string {
	value := metadata.Get(name)
	if !metadata.IsObject() || value.Type != gjson.String {
		return ""
	}
	return strings.TrimSpace(value.Str)
}

func codexConvergenceEmbeddedMetadata(metadata gjson.Result) gjson.Result {
	value := metadata.Get(openAIWSTurnMetadataHeader)
	if value.Type != gjson.String {
		return gjson.Result{}
	}
	return gjson.Parse(value.Str)
}

func fillCodexConvergenceIdentityFrom(staged map[string]string, metadata gjson.Result) {
	if !metadata.IsObject() {
		return
	}
	for _, pair := range codexConvergenceBodyToHeader {
		if staged[pair[1]] == "" {
			setCodexConvergenceStagedValue(staged, pair[1], codexConvergenceMetadataString(metadata, pair[0]))
		}
	}
	if staged["x-codex-parent-thread-id"] == "" {
		setCodexConvergenceStagedValue(staged, "x-codex-parent-thread-id", codexConvergenceMetadataString(metadata, "parent_thread_id"))
	}
}

func setCodexConvergenceStagedValue(staged map[string]string, name, value string) {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		staged[name] = trimmed
	}
}

func stageCodexConvergenceBodyIdentity(c *gin.Context, account *Account, staged map[string]string) {
	if c == nil {
		return
	}
	if account == nil || len(staged) == 0 {
		c.Set(codexConvergenceStagedBodyIdentityContextKey, nil)
		return
	}
	c.Set(codexConvergenceStagedBodyIdentityContextKey, codexConvergenceStagedBodyIdentity{
		accountID: account.ID,
		headers:   staged,
	})
}

func stagedCodexConvergenceBodyIdentity(c *gin.Context, account *Account) map[string]string {
	if c == nil || account == nil {
		return nil
	}
	value, ok := c.Get(codexConvergenceStagedBodyIdentityContextKey)
	if !ok {
		return nil
	}
	staged, ok := value.(codexConvergenceStagedBodyIdentity)
	if !ok || staged.accountID != account.ID {
		return nil
	}
	return staged.headers
}

var codexConvergenceInboundHeaders = []struct {
	name string
	kind string
}{
	{name: "session-id", kind: "session"},
	{name: "thread-id", kind: "thread"},
	{name: "x-codex-parent-thread-id", kind: "thread"},
	{name: "x-openai-subagent", kind: ""},
}

func codexConvergenceTurnMetadataIdentity(headers http.Header) map[string]string {
	raw := strings.TrimSpace(headers.Get(openAIWSTurnMetadataHeader))
	if raw == "" {
		return nil
	}
	metadata := gjson.Parse(raw)
	if !metadata.IsObject() {
		return nil
	}
	values := map[string]string{}
	fillCodexConvergenceIdentityFrom(values, metadata)
	return values
}

// applyCodexFingerprintConvergenceHeaders reconstructs official hyphenated
// session/thread headers from inbound headers, staged body client_metadata, or
// outbound turn metadata, and keeps x-client-request-id equal to thread-id.
func applyCodexFingerprintConvergenceHeaders(c *gin.Context, account *Account, headers http.Header) {
	if headers == nil || !codexFingerprintConvergenceEnabled(account) {
		return
	}
	apiKeyID := getAPIKeyIDFromContext(c)
	hasNamespace := codexAccountIdentityNamespace(account) != ""
	var inbound http.Header
	if c != nil && c.Request != nil {
		inbound = c.Request.Header
	}
	staged := stagedCodexConvergenceBodyIdentity(c, account)
	fromTurnMetadata := codexConvergenceTurnMetadataIdentity(headers)

	for _, field := range codexConvergenceInboundHeaders {
		if strings.TrimSpace(headers.Get(field.name)) != "" {
			continue
		}
		if inbound != nil {
			if raw := strings.TrimSpace(inbound.Get(field.name)); raw != "" {
				if field.kind == "" || !hasNamespace {
					headers.Set(field.name, raw)
				} else {
					headers.Set(field.name, scopeCodexAccountIdentityValue(account, apiKeyID, field.kind, raw))
				}
				continue
			}
		}
		if value := staged[field.name]; value != "" {
			headers.Set(field.name, value)
			continue
		}
		if value := fromTurnMetadata[field.name]; value != "" {
			headers.Set(field.name, value)
		}
	}

	// Ensure x-client-request-id == thread-id (official codex-rs invariant).
	if threadID := strings.TrimSpace(headers.Get("thread-id")); threadID != "" {
		headers.Set("x-client-request-id", threadID)
	}
}
