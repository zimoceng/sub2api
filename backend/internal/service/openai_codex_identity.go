package service

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/google/uuid"
)

// codexUpstreamMinVersion 上游 /backend-api/codex 接受的最低 version 头：
// 若请求携带 version 且低于该值，上游直接 404（issue #3901，2026-07 实测）。
const codexUpstreamMinVersion = "0.144.0"

// codexClientVersionMaxLen 官方版本号均为短 ASCII 串，远低于此上限。
const codexClientVersionMaxLen = 64

// codexClientVersionPattern 允许 0.146.0 与 0.147.0-alpha.4 两类官方形态。
var codexClientVersionPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+){1,3}(-[0-9A-Za-z.]+)?$`)

// NormalizeCodexClientVersion 校验并归一化 Codex 客户端版本号，非法值返回空串。
// 该值会被拼进出站 User-Agent 与 version 头，必须拒绝任意字节，避免管理员误填或
// 自动同步拿到异常值时把不可控内容透给上游。
func NormalizeCodexClientVersion(version string) string {
	version = strings.TrimSpace(version)
	if version == "" || len(version) > codexClientVersionMaxLen || !codexClientVersionPattern.MatchString(version) {
		return ""
	}
	return version
}

// buildCodexCLIUserAgent 按版本号拼出规范 Codex CLI User-Agent。
// UA 形态只在 codexCLIUserAgentSuffix 一处定义，避免多处拼装漂移。
func buildCodexCLIUserAgent(version string) string {
	if version = NormalizeCodexClientVersion(version); version == "" {
		return codexCLIUserAgent
	}
	return openai.CodexDefaultOriginator + "/" + version + codexCLIUserAgentSuffix
}

// codexIdentityEnforcement 控制 enforceCodexIdentityHeaders 是否强制统一出站身份，
// 由 gateway.disable_codex_identity_enforcement 在服务构造时取反发布。
// 默认开启：上游会按客户端身份进行风控分层，命中风险身份的请求会拿到
// HTTP 200 + 流内 server_is_overloaded，本次请求即失败；强制统一出口可确保没有
// 请求带着第三方或陈旧身份出站。关闭后退回「仅按最终 UA 配对 originator」的收口语义。
var codexIdentityEnforcement = func() *atomic.Bool {
	v := &atomic.Bool{}
	v.Store(true)
	return v
}()

// SetCodexIdentityEnforcementEnabled 发布 Codex 出站身份强制统一开关。
// enforceCodexIdentityHeaders 是所有出站路径共用的纯函数收口点，无法在热路径注入配置，
// 故由持有配置的服务在构造时发布进程级快照。
func SetCodexIdentityEnforcementEnabled(enabled bool) {
	codexIdentityEnforcement.Store(enabled)
}

// codexCanonicalUserAgentResolver 返回当前生效的规范 Codex User-Agent（后台设置 / 自动同步版本号）。
// 由 SettingService 在装配时注入；解析器内部自带 TTL 缓存，热路径不触库。
type codexCanonicalUserAgentResolver func() string

var (
	codexCanonicalUAMu       sync.RWMutex
	codexCanonicalUAResolver codexCanonicalUserAgentResolver
)

// SetCodexCanonicalUserAgentResolver 注入规范 User-Agent 解析器。
// 未注入或解析结果非法时回退到编译期常量 codexCLIUserAgent。
func SetCodexCanonicalUserAgentResolver(resolver func() string) {
	codexCanonicalUAMu.Lock()
	defer codexCanonicalUAMu.Unlock()
	codexCanonicalUAResolver = resolver
}

// CodexCanonicalUserAgent 返回当前生效的规范 Codex User-Agent。
// 取值走与推理相同的解析链：面板 UA 指纹 + 面板/自动同步版本号 + 编译期兜底。
// 供无账号句柄的出站路径（OAuth 换 Token / 刷新）使用。
func CodexCanonicalUserAgent() string {
	return resolveCodexOutboundIdentity("").userAgent
}

// CodexCanonicalAuthIdentity 返回凭据面（auth.openai.com：换 Token / 刷新 / whoami）
// 出站请求的身份对：规范 User-Agent 与配套 originator，与推理解析链同源。
// 凭据面不发 version 头——真实 Codex 客户端在该面只携带 originator 与 User-Agent
// （codex-rs login/default_client.rs 的 default_headers()），version 门槛
// （issue #3901）只存在于 /backend-api/codex 推理面。
func CodexCanonicalAuthIdentity() (userAgent, originator string) {
	return ResolveCodexAuthIdentity("")
}

// ResolveCodexAuthIdentity 按候选 User-Agent（空值则退回规范身份）推导凭据面
// （auth.openai.com）的 User-Agent 与配套 originator，供 OAuth 刷新与 PAT 校验
// 复用账号级 OS/终端 persona 或管理员覆写 UA，避免跨面撕裂。
func ResolveCodexAuthIdentity(candidateUA string) (userAgent, originator string) {
	identity := resolveCodexOutboundIdentity(candidateUA)
	return identity.userAgent, identity.originator
}

// codexAccountPersonaSuffixes 是跨服务共享的确定性 10 项 OS/架构/终端指纹池。
// 禁止私自调整顺序或字面量：account-checker/backend/app/prober.py 复用同一列表与 SHA-256 公式。
var codexAccountPersonaSuffixes = []string{
	" (Ubuntu 24.4.0; x86_64) xterm-256color",
	" (Ubuntu 22.4.0; x86_64) tmux-256color",
	" (Ubuntu 24.4.0; x86_64) ghostty",
	" (Debian 12; x86_64) xterm-256color",
	" (Debian 12; x86_64) screen-256color",
	" (Mac OS 15.3.1; arm64) iTerm.app",
	" (Mac OS 15.2.0; arm64) Apple_Terminal",
	" (Mac OS 14.7.2; arm64) ghostty",
	" (Ubuntu 24.4.0; aarch64) xterm-256color",
	" (Fedora 41; x86_64) xterm-256color",
}

func codexAccountPersonaKey(account *Account) string {
	if account == nil || !account.IsOpenAIOAuthLike() {
		return ""
	}
	if seed, ok := codexFingerprintSeed(account.Extra); ok {
		return "seed:" + seed
	}
	if account.ID > 0 {
		return fmt.Sprintf("id:%d", account.ID)
	}
	return ""
}

func codexAccountPersonaIndex(key string) int {
	h := sha256.Sum256([]byte("sub2api:codex-persona:v1:" + key))
	return int(binary.BigEndian.Uint64(h[:8]) % uint64(len(codexAccountPersonaSuffixes)))
}

func resolveAccountCodexPersonaUserAgent(account *Account) string {
	key := codexAccountPersonaKey(account)
	if key == "" {
		return ""
	}
	idx := codexAccountPersonaIndex(key)
	return openai.CodexCLIOriginator + "/" + CodexCanonicalClientVersion() + codexAccountPersonaSuffixes[idx]
}

// ResolveAccountCodexIdentity 解析账号级自洽的 Codex 出站身份三元组，确保
// Responses/Compact、/codex/models、/wham/*、/accounts/check|/subscriptions|/settings
// 以及 /oauth/token refresh 五大出站面发出完全一致的 OS/终端指纹。
//
// 优先级：
//  1. 管理员显式配置的合法账号级 Codex UA（account.GetOpenAIUserAgent()）
//  2. OpenAI OAuth-like 账号的确定性 persona（优先 codex_fingerprint_seed，次选 id:<account.ID>）
//  3. 全局规范 CLI 身份（CodexCanonicalUserAgent()）
func ResolveAccountCodexIdentity(account *Account) codexOutboundIdentity {
	if account != nil {
		if customUA := account.GetOpenAIUserAgent(); strings.TrimSpace(customUA) != "" {
			if _, _, ok := openai.PairCodexClientIdentity(customUA); ok {
				return resolveCodexOutboundIdentity(customUA)
			}
		}
	}
	if personaUA := resolveAccountCodexPersonaUserAgent(account); personaUA != "" {
		return resolveCodexOutboundIdentity(personaUA)
	}
	return resolveCodexOutboundIdentity("")
}

// ResolveAccountCodexUserAgent 返回账号级一致的 Codex 出站 User-Agent。
// 当 account 为 nil 或无 seed/ID 的匿名账号时，回退为 CodexCanonicalUserAgent()。
func ResolveAccountCodexUserAgent(account *Account) string {
	return ResolveAccountCodexIdentity(account).userAgent
}

// openAICredentialBridgeAccountID returns the owning credential account ID for
// Rust TLS bridge pool isolation so Spark shadow accounts unify onto their parent
// account's connection pool and Cloudflare Cookie Jar.
func openAICredentialBridgeAccountID(account *Account) int64 {
	if account == nil {
		return 0
	}
	if account.IsShadow() && account.ParentAccountID != nil && *account.ParentAccountID > 0 {
		return *account.ParentAccountID
	}
	return account.ID
}

// withOpenAIBridgeAccountID attaches the canonical per-account Rust TLS bridge
// pool tag ("sub2api-<id>") to ctx when account has a positive credential ID.
func withOpenAIBridgeAccountID(ctx context.Context, account *Account) context.Context {
	id := openAICredentialBridgeAccountID(account)
	if id <= 0 {
		return ctx
	}
	return httpclient.WithBridgeAccountID(ctx, fmt.Sprintf("sub2api-%d", id))
}

// withOpenAICodexAccountContext attaches the canonical per-account Rust TLS
// bridge pool tag ("sub2api-<id>"), ChatGPT-Account-ID (when present), and
// deterministic Codex User-Agent to ctx for downstream OAuth refresh, privacy,
// and account endpoints.
func withOpenAICodexAccountContext(ctx context.Context, account *Account) context.Context {
	if account == nil {
		return ctx
	}
	ctx = withOpenAIBridgeAccountID(ctx, account)
	if chatgptAccountID := strings.TrimSpace(account.GetCredential("chatgpt_account_id")); chatgptAccountID != "" {
		ctx = openai.WithCodexChatGPTAccountID(ctx, chatgptAccountID)
	}
	return openai.WithCodexUserAgent(ctx, ResolveAccountCodexUserAgent(account))
}

// ApplyCodexCanonicalAuthIdentity 为凭据面出站请求写入身份对（不含 version）。
func ApplyCodexCanonicalAuthIdentity(h http.Header) {
	if h == nil {
		return
	}
	userAgent, originator := CodexCanonicalAuthIdentity()
	h.Set("user-agent", userAgent)
	h.Set("originator", originator)
}

// CodexCanonicalClientVersion 返回当前生效的 Codex 客户端版本号。
func CodexCanonicalClientVersion() string {
	return resolveCodexOutboundIdentity("").version
}

// codexCanonicalUserAgent 返回出站规范 User-Agent。
func codexCanonicalUserAgent() string {
	codexCanonicalUAMu.RLock()
	resolver := codexCanonicalUAResolver
	codexCanonicalUAMu.RUnlock()
	if resolver != nil {
		if ua := resolver(); strings.TrimSpace(ua) != "" {
			return ua
		}
	}
	return codexCLIUserAgent
}

// codexOutboundIdentity 出站身份三元组，三者必须同源自洽：
// originator 与 User-Agent 首段配套（否则上游 404，issue #3901），
// version 等于 User-Agent 的版本段且不低于上游门槛。
type codexOutboundIdentity struct {
	userAgent  string
	originator string
	version    string
}

// resolveCodexOutboundIdentity 由候选 User-Agent 推导自洽的出站身份。
// candidateUA 为空时使用规范 User-Agent；推导不出官方身份时整体回退为规范 CLI 身份。
//
// 候选 UA（面板 / 账号级的管理员显式配置）只贡献客户端名与 OS / 架构 / 终端指纹，
// 其自带的版本段一律用当前生效版本重建：一条填写于某个历史版本的 UA 否则会把出站身份
// 永久钉死在陈旧版本上，绕过版本自动同步，落回上游身份风控更严格的一侧。
// 需要固定版本请填「Codex 客户端版本号」并关闭自动同步。
func resolveCodexOutboundIdentity(candidateUA string) codexOutboundIdentity {
	canonical := codexCanonicalUserAgent()
	if _, _, ok := openai.PairCodexClientIdentity(canonical); !ok {
		canonical = codexCLIUserAgent
	}
	ua := candidateUA
	if strings.TrimSpace(ua) == "" {
		ua = canonical
	}
	originator, pairedUA, ok := openai.PairCodexClientIdentity(ua)
	if !ok {
		if originator, pairedUA, ok = openai.PairCodexClientIdentity(canonical); !ok {
			originator, pairedUA = openai.CodexCLIOriginator, codexCLIUserAgent
		}
	}
	// 旧配置或账号级 UA 可能仍保存 codex-tui。该身份是 sub2api 默认出口曾经
	// 使用的风险指纹，必须与 UA 首段一起归一为 CLI，不能只替换 originator。
	originator, pairedUA, _ = openai.NormalizeCodexClientIdentityToCLI(originator, pairedUA)
	// 生效版本只有一个来源：规范身份（面板版本号 → 自动同步值 → 内置常量，见
	// SettingService.GetOpenAICodexClientVersion）。UA 与 version 头由此同源派生。
	version := codexClientVersionFromUA(canonical)
	if rebuilt := openai.SetCodexUserAgentVersion(pairedUA, version); rebuilt != "" {
		pairedUA = rebuilt
	}
	return codexOutboundIdentity{userAgent: pairedUA, originator: originator, version: version}
}

// codexClientVersionFromUA 取 UA 的版本段作为生效版本；
// 非法或低于上游门槛（低于则上游 404，issue #3901）时回退编译期常量。
func codexClientVersionFromUA(ua string) string {
	version := NormalizeCodexClientVersion(openai.CodexUserAgentVersion(ua))
	if version == "" || CompareVersions(version, codexUpstreamMinVersion) < 0 {
		return codexCLIVersion
	}
	return version
}

// ensureCodexIdentityHeaders 补齐 OAuth（ChatGPT 内部接口）出站请求所需的 Codex 身份头。
// 已有 User-Agent 与 version 保持不变，交给紧随其后的 enforceCodexIdentityHeaders 收口。
func ensureCodexIdentityHeaders(h http.Header) {
	if h == nil {
		return
	}
	identity := resolveCodexOutboundIdentity("")
	if strings.TrimSpace(h.Get("user-agent")) == "" {
		h.Set("user-agent", identity.userAgent)
	}
	if strings.TrimSpace(h.Get("originator")) == "" {
		h.Set("originator", identity.originator)
	}
	if strings.TrimSpace(h.Get("version")) == "" {
		h.Set("version", identity.version)
	}
	h.Set("OpenAI-Beta", "responses=experimental")
}

// applyOpenAICodexProbeHeaders 为合成探测请求补齐 Codex 身份和引擎指纹。
func applyOpenAICodexProbeHeaders(h http.Header) {
	if h == nil {
		return
	}
	ensureCodexIdentityHeaders(h)
	h.Set("X-Codex-Window-ID", uuid.Must(uuid.NewV7()).String()+":0")
}

// enforceCodexIdentityHeaders 收口 OAuth（ChatGPT 内部接口）出站请求的客户端身份头。
// 见 enforceCodexIdentityHeadersWithUA；无账号级自定义 User-Agent 时使用本函数。
func enforceCodexIdentityHeaders(h http.Header) {
	enforceCodexIdentityHeadersWithUA(h, "")
}

// enforceCodexIdentityHeadersWithUA 强制统一 OAuth 出站身份：User-Agent / originator / version
// 一律改写为网关的规范身份，客户端自报身份不参与构造。上游会按客户端身份进行风控分层，
// 命中风险身份的请求会拿到 HTTP 200 + 流内 server_is_overloaded；统一出口可确保没有请求带着
// 第三方或陈旧身份出站，也天然满足 originator 与 UA 首段配套的上游校验（issue #3901）。
//
// overrideUA 是账号级自定义 User-Agent：管理员的显式配置仍然生效，但只贡献客户端名与
// OS / 架构 / 终端指纹——版本段与 originator 都由规范身份重建，不允许出现自相矛盾或陈旧的身份。
//
// 强制统一被 gateway.disable_codex_identity_enforcement 关闭时，退回「按最终 User-Agent 配对
// originator + version 门槛校正」的收口语义，供上游策略变动时回滚。
//
// 仅对携带 originator 的请求生效：compat 桥接等非 ChatGPT 内部接口路径会显式删除 originator，
// 不应被补回。需要从缺失身份头恢复的调用方应先调用 ensureCodexIdentityHeaders。
// 必须在所有 User-Agent 改写之后调用。
func enforceCodexIdentityHeadersWithUA(h http.Header, overrideUA string) {
	if h == nil || h.Get("originator") == "" {
		return
	}
	if !codexIdentityEnforcement.Load() {
		pairCodexIdentityHeaders(h)
		return
	}
	identity := resolveCodexOutboundIdentity(overrideUA)
	h.Set("user-agent", identity.userAgent)
	h.Set("originator", identity.originator)
	h.Set("version", identity.version)
}

// pairCodexIdentityHeaders 是关闭强制统一后的兜底收口：保留客户端真实身份，
// 仅保证 originator 与最终 User-Agent 首段配套、version 不低于上游门槛（issue #3901）。
func pairCodexIdentityHeaders(h http.Header) {
	originator, pairedUA, ok := openai.PairCodexClientIdentity(h.Get("user-agent"))
	if !ok {
		identity := resolveCodexOutboundIdentity("")
		originator, pairedUA = identity.originator, identity.userAgent
		h.Set("version", identity.version)
	}
	h.Set("user-agent", pairedUA)
	h.Set("originator", originator)
	if v := strings.TrimSpace(h.Get("version")); v != "" && CompareVersions(v, codexUpstreamMinVersion) < 0 {
		h.Set("version", resolveCodexOutboundIdentity("").version)
	}
}

// codexHTTPNonOfficialHeaders are headers that official Codex CLI never sends
// on HTTP POST /backend-api/codex/responses (verified against codex-rs).
var codexHTTPNonOfficialHeaders = [...]string{
	"OpenAI-Beta",
	"session_id",
	"conversation_id",
	"x-codex-installation-id",
	"accept-language",
}

// codexWSNonOfficialHeaders is the WS handshake subset: OpenAI-Beta IS sent by
// official Codex CLI on WebSocket handshakes and must be preserved there.
var codexWSNonOfficialHeaders = [...]string{
	"session_id",
	"conversation_id",
	"x-codex-installation-id",
	"accept-language",
}

func getHeaderAllForms(h http.Header, name string) string {
	if h == nil {
		return ""
	}
	if v := strings.TrimSpace(h.Get(name)); v != "" {
		return v
	}
	for k, vals := range h {
		if strings.EqualFold(k, name) {
			for _, v := range vals {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

// projectCodexOutboundHeaders projects outbound Codex headers onto the official
// wire header set: migrates underscored session_id/conversation_id into hyphenated
// session-id/thread-id, canonicalizes session/thread/client-request IDs to UUIDv7
// (never emitting raw 16-hex), aligns x-client-request-id == thread-id, and strips
// non-official headers for the selected transport.
func projectCodexOutboundHeaders(h http.Header, isWebSocket bool) {
	if h == nil || !codexIdentityEnforcement.Load() {
		return
	}
	if getHeaderAllForms(h, "session-id") == "" {
		if isolated := getHeaderAllForms(h, "session_id"); isolated != "" {
			h.Set("session-id", isolated)
		}
	}
	if getHeaderAllForms(h, "thread-id") == "" {
		if isolated := getHeaderAllForms(h, "conversation_id"); isolated != "" {
			h.Set("thread-id", isolated)
		}
	}
	for _, name := range [...]string{"session-id", "thread-id", "x-client-request-id"} {
		if v := getHeaderAllForms(h, name); v != "" {
			deleteHeaderAllForms(h, name)
			h.Set(name, canonicalCodexSessionHeaderValue(v))
		}
	}
	if threadID := getHeaderAllForms(h, "thread-id"); threadID != "" {
		deleteHeaderAllForms(h, "x-client-request-id")
		h.Set("x-client-request-id", threadID)
	}
	var nonOfficial []string
	if isWebSocket {
		nonOfficial = codexWSNonOfficialHeaders[:]
	} else {
		nonOfficial = codexHTTPNonOfficialHeaders[:]
	}
	for _, name := range nonOfficial {
		deleteHeaderAllForms(h, name)
	}
}
