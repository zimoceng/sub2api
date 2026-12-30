from __future__ import annotations

import asyncio
import copy
import json
import sqlite3
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

import httpx
import pytest
from fastapi.testclient import TestClient

from app.config import AppConfig
from app.database import Database
from app.main import create_app
from app.models import ProbeQuestionResult
from app.notifier import Notifier
from app.pro_upgrade import compute_pro_upgrade_status
from app.prober import AccountProber
from app.quota_guard import QuotaGuardService, extract_quota_snapshot
from app.scheduler import ProbeScheduler
from app.state_machine import AccountStateMachine
from app.sub2api_client import Sub2APIClient
from app.utils import parse_iso, to_iso, utc_now_iso
from tests.conftest import FakeSub2APIClient


def _build_test_app(tmp_path: Path, fake: FakeSub2APIClient):
    cfg = AppConfig(
        sub2api_base_url="http://mock-sub2api:8080",
        sub2api_admin_api_key="test-admin-key",
        data_dir=tmp_path,
        public_base_path="/ext/account-checker",
        log_level="WARNING",
    )
    return create_app(config=cfg, start_scheduler=False, sub2api_client=fake)


def _make_probe_result(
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
        latency_ms=300,
        raw_answer="Ciallo~(c・w<)★" if status == "normal" else "Ciallo!",
        extracted_answer="21" if (qid == "q_candy" and status == "normal") else "",
        reason=reason or ("正常" if status == "normal" else "异常"),
    )


# ======================================================================
# 1. Sub2APIClient: list_all_proxies sanitization & pagination + proxy_id update
# ======================================================================
@pytest.mark.asyncio
async def test_sub2api_client_list_all_proxies_paginates_and_strips_credentials() -> None:
    pages_requested: list[int] = []

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "GET" and request.url.path == "/api/v1/admin/proxies":
            page = int(request.url.params.get("page", "1"))
            pages_requested.append(page)
            if page == 1:
                return httpx.Response(
                    200,
                    json={
                        "code": 0,
                        "data": {
                            "items": [
                                {
                                    "id": 9,
                                    "name": "iso-09",
                                    "protocol": "socks5",
                                    "host": "1.2.3.9",
                                    "port": 1080,
                                    "username": "secret-u9",
                                    "password": "secret-p9",
                                    "status": "active",
                                    "account_count": 2,
                                },
                                {
                                    "id": 12,
                                    "name": "iso-12",
                                    "protocol": "http",
                                    "host": "1.2.3.12",
                                    "port": 8080,
                                    "username": "secret-u12",
                                    "password": "secret-p12",
                                    "status": "active",
                                },
                            ],
                            "total": 3,
                            "pages": 2,
                        },
                    },
                )
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": {
                        "items": [
                            {
                                "id": 13,
                                "name": "iso-13",
                                "protocol": "socks5",
                                "host": "1.2.3.13",
                                "port": 1080,
                                "username": "secret-u13",
                                "password": "secret-p13",
                                "status": "disabled",
                                "account_count": 0,
                            }
                        ],
                        "total": 3,
                        "pages": 2,
                    },
                },
            )
        return httpx.Response(404)

    client = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler))
    try:
        proxies = await client.list_all_proxies(page_size=2)
    finally:
        await client.close()

    assert pages_requested == [1, 2]
    assert [p["id"] for p in proxies] == [9, 12, 13]
    for p in proxies:
        assert "username" not in p
        assert "password" not in p
    assert proxies[0]["account_count"] == 2
    assert "account_count" not in proxies[1]
    assert proxies[2]["status"] == "disabled"


@pytest.mark.asyncio
async def test_sub2api_client_update_account_proxy_id_preserves_credentials_extra_notes_and_omits_schedulable() -> None:
    captured_put: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "GET" and request.url.path == "/api/v1/admin/accounts/11":
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": {
                        "id": 11,
                        "name": "plus-11",
                        "notes": "保留备注",
                        "platform": "openai",
                        "type": "oauth",
                        "status": "active",
                        "schedulable": True,
                        "concurrency": 2,
                        "priority": 50,
                        "rate_multiplier": 1.0,
                        "proxy_id": 15,
                        "extra": {"chatgpt_plan_type": "plus", "codex_5h_used_percent": 30},
                        "credentials": {"access_token": "tok_secret_11", "refresh_token": "rt_11"},
                        "groups": [{"id": 2, "name": "main"}],
                    },
                },
            )
        if request.method == "PUT" and request.url.path == "/api/v1/admin/accounts/11":
            body = json.loads(request.content.decode("utf-8"))
            captured_put.append(body)
            return httpx.Response(200, json={"code": 0, "data": body})
        return httpx.Response(404)

    client = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler))
    try:
        res = await client.update_account(11, proxy_id=9)
    finally:
        await client.close()

    assert len(captured_put) == 1
    body = captured_put[0]
    assert body["proxy_id"] == 9
    assert body["credentials"] == {"access_token": "tok_secret_11", "refresh_token": "rt_11"}
    assert body["extra"] == {"chatgpt_plan_type": "plus", "codex_5h_used_percent": 30}
    assert body["notes"] == "保留备注"
    assert body["group_ids"] == [2]
    assert "schedulable" not in body
    assert res["proxy_id"] == 9


# ======================================================================
# 2. Feature A: Isolation Proxy State Machine Transitions
# ======================================================================
@pytest.mark.asyncio
async def test_isolation_proxy_minor_to_quarantine_preserves_original_and_restores_on_release(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "iso.db")
    await db.init()
    fake = FakeSub2APIClient()
    # Account 1 sits on prod proxy 15; add two accounts on proxy 9 and one on proxy 13 so proxy 12 is least-loaded (0)!
    fake.accounts[1]["proxy_id"] = 15
    fake.accounts[101] = {**copy.deepcopy(fake.accounts[1]), "id": 101, "name": "other-1", "proxy_id": 9}
    fake.accounts[102] = {**copy.deepcopy(fake.accounts[1]), "id": 102, "name": "other-2", "proxy_id": 9}
    fake.accounts[103] = {**copy.deepcopy(fake.accounts[1]), "id": 103, "name": "other-3", "proxy_id": 13}
    # Add an inactive proxy 8 at front of isolation_proxy_ids -> must be skipped!
    fake.proxies.insert(
        0,
        {"id": 8, "name": "iso-disabled-08", "protocol": "http", "host": "10.0.0.8", "port": 8080, "status": "disabled"},
    )

    await db.update_settings(
        {
            "isolation_proxy": {
                "enabled": True,
                "apply_on_minor_degraded": True,
                "apply_on_quarantine": True,
                "isolation_proxy_ids": [8, 9, 12, 13],
                "restore_original_on_release": True,
            }
        }
    )

    sm = AccountStateMachine(db, fake, Notifier())
    t0 = datetime(2026, 12, 9, 10, 0, tzinfo=timezone.utc)

    # Step 1: normal (proxy=15) -> minor_degraded switches to least-loaded active isolation proxy 12
    st_minor = await sm.manual_minor_degrade(1, reason="连续 503 观察", now=t0)
    assert st_minor["health_state"] == "minor_degraded"
    assert st_minor["original_proxy_id"] == 15
    assert st_minor["isolation_proxy_applied"] == 1
    assert fake.accounts[1]["proxy_id"] == 12
    assert fake.accounts[1]["credentials"] == {"access_token": "tok_test_1"}

    logs_after_minor = await db.get_logs(category="proxy_isolation", account_id=1)
    assert logs_after_minor["total"] == 1
    assert "#15" in logs_after_minor["items"][0]["message"]
    assert "#12" in logs_after_minor["items"][0]["message"]

    # Step 2: minor_degraded (proxy=12) -> quarantined MUST keep original_proxy_id=15 and NOT switch again!
    t1 = t0 + timedelta(hours=1)
    update_count_before = len(fake.update_calls)
    st_q = await sm.manual_quarantine(1, reason="糖果复测降智升级", now=t1)
    assert st_q["health_state"] == "quarantined"
    assert st_q["original_proxy_id"] == 15
    assert st_q["isolation_proxy_applied"] == 1
    assert fake.accounts[1]["proxy_id"] == 12  # still 12, never overwritten!
    # Only group/notes update occurred; no second proxy switch call
    new_updates = fake.update_calls[update_count_before:]
    assert len(new_updates) == 1
    assert new_updates[0][1]["proxy_id"] == 12

    # Step 3: quarantined -> release restores original_proxy_id=15 and clears flags!
    t2 = t1 + timedelta(days=5)
    st_rel = await sm.manual_release(1, restore_groups=True, enable_schedulable=True, now=t2)
    assert st_rel["health_state"] == "normal"
    assert st_rel["original_proxy_id"] is None
    assert st_rel["isolation_proxy_applied"] == 0
    assert fake.accounts[1]["proxy_id"] == 15
    assert fake.accounts[1]["schedulable"] is True
    assert fake.accounts[1]["group_ids"] == [2, 3]

    logs_after_release = await db.get_logs(category="proxy_isolation", account_id=1)
    assert logs_after_release["total"] == 2
    assert "恢复原代理 #15" in logs_after_release["items"][0]["message"]

    await db.close()


@pytest.mark.asyncio
async def test_isolation_proxy_tie_breaker_deleted_original_already_isolated_and_failure_resilience(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "iso_edge.db")
    await db.init()
    fake = FakeSub2APIClient()
    # Tie breaker test: 9, 12, 13 all have 0 accounts -> should pick 12 first when order is [12, 9, 13]
    fake.accounts[1]["proxy_id"] = 15
    await db.update_settings(
        {
            "isolation_proxy": {
                "enabled": True,
                "apply_on_minor_degraded": True,
                "apply_on_quarantine": True,
                "isolation_proxy_ids": [12, 9, 13],
                "restore_original_on_release": True,
            }
        }
    )

    sm = AccountStateMachine(db, fake, Notifier())
    t0 = datetime(2026, 12, 9, 12, 0, tzinfo=timezone.utc)

    # 1. Tie broken by order in isolation_proxy_ids -> picks 12
    st_q = await sm.manual_quarantine(1, reason="降智", now=t0)
    assert fake.accounts[1]["proxy_id"] == 12
    assert st_q["original_proxy_id"] == 15
    assert st_q["isolation_proxy_applied"] == 1

    # 2. Original proxy 15 gets deleted before release -> graceful warning & skip, flags still cleared!
    fake.proxies = [p for p in fake.proxies if p["id"] != 15]
    st_rel = await sm.manual_release(1, now=t0 + timedelta(days=5))
    assert st_rel["health_state"] == "normal"
    assert st_rel["original_proxy_id"] is None
    assert st_rel["isolation_proxy_applied"] == 0
    assert fake.accounts[1]["proxy_id"] == 12  # stayed on 12 safely instead of setting deleted 15
    warn_logs = await db.get_logs(level="WARNING", category="proxy_isolation", account_id=1)
    assert warn_logs["total"] >= 1
    assert "原代理 #15" in warn_logs["items"][0]["message"]

    # 3. Account already on active isolation proxy 12 -> does NOT redundantly switch!
    fake.update_calls.clear()
    st_q2 = await sm.manual_quarantine(1, reason="再次降智", now=t0 + timedelta(days=6))
    assert st_q2["isolation_proxy_applied"] == 0
    assert fake.accounts[1]["proxy_id"] == 12
    # Only 1 update_account call for group/notes, NOT a second call for proxy_id
    assert len(fake.update_calls) == 1
    await sm.manual_release(1, now=t0 + timedelta(days=11))

    # 4. Graceful error handling: if proxy switch fails, group quarantine STILL finishes!
    fake.proxies.append(
        {"id": 15, "name": "prod-proxy-15", "protocol": "http", "host": "10.0.0.15", "port": 8080, "status": "active"}
    )
    fake.accounts[1]["proxy_id"] = 15
    orig_update = fake.update_account
    from app.sub2api_client import _UNSET

    async def flaky_update(account_id: int, *, notes=_UNSET, group_ids=_UNSET, proxy_id=_UNSET):
        if proxy_id is not _UNSET:
            raise RuntimeError("Sub2API proxy switch 500")
        return await orig_update(account_id, notes=notes, group_ids=group_ids, proxy_id=proxy_id)

    fake.update_account = flaky_update  # type: ignore[method-assign]
    st_q3 = await sm.manual_quarantine(1, reason="代理接口异常但应完成分组隔离", now=t0 + timedelta(days=12))
    assert st_q3["health_state"] == "quarantined"
    assert st_q3["degraded_group_id"] is not None
    assert fake.accounts[1]["schedulable"] is False
    assert fake.accounts[1]["group_ids"] == [st_q3["degraded_group_id"]]
    assert st_q3["isolation_proxy_applied"] == 0
    assert fake.accounts[1]["proxy_id"] == 15  # unchanged because proxy update failed
    err_logs = await db.get_logs(level="WARNING", category="proxy_isolation", account_id=1)
    assert any("不影响分组隔离" in item["message"] for item in err_logs["items"])

    # 5. Restore original proxy directly from minor_degraded via release_minor_to_original
    fake.update_account = orig_update  # type: ignore[method-assign]
    await sm.manual_release(1, now=t0 + timedelta(days=13))
    fake.accounts[1]["proxy_id"] = 15
    st_minor = await sm.manual_minor_degrade(1, reason="微降智代理隔离测试", now=t0 + timedelta(days=14))
    assert st_minor["original_proxy_id"] == 15
    assert st_minor["isolation_proxy_applied"] == 1
    assert fake.accounts[1]["proxy_id"] == 12
    st_minor_rel = await sm.manual_release(1, now=t0 + timedelta(days=14, hours=2))
    assert st_minor_rel["health_state"] == "normal"
    assert st_minor_rel["original_proxy_id"] is None
    assert st_minor_rel["isolation_proxy_applied"] == 0
    assert fake.accounts[1]["proxy_id"] == 15

    # 6. apply_on_minor_degraded=False keeps original proxy during minor_degraded, then switches on quarantine escalation
    await db.update_settings({"isolation_proxy": {"apply_on_minor_degraded": False, "apply_on_quarantine": True}})
    st_m2 = await sm.manual_minor_degrade(1, reason="仅隔离期切代理", now=t0 + timedelta(days=15))
    assert st_m2["original_proxy_id"] == 15
    assert st_m2["isolation_proxy_applied"] == 0
    assert fake.accounts[1]["proxy_id"] == 15
    st_q4 = await sm.manual_quarantine(1, reason="升级正式隔离", now=t0 + timedelta(days=15, hours=1))
    assert st_q4["original_proxy_id"] == 15
    assert st_q4["isolation_proxy_applied"] == 1
    assert fake.accounts[1]["proxy_id"] == 12
    st_r4 = await sm.manual_release(1, now=t0 + timedelta(days=20))
    assert fake.accounts[1]["proxy_id"] == 15
    assert st_r4["original_proxy_id"] is None
    assert st_r4["isolation_proxy_applied"] == 0

    await db.close()


# ======================================================================
# 3. Feature B: Quota Snapshot & Stale-Window Guard
# ======================================================================
def test_extract_quota_snapshot_and_stale_window_guard() -> None:
    now = datetime(2026, 12, 9, 12, 0, tzinfo=timezone.utc)

    # Active 5h & 7d via reset_after_seconds + codex_usage_updated_at
    acc_active = {
        "extra": {
            "codex_5h_used_percent": 86,
            "codex_5h_reset_after_seconds": 3600,
            "codex_7d_used_percent": 40,
            "codex_7d_reset_after_seconds": 86400 * 3,
            "codex_usage_updated_at": to_iso(now - timedelta(minutes=10)),
        }
    }
    snap = extract_quota_snapshot(acc_active, now=now)
    assert snap["is_5h_active"] is True
    assert snap["effective_5h_pct"] == 86.0
    assert snap["reset_5h_at"] == now + timedelta(minutes=50)
    assert snap["is_7d_active"] is True
    assert snap["effective_7d_pct"] == 40.0

    # Stale 5h = 100% whose reset_5h_at is in the PAST -> MUST be inactive / effective 0.0
    acc_stale_reset = {
        "extra": {
            "codex_primary_used_percent": 100,
            "codex_primary_reset_after_seconds": 1800,
            "codex_usage_updated_at": to_iso(now - timedelta(hours=1)),
        }
    }
    snap_stale = extract_quota_snapshot(acc_stale_reset, now=now)
    assert snap_stale["pct_5h"] == 100.0
    assert snap_stale["reset_5h_at"] == now - timedelta(minutes=30)
    assert snap_stale["is_5h_active"] is False
    assert snap_stale["effective_5h_pct"] == 0.0

    # Missing reset_5h_at AND usage_updated_at older than 5h -> stale!
    acc_stale_no_reset = {
        "extra": {
            "codex_5h_used_percent": 95,
            "codex_usage_updated_at": to_iso(now - timedelta(hours=6)),
        }
    }
    snap_old = extract_quota_snapshot(acc_stale_no_reset, now=now)
    assert snap_old["is_5h_active"] is False
    assert snap_old["effective_5h_pct"] == 0.0

    # Explicit 0% with active future reset_at must parse as 0.0 (not None)
    acc_zero = {
        "extra": {
            "codex_5h_used_percent": 0,
            "codex_5h_reset_at": to_iso(now + timedelta(hours=4)),
        }
    }
    snap_zero = extract_quota_snapshot(acc_zero, now=now)
    assert snap_zero["is_5h_active"] is True
    assert snap_zero["effective_5h_pct"] == 0.0


# ======================================================================
# 4. Feature B: QuotaGuardService Lifecycle, Safety Guards & Probe Skip
# ======================================================================
@pytest.mark.asyncio
async def test_quota_guard_pause_resume_pro_streak_intact_and_5h_to_7d_transition(tmp_path: Path) -> None:
    db = Database(tmp_path / "qg.db")
    await db.init()
    fake = FakeSub2APIClient()

    now = datetime(2026, 12, 9, 12, 0, tzinfo=timezone.utc)
    created_15d_ago = to_iso(now - timedelta(days=15))

    # Account 1: Active OpenAI OAuth plus, 15d clean -> Pro eligible! Hits 5h=86%
    fake.accounts[1]["created_at"] = created_15d_ago
    fake.accounts[1]["schedulable"] = True
    fake.accounts[1]["extra"].update(
        {
            "codex_5h_used_percent": 86,
            "codex_5h_reset_after_seconds": 3600,  # resets at 13:00
            "codex_7d_used_percent": 50,
            "codex_7d_reset_after_seconds": 86400 * 4,
            "codex_usage_updated_at": to_iso(now),
        }
    )
    await db.update_account_state(1, health_state="normal")

    qg = QuotaGuardService(db, fake)
    settings = await db.get_all_settings()

    # Verify Pro 8-day streak BEFORE quota_guard pause
    st_before = await db.get_account_state(1)
    assert st_before is not None
    pro_before = compute_pro_upgrade_status(fake.accounts[1], st_before, None, None, settings, now=now)
    assert pro_before["status"] == "eligible"

    # Tick 1 at 12:00: 5h=86% >= 85% -> auto-pauses with resume_at = 13:01:00 (60s buffer)
    r1 = await qg.tick(now=now)
    assert r1["paused"] == 1
    assert fake.accounts[1]["schedulable"] is False

    st_paused = await db.get_account_state(1)
    assert st_paused is not None
    assert st_paused["quota_guard_paused"] == 1
    assert st_paused["quota_guard_type"] == "5h"
    assert st_paused["quota_guard_triggered_percent"] == 86.0
    assert st_paused["quota_guard_resume_at"] == to_iso(now + timedelta(seconds=3660))
    assert st_paused["health_state"] == "normal"  # NEVER altered!

    # Pro 8-day streak remains 100% intact while cooling!
    pro_during = compute_pro_upgrade_status(fake.accounts[1], st_paused, None, None, settings, now=now)
    assert pro_during["status"] == "eligible"

    # Tick 2 at 13:00:30 (past reset_5h_at 13:00, STILL within 60s buffer until 13:01:00) -> stays paused
    r2 = await qg.tick(now=now + timedelta(seconds=3630))
    assert r2["resumed"] == 0
    assert fake.accounts[1]["schedulable"] is False

    # Tick 3 at 13:01:05 (past resume_at) -> auto-resumes!
    r3 = await qg.tick(now=now + timedelta(seconds=3665))
    assert r3["resumed"] == 1
    assert fake.accounts[1]["schedulable"] is True
    st_resumed = await db.get_account_state(1)
    assert st_resumed is not None
    assert st_resumed["quota_guard_paused"] == 0
    assert st_resumed["quota_guard_type"] is None
    assert st_resumed["quota_guard_resume_at"] is None
    logs = await db.get_logs(category="quota_guard", account_id=1)
    assert any("自动恢复接单" in item["message"] for item in logs["items"])

    # Now test 5h -> 7d smooth transition WITHOUT falsely resuming!
    t_start = datetime(2026, 12, 10, 10, 0, tzinfo=timezone.utc)
    fake.accounts[1]["extra"].update(
        {
            "codex_5h_used_percent": 90,
            "codex_5h_reset_after_seconds": 1800,  # resets 10:30
            "codex_7d_used_percent": 80,
            "codex_7d_reset_after_seconds": 86400 * 2,  # resets Dec 12 10:00
            "codex_usage_updated_at": to_iso(t_start),
        }
    )
    fake.schedulable_calls.clear()
    await qg.tick(now=t_start)
    st_5h = await db.get_account_state(1)
    assert st_5h is not None and st_5h["quota_guard_type"] == "5h"
    assert fake.accounts[1]["schedulable"] is False

    # Suppose 7d climbed to 94% (>= 92%) by the time 5h resets at 10:35!
    t_after_5h = t_start + timedelta(minutes=35)
    fake.accounts[1]["extra"].update(
        {
            "codex_5h_used_percent": 5,
            "codex_5h_reset_after_seconds": 18000,
            "codex_7d_used_percent": 94,
            "codex_7d_reset_after_seconds": 86400 * 2 - 2100,
            "codex_usage_updated_at": to_iso(t_after_5h),
        }
    )
    r_trans = await qg.tick(now=t_after_5h)
    assert r_trans["resumed"] == 0
    assert r_trans["transitioned"] == 1
    assert fake.accounts[1]["schedulable"] is False
    # Confirm set_schedulable(1, True) was NEVER called during the transition!
    assert (1, True) not in fake.schedulable_calls
    st_7d = await db.get_account_state(1)
    assert st_7d is not None
    assert st_7d["quota_guard_paused"] == 1
    assert st_7d["quota_guard_type"] == "7d"
    assert st_7d["quota_guard_triggered_percent"] == 94.0

    await db.close()


@pytest.mark.asyncio
async def test_quota_guard_safety_guards_stale_prepaused_quarantined_apikey_and_manual_snooze(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "qg_safety.db")
    await db.init()
    fake = FakeSub2APIClient()

    now = datetime(2026, 12, 9, 14, 0, tzinfo=timezone.utc)

    # #10: Stale 5h=100% whose reset_5h_at is in the PAST -> must NOT pause
    fake.accounts[10] = {
        **copy.deepcopy(fake.accounts[1]),
        "id": 10,
        "name": "stale-100",
        "schedulable": True,
        "extra": {
            "codex_5h_used_percent": 100,
            "codex_5h_reset_after_seconds": 600,
            "codex_usage_updated_at": to_iso(now - timedelta(hours=1)),
        },
    }
    # #15: Pre-paused account (schedulable=False) with 5h=95% -> NEVER touched, NEVER auto-resumed later
    fake.accounts[15] = {
        **copy.deepcopy(fake.accounts[1]),
        "id": 15,
        "name": "manual-paused-15",
        "schedulable": False,
        "extra": {
            "codex_5h_used_percent": 95,
            "codex_5h_reset_after_seconds": 1800,
            "codex_usage_updated_at": to_iso(now),
        },
    }
    # #20: Quarantined account that somehow had quota_guard_paused=1 -> clear flag, NEVER set_schedulable(True)
    fake.accounts[20] = {
        **copy.deepcopy(fake.accounts[1]),
        "id": 20,
        "name": "quarantined-20",
        "schedulable": False,
        "extra": {
            "codex_5h_used_percent": 0,
            "codex_5h_reset_after_seconds": 18000,
            "codex_usage_updated_at": to_iso(now),
        },
    }
    await db.update_account_state(
        20,
        health_state="quarantined",
        quota_guard_paused=1,
        quota_guard_type="5h",
        quota_guard_resume_at=to_iso(now - timedelta(minutes=5)),
    )
    # #21: minor_degraded account -> NEVER touched or auto-resumed
    fake.accounts[21] = {
        **copy.deepcopy(fake.accounts[1]),
        "id": 21,
        "name": "minor-21",
        "schedulable": False,
        "extra": {
            "codex_5h_used_percent": 0,
            "codex_usage_updated_at": to_iso(now),
        },
    }
    await db.update_account_state(
        21,
        health_state="minor_degraded",
        quota_guard_paused=1,
        quota_guard_type="5h",
        quota_guard_resume_at=to_iso(now - timedelta(minutes=5)),
    )
    # #24: OpenAI apikey account with 5h=99% -> 100% ignored because only_oauth_openai=True
    fake.accounts[24] = {
        **copy.deepcopy(fake.accounts[1]),
        "id": 24,
        "name": "openai-apikey-24",
        "platform": "openai",
        "type": "apikey",
        "schedulable": True,
        "extra": {
            "codex_5h_used_percent": 99,
            "codex_5h_reset_after_seconds": 3600,
            "codex_usage_updated_at": to_iso(now),
        },
    }
    # #30: Active OAuth account hitting 5h=88% -> used to verify manual release snooze
    fake.accounts[30] = {
        **copy.deepcopy(fake.accounts[1]),
        "id": 30,
        "name": "oauth-30",
        "schedulable": True,
        "extra": {
            "codex_5h_used_percent": 88,
            "codex_5h_reset_after_seconds": 3600,
            "codex_usage_updated_at": to_iso(now),
        },
    }
    # Remove unused default account 1 high usage
    fake.accounts[1]["extra"] = {}

    qg = QuotaGuardService(db, fake)
    res = await qg.tick(now=now)

    assert res["paused"] == 1  # ONLY account 30
    assert res["cleared"] == 2  # accounts 20 & 21 cleared without set_schedulable(True)
    assert res["resumed"] == 0

    assert fake.accounts[10]["schedulable"] is True  # stale 100% not paused
    assert fake.accounts[15]["schedulable"] is False  # pre-paused untouched
    assert fake.accounts[20]["schedulable"] is False  # quarantined NOT resumed!
    assert fake.accounts[21]["schedulable"] is False  # minor_degraded NOT resumed!
    assert fake.accounts[24]["schedulable"] is True  # apikey #24 untouched!
    assert fake.accounts[30]["schedulable"] is False  # active oauth #30 paused!

    assert (20, True) not in fake.schedulable_calls
    assert (21, True) not in fake.schedulable_calls
    st15 = await db.get_account_state(15)
    assert st15 is None or st15["quota_guard_paused"] == 0
    st20 = await db.get_account_state(20)
    assert st20 is not None and st20["quota_guard_paused"] == 0 and st20["health_state"] == "quarantined"
    st21 = await db.get_account_state(21)
    assert st21 is not None and st21["quota_guard_paused"] == 0 and st21["health_state"] == "minor_degraded"

    # Even after #15's 5h resets to 0%, pre-paused #15 MUST STAY schedulable=False!
    fake.accounts[15]["extra"]["codex_5h_used_percent"] = 0
    await qg.tick(now=now + timedelta(hours=2))
    assert fake.accounts[15]["schedulable"] is False
    assert (15, True) not in fake.schedulable_calls

    # Manual release on #30 while 5h is STILL 88% -> snoozes re-trigger until resume_at!
    rel = await qg.manual_release_quota_guard(30, enable_schedulable=True, now=now + timedelta(minutes=5))
    assert rel["schedulable_enabled"] is True
    assert fake.accounts[30]["schedulable"] is True
    st30 = await db.get_account_state(30)
    assert st30 is not None and st30["quota_guard_paused"] == 0

    # 30 seconds later, 5h is STILL 88% -> snooze prevents fighting the admin!
    res_snoozed = await qg.tick(now=now + timedelta(minutes=5, seconds=30))
    assert res_snoozed["paused"] == 0
    assert fake.accounts[30]["schedulable"] is True

    # After snooze window expires (new 5h window hits 88% again) -> guards normally again!
    t_next_window = now + timedelta(hours=2)
    fake.accounts[30]["extra"] = {
        "codex_5h_used_percent": 88,
        "codex_5h_reset_after_seconds": 3600,
        "codex_usage_updated_at": to_iso(t_next_window),
    }
    res_next = await qg.tick(now=t_next_window)
    assert res_next["paused"] == 1
    assert fake.accounts[30]["schedulable"] is False

    # Early resume when 5h drops to <= resume_below_5h_percent (15% <= 20%)
    fake.accounts[30]["extra"] = {
        "codex_5h_used_percent": 15,
        "codex_5h_reset_after_seconds": 17000,
        "codex_usage_updated_at": to_iso(t_next_window + timedelta(minutes=10)),
    }
    res_early = await qg.tick(now=t_next_window + timedelta(minutes=10))
    assert res_early["resumed"] == 1
    assert fake.accounts[30]["schedulable"] is True

    # Manual release on quarantined account MUST NOT enable schedulable!
    rel_q = await qg.manual_release_quota_guard(20, enable_schedulable=True, now=t_next_window)
    assert rel_q["schedulable_enabled"] is False
    assert fake.accounts[20]["schedulable"] is False

    # Background loop start() / stop() cleanly starts and cancels without leaks
    await qg.start()
    assert qg._loop_task is not None
    await asyncio.sleep(0.05)
    await qg.stop()
    assert qg._loop_task is None

    await db.close()


@pytest.mark.asyncio
async def test_scheduler_skips_scheduled_probes_while_cooling_but_allows_manual_probe(tmp_path: Path) -> None:
    db = Database(tmp_path / "sched_skip.db")
    await db.init()
    fake = FakeSub2APIClient()
    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    past_iso = to_iso(datetime.now(timezone.utc) - timedelta(minutes=5))
    # Account 1: cooling under quota_guard, due for probe
    await db.update_account_state(
        1,
        health_state="normal",
        mode="auto",
        next_check_at=past_iso,
        quota_guard_paused=1,
        quota_guard_type="5h",
    )
    # Account 2: NOT cooling, due for probe
    await db.update_account_state(
        2,
        health_state="normal",
        mode="auto",
        next_check_at=past_iso,
        quota_guard_paused=0,
    )

    spawned: list[tuple[int, str]] = []

    def capture_spawn(account_id: int, *, trigger_type: str, account_hint=None) -> None:
        spawned.append((account_id, trigger_type))

    scheduler._spawn_probe = capture_spawn  # type: ignore[method-assign]

    # Default skip_probes_while_cooling=True -> skips account 1, spawns account 2!
    await scheduler._tick()
    assert [aid for aid, _ in spawned] == [2]

    # When skip_probes_while_cooling=False -> spawns BOTH accounts 1 and 2!
    spawned.clear()
    await db.update_settings({"quota_guard": {"skip_probes_while_cooling": False}})
    await scheduler._tick()
    assert {aid for aid, _ in spawned} == {1, 2}

    # Manual probe (立即检测) on cooling account STILL works even when skip_probes_while_cooling=True!
    await db.update_settings({"quota_guard": {"skip_probes_while_cooling": True}})

    async def mock_probe_account(account_id, questions, request_config, **kwargs):
        return [_make_probe_result(q["id"], "normal") for q in questions]

    prober.probe_account = mock_probe_account  # type: ignore[method-assign]
    manual_summary = await scheduler.probe_single_account(1, trigger_type="manual")
    assert manual_summary.overall_status == "normal"

    await db.close()


@pytest.mark.asyncio
async def test_scheduler_skips_exhausted_non_qg_accounts_and_probes_when_stale_or_retesting(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "sched_non_qg_skip.db")
    await db.init()
    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc)
    past_iso = to_iso(now - timedelta(minutes=5))
    base_oauth = copy.deepcopy(fake.accounts[1])
    base_oauth["proxy_id"] = None

    # Replace default accounts with focused test accounts
    fake.accounts = {
        # #101: non-QG pre-paused (schedulable=False), active 7d=100% -> MUST skip!
        101: {
            **copy.deepcopy(base_oauth),
            "id": 101,
            "name": "exhausted-7d-101",
            "schedulable": False,
            "extra": {
                "codex_7d_used_percent": 100,
                "codex_7d_reset_at": to_iso(now + timedelta(days=2)),
                "codex_usage_updated_at": to_iso(now - timedelta(minutes=2)),
            },
        },
        # #102: non-QG pre-paused (schedulable=False), active 5h=90% (>= default 85%) -> MUST skip!
        102: {
            **copy.deepcopy(base_oauth),
            "id": 102,
            "name": "exhausted-5h-102",
            "schedulable": False,
            "extra": {
                "codex_5h_used_percent": 90,
                "codex_5h_reset_at": to_iso(now + timedelta(hours=2)),
                "codex_usage_updated_at": to_iso(now - timedelta(minutes=2)),
            },
        },
        # #103: non-QG pre-paused, STALE 7d=100% whose reset_7d_at ALREADY passed -> MUST probe!
        103: {
            **copy.deepcopy(base_oauth),
            "id": 103,
            "name": "stale-7d-103",
            "schedulable": False,
            "extra": {
                "codex_7d_used_percent": 100,
                "codex_7d_reset_at": to_iso(now - timedelta(minutes=1)),
                "codex_usage_updated_at": to_iso(now - timedelta(hours=1)),
            },
        },
        # #104: quarantined retest due, active 7d=100% -> MUST NOT skip retest!
        104: {
            **copy.deepcopy(base_oauth),
            "id": 104,
            "name": "quarantined-retest-104",
            "schedulable": False,
            "extra": {
                "codex_7d_used_percent": 100,
                "codex_7d_reset_at": to_iso(now + timedelta(days=2)),
                "codex_usage_updated_at": to_iso(now - timedelta(minutes=2)),
            },
        },
        # #105: minor_degraded retest due, active 7d=100% -> MUST NOT skip minor_retest!
        105: {
            **copy.deepcopy(base_oauth),
            "id": 105,
            "name": "minor-retest-105",
            "schedulable": False,
            "extra": {
                "codex_7d_used_percent": 100,
                "codex_7d_reset_at": to_iso(now + timedelta(days=2)),
                "codex_usage_updated_at": to_iso(now - timedelta(minutes=2)),
            },
        },
        # #106: non-QG normal usage below thresholds -> MUST probe!
        106: {
            **copy.deepcopy(base_oauth),
            "id": 106,
            "name": "healthy-usage-106",
            "schedulable": False,
            "extra": {
                "codex_5h_used_percent": 40,
                "codex_5h_reset_at": to_iso(now + timedelta(hours=3)),
                "codex_7d_used_percent": 50,
                "codex_7d_reset_at": to_iso(now + timedelta(days=4)),
                "codex_usage_updated_at": to_iso(now - timedelta(minutes=2)),
            },
        },
    }

    for aid, health, extra_fields in (
        (101, "normal", {}),
        (102, "error", {}),
        (103, "normal", {}),
        (104, "quarantined", {"quarantine_until": past_iso}),
        (105, "minor_degraded", {"minor_retest_status": "waiting", "minor_retest_at": past_iso}),
        (106, "normal", {}),
    ):
        await db.update_account_state(
            aid,
            health_state=health,
            mode="auto",
            next_check_at=past_iso,
            quota_guard_paused=0,
            **extra_fields,
        )

    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    spawned: list[tuple[int, str]] = []

    def capture_spawn(account_id: int, *, trigger_type: str, account_hint=None) -> None:
        spawned.append((account_id, trigger_type))

    scheduler._spawn_probe = capture_spawn  # type: ignore[method-assign]

    await scheduler._tick()
    spawned_map = dict(spawned)
    assert 101 not in spawned_map  # active 7d=100% skipped
    assert 102 not in spawned_map  # active 5h=90% skipped
    assert spawned_map[103] == "scheduled"  # stale reset_7d_at <= now STILL probed!
    assert spawned_map[104] == "retest"  # quarantined retest NOT skipped!
    assert spawned_map[105] == "minor_retest"  # minor_degraded retest NOT skipped!
    assert spawned_map[106] == "scheduled"  # below thresholds probed!

    # Even with soft limit max_7d_percent=0 (disabled), 100% active 7d STILL skips #101
    spawned.clear()
    await db.update_settings({"quota_guard": {"max_7d_percent": 0}})
    await scheduler._tick()
    assert 101 not in {aid for aid, _ in spawned}

    # Once #101's reset_7d_at passes (stale window expired), #101 IS probed!
    spawned.clear()
    fake.accounts[101]["extra"]["codex_7d_reset_at"] = to_iso(now - timedelta(minutes=2))
    scheduler._last_sync_ts = 0.0
    await scheduler._tick()
    assert dict(spawned)[101] == "scheduled"

    # Explicit manual probe (立即检测) on exhausted #102 STILL executes!
    async def mock_probe_account(account_id, questions, request_config, **kwargs):
        return [_make_probe_result(q["id"], "normal") for q in questions]

    prober.probe_account = mock_probe_account  # type: ignore[method-assign]
    manual_summary = await scheduler.probe_single_account(102, trigger_type="manual")
    assert manual_summary.overall_status == "normal"

    await db.close()


# ======================================================================
# 5. API Endpoints, Validation, Dashboard Filter & Idempotent SQLite Migration
# ======================================================================
def test_api_proxies_settings_quota_guard_release_dashboard_filter_and_migration(tmp_path: Path) -> None:
    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc)
    # Account 1 uses proxy 10; Account 2 uses proxy None; add Account 3 using proxy 10 and Account 4 using proxy 12
    fake.accounts[1]["proxy_id"] = 10
    fake.accounts[1]["extra"].update(
        {
            "codex_5h_used_percent": 90,
            "codex_5h_reset_after_seconds": 3600,
            "codex_usage_updated_at": to_iso(now),
        }
    )
    fake.accounts[3] = {
        **copy.deepcopy(fake.accounts[1]),
        "id": 3,
        "name": "acc-3-proxy-10",
        "proxy_id": 10,
        "extra": {},
    }
    fake.accounts[4] = {
        **copy.deepcopy(fake.accounts[1]),
        "id": 4,
        "name": "acc-4-proxy-12",
        "proxy_id": 12,
        "extra": {},
    }

    app = _build_test_app(tmp_path / "api_data", fake)
    headers = {"Authorization": "Bearer valid-admin-jwt"}

    with TestClient(app) as client:
        # 1. GET /api/proxies requires auth
        assert client.get("/api/proxies").status_code == 401

        r_px = client.get("/api/proxies", headers=headers)
        assert r_px.status_code == 200
        px_body = r_px.json()
        assert px_body["total"] == len(fake.proxies)
        by_pid = {p["id"]: p for p in px_body["items"]}
        assert by_pid[10]["account_count"] == 2  # accounts 1 & 3
        assert by_pid[12]["account_count"] == 1  # account 4
        assert by_pid[9]["account_count"] == 0
        # NEVER expose username or password!
        for p in px_body["items"]:
            assert "username" not in p
            assert "password" not in p

        # 2. GET /api/settings exposes isolation_proxy & quota_guard defaults
        r_set = client.get("/api/settings", headers=headers)
        assert r_set.status_code == 200
        s = r_set.json()
        assert s["isolation_proxy"] == {
            "enabled": False,
            "apply_on_minor_degraded": False,
            "apply_on_quarantine": True,
            "isolation_proxy_ids": [],
            "restore_original_on_release": True,
            "recovery_proxy_ids": [],
            "recovery_max_accounts_per_proxy": 3,
        }
        assert s["auto_schedule"]["unschedulable_probe_mode"] == "slow"
        assert s["auto_schedule"]["unschedulable_interval_min"] == 480
        assert s["quota_guard"]["enabled"] is True
        assert s["quota_guard"]["poll_interval_sec"] == 30
        assert s["quota_guard"]["max_5h_percent"] == 85
        assert s["quota_guard"]["max_7d_percent"] == 92

        # 3. PUT /api/settings validation for isolation_proxy & quota_guard
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"isolation_proxy_ids": [0]}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"isolation_proxy_ids": [-3]}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"isolation_proxy_ids": [True]}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"quota_guard": {"max_5h_percent": 49}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"quota_guard": {"max_5h_percent": 100}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"quota_guard": {"max_7d_percent": 10}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"quota_guard": {"poll_interval_sec": 5}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"quota_guard": {"poll_interval_sec": 301}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"quota_guard": {"exclude_account_ids": [0]}}).status_code == 422

        # Valid PUT deduplicates isolation_proxy_ids & allows max_7d_percent=0 (disabled)
        r_put = client.put(
            "/api/settings",
            headers=headers,
            json={
                "isolation_proxy": {
                    "enabled": True,
                    "isolation_proxy_ids": [9, 12, 9, 13, 12],
                },
                "quota_guard": {
                    "max_5h_percent": 85,
                    "max_7d_percent": 0,
                    "exclude_account_ids": [24, 24],
                },
            },
        )
        assert r_put.status_code == 200
        assert r_put.json()["isolation_proxy"]["isolation_proxy_ids"] == [9, 12, 13]
        assert r_put.json()["quota_guard"]["max_7d_percent"] == 0
        assert r_put.json()["quota_guard"]["exclude_account_ids"] == [24]

        # Restore max_7d_percent=92
        client.put("/api/settings", headers=headers, json={"quota_guard": {"max_7d_percent": 92}})

        # 4. Run QuotaGuard tick -> Account 1 pauses; verify dashboard checker fields, summary & result=quota_paused!
        container = app.state.container
        tick_res = asyncio.run(container.quota_guard.tick())
        assert tick_res["paused"] == 1
        assert fake.accounts[1]["schedulable"] is False

        r_dash = client.get("/api/dashboard", headers=headers)
        assert r_dash.status_code == 200
        dash = r_dash.json()
        assert dash["summary"]["quota_guard_paused_count"] == 1
        acc1 = next(a for a in dash["accounts"] if a["id"] == 1)
        assert acc1["checker"]["quota_guard_paused"] is True
        assert acc1["checker"]["quota_guard_type"] == "5h"
        assert acc1["checker"]["quota_guard_triggered_percent"] == 90.0
        assert acc1["checker"]["quota_guard_paused_at"] is not None
        assert acc1["checker"]["quota_guard_resume_at"] is not None
        assert "5h" in (acc1["checker"]["quota_guard_reason"] or "")
        assert acc1["checker"]["original_proxy_id"] is None
        assert acc1["checker"]["isolation_proxy_applied"] is False

        r_qp = client.get("/api/dashboard?result=quota_paused", headers=headers)
        assert r_qp.status_code == 200
        assert [a["id"] for a in r_qp.json()["accounts"]] == [1]

        # 5. POST /api/accounts/1/quota-guard/release resumes & snoozes!
        r_rel = client.post("/api/accounts/1/quota-guard/release", headers=headers, json={"enable_schedulable": True})
        assert r_rel.status_code == 200
        rel_body = r_rel.json()
        assert rel_body["ok"] is True
        assert rel_body["schedulable_enabled"] is True
        assert rel_body["snooze_until"] is not None
        assert fake.accounts[1]["schedulable"] is True

        # Subsequent tick does NOT immediately re-pause account 1!
        tick_after_rel = asyncio.run(container.quota_guard.tick())
        assert tick_after_rel["paused"] == 0
        assert fake.accounts[1]["schedulable"] is True

        # 6. Manual POST /api/accounts/1/schedulable (True) also clears quota_guard_paused & snoozes!
        container.quota_guard._snooze_until.clear()
        tick_again = asyncio.run(container.quota_guard.tick())
        assert tick_again["paused"] == 1
        assert fake.accounts[1]["schedulable"] is False

        r_sched_on = client.post("/api/accounts/1/schedulable", headers=headers, json={"schedulable": True})
        assert r_sched_on.status_code == 200
        assert fake.accounts[1]["schedulable"] is True
        r_qp_empty = client.get("/api/dashboard?result=quota_paused", headers=headers)
        assert r_qp_empty.json()["accounts"] == []
        assert r_qp_empty.json()["summary"]["quota_guard_paused_count"] == 0

        # Still snoozed so next tick won't fight the admin!
        tick_after_toggle = asyncio.run(container.quota_guard.tick())
        assert tick_after_toggle["paused"] == 0
        assert fake.accounts[1]["schedulable"] is True

        # 7. Dashboard exposes original_proxy_id & isolation_proxy_applied after quarantine
        r_q = client.post("/api/accounts/3/quarantine", headers=headers, json={"reason": "测试隔离代理展示"})
        assert r_q.status_code == 200
        r_dash_iso = client.get("/api/dashboard", headers=headers)
        acc3 = next(a for a in r_dash_iso.json()["accounts"] if a["id"] == 3)
        assert acc3["checker"]["original_proxy_id"] == 10
        assert acc3["checker"]["isolation_proxy_applied"] is True
        assert acc3["proxy_id"] == 9  # least-loaded among [9, 12, 13] (9 had 0, 12 had 1, 13 had 0 -> 9 first)

    # 8. Idempotent SQLite migration on legacy schema missing all 8 new columns
    legacy_db_path = tmp_path / "legacy_schema.db"
    con = sqlite3.connect(str(legacy_db_path))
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
        INSERT INTO account_states (account_id, health_state, mode, updated_at)
        VALUES (42, 'normal', 'auto', '2026-12-01T00:00:00Z');
        """
    )
    con.commit()
    con.close()

    async def _verify_migration() -> None:
        db = Database(legacy_db_path)
        await db.init()
        st = await db.get_account_state(42)
        assert st is not None
        for col in (
            "original_proxy_id",
            "isolation_proxy_applied",
            "quota_guard_paused",
            "quota_guard_type",
            "quota_guard_reason",
            "quota_guard_paused_at",
            "quota_guard_resume_at",
            "quota_guard_triggered_percent",
        ):
            assert col in st
        assert st["isolation_proxy_applied"] == 0
        assert st["quota_guard_paused"] == 0

        updated = await db.update_account_state(
            42,
            original_proxy_id=15,
            isolation_proxy_applied=1,
            quota_guard_paused=1,
            quota_guard_type="5h",
            quota_guard_reason="test",
            quota_guard_paused_at="2026-12-09T10:00:00Z",
            quota_guard_resume_at="2026-12-09T15:01:00Z",
            quota_guard_triggered_percent=87.5,
        )
        assert updated["original_proxy_id"] == 15
        assert updated["isolation_proxy_applied"] == 1
        assert updated["quota_guard_paused"] == 1
        assert updated["quota_guard_triggered_percent"] == 87.5

        all_settings = await db.get_all_settings()
        assert all_settings["isolation_proxy"]["enabled"] is False
        assert all_settings["quota_guard"]["max_5h_percent"] == 85
        await db.close()

        # Second init is strictly idempotent and retains migrated data
        db2 = Database(legacy_db_path)
        await db2.init()
        st2 = await db2.get_account_state(42)
        assert st2 is not None
        assert st2["original_proxy_id"] == 15
        assert st2["quota_guard_triggered_percent"] == 87.5
        await db2.close()

    asyncio.run(_verify_migration())


# ======================================================================
# 6. Paused/Unschedulable Account Low-Frequency & Skip Probe Protection
# ======================================================================
@pytest.mark.asyncio
async def test_unschedulable_probe_mode_slow_skips_recent_probes_after_interval_and_schedules_slow_next_check(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "unsched_slow.db")
    await db.init()
    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc)
    past_due_iso = to_iso(now - timedelta(minutes=5))
    checked_30m_ago = to_iso(now - timedelta(minutes=30))
    checked_485m_ago = to_iso(now - timedelta(minutes=485))

    base_acc = copy.deepcopy(fake.accounts[1])
    base_acc["extra"] = {}
    base_acc["proxy_id"] = None
    fake.accounts = {
        # #201: paused normal account checked 30m ago -> MUST be skipped in slow(480m) mode
        201: {**copy.deepcopy(base_acc), "id": 201, "name": "paused-recent-201", "schedulable": False},
        # #202: paused normal account checked 485m ago -> MUST be probed (>= 480m elapsed)
        202: {**copy.deepcopy(base_acc), "id": 202, "name": "paused-elapsed-202", "schedulable": False},
        # #203: active schedulable=True account checked 30m ago -> MUST be probed normally
        203: {**copy.deepcopy(base_acc), "id": 203, "name": "active-normal-203", "schedulable": True},
    }

    await db.update_account_state(
        201,
        health_state="normal",
        mode="auto",
        last_checked_at=checked_30m_ago,
        next_check_at=past_due_iso,
        cached_account=fake.accounts[201],
    )
    await db.update_account_state(
        202,
        health_state="normal",
        mode="auto",
        last_checked_at=checked_485m_ago,
        next_check_at=past_due_iso,
        cached_account=fake.accounts[202],
    )
    await db.update_account_state(
        203,
        health_state="normal",
        mode="auto",
        last_checked_at=checked_30m_ago,
        next_check_at=past_due_iso,
        cached_account=fake.accounts[203],
    )

    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    spawned: list[tuple[int, str]] = []

    def capture_spawn(account_id: int, *, trigger_type: str, account_hint=None) -> None:
        spawned.append((account_id, trigger_type))

    scheduler._spawn_probe = capture_spawn  # type: ignore[method-assign]

    # Default auto_schedule has unschedulable_probe_mode="slow" and unschedulable_interval_min=480
    await scheduler._tick()
    spawned_map = dict(spawned)
    assert 201 not in spawned_map  # paused + checked 30m ago -> skipped!
    assert spawned_map[202] == "scheduled"  # paused + >= 480m elapsed -> probed!
    assert spawned_map[203] == "scheduled"  # active schedulable=True -> probed!

    # Once #201 reaches >= 480m since last_checked_at, scheduler probes it too!
    spawned.clear()
    await db.update_account_state(201, last_checked_at=checked_485m_ago, next_check_at=past_due_iso)
    await scheduler._tick()
    assert dict(spawned)[201] == "scheduled"

    # State machine Branch C: normal / error / rate_limited on schedulable=False in slow(480m) schedules >= 480m ahead
    t_run = datetime(2026, 12, 10, 12, 0, tzinfo=timezone.utc)
    for status_name, http_code in (("normal", 200), ("error", 500), ("rate_limited", 429)):
        await sm.process_probe_run(
            account=fake.accounts[202],
            results=[_make_probe_result("q_ciallo", status_name, http_status=http_code)],
            now=t_run,
        )
        st_after = await db.get_account_state(202)
        assert st_after is not None
        nxt = parse_iso(st_after["next_check_at"])
        assert nxt is not None
        delta_sec = (nxt - t_run).total_seconds()
        assert 480 * 60 * 0.85 - 1 <= delta_sec <= 480 * 60 * 1.50 + 1, (
            f"unexpected slow delta for {status_name}: {delta_sec}"
        )

    # Branch C: upstream_503 rapid retry on schedulable=False MUST NOT be slowed down (keeps jittered ~10m retry)!
    await db.update_account_state(202, health_state="normal", consecutive_503=0)
    await sm.process_probe_run(
        account=fake.accounts[202],
        results=[_make_probe_result("q_ciallo", "upstream_503", http_status=503)],
        now=t_run,
    )
    st_503 = await db.get_account_state(202)
    assert st_503 is not None
    assert st_503["health_state"] == "upstream_503"
    nxt_503 = parse_iso(st_503["next_check_at"])
    assert nxt_503 is not None
    assert 10 * 60 * 0.8 - 1 <= (nxt_503 - t_run).total_seconds() <= 10 * 60 * 1.8 + 1

    # Branch C: active schedulable=True account still schedules normal 20-30m interval!
    await sm.process_probe_run(
        account=fake.accounts[203],
        results=[_make_probe_result("q_ciallo", "normal", http_status=200)],
        now=t_run,
    )
    st_active = await db.get_account_state(203)
    assert st_active is not None
    nxt_active = parse_iso(st_active["next_check_at"])
    assert nxt_active is not None
    assert 20 * 60 <= (nxt_active - t_run).total_seconds() <= 30 * 60

    # Manual probe (立即检测) on recently checked paused account STILL works immediately!
    await db.update_account_state(201, last_checked_at=checked_30m_ago)

    async def mock_probe_account(account_id, questions, request_config, **kwargs):
        return [_make_probe_result(q["id"], "normal") for q in questions]

    prober.probe_account = mock_probe_account  # type: ignore[method-assign]
    manual_res = await scheduler.probe_single_account(201, trigger_type="manual")
    assert manual_res.overall_status == "normal"

    await db.close()


@pytest.mark.asyncio
async def test_unschedulable_probe_mode_skip_skips_paused_normal_but_probes_active_and_isolated_retests(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "unsched_skip.db")
    await db.init()
    await db.update_settings({"auto_schedule": {"unschedulable_probe_mode": "skip"}})

    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc)
    past_due_iso = to_iso(now - timedelta(minutes=5))
    old_check_iso = to_iso(now - timedelta(hours=24))

    base_acc = copy.deepcopy(fake.accounts[1])
    base_acc["extra"] = {}
    base_acc["proxy_id"] = None
    fake.accounts = {
        # #301: paused normal account (even checked 24h ago) -> MUST skip!
        301: {**copy.deepcopy(base_acc), "id": 301, "name": "paused-normal-301", "schedulable": False},
        # #302: paused unknown account (never checked) -> MUST skip!
        302: {**copy.deepcopy(base_acc), "id": 302, "name": "paused-unknown-302", "schedulable": False},
        # #303: active schedulable=True normal account -> MUST probe!
        303: {**copy.deepcopy(base_acc), "id": 303, "name": "active-303", "schedulable": True},
        # #304: minor_degraded waiting due (schedulable=False) -> MUST probe (minor_retest)!
        304: {**copy.deepcopy(base_acc), "id": 304, "name": "minor-304", "schedulable": False},
        # #305: quarantined due (schedulable=False) -> MUST probe (retest)!
        305: {**copy.deepcopy(base_acc), "id": 305, "name": "quarantined-305", "schedulable": False},
        # #306: recovering due (schedulable=False) -> MUST probe (retest)!
        306: {**copy.deepcopy(base_acc), "id": 306, "name": "recovering-306", "schedulable": False},
    }

    await db.update_account_state(301, health_state="normal", mode="auto", last_checked_at=old_check_iso, next_check_at=past_due_iso)
    await db.update_account_state(302, health_state="unknown", mode="auto", last_checked_at=None, next_check_at=past_due_iso)
    await db.update_account_state(303, health_state="normal", mode="auto", last_checked_at=old_check_iso, next_check_at=past_due_iso)
    await db.update_account_state(
        304,
        health_state="minor_degraded",
        mode="auto",
        minor_retest_status="waiting",
        minor_retest_at=past_due_iso,
        next_check_at=past_due_iso,
    )
    await db.update_account_state(
        305,
        health_state="quarantined",
        mode="auto",
        quarantine_until=past_due_iso,
        next_check_at=past_due_iso,
    )
    await db.update_account_state(
        306,
        health_state="recovering",
        mode="auto",
        next_check_at=past_due_iso,
    )

    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    spawned: list[tuple[int, str]] = []

    def capture_spawn(account_id: int, *, trigger_type: str, account_hint=None) -> None:
        spawned.append((account_id, trigger_type))

    scheduler._spawn_probe = capture_spawn  # type: ignore[method-assign]

    await scheduler._tick()
    spawned_map = dict(spawned)
    assert 301 not in spawned_map
    assert 302 not in spawned_map
    assert spawned_map[303] == "scheduled"
    assert spawned_map[304] == "minor_retest"
    assert spawned_map[305] == "retest"
    assert spawned_map[306] == "retest"

    # Switching to "normal" mode probes paused #301 and #302 again!
    spawned.clear()
    await db.update_settings({"auto_schedule": {"unschedulable_probe_mode": "normal"}})
    await scheduler._tick()
    assert {aid for aid, _ in spawned} == {301, 302, 303, 304, 305, 306}

    # Explicit manual probe STILL works even in "skip" mode!
    await db.update_settings({"auto_schedule": {"unschedulable_probe_mode": "skip"}})

    async def mock_probe_account(account_id, questions, request_config, **kwargs):
        return [_make_probe_result(q["id"], "normal") for q in questions]

    prober.probe_account = mock_probe_account  # type: ignore[method-assign]
    manual_res = await scheduler.probe_single_account(301, trigger_type="manual")
    assert manual_res.overall_status == "normal"

    await db.close()


def test_api_settings_unschedulable_validation_and_reschedule_all_interval_refresh(tmp_path: Path) -> None:
    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc).replace(microsecond=0)
    fake.accounts[1]["schedulable"] = True
    fake.accounts[2]["schedulable"] = False
    fake.accounts[3] = {**copy.deepcopy(fake.accounts[1]), "id": 3, "name": "quarantined-3", "schedulable": False}

    app = _build_test_app(tmp_path / "unsched_api", fake)
    headers = {"Authorization": "Bearer valid-admin-jwt"}

    with TestClient(app) as client:
        # 1. Invalid unschedulable_probe_mode & unschedulable_interval_min -> HTTP 422
        assert client.put("/api/settings", headers=headers, json={"auto_schedule": {"unschedulable_probe_mode": "fast"}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"auto_schedule": {"unschedulable_probe_mode": 123}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"auto_schedule": {"unschedulable_interval_min": 59}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"auto_schedule": {"unschedulable_interval_min": 2881}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"auto_schedule": {"unschedulable_interval_min": True}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"auto_schedule": {"unschedulable_interval_min": 480.5}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"auto_schedule": {"unschedulable_interval_min": "abc"}}).status_code == 422

        # 2. Valid updates persist cleanly
        r_ok1 = client.put(
            "/api/settings",
            headers=headers,
            json={"auto_schedule": {"unschedulable_probe_mode": "skip", "unschedulable_interval_min": 720}},
        )
        assert r_ok1.status_code == 200
        assert r_ok1.json()["auto_schedule"]["unschedulable_probe_mode"] == "skip"
        assert r_ok1.json()["auto_schedule"]["unschedulable_interval_min"] == 720

        r_ok2 = client.put(
            "/api/settings",
            headers=headers,
            json={"auto_schedule": {"unschedulable_probe_mode": "slow", "unschedulable_interval_min": 480}},
        )
        assert r_ok2.status_code == 200
        assert r_ok2.json()["auto_schedule"]["unschedulable_probe_mode"] == "slow"
        assert r_ok2.json()["auto_schedule"]["unschedulable_interval_min"] == 480

        # 3. Verify reschedule_all refreshes normal accounts when increasing 20-30m -> 90-180m
        #    while preserving paused slow (~480m) & quarantined (5d) timers!
        container = app.state.container
        last_10m_ago = now - timedelta(minutes=10)
        q_until = now + timedelta(days=5)

        async def _seed_states() -> None:
            await container.db.update_account_state(
                1,
                health_state="normal",
                mode="auto",
                last_checked_at=to_iso(last_10m_ago),
                next_check_at=to_iso(last_10m_ago + timedelta(minutes=25)),
                cached_account=fake.accounts[1],
            )
            await container.db.update_account_state(
                2,
                health_state="normal",
                mode="auto",
                last_checked_at=to_iso(last_10m_ago),
                next_check_at=to_iso(last_10m_ago + timedelta(minutes=25)),
                cached_account=fake.accounts[2],
            )
            await container.db.update_account_state(
                3,
                health_state="quarantined",
                mode="auto",
                quarantine_until=to_iso(q_until),
                next_check_at=to_iso(q_until),
                cached_account=fake.accounts[3],
            )

        asyncio.run(_seed_states())

        # Change default interval 20-30m -> 90-180m via PUT /api/settings
        r_inc = client.put(
            "/api/settings",
            headers=headers,
            json={"auto_schedule": {"min_interval_min": 90, "max_interval_min": 180}},
        )
        assert r_inc.status_code == 200

        st1 = asyncio.run(container.db.get_account_state(1))
        st2 = asyncio.run(container.db.get_account_state(2))
        st3 = asyncio.run(container.db.get_account_state(3))
        assert st1 is not None and st2 is not None and st3 is not None

        nxt1 = parse_iso(st1["next_check_at"])
        nxt2 = parse_iso(st2["next_check_at"])
        nxt3 = parse_iso(st3["next_check_at"])
        assert nxt1 is not None and nxt2 is not None and nxt3 is not None

        # Active account #1 refreshed into [last_chk + 90m, last_chk + 180m]!
        assert 90 * 60 - 2 <= (nxt1 - last_10m_ago).total_seconds() <= 180 * 60 + 2
        # Paused account #2 refreshed into wide slow [last_chk + 408m, last_chk + 720m], NOT clamped to 180m!
        assert 480 * 60 * 0.85 - 2 <= (nxt2 - last_10m_ago).total_seconds() <= 480 * 60 * 1.50 + 2
        # Quarantined account #3 untouched!
        assert nxt3 == q_until


# ======================================================================
# 7. Automatic Recovery Proxy Switching (recovery_proxy_ids)
# ======================================================================
@pytest.mark.asyncio
async def test_recovery_proxy_legacy_manual_probe_escapes_isolation_proxy(tmp_path: Path) -> None:
    """Case 1: Legacy quarantined account (original_proxy_id=None, isolation_proxy_applied=0, on PID=12)
    passes manual probe ('立即检测') -> releases to normal AND automatically switches proxy 12 -> 27."""
    db = Database(tmp_path / "rec_manual_probe.db")
    await db.init()
    fake = FakeSub2APIClient()
    fake.proxies.append(
        {"id": 27, "name": "优-复出01", "protocol": "http", "host": "10.0.0.27", "port": 8080, "status": "active"}
    )
    fake.accounts[1]["proxy_id"] = 12
    fake.accounts[1]["schedulable"] = False
    fake.accounts[1]["group_ids"] = [100]
    fake.accounts[1]["groups"] = [{"id": 100, "name": "降智隔离"}]

    await db.update_settings(
        {
            "isolation_proxy": {
                "enabled": True,
                "apply_on_minor_degraded": True,
                "apply_on_quarantine": True,
                "isolation_proxy_ids": [9, 12, 13],
                "restore_original_on_release": True,
                "recovery_proxy_ids": [27],
                "recovery_max_accounts_per_proxy": 3,
            }
        }
    )

    # Seed legacy quarantined account with original_proxy_id=None and isolation_proxy_applied=0
    await db.update_account_state(
        1,
        health_state="quarantined",
        mode="auto",
        original_group_ids=[2, 3],
        original_proxy_id=None,
        isolation_proxy_applied=0,
        degraded_group_id=100,
        quarantine_started_at=to_iso(datetime.now(timezone.utc) - timedelta(days=5)),
        quarantine_until=to_iso(datetime.now(timezone.utc) + timedelta(days=1)),
        cached_account=fake.accounts[1],
    )

    prober = AccountProber(fake)

    async def mock_probe_normal(account_id, questions, request_config, **kwargs):
        return [_make_probe_result(q["id"], "normal") for q in questions]

    prober.probe_account = mock_probe_normal  # type: ignore[method-assign]

    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    summary = await scheduler.probe_single_account(1, trigger_type="manual")
    assert summary.overall_status == "normal"
    assert summary.health_state == "normal"

    st_after = await db.get_account_state(1)
    assert st_after is not None
    assert st_after["health_state"] == "normal"
    assert st_after["original_proxy_id"] is None
    assert st_after["isolation_proxy_applied"] == 0
    assert fake.accounts[1]["proxy_id"] == 27
    assert fake.accounts[1]["group_ids"] == [2, 3]
    assert fake.accounts[1]["schedulable"] is True

    logs = await db.get_logs(category="proxy_isolation", account_id=1)
    assert logs["total"] == 1
    assert "#12 -> 复出好代理 #27" in logs["items"][0]["message"]
    assert logs["items"][0]["level"] == "INFO"

    await db.close()


@pytest.mark.asyncio
async def test_recovery_proxy_paths_original_in_iso_valid_original_deleted_original_and_empty_pool(
    tmp_path: Path,
) -> None:
    """Cases 2 & 3 + deleted original fallthrough, minor_degraded/manual_hold release, and empty pool warning."""
    db = Database(tmp_path / "rec_paths.db")
    await db.init()
    fake = FakeSub2APIClient()
    fake.proxies.extend(
        [
            {"id": 26, "name": "优-主力26", "protocol": "http", "host": "10.0.0.26", "port": 8080, "status": "active"},
            {"id": 27, "name": "优-复出27", "protocol": "http", "host": "10.0.0.27", "port": 8080, "status": "active"},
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
                "recovery_proxy_ids": [12, 27],  # 12 is in iso_set and MUST be filtered out!
                "recovery_max_accounts_per_proxy": 3,
            }
        }
    )

    sm = AccountStateMachine(db, fake, Notifier())
    t0 = datetime(2026, 12, 12, 10, 0, tzinfo=timezone.utc)

    # Case 2: Account whose original_proxy_id=12 (itself in isolation_proxy_ids=[9, 12, 13]) recovers -> switches to 27!
    fake.accounts[1]["proxy_id"] = 12
    fake.accounts[1]["schedulable"] = False
    await db.update_account_state(
        1,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=12,
        isolation_proxy_applied=1,
        cached_account=fake.accounts[1],
    )
    st_rel1 = await sm.manual_release(1, now=t0)
    assert st_rel1["health_state"] == "normal"
    assert fake.accounts[1]["proxy_id"] == 27

    # Case 3: Account whose original_proxy_id=26 (valid active non-isolation proxy) recovers -> restores 26 over 27!
    fake.accounts[1]["proxy_id"] = 12
    fake.accounts[1]["schedulable"] = False
    await db.update_account_state(
        1,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=26,
        isolation_proxy_applied=1,
        cached_account=fake.accounts[1],
    )
    st_rel2 = await sm.manual_release(1, now=t0 + timedelta(minutes=5))
    assert st_rel2["health_state"] == "normal"
    assert fake.accounts[1]["proxy_id"] == 26
    logs_p1 = await db.get_logs(category="proxy_isolation", account_id=1, limit=1)
    assert "恢复原代理 #26" in logs_p1["items"][0]["message"]

    # Bonus: Deleted original_proxy_id=999 falls through to Path 2 -> escapes 12 -> 27!
    fake.accounts[1]["proxy_id"] = 12
    fake.accounts[1]["schedulable"] = False
    await db.update_account_state(
        1,
        health_state="minor_degraded",
        original_group_ids=[2, 3],
        original_proxy_id=999,
        isolation_proxy_applied=1,
        minor_retest_status="waiting",
        cached_account=fake.accounts[1],
    )
    st_rel3 = await sm.manual_release(1, now=t0 + timedelta(minutes=10))
    assert st_rel3["health_state"] == "normal"
    assert fake.accounts[1]["proxy_id"] == 27

    # Bonus: manual_hold account on PID=13 with no original_proxy_id -> manual_release escapes 13 -> 27!
    fake.accounts[1]["proxy_id"] = 13
    fake.accounts[1]["schedulable"] = False
    await db.update_account_state(
        1,
        health_state="manual_hold",
        original_group_ids=[2, 3],
        original_proxy_id=None,
        isolation_proxy_applied=0,
        cached_account=fake.accounts[1],
    )
    st_rel4 = await sm.manual_release(1, now=t0 + timedelta(minutes=15))
    assert st_rel4["health_state"] == "normal"
    assert fake.accounts[1]["proxy_id"] == 27

    # Path 3: When recovery_proxy_ids is empty and account has no valid orig_pid on PID=9 -> WARNING logged!
    await db.update_settings({"isolation_proxy": {"recovery_proxy_ids": []}})
    fake.accounts[1]["proxy_id"] = 9
    fake.accounts[1]["schedulable"] = False
    await db.update_account_state(
        1,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=None,
        isolation_proxy_applied=0,
        cached_account=fake.accounts[1],
    )
    st_rel5 = await sm.manual_release(1, now=t0 + timedelta(minutes=20))
    assert st_rel5["health_state"] == "normal"
    assert fake.accounts[1]["proxy_id"] == 9
    warn_logs = await db.get_logs(level="WARNING", category="proxy_isolation", account_id=1, limit=1)
    assert "未配置复出好代理池" in warn_logs["items"][0]["message"]
    assert "#9" in warn_logs["items"][0]["message"]

    await db.close()


@pytest.mark.asyncio
async def test_recovery_proxy_load_balancing_respects_max_cap_and_warns_when_all_full(tmp_path: Path) -> None:
    """Case 4: recovery_proxy_ids=[27, 28], max_cap=3; 27 has 3 accounts while 28 has 1 -> picks 28!
    Also verifies full-pool fallback picks lightest proxy and logs a WARNING."""
    db = Database(tmp_path / "rec_lb.db")
    await db.init()
    fake = FakeSub2APIClient()
    fake.proxies.extend(
        [
            {"id": 27, "name": "优-复出27", "protocol": "http", "host": "10.0.0.27", "port": 8080, "status": "active"},
            {"id": 28, "name": "优-复出28", "protocol": "http", "host": "10.0.0.28", "port": 8080, "status": "active"},
            {"id": 29, "name": "优-停用29", "protocol": "http", "host": "10.0.0.29", "port": 8080, "status": "disabled"},
        ]
    )

    base = copy.deepcopy(fake.accounts[1])
    # Put 3 accounts on proxy 27 (>= max_cap=3) and 1 account on proxy 28 (< max_cap=3)
    for aid in (101, 102, 103):
        fake.accounts[aid] = {**copy.deepcopy(base), "id": aid, "name": f"on-27-{aid}", "proxy_id": 27}
    fake.accounts[104] = {**copy.deepcopy(base), "id": 104, "name": "on-28-104", "proxy_id": 28}

    # Account 1 is quarantined on isolation proxy 12
    fake.accounts[1]["proxy_id"] = 12
    fake.accounts[1]["schedulable"] = False

    await db.update_settings(
        {
            "isolation_proxy": {
                "enabled": True,
                "isolation_proxy_ids": [9, 12, 13],
                "restore_original_on_release": True,
                "recovery_proxy_ids": [29, 27, 28],  # 29 disabled -> skipped; 27 at cap -> 28 wins!
                "recovery_max_accounts_per_proxy": 3,
            }
        }
    )

    await db.update_account_state(
        1,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=None,
        isolation_proxy_applied=0,
        cached_account=fake.accounts[1],
    )

    sm = AccountStateMachine(db, fake, Notifier())
    t0 = datetime(2026, 12, 12, 11, 0, tzinfo=timezone.utc)
    st1 = await sm.manual_release(1, now=t0)
    assert st1["health_state"] == "normal"
    assert fake.accounts[1]["proxy_id"] == 28

    # Now make BOTH configured recovery proxies 27 (4 accounts) and 28 (3 accounts) >= max_cap=3:
    # First, because clean non-quarantine proxies 10 & 15 still have load < 3, spillover MUST pick underloaded 10!
    fake.accounts[105] = {**copy.deepcopy(base), "id": 105, "name": "on-27-105", "proxy_id": 27}
    fake.accounts[106] = {**copy.deepcopy(base), "id": 106, "name": "on-28-106", "proxy_id": 28}
    # Proxy 27 now has 4 accounts (101,102,103,105); Proxy 28 has 3 accounts (1,104,106); Proxy 10 & 15 have 0!
    fake.accounts[2]["proxy_id"] = 12
    fake.accounts[2]["schedulable"] = False
    await db.update_account_state(
        2,
        health_state="recovering",
        original_group_ids=[],
        original_proxy_id=None,
        isolation_proxy_applied=0,
        cached_account=fake.accounts[2],
    )

    st2 = await sm.manual_release(2, now=t0 + timedelta(minutes=5))
    assert st2["health_state"] == "normal"
    assert fake.accounts[2]["proxy_id"] == 10  # Spilled over to underloaded clean proxy 10 instead of overloading 28!

    # Now fill EVERY remaining clean proxy (10 -> 4 accounts, 15 -> 4 accounts) so ENTIRE clean pool is >= max_cap=3:
    # Account 3 recovering from PID=12 MUST STILL escape toxic proxy to single lightest healthy clean proxy (28, load=3)
    # AND log a clear WARNING!
    for aid in (107, 108, 109):
        fake.accounts[aid] = {**copy.deepcopy(base), "id": aid, "name": f"on-10-{aid}", "proxy_id": 10}
    for aid in (110, 111, 112, 113):
        fake.accounts[aid] = {**copy.deepcopy(base), "id": aid, "name": f"on-15-{aid}", "proxy_id": 15}
    fake.accounts[3] = {**copy.deepcopy(base), "id": 3, "name": "recover-full-3", "proxy_id": 12, "schedulable": False}
    await db.update_account_state(
        3,
        health_state="recovering",
        original_group_ids=[],
        original_proxy_id=None,
        isolation_proxy_applied=0,
        cached_account=fake.accounts[3],
    )

    st3 = await sm.manual_release(3, now=t0 + timedelta(minutes=10))
    assert st3["health_state"] == "normal"
    assert fake.accounts[3]["proxy_id"] == 28
    warn_logs = await db.get_logs(level="WARNING", category="proxy_isolation", account_id=3, limit=1)
    assert warn_logs["total"] == 1
    assert "复出好代理池均已达单代理上限" in warn_logs["items"][0]["message"]
    assert "#28" in warn_logs["items"][0]["message"]

    await db.close()


def test_api_settings_validates_recovery_proxy_ids_and_max_accounts_per_proxy(tmp_path: Path) -> None:
    """Case 5: PUT /api/settings validates recovery_proxy_ids & recovery_max_accounts_per_proxy (1..20)."""
    fake = FakeSub2APIClient()
    app = _build_test_app(tmp_path / "rec_api_val", fake)
    headers = {"Authorization": "Bearer valid-admin-jwt"}

    with TestClient(app) as client:
        # Invalid recovery_proxy_ids -> 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_proxy_ids": [0]}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_proxy_ids": [-5]}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_proxy_ids": [True]}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_proxy_ids": [27.5]}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_proxy_ids": "27"}}).status_code == 422

        # Invalid recovery_max_accounts_per_proxy (must be int in 1..20) -> 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_max_accounts_per_proxy": 0}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_max_accounts_per_proxy": -1}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_max_accounts_per_proxy": 21}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_max_accounts_per_proxy": True}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_max_accounts_per_proxy": 3.5}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_max_accounts_per_proxy": "abc"}}).status_code == 422

        # Valid PUT deduplicates recovery_proxy_ids and persists recovery_max_accounts_per_proxy
        r_ok = client.put(
            "/api/settings",
            headers=headers,
            json={
                "isolation_proxy": {
                    "enabled": True,
                    "isolation_proxy_ids": [9, 12, 13],
                    "recovery_proxy_ids": [27, 28, 27, 30],
                    "recovery_max_accounts_per_proxy": 5,
                }
            },
        )
        assert r_ok.status_code == 200
        iso = r_ok.json()["isolation_proxy"]
        assert iso["recovery_proxy_ids"] == [27, 28, 30]
        assert iso["recovery_max_accounts_per_proxy"] == 5

        # Boundary values 1 and 20 both succeed
        r_min = client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_max_accounts_per_proxy": 1}})
        assert r_min.status_code == 200
        assert r_min.json()["isolation_proxy"]["recovery_max_accounts_per_proxy"] == 1

        r_max = client.put("/api/settings", headers=headers, json={"isolation_proxy": {"recovery_max_accounts_per_proxy": 20}})
        assert r_max.status_code == 200
        assert r_max.json()["isolation_proxy"]["recovery_max_accounts_per_proxy"] == 20

        # GET /api/settings reflects persisted values
        r_get = client.get("/api/settings", headers=headers)
        assert r_get.status_code == 200
        assert r_get.json()["isolation_proxy"]["recovery_proxy_ids"] == [27, 28, 30]
        assert r_get.json()["isolation_proxy"]["recovery_max_accounts_per_proxy"] == 20
