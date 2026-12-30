from __future__ import annotations

import random
import re
from datetime import datetime, timedelta, timezone
from typing import Any, Optional
from zoneinfo import ZoneInfo

from .utils import parse_iso, utc_now

_HHMM_RE = re.compile(r"^([01]?\d|2[0-3]):([0-5]\d)$")

DEFAULT_KEEPALIVE_PROMPTS: list[str] = [
    "hello",
    "hi",
    "hey, how is it going?",
    "你好",
]

_FIXED_TZ_FALLBACKS: dict[str, timezone] = {
    "utc": timezone.utc,
    "etc/utc": timezone.utc,
    "gmt": timezone.utc,
    "asia/shanghai": timezone(timedelta(hours=8)),
    "asia/hong_kong": timezone(timedelta(hours=8)),
    "asia/taipei": timezone(timedelta(hours=8)),
    "asia/singapore": timezone(timedelta(hours=8)),
    "asia/tokyo": timezone(timedelta(hours=9)),
    "asia/seoul": timezone(timedelta(hours=9)),
    "america/los_angeles": timezone(timedelta(hours=-8)),
    "america/new_york": timezone(timedelta(hours=-5)),
    "europe/london": timezone.utc,
}


def resolve_keepalive_timezone(tz_name: Optional[str] = None) -> timezone | ZoneInfo:
    name = (tz_name or "Asia/Shanghai").strip() or "Asia/Shanghai"
    try:
        return ZoneInfo(name)
    except Exception:
        low = name.lower()
        if low in _FIXED_TZ_FALLBACKS:
            return _FIXED_TZ_FALLBACKS[low]
        return timezone(timedelta(hours=8))


def normalize_hhmm(value: Optional[str], fallback: str) -> str:
    text = (value or "").strip()
    m = _HHMM_RE.match(text)
    if not m:
        return fallback
    return f"{int(m.group(1)):02d}:{int(m.group(2)):02d}"


def parse_hhmm_minutes(value: Optional[str], fallback_min: int) -> int:
    text = (value or "").strip()
    m = _HHMM_RE.match(text)
    if not m:
        return fallback_min
    return int(m.group(1)) * 60 + int(m.group(2))


def is_within_keepalive_window(
    now_dt: datetime,
    window_start: str,
    window_end: str,
    tz_name: Optional[str] = None,
) -> bool:
    """Return True if local wall-clock time falls inside [window_start, window_end).

    Supports cross-midnight windows (e.g. 22:00-02:00) and equal start==end (24h active).
    """
    tz = resolve_keepalive_timezone(tz_name)
    utc_dt = now_dt if now_dt.tzinfo is not None else now_dt.replace(tzinfo=timezone.utc)
    local_dt = utc_dt.astimezone(tz)
    cur_min = local_dt.hour * 60 + local_dt.minute

    start_min = parse_hhmm_minutes(window_start, 14 * 60)
    end_min = parse_hhmm_minutes(window_end, 18 * 60)

    if start_min == end_min:
        return True
    if start_min < end_min:
        return start_min <= cur_min < end_min
    # Cross-midnight window (e.g. 22:00 -> 02:00)
    return cur_min >= start_min or cur_min < end_min


def local_date_str(now_dt: datetime, tz_name: Optional[str] = None) -> str:
    tz = resolve_keepalive_timezone(tz_name)
    utc_dt = now_dt if now_dt.tzinfo is not None else now_dt.replace(tzinfo=timezone.utc)
    return utc_dt.astimezone(tz).strftime("%Y-%m-%d")


def compute_next_keepalive_at(now_dt: datetime, interval_min: int) -> datetime:
    """Schedule next keepalive turn with organic jitter (0.85x ~ 1.35x)."""
    base_min = max(15, min(1440, int(interval_min or 120)))
    jitter_sec = random.uniform(base_min * 60.0 * 0.85, base_min * 60.0 * 1.35)
    return now_dt + timedelta(seconds=max(60.0, jitter_sec))


def is_keepalive_due(
    account: dict[str, Any],
    state: dict[str, Any],
    settings: dict[str, Any],
    now: Optional[datetime] = None,
) -> tuple[bool, str]:
    """Check whether an isolated account is eligible and due for a keepalive nurturing turn."""
    cfg = settings.get("quarantine_keepalive") or {}
    if not bool(cfg.get("enabled", False)):
        return False, "disabled"

    now_dt = now or utc_now()
    if now_dt.tzinfo is None:
        now_dt = now_dt.replace(tzinfo=timezone.utc)

    mode = str(state.get("mode") or "auto").strip().lower()
    if mode == "skip":
        return False, "mode_skip"

    acc_status = str(account.get("status") or "active").strip().lower()
    if acc_status in ("disabled", "deleted"):
        return False, "account_disabled"

    health = str(state.get("health_state") or "unknown").strip().lower()
    eligible_states = {"quarantined"}
    if bool(cfg.get("apply_to_minor_degraded", False)):
        eligible_states.add("minor_degraded")
    if health not in eligible_states:
        return False, "not_in_quarantine"

    if bool(cfg.get("only_oauth_openai", True)):
        plat = str(account.get("platform") or "").strip().lower()
        acc_type = str(account.get("type") or "").strip().lower()
        if not (plat == "openai" and acc_type == "oauth"):
            return False, "non_openai_oauth"

    # Never interfere when cooldown/minor retest is already due (let full retest run first!)
    if health == "quarantined":
        q_until = parse_iso(state.get("quarantine_until"))
        if q_until is not None and q_until <= now_dt:
            return False, "retest_due"
    elif health == "minor_degraded":
        m_retest = parse_iso(state.get("minor_retest_at"))
        if m_retest is not None and m_retest <= now_dt:
            return False, "minor_retest_due"

    tz_name = str(cfg.get("timezone") or "Asia/Shanghai")
    window_start = str(cfg.get("window_start") or "14:00")
    window_end = str(cfg.get("window_end") or "18:00")
    if not is_within_keepalive_window(now_dt, window_start, window_end, tz_name):
        return False, "outside_window"

    max_daily = max(1, min(12, int(cfg.get("max_daily_turns") or 2)))
    today_key = local_date_str(now_dt, tz_name)
    saved_date = str(state.get("keepalive_daily_date") or "")
    daily_count = int(state.get("keepalive_daily_count") or 0) if saved_date == today_key else 0
    if daily_count >= max_daily:
        return False, "daily_cap_reached"

    nxt = parse_iso(state.get("next_keepalive_at"))
    if nxt is not None:
        if nxt > now_dt:
            return False, "not_yet_due"
        return True, "due"

    last_ka = parse_iso(state.get("last_keepalive_at"))
    if last_ka is not None:
        interval_min = max(15, min(1440, int(cfg.get("interval_min") or 120)))
        if (now_dt - last_ka).total_seconds() < interval_min * 60 * 0.85:
            return False, "interval_not_elapsed"

    return True, "due"


def normalize_keepalive_history(raw: Any) -> list[dict[str, str]]:
    if not isinstance(raw, list):
        return []
    out: list[dict[str, str]] = []
    for item in raw:
        if not isinstance(item, dict):
            continue
        role = str(item.get("role") or "").strip().lower()
        text = str(item.get("text") or "").strip()
        if role in ("user", "assistant") and text:
            out.append({"role": role, "text": text[:500]})
    return out


def trim_keepalive_history(
    history: list[dict[str, str]],
    max_messages: int,
) -> list[dict[str, str]]:
    cap = max(0, min(48, int(max_messages)))
    if cap == 0:
        return []
    cleaned = normalize_keepalive_history(history)
    if len(cleaned) <= cap:
        return cleaned
    return cleaned[-cap:]


def pick_keepalive_prompt(
    configured_prompts: Optional[list[str]],
    history: Optional[list[dict[str, str]]] = None,
) -> str:
    prompts = [str(p).strip() for p in (configured_prompts or []) if isinstance(p, str) and str(p).strip()]
    if not prompts:
        prompts = list(DEFAULT_KEEPALIVE_PROMPTS)
    if len(prompts) == 1:
        return prompts[0]

    last_user: Optional[str] = None
    for item in reversed(history or []):
        if isinstance(item, dict) and item.get("role") == "user":
            last_user = str(item.get("text") or "").strip()
            break

    candidates = [p for p in prompts if p != last_user]
    return random.choice(candidates or prompts)


def build_keepalive_input_messages(
    history: Optional[list[dict[str, str]]],
    prompt: str,
) -> list[dict[str, Any]]:
    """Build official Codex Responses API multi-turn input messages array."""
    messages: list[dict[str, Any]] = []
    for item in normalize_keepalive_history(history):
        role = item["role"]
        content_type = "output_text" if role == "assistant" else "input_text"
        messages.append(
            {
                "type": "message",
                "role": role,
                "content": [{"type": content_type, "text": item["text"]}],
            }
        )
    messages.append(
        {
            "type": "message",
            "role": "user",
            "content": [{"type": "input_text", "text": prompt.strip() or "hello"}],
        }
    )
    return messages


def sanitize_keepalive_turn_state(value: Any) -> Optional[str]:
    if not isinstance(value, str):
        return None
    cleaned = value.strip()
    if not cleaned or "\r" in cleaned or "\n" in cleaned:
        return None
    return cleaned


def resolve_next_keepalive_turn_state(
    prev_session_id: Optional[str],
    next_session_id: Optional[str],
    prev_turn_state: Optional[str],
    captured_turn_state: Optional[str],
) -> Optional[str]:
    """Maintain x-codex-turn-state across turns of the same session; clear immediately on session rotation/reset."""
    next_sid = (next_session_id or "").strip()
    if not next_sid:
        return None
    prev_sid = (prev_session_id or "").strip()
    captured = sanitize_keepalive_turn_state(captured_turn_state)
    if not prev_sid or next_sid != prev_sid:
        # Fresh session or rotated/reset session: NEVER carry over stale turn_state from prior session!
        return captured
    if captured is not None:
        return captured
    return sanitize_keepalive_turn_state(prev_turn_state)
