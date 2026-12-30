from __future__ import annotations

import re
from datetime import datetime, timedelta, timezone
from typing import Any, Optional
from zoneinfo import ZoneInfo

try:
    HKT_TZ: timezone | ZoneInfo = ZoneInfo("Asia/Hong_Kong")
except Exception:
    HKT_TZ = timezone(timedelta(hours=8))

_DATE_ONLY_RE = re.compile(r"^\d{4}-\d{2}-\d{2}$")
_LOCAL_DATETIME_RE = re.compile(r"^\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}(?::\d{2})?$")
_ISO_DATETIME_RE = re.compile(
    r"^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:[Zz]|[+-]\d{2}:?\d{2})$"
)

_BLOCKED_HEALTH_STATES = frozenset({"quarantined", "minor_degraded", "degraded", "manual_hold"})
_PRO500_PLAN_TYPES = frozenset(
    {"promax", "pro500", "pro_500", "pro-500", "pro_max", "pro-max", "pro20x", "pro_20x", "pro-20x"}
)
_PRO200_PLAN_TYPES = frozenset(
    {"pro", "pro200", "pro_200", "pro-200", "pro5x", "pro_5x", "pro-5x"}
)
_PRO100_PLAN_TYPES = frozenset(
    {"prolite", "pro_lite", "pro-lite", "pro100", "pro_100", "pro-100"}
)
VALID_PRO_TIERS = frozenset({"plus", "pro100", "pro200", "pro500"})
_EMAIL_IN_NAME_RE = re.compile(r"[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}")
_PRO_NAME_TOKEN_RE = re.compile(
    r"(?<![A-Za-z0-9])("
    r"pro[-_]?500|pro[-_]?max|pro[-_]?20x"
    r"|pro[-_]?200|pro[-_]?5x"
    r"|pro[-_]?100|pro[-_]?lite"
    r"|pro"
    r")(?![A-Za-z0-9])",
    re.IGNORECASE,
)
_RESET_REASON_PRIORITY = {
    "降智": 4,
    "探测 502": 3,
    "生产上游 502": 2,
    "上游 503": 1,
}


def resolve_timezone(tz_name: Optional[str] = None) -> timezone | ZoneInfo:
    name = (tz_name or "").strip()
    if not name or name == "Asia/Hong_Kong":
        return HKT_TZ
    try:
        return ZoneInfo(name)
    except Exception:
        return HKT_TZ


def parse_hkt_datetime(
    raw: Optional[str | datetime],
    tz: timezone | ZoneInfo = HKT_TZ,
) -> Optional[datetime]:
    """Parse YYYY-MM-DD, YYYY-MM-DD HH:MM[:SS], or ISO-8601 into HKT (or given tz)."""
    if raw is None:
        return None
    if isinstance(raw, datetime):
        return raw.astimezone(tz) if raw.tzinfo is not None else raw.replace(tzinfo=tz)
    text = str(raw).strip()
    if not text:
        return None
    if _DATE_ONLY_RE.match(text):
        try:
            return datetime.strptime(text, "%Y-%m-%d").replace(tzinfo=tz)
        except ValueError:
            return None
    iso_text = text[:-1] + "+00:00" if text[-1:] in ("Z", "z") else text
    try:
        dt = datetime.fromisoformat(iso_text)
    except ValueError:
        return None
    if dt.tzinfo is None:
        return dt.replace(tzinfo=tz)
    return dt.astimezone(tz)


def normalize_pro_baseline_input(raw: Optional[str]) -> Optional[str]:
    """Validate and normalize manual pro_baseline_at input for DB storage."""
    if raw is None:
        return None
    if not isinstance(raw, str):
        raise ValueError("pro_baseline_at must be a string or null")
    text = raw.strip()
    if not text:
        return None
    if _DATE_ONLY_RE.match(text):
        dt = datetime.strptime(text, "%Y-%m-%d")
        return dt.strftime("%Y-%m-%d")
    if _LOCAL_DATETIME_RE.match(text):
        dt = datetime.fromisoformat(text)
        return dt.strftime("%Y-%m-%d %H:%M")
    if _ISO_DATETIME_RE.match(text):
        iso_text = text[:-1] + "+00:00" if text[-1:] in ("Z", "z") else text
        dt = datetime.fromisoformat(iso_text).astimezone(HKT_TZ)
        return dt.strftime("%Y-%m-%d %H:%M")
    raise ValueError(
        f"Invalid pro_baseline_at format: {raw!r}. Expected YYYY-MM-DD, YYYY-MM-DD HH:MM, or ISO-8601."
    )


def normalize_pro_tier_override(raw: Optional[str]) -> Optional[str]:
    """Validate and normalize manual pro_tier_override input for DB storage."""
    if raw is None:
        return None
    if not isinstance(raw, str):
        raise ValueError("pro_tier_override must be one of: auto, plus, pro100, pro200, pro500")
    cleaned = raw.strip().lower()
    if not cleaned or cleaned == "auto":
        return None
    if cleaned in VALID_PRO_TIERS:
        return cleaned
    raise ValueError(
        f"Invalid pro_tier_override: {raw!r}. Expected one of: auto, plus, pro100, pro200, pro500."
    )


def _extract_explicit_plan_type(account: dict[str, Any]) -> str:
    extra = account.get("extra") if isinstance(account.get("extra"), dict) else {}
    creds = account.get("credentials") if isinstance(account.get("credentials"), dict) else {}
    for candidate in (
        extra.get("plan_type"),
        extra.get("chatgpt_plan_type"),
        extra.get("subscription_plan"),
        extra.get("plan"),
        creds.get("plan_type"),
        account.get("chatgpt_plan_type"),
        account.get("plan_type"),
    ):
        if candidate and isinstance(candidate, str) and candidate.strip():
            return candidate.strip().lower()
    return ""


def _detect_tier_from_account_name(account_name: Any) -> Optional[str]:
    text = str(account_name or "").strip()
    if not text:
        return None
    sanitized = _EMAIL_IN_NAME_RE.sub(" ", text)
    tokens = {m.group(1).lower() for m in _PRO_NAME_TOKEN_RE.finditer(sanitized)}
    if not tokens:
        return None
    if any(tok in _PRO500_PLAN_TYPES for tok in tokens):
        return "pro500"
    if any(tok in _PRO200_PLAN_TYPES for tok in tokens):
        return "pro200"
    if any(tok in _PRO100_PLAN_TYPES for tok in tokens):
        return "pro100"
    return None


def detect_account_auto_tier(account: dict[str, Any]) -> str:
    """Auto-detect account subscription tier (pro500 -> pro200 -> pro100 -> plus)."""
    platform = str(account.get("platform") or "").strip().lower()
    acc_type = str(account.get("type") or "").strip().lower()
    if platform != "openai" or acc_type != "oauth":
        return "other"
    plan_type = _extract_explicit_plan_type(account)
    if plan_type:
        if plan_type in _PRO500_PLAN_TYPES:
            return "pro500"
        if plan_type in _PRO200_PLAN_TYPES:
            return "pro200"
        if plan_type in _PRO100_PLAN_TYPES:
            return "pro100"
        return "plus"
    name_tier = _detect_tier_from_account_name(account.get("name"))
    if name_tier is not None:
        return name_tier
    return "plus"


def resolve_account_tier(
    account: dict[str, Any],
    state: Optional[dict[str, Any]] = None,
) -> tuple[str, str]:
    """Resolve effective account tier and source: (current_tier, 'override' | 'auto')."""
    auto_tier = detect_account_auto_tier(account)
    if auto_tier == "other":
        return ("other", "auto")
    st = state if isinstance(state, dict) else {}
    raw_override = st.get("pro_tier_override")
    if isinstance(raw_override, str):
        cleaned = raw_override.strip().lower()
        if cleaned in VALID_PRO_TIERS:
            return (cleaned, "override")
    return (auto_tier, "auto")


def compute_pro_upgrade_status(
    account: dict[str, Any],
    state: dict[str, Any],
    probe_signals: Optional[dict[str, Any]],
    ops_502: Optional[dict[str, Any]],
    settings: dict[str, Any],
    now: Optional[datetime] = None,
) -> dict[str, Any]:
    """Compute staged Pro upgrade eligibility (Plus / Pro100 -> Pro200 -> Pro500) for a single account."""
    st = state if isinstance(state, dict) else {}
    pro_cfg = settings.get("pro_upgrade") if isinstance(settings.get("pro_upgrade"), dict) else {}
    enabled = bool(pro_cfg.get("enabled", True))
    try:
        required_days_plus = max(1, min(90, int(pro_cfg.get("required_days", 8))))
    except (TypeError, ValueError):
        required_days_plus = 8
    raw_pro500_days = pro_cfg.get("pro500_required_days")
    if raw_pro500_days is None:
        required_days_pro500 = required_days_plus
    else:
        try:
            required_days_pro500 = max(1, min(90, int(raw_pro500_days)))
        except (TypeError, ValueError):
            required_days_pro500 = required_days_plus

    tz_name = str(pro_cfg.get("timezone") or "Asia/Hong_Kong").strip() or "Asia/Hong_Kong"
    tz = resolve_timezone(tz_name)
    day_calc_mode = str(pro_cfg.get("day_calc_mode") or "calendar_days").strip()
    if day_calc_mode not in ("calendar_days", "exact_hours"):
        day_calc_mode = "calendar_days"
    reset_on_degraded = bool(pro_cfg.get("reset_on_degraded", True))
    reset_on_502 = bool(pro_cfg.get("reset_on_502", True))
    reset_on_503 = bool(pro_cfg.get("reset_on_503", False))
    include_sub2api_ops_502 = bool(pro_cfg.get("include_sub2api_ops_502", True))

    signals = probe_signals if isinstance(probe_signals, dict) else {}
    ops502 = ops_502 if isinstance(ops_502, dict) else {}
    count_503_total = int(signals.get("count_503") or 0)

    current_tier, tier_source = resolve_account_tier(account, st)
    if current_tier == "plus":
        target_tier: Optional[str] = "pro200"
        stage_required_days = required_days_plus
    elif current_tier == "pro100":
        target_tier = "pro200"
        stage_required_days = required_days_plus
    elif current_tier == "pro200":
        target_tier = "pro500"
        stage_required_days = required_days_pro500
    elif current_tier == "pro500":
        target_tier = None
        stage_required_days = required_days_pro500
    else:
        target_tier = None
        stage_required_days = required_days_plus

    def _base_payload(
        *,
        status: str,
        payload_target_tier: Optional[str] = target_tier,
        clean_days: int = 0,
        clean_hours: float = 0.0,
        remaining_days: int = stage_required_days,
        is_custom_baseline: bool = False,
        baseline_at_hkt: Optional[str] = None,
        clean_since_hkt: Optional[str] = None,
        eligible_date_hkt: Optional[str] = None,
        eligible_at_hkt: Optional[str] = None,
        last_reset_reason: Optional[str] = None,
        last_reset_at_hkt: Optional[str] = None,
        has_503_warning: bool = False,
    ) -> dict[str, Any]:
        return {
            "enabled": enabled,
            "status": status,
            "current_tier": current_tier,
            "target_tier": payload_target_tier,
            "tier_source": tier_source,
            "clean_days": clean_days,
            "clean_hours": round(clean_hours, 1),
            "required_days": stage_required_days,
            "remaining_days": remaining_days,
            "day_calc_mode": day_calc_mode,
            "timezone": tz_name,
            "is_custom_baseline": is_custom_baseline,
            "baseline_at_hkt": baseline_at_hkt,
            "clean_since_hkt": clean_since_hkt,
            "eligible_date_hkt": eligible_date_hkt,
            "eligible_at_hkt": eligible_at_hkt,
            "last_reset_reason": last_reset_reason,
            "last_reset_at_hkt": last_reset_at_hkt,
            "has_503_warning": has_503_warning,
            "count_503": count_503_total,
        }

    if not enabled:
        return _base_payload(status="not_applicable", payload_target_tier=None)

    if current_tier == "other":
        return _base_payload(status="not_applicable", payload_target_tier=None)

    if current_tier == "pro500":
        return _base_payload(
            status="already_pro",
            payload_target_tier=None,
            clean_days=0,
            clean_hours=0.0,
            remaining_days=0,
        )

    if now is None:
        now_hkt = datetime.now(timezone.utc).astimezone(tz)
    elif now.tzinfo is None:
        now_hkt = now.replace(tzinfo=timezone.utc).astimezone(tz)
    else:
        now_hkt = now.astimezone(tz)

    # Priority 1: Manual HKT baseline
    custom_baseline_raw = st.get("pro_baseline_at")
    baseline_hkt = parse_hkt_datetime(custom_baseline_raw, tz=tz)
    is_custom_baseline = baseline_hkt is not None
    # Priority 2 (Pro100 & Pro200): Recorded tier transition timestamp
    if baseline_hkt is None and current_tier in ("pro100", "pro200"):
        baseline_hkt = parse_hkt_datetime(st.get("pro_tier_changed_at"), tz=tz)
    # Priority 3: Account created_at
    if baseline_hkt is None:
        baseline_hkt = parse_hkt_datetime(account.get("created_at"), tz=tz)

    # Collect enabled disqualifying events on or after baseline_hkt
    candidates: list[tuple[datetime, str]] = []
    if reset_on_degraded:
        dt_deg = parse_hkt_datetime(signals.get("last_degraded_at"), tz=tz)
        if dt_deg is not None:
            candidates.append((dt_deg, "降智"))
    if reset_on_502:
        dt_probe_502 = parse_hkt_datetime(signals.get("last_probe_502_at"), tz=tz)
        if dt_probe_502 is not None:
            candidates.append((dt_probe_502, "探测 502"))
        if include_sub2api_ops_502:
            dt_ops_502 = parse_hkt_datetime(ops502.get("last_at"), tz=tz)
            if dt_ops_502 is not None:
                candidates.append((dt_ops_502, "生产上游 502"))
    if reset_on_503:
        dt_503 = parse_hkt_datetime(signals.get("last_503_at"), tz=tz)
        if dt_503 is not None:
            candidates.append((dt_503, "上游 503"))

    reset_events = [
        (evt_dt, reason)
        for evt_dt, reason in candidates
        if baseline_hkt is None or evt_dt >= baseline_hkt
    ]

    last_reset_at_hkt: Optional[datetime] = None
    last_reset_reason: Optional[str] = None
    if reset_events:
        last_reset_at_hkt, last_reset_reason = max(
            reset_events,
            key=lambda item: (item[0], _RESET_REASON_PRIORITY.get(item[1], 0)),
        )

    clean_since_hkt: Optional[datetime] = None
    if baseline_hkt is not None:
        clean_since_hkt = max(baseline_hkt, last_reset_at_hkt) if last_reset_at_hkt is not None else baseline_hkt

    clean_hours = 0.0
    clean_days = 0
    eligible_date_hkt: Optional[str] = None
    eligible_at_hkt: Optional[str] = None
    if clean_since_hkt is not None:
        clean_hours = max(0.0, (now_hkt - clean_since_hkt).total_seconds() / 3600.0)
        if day_calc_mode == "exact_hours":
            clean_days = int(clean_hours // 24)
            eligible_dt = clean_since_hkt + timedelta(days=stage_required_days)
            eligible_date_hkt = eligible_dt.strftime("%Y-%m-%d")
            eligible_at_hkt = eligible_dt.strftime("%Y-%m-%d %H:%M HKT")
        else:
            clean_days = max(0, (now_hkt.date() - clean_since_hkt.date()).days)
            eligible_date = clean_since_hkt.date() + timedelta(days=stage_required_days)
            eligible_date_hkt = eligible_date.strftime("%Y-%m-%d")
            eligible_at_hkt = f"{eligible_date_hkt} 00:00 HKT"

    remaining_days = max(0, stage_required_days - clean_days)
    health_state = str(st.get("health_state") or "unknown").strip().lower()
    if health_state in _BLOCKED_HEALTH_STATES:
        status = "blocked"
    elif clean_since_hkt is not None and clean_days >= stage_required_days:
        status = "eligible"
    else:
        status = "tracking"

    last_503_hkt = parse_hkt_datetime(signals.get("last_503_at"), tz=tz)
    has_503_warning = bool(
        last_503_hkt is not None and (clean_since_hkt is None or last_503_hkt >= clean_since_hkt)
    )

    return _base_payload(
        status=status,
        clean_days=clean_days,
        clean_hours=clean_hours,
        remaining_days=remaining_days,
        is_custom_baseline=is_custom_baseline,
        baseline_at_hkt=baseline_hkt.strftime("%Y-%m-%d %H:%M") if baseline_hkt else None,
        clean_since_hkt=clean_since_hkt.strftime("%Y-%m-%d %H:%M") if clean_since_hkt else None,
        eligible_date_hkt=eligible_date_hkt,
        eligible_at_hkt=eligible_at_hkt,
        last_reset_reason=last_reset_reason,
        last_reset_at_hkt=last_reset_at_hkt.strftime("%Y-%m-%d %H:%M") if last_reset_at_hkt else None,
        has_503_warning=has_503_warning,
    )
