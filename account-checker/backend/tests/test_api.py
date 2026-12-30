from __future__ import annotations

import asyncio
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

from app.config import AppConfig
from app.main import create_app
from app.utils import utc_now_iso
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


def test_health_and_auth_guards(tmp_path: Path) -> None:
    fake = FakeSub2APIClient()
    app = _build_test_app(tmp_path, fake)

    with TestClient(app) as client:
        # 1. Public health endpoint
        r = client.get("/api/health")
        assert r.status_code == 200
        body = r.json()
        assert body["status"] == "ok"
        assert body["version"] == "1.0.0"
        assert body["sub2api_connected"] is True
        assert body["sub2api_version"] == "0.2.26"
        assert body["admin_key_configured"] is True

        # 2. Protected endpoints reject missing/invalid auth with 401
        assert client.get("/api/dashboard").status_code == 401
        assert client.get("/api/settings").status_code == 401
        assert client.get("/api/auth/me", headers={"Authorization": "Bearer bad-jwt"}).status_code == 401
        assert client.get("/api/auth/me", headers={"X-API-Key": "wrong-key"}).status_code == 401

        # 3. Valid admin JWT passes
        r_me = client.get("/api/auth/me", headers={"Authorization": "Bearer valid-admin-jwt"})
        assert r_me.status_code == 200
        assert r_me.json()["authenticated"] is True
        assert r_me.json()["user"]["role"] == "admin"

        # 4. Valid X-API-Key passes
        r_key = client.get("/api/auth/me", headers={"X-API-Key": "test-admin-key"})
        assert r_key.status_code == 200
        assert r_key.json()["authenticated"] is True

        # 5. Standalone login (email/password & api_key)
        r_login = client.post(
            "/api/auth/login",
            json={"email": "admin@example.com", "password": "secret123"},
        )
        assert r_login.status_code == 200
        assert r_login.json()["auth_type"] == "jwt"
        assert r_login.json()["token"] == "valid-admin-jwt"

        r_login_key = client.post("/api/auth/login", json={"api_key": "test-admin-key"})
        assert r_login_key.status_code == 200
        assert r_login_key.json()["auth_type"] == "api_key"


def test_dashboard_settings_quarantine_release_stats_and_logs(tmp_path: Path) -> None:
    fake = FakeSub2APIClient()
    app = _build_test_app(tmp_path, fake)
    headers = {"Authorization": "Bearer valid-admin-jwt"}

    with TestClient(app) as client:
        # 1. Dashboard contract validation
        r_dash = client.get("/api/dashboard", headers=headers)
        assert r_dash.status_code == 200
        dash = r_dash.json()
        assert dash["sub2api_connected"] is True
        assert "scheduler" in dash
        assert dash["scheduler"]["covered_accounts"] == 2
        assert len(dash["questions"]) == 2
        assert {q["id"] for q in dash["questions"]} == {"q_ciallo", "q_candy"}
        assert len(dash["accounts"]) == 2
        acc1 = next(a for a in dash["accounts"] if a["id"] == 1)
        assert acc1["email"] == "user@example.com"
        assert acc1["plan_type"] == "plus"
        assert acc1["quota"]["five_hour_pct"] == 12.0
        assert acc1["quota"]["today_requests"] == 14
        assert "q_ciallo" in acc1["checker"]["sparklines"]
        assert "q_candy" in acc1["checker"]["sparklines"]

        # Dashboard filters
        r_f = client.get("/api/dashboard?platform=anthropic", headers=headers)
        assert r_f.status_code == 200
        assert len(r_f.json()["accounts"]) == 1
        assert r_f.json()["accounts"][0]["id"] == 2

        # 2. Settings GET & PUT
        r_set = client.get("/api/settings", headers=headers)
        assert r_set.status_code == 200
        settings = r_set.json()
        assert settings["sub2api_admin_key_set"] is True
        assert "sub2api_admin_api_key" not in settings  # Never expose raw key
        assert settings["naming"]["degraded_group_name"] == "降智隔离"
        assert settings["auto_schedule"]["cooldown_days"] == 5.0

        r_put = client.put(
            "/api/settings",
            headers=headers,
            json={"auto_schedule": {"max_concurrency": 4, "cooldown_days": 7.0}},
        )
        assert r_put.status_code == 200
        assert r_put.json()["auto_schedule"]["max_concurrency"] == 4
        assert r_put.json()["auto_schedule"]["cooldown_days"] == 7.0

        # Admin key update
        r_ak = client.post(
            "/api/settings/admin-key",
            headers=headers,
            json={"admin_api_key": "new-valid-admin-key"},
        )
        assert r_ak.status_code == 200
        assert r_ak.json()["ok"] is True

        # 3. Manual quarantine & release endpoints
        r_q = client.post(
            "/api/accounts/1/quarantine",
            headers=headers,
            json={"reason": "人工抽查确认降智", "cooldown_days": 5.0},
        )
        assert r_q.status_code == 200
        assert r_q.json()["state"]["health_state"] == "quarantined"
        assert fake.accounts[1]["schedulable"] is False
        assert "[降智隔离]" in fake.accounts[1]["notes"]

        # Dashboard reflects quarantined account
        r_dash_q = client.get("/api/dashboard?result=quarantined", headers=headers)
        assert r_dash_q.status_code == 200
        assert [a["id"] for a in r_dash_q.json()["accounts"]] == [1]
        assert r_dash_q.json()["scheduler"]["quarantined_count"] == 1

        # Release account
        r_rel = client.post(
            "/api/accounts/1/release",
            headers=headers,
            json={"restore_groups": True, "enable_schedulable": True},
        )
        assert r_rel.status_code == 200
        assert r_rel.json()["state"]["health_state"] == "normal"
        assert fake.accounts[1]["schedulable"] is True
        assert fake.accounts[1]["group_ids"] == [2, 3]
        assert fake.accounts[1]["notes"] == "原有业务备注"

        # 4. Account settings & connect-test & schedulable & scheduler toggle
        r_acc_set = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"mode": "manual", "strategy_id": "default", "custom_model": "gpt-5.4"},
        )
        assert r_acc_set.status_code == 200
        assert r_acc_set.json()["state"]["mode"] == "manual"

        r_ct = client.post("/api/accounts/1/connect-test", headers=headers)
        assert r_ct.status_code == 200
        assert r_ct.json()["ok"] is True

        r_tog = client.post("/api/scheduler/toggle", headers=headers, json={"enabled": False})
        assert r_tog.status_code == 200
        assert r_tog.json()["enabled"] is False

        # 5. Error / 503 statistics endpoint
        container = app.state.container
        now_iso = utc_now_iso()
        asyncio.run(
            container.db.save_probe_run(
                account_id=1,
                account_name="14 plus user@example.com",
                trigger_type="scheduled",
                strategy_id="default",
                overall_status="error",
                passed_count=0,
                total_count=3,
                degraded_reason="HTTP 503",
                results=[
                    {
                        "question_id": "q_ciallo",
                        "question_name": "Ciallo 暗号",
                        "question_role": "judge",
                        "prompt": "ciallo",
                        "model_used": "gpt-5.4",
                        "proxy_used": "direct",
                        "status": "error",
                        "http_status": 503,
                        "latency_ms": 1100,
                        "reason": "上游服务不可用 (HTTP 503)",
                        "error_detail": "Service Unavailable",
                        "created_at": now_iso,
                    },
                    {
                        "question_id": "q_candy",
                        "question_name": "糖果推理",
                        "question_role": "judge",
                        "prompt": "candy",
                        "model_used": "gpt-5.4",
                        "proxy_used": "direct",
                        "status": "rate_limited",
                        "http_status": 429,
                        "latency_ms": 500,
                        "reason": "上游限流 (HTTP 429)",
                        "error_detail": "Too Many Requests",
                        "created_at": now_iso,
                    },
                    {
                        "question_id": "q_ciallo",
                        "question_name": "Ciallo 暗号",
                        "question_role": "judge",
                        "prompt": "ciallo",
                        "model_used": "gpt-5.4",
                        "proxy_used": "direct",
                        "status": "error",
                        "http_status": None,
                        "latency_ms": 90000,
                        "reason": "请求异常: Timeout",
                        "error_detail": "ReadTimeout: timed out",
                        "created_at": now_iso,
                    },
                ],
                created_at=now_iso,
            )
        )

        r_stats = client.get("/api/stats/errors?hours=24", headers=headers)
        assert r_stats.status_code == 200
        stats = r_stats.json()
        assert stats["summary"]["total_probes"] == 3
        assert stats["summary"]["total_errors"] == 3
        assert stats["summary"]["count_503"] == 1
        assert stats["summary"]["count_429"] == 1
        assert stats["summary"]["count_5xx"] == 1
        assert stats["summary"]["count_timeout"] == 1
        assert len(stats["hourly_trend"]) >= 24
        assert stats["by_account"][0]["account_id"] == 1
        assert stats["by_account"][0]["count_503"] == 1
        assert len(stats["recent_errors"]) == 3

        # 6. Account history endpoint
        r_hist = client.get("/api/accounts/1/history?limit=50", headers=headers)
        assert r_hist.status_code == 200
        hist = r_hist.json()
        assert len(hist["runs"]) >= 1
        assert len(hist["question_results"]) >= 3
        assert len(hist["state_transitions"]) >= 2

        # 7. Logs endpoint
        r_logs = client.get("/api/logs?limit=50&account_id=1", headers=headers)
        assert r_logs.status_code == 200
        logs = r_logs.json()
        assert logs["total"] >= 3
        assert all(item["account_id"] == 1 for item in logs["items"])

        # 8. Schedulable, refresh-usage, batch-settings, manual-test, and single probe endpoints
        r_sched = client.post("/api/accounts/2/schedulable", headers=headers, json={"schedulable": False})
        assert r_sched.status_code == 200
        assert fake.accounts[2]["schedulable"] is False

        r_ru = client.post("/api/accounts/1/refresh-usage", headers=headers)
        assert r_ru.status_code == 200
        assert r_ru.json()["ok"] is True

        r_bs = client.post(
            "/api/accounts/batch-settings",
            headers=headers,
            json={"account_ids": [1, 2], "mode": "auto"},
        )
        assert r_bs.status_code == 200
        assert r_bs.json()["updated"] == 2

        # Mock prober for manual-test and immediate probe
        from app.models import ProbeQuestionResult

        async def mock_probe_account(account_id, questions, request_config, **kwargs):
            return [
                ProbeQuestionResult(
                    question_id=q["id"],
                    question_name=q["name"],
                    question_role=q.get("role", "judge"),
                    prompt=q["prompt"],
                    model_used="gpt-5.4",
                    proxy_used="direct",
                    status="normal",
                    http_status=200,
                    latency_ms=150,
                    raw_answer="Ciallo~(c・w<)★" if q["id"] == "q_ciallo" else "21",
                    extracted_answer="21" if q["id"] == "q_candy" else "Ciallo~(c・w<)★",
                    reason="正常",
                    created_at=utc_now_iso(),
                )
                for q in questions
            ]

        container.prober.probe_account = mock_probe_account  # type: ignore[method-assign]

        r_mt = client.post(
            "/api/manual-test",
            headers=headers,
            json={"account_id": 1, "custom_prompt": "hello", "record_to_history": True},
        )
        assert r_mt.status_code == 200
        assert r_mt.json()["ok"] is True
        assert r_mt.json()["run_id"] is not None
        assert len(r_mt.json()["results"]) == 1

        r_probe = client.post("/api/accounts/1/probe", headers=headers)
        assert r_probe.status_code == 200
        assert r_probe.json()["ok"] is True
        assert r_probe.json()["run"]["overall_status"] == "normal"

        # 9. Audit fixes verification (run before async probe-batch so no background probe writes interfere):
        # (a) checker.notes_override exposed & unchanged dashboard poll avoids redundant DB writes
        r_acc_notes = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"mode": "auto", "strategy_id": "default", "notes_override": "VIP保留备注"},
        )
        assert r_acc_notes.status_code == 200
        r_dash_notes = client.get("/api/dashboard", headers=headers)
        assert r_dash_notes.status_code == 200
        acc1_after = next(a for a in r_dash_notes.json()["accounts"] if a["id"] == 1)
        assert acc1_after["checker"]["notes_override"] == "VIP保留备注"

        write_calls = 0
        orig_update_state = container.db.update_account_state

        async def spy_update_state(account_id, **fields):
            nonlocal write_calls
            write_calls += 1
            return await orig_update_state(account_id, **fields)

        container.db.update_account_state = spy_update_state  # type: ignore[method-assign]
        try:
            r_poll = client.get("/api/dashboard", headers=headers)
            assert r_poll.status_code == 200
            assert write_calls == 0  # No DB writes when account snapshots are unchanged!
        finally:
            container.db.update_account_state = orig_update_state  # type: ignore[method-assign]

        # (b) GET /api/settings merges live Sub2API non-degraded groups into channel_policies
        client.put(
            "/api/settings",
            headers=headers,
            json={
                "channel_policies": [
                    {
                        "group_id": 2,
                        "group_name": "旧名字",
                        "platform": "openai",
                        "strategy_id": "default",
                        "enabled": False,
                    }
                ]
            },
        )
        r_set_merged = client.get("/api/settings", headers=headers)
        assert r_set_merged.status_code == 200
        policies = r_set_merged.json()["channel_policies"]
        policy_by_gid = {p["group_id"]: p for p in policies}
        assert 2 in policy_by_gid and 3 in policy_by_gid
        assert policy_by_gid[2]["group_name"] == "chatgpt测试"
        assert policy_by_gid[2]["enabled"] is False  # User toggle preserved
        assert policy_by_gid[3]["group_name"] == "plus主力"
        assert policy_by_gid[3]["enabled"] is True
        # Degraded quarantine group must NOT appear in channel_policies
        assert all(p["group_name"] != "降智隔离" for p in policies)

        # (c) GET /api/logs?level=WARN and level=WARNING both match WARN & WARNING records
        asyncio.run(container.db.add_log("WARN", "audit", "short warn entry", account_id=1))
        r_warn_short = client.get("/api/logs?level=WARN", headers=headers)
        r_warn_long = client.get("/api/logs?level=WARNING", headers=headers)
        assert r_warn_short.status_code == 200
        assert r_warn_long.status_code == 200
        levels_short = {item["level"] for item in r_warn_short.json()["items"]}
        levels_long = {item["level"] for item in r_warn_long.json()["items"]}
        assert "WARN" in levels_short and "WARNING" in levels_short
        assert levels_short == levels_long

        # (d) CORS allow_credentials is False
        r_cors = client.get("/api/health", headers={"Origin": "https://example.com"})
        assert r_cors.status_code == 200
        assert r_cors.headers.get("access-control-allow-credentials") != "true"

        r_pb = client.post("/api/accounts/probe-batch", headers=headers, json={"account_ids": [1, 2]})
        assert r_pb.status_code == 200
        assert r_pb.json()["queued"] == 2


def test_upstream_503_and_minor_degraded_api_filters_settings_actions_and_stats(tmp_path: Path) -> None:
    fake = FakeSub2APIClient()
    # Add a 3rd account so we can test upstream_503, minor_degraded, and generic error filters distinctly
    fake.accounts[1]["group_ids"] = [2]
    fake.accounts[1]["groups"] = [{"id": 2, "name": "chatgpt测试"}]
    fake.accounts[3] = {
        "id": 3,
        "name": "openai-acc-03",
        "notes": "账号3备注",
        "platform": "openai",
        "type": "oauth",
        "status": "active",
        "schedulable": True,
        "priority": 50,
        "concurrency": 2,
        "current_concurrency": 0,
        "rate_multiplier": 1.0,
        "proxy_id": None,
        "group_ids": [2],
        "groups": [{"id": 2, "name": "chatgpt测试"}],
        "extra": {},
        "credentials": {"access_token": "tok_test_3"},
        "last_used_at": None,
        "error_message": "",
    }
    app = _build_test_app(tmp_path, fake)
    headers = {"Authorization": "Bearer valid-admin-jwt"}

    with TestClient(app) as client:
        # 1. GET /api/settings exposes upstream_503 & minor naming defaults
        r_set = client.get("/api/settings", headers=headers)
        assert r_set.status_code == 200
        s = r_set.json()
        assert s["naming"]["minor_degraded_group_name"] == "微降智"
        assert s["naming"]["minor_note_tag"] == "[微降智-503观察]"
        assert s["upstream_503"]["enabled"] is True
        assert s["upstream_503"]["consecutive_threshold"] == 3
        assert s["upstream_503"]["retest_question_id"] == "q_candy"
        assert s["upstream_503"]["on_retest_pass"] == "stay_in_minor"
        assert s["upstream_503"]["stay_schedulable"] is False

        # 2. PUT /api/settings validates upstream_503 bounds and enums
        r_bad1 = client.put(
            "/api/settings",
            headers=headers,
            json={"upstream_503": {"consecutive_threshold": 0}},
        )
        assert r_bad1.status_code == 422
        r_bad2 = client.put(
            "/api/settings",
            headers=headers,
            json={"upstream_503": {"retest_wait_min": 2}},
        )
        assert r_bad2.status_code == 422
        r_bad3 = client.put(
            "/api/settings",
            headers=headers,
            json={"upstream_503": {"on_retest_pass": "invalid_mode"}},
        )
        assert r_bad3.status_code == 422
        r_bad4 = client.put(
            "/api/settings",
            headers=headers,
            json={"upstream_503": {"minor_group_mode": "invalid_group_mode"}},
        )
        assert r_bad4.status_code == 422
        r_bad5 = client.put(
            "/api/settings",
            headers=headers,
            json={"upstream_503": {"stay_recheck_min": 5}},
        )
        assert r_bad5.status_code == 422

        # Valid partial PUT updates only specified fields
        r_ok = client.put(
            "/api/settings",
            headers=headers,
            json={"upstream_503": {"consecutive_threshold": 4, "retry_interval_min": 15, "stay_schedulable": True}},
        )
        assert r_ok.status_code == 200
        u503 = r_ok.json()["upstream_503"]
        assert u503["consecutive_threshold"] == 4
        assert u503["retry_interval_min"] == 15
        assert u503["stay_schedulable"] is True
        assert u503["retest_wait_min"] == 60  # unchanged default preserved

        # 3. Put account 1 in minor_degraded (waiting), account 2 in error, account 3 in upstream_503
        r_minor = client.post(
            "/api/accounts/1/minor-degrade",
            headers=headers,
            json={"reason": "连续 503 手动观察", "retest_wait_min": 60},
        )
        assert r_minor.status_code == 200
        assert r_minor.json()["state"]["health_state"] == "minor_degraded"
        minor_gid = r_minor.json()["state"]["minor_group_id"]
        assert minor_gid is not None
        assert fake.accounts[1]["group_ids"] == [minor_gid]
        assert fake.accounts[1]["schedulable"] is False

        container = app.state.container
        from app.models import ProbeQuestionResult

        asyncio.run(
            container.state_machine.process_probe_run(
                account=fake.accounts[2],
                results=[
                    ProbeQuestionResult(
                        question_id="q_ciallo",
                        question_name="Ciallo 暗号",
                        question_role="judge",
                        prompt="ciallo",
                        model_used="claude-sonnet-4-6",
                        proxy_used="direct",
                        status="error",
                        http_status=500,
                        latency_ms=400,
                        reason="上游异常 (HTTP 500)",
                        error_detail="Internal Server Error",
                        created_at=utc_now_iso(),
                    )
                ],
            )
        )
        asyncio.run(
            container.state_machine.process_probe_run(
                account=fake.accounts[3],
                results=[
                    ProbeQuestionResult(
                        question_id="q_ciallo",
                        question_name="Ciallo 暗号",
                        question_role="judge",
                        prompt="ciallo",
                        model_used="gpt-6.2-sol",
                        proxy_used="direct",
                        status="upstream_503",
                        http_status=503,
                        latency_ms=800,
                        reason="上游返回 503 异常: Service Unavailable",
                        error_detail="Service Unavailable",
                        created_at=utc_now_iso(),
                    )
                ],
            )
        )

        # 4. Dashboard summary, minor_degraded_group_ids, account checker fields, and result filters
        r_dash = client.get("/api/dashboard", headers=headers)
        assert r_dash.status_code == 200
        dash = r_dash.json()
        assert dash["summary"]["upstream_503_count"] == 1
        assert dash["summary"]["minor_degraded_count"] == 1
        assert dash["summary"]["error_count"] == 1
        assert dash["scheduler"]["upstream_503_count"] == 1
        assert dash["scheduler"]["minor_degraded_count"] == 1
        assert minor_gid in dash["minor_degraded_group_ids"]
        assert minor_gid in dash["summary"]["minor_degraded_group_ids"]
        minor_grp = next(g for g in dash["groups"] if g["id"] == minor_gid)
        assert minor_grp["is_minor_degraded_group"] is True
        assert minor_grp["is_degraded_group"] is False

        acc1 = next(a for a in dash["accounts"] if a["id"] == 1)
        assert acc1["checker"]["health_state"] == "minor_degraded"
        assert acc1["checker"]["minor_group_id"] == minor_gid
        assert acc1["checker"]["minor_retest_status"] == "waiting"
        assert acc1["checker"]["minor_entered_at"] is not None
        assert acc1["checker"]["minor_retest_at"] is not None
        assert "连续 503" in acc1["checker"]["minor_reason"]

        acc3 = next(a for a in dash["accounts"] if a["id"] == 3)
        assert acc3["checker"]["health_state"] == "upstream_503"
        assert acc3["checker"]["consecutive_503"] == 1
        assert acc3["checker"]["last_overall_status"] == "upstream_503"

        # Filter result=upstream_503 matches account 3 (upstream_503) AND account 1 (minor_degraded waiting), NOT account 2 (error)
        r_f503 = client.get("/api/dashboard?result=upstream_503", headers=headers)
        assert r_f503.status_code == 200
        assert {a["id"] for a in r_f503.json()["accounts"]} == {1, 3}

        # Filter result=minor_degraded matches ONLY account 1
        r_fminor = client.get("/api/dashboard?result=minor_degraded", headers=headers)
        assert r_fminor.status_code == 200
        assert [a["id"] for a in r_fminor.json()["accounts"]] == [1]

        # Filter result=error matches ONLY account 2 (separate from upstream_503)
        r_ferr = client.get("/api/dashboard?result=error", headers=headers)
        assert r_ferr.status_code == 200
        assert [a["id"] for a in r_ferr.json()["accounts"]] == [2]

        # GET /api/settings excludes 微降智 group from channel_policies
        r_set2 = client.get("/api/settings", headers=headers)
        assert r_set2.status_code == 200
        assert all(p["group_name"] != "微降智" for p in r_set2.json()["channel_policies"])

        # 5. GET /api/stats/errors counts status == 'upstream_503' as 503 & 5xx
        r_stats = client.get("/api/stats/errors?hours=24", headers=headers)
        assert r_stats.status_code == 200
        stats = r_stats.json()
        assert stats["summary"]["count_503"] == 1
        assert stats["summary"]["count_5xx"] == 2  # acc 3 (503) + acc 2 (500)
        assert stats["summary"]["total_errors"] == 2
        acc3_stat = next(x for x in stats["by_account"] if x["account_id"] == 3)
        assert acc3_stat["count_503"] == 1

        # 6. POST /api/accounts/1/quarantine from minor_degraded preserves original_group_ids=[2] & cleans minor_note_tag
        r_q = client.post("/api/accounts/1/quarantine", headers=headers, json={"reason": "人工升级降智隔离"})
        assert r_q.status_code == 200
        assert r_q.json()["state"]["health_state"] == "quarantined"
        assert r_q.json()["state"]["original_group_ids"] == [2]
        assert "[微降智-503观察]" not in fake.accounts[1]["notes"]
        assert "[降智隔离]" in fake.accounts[1]["notes"]

        # 7. Release from quarantined restores [2], then minor-degrade again and 1-click POST /release restores [2]
        r_rel1 = client.post("/api/accounts/1/release", headers=headers, json={})
        assert r_rel1.status_code == 200
        assert fake.accounts[1]["group_ids"] == [2]
        assert fake.accounts[1]["schedulable"] is True

        r_minor2 = client.post("/api/accounts/1/minor-degrade", headers=headers, json={"reason": "再次观察"})
        assert r_minor2.status_code == 200
        assert fake.accounts[1]["group_ids"] == [minor_gid]
        assert fake.accounts[1]["schedulable"] is False

        r_rel2 = client.post("/api/accounts/1/release", headers=headers, json={})
        assert r_rel2.status_code == 200
        assert r_rel2.json()["state"]["health_state"] == "normal"
        assert r_rel2.json()["state"]["minor_retest_status"] is None
        assert fake.accounts[1]["group_ids"] == [2]
        assert fake.accounts[1]["schedulable"] is True
        assert fake.accounts[1]["notes"] == "原有业务备注"


def test_error_stats_counts_sse_200_overload_for_both_new_and_legacy_rows(tmp_path: Path) -> None:
    fake = FakeSub2APIClient()
    app = _build_test_app(tmp_path, fake)
    headers = {"Authorization": "Bearer valid-admin-jwt"}

    with TestClient(app) as client:
        container = app.state.container
        now_iso = utc_now_iso()
        asyncio.run(
            container.db.save_probe_run(
                account_id=1,
                account_name="14 plus user@example.com",
                trigger_type="scheduled",
                strategy_id="default",
                overall_status="upstream_503",
                passed_count=0,
                total_count=4,
                degraded_reason="SSE overload",
                results=[
                    {
                        # New format: status="upstream_503" with HTTP 200 SSE overload
                        "question_id": "q_ciallo",
                        "question_name": "Ciallo 暗号",
                        "question_role": "judge",
                        "prompt": "ciallo",
                        "model_used": "gpt-6.2-sol",
                        "proxy_used": "direct",
                        "status": "upstream_503",
                        "http_status": 200,
                        "latency_ms": 620,
                        "reason": "上游 503/过载 (SSE HTTP 200): [server_is_overloaded] Our servers are currently overloaded.",
                        "error_detail": "[server_is_overloaded] Our servers are currently overloaded. Please try again later.",
                        "created_at": now_iso,
                    },
                    {
                        # Legacy format: status="error" with HTTP 200 SSE overload message
                        "question_id": "q_candy",
                        "question_name": "糖果推理",
                        "question_role": "judge",
                        "prompt": "candy",
                        "model_used": "gpt-6.2-sol",
                        "proxy_used": "direct",
                        "status": "error",
                        "http_status": 200,
                        "latency_ms": 580,
                        "reason": "请求异常: Our servers are currently overloaded. Please try again later.",
                        "error_detail": "Our servers are currently overloaded. Please try again later.",
                        "created_at": now_iso,
                    },
                    {
                        # HTTP 429 mentioning overload -> must stay in count_429, NOT count_503
                        "question_id": "q_ciallo",
                        "question_name": "Ciallo 暗号",
                        "question_role": "judge",
                        "prompt": "ciallo",
                        "model_used": "gpt-6.2-sol",
                        "proxy_used": "direct",
                        "status": "rate_limited",
                        "http_status": 429,
                        "latency_ms": 300,
                        "reason": "上游限流 (HTTP 429): Our servers are currently overloaded",
                        "error_detail": "Our servers are currently overloaded",
                        "created_at": now_iso,
                    },
                    {
                        # HTTP 400 -> must NOT be counted in count_503
                        "question_id": "q_candy",
                        "question_name": "糖果推理",
                        "question_role": "judge",
                        "prompt": "candy",
                        "model_used": "gpt-6.2-sol",
                        "proxy_used": "direct",
                        "status": "error",
                        "http_status": 400,
                        "latency_ms": 250,
                        "reason": "上游异常 (HTTP 400): Invalid prompt",
                        "error_detail": "Invalid prompt",
                        "created_at": now_iso,
                    },
                ],
                created_at=now_iso,
            )
        )

        r_stats = client.get("/api/stats/errors?hours=24", headers=headers)
        assert r_stats.status_code == 200
        stats = r_stats.json()
        assert stats["summary"]["total_probes"] == 4
        assert stats["summary"]["total_errors"] == 4
        assert stats["summary"]["count_503"] == 2
        assert stats["summary"]["count_5xx"] == 2
        assert stats["summary"]["count_429"] == 1
        assert stats["summary"]["count_other"] == 1
        assert stats["by_account"][0]["account_id"] == 1
        assert stats["by_account"][0]["count_503"] == 2
        assert stats["by_account"][0]["count_429"] == 1


def test_pro_upgrade_api_settings_baseline_dashboard_filter_and_migration(tmp_path: Path) -> None:
    import sqlite3
    from datetime import datetime, timedelta, timezone

    from app.database import Database
    from app.utils import to_iso

    now_utc = datetime.now(timezone.utc)
    created_15d_ago = to_iso(now_utc - timedelta(days=15))
    ops_502_2d_ago = to_iso(now_utc - timedelta(days=2))

    fake = FakeSub2APIClient()
    # Account 1: OpenAI OAuth plus, created 15d ago -> eligible
    fake.accounts[1]["created_at"] = created_15d_ago
    # Account 2: Anthropic apikey -> not_applicable
    # Account 3: OpenAI OAuth pro (Pro200), created 15d ago -> eligible for Pro500
    fake.accounts[3] = {
        "id": 3,
        "name": "pro-acc-03",
        "notes": "",
        "platform": "openai",
        "type": "oauth",
        "status": "active",
        "schedulable": True,
        "priority": 50,
        "concurrency": 2,
        "current_concurrency": 0,
        "rate_multiplier": 1.0,
        "proxy_id": None,
        "group_ids": [2],
        "groups": [{"id": 2, "name": "chatgpt测试"}],
        "extra": {"plan_type": "pro"},
        "credentials": {"access_token": "tok_3"},
        "created_at": created_15d_ago,
        "error_message": "",
    }
    # Account 4: OpenAI OAuth plus, created 15d ago, but had production ops 502 2d ago -> tracking
    fake.accounts[4] = {
        "id": 4,
        "name": "plus-ops502-04",
        "notes": "",
        "platform": "openai",
        "type": "oauth",
        "status": "active",
        "schedulable": True,
        "priority": 50,
        "concurrency": 2,
        "current_concurrency": 0,
        "rate_multiplier": 1.0,
        "proxy_id": None,
        "group_ids": [2],
        "groups": [{"id": 2, "name": "chatgpt测试"}],
        "extra": {"plan_type": "plus"},
        "credentials": {"access_token": "tok_4"},
        "created_at": created_15d_ago,
        "error_message": "",
    }
    # Account 5: OpenAI OAuth pro500 -> already_pro (maxed out)
    fake.accounts[5] = {
        "id": 5,
        "name": "pro500-acc-05",
        "notes": "",
        "platform": "openai",
        "type": "oauth",
        "status": "active",
        "schedulable": True,
        "priority": 50,
        "concurrency": 2,
        "current_concurrency": 0,
        "rate_multiplier": 1.0,
        "proxy_id": None,
        "group_ids": [2],
        "groups": [{"id": 2, "name": "chatgpt测试"}],
        "extra": {"plan_type": "pro500"},
        "credentials": {"access_token": "tok_5"},
        "created_at": created_15d_ago,
        "error_message": "",
    }
    fake.upstream_502_by_account = {
        4: {"last_at": ops_502_2d_ago, "count": 1, "last_message": "Upstream 502 Bad Gateway"}
    }

    app = _build_test_app(tmp_path / "api_data", fake)
    headers = {"Authorization": "Bearer valid-admin-jwt"}

    with TestClient(app) as client:
        # 1. GET /api/settings exposes pro_upgrade defaults
        r_set = client.get("/api/settings", headers=headers)
        assert r_set.status_code == 200
        pro_cfg = r_set.json()["pro_upgrade"]
        assert pro_cfg["enabled"] is True
        assert pro_cfg["required_days"] == 8
        assert pro_cfg["pro500_required_days"] == 8
        assert pro_cfg["timezone"] == "Asia/Hong_Kong"
        assert pro_cfg["day_calc_mode"] == "calendar_days"
        assert pro_cfg["reset_on_degraded"] is True
        assert pro_cfg["reset_on_502"] is True
        assert pro_cfg["reset_on_503"] is False
        assert pro_cfg["include_sub2api_ops_502"] is True

        # 2. PUT /api/settings validates pro_upgrade bounds/enums (including pro500_required_days)
        assert client.put("/api/settings", headers=headers, json={"pro_upgrade": {"required_days": 0}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"pro_upgrade": {"required_days": 91}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"pro_upgrade": {"pro500_required_days": 0}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"pro_upgrade": {"pro500_required_days": 91}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"pro_upgrade": {"day_calc_mode": "weeks"}}).status_code == 422
        assert client.put("/api/settings", headers=headers, json={"pro_upgrade": {"timezone": "   "}}).status_code == 422

        r_put_pro = client.put(
            "/api/settings",
            headers=headers,
            json={
                "pro_upgrade": {
                    "required_days": 10,
                    "pro500_required_days": 20,
                    "day_calc_mode": "exact_hours",
                    "reset_on_503": True,
                }
            },
        )
        assert r_put_pro.status_code == 200
        updated_pro = r_put_pro.json()["pro_upgrade"]
        assert updated_pro["required_days"] == 10
        assert updated_pro["pro500_required_days"] == 20
        assert updated_pro["day_calc_mode"] == "exact_hours"
        assert updated_pro["reset_on_503"] is True
        assert updated_pro["reset_on_502"] is True  # unchanged default preserved

        # With pro500_required_days=20, 15d-old Pro200 account 3 is tracking (not eligible), while 15d-old Plus account 1 is eligible
        r_dash_custom_days = client.get("/api/dashboard", headers=headers)
        assert r_dash_custom_days.status_code == 200
        dash_cd = r_dash_custom_days.json()
        assert dash_cd["summary"]["pro200_eligible_count"] == 1
        assert dash_cd["summary"]["pro500_eligible_count"] == 0
        by_id_cd = {a["id"]: a for a in dash_cd["accounts"]}
        assert by_id_cd[1]["pro_upgrade"]["required_days"] == 10
        assert by_id_cd[1]["pro_upgrade"]["status"] == "eligible"
        assert by_id_cd[3]["pro_upgrade"]["required_days"] == 20
        assert by_id_cd[3]["pro_upgrade"]["status"] == "tracking"
        assert by_id_cd[3]["pro_upgrade"]["target_tier"] == "pro500"

        # Restore 8-day calendar_days for dashboard assertions
        client.put(
            "/api/settings",
            headers=headers,
            json={
                "pro_upgrade": {
                    "required_days": 8,
                    "pro500_required_days": 8,
                    "day_calc_mode": "calendar_days",
                    "reset_on_503": False,
                }
            },
        )

        # 3. Dashboard exposes two-stage pro_upgrade, all 4 new summary counts, backward-compat counts, and filters
        r_dash = client.get("/api/dashboard", headers=headers)
        assert r_dash.status_code == 200
        dash = r_dash.json()
        assert dash["summary"]["pro200_eligible_count"] == 1
        assert dash["summary"]["pro500_eligible_count"] == 1
        assert dash["summary"]["pro200_count"] == 1
        assert dash["summary"]["pro500_count"] == 1
        assert dash["summary"]["pro_eligible_count"] == 1
        assert dash["summary"]["pro_already_pro_count"] == 2

        by_id = {a["id"]: a for a in dash["accounts"]}
        assert by_id[1]["pro_upgrade"]["status"] == "eligible"
        assert by_id[1]["pro_upgrade"]["current_tier"] == "plus"
        assert by_id[1]["pro_upgrade"]["target_tier"] == "pro200"
        assert by_id[1]["pro_upgrade"]["tier_source"] == "auto"
        assert by_id[1]["checker"]["pro_baseline_at"] is None
        assert by_id[1]["checker"]["pro_tier_override"] is None
        assert by_id[1]["checker"]["pro_tier_changed_at"] is None

        assert by_id[2]["pro_upgrade"]["status"] == "not_applicable"
        assert by_id[2]["pro_upgrade"]["current_tier"] == "other"
        assert by_id[2]["pro_upgrade"]["target_tier"] is None

        assert by_id[3]["pro_upgrade"]["status"] == "eligible"
        assert by_id[3]["pro_upgrade"]["current_tier"] == "pro200"
        assert by_id[3]["pro_upgrade"]["target_tier"] == "pro500"
        assert by_id[3]["pro_upgrade"]["tier_source"] == "auto"

        assert by_id[4]["pro_upgrade"]["status"] == "tracking"
        assert by_id[4]["pro_upgrade"]["current_tier"] == "plus"
        assert by_id[4]["pro_upgrade"]["target_tier"] == "pro200"
        assert by_id[4]["pro_upgrade"]["last_reset_reason"] == "生产上游 502"

        assert by_id[5]["pro_upgrade"]["status"] == "already_pro"
        assert by_id[5]["pro_upgrade"]["current_tier"] == "pro500"
        assert by_id[5]["pro_upgrade"]["target_tier"] is None

        r_elig_legacy = client.get("/api/dashboard?result=pro_eligible", headers=headers)
        assert r_elig_legacy.status_code == 200
        assert [a["id"] for a in r_elig_legacy.json()["accounts"]] == [1]

        r_elig_200 = client.get("/api/dashboard?result=pro200_eligible", headers=headers)
        assert r_elig_200.status_code == 200
        assert [a["id"] for a in r_elig_200.json()["accounts"]] == [1]

        r_elig_500 = client.get("/api/dashboard?result=pro500_eligible", headers=headers)
        assert r_elig_500.status_code == 200
        assert [a["id"] for a in r_elig_500.json()["accounts"]] == [3]

        # 4. PUT /api/accounts/{id}/settings validates & persists pro_baseline_at (set, clear, invalid 422)
        client.put("/api/accounts/1/settings", headers=headers, json={"mode": "manual", "strategy_id": "default"})
        r_bad_date = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_baseline_at": "2026-02-30"},
        )
        assert r_bad_date.status_code == 422

        recent_date = (now_utc - timedelta(days=1)).strftime("%Y-%m-%d")
        r_set_base = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_baseline_at": recent_date},
        )
        assert r_set_base.status_code == 200
        assert r_set_base.json()["state"]["pro_baseline_at"] == recent_date
        assert r_set_base.json()["state"]["mode"] == "manual"  # Partial update did NOT clobber mode

        # Now account 1 has baseline 1 day ago -> no longer eligible
        r_dash2 = client.get("/api/dashboard?result=pro_eligible", headers=headers)
        assert r_dash2.status_code == 200
        assert r_dash2.json()["accounts"] == []
        assert r_dash2.json()["summary"]["pro_eligible_count"] == 0

        r_dash2_all = client.get("/api/dashboard", headers=headers)
        acc1_custom = next(a for a in r_dash2_all.json()["accounts"] if a["id"] == 1)
        assert acc1_custom["checker"]["pro_baseline_at"] == recent_date
        assert acc1_custom["pro_upgrade"]["is_custom_baseline"] is True
        assert acc1_custom["pro_upgrade"]["status"] == "tracking"

        # Clear pro_baseline_at with empty string -> restores created_at baseline -> eligible again
        r_clear = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_baseline_at": ""},
        )
        assert r_clear.status_code == 200
        assert r_clear.json()["state"]["pro_baseline_at"] is None
        r_dash3 = client.get("/api/dashboard?result=pro_eligible", headers=headers)
        assert [a["id"] for a in r_dash3.json()["accounts"]] == [1]

        # 4b. PUT /api/accounts/{id}/settings validates & persists pro_tier_override (HTTP 400 on invalid, auto pro_tier_changed_at)
        r_bad_tier = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_tier_override": "ultra"},
        )
        assert r_bad_tier.status_code == 400

        # Switching Plus account 1 (15d old, no baseline) to pro200 auto-sets pro_tier_changed_at -> starts 0/8 countdown!
        r_to_pro200 = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_tier_override": "PRO200"},
        )
        assert r_to_pro200.status_code == 200
        assert r_to_pro200.json()["state"]["pro_tier_override"] == "pro200"
        first_changed_at = r_to_pro200.json()["state"]["pro_tier_changed_at"]
        assert first_changed_at is not None

        r_dash_ovr = client.get("/api/dashboard", headers=headers)
        assert r_dash_ovr.status_code == 200
        acc1_ovr = next(a for a in r_dash_ovr.json()["accounts"] if a["id"] == 1)
        assert acc1_ovr["pro_upgrade"]["current_tier"] == "pro200"
        assert acc1_ovr["pro_upgrade"]["target_tier"] == "pro500"
        assert acc1_ovr["pro_upgrade"]["tier_source"] == "override"
        assert acc1_ovr["pro_upgrade"]["status"] == "tracking"
        assert acc1_ovr["pro_upgrade"]["clean_days"] == 0
        assert acc1_ovr["pro_upgrade"]["remaining_days"] == 8
        assert acc1_ovr["checker"]["pro_tier_override"] == "pro200"
        assert acc1_ovr["checker"]["pro_tier_changed_at"] == first_changed_at
        assert r_dash_ovr.json()["summary"]["pro200_count"] == 2
        assert r_dash_ovr.json()["summary"]["pro200_eligible_count"] == 0
        assert r_dash_ovr.json()["summary"]["pro500_eligible_count"] == 1

        # Saving again while still pro200 preserves pro_tier_changed_at
        r_resave = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"mode": "auto", "pro_tier_override": "pro200"},
        )
        assert r_resave.status_code == 200
        assert r_resave.json()["state"]["pro_tier_changed_at"] == first_changed_at

        # Switching to pro500 -> already_pro
        r_to_pro500 = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_tier_override": "pro500"},
        )
        assert r_to_pro500.status_code == 200
        r_dash_p500 = client.get("/api/dashboard", headers=headers)
        acc1_p500 = next(a for a in r_dash_p500.json()["accounts"] if a["id"] == 1)
        assert acc1_p500["pro_upgrade"]["status"] == "already_pro"
        assert acc1_p500["pro_upgrade"]["current_tier"] == "pro500"
        assert acc1_p500["pro_upgrade"]["target_tier"] is None
        assert r_dash_p500.json()["summary"]["pro500_count"] == 2

        # Clearing override via "auto" restores auto-detected plus -> eligible for pro200 again
        r_auto = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_tier_override": "auto"},
        )
        assert r_auto.status_code == 200
        assert r_auto.json()["state"]["pro_tier_override"] is None

        # Switching to pro200 WITH explicit custom pro_baseline_at (10d ago) -> eligible for pro500 immediately!
        ten_days_ago_date = (now_utc - timedelta(days=10)).strftime("%Y-%m-%d")
        r_ovr_with_base = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_tier_override": "pro200", "pro_baseline_at": ten_days_ago_date},
        )
        assert r_ovr_with_base.status_code == 200
        r_dash_ovr_base = client.get("/api/dashboard?result=pro500_eligible", headers=headers)
        assert {a["id"] for a in r_dash_ovr_base.json()["accounts"]} == {1, 3}

        # Clear override and baseline back to clean auto Plus state
        client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_tier_override": "", "pro_baseline_at": ""},
        )
        r_dash_restored = client.get("/api/dashboard?result=pro200_eligible", headers=headers)
        assert [a["id"] for a in r_dash_restored.json()["accounts"]] == [1]
        assert r_dash_restored.json()["accounts"][0]["checker"]["pro_tier_changed_at"] is None

        # 4c. Automatic Sub2API Plus -> Pro200 transition records pro_tier_changed_at and resets Pro500 countdown to 0/8!
        fake.accounts[1]["extra"]["chatgpt_plan_type"] = "pro"
        r_dash_auto_up = client.get("/api/dashboard", headers=headers)
        assert r_dash_auto_up.status_code == 200
        dash_up = r_dash_auto_up.json()
        acc1_up = next(a for a in dash_up["accounts"] if a["id"] == 1)
        assert acc1_up["pro_upgrade"]["current_tier"] == "pro200"
        assert acc1_up["pro_upgrade"]["target_tier"] == "pro500"
        assert acc1_up["pro_upgrade"]["tier_source"] == "auto"
        assert acc1_up["pro_upgrade"]["status"] == "tracking"
        assert acc1_up["pro_upgrade"]["clean_days"] == 0
        assert acc1_up["pro_upgrade"]["remaining_days"] == 8
        assert acc1_up["checker"]["pro_tier_changed_at"] is not None
        assert dash_up["summary"]["pro200_count"] == 2
        assert dash_up["summary"]["pro500_eligible_count"] == 1  # Only account 3, NOT newly upgraded account 1!

        # Graceful degradation if get_upstream_502_by_account raises
        async def broken_ops_502(*args, **kwargs):
            raise RuntimeError("boom")

        fake.get_upstream_502_by_account = broken_ops_502  # type: ignore[method-assign]
        r_dash_degraded_ops = client.get("/api/dashboard", headers=headers)
        assert r_dash_degraded_ops.status_code == 200

    # 5. Idempotent SQLite migration adds pro_baseline_at column to legacy DB
    legacy_db_path = tmp_path / "legacy_pro.db"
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
        VALUES (7, 'normal', 'auto', '2026-12-01T00:00:00Z');
        """
    )
    con.commit()
    con.close()

    async def _verify_migration() -> None:
        db = Database(legacy_db_path)
        await db.init()
        st = await db.get_account_state(7)
        assert st is not None
        assert "pro_baseline_at" in st
        assert "pro_tier_override" in st
        assert "pro_detected_tier" in st
        assert "pro_tier_changed_at" in st
        assert "pro_tier_changed_tier" in st
        assert st["pro_baseline_at"] is None
        assert st["pro_tier_override"] is None
        assert st["pro_detected_tier"] is None
        assert st["pro_tier_changed_at"] is None
        assert st["pro_tier_changed_tier"] is None
        updated = await db.update_account_state(
            7,
            pro_baseline_at="2026-12-03",
            pro_tier_override="pro200",
            pro_detected_tier="plus",
            pro_tier_changed_at="2026-12-10T00:00:00Z",
            pro_tier_changed_tier="pro200",
        )
        assert updated["pro_baseline_at"] == "2026-12-03"
        assert updated["pro_tier_override"] == "pro200"
        assert updated["pro_detected_tier"] == "plus"
        assert updated["pro_tier_changed_at"] == "2026-12-10T00:00:00Z"
        assert updated["pro_tier_changed_tier"] == "pro200"
        all_settings = await db.get_all_settings()
        assert all_settings["pro_upgrade"]["required_days"] == 8
        assert all_settings["pro_upgrade"]["pro500_required_days"] == 8
        await db.close()

        # Re-init is idempotent and retains all pro_* columns
        db2 = Database(legacy_db_path)
        await db2.init()
        st2 = await db2.get_account_state(7)
        assert st2 is not None
        assert st2["pro_baseline_at"] == "2026-12-03"
        assert st2["pro_tier_override"] == "pro200"
        assert st2["pro_detected_tier"] == "plus"
        assert st2["pro_tier_changed_at"] == "2026-12-10T00:00:00Z"
        assert st2["pro_tier_changed_tier"] == "pro200"
        # Legacy DB seamlessly stores and reads pro100 tier values without errors
        st3 = await db2.update_account_state(7, pro_tier_override="pro100", pro_detected_tier="pro100")
        assert st3["pro_tier_override"] == "pro100"
        assert st3["pro_detected_tier"] == "pro100"
        await db2.close()

    asyncio.run(_verify_migration())


def test_pro100_pro200_pro500_classification_filters_overrides_and_transitions(tmp_path: Path) -> None:
    from datetime import datetime, timedelta, timezone

    from app.utils import to_iso

    now_utc = datetime.now(timezone.utc)
    created_15d_ago = to_iso(now_utc - timedelta(days=15))
    created_3d_ago = to_iso(now_utc - timedelta(days=3))

    def _mk_oauth(aid: int, name: str, *, plan_type: str | None = None, created_at: str = created_15d_ago) -> dict:
        extra = {"plan_type": plan_type} if plan_type is not None else {}
        return {
            "id": aid,
            "name": name,
            "notes": "",
            "platform": "openai",
            "type": "oauth",
            "status": "active",
            "schedulable": True,
            "priority": 50,
            "concurrency": 2,
            "current_concurrency": 0,
            "rate_multiplier": 1.0,
            "proxy_id": None,
            "group_ids": [2],
            "groups": [{"id": 2, "name": "chatgpt测试"}],
            "extra": extra,
            "credentials": {"access_token": f"tok_{aid}"},
            "created_at": created_at,
            "error_message": "",
        }

    fake = FakeSub2APIClient()
    # Account 1: Plus (15d old -> eligible for Pro200)
    fake.accounts[1]["created_at"] = created_15d_ago
    # Account 2: Anthropic apikey (other -> not_applicable)
    # Account 3: Pro100 via OpenAI wire value "prolite" (15d old -> eligible for Pro200)
    fake.accounts[3] = _mk_oauth(3, "acc-03 user@example.com", plan_type="prolite", created_at=created_15d_ago)
    # Account 4: Pro100 via name heuristic (3d old -> tracking toward Pro200)
    fake.accounts[4] = _mk_oauth(4, "14 pro-lite user@example.com", plan_type=None, created_at=created_3d_ago)
    # Account 5: Pro200 via wire value "pro" (15d old -> eligible for Pro500)
    fake.accounts[5] = _mk_oauth(5, "acc-05 user@example.com", plan_type="pro", created_at=created_15d_ago)
    # Account 6: Pro500 via wire value "promax" (already_pro)
    fake.accounts[6] = _mk_oauth(6, "acc-06 user@example.com", plan_type="promax", created_at=created_15d_ago)
    # Account 7: Pro500 via name heuristic "promax" (already_pro)
    fake.accounts[7] = _mk_oauth(7, "acc_promax_07 user@example.com", plan_type=None, created_at=created_15d_ago)

    app = _build_test_app(tmp_path / "pro_tiers_api", fake)
    headers = {"Authorization": "Bearer valid-admin-jwt"}

    with TestClient(app) as client:
        # 1. Verify summary counts & per-account normalization
        r_dash = client.get("/api/dashboard", headers=headers)
        assert r_dash.status_code == 200
        dash = r_dash.json()
        summary = dash["summary"]
        assert summary["pro100_count"] == 2
        assert summary["pro200_count"] == 1
        assert summary["pro500_count"] == 2
        assert summary["pro_already_pro_count"] == 5
        assert summary["pro200_eligible_count"] == 2  # acc 1 (plus) + acc 3 (pro100)
        assert summary["pro_eligible_count"] == 2
        assert summary["pro500_eligible_count"] == 1  # acc 5 (pro200)

        by_id = {a["id"]: a for a in dash["accounts"]}
        assert by_id[3]["plan_type"] == "pro100"
        assert by_id[3]["pro_upgrade"]["current_tier"] == "pro100"
        assert by_id[3]["pro_upgrade"]["target_tier"] == "pro200"
        assert by_id[3]["pro_upgrade"]["status"] == "eligible"

        assert by_id[4]["plan_type"] == "pro100"
        assert by_id[4]["pro_upgrade"]["current_tier"] == "pro100"
        assert by_id[4]["pro_upgrade"]["target_tier"] == "pro200"
        assert by_id[4]["pro_upgrade"]["status"] == "tracking"

        assert by_id[5]["plan_type"] == "pro"
        assert by_id[5]["pro_upgrade"]["current_tier"] == "pro200"
        assert by_id[5]["pro_upgrade"]["target_tier"] == "pro500"
        assert by_id[5]["pro_upgrade"]["status"] == "eligible"

        assert by_id[6]["plan_type"] == "pro500"
        assert by_id[6]["pro_upgrade"]["current_tier"] == "pro500"
        assert by_id[6]["pro_upgrade"]["target_tier"] is None
        assert by_id[6]["pro_upgrade"]["status"] == "already_pro"

        assert by_id[7]["plan_type"] == "pro500"
        assert by_id[7]["pro_upgrade"]["current_tier"] == "pro500"
        assert by_id[7]["pro_upgrade"]["status"] == "already_pro"

        # 2. Verify new classification filters (pro100 / pro200 / pro500) + legacy eligibility filters
        assert {a["id"] for a in client.get("/api/dashboard?result=pro100", headers=headers).json()["accounts"]} == {3, 4}
        assert {a["id"] for a in client.get("/api/dashboard?result=pro200", headers=headers).json()["accounts"]} == {5}
        assert {a["id"] for a in client.get("/api/dashboard?result=pro500", headers=headers).json()["accounts"]} == {6, 7}
        assert {a["id"] for a in client.get("/api/dashboard?result=pro_eligible", headers=headers).json()["accounts"]} == {1, 3}
        assert {a["id"] for a in client.get("/api/dashboard?result=pro200_eligible", headers=headers).json()["accounts"]} == {1, 3}
        assert {a["id"] for a in client.get("/api/dashboard?result=pro500_eligible", headers=headers).json()["accounts"]} == {5}

        # 3. Manual pro_tier_override="pro100" sets pro_tier_changed_at, preserves on re-save, and clears on auto
        r_ovr = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_tier_override": "PRO100"},
        )
        assert r_ovr.status_code == 200
        assert r_ovr.json()["state"]["pro_tier_override"] == "pro100"
        ovr_changed_at = r_ovr.json()["state"]["pro_tier_changed_at"]
        assert ovr_changed_at is not None

        r_dash_ovr = client.get("/api/dashboard?result=pro100", headers=headers)
        assert {a["id"] for a in r_dash_ovr.json()["accounts"]} == {1, 3, 4}
        acc1_ovr = next(a for a in r_dash_ovr.json()["accounts"] if a["id"] == 1)
        assert acc1_ovr["pro_upgrade"]["current_tier"] == "pro100"
        assert acc1_ovr["pro_upgrade"]["tier_source"] == "override"
        assert acc1_ovr["pro_upgrade"]["status"] == "tracking"
        assert acc1_ovr["pro_upgrade"]["clean_days"] == 0
        assert r_dash_ovr.json()["summary"]["pro100_count"] == 3

        # Re-saving same pro100 override keeps pro_tier_changed_at intact
        r_resave = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"mode": "auto", "pro_tier_override": "pro100"},
        )
        assert r_resave.status_code == 200
        assert r_resave.json()["state"]["pro_tier_changed_at"] == ovr_changed_at

        # Reverting back to auto restores plus and clears pro_tier_changed_at
        r_auto = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_tier_override": "auto"},
        )
        assert r_auto.status_code == 200
        assert r_auto.json()["state"]["pro_tier_override"] is None
        assert r_auto.json()["state"]["pro_tier_changed_at"] is None

        # 4. Automatic Plus -> Pro100 transition records pro_tier_changed_at ONCE and never overwrites on refresh
        fake.accounts[1]["extra"]["chatgpt_plan_type"] = "prolite"
        r_up1 = client.get("/api/dashboard", headers=headers)
        assert r_up1.status_code == 200
        acc1_p100 = next(a for a in r_up1.json()["accounts"] if a["id"] == 1)
        assert acc1_p100["pro_upgrade"]["current_tier"] == "pro100"
        assert acc1_p100["pro_upgrade"]["target_tier"] == "pro200"
        assert acc1_p100["pro_upgrade"]["status"] == "tracking"
        assert acc1_p100["pro_upgrade"]["clean_days"] == 0
        p100_changed_at = acc1_p100["checker"]["pro_tier_changed_at"]
        assert p100_changed_at is not None

        # Polling dashboard again must NOT overwrite pro_tier_changed_at and must perform 0 DB writes
        container = app.state.container
        write_calls = 0
        orig_update_state = container.db.update_account_state

        async def spy_update_state(account_id, **fields):
            nonlocal write_calls
            write_calls += 1
            return await orig_update_state(account_id, **fields)

        container.db.update_account_state = spy_update_state  # type: ignore[method-assign]
        try:
            r_up1_poll = client.get("/api/dashboard", headers=headers)
            assert r_up1_poll.status_code == 200
            acc1_poll = next(a for a in r_up1_poll.json()["accounts"] if a["id"] == 1)
            assert acc1_poll["checker"]["pro_tier_changed_at"] == p100_changed_at
            assert write_calls == 0
        finally:
            container.db.update_account_state = orig_update_state  # type: ignore[method-assign]

        # 5. Subsequent automatic Pro100 -> Pro200 transition updates pro_tier_changed_at for Pro500 countdown
        asyncio.run(
            container.db.update_account_state(
                1,
                pro_tier_changed_at=to_iso(now_utc - timedelta(days=10)),
            )
        )
        fake.accounts[1]["extra"]["chatgpt_plan_type"] = "pro"
        r_up2 = client.get("/api/dashboard", headers=headers)
        assert r_up2.status_code == 200
        acc1_p200 = next(a for a in r_up2.json()["accounts"] if a["id"] == 1)
        assert acc1_p200["pro_upgrade"]["current_tier"] == "pro200"
        assert acc1_p200["pro_upgrade"]["target_tier"] == "pro500"
        assert acc1_p200["pro_upgrade"]["status"] == "tracking"
        assert acc1_p200["pro_upgrade"]["clean_days"] == 0
        p200_changed_at = acc1_p200["checker"]["pro_tier_changed_at"]
        assert p200_changed_at is not None
        assert p200_changed_at != to_iso(now_utc - timedelta(days=10))

        # Re-polling dashboard preserves p200_changed_at without overwriting
        r_up2_poll = client.get("/api/dashboard", headers=headers)
        acc1_p200_poll = next(a for a in r_up2_poll.json()["accounts"] if a["id"] == 1)
        assert acc1_p200_poll["checker"]["pro_tier_changed_at"] == p200_changed_at


def test_pro_tier_regression_override_revert_downgrade_and_disconnect(tmp_path: Path) -> None:
    import copy as _copy
    from datetime import datetime, timedelta, timezone

    from app.utils import to_iso

    now_utc = datetime.now(timezone.utc)
    created_15d_ago = to_iso(now_utc - timedelta(days=15))
    t1_old = to_iso(now_utc - timedelta(days=10))

    def _mk_oauth(aid: int, name: str, *, extra: dict | None = None) -> dict:
        return {
            "id": aid,
            "name": name,
            "notes": "",
            "platform": "openai",
            "type": "oauth",
            "status": "active",
            "schedulable": True,
            "priority": 50,
            "concurrency": 2,
            "current_concurrency": 0,
            "rate_multiplier": 1.0,
            "proxy_id": None,
            "group_ids": [2],
            "groups": [{"id": 2, "name": "chatgpt测试"}],
            "extra": extra if extra is not None else {},
            "credentials": {"access_token": f"tok_{aid}"},
            "created_at": created_15d_ago,
            "error_message": "",
        }

    fake = FakeSub2APIClient()
    # Account 1: Plus (15d old) -> used for NEW-P2-3 active override protection
    fake.accounts[1]["created_at"] = created_15d_ago
    # Account 12: Auto Pro100 (15d old) -> accidental override=pro200 -> revert to auto
    fake.accounts[12] = _mk_oauth(12, "auto-pro100-12", extra={"chatgpt_plan_type": "prolite"})
    # Account 13: Auto Pro200 -> downgrade/step-down tests (pro200->pro100, pro500->pro200, pro100->plus)
    fake.accounts[13] = _mk_oauth(13, "downgrade-13", extra={"chatgpt_plan_type": "pro"})
    # Account 14: Plus -> auto upgrade to Pro200 -> NEW-P2-1 accidental override to pro500/plus preserves auto timestamp
    fake.accounts[14] = _mk_oauth(14, "auto-upgrade-protect-14", extra={"chatgpt_plan_type": "plus"})

    app = _build_test_app(tmp_path / "pro_regression", fake)
    headers = {"Authorization": "Bearer valid-admin-jwt"}

    with TestClient(app) as client:
        container = app.state.container

        r_dash1 = client.get("/api/dashboard", headers=headers)
        assert r_dash1.status_code == 200
        by_id1 = {a["id"]: a for a in r_dash1.json()["accounts"]}

        # 1. Auto Pro100 (15d) -> accidental PUT override="pro200" -> PUT override="" restores 15d Pro200 eligibility
        assert by_id1[12]["pro_upgrade"]["current_tier"] == "pro100"
        assert by_id1[12]["pro_upgrade"]["status"] == "eligible"

        r_mis = client.put(
            "/api/accounts/12/settings",
            headers=headers,
            json={"pro_tier_override": "pro200"},
        )
        assert r_mis.status_code == 200
        assert r_mis.json()["state"]["pro_tier_changed_at"] is not None
        assert r_mis.json()["state"]["pro_tier_changed_tier"] == "pro200"

        r_rev = client.put(
            "/api/accounts/12/settings",
            headers=headers,
            json={"pro_tier_override": ""},
        )
        assert r_rev.status_code == 200
        assert r_rev.json()["state"]["pro_tier_override"] is None
        assert r_rev.json()["state"]["pro_tier_changed_at"] is None
        assert r_rev.json()["state"]["pro_tier_changed_tier"] is None

        r_dash_12 = client.get("/api/dashboard", headers=headers)
        acc12 = next(a for a in r_dash_12.json()["accounts"] if a["id"] == 12)
        assert acc12["pro_upgrade"]["current_tier"] == "pro100"
        assert acc12["pro_upgrade"]["target_tier"] == "pro200"
        assert acc12["pro_upgrade"]["status"] == "eligible"
        assert acc12["pro_upgrade"]["clean_days"] >= 14

        # 2. [NEW-P2-3] Plus + active override="pro200" (T1) -> remote upgrades to prolite (pro100):
        #    pro_detected_tier updates to "pro100", but T1 & pro_tier_changed_tier="pro200" MUST stay intact!
        r_ovr_p200 = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_tier_override": "pro200"},
        )
        assert r_ovr_p200.status_code == 200
        assert r_ovr_p200.json()["state"]["pro_tier_changed_tier"] == "pro200"
        asyncio.run(
            container.db.update_account_state(
                1,
                pro_tier_changed_at=t1_old,
                pro_tier_changed_tier="pro200",
            )
        )

        # Remote Sub2API upgrades account 1 from plus -> prolite (pro100) while override="pro200" is active
        fake.accounts[1]["extra"]["chatgpt_plan_type"] = "prolite"
        r_dash_ovr_keep = client.get("/api/dashboard", headers=headers)
        assert r_dash_ovr_keep.status_code == 200
        acc1_keep = next(a for a in r_dash_ovr_keep.json()["accounts"] if a["id"] == 1)
        assert acc1_keep["pro_upgrade"]["current_tier"] == "pro200"
        assert acc1_keep["pro_upgrade"]["tier_source"] == "override"
        assert acc1_keep["checker"]["pro_tier_changed_at"] == t1_old
        assert acc1_keep["checker"]["pro_tier_changed_tier"] == "pro200"
        st1_mid = asyncio.run(container.db.get_account_state(1))
        assert st1_mid is not None and st1_mid["pro_detected_tier"] == "pro100"
        r_logs_1 = client.get("/api/logs?account_id=1&category=pro_upgrade", headers=headers)
        assert r_logs_1.json()["items"] == []

        # Admin clears override ("") -> owner_tier ("pro200") != detected_tier ("pro100") clears stale override timer!
        r_clr_1 = client.put(
            "/api/accounts/1/settings",
            headers=headers,
            json={"pro_tier_override": ""},
        )
        assert r_clr_1.status_code == 200
        assert r_clr_1.json()["state"]["pro_tier_override"] is None
        assert r_clr_1.json()["state"]["pro_tier_changed_at"] is None
        assert r_clr_1.json()["state"]["pro_tier_changed_tier"] is None

        r_dash_1_auto = client.get("/api/dashboard", headers=headers)
        acc1_auto = next(a for a in r_dash_1_auto.json()["accounts"] if a["id"] == 1)
        assert acc1_auto["pro_upgrade"]["current_tier"] == "pro100"
        assert acc1_auto["pro_upgrade"]["target_tier"] == "pro200"
        assert acc1_auto["pro_upgrade"]["status"] == "eligible"

        # 3. [NEW-P2-1] Auto-upgraded Pro200 account (has real pro_tier_changed_at=T):
        #    accidental override to pro500 or plus and revert back to auto MUST preserve T losslessly!
        fake.accounts[14]["extra"]["chatgpt_plan_type"] = "pro"
        r_dash_14_up = client.get("/api/dashboard", headers=headers)
        assert r_dash_14_up.status_code == 200
        acc14_up = next(a for a in r_dash_14_up.json()["accounts"] if a["id"] == 14)
        real_t = acc14_up["checker"]["pro_tier_changed_at"]
        assert real_t is not None
        assert acc14_up["checker"]["pro_tier_changed_tier"] == "pro200"
        assert acc14_up["pro_upgrade"]["status"] == "tracking"
        assert acc14_up["pro_upgrade"]["clean_days"] == 0

        # Accidental override to pro500 -> preserves real_t; revert to auto -> still real_t
        r_14_p500 = client.put("/api/accounts/14/settings", headers=headers, json={"pro_tier_override": "pro500"})
        assert r_14_p500.status_code == 200
        assert r_14_p500.json()["state"]["pro_tier_changed_at"] == real_t
        assert r_14_p500.json()["state"]["pro_tier_changed_tier"] == "pro200"
        r_14_auto1 = client.put("/api/accounts/14/settings", headers=headers, json={"pro_tier_override": "auto"})
        assert r_14_auto1.status_code == 200
        assert r_14_auto1.json()["state"]["pro_tier_changed_at"] == real_t
        assert r_14_auto1.json()["state"]["pro_tier_changed_tier"] == "pro200"

        # Accidental override to plus -> preserves real_t (unused while plus); revert to auto -> still real_t
        r_14_plus = client.put("/api/accounts/14/settings", headers=headers, json={"pro_tier_override": "plus"})
        assert r_14_plus.status_code == 200
        assert r_14_plus.json()["state"]["pro_tier_changed_at"] == real_t
        assert r_14_plus.json()["state"]["pro_tier_changed_tier"] == "pro200"
        r_14_auto2 = client.put("/api/accounts/14/settings", headers=headers, json={"pro_tier_override": ""})
        assert r_14_auto2.status_code == 200
        assert r_14_auto2.json()["state"]["pro_tier_changed_at"] == real_t
        assert r_14_auto2.json()["state"]["pro_tier_changed_tier"] == "pro200"

        r_dash_14_after = client.get("/api/dashboard", headers=headers)
        acc14_after = next(a for a in r_dash_14_after.json()["accounts"] if a["id"] == 14)
        assert acc14_after["pro_upgrade"]["current_tier"] == "pro200"
        assert acc14_after["pro_upgrade"]["status"] == "tracking"
        assert acc14_after["pro_upgrade"]["clean_days"] == 0

        # 4. Downgrades / step-downs & upgrade to Pro500 clear pro_tier_changed_at/tier while keeping pro_baseline_at
        asyncio.run(
            container.db.update_account_state(
                13,
                pro_baseline_at="2026-12-01",
                pro_tier_changed_at=t1_old,
                pro_tier_changed_tier="pro200",
            )
        )
        # pro200 -> pro100
        fake.accounts[13]["extra"]["chatgpt_plan_type"] = "prolite"
        r_dg1 = client.get("/api/dashboard", headers=headers)
        assert r_dg1.status_code == 200
        acc13_dg1 = next(a for a in r_dg1.json()["accounts"] if a["id"] == 13)
        assert acc13_dg1["checker"]["pro_tier_changed_at"] is None
        assert acc13_dg1["checker"]["pro_tier_changed_tier"] is None
        assert acc13_dg1["checker"]["pro_baseline_at"] == "2026-12-01"

        # pro100 -> pro500 (upgrade to pro500 clears pro_tier_changed_at)
        asyncio.run(
            container.db.update_account_state(
                13,
                pro_tier_changed_at=t1_old,
                pro_tier_changed_tier="pro100",
            )
        )
        fake.accounts[13]["extra"]["chatgpt_plan_type"] = "promax"
        r_up500 = client.get("/api/dashboard", headers=headers)
        acc13_500 = next(a for a in r_up500.json()["accounts"] if a["id"] == 13)
        assert acc13_500["pro_upgrade"]["current_tier"] == "pro500"
        assert acc13_500["checker"]["pro_tier_changed_at"] is None
        assert acc13_500["checker"]["pro_tier_changed_tier"] is None

        # pro500 -> pro200 (step-down clears pro_tier_changed_at)
        asyncio.run(
            container.db.update_account_state(
                13,
                pro_tier_changed_at=t1_old,
                pro_tier_changed_tier="pro500",
            )
        )
        fake.accounts[13]["extra"]["chatgpt_plan_type"] = "pro"
        r_dg2 = client.get("/api/dashboard", headers=headers)
        acc13_dg2 = next(a for a in r_dg2.json()["accounts"] if a["id"] == 13)
        assert acc13_dg2["pro_upgrade"]["current_tier"] == "pro200"
        assert acc13_dg2["checker"]["pro_tier_changed_at"] is None
        assert acc13_dg2["checker"]["pro_tier_changed_tier"] is None

        # pro200 -> pro100 -> plus (downgrade to plus clears pro_tier_changed_at)
        fake.accounts[13]["extra"]["chatgpt_plan_type"] = "prolite"
        client.get("/api/dashboard", headers=headers)
        asyncio.run(
            container.db.update_account_state(
                13,
                pro_tier_changed_at=t1_old,
                pro_tier_changed_tier="pro100",
            )
        )
        fake.accounts[13]["extra"]["chatgpt_plan_type"] = "plus"
        r_dg3 = client.get("/api/dashboard", headers=headers)
        acc13_dg3 = next(a for a in r_dg3.json()["accounts"] if a["id"] == 13)
        assert acc13_dg3["pro_upgrade"]["current_tier"] == "plus"
        assert acc13_dg3["checker"]["pro_tier_changed_at"] is None
        assert acc13_dg3["checker"]["pro_tier_changed_tier"] is None
        assert acc13_dg3["checker"]["pro_baseline_at"] == "2026-12-01"

        # On a detected plus account, PUT override="pro500" and override="plus" clear manual override's timer
        r_ovr_200 = client.put(
            "/api/accounts/13/settings",
            headers=headers,
            json={"pro_tier_override": "pro200"},
        )
        assert r_ovr_200.json()["state"]["pro_tier_changed_at"] is not None
        assert r_ovr_200.json()["state"]["pro_tier_changed_tier"] == "pro200"
        r_ovr_500 = client.put(
            "/api/accounts/13/settings",
            headers=headers,
            json={"pro_tier_override": "pro500"},
        )
        assert r_ovr_500.json()["state"]["pro_tier_changed_at"] is None
        assert r_ovr_500.json()["state"]["pro_tier_changed_tier"] is None
        r_ovr_100 = client.put(
            "/api/accounts/13/settings",
            headers=headers,
            json={"pro_tier_override": "pro100"},
        )
        assert r_ovr_100.json()["state"]["pro_tier_changed_at"] is not None
        r_ovr_plus = client.put(
            "/api/accounts/13/settings",
            headers=headers,
            json={"pro_tier_override": "plus"},
        )
        assert r_ovr_plus.json()["state"]["pro_tier_changed_at"] is None
        assert r_ovr_plus.json()["state"]["pro_tier_changed_tier"] is None

        # 5. Disconnected fallback (sub2api_connected=False) NEVER mutates pro_detected_tier or pro_tier_changed_at
        cached_pro = _copy.deepcopy(fake.accounts[13])
        cached_pro["extra"] = {"chatgpt_plan_type": "pro"}
        asyncio.run(
            container.db.update_account_state(
                13,
                cached_account=cached_pro,
                pro_detected_tier="plus",
                pro_tier_override=None,
                pro_tier_changed_at=None,
                pro_tier_changed_tier=None,
            )
        )

        orig_list_accounts = fake.list_accounts

        async def broken_list_accounts(*args, **kwargs):
            raise RuntimeError("sub2api unreachable")

        fake.list_accounts = broken_list_accounts  # type: ignore[method-assign]
        try:
            r_disc = client.get("/api/dashboard", headers=headers)
            assert r_disc.status_code == 200
            assert r_disc.json()["sub2api_connected"] is False
            st_after_disc = asyncio.run(container.db.get_account_state(13))
            assert st_after_disc is not None
            assert st_after_disc["pro_detected_tier"] == "plus"
            assert st_after_disc["pro_tier_changed_at"] is None
            assert st_after_disc["pro_tier_changed_tier"] is None
        finally:
            fake.list_accounts = orig_list_accounts  # type: ignore[method-assign]


def test_startup_one_time_pro_detected_tier_migration_and_subsequent_real_upgrade(tmp_path: Path) -> None:
    """[NEW-P1-1] Verify startup one-time migration backfills legacy DB silently, stays idempotent, and does not block real upgrades."""
    import json as _json
    import sqlite3
    from datetime import datetime, timedelta, timezone

    from app.database import PRO_DETECTED_TIER_V2_MIGRATION, Database
    from app.utils import to_iso

    now_utc = datetime.now(timezone.utc)
    created_15d_ago = to_iso(now_utc - timedelta(days=15))

    data_dir = tmp_path / "legacy_upgrade_data"
    data_dir.mkdir(parents=True, exist_ok=True)
    db_path = data_dir / "account_checker.db"

    legacy_acc_10 = {
        "id": 10,
        "name": "legacy-prolite-10",
        "notes": "",
        "platform": "openai",
        "type": "oauth",
        "status": "active",
        "schedulable": True,
        "priority": 50,
        "concurrency": 2,
        "current_concurrency": 0,
        "rate_multiplier": 1.0,
        "proxy_id": None,
        "group_ids": [2],
        "groups": [{"id": 2, "name": "chatgpt测试"}],
        "extra": {"chatgpt_plan_type": "prolite"},
        "credentials": {"access_token": "tok_10"},
        "created_at": created_15d_ago,
        "error_message": "",
    }
    legacy_acc_11 = {
        **legacy_acc_10,
        "id": 11,
        "name": "畅怀32 prolite",
        "extra": {},
    }

    # Build a legacy SQLite DB (no pro_tier_changed_tier column, no schema_migrations table)
    con = sqlite3.connect(str(db_path))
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
            pro_baseline_at TEXT,
            pro_tier_override TEXT,
            pro_detected_tier TEXT,
            pro_tier_changed_at TEXT,
            cached_account_json TEXT,
            updated_at TEXT NOT NULL
        );
        """
    )
    con.execute(
        """
        INSERT INTO account_states (
            account_id, health_state, mode, pro_detected_tier, pro_tier_changed_at, cached_account_json, updated_at
        ) VALUES (?, 'normal', 'auto', 'plus', NULL, ?, '2026-12-01T00:00:00Z')
        """,
        (10, _json.dumps(legacy_acc_10, ensure_ascii=False)),
    )
    con.execute(
        """
        INSERT INTO account_states (
            account_id, health_state, mode, pro_detected_tier, pro_tier_changed_at, cached_account_json, updated_at
        ) VALUES (?, 'normal', 'auto', 'plus', NULL, ?, '2026-12-01T00:00:00Z')
        """,
        (11, _json.dumps(legacy_acc_11, ensure_ascii=False)),
    )
    con.commit()
    con.close()

    # 1. First Database.init(): silently backfills pro_detected_tier -> "pro100", leaves pro_tier_changed_at=None
    async def _verify_startup_migration() -> None:
        db1 = Database(db_path)
        await db1.init()
        for aid in (10, 11):
            st = await db1.get_account_state(aid)
            assert st is not None
            assert st["pro_detected_tier"] == "pro100"
            assert st["pro_tier_changed_at"] is None
            assert st["pro_tier_changed_tier"] is None
        # Migration marker must NOT leak into public settings
        public_settings = await db1.get_all_settings()
        assert PRO_DETECTED_TIER_V2_MIGRATION not in public_settings
        await db1.close()

        # Simulate a real update modifying pro_detected_tier after migration already completed;
        # second restart must NOT re-run the one-time backfill!
        db2 = Database(db_path)
        await db2.init()
        await db2.update_account_state(11, pro_detected_tier="plus")
        await db2.close()

        db3 = Database(db_path)
        await db3.init()
        st11 = await db3.get_account_state(11)
        assert st11 is not None and st11["pro_detected_tier"] == "plus"
        # Restore 11 back to pro100 for clean API check below
        await db3.update_account_state(11, pro_detected_tier="pro100")
        await db3.close()

    asyncio.run(_verify_startup_migration())

    # 2. Boot app on migrated DB: account 10 keeps 15d history with 0 upgrade logs,
    #    then a real pro100 -> pro200 upgrade accurately records pro_tier_changed_at!
    fake = FakeSub2APIClient()
    fake.accounts = {10: dict(legacy_acc_10), 11: dict(legacy_acc_11)}
    app = _build_test_app(data_dir, fake)
    headers = {"Authorization": "Bearer valid-admin-jwt"}

    with TestClient(app) as client:
        r_dash = client.get("/api/dashboard", headers=headers)
        assert r_dash.status_code == 200
        by_id = {a["id"]: a for a in r_dash.json()["accounts"]}
        assert by_id[10]["pro_upgrade"]["current_tier"] == "pro100"
        assert by_id[10]["pro_upgrade"]["status"] == "eligible"
        assert by_id[10]["checker"]["pro_tier_changed_at"] is None
        assert client.get("/api/logs?account_id=10&category=pro_upgrade", headers=headers).json()["items"] == []

        # Real upgrade: pro100 -> pro200
        fake.accounts[10]["extra"]["chatgpt_plan_type"] = "pro"
        r_up = client.get("/api/dashboard", headers=headers)
        assert r_up.status_code == 200
        acc10_up = next(a for a in r_up.json()["accounts"] if a["id"] == 10)
        assert acc10_up["pro_upgrade"]["current_tier"] == "pro200"
        assert acc10_up["pro_upgrade"]["target_tier"] == "pro500"
        assert acc10_up["pro_upgrade"]["status"] == "tracking"
        assert acc10_up["pro_upgrade"]["clean_days"] == 0
        assert acc10_up["checker"]["pro_tier_changed_at"] is not None
        assert acc10_up["checker"]["pro_tier_changed_tier"] == "pro200"
        logs_10 = client.get("/api/logs?account_id=10&category=pro_upgrade", headers=headers).json()["items"]
        assert len(logs_10) == 1


def test_scheduler_sync_accounts_and_dashboard_tier_transition_no_swallow_no_duplicate_log(tmp_path: Path) -> None:
    """[NEW-P1-1] Verify scheduler.sync_accounts() records real upgrades cleanly and dashboard neither swallows nor duplicates them."""
    import copy as _copy
    from datetime import datetime, timedelta, timezone

    from app.utils import to_iso

    now_utc = datetime.now(timezone.utc)
    created_15d_ago = to_iso(now_utc - timedelta(days=15))

    fake = FakeSub2APIClient()
    fake.accounts[1]["created_at"] = created_15d_ago
    fake.accounts[20] = {
        **_copy.deepcopy(fake.accounts[1]),
        "id": 20,
        "name": "plus-acc-20",
        "extra": {"chatgpt_plan_type": "plus"},
    }
    fake.accounts[21] = {
        **_copy.deepcopy(fake.accounts[1]),
        "id": 21,
        "name": "plus-acc-21",
        "extra": {"chatgpt_plan_type": "plus"},
    }

    app = _build_test_app(tmp_path / "sched_dash_sync", fake)
    headers = {"Authorization": "Bearer valid-admin-jwt"}

    with TestClient(app) as client:
        container = app.state.container

        # Initial sync via scheduler (even before anyone opens dashboard!)
        asyncio.run(container.scheduler.sync_accounts(force=True))
        for aid in (1, 20, 21):
            st = asyncio.run(container.db.get_account_state(aid))
            assert st is not None
            assert st["pro_detected_tier"] == "plus"
            assert st["pro_tier_changed_at"] is None

        # Remote Sub2API upgrades: #1 plus -> prolite (pro100), #20 plus -> pro (pro200)
        fake.accounts[1]["extra"]["chatgpt_plan_type"] = "prolite"
        fake.accounts[20]["extra"]["chatgpt_plan_type"] = "pro"
        # Scheduler sync runs FIRST and refreshes cached_account + tier fields!
        asyncio.run(container.scheduler.sync_accounts(force=True))

        st1_sched = asyncio.run(container.db.get_account_state(1))
        st20_sched = asyncio.run(container.db.get_account_state(20))
        assert st1_sched is not None
        assert st1_sched["pro_detected_tier"] == "pro100"
        assert st1_sched["pro_tier_changed_at"] is not None
        assert st1_sched["pro_tier_changed_tier"] == "pro100"
        assert st20_sched is not None
        assert st20_sched["pro_detected_tier"] == "pro200"
        assert st20_sched["pro_tier_changed_at"] is not None
        assert st20_sched["pro_tier_changed_tier"] == "pro200"

        # Also simulate state_machine updating cached_account for #21 directly in DB before dashboard runs
        fake.accounts[21]["extra"]["chatgpt_plan_type"] = "prolite"
        asyncio.run(container.db.update_account_state(21, cached_account=_copy.deepcopy(fake.accounts[21])))

        # Now user opens GET /api/dashboard:
        # - #1 and #20 MUST preserve scheduler-recorded timestamps with NO duplicate logs
        # - #21 MUST STILL detect plus -> pro100 and record pro_tier_changed_at (NOT swallowed by cached_account!)
        r_dash = client.get("/api/dashboard", headers=headers)
        assert r_dash.status_code == 200
        by_id = {a["id"]: a for a in r_dash.json()["accounts"]}

        assert by_id[1]["pro_upgrade"]["current_tier"] == "pro100"
        assert by_id[1]["pro_upgrade"]["status"] == "tracking"
        assert by_id[1]["pro_upgrade"]["clean_days"] == 0
        assert by_id[1]["checker"]["pro_tier_changed_at"] == st1_sched["pro_tier_changed_at"]
        assert by_id[1]["checker"]["pro_tier_changed_tier"] == "pro100"

        assert by_id[20]["pro_upgrade"]["current_tier"] == "pro200"
        assert by_id[20]["pro_upgrade"]["status"] == "tracking"
        assert by_id[20]["pro_upgrade"]["clean_days"] == 0
        assert by_id[20]["checker"]["pro_tier_changed_at"] == st20_sched["pro_tier_changed_at"]
        assert by_id[20]["checker"]["pro_tier_changed_tier"] == "pro200"

        assert by_id[21]["pro_upgrade"]["current_tier"] == "pro100"
        assert by_id[21]["pro_upgrade"]["status"] == "tracking"
        assert by_id[21]["pro_upgrade"]["clean_days"] == 0
        assert by_id[21]["checker"]["pro_tier_changed_at"] is not None
        assert by_id[21]["checker"]["pro_tier_changed_tier"] == "pro100"

        for aid in (1, 20, 21):
            logs = client.get(f"/api/logs?account_id={aid}&category=pro_upgrade", headers=headers).json()["items"]
            assert len(logs) == 1, f"expected exactly 1 upgrade log for account {aid}, got {len(logs)}"


@pytest.mark.asyncio
async def test_dashboard_and_settings_pro_tier_lock_eliminates_toctou(tmp_path: Path) -> None:
    """Verify GET /api/dashboard re-reads state inside state_lock so concurrent PUT settings is never clobbered."""
    from datetime import datetime, timedelta, timezone

    from app.models import AccountSettingsRequest, AdminPrincipal
    from app.routers.dashboard import get_dashboard, update_account_settings
    from app.utils import to_iso

    now_utc = datetime.now(timezone.utc)
    fake = FakeSub2APIClient()
    fake.accounts[1]["created_at"] = to_iso(now_utc - timedelta(days=15))
    app = _build_test_app(tmp_path / "pro_toctou", fake)
    admin = AdminPrincipal(auth_type="api_key", user={"role": "admin"})

    async with app.router.lifespan_context(app):
        container = app.state.container
        # Initial steady-state dashboard sync (account 1 recorded as plus)
        await get_dashboard(
            search=None,
            group_id=None,
            result="all",
            platform=None,
            schedulable="all",
            refresh_usage=False,
            _admin=admin,
            state=container,
        )

        # Now remote upgrades account 1 from plus -> pro (pro200),
        # while simultaneously PUT /accounts/1/settings sets override="pro200" BEFORE dashboard acquires state_lock!
        fake.accounts[1]["extra"]["chatgpt_plan_type"] = "pro"
        orig_get_all = container.db.get_all_account_states
        raced_put_state: dict = {}

        async def intercepted_get_all():
            states = await orig_get_all()
            if not raced_put_state:
                # Simulate concurrent PUT completing between get_all_account_states() and state_lock acquisition
                res = await update_account_settings(
                    account_id=1,
                    body=AccountSettingsRequest(pro_tier_override="pro200"),
                    _admin=admin,
                    state=container,
                )
                raced_put_state.update(res["state"])
            return states

        container.db.get_all_account_states = intercepted_get_all  # type: ignore[method-assign]
        try:
            dash = await get_dashboard(
                search=None,
                group_id=None,
                result="all",
                platform=None,
                schedulable="all",
                refresh_usage=False,
                _admin=admin,
                state=container,
            )
        finally:
            container.db.get_all_account_states = orig_get_all  # type: ignore[method-assign]

        assert raced_put_state["pro_tier_override"] == "pro200"
        assert raced_put_state["pro_tier_changed_at"] is not None
        assert raced_put_state["pro_tier_changed_tier"] == "pro200"

        # Dashboard re-read inside lock saw override=="pro200" & owner=="pro200" -> preserved PUT's timestamp!
        acc1 = next(a for a in dash["accounts"] if a["id"] == 1)
        assert acc1["checker"]["pro_tier_override"] == "pro200"
        assert acc1["checker"]["pro_tier_changed_at"] == raced_put_state["pro_tier_changed_at"]
        assert acc1["checker"]["pro_tier_changed_tier"] == "pro200"
        st_final = await container.db.get_account_state(1)
        assert st_final is not None
        assert st_final["pro_detected_tier"] == "pro200"
