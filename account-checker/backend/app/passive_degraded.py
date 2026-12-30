from __future__ import annotations

import json
import math
import re
from typing import Any, Mapping, Optional

TOP_P_EPSILON = 0.001

_MODEL_TOKEN_SPLIT_RE = re.compile(r"[-_./]+")
_EXCLUDED_MODEL_TOKENS = frozenset(
    {
        "luna",
        "image",
        "dall",
        "mini",
        "nano",
        "spark",
        "audio",
        "realtime",
        "transcribe",
        "tts",
        "whisper",
        "embedding",
    }
)
_UPSTREAM_HTTP_HEADER_NAMES = frozenset(
    {
        "openai-processing-ms",
        "openai-organization",
        "x-oai-request-id",
        "x-envoy-upstream-service-time",
        "x-codex-plan-type",
        "x-codex-turn-state",
    }
)
_UPSTREAM_HTTP_HEADER_PREFIXES = (
    "x-codex-primary-",
    "x-codex-secondary-",
    "x-codex-credits-",
)
_RESPONSE_EVENT_TYPES = frozenset(
    {
        "response.created",
        "response.completed",
        "response.in_progress",
        "response.done",
        "response",
    }
)


def classify_codex_model(model: Optional[str]) -> str:
    """Classify an upstream Codex model into passive detection sensitivity.

    Returns one of: ``"astra"``, ``"sol"``, or ``"not_applicable"``.
    Mirrors vm2api's zero-false-positive model classification rules.
    """
    trimmed = (model or "").strip().lower()
    if not trimmed:
        return "not_applicable"

    if trimmed.startswith("openai/"):
        trimmed = trimmed[len("openai/") :]
    if ":" in trimmed:
        trimmed = trimmed.split(":", 1)[0]
    if trimmed.endswith("-fast"):
        trimmed = trimmed[: -len("-fast")]

    tokens = {seg for seg in _MODEL_TOKEN_SPLIT_RE.split(trimmed) if seg}
    if tokens & _EXCLUDED_MODEL_TOKENS:
        return "not_applicable"
    if "astra" in tokens:
        return "astra"
    if "sol" in tokens:
        return "sol"
    return "not_applicable"


def _normalize_headers(headers: Optional[Mapping[str, Any]]) -> dict[str, str]:
    if not headers:
        return {}
    out: dict[str, str] = {}
    for k, v in headers.items():
        if k is None or v is None:
            continue
        key = str(k).strip().lower()
        val = str(v).strip()
        if key and val:
            out[key] = val
    return out


def _parse_header_bool(raw: Optional[str]) -> Optional[bool]:
    if raw is None:
        return None
    low = raw.strip().lower()
    if low in ("true", "1", "yes"):
        return True
    if low in ("false", "0", "no"):
        return False
    return None


def _parse_tap_turn_timing_transport(headers: dict[str, str]) -> Optional[tuple[str, str]]:
    raw = headers.get("x-tap-turn-timing")
    if not raw:
        return None
    try:
        parsed = json.loads(raw)
    except ValueError:
        return None
    if not isinstance(parsed, dict):
        return None
    transport_raw = str(parsed.get("transport") or "").strip().lower()
    if transport_raw == "websocket" or transport_raw.startswith("ws"):
        ws_reused = parsed.get("ws_reused")
        if ws_reused is True:
            label = "ws-reused"
        elif ws_reused is False:
            label = "ws-new"
        else:
            label = "ws"
        return "ws", label
    if transport_raw.startswith("http"):
        return "http", "http"
    return None


def extract_codex_header_signals(headers: Optional[Mapping[str, Any]]) -> dict[str, Any]:
    """Extract upstream HTTP/WS transport and safety-buffering signals from response headers."""
    norm = _normalize_headers(headers)
    raw_transport = norm.get("x-codex-transport") or norm.get("x-codex-upstream-transport")
    tap_transport = _parse_tap_turn_timing_transport(norm)

    ws_upgrade_marker = (
        "sec-websocket-accept" in norm
        or "x-codex-websocket-max-message-bytes" in norm
        or norm.get("upgrade", "").lower() == "websocket"
    )

    if (
        ws_upgrade_marker
        or (raw_transport is not None and raw_transport.lower().startswith("ws"))
        or (raw_transport is None and tap_transport is not None and tap_transport[0] == "ws")
    ):
        transport = "ws"
    else:
        transport = "http"

    if raw_transport:
        transport_label = raw_transport.lower()
    elif tap_transport is not None and tap_transport[0] == transport:
        transport_label = tap_transport[1]
    else:
        transport_label = transport

    safety_buffering_enabled = _parse_header_bool(norm.get("x-codex-safety-buffering-enabled"))
    safety_buffering_faster_model = norm.get("x-codex-safety-buffering-faster-model") or None

    has_cf_and_req_id = "cf-ray" in norm and ("x-request-id" in norm or "request-id" in norm)
    has_upstream_http_headers = transport == "http" and (
        safety_buffering_enabled is not None
        or safety_buffering_faster_model is not None
        or (raw_transport is not None and raw_transport.lower().startswith("http"))
        or has_cf_and_req_id
        or any(
            k in _UPSTREAM_HTTP_HEADER_NAMES or k.startswith(_UPSTREAM_HTTP_HEADER_PREFIXES)
            for k in norm
        )
    )

    return {
        "transport": transport,
        "transport_label": transport_label,
        "has_upstream_http_headers": has_upstream_http_headers,
        "safety_buffering_enabled": safety_buffering_enabled,
        "safety_buffering_faster_model": safety_buffering_faster_model,
    }


def _extract_top_p_and_model_from_obj(obj: dict[str, Any]) -> tuple[Optional[float], Optional[str]]:
    resp = obj.get("response") if isinstance(obj.get("response"), dict) else obj
    raw_top_p = resp.get("top_p")
    observed_top_p: Optional[float] = None
    if isinstance(raw_top_p, (int, float)) and not isinstance(raw_top_p, bool):
        fval = float(raw_top_p)
        if math.isfinite(fval):
            observed_top_p = fval
    raw_model = resp.get("model")
    response_model = str(raw_model).strip() if isinstance(raw_model, str) and raw_model.strip() else None
    return observed_top_p, response_model


def extract_codex_body_signals(lines: list[str] | str) -> tuple[Optional[float], Optional[str]]:
    """Extract ``(observed_top_p, response_model)`` from SSE stream lines or a JSON response body."""
    observed_top_p: Optional[float] = None
    response_model: Optional[str] = None

    if isinstance(lines, str):
        raw_lines = lines.splitlines()
        raw_text = lines.strip()
    else:
        raw_lines = list(lines)
        raw_text = "\n".join(raw_lines).strip()

    for raw_line in raw_lines:
        line = raw_line.strip()
        if not line.startswith("data:"):
            continue
        payload_str = line[5:].strip()
        if not payload_str or payload_str == "[DONE]" or ("top_p" not in payload_str and "model" not in payload_str):
            continue
        try:
            evt = json.loads(payload_str)
        except ValueError:
            continue
        if not isinstance(evt, dict):
            continue
        evt_type = str(evt.get("type") or "").strip()
        if evt_type and evt_type not in _RESPONSE_EVENT_TYPES:
            continue
        tp, rm = _extract_top_p_and_model_from_obj(evt)
        if rm is not None and response_model is None:
            response_model = rm
        if tp is not None:
            observed_top_p = tp
            return observed_top_p, response_model

    if raw_text.startswith("{") and ("top_p" in raw_text or "model" in raw_text):
        try:
            obj = json.loads(raw_text)
        except ValueError:
            return None, response_model
        if isinstance(obj, dict):
            tp, rm = _extract_top_p_and_model_from_obj(obj)
            return tp, rm or response_model

    return None, response_model


def evaluate_codex_passive_signal(
    *,
    model: str,
    headers: Optional[Mapping[str, Any]] = None,
    observed_top_p: Optional[float] = None,
    response_model: Optional[str] = None,
    request_specified_top_p: bool = False,
    transport_override: Optional[str] = None,
    safety_buffering_enabled_override: Optional[bool] = None,
    safety_buffering_faster_model_override: Optional[str] = None,
    has_upstream_http_headers_override: Optional[bool] = None,
) -> Optional[dict[str, Any]]:
    """Evaluate zero-cost passive Codex degradation signals for one 2xx turn.

    Returns a structured observation dict when conclusive, or ``None`` when
    not applicable or inconclusive (strict zero-false-positive invariants).
    """
    model_str = (model or "").strip()
    model_class = classify_codex_model(model_str)
    if model_class == "not_applicable":
        return None

    sig = extract_codex_header_signals(headers)
    if transport_override:
        t_low = transport_override.strip().lower()
        sig["transport"] = "ws" if t_low.startswith("ws") else "http"
        sig["transport_label"] = t_low
    if safety_buffering_enabled_override is not None:
        sig["safety_buffering_enabled"] = bool(safety_buffering_enabled_override)
    if safety_buffering_faster_model_override is not None:
        cleaned_faster = safety_buffering_faster_model_override.strip()
        sig["safety_buffering_faster_model"] = cleaned_faster or None
    if has_upstream_http_headers_override is not None:
        sig["has_upstream_http_headers"] = bool(has_upstream_http_headers_override) and sig["transport"] == "http"
    elif sig["transport"] == "http" and (
        sig["safety_buffering_enabled"] is not None or sig["safety_buffering_faster_model"] is not None
    ):
        sig["has_upstream_http_headers"] = True

    tp_val: Optional[float] = None
    if observed_top_p is not None and not isinstance(observed_top_p, bool):
        try:
            fval = float(observed_top_p)
            if math.isfinite(fval):
                tp_val = fval
        except (TypeError, ValueError):
            tp_val = None

    def top_p_is_degraded(tp: Optional[float]) -> bool:
        return (not request_specified_top_p) and tp is not None and abs(tp - 0.98) < TOP_P_EPSILON

    def top_p_is_normal(tp: Optional[float]) -> bool:
        return (not request_specified_top_p) and tp is not None and abs(tp - 1.0) < TOP_P_EPSILON

    transport = sig["transport"]
    sb_enabled = sig["safety_buffering_enabled"]
    sb_faster = sig["safety_buffering_faster_model"]
    has_http_headers = bool(sig["has_upstream_http_headers"])

    verdict: Optional[tuple[bool, str, str]] = None

    if model_class == "sol":
        if transport == "ws":
            verdict = None
        elif sb_enabled is True:
            faster_note = f" (faster-model={sb_faster})" if sb_faster else ""
            verdict = (
                False,
                "safety_buffering_enabled",
                f"HTTP 响应包含 x-codex-safety-buffering-enabled: true{faster_note}",
            )
        elif sb_enabled is False:
            verdict = (
                True,
                "safety_buffering_false",
                "HTTP 响应返回 x-codex-safety-buffering-enabled: false",
            )
        elif has_http_headers:
            if top_p_is_normal(tp_val):
                # Conservative cross-check veto: luna fallback emits top_p=0.98, never 1.0
                verdict = None
            else:
                verdict = (
                    True,
                    "safety_buffering_absent",
                    "HTTP 响应缺少 x-codex-safety-buffering-enabled 头 (sol 疑似降级)",
                )
    elif model_class == "astra":
        if transport == "ws":
            if top_p_is_degraded(tp_val):
                verdict = (
                    True,
                    "top_p_098",
                    f"WS 响应返回 top_p={tp_val:.2f} (未显式传 top_p，符合 luna 降级指纹)",
                )
            elif top_p_is_normal(tp_val):
                verdict = (
                    False,
                    "top_p_1_0",
                    f"WS 响应返回 top_p={tp_val:.2f} (正常 astra 指纹)",
                )
        else:
            if sb_enabled is True:
                faster_note = f" (faster-model={sb_faster})" if sb_faster else ""
                tp_note = f", top_p={tp_val:.2f}" if tp_val is not None else ""
                verdict = (
                    False,
                    "safety_buffering_enabled",
                    f"HTTP 响应包含 x-codex-safety-buffering-enabled: true{faster_note}{tp_note}",
                )
            elif sb_enabled is False:
                tp_note = f", top_p={tp_val:.2f}" if tp_val is not None else ""
                verdict = (
                    True,
                    "safety_buffering_false",
                    f"HTTP 响应返回 x-codex-safety-buffering-enabled: false{tp_note}",
                )
            else:
                if top_p_is_degraded(tp_val):
                    if has_http_headers:
                        verdict = (
                            True,
                            "safety_buffering_absent_and_top_p_098",
                            f"HTTP 响应缺少 x-codex-safety-buffering-enabled 且 top_p={tp_val:.2f} (命中 luna 降级双信号)",
                        )
                    else:
                        verdict = (
                            True,
                            "top_p_098",
                            f"上游响应返回 top_p={tp_val:.2f} (未显式传 top_p，符合 luna 降级指纹)",
                        )
                elif has_http_headers:
                    if top_p_is_normal(tp_val):
                        verdict = None
                    else:
                        verdict = (
                            True,
                            "safety_buffering_absent",
                            "HTTP 响应缺少 x-codex-safety-buffering-enabled 头",
                        )
                elif top_p_is_normal(tp_val):
                    verdict = (
                        False,
                        "top_p_1_0",
                        f"上游响应返回 top_p={tp_val:.2f} (正常 astra 指纹)",
                    )

    if verdict is None:
        return None

    degraded, reason, detail = verdict
    obs: dict[str, Any] = {
        "degraded": degraded,
        "model": model_str,
        "model_class": model_class,
        "transport": sig["transport_label"],
        "safety_buffering_enabled": sb_enabled,
        "request_specified_top_p": bool(request_specified_top_p),
        "reason": reason,
        "detail": detail,
    }
    if response_model:
        obs["response_model"] = response_model.strip()
    if sb_faster:
        obs["safety_buffering_faster_model"] = sb_faster
    if tp_val is not None:
        obs["observed_top_p"] = tp_val
    return obs
