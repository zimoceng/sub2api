from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Literal, Optional

from pydantic import BaseModel, ConfigDict, Field, field_validator


QuestionRunStatus = Literal[
    "normal",
    "degraded",
    "observe_degraded",
    "upstream_503",
    "rate_limited",
    "error",
    "skipped",
]

RunOverallStatus = Literal[
    "normal",
    "degraded",
    "upstream_503",
    "rate_limited",
    "error",
]

AccountHealthState = Literal[
    "unknown",
    "normal",
    "degraded",
    "upstream_503",
    "minor_degraded",
    "quarantined",
    "recovering",
    "manual_hold",
    "error",
]

MinorRetestStatus = Literal["waiting", "passed_stay"]
UnschedulableProbeMode = Literal["slow", "skip", "normal"]
PassiveDegradedAction = Literal["observe", "trigger_probe", "quarantine"]


class LoginRequest(BaseModel):
    email: Optional[str] = None
    password: Optional[str] = None
    api_key: Optional[str] = None


class SchedulableRequest(BaseModel):
    schedulable: bool


class QuarantineRequest(BaseModel):
    reason: Optional[str] = None
    cooldown_days: Optional[float] = Field(default=None, gt=0)


class MinorDegradeRequest(BaseModel):
    reason: Optional[str] = None
    retest_wait_min: Optional[int] = Field(default=None, ge=1, le=10080)


class ReleaseRequest(BaseModel):
    restore_groups: bool = True
    enable_schedulable: bool = True


class QuotaGuardReleaseRequest(BaseModel):
    enable_schedulable: bool = True


class AccountSettingsRequest(BaseModel):
    mode: Literal["auto", "manual", "skip"] = "auto"
    strategy_id: Optional[str] = None
    custom_model: Optional[str] = None
    notes_override: Optional[str] = None
    pro_baseline_at: Optional[str] = None
    pro_tier_override: Optional[str] = None


class BatchSettingsRequest(BaseModel):
    account_ids: list[int] = Field(default_factory=list)
    mode: Optional[Literal["auto", "manual", "skip"]] = None
    strategy_id: Optional[str] = None
    action: Optional[Literal["probe", "release", "quarantine", "minor_degrade"]] = None


class ProbeBatchRequest(BaseModel):
    account_ids: Optional[list[int]] = None
    all_enabled: bool = False


class ManualTestRequest(BaseModel):
    account_id: int
    question_ids: Optional[list[str]] = None
    custom_prompt: Optional[str] = None
    model_override: Optional[str] = None
    record_to_history: bool = False


class AdminKeyRequest(BaseModel):
    admin_api_key: str


class SchedulerToggleRequest(BaseModel):
    enabled: bool


class Upstream503SettingsUpdate(BaseModel):
    enabled: Optional[bool] = None
    consecutive_threshold: Optional[int] = Field(default=None, ge=1, le=20)
    retry_interval_min: Optional[int] = Field(default=None, ge=1, le=1440)
    retest_wait_min: Optional[int] = Field(default=None, ge=5, le=10080)
    retest_question_id: Optional[str] = Field(default=None, min_length=1, max_length=128)
    minor_group_mode: Optional[Literal["replace", "keep_and_add"]] = None
    disable_scheduling_while_waiting: Optional[bool] = None
    on_retest_pass: Optional[Literal["stay_in_minor", "restore_original"]] = None
    stay_schedulable: Optional[bool] = None
    stay_recheck_min: Optional[int] = Field(default=None, ge=10, le=1440)

    @field_validator("retest_question_id")
    @classmethod
    def _strip_retest_question_id(cls, value: Optional[str]) -> Optional[str]:
        if value is None:
            return None
        cleaned = value.strip()
        if not cleaned:
            raise ValueError("retest_question_id cannot be empty")
        return cleaned


class ProUpgradeSettingsUpdate(BaseModel):
    enabled: Optional[bool] = None
    required_days: Optional[int] = Field(default=None, ge=1, le=90)
    pro500_required_days: Optional[int] = Field(default=None, ge=1, le=90)
    timezone: Optional[str] = Field(default=None, min_length=1, max_length=64)
    day_calc_mode: Optional[Literal["calendar_days", "exact_hours"]] = None
    reset_on_degraded: Optional[bool] = None
    reset_on_502: Optional[bool] = None
    reset_on_503: Optional[bool] = None
    include_sub2api_ops_502: Optional[bool] = None

    @field_validator("timezone")
    @classmethod
    def _strip_timezone(cls, value: Optional[str]) -> Optional[str]:
        if value is None:
            return None
        cleaned = value.strip()
        if not cleaned:
            raise ValueError("timezone cannot be empty")
        return cleaned


def _validate_positive_int_id_list(value: Any, field_name: str) -> Optional[list[int]]:
    if value is None:
        return None
    if not isinstance(value, list):
        raise ValueError(f"{field_name} must be a list of positive integers")
    deduped: list[int] = []
    for item in value:
        if isinstance(item, bool):
            raise ValueError(f"{field_name} must contain positive integers")
        if isinstance(item, float) and not item.is_integer():
            raise ValueError(f"{field_name} must contain positive integers")
        try:
            pid = int(item)
        except (TypeError, ValueError) as exc:
            raise ValueError(f"{field_name} must contain positive integers") from exc
        if pid <= 0:
            raise ValueError(f"{field_name} must contain positive integers")
        if pid not in deduped:
            deduped.append(pid)
    return deduped


class IsolationProxySettingsUpdate(BaseModel):
    enabled: Optional[bool] = None
    apply_on_minor_degraded: Optional[bool] = None
    apply_on_quarantine: Optional[bool] = None
    isolation_proxy_ids: Optional[list[int]] = None
    restore_original_on_release: Optional[bool] = None
    recovery_proxy_ids: Optional[list[int]] = None
    recovery_max_accounts_per_proxy: Optional[int] = Field(default=None, ge=1, le=20)

    @field_validator("isolation_proxy_ids", mode="before")
    @classmethod
    def _validate_isolation_proxy_ids(cls, value: Any) -> Optional[list[int]]:
        return _validate_positive_int_id_list(value, "isolation_proxy_ids")

    @field_validator("recovery_proxy_ids", mode="before")
    @classmethod
    def _validate_recovery_proxy_ids(cls, value: Any) -> Optional[list[int]]:
        return _validate_positive_int_id_list(value, "recovery_proxy_ids")

    @field_validator("recovery_max_accounts_per_proxy", mode="before")
    @classmethod
    def _validate_recovery_max_accounts_per_proxy(cls, value: Any) -> Optional[int]:
        if value is None:
            return None
        if isinstance(value, bool):
            raise ValueError("recovery_max_accounts_per_proxy must be an integer between 1 and 20")
        if isinstance(value, float) and not value.is_integer():
            raise ValueError("recovery_max_accounts_per_proxy must be an integer between 1 and 20")
        try:
            num = int(value)
        except (TypeError, ValueError) as exc:
            raise ValueError("recovery_max_accounts_per_proxy must be an integer between 1 and 20") from exc
        if 1 <= num <= 20:
            return num
        raise ValueError("recovery_max_accounts_per_proxy must be between 1 and 20")


class QuotaGuardSettingsUpdate(BaseModel):
    enabled: Optional[bool] = None
    poll_interval_sec: Optional[int] = Field(default=None, ge=10, le=300)
    max_5h_percent: Optional[int] = None
    max_7d_percent: Optional[int] = None
    resume_buffer_sec: Optional[int] = Field(default=None, ge=0, le=1800)
    resume_below_5h_percent: Optional[int] = Field(default=None, ge=0, le=95)
    resume_below_7d_percent: Optional[int] = Field(default=None, ge=0, le=95)
    skip_probes_while_cooling: Optional[bool] = None
    only_oauth_openai: Optional[bool] = None
    exclude_account_ids: Optional[list[int]] = None
    high_usage_probe_skip_enabled: Optional[bool] = None
    high_usage_skip_5h_percent: Optional[int] = None
    high_usage_skip_7d_percent: Optional[int] = None
    high_usage_skip_keepalive: Optional[bool] = None
    high_usage_defer_retest: Optional[bool] = None

    @field_validator("max_5h_percent", "max_7d_percent", mode="before")
    @classmethod
    def _validate_threshold_percent(cls, value: Any) -> Optional[int]:
        if value is None:
            return None
        if isinstance(value, bool):
            raise ValueError("threshold percent must be 0 or an integer between 50 and 99")
        if isinstance(value, float) and not value.is_integer():
            raise ValueError("threshold percent must be 0 or an integer between 50 and 99")
        try:
            num = int(value)
        except (TypeError, ValueError) as exc:
            raise ValueError("threshold percent must be 0 or an integer between 50 and 99") from exc
        if num == 0 or (50 <= num <= 99):
            return num
        raise ValueError("threshold percent must be 0 (disabled) or between 50 and 99")

    @field_validator("high_usage_skip_5h_percent", "high_usage_skip_7d_percent", mode="before")
    @classmethod
    def _validate_high_usage_skip_percent(cls, value: Any) -> Optional[int]:
        if value is None:
            return None
        if isinstance(value, bool):
            raise ValueError("high usage skip percent must be 0 or an integer between 50 and 100")
        if isinstance(value, float) and not value.is_integer():
            raise ValueError("high usage skip percent must be 0 or an integer between 50 and 100")
        try:
            num = int(value)
        except (TypeError, ValueError) as exc:
            raise ValueError("high usage skip percent must be 0 or an integer between 50 and 100") from exc
        if num == 0 or (50 <= num <= 100):
            return num
        raise ValueError("high usage skip percent must be 0 (disabled) or between 50 and 100")

    @field_validator("exclude_account_ids", mode="before")
    @classmethod
    def _validate_exclude_account_ids(cls, value: Any) -> Optional[list[int]]:
        return _validate_positive_int_id_list(value, "exclude_account_ids")


class PassiveDegradedSettingsUpdate(BaseModel):
    enabled: Optional[bool] = None
    detect_on_probes: Optional[bool] = None
    detect_on_keepalive: Optional[bool] = None
    action: Optional[PassiveDegradedAction] = None
    consecutive_threshold: Optional[int] = Field(default=None, ge=1, le=10)
    probe_cooldown_min: Optional[int] = Field(default=None, ge=1, le=1440)
    ingest_token: Optional[str] = Field(default=None, max_length=256)
    clear_ingest_token: Optional[bool] = None

    @field_validator("action", mode="before")
    @classmethod
    def _validate_action(cls, value: Any) -> Optional[str]:
        if value is None:
            return None
        if not isinstance(value, str):
            raise ValueError("action must be one of: observe, trigger_probe, quarantine")
        cleaned = value.strip().lower()
        if cleaned not in ("observe", "trigger_probe", "quarantine"):
            raise ValueError("action must be one of: observe, trigger_probe, quarantine")
        return cleaned

    @field_validator("ingest_token")
    @classmethod
    def _strip_ingest_token(cls, value: Optional[str]) -> Optional[str]:
        if value is None:
            return None
        return value.strip()


class QuarantineKeepaliveSettingsUpdate(BaseModel):
    enabled: Optional[bool] = None
    only_oauth_openai: Optional[bool] = None
    apply_to_minor_degraded: Optional[bool] = None
    window_start: Optional[str] = None
    window_end: Optional[str] = None
    timezone: Optional[str] = Field(default=None, min_length=1, max_length=64)
    interval_min: Optional[int] = Field(default=None, ge=15, le=1440)
    max_daily_turns: Optional[int] = Field(default=None, ge=1, le=12)
    max_history_messages: Optional[int] = Field(default=None, ge=0, le=48)
    prompts: Optional[list[str]] = None
    model_override: Optional[str] = Field(default=None, max_length=128)
    reasoning_effort: Optional[Literal["", "minimal", "low", "medium", "high"]] = None
    timeout_seconds: Optional[int] = Field(default=None, ge=10, le=180)

    @field_validator("window_start", "window_end", mode="before")
    @classmethod
    def _validate_hhmm(cls, value: Any) -> Optional[str]:
        if value is None:
            return None
        if not isinstance(value, str):
            raise ValueError("window time must be HH:MM")
        text = value.strip()
        parts = text.split(":")
        if len(parts) != 2 or not (parts[0].isdigit() and parts[1].isdigit()):
            raise ValueError("window time must be HH:MM (00:00 - 23:59)")
        hour, minute = int(parts[0]), int(parts[1])
        if not (0 <= hour <= 23 and 0 <= minute <= 59):
            raise ValueError("window time must be HH:MM (00:00 - 23:59)")
        return f"{hour:02d}:{minute:02d}"

    @field_validator("timezone")
    @classmethod
    def _strip_keepalive_timezone(cls, value: Optional[str]) -> Optional[str]:
        if value is None:
            return None
        cleaned = value.strip()
        if not cleaned:
            raise ValueError("timezone cannot be empty")
        return cleaned

    @field_validator("prompts", mode="before")
    @classmethod
    def _validate_prompts(cls, value: Any) -> Optional[list[str]]:
        if value is None:
            return None
        if not isinstance(value, list):
            raise ValueError("prompts must be a list of strings")
        cleaned: list[str] = []
        for item in value:
            if not isinstance(item, str):
                continue
            s = item.strip()
            if s:
                cleaned.append(s[:200])
            if len(cleaned) >= 20:
                break
        if not cleaned:
            raise ValueError("prompts must contain at least one non-empty prompt")
        return cleaned

    @field_validator("model_override")
    @classmethod
    def _strip_model_override(cls, value: Optional[str]) -> Optional[str]:
        if value is None:
            return None
        return value.strip()


class CodexPassiveSignalIngestRequest(BaseModel):
    account_id: int = Field(..., gt=0)
    model: str = Field(..., min_length=1, max_length=128)
    response_headers: Optional[dict[str, str]] = None
    observed_top_p: Optional[float] = None
    response_model: Optional[str] = Field(default=None, max_length=128)
    request_specified_top_p: bool = False
    transport: Optional[str] = Field(default=None, max_length=32)
    safety_buffering_enabled: Optional[bool] = None
    safety_buffering_faster_model: Optional[str] = Field(default=None, max_length=128)
    has_upstream_http_headers: Optional[bool] = None
    request_id: Optional[str] = Field(default=None, max_length=128)
    source: Literal["gateway", "probe", "keepalive"] = "gateway"


class KeepaliveTriggerRequest(BaseModel):
    prompt: Optional[str] = Field(default=None, max_length=200)
    force: bool = False


class AutoScheduleSettingsUpdate(BaseModel):
    model_config = ConfigDict(extra="allow")

    unschedulable_probe_mode: Optional[UnschedulableProbeMode] = None
    unschedulable_interval_min: Optional[int] = None

    @field_validator("unschedulable_probe_mode", mode="before")
    @classmethod
    def _validate_unschedulable_probe_mode(cls, value: Any) -> Optional[str]:
        if value is None:
            return None
        if not isinstance(value, str):
            raise ValueError("unschedulable_probe_mode must be one of: slow, skip, normal")
        cleaned = value.strip().lower()
        if cleaned not in ("slow", "skip", "normal"):
            raise ValueError("unschedulable_probe_mode must be one of: slow, skip, normal")
        return cleaned

    @field_validator("unschedulable_interval_min", mode="before")
    @classmethod
    def _validate_unschedulable_interval_min(cls, value: Any) -> Optional[int]:
        if value is None:
            return None
        if isinstance(value, bool):
            raise ValueError("unschedulable_interval_min must be an integer between 60 and 2880")
        if isinstance(value, float) and not value.is_integer():
            raise ValueError("unschedulable_interval_min must be an integer between 60 and 2880")
        try:
            num = int(value)
        except (TypeError, ValueError) as exc:
            raise ValueError("unschedulable_interval_min must be an integer between 60 and 2880") from exc
        if 60 <= num <= 2880:
            return num
        raise ValueError("unschedulable_interval_min must be between 60 and 2880 minutes")


class SettingsUpdateRequest(BaseModel):
    channel_policies: Optional[list[dict[str, Any]]] = None
    strategies: Optional[list[dict[str, Any]]] = None
    questions: Optional[list[dict[str, Any]]] = None
    naming: Optional[dict[str, Any]] = None
    request_config: Optional[dict[str, Any]] = None
    auto_schedule: Optional[AutoScheduleSettingsUpdate] = None
    upstream_503: Optional[Upstream503SettingsUpdate] = None
    pro_upgrade: Optional[ProUpgradeSettingsUpdate] = None
    isolation_proxy: Optional[IsolationProxySettingsUpdate] = None
    quota_guard: Optional[QuotaGuardSettingsUpdate] = None
    passive_degraded: Optional[PassiveDegradedSettingsUpdate] = None
    quarantine_keepalive: Optional[QuarantineKeepaliveSettingsUpdate] = None


@dataclass
class AdminPrincipal:
    auth_type: Literal["jwt", "api_key"]
    user: dict[str, Any]


@dataclass
class JudgeOutcome:
    status: str  # normal | degraded | observe_degraded
    extracted_answer: str
    reason: str

    @property
    def judge_detail(self) -> str:
        return self.reason


@dataclass
class ProbeQuestionResult:
    question_id: str
    question_name: str
    question_role: str
    prompt: str
    model_used: str
    proxy_used: str
    status: QuestionRunStatus | str  # normal | degraded | observe_degraded | upstream_503 | rate_limited | error | skipped
    http_status: Optional[int] = None
    latency_ms: int = 0
    raw_answer: str = ""
    extracted_answer: str = ""
    reason: str = ""
    error_detail: str = ""
    created_at: str = ""
    passive_signal: Optional[dict[str, Any]] = None

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "question_id": self.question_id,
            "question_name": self.question_name,
            "question_role": self.question_role,
            "prompt": self.prompt,
            "model_used": self.model_used,
            "proxy_used": self.proxy_used,
            "status": self.status,
            "http_status": self.http_status,
            "latency_ms": self.latency_ms,
            "raw_answer": self.raw_answer,
            "extracted_answer": self.extracted_answer,
            "reason": self.reason,
            "error_detail": self.error_detail,
            "created_at": self.created_at,
        }
        if self.passive_signal is not None:
            out["passive_signal"] = self.passive_signal
        return out


@dataclass
class KeepaliveTurnResult:
    account_id: int
    ok: bool
    status: str  # ok | skipped_high_usage | rate_limited | error
    model_used: str = ""
    proxy_used: str = ""
    prompt: str = ""
    reply_text: str = ""
    http_status: Optional[int] = None
    latency_ms: int = 0
    error_detail: str = ""
    session_id: str = ""
    turn_state: str = ""
    passive_signal: Optional[dict[str, Any]] = None
    created_at: str = ""

    def to_dict(self) -> dict[str, Any]:
        return {
            "account_id": self.account_id,
            "ok": self.ok,
            "status": self.status,
            "model_used": self.model_used,
            "proxy_used": self.proxy_used,
            "prompt": self.prompt,
            "reply_text": self.reply_text,
            "http_status": self.http_status,
            "latency_ms": self.latency_ms,
            "error_detail": self.error_detail,
            "session_id": self.session_id,
            "turn_state": self.turn_state,
            "passive_signal": self.passive_signal,
            "created_at": self.created_at,
        }


@dataclass
class ProbeRunSummary:
    run_id: Optional[int]
    account_id: int
    account_name: str
    trigger_type: str
    strategy_id: str
    overall_status: RunOverallStatus | str
    passed_count: int
    total_count: int
    degraded_reason: str
    created_at: str
    results: list[ProbeQuestionResult] = field(default_factory=list)
    health_state: AccountHealthState | str = "unknown"

    def to_dict(self) -> dict[str, Any]:
        return {
            "run_id": self.run_id,
            "account_id": self.account_id,
            "account_name": self.account_name,
            "trigger_type": self.trigger_type,
            "strategy_id": self.strategy_id,
            "overall_status": self.overall_status,
            "passed_count": self.passed_count,
            "total_count": self.total_count,
            "degraded_reason": self.degraded_reason,
            "health_state": self.health_state,
            "created_at": self.created_at,
            "results": [r.to_dict() for r in self.results],
        }
