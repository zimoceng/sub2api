from __future__ import annotations

import logging
from contextlib import asynccontextmanager
from pathlib import Path
from typing import AsyncIterator, Optional

from fastapi import FastAPI, HTTPException
from fastapi.middleware.cors import CORSMiddleware
from fastapi.responses import FileResponse
from fastapi.staticfiles import StaticFiles

from .config import AppConfig, load_config
from .database import Database
from .notifier import Notifier
from .prober import AccountProber
from .quota_guard import QuotaGuardService
from .routers import auth as auth_router
from .routers import dashboard as dashboard_router
from .routers import ops as ops_router
from .routers import settings as settings_router
from .scheduler import ProbeScheduler
from .state import AppState
from .state_machine import AccountStateMachine
from .sub2api_client import Sub2APIClient
from .utils import mask_proxy_url


def _resolve_static_dir() -> Optional[Path]:
    candidates = [
        Path("/app/static"),
        Path(__file__).resolve().parent.parent / "static",
    ]
    for path in candidates:
        if path.is_dir() and (path / "index.html").is_file():
            return path
    return None


def create_app(
    config: Optional[AppConfig] = None,
    *,
    start_scheduler: bool = True,
    sub2api_client: Optional[Sub2APIClient] = None,
) -> FastAPI:
    cfg = config or load_config()
    logging.basicConfig(
        level=getattr(logging, cfg.log_level, logging.INFO),
        format="%(asctime)s %(levelname)s [%(name)s] %(message)s",
    )

    @asynccontextmanager
    async def lifespan(application: FastAPI) -> AsyncIterator[None]:
        db = Database(cfg.db_path, env_admin_api_key=cfg.sub2api_admin_api_key)
        await db.init()

        effective_key = await db.get_admin_api_key()
        client = sub2api_client or Sub2APIClient(cfg.sub2api_base_url, admin_api_key=effective_key)
        if sub2api_client is not None and effective_key and not client.admin_api_key:
            client.set_admin_api_key(effective_key)

        notifier = Notifier()
        prober = AccountProber(client, config=cfg)
        if cfg.codex_tls_bridge_url:
            logging.getLogger(__name__).info(
                "Codex TLS bridge enabled for OpenAI OAuth probes: %s (auth=%s)",
                mask_proxy_url(cfg.codex_tls_bridge_url),
                "configured" if cfg.codex_tls_bridge_auth else "none",
            )
        state_machine = AccountStateMachine(db, client, notifier)
        scheduler = ProbeScheduler(db, client, prober, state_machine)
        quota_guard = QuotaGuardService(db, client)

        application.state.container = AppState(
            config=cfg,
            db=db,
            sub2api=client,
            prober=prober,
            notifier=notifier,
            state_machine=state_machine,
            scheduler=scheduler,
            quota_guard=quota_guard,
        )

        if start_scheduler:
            await scheduler.start()
            await quota_guard.start()

        try:
            yield
        finally:
            await quota_guard.stop()
            await scheduler.stop()
            if sub2api_client is None:
                await client.close()
            await db.close()

    application = FastAPI(
        title="Sub2API Account Checker Plugin",
        version=cfg.version,
        lifespan=lifespan,
    )

    application.add_middleware(
        CORSMiddleware,
        allow_origins=["*"],
        allow_credentials=False,
        allow_methods=["*"],
        allow_headers=["*"],
    )

    application.include_router(auth_router.router)
    application.include_router(dashboard_router.router)
    application.include_router(settings_router.router)
    application.include_router(ops_router.router)

    static_dir = _resolve_static_dir()
    if static_dir is not None:
        assets_dir = static_dir / "assets"
        if assets_dir.is_dir():
            application.mount("/assets", StaticFiles(directory=str(assets_dir)), name="assets")

        static_root = static_dir.resolve()
        index_html = static_root / "index.html"

        @application.get("/", include_in_schema=False)
        async def serve_spa_root() -> FileResponse:
            return FileResponse(str(index_html))

        @application.get("/{full_path:path}", include_in_schema=False)
        async def serve_spa_fallback(full_path: str) -> FileResponse:
            clean = full_path.lstrip("/")
            if clean == "api" or clean.startswith("api/"):
                raise HTTPException(status_code=404, detail="API endpoint not found")
            candidate = (static_root / clean).resolve()
            try:
                if candidate.is_relative_to(static_root) and candidate.is_file():
                    return FileResponse(str(candidate))
            except ValueError:
                pass
            return FileResponse(str(index_html))

    return application


app = create_app()
