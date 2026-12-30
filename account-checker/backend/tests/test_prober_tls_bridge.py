from __future__ import annotations

import copy
import json
import logging
from pathlib import Path
from typing import Any, Callable

import httpx
import pytest
from fastapi.testclient import TestClient

import app.prober as prober_module
from app.config import AppConfig, load_config
from app.database import DEFAULT_SETTINGS
from app.main import create_app
from app.prober import (
    CODEX_RESPONSES_URL,
    AccountProber,
    _build_codex_bridge_request,
    resolve_codex_account_user_agent,
)
from tests.conftest import FakeSub2APIClient


def _make_sse_response(events: list[tuple[str, dict[str, Any]]], status_code: int = 200) -> httpx.Response:
    chunks: list[str] = []
    for event_name, payload in events:
        chunks.append(f"event: {event_name}\n")
        chunks.append(f"data: {json.dumps(payload, ensure_ascii=False)}\n\n")
    chunks.append("data: [DONE]\n\n")
    return httpx.Response(
        status_code,
        headers={"content-type": "text/event-stream; charset=utf-8"},
        content="".join(chunks).encode("utf-8"),
    )


_REAL_HTTPX_ASYNC_CLIENT = httpx.AsyncClient


def _patch_httpx_transport(
    monkeypatch: pytest.MonkeyPatch,
    handler: Callable[[httpx.Request], httpx.Response],
) -> tuple[list[dict[str, Any]], list[httpx.Request]]:
    client_kwargs_log: list[dict[str, Any]] = []
    requests_log: list[httpx.Request] = []

    def wrapped_handler(request: httpx.Request) -> httpx.Response:
        requests_log.append(request)
        return handler(request)

    def fake_async_client(*args: Any, **kwargs: Any) -> httpx.AsyncClient:
        client_kwargs_log.append(dict(kwargs))
        init_kwargs = {k: v for k, v in kwargs.items() if k not in ("proxy", "http2")}
        return _REAL_HTTPX_ASYNC_CLIENT(*args, transport=httpx.MockTransport(wrapped_handler), **init_kwargs)

    monkeypatch.setattr(prober_module.httpx, "AsyncClient", fake_async_client)
    return client_kwargs_log, requests_log


def _make_fake_client_with_socks5_proxy() -> FakeSub2APIClient:
    fake = FakeSub2APIClient()
    fake.accounts[1]["extra"]["chatgpt_account_id"] = "acct_chatgpt_001"
    socks_proxy = copy.deepcopy(fake.proxies[0])  # socks5://iso_user_9:iso_secret_9@10.0.0.9:1080

    async def export_with_proxy(account_id: int) -> dict[str, Any]:
        acc = await fake.get_account(account_id)
        return {
            "account": acc,
            "proxy": copy.deepcopy(socks_proxy) if int(account_id) == 1 else None,
            "raw": {"accounts": [acc], "proxies": [copy.deepcopy(socks_proxy)]},
        }

    fake.export_account_data = export_with_proxy  # type: ignore[method-assign]
    return fake


def test_load_config_reads_codex_tls_bridge_env_and_hides_auth_from_repr(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setenv("CODEX_TLS_BRIDGE_URL", "  http://codex-tls-bridge:8090///  ")
    monkeypatch.setenv("CODEX_TLS_BRIDGE_AUTH", "  bridge-secret-token-999  ")

    cfg = load_config()
    assert cfg.codex_tls_bridge_url == "http://codex-tls-bridge:8090"
    assert cfg.codex_tls_bridge_auth == "bridge-secret-token-999"
    assert "bridge-secret-token-999" not in repr(cfg)

    monkeypatch.delenv("CODEX_TLS_BRIDGE_URL", raising=False)
    monkeypatch.delenv("CODEX_TLS_BRIDGE_AUTH", raising=False)
    cfg_empty = load_config()
    assert cfg_empty.codex_tls_bridge_url == ""
    assert cfg_empty.codex_tls_bridge_auth == ""


def test_build_codex_bridge_request_target_url_matching_and_optional_headers() -> None:
    base_headers = {
        "Authorization": "Bearer tok-1",
        "user-agent": "codex_cli_rs/0.177.4 (Ubuntu 22.4.0; x86_64) xterm-256color",
    }

    # Empty bridge URL -> disabled
    assert (
        _build_codex_bridge_request(
            CODEX_RESPONSES_URL,
            base_headers,
            "socks5://u:p@1.2.3.4:1080",
            bridge_url="",
            bridge_auth="secret",
        )
        is None
    )

    # Non-Codex target URL -> never routed to bridge
    assert (
        _build_codex_bridge_request(
            "https://api.openai.com/v1/chat/completions",
            base_headers,
            "socks5://u:p@1.2.3.4:1080",
            bridge_url="http://codex-tls-bridge:8090",
            bridge_auth="secret",
        )
        is None
    )
    assert (
        _build_codex_bridge_request(
            "https://chatgpt.com/backend-api/me",
            base_headers,
            None,
            bridge_url="http://codex-tls-bridge:8090",
            bridge_auth="secret",
        )
        is None
    )

    # Matching Codex target URL with auth, proxy, and per-account isolation tag
    spoofed_headers = {
        **base_headers,
        "x-bridge-account-id": "spoofed-account",
    }
    res = _build_codex_bridge_request(
        CODEX_RESPONSES_URL,
        spoofed_headers,
        "socks5://u:p@1.2.3.4:1080",
        bridge_url="http://codex-tls-bridge:8090/",
        bridge_auth="secret-xyz",
        account_id=42,
    )
    assert res is not None
    req_url, req_headers = res
    assert req_url == "http://codex-tls-bridge:8090/backend-api/codex/responses"
    assert req_headers["X-Bridge-Target-URL"] == CODEX_RESPONSES_URL
    assert req_headers["X-Bridge-Auth"] == "secret-xyz"
    assert req_headers["X-Bridge-Proxy-URL"] == "socks5://u:p@1.2.3.4:1080"
    assert req_headers["X-Bridge-Account-Id"] == "sub2api-42"
    assert "x-bridge-account-id" not in req_headers
    assert req_headers["Authorization"] == "Bearer tok-1"
    # Caller dict must remain unmutated
    assert "X-Bridge-Target-URL" not in spoofed_headers
    assert spoofed_headers["x-bridge-account-id"] == "spoofed-account"

    # Auth, proxy, and account tag omitted when empty / None / <= 0 (spoofed x-bridge-* stripped)
    res_no_opt = _build_codex_bridge_request(
        CODEX_RESPONSES_URL,
        spoofed_headers,
        None,
        bridge_url="http://codex-tls-bridge:8090",
        bridge_auth="",
        account_id=0,
    )
    assert res_no_opt is not None
    _, hdrs_no_opt = res_no_opt
    assert hdrs_no_opt["X-Bridge-Target-URL"] == CODEX_RESPONSES_URL
    assert "X-Bridge-Auth" not in hdrs_no_opt
    assert "X-Bridge-Proxy-URL" not in hdrs_no_opt
    assert "X-Bridge-Account-Id" not in hdrs_no_opt
    assert "x-bridge-account-id" not in hdrs_no_opt


@pytest.mark.asyncio
async def test_prober_uses_codex_tls_bridge_directly_with_headers_sse_and_no_secret_logs(
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    monkeypatch.setenv("CODEX_TLS_BRIDGE_URL", "http://codex-tls-bridge:8090/")
    monkeypatch.setenv("CODEX_TLS_BRIDGE_AUTH", "super-secret-bridge-auth-42")

    # Even when curl_cffi is available, bridge mode MUST bypass curl_cffi completely!
    def fail_if_curl_called(*args: Any, **kwargs: Any) -> Any:
        raise AssertionError("curl_cffi must NOT be called when CODEX_TLS_BRIDGE_URL is configured")

    monkeypatch.setattr(prober_module, "HAS_CURL_CFFI", True)
    monkeypatch.setattr(prober_module, "CurlAsyncSession", fail_if_curl_called)

    def handler(request: httpx.Request) -> httpx.Response:
        return _make_sse_response(
            [
                ("response.output_text.delta", {"type": "response.output_text.delta", "delta": "Ciallo～"}),
                ("response.output_text.delta", {"type": "response.output_text.delta", "delta": "(∠・ω< )⌒★"}),
                (
                    "response.completed",
                    {
                        "type": "response.completed",
                        "response": {
                            "output": [{"content": [{"text": "Ciallo～(∠・ω< )⌒★"}]}],
                        },
                    },
                ),
            ]
        )

    client_kwargs_log, requests_log = _patch_httpx_transport(monkeypatch, handler)

    fake = _make_fake_client_with_socks5_proxy()
    prober = AccountProber(fake)
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])
    req_cfg["codex_user_agent"] = "codex_cli_rs/0.177.4 (Ubuntu 22.4.0; x86_64) xterm-256color"
    req_cfg["codex_client_version"] = "0.177.4"

    with caplog.at_level(logging.DEBUG):
        results = await prober.probe_account(1, [q_ciallo], req_cfg)

    assert len(results) == 1
    assert results[0].status == "normal"
    assert results[0].http_status == 200
    assert results[0].raw_answer == "Ciallo～(∠・ω< )⌒★"
    # Proxy display in result is masked (never leaks password)
    assert results[0].proxy_used == "socks5://iso_user_9:***@10.0.0.9:1080"

    # httpx.AsyncClient MUST be initialized with proxy=None (bridge dials SOCKS5 itself)
    assert len(client_kwargs_log) == 1
    assert client_kwargs_log[0]["proxy"] is None
    assert client_kwargs_log[0]["http2"] is False
    assert client_kwargs_log[0]["trust_env"] is False
    assert client_kwargs_log[0]["follow_redirects"] is False

    # Verify exact HTTP request URL and headers
    assert len(requests_log) == 1
    req = requests_log[0]
    assert req.method == "POST"
    assert str(req.url) == "http://codex-tls-bridge:8090/backend-api/codex/responses"
    assert req.headers["X-Bridge-Target-URL"] == CODEX_RESPONSES_URL
    assert req.headers["X-Bridge-Auth"] == "super-secret-bridge-auth-42"
    assert req.headers["X-Bridge-Proxy-URL"] == "socks5://iso_user_9:iso_secret_9@10.0.0.9:1080"
    assert req.headers["X-Bridge-Account-Id"] == "sub2api-1"

    # Official Codex 0.179.0 headers must remain intact & non-official headers absent
    lower_keys = {k.lower() for k in req.headers.keys()}
    assert "session_id" not in lower_keys
    assert "conversation_id" not in lower_keys
    assert "x-codex-installation-id" not in lower_keys
    assert "openai-beta" not in lower_keys
    assert req.headers["Authorization"] == "Bearer tok_test_1"
    expected_persona_ua = resolve_codex_account_user_agent(
        fake.accounts[1],
        req_cfg["codex_user_agent"],
        req_cfg["codex_client_version"],
    )
    assert expected_persona_ua == "codex_cli_rs/0.177.4 (Ubuntu 24.4.0; aarch64) xterm-256color"
    assert req.headers["user-agent"] == expected_persona_ua
    assert req.headers["originator"] == "codex_cli_rs"
    assert req.headers["version"] == "0.177.4"
    assert req.headers["chatgpt-account-id"] == "acct_chatgpt_001"
    assert req.headers["accept"] == "text/event-stream"
    assert req.headers["session-id"] == req.headers["thread-id"] == req.headers["x-client-request-id"]
    assert req.headers["x-codex-window-id"] == f"{req.headers['thread-id']}:0"
    assert req.headers["x-codex-beta-features"] == "remote_compaction_v2"
    assert req.headers["x-codex-routing-hint"] == f"model={req_cfg['openai_oauth_model']}"
    assert req.headers["x-codex-turn-metadata"]

    # Secrets must NEVER appear anywhere in logs!
    combined_logs = "\n".join(rec.getMessage() for rec in caplog.records)
    assert "super-secret-bridge-auth-42" not in combined_logs
    assert "iso_secret_9" not in combined_logs


@pytest.mark.asyncio
async def test_prober_bridge_omits_proxy_header_when_use_proxy_false_or_no_proxy(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return _make_sse_response(
            [("response.output_text.done", {"type": "response.output_text.done", "text": "Ciallo~(c・w<)★"})]
        )

    client_kwargs_log, requests_log = _patch_httpx_transport(monkeypatch, handler)
    fake = _make_fake_client_with_socks5_proxy()
    prober = AccountProber(
        fake,
        codex_tls_bridge_url="http://codex-tls-bridge:8090",
        codex_tls_bridge_auth="",
    )
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])
    req_cfg["use_proxy"] = False

    res = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert res[0].status == "normal"
    assert res[0].proxy_used == "direct"
    assert client_kwargs_log[0]["proxy"] is None
    assert requests_log[0].headers["X-Bridge-Target-URL"] == CODEX_RESPONSES_URL
    assert requests_log[0].headers["X-Bridge-Account-Id"] == "sub2api-1"
    assert "X-Bridge-Auth" not in requests_log[0].headers
    assert "X-Bridge-Proxy-URL" not in requests_log[0].headers


@pytest.mark.asyncio
async def test_prober_bridge_handles_sse_overload_429_break_401_refresh_and_transport_error(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    fake = _make_fake_client_with_socks5_proxy()
    refresh_calls: list[int] = []

    async def tracked_refresh(account_id: int) -> Any:
        refresh_calls.append(account_id)
        fake.accounts[account_id]["credentials"]["access_token"] = "tok_refreshed_via_bridge"
        return {"ok": True}

    fake.refresh_account_token = tracked_refresh  # type: ignore[method-assign]
    prober = AccountProber(
        fake,
        codex_tls_bridge_url="http://codex-tls-bridge:8090",
        codex_tls_bridge_auth="auth-tok",
    )
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    q_candy = copy.deepcopy(DEFAULT_SETTINGS["questions"][1])
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])

    # 1. HTTP 200 SSE server_is_overloaded -> upstream_503
    def handler_overload(request: httpx.Request) -> httpx.Response:
        return _make_sse_response(
            [
                (
                    "error",
                    {
                        "type": "error",
                        "error": {
                            "code": "server_is_overloaded",
                            "message": "Our servers are currently overloaded. Please try again later.",
                        },
                    },
                )
            ]
        )

    _, reqs_overload = _patch_httpx_transport(monkeypatch, handler_overload)
    res_overload = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert len(reqs_overload) == 1
    assert str(reqs_overload[0].url) == "http://codex-tls-bridge:8090/backend-api/codex/responses"
    assert res_overload[0].status == "upstream_503"
    assert res_overload[0].http_status == 200
    assert "server_is_overloaded" in res_overload[0].error_detail

    # 2. HTTP 429 -> rate_limited and breaks immediately without probing Q2
    def handler_429(request: httpx.Request) -> httpx.Response:
        return httpx.Response(429, json={"error": {"message": "Too Many Requests - rate limit exceeded"}})

    _, reqs_429 = _patch_httpx_transport(monkeypatch, handler_429)
    res_429 = await prober.probe_account(1, [q_ciallo, q_candy], req_cfg)
    assert len(reqs_429) == 1
    assert len(res_429) == 1
    assert res_429[0].status == "rate_limited"
    assert res_429[0].http_status == 429

    # 3. HTTP 401 -> auto refresh token and retry through bridge with updated Authorization
    attempts_401 = 0

    def handler_401_then_ok(request: httpx.Request) -> httpx.Response:
        nonlocal attempts_401
        attempts_401 += 1
        if attempts_401 == 1:
            return httpx.Response(401, json={"error": {"message": "token expired"}})
        return _make_sse_response(
            [("response.output_text.delta", {"type": "response.output_text.delta", "delta": "Ciallo～(∠・ω< )⌒★"})]
        )

    kwargs_401, reqs_401 = _patch_httpx_transport(monkeypatch, handler_401_then_ok)
    res_401 = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert len(refresh_calls) == 1
    assert len(reqs_401) == 2
    assert all(k["proxy"] is None for k in kwargs_401)
    assert reqs_401[0].headers["Authorization"] == "Bearer tok_test_1"
    assert reqs_401[1].headers["Authorization"] == "Bearer tok_refreshed_via_bridge"
    assert reqs_401[1].headers["X-Bridge-Auth"] == "auth-tok"
    assert reqs_401[1].headers["X-Bridge-Proxy-URL"] == "socks5://iso_user_9:iso_secret_9@10.0.0.9:1080"
    assert reqs_401[1].headers["X-Bridge-Account-Id"] == "sub2api-1"
    assert res_401[0].status == "normal"

    # 4. Raw HTTP 503 via bridge -> upstream_503
    def handler_503(request: httpx.Request) -> httpx.Response:
        return httpx.Response(503, text="Service Unavailable")

    _, reqs_503 = _patch_httpx_transport(monkeypatch, handler_503)
    res_503 = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert len(reqs_503) == 1
    assert res_503[0].status == "upstream_503"
    assert res_503[0].http_status == 503

    # 5. Unexpected 302 redirect from bridge -> error (never followed, never falsely degraded)
    def handler_302(request: httpx.Request) -> httpx.Response:
        return httpx.Response(302, headers={"location": "https://evil.example/steal"})

    _, reqs_302 = _patch_httpx_transport(monkeypatch, handler_302)
    res_302 = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert len(reqs_302) == 1
    assert res_302[0].status == "error"
    assert res_302[0].http_status == 302

    # 6. Bridge connection error must fail closed (never silently fall back to curl_cffi / OpenSSL)
    def fail_if_curl_called(*args: Any, **kwargs: Any) -> Any:
        raise AssertionError("Must NOT fall back to curl_cffi when bridge is configured and unreachable")

    monkeypatch.setattr(prober_module, "HAS_CURL_CFFI", True)
    monkeypatch.setattr(prober_module, "CurlAsyncSession", fail_if_curl_called)

    def handler_connect_err(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("bridge down", request=request)

    _, reqs_err = _patch_httpx_transport(monkeypatch, handler_connect_err)
    res_err = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert len(reqs_err) == 1
    assert res_err[0].status == "error"
    assert res_err[0].http_status is None
    assert "Network error" in res_err[0].error_detail


@pytest.mark.asyncio
async def test_prober_direct_behavior_unchanged_when_bridge_url_empty(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.delenv("CODEX_TLS_BRIDGE_URL", raising=False)
    monkeypatch.delenv("CODEX_TLS_BRIDGE_AUTH", raising=False)

    # Case A: httpx direct path (HAS_CURL_CFFI = False) hits chatgpt.com directly WITH proxy and NO bridge headers
    monkeypatch.setattr(prober_module, "HAS_CURL_CFFI", False)

    def handler(request: httpx.Request) -> httpx.Response:
        return _make_sse_response(
            [("response.output_text.delta", {"type": "response.output_text.delta", "delta": "Ciallo～(∠・ω< )⌒★"})]
        )

    client_kwargs_log, requests_log = _patch_httpx_transport(monkeypatch, handler)
    fake = _make_fake_client_with_socks5_proxy()
    prober = AccountProber(fake)
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])

    res = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert res[0].status == "normal"
    assert len(client_kwargs_log) == 1
    assert client_kwargs_log[0]["proxy"] == "socks5://iso_user_9:iso_secret_9@10.0.0.9:1080"
    assert client_kwargs_log[0]["http2"] is True
    assert client_kwargs_log[0]["follow_redirects"] is True

    assert len(requests_log) == 1
    assert str(requests_log[0].url) == CODEX_RESPONSES_URL
    assert "X-Bridge-Target-URL" not in requests_log[0].headers
    assert "X-Bridge-Auth" not in requests_log[0].headers
    assert "X-Bridge-Proxy-URL" not in requests_log[0].headers
    assert "X-Bridge-Account-Id" not in requests_log[0].headers

    # Case B: curl_cffi direct path (HAS_CURL_CFFI = True) hits chatgpt.com directly with proxies and NO bridge headers
    curl_calls: list[dict[str, Any]] = []

    class FakeCurlResponse:
        status_code = 200

        async def __aenter__(self) -> "FakeCurlResponse":
            return self

        async def __aexit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
            return None

        async def aiter_lines(self):
            yield b'data: {"type": "response.output_text.delta", "delta": "Ciallo~(c\xe3\x83\xbbw<)\xe2\x98\x85"}'

    class FakeCurlSession:
        def __init__(self, *, impersonate: str, proxies: Any, timeout: float) -> None:
            self._init = {"impersonate": impersonate, "proxies": proxies, "timeout": timeout}

        async def __aenter__(self) -> "FakeCurlSession":
            return self

        async def __aexit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
            return None

        def stream(self, method: str, url: str, headers: dict[str, str], json: dict[str, Any]) -> FakeCurlResponse:
            curl_calls.append({"init": self._init, "method": method, "url": url, "headers": dict(headers)})
            return FakeCurlResponse()

    monkeypatch.setattr(prober_module, "HAS_CURL_CFFI", True)
    monkeypatch.setattr(prober_module, "CurlAsyncSession", FakeCurlSession)

    res_curl = await prober.probe_account(1, [q_ciallo], req_cfg)
    assert res_curl[0].status == "normal"
    assert len(curl_calls) == 1
    assert curl_calls[0]["url"] == CODEX_RESPONSES_URL
    assert curl_calls[0]["init"]["proxies"] == {
        "http": "socks5://iso_user_9:iso_secret_9@10.0.0.9:1080",
        "https": "socks5://iso_user_9:iso_secret_9@10.0.0.9:1080",
    }
    assert "X-Bridge-Target-URL" not in curl_calls[0]["headers"]
    assert "X-Bridge-Auth" not in curl_calls[0]["headers"]
    assert "X-Bridge-Proxy-URL" not in curl_calls[0]["headers"]
    assert "X-Bridge-Account-Id" not in curl_calls[0]["headers"]


@pytest.mark.asyncio
async def test_openai_apikey_probe_never_uses_codex_tls_bridge(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            json={"choices": [{"message": {"content": "Ciallo～(∠・ω< )⌒★"}}]},
        )

    client_kwargs_log, requests_log = _patch_httpx_transport(monkeypatch, handler)
    fake = FakeSub2APIClient()
    fake.accounts[10] = {
        "id": 10,
        "name": "openai-apikey-10",
        "platform": "openai",
        "type": "apikey",
        "status": "active",
        "schedulable": True,
        "group_ids": [],
        "groups": [],
        "extra": {},
        "credentials": {"api_key": "sk-test-key"},
    }
    socks_proxy = copy.deepcopy(fake.proxies[0])

    async def export_apikey(account_id: int) -> dict[str, Any]:
        acc = await fake.get_account(account_id)
        return {"account": acc, "proxy": copy.deepcopy(socks_proxy), "raw": {}}

    fake.export_account_data = export_apikey  # type: ignore[method-assign]

    prober = AccountProber(
        fake,
        codex_tls_bridge_url="http://codex-tls-bridge:8090",
        codex_tls_bridge_auth="secret-auth",
    )
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])

    res = await prober.probe_account(10, [q_ciallo], req_cfg)
    assert res[0].status == "normal"
    assert len(requests_log) == 1
    assert str(requests_log[0].url) == "https://api.openai.com/v1/chat/completions"
    assert client_kwargs_log[0]["proxy"] == "socks5://iso_user_9:iso_secret_9@10.0.0.9:1080"
    assert "X-Bridge-Target-URL" not in requests_log[0].headers
    assert "X-Bridge-Auth" not in requests_log[0].headers
    assert "X-Bridge-Account-Id" not in requests_log[0].headers


def test_create_app_wires_bridge_config_into_prober_without_logging_auth(
    tmp_path: Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    fake = FakeSub2APIClient()
    cfg = AppConfig(
        sub2api_base_url="http://mock-sub2api:8080",
        sub2api_admin_api_key="test-admin-key",
        data_dir=tmp_path,
        public_base_path="/ext/account-checker",
        log_level="INFO",
        codex_tls_bridge_url="http://codex-tls-bridge:8090/",
        codex_tls_bridge_auth="never-log-this-secret-123",
    )
    app = create_app(config=cfg, start_scheduler=False, sub2api_client=fake)

    with caplog.at_level(logging.INFO):
        with TestClient(app) as client:
            r = client.get("/api/health")
            assert r.status_code == 200
            bridge_url, bridge_auth = app.state.container.prober._resolve_codex_tls_bridge()
            assert bridge_url == "http://codex-tls-bridge:8090"
            assert bridge_auth == "never-log-this-secret-123"

    combined_logs = "\n".join(rec.getMessage() for rec in caplog.records)
    assert "http://codex-tls-bridge:8090" in combined_logs
    assert "never-log-this-secret-123" not in combined_logs


def test_build_codex_bridge_request_header_order_matches_go_rust_bridge_v4() -> None:
    # Exact preferred order from Go backend/internal/pkg/httpclient/rust_tls_bridge.go
    base_headers = {
        "User-Agent": "codex_cli_rs/0.177.3 (Ubuntu 22.4.0; x86_64) xterm-256color",
        "Authorization": "Bearer tok-order",
        "chatgpt-account-id": "acct_order_1",
        "originator": "codex_cli_rs",
        "Content-Type": "application/json",
        "Accept": "text/event-stream",
        "x-codex-beta-features": "remote_compaction_v2",
        "x-codex-turn-metadata": '{"turn_id":"t1"}',
        "x-codex-window-id": "sid1:0",
        "x-client-request-id": "sid1",
        "thread-id": "sid1",
        "session-id": "sid1",
        "version": "0.177.3",
        "x-codex-routing-hint": "model=gpt-6.2-sol",
        # Spoofed/hop-by-hop headers MUST be stripped from X-Bridge-Header-Order
        "X-Bridge-Header-Order": "evil,order",
        "Connection": "keep-alive, x-custom-hop",
        "x-custom-hop": "drop-me",
        "Host": "chatgpt.com",
    }

    # 1. Without Content-Encoding and without x-codex-turn-state
    res_plain = _build_codex_bridge_request(
        CODEX_RESPONSES_URL,
        base_headers,
        None,
        bridge_url="http://codex-tls-bridge:8090",
        bridge_auth="sec",
        account_id=7,
    )
    assert res_plain is not None
    _, hdrs_plain = res_plain
    assert hdrs_plain["X-Bridge-Header-Order"] == ",".join(
        [
            "version",
            "session-id",
            "thread-id",
            "x-client-request-id",
            "x-codex-window-id",
            "x-codex-turn-metadata",
            "x-codex-beta-features",
            "accept",
            "content-type",
            "originator",
            "chatgpt-account-id",
            "authorization",
            "user-agent",
            "x-codex-routing-hint",
        ]
    )
    assert "content-encoding" not in hdrs_plain["X-Bridge-Header-Order"]
    assert "x-codex-turn-state" not in hdrs_plain["X-Bridge-Header-Order"]

    # 2. With BOTH Content-Encoding: zstd AND x-codex-turn-state -> exact Go slots
    with_both = {
        **base_headers,
        "Content-Encoding": "zstd",
        "x-codex-turn-state": "opaque-turn-state-v1",
    }
    res_both = _build_codex_bridge_request(
        CODEX_RESPONSES_URL,
        with_both,
        "socks5://u:p@198.51.100.10:1080",
        bridge_url="http://codex-tls-bridge:8090",
        bridge_auth="sec",
        account_id=7,
    )
    assert res_both is not None
    _, hdrs_both = res_both
    assert hdrs_both["X-Bridge-Header-Order"] == ",".join(
        [
            "version",
            "session-id",
            "thread-id",
            "x-client-request-id",
            "x-codex-window-id",
            "x-codex-turn-metadata",
            "x-codex-turn-state",
            "x-codex-beta-features",
            "accept",
            "content-type",
            "content-encoding",
            "originator",
            "chatgpt-account-id",
            "authorization",
            "user-agent",
            "x-codex-routing-hint",
        ]
    )


@pytest.mark.asyncio
async def test_prober_bridge_optional_zstd_compression_legacy_instructions_upgrade_and_fallback(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return _make_sse_response(
            [("response.output_text.delta", {"type": "response.output_text.delta", "delta": "Ciallo～(∠・ω< )⌒★"})]
        )

    fake = _make_fake_client_with_socks5_proxy()
    prober = AccountProber(
        fake,
        codex_tls_bridge_url="http://codex-tls-bridge:8090",
        codex_tls_bridge_auth="auth-zstd",
    )
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])
    # Simulate legacy SQLite config holding old placeholder instructions
    legacy_cfg = {
        **copy.deepcopy(DEFAULT_SETTINGS["request_config"]),
        "instructions": "You are a helpful coding assistant.",
    }

    # Case A: zstandard available -> compresses body, sets Content-Encoding: zstd, and aligns X-Bridge-Header-Order
    compressed_inputs: list[bytes] = []

    class FakeZstdCompressor:
        def __init__(self, level: int = 3) -> None:
            self.level = level

        def compress(self, data: bytes) -> bytes:
            compressed_inputs.append(data)
            return b"FAKE_ZSTD_FRAME:" + data

    class FakeZstdModule:
        ZstdCompressor = FakeZstdCompressor

    monkeypatch.setattr(prober_module, "_zstd", FakeZstdModule)
    _, reqs_zstd = _patch_httpx_transport(monkeypatch, handler)
    res_zstd = await prober.probe_account(1, [q_ciallo], legacy_cfg)
    assert res_zstd[0].status == "normal"
    assert len(reqs_zstd) == 1
    req_z = reqs_zstd[0]
    assert req_z.headers["content-encoding"] == "zstd"
    assert req_z.content.startswith(b"FAKE_ZSTD_FRAME:")
    order_z = req_z.headers["x-bridge-header-order"].split(",")
    assert order_z.index("content-type") + 1 == order_z.index("content-encoding")
    assert order_z.index("content-encoding") + 1 == order_z.index("originator")
    # Legacy placeholder upgraded to official Codex GPT-6 base prompt
    sent_payload = json.loads(compressed_inputs[0].decode("utf-8"))
    assert sent_payload["instructions"] == prober_module.DEFAULT_CODEX_INSTRUCTIONS
    assert "GPT-6" in sent_payload["instructions"]
    assert "GPT-5" not in sent_payload["instructions"]

    # Case B: zstandard missing (_zstd is None) -> gracefully falls back to uncompressed JSON, never crashes
    monkeypatch.setattr(prober_module, "_zstd", None)
    _, reqs_plain = _patch_httpx_transport(monkeypatch, handler)
    res_plain = await prober.probe_account(1, [q_ciallo], legacy_cfg)
    assert res_plain[0].status == "normal"
    assert len(reqs_plain) == 1
    req_p = reqs_plain[0]
    assert "content-encoding" not in {k.lower() for k in req_p.headers.keys()}
    assert "content-encoding" not in req_p.headers["x-bridge-header-order"].split(",")
    plain_payload = json.loads(req_p.content.decode("utf-8"))
    assert plain_payload["instructions"] == prober_module.DEFAULT_CODEX_INSTRUCTIONS

    # Case C: zstandard available but codex_compress_zstd=False -> stays uncompressed
    monkeypatch.setattr(prober_module, "_zstd", FakeZstdModule)
    _, reqs_off = _patch_httpx_transport(monkeypatch, handler)
    res_off = await prober.probe_account(1, [q_ciallo], {**legacy_cfg, "codex_compress_zstd": False})
    assert res_off[0].status == "normal"
    assert "content-encoding" not in {k.lower() for k in reqs_off[0].headers.keys()}
    assert "content-encoding" not in reqs_off[0].headers["x-bridge-header-order"].split(",")
