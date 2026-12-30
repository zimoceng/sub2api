from __future__ import annotations

import copy
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

import httpx
import pytest

from app.database import Database
from app.models import ProbeQuestionResult
from app.notifier import Notifier
from app.prober import AccountProber
from app.quota_guard import evaluate_probe_quota_guard
from app.scheduler import QUOTA_DEFER_JITTER_RANGE_SEC, ProbeScheduler
from app.state_machine import (
    AccountStateMachine,
    compute_next_check_at,
    is_slow_probe_eligible,
)
from app.sub2api_client import Sub2APIClient
from app.utils import parse_iso, to_iso
from tests.conftest import FakeSub2APIClient


def _mk_result(
    qid: str,
    status: str,
    *,
    http_status: int = 200,
    reason: str = "",
) -> ProbeQuestionResult:
    return ProbeQuestionResult(
        question_id=qid,
        question_name="Ciallo 暗号" if qid == "q_ciallo" else "糖果推理",
        question_role="judge",
        prompt="ciallo" if qid == "q_ciallo" else "candy",
        model_used="gpt-6.2-sol",
        proxy_used="direct",
        status=status,
        http_status=http_status,
        latency_ms=220,
        raw_answer="Ciallo~(c・w<)★" if status == "normal" else "Ciallo!",
        extracted_answer="21" if (qid == "q_candy" and status == "normal") else "",
        reason=reason or ("正常" if status == "normal" else "异常"),
    )


# ======================================================================
# Hardening 1: Exhausted / Rate-Limited Probe Guard for ALL Accounts
# ======================================================================
def test_evaluate_probe_quota_guard_thresholds_stale_reset_and_platform_scope() -> None:
    now = datetime(2026, 12, 13, 10, 0, 0, tzinfo=timezone.utc)
    future_2h = to_iso(now + timedelta(hours=2))
    future_3d = to_iso(now + timedelta(days=3))
    future_20m = to_iso(now + timedelta(minutes=20))
    past_5m = to_iso(now - timedelta(minutes=5))

    # 1. Defaults when quota_guard keys omitted: 5h=75%, 7d=90%
    settings_default_empty: dict[str, Any] = {"quota_guard": {"enabled": True}}
    acc_oauth = {
        "id": 1,
        "platform": "openai",
        "type": "oauth",
        "schedulable": False,
        "extra": {"codex_5h_used_percent": 74, "codex_5h_reset_at": future_2h},
    }
    assert evaluate_probe_quota_guard(acc_oauth, settings_default_empty, now=now) is None

    acc_oauth["extra"]["codex_5h_used_percent"] = 75
    g_5h = evaluate_probe_quota_guard(acc_oauth, settings_default_empty, now=now)
    assert g_5h is not None
    assert g_5h["reasons"] == ["5h_quota"]
    assert g_5h["reset_at"] == now + timedelta(hours=2)
    assert g_5h["threshold_5h"] == 75.0

    # 7d default = 90%
    acc_7d = {
        "id": 2,
        "platform": "openai",
        "type": "oauth",
        "schedulable": False,
        "extra": {"codex_7d_used_percent": 89, "codex_7d_reset_at": future_3d},
    }
    assert evaluate_probe_quota_guard(acc_7d, settings_default_empty, now=now) is None
    acc_7d["extra"]["codex_7d_used_percent"] = 90
    g_7d = evaluate_probe_quota_guard(acc_7d, settings_default_empty, now=now)
    assert g_7d is not None
    assert g_7d["reasons"] == ["7d_quota"]
    assert g_7d["reset_at"] == now + timedelta(days=3)
    assert g_7d["threshold_7d"] == 90.0

    # 2. quota_guard.enabled=False -> fallback to >= 95% for both 5h and 7d
    settings_disabled = {
        "quota_guard": {"enabled": False, "max_5h_percent": 75, "max_7d_percent": 90}
    }
    acc_94 = {
        "id": 3,
        "platform": "openai",
        "type": "oauth",
        "extra": {
            "codex_5h_used_percent": 94,
            "codex_5h_reset_at": future_2h,
            "codex_7d_used_percent": 94,
            "codex_7d_reset_at": future_3d,
        },
    }
    assert evaluate_probe_quota_guard(acc_94, settings_disabled, now=now) is None

    acc_95 = {
        "id": 4,
        "platform": "openai",
        "type": "oauth",
        "extra": {"codex_5h_used_percent": 95, "codex_5h_reset_at": future_2h},
    }
    g_disabled_95 = evaluate_probe_quota_guard(acc_95, settings_disabled, now=now)
    assert g_disabled_95 is not None
    assert g_disabled_95["threshold_5h"] == 95.0

    # 3. Stale past reset_at MUST NEVER block (even at 100%!)
    acc_stale_5h = {
        "id": 5,
        "platform": "openai",
        "type": "oauth",
        "extra": {"codex_5h_used_percent": 100, "codex_5h_reset_at": past_5m},
    }
    assert evaluate_probe_quota_guard(acc_stale_5h, settings_default_empty, now=now) is None

    acc_stale_7d = {
        "id": 6,
        "platform": "openai",
        "type": "oauth",
        "extra": {"codex_7d_used_percent": 100, "codex_7d_reset_at": past_5m},
    }
    assert evaluate_probe_quota_guard(acc_stale_7d, settings_default_empty, now=now) is None

    # Missing reset_at (no future reset window) MUST NOT block stale percentages
    acc_no_reset = {
        "id": 7,
        "platform": "openai",
        "type": "oauth",
        "extra": {"codex_5h_used_percent": 100},
    }
    assert evaluate_probe_quota_guard(acc_no_reset, settings_default_empty, now=now) is None

    # 4. rate_limit_reset_at > now blocks ANY platform/type; <= now does NOT block
    acc_ant_rl = {
        "id": 8,
        "platform": "anthropic",
        "type": "apikey",
        "rate_limit_reset_at": future_20m,
        "extra": {},
    }
    g_rl = evaluate_probe_quota_guard(acc_ant_rl, settings_default_empty, now=now)
    assert g_rl is not None
    assert g_rl["reasons"] == ["rate_limit"]
    assert g_rl["reset_at"] == now + timedelta(minutes=20)

    acc_ant_rl_past = {**acc_ant_rl, "rate_limit_reset_at": past_5m}
    assert evaluate_probe_quota_guard(acc_ant_rl_past, settings_default_empty, now=now) is None

    # 5. Quota % checks ONLY apply to OpenAI OAuth when only_oauth_openai=True
    acc_openai_key = {
        "id": 9,
        "platform": "openai",
        "type": "apikey",
        "extra": {"codex_5h_used_percent": 100, "codex_5h_reset_at": future_2h},
    }
    assert evaluate_probe_quota_guard(acc_openai_key, settings_default_empty, now=now) is None
    assert (
        evaluate_probe_quota_guard(
            acc_openai_key, {"quota_guard": {"enabled": True, "only_oauth_openai": False}}, now=now
        )
        is not None
    )

    # 6. Combined active rate_limit + 5h + 7d takes the LATEST active reset timestamp
    acc_combo = {
        "id": 10,
        "platform": "openai",
        "type": "oauth",
        "rate_limit_reset_at": future_20m,
        "extra": {
            "codex_5h_used_percent": 100,
            "codex_5h_reset_at": future_2h,
            "codex_7d_used_percent": 95,
            "codex_7d_reset_at": future_3d,
        },
    }
    g_combo = evaluate_probe_quota_guard(acc_combo, settings_default_empty, now=now)
    assert g_combo is not None
    assert set(g_combo["reasons"]) == {"rate_limit", "5h_quota", "7d_quota"}
    assert g_combo["reset_at"] == now + timedelta(days=3)


@pytest.mark.asyncio
async def test_scheduler_exhausted_and_rate_limited_guard_all_accounts_defers_logs_once_and_allows_manual(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "hardening_qguard.db")
    await db.init()
    await db.update_settings(
        {
            "quota_guard": {
                "enabled": True,
                "max_5h_percent": 75,
                "max_7d_percent": 90,
                "resume_buffer_sec": 90,
                "skip_probes_while_cooling": False,  # Live exhaustion/rate-limit guard MUST still protect!
                "only_oauth_openai": True,
            },
            "auto_schedule": {
                "unschedulable_probe_mode": "normal",  # Isolate Fix 1 from slow/skip mode
            },
        }
    )

    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc).replace(microsecond=0)
    past_iso = to_iso(now - timedelta(minutes=10))
    reset_5h = now + timedelta(hours=2)
    reset_7d = now + timedelta(days=2)
    rl_reset = now + timedelta(minutes=45)

    base_oauth = copy.deepcopy(fake.accounts[1])
    base_oauth["proxy_id"] = None
    base_oauth["extra"] = {}

    fake.accounts = {
        # #601: manually paused (schedulable=False, quota_guard_paused=0), active 5h=80% >= 75% -> SKIP + defer!
        601: {
            **copy.deepcopy(base_oauth),
            "id": 601,
            "name": "paused-exhausted-5h",
            "schedulable": False,
            "extra": {
                "codex_5h_used_percent": 80,
                "codex_5h_reset_at": to_iso(reset_5h),
            },
        },
        # #602: manually paused (schedulable=False, quota_guard_paused=0), active 7d=95% >= 90% -> SKIP + defer!
        602: {
            **copy.deepcopy(base_oauth),
            "id": 602,
            "name": "paused-exhausted-7d",
            "schedulable": False,
            "extra": {
                "codex_7d_used_percent": 95,
                "codex_7d_reset_at": to_iso(reset_7d),
            },
        },
        # #603: active (schedulable=True), rate_limit_reset_at in future -> SKIP + defer!
        603: {
            **copy.deepcopy(base_oauth),
            "id": 603,
            "name": "active-rate-limited",
            "schedulable": True,
            "rate_limit_reset_at": to_iso(rl_reset),
        },
        # #604: Anthropic apikey, rate_limit_reset_at in future -> SKIP + defer (rate_limit applies to all)!
        604: {
            **copy.deepcopy(base_oauth),
            "id": 604,
            "name": "anthropic-rate-limited",
            "platform": "anthropic",
            "type": "apikey",
            "schedulable": False,
            "rate_limit_reset_at": to_iso(rl_reset),
        },
        # #605: OpenAI apikey with 5h=100% (no rate_limit_reset_at) -> PROBED (only_oauth_openai=True)!
        605: {
            **copy.deepcopy(base_oauth),
            "id": 605,
            "name": "openai-apikey-not-blocked-by-pct",
            "platform": "openai",
            "type": "apikey",
            "schedulable": False,
            "extra": {
                "codex_5h_used_percent": 100,
                "codex_5h_reset_at": to_iso(reset_5h),
            },
        },
        # #606: manually paused OAuth with STALE 5h=100% (reset_5h_at in PAST) -> MUST PROBE!
        606: {
            **copy.deepcopy(base_oauth),
            "id": 606,
            "name": "paused-stale-reset",
            "schedulable": False,
            "extra": {
                "codex_5h_used_percent": 100,
                "codex_5h_reset_at": to_iso(now - timedelta(minutes=2)),
            },
        },
        # #609: active (schedulable=True) OAuth with 5h=78% >= 75% -> SKIP + defer!
        609: {
            **copy.deepcopy(base_oauth),
            "id": 609,
            "name": "active-exhausted-5h",
            "schedulable": True,
            "extra": {
                "codex_5h_used_percent": 78,
                "codex_5h_reset_at": to_iso(reset_5h),
            },
        },
        # #610: quota_guard_paused=1 OAuth with 5h=82% >= 75% -> SKIP + defer even when skip_probes_while_cooling=False!
        610: {
            **copy.deepcopy(base_oauth),
            "id": 610,
            "name": "qg-paused-exhausted-5h",
            "schedulable": False,
            "extra": {
                "codex_5h_used_percent": 82,
                "codex_5h_reset_at": to_iso(reset_5h),
            },
        },
    }

    for aid in fake.accounts:
        await db.update_account_state(
            aid,
            health_state="normal",
            mode="auto",
            next_check_at=past_iso,
            quota_guard_paused=1 if aid == 610 else 0,
            cached_account=fake.accounts[aid],
        )

    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    spawned: list[tuple[int, str]] = []
    scheduler._spawn_probe = lambda account_id, *, trigger_type, account_hint=None: spawned.append(  # type: ignore[method-assign]
        (account_id, trigger_type)
    )

    # Tick 1
    await scheduler._tick()
    spawned_ids = [aid for aid, _ in spawned]
    assert 601 not in spawned_ids
    assert 602 not in spawned_ids
    assert 603 not in spawned_ids
    assert 604 not in spawned_ids
    assert 609 not in spawned_ids
    assert 610 not in spawned_ids
    assert 605 in spawned_ids
    assert 606 in spawned_ids

    # Verify next_check_at advanced safely past reset_at + resume_buffer_sec(90s) + jitter(30..240s)
    lo_j, hi_j = QUOTA_DEFER_JITTER_RANGE_SEC
    for aid, expected_reset in (
        (601, reset_5h),
        (602, reset_7d),
        (603, rl_reset),
        (604, rl_reset),
        (609, reset_5h),
        (610, reset_5h),
    ):
        st = await db.get_account_state(aid)
        assert st is not None
        nxt = parse_iso(st["next_check_at"])
        assert nxt is not None
        min_expected = expected_reset + timedelta(seconds=90 + lo_j - 2)
        max_expected = expected_reset + timedelta(seconds=90 + hi_j + 2)
        assert min_expected <= nxt <= max_expected, f"account {aid} next_check_at {nxt} outside [{min_expected}, {max_expected}]"

    # Verify structured log written ONCE per deferred account, and repeated ticks DO NOT spam logs!
    logs_t1 = await db.get_logs(category="quota_guard", account_id=601)
    assert logs_t1["total"] == 1
    assert logs_t1["items"][0]["details"]["event"] == "probe_skipped_quota_or_rate_limit"

    spawned.clear()
    await scheduler._tick()
    await scheduler._tick()
    logs_t3 = await db.get_logs(category="quota_guard", account_id=601)
    assert logs_t3["total"] == 1  # ZERO log spam on subsequent ticks!

    # reschedule_all() MUST NOT pull deferred next_check_at of exhausted #601 back early
    nxt_before_resched = (await db.get_account_state(601))["next_check_at"]
    await scheduler.reschedule_all()
    assert (await db.get_account_state(601))["next_check_at"] == nxt_before_resched

    # quota_guard.enabled=False still protects >= 95% while allowing 90%
    fake.accounts[607] = {
        **copy.deepcopy(base_oauth),
        "id": 607,
        "name": "disabled-qg-96pct",
        "schedulable": False,
        "extra": {"codex_5h_used_percent": 96, "codex_5h_reset_at": to_iso(reset_5h)},
    }
    fake.accounts[608] = {
        **copy.deepcopy(base_oauth),
        "id": 608,
        "name": "disabled-qg-90pct",
        "schedulable": False,
        "extra": {"codex_5h_used_percent": 90, "codex_5h_reset_at": to_iso(reset_5h)},
    }
    for aid in (607, 608):
        await db.update_account_state(
            aid,
            health_state="normal",
            mode="auto",
            next_check_at=past_iso,
            cached_account=fake.accounts[aid],
        )
    await db.update_settings({"quota_guard": {"enabled": False}})
    scheduler._last_sync_ts = 0.0
    spawned.clear()
    await scheduler._tick()
    spawned_disabled = {aid for aid, _ in spawned}
    assert 607 not in spawned_disabled  # 96% >= 95% fallback -> blocked!
    assert 608 in spawned_disabled  # 90% < 95% fallback -> allowed!

    # Manual probe (立即检测) on exhausted AND rate-limited manually paused accounts is NEVER blocked!
    async def mock_probe_ok(account_id, questions, request_config, **kwargs):
        return [_mk_result(q["id"], "normal") for q in questions]

    prober.probe_account = mock_probe_ok  # type: ignore[method-assign]
    manual_601 = await scheduler.probe_single_account(601, trigger_type="manual")
    manual_603 = await scheduler.probe_single_account(603, trigger_type="manual")
    assert manual_601.overall_status == "normal"
    assert manual_603.overall_status == "normal"

    await db.close()


# ======================================================================
# Hardening 2: unschedulable_probe_mode="slow" MUST NOT Override Urgent Retests
# ======================================================================
@pytest.mark.asyncio
async def test_slow_mode_only_applies_to_steady_states_and_never_delays_urgent_503_degraded_minor_recovering(
    tmp_path: Path,
) -> None:
    # 1. Direct unit tests for is_slow_probe_eligible()
    assert is_slow_probe_eligible({"health_state": "normal", "consecutive_503": 0, "consecutive_degraded": 0}) is True
    assert is_slow_probe_eligible({"health_state": "unknown", "consecutive_503": 0, "consecutive_degraded": 0}) is True
    assert is_slow_probe_eligible({"health_state": "error", "consecutive_503": 0, "consecutive_degraded": 0}) is True

    assert is_slow_probe_eligible({"health_state": "upstream_503", "consecutive_503": 1, "consecutive_degraded": 0}) is False
    assert is_slow_probe_eligible({"health_state": "degraded", "consecutive_503": 0, "consecutive_degraded": 1}) is False
    assert is_slow_probe_eligible({"health_state": "minor_degraded", "consecutive_503": 3, "consecutive_degraded": 0}) is False
    assert is_slow_probe_eligible({"health_state": "recovering", "consecutive_503": 0, "consecutive_degraded": 0}) is False
    assert is_slow_probe_eligible({"health_state": "quarantined", "consecutive_503": 0, "consecutive_degraded": 0}) is False
    assert is_slow_probe_eligible({"health_state": "manual_hold", "consecutive_503": 0, "consecutive_degraded": 0}) is False
    # Error / normal states with active streak counters MUST NOT be slowed!
    assert is_slow_probe_eligible({"health_state": "error", "consecutive_503": 2, "consecutive_degraded": 0}) is False
    assert is_slow_probe_eligible({"health_state": "error", "consecutive_503": 0, "consecutive_degraded": 1}) is False
    assert is_slow_probe_eligible({"health_state": "normal", "consecutive_503": 1, "consecutive_degraded": 0}) is False

    # 2. Scheduler _tick() with unschedulable_probe_mode="slow" (480m) & all paused accounts checked only 15m ago!
    db = Database(tmp_path / "hardening_slow.db")
    await db.init()
    await db.update_settings(
        {
            "auto_schedule": {
                "unschedulable_probe_mode": "slow",
                "unschedulable_interval_min": 480,
                "min_interval_min": 20,
                "max_interval_min": 30,
                "consecutive_degraded_to_quarantine": 2,
            }
        }
    )

    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc).replace(microsecond=0)
    checked_15m_ago = to_iso(now - timedelta(minutes=15))
    past_due = to_iso(now - timedelta(minutes=2))
    q_future = to_iso(now + timedelta(days=4))

    base_paused = copy.deepcopy(fake.accounts[1])
    base_paused["schedulable"] = False
    base_paused["proxy_id"] = None
    base_paused["extra"] = {}

    fake.accounts = {
        701: {**copy.deepcopy(base_paused), "id": 701, "name": "paused-503-streak"},
        702: {**copy.deepcopy(base_paused), "id": 702, "name": "paused-degraded-streak"},
        703: {**copy.deepcopy(base_paused), "id": 703, "name": "paused-minor-degraded"},
        704: {**copy.deepcopy(base_paused), "id": 704, "name": "paused-recovering"},
        705: {**copy.deepcopy(base_paused), "id": 705, "name": "paused-error-mid-503-streak"},
        706: {**copy.deepcopy(base_paused), "id": 706, "name": "paused-steady-normal"},
        707: {**copy.deepcopy(base_paused), "id": 707, "name": "paused-steady-error"},
        708: {**copy.deepcopy(base_paused), "id": 708, "name": "paused-quarantined-5d"},
    }

    await db.update_account_state(
        701, health_state="upstream_503", consecutive_503=1, last_checked_at=checked_15m_ago, next_check_at=past_due, cached_account=fake.accounts[701]
    )
    await db.update_account_state(
        702, health_state="degraded", consecutive_degraded=1, last_checked_at=checked_15m_ago, next_check_at=past_due, cached_account=fake.accounts[702]
    )
    await db.update_account_state(
        703,
        health_state="minor_degraded",
        minor_retest_status="waiting",
        minor_retest_at=past_due,
        consecutive_503=3,
        last_checked_at=checked_15m_ago,
        next_check_at=past_due,
        cached_account=fake.accounts[703],
    )
    await db.update_account_state(
        704, health_state="recovering", recovery_pass_count=1, last_checked_at=checked_15m_ago, next_check_at=past_due, cached_account=fake.accounts[704]
    )
    await db.update_account_state(
        705, health_state="error", consecutive_503=2, last_checked_at=checked_15m_ago, next_check_at=past_due, cached_account=fake.accounts[705]
    )
    await db.update_account_state(
        706, health_state="normal", consecutive_503=0, consecutive_degraded=0, last_checked_at=checked_15m_ago, next_check_at=past_due, cached_account=fake.accounts[706]
    )
    await db.update_account_state(
        707, health_state="error", consecutive_503=0, consecutive_degraded=0, last_checked_at=checked_15m_ago, next_check_at=past_due, cached_account=fake.accounts[707]
    )
    await db.update_account_state(
        708,
        health_state="quarantined",
        quarantine_until=q_future,
        last_checked_at=checked_15m_ago,
        next_check_at=q_future,
        cached_account=fake.accounts[708],
    )

    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    spawned: list[tuple[int, str]] = []
    scheduler._spawn_probe = lambda account_id, *, trigger_type, account_hint=None: spawned.append(  # type: ignore[method-assign]
        (account_id, trigger_type)
    )

    await scheduler._tick()
    spawned_map = dict(spawned)
    # Urgent states MUST all fire promptly (NOT stretched to 480m!)
    assert spawned_map[701] == "scheduled"
    assert spawned_map[702] == "scheduled"
    assert spawned_map[703] == "minor_retest"
    assert spawned_map[704] == "retest"
    assert spawned_map[705] == "scheduled"
    # Steady states remain slowed, and quarantined 5-day cooldown remains untouched!
    assert 706 not in spawned_map
    assert 707 not in spawned_map
    assert 708 not in spawned_map

    # Same guarantee under unschedulable_probe_mode="skip": urgent anomalies still escalate!
    await db.update_settings({"auto_schedule": {"unschedulable_probe_mode": "skip"}})
    spawned.clear()
    await scheduler._tick()
    spawned_skip = dict(spawned)
    assert {701, 702, 703, 704, 705}.issubset(spawned_skip.keys())
    assert 706 not in spawned_skip
    assert 707 not in spawned_skip
    assert 708 not in spawned_skip

    # 3. State machine + compute_next_check_at + reschedule_all under slow(480m)
    await db.update_settings({"auto_schedule": {"unschedulable_probe_mode": "slow"}})
    settings = await db.get_all_settings()
    t0 = datetime(2026, 12, 13, 12, 0, 0, tzinfo=timezone.utc)

    # compute_next_check_at MUST NOT stretch when consecutive_503 > 0 or health_state == "degraded"
    nxt_urgent_429 = compute_next_check_at(
        t0,
        account=fake.accounts[701],
        strategy=settings["strategies"][0],
        settings=settings,
        retry_min=20,
        state={"health_state": "error", "consecutive_503": 2, "consecutive_degraded": 0},
        health_state="error",
    )
    assert 20 * 60 * 0.85 - 1 <= (nxt_urgent_429 - t0).total_seconds() <= 20 * 60 * 1.85 + 1

    # End-to-end: paused account hits 503 #1 -> then 429 (preserves consecutive_503=1) -> MUST schedule short retry, NOT 480m!
    await db.update_account_state(701, health_state="normal", consecutive_503=0, consecutive_degraded=0)
    await sm.process_probe_run(
        account=fake.accounts[701],
        results=[_mk_result("q_ciallo", "upstream_503", http_status=503)],
        now=t0,
    )
    st_503_1 = await db.get_account_state(701)
    assert st_503_1 is not None and st_503_1["consecutive_503"] == 1
    d1 = (parse_iso(st_503_1["next_check_at"]) - t0).total_seconds()
    assert 10 * 60 * 0.8 - 1 <= d1 <= 10 * 60 * 1.8 + 1

    t1 = t0 + timedelta(minutes=12)
    await sm.process_probe_run(
        account=fake.accounts[701],
        results=[_mk_result("q_ciallo", "rate_limited", http_status=429)],
        now=t1,
    )
    st_rl_mid = await db.get_account_state(701)
    assert st_rl_mid is not None and st_rl_mid["consecutive_503"] == 1
    d_rl = (parse_iso(st_rl_mid["next_check_at"]) - t1).total_seconds()
    assert 20 * 60 * 0.85 - 1 <= d_rl <= 20 * 60 * 1.85 + 1  # NOT 408..720m!

    # reschedule_all() MUST preserve urgent timers on 701 (error w/ c503=1), 702 (degraded), and 708 (quarantined)!
    nxt_701_before = (await db.get_account_state(701))["next_check_at"]
    nxt_702_before = (await db.get_account_state(702))["next_check_at"]
    nxt_708_before = (await db.get_account_state(708))["next_check_at"]
    await scheduler.reschedule_all()
    assert (await db.get_account_state(701))["next_check_at"] == nxt_701_before
    assert (await db.get_account_state(702))["next_check_at"] == nxt_702_before
    assert (await db.get_account_state(708))["next_check_at"] == nxt_708_before

    await db.close()


# ======================================================================
# Hardening 3: Live Proxy Health Pre-Check (Sub2APIClient + StateMachine)
# ======================================================================
@pytest.mark.asyncio
async def test_sub2api_client_test_proxy_parsing_cache_and_never_raises() -> None:
    calls: list[int] = []

    def handler(request: httpx.Request) -> httpx.Response:
        assert request.method == "POST"
        if request.url.path == "/api/v1/admin/proxies/27/test":
            calls.append(27)
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": {
                        "success": False,
                        "message": "auth_circuit_breaker_open",
                        "latency_ms": 0,
                    },
                },
            )
        if request.url.path == "/api/v1/admin/proxies/28/test":
            calls.append(28)
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": {
                        "success": True,
                        "message": "Proxy connection successful",
                        "latency_ms": 145,
                    },
                },
            )
        if request.url.path == "/api/v1/admin/proxies/500/test":
            calls.append(500)
            return httpx.Response(502, json={"message": "Bad Gateway"})
        if request.url.path == "/api/v1/admin/proxies/504/test":
            calls.append(504)
            raise httpx.ReadTimeout("timed out waiting for proxy")
        return httpx.Response(404, json={"message": "proxy not found"})

    client = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client._http = httpx.AsyncClient(
        base_url="http://mock-sub2api:8080",
        transport=httpx.MockTransport(handler),
    )

    try:
        # 1. Healthy proxy parsed & cached within 60s TTL
        ok28, msg28 = await client.test_proxy(28)
        assert ok28 is True
        assert msg28 == "Proxy connection successful"
        ok28_cached, msg28_cached = await client.test_proxy(28)
        assert (ok28_cached, msg28_cached) == (True, "Proxy connection successful")
        assert calls.count(28) == 1  # Served from 60s cache!

        # Bypass cache explicitly
        ok28_fresh, _ = await client.test_proxy(28, use_cache=False)
        assert ok28_fresh is True
        assert calls.count(28) == 2

        # 2. Unhealthy proxy parsed & cached
        ok27, msg27 = await client.test_proxy(27)
        assert ok27 is False
        assert "auth_circuit_breaker_open" in msg27
        ok27_cached, _ = await client.test_proxy(27)
        assert ok27_cached is False
        assert calls.count(27) == 1

        # Clear cache forces re-query
        client.clear_proxy_test_cache(27)
        await client.test_proxy(27)
        assert calls.count(27) == 2

        # 3. HTTP 502 & network timeout NEVER raise, return (False, err_str)
        ok500, msg500 = await client.test_proxy(500)
        assert ok500 is False
        assert "Bad Gateway" in msg500

        ok504, msg504 = await client.test_proxy(504)
        assert ok504 is False
        assert "timed out" in msg504.lower() or "network error" in msg504.lower()

        # 4. Invalid IDs never raise
        assert (await client.test_proxy(0))[0] is False
        assert (await client.test_proxy(-5))[0] is False
    finally:
        await client.close()


@pytest.mark.asyncio
async def test_release_quarantine_live_proxy_health_precheck_original_fallback_recovery_skip_and_all_unhealthy(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "hardening_proxy_release.db")
    await db.init()
    fake = FakeSub2APIClient()
    fake.proxies.extend(
        [
            {"id": 27, "name": "优-复出27-测试", "protocol": "http", "host": "198.51.100.27", "port": 1080, "status": "active"},
            {"id": 28, "name": "优-复出28-好", "protocol": "http", "host": "10.0.0.28", "port": 8080, "status": "active"},
        ]
    )
    await db.update_settings(
        {
            "isolation_proxy": {
                "enabled": True,
                "apply_on_minor_degraded": True,
                "apply_on_quarantine": True,
                "isolation_proxy_ids": [9, 12, 13],
                "restore_original_on_release": True,
                "recovery_proxy_ids": [27, 28],
                "recovery_max_accounts_per_proxy": 3,
            }
        }
    )

    sm = AccountStateMachine(db, fake, Notifier())
    t0 = datetime(2026, 12, 13, 10, 0, tzinfo=timezone.utc)

    # Case A: original_proxy_id=15 fails live test -> logs original_proxy_unhealthy AND falls through to healthy recovery proxy!
    # AND recovery proxy 27 (first / least loaded) ALSO fails live test (auth_circuit_breaker_open) -> skips 27 -> picks 28!
    fake.proxy_test_results[15] = (False, "connection refused")
    fake.proxy_test_results[27] = (False, "auth_circuit_breaker_open")
    fake.proxy_test_results[28] = (True, "ok")

    fake.accounts[1]["proxy_id"] = 12
    fake.accounts[1]["schedulable"] = False
    fake.accounts[1]["group_ids"] = [100]
    await db.update_account_state(
        1,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=15,
        isolation_proxy_applied=1,
        degraded_group_id=100,
        cached_account=fake.accounts[1],
    )

    st_rel_a = await sm.manual_release(1, now=t0)
    assert st_rel_a["health_state"] == "normal"
    assert fake.accounts[1]["proxy_id"] == 28  # Skipped dead 15 AND dead 27, moved to healthy 28!
    assert fake.accounts[1]["group_ids"] == [2, 3]
    assert fake.accounts[1]["schedulable"] is True
    assert fake.proxy_test_calls == [15, 27, 28]

    logs_a = await db.get_logs(category="proxy_isolation", account_id=1, limit=10)
    assert any(
        item["level"] == "WARNING"
        and (
            "original_proxy_unhealthy" in item["message"]
            or (item.get("details") or {}).get("event") == "original_proxy_unhealthy"
        )
        for item in logs_a["items"]
    )
    rec_info = next(item for item in logs_a["items"] if item["level"] == "INFO")
    assert "#28" in rec_info["message"]
    assert rec_info["details"]["skipped_unhealthy_proxies"] == [
        {"proxy_id": 27, "message": "auth_circuit_breaker_open"}
    ]

    # Case B: No original_proxy_id, recovery_proxy_ids=[27, 28], 27 unhealthy & 28 healthy -> skips 27 -> moves to 28!
    fake.proxy_test_calls.clear()
    fake.accounts[1]["proxy_id"] = 12
    fake.accounts[1]["schedulable"] = False
    await db.update_account_state(
        1,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=None,
        isolation_proxy_applied=0,
        cached_account=fake.accounts[1],
    )
    st_rel_b = await sm.manual_release(1, now=t0 + timedelta(minutes=5))
    assert st_rel_b["health_state"] == "normal"
    assert fake.accounts[1]["proxy_id"] == 28
    assert fake.proxy_test_calls == [27, 28]

    # Case C: ALL recovery proxies (27 & 28) fail live health test -> logs recovery_proxy_all_unhealthy,
    # leaves account proxy UNCHANGED (12, NOT moved onto dead 27/28), and STILL completes release cleanly!
    fake.proxy_test_calls.clear()
    fake.proxy_test_results[27] = (False, "auth_circuit_breaker_open")
    fake.proxy_test_results[28] = (False, "dial tcp timeout")
    fake.accounts[1]["proxy_id"] = 12
    fake.accounts[1]["schedulable"] = False
    fake.accounts[1]["group_ids"] = [100]
    await db.update_account_state(
        1,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=None,
        isolation_proxy_applied=1,
        degraded_group_id=100,
        cached_account=fake.accounts[1],
    )
    st_rel_c = await sm.manual_release(1, now=t0 + timedelta(minutes=10))
    assert st_rel_c["health_state"] == "normal"
    assert st_rel_c["quarantine_until"] is None
    assert fake.accounts[1]["group_ids"] == [2, 3]
    assert fake.accounts[1]["schedulable"] is True
    assert fake.accounts[1]["proxy_id"] == 12  # Unchanged — NOT blindly moved to dead 27 or 28!
    assert fake.proxy_test_calls == [27, 28]

    logs_c = await db.get_logs(level="WARNING", category="proxy_isolation", account_id=1, limit=5)
    assert any(
        "recovery_proxy_all_unhealthy" in item["message"]
        and (item.get("details") or {}).get("event") == "recovery_proxy_all_unhealthy"
        for item in logs_c["items"]
    )

    # Case D: Load-sorted recovery [27(load=2), 28(load=0, dead), 30(load=1, healthy)] -> tests 28 first (dead), then picks 30!
    fake.proxies.append(
        {"id": 30, "name": "优-复出30-好", "protocol": "http", "host": "10.0.0.30", "port": 8080, "status": "active"}
    )
    base_acc = copy.deepcopy(fake.accounts[1])
    fake.accounts[801] = {**copy.deepcopy(base_acc), "id": 801, "name": "load-27-a", "proxy_id": 27}
    fake.accounts[802] = {**copy.deepcopy(base_acc), "id": 802, "name": "load-27-b", "proxy_id": 27}
    fake.accounts[803] = {**copy.deepcopy(base_acc), "id": 803, "name": "load-30-a", "proxy_id": 30}
    await db.update_settings({"isolation_proxy": {"recovery_proxy_ids": [27, 28, 30]}})

    fake.proxy_test_calls.clear()
    fake.proxy_test_results[27] = (True, "ok")
    fake.proxy_test_results[28] = (False, "dead 28")
    fake.proxy_test_results[30] = (True, "ok")
    fake.accounts[1]["proxy_id"] = 12
    fake.accounts[1]["schedulable"] = False
    await db.update_account_state(
        1,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=None,
        isolation_proxy_applied=1,
        cached_account=fake.accounts[1],
    )
    st_rel_d = await sm.manual_release(1, now=t0 + timedelta(minutes=15))
    assert st_rel_d["health_state"] == "normal"
    assert fake.accounts[1]["proxy_id"] == 30
    assert fake.proxy_test_calls == [28, 30]  # Tested least-loaded 28 (dead), then next-least 30 (healthy), skipped 27!

    await db.close()


@pytest.mark.asyncio
async def test_quarantine_entry_live_proxy_health_precheck_skips_unhealthy_and_never_aborts_quarantine(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "hardening_proxy_enter.db")
    await db.init()
    fake = FakeSub2APIClient()
    await db.update_settings(
        {
            "isolation_proxy": {
                "enabled": True,
                "apply_on_quarantine": True,
                "isolation_proxy_ids": [9, 12, 13],
                "restore_original_on_release": True,
            }
        }
    )

    sm = AccountStateMachine(db, fake, Notifier())
    t0 = datetime(2026, 12, 13, 14, 0, tzinfo=timezone.utc)

    # Case A: First least-loaded isolation proxy 9 is unhealthy, second candidate 12 is healthy -> moves to 12!
    fake.accounts[1]["proxy_id"] = 15
    fake.proxy_test_results[9] = (False, "proxy dead")
    fake.proxy_test_results[12] = (True, "ok")
    fake.proxy_test_results[13] = (True, "ok")

    st_q1 = await sm.manual_quarantine(1, reason="降智测试", now=t0)
    assert st_q1["health_state"] == "quarantined"
    assert st_q1["isolation_proxy_applied"] == 1
    assert st_q1["original_proxy_id"] == 15
    assert fake.accounts[1]["proxy_id"] == 12
    assert fake.proxy_test_calls == [9, 12]

    # Case B: ALL isolation proxies [9, 12, 13] fail live test -> logs warning, skips proxy switch, NEVER aborts quarantine!
    fake.proxy_test_calls.clear()
    fake.proxy_test_results[9] = (False, "dead 9")
    fake.proxy_test_results[12] = (False, "dead 12")
    fake.proxy_test_results[13] = (False, "dead 13")
    fake.accounts[2]["proxy_id"] = 15
    fake.accounts[2]["schedulable"] = True

    st_q2 = await sm.manual_quarantine(2, reason="全隔离代理失效仍须隔离", now=t0 + timedelta(minutes=5))
    assert st_q2["health_state"] == "quarantined"
    assert st_q2["degraded_group_id"] is not None
    assert st_q2["quarantine_until"] is not None
    assert fake.accounts[2]["schedulable"] is False
    assert fake.accounts[2]["group_ids"] == [st_q2["degraded_group_id"]]
    assert fake.accounts[2]["proxy_id"] == 15  # Unchanged — NOT moved onto dead isolation proxy!
    assert st_q2["isolation_proxy_applied"] == 0
    # Account 1 now occupies proxy 12 (load=1), while 9 and 13 have load=0 -> tested in least-loaded order [9, 13, 12]!
    assert fake.proxy_test_calls == [9, 13, 12]

    warn_logs = await db.get_logs(level="WARNING", category="proxy_isolation", account_id=2, limit=5)
    assert any(
        "isolation_proxy_all_unhealthy" in item["message"]
        and (item.get("details") or {}).get("event") == "isolation_proxy_all_unhealthy"
        for item in warn_logs["items"]
    )

    await db.close()
