from __future__ import annotations

import copy
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

import pytest
from fastapi.testclient import TestClient

from app.config import AppConfig
from app.database import DEFAULT_SETTINGS, Database
from app.keepalive import (
    build_keepalive_input_messages,
    is_keepalive_due,
    is_within_keepalive_window,
    pick_keepalive_prompt,
    trim_keepalive_history,
)
from app.main import create_app
from app.notifier import Notifier
from app.passive_degraded import (
    classify_codex_model,
    evaluate_codex_passive_signal,
    extract_codex_body_signals,
)
from app.prober import AccountProber, parse_codex_sse_lines_with_meta
from app.quota_guard import evaluate_high_usage_skip, evaluate_probe_quota_guard
from app.scheduler import ProbeScheduler
from app.state_machine import AccountStateMachine
from app.utils import parse_iso, to_iso
from tests.conftest import FakeSub2APIClient


# ======================================================================
# 1. Passive Codex Degradation Classifier & SSE Signal Extraction
# ======================================================================
def test_classify_codex_model_zero_false_positives() -> None:
    assert classify_codex_model("gpt-6.3-astra") == "astra"
    assert classify_codex_model("openai/gpt-6.2-astra:high") == "astra"
    assert classify_codex_model("gpt-6.3-astra-fast") == "astra"
    assert classify_codex_model("gpt-6.2-sol") == "sol"
    assert classify_codex_model("gpt-6.1-sol") == "sol"

    # Excluded families: NEVER passively judged
    for model in (
        "",
        "gpt-6-luna",
        "gpt-5.6-luna",
        "gpt-6.3-astra-mini",
        "gpt-6.2-sol-nano",
        "gpt-5.4-spark",
        "gpt-image-1",
        "gpt-realtime-preview",
        "gpt-5.4",
    ):
        assert classify_codex_model(model) == "not_applicable", model


def test_evaluate_codex_passive_signal_invariants() -> None:
    # 1. Healthy Astra HTTP: safety-buffering-enabled: true
    obs_ok = evaluate_codex_passive_signal(
        model="gpt-6.3-astra",
        headers={
            "x-request-id": "req_123",
            "x-codex-safety-buffering-enabled": "true",
            "x-codex-safety-buffering-faster-model": "gpt-6-luna",
        },
        observed_top_p=1.0,
    )
    assert obs_ok is not None
    assert obs_ok["degraded"] is False
    assert obs_ok["reason"] == "safety_buffering_enabled"
    assert obs_ok["safety_buffering_faster_model"] == "gpt-6-luna"

    # 2. Degraded Astra HTTP: missing safety-buffering header + top_p=0.98 (double signal)
    obs_deg_both = evaluate_codex_passive_signal(
        model="gpt-6.3-astra",
        headers={"x-request-id": "req_124", "x-codex-plan-type": "plus"},
        observed_top_p=0.98,
        response_model="gpt-6.3-astra",
    )
    assert obs_deg_both is not None
    assert obs_deg_both["degraded"] is True
    assert obs_deg_both["reason"] == "safety_buffering_absent_and_top_p_098"

    # 3. Conservative veto: upstream HTTP headers present, safety-buffering absent, BUT top_p == 1.0 -> None (both Astra and Sol!)
    assert (
        evaluate_codex_passive_signal(
            model="gpt-6.3-astra",
            headers={"cf-ray": "cf_125", "x-request-id": "req_125"},
            observed_top_p=1.0,
        )
        is None
    )
    assert (
        evaluate_codex_passive_signal(
            model="gpt-6.2-sol",
            headers={"cf-ray": "cf_126", "x-request-id": "req_126"},
            observed_top_p=1.0,
        )
        is None
    )

    # 4. Sol NEVER uses top_p=0.98 standalone when HTTP headers missing, bare x-request-id only, or on WebSocket
    assert (
        evaluate_codex_passive_signal(
            model="gpt-6.1-sol",
            headers={"x-codex-transport": "ws-reused"},
            observed_top_p=0.98,
        )
        is None
    )
    assert (
        evaluate_codex_passive_signal(
            model="gpt-6.1-sol",
            headers={"x-request-id": "proxy-only-req-id"},
            observed_top_p=0.98,
        )
        is None
    )
    assert (
        evaluate_codex_passive_signal(
            model="gpt-6.1-sol",
            headers={},
            observed_top_p=0.98,
        )
        is None
    )
    # Sol WITH upstream HTTP headers (cf-ray + x-request-id OR x-codex-*) and missing safety-buffering -> degraded
    obs_sol_deg = evaluate_codex_passive_signal(
        model="gpt-6.1-sol",
        headers={"cf-ray": "abc123", "x-codex-primary-used-percent": "12"},
        observed_top_p=0.98,
    )
    assert obs_sol_deg is not None
    assert obs_sol_deg["degraded"] is True
    assert obs_sol_deg["reason"] == "safety_buffering_absent"

    obs_sol_cf_req = evaluate_codex_passive_signal(
        model="gpt-6.1-sol",
        headers={"cf-ray": "abc123", "x-request-id": "req_live_1"},
        observed_top_p=0.98,
    )
    assert obs_sol_cf_req is not None
    assert obs_sol_cf_req["degraded"] is True
    assert obs_sol_cf_req["reason"] == "safety_buffering_absent"

    # 5. Astra on WS uses Signal 2 (top_p) ONLY when caller did NOT specify top_p
    obs_ws_deg = evaluate_codex_passive_signal(
        model="gpt-6.3-astra",
        headers={"x-codex-transport": "ws-new"},
        observed_top_p=0.98,
        request_specified_top_p=False,
    )
    assert obs_ws_deg is not None
    assert obs_ws_deg["degraded"] is True
    assert obs_ws_deg["reason"] == "top_p_098"

    assert (
        evaluate_codex_passive_signal(
            model="gpt-6.3-astra",
            headers={"x-codex-transport": "ws-new"},
            observed_top_p=0.98,
            request_specified_top_p=True,
        )
        is None
    )

    # 6. Direct luna model -> always None
    assert (
        evaluate_codex_passive_signal(
            model="gpt-6-luna",
            headers={"x-request-id": "req_127"},
            observed_top_p=0.98,
        )
        is None
    )


def test_parse_codex_sse_lines_with_meta_and_body_signals() -> None:
    sse_lines = [
        "event: response.created",
        'data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-6.3-astra","top_p":0.98}}',
        "",
        "event: response.output_text.delta",
        'data: {"type":"response.output_text.delta","delta":"Ciallo～(∠・ω< )⌒★"}',
        "",
        "data: [DONE]",
    ]
    text, err, top_p, resp_model = parse_codex_sse_lines_with_meta(sse_lines)
    assert text == "Ciallo～(∠・ω< )⌒★"
    assert err is None
    assert top_p == pytest.approx(0.98)
    assert resp_model == "gpt-6.3-astra"

    tp2, rm2 = extract_codex_body_signals('{"id":"resp_2","model":"gpt-6.2-astra","top_p":1.0}')
    assert tp2 == pytest.approx(1.0)
    assert rm2 == "gpt-6.2-astra"


@pytest.mark.asyncio
async def test_prober_attaches_passive_signal_and_state_machine_handles_actions(tmp_path: Path) -> None:
    db = Database(tmp_path / "passive_sm.db")
    await db.init()
    fake = FakeSub2APIClient()
    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())

    # Configure passive_degraded action=quarantine with threshold=2
    await db.update_settings(
        {
            "passive_degraded": {
                "enabled": True,
                "detect_on_probes": True,
                "action": "quarantine",
                "consecutive_threshold": 2,
            }
        }
    )

    async def mock_post_degraded_signal(headers, body, timeout, proxy_url):
        # Answer looks normal ("Ciallo～(∠・ω< )⌒★"), but upstream HTTP/SSE emits degraded passive fingerprint!
        return (
            200,
            "Ciallo～(∠・ω< )⌒★",
            None,
            {
                "headers": {"x-request-id": "req_p1", "x-codex-plan-type": "plus"},
                "observed_top_p": 0.98,
                "response_model": "gpt-6.3-astra",
            },
        )

    prober._post_codex_sse = mock_post_degraded_signal  # type: ignore[method-assign]
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    req_cfg = {**copy.deepcopy(DEFAULT_SETTINGS["request_config"]), "openai_oauth_model": "gpt-6.3-astra"}

    # Probe 1: active answer passes, passive signal degraded -> streak=1 (< threshold 2), NOT quarantined yet
    res1 = await prober.probe_account(1, [q_ciallo], req_cfg, account_hint=fake.accounts[1])
    assert len(res1) == 1
    assert res1[0].status == "normal"
    assert res1[0].passive_signal is not None
    assert res1[0].passive_signal["degraded"] is True
    assert res1[0].passive_signal["reason"] == "safety_buffering_absent_and_top_p_098"

    sum1 = await sm.process_probe_run(account=fake.accounts[1], results=res1, trigger_type="scheduled")
    assert sum1.health_state == "normal"
    st1 = await db.get_account_state(1)
    assert st1 is not None and st1["passive_degraded_streak"] == 1
    assert st1["last_passive_signal_status"] == "degraded"

    # Probe 2: second consecutive passive hit -> reaches threshold=2 -> auto-quarantines!
    res2 = await prober.probe_account(1, [q_ciallo], req_cfg, account_hint=fake.accounts[1])
    sum2 = await sm.process_probe_run(account=fake.accounts[1], results=res2, trigger_type="scheduled")
    assert sum2.health_state == "quarantined"
    st2 = await db.get_account_state(1)
    assert st2 is not None and st2["health_state"] == "quarantined"
    assert st2["passive_degraded_streak"] == 0
    assert fake.accounts[1]["schedulable"] is False

    # Further passive signal while already quarantined NEVER extends quarantine_until
    orig_until = st2["quarantine_until"]
    rec_while_q = await sm.record_passive_signal(
        account_id=1,
        observation=res2[0].passive_signal,
        source="keepalive",
        account_hint=fake.accounts[1],
    )
    assert rec_while_q["action_taken"] == "observed_already_isolated"
    st3 = await db.get_account_state(1)
    assert st3 is not None and st3["quarantine_until"] == orig_until

    await db.close()


# ======================================================================
# 2. High-Usage Probe Skip (Threshold, Fresh Snapshot, Retest & Keepalive)
# ======================================================================
def test_high_usage_probe_skip_threshold_and_fresh_snapshot_without_reset() -> None:
    now = datetime(2026, 12, 30, 12, 0, 0, tzinfo=timezone.utc)
    future_2h = to_iso(now + timedelta(hours=2))
    fresh_5m_ago = to_iso(now - timedelta(minutes=5))
    stale_6h_ago = to_iso(now - timedelta(hours=6))

    # 1. Explicit 99% high-usage skip with soft-pause disabled
    settings_99 = {
        "quota_guard": {
            "enabled": False,
            "high_usage_probe_skip_enabled": True,
            "high_usage_skip_5h_percent": 99,
            "high_usage_skip_7d_percent": 99,
            "only_oauth_openai": True,
        }
    }
    acc_98 = {
        "id": 11,
        "platform": "openai",
        "type": "oauth",
        "extra": {"codex_5h_used_percent": 98, "codex_5h_reset_at": future_2h},
    }
    acc_99 = {
        "id": 12,
        "platform": "openai",
        "type": "oauth",
        "extra": {"codex_5h_used_percent": 99, "codex_5h_reset_at": future_2h},
    }
    assert evaluate_probe_quota_guard(acc_98, settings_99, now=now) is None
    g_99 = evaluate_probe_quota_guard(acc_99, settings_99, now=now)
    assert g_99 is not None and g_99["threshold_5h"] == 99.0

    # 2. Fresh usage snapshot WITHOUT reset_at -> safely blocked with bounded 30m synthetic defer
    acc_fresh_no_reset = {
        "id": 13,
        "platform": "openai",
        "type": "oauth",
        "extra": {
            "codex_5h_used_percent": 99,
            "codex_usage_updated_at": fresh_5m_ago,
        },
    }
    g_fresh = evaluate_probe_quota_guard(acc_fresh_no_reset, settings_99, now=now)
    assert g_fresh is not None
    assert g_fresh["reasons"] == ["5h_quota"]
    assert g_fresh["reset_at"] == now + timedelta(minutes=30)

    # 3. Stale usage_updated_at (>5h old) without reset_at -> NEVER blocks!
    acc_stale_no_reset = {
        "id": 14,
        "platform": "openai",
        "type": "oauth",
        "extra": {
            "codex_5h_used_percent": 100,
            "codex_usage_updated_at": stale_6h_ago,
        },
    }
    assert evaluate_probe_quota_guard(acc_stale_no_reset, settings_99, now=now) is None

    # 4. high_usage_defer_retest=False (default) vs True
    assert evaluate_high_usage_skip(acc_99, settings_99, now=now, mode="retest") is None
    settings_retest = copy.deepcopy(settings_99)
    settings_retest["quota_guard"]["high_usage_defer_retest"] = True
    g_retest = evaluate_high_usage_skip(acc_99, settings_retest, now=now, mode="retest")
    assert g_retest is not None and g_retest["reasons"] == ["5h_quota"]


@pytest.mark.asyncio
async def test_scheduler_high_usage_retest_defer_preserves_quarantine_until(tmp_path: Path) -> None:
    db = Database(tmp_path / "retest_defer.db")
    await db.init()
    await db.update_settings(
        {
            "quota_guard": {
                "enabled": True,
                "high_usage_probe_skip_enabled": True,
                "high_usage_skip_5h_percent": 99,
                "high_usage_skip_7d_percent": 99,
                "high_usage_defer_retest": True,
                "resume_buffer_sec": 60,
            }
        }
    )

    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc).replace(microsecond=0)
    past_iso = to_iso(now - timedelta(minutes=5))
    future_reset = now + timedelta(hours=1)
    fake.accounts[1]["schedulable"] = False
    fake.accounts[1]["extra"].update(
        {
            "codex_5h_used_percent": 99,
            "codex_5h_reset_at": to_iso(future_reset),
        }
    )
    await db.update_account_state(
        1,
        health_state="quarantined",
        mode="auto",
        quarantine_until=past_iso,
        next_check_at=past_iso,
        cached_account=fake.accounts[1],
    )

    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)
    spawned: list[int] = []
    scheduler._spawn_probe = lambda account_id, **kw: spawned.append(account_id)  # type: ignore[method-assign]

    await scheduler._tick()
    assert 1 not in spawned
    st = await db.get_account_state(1)
    assert st is not None
    # quarantine_until untouched; next_check_at deferred past reset!
    assert st["quarantine_until"] == past_iso
    nxt = parse_iso(st["next_check_at"])
    assert nxt is not None and nxt >= future_reset + timedelta(seconds=60)
    assert fake.accounts[1]["schedulable"] is False

    await db.close()


# ======================================================================
# 3. Quarantine Keep-Alive Nurturing
# ======================================================================
def test_keepalive_window_cross_midnight_and_history_helpers() -> None:
    # 2026-12-30 07:30 UTC == 15:30 Asia/Shanghai (inside 14:00-18:00)
    in_win = datetime(2026, 12, 30, 7, 30, 0, tzinfo=timezone.utc)
    out_win = datetime(2026, 12, 30, 11, 0, 0, tzinfo=timezone.utc)  # 19:00 Asia/Shanghai
    assert is_within_keepalive_window(in_win, "14:00", "18:00", "Asia/Shanghai") is True
    assert is_within_keepalive_window(out_win, "14:00", "18:00", "Asia/Shanghai") is False

    # Cross-midnight window 22:00-02:00 Asia/Shanghai
    late_night = datetime(2026, 12, 30, 15, 30, 0, tzinfo=timezone.utc)  # 23:30 +08
    early_morn = datetime(2026, 12, 30, 17, 30, 0, tzinfo=timezone.utc)  # 01:30 +08
    noon = datetime(2026, 12, 30, 4, 0, 0, tzinfo=timezone.utc)  # 12:00 +08
    assert is_within_keepalive_window(late_night, "22:00", "02:00", "Asia/Shanghai") is True
    assert is_within_keepalive_window(early_morn, "22:00", "02:00", "Asia/Shanghai") is True
    assert is_within_keepalive_window(noon, "22:00", "02:00", "Asia/Shanghai") is False

    # History trimming & Codex Responses input message format
    hist = [{"role": "user" if i % 2 == 0 else "assistant", "text": f"msg-{i}"} for i in range(10)]
    trimmed = trim_keepalive_history(hist, 4)
    assert len(trimmed) == 4
    assert trimmed[0]["text"] == "msg-6"
    msgs = build_keepalive_input_messages(trimmed, "hello")
    assert len(msgs) == 5
    assert msgs[0]["content"][0]["type"] == "input_text"
    assert msgs[1]["content"][0]["type"] == "output_text"
    assert msgs[-1]["content"][0]["text"] == "hello"

    # Prompt picker avoids repeating last user message
    picked = pick_keepalive_prompt(["hello", "hi"], [{"role": "user", "text": "hello"}])
    assert picked == "hi"


@pytest.mark.asyncio
async def test_quarantine_keepalive_multi_turn_safety_and_passive_signal(tmp_path: Path) -> None:
    db = Database(tmp_path / "keepalive_run.db")
    await db.init()
    await db.update_settings(
        {
            "quarantine_keepalive": {
                "enabled": True,
                "window_start": "00:00",
                "window_end": "00:00",  # 24h active for deterministic test
                "timezone": "Asia/Shanghai",
                "interval_min": 60,
                "max_daily_turns": 2,
                "max_history_messages": 6,
                "prompts": ["hello", "hi"],
                "reasoning_effort": "low",
            },
            "passive_degraded": {
                "enabled": True,
                "detect_on_keepalive": True,
                "action": "quarantine",
                "consecutive_threshold": 1,
            },
        }
    )

    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc).replace(microsecond=0)
    q_until = to_iso(now + timedelta(days=4))
    fake.accounts[1]["schedulable"] = False
    await db.update_account_state(
        1,
        health_state="quarantined",
        mode="auto",
        quarantine_started_at=to_iso(now - timedelta(days=1)),
        quarantine_until=q_until,
        next_check_at=q_until,
        cached_account=fake.accounts[1],
    )

    prober = AccountProber(fake)
    captured_requests: list[tuple[dict[str, str], dict[str, Any]]] = []

    async def mock_post_ka(headers, body, timeout, proxy_url, account_id=None):
        captured_requests.append((dict(headers), copy.deepcopy(body)))
        return (
            200,
            "Hi there! Ready to help.",
            None,
            {
                "headers": {
                    "x-request-id": "req_ka_1",
                    "x-codex-safety-buffering-enabled": "true",
                    "x-codex-safety-buffering-faster-model": "gpt-6-luna",
                },
                "observed_top_p": 1.0,
                "response_model": "gpt-6.2-sol",
            },
        )

    prober._post_codex_sse = mock_post_ka  # type: ignore[method-assign]
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    # Turn 1
    res1 = await scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], now=now)
    assert res1.ok is True
    assert res1.status == "ok"
    assert res1.passive_signal is not None and res1.passive_signal["degraded"] is False

    # Verify strict safety invariants: schedulable stays False, quarantine_until unchanged!
    assert fake.accounts[1]["schedulable"] is False
    assert fake.schedulable_calls == []
    st1 = await db.get_account_state(1)
    assert st1 is not None
    assert st1["health_state"] == "quarantined"
    assert st1["quarantine_until"] == q_until
    assert st1["next_check_at"] == q_until
    assert st1["keepalive_daily_count"] == 1
    assert st1["keepalive_total_count"] == 1
    assert len(st1["keepalive_history"]) == 2
    assert st1["last_passive_signal_status"] == "normal"
    assert st1["last_passive_signal_source"] == "keepalive"
    session_1 = st1["keepalive_session_id"]
    assert session_1

    # Turn 2: reuses same keepalive_session_id AND carries multi-turn history!
    t2 = now + timedelta(hours=2)
    res2 = await scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], now=t2)
    assert res2.ok is True
    assert len(captured_requests) == 2
    hdrs2, body2 = captured_requests[1]
    assert hdrs2["session-id"] == session_1
    assert body2["reasoning"] == {"effort": "low"}
    assert len(body2["input"]) == 3  # previous user + assistant + new user

    # After 2 turns (== max_daily_turns), is_keepalive_due returns False ("daily_cap_reached")
    st2 = await db.get_account_state(1)
    assert st2 is not None and st2["keepalive_daily_count"] == 2
    settings = await db.get_all_settings()
    due_after_cap, reason_cap = is_keepalive_due(fake.accounts[1], st2, settings, now=t2 + timedelta(hours=2))
    assert due_after_cap is False
    assert reason_cap == "daily_cap_reached"

    # Transient 429 during keepalive NEVER extends quarantine_until or touches schedulable
    async def mock_post_429(headers, body, timeout, proxy_url, account_id=None):
        return 429, "", "Too Many Requests"

    prober._post_codex_sse = mock_post_429  # type: ignore[method-assign]
    res_err = await scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], force=True, now=t2)
    assert res_err.ok is False
    assert res_err.status == "rate_limited"
    st_err = await db.get_account_state(1)
    assert st_err is not None and st_err["quarantine_until"] == q_until
    assert st_err["keepalive_last_status"] == "rate_limited"
    assert fake.accounts[1]["schedulable"] is False

    # High-usage account in quarantine -> keepalive skips cleanly without sending request
    fake.accounts[1]["extra"].update(
        {
            "codex_5h_used_percent": 99,
            "codex_5h_reset_at": to_iso(t2 + timedelta(hours=2)),
        }
    )
    res_skip = await scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], force=False, now=t2)
    assert res_skip.ok is False
    assert res_skip.status == "skipped_high_usage"

    await db.close()


# ======================================================================
# 4. End-to-End API Tests (Settings, Passive Ingest, Keepalive Trigger, Dashboard)
# ======================================================================
def test_api_passive_ingest_keepalive_and_settings_validation(tmp_path: Path) -> None:
    fake = FakeSub2APIClient()
    cfg = AppConfig(
        sub2api_base_url="http://mock-sub2api:8080",
        sub2api_admin_api_key="test-admin-key",
        data_dir=tmp_path,
        public_base_path="",
        log_level="WARNING",
    )
    app = create_app(cfg, start_scheduler=False, sub2api_client=fake)
    headers = {"X-API-Key": "test-admin-key"}

    with TestClient(app) as client:
        # 1. GET /api/settings returns new defaults
        r_get = client.get("/api/settings", headers=headers)
        assert r_get.status_code == 200
        s = r_get.json()
        assert s["passive_degraded"]["enabled"] is True
        assert s["passive_degraded"]["action"] == "trigger_probe"
        assert s["quarantine_keepalive"]["enabled"] is False
        assert s["quota_guard"]["high_usage_probe_skip_enabled"] is True
        assert s["quota_guard"]["high_usage_skip_5h_percent"] == 95

        # 2. Validation rejections
        assert (
            client.put("/api/settings", headers=headers, json={"quota_guard": {"high_usage_skip_5h_percent": 40}}).status_code
            == 422
        )
        assert (
            client.put("/api/settings", headers=headers, json={"passive_degraded": {"action": "invalid"}}).status_code
            == 422
        )
        assert (
            client.put("/api/settings", headers=headers, json={"quarantine_keepalive": {"window_start": "25:99"}}).status_code
            == 422
        )

        # 3. Save settings with dedicated ingest_token & action=trigger_probe, threshold=1
        r_put = client.put(
            "/api/settings",
            headers=headers,
            json={
                "quota_guard": {
                    "high_usage_probe_skip_enabled": True,
                    "high_usage_skip_5h_percent": 99,
                    "high_usage_skip_7d_percent": 99,
                    "high_usage_defer_retest": True,
                },
                "passive_degraded": {
                    "enabled": True,
                    "action": "trigger_probe",
                    "consecutive_threshold": 1,
                    "probe_cooldown_min": 15,
                    "ingest_token": "secret-gateway-hook-123",
                },
                "quarantine_keepalive": {
                    "enabled": True,
                    "window_start": "14:00",
                    "window_end": "18:00",
                    "max_daily_turns": 3,
                    "prompts": ["hello", "hi there"],
                },
            },
        )
        assert r_put.status_code == 200
        saved = r_put.json()
        assert saved["quota_guard"]["high_usage_skip_5h_percent"] == 99
        # ingest_token MUST be masked on API responses (never leak plaintext back) while returning
        # has_ingest_token=True, ingest_token="", and ingest_token_masked="secr****-123"
        assert saved["passive_degraded"]["has_ingest_token"] is True
        assert saved["passive_degraded"]["ingest_token"] == ""
        assert saved["passive_degraded"]["ingest_token_masked"] == "secr****-123"
        assert "secret-gateway-hook-123" not in saved["passive_degraded"]["ingest_token_masked"]
        assert saved["quarantine_keepalive"]["enabled"] is True

        # Echoing masked ingest_token OR leaving ingest_token blank on subsequent PUT MUST preserve stored plaintext token!
        r_get_masked = client.get("/api/settings", headers=headers)
        assert r_get_masked.status_code == 200
        assert r_get_masked.json()["passive_degraded"]["ingest_token"] == ""
        assert r_get_masked.json()["passive_degraded"]["ingest_token_masked"] == "secr****-123"
        assert r_get_masked.json()["passive_degraded"]["has_ingest_token"] is True
        r_put_echo = client.put(
            "/api/settings",
            headers=headers,
            json={
                "passive_degraded": {
                    "ingest_token": r_get_masked.json()["passive_degraded"]["ingest_token_masked"],
                    "probe_cooldown_min": 20,
                }
            },
        )
        assert r_put_echo.status_code == 200
        assert r_put_echo.json()["passive_degraded"]["probe_cooldown_min"] == 20
        assert r_put_echo.json()["passive_degraded"]["ingest_token"] == ""
        assert r_put_echo.json()["passive_degraded"]["ingest_token_masked"] == "secr****-123"
        assert r_put_echo.json()["passive_degraded"]["has_ingest_token"] is True

        # 4. Passive ingest rejects unauthorized caller, accepts X-Passive-Token
        payload_deg = {
            "account_id": 1,
            "model": "gpt-6.3-astra",
            "response_headers": {"x-request-id": "req_gw_1"},
            "observed_top_p": 0.98,
            "request_id": "gw-req-001",
            "source": "gateway",
        }
        assert client.post("/api/passive-signals/codex", json=payload_deg).status_code == 401

        # Mock scheduler confirmation probe trigger so we verify it fires without network IO
        triggered_ids: list[int] = []
        state = app.state.container

        async def fake_trigger(aid: int, account_hint: Any = None) -> bool:
            triggered_ids.append(aid)
            return True

        state.scheduler.trigger_passive_confirmation_probe = fake_trigger  # type: ignore[method-assign]

        r_ing = client.post(
            "/api/passive-signals/codex",
            headers={"X-Passive-Token": "secret-gateway-hook-123"},
            json=payload_deg,
        )
        assert r_ing.status_code == 200
        body_ing = r_ing.json()
        assert body_ing["evaluated"] is True
        assert body_ing["degraded"] is True
        assert body_ing["action_taken"] == "trigger_probe"
        assert body_ing["probe_triggered"] is True
        assert triggered_ids == [1]

        # 5. Dashboard exposes passive_degraded fields, summary counts, and filter
        r_dash = client.get("/api/dashboard?result=passive_degraded", headers=headers)
        assert r_dash.status_code == 200
        dash = r_dash.json()
        assert dash["summary"]["passive_degraded_count"] == 1
        assert len(dash["accounts"]) == 1
        acc1 = dash["accounts"][0]
        assert acc1["id"] == 1
        assert acc1["checker"]["passive_degraded_streak"] == 1
        assert acc1["checker"]["last_passive_signal_status"] == "degraded"
        assert acc1["checker"]["last_passive_signal_source"] == "gateway"

        # 6. Manual keepalive endpoint executes cleanly via mocked transport
        async def mock_post_ok(hdrs, body, timeout, proxy_url, account_id=None):
            return (
                200,
                "Hello! All good.",
                None,
                {
                    "headers": {"x-codex-safety-buffering-enabled": "true"},
                    "observed_top_p": 1.0,
                    "response_model": "gpt-6.2-sol",
                },
            )

        state.prober._post_codex_sse = mock_post_ok  # type: ignore[method-assign]
        r_ka = client.post("/api/accounts/1/keepalive", headers=headers, json={"prompt": "hello", "force": True})
        assert r_ka.status_code == 200
        ka_body = r_ka.json()
        assert ka_body["ok"] is True
        assert ka_body["result"]["status"] == "ok"
        assert ka_body["result"]["reply_text"] == "Hello! All good."
        assert ka_body["result"]["passive_signal"]["degraded"] is False

        # Healthy passive signal from keepalive cleared passive_degraded_streak!
        r_dash2 = client.get("/api/dashboard", headers=headers)
        assert r_dash2.status_code == 200
        dash2 = r_dash2.json()
        assert dash2["summary"]["passive_degraded_count"] == 0
        assert dash2["summary"]["keepalive_today_count"] == 1
        acc1_after = next(a for a in dash2["accounts"] if a["id"] == 1)
        assert acc1_after["checker"]["keepalive_daily_count"] == 1
        assert acc1_after["checker"]["keepalive_total_count"] == 1
        assert acc1_after["checker"]["last_passive_signal_status"] == "normal"

        # 7. Non-ASCII configured ingest_token MUST NOT cause hmac.compare_digest TypeError (HTTP 500)
        r_set_unicode = client.put(
            "/api/settings",
            headers=headers,
            json={"passive_degraded": {"ingest_token": "非ASCII-token-测试"}},
        )
        assert r_set_unicode.status_code == 200
        r_non_ascii = client.post(
            "/api/passive-signals/codex",
            headers={"X-Passive-Token": "wrong-ascii-token"},
            json=payload_deg,
        )
        assert r_non_ascii.status_code == 401

        # Restore ASCII ingest_token and verify Authorization: Bearer <ingest_token> also accepted cleanly
        assert (
            client.put(
                "/api/settings",
                headers=headers,
                json={"passive_degraded": {"ingest_token": "secret-gateway-hook-123"}},
            ).status_code
            == 200
        )
        r_bearer = client.post(
            "/api/passive-signals/codex",
            headers={"Authorization": "Bearer secret-gateway-hook-123"},
            json={
                "account_id": 1,
                "model": "gpt-6.3-astra",
                "response_headers": {"x-codex-safety-buffering-enabled": "true"},
                "observed_top_p": 1.0,
            },
        )
        assert r_bearer.status_code == 200
        assert r_bearer.json()["action_taken"] == "cleared"


# ======================================================================
# 5. Code Review Regression Coverage
# ======================================================================
@pytest.mark.asyncio
async def test_keepalive_preserves_session_id_under_session_and_full_fingerprint_modes(tmp_path: Path) -> None:
    db = Database(tmp_path / "ka_fp_modes.db")
    await db.init()
    await db.update_settings(
        {
            "quarantine_keepalive": {
                "enabled": True,
                "window_start": "00:00",
                "window_end": "00:00",
                "max_daily_turns": 4,
            }
        }
    )
    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc).replace(microsecond=0)

    # Account 1: codex_fingerprint_mode = "session" with canonical seed
    fake.accounts[1]["schedulable"] = False
    fake.accounts[1]["extra"]["codex_fingerprint_mode"] = "session"
    fake.accounts[1]["extra"]["codex_fingerprint_seed"] = "11111111-2222-4333-8444-555555555555"

    # Account 3: codex_fingerprint_mode = "full" with canonical seed
    acc3 = copy.deepcopy(fake.accounts[1])
    acc3["id"] = 3
    acc3["name"] = "full-fp-account"
    acc3["extra"]["codex_fingerprint_mode"] = "full"
    acc3["extra"]["codex_fingerprint_seed"] = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
    fake.accounts[3] = acc3

    for aid in (1, 3):
        await db.update_account_state(
            aid,
            health_state="quarantined",
            quarantine_until=to_iso(now + timedelta(days=3)),
            next_check_at=to_iso(now + timedelta(days=3)),
            cached_account=fake.accounts[aid],
        )

    prober = AccountProber(fake)
    sent_sids: dict[int, list[str]] = {1: [], 3: []}

    async def mock_post(headers, body, timeout, proxy_url, account_id=None):
        sent_sids[int(account_id)].append(headers["session-id"])
        assert headers["session-id"] == headers["thread-id"] == body["prompt_cache_key"]
        return 200, "Hey!", None

    prober._post_codex_sse = mock_post  # type: ignore[method-assign]
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    # Session mode: Turn 1 derives canonical UUIDv7; Turn 2 & Turn 3 reuse EXACT same session-id!
    await scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], now=now)
    await scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], now=now + timedelta(hours=1))
    await scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], now=now + timedelta(hours=2))
    assert len(sent_sids[1]) == 3
    assert sent_sids[1][0] == sent_sids[1][1] == sent_sids[1][2]

    # Full mode: Turn 1 & Turn 2 keep converged account thread_id unchanged!
    await scheduler._execute_keepalive_locked(3, account_hint=fake.accounts[3], now=now)
    await scheduler._execute_keepalive_locked(3, account_hint=fake.accounts[3], now=now + timedelta(hours=1))
    assert len(sent_sids[3]) == 2
    assert sent_sids[3][0] == sent_sids[3][1]

    await db.close()


@pytest.mark.asyncio
async def test_passive_probe_cooldown_not_consumed_when_skipped_and_probing_refcount(tmp_path: Path) -> None:
    db = Database(tmp_path / "passive_cd.db")
    await db.init()
    await db.update_settings(
        {
            "passive_degraded": {
                "enabled": True,
                "action": "trigger_probe",
                "consecutive_threshold": 1,
                "probe_cooldown_min": 15,
            },
            "quota_guard": {
                "enabled": True,
                "high_usage_probe_skip_enabled": True,
                "high_usage_skip_5h_percent": 95,
            },
        }
    )

    fake = FakeSub2APIClient()
    now = datetime(2026, 12, 30, 10, 0, 0, tzinfo=timezone.utc)
    fake.accounts[1]["extra"].update(
        {
            "codex_5h_used_percent": 99,
            "codex_5h_reset_at": to_iso(now + timedelta(hours=1)),
        }
    )
    await db.update_account_state(1, health_state="normal", cached_account=fake.accounts[1])

    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)
    spawned: list[tuple[int, str]] = []
    scheduler._spawn_probe = lambda aid, *, trigger_type, account_hint=None: spawned.append(  # type: ignore[method-assign]
        (aid, trigger_type)
    )

    obs_deg = evaluate_codex_passive_signal(
        model="gpt-6.3-astra",
        headers={"cf-ray": "cf1", "x-request-id": "r1"},
        observed_top_p=0.98,
    )
    assert obs_deg is not None

    # 1. Account at 99% usage -> record_passive_signal asks to trigger, scheduler skips, cooldown NOT burned!
    r1 = await sm.record_passive_signal(account_id=1, observation=obs_deg, source="gateway", account_hint=fake.accounts[1], now=now)
    assert r1["should_trigger_probe"] is True
    trig1 = await scheduler.trigger_passive_confirmation_probe(1, account_hint=fake.accounts[1], now=now)
    assert trig1 is False
    assert spawned == []
    st_after_skip = await db.get_account_state(1)
    assert st_after_skip is not None and st_after_skip["last_passive_probe_triggered_at"] is None

    # 2. Usage drops -> immediate second signal succeeds and NOW consumes cooldown!
    fake.accounts[1]["extra"]["codex_5h_used_percent"] = 10
    r2 = await sm.record_passive_signal(
        account_id=1,
        observation=obs_deg,
        source="gateway",
        account_hint=fake.accounts[1],
        now=now + timedelta(minutes=1),
    )
    assert r2["should_trigger_probe"] is True
    trig2 = await scheduler.trigger_passive_confirmation_probe(
        1,
        account_hint=fake.accounts[1],
        now=now + timedelta(minutes=1),
    )
    assert trig2 is True
    assert spawned == [(1, "passive_signal")]
    st_after_trig = await db.get_account_state(1)
    assert st_after_trig is not None and st_after_trig["last_passive_probe_triggered_at"] is not None

    # 3. Third signal within 15m -> hits probe_cooldown!
    r3 = await sm.record_passive_signal(
        account_id=1,
        observation=obs_deg,
        source="gateway",
        account_hint=fake.accounts[1],
        now=now + timedelta(minutes=5),
    )
    assert r3["action_taken"] == "probe_cooldown"
    assert r3["should_trigger_probe"] is False

    # 4. Ref-counted _probing_accounts stays active until BOTH overlapping operations end
    scheduler._mark_probing_start(1)
    scheduler._mark_probing_start(1)
    assert scheduler.is_probing(1) is True
    scheduler._mark_probing_end(1)
    assert scheduler.is_probing(1) is True
    scheduler._mark_probing_end(1)
    assert scheduler.is_probing(1) is False

    await db.close()


@pytest.mark.asyncio
async def test_multi_question_passive_latest_wins_and_minor_degraded_not_auto_quarantined(tmp_path: Path) -> None:
    db = Database(tmp_path / "multi_q_passive.db")
    await db.init()
    await db.update_settings(
        {
            "passive_degraded": {
                "enabled": True,
                "detect_on_probes": True,
                "action": "quarantine",
                "consecutive_threshold": 1,
            },
            "upstream_503": {
                "on_retest_pass": "stay_in_minor",
            },
        }
    )
    fake = FakeSub2APIClient()
    sm = AccountStateMachine(db, fake, Notifier())

    from app.models import ProbeQuestionResult

    obs_deg = evaluate_codex_passive_signal(
        model="gpt-6.3-astra",
        headers={"cf-ray": "cf1", "x-request-id": "r1"},
        observed_top_p=0.98,
    )
    obs_ok = evaluate_codex_passive_signal(
        model="gpt-6.3-astra",
        headers={"x-codex-safety-buffering-enabled": "true"},
        observed_top_p=1.0,
    )
    assert obs_deg is not None and obs_ok is not None

    # Q1 degraded passive + Q2 healthy passive -> latest conclusive signal wins (healthy clears streak)
    res_mixed = [
        ProbeQuestionResult("q_ciallo", "Ciallo", "judge", "ciallo", "gpt-6.3-astra", "direct", "normal", 200, passive_signal=obs_deg),
        ProbeQuestionResult("q_candy", "Candy", "judge", "candy", "gpt-6.3-astra", "direct", "normal", 200, passive_signal=obs_ok),
    ]
    await db.update_account_state(1, health_state="normal", passive_degraded_streak=1, cached_account=fake.accounts[1])
    sum_mixed = await sm.process_probe_run(account=fake.accounts[1], results=res_mixed, trigger_type="scheduled")
    assert sum_mixed.health_state == "normal"
    st_mixed = await db.get_account_state(1)
    assert st_mixed is not None and st_mixed["passive_degraded_streak"] == 0

    # minor_degraded passing candy retest with passive degraded signal stays in minor_degraded (never bypassed to quarantine)
    await db.update_account_state(
        1,
        health_state="minor_degraded",
        minor_retest_status="waiting",
        cached_account=fake.accounts[1],
    )
    res_minor = [
        ProbeQuestionResult("q_candy", "Candy", "judge", "candy", "gpt-6.3-astra", "direct", "normal", 200, passive_signal=obs_deg),
    ]
    sum_minor = await sm.process_probe_run(account=fake.accounts[1], results=res_minor, trigger_type="minor_retest")
    assert sum_minor.health_state == "minor_degraded"

    await db.close()


@pytest.mark.asyncio
async def test_same_proxy_keepalive_stagger_reschedule_protection_clock_skew_and_legacy_db_migration(
    tmp_path: Path,
) -> None:
    import aiosqlite

    # 1. Clock skew tolerance (-2 min future usage_updated_at still protects high usage)
    now = datetime(2026, 12, 30, 12, 0, 0, tzinfo=timezone.utc)
    acc_skew = {
        "id": 99,
        "platform": "openai",
        "type": "oauth",
        "extra": {
            "codex_5h_used_percent": 99,
            "codex_usage_updated_at": to_iso(now + timedelta(minutes=2)),
        },
    }
    g_skew = evaluate_probe_quota_guard(
        acc_skew,
        {"quota_guard": {"enabled": False, "high_usage_probe_skip_enabled": True, "high_usage_skip_5h_percent": 99}},
        now=now,
    )
    assert g_skew is not None and g_skew["reasons"] == ["5h_quota"]

    # 2. Same-proxy stagger respects persisted last_keepalive_at AND reschedule_all preserves quota_guard_paused
    db = Database(tmp_path / "stagger_resched.db")
    await db.init()
    fake = FakeSub2APIClient()
    acc_peer = copy.deepcopy(fake.accounts[1])
    acc_peer["id"] = 20
    acc_peer["proxy_id"] = 10
    fake.accounts[20] = acc_peer

    now_live = datetime.now(timezone.utc).replace(microsecond=0)
    recent_ka = to_iso(now_live - timedelta(minutes=3))
    deferred_future = to_iso(now_live + timedelta(hours=3))
    await db.update_account_state(
        1,
        health_state="quarantined",
        last_keepalive_at=recent_ka,
        cached_account=fake.accounts[1],
    )
    await db.update_account_state(
        20,
        health_state="normal",
        quota_guard_paused=1,
        next_check_at=deferred_future,
        cached_account=fake.accounts[20],
    )
    scheduler = ProbeScheduler(db, fake, AccountProber(fake), AccountStateMachine(db, fake, Notifier()))
    states = await db.get_all_account_states()
    latest_peer = scheduler._get_latest_peer_probe_at(
        20,
        10,
        now_dt=now_live,
        states=states,
        proxy_by_account={1: 10, 20: 10},
    )
    assert latest_peer == parse_iso(recent_ka)

    # reschedule_all with cold _cached_accounts MUST NOT pull back quota_guard_paused next_check_at
    await scheduler.reschedule_all()
    st20 = await db.get_account_state(20)
    assert st20 is not None and st20["next_check_at"] == deferred_future
    await db.close()

    # 3. Legacy SQLite schema upgrade migration (missing all 16 new columns & new settings keys)
    legacy_path = tmp_path / "legacy.db"
    async with aiosqlite.connect(str(legacy_path)) as conn:
        await conn.executescript(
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
            VALUES (42, 'quarantined', 'auto', '2026-12-01T00:00:00Z');
            """
        )
        await conn.commit()

    upgraded_db = Database(legacy_path)
    await upgraded_db.init()
    migrated_state = await upgraded_db.get_account_state(42)
    assert migrated_state is not None
    assert migrated_state["health_state"] == "quarantined"
    assert migrated_state["passive_degraded_streak"] == 0
    assert migrated_state["keepalive_daily_count"] == 0
    assert migrated_state["keepalive_history"] == []
    assert migrated_state["keepalive_turn_state"] is None

    migrated_settings = await upgraded_db.get_all_settings()
    assert migrated_settings["passive_degraded"]["enabled"] is True
    assert migrated_settings["quarantine_keepalive"]["enabled"] is False
    assert migrated_settings["quota_guard"]["high_usage_probe_skip_enabled"] is True
    await upgraded_db.close()


# ======================================================================
# 6. v4.2.1 Hardening Regression Coverage
# ======================================================================
@pytest.mark.asyncio
async def test_keepalive_captures_persists_resends_and_clears_turn_state_on_session_change(
    tmp_path: Path,
) -> None:
    db = Database(tmp_path / "keepalive_turn_state.db")
    await db.init()
    await db.update_settings(
        {
            "quarantine_keepalive": {
                "enabled": True,
                "window_start": "00:00",
                "window_end": "00:00",
                "max_daily_turns": 6,
                "prompts": ["hello", "hi"],
            }
        }
    )

    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc).replace(microsecond=0)
    q_until = to_iso(now + timedelta(days=4))
    fake.accounts[1]["schedulable"] = False
    await db.update_account_state(
        1,
        health_state="quarantined",
        quarantine_started_at=to_iso(now - timedelta(days=1)),
        quarantine_until=q_until,
        next_check_at=q_until,
        cached_account=fake.accounts[1],
    )

    prober = AccountProber(fake)
    sent_headers: list[dict[str, str]] = []
    turn_responses = [
        ("ts-blob-round-1", "Hi! Turn 1."),
        ("ts-blob-round-2", "Hi! Turn 2."),
        ("", "Hi! Turn 3 after rotation."),
    ]

    async def mock_post_ts(headers, body, timeout, proxy_url, account_id=None):
        idx = len(sent_headers)
        sent_headers.append(dict(headers))
        resp_ts, reply = turn_responses[idx]
        resp_hdrs = {"x-request-id": f"req-ts-{idx + 1}"}
        if resp_ts:
            resp_hdrs["x-codex-turn-state"] = resp_ts
        return (
            200,
            reply,
            None,
            {
                "headers": resp_hdrs,
                "observed_top_p": 1.0,
                "response_model": "gpt-6.2-sol",
            },
        )

    prober._post_codex_sse = mock_post_ts  # type: ignore[method-assign]
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    # Turn 1: fresh session -> NO x-codex-turn-state sent; captures ts-blob-round-1
    r1 = await scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], now=now)
    assert r1.ok is True
    assert r1.turn_state == "ts-blob-round-1"
    assert "x-codex-turn-state" not in sent_headers[0]
    st1 = await db.get_account_state(1)
    assert st1 is not None
    assert st1["keepalive_turn_state"] == "ts-blob-round-1"
    sid_1 = st1["keepalive_session_id"]
    assert sid_1

    # Turn 2: same session -> sends x-codex-turn-state: ts-blob-round-1, captures updated ts-blob-round-2
    r2 = await scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], now=now + timedelta(hours=1))
    assert r2.ok is True
    assert sent_headers[1]["session-id"] == sid_1
    assert sent_headers[1]["x-codex-turn-state"] == "ts-blob-round-1"
    st2 = await db.get_account_state(1)
    assert st2 is not None and st2["keepalive_turn_state"] == "ts-blob-round-2"

    # Turn 3: session reset (keepalive_session_id cleared) -> MUST NOT send stale turn_state and clears DB turn_state!
    await db.update_account_state(1, keepalive_session_id=None)
    r3 = await scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], now=now + timedelta(hours=2))
    assert r3.ok is True
    assert "x-codex-turn-state" not in sent_headers[2]
    assert sent_headers[2]["session-id"] != sid_1
    st3 = await db.get_account_state(1)
    assert st3 is not None and st3["keepalive_turn_state"] is None

    # Release quarantine also clears keepalive_turn_state
    await db.update_account_state(1, keepalive_turn_state="ts-before-release")
    st_rel = await sm.manual_release(1, now=now + timedelta(hours=3))
    assert st_rel["health_state"] == "normal"
    assert st_rel["keepalive_session_id"] is None
    assert st_rel["keepalive_turn_state"] is None

    await db.close()


@pytest.mark.asyncio
async def test_passive_signal_not_blocked_by_slow_active_probe_and_manual_action_epoch_guard(
    tmp_path: Path,
) -> None:
    import asyncio
    import time
    import httpx
    from app.models import ProbeQuestionResult

    fake = FakeSub2APIClient()
    cfg = AppConfig(
        sub2api_base_url="http://mock-sub2api:8080",
        sub2api_admin_api_key="test-admin-key",
        data_dir=tmp_path,
        public_base_path="",
        log_level="WARNING",
    )
    app = create_app(cfg, start_scheduler=False, sub2api_client=fake)

    async with app.router.lifespan_context(app):
        container = app.state.container
        await container.db.update_settings(
            {
                "passive_degraded": {
                    "enabled": True,
                    "action": "trigger_probe",
                    "consecutive_threshold": 1,
                    "probe_cooldown_min": 15,
                    "ingest_token": "fast-ingest-tok",
                }
            }
        )
        await container.db.update_account_state(1, health_state="normal", cached_account=fake.accounts[1])

        probe_started = asyncio.Event()
        release_probe = asyncio.Event()

        async def slow_probe_account(account_id, questions, request_config, **kwargs):
            probe_started.set()
            await release_probe.wait()
            return [
                ProbeQuestionResult(
                    question_id="q_ciallo",
                    question_name="Ciallo 暗号",
                    question_role="judge",
                    prompt="ciallo",
                    model_used="gpt-6.3-astra",
                    proxy_used="direct",
                    status="normal",
                    http_status=200,
                    raw_answer="Ciallo～(∠・ω< )⌒★",
                )
            ]

        container.prober.probe_account = slow_probe_account  # type: ignore[method-assign]

        # Start slow active probe on account 1 (holds probe_lock during network IO)
        probe_task = asyncio.create_task(
            container.scheduler.probe_single_account(1, trigger_type="scheduled", account_hint=fake.accounts[1])
        )
        await asyncio.wait_for(probe_started.wait(), timeout=2.0)

        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(transport=transport, base_url="http://testserver") as client:
            # 1. Passive signal for the SAME account 1 MUST return 200 OK immediately (< 100ms!) without waiting for slow probe
            t0 = time.perf_counter()
            r_passive = await client.post(
                "/api/passive-signals/codex",
                headers={"X-Passive-Token": "fast-ingest-tok"},
                json={
                    "account_id": 1,
                    "model": "gpt-6.3-astra",
                    "response_headers": {"cf-ray": "cf-fast-1", "x-request-id": "req-fast-1"},
                    "observed_top_p": 0.98,
                    "source": "gateway",
                },
            )
            elapsed_ms = (time.perf_counter() - t0) * 1000.0
            assert r_passive.status_code == 200
            assert elapsed_ms < 100.0, f"passive ingest was head-of-line blocked: {elapsed_ms:.1f}ms"
            body_p = r_passive.json()
            assert body_p["degraded"] is True
            assert body_p["streak"] == 1
            # Already probing -> deduplicated cleanly without blocking
            assert body_p["probe_triggered"] is False

            # 2. Admin manual quarantine while old probe is still in-flight MUST complete without
            #    waiting for release_probe and bump state epoch so stale probe never overwrites it!
            r_manual = await asyncio.wait_for(
                client.post(
                    "/api/accounts/1/quarantine",
                    headers={"X-API-Key": "test-admin-key"},
                    json={"reason": "管理员手动隔离"},
                ),
                timeout=2.0,
            )
            assert r_manual.status_code == 200
            assert r_manual.json()["state"]["health_state"] == "quarantined"

        # Now let the stale in-flight probe finish with status=normal
        release_probe.set()
        summary = await asyncio.wait_for(probe_task, timeout=2.0)
        assert summary.overall_status == "normal"

        # Stale probe MUST NOT have overridden the admin's manual quarantine!
        final_state = await container.db.get_account_state(1)
        assert final_state is not None
        assert final_state["health_state"] == "quarantined"
        assert final_state["passive_degraded_streak"] == 1


@pytest.mark.asyncio
async def test_sub2api_client_update_account_omits_extra_and_credentials_unless_explicit() -> None:
    import json
    import httpx
    from app.sub2api_client import Sub2APIClient

    put_bodies: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "GET" and request.url.path == "/api/v1/admin/accounts/42":
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": {
                        "id": 42,
                        "name": "acc-42",
                        "notes": "orig",
                        "type": "oauth",
                        "status": "active",
                        "schedulable": True,
                        "proxy_id": 10,
                        "extra": {"codex_5h_used_percent": 42, "codex_7d_used_percent": 55},
                        "credentials": {"access_token": "tok-old"},
                        "groups": [{"id": 1, "name": "default"}],
                    },
                },
            )
        if request.method == "PUT" and request.url.path == "/api/v1/admin/accounts/42":
            body = json.loads(request.content.decode("utf-8"))
            put_bodies.append(body)
            return httpx.Response(200, json={"code": 0, "data": body})
        return httpx.Response(404)

    client = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler))
    try:
        # 1. Updating proxy_id / notes / group_ids MUST omit extra & credentials to avoid clobbering gateway snapshots
        await client.update_account(42, notes="updated", group_ids=[9], proxy_id=12)
        assert "extra" not in put_bodies[0]
        assert "credentials" not in put_bodies[0]
        assert put_bodies[0]["notes"] == "updated"
        assert put_bodies[0]["group_ids"] == [9]
        assert put_bodies[0]["proxy_id"] == 12

        # 2. Explicitly passing extra or credentials includes them intentionally
        await client.update_account(42, extra={"custom_flag": True})
        assert put_bodies[1]["extra"] == {"custom_flag": True}
        assert "credentials" not in put_bodies[1]
    finally:
        await client.close()


def test_settings_ingest_token_clear_replace_and_repo_privacy_scrub(tmp_path: Path) -> None:
    fake = FakeSub2APIClient()
    cfg = AppConfig(
        sub2api_base_url="http://mock-sub2api:8080",
        sub2api_admin_api_key="test-admin-key",
        data_dir=tmp_path,
        public_base_path="",
        log_level="WARNING",
    )
    app = create_app(cfg, start_scheduler=False, sub2api_client=fake)
    headers = {"X-API-Key": "test-admin-key"}

    with TestClient(app) as client:
        # Initially empty -> has_ingest_token=False, ingest_token="", ingest_token_masked=""
        r0 = client.get("/api/settings", headers=headers)
        assert r0.status_code == 200
        assert r0.json()["passive_degraded"]["has_ingest_token"] is False
        assert r0.json()["passive_degraded"]["ingest_token"] == ""
        assert r0.json()["passive_degraded"]["ingest_token_masked"] == ""

        # Short token (<=8 chars) -> ingest_token="" and ingest_token_masked="********"
        r1 = client.put("/api/settings", headers=headers, json={"passive_degraded": {"ingest_token": "short77"}})
        assert r1.status_code == 200
        assert r1.json()["passive_degraded"]["has_ingest_token"] is True
        assert r1.json()["passive_degraded"]["ingest_token"] == ""
        assert r1.json()["passive_degraded"]["ingest_token_masked"] == "********"

        # 1. PUT with blank ingest_token (without clear_ingest_token=True) preserves existing token!
        r_blank = client.put(
            "/api/settings",
            headers=headers,
            json={"passive_degraded": {"ingest_token": "", "probe_cooldown_min": 25}},
        )
        assert r_blank.status_code == 200
        assert r_blank.json()["passive_degraded"]["has_ingest_token"] is True
        assert r_blank.json()["passive_degraded"]["ingest_token"] == ""
        assert r_blank.json()["passive_degraded"]["ingest_token_masked"] == "********"
        assert r_blank.json()["passive_degraded"]["probe_cooldown_min"] == 25

        # 2. PUT with new plaintext token updates stored secret and exposes new mask
        r_new = client.put(
            "/api/settings",
            headers=headers,
            json={"passive_degraded": {"ingest_token": "chk_newtoken_abcd"}},
        )
        assert r_new.status_code == 200
        assert r_new.json()["passive_degraded"]["has_ingest_token"] is True
        assert r_new.json()["passive_degraded"]["ingest_token"] == ""
        assert r_new.json()["passive_degraded"]["ingest_token_masked"] == "chk_****abcd"

        # 3. PUT with stale masked token from another browser tab MUST NOT overwrite stored real token!
        r_stale_mask = client.put(
            "/api/settings",
            headers=headers,
            json={"passive_degraded": {"ingest_token": "old1****9999", "consecutive_threshold": 3}},
        )
        assert r_stale_mask.status_code == 200
        assert r_stale_mask.json()["passive_degraded"]["has_ingest_token"] is True
        assert r_stale_mask.json()["passive_degraded"]["ingest_token"] == ""
        assert r_stale_mask.json()["passive_degraded"]["ingest_token_masked"] == "chk_****abcd"
        assert r_stale_mask.json()["passive_degraded"]["consecutive_threshold"] == 3

        # Verify stored real token still authenticates passive ingest (stale mask did NOT clobber it!)
        r_auth_ok = client.post(
            "/api/passive-signals/codex",
            headers={"X-Passive-Token": "chk_newtoken_abcd"},
            json={
                "account_id": 1,
                "model": "gpt-6.3-astra",
                "response_headers": {"x-codex-safety-buffering-enabled": "true"},
                "observed_top_p": 1.0,
            },
        )
        assert r_auth_ok.status_code == 200
        assert (
            client.post(
                "/api/passive-signals/codex",
                headers={"X-Passive-Token": "old1****9999"},
                json={
                    "account_id": 1,
                    "model": "gpt-6.3-astra",
                    "response_headers": {"x-codex-safety-buffering-enabled": "true"},
                    "observed_top_p": 1.0,
                },
            ).status_code
            == 401
        )

        # 4. Explicit clear_ingest_token=True clears token completely
        r_clear = client.put(
            "/api/settings",
            headers=headers,
            json={"passive_degraded": {"clear_ingest_token": True}},
        )
        assert r_clear.status_code == 200
        assert r_clear.json()["passive_degraded"]["has_ingest_token"] is False
        assert r_clear.json()["passive_degraded"]["ingest_token"] == ""
        assert r_clear.json()["passive_degraded"]["ingest_token_masked"] == ""

        # Old token no longer authenticates after clear
        assert (
            client.post(
                "/api/passive-signals/codex",
                headers={"X-Passive-Token": "chk_newtoken_abcd"},
                json={
                    "account_id": 1,
                    "model": "gpt-6.3-astra",
                    "response_headers": {"x-codex-safety-buffering-enabled": "true"},
                    "observed_top_p": 1.0,
                },
            ).status_code
            == 401
        )

    # Verify hardening test fixture uses RFC 5737 documentation IP rather than any public proxy IP
    hardening_path = Path(__file__).resolve().parent / "test_hardening_fixes.py"
    hardening_text = hardening_path.read_text(encoding="utf-8")
    assert "198.51.100.27" in hardening_text
    assert "优-复出27-测试" in hardening_text


# ======================================================================
# 7. Adversarial Review Hardening Regression Tests (HIGH-1..4, MED-1..2, NIT-1..2)
# ======================================================================
@pytest.mark.asyncio
async def test_high1_all_state_transitions_bump_epoch_and_block_stale_probe_unquarantine(
    tmp_path: Path,
) -> None:
    import asyncio
    from app.models import ProbeQuestionResult

    db = Database(tmp_path / "high1_epoch.db")
    await db.init()
    await db.update_settings(
        {
            "passive_degraded": {
                "enabled": True,
                "action": "quarantine",
                "consecutive_threshold": 1,
            }
        }
    )
    fake = FakeSub2APIClient()
    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    # 1. Verify all 4 core state transition methods unconditionally bump state_epoch
    await db.update_account_state(1, health_state="normal", cached_account=fake.accounts[1])
    e0 = sm.get_state_epoch(1)
    await sm.manual_minor_degrade(1, reason="test minor")
    e1 = sm.get_state_epoch(1)
    assert e1 > e0
    await sm.manual_release(1)  # calls release_minor_to_original
    e2 = sm.get_state_epoch(1)
    assert e2 > e1
    await sm.manual_quarantine(1, reason="test q")
    e3 = sm.get_state_epoch(1)
    assert e3 > e2
    await sm.manual_release(1)  # calls release_quarantine
    e4 = sm.get_state_epoch(1)
    assert e4 > e3

    # 2. Interleave in-flight active probe (returns normal) with concurrent trigger_passive_quarantine
    probe_started = asyncio.Event()
    release_probe = asyncio.Event()

    async def slow_normal_probe(account_id, questions, request_config, **kwargs):
        probe_started.set()
        await release_probe.wait()
        return [
            ProbeQuestionResult(
                question_id="q_ciallo",
                question_name="Ciallo 暗号",
                question_role="judge",
                prompt="ciallo",
                model_used="gpt-6.3-astra",
                proxy_used="direct",
                status="normal",
                http_status=200,
                raw_answer="Ciallo～(∠・ω< )⌒★",
            )
        ]

    prober.probe_account = slow_normal_probe  # type: ignore[method-assign]

    probe_task = asyncio.create_task(
        scheduler.probe_single_account(1, trigger_type="scheduled", account_hint=fake.accounts[1])
    )
    await asyncio.wait_for(probe_started.wait(), timeout=2.0)

    # While active probe is in-flight, passive signal hits threshold and triggers background quarantine
    obs_deg = evaluate_codex_passive_signal(
        model="gpt-6.3-astra",
        headers={"cf-ray": "cf-h1", "x-request-id": "req-h1"},
        observed_top_p=0.98,
    )
    assert obs_deg is not None
    async with scheduler.get_account_state_lock(1):
        rec = await sm.record_passive_signal(
            account_id=1,
            observation=obs_deg,
            source="gateway",
            account_hint=fake.accounts[1],
            allow_quarantine=False,
            skip_remote_fetch=True,
        )
        expected_epoch = sm.get_state_epoch(1)
    assert rec["should_quarantine"] is True
    assert scheduler.trigger_passive_quarantine(
        1,
        reason=str(rec["quarantine_reason"]),
        expected_epoch=expected_epoch,
        account_hint=fake.accounts[1],
    ) is True

    # Wait for background passive quarantine task to complete while probe is STILL paused
    if scheduler._bg_tasks:
        await asyncio.wait_for(asyncio.gather(*list(scheduler._bg_tasks)), timeout=2.0)
    st_mid = await db.get_account_state(1)
    assert st_mid is not None and st_mid["health_state"] == "quarantined"
    assert sm.get_state_epoch(1) > expected_epoch

    # Now let the stale active probe finish returning "normal"
    release_probe.set()
    summary = await asyncio.wait_for(probe_task, timeout=2.0)
    assert summary.overall_status == "normal"

    # Stale probe MUST NOT un-quarantine or overwrite the passively quarantined account!
    st_final = await db.get_account_state(1)
    assert st_final is not None
    assert st_final["health_state"] == "quarantined"
    assert fake.accounts[1]["schedulable"] is False

    await db.close()


@pytest.mark.asyncio
async def test_high2_trigger_passive_quarantine_revalidates_preconditions_and_handles_stop_failure(
    tmp_path: Path,
) -> None:
    import asyncio

    db = Database(tmp_path / "high2_toctou.db")
    await db.init()
    await db.update_settings(
        {
            "passive_degraded": {
                "enabled": True,
                "action": "quarantine",
                "consecutive_threshold": 2,
            }
        }
    )
    fake = FakeSub2APIClient()
    prober = AccountProber(fake)
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    # Case A: Epoch changed (manual release) while passive quarantine was queued waiting on transition_lock
    await db.update_account_state(1, health_state="normal", passive_degraded_streak=2, cached_account=fake.accounts[1])
    tlock = scheduler.get_account_transition_lock(1)
    async with tlock:
        epoch_before = sm.get_state_epoch(1)
        assert scheduler.trigger_passive_quarantine(1, reason="stale-epoch", expected_epoch=epoch_before) is True
        await asyncio.sleep(0)  # let task start and wait on transition_lock
        # Simulate admin manual action bumping epoch before passive quarantine acquires transition_lock
        async with scheduler.get_account_state_lock(1):
            sm.bump_state_epoch(1)
    await asyncio.gather(*list(scheduler._bg_tasks))
    st_a = await db.get_account_state(1)
    assert st_a is not None and st_a["health_state"] == "normal"
    assert fake.accounts[1]["schedulable"] is True

    # Case B: Account switched to mode="skip" while passive quarantine was waiting
    await db.update_account_state(1, health_state="normal", mode="auto", passive_degraded_streak=2)
    async with tlock:
        epoch_b = sm.get_state_epoch(1)
        assert scheduler.trigger_passive_quarantine(1, reason="skip-mode", expected_epoch=epoch_b) is True
        await asyncio.sleep(0)
        async with scheduler.get_account_state_lock(1):
            await db.update_account_state(1, mode="skip")
    await asyncio.gather(*list(scheduler._bg_tasks))
    st_b = await db.get_account_state(1)
    assert st_b is not None and st_b["health_state"] == "normal"

    # Case C: Healthy passive signal cleared streak to 0 while passive quarantine was waiting
    await db.update_account_state(1, health_state="normal", mode="auto", passive_degraded_streak=2)
    async with tlock:
        epoch_c = sm.get_state_epoch(1)
        assert scheduler.trigger_passive_quarantine(1, reason="cleared-streak", expected_epoch=epoch_c) is True
        await asyncio.sleep(0)
        async with scheduler.get_account_state_lock(1):
            await db.update_account_state(1, passive_degraded_streak=0)
    await asyncio.gather(*list(scheduler._bg_tasks))
    st_c = await db.get_account_state(1)
    assert st_c is not None and st_c["health_state"] == "normal"

    # Case D: Remote set_schedulable(False) fails -> MUST NOT mark quarantined or silently zero streak!
    await db.update_account_state(1, health_state="normal", mode="auto", passive_degraded_streak=2)
    orig_set_sched = fake.set_schedulable
    fail_stop = True

    async def flaky_set_schedulable(account_id: int, schedulable: bool):
        if fail_stop and not schedulable:
            raise RuntimeError("sub2api 502 bad gateway")
        return await orig_set_sched(account_id, schedulable)

    fake.set_schedulable = flaky_set_schedulable  # type: ignore[method-assign]
    epoch_d = sm.get_state_epoch(1)
    assert scheduler.trigger_passive_quarantine(1, reason="stop-fail", expected_epoch=epoch_d) is True
    await asyncio.gather(*list(scheduler._bg_tasks))
    st_d = await db.get_account_state(1)
    assert st_d is not None
    assert st_d["health_state"] == "normal"
    assert st_d["passive_degraded_streak"] == 2
    assert fake.accounts[1]["schedulable"] is True

    # Once Sub2API recovers, retry succeeds cleanly and zeroes streak
    fail_stop = False
    assert scheduler.trigger_passive_quarantine(1, reason="stop-retry-ok", expected_epoch=sm.get_state_epoch(1)) is True
    await asyncio.gather(*list(scheduler._bg_tasks))
    st_d2 = await db.get_account_state(1)
    assert st_d2 is not None
    assert st_d2["health_state"] == "quarantined"
    assert st_d2["passive_degraded_streak"] == 0
    assert fake.accounts[1]["schedulable"] is False

    await db.close()


@pytest.mark.asyncio
async def test_high3_passive_signal_not_blocked_by_slow_remote_transition_and_nit1_already_scheduled(
    tmp_path: Path,
) -> None:
    import asyncio
    import time
    import httpx

    fake = FakeSub2APIClient()
    cfg = AppConfig(
        sub2api_base_url="http://mock-sub2api:8080",
        sub2api_admin_api_key="test-admin-key",
        data_dir=tmp_path,
        public_base_path="",
        log_level="WARNING",
    )
    app = create_app(cfg, start_scheduler=False, sub2api_client=fake)

    async with app.router.lifespan_context(app):
        container = app.state.container
        await container.db.update_settings(
            {
                "passive_degraded": {
                    "enabled": True,
                    "action": "quarantine",
                    "consecutive_threshold": 1,
                    "ingest_token": "fast-nonblock-tok",
                }
            }
        )
        await container.db.update_account_state(1, health_state="quarantined", cached_account=fake.accounts[1])

        remote_io_entered = asyncio.Event()
        orig_set_sched = fake.set_schedulable

        async def slow_set_schedulable(account_id: int, schedulable: bool):
            remote_io_entered.set()
            await asyncio.sleep(0.35)
            return await orig_set_sched(account_id, schedulable)

        fake.set_schedulable = slow_set_schedulable  # type: ignore[method-assign]

        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(transport=transport, base_url="http://testserver") as client:
            # 1. Start slow (350ms) manual release holding transition_lock (NOT state_lock!)
            release_task = asyncio.create_task(
                client.post(
                    "/api/accounts/1/release",
                    headers={"X-API-Key": "test-admin-key"},
                    json={"restore_groups": True, "enable_schedulable": True},
                )
            )
            await asyncio.wait_for(remote_io_entered.wait(), timeout=2.0)

            # While manual release is blocked on 350ms remote sub2api IO, POST /api/passive-signals/codex
            # MUST return 200 OK in <100ms!
            t0 = time.perf_counter()
            r_fast = await client.post(
                "/api/passive-signals/codex",
                headers={"X-Passive-Token": "fast-nonblock-tok"},
                json={
                    "account_id": 1,
                    "model": "gpt-6.3-astra",
                    "response_headers": {"x-codex-safety-buffering-enabled": "true"},
                    "observed_top_p": 1.0,
                },
            )
            elapsed_ms = (time.perf_counter() - t0) * 1000.0
            assert r_fast.status_code == 200
            assert elapsed_ms < 100.0, f"passive signal blocked by manual release remote IO: {elapsed_ms:.1f}ms"

            r_rel = await asyncio.wait_for(release_task, timeout=2.0)
            assert r_rel.status_code == 200
            assert r_rel.json()["state"]["health_state"] == "normal"

            # 2. Now trigger slow (350ms) passive quarantine; concurrent 2nd passive signal MUST return <100ms
            #    AND report action_taken == "quarantine_already_scheduled" (NIT-1)!
            remote_io_entered.clear()
            r_q1 = await client.post(
                "/api/passive-signals/codex",
                headers={"X-Passive-Token": "fast-nonblock-tok"},
                json={
                    "account_id": 1,
                    "model": "gpt-6.3-astra",
                    "response_headers": {"cf-ray": "cf-q1", "x-request-id": "req-q1"},
                    "observed_top_p": 0.98,
                },
            )
            assert r_q1.status_code == 200
            assert r_q1.json()["action_taken"] == "quarantine_scheduled"

            await asyncio.wait_for(remote_io_entered.wait(), timeout=2.0)
            t1 = time.perf_counter()
            r_q2 = await client.post(
                "/api/passive-signals/codex",
                headers={"X-Passive-Token": "fast-nonblock-tok"},
                json={
                    "account_id": 1,
                    "model": "gpt-6.3-astra",
                    "response_headers": {"cf-ray": "cf-q2", "x-request-id": "req-q2"},
                    "observed_top_p": 0.98,
                },
            )
            elapsed_ms_2 = (time.perf_counter() - t1) * 1000.0
            assert r_q2.status_code == 200
            assert elapsed_ms_2 < 100.0, f"passive signal blocked by passive quarantine remote IO: {elapsed_ms_2:.1f}ms"
            assert r_q2.json()["action_taken"] == "quarantine_already_scheduled"

            if container.scheduler._bg_tasks:
                await asyncio.wait_for(asyncio.gather(*list(container.scheduler._bg_tasks)), timeout=2.0)
            st_final = await container.db.get_account_state(1)
            assert st_final is not None and st_final["health_state"] == "quarantined"


@pytest.mark.asyncio
async def test_medium1_legacy_0179_migration_and_nit2_compress_zstd_default(tmp_path: Path) -> None:
    import json
    import aiosqlite

    # NIT-2: DEFAULT_SETTINGS["request_config"] explicitly includes codex_compress_zstd=True
    assert DEFAULT_SETTINGS["request_config"]["codex_compress_zstd"] is True

    # Case 1: Legacy DB storing 0.179.0 defaults -> migrated to 0.177.3 automatically on init()
    legacy_default_path = tmp_path / "legacy_0179_default.db"
    db1 = Database(legacy_default_path)
    await db1.init()
    await db1.close()

    async with aiosqlite.connect(str(legacy_default_path)) as conn:
        legacy_req = {
            **copy.deepcopy(DEFAULT_SETTINGS["request_config"]),
            "codex_client_version": "0.179.0",
            "codex_user_agent": "codex_cli_rs/0.179.0 (Ubuntu 22.4.0; x86_64) xterm-256color",
        }
        await conn.execute(
            "UPDATE plugin_settings SET value_json = ? WHERE key = 'request_config'",
            (json.dumps(legacy_req, ensure_ascii=False),),
        )
        await conn.commit()

    db1_reopen = Database(legacy_default_path)
    await db1_reopen.init()
    settings_migrated = await db1_reopen.get_all_settings()
    assert settings_migrated["request_config"]["codex_client_version"] == "0.177.3"
    assert (
        settings_migrated["request_config"]["codex_user_agent"]
        == "codex_cli_rs/0.177.3 (Ubuntu 22.4.0; x86_64) xterm-256color"
    )
    assert settings_migrated["request_config"]["codex_compress_zstd"] is True
    await db1_reopen.close()

    # Case 2: Custom user version "0.185.0" & custom UA -> strictly preserved!
    custom_path = tmp_path / "custom_0185.db"
    db2 = Database(custom_path)
    await db2.init()
    await db2.update_settings(
        {
            "request_config": {
                "codex_client_version": "0.185.0",
                "codex_user_agent": "codex_cli_rs/0.185.0 (CustomOS; x86_64) xterm-256color",
            }
        }
    )
    await db2.close()

    db2_reopen = Database(custom_path)
    await db2_reopen.init()
    settings_custom = await db2_reopen.get_all_settings()
    assert settings_custom["request_config"]["codex_client_version"] == "0.185.0"
    assert (
        settings_custom["request_config"]["codex_user_agent"]
        == "codex_cli_rs/0.185.0 (CustomOS; x86_64) xterm-256color"
    )
    await db2_reopen.close()


@pytest.mark.asyncio
async def test_medium2_keepalive_skips_writeback_when_released_while_inflight(tmp_path: Path) -> None:
    import asyncio

    db = Database(tmp_path / "medium2_ka_guard.db")
    await db.init()
    await db.update_settings(
        {
            "quarantine_keepalive": {
                "enabled": True,
                "window_start": "00:00",
                "window_end": "00:00",
                "max_daily_turns": 4,
                "prompts": ["hello"],
            }
        }
    )
    fake = FakeSub2APIClient()
    now = datetime.now(timezone.utc).replace(microsecond=0)
    q_until = to_iso(now + timedelta(days=4))
    fake.accounts[1]["schedulable"] = False
    await db.update_account_state(
        1,
        health_state="quarantined",
        quarantine_until=q_until,
        next_check_at=q_until,
        cached_account=fake.accounts[1],
    )

    prober = AccountProber(fake)
    ka_started = asyncio.Event()
    release_ka = asyncio.Event()

    async def slow_keepalive_post(headers, body, timeout, proxy_url, account_id=None):
        ka_started.set()
        await release_ka.wait()
        return (
            200,
            "Hi! Still alive.",
            None,
            {
                "headers": {
                    "x-request-id": "req-ka-inflight",
                    "x-codex-turn-state": "ts-should-not-persist",
                    "x-codex-safety-buffering-enabled": "true",
                },
                "observed_top_p": 1.0,
                "response_model": "gpt-6.2-sol",
            },
        )

    prober._post_codex_sse = slow_keepalive_post  # type: ignore[method-assign]
    sm = AccountStateMachine(db, fake, Notifier())
    scheduler = ProbeScheduler(db, fake, prober, sm)

    # 1. Manual release while keepalive is in-flight -> keepalive MUST NOT write back session/turn_state/next_keepalive_at!
    ka_task = asyncio.create_task(
        scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], force=False, now=now)
    )
    await asyncio.wait_for(ka_started.wait(), timeout=2.0)

    async with scheduler.get_account_transition_lock(1):
        await sm.manual_release(1, now=now + timedelta(seconds=5))

    release_ka.set()
    res = await asyncio.wait_for(ka_task, timeout=2.0)
    assert res.ok is True

    st_after = await db.get_account_state(1)
    assert st_after is not None
    assert st_after["health_state"] == "normal"
    assert st_after["keepalive_session_id"] is None
    assert st_after["keepalive_turn_state"] is None
    assert st_after["next_keepalive_at"] is None
    assert st_after["keepalive_daily_count"] == 0

    # 2. Even if health_state flips to normal directly in DB (without epoch bump), writeback guard still blocks it!
    await db.update_account_state(
        1,
        health_state="quarantined",
        quarantine_until=q_until,
        next_check_at=q_until,
        keepalive_session_id=None,
        keepalive_turn_state=None,
        next_keepalive_at=None,
    )
    ka_started.clear()
    release_ka.clear()
    ka_task2 = asyncio.create_task(
        scheduler._execute_keepalive_locked(1, account_hint=fake.accounts[1], force=False, now=now)
    )
    await asyncio.wait_for(ka_started.wait(), timeout=2.0)
    async with scheduler.get_account_state_lock(1):
        await db.update_account_state(1, health_state="normal")
    release_ka.set()
    await asyncio.wait_for(ka_task2, timeout=2.0)

    st_after2 = await db.get_account_state(1)
    assert st_after2 is not None
    assert st_after2["health_state"] == "normal"
    assert st_after2["keepalive_session_id"] is None
    assert st_after2["keepalive_turn_state"] is None
    assert st_after2["next_keepalive_at"] is None

    await db.close()
