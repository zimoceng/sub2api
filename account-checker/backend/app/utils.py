from __future__ import annotations

import os
import re
from datetime import datetime, timedelta, timezone
from typing import Any, Optional
from urllib.parse import quote, urlsplit, urlunsplit
from zoneinfo import ZoneInfo

EMAIL_RE = re.compile(r"[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}")

PRO500_PLAN_TYPES = frozenset(
    {"promax", "pro500", "pro_500", "pro-500", "pro_max", "pro-max", "pro20x", "pro_20x", "pro-20x"}
)
PRO200_PLAN_TYPES = frozenset(
    {"pro", "pro200", "pro_200", "pro-200", "pro5x", "pro_5x", "pro-5x"}
)
PRO100_PLAN_TYPES = frozenset(
    {"prolite", "pro_lite", "pro-lite", "pro100", "pro_100", "pro-100"}
)
NON_PERSONAL_PLAN_TYPES = frozenset({"team", "enterprise", "business", "edu"})

# Explicit tier/plan tokens allow non-alphanumeric boundaries (e.g. plus_pro200, acc_pro_100_02, 中文pro100测试);
# bare "pro" strictly rejects underscore-joined identifiers (e.g. pro_user, team_pro).
PLAN_RE = re.compile(
    r"(?<![A-Za-z0-9])("
    r"pro[-_]?500|pro[-_]?max|pro[-_]?20x"
    r"|pro[-_]?200|pro[-_]?5x"
    r"|pro[-_]?100|pro[-_]?lite"
    r"|enterprise|business|team|edu|plus|free|max|ultra"
    r")(?![A-Za-z0-9])"
    r"|(?<![A-Za-z0-9_])(pro)(?![A-Za-z0-9_])",
    re.IGNORECASE,
)

_PLAN_TOKEN_PRIORITY: dict[str, int] = {
    "pro500": 70,
    "pro200": 65,
    "pro": 60,
    "pro100": 50,
    "enterprise": 40,
    "business": 40,
    "team": 40,
    "edu": 40,
    "plus": 30,
    "free": 20,
    "max": 15,
    "ultra": 15,
}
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


def normalize_plan_type(value: str) -> str:
    cleaned = value.strip().lower()
    if cleaned in PRO500_PLAN_TYPES:
        return "pro500"
    if cleaned in PRO200_PLAN_TYPES and cleaned != "pro":
        return "pro200"
    if cleaned in PRO100_PLAN_TYPES:
        return "pro100"
    return cleaned


_normalize_plan_type = normalize_plan_type


def extract_explicit_account_plan_type(account: dict[str, Any]) -> str:
    """Extract explicit subscription plan field using unified authoritative priority."""
    extra = account.get("extra") if isinstance(account.get("extra"), dict) else {}
    creds = account.get("credentials") if isinstance(account.get("credentials"), dict) else {}
    for candidate in (
        extra.get("chatgpt_plan_type"),
        extra.get("plan_type"),
        extra.get("subscription_plan"),
        extra.get("plan"),
        account.get("chatgpt_plan_type"),
        account.get("plan_type"),
        account.get("subscription_plan"),
        account.get("plan"),
        creds.get("chatgpt_plan_type"),
        creds.get("plan_type"),
    ):
        if candidate and isinstance(candidate, str) and candidate.strip():
            return candidate.strip().lower()
    return ""


def extract_plan_type_from_name(account_name: Any) -> str:
    """Heuristically extract normalized plan token from account name after stripping emails.

    Priority: pro500 > pro200 > pro100 > (team/enterprise/business/edu) > plus > free (> max/ultra).
    Bare 'pro' is suppressed when a non-personal org plan token (team/enterprise/business/edu) is present.
    """
    text = str(account_name or "").strip()
    if not text:
        return ""
    sanitized = EMAIL_RE.sub(" ", text)
    matched: list[tuple[str, bool]] = []
    for m in PLAN_RE.finditer(sanitized):
        if m.group(1) is not None:
            matched.append((normalize_plan_type(m.group(1)), False))
        elif m.group(2) is not None:
            matched.append(("pro", True))
    if not matched:
        return ""
    has_non_personal = any(tok in NON_PERSONAL_PLAN_TYPES for tok, _ in matched)
    if has_non_personal:
        matched = [(tok, is_bare) for tok, is_bare in matched if not is_bare]
        if not matched:
            return ""
    best_tok, _ = max(matched, key=lambda item: _PLAN_TOKEN_PRIORITY.get(item[0], 0))
    return best_tok


def extract_account_plan_type(account: dict[str, Any]) -> str:
    explicit = extract_explicit_account_plan_type(account)
    if explicit:
        return normalize_plan_type(explicit)
    return extract_plan_type_from_name(account.get("name"))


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
