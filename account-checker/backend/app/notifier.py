from __future__ import annotations

import logging
from typing import Any

import httpx

logger = logging.getLogger(__name__)


class Notifier:
    async def send(
        self,
        auto_schedule: dict[str, Any],
        *,
        event_type: str,
        title: str,
        message: str,
        details: dict[str, Any] | None = None,
        force: bool = False,
    ) -> list[dict[str, Any]]:
        if not force:
            if event_type == "degrade" and not auto_schedule.get("notify_on_degrade", True):
                return []
            if event_type == "recover" and not auto_schedule.get("notify_on_recover", True):
                return []
            if event_type == "retest_fail" and not auto_schedule.get("notify_on_retest_fail", True):
                return []

        results: list[dict[str, Any]] = []
        webhook_url = str(auto_schedule.get("webhook_url") or "").strip()
        tg_token = str(auto_schedule.get("telegram_bot_token") or "").strip()
        tg_chat_id = str(auto_schedule.get("telegram_chat_id") or "").strip()

        full_text = f"[{title}]\n{message}"

        async with httpx.AsyncClient(timeout=10.0) as client:
            if webhook_url:
                payload = {
                    "event": event_type,
                    "title": title,
                    "text": full_text,
                    "content": full_text,
                    "msgtype": "text",
                    "markdown": {"title": title, "text": full_text},
                    "details": details or {},
                }
                try:
                    resp = await client.post(webhook_url, json=payload)
                    ok = 200 <= resp.status_code < 300
                    results.append(
                        {
                            "channel": "webhook",
                            "ok": ok,
                            "status_code": resp.status_code,
                            "detail": resp.text[:200] if not ok else "sent",
                        }
                    )
                except Exception as exc:
                    logger.warning("Webhook notification failed: %s", exc)
                    results.append({"channel": "webhook", "ok": False, "detail": str(exc)})

            if tg_token and tg_chat_id:
                tg_url = f"https://api.telegram.org/bot{tg_token}/sendMessage"
                try:
                    resp = await client.post(
                        tg_url,
                        json={"chat_id": tg_chat_id, "text": full_text},
                    )
                    ok = 200 <= resp.status_code < 300
                    results.append(
                        {
                            "channel": "telegram",
                            "ok": ok,
                            "status_code": resp.status_code,
                            "detail": resp.text[:200] if not ok else "sent",
                        }
                    )
                except Exception as exc:
                    logger.warning("Telegram notification failed: %s", exc)
                    results.append({"channel": "telegram", "ok": False, "detail": str(exc)})

        return results
