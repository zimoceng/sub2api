from __future__ import annotations

import copy
import logging
from datetime import datetime, timedelta, timezone
from pathlib import Path

import pytest

from app.database import DEFAULT_SETTINGS, Database
from app.models import ProbeQuestionResult
from app.notifier import Notifier
from app.prober import AccountProber
from app.scheduler import (
    INTER_QUESTION_DELAY_RANGE,
    SAME_PROXY_MAX_GAP_MIN,
    SAME_PROXY_MIN_GAP_MIN,
    ProbeScheduler,
)
from app.state_machine import (
    AccountStateMachine,
    compute_jittered_cooldown,
    compute_jittered_minutes,
    compute_slow_next_check,
)
from app.utils import parse_iso, to_iso
from tests.conftest import FakeSub2APIClient


def _mk_result(
    qid: str,
    status: str,
    *,
    http_status: int | None = 200,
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
        latency_ms=250,
        raw_answer="Ciallo～(∠・ω< )⌒★" if status == "normal" else "Ciallo!",
        extracted_answer="21" if (qid == "q_candy" and status == "normal") else "",
        reason=reason or ("正常" if status == "normal" else "异常"),
    )


# ======================================================================
# 1. Human-Like Inter-Question Delay (prober.py & scheduler.py)
# ======================================================================
@pytest.mark.asyncio
async def test_inter_question_delay_scheduled_vs_manual_and_429_break(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    db = Database(tmp_path / "inter_q.db")
    await db.init()
    fake = FakeSub2APIClient()
    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    sleep_calls: list[float] = []

    async def fake_sleep(seconds: float) -> None:
        sleep_calls.append(float(seconds))

    monkeypatch.setattr("app.prober.asyncio.sleep", fake_sleep)

    # Mock codex SSE transport to return valid normal answers for both questions
    prompts_sent: list[str] = []

    async def mock_post_ok(headers, body, timeout, proxy_url):
        text = body["input"][0]["content"][0]["text"]
        prompts_sent.append(text)
        if text == "ciallo":
            return 200, "Ciallo～(∠・ω< )⌒★", None
        return 200, "最终答案是 21。", None

    prober._post_codex_sse = mock_post_ok  # type: ignore[method-assign]

    # Case 1: Scheduled probe with 2 questions -> sleeps ONCE between Q1 and Q2 within [4.0, 15.0]s
    sleep_calls.clear()
    prompts_sent.clear()
    summary_sched = await scheduler._execute_probe_locked(1, trigger_type="scheduled")
    assert summary_sched.overall_status == "normal"
    assert len(prompts_sent) == 2
    assert len(sleep_calls) == 1
    assert INTER_QUESTION_DELAY_RANGE[0] <= sleep_calls[0] <= INTER_QUESTION_DELAY_RANGE[1]

    # Case 2: Retest probe with 2 questions -> also sleeps ONCE within [4.0, 15.0]s
    sleep_calls.clear()
    prompts_sent.clear()
    summary_retest = await scheduler._execute_probe_locked(1, trigger_type="retest")
    assert summary_retest.overall_status == "normal"
    assert len(prompts_sent) == 2
    assert len(sleep_calls) == 1
    assert INTER_QUESTION_DELAY_RANGE[0] <= sleep_calls[0] <= INTER_QUESTION_DELAY_RANGE[1]

    # Case 3: Manual probe (立即检测) with 2 questions -> ZERO sleep (instant!)
    sleep_calls.clear()
    prompts_sent.clear()
    summary_manual = await scheduler.probe_single_account(1, trigger_type="manual")
    assert summary_manual.overall_status == "normal"
    assert len(prompts_sent) == 2
    assert sleep_calls == []

    # Case 4: Q1 returns HTTP 429 (rate_limited) -> breaks immediately, NEVER sleeps & NEVER sends Q2!
    async def mock_post_429(headers, body, timeout, proxy_url):
        prompts_sent.append(body["input"][0]["content"][0]["text"])
        return 429, "", "Too Many Requests"

    prober._post_codex_sse = mock_post_429  # type: ignore[method-assign]
    sleep_calls.clear()
    prompts_sent.clear()
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    q_candy = copy.deepcopy(DEFAULT_SETTINGS["questions"][1])
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])
    res_429 = await prober.probe_account(
        1,
        [q_ciallo, q_candy],
        req_cfg,
        inter_question_delay_range=(4.0, 15.0),
    )
    assert len(res_429) == 1
    assert res_429[0].status == "rate_limited"
    assert len(prompts_sent) == 1
    assert sleep_calls == []

    # Case 5: Single-question probe with delay range -> ZERO sleep!
    prober._post_codex_sse = mock_post_ok  # type: ignore[method-assign]
    sleep_calls.clear()
    res_single = await prober.probe_account(
        1,
        [q_ciallo],
        req_cfg,
        inter_question_delay_range=(4.0, 15.0),
    )
    assert len(res_single) == 1
    assert sleep_calls == []

    await db.close()


# ======================================================================
# 2. Wide Slow-Mode Jitter (0.85x ~ 1.50x) & _tick() Lower-Bound Sync
# ======================================================================
@pytest.mark.asyncio
async def test_wide_slow_mode_jitter_bounds_and_tick_fires_at_086x(tmp_path: Path) -> None:
    base_now = datetime(2026, 12, 11, 10, 0, 0, tzinfo=timezone.utc)
    deltas_min = [(compute_slow_next_check(base_now, 480) - base_now).total_seconds() / 60.0 for _ in range(300)]

    assert min(deltas_min) >= 480 * 0.85 - 1e-6  # >= 408m
    assert max(deltas_min) <= 480 * 1.50 + 1e-6  # <= 720m
    # Must actually produce organic values both below 1.0x (480m) and well above 1.1x (528m)
    assert any(d < 480.0 for d in deltas_min)
    assert any(d > 528.0 for d in deltas_min)

    # Verify _tick() guard is synced to int(unsched_iv * 0.85) * 60 (408m for 480m):
    # - 0.86x elapsed (413m ago) MUST be allowed to fire!
    # - 0.83x elapsed (398m ago) MUST still be skipped!
    db = Database(tmp_path / "slow_sync.db")
    await db.init()
    fake = FakeSub2APIClient()
    now_live = datetime.now(timezone.utc)
    past_due = to_iso(now_live - timedelta(minutes=2))

    base_acc = copy.deepcopy(fake.accounts[1])
    base_acc["extra"] = {}
    base_acc["proxy_id"] = None
    fake.accounts = {
        401: {**copy.deepcopy(base_acc), "id": 401, "name": "paused-086x", "schedulable": False},
        402: {**copy.deepcopy(base_acc), "id": 402, "name": "paused-083x", "schedulable": False},
    }
    await db.update_account_state(
        401,
        health_state="normal",
        mode="auto",
        last_checked_at=to_iso(now_live - timedelta(minutes=int(480 * 0.86) + 1)),  # ~413m ago >= 408m
        next_check_at=past_due,
        cached_account=fake.accounts[401],
    )
    await db.update_account_state(
        402,
        health_state="normal",
        mode="auto",
        last_checked_at=to_iso(now_live - timedelta(minutes=int(480 * 0.83))),  # ~398m ago < 408m
        next_check_at=past_due,
        cached_account=fake.accounts[402],
    )

    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    spawned: list[tuple[int, str]] = []

    def capture_spawn(account_id: int, *, trigger_type: str, account_hint=None) -> None:
        spawned.append((account_id, trigger_type))

    scheduler._spawn_probe = capture_spawn  # type: ignore[method-assign]

    await scheduler._tick()
    assert dict(spawned) == {401: "scheduled"}  # 401 fired at 0.86x; 402 skipped at 0.83x!

    await db.close()


# ======================================================================
# 3. Dynamic Jitter Helpers & State Transitions (Retry, Retest, Cooldown)
# ======================================================================
@pytest.mark.asyncio
async def test_jitter_helpers_and_all_state_machine_intervals_stay_in_safe_bounds(tmp_path: Path) -> None:
    t0 = datetime(2026, 12, 11, 8, 0, 0, tzinfo=timezone.utc)

    # 1. Direct helper checks across many samples
    cases = [
        (10, 0.8, 1.8, 8.0, 18.0),        # 503 retry
        (60, 0.85, 1.55, 51.0, 93.0),     # minor_retest wait
        (60, 0.9, 1.85, 54.0, 111.0),     # minor stay_recheck
        (30, 0.85, 1.85, 25.5, 55.5),     # error / rate-limit retry
    ]
    for base_min, lo_r, hi_r, exp_lo, exp_hi in cases:
        samples = [
            (compute_jittered_minutes(t0, base_min, low_ratio=lo_r, high_ratio=hi_r) - t0).total_seconds() / 60.0
            for _ in range(150)
        ]
        assert min(samples) >= exp_lo - 1e-6
        assert max(samples) <= exp_hi + 1e-6
        assert len({round(s, 3) for s in samples}) > 10  # genuinely randomized

    # Floor enforcement
    floored = [
        (compute_jittered_minutes(t0, 1, low_ratio=0.5, high_ratio=1.5, floor_min=1) - t0).total_seconds() / 60.0
        for _ in range(50)
    ]
    assert min(floored) >= 1.0 - 1e-6
    assert max(floored) <= 1.5 + 1e-6

    # Cooldown helper: 5 days -> ALWAYS >= 5d + 30m and <= 5d + 6h
    cd_5d = [(compute_jittered_cooldown(t0, 5.0) - t0).total_seconds() for _ in range(150)]
    assert min(cd_5d) >= 5 * 86400 + 30 * 60 - 1e-6
    assert max(cd_5d) <= 5 * 86400 + 6 * 3600 + 1e-6
    assert len({round(s, 2) for s in cd_5d}) > 10

    # Small unit-test cooldown (< 1 day): 0.001d = 86.4s -> proportional +0% ~ +5%
    cd_tiny = [(compute_jittered_cooldown(t0, 0.001) - t0).total_seconds() for _ in range(100)]
    assert min(cd_tiny) >= 86.4 - 1e-6
    assert max(cd_tiny) <= 86.4 * 1.05 + 1e-6

    # Zero cooldown stays at now
    assert compute_jittered_cooldown(t0, 0.0) == t0

    # 2. End-to-end state machine transitions verify each interval uses jittered bounds
    db = Database(tmp_path / "jitter_sm.db")
    await db.init()
    await db.update_settings({"auto_schedule": {"min_interval_min": 90, "max_interval_min": 180}})
    fake = FakeSub2APIClient()
    sm = AccountStateMachine(db, fake, Notifier())

    # (a) Branch C: error_retry (base=30m -> 25.5 ~ 55.5m)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "error", http_status=500, reason="HTTP 500")],
        now=t0,
    )
    st_err = await db.get_account_state(1)
    assert st_err is not None
    err_delta = (parse_iso(st_err["next_check_at"]) - t0).total_seconds() / 60.0
    assert 25.5 - 0.05 <= err_delta <= 55.5 + 0.05

    # (b) Branch C: 503 retry (base=10m -> 8 ~ 18m)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "upstream_503", http_status=503)],
        now=t0,
    )
    st_503 = await db.get_account_state(1)
    assert st_503 is not None
    s503_delta = (parse_iso(st_503["next_check_at"]) - t0).total_seconds() / 60.0
    assert 8.0 - 0.05 <= s503_delta <= 18.0 + 0.05

    # (c) minor_degraded retest wait (base=60m -> 51 ~ 93m)
    st_minor = await sm.manual_minor_degrade(1, reason="jitter test", now=t0)
    minor_delta = (parse_iso(st_minor["minor_retest_at"]) - t0).total_seconds() / 60.0
    assert 51.0 - 0.05 <= minor_delta <= 93.0 + 0.05
    assert st_minor["next_check_at"] == st_minor["minor_retest_at"]

    # (d) minor_degraded stay_recheck (base=60m -> 54 ~ 111m)
    t_retest = t0 + timedelta(minutes=95)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "normal")],
        trigger_type="minor_retest",
        now=t_retest,
    )
    st_stay = await db.get_account_state(1)
    assert st_stay is not None and st_stay["minor_retest_status"] == "passed_stay"
    stay_delta = (parse_iso(st_stay["next_check_at"]) - t_retest).total_seconds() / 60.0
    assert 54.0 - 0.05 <= stay_delta <= 111.0 + 0.05

    # (e) quarantine_until (>= 5.0d, strictly in [5d + 30m, 5d + 6h])
    t_q = t_retest + timedelta(hours=2)
    st_q = await sm.manual_quarantine(1, reason="jitter quarantine", cooldown_days=5.0, now=t_q)
    q_until = parse_iso(st_q["quarantine_until"])
    assert q_until is not None
    assert t_q + timedelta(days=5, minutes=30) <= q_until <= t_q + timedelta(days=5, hours=6)

    await db.close()


# ======================================================================
# 4. Same-Proxy Anti-Clustering Guard (scheduler.py)
# ======================================================================
@pytest.mark.asyncio
async def test_same_proxy_anti_clustering_staggers_shared_proxy_but_allows_distinct_null_and_manual(
    tmp_path: Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    db = Database(tmp_path / "same_proxy.db")
    await db.init()
    fake = FakeSub2APIClient()

    now_live = datetime.now(timezone.utc)
    past_due = to_iso(now_live - timedelta(minutes=5))
    old_check = to_iso(now_live - timedelta(hours=3))

    base_acc = copy.deepcopy(fake.accounts[1])
    base_acc["extra"] = {}
    base_acc["schedulable"] = True

    # Setup 1: Two due accounts sharing proxy_id=15 (#501, #502) + one on proxy_id=16 (#503) + two with proxy_id=None (#504, #505)
    fake.accounts = {
        501: {**copy.deepcopy(base_acc), "id": 501, "name": "p15-acc-1", "proxy_id": 15},
        502: {**copy.deepcopy(base_acc), "id": 502, "name": "p15-acc-2", "proxy_id": 15},
        503: {**copy.deepcopy(base_acc), "id": 503, "name": "p16-acc-1", "proxy_id": 16},
        504: {**copy.deepcopy(base_acc), "id": 504, "name": "direct-acc-1", "proxy_id": None},
        505: {**copy.deepcopy(base_acc), "id": 505, "name": "direct-acc-2", "proxy_id": None},
    }
    for aid, acc in fake.accounts.items():
        await db.update_account_state(
            aid,
            health_state="normal",
            mode="auto",
            last_checked_at=old_check,
            next_check_at=past_due,
            cached_account=acc,
        )

    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    spawned: list[tuple[int, str]] = []

    def capture_spawn(account_id: int, *, trigger_type: str, account_hint=None) -> None:
        spawned.append((account_id, trigger_type))

    scheduler._spawn_probe = capture_spawn  # type: ignore[method-assign]

    with caplog.at_level(logging.DEBUG, logger="app.scheduler"):
        before_tick = datetime.now(timezone.utc)
        await scheduler._tick()
        after_tick = datetime.now(timezone.utc)

    spawned_ids = [aid for aid, _ in spawned]
    # Only ONE of {501, 502} (sharing proxy_id=15) may dispatch!
    assert 501 in spawned_ids
    assert 502 not in spawned_ids
    # Different proxy_id=16 (#503) AND proxy_id=None (#504, #505) ALL dispatch cleanly!
    assert 503 in spawned_ids
    assert 504 in spawned_ids
    assert 505 in spawned_ids
    assert any("同代理防扎堆错峰" in rec.message for rec in caplog.records)

    # Deferred #502 next_check_at must be pushed forward by 15 ~ 30 minutes!
    st_502 = await db.get_account_state(502)
    assert st_502 is not None
    nxt_502 = parse_iso(st_502["next_check_at"])
    assert nxt_502 is not None
    assert before_tick + timedelta(minutes=SAME_PROXY_MIN_GAP_MIN) - timedelta(seconds=2) <= nxt_502
    assert nxt_502 <= after_tick + timedelta(minutes=SAME_PROXY_MAX_GAP_MIN) + timedelta(seconds=2)

    # Setup 2: Fresh scheduler instance (empty _proxy_last_dispatched_at, e.g. after restart)
    # still honors persisted last_checked_at of peer #501 (5 minutes ago) on proxy_id=15!
    scheduler2 = ProbeScheduler(db, fake, prober, sm)
    spawned2: list[tuple[int, str]] = []
    scheduler2._spawn_probe = lambda account_id, *, trigger_type, account_hint=None: spawned2.append(  # type: ignore[method-assign]
        (account_id, trigger_type)
    )
    peer_checked_5m_ago = datetime.now(timezone.utc) - timedelta(minutes=5)
    await db.update_account_state(
        501,
        last_checked_at=to_iso(peer_checked_5m_ago),
        next_check_at=to_iso(now_live + timedelta(hours=2)),  # not due
    )
    await db.update_account_state(
        502,
        last_checked_at=old_check,
        next_check_at=past_due,  # due now, but peer #501 ran 5m ago!
    )
    # Make 503/504/505 not due so only 502 is evaluated
    for aid in (503, 504, 505):
        await db.update_account_state(aid, next_check_at=to_iso(now_live + timedelta(hours=2)))

    await scheduler2._tick()
    assert spawned2 == []  # 502 deferred due to peer 501's persisted last_checked_at!
    st_502_after = await db.get_account_state(502)
    assert st_502_after is not None
    nxt_502_after = parse_iso(st_502_after["next_check_at"])
    assert nxt_502_after is not None
    assert peer_checked_5m_ago + timedelta(minutes=SAME_PROXY_MIN_GAP_MIN) - timedelta(seconds=2) <= nxt_502_after
    assert nxt_502_after <= peer_checked_5m_ago + timedelta(minutes=SAME_PROXY_MAX_GAP_MIN) + timedelta(seconds=2)

    # Setup 3: Currently-running peer (#501 in _probing_accounts) also defers #502 even if peer last_checked_at is old!
    scheduler3 = ProbeScheduler(db, fake, prober, sm)
    spawned3: list[tuple[int, str]] = []
    scheduler3._spawn_probe = lambda account_id, *, trigger_type, account_hint=None: spawned3.append(  # type: ignore[method-assign]
        (account_id, trigger_type)
    )
    await db.update_account_state(501, last_checked_at=old_check, next_check_at=to_iso(now_live + timedelta(hours=2)))
    await db.update_account_state(502, last_checked_at=old_check, next_check_at=past_due)
    scheduler3._probing_accounts.add(501)
    await scheduler3._tick()
    assert spawned3 == []

    # Setup 4: Manual probe (立即检测) on #502 is NEVER blocked even while #501 just ran on proxy_id=15!
    async def mock_probe_account(account_id, questions, request_config, **kwargs):
        return [_mk_result(q["id"], "normal") for q in questions]

    prober.probe_account = mock_probe_account  # type: ignore[method-assign]
    manual_res = await scheduler.probe_single_account(502, trigger_type="manual")
    assert manual_res.overall_status == "normal"

    # Setup 5: Single account alone on proxy_id=16 (#503) is NOT self-blocked by its own dispatch timestamp!
    scheduler4 = ProbeScheduler(db, fake, prober, sm)
    spawned4: list[tuple[int, str]] = []
    scheduler4._spawn_probe = lambda account_id, *, trigger_type, account_hint=None: spawned4.append(  # type: ignore[method-assign]
        (account_id, trigger_type)
    )
    for aid in (501, 502, 504, 505):
        await db.update_account_state(aid, next_check_at=to_iso(now_live + timedelta(hours=2)))
    await db.update_account_state(503, last_checked_at=old_check, next_check_at=past_due)
    await scheduler4._tick()
    assert spawned4 == [(503, "scheduled")]
    # Simulate 503's own rapid 503-retry firing on a subsequent tick without any OTHER peer on proxy 16
    spawned4.clear()
    await scheduler4._tick()
    assert spawned4 == [(503, "scheduled")]

    await db.close()
