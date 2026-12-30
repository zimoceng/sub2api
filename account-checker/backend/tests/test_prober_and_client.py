from __future__ import annotations

import copy
import json
from typing import Any

import httpx
import pytest

from app.database import DEFAULT_SETTINGS
from app.prober import (
    AccountProber,
    _status_from_http_error,
    is_upstream_503_or_overloaded,
    parse_codex_sse_lines,
)
from app.sub2api_client import Sub2APIClient
from tests.conftest import FakeSub2APIClient


@pytest.mark.asyncio
async def test_sub2api_client_safe_update_preserves_fields_and_omits_schedulable() -> None:
    captured_requests: list[tuple[str, str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content.decode("utf-8")) if request.content else None
        captured_requests.append((request.method, request.url.path, body))
        if request.method == "GET" and request.url.path == "/api/v1/admin/accounts/7":
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": {
                        "id": 7,
                        "name": "plus-07",
                        "notes": "原始备注",
                        "platform": "openai",
                        "type": "oauth",
                        "status": "active",
                        "schedulable": True,
                        "concurrency": 5,
                        "priority": 80,
                        "rate_multiplier": 1.2,
                        "proxy_id": 42,
                        "extra": {"chatgpt_plan_type": "plus"},
                        "groups": [{"id": 2, "name": "main"}],
                    },
                },
            )
        if request.method == "PUT" and request.url.path == "/api/v1/admin/accounts/7":
            return httpx.Response(200, json={"code": 0, "data": body})
        return httpx.Response(404)

    client = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler))

    try:
        updated = await client.update_account(7, notes="[降智隔离] 测试", group_ids=[99])
    finally:
        await client.close()

    assert len(captured_requests) == 2
    assert captured_requests[0][0] == "GET"
    assert captured_requests[1][0] == "PUT"
    put_body = captured_requests[1][2]
    assert put_body["name"] == "plus-07"
    assert put_body["concurrency"] == 5
    assert put_body["priority"] == 80
    assert put_body["rate_multiplier"] == 1.2
    assert put_body["proxy_id"] == 42
    assert "extra" not in put_body
    assert "credentials" not in put_body
    assert put_body["notes"] == "[降智隔离] 测试"
    assert put_body["group_ids"] == [99]
    assert "schedulable" not in put_body
    assert updated["group_ids"] == [99]


@pytest.mark.asyncio
async def test_sub2api_client_verify_admin_jwt_checks_role_status_and_caches() -> None:
    call_count = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal call_count
        call_count += 1
        auth = request.headers.get("authorization", "")
        if auth == "Bearer admin-active-jwt":
            return httpx.Response(
                200,
                json={"code": 0, "data": {"id": 1, "email": "a@b.com", "role": "admin", "status": "active"}},
            )
        if auth == "Bearer regular-user-jwt":
            return httpx.Response(
                200,
                json={"code": 0, "data": {"id": 2, "email": "u@b.com", "role": "user", "status": "active"}},
            )
        if auth == "Bearer admin-disabled-jwt":
            return httpx.Response(
                200,
                json={"code": 0, "data": {"id": 3, "email": "d@b.com", "role": "admin", "status": "disabled"}},
            )
        return httpx.Response(401, json={"message": "unauthorized"})

    client = Sub2APIClient("http://mock-sub2api:8080")
    client._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler))

    try:
        u1 = await client.verify_admin_jwt("admin-active-jwt")
        u2 = await client.verify_admin_jwt("admin-active-jwt")
        assert u1 is not None and u1["role"] == "admin"
        assert u2 == u1
        assert call_count == 1  # Served from 60s cache!

        assert await client.verify_admin_jwt("regular-user-jwt") is None
        assert await client.verify_admin_jwt("admin-disabled-jwt") is None
        assert await client.verify_admin_jwt("invalid-jwt") is None
    finally:
        await client.close()


@pytest.mark.asyncio
async def test_prober_oauth_401_refresh_and_400_instructions_fallback_and_503_429() -> None:
    fake = FakeSub2APIClient()
    refresh_calls: list[int] = []

    async def tracked_refresh(account_id: int) -> Any:
        refresh_calls.append(account_id)
        fake.accounts[account_id]["credentials"]["access_token"] = "tok_refreshed"
        return {"ok": True}

    fake.refresh_account_token = tracked_refresh  # type: ignore[method-assign]
    prober = AccountProber(fake)

    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])

    # Case 1: 401 -> auto refresh -> retry succeeds with normal Ciallo
    attempts_1: list[dict[str, Any]] = []

    async def mock_post_401(headers, body, timeout, proxy_url):
        attempts_1.append({"auth": headers["Authorization"], "instructions": body["instructions"]})
        if len(attempts_1) == 1:
            return 401, "", "token expired"
        return 200, "Ciallo～(∠・ω< )⌒★", None

    prober._post_codex_sse = mock_post_401  # type: ignore[method-assign]
    res1 = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert len(refresh_calls) == 1
    assert attempts_1[0]["auth"] == "Bearer tok_test_1"
    assert attempts_1[1]["auth"] == "Bearer tok_refreshed"
    assert res1[0].status == "normal"
    assert res1[0].http_status == 200

    # Case 2: 400 mentioning instructions -> fallback instructions retry succeeds without stale GPT-5 text
    attempts_2: list[str] = []

    async def mock_post_400(headers, body, timeout, proxy_url):
        attempts_2.append(body["instructions"])
        if len(attempts_2) == 1:
            return 400, "", "Invalid instructions parameter"
        return 200, "Ciallo!", None

    prober._post_codex_sse = mock_post_400  # type: ignore[method-assign]
    res2 = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert len(attempts_2) == 2
    assert "Codex" in attempts_2[0] and "GPT-6" in attempts_2[0]
    assert "GPT-5" not in attempts_2[0]
    assert "Codex" in attempts_2[1] and "GPT-6" in attempts_2[1]
    assert "GPT-5" not in attempts_2[1]
    assert attempts_2[1] != attempts_2[0]
    assert res2[0].status == "degraded"

    # Case 3: HTTP 429 -> rate_limited; HTTP 503 -> upstream_503; HTTP 500 -> error
    async def mock_post_429(headers, body, timeout, proxy_url):
        return 429, "", "rate limit exceeded"

    prober._post_codex_sse = mock_post_429  # type: ignore[method-assign]
    res_429 = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert res_429[0].status == "rate_limited"
    assert res_429[0].http_status == 429

    async def mock_post_503(headers, body, timeout, proxy_url):
        return 503, "", "Service Unavailable"

    prober._post_codex_sse = mock_post_503  # type: ignore[method-assign]
    res_503 = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert res_503[0].status == "upstream_503"
    assert res_503[0].http_status == 503
    assert "上游返回 503 异常" in res_503[0].reason

    async def mock_post_500(headers, body, timeout, proxy_url):
        return 500, "", "Internal Server Error"

    prober._post_codex_sse = mock_post_500  # type: ignore[method-assign]
    res_500 = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert res_500[0].status == "error"
    assert res_500[0].http_status == 500


@pytest.mark.asyncio
async def test_prober_gemini_uses_sub2api_native_test() -> None:
    fake = FakeSub2APIClient()
    fake.accounts[3] = {
        "id": 3,
        "name": "gemini-01",
        "platform": "gemini",
        "type": "oauth",
        "status": "active",
        "schedulable": True,
        "group_ids": [],
        "groups": [],
        "extra": {},
        "credentials": {},
    }

    async def mock_native(account_id, model_id="", prompt=None, timeout=90.0):
        return {
            "ok": True,
            "status": "ok",
            "output": "经过计算，最终答案是 21。",
            "latency_ms": 210,
            "http_status": 200,
            "error": "",
        }

    fake.native_connect_test = mock_native  # type: ignore[method-assign]
    prober = AccountProber(fake)
    q_candy = copy.deepcopy(DEFAULT_SETTINGS["questions"][1])
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])

    res = await prober.probe_account(3, [q_candy], req_cfg)
    assert len(res) == 1
    assert res[0].status == "normal"
    assert res[0].extracted_answer == "21"


@pytest.mark.asyncio
async def test_sub2api_client_login_fallback_checks_status_and_role() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/api/v1/auth/me":
            # Force fallback path to test login() user object validation
            return httpx.Response(500, json={"message": "me unavailable"})
        if request.url.path == "/api/v1/auth/login":
            body = json.loads(request.content.decode("utf-8"))
            email = body["email"]
            if email == "disabled@example.com":
                return httpx.Response(
                    200,
                    json={
                        "code": 0,
                        "data": {
                            "access_token": "tok-disabled",
                            "user": {"id": 9, "email": email, "role": "admin", "status": "disabled"},
                        },
                    },
                )
            if email == "active@example.com":
                return httpx.Response(
                    200,
                    json={
                        "code": 0,
                        "data": {
                            "access_token": "tok-active",
                            "user": {"id": 1, "email": email, "role": "admin", "status": "active"},
                        },
                    },
                )
        return httpx.Response(401)

    client = Sub2APIClient("http://mock-sub2api:8080")
    client._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler))

    from app.sub2api_client import Sub2APIError

    try:
        with pytest.raises(Sub2APIError) as exc_info:
            await client.login("disabled@example.com", "pw")
        assert exc_info.value.status_code == 403

        ok = await client.login("active@example.com", "pw")
        assert ok["token"] == "tok-active"
        assert ok["user"]["role"] == "admin"
    finally:
        await client.close()


@pytest.mark.asyncio
async def test_sub2api_client_get_account_models_parses_filters_and_caches() -> None:
    call_count = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal call_count
        call_count += 1
        if request.url.path == "/api/v1/admin/accounts/1/models":
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": [
                        {"id": "gpt-6.2-sol"},
                        "gpt-5.4",
                        {"id": "gpt-image-1"},
                        {"id": "whisper-1"},
                        {"id": "tts-1-hd"},
                        {"id": "sora-2"},
                        {"id": "text-embedding-3-large"},
                        {"id": "omni-moderation-latest"},
                        "gpt-6.2-sol",  # duplicate
                    ],
                },
            )
        return httpx.Response(404)

    client = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler))

    try:
        m1 = await client.get_account_models(1)
        m2 = await client.get_account_models(1)
        assert m1 == ["gpt-6.2-sol", "gpt-5.4"]
        assert m2 == m1
        assert call_count == 1  # Cached for 10 min

        m3 = await client.get_account_models(1, force_refresh=True)
        assert m3 == ["gpt-6.2-sol", "gpt-5.4"]
        assert call_count == 2
    finally:
        await client.close()


@pytest.mark.asyncio
async def test_prober_oauth_auto_model_selection_and_400_model_fallback() -> None:
    fake = FakeSub2APIClient()

    async def mock_models(account_id: int, *, force_refresh: bool = False) -> list[str]:
        return ["gpt-5.4", "gpt-6.2-sol"]

    fake.get_account_models = mock_models  # type: ignore[method-assign]
    prober = AccountProber(fake)
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    q_candy = copy.deepcopy(DEFAULT_SETTINGS["questions"][1])

    # Case 1: model="auto" picks first available model from /models
    seen_models_auto: list[str] = []

    async def mock_post_auto(headers, body, timeout, proxy_url):
        seen_models_auto.append(body["model"])
        return 200, "Ciallo～(∠・ω< )⌒★", None

    prober._post_codex_sse = mock_post_auto  # type: ignore[method-assign]
    cfg_auto = copy.deepcopy(DEFAULT_SETTINGS["request_config"])
    cfg_auto["openai_oauth_model"] = "auto"
    res_auto = await prober.probe_account(1, [q_ciallo], cfg_auto)
    assert seen_models_auto == ["gpt-5.4"]
    assert res_auto[0].status == "normal"
    assert res_auto[0].model_used == "gpt-5.4"

    # Case 2: Configured deprecated model gpt-5.4 rejected with HTTP 400 "not supported"
    # -> automatically falls back to gpt-6.2-sol from /models, succeeds on retry,
    #    records actual model_used, and reuses fallback for subsequent question in same run!
    seen_models_fallback: list[str] = []
    seen_routing_hints: list[str] = []

    async def mock_post_400_model(headers, body, timeout, proxy_url):
        seen_models_fallback.append(body["model"])
        seen_routing_hints.append(headers.get("x-codex-routing-hint", ""))
        if body["model"] == "gpt-5.4":
            return (
                400,
                "",
                "The 'gpt-5.4' model is not supported when using Codex with a ChatGPT account.",
            )
        if body["input"][0]["content"][0]["text"] == "ciallo":
            return 200, "Ciallo～(∠・ω< )⌒★", None
        return 200, "最少需要摸出 **21 颗**：圆形 9 颗，五角星形 12 颗。", None

    prober._post_codex_sse = mock_post_400_model  # type: ignore[method-assign]
    cfg_old = copy.deepcopy(DEFAULT_SETTINGS["request_config"])
    cfg_old["openai_oauth_model"] = "gpt-5.4"
    res_fb = await prober.probe_account(1, [q_ciallo, q_candy], cfg_old)

    assert seen_models_fallback == ["gpt-5.4", "gpt-6.2-sol", "gpt-6.2-sol"]
    assert seen_routing_hints == ["model=gpt-5.4", "model=gpt-6.2-sol", "model=gpt-6.2-sol"]
    assert res_fb[0].status == "normal"
    assert res_fb[0].http_status == 200
    assert res_fb[0].model_used == "gpt-6.2-sol"
    assert res_fb[1].status == "normal"
    assert res_fb[1].model_used == "gpt-6.2-sol"
    assert res_fb[1].extracted_answer == "21"


def test_sse_overload_detection_and_status_from_http_error() -> None:
    # 1. parse_codex_sse_lines preserves both error code and message for error & response.failed
    lines_err = [
        "event: error",
        'data: {"type": "error", "error": {"code": "server_is_overloaded", "message": "Our servers are currently overloaded. Please try again later."}}',
    ]
    text, err = parse_codex_sse_lines(lines_err)
    assert text == ""
    assert err is not None
    assert "server_is_overloaded" in err
    assert "Our servers are currently overloaded" in err

    lines_failed = [
        "event: response.failed",
        'data: {"type": "response.failed", "response": {"error": {"code": "server_is_overloaded", "message": "Our servers are currently overloaded. Please try again later."}}}',
    ]
    text2, err2 = parse_codex_sse_lines(lines_failed)
    assert text2 == ""
    assert err2 is not None
    assert "server_is_overloaded" in err2
    assert "Our servers are currently overloaded" in err2

    # 2. HTTP 200 SSE overload strings -> upstream_503
    st1, reason1 = _status_from_http_error(200, "Our servers are currently overloaded. Please try again later.")
    assert st1 == "upstream_503"
    assert "SSE HTTP 200" in reason1

    st2, reason2 = _status_from_http_error(200, "server_is_overloaded")
    assert st2 == "upstream_503"
    assert "SSE HTTP 200" in reason2

    # Raw HTTP 503 and 529 -> upstream_503
    st503, reason503 = _status_from_http_error(503, "Service Unavailable")
    assert st503 == "upstream_503"
    assert "上游返回 503 异常" in reason503
    assert is_upstream_503_or_overloaded(529, "Overloaded") is True

    # 3. HTTP 429 takes priority even if body mentions overload!
    st429, reason429 = _status_from_http_error(429, "Our servers are currently overloaded")
    assert st429 == "rate_limited"
    assert "429" in reason429

    # 4. HTTP 400 (including generic or overload wording) stays error
    st400, _ = _status_from_http_error(400, "Invalid prompt")
    assert st400 == "error"
    assert is_upstream_503_or_overloaded(400, "server_is_overloaded") is False
    assert is_upstream_503_or_overloaded(401, "service_unavailable") is False
    assert is_upstream_503_or_overloaded(403, "temporarily unavailable") is False


@pytest.mark.asyncio
async def test_prober_http_200_sse_overload_returns_upstream_503() -> None:
    fake = FakeSub2APIClient()
    prober = AccountProber(fake)
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])

    sse_lines = [
        "event: error",
        'data: {"type": "error", "error": {"code": "server_is_overloaded", "message": "Our servers are currently overloaded. Please try again later."}}',
    ]
    _, sse_err = parse_codex_sse_lines(sse_lines)

    async def mock_post_sse_overload(headers, body, timeout, proxy_url):
        return 200, "", sse_err

    prober._post_codex_sse = mock_post_sse_overload  # type: ignore[method-assign]
    res = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert len(res) == 1
    assert res[0].status == "upstream_503"
    assert res[0].http_status == 200
    assert "上游 503/过载" in res[0].reason
    assert "server_is_overloaded" in res[0].error_detail


@pytest.mark.asyncio
async def test_prober_breaks_immediately_on_429_without_calling_q2() -> None:
    from app.state_machine import determine_run_overall_status

    fake = FakeSub2APIClient()
    prober = AccountProber(fake)
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    q_candy = copy.deepcopy(DEFAULT_SETTINGS["questions"][1])
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])

    call_prompts: list[str] = []

    async def mock_post_429(headers, body, timeout, proxy_url):
        call_prompts.append(body["input"][0]["content"][0]["text"])
        return 429, "", "Too Many Requests - rate limit exceeded"

    prober._post_codex_sse = mock_post_429  # type: ignore[method-assign]
    results = await prober.probe_account(1, [q_ciallo, q_candy], req_cfg)

    # Must stop immediately after Q1 HTTP 429 and NEVER send Q2!
    assert len(call_prompts) == 1
    assert call_prompts[0] == "ciallo"
    assert len(results) == 1
    assert results[0].question_id == "q_ciallo"
    assert results[0].status == "rate_limited"
    assert results[0].http_status == 429

    overall, reason, passed, total = determine_run_overall_status(results)
    assert overall == "rate_limited"
    assert passed == 0
    assert total == 1
    assert "429" in reason


@pytest.mark.asyncio
async def test_sub2api_client_batch_usage_chunks_45_ids_and_keeps_partial_on_chunk_failure() -> None:
    captured_chunks: list[list[int]] = []
    captured_forces: list[bool] = []

    def handler_all_ok(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/api/v1/admin/accounts/usage/batch":
            body = json.loads(request.content.decode("utf-8"))
            ids = body["account_ids"]
            captured_chunks.append(ids)
            captured_forces.append(body["force"])
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": {
                        str(aid): {
                            "five_hour": {"used_percentage": float(aid)},
                            "seven_day": {"used_percentage": float(aid % 100)},
                        }
                        for aid in ids
                    },
                },
            )
        return httpx.Response(404)

    client = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler_all_ok))

    all_ids = list(range(1, 46))
    try:
        merged = await client.batch_usage(all_ids, force=True)
    finally:
        await client.close()

    assert len(captured_chunks) == 3
    assert [len(c) for c in captured_chunks] == [20, 20, 5]
    assert captured_chunks[0] == list(range(1, 21))
    assert captured_chunks[1] == list(range(21, 41))
    assert captured_chunks[2] == list(range(41, 46))
    assert captured_forces == [True, True, True]
    assert len(merged) == 45
    assert set(merged.keys()) == set(all_ids)
    assert merged[1]["five_hour"]["used_percentage"] == 1.0
    assert merged[45]["five_hour"]["used_percentage"] == 45.0

    # Partial failure tolerance: chunk 2 returns 504 -> chunks 1 & 3 (25 accounts) still returned cleanly!
    partial_chunks: list[list[int]] = []

    def handler_chunk2_fail(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/api/v1/admin/accounts/usage/batch":
            body = json.loads(request.content.decode("utf-8"))
            ids = body["account_ids"]
            partial_chunks.append(ids)
            if len(partial_chunks) == 2:
                return httpx.Response(504, json={"message": "gateway timeout"})
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": {str(aid): {"five_hour": {"used_percentage": float(aid)}} for aid in ids},
                },
            )
        return httpx.Response(404)

    client2 = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client2._http = httpx.AsyncClient(
        base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler_chunk2_fail)
    )
    try:
        partial = await client2.batch_usage(all_ids, force=False)
    finally:
        await client2.close()

    assert [len(c) for c in partial_chunks] == [20, 20, 5]
    assert len(partial) == 25
    assert set(partial.keys()) == set(range(1, 21)) | set(range(41, 46))
