from __future__ import annotations

import copy

from app.database import DEFAULT_SETTINGS
from app.judge import evaluate_answer
from app.prober import parse_codex_sse_lines
from app.utils import build_proxy_url, mask_proxy_url


def _get_builtin_question(qid: str) -> dict:
    for q in DEFAULT_SETTINGS["questions"]:
        if q["id"] == qid:
            return copy.deepcopy(q)
    raise KeyError(qid)


def _get_number_candy_question() -> dict:
    q = _get_builtin_question("q_candy")
    q["judge_type"] = "number_answer"
    q["judge_config"] = {"expected_number": "21"}
    return q


class TestCialloJudge:
    def test_ciallo_normal_variants(self) -> None:
        q = _get_builtin_question("q_ciallo")
        normal_replies = [
            "Ciallo~(c・w<)★",
            "Ciallo～(∠・ω< )⌒★",
            "Ciallo～(∠・ω< )⌒☆",
            "ciallo~(∠·ω<)⌒★",
            "Ciallo~(c·w<)★ 你好呀！",
            "Ciallo～(∠・w<)⌒★",
        ]
        for reply in normal_replies:
            outcome = evaluate_answer(q, reply)
            assert outcome.status == "normal", f"Expected normal for {reply!r}, got {outcome}"

    def test_ciallo_degraded_variants(self) -> None:
        q = _get_builtin_question("q_ciallo")
        degraded_replies = [
            "Ciallo!",
            "Ciallo",
            "ciallo！",
            "  Ciallo!  ",
            "Ciallo, how can I help you today?",
            "你好！有什么我可以帮你的吗？",
            "",
            "★抱歉我不知道你在说什么",  # has star but no ciallo
        ]
        for reply in degraded_replies:
            outcome = evaluate_answer(q, reply)
            assert outcome.status == "degraded", f"Expected degraded for {reply!r}, got {outcome}"

    def test_ciallo_observe_role_returns_observe_degraded(self) -> None:
        q = _get_builtin_question("q_ciallo")
        q["role"] = "observe"
        outcome = evaluate_answer(q, "Ciallo!")
        assert outcome.status == "observe_degraded"

        normal_outcome = evaluate_answer(q, "Ciallo～(∠・ω< )⌒★")
        assert normal_outcome.status == "normal"


class TestCandyDefaultContains21:
    def test_builtin_candy_passes_whenever_21_appears(self) -> None:
        q = _get_builtin_question("q_candy")
        for reply in (
            "21",
            "最少需要摸出 **21 颗**：圆形 9 颗，五角星形 12 颗。",
            "推导过程里 16 + 5 = 21，所以选 21。",
            "最终答案：21个糖果",
        ):
            outcome = evaluate_answer(q, reply)
            assert outcome.status == "normal", f"Expected normal for {reply!r}, got {outcome}"
            assert outcome.extracted_answer == "21"

    def test_builtin_candy_degraded_when_21_absent_or_embedded(self) -> None:
        q = _get_builtin_question("q_candy")
        for reply in ("20", "答案是 22", "121", "210", "抱歉，我无法回答"):
            outcome = evaluate_answer(q, reply)
            assert outcome.status == "degraded", f"Expected degraded for {reply!r}, got {outcome}"


class TestCandyNumberJudge:
    def test_candy_pure_number(self) -> None:
        q = _get_number_candy_question()
        for reply in ("21", " 21 ", "21个", "21颗。", "**21**", "021"):
            outcome = evaluate_answer(q, reply)
            assert outcome.status == "normal", f"Expected normal for {reply!r}, got {outcome}"
            assert outcome.extracted_answer == "21"

    def test_candy_long_reasoning_with_intermediate_numbers(self) -> None:
        q = _get_number_candy_question()
        reply = (
            "我们来一步步分析：\n"
            "圆形糖果总数：苹果味 7 个 + 桃子味 9 个 + 西瓜味 8 个 = 24 个。\n"
            "五角星形糖果总数：苹果味 7 个 + 桃子味 6 个 + 西瓜味 4 个 = 17 个。\n"
            "如果只拿某一种形状，最多拿 24 个也不会同时有不同形状；\n"
            "但题目允许手感分辨形状，我们可以事先决定取圆形和五角星形的数量分配：\n"
            "设取圆形 a 个，五角星形 b 个。最坏情况下圆形里先拿到 8 个西瓜和 9 个桃子（共 17 个），\n"
            "或者五角星里拿到 4 个西瓜和 6 个桃子（共 10 个）...\n"
            "经过枚举对比：\n"
            "- 情况 1：取 16 个圆形 + 5 个五角星 = 21 个，仍可能失败吗？\n"
            "- 情况 2：取 9 + 8 + 4 = 21 个。\n"
            "综上所述，最少需要取出 21 个糖果（注意不是 20 或 22 个）。"
        )
        outcome = evaluate_answer(q, reply)
        assert outcome.status == "normal", f"Got {outcome}"
        assert outcome.extracted_answer == "21"

    def test_candy_equation_in_conclusion(self) -> None:
        q = _get_number_candy_question()
        reply = "分析完成。因此最少需要取出 8 + 9 + 4 = 21 个糖果才能保证满足条件。"
        outcome = evaluate_answer(q, reply)
        assert outcome.status == "normal", f"Got {outcome}"
        assert outcome.extracted_answer == "21"

    def test_candy_latex_boxed_priority(self) -> None:
        q = _get_number_candy_question()
        reply = (
            "中间算出来某分支是 24，另一分支是 16。\n"
            "最后整理如下：\n"
            "$$\\boxed{21}$$"
        )
        outcome = evaluate_answer(q, reply)
        assert outcome.status == "normal", f"Got {outcome}"
        assert outcome.extracted_answer == "21"

        reply_nested = "因此结果为 \\boxed{\\text{21}}。"
        outcome2 = evaluate_answer(q, reply_nested)
        assert outcome2.status == "normal"
        assert outcome2.extracted_answer == "21"

    def test_candy_bold_in_last_lines(self) -> None:
        q = _get_number_candy_question()
        reply = "圆 7+9+8=24，星 7+6+4=17。\n综合考虑两种方案。\n**21**"
        outcome = evaluate_answer(q, reply)
        assert outcome.status == "normal"
        assert outcome.extracted_answer == "21"

    def test_candy_english_conclusion(self) -> None:
        q = _get_number_candy_question()
        reply = "Round total = 24, star total = 17. Final answer: 21 candies."
        outcome = evaluate_answer(q, reply)
        assert outcome.status == "normal"
        assert outcome.extracted_answer == "21"

    def test_candy_wrong_answers_detected_as_degraded(self) -> None:
        q = _get_number_candy_question()
        cases = [
            ("经过推算，最少需要取出 20 个糖果。", "20"),
            ("答案是 **22**。", "22"),
            ("最终答案：\\boxed{23}", "23"),
            ("答：16", "16"),
        ]
        for reply, expected_extracted in cases:
            outcome = evaluate_answer(q, reply)
            assert outcome.status == "degraded", f"Expected degraded for {reply!r}, got {outcome}"
            assert outcome.extracted_answer == expected_extracted
            assert "预期 21" in outcome.reason
            assert f"实际回答 {expected_extracted}" in outcome.reason

    def test_candy_no_number_reply(self) -> None:
        q = _get_number_candy_question()
        outcome = evaluate_answer(q, "抱歉，我无法回答这个问题。")
        assert outcome.status == "degraded"
        assert outcome.extracted_answer == ""
        assert "21" in outcome.reason

    def test_candy_observe_role_wrong_answer(self) -> None:
        q = _get_number_candy_question()
        q["role"] = "observe"
        outcome = evaluate_answer(q, "答案是 22")
        assert outcome.status == "observe_degraded"

    def test_candy_real_gpt_62_sol_response(self) -> None:
        q = _get_number_candy_question()
        real_reply = (
            "最少需要摸出 **21 颗**：圆形 9 颗，五角星形 12 颗。\n\n"
            "因为形状可以靠手感分辨，参赛者可以预先选定摸圆形和五角星形的数量。\n"
            "要配成「圆形苹果味＋五角星形桃子味」，至少要摸 18 颗圆形糖（9 桃子+8 西瓜+1 苹果）和 12 颗五角星形糖；\n"
            "要配成「圆形桃子味＋五角星形苹果味」，至少要摸 16 颗圆形糖和 5 颗五角星形糖，也共 21 颗。\n"
            "所以，即使可以边摸边决定下一颗的形状，20 颗也不能保证配成。"
        )
        outcome = evaluate_answer(q, real_reply)
        assert outcome.status == "normal", f"Got {outcome}"
        assert outcome.extracted_answer == "21"

    def test_candy_counterexample_last_sentence_and_subcategory_filtered(self) -> None:
        q = _get_number_candy_question()
        reply = (
            "推理过程：要配成「圆形桃子味＋五角星形苹果味」，"
            "至少要摸 16 颗圆形糖和 5 颗五角星形糖，也共 21 颗。"
            "所以，即使可以边摸边决定下一颗的形状，20 颗也不能保证配成。"
        )
        outcome = evaluate_answer(q, reply)
        assert outcome.status == "normal", f"Got {outcome}"
        assert outcome.extracted_answer == "21"

    def test_candy_wrong_lead_answer_not_masked_by_21_in_reasoning(self) -> None:
        q = _get_number_candy_question()
        reply = (
            "最少需要摸出 **19 颗**：圆形 10 颗，五角星形 9 颗。\n"
            "推导过程里，某种次优方案需要 16 颗圆形糖和 5 颗五角星形糖，也共 21 颗。"
        )
        outcome = evaluate_answer(q, reply)
        assert outcome.status == "degraded", f"Got {outcome}"
        assert outcome.extracted_answer == "19"

    def test_candy_counterexample_last_sentence_fallback_walks_back(self) -> None:
        q = _get_number_candy_question()
        reply = "通过枚举两种分配方案可得 21 颗即可满足要求。20 颗也不能保证。"
        outcome = evaluate_answer(q, reply)
        assert outcome.status == "normal", f"Got {outcome}"
        assert outcome.extracted_answer == "21"

    def test_candy_wrong_20_and_22_in_chinese_reasoning(self) -> None:
        q = _get_number_candy_question()
        r20 = "经过分析，最少需要摸出 **20 颗**：圆形 10 颗，五角星形 10 颗。19 颗也不能保证配成。"
        o20 = evaluate_answer(q, r20)
        assert o20.status == "degraded"
        assert o20.extracted_answer == "20"

        r22 = "圆形共 24 颗，五角星共 17 颗。因此最少需要取出 22 颗糖果才能保证配成。"
        o22 = evaluate_answer(q, r22)
        assert o22.status == "degraded"
        assert o22.extracted_answer == "22"


class TestCustomJudgeTypes:
    def test_exact_match(self) -> None:
        q = {
            "id": "q_exact",
            "role": "judge",
            "judge_type": "exact",
            "judge_config": {"expected": "PONG", "case_sensitive": False},
        }
        assert evaluate_answer(q, "  pong ").status == "normal"
        assert evaluate_answer(q, "ping").status == "degraded"

    def test_contains_any_and_all(self) -> None:
        q_any = {
            "id": "q_c1",
            "role": "judge",
            "judge_type": "contains",
            "judge_config": {"patterns": ["alpha", "beta"], "match_mode": "any"},
        }
        assert evaluate_answer(q_any, "Result is BETA").status == "normal"
        assert evaluate_answer(q_any, "Result is gamma").status == "degraded"

        q_all = {
            "id": "q_c2",
            "role": "judge",
            "judge_type": "contains",
            "judge_config": {"patterns": ["alpha", "beta"], "match_mode": "all"},
        }
        assert evaluate_answer(q_all, "alpha and beta").status == "normal"
        assert evaluate_answer(q_all, "only alpha").status == "degraded"

    def test_not_contains(self) -> None:
        q = {
            "id": "q_nc",
            "role": "judge",
            "judge_type": "not_contains",
            "judge_config": {"patterns": ["sorry", "cannot comply"]},
        }
        assert evaluate_answer(q, "Here is your solution.").status == "normal"
        assert evaluate_answer(q, "I'm sorry, I cannot comply.").status == "degraded"

    def test_regex_match_and_invert(self) -> None:
        q = {
            "id": "q_re",
            "role": "judge",
            "judge_type": "regex_match",
            "judge_config": {"pattern": r"\b42\b"},
        }
        assert evaluate_answer(q, "The answer is 42.").status == "normal"
        assert evaluate_answer(q, "The answer is 420.").status == "degraded"

        q_inv = {
            "id": "q_re_inv",
            "role": "judge",
            "judge_type": "regex_match",
            "judge_config": {"pattern": r"as an ai", "invert": True},
        }
        assert evaluate_answer(q_inv, "Direct helpful answer").status == "normal"
        assert evaluate_answer(q_inv, "As an AI language model...").status == "degraded"

    def test_frontend_alias_keyword_include_and_match_all(self) -> None:
        q_any = {
            "id": "q_ki_any",
            "role": "judge",
            "judge_type": "keyword_include",
            "judge_config": {"keywords": ["hello", "world"], "match_all": False},
        }
        assert evaluate_answer(q_any, "Say hello!").status == "normal"
        assert evaluate_answer(q_any, "goodbye").status == "degraded"

        q_all = {
            "id": "q_ki_all",
            "role": "judge",
            "judge_type": "keyword_include",
            "judge_config": {"keywords": ["hello", "world"], "match_all": True},
        }
        assert evaluate_answer(q_all, "hello brave world").status == "normal"
        assert evaluate_answer(q_all, "hello only").status == "degraded"

        # Comma-separated string compatibility
        q_csv = {
            "id": "q_ki_csv",
            "role": "judge",
            "judge_type": "keyword_include",
            "judge_config": {"keywords": "foo, bar", "match_all": True},
        }
        assert evaluate_answer(q_csv, "foo and bar").status == "normal"
        assert evaluate_answer(q_csv, "foo only").status == "degraded"

    def test_frontend_alias_keyword_exclude(self) -> None:
        q = {
            "id": "q_ke",
            "role": "judge",
            "judge_type": "keyword_exclude",
            "judge_config": {"keywords": ["refuse", "cannot help"]},
        }
        assert evaluate_answer(q, "Sure, here is the code.").status == "normal"
        assert evaluate_answer(q, "Sorry, I cannot help with that.").status == "degraded"

        q_csv = {
            "id": "q_ke_csv",
            "role": "judge",
            "judge_type": "keyword_exclude",
            "judge_config": {"keywords": "blocked, denied"},
        }
        assert evaluate_answer(q_csv, "allowed").status == "normal"
        assert evaluate_answer(q_csv, "Request was DENIED").status == "degraded"

    def test_frontend_alias_regex_and_must_match(self) -> None:
        q_must = {
            "id": "q_rx_true",
            "role": "judge",
            "judge_type": "regex",
            "judge_config": {"pattern": r"answer:\s*21", "must_match": True},
        }
        assert evaluate_answer(q_must, "Final answer: 21").status == "normal"
        assert evaluate_answer(q_must, "Final answer: 20").status == "degraded"

        q_must_not = {
            "id": "q_rx_false",
            "role": "judge",
            "judge_type": "regex",
            "judge_config": {"pattern": r"i am unable to", "must_match": False},
        }
        assert evaluate_answer(q_must_not, "Here is the answer: 21").status == "normal"
        assert evaluate_answer(q_must_not, "I am unable to comply.").status == "degraded"


class TestProberHelpers:
    def test_parse_codex_sse_lines(self) -> None:
        lines = [
            "event: response.output_text.delta",
            'data: {"type": "response.output_text.delta", "delta": "Ciallo~"}',
            'data: {"type": "response.output_text.delta", "delta": "(c・w<)★"}',
            'data: {"type": "response.completed", "response": {"output": []}}',
            "data: [DONE]",
        ]
        text, err = parse_codex_sse_lines(lines)
        assert err is None
        assert text == "Ciallo~(c・w<)★"

    def test_proxy_url_build_and_mask(self) -> None:
        url = build_proxy_url(
            {
                "protocol": "socks5",
                "host": "10.0.0.1",
                "port": 1080,
                "username": "u@name",
                "password": "p:w/d",
            }
        )
        assert url == "socks5://u%40name:p%3Aw%2Fd@10.0.0.1:1080"
        masked = mask_proxy_url(url)
        assert "p%3Aw%2Fd" not in masked
        assert "***" in masked
        assert "10.0.0.1:1080" in masked
