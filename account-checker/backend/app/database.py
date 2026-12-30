from __future__ import annotations

import asyncio
import base64
import copy
import hashlib
import hmac
import json
import os
import secrets
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any, Optional

import aiosqlite

from .utils import parse_iso, to_iso, truncate_preview, utc_now, utc_now_iso

CANDY_PROMPT = (
    "不使用任何外部工具回答以下问题：\n"
    "在一个黑色的袋子里放有三种口味的糖果，每种糖果有两种不同的形状（圆形和五角星形，不同的形状靠手感可以分辨）。"
    "现已知不同口味的糖和不同形状的数量统计如下表。参赛者需要在活动前决定摸出的糖果数目，那么，最少取出多少个糖果"
    "才能保证手中同时拥有不同形状的苹果味和桃子味的糖？（同时手中有圆形苹果味匹配五角星桃子味糖果，或者有圆形桃子味"
    "匹配五角星苹果味糖果都满足要求）\n"
    "苹果味  桃子味  西瓜味\n"
    "圆形       7      9      8\n"
    "五角星形   7      6      4"
)

DEFAULT_SETTINGS: dict[str, Any] = {
    "channel_policies": [],
    "strategies": [
        {
            "id": "default",
            "name": "标准降智检测",
            "description": "20-30分钟随机探测，降智自动停单归类隔离5天，满5天自动复测恢复",
            "enabled": True,
            "min_interval_min": 20,
            "max_interval_min": 30,
            "question_ids": ["q_ciallo", "q_candy"],
            "consecutive_degraded_to_quarantine": 1,
            "cooldown_days": 5.0,
            "recovery_pass_count": 1,
            "auto_stop_schedulable": True,
            "auto_move_degraded_group": True,
            "on_retest_fail": "extend_cooldown",
        }
    ],
    "questions": [
        {
            "id": "q_ciallo",
            "name": "Ciallo 暗号",
            "enabled": True,
            "role": "judge",
            "sort_order": 0,
            "prompt": "ciallo",
            "judge_type": "ciallo",
            "judge_config": {
                "normal_patterns": [
                    "c・w<",
                    "∠・ω<",
                    "∠・w<",
                    "c·w<",
                    "∠·ω<",
                    "⌒★",
                    "★",
                    "☆",
                    "(∠",
                    "(c・",
                    "(c·",
                ],
                "degraded_patterns": [r"^\s*ciallo[!！.\s]*$"],
                "case_sensitive": False,
            },
            "model_override": "",
            "builtin": True,
        },
        {
            "id": "q_candy",
            "name": "糖果推理",
            "enabled": True,
            "role": "judge",
            "sort_order": 1,
            "prompt": CANDY_PROMPT,
            "judge_type": "regex",
            "judge_config": {
                "pattern": r"(?<!\d)21(?!\d)",
                "must_match": True,
                "case_sensitive": False,
            },
            "model_override": "",
            "builtin": True,
        },
    ],
    "naming": {
        "degraded_group_name": "降智隔离",
        "degraded_group_mode": "replace",
        "degraded_group_id_by_platform": {},
        "minor_degraded_group_name": "微降智",
        "minor_degraded_group_id_by_platform": {},
        "annotate_notes": True,
        "note_tag": "[降智隔离]",
        "minor_note_tag": "[微降智-503观察]",
        "restore_notes_on_recovery": True,
    },
    "upstream_503": {
        "enabled": True,
        "consecutive_threshold": 3,
        "retry_interval_min": 10,
        "retest_wait_min": 60,
        "retest_question_id": "q_candy",
        "minor_group_mode": "replace",
        "disable_scheduling_while_waiting": True,
        "on_retest_pass": "stay_in_minor",
        "stay_schedulable": False,
        "stay_recheck_min": 60,
    },
    "pro_upgrade": {
        "enabled": True,
        "required_days": 8,
        "pro500_required_days": 8,
        "timezone": "Asia/Hong_Kong",
        "day_calc_mode": "calendar_days",
        "reset_on_degraded": True,
        "reset_on_502": True,
        "reset_on_503": False,
        "include_sub2api_ops_502": True,
    },
    "isolation_proxy": {
        "enabled": False,
        "apply_on_minor_degraded": False,
        "apply_on_quarantine": True,
        "isolation_proxy_ids": [],
        "restore_original_on_release": True,
        "recovery_proxy_ids": [],
        "recovery_max_accounts_per_proxy": 3,
    },
    "quota_guard": {
        "enabled": True,
        "poll_interval_sec": 30,
        "max_5h_percent": 85,
        "max_7d_percent": 92,
        "resume_buffer_sec": 60,
        "resume_below_5h_percent": 20,
        "resume_below_7d_percent": 85,
        "skip_probes_while_cooling": True,
        "only_oauth_openai": True,
        "exclude_account_ids": [],
        "high_usage_probe_skip_enabled": True,
        "high_usage_skip_5h_percent": 95,
        "high_usage_skip_7d_percent": 95,
        "high_usage_skip_keepalive": True,
        "high_usage_defer_retest": False,
    },
    "passive_degraded": {
        "enabled": True,
        "detect_on_probes": True,
        "detect_on_keepalive": True,
        "action": "trigger_probe",
        "consecutive_threshold": 2,
        "probe_cooldown_min": 15,
        "ingest_token": "",
    },
    "quarantine_keepalive": {
        "enabled": False,
        "only_oauth_openai": True,
        "apply_to_minor_degraded": False,
        "window_start": "14:00",
        "window_end": "18:00",
        "timezone": "Asia/Shanghai",
        "interval_min": 120,
        "max_daily_turns": 2,
        "max_history_messages": 16,
        "prompts": [
            "hello",
            "hi",
            "hey, how is it going?",
            "你好",
        ],
        "model_override": "",
        "reasoning_effort": "low",
        "timeout_seconds": 60,
    },
    "request_config": {
        "openai_oauth_model": "gpt-6.2-sol",
        "openai_apikey_model": "gpt-5.4",
        "anthropic_model": "claude-sonnet-4-6",
        "gemini_model": "gemini-2.5-pro",
        "instructions": "You are Codex, an agent based on GPT-6. You and the user share a workspace, and your job is to collaborate with them until their intended goal is completely handled.",
        "reasoning_effort": "medium",
        "codex_user_agent": "codex_cli_rs/0.177.3 (Ubuntu 22.4.0; x86_64) xterm-256color",
        "codex_client_version": "0.177.3",
        "codex_compress_zstd": True,
        "timeout_seconds": 90,
        "max_tokens": 1024,
        "use_proxy": True,
        "auto_refresh_oauth_on_401": True,
    },
    "auto_schedule": {
        "enabled": True,
        "max_concurrency": 2,
        "min_interval_min": 20,
        "max_interval_min": 30,
        "cooldown_days": 5.0,
        "error_retry_min": 30,
        "consecutive_degraded_to_quarantine": 1,
        "recovery_pass_count": 1,
        "auto_stop_schedulable": True,
        "auto_move_degraded_group": True,
        "on_retest_fail": "extend_cooldown",
        "unschedulable_probe_mode": "slow",
        "unschedulable_interval_min": 480,
        "webhook_url": "",
        "telegram_bot_token": "",
        "telegram_chat_id": "",
        "notify_on_degrade": True,
        "notify_on_recover": True,
        "notify_on_retest_fail": True,
    },
}

PUBLIC_SETTINGS_KEYS = (
    "channel_policies",
    "strategies",
    "questions",
    "naming",
    "upstream_503",
    "pro_upgrade",
    "isolation_proxy",
    "quota_guard",
    "passive_degraded",
    "quarantine_keepalive",
    "request_config",
    "auto_schedule",
)

ADMIN_KEY_SETTING_NAME = "sub2api_admin_api_key"
LEGACY_CODEX_CLIENT_VERSION = "0.179.0"
LEGACY_CODEX_USER_AGENT = "codex_cli_rs/0.179.0 (Ubuntu 22.4.0; x86_64) xterm-256color"
PRO_DETECTED_TIER_V2_MIGRATION = "pro_detected_tier_v2_backfilled"


def _merge_dict_defaults(defaults: dict[str, Any], saved: Any) -> dict[str, Any]:
    merged = copy.deepcopy(defaults)
    if isinstance(saved, dict):
        for k, v in saved.items():
            if isinstance(v, dict) and isinstance(merged.get(k), dict):
                merged[k] = _merge_dict_defaults(merged[k], v)
            else:
                merged[k] = v
    return merged


class Database:
    def __init__(self, db_path: Path, env_admin_api_key: str = "") -> None:
        self.db_path = Path(db_path)
        self.env_admin_api_key = env_admin_api_key.strip()
        self._conn: Optional[aiosqlite.Connection] = None
        self._lock = asyncio.Lock()
        self._secret_key: bytes = b""

    def _load_or_create_secret_key(self) -> bytes:
        key_file = self.db_path.parent / ".checker_secret"
        if key_file.exists():
            try:
                raw = key_file.read_bytes().strip()
                if len(raw) >= 32:
                    return raw[:32]
            except OSError:
                pass
        key = secrets.token_bytes(32)
        try:
            key_file.write_bytes(key)
            try:
                os.chmod(key_file, 0o600)
            except OSError:
                pass
        except OSError:
            pass
        return key

    def _seal_secret(self, plaintext: str) -> str:
        if not plaintext:
            return ""
        nonce = secrets.token_bytes(16)
        data = plaintext.encode("utf-8")
        stream = self._keystream(nonce, len(data))
        cipher = bytes(a ^ b for a, b in zip(data, stream))
        mac = hmac.new(self._secret_key, nonce + cipher, hashlib.sha256).digest()
        blob = base64.urlsafe_b64encode(nonce + mac + cipher).decode("ascii")
        return f"v1:{blob}"

    def _unseal_secret(self, token: str) -> str:
        if not token:
            return ""
        if not token.startswith("v1:"):
            return token
        try:
            raw = base64.urlsafe_b64decode(token[3:].encode("ascii"))
            if len(raw) < 48:
                return ""
            nonce = raw[:16]
            mac = raw[16:48]
            cipher = raw[48:]
            expected = hmac.new(self._secret_key, nonce + cipher, hashlib.sha256).digest()
            if not hmac.compare_digest(mac, expected):
                return ""
            stream = self._keystream(nonce, len(cipher))
            plain = bytes(a ^ b for a, b in zip(cipher, stream))
            return plain.decode("utf-8")
        except Exception:
            return ""

    def _keystream(self, nonce: bytes, length: int) -> bytes:
        out = bytearray()
        counter = 0
        while len(out) < length:
            block = hashlib.sha256(self._secret_key + nonce + counter.to_bytes(4, "big")).digest()
            out.extend(block)
            counter += 1
        return bytes(out[:length])

    async def init(self) -> None:
        self.db_path.parent.mkdir(parents=True, exist_ok=True)
        self._secret_key = self._load_or_create_secret_key()
        self._conn = await aiosqlite.connect(str(self.db_path))
        self._conn.row_factory = aiosqlite.Row
        await self._conn.execute("PRAGMA journal_mode=WAL;")
        await self._conn.execute("PRAGMA foreign_keys=ON;")
        await self._conn.execute("PRAGMA busy_timeout=10000;")
        await self._conn.execute("PRAGMA synchronous=NORMAL;")
        await self._create_schema()
        await self._seed_defaults()

    async def close(self) -> None:
        if self._conn is not None:
            await self._conn.close()
            self._conn = None

    @property
    def conn(self) -> aiosqlite.Connection:
        if self._conn is None:
            raise RuntimeError("Database is not initialized")
        return self._conn

    async def _create_schema(self) -> None:
        async with self._lock:
            await self.conn.executescript(
                """
                CREATE TABLE IF NOT EXISTS plugin_settings (
                    key TEXT PRIMARY KEY,
                    value_json TEXT NOT NULL,
                    updated_at TEXT NOT NULL
                );

                CREATE TABLE IF NOT EXISTS account_states (
                    account_id INTEGER PRIMARY KEY,
                    health_state TEXT NOT NULL DEFAULT 'unknown',
                    mode TEXT NOT NULL DEFAULT 'auto',
                    strategy_id TEXT,
                    custom_model TEXT,
                    notes_override TEXT,
                    consecutive_degraded INTEGER NOT NULL DEFAULT 0,
                    consecutive_503 INTEGER NOT NULL DEFAULT 0,
                    recovery_pass_count INTEGER NOT NULL DEFAULT 0,
                    retest_fail_count INTEGER NOT NULL DEFAULT 0,
                    original_group_ids_json TEXT NOT NULL DEFAULT '[]',
                    original_notes TEXT,
                    original_schedulable INTEGER,
                    original_proxy_id INTEGER,
                    isolation_proxy_applied INTEGER NOT NULL DEFAULT 0,
                    degraded_group_id INTEGER,
                    minor_group_id INTEGER,
                    minor_entered_at TEXT,
                    minor_retest_at TEXT,
                    minor_retest_status TEXT,
                    minor_reason TEXT,
                    quarantine_started_at TEXT,
                    quarantine_until TEXT,
                    quarantine_reason TEXT NOT NULL DEFAULT '',
                    last_checked_at TEXT,
                    next_check_at TEXT,
                    last_summary_passed INTEGER NOT NULL DEFAULT 0,
                    last_summary_total INTEGER NOT NULL DEFAULT 0,
                    last_overall_status TEXT,
                    pro_baseline_at TEXT,
                    pro_tier_override TEXT,
                    pro_detected_tier TEXT,
                    pro_tier_changed_at TEXT,
                    pro_tier_changed_tier TEXT,
                    quota_guard_paused INTEGER NOT NULL DEFAULT 0,
                    quota_guard_type TEXT,
                    quota_guard_reason TEXT,
                    quota_guard_paused_at TEXT,
                    quota_guard_resume_at TEXT,
                    quota_guard_triggered_percent REAL,
                    passive_degraded_streak INTEGER NOT NULL DEFAULT 0,
                    last_passive_signal_status TEXT,
                    last_passive_signal_reason TEXT,
                    last_passive_signal_detail TEXT,
                    last_passive_signal_at TEXT,
                    last_passive_signal_model TEXT,
                    last_passive_signal_source TEXT,
                    last_passive_probe_triggered_at TEXT,
                    keepalive_session_id TEXT,
                    keepalive_turn_state TEXT,
                    keepalive_history_json TEXT,
                    last_keepalive_at TEXT,
                    next_keepalive_at TEXT,
                    keepalive_last_status TEXT,
                    keepalive_last_error TEXT,
                    keepalive_daily_date TEXT,
                    keepalive_daily_count INTEGER NOT NULL DEFAULT 0,
                    keepalive_total_count INTEGER NOT NULL DEFAULT 0,
                    cached_account_json TEXT,
                    updated_at TEXT NOT NULL
                );

                CREATE TABLE IF NOT EXISTS probe_runs (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    account_id INTEGER NOT NULL,
                    account_name TEXT,
                    trigger_type TEXT,
                    strategy_id TEXT,
                    overall_status TEXT,
                    passed_count INTEGER NOT NULL DEFAULT 0,
                    total_count INTEGER NOT NULL DEFAULT 0,
                    degraded_reason TEXT,
                    created_at TEXT NOT NULL
                );
                CREATE INDEX IF NOT EXISTS idx_probe_runs_account_created
                    ON probe_runs (account_id, created_at DESC);

                CREATE TABLE IF NOT EXISTS probe_question_results (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    run_id INTEGER NOT NULL,
                    account_id INTEGER NOT NULL,
                    question_id TEXT NOT NULL,
                    question_name TEXT,
                    question_role TEXT,
                    prompt TEXT,
                    model_used TEXT,
                    proxy_used TEXT,
                    status TEXT NOT NULL,
                    http_status INTEGER,
                    latency_ms INTEGER,
                    raw_answer TEXT,
                    extracted_answer TEXT,
                    reason TEXT,
                    error_detail TEXT,
                    created_at TEXT NOT NULL,
                    FOREIGN KEY (run_id) REFERENCES probe_runs(id) ON DELETE CASCADE
                );
                CREATE INDEX IF NOT EXISTS idx_pqr_account_question_created
                    ON probe_question_results (account_id, question_id, created_at DESC);
                CREATE INDEX IF NOT EXISTS idx_pqr_http_status_created
                    ON probe_question_results (http_status, created_at DESC);
                CREATE INDEX IF NOT EXISTS idx_pqr_run_id
                    ON probe_question_results (run_id);
                CREATE INDEX IF NOT EXISTS idx_pqr_status_created
                    ON probe_question_results (status, created_at DESC);

                CREATE TABLE IF NOT EXISTS account_state_transitions (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    account_id INTEGER NOT NULL,
                    from_state TEXT,
                    to_state TEXT NOT NULL,
                    reason TEXT,
                    started_at TEXT NOT NULL,
                    ended_at TEXT
                );
                CREATE INDEX IF NOT EXISTS idx_ast_account_started
                    ON account_state_transitions (account_id, started_at DESC);

                CREATE TABLE IF NOT EXISTS plugin_logs (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    level TEXT NOT NULL,
                    category TEXT NOT NULL,
                    account_id INTEGER,
                    account_name TEXT,
                    message TEXT NOT NULL,
                    details_json TEXT,
                    created_at TEXT NOT NULL
                );
                CREATE INDEX IF NOT EXISTS idx_plugin_logs_created
                    ON plugin_logs (created_at DESC);
                CREATE INDEX IF NOT EXISTS idx_plugin_logs_account
                    ON plugin_logs (account_id, created_at DESC);
                """
            )
            # Idempotent column migrations for existing SQLite databases
            cur = await self.conn.execute("PRAGMA table_info(account_states)")
            existing_cols = {str(row["name"]) for row in await cur.fetchall()}
            account_state_migrations = (
                ("consecutive_503", "INTEGER NOT NULL DEFAULT 0"),
                ("original_schedulable", "INTEGER"),
                ("original_proxy_id", "INTEGER"),
                ("isolation_proxy_applied", "INTEGER NOT NULL DEFAULT 0"),
                ("minor_group_id", "INTEGER"),
                ("minor_entered_at", "TEXT"),
                ("minor_retest_at", "TEXT"),
                ("minor_retest_status", "TEXT"),
                ("minor_reason", "TEXT"),
                ("last_overall_status", "TEXT"),
                ("pro_baseline_at", "TEXT"),
                ("pro_tier_override", "TEXT"),
                ("pro_detected_tier", "TEXT"),
                ("pro_tier_changed_at", "TEXT"),
                ("pro_tier_changed_tier", "TEXT"),
                ("quota_guard_paused", "INTEGER NOT NULL DEFAULT 0"),
                ("quota_guard_type", "TEXT"),
                ("quota_guard_reason", "TEXT"),
                ("quota_guard_paused_at", "TEXT"),
                ("quota_guard_resume_at", "TEXT"),
                ("quota_guard_triggered_percent", "REAL"),
                ("passive_degraded_streak", "INTEGER NOT NULL DEFAULT 0"),
                ("last_passive_signal_status", "TEXT"),
                ("last_passive_signal_reason", "TEXT"),
                ("last_passive_signal_detail", "TEXT"),
                ("last_passive_signal_at", "TEXT"),
                ("last_passive_signal_model", "TEXT"),
                ("last_passive_signal_source", "TEXT"),
                ("last_passive_probe_triggered_at", "TEXT"),
                ("keepalive_session_id", "TEXT"),
                ("keepalive_turn_state", "TEXT"),
                ("keepalive_history_json", "TEXT"),
                ("last_keepalive_at", "TEXT"),
                ("next_keepalive_at", "TEXT"),
                ("keepalive_last_status", "TEXT"),
                ("keepalive_last_error", "TEXT"),
                ("keepalive_daily_date", "TEXT"),
                ("keepalive_daily_count", "INTEGER NOT NULL DEFAULT 0"),
                ("keepalive_total_count", "INTEGER NOT NULL DEFAULT 0"),
            )
            for col_name, col_def in account_state_migrations:
                if col_name not in existing_cols:
                    await self.conn.execute(
                        f"ALTER TABLE account_states ADD COLUMN {col_name} {col_def}"
                    )

            # One-time idempotent startup data migrations (isolated from public plugin_settings)
            await self.conn.execute(
                """
                CREATE TABLE IF NOT EXISTS schema_migrations (
                    name TEXT PRIMARY KEY,
                    applied_at TEXT NOT NULL
                )
                """
            )
            cur_mig = await self.conn.execute(
                "SELECT 1 FROM schema_migrations WHERE name = ?",
                (PRO_DETECTED_TIER_V2_MIGRATION,),
            )
            if await cur_mig.fetchone() is None:
                from .pro_upgrade import detect_account_auto_tier

                now_mig = utc_now_iso()
                cur_rows = await self.conn.execute(
                    """
                    SELECT account_id, pro_detected_tier, cached_account_json
                    FROM account_states
                    WHERE pro_detected_tier IS NOT NULL AND cached_account_json IS NOT NULL
                    """
                )
                for row in await cur_rows.fetchall():
                    try:
                        cached_obj = json.loads(row["cached_account_json"])
                    except (TypeError, json.JSONDecodeError):
                        continue
                    if not isinstance(cached_obj, dict):
                        continue
                    recomputed_tier = detect_account_auto_tier(cached_obj)
                    if recomputed_tier != row["pro_detected_tier"]:
                        await self.conn.execute(
                            "UPDATE account_states SET pro_detected_tier = ?, updated_at = ? WHERE account_id = ?",
                            (recomputed_tier, now_mig, int(row["account_id"])),
                        )
                await self.conn.execute(
                    "INSERT INTO schema_migrations (name, applied_at) VALUES (?, ?)",
                    (PRO_DETECTED_TIER_V2_MIGRATION, now_mig),
                )
            await self.conn.commit()

    async def _seed_defaults(self) -> None:
        now = utc_now_iso()
        async with self._lock:
            for key, value in DEFAULT_SETTINGS.items():
                await self.conn.execute(
                    "INSERT OR IGNORE INTO plugin_settings (key, value_json, updated_at) VALUES (?, ?, ?)",
                    (key, json.dumps(value, ensure_ascii=False), now),
                )
            # Idempotent targeted migration: upgrade legacy 0.179.0 defaults to 0.177.3
            # without clobbering any user-customized client version or User-Agent.
            cur = await self.conn.execute(
                "SELECT value_json FROM plugin_settings WHERE key = 'request_config'"
            )
            row = await cur.fetchone()
            if row is not None:
                try:
                    req_cfg = json.loads(row["value_json"])
                except json.JSONDecodeError:
                    req_cfg = None
                if isinstance(req_cfg, dict):
                    migrated = False
                    if req_cfg.get("codex_client_version") == LEGACY_CODEX_CLIENT_VERSION:
                        req_cfg["codex_client_version"] = DEFAULT_SETTINGS["request_config"]["codex_client_version"]
                        migrated = True
                    if req_cfg.get("codex_user_agent") == LEGACY_CODEX_USER_AGENT:
                        req_cfg["codex_user_agent"] = DEFAULT_SETTINGS["request_config"]["codex_user_agent"]
                        migrated = True
                    if migrated:
                        await self.conn.execute(
                            "UPDATE plugin_settings SET value_json = ?, updated_at = ? WHERE key = 'request_config'",
                            (json.dumps(req_cfg, ensure_ascii=False), now),
                        )
            await self.conn.commit()

    # ------------------------------------------------------------------
    # Settings CRUD
    # ------------------------------------------------------------------
    async def get_setting(self, key: str, default: Any = None) -> Any:
        async with self._lock:
            cursor = await self.conn.execute(
                "SELECT value_json FROM plugin_settings WHERE key = ?",
                (key,),
            )
            row = await cursor.fetchone()
        if row is None:
            return copy.deepcopy(default)
        try:
            return json.loads(row["value_json"])
        except json.JSONDecodeError:
            return copy.deepcopy(default)

    async def set_setting(self, key: str, value: Any) -> None:
        now = utc_now_iso()
        encoded = json.dumps(value, ensure_ascii=False)
        async with self._lock:
            await self.conn.execute(
                """
                INSERT INTO plugin_settings (key, value_json, updated_at)
                VALUES (?, ?, ?)
                ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at
                """,
                (key, encoded, now),
            )
            await self.conn.commit()

    async def get_admin_api_key(self) -> str:
        stored = await self.get_setting(ADMIN_KEY_SETTING_NAME, "")
        if isinstance(stored, dict):
            sealed = str(stored.get("sealed") or "")
            unsealed = self._unseal_secret(sealed)
            if unsealed:
                return unsealed
        elif isinstance(stored, str) and stored:
            unsealed = self._unseal_secret(stored)
            if unsealed:
                return unsealed
        return self.env_admin_api_key

    async def set_admin_api_key(self, api_key: str) -> None:
        clean = (api_key or "").strip()
        sealed = self._seal_secret(clean) if clean else ""
        await self.set_setting(ADMIN_KEY_SETTING_NAME, {"sealed": sealed})

    async def get_all_settings(self) -> dict[str, Any]:
        async with self._lock:
            cursor = await self.conn.execute("SELECT key, value_json FROM plugin_settings")
            rows = await cursor.fetchall()
        raw_map: dict[str, Any] = {}
        for row in rows:
            try:
                raw_map[row["key"]] = json.loads(row["value_json"])
            except json.JSONDecodeError:
                continue

        result: dict[str, Any] = {}
        for key in PUBLIC_SETTINGS_KEYS:
            default_val = DEFAULT_SETTINGS[key]
            saved_val = raw_map.get(key)
            if isinstance(default_val, dict):
                result[key] = _merge_dict_defaults(default_val, saved_val)
            elif saved_val is not None:
                result[key] = saved_val
            else:
                result[key] = copy.deepcopy(default_val)

        # Ensure questions are sorted consistently
        if isinstance(result.get("questions"), list):
            result["questions"].sort(key=lambda q: (int(q.get("sort_order", 0)), str(q.get("id", ""))))

        admin_key = await self.get_admin_api_key()
        result["sub2api_admin_key_set"] = bool(admin_key)
        return result

    async def update_settings(self, partial: dict[str, Any]) -> dict[str, Any]:
        current = await self.get_all_settings()
        for key in PUBLIC_SETTINGS_KEYS:
            if key not in partial or partial[key] is None:
                continue
            incoming = partial[key]
            if isinstance(DEFAULT_SETTINGS[key], dict) and isinstance(incoming, dict):
                merged = _merge_dict_defaults(current[key], incoming)
                await self.set_setting(key, merged)
            else:
                await self.set_setting(key, incoming)

        # Keep default strategy aligned when user updates global auto_schedule fields without sending strategies
        if (
            isinstance(partial.get("auto_schedule"), dict)
            and ("strategies" not in partial or partial["strategies"] is None)
        ):
            sync_fields = (
                "min_interval_min",
                "max_interval_min",
                "cooldown_days",
                "consecutive_degraded_to_quarantine",
                "recovery_pass_count",
                "auto_stop_schedulable",
                "auto_move_degraded_group",
                "on_retest_fail",
            )
            incoming_auto = partial["auto_schedule"]
            changed = {k: incoming_auto[k] for k in sync_fields if k in incoming_auto and incoming_auto[k] is not None}
            if changed:
                strategies = copy.deepcopy(current.get("strategies") or [])
                for strat in strategies:
                    if isinstance(strat, dict) and strat.get("id") == "default":
                        strat.update(changed)
                        break
                await self.set_setting("strategies", strategies)

        return await self.get_all_settings()

    # ------------------------------------------------------------------
    # Account States CRUD
    # ------------------------------------------------------------------
    def _row_to_account_state(self, row: aiosqlite.Row) -> dict[str, Any]:
        d = dict(row)
        try:
            d["original_group_ids"] = json.loads(d.get("original_group_ids_json") or "[]")
        except json.JSONDecodeError:
            d["original_group_ids"] = []
        try:
            d["cached_account"] = json.loads(d["cached_account_json"]) if d.get("cached_account_json") else None
        except json.JSONDecodeError:
            d["cached_account"] = None
        try:
            parsed_hist = json.loads(d["keepalive_history_json"]) if d.get("keepalive_history_json") else []
            d["keepalive_history"] = parsed_hist if isinstance(parsed_hist, list) else []
        except json.JSONDecodeError:
            d["keepalive_history"] = []
        return d

    async def get_account_state(self, account_id: int) -> Optional[dict[str, Any]]:
        async with self._lock:
            cursor = await self.conn.execute(
                "SELECT * FROM account_states WHERE account_id = ?",
                (int(account_id),),
            )
            row = await cursor.fetchone()
        return self._row_to_account_state(row) if row is not None else None

    async def ensure_account_state(
        self,
        account_id: int,
        cached_account: Optional[dict[str, Any]] = None,
    ) -> dict[str, Any]:
        existing = await self.get_account_state(account_id)
        if existing is not None:
            if cached_account is not None:
                await self.update_account_state(account_id, cached_account=cached_account)
                existing["cached_account"] = cached_account
            return existing
        now = utc_now_iso()
        cached_json = json.dumps(cached_account, ensure_ascii=False) if cached_account is not None else None
        async with self._lock:
            await self.conn.execute(
                """
                INSERT OR IGNORE INTO account_states (
                    account_id, health_state, mode, consecutive_degraded,
                    recovery_pass_count, retest_fail_count, original_group_ids_json,
                    quarantine_reason, last_summary_passed, last_summary_total,
                    cached_account_json, updated_at
                ) VALUES (?, 'unknown', 'auto', 0, 0, 0, '[]', '', 0, 0, ?, ?)
                """,
                (int(account_id), cached_json, now),
            )
            await self.conn.commit()
        state = await self.get_account_state(account_id)
        assert state is not None
        return state

    async def get_all_account_states(self) -> dict[int, dict[str, Any]]:
        async with self._lock:
            cursor = await self.conn.execute("SELECT * FROM account_states")
            rows = await cursor.fetchall()
        return {int(r["account_id"]): self._row_to_account_state(r) for r in rows}

    async def update_account_state(self, account_id: int, **fields: Any) -> dict[str, Any]:
        await self.ensure_account_state(account_id)
        allowed = {
            "health_state",
            "mode",
            "strategy_id",
            "custom_model",
            "notes_override",
            "consecutive_degraded",
            "consecutive_503",
            "recovery_pass_count",
            "retest_fail_count",
            "original_group_ids_json",
            "original_notes",
            "original_schedulable",
            "original_proxy_id",
            "isolation_proxy_applied",
            "degraded_group_id",
            "minor_group_id",
            "minor_entered_at",
            "minor_retest_at",
            "minor_retest_status",
            "minor_reason",
            "quarantine_started_at",
            "quarantine_until",
            "quarantine_reason",
            "last_checked_at",
            "next_check_at",
            "last_summary_passed",
            "last_summary_total",
            "last_overall_status",
            "pro_baseline_at",
            "pro_tier_override",
            "pro_detected_tier",
            "pro_tier_changed_at",
            "pro_tier_changed_tier",
            "quota_guard_paused",
            "quota_guard_type",
            "quota_guard_reason",
            "quota_guard_paused_at",
            "quota_guard_resume_at",
            "quota_guard_triggered_percent",
            "passive_degraded_streak",
            "last_passive_signal_status",
            "last_passive_signal_reason",
            "last_passive_signal_detail",
            "last_passive_signal_at",
            "last_passive_signal_model",
            "last_passive_signal_source",
            "last_passive_probe_triggered_at",
            "keepalive_session_id",
            "keepalive_turn_state",
            "keepalive_history_json",
            "last_keepalive_at",
            "next_keepalive_at",
            "keepalive_last_status",
            "keepalive_last_error",
            "keepalive_daily_date",
            "keepalive_daily_count",
            "keepalive_total_count",
            "cached_account_json",
        }
        if "original_group_ids" in fields:
            fields["original_group_ids_json"] = json.dumps(
                [int(x) for x in (fields.pop("original_group_ids") or [])],
                ensure_ascii=False,
            )
        if "keepalive_history" in fields:
            kh = fields.pop("keepalive_history")
            fields["keepalive_history_json"] = (
                json.dumps(kh, ensure_ascii=False) if kh is not None else None
            )
        if "cached_account" in fields:
            ca = fields.pop("cached_account")
            fields["cached_account_json"] = json.dumps(ca, ensure_ascii=False) if ca is not None else None
        if "original_schedulable" in fields:
            orig_sched = fields["original_schedulable"]
            fields["original_schedulable"] = None if orig_sched is None else (1 if bool(orig_sched) else 0)
        if "original_proxy_id" in fields:
            orig_pid = fields["original_proxy_id"]
            fields["original_proxy_id"] = None if orig_pid is None else int(orig_pid)
        if "isolation_proxy_applied" in fields:
            fields["isolation_proxy_applied"] = 1 if bool(fields["isolation_proxy_applied"]) else 0
        if "quota_guard_paused" in fields:
            fields["quota_guard_paused"] = 1 if bool(fields["quota_guard_paused"]) else 0
        if "quota_guard_triggered_percent" in fields:
            pct = fields["quota_guard_triggered_percent"]
            fields["quota_guard_triggered_percent"] = None if pct is None else float(pct)

        updates = {k: v for k, v in fields.items() if k in allowed}
        updates["updated_at"] = utc_now_iso()

        set_clause = ", ".join(f"{k} = ?" for k in updates.keys())
        params = list(updates.values()) + [int(account_id)]
        async with self._lock:
            await self.conn.execute(
                f"UPDATE account_states SET {set_clause} WHERE account_id = ?",
                params,
            )
            await self.conn.commit()
        state = await self.get_account_state(account_id)
        assert state is not None
        return state

    # ------------------------------------------------------------------
    # Probe Runs & Question Results
    # ------------------------------------------------------------------
    async def save_probe_run(
        self,
        *,
        account_id: int,
        account_name: str,
        trigger_type: str,
        strategy_id: str,
        overall_status: str,
        passed_count: int,
        total_count: int,
        degraded_reason: str,
        results: list[dict[str, Any]],
        created_at: Optional[str] = None,
    ) -> int:
        ts = created_at or utc_now_iso()
        async with self._lock:
            cursor = await self.conn.execute(
                """
                INSERT INTO probe_runs (
                    account_id, account_name, trigger_type, strategy_id,
                    overall_status, passed_count, total_count, degraded_reason, created_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
                """,
                (
                    int(account_id),
                    account_name,
                    trigger_type,
                    strategy_id,
                    overall_status,
                    int(passed_count),
                    int(total_count),
                    degraded_reason or "",
                    ts,
                ),
            )
            run_id = int(cursor.lastrowid)
            for item in results:
                item_ts = item.get("created_at") or ts
                await self.conn.execute(
                    """
                    INSERT INTO probe_question_results (
                        run_id, account_id, question_id, question_name, question_role,
                        prompt, model_used, proxy_used, status, http_status, latency_ms,
                        raw_answer, extracted_answer, reason, error_detail, created_at
                    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                    """,
                    (
                        run_id,
                        int(account_id),
                        str(item.get("question_id") or ""),
                        str(item.get("question_name") or ""),
                        str(item.get("question_role") or "judge"),
                        str(item.get("prompt") or ""),
                        str(item.get("model_used") or ""),
                        str(item.get("proxy_used") or ""),
                        str(item.get("status") or "error"),
                        item.get("http_status"),
                        int(item.get("latency_ms") or 0),
                        str(item.get("raw_answer") or ""),
                        str(item.get("extracted_answer") or ""),
                        str(item.get("reason") or ""),
                        str(item.get("error_detail") or ""),
                        item_ts,
                    ),
                )
            await self.conn.commit()
        return run_id

    async def get_sparklines_batch(
        self,
        account_ids: list[int],
        question_ids: Optional[list[str]] = None,
        limit_per_question: int = 20,
    ) -> dict[int, dict[str, list[dict[str, Any]]]]:
        if not account_ids:
            return {}
        placeholders = ",".join("?" for _ in account_ids)
        params: list[Any] = [int(aid) for aid in account_ids]
        q_filter = ""
        if question_ids:
            q_placeholders = ",".join("?" for _ in question_ids)
            q_filter = f" AND question_id IN ({q_placeholders})"
            params.extend(question_ids)
        params.append(int(limit_per_question))

        sql = f"""
            SELECT run_id, account_id, question_id, status, http_status,
                   latency_ms, raw_answer, extracted_answer, reason, created_at
            FROM (
                SELECT
                    run_id, account_id, question_id, status, http_status,
                    latency_ms, raw_answer, extracted_answer, reason, created_at,
                    ROW_NUMBER() OVER (
                        PARTITION BY account_id, question_id
                        ORDER BY created_at DESC, id DESC
                    ) AS rn
                FROM probe_question_results
                WHERE account_id IN ({placeholders}){q_filter}
            ) ranked
            WHERE rn <= ?
            ORDER BY account_id ASC, question_id ASC, created_at ASC, run_id ASC
        """
        async with self._lock:
            cursor = await self.conn.execute(sql, params)
            rows = await cursor.fetchall()

        out: dict[int, dict[str, list[dict[str, Any]]]] = {int(aid): {} for aid in account_ids}
        for row in rows:
            aid = int(row["account_id"])
            qid = str(row["question_id"])
            out.setdefault(aid, {}).setdefault(qid, []).append(
                {
                    "run_id": int(row["run_id"]),
                    "status": row["status"],
                    "http_status": row["http_status"],
                    "latency_ms": int(row["latency_ms"] or 0),
                    "answer_preview": truncate_preview(row["raw_answer"] or row["extracted_answer"], 80),
                    "reason": row["reason"] or "",
                    "created_at": row["created_at"],
                }
            )
        return out

    async def get_pro_upgrade_signals(
        self,
        account_ids: list[int],
    ) -> dict[int, dict[str, Any]]:
        if not account_ids:
            return {}
        unique_ids = list(dict.fromkeys(int(aid) for aid in account_ids))
        out: dict[int, dict[str, Any]] = {
            aid: {
                "last_degraded_at": None,
                "degraded_count": 0,
                "last_probe_502_at": None,
                "probe_502_count": 0,
                "last_503_at": None,
                "count_503": 0,
            }
            for aid in unique_ids
        }
        placeholders = ",".join("?" for _ in unique_ids)
        sql = f"""
            SELECT
                account_id,
                MAX(CASE WHEN status = 'degraded' THEN created_at END) AS last_degraded_at,
                SUM(CASE WHEN status = 'degraded' THEN 1 ELSE 0 END) AS degraded_count,
                MAX(CASE WHEN http_status = 502 THEN created_at END) AS last_probe_502_at,
                SUM(CASE WHEN http_status = 502 THEN 1 ELSE 0 END) AS probe_502_count,
                MAX(CASE WHEN status = 'upstream_503' OR http_status IN (503, 529) THEN created_at END) AS last_503_at,
                SUM(CASE WHEN status = 'upstream_503' OR http_status IN (503, 529) THEN 1 ELSE 0 END) AS count_503
            FROM probe_question_results
            WHERE account_id IN ({placeholders})
              AND (
                  status = 'degraded'
                  OR http_status = 502
                  OR status = 'upstream_503'
                  OR http_status IN (503, 529)
              )
            GROUP BY account_id
        """
        async with self._lock:
            cursor = await self.conn.execute(sql, unique_ids)
            rows = await cursor.fetchall()

        for row in rows:
            aid = int(row["account_id"])
            out[aid] = {
                "last_degraded_at": row["last_degraded_at"],
                "degraded_count": int(row["degraded_count"] or 0),
                "last_probe_502_at": row["last_probe_502_at"],
                "probe_502_count": int(row["probe_502_count"] or 0),
                "last_503_at": row["last_503_at"],
                "count_503": int(row["count_503"] or 0),
            }
        return out

    async def get_account_history(
        self,
        account_id: int,
        limit: int = 100,
        question_id: Optional[str] = None,
    ) -> dict[str, Any]:
        safe_limit = max(1, min(int(limit), 500))
        async with self._lock:
            runs_cur = await self.conn.execute(
                """
                SELECT * FROM probe_runs
                WHERE account_id = ?
                ORDER BY created_at DESC, id DESC
                LIMIT ?
                """,
                (int(account_id), safe_limit),
            )
            runs = [dict(r) for r in await runs_cur.fetchall()]

            if question_id:
                q_cur = await self.conn.execute(
                    """
                    SELECT * FROM probe_question_results
                    WHERE account_id = ? AND question_id = ?
                    ORDER BY created_at DESC, id DESC
                    LIMIT ?
                    """,
                    (int(account_id), question_id, safe_limit),
                )
            else:
                q_cur = await self.conn.execute(
                    """
                    SELECT * FROM probe_question_results
                    WHERE account_id = ?
                    ORDER BY created_at DESC, id DESC
                    LIMIT ?
                    """,
                    (int(account_id), safe_limit * 2),
                )
            question_results = [dict(r) for r in await q_cur.fetchall()]

        transitions = await self.get_state_timeline(account_id, limit=50)
        return {
            "runs": runs,
            "question_results": question_results,
            "state_transitions": transitions,
        }

    # ------------------------------------------------------------------
    # State Transitions (Timeline)
    # ------------------------------------------------------------------
    async def record_state_transition(
        self,
        account_id: int,
        from_state: Optional[str],
        to_state: str,
        reason: str = "",
        at: Optional[datetime] = None,
    ) -> None:
        ts = to_iso(at) or utc_now_iso()
        async with self._lock:
            cur = await self.conn.execute(
                """
                SELECT id, to_state FROM account_state_transitions
                WHERE account_id = ? AND ended_at IS NULL
                ORDER BY id DESC LIMIT 1
                """,
                (int(account_id),),
            )
            active = await cur.fetchone()
            if active is not None and active["to_state"] == to_state:
                return
            await self.conn.execute(
                """
                UPDATE account_state_transitions
                SET ended_at = ?
                WHERE account_id = ? AND ended_at IS NULL
                """,
                (ts, int(account_id)),
            )
            await self.conn.execute(
                """
                INSERT INTO account_state_transitions (
                    account_id, from_state, to_state, reason, started_at, ended_at
                ) VALUES (?, ?, ?, ?, ?, NULL)
                """,
                (int(account_id), from_state, to_state, reason or "", ts),
            )
            await self.conn.commit()

    def _format_transition_row(self, row: aiosqlite.Row, now_dt: datetime) -> dict[str, Any]:
        started_dt = parse_iso(row["started_at"])
        ended_dt = parse_iso(row["ended_at"])
        if started_dt is None:
            duration = 0
        else:
            ref_end = ended_dt or now_dt
            duration = max(0, int((ref_end - started_dt).total_seconds()))
        return {
            "state": row["to_state"],
            "from_state": row["from_state"],
            "reason": row["reason"] or "",
            "started_at": row["started_at"],
            "ended_at": row["ended_at"],
            "duration_seconds": duration,
        }

    async def get_state_timeline(
        self,
        account_id: int,
        limit: int = 10,
        now: Optional[datetime] = None,
    ) -> list[dict[str, Any]]:
        now_dt = now or utc_now()
        async with self._lock:
            cur = await self.conn.execute(
                """
                SELECT id, from_state, to_state, reason, started_at, ended_at
                FROM account_state_transitions
                WHERE account_id = ?
                ORDER BY started_at DESC, id DESC
                LIMIT ?
                """,
                (int(account_id), int(limit)),
            )
            rows = list(await cur.fetchall())
        rows.reverse()
        return [self._format_transition_row(r, now_dt) for r in rows]

    async def get_state_timelines_batch(
        self,
        account_ids: list[int],
        limit: int = 10,
        now: Optional[datetime] = None,
    ) -> dict[int, list[dict[str, Any]]]:
        if not account_ids:
            return {}
        now_dt = now or utc_now()
        placeholders = ",".join("?" for _ in account_ids)
        params: list[Any] = [int(aid) for aid in account_ids] + [int(limit)]
        sql = f"""
            SELECT account_id, id, from_state, to_state, reason, started_at, ended_at
            FROM (
                SELECT
                    account_id, id, from_state, to_state, reason, started_at, ended_at,
                    ROW_NUMBER() OVER (
                        PARTITION BY account_id
                        ORDER BY started_at DESC, id DESC
                    ) AS rn
                FROM account_state_transitions
                WHERE account_id IN ({placeholders})
            ) ranked
            WHERE rn <= ?
            ORDER BY account_id ASC, started_at ASC, id ASC
        """
        async with self._lock:
            cur = await self.conn.execute(sql, params)
            rows = await cur.fetchall()

        out: dict[int, list[dict[str, Any]]] = {int(aid): [] for aid in account_ids}
        for row in rows:
            out.setdefault(int(row["account_id"]), []).append(self._format_transition_row(row, now_dt))
        return out

    # ------------------------------------------------------------------
    # Error / 503 Statistics
    # ------------------------------------------------------------------
    async def get_error_stats(self, hours: int = 24, now: Optional[datetime] = None) -> dict[str, Any]:
        safe_hours = max(1, min(int(hours), 24 * 30))
        now_dt = now or utc_now()
        since_dt = now_dt - timedelta(hours=safe_hours)
        since_iso = to_iso(since_dt) or ""

        async with self._lock:
            cur = await self.conn.execute(
                """
                SELECT
                    pqr.id, pqr.run_id, pqr.account_id, pr.account_name,
                    pqr.question_id, pqr.question_name, pqr.status, pqr.http_status,
                    pqr.latency_ms, pqr.reason, pqr.error_detail, pqr.model_used,
                    pqr.proxy_used, pqr.created_at
                FROM probe_question_results pqr
                LEFT JOIN probe_runs pr ON pr.id = pqr.run_id
                WHERE pqr.created_at >= ?
                ORDER BY pqr.created_at DESC, pqr.id DESC
                """,
                (since_iso,),
            )
            rows = [dict(r) for r in await cur.fetchall()]

        total_probes = len(rows)
        summary = {
            "total_probes": total_probes,
            "total_errors": 0,
            "count_503": 0,
            "count_429": 0,
            "count_401": 0,
            "count_403": 0,
            "count_5xx": 0,
            "count_timeout": 0,
            "count_other": 0,
            "error_rate": 0.0,
        }

        # Pre-seed hourly buckets
        bucket_map: dict[str, dict[str, Any]] = {}
        start_hour = since_dt.replace(minute=0, second=0, microsecond=0)
        end_hour = now_dt.replace(minute=0, second=0, microsecond=0)
        cursor_hour = start_hour
        while cursor_hour <= end_hour:
            hk = to_iso(cursor_hour) or ""
            bucket_map[hk] = {
                "hour": hk,
                "total": 0,
                "errors": 0,
                "error_503": 0,
                "error_429": 0,
                "error_401": 0,
                "error_403": 0,
                "error_5xx": 0,
                "timeout": 0,
                "other_error": 0,
            }
            cursor_hour += timedelta(hours=1)

        by_account_map: dict[int, dict[str, Any]] = {}
        recent_errors: list[dict[str, Any]] = []

        for r in rows:
            dt = parse_iso(r["created_at"]) or now_dt
            hk = to_iso(dt.replace(minute=0, second=0, microsecond=0)) or ""
            bucket = bucket_map.setdefault(
                hk,
                {
                    "hour": hk,
                    "total": 0,
                    "errors": 0,
                    "error_503": 0,
                    "error_429": 0,
                    "error_401": 0,
                    "error_403": 0,
                    "error_5xx": 0,
                    "timeout": 0,
                    "other_error": 0,
                },
            )
            bucket["total"] += 1

            status = str(r["status"] or "")
            http_status = r["http_status"]
            detail_lower = f"{r.get('reason') or ''} {r.get('error_detail') or ''}".lower()
            is_timeout = "timeout" in detail_lower or "timed out" in detail_lower or "超时" in detail_lower
            is_err = status in ("error", "rate_limited", "upstream_503") or (
                http_status is not None and int(http_status) >= 400
            )
            if not is_err:
                continue

            summary["total_errors"] += 1
            bucket["errors"] += 1

            aid = int(r["account_id"])
            acc_stat = by_account_map.setdefault(
                aid,
                {
                    "account_id": aid,
                    "account_name": r.get("account_name") or f"#{aid}",
                    "total_errors": 0,
                    "count_503": 0,
                    "count_429": 0,
                    "count_401": 0,
                    "count_403": 0,
                    "count_5xx": 0,
                    "count_timeout": 0,
                    "last_error_at": r["created_at"],
                },
            )
            acc_stat["total_errors"] += 1

            code = int(http_status) if http_status is not None else None
            classified = False
            is_sse_overload_503 = (
                status != "rate_limited"
                and code in (None, 0, 200, 500, 502, 529)
                and any(
                    k in detail_lower
                    for k in (
                        "servers are currently overloaded",
                        "server_is_overloaded",
                        "overloaded_error",
                        "engine_overloaded",
                        "currently overloaded",
                        "service_unavailable",
                        "service unavailable",
                        "temporarily unavailable",
                        "upstream_503",
                    )
                )
            )
            if code in (503, 529) or status == "upstream_503" or is_sse_overload_503:
                summary["count_503"] += 1
                summary["count_5xx"] += 1
                bucket["error_503"] += 1
                bucket["error_5xx"] += 1
                acc_stat["count_503"] += 1
                acc_stat["count_5xx"] += 1
                classified = True
            elif code == 429 or status == "rate_limited":
                summary["count_429"] += 1
                bucket["error_429"] += 1
                acc_stat["count_429"] += 1
                classified = True
            elif code == 401:
                summary["count_401"] += 1
                bucket["error_401"] += 1
                acc_stat["count_401"] += 1
                classified = True
            elif code == 403:
                summary["count_403"] += 1
                bucket["error_403"] += 1
                acc_stat["count_403"] += 1
                classified = True
            elif code is not None and 500 <= code < 600:
                summary["count_5xx"] += 1
                bucket["error_5xx"] += 1
                acc_stat["count_5xx"] += 1
                classified = True

            if is_timeout:
                summary["count_timeout"] += 1
                bucket["timeout"] += 1
                acc_stat["count_timeout"] += 1
                classified = True

            if not classified:
                summary["count_other"] += 1
                bucket["other_error"] += 1

            if len(recent_errors) < 100:
                recent_errors.append(
                    {
                        "id": int(r["id"]),
                        "run_id": int(r["run_id"]),
                        "account_id": aid,
                        "account_name": r.get("account_name") or f"#{aid}",
                        "question_id": r["question_id"],
                        "question_name": r.get("question_name") or r["question_id"],
                        "status": status,
                        "http_status": code,
                        "latency_ms": int(r.get("latency_ms") or 0),
                        "reason": r.get("reason") or "",
                        "error_detail": r.get("error_detail") or "",
                        "model_used": r.get("model_used") or "",
                        "proxy_used": r.get("proxy_used") or "",
                        "created_at": r["created_at"],
                    }
                )

        if total_probes > 0:
            summary["error_rate"] = round(summary["total_errors"] / total_probes * 100.0, 2)

        hourly_trend = [bucket_map[k] for k in sorted(bucket_map.keys())]
        by_account = sorted(
            by_account_map.values(),
            key=lambda x: (-x["count_503"], -x["total_errors"], x["account_id"]),
        )
        return {
            "hours": safe_hours,
            "since": since_iso,
            "summary": summary,
            "hourly_trend": hourly_trend,
            "by_account": by_account,
            "recent_errors": recent_errors,
        }

    # ------------------------------------------------------------------
    # Plugin Logs
    # ------------------------------------------------------------------
    async def add_log(
        self,
        level: str,
        category: str,
        message: str,
        *,
        account_id: Optional[int] = None,
        account_name: Optional[str] = None,
        details: Optional[dict[str, Any]] = None,
        created_at: Optional[str] = None,
    ) -> int:
        ts = created_at or utc_now_iso()
        details_json = json.dumps(details, ensure_ascii=False) if details is not None else None
        async with self._lock:
            cur = await self.conn.execute(
                """
                INSERT INTO plugin_logs (
                    level, category, account_id, account_name, message, details_json, created_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?)
                """,
                (
                    level.upper(),
                    category,
                    int(account_id) if account_id is not None else None,
                    account_name,
                    message,
                    details_json,
                    ts,
                ),
            )
            await self.conn.commit()
            return int(cur.lastrowid)

    async def get_logs(
        self,
        *,
        limit: int = 200,
        level: Optional[str] = None,
        category: Optional[str] = None,
        account_id: Optional[int] = None,
    ) -> dict[str, Any]:
        safe_limit = max(1, min(int(limit), 1000))
        clauses: list[str] = []
        params: list[Any] = []
        if level:
            lvl = level.strip().upper()
            if lvl in ("WARN", "WARNING"):
                clauses.append("UPPER(level) IN ('WARN', 'WARNING')")
            else:
                clauses.append("UPPER(level) = ?")
                params.append(lvl)
        if category:
            clauses.append("category = ?")
            params.append(category.strip())
        if account_id is not None:
            clauses.append("account_id = ?")
            params.append(int(account_id))

        where_sql = f"WHERE {' AND '.join(clauses)}" if clauses else ""
        async with self._lock:
            count_cur = await self.conn.execute(f"SELECT COUNT(*) AS cnt FROM plugin_logs {where_sql}", params)
            total = int((await count_cur.fetchone())["cnt"])
            cur = await self.conn.execute(
                f"""
                SELECT id, level, category, account_id, account_name, message, details_json, created_at
                FROM plugin_logs
                {where_sql}
                ORDER BY created_at DESC, id DESC
                LIMIT ?
                """,
                params + [safe_limit],
            )
            rows = await cur.fetchall()

        items: list[dict[str, Any]] = []
        for r in rows:
            details: Any = None
            if r["details_json"]:
                try:
                    details = json.loads(r["details_json"])
                except json.JSONDecodeError:
                    details = r["details_json"]
            items.append(
                {
                    "id": int(r["id"]),
                    "level": r["level"],
                    "category": r["category"],
                    "account_id": r["account_id"],
                    "account_name": r["account_name"] or "",
                    "message": r["message"],
                    "details": details,
                    "created_at": r["created_at"],
                }
            )
        return {"items": items, "total": total}
