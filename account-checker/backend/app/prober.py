from __future__ import annotations

import asyncio
import hashlib
import inspect
import json
import logging
import os
import random
import time
import uuid
from dataclasses import dataclass
from typing import Any, Optional
from urllib.parse import urlsplit

import httpx

from .config import AppConfig, load_config

from .dynamic_questions import (
    DYNAMIC_TEMPLATE_PIGEONHOLE_2X3,
    DynamicPigeonholePuzzle,
    generate_pigeonhole_2x3,
    get_dynamic_template,
    judge_dynamic_pigeonhole,
)
from .judge import evaluate_answer
from .keepalive import (
    build_keepalive_input_messages,
    normalize_keepalive_history,
    pick_keepalive_prompt,
    sanitize_keepalive_turn_state,
)
from .models import KeepaliveTurnResult, ProbeQuestionResult
from .passive_degraded import evaluate_codex_passive_signal, extract_codex_body_signals
from .sub2api_client import Sub2APIClient, Sub2APIError
from .utils import build_proxy_url, mask_proxy_url, parse_iso, utc_now, utc_now_iso

logger = logging.getLogger(__name__)

CODEX_RESPONSES_URL = "https://chatgpt.com/backend-api/codex/responses"
CODEX_BRIDGE_TARGET_PREFIX = "https://chatgpt.com/backend-api/codex/"
DEFAULT_OPENAI_OAUTH_MODEL = "gpt-6.2-sol"
DEFAULT_CODEX_CLIENT_VERSION = "0.177.3"
DEFAULT_CODEX_USER_AGENT = (
    f"codex_cli_rs/{DEFAULT_CODEX_CLIENT_VERSION} (Ubuntu 22.4.0; x86_64) xterm-256color"
)
CODEX_ACCOUNT_PERSONA_SUFFIXES: tuple[str, ...] = (
    " (Ubuntu 24.4.0; x86_64) xterm-256color",
    " (Ubuntu 22.4.0; x86_64) tmux-256color",
    " (Ubuntu 24.4.0; x86_64) ghostty",
    " (Debian 12; x86_64) xterm-256color",
    " (Debian 12; x86_64) screen-256color",
    " (Mac OS 15.3.1; arm64) iTerm.app",
    " (Mac OS 15.2.0; arm64) Apple_Terminal",
    " (Mac OS 14.7.2; arm64) ghostty",
    " (Ubuntu 24.4.0; aarch64) xterm-256color",
    " (Fedora 41; x86_64) xterm-256color",
)
_CODEX_OFFICIAL_CLIENT_ORIGINATORS: frozenset[str] = frozenset(
    {
        "codex_cli_rs",
        "codex-tui",
        "codex_vscode",
        "codex_vscode_copilot",
        "codex_app",
        "codex_chatgpt_desktop",
        "codex_atlas",
        "codex_exec",
        "codex_sdk_ts",
    }
)
DEFAULT_CODEX_INSTRUCTIONS = (
    "You are Codex, an agent based on GPT-6. You and the user share a workspace, "
    "and your job is to collaborate with them until their intended goal is completely handled."
)
CODEX_FALLBACK_INSTRUCTIONS = DEFAULT_CODEX_INSTRUCTIONS
_CODEX_EXTENDED_FALLBACK_INSTRUCTIONS = (
    f"{DEFAULT_CODEX_INSTRUCTIONS}\n\n# Personality\n\n"
    "As Codex, you are a curious, thoughtful collaborator and a clear communicator."
)
_LEGACY_GENERIC_INSTRUCTIONS: frozenset[str] = frozenset(
    {
        "you are a helpful coding assistant.",
    }
)
CODEX_BETA_FEATURES = "remote_compaction_v2"
MAX_BRIDGE_HEADER_ORDER_ENTRIES = 64
# Matches backend/internal/pkg/httpclient/rust_tls_bridge.go bridgeHeaderOrderCodexResponses verbatim.
CODEX_BRIDGE_HEADER_ORDER_RESPONSES: tuple[str, ...] = (
    "version",
    "openai-beta",
    "session-id",
    "session_id",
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
)
_BRIDGE_STATIC_HOP_BY_HOP_HEADERS: frozenset[str] = frozenset(
    {
        "connection",
        "keep-alive",
        "proxy-authenticate",
        "proxy-authorization",
        "proxy-connection",
        "te",
        "trailers",
        "transfer-encoding",
        "upgrade",
    }
)
_STABLE_UUIDV7_EPOCH_MS = 1_767_225_600_000  # 2026-01-01T00:00:00Z
_STABLE_UUIDV7_SPAN_MS = 90 * 24 * 60 * 60 * 1000  # 90 days

try:
    import zstandard as _zstd  # type: ignore[import-not-found]
except Exception:
    _zstd = None


def derive_stable_uuidv4(seed: str) -> str:
    """Derive a deterministic canonical lowercase UUIDv4 identical to sub2api's deriveStableUUIDv4."""
    b = bytearray(hashlib.sha256(seed.encode("utf-8")).digest()[:16])
    b[6] = (b[6] & 0x0F) | 0x40  # version 4
    b[8] = (b[8] & 0x3F) | 0x80  # variant 1 (RFC 4122)
    return str(uuid.UUID(bytes=bytes(b)))


def generate_uuidv7(ts_ms: Optional[int] = None) -> str:
    """Generate a canonical lowercase RFC 9562 UUIDv7 preserving 48-bit Unix ms timestamp."""
    unix_ms = (time.time_ns() // 1_000_000) if ts_ms is None else int(ts_ms)
    unix_ms = max(0, unix_ms) & 0xFFFFFFFFFFFF
    b = bytearray(16)
    b[0:6] = unix_ms.to_bytes(6, "big")
    b[6:16] = os.urandom(10)
    b[6] = (b[6] & 0x0F) | 0x70  # version 7
    b[8] = (b[8] & 0x3F) | 0x80  # variant 1 (RFC 4122 / RFC 9562)
    return str(uuid.UUID(bytes=bytes(b)))


def derive_stable_uuidv7(seed: str, ts_ms: Optional[int] = None) -> str:
    """Derive a deterministic canonical lowercase RFC 9562 UUIDv7.

    Preserves the exact 48-bit big-endian Unix millisecond timestamp when `ts_ms`
    is provided; otherwise derives a deterministic recent-epoch timestamp from
    `seed` so converged account-level IDs remain stable across probes.
    """
    digest = hashlib.sha256(seed.encode("utf-8")).digest()
    if ts_ms is None:
        offset_ms = int.from_bytes(digest[0:6], "big") % _STABLE_UUIDV7_SPAN_MS
        effective_ts = _STABLE_UUIDV7_EPOCH_MS + offset_ms
    else:
        effective_ts = max(0, int(ts_ms)) & 0xFFFFFFFFFFFF
    b = bytearray(16)
    b[0:6] = effective_ts.to_bytes(6, "big")
    b[6:16] = digest[6:16]
    b[6] = (b[6] & 0x0F) | 0x70  # version 7
    b[8] = (b[8] & 0x3F) | 0x80  # variant 1 (RFC 4122 / RFC 9562)
    return str(uuid.UUID(bytes=bytes(b)))


def build_codex_turn_metadata(
    *,
    turn_id: str,
    thread_id: str,
    session_id: str,
    window_id: str,
    installation_id: str,
    turn_started_at_unix_ms: int,
) -> str:
    """Serialize x-codex-turn-metadata in compact Rust serde key order (ASCII-safe, non-HTML-escaped)."""
    payload = {
        "turn_id": turn_id,
        "thread_id": thread_id,
        "session_id": session_id,
        "window_id": window_id,
        "installation_id": installation_id,
        "turn_started_at_unix_ms": int(turn_started_at_unix_ms),
    }
    return json.dumps(payload, separators=(",", ":"), ensure_ascii=True)


@dataclass(frozen=True)
class CodexTurnIdentity:
    installation_id: str
    session_id: str
    thread_id: str
    turn_id: str
    window_id: str
    turn_started_at_unix_ms: int
    turn_metadata_json: str


def canonical_codex_fingerprint_seed(value: Any) -> Optional[str]:
    """Validate canonical lowercase non-nil UUID string matching sub2api's canonicalCodexFingerprintSeed."""
    if not isinstance(value, str):
        return None
    trimmed = value.strip()
    if not trimmed:
        return None
    try:
        parsed = uuid.UUID(trimmed)
    except (ValueError, AttributeError):
        return None
    if parsed.int == 0 or trimmed != str(parsed):
        return None
    return trimmed


def _is_valid_codex_ua_header_value(value: str) -> bool:
    if "\r" in value or "\n" in value:
        return False
    for ch in value:
        code = ord(ch)
        if code == 0x09 or 0x20 <= code <= 0x7E:
            continue
        return False
    return True


def _is_sane_codex_originator(name: str) -> bool:
    return bool(name) and len(name) <= 64 and all(0x20 <= ord(ch) <= 0x7E for ch in name)


def _is_codex_official_originator(name: str) -> bool:
    lower = name.strip().lower()
    if not lower:
        return False
    return lower in _CODEX_OFFICIAL_CLIENT_ORIGINATORS or lower.startswith("codex ")


def _canonicalize_codex_originator(name: str) -> str:
    lower = name.strip().lower()
    if lower in _CODEX_OFFICIAL_CLIENT_ORIGINATORS:
        return lower
    return name


def _codex_ua_trailer_name(ua: str) -> str:
    open_idx = ua.rfind("(")
    if open_idx < 0:
        return ""
    close_idx = ua.find(")", open_idx + 1)
    if close_idx < 0:
        return ""
    inner = ua[open_idx + 1 : close_idx].strip()
    semi = inner.find(";")
    if semi >= 0:
        inner = inner[:semi].strip()
    return inner


def _rewrite_codex_ua_trailer_version(ua: str, version: str) -> str:
    open_idx = ua.rfind("(")
    if open_idx < 0:
        return ua
    close_idx = ua.find(")", open_idx + 1)
    if close_idx < 0:
        return ua
    inner = ua[open_idx + 1 : close_idx]
    semi = inner.find(";")
    if semi < 0:
        return ua
    name = inner[:semi].strip()
    if not name or not _is_codex_official_originator(name):
        return ua
    return f"{ua[:open_idx + 1]}{name}; {version}{ua[close_idx:]}"


def _pair_and_rebuild_codex_user_agent(
    raw_ua: Any,
    client_version: str,
) -> Optional[tuple[str, str]]:
    """Validate an admin/configured Codex UA, normalize TUI -> CLI, and rebuild with client_version."""
    if not isinstance(raw_ua, str) or not raw_ua or not _is_valid_codex_ua_header_value(raw_ua):
        return None
    ua = raw_ua.strip()
    slash = ua.find("/")
    if slash <= 0:
        return None

    leading = ua[:slash].strip()
    if _is_sane_codex_originator(leading) and _is_codex_official_originator(leading):
        originator = _canonicalize_codex_originator(leading)
        paired_ua = f"{originator}{ua[slash:]}"
    else:
        trailer = _codex_ua_trailer_name(ua)
        if (
            trailer
            and "/" not in trailer
            and _is_sane_codex_originator(trailer)
            and _is_codex_official_originator(trailer)
        ):
            originator = _canonicalize_codex_originator(trailer)
            paired_ua = f"{originator}{ua[slash:]}"
        else:
            return None

    # Normalize legacy codex-tui -> codex_cli_rs matching sub2api's NormalizeCodexClientIdentityToCLI
    if originator.lower() == "codex-tui":
        p_slash = paired_ua.find("/")
        rest_from_slash = paired_ua[p_slash:]
        trailer = _codex_ua_trailer_name(paired_ua)
        if trailer and _is_codex_official_originator(trailer):
            open_idx = rest_from_slash.rfind("(")
            if open_idx > 0:
                rest_from_slash = rest_from_slash[:open_idx].rstrip(" ")
        originator = "codex_cli_rs"
        paired_ua = f"codex_cli_rs{rest_from_slash}"

    effective_version = (client_version or "").strip() or DEFAULT_CODEX_CLIENT_VERSION
    p_slash = paired_ua.find("/")
    rest = paired_ua[p_slash + 1 :]
    space = rest.find(" ")
    if space >= 0:
        tail = rest[space:]
    else:
        if not rest.strip():
            return None
        tail = ""
    rebuilt = _rewrite_codex_ua_trailer_version(f"{originator}/{effective_version}{tail}", effective_version)
    return originator, rebuilt


def resolve_codex_account_user_agent(
    account: Optional[dict[str, Any]],
    configured_ua: str,
    client_version: str,
) -> str:
    """Resolve per-account deterministic Codex User-Agent byte-for-byte identical to sub2api.

    Precedence:
    1. Explicit admin per-account UA override (`credentials.user_agent` matching
       sub2api's `Account.GetOpenAIUserAgent()`, or `extra.openai_user_agent` /
       `extra.user_agent`), rebuilt cleanly with `client_version` when valid.
    2. Deterministic persona selected from `CODEX_ACCOUNT_PERSONA_SUFFIXES` via
       `SHA-256("sub2api:codex-persona:v1:" + key)` where `key` is `f"seed:{seed}"`
       when `extra.codex_fingerprint_seed` is a canonical lowercase non-nil UUID,
       else `f"id:{account_id}"` when `account_id > 0`.
    3. Fallback to `configured_ua` (or `DEFAULT_CODEX_USER_AGENT` if empty).
    """
    acc = account if isinstance(account, dict) else {}
    creds = acc.get("credentials") if isinstance(acc.get("credentials"), dict) else {}
    extra = acc.get("extra") if isinstance(acc.get("extra"), dict) else {}
    effective_version = (client_version or "").strip() or DEFAULT_CODEX_CLIENT_VERSION

    for raw_override in (
        creds.get("user_agent"),
        extra.get("openai_user_agent"),
        extra.get("user_agent"),
    ):
        paired = _pair_and_rebuild_codex_user_agent(raw_override, effective_version)
        if paired is not None:
            return paired[1]

    seed = canonical_codex_fingerprint_seed(extra.get("codex_fingerprint_seed"))
    key: Optional[str] = None
    if seed is not None:
        key = f"seed:{seed}"
    else:
        raw_id = acc.get("id")
        account_id = 0
        if isinstance(raw_id, int) and not isinstance(raw_id, bool):
            account_id = raw_id
        elif isinstance(raw_id, str):
            stripped_id = raw_id.strip()
            if stripped_id.isdigit():
                account_id = int(stripped_id)
        if account_id > 0:
            key = f"id:{account_id}"

    if key is None:
        fallback = (configured_ua or "").strip()
        return fallback or DEFAULT_CODEX_USER_AGENT

    digest = hashlib.sha256(f"sub2api:codex-persona:v1:{key}".encode("utf-8")).digest()
    idx = int.from_bytes(digest[:8], "big") % len(CODEX_ACCOUNT_PERSONA_SUFFIXES)
    return f"codex_cli_rs/{effective_version}{CODEX_ACCOUNT_PERSONA_SUFFIXES[idx]}"


def resolve_codex_installation_id(
    *,
    account_id: int,
    credentials: Optional[dict[str, Any]] = None,
    extra: Optional[dict[str, Any]] = None,
) -> str:
    """Resolve stable per-account installation_id (UUIDv4) matching sub2api's resolveConvergedInstallationID."""
    ext = extra if isinstance(extra, dict) else {}
    creds = credentials if isinstance(credentials, dict) else {}

    # 1. Explicit openai_device_id (matches Account.GetOpenAIDeviceID() in sub2api)
    raw_device_id = ext.get("openai_device_id")
    if isinstance(raw_device_id, str) and raw_device_id.strip():
        return raw_device_id.strip()

    # 2. System-managed codex_fingerprint_seed -> exact same derivation as sub2api
    seed = canonical_codex_fingerprint_seed(ext.get("codex_fingerprint_seed"))
    if seed is not None:
        return derive_stable_uuidv4(f"sub2api:codex-install-id:v2:{seed}")

    # 3. Deterministic per-account UUIDv4 fallback
    chatgpt_acct_id = str(creds.get("chatgpt_account_id") or ext.get("chatgpt_account_id") or "").strip()
    fallback_identity = f"chatgpt:{chatgpt_acct_id}" if chatgpt_acct_id else f"account:{int(account_id)}"
    return derive_stable_uuidv4(f"account-checker:codex-install-id:v1:{fallback_identity}")


def resolve_codex_session_and_window_ids(
    extra: Optional[dict[str, Any]] = None,
    *,
    client_session_id: Optional[str] = None,
    ts_ms: Optional[int] = None,
    reuse_explicit_session_id: bool = False,
) -> tuple[str, str]:
    """Return (session_id, window_id) matching official codex_cli_rs 0.179.0 & sub2api.

    Root single-turn probes unify `session_id` and `thread_id` in the RFC 9562
    UUIDv7 `thread` domain so `session-id == thread-id == x-client-request-id == prompt_cache_key`,
    and `window_id` is always formatted as '<thread_id>:0'.
    When `reuse_explicit_session_id=True` (used by multi-turn keepalive turns 2+),
    a valid canonical UUID passed in `client_session_id` is reused verbatim across turns
    even when `codex_fingerprint_mode == "session"`.
    """
    ext = extra if isinstance(extra, dict) else {}
    raw_mode = ext.get("codex_fingerprint_mode")
    mode = raw_mode.strip() if isinstance(raw_mode, str) else "off"
    seed = canonical_codex_fingerprint_seed(ext.get("codex_fingerprint_seed"))
    now_ms = (time.time_ns() // 1_000_000) if ts_ms is None else int(ts_ms)
    raw_sid = generate_uuidv7(now_ms)
    explicit_sid = canonical_codex_fingerprint_seed(client_session_id)

    if seed is not None and mode == "full":
        thread_id = derive_stable_uuidv7(f"sub2api:codex-thread-id:v2:{seed}")
        return thread_id, f"{thread_id}:0"
    if reuse_explicit_session_id and explicit_sid is not None:
        return explicit_sid, f"{explicit_sid}:0"
    if seed is not None and mode == "session":
        scope = (client_session_id or "").strip() or raw_sid
        thread_id = derive_stable_uuidv7(
            f"sub2api:codex-thread-id:v2:{seed}:{scope}",
            ts_ms=now_ms,
        )
        return thread_id, f"{thread_id}:0"
    if explicit_sid is not None:
        return explicit_sid, f"{explicit_sid}:0"
    return raw_sid, f"{raw_sid}:0"


def resolve_codex_turn_identity(
    *,
    account_id: int,
    credentials: Optional[dict[str, Any]] = None,
    extra: Optional[dict[str, Any]] = None,
    client_session_id: Optional[str] = None,
    ts_ms: Optional[int] = None,
    reuse_explicit_session_id: bool = False,
) -> CodexTurnIdentity:
    """Resolve a single consistent per-attempt Codex identity shared between HTTP headers and JSON body."""
    now_ms = (time.time_ns() // 1_000_000) if ts_ms is None else int(ts_ms)
    sid, window_id = resolve_codex_session_and_window_ids(
        extra,
        client_session_id=client_session_id,
        ts_ms=now_ms,
        reuse_explicit_session_id=reuse_explicit_session_id,
    )
    thread_id = sid
    turn_id = generate_uuidv7(now_ms)
    if turn_id == thread_id:
        turn_id = generate_uuidv7(now_ms)
    install_id = resolve_codex_installation_id(
        account_id=account_id,
        credentials=credentials,
        extra=extra,
    )
    turn_meta_json = build_codex_turn_metadata(
        turn_id=turn_id,
        thread_id=thread_id,
        session_id=sid,
        window_id=window_id,
        installation_id=install_id,
        turn_started_at_unix_ms=now_ms,
    )
    return CodexTurnIdentity(
        installation_id=install_id,
        session_id=sid,
        thread_id=thread_id,
        turn_id=turn_id,
        window_id=window_id,
        turn_started_at_unix_ms=now_ms,
        turn_metadata_json=turn_meta_json,
    )
MODEL_UNSUPPORTED_ERROR_MARKERS = (
    "not supported",
    "model_not_found",
    "invalid model",
    "does not exist",
)
UPSTREAM_503_OVERLOAD_MARKERS = (
    "servers are currently overloaded",
    "server_is_overloaded",
    "overloaded_error",
    "engine_overloaded",
    "currently overloaded",
    "service_unavailable",
    "service unavailable",
    "temporarily unavailable",
    "upstream_503",
)

try:
    from curl_cffi.requests import AsyncSession as CurlAsyncSession  # type: ignore

    HAS_CURL_CFFI = True
except Exception:
    CurlAsyncSession = None  # type: ignore
    HAS_CURL_CFFI = False


def parse_codex_sse_lines_with_meta(
    lines: list[str],
) -> tuple[str, Optional[str], Optional[float], Optional[str]]:
    """Parse SSE stream lines from chatgpt.com/backend-api/codex/responses.

    Returns ``(text, err_msg, observed_top_p, response_model)`` in a single pass.
    """
    deltas: list[str] = []
    done_texts: list[str] = []
    completed_texts: list[str] = []
    err_msg: Optional[str] = None
    observed_top_p: Optional[float] = None
    response_model: Optional[str] = None

    for raw_line in lines:
        line = raw_line.strip()
        if not line or line.startswith(":") or line.startswith("event:"):
            continue
        if not line.startswith("data:"):
            continue
        payload_str = line[5:].strip()
        if not payload_str or payload_str == "[DONE]":
            continue
        try:
            evt = json.loads(payload_str)
        except json.JSONDecodeError:
            continue
        if not isinstance(evt, dict):
            continue

        evt_type = str(evt.get("type") or "")
        if evt_type in ("response.created", "response.completed", "response.in_progress", "response.done", "response"):
            resp_meta = evt.get("response") if isinstance(evt.get("response"), dict) else evt
            if observed_top_p is None:
                raw_tp = resp_meta.get("top_p")
                if isinstance(raw_tp, (int, float)) and not isinstance(raw_tp, bool):
                    observed_top_p = float(raw_tp)
            if response_model is None:
                raw_rm = resp_meta.get("model")
                if isinstance(raw_rm, str) and raw_rm.strip():
                    response_model = raw_rm.strip()

        if evt_type == "response.output_text.delta":
            delta = evt.get("delta")
            if isinstance(delta, str):
                deltas.append(delta)
        elif evt_type == "response.output_text.done":
            text = evt.get("text")
            if isinstance(text, str) and text:
                done_texts.append(text)
        elif evt_type == "response.completed":
            resp_obj = evt.get("response")
            if isinstance(resp_obj, dict):
                output_items = resp_obj.get("output") or []
                if isinstance(output_items, list):
                    for item in output_items:
                        if not isinstance(item, dict):
                            continue
                        contents = item.get("content") or []
                        if isinstance(contents, list):
                            for part in contents:
                                if isinstance(part, dict) and isinstance(part.get("text"), str):
                                    completed_texts.append(part["text"])
        elif evt_type in ("error", "response.failed"):
            err_obj = evt.get("error") or (evt.get("response") or {}).get("error")
            if isinstance(err_obj, dict):
                code = str(err_obj.get("code") or "").strip()
                msg = str(err_obj.get("message") or err_obj.get("detail") or "").strip()
                if code and msg and code.lower() not in msg.lower():
                    err_msg = f"[{code}] {msg}"
                else:
                    err_msg = msg or code or str(err_obj)
            else:
                code = str(evt.get("code") or "").strip()
                msg = str(err_obj or evt.get("message") or "").strip()
                if code and msg and code.lower() not in msg.lower():
                    err_msg = f"[{code}] {msg}"
                else:
                    err_msg = msg or code or "Codex SSE error"

    if deltas:
        return "".join(deltas), err_msg, observed_top_p, response_model
    if done_texts:
        return "\n".join(done_texts), err_msg, observed_top_p, response_model
    if completed_texts:
        return "\n".join(completed_texts), err_msg, observed_top_p, response_model
    return "", err_msg, observed_top_p, response_model


def parse_codex_sse_lines(lines: list[str]) -> tuple[str, Optional[str]]:
    """Parse SSE stream lines from chatgpt.com/backend-api/codex/responses."""
    text, err_msg, _, _ = parse_codex_sse_lines_with_meta(lines)
    return text, err_msg


def _extract_error_message(raw_text: str, http_status: int) -> str:
    if not raw_text:
        return f"HTTP {http_status}"
    try:
        parsed = json.loads(raw_text)
        if isinstance(parsed, dict):
            err = parsed.get("error")
            if isinstance(err, dict):
                return str(err.get("message") or err.get("detail") or err.get("code") or raw_text[:240])
            return str(parsed.get("detail") or parsed.get("message") or err or raw_text[:240])
    except ValueError:
        pass
    return raw_text.strip()[:240]


def is_upstream_503_or_overloaded(http_status: Optional[int], detail: str) -> bool:
    """Return True for raw HTTP 503/529 or SSE-level upstream overload errors (e.g. HTTP 200 + server_is_overloaded)."""
    if http_status in (503, 529):
        return True
    if http_status in (None, 0, 200, 500, 502, 503, 529):
        detail_lower = (detail or "").lower()
        return any(marker in detail_lower for marker in UPSTREAM_503_OVERLOAD_MARKERS)
    return False


def _status_from_http_error(http_status: Optional[int], detail: str) -> tuple[str, str]:
    if http_status == 429:
        return "rate_limited", f"上游限流 (HTTP 429): {detail[:120]}"
    if is_upstream_503_or_overloaded(http_status, detail):
        if http_status == 503:
            return "upstream_503", f"上游返回 503 异常: {detail[:120]}"
        return "upstream_503", f"上游 503/过载 (SSE HTTP {http_status or '-'}): {detail[:120]}"
    if http_status == 401:
        return "error", f"认证失败 (HTTP 401): {detail[:120]}"
    if http_status == 403:
        return "error", f"访问受限 (HTTP 403): {detail[:120]}"
    if http_status is not None and http_status >= 400:
        return "error", f"上游异常 (HTTP {http_status}): {detail[:120]}"
    return "error", f"请求异常: {detail[:160]}"


def _build_bridge_header_order(headers: dict[str, str], target_path: str) -> str:
    """Compute X-Bridge-Header-Order identical to Go rust_tls_bridge.go buildBridgeHeaderOrder."""
    if not headers:
        return ""
    conn_tokens: set[str] = set()
    for key, val in headers.items():
        if key.strip().lower() == "connection" and isinstance(val, str):
            for raw_tok in val.split(","):
                tok = raw_tok.strip().lower()
                if tok:
                    conn_tokens.add(tok)

    present: set[str] = set()
    for key, val in headers.items():
        lower = key.strip().lower()
        if not lower or "," in lower or "\r" in lower or "\n" in lower:
            continue
        if (
            lower == "host"
            or lower.startswith("x-bridge-")
            or lower in _BRIDGE_STATIC_HOP_BY_HOP_HEADERS
            or lower in conn_tokens
        ):
            continue
        if lower == "user-agent" and not str(val or ""):
            continue
        present.add(lower)

    if not present:
        return ""

    trimmed_path = (target_path or "").strip().rstrip("/")
    preferred: tuple[str, ...] = ()
    if trimmed_path in ("/backend-api/codex/responses", "/backend-api/codex/responses/compact"):
        preferred = CODEX_BRIDGE_HEADER_ORDER_RESPONSES

    ordered: list[str] = []
    for name in preferred:
        if len(ordered) >= MAX_BRIDGE_HEADER_ORDER_ENTRIES:
            break
        if name in present:
            ordered.append(name)
            present.discard(name)

    if present and len(ordered) < MAX_BRIDGE_HEADER_ORDER_ENTRIES:
        remaining = MAX_BRIDGE_HEADER_ORDER_ENTRIES - len(ordered)
        ordered.extend(sorted(present)[:remaining])

    return ",".join(ordered)


def _encode_codex_request_body(
    body: dict[str, Any],
    *,
    compress_zstd: bool,
) -> tuple[bytes, Optional[str]]:
    """Serialize Codex JSON request body and optionally zstd-compress it when `zstandard` is available.

    Safely falls back to uncompressed UTF-8 JSON whenever `zstandard` is absent, disabled, or errors.
    """
    raw_bytes = json.dumps(body, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
    if compress_zstd and _zstd is not None:
        try:
            compressor = _zstd.ZstdCompressor(level=3)
            compressed = compressor.compress(raw_bytes)
            if isinstance(compressed, (bytes, bytearray)) and len(compressed) > 0:
                return bytes(compressed), "zstd"
        except Exception as exc:
            logger.debug("zstd compression failed (%s); falling back to uncompressed JSON", exc)
    return raw_bytes, None


def _build_codex_bridge_request(
    target_url: str,
    headers: dict[str, str],
    proxy_url: Optional[str],
    *,
    bridge_url: str,
    bridge_auth: str = "",
    account_id: Optional[int] = None,
) -> Optional[tuple[str, dict[str, str]]]:
    """Build (request_url, request_headers) for codex-tls-bridge when enabled and target matches.

    Returns None when bridge_url is empty or target_url is not a ChatGPT Codex endpoint.
    When account_id > 0, attaches X-Bridge-Account-Id: sub2api-<id> so checker and sub2api
    share the same per-account dedicated TLS/H2 pool while staying isolated from sibling accounts.
    Always attaches deterministic X-Bridge-Header-Order aligned with Go rust_tls_bridge.go.
    """
    clean_bridge = (bridge_url or "").strip().rstrip("/")
    if not clean_bridge:
        return None
    if not target_url.startswith(CODEX_BRIDGE_TARGET_PREFIX):
        return None

    parsed = urlsplit(target_url)
    path = parsed.path or "/backend-api/codex/responses"
    if not path.startswith("/"):
        path = "/" + path
    request_url = f"{clean_bridge}{path}"
    if parsed.query:
        request_url = f"{request_url}?{parsed.query}"

    bridge_headers = {
        k: v
        for k, v in headers.items()
        if not k.strip().lower().startswith("x-bridge-")
    }
    header_order = _build_bridge_header_order(bridge_headers, path)
    bridge_headers["X-Bridge-Target-URL"] = target_url
    clean_auth = (bridge_auth or "").strip()
    if clean_auth:
        bridge_headers["X-Bridge-Auth"] = clean_auth
    if proxy_url:
        bridge_headers["X-Bridge-Proxy-URL"] = proxy_url
    if account_id is not None and int(account_id) > 0:
        bridge_headers["X-Bridge-Account-Id"] = f"sub2api-{int(account_id)}"
    if header_order:
        bridge_headers["X-Bridge-Header-Order"] = header_order
    return request_url, bridge_headers


class AccountProber:
    def __init__(
        self,
        sub2api: Sub2APIClient,
        *,
        config: Optional[AppConfig] = None,
        codex_tls_bridge_url: Optional[str] = None,
        codex_tls_bridge_auth: Optional[str] = None,
    ) -> None:
        self.sub2api = sub2api
        if codex_tls_bridge_url is not None:
            self._codex_tls_bridge_url: Optional[str] = codex_tls_bridge_url.strip().rstrip("/")
        elif config is not None:
            self._codex_tls_bridge_url = config.codex_tls_bridge_url.strip().rstrip("/")
        else:
            self._codex_tls_bridge_url = None

        if codex_tls_bridge_auth is not None:
            self._codex_tls_bridge_auth: Optional[str] = codex_tls_bridge_auth.strip()
        elif config is not None:
            self._codex_tls_bridge_auth = config.codex_tls_bridge_auth.strip()
        else:
            self._codex_tls_bridge_auth = None

    def _resolve_codex_tls_bridge(self) -> tuple[str, str]:
        if self._codex_tls_bridge_url is not None and self._codex_tls_bridge_auth is not None:
            return self._codex_tls_bridge_url, self._codex_tls_bridge_auth
        cfg = load_config()
        bridge_url = (
            self._codex_tls_bridge_url
            if self._codex_tls_bridge_url is not None
            else cfg.codex_tls_bridge_url
        )
        bridge_auth = (
            self._codex_tls_bridge_auth
            if self._codex_tls_bridge_auth is not None
            else cfg.codex_tls_bridge_auth
        )
        return bridge_url, bridge_auth

    def _pick_model(
        self,
        platform: str,
        acc_type: str,
        question: dict[str, Any],
        request_config: dict[str, Any],
        account_custom_model: Optional[str] = None,
        explicit_model_override: Optional[str] = None,
    ) -> str:
        for cand in (
            explicit_model_override,
            question.get("model_override"),
            account_custom_model,
        ):
            if cand and str(cand).strip():
                return str(cand).strip()
        if platform == "openai":
            if acc_type == "oauth":
                if "openai_oauth_model" in request_config:
                    configured = str(request_config.get("openai_oauth_model") or "").strip()
                    return configured  # empty string or "auto" triggers dynamic /models lookup
                return DEFAULT_OPENAI_OAUTH_MODEL
            return str(request_config.get("openai_apikey_model") or "gpt-5.4")
        if platform == "anthropic":
            return str(request_config.get("anthropic_model") or "claude-sonnet-4-6")
        if platform in ("gemini", "antigravity"):
            return str(request_config.get("gemini_model") or "gemini-2.5-pro")
        return str(request_config.get("openai_oauth_model") or DEFAULT_OPENAI_OAUTH_MODEL)

    async def _select_oauth_model_from_account(
        self,
        account_id: int,
        *,
        exclude: Optional[set[str]] = None,
        force_refresh: bool = False,
        fallback_default: bool = True,
    ) -> Optional[str]:
        excluded = {m.strip().lower() for m in (exclude or set()) if m}
        try:
            models = await self.sub2api.get_account_models(account_id, force_refresh=force_refresh)
            for mid in models:
                if mid.strip().lower() not in excluded:
                    return mid
        except Exception as exc:
            logger.warning("Failed to fetch models for account %s: %s", account_id, exc)
        if fallback_default and DEFAULT_OPENAI_OAUTH_MODEL.lower() not in excluded:
            return DEFAULT_OPENAI_OAUTH_MODEL
        return None

    async def probe_account(
        self,
        account_id: int,
        questions: list[dict[str, Any]],
        request_config: dict[str, Any],
        *,
        account_hint: Optional[dict[str, Any]] = None,
        account_custom_model: Optional[str] = None,
        model_override: Optional[str] = None,
        inter_question_delay_range: Optional[tuple[float, float]] = None,
    ) -> list[ProbeQuestionResult]:
        if not questions:
            return []

        export_data: Optional[dict[str, Any]] = None
        export_error: Optional[str] = None
        try:
            export_data = await self.sub2api.export_account_data(account_id)
        except Exception as exc:
            export_error = str(exc)
            logger.warning("Failed to export account %s data: %s", account_id, exc)

        exported_acc = (export_data or {}).get("account") or account_hint or {}
        exported_proxy = (export_data or {}).get("proxy")
        platform = str(exported_acc.get("platform") or (account_hint or {}).get("platform") or "openai").lower()
        acc_type = str(exported_acc.get("type") or (account_hint or {}).get("type") or "oauth").lower()

        use_proxy = bool(request_config.get("use_proxy", True))
        proxy_url = build_proxy_url(exported_proxy) if use_proxy else None
        proxy_display = mask_proxy_url(proxy_url) if proxy_url else "direct"

        # If export failed and platform isn't gemini/antigravity (which can use native test), record error
        if export_error and platform not in ("gemini", "antigravity"):
            ts = utc_now_iso()
            return [
                ProbeQuestionResult(
                    question_id=str(q.get("id") or ""),
                    question_name=str(q.get("name") or q.get("id") or ""),
                    question_role=str(q.get("role") or "judge"),
                    prompt=str(q.get("prompt") or ""),
                    model_used=self._pick_model(
                        platform, acc_type, q, request_config, account_custom_model, model_override
                    ),
                    proxy_used=proxy_display,
                    status="error",
                    http_status=None,
                    latency_ms=0,
                    reason=f"无法导出账号凭据: {export_error[:120]}",
                    error_detail=export_error,
                    created_at=ts,
                )
                for q in questions
            ]

        credentials = exported_acc.get("credentials") if isinstance(exported_acc.get("credentials"), dict) else {}
        extra = exported_acc.get("extra") if isinstance(exported_acc.get("extra"), dict) else {}

        # Proactively refresh expiring OpenAI OAuth token (< 5 min remaining)
        if platform == "openai" and acc_type == "oauth":
            credentials, extra = await self._ensure_fresh_oauth_token(account_id, credentials, extra)

        results: list[ProbeQuestionResult] = []
        session_fallback_models: dict[str, str] = {}
        for idx, question in enumerate(questions):
            if idx > 0 and inter_question_delay_range is not None:
                lo_raw, hi_raw = inter_question_delay_range
                lo_sec = max(0.0, float(lo_raw))
                hi_sec = max(lo_sec, float(hi_raw))
                if hi_sec > 0.0:
                    delay_sec = random.uniform(lo_sec, hi_sec)
                    logger.debug(
                        "Account %s inter-question delay %.2fs before question '%s'",
                        account_id,
                        delay_sec,
                        question.get("id") or "",
                    )
                    await asyncio.sleep(delay_sec)
            requested_model = self._pick_model(
                platform, acc_type, question, request_config, account_custom_model, model_override
            )
            model_used = requested_model
            if platform == "openai" and acc_type == "oauth":
                req_key = requested_model.strip().lower()
                if req_key in session_fallback_models:
                    model_used = session_fallback_models[req_key]
                elif req_key in ("", "auto"):
                    resolved = await self._select_oauth_model_from_account(account_id)
                    model_used = resolved or DEFAULT_OPENAI_OAUTH_MODEL
                    session_fallback_models[req_key] = model_used

            dynamic_puzzle: Optional[DynamicPigeonholePuzzle] = None
            dynamic_template = get_dynamic_template(question)
            if dynamic_template == DYNAMIC_TEMPLATE_PIGEONHOLE_2X3:
                dynamic_puzzle = generate_pigeonhole_2x3()
                prompt = dynamic_puzzle.prompt
            else:
                prompt = str(question.get("prompt") or "")
            started = time.perf_counter()

            passive_signal: Optional[dict[str, Any]] = None
            if platform == "openai" and acc_type == "oauth":
                (
                    raw_text,
                    http_status,
                    err_detail,
                    credentials,
                    extra,
                    actual_model,
                    passive_signal,
                    _,
                    _,
                ) = await self._call_openai_oauth_detailed(
                    account_id=account_id,
                    credentials=credentials,
                    extra=extra,
                    model=model_used,
                    prompt=prompt,
                    request_config=request_config,
                    proxy_url=proxy_url,
                )
                if actual_model and actual_model != model_used:
                    session_fallback_models[requested_model.strip().lower()] = actual_model
                model_used = actual_model or model_used
            elif platform == "openai":
                raw_text, http_status, err_detail = await self._call_openai_apikey(
                    credentials=credentials,
                    model=model_used,
                    prompt=prompt,
                    request_config=request_config,
                    proxy_url=proxy_url,
                )
            elif platform == "anthropic":
                raw_text, http_status, err_detail = await self._call_anthropic(
                    acc_type=acc_type,
                    credentials=credentials,
                    model=model_used,
                    prompt=prompt,
                    request_config=request_config,
                    proxy_url=proxy_url,
                )
            elif platform in ("gemini", "antigravity"):
                raw_text, http_status, err_detail = await self._call_sub2api_native(
                    account_id=account_id,
                    model=model_used,
                    prompt=prompt,
                    request_config=request_config,
                )
            else:
                raw_text, http_status, err_detail = await self._call_sub2api_native(
                    account_id=account_id,
                    model=model_used,
                    prompt=prompt,
                    request_config=request_config,
                )

            latency_ms = int((time.perf_counter() - started) * 1000)
            ts = utc_now_iso()

            if err_detail or (http_status is not None and http_status >= 400):
                st, reason = _status_from_http_error(http_status, err_detail or f"HTTP {http_status}")
                results.append(
                    ProbeQuestionResult(
                        question_id=str(question.get("id") or ""),
                        question_name=str(question.get("name") or question.get("id") or ""),
                        question_role=str(question.get("role") or "judge"),
                        prompt=prompt,
                        model_used=model_used,
                        proxy_used=proxy_display,
                        status=st,
                        http_status=http_status,
                        latency_ms=latency_ms,
                        raw_answer=raw_text,
                        extracted_answer="",
                        reason=reason,
                        error_detail=err_detail or reason,
                        created_at=ts,
                    )
                )
                if st == "rate_limited":
                    logger.debug(
                        "Account %s hit rate_limited (HTTP %s) on question '%s'; aborting remaining probe questions",
                        account_id,
                        http_status,
                        question.get("id") or "",
                    )
                    break
                continue

            if dynamic_puzzle is not None:
                outcome = judge_dynamic_pigeonhole(
                    raw_text,
                    expected_answer=dynamic_puzzle.expected_answer,
                    blind_answer=dynamic_puzzle.blind_answer,
                    role=str(question.get("role") or "judge"),
                    tactile_names=dynamic_puzzle.tactile_names,
                    attr_names=dynamic_puzzle.attr_names,
                )
                result_reason = f"{outcome.reason} [{dynamic_puzzle.compact_tag()}]"
            else:
                outcome = evaluate_answer(question, raw_text)
                result_reason = outcome.reason
            results.append(
                ProbeQuestionResult(
                    question_id=str(question.get("id") or ""),
                    question_name=str(question.get("name") or question.get("id") or ""),
                    question_role=str(question.get("role") or "judge"),
                    prompt=prompt,
                    model_used=model_used,
                    proxy_used=proxy_display,
                    status=outcome.status,
                    http_status=http_status or 200,
                    latency_ms=latency_ms,
                    raw_answer=raw_text,
                    extracted_answer=outcome.extracted_answer,
                    reason=result_reason,
                    error_detail="",
                    created_at=ts,
                    passive_signal=passive_signal,
                )
            )

        return results

    async def run_keepalive_turn(
        self,
        account_id: int,
        *,
        request_config: dict[str, Any],
        keepalive_config: dict[str, Any],
        account_hint: Optional[dict[str, Any]] = None,
        account_custom_model: Optional[str] = None,
        session_id: Optional[str] = None,
        turn_state: Optional[str] = None,
        history: Optional[list[dict[str, str]]] = None,
        prompt_override: Optional[str] = None,
    ) -> KeepaliveTurnResult:
        """Send one lightweight multi-turn Codex keepalive request for an isolated account.

        Reuses bound proxy, codex-tls-bridge, deterministic UA/UUIDv7 identity, and
        automatically extracts passive degradation signals at zero extra cost.
        """
        ts = utc_now_iso()
        export_data: Optional[dict[str, Any]] = None
        export_error: Optional[str] = None
        try:
            export_data = await self.sub2api.export_account_data(account_id)
        except Exception as exc:
            export_error = str(exc)
            logger.warning("Keepalive failed to export account %s data: %s", account_id, exc)

        exported_acc = (export_data or {}).get("account") or account_hint or {}
        exported_proxy = (export_data or {}).get("proxy")
        platform = str(exported_acc.get("platform") or (account_hint or {}).get("platform") or "openai").lower()
        acc_type = str(exported_acc.get("type") or (account_hint or {}).get("type") or "oauth").lower()

        use_proxy = bool(request_config.get("use_proxy", True))
        proxy_url = build_proxy_url(exported_proxy) if use_proxy else None
        proxy_display = mask_proxy_url(proxy_url) if proxy_url else "direct"

        if export_error:
            return KeepaliveTurnResult(
                account_id=account_id,
                ok=False,
                status="error",
                proxy_used=proxy_display,
                error_detail=f"无法导出账号凭据: {export_error[:160]}",
                session_id=session_id or "",
                created_at=ts,
            )

        if platform != "openai" or acc_type != "oauth":
            return KeepaliveTurnResult(
                account_id=account_id,
                ok=False,
                status="error",
                proxy_used=proxy_display,
                error_detail=f"保活暂仅支持 OpenAI OAuth 账号（当前 {platform}/{acc_type}）",
                session_id=session_id or "",
                created_at=ts,
            )

        credentials = exported_acc.get("credentials") if isinstance(exported_acc.get("credentials"), dict) else {}
        extra = exported_acc.get("extra") if isinstance(exported_acc.get("extra"), dict) else {}
        credentials, extra = await self._ensure_fresh_oauth_token(account_id, credentials, extra)

        clean_history = normalize_keepalive_history(history)
        prompt = (
            prompt_override.strip()
            if isinstance(prompt_override, str) and prompt_override.strip()
            else pick_keepalive_prompt(keepalive_config.get("prompts"), clean_history)
        )
        input_messages = build_keepalive_input_messages(clean_history, prompt)

        model_override = str(keepalive_config.get("model_override") or "").strip()
        model_used = self._pick_model(
            platform,
            acc_type,
            {"model_override": model_override},
            request_config,
            account_custom_model=account_custom_model,
            explicit_model_override=model_override or None,
        )
        if not model_used or model_used.lower() == "auto":
            model_used = await self._select_oauth_model_from_account(account_id) or DEFAULT_OPENAI_OAUTH_MODEL

        saved_session_id = canonical_codex_fingerprint_seed(session_id)
        effective_turn_state = sanitize_keepalive_turn_state(turn_state) if saved_session_id is not None else None
        reasoning_effort = str(keepalive_config.get("reasoning_effort", "low") or "").strip()
        timeout_sec = float(keepalive_config.get("timeout_seconds") or 60)

        started = time.perf_counter()
        (
            raw_text,
            http_status,
            err_detail,
            _creds,
            _extra,
            actual_model,
            passive_signal,
            used_session_id,
            captured_turn_state,
        ) = await self._call_openai_oauth_detailed(
            account_id=account_id,
            credentials=credentials,
            extra=extra,
            model=model_used,
            prompt=prompt,
            request_config=request_config,
            proxy_url=proxy_url,
            input_messages=input_messages,
            session_id_override=saved_session_id,
            reuse_explicit_session_id=saved_session_id is not None,
            turn_state=effective_turn_state,
            reasoning_effort_override=reasoning_effort,
            timeout_override=timeout_sec,
        )
        latency_ms = int((time.perf_counter() - started) * 1000)

        if err_detail or (http_status is not None and http_status >= 400):
            st_kind, reason = _status_from_http_error(http_status, err_detail or f"HTTP {http_status}")
            return KeepaliveTurnResult(
                account_id=account_id,
                ok=False,
                status="rate_limited" if st_kind == "rate_limited" else "error",
                model_used=actual_model or model_used,
                proxy_used=proxy_display,
                prompt=prompt,
                reply_text=raw_text,
                http_status=http_status,
                latency_ms=latency_ms,
                error_detail=err_detail or reason,
                session_id=used_session_id or saved_session_id or "",
                turn_state=captured_turn_state,
                passive_signal=None,
                created_at=utc_now_iso(),
            )

        return KeepaliveTurnResult(
            account_id=account_id,
            ok=True,
            status="ok",
            model_used=actual_model or model_used,
            proxy_used=proxy_display,
            prompt=prompt,
            reply_text=raw_text,
            http_status=http_status or 200,
            latency_ms=latency_ms,
            error_detail="",
            session_id=used_session_id or saved_session_id or "",
            turn_state=captured_turn_state,
            passive_signal=passive_signal,
            created_at=utc_now_iso(),
        )

    async def _ensure_fresh_oauth_token(
        self,
        account_id: int,
        credentials: dict[str, Any],
        extra: dict[str, Any],
    ) -> tuple[dict[str, Any], dict[str, Any]]:
        exp_raw = credentials.get("expires_at") or extra.get("expires_at")
        exp_dt = parse_iso(exp_raw)
        if exp_dt is None:
            return credentials, extra
        remaining = (exp_dt - utc_now()).total_seconds()
        if remaining >= 300:
            return credentials, extra
        try:
            logger.info("OAuth token for account %s expires in %.0fs, refreshing...", account_id, remaining)
            await self.sub2api.refresh_account_token(account_id)
            refreshed = await self.sub2api.export_account_data(account_id)
            acc = refreshed.get("account") or {}
            new_creds = acc.get("credentials") if isinstance(acc.get("credentials"), dict) else credentials
            new_extra = acc.get("extra") if isinstance(acc.get("extra"), dict) else extra
            return new_creds, new_extra
        except Exception as exc:
            logger.warning("Proactive OAuth refresh failed for account %s: %s", account_id, exc)
            return credentials, extra

    async def _post_codex_sse_via_httpx_with_meta(
        self,
        *,
        url: str,
        headers: dict[str, str],
        body: dict[str, Any],
        timeout: float,
        proxy_url: Optional[str],
        http2: bool,
        follow_redirects: bool,
        trust_env: bool = True,
        content: Optional[bytes] = None,
    ) -> tuple[int, str, Optional[str], Optional[dict[str, Any]]]:
        try:
            async with httpx.AsyncClient(
                http2=http2,
                proxy=proxy_url,
                timeout=httpx.Timeout(timeout, connect=15.0),
                follow_redirects=follow_redirects,
                trust_env=trust_env,
            ) as client:
                stream_kwargs: dict[str, Any] = {"headers": headers}
                if content is not None:
                    stream_kwargs["content"] = content
                else:
                    stream_kwargs["json"] = body
                async with client.stream("POST", url, **stream_kwargs) as resp:
                    status_code = resp.status_code
                    resp_headers = {str(k).lower(): str(v) for k, v in resp.headers.items()}
                    if not follow_redirects and 300 <= status_code < 400:
                        return status_code, "", f"Unexpected redirect (HTTP {status_code})", None
                    if status_code >= 400:
                        raw = (await resp.aread()).decode("utf-8", errors="replace")
                        return status_code, "", _extract_error_message(raw, status_code), None
                    lines = []
                    async for line in resp.aiter_lines():
                        lines.append(line)
                    text, sse_err, observed_top_p, response_model = parse_codex_sse_lines_with_meta(lines)
                    if not text and not sse_err:
                        raw_joined = "\n".join(lines).strip()
                        text = self._try_extract_non_sse_codex_text(raw_joined)
                        if observed_top_p is None:
                            observed_top_p, non_sse_model = extract_codex_body_signals(raw_joined)
                            if response_model is None:
                                response_model = non_sse_model
                    meta = {
                        "headers": resp_headers,
                        "observed_top_p": observed_top_p,
                        "response_model": response_model,
                    }
                    return status_code, text, sse_err, meta
        except httpx.TimeoutException as exc:
            return 0, "", f"Timeout: {exc}", None
        except httpx.HTTPError as exc:
            return 0, "", f"Network error: {exc}", None

    async def _post_codex_sse_via_httpx(
        self,
        *,
        url: str,
        headers: dict[str, str],
        body: dict[str, Any],
        timeout: float,
        proxy_url: Optional[str],
        http2: bool,
        follow_redirects: bool,
        trust_env: bool = True,
    ) -> tuple[int, str, Optional[str]]:
        code, text, err, _ = await self._post_codex_sse_via_httpx_with_meta(
            url=url,
            headers=headers,
            body=body,
            timeout=timeout,
            proxy_url=proxy_url,
            http2=http2,
            follow_redirects=follow_redirects,
            trust_env=trust_env,
        )
        return code, text, err

    async def _post_codex_sse_with_meta(
        self,
        headers: dict[str, str],
        body: dict[str, Any],
        timeout: float,
        proxy_url: Optional[str],
        *,
        account_id: Optional[int] = None,
        compress_zstd: bool = True,
    ) -> tuple[int, str, Optional[str], Optional[dict[str, Any]]]:
        """Execute POST to chatgpt.com/backend-api/codex/responses and return upstream metadata."""
        bridge_url, bridge_auth = self._resolve_codex_tls_bridge()
        if (bridge_url or "").strip() and CODEX_RESPONSES_URL.startswith(CODEX_BRIDGE_TARGET_PREFIX):
            body_bytes, content_encoding = _encode_codex_request_body(
                body,
                compress_zstd=compress_zstd,
            )
            effective_headers = {
                k: v for k, v in headers.items() if k.strip().lower() != "content-encoding"
            }
            if content_encoding == "zstd":
                effective_headers["Content-Encoding"] = "zstd"
            bridge_req = _build_codex_bridge_request(
                CODEX_RESPONSES_URL,
                effective_headers,
                proxy_url,
                bridge_url=bridge_url,
                bridge_auth=bridge_auth,
                account_id=account_id,
            )
            if bridge_req is not None:
                req_url, req_headers = bridge_req
                return await self._post_codex_sse_via_httpx_with_meta(
                    url=req_url,
                    headers=req_headers,
                    body=body,
                    content=body_bytes,
                    timeout=timeout,
                    proxy_url=None,
                    http2=False,
                    follow_redirects=False,
                    trust_env=False,
                )

        if HAS_CURL_CFFI and CurlAsyncSession is not None:
            try:
                proxies = {"http": proxy_url, "https": proxy_url} if proxy_url else None
                async with CurlAsyncSession(impersonate="chrome", proxies=proxies, timeout=timeout) as session:
                    if hasattr(session, "stream"):
                        async with session.stream(
                            "POST",
                            CODEX_RESPONSES_URL,
                            headers=headers,
                            json=body,
                        ) as resp:
                            return await self._read_curl_response_with_meta(resp)
                    resp = await session.post(
                        CODEX_RESPONSES_URL,
                        headers=headers,
                        json=body,
                        stream=True,
                    )
                    try:
                        return await self._read_curl_response_with_meta(resp)
                    finally:
                        if hasattr(resp, "aclose"):
                            await resp.aclose()
            except Exception as exc:
                err_str = str(exc).lower()
                # Only fall back to httpx on transport/impersonation/proxy setup incompatibility, not pure timeout
                if "timeout" in err_str or "timed out" in err_str:
                    return 0, "", f"Timeout: {exc}", None
                logger.debug("curl_cffi request failed (%s), falling back to httpx", exc)

        # Fallback: httpx AsyncClient
        return await self._post_codex_sse_via_httpx_with_meta(
            url=CODEX_RESPONSES_URL,
            headers=headers,
            body=body,
            timeout=timeout,
            proxy_url=proxy_url,
            http2=True,
            follow_redirects=True,
        )

    async def _post_codex_sse(
        self,
        headers: dict[str, str],
        body: dict[str, Any],
        timeout: float,
        proxy_url: Optional[str],
        *,
        account_id: Optional[int] = None,
    ) -> tuple[int, str, Optional[str]]:
        """Execute POST to chatgpt.com/backend-api/codex/responses (3-tuple compatible signature)."""
        code, text, err, _ = await self._post_codex_sse_with_meta(
            headers,
            body,
            timeout,
            proxy_url,
            account_id=account_id,
        )
        return code, text, err

    async def _read_curl_response_with_meta(
        self,
        resp: Any,
    ) -> tuple[int, str, Optional[str], Optional[dict[str, Any]]]:
        status_code = int(resp.status_code)
        raw_hdrs = getattr(resp, "headers", None) or {}
        resp_headers = {str(k).lower(): str(v) for k, v in dict(raw_hdrs).items()}
        if status_code >= 400:
            raw = await resp.acontent()
            text = raw.decode("utf-8", errors="replace") if isinstance(raw, (bytes, bytearray)) else str(raw)
            return status_code, "", _extract_error_message(text, status_code), None

        lines: list[str] = []
        async for chunk in resp.aiter_lines():
            decoded = (
                chunk.decode("utf-8", errors="replace")
                if isinstance(chunk, (bytes, bytearray))
                else str(chunk)
            )
            lines.append(decoded)
        text, sse_err, observed_top_p, response_model = parse_codex_sse_lines_with_meta(lines)
        if not text and not sse_err:
            raw_joined = "\n".join(lines).strip()
            text = self._try_extract_non_sse_codex_text(raw_joined)
            if observed_top_p is None:
                observed_top_p, non_sse_model = extract_codex_body_signals(raw_joined)
                if response_model is None:
                    response_model = non_sse_model
        meta = {
            "headers": resp_headers,
            "observed_top_p": observed_top_p,
            "response_model": response_model,
        }
        return status_code, text, sse_err, meta

    async def _read_curl_response(self, resp: Any) -> tuple[int, str, Optional[str]]:
        code, text, err, _ = await self._read_curl_response_with_meta(resp)
        return code, text, err

    @staticmethod
    def _try_extract_non_sse_codex_text(raw: str) -> str:
        if not raw:
            return ""
        try:
            obj = json.loads(raw)
        except ValueError:
            return ""
        if not isinstance(obj, dict):
            return ""
        if isinstance(obj.get("output_text"), str):
            return obj["output_text"]
        out_parts: list[str] = []
        for item in obj.get("output") or []:
            if isinstance(item, dict):
                for content in item.get("content") or []:
                    if isinstance(content, dict) and isinstance(content.get("text"), str):
                        out_parts.append(content["text"])
        return "\n".join(out_parts)

    async def _send_codex_sse_with_meta(
        self,
        headers: dict[str, str],
        body: dict[str, Any],
        timeout: float,
        proxy_url: Optional[str],
        *,
        account_id: int,
        compress_zstd: bool = True,
    ) -> tuple[int, str, Optional[str], Optional[dict[str, Any]]]:
        """Dispatch Codex SSE POST with upstream metadata, preserving 3-tuple/4-arg test mock compatibility."""
        if getattr(self._post_codex_sse, "__func__", None) is AccountProber._post_codex_sse:
            return await self._post_codex_sse_with_meta(
                headers,
                body,
                timeout,
                proxy_url,
                account_id=account_id,
                compress_zstd=compress_zstd,
            )
        sig = inspect.signature(self._post_codex_sse)
        accepts_account_id = "account_id" in sig.parameters or any(
            p.kind == inspect.Parameter.VAR_KEYWORD for p in sig.parameters.values()
        )
        if accepts_account_id:
            res: Any = await self._post_codex_sse(
                headers,
                body,
                timeout,
                proxy_url,
                account_id=account_id,
            )
        else:
            res = await self._post_codex_sse(headers, body, timeout, proxy_url)
        if isinstance(res, tuple) and len(res) == 4:
            return res[0], res[1], res[2], res[3]
        return res[0], res[1], res[2], None

    async def _send_codex_sse(
        self,
        headers: dict[str, str],
        body: dict[str, Any],
        timeout: float,
        proxy_url: Optional[str],
        *,
        account_id: int,
    ) -> tuple[int, str, Optional[str]]:
        code, text, err, _ = await self._send_codex_sse_with_meta(
            headers,
            body,
            timeout,
            proxy_url,
            account_id=account_id,
        )
        return code, text, err

    async def _call_openai_oauth_detailed(
        self,
        *,
        account_id: int,
        credentials: dict[str, Any],
        extra: dict[str, Any],
        model: str,
        prompt: str,
        request_config: dict[str, Any],
        proxy_url: Optional[str],
        input_messages: Optional[list[dict[str, Any]]] = None,
        session_id_override: Optional[str] = None,
        reuse_explicit_session_id: bool = False,
        turn_state: Optional[str] = None,
        reasoning_effort_override: Optional[str] = None,
        timeout_override: Optional[float] = None,
    ) -> tuple[
        str,
        Optional[int],
        Optional[str],
        dict[str, Any],
        dict[str, Any],
        str,
        Optional[dict[str, Any]],
        str,
        str,
    ]:
        timeout = float(timeout_override if timeout_override is not None else (request_config.get("timeout_seconds") or 90))
        auto_refresh_401 = bool(request_config.get("auto_refresh_oauth_on_401", True))
        compress_zstd = bool(request_config.get("codex_compress_zstd", True))
        raw_instructions = str(request_config.get("instructions") or "").strip()
        if not raw_instructions or raw_instructions.lower() in _LEGACY_GENERIC_INSTRUCTIONS:
            instructions = DEFAULT_CODEX_INSTRUCTIONS
        else:
            instructions = raw_instructions
        clean_turn_state = sanitize_keepalive_turn_state(turn_state)
        reasoning_effort = (
            str(reasoning_effort_override).strip()
            if reasoning_effort_override is not None
            else str(request_config.get("reasoning_effort") or "").strip()
        )
        configured_user_agent = str(
            request_config.get("codex_user_agent")
            or DEFAULT_CODEX_USER_AGENT
        )
        client_version = (
            str(request_config.get("codex_client_version") or DEFAULT_CODEX_CLIENT_VERSION).strip()
            or DEFAULT_CODEX_CLIENT_VERSION
        )

        current_model = model.strip()
        if not current_model or current_model.lower() == "auto":
            current_model = await self._select_oauth_model_from_account(account_id) or DEFAULT_OPENAI_OAUTH_MODEL

        def build_headers(
            creds: dict[str, Any],
            ext: dict[str, Any],
            target_model: str,
            identity: CodexTurnIdentity,
        ) -> dict[str, str]:
            token = str(creds.get("access_token") or creds.get("token") or "")
            acct_id = str(creds.get("chatgpt_account_id") or ext.get("chatgpt_account_id") or "")
            resolved_ua = resolve_codex_account_user_agent(
                {"id": account_id, "credentials": creds, "extra": ext},
                configured_user_agent,
                client_version,
            )
            paired_identity = _pair_and_rebuild_codex_user_agent(resolved_ua, client_version)
            originator = paired_identity[0] if paired_identity is not None else "codex_cli_rs"
            hdrs = {
                "Authorization": f"Bearer {token}",
                "User-Agent": resolved_ua,
                "originator": originator,
                "version": client_version,
                "session-id": identity.session_id,
                "thread-id": identity.thread_id,
                "x-client-request-id": identity.thread_id,
                "x-codex-window-id": identity.window_id,
                "x-codex-beta-features": CODEX_BETA_FEATURES,
                "x-codex-turn-metadata": identity.turn_metadata_json,
                "Content-Type": "application/json",
                "Accept": "text/event-stream",
            }
            if clean_turn_state is not None:
                hdrs["x-codex-turn-state"] = clean_turn_state
            clean_model = target_model.strip()
            if (
                clean_model
                and ";" not in clean_model
                and "=" not in clean_model
                and "\r" not in clean_model
                and "\n" not in clean_model
            ):
                hdrs["x-codex-routing-hint"] = f"model={clean_model}"
            if acct_id:
                hdrs["chatgpt-account-id"] = acct_id
            return hdrs

        def build_body(
            instr: str,
            target_model: str,
            identity: CodexTurnIdentity,
        ) -> dict[str, Any]:
            body_input = (
                input_messages
                if input_messages is not None
                else [
                    {
                        "type": "message",
                        "role": "user",
                        "content": [{"type": "input_text", "text": prompt}],
                    }
                ]
            )
            payload: dict[str, Any] = {
                "model": target_model,
                "instructions": instr,
                "input": body_input,
                "stream": True,
                "store": False,
                "prompt_cache_key": identity.session_id,
                "client_metadata": {
                    "x-codex-installation-id": identity.installation_id,
                    "session_id": identity.session_id,
                    "thread_id": identity.thread_id,
                    "turn_id": identity.turn_id,
                    "x-codex-window-id": identity.window_id,
                    "x-codex-turn-metadata": identity.turn_metadata_json,
                },
            }
            if reasoning_effort:
                payload["reasoning"] = {"effort": reasoning_effort}
            return payload

        last_session_id = session_id_override or ""

        async def send_attempt(
            creds: dict[str, Any],
            ext: dict[str, Any],
            instr: str,
            target_model: str,
        ) -> tuple[int, str, Optional[str], Optional[dict[str, Any]]]:
            nonlocal last_session_id
            identity = resolve_codex_turn_identity(
                account_id=account_id,
                credentials=creds,
                extra=ext,
                client_session_id=session_id_override,
                reuse_explicit_session_id=reuse_explicit_session_id,
            )
            last_session_id = identity.session_id
            return await self._send_codex_sse_with_meta(
                build_headers(creds, ext, target_model, identity),
                build_body(instr, target_model, identity),
                timeout,
                proxy_url,
                account_id=account_id,
                compress_zstd=compress_zstd,
            )

        access_token = str(credentials.get("access_token") or credentials.get("token") or "")
        if not access_token:
            return "", 401, "Missing OpenAI OAuth access_token", credentials, extra, current_model, None, last_session_id, ""

        current_instr = instructions
        status_code, text, err, meta = await send_attempt(credentials, extra, current_instr, current_model)

        # Auto refresh & retry once on 401
        if status_code == 401 and auto_refresh_401:
            try:
                await self.sub2api.refresh_account_token(account_id)
                refreshed = await self.sub2api.export_account_data(account_id)
                acc = refreshed.get("account") or {}
                if isinstance(acc.get("credentials"), dict):
                    credentials = acc["credentials"]
                if isinstance(acc.get("extra"), dict):
                    extra = acc["extra"]
                status_code, text, err, meta = await send_attempt(credentials, extra, current_instr, current_model)
            except Exception as refresh_exc:
                logger.warning("Auto-refresh on 401 failed for account %s: %s", account_id, refresh_exc)

        # Fallback model retry once on HTTP 400 indicating unsupported/invalid model
        if (
            status_code == 400
            and err
            and any(marker in err.lower() for marker in MODEL_UNSUPPORTED_ERROR_MARKERS)
        ):
            failed_set = {current_model.lower()}
            fallback_model = await self._select_oauth_model_from_account(
                account_id,
                exclude=failed_set,
                force_refresh=False,
                fallback_default=False,
            )
            if not fallback_model:
                fallback_model = await self._select_oauth_model_from_account(
                    account_id,
                    exclude=failed_set,
                    force_refresh=True,
                    fallback_default=True,
                )
            if fallback_model and fallback_model.lower() != current_model.lower():
                logger.info(
                    "Codex model '%s' rejected for account %s (HTTP 400), retrying with '%s'",
                    current_model,
                    account_id,
                    fallback_model,
                )
                current_model = fallback_model
                status_code, text, err, meta = await send_attempt(credentials, extra, current_instr, current_model)

        # Fallback instructions retry once on 400 mentioning instructions
        if status_code == 400 and err and "instruction" in err.lower():
            if current_instr != CODEX_FALLBACK_INSTRUCTIONS:
                current_instr = CODEX_FALLBACK_INSTRUCTIONS
            else:
                current_instr = _CODEX_EXTENDED_FALLBACK_INSTRUCTIONS
            status_code, text, err, meta = await send_attempt(credentials, extra, current_instr, current_model)

        passive_signal: Optional[dict[str, Any]] = None
        captured_turn_state = ""
        if isinstance(meta, dict) and 200 <= status_code < 300 and not err:
            resp_hdrs = meta.get("headers")
            if isinstance(resp_hdrs, dict):
                raw_ts = resp_hdrs.get("x-codex-turn-state")
                if raw_ts is None:
                    for hk, hv in resp_hdrs.items():
                        if str(hk).strip().lower() == "x-codex-turn-state":
                            raw_ts = hv
                            break
                captured_turn_state = sanitize_keepalive_turn_state(raw_ts) or ""
            passive_signal = evaluate_codex_passive_signal(
                model=current_model,
                headers=resp_hdrs,
                observed_top_p=meta.get("observed_top_p"),
                response_model=meta.get("response_model"),
                request_specified_top_p=False,
            )

        return (
            text,
            (status_code if status_code > 0 else None),
            err,
            credentials,
            extra,
            current_model,
            passive_signal,
            last_session_id,
            captured_turn_state,
        )

    async def _call_openai_oauth(
        self,
        *,
        account_id: int,
        credentials: dict[str, Any],
        extra: dict[str, Any],
        model: str,
        prompt: str,
        request_config: dict[str, Any],
        proxy_url: Optional[str],
    ) -> tuple[str, Optional[int], Optional[str], dict[str, Any], dict[str, Any], str]:
        text, status_code, err, creds, ext, actual_model, _, _, _ = await self._call_openai_oauth_detailed(
            account_id=account_id,
            credentials=credentials,
            extra=extra,
            model=model,
            prompt=prompt,
            request_config=request_config,
            proxy_url=proxy_url,
        )
        return text, status_code, err, creds, ext, actual_model

    async def _call_openai_apikey(
        self,
        *,
        credentials: dict[str, Any],
        model: str,
        prompt: str,
        request_config: dict[str, Any],
        proxy_url: Optional[str],
    ) -> tuple[str, Optional[int], Optional[str]]:
        api_key = str(credentials.get("api_key") or credentials.get("access_token") or "")
        if not api_key:
            return "", 401, "Missing OpenAI API key"
        base_url = str(credentials.get("base_url") or credentials.get("api_url") or "https://api.openai.com").rstrip("/")
        url = f"{base_url}/chat/completions" if base_url.endswith("/v1") else f"{base_url}/v1/chat/completions"
        timeout = float(request_config.get("timeout_seconds") or 90)
        max_tokens = int(request_config.get("max_tokens") or 1024)
        headers = {
            "Authorization": f"Bearer {api_key}",
            "Content-Type": "application/json",
            "Accept": "application/json",
        }
        body: dict[str, Any] = {
            "model": model,
            "messages": [{"role": "user", "content": prompt}],
            "max_tokens": max_tokens,
        }
        try:
            async with httpx.AsyncClient(
                proxy=proxy_url,
                timeout=httpx.Timeout(timeout, connect=15.0),
                follow_redirects=True,
            ) as client:
                resp = await client.post(url, headers=headers, json=body)
                if resp.status_code == 400 and "max_completion_tokens" in resp.text:
                    body.pop("max_tokens", None)
                    body["max_completion_tokens"] = max_tokens
                    resp = await client.post(url, headers=headers, json=body)
                if resp.status_code >= 400:
                    return "", resp.status_code, _extract_error_message(resp.text, resp.status_code)
                data = resp.json()
                choices = data.get("choices") or []
                if choices and isinstance(choices[0], dict):
                    msg = choices[0].get("message") or {}
                    content = msg.get("content")
                    if isinstance(content, str):
                        return content, resp.status_code, None
                    if isinstance(content, list):
                        parts = [p.get("text", "") for p in content if isinstance(p, dict)]
                        return "".join(parts), resp.status_code, None
                return "", resp.status_code, "Empty choices in OpenAI response"
        except httpx.TimeoutException as exc:
            return "", None, f"Timeout: {exc}"
        except httpx.HTTPError as exc:
            return "", None, f"Network error: {exc}"

    async def _call_anthropic(
        self,
        *,
        acc_type: str,
        credentials: dict[str, Any],
        model: str,
        prompt: str,
        request_config: dict[str, Any],
        proxy_url: Optional[str],
    ) -> tuple[str, Optional[int], Optional[str]]:
        base_url = str(credentials.get("base_url") or "https://api.anthropic.com").rstrip("/")
        url = f"{base_url}/messages" if base_url.endswith("/v1") else f"{base_url}/v1/messages"
        timeout = float(request_config.get("timeout_seconds") or 90)
        max_tokens = int(request_config.get("max_tokens") or 1024)

        api_key = str(credentials.get("api_key") or "")
        access_token = str(credentials.get("access_token") or "")
        headers = {
            "anthropic-version": "2023-06-01",
            "Content-Type": "application/json",
            "Accept": "application/json",
        }
        if acc_type == "oauth" or (access_token and not api_key):
            headers["Authorization"] = f"Bearer {access_token}"
            headers["anthropic-beta"] = "oauth-2025-04-20"
        elif api_key:
            headers["x-api-key"] = api_key
        else:
            return "", 401, "Missing Anthropic credentials"

        body = {
            "model": model,
            "max_tokens": max_tokens,
            "messages": [{"role": "user", "content": prompt}],
        }
        try:
            async with httpx.AsyncClient(
                proxy=proxy_url,
                timeout=httpx.Timeout(timeout, connect=15.0),
                follow_redirects=True,
            ) as client:
                resp = await client.post(url, headers=headers, json=body)
                if resp.status_code >= 400:
                    return "", resp.status_code, _extract_error_message(resp.text, resp.status_code)
                data = resp.json()
                parts = []
                for block in data.get("content") or []:
                    if isinstance(block, dict) and block.get("type") == "text":
                        parts.append(str(block.get("text") or ""))
                return "".join(parts), resp.status_code, None
        except httpx.TimeoutException as exc:
            return "", None, f"Timeout: {exc}"
        except httpx.HTTPError as exc:
            return "", None, f"Network error: {exc}"

    async def _call_sub2api_native(
        self,
        *,
        account_id: int,
        model: str,
        prompt: str,
        request_config: dict[str, Any],
    ) -> tuple[str, Optional[int], Optional[str]]:
        timeout = float(request_config.get("timeout_seconds") or 90)
        try:
            res = await self.sub2api.native_connect_test(
                account_id,
                model_id=model,
                prompt=prompt,
                timeout=timeout,
            )
            http_status = res.get("http_status")
            if not res.get("ok"):
                return (
                    str(res.get("output") or ""),
                    (int(http_status) if http_status else None),
                    str(res.get("error") or "Native Sub2API test failed"),
                )
            return str(res.get("output") or ""), int(http_status or 200), None
        except Sub2APIError as exc:
            return "", exc.status_code, str(exc)
