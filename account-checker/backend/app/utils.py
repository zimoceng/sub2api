from __future__ import annotations

import os
import re
from datetime import datetime, timedelta, timezone
from typing import Any, Optional
from urllib.parse import quote, urlsplit, urlunsplit
from zoneinfo import ZoneInfo

EMAIL_RE = re.compile(r"[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}")
PLAN_RE = re.compile(
    r"(?<![A-Za-z0-9])("
    r"promax|pro_max|pro-max|pro500|pro_500|pro-500|pro_20x|pro-20x|pro20x"
    r"|pro200|pro_200|pro-200|pro_5x|pro-5x|pro5x"
    r"|prolite|pro_lite|pro-lite|pro100|pro_100|pro-100"
    r"|enterprise|business|team|pro|plus|free|max|ultra"
    r")(?![A-Za-z0-9])",
    re.IGNORECASE,
)
LEGACY_NOTE_PREFIXES = ("[降智恢复]", "[恢复]")


def utc_now() -> datetime:
    return datetime.now(timezone.utc)


def to_iso(dt: Optional[datetime]) -> Optional[str]:
    if dt is None:
        return None
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=timezone.utc)
    return dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def utc_now_iso() -> str:
    return to_iso(utc_now()) or ""


def parse_iso(value: Any) -> Optional[datetime]:
    if value is None or value == "":
        return None
    if isinstance(value, datetime):
        return value.astimezone(timezone.utc) if value.tzinfo else value.replace(tzinfo=timezone.utc)
    if isinstance(value, (int, float)):
        ts = float(value)
        if ts > 1e12:
            ts /= 1000.0
        try:
            return datetime.fromtimestamp(ts, tz=timezone.utc)
        except (OverflowError, OSError, ValueError):
            return None
    text = str(value).strip()
    if not text:
        return None
    if text.isdigit():
        return parse_iso(int(text))
    if text.endswith("Z"):
        text = text[:-1] + "+00:00"
    try:
        dt = datetime.fromisoformat(text)
    except ValueError:
        return None
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=timezone.utc)
    return dt.astimezone(timezone.utc)


def get_display_timezone() -> timezone | ZoneInfo:
    tz_name = os.getenv("TZ", "Asia/Shanghai").strip() or "Asia/Shanghai"
    try:
        return ZoneInfo(tz_name)
    except Exception:
        return timezone(timedelta(hours=8))


def format_note_time(dt: Optional[datetime]) -> str:
    if dt is None:
        return "-"
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=timezone.utc)
    return dt.astimezone(get_display_timezone()).strftime("%Y-%m-%d %H:%M")


def strip_plugin_note_lines(
    notes: Optional[str],
    note_tag: str = "[降智隔离]",
    extra_tags: Optional[list[str]] = None,
) -> str:
    if not notes:
        return ""
    tag = (note_tag or "[降智隔离]").strip()
    prefixes: list[str] = [tag, *LEGACY_NOTE_PREFIXES]
    if extra_tags:
        for t in extra_tags:
            clean_t = str(t or "").strip()
            if clean_t and clean_t not in prefixes:
                prefixes.append(clean_t)
    kept: list[str] = []
    for line in str(notes).splitlines():
        stripped = line.strip()
        if any(stripped.startswith(p) for p in prefixes if p):
            continue
        kept.append(line)
    return "\n".join(kept).strip()


def build_quarantine_notes(
    base_notes: Optional[str],
    note_tag: str,
    started_at: datetime,
    reason: str,
    quarantine_until: Optional[datetime],
    manual_hold: bool = False,
    extra_tags: Optional[list[str]] = None,
) -> str:
    tag = (note_tag or "[降智隔离]").strip() or "[降智隔离]"
    clean_base = strip_plugin_note_lines(base_notes, tag, extra_tags=extra_tags)
    clean_reason = (reason or "判定降智").replace("\n", " ").strip()
    if len(clean_reason) > 120:
        clean_reason = clean_reason[:117] + "..."
    if manual_hold:
        line = f"{tag} {format_note_time(started_at)} | 原因:{clean_reason} | 状态:持续降智·待人工处理"
    else:
        line = (
            f"{tag} {format_note_time(started_at)} | 原因:{clean_reason} | "
            f"预计复测:{format_note_time(quarantine_until)}"
        )
    if clean_base:
        return f"{clean_base}\n{line}"
    return line


def build_minor_degraded_notes(
    base_notes: Optional[str],
    minor_note_tag: str,
    entered_at: datetime,
    reason: str,
    retest_at: Optional[datetime] = None,
    *,
    passed_stay: bool = False,
    extra_tags: Optional[list[str]] = None,
) -> str:
    tag = (minor_note_tag or "[微降智-503观察]").strip() or "[微降智-503观察]"
    clean_base = strip_plugin_note_lines(base_notes, tag, extra_tags=extra_tags)
    clean_reason = (reason or "连续上游 503").replace("\n", " ").strip()
    if len(clean_reason) > 120:
        clean_reason = clean_reason[:117] + "..."
    if passed_stay:
        line = f"{tag} {format_note_time(entered_at)} | 原因:{clean_reason} | 状态:糖果复测已通过·停留观察"
    else:
        line = (
            f"{tag} {format_note_time(entered_at)} | 原因:{clean_reason} | "
            f"预计糖果复测:{format_note_time(retest_at)}"
        )
    if clean_base:
        return f"{clean_base}\n{line}"
    return line


def build_proxy_url(proxy: Optional[dict[str, Any]]) -> Optional[str]:
    if not proxy or not isinstance(proxy, dict):
        return None
    host = str(proxy.get("host") or "").strip()
    port = proxy.get("port")
    if not host or not port:
        return None
    protocol = str(proxy.get("protocol") or "http").strip().lower()
    if protocol in ("socks", "socks5"):
        protocol = "socks5"
    elif protocol not in ("http", "https", "socks5h", "socks4"):
        protocol = "http"

    username = proxy.get("username")
    password = proxy.get("password")
    auth = ""
    if username:
        user_enc = quote(str(username), safe="")
        if password is not None and str(password) != "":
            pass_enc = quote(str(password), safe="")
            auth = f"{user_enc}:{pass_enc}@"
        else:
            auth = f"{user_enc}@"

    host_fmt = f"[{host}]" if ":" in host and not host.startswith("[") else host
    return f"{protocol}://{auth}{host_fmt}:{int(port)}"


def mask_proxy_url(proxy_url: Optional[str]) -> str:
    if not proxy_url:
        return ""
    try:
        parts = urlsplit(proxy_url)
        if not parts.hostname:
            return proxy_url
        host = f"[{parts.hostname}]" if ":" in parts.hostname else parts.hostname
        port_part = f":{parts.port}" if parts.port else ""
        if parts.username:
            auth = f"{parts.username}:***@" if parts.password else f"{parts.username}@"
        else:
            auth = ""
        return urlunsplit((parts.scheme, f"{auth}{host}{port_part}", parts.path, "", ""))
    except Exception:
        return "***"


def extract_account_email(account: dict[str, Any]) -> str:
    for candidate in (
        account.get("email"),
        (account.get("extra") or {}).get("email") if isinstance(account.get("extra"), dict) else None,
        (account.get("credentials") or {}).get("email") if isinstance(account.get("credentials"), dict) else None,
    ):
        if candidate and isinstance(candidate, str) and candidate.strip():
            return candidate.strip()
    name = str(account.get("name") or "")
    m = EMAIL_RE.search(name)
    return m.group(0) if m else ""


def _normalize_plan_type(value: str) -> str:
    cleaned = value.strip().lower()
    if cleaned in (
        "promax",
        "pro_max",
        "pro-max",
        "pro500",
        "pro_500",
        "pro-500",
        "pro20x",
        "pro_20x",
        "pro-20x",
    ):
        return "pro500"
    if cleaned in ("pro200", "pro_200", "pro-200", "pro5x", "pro_5x", "pro-5x"):
        return "pro200"
    if cleaned in ("prolite", "pro_lite", "pro-lite", "pro100", "pro_100", "pro-100"):
        return "pro100"
    return cleaned


def extract_account_plan_type(account: dict[str, Any]) -> str:
    extra = account.get("extra") if isinstance(account.get("extra"), dict) else {}
    creds = account.get("credentials") if isinstance(account.get("credentials"), dict) else {}
    for candidate in (
        extra.get("chatgpt_plan_type"),
        extra.get("plan_type"),
        extra.get("subscription_plan"),
        extra.get("plan"),
        creds.get("plan_type"),
        account.get("chatgpt_plan_type"),
        account.get("plan_type"),
        account.get("subscription_plan"),
        account.get("plan"),
    ):
        if candidate and isinstance(candidate, str) and candidate.strip():
            return _normalize_plan_type(candidate)
    name = EMAIL_RE.sub(" ", str(account.get("name") or ""))
    m = PLAN_RE.search(name)
    return _normalize_plan_type(m.group(1)) if m else ""


def extract_subscription_expires_at(account: dict[str, Any]) -> Optional[str]:
    extra = account.get("extra") if isinstance(account.get("extra"), dict) else {}
    for candidate in (
        extra.get("chatgpt_subscription_active_until"),
        extra.get("subscription_expires_at"),
        account.get("subscription_expires_at"),
        account.get("expires_at"),
    ):
        parsed = parse_iso(candidate)
        if parsed is not None:
            return to_iso(parsed)
    return None


def extract_account_group_ids(account: dict[str, Any]) -> list[int]:
    raw_ids = account.get("group_ids")
    result: list[int] = []
    if isinstance(raw_ids, list):
        for gid in raw_ids:
            try:
                val = int(gid)
                if val not in result:
                    result.append(val)
            except (TypeError, ValueError):
                continue
    if not result and isinstance(account.get("groups"), list):
        for g in account["groups"]:
            if isinstance(g, dict) and g.get("id") is not None:
                try:
                    val = int(g["id"])
                    if val not in result:
                        result.append(val)
                except (TypeError, ValueError):
                    continue
    return result


def truncate_preview(text: Optional[str], max_len: int = 80) -> str:
    if not text:
        return ""
    single = " ".join(str(text).strip().split())
    if len(single) <= max_len:
        return single
    return single[: max_len - 1] + "…"
