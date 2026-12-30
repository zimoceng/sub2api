from __future__ import annotations

import os
from dataclasses import dataclass, field
from pathlib import Path

from . import __version__


@dataclass(frozen=True)
class AppConfig:
    sub2api_base_url: str
    sub2api_admin_api_key: str
    data_dir: Path
    public_base_path: str
    log_level: str
    version: str = __version__
    codex_tls_bridge_url: str = ""
    codex_tls_bridge_auth: str = field(default="", repr=False)

    def __post_init__(self) -> None:
        object.__setattr__(
            self,
            "codex_tls_bridge_url",
            (self.codex_tls_bridge_url or "").strip().rstrip("/"),
        )
        object.__setattr__(
            self,
            "codex_tls_bridge_auth",
            (self.codex_tls_bridge_auth or "").strip(),
        )

    @property
    def db_path(self) -> Path:
        return self.data_dir / "checker.db"


def load_config() -> AppConfig:
    base_url = os.getenv("SUB2API_BASE_URL", "http://sub2api:8080").strip().rstrip("/")
    admin_key = os.getenv("SUB2API_ADMIN_API_KEY", "").strip()
    data_dir = Path(os.getenv("CHECKER_DATA_DIR", "./data")).expanduser()
    public_base_path = os.getenv("CHECKER_PUBLIC_BASE_PATH", "").strip().rstrip("/")
    log_level = os.getenv("CHECKER_LOG_LEVEL", "INFO").strip().upper() or "INFO"
    codex_tls_bridge_url = os.getenv("CODEX_TLS_BRIDGE_URL", "").strip().rstrip("/")
    codex_tls_bridge_auth = os.getenv("CODEX_TLS_BRIDGE_AUTH", "").strip()

    return AppConfig(
        sub2api_base_url=base_url or "http://sub2api:8080",
        sub2api_admin_api_key=admin_key,
        data_dir=data_dir,
        public_base_path=public_base_path,
        log_level=log_level,
        codex_tls_bridge_url=codex_tls_bridge_url,
        codex_tls_bridge_auth=codex_tls_bridge_auth,
    )
