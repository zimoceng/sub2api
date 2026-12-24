# RFC: Session-Continuity-First OpenAI Scheduler (会话连贯优先调度引擎)

- **Status**: Milestone 1, 2 & 3 Implemented
- **Target Branch**: `feat/rust-tls-gateway` (based on `Wei-Shaw/sub2api@v0.2.30`, GNU LGPL-3.0)
- **Author**: `sub2api-rust-gateway` contributors
- **Created**: 2026-12-23

---

## 1. Background & Problem Statement (背景与问题定义)

In multi-account OpenAI / Codex OAuth gateway pools (especially pools composed of lower-quota subscription tiers such as ChatGPT Plus), users frequently observe that a pooled gateway feels noticeably **"less intelligent"** during long coding or agentic sessions than a single dedicated account—even when the underlying model itself is healthy and undegraded.

Root-cause analysis identifies **four cross-account handover penalties** that trigger whenever a long-running sticky session is forced off Account A onto Account B mid-conversation:

1. **Encrypted Reasoning & Remote Compaction Loss (`encrypted_content`)**:
   Under `store=false` Codex Responses, OpenAI encrypts opaque reasoning chains (`reasoning`) and server-side compaction blocks (`compaction` / `compaction_summary`). When a session switches accounts (or crosses OAuth ↔ API Key), Account B may reject Account A's opaque ciphertext (`400 invalid_encrypted_content`). While Sub2API's lineage stripper (`openai_encrypted_content_lineage.go`) salvages the request by stripping unreadable encrypted items, the model loses Account A's internal reasoning draft and—if remote compaction already occurred—early compressed context.
2. **Prompt Cache (KV Cache) Cold-Start Penalty**:
   Prompt caching is scoped per account and `prompt_cache_key`. Switching a 60k–150k token coding session mid-flight forces Account B to re-ingest the entire prefix at 0% cache hit rate, spiking TTFT and rapidly burning Account B's 5h quota window.
3. **Single-Threshold Cliff & Fragmented Quota Contention**:
   Existing schedulers apply a single hard quota pause threshold (e.g. `auto_pause_5h_threshold = 0.65`) identically to both new sessions and existing sticky sessions. A fresh 40-turn coding task can be placed on an account already at `55%` 5h usage, forcing a mid-session switch 2–3 turns later.
4. **Concurrency Blindness to Active Sticky Sessions**:
   In-flight HTTP concurrency caps (`concurrency = 2`) do not bound how many *distinct active heavy sessions* are interleaved on the same account over a 15-minute window. Three heavy coding users taking turns (in-flight concurrency `<= 1`) can exhaust one Plus account's 5h quota in minutes, simultaneously breaking continuity for all three sessions.

---

## 2. Design Goals & Non-Goals (设计目标与边界)

### Goals
1. **Minimize Mid-Session Account Switches** for heavy, multi-turn coding/agentic sessions without degrading overall pool throughput or wasting leftover quota.
2. **Zero-503 Graceful Degradation**: Soft-drain and active-heavy-session limits are **strictly soft tiering rules**, never hard availability vetoes. When all accounts are draining or saturated, requests gracefully overflow to the least-utilized available account.
3. **100% Upstream Backward Compatibility**: Guarded behind `GATEWAY_OPENAI_SESSION_CONTINUITY_ENABLED=false` (and `GATEWAY_OPENAI_SESSION_CONTINUITY_HANDOFF_CHECKPOINT_ENABLED=false`) by default. When disabled, scheduler behavior, scoring, and request payloads are byte-for-byte identical to upstream `v0.2.30`.
4. **Dual-Path Coverage (Advanced + Legacy Schedulers)**: Shared coordinator works identically whether `openai_advanced_scheduler_enabled` is `true` (`defaultOpenAIAccountScheduler`) or `false` (`selectAccountWithLoadAwareness`).
5. **Zero External Dependencies & Zero Mock Breakage**: No new third-party dependencies (`prometheus/client_golang` not required) and zero signature changes to `GatewayCache` (all multi-replica Redis capabilities use optional sub-interfaces preserving all existing test stubs and `depguard` boundaries).

### Non-Goals
- Mutating upstream `/v1/responses` protocol semantics or exposing internal gateway branding (`"sub2api"`) in upstream requests/injected developer messages.
- Hard-blocking traffic when all accounts are in Draining or heavy-session saturation (soft tiering only, never 503).
- Penalizing or pausing accounts when optional background handoff checkpoint generation fails.

---

## 3. Architecture Overview (整体架构)

```text
Incoming OpenAI Request (/v1/responses, /v1/messages, /v1/chat/completions, WS)
        │
        ▼
[1] 0ms Workload Classifier (gjson, zero-copy)
    ├─ Heavy: require_compact OR previous_response_id OR input_bytes >= 24KB OR tools >= 4 OR reasoning/compaction/thinking
    └─ Light: short prompt, low/no tools, single-turn Q&A
        │
        ▼
[2] Sticky Session Check (StickyAccountID > 0 || PreviousResponseID != "")
    ├─ Existing Sticky Hit?
    │    ├─ Hard-Stop Check ONLY (auto_pause_5h / 7d, e.g. 65% / 85%)
    │    ├─ BYPASS soft_drain_cap & max_active_heavy_sessions!
    │    └─ Refresh (accountID, sessionHash) TTL in ActiveHeavySessionTracker (L1 + Redis ZSET)
    │
    └─ New Session (or Sticky Account Hard-Paused / Unavailable)
         │
         ▼
[3] Session-Continuity Tiered Selection (both Advanced & Legacy schedulers)
    ├─ If Heavy Session:
    │    ├─ Tier 1 (Fresh Runway): util5h < soft_drain_cap AND activeHeavy < max_active_heavy_sessions
    │    ├─ Tier 2 (Fresh but Busy): util5h < soft_drain_cap AND activeHeavy >= max_active_heavy_sessions
    │    └─ Tier 3 (Draining Overflow): util5h >= soft_drain_cap (sorted by lowest util5h -> lowest activeHeavy)
    │
    └─ If Light Session:
         ├─ Tier 1 (Drain Harvester): soft_drain_cap <= util5h < hard_stop_cap (harvests leftover fragment quota)
         └─ Tier 2 (Fresh Fallback):  util5h < soft_drain_cap (standard score order)
        │
        ▼
[4] Pre-Send Encrypted Lineage Guard (Milestone 2 + Milestone 3B)
    ├─ Lookup encrypted_content owners (L1 + Redis, 24h TTL)
    ├─ Strip foreign ciphertexts BEFORE upstream send (zero 1-RTT 400)
    └─ If HandoffCheckpointEnabled & foreign compaction has cached checkpoint:
         replace in-place with neutral <context-handoff-checkpoint> developer message (idempotent)
        │
        ▼
[5] Post-Response Provenance & Opt-In Background Handoff (Milestone 2 + Milestone 3B)
    ├─ Record issued encrypted_content ownerID (L1 + async Redis, 24h TTL)
    └─ If HandoffCheckpointEnabled & Account A util5h in [warn_5h, 0.95) & own compaction present:
         dispatch 6-gated background summary via Account A (bound proxy fail-closed + Rust TLS bridge)
         and persist to L1 + Redis (24h TTL)
        │
        ▼
[6] Continuity Observability (atomic.Int64 + Ops JSON & optional ?format=prometheus)
    ├─ session_midway_switch_rate, cache_cold_start_tokens_on_switch
    ├─ encrypted_content_strip_rate (proactive vs reactive split)
    ├─ drain_select_{light,sticky,heavy_fallback}_total + drain_completed_tokens
    ├─ heavy_session_store_backend (redis/memory)
    └─ handoff_checkpoint_{enabled,warn_5h_threshold,generated_total,injected_total,failed_total}
```

---

## 4. Detailed Design (详细设计)

### 4.1 Dual-Watermark & Dual-Window (5h + 7d) Soft-Drain State Machine (双水位/双窗口排水状态机)

Each OpenAI OAuth account with valid, non-stale, non-reset 5h and/or 7d usage snapshots (`openAICanonicalQuotaWindows`, normalized `0..100` -> `util5h = used5h / 100.0`, `util7d = used7d / 100.0`) falls into one of three logical zones:

| Zone | Condition | Existing Sticky Sessions | New Heavy Sessions | New Light Sessions |
| --- | --- | --- | --- | --- |
| **Fresh Runway** | `util5h < soft_drain_5h_threshold` **AND** `util7d < soft_drain_7d_threshold` | Allowed | **Preferred (Tier 1)** if `activeHeavy < max` | Fallback (Tier 2) |
| **Draining** | `util5h >= soft_drain_5h_threshold` **OR** `util7d >= soft_drain_7d_threshold` (while below hard stops) | **Allowed (dedicated finish runway)** | Overflow only (Tier 3, sorted by `max(util5h, util7d)` -> `activeHeavy`, never 503) | **Preferred (Tier 1 fragment harvest)** |
| **Hard-Paused** | `util5h >= hard_stop_5h` (or `util7d >= hard_stop_7d`) | Rejected (`quota_auto_pause`) -> seamless switch | Rejected | Rejected |

**Edge Cases**:
- **API Key / No Snapshot / Expired-Reset Window**: Treated as `Fresh`, non-draining. API Key accounts (typically low-priority fallback) keep their existing priority ordering untouched.
- **Misconfigured `hard_stop <= soft_drain`**: Evaluated independently per window (`5h` and `7d`). If an account's per-account hard-pause threshold is lower than or equal to the corresponding soft-drain threshold, that window skips soft-drain to prevent deadlock while the other window continues working normally.
- **Stale Snapshot**: Reuses existing `openAICodexSnapshotStaleForPause` (2h TTL), `openAIQuotaWindowResetPending`, and `openAIQuotaWindowReset` per window so expired 5h/7d windows immediately return to `Fresh`.

### 4.2 Zero-Copy Workload Classifier (轻/重会话画像分类)

Runs once at request ingress (and re-evaluated on WebSocket failover retries) in a single top-level zero-copy pass via `gjson` (no full `json.Unmarshal`, no body mutation) and attaches `OpenAIWorkloadProfile` to `ctx` via `WithOpenAIWorkloadClassification(ctx, profile)` (computed by `ClassifyOpenAIWorkload(body, cfg, previousResponseID, requireCompact)`):

```go
type OpenAIWorkloadClass string

const (
    OpenAIWorkloadUnknown OpenAIWorkloadClass = ""
    OpenAIWorkloadLight   OpenAIWorkloadClass = "light"
    OpenAIWorkloadHeavy   OpenAIWorkloadClass = "heavy"
)

type OpenAIWorkloadProfile struct {
    Class              OpenAIWorkloadClass `json:"class"`
    InputBytes         int                 `json:"input_bytes"`
    ToolCount          int                 `json:"tool_count"`
    HasReasoningOrComp bool                `json:"has_reasoning_or_comp"`
    RequireCompact     bool                `json:"require_compact"`
    Reason             string              `json:"reason"` // e.g. "require_compact", "previous_response_id", "input_bytes", "tools", "thinking", "reasoning_history", "high_reasoning_effort", "light"
}
```

**Classification Rule (Heavy if ANY condition matches)**:
1. Request is `/responses/compact` (`requireCompact == true`);
2. Request carries `previous_response_id` (argument or payload field, including WS `response.*` envelopes);
3. `HeavyInputBytesThreshold > 0 && len(body) >= HeavyInputBytesThreshold` (default `24576` bytes ≈ 24 KB, ~5k–6k tokens);
4. `HeavyToolsThreshold > 0 && len(tools) >= HeavyToolsThreshold` (default `4`);
5. Anthropic `/v1/messages` extended thinking is enabled (`thinking.type` in `{"enabled", "adaptive"}` or `thinking.budget_tokens > 0` when not disabled);
6. `input` contains `reasoning` / `compaction` / `compaction_summary` / `compaction_trigger` items, OR Anthropic `messages[].content[]` contains `thinking` / `redacted_thinking` blocks (deep array traversal is skipped when `len(body) > 256 KiB` to avoid scanning giant base64 payloads when `HeavyInputBytesThreshold == 0`);
7. `reasoning.effort` / `reasoning_effort` is `"high"` or `"xhigh"`, OR Anthropic `output_config.effort` is `"high"` or `"max"`, AND `len(body) >= 4096` (non-trivial deep reasoning turn).

Otherwise classified as **`light`**.

### 4.3 Bounded Active Heavy Sticky Session Tracker (活跃重度会话槽位追踪)

- Mounted on `OpenAIGatewayService` via `openAISessionContinuityCoordinator` (shared by both Advanced and Legacy schedulers) — zero changes to `GatewayCache` interface.
- **L1 In-Memory Tracker**: `sync.RWMutex` + `accounts map[int64]map[string]int64` (`accountID -> sessionHash -> expiresAtUnixNano`) + reverse index `sessionAccount map[string]int64` (`sessionHash -> accountID`), with:
  - Default TTL: `HeavySessionTTLSeconds = 900` (15 minutes, refreshed on every Heavy turn hitting that account and on subsequent turns of active WebSocket sessions);
  - Atomic cross-account slot release: moving a session to a new account via `Touch` or switching on a Light turn via `ReleaseOtherAccount` / `Delete` immediately frees the prior account's Heavy slot;
  - Hard memory caps: max `4096` tracked accounts × max `64` sessions per account (lazy expiry on read + periodic sweep / oldest-account eviction on write, keeping `sessionAccount` strictly in sync);
  - Account exclusion of current `sessionHash`: `CountExcluding(accountID, sessionHash, now)` excludes the caller's own `sessionHash` so re-selecting or refreshing an existing session never double-counts itself.
- **Distributed Redis ZSET Backing (Milestone 3A)**: Automatically enabled whenever `GatewayCache` implements the optional `GatewayActiveHeavySessionStore` sub-interface (implemented by `*repository.gatewayCache`); see Section 7.1.

### 4.4 Tiered Candidate Ordering (双调度器统一分层逻辑)

To preserve all existing priority/subscription/load/error/TTFT scoring while enforcing continuity goals:
- **Within the same priority tier / candidate pool**, partition candidates into continuity tiers (`Tier 1`, `Tier 2`, `Tier 3` for Heavy; `Tier 1`, `Tier 2` for Light) before final Top-K / weighted selection.
- **Never override hard priority tiers** (e.g., an OAuth pool at `priority = 50` and a fallback API Key at `priority = 100` preserve their priority boundary — draining OAuth accounts at `priority = 50` still rank ahead of emergency API Keys at `priority = 100` for new heavy sessions, while within `priority = 50`, Fresh `< 40%` strictly beats Draining `>= 40%`).

### 4.5 Observability Metrics & Read-Only Ops Endpoint (全套可观测指标)

Implemented with zero external Prometheus dependencies using `atomic.Int64` counters on `openAISessionContinuityCoordinator` (exposed as `OpenAISessionContinuityMetricsSnapshot`) plus a dedicated read-only admin endpoint. Per-logical-request state (`OpenAIRequestContinuityState`, attached via `WithOpenAIRequestContinuityState(ctx)`) ensures multi-attempt failovers capture the pre-request sticky origin once and record logical selection metrics exactly once per logical turn.

- **Endpoint**: `GET /api/v1/admin/ops/openai-scheduler/continuity`
  - Default response: JSON snapshot (`Content-Type: application/json`)
  - Optional query `?format=prometheus`: standard Prometheus text exposition (`text/plain; version=0.0.4; charset=utf-8`)

| JSON Field | Prometheus Metric | Formula / Definition | Hook Site |
| --- | --- | --- | --- |
| `session_midway_switch_rate` (`midway_switch_total`, `existing_sticky_attempts`, `failover_switch_total`) | `sub2api_openai_session_continuity_session_midway_switch_rate` (`_midway_switch_total`, `_existing_sticky_attempts_total`, `_failover_switch_total`) | `midway_switch_total / existing_sticky_attempts` (clamped `<= 1.0`, monotonic atomic read order) | Logical turn completion (`RecordOpenAISessionContinuityCompletion`) & direct `Select` when `prevStickyID > 0 && selectedID != prevStickyID`, plus `RecordOpenAIPlatformAccountSwitch(PlatformOpenAI)` |
| `cache_cold_start_tokens_on_switch` (`switch_observed_responses`) | `sub2api_openai_session_continuity_cache_cold_start_tokens_on_switch_total` (`_switch_observed_responses_total`) | Cumulative `max(0, usage.InputTokens - usage.CacheReadInputTokens)` ONLY on genuine mid-conversation switches (`initialStickyAccountID > 0 && finalAccountID != initialStickyAccountID`) | Text handlers (`Responses`, `Messages`, `ChatCompletions`, `ResponsesWebSocket` `AfterTurn`) via `RecordOpenAISessionContinuityCompletion` |
| `encrypted_content_strip_rate` (`encrypted_strip_events_total`, `encrypted_strip_items_total`, `proactive_encrypted_strip_events_total`, `proactive_encrypted_strip_items_total`, `reactive_encrypted_strip_events_total`, `reactive_encrypted_strip_items_total`) | `sub2api_openai_session_continuity_encrypted_content_strip_rate` (`_encrypted_strip_{events,items}_total`, `_proactive_encrypted_strip_{events,items}_total`, `_reactive_encrypted_strip_{events,items}_total`) | `encrypted_strip_events_total / total_openai_selections`, where `encrypted_strip_* = proactive_* + reactive_*` (only incremented when `itemsStripped > 0` on OpenAI accounts) | Proactive: `stripForeignOpenAIEncryptedContent*` (HTTP standard & passthrough, WS ingress/bridge/passthrough, `/v1/messages`, Cursor `isResponsesShape`) + cross-mode pre-strip; Reactive: `stripSessionInvalidEncryptedContentLogged` & post-400 strip |
| `drain_select_light_total`, `drain_select_sticky_total`, `drain_select_heavy_fallback_total`, `drain_completed_tokens` | `sub2api_openai_session_continuity_drain_select_total{kind="light\|sticky\|heavy_fallback"}`, `sub2api_openai_session_continuity_drain_completed_tokens_total` | Draining account selection breakdown + cumulative `input + output` tokens completed on draining accounts | Account selection & `RecordOpenAISessionContinuityCompletion` when `SelectedAccountDraining == true` |
| `total_openai_selections`, `heavy_requests_total`, `light_requests_total`, `tracked_heavy_accounts`, `active_heavy_sessions`, `heavy_session_store_backend` | `sub2api_openai_session_continuity_selections_total`, `sub2api_openai_session_continuity_workload_requests_total{class="heavy\|light"}`, `_tracked_heavy_accounts`, `_active_heavy_sessions`, `_heavy_session_store_redis` | OpenAI text selection volume (`total == heavy + light`), active heavy slot occupancy, and backing store indicator (`"redis"`/`1` vs `"memory"`/`0`) | `openAISessionContinuityCoordinator` |
| `handoff_checkpoint_enabled`, `handoff_warn_5h_threshold`, `handoff_checkpoint_generated_total`, `handoff_checkpoint_injected_total`, `handoff_checkpoint_failed_total` | `sub2api_openai_session_continuity_handoff_checkpoint_enabled`, `_handoff_warn_5h_threshold`, `_handoff_checkpoint_generated_total`, `_handoff_checkpoint_injected_total`, `_handoff_checkpoint_failed_total` | Opt-in Milestone 3B configuration state plus generated/injected/failed counters (1 per generated summary, 1 per turn injected, 1 per failed/fail-closed job) | `openai_handoff_checkpoint.go` & `openai_encrypted_content_lineage.go` |

---

## 5. Configuration & Recommended Defaults (配置项与建议默认值)

All keys live under `gateway.openai_session_continuity` in `backend/internal/config/config.go` (registered in `setEnvReachableDefaults()` and verified by `TestConfigKeysAreEnvReachable`):

| Config Key (`config.yaml`) | Env Var | Default | Valid Range | Recommended (Plus Pool) | Description |
| --- | --- | --- | --- | --- | --- |
| `enabled` | `GATEWAY_OPENAI_SESSION_CONTINUITY_ENABLED` | `false` | bool | `true` | Master opt-in switch (upstream behavior unchanged & zero Redis ZSET writes when `false`) |
| `soft_drain_5h_threshold` | `GATEWAY_OPENAI_SESSION_CONTINUITY_SOFT_DRAIN_5H_THRESHOLD` | `0.40` | `[0, 1]` | `0.40` (with hard stop `0.65`) | 5h utilization ratio where an account enters Draining for new heavy sessions |
| `soft_drain_7d_threshold` | `GATEWAY_OPENAI_SESSION_CONTINUITY_SOFT_DRAIN_7D_THRESHOLD` | `0.70` | `[0, 1)` | `0.70` (with hard stop `0.85`) | 7d utilization ratio where an account enters Draining for new heavy sessions (`0` disables) |
| `max_active_heavy_sessions` | `GATEWAY_OPENAI_SESSION_CONTINUITY_MAX_ACTIVE_HEAVY_SESSIONS` | `1` | int (`<=0` disables) | `1` (Plus) / `3` (Pro) | Soft cap of concurrent distinct active heavy sessions per account |
| `heavy_session_ttl_seconds` | `GATEWAY_OPENAI_SESSION_CONTINUITY_HEAVY_SESSION_TTL_SECONDS` | `900` | `>= 0` | `900` (15m) | Sliding TTL for an active heavy session slot on an account |
| `heavy_input_bytes_threshold` | `GATEWAY_OPENAI_SESSION_CONTINUITY_HEAVY_INPUT_BYTES_THRESHOLD` | `24576` | `>= 0` | `24576` (24 KB) | Request body size threshold classifying a request as Heavy |
| `heavy_tools_threshold` | `GATEWAY_OPENAI_SESSION_CONTINUITY_HEAVY_TOOLS_THRESHOLD` | `4` | `>= 0` | `4` | Number of `tools` entries classifying a request as Heavy |
| `handoff_checkpoint_enabled` | `GATEWAY_OPENAI_SESSION_CONTINUITY_HANDOFF_CHECKPOINT_ENABLED` | `false` | bool | `false` (opt-in `true` for long compaction workloads) | Master opt-in switch for Milestone 3B proactive handoff summary generation & injection (requires `enabled=true`) |
| `handoff_warn_5h_threshold` | `GATEWAY_OPENAI_SESSION_CONTINUITY_HANDOFF_WARN_5H_THRESHOLD` | `0.55` | `(0, 0.95)` | `0.55` (with hard stop `0.65`) | 5h utilization watermark where Account A begins distilling its own `compaction` items (`[warn, 0.95)`) |
| `handoff_summary_max_tokens` | `GATEWAY_OPENAI_SESSION_CONTINUITY_HANDOFF_SUMMARY_MAX_TOKENS` | `800` | `[128, 4096]` | `800` | Prompt token budget guiding generated handoff summaries |
| `handoff_cache_ttl_seconds` | `GATEWAY_OPENAI_SESSION_CONTINUITY_HANDOFF_CACHE_TTL_SECONDS` | `86400` | `[60, 604800]` | `86400` (24h) | Cache TTL for handoff checkpoint summaries in L1 + Redis |

---

## 6. Milestone 2: Proactive `encrypted_content` Owner Tracking & Zero-400 Pre-Strip (Implemented)

While Milestone 1 minimizes mid-session switches, unavoidable failovers (rate limits, hard quota pause, upstream outages) still move an active conversation from Account A to Account B. Milestone 2 eliminates the 1-RTT `400 invalid_encrypted_content` penalty on those switches by tracking ciphertext provenance at issuance time and stripping foreign ciphertexts *before* sending to Account B.

### 6.1 Canonical Owner Boundary & Core Invariants

1. **Canonical Credential Principal (`openAIEncryptedContentOwnerID`)**:
   - Returns `0` for `nil` or non-OpenAI accounts (opt-out).
   - For credential shadows (`account.IsShadow()` with valid `ParentAccountID`), maps to `*account.ParentAccountID` so a Spark shadow and its OAuth parent share the exact same owner ID on both issuance and pre-send check.
   - Otherwise returns `account.ID`.
2. **Strict Fail-Open Semantics**:
   - `ownerID == 0` (unknown, expired, pre-existing ciphertext, or Redis timeout/error) → **preserve untouched** (existing reactive 400 recovery remains the fallback).
   - `ownerID > 0 && ownerID == targetOwnerID` → **preserve untouched** (same credential principal can decrypt).
   - `ownerID > 0 && ownerID != targetOwnerID` → **proactively strip before upstream send**.
3. **Attempt Immutability & No False Blacklisting**:
   - Proactive stripping produces a fresh attempt payload copy; it **never mutates** handler-owned immutable `forwardBody` / `poolPolicyBody` / `firstClientMessage`.
   - Proactively stripped foreign digests are **never written** to the session-global `MarkSessionInvalidEncryptedContent` blacklist, so if a later turn returns to Account A, Account A's ciphertexts remain intact.
   - On the standard HTTP/WSv2 path (`openai_gateway_forward.go`), proactive stripping updates `lineageEntryBody`, `requestView`, and clears `reqBody = nil` so a subsequent reactive 400 caused by a different unknown ciphertext never re-collects already-stripped digests.
4. **Zero Hot-Path Overhead**:
   - Every response observer and pre-send guard short-circuits with `bytes.Contains(payload, []byte("encrypted_content"))` before any JSON parsing, lock acquisition, or Redis I/O.

### 6.2 Two-Tier Storage: Bounded L1 + Optional Redis Sub-Interface (`24h` TTL)

- **Zero `GatewayCache` Breakage**: Multi-replica Redis sharing is declared via an optional sub-interface in `openai_ws_state_store.go` (`OpenAIEncryptedContentOwnerCache`: `BindEncryptedContentOwners`, `GetEncryptedContentOwners`) implemented by `*repository.gatewayCache` with a compile-time assertion.
- **Redis Layout (`gateway_cache.go`)**:
  - Key: `openai:enc_owner:<sha256_hex>`, deduplicated up to a **512-digest tail guardrail** (keeping the newest 512 digests in original order on extreme sessions) and executed in **64-digest chunks**.
  - Write: L1 updates synchronously; Redis `rdb.Pipeline()` chunked `SET EX` runs via a bounded non-blocking async semaphore (32 slots, dropping gracefully to L1-only under saturation) using a detached `context.Background()` unconditionally capped at a 2s timeout so streaming turns never stall and client disconnects do not drop bindings.
  - Read: chunked `rdb.MGet` unconditionally capped at a 500ms timeout; skips `redis.Nil` / non-positive integers and fails open on error.
- **Bounded L1 (`defaultOpenAIWSStateStore`)**:
  - `encryptedContentOwners map[string]openAIEncryptedContentOwnerBinding` capped at `openAIWSStateStoreMaxEntriesPerMap` (`65536`) with incremental expiry sweep in `maybeCleanup()`.
  - Default TTL: **`24h`** (`max(s.openAIWSSessionStickyTTL(), 24h)`, upgraded from `2h` in Milestone 3A based on production evidence in Section 8 so marathon coding sessions never expire owner mappings).
  - Read path queries L1 first, fetches only L1-missing/expired digests from Redis in one `MGET`, and backfills L1 (`2h` L1 backfill TTL) so subsequent turns incur zero network overhead.
- **Multi-Replica `x-codex-turn-state` Provenance & Native WS/WSv2 Guard (`OpenAICodexTurnStateOriginCache`)**:
  - Complementary optional `GatewayCache` sub-interface (`BindCodexTurnStateOrigin`, `GetCodexTurnStateOrigin`, `DeleteCodexTurnStateOrigin`) implemented by `*repository.gatewayCache` using SHA-256 hashed Redis keys (`openai:turn_state_origin:<sha256_hex(seed)>`, 2s write / 500ms read / 1s delete unconditional timeout caps, default `1h` TTL).
  - Write path updates L1 synchronously and persists asynchronously to Redis via a 32-slot non-blocking semaphore (`context.Background()` + 2s cap); read path checks L1 first (zero Redis I/O on warm hit or when no `x-codex-turn-state` is echoed), falls back to Redis on cold/expired L1 with strict Fail-Open, and backfills L1 on hit.
  - Wired symmetrically across HTTP, WS `http_bridge`, and non-`http_bridge` native WS / WSv2 (`forwardOpenAIWSV2`, `ctx_pool`/`shared`/`dedicated` ingress, and WSv2 passthrough) so foreign `x-codex-turn-state` echoes are stripped before upstream handshakes (without touching account-isolated `stateStore.GetSessionTurnState` entries) while upstream handshake `x-codex-turn-state` responses update shared L1 + Redis provenance. Also aligned Linux ARM64 Codex persona to Rust `std::env::consts::ARCH` (`aarch64`, macOS remains `arm64`).

### 6.3 End-to-End Hook Coverage

```text
Upstream Response (Issuance -> Bind ownerID)
  ├─ 1. HTTP non-passthrough SSE / JSON / SSE-to-JSON (/responses & /compact, incl. response.output_item.added compaction)
  ├─ 2. HTTP passthrough SSE / JSON / SSE-to-JSON (/responses & /compact)
  ├─ 3. /v1/messages ForwardAsAnthropic (streaming & buffered streaming Responses events)
  ├─ 4. WSv2 upstream forwarder (forwardOpenAIWSV2)
  ├─ 5. WS ingress native & WSv2 passthrough (sendAndRelay, BeforeWriteClient with terminal Reset)
  └─ 6. WS HTTP bridge (proxyOpenAIWSHTTPBridgeTurn)
        (single-stream dedup avoids writing twice across output_item.added/done + response.completed)

Pre-Send Request (Lookup owners -> Strip foreign [+ optional Handoff Injection] -> Record proactive metric)
  ├─ 1. HTTP /v1/responses & /compact: Standard path + Passthrough path
  ├─ 2. /v1/messages ForwardAsAnthropic (translated Responses input)
  ├─ 3. WS ingress: http_bridge (payload + replay + failover replay), Native WS (payload + replay), WSv2 passthrough (first + follow-up frames)
  ├─ 4. /v1/chat/completions Cursor isResponsesShape -> Responses upstream
  └─ 5. Cross-mode passthrough -> non-passthrough failover (deriveOpenAIForwardAttemptBody -> proactive metric)
```

---

## 7. Milestone 3: Distributed Heavy Slots & Opt-In Proactive Handoff Checkpoint (Implemented)

### 7.1 Milestone 3A: Redis ZSET Distributed Heavy Session Store & `24h` Owner TTL

1. **Owner TTL Upgraded `2h` → `24h`**:
   Production telemetry (Section 8) showed that the only 2 reactive `400 invalid_encrypted_content` events out of 2,489 heavy requests came from >2h marathon sessions whose `encrypted_content` owner entries had aged out. Raising `openAIEncryptedContentOwnerDefaultTTL` to `24h` (with `2h` L1 backfill TTL on cold replicas) eliminates marathon-session expiry while preserving bounded memory.
2. **Distributed Redis ZSET Active Heavy Session Slots (`GatewayActiveHeavySessionStore`)**:
   - Optional sub-interface on `GatewayCache` implemented by `*repository.gatewayCache` (`TouchActiveHeavySession`, `ReleaseActiveHeavySession`, `BatchCountActiveHeavySessionsExcluding`) without altering the core `GatewayCache` interface.
   - **Redis Schema**:
     - Per-account ZSET `openai:heavy_sessions:<accountID>` (member = `sessionHash`, score = `expireUnixMs`, capped at 64 entries per account, TTL = `ttl + 60s`).
     - Reverse ownership key `openai:heavy_session_owner:<sessionHash>` → `<accountID>` enabling atomic cross-replica slot migration via Lua script (`touchActiveHeavySessionScript` / `releaseActiveHeavySessionScript`).
   - **Hot-Path Protection**:
     - When `enabled=false`, only local L1 memory is updated for passive baseline metrics (`tracked_heavy_accounts` / `active_heavy_sessions`), emitting **zero** Redis ZSET reads or writes (`Touch`/`Release`/`BatchCount` == 0).
     - When `enabled=true`, writes update L1 synchronously + enqueue coalesced per-session async Redis persistence over a 32-slot bounded semaphore (`1s` timeout) paired with a short `<= 2s` local overlay so same-pod bursts immediately observe mutations without waiting on Redis.
     - Candidate selection performs a single chunked Redis pipeline `ZCOUNT` + `ZSCORE` (`150ms` unconditional read timeout cap, 64 accounts/chunk, 512 accounts max) and fails open cleanly to L1 memory on Redis error/timeout.
   - **Observability**: Exposed via `heavy_session_store_backend` (`"redis"` | `"memory"`) and `sub2api_openai_session_continuity_heavy_session_store_redis` (`1` | `0`).

### 7.2 Milestone 3B: Opt-In Proactive Handoff Checkpoint (`openai_handoff_checkpoint.go`)

When a long session relies on remote server-side compaction (`compaction` / `compaction_summary`), Account B cannot decrypt Account A's compacted history ciphertext even after Milestone 2 eliminates the `400` round-trip. Milestone 3B adds an **opt-in (`handoff_checkpoint_enabled=false` by default)** silent handoff distillation loop that uses Account A to crystallize a concise plain-text checkpoint *before* switching accounts, then seamlessly injects it in-place when Account B strips Account A's `compaction` item.

1. **Two-Tier Checkpoint Cache & Distributed Singleflight Lock (`OpenAIHandoffCheckpointCache` + `OpenAIWSStateStore`)**:
   - Optional `GatewayCache` sub-interface (`BindHandoffCheckpoint`, `GetHandoffCheckpoint`, `TryClaimHandoffCheckpointGeneration`) implemented by `*repository.gatewayCache`:
     - Checkpoint key: `openai:handoff_ckpt:<sha256_hex>` (UTF-8-safe truncation `<= 8192` bytes, write `2s`, read `500ms`, default TTL `24h`).
     - Distributed singleflight lock key: `openai:handoff_lock:<sha256_hex>` (`SET ... 1 NX EX 60`, `500ms` timeout cap) preventing multi-replica duplicate generation for the same `compactionDigest` (Fail-Open to local `openaiHandoffInFlight` on Redis error/timeout).
   - Bounded L1 in `defaultOpenAIWSStateStore`: `handoffCheckpoints` capped at `4096` entries, incrementally swept in `maybeCleanup()`, 16-slot non-blocking async Redis writer (`context.Background()` + `2s`), and `2h` L1 backfill on Redis read hit (strict Fail-Open on error).
2. **Zero Hot-Path Overhead & Pure Extractor**:
   - Pre-pruning guard: `bytes.Contains(payload, "compaction") && bytes.Contains(payload, "encrypted_content")` skips 99.9% of ordinary traffic with 0 JSON parses, 0 allocations, and 0 locks.
   - `extractLatestOpenAICompactionItemRaw` strictly matches `type == "compaction" || type == "compaction_summary"` with non-empty string `encrypted_content` (never matches ordinary `reasoning`) and returns an independent byte copy of the latest item.
   - Streaming responses (`handleStreamingResponse`, `handleStreamingResponsePassthrough`, `proxyOpenAIWSHTTPBridgeTurnWithTurnState`) use a zero-buffer `openAIHandoffCompactionObserver` that only retains the latest compaction item bytes.
   - **Path Coverage**:
     - **Generation trigger**: HTTP standard (`/v1/responses`, `/v1/responses/compact` streaming, non-streaming, SSE-to-JSON), HTTP passthrough (streaming, non-streaming, SSE-to-JSON), and WS `http_bridge` (`proxyOpenAIWSHTTPBridgeTurnWithTurnState`).
     - **Pre-send injection**: all Milestone 2 pre-strip paths, including HTTP standard & passthrough, `/v1/messages` (`ForwardAsAnthropic`), WS `http_bridge`, Native WS (`ctx_pool`/`shared`/`dedicated`), WSv2 passthrough, and Cursor `/v1/chat/completions` (`isResponsesShape`).
3. **Strict 6-Gate Trigger (`maybeTriggerOpenAIHandoffCheckpoint`)**:
   1. `cfg.Enabled && cfg.HandoffCheckpointEnabled` are both `true`;
   2. `account != nil && account.IsOpenAIOAuthLike() && account.ID > 0 && accessToken != "" && s.httpUpstream != nil`;
   3. Account A's effective 5h utilization is inside `[handoff_warn_5h_threshold, 0.95)` **or** effective 7d utilization is inside `[warn_7d, 0.95)` (where `warn_7d` derives from `max(soft_drain_7d_threshold, hard_stop_7d - 0.10)` with `0.75` fallback, and neither active window has reached `0.95`; fresh `x-codex-*` response headers are merged without mutating shared `account.Extra` and expired `codex_{5h,7d}_reset_at` timestamps are cleared when omitted) — allowing Account A to finish one last handoff even on the exact turn it crosses `65%` 5h or `85%` 7d hard pause while still `< 95%`;
   4. Extracts latest compaction item from response output (owned by Account A) or falls back to request input **only after verifying `stateStore.GetEncryptedContentOwners[digest] == openAIEncryptedContentOwnerID(account)`** (never attempts to decrypt foreign ciphertexts);
   5. Skips if `digest` is inside the bounded L1 failure cooldown (`10m`, max `1024` entries) or if `stateStore.GetHandoffCheckpoint(ctx, digest)` is already cached;
   6. Local singleflight dedup (`sync.Map.LoadOrStore`) + 4-slot non-blocking semaphore + Redis NX distributed singleflight lock (`openai:handoff_lock:<sha256>`, `60s` TTL, `500ms` cap, Fail-Open on Redis error).
4. **Authentic Identity & Fail-Closed Proxy Guard**:
   - Detached `context.Background()` with `45s` timeout; resolves `credAccount` **before** proxy resolution (for Spark shadow accounts, missing `accountRepo`, invalid `ParentAccountID`, or parent lookup errors abort **100% Fail-Closed**). When a shadow has `ProxyID == nil` (and no explicit shadow initial-proxy requirement), inherits and validates the parent `credAccount`'s bound proxy via `resolveAccountBoundProxyURL(bgCtx, proxyAccount, s.proxyRepo)` (**100% Fail-Closed**, zero direct egress).
   - Routes via `chatgptCodexURL` with `credAccount`'s canonical `ResolveAccountCodexIdentity` (`User-Agent`, `Originator`, `Version`), `Authorization: Bearer`, `chatgpt-account-id`, `Accept: text/event-stream`, full official Codex session headers (`session-id`, `thread-id`, `x-client-request-id`, `x-codex-window-id`, Rust-serde `x-codex-turn-metadata` with canonical RFC 9562 UUIDv7s derived orthogonally from `credAccount` + `digest`), and `withOpenAIBridgeAccountID(reqCtx, credAccount)` / `credAccount.Concurrency` (ensuring traffic transits `codex-tls-bridge` with `credAccount`'s isolated Rust TLS pool and CookieJar).
   - Sends neutral Codex OAuth Responses payload (`store: false`, `stream: true`, normalized model falling back to `gpt-5.4`, official model-matched `defaultCodexSynthInstructions(model)` base prompt, distillation instructions in the `user` message guided by `handoff_summary_max_tokens`, **strictly omitting `max_output_tokens`**, and **zero `"sub2api"` branding**).
   - Reads response via `io.LimitReader(resp.Body, 2<<20 + 1)` with strict terminal validation: SSE streams must reach a clean terminal `response.completed` / `response.done` or `[DONE]` with no `response.failed` / `error` / `response.incomplete` / failed-incomplete-cancelled status, no non-empty `error` object, no `scanner.Err()`, and no 2 MiB truncation; non-streaming JSON fallback similarly rejects failed/incomplete/cancelled statuses and non-empty `error` objects. Only verified complete summaries are UTF-8 safely trimmed `<= 8192` bytes, cached, and counted in `handoff_checkpoint_generated_total`. Any error / non-2xx / partial / failed output increments `handoff_checkpoint_failed_total` (plus 10m per-digest L1 cooldown), never writes partial fragments to L1/Redis, and **never penalizes or pauses Account A**.
5. **Seamless In-Place Cross-Account Injection**:
   - Integrated directly into Milestone 2's pre-strip (`stripOpenAIInvalidEncryptedContent{Items,Raw,FromReplayItems}WithHandoff`), covering HTTP standard/passthrough, `/v1/messages`, WS `http_bridge`, Native WS, WSv2 passthrough, and Cursor `isResponsesShape`.
   - When `cfg.Enabled && cfg.HandoffCheckpointEnabled` and a foreign `compaction` / `compaction_summary` item is proactively stripped:
     - If a cached summary exists and the identical `<context-handoff-checkpoint>` block is not already present in `input` / replay items (idempotent), neutralizes any internal case-insensitive `<context-handoff-checkpoint...>` / `</context-handoff-checkpoint...>` tags via `&lt;`/`&gt;` escaping (with UTF-8- and entity-safe 8192-byte truncation) before wrapping in the outer delimiter, replaces the stripped compaction item **in-place** with a standard neutral OpenAI Responses `developer` message (`role: "developer"`, `content: [{"type": "input_text", "text": "<context-handoff-checkpoint>\n<summary>\n</context-handoff-checkpoint>"}]`, zero `"sub2api"` branding), and increments `handoff_checkpoint_injected_total` once per turn.
     - If no cached summary exists (or flag disabled), retains exact Milestone 2 delete behavior (still zero 400).
     - Preserves full attempt immutability; returning to Account A keeps Account A's original `compaction` ciphertext untouched without injecting duplicate checkpoints.

---

## 8. Anonymized Production Evaluation (50-Account Plus Pool, 3h Peak Load)

To validate Milestone 1 and Milestone 2 under real high-intensity coding traffic—and to empirically size Milestone 3—a 3-hour peak production soak was observed on an anonymized **50-account ChatGPT Plus OAuth pool** (`soft_drain_5h_threshold = 0.40`, per-account hard pause `5h = 65%` / `7d = 85%`, `max_active_heavy_sessions = 1`, `codex-tls-bridge` Rust TLS sidecar active, `GATEWAY_OPENAI_WS_FORCE_HTTP=true` + `http_bridge`). All tenant, account, host, and network identifiers are completely omitted.

### 8.1 Aggregate Workload & Cache Efficiency

| Metric | Observed Value (3h Peak Window) | Notes |
| --- | --- | --- |
| Total Requests (`heavy_requests_total`) | **2,489** (100% Heavy workload) | Multi-turn coding/agentic sessions |
| Active OAuth Plus Accounts Utilized | **39** (out of 50-account pool) | Clean load spreading without thrashing full pool |
| Total Pool Input Tokens | **270.6M** (`2.706 亿`) | Sustained long-context coding workload |
| Pool-Wide Prompt Cache Hit Rate | **94.5%** | Sticky continuity preserved KV cache warmth across turns |
| HTTP `429` Rate-Limit Errors | **0** | Zero upstream rate-limit rejections |
| Rust TLS Bridge Errors | **0** | 100% clean HTTP/2 + per-account CookieJar transport |
| `/compact` Triggers | **0** | Continuity preserved context headroom cleanly |

### 8.2 Soft-Drain & Active Heavy Slot Efficacy (Milestone 1)

| Metric | Observed Value | Interpretation |
| --- | --- | --- |
| Turns Absorbed in Draining Zone (`40%–65%`) | **606** | Existing sticky sessions finished cleanly on dedicated draining runway |
| Tokens Completed in Draining Zone (`drain_completed_tokens`) | **117.6M** (`1.176 亿`) | 43.5% of total pool volume completed without forced mid-task switches |
| Heavy-Session Draining Overflows (`drain_select_heavy_fallback_total`) | **1** | Only 1 out of 2,489 heavy requests ever had to overflow onto a draining account (zero 503s) |

### 8.3 Proactive Pre-Strip Efficacy & Root Cause for Milestone 3A `24h` Owner TTL (Milestone 2 → 3A)

| Metric | Observed Value | Interpretation |
| --- | --- | --- |
| Proactive Pre-Strip Events (`proactive_encrypted_strip_events_total`) | **1,019** | Cross-account turns cleaned *before* upstream send (zero 1-RTT 400 penalty) |
| Encrypted Items Proactively Stripped (`proactive_encrypted_strip_items_total`) | **67,188** | Average ~65.9 foreign encrypted items stripped per cross-account turn |
| Reactive Post-400 Strip Events (`reactive_encrypted_strip_events_total`) | **2** | **99.8% proactive interception rate** (`1,019 / 1,021`) |
| Root Cause of the 2 Reactive 400s | Legacy **`2h`** owner TTL expired during >2h marathon sessions | Directly drove **Milestone 3A** to raise `openAIEncryptedContentOwnerDefaultTTL` from **`2h` → `24h`** (with `2h` L1 backfill TTL), eliminating marathon-session ownership expiry |

### 8.4 Engineering Takeaways

1. **Session-Continuity-First Scheduling Works at Scale**: Sustaining **94.5% Prompt Cache hit rate** across **270.6M input tokens** on a ChatGPT Plus pool with **0 HTTP 429s** and **only 1 draining heavy overflow** confirms that isolating heavy sessions (`max_active_heavy_sessions = 1`) and reserving the `40%–65%` soft-drain runway delivers near-dedicated-account continuity on pooled Plus accounts.
2. **Proactive Provenance Eliminated 99.8% of Cross-Account 400s**: Intercepting **67,188** foreign ciphertexts across **1,019** turns before transmission left only **2** misses—both traceable to the initial `2h` owner TTL—which Milestone 3A permanently closed with `24h` Redis owner TTL plus distributed Redis ZSET heavy session slot sync.
3. **Opt-In Handoff Checkpoints (Milestone 3B) Complete the Continuity Loop**: Even though `/compact` triggers were `0` during this 3h soak, sessions that do cross remote compaction boundaries can now opt in (`handoff_checkpoint_enabled=true`) to preserve semantic continuity across forced switches at zero overhead for standard turns.

---

## 9. Verification Plan (测试与验收计划)

1. **Milestone 1 Unit Tests (`openai_session_continuity_test.go`, `config_test.go`, `ops_openai_continuity_handler_test.go`)**:
   - Feature disabled (`enabled=false`): 100% identical selection order and zero-value `OpenAIAccountSchedulerMetricsSnapshot`.
   - Zero-copy workload classifier, dual-watermark soft-drain tiering (Fresh vs Draining vs Hard-Paused, priority boundary preservation, zero-503 overflow), active heavy session tracker, Advanced + Legacy schedulers, and JSON + `?format=prometheus` admin ops endpoint.
2. **Milestone 2 & 3A Unit Tests (`gateway_cache_encrypted_owner_test.go`, `gateway_cache_heavy_sessions_test.go`, `gateway_cache_turn_state_test.go`, `openai_codex_turn_state_test.go`, `openai_ws_state_store_test.go`, `openai_encrypted_content_lineage_test.go`, `openai_session_continuity_test.go`)**:
   - `miniredis` tests for `OpenAIEncryptedContentOwnerCache` (`24h` default TTL, 64-item chunking, 512 tail cap, 2s/500ms timeout caps), `GatewayActiveHeavySessionStore` (Redis ZSET atomic touch/move/release, `ZCOUNT`/`ZSCORE` self-exclusion, 150ms read cap, local overlay + fail-open), and `OpenAICodexTurnStateOriginCache` (SHA-256 hashed keys, TTL, delete, 2s/500ms/1s timeout caps, multi-replica L1+Redis strip/keep/fail-open, and native WS/WSv2/passthrough echo guard + provenance interop).
   - End-to-end cross-account pre-strip across HTTP standard/passthrough, WS ingress/bridge/passthrough, `/v1/messages`, and Cursor `isResponsesShape`.
3. **Milestone 3B Unit Tests (`config_test.go`, `gateway_cache_handoff_checkpoint_test.go`, `openai_ws_state_store_test.go`, `openai_handoff_checkpoint_test.go`, `ops_openai_continuity_handler_test.go`)**:
   - Config defaults, env reachability (`TestConfigKeysAreEnvReachable`), and boundary validation for all 4 handoff keys.
   - `miniredis` roundtrip, 8192-byte UTF-8-safe truncation (3-byte CJK & 4-byte emoji boundaries), `24h` default TTL, 2s write / 500ms read timeout caps, and nil-client error handling.
   - All 6 trigger gates individually verified (master/handoff switches, OAuth+token+upstream checks, `[warn_5h, 0.95)` band including post-hard-pause `70%` and fresh `x-codex-*` header bumps, strict `compaction` ownership check excluding ordinary `reasoning` and foreign ciphertexts, cache-hit skip, singleflight dedup & 4-slot non-blocking graceful drop).
   - Proxy Fail-Closed guard (invalid/disabled proxy aborts with 0 upstream calls and 0 account penalties) and upstream failure non-penalization.
   - Full closed-loop test: Account A (`58%`) generates checkpoint with exact `ResolveAccountCodexIdentity` + `X-Bridge-Account-Id` + zero `"sub2api"` branding -> L1 + Redis persistence -> switch to Account B replaces foreign compaction in-place with neutral `<context-handoff-checkpoint>` developer message (`generated=1`, `injected=1`, immutable original body) -> return to Account A preserves original compaction ciphertext untouched -> idempotency check prevents duplicate injection -> response completion capture across standard streaming/non-streaming/SSE-to-JSON, passthrough, and WS HTTP bridge.
   - Admin ops endpoint JSON & `?format=prometheus` assertions for all 5 handoff metrics.
