# Sub2API Account Checker Plugin — Shared Architecture & API Contract

## 1. Deployment & Auth Model
- Service runs as companion Docker container `sub2api-checker` joined to external Docker network `sub2api-network`.
- Internal Sub2API base URL: `http://sub2api:8080` (configurable via `SUB2API_BASE_URL`).
- Exposed ONLY on VPS loopback `127.0.0.1:65214 -> 8090`.
- Caddy on `sub2api.example.com` proxies `/ext/account-checker/*` (`handle_path /ext/account-checker/*`) to `127.0.0.1:65214`.
- Frontend uses relative base (`base: './'`) and computes API URLs relative to current pathname so both `https://sub2api.example.com/ext/account-checker/` and `http://127.0.0.1:65214/` work seamlessly.
- Auth:
  - Embedded in Sub2API `custom_menu_items` iframe: Sub2API passes `?token=<admin_jwt>&user_id=...&theme=light|dark&lang=zh&ui_mode=embedded`.
  - Frontend extracts `token` into `sessionStorage`, strips `?token=` from URL via `history.replaceState`, and sends `Authorization: Bearer <token>` on every API request.
  - Standalone mode: Frontend can log in via `POST ./api/auth/login` (proxies Sub2API `/api/v1/auth/login` with email/password OR validates an Admin API Key).
  - Backend verifies `Authorization: Bearer <jwt>` against `GET {SUB2API_BASE_URL}/api/v1/auth/me` (requires HTTP 200, `data.role == "admin"`, `data.status == "active"`, cached 60s). Also accepts `X-API-Key` matching configured `SUB2API_ADMIN_API_KEY` (validated via Sub2API `/api/v1/admin/settings/admin-api-key` or direct constant-time match with env `SUB2API_ADMIN_API_KEY` when set).
  - Background scheduler calls Sub2API Admin API using `x-api-key: {SUB2API_ADMIN_API_KEY}` (also editable/stored securely in DB if configured at runtime).

## 2. Sub2API v0.2.26 Verified Upstream Endpoints
- `GET /api/v1/admin/accounts?page=1&page_size=200` -> list accounts with concurrency (`id, name, notes, platform, type, status, schedulable, priority, concurrency, rate_multiplier, extra, credentials, group_ids, groups, last_used_at, rate_limited_at, rate_limit_reset_at, temp_unschedulable_until, temp_unschedulable_reason, error_message, current_concurrency, active_sessions, expires_at`).
- `GET /api/v1/admin/accounts/:id` -> single account detail.
- `GET /api/v1/admin/accounts/data?ids=<id>&include_proxies=true` -> returns `{ accounts: [{ name, notes, platform, type, credentials, extra, proxy_key, ... }], proxies: [{ proxy_key, name, protocol, host, port, username, password, status }] }`.
- `POST /api/v1/admin/accounts/:id/refresh` -> refreshes OAuth token.
- `POST /api/v1/admin/accounts/:id/test` -> native SSE connection test.
- `POST /api/v1/admin/accounts/:id/schedulable` -> body `{"schedulable": true|false}`.
- `PUT /api/v1/admin/accounts/:id` -> updates `name, notes, group_ids, proxy_id, status, concurrency, priority, rate_multiplier, extra`, etc. (MUST preserve existing mutable fields including `credentials`, `extra`, `notes` when updating `notes`/`group_ids`/`proxy_id`; does NOT accept `schedulable`).
- `GET /api/v1/admin/proxies?page=1&page_size=200` -> paginated proxy list (`id, name, protocol, host, port, status, account_count?`; plugin strips `username`/`password` strictly).
- `POST /api/v1/admin/accounts/usage/batch` -> body `{"account_ids": [...], "force": false}`.
- `POST /api/v1/admin/accounts/today-stats/batch` -> body `{"account_ids": [...]}`.
- `GET /api/v1/admin/groups/all` -> all groups (`id, name, platform, status, rate_multiplier, ...`).
- `POST /api/v1/admin/groups` -> create group (e.g., degraded quarantine group).
- `GET /api/v1/admin/settings` / `PUT /api/v1/admin/settings` -> settings including `custom_menu_items`.
- `GET /api/v1/admin/ops/upstream-errors?status_codes=502&time_range=30d&page=1&page_size=200` -> production upstream HTTP 502 error events (used by Pro upgrade tracker, excluding local concurrency 502s, cached 60s).

## 3. Probe Status Enum Values
- Question run status:
  - `"normal"` — 正常
  - `"degraded"` — 判定是降智 (question role is `judge` and answer failed)
  - `"observe_degraded"` — 观察项降智 (question role is `observe` and answer failed)
  - `"upstream_503"` — 上游返回 503 异常 (HTTP 503, separated from generic error for consecutive-503 tracking)
  - `"rate_limited"` — 限流 (HTTP 429)
  - `"error"` — 非 503 错误 / 超时 / 401 / 403 / 500 / 502 / 网络异常
  - `"skipped"` — 跳过
- Probe run overall status (`overall_status`):
  - `"normal"` | `"degraded"` | `"upstream_503"` | `"rate_limited"` | `"error"`
  - Priority: any judge `"degraded"` -> `"degraded"`; else any judge `"upstream_503"` (or no judge `"normal"` and any executed question `"upstream_503"`) -> `"upstream_503"`; else all judge `"normal"` -> `"normal"`; else `"rate_limited"` -> `"error"`.
- Account health state (`health_state`):
  - `"unknown"` — 待检测
  - `"normal"` — 全部正常
  - `"degraded"` — 存在降智 (not yet quarantined, e.g. consecutive count < threshold or auto-quarantine off)
  - `"upstream_503"` — 上游 503 异常重试观察中 (consecutive 503 streak < threshold, or `upstream_503.enabled == false`)
  - `"minor_degraded"` — 微降智观察组 (`微降智`, triggered after consecutive 503 threshold; waits for forced candy retest and either escalates to `降智隔离`, stays in `微降智` with `minor_retest_status="passed_stay"`, or restores original groups)
  - `"quarantined"` — 降智隔离冷却中 (schedulable=false, in degraded group, waiting for 5-day cooldown)
  - `"recovering"` — 复测恢复中 (passed some recovery checks, e.g. 1/2 if recovery_pass_count > 1)
  - `"manual_hold"` — 持续降智·待人工处理 (when 5d retest failed and policy == `manual_hold`)
  - `"error"` — 最近检测非 503 报错/限流
- Minor retest status (`minor_retest_status`):
  - `null` — 不处于微降智状态
  - `"waiting"` — 已进入微降智，等待定时糖果复测 (`minor_retest_at`)
  - `"passed_stay"` — 糖果复测已通过，按策略 (`on_retest_pass="stay_in_minor"`) 停留在微降智并定期糖果复检

## 4. Plugin REST API Contract (Prefix: `/api`)

### 4.1 Auth & Health
- `GET /api/health` (public) -> `{ "status": "ok", "version": "1.0.0", "sub2api_connected": bool, "sub2api_version": str, "admin_key_configured": bool }`
- `POST /api/auth/login` (public) -> body `{ "email"?: str, "password"?: str, "api_key"?: str }` -> `{ "token": str, "auth_type": "jwt"|"api_key", "user": { "id"?: int, "email"?: str, "username"?: str, "role": "admin" } }`
- `GET /api/auth/me` (auth required) -> `{ "authenticated": true, "user": { ... } }`

### 4.2 Dashboard & Accounts
- `GET /api/dashboard`
  - Query params: `search?`, `group_id?`, `result?` (`all|normal|degraded|upstream_503|minor_degraded|quarantined|error|unknown|pro_eligible|quota_paused`), `platform?`, `schedulable?` (`all|true|false`), `refresh_usage?` (`bool`)
    - `result=upstream_503`: matches `health_state == "upstream_503"` OR (`health_state == "minor_degraded"` and `minor_retest_status == "waiting"`) OR `last_overall_status == "upstream_503"` OR `consecutive_503 > 0`.
    - `result=minor_degraded`: matches `health_state == "minor_degraded"`.
    - `result=error`: matches `health_state == "error"` (separate from `upstream_503`).
    - `result=pro_eligible`: matches `pro_upgrade.status == "eligible"` (OpenAI OAuth non-Pro accounts with consecutive clean days `>= required_days` in HKT and not in `quarantined`/`minor_degraded`/`degraded`/`manual_hold`).
    - `result=quota_paused`: matches `checker.quota_guard_paused == true` (accounts currently paused by 5h/7d quota soft-limit guard).
  - Response:
    ```json
    {
      "synced_at": "2026-12-02T11:30:00Z",
      "sub2api_connected": true,
      "scheduler": {
        "enabled": true,
        "running_probes": 1,
        "max_concurrency": 2,
        "covered_accounts": 12,
        "idle_accounts": 3,
        "available_concurrency": 5,
        "total_concurrency": 12,
        "unavailable_count": 2,
        "upstream_503_count": 1,
        "minor_degraded_count": 1,
        "quarantined_count": 1,
        "recovering_count": 0,
        "manual_count": 0,
        "quota_guard_paused_count": 1
      },
      "summary": {
        "total_accounts": 12,
        "covered_accounts": 12,
        "normal_count": 8,
        "degraded_count": 0,
        "upstream_503_count": 1,
        "minor_degraded_count": 1,
        "quarantined_count": 1,
        "recovering_count": 0,
        "manual_count": 0,
        "error_count": 1,
        "unknown_count": 0,
        "pro_eligible_count": 2,
        "pro_already_pro_count": 1,
        "quota_guard_paused_count": 1,
        "degraded_group_ids": [101],
        "minor_degraded_group_ids": [100]
      },
      "minor_degraded_group_ids": [100],
      "groups": [
        { "id": 2, "name": "chatgpt测试", "platform": "openai", "account_count": 1, "is_degraded_group": false, "is_minor_degraded_group": false },
        { "id": 100, "name": "微降智", "platform": "openai", "account_count": 1, "is_degraded_group": false, "is_minor_degraded_group": true }
      ],
      "platforms": ["openai", "anthropic", "gemini"],
      "questions": [
        { "id": "q_ciallo", "name": "Ciallo 暗号", "role": "judge", "enabled": true, "sort_order": 0 },
        { "id": "q_candy", "name": "糖果推理", "role": "judge", "enabled": true, "sort_order": 1 }
      ],
      "accounts": [
        {
          "id": 1,
          "name": "14 plus user@example.com",
          "email": "user@example.com",
          "platform": "openai",
          "type": "oauth",
          "plan_type": "plus",
          "subscription_expires_at": "2027-01-02T00:00:00Z",
          "status": "active",
          "schedulable": true,
          "concurrency": 2,
          "current_concurrency": 0,
          "priority": 50,
          "proxy_id": 10,
          "notes": "",
          "groups": [{ "id": 2, "name": "chatgpt测试" }],
          "original_group_ids": [],
          "last_used_at": "2026-12-02T11:00:00Z",
          "error_message": "",
          "rate_limited_at": null,
          "rate_limit_reset_at": null,
          "quota": {
            "five_hour_pct": 12.0,
            "five_hour_reset_at": "2026-12-02T15:00:00Z",
            "seven_day_pct": 5.0,
            "seven_day_reset_at": "2026-12-09T00:00:00Z",
            "today_requests": 14,
            "today_tokens": 120000,
            "today_cost": 1.25,
            "updated_at": "2026-12-02T11:29:00Z"
          },
          "pro_upgrade": {
            "enabled": true,
            "status": "tracking",
            "clean_days": 5,
            "clean_hours": 124.5,
            "required_days": 8,
            "remaining_days": 3,
            "day_calc_mode": "calendar_days",
            "timezone": "Asia/Hong_Kong",
            "is_custom_baseline": false,
            "baseline_at_hkt": "2026-11-27 15:00",
            "clean_since_hkt": "2026-11-27 15:00",
            "eligible_date_hkt": "2026-12-05",
            "eligible_at_hkt": "2026-12-05 00:00 HKT",
            "last_reset_reason": null,
            "last_reset_at_hkt": null,
            "has_503_warning": false,
            "count_503": 0
          },
          "checker": {
            "health_state": "normal",
            "mode": "auto",
            "strategy_id": "default",
            "strategy_name": "标准降智检测",
            "strategy_source": "channel",
            "custom_model": null,
            "notes_override": null,
            "pro_baseline_at": null,
            "original_proxy_id": null,
            "isolation_proxy_applied": false,
            "quota_guard_paused": false,
            "quota_guard_type": null,
            "quota_guard_reason": null,
            "quota_guard_paused_at": null,
            "quota_guard_resume_at": null,
            "quota_guard_triggered_percent": null,
            "is_probing": false,
            "consecutive_degraded": 0,
            "consecutive_503": 0,
            "minor_group_id": null,
            "minor_entered_at": null,
            "minor_retest_at": null,
            "minor_retest_status": null,
            "minor_reason": "",
            "last_overall_status": "normal",
            "recovery_pass_count": 0,
            "recovery_required": 1,
            "retest_fail_count": 0,
            "quarantine_started_at": null,
            "quarantine_until": null,
            "quarantine_reason": "",
            "last_checked_at": "2026-12-02T11:20:00Z",
            "next_check_at": "2026-12-02T11:45:12Z",
            "summary_passed": 2,
            "summary_total": 2,
            "state_timeline": [
              { "state": "normal", "started_at": "2026-12-01T11:20:00Z", "ended_at": null, "duration_seconds": 86400 }
            ],
            "sparklines": {
              "q_ciallo": [
                { "run_id": 10, "status": "normal", "http_status": 200, "latency_ms": 1240, "answer_preview": "Ciallo~(c・w<)★", "reason": "匹配正常暗号", "created_at": "..." }
              ],
              "q_candy": [ ... ]
            }
          }
        }
      ]
    }
    ```
- `POST /api/accounts/{account_id}/probe` -> Trigger immediate probe for one account -> `{ "ok": true, "run": { ... } }`
- `POST /api/accounts/probe-batch` -> body `{ "account_ids"?: int[], "all_enabled"?: bool }` -> queues batch probe -> `{ "queued": int }`
- `POST /api/accounts/{account_id}/connect-test` -> Calls Sub2API `POST /api/v1/admin/accounts/:id/test` -> `{ "ok": bool, "status": str, "output": str, "latency_ms": int, "error"?: str }`
- `POST /api/accounts/{account_id}/schedulable` -> body `{ "schedulable": bool }` -> proxies Sub2API & logs audit event. If `schedulable == true` on an account currently paused by `quota_guard`, automatically clears `quota_guard_*` state and snoozes re-trigger for the current window.
- `POST /api/accounts/{account_id}/quota-guard/release` -> body `{ "enable_schedulable"?: bool }` (default `true`) -> manually releases an account from 5h/7d quota soft-limit pause, sets `schedulable=true` if requested and account is not in `quarantined`/`minor_degraded`/`degraded`/`manual_hold`/`recovering`, clears `quota_guard_*` fields, and adds an in-memory snooze until the window's `resume_at` (or 30 minutes) so background polling never fights the admin -> `{ "ok": true, "account_id": int, "schedulable_enabled": bool, "snooze_until": str, "state": { ... } }`.
- `GET /api/proxies` (auth required) -> returns sanitized proxy list from Sub2API (`username`/`password` NEVER exposed) enriched with live `account_count` computed from current accounts -> `{ "items": [{ "id": int, "name": str, "protocol": str, "host": str, "port": int|null, "status": str, "account_count": int }], "total": int }`.
- `POST /api/accounts/{account_id}/refresh-usage` -> refreshes usage from Sub2API.
- `POST /api/accounts/{account_id}/quarantine` -> body `{ "reason"?: str, "cooldown_days"?: float }` -> manual quarantine (stop schedulable + move to degraded group + notes + 5d timer; safely preserves `original_group_ids` and cleans `minor_note_tag` when escalating from `minor_degraded`).
- `POST /api/accounts/{account_id}/minor-degrade` -> body `{ "reason"?: str, "retest_wait_min"?: int }` -> manually move account into `微降智` observation group (preserves `original_group_ids`, disables scheduling if configured, schedules candy retest).
- `POST /api/accounts/{account_id}/release` -> body `{ "restore_groups"?: bool, "enable_schedulable"?: bool }` -> manually release account from `quarantined`/`recovering`/`manual_hold` OR `minor_degraded` (`微降智`), restoring original groups, cleaning plugin notes (`note_tag` & `minor_note_tag`), and re-enabling scheduling.
- `GET /api/accounts/{account_id}/history?limit=100&question_id=` -> detailed probe runs + per-question full prompt/response/verdict + state transitions.
- `PUT /api/accounts/{account_id}/settings` -> body `{ "mode"?: "auto"|"manual"|"skip", "strategy_id"?: str|null, "custom_model"?: str|null, "notes_override"?: str|null, "pro_baseline_at"?: str|null }` (`pro_baseline_at` accepts `YYYY-MM-DD`, `YYYY-MM-DD HH:MM`, ISO-8601, or `""`/`null` to clear; invalid format returns HTTP 422).
- `POST /api/accounts/batch-settings` -> body `{ "account_ids": int[], "mode"?: str, "strategy_id"?: str|null, "action"?: "probe"|"release"|"quarantine"|"minor_degrade" }`.

### 4.3 Settings (9 Tabs)
- `GET /api/settings` -> returns complete config object:
  ```json
  {
    "channel_policies": [
      { "group_id": 2, "group_name": "chatgpt测试", "platform": "openai", "strategy_id": "default", "enabled": true }
    ],
    "strategies": [
      {
        "id": "default",
        "name": "标准降智检测",
        "description": "20-30分钟随机探测，降智自动停单归类隔离5天，满5天自动复测恢复",
        "enabled": true,
        "min_interval_min": 20,
        "max_interval_min": 30,
        "question_ids": ["q_ciallo", "q_candy"],
        "consecutive_degraded_to_quarantine": 1,
        "cooldown_days": 5.0,
        "recovery_pass_count": 1,
        "auto_stop_schedulable": true,
        "auto_move_degraded_group": true,
        "on_retest_fail": "extend_cooldown"
      }
    ],
    "questions": [
      {
        "id": "q_ciallo",
        "name": "Ciallo 暗号",
        "enabled": true,
        "role": "judge",
        "sort_order": 0,
        "prompt": "ciallo",
        "judge_type": "ciallo",
        "judge_config": {
          "normal_patterns": ["c・w<", "∠・ω<", "∠・w<", "⌒★", "★", "☆", "(∠", "(c・"],
          "degraded_patterns": ["^\\s*ciallo!?\\s*$"],
          "case_sensitive": false
        },
        "model_override": "",
        "builtin": true
      },
      {
        "id": "q_candy",
        "name": "糖果推理",
        "enabled": true,
        "role": "judge",
        "sort_order": 1,
        "prompt": "不使用任何外部工具回答以下问题：\n在一个黑色的袋子里放有三种口味的糖果，每种糖果有两种不同的形状（圆形和五角星形，不同的形状靠手感可以分辨）。现已知不同口味的糖和不同形状的数量统计如下表。参赛者需要在活动前决定摸出的糖果数目，那么，最少取出多少个糖果才能保证手中同时拥有不同形状的苹果味和桃子味的糖？（同时手中有圆形苹果味匹配五角星桃子味糖果，或者有圆形桃子味匹配五角星苹果味糖果都满足要求）\n苹果味  桃子味  西瓜味\n圆形       7      9      8\n五角星形   7      6      4",
        "judge_type": "number_answer",
        "judge_config": {
          "expected_number": "21"
        },
        "model_override": "",
        "builtin": true
      }
    ],
    "naming": {
      "degraded_group_name": "降智隔离",
      "degraded_group_mode": "replace",
      "degraded_group_id_by_platform": {},
      "minor_degraded_group_name": "微降智",
      "minor_degraded_group_id_by_platform": {},
      "annotate_notes": true,
      "note_tag": "[降智隔离]",
      "minor_note_tag": "[微降智-503观察]",
      "restore_notes_on_recovery": true
    },
    "upstream_503": {
      "enabled": true,
      "consecutive_threshold": 3,
      "retry_interval_min": 10,
      "retest_wait_min": 60,
      "retest_question_id": "q_candy",
      "minor_group_mode": "replace",
      "disable_scheduling_while_waiting": true,
      "on_retest_pass": "stay_in_minor",
      "stay_schedulable": false,
      "stay_recheck_min": 60
    },
    "pro_upgrade": {
      "enabled": true,
      "required_days": 8,
      "timezone": "Asia/Hong_Kong",
      "day_calc_mode": "calendar_days",
      "reset_on_degraded": true,
      "reset_on_502": true,
      "reset_on_503": false,
      "include_sub2api_ops_502": true
    },
    "isolation_proxy": {
      "enabled": false,
      "apply_on_minor_degraded": false,
      "apply_on_quarantine": true,
      "isolation_proxy_ids": [],
      "restore_original_on_release": true,
      "recovery_proxy_ids": [],
      "recovery_max_accounts_per_proxy": 3
    },
    "quota_guard": {
      "enabled": true,
      "poll_interval_sec": 30,
      "max_5h_percent": 85,
      "max_7d_percent": 92,
      "resume_buffer_sec": 60,
      "resume_below_5h_percent": 20,
      "resume_below_7d_percent": 85,
      "skip_probes_while_cooling": true,
      "only_oauth_openai": true,
      "exclude_account_ids": []
    },
    "request_config": {
      "openai_oauth_model": "gpt-6.2-sol",
      "openai_apikey_model": "gpt-5.4",
      "anthropic_model": "claude-sonnet-4-6",
      "gemini_model": "gemini-2.5-pro",
      "instructions": "You are a helpful coding assistant.",
      "reasoning_effort": "medium",
      "codex_user_agent": "codex_cli_rs/0.173.0 (Ubuntu 22.4.0; x86_64) xterm-256color",
      "codex_client_version": "0.173.0",
      "timeout_seconds": 90,
      "max_tokens": 1024,
      "use_proxy": true,
      "auto_refresh_oauth_on_401": true
    },
    "auto_schedule": {
      "enabled": true,
      "max_concurrency": 2,
      "min_interval_min": 20,
      "max_interval_min": 30,
      "cooldown_days": 5.0,
      "error_retry_min": 30,
      "consecutive_degraded_to_quarantine": 1,
      "recovery_pass_count": 1,
      "auto_stop_schedulable": true,
      "auto_move_degraded_group": true,
      "on_retest_fail": "extend_cooldown",
      "unschedulable_probe_mode": "slow",
      "unschedulable_interval_min": 480,
      "webhook_url": "",
      "telegram_bot_token": "",
      "telegram_chat_id": "",
      "notify_on_degrade": true,
      "notify_on_recover": true,
      "notify_on_retest_fail": true
    },
    "sub2api_admin_key_set": true
  }
  ```
- `PUT /api/settings` -> saves full or partial settings object (`channel_policies`, `strategies`, `questions`, `naming`, `upstream_503`, `pro_upgrade`, `isolation_proxy`, `quota_guard`, `request_config`, `auto_schedule`) with Pydantic validation (`upstream_503`: `consecutive_threshold` 1..20, `retry_interval_min` 1..1440, `retest_wait_min` 5..10080, `minor_group_mode` `"replace"|"keep_and_add"`, `on_retest_pass` `"stay_in_minor"|"restore_original"`, `stay_recheck_min` 10..1440; `pro_upgrade`: `required_days` 1..90, `day_calc_mode` `"calendar_days"|"exact_hours"`, `timezone` non-empty; `isolation_proxy`: `isolation_proxy_ids` & `recovery_proxy_ids` deduplicated positive integers, `recovery_max_accounts_per_proxy` 1..20 (default 3); `quota_guard`: `poll_interval_sec` 10..300, `max_5h_percent` & `max_7d_percent` `0` or `50..99`, `resume_buffer_sec` 0..1800, `resume_below_5h_percent` & `resume_below_7d_percent` 0..95, `exclude_account_ids` deduplicated positive integers; `auto_schedule`: `unschedulable_probe_mode` `"slow"|"skip"|"normal"`, `unschedulable_interval_min` `60..2880`) and reschedules timers immediately (preserving `quarantined`/`recovering`/`manual_hold`/`minor_degraded`/`upstream_503` timers while refreshing/clamping normal & paused-slow accounts).
- `POST /api/settings/admin-key` -> body `{ "admin_api_key": str }` -> validates against Sub2API and stores encrypted/protected in local SQLite settings.
- `POST /api/settings/test-webhook` -> sends a test notification.

### 4.4 Manual Test, Stats, Logs, Scheduler Control
- `POST /api/manual-test` -> body `{ "account_id": int, "question_ids"?: str[], "custom_prompt"?: str, "model_override"?: str, "record_to_history"?: bool }` -> runs live probe and returns per-question detailed result (`status, http_status, latency_ms, raw_answer, extracted_answer, reason, model_used, proxy_used`).
- `GET /api/stats/errors?hours=24` -> HTTP 503 / 429 / 401 / 403 / 5xx / timeout statistics: summary counts, hourly trend buckets, per-account breakdown, recent 503/error entries.
- `GET /api/logs?limit=200&level=&category=&account_id=` -> plugin system & audit logs (`id, level, category, account_id, account_name, message, details, created_at`).
- `POST /api/scheduler/toggle` -> body `{ "enabled": bool }` -> pause/resume auto scheduler.
