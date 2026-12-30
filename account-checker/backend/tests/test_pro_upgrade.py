from __future__ import annotations

import copy
from datetime import datetime, timedelta, timezone
from pathlib import Path

import httpx
import pytest

from app.database import DEFAULT_SETTINGS, Database
from app.pro_upgrade import (
    HKT_TZ,
    compute_pro_upgrade_status,
    detect_account_auto_tier,
    normalize_pro_baseline_input,
    normalize_pro_tier_override,
    parse_hkt_datetime,
    resolve_account_tier,
)
from app.sub2api_client import Sub2APIClient
from app.utils import extract_account_plan_type


def _default_settings(**pro_overrides) -> dict:
    settings = copy.deepcopy(DEFAULT_SETTINGS)
    settings["pro_upgrade"].update(pro_overrides)
    return settings


def _openai_oauth_account(
    *,
    account_id: int = 1,
    created_at: str = "2026-12-03T14:07:00Z",  # 2026-12-03 22:07 HKT
    plan_type: str = "plus",
    platform: str = "openai",
    acc_type: str = "oauth",
    use_chatgpt_plan_key: bool = False,
) -> dict:
    extra = {"chatgpt_plan_type": plan_type} if use_chatgpt_plan_key else {"plan_type": plan_type}
    return {
        "id": account_id,
        "name": f"acc-{account_id}",
        "platform": platform,
        "type": acc_type,
        "created_at": created_at,
        "extra": extra,
    }


def test_parse_and_normalize_hkt_datetime_inputs() -> None:
    dt_date = parse_hkt_datetime("2026-12-03")
    assert dt_date == datetime(2026, 12, 3, 0, 0, 0, tzinfo=HKT_TZ)

    dt_local = parse_hkt_datetime("2026-12-03 22:07")
    assert dt_local == datetime(2026, 12, 3, 22, 7, 0, tzinfo=HKT_TZ)

    dt_local_sec = parse_hkt_datetime("2026-12-03 22:07:45")
    assert dt_local_sec == datetime(2026, 12, 3, 22, 7, 45, tzinfo=HKT_TZ)

    dt_utc = parse_hkt_datetime("2026-12-03T14:07:00Z")
    assert dt_utc == datetime(2026, 12, 3, 22, 7, 0, tzinfo=HKT_TZ)

    assert normalize_pro_baseline_input(None) is None
    assert normalize_pro_baseline_input("") is None
    assert normalize_pro_baseline_input("   ") is None
    assert normalize_pro_baseline_input("2026-12-03") == "2026-12-03"
    assert normalize_pro_baseline_input("2026-12-03 22:07") == "2026-12-03 22:07"
    assert normalize_pro_baseline_input("2026-12-03T14:07:00Z") == "2026-12-03 22:07"
    assert normalize_pro_baseline_input("2026-12-03T22:07:00+08:00") == "2026-12-03 22:07"

    for bad in ("not-a-date", "2026-02-30", "2026-13-01", "2026/12/03", "20261203"):
        with pytest.raises(ValueError):
            normalize_pro_baseline_input(bad)


def test_hkt_midnight_calendar_day_boundary() -> None:
    acc = _openai_oauth_account(created_at="2026-12-03T14:07:00Z")  # 12-03 22:07 HKT
    st = {"health_state": "normal", "pro_baseline_at": None}
    settings = _default_settings(required_days=8, day_calc_mode="calendar_days")

    # 2026-12-10 23:55 HKT -> 7 calendar days -> tracking (remaining 1 day)
    before_midnight = datetime(2026, 12, 10, 23, 55, 0, tzinfo=HKT_TZ)
    res_before = compute_pro_upgrade_status(acc, st, {}, {}, settings, now=before_midnight)
    assert res_before["enabled"] is True
    assert res_before["status"] == "tracking"
    assert res_before["current_tier"] == "plus"
    assert res_before["target_tier"] == "pro200"
    assert res_before["tier_source"] == "auto"
    assert res_before["required_days"] == 8
    assert res_before["clean_days"] == 7
    assert res_before["remaining_days"] == 1
    assert res_before["is_custom_baseline"] is False
    assert res_before["baseline_at_hkt"] == "2026-12-03 22:07"
    assert res_before["clean_since_hkt"] == "2026-12-03 22:07"
    assert res_before["eligible_date_hkt"] == "2026-12-11"
    assert res_before["eligible_at_hkt"] == "2026-12-11 00:00 HKT"

    # 2026-12-11 00:05 HKT -> 8 calendar days -> eligible for pro200!
    after_midnight = datetime(2026, 12, 11, 0, 5, 0, tzinfo=HKT_TZ)
    res_after = compute_pro_upgrade_status(acc, st, {}, {}, settings, now=after_midnight)
    assert res_after["status"] == "eligible"
    assert res_after["current_tier"] == "plus"
    assert res_after["target_tier"] == "pro200"
    assert res_after["clean_days"] == 8
    assert res_after["remaining_days"] == 0
    assert res_after["eligible_date_hkt"] == "2026-12-11"
    assert res_after["eligible_at_hkt"] == "2026-12-11 00:00 HKT"


def test_exact_hours_mode() -> None:
    acc = _openai_oauth_account(created_at="2026-12-03T14:07:00Z")  # 12-03 22:07 HKT
    st = {"health_state": "normal"}
    settings = _default_settings(required_days=8, day_calc_mode="exact_hours")

    # 2026-12-11 00:05 HKT is only ~169.97h (< 192h) -> tracking
    t_early = datetime(2026, 12, 11, 0, 5, 0, tzinfo=HKT_TZ)
    r_early = compute_pro_upgrade_status(acc, st, {}, {}, settings, now=t_early)
    assert r_early["status"] == "tracking"
    assert r_early["clean_days"] == 7
    assert r_early["remaining_days"] == 1
    assert r_early["eligible_date_hkt"] == "2026-12-11"
    assert r_early["eligible_at_hkt"] == "2026-12-11 22:07 HKT"

    # 2026-12-11 22:07 HKT is exact 192.0h -> eligible
    t_exact = datetime(2026, 12, 11, 22, 7, 0, tzinfo=HKT_TZ)
    r_exact = compute_pro_upgrade_status(acc, st, {}, {}, settings, now=t_exact)
    assert r_exact["status"] == "eligible"
    assert r_exact["clean_days"] == 8
    assert r_exact["clean_hours"] == 192.0
    assert r_exact["remaining_days"] == 0


def test_degraded_probe_502_and_ops_502_resets() -> None:
    acc = _openai_oauth_account(created_at="2026-11-20T00:00:00Z")
    st = {"health_state": "normal"}
    now_hkt = datetime(2026, 12, 11, 10, 0, 0, tzinfo=HKT_TZ)

    # 1. Degraded reset
    res_deg = compute_pro_upgrade_status(
        acc,
        st,
        {"last_degraded_at": "2026-12-05T08:00:00Z", "degraded_count": 1},
        {},
        _default_settings(),
        now=now_hkt,
    )
    assert res_deg["status"] == "tracking"
    assert res_deg["clean_days"] == 6
    assert res_deg["remaining_days"] == 2
    assert res_deg["last_reset_reason"] == "降智"
    assert res_deg["last_reset_at_hkt"] == "2026-12-05 16:00"
    assert res_deg["clean_since_hkt"] == "2026-12-05 16:00"
    assert res_deg["eligible_date_hkt"] == "2026-12-13"

    # When reset_on_degraded=False, degraded does not reset
    res_no_deg = compute_pro_upgrade_status(
        acc,
        st,
        {"last_degraded_at": "2026-12-05T08:00:00Z", "degraded_count": 1},
        {},
        _default_settings(reset_on_degraded=False),
        now=now_hkt,
    )
    assert res_no_deg["status"] == "eligible"
    assert res_no_deg["last_reset_reason"] is None

    # 2. Probe 502 reset
    res_p502 = compute_pro_upgrade_status(
        acc,
        st,
        {"last_probe_502_at": "2026-12-06T02:30:00Z", "probe_502_count": 2},
        {},
        _default_settings(),
        now=now_hkt,
    )
    assert res_p502["status"] == "tracking"
    assert res_p502["clean_days"] == 5
    assert res_p502["last_reset_reason"] == "探测 502"
    assert res_p502["last_reset_at_hkt"] == "2026-12-06 10:30"

    # 3. Ops upstream 502 reset (newer than probe 502 -> picks ops 502)
    res_ops502 = compute_pro_upgrade_status(
        acc,
        st,
        {"last_probe_502_at": "2026-12-06T02:30:00Z", "probe_502_count": 1},
        {"last_at": "2026-12-08T12:00:00Z", "count": 3, "last_message": "upstream bad gateway"},
        _default_settings(),
        now=now_hkt,
    )
    assert res_ops502["status"] == "tracking"
    assert res_ops502["clean_days"] == 3
    assert res_ops502["last_reset_reason"] == "生产上游 502"
    assert res_ops502["last_reset_at_hkt"] == "2026-12-08 20:00"

    # When include_sub2api_ops_502=False, ops 502 is ignored and falls back to probe 502
    res_no_ops = compute_pro_upgrade_status(
        acc,
        st,
        {"last_probe_502_at": "2026-12-06T02:30:00Z", "probe_502_count": 1},
        {"last_at": "2026-12-08T12:00:00Z", "count": 3, "last_message": "upstream bad gateway"},
        _default_settings(include_sub2api_ops_502=False),
        now=now_hkt,
    )
    assert res_no_ops["last_reset_reason"] == "探测 502"
    assert res_no_ops["clean_days"] == 5


def test_503_warning_vs_reset_on_503() -> None:
    acc = _openai_oauth_account(created_at="2026-12-01T00:00:00Z")
    st = {"health_state": "normal"}
    now_hkt = datetime(2026, 12, 11, 10, 0, 0, tzinfo=HKT_TZ)
    signals = {"last_503_at": "2026-12-09T04:00:00Z", "count_503": 4}

    # Default reset_on_503=False -> warning only, still eligible
    r_warn = compute_pro_upgrade_status(acc, st, signals, {}, _default_settings(reset_on_503=False), now=now_hkt)
    assert r_warn["status"] == "eligible"
    assert r_warn["clean_days"] == 10
    assert r_warn["last_reset_reason"] is None
    assert r_warn["has_503_warning"] is True
    assert r_warn["count_503"] == 4

    # When reset_on_503=True -> 503 resets the clean streak
    r_reset = compute_pro_upgrade_status(acc, st, signals, {}, _default_settings(reset_on_503=True), now=now_hkt)
    assert r_reset["status"] == "tracking"
    assert r_reset["clean_days"] == 2
    assert r_reset["remaining_days"] == 6
    assert r_reset["last_reset_reason"] == "上游 503"
    assert r_reset["last_reset_at_hkt"] == "2026-12-09 12:00"
    assert r_reset["has_503_warning"] is True
    assert r_reset["count_503"] == 4


def test_custom_pro_baseline_at_ignores_older_events() -> None:
    acc = _openai_oauth_account(created_at="2026-11-01T00:00:00Z")
    st = {"health_state": "normal", "pro_baseline_at": "2026-12-03"}
    now_hkt = datetime(2026, 12, 11, 1, 0, 0, tzinfo=HKT_TZ)
    # Degraded on 2026-12-01 (BEFORE custom baseline 2026-12-03) -> ignored!
    signals = {"last_degraded_at": "2026-12-01T10:00:00Z", "degraded_count": 2, "last_503_at": "2026-12-02T00:00:00Z", "count_503": 1}

    res = compute_pro_upgrade_status(acc, st, signals, {}, _default_settings(), now=now_hkt)
    assert res["status"] == "eligible"
    assert res["is_custom_baseline"] is True
    assert res["baseline_at_hkt"] == "2026-12-03 00:00"
    assert res["clean_since_hkt"] == "2026-12-03 00:00"
    assert res["clean_days"] == 8
    assert res["last_reset_reason"] is None
    assert res["has_503_warning"] is False
    assert res["count_503"] == 1


@pytest.mark.parametrize("blocked_state", ["quarantined", "minor_degraded", "degraded", "manual_hold"])
def test_blocked_health_states_never_marked_eligible(blocked_state: str) -> None:
    acc = _openai_oauth_account(created_at="2026-11-01T00:00:00Z")
    st = {"health_state": blocked_state}
    now_hkt = datetime(2026, 12, 11, 10, 0, 0, tzinfo=HKT_TZ)

    res = compute_pro_upgrade_status(acc, st, {}, {}, _default_settings(), now=now_hkt)
    assert res["status"] == "blocked"
    assert res["clean_days"] >= 8


def test_already_pro_and_not_applicable_and_disabled() -> None:
    now_hkt = datetime(2026, 12, 11, 10, 0, 0, tzinfo=HKT_TZ)
    st = {"health_state": "normal"}

    # Pro / Pro200 now tracks toward Pro500 (created 2026-12-03 -> 8 clean days -> eligible for pro500)
    acc_pro1 = _openai_oauth_account(plan_type="pro")
    r_pro1 = compute_pro_upgrade_status(acc_pro1, st, {}, {}, _default_settings(), now=now_hkt)
    assert r_pro1["status"] == "eligible"
    assert r_pro1["current_tier"] == "pro200"
    assert r_pro1["target_tier"] == "pro500"
    assert r_pro1["tier_source"] == "auto"
    assert r_pro1["clean_days"] == 8
    assert r_pro1["remaining_days"] == 0

    acc_pro2 = _openai_oauth_account(plan_type="PRO200", use_chatgpt_plan_key=True)
    r_pro2 = compute_pro_upgrade_status(acc_pro2, st, {}, {}, _default_settings(), now=now_hkt)
    assert r_pro2["status"] == "eligible"
    assert r_pro2["current_tier"] == "pro200"
    assert r_pro2["target_tier"] == "pro500"

    # Pro500 variants (maxed out) -> already_pro with target_tier=None
    for p500 in ("promax", "pro500", "pro_500", "PRO-500", "pro_max", "pro_20x"):
        acc_p500 = _openai_oauth_account(plan_type=p500)
        r_p500 = compute_pro_upgrade_status(acc_p500, st, {}, {}, _default_settings(), now=now_hkt)
        assert r_p500["status"] == "already_pro"
        assert r_p500["current_tier"] == "pro500"
        assert r_p500["target_tier"] is None
        assert r_p500["tier_source"] == "auto"
        assert r_p500["clean_days"] == 0
        assert r_p500["remaining_days"] == 0

    # Pro100 wire value ("prolite") -> tracks toward Pro200
    acc_p100 = _openai_oauth_account(plan_type="prolite")
    r_p100 = compute_pro_upgrade_status(acc_p100, st, {}, {}, _default_settings(), now=now_hkt)
    assert r_p100["status"] == "eligible"
    assert r_p100["current_tier"] == "pro100"
    assert r_p100["target_tier"] == "pro200"
    assert r_p100["tier_source"] == "auto"
    assert r_p100["clean_days"] == 8
    assert r_p100["remaining_days"] == 0

    # Manual override to pro500 -> already_pro with tier_source="override"
    acc_plus_ovr = _openai_oauth_account(plan_type="plus")
    r_ovr500 = compute_pro_upgrade_status(
        acc_plus_ovr,
        {"health_state": "normal", "pro_tier_override": "pro500"},
        {},
        {},
        _default_settings(),
        now=now_hkt,
    )
    assert r_ovr500["status"] == "already_pro"
    assert r_ovr500["current_tier"] == "pro500"
    assert r_ovr500["target_tier"] is None
    assert r_ovr500["tier_source"] == "override"
    assert r_ovr500["clean_days"] == 0
    assert r_ovr500["remaining_days"] == 0

    # Non-OpenAI or non-OAuth -> not_applicable, current_tier="other"
    acc_claude = _openai_oauth_account(platform="anthropic", acc_type="oauth")
    r_claude = compute_pro_upgrade_status(acc_claude, st, {}, {}, _default_settings(), now=now_hkt)
    assert r_claude["status"] == "not_applicable"
    assert r_claude["current_tier"] == "other"
    assert r_claude["target_tier"] is None
    assert r_claude["tier_source"] == "auto"

    acc_apikey = _openai_oauth_account(platform="openai", acc_type="apikey")
    r_apikey = compute_pro_upgrade_status(acc_apikey, st, {}, {}, _default_settings(), now=now_hkt)
    assert r_apikey["status"] == "not_applicable"
    assert r_apikey["current_tier"] == "other"
    assert r_apikey["target_tier"] is None

    # Feature disabled -> enabled=False, not_applicable
    acc_plus = _openai_oauth_account(created_at="2026-11-01T00:00:00Z")
    r_dis = compute_pro_upgrade_status(acc_plus, st, {}, {}, _default_settings(enabled=False), now=now_hkt)
    assert r_dis["enabled"] is False
    assert r_dis["status"] == "not_applicable"
    assert r_dis["current_tier"] == "plus"
    assert r_dis["target_tier"] is None


def test_extract_plan_type_and_tier_resolution_and_override_normalization() -> None:
    # Longest tokens matched first in name fallback & normalized cleanly
    assert extract_account_plan_type({"name": "acc pro500 alpha"}) == "pro500"
    assert extract_account_plan_type({"name": "acc PRO_500 beta"}) == "pro500"
    assert extract_account_plan_type({"name": "acc pro-500 gamma"}) == "pro500"
    assert extract_account_plan_type({"name": "acc promax omega"}) == "pro500"
    assert extract_account_plan_type({"name": "acc pro_max omega"}) == "pro500"
    assert extract_account_plan_type({"name": "acc pro200 delta"}) == "pro200"
    assert extract_account_plan_type({"name": "acc pro_200 eps"}) == "pro200"
    assert extract_account_plan_type({"name": "acc pro-200 zeta"}) == "pro200"
    assert extract_account_plan_type({"name": "acc prolite one"}) == "pro100"
    assert extract_account_plan_type({"name": "acc PRO_LITE two"}) == "pro100"
    assert extract_account_plan_type({"name": "acc pro-lite three"}) == "pro100"
    assert extract_account_plan_type({"name": "acc pro100 four"}) == "pro100"
    assert extract_account_plan_type({"name": "acc pro_100 five"}) == "pro100"
    assert extract_account_plan_type({"name": "acc pro-100 six"}) == "pro100"
    assert extract_account_plan_type({"name": "acc pro eta"}) == "pro"
    assert extract_account_plan_type({"extra": {"plan_type": "prolite"}}) == "pro100"
    assert extract_account_plan_type({"extra": {"plan_type": "promax"}}) == "pro500"
    assert extract_account_plan_type({"extra": {"plan_type": "pro"}}) == "pro"
    assert extract_account_plan_type({"name": "prod-acc user@pro.com"}) == ""

    # credentials.plan_type checked after extra
    acc_cred_only = {
        "platform": "openai",
        "type": "oauth",
        "name": "unnamed-acc",
        "extra": {},
        "credentials": {"plan_type": "pro_500"},
    }
    assert extract_account_plan_type(acc_cred_only) == "pro500"
    assert detect_account_auto_tier(acc_cred_only) == "pro500"

    acc_extra_wins = {
        "platform": "openai",
        "type": "oauth",
        "name": "acc pro500",
        "extra": {"plan_type": "pro_200"},
        "credentials": {"plan_type": "pro500"},
    }
    assert extract_account_plan_type(acc_extra_wins) == "pro200"
    assert resolve_account_tier(acc_extra_wins, {}) == ("pro200", "auto")

    # All pro100, pro200, and pro500 wire values & aliases
    for tok in ("prolite", "pro_lite", "pro-lite", "pro100", "pro_100", "pro-100"):
        assert resolve_account_tier(_openai_oauth_account(plan_type=tok), {}) == ("pro100", "auto")
    for tok in ("pro", "pro200", "pro_200", "pro-200", "pro_5x"):
        assert resolve_account_tier(_openai_oauth_account(plan_type=tok), {}) == ("pro200", "auto")
    for tok in ("promax", "pro500", "pro_500", "pro-500", "pro_max", "pro_20x"):
        assert resolve_account_tier(_openai_oauth_account(plan_type=tok), {}) == ("pro500", "auto")
    for tok in ("plus", "", "free"):
        assert resolve_account_tier(_openai_oauth_account(plan_type=tok), {}) == ("plus", "auto")

    # Manual override wins on openai+oauth, ignored on non-openai/non-oauth
    assert resolve_account_tier(_openai_oauth_account(plan_type="plus"), {"pro_tier_override": "pro100"}) == (
        "pro100",
        "override",
    )
    assert resolve_account_tier(_openai_oauth_account(plan_type="plus"), {"pro_tier_override": "pro200"}) == (
        "pro200",
        "override",
    )
    assert resolve_account_tier(_openai_oauth_account(plan_type="pro"), {"pro_tier_override": "plus"}) == (
        "plus",
        "override",
    )
    assert resolve_account_tier(
        _openai_oauth_account(platform="anthropic", acc_type="apikey"),
        {"pro_tier_override": "pro200"},
    ) == ("other", "auto")

    # Override normalization
    assert normalize_pro_tier_override(None) is None
    assert normalize_pro_tier_override("") is None
    assert normalize_pro_tier_override("   ") is None
    assert normalize_pro_tier_override("auto") is None
    assert normalize_pro_tier_override("AUTO") is None
    assert normalize_pro_tier_override("Plus") == "plus"
    assert normalize_pro_tier_override("PRO100") == "pro100"
    assert normalize_pro_tier_override("PRO200") == "pro200"
    assert normalize_pro_tier_override("pro500") == "pro500"
    for bad in ("pro", "prolite", "promax", "team", "enterprise", "pro1000"):
        with pytest.raises(ValueError):
            normalize_pro_tier_override(bad)


def test_detect_account_auto_tier_name_heuristics_priority_and_false_positive_guards() -> None:
    def _acc_no_plan(name: str, extra: dict | None = None) -> dict:
        return {
            "id": 99,
            "name": name,
            "platform": "openai",
            "type": "oauth",
            "extra": extra or {},
        }

    # Heuristic name matching when explicit plan_type is absent
    assert detect_account_auto_tier(_acc_no_plan("14 prolite user@example.com")) == "pro100"
    assert detect_account_auto_tier(_acc_no_plan("acc-pro-lite-01")) == "pro100"
    assert detect_account_auto_tier(_acc_no_plan("acc_pro_100_02")) == "pro100"
    assert detect_account_auto_tier(_acc_no_plan("中文pro100测试")) == "pro100"
    assert detect_account_auto_tier(_acc_no_plan("14 pro user@example.com")) == "pro200"
    assert detect_account_auto_tier(_acc_no_plan("pro-200-main")) == "pro200"
    assert detect_account_auto_tier(_acc_no_plan("acc_promax_01")) == "pro500"
    assert detect_account_auto_tier(_acc_no_plan("14 pro-max user@example.com")) == "pro500"
    assert detect_account_auto_tier(_acc_no_plan("pro500-pool")) == "pro500"

    # Priority order: pro500 > pro200 > pro100 > plus
    assert detect_account_auto_tier(_acc_no_plan("acc prolite upgraded pro200")) == "pro200"
    assert detect_account_auto_tier(_acc_no_plan("acc pro100 pro200 promax")) == "pro500"

    # Explicit plan_type always takes precedence over account_name (including explicit plus!)
    assert detect_account_auto_tier(_acc_no_plan("pro500-legacy", extra={"plan_type": "plus"})) == "plus"
    assert detect_account_auto_tier(_acc_no_plan("pro500-legacy", extra={"plan_type": "prolite"})) == "pro100"
    assert detect_account_auto_tier(_acc_no_plan("prolite-legacy", extra={"plan_type": "promax"})) == "pro500"

    # False-positive guards: substrings & email domains must NOT match pro tiers
    for safe_name in (
        "prod-acc-01",
        "proxy-node-02",
        "project-alpha",
        "profile-beta",
        "mypro-01",
        "pro1000-acc",
        "pro2000-acc",
        "pro5000-acc",
        "14 plus user@pro.com",
        "user@promax.example.com",
        "user@prolite.example.com",
    ):
        assert detect_account_auto_tier(_acc_no_plan(safe_name)) == "plus", safe_name


def test_pro100_to_pro200_tracking_blocked_eligible_and_baseline_priority() -> None:
    now_hkt = datetime(2026, 12, 11, 10, 0, 0, tzinfo=HKT_TZ)
    # Use different required_days vs pro500_required_days to confirm pro100 reuses required_days
    settings = _default_settings(required_days=8, pro500_required_days=14)

    # 1. Pro100 (prolite) tracking toward Pro200 (< 8 days)
    acc_recent = _openai_oauth_account(created_at="2026-12-06T00:00:00Z", plan_type="prolite")
    r_track = compute_pro_upgrade_status(acc_recent, {"health_state": "normal"}, {}, {}, settings, now=now_hkt)
    assert r_track["status"] == "tracking"
    assert r_track["current_tier"] == "pro100"
    assert r_track["target_tier"] == "pro200"
    assert r_track["required_days"] == 8
    assert r_track["clean_days"] == 5
    assert r_track["remaining_days"] == 3

    # 2. Pro100 eligible after >= required_days (even though < pro500_required_days)
    acc_10d = _openai_oauth_account(created_at="2026-12-01T00:00:00Z", plan_type="prolite")
    r_elig = compute_pro_upgrade_status(acc_10d, {"health_state": "normal"}, {}, {}, settings, now=now_hkt)
    assert r_elig["status"] == "eligible"
    assert r_elig["current_tier"] == "pro100"
    assert r_elig["target_tier"] == "pro200"
    assert r_elig["required_days"] == 8
    assert r_elig["clean_days"] == 10
    assert r_elig["remaining_days"] == 0

    # 3. Pro100 blocked when quarantined / degraded / minor_degraded
    r_blocked = compute_pro_upgrade_status(
        acc_10d, {"health_state": "quarantined"}, {}, {}, settings, now=now_hkt
    )
    assert r_blocked["status"] == "blocked"
    assert r_blocked["current_tier"] == "pro100"
    assert r_blocked["target_tier"] == "pro200"

    # 4. Pro100 baseline priority: pro_baseline_at > pro_tier_changed_at > created_at
    st_changed = {
        "health_state": "normal",
        "pro_baseline_at": None,
        "pro_tier_changed_at": "2026-12-10T01:00:00Z",  # 2026-12-10 09:00 HKT -> 1 day
    }
    r_changed = compute_pro_upgrade_status(acc_10d, st_changed, {}, {}, settings, now=now_hkt)
    assert r_changed["status"] == "tracking"
    assert r_changed["current_tier"] == "pro100"
    assert r_changed["target_tier"] == "pro200"
    assert r_changed["clean_days"] == 1
    assert r_changed["remaining_days"] == 7
    assert r_changed["baseline_at_hkt"] == "2026-12-10 09:00"
    assert r_changed["is_custom_baseline"] is False

    st_manual_wins = {
        "health_state": "normal",
        "pro_baseline_at": "2026-12-02",
        "pro_tier_changed_at": "2026-12-10T01:00:00Z",
    }
    r_manual = compute_pro_upgrade_status(acc_10d, st_manual_wins, {}, {}, settings, now=now_hkt)
    assert r_manual["status"] == "eligible"
    assert r_manual["current_tier"] == "pro100"
    assert r_manual["target_tier"] == "pro200"
    assert r_manual["is_custom_baseline"] is True
    assert r_manual["baseline_at_hkt"] == "2026-12-02 00:00"
    assert r_manual["clean_days"] == 9


def test_two_stage_pro200_to_pro500_tracking_eligible_resets_blocked_and_custom_days() -> None:
    now_hkt = datetime(2026, 12, 11, 10, 0, 0, tzinfo=HKT_TZ)
    settings = _default_settings(required_days=8, pro500_required_days=8)

    # 1. Pro200 < 8 clean days -> tracking toward pro500
    acc_pro_recent = _openai_oauth_account(created_at="2026-12-06T00:00:00Z", plan_type="pro")
    r_track = compute_pro_upgrade_status(acc_pro_recent, {"health_state": "normal"}, {}, {}, settings, now=now_hkt)
    assert r_track["status"] == "tracking"
    assert r_track["current_tier"] == "pro200"
    assert r_track["target_tier"] == "pro500"
    assert r_track["tier_source"] == "auto"
    assert r_track["clean_days"] == 5
    assert r_track["remaining_days"] == 3
    assert r_track["required_days"] == 8

    # 2. Pro200 via manual override on a Plus account, >= 8 clean days -> eligible for pro500
    acc_plus_old = _openai_oauth_account(created_at="2026-12-01T00:00:00Z", plan_type="plus")
    r_ovr_elig = compute_pro_upgrade_status(
        acc_plus_old,
        {"health_state": "normal", "pro_tier_override": "pro200"},
        {},
        {},
        settings,
        now=now_hkt,
    )
    assert r_ovr_elig["status"] == "eligible"
    assert r_ovr_elig["current_tier"] == "pro200"
    assert r_ovr_elig["target_tier"] == "pro500"
    assert r_ovr_elig["tier_source"] == "override"
    assert r_ovr_elig["clean_days"] == 10
    assert r_ovr_elig["remaining_days"] == 0

    # 3. Degraded / 502 resets Pro200 clean days; blocked health_state -> blocked
    acc_pro_old = _openai_oauth_account(created_at="2026-11-20T00:00:00Z", plan_type="pro200")
    r_reset = compute_pro_upgrade_status(
        acc_pro_old,
        {"health_state": "normal"},
        {"last_probe_502_at": "2026-12-09T02:00:00Z", "probe_502_count": 1},
        {},
        settings,
        now=now_hkt,
    )
    assert r_reset["status"] == "tracking"
    assert r_reset["current_tier"] == "pro200"
    assert r_reset["target_tier"] == "pro500"
    assert r_reset["clean_days"] == 2
    assert r_reset["remaining_days"] == 6
    assert r_reset["last_reset_reason"] == "探测 502"

    r_blocked = compute_pro_upgrade_status(
        acc_pro_old,
        {"health_state": "quarantined"},
        {"last_degraded_at": "2026-12-10T02:00:00Z", "degraded_count": 1},
        {},
        settings,
        now=now_hkt,
    )
    assert r_blocked["status"] == "blocked"
    assert r_blocked["current_tier"] == "pro200"
    assert r_blocked["target_tier"] == "pro500"
    assert r_blocked["clean_days"] == 1
    assert r_blocked["last_reset_reason"] == "降智"

    # 4. Separate pro500_required_days vs required_days
    custom_settings = _default_settings(required_days=8, pro500_required_days=12)
    acc_10d_plus = _openai_oauth_account(created_at="2026-12-01T00:00:00Z", plan_type="plus")
    acc_10d_pro = _openai_oauth_account(created_at="2026-12-01T00:00:00Z", plan_type="pro")
    r_plus_10 = compute_pro_upgrade_status(acc_10d_plus, {"health_state": "normal"}, {}, {}, custom_settings, now=now_hkt)
    r_pro_10 = compute_pro_upgrade_status(acc_10d_pro, {"health_state": "normal"}, {}, {}, custom_settings, now=now_hkt)
    assert r_plus_10["required_days"] == 8
    assert r_plus_10["status"] == "eligible"
    assert r_pro_10["required_days"] == 12
    assert r_pro_10["status"] == "tracking"
    assert r_pro_10["clean_days"] == 10
    assert r_pro_10["remaining_days"] == 2

    # Fallback when pro500_required_days is absent in settings
    legacy_settings = _default_settings(required_days=10)
    legacy_settings["pro_upgrade"].pop("pro500_required_days", None)
    r_pro_fallback = compute_pro_upgrade_status(
        acc_10d_pro, {"health_state": "normal"}, {}, {}, legacy_settings, now=now_hkt
    )
    assert r_pro_fallback["required_days"] == 10
    assert r_pro_fallback["status"] == "eligible"


def test_pro200_baseline_priority_pro_tier_changed_at_prevents_instant_pro500_eligibility() -> None:
    now_hkt = datetime(2026, 12, 11, 10, 0, 0, tzinfo=HKT_TZ)
    settings = _default_settings(required_days=8, pro500_required_days=8)

    # Account created 20 days ago, just auto-upgraded Plus -> Pro200 today!
    acc = _openai_oauth_account(created_at="2026-11-21T00:00:00Z", plan_type="pro")
    st_just_upgraded = {
        "health_state": "normal",
        "pro_baseline_at": None,
        "pro_tier_changed_at": "2026-12-11T01:00:00Z",  # 2026-12-11 09:00 HKT
    }
    # Earlier degraded event from Plus era (before pro_tier_changed_at) should be ignored
    old_signals = {"last_degraded_at": "2026-12-05T00:00:00Z", "degraded_count": 1}

    r_day0 = compute_pro_upgrade_status(acc, st_just_upgraded, old_signals, {}, settings, now=now_hkt)
    assert r_day0["status"] == "tracking"
    assert r_day0["current_tier"] == "pro200"
    assert r_day0["target_tier"] == "pro500"
    assert r_day0["clean_days"] == 0
    assert r_day0["remaining_days"] == 8
    assert r_day0["is_custom_baseline"] is False
    assert r_day0["baseline_at_hkt"] == "2026-12-11 09:00"
    assert r_day0["last_reset_reason"] is None

    # 8 calendar days later -> eligible for pro500
    r_day8 = compute_pro_upgrade_status(
        acc, st_just_upgraded, old_signals, {}, settings, now=datetime(2026, 12, 19, 0, 5, 0, tzinfo=HKT_TZ)
    )
    assert r_day8["status"] == "eligible"
    assert r_day8["clean_days"] == 8
    assert r_day8["remaining_days"] == 0

    # Priority 1: Manual pro_baseline_at overrides pro_tier_changed_at
    st_manual_base = {
        "health_state": "normal",
        "pro_baseline_at": "2026-12-02",
        "pro_tier_changed_at": "2026-12-11T01:00:00Z",
    }
    r_manual = compute_pro_upgrade_status(acc, st_manual_base, {}, {}, settings, now=now_hkt)
    assert r_manual["status"] == "eligible"
    assert r_manual["is_custom_baseline"] is True
    assert r_manual["baseline_at_hkt"] == "2026-12-02 00:00"
    assert r_manual["clean_days"] == 9

    # For Plus accounts, pro_tier_changed_at is NOT used (falls back to created_at)
    acc_plus = _openai_oauth_account(created_at="2026-11-21T00:00:00Z", plan_type="plus")
    r_plus_ignores = compute_pro_upgrade_status(acc_plus, st_just_upgraded, {}, {}, settings, now=now_hkt)
    assert r_plus_ignores["current_tier"] == "plus"
    assert r_plus_ignores["status"] == "eligible"
    assert r_plus_ignores["baseline_at_hkt"] == "2026-11-21 08:00"


@pytest.mark.asyncio
async def test_sub2api_client_get_upstream_502_by_account_filters_concurrency_paginates_caches_and_degrades() -> None:
    calls: list[tuple[str, dict[str, str]]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        params = dict(request.url.params)
        calls.append((request.url.path, params))
        if request.url.path == "/api/v1/admin/ops/upstream-errors":
            page = int(params.get("page", "1"))
            if page == 1:
                return httpx.Response(
                    200,
                    json={
                        "code": 0,
                        "data": {
                            "pages": 2,
                            "items": [
                                {
                                    "id": 1001,
                                    "account_id": 10,
                                    "status_code": 502,
                                    "message": "Concurrency limit exceeded for account",
                                    "created_at": "2026-12-09T09:00:00Z",
                                },
                                {
                                    "id": 1002,
                                    "account_id": 10,
                                    "status_code": 502,
                                    "message": "Account CONCURRENCY queue full",
                                    "created_at": "2026-12-09T08:00:00Z",
                                },
                                {
                                    "id": 1003,
                                    "account_id": 11,
                                    "status_code": 502,
                                    "message": "Upstream Cloudflare 502 Bad Gateway: " + ("x" * 200),
                                    "created_at": "2026-12-08T10:00:00Z",
                                },
                            ],
                        },
                    },
                )
            if page == 2:
                return httpx.Response(
                    200,
                    json={
                        "code": 0,
                        "data": {
                            "pages": 2,
                            "items": [
                                {
                                    "id": 1004,
                                    "account_id": 11,
                                    "status_code": 502,
                                    "message": "Newer upstream 502",
                                    "created_at": "2026-12-09T06:00:00Z",
                                },
                                {
                                    "id": 1005,
                                    "account_id": 12,
                                    "status_code": 502,
                                    "message": "Upstream connection reset",
                                    "created_at": "2026-12-07T01:00:00Z",
                                },
                            ],
                        },
                    },
                )
            return httpx.Response(200, json={"code": 0, "data": {"pages": 2, "items": []}})
        # Second endpoint (/api/v1/admin/ops/errors) returns 404 -> gracefully ignored
        return httpx.Response(404, json={"message": "not found"})

    client = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler))

    try:
        res1 = await client.get_upstream_502_by_account(time_range="30d")
        # 2 pages on /ops/upstream-errors + 1 call on /ops/errors (404)
        assert len(calls) == 3
        assert calls[0][0] == "/api/v1/admin/ops/upstream-errors"
        assert calls[0][1]["status_codes"] == "502"
        assert calls[0][1]["time_range"] == "30d"
        assert calls[0][1]["page_size"] == "200"
        assert calls[2][0] == "/api/v1/admin/ops/errors"

        # Account 10 had ONLY concurrency 502s -> excluded!
        assert 10 not in res1
        assert res1[11]["count"] == 2
        assert res1[11]["last_at"] == "2026-12-09T06:00:00Z"
        assert res1[11]["last_message"] == "Newer upstream 502"
        assert res1[12]["count"] == 1
        assert res1[12]["last_at"] == "2026-12-07T01:00:00Z"

        # Verify 60s memory cache (no extra HTTP requests)
        res2 = await client.get_upstream_502_by_account(time_range="30d")
        assert res2 == res1
        assert len(calls) == 3

        # force=True bypasses cache
        res3 = await client.get_upstream_502_by_account(time_range="30d", force=True)
        assert res3 == res1
        assert len(calls) == 6
    finally:
        await client.close()

    # Verify graceful degradation on 404 across both endpoints (and 404 cached for 60s)
    err_calls = 0

    def handler_404(request: httpx.Request) -> httpx.Response:
        nonlocal err_calls
        err_calls += 1
        return httpx.Response(404, json={"message": "not found"})

    client_404 = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client_404._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler_404))
    try:
        assert await client_404.get_upstream_502_by_account() == {}
        assert await client_404.get_upstream_502_by_account() == {}
        assert err_calls == 2  # Tried both endpoints once, then cached {}
    finally:
        await client_404.close()


@pytest.mark.asyncio
async def test_sub2api_client_get_upstream_502_merges_dedups_and_excludes_overloads() -> None:
    calls: list[tuple[str, dict[str, str]]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        params = dict(request.url.params)
        calls.append((request.url.path, params))
        if request.url.path == "/api/v1/admin/ops/upstream-errors":
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": {
                        "pages": 1,
                        "items": [
                            {
                                "id": 5001,
                                "account_id": 21,
                                "status_code": 502,
                                "message": "Upstream bad gateway",
                                "created_at": "2026-12-09T08:00:00Z",
                            },
                            # Gateway-wrapped 503 overload (by type)
                            {
                                "id": 5002,
                                "account_id": 12,
                                "status_code": 502,
                                "type": "service_unavailable_error",
                                "message": "Upstream returned 502",
                                "created_at": "2026-12-09T09:00:00Z",
                            },
                            # Gateway-wrapped 503 overload (by message)
                            {
                                "id": 5003,
                                "account_id": 12,
                                "status_code": 502,
                                "message": "Our servers are currently overloaded. Please try again later.",
                                "created_at": "2026-12-09T09:05:00Z",
                            },
                        ],
                    },
                },
            )
        if request.url.path == "/api/v1/admin/ops/errors":
            return httpx.Response(
                200,
                json={
                    "code": 0,
                    "data": {
                        "pages": 1,
                        "items": [
                            # Duplicate of id=5001 from /ops/upstream-errors -> must be deduplicated!
                            {
                                "id": 5001,
                                "account_id": 21,
                                "status_code": 502,
                                "message": "Upstream bad gateway",
                                "created_at": "2026-12-09T08:00:00Z",
                            },
                            # Stream interruption 502s only present in /ops/errors (#31, #33)
                            {
                                "id": 5010,
                                "account_id": 31,
                                "status_code": 502,
                                "message": "Upstream response stream was interrupted",
                                "created_at": "2026-12-09T09:11:00Z",
                            },
                            {
                                "id": 5011,
                                "account_id": 33,
                                "status_code": 502,
                                "message": "Upstream response stream was interrupted",
                                "created_at": "2026-12-09T09:11:00Z",
                            },
                            # Concurrency 502 -> excluded
                            {
                                "id": 5012,
                                "account_id": 12,
                                "status_code": 502,
                                "error_message": "Concurrency limit exceeded",
                                "created_at": "2026-12-09T09:12:00Z",
                            },
                            # server_is_overloaded / overloaded_error variants -> excluded
                            {
                                "id": 5013,
                                "account_id": 12,
                                "status_code": 502,
                                "error": "server_is_overloaded",
                                "created_at": "2026-12-09T09:13:00Z",
                            },
                            {
                                "id": 5014,
                                "account_id": 12,
                                "status_code": 502,
                                "error_message": "Upstream returned overloaded_error",
                                "created_at": "2026-12-09T09:14:00Z",
                            },
                        ],
                    },
                },
            )
        return httpx.Response(404)

    client = Sub2APIClient("http://mock-sub2api:8080", admin_api_key="k1")
    client._http = httpx.AsyncClient(base_url="http://mock-sub2api:8080", transport=httpx.MockTransport(handler))

    try:
        res = await client.get_upstream_502_by_account(time_range="30d")
        assert [c[0] for c in calls] == [
            "/api/v1/admin/ops/upstream-errors",
            "/api/v1/admin/ops/errors",
        ]
        # #21 deduplicated across both endpoints (count == 1, not 2)
        assert res[21]["count"] == 1
        assert res[21]["last_at"] == "2026-12-09T08:00:00Z"
        # #31 & #33 picked up from /ops/errors
        assert res[31]["count"] == 1
        assert res[31]["last_at"] == "2026-12-09T09:11:00Z"
        assert "stream was interrupted" in res[31]["last_message"]
        assert res[33]["count"] == 1
        assert res[33]["last_at"] == "2026-12-09T09:11:00Z"
        # #12 only had concurrency + service_unavailable_error / overloaded errors -> excluded!
        assert 12 not in res
    finally:
        await client.close()


@pytest.mark.asyncio
async def test_database_get_pro_upgrade_signals_single_query(tmp_path: Path) -> None:
    db = Database(tmp_path / "pro_signals.db")
    await db.init()
    try:
        await db.save_probe_run(
            account_id=1,
            account_name="acc-1",
            trigger_type="scheduled",
            strategy_id="default",
            overall_status="degraded",
            passed_count=0,
            total_count=4,
            degraded_reason="mixed",
            results=[
                {
                    "question_id": "q_ciallo",
                    "question_name": "Ciallo",
                    "question_role": "judge",
                    "prompt": "ciallo",
                    "model_used": "gpt-6.2-sol",
                    "proxy_used": "direct",
                    "status": "degraded",
                    "http_status": 200,
                    "created_at": "2026-12-04T01:00:00Z",
                },
                {
                    "question_id": "q_candy",
                    "question_name": "Candy",
                    "question_role": "judge",
                    "prompt": "candy",
                    "model_used": "gpt-6.2-sol",
                    "proxy_used": "direct",
                    "status": "error",
                    "http_status": 502,
                    "created_at": "2026-12-05T02:00:00Z",
                },
                {
                    "question_id": "q_ciallo",
                    "question_name": "Ciallo",
                    "question_role": "judge",
                    "prompt": "ciallo",
                    "model_used": "gpt-6.2-sol",
                    "proxy_used": "direct",
                    "status": "upstream_503",
                    "http_status": 200,  # SSE overload
                    "created_at": "2026-12-06T03:00:00Z",
                },
                {
                    "question_id": "q_candy",
                    "question_name": "Candy",
                    "question_role": "judge",
                    "prompt": "candy",
                    "model_used": "gpt-6.2-sol",
                    "proxy_used": "direct",
                    "status": "error",
                    "http_status": 529,
                    "created_at": "2026-12-07T04:00:00Z",
                },
            ],
            created_at="2026-12-07T04:00:00Z",
        )

        signals = await db.get_pro_upgrade_signals([1, 2])
        assert signals[1]["last_degraded_at"] == "2026-12-04T01:00:00Z"
        assert signals[1]["degraded_count"] == 1
        assert signals[1]["last_probe_502_at"] == "2026-12-05T02:00:00Z"
        assert signals[1]["probe_502_count"] == 1
        assert signals[1]["last_503_at"] == "2026-12-07T04:00:00Z"
        assert signals[1]["count_503"] == 2

        assert signals[2] == {
            "last_degraded_at": None,
            "degraded_count": 0,
            "last_probe_502_at": None,
            "probe_502_count": 0,
            "last_503_at": None,
            "count_503": 0,
        }
        assert await db.get_pro_upgrade_signals([]) == {}
    finally:
        await db.close()


def test_plan_type_and_auto_tier_consistency_matrix() -> None:
    """Verify utils.extract_account_plan_type and pro_upgrade.detect_account_auto_tier never diverge."""

    def _mk(
        name: str = "",
        *,
        extra: dict | None = None,
        credentials: dict | None = None,
        top: dict | None = None,
    ) -> dict:
        acc: dict = {
            "id": 100,
            "name": name,
            "platform": "openai",
            "type": "oauth",
            "extra": extra or {},
            "credentials": credentials or {},
        }
        if top:
            acc.update(top)
        return acc

    cases: list[tuple[dict, str, str]] = [
        # Explicit field priority: extra.chatgpt_plan_type > extra.plan_type
        (
            _mk("acc-01", extra={"plan_type": "plus", "chatgpt_plan_type": "prolite"}),
            "pro100",
            "pro100",
        ),
        (
            _mk("acc-02", extra={"plan_type": "prolite", "chatgpt_plan_type": "plus"}),
            "plus",
            "plus",
        ),
        # Top-level chatgpt_plan_type / plan_type beats credentials.*
        (
            _mk(
                "acc-03",
                top={"chatgpt_plan_type": "prolite"},
                credentials={"chatgpt_plan_type": "promax", "plan_type": "pro"},
            ),
            "pro100",
            "pro100",
        ),
        (
            _mk(
                "acc-04",
                top={"plan_type": "pro200"},
                credentials={"plan_type": "plus"},
            ),
            "pro200",
            "pro200",
        ),
        # credentials.chatgpt_plan_type beats credentials.plan_type
        (
            _mk(
                "acc-05",
                credentials={"chatgpt_plan_type": "promax", "plan_type": "plus"},
            ),
            "pro500",
            "pro500",
        ),
        # Underscore-joined bare 'pro' must NEVER false-positive as Pro200
        (_mk("pro_user"), "", "plus"),
        (_mk("my_pro_acc"), "", "plus"),
        (_mk("team_pro"), "team", "plus"),
        # Non-personal org plan words suppress bare 'pro' (e.g. team-pro / enterprise-pro / business-pro / edu-pro)
        (_mk("team-pro"), "team", "plus"),
        (_mk("enterprise pro"), "enterprise", "plus"),
        (_mk("business-pro"), "business", "plus"),
        (_mk("edu-pro"), "edu", "plus"),
        # Multi-token priority: pro500 > pro200 > pro100 > (team/enterprise/business/edu) > plus > free
        (_mk("acc prolite upgraded pro200"), "pro200", "pro200"),
        (_mk("plus_pro200"), "pro200", "pro200"),
        (_mk("free plus pro100 team"), "pro100", "pro100"),
        (_mk("team-pro200"), "pro200", "pro200"),
        (_mk("畅怀32 prolite"), "pro100", "pro100"),
        (_mk("pro500-us"), "pro500", "pro500"),
        (_mk("14 pro user@example.com"), "pro", "pro200"),
    ]

    for acc, expected_plan, expected_tier in cases:
        actual_plan = extract_account_plan_type(acc)
        actual_tier = detect_account_auto_tier(acc)
        assert actual_plan == expected_plan, f"plan mismatch for {acc!r}: {actual_plan!r} != {expected_plan!r}"
        assert actual_tier == expected_tier, f"tier mismatch for {acc!r}: {actual_tier!r} != {expected_tier!r}"


def test_pro_tier_changed_tier_ownership_and_legacy_compatibility() -> None:
    now_hkt = datetime(2026, 12, 11, 10, 0, 0, tzinfo=HKT_TZ)
    settings = _default_settings(required_days=8, pro500_required_days=8)
    acc_pro100 = _openai_oauth_account(created_at="2026-11-20T00:00:00Z", plan_type="prolite")
    acc_pro200 = _openai_oauth_account(created_at="2026-11-20T00:00:00Z", plan_type="pro")

    # 1. Legacy record (pro_tier_changed_tier=None): still honored for current_tier in (pro100, pro200)
    st_legacy = {
        "health_state": "normal",
        "pro_tier_changed_at": "2026-12-10T01:00:00Z",  # 1 day ago
        "pro_tier_changed_tier": None,
    }
    r_legacy = compute_pro_upgrade_status(acc_pro200, st_legacy, {}, {}, settings, now=now_hkt)
    assert r_legacy["status"] == "tracking"
    assert r_legacy["clean_days"] == 1
    assert r_legacy["baseline_at_hkt"] == "2026-12-10 09:00"

    # 2. Cross-tier ownership mismatch: pro_tier_changed_tier='pro200' must NOT pollute pro100
    st_cross = {
        "health_state": "normal",
        "pro_tier_changed_at": "2026-12-10T01:00:00Z",
        "pro_tier_changed_tier": "pro200",
    }
    r_p100_mismatch = compute_pro_upgrade_status(acc_pro100, st_cross, {}, {}, settings, now=now_hkt)
    assert r_p100_mismatch["current_tier"] == "pro100"
    assert r_p100_mismatch["status"] == "eligible"  # fell back to 2026-11-20 created_at!
    assert r_p100_mismatch["baseline_at_hkt"] == "2026-11-20 08:00"

    # Explicit parameter pro_tier_changed_tier overrides/enforces ownership too
    r_param_mismatch = compute_pro_upgrade_status(
        acc_pro200,
        {"health_state": "normal", "pro_tier_changed_at": "2026-12-10T01:00:00Z"},
        {},
        {},
        settings,
        now=now_hkt,
        pro_tier_changed_tier="pro100",
    )
    assert r_param_mismatch["status"] == "eligible"
    assert r_param_mismatch["baseline_at_hkt"] == "2026-11-20 08:00"

    # Matching pro_tier_changed_tier honors pro_tier_changed_at
    r_param_match = compute_pro_upgrade_status(
        acc_pro200,
        {"health_state": "normal", "pro_tier_changed_at": "2026-12-10T01:00:00Z"},
        {},
        {},
        settings,
        now=now_hkt,
        pro_tier_changed_tier="pro200",
    )
    assert r_param_match["status"] == "tracking"
    assert r_param_match["clean_days"] == 1
    assert r_param_match["baseline_at_hkt"] == "2026-12-10 09:00"


def test_account_snapshot_changed_detects_plan_changes_without_token_churn() -> None:
    from app.routers.dashboard import _account_snapshot_changed

    base = {
        "id": 1,
        "name": "acc-1",
        "platform": "openai",
        "type": "oauth",
        "status": "active",
        "schedulable": True,
        "concurrency": 2,
        "priority": 50,
        "notes": "",
        "proxy_id": None,
        "group_ids": [2],
        "groups": [{"id": 2, "name": "g2"}],
        "error_message": "",
        "extra": {},
        "credentials": {"access_token": "tok_v1", "plan_type": "plus"},
        "expires_at": None,
        "created_at": "2026-12-01T00:00:00Z",
    }

    # Token refresh ONLY -> must NOT trigger snapshot rewrite!
    token_refreshed = copy.deepcopy(base)
    token_refreshed["credentials"]["access_token"] = "tok_v2"
    assert _account_snapshot_changed(base, token_refreshed) is False

    # credentials.plan_type change -> MUST trigger snapshot refresh!
    cred_plan_changed = copy.deepcopy(base)
    cred_plan_changed["credentials"]["plan_type"] = "prolite"
    assert _account_snapshot_changed(base, cred_plan_changed) is True

    # Top-level chatgpt_plan_type change -> MUST trigger snapshot refresh!
    top_base = copy.deepcopy(base)
    top_base["credentials"] = {"access_token": "tok_v1"}
    top_base["chatgpt_plan_type"] = "plus"
    top_changed = copy.deepcopy(top_base)
    top_changed["chatgpt_plan_type"] = "pro"
    assert _account_snapshot_changed(top_base, top_changed) is True
