from __future__ import annotations

import re
from typing import Any, Optional

from .models import JudgeOutcome
from .utils import truncate_preview

DEFAULT_CIALLO_NORMAL_PATTERNS = [
    "c・w<",
    "∠・ω<",
    "∠・w<",
    "c·w<",
    "∠·ω<",
    "⌒★",
    "★",
    "☆",
    "(∠",
    "(c・",
    "(c·",
]

# Priority 1: LaTeX \boxed{...} (allows nested braces like \boxed{\text{21}} or \boxed{\mathbf{21}})
BOXED_RE = re.compile(r"\\+boxed\s*\{([^{}]*(?:\{[^{}]*\}[^{}]*)*)\}", re.IGNORECASE)

# Negation / counterexample phrases right after a candidate number (e.g. "20 颗也不能保证配成")
NEGATION_PHRASE_RE = re.compile(
    r"(?:也?不能|无法|不够|不足|不行|不保证|做不到|不满足|不能保证|并不能|仍不能|依然不能|还是不能|还不能|not\s+enough|cannot\s+guarantee|can't\s+guarantee)",
    re.IGNORECASE,
)

# Subcategory qualifiers right after/before a partial count (e.g. "至少要摸 16 颗圆形糖", "圆形至少 9 颗")
SUBCATEGORY_AFTER_RE = re.compile(
    r"^[\s\*]*(?:个|颗|粒|枚|只)?[\s\*]*的?(?:圆形|五角星|星形|苹果|桃子|西瓜)"
)
SUBCATEGORY_BEFORE_RE = re.compile(
    r"(?:圆形|五角星形?|星形|苹果味?|桃子味?|西瓜味?)\s*$"
)

# Priority 2: Explicit answer labels
EXPLICIT_ANSWER_PATTERNS = [
    re.compile(
        r"(?:最终答案|正确答案|标准答案|最终结论|最终结果|答案|结论|答)\s*(?:应当是|应该是|是|为|：|:|=|≈|\s|\*){0,8}([^\n。；！？]{1,80})",
        re.IGNORECASE,
    ),
    re.compile(
        r"(?:final\s+answer|the\s+answer)\s*(?:is|:|=|\s|\*){0,8}([^\n.!?;]{1,60})",
        re.IGNORECASE,
    ),
]

# Priority 3: Conclusion sentence starters
CONCLUSION_SENTENCE_RE = re.compile(
    r"(?:^|[，,：:\s])(?:因此|所以|综上(?:所述)?|故|总之)(?:[，,：:\s]|$)",
)

# Priority 4 & 5: Minimum draw / total count patterns
MIN_DRAW_RE = re.compile(
    r"(?:最少|至少)(?:需要|要|应|得)?(?:取出|摸出|拿出|抽取|摸|拿|抽)([^\d\n。；！？]{0,12})(\*{0,2}\d+\*{0,2}(?:\s*[+\-×x*/]\s*\*{0,2}\d+\*{0,2})*(?:\s*=\s*\*{0,2}\d+\*{0,2})?)",
    re.IGNORECASE,
)
TOTAL_COUNT_RE = re.compile(
    r"(?:总共|一共|合计|也共|总计|共)\s*\*{0,2}(\d+)\*{0,2}\s*(?:个|颗|粒|枚|只)",
)
EN_MIN_NUM_RE = re.compile(
    r"(?:minimum\s+number(?:\s+of\s+\w+)?)([^\n.!?;]{1,60})",
    re.IGNORECASE,
)

BOLD_CHUNK_RE = re.compile(r"\*\*([^*]+?)\*\*")
INT_RE = re.compile(r"(?<!\d)(\d+)(?!\d)")
PURE_NUM_RE = re.compile(r"^[\s\*\$`~（(【\[：:]*(\d+)[\s\*\$`~）)】\]。！!.,，个颗粒枚只]*$")


def _normalize_ciallo_text(text: str, case_sensitive: bool) -> str:
    # Normalize full-width wave / middle dots / brackets / exclamation marks
    trans = str.maketrans(
        {
            "～": "~",
            "·": "・",
            "•": "・",
            "･": "・",
            "（": "(",
            "）": ")",
            "！": "!",
            "＜": "<",
            "＞": ">",
        }
    )
    out = text.translate(trans)
    return out if case_sensitive else out.lower()


def _normalize_number_str(num_str: str) -> str:
    cleaned = re.sub(r"[,\s_]", "", str(num_str or "").strip())
    if not cleaned:
        return ""
    if cleaned.isdigit():
        stripped = cleaned.lstrip("0")
        return stripped if stripped else "0"
    return cleaned


def _is_negated_after(text: str, num_end: int) -> bool:
    """Return True if a negation/counterexample phrase appears within ~10 chars after a number."""
    tail = text[num_end : num_end + 18]
    # Stop at clause/sentence or parenthetical boundaries so e.g. "21个（不是20）" does not negate 21
    clause_tail = re.split(r"[\n。；！？，,（(\[\(]", tail, maxsplit=1)[0]
    cleaned = clause_tail.replace("*", "").strip()
    window = cleaned[:14]
    return NEGATION_PHRASE_RE.search(window) is not None


def _is_subcategory_after(text: str, num_end: int) -> bool:
    """Return True if the number+unit is immediately followed by a shape/flavor subcategory qualifier."""
    tail = text[num_end : num_end + 16]
    return SUBCATEGORY_AFTER_RE.match(tail) is not None


def _is_subcategory_before(text: str, kw_start: int) -> bool:
    prefix = text[max(0, kw_start - 10) : kw_start]
    return SUBCATEGORY_BEFORE_RE.search(prefix) is not None


def _extract_number_from_span(
    full_text: str,
    span_start: int,
    span_end: int,
    *,
    reject_subcategory: bool = False,
    max_scan_chars: Optional[int] = None,
) -> Optional[str]:
    segment = full_text[span_start:span_end]
    if "=" in segment:
        eq_idx = segment.rfind("=")
        after_eq = segment[eq_idx + 1 :]
        for m in INT_RE.finditer(after_eq):
            abs_end = span_start + eq_idx + 1 + m.end()
            if _is_negated_after(full_text, abs_end):
                continue
            if reject_subcategory and _is_subcategory_after(full_text, abs_end):
                continue
            return _normalize_number_str(m.group(1))
        return None

    scan_seg = segment[:max_scan_chars] if max_scan_chars is not None else segment
    for m in INT_RE.finditer(scan_seg):
        abs_end = span_start + m.end()
        if _is_negated_after(full_text, abs_end):
            continue
        if reject_subcategory and _is_subcategory_after(full_text, abs_end):
            continue
        return _normalize_number_str(m.group(1))
    return None


def _find_min_draw_matches(full_text: str, region_start: int, region_end: int) -> list[tuple[int, str]]:
    """Find valid non-negated, non-subcategory min-draw matches inside full_text[region_start:region_end]."""
    region = full_text[region_start:region_end]
    found: list[tuple[int, str]] = []
    for m in MIN_DRAW_RE.finditer(region):
        kw_abs_start = region_start + m.start()
        if _is_subcategory_before(full_text, kw_abs_start):
            continue
        expr_abs_start = region_start + m.start(2)
        expr_abs_end = region_start + m.end(2)
        num = _extract_number_from_span(
            full_text,
            expr_abs_start,
            expr_abs_end,
            reject_subcategory=True,
        )
        if num is not None:
            found.append((kw_abs_start, num))
    return found


def _extract_number_answer(raw_answer: str) -> Optional[str]:
    text = (raw_answer or "").strip()
    if not text:
        return None

    # Fast path: pure number answer (e.g. "21", "**21**", "21个。")
    m_pure = PURE_NUM_RE.match(text)
    if m_pure:
        return _normalize_number_str(m_pure.group(1))

    # Priority 1: Last LaTeX \boxed{...} (filtering negated occurrences)
    boxed_matches = list(BOXED_RE.finditer(text))
    for bm in reversed(boxed_matches):
        if _is_negated_after(text, bm.end()):
            continue
        inner = bm.group(1)
        nums = INT_RE.findall(inner)
        if nums:
            return _normalize_number_str(nums[-1])

    # Priority 2: Explicit answer labels (last valid match in response)
    best_p2_pos = -1
    best_p2_num: Optional[str] = None
    for pat in EXPLICIT_ANSWER_PATTERNS:
        for m in pat.finditer(text):
            val = _extract_number_from_span(
                text,
                m.start(1),
                m.end(1),
                reject_subcategory=False,
                max_scan_chars=36,
            )
            if val is not None and m.start() >= best_p2_pos:
                best_p2_pos = m.start()
                best_p2_num = val
    if best_p2_num is not None:
        return best_p2_num

    # Priority 3: Conclusion sentences starting with 因此 / 所以 / 综上 / 故 / 总之
    # (excluding counterexample/negated numbers and subcategory partial counts)
    best_p3_pos = -1
    best_p3_num: Optional[str] = None
    for sm in re.finditer(r"[^。！？\n]+", text):
        sent = sm.group(0)
        cm = CONCLUSION_SENTENCE_RE.search(sent)
        if cm is None:
            continue
        tail_start = sm.start() + cm.end()
        tail_end = sm.end()
        # Check min-draw phrases inside the conclusion sentence
        for pos, val in _find_min_draw_matches(text, tail_start, tail_end):
            if pos >= best_p3_pos:
                best_p3_pos = pos
                best_p3_num = val
        # Check explicit total count phrases inside the conclusion sentence (e.g. "因此共 21 颗")
        for tm in TOTAL_COUNT_RE.finditer(text[tail_start:tail_end]):
            abs_num_end = tail_start + tm.end(1)
            if _is_negated_after(text, abs_num_end) or _is_subcategory_after(text, abs_num_end):
                continue
            pos = tail_start + tm.start()
            if pos >= best_p3_pos:
                best_p3_pos = pos
                best_p3_num = _normalize_number_str(tm.group(1))
        # Check bare "因此最少/至少需要 21 个" (without draw verb)
        bare_re = re.compile(r"(?:最少|至少|需要|要)\s*(?:为|是)?\s*\*{0,2}(\d+)\*{0,2}\s*(?:个|颗|粒|枚|只)?")
        for bm in bare_re.finditer(text[tail_start:tail_end]):
            abs_kw_start = tail_start + bm.start()
            abs_num_end = tail_start + bm.end(1)
            if (
                _is_negated_after(text, abs_num_end)
                or _is_subcategory_after(text, abs_num_end)
                or _is_subcategory_before(text, abs_kw_start)
            ):
                continue
            if abs_kw_start >= best_p3_pos:
                best_p3_pos = abs_kw_start
                best_p3_num = _normalize_number_str(bm.group(1))
    if best_p3_num is not None:
        return best_p3_num

    # Priority 4: Opening lead / first sentence main conclusion (e.g. "最少需要摸出 **21 颗**：圆形 9 颗...")
    first_break = re.search(r"[。！？\n]", text)
    first_sent_end = first_break.start() if first_break is not None else len(text)
    lead_spans = [(0, first_sent_end)]
    if first_sent_end < min(len(text), 120):
        # Also allow first line up to 120 chars only if first sentence didn't already match
        first_nl = text.find("\n")
        first_line_end = min(len(text), 120, first_nl if first_nl != -1 else len(text))
        if first_line_end > first_sent_end:
            lead_spans.append((0, first_line_end))

    for l_start, l_end in lead_spans:
        lead_matches = _find_min_draw_matches(text, l_start, l_end)
        if lead_matches:
            return lead_matches[0][1]

    # Priority 5: Full-text non-subcategory, non-negated min-draw / total count phrases (last valid match)
    best_p5_pos = -1
    best_p5_num: Optional[str] = None
    for pos, val in _find_min_draw_matches(text, 0, len(text)):
        if pos >= best_p5_pos:
            best_p5_pos = pos
            best_p5_num = val
    for tm in TOTAL_COUNT_RE.finditer(text):
        abs_num_end = tm.end(1)
        if _is_negated_after(text, abs_num_end) or _is_subcategory_after(text, abs_num_end):
            continue
        if tm.start() >= best_p5_pos:
            best_p5_pos = tm.start()
            best_p5_num = _normalize_number_str(tm.group(1))
    for em in EN_MIN_NUM_RE.finditer(text):
        val = _extract_number_from_span(text, em.start(1), em.end(1), reject_subcategory=False, max_scan_chars=40)
        if val is not None and em.start() >= best_p5_pos:
            best_p5_pos = em.start()
            best_p5_num = val
    if best_p5_num is not None:
        return best_p5_num

    # Priority 6: Bold numbers **21** in last 3 non-empty lines or first non-empty line (non-negated)
    line_spans = [(m.start(), m.end()) for m in re.finditer(r"[^\n]+", text) if m.group(0).strip()]
    candidate_line_spans: list[tuple[int, int]] = []
    if line_spans:
        candidate_line_spans.extend(reversed(line_spans[-3:]))
        if line_spans[0] not in candidate_line_spans:
            candidate_line_spans.append(line_spans[0])
    for ls, le in candidate_line_spans:
        bold_matches = list(BOLD_CHUNK_RE.finditer(text[ls:le]))
        for bm in reversed(bold_matches):
            val = _extract_number_from_span(
                text,
                ls + bm.start(1),
                ls + bm.end(1),
                reject_subcategory=True,
            )
            if val is not None:
                return val

    # Priority 7: Fallback to last non-negated standalone integer walking backwards by sentence
    sentence_spans = [(m.start(), m.end()) for m in re.finditer(r"[^。！？\n]+", text) if m.group(0).strip()]
    for ss, se in reversed(sentence_spans):
        int_matches = list(INT_RE.finditer(text[ss:se]))
        # Prefer non-negated AND non-subcategory integer first
        for im in reversed(int_matches):
            abs_end = ss + im.end()
            if _is_negated_after(text, abs_end) or _is_subcategory_after(text, abs_end):
                continue
            return _normalize_number_str(im.group(1))
        # Then allow any non-negated integer in that sentence
        for im in reversed(int_matches):
            abs_end = ss + im.end()
            if _is_negated_after(text, abs_end):
                continue
            return _normalize_number_str(im.group(1))

    return None


# Backwards-compatible alias
extract_final_number = _extract_number_answer


def _match_pattern(text: str, norm_text: str, pattern: str, case_sensitive: bool) -> bool:
    if not pattern:
        return False
    # Explicit regex prefix
    if pattern.startswith("re:") or pattern.startswith("regex:"):
        raw_pat = pattern.split(":", 1)[1]
        flags = 0 if case_sensitive else re.IGNORECASE
        try:
            return re.search(raw_pat, text, flags) is not None
        except re.error:
            return False

    # Direct substring check (both original and normalized forms)
    pat_cmp = pattern if case_sensitive else pattern.lower()
    text_cmp = text if case_sensitive else text.lower()
    if pat_cmp in text_cmp:
        return True
    norm_pat = _normalize_ciallo_text(pattern, case_sensitive)
    if norm_pat in norm_text:
        return True

    # Try regex fallback only when pattern looks like a valid regex with regex metacharacters
    if any(ch in pattern for ch in ("^", "$", "\\", ".*", ".+", "[", "|")):
        flags = 0 if case_sensitive else re.IGNORECASE
        try:
            if re.search(pattern, text, flags) is not None:
                return True
        except re.error:
            pass
    return False


def _evaluate_ciallo(raw_answer: str, cfg: dict[str, Any], fail_status: str) -> JudgeOutcome:
    text = (raw_answer or "").strip()
    preview = truncate_preview(text, 80)
    if not text:
        return JudgeOutcome(status=fail_status, extracted_answer="", reason="回复为空，判定降智")

    case_sensitive = bool(cfg.get("case_sensitive", False))
    normal_patterns = cfg.get("normal_patterns") or DEFAULT_CIALLO_NORMAL_PATTERNS
    degraded_patterns = cfg.get("degraded_patterns") or []

    norm_text = _normalize_ciallo_text(text, case_sensitive)
    has_ciallo = ("Ciallo" in text or "ciallo" in text) if case_sensitive else ("ciallo" in norm_text)

    if has_ciallo:
        for pat in normal_patterns:
            if _match_pattern(text, norm_text, str(pat), case_sensitive):
                return JudgeOutcome(
                    status="normal",
                    extracted_answer=preview,
                    reason=f"匹配正常 Ciallo 暗号特征 ({pat})",
                )

    flags = 0 if case_sensitive else re.IGNORECASE
    for dpat in degraded_patterns:
        raw_dpat = str(dpat)
        if raw_dpat.startswith("re:") or raw_dpat.startswith("regex:"):
            raw_dpat = raw_dpat.split(":", 1)[1]
        try:
            if re.search(raw_dpat, text, flags) is not None or re.search(raw_dpat, norm_text, flags) is not None:
                return JudgeOutcome(
                    status=fail_status,
                    extracted_answer=preview,
                    reason="仅回复普通 Ciallo 问候（无颜文字暗号），判定降智",
                )
        except re.error:
            if _match_pattern(text, norm_text, raw_dpat, case_sensitive):
                return JudgeOutcome(
                    status=fail_status,
                    extracted_answer=preview,
                    reason="命中降智特征模式，判定降智",
                )

    if has_ciallo:
        return JudgeOutcome(
            status=fail_status,
            extracted_answer=preview,
            reason="回复含 Ciallo 但缺少正常颜文字/星号暗号特征，判定降智",
        )
    return JudgeOutcome(
        status=fail_status,
        extracted_answer=preview,
        reason="回复未匹配正常 Ciallo 暗号特征，判定降智",
    )


def _evaluate_number_answer(raw_answer: str, cfg: dict[str, Any], fail_status: str) -> JudgeOutcome:
    expected = _normalize_number_str(str(cfg.get("expected_number", "")).strip())
    extracted = extract_final_number(raw_answer)
    if not extracted:
        return JudgeOutcome(
            status=fail_status,
            extracted_answer="",
            reason=f"未能提取到有效数字答案（预期 {expected}）",
        )
    if expected and extracted == expected:
        return JudgeOutcome(
            status="normal",
            extracted_answer=extracted,
            reason=f"推理答案正确（提取数字 {extracted} == 预期 {expected}）",
        )
    return JudgeOutcome(
        status=fail_status,
        extracted_answer=extracted,
        reason=f"预期 {expected}，实际回答 {extracted}",
    )


def _evaluate_exact(raw_answer: str, cfg: dict[str, Any], fail_status: str) -> JudgeOutcome:
    text = (raw_answer or "").strip()
    expected = str(cfg.get("expected", cfg.get("expected_text", ""))).strip()
    case_sensitive = bool(cfg.get("case_sensitive", False))
    lhs = text if case_sensitive else text.lower()
    rhs = expected if case_sensitive else expected.lower()
    preview = truncate_preview(text, 80)
    if lhs == rhs:
        return JudgeOutcome(status="normal", extracted_answer=preview, reason="精确匹配成功")
    return JudgeOutcome(
        status=fail_status,
        extracted_answer=preview,
        reason=f"精确匹配失败（预期 '{expected}'）",
    )


def _extract_keyword_list(cfg: dict[str, Any], *keys: str) -> list[str]:
    raw: Any = None
    for key in keys:
        val = cfg.get(key)
        if val is not None and val != "" and val != []:
            raw = val
            break
    if raw is None:
        return []
    if isinstance(raw, str):
        parts = re.split(r"[,，\n]+", raw)
        return [p.strip() for p in parts if p.strip()]
    if isinstance(raw, (list, tuple, set)):
        out: list[str] = []
        for item in raw:
            s = str(item).strip()
            if s:
                out.append(s)
        return out
    s = str(raw).strip()
    return [s] if s else []


def _evaluate_contains(raw_answer: str, cfg: dict[str, Any], fail_status: str) -> JudgeOutcome:
    text = (raw_answer or "").strip()
    patterns = _extract_keyword_list(cfg, "keywords", "patterns", "expected")
    case_sensitive = bool(cfg.get("case_sensitive", False))
    match_all = bool(cfg.get("match_all", False)) or str(cfg.get("match_mode", "any")).strip().lower() == "all"
    preview = truncate_preview(text, 80)

    if not patterns:
        return JudgeOutcome(status="normal", extracted_answer=preview, reason="未配置关键词，默认通过")

    haystack = text if case_sensitive else text.lower()
    matched = [p for p in patterns if (p if case_sensitive else p.lower()) in haystack]

    ok = len(matched) == len(patterns) if match_all else len(matched) > 0
    if ok:
        return JudgeOutcome(
            status="normal",
            extracted_answer=preview,
            reason=f"命中关键词: {', '.join(matched[:3])}",
        )
    return JudgeOutcome(
        status=fail_status,
        extracted_answer=preview,
        reason=f"未包含预期关键词: {', '.join(patterns[:3])}",
    )


def _evaluate_not_contains(raw_answer: str, cfg: dict[str, Any], fail_status: str) -> JudgeOutcome:
    text = (raw_answer or "").strip()
    patterns = _extract_keyword_list(cfg, "keywords", "forbidden", "patterns")
    case_sensitive = bool(cfg.get("case_sensitive", False))
    preview = truncate_preview(text, 80)

    haystack = text if case_sensitive else text.lower()
    hit = [p for p in patterns if (p if case_sensitive else p.lower()) in haystack]
    if hit:
        return JudgeOutcome(
            status=fail_status,
            extracted_answer=preview,
            reason=f"命中禁止关键词: {', '.join(hit[:3])}",
        )
    return JudgeOutcome(status="normal", extracted_answer=preview, reason="未命中禁止关键词，正常")


def _evaluate_regex(raw_answer: str, cfg: dict[str, Any], fail_status: str) -> JudgeOutcome:
    text = (raw_answer or "").strip()
    pattern = str(cfg.get("pattern", "")).strip()
    case_sensitive = bool(cfg.get("case_sensitive", False))
    invert = bool(cfg.get("invert", False)) or (cfg.get("must_match") is False)
    preview = truncate_preview(text, 80)
    if not pattern:
        return JudgeOutcome(status="normal", extracted_answer=preview, reason="未配置正则，默认通过")

    flags = 0 if case_sensitive else re.IGNORECASE
    try:
        m = re.search(pattern, text, flags)
    except re.error as exc:
        return JudgeOutcome(status=fail_status, extracted_answer=preview, reason=f"正则表达式无效: {exc}")

    matched = m is not None
    ok = (not matched) if invert else matched
    if ok:
        extracted = m.group(0) if m is not None else preview
        return JudgeOutcome(status="normal", extracted_answer=truncate_preview(extracted, 80), reason="正则校验通过")
    return JudgeOutcome(
        status=fail_status,
        extracted_answer=preview,
        reason=f"正则校验未通过 (pattern={pattern})",
    )


def evaluate_answer(question: dict[str, Any], raw_answer: str) -> JudgeOutcome:
    role = str(question.get("role", "judge")).strip().lower()
    fail_status = "observe_degraded" if role == "observe" else "degraded"
    judge_type = str(question.get("judge_type", "contains")).strip().lower()
    cfg = question.get("judge_config") if isinstance(question.get("judge_config"), dict) else {}

    if judge_type == "ciallo":
        return _evaluate_ciallo(raw_answer, cfg, fail_status)
    if judge_type == "number_answer":
        return _evaluate_number_answer(raw_answer, cfg, fail_status)
    if judge_type == "exact":
        return _evaluate_exact(raw_answer, cfg, fail_status)
    if judge_type in ("contains", "keyword_include"):
        return _evaluate_contains(raw_answer, cfg, fail_status)
    if judge_type in ("not_contains", "keyword_exclude"):
        return _evaluate_not_contains(raw_answer, cfg, fail_status)
    if judge_type in ("regex_match", "regex"):
        return _evaluate_regex(raw_answer, cfg, fail_status)
    if judge_type == "none":
        preview = truncate_preview(raw_answer, 80)
        return JudgeOutcome(status="normal", extracted_answer=preview, reason="自由测试完成")

    return _evaluate_contains(raw_answer, cfg, fail_status)
