# Sub2API Native Rust TLS Gateway & Codex v3 Disguise Edition

[English Overview](#overview) · [架构与核心特性](#architecture--v3-tier-1-features) · [一键部署](#quick-start-docker-compose) · [防封运营规范](#security--anti-ban-operations) · [同步上游更新](#rebasing-with-upstream-wei-shawsub2api)

---

## Overview / 项目说明与 LGPL-3.0 声明

This branch (`feat/rust-tls-gateway`) is a clean, open-source fork built directly on top of upstream **[`Wei-Shaw/sub2api@v0.2.30`](https://github.com/Wei-Shaw/sub2api/tree/v0.2.30)** (commit `bbdd6de`), licensed under the **GNU Lesser General Public License v3.0 (LGPL-3.0)**.

- **Full LGPL-3.0 Compliance & Attribution**: Upstream [`LICENSE`](./LICENSE) (LGPL-3.0) and upstream [`README.md`](./README.md) are preserved verbatim. All Go backend modifications and the standalone Rust TLS sidecar (`codex-tls-bridge/`) are provided in full source form for audit, universal `amd64`/`arm64` builds, and clean future upstream rebases.
- **Zero-Schema-Change Overlay**: No database migrations or schema modifications are introduced; existing `sub2api` databases and account records remain 100% compatible with upstream `v0.2.30`.

本分支基于上游开源项目 **[`Wei-Shaw/sub2api@v0.2.30`](https://github.com/Wei-Shaw/sub2api/tree/v0.2.30)**（Commit `bbdd6de`，遵循 **LGPL-3.0** 协议），以零数据库改动、零破坏性的方式集成 **原生 Rust TLS 桥接侧车（`codex-tls-bridge` v4）** 与 **Codex v3/v4 Tier-1 全链路深度伪装补丁**，使所有 OpenAI / ChatGPT OAuth 出站流量在 TLS/HTTP2 指纹、精确 Header 线序、请求/响应 zstd 压缩协商、Cookie 隔离、会话 UUIDv7、Persona 与时区一致性上与官方 `codex_cli_rs` 高度对齐。

---

## Architecture & v3 Tier-1 Features / 架构与核心特性

```text
Downstream Client / CLI
        │
        ▼
┌─────────────────────────────────────────────────────────────┐
│  sub2api (Wei-Shaw/sub2api@v0.2.30 + Codex Tier-1 Patch)    │
│  · True RFC 9562 UUIDv7 in session / full fingerprint modes │
│  · 10-Persona deterministic OS / arch / terminal pool       │
│  · Per-path X-Bridge-Header-Order hints + zstd req default  │
│  · Privacy/accounts/subscriptions full Codex header parity  │
│  · Unified cold-start OAuth pool tag + /compact projection  │
│  · GATEWAY_OPENAI_WS_FORCE_HTTP=true + WS http_bridge guard │
│  · Proxy IANA timezone auto-alignment & local time rewrite  │
│  · Bound-proxy full-path Fail-Closed guard (never direct)   │
└──────────────────────────┬──────────────────────────────────┘
                           │ Internal Docker HTTP (X-Bridge-Auth + Account-Id + Header-Order)
                           ▼
┌─────────────────────────────────────────────────────────────┐
│  codex-tls-bridge v4 (Rust: reqwest 0.12 + rustls 0.23)     │
│  · Genuine aws-lc-rs TLS + HTTP/2 (steady RAM ~20-35 MiB)   │
│  · Verified JA4: t13d1011h2_61a7ad8aa9b6_0d308c48d2a3       │
│  · Exact wire Header ordering via X-Bridge-Header-Order     │
│  · Native accept-encoding: zstd,gzip + content-encoding:zstd│
│  · Per-account isolated Cloudflare Cookie Jar in memory     │
│  · Default pool cap 1024 across all 5 OAuth surfaces        │
│  · Enforced socks5:// -> socks5h:// remote proxy DNS        │
└──────────────────────────┬──────────────────────────────────┘
                           │ Isolated TCP/TLS/H2 + Cookie Jar per account (via proxy)
                           ▼
            chatgpt.com / auth.openai.com
```

### Core Tier-1 Capabilities / 核心能力清单

1. **Genuine Rust TLS + HTTP/2 Fingerprint & Bridge v4 Wire Header Ordering (`codex-tls-bridge/`)**
   - Built on `reqwest 0.12 + rustls 0.23 + aws-lc-rs` (matching official `codex_cli_rs`, not Go `uTLS` emulation), with compile-time default `DEFAULT_MAX_CACHED_CLIENTS=1024` aligned with `docker-compose.rust-gateway.yml` and `codex-tls-bridge/.env.example`.
   - Verified live JA4: `t13d1011h2_61a7ad8aa9b6_0d308c48d2a3`.
   - **Exact `X-Bridge-Header-Order` Wire Ordering**: Go attaches per-endpoint canonical Codex header-order hints (`X-Bridge-Header-Order`, capped at 64 entries) and Rust Bridge v4 reconstructs the outbound `HeaderMap` strictly in that wire sequence (validated end-to-end against raw loopback TCP headers) while rejecting any smuggled forbidden headers (`host`, `cookie` when managed, `x-bridge-*`, `accept-encoding`, hop-by-hop, or `Transfer-Encoding` + `Content-Length`) and appending unlisted allowed headers in deterministic ASCII order.
2. **Native `accept-encoding: zstd,gzip` & Default `zstd` Request Compression**
   - Enables exclusively `gzip` + `zstd` (no `brotli` / `deflate`), emitting `accept-encoding: zstd,gzip` on the HTTP/2 wire (`/health` reports `"accept_encoding":"gzip, zstd"`) with transparent streaming decompression including zero-buffer SSE.
   - `GATEWAY_OPENAI_CODEX_REQUEST_COMPRESSION_DEFAULT=true` (enabled by default in `docker-compose.rust-gateway.yml`) enables `content-encoding: zstd` request-body compression on OpenAI OAuth `/backend-api/codex/responses` (overridable per account via `extra["codex_request_compression"]`; `/compact` and API-key accounts are always excluded), and Bridge v4 passes `content-encoding: zstd` through verbatim.
3. **Per-Account Isolated Cloudflare Cookie Jar**
   - Every identified account receives its own isolated in-memory Cookie Jar (`__cf_bm`, `_cfuvid`, `cf_clearance`, `__oailb`) with zero cross-account leakage; anonymous (`anon`) calls disable cookies (`/health` reports `"cookie_jar":"per-account"`).
4. **True 1-Account-1-Pool Isolation, Privacy Codex Header Parity & Cold-Start Pool Unification Across All 5 OAuth Surfaces**
   - Routes all 5 surfaces through `codex-tls-bridge` with `X-Bridge-Account-Id: sub2api-<id>`:
     1. Inference & compact (`/backend-api/codex`)
     2. Quota, usage & referrals (`/backend-api/wham`, `/backend-api/referrals`)
     3. Accounts & subscriptions (`/backend-api/accounts`, `/backend-api/subscriptions`)
     4. Privacy & settings (`/backend-api/settings`)
     5. OAuth token refresh, whoami & agent registration (`/oauth/token`, `/api/accounts/v1/user-auth-credential/whoami`, `/api/accounts/v1/agent`)
   - **Privacy Codex Header Alignment**: When the Rust bridge is active (unless `GATEWAY_OPENAI_PRIVACY_KEEP_FIREFOX=true`), `/backend-api/settings/account_user_setting`, `/backend-api/accounts/check`, and `/backend-api/subscriptions` emit coherent Codex CLI headers (`User-Agent`, `Originator`, `ChatGPT-Account-ID`, `Accept: application/json`), strip browser-only `Origin`/`Referer`/`sec-fetch-*` headers, and recompute `X-Bridge-Header-Order`.
   - **Cold-Start OAuth Pool Unification**: `ExchangeCode` and `RefreshTokenWithClientID` propagate a deterministic non-secret pool tag (`oauth-code-<16hex>` / `oauth-rt-<16hex>`, preserving existing `sub2api-<id>` on re-auth) plus Codex identity context from `/oauth/token` straight into `enrichTokenInfo` (`accounts/check`, `subscriptions`, `settings`), preventing cold-start pool/CookieJar splits onto `auth:<hash>`.
   - Keys connection pools by `(account_tag, normalized_proxy_url)` so sibling accounts sharing a residential proxy IP never coalesce onto a shared TCP/TLS/H2 socket.
5. **True RFC 9562 UUIDv7 in `session` & `full` Modes**
   - Preserves 48-bit Unix millisecond timestamps and RFC 9562 v7 version/variant bits when deriving scoped `session-id`, `thread-id`, `prompt_cache_key`, `window_id`, and `x-client-request-id`.
6. **`/compact` Outbound Header Projection & Rust `serde` `turn_metadata`**
   - Projects `/backend-api/codex/responses/compact` headers to official CLI parity and serializes `turn_metadata` / `workspaces` in strict Rust struct field order without HTML escaping.
7. **Fail-Closed `GATEWAY_OPENAI_WS_FORCE_HTTP=true` Dial Guard + WS `http_bridge`**
   - Hard-blocks outbound Go `coder/websocket` dials at the dialer layer so no misconfigured account or fallback path can leak a raw Go TLS handshake to `chatgpt.com`.
   - Paired by default in `docker-compose.rust-gateway.yml` with `GATEWAY_OPENAI_WS_MODE_ROUTER_V2_ENABLED=true` and `GATEWAY_OPENAI_WS_INGRESS_MODE_DEFAULT=http_bridge` so inbound Codex CLI WebSocket `/v1/responses` clients bridge cleanly onto HTTP/2 via `codex-tls-bridge` (avoiding WS `1013` close traps), including graceful fallback to `http_bridge` for accounts configured with `ctx_pool`/`passthrough`.
8. **10-Persona Deterministic OS / Arch / Terminal Pool**
   - Deterministically binds each account (via SHA-256) to one of 10 realistic Linux/macOS terminal personas (aligned with Rust `std::env::consts::ARCH`: Linux uses `x86_64` / `aarch64`, macOS keeps `arm64`) and reuses it consistently across both inference (`chatgpt.com`) and auth (`auth.openai.com`) surfaces.
9. **Production Hardening & P0/P1 Guards**
   - Bound-proxy full-path **Fail-Closed** protection (refuses requests rather than falling back to direct VPS IP if a bound proxy is disabled/missing/expired).
   - Automatic proxy **IANA timezone alignment** & instant-preserving `<environment_context>` / `user_location` local time rewriting.
   - **Multi-replica Redis `x-codex-turn-state` provenance & native WS/WSv2 echo guard**: Optional `OpenAICodexTurnStateOriginCache` sub-interface persists hashed session-to-account provenance in Redis (`openai:turn_state_origin:<sha256>`, bounded async writes + `500ms` Fail-Open reads with zero hot-path overhead on L1 hit) and guards foreign `x-codex-turn-state` echoes uniformly across HTTP, WS `http_bridge`, and native WS / WSv2 / passthrough handshakes.
   - **Cloudflare 403 edge-challenge exemption** (avoids false account strikes/cooldowns on CF interstitials while permitting failover).
   - **24h refresh throttling** on non-essential supplementary OAuth refresh queries, constant-time `X-Bridge-Auth` verification, strict HTTPS:443 host allowlist SSRF guard, credential redaction in logs, and `socks5://` -> `socks5h://` remote DNS enforcement.
10. **Opt-In Session-Continuity-First OpenAI Scheduler (Milestones 1, 2 & 3)**
   - **Milestone 1 (Continuity Scheduler)**: Minimizes mid-session account switches for multi-turn coding/agentic sessions via zero-copy `gjson` workload classification, dual-window 5h & 7d soft-drain (`GATEWAY_OPENAI_SESSION_CONTINUITY_SOFT_DRAIN_5H_THRESHOLD`, `GATEWAY_OPENAI_SESSION_CONTINUITY_SOFT_DRAIN_7D_THRESHOLD`), and bounded active heavy session slots (`GATEWAY_OPENAI_SESSION_CONTINUITY_MAX_ACTIVE_HEAVY_SESSIONS`).
   - **Milestone 2 & 3A (Zero-400 Pre-Strip + Distributed Heavy Slots)**: Tracks `encrypted_content` issuance ownership across bounded L1 + Redis (`24h` TTL) to proactively strip foreign ciphertexts before upstream send (zero 1-RTT `400 invalid_encrypted_content`), and shares active heavy session slots across replicas via Redis ZSET (`GatewayActiveHeavySessionStore`, with zero Redis ZSET writes when `ENABLED=false`).
   - **Milestone 3B (Opt-In Proactive Handoff Checkpoint)**: Disabled by default (`GATEWAY_OPENAI_SESSION_CONTINUITY_HANDOFF_CHECKPOINT_ENABLED=false`). When enabled alongside session continuity, accounts entering the 5h `[handoff_warn_5h_threshold, 0.95)` or 7d `[warn_7d, 0.95)` band silently distill their own `compaction` items (guarded by a Redis NX distributed singleflight lock) into a concise plain-text checkpoint (`handoff_summary_max_tokens=800`, `handoff_cache_ttl_seconds=86400`) over the credential account's bound proxy (fail-closed, including Spark shadow parent alignment), `codex-tls-bridge` identity, full official Codex session headers, and official Codex base `instructions`, then seamlessly inject that neutral developer checkpoint in-place if the session later switches to another account.
   - Master switch is disabled by default (`GATEWAY_OPENAI_SESSION_CONTINUITY_ENABLED=false`) for 100% upstream `v0.2.30` parity, with passive A/B baseline metrics exposed at `GET /api/v1/admin/ops/openai-scheduler/continuity` (JSON & `?format=prometheus`). See [`docs/rfc-session-continuity-scheduler.md`](./docs/rfc-session-continuity-scheduler.md).

---

## Quick Start (Docker Compose) / 一键部署

Both `linux/amd64` and `linux/arm64` are supported natively from source via [`docker-compose.rust-gateway.yml`](./docker-compose.rust-gateway.yml) overlaid on upstream [`deploy/docker-compose.yml`](./deploy/docker-compose.yml).

### 1. Prepare Environment Variables / 准备环境变量

```bash
cp deploy/.env.example deploy/.env

# Set POSTGRES_PASSWORD in deploy/.env, then append a strong 64-char hex bridge secret:
echo "BRIDGE_AUTH_TOKEN=$(openssl rand -hex 32)" >> deploy/.env
chmod 600 deploy/.env
```

> Tip: `docker-compose.rust-gateway.yml` automatically wires `BRIDGE_AUTH_TOKEN` into both `codex-tls-bridge` and `sub2api` (`GATEWAY_OPENAI_RUST_TLS_BRIDGE_AUTH`), so both services always stay in sync. It sets `GATEWAY_OPENAI_WS_FORCE_HTTP: ${RUST_GATEWAY_WS_FORCE_HTTP:-true}` (instead of inheriting upstream `deploy/.env.example`'s `GATEWAY_OPENAI_WS_FORCE_HTTP=false`) together with `GATEWAY_OPENAI_WS_MODE_ROUTER_V2_ENABLED=true` and `GATEWAY_OPENAI_WS_INGRESS_MODE_DEFAULT=http_bridge` so outbound Go WebSocket dials remain hard-blocked while inbound WebSocket clients seamlessly bridge onto HTTP/2 via `codex-tls-bridge` (`BRIDGE_MAX_CACHED_CLIENTS=1024` default pool cap). Only set `RUST_GATEWAY_WS_FORCE_HTTP=false` if you explicitly intend to disable the fail-closed WS guard.

### 2. Build & Launch in One Command / 一键构建并启动

Run from the repository root:

```bash
DOCKER_BUILDKIT=1 docker compose \
  -f deploy/docker-compose.yml \
  -f docker-compose.rust-gateway.yml \
  up -d --build
```

> Low-RAM VPS tip (2C2G): `CARGO_BUILD_JOBS=1` is already the default in `docker-compose.rust-gateway.yml` to keep Rust compilation safe within 2 GB RAM (~4–6 min first build; steady-state runtime memory is `~20–35 MiB` under `mem_limit: 192m`).

### 3. Verify Deployment / 验收核查

```bash
# 1. Verify v4 bridge health & capabilities (default max_pools=1024)
curl -fsS http://127.0.0.1:65218/health && echo
# Expected:
# {"status":"ok","engine":"reqwest-rustls-aws-lc-rs","accept_encoding":"gzip, zstd","cookie_jar":"per-account","isolated_pools":0,"max_pools":1024}

# 2. Verify unauthenticated requests are rejected (expected: 401)
curl -s -o /dev/null -w "%{http_code}\n" http://127.0.0.1:65218/

# 3. Verify SSRF allowlist rejects non-whitelisted hosts (expected: 403)
TOKEN=$(grep '^BRIDGE_AUTH_TOKEN=' deploy/.env | cut -d= -f2-)
curl -s -o /dev/null -w "%{http_code}\n" \
  -H "X-Bridge-Auth: ${TOKEN}" \
  -H "X-Bridge-Target-URL: https://example.com/" \
  http://127.0.0.1:65218/
```

### Standalone Sidecar Mode / 独立侧车模式

If you already operate an external `sub2api` Compose stack and want to run only `codex-tls-bridge` separately:

```bash
# Find the exact Compose network name used by your existing sub2api stack:
docker network ls | grep sub2api-network

cd codex-tls-bridge
cp .env.example .env
# Edit BRIDGE_AUTH_TOKEN and SUB2API_DOCKER_NETWORK (from the output above) in .env
DOCKER_BUILDKIT=1 docker compose up -d --build
```

Then set the matching `GATEWAY_OPENAI_RUST_TLS_BRIDGE_*` (including `/backend-api/codex,/backend-api/wham,/backend-api/accounts,/backend-api/subscriptions,/backend-api/settings,/backend-api/referrals,/oauth/token,/api/accounts/v1/user-auth-credential/whoami,/api/accounts/v1/agent`) plus `GATEWAY_OPENAI_WS_FORCE_HTTP=true`, `GATEWAY_OPENAI_WS_MODE_ROUTER_V2_ENABLED=true`, and `GATEWAY_OPENAI_WS_INGRESS_MODE_DEFAULT=http_bridge` variables on your `sub2api` container.

---

## Security & Anti-Ban Operations / 安全与防封运营规范

1. **Keep Outbound WS Hard-Blocked with Inbound `http_bridge`** (`GATEWAY_OPENAI_WS_FORCE_HTTP=true`, `GATEWAY_OPENAI_WS_MODE_ROUTER_V2_ENABLED=true`, `GATEWAY_OPENAI_WS_INGRESS_MODE_DEFAULT=http_bridge`): every upstream request uses HTTP/2 via `codex-tls-bridge`, while Codex CLI WebSocket clients are bridged cleanly without triggering `1013` close loops (avoid setting all accounts to `ws_mode=off` if downstream WS clients are expected).
2. **Enable Session Fingerprint Convergence (`codex_fingerprint_mode=session`)** per OpenAI OAuth account for stable RFC 9562 UUIDv7 session/thread/prompt-cache alignment.
3. **Probe Every Proxy Once in Admin UI** so its exit IANA timezone is cached in Redis and automatically applied to `<environment_context>` and `user_location` (fallback: `America/New_York`).
4. **Enforce Conservative Pool Hygiene**:
   - Per-account concurrency lock: **`2`**
   - Soft quota pause thresholds: **5h window `65%`**, **7d window `85%`**
   - Clean static residential proxies with **`≤ 3` accounts per exit IP**
5. **Never Expose `codex-tls-bridge` Publicly**: Keep `BRIDGE_BIND_HOST=127.0.0.1` and rely on Docker internal DNS (`http://codex-tls-bridge:8090`). The container runs read-only, non-root (`uid 10001`), with `cap_drop: [ALL]` and `no-new-privileges:true`.

---

## Rebasing with Upstream `Wei-Shaw/sub2api` / 同步上游更新

Because `codex-tls-bridge/`, `docker-compose.rust-gateway.yml`, and `README.rust-gateway.md` live in isolated paths and upstream `LICENSE` / `README.md` / `deploy/docker-compose.yml` are untouched, syncing with new upstream releases stays clean:

```bash
# 1. Add upstream remote once (if not already configured)
git remote add upstream https://github.com/Wei-Shaw/sub2api.git
git fetch upstream --tags

# 2. Rebase (or merge) onto a newer upstream release tag, e.g. v0.2.31
git checkout feat/rust-tls-gateway
git rebase upstream/v0.2.31

# 3. Run backend unit tests covering Rust bridge, identity, timezone, and guards
cd backend
go test ./internal/pkg/httpclient/... ./internal/pkg/openai/... ./internal/repository/... ./internal/service/...
```

---

## License / 开源许可

- Upstream `sub2api` and all modifications under `backend/` are licensed under **GNU LGPL-3.0** — see [`LICENSE`](./LICENSE).
- Original project & copyright belong to **[`Wei-Shaw/sub2api`](https://github.com/Wei-Shaw/sub2api)** and its contributors.
