from __future__ import annotations

import copy
from typing import Any, Optional

from app.sub2api_client import Sub2APIClient, Sub2APIError, _UNSET


class FakeSub2APIClient(Sub2APIClient):
    """In-memory mock of Sub2API v0.2.26 Admin API for deterministic unit/API testing."""

    def __init__(self, admin_api_key: str = "test-admin-key") -> None:
        super().__init__("http://mock-sub2api:8080", admin_api_key=admin_api_key)
        self.groups: list[dict[str, Any]] = [
            {"id": 2, "name": "chatgpt测试", "platform": "openai", "status": "active", "rate_multiplier": 1},
            {"id": 3, "name": "plus主力", "platform": "openai", "status": "active", "rate_multiplier": 1},
        ]
        self.proxies: list[dict[str, Any]] = [
            {
                "id": 9,
                "name": "iso-proxy-09",
                "protocol": "socks5",
                "host": "10.0.0.9",
                "port": 1080,
                "username": "iso_user_9",
                "password": "iso_secret_9",
                "status": "active",
            },
            {
                "id": 10,
                "name": "prod-proxy-10",
                "protocol": "http",
                "host": "10.0.0.10",
                "port": 8080,
                "username": "prod_user_10",
                "password": "prod_secret_10",
                "status": "active",
            },
            {
                "id": 12,
                "name": "iso-proxy-12",
                "protocol": "socks5",
                "host": "10.0.0.12",
                "port": 1080,
                "username": "iso_user_12",
                "password": "iso_secret_12",
                "status": "active",
            },
            {
                "id": 13,
                "name": "iso-proxy-13",
                "protocol": "http",
                "host": "10.0.0.13",
                "port": 8080,
                "status": "active",
            },
            {
                "id": 15,
                "name": "prod-proxy-15",
                "protocol": "http",
                "host": "10.0.0.15",
                "port": 8080,
                "username": "prod_user_15",
                "password": "prod_secret_15",
                "status": "active",
            },
        ]
        self.accounts: dict[int, dict[str, Any]] = {
            1: {
                "id": 1,
                "name": "14 plus user@example.com",
                "notes": "原有业务备注",
                "platform": "openai",
                "type": "oauth",
                "status": "active",
                "schedulable": True,
                "priority": 50,
                "concurrency": 2,
                "current_concurrency": 0,
                "rate_multiplier": 1.0,
                "proxy_id": 10,
                "group_ids": [2, 3],
                "groups": [
                    {"id": 2, "name": "chatgpt测试"},
                    {"id": 3, "name": "plus主力"},
                ],
                "extra": {
                    "email": "user@example.com",
                    "chatgpt_plan_type": "plus",
                    "chatgpt_subscription_active_until": "2027-01-02T00:00:00Z",
                },
                "credentials": {"access_token": "tok_test_1"},
                "last_used_at": "2026-12-02T11:00:00Z",
                "error_message": "",
            },
            2: {
                "id": 2,
                "name": "claude-key-01",
                "notes": "",
                "platform": "anthropic",
                "type": "apikey",
                "status": "active",
                "schedulable": True,
                "priority": 40,
                "concurrency": 3,
                "current_concurrency": 1,
                "rate_multiplier": 1.0,
                "proxy_id": None,
                "group_ids": [],
                "groups": [],
                "extra": {},
                "credentials": {"api_key": "sk-ant-test"},
                "last_used_at": None,
                "error_message": "",
            },
        }
        self.valid_jwts: dict[str, dict[str, Any]] = {
            "valid-admin-jwt": {
                "id": 1,
                "email": "admin@example.com",
                "username": "admin",
                "role": "admin",
                "status": "active",
            }
        }
        self.schedulable_calls: list[tuple[int, bool]] = []
        self.update_calls: list[tuple[int, dict[str, Any]]] = []
        self.created_groups: list[dict[str, Any]] = []
        self.upstream_502_by_account: dict[int, dict[str, Any]] = {}
        self.proxy_test_results: dict[int, tuple[bool, str]] = {}
        self.proxy_test_calls: list[int] = []
        self._next_group_id = 100

    async def health(self) -> dict[str, Any]:
        return {"connected": True, "version": "0.2.26"}

    async def verify_admin_jwt(self, token: str) -> Optional[dict[str, Any]]:
        user = self.valid_jwts.get(token)
        if user and user.get("role") == "admin" and user.get("status") == "active":
            return dict(user)
        return None

    async def validate_admin_api_key(self, api_key: str) -> bool:
        return api_key in {self.admin_api_key, "new-valid-admin-key"} and bool(api_key)

    async def login(self, email: str, password: str) -> dict[str, Any]:
        if email == "admin@example.com" and password == "secret123":
            return {
                "token": "valid-admin-jwt",
                "auth_type": "jwt",
                "user": dict(self.valid_jwts["valid-admin-jwt"]),
            }
        raise Sub2APIError("Invalid credentials", status_code=401)

    async def list_accounts(self, page_size: int = 200) -> list[dict[str, Any]]:
        return [copy.deepcopy(a) for a in self.accounts.values()]

    async def list_all_proxies(self, page_size: int = 200) -> list[dict[str, Any]]:
        out: list[dict[str, Any]] = []
        for raw in self.proxies:
            sanitized = self._sanitize_proxy(raw)
            if sanitized is not None:
                out.append(sanitized)
        return out

    async def test_proxy(
        self,
        proxy_id: int,
        timeout: float = 12.0,
        *,
        use_cache: bool = True,
        cache_ttl: Optional[float] = None,
    ) -> tuple[bool, str]:
        pid = int(proxy_id)
        self.proxy_test_calls.append(pid)
        if pid in self.proxy_test_results:
            return self.proxy_test_results[pid]
        for raw in self.proxies:
            if raw.get("id") is not None and int(raw["id"]) == pid:
                if str(raw.get("status") or "active").strip().lower() == "active":
                    return True, "ok"
                return False, "proxy inactive"
        return False, "proxy not found"

    async def get_account(self, account_id: int) -> dict[str, Any]:
        if int(account_id) not in self.accounts:
            raise Sub2APIError(f"Account {account_id} not found", status_code=404)
        return copy.deepcopy(self.accounts[int(account_id)])

    async def get_account_models(self, account_id: int, *, force_refresh: bool = False) -> list[str]:
        return ["gpt-6.2-sol", "gpt-5.4"]

    async def export_account_data(self, account_id: int) -> dict[str, Any]:
        acc = await self.get_account(account_id)
        return {"account": acc, "proxy": None, "raw": {"accounts": [acc], "proxies": []}}

    async def refresh_account_token(self, account_id: int) -> Any:
        return {"ok": True}

    async def native_connect_test(
        self,
        account_id: int,
        model_id: str = "",
        prompt: Optional[str] = None,
        timeout: float = 90.0,
    ) -> dict[str, Any]:
        return {
            "ok": True,
            "status": "ok",
            "output": "Connected successfully",
            "latency_ms": 180,
            "http_status": 200,
            "error": "",
        }

    async def set_schedulable(self, account_id: int, schedulable: bool) -> Any:
        aid = int(account_id)
        if aid not in self.accounts:
            raise Sub2APIError(f"Account {aid} not found", status_code=404)
        self.accounts[aid]["schedulable"] = bool(schedulable)
        self.schedulable_calls.append((aid, bool(schedulable)))
        return {"ok": True}

    async def update_account(
        self,
        account_id: int,
        *,
        notes: Any = _UNSET,
        group_ids: Any = _UNSET,
        proxy_id: Any = _UNSET,
    ) -> dict[str, Any]:
        aid = int(account_id)
        current = await self.get_account(aid)
        payload = {
            "name": current["name"],
            "notes": current.get("notes", ""),
            "type": current["type"],
            "status": current["status"],
            "concurrency": current["concurrency"],
            "priority": current["priority"],
            "rate_multiplier": current["rate_multiplier"],
            "extra": copy.deepcopy(current.get("extra", {})),
            "credentials": copy.deepcopy(current.get("credentials", {})),
            "proxy_id": current.get("proxy_id"),
            "group_ids": list(current.get("group_ids", [])),
        }
        if notes is not _UNSET:
            payload["notes"] = "" if notes is None else str(notes)
        if group_ids is not _UNSET:
            payload["group_ids"] = [int(g) for g in (group_ids or [])]
        if proxy_id is not _UNSET:
            payload["proxy_id"] = None if proxy_id is None else int(proxy_id)

        # Enforce contract: PUT never sends schedulable
        assert "schedulable" not in payload

        self.update_calls.append((aid, copy.deepcopy(payload)))
        self.accounts[aid].update(payload)
        group_lookup = {int(g["id"]): g["name"] for g in self.groups}
        self.accounts[aid]["groups"] = [
            {"id": gid, "name": group_lookup.get(gid, f"#{gid}")} for gid in payload["group_ids"]
        ]
        return copy.deepcopy(self.accounts[aid])

    async def batch_usage(self, account_ids: list[int], force: bool = False) -> dict[int, dict[str, Any]]:
        return {
            1: {
                "five_hour": {"used_percentage": 12.0, "reset_at": "2026-12-02T15:00:00Z"},
                "seven_day": {"used_percentage": 5.0, "reset_at": "2026-12-09T00:00:00Z"},
                "updated_at": "2026-12-02T11:29:00Z",
            }
        }

    async def batch_today_stats(self, account_ids: list[int]) -> dict[int, dict[str, Any]]:
        return {
            1: {"requests": 14, "tokens": 120000, "cost": 1.25},
        }

    async def get_upstream_502_by_account(
        self,
        time_range: str = "30d",
        force: bool = False,
    ) -> dict[int, dict[str, Any]]:
        return copy.deepcopy(self.upstream_502_by_account)

    async def list_all_groups(self) -> list[dict[str, Any]]:
        return copy.deepcopy(self.groups)

    async def create_group(
        self,
        name: str,
        platform: str,
        description: str = "由降智检测插件自动创建的降智隔离分组",
    ) -> dict[str, Any]:
        gid = self._next_group_id
        self._next_group_id += 1
        grp = {
            "id": gid,
            "name": name,
            "platform": platform,
            "description": description,
            "status": "active",
            "rate_multiplier": 1,
        }
        self.groups.append(grp)
        self.created_groups.append(copy.deepcopy(grp))
        return copy.deepcopy(grp)
