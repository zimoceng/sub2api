from __future__ import annotations

import hmac
from typing import Any

from fastapi import APIRouter, Depends, HTTPException, status

from ..auth import get_app_state, require_admin
from ..models import AdminPrincipal, LoginRequest
from ..state import AppState
from ..sub2api_client import Sub2APIError

router = APIRouter(prefix="/api", tags=["auth"])


@router.get("/health")
async def get_health(state: AppState = Depends(get_app_state)) -> dict[str, Any]:
    health_info = await state.sub2api.health()
    admin_key = await state.db.get_admin_api_key()
    return {
        "status": "ok",
        "version": state.config.version,
        "sub2api_connected": bool(health_info.get("connected")),
        "sub2api_version": str(health_info.get("version") or ""),
        "admin_key_configured": bool(admin_key),
    }


@router.post("/auth/login")
async def auth_login(
    body: LoginRequest,
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    # Mode 1: Admin API Key login
    if body.api_key and body.api_key.strip():
        candidate = body.api_key.strip()
        configured = await state.db.get_admin_api_key()
        if configured and hmac.compare_digest(candidate, configured):
            return {
                "token": candidate,
                "auth_type": "api_key",
                "user": {"username": "admin", "role": "admin"},
            }
        if await state.sub2api.validate_admin_api_key(candidate):
            # Also cache this valid admin key if none configured yet
            if not configured:
                await state.db.set_admin_api_key(candidate)
                state.sub2api.set_admin_api_key(candidate)
            return {
                "token": candidate,
                "auth_type": "api_key",
                "user": {"username": "admin", "role": "admin"},
            }
        raise HTTPException(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail="Invalid Admin API Key",
        )

    # Mode 2: Sub2API email + password login
    if body.email and body.password:
        try:
            return await state.sub2api.login(body.email.strip(), body.password)
        except Sub2APIError as exc:
            code = exc.status_code if exc.status_code in (400, 401, 403) else status.HTTP_401_UNAUTHORIZED
            raise HTTPException(status_code=code, detail=str(exc)) from exc

    raise HTTPException(
        status_code=status.HTTP_400_BAD_REQUEST,
        detail="Provide either email+password or api_key",
    )


@router.get("/auth/me")
async def auth_me(principal: AdminPrincipal = Depends(require_admin)) -> dict[str, Any]:
    return {
        "authenticated": True,
        "auth_type": principal.auth_type,
        "user": principal.user,
    }
