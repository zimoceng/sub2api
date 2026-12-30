from __future__ import annotations

import asyncio
import logging
import math
from datetime import datetime, timedelta, timezone
from typing import Any, Optional

from .database import Database
from .sub2api_client import Sub2APIClient
from .utils import parse_iso, to_iso, utc_now

logger = logging.getLogger(__name__)

_BLOCKED_HEALTH_STATES = frozenset(
    {"quarantined", "minor_degraded", "degraded", "manual_hold", "recovering"}
)
_MANUAL_SNOOZE_FALLBACK_MINUTES = 30


def _ensure_utc(dt: Optional[datetime]) -> datetime:
    if dt is None:
        return utc_now()
    if dt.tzinfo is None:
        return dt.replace(tzinfo=timezone.utc)
    return dt.astimezone(timezone.utc)


def _first_not_none(*values: Any) -> Any:
    for v in values:
        if v is not None and v != "":
            return v
    return None


def _first_float(*values: Any) -> Optional[float]:
    for v in values:
        if v is None or v == "" or isinstance(v, bool):
            continue
        try:
            return float(v)
        except (TypeError, ValueError):
            continue
    return None


def extract_quota_snapshot(
    account: dict[str, Any],
    now: Optional[datetime] = None,
    usage: Optional[dict[str, Any]] = None,
) -> dict[str, Any]:
    """Parse 5h and 7d Codex quota usage from account['extra'] (and optional usage dict) with stale-window guard."""
    now_dt = _ensure_utc(now)
    extra = account.get("extra") if isinstance(account.get("extra"), dict) else {}
    u = usage if isinstance(usage, dict) else {}

    five_h_obj = (
        u.get("five_hour")
        or u.get("window_5h")
        or u.get("primary_window")
        or u.get("primary")
        or {}
    )
    if not isinstance(five_h_obj, dict):
        five_h_obj = {}

    seven_d_obj = (
        u.get("seven_day")
        or u.get("window_7d")
        or u.get("secondary_window")
        or u.get("secondary")
        or {}
    )
    if not isinstance(seven_d_obj, dict):
        seven_d_obj = {}

    usage_updated_at = parse_iso(
        _first_not_none(
            u.get("updated_at"),
            extra.get("codex_usage_updated_at"),
            extra.get("usage_updated_at"),
        )
    )

    pct_5h = _first_float(
        five_h_obj.get("used_percentage"),
        five_h_obj.get("used_percent"),
        five_h_obj.get("utilization"),
        u.get("five_hour_pct"),
        u.get("codex_5h_used_percent"),
        u.get("codex_primary_used_percent"),
        extra.get("codex_5h_used_percent"),
        extra.get("codex_primary_used_percent"),
    )
    reset_5h_sec = _first_float(
        five_h_obj.get("reset_after_seconds"),
        u.get("codex_5h_reset_after_seconds"),
        u.get("codex_primary_reset_after_seconds"),
        extra.get("codex_5h_reset_after_seconds"),
        extra.get("codex_primary_reset_after_seconds"),
    )
    reset_5h_at = parse_iso(
        _first_not_none(
            five_h_obj.get("reset_at"),
            five_h_obj.get("resets_at"),
            u.get("five_hour_reset_at"),
            u.get("codex_5h_reset_at"),
            extra.get("codex_5h_reset_at"),
            extra.get("codex_primary_reset_at"),
        )
    )
    if reset_5h_at is None and usage_updated_at is not None and reset_5h_sec is not None:
        reset_5h_at = usage_updated_at + timedelta(seconds=max(0.0, reset_5h_sec))

    pct_7d = _first_float(
        seven_d_obj.get("used_percentage"),
        seven_d_obj.get("used_percent"),
        seven_d_obj.get("utilization"),
        u.get("seven_day_pct"),
        u.get("codex_7d_used_percent"),
        u.get("codex_secondary_used_percent"),
        extra.get("codex_7d_used_percent"),
        extra.get("codex_secondary_used_percent"),
    )
    reset_7d_sec = _first_float(
        seven_d_obj.get("reset_after_seconds"),
        u.get("codex_7d_reset_after_seconds"),
        u.get("codex_secondary_reset_after_seconds"),
        extra.get("codex_7d_reset_after_seconds"),
        extra.get("codex_secondary_reset_after_seconds"),
    )
    reset_7d_at = parse_iso(
        _first_not_none(
            seven_d_obj.get("reset_at"),
            seven_d_obj.get("resets_at"),
            u.get("seven_day_reset_at"),
            u.get("codex_7d_reset_at"),
            extra.get("codex_7d_reset_at"),
            extra.get("codex_secondary_reset_at"),
        )
    )
    if reset_7d_at is None and usage_updated_at is not None and reset_7d_sec is not None:
        reset_7d_at = usage_updated_at + timedelta(seconds=max(0.0, reset_7d_sec))

    # Stale-window guard for 5h
    if pct_5h is None:
        is_5h_active = False
        effective_5h_pct: Optional[float] = None
    elif reset_5h_at is not None:
        if reset_5h_at <= now_dt:
            is_5h_active = False
            effective_5h_pct = 0.0
        else:
            is_5h_active = True
            effective_5h_pct = pct_5h
    elif usage_updated_at is not None and (now_dt - usage_updated_at) >= timedelta(hours=5):
        is_5h_active = False
        effective_5h_pct = 0.0
    else:
        is_5h_active = True
        effective_5h_pct = pct_5h

    # Stale-window guard for 7d
    if pct_7d is None:
        is_7d_active = False
        effective_7d_pct: Optional[float] = None
    elif reset_7d_at is not None:
        if reset_7d_at <= now_dt:
            is_7d_active = False
            effective_7d_pct = 0.0
        else:
            is_7d_active = True
            effective_7d_pct = pct_7d
    elif usage_updated_at is not None and (now_dt - usage_updated_at) >= timedelta(days=7):
        is_7d_active = False
        effective_7d_pct = 0.0
    else:
        is_7d_active = True
        effective_7d_pct = pct_7d

    rate_limit_reset_at = parse_iso(
        _first_not_none(
            account.get("rate_limit_reset_at"),
            extra.get("rate_limit_reset_at"),
            extra.get("codex_rate_limit_reset_at"),
        )
    )

    return {
        "pct_5h": pct_5h,
        "effective_5h_pct": effective_5h_pct,
        "reset_5h_sec": reset_5h_sec,
        "reset_5h_at": reset_5h_at,
        "is_5h_active": is_5h_active,
        "pct_7d": pct_7d,
        "effective_7d_pct": effective_7d_pct,
        "reset_7d_sec": reset_7d_sec,
        "reset_7d_at": reset_7d_at,
        "is_7d_active": is_7d_active,
        "rate_limit_reset_at": rate_limit_reset_at,
        "usage_updated_at": usage_updated_at,
    }


def _parse_optional_threshold(raw: Any, default_val: Optional[float]) -> Optional[float]:
    if raw is None or isinstance(raw, bool):
        return default_val
    try:
        num = float(raw)
    except (TypeError, ValueError):
        return default_val
    if not math.isfinite(num):
        return default_val
    if num <= 0:
        return None
    return num


def _evaluate_quota_thresholds(
    account: dict[str, Any],
    *,
    threshold_5h: Optional[float],
    threshold_7d: Optional[float],
    only_oauth_openai: bool,
    resume_buffer_sec: int,
    now_dt: datetime,
    allow_fresh_snapshot_without_reset: bool = True,
) -> Optional[dict[str, Any]]:
    snap = extract_quota_snapshot(account, now=now_dt)

    rl_reset_at: Optional[datetime] = snap.get("rate_limit_reset_at")
    hit_rl = bool(rl_reset_at is not None and rl_reset_at > now_dt)

    hit_5h = False
    hit_7d = False
    eff_5h: Optional[float] = None
    eff_7d: Optional[float] = None
    reset_5h_at: Optional[datetime] = None
    reset_7d_at: Optional[datetime] = None
    usage_updated_at: Optional[datetime] = snap.get("usage_updated_at")

    plat = str(account.get("platform") or "").strip().lower()
    acc_type = str(account.get("type") or "").strip().lower()
    if (not only_oauth_openai) or (plat == "openai" and acc_type == "oauth"):
        eff_5h = snap.get("effective_5h_pct")
        reset_5h_at = snap.get("reset_5h_at")
        if threshold_5h is not None and snap.get("is_5h_active") and eff_5h is not None and eff_5h >= threshold_5h:
            if reset_5h_at is not None and reset_5h_at > now_dt:
                hit_5h = True
            elif (
                allow_fresh_snapshot_without_reset
                and reset_5h_at is None
                and usage_updated_at is not None
                and timedelta(minutes=-5) <= (now_dt - usage_updated_at) < timedelta(hours=5)
            ):
                # Fresh usage snapshot without upstream reset timestamp: defer conservatively up to 30m
                reset_5h_at = min(usage_updated_at + timedelta(hours=5), now_dt + timedelta(minutes=30))
                if reset_5h_at <= now_dt:
                    reset_5h_at = now_dt + timedelta(minutes=5)
                hit_5h = True

        eff_7d = snap.get("effective_7d_pct")
        reset_7d_at = snap.get("reset_7d_at")
        if threshold_7d is not None and snap.get("is_7d_active") and eff_7d is not None and eff_7d >= threshold_7d:
            if reset_7d_at is not None and reset_7d_at > now_dt:
                hit_7d = True
            elif (
                allow_fresh_snapshot_without_reset
                and reset_7d_at is None
                and usage_updated_at is not None
                and timedelta(minutes=-5) <= (now_dt - usage_updated_at) < timedelta(days=7)
            ):
                reset_7d_at = min(usage_updated_at + timedelta(days=7), now_dt + timedelta(minutes=60))
                if reset_7d_at <= now_dt:
                    reset_7d_at = now_dt + timedelta(minutes=10)
                hit_7d = True

    if not (hit_rl or hit_5h or hit_7d):
        return None

    reasons: list[str] = []
    active_resets: list[datetime] = []
    if hit_rl and rl_reset_at is not None:
        reasons.append("rate_limit")
        active_resets.append(rl_reset_at)
    if hit_7d and reset_7d_at is not None:
        reasons.append("7d_quota")
        active_resets.append(reset_7d_at)
    if hit_5h and reset_5h_at is not None:
        reasons.append("5h_quota")
        active_resets.append(reset_5h_at)

    latest_reset_at = max(active_resets)
    return {
        "blocked": True,
        "reasons": reasons,
        "primary_reason": reasons[0],
        "reset_at": latest_reset_at,
        "resume_buffer_sec": resume_buffer_sec,
        "rate_limit_reset_at": rl_reset_at if hit_rl else None,
        "pct_5h": eff_5h if hit_5h else None,
        "threshold_5h": threshold_5h if hit_5h else None,
        "reset_5h_at": reset_5h_at if hit_5h else None,
        "pct_7d": eff_7d if hit_7d else None,
        "threshold_7d": threshold_7d if hit_7d else None,
        "reset_7d_at": reset_7d_at if hit_7d else None,
    }


def evaluate_probe_quota_guard(
    account: dict[str, Any],
    settings: dict[str, Any],
    now: Optional[datetime] = None,
) -> Optional[dict[str, Any]]:
    """Evaluate whether a scheduled/automatic probe should be skipped due to live rate-limit or high usage.

    Applies regardless of `schedulable` or `quota_guard_paused`:
    1. `rate_limit_reset_at > now` applies to any account whenever present.
    2. `5h` usage >= effective threshold AND future `reset_5h_at` (or fresh `usage_updated_at`).
    3. `7d` usage >= effective threshold AND future `reset_7d_at` (or fresh `usage_updated_at`).

    Stale percentages whose reset window already passed (or without a future reset timestamp / fresh `usage_updated_at`)
    NEVER block. Returns None if probe is allowed, or a structured dict describing the active block and reset timestamp.
    """
    now_dt = _ensure_utc(now)
    qg_cfg = settings.get("quota_guard") or {}
    qg_enabled = bool(qg_cfg.get("enabled", True))
    only_oauth_openai = bool(qg_cfg.get("only_oauth_openai", True))
    raw_buf = qg_cfg.get("resume_buffer_sec")
    try:
        resume_buffer_sec = max(0, int(raw_buf)) if raw_buf is not None and not isinstance(raw_buf, bool) else 60
    except (TypeError, ValueError):
        resume_buffer_sec = 60

    hu_enabled = bool(qg_cfg.get("high_usage_probe_skip_enabled", True))
    hu_5h = _parse_optional_threshold(qg_cfg.get("high_usage_skip_5h_percent"), 95.0) if hu_enabled else None
    hu_7d = _parse_optional_threshold(qg_cfg.get("high_usage_skip_7d_percent"), 95.0) if hu_enabled else None

    soft_5h = _parse_optional_threshold(qg_cfg.get("max_5h_percent"), 75.0) if qg_enabled else None
    soft_7d = _parse_optional_threshold(qg_cfg.get("max_7d_percent"), 90.0) if qg_enabled else None

    cands_5h = [t for t in (soft_5h, hu_5h) if t is not None]
    cands_7d = [t for t in (soft_7d, hu_7d) if t is not None]
    threshold_5h = min(cands_5h) if cands_5h else None
    threshold_7d = min(cands_7d) if cands_7d else None

    return _evaluate_quota_thresholds(
        account,
        threshold_5h=threshold_5h,
        threshold_7d=threshold_7d,
        only_oauth_openai=only_oauth_openai,
        resume_buffer_sec=resume_buffer_sec,
        now_dt=now_dt,
        allow_fresh_snapshot_without_reset=True,
    )


def evaluate_high_usage_skip(
    account: dict[str, Any],
    settings: dict[str, Any],
    now: Optional[datetime] = None,
    *,
    mode: str = "keepalive",
) -> Optional[dict[str, Any]]:
    """Evaluate high-usage / rate-limit skip specifically for quarantine keepalive or optional retest deferral."""
    now_dt = _ensure_utc(now)
    qg_cfg = settings.get("quota_guard") or {}
    only_oauth_openai = bool(qg_cfg.get("only_oauth_openai", True))
    raw_buf = qg_cfg.get("resume_buffer_sec")
    try:
        resume_buffer_sec = max(0, int(raw_buf)) if raw_buf is not None and not isinstance(raw_buf, bool) else 60
    except (TypeError, ValueError):
        resume_buffer_sec = 60

    hu_enabled = bool(qg_cfg.get("high_usage_probe_skip_enabled", True))
    hu_5h = _parse_optional_threshold(qg_cfg.get("high_usage_skip_5h_percent"), 95.0) if hu_enabled else None
    hu_7d = _parse_optional_threshold(qg_cfg.get("high_usage_skip_7d_percent"), 95.0) if hu_enabled else None

    if mode == "retest":
        if not bool(qg_cfg.get("high_usage_defer_retest", False)):
            return None
        return _evaluate_quota_thresholds(
            account,
            threshold_5h=hu_5h,
            threshold_7d=hu_7d,
            only_oauth_openai=only_oauth_openai,
            resume_buffer_sec=resume_buffer_sec,
            now_dt=now_dt,
            allow_fresh_snapshot_without_reset=True,
        )

    # mode == "keepalive"
    if not bool(qg_cfg.get("high_usage_skip_keepalive", True)):
        # Even when high-usage pct skip is opted out for keepalive, NEVER send keepalive into active rate-limit
        return _evaluate_quota_thresholds(
            account,
            threshold_5h=None,
            threshold_7d=None,
            only_oauth_openai=only_oauth_openai,
            resume_buffer_sec=resume_buffer_sec,
            now_dt=now_dt,
            allow_fresh_snapshot_without_reset=False,
        )
    return evaluate_probe_quota_guard(account, settings, now=now_dt)


class QuotaGuardService:
    """Orthogonal 5h/7d soft-limit auto-pause and auto-resume guard to avoid hitting upstream 429s."""

    def __init__(self, db: Database, sub2api: Sub2APIClient) -> None:
        self.db = db
        self.sub2api = sub2api
        self._running = False
        self._loop_task: Optional[asyncio.Task[None]] = None
        self._tick_lock = asyncio.Lock()
        # In-memory snooze map: account_id -> UTC datetime until which re-pausing is suppressed
        self._snooze_until: dict[int, datetime] = {}

    async def start(self) -> None:
        if self._running:
            return
        self._running = True
        self._loop_task = asyncio.create_task(self._run_loop(), name="quota-guard-loop")
        logger.info("QuotaGuardService started")

    async def stop(self) -> None:
        self._running = False
        if self._loop_task is not None:
            self._loop_task.cancel()
            try:
                await self._loop_task
            except asyncio.CancelledError:
                pass
            self._loop_task = None
        logger.info("QuotaGuardService stopped")

    async def _run_loop(self) -> None:
        while self._running:
            poll_sec = 30
            try:
                settings = await self.db.get_all_settings()
                qg = settings.get("quota_guard") or {}
                poll_sec = max(10, min(300, int(qg.get("poll_interval_sec") or 30)))
                if bool(qg.get("enabled", True)):
                    await self.tick()
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                logger.exception("QuotaGuardService loop tick error: %s", exc)
            await asyncio.sleep(float(poll_sec))

    def is_snoozed(self, account_id: int, now: Optional[datetime] = None) -> bool:
        aid = int(account_id)
        until = self._snooze_until.get(aid)
        if until is None:
            return False
        now_dt = _ensure_utc(now)
        if now_dt >= until:
            self._snooze_until.pop(aid, None)
            return False
        return True

    def _compute_snooze_until(self, state: Optional[dict[str, Any]], now_dt: datetime) -> datetime:
        saved_resume = parse_iso((state or {}).get("quota_guard_resume_at"))
        if saved_resume is not None and saved_resume > now_dt:
            return saved_resume
        return now_dt + timedelta(minutes=_MANUAL_SNOOZE_FALLBACK_MINUTES)

    async def clear_and_snooze_on_manual_enable(
        self,
        account_id: int,
        state: Optional[dict[str, Any]] = None,
        *,
        now: Optional[datetime] = None,
    ) -> dict[str, Any]:
        """Clear quota_guard_* state and snooze re-trigger after admin manually enables schedulable."""
        aid = int(account_id)
        now_dt = _ensure_utc(now)
        now_iso = to_iso(now_dt) or ""
        cur_state = state if state is not None else await self.db.ensure_account_state(aid)
        snooze_until = self._compute_snooze_until(cur_state, now_dt)
        self._snooze_until[aid] = snooze_until

        updated = await self.db.update_account_state(
            aid,
            quota_guard_paused=0,
            quota_guard_type=None,
            quota_guard_reason=None,
            quota_guard_paused_at=None,
            quota_guard_resume_at=None,
            quota_guard_triggered_percent=None,
        )
        await self.db.add_log(
            "INFO",
            "quota_guard",
            f"管理员手动开启接单，已同步解除额度软上限休眠（暂缓重复触发至 {to_iso(snooze_until)}）",
            account_id=aid,
            details={"snooze_until": to_iso(snooze_until), "source": "manual_schedulable_toggle"},
            created_at=now_iso,
        )
        return updated

    async def manual_release_quota_guard(
        self,
        account_id: int,
        *,
        enable_schedulable: bool = True,
        now: Optional[datetime] = None,
    ) -> dict[str, Any]:
        """Manually release an account from quota_guard pause and snooze re-trigger for the current window."""
        aid = int(account_id)
        now_dt = _ensure_utc(now)
        now_iso = to_iso(now_dt) or ""
        cur_state = await self.db.ensure_account_state(aid)
        health_state = str(cur_state.get("health_state") or "unknown").strip().lower()

        snooze_until = self._compute_snooze_until(cur_state, now_dt)
        self._snooze_until[aid] = snooze_until

        enabled_sched = False
        blocked_by_health = health_state in _BLOCKED_HEALTH_STATES
        if enable_schedulable and not blocked_by_health:
            await self.sub2api.set_schedulable(aid, True)
            enabled_sched = True

        updated = await self.db.update_account_state(
            aid,
            quota_guard_paused=0,
            quota_guard_type=None,
            quota_guard_reason=None,
            quota_guard_paused_at=None,
            quota_guard_resume_at=None,
            quota_guard_triggered_percent=None,
        )

        acc_name = str(((cur_state.get("cached_account") or {}).get("name")) or f"#{aid}")
        action_note = (
            "已恢复接单"
            if enabled_sched
            else (f"账号处于 {health_state} 状态，保持停单" if blocked_by_health else "保持停单")
        )
        await self.db.add_log(
            "INFO",
            "quota_guard",
            f"管理员手动解除额度软上限休眠（{action_note}，暂缓重复触发至 {to_iso(snooze_until)}）",
            account_id=aid,
            account_name=acc_name,
            details={
                "enable_schedulable": enable_schedulable,
                "schedulable_enabled": enabled_sched,
                "health_state": health_state,
                "snooze_until": to_iso(snooze_until),
            },
            created_at=now_iso,
        )
        return {
            "state": updated,
            "schedulable_enabled": enabled_sched,
            "snooze_until": to_iso(snooze_until),
        }

    async def tick(self, now: Optional[datetime] = None) -> dict[str, Any]:
        async with self._tick_lock:
            return await self._tick_unlocked(now=now)

    async def _tick_unlocked(self, now: Optional[datetime] = None) -> dict[str, Any]:
        now_dt = _ensure_utc(now)
        now_iso = to_iso(now_dt) or ""

        settings = await self.db.get_all_settings()
        qg = settings.get("quota_guard") or {}
        if not bool(qg.get("enabled", True)):
            return {"skipped": True, "paused": 0, "resumed": 0, "cleared": 0, "transitioned": 0}
        if not self.sub2api.admin_api_key:
            return {"skipped": True, "paused": 0, "resumed": 0, "cleared": 0, "transitioned": 0}

        try:
            accounts = await self.sub2api.list_all_accounts()
        except Exception as exc:
            logger.debug("QuotaGuard tick skipped (Sub2API unreachable): %s", exc)
            return {"skipped": True, "paused": 0, "resumed": 0, "cleared": 0, "transitioned": 0}

        states = await self.db.get_all_account_states()

        max_5h = int(qg.get("max_5h_percent") if qg.get("max_5h_percent") is not None else 85)
        max_7d = int(qg.get("max_7d_percent") if qg.get("max_7d_percent") is not None else 92)
        resume_buffer_sec = max(0, int(qg.get("resume_buffer_sec") if qg.get("resume_buffer_sec") is not None else 60))
        resume_below_5h = int(
            qg.get("resume_below_5h_percent") if qg.get("resume_below_5h_percent") is not None else 20
        )
        resume_below_7d = int(
            qg.get("resume_below_7d_percent") if qg.get("resume_below_7d_percent") is not None else 85
        )
        only_oauth_openai = bool(qg.get("only_oauth_openai", True))
        exclude_ids: set[int] = set()
        for raw_id in qg.get("exclude_account_ids") or []:
            try:
                exclude_ids.add(int(raw_id))
            except (TypeError, ValueError):
                continue

        buffer_delta = timedelta(seconds=resume_buffer_sec)
        paused_cnt = 0
        resumed_cnt = 0
        cleared_cnt = 0
        transitioned_cnt = 0

        for acc in accounts:
            if not isinstance(acc, dict) or acc.get("id") is None:
                continue
            aid = int(acc["id"])
            acc_name = str(acc.get("name") or f"#{aid}")
            acc_status = str(acc.get("status") or "active").strip().lower()
            if acc_status in ("disabled", "deleted"):
                continue

            if only_oauth_openai:
                plat = str(acc.get("platform") or "").strip().lower()
                acc_type = str(acc.get("type") or "").strip().lower()
                if plat != "openai" or acc_type != "oauth":
                    continue

            if aid in exclude_ids:
                continue

            st = states.get(aid) or {}
            health_state = str(st.get("health_state") or "unknown").strip().lower()
            is_qg_paused = bool(st.get("quota_guard_paused"))
            snap = extract_quota_snapshot(acc, now=now_dt)

            hit_7d = (
                max_7d > 0
                and snap["is_7d_active"]
                and snap["effective_7d_pct"] is not None
                and snap["effective_7d_pct"] >= max_7d
            )
            hit_5h = (
                max_5h > 0
                and snap["is_5h_active"]
                and snap["effective_5h_pct"] is not None
                and snap["effective_5h_pct"] >= max_5h
            )

            # ----------------------------------------------------------
            # Case 1: Account currently paused by QuotaGuard
            # ----------------------------------------------------------
            if is_qg_paused:
                if health_state in _BLOCKED_HEALTH_STATES:
                    await self.db.update_account_state(
                        aid,
                        quota_guard_paused=0,
                        quota_guard_type=None,
                        quota_guard_reason=None,
                        quota_guard_paused_at=None,
                        quota_guard_resume_at=None,
                        quota_guard_triggered_percent=None,
                    )
                    await self.db.add_log(
                        "INFO",
                        "quota_guard",
                        f"账号处于 {health_state} 隔离状态，清除额度休眠标记并交由健康状态机接管（不自动开启接单）",
                        account_id=aid,
                        account_name=acc_name,
                        details={"health_state": health_state},
                        created_at=now_iso,
                    )
                    cleared_cnt += 1
                    continue

                if hit_7d:
                    pct_7d = float(snap["effective_7d_pct"])
                    target_resume = (
                        snap["reset_7d_at"] + buffer_delta
                        if snap["reset_7d_at"] is not None
                        else (parse_iso(st.get("quota_guard_resume_at")) or (now_dt + timedelta(hours=24)))
                    )
                    target_resume_iso = to_iso(target_resume)
                    if acc.get("schedulable") is True:
                        try:
                            await self.sub2api.set_schedulable(aid, False)
                        except Exception as exc:
                            logger.warning("QuotaGuard failed to enforce schedulable=False (7d) for %s: %s", aid, exc)

                    prev_type = str(st.get("quota_guard_type") or "")
                    reason_7d = f"7d 额度达 {pct_7d:.1f}% (>= {max_7d}%)，自动休眠防撞 429"
                    if prev_type != "7d" or st.get("quota_guard_resume_at") != target_resume_iso:
                        await self.db.update_account_state(
                            aid,
                            quota_guard_paused=1,
                            quota_guard_type="7d",
                            quota_guard_reason=reason_7d,
                            quota_guard_resume_at=target_resume_iso,
                            quota_guard_triggered_percent=pct_7d,
                        )
                        if prev_type != "7d":
                            transitioned_cnt += 1
                            await self.db.add_log(
                                "WARNING",
                                "quota_guard",
                                f"5h 窗口结束但 7d 额度仍超限 ({pct_7d:.1f}% >= {max_7d}%)，切换为 7d 休眠至 {target_resume_iso}",
                                account_id=aid,
                                account_name=acc_name,
                                details={
                                    "from_type": prev_type,
                                    "to_type": "7d",
                                    "pct_7d": pct_7d,
                                    "max_7d_percent": max_7d,
                                    "resume_at": target_resume_iso,
                                },
                                created_at=now_iso,
                            )
                    continue

                if hit_5h:
                    pct_5h = float(snap["effective_5h_pct"])
                    target_resume = (
                        snap["reset_5h_at"] + buffer_delta
                        if snap["reset_5h_at"] is not None
                        else (parse_iso(st.get("quota_guard_resume_at")) or (now_dt + timedelta(hours=5)))
                    )
                    target_resume_iso = to_iso(target_resume)
                    if acc.get("schedulable") is True:
                        try:
                            await self.sub2api.set_schedulable(aid, False)
                        except Exception as exc:
                            logger.warning("QuotaGuard failed to enforce schedulable=False (5h) for %s: %s", aid, exc)

                    prev_type = str(st.get("quota_guard_type") or "")
                    reason_5h = f"5h 额度达 {pct_5h:.1f}% (>= {max_5h}%)，自动休眠防撞 429"
                    if prev_type != "5h" or st.get("quota_guard_resume_at") != target_resume_iso:
                        await self.db.update_account_state(
                            aid,
                            quota_guard_paused=1,
                            quota_guard_type="5h",
                            quota_guard_reason=reason_5h,
                            quota_guard_resume_at=target_resume_iso,
                            quota_guard_triggered_percent=pct_5h,
                        )
                    continue

                # Neither 7d nor 5h currently hits threshold -> check resume conditions
                qg_type = str(st.get("quota_guard_type") or "5h").strip().lower()
                saved_resume_at = parse_iso(st.get("quota_guard_resume_at"))
                ready_to_resume = False

                if qg_type == "7d":
                    ready_to_resume = (
                        (saved_resume_at is not None and now_dt >= saved_resume_at)
                        or (
                            snap["is_7d_active"]
                            and snap["effective_7d_pct"] is not None
                            and snap["effective_7d_pct"] <= resume_below_7d
                        )
                        or (
                            (not snap["is_7d_active"])
                            and snap["reset_7d_at"] is not None
                            and now_dt >= (snap["reset_7d_at"] + buffer_delta)
                        )
                    )
                else:
                    ready_to_resume = (
                        (saved_resume_at is not None and now_dt >= saved_resume_at)
                        or (
                            snap["is_5h_active"]
                            and snap["effective_5h_pct"] is not None
                            and snap["effective_5h_pct"] <= resume_below_5h
                        )
                        or (
                            (not snap["is_5h_active"])
                            and snap["reset_5h_at"] is not None
                            and now_dt >= (snap["reset_5h_at"] + buffer_delta)
                        )
                    )

                if ready_to_resume:
                    try:
                        await self.sub2api.set_schedulable(aid, True)
                    except Exception as exc:
                        logger.error("QuotaGuard failed to resume schedulable for account %s: %s", aid, exc)
                        await self.db.add_log(
                            "ERROR",
                            "quota_guard",
                            f"额度窗口已重置但恢复接单失败: {exc}",
                            account_id=aid,
                            account_name=acc_name,
                            created_at=now_iso,
                        )
                        continue

                    await self.db.update_account_state(
                        aid,
                        quota_guard_paused=0,
                        quota_guard_type=None,
                        quota_guard_reason=None,
                        quota_guard_paused_at=None,
                        quota_guard_resume_at=None,
                        quota_guard_triggered_percent=None,
                    )
                    await self.db.add_log(
                        "INFO",
                        "quota_guard",
                        f"额度窗口已重置，自动恢复接单（原休眠类型: {qg_type}）",
                        account_id=aid,
                        account_name=acc_name,
                        details={
                            "previous_type": qg_type,
                            "pct_5h": snap["effective_5h_pct"],
                            "pct_7d": snap["effective_7d_pct"],
                        },
                        created_at=now_iso,
                    )
                    resumed_cnt += 1
                continue

            # ----------------------------------------------------------
            # Case 2: Account NOT currently paused by QuotaGuard
            # ----------------------------------------------------------
            # STRICT SAFETY: NEVER touch pre-paused accounts or health-isolated accounts!
            if acc.get("schedulable") is not True:
                continue
            if health_state in _BLOCKED_HEALTH_STATES:
                continue
            if self.is_snoozed(aid, now_dt):
                continue

            triggered_kind: Optional[str] = None
            triggered_pct: Optional[float] = None
            triggered_limit = 0
            reset_at: Optional[datetime] = None

            if hit_7d:
                triggered_kind = "7d"
                triggered_pct = float(snap["effective_7d_pct"])
                triggered_limit = max_7d
                reset_at = snap["reset_7d_at"]
            elif hit_5h:
                triggered_kind = "5h"
                triggered_pct = float(snap["effective_5h_pct"])
                triggered_limit = max_5h
                reset_at = snap["reset_5h_at"]

            if triggered_kind is None or triggered_pct is None:
                continue

            if reset_at is not None:
                resume_at = reset_at + buffer_delta
            else:
                resume_at = now_dt + timedelta(hours=5 if triggered_kind == "5h" else 24)
            resume_at_iso = to_iso(resume_at)

            try:
                await self.sub2api.set_schedulable(aid, False)
            except Exception as exc:
                logger.error("QuotaGuard failed to pause schedulable for account %s: %s", aid, exc)
                await self.db.add_log(
                    "ERROR",
                    "quota_guard",
                    f"触发 {triggered_kind} 额度软上限 ({triggered_pct:.1f}%) 但暂停接单失败: {exc}",
                    account_id=aid,
                    account_name=acc_name,
                    created_at=now_iso,
                )
                continue

            reason = f"{triggered_kind} 额度达 {triggered_pct:.1f}% (>= {triggered_limit}%)，自动休眠防撞 429"
            await self.db.update_account_state(
                aid,
                quota_guard_paused=1,
                quota_guard_type=triggered_kind,
                quota_guard_reason=reason,
                quota_guard_paused_at=now_iso,
                quota_guard_resume_at=resume_at_iso,
                quota_guard_triggered_percent=triggered_pct,
            )
            await self.db.add_log(
                "WARNING",
                "quota_guard",
                f"{reason}（预计 {resume_at_iso} 自动恢复接单）",
                account_id=aid,
                account_name=acc_name,
                details={
                    "type": triggered_kind,
                    "triggered_percent": triggered_pct,
                    "threshold_percent": triggered_limit,
                    "resume_at": resume_at_iso,
                    "reset_at": to_iso(reset_at),
                },
                created_at=now_iso,
            )
            paused_cnt += 1

        return {
            "skipped": False,
            "paused": paused_cnt,
            "resumed": resumed_cnt,
            "cleared": cleared_cnt,
            "transitioned": transitioned_cnt,
        }
