from __future__ import annotations

import asyncio
import copy
import hashlib
import json
import logging
import struct
import uuid
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

import httpx
import pytest

import app.prober as prober_module
from app.database import DEFAULT_SETTINGS, Database
from app.notifier import Notifier
from app.prober import (
    CODEX_ACCOUNT_PERSONA_SUFFIXES,
    CODEX_BETA_FEATURES,
    CODEX_RESPONSES_URL,
    DEFAULT_CODEX_CLIENT_VERSION,
    DEFAULT_CODEX_USER_AGENT,
    DEFAULT_OPENAI_OAUTH_MODEL,
    AccountProber,
    build_codex_turn_metadata,
    canonical_codex_fingerprint_seed,
    derive_stable_uuidv4,
    derive_stable_uuidv7,
    generate_uuidv7,
    resolve_codex_account_user_agent,
    resolve_codex_installation_id,
    resolve_codex_session_and_window_ids,
    resolve_codex_turn_identity,
)
from app.state_machine import AccountStateMachine
from app.sub2api_client import Sub2APIClient
from tests.conftest import FakeSub2APIClient


def _make_sse_ok() -> httpx.Response:
    content = (
        'event: response.output_text.delta\n'
        'data: {"type": "response.output_text.delta", "delta": "Ciallo～(∠・ω< )⌒★"}\n\n'
        'data: [DONE]\n\n'
    ).encode("utf-8")
    return httpx.Response(
        200,
        headers={"content-type": "text/event-stream; charset=utf-8"},
        content=content,
    )


# ======================================================================
# 1. Reserved-Seat Effective Load Accounting
# ======================================================================
@pytest.mark.asyncio
async def test_reserved_seat_load_accounting_union_dedup_excludes_self_normal_and_deleted(
    tmp_path: Path,
) -> None:
    """Effective load per proxy MUST be the deduplicated UNION of:
    - live non-deleted Sub2API accounts currently on proxy_id == pid, AND
    - checker.db non-normal accounts with original_proxy_id == pid,
    excluding the recovering account itself.
    """
    db = Database(tmp_path / "reserved_load.db")
    await db.init()
    fake = FakeSub2APIClient()
    fake.proxies.extend(
        [
            {"id": 25, "name": "prod-25", "protocol": "http", "host": "10.0.0.25", "port": 8080, "status": "active"},
            {"id": 27, "name": "rec-27", "protocol": "http", "host": "10.0.0.27", "port": 8080, "status": "active"},
            {"id": 28, "name": "rec-28", "protocol": "http", "host": "10.0.0.28", "port": 8080, "status": "active"},
        ]
    )

    base = copy.deepcopy(fake.accounts[1])
    fake.accounts = {
        # Account 1: recovering account itself, currently on isolation proxy 12, original_proxy_id=25
        1: {**copy.deepcopy(base), "id": 1, "name": "self-1", "proxy_id": 12, "schedulable": False},
        # Proxy 27: 1 active (#101) + 2 reserved quarantined/minor (#102, #103) = effective 3!
        101: {**copy.deepcopy(base), "id": 101, "name": "active-27", "proxy_id": 27},
        102: {**copy.deepcopy(base), "id": 102, "name": "quar-from-27", "proxy_id": 12, "schedulable": False},
        103: {**copy.deepcopy(base), "id": 103, "name": "minor-from-27", "proxy_id": 9, "schedulable": False},
        # Proxy 27 also has a DELETED account (#104) with stale original_proxy_id=27 -> MUST NOT count!
        104: {**copy.deepcopy(base), "id": 104, "name": "deleted-from-27", "proxy_id": 12, "status": "deleted"},
        # Proxy 28: account #201 is BOTH active on 28 AND in minor_degraded with original_proxy_id=28 -> counted ONCE!
        201: {**copy.deepcopy(base), "id": 201, "name": "minor-still-on-28", "proxy_id": 28, "schedulable": False},
        # Proxy 28: account #202 is normal with stale original_proxy_id=28 (now on proxy 10) -> NOT a reserved seat!
        202: {**copy.deepcopy(base), "id": 202, "name": "normal-moved-away", "proxy_id": 10},
        # Proxy 25: 1 active (#301) + 1 degraded (#302, still on 12) + self (#1) -> effective excluding #1 is 2!
        301: {**copy.deepcopy(base), "id": 301, "name": "active-25", "proxy_id": 25},
        302: {**copy.deepcopy(base), "id": 302, "name": "degraded-from-25", "proxy_id": 12, "schedulable": False},
    }

    await db.update_account_state(1, health_state="quarantined", original_proxy_id=25)
    await db.update_account_state(102, health_state="quarantined", original_proxy_id=27)
    await db.update_account_state(103, health_state="minor_degraded", original_proxy_id=27)
    await db.update_account_state(104, health_state="quarantined", original_proxy_id=27)
    await db.update_account_state(201, health_state="minor_degraded", original_proxy_id=28)
    await db.update_account_state(202, health_state="normal", original_proxy_id=28)
    await db.update_account_state(302, health_state="upstream_503", original_proxy_id=25)

    sm = AccountStateMachine(db, fake, Notifier())
    loaded_proxies = {int(p["id"]): p for p in fake.proxies if p["status"] == "active"}
    eff, bd = await sm._compute_effective_proxy_loads(loaded_proxies, exclude_account_id=1, current_proxy_id=12)

    # Proxy 27: {101} | {102, 103} = 3 (deleted #104 excluded)
    assert eff[27] == 3
    assert bd[27] == {"active": 1, "reserved": 2, "effective": 3}

    # Proxy 28: {201} | {201} = 1 (deduplicated! normal #202 not counted!)
    assert eff[28] == 1
    assert bd[28] == {"active": 1, "reserved": 1, "effective": 1}

    # Proxy 25: {301} | {302} = 2 (self #1 excluded!)
    assert eff[25] == 2
    assert bd[25] == {"active": 1, "reserved": 1, "effective": 2}

    await db.close()


# ======================================================================
# 2. Recovery Proxy Selection: Cap + Reserved Seats + Clean Spillover + Full Fallback
# ======================================================================
@pytest.mark.asyncio
async def test_recovery_proxy_cap_counts_reserved_seats_and_spills_over_to_clean_pool(
    tmp_path: Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """When configured recovery_proxy_ids are at/above cap (counting active + reserved seats),
    MUST spill over to underloaded active healthy non-quarantine proxies (excluding isolation_proxy_ids),
    and ONLY overload when EVERY clean proxy in the entire pool is full (emitting logger.warning).
    """
    db = Database(tmp_path / "rec_spillover.db")
    await db.init()
    fake = FakeSub2APIClient()
    # Active proxies:
    # Isolation: [9, 12, 13]
    # Configured recovery: [27]
    # Other clean proxies: [10 (dead), 15 (load=2), 26 (load=1)]
    fake.proxies.extend(
        [
            {"id": 26, "name": "clean-26", "protocol": "http", "host": "10.0.0.26", "port": 8080, "status": "active"},
            {"id": 27, "name": "rec-27", "protocol": "http", "host": "10.0.0.27", "port": 8080, "status": "active"},
        ]
    )
    fake.proxy_test_results[10] = (False, "proxy 10 timeout")
    fake.proxy_test_results[15] = (True, "ok")
    fake.proxy_test_results[26] = (True, "ok")
    fake.proxy_test_results[27] = (True, "ok")

    base = copy.deepcopy(fake.accounts[1])
    fake.accounts = {
        1: {**copy.deepcopy(base), "id": 1, "name": "rec-1", "proxy_id": 12, "schedulable": False},
        2: {**copy.deepcopy(base), "id": 2, "name": "rec-2", "proxy_id": 12, "schedulable": False},
        # Proxy 27: only 1 active (#101) in Sub2API, PLUS 2 quarantined reserved (#102, #103) => effective load = 3 (FULL!)
        101: {**copy.deepcopy(base), "id": 101, "name": "on-27-active", "proxy_id": 27},
        102: {**copy.deepcopy(base), "id": 102, "name": "on-27-res-1", "proxy_id": 9, "schedulable": False},
        103: {**copy.deepcopy(base), "id": 103, "name": "on-27-res-2", "proxy_id": 13, "schedulable": False},
        # Proxy 26: 1 active (#201) => effective load = 1
        201: {**copy.deepcopy(base), "id": 201, "name": "on-26-a", "proxy_id": 26},
        # Proxy 15: 2 active (#301, #302) => effective load = 2
        301: {**copy.deepcopy(base), "id": 301, "name": "on-15-a", "proxy_id": 15},
        302: {**copy.deepcopy(base), "id": 302, "name": "on-15-b", "proxy_id": 15},
    }

    await db.update_settings(
        {
            "isolation_proxy": {
                "enabled": True,
                "isolation_proxy_ids": [9, 12, 13],
                "restore_original_on_release": True,
                "recovery_proxy_ids": [27],
                "recovery_max_accounts_per_proxy": 3,
            }
        }
    )

    await db.update_account_state(102, health_state="quarantined", original_proxy_id=27)
    await db.update_account_state(103, health_state="degraded", original_proxy_id=27)
    await db.update_account_state(
        1,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=None,
        isolation_proxy_applied=1,
        cached_account=fake.accounts[1],
    )

    sm = AccountStateMachine(db, fake, Notifier())
    t0 = datetime(2026, 12, 20, 10, 0, tzinfo=timezone.utc)

    # Release #1: Proxy 27 is at cap (3 = 1 active + 2 reserved) -> spills over to other clean proxies [10(0,dead), 26(1,ok), 15(2,ok)]
    # Skips dead 10 and picks healthy lowest-loaded clean proxy 26!
    st1 = await sm.manual_release(1, now=t0)
    assert st1["health_state"] == "normal"
    assert fake.accounts[1]["proxy_id"] == 26
    assert fake.accounts[1]["proxy_id"] not in {9, 12, 13}
    logs1 = await db.get_logs(category="proxy_isolation", account_id=1, limit=1)
    assert logs1["items"][0]["details"]["mode"] == "clean_pool_spillover"
    assert logs1["items"][0]["details"]["to_proxy_id"] == 26

    # Now fill EVERY remaining healthy clean proxy to >= 3:
    # 27: 3 (1 active + 2 reserved), 26: 4 (201, 1, 202, 203), 15: 4 (301, 302, 303, 304), 10: unhealthy
    fake.accounts[202] = {**copy.deepcopy(base), "id": 202, "name": "on-26-b", "proxy_id": 26}
    fake.accounts[203] = {**copy.deepcopy(base), "id": 203, "name": "on-26-c", "proxy_id": 26}
    fake.accounts[303] = {**copy.deepcopy(base), "id": 303, "name": "on-15-c", "proxy_id": 15}
    fake.accounts[304] = {**copy.deepcopy(base), "id": 304, "name": "on-15-d", "proxy_id": 15}
    await db.update_account_state(
        2,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=None,
        isolation_proxy_applied=1,
        cached_account=fake.accounts[2],
    )

    with caplog.at_level(logging.WARNING, logger="app.state_machine"):
        st2 = await sm.manual_release(2, now=t0 + timedelta(minutes=5))

    assert st2["health_state"] == "normal"
    # Lowest-loaded healthy clean proxy is 27 (effective load 3 vs 4 on 26 and 4 on 15)!
    assert fake.accounts[2]["proxy_id"] == 27
    assert any("recovery_proxy_all_clean_full" in rec.getMessage() for rec in caplog.records)
    logs2 = await db.get_logs(level="WARNING", category="proxy_isolation", account_id=2, limit=1)
    assert logs2["total"] == 1
    assert logs2["items"][0]["details"]["mode"] == "overloaded_fallback"
    assert logs2["items"][0]["details"]["all_at_cap"] is True

    await db.close()


# ======================================================================
# 3. Return-to-Original Blocked When original_proxy_id Is Overloaded
# ======================================================================
@pytest.mark.asyncio
async def test_return_to_original_blocked_when_overloaded_and_allowed_when_under_cap(
    tmp_path: Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """When original_proxy_id has effective load (excluding self) >= max_cap, MUST NOT pile onto it;
    MUST redirect to an underloaded healthy recovery proxy instead.
    When effective load (excluding self) < max_cap (even if self is reserved on it), MUST restore original_proxy_id!
    """
    db = Database(tmp_path / "orig_cap.db")
    await db.init()
    fake = FakeSub2APIClient()
    fake.proxies.extend(
        [
            {"id": 25, "name": "orig-25", "protocol": "http", "host": "10.0.0.25", "port": 8080, "status": "active"},
            {"id": 28, "name": "rec-28", "protocol": "http", "host": "10.0.0.28", "port": 8080, "status": "active"},
        ]
    )

    base = copy.deepcopy(fake.accounts[1])
    fake.accounts = {
        # Account 1: quarantined on 12 with original_proxy_id=25
        1: {**copy.deepcopy(base), "id": 1, "name": "ret-1", "proxy_id": 12, "schedulable": False},
        # Account 2: quarantined on 12 with original_proxy_id=25
        2: {**copy.deepcopy(base), "id": 2, "name": "ret-2", "proxy_id": 12, "schedulable": False},
        # Proxy 25 already has 2 active (#101, #102) + 1 OTHER quarantined reserved (#103) = 3 effective seats!
        101: {**copy.deepcopy(base), "id": 101, "name": "on-25-a", "proxy_id": 25},
        102: {**copy.deepcopy(base), "id": 102, "name": "on-25-b", "proxy_id": 25},
        103: {**copy.deepcopy(base), "id": 103, "name": "quar-from-25", "proxy_id": 9, "schedulable": False},
    }

    await db.update_settings(
        {
            "isolation_proxy": {
                "enabled": True,
                "isolation_proxy_ids": [9, 12, 13],
                "restore_original_on_release": True,
                "recovery_proxy_ids": [28],
                "recovery_max_accounts_per_proxy": 3,
            }
        }
    )

    await db.update_account_state(103, health_state="quarantined", original_proxy_id=25)
    await db.update_account_state(
        1,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=25,
        isolation_proxy_applied=1,
        cached_account=fake.accounts[1],
    )

    sm = AccountStateMachine(db, fake, Notifier())
    t0 = datetime(2026, 12, 20, 12, 0, tzinfo=timezone.utc)

    # Case A: Proxy 25 has effective load 3 excluding #1 (#101, #102, #103) >= cap(3) -> MUST NOT pile onto 25!
    with caplog.at_level(logging.WARNING, logger="app.state_machine"):
        st1 = await sm.manual_release(1, now=t0)

    assert st1["health_state"] == "normal"
    assert fake.accounts[1]["proxy_id"] == 28  # Redirected to underloaded recovery proxy 28!
    assert any("original_proxy_overloaded" in rec.getMessage() for rec in caplog.records)
    logs1 = await db.get_logs(category="proxy_isolation", account_id=1, limit=10)
    assert any((item.get("details") or {}).get("event") == "original_proxy_overloaded" for item in logs1["items"])

    # Case B: Even if recovery_proxy_ids is empty, overloaded original_proxy_id MUST still redirect to underloaded clean proxy!
    await db.update_settings({"isolation_proxy": {"recovery_proxy_ids": []}})
    await db.update_account_state(
        2,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=25,
        isolation_proxy_applied=1,
        cached_account=fake.accounts[2],
    )
    st2 = await sm.manual_release(2, now=t0 + timedelta(minutes=5))
    assert st2["health_state"] == "normal"
    assert fake.accounts[2]["proxy_id"] != 25
    assert fake.accounts[2]["proxy_id"] in {10, 15, 28}

    # Case C: Remove #103's reserved seat -> Proxy 25 now has effective load 2 (#101, #102) excluding #3!
    # Account #3 with original_proxy_id=25 MUST successfully return home to 25 (2 < 3)!
    await db.update_account_state(103, health_state="normal", original_proxy_id=None)
    fake.accounts[3] = {**copy.deepcopy(base), "id": 3, "name": "ret-3", "proxy_id": 12, "schedulable": False}
    await db.update_account_state(
        3,
        health_state="quarantined",
        original_group_ids=[2, 3],
        original_proxy_id=25,
        isolation_proxy_applied=1,
        cached_account=fake.accounts[3],
    )
    st3 = await sm.manual_release(3, now=t0 + timedelta(minutes=10))
    assert st3["health_state"] == "normal"
    assert fake.accounts[3]["proxy_id"] == 25

    await db.close()


@pytest.mark.asyncio
async def test_concurrent_releases_do_not_double_book_last_seat_on_recovery_proxy(tmp_path: Path) -> None:
    """Two accounts releasing concurrently when recovery proxy 27 has 2/3 seats MUST NOT both land on 27."""
    db = Database(tmp_path / "rec_concurrent.db")
    await db.init()
    fake = FakeSub2APIClient()
    fake.proxies.extend(
        [
            {"id": 27, "name": "rec-27", "protocol": "http", "host": "10.0.0.27", "port": 8080, "status": "active"},
            {"id": 28, "name": "rec-28", "protocol": "http", "host": "10.0.0.28", "port": 8080, "status": "active"},
        ]
    )
    base = copy.deepcopy(fake.accounts[1])
    fake.accounts = {
        1: {**copy.deepcopy(base), "id": 1, "name": "c-1", "proxy_id": 12, "schedulable": False},
        2: {**copy.deepcopy(base), "id": 2, "name": "c-2", "proxy_id": 12, "schedulable": False},
        101: {**copy.deepcopy(base), "id": 101, "name": "on-27-1", "proxy_id": 27},
        102: {**copy.deepcopy(base), "id": 102, "name": "on-27-2", "proxy_id": 27},
        201: {**copy.deepcopy(base), "id": 201, "name": "on-28-1", "proxy_id": 28},
        202: {**copy.deepcopy(base), "id": 202, "name": "on-28-2", "proxy_id": 28},
    }
    await db.update_settings(
        {
            "isolation_proxy": {
                "enabled": True,
                "isolation_proxy_ids": [9, 12, 13],
                "restore_original_on_release": True,
                "recovery_proxy_ids": [27, 28],
                "recovery_max_accounts_per_proxy": 3,
            }
        }
    )
    for aid in (1, 2):
        await db.update_account_state(
            aid,
            health_state="quarantined",
            original_group_ids=[2, 3],
            original_proxy_id=None,
            isolation_proxy_applied=1,
            cached_account=fake.accounts[aid],
        )

    sm = AccountStateMachine(db, fake, Notifier())
    t0 = datetime(2026, 12, 20, 14, 0, tzinfo=timezone.utc)
    await asyncio.gather(sm.manual_release(1, now=t0), sm.manual_release(2, now=t0))

    assigned = {fake.accounts[1]["proxy_id"], fake.accounts[2]["proxy_id"]}
    assert assigned == {27, 28}  # Exactly 1 took last seat on 27, the other took last seat on 28!

    await db.close()


# ======================================================================
# 4. Prober Header Parity with sub2api v0.2.30
# ======================================================================
def test_prober_defaults_and_sub2api_v0230_installation_id_byte_parity() -> None:
    # 1. Default version & User-Agent aligned to Go sub2api codexCLIVersion (0.177.3)
    assert DEFAULT_CODEX_CLIENT_VERSION == "0.177.3"
    assert "codex_cli_rs/0.177.3" in DEFAULT_CODEX_USER_AGENT
    assert DEFAULT_SETTINGS["request_config"]["codex_client_version"] == "0.177.3"
    assert "codex_cli_rs/0.177.3" in DEFAULT_SETTINGS["request_config"]["codex_user_agent"]
    assert "You are Codex, an agent based on GPT-6." in DEFAULT_SETTINGS["request_config"]["instructions"]

    # 2. Byte-for-byte parity with Go sub2api deriveStableUUIDv4("sub2api:codex-install-id:v2:" + seed)
    seed = "11111111-1111-4111-8111-111111111111"
    raw_input = f"sub2api:codex-install-id:v2:{seed}"
    digest = bytearray(hashlib.sha256(raw_input.encode("utf-8")).digest()[:16])
    digest[6] = (digest[6] & 0x0F) | 0x40
    digest[8] = (digest[8] & 0x3F) | 0x80
    expected_go_uuid = "%08x-%04x-%04x-%04x-%012x" % (
        struct.unpack(">I", digest[0:4])[0],
        struct.unpack(">H", digest[4:6])[0],
        struct.unpack(">H", digest[6:8])[0],
        struct.unpack(">H", digest[8:10])[0],
        int.from_bytes(digest[10:16], "big"),
    )
    assert expected_go_uuid == "3a479c33-60a4-4c91-8479-62da0fecf605"

    derived = derive_stable_uuidv4(raw_input)
    assert derived == expected_go_uuid
    parsed = uuid.UUID(derived)
    assert parsed.version == 4
    assert parsed.variant == uuid.RFC_4122

    # 3. canonical_codex_fingerprint_seed matches Go canonicalCodexFingerprintSeed
    assert canonical_codex_fingerprint_seed(seed) == seed
    assert canonical_codex_fingerprint_seed(f"  {seed}  ") == seed
    assert canonical_codex_fingerprint_seed("00000000-0000-0000-0000-000000000000") is None
    assert canonical_codex_fingerprint_seed("11111111-1111-4111-8111-11111111111A") is None
    assert canonical_codex_fingerprint_seed("not-a-uuid") is None
    assert canonical_codex_fingerprint_seed(12345) is None

    # 4. Priority 1: openai_device_id overrides codex_fingerprint_seed
    assert (
        resolve_codex_installation_id(
            account_id=42,
            extra={"openai_device_id": "  real-device-id-99  ", "codex_fingerprint_seed": seed},
        )
        == "real-device-id-99"
    )

    # 5. Priority 2: valid codex_fingerprint_seed matches sub2api exact derivation
    assert (
        resolve_codex_installation_id(
            account_id=42,
            extra={"codex_fingerprint_seed": seed},
        )
        == expected_go_uuid
    )

    # 6. Priority 3: deterministic UUIDv4 fallback when neither device_id nor valid seed exists
    fb_a1 = resolve_codex_installation_id(
        account_id=42,
        extra={"chatgpt_account_id": "acct_xyz", "codex_fingerprint_seed": "invalid-seed"},
    )
    fb_a2 = resolve_codex_installation_id(
        account_id=42,
        extra={"chatgpt_account_id": "acct_xyz"},
    )
    fb_b = resolve_codex_installation_id(account_id=43, extra={})
    assert fb_a1 == fb_a2
    assert fb_a1 != fb_b
    assert uuid.UUID(fb_a1).version == 4
    assert uuid.UUID(fb_b).version == 4

    # 7. RFC 9562 UUIDv7 generator & deterministic derivation preserving 48-bit Unix ms timestamp
    ts_sample_ms = 1_797_870_742_123
    u7_now = generate_uuidv7()
    parsed_now = _assert_valid_lowercase_uuidv7(u7_now)
    assert int.from_bytes(parsed_now.bytes[:6], "big") > 1_700_000_000_000

    u7_rand_1 = generate_uuidv7(ts_sample_ms)
    u7_rand_2 = generate_uuidv7(ts_sample_ms)
    assert u7_rand_1 != u7_rand_2
    for u_str in (u7_rand_1, u7_rand_2):
        parsed_u7 = _assert_valid_lowercase_uuidv7(u_str)
        assert int.from_bytes(parsed_u7.bytes[:6], "big") == ts_sample_ms

    u7_det_default_1 = derive_stable_uuidv7("sub2api:codex-thread-id:v2:test-seed")
    u7_det_default_2 = derive_stable_uuidv7("sub2api:codex-thread-id:v2:test-seed")
    assert u7_det_default_1 == u7_det_default_2
    parsed_det_default = _assert_valid_lowercase_uuidv7(u7_det_default_1)
    assert int.from_bytes(parsed_det_default.bytes[:6], "big") >= 1_767_225_600_000

    u7_det_1 = derive_stable_uuidv7("sub2api:codex-thread-id:v2:test-seed", ts_ms=ts_sample_ms)
    u7_det_2 = derive_stable_uuidv7("sub2api:codex-thread-id:v2:test-seed", ts_ms=ts_sample_ms)
    u7_det_diff_ts = derive_stable_uuidv7("sub2api:codex-thread-id:v2:test-seed", ts_ms=ts_sample_ms + 1)
    assert u7_det_1 == u7_det_2
    assert u7_det_1 != u7_det_diff_ts
    parsed_det = _assert_valid_lowercase_uuidv7(u7_det_1)
    assert int.from_bytes(parsed_det.bytes[:6], "big") == ts_sample_ms
    # Same seed with different timestamp preserves deterministic 74 random/variant bits
    assert parsed_det.bytes[6:] == uuid.UUID(u7_det_diff_ts).bytes[6:]

    # 8. Session & Window ID format (<uuidv7>:0) unified in `thread` domain across all modes
    sid_off, win_off = resolve_codex_session_and_window_ids({})
    assert win_off == f"{sid_off}:0"
    assert sid_off == str(uuid.UUID(sid_off))
    assert uuid.UUID(sid_off).version == 7
    assert uuid.UUID(sid_off).variant == uuid.RFC_4122

    sid_full_1, win_full_1 = resolve_codex_session_and_window_ids(
        {"codex_fingerprint_mode": "full", "codex_fingerprint_seed": seed},
        ts_ms=ts_sample_ms,
    )
    sid_full_2, win_full_2 = resolve_codex_session_and_window_ids(
        {"codex_fingerprint_mode": "full", "codex_fingerprint_seed": seed},
        ts_ms=ts_sample_ms + 99_000,
    )
    expected_full_thread = derive_stable_uuidv7(f"sub2api:codex-thread-id:v2:{seed}")
    assert sid_full_1 == expected_full_thread
    assert sid_full_2 == expected_full_thread
    assert win_full_1 == f"{expected_full_thread}:0"
    assert win_full_2 == f"{expected_full_thread}:0"
    assert uuid.UUID(sid_full_1).version == 7

    sid_sess, win_sess = resolve_codex_session_and_window_ids(
        {"codex_fingerprint_mode": "session", "codex_fingerprint_seed": seed},
        client_session_id="probe-root-1",
        ts_ms=ts_sample_ms,
    )
    expected_sess_thread = derive_stable_uuidv7(
        f"sub2api:codex-thread-id:v2:{seed}:probe-root-1",
        ts_ms=ts_sample_ms,
    )
    assert sid_sess == expected_sess_thread
    assert win_sess == f"{sid_sess}:0"
    assert uuid.UUID(sid_sess).version == 7
    assert int.from_bytes(uuid.UUID(sid_sess).bytes[:6], "big") == ts_sample_ms

    # 9. x-codex-turn-metadata serialization: compact Rust serde key order, ASCII-safe, non-HTML-escaped
    meta_raw = build_codex_turn_metadata(
        turn_id=u7_rand_1,
        thread_id=sid_sess,
        session_id=sid_sess,
        window_id=win_sess,
        installation_id="dev<1>&中文",
        turn_started_at_unix_ms=ts_sample_ms,
    )
    assert " " not in meta_raw
    assert all(0x20 <= ord(ch) < 0x7F for ch in meta_raw)
    assert "dev<1>&\\u4e2d\\u6587" in meta_raw  # non-HTML-escaped (<, & intact), non-ASCII escaped
    meta_parsed = json.loads(meta_raw)
    assert list(meta_parsed.keys()) == [
        "turn_id",
        "thread_id",
        "session_id",
        "window_id",
        "installation_id",
        "turn_started_at_unix_ms",
    ]
    assert type(meta_parsed["turn_started_at_unix_ms"]) is int
    assert meta_parsed["turn_started_at_unix_ms"] == ts_sample_ms

    # 10. resolve_codex_turn_identity binds consistent UUIDv7s & UUIDv4 installation_id
    ident = resolve_codex_turn_identity(
        account_id=42,
        extra={"codex_fingerprint_mode": "session", "codex_fingerprint_seed": seed},
        ts_ms=ts_sample_ms,
    )
    assert ident.installation_id == expected_go_uuid
    assert ident.session_id == ident.thread_id
    assert ident.window_id == f"{ident.thread_id}:0"
    assert ident.turn_id != ident.thread_id
    assert uuid.UUID(ident.session_id).version == 7
    assert uuid.UUID(ident.turn_id).version == 7
    assert uuid.UUID(ident.installation_id).version == 4


def _assert_valid_lowercase_uuidv7(value: str) -> uuid.UUID:
    parsed = uuid.UUID(value)
    assert value == str(parsed), f"expected canonical lowercase UUID, got {value!r}"
    assert parsed.version == 7, f"expected UUIDv7, got v{parsed.version} ({value!r})"
    assert parsed.variant == uuid.RFC_4122
    return parsed


@pytest.mark.asyncio
async def test_prober_emits_aligned_headers_on_wire_and_safe_accept_encoding(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    seed = "11111111-1111-4111-8111-111111111111"
    expected_install_id = "3a479c33-60a4-4c91-8479-62da0fecf605"

    requests_log: list[httpx.Request] = []
    real_async_client = httpx.AsyncClient

    def fake_async_client(*args: Any, **kwargs: Any) -> httpx.AsyncClient:
        init_kwargs = {k: v for k, v in kwargs.items() if k not in ("proxy", "http2")}

        def handler(request: httpx.Request) -> httpx.Response:
            requests_log.append(request)
            return _make_sse_ok()

        return real_async_client(*args, transport=httpx.MockTransport(handler), **init_kwargs)

    monkeypatch.setattr(prober_module.httpx, "AsyncClient", fake_async_client)
    monkeypatch.setattr(prober_module, "HAS_CURL_CFFI", False)

    fake = FakeSub2APIClient()
    fake.accounts[1]["extra"]["codex_fingerprint_seed"] = seed
    fake.accounts[1]["extra"]["chatgpt_account_id"] = "acct_parity_1"

    prober = AccountProber(fake, codex_tls_bridge_url="", codex_tls_bridge_auth="")
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])

    # Empty request_config exercises fallback defaults directly in prober.py!
    res = await prober.probe_account(1, [q_ciallo], {"use_proxy": False})
    assert res[0].status == "normal"
    assert len(requests_log) == 1

    req = requests_log[0]
    assert str(req.url) == CODEX_RESPONSES_URL

    # Non-official / legacy HTTP headers MUST be completely absent
    lower_header_keys = {k.lower() for k in req.headers.keys()}
    assert "session_id" not in lower_header_keys
    assert "conversation_id" not in lower_header_keys
    assert "x-codex-installation-id" not in lower_header_keys
    assert "openai-beta" not in lower_header_keys

    # Official codex_cli_rs 0.177.3 HTTP headers with deterministic per-account persona
    expected_persona_ua = resolve_codex_account_user_agent(
        fake.accounts[1],
        DEFAULT_CODEX_USER_AGENT,
        DEFAULT_CODEX_CLIENT_VERSION,
    )
    assert expected_persona_ua == "codex_cli_rs/0.177.3 (Ubuntu 24.4.0; aarch64) xterm-256color"
    assert req.headers["user-agent"] == expected_persona_ua
    assert "0.177.3" in req.headers["user-agent"]
    assert req.headers["originator"] == "codex_cli_rs"
    assert req.headers["version"] == "0.177.3"
    assert req.headers["chatgpt-account-id"] == "acct_parity_1"
    assert req.headers["authorization"] == "Bearer tok_test_1"
    assert req.headers["content-type"] == "application/json"
    assert req.headers["accept"] == "text/event-stream"
    assert req.headers["x-codex-beta-features"] == CODEX_BETA_FEATURES
    assert req.headers["x-codex-routing-hint"] == f"model={DEFAULT_OPENAI_OAUTH_MODEL}"

    sid = req.headers["session-id"]
    thread_id = req.headers["thread-id"]
    client_req_id = req.headers["x-client-request-id"]
    window_id = req.headers["x-codex-window-id"]
    _assert_valid_lowercase_uuidv7(sid)
    _assert_valid_lowercase_uuidv7(thread_id)
    _assert_valid_lowercase_uuidv7(client_req_id)
    assert sid == thread_id
    assert client_req_id == thread_id
    assert window_id == f"{thread_id}:0"

    # x-codex-turn-metadata header: compact Rust serde key order + integer ms timestamp
    raw_turn_meta = req.headers["x-codex-turn-metadata"]
    assert " " not in raw_turn_meta
    assert all(0x20 <= ord(ch) < 0x7F for ch in raw_turn_meta)
    turn_meta = json.loads(raw_turn_meta)
    assert list(turn_meta.keys()) == [
        "turn_id",
        "thread_id",
        "session_id",
        "window_id",
        "installation_id",
        "turn_started_at_unix_ms",
    ]
    turn_uuid = _assert_valid_lowercase_uuidv7(turn_meta["turn_id"])
    assert turn_meta["thread_id"] == thread_id
    assert turn_meta["session_id"] == sid
    assert turn_meta["window_id"] == window_id
    assert turn_meta["installation_id"] == expected_install_id
    assert type(turn_meta["turn_started_at_unix_ms"]) is int
    assert turn_meta["turn_started_at_unix_ms"] > 1_700_000_000_000
    assert int.from_bytes(turn_uuid.bytes[:6], "big") == turn_meta["turn_started_at_unix_ms"]

    # Request body parity: prompt_cache_key + client_metadata
    body = json.loads(req.content.decode("utf-8"))
    assert body["prompt_cache_key"] == sid
    cm = body["client_metadata"]
    assert cm["x-codex-installation-id"] == expected_install_id
    assert cm["session_id"] == sid
    assert cm["thread_id"] == thread_id
    assert cm["turn_id"] == turn_meta["turn_id"]
    assert cm["x-codex-window-id"] == window_id
    assert cm["x-codex-turn-metadata"] == raw_turn_meta

    # Accept-Encoding must stay safe for httpx (never advertise unsupported zstd or br!)
    accept_enc = req.headers.get("accept-encoding", "").lower()
    assert "zstd" not in accept_enc
    assert "br" not in accept_enc
    assert "gzip" in accept_enc

    # Verify converged `session` and `full` modes keep unified thread domain on wire
    for mode in ("session", "full"):
        requests_log.clear()
        fake.accounts[1]["extra"]["codex_fingerprint_mode"] = mode
        r1 = await prober.probe_account(1, [q_ciallo], {"use_proxy": False})
        r2 = await prober.probe_account(1, [q_ciallo], {"use_proxy": False})
        assert r1[0].status == "normal" and r2[0].status == "normal"
        assert len(requests_log) == 2

        for r in requests_log:
            b = json.loads(r.content.decode("utf-8"))
            h_sid = r.headers["session-id"]
            h_tid = r.headers["thread-id"]
            _assert_valid_lowercase_uuidv7(h_sid)
            assert h_sid == h_tid == r.headers["x-client-request-id"] == b["prompt_cache_key"]
            assert r.headers["x-codex-window-id"] == f"{h_tid}:0"
            assert b["client_metadata"]["x-codex-installation-id"] == expected_install_id
            assert b["client_metadata"]["x-codex-turn-metadata"] == r.headers["x-codex-turn-metadata"]
            assert "x-codex-installation-id" not in {k.lower() for k in r.headers.keys()}

        tm1 = json.loads(requests_log[0].headers["x-codex-turn-metadata"])
        tm2 = json.loads(requests_log[1].headers["x-codex-turn-metadata"])
        assert tm1["turn_id"] != tm2["turn_id"]
        if mode == "full":
            assert requests_log[0].headers["session-id"] == requests_log[1].headers["session-id"]
            assert requests_log[0].headers["thread-id"] == requests_log[1].headers["thread-id"]
        else:
            assert requests_log[0].headers["session-id"] != requests_log[1].headers["session-id"]


def test_codex_account_persona_pool_deterministic_parity_and_overrides() -> None:
    """Verify byte-for-byte parity of the 10-entry OS/terminal persona pool with Go sub2api."""
    assert CODEX_ACCOUNT_PERSONA_SUFFIXES == (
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

    # 1. Exact cross-language test vector for seed = "11111111-1111-4111-8111-111111111111"
    seed = "11111111-1111-4111-8111-111111111111"
    digest = hashlib.sha256(f"sub2api:codex-persona:v1:seed:{seed}".encode("utf-8")).digest()
    expected_idx = int.from_bytes(digest[:8], "big") % len(CODEX_ACCOUNT_PERSONA_SUFFIXES)
    assert expected_idx == 8
    expected_suffix = CODEX_ACCOUNT_PERSONA_SUFFIXES[expected_idx]
    assert expected_suffix == " (Ubuntu 24.4.0; aarch64) xterm-256color"
    expected_ua = f"codex_cli_rs/0.179.0{expected_suffix}"

    # Seed takes priority over account ID
    ua_with_seed = resolve_codex_account_user_agent(
        {"id": 42, "extra": {"codex_fingerprint_seed": seed}},
        DEFAULT_CODEX_USER_AGENT,
        "0.179.0",
    )
    assert ua_with_seed == expected_ua

    # 2. Fallback to id:<account_id> when seed is missing or non-canonical
    digest_id42 = hashlib.sha256(b"sub2api:codex-persona:v1:id:42").digest()
    expected_id42_idx = int.from_bytes(digest_id42[:8], "big") % len(CODEX_ACCOUNT_PERSONA_SUFFIXES)
    assert expected_id42_idx == 4
    expected_id42_ua = f"codex_cli_rs/0.179.0{CODEX_ACCOUNT_PERSONA_SUFFIXES[4]}"
    assert (
        resolve_codex_account_user_agent({"id": 42, "extra": {}}, DEFAULT_CODEX_USER_AGENT, "0.179.0")
        == expected_id42_ua
    )
    assert (
        resolve_codex_account_user_agent(
            {"id": 42, "extra": {"codex_fingerprint_seed": "not-a-valid-seed"}},
            DEFAULT_CODEX_USER_AGENT,
            "0.179.0",
        )
        == expected_id42_ua
    )

    # 3. Fallback to configured_ua when neither valid seed nor positive account_id exists
    configured = "codex_cli_rs/0.179.0 (CustomFallback; x86_64) xterm-256color"
    assert resolve_codex_account_user_agent({}, configured, "0.179.0") == configured
    assert resolve_codex_account_user_agent({"id": 0, "extra": {}}, configured, "0.179.0") == configured
    assert resolve_codex_account_user_agent({"id": -1, "extra": {}}, configured, "0.179.0") == configured

    # 4. Different seeds distribute across the entire 10-entry persona pool
    observed_uas = {
        resolve_codex_account_user_agent(
            {"id": i, "extra": {"codex_fingerprint_seed": derive_stable_uuidv4(f"persona-diversity-{i}")}},
            DEFAULT_CODEX_USER_AGENT,
            "0.179.0",
        )
        for i in range(1, 101)
    }
    expected_all_pool_uas = {f"codex_cli_rs/0.179.0{s}" for s in CODEX_ACCOUNT_PERSONA_SUFFIXES}
    assert observed_uas == expected_all_pool_uas

    # 5. Admin per-account UA overrides (credentials.user_agent matching Go GetOpenAIUserAgent,
    #    extra.openai_user_agent, extra.user_agent) are respected and rebuilt cleanly with client_version
    assert (
        resolve_codex_account_user_agent(
            {
                "id": 42,
                "credentials": {"user_agent": "codex_cli_rs/0.146.0 (Mac OS 15.1.0; arm64) WarpTerminal"},
                "extra": {"codex_fingerprint_seed": seed},
            },
            DEFAULT_CODEX_USER_AGENT,
            "0.179.0",
        )
        == "codex_cli_rs/0.179.0 (Mac OS 15.1.0; arm64) WarpTerminal"
    )
    assert (
        resolve_codex_account_user_agent(
            {
                "id": 42,
                "extra": {
                    "codex_fingerprint_seed": seed,
                    "openai_user_agent": "codex_cli_rs/0.150.0 (Ubuntu 24.04; x86_64) kitty",
                },
            },
            DEFAULT_CODEX_USER_AGENT,
            "0.179.0",
        )
        == "codex_cli_rs/0.179.0 (Ubuntu 24.04; x86_64) kitty"
    )
    assert (
        resolve_codex_account_user_agent(
            {
                "id": 42,
                "extra": {
                    "codex_fingerprint_seed": seed,
                    "user_agent": "codex-tui/0.146.0 (Mac OS 14.5; arm64) iTerm.app (codex-tui; 0.146.0)",
                },
            },
            DEFAULT_CODEX_USER_AGENT,
            "0.179.0",
        )
        == "codex_cli_rs/0.179.0 (Mac OS 14.5; arm64) iTerm.app"
    )

    # Invalid / non-Codex / header-injection overrides are rejected and fall back to persona pool
    for bad_override in (
        "Mozilla/5.0 (Windows NT 10.0; Win64; x64)",
        "codex_cli_rs/0.146.0 (Linux)\r\nX-Injected: bad",
        "codex_cli_rs/",
        "   ",
    ):
        assert (
            resolve_codex_account_user_agent(
                {
                    "id": 42,
                    "credentials": {"user_agent": bad_override},
                    "extra": {"codex_fingerprint_seed": seed, "openai_user_agent": bad_override},
                },
                DEFAULT_CODEX_USER_AGENT,
                "0.179.0",
            )
            == expected_ua
        )


@pytest.mark.asyncio
async def test_prober_wire_persona_stability_override_uuidv7_and_bridge_account_id(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Verify repeated probes keep identical per-account persona UA, respect admin overrides,
    emit UUIDv7 version nibble 7 on session/thread/client-request/turn IDs + UUIDv4 nibble 4
    on installation_id, and always attach X-Bridge-Account-Id: sub2api-<account_id>."""
    requests_log: list[httpx.Request] = []
    real_async_client = httpx.AsyncClient

    def fake_async_client(*args: Any, **kwargs: Any) -> httpx.AsyncClient:
        init_kwargs = {k: v for k, v in kwargs.items() if k not in ("proxy", "http2")}

        def handler(request: httpx.Request) -> httpx.Response:
            requests_log.append(request)
            return _make_sse_ok()

        return real_async_client(*args, transport=httpx.MockTransport(handler), **init_kwargs)

    monkeypatch.setattr(prober_module.httpx, "AsyncClient", fake_async_client)
    monkeypatch.setattr(prober_module, "HAS_CURL_CFFI", False)

    seed_a = "11111111-1111-4111-8111-111111111111"  # idx 8 -> Ubuntu 24.4.0; aarch64
    seed_b = derive_stable_uuidv4("different-persona-seed-b")
    while (
        resolve_codex_account_user_agent({"id": 2, "extra": {"codex_fingerprint_seed": seed_b}}, "", "0.179.0")
        == resolve_codex_account_user_agent({"id": 1, "extra": {"codex_fingerprint_seed": seed_a}}, "", "0.179.0")
    ):
        seed_b = derive_stable_uuidv4(f"different-persona-seed-{seed_b}")

    fake = FakeSub2APIClient()
    fake.accounts[1]["extra"]["codex_fingerprint_seed"] = seed_a
    fake.accounts[1]["extra"]["codex_fingerprint_mode"] = "session"
    fake.accounts[1]["extra"]["chatgpt_account_id"] = "acct_a"

    acc_b = copy.deepcopy(fake.accounts[1])
    acc_b["id"] = 77
    acc_b["name"] = "account-b"
    acc_b["extra"]["codex_fingerprint_seed"] = seed_b
    acc_b["extra"]["codex_fingerprint_mode"] = "full"
    acc_b["extra"]["chatgpt_account_id"] = "acct_b"
    fake.accounts[77] = acc_b

    acc_override = copy.deepcopy(fake.accounts[1])
    acc_override["id"] = 88
    acc_override["name"] = "account-override"
    acc_override["credentials"]["user_agent"] = "codex_cli_rs/0.146.0 (Mac OS 15.1.0; arm64) WezTerm"
    acc_override["extra"]["codex_fingerprint_mode"] = "full"
    fake.accounts[88] = acc_override

    prober = AccountProber(
        fake,
        codex_tls_bridge_url="http://codex-tls-bridge:8090",
        codex_tls_bridge_auth="bridge-secret",
    )
    q_ciallo = copy.deepcopy(DEFAULT_SETTINGS["questions"][0])

    # Repeated probes on account 1 (session mode) emit identical persona UA & UUIDv7/UUIDv4 versions
    r1 = await prober.probe_account(1, [q_ciallo], {"use_proxy": False})
    r2 = await prober.probe_account(1, [q_ciallo], {"use_proxy": False})
    assert r1[0].status == "normal" and r2[0].status == "normal"

    # Probe account 77 (full mode, different seed) and account 88 (admin override UA)
    r3 = await prober.probe_account(77, [q_ciallo], {"use_proxy": False})
    r4 = await prober.probe_account(88, [q_ciallo], {"use_proxy": False})
    assert r3[0].status == "normal" and r4[0].status == "normal"

    assert len(requests_log) == 4
    req_a1, req_a2, req_b, req_ovr = requests_log

    # Same account always emits byte-identical persona UA across repeated probes
    assert req_a1.headers["user-agent"] == req_a2.headers["user-agent"]
    assert req_a1.headers["user-agent"] == "codex_cli_rs/0.177.3 (Ubuntu 24.4.0; aarch64) xterm-256color"

    # Different account/seed emits its own deterministic persona UA
    expected_ua_b = resolve_codex_account_user_agent(fake.accounts[77], DEFAULT_CODEX_USER_AGENT, "0.177.3")
    assert req_b.headers["user-agent"] == expected_ua_b
    assert req_b.headers["user-agent"] != req_a1.headers["user-agent"]

    # Admin per-account UA override is respected and rebuilt with current client_version
    assert req_ovr.headers["user-agent"] == "codex_cli_rs/0.177.3 (Mac OS 15.1.0; arm64) WezTerm"
    assert req_ovr.headers["originator"] == "codex_cli_rs"
    assert req_ovr.headers["version"] == "0.177.3"

    # Verify X-Bridge-Account-Id + UUIDv7 (nibble '7') + UUIDv4 installation_id (nibble '4') on ALL requests
    for req, expected_acct_id in ((req_a1, 1), (req_a2, 1), (req_b, 77), (req_ovr, 88)):
        assert req.headers["X-Bridge-Account-Id"] == f"sub2api-{expected_acct_id}"
        body = json.loads(req.content.decode("utf-8"))
        turn_meta = json.loads(req.headers["x-codex-turn-metadata"])
        cm = body["client_metadata"]

        for v7_val in (
            req.headers["session-id"],
            req.headers["thread-id"],
            req.headers["x-client-request-id"],
            turn_meta["turn_id"],
            turn_meta["session_id"],
            turn_meta["thread_id"],
            cm["turn_id"],
            body["prompt_cache_key"],
        ):
            parsed = _assert_valid_lowercase_uuidv7(v7_val)
            assert parsed.version == 7
            assert v7_val.split("-")[2][0] == "7"

        for v4_val in (turn_meta["installation_id"], cm["x-codex-installation-id"]):
            parsed_v4 = uuid.UUID(v4_val)
            assert v4_val == str(parsed_v4)
            assert parsed_v4.version == 4
            assert parsed_v4.variant == uuid.RFC_4122
            assert v4_val.split("-")[2][0] == "4"


# ======================================================================
# 5. Sub2APIClient.batch_usage Lightweight In-Memory Caching
# ======================================================================
@pytest.mark.asyncio
async def test_sub2api_client_batch_usage_caches_non_forced_reads_and_respects_force_and_chunk_errors() -> None:
    calls: list[tuple[list[int], bool]] = []
    version = 1

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/api/v1/admin/accounts/usage/batch":
            body = json.loads(request.content.decode("utf-8"))
            ids = body["account_ids"]
            force = bool(body["force"])
            calls.append((ids, force))
            if 99 in ids and version == 1:
                return httpx.Response(504, json={"message": "timeout on chunk"})
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": {
                        str(aid): {"five_hour": {"used_percentage": float(aid + version * 100)}}
                        for aid in ids
                        if aid != 5  # Account 5 intentionally has no usage entry (cached as None)
                    },
                },
            )
        return httpx.Response(404)

    client = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client.batch_usage_cache_ttl = 10.0
    client._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler))

    try:
        # 1. Cold read fetches [1, 2, 5]
        r1 = await client.batch_usage([1, 2, 5], force=False)
        assert len(calls) == 1
        assert calls[0] == ([1, 2, 5], False)
        assert set(r1.keys()) == {1, 2}
        assert r1[1]["five_hour"]["used_percentage"] == 101.0

        # Mutating caller's dict must not corrupt cached dict
        r1[1]["five_hour"]["used_percentage"] = 999.0

        # 2. Immediate second non-forced read -> 100% cache hit (0 extra HTTP calls, even for empty account 5!)
        r2 = await client.batch_usage([1, 2, 5], force=False)
        assert len(calls) == 1
        assert r2[1]["five_hour"]["used_percentage"] == 101.0

        # 3. Partial cache hit: request [1, 2, 3] -> ONLY fetches missing [3]!
        r3 = await client.batch_usage([1, 2, 3], force=False)
        assert len(calls) == 2
        assert calls[1] == ([3], False)
        assert set(r3.keys()) == {1, 2, 3}
        assert r3[3]["five_hour"]["used_percentage"] == 103.0

        # 4. Forced refresh bypasses cache AND updates cached value for subsequent reads
        version = 2
        r4 = await client.batch_usage([1], force=True)
        assert len(calls) == 3
        assert calls[2] == ([1], True)
        assert r4[1]["five_hour"]["used_percentage"] == 201.0

        r5 = await client.batch_usage([1], force=False)
        assert len(calls) == 3  # Served fresh value from updated cache!
        assert r5[1]["five_hour"]["used_percentage"] == 201.0

        # 5. Failed chunk (containing 99) is NOT cached and retries on next call
        version = 1
        client.clear_batch_usage_cache()
        r_partial = await client.batch_usage([1, 99], force=False, chunk_size=1)
        assert set(r_partial.keys()) == {1}
        calls_before_retry = len(calls)

        version = 2
        r_retry = await client.batch_usage([1, 99], force=False, chunk_size=1)
        # Only 99 was uncached and retried! 1 stayed cached!
        assert len(calls) == calls_before_retry + 1
        assert calls[-1] == ([99], False)
        assert set(r_retry.keys()) == {1, 99}
    finally:
        await client.close()
