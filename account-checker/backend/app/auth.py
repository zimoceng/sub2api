from __future__ import annotations

import hmac
from typing import Optional

from fastapi import Depends, Header, HTTPException, Request, status

from .models import AdminPrincipal
from .state import AppState


def get_app_state(request: Request) -> AppState:
    return request.app.state.container


async def require_admin(
    state: AppState = Depends(get_app_state),
    authorization: Optional[str] = Header(default=None),
    x_api_key: Optional[str] = Header(default=None, alias="X-API-Key"),
) -> AdminPrincipal:
    configured_key = await state.db.get_admin_api_key()

    # 1. Check Authorization: Bearer <token>
    if authorization:
        parts = authorization.strip().split(None, 1)
        if len(parts) == 2 and parts[0].lower() == "bearer":
            token = parts[1].strip()
            if token:
                if configured_key and hmac.compare_digest(token, configured_key):
                    return AdminPrincipal(
                        auth_type="api_key",
                        user={"username": "admin", "role": "admin"},
                    )
                user = await state.sub2api.verify_admin_jwt(token)
                if user is not None:
                    return AdminPrincipal(auth_type="jwt", user=user)

    # 2. Check X-API-Key header
    if x_api_key:
        candidate = x_api_key.strip()
        if candidate:
            if configured_key and hmac.compare_digest(candidate, configured_key):
                return AdminPrincipal(
                    auth_type="api_key",
                    user={"username": "admin", "role": "admin"},
                )
            if await state.sub2api.validate_admin_api_key(candidate):
                return AdminPrincipal(
                    auth_type="api_key",
                    user={"username": "admin", "role": "admin"},
                )

    raise HTTPException(
        status_code=status.HTTP_401_UNAUTHORIZED,
        detail="Unauthorized: valid Sub2API admin JWT or Admin API Key required",
    )
