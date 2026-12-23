# RFC: Session-Continuity-First OpenAI Scheduler (会话连贯优先调度引擎)

- **Status**: Implemented (Milestone 1 & Milestone 2)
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
3. **100% Upstream Backward Compatibility**: Guarded behind `GATEWAY_OPENAI_SESSION_CONTINUITY_ENABLED=false` by default. When disabled, scheduler behavior, scoring, and metric snapshots are byte-for-byte identical to upstream `v0.2.30`.
4. **Dual-Path Coverage (Advanced + Legacy Schedulers)**: Shared coordinator works identically whether `openai_advanced_scheduler_enabled` is `true` (`defaultOpenAIAccountScheduler`) or `false` (`selectAccountWithLoadAwareness`).
5. **Zero External Dependencies & Zero Mock Breakage**: No new third-party dependencies (`prometheus/client_golang` not required) and zero signature changes to `GatewayCache` (preserving all 17 existing test stubs).

### Non-Goals (Milestone 1–2)
- Active server-side plaintext handoff summarization before forced switch (deferred to **Milestone 3: Proactive Context Handoff Checkpoint**).
- Multi-node distributed Redis ZSET sync for active heavy sessions (Milestone 1 provides a bounded in-memory tracker plus an optional `GatewayActiveHeavySessionStore` sub-interface hook; Milestone 2 adds multi-replica Redis sync specifically for `encrypted_content` ownership via the optional `OpenAIEncryptedContentOwnerCache` sub-interface).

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
    │    └─ Refresh (accountID, sessionHash) TTL in ActiveHeavySessionTracker (if Heavy)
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
[4] Continuity Observability (atomic.Int64 + Ops JSON & optional ?format=prometheus)
    ├─ session_midway_switch_rate (midway_switch_total / existing_sticky_attempts)
    ├─ cache_cold_start_tokens_on_switch (+ switch_observed_responses)
    ├─ encrypted_content_strip_rate (encrypted_strip_events_total / total_openai_selections)
    └─ drain_select_{light,sticky,heavy_fallback}_total + drain_completed_tokens
```

---

## 4. Detailed Design (详细设计)

### 4.1 Dual-Watermark Soft-Drain State Machine (双水位排水状态机)

Each OpenAI OAuth account with a valid, non-stale, non-reset 5h usage snapshot (`openAICanonicalQuotaWindows`, normalized `0..100` -> `util5h = usedPercent / 100.0`) falls into one of three logical zones:

| Zone | Condition | Existing Sticky Sessions | New Heavy Sessions | New Light Sessions |
| --- | --- | --- | --- | --- |
| **Fresh Runway** | `util5h < soft_drain_5h_threshold` | Allowed | **Preferred (Tier 1)** if `activeHeavy < max` | Fallback (Tier 2) |
| **Draining** | `soft_drain_5h_threshold <= util5h < hard_stop_5h` | **Allowed (dedicated finish runway)** | Overflow only (Tier 3, never 503) | **Preferred (Tier 1 fragment harvest)** |
| **Hard-Paused** | `util5h >= hard_stop_5h` (or `7d >= hard_stop_7d`) | Rejected (`quota_auto_pause`) -> seamless switch | Rejected | Rejected |

**Edge Cases**:
- **API Key / No 5h Snapshot / Expired-Reset Window**: Treated as `util5h = 0` (`Fresh`, non-draining). API Key accounts (typically low-priority fallback) keep their existing priority ordering untouched.
- **Misconfigured `hard_stop_5h <= soft_drain_5h`**: If an account's per-account `auto_pause_5h_threshold` is lower than or equal to `soft_drain_5h_threshold`, the account never enters Draining (transitions directly from Fresh to Hard-Paused).
- **Stale Snapshot**: Reuses existing `openAICodexSnapshotStaleForPause` (2h TTL) and `openAIQuotaWindowReset` so expired 5h windows immediately return to `Fresh`.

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

- Mounted on `OpenAIGatewayService` via `openAISessionContinuityCoordinator` (shared by both Advanced and Legacy schedulers) — zero changes to `GatewayCache` interface (17 test mocks stay untouched).
- Data structure: `sync.RWMutex` + `accounts map[int64]map[string]int64` (`accountID -> sessionHash -> expiresAtUnixNano`) + reverse index `sessionAccount map[string]int64` (`sessionHash -> accountID`), with:
  - Default TTL: `HeavySessionTTLSeconds = 900` (15 minutes, refreshed on every Heavy turn hitting that account and on subsequent turns of active WebSocket sessions);
  - Atomic cross-account slot release: moving a session to a new account via `Touch` or switching on a Light turn via `ReleaseOtherAccount` / `Delete` immediately frees the prior account's Heavy slot;
  - Hard memory caps: max `4096` tracked accounts × max `64` sessions per account (lazy expiry on read + periodic sweep / oldest-account eviction on write, keeping `sessionAccount` strictly in sync);
  - Account exclusion of current `sessionHash`: when checking whether `sessionHash` fits on `accountID`, `CountExcluding(accountID, sessionHash, now)` excludes the caller's own `sessionHash` so re-selecting or refreshing an existing session never double-counts itself!
- Optional future extension interface (`GatewayActiveHeavySessionStore`) reserved for multi-replica Redis ZSET backing without breaking existing mocks.

### 4.4 Tiered Candidate Ordering (双调度器统一分层逻辑)

To preserve all existing priority/subscription/load/error/TTFT scoring while enforcing continuity goals:
- **Within the same priority tier / candidate pool**, partition candidates into continuity tiers (`Tier 1`, `Tier 2`, `Tier 3` for Heavy; `Tier 1`, `Tier 2` for Light) before final Top-K / weighted selection.
- **Never override hard priority tiers** (e.g., an OAuth pool at `priority = 50` and a fallback API Key at `priority = 100` preserve their priority boundary unless `priority` is equal — specifically, continuity tiering operates cleanly inside each priority band or via tier-aware ordering so low-priority emergency API Key `#24` is never prematurely pulled ahead of healthy OAuth accounts!).
- **CRITICAL GUARD**: Verify that draining OAuth accounts (`priority = 50`, `5h = 50%`) still rank **ahead of** fallback API Keys (`priority = 100`) for new heavy sessions (so a high-priority OAuth draining overflow still runs before burning paid API-key fallback, while within the `priority = 50` OAuth pool, Fresh `< 40%` strictly beats Draining `>= 40%`!).

### 4.5 Observability Metrics & Read-Only Ops Endpoint (4 项可观测指标)

Implemented with zero new dependencies using `atomic.Int64` counters on `openAISessionContinuityCoordinator` (exposed as `OpenAISessionContinuityMetricsSnapshot` without altering `OpenAIAccountSchedulerMetricsSnapshot` for zero-value compatibility) plus a dedicated read-only admin endpoint. Per-logical-request state (`OpenAIRequestContinuityState`, attached via `WithOpenAIRequestContinuityState(ctx)`) ensures multi-attempt failovers capture the pre-request sticky origin once and record logical selection metrics exactly once per logical turn.

- **Endpoint**: `GET /api/v1/admin/ops/openai-scheduler/continuity`
  - Default response: JSON snapshot (`Content-Type: application/json`)
  - Optional query `?format=prometheus`: standard Prometheus text exposition (`text/plain; version=0.0.4; charset=utf-8`), zero external library required!

| JSON Field | Prometheus Metric | Formula / Definition | Hook Site |
| --- | --- | --- | --- |
| `session_midway_switch_rate` (`midway_switch_total`, `existing_sticky_attempts`, `failover_switch_total`) | `sub2api_openai_session_continuity_session_midway_switch_rate` (`_midway_switch_total`, `_existing_sticky_attempts_total`, `_failover_switch_total`) | `midway_switch_total / existing_sticky_attempts` (clamped `<= 1.0`, monotonic atomic read order) | Logical turn completion (`RecordOpenAISessionContinuityCompletion`) & direct `Select` when `prevStickyID > 0 && selectedID != prevStickyID`, plus `RecordOpenAIPlatformAccountSwitch(PlatformOpenAI)` |
| `cache_cold_start_tokens_on_switch` (`switch_observed_responses`) | `sub2api_openai_session_continuity_cache_cold_start_tokens_on_switch_total` (`_switch_observed_responses_total`) | Cumulative `max(0, usage.InputTokens - usage.CacheReadInputTokens)` ONLY on genuine mid-conversation switches (`initialStickyAccountID > 0 && finalAccountID != initialStickyAccountID`) | Text handlers (`Responses`, `Messages`, `ChatCompletions`, `ResponsesWebSocket` `AfterTurn`) via `RecordOpenAISessionContinuityCompletion` |
| `encrypted_content_strip_rate` (`encrypted_strip_events_total`, `encrypted_strip_items_total`, `proactive_encrypted_strip_events_total`, `proactive_encrypted_strip_items_total`, `reactive_encrypted_strip_events_total`, `reactive_encrypted_strip_items_total`) | `sub2api_openai_session_continuity_encrypted_content_strip_rate` (`_encrypted_strip_{events,items}_total`, `_proactive_encrypted_strip_{events,items}_total`, `_reactive_encrypted_strip_{events,items}_total`) | `encrypted_strip_events_total / total_openai_selections`, where `encrypted_strip_* = proactive_* + reactive_*` (only incremented when `itemsStripped > 0` on OpenAI accounts) | Proactive: `stripForeignOpenAIEncryptedContentRaw` / `FromReplayItems` / `ForWSTurn` (HTTP standard & passthrough, WS ingress/bridge/passthrough, `/v1/messages` `ForwardAsAnthropic`, Cursor `isResponsesShape`) + `deriveOpenAIForwardAttemptBody` cross-mode pre-strip; Reactive: `stripSessionInvalidEncryptedContentLogged` & `openai_gateway_forward.go` post-400 strip |
| `drain_select_light_total`, `drain_select_sticky_total`, `drain_select_heavy_fallback_total`, `drain_completed_tokens` | `sub2api_openai_session_continuity_drain_select_total{kind="light\|sticky\|heavy_fallback"}`, `sub2api_openai_session_continuity_drain_completed_tokens_total` | Draining account selection breakdown + cumulative `input + output` tokens completed on draining accounts | Account selection & `RecordOpenAISessionContinuityCompletion` when `SelectedAccountDraining == true` |
| `total_openai_selections`, `heavy_requests_total`, `light_requests_total`, `tracked_heavy_accounts`, `active_heavy_sessions` | `sub2api_openai_session_continuity_selections_total`, `sub2api_openai_session_continuity_workload_requests_total{class="heavy\|light"}`, `_tracked_heavy_accounts`, `_active_heavy_sessions` | OpenAI text selection volume (`total == heavy + light`) and active heavy slot occupancy | `openAISessionContinuityCoordinator` |

---

## 5. Configuration & Recommended Defaults (配置项与建议默认值)

All keys live under `gateway.openai_session_continuity` in `backend/internal/config/config.go` (registered in `setEnvReachableDefaults()` for `TestConfigKeysAreEnvReachable`):

| Config Key (`config.yaml`) | Env Var | Default | Recommended (Plus Pool) | Description |
| --- | --- | --- | --- | --- |
| `enabled` | `GATEWAY_OPENAI_SESSION_CONTINUITY_ENABLED` | `false` | `true` | Master opt-in switch (upstream behavior unchanged when `false`) |
| `soft_drain_5h_threshold` | `GATEWAY_OPENAI_SESSION_CONTINUITY_SOFT_DRAIN_5H_THRESHOLD` | `0.40` | `0.40` (with hard stop `0.65`) | 5h utilization `[0, 1]` where account enters Draining for new heavy sessions |
| `max_active_heavy_sessions` | `GATEWAY_OPENAI_SESSION_CONTINUITY_MAX_ACTIVE_HEAVY_SESSIONS` | `1` | `1` (Plus) / `3` (Pro) | Soft cap of concurrent distinct active heavy sessions per account (`<=0` disables) |
| `heavy_session_ttl_seconds` | `GATEWAY_OPENAI_SESSION_CONTINUITY_HEAVY_SESSION_TTL_SECONDS` | `900` | `900` (15m) | Sliding TTL for an active heavy session slot on an account |
| `heavy_input_bytes_threshold` | `GATEWAY_OPENAI_SESSION_CONTINUITY_HEAVY_INPUT_BYTES_THRESHOLD` | `24576` | `24576` (24 KB) | Request body size threshold classifying a request as Heavy |
| `heavy_tools_threshold` | `GATEWAY_OPENAI_SESSION_CONTINUITY_HEAVY_TOOLS_THRESHOLD` | `4` | `4` | Number of `tools` entries classifying a request as Heavy |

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

### 6.2 Two-Tier Storage: Bounded L1 + Optional Redis Sub-Interface

- **Zero `GatewayCache` Breakage**: Multi-replica Redis sharing is declared via an optional sub-interface in `openai_ws_state_store.go` (`OpenAIEncryptedContentOwnerCache`: `BindEncryptedContentOwners`, `GetEncryptedContentOwners`) implemented by `*repository.gatewayCache` with a compile-time assertion. All 17 existing `GatewayCache` test mocks remain untouched and `depguard` boundaries are preserved.
- **Redis Layout (`gateway_cache.go`)**:
  - Key: `openai:enc_owner:<sha256_hex>`, deduplicated up to a **512-digest tail guardrail** (keeping the newest 512 digests in original order on extreme sessions) and executed in **64-digest chunks**.
  - Write: L1 updates synchronously; Redis `rdb.Pipeline()` chunked `SET EX` runs via a bounded non-blocking async semaphore (32 slots, dropping gracefully to L1-only under saturation) using a detached `context.Background()` unconditionally capped at a 2s timeout so streaming turns never stall and client disconnects do not drop bindings.
  - Read: chunked `rdb.MGet` unconditionally capped at a 500ms timeout; skips `redis.Nil` / non-positive integers and fails open on error.
- **Bounded L1 (`defaultOpenAIWSStateStore`)**:
  - `encryptedContentOwners map[string]openAIEncryptedContentOwnerBinding` capped at `openAIWSStateStoreMaxEntriesPerMap` (`65536`) with incremental expiry sweep in `maybeCleanup()`.
  - Default TTL: `max(s.openAIWSSessionStickyTTL(), 2h)`.
  - Read path queries L1 first, fetches only L1-missing/expired digests from Redis in one `MGET`, and backfills L1 so subsequent turns incur zero network overhead.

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

Pre-Send Request (Lookup owners -> Strip foreign -> Record proactive metric)
  ├─ 1. HTTP /v1/responses & /compact: Standard path + Passthrough path
  ├─ 2. /v1/messages ForwardAsAnthropic (translated Responses input)
  ├─ 3. WS ingress: http_bridge (payload + replay + failover replay), Native WS (payload + replay), WSv2 passthrough (first + follow-up frames)
  ├─ 4. /v1/chat/completions Cursor isResponsesShape -> Responses upstream
  └─ 5. Cross-mode passthrough -> non-passthrough failover (deriveOpenAIForwardAttemptBody -> proactive metric)
```

### 6.4 Milestone 3 Preview: Proactive Context Handoff Checkpoint & Distributed Heavy Slots

1. **Handoff Checkpoint Summary (Opt-in Experimental)**: When an active heavy session approaches a handoff warning watermark (e.g. `hard_stop - 5%`) and carries server-encrypted `compaction` items, optionally synthesize a concise plaintext developer handoff note using Account A while Account A can still decrypt its own context, then seamlessly attach that summary on Account B.
2. **Multi-Replica Heavy Session Sync**: Implement `GatewayActiveHeavySessionStore` over Redis ZSET for cross-pod active heavy session visibility.

---

## 7. Verification Plan (测试与验收计划)

1. **Unit Tests (`openai_session_continuity_test.go`)**:
   - Feature disabled (`enabled=false`): 100% identical selection order and zero-value `OpenAIAccountSchedulerMetricsSnapshot` (existing tests pass untouched).
   - Workload classifier: Heavy vs Light classification across body size, `tools` count, `previous_response_id`, `reasoning`/`compaction` items, and `/responses/compact`.
   - Soft-drain tiering:
     - Existing sticky session stays on Draining account (`50%`) up to hard stop (`65%`);
     - New Heavy session skips Draining (`50%`) and picks Fresh (`10%`);
     - New Light session prefers Draining (`50%`) over Fresh (`10%`) to harvest fragment quota;
     - All accounts Draining -> new Heavy overflows to lowest-5h Draining account (zero 503);
     - Priority boundary respected: Draining OAuth (`priority=50`) still beats emergency API Key (`priority=100`).
   - Active heavy session slot tracker: enforces `max_active_heavy_sessions=1`, excludes self `sessionHash`, respects TTL expiry & hard map caps under concurrent goroutines.
   - Both Advanced (`defaultOpenAIAccountScheduler`) and Legacy (`selectAccountWithLoadAwareness`) paths tested.
   - All 4 metrics + JSON & `?format=prometheus` admin ops endpoint verified.
2. **Milestone 2 Unit Tests (`gateway_cache_encrypted_owner_test.go`, `openai_ws_state_store_test.go`, `openai_encrypted_content_lineage_test.go`, `openai_session_continuity_test.go`, `openai_gateway_reasoning_failover_test.go`, `ops_openai_continuity_handler_test.go`)**:
   - L1 + Redis sub-interface (`OpenAIEncryptedContentOwnerCache`) batch dedup, 64-item batch cap, cross-replica L1 backfill, TTL expiry, capacity eviction, and Redis error/timeout fail-open.
   - Issuance extraction across SSE `response.output_item.done`, `response.completed` / `response.done`, non-streaming JSON, `/responses/compact` (`compaction` items), direct items, ignoring echoed `input`, and single-stream deduplication.
   - End-to-end cross-account pre-strip: Account A issues `reasoning` + `compaction` -> switching to Account B strips proactively (zero upstream 400) while preserving non-encrypted messages; returning to Account A retains ciphertexts untouched (no mutation, no blacklist); unknown ciphertexts (`ownerID == 0`) pass through fail-open; shadow account and parent account share canonical owner ID; Passthrough, WS `http_bridge`/replay items, and Cursor `isResponsesShape` paths covered.
   - Continuity metric split: `proactive` vs `reactive` counters sum strictly to `encrypted_strip_events_total` / `encrypted_strip_items_total` across JSON and `?format=prometheus`.
3. **A/B Evaluation**:
   - Run 24–48h with `enabled=false` (metrics still passively observe `midway_switch_rate` & `encrypted_strip_rate`!) vs 24–48h with `enabled=true`, and compare aggregated anonymized metrics only.
