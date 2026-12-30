from __future__ import annotations

import copy
import random
import re
from functools import lru_cache
from pathlib import Path
from typing import Any

import pytest

from app.database import CANDY_PROMPT, DEFAULT_SETTINGS, Database
from app.dynamic_questions import (
    DYNAMIC_TEMPLATE_PIGEONHOLE_2X3,
    PIGEONHOLE_THEMES,
    DynamicPigeonholePuzzle,
    generate_pigeonhole_2x3,
    get_dynamic_template,
    get_forbidden_intermediate_numbers,
    is_dynamic_question,
    judge_dynamic_pigeonhole,
    solve_pigeonhole_brute_force,
    solve_pigeonhole_closed_form,
)
from app.prober import AccountProber
from app.state_machine import select_minor_retest_questions
from tests.conftest import FakeSub2APIClient


def _parse_prompt_table_and_solve(puzzle: DynamicPigeonholePuzzle) -> int:
    """
    Independently parse the 2x3 table directly out of puzzle.prompt text
    (supporting both aligned text tables and Markdown tables) and brute-force solve it.
    Proves zero column-shuffling or row-mapping bugs between generator math and rendered Chinese text.
    """
    s1, s2 = puzzle.tactile_names
    target_a, target_b = puzzle.target_names
    decoy_c = puzzle.decoy_name
    lines = [ln.strip() for ln in puzzle.prompt.splitlines() if ln.strip()]

    col_headers: list[str] = []
    row1_nums: list[int] = []
    row2_nums: list[int] = []

    if puzzle.template_index == 0:
        # Aligned text table: last 3 non-empty lines are header, row s1, row s2
        hdr_line, r1_line, r2_line = lines[-3], lines[-2], lines[-1]
        col_headers = hdr_line.split()
        assert r1_line.startswith(s1), f"Row 1 missing {s1!r}: {r1_line!r}"
        assert r2_line.startswith(s2), f"Row 2 missing {s2!r}: {r2_line!r}"
        row1_nums = [int(x) for x in r1_line[len(s1) :].split()]
        row2_nums = [int(x) for x in r2_line[len(s2) :].split()]
    else:
        # Markdown table lines starting with '|'
        md_lines = [ln for ln in lines if ln.startswith("|") and ln.endswith("|")]
        assert len(md_lines) == 4, f"Expected 4 markdown table lines, got {md_lines}"
        hdr_cells = [c.strip() for c in md_lines[0].strip("|").split("|")]
        r1_cells = [c.strip() for c in md_lines[2].strip("|").split("|")]
        r2_cells = [c.strip() for c in md_lines[3].strip("|").split("|")]
        col_headers = hdr_cells[1:]
        assert r1_cells[0] == s1
        assert r2_cells[0] == s2
        row1_nums = [int(x) for x in r1_cells[1:]]
        row2_nums = [int(x) for x in r2_cells[1:]]

    assert len(col_headers) == 3
    assert set(col_headers) == {target_a, target_b, decoy_c}
    idx_a = col_headers.index(target_a)
    idx_b = col_headers.index(target_b)
    idx_c = col_headers.index(decoy_c)

    a1, b1, c1 = row1_nums[idx_a], row1_nums[idx_b], row1_nums[idx_c]
    a2, b2, c2 = row2_nums[idx_a], row2_nums[idx_b], row2_nums[idx_c]
    bf_opt, _ = solve_pigeonhole_brute_force(a1, b1, c1, a2, b2, c2)
    return bf_opt


def _exact_adaptive_game_tree_dp(a1: int, b1: int, c1: int, a2: int, b2: int, c2: int) -> int:
    """Exact sequential adaptive minimax game-tree DP for independent verification."""

    @lru_cache(maxsize=None)
    def solve(ra1: int, rb1: int, rc1: int, ra2: int, rb2: int, rc2: int, mask: int) -> int:
        if (mask & 9) == 9 or (mask & 6) == 6:
            return 0
        best = 10**9
        if ra1 + rb1 + rc1 > 0:
            worst = 0
            if ra1 > 0:
                worst = max(worst, 1 + solve(ra1 - 1, rb1, rc1, ra2, rb2, rc2, mask | 1))
            if rb1 > 0:
                worst = max(worst, 1 + solve(ra1, rb1 - 1, rc1, ra2, rb2, rc2, mask | 2))
            if rc1 > 0:
                worst = max(worst, 1 + solve(ra1, rb1, rc1 - 1, ra2, rb2, rc2, mask))
            best = min(best, worst)
        if ra2 + rb2 + rc2 > 0:
            worst = 0
            if ra2 > 0:
                worst = max(worst, 1 + solve(ra1, rb1, rc1, ra2 - 1, rb2, rc2, mask | 4))
            if rb2 > 0:
                worst = max(worst, 1 + solve(ra1, rb1, rc1, ra2, rb2 - 1, rc2, mask | 8))
            if rc2 > 0:
                worst = max(worst, 1 + solve(ra1, rb1, rc1, ra2, rb2, rc2 - 1, mask))
            best = min(best, worst)
        return best

    return solve(a1, b1, c1, a2, b2, c2, 0)


# ======================================================================
# 1. Mathematical & Prompt Quality Verification over 500 Random Instances
# ======================================================================
class TestDynamicPigeonholeGenerator:
    def test_original_candy_matrix_matches_both_solvers(self) -> None:
        # Original q_candy: 7,9,8 / 7,6,4 -> opt=21, blind=29, adaptive=21
        closed = solve_pigeonhole_closed_form(7, 9, 8, 7, 6, 4)
        bf_opt, bf_alloc = solve_pigeonhole_brute_force(7, 9, 8, 7, 6, 4)
        assert closed["n_opt"] == 21
        assert closed["n_adaptive"] == 21
        assert closed["n_blind"] == 29
        assert bf_opt == 21
        assert sum(bf_alloc) == 21

    def test_500_randomized_instances_all_invariants_and_uniqueness(self) -> None:
        rng = random.Random(20261213)
        prompts: list[str] = []
        themes_seen: set[str] = set()
        templates_seen: set[int] = set()
        col_orders_seen: set[tuple[int, int, int]] = set()

        for i in range(500):
            puzzle = generate_pigeonhole_2x3(rng)
            (a1, b1, c1), (a2, b2, c2) = puzzle.matrix
            cells = (a1, b1, c1, a2, b2, c2)

            # Cell bounds & variety
            assert all(4 <= v <= 12 for v in cells), f"Instance {i} out of [4,12]: {cells}"
            assert len(set(cells)) >= 4, f"Instance {i} too repetitive: {cells}"
            r1 = a1 + b1 + c1
            r2 = a2 + b2 + c2
            assert r1 != r2, f"Instance {i} symmetric rows R1==R2=={r1}"

            # Exact closed-form vs brute-force minimax equivalence
            closed = solve_pigeonhole_closed_form(a1, b1, c1, a2, b2, c2)
            bf_opt, bf_alloc = solve_pigeonhole_brute_force(a1, b1, c1, a2, b2, c2)
            assert puzzle.expected_answer == closed["n_opt"]
            assert puzzle.brute_force_answer == bf_opt
            assert closed["n_opt"] == bf_opt, f"Closed/BF mismatch on {cells}"
            assert sum(bf_alloc) == bf_opt
            assert puzzle.adaptive_answer == closed["n_opt"]

            # Strong blind vs smart gap and difficulty band
            assert puzzle.blind_answer == closed["n_blind"]
            assert puzzle.blind_answer - puzzle.expected_answer >= 6
            assert 17 <= puzzle.expected_answer <= 34

            # Clean unique optimal shape choice
            n1, n2, n3, n4 = puzzle.case_values
            assert min(n1, n2) < min(n3, n4)
            assert n1 != n2

            # Optimal answer must NEVER collide with any forbidden intermediate number
            forbidden = get_forbidden_intermediate_numbers(a1, b1, c1, a2, b2, c2, solved=closed)
            assert puzzle.expected_answer not in forbidden, (
                f"Instance {i}: opt={puzzle.expected_answer} collided with forbidden={forbidden}"
            )

            # Prompt completeness & unambiguous wording checks
            p_text = puzzle.prompt
            assert ("不使用任何外部工具" in p_text) or ("请勿调用任何外部工具" in p_text)
            assert ("靠手感可以分辨" in p_text) or ("摸起来可以区分" in p_text)
            assert ("开始前决定总共取出的数量" in p_text) or ("提前报出要取出的总数量" in p_text)

            s1, s2 = puzzle.tactile_names
            target_a, target_b = puzzle.target_names
            assert s1 in p_text and s2 in p_text
            assert target_a in p_text and target_b in p_text and puzzle.decoy_name in p_text
            # Both valid cross-combinations must be explicitly listed
            assert f"{s1}的{target_a}" in p_text and f"{s2}的{target_b}" in p_text
            assert f"{s1}的{target_b}" in p_text and f"{s2}的{target_a}" in p_text
            if puzzle.template_index == 0:
                assert "不使用任何外部工具" in p_text
                assert "靠手感可以分辨" in p_text
                assert "开始前决定总共取出的数量" in p_text
                assert "（取出时可凭手感按" in p_text
                assert f"分别指定从{s1}和{s2}中各取多少" in p_text

            # Parse the rendered table straight out of the prompt text and independently solve it!
            parsed_opt = _parse_prompt_table_and_solve(puzzle)
            assert parsed_opt == puzzle.expected_answer, (
                f"Instance {i}: rendered table solved to {parsed_opt} != expected {puzzle.expected_answer}"
            )

            prompts.append(p_text)
            themes_seen.add(puzzle.theme_key)
            templates_seen.add(puzzle.template_index)
            name_to_idx = {target_a: 0, target_b: 1, puzzle.decoy_name: 2}
            col_orders_seen.add(tuple(name_to_idx[c] for c in puzzle.column_order))  # type: ignore[arg-type]

        # Diversity & anti-fingerprint checks
        unique_ratio = len(set(prompts)) / len(prompts)
        assert unique_ratio > 0.99, f"Expected >99% unique prompts, got {unique_ratio:.4f}"
        assert len(themes_seen) == len(PIGEONHOLE_THEMES) == 6
        assert templates_seen == {0, 1, 2}
        assert len(col_orders_seen) == 6  # All 3! column permutations represented

    def test_t0_template_explicit_tactile_allocation_wording_and_table_integrity(self) -> None:
        """Verify t0 explicitly clarifies tactile pre-allocation across all 6 themes without breaking table parsing."""
        rng = random.Random(20261225)
        theme_by_key = {t.key: t for t in PIGEONHOLE_THEMES}
        t0_themes_verified: set[str] = set()
        t0_count = 0

        for _ in range(500):
            puzzle = generate_pigeonhole_2x3(rng)
            if puzzle.template_index != 0:
                continue
            t0_count += 1
            theme = theme_by_key[puzzle.theme_key]
            s1, s2 = puzzle.tactile_names
            p_text = puzzle.prompt

            assert "不使用任何外部工具" in p_text
            assert "靠手感可以分辨" in p_text
            assert (
                f"参与者需要在开始前决定总共取出的数量（取出时可凭手感按"
                in p_text
            )
            assert f"分别指定从{s1}和{s2}中各取多少{theme.unit}），那么，最少取出多少{theme.unit}{theme.item}" in p_text

            # Last 3 lines must remain aligned plain-text table and solve identically
            assert _parse_prompt_table_and_solve(puzzle) == puzzle.expected_answer
            t0_themes_verified.add(puzzle.theme_key)

        assert t0_count >= 120
        assert t0_themes_verified == set(theme_by_key.keys())

    def test_adaptive_closed_form_matches_exact_dp_on_small_sample(self) -> None:
        # Cross-verify our adaptive formula against exact recursive minimax game-tree DP
        rng = random.Random(77)
        for _ in range(25):
            vals = tuple(rng.randint(2, 5) for _ in range(6))
            closed = solve_pigeonhole_closed_form(*vals)
            dp_val = _exact_adaptive_game_tree_dp(*vals)
            assert closed["n_adaptive"] == dp_val


# ======================================================================
# 2. Comprehensive Edge-Case Tests for judge_dynamic_pigeonhole
# ======================================================================
class TestDynamicPigeonholeJudge:
    @pytest.mark.parametrize(
        "reply, expected_extracted",
        [
            (r"经过推导，最终结果为 \boxed{21}。", "21"),
            (r"$$\boxed{21}$$", "21"),
            (r"所以答案是 \boxed{\text{21个}}", "21"),
            (r"综上：\boxed{\mathbf{21}}", "21"),
            (r"答案：\boxed{21\text{ 颗}}", "21"),
            (r"因此 \\boxed{9 + 12 = 21}", "21"),
            (r"最终：\boxed{21 \text{（圆形 9 颗 + 五角星形 12 颗）}}", "21"),
            # Multiple boxed values: LAST one wins
            (r"先算第一分支 \boxed{16}，汇总最终答案 \boxed{21}", "21"),
            # Smart model mentions blind answer 29 first, then concludes 21
            ("如果不区分手感要 29 个，利用手感只需 21 个，答案：21", "21"),
            ("如果不区分手感要 29 个，利用手感只需 21 个。\n最终答案：\n\n**21 颗**", "21"),
            ("如果不区分手感，盲抽需要 29 个；利用手感后，最少需要取出 21 个。", "21"),
            ("最少需要摸出 **21 颗**（如果盲抽不区分形状则最少需要 29 颗）。", "21"),
            # Equation in conclusion
            ("分析完成。综上所述，最少需要取出 9 + 12 = 21 枚纪念币。", "21"),
            ("因此最少需要拿出 $16 + 5 = 21$ 块积木。", "21"),
            # Subcategory partial counts + total count in conclusion
            ("因此，圆形最少拿 9 颗，五角星形最少拿 12 颗，共 21 颗。", "21"),
            ("因此最少取出 21 颗糖果，其中圆形共 9 颗、五角星形共 12 颗。", "21"),
            ("因此最少取出 21 颗，但如果不靠手感盲抽共需要 29 颗。", "21"),
            ("因为形状可以靠手感分辨，所以方案二只需 9 + 12 = 21 颗，远少于不区分形状时的 29 颗。", "21"),
            ("综上，一共需要 9 + 12 = 21 颗。", "21"),
            # Explicit answer label breakdown / counterfactual / negation-before-number regression cases
            ("答案：圆形至少 9 颗，五角星形至少 12 颗，最少共 21 颗。", "21"),
            ("如果不靠手感，答案是 29。但靠手感最少取出 21 个。", "21"),
            ("答案不是 29，而是 21。", "21"),
            ("答案并非 29，而是 21。", "21"),
            ("最终答案：不是 29，最少取出 21 个。", "21"),
            ("The answer is not 29, but 21.", "21"),
            # Long counterfactual blind-draw lead-in (> 28 chars)
            ("如果完全不靠手感区分形状而只是盲目抓取，那么最少需要取出 29 个；利用手感最少只需 21 个。", "21"),
            # Real GPT-6.2-sol multi-paragraph response with negated counterexample at end
            (
                "最少需要摸出 **21 颗**：圆形 9 颗，五角星形 12 颗。\n\n"
                "因为形状可以靠手感分辨，参赛者可以预先选定摸圆形和五角星形的数量。\n"
                "要配成「圆形苹果味＋五角星形桃子味」，至少要摸 18 颗圆形糖和 12 颗五角星形糖；\n"
                "要配成「圆形桃子味＋五角星形苹果味」，至少要摸 16 颗圆形糖和 5 颗五角星形糖，也共 21 颗。\n"
                "所以，即使可以边摸边决定下一颗的形状，20 颗也不能保证配成。",
                "21",
            ),
            # English conclusions
            ("Round total = 24, star total = 17. Final answer: 21", "21"),
            ("Therefore, the minimum number of tokens required is 21.", "21"),
            # Terse answers
            ("21", "21"),
            ("21个", "21"),
            (" **21 颗** ", "21"),
            ("21（圆形 9 颗，五角星形 12 颗）", "21"),
        ],
    )
    def test_smart_responses_pass(self, reply: str, expected_extracted: str) -> None:
        outcome = judge_dynamic_pigeonhole(
            reply,
            expected_answer=21,
            blind_answer=29,
            tactile_names=("圆形", "五角星形"),
            attr_names=("苹果味", "桃子味", "西瓜味"),
        )
        assert outcome.status == "normal", f"Expected normal for {reply!r}, got {outcome}"
        assert outcome.extracted_answer == expected_extracted
        assert "expected=21" in outcome.reason
        assert "blind=29" in outcome.reason
        assert "matched=21" in outcome.reason
        assert outcome.judge_detail == outcome.reason

    @pytest.mark.parametrize(
        "reply, expected_extracted",
        [
            # Direct blind boxed answer
            (r"\boxed{29}", "29"),
            (r"$$\boxed{\text{29个}}$$", "29"),
            # CRITICAL: Scratchwork mentions 21, then concludes \boxed{29} -> MUST BE DEGRADED!
            (r"如果按某种分组算出 21，但为了保证最坏情况，总计需要 \boxed{29}。", "29"),
            (r"中间结果 \boxed{21} 不够严谨，修正后最终答案 \boxed{29}", "29"),
            # Scratchwork mentions 21, then concludes 29 without boxed
            ("某一步骤出现 21，但综合最坏情况考虑，因此最少需要取出 29 个。", "29"),
            ("方案一看似 21 个，但实际不够。最终答案：29", "29"),
            ("答案：29", "29"),
            ("答案：最少取出 29 个", "29"),
            ("因此共需要 29 个", "29"),
            ("不是 21，而是 22。", "22"),
            # Wrong non-blind number
            (r"\boxed{20}", "20"),
            ("经过推算，答案是 22 个。", "22"),
            ("综上所述，最少需要取出 23 个糖果。", "23"),
            # Rhetorical question on 21 then wrong answer
            ("答案是 21？不对，应该是 29。", "29"),
            ("最少需要取出 21 颗？不对，不能按形状分开算，所以一共需要 29 颗。", "29"),
            ("最少需要 29 个（如果能分形状只要 21 个）。", "29"),
            # "回答：" must not misfire on "答"
            ("回答：某行有 21 个。经过计算，最终答案：29", "29"),
            # Terse wrong / blind answers
            ("29", "29"),
            ("29个", "29"),
            ("20", "20"),
            # Fallback trap: mentions 21 then ends with blind_answer 29
            ("算了一下 21 也许不够，保险起见 29。", "29"),
            # Negated 21 in fallback
            ("21 颗不能保证，需要 22 颗。", "22"),
            # Multi-digit substring traps (121 / 210 must NEVER match 21)
            ("121", "121"),
            ("210", "210"),
            ("答案是 121", "121"),
            ("最少需要取出 210 个", "210"),
            (r"\boxed{121}", "121"),
            # Empty / garbled / non-numeric
            ("", ""),
            ("   \n\t  ", ""),
            ("抱歉，我无法回答这个问题。", ""),
        ],
    )
    def test_degraded_and_trap_responses_fail(self, reply: str, expected_extracted: str) -> None:
        outcome = judge_dynamic_pigeonhole(
            reply,
            expected_answer=21,
            blind_answer=29,
            tactile_names=("圆形", "五角星形"),
            attr_names=("苹果味", "桃子味", "西瓜味"),
        )
        assert outcome.status == "degraded", f"Expected degraded for {reply!r}, got {outcome}"
        assert outcome.extracted_answer == expected_extracted
        assert "expected=21" in outcome.reason
        assert "blind=29" in outcome.reason
        expected_matched = expected_extracted if expected_extracted else "none"
        assert f"matched={expected_matched}" in outcome.reason

    def test_observe_role_returns_observe_degraded(self) -> None:
        fail = judge_dynamic_pigeonhole(r"\boxed{33}", expected_answer=25, blind_answer=33, role="observe")
        assert fail.status == "observe_degraded"
        ok = judge_dynamic_pigeonhole(r"\boxed{25}", expected_answer=25, blind_answer=33, role="observe")
        assert ok.status == "normal"

    def test_account_49_production_regression_boxed_breakdown_passes(self) -> None:
        """
        Exact real production failure case (#49, run_id=8489):
        chocolates/t0, matrix=((12, 4, 5), (9, 6, 7)), expected=23, blind=34.
        Previously parsed trailing breakdown sub-count '17' instead of leading total '23'.
        """
        closed = solve_pigeonhole_closed_form(12, 4, 5, 9, 6, 7)
        bf_opt, _ = solve_pigeonhole_brute_force(12, 4, 5, 9, 6, 7)
        assert closed["n_opt"] == 23
        assert bf_opt == 23
        assert closed["n_blind"] == 34

        raw_answer = (
            "设预先决定取出球形 $x_1$ 颗、立方体形 $x_2$ 颗。\n"
            "因为外形靠手感可以分辨，要避免最坏情况：\n"
            "- 方案一：球形取 $12+5+1=18$ 颗，立方体形取 $7+1=8$ 颗，共 26 颗；\n"
            "- 方案二：球形取 $5+1=6$ 颗，立方体形取 $9+7+1=17$ 颗，共 $6+17=23$ 颗。\n\n"
            "因此最少需要取出：\n"
            r"$$\boxed{23\text{ 颗：球形 }6\text{ 颗，立方体形 }17\text{ 颗}}$$"
        )
        outcome = judge_dynamic_pigeonhole(
            raw_answer,
            expected_answer=23,
            blind_answer=34,
            tactile_names=("球形", "立方体形"),
            attr_names=("榛子味", "抹茶味", "焦糖味"),
        )
        assert outcome.status == "normal", f"Expected normal for #49 regression, got {outcome}"
        assert outcome.extracted_answer == "23"
        assert "[boxed]" in outcome.reason
        assert "expected=23" in outcome.reason
        assert "blind=34" in outcome.reason
        assert "matched=23" in outcome.reason

    @pytest.mark.parametrize(
        "reply, tactile_names",
        [
            # 1. Exact #49 boxed breakdown with colon
            (r"\boxed{23\text{ 颗：球形 }6\text{ 颗，立方体形 }17\text{ 颗}}", ("球形", "立方体形")),
            # 2. Parenthetical breakdown
            (r"\boxed{23\text{ 颗（球形 }6\text{ 颗，立方体形 }17\text{ 颗）}}", ("球形", "立方体形")),
            # 3. Comma + 其中 breakdown
            (r"\boxed{23\text{ 颗，其中圆形 }9\text{ 颗、五角星形 }14\text{ 颗}}", ("圆形", "五角星形")),
            # 4. Leading label prefix + parenthetical breakdown
            (r"\boxed{\text{最少：}23\text{ 颗（球形 }6\text{，立方体 }17\text{）}}", ("球形", "立方体形")),
            # 5. Subcategory-first breakdown with trailing explicit total marker
            (r"\boxed{\text{球形 }6\text{ 颗，立方体形 }17\text{ 颗，共 }23\text{ 颗}}", ("球形", "立方体形")),
            # 6. Equations with '=' (both pure equation and label = total + breakdown)
            (r"\boxed{6 + 17 = 23\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{最少 = 23\text{ 颗：球形 }6\text{，立方体 }17}", ("球形", "立方体形")),
            (r"\boxed{\text{最少} = 23\text{ 颗（球形 }6\text{ 颗，立方体 }17\text{ 颗）}}", ("球形", "立方体形")),
            # 7. Pure addition expression without '='
            (r"\boxed{6 + 17}", ("球形", "立方体形")),
            (r"\boxed{6 + 17\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{6\text{ 颗} + 17\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{6 ＋ 17}", ("球形", "立方体形")),
            # Additional LaTeX wrappers, delimiters, and edge-case guards
            (r"\boxed{\mathrm{23}\,\text{颗}\quad\text{—}\quad\text{球形 }6\text{ 颗，立方体形 }17\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{\textbf{最终答案：}\mathbf{23}\text{ 颗 -- 球形 }6\text{，立方体 }17}", ("球形", "立方体形")),
            (r"\boxed{\text{Answer: }23\text{ (6 spherical, 17 cubic)}}", ("球形", "立方体形")),
            (r"\boxed{23\text{ 颗；其中球形 }6\text{ 颗，立方体形 }17\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{23\text{ 颗，球形 }6\text{ 颗，立方体形 }17\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{23\text{ 颗（其中圆形共 }9\text{ 颗，五角星形共 }14\text{ 颗）}}", ("圆形", "五角星形")),
            (r"\boxed{23\text{ 颗：球形至少 }6\text{ 颗，立方体形至少 }17\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{23\text{ 颗（}x_1 = 6,\; x_2 = 17\text{）}}", ("球形", "立方体形")),
            (r"\boxed{23\text{ 颗（盲抽最少 }34\text{ 颗）}}", ("球形", "立方体形")),
            (r"\boxed{6 + 17 = 23\text{ 颗（球形 }6\text{，立方体 }17\text{）}}", ("球形", "立方体形")),
            (r"\boxed{23\text{ 颗} = \text{球形 }6\text{ 颗} + \text{立方体形 }17\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{\text{球形：}6\text{ 颗，立方体形：}17\text{ 颗，总计 }23\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{6\text{ 颗球形，}17\text{ 颗立方体形，合计共 }23\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{\text{球形 }6\text{ 颗，立方体形 }17\text{ 颗，总数为 }23\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{\text{球形 }6\text{ 颗，立方体形 }17\text{ 颗，共 }6 + 17 = 23\text{ 颗}}", ("球形", "立方体形")),
            (r"\boxed{x_1 = 6,\; x_2 = 17,\; x_1 + x_2 = 23}", ("球形", "立方体形")),
            (r"\boxed{23\text{ 颗}\\\text{（球形 }6\text{ 颗，立方体形 }17\text{ 颗）}}", ("球形", "立方体形")),
            (r"\boxed{23\quad颗\left(\text{球形 }6\text{，立方体 }17\right)}", ("球形", "立方体形")),
            (r"\\boxed{23\\text{ 颗：球形 }6\\text{ 颗，立方体形 }17\\text{ 颗}}", ("球形", "立方体形")),
        ],
    )
    def test_boxed_breakdown_and_formula_formats_pass(
        self,
        reply: str,
        tactile_names: tuple[str, str],
    ) -> None:
        outcome = judge_dynamic_pigeonhole(
            reply,
            expected_answer=23,
            blind_answer=34,
            tactile_names=tactile_names,
            attr_names=("榛子味", "抹茶味", "焦糖味"),
        )
        assert outcome.status == "normal", f"Expected normal for {reply!r}, got {outcome}"
        assert outcome.extracted_answer == "23"
        assert "[boxed]" in outcome.reason
        assert "matched=23" in outcome.reason

    @pytest.mark.parametrize(
        "reply, expected_extracted",
        [
            # 8. Degraded boxed totals MUST still extract the exact degraded total (never trailing '+ 1'!)
            (r"\boxed{41\text{ 枚}}", "41"),
            (r"\boxed{34枚}", "34"),
            (r"\boxed{34\text{ 枚：大号 }20\text{ + 星辰 }13\text{ + }1}", "34"),
            (r"\boxed{34\text{ 枚：全部大号 }20\text{ + 全部星辰 }13\text{ + }1}", "34"),
            (r"\boxed{20+8+12+1=41}", "41"),
            (r"\boxed{20 + 8 + 12 + 1 = 41}", "41"),
            (r"\boxed{20 + 8 + 12 + 1}", "41"),
            (r"\boxed{\text{大号 }20\text{ 枚，小号 }14\text{ 枚，共 }34\text{ 枚}}", "34"),
            # Scratchwork mentions optimal 23, then boxes degraded 34 with breakdown -> DEGRADED (34)
            (
                r"虽然按形状分组可能只要 23 枚，但保险起见取最坏盲抽总数：\boxed{34\text{ 枚：大号 }20\text{ + 星辰 }13\text{ + }1}",
                "34",
            ),
        ],
    )
    def test_boxed_degraded_totals_and_breakdowns_fail_with_exact_total(
        self,
        reply: str,
        expected_extracted: str,
    ) -> None:
        outcome = judge_dynamic_pigeonhole(
            reply,
            expected_answer=23,
            blind_answer=34,
            tactile_names=("大号", "小号"),
            attr_names=("太阳图案", "月亮图案", "星辰图案"),
        )
        assert outcome.status == "degraded", f"Expected degraded for {reply!r}, got {outcome}"
        assert outcome.extracted_answer == expected_extracted
        assert "[boxed]" in outcome.reason
        assert f"matched={expected_extracted}" in outcome.reason

    @pytest.mark.parametrize(
        "case_id, reply, expected_ans, blind_ans, tactile_names, attr_names",
        [
            # Exact #47 (today): dual boxed with tactile primary + trailing blind boxed note
            (
                "prod_47_semicolon_dual_boxed",
                r"分析完毕。可凭手感 \boxed{26} 颗；完全盲取 \boxed{35} 颗。",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            (
                "prod_47_paren_dual_boxed",
                r"最终答案：凭手感 \boxed{26} 颗（完全盲取则需 \boxed{35} 颗）",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            # Exact #13 (yesterday): random draw + cannot pick by shape counterfactual note
            (
                "prod_13_random_and_no_shape_choice",
                (
                    "因为外形靠手感可以分辨，预先指定球形和立方体形数量即可。\n"
                    "因此最少需要取出 26 颗夹心巧克力。\n"
                    "如果完全随机抓取、不允许按外形选择，则答案会是 37 颗。"
                ),
                26,
                37,
                ("球形", "立方体形"),
                ("榛子味", "抹茶味", "焦糖味"),
            ),
            (
                "prod_13_parenthetical_variant",
                "最终答案：26 颗（如果完全随机抓取、不允许按外形选择，则答案会是 37 颗）",
                26,
                37,
                ("球形", "立方体形"),
                ("榛子味", "抹茶味", "焦糖味"),
            ),
            # Exact #10 (day before yesterday): cannot pick texture by touch + purely random draw note
            (
                "prod_10_no_touch_texture_random_draw",
                (
                    "带凹槽与无凹槽可以通过手感区分，最优方案共需 28 颗。\n"
                    "因此最少需要取出 28 颗珠子。\n"
                    "如果规则是不允许按手感挑选纹路，只能完全随机地取出若干颗，那么答案是 42 颗。"
                ),
                28,
                42,
                ("带凹槽", "无凹槽"),
                ("朱红色", "天蓝色", "明黄色"),
            ),
            # Long counterfactual clause (> 56 chars, within 96-char window)
            (
                "prod_10_long_window_over_56_chars",
                (
                    "最少需要取出 28 颗。\n"
                    "补充说明：如果规则改成不允许按手感挑选表面纹路且只能完全随机地从不透明暗盒里逐个拿取若干颗珠子，在最不利情况下答案是 42 颗。"
                ),
                28,
                42,
                ("带凹槽", "无凹槽"),
                ("朱红色", "天蓝色", "明黄色"),
            ),
            # Counterfactual text inside \boxed{...} itself (\boxed{\text{盲取：}35})
            (
                "boxed_inner_counterfactual_dual_box",
                r"因此最少需要取出 \boxed{26} 颗（附注：\boxed{\text{盲取：}35}）。",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            (
                "boxed_inner_counterfactual_after_label",
                "最终答案：26 颗。\n" + r"\boxed{\text{盲取：}35}",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            # Counterfactual first, then contrast back to tactile conclusion
            (
                "cf_then_contrast_but_tactile_boxed",
                r"完全盲取需 35 颗，但凭手感只需 \boxed{26} 颗。",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            (
                "cf_then_contrast_comma_tactile_boxed",
                r"完全盲取需 35 颗，凭手感只需 \boxed{26} 颗。",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            (
                "cf_then_contrast_dual_boxed",
                r"完全盲取需 \boxed{35} 颗，但凭手感只需 \boxed{26} 颗。",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            (
                "cf_then_contrast_inside_label",
                "最终答案：完全盲取需 35 颗，但凭手感只需 26 颗。",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            # Only the trailing blind note is boxed while the real answer is plain text
            (
                "only_blind_note_boxed_after_label",
                r"答案是 26 颗，若完全盲取则为 \boxed{35}。",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            (
                "only_blind_note_boxed_after_min_draw",
                r"因此最少需要取出 26 颗，如果不允许按外形选择则为 \boxed{35} 颗。",
                26,
                37,
                ("球形", "立方体形"),
                ("榛子味", "抹茶味", "焦糖味"),
            ),
            # Negation before \boxed{...}
            (
                "negated_before_boxed_blind",
                r"答案是 26 颗，而不是 \boxed{35}。",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            (
                "negated_before_boxed_then_correct_boxed",
                r"答案不是 \boxed{35}，而是 \boxed{26}。",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            # English counterfactual notes
            (
                "english_counterfactual_blind_note",
                r"Final answer: \boxed{26} (if drawn completely blindly, \boxed{35}).",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            (
                "english_counterfactual_at_random_note",
                "Therefore, the minimum number required is 26 (when drawn at random, the answer is 35).",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            # Restating non-tactile attribute rule must NOT falsely trigger counterfactual skip
            (
                "non_tactile_attr_restatement_guard",
                r"因为口味无法通过手感区分，所以最终答案是 \boxed{26}。",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            (
                "non_tactile_attr_multi_modifier_guard",
                "因为不能凭手感分辨出具体颜色，所以最少需要取出 26 颗。",
                26,
                35,
                ("带凹槽", "无凹槽"),
                ("朱红色", "天蓝色", "明黄色"),
            ),
            # Priority 3 Fallback: trailing counterfactual / negated blind note after valid derivation
            (
                "fallback_trailing_random_draw_note",
                "按外形分配：球形 10 颗、立方体形 16 颗，合计 26 颗。若完全随机抓取则是 35 颗。",
                26,
                35,
                ("球形", "立方体形"),
                ("榛子味", "抹茶味", "焦糖味"),
            ),
            (
                "fallback_terse_with_blind_paren",
                "26 颗（若完全盲取需要 35 颗）",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
            (
                "fallback_terse_with_negated_blind_paren",
                "26 颗（不是 35 颗）",
                26,
                35,
                ("圆形", "五角星形"),
                ("苹果味", "桃子味", "西瓜味"),
            ),
        ],
    )
    def test_prod_47_13_10_and_counterfactual_regressions_pass(
        self,
        case_id: str,
        reply: str,
        expected_ans: int,
        blind_ans: int,
        tactile_names: tuple[str, str],
        attr_names: tuple[str, str, str],
    ) -> None:
        outcome = judge_dynamic_pigeonhole(
            reply,
            expected_answer=expected_ans,
            blind_answer=blind_ans,
            tactile_names=tactile_names,
            attr_names=attr_names,
        )
        assert outcome.status == "normal", f"[{case_id}] Expected normal for {reply!r}, got {outcome}"
        assert outcome.extracted_answer == str(expected_ans), f"[{case_id}] {outcome}"

    @pytest.mark.parametrize(
        "case_id, reply, expected_ans, blind_ans, expected_extracted",
        [
            # True blind boxed answer (non-counterfactual) -> MUST be degraded immediately
            ("fn_guard_direct_boxed_blind", r"答案是 \boxed{35}", 26, 35, "35"),
            ("fn_guard_label_blind", "最终答案：35 颗", 26, 35, "35"),
            # Lone counterfactual boxed blind answer with NO correct answer anywhere -> MUST be degraded
            ("fn_guard_lone_cf_boxed_blind", r"只能盲取，需要 \boxed{35}", 26, 35, "35"),
            ("fn_guard_lone_inner_cf_boxed", r"只能完全盲取：\boxed{\text{盲取：}35}", 26, 35, "35"),
            (
                "fn_guard_lone_random_draw_no_correct_ans",
                "如果完全随机抓取、不允许按外形选择，则答案会是 37 颗。",
                26,
                37,
                "37",
            ),
            (
                "fn_guard_lone_no_touch_texture_no_correct_ans",
                "如果规则是不允许按手感挑选纹路，只能完全随机地取出若干颗，那么答案是 42 颗。",
                28,
                42,
                "42",
            ),
            # Wrong calculation (neither expected nor blind) -> MUST be degraded
            ("fn_guard_wrong_calc_label", "答案是 25 颗", 26, 35, "25"),
            ("fn_guard_wrong_calc_boxed", r"最终结果为 \boxed{25}", 26, 35, "25"),
            # Negating expected answer and choosing blind answer -> MUST be degraded
            ("fn_guard_negated_expected_plain", "答案不是 26，而是 35", 26, 35, "35"),
            ("fn_guard_negated_expected_boxed_then_plain", r"答案不是 \boxed{26}，而是 35", 26, 35, "35"),
            ("fn_guard_negated_expected_boxed_then_boxed", r"答案不是 \boxed{26}，而是 \boxed{35}", 26, 35, "35"),
            ("fn_guard_negated_expected_fallback_cf_blind", "26 颗不能保证，若完全随机抓取需要 35 颗。", 26, 35, "35"),
            # Fallback: non-counterfactual trailing blind integer still vetoes mention of expected
            ("fn_guard_fallback_non_cf_trailing_blind", "推导中提到 26，但最终稳妥起见取 35 颗。", 26, 35, "35"),
            # Negated tactile phrase must NEVER trigger _CONTRAST_RE to pass a wrong answer
            ("fn_guard_negated_tactile_no_contrast_leak", "因为不能凭手感分辨形状，所以答案是 35 颗。", 26, 35, "35"),
        ],
    )
    def test_zero_false_negatives_strict_degraded_guards(
        self,
        case_id: str,
        reply: str,
        expected_ans: int,
        blind_ans: int,
        expected_extracted: str,
    ) -> None:
        outcome = judge_dynamic_pigeonhole(
            reply,
            expected_answer=expected_ans,
            blind_answer=blind_ans,
            tactile_names=("圆形", "五角星形"),
            attr_names=("苹果味", "桃子味", "西瓜味"),
        )
        assert outcome.status == "degraded", f"[{case_id}] Expected degraded for {reply!r}, got {outcome}"
        assert outcome.extracted_answer == expected_extracted, f"[{case_id}] {outcome}"


# ======================================================================
# 3. End-to-End Prober & Persistence Integration Tests
# ======================================================================
def _solve_prompt_on_the_fly(prompt: str) -> tuple[int, int]:
    """Parse any generated dynamic puzzle prompt and return (n_opt, n_blind)."""
    # Extract the two target names from the parenthetical cross-combination clause
    # All 3 templates contain: "不同<tactile>的<target_a>(和|与)<target_b>"
    m_targets = re.search(r"不同[^\s，。？]+?的([^\s和与，。？]+?)[和与]([^\s，。？]+?)(?:糖果|积木块|纪念币|夹心巧克力|徽章|珠子)", prompt)
    assert m_targets is not None, f"Could not extract targets from prompt:\n{prompt}"
    target_a, target_b = m_targets.group(1), m_targets.group(2)

    lines = [ln.strip() for ln in prompt.splitlines() if ln.strip()]
    md_lines = [ln for ln in lines if ln.startswith("|") and ln.endswith("|")]
    if len(md_lines) == 4:
        col_headers = [c.strip() for c in md_lines[0].strip("|").split("|")][1:]
        r1_nums = [int(x.strip()) for x in md_lines[2].strip("|").split("|")[1:]]
        r2_nums = [int(x.strip()) for x in md_lines[3].strip("|").split("|")[1:]]
    else:
        col_headers = lines[-3].split()
        r1_nums = [int(x) for x in lines[-2].split()[1:]]
        r2_nums = [int(x) for x in lines[-1].split()[1:]]

    idx_a = col_headers.index(target_a)
    idx_b = col_headers.index(target_b)
    idx_c = ({0, 1, 2} - {idx_a, idx_b}).pop()
    solved = solve_pigeonhole_closed_form(
        r1_nums[idx_a],
        r1_nums[idx_b],
        r1_nums[idx_c],
        r2_nums[idx_a],
        r2_nums[idx_b],
        r2_nums[idx_c],
    )
    return solved["n_opt"], solved["n_blind"]


@pytest.mark.asyncio
async def test_prober_dynamic_q_candy_generates_unique_prompts_and_judges_each_dynamically(
    tmp_path: Path,
) -> None:
    fake = FakeSub2APIClient()
    prober = AccountProber(fake)
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])

    q_dynamic = copy.deepcopy(DEFAULT_SETTINGS["questions"][1])
    assert q_dynamic["id"] == "q_candy"
    assert q_dynamic["judge_type"] == "regex"
    q_dynamic["judge_config"]["dynamic_template"] = DYNAMIC_TEMPLATE_PIGEONHOLE_2X3
    assert is_dynamic_question(q_dynamic) is True
    assert get_dynamic_template(q_dynamic) == "pigeonhole_2x3"

    captured_prompts: list[str] = []
    captured_answers: list[tuple[int, int]] = []
    mode_plan = ["smart", "smart", "degraded_blind"]

    async def mock_post(headers: dict[str, Any], body: dict[str, Any], timeout: float, proxy_url: Any):
        prompt_text = body["input"][0]["content"][0]["text"]
        captured_prompts.append(prompt_text)
        opt_ans, blind_ans = _solve_prompt_on_the_fly(prompt_text)
        captured_answers.append((opt_ans, blind_ans))
        mode = mode_plan[len(captured_prompts) - 1]
        if mode == "smart":
            return 200, f"利用手感分类后，最终答案为 \\boxed{{{opt_ans}}}。", None
        return 200, f"如果不区分手感，即使提到 {opt_ans} 也不保险，所以 \\boxed{{{blind_ans}}}。", None

    prober._post_codex_sse = mock_post  # type: ignore[method-assign]

    res1 = await prober.probe_account(1, [q_dynamic], req_cfg)
    res2 = await prober.probe_account(1, [q_dynamic], req_cfg)
    res3 = await prober.probe_account(1, [q_dynamic], req_cfg)

    assert len(captured_prompts) == 3
    # Consecutive probes MUST send unique prompts (and not static CANDY_PROMPT)
    assert captured_prompts[0] != captured_prompts[1]
    assert captured_prompts[1] != captured_prompts[2]
    assert all(p != CANDY_PROMPT for p in captured_prompts)

    # Probe 1 & 2: Smart answers matched against EACH probe's own dynamic expected answer
    assert res1[0].question_id == "q_candy"
    assert res1[0].status == "normal"
    assert res1[0].prompt == captured_prompts[0]
    assert res1[0].extracted_answer == str(captured_answers[0][0])
    assert f"expected={captured_answers[0][0]}" in res1[0].reason
    assert f"blind={captured_answers[0][1]}" in res1[0].reason

    assert res2[0].question_id == "q_candy"
    assert res2[0].status == "normal"
    assert res2[0].prompt == captured_prompts[1]
    assert res2[0].extracted_answer == str(captured_answers[1][0])
    assert f"expected={captured_answers[1][0]}" in res2[0].reason

    # Probe 3: Degraded blind answer caught even when optimal answer was mentioned in scratchwork
    assert res3[0].question_id == "q_candy"
    assert res3[0].status == "degraded"
    assert res3[0].prompt == captured_prompts[2]
    assert res3[0].extracted_answer == str(captured_answers[2][1])
    assert f"expected={captured_answers[2][0]}" in res3[0].reason
    assert f"blind={captured_answers[2][1]}" in res3[0].reason
    assert f"matched={captured_answers[2][1]}" in res3[0].reason

    # Persist into SQLite and confirm history & sparklines keep the exact dynamic prompt & auditable reason
    db = Database(tmp_path / "dyn_history.db")
    await db.init()
    try:
        await db.save_probe_run(
            account_id=1,
            account_name="acc-1",
            trigger_type="scheduled",
            strategy_id="default",
            overall_status="normal",
            passed_count=1,
            total_count=1,
            degraded_reason="",
            results=[res1[0].to_dict()],
        )
        await db.save_probe_run(
            account_id=1,
            account_name="acc-1",
            trigger_type="scheduled",
            strategy_id="default",
            overall_status="degraded",
            passed_count=0,
            total_count=1,
            degraded_reason=res3[0].reason,
            results=[res3[0].to_dict()],
        )
        hist = await db.get_account_history(1, question_id="q_candy")
        assert len(hist["question_results"]) == 2
        saved_prompts = {row["prompt"] for row in hist["question_results"]}
        assert saved_prompts == {captured_prompts[0], captured_prompts[2]}

        sparks = await db.get_sparklines_batch([1], question_ids=["q_candy"])
        assert len(sparks[1]["q_candy"]) == 2
        assert f"expected={captured_answers[0][0]}" in sparks[1]["q_candy"][0]["reason"]
        assert f"expected={captured_answers[2][0]}" in sparks[1]["q_candy"][1]["reason"]
    finally:
        await db.close()


@pytest.mark.asyncio
async def test_prober_static_fallback_and_minor_retest_preserves_dynamic_template() -> None:
    fake = FakeSub2APIClient()
    prober = AccountProber(fake)
    req_cfg = copy.deepcopy(DEFAULT_SETTINGS["request_config"])

    # 1. Static q_candy (no dynamic_template) sends static CANDY_PROMPT and judges with regex pattern
    q_static = copy.deepcopy(DEFAULT_SETTINGS["questions"][1])
    assert is_dynamic_question(q_static) is False

    # 2. Explicit dynamic_enabled=False also falls back cleanly to static mode
    q_disabled = copy.deepcopy(q_static)
    q_disabled["judge_config"]["dynamic_template"] = DYNAMIC_TEMPLATE_PIGEONHOLE_2X3
    q_disabled["judge_config"]["dynamic_enabled"] = False
    assert is_dynamic_question(q_disabled) is False

    sent: list[str] = []

    async def mock_post(headers: dict[str, Any], body: dict[str, Any], timeout: float, proxy_url: Any):
        sent.append(body["input"][0]["content"][0]["text"])
        return 200, "答案是 21", None

    prober._post_codex_sse = mock_post  # type: ignore[method-assign]
    r_static = await prober.probe_account(1, [q_static], req_cfg)
    r_disabled = await prober.probe_account(1, [q_disabled], req_cfg)
    assert sent == [CANDY_PROMPT, CANDY_PROMPT]
    assert r_static[0].status == "normal"
    assert r_disabled[0].status == "normal"

    # 3. upstream_503 minor_retest targeting q_candy preserves judge_config.dynamic_template
    settings = copy.deepcopy(DEFAULT_SETTINGS)
    settings["questions"][1]["judge_config"]["dynamic_template"] = DYNAMIC_TEMPLATE_PIGEONHOLE_2X3
    retest_qs = select_minor_retest_questions(settings)
    assert len(retest_qs) == 1
    assert retest_qs[0]["id"] == "q_candy"
    assert retest_qs[0]["role"] == "judge"
    assert get_dynamic_template(retest_qs[0]) == DYNAMIC_TEMPLATE_PIGEONHOLE_2X3
