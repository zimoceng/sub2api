from __future__ import annotations

from datetime import datetime, timedelta, timezone
from pathlib import Path

import pytest

from app.database import Database
from app.models import ProbeQuestionResult
from app.notifier import Notifier
from app.prober import AccountProber
from app.scheduler import ProbeScheduler
from app.state_machine import (
    AccountStateMachine,
    determine_run_overall_status,
    is_account_due,
    select_minor_retest_questions,
)
from app.utils import parse_iso
from tests.conftest import FakeSub2APIClient


def _mk_result(
    qid: str,
    name: str,
    status: str,
    *,
    role: str = "judge",
    http_status: int | None = 200,
    reason: str = "",
) -> ProbeQuestionResult:
    return ProbeQuestionResult(
        question_id=qid,
        question_name=name,
        question_role=role,
        prompt="test",
        model_used="gpt-5.4",
        proxy_used="direct",
        status=status,
        http_status=http_status,
        latency_ms=320,
        raw_answer="ok" if status == "normal" else "Ciallo!",
        extracted_answer="21" if status == "normal" else "20",
        reason=reason or ("正常" if status == "normal" else "判定降智"),
    )


@pytest.mark.asyncio
async def test_full_quarantine_cooldown_retest_and_recovery_lifecycle(tmp_path: Path) -> None:
    db = Database(tmp_path / "checker.db")
    await db.init()
    fake = FakeSub2APIClient()
    sm = AccountStateMachine(db, fake, Notifier())

    t0 = datetime(2026, 12, 1, 10, 0, 0, tzinfo=timezone.utc)
    acc = await fake.get_account(1)

    # 1. Initial normal probe -> normal state, scheduled in 20-30 min, remains schedulable
    run1 = await sm.process_probe_run(
        account=acc,
        results=[
            _mk_result("q_ciallo", "Ciallo 暗号", "normal"),
            _mk_result("q_candy", "糖果推理", "normal"),
        ],
        now=t0,
    )
    assert run1.overall_status == "normal"
    assert run1.health_state == "normal"
    st1 = await db.get_account_state(1)
    assert st1 is not None
    assert st1["health_state"] == "normal"
    assert st1["consecutive_degraded"] == 0
    nxt1 = parse_iso(st1["next_check_at"])
    assert nxt1 is not None
    assert 20 * 60 <= (nxt1 - t0).total_seconds() <= 30 * 60
    assert fake.accounts[1]["schedulable"] is True

    # 2. Observe-only question fails while judge questions pass -> stays normal (NO false quarantine)
    t1 = t0 + timedelta(minutes=25)
    run_obs = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[
            _mk_result("q_ciallo", "Ciallo 暗号", "normal", role="judge"),
            _mk_result("q_candy", "糖果推理", "normal", role="judge"),
            _mk_result("q_obs", "实验观察题", "observe_degraded", role="observe"),
        ],
        now=t1,
    )
    assert run_obs.overall_status == "normal"
    assert run_obs.health_state == "normal"
    assert fake.accounts[1]["schedulable"] is True

    # 3. Degraded probe -> auto stop schedulable, auto create & move to 降智隔离 group,
    #    preserve original groups & notes, annotate notes, lock for 5 days
    t2 = t1 + timedelta(minutes=25)
    run2 = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[
            _mk_result("q_ciallo", "Ciallo 暗号", "degraded", reason="仅回复 Ciallo!"),
            _mk_result("q_candy", "糖果推理", "normal"),
        ],
        now=t2,
    )
    assert run2.overall_status == "degraded"
    assert run2.health_state == "quarantined"

    # Verify Sub2API mutations
    assert fake.accounts[1]["schedulable"] is False
    assert len(fake.created_groups) == 1
    deg_gid = fake.created_groups[0]["id"]
    assert fake.created_groups[0]["name"] == "降智隔离"
    assert fake.created_groups[0]["platform"] == "openai"
    assert fake.accounts[1]["group_ids"] == [deg_gid]
    assert "原有业务备注" in fake.accounts[1]["notes"]
    assert "[降智隔离]" in fake.accounts[1]["notes"]
    # Verify non-modified account attributes preserved
    assert fake.accounts[1]["concurrency"] == 2
    assert fake.accounts[1]["priority"] == 50
    assert fake.accounts[1]["proxy_id"] == 10

    st2 = await db.get_account_state(1)
    assert st2 is not None
    assert st2["health_state"] == "quarantined"
    assert st2["original_group_ids"] == [2, 3]
    assert st2["original_notes"] == "原有业务备注"
    assert st2["degraded_group_id"] == deg_gid
    q_until_1 = parse_iso(st2["quarantine_until"])
    assert q_until_1 is not None
    assert t2 + timedelta(days=5, minutes=30) <= q_until_1 <= t2 + timedelta(days=5, hours=6)
    assert parse_iso(st2["next_check_at"]) == q_until_1

    # 4. During 5-day cooldown (+2 days), scheduler MUST skip regular probe!
    assert is_account_due(st2, t2 + timedelta(days=2)) is False
    assert is_account_due(st2, t2 + timedelta(days=4, hours=23, minutes=59)) is False
    assert is_account_due(st2, q_until_1 - timedelta(seconds=1)) is False
    assert is_account_due(st2, q_until_1) is True

    # 5. At cooldown expiry, retest hits HTTP 503 -> DO NOT release AND DO NOT add another 5 days!
    #    Only retry with jittered 30m (25.5 ~ 55.5m).
    t_5d = q_until_1
    run_503 = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[
            _mk_result("q_ciallo", "Ciallo 暗号", "error", http_status=503, reason="HTTP 503"),
            _mk_result("q_candy", "糖果推理", "error", http_status=503, reason="HTTP 503"),
        ],
        trigger_type="retest",
        now=t_5d,
    )
    assert run_503.overall_status == "error"
    assert run_503.health_state == "quarantined"
    st_503 = await db.get_account_state(1)
    assert st_503 is not None
    assert parse_iso(st_503["quarantine_until"]) == q_until_1  # UNCHANGED!
    nxt_503 = parse_iso(st_503["next_check_at"])
    assert nxt_503 is not None
    assert 30 * 60 * 0.85 - 1 <= (nxt_503 - t_5d).total_seconds() <= 30 * 60 * 1.85 + 1
    assert fake.accounts[1]["schedulable"] is False
    assert is_account_due(st_503, t_5d + timedelta(minutes=15)) is False
    assert is_account_due(st_503, nxt_503 - timedelta(seconds=1)) is False
    assert is_account_due(st_503, nxt_503) is True

    # 6. Retry later: STILL degraded -> extend cooldown by another 5 days (+ positive jitter)!
    t_retry = nxt_503
    run_still_deg = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[
            _mk_result("q_ciallo", "Ciallo 暗号", "normal"),
            _mk_result("q_candy", "糖果推理", "degraded", reason="预期 21，实际回答 22"),
        ],
        trigger_type="retest",
        now=t_retry,
    )
    assert run_still_deg.overall_status == "degraded"
    assert run_still_deg.health_state == "quarantined"
    st_ext = await db.get_account_state(1)
    assert st_ext is not None
    assert st_ext["retest_fail_count"] == 1
    q_until_ext = parse_iso(st_ext["quarantine_until"])
    assert q_until_ext is not None
    assert t_retry + timedelta(days=5, minutes=30) <= q_until_ext <= t_retry + timedelta(days=5, hours=6)
    assert parse_iso(st_ext["next_check_at"]) == q_until_ext
    assert st_ext["original_group_ids"] == [2, 3]  # Original groups STILL preserved!
    assert fake.accounts[1]["schedulable"] is False
    assert fake.accounts[1]["group_ids"] == [deg_gid]

    # 7. After extended cooldown, retest PASSES -> auto restore original groups, original notes,
    #    schedulable=True, health_state="normal", 20-30 min schedule resumed!
    t_10d = q_until_ext
    run_recover = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[
            _mk_result("q_ciallo", "Ciallo 暗号", "normal"),
            _mk_result("q_candy", "糖果推理", "normal"),
        ],
        trigger_type="retest",
        now=t_10d,
    )
    assert run_recover.overall_status == "normal"
    assert run_recover.health_state == "normal"
    assert fake.accounts[1]["schedulable"] is True
    assert fake.accounts[1]["group_ids"] == [2, 3]
    assert fake.accounts[1]["notes"] == "原有业务备注"

    st_rec = await db.get_account_state(1)
    assert st_rec is not None
    assert st_rec["health_state"] == "normal"
    assert st_rec["quarantine_until"] is None
    assert st_rec["retest_fail_count"] == 0
    nxt_rec = parse_iso(st_rec["next_check_at"])
    assert nxt_rec is not None
    assert 20 * 60 <= (nxt_rec - t_10d).total_seconds() <= 30 * 60

    # 8. Verify state_timeline accurately tracked normal -> quarantined -> normal transitions
    timeline = await db.get_state_timeline(1, now=t_10d + timedelta(hours=2))
    states_seq = [seg["state"] for seg in timeline]
    assert states_seq == ["normal", "quarantined", "normal"]
    assert timeline[0]["ended_at"] == timeline[1]["started_at"]
    assert timeline[1]["ended_at"] == timeline[2]["started_at"]
    assert timeline[2]["ended_at"] is None
    assert timeline[1]["duration_seconds"] == int((t_10d - t2).total_seconds())
    assert timeline[2]["duration_seconds"] == 7200

    await db.close()


@pytest.mark.asyncio
async def test_manual_hold_policy_and_manual_release(tmp_path: Path) -> None:
    db = Database(tmp_path / "checker.db")
    await db.init()
    fake = FakeSub2APIClient()
    sm = AccountStateMachine(db, fake, Notifier())

    # Switch default strategy to on_retest_fail="manual_hold"
    settings = await db.get_all_settings()
    settings["strategies"][0]["on_retest_fail"] = "manual_hold"
    await db.update_settings({"strategies": settings["strategies"]})

    t0 = datetime(2026, 12, 1, 12, 0, 0, tzinfo=timezone.utc)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "degraded")],
        now=t0,
    )
    assert (await db.get_account_state(1))["health_state"] == "quarantined"

    # Retest fails after 5 days -> manual_hold, stops automatic checks
    t5 = t0 + timedelta(days=5)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "degraded")],
        trigger_type="retest",
        now=t5,
    )
    st_hold = await db.get_account_state(1)
    assert st_hold is not None
    assert st_hold["health_state"] == "manual_hold"
    assert st_hold["next_check_at"] is None
    assert is_account_due(st_hold, t5 + timedelta(days=30)) is False
    assert "持续降智" in fake.accounts[1]["notes"]

    # Admin manually releases account -> groups, notes, schedulable restored
    t_rel = t5 + timedelta(hours=3)
    released = await sm.manual_release(1, restore_groups=True, enable_schedulable=True, now=t_rel)
    assert released["health_state"] == "normal"
    assert fake.accounts[1]["schedulable"] is True
    assert fake.accounts[1]["group_ids"] == [2, 3]
    assert fake.accounts[1]["notes"] == "原有业务备注"

    await db.close()


@pytest.mark.asyncio
async def test_multi_pass_recovery_flow(tmp_path: Path) -> None:
    db = Database(tmp_path / "checker.db")
    await db.init()
    fake = FakeSub2APIClient()
    sm = AccountStateMachine(db, fake, Notifier())

    settings = await db.get_all_settings()
    settings["strategies"][0]["recovery_pass_count"] = 2
    await db.update_settings({"strategies": settings["strategies"]})

    t0 = datetime(2026, 12, 1, 8, 0, 0, tzinfo=timezone.utc)
    await sm.manual_quarantine(1, reason="手动隔离测试", cooldown_days=5.0, now=t0)
    assert fake.accounts[1]["schedulable"] is False

    # Pass 1/2 -> enters recovering, STILL unschedulable until 2/2
    t5 = t0 + timedelta(days=5)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "normal")],
        trigger_type="retest",
        now=t5,
    )
    st_r1 = await db.get_account_state(1)
    assert st_r1 is not None
    assert st_r1["health_state"] == "recovering"
    assert st_r1["recovery_pass_count"] == 1
    assert fake.accounts[1]["schedulable"] is False

    # Pass 2/2 -> fully restored!
    t5_next = t5 + timedelta(minutes=25)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "normal")],
        trigger_type="retest",
        now=t5_next,
    )
    st_r2 = await db.get_account_state(1)
    assert st_r2 is not None
    assert st_r2["health_state"] == "normal"
    assert fake.accounts[1]["schedulable"] is True
    assert fake.accounts[1]["group_ids"] == [2, 3]

    await db.close()


@pytest.mark.asyncio
@pytest.mark.parametrize("group_mode", ["append", "keep_and_add"])
async def test_degraded_group_append_and_keep_and_add_modes(tmp_path: Path, group_mode: str) -> None:
    db = Database(tmp_path / f"checker_{group_mode}.db")
    await db.init()
    fake = FakeSub2APIClient()
    sm = AccountStateMachine(db, fake, Notifier())

    await db.update_settings({"naming": {"degraded_group_mode": group_mode}})

    t0 = datetime(2026, 12, 1, 9, 0, 0, tzinfo=timezone.utc)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "degraded")],
        now=t0,
    )

    deg_gid = fake.created_groups[0]["id"]
    assert fake.accounts[1]["schedulable"] is False
    # Must preserve original groups [2, 3] AND append degraded group
    assert fake.accounts[1]["group_ids"] == [2, 3, deg_gid]

    # Releasing restores exact original groups [2, 3] without degraded group
    await sm.manual_release(1, restore_groups=True, enable_schedulable=True, now=t0 + timedelta(hours=1))
    assert fake.accounts[1]["group_ids"] == [2, 3]

    await db.close()


def test_determine_run_overall_status_priority_with_upstream_503() -> None:
    # 1. Judge degraded takes highest priority over upstream_503
    status, reason, passed, total = determine_run_overall_status(
        [
            _mk_result("q_ciallo", "Ciallo 暗号", "degraded", reason="仅回复 Ciallo!"),
            _mk_result("q_candy", "糖果推理", "upstream_503", http_status=503, reason="上游返回 503 异常"),
        ]
    )
    assert status == "degraded"
    assert passed == 0 and total == 2
    assert "Ciallo" in reason

    # 2. Any judge upstream_503 -> upstream_503 (even if another judge passed normal)
    status, reason, passed, total = determine_run_overall_status(
        [
            _mk_result("q_ciallo", "Ciallo 暗号", "normal"),
            _mk_result("q_candy", "糖果推理", "upstream_503", http_status=503, reason="上游返回 503 异常"),
        ]
    )
    assert status == "upstream_503"
    assert passed == 1 and total == 2

    # 3. No judge passed normal and an observe question got upstream_503 -> upstream_503
    status, _, _, _ = determine_run_overall_status(
        [
            _mk_result("q_ciallo", "Ciallo 暗号", "error", http_status=500, reason="HTTP 500"),
            _mk_result("q_obs", "观察题", "upstream_503", role="observe", http_status=503, reason="503"),
        ]
    )
    assert status == "upstream_503"

    # 4. Only observe questions: upstream_503 -> upstream_503
    status, _, _, _ = determine_run_overall_status(
        [_mk_result("q_obs", "观察题", "upstream_503", role="observe", http_status=503, reason="503")]
    )
    assert status == "upstream_503"

    # 5. All judge questions normal, observe question 503 -> stays normal
    status, _, _, _ = determine_run_overall_status(
        [
            _mk_result("q_ciallo", "Ciallo 暗号", "normal"),
            _mk_result("q_obs", "观察题", "upstream_503", role="observe", http_status=503, reason="503"),
        ]
    )
    assert status == "normal"

    # 6. Rate limited and generic error semantics preserved
    status, _, _, _ = determine_run_overall_status(
        [
            _mk_result("q_ciallo", "Ciallo 暗号", "normal"),
            _mk_result("q_candy", "糖果推理", "rate_limited", http_status=429, reason="429"),
        ]
    )
    assert status == "rate_limited"

    status, _, _, _ = determine_run_overall_status(
        [
            _mk_result("q_ciallo", "Ciallo 暗号", "normal"),
            _mk_result("q_candy", "糖果推理", "error", http_status=500, reason="500"),
        ]
    )
    assert status == "error"


@pytest.mark.asyncio
async def test_consecutive_503_enters_minor_degraded_and_escalates_on_503_preserving_original_groups(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "checker_503_escalate.db")
    await db.init()
    fake = FakeSub2APIClient()
    # Set account 1 strictly to original group [2] (chatgpt测试)
    fake.accounts[1]["group_ids"] = [2]
    fake.accounts[1]["groups"] = [{"id": 2, "name": "chatgpt测试"}]
    sm = AccountStateMachine(db, fake, Notifier())

    t0 = datetime(2026, 12, 1, 10, 0, 0, tzinfo=timezone.utc)

    # 1st 503 -> upstream_503, consecutive_503=1, retry in 10 min, still schedulable & in [2]
    r1 = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "upstream_503", http_status=503, reason="上游返回 503 异常")],
        now=t0,
    )
    assert r1.overall_status == "upstream_503"
    assert r1.health_state == "upstream_503"
    st1 = await db.get_account_state(1)
    assert st1 is not None
    assert st1["consecutive_503"] == 1
    assert st1["last_overall_status"] == "upstream_503"
    nxt_503_1 = parse_iso(st1["next_check_at"])
    assert nxt_503_1 is not None
    assert 10 * 60 * 0.8 - 1 <= (nxt_503_1 - t0).total_seconds() <= 10 * 60 * 1.8 + 1
    assert fake.accounts[1]["schedulable"] is True
    assert fake.accounts[1]["group_ids"] == [2]

    # 2nd 503 -> consecutive_503=2
    t1 = t0 + timedelta(minutes=10)
    r2 = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "upstream_503", http_status=503, reason="上游返回 503 异常")],
        now=t1,
    )
    assert r2.health_state == "upstream_503"
    st2 = await db.get_account_state(1)
    assert st2 is not None and st2["consecutive_503"] == 2

    # Intervening 429 rate_limited MUST keep consecutive_503 == 2 unchanged!
    t_rl = t1 + timedelta(minutes=10)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "rate_limited", http_status=429, reason="HTTP 429")],
        now=t_rl,
    )
    st_rl = await db.get_account_state(1)
    assert st_rl is not None and st_rl["consecutive_503"] == 2

    # 3rd 503 -> enters minor_degraded (微降智), saves original_group_ids=[2], schedulable=False, waits 60 min
    t2 = t_rl + timedelta(minutes=10)
    r3 = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "upstream_503", http_status=503, reason="上游返回 503 异常")],
        now=t2,
    )
    assert r3.health_state == "minor_degraded"
    st3 = await db.get_account_state(1)
    assert st3 is not None
    assert st3["health_state"] == "minor_degraded"
    assert st3["consecutive_503"] == 3
    assert st3["original_group_ids"] == [2]
    assert st3["original_notes"] == "原有业务备注"
    assert st3["minor_retest_status"] == "waiting"
    assert parse_iso(st3["minor_entered_at"]) == t2
    retest_at_3 = parse_iso(st3["minor_retest_at"])
    assert retest_at_3 is not None
    assert 60 * 60 * 0.85 - 1 <= (retest_at_3 - t2).total_seconds() <= 60 * 60 * 1.55 + 1
    assert parse_iso(st3["next_check_at"]) == retest_at_3
    assert fake.accounts[1]["schedulable"] is False
    minor_gid = st3["minor_group_id"]
    assert minor_gid is not None
    assert fake.accounts[1]["group_ids"] == [minor_gid]
    assert any(g["id"] == minor_gid and g["name"] == "微降智" for g in fake.groups)
    assert "[微降智-503观察]" in fake.accounts[1]["notes"]
    assert "原有业务备注" in fake.accounts[1]["notes"]

    # Scheduler due checks for minor_degraded waiting
    assert is_account_due(st3, t2 + timedelta(minutes=30)) is False
    assert is_account_due(st3, retest_at_3 - timedelta(seconds=1)) is False
    assert is_account_due(st3, retest_at_3) is True

    # At retest time, candy retest still hits 503 -> escalates to quarantined (降智隔离, 5d+)
    # CRITICAL: original_group_ids MUST still be [2] (NOT [minor_gid]), and minor_note_tag MUST be cleaned!
    t3 = retest_at_3
    r4 = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "upstream_503", http_status=503, reason="上游返回 503 异常")],
        trigger_type="minor_retest",
        now=t3,
    )
    assert r4.health_state == "quarantined"
    st4 = await db.get_account_state(1)
    assert st4 is not None
    assert st4["health_state"] == "quarantined"
    assert st4["original_group_ids"] == [2]
    assert st4["minor_retest_status"] is None
    assert st4["minor_retest_at"] is None
    assert st4["consecutive_503"] == 0
    q_until_orig = parse_iso(st4["quarantine_until"])
    assert q_until_orig is not None
    assert t3 + timedelta(days=5, minutes=30) <= q_until_orig <= t3 + timedelta(days=5, hours=6)
    deg_gid = st4["degraded_group_id"]
    assert deg_gid is not None and deg_gid != minor_gid
    assert fake.accounts[1]["group_ids"] == [deg_gid]
    assert fake.accounts[1]["schedulable"] is False
    assert "[降智隔离]" in fake.accounts[1]["notes"]
    assert "[微降智-503观察]" not in fake.accounts[1]["notes"]
    assert "原有业务备注" in fake.accounts[1]["notes"]

    # During quarantined 5d retest, upstream_503 MUST NOT extend 5d cooldown (retries in jittered 30m)
    t_5d = q_until_orig
    r_q503 = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "upstream_503", http_status=503, reason="上游返回 503 异常")],
        trigger_type="retest",
        now=t_5d,
    )
    assert r_q503.health_state == "quarantined"
    st_q503 = await db.get_account_state(1)
    assert st_q503 is not None
    assert parse_iso(st_q503["quarantine_until"]) == q_until_orig
    nxt_q503 = parse_iso(st_q503["next_check_at"])
    assert nxt_q503 is not None
    assert 30 * 60 * 0.85 - 1 <= (nxt_q503 - t_5d).total_seconds() <= 30 * 60 * 1.85 + 1

    # Full recovery after 5d restores exact original group [2] and original notes!
    t_rec = nxt_q503
    r_rec = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[
            _mk_result("q_ciallo", "Ciallo 暗号", "normal"),
            _mk_result("q_candy", "糖果推理", "normal"),
        ],
        trigger_type="retest",
        now=t_rec,
    )
    assert r_rec.health_state == "normal"
    assert fake.accounts[1]["group_ids"] == [2]
    assert fake.accounts[1]["notes"] == "原有业务备注"
    assert fake.accounts[1]["schedulable"] is True

    await db.close()


@pytest.mark.asyncio
async def test_minor_retest_degraded_escalates_to_quarantine_preserving_original_groups(tmp_path: Path) -> None:
    db = Database(tmp_path / "checker_minor_deg.db")
    await db.init()
    fake = FakeSub2APIClient()
    fake.accounts[1]["group_ids"] = [2]
    fake.accounts[1]["groups"] = [{"id": 2, "name": "chatgpt测试"}]
    sm = AccountStateMachine(db, fake, Notifier())

    t0 = datetime(2026, 12, 2, 8, 0, 0, tzinfo=timezone.utc)
    # Non-503 error breaks 503 streak first
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "upstream_503", http_status=503)],
        now=t0,
    )
    assert (await db.get_account_state(1))["consecutive_503"] == 1
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "error", http_status=500)],
        now=t0 + timedelta(minutes=5),
    )
    assert (await db.get_account_state(1))["consecutive_503"] == 0

    # Enter minor_degraded manually -> then candy retest fails with degraded -> escalates to 降智隔离
    await sm.manual_minor_degrade(1, reason="连续 503 观察", now=t0 + timedelta(minutes=10))
    st_m = await db.get_account_state(1)
    assert st_m is not None
    assert st_m["health_state"] == "minor_degraded"
    assert st_m["original_group_ids"] == [2]

    t_retest = t0 + timedelta(minutes=70)
    run_deg = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "degraded", reason="未包含 21")],
        trigger_type="minor_retest",
        now=t_retest,
    )
    assert run_deg.health_state == "quarantined"
    st_q = await db.get_account_state(1)
    assert st_q is not None
    assert st_q["original_group_ids"] == [2]
    assert st_q["minor_retest_status"] is None
    assert "[降智隔离]" in fake.accounts[1]["notes"]
    assert "[微降智-503观察]" not in fake.accounts[1]["notes"]
    assert fake.accounts[1]["group_ids"] == [st_q["degraded_group_id"]]

    await db.close()


@pytest.mark.asyncio
@pytest.mark.parametrize("stay_schedulable", [False, True])
async def test_minor_retest_pass_stay_in_minor_and_manual_release_and_subsequent_escalation(
    tmp_path: Path,
    stay_schedulable: bool,
) -> None:
    db = Database(tmp_path / f"checker_stay_{stay_schedulable}.db")
    await db.init()
    await db.update_settings(
        {
            "upstream_503": {
                "on_retest_pass": "stay_in_minor",
                "stay_schedulable": stay_schedulable,
                "stay_recheck_min": 45,
            }
        }
    )
    fake = FakeSub2APIClient()
    fake.accounts[1]["group_ids"] = [2]
    fake.accounts[1]["groups"] = [{"id": 2, "name": "chatgpt测试"}]
    sm = AccountStateMachine(db, fake, Notifier())

    t0 = datetime(2026, 12, 3, 9, 0, 0, tzinfo=timezone.utc)
    st_enter = await sm.manual_minor_degrade(1, reason="3次503", now=t0)
    minor_gid = st_enter["minor_group_id"]
    assert fake.accounts[1]["schedulable"] is False
    assert fake.accounts[1]["group_ids"] == [minor_gid]

    # Candy retest passes -> stays in minor_degraded with passed_stay, respects stay_schedulable
    t1 = t0 + timedelta(minutes=60)
    run_pass = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "normal")],
        trigger_type="minor_retest",
        now=t1,
    )
    assert run_pass.health_state == "minor_degraded"
    st_stay = await db.get_account_state(1)
    assert st_stay is not None
    assert st_stay["health_state"] == "minor_degraded"
    assert st_stay["minor_retest_status"] == "passed_stay"
    assert st_stay["minor_retest_at"] is None
    assert st_stay["consecutive_503"] == 0
    assert st_stay["original_group_ids"] == [2]
    nxt_stay = parse_iso(st_stay["next_check_at"])
    assert nxt_stay is not None
    assert 45 * 60 * 0.9 - 1 <= (nxt_stay - t1).total_seconds() <= 45 * 60 * 1.85 + 1
    assert fake.accounts[1]["group_ids"] == [minor_gid]
    assert fake.accounts[1]["schedulable"] is stay_schedulable
    assert fake.accounts[1]["notes"].count("[微降智-503观察]") == 1
    assert is_account_due(st_stay, t1 + timedelta(minutes=20)) is False
    assert is_account_due(st_stay, nxt_stay - timedelta(seconds=1)) is False
    assert is_account_due(st_stay, nxt_stay) is True

    # Periodic recheck passes -> stays in passed_stay
    t2 = nxt_stay
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "normal")],
        trigger_type="minor_retest",
        now=t2,
    )
    st_stay2 = await db.get_account_state(1)
    assert st_stay2 is not None
    assert st_stay2["health_state"] == "minor_degraded"
    assert st_stay2["minor_retest_status"] == "passed_stay"
    nxt_stay2 = parse_iso(st_stay2["next_check_at"])
    assert nxt_stay2 is not None
    assert 45 * 60 * 0.9 - 1 <= (nxt_stay2 - t2).total_seconds() <= 45 * 60 * 1.85 + 1

    # Test manual_release from passed_stay restores [2] + schedulable=True + normal
    if not stay_schedulable:
        released = await sm.manual_release(1, restore_groups=True, enable_schedulable=True, now=t2 + timedelta(minutes=5))
        assert released["health_state"] == "normal"
        assert released["minor_retest_status"] is None
        assert released["minor_entered_at"] is None
        assert released["consecutive_503"] == 0
        assert fake.accounts[1]["group_ids"] == [2]
        assert fake.accounts[1]["schedulable"] is True
        assert fake.accounts[1]["notes"] == "原有业务备注"
    else:
        # After passed_stay, a subsequent 503 escalates to quarantined STILL preserving original_group_ids=[2]!
        t3 = t2 + timedelta(minutes=45)
        run_esc = await sm.process_probe_run(
            account=await fake.get_account(1),
            results=[_mk_result("q_candy", "糖果推理", "upstream_503", http_status=503)],
            trigger_type="minor_retest",
            now=t3,
        )
        assert run_esc.health_state == "quarantined"
        st_q = await db.get_account_state(1)
        assert st_q is not None
        assert st_q["original_group_ids"] == [2]
        assert st_q["minor_retest_status"] is None
        assert fake.accounts[1]["schedulable"] is False
        assert fake.accounts[1]["group_ids"] == [st_q["degraded_group_id"]]
        assert "[微降智-503观察]" not in fake.accounts[1]["notes"]
        assert "[降智隔离]" in fake.accounts[1]["notes"]

    await db.close()


@pytest.mark.asyncio
async def test_minor_retest_pass_restore_original_and_passed_stay_degraded_escalation(tmp_path: Path) -> None:
    db = Database(tmp_path / "checker_restore_orig.db")
    await db.init()
    await db.update_settings({"upstream_503": {"on_retest_pass": "restore_original"}})
    fake = FakeSub2APIClient()
    fake.accounts[1]["group_ids"] = [2]
    fake.accounts[1]["groups"] = [{"id": 2, "name": "chatgpt测试"}]
    sm = AccountStateMachine(db, fake, Notifier())

    t0 = datetime(2026, 12, 4, 9, 0, 0, tzinfo=timezone.utc)
    await sm.manual_minor_degrade(1, reason="3次503", now=t0)
    assert fake.accounts[1]["schedulable"] is False

    # Candy retest passes with restore_original -> auto restores [2] + schedulable=True + normal
    t1 = t0 + timedelta(minutes=60)
    r_ok = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "normal")],
        trigger_type="minor_retest",
        now=t1,
    )
    assert r_ok.health_state == "normal"
    st_ok = await db.get_account_state(1)
    assert st_ok is not None
    assert st_ok["minor_retest_status"] is None
    assert st_ok["minor_entered_at"] is None
    assert fake.accounts[1]["group_ids"] == [2]
    assert fake.accounts[1]["schedulable"] is True
    assert fake.accounts[1]["notes"] == "原有业务备注"

    # Also verify degraded after passed_stay escalates preserving original_group_ids == [2]
    await db.update_settings({"upstream_503": {"on_retest_pass": "stay_in_minor"}})
    t2 = t1 + timedelta(hours=1)
    await sm.manual_minor_degrade(1, reason="再次3次503", now=t2)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "normal")],
        trigger_type="minor_retest",
        now=t2 + timedelta(minutes=60),
    )
    assert (await db.get_account_state(1))["minor_retest_status"] == "passed_stay"

    # Temporary rate_limited keeps minor_degraded & passed_stay
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "rate_limited", http_status=429)],
        trigger_type="minor_retest",
        now=t2 + timedelta(minutes=120),
    )
    st_rl = await db.get_account_state(1)
    assert st_rl is not None
    assert st_rl["health_state"] == "minor_degraded"
    assert st_rl["minor_retest_status"] == "passed_stay"

    # Subsequent degraded escalates to quarantined preserving original_group_ids=[2]
    run_deg = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "degraded", reason="答案错误")],
        trigger_type="minor_retest",
        now=t2 + timedelta(minutes=150),
    )
    assert run_deg.health_state == "quarantined"
    st_q = await db.get_account_state(1)
    assert st_q is not None
    assert st_q["original_group_ids"] == [2]
    assert fake.accounts[1]["group_ids"] == [st_q["degraded_group_id"]]

    await db.close()


@pytest.mark.asyncio
async def test_scheduler_minor_retest_forces_only_candy_question_as_judge(tmp_path: Path) -> None:
    db = Database(tmp_path / "checker_sched_candy.db")
    await db.init()

    # Make q_candy an observe question in settings AND put q_ciallo first in strategy
    settings = await db.get_all_settings()
    for q in settings["questions"]:
        if q["id"] == "q_candy":
            q["role"] = "observe"
    settings["strategies"][0]["question_ids"] = ["q_ciallo", "q_candy"]
    await db.update_settings({"questions": settings["questions"], "strategies": settings["strategies"]})

    fake = FakeSub2APIClient()
    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    await sm.manual_minor_degrade(1, reason="连续 503")

    captured_questions: list[list[dict]] = []

    async def spy_probe_account(account_id, questions, request_config, **kwargs):
        captured_questions.append(list(questions))
        return [_mk_result(q["id"], q["name"], "normal", role=q["role"]) for q in questions]

    prober.probe_account = spy_probe_account  # type: ignore[method-assign]

    # Scheduled retest on minor_degraded -> trigger_type="minor_retest", ONLY q_candy with forced role="judge"
    summary = await scheduler._execute_probe_locked(1, trigger_type="scheduled")
    assert summary.trigger_type == "minor_retest"
    assert len(captured_questions) == 1
    assert [q["id"] for q in captured_questions[0]] == ["q_candy"]
    assert captured_questions[0][0]["role"] == "judge"

    # Manual probe on minor_degraded -> trigger_type="manual", STILL only q_candy!
    summary_manual = await scheduler.probe_single_account(1, trigger_type="manual")
    assert summary_manual.trigger_type == "manual"
    assert [q["id"] for q in captured_questions[1]] == ["q_candy"]
    assert captured_questions[1][0]["role"] == "judge"

    # Fallback if configured retest_question_id was deleted -> picks first enabled judge question
    settings2 = await db.get_all_settings()
    settings2["upstream_503"]["retest_question_id"] = "q_deleted"
    fallback_qs = select_minor_retest_questions(settings2)
    assert len(fallback_qs) == 1
    assert fallback_qs[0]["id"] == "q_ciallo"
    assert fallback_qs[0]["role"] == "judge"

    await db.close()


@pytest.mark.asyncio
async def test_idempotent_sqlite_migration_and_settings_deep_merge(tmp_path: Path) -> None:
    import json
    import sqlite3

    db_file = tmp_path / "legacy.db"
    # Create an old-schema SQLite DB WITHOUT the new 503/minor columns and with partial naming settings
    con = sqlite3.connect(str(db_file))
    con.executescript(
        """
        CREATE TABLE plugin_settings (
            key TEXT PRIMARY KEY,
            value_json TEXT NOT NULL,
            updated_at TEXT NOT NULL
        );
        CREATE TABLE account_states (
            account_id INTEGER PRIMARY KEY,
            health_state TEXT NOT NULL DEFAULT 'unknown',
            mode TEXT NOT NULL DEFAULT 'auto',
            strategy_id TEXT,
            custom_model TEXT,
            notes_override TEXT,
            consecutive_degraded INTEGER NOT NULL DEFAULT 0,
            recovery_pass_count INTEGER NOT NULL DEFAULT 0,
            retest_fail_count INTEGER NOT NULL DEFAULT 0,
            original_group_ids_json TEXT NOT NULL DEFAULT '[]',
            original_notes TEXT,
            degraded_group_id INTEGER,
            quarantine_started_at TEXT,
            quarantine_until TEXT,
            quarantine_reason TEXT NOT NULL DEFAULT '',
            last_checked_at TEXT,
            next_check_at TEXT,
            last_summary_passed INTEGER NOT NULL DEFAULT 0,
            last_summary_total INTEGER NOT NULL DEFAULT 0,
            cached_account_json TEXT,
            updated_at TEXT NOT NULL
        );
        """
    )
    con.execute(
        "INSERT INTO plugin_settings (key, value_json, updated_at) VALUES (?, ?, ?)",
        (
            "naming",
            json.dumps({"degraded_group_name": "自定义降智组", "note_tag": "[自定义标签]"}, ensure_ascii=False),
            "2026-12-01T00:00:00Z",
        ),
    )
    con.execute(
        """
        INSERT INTO account_states (account_id, health_state, mode, updated_at)
        VALUES (42, 'normal', 'auto', '2026-12-01T00:00:00Z')
        """
    )
    con.commit()
    con.close()

    # First init migrates schema idempotently
    db = Database(db_file)
    await db.init()

    st = await db.get_account_state(42)
    assert st is not None
    assert st["health_state"] == "normal"
    assert st["consecutive_503"] == 0
    assert st["minor_group_id"] is None
    assert st["minor_entered_at"] is None
    assert st["minor_retest_at"] is None
    assert st["minor_retest_status"] is None
    assert st["minor_reason"] is None
    assert st["last_overall_status"] is None
    assert st["original_schedulable"] is None

    # Settings deep-merge preserves user naming configs and fills new defaults
    settings = await db.get_all_settings()
    assert settings["naming"]["degraded_group_name"] == "自定义降智组"
    assert settings["naming"]["note_tag"] == "[自定义标签]"
    assert settings["naming"]["minor_degraded_group_name"] == "微降智"
    assert settings["naming"]["minor_note_tag"] == "[微降智-503观察]"
    assert settings["naming"]["minor_degraded_group_id_by_platform"] == {}
    assert settings["upstream_503"]["enabled"] is True
    assert settings["upstream_503"]["consecutive_threshold"] == 3
    assert settings["upstream_503"]["retest_question_id"] == "q_candy"
    await db.close()

    # Second init on already-migrated DB is completely idempotent
    db2 = Database(db_file)
    await db2.init()
    st2 = await db2.get_account_state(42)
    assert st2 is not None and st2["consecutive_503"] == 0
    assert st2["original_schedulable"] is None
    await db2.close()


@pytest.mark.asyncio
async def test_pre_paused_account_preserves_schedulable_on_auto_recovery_and_manual_release_enables(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "checker_pre_paused.db")
    await db.init()
    fake = FakeSub2APIClient()
    fake.accounts[1]["group_ids"] = [2]
    fake.accounts[1]["groups"] = [{"id": 2, "name": "chatgpt测试"}]
    fake.accounts[1]["schedulable"] = False
    sm = AccountStateMachine(db, fake, Notifier())

    # Part A: on_retest_pass="restore_original" on pre-paused account -> auto recovery keeps schedulable=False
    await db.update_settings({"upstream_503": {"on_retest_pass": "restore_original"}})
    t0 = datetime(2026, 12, 5, 9, 0, 0, tzinfo=timezone.utc)
    for i in range(3):
        await sm.process_probe_run(
            account=await fake.get_account(1),
            results=[_mk_result("q_ciallo", "Ciallo 暗号", "upstream_503", http_status=503)],
            now=t0 + timedelta(minutes=10 * i),
        )
    st_minor = await db.get_account_state(1)
    assert st_minor is not None
    assert st_minor["health_state"] == "minor_degraded"
    assert st_minor["original_schedulable"] == 0
    assert fake.accounts[1]["schedulable"] is False

    t_pass_a = t0 + timedelta(minutes=80)
    run_pass_a = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "normal")],
        trigger_type="minor_retest",
        now=t_pass_a,
    )
    assert run_pass_a.health_state == "normal"
    st_after_a = await db.get_account_state(1)
    assert st_after_a is not None
    assert st_after_a["original_schedulable"] is None
    assert fake.accounts[1]["group_ids"] == [2]
    assert fake.accounts[1]["schedulable"] is False
    assert (1, True) not in fake.schedulable_calls
    logs_a = await db.get_logs(account_id=1, limit=5)
    assert any("原账号进入观察前即为停单状态，自动恢复时不强制开启调度" in item["message"] for item in logs_a["items"])

    # Part B: on_retest_pass="stay_in_minor" + stay_schedulable=True -> keeps schedulable=False & preserves snapshot
    await db.update_settings(
        {
            "upstream_503": {
                "on_retest_pass": "stay_in_minor",
                "stay_schedulable": True,
                "stay_recheck_min": 60,
            }
        }
    )
    t1 = t_pass_a + timedelta(hours=1)
    await sm.manual_minor_degrade(1, reason="预停单账号进入微降智", now=t1)
    st_minor_b = await db.get_account_state(1)
    assert st_minor_b is not None
    assert st_minor_b["original_schedulable"] == 0

    t_pass_b = t1 + timedelta(minutes=60)
    run_pass_b = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "normal")],
        trigger_type="minor_retest",
        now=t_pass_b,
    )
    assert run_pass_b.health_state == "minor_degraded"
    st_stay_b = await db.get_account_state(1)
    assert st_stay_b is not None
    assert st_stay_b["minor_retest_status"] == "passed_stay"
    assert st_stay_b["original_schedulable"] == 0  # NOT cleared during passed_stay
    assert fake.accounts[1]["schedulable"] is False
    assert (1, True) not in fake.schedulable_calls
    logs_b = await db.get_logs(account_id=1, limit=3)
    assert any("原账号进入观察前即为停单状态，自动恢复时不强制开启调度" in item["message"] for item in logs_b["items"])

    # Escalate minor_degraded -> quarantined -> auto-recover after 5d: STILL preserves original_schedulable == 0
    t_esc = t_pass_b + timedelta(minutes=60)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "degraded", reason="答案错误")],
        trigger_type="minor_retest",
        now=t_esc,
    )
    st_q = await db.get_account_state(1)
    assert st_q is not None
    assert st_q["health_state"] == "quarantined"
    assert st_q["original_schedulable"] == 0

    t_q_rec = t_esc + timedelta(days=5)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[
            _mk_result("q_ciallo", "Ciallo 暗号", "normal"),
            _mk_result("q_candy", "糖果推理", "normal"),
        ],
        trigger_type="retest",
        now=t_q_rec,
    )
    st_q_after = await db.get_account_state(1)
    assert st_q_after is not None
    assert st_q_after["health_state"] == "normal"
    assert st_q_after["original_schedulable"] is None
    assert fake.accounts[1]["group_ids"] == [2]
    assert fake.accounts[1]["schedulable"] is False
    assert (1, True) not in fake.schedulable_calls

    # Part C: Explicit manual_release DOES force-enable schedulable=True even for a pre-paused account
    t_man = t_q_rec + timedelta(hours=1)
    await sm.manual_minor_degrade(1, reason="再次观察", now=t_man)
    assert (await db.get_account_state(1))["original_schedulable"] == 0
    released = await sm.manual_release(1, restore_groups=True, enable_schedulable=True, now=t_man + timedelta(minutes=10))
    assert released["health_state"] == "normal"
    assert released["original_schedulable"] is None
    assert fake.accounts[1]["group_ids"] == [2]
    assert fake.accounts[1]["schedulable"] is True
    assert (1, True) in fake.schedulable_calls

    await db.close()


@pytest.mark.asyncio
async def test_normal_schedulable_account_auto_reenables_on_recovery(tmp_path: Path) -> None:
    db = Database(tmp_path / "checker_normal_sched.db")
    await db.init()
    fake = FakeSub2APIClient()
    fake.accounts[1]["group_ids"] = [2]
    fake.accounts[1]["groups"] = [{"id": 2, "name": "chatgpt测试"}]
    fake.accounts[1]["schedulable"] = True
    sm = AccountStateMachine(db, fake, Notifier())

    # Part A: Normal account entering minor_degraded and passing under restore_original -> auto re-enables
    await db.update_settings({"upstream_503": {"on_retest_pass": "restore_original"}})
    t0 = datetime(2026, 12, 6, 9, 0, 0, tzinfo=timezone.utc)
    await sm.manual_minor_degrade(1, reason="连续 503", now=t0)
    st_m1 = await db.get_account_state(1)
    assert st_m1 is not None
    assert st_m1["original_schedulable"] == 1
    assert fake.accounts[1]["schedulable"] is False

    t1 = t0 + timedelta(minutes=60)
    run_rec = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "normal")],
        trigger_type="minor_retest",
        now=t1,
    )
    assert run_rec.health_state == "normal"
    st_rec = await db.get_account_state(1)
    assert st_rec is not None
    assert st_rec["original_schedulable"] is None
    assert fake.accounts[1]["group_ids"] == [2]
    assert fake.accounts[1]["schedulable"] is True

    # Part B: stay_in_minor + stay_schedulable=True -> auto re-enables & retains original_schedulable == 1
    await db.update_settings(
        {
            "upstream_503": {
                "on_retest_pass": "stay_in_minor",
                "stay_schedulable": True,
                "stay_recheck_min": 60,
            }
        }
    )
    t2 = t1 + timedelta(hours=1)
    await sm.manual_minor_degrade(1, reason="再次连续 503", now=t2)
    assert (await db.get_account_state(1))["original_schedulable"] == 1
    assert fake.accounts[1]["schedulable"] is False

    t3 = t2 + timedelta(minutes=60)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "normal")],
        trigger_type="minor_retest",
        now=t3,
    )
    st_stay = await db.get_account_state(1)
    assert st_stay is not None
    assert st_stay["health_state"] == "minor_degraded"
    assert st_stay["minor_retest_status"] == "passed_stay"
    assert st_stay["original_schedulable"] == 1
    assert fake.accounts[1]["schedulable"] is True

    # Part C: Legacy quarantined row with original_schedulable=NULL defaults to auto re-enabling schedulable=True
    t4 = t3 + timedelta(hours=1)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_candy", "糖果推理", "degraded")],
        trigger_type="minor_retest",
        now=t4,
    )
    assert fake.accounts[1]["schedulable"] is False
    await db.update_account_state(1, original_schedulable=None)
    assert (await db.get_account_state(1))["original_schedulable"] is None

    t5 = t4 + timedelta(days=5)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[
            _mk_result("q_ciallo", "Ciallo 暗号", "normal"),
            _mk_result("q_candy", "糖果推理", "normal"),
        ],
        trigger_type="retest",
        now=t5,
    )
    assert fake.accounts[1]["schedulable"] is True
    assert fake.accounts[1]["group_ids"] == [2]
    assert (await db.get_account_state(1))["original_schedulable"] is None

    await db.close()


@pytest.mark.asyncio
async def test_three_consecutive_sse_http_200_overloads_trigger_minor_degraded(tmp_path: Path) -> None:
    import copy

    from app.database import DEFAULT_SETTINGS
    from app.prober import parse_codex_sse_lines

    db = Database(tmp_path / "checker_sse200_overload.db")
    await db.init()
    fake = FakeSub2APIClient()
    fake.accounts[1]["group_ids"] = [2]
    fake.accounts[1]["groups"] = [{"id": 2, "name": "chatgpt测试"}]
    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())

    sse_lines = [
        "event: response.failed",
        'data: {"type": "response.failed", "response": {"error": {"code": "server_is_overloaded", "message": "Our servers are currently overloaded. Please try again later."}}}',
    ]
    _, parsed_err = parse_codex_sse_lines(sse_lines)

    async def mock_post_sse_200_overload(headers, body, timeout, proxy_url):
        return 200, "", parsed_err

    prober._post_codex_sse = mock_post_sse_200_overload  # type: ignore[method-assign]

    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])
    t0 = datetime(2026, 12, 9, 8, 0, 0, tzinfo=timezone.utc)

    for idx in range(3):
        probe_results = await prober.probe_account(1, [q_ciallo], req_cfg)
        assert probe_results[0].status == "upstream_503"
        assert probe_results[0].http_status == 200
        run = await sm.process_probe_run(
            account=await fake.get_account(1),
            results=probe_results,
            now=t0 + timedelta(minutes=10 * idx),
        )
        if idx < 2:
            assert run.overall_status == "upstream_503"
            assert run.health_state == "upstream_503"
        else:
            assert run.overall_status == "upstream_503"
            assert run.health_state == "minor_degraded"

    st = await db.get_account_state(1)
    assert st is not None
    assert st["health_state"] == "minor_degraded"
    assert st["consecutive_503"] == 3
    assert st["original_group_ids"] == [2]
    assert st["minor_retest_status"] == "waiting"
    assert fake.accounts[1]["schedulable"] is False
    assert st["minor_group_id"] is not None
    assert fake.accounts[1]["group_ids"] == [st["minor_group_id"]]
    assert any(g["id"] == st["minor_group_id"] and g["name"] == "微降智" for g in fake.groups)

    await db.close()


@pytest.mark.asyncio
async def test_manual_probe_503_and_error_during_quarantine_preserves_quarantine_until(tmp_path: Path) -> None:
    db = Database(tmp_path / "checker_preserve_q_until.db")
    await db.init()
    fake = FakeSub2APIClient()
    sm = AccountStateMachine(db, fake, Notifier())

    t0 = datetime(2026, 12, 1, 10, 0, 0, tzinfo=timezone.utc)
    st_q = await sm.manual_quarantine(1, reason="降智隔离", cooldown_days=5.0, now=t0)
    q_until = parse_iso(st_q["quarantine_until"])
    assert q_until is not None
    assert t0 + timedelta(days=5, minutes=30) <= q_until <= t0 + timedelta(days=5, hours=6)
    assert parse_iso(st_q["next_check_at"]) == q_until

    # 1 day into 5-day cooldown (4 days remaining): manual probe hits upstream_503
    t_day1 = t0 + timedelta(days=1)
    run_503 = await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "upstream_503", http_status=503, reason="HTTP 503")],
        trigger_type="manual",
        now=t_day1,
    )
    assert run_503.overall_status == "upstream_503"
    assert run_503.health_state == "quarantined"
    st_after_503 = await db.get_account_state(1)
    assert st_after_503 is not None
    assert parse_iso(st_after_503["quarantine_until"]) == q_until
    nxt_503 = parse_iso(st_after_503["next_check_at"])
    assert nxt_503 is not None and nxt_503 >= q_until
    assert nxt_503 == q_until
    assert is_account_due(st_after_503, t_day1 + timedelta(hours=1)) is False

    logs = await db.get_logs(category="probe", account_id=1)
    assert logs["total"] >= 1
    assert st_q["quarantine_until"] in logs["items"][0]["message"]
    assert "30 分钟后重试" not in logs["items"][0]["message"]

    # 2 days into cooldown (3 days remaining): manual probe hits rate_limited / error -> STILL preserves quarantine_until
    t_day2 = t0 + timedelta(days=2)
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "rate_limited", http_status=429, reason="HTTP 429")],
        trigger_type="manual",
        now=t_day2,
    )
    st_after_429 = await db.get_account_state(1)
    assert st_after_429 is not None
    assert parse_iso(st_after_429["next_check_at"]) == q_until

    # Once cooldown expires, transient 503 schedules jittered ~30-min retry (25.5 ~ 55.5m)!
    t_day5 = q_until
    await sm.process_probe_run(
        account=await fake.get_account(1),
        results=[_mk_result("q_ciallo", "Ciallo 暗号", "upstream_503", http_status=503, reason="HTTP 503")],
        trigger_type="retest",
        now=t_day5,
    )
    st_after_due = await db.get_account_state(1)
    assert st_after_due is not None
    assert parse_iso(st_after_due["quarantine_until"]) == q_until
    nxt_after_due = parse_iso(st_after_due["next_check_at"])
    assert nxt_after_due is not None
    assert 30 * 60 * 0.85 - 1 <= (nxt_after_due - t_day5).total_seconds() <= 30 * 60 * 1.85 + 1

    await db.close()
