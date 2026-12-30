from __future__ import annotations

import copy
import logging
from typing import Any

from fastapi import APIRouter, Depends, HTTPException, status

from ..auth import get_app_state, require_admin
from ..models import AdminKeyRequest, AdminPrincipal, SettingsUpdateRequest
from ..state import AppState
from ..sub2api_client import Sub2APIError

logger = logging.getLogger(__name__)

router = APIRouter(prefix="/api", tags=["settings"])


def _mask_secret_token(token: Any) -> str:
    raw = str(token or "").strip()
    if not raw:
        return ""
    if len(raw) <= 8:
        return "********"
    return f"{raw[:4]}****{raw[-4:]}"


def _is_masked_secret_token(token: str) -> bool:
    """Return True for any masked token placeholder (e.g. 'chk_****abcd' or '********')."""
    return "****" in token


def _sanitize_settings_response(settings: dict[str, Any]) -> dict[str, Any]:
    """Mask sensitive tokens (such as passive_degraded.ingest_token) in API responses.

    Returns `has_ingest_token: bool`, `ingest_token_masked: str`, and `ingest_token: ""`
    so the UI never displays or copies a masked placeholder as a plaintext secret.
    """
    sanitized = copy.deepcopy(settings)
    pd = sanitized.get("passive_degraded")
    if isinstance(pd, dict):
        raw_token = str(pd.get("ingest_token") or "").strip()
        pd["has_ingest_token"] = bool(raw_token)
        pd["ingest_token_masked"] = _mask_secret_token(raw_token)
        pd["ingest_token"] = ""
        pd.pop("clear_ingest_token", None)
    return sanitized


@router.get("/settings")
async def get_settings(
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    settings = await state.db.get_all_settings()
    naming = settings.get("naming") or {}
    degraded_group_name = str(naming.get("degraded_group_name") or "降智隔离").strip()
    degraded_ids = {
        int(v)
        for v in (naming.get("degraded_group_id_by_platform") or {}).values()
        if str(v).isdigit()
    }
    minor_group_name = str(naming.get("minor_degraded_group_name") or "微降智").strip()
    minor_ids = {
        int(v)
        for v in (naming.get("minor_degraded_group_id_by_platform") or {}).values()
        if str(v).isdigit()
    }
    special_ids = degraded_ids | minor_ids
    special_names = {n for n in (degraded_group_name, minor_group_name) if n}

    try:
        live_groups = await state.sub2api.list_all_groups()
    except Exception as exc:
        logger.debug("GET /api/settings skipped live group merge: %s", exc)
        return _sanitize_settings_response(settings)

    merged_policies: list[dict[str, Any]] = []
    by_gid: dict[int, dict[str, Any]] = {}
    for raw_p in settings.get("channel_policies") or []:
        if not isinstance(raw_p, dict):
            continue
        p = copy.deepcopy(raw_p)
        try:
            gid = int(p.get("group_id"))
        except (TypeError, ValueError):
            merged_policies.append(p)
            continue
        by_gid[gid] = p
        merged_policies.append(p)

    new_entries: list[dict[str, Any]] = []
    for grp in live_groups:
        if not isinstance(grp, dict) or grp.get("id") is None:
            continue
        gid = int(grp["id"])
        g_name = str(grp.get("name") or f"#{gid}").strip()
        g_plat = str(grp.get("platform") or "").strip().lower()
        if gid in special_ids or (g_name in special_names):
            continue
        if gid in by_gid:
            by_gid[gid]["group_name"] = g_name
            if g_plat:
                by_gid[gid]["platform"] = g_plat
        else:
            new_entries.append(
                {
                    "group_id": gid,
                    "group_name": g_name,
                    "platform": g_plat,
                    "strategy_id": "default",
                    "enabled": True,
                }
            )

    new_entries.sort(key=lambda item: item["group_id"])
    merged_policies.extend(new_entries)
    settings["channel_policies"] = merged_policies
    return _sanitize_settings_response(settings)


@router.put("/settings")
async def put_settings(
    body: SettingsUpdateRequest,
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    payload = body.model_dump(exclude_none=True)
    pd_incoming = payload.get("passive_degraded")
    if isinstance(pd_incoming, dict):
        clear_requested = bool(pd_incoming.pop("clear_ingest_token", False))
        if clear_requested:
            pd_incoming["ingest_token"] = ""
        elif "ingest_token" in pd_incoming:
            incoming_token = str(pd_incoming.get("ingest_token") or "").strip()
            if not incoming_token or _is_masked_secret_token(incoming_token):
                # Omitted/blank ingest_token (without clear_ingest_token=True) or any masked
                # placeholder ("****", including stale masks from another browser tab) MUST
                # preserve the stored plaintext token unchanged!
                pd_incoming.pop("ingest_token", None)
            else:
                pd_incoming["ingest_token"] = incoming_token

    updated = await state.db.update_settings(payload)
    await state.scheduler.reschedule_all()
    await state.db.add_log(
        "INFO",
        "settings",
        f"更新插件配置项: {', '.join(sorted(payload.keys())) or 'none'}",
        details={"keys": list(payload.keys())},
    )
    return _sanitize_settings_response(updated)


@router.post("/settings/admin-key")
async def save_admin_key(
    body: AdminKeyRequest,
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    candidate = body.admin_api_key.strip()
    if not candidate:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail="admin_api_key cannot be empty",
        )
    valid = await state.sub2api.validate_admin_api_key(candidate)
    if not valid:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail="Sub2API rejected the provided Admin API Key",
        )
    await state.db.set_admin_api_key(candidate)
    state.sub2api.set_admin_api_key(candidate)
    await state.db.add_log("INFO", "settings", "已更新并校验 Sub2API Admin API Key")
    return {"ok": True, "sub2api_admin_key_set": True}


@router.post("/settings/test-webhook")
async def test_webhook(
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    settings = await state.db.get_all_settings()
    auto_sched = settings.get("auto_schedule") or {}
    results = await state.notifier.send(
        auto_sched,
        event_type="test",
        title="Sub2API 降智检测插件 - 测试通知",
        message="这是一条来自 Sub2API 账号降智检测与自动隔离插件的测试消息，通知通道工作正常。",
        details={"source": "test-webhook"},
        force=True,
    )
    if not results:
        return {
            "ok": False,
            "message": "尚未配置 Webhook URL 或 Telegram Bot Token/Chat ID",
            "results": [],
        }
    all_ok = all(r.get("ok") for r in results)
    await state.db.add_log(
        "INFO" if all_ok else "WARNING",
        "notifier",
        f"测试通知发送{'成功' if all_ok else '部分失败'}",
        details={"results": results},
    )
    return {"ok": all_ok, "results": results}


@router.get("/proxies")
async def list_proxies(
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    try:
        raw_proxies = await state.sub2api.list_all_proxies()
    except Sub2APIError as exc:
        raise HTTPException(
            status_code=exc.status_code or status.HTTP_502_BAD_GATEWAY,
            detail=str(exc),
        ) from exc

    live_counts: dict[int, int] = {}
    accounts_fetched = False
    try:
        accounts = await state.sub2api.list_all_accounts()
        accounts_fetched = True
        for acc in accounts:
            if not isinstance(acc, dict):
                continue
            if str(acc.get("status") or "active").strip().lower() == "deleted":
                continue
            raw_pid = acc.get("proxy_id")
            if raw_pid is None or raw_pid == "" or isinstance(raw_pid, bool):
                continue
            try:
                pid = int(raw_pid)
            except (TypeError, ValueError):
                continue
            if pid > 0:
                live_counts[pid] = live_counts.get(pid, 0) + 1
    except Exception as exc:
        logger.debug("GET /api/proxies failed to compute live account counts: %s", exc)

    items: list[dict[str, Any]] = []
    for p in raw_proxies:
        if not isinstance(p, dict) or p.get("id") is None:
            continue
        try:
            pid = int(p["id"])
        except (TypeError, ValueError):
            continue
        fallback_cnt = 0
        if p.get("account_count") is not None and p.get("account_count") != "":
            try:
                fallback_cnt = int(p["account_count"])
            except (TypeError, ValueError):
                fallback_cnt = 0
        items.append(
            {
                "id": pid,
                "name": str(p.get("name") or f"#{pid}"),
                "protocol": str(p.get("protocol") or ""),
                "host": str(p.get("host") or ""),
                "port": p.get("port"),
                "status": str(p.get("status") or "active"),
                "account_count": live_counts.get(pid, 0) if accounts_fetched else fallback_cnt,
            }
        )

    items.sort(key=lambda item: item["id"])
    return {"items": items, "total": len(items)}
