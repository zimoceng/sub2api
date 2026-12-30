from __future__ import annotations

import hmac
from typing import Any, Optional

from fastapi import APIRouter, Depends, Header, HTTPException, Query, status

from ..auth import get_app_state, require_admin
from ..models import (
    AdminPrincipal,
    CodexPassiveSignalIngestRequest,
    ManualTestRequest,
    SchedulerToggleRequest,
)
from ..passive_degraded import evaluate_codex_passive_signal
from ..state import AppState
from ..state_machine import determine_run_overall_status
from ..utils import utc_now_iso

router = APIRouter(prefix="/api", tags=["ops"])


async def _authorize_passive_ingest(
    state: AppState,
    authorization: Optional[str],
    x_api_key: Optional[str],
    x_passive_token: Optional[str],
) -> None:
    """Allow either standard Admin auth OR configured passive_degraded.ingest_token."""
    settings = await state.db.get_all_settings()
    pd_cfg = settings.get("passive_degraded") or {}
    ingest_token = str(pd_cfg.get("ingest_token") or "").strip()

    if ingest_token:
        ingest_bytes = ingest_token.encode("utf-8")
        if x_passive_token and hmac.compare_digest(x_passive_token.strip().encode("utf-8"), ingest_bytes):
            return
        if authorization:
            parts = authorization.strip().split(None, 1)
            if len(parts) == 2 and parts[0].lower() == "bearer":
                if hmac.compare_digest(parts[1].strip().encode("utf-8"), ingest_bytes):
                    return

    # Fall back to standard Admin JWT / Admin API Key auth
    await require_admin(state=state, authorization=authorization, x_api_key=x_api_key)


@router.post("/manual-test")
async def run_manual_test(
    body: ManualTestRequest,
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    settings = await state.db.get_all_settings()
    request_config = settings.get("request_config") or {}
    all_questions = settings.get("questions") or []
    q_by_id = {str(q.get("id")): q for q in all_questions if isinstance(q, dict) and q.get("id")}

    selected_questions: list[dict[str, Any]] = []
    if body.custom_prompt and body.custom_prompt.strip():
        selected_questions.append(
            {
                "id": "custom_prompt",
                "name": "自定义测试",
                "role": "observe",
                "prompt": body.custom_prompt.strip(),
                "judge_type": "none",
                "judge_config": {},
                "model_override": body.model_override or "",
            }
        )
    elif body.question_ids:
        for qid in body.question_ids:
            if qid in q_by_id:
                selected_questions.append(q_by_id[qid])
        if not selected_questions:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail="None of the requested question_ids exist",
            )
    else:
        selected_questions = [q for q in all_questions if isinstance(q, dict) and q.get("enabled", True)]

    try:
        account = await state.sub2api.get_account(body.account_id)
    except Exception:
        existing = await state.db.get_account_state(body.account_id)
        account = (existing or {}).get("cached_account") or {
            "id": body.account_id,
            "name": f"#{body.account_id}",
            "platform": "openai",
            "type": "oauth",
        }

    acc_state = await state.db.get_account_state(body.account_id)
    results = await state.prober.probe_account(
        body.account_id,
        selected_questions,
        request_config,
        account_hint=account,
        account_custom_model=(acc_state or {}).get("custom_model"),
        model_override=body.model_override,
    )

    overall_status, degraded_reason, passed_count, total_count = determine_run_overall_status(results)
    run_id: Optional[int] = None
    if body.record_to_history:
        summary = await state.state_machine.process_probe_run(
            account=account,
            results=results,
            trigger_type="manual_test",
            record_to_history=True,
            apply_state_transitions=False,
        )
        run_id = summary.run_id

    await state.db.add_log(
        "INFO",
        "manual_test",
        f"手动测试账号 #{body.account_id} 完成: {overall_status} ({passed_count}/{total_count})",
        account_id=body.account_id,
        account_name=str(account.get("name") or f"#{body.account_id}"),
        details={
            "overall_status": overall_status,
            "record_to_history": body.record_to_history,
            "run_id": run_id,
        },
    )

    return {
        "ok": True,
        "account_id": body.account_id,
        "account_name": str(account.get("name") or f"#{body.account_id}"),
        "run_id": run_id,
        "overall_status": overall_status,
        "passed_count": passed_count,
        "total_count": total_count,
        "degraded_reason": degraded_reason,
        "created_at": utc_now_iso(),
        "results": [r.to_dict() for r in results],
    }


@router.get("/stats/errors")
async def get_error_stats(
    hours: int = Query(default=24, ge=1, le=720),
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    return await state.db.get_error_stats(hours=hours)


@router.get("/logs")
async def get_logs(
    limit: int = Query(default=200, ge=1, le=1000),
    level: Optional[str] = Query(default=None),
    category: Optional[str] = Query(default=None),
    account_id: Optional[int] = Query(default=None),
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    return await state.db.get_logs(
        limit=limit,
        level=level or None,
        category=category or None,
        account_id=account_id,
    )


@router.post("/scheduler/toggle")
async def toggle_scheduler(
    body: SchedulerToggleRequest,
    _admin: AdminPrincipal = Depends(require_admin),
    state: AppState = Depends(get_app_state),
) -> dict[str, Any]:
    await state.db.update_settings({"auto_schedule": {"enabled": bool(body.enabled)}})
    await state.db.add_log(
        "INFO",
        "scheduler",
        f"自动定时检测调度已{'开启' if body.enabled else '暂停'}",
        details={"enabled": bool(body.enabled)},
    )
    return {"ok": True, "enabled": bool(body.enabled)}


@router.post("/passive-signals/codex")
async def ingest_codex_passive_signal(
    body: CodexPassiveSignalIngestRequest,
    state: AppState = Depends(get_app_state),
    authorization: Optional[str] = Header(default=None),
    x_api_key: Optional[str] = Header(default=None, alias="X-API-Key"),
    x_passive_token: Optional[str] = Header(default=None, alias="X-Passive-Token"),
) -> dict[str, Any]:
    """Ingest a real-time Codex 2xx response observation from gateway or external monitor.

    Evaluates zero-false-positive passive degradation signals (safety-buffering HTTP headers
    and top_p cross-check), updates consecutive streak, and executes configured policy
    (observe / trigger_probe / quarantine).
    """
    await _authorize_passive_ingest(state, authorization, x_api_key, x_passive_token)

    observation = evaluate_codex_passive_signal(
        model=body.model,
        headers=body.response_headers,
        observed_top_p=body.observed_top_p,
        response_model=body.response_model,
        request_specified_top_p=body.request_specified_top_p,
        transport_override=body.transport,
        safety_buffering_enabled_override=body.safety_buffering_enabled,
        safety_buffering_faster_model_override=body.safety_buffering_faster_model,
        has_upstream_http_headers_override=body.has_upstream_http_headers,
    )

    if observation is None:
        return {
            "ok": True,
            "account_id": body.account_id,
            "evaluated": False,
            "observation": None,
            "action_taken": "not_applicable_or_inconclusive",
            "probe_triggered": False,
        }

    state_lock = state.scheduler.get_account_state_lock(body.account_id)
    async with state_lock:
        result = await state.state_machine.record_passive_signal(
            account_id=body.account_id,
            observation=observation,
            source=body.source,
            request_id=body.request_id,
            allow_trigger_probe=True,
            allow_quarantine=False,
            skip_remote_fetch=True,
        )
        expected_epoch = state.state_machine.get_state_epoch(body.account_id)

    probe_triggered = False
    if result.get("should_trigger_probe"):
        probe_triggered = await state.scheduler.trigger_passive_confirmation_probe(body.account_id)
        if not probe_triggered:
            result["action_taken"] = "probe_skipped"
    elif result.get("should_quarantine"):
        scheduled = state.scheduler.trigger_passive_quarantine(
            body.account_id,
            reason=str(result.get("quarantine_reason") or "被动降智命中"),
            expected_epoch=expected_epoch,
        )
        result["action_taken"] = (
            "quarantine_scheduled" if scheduled else "quarantine_already_scheduled"
        )

    return {
        "ok": True,
        "account_id": body.account_id,
        "evaluated": True,
        "observation": observation,
        "probe_triggered": probe_triggered,
        **result,
    }
