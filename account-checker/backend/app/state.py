from __future__ import annotations

from dataclasses import dataclass

from .config import AppConfig
from .database import Database
from .notifier import Notifier
from .prober import AccountProber
from .quota_guard import QuotaGuardService
from .scheduler import ProbeScheduler
from .state_machine import AccountStateMachine
from .sub2api_client import Sub2APIClient


@dataclass
class AppState:
    config: AppConfig
    db: Database
    sub2api: Sub2APIClient
    prober: AccountProber
    notifier: Notifier
    state_machine: AccountStateMachine
    scheduler: ProbeScheduler
    quota_guard: QuotaGuardService
