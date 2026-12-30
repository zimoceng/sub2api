from __future__ import annotations

import logging
from typing import Any, Optional

from fastapi import APIRouter, Depends, HTTPException, Query, status

from ..auth import get_app_state, require_admin
from ..keepalive import local_date_str
from ..models import (
    AccountSettingsRequest,
    AdminPrincipal,
    BatchSettingsRequest,
    KeepaliveTriggerRequest,
    MinorDegradeRequest,
    ProbeBatchRequest,
    QuarantineRequest,
    QuotaGuardReleaseRequest,
    ReleaseRequest,
    SchedulableRequest,
)
from ..pro_upgrade import (
    compute_pro_upgrade_status,
    detect_account_auto_tier,
    normalize_pro_baseline_input,
    normalize_pro_tier_override,
)
from ..quota_guard import extract_quota_snapshot
from ..state import AppState
from ..state_machine import resolve_account_strategy
from ..sub2api_client import Sub2APIError
from ..utils import (
    extract_account_email,
    extract_account_group_ids,
    extract_account_plan_type,
    extract_subscription_expires_at,
    parse_iso,
    to_iso,
    utc_now,
    utc_now_iso,
)

logger = logging.getLogger(__name__)

router = APIRouter(prefix="/api", tags=["dashboard"])


def _safe_float(val: Any) -> Optional[float]:
    if val is None or val == "":
        return None
    try:
        return round(float(val), 2)
    except (TypeError, ValueError):
        return None


def _safe_int(val: Any, default: int = 0) -> int:
    if val is None or val == "":
        return default
    try:
        return int(val)
    except (TypeError, ValueError):
        return default


def _extract_quota(
    usage_info: Optional[dict[str, Any]],
    today_info: Optional[dict[str, Any]],
    account: dict[str, Any],
) -> dict[str, Any]:
    u = usage_info if isinstance(usage_info, dict) else {}
    t = today_info if isinstance(today_info, dict) else {}
    snap = extract_quota_snapshot(account, usage=u)

    five_pct = _safe_float(snap["pct_5h"])
    five_reset = to_iso(snap["reset_5h_at"])
    seven_pct = _safe_float(snap["pct_7d"])
    seven_reset = to_iso(snap["reset_7d_at"])

    today_requests = _safe_int(t.get("requests") or t.get("today_requests") or t.get("total_requests"), 0)
    today_tokens = _safe_int(t.get("tokens") or t.get("today_tokens") or t.get("total_tokens"), 0)
    today_cost = _safe_float(t.get("cost") or t.get("today_cost") or t.get("total_cost")) or 0.0
    updated_at = to_iso(parse_iso(u.get("updated_at") or t.get("updated_at")) or snap["usage_updated_at"])

    return {
        "five_hour_pct": five_pct,
        "five_hour_reset_at": five_reset,
        "seven_day_pct": seven_pct,
        "seven_day_reset_at": seven_reset,
        "today_requests": today_requests,
        "today_tokens": today_tokens,
        "today_cost": today_cost,
        "updated_at": updated_at,
    }


_SNAPSHOT_KEYS = (
    "id",
    "name",
    "platform",
    "type",
    "status",
    "schedulable",
    "concurrency",
    "priority",
    "notes",
    "proxy_id",
    "group_ids",
    "groups",
    "error_message",
    "extra",
    "expires_at",
    "created_at",
)


def _account_snapshot_changed(cached: Any, fresh: dict[str, Any]) -> bool:
    if not isinstance(cached, dict):
        return True
    for k in _SNAPSHOT_KEYS:
        if cached.get(k) != fresh.get(k):
            return True
    if extract_account_plan_type(cached) != extract_account_plan_type(fresh):
        return True
    return False


_AUTO_UPGRADE_TRANSITIONS: dict[tuple[str, str], tuple[str, str, str]] = {
    ("plus", "pro100"): ("Plus", "Pro100", "Pro200"),
    ("plus", "pro200"): ("Plus", "Pro200", "Pro500"),
    ("pro100", "pro200"): ("Pro100", "Pro200", "Pro500"),
}


def _matches_result_filter(item: dict[str, Any], result_filter: str) -> bool:
    checker = item.get("checker") if isinstance(item.get("checker"), dict) else item
    health_state = str(checker.get("health_state") or "unknown")
    rf = (result_filter or "all").strip().lower()
    if rf in ("", "all"):
        return True
    if rf in ("pro100", "pro200", "pro500"):
        pro_upgrade = item.get("pro_upgrade")
        return isinstance(pro_upgrade, dict) and pro_upgrade.get("current_tier") == rf
    if rf in ("pro_eligible", "pro200_eligible"):
        pro_upgrade = item.get("pro_upgrade")
        return (
            isinstance(pro_upgrade, dict)
            and pro_upgrade.get("status") == "eligible"
            and pro_upgrade.get("target_tier") == "pro200"
        )
    if rf == "pro500_eligible":
        pro_upgrade = item.get("pro_upgrade")
        return (
            isinstance(pro_upgrade, dict)
            and pro_upgrade.get("status") == "eligible"
            and pro_upgrade.get("target_tier") == "pro500"
        )
    if rf == "quota_paused":
        return bool(checker.get("quota_guard_paused"))
    if rf == "passive_degraded":
        return (
            str(checker.get("last_passive_signal_status") or "").lower() == "degraded"
            or int(checker.get("passive_degraded_streak") or 0) > 0
        )
    if rf == "degraded":
        return health_state in ("degraded", "manual_hold")
    if rf == "quarantined":
        return health_state in ("quarantined", "recovering")
    if rf == "upstream_503":
        return (
            health_state == "upstream_503"
            or (health_state == "minor_degraded" and checker.get("minor_retest_status") == "waiting")
            or checker.get("last_overall_status") == "upstream_503"
            or int(checker.get("consecutive_503") or 0) > 0
        )
    if rf == "minor_degraded":
        return health_state == "minor_degraded"
    if rf == "error":
        return health_state == "error"
    return health_state == rf


@router.get("/dashboard")
async def get_dashboard(
    search: Optional[str] = Query(default=None),
    group_id: Optional[int] = Query(default=None),
    result: str = Query(default="all"),
    platform: Optional[str] = Query(default=None),
    schedulable: str = Query(default="all"),
    refresh_usage: bool = Query(default=False),
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    synced_at = utc_now_iso()
    settings = await state.db.get_all_settings()
    naming = settings.get("naming") or {}
    auto_sched = settings.get("auto_schedule") or {}
    degraded_group_name = str(naming.get("degraded_group_name") or "降智隔离").strip()
    degraded_group_ids_known = {
        int(v)
        for v in (naming.get("degraded_group_id_by_platform") or {}).values()
        if str(v).isdigit()
    }
    minor_group_name = str(naming.get("minor_degraded_group_name") or "微降智").strip()
    minor_group_ids_known = {
        int(v)
        for v in (naming.get("minor_degraded_group_id_by_platform") or {}).values()
        if str(v).isdigit()
    }

    sub2api_connected = True
    raw_accounts: list[dict[str, Any]] = []
    raw_groups: list[dict[str, Any]] = []

    try:
        raw_accounts = await state.sub2api.list_accounts(page_size=200)
        raw_groups = await state.sub2api.list_all_groups()
    except Exception as exc:
        logger.warning("Dashboard failed to fetch live Sub2API data, falling back to cache: %s", exc)
        sub2api_connected = False
        all_states_cached = await state.db.get_all_account_states()
        for st in all_states_cached.values():
            if isinstance(st.get("cached_account"), dict):
                raw_accounts.append(st["cached_account"])

    # Ensure every account has a local state row, refresh cached snapshot, and track staged tier auto-transitions
    existing_states = await state.db.get_all_account_states()
    account_ids: list[int] = []
    for acc in raw_accounts:
        if acc.get("id") is None:
            continue
        aid = int(acc["id"])
        account_ids.append(aid)
        if aid not in existing_states:
            existing_states[aid] = await state.db.ensure_account_state(
                aid,
                cached_account=acc if sub2api_connected else None,
            )
        st_cur = existing_states[aid]
        if not sub2api_connected:
            # Disconnected fallback uses cached_account: never mutate cached snapshot or pro_tier_* state
            continue

        snapshot_changed = _account_snapshot_changed(st_cur.get("cached_account"), acc)
        auto_tier = detect_account_auto_tier(acc)
        prev_detected = st_cur.get("pro_detected_tier")
        tier_needs_check = (prev_detected is None) or (prev_detected != auto_tier)

        if not snapshot_changed and not tier_needs_check:
            # Steady state: zero locking and zero DB writes
            continue

        if tier_needs_check:
            auto_transition_meta: Optional[tuple[str, str, str]] = None
            log_from_tier: Optional[str] = None
            async with state.scheduler.get_account_state_lock(aid):
                latest_state = await state.db.get_account_state(aid)
                if latest_state is None:
                    latest_state = await state.db.ensure_account_state(aid, cached_account=acc)
                st_cur = latest_state
                state_patch: dict[str, Any] = {}
                if _account_snapshot_changed(st_cur.get("cached_account"), acc):
                    state_patch["cached_account"] = acc

                cur_detected = st_cur.get("pro_detected_tier")
                if cur_detected is None:
                    state_patch["pro_detected_tier"] = auto_tier
                elif cur_detected != auto_tier:
                    state_patch["pro_detected_tier"] = auto_tier
                    prev_snapshot = st_cur.get("cached_account")
                    rule_backfill_only = (
                        isinstance(prev_snapshot, dict)
                        and detect_account_auto_tier(prev_snapshot) == auto_tier
                    )
                    if not rule_backfill_only:
                        transition = _AUTO_UPGRADE_TRANSITIONS.get((cur_detected, auto_tier))
                        if transition is not None:
                            existing_changed_at = st_cur.get("pro_tier_changed_at")
                            existing_override = st_cur.get("pro_tier_override")
                            existing_changed_tier = st_cur.get("pro_tier_changed_tier")
                            existing_owner_tier = existing_changed_tier or (
                                existing_override or cur_detected
                            )
                            already_tracked_for_target = bool(
                                existing_changed_at
                                and existing_override == auto_tier
                                and existing_owner_tier == auto_tier
                            )
                            if already_tracked_for_target:
                                if existing_changed_tier is None:
                                    state_patch["pro_tier_changed_tier"] = auto_tier
                            else:
                                state_patch["pro_tier_changed_at"] = synced_at
                                state_patch["pro_tier_changed_tier"] = auto_tier
                                auto_transition_meta = transition
                                log_from_tier = cur_detected
                        elif not st_cur.get("pro_tier_override") and (
                            st_cur.get("pro_tier_changed_at") is not None
                            or st_cur.get("pro_tier_changed_tier") is not None
                        ):
                            state_patch["pro_tier_changed_at"] = None
                            state_patch["pro_tier_changed_tier"] = None

                if state_patch:
                    st_cur = await state.db.update_account_state(aid, **state_patch)
                existing_states[aid] = st_cur

            if auto_transition_meta is not None:
                from_label, to_label, next_target_label = auto_transition_meta
                await state.db.add_log(
                    "INFO",
                    "pro_upgrade",
                    f"检测到账号自动升级 {from_label} → {to_label}，已记录 {next_target_label} 起始时间",
                    account_id=aid,
                    account_name=str(acc.get("name") or f"#{aid}"),
                    details={
                        "from_tier": log_from_tier,
                        "to_tier": auto_tier,
                        "pro_tier_changed_at": synced_at,
                        "pro_tier_changed_tier": auto_tier,
                    },
                )
        elif snapshot_changed:
            existing_states[aid] = await state.db.update_account_state(aid, cached_account=acc)

    # Batch usage & today stats
    usage_map: dict[int, dict[str, Any]] = {}
    today_map: dict[int, dict[str, Any]] = {}
    if sub2api_connected and account_ids:
        try:
            usage_map = await state.sub2api.batch_usage(account_ids, force=refresh_usage)
        except Exception as exc:
            logger.debug("batch_usage unavailable: %s", exc)
        try:
            today_map = await state.sub2api.batch_today_stats(account_ids)
        except Exception as exc:
            logger.debug("batch_today_stats unavailable: %s", exc)

    questions = list(settings.get("questions") or [])
    questions.sort(key=lambda q: (int(q.get("sort_order", 0)), str(q.get("id", ""))))
    question_summaries = [
        {
            "id": str(q.get("id") or ""),
            "name": str(q.get("name") or q.get("id") or ""),
            "role": str(q.get("role") or "judge"),
            "enabled": bool(q.get("enabled", True)),
            "sort_order": int(q.get("sort_order", 0)),
        }
        for q in questions
    ]
    all_question_ids = [q["id"] for q in question_summaries]

    sparklines_by_acc = await state.db.get_sparklines_batch(account_ids, all_question_ids, limit_per_question=20)
    timelines_by_acc = await state.db.get_state_timelines_batch(account_ids, limit=10)
    probe_signals_by_acc = await state.db.get_pro_upgrade_signals(account_ids)

    pro_cfg = settings.get("pro_upgrade") or {}
    ops_502_map: dict[int, dict[str, Any]] = {}
    if (
        sub2api_connected
        and account_ids
        and bool(pro_cfg.get("enabled", True))
        and bool(pro_cfg.get("include_sub2api_ops_502", True))
    ):
        try:
            ops_502_map = await state.sub2api.get_upstream_502_by_account()
        except Exception as exc:
            logger.debug("get_upstream_502_by_account unavailable: %s", exc)

    # Group lookup map & counts
    group_map: dict[int, dict[str, Any]] = {}
    group_counts: dict[int, int] = {}
    for g in raw_groups:
        if g.get("id") is None:
            continue
        gid = int(g["id"])
        group_map[gid] = g
        group_counts[gid] = 0

    platforms_set: set[str] = set()
    full_accounts: list[dict[str, Any]] = []

    # Scheduler & summary counters (computed over all accounts before UI filters)
    covered_accounts = 0
    idle_accounts = 0
    available_concurrency = 0
    total_concurrency = 0
    unavailable_count = 0
    normal_count = 0
    degraded_count = 0
    upstream_503_count = 0
    minor_degraded_count = 0
    quarantined_count = 0
    recovering_count = 0
    manual_count = 0
    error_count = 0
    unknown_count = 0
    pro200_eligible_count = 0
    pro500_eligible_count = 0
    pro100_count = 0
    pro200_count = 0
    pro500_count = 0
    quota_guard_paused_count = 0
    passive_degraded_count = 0
    keepalive_today_count = 0

    ka_cfg = settings.get("quarantine_keepalive") or {}
    ka_today_key = local_date_str(utc_now(), str(ka_cfg.get("timezone") or "Asia/Shanghai"))

    for acc in raw_accounts:
        if acc.get("id") is None:
            continue
        aid = int(acc["id"])
        st = existing_states.get(aid) or {}
        strategy, strategy_source = resolve_account_strategy(acc, st, settings)

        plat = str(acc.get("platform") or "openai").lower()
        platforms_set.add(plat)

        gids = extract_account_group_ids(acc)
        acc_groups: list[dict[str, Any]] = []
        raw_acc_groups = acc.get("groups") if isinstance(acc.get("groups"), list) else []
        raw_g_names = {
            int(g["id"]): str(g.get("name") or f"Group {g['id']}")
            for g in raw_acc_groups
            if isinstance(g, dict) and g.get("id") is not None
        }
        for gid in gids:
            group_counts[gid] = group_counts.get(gid, 0) + 1
            g_name = raw_g_names.get(gid) or (str(group_map[gid].get("name")) if gid in group_map else f"#{gid}")
            acc_groups.append({"id": gid, "name": g_name})

        is_sched = bool(acc.get("schedulable", True))
        acc_status = str(acc.get("status") or "active").lower()
        conc = _safe_int(acc.get("concurrency"), 0)
        cur_conc = _safe_int(acc.get("current_concurrency"), 0)
        health = str(st.get("health_state") or "unknown")
        mode = str(st.get("mode") or "auto")

        if mode != "skip":
            covered_accounts += 1
        if is_sched and acc_status == "active":
            total_concurrency += conc
            available_concurrency += max(0, conc - cur_conc)
            if cur_conc == 0:
                idle_accounts += 1
        else:
            unavailable_count += 1

        if health == "normal":
            normal_count += 1
        elif health in ("degraded", "manual_hold"):
            degraded_count += 1
        elif health == "upstream_503":
            upstream_503_count += 1
        elif health == "minor_degraded":
            minor_degraded_count += 1
        elif health == "quarantined":
            quarantined_count += 1
        elif health == "recovering":
            recovering_count += 1
        elif health == "error":
            error_count += 1
        else:
            unknown_count += 1
        if mode == "manual" or health == "manual_hold":
            manual_count += 1
        if bool(st.get("quota_guard_paused")):
            quota_guard_paused_count += 1
        if (
            str(st.get("last_passive_signal_status") or "").lower() == "degraded"
            or int(st.get("passive_degraded_streak") or 0) > 0
        ):
            passive_degraded_count += 1
        if (
            str(st.get("keepalive_daily_date") or "") == ka_today_key
            and int(st.get("keepalive_daily_count") or 0) > 0
        ):
            keepalive_today_count += 1

        # Guarantee every configured question has a key in sparklines
        acc_sparks_raw = sparklines_by_acc.get(aid) or {}
        acc_sparks = {qid: acc_sparks_raw.get(qid, []) for qid in all_question_ids}

        pro_upgrade_info = compute_pro_upgrade_status(
            account=acc,
            state=st,
            probe_signals=probe_signals_by_acc.get(aid),
            ops_502=ops_502_map.get(aid),
            settings=settings,
            pro_tier_changed_tier=st.get("pro_tier_changed_tier"),
        )
        pu_status = pro_upgrade_info.get("status")
        pu_current_tier = pro_upgrade_info.get("current_tier")
        pu_target_tier = pro_upgrade_info.get("target_tier")
        if pu_status == "eligible" and pu_target_tier == "pro200":
            pro200_eligible_count += 1
        elif pu_status == "eligible" and pu_target_tier == "pro500":
            pro500_eligible_count += 1
        if pu_current_tier == "pro100":
            pro100_count += 1
        elif pu_current_tier == "pro200":
            pro200_count += 1
        elif pu_current_tier == "pro500":
            pro500_count += 1

        item = {
            "id": aid,
            "name": str(acc.get("name") or f"#{aid}"),
            "email": extract_account_email(acc),
            "platform": plat,
            "type": str(acc.get("type") or ""),
            "plan_type": extract_account_plan_type(acc),
            "subscription_expires_at": extract_subscription_expires_at(acc),
            "status": acc_status,
            "schedulable": is_sched,
            "concurrency": conc,
            "current_concurrency": cur_conc,
            "priority": _safe_int(acc.get("priority"), 50),
            "proxy_id": acc.get("proxy_id"),
            "notes": str(acc.get("notes") or ""),
            "groups": acc_groups,
            "original_group_ids": list(st.get("original_group_ids") or []),
            "last_used_at": to_iso(parse_iso(acc.get("last_used_at"))),
            "error_message": str(acc.get("error_message") or ""),
            "rate_limited_at": to_iso(parse_iso(acc.get("rate_limited_at"))),
            "rate_limit_reset_at": to_iso(parse_iso(acc.get("rate_limit_reset_at"))),
            "quota": _extract_quota(usage_map.get(aid), today_map.get(aid), acc),
            "pro_upgrade": pro_upgrade_info,
            "checker": {
                "health_state": health,
                "mode": mode,
                "strategy_id": strategy["id"],
                "strategy_name": strategy["name"],
                "strategy_source": strategy_source,
                "custom_model": st.get("custom_model"),
                "notes_override": st.get("notes_override"),
                "pro_baseline_at": st.get("pro_baseline_at"),
                "pro_tier_override": st.get("pro_tier_override"),
                "pro_tier_changed_at": st.get("pro_tier_changed_at"),
                "pro_tier_changed_tier": st.get("pro_tier_changed_tier"),
                "original_proxy_id": st.get("original_proxy_id"),
                "isolation_proxy_applied": bool(st.get("isolation_proxy_applied")),
                "quota_guard_paused": bool(st.get("quota_guard_paused")),
                "quota_guard_type": st.get("quota_guard_type"),
                "quota_guard_reason": st.get("quota_guard_reason"),
                "quota_guard_paused_at": st.get("quota_guard_paused_at"),
                "quota_guard_resume_at": st.get("quota_guard_resume_at"),
                "quota_guard_triggered_percent": st.get("quota_guard_triggered_percent"),
                "passive_degraded_streak": int(st.get("passive_degraded_streak") or 0),
                "last_passive_signal_status": st.get("last_passive_signal_status"),
                "last_passive_signal_reason": st.get("last_passive_signal_reason"),
                "last_passive_signal_detail": st.get("last_passive_signal_detail"),
                "last_passive_signal_at": st.get("last_passive_signal_at"),
                "last_passive_signal_model": st.get("last_passive_signal_model"),
                "last_passive_signal_source": st.get("last_passive_signal_source"),
                "keepalive_session_id": st.get("keepalive_session_id"),
                "last_keepalive_at": st.get("last_keepalive_at"),
                "next_keepalive_at": st.get("next_keepalive_at"),
                "keepalive_last_status": st.get("keepalive_last_status"),
                "keepalive_last_error": st.get("keepalive_last_error"),
                "keepalive_daily_date": st.get("keepalive_daily_date"),
                "keepalive_daily_count": (
                    int(st.get("keepalive_daily_count") or 0)
                    if str(st.get("keepalive_daily_date") or "") == ka_today_key
                    else 0
                ),
                "keepalive_total_count": int(st.get("keepalive_total_count") or 0),
                "keepalive_history_count": len(st.get("keepalive_history") or []),
                "is_probing": state.scheduler.is_probing(aid),
                "consecutive_degraded": int(st.get("consecutive_degraded") or 0),
                "consecutive_503": int(st.get("consecutive_503") or 0),
                "minor_group_id": st.get("minor_group_id"),
                "minor_entered_at": st.get("minor_entered_at"),
                "minor_retest_at": st.get("minor_retest_at"),
                "minor_retest_status": st.get("minor_retest_status"),
                "minor_reason": str(st.get("minor_reason") or ""),
                "last_overall_status": st.get("last_overall_status"),
                "recovery_pass_count": int(st.get("recovery_pass_count") or 0),
                "recovery_required": int(strategy.get("recovery_pass_count") or 1),
                "retest_fail_count": int(st.get("retest_fail_count") or 0),
                "quarantine_started_at": st.get("quarantine_started_at"),
                "quarantine_until": st.get("quarantine_until"),
                "quarantine_reason": str(st.get("quarantine_reason") or ""),
                "last_checked_at": st.get("last_checked_at"),
                "next_check_at": st.get("next_check_at"),
                "summary_passed": int(st.get("last_summary_passed") or 0),
                "summary_total": int(st.get("last_summary_total") or 0),
                "state_timeline": timelines_by_acc.get(aid) or [],
                "sparklines": acc_sparks,
            },
        }
        full_accounts.append(item)

    # Apply query filters
    filtered_accounts = full_accounts
    if search and search.strip():
        needle = search.strip().lower()
        filtered_accounts = [
            a
            for a in filtered_accounts
            if needle in a["name"].lower()
            or needle in a["email"].lower()
            or needle in a["notes"].lower()
            or needle == str(a["id"])
        ]
    if group_id is not None:
        filtered_accounts = [
            a for a in filtered_accounts if any(g["id"] == int(group_id) for g in a["groups"])
        ]
    if platform and platform.strip() and platform.strip().lower() != "all":
        plat_f = platform.strip().lower()
        filtered_accounts = [a for a in filtered_accounts if a["platform"] == plat_f]
    if schedulable and schedulable.strip().lower() in ("true", "false"):
        want_sched = schedulable.strip().lower() == "true"
        filtered_accounts = [a for a in filtered_accounts if a["schedulable"] is want_sched]
    if result and result.strip().lower() != "all":
        filtered_accounts = [
            a for a in filtered_accounts if _matches_result_filter(a, result)
        ]

    # Build groups list
    groups_out: list[dict[str, Any]] = []
    degraded_group_ids_all: set[int] = set(degraded_group_ids_known)
    minor_group_ids_all: set[int] = set(minor_group_ids_known)
    for gid, g in sorted(group_map.items(), key=lambda kv: kv[0]):
        g_name = str(g.get("name") or f"#{gid}")
        g_plat = str(g.get("platform") or "").lower()
        is_deg = gid in degraded_group_ids_known or (bool(degraded_group_name) and g_name == degraded_group_name)
        is_minor = gid in minor_group_ids_known or (bool(minor_group_name) and g_name == minor_group_name)
        if is_deg:
            degraded_group_ids_all.add(gid)
        if is_minor:
            minor_group_ids_all.add(gid)
        groups_out.append(
            {
                "id": gid,
                "name": g_name,
                "platform": g_plat,
                "account_count": group_counts.get(gid, 0),
                "is_degraded_group": is_deg,
                "is_minor_degraded_group": is_minor,
            }
        )

    summary_out = {
        "total_accounts": len(full_accounts),
        "covered_accounts": covered_accounts,
        "normal_count": normal_count,
        "degraded_count": degraded_count,
        "upstream_503_count": upstream_503_count,
        "minor_degraded_count": minor_degraded_count,
        "quarantined_count": quarantined_count,
        "recovering_count": recovering_count,
        "manual_count": manual_count,
        "error_count": error_count,
        "unknown_count": unknown_count,
        "pro200_eligible_count": pro200_eligible_count,
        "pro500_eligible_count": pro500_eligible_count,
        "pro100_count": pro100_count,
        "pro200_count": pro200_count,
        "pro500_count": pro500_count,
        "pro_eligible_count": pro200_eligible_count,
        "pro_already_pro_count": pro100_count + pro200_count + pro500_count,
        "quota_guard_paused_count": quota_guard_paused_count,
        "passive_degraded_count": passive_degraded_count,
        "keepalive_today_count": keepalive_today_count,
        "degraded_group_ids": sorted(degraded_group_ids_all),
        "minor_degraded_group_ids": sorted(minor_group_ids_all),
    }

    return {
        "synced_at": synced_at,
        "sub2api_connected": sub2api_connected,
        "scheduler": {
            "enabled": bool(auto_sched.get("enabled", True)),
            "running_probes": state.scheduler.running_probes,
            "max_concurrency": int(auto_sched.get("max_concurrency") or state.scheduler.max_concurrency),
            "covered_accounts": covered_accounts,
            "idle_accounts": idle_accounts,
            "available_concurrency": available_concurrency,
            "total_concurrency": total_concurrency,
            "unavailable_count": unavailable_count,
            "upstream_503_count": upstream_503_count,
            "minor_degraded_count": minor_degraded_count,
            "quarantined_count": quarantined_count,
            "recovering_count": recovering_count,
            "manual_count": manual_count,
            "quota_guard_paused_count": quota_guard_paused_count,
        },
        "summary": summary_out,
        "minor_degraded_group_ids": sorted(minor_group_ids_all),
        "groups": groups_out,
        "platforms": sorted(platforms_set),
        "questions": question_summaries,
        "accounts": filtered_accounts,
    }


@router.post("/accounts/probe-batch")
async def probe_accounts_batch(
    body: ProbeBatchRequest,
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    queued = await state.scheduler.enqueue_batch_probe(
        account_ids=body.account_ids,
        all_enabled=body.all_enabled,
    )
    await state.db.add_log(
        "INFO",
        "probe",
        f"触发批量探测任务，入队 {queued} 个账号",
        details={"account_ids": body.account_ids, "all_enabled": body.all_enabled, "queued": queued},
    )
    return {"queued": queued}


@router.post("/accounts/batch-settings")
async def batch_update_account_settings(
    body: BatchSettingsRequest,
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    updated = 0
    action_count = 0
    for raw_id in body.account_ids:
        aid = int(raw_id)
        patch: dict[str, Any] = {}
        if body.mode is not None:
            patch["mode"] = body.mode
        if "strategy_id" in body.model_fields_set:
            patch["strategy_id"] = body.strategy_id or None
        if patch:
            async with state.scheduler.get_account_state_lock(aid):
                await state.db.update_account_state(aid, **patch)
            updated += 1

    if body.action == "probe" and body.account_ids:
        action_count = await state.scheduler.enqueue_batch_probe(account_ids=body.account_ids)
    elif body.action == "release":
        for raw_aid in body.account_ids:
            aid_int = int(raw_aid)
            async with state.scheduler.get_account_transition_lock(aid_int):
                async with state.scheduler.get_account_state_lock(aid_int):
                    state.state_machine.bump_state_epoch(aid_int)
                await state.state_machine.manual_release(aid_int)
            action_count += 1
    elif body.action == "quarantine":
        for raw_aid in body.account_ids:
            aid_int = int(raw_aid)
            async with state.scheduler.get_account_transition_lock(aid_int):
                async with state.scheduler.get_account_state_lock(aid_int):
                    state.state_machine.bump_state_epoch(aid_int)
                await state.state_machine.manual_quarantine(aid_int)
            action_count += 1
    elif body.action == "minor_degrade":
        for raw_aid in body.account_ids:
            aid_int = int(raw_aid)
            async with state.scheduler.get_account_transition_lock(aid_int):
                async with state.scheduler.get_account_state_lock(aid_int):
                    state.state_machine.bump_state_epoch(aid_int)
                await state.state_machine.manual_minor_degrade(aid_int)
            action_count += 1

    return {"ok": True, "updated": updated, "action_count": action_count}


@router.post("/accounts/{account_id}/probe")
async def probe_single_account(
    account_id: int,
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    summary = await state.scheduler.probe_single_account(account_id, trigger_type="manual")
    return {"ok": True, "run": summary.to_dict()}


@router.post("/accounts/{account_id}/keepalive")
async def trigger_account_keepalive(
    account_id: int,
    body: KeepaliveTriggerRequest = KeepaliveTriggerRequest(),
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    result = await state.scheduler.run_single_keepalive(
        account_id,
        prompt=body.prompt,
        force=body.force,
    )
    return {"ok": result.ok, "result": result.to_dict()}


@router.post("/accounts/{account_id}/connect-test")
async def connect_test_account(
    account_id: int,
    model_id: str = Query(default=""),
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    res = await state.sub2api.native_connect_test(account_id, model_id=model_id)
    await state.db.add_log(
        "INFO" if res.get("ok") else "WARNING",
        "connect_test",
        f"原生连通测试{'成功' if res.get('ok') else '失败'} (耗时 {res.get('latency_ms', 0)}ms)",
        account_id=account_id,
        details={"ok": res.get("ok"), "latency_ms": res.get("latency_ms"), "error": res.get("error")},
    )
    out = {
        "ok": bool(res.get("ok")),
        "status": str(res.get("status") or ("ok" if res.get("ok") else "error")),
        "output": str(res.get("output") or ""),
        "latency_ms": int(res.get("latency_ms") or 0),
    }
    if res.get("error"):
        out["error"] = str(res["error"])
    return out


@router.post("/accounts/{account_id}/schedulable")
async def set_account_schedulable(
    account_id: int,
    body: SchedulableRequest,
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    try:
        await state.sub2api.set_schedulable(account_id, body.schedulable)
    except Sub2APIError as exc:
        raise HTTPException(
            status_code=exc.status_code or status.HTTP_502_BAD_GATEWAY,
            detail=str(exc),
        ) from exc

    if body.schedulable:
        acc_state = await state.db.get_account_state(account_id)
        if acc_state and bool(acc_state.get("quota_guard_paused")):
            await state.quota_guard.clear_and_snooze_on_manual_enable(account_id, acc_state)

    await state.db.add_log(
        "INFO",
        "account",
        f"管理员手动{'开启' if body.schedulable else '暂停'}账号调度",
        account_id=account_id,
        details={"schedulable": body.schedulable},
    )
    return {"ok": True, "account_id": account_id, "schedulable": body.schedulable}


@router.post("/accounts/{account_id}/quota-guard/release")
async def release_quota_guard_account(
    account_id: int,
    body: QuotaGuardReleaseRequest = QuotaGuardReleaseRequest(),
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    try:
        res = await state.quota_guard.manual_release_quota_guard(
            account_id,
            enable_schedulable=body.enable_schedulable,
        )
    except Sub2APIError as exc:
        raise HTTPException(
            status_code=exc.status_code or status.HTTP_502_BAD_GATEWAY,
            detail=str(exc),
        ) from exc
    return {
        "ok": True,
        "account_id": account_id,
        "schedulable_enabled": res["schedulable_enabled"],
        "snooze_until": res["snooze_until"],
        "state": res["state"],
    }


@router.post("/accounts/{account_id}/refresh-usage")
async def refresh_account_usage(
    account_id: int,
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    try:
        usage = await state.sub2api.batch_usage([account_id], force=True)
        today = await state.sub2api.batch_today_stats([account_id])
    except Sub2APIError as exc:
        raise HTTPException(
            status_code=exc.status_code or status.HTTP_502_BAD_GATEWAY,
            detail=str(exc),
        ) from exc
    return {
        "ok": True,
        "account_id": account_id,
        "usage": usage.get(account_id),
        "today_stats": today.get(account_id),
    }


@router.post("/accounts/{account_id}/quarantine")
async def manual_quarantine_account(
    account_id: int,
    body: QuarantineRequest = QuarantineRequest(),
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    async with state.scheduler.get_account_transition_lock(account_id):
        async with state.scheduler.get_account_state_lock(account_id):
            state.state_machine.bump_state_epoch(account_id)
        updated = await state.state_machine.manual_quarantine(
            account_id,
            reason=body.reason,
            cooldown_days=body.cooldown_days,
        )
    return {"ok": True, "state": updated}


@router.post("/accounts/{account_id}/minor-degrade")
async def manual_minor_degrade_account(
    account_id: int,
    body: MinorDegradeRequest = MinorDegradeRequest(),
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    async with state.scheduler.get_account_transition_lock(account_id):
        async with state.scheduler.get_account_state_lock(account_id):
            state.state_machine.bump_state_epoch(account_id)
        updated = await state.state_machine.manual_minor_degrade(
            account_id,
            reason=body.reason,
            retest_wait_min=body.retest_wait_min,
        )
    return {"ok": True, "state": updated}


@router.post("/accounts/{account_id}/release")
async def manual_release_account(
    account_id: int,
    body: ReleaseRequest = ReleaseRequest(),
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    async with state.scheduler.get_account_transition_lock(account_id):
        async with state.scheduler.get_account_state_lock(account_id):
            state.state_machine.bump_state_epoch(account_id)
        updated = await state.state_machine.manual_release(
            account_id,
            restore_groups=body.restore_groups,
            enable_schedulable=body.enable_schedulable,
        )
    return {"ok": True, "state": updated}


@router.get("/accounts/{account_id}/history")
async def get_account_history(
    account_id: int,
    limit: int = Query(default=100, ge=1, le=500),
    question_id: Optional[str] = Query(default=None),
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    acc_state = await state.db.get_account_state(account_id)
    history = await state.db.get_account_history(account_id, limit=limit, question_id=question_id or None)
    return {
        "account_id": account_id,
        "state": acc_state,
        **history,
    }


@router.put("/accounts/{account_id}/settings")
async def update_account_settings(
    account_id: int,
    body: AccountSettingsRequest,
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    validated_baseline: Optional[str] = None
    has_baseline_field = "pro_baseline_at" in body.model_fields_set
    if has_baseline_field:
        try:
            validated_baseline = normalize_pro_baseline_input(body.pro_baseline_at)
        except ValueError as exc:
            raise HTTPException(
                status_code=422,
                detail=str(exc),
            ) from exc

    validated_override: Optional[str] = None
    has_override_field = "pro_tier_override" in body.model_fields_set
    if has_override_field:
        try:
            validated_override = normalize_pro_tier_override(body.pro_tier_override)
        except ValueError as exc:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail=str(exc),
            ) from exc

    async with state.scheduler.get_account_state_lock(account_id):
        existing_state = await state.db.get_account_state(account_id) or {}
        patch: dict[str, Any] = {}
        if "mode" in body.model_fields_set:
            patch["mode"] = body.mode
        if "strategy_id" in body.model_fields_set:
            patch["strategy_id"] = body.strategy_id or None
        if "custom_model" in body.model_fields_set:
            patch["custom_model"] = (body.custom_model or "").strip() or None
        if "notes_override" in body.model_fields_set:
            patch["notes_override"] = body.notes_override
        if has_baseline_field:
            patch["pro_baseline_at"] = validated_baseline
        if has_override_field:
            new_override = validated_override
            patch["pro_tier_override"] = new_override
            prev_override = existing_state.get("pro_tier_override")
            detected_tier = existing_state.get("pro_detected_tier")
            if detected_tier is None and isinstance(existing_state.get("cached_account"), dict):
                detected_tier = detect_account_auto_tier(existing_state["cached_account"])
            prev_effective_tier = prev_override or detected_tier
            if new_override in ("pro100", "pro200"):
                if prev_effective_tier != new_override:
                    patch["pro_tier_changed_at"] = utc_now_iso()
                    patch["pro_tier_changed_tier"] = new_override
            elif new_override in ("plus", "pro500"):
                patch["pro_tier_changed_at"] = None
                patch["pro_tier_changed_tier"] = None
            else:
                owner_tier = existing_state.get("pro_tier_changed_tier") or (
                    prev_override if prev_override in ("pro100", "pro200") else detected_tier
                )
                if detected_tier not in ("pro100", "pro200") or owner_tier != detected_tier:
                    patch["pro_tier_changed_at"] = None
                    patch["pro_tier_changed_tier"] = None
        if not patch:
            patch = {
                "mode": body.mode,
                "strategy_id": body.strategy_id or None,
            }

        updated = await state.db.update_account_state(account_id, **patch)
    log_parts: list[str] = []
    if "mode" in patch:
        log_parts.append(f"mode={patch['mode']}")
    if "strategy_id" in patch:
        log_parts.append(f"strategy_id={patch['strategy_id'] or 'inherit'}")
    if "pro_baseline_at" in patch:
        log_parts.append(f"pro_baseline_at={patch['pro_baseline_at'] or 'clear'}")
    if "pro_tier_override" in patch:
        log_parts.append(f"pro_tier_override={patch['pro_tier_override'] or 'auto'}")
    await state.db.add_log(
        "INFO",
        "settings",
        f"更新账号检测配置: {', '.join(log_parts) or 'no-op'}",
        account_id=account_id,
        details=patch,
    )
    return {"ok": True, "state": updated}
