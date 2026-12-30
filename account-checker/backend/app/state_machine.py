from __future__ import annotations

import asyncio
import logging
import random
from datetime import datetime, timedelta
from typing import Any, Optional

from .database import Database
from .models import ProbeQuestionResult, ProbeRunSummary
from .notifier import Notifier
from .sub2api_client import Sub2APIClient, _UNSET
from .utils import (
    build_minor_degraded_notes,
    build_quarantine_notes,
    extract_account_group_ids,
    parse_iso,
    strip_plugin_note_lines,
    to_iso,
    utc_now,
)

logger = logging.getLogger(__name__)


def resolve_account_strategy(
    account: dict[str, Any],
    state: Optional[dict[str, Any]],
    settings: dict[str, Any],
) -> tuple[dict[str, Any], str]:
    """Return (resolved_strategy_dict, source: 'account'|'channel'|'default')."""
    strategies = settings.get("strategies") or []
    strategy_by_id = {str(s.get("id")): s for s in strategies if isinstance(s, dict) and s.get("id")}
    auto_sched = settings.get("auto_schedule") or {}

    chosen: Optional[dict[str, Any]] = None
    source = "default"

    # 1. Account-level override
    acc_strat_id = (state or {}).get("strategy_id")
    if acc_strat_id and str(acc_strat_id) in strategy_by_id:
        chosen = strategy_by_id[str(acc_strat_id)]
        source = "account"

    # 2. Channel / group policy
    if chosen is None:
        acc_group_ids = set(extract_account_group_ids(account))
        # Also include saved original_group_ids so quarantined accounts retain their channel policy
        for ogid in (state or {}).get("original_group_ids") or []:
            try:
                acc_group_ids.add(int(ogid))
            except (TypeError, ValueError):
                pass
        for policy in settings.get("channel_policies") or []:
            if not isinstance(policy, dict) or not policy.get("enabled", True):
                continue
            try:
                pgid = int(policy.get("group_id"))
            except (TypeError, ValueError):
                continue
            sid = str(policy.get("strategy_id") or "")
            if pgid in acc_group_ids and sid in strategy_by_id:
                chosen = strategy_by_id[sid]
                source = "channel"
                break

    # 3. Default strategy fallback
    if chosen is None:
        chosen = strategy_by_id.get("default") or (strategies[0] if strategies else {})
        source = "default"

    # Merge fallback parameters from auto_schedule
    resolved = {
        "id": str(chosen.get("id") or "default"),
        "name": str(chosen.get("name") or "标准降智检测"),
        "enabled": bool(chosen.get("enabled", True)),
        "min_interval_min": int(chosen.get("min_interval_min") or auto_sched.get("min_interval_min") or 20),
        "max_interval_min": int(chosen.get("max_interval_min") or auto_sched.get("max_interval_min") or 30),
        "question_ids": list(chosen.get("question_ids") or []),
        "consecutive_degraded_to_quarantine": int(
            chosen.get("consecutive_degraded_to_quarantine")
            if chosen.get("consecutive_degraded_to_quarantine") is not None
            else (auto_sched.get("consecutive_degraded_to_quarantine") or 1)
        ),
        "cooldown_days": float(
            chosen.get("cooldown_days")
            if chosen.get("cooldown_days") is not None
            else (auto_sched.get("cooldown_days") or 5.0)
        ),
        "recovery_pass_count": int(
            chosen.get("recovery_pass_count")
            if chosen.get("recovery_pass_count") is not None
            else (auto_sched.get("recovery_pass_count") or 1)
        ),
        "auto_stop_schedulable": bool(
            chosen.get("auto_stop_schedulable")
            if chosen.get("auto_stop_schedulable") is not None
            else auto_sched.get("auto_stop_schedulable", True)
        ),
        "auto_move_degraded_group": bool(
            chosen.get("auto_move_degraded_group")
            if chosen.get("auto_move_degraded_group") is not None
            else auto_sched.get("auto_move_degraded_group", True)
        ),
        "on_retest_fail": str(
            chosen.get("on_retest_fail") or auto_sched.get("on_retest_fail") or "extend_cooldown"
        ),
        "error_retry_min": int(auto_sched.get("error_retry_min") or 30),
    }
    if resolved["max_interval_min"] < resolved["min_interval_min"]:
        resolved["max_interval_min"] = resolved["min_interval_min"]
    return resolved, source


def select_questions_for_strategy(
    strategy: dict[str, Any],
    settings: dict[str, Any],
) -> list[dict[str, Any]]:
    all_questions = [q for q in (settings.get("questions") or []) if isinstance(q, dict) and q.get("enabled", True)]
    all_questions.sort(key=lambda q: (int(q.get("sort_order", 0)), str(q.get("id", ""))))
    configured_ids = strategy.get("question_ids") or []
    if not configured_ids:
        return all_questions
    q_map = {str(q.get("id")): q for q in all_questions}
    selected = [q_map[str(qid)] for qid in configured_ids if str(qid) in q_map]
    return selected if selected else all_questions


def select_minor_retest_questions(settings: dict[str, Any]) -> list[dict[str, Any]]:
    """Select ONLY the configured upstream_503 retest question (default q_candy) forced to role='judge'."""
    u503 = settings.get("upstream_503") or {}
    target_id = str(u503.get("retest_question_id") or "q_candy").strip() or "q_candy"
    all_questions = [q for q in (settings.get("questions") or []) if isinstance(q, dict)]
    all_questions.sort(key=lambda q: (int(q.get("sort_order", 0)), str(q.get("id", ""))))

    chosen: Optional[dict[str, Any]] = None
    for q in all_questions:
        if str(q.get("id") or "") == target_id:
            chosen = dict(q)
            break

    if chosen is None:
        for q in all_questions:
            if q.get("enabled", True) and str(q.get("role") or "judge") == "judge":
                chosen = dict(q)
                break

    if chosen is None and all_questions:
        chosen = dict(all_questions[0])

    if chosen is None:
        return []

    chosen["role"] = "judge"
    return [chosen]


def _get_all_special_group_ids(
    settings: dict[str, Any],
    state: Optional[dict[str, Any]] = None,
    *extra_ids: Optional[int],
) -> set[int]:
    naming = settings.get("naming") or {}
    ids: set[int] = set()
    for map_key in ("degraded_group_id_by_platform", "minor_degraded_group_id_by_platform"):
        for v in (naming.get(map_key) or {}).values():
            try:
                ids.add(int(v))
            except (TypeError, ValueError):
                pass
    if state:
        for state_key in ("degraded_group_id", "minor_group_id"):
            val = state.get(state_key)
            if val is not None:
                try:
                    ids.add(int(val))
                except (TypeError, ValueError):
                    pass
    for eid in extra_ids:
        if eid is not None:
            try:
                ids.add(int(eid))
            except (TypeError, ValueError):
                pass
    return ids


def determine_run_overall_status(
    results: list[ProbeQuestionResult],
) -> tuple[str, str, int, int]:
    total_count = len(results)
    passed_count = sum(1 for r in results if r.status == "normal")
    if total_count == 0:
        return "error", "未配置可用检测题目", 0, 0

    judge_results = [r for r in results if r.question_role == "judge"]
    if not judge_results:
        # Only observe questions present: never trigger degraded quarantine
        s503 = [r for r in results if r.status == "upstream_503"]
        if s503:
            return "upstream_503", "; ".join(f"{r.question_name}: {r.reason}" for r in s503), passed_count, total_count
        rl = [r for r in results if r.status == "rate_limited"]
        if rl:
            return "rate_limited", "; ".join(f"{r.question_name}: {r.reason}" for r in rl), passed_count, total_count
        errs = [r for r in results if r.status == "error"]
        if errs:
            return "error", "; ".join(f"{r.question_name}: {r.reason}" for r in errs), passed_count, total_count
        return "normal", "", passed_count, total_count

    degraded = [r for r in judge_results if r.status == "degraded"]
    if degraded:
        reason = "; ".join(f"{r.question_name}: {r.reason}" for r in degraded)
        return "degraded", reason, passed_count, total_count

    judge_503 = [r for r in judge_results if r.status == "upstream_503"]
    if judge_503:
        reason = "; ".join(f"{r.question_name}: {r.reason}" for r in judge_503)
        return "upstream_503", reason, passed_count, total_count

    any_judge_normal = any(r.status == "normal" for r in judge_results)
    if not any_judge_normal:
        all_503 = [r for r in results if r.status == "upstream_503"]
        if all_503:
            reason = "; ".join(f"{r.question_name}: {r.reason}" for r in all_503)
            return "upstream_503", reason, passed_count, total_count

    if all(r.status == "normal" for r in judge_results):
        return "normal", "", passed_count, total_count

    rate_limited = [r for r in judge_results if r.status == "rate_limited"]
    if rate_limited:
        reason = "; ".join(f"{r.question_name}: {r.reason}" for r in rate_limited)
        return "rate_limited", reason, passed_count, total_count

    errors = [r for r in judge_results if r.status == "error"]
    reason = "; ".join(f"{r.question_name}: {r.reason}" for r in errors) or "检测异常"
    return "error", reason, passed_count, total_count


UNSCHEDULABLE_PROBE_MODES = ("slow", "skip", "normal")
SLOW_PROBE_LOW_RATIO = 0.85
SLOW_PROBE_HIGH_RATIO = 1.50
STEADY_SLOW_ELIGIBLE_STATES = frozenset({"normal", "unknown", "error"})


def is_slow_probe_eligible(
    state: Optional[dict[str, Any]],
    *,
    health_state: Optional[str] = None,
) -> bool:
    """Return True iff the account is in a steady non-urgent state eligible for unschedulable slow/skip throttling.

    Urgent states (upstream_503, minor_degraded, degraded, recovering, quarantined, manual_hold) or any
    active anomaly streak (consecutive_503 > 0 or consecutive_degraded > 0) MUST NOT be slowed to 480m.
    """
    st = state or {}
    health = str(
        health_state if health_state is not None else (st.get("health_state") or "unknown")
    ).strip().lower()
    if health not in STEADY_SLOW_ELIGIBLE_STATES:
        return False
    if int(st.get("consecutive_503") or 0) > 0:
        return False
    if int(st.get("consecutive_degraded") or 0) > 0:
        return False
    return True


def get_unschedulable_probe_config(settings: dict[str, Any]) -> tuple[str, int]:
    auto_sched = settings.get("auto_schedule") or {}
    raw_mode = str(auto_sched.get("unschedulable_probe_mode") or "slow").strip().lower()
    mode = raw_mode if raw_mode in UNSCHEDULABLE_PROBE_MODES else "slow"
    raw_iv = auto_sched.get("unschedulable_interval_min")
    if raw_iv is None or isinstance(raw_iv, bool):
        iv = 480
    else:
        try:
            iv = int(raw_iv)
        except (TypeError, ValueError):
            iv = 480
    iv = max(60, min(2880, iv))
    return mode, iv


def compute_random_next_check(now: datetime, min_interval_min: int, max_interval_min: int) -> datetime:
    lo = max(1, int(min_interval_min))
    hi = max(lo, int(max_interval_min))
    delay_sec = random.uniform(lo * 60, hi * 60)
    return now + timedelta(seconds=delay_sec)


def compute_jittered_minutes(
    now: datetime,
    base_min: int,
    *,
    low_ratio: float = 0.85,
    high_ratio: float = 1.65,
    floor_min: int = 1,
) -> datetime:
    """Compute a jittered future timestamp around base_min minutes within [low_ratio, high_ratio]."""
    base = max(1, int(base_min))
    floor_sec = max(1, int(floor_min)) * 60.0
    lo_sec = max(floor_sec, base * 60.0 * float(low_ratio))
    hi_sec = max(lo_sec, base * 60.0 * float(high_ratio))
    delay_sec = random.uniform(lo_sec, hi_sec)
    return now + timedelta(seconds=delay_sec)


def compute_jittered_cooldown(now: datetime, cooldown_days: float) -> datetime:
    """Compute quarantine cooldown end >= cooldown_days with positive random anti-fingerprint stagger."""
    days = max(0.0, float(cooldown_days))
    if days <= 0.0:
        return now
    base_sec = days * 86400.0
    if days >= 1.0:
        # Never shorten full-day quarantine; add +0.5h ~ +6.0h (30m ~ 360m) positive stagger
        stagger_sec = random.uniform(0.5 * 3600.0, 6.0 * 3600.0)
    else:
        # Proportional +0% ~ +5% stagger so tiny unit-test cooldowns stay fast & bounded
        stagger_sec = random.uniform(0.0, base_sec * 0.05)
    return now + timedelta(seconds=base_sec + stagger_sec)


def compute_slow_next_check(now: datetime, interval_min: int) -> datetime:
    """Compute slow-probe next check with wide organic jitter (0.85x ~ 1.50x)."""
    base_min = max(60, int(interval_min))
    lo_sec = base_min * 60.0 * SLOW_PROBE_LOW_RATIO
    hi_sec = base_min * 60.0 * SLOW_PROBE_HIGH_RATIO
    delay_sec = random.uniform(lo_sec, hi_sec)
    return now + timedelta(seconds=delay_sec)


def compute_next_check_at(
    now: datetime,
    *,
    account: dict[str, Any],
    strategy: dict[str, Any],
    settings: dict[str, Any],
    retry_min: Optional[int] = None,
    state: Optional[dict[str, Any]] = None,
    health_state: Optional[str] = None,
) -> datetime:
    """Compute next_check_at for non-isolated states, honoring paused-account slow-probe protection
    ONLY when the account is in a steady non-urgent state."""
    unsched_mode, unsched_iv = get_unschedulable_probe_config(settings)
    if (
        account.get("schedulable") is False
        and unsched_mode == "slow"
        and is_slow_probe_eligible(state, health_state=health_state)
    ):
        return compute_slow_next_check(now, unsched_iv)
    if retry_min is not None:
        return compute_jittered_minutes(
            now,
            retry_min,
            low_ratio=0.85,
            high_ratio=1.85,
        )
    return compute_random_next_check(
        now,
        int(strategy.get("min_interval_min") or 20),
        int(strategy.get("max_interval_min") or 30),
    )


def is_account_due(state: dict[str, Any], now: Optional[datetime] = None) -> bool:
    """Return True if an account should be probed by the background scheduler at `now`."""
    now_dt = now or utc_now()
    if str(state.get("mode") or "auto") != "auto":
        return False

    health = str(state.get("health_state") or "unknown")
    if health == "manual_hold":
        return False

    if health == "quarantined":
        q_until = parse_iso(state.get("quarantine_until"))
        if q_until is not None and now_dt < q_until:
            return False
        next_chk = parse_iso(state.get("next_check_at"))
        if next_chk is not None and now_dt < next_chk:
            return False
        return True

    if health == "minor_degraded":
        minor_status = str(state.get("minor_retest_status") or "waiting")
        if minor_status == "waiting":
            retest_at = parse_iso(state.get("minor_retest_at"))
            if retest_at is not None and now_dt < retest_at:
                return False
            next_chk = parse_iso(state.get("next_check_at"))
            if next_chk is not None and now_dt < next_chk:
                return False
            return True
        next_chk = parse_iso(state.get("next_check_at"))
        if next_chk is None:
            return True
        return now_dt >= next_chk

    next_chk = parse_iso(state.get("next_check_at"))
    if next_chk is None:
        return True
    return now_dt >= next_chk


class AccountStateMachine:
    def __init__(self, db: Database, sub2api: Sub2APIClient, notifier: Notifier) -> None:
        self.db = db
        self.sub2api = sub2api
        self.notifier = notifier
        self._proxy_assignment_lock = asyncio.Lock()
        self._account_transition_locks: dict[int, asyncio.Lock] = {}
        self._account_state_locks: dict[int, asyncio.Lock] = {}
        self._account_state_epochs: dict[int, int] = {}

    def get_account_transition_lock(self, account_id: int) -> asyncio.Lock:
        """Per-account lock serializing slow remote state transitions (sub2api/proxy/notifier IO).

        Lock DAG: probe_lock -> transition_lock -> state_lock -> db._lock.
        Never held by fast passive-signal ingestion so remote IO never blocks POST /api/passive-signals/codex.
        """
        aid = int(account_id)
        lock = self._account_transition_locks.get(aid)
        if lock is None:
            lock = asyncio.Lock()
            self._account_transition_locks[aid] = lock
        return lock

    def get_account_state_lock(self, account_id: int) -> asyncio.Lock:
        """Lightweight per-account lock ONLY for pure local SQLite state reads/writes and epoch checks.

        STRICT INVARIANT: Never await any remote/network IO (sub2api, proxy test, notifier, prober)
        while holding state_lock, and never acquire transition_lock or probe_lock inside state_lock.
        """
        aid = int(account_id)
        lock = self._account_state_locks.get(aid)
        if lock is None:
            lock = asyncio.Lock()
            self._account_state_locks[aid] = lock
        return lock

    def get_state_epoch(self, account_id: int) -> int:
        return self._account_state_epochs.get(int(account_id), 0)

    def bump_state_epoch(self, account_id: int) -> int:
        aid = int(account_id)
        nxt = self._account_state_epochs.get(aid, 0) + 1
        self._account_state_epochs[aid] = nxt
        return nxt

    async def _remember_platform_group_id(
        self,
        map_key: str,
        platform: str,
        group_id: int,
        naming: dict[str, Any],
    ) -> None:
        mem_map = dict(naming.get(map_key) or {})
        mem_map[platform] = group_id
        naming[map_key] = mem_map

        latest_settings = await self.db.get_all_settings()
        latest_naming = dict(latest_settings.get("naming") or {})
        db_map = dict(latest_naming.get(map_key) or {})
        if db_map.get(platform) == group_id:
            return
        db_map[platform] = group_id
        latest_naming[map_key] = db_map
        await self.db.set_setting("naming", latest_naming)

    async def _resolve_platform_special_group_id(
        self,
        platform: str,
        settings: dict[str, Any],
        *,
        name_key: str,
        default_name: str,
        map_key: str,
        create_description: str,
    ) -> Optional[int]:
        naming = settings.setdefault("naming", {})
        plat = (platform or "openai").strip().lower()
        group_name = str(naming.get(name_key) or default_name).strip() or default_name
        id_map = dict(naming.get(map_key) or {})

        cached_id = id_map.get(plat)
        groups: list[dict[str, Any]] = []
        try:
            groups = await self.sub2api.list_all_groups()
        except Exception as exc:
            logger.warning("Failed to list groups when resolving '%s' group: %s", group_name, exc)

        if cached_id is not None:
            try:
                cid_int = int(cached_id)
                if not groups or any(int(g.get("id", -1)) == cid_int for g in groups):
                    return cid_int
            except (TypeError, ValueError):
                pass

        for g in groups:
            if (
                str(g.get("name") or "").strip() == group_name
                and str(g.get("platform") or "").strip().lower() == plat
                and g.get("id") is not None
            ):
                gid = int(g["id"])
                await self._remember_platform_group_id(map_key, plat, gid, naming)
                return gid

        try:
            created = await self.sub2api.create_group(group_name, plat, description=create_description)
            if created.get("id") is not None:
                gid = int(created["id"])
                await self._remember_platform_group_id(map_key, plat, gid, naming)
                return gid
        except Exception as exc:
            logger.error("Failed to create group '%s' for platform '%s': %s", group_name, plat, exc)
        return None

    async def _resolve_degraded_group_id(
        self,
        platform: str,
        settings: dict[str, Any],
    ) -> Optional[int]:
        return await self._resolve_platform_special_group_id(
            platform,
            settings,
            name_key="degraded_group_name",
            default_name="降智隔离",
            map_key="degraded_group_id_by_platform",
            create_description="由降智检测插件自动创建的降智隔离分组",
        )

    async def _resolve_minor_degraded_group_id(
        self,
        platform: str,
        settings: dict[str, Any],
    ) -> Optional[int]:
        return await self._resolve_platform_special_group_id(
            platform,
            settings,
            name_key="minor_degraded_group_name",
            default_name="微降智",
            map_key="minor_degraded_group_id_by_platform",
            create_description="由降智检测插件自动创建的微降智观察分组",
        )

    @staticmethod
    def _parse_positive_int_ids(raw_ids: Any) -> list[int]:
        out: list[int] = []
        if not isinstance(raw_ids, list):
            return out
        for item in raw_ids:
            if isinstance(item, bool):
                continue
            try:
                val = int(item)
            except (TypeError, ValueError):
                continue
            if val > 0 and val not in out:
                out.append(val)
        return out

    @staticmethod
    def _extract_proxy_id(account: dict[str, Any]) -> Optional[int]:
        raw = account.get("proxy_id")
        if raw is None or raw == "" or isinstance(raw, bool):
            return None
        try:
            pid = int(raw)
        except (TypeError, ValueError):
            return None
        return pid if pid > 0 else None

    async def _check_proxy_health(self, proxy_id: int) -> tuple[bool, str]:
        """Execute live Sub2API proxy health pre-check safely; never raises."""
        try:
            ok, msg = await self.sub2api.test_proxy(int(proxy_id))
            return bool(ok), str(msg or ("ok" if ok else "proxy health test failed"))
        except Exception as exc:
            logger.warning("Proxy health pre-check raised error for proxy #%s: %s", proxy_id, exc)
            return False, str(exc) or "proxy health check error"

    async def _get_ranked_isolation_proxy_ids(
        self,
        current_proxy_id: Optional[int],
        isolation_proxy_ids: list[int],
    ) -> list[int]:
        """Return active isolation proxy IDs sorted by (least load, configured order), or [] if already isolated/none."""
        ordered_ids = self._parse_positive_int_ids(isolation_proxy_ids)
        if not ordered_ids:
            return []

        proxies = await self.sub2api.list_all_proxies()
        active_by_id: dict[int, dict[str, Any]] = {}
        for p in proxies:
            if not isinstance(p, dict) or p.get("id") is None:
                continue
            try:
                pid = int(p["id"])
            except (TypeError, ValueError):
                continue
            status_str = str(p.get("status") or "active").strip().lower()
            if status_str == "active":
                active_by_id[pid] = p

        valid_ordered = [pid for pid in ordered_ids if pid in active_by_id]
        if not valid_ordered:
            return []

        if current_proxy_id is not None and int(current_proxy_id) in valid_ordered:
            return []

        counts: dict[int, int] = {pid: 0 for pid in valid_ordered}
        try:
            accounts = await self.sub2api.list_all_accounts()
            for acc in accounts:
                if not isinstance(acc, dict):
                    continue
                if str(acc.get("status") or "active").strip().lower() == "deleted":
                    continue
                apid = self._extract_proxy_id(acc)
                if apid is not None and apid in counts:
                    counts[apid] += 1
        except Exception as exc:
            logger.debug("Falling back to proxy metadata account_count while picking isolation proxy: %s", exc)
            for pid in valid_ordered:
                try:
                    counts[pid] = int(active_by_id[pid].get("account_count") or 0)
                except (TypeError, ValueError):
                    counts[pid] = 0

        order_index = {pid: idx for idx, pid in enumerate(valid_ordered)}
        return sorted(valid_ordered, key=lambda pid: (counts.get(pid, 0), order_index[pid]))

    async def _pick_isolation_proxy_id(
        self,
        current_proxy_id: Optional[int],
        isolation_proxy_ids: list[int],
    ) -> Optional[int]:
        """Pick the least-loaded active isolation proxy that passes live health test, or None if unavailable."""
        candidates = await self._get_ranked_isolation_proxy_ids(current_proxy_id, isolation_proxy_ids)
        for cand_pid in candidates:
            ok, _ = await self._check_proxy_health(cand_pid)
            if ok:
                return cand_pid
        return None

    async def _maybe_apply_isolation_proxy(
        self,
        *,
        account_id: int,
        account_name: str,
        fresh_account: dict[str, Any],
        state: dict[str, Any],
        settings: dict[str, Any],
        trigger_phase: str,
        now_iso: str,
    ) -> tuple[bool, Optional[int]]:
        """Switch account proxy to a live-verified isolation proxy when enabled; never raises or blocks quarantine."""
        if bool(state.get("isolation_proxy_applied")):
            return True, None

        iso_cfg = settings.get("isolation_proxy") or {}
        if not bool(iso_cfg.get("enabled", False)):
            return False, None
        if trigger_phase == "minor_degraded" and not bool(iso_cfg.get("apply_on_minor_degraded", False)):
            return False, None
        if trigger_phase == "quarantine" and not bool(iso_cfg.get("apply_on_quarantine", True)):
            return False, None

        iso_ids = self._parse_positive_int_ids(iso_cfg.get("isolation_proxy_ids"))
        if not iso_ids:
            return False, None

        cur_pid = self._extract_proxy_id(fresh_account)
        try:
            candidates = await self._get_ranked_isolation_proxy_ids(cur_pid, iso_ids)
        except Exception as exc:
            logger.warning("Failed to select isolation proxy for account %s: %s", account_id, exc)
            await self.db.add_log(
                "WARNING",
                "proxy_isolation",
                f"选择隔离代理失败（不影响分组隔离）: {exc}",
                account_id=account_id,
                account_name=account_name,
                details={"phase": trigger_phase, "current_proxy_id": cur_pid},
                created_at=now_iso,
            )
            return False, None

        if not candidates:
            return False, None

        target_pid: Optional[int] = None
        failed_tests: list[dict[str, Any]] = []
        for cand_pid in candidates:
            ok, test_msg = await self._check_proxy_health(cand_pid)
            if ok:
                target_pid = cand_pid
                break
            failed_tests.append({"proxy_id": cand_pid, "message": test_msg})
            logger.warning(
                "Isolation proxy #%s failed live health pre-check for account %s: %s",
                cand_pid,
                account_id,
                test_msg,
            )

        if target_pid is None:
            await self.db.add_log(
                "WARNING",
                "proxy_isolation",
                (
                    f"候选隔离代理均未通过实时健康检测 [isolation_proxy_all_unhealthy]，"
                    f"跳过代理切换并保持当前代理（不影响分组隔离）"
                ),
                account_id=account_id,
                account_name=account_name,
                details={
                    "event": "isolation_proxy_all_unhealthy",
                    "phase": trigger_phase,
                    "current_proxy_id": cur_pid,
                    "candidate_proxy_ids": candidates,
                    "failed_proxies": failed_tests,
                },
                created_at=now_iso,
            )
            return False, None

        try:
            await self.sub2api.update_account(account_id, proxy_id=target_pid)
        except Exception as exc:
            logger.warning(
                "Failed to switch account %s to isolation proxy #%s: %s",
                account_id,
                target_pid,
                exc,
            )
            await self.db.add_log(
                "WARNING",
                "proxy_isolation",
                f"切换隔离代理 #{target_pid} 失败（不影响分组隔离）: {exc}",
                account_id=account_id,
                account_name=account_name,
                details={"phase": trigger_phase, "from_proxy_id": cur_pid, "to_proxy_id": target_pid},
                created_at=now_iso,
            )
            return False, None

        phase_label = "微降智观察" if trigger_phase == "minor_degraded" else "降智隔离"
        from_label = f"#{cur_pid}" if cur_pid is not None else "直连"
        log_details: dict[str, Any] = {
            "phase": trigger_phase,
            "from_proxy_id": cur_pid,
            "to_proxy_id": target_pid,
        }
        if failed_tests:
            log_details["skipped_unhealthy_proxies"] = failed_tests
        await self.db.add_log(
            "INFO",
            "proxy_isolation",
            f"已自动切至隔离代理: 原代理 {from_label} -> 隔离代理 #{target_pid}（触发阶段: {phase_label}）",
            account_id=account_id,
            account_name=account_name,
            details=log_details,
            created_at=now_iso,
        )
        return True, target_pid

    async def _compute_effective_proxy_loads(
        self,
        loaded_proxies: dict[int, dict[str, Any]],
        *,
        exclude_account_id: Optional[int] = None,
        current_proxy_id: Optional[int] = None,
    ) -> tuple[dict[int, int], dict[int, dict[str, int]]]:
        """Compute effective load per proxy as the deduplicated UNION of:
        1) live/active accounts currently assigned proxy_id == pid in Sub2API, AND
        2) non-normal accounts in checker.db account_states whose original_proxy_id == pid (reserved seats).

        Excludes `exclude_account_id` itself and any deleted Sub2API accounts.
        """
        candidate_ids = set(loaded_proxies.keys())
        exclude_aid = int(exclude_account_id) if exclude_account_id is not None else None
        active_by_proxy: dict[int, set[int]] = {pid: set() for pid in candidate_ids}
        reserved_by_proxy: dict[int, set[int]] = {pid: set() for pid in candidate_ids}
        deleted_account_ids: set[int] = set()
        used_fallback_counts = False
        fallback_active_counts: dict[int, int] = {}

        try:
            accounts = await self.sub2api.list_all_accounts()
            anon_seq = -1
            for acc in accounts:
                if not isinstance(acc, dict):
                    continue
                raw_aid = acc.get("id")
                aid: Optional[int] = None
                if raw_aid is not None and raw_aid != "" and not isinstance(raw_aid, bool):
                    try:
                        aid = int(raw_aid)
                    except (TypeError, ValueError):
                        aid = None
                if str(acc.get("status") or "active").strip().lower() == "deleted":
                    if aid is not None:
                        deleted_account_ids.add(aid)
                    continue
                if exclude_aid is not None and aid == exclude_aid:
                    continue
                apid = self._extract_proxy_id(acc)
                if apid is not None and apid in active_by_proxy:
                    if aid is not None:
                        active_by_proxy[apid].add(aid)
                    else:
                        active_by_proxy[apid].add(anon_seq)
                        anon_seq -= 1
        except Exception as exc:
            used_fallback_counts = True
            logger.debug("Falling back to proxy metadata account_count while computing proxy load: %s", exc)
            for pid in candidate_ids:
                try:
                    base_cnt = max(0, int(loaded_proxies[pid].get("account_count") or 0))
                except (TypeError, ValueError):
                    base_cnt = 0
                if current_proxy_id is not None and pid == current_proxy_id and base_cnt > 0:
                    base_cnt -= 1
                fallback_active_counts[pid] = base_cnt

        try:
            all_states = await self.db.get_all_account_states()
            for st_aid, st in all_states.items():
                aid_int = int(st_aid)
                if exclude_aid is not None and aid_int == exclude_aid:
                    continue
                if aid_int in deleted_account_ids:
                    continue
                health = str(st.get("health_state") or "unknown").strip().lower()
                if health == "normal":
                    continue
                raw_orig = st.get("original_proxy_id")
                if raw_orig is None or raw_orig == "" or isinstance(raw_orig, bool):
                    continue
                try:
                    orig_pid_val = int(raw_orig)
                except (TypeError, ValueError):
                    continue
                if orig_pid_val > 0 and orig_pid_val in reserved_by_proxy:
                    reserved_by_proxy[orig_pid_val].add(aid_int)
        except Exception as exc:
            logger.debug("Failed to load reserved account_states while computing proxy load: %s", exc)

        effective_counts: dict[int, int] = {}
        breakdown: dict[int, dict[str, int]] = {}
        for pid in candidate_ids:
            reserved_set = reserved_by_proxy[pid]
            if not used_fallback_counts:
                active_set = active_by_proxy[pid]
                union_set = active_set | reserved_set
                eff = len(union_set)
                effective_counts[pid] = eff
                breakdown[pid] = {
                    "active": len(active_set),
                    "reserved": len(reserved_set),
                    "effective": eff,
                }
            else:
                base_active = fallback_active_counts.get(pid, 0)
                eff = base_active + len(reserved_set)
                effective_counts[pid] = eff
                breakdown[pid] = {
                    "active": base_active,
                    "reserved": len(reserved_set),
                    "effective": eff,
                }
        return effective_counts, breakdown

    async def _maybe_restore_original_proxy(
        self,
        *,
        account_id: int,
        account_name: str,
        fresh_account: Optional[dict[str, Any]] = None,
        state: dict[str, Any],
        settings: dict[str, Any],
        now_iso: str,
    ) -> Optional[int]:
        """Restore valid underloaded original_proxy_id on release, or assign an underloaded healthy clean proxy."""
        iso_cfg = settings.get("isolation_proxy") or {}
        if not bool(iso_cfg.get("enabled", False)):
            return None
        if not bool(iso_cfg.get("restore_original_on_release", True)):
            return None

        async with self._proxy_assignment_lock:
            return await self._maybe_restore_original_proxy_locked(
                account_id=account_id,
                account_name=account_name,
                fresh_account=fresh_account,
                state=state,
                settings=settings,
                now_iso=now_iso,
            )

    async def _maybe_restore_original_proxy_locked(
        self,
        *,
        account_id: int,
        account_name: str,
        fresh_account: Optional[dict[str, Any]] = None,
        state: dict[str, Any],
        settings: dict[str, Any],
        now_iso: str,
    ) -> Optional[int]:
        iso_cfg = settings.get("isolation_proxy") or {}
        iso_ids = self._parse_positive_int_ids(iso_cfg.get("isolation_proxy_ids"))
        iso_set = set(iso_ids)
        recovery_ids = [
            pid
            for pid in self._parse_positive_int_ids(iso_cfg.get("recovery_proxy_ids"))
            if pid not in iso_set
        ]
        recovery_set = set(recovery_ids)

        raw_max_cap = iso_cfg.get("recovery_max_accounts_per_proxy")
        if raw_max_cap is None:
            raw_max_cap = iso_cfg.get("max_accounts_per_recovery_proxy")
        if raw_max_cap is None or isinstance(raw_max_cap, bool):
            max_cap = 3
        else:
            try:
                max_cap = int(raw_max_cap)
            except (TypeError, ValueError):
                max_cap = 3
        max_cap = max(1, min(20, max_cap))

        acc_obj = fresh_account
        if acc_obj is None:
            try:
                acc_obj = await self.sub2api.get_account(account_id)
            except Exception:
                acc_obj = state.get("cached_account") or {}
        cur_pid = self._extract_proxy_id(acc_obj)

        orig_pid: Optional[int] = None
        raw_orig_pid = state.get("original_proxy_id")
        if raw_orig_pid is not None and raw_orig_pid != "" and not isinstance(raw_orig_pid, bool):
            try:
                parsed_orig = int(raw_orig_pid)
                if parsed_orig > 0:
                    orig_pid = parsed_orig
            except (TypeError, ValueError):
                orig_pid = None

        iso_applied = bool(state.get("isolation_proxy_applied"))
        on_isolation_proxy = cur_pid is not None and cur_pid in iso_set

        active_by_id: Optional[dict[int, dict[str, Any]]] = None
        effective_loads_cache: Optional[tuple[dict[int, int], dict[int, dict[str, int]]]] = None
        tested_unhealthy: dict[int, str] = {}

        async def _load_active_proxies(action_desc: str, details: dict[str, Any]) -> Optional[dict[int, dict[str, Any]]]:
            nonlocal active_by_id
            if active_by_id is not None:
                return active_by_id
            try:
                proxies = await self.sub2api.list_all_proxies()
            except Exception as exc:
                logger.warning("Failed to list proxies when %s for account %s: %s", action_desc, account_id, exc)
                await self.db.add_log(
                    "WARNING",
                    "proxy_isolation",
                    f"{action_desc}失败（获取代理列表异常）: {exc}",
                    account_id=account_id,
                    account_name=account_name,
                    details=details,
                    created_at=now_iso,
                )
                return None
            loaded: dict[int, dict[str, Any]] = {}
            for p in proxies:
                if not isinstance(p, dict) or p.get("id") is None:
                    continue
                try:
                    pid = int(p["id"])
                except (TypeError, ValueError):
                    continue
                if str(p.get("status") or "active").strip().lower() == "active":
                    loaded[pid] = p
            active_by_id = loaded
            return active_by_id

        async def _get_effective_loads(
            loaded_proxies: dict[int, dict[str, Any]],
        ) -> tuple[dict[int, int], dict[int, dict[str, int]]]:
            nonlocal effective_loads_cache
            if effective_loads_cache is None:
                effective_loads_cache = await self._compute_effective_proxy_loads(
                    loaded_proxies,
                    exclude_account_id=account_id,
                    current_proxy_id=cur_pid,
                )
            return effective_loads_cache

        orig_unavailable = False
        orig_unhealthy = False
        orig_unhealthy_reason = ""
        orig_overloaded = False
        orig_overloaded_load = 0
        orig_overloaded_bd: dict[str, int] = {"active": 0, "reserved": 0, "effective": 0}

        # Path 1: Restore valid saved original_proxy_id (non-isolation, active, effective load < max_cap, AND live healthy)
        if orig_pid is not None and orig_pid not in iso_set and (iso_applied or on_isolation_proxy):
            loaded_proxies = await _load_active_proxies(
                f"解除隔离恢复原代理 #{orig_pid}",
                {"original_proxy_id": orig_pid, "current_proxy_id": cur_pid},
            )
            if loaded_proxies is None:
                return None

            matched = loaded_proxies.get(orig_pid)
            if matched is not None:
                if cur_pid == orig_pid:
                    return orig_pid
                effective_counts, load_breakdown = await _get_effective_loads(loaded_proxies)
                orig_load = effective_counts.get(orig_pid, 0)
                orig_bd = load_breakdown.get(orig_pid, {"active": 0, "reserved": 0, "effective": orig_load})

                if orig_load >= max_cap:
                    orig_overloaded = True
                    orig_overloaded_load = orig_load
                    orig_overloaded_bd = orig_bd
                    logger.warning(
                        "original_proxy_overloaded: original proxy #%s for account %s has effective load %d "
                        "(active=%d, reserved=%d) >= cap %d; redirecting to recovery proxy pool",
                        orig_pid,
                        account_id,
                        orig_load,
                        orig_bd["active"],
                        orig_bd["reserved"],
                        max_cap,
                    )
                    await self.db.add_log(
                        "WARNING",
                        "proxy_isolation",
                        (
                            f"原代理 #{orig_pid} 已满载（有效负载 {orig_load}/{max_cap}，"
                            f"活跃 {orig_bd['active']} + 预留 {orig_bd['reserved']}）[original_proxy_overloaded]，"
                            f"拒绝继续堆叠，将改分配低负载健康复出代理"
                        ),
                        account_id=account_id,
                        account_name=account_name,
                        details={
                            "event": "original_proxy_overloaded",
                            "original_proxy_id": orig_pid,
                            "current_proxy_id": cur_pid,
                            "effective_load": orig_load,
                            "active_load": orig_bd["active"],
                            "reserved_load": orig_bd["reserved"],
                            "recovery_max_accounts_per_proxy": max_cap,
                        },
                        created_at=now_iso,
                    )
                else:
                    orig_ok, orig_test_msg = await self._check_proxy_health(orig_pid)
                    if orig_ok:
                        try:
                            await self.sub2api.update_account(account_id, proxy_id=orig_pid)
                        except Exception as exc:
                            logger.warning(
                                "Failed to restore original proxy #%s for account %s: %s",
                                orig_pid,
                                account_id,
                                exc,
                            )
                            await self.db.add_log(
                                "WARNING",
                                "proxy_isolation",
                                f"解除隔离恢复原代理 #{orig_pid} 失败: {exc}",
                                account_id=account_id,
                                account_name=account_name,
                                details={"original_proxy_id": orig_pid, "current_proxy_id": cur_pid},
                                created_at=now_iso,
                            )
                            return None

                        await self.db.add_log(
                            "INFO",
                            "proxy_isolation",
                            f"解除隔离：已自动切回并恢复原代理 #{orig_pid} ({matched.get('name') or f'#{orig_pid}'})",
                            account_id=account_id,
                            account_name=account_name,
                            details={
                                "restored_proxy_id": orig_pid,
                                "from_proxy_id": cur_pid,
                                "proxy_name": matched.get("name"),
                                "proxy_test_message": orig_test_msg,
                                "proxy_load_before": orig_load,
                                "active_load_before": orig_bd["active"],
                                "reserved_load_before": orig_bd["reserved"],
                                "recovery_max_accounts_per_proxy": max_cap,
                                "mode": "original_proxy",
                            },
                            created_at=now_iso,
                        )
                        return orig_pid

                    tested_unhealthy[orig_pid] = orig_test_msg
                    orig_unhealthy = True
                    orig_unhealthy_reason = orig_test_msg
                    logger.warning(
                        "original_proxy_unhealthy: original proxy #%s for account %s failed live health check (%s); "
                        "checking recovery proxy pool",
                        orig_pid,
                        account_id,
                        orig_test_msg,
                    )
                    if not on_isolation_proxy:
                        await self.db.add_log(
                            "WARNING",
                            "proxy_isolation",
                            f"原代理 #{orig_pid} 实时健康检测失败 ({orig_test_msg}) [original_proxy_unhealthy]，跳过代理恢复（保持当前代理）",
                            account_id=account_id,
                            account_name=account_name,
                            details={
                                "event": "original_proxy_unhealthy",
                                "original_proxy_id": orig_pid,
                                "current_proxy_id": cur_pid,
                                "test_message": orig_test_msg,
                            },
                            created_at=now_iso,
                        )
                        return None
                    if recovery_ids:
                        await self.db.add_log(
                            "WARNING",
                            "proxy_isolation",
                            f"原代理 #{orig_pid} 实时健康检测失败 ({orig_test_msg}) [original_proxy_unhealthy]，将尝试从复出好代理池自动切换",
                            account_id=account_id,
                            account_name=account_name,
                            details={
                                "event": "original_proxy_unhealthy",
                                "original_proxy_id": orig_pid,
                                "current_proxy_id": cur_pid,
                                "test_message": orig_test_msg,
                            },
                            created_at=now_iso,
                        )
            else:
                orig_unavailable = True
                logger.warning(
                    "Original proxy #%s for account %s is deleted or inactive; checking recovery proxy pool",
                    orig_pid,
                    account_id,
                )
                if not on_isolation_proxy:
                    await self.db.add_log(
                        "WARNING",
                        "proxy_isolation",
                        f"原代理 #{orig_pid} 已删除或非活跃状态，跳过代理恢复（保持当前代理）",
                        account_id=account_id,
                        account_name=account_name,
                        details={"original_proxy_id": orig_pid, "current_proxy_id": cur_pid},
                        created_at=now_iso,
                    )
                    return None
                if recovery_ids:
                    await self.db.add_log(
                        "WARNING",
                        "proxy_isolation",
                        f"原代理 #{orig_pid} 已删除或非活跃状态，将尝试从复出好代理池自动切换",
                        account_id=account_id,
                        account_name=account_name,
                        details={"original_proxy_id": orig_pid, "current_proxy_id": cur_pid},
                        created_at=now_iso,
                    )

        # Path 2: Recovery proxy selection with reserved-seat accounting, hard cap, and clean-pool spillover
        if (on_isolation_proxy and recovery_ids) or (orig_overloaded and (on_isolation_proxy or iso_applied)):
            loaded_proxies = await _load_active_proxies(
                "复出自动逃离隔离代理",
                {"current_proxy_id": cur_pid, "original_proxy_id": orig_pid, "recovery_proxy_ids": recovery_ids},
            )
            if loaded_proxies is None:
                return None

            def _is_eligible_overflow_proxy(proxy_obj: dict[str, Any]) -> bool:
                raw_name = str(proxy_obj.get("name") or "").strip()
                lower_name = raw_name.lower()
                if raw_name.startswith("差"):
                    return False
                blocked_tokens = (
                    "停用",
                    "隔离",
                    "差-",
                    "差_",
                    "台湾",
                    "录入",
                    "hinet",
                    "onboard",
                    "decomm",
                    "quarantine",
                )
                return not any(tok in raw_name or tok in lower_name for tok in blocked_tokens)

            valid_recovery = [pid for pid in recovery_ids if pid in loaded_proxies]
            other_clean = [
                pid
                for pid in sorted(loaded_proxies.keys())
                if pid not in iso_set
                and pid not in recovery_set
                and _is_eligible_overflow_proxy(loaded_proxies[pid])
            ]

            if not valid_recovery and not orig_overloaded:
                if orig_unhealthy:
                    prefix = f"原代理 #{orig_pid} 实时健康检测失败 [original_proxy_unhealthy]；"
                elif orig_unavailable:
                    prefix = f"原代理 #{orig_pid} 已删除或非活跃；"
                else:
                    prefix = ""
                await self.db.add_log(
                    "WARNING",
                    "proxy_isolation",
                    f"{prefix}账号解除隔离但仍位于隔离代理 #{cur_pid}，已配置的复出好代理池均已删除或非活跃，请检查 recovery_proxy_ids 并手动更换",
                    account_id=account_id,
                    account_name=account_name,
                    details={
                        "current_proxy_id": cur_pid,
                        "original_proxy_id": orig_pid,
                        "recovery_proxy_ids": recovery_ids,
                    },
                    created_at=now_iso,
                )
                return None

            if not valid_recovery and not other_clean:
                await self.db.add_log(
                    "WARNING",
                    "proxy_isolation",
                    f"原代理 #{orig_pid} 已满载且无可用干净代理，保持当前代理 #{cur_pid}",
                    account_id=account_id,
                    account_name=account_name,
                    details={
                        "current_proxy_id": cur_pid,
                        "original_proxy_id": orig_pid,
                        "recovery_proxy_ids": recovery_ids,
                    },
                    created_at=now_iso,
                )
                return None

            counts, load_breakdown = await _get_effective_loads(loaded_proxies)
            order_index = {pid: idx for idx, pid in enumerate(recovery_ids)}

            target_pid: Optional[int] = None
            target_test_msg = ""
            selection_mode = "recovery_pool"
            failed_recovery_tests: list[dict[str, Any]] = []
            tested_candidates: list[int] = []

            async def _pick_first_healthy(candidates: list[int], tier_label: str) -> Optional[int]:
                nonlocal target_test_msg
                for cand_pid in candidates:
                    if cand_pid in tested_unhealthy:
                        continue
                    tested_candidates.append(cand_pid)
                    ok, test_msg = await self._check_proxy_health(cand_pid)
                    if ok:
                        target_test_msg = test_msg
                        return cand_pid
                    tested_unhealthy[cand_pid] = test_msg
                    failed_recovery_tests.append({"proxy_id": cand_pid, "message": test_msg})
                    logger.warning(
                        "%s proxy #%s failed live health pre-check for account %s: %s",
                        tier_label,
                        cand_pid,
                        account_id,
                        test_msg,
                    )
                return None

            # Tier 1: Configured recovery_proxy_ids strictly under max_cap, lowest effective load first
            tier1_candidates = sorted(
                [pid for pid in valid_recovery if counts.get(pid, 0) < max_cap and pid not in tested_unhealthy],
                key=lambda pid: (counts.get(pid, 0), order_index[pid]),
            )
            target_pid = await _pick_first_healthy(tier1_candidates, "Recovery")

            any_recovery_at_cap = any(counts.get(pid, 0) >= max_cap for pid in valid_recovery)

            # Tier 2: Spillover to other active non-quarantine proxies strictly under max_cap
            # Triggered when configured recovery pool has full proxies (no underloaded healthy recovery proxy)
            # or when original_proxy_id was overloaded with no configured recovery pool.
            if target_pid is None and (any_recovery_at_cap or (orig_overloaded and not valid_recovery)):
                tier2_candidates = sorted(
                    [pid for pid in other_clean if counts.get(pid, 0) < max_cap and pid not in tested_unhealthy],
                    key=lambda pid: (counts.get(pid, 0), pid),
                )
                picked_clean = await _pick_first_healthy(tier2_candidates, "Clean spillover")
                if picked_clean is not None:
                    target_pid = picked_clean
                    selection_mode = "clean_pool_spillover"

            # Tier 3: Last-resort fallback ONLY when EVERY clean proxy in the entire pool is at/above max_cap
            if target_pid is None and (any_recovery_at_cap or orig_overloaded):
                all_clean_remaining = [
                    pid
                    for pid in (*valid_recovery, *other_clean)
                    if pid not in tested_unhealthy
                ]
                tier3_candidates = sorted(
                    all_clean_remaining,
                    key=lambda pid: (
                        counts.get(pid, 0),
                        0 if pid in recovery_set else 1,
                        order_index.get(pid, pid),
                    ),
                )
                picked_last_resort = await _pick_first_healthy(tier3_candidates, "Overloaded fallback")
                if picked_last_resort is not None:
                    target_pid = picked_last_resort
                    selection_mode = "overloaded_fallback"

            if target_pid is None:
                logger.warning(
                    "recovery_proxy_all_unhealthy: all candidate recovery proxies %s failed live health check "
                    "for account %s; keeping current proxy #%s",
                    tested_candidates or valid_recovery,
                    account_id,
                    cur_pid,
                )
                if orig_overloaded:
                    prefix = f"原代理 #{orig_pid} 已满载 ({orig_overloaded_load}/{max_cap})；"
                elif orig_unhealthy:
                    prefix = f"原代理 #{orig_pid} 实时健康检测失败 [original_proxy_unhealthy]；"
                elif orig_unavailable:
                    prefix = f"原代理 #{orig_pid} 已删除或非活跃；"
                else:
                    prefix = ""
                await self.db.add_log(
                    "WARNING",
                    "proxy_isolation",
                    (
                        f"{prefix}复出好代理池所有候选代理均未通过实时健康检测 [recovery_proxy_all_unhealthy]，"
                        f"已拒绝盲目切换并保持当前代理 #{cur_pid}，账号解除隔离流程正常完成，请检查代理状态"
                    ),
                    account_id=account_id,
                    account_name=account_name,
                    details={
                        "event": "recovery_proxy_all_unhealthy",
                        "current_proxy_id": cur_pid,
                        "original_proxy_id": orig_pid,
                        "recovery_proxy_ids": valid_recovery,
                        "tested_proxy_ids": tested_candidates,
                        "failed_proxies": failed_recovery_tests,
                    },
                    created_at=now_iso,
                )
                return None

            target_count = counts.get(target_pid, 0)
            target_bd = load_breakdown.get(target_pid, {"active": target_count, "reserved": 0, "effective": target_count})
            target_name = loaded_proxies[target_pid].get("name") or f"#{target_pid}"
            all_at_cap = target_count >= max_cap

            if all_at_cap:
                logger.warning(
                    "recovery_proxy_all_clean_full: every active clean proxy is at/above cap %d for account %s; "
                    "falling back to lowest-loaded healthy proxy #%s (effective=%d, active=%d, reserved=%d)",
                    max_cap,
                    account_id,
                    target_pid,
                    target_count,
                    target_bd["active"],
                    target_bd["reserved"],
                )

            if target_pid == cur_pid:
                return target_pid

            try:
                await self.sub2api.update_account(account_id, proxy_id=target_pid)
            except Exception as exc:
                logger.warning(
                    "Failed to switch account %s from proxy #%s to recovery proxy #%s: %s",
                    account_id,
                    cur_pid,
                    target_pid,
                    exc,
                )
                await self.db.add_log(
                    "WARNING",
                    "proxy_isolation",
                    f"复出自动逃离隔离代理失败 (#{cur_pid} -> #{target_pid}): {exc}",
                    account_id=account_id,
                    account_name=account_name,
                    details={"from_proxy_id": cur_pid, "to_proxy_id": target_pid, "original_proxy_id": orig_pid},
                    created_at=now_iso,
                )
                return None

            if orig_overloaded:
                reason_note = (
                    f"原代理 #{orig_pid} 已满载（有效负载 {orig_overloaded_load}/{max_cap}，"
                    f"活跃 {orig_overloaded_bd['active']} + 预留 {orig_overloaded_bd['reserved']}）"
                )
            elif orig_unhealthy:
                reason_note = f"原代理 #{orig_pid} 实时检测不可用 ({orig_unhealthy_reason})"
            elif orig_unavailable:
                reason_note = f"原代理 #{orig_pid} 已失效"
            elif orig_pid is not None and orig_pid in iso_set:
                reason_note = f"原代理 #{orig_pid} 属隔离代理"
            else:
                reason_note = "原代理缺失或属隔离代理"

            if all_at_cap:
                log_level = "WARNING"
                log_msg = (
                    f"复出自动逃离隔离代理: #{cur_pid} -> 复出好代理 #{target_pid} ({target_name})"
                    f"（{reason_note}；复出好代理池均已达单代理上限 {max_cap} 且全池无空闲干净代理，"
                    f"已选负载最轻代理 #{target_pid}，当前有效负载 {target_count} 号：活跃 {target_bd['active']} + 预留 {target_bd['reserved']}）"
                )
            elif selection_mode == "clean_pool_spillover":
                log_level = "INFO"
                log_msg = (
                    f"复出自动逃离隔离代理: #{cur_pid} -> 干净备用代理 #{target_pid} ({target_name})"
                    f"（{reason_note}；已配置复出好代理池均已达上限 {max_cap}，已自动溢出至低负载干净代理，"
                    f"当前有效负载 {target_count}/{max_cap}：活跃 {target_bd['active']} + 预留 {target_bd['reserved']}）"
                )
            else:
                log_level = "INFO"
                log_msg = (
                    f"复出自动逃离隔离代理: #{cur_pid} -> 复出好代理 #{target_pid} ({target_name})"
                    f"（{reason_note}，当前有效负载 {target_count}/{max_cap}：活跃 {target_bd['active']} + 预留 {target_bd['reserved']}）"
                )

            rec_details: dict[str, Any] = {
                "from_proxy_id": cur_pid,
                "to_proxy_id": target_pid,
                "proxy_name": target_name,
                "proxy_test_message": target_test_msg,
                "original_proxy_id": orig_pid,
                "proxy_load_before": target_count,
                "active_load_before": target_bd["active"],
                "reserved_load_before": target_bd["reserved"],
                "recovery_max_accounts_per_proxy": max_cap,
                "all_at_cap": all_at_cap,
                "mode": selection_mode,
            }
            if failed_recovery_tests:
                rec_details["skipped_unhealthy_proxies"] = failed_recovery_tests

            await self.db.add_log(
                log_level,
                "proxy_isolation",
                log_msg,
                account_id=account_id,
                account_name=account_name,
                details=rec_details,
                created_at=now_iso,
            )
            return target_pid

        # Path 3: Account is still on isolation proxy, no valid orig_pid, AND recovery_proxy_ids is empty
        if on_isolation_proxy and not recovery_ids:
            if orig_unhealthy:
                prefix = f"原代理 #{orig_pid} 实时健康检测失败 ({orig_unhealthy_reason}) [original_proxy_unhealthy]；"
            elif orig_unavailable:
                prefix = f"原代理 #{orig_pid} 已删除或非活跃；"
            else:
                prefix = ""
            await self.db.add_log(
                "WARNING",
                "proxy_isolation",
                f"{prefix}账号解除隔离但仍位于隔离代理 #{cur_pid}，且未配置复出好代理池，请手动更换或配置 recovery_proxy_ids",
                account_id=account_id,
                account_name=account_name,
                details={
                    "event": "original_proxy_unhealthy" if orig_unhealthy else "recovery_pool_empty",
                    "current_proxy_id": cur_pid,
                    "original_proxy_id": orig_pid,
                    "isolation_proxy_ids": iso_ids,
                },
                created_at=now_iso,
            )
            return None

        return None

    def _snapshot_original_context(
        self,
        *,
        fresh_account: dict[str, Any],
        state: dict[str, Any],
        settings: dict[str, Any],
        extra_special_ids: tuple[Optional[int], ...] = (),
    ) -> tuple[list[int], str, Optional[int], Optional[int], bool]:
        """Safely preserve original groups, notes, schedulable & proxy across normal -> minor_degraded -> quarantined."""
        naming = settings.get("naming") or {}
        note_tag = str(naming.get("note_tag") or "[降智隔离]")
        minor_note_tag = str(naming.get("minor_note_tag") or "[微降智-503观察]")

        prev_state = str(state.get("health_state") or "unknown")
        already_isolated = prev_state in ("minor_degraded", "quarantined", "recovering", "manual_hold")
        special_group_ids = _get_all_special_group_ids(settings, state, *extra_special_ids)

        current_group_ids = extract_account_group_ids(fresh_account)
        non_special_current = [gid for gid in current_group_ids if gid not in special_group_ids]
        cur_proxy_id = self._extract_proxy_id(fresh_account)

        saved_orig_gids: list[int] = []
        for g in state.get("original_group_ids") or []:
            try:
                gid_int = int(g)
            except (TypeError, ValueError):
                continue
            if gid_int not in special_group_ids and gid_int not in saved_orig_gids:
                saved_orig_gids.append(gid_int)

        if already_isolated:
            if saved_orig_gids:
                original_group_ids = saved_orig_gids
            elif non_special_current:
                original_group_ids = non_special_current
            else:
                original_group_ids = []
            original_notes = state.get("original_notes")
            if original_notes is None:
                original_notes = strip_plugin_note_lines(
                    fresh_account.get("notes"),
                    note_tag,
                    extra_tags=[minor_note_tag],
                )
            saved_orig_sched = state.get("original_schedulable")
            original_schedulable: Optional[int] = (
                None if saved_orig_sched is None else (1 if bool(saved_orig_sched) else 0)
            )
            saved_orig_pid = state.get("original_proxy_id")
            if saved_orig_pid is not None and saved_orig_pid != "":
                try:
                    original_proxy_id: Optional[int] = int(saved_orig_pid)
                except (TypeError, ValueError):
                    original_proxy_id = None
            elif bool(state.get("isolation_proxy_applied")):
                original_proxy_id = None
            else:
                iso_ids = set(
                    self._parse_positive_int_ids((settings.get("isolation_proxy") or {}).get("isolation_proxy_ids"))
                )
                original_proxy_id = cur_proxy_id if (cur_proxy_id is not None and cur_proxy_id not in iso_ids) else None
        else:
            original_group_ids = non_special_current
            original_notes = strip_plugin_note_lines(
                fresh_account.get("notes"),
                note_tag,
                extra_tags=[minor_note_tag],
            )
            original_schedulable = 1 if fresh_account.get("schedulable", True) else 0
            iso_ids = set(
                self._parse_positive_int_ids((settings.get("isolation_proxy") or {}).get("isolation_proxy_ids"))
            )
            original_proxy_id = cur_proxy_id if (cur_proxy_id is not None and cur_proxy_id not in iso_ids) else None

        return original_group_ids, str(original_notes or ""), original_schedulable, original_proxy_id, already_isolated

    async def enter_minor_degraded(
        self,
        *,
        account: dict[str, Any],
        state: dict[str, Any],
        settings: dict[str, Any],
        reason: str,
        retest_wait_min: Optional[int] = None,
        now: Optional[datetime] = None,
        manual: bool = False,
    ) -> dict[str, Any]:
        now_dt = now or utc_now()
        now_iso = to_iso(now_dt) or ""
        account_id = int(account["id"])
        account_name = str(account.get("name") or f"#{account_id}")
        platform = str(account.get("platform") or "openai").lower()
        naming = settings.get("naming") or {}
        auto_sched = settings.get("auto_schedule") or {}
        u503 = settings.get("upstream_503") or {}
        note_tag = str(naming.get("note_tag") or "[降智隔离]")
        minor_note_tag = str(naming.get("minor_note_tag") or "[微降智-503观察]")
        minor_group_name = str(naming.get("minor_degraded_group_name") or "微降智").strip() or "微降智"

        wait_min = max(1, int(retest_wait_min if retest_wait_min is not None else (u503.get("retest_wait_min") or 60)))
        retest_dt = compute_jittered_minutes(now_dt, wait_min, low_ratio=0.85, high_ratio=1.55)
        retest_iso = to_iso(retest_dt) or ""
        effective_wait_min = max(1, round((retest_dt - now_dt).total_seconds() / 60))

        fresh_account = account
        try:
            fresh_account = await self.sub2api.get_account(account_id)
        except Exception:
            pass

        prev_state = str(state.get("health_state") or "unknown")
        minor_group_id = await self._resolve_minor_degraded_group_id(platform, settings)

        (
            original_group_ids,
            original_notes,
            original_schedulable,
            original_proxy_id,
            already_isolated,
        ) = self._snapshot_original_context(
            fresh_account=fresh_account,
            state=state,
            settings=settings,
            extra_special_ids=(minor_group_id,),
        )

        # 1. Optionally stop scheduling while waiting for candy retest
        disable_sched = bool(u503.get("disable_scheduling_while_waiting", True))
        if disable_sched:
            try:
                await self.sub2api.set_schedulable(account_id, False)
            except Exception as exc:
                logger.error("Failed to disable schedulable on minor_degraded for account %s: %s", account_id, exc)
                await self.db.add_log(
                    "ERROR",
                    "upstream_503",
                    f"微降智停单失败: {exc}",
                    account_id=account_id,
                    account_name=account_name,
                )

        # 2. Move into minor_degraded group & annotate notes safely
        new_group_ids: Any = _UNSET
        if minor_group_id is not None:
            mode = str(u503.get("minor_group_mode") or "replace").lower()
            if mode in ("keep_and_add", "append"):
                new_group_ids = list(dict.fromkeys([*original_group_ids, int(minor_group_id)]))
            else:
                new_group_ids = [int(minor_group_id)]

        new_notes: Any = _UNSET
        if naming.get("annotate_notes", True):
            new_notes = build_minor_degraded_notes(
                base_notes=fresh_account.get("notes") if already_isolated else original_notes,
                minor_note_tag=minor_note_tag,
                entered_at=now_dt,
                reason=reason,
                retest_at=retest_dt,
                passed_stay=False,
                extra_tags=[note_tag],
            )

        if new_group_ids is not _UNSET or new_notes is not _UNSET:
            try:
                await self.sub2api.update_account(
                    account_id,
                    notes=new_notes,
                    group_ids=new_group_ids,
                )
            except Exception as exc:
                logger.error("Failed to update group/notes on minor_degraded for account %s: %s", account_id, exc)
                await self.db.add_log(
                    "ERROR",
                    "upstream_503",
                    f"更新微降智分组/备注失败: {exc}",
                    account_id=account_id,
                    account_name=account_name,
                )

        # 3. Optionally switch proxy to isolation proxy pool (never blocks group isolation)
        iso_applied, _switched_pid = await self._maybe_apply_isolation_proxy(
            account_id=account_id,
            account_name=account_name,
            fresh_account=fresh_account,
            state=state,
            settings=settings,
            trigger_phase="minor_degraded",
            now_iso=now_iso,
        )

        state_patch: dict[str, Any] = {
            "health_state": "minor_degraded",
            "original_group_ids": original_group_ids,
            "original_notes": original_notes,
            "original_schedulable": original_schedulable,
            "original_proxy_id": original_proxy_id,
            "isolation_proxy_applied": 1 if iso_applied else 0,
            "minor_group_id": minor_group_id,
            "minor_entered_at": now_iso,
            "minor_retest_at": retest_iso,
            "minor_retest_status": "waiting",
            "minor_reason": reason,
            "next_check_at": retest_iso,
        }
        if prev_state in ("quarantined", "recovering", "manual_hold"):
            state_patch.update(
                {
                    "recovery_pass_count": 0,
                    "retest_fail_count": 0,
                    "quarantine_started_at": None,
                    "quarantine_until": None,
                    "quarantine_reason": "",
                }
            )

        action_label = "手动移入微降智" if manual else "进入微降智观察"
        async with self.get_account_state_lock(account_id):
            updated = await self.db.update_account_state(account_id, **state_patch)
            self.bump_state_epoch(account_id)
            await self.db.record_state_transition(
                account_id,
                prev_state,
                "minor_degraded",
                reason=reason,
                at=now_dt,
            )
            await self.db.add_log(
                "WARNING",
                "upstream_503",
                f"{action_label}: {reason}（移入 {minor_group_name}，等待约 {effective_wait_min} 分钟后于 {retest_iso} 执行糖果复测）",
                account_id=account_id,
                account_name=account_name,
                details={
                    "reason": reason,
                    "retest_wait_min": wait_min,
                    "effective_wait_min": effective_wait_min,
                    "minor_retest_at": retest_iso,
                    "original_group_ids": original_group_ids,
                    "original_schedulable": original_schedulable,
                    "minor_group_id": minor_group_id,
                    "disable_scheduling_while_waiting": disable_sched,
                },
                created_at=now_iso,
            )

        try:
            await self.notifier.send(
                auto_sched,
                event_type="degrade",
                title=f"账号{action_label} - {account_name}",
                message=(
                    f"账号: {account_name} (ID={account_id})\n"
                    f"原因: {reason}\n"
                    f"操作: {'已停单' if disable_sched else '保持调度'} / 已移入{minor_group_name}\n"
                    f"糖果复测时间: {retest_iso}（约 {effective_wait_min} 分钟后）"
                ),
                details={"account_id": account_id, "reason": reason, "minor_retest_at": retest_iso},
            )
        except Exception as exc:
            logger.warning("Failed to send minor_degraded notification: %s", exc)

        return updated

    async def release_minor_to_original(
        self,
        *,
        account: dict[str, Any],
        state: dict[str, Any],
        strategy: dict[str, Any],
        settings: dict[str, Any],
        reason: str = "微降智复测通过，恢复原分组",
        restore_groups: bool = True,
        enable_schedulable: bool = True,
        force_enable_schedulable: bool = False,
        now: Optional[datetime] = None,
        manual: bool = False,
    ) -> dict[str, Any]:
        now_dt = now or utc_now()
        now_iso = to_iso(now_dt) or ""
        account_id = int(account["id"])
        account_name = str(account.get("name") or f"#{account_id}")
        naming = settings.get("naming") or {}
        auto_sched = settings.get("auto_schedule") or {}
        note_tag = str(naming.get("note_tag") or "[降智隔离]")
        minor_note_tag = str(naming.get("minor_note_tag") or "[微降智-503观察]")
        prev_state = str(state.get("health_state") or "minor_degraded")

        fresh_account = account
        try:
            fresh_account = await self.sub2api.get_account(account_id)
        except Exception:
            pass

        special_ids = _get_all_special_group_ids(settings, state)
        target_group_ids: Any = _UNSET
        if restore_groups:
            orig_groups = [
                int(g)
                for g in (state.get("original_group_ids") or [])
                if str(g).isdigit() and int(g) not in special_ids
            ]
            if orig_groups:
                target_group_ids = orig_groups
            else:
                cur_gids = extract_account_group_ids(fresh_account)
                target_group_ids = [g for g in cur_gids if g not in special_ids]

        target_notes: Any = _UNSET
        if naming.get("restore_notes_on_recovery", True):
            stripped_current = strip_plugin_note_lines(
                fresh_account.get("notes"),
                note_tag,
                extra_tags=[minor_note_tag],
            )
            saved_orig = state.get("original_notes")
            target_notes = stripped_current if stripped_current else (saved_orig or "")

        if target_group_ids is not _UNSET or target_notes is not _UNSET:
            try:
                await self.sub2api.update_account(
                    account_id,
                    notes=target_notes,
                    group_ids=target_group_ids,
                )
            except Exception as exc:
                logger.error("Failed to restore group/notes from minor_degraded for account %s: %s", account_id, exc)
                await self.db.add_log(
                    "ERROR",
                    "recovery",
                    f"微降智恢复原分组/备注失败: {exc}",
                    account_id=account_id,
                    account_name=account_name,
                )

        await self._maybe_restore_original_proxy(
            account_id=account_id,
            account_name=account_name,
            fresh_account=fresh_account,
            state=state,
            settings=settings,
            now_iso=now_iso,
        )

        original_schedulable = state.get("original_schedulable")
        was_originally_paused = original_schedulable == 0
        should_enable_schedulable = bool(enable_schedulable) and (
            force_enable_schedulable or not was_originally_paused
        )
        skipped_auto_enable = bool(enable_schedulable) and not force_enable_schedulable and was_originally_paused

        if should_enable_schedulable:
            try:
                await self.sub2api.set_schedulable(account_id, True)
            except Exception as exc:
                logger.error("Failed to re-enable schedulable from minor_degraded for account %s: %s", account_id, exc)
                await self.db.add_log(
                    "ERROR",
                    "recovery",
                    f"微降智恢复接单失败: {exc}",
                    account_id=account_id,
                    account_name=account_name,
                )

        effective_account = {
            **fresh_account,
            "schedulable": True if should_enable_schedulable else bool(fresh_account.get("schedulable", False)),
        }
        next_check = compute_next_check_at(
            now_dt,
            account=effective_account,
            strategy=strategy,
            settings=settings,
            state={"health_state": "normal", "consecutive_503": 0, "consecutive_degraded": 0},
            health_state="normal",
        )
        next_iso = to_iso(next_check) or ""

        action_label = "手动恢复微降智账号至原分组" if manual else "微降智自动恢复原分组"
        paused_note = "；原账号进入观察前即为停单状态，自动恢复时不强制开启调度" if skipped_auto_enable else ""
        async with self.get_account_state_lock(account_id):
            updated = await self.db.update_account_state(
                account_id,
                health_state="normal",
                consecutive_503=0,
                consecutive_degraded=0,
                passive_degraded_streak=0,
                recovery_pass_count=0,
                retest_fail_count=0,
                original_schedulable=None,
                original_proxy_id=None,
                isolation_proxy_applied=0,
                minor_retest_status=None,
                minor_retest_at=None,
                minor_entered_at=None,
                minor_reason=None,
                keepalive_session_id=None,
                keepalive_turn_state=None,
                keepalive_history=None,
                next_keepalive_at=None,
                next_check_at=next_iso,
            )
            self.bump_state_epoch(account_id)
            await self.db.record_state_transition(
                account_id,
                prev_state,
                "normal",
                reason=reason,
                at=now_dt,
            )
            await self.db.add_log(
                "INFO",
                "recovery",
                f"{action_label}: {reason}（已恢复正常巡检，下次检测 {next_iso}{paused_note}）",
                account_id=account_id,
                account_name=account_name,
                details={
                    "restored_group_ids": target_group_ids if target_group_ids is not _UNSET else None,
                    "enable_schedulable": should_enable_schedulable,
                    "requested_enable_schedulable": enable_schedulable,
                    "force_enable_schedulable": force_enable_schedulable,
                    "original_schedulable": original_schedulable,
                    "next_check_at": next_iso,
                },
                created_at=now_iso,
            )

        try:
            await self.notifier.send(
                auto_sched,
                event_type="recover",
                title=f"{action_label} - {account_name}",
                message=(
                    f"账号: {account_name} (ID={account_id})\n"
                    f"原因: {reason}\n"
                    f"操作: {'已恢复原分组' if restore_groups else '保留分组'} / "
                    f"{'已开启接单' if should_enable_schedulable else '保持停单'}"
                ),
                details={"account_id": account_id, "reason": reason},
            )
        except Exception as exc:
            logger.warning("Failed to send minor recovery notification: %s", exc)

        return updated

    async def enter_quarantine(
        self,
        *,
        account: dict[str, Any],
        state: dict[str, Any],
        strategy: dict[str, Any],
        settings: dict[str, Any],
        reason: str,
        cooldown_days: Optional[float] = None,
        now: Optional[datetime] = None,
        manual: bool = False,
        abort_on_stop_failure: bool = False,
        reset_passive_streak: bool = False,
    ) -> dict[str, Any]:
        now_dt = now or utc_now()
        now_iso = to_iso(now_dt) or ""
        account_id = int(account["id"])
        account_name = str(account.get("name") or f"#{account_id}")
        platform = str(account.get("platform") or "openai").lower()
        naming = settings.get("naming") or {}
        auto_sched = settings.get("auto_schedule") or {}
        note_tag = str(naming.get("note_tag") or "[降智隔离]")
        minor_note_tag = str(naming.get("minor_note_tag") or "[微降智-503观察]")

        days = float(cooldown_days if cooldown_days is not None else strategy.get("cooldown_days", 5.0))
        until_dt = compute_jittered_cooldown(now_dt, days)
        until_iso = to_iso(until_dt) or ""

        auto_stop = True if manual else bool(strategy.get("auto_stop_schedulable", True))
        auto_move = True if manual else bool(strategy.get("auto_move_degraded_group", True))

        # Fetch fresh account detail if needed
        fresh_account = account
        try:
            fresh_account = await self.sub2api.get_account(account_id)
        except Exception:
            pass

        prev_state = str(state.get("health_state") or "unknown")
        already_quarantined = prev_state in ("quarantined", "recovering", "manual_hold")

        degraded_group_id: Optional[int] = state.get("degraded_group_id")
        if auto_move:
            degraded_group_id = await self._resolve_degraded_group_id(platform, settings)

        (
            original_group_ids,
            original_notes,
            original_schedulable,
            original_proxy_id,
            already_isolated,
        ) = self._snapshot_original_context(
            fresh_account=fresh_account,
            state=state,
            settings=settings,
            extra_special_ids=(degraded_group_id,),
        )

        # 1. Stop scheduling
        if auto_stop:
            try:
                await self.sub2api.set_schedulable(account_id, False)
            except Exception as exc:
                logger.error("Failed to disable schedulable for account %s: %s", account_id, exc)
                await self.db.add_log(
                    "ERROR",
                    "quarantine",
                    f"停单失败: {exc}",
                    account_id=account_id,
                    account_name=account_name,
                )
                if abort_on_stop_failure:
                    raise RuntimeError(f"远程停单失败，未切换隔离状态以待重试: {exc}") from exc

        # 2. Update degraded group & notes safely
        new_group_ids: Any = _UNSET
        if auto_move and degraded_group_id is not None:
            mode = str(naming.get("degraded_group_mode") or "replace").lower()
            if mode in ("keep_and_add", "append"):
                new_group_ids = list(dict.fromkeys([*original_group_ids, int(degraded_group_id)]))
            else:
                new_group_ids = [int(degraded_group_id)]

        new_notes: Any = _UNSET
        if naming.get("annotate_notes", True):
            new_notes = build_quarantine_notes(
                base_notes=fresh_account.get("notes") if already_isolated else original_notes,
                note_tag=note_tag,
                started_at=now_dt,
                reason=reason,
                quarantine_until=until_dt,
                manual_hold=False,
                extra_tags=[minor_note_tag],
            )

        if new_group_ids is not _UNSET or new_notes is not _UNSET:
            try:
                await self.sub2api.update_account(
                    account_id,
                    notes=new_notes,
                    group_ids=new_group_ids,
                )
            except Exception as exc:
                logger.error("Failed to update group/notes on quarantine for account %s: %s", account_id, exc)
                await self.db.add_log(
                    "ERROR",
                    "quarantine",
                    f"更新降智分组/备注失败: {exc}",
                    account_id=account_id,
                    account_name=account_name,
                )

        # 3. Optionally switch proxy to isolation proxy pool (never blocks group quarantine)
        iso_applied, _switched_pid = await self._maybe_apply_isolation_proxy(
            account_id=account_id,
            account_name=account_name,
            fresh_account=fresh_account,
            state=state,
            settings=settings,
            trigger_phase="quarantine",
            now_iso=now_iso,
        )

        q_started_at = (
            state.get("quarantine_started_at")
            if (already_quarantined and state.get("quarantine_started_at"))
            else now_iso
        )
        quarantine_fields: dict[str, Any] = {
            "health_state": "quarantined",
            "consecutive_503": 0,
            "recovery_pass_count": 0,
            "original_group_ids": original_group_ids,
            "original_notes": original_notes,
            "original_schedulable": original_schedulable,
            "original_proxy_id": original_proxy_id,
            "isolation_proxy_applied": 1 if iso_applied else 0,
            "degraded_group_id": degraded_group_id,
            "minor_retest_status": None,
            "minor_retest_at": None,
            "minor_entered_at": None,
            "minor_reason": None,
            "quarantine_started_at": q_started_at,
            "quarantine_until": until_iso,
            "quarantine_reason": reason,
            "next_check_at": until_iso,
        }
        if reset_passive_streak:
            quarantine_fields["passive_degraded_streak"] = 0

        action_label = "手动降智隔离" if manual else "自动降智隔离"
        async with self.get_account_state_lock(account_id):
            updated = await self.db.update_account_state(account_id, **quarantine_fields)
            self.bump_state_epoch(account_id)
            await self.db.record_state_transition(
                account_id,
                prev_state,
                "quarantined",
                reason=reason,
                at=now_dt,
            )
            await self.db.add_log(
                "WARNING",
                "quarantine",
                f"{action_label}: {reason}（冷却 {days:g} 天，预计复测 {until_iso}）",
                account_id=account_id,
                account_name=account_name,
                details={
                    "reason": reason,
                    "cooldown_days": days,
                    "quarantine_until": until_iso,
                    "original_group_ids": original_group_ids,
                    "original_schedulable": original_schedulable,
                    "degraded_group_id": degraded_group_id,
                    "auto_stop_schedulable": auto_stop,
                },
                created_at=now_iso,
            )

        try:
            await self.notifier.send(
                auto_sched,
                event_type="degrade",
                title=f"账号{action_label} - {account_name}",
                message=(
                    f"账号: {account_name} (ID={account_id})\n"
                    f"原因: {reason}\n"
                    f"操作: {'已停单' if auto_stop else '保持调度'} / "
                    f"{'已移入降智隔离组' if auto_move else '未改分组'}\n"
                    f"冷却时长: {days:g} 天（预计复测 {until_iso}）"
                ),
                details={"account_id": account_id, "reason": reason, "quarantine_until": until_iso},
            )
        except Exception as exc:
            logger.warning("Failed to send degrade notification: %s", exc)

        return updated

    async def release_quarantine(
        self,
        *,
        account: dict[str, Any],
        state: dict[str, Any],
        strategy: dict[str, Any],
        settings: dict[str, Any],
        reason: str = "恢复正常",
        restore_groups: bool = True,
        enable_schedulable: bool = True,
        force_enable_schedulable: bool = False,
        now: Optional[datetime] = None,
        manual: bool = False,
    ) -> dict[str, Any]:
        now_dt = now or utc_now()
        now_iso = to_iso(now_dt) or ""
        account_id = int(account["id"])
        account_name = str(account.get("name") or f"#{account_id}")
        naming = settings.get("naming") or {}
        auto_sched = settings.get("auto_schedule") or {}
        note_tag = str(naming.get("note_tag") or "[降智隔离]")
        minor_note_tag = str(naming.get("minor_note_tag") or "[微降智-503观察]")
        prev_state = str(state.get("health_state") or "quarantined")

        fresh_account = account
        try:
            fresh_account = await self.sub2api.get_account(account_id)
        except Exception:
            pass

        special_ids = _get_all_special_group_ids(settings, state)
        target_group_ids: Any = _UNSET
        if restore_groups:
            orig_groups = [
                int(g)
                for g in (state.get("original_group_ids") or [])
                if str(g).isdigit() and int(g) not in special_ids
            ]
            if orig_groups:
                target_group_ids = orig_groups
            else:
                # Strip all special group ids from current groups if no original groups saved
                cur_gids = extract_account_group_ids(fresh_account)
                target_group_ids = [g for g in cur_gids if g not in special_ids]

        target_notes: Any = _UNSET
        if naming.get("restore_notes_on_recovery", True):
            stripped_current = strip_plugin_note_lines(
                fresh_account.get("notes"),
                note_tag,
                extra_tags=[minor_note_tag],
            )
            saved_orig = state.get("original_notes")
            target_notes = stripped_current if stripped_current else (saved_orig or "")

        if target_group_ids is not _UNSET or target_notes is not _UNSET:
            try:
                await self.sub2api.update_account(
                    account_id,
                    notes=target_notes,
                    group_ids=target_group_ids,
                )
            except Exception as exc:
                logger.error("Failed to restore group/notes for account %s: %s", account_id, exc)
                await self.db.add_log(
                    "ERROR",
                    "recovery",
                    f"恢复分组/备注失败: {exc}",
                    account_id=account_id,
                    account_name=account_name,
                )

        await self._maybe_restore_original_proxy(
            account_id=account_id,
            account_name=account_name,
            fresh_account=fresh_account,
            state=state,
            settings=settings,
            now_iso=now_iso,
        )

        original_schedulable = state.get("original_schedulable")
        was_originally_paused = original_schedulable == 0
        should_enable_schedulable = bool(enable_schedulable) and (
            force_enable_schedulable or not was_originally_paused
        )
        skipped_auto_enable = bool(enable_schedulable) and not force_enable_schedulable and was_originally_paused

        if should_enable_schedulable:
            try:
                await self.sub2api.set_schedulable(account_id, True)
            except Exception as exc:
                logger.error("Failed to re-enable schedulable for account %s: %s", account_id, exc)
                await self.db.add_log(
                    "ERROR",
                    "recovery",
                    f"恢复接单失败: {exc}",
                    account_id=account_id,
                    account_name=account_name,
                )

        effective_account = {
            **fresh_account,
            "schedulable": True if should_enable_schedulable else bool(fresh_account.get("schedulable", False)),
        }
        next_check = compute_next_check_at(
            now_dt,
            account=effective_account,
            strategy=strategy,
            settings=settings,
            state={"health_state": "normal", "consecutive_503": 0, "consecutive_degraded": 0},
            health_state="normal",
        )
        next_iso = to_iso(next_check) or ""

        action_label = "手动解除隔离" if manual else "自动复测恢复"
        paused_note = "；原账号进入观察前即为停单状态，自动恢复时不强制开启调度" if skipped_auto_enable else ""
        async with self.get_account_state_lock(account_id):
            updated = await self.db.update_account_state(
                account_id,
                health_state="normal",
                consecutive_503=0,
                consecutive_degraded=0,
                passive_degraded_streak=0,
                recovery_pass_count=0,
                retest_fail_count=0,
                original_schedulable=None,
                original_proxy_id=None,
                isolation_proxy_applied=0,
                minor_retest_status=None,
                minor_retest_at=None,
                minor_entered_at=None,
                minor_reason=None,
                quarantine_started_at=None,
                quarantine_until=None,
                quarantine_reason="",
                keepalive_session_id=None,
                keepalive_turn_state=None,
                keepalive_history=None,
                next_keepalive_at=None,
                next_check_at=next_iso,
            )
            self.bump_state_epoch(account_id)
            await self.db.record_state_transition(
                account_id,
                prev_state,
                "normal",
                reason=reason,
                at=now_dt,
            )
            await self.db.add_log(
                "INFO",
                "recovery",
                f"{action_label}: {reason}（已恢复正常巡检，下次检测 {next_iso}{paused_note}）",
                account_id=account_id,
                account_name=account_name,
                details={
                    "restored_group_ids": target_group_ids if target_group_ids is not _UNSET else None,
                    "enable_schedulable": should_enable_schedulable,
                    "requested_enable_schedulable": enable_schedulable,
                    "force_enable_schedulable": force_enable_schedulable,
                    "original_schedulable": original_schedulable,
                    "next_check_at": next_iso,
                },
                created_at=now_iso,
            )

        try:
            await self.notifier.send(
                auto_sched,
                event_type="recover",
                title=f"账号{action_label} - {account_name}",
                message=(
                    f"账号: {account_name} (ID={account_id})\n"
                    f"原因: {reason}\n"
                    f"操作: {'已恢复原分组' if restore_groups else '保留分组'} / "
                    f"{'已开启接单' if should_enable_schedulable else '保持停单'}"
                ),
                details={"account_id": account_id, "reason": reason},
            )
        except Exception as exc:
            logger.warning("Failed to send recovery notification: %s", exc)

        return updated

    async def process_probe_run(
        self,
        *,
        account: dict[str, Any],
        results: list[ProbeQuestionResult],
        trigger_type: str = "scheduled",
        now: Optional[datetime] = None,
        record_to_history: bool = True,
        apply_state_transitions: bool = True,
    ) -> ProbeRunSummary:
        now_dt = now or utc_now()
        now_iso = to_iso(now_dt) or ""
        account_id = int(account["id"])
        account_name = str(account.get("name") or f"#{account_id}")

        settings = await self.db.get_all_settings()
        state = await self.db.ensure_account_state(account_id, cached_account=account)
        strategy, _ = resolve_account_strategy(account, state, settings)

        overall_status, degraded_reason, passed_count, total_count = determine_run_overall_status(results)

        run_id: Optional[int] = None
        if record_to_history:
            for r in results:
                if not r.created_at:
                    r.created_at = now_iso
            run_id = await self.db.save_probe_run(
                account_id=account_id,
                account_name=account_name,
                trigger_type=trigger_type,
                strategy_id=strategy["id"],
                overall_status=overall_status,
                passed_count=passed_count,
                total_count=total_count,
                degraded_reason=degraded_reason,
                results=[r.to_dict() for r in results],
                created_at=now_iso,
            )

        if not apply_state_transitions:
            return ProbeRunSummary(
                run_id=run_id,
                account_id=account_id,
                account_name=account_name,
                trigger_type=trigger_type,
                strategy_id=strategy["id"],
                overall_status=overall_status,
                passed_count=passed_count,
                total_count=total_count,
                degraded_reason=degraded_reason,
                created_at=now_iso,
                results=results,
                health_state=str(state.get("health_state") or "unknown"),
            )

        # Update last check metadata
        state = await self.db.update_account_state(
            account_id,
            last_checked_at=now_iso,
            last_summary_passed=passed_count,
            last_summary_total=total_count,
            last_overall_status=overall_status,
            cached_account=account,
        )

        prev_state = str(state.get("health_state") or "unknown")
        naming = settings.get("naming") or {}
        auto_sched = settings.get("auto_schedule") or {}
        u503 = settings.get("upstream_503") or {}
        note_tag = str(naming.get("note_tag") or "[降智隔离]")
        minor_note_tag = str(naming.get("minor_note_tag") or "[微降智-503观察]")
        error_retry_min = max(1, int(strategy.get("error_retry_min") or 30))
        rate_limit_retry_min = max(1, int(auto_sched.get("rate_limit_retry_min") or error_retry_min))
        min_iv = int(strategy.get("min_interval_min") or 20)
        max_iv = int(strategy.get("max_interval_min") or 30)

        u503_enabled = bool(u503.get("enabled", True))
        u503_threshold = max(1, int(u503.get("consecutive_threshold") or 3))
        u503_retry_min = max(1, int(u503.get("retry_interval_min") or 10))
        u503_on_pass = str(u503.get("on_retest_pass") or "stay_in_minor").lower()
        u503_stay_schedulable = bool(u503.get("stay_schedulable", False))
        u503_stay_recheck_min = max(10, int(u503.get("stay_recheck_min") or 60))

        # --------------------------------------------------------------
        # Branch A: Currently quarantined or recovering (retest path)
        # --------------------------------------------------------------
        if prev_state in ("quarantined", "recovering"):
            if overall_status == "normal":
                new_pass = int(state.get("recovery_pass_count") or 0) + 1
                required = max(1, int(strategy.get("recovery_pass_count") or 1))
                if new_pass >= required:
                    state = await self.release_quarantine(
                        account=account,
                        state=state,
                        strategy=strategy,
                        settings=settings,
                        reason=f"冷却期满复测通过 ({new_pass}/{required})，自动恢复",
                        restore_groups=True,
                        enable_schedulable=True,
                        force_enable_schedulable=False,
                        now=now_dt,
                        manual=False,
                    )
                else:
                    next_iso = to_iso(compute_random_next_check(now_dt, min_iv, max_iv))
                    state = await self.db.update_account_state(
                        account_id,
                        health_state="recovering",
                        recovery_pass_count=new_pass,
                        next_check_at=next_iso,
                    )
                    await self.db.record_state_transition(
                        account_id,
                        prev_state,
                        "recovering",
                        reason=f"复测通过 {new_pass}/{required}，等待连续达标",
                        at=now_dt,
                    )
                    await self.db.add_log(
                        "INFO",
                        "recovery",
                        f"复测通过 ({new_pass}/{required})，进入恢复确认阶段",
                        account_id=account_id,
                        account_name=account_name,
                        created_at=now_iso,
                    )
            elif overall_status == "degraded":
                new_fail = int(state.get("retest_fail_count") or 0) + 1
                policy = str(strategy.get("on_retest_fail") or "extend_cooldown").lower()
                if policy == "manual_hold":
                    if naming.get("annotate_notes", True):
                        try:
                            fresh_acc = await self.sub2api.get_account(account_id)
                            notes_txt = build_quarantine_notes(
                                base_notes=fresh_acc.get("notes"),
                                note_tag=note_tag,
                                started_at=now_dt,
                                reason=degraded_reason,
                                quarantine_until=None,
                                manual_hold=True,
                            )
                            await self.sub2api.update_account(account_id, notes=notes_txt)
                        except Exception as exc:
                            logger.warning("Failed updating manual_hold notes for account %s: %s", account_id, exc)

                    async with self.get_account_state_lock(account_id):
                        state = await self.db.update_account_state(
                            account_id,
                            health_state="manual_hold",
                            recovery_pass_count=0,
                            retest_fail_count=new_fail,
                            quarantine_until=None,
                            quarantine_reason=degraded_reason,
                            next_check_at=None,
                        )
                        self.bump_state_epoch(account_id)
                        await self.db.record_state_transition(
                            account_id,
                            prev_state,
                            "manual_hold",
                            reason=f"满期复测仍降智 (第{new_fail}次)，转待人工处理: {degraded_reason}",
                            at=now_dt,
                        )
                        await self.db.add_log(
                            "WARNING",
                            "quarantine",
                            f"冷却期满复测仍降智 (第{new_fail}次)，已转为持续降智·待人工处理",
                            account_id=account_id,
                            account_name=account_name,
                            details={"retest_fail_count": new_fail, "reason": degraded_reason},
                            created_at=now_iso,
                        )
                    try:
                        await self.notifier.send(
                            auto_sched,
                            event_type="retest_fail",
                            title=f"复测仍降智·转人工处理 - {account_name}",
                            message=f"账号 {account_name} (ID={account_id}) 满期复测仍降智 (第{new_fail}次): {degraded_reason}",
                            details={"account_id": account_id, "policy": "manual_hold"},
                        )
                    except Exception:
                        pass
                else:
                    # extend_cooldown (default)
                    cooldown_days = float(strategy.get("cooldown_days") or 5.0)
                    new_until = compute_jittered_cooldown(now_dt, cooldown_days)
                    new_until_iso = to_iso(new_until) or ""
                    if strategy.get("auto_stop_schedulable", True):
                        try:
                            await self.sub2api.set_schedulable(account_id, False)
                        except Exception:
                            pass
                    if naming.get("annotate_notes", True):
                        try:
                            fresh_acc = await self.sub2api.get_account(account_id)
                            notes_txt = build_quarantine_notes(
                                base_notes=fresh_acc.get("notes"),
                                note_tag=note_tag,
                                started_at=now_dt,
                                reason=f"复测仍降智(第{new_fail}次): {degraded_reason}",
                                quarantine_until=new_until,
                                manual_hold=False,
                            )
                            await self.sub2api.update_account(account_id, notes=notes_txt)
                        except Exception as exc:
                            logger.warning("Failed updating extended notes for account %s: %s", account_id, exc)

                    async with self.get_account_state_lock(account_id):
                        state = await self.db.update_account_state(
                            account_id,
                            health_state="quarantined",
                            recovery_pass_count=0,
                            retest_fail_count=new_fail,
                            quarantine_until=new_until_iso,
                            quarantine_reason=degraded_reason,
                            next_check_at=new_until_iso,
                        )
                        self.bump_state_epoch(account_id)
                        if prev_state != "quarantined":
                            await self.db.record_state_transition(
                                account_id,
                                prev_state,
                                "quarantined",
                                reason=f"复测仍降智，顺延冷却 {cooldown_days:g} 天",
                                at=now_dt,
                            )
                        await self.db.add_log(
                            "WARNING",
                            "quarantine",
                            f"冷却期满复测仍降智 (第{new_fail}次)，顺延隔离 {cooldown_days:g} 天至 {new_until_iso}",
                            account_id=account_id,
                            account_name=account_name,
                            details={
                                "retest_fail_count": new_fail,
                                "quarantine_until": new_until_iso,
                                "reason": degraded_reason,
                            },
                            created_at=now_iso,
                        )
                    try:
                        await self.notifier.send(
                            auto_sched,
                            event_type="retest_fail",
                            title=f"复测仍降智·顺延隔离 - {account_name}",
                            message=(
                                f"账号 {account_name} (ID={account_id}) 满期复测仍降智 (第{new_fail}次)\n"
                                f"原因: {degraded_reason}\n"
                                f"已顺延冷却 {cooldown_days:g} 天，下次复测: {new_until_iso}"
                            ),
                            details={"account_id": account_id, "quarantine_until": new_until_iso},
                        )
                    except Exception:
                        pass
            else:
                # Transient error / rate_limited (e.g. HTTP 503 or 429) during quarantine/retest:
                # DO NOT falsely release, DO NOT extend 5-day cooldown; preserve quarantine_until
                # if still inside cooldown, otherwise retry in retry_min!
                retry_min = rate_limit_retry_min if overall_status == "rate_limited" else error_retry_min
                retry_at = compute_jittered_minutes(now_dt, retry_min, low_ratio=0.85, high_ratio=1.85)
                effective_retry_min = max(1, round((retry_at - now_dt).total_seconds() / 60))
                quarantine_until_dt = parse_iso(state.get("quarantine_until"))
                still_in_cooldown = quarantine_until_dt is not None and quarantine_until_dt > retry_at
                next_iso = to_iso(quarantine_until_dt if still_in_cooldown else retry_at)
                state = await self.db.update_account_state(
                    account_id,
                    health_state=prev_state,
                    next_check_at=next_iso,
                )
                if still_in_cooldown:
                    log_msg = (
                        f"冷却期内探测遇临时异常 ({overall_status}: {degraded_reason})，"
                        f"仍在冷却期，保持原定冷却截止复测时间 {next_iso}"
                    )
                else:
                    log_msg = (
                        f"冷却期复测遇临时异常 ({overall_status}: {degraded_reason})，"
                        f"不延长冷却期，{effective_retry_min} 分钟后重试"
                    )
                await self.db.add_log(
                    "WARNING",
                    "probe",
                    log_msg,
                    account_id=account_id,
                    account_name=account_name,
                    details={
                        "overall_status": overall_status,
                        "retry_at": next_iso,
                        "quarantine_until": state.get("quarantine_until"),
                        "still_in_cooldown": still_in_cooldown,
                    },
                    created_at=now_iso,
                )

        # --------------------------------------------------------------
        # Branch B: Manual hold (manual probe triggered by admin)
        # --------------------------------------------------------------
        elif prev_state == "manual_hold":
            await self.db.add_log(
                "INFO",
                "probe",
                f"待人工处理账号探测完成: {overall_status} ({passed_count}/{total_count})，保持待人工处理状态",
                account_id=account_id,
                account_name=account_name,
                created_at=now_iso,
            )

        # --------------------------------------------------------------
        # Branch M: Minor-degraded (503 observation + candy retest path)
        # --------------------------------------------------------------
        elif prev_state == "minor_degraded":
            minor_status = str(state.get("minor_retest_status") or "waiting")
            if overall_status in ("upstream_503", "degraded"):
                if overall_status == "upstream_503":
                    esc_reason = (
                        f"微降智糖果复测仍返回 503，升级至降智隔离: {degraded_reason}"
                        if degraded_reason
                        else "微降智糖果复测仍返回 503，升级至降智隔离"
                    )
                else:
                    esc_reason = (
                        f"微降智糖果复测判定降智，升级至降智隔离: {degraded_reason}"
                        if degraded_reason
                        else "微降智糖果复测判定降智，升级至降智隔离"
                    )
                state = await self.enter_quarantine(
                    account=account,
                    state=state,
                    strategy=strategy,
                    settings=settings,
                    reason=esc_reason,
                    now=now_dt,
                    manual=False,
                )
            elif overall_status == "normal":
                if minor_status == "waiting":
                    if u503_on_pass == "restore_original":
                        state = await self.release_minor_to_original(
                            account=account,
                            state=state,
                            strategy=strategy,
                            settings=settings,
                            reason="微降智糖果复测通过，自动恢复原分组",
                            restore_groups=True,
                            enable_schedulable=True,
                            force_enable_schedulable=False,
                            now=now_dt,
                            manual=False,
                        )
                    else:
                        recheck_dt = compute_jittered_minutes(
                            now_dt,
                            u503_stay_recheck_min,
                            low_ratio=0.9,
                            high_ratio=1.85,
                        )
                        recheck_iso = to_iso(recheck_dt) or ""
                        effective_recheck_min = max(1, round((recheck_dt - now_dt).total_seconds() / 60))
                        if naming.get("annotate_notes", True):
                            try:
                                fresh_acc = await self.sub2api.get_account(account_id)
                                entered_dt = parse_iso(state.get("minor_entered_at")) or now_dt
                                minor_notes = build_minor_degraded_notes(
                                    base_notes=fresh_acc.get("notes"),
                                    minor_note_tag=minor_note_tag,
                                    entered_at=entered_dt,
                                    reason=str(state.get("minor_reason") or "连续上游 503"),
                                    retest_at=None,
                                    passed_stay=True,
                                    extra_tags=[note_tag],
                                )
                                await self.sub2api.update_account(account_id, notes=minor_notes)
                            except Exception as exc:
                                logger.warning("Failed updating passed_stay notes for account %s: %s", account_id, exc)
                        orig_sched = state.get("original_schedulable")
                        was_originally_paused = orig_sched == 0
                        should_enable_stay = u503_stay_schedulable and not was_originally_paused
                        skipped_stay_enable = u503_stay_schedulable and was_originally_paused
                        if should_enable_stay:
                            try:
                                await self.sub2api.set_schedulable(account_id, True)
                            except Exception as exc:
                                logger.error(
                                    "Failed enabling schedulable on minor passed_stay for account %s: %s",
                                    account_id,
                                    exc,
                                )
                        state = await self.db.update_account_state(
                            account_id,
                            health_state="minor_degraded",
                            minor_retest_status="passed_stay",
                            consecutive_503=0,
                            minor_retest_at=None,
                            next_check_at=recheck_iso,
                        )
                        if should_enable_stay:
                            stay_sched_msg = "已开启微降智分组内接单"
                        elif skipped_stay_enable:
                            stay_sched_msg = "保持停单；原账号进入观察前即为停单状态，自动恢复时不强制开启调度"
                        else:
                            stay_sched_msg = "保持停单"
                        await self.db.add_log(
                            "INFO",
                            "upstream_503",
                            (
                                f"微降智糖果复测正常，按策略停留在微降智观察"
                                f"（{stay_sched_msg}，约 {effective_recheck_min} 分钟后复检）"
                            ),
                            account_id=account_id,
                            account_name=account_name,
                            details={
                                "minor_retest_status": "passed_stay",
                                "stay_schedulable": should_enable_stay,
                                "configured_stay_schedulable": u503_stay_schedulable,
                                "original_schedulable": orig_sched,
                                "next_check_at": recheck_iso,
                            },
                            created_at=now_iso,
                        )
                else:
                    recheck_dt = compute_jittered_minutes(
                        now_dt,
                        u503_stay_recheck_min,
                        low_ratio=0.9,
                        high_ratio=1.85,
                    )
                    recheck_iso = to_iso(recheck_dt) or ""
                    effective_recheck_min = max(1, round((recheck_dt - now_dt).total_seconds() / 60))
                    state = await self.db.update_account_state(
                        account_id,
                        health_state="minor_degraded",
                        minor_retest_status="passed_stay",
                        consecutive_503=0,
                        next_check_at=recheck_iso,
                    )
                    await self.db.add_log(
                        "INFO",
                        "upstream_503",
                        f"微降智定期糖果复检正常，继续停留观察，约 {effective_recheck_min} 分钟后再次复检",
                        account_id=account_id,
                        account_name=account_name,
                        details={"minor_retest_status": "passed_stay", "next_check_at": recheck_iso},
                        created_at=now_iso,
                    )
            else:
                retry_min = rate_limit_retry_min if overall_status == "rate_limited" else error_retry_min
                retry_dt = compute_jittered_minutes(now_dt, retry_min, low_ratio=0.85, high_ratio=1.85)
                retry_iso = to_iso(retry_dt)
                effective_retry_min = max(1, round((retry_dt - now_dt).total_seconds() / 60))
                state = await self.db.update_account_state(
                    account_id,
                    health_state="minor_degraded",
                    next_check_at=retry_iso,
                )
                await self.db.add_log(
                    "WARNING",
                    "upstream_503",
                    f"微降智复测遇临时异常 ({overall_status}: {degraded_reason})，保持微降智状态，{effective_retry_min} 分钟后重试",
                    account_id=account_id,
                    account_name=account_name,
                    details={
                        "overall_status": overall_status,
                        "minor_retest_status": minor_status,
                        "retry_at": retry_iso,
                    },
                    created_at=now_iso,
                )

        # --------------------------------------------------------------
        # Branch C: Normal / Unknown / Error / Upstream 503 / Pre-quarantine Degraded
        # --------------------------------------------------------------
        else:
            if overall_status == "upstream_503":
                new_503 = int(state.get("consecutive_503") or 0) + 1
                state = await self.db.update_account_state(
                    account_id,
                    consecutive_503=new_503,
                )
                if u503_enabled and new_503 >= u503_threshold:
                    minor_reason = (
                        f"连续 {new_503} 次上游 503，进入微降智观察: {degraded_reason}"
                        if degraded_reason
                        else f"连续 {new_503} 次上游 503，进入微降智观察"
                    )
                    state = await self.enter_minor_degraded(
                        account=account,
                        state=state,
                        settings=settings,
                        reason=minor_reason,
                        now=now_dt,
                        manual=False,
                    )
                else:
                    if u503_enabled:
                        retry_dt = compute_jittered_minutes(
                            now_dt,
                            u503_retry_min,
                            low_ratio=0.8,
                            high_ratio=1.8,
                        )
                    else:
                        retry_dt = compute_jittered_minutes(
                            now_dt,
                            max(1, min(error_retry_min, min_iv)),
                            low_ratio=0.85,
                            high_ratio=1.85,
                        )
                    retry_iso = to_iso(retry_dt)
                    effective_retry_min = max(1, round((retry_dt - now_dt).total_seconds() / 60))
                    state = await self.db.update_account_state(
                        account_id,
                        health_state="upstream_503",
                        next_check_at=retry_iso,
                    )
                    await self.db.record_state_transition(
                        account_id,
                        prev_state,
                        "upstream_503",
                        reason=f"上游 503 ({new_503}/{u503_threshold}): {degraded_reason}",
                        at=now_dt,
                    )
                    await self.db.add_log(
                        "WARNING",
                        "upstream_503",
                        f"探测返回上游 503 ({new_503}/{u503_threshold}): {degraded_reason}，约 {effective_retry_min} 分钟后重试",
                        account_id=account_id,
                        account_name=account_name,
                        details={
                            "consecutive_503": new_503,
                            "threshold": u503_threshold,
                            "retry_at": retry_iso,
                        },
                        created_at=now_iso,
                    )
            elif overall_status == "degraded":
                new_consec = int(state.get("consecutive_degraded") or 0) + 1
                threshold = max(1, int(strategy.get("consecutive_degraded_to_quarantine") or 1))
                state = await self.db.update_account_state(
                    account_id,
                    consecutive_503=0,
                    consecutive_degraded=new_consec,
                )
                should_quarantine = (
                    new_consec >= threshold
                    and (
                        strategy.get("auto_stop_schedulable", True)
                        or strategy.get("auto_move_degraded_group", True)
                        or float(strategy.get("cooldown_days") or 0) > 0
                    )
                )
                if should_quarantine:
                    state = await self.enter_quarantine(
                        account=account,
                        state=state,
                        strategy=strategy,
                        settings=settings,
                        reason=degraded_reason,
                        now=now_dt,
                        manual=False,
                    )
                else:
                    next_iso = to_iso(compute_random_next_check(now_dt, min_iv, max_iv))
                    state = await self.db.update_account_state(
                        account_id,
                        health_state="degraded",
                        quarantine_reason=degraded_reason,
                        next_check_at=next_iso,
                    )
                    await self.db.record_state_transition(
                        account_id,
                        prev_state,
                        "degraded",
                        reason=f"连续降智 {new_consec}/{threshold}: {degraded_reason}",
                        at=now_dt,
                    )
                    await self.db.add_log(
                        "WARNING",
                        "probe",
                        f"检测到降智 ({new_consec}/{threshold})，尚未达到隔离阈值: {degraded_reason}",
                        account_id=account_id,
                        account_name=account_name,
                        created_at=now_iso,
                    )
            elif overall_status == "normal":
                next_iso = to_iso(
                    compute_next_check_at(
                        now_dt,
                        account=account,
                        strategy=strategy,
                        settings=settings,
                        state={"health_state": "normal", "consecutive_503": 0, "consecutive_degraded": 0},
                        health_state="normal",
                    )
                )
                state = await self.db.update_account_state(
                    account_id,
                    health_state="normal",
                    consecutive_503=0,
                    consecutive_degraded=0,
                    next_check_at=next_iso,
                )
                await self.db.record_state_transition(
                    account_id,
                    prev_state,
                    "normal",
                    reason="探测正常",
                    at=now_dt,
                )
            elif overall_status == "rate_limited":
                # Rate limited: DO NOT increment consecutive_degraded and keep consecutive_503 unchanged
                retry_min = max(1, min(rate_limit_retry_min, min_iv))
                retry_dt = compute_next_check_at(
                    now_dt,
                    account=account,
                    strategy=strategy,
                    settings=settings,
                    retry_min=retry_min,
                    state=state,
                    health_state="error",
                )
                retry_iso = to_iso(retry_dt)
                effective_retry_min = max(1, round((retry_dt - now_dt).total_seconds() / 60))
                state = await self.db.update_account_state(
                    account_id,
                    health_state="error",
                    next_check_at=retry_iso,
                )
                await self.db.record_state_transition(
                    account_id,
                    prev_state,
                    "error",
                    reason=f"{overall_status}: {degraded_reason}",
                    at=now_dt,
                )
                await self.db.add_log(
                    "WARNING",
                    "probe",
                    f"探测遇上游限流 ({overall_status}): {degraded_reason}，{effective_retry_min} 分钟后重试",
                    account_id=account_id,
                    account_name=account_name,
                    details={"overall_status": overall_status, "retry_at": retry_iso},
                    created_at=now_iso,
                )
            else:
                # Non-503 error: DO NOT increment consecutive_degraded; breaks consecutive_503 streak
                retry_min = max(1, min(error_retry_min, min_iv))
                retry_dt = compute_next_check_at(
                    now_dt,
                    account=account,
                    strategy=strategy,
                    settings=settings,
                    retry_min=retry_min,
                    state={**state, "consecutive_503": 0},
                    health_state="error",
                )
                retry_iso = to_iso(retry_dt)
                effective_retry_min = max(1, round((retry_dt - now_dt).total_seconds() / 60))
                state = await self.db.update_account_state(
                    account_id,
                    health_state="error",
                    consecutive_503=0,
                    next_check_at=retry_iso,
                )
                await self.db.record_state_transition(
                    account_id,
                    prev_state,
                    "error",
                    reason=f"{overall_status}: {degraded_reason}",
                    at=now_dt,
                )
                await self.db.add_log(
                    "WARNING",
                    "probe",
                    f"探测异常 ({overall_status}): {degraded_reason}，{effective_retry_min} 分钟后重试",
                    account_id=account_id,
                    account_name=account_name,
                    details={"overall_status": overall_status, "retry_at": retry_iso},
                    created_at=now_iso,
                )

        # Feed zero-cost passive degradation observations from probe responses.
        # Use the latest conclusive observation in question order so a healthy later
        # response clears an earlier transient glitch while a later degraded signal records.
        pd_cfg = settings.get("passive_degraded") or {}
        if bool(pd_cfg.get("enabled", True)) and bool(pd_cfg.get("detect_on_probes", True)):
            passive_obs: Optional[dict[str, Any]] = None
            for r in results:
                if isinstance(r.passive_signal, dict):
                    passive_obs = r.passive_signal
            if passive_obs is not None:
                can_passive_quarantine = (
                    overall_status != "degraded"
                    and str(state.get("health_state") or "")
                    not in ("quarantined", "recovering", "manual_hold", "minor_degraded")
                )
                async with self.get_account_state_lock(account_id):
                    passive_res = await self.record_passive_signal(
                        account_id=account_id,
                        observation=passive_obs,
                        source="probe",
                        account_hint=account,
                        allow_trigger_probe=False,
                        allow_quarantine=False,
                        skip_remote_fetch=True,
                        now=now_dt,
                    )
                    latest_st = await self.db.get_account_state(account_id) or state
                if can_passive_quarantine and passive_res.get("should_quarantine"):
                    q_reason = str(passive_res.get("quarantine_reason") or "被动降智命中")
                    try:
                        state = await self.enter_quarantine(
                            account=account,
                            state=latest_st,
                            strategy=strategy,
                            settings=settings,
                            reason=q_reason,
                            now=now_dt,
                            manual=False,
                            abort_on_stop_failure=True,
                            reset_passive_streak=True,
                        )
                    except Exception as exc:
                        logger.error(
                            "Passive quarantine during probe failed for account %s (keeping streak for retry): %s",
                            account_id,
                            exc,
                        )
                        await self.db.add_log(
                            "ERROR",
                            "passive_degraded",
                            f"探测顺带被动隔离失败（未确认停单，保留连续计数以便补偿）: {exc}",
                            account_id=account_id,
                            account_name=account_name,
                            created_at=now_iso,
                        )
                        state = await self.db.get_account_state(account_id) or latest_st
                else:
                    state = latest_st

        return ProbeRunSummary(
            run_id=run_id,
            account_id=account_id,
            account_name=account_name,
            trigger_type=trigger_type,
            strategy_id=strategy["id"],
            overall_status=overall_status,
            passed_count=passed_count,
            total_count=total_count,
            degraded_reason=degraded_reason,
            created_at=now_iso,
            results=results,
            health_state=str(state.get("health_state") or "unknown"),
        )

    async def record_passive_signal(
        self,
        *,
        account_id: int,
        observation: dict[str, Any],
        source: str = "gateway",
        account_hint: Optional[dict[str, Any]] = None,
        request_id: Optional[str] = None,
        allow_trigger_probe: bool = True,
        allow_quarantine: bool = True,
        skip_remote_fetch: bool = False,
        now: Optional[datetime] = None,
    ) -> dict[str, Any]:
        """Record a conclusive Codex passive degradation observation and execute configured policy.

        Strict invariants:
        - NEVER resets or extends `quarantine_until` on already isolated accounts.
        - Healthy signal immediately clears `passive_degraded_streak` to 0.
        - Degraded signal increments streak and enforces `observe` / `trigger_probe` / `quarantine`.
        - When `skip_remote_fetch=True` (used by POST /api/passive-signals/codex under lightweight
          state_lock), zero remote network IO is performed.
        """
        now_dt = now or utc_now()
        now_iso = to_iso(now_dt) or ""
        aid = int(account_id)
        settings = await self.db.get_all_settings()
        pd_cfg = settings.get("passive_degraded") or {}

        account = account_hint
        existing_state = await self.db.get_account_state(aid)
        if account is None:
            if existing_state and isinstance(existing_state.get("cached_account"), dict):
                account = existing_state["cached_account"]
            elif skip_remote_fetch:
                account = {
                    "id": aid,
                    "name": f"#{aid}",
                    "platform": "openai",
                    "type": "oauth",
                }
            else:
                try:
                    account = await self.sub2api.get_account(aid)
                except Exception:
                    account = {
                        "id": aid,
                        "name": f"#{aid}",
                        "platform": "openai",
                        "type": "oauth",
                    }
        account_name = str(account.get("name") or f"#{aid}")
        state = await self.db.ensure_account_state(
            aid,
            cached_account=None if (skip_remote_fetch and existing_state and existing_state.get("cached_account")) else account,
        )

        if not bool(pd_cfg.get("enabled", True)):
            return {
                "handled": False,
                "degraded": bool(observation.get("degraded")),
                "streak": int(state.get("passive_degraded_streak") or 0),
                "action_taken": "disabled",
                "should_trigger_probe": False,
                "should_quarantine": False,
                "health_state": str(state.get("health_state") or "unknown"),
            }

        degraded = bool(observation.get("degraded"))
        reason = str(observation.get("reason") or "")
        detail = str(observation.get("detail") or reason)
        model = str(observation.get("model") or "")

        if not degraded:
            updated = await self.db.update_account_state(
                aid,
                passive_degraded_streak=0,
                last_passive_signal_status="normal",
                last_passive_signal_reason=reason,
                last_passive_signal_detail=detail,
                last_passive_signal_at=now_iso,
                last_passive_signal_model=model,
                last_passive_signal_source=source,
            )
            return {
                "handled": True,
                "degraded": False,
                "streak": 0,
                "action_taken": "cleared",
                "should_trigger_probe": False,
                "should_quarantine": False,
                "health_state": str(updated.get("health_state") or "unknown"),
            }

        new_streak = int(state.get("passive_degraded_streak") or 0) + 1
        threshold = max(1, min(10, int(pd_cfg.get("consecutive_threshold") or 2)))
        action = str(pd_cfg.get("action") or "trigger_probe").strip().lower()
        cooldown_min = max(1, min(1440, int(pd_cfg.get("probe_cooldown_min") or 15)))

        updated = await self.db.update_account_state(
            aid,
            passive_degraded_streak=new_streak,
            last_passive_signal_status="degraded",
            last_passive_signal_reason=reason,
            last_passive_signal_detail=detail,
            last_passive_signal_at=now_iso,
            last_passive_signal_model=model,
            last_passive_signal_source=source,
        )

        cur_health = str(updated.get("health_state") or "unknown").strip().lower()
        cur_mode = str(updated.get("mode") or "auto").strip().lower()

        action_taken = "observed"
        should_trigger_probe = False
        should_quarantine = False
        quarantine_reason = ""

        if cur_health in ("quarantined", "recovering", "manual_hold"):
            action_taken = "observed_already_isolated"
        elif cur_mode == "skip":
            action_taken = "observed_mode_skip"
        elif new_streak < threshold or action == "observe":
            action_taken = "observed"
        elif action == "quarantine":
            q_reason = f"被动降智命中 ({new_streak}/{threshold}, {source}): {detail}"
            if allow_quarantine:
                strategy, _ = resolve_account_strategy(account, updated, settings)
                try:
                    updated = await self.enter_quarantine(
                        account=account,
                        state=updated,
                        strategy=strategy,
                        settings=settings,
                        reason=q_reason,
                        now=now_dt,
                        manual=False,
                        abort_on_stop_failure=True,
                        reset_passive_streak=True,
                    )
                    action_taken = "quarantined"
                except Exception as exc:
                    logger.error(
                        "Direct passive quarantine failed for account %s (preserving streak for retry): %s",
                        aid,
                        exc,
                    )
                    action_taken = "quarantine_failed"
            else:
                action_taken = "quarantine_scheduled"
                should_quarantine = True
                quarantine_reason = q_reason
        elif action == "trigger_probe" and allow_trigger_probe:
            last_trig = parse_iso(updated.get("last_passive_probe_triggered_at"))
            if last_trig is not None and (now_dt - last_trig).total_seconds() < cooldown_min * 60:
                action_taken = "probe_cooldown"
            else:
                # Do NOT burn probe cooldown until trigger_passive_confirmation_probe actually spawns a probe!
                action_taken = "trigger_probe"
                should_trigger_probe = True

        await self.db.add_log(
            "WARNING",
            "passive_degraded",
            (
                f"被动降智信号命中 ({new_streak}/{threshold}, 来源={source}, 模型={model or '-'}): "
                f"{detail} -> 动作={action_taken}"
            ),
            account_id=aid,
            account_name=account_name,
            details={
                "source": source,
                "request_id": request_id,
                "streak": new_streak,
                "threshold": threshold,
                "configured_action": action,
                "action_taken": action_taken,
                "observation": observation,
            },
            created_at=now_iso,
        )

        res_out: dict[str, Any] = {
            "handled": True,
            "degraded": True,
            "streak": int(updated.get("passive_degraded_streak") or 0),
            "threshold": threshold,
            "action_taken": action_taken,
            "should_trigger_probe": should_trigger_probe,
            "should_quarantine": should_quarantine,
            "health_state": str(updated.get("health_state") or "unknown"),
        }
        if quarantine_reason:
            res_out["quarantine_reason"] = quarantine_reason
        return res_out

    async def manual_quarantine(
        self,
        account_id: int,
        *,
        reason: Optional[str] = None,
        cooldown_days: Optional[float] = None,
        now: Optional[datetime] = None,
    ) -> dict[str, Any]:
        settings = await self.db.get_all_settings()
        try:
            account = await self.sub2api.get_account(account_id)
        except Exception:
            existing = await self.db.get_account_state(account_id)
            account = (existing or {}).get("cached_account") or {"id": account_id, "name": f"#{account_id}", "platform": "openai"}
        async with self.get_account_state_lock(account_id):
            state = await self.db.ensure_account_state(account_id, cached_account=account)
        strategy, _ = resolve_account_strategy(account, state, settings)
        return await self.enter_quarantine(
            account=account,
            state=state,
            strategy=strategy,
            settings=settings,
            reason=(reason or "手动降智隔离").strip(),
            cooldown_days=cooldown_days,
            now=now,
            manual=True,
        )

    async def manual_minor_degrade(
        self,
        account_id: int,
        *,
        reason: Optional[str] = None,
        retest_wait_min: Optional[int] = None,
        now: Optional[datetime] = None,
    ) -> dict[str, Any]:
        settings = await self.db.get_all_settings()
        try:
            account = await self.sub2api.get_account(account_id)
        except Exception:
            existing = await self.db.get_account_state(account_id)
            account = (existing or {}).get("cached_account") or {
                "id": account_id,
                "name": f"#{account_id}",
                "platform": "openai",
            }
        async with self.get_account_state_lock(account_id):
            state = await self.db.ensure_account_state(account_id, cached_account=account)
        return await self.enter_minor_degraded(
            account=account,
            state=state,
            settings=settings,
            reason=(reason or "手动移入微降智观察").strip(),
            retest_wait_min=retest_wait_min,
            now=now,
            manual=True,
        )

    async def manual_release(
        self,
        account_id: int,
        *,
        restore_groups: bool = True,
        enable_schedulable: bool = True,
        now: Optional[datetime] = None,
    ) -> dict[str, Any]:
        settings = await self.db.get_all_settings()
        try:
            account = await self.sub2api.get_account(account_id)
        except Exception:
            existing = await self.db.get_account_state(account_id)
            account = (existing or {}).get("cached_account") or {"id": account_id, "name": f"#{account_id}", "platform": "openai"}
        async with self.get_account_state_lock(account_id):
            state = await self.db.ensure_account_state(account_id, cached_account=account)
        strategy, _ = resolve_account_strategy(account, state, settings)
        if str(state.get("health_state") or "") == "minor_degraded":
            return await self.release_minor_to_original(
                account=account,
                state=state,
                strategy=strategy,
                settings=settings,
                reason="管理员手动将微降智账号恢复原分组",
                restore_groups=restore_groups,
                enable_schedulable=enable_schedulable,
                force_enable_schedulable=True,
                now=now,
                manual=True,
            )
        return await self.release_quarantine(
            account=account,
            state=state,
            strategy=strategy,
            settings=settings,
            reason="管理员手动解除降智隔离",
            restore_groups=restore_groups,
            enable_schedulable=enable_schedulable,
            force_enable_schedulable=True,
            now=now,
            manual=True,
        )
