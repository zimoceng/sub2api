from __future__ import annotations

import copy
import hashlib
import json
import logging
import time
from typing import Any, Optional

import httpx

from .utils import extract_account_group_ids, parse_iso, to_iso

logger = logging.getLogger(__name__)

_UNSET = object()

SAFE_PUT_FIELDS = (
    "name",
    "notes",
    "type",
    "status",
    "concurrency",
    "priority",
    "rate_multiplier",
    "proxy_id",
    "group_ids",
    "expires_at",
    "auto_pause_on_expired",
)


class Sub2APIError(Exception):
    def __init__(self, message: str, status_code: Optional[int] = None, payload: Any = None) -> None:
        super().__init__(message)
        self.status_code = status_code
        self.payload = payload


def _unwrap_response(payload: Any) -> Any:
    if isinstance(payload, dict) and "data" in payload and ("code" in payload or "message" in payload):
        code = payload.get("code")
        if code is not None and code != 0:
            raise Sub2APIError(str(payload.get("message") or f"Sub2API error code {code}"), payload=payload)
        return payload["data"]
    return payload


NON_TEXT_MODEL_KEYWORDS = (
    "dall-e",
    "gpt-image",
    "image",
    "imagen",
    "tts",
    "whisper",
    "audio",
    "transcribe",
    "realtime",
    "sora",
    "video",
    "veo",
    "embedding",
    "embed",
    "moderation",
    "babbage",
    "davinci",
)


def _is_text_chat_model(model_id: str) -> bool:
    low = model_id.strip().lower()
    if not low:
        return False
    return not any(kw in low for kw in NON_TEXT_MODEL_KEYWORDS)


class Sub2APIClient:
    def __init__(self, base_url: str, admin_api_key: str = "", timeout: float = 30.0) -> None:
        self.base_url = base_url.rstrip("/")
        self._admin_api_key = admin_api_key.strip()
        self.timeout = timeout
        self._http: Optional[httpx.AsyncClient] = None
        # sha256(jwt) -> (expiry_monotonic, user_dict)
        self._jwt_cache: dict[str, tuple[float, dict[str, Any]]] = {}
        # account_id -> (expiry_monotonic, [model_id, ...])
        self._models_cache: dict[int, tuple[float, list[str]]] = {}
        # time_range -> (expiry_monotonic, {account_id: {last_at, count, last_message}})
        self._ops_502_cache: dict[str, tuple[float, dict[int, dict[str, Any]]]] = {}
        # proxy_id -> (expiry_monotonic, (healthy, message))
        self._proxy_test_cache: dict[int, tuple[float, tuple[bool, str]]] = {}
        self.proxy_test_cache_ttl: float = 60.0
        # account_id -> (expiry_monotonic, usage_dict_or_none)
        self._batch_usage_cache: dict[int, tuple[float, Optional[dict[str, Any]]]] = {}
        self.batch_usage_cache_ttl: float = 10.0

    @property
    def admin_api_key(self) -> str:
        return self._admin_api_key

    def set_admin_api_key(self, key: str) -> None:
        self._admin_api_key = (key or "").strip()

    async def _get_http(self) -> httpx.AsyncClient:
        if self._http is None or self._http.is_closed:
            self._http = httpx.AsyncClient(
                base_url=self.base_url,
                timeout=httpx.Timeout(self.timeout, connect=10.0),
                follow_redirects=True,
            )
        return self._http

    async def close(self) -> None:
        if self._http is not None and not self._http.is_closed:
            await self._http.aclose()
        self._http = None

    def _admin_headers(self, override_key: Optional[str] = None) -> dict[str, str]:
        key = (override_key if override_key is not None else self._admin_api_key).strip()
        headers = {"Accept": "application/json"}
        if key:
            headers["x-api-key"] = key
        return headers

    async def _request_json(
        self,
        method: str,
        path: str,
        *,
        params: Optional[dict[str, Any]] = None,
        json_body: Any = None,
        headers: Optional[dict[str, str]] = None,
        use_admin_key: bool = True,
        timeout: Optional[float] = None,
    ) -> Any:
        client = await self._get_http()
        req_headers = self._admin_headers() if use_admin_key else {"Accept": "application/json"}
        if headers:
            req_headers.update(headers)
        try:
            resp = await client.request(
                method,
                path,
                params=params,
                json=json_body,
                headers=req_headers,
                timeout=timeout or self.timeout,
            )
        except httpx.HTTPError as exc:
            raise Sub2APIError(f"Sub2API network error ({method} {path}): {exc}") from exc

        text = resp.text
        data: Any = None
        if text:
            try:
                data = resp.json()
            except ValueError:
                data = text

        if resp.status_code >= 400:
            msg = f"HTTP {resp.status_code}"
            if isinstance(data, dict):
                msg = str(data.get("message") or data.get("error") or data.get("detail") or msg)
            elif isinstance(data, str) and data.strip():
                msg = f"HTTP {resp.status_code}: {data.strip()[:200]}"
            raise Sub2APIError(msg, status_code=resp.status_code, payload=data)

        return _unwrap_response(data)

    # ------------------------------------------------------------------
    # Health & Auth
    # ------------------------------------------------------------------
    async def health(self) -> dict[str, Any]:
        connected = False
        version = ""
        try:
            res = await self._request_json("GET", "/health", use_admin_key=False, timeout=5.0)
            connected = True
            if isinstance(res, dict):
                version = str(res.get("version") or "")
        except Exception:
            connected = False

        if connected and not version:
            try:
                pub = await self.public_settings()
                if isinstance(pub, dict):
                    version = str(pub.get("version") or pub.get("app_version") or "")
            except Exception:
                pass
        return {"connected": connected, "version": version}

    async def public_settings(self) -> dict[str, Any]:
        res = await self._request_json("GET", "/api/v1/settings/public", use_admin_key=False, timeout=8.0)
        return res if isinstance(res, dict) else {}

    async def verify_admin_jwt(self, token: str) -> Optional[dict[str, Any]]:
        clean = (token or "").strip()
        if not clean:
            return None
        cache_key = hashlib.sha256(clean.encode("utf-8")).hexdigest()
        now_mono = time.monotonic()
        cached = self._jwt_cache.get(cache_key)
        if cached and cached[0] > now_mono:
            return cached[1]

        try:
            data = await self._request_json(
                "GET",
                "/api/v1/auth/me",
                headers={"Authorization": f"Bearer {clean}"},
                use_admin_key=False,
                timeout=10.0,
            )
        except Sub2APIError:
            return None

        if not isinstance(data, dict):
            return None
        role = str(data.get("role") or "").lower()
        status = str(data.get("status") or "").lower()
        if role != "admin" or status != "active":
            return None

        user = {
            "id": data.get("id"),
            "email": data.get("email") or "",
            "username": data.get("username") or data.get("email") or "admin",
            "role": "admin",
            "status": status,
        }
        # Cache verified admin JWT for 60s
        if len(self._jwt_cache) > 512:
            self._jwt_cache = {k: v for k, v in self._jwt_cache.items() if v[0] > now_mono}
        self._jwt_cache[cache_key] = (now_mono + 60.0, user)
        return user

    async def validate_admin_api_key(self, api_key: str) -> bool:
        clean = (api_key or "").strip()
        if not clean:
            return False
        for path in ("/api/v1/admin/settings/admin-api-key", "/api/v1/admin/groups/all", "/api/v1/admin/settings"):
            try:
                await self._request_json(
                    "GET",
                    path,
                    headers={"x-api-key": clean},
                    use_admin_key=False,
                    timeout=10.0,
                )
                return True
            except Sub2APIError as exc:
                if exc.status_code in (401, 403):
                    return False
                if exc.status_code == 404:
                    continue
                return False
        return False

    async def login(self, email: str, password: str) -> dict[str, Any]:
        data = await self._request_json(
            "POST",
            "/api/v1/auth/login",
            json_body={"email": email, "password": password},
            use_admin_key=False,
            timeout=15.0,
        )
        if not isinstance(data, dict):
            raise Sub2APIError("Unexpected login response from Sub2API")
        token = str(data.get("access_token") or data.get("token") or "")
        if not token:
            raise Sub2APIError("Login succeeded but no token returned")
        user = data.get("user") if isinstance(data.get("user"), dict) else {}
        verified = await self.verify_admin_jwt(token)
        if verified is None:
            role = str(user.get("role") or "").strip().lower()
            raw_status = str(user.get("status") or "").strip().lower()
            if role != "admin" or raw_status not in ("", "active"):
                raise Sub2APIError("Active admin privileges required", status_code=403)
            verified = {
                "id": user.get("id"),
                "email": user.get("email") or email,
                "username": user.get("username") or email,
                "role": "admin",
                "status": raw_status or "active",
            }
        return {"token": token, "auth_type": "jwt", "user": verified}

    # ------------------------------------------------------------------
    # Accounts & Groups Admin API
    # ------------------------------------------------------------------
    async def list_accounts(self, page_size: int = 200) -> list[dict[str, Any]]:
        all_items: list[dict[str, Any]] = []
        seen_ids: set[int] = set()
        page = 1
        max_pages = 50

        while page <= max_pages:
            data = await self._request_json(
                "GET",
                "/api/v1/admin/accounts",
                params={"page": page, "page_size": page_size},
            )
            items: list[dict[str, Any]] = []
            total = 0
            pages = 0
            if isinstance(data, list):
                items = [x for x in data if isinstance(x, dict)]
            elif isinstance(data, dict):
                raw_items = data.get("items") or data.get("accounts") or data.get("list") or []
                if isinstance(raw_items, list):
                    items = [x for x in raw_items if isinstance(x, dict)]
                total = int(data.get("total") or 0)
                pages = int(data.get("pages") or data.get("total_pages") or 0)

            for acc in items:
                aid = acc.get("id")
                if aid is not None:
                    aid_int = int(aid)
                    if aid_int in seen_ids:
                        continue
                    seen_ids.add(aid_int)
                all_items.append(acc)

            if not items or len(items) < page_size:
                break
            if pages > 0 and page >= pages:
                break
            if total > 0 and len(all_items) >= total:
                break
            page += 1

        return all_items

    async def list_all_accounts(self, page_size: int = 200) -> list[dict[str, Any]]:
        return await self.list_accounts(page_size=page_size)

    @staticmethod
    def _sanitize_proxy(raw: dict[str, Any]) -> Optional[dict[str, Any]]:
        """Extract strictly non-sensitive proxy fields; NEVER expose username/password."""
        raw_id = raw.get("id")
        if raw_id is None:
            return None
        try:
            pid = int(raw_id)
        except (TypeError, ValueError):
            return None
        port_raw = raw.get("port")
        port_val: Optional[int] = None
        if port_raw is not None and port_raw != "":
            try:
                port_val = int(port_raw)
            except (TypeError, ValueError):
                port_val = None
        item: dict[str, Any] = {
            "id": pid,
            "name": str(raw.get("name") or f"#{pid}"),
            "protocol": str(raw.get("protocol") or ""),
            "host": str(raw.get("host") or ""),
            "port": port_val,
            "status": str(raw.get("status") or "active"),
        }
        if raw.get("account_count") is not None and raw.get("account_count") != "":
            try:
                item["account_count"] = int(raw["account_count"])
            except (TypeError, ValueError):
                pass
        return item

    async def list_all_proxies(self, page_size: int = 200) -> list[dict[str, Any]]:
        all_items: list[dict[str, Any]] = []
        seen_ids: set[int] = set()
        page = 1
        max_pages = 50

        while page <= max_pages:
            data = await self._request_json(
                "GET",
                "/api/v1/admin/proxies",
                params={"page": page, "page_size": page_size},
            )
            items: list[dict[str, Any]] = []
            total = 0
            pages = 0
            if isinstance(data, list):
                items = [x for x in data if isinstance(x, dict)]
            elif isinstance(data, dict):
                raw_items = data.get("items") or data.get("proxies") or data.get("list") or []
                if isinstance(raw_items, list):
                    items = [x for x in raw_items if isinstance(x, dict)]
                total = int(data.get("total") or 0)
                pages = int(data.get("pages") or data.get("total_pages") or 0)

            for raw_proxy in items:
                sanitized = self._sanitize_proxy(raw_proxy)
                if sanitized is None:
                    continue
                pid = sanitized["id"]
                if pid in seen_ids:
                    continue
                seen_ids.add(pid)
                all_items.append(sanitized)

            if not items or len(items) < page_size:
                break
            if pages > 0 and page >= pages:
                break
            if total > 0 and len(all_items) >= total:
                break
            page += 1

        return all_items

    def clear_proxy_test_cache(self, proxy_id: Optional[int] = None) -> None:
        if proxy_id is None:
            self._proxy_test_cache.clear()
        else:
            try:
                self._proxy_test_cache.pop(int(proxy_id), None)
            except (TypeError, ValueError):
                pass

    async def test_proxy(
        self,
        proxy_id: int,
        timeout: float = 12.0,
        *,
        use_cache: bool = True,
        cache_ttl: Optional[float] = None,
    ) -> tuple[bool, str]:
        """Run a live Sub2API proxy health test via POST /api/v1/admin/proxies/{proxy_id}/test.

        Uses a lightweight short-TTL in-memory cache (default 60s) and NEVER raises unhandled exceptions.
        """
        if isinstance(proxy_id, bool):
            return False, f"Invalid proxy_id: {proxy_id}"
        try:
            pid = int(proxy_id)
        except (TypeError, ValueError):
            return False, f"Invalid proxy_id: {proxy_id}"
        if pid <= 0:
            return False, f"Invalid proxy_id: {pid}"

        ttl = self.proxy_test_cache_ttl if cache_ttl is None else max(0.0, float(cache_ttl))
        now_mono = time.monotonic()
        if use_cache and ttl > 0.0:
            cached = self._proxy_test_cache.get(pid)
            if cached and cached[0] > now_mono:
                return cached[1]

        result: tuple[bool, str]
        try:
            data = await self._request_json(
                "POST",
                f"/api/v1/admin/proxies/{pid}/test",
                timeout=max(1.0, float(timeout)),
            )
            if isinstance(data, dict):
                if "success" in data:
                    ok = bool(data.get("success"))
                elif "ok" in data:
                    ok = bool(data.get("ok"))
                else:
                    ok = False
                raw_msg = data.get("message") or data.get("error") or data.get("detail")
                msg = str(raw_msg).strip() if raw_msg is not None and str(raw_msg).strip() else (
                    "ok" if ok else "proxy test failed"
                )
                result = (ok, msg)
            else:
                result = (False, f"Unexpected proxy test payload: {str(data)[:160]}")
        except Sub2APIError as exc:
            result = (False, str(exc) or "Sub2API proxy test error")
        except Exception as exc:
            result = (False, str(exc) or f"{type(exc).__name__}")

        if ttl > 0.0:
            store_mono = time.monotonic()
            if len(self._proxy_test_cache) > 512:
                self._proxy_test_cache = {
                    k: v for k, v in self._proxy_test_cache.items() if v[0] > store_mono
                }
            self._proxy_test_cache[pid] = (store_mono + ttl, result)

        return result

    async def get_account(self, account_id: int) -> dict[str, Any]:
        data = await self._request_json("GET", f"/api/v1/admin/accounts/{int(account_id)}")
        if not isinstance(data, dict):
            raise Sub2APIError(f"Account {account_id} not found or invalid payload")
        return data

    async def get_account_models(self, account_id: int, *, force_refresh: bool = False) -> list[str]:
        aid = int(account_id)
        now_mono = time.monotonic()
        if not force_refresh:
            cached = self._models_cache.get(aid)
            if cached and cached[0] > now_mono:
                return list(cached[1])

        data = await self._request_json("GET", f"/api/v1/admin/accounts/{aid}/models", timeout=15.0)
        raw_items: list[Any] = []
        if isinstance(data, list):
            raw_items = data
        elif isinstance(data, dict):
            for key in ("models", "items", "data", "list"):
                val = data.get(key)
                if isinstance(val, list):
                    raw_items = val
                    break

        models: list[str] = []
        seen: set[str] = set()
        for item in raw_items:
            mid = ""
            if isinstance(item, str):
                mid = item.strip()
            elif isinstance(item, dict):
                mid = str(item.get("id") or item.get("model") or item.get("name") or "").strip()
            if not mid or not _is_text_chat_model(mid):
                continue
            low = mid.lower()
            if low in seen:
                continue
            seen.add(low)
            models.append(mid)

        # Cache for 10 minutes
        if len(self._models_cache) > 512:
            self._models_cache = {k: v for k, v in self._models_cache.items() if v[0] > now_mono}
        self._models_cache[aid] = (now_mono + 600.0, models)
        return list(models)

    async def export_account_data(self, account_id: int) -> dict[str, Any]:
        data = await self._request_json(
            "GET",
            "/api/v1/admin/accounts/data",
            params={"ids": str(int(account_id)), "include_proxies": "true"},
        )
        if not isinstance(data, dict):
            raise Sub2APIError(f"Unexpected export data response for account {account_id}")
        accounts = data.get("accounts") or []
        proxies = data.get("proxies") or []
        target_acc: Optional[dict[str, Any]] = None
        if isinstance(accounts, list) and accounts:
            for item in accounts:
                if isinstance(item, dict) and item.get("id") == int(account_id):
                    target_acc = item
                    break
            if target_acc is None and isinstance(accounts[0], dict):
                target_acc = accounts[0]
        if target_acc is None:
            raise Sub2APIError(f"Account {account_id} missing from export payload")

        proxy_map: dict[str, dict[str, Any]] = {}
        if isinstance(proxies, list):
            for p in proxies:
                if isinstance(p, dict) and p.get("proxy_key"):
                    proxy_map[str(p["proxy_key"])] = p
        proxy_key = str(target_acc.get("proxy_key") or "")
        matched_proxy = proxy_map.get(proxy_key) if proxy_key else None
        return {"account": target_acc, "proxy": matched_proxy, "raw": data}

    async def refresh_account_token(self, account_id: int) -> Any:
        return await self._request_json("POST", f"/api/v1/admin/accounts/{int(account_id)}/refresh")

    async def native_connect_test(
        self,
        account_id: int,
        model_id: str = "",
        prompt: Optional[str] = None,
        timeout: float = 90.0,
    ) -> dict[str, Any]:
        client = await self._get_http()
        body: dict[str, Any] = {}
        if model_id:
            body["model_id"] = model_id
        if prompt is not None:
            body["prompt"] = prompt

        headers = self._admin_headers()
        headers["Accept"] = "text/event-stream, application/json"
        started = time.perf_counter()
        chunks: list[str] = []
        error_msg = ""
        final_status = "ok"
        http_status = 200

        try:
            async with client.stream(
                "POST",
                f"/api/v1/admin/accounts/{int(account_id)}/test",
                json=body,
                headers=headers,
                timeout=timeout,
            ) as resp:
                http_status = resp.status_code
                content_type = resp.headers.get("content-type", "").lower()
                if resp.status_code >= 400:
                    raw = (await resp.aread()).decode("utf-8", errors="replace")
                    latency = int((time.perf_counter() - started) * 1000)
                    return {
                        "ok": False,
                        "status": "error",
                        "output": "",
                        "latency_ms": latency,
                        "http_status": http_status,
                        "error": f"HTTP {resp.status_code}: {raw[:300]}",
                    }

                if "text/event-stream" not in content_type:
                    raw = (await resp.aread()).decode("utf-8", errors="replace")
                    latency = int((time.perf_counter() - started) * 1000)
                    try:
                        parsed = _unwrap_response(json.loads(raw))
                        if isinstance(parsed, dict):
                            out_text = str(
                                parsed.get("output")
                                or parsed.get("text")
                                or parsed.get("content")
                                or parsed.get("message")
                                or ""
                            )
                            ok = bool(parsed.get("ok", True)) and not parsed.get("error")
                            return {
                                "ok": ok,
                                "status": "ok" if ok else "error",
                                "output": out_text,
                                "latency_ms": latency,
                                "http_status": http_status,
                                "error": str(parsed.get("error") or ""),
                            }
                    except Exception:
                        pass
                    return {
                        "ok": True,
                        "status": "ok",
                        "output": raw.strip(),
                        "latency_ms": latency,
                        "http_status": http_status,
                        "error": "",
                    }

                async for line in resp.aiter_lines():
                    s = line.strip()
                    if not s or s.startswith(":") or not s.startswith("data:"):
                        continue
                    data_str = s[5:].strip()
                    if not data_str or data_str == "[DONE]":
                        continue
                    try:
                        evt = json.loads(data_str)
                    except json.JSONDecodeError:
                        chunks.append(data_str)
                        continue
                    if not isinstance(evt, dict):
                        chunks.append(str(evt))
                        continue
                    evt_type = str(evt.get("type") or evt.get("event") or "").lower()
                    if evt_type in ("error", "test_error", "failed") or evt.get("error"):
                        error_msg = str(evt.get("error") or evt.get("message") or "Native test error")
                        final_status = "error"
                    elif evt_type in ("content", "delta", "text", "chunk", "message"):
                        piece = evt.get("text") or evt.get("content") or evt.get("delta") or ""
                        if isinstance(piece, str) and piece:
                            chunks.append(piece)
                    elif evt_type in ("complete", "done", "test_complete"):
                        if evt.get("success") is False:
                            final_status = "error"
                            error_msg = str(evt.get("error") or evt.get("message") or error_msg or "Test failed")
                        fallback = evt.get("output") or evt.get("text") or evt.get("content")
                        if not chunks and isinstance(fallback, str) and fallback:
                            chunks.append(fallback)
                    else:
                        piece = evt.get("text") or evt.get("delta") or evt.get("content")
                        if isinstance(piece, str) and piece:
                            chunks.append(piece)
        except httpx.TimeoutException as exc:
            latency = int((time.perf_counter() - started) * 1000)
            return {
                "ok": False,
                "status": "error",
                "output": "".join(chunks),
                "latency_ms": latency,
                "http_status": 0,
                "error": f"Timeout: {exc}",
            }
        except httpx.HTTPError as exc:
            latency = int((time.perf_counter() - started) * 1000)
            return {
                "ok": False,
                "status": "error",
                "output": "".join(chunks),
                "latency_ms": latency,
                "http_status": 0,
                "error": f"Network error: {exc}",
            }

        latency = int((time.perf_counter() - started) * 1000)
        ok = final_status == "ok" and not error_msg
        return {
            "ok": ok,
            "status": "ok" if ok else "error",
            "output": "".join(chunks),
            "latency_ms": latency,
            "http_status": http_status,
            "error": error_msg,
        }

    async def set_schedulable(self, account_id: int, schedulable: bool) -> Any:
        return await self._request_json(
            "POST",
            f"/api/v1/admin/accounts/{int(account_id)}/schedulable",
            json_body={"schedulable": bool(schedulable)},
        )

    async def update_account(
        self,
        account_id: int,
        *,
        notes: Any = _UNSET,
        group_ids: Any = _UNSET,
        proxy_id: Any = _UNSET,
        extra: Any = _UNSET,
        credentials: Any = _UNSET,
    ) -> dict[str, Any]:
        """Safely update mutable account fields without sending stale extra/credentials snapshots.

        Sub2API's PUT /api/v1/admin/accounts/:id strictly preserves existing `extra` and
        `credentials` when omitted (nil). Omitting them by default prevents read-modify-write
        races from clobbering fresh gateway `codex_5h_used_percent` / `codex_7d_used_percent`
        usage snapshots or refreshed OAuth tokens.
        """
        current = await self.get_account(account_id)
        payload: dict[str, Any] = {}
        for field_name in SAFE_PUT_FIELDS:
            if field_name in current and current[field_name] is not None:
                payload[field_name] = current[field_name]

        # Ensure group_ids is populated from groups if absent on GET
        if "group_ids" not in payload:
            payload["group_ids"] = extract_account_group_ids(current)

        if notes is not _UNSET:
            payload["notes"] = "" if notes is None else str(notes)
        if group_ids is not _UNSET:
            deduped: list[int] = []
            for gid in group_ids or []:
                g_int = int(gid)
                if g_int not in deduped:
                    deduped.append(g_int)
            payload["group_ids"] = deduped
        if proxy_id is not _UNSET:
            payload["proxy_id"] = None if proxy_id is None else int(proxy_id)
        if extra is not _UNSET:
            payload["extra"] = extra
        if credentials is not _UNSET:
            payload["credentials"] = credentials

        # Never send schedulable on PUT /api/v1/admin/accounts/:id
        payload.pop("schedulable", None)

        res = await self._request_json(
            "PUT",
            f"/api/v1/admin/accounts/{int(account_id)}",
            json_body=payload,
        )
        return res if isinstance(res, dict) else payload

    def clear_batch_usage_cache(self, account_id: Optional[int] = None) -> None:
        if account_id is None:
            self._batch_usage_cache.clear()
        else:
            try:
                self._batch_usage_cache.pop(int(account_id), None)
            except (TypeError, ValueError):
                pass

    async def batch_usage(
        self,
        account_ids: list[int],
        force: bool = False,
        *,
        chunk_size: int = 20,
        use_cache: bool = True,
        cache_ttl: Optional[float] = None,
    ) -> dict[int, dict[str, Any]]:
        if not account_ids:
            return {}
        ids = list(dict.fromkeys(int(i) for i in account_ids))
        size = max(1, int(chunk_size))
        ttl = self.batch_usage_cache_ttl if cache_ttl is None else max(0.0, float(cache_ttl))

        merged: dict[int, dict[str, Any]] = {}
        missing_ids: list[int] = []
        now_mono = time.monotonic()

        if (not force) and use_cache and ttl > 0.0:
            for aid in ids:
                cached = self._batch_usage_cache.get(aid)
                if cached is not None and cached[0] > now_mono:
                    if cached[1] is not None:
                        merged[aid] = copy.deepcopy(cached[1])
                else:
                    missing_ids.append(aid)
            if not missing_ids:
                return merged
        else:
            missing_ids = ids

        def _store_chunk_cache(chunk: list[int], chunk_map: dict[int, dict[str, Any]]) -> None:
            if ttl <= 0.0:
                return
            store_mono = time.monotonic()
            if len(self._batch_usage_cache) > 2048:
                self._batch_usage_cache = {
                    k: v for k, v in self._batch_usage_cache.items() if v[0] > store_mono
                }
            expiry = store_mono + ttl
            for cid in chunk:
                entry = chunk_map.get(cid)
                self._batch_usage_cache[cid] = (
                    expiry,
                    copy.deepcopy(entry) if isinstance(entry, dict) else None,
                )

        had_cache_hit = len(missing_ids) < len(ids)
        if len(missing_ids) <= size and not had_cache_hit:
            data = await self._request_json(
                "POST",
                "/api/v1/admin/accounts/usage/batch",
                json_body={"account_ids": missing_ids, "force": bool(force)},
            )
            chunk_map = self._normalize_batch_map(data)
            _store_chunk_cache(missing_ids, chunk_map)
            return chunk_map

        any_succeeded = had_cache_hit
        last_exc: Optional[Exception] = None
        for idx in range(0, len(missing_ids), size):
            chunk = missing_ids[idx : idx + size]
            try:
                data = await self._request_json(
                    "POST",
                    "/api/v1/admin/accounts/usage/batch",
                    json_body={"account_ids": chunk, "force": bool(force)},
                )
                chunk_map = self._normalize_batch_map(data)
                _store_chunk_cache(chunk, chunk_map)
                merged.update(chunk_map)
                any_succeeded = True
            except Exception as exc:
                last_exc = exc
                logger.warning(
                    "batch_usage chunk [%d:%d] (%d accounts) failed: %s",
                    idx,
                    idx + len(chunk),
                    len(chunk),
                    exc,
                )
                continue

        if not any_succeeded and last_exc is not None:
            raise last_exc
        return merged

    async def batch_today_stats(self, account_ids: list[int]) -> dict[int, dict[str, Any]]:
        if not account_ids:
            return {}
        data = await self._request_json(
            "POST",
            "/api/v1/admin/accounts/today-stats/batch",
            json_body={"account_ids": [int(i) for i in account_ids]},
        )
        return self._normalize_batch_map(data)

    async def get_upstream_502_by_account(
        self,
        time_range: str = "30d",
        force: bool = False,
    ) -> dict[int, dict[str, Any]]:
        """Fetch production upstream HTTP 502 errors grouped by account_id, cached for 60s."""
        tr = (time_range or "30d").strip() or "30d"
        now_mono = time.monotonic()
        if not force:
            cached = self._ops_502_cache.get(tr)
            if cached and cached[0] > now_mono:
                return {aid: dict(info) for aid, info in cached[1].items()}

        endpoints = (
            "/api/v1/admin/ops/upstream-errors",
            "/api/v1/admin/ops/errors",
        )
        overload_markers = (
            "servers are currently overloaded",
            "server_is_overloaded",
            "overloaded_error",
        )

        aggregated: dict[int, dict[str, Any]] = {}
        seen_ids: set[str] = set()
        any_succeeded = False
        all_404 = True

        for endpoint in endpoints:
            fetched_items = 0
            try:
                for page in range(1, 6):
                    data = await self._request_json(
                        "GET",
                        endpoint,
                        params={
                            "status_codes": "502",
                            "time_range": tr,
                            "page": page,
                            "page_size": 200,
                        },
                        timeout=10.0,
                    )
                    any_succeeded = True
                    all_404 = False

                    items: list[dict[str, Any]] = []
                    pages = 0
                    total = 0
                    if isinstance(data, list):
                        items = [x for x in data if isinstance(x, dict)]
                    elif isinstance(data, dict):
                        raw_items = data.get("items") or data.get("errors") or data.get("list") or []
                        if isinstance(raw_items, list):
                            items = [x for x in raw_items if isinstance(x, dict)]
                        try:
                            pages = int(data.get("pages") or data.get("total_pages") or 0)
                        except (TypeError, ValueError):
                            pages = 0
                        try:
                            total = int(data.get("total") or 0)
                        except (TypeError, ValueError):
                            total = 0

                    if not items:
                        break

                    fetched_items += len(items)
                    for item in items:
                        raw_id = item.get("id")
                        if raw_id is not None:
                            id_key = str(raw_id).strip()
                            if id_key:
                                if id_key in seen_ids:
                                    continue
                                seen_ids.add(id_key)

                        msg = str(
                            item.get("message")
                            or item.get("error_message")
                            or item.get("error")
                            or ""
                        )
                        combined_msg_low = " ".join(
                            str(v)
                            for v in (
                                item.get("message"),
                                item.get("error_message"),
                                item.get("error"),
                            )
                            if v
                        ).lower()
                        if "concurrency" in combined_msg_low:
                            continue

                        err_type = str(item.get("type") or "").strip().lower()
                        if err_type == "service_unavailable_error" or any(
                            marker in combined_msg_low for marker in overload_markers
                        ):
                            continue

                        raw_aid = item.get("account_id")
                        if raw_aid is None or raw_aid == "":
                            continue
                        try:
                            aid = int(raw_aid)
                        except (TypeError, ValueError):
                            continue
                        if aid <= 0:
                            continue

                        ts_raw = (
                            item.get("created_at")
                            or item.get("occurred_at")
                            or item.get("timestamp")
                            or item.get("time")
                        )
                        ts_dt = parse_iso(ts_raw)
                        ts_iso = to_iso(ts_dt) or (str(ts_raw).strip() if ts_raw else None)
                        msg_preview = msg[:120]

                        entry = aggregated.get(aid)
                        if entry is None:
                            aggregated[aid] = {
                                "_dt": ts_dt,
                                "last_at": ts_iso,
                                "count": 1,
                                "last_message": msg_preview,
                            }
                        else:
                            entry["count"] += 1
                            if ts_dt is not None and (entry["_dt"] is None or ts_dt > entry["_dt"]):
                                entry["_dt"] = ts_dt
                                entry["last_at"] = ts_iso
                                entry["last_message"] = msg_preview
                            elif entry["last_at"] is None and ts_iso is not None:
                                entry["last_at"] = ts_iso
                                entry["last_message"] = msg_preview

                    if pages > 0:
                        if page >= pages:
                            break
                    else:
                        if isinstance(data, list) or len(items) < 200 or (total > 0 and fetched_items >= total):
                            break
            except Sub2APIError as exc:
                logger.debug(
                    "get_upstream_502_by_account endpoint %s unavailable (status=%s): %s",
                    endpoint,
                    exc.status_code,
                    exc,
                )
                if exc.status_code != 404:
                    all_404 = False
                continue
            except Exception as exc:
                logger.debug("get_upstream_502_by_account endpoint %s failed: %s", endpoint, exc)
                all_404 = False
                continue

        if not any_succeeded:
            if all_404:
                self._ops_502_cache[tr] = (now_mono + 60.0, {})
            return {}

        result: dict[int, dict[str, Any]] = {
            aid: {
                "last_at": info["last_at"],
                "count": info["count"],
                "last_message": info["last_message"],
            }
            for aid, info in aggregated.items()
        }
        self._ops_502_cache[tr] = (now_mono + 60.0, result)
        return {aid: dict(info) for aid, info in result.items()}

    @staticmethod
    def _normalize_batch_map(data: Any) -> dict[int, dict[str, Any]]:
        out: dict[int, dict[str, Any]] = {}
        if isinstance(data, dict):
            # Case 1: {"stats": {...}} or {"usage": {...}} or {"items": [...]}
            for nested_key in ("stats", "usage", "usages", "items", "accounts"):
                if nested_key in data and isinstance(data[nested_key], (dict, list)):
                    nested = Sub2APIClient._normalize_batch_map(data[nested_key])
                    if nested:
                        return nested
            for k, v in data.items():
                if isinstance(v, dict):
                    try:
                        out[int(k)] = v
                    except (TypeError, ValueError):
                        continue
        elif isinstance(data, list):
            for item in data:
                if isinstance(item, dict):
                    aid = item.get("account_id") or item.get("id")
                    if aid is not None:
                        try:
                            out[int(aid)] = item
                        except (TypeError, ValueError):
                            continue
        return out

    async def list_all_groups(self) -> list[dict[str, Any]]:
        data = await self._request_json("GET", "/api/v1/admin/groups/all")
        if isinstance(data, list):
            return [g for g in data if isinstance(g, dict)]
        if isinstance(data, dict):
            raw = data.get("items") or data.get("groups") or []
            if isinstance(raw, list):
                return [g for g in raw if isinstance(g, dict)]
        return []

    async def create_group(
        self,
        name: str,
        platform: str,
        description: str = "由降智检测插件自动创建的降智隔离分组",
    ) -> dict[str, Any]:
        payload = {
            "name": name,
            "platform": platform,
            "description": description,
            "rate_multiplier": 1,
            "is_exclusive": False,
            "status": "active",
        }
        res = await self._request_json("POST", "/api/v1/admin/groups", json_body=payload)
        if isinstance(res, dict):
            return res
        raise Sub2APIError("Unexpected response creating group")

    async def find_or_create_group(
        self,
        name: str,
        platform: str,
        description: str = "由降智检测插件自动创建的降智隔离分组",
    ) -> dict[str, Any]:
        target_name = name.strip()
        target_platform = platform.strip().lower()
        groups = await self.list_all_groups()
        for g in groups:
            g_name = str(g.get("name") or "").strip()
            g_plat = str(g.get("platform") or "").strip().lower()
            if g_name == target_name and g_plat == target_platform:
                return g
        return await self.create_group(target_name, target_platform, description=description)
