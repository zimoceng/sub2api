from __future__ import annotations

import asyncio
import logging
import random
from datetime import datetime, timedelta
from typing import Any, Optional

from .database import Database
from .keepalive import (
    compute_next_keepalive_at,
    is_keepalive_due,
    local_date_str,
    normalize_keepalive_history,
    resolve_next_keepalive_turn_state,
    trim_keepalive_history,
)
from .models import KeepaliveTurnResult, ProbeRunSummary
from .pro_upgrade import sync_account_tier_state
from .prober import AccountProber
from .quota_guard import evaluate_high_usage_skip, evaluate_probe_quota_guard
from .state_machine import (
    SLOW_PROBE_HIGH_RATIO,
    SLOW_PROBE_LOW_RATIO,
    AccountStateMachine,
    compute_slow_next_check,
    get_unschedulable_probe_config,
    is_account_due,
    is_slow_probe_eligible,
    resolve_account_strategy,
    select_minor_retest_questions,
    select_questions_for_strategy,
)
from .sub2api_client import Sub2APIClient
from .utils import parse_iso, to_iso, utc_now

logger = logging.getLogger(__name__)

INTER_QUESTION_DELAY_RANGE: tuple[float, float] = (4.0, 15.0)
QUOTA_DEFER_JITTER_RANGE_SEC: tuple[float, float] = (30.0, 240.0)
SAME_PROXY_MIN_GAP_MIN = 15
SAME_PROXY_MAX_GAP_MIN = 30


class ProbeScheduler:
    def __init__(
        self,
        db: Database,
        sub2api: Sub2APIClient,
        prober: AccountProber,
        state_machine: AccountStateMachine,
    ) -> None:
        self.db = db
        self.sub2api = sub2api
        self.prober = prober
        self.state_machine = state_machine

        self._running = False
        self._loop_task: Optional[asyncio.Task[None]] = None
        self._bg_tasks: set[asyncio.Task[Any]] = set()
        self._account_locks: dict[int, asyncio.Lock] = {}
        self._probing_accounts: set[int] = set()
        self._probing_refcounts: dict[int, int] = {}
        self._passive_quarantining_accounts: set[int] = set()
        self._max_concurrency = 2
        self._semaphore = asyncio.Semaphore(2)
        self._last_sync_ts: float = 0.0
        self._cached_accounts: dict[int, dict[str, Any]] = {}
        self._proxy_last_dispatched_at: dict[int, datetime] = {}
        self._proxy_last_dispatched_account: dict[int, int] = {}
        # account_id -> (orig_reset_at, deferred_next_check_dt, prev_next_check_iso)
        self._quota_deferred: dict[int, tuple[datetime, datetime, Optional[str]]] = {}

    @staticmethod
    def _extract_proxy_id(account: Optional[dict[str, Any]]) -> Optional[int]:
        if not isinstance(account, dict):
            return None
        raw = account.get("proxy_id")
        if raw is None or raw == "" or isinstance(raw, bool):
            return None
        try:
            pid = int(raw)
        except (TypeError, ValueError):
            return None
        return pid if pid > 0 else None

    @staticmethod
    def _pick_staggered_timestamp(
        base_dt: datetime,
        lo_sec: float,
        hi_sec: float,
        sibling_times: list[datetime],
    ) -> datetime:
        lo = max(0.0, float(lo_sec))
        hi = max(lo, float(hi_sec))
        min_gap_sec = SAME_PROXY_MIN_GAP_MIN * 60.0
        best_candidate = base_dt + timedelta(seconds=random.uniform(lo, hi))
        if not sibling_times or hi <= lo:
            return best_candidate
        best_min_dist = min(abs((best_candidate - s).total_seconds()) for s in sibling_times)
        if best_min_dist >= min_gap_sec:
            return best_candidate
        for _ in range(5):
            cand = base_dt + timedelta(seconds=random.uniform(lo, hi))
            dist = min(abs((cand - s).total_seconds()) for s in sibling_times)
            if dist > best_min_dist:
                best_candidate = cand
                best_min_dist = dist
            if best_min_dist >= min_gap_sec:
                break
        return best_candidate

    def _get_latest_peer_probe_at(
        self,
        account_id: int,
        proxy_id: int,
        *,
        now_dt: datetime,
        states: dict[int, dict[str, Any]],
        proxy_by_account: dict[int, int],
    ) -> Optional[datetime]:
        latest: Optional[datetime] = None

        # 1. Treat any currently-running peer probe on the same proxy as now_dt
        for probing_aid in self._probing_accounts:
            if probing_aid != account_id and proxy_by_account.get(probing_aid) == proxy_id:
                latest = now_dt
                break

        # 2. Consider recent scheduler dispatch on the same proxy by a peer (or unspecified account)
        last_disp = self._proxy_last_dispatched_at.get(proxy_id)
        last_disp_aid = self._proxy_last_dispatched_account.get(proxy_id)
        if last_disp is not None and (last_disp_aid is None or last_disp_aid != account_id):
            if latest is None or last_disp > latest:
                latest = last_disp

        # 3. Consider persisted last_checked_at & last_keepalive_at of all other accounts sharing this proxy
        for other_aid, other_pid in proxy_by_account.items():
            if other_aid == account_id or other_pid != proxy_id:
                continue
            other_st = states.get(other_aid)
            if other_st is None:
                continue
            for ts_key in ("last_checked_at", "last_keepalive_at"):
                other_ts = parse_iso(other_st.get(ts_key))
                if other_ts is not None and (latest is None or other_ts > latest):
                    latest = other_ts

        return latest

    def _mark_probing_start(self, account_id: int) -> None:
        aid = int(account_id)
        self._probing_refcounts[aid] = self._probing_refcounts.get(aid, 0) + 1
        self._probing_accounts.add(aid)

    def _mark_probing_end(self, account_id: int) -> None:
        aid = int(account_id)
        rem = self._probing_refcounts.get(aid, 0) - 1
        if rem > 0:
            self._probing_refcounts[aid] = rem
        else:
            self._probing_refcounts.pop(aid, None)
            self._probing_accounts.discard(aid)

    def get_account_lock(self, account_id: int) -> asyncio.Lock:
        """Per-account lock serializing active probe/keepalive network execution."""
        return self._get_account_lock(account_id)

    def get_account_transition_lock(self, account_id: int) -> asyncio.Lock:
        """Per-account lock serializing slow remote state transitions (sub2api/proxy/notifier IO)."""
        return self.state_machine.get_account_transition_lock(account_id)

    def get_account_state_lock(self, account_id: int) -> asyncio.Lock:
        """Lightweight per-account state lock ONLY for local SQLite state mutations and epoch checks."""
        return self.state_machine.get_account_state_lock(account_id)

    @property
    def running_probes(self) -> int:
        return len(self._probing_accounts)

    @property
    def max_concurrency(self) -> int:
        return self._max_concurrency

    def is_probing(self, account_id: int) -> bool:
        return int(account_id) in self._probing_accounts

    def _get_account_lock(self, account_id: int) -> asyncio.Lock:
        aid = int(account_id)
        lock = self._account_locks.get(aid)
        if lock is None:
            lock = asyncio.Lock()
            self._account_locks[aid] = lock
        return lock

    async def start(self) -> None:
        if self._running:
            return
        await self._refresh_concurrency_from_settings()
        self._running = True
        self._loop_task = asyncio.create_task(self._run_loop(), name="probe-scheduler-loop")
        logger.info("ProbeScheduler started (max_concurrency=%d)", self._max_concurrency)

    async def stop(self) -> None:
        self._running = False
        if self._loop_task is not None:
            self._loop_task.cancel()
            try:
                await self._loop_task
            except asyncio.CancelledError:
                pass
            self._loop_task = None
        for t in list(self._bg_tasks):
            t.cancel()
        if self._bg_tasks:
            await asyncio.gather(*self._bg_tasks, return_exceptions=True)
        self._bg_tasks.clear()
        logger.info("ProbeScheduler stopped")

    async def _refresh_concurrency_from_settings(self) -> None:
        settings = await self.db.get_all_settings()
        auto_sched = settings.get("auto_schedule") or {}
        new_max = max(1, min(int(auto_sched.get("max_concurrency") or 2), 20))
        if new_max != self._max_concurrency:
            self._max_concurrency = new_max
            self._semaphore = asyncio.Semaphore(new_max)

    async def reschedule_all(self) -> None:
        await self._refresh_concurrency_from_settings()
        settings = await self.db.get_all_settings()
        states = await self.db.get_all_account_states()
        now_dt = utc_now()
        qg_cfg = settings.get("quota_guard") or {}
        skip_cooling = bool(qg_cfg.get("skip_probes_while_cooling", True))
        unsched_mode, unsched_iv = get_unschedulable_probe_config(settings)
        planned_by_proxy: dict[int, list[datetime]] = {}

        for aid, st in states.items():
            if st.get("mode") != "auto":
                continue
            health = str(st.get("health_state") or "unknown").strip().lower()
            if not is_slow_probe_eligible(st, health_state=health):
                continue
            deferred_rec = self._quota_deferred.get(aid)
            if deferred_rec is not None and now_dt < deferred_rec[1]:
                continue
            if skip_cooling and bool(st.get("quota_guard_paused")):
                continue
            acc = self._cached_accounts.get(aid) or st.get("cached_account") or {"id": aid}
            if evaluate_probe_quota_guard(acc, settings, now=now_dt) is not None:
                continue
            pid = self._extract_proxy_id(acc)
            siblings = planned_by_proxy.get(pid, []) if pid is not None else []
            strat, _ = resolve_account_strategy(acc, st, settings)
            min_iv = max(1, int(strat.get("min_interval_min") or 20))
            max_iv = max(min_iv, int(strat.get("max_interval_min") or 30))
            last_chk = parse_iso(st.get("last_checked_at"))
            nxt = parse_iso(st.get("next_check_at"))

            if acc.get("schedulable") is False:
                if unsched_mode == "skip":
                    continue
                if unsched_mode == "slow":
                    lo_sec = unsched_iv * 60.0 * SLOW_PROBE_LOW_RATIO
                    hi_sec = unsched_iv * 60.0 * SLOW_PROBE_HIGH_RATIO
                    updated_nxt = nxt
                    if last_chk is not None:
                        min_allowed = last_chk + timedelta(seconds=lo_sec)
                        max_allowed = last_chk + timedelta(seconds=hi_sec)
                        if nxt is None or (nxt < min_allowed and min_allowed > now_dt) or nxt > max_allowed:
                            candidate = self._pick_staggered_timestamp(last_chk, lo_sec, hi_sec, siblings)
                            if candidate <= now_dt:
                                candidate = now_dt + timedelta(seconds=random.uniform(10, min(60.0, lo_sec)))
                            await self.db.update_account_state(
                                aid,
                                next_check_at=to_iso(candidate),
                            )
                            updated_nxt = candidate
                    elif nxt is None:
                        candidate = now_dt + timedelta(seconds=random.uniform(10, max(60, min_iv * 60)))
                        await self.db.update_account_state(
                            aid,
                            next_check_at=to_iso(candidate),
                        )
                        updated_nxt = candidate
                    elif (nxt - now_dt).total_seconds() > hi_sec:
                        candidate = compute_slow_next_check(now_dt, unsched_iv)
                        await self.db.update_account_state(
                            aid,
                            next_check_at=to_iso(candidate),
                        )
                        updated_nxt = candidate
                    if pid is not None and updated_nxt is not None:
                        planned_by_proxy.setdefault(pid, []).append(updated_nxt)
                    continue

            lo_sec = min_iv * 60.0
            hi_sec = max_iv * 60.0
            updated_nxt = nxt
            if nxt is None:
                candidate = self._pick_staggered_timestamp(now_dt, 10.0, max(60.0, lo_sec), siblings)
                await self.db.update_account_state(
                    aid,
                    next_check_at=to_iso(candidate),
                )
                updated_nxt = candidate
            elif last_chk is not None:
                min_allowed = last_chk + timedelta(seconds=lo_sec)
                max_allowed = last_chk + timedelta(seconds=hi_sec)
                if health == "normal" and nxt < min_allowed and min_allowed > now_dt:
                    candidate = self._pick_staggered_timestamp(last_chk, lo_sec, hi_sec, siblings)
                    await self.db.update_account_state(
                        aid,
                        next_check_at=to_iso(candidate),
                    )
                    updated_nxt = candidate
                elif nxt > max_allowed or (nxt - now_dt).total_seconds() > hi_sec:
                    candidate = self._pick_staggered_timestamp(last_chk, lo_sec, hi_sec, siblings)
                    if candidate <= now_dt:
                        candidate = now_dt + timedelta(seconds=random.uniform(10, min(60.0, lo_sec)))
                    elif (candidate - now_dt).total_seconds() > hi_sec:
                        candidate = self._pick_staggered_timestamp(now_dt, lo_sec, hi_sec, siblings)
                    await self.db.update_account_state(
                        aid,
                        next_check_at=to_iso(candidate),
                    )
                    updated_nxt = candidate
            elif (nxt - now_dt).total_seconds() > hi_sec:
                candidate = self._pick_staggered_timestamp(now_dt, lo_sec, hi_sec, siblings)
                await self.db.update_account_state(
                    aid,
                    next_check_at=to_iso(candidate),
                )
                updated_nxt = candidate
            if pid is not None and updated_nxt is not None:
                planned_by_proxy.setdefault(pid, []).append(updated_nxt)

    async def sync_accounts(self, force: bool = False) -> list[dict[str, Any]]:
        now_mono = asyncio.get_running_loop().time()
        if not force and self._cached_accounts and (now_mono - self._last_sync_ts) < 60.0:
            return list(self._cached_accounts.values())
        try:
            accounts = await self.sub2api.list_accounts(page_size=200)
        except Exception as exc:
            logger.debug("Scheduler sync_accounts skipped (Sub2API unreachable): %s", exc)
            return list(self._cached_accounts.values())

        self._last_sync_ts = now_mono
        self._cached_accounts = {int(a["id"]): a for a in accounts if a.get("id") is not None}

        settings = await self.db.get_all_settings()
        existing_states = await self.db.get_all_account_states()
        now_dt = utc_now()
        synced_at = to_iso(now_dt) or ""
        new_accounts: list[dict[str, Any]] = []

        for acc in accounts:
            if acc.get("id") is None:
                continue
            aid = int(acc["id"])
            if aid not in existing_states:
                new_accounts.append(acc)
            else:
                existing_states[aid] = await sync_account_tier_state(
                    db=self.db,
                    state_lock_getter=self.get_account_state_lock,
                    account=acc,
                    current_state=existing_states[aid],
                    synced_at=synced_at,
                )

        if new_accounts:
            total_new = len(new_accounts)
            for idx, acc in enumerate(new_accounts):
                aid = int(acc["id"])
                st = await self.db.ensure_account_state(aid, cached_account=acc)
                st = await sync_account_tier_state(
                    db=self.db,
                    state_lock_getter=self.get_account_state_lock,
                    account=acc,
                    current_state=st,
                    synced_at=synced_at,
                )
                strat, _ = resolve_account_strategy(acc, st, settings)
                spread_max = min(int(strat.get("min_interval_min") or 20) * 60, max(60, total_new * 15))
                slot = (idx / max(1, total_new)) * spread_max
                jitter = random.uniform(0, min(30, spread_max / max(1, total_new)))
                first_check = to_iso(now_dt + timedelta(seconds=15 + slot + jitter))
                await self.db.update_account_state(aid, next_check_at=first_check)

        return accounts

    async def _run_loop(self) -> None:
        while self._running:
            try:
                await self._tick()
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                logger.exception("Scheduler tick error: %s", exc)
            await asyncio.sleep(10.0)

    async def _tick(self) -> None:
        settings = await self.db.get_all_settings()
        auto_sched = settings.get("auto_schedule") or {}
        if not auto_sched.get("enabled", True):
            return

        if not self.sub2api.admin_api_key:
            return

        await self._refresh_concurrency_from_settings()
        accounts = await self.sync_accounts(force=False)
        if not accounts:
            return

        states = await self.db.get_all_account_states()
        now_dt = utc_now()
        qg_cfg = settings.get("quota_guard") or {}
        skip_cooling = bool(qg_cfg.get("skip_probes_while_cooling", True))
        unsched_mode, unsched_interval_min = get_unschedulable_probe_config(settings)
        min_slow_elapsed_sec = int(unsched_interval_min * SLOW_PROBE_LOW_RATIO) * 60

        # Build live proxy lookup across states & synced accounts for same-proxy anti-clustering
        proxy_by_account: dict[int, int] = {}
        for other_aid, other_st in states.items():
            pid_cached = self._extract_proxy_id(other_st.get("cached_account"))
            if pid_cached is not None:
                proxy_by_account[int(other_aid)] = pid_cached
        for other_aid, cached_acc in self._cached_accounts.items():
            pid_mem = self._extract_proxy_id(cached_acc)
            if pid_mem is not None:
                proxy_by_account[int(other_aid)] = pid_mem
        for live_acc in accounts:
            if live_acc.get("id") is None:
                continue
            live_aid = int(live_acc["id"])
            live_pid = self._extract_proxy_id(live_acc)
            if live_pid is not None:
                proxy_by_account[live_aid] = live_pid
            else:
                proxy_by_account.pop(live_aid, None)

        for acc in accounts:
            if acc.get("id") is None:
                continue
            aid = int(acc["id"])
            if aid in self._probing_accounts:
                continue
            st = states.get(aid)
            if st is None:
                continue
            # Skip disabled/error-banned Sub2API accounts? Keep quarantined accounts eligible for 5d retest!
            acc_status = str(acc.get("status") or "active").lower()
            if acc_status in ("disabled", "deleted"):
                continue

            if str(st.get("mode") or "auto") != "auto":
                continue

            health = str(st.get("health_state") or "unknown").strip().lower()
            if health == "manual_hold":
                continue

            strat, _ = resolve_account_strategy(acc, st, settings)
            if not strat.get("enabled", True):
                continue

            # Exhausted / Rate-Limited probe guard for ALL scheduled accounts
            # (applies regardless of schedulable=True/False and quota_guard_paused=0/1;
            #  NEVER blocks quarantined/recovering/minor_degraded retests or manual probes!)
            if health not in ("quarantined", "recovering", "minor_degraded"):
                guard = evaluate_probe_quota_guard(acc, settings, now=now_dt)
                if guard is not None:
                    reset_at = guard["reset_at"]
                    buf_sec = int(guard.get("resume_buffer_sec") or 0)
                    min_resume_dt = reset_at + timedelta(seconds=buf_sec)
                    cur_nxt = parse_iso(st.get("next_check_at"))
                    if cur_nxt is None or cur_nxt < min_resume_dt:
                        jitter_sec = random.uniform(*QUOTA_DEFER_JITTER_RANGE_SEC)
                        deferred_dt = min_resume_dt + timedelta(seconds=jitter_sec)
                        deferred_iso = to_iso(deferred_dt)
                        prev_nxt_iso = st.get("next_check_at")
                        await self.db.update_account_state(aid, next_check_at=deferred_iso)
                        st["next_check_at"] = deferred_iso
                        self._quota_deferred[aid] = (reset_at, deferred_dt, prev_nxt_iso)

                        reason_parts: list[str] = []
                        if guard.get("rate_limit_reset_at") is not None:
                            reason_parts.append(f"限流至 {to_iso(guard['rate_limit_reset_at'])}")
                        if guard.get("pct_7d") is not None:
                            reason_parts.append(
                                f"7d={guard['pct_7d']:.0f}%>={guard['threshold_7d']:.0f}% (重置 {to_iso(guard['reset_7d_at'])})"
                            )
                        if guard.get("pct_5h") is not None:
                            reason_parts.append(
                                f"5h={guard['pct_5h']:.0f}%>={guard['threshold_5h']:.0f}% (重置 {to_iso(guard['reset_5h_at'])})"
                            )
                        reason_summary = "，".join(reason_parts) or str(guard.get("primary_reason") or "quota_exhausted")
                        acc_name = str(acc.get("name") or f"#{aid}")
                        logger.info(
                            "Skipped scheduled probe for account %s (%s): %s; deferred next_check_at -> %s",
                            aid,
                            acc_name,
                            reason_summary,
                            deferred_iso,
                        )
                        await self.db.add_log(
                            "INFO",
                            "quota_guard",
                            f"跳过定时探测（{reason_summary}），已顺延下次检测至 {deferred_iso}",
                            account_id=aid,
                            account_name=acc_name,
                            details={
                                "event": "probe_skipped_quota_or_rate_limit",
                                "reasons": guard["reasons"],
                                "schedulable": acc.get("schedulable"),
                                "quota_guard_paused": bool(st.get("quota_guard_paused")),
                                "reset_at": to_iso(reset_at),
                                "resume_buffer_sec": buf_sec,
                                "next_check_at": deferred_iso,
                                "pct_5h": guard.get("pct_5h"),
                                "threshold_5h": guard.get("threshold_5h"),
                                "pct_7d": guard.get("pct_7d"),
                                "threshold_7d": guard.get("threshold_7d"),
                                "rate_limit_reset_at": to_iso(guard.get("rate_limit_reset_at")),
                            },
                            created_at=to_iso(now_dt),
                        )
                    else:
                        logger.debug(
                            "Skipping scheduled probe for account %s (already deferred past reset until %s)",
                            aid,
                            st.get("next_check_at"),
                        )
                    continue

                # If an earlier quota/rate-limit block cleared BEFORE its original reset_at
                # (e.g. Sub2API cleared rate limit or reset window early), restore next_check_at.
                deferred_rec = self._quota_deferred.get(aid)
                if deferred_rec is not None:
                    orig_reset_at, deferred_dt, prev_nxt_iso = deferred_rec
                    if now_dt >= deferred_dt:
                        self._quota_deferred.pop(aid, None)
                    elif now_dt < orig_reset_at:
                        if st.get("next_check_at") == to_iso(deferred_dt):
                            restored_iso = prev_nxt_iso or to_iso(now_dt)
                            await self.db.update_account_state(aid, next_check_at=restored_iso)
                            st["next_check_at"] = restored_iso
                        self._quota_deferred.pop(aid, None)

                if skip_cooling and bool(st.get("quota_guard_paused")):
                    continue

            # Paused / unschedulable account low-frequency or skip probe protection
            # ONLY applies to steady non-urgent states (normal/unknown/error with consecutive_503==0 & consecutive_degraded==0);
            # NEVER slows or skips urgent 503/minor_degraded/degraded/recovering/quarantined retests or manual probes!
            if is_slow_probe_eligible(st, health_state=health) and acc.get("schedulable") is False:
                if unsched_mode == "skip":
                    logger.debug(
                        "Skipping scheduled probe for unschedulable account %s (unschedulable_probe_mode=skip)",
                        aid,
                    )
                    continue
                if unsched_mode == "slow":
                    last_chk = parse_iso(st.get("last_checked_at"))
                    if last_chk is not None and (now_dt - last_chk).total_seconds() < min_slow_elapsed_sec:
                        logger.debug(
                            "Skipping scheduled probe for unschedulable account %s "
                            "(unschedulable_probe_mode=slow, elapsed=%.0fs < %ds)",
                            aid,
                            (now_dt - last_chk).total_seconds(),
                            min_slow_elapsed_sec,
                        )
                        continue

            if not is_account_due(st, now_dt):
                continue

            # Optional high-usage deferral for due cooldown/minor retests
            # (NEVER touches quarantine_until or extends 5-day cooldown!)
            if health in ("quarantined", "recovering", "minor_degraded"):
                retest_guard = evaluate_high_usage_skip(acc, settings, now=now_dt, mode="retest")
                if retest_guard is not None:
                    reset_at = retest_guard["reset_at"]
                    buf_sec = int(retest_guard.get("resume_buffer_sec") or 0)
                    min_resume_dt = reset_at + timedelta(seconds=buf_sec)
                    cur_nxt = parse_iso(st.get("next_check_at"))
                    if cur_nxt is None or cur_nxt < min_resume_dt:
                        jitter_sec = random.uniform(*QUOTA_DEFER_JITTER_RANGE_SEC)
                        deferred_dt = min_resume_dt + timedelta(seconds=jitter_sec)
                        deferred_iso = to_iso(deferred_dt)
                        await self.db.update_account_state(aid, next_check_at=deferred_iso)
                        st["next_check_at"] = deferred_iso
                        acc_name = str(acc.get("name") or f"#{aid}")
                        await self.db.add_log(
                            "INFO",
                            "quota_guard",
                            f"复测遇高用量/限流，短顺延下次复测至 {deferred_iso}（不延长冷却期）",
                            account_id=aid,
                            account_name=acc_name,
                            details={
                                "event": "retest_deferred_high_usage",
                                "reasons": retest_guard["reasons"],
                                "reset_at": to_iso(reset_at),
                                "next_check_at": deferred_iso,
                                "quarantine_until": st.get("quarantine_until"),
                            },
                            created_at=to_iso(now_dt),
                        )
                    continue

            # Same-proxy anti-clustering guard: stagger automated probes sharing the same exit proxy
            pid = self._extract_proxy_id(acc)
            if pid is not None:
                latest_peer_probe = self._get_latest_peer_probe_at(
                    aid,
                    pid,
                    now_dt=now_dt,
                    states=states,
                    proxy_by_account=proxy_by_account,
                )
                if (
                    latest_peer_probe is not None
                    and (now_dt - latest_peer_probe).total_seconds() < SAME_PROXY_MIN_GAP_MIN * 60
                ):
                    deferred = latest_peer_probe + timedelta(
                        seconds=random.uniform(
                            SAME_PROXY_MIN_GAP_MIN * 60.0,
                            SAME_PROXY_MAX_GAP_MIN * 60.0,
                        )
                    )
                    cur_nxt = parse_iso(st.get("next_check_at"))
                    if cur_nxt is None or deferred > cur_nxt:
                        deferred_iso = to_iso(deferred)
                        await self.db.update_account_state(aid, next_check_at=deferred_iso)
                        st["next_check_at"] = deferred_iso
                    logger.debug(
                        "同代理防扎堆错峰: account=%s proxy_id=%s latest_peer=%s deferred_next_check=%s",
                        aid,
                        pid,
                        to_iso(latest_peer_probe),
                        st.get("next_check_at"),
                    )
                    continue
                self._proxy_last_dispatched_at[pid] = now_dt
                self._proxy_last_dispatched_account[pid] = aid

            if health in ("quarantined", "recovering"):
                trigger = "retest"
            elif health == "minor_degraded":
                trigger = "minor_retest"
            else:
                trigger = "scheduled"
            self._spawn_probe(aid, trigger_type=trigger, account_hint=acc)

        # Quarantine keep-alive nurturing pass (only runs when quarantine_keepalive.enabled=True)
        await self._tick_quarantine_keepalive(
            accounts=accounts,
            states=states,
            settings=settings,
            now_dt=now_dt,
            proxy_by_account=proxy_by_account,
        )

    async def _tick_quarantine_keepalive(
        self,
        *,
        accounts: list[dict[str, Any]],
        states: dict[int, dict[str, Any]],
        settings: dict[str, Any],
        now_dt: datetime,
        proxy_by_account: dict[int, int],
    ) -> None:
        ka_cfg = settings.get("quarantine_keepalive") or {}
        if not bool(ka_cfg.get("enabled", False)):
            return

        for acc in accounts:
            if acc.get("id") is None:
                continue
            aid = int(acc["id"])
            if aid in self._probing_accounts:
                continue
            st = states.get(aid)
            if st is None:
                continue

            due, _reason = is_keepalive_due(acc, st, settings, now=now_dt)
            if not due:
                continue

            # Always enforce high-usage & rate-limit guard before sending keepalive
            ka_guard = evaluate_high_usage_skip(acc, settings, now=now_dt, mode="keepalive")
            if ka_guard is not None:
                reset_at = ka_guard["reset_at"]
                buf_sec = int(ka_guard.get("resume_buffer_sec") or 0)
                min_resume_dt = reset_at + timedelta(seconds=buf_sec)
                cur_ka_nxt = parse_iso(st.get("next_keepalive_at"))
                if cur_ka_nxt is None or cur_ka_nxt < min_resume_dt:
                    jitter_sec = random.uniform(*QUOTA_DEFER_JITTER_RANGE_SEC)
                    deferred_dt = min_resume_dt + timedelta(seconds=jitter_sec)
                    deferred_iso = to_iso(deferred_dt)
                    reason_str = ", ".join(ka_guard.get("reasons") or ["high_usage"])
                    await self.db.update_account_state(
                        aid,
                        next_keepalive_at=deferred_iso,
                        keepalive_last_status="skipped_high_usage",
                        keepalive_last_error=f"高用量/限流跳过保活 ({reason_str})",
                    )
                    st["next_keepalive_at"] = deferred_iso
                    await self.db.add_log(
                        "INFO",
                        "keepalive",
                        f"隔离期保活因高用量/限流跳过 ({reason_str})，顺延至 {deferred_iso}",
                        account_id=aid,
                        account_name=str(acc.get("name") or f"#{aid}"),
                        details={
                            "event": "keepalive_skipped_high_usage",
                            "reasons": ka_guard["reasons"],
                            "reset_at": to_iso(reset_at),
                            "next_keepalive_at": deferred_iso,
                        },
                        created_at=to_iso(now_dt),
                    )
                continue

            # Same-proxy anti-clustering stagger
            pid = self._extract_proxy_id(acc)
            if pid is not None:
                latest_peer = self._get_latest_peer_probe_at(
                    aid,
                    pid,
                    now_dt=now_dt,
                    states=states,
                    proxy_by_account=proxy_by_account,
                )
                if (
                    latest_peer is not None
                    and (now_dt - latest_peer).total_seconds() < SAME_PROXY_MIN_GAP_MIN * 60
                ):
                    deferred = latest_peer + timedelta(
                        seconds=random.uniform(
                            SAME_PROXY_MIN_GAP_MIN * 60.0,
                            SAME_PROXY_MAX_GAP_MIN * 60.0,
                        )
                    )
                    deferred_iso = to_iso(deferred)
                    await self.db.update_account_state(aid, next_keepalive_at=deferred_iso)
                    st["next_keepalive_at"] = deferred_iso
                    continue
                self._proxy_last_dispatched_at[pid] = now_dt
                self._proxy_last_dispatched_account[pid] = aid

            self._spawn_keepalive(aid, account_hint=acc)

    def _spawn_keepalive(
        self,
        account_id: int,
        *,
        account_hint: Optional[dict[str, Any]] = None,
    ) -> None:
        aid = int(account_id)
        if aid in self._probing_accounts:
            return
        self._mark_probing_start(aid)

        async def _runner() -> None:
            try:
                await self._execute_keepalive_locked(aid, account_hint=account_hint, force=False)
            except Exception as exc:
                logger.exception("Background keepalive failed for account %s: %s", aid, exc)
                await self.db.add_log(
                    "WARNING",
                    "keepalive",
                    f"隔离期保活后台执行异常: {exc}",
                    account_id=aid,
                    account_name=str((account_hint or {}).get("name") or f"#{aid}"),
                )
            finally:
                self._mark_probing_end(aid)

        task = asyncio.create_task(_runner(), name=f"keepalive-acc-{aid}")
        self._bg_tasks.add(task)
        task.add_done_callback(self._bg_tasks.discard)

    async def _execute_keepalive_locked(
        self,
        account_id: int,
        *,
        account_hint: Optional[dict[str, Any]] = None,
        prompt_override: Optional[str] = None,
        force: bool = False,
        now: Optional[datetime] = None,
    ) -> KeepaliveTurnResult:
        lock = self._get_account_lock(account_id)
        async with lock:
            async with self._semaphore:
                now_dt = now or utc_now()
                now_iso = to_iso(now_dt) or ""
                settings = await self.db.get_all_settings()
                ka_cfg = settings.get("quarantine_keepalive") or {}
                request_config = settings.get("request_config") or {}

                account = account_hint
                if account is None:
                    try:
                        account = await self.sub2api.get_account(account_id)
                    except Exception:
                        existing = await self.db.get_account_state(account_id)
                        account = (existing or {}).get("cached_account") or {
                            "id": account_id,
                            "name": f"#{account_id}",
                            "platform": "openai",
                            "type": "oauth",
                        }
                account_name = str(account.get("name") or f"#{account_id}")
                eligible_states = {"quarantined"}
                if bool(ka_cfg.get("apply_to_minor_degraded", False)):
                    eligible_states.add("minor_degraded")

                # Atomically sample state & start_epoch inside the same short state_lock
                async with self.get_account_state_lock(account_id):
                    state = await self.db.ensure_account_state(account_id, cached_account=account)
                    start_epoch = self.state_machine.get_state_epoch(account_id)
                    start_health = str(state.get("health_state") or "unknown").strip().lower()
                    saved_session_id = state.get("keepalive_session_id")
                    saved_turn_state = state.get("keepalive_turn_state")
                    existing_history = normalize_keepalive_history(state.get("keepalive_history"))
                    account_custom_model = state.get("custom_model")

                    if not force:
                        if start_health not in eligible_states:
                            return KeepaliveTurnResult(
                                account_id=account_id,
                                ok=False,
                                status="skipped_not_isolated",
                                error_detail=f"账号当前状态为 {start_health}，已跳过保活",
                                session_id=str(saved_session_id or ""),
                                created_at=now_iso,
                            )
                        ka_guard = evaluate_high_usage_skip(account, settings, now=now_dt, mode="keepalive")
                        if ka_guard is not None:
                            reset_at = ka_guard["reset_at"]
                            buf_sec = int(ka_guard.get("resume_buffer_sec") or 0)
                            deferred_dt = reset_at + timedelta(
                                seconds=buf_sec + random.uniform(*QUOTA_DEFER_JITTER_RANGE_SEC)
                            )
                            deferred_iso = to_iso(deferred_dt)
                            reason_str = ", ".join(ka_guard.get("reasons") or ["high_usage"])
                            await self.db.update_account_state(
                                account_id,
                                next_keepalive_at=deferred_iso,
                                keepalive_last_status="skipped_high_usage",
                                keepalive_last_error=f"高用量/限流跳过保活 ({reason_str})",
                            )
                            return KeepaliveTurnResult(
                                account_id=account_id,
                                ok=False,
                                status="skipped_high_usage",
                                error_detail=f"高用量/限流跳过保活 ({reason_str})",
                                session_id=str(saved_session_id or ""),
                                created_at=now_iso,
                            )

                max_history = max(0, min(48, int(ka_cfg.get("max_history_messages", 16))))
                history_for_turn = trim_keepalive_history(existing_history, max_history)

                result = await self.prober.run_keepalive_turn(
                    account_id,
                    request_config=request_config,
                    keepalive_config=ka_cfg,
                    account_hint=account,
                    account_custom_model=account_custom_model,
                    session_id=saved_session_id,
                    turn_state=saved_turn_state if saved_session_id else None,
                    history=history_for_turn,
                    prompt_override=prompt_override,
                )

                interval_min = max(15, min(1440, int(ka_cfg.get("interval_min") or 120)))
                next_ka_iso = to_iso(compute_next_keepalive_at(now_dt, interval_min))
                tz_name = str(ka_cfg.get("timezone") or "Asia/Shanghai")
                today_key = local_date_str(now_dt, tz_name)

                async with self.get_account_state_lock(account_id):
                    latest_state = await self.db.get_account_state(account_id) or state
                    latest_health = str(latest_state.get("health_state") or "unknown").strip().lower()
                    epoch_changed = self.state_machine.get_state_epoch(account_id) != start_epoch
                    left_eligible_state = (not force and latest_health not in eligible_states) or (
                        start_health in eligible_states and latest_health not in eligible_states
                    )
                    if epoch_changed or left_eligible_state:
                        await self.db.add_log(
                            "INFO",
                            "keepalive",
                            (
                                f"隔离期保活完成，但期间账号状态已变更（当前={latest_health}），"
                                "已跳过覆盖保活会话状态"
                            ),
                            account_id=account_id,
                            account_name=account_name,
                            details={
                                "epoch_changed": epoch_changed,
                                "start_health": start_health,
                                "latest_health": latest_health,
                            },
                            created_at=now_iso,
                        )
                        return result

                    prev_date = str(latest_state.get("keepalive_daily_date") or "")
                    prev_daily = int(latest_state.get("keepalive_daily_count") or 0) if prev_date == today_key else 0
                    prev_total = int(latest_state.get("keepalive_total_count") or 0)
                    next_session_id = result.session_id or saved_session_id
                    next_turn_state = resolve_next_keepalive_turn_state(
                        saved_session_id,
                        next_session_id,
                        saved_turn_state,
                        result.turn_state,
                    )

                    # Strict safety invariant: NEVER touch schedulable, quarantine_until, or next_check_at!
                    if result.ok:
                        updated_history = list(history_for_turn)
                        if max_history > 0:
                            if result.prompt:
                                updated_history.append({"role": "user", "text": result.prompt[:500]})
                            if result.reply_text:
                                updated_history.append({"role": "assistant", "text": result.reply_text.strip()[:500]})
                            updated_history = trim_keepalive_history(updated_history, max_history)
                        else:
                            updated_history = []

                        await self.db.update_account_state(
                            account_id,
                            keepalive_session_id=next_session_id,
                            keepalive_turn_state=next_turn_state,
                            keepalive_history=updated_history,
                            last_keepalive_at=now_iso,
                            next_keepalive_at=next_ka_iso,
                            keepalive_last_status="ok",
                            keepalive_last_error="",
                            keepalive_daily_date=today_key,
                            keepalive_daily_count=prev_daily + 1,
                            keepalive_total_count=prev_total + 1,
                        )
                        await self.db.add_log(
                            "INFO",
                            "keepalive",
                            (
                                f"隔离期保活成功 (今日第 {prev_daily + 1} 次, 模型={result.model_used}, "
                                f"耗时={result.latency_ms}ms, 下次={next_ka_iso})"
                            ),
                            account_id=account_id,
                            account_name=account_name,
                            details={
                                "prompt": result.prompt,
                                "reply_preview": (result.reply_text or "")[:160],
                                "model_used": result.model_used,
                                "proxy_used": result.proxy_used,
                                "latency_ms": result.latency_ms,
                                "session_id": result.session_id,
                                "daily_count": prev_daily + 1,
                                "total_count": prev_total + 1,
                                "passive_signal": result.passive_signal,
                            },
                            created_at=now_iso,
                        )

                        # Extract free passive degradation telemetry from keepalive response (observe-only in quarantine)
                        pd_cfg = settings.get("passive_degraded") or {}
                        if (
                            result.passive_signal is not None
                            and bool(pd_cfg.get("enabled", True))
                            and bool(pd_cfg.get("detect_on_keepalive", True))
                        ):
                            await self.state_machine.record_passive_signal(
                                account_id=account_id,
                                observation=result.passive_signal,
                                source="keepalive",
                                account_hint=account,
                                allow_trigger_probe=False,
                                allow_quarantine=False,
                                skip_remote_fetch=True,
                                now=now_dt,
                            )
                    else:
                        await self.db.update_account_state(
                            account_id,
                            keepalive_session_id=next_session_id,
                            keepalive_turn_state=next_turn_state,
                            last_keepalive_at=now_iso,
                            next_keepalive_at=next_ka_iso,
                            keepalive_last_status=result.status,
                            keepalive_last_error=(result.error_detail or "")[:300],
                        )
                        await self.db.add_log(
                            "WARNING",
                            "keepalive",
                            f"隔离期保活遇临时异常 ({result.status}): {result.error_detail[:140]}（不延长隔离期，下次 {next_ka_iso}）",
                            account_id=account_id,
                            account_name=account_name,
                            details={
                                "status": result.status,
                                "http_status": result.http_status,
                                "error_detail": result.error_detail,
                                "model_used": result.model_used,
                                "proxy_used": result.proxy_used,
                                "next_keepalive_at": next_ka_iso,
                            },
                            created_at=now_iso,
                        )

                return result

    async def run_single_keepalive(
        self,
        account_id: int,
        *,
        prompt: Optional[str] = None,
        force: bool = True,
        account_hint: Optional[dict[str, Any]] = None,
    ) -> KeepaliveTurnResult:
        aid = int(account_id)
        self._mark_probing_start(aid)
        try:
            return await self._execute_keepalive_locked(
                aid,
                account_hint=account_hint,
                prompt_override=prompt,
                force=force,
            )
        finally:
            self._mark_probing_end(aid)

    async def trigger_passive_confirmation_probe(
        self,
        account_id: int,
        *,
        account_hint: Optional[dict[str, Any]] = None,
        now: Optional[datetime] = None,
    ) -> bool:
        """Spawn a non-blocking confirmation probe triggered by passive degradation signal.

        Never blocks on active probe network IO (`_account_locks`) and performs zero
        remote HTTP calls on the passive-signal ingestion hot path. Respects active
        probe deduplication, `mode != 'skip'`, isolation states, cooldown re-check,
        and high-usage/rate-limit probe protection.
        """
        aid = int(account_id)
        if aid in self._probing_accounts:
            return False

        now_dt = now or utc_now()
        async with self.get_account_state_lock(aid):
            if aid in self._probing_accounts:
                return False

            settings = await self.db.get_all_settings()
            st = await self.db.get_account_state(aid) or {}
            if str(st.get("mode") or "auto").strip().lower() == "skip":
                return False
            health = str(st.get("health_state") or "unknown").strip().lower()
            if health in ("quarantined", "recovering", "manual_hold"):
                return False

            pd_cfg = settings.get("passive_degraded") or {}
            cooldown_min = max(1, min(1440, int(pd_cfg.get("probe_cooldown_min") or 15)))
            last_trig = parse_iso(st.get("last_passive_probe_triggered_at"))
            if last_trig is not None and (now_dt - last_trig).total_seconds() < cooldown_min * 60:
                return False

            acc = account_hint or self._cached_accounts.get(aid) or st.get("cached_account")
            if acc is None:
                acc = {"id": aid, "name": f"#{aid}", "platform": "openai", "type": "oauth"}

            if evaluate_probe_quota_guard(acc, settings, now=now_dt) is not None:
                await self.db.add_log(
                    "INFO",
                    "passive_degraded",
                    "被动降智命中但账号处于高用量/限流保护期，已跳过立即复测以避免 429",
                    account_id=aid,
                    account_name=str(acc.get("name") or f"#{aid}"),
                )
                return False

            await self.db.update_account_state(
                aid,
                last_passive_probe_triggered_at=to_iso(now_dt),
            )
            self._spawn_probe(aid, trigger_type="passive_signal", account_hint=acc)
            return True

    def trigger_passive_quarantine(
        self,
        account_id: int,
        *,
        reason: str,
        expected_epoch: Optional[int] = None,
        account_hint: Optional[dict[str, Any]] = None,
    ) -> bool:
        """Spawn a non-blocking background quarantine task triggered by passive signal `action=quarantine`.

        Serializes with other remote transitions via `transition_lock` (outer), re-validates epoch and
        all live preconditions under short `state_lock` before doing any remote IO, and aborts cleanly
        without zeroing `passive_degraded_streak` if remote `set_schedulable(False)` fails.
        """
        aid = int(account_id)
        if aid in self._passive_quarantining_accounts:
            return False
        self._passive_quarantining_accounts.add(aid)
        captured_epoch = (
            int(expected_epoch)
            if expected_epoch is not None
            else self.state_machine.get_state_epoch(aid)
        )

        async def _runner() -> None:
            try:
                async with self.get_account_transition_lock(aid):
                    # Re-check epoch & live preconditions atomically under short state_lock (no remote IO!)
                    async with self.get_account_state_lock(aid):
                        cur_epoch = self.state_machine.get_state_epoch(aid)
                        if cur_epoch != captured_epoch:
                            logger.info(
                                "Skipping stale passive quarantine for account %s: epoch changed (%s -> %s)",
                                aid,
                                captured_epoch,
                                cur_epoch,
                            )
                            return
                        settings = await self.db.get_all_settings()
                        pd_cfg = settings.get("passive_degraded") or {}
                        if not bool(pd_cfg.get("enabled", True)):
                            return
                        if str(pd_cfg.get("action") or "trigger_probe").strip().lower() != "quarantine":
                            return
                        threshold = max(1, min(10, int(pd_cfg.get("consecutive_threshold") or 2)))
                        st = await self.db.ensure_account_state(aid)
                        if str(st.get("mode") or "auto").strip().lower() == "skip":
                            return
                        cur_health = str(st.get("health_state") or "unknown").strip().lower()
                        if cur_health in ("quarantined", "recovering", "manual_hold"):
                            return
                        if int(st.get("passive_degraded_streak") or 0) < threshold:
                            return
                        acc = account_hint or self._cached_accounts.get(aid) or st.get("cached_account")

                    # Slow remote IO runs under transition_lock ONLY (state_lock is free for passive ingest!)
                    if acc is None:
                        try:
                            acc = await self.sub2api.get_account(aid)
                        except Exception:
                            acc = {"id": aid, "name": f"#{aid}", "platform": "openai", "type": "oauth"}
                    strategy, _ = resolve_account_strategy(acc, st, settings)
                    await self.state_machine.enter_quarantine(
                        account=acc,
                        state=st,
                        strategy=strategy,
                        settings=settings,
                        reason=reason,
                        manual=False,
                        abort_on_stop_failure=True,
                        reset_passive_streak=True,
                    )
            except Exception as exc:
                logger.exception("Background passive quarantine failed for account %s: %s", aid, exc)
                await self.db.add_log(
                    "ERROR",
                    "passive_degraded",
                    f"被动降智后台自动隔离失败（未确认停单，保留连续计数以便补偿）: {exc}",
                    account_id=aid,
                )
            finally:
                self._passive_quarantining_accounts.discard(aid)

        task = asyncio.create_task(_runner(), name=f"passive-quarantine-acc-{aid}")
        self._bg_tasks.add(task)
        task.add_done_callback(self._bg_tasks.discard)
        return True

    def _spawn_probe(
        self,
        account_id: int,
        *,
        trigger_type: str,
        account_hint: Optional[dict[str, Any]] = None,
    ) -> None:
        aid = int(account_id)
        if aid in self._probing_accounts:
            return
        self._mark_probing_start(aid)

        async def _runner() -> None:
            try:
                await self._execute_probe_locked(aid, trigger_type=trigger_type, account_hint=account_hint)
            except Exception as exc:
                logger.exception("Background probe failed for account %s: %s", aid, exc)
                await self.db.add_log(
                    "ERROR",
                    "scheduler",
                    f"后台探测执行失败: {exc}",
                    account_id=aid,
                    account_name=str((account_hint or {}).get("name") or f"#{aid}"),
                )
            finally:
                self._mark_probing_end(aid)

        task = asyncio.create_task(_runner(), name=f"probe-acc-{aid}")
        self._bg_tasks.add(task)
        task.add_done_callback(self._bg_tasks.discard)

    async def _execute_probe_locked(
        self,
        account_id: int,
        *,
        trigger_type: str,
        account_hint: Optional[dict[str, Any]] = None,
    ) -> ProbeRunSummary:
        lock = self._get_account_lock(account_id)
        async with lock:
            async with self._semaphore:
                settings = await self.db.get_all_settings()
                account = account_hint
                if account is None:
                    try:
                        account = await self.sub2api.get_account(account_id)
                    except Exception:
                        existing = await self.db.get_account_state(account_id)
                        account = (existing or {}).get("cached_account") or {
                            "id": account_id,
                            "name": f"#{account_id}",
                            "platform": "openai",
                            "type": "oauth",
                        }
                # Atomically sample state & start_epoch under the same short state_lock
                async with self.get_account_state_lock(account_id):
                    state = await self.db.ensure_account_state(account_id, cached_account=account)
                    start_epoch = self.state_machine.get_state_epoch(account_id)
                strategy, _ = resolve_account_strategy(account, state, settings)
                effective_trigger = trigger_type
                if str(state.get("health_state") or "") == "minor_degraded":
                    if trigger_type == "scheduled":
                        effective_trigger = "minor_retest"
                    questions = select_minor_retest_questions(settings)
                else:
                    questions = select_questions_for_strategy(strategy, settings)
                request_config = settings.get("request_config") or {}

                inter_q_delay = INTER_QUESTION_DELAY_RANGE if trigger_type != "manual" else None
                # Network probe IO runs WITHOUT holding transition_lock or state_lock so passive-signal
                # ingestion and admin manual state actions never suffer head-of-line blocking.
                results = await self.prober.probe_account(
                    account_id,
                    questions,
                    request_config,
                    account_hint=account,
                    account_custom_model=state.get("custom_model"),
                    inter_question_delay_range=inter_q_delay,
                )
                # Hold transition_lock (outer) across process_probe_run so slow remote state transitions
                # serialize cleanly without ever blocking state_lock for POST /api/passive-signals/codex.
                async with self.get_account_transition_lock(account_id):
                    async with self.get_account_state_lock(account_id):
                        apply_transitions = self.state_machine.get_state_epoch(account_id) == start_epoch
                    return await self.state_machine.process_probe_run(
                        account=account,
                        results=results,
                        trigger_type=effective_trigger,
                        record_to_history=True,
                        apply_state_transitions=apply_transitions,
                    )

    async def probe_single_account(
        self,
        account_id: int,
        *,
        trigger_type: str = "manual",
        account_hint: Optional[dict[str, Any]] = None,
    ) -> ProbeRunSummary:
        aid = int(account_id)
        self._mark_probing_start(aid)
        try:
            return await self._execute_probe_locked(aid, trigger_type=trigger_type, account_hint=account_hint)
        finally:
            self._mark_probing_end(aid)

    async def enqueue_batch_probe(
        self,
        account_ids: Optional[list[int]] = None,
        all_enabled: bool = False,
    ) -> int:
        targets: list[tuple[int, Optional[dict[str, Any]]]] = []
        if all_enabled:
            accounts = await self.sync_accounts(force=True)
            states = await self.db.get_all_account_states()
            for acc in accounts:
                if acc.get("id") is None:
                    continue
                aid = int(acc["id"])
                st = states.get(aid) or {}
                if st.get("mode") == "skip":
                    continue
                targets.append((aid, acc))
        else:
            for aid in account_ids or []:
                aid_int = int(aid)
                targets.append((aid_int, self._cached_accounts.get(aid_int)))

        queued = 0
        for aid, hint in targets:
            if aid in self._probing_accounts:
                continue
            self._spawn_probe(aid, trigger_type="batch", account_hint=hint)
            queued += 1
        return queued
