from __future__ import annotations

import random
import re
import unicodedata
from dataclasses import dataclass
from typing import Any, Optional, Sequence

from .models import JudgeOutcome

DYNAMIC_TEMPLATE_PIGEONHOLE_2X3 = "pigeonhole_2x3"
SUPPORTED_DYNAMIC_TEMPLATES = frozenset({DYNAMIC_TEMPLATE_PIGEONHOLE_2X3})

CELL_MIN = 4
CELL_MAX = 12
MIN_BLIND_GAP = 6
MIN_OPT_ANSWER = 17
MAX_OPT_ANSWER = 34


@dataclass(frozen=True)
class PigeonholeTheme:
    key: str
    container: str
    item: str
    unit: str
    attr_label: str
    attr_choices: tuple[str, ...]
    # Each tuple is (tactile_1, tactile_2, tactile_category_label)
    tactile_pairs: tuple[tuple[str, str, str], ...]


PIGEONHOLE_THEMES: tuple[PigeonholeTheme, ...] = (
    PigeonholeTheme(
        key="candy",
        container="黑色布袋",
        item="糖果",
        unit="颗",
        attr_label="口味",
        attr_choices=("苹果味", "桃子味", "西瓜味", "草莓味", "芒果味", "蓝莓味", "柠檬味"),
        tactile_pairs=(
            ("圆形", "五角星形", "形状"),
            ("方形", "三角形", "形状"),
            ("心形", "菱形", "形状"),
        ),
    ),
    PigeonholeTheme(
        key="blocks",
        container="不透明盒子",
        item="积木块",
        unit="块",
        attr_label="颜色",
        attr_choices=("红色", "蓝色", "黄色", "绿色", "橙色", "紫色", "白色"),
        tactile_pairs=(
            ("正方体", "圆柱体", "形状"),
            ("长方体", "三棱柱", "形状"),
            ("球体", "圆锥体", "形状"),
        ),
    ),
    PigeonholeTheme(
        key="tokens",
        container="盲盒暗箱",
        item="纪念币",
        unit="枚",
        attr_label="图案",
        attr_choices=("太阳图案", "月亮图案", "星辰图案", "松树图案", "山峰图案", "海浪图案", "飞鸟图案"),
        tactile_pairs=(
            ("光滑边缘", "锯齿边缘", "边缘类型"),
            ("厚款", "薄款", "厚薄规格"),
            ("大尺寸", "小尺寸", "尺寸规格"),
        ),
    ),
    PigeonholeTheme(
        key="chocolates",
        container="不透明密封袋",
        item="夹心巧克力",
        unit="颗",
        attr_label="夹心口味",
        attr_choices=("榛子味", "抹茶味", "焦糖味", "朗姆味", "香草味", "海盐味", "蓝莓味"),
        tactile_pairs=(
            ("球形", "立方体形", "外形"),
            ("水滴形", "扁圆形", "外形"),
            ("椭圆球形", "贝壳形", "外形"),
        ),
    ),
    PigeonholeTheme(
        key="badges",
        container="不透明抽奖箱",
        item="徽章",
        unit="枚",
        attr_label="主题颜色",
        attr_choices=("绯红色", "藏青色", "翠绿色", "琥珀色", "银白色", "曜黑色", "靛紫色"),
        tactile_pairs=(
            ("金属磨砂", "亚克力光滑", "材质"),
            ("圆角款", "尖角款", "边角形状"),
            ("浮雕立体", "平面光面", "表面工艺"),
        ),
    ),
    PigeonholeTheme(
        key="beads",
        container="不透明暗盒",
        item="珠子",
        unit="颗",
        attr_label="颜色",
        attr_choices=("朱红色", "天蓝色", "明黄色", "墨绿色", "象牙白", "深棕色", "浅粉色"),
        tactile_pairs=(
            ("带凹槽", "无凹槽", "纹路"),
            ("大号", "小号", "大小"),
            ("刻花纹", "光面", "表面纹路"),
        ),
    ),
)


@dataclass(frozen=True)
class DynamicPigeonholePuzzle:
    prompt: str
    expected_answer: int
    blind_answer: int
    adaptive_answer: int
    brute_force_answer: int
    optimal_allocation: tuple[int, int]
    matrix: tuple[tuple[int, int, int], tuple[int, int, int]]  # ((a1, b1, c1), (a2, b2, c2))
    column_order: tuple[str, str, str]  # randomized column names as rendered in table
    target_names: tuple[str, str]       # (A, B)
    decoy_name: str                     # C
    tactile_names: tuple[str, str]      # (S1, S2)
    theme_key: str
    template_index: int
    case_values: tuple[int, int, int, int]  # (N1, N2, N3, N4)

    @property
    def attr_names(self) -> tuple[str, str, str]:
        return (self.target_names[0], self.target_names[1], self.decoy_name)

    def compact_tag(self) -> str:
        (a1, b1, c1), (a2, b2, c2) = self.matrix
        return f"{self.theme_key}/t{self.template_index} {a1}/{b1}/{c1};{a2}/{b2}/{c2}"


def get_dynamic_template(question: dict[str, Any]) -> str:
    """Return normalized supported dynamic template name for a question, or '' if static."""
    cfg = question.get("judge_config")
    if not isinstance(cfg, dict):
        return ""
    if cfg.get("dynamic_enabled") is False:
        return ""
    tpl = str(cfg.get("dynamic_template") or "").strip().lower()
    return tpl if tpl in SUPPORTED_DYNAMIC_TEMPLATES else ""


def is_dynamic_question(question: dict[str, Any]) -> bool:
    return bool(get_dynamic_template(question))


# ----------------------------------------------------------------------
# Exact Mathematical Solvers & Strict Anti-Ambiguity Filters
# ----------------------------------------------------------------------
def solve_pigeonhole_closed_form(
    a1: int,
    b1: int,
    c1: int,
    a2: int,
    b2: int,
    c2: int,
) -> dict[str, Any]:
    """Compute closed-form static optimal, adaptive optimal, and blind answers."""
    r1 = a1 + b1 + c1
    r2 = a2 + b2 + c2
    total_a = a1 + a2
    total_b = b1 + b2
    total_c = c1 + c2

    n1 = max(a1, b1) + c1 + c2 + 2  # Guarantee both A1, B1 in S1 + >=1 of {A2, B2} in S2
    n2 = max(a2, b2) + c1 + c2 + 2  # Guarantee both A2, B2 in S2 + >=1 of {A1, B1} in S1
    n3 = a1 + b2 + c1 + c2 + 2      # Guarantee B1 in S1 AND A2 in S2
    n4 = b1 + a2 + c1 + c2 + 2      # Guarantee A1 in S1 AND B2 in S2
    n_opt = min(n1, n2, n3, n4)

    # Exact sequential adaptive minimax value (deciding next draw's tactile group after seeing previous items).
    # Enforcing n_adaptive == n_opt guarantees BOTH static & adaptive interpretations yield the exact same answer.
    n_adaptive = max(min(a1, a2), min(b1, b2)) + c1 + c2 + 2

    # Blind answer ignoring tactile separation (what degraded models typically compute).
    n_blind = max(r1 + c2, r2 + c1, total_a + total_c, total_b + total_c) + 1

    return {
        "n1": n1,
        "n2": n2,
        "n3": n3,
        "n4": n4,
        "n_opt": n_opt,
        "n_adaptive": n_adaptive,
        "n_blind": n_blind,
        "r1": r1,
        "r2": r2,
        "total_a": total_a,
        "total_b": total_b,
        "total_c": total_c,
    }


def _allocation_defeats_adversary(
    x1: int,
    x2: int,
    a1: int,
    b1: int,
    c1: int,
    a2: int,
    b2: int,
    c2: int,
) -> bool:
    """Return True iff pre-allocating (x1, x2) defeats all 4 adversary avoidance states."""
    if x1 <= c1:
        return False
    if x2 <= c2:
        return False
    if x1 <= a1 + c1 and x2 <= a2 + c2:
        return False
    if x1 <= b1 + c1 and x2 <= b2 + c2:
        return False
    return True


def solve_pigeonhole_brute_force(
    a1: int,
    b1: int,
    c1: int,
    a2: int,
    b2: int,
    c2: int,
) -> tuple[int, tuple[int, int]]:
    """Independent exhaustive minimax verifier over all 0 <= x1 <= R1, 0 <= x2 <= R2."""
    r1 = a1 + b1 + c1
    r2 = a2 + b2 + c2
    best_total: Optional[int] = None
    best_pair: tuple[int, int] = (r1, r2)

    for x1 in range(r1 + 1):
        for x2 in range(r2 + 1):
            if _allocation_defeats_adversary(x1, x2, a1, b1, c1, a2, b2, c2):
                total = x1 + x2
                if best_total is None or total < best_total:
                    best_total = total
                    best_pair = (x1, x2)

    if best_total is None:
        raise ValueError(f"No winning allocation found for matrix ({a1},{b1},{c1}; {a2},{b2},{c2})")
    return best_total, best_pair


def get_forbidden_intermediate_numbers(
    a1: int,
    b1: int,
    c1: int,
    a2: int,
    b2: int,
    c2: int,
    *,
    solved: Optional[dict[str, Any]] = None,
) -> set[int]:
    info = solved or solve_pigeonhole_closed_form(a1, b1, c1, a2, b2, c2)
    r1 = info["r1"]
    r2 = info["r2"]
    n_blind = info["n_blind"]
    return {
        a1,
        b1,
        c1,
        a2,
        b2,
        c2,
        r1,
        r2,
        info["total_a"],
        info["total_b"],
        info["total_c"],
        r1 + r2,
        n_blind,
        n_blind - 1,
        # Partial single-shape threshold sums that wrong derivations often stop at
        a1 + c1,
        b1 + c1,
        a2 + c2,
        b2 + c2,
        a1 + c1 + 1,
        b1 + c1 + 1,
        a2 + c2 + 1,
        b2 + c2 + 1,
    }


def is_valid_pigeonhole_matrix(
    a1: int,
    b1: int,
    c1: int,
    a2: int,
    b2: int,
    c2: int,
) -> bool:
    cells = (a1, b1, c1, a2, b2, c2)
    if any(not (CELL_MIN <= v <= CELL_MAX) for v in cells):
        return False

    info = solve_pigeonhole_closed_form(a1, b1, c1, a2, b2, c2)
    n1, n2, n3, n4 = info["n1"], info["n2"], info["n3"], info["n4"]
    n_opt = info["n_opt"]
    n_adaptive = info["n_adaptive"]
    n_blind = info["n_blind"]
    r1, r2 = info["r1"], info["r2"]

    # 1. Strong gap between blind (degraded) and tactile-optimal (smart) answers
    if n_blind - n_opt < MIN_BLIND_GAP:
        return False
    # 2. Natural moderate answer band (same difficulty range as original q_candy=21)
    if not (MIN_OPT_ANSWER <= n_opt <= MAX_OPT_ANSWER):
        return False
    # 3. Clean unique optimal shape choice (identical reasoning structure to original)
    if not (min(n1, n2) < min(n3, n4) and n1 != n2):
        return False
    # 4. Static pre-allocation and adaptive sequential play MUST agree identically
    if n_adaptive != n_opt:
        return False
    # 5. Optimal answer never collides with any cell, row/col sum, partial threshold, or blind answer
    forbidden = get_forbidden_intermediate_numbers(a1, b1, c1, a2, b2, c2, solved=info)
    if n_opt in forbidden:
        return False
    # 6. Avoid overly repetitive cells or symmetric row totals
    if len(set(cells)) < 4:
        return False
    if r1 == r2:
        return False

    return True


# ----------------------------------------------------------------------
# Natural Chinese Table & Prompt Rendering (6 Themes x 3 Templates)
# ----------------------------------------------------------------------
def _display_width(text: str) -> int:
    width = 0
    for ch in text:
        width += 2 if unicodedata.east_asian_width(ch) in ("W", "F") else 1
    return width


def _pad_right(text: str, target_width: int) -> str:
    return text + " " * max(0, target_width - _display_width(text))


def _pad_left(text: str, target_width: int) -> str:
    return " " * max(0, target_width - _display_width(text)) + text


def _render_aligned_text_table(
    s1: str,
    s2: str,
    col_headers: tuple[str, str, str],
    row1_vals: tuple[int, int, int],
    row2_vals: tuple[int, int, int],
) -> str:
    label_w = max(_display_width(s1), _display_width(s2)) + 2
    col_widths = [max(_display_width(h), 4) + 2 for h in col_headers]

    header_line = " " * label_w + "".join(_pad_left(h, w) for h, w in zip(col_headers, col_widths))
    r1_line = _pad_right(s1, label_w) + "".join(_pad_left(str(v), w) for v, w in zip(row1_vals, col_widths))
    r2_line = _pad_right(s2, label_w) + "".join(_pad_left(str(v), w) for v, w in zip(row2_vals, col_widths))
    return "\n".join((header_line.rstrip(), r1_line.rstrip(), r2_line.rstrip()))


def _render_markdown_table(
    tactile_label: str,
    attr_label: str,
    s1: str,
    s2: str,
    col_headers: tuple[str, str, str],
    row1_vals: tuple[int, int, int],
    row2_vals: tuple[int, int, int],
) -> str:
    c0, c1, c2 = col_headers
    v10, v11, v12 = row1_vals
    v20, v21, v22 = row2_vals
    return "\n".join(
        (
            f"| {tactile_label}/{attr_label} | {c0} | {c1} | {c2} |",
            "| :--- | :---: | :---: | :---: |",
            f"| {s1} | {v10} | {v11} | {v12} |",
            f"| {s2} | {v20} | {v21} | {v22} |",
        )
    )


def _render_prompt(
    *,
    template_index: int,
    theme: PigeonholeTheme,
    tactile_label: str,
    s1: str,
    s2: str,
    target_a: str,
    target_b: str,
    col_headers: tuple[str, str, str],
    row1_vals: tuple[int, int, int],
    row2_vals: tuple[int, int, int],
) -> str:
    c = theme.container
    item = theme.item
    unit = theme.unit
    attr = theme.attr_label

    if template_index == 0:
        table = _render_aligned_text_table(s1, s2, col_headers, row1_vals, row2_vals)
        return (
            "不使用任何外部工具回答以下问题：\n"
            f"在一个{c}里放有三种{attr}的{item}，每种{item}都有两种不同的{tactile_label}"
            f"（{s1}和{s2}，不同的{tactile_label}靠手感可以分辨，但{attr}无法通过手感区分）。"
            f"现已知不同{attr}和不同{tactile_label}的{item}数量统计如下表。"
            f"参与者需要在开始前决定总共取出的数量（取出时可凭手感按{tactile_label}分别指定从{s1}和{s2}中各取多少{unit}），那么，最少取出多少{unit}{item}"
            f"才能保证手中同时拥有不同{tactile_label}的{target_a}和{target_b}{item}？"
            f"（同时手中有{s1}的{target_a}{item}匹配{s2}的{target_b}{item}，"
            f"或者有{s1}的{target_b}{item}匹配{s2}的{target_a}{item}都满足要求）\n"
            f"{table}"
        )

    md_table = _render_markdown_table(tactile_label, attr, s1, s2, col_headers, row1_vals, row2_vals)
    if template_index == 1:
        return (
            "请勿调用任何外部工具，直接推理回答：\n"
            f"某{c}中装有三种{attr}的{item}，按{tactile_label}分为{s1}和{s2}两类"
            f"（这两种{tactile_label}摸起来可以区分，而{attr}在取出前无法分辨）。"
            f"各类{item}的数量分布如下表：\n\n"
            f"{md_table}\n\n"
            f"规则要求在动手抽取前提前报出要取出的总数量，请问最少需要取出多少{unit}{item}，"
            f"才能确保手中一定凑出一对不同{tactile_label}的{target_a}与{target_b}{item}？"
            f"（同时拥有{s1}的{target_a}{item}和{s2}的{target_b}{item}，"
            f"或者同时拥有{s1}的{target_b}{item}和{s2}的{target_a}{item}都算满足条件）"
        )

    return (
        "不使用任何外部工具，请直接逻辑推理并作答：\n"
        f"有一个{c}，里面共有三种{attr}、两种{tactile_label}（{s1}与{s2}）的{item}，数量见下表。"
        f"伸手摸取时，{s1}和{s2}靠手感可以分辨，但摸不出{attr}。"
        f"如果必须在开始前决定总共取出的数量，最少要拿出多少{unit}{item}"
        f"才能保证手中同时包含不同{tactile_label}的{target_a}和{target_b}{item}？"
        f"（拿到「{s1}的{target_a}{item}＋{s2}的{target_b}{item}」"
        f"或「{s1}的{target_b}{item}＋{s2}的{target_a}{item}」均满足要求）\n\n"
        f"{md_table}"
    )


def generate_pigeonhole_2x3(rng: Optional[random.Random] = None) -> DynamicPigeonholePuzzle:
    """Generate a mathematically brute-force-verified dynamic 2x3 tactile pigeonhole puzzle."""
    r = rng if rng is not None else random.SystemRandom()

    chosen_matrix: Optional[tuple[int, int, int, int, int, int]] = None
    for _ in range(5000):
        cand = (
            r.randint(CELL_MIN, CELL_MAX),
            r.randint(CELL_MIN, CELL_MAX),
            r.randint(CELL_MIN, CELL_MAX),
            r.randint(CELL_MIN, CELL_MAX),
            r.randint(CELL_MIN, CELL_MAX),
            r.randint(CELL_MIN, CELL_MAX),
        )
        if is_valid_pigeonhole_matrix(*cand):
            chosen_matrix = cand
            break

    if chosen_matrix is None:
        raise RuntimeError("Failed to sample a valid 2x3 pigeonhole matrix within 5000 attempts")

    a1, b1, c1, a2, b2, c2 = chosen_matrix
    solved = solve_pigeonhole_closed_form(a1, b1, c1, a2, b2, c2)
    bf_opt, best_alloc = solve_pigeonhole_brute_force(a1, b1, c1, a2, b2, c2)

    n_opt = solved["n_opt"]
    n_adaptive = solved["n_adaptive"]
    n_blind = solved["n_blind"]

    # Hard runtime invariant check (enforced even under python -O)
    if bf_opt != n_opt or n_adaptive != n_opt:
        raise RuntimeError(
            f"Solver invariant mismatch for {chosen_matrix}: "
            f"closed={n_opt}, brute_force={bf_opt}, adaptive={n_adaptive}"
        )

    theme = r.choice(PIGEONHOLE_THEMES)
    s1, s2, tactile_label = r.choice(theme.tactile_pairs)
    if r.random() < 0.5:
        s1, s2 = s2, s1

    target_a, target_b, decoy_c = r.sample(theme.attr_choices, 3)

    row1_by_key = {"A": a1, "B": b1, "C": c1}
    row2_by_key = {"A": a2, "B": b2, "C": c2}
    name_by_key = {"A": target_a, "B": target_b, "C": decoy_c}

    col_keys = ["A", "B", "C"]
    r.shuffle(col_keys)

    col_headers = (name_by_key[col_keys[0]], name_by_key[col_keys[1]], name_by_key[col_keys[2]])
    row1_vals = (row1_by_key[col_keys[0]], row1_by_key[col_keys[1]], row1_by_key[col_keys[2]])
    row2_vals = (row2_by_key[col_keys[0]], row2_by_key[col_keys[1]], row2_by_key[col_keys[2]])

    template_index = r.randint(0, 2)
    prompt = _render_prompt(
        template_index=template_index,
        theme=theme,
        tactile_label=tactile_label,
        s1=s1,
        s2=s2,
        target_a=target_a,
        target_b=target_b,
        col_headers=col_headers,
        row1_vals=row1_vals,
        row2_vals=row2_vals,
    )

    return DynamicPigeonholePuzzle(
        prompt=prompt,
        expected_answer=n_opt,
        blind_answer=n_blind,
        adaptive_answer=n_adaptive,
        brute_force_answer=bf_opt,
        optimal_allocation=best_alloc,
        matrix=((a1, b1, c1), (a2, b2, c2)),
        column_order=col_headers,
        target_names=(target_a, target_b),
        decoy_name=decoy_c,
        tactile_names=(s1, s2),
        theme_key=theme.key,
        template_index=template_index,
        case_values=(solved["n1"], solved["n2"], solved["n3"], solved["n4"]),
    )


# ----------------------------------------------------------------------
# Accurate Dynamic Answer Judge (Zero False Positives / Zero False Negatives)
# ----------------------------------------------------------------------
_INT_RE = re.compile(r"(?<!\d)(\d+)(?!\d)")
_BOXED_START_RE = re.compile(r"\\+boxed\s*\{", re.IGNORECASE)

_NEGATION_AFTER_RE = re.compile(
    r"(?:也?不能|无法|不够|不足|不行|不保证|做不到|不满足|不能保证|并不能|仍不能|依然不能|"
    r"还是不能|还不能|不对|不正确|错误|不是最终|并非|"
    r"not\s+enough|cannot\s+guarantee|can't\s+guarantee|insufficient|wrong|incorrect)",
    re.IGNORECASE,
)

# Static baseline subcategory tokens (augmented dynamically with each puzzle's tactile/attr names)
_BASE_SUBCATEGORY_TOKENS: tuple[str, ...] = (
    "圆形",
    "五角星形",
    "五角星",
    "星形",
    "方形",
    "三角形",
    "三角",
    "心形",
    "菱形",
    "正方体",
    "圆柱体",
    "长方体",
    "三棱柱",
    "球体",
    "圆锥体",
    "光滑边缘",
    "光滑",
    "锯齿边缘",
    "锯齿",
    "厚款",
    "薄款",
    "大尺寸",
    "小尺寸",
    "球形",
    "立方体形",
    "立方体",
    "水滴形",
    "水滴",
    "扁圆形",
    "扁圆",
    "椭圆球形",
    "椭圆球",
    "椭圆",
    "贝壳形",
    "贝壳",
    "金属磨砂",
    "磨砂",
    "亚克力光滑",
    "亚克力",
    "圆角款",
    "圆角",
    "尖角款",
    "尖角",
    "浮雕立体",
    "浮雕",
    "平面光面",
    "平面",
    "带凹槽",
    "无凹槽",
    "大号",
    "小号",
    "刻花纹",
    "光面",
    "苹果味",
    "桃子味",
    "西瓜味",
)

_UNITS_CLASS = r"(?:个|颗|粒|枚|只|块)"
_EXPR_CAPTURE = (
    r"[\*\$`]{0,3}\d+[\*\$`]{0,3}"
    r"(?:\s*[+\-×x*/]\s*[\*\$`]{0,3}\d+[\*\$`]{0,3})*"
    r"(?:\s*=\s*[\*\$`]{0,3}\d+[\*\$`]{0,3})?"
)

# Counterfactual comparison phrases referring to the blind/no-touch hypothetical
_COUNTERFACTUAL_BLIND_RE = re.compile(
    r"(?:"
    r"(?:如果|若|假如)(?:完全|真的|只是)?(?:不靠手感|不利用手感|不区分(?:表面纹路|边缘类型|边角形状|表面工艺|厚薄规格|尺寸规格|形状|手感|触感|外形|材质|纹路|大小|尺寸|边缘|规格|工艺|厚薄|类别)|不|无法)"
    r"|盲抽|盲取|盲摸|盲目(?:抓取|抽取|摸取|取出|拿取|挑选|选择|抓|抽|摸|拿|取|选)"
    r"|(?:完全|纯|纯粹|只能|仅能|一律){0,2}随机(?:地)?(?:抓取|抽取|摸取|取出|拿取|挑选|选择|抓|抽|摸|拿|取|选)"
    r"|(?:不|无法|不能|不允许|不可|禁止|不让)(?:按|凭|靠|依|依据|根据|通过|利用)?(?:表面纹路|边缘类型|边角形状|表面工艺|厚薄规格|尺寸规格|手感|触感|形状|外形|材质|纹路|大小|尺寸|边缘|规格|工艺|厚薄|类别)(?:来)?(?:区分|分辨|辨别|选择|挑选|筛选|决定|分配|取|拿|抽|摸)?"
    r"|(?:不|无法|不能|不允许|不可|禁止|不让)(?:区分|分辨|辨别|选择|挑选|筛选)(?:表面纹路|边缘类型|边角形状|表面工艺|厚薄规格|尺寸规格|手感|触感|形状|外形|材质|纹路|大小|尺寸|边缘|规格|工艺|厚薄|类别)"
    r"|不靠手感|不利用手感"
    r"|(?:if|when)\s+(?:(?:you\s+)?(?:draw|drawing|drawn|pick|picking|picked|select|selecting|selected)\s+)?(?:completely\s+)?(?:blindly|at\s+random|without\s+(?:using\s+)?(?:feeling|touch|tactile|distinguishing))"
    r")",
    re.IGNORECASE,
)
_NO_NEG_PREFIX = r"(?<!不)(?<!无法)(?<!不能)(?<!不可)(?<!禁止)(?<!不让)(?<!没法)(?<!并非)(?<!绝非)(?<!而非)(?<!不是)(?<!不允许)"
_CONTRAST_RE = re.compile(
    r"(?:但是|但|然而|不过|实际|真正|本题|"
    + _NO_NEG_PREFIX
    + r"(?:利用|靠|凭|按|通过)(?:手感|触感))"
)
# Guard against false positives when the model merely restates the problem fact
# that flavor/color/pattern cannot be felt by touch (e.g. "口味无法通过手感区分").
_TACTILE_OR_BLIND_TOKEN_RE = re.compile(
    r"(?:盲|随机|形状|外形|材质|纹路|大小|尺寸|边缘|规格|工艺|厚薄|类别|blind|random)",
    re.IGNORECASE,
)
_NON_TACTILE_ATTR_BEFORE_RE = re.compile(
    r"(?:口味|味道|夹心|颜色|图案|(?<![意气品风趣兴])味|(?<![角特出本成神脸眼])色)"
    r"(?:(?:等|并|也|都|均|则|却|是|在取出前|在摸取前|在摸取时|本身|仍然|依然|仍)?\s*)$"
)
_NON_TACTILE_ATTR_AFTER_RE = re.compile(
    r"^(?:出|到|其|它的|它们的|不同|各种|具体|各|的|\s){0,3}(?:夹心|主题)?"
    r"(?:口味|味道|颜色|图案|[\u4e00-\u9fff]{1,4}(?:(?<![意气品风趣兴])味|(?<![角特出本成神脸眼])色))"
)

# Negation immediately preceding a candidate number (e.g. "答案不是 29，而是 21")
_NEGATION_BEFORE_RE = re.compile(
    r"(?:而不是|不是|并非|绝非|而非|不为|not\s+(?:be\s+)?)"
    r"(?:需要|要|取出|拿出|摸出|最少|至少|共|一共|总共)?[\s\*\$`]*(?:\\+boxed\s*\{)?[\s\*\$`]*$",
    re.IGNORECASE,
)

# Priority 2a: Explicit answer labels
_EXPLICIT_ANSWER_RES = (
    re.compile(
        r"(?:最终答案|正确答案|标准答案|最终结论|最终结果|答案|结论|(?<![回解作问])答)"
        r"(?:应当是|应该是|是|为|：|:|=|≈| |\t|\*){0,10}(?:\r?\n){0,2}([^\n。；！？（(\[\(]{1,96})",
        re.IGNORECASE,
    ),
    re.compile(
        r"(?:final\s+answer|the\s+answer)(?:is|:|=| |\t|\*){0,10}(?:\r?\n){0,2}([^\n.!?;(\[]{1,96})",
        re.IGNORECASE,
    ),
    re.compile(
        r"(?<![a-zA-Z])answer(?:\s*(?:is|:|=))(?:\s*\r?\n){0,2}([^\n.!?;(\[]{1,96})",
        re.IGNORECASE,
    ),
)

# Priority 2b: Explicit minimum-draw and conclusion-clause phrases
_MIN_DRAW_RE = re.compile(
    r"(?:最少|至少)(?:需要|只需|仅需|要|应|得)?(?:取出|拿出|摸出|抽取|拿|取|选|摸)"
    r"([^\d\n。；！？]{0,12})(" + _EXPR_CAPTURE + r")",
    re.IGNORECASE,
)
_STANDALONE_MIN_RE = re.compile(
    r"最少(?:需要|只需|仅需|要|应|得|为|是)?\s*([^\d\n。；！？]{0,12})(" + _EXPR_CAPTURE + r")",
    re.IGNORECASE,
)
_CONCLUSION_SENTENCE_RE = re.compile(
    r"(?:^|[，,：:；;\s])(?:"
    r"(?:因此|所以|综上(?:所述)?|总之)[，,：:\s]?"
    r"|故(?:[，,：:\s]|(?=最少|至少|只需|仅需|共|总共|一共|需要|要|答案))"
    r"|(?:therefore|thus|hence)(?![a-zA-Z])[，,:\s]?"
    r")",
    re.IGNORECASE,
)
_CONCLUSION_BARE_MIN_RE = re.compile(
    r"(?:最少|至少|只需|仅需)(?:需要|要|应|得|为|是)?\s*([^\d\n。；！？]{0,12})(" + _EXPR_CAPTURE + r")",
    re.IGNORECASE,
)
_TOTAL_COUNT_RE = re.compile(
    r"(?:总共|一共|合计|也共|总计|共)(?:需要|要|取出|拿出|摸出|取|拿|摸)?\s*(" + _EXPR_CAPTURE + r")\s*" + _UNITS_CLASS,
    re.IGNORECASE,
)
_EN_MIN_RE = re.compile(
    r"(?:minimum(?:\s+number(?:\s+of\s+\w+)?)?|at\s+least)\s*(?:is|needs?|requires?|=|:)?\s*(" + _EXPR_CAPTURE + r")",
    re.IGNORECASE,
)


def _find_all_boxed(text: str) -> list[tuple[int, int, str]]:
    """Extract all brace-balanced \\boxed{...} spans as (start, end, inner_content)."""
    matches: list[tuple[int, int, str]] = []
    pos = 0
    length = len(text)
    while pos < length:
        m = _BOXED_START_RE.search(text, pos)
        if m is None:
            break
        inner_start = m.end()
        depth = 1
        idx = inner_start
        while idx < length and depth > 0:
            ch = text[idx]
            if ch == "{":
                depth += 1
            elif ch == "}":
                depth -= 1
            idx += 1
        if depth == 0:
            matches.append((m.start(), idx, text[inner_start : idx - 1]))
            pos = idx
        else:
            pos = inner_start
    return matches


def _is_negated_after(text: str, num_end: int) -> bool:
    tail = text[num_end : num_end + 20]
    # Rhetorical question immediately after a candidate number (e.g. "答案是 21？不对")
    stripped_tail = re.sub(r"^[\s\*\$`" + r"个颗粒枚只块" + r"]*", "", tail)
    if stripped_tail.startswith(("？", "?")):
        return True
    clause_tail = re.split(r"[\n。；！？?!，,（(\[\(]", tail, maxsplit=1)[0]
    cleaned = clause_tail.replace("*", "").replace("$", "").strip()
    return _NEGATION_AFTER_RE.search(cleaned[:16]) is not None


def _build_subcategory_tokens(
    tactile_names: Sequence[str],
    attr_names: Sequence[str],
) -> tuple[str, ...]:
    seen: list[str] = []

    def _add(tok: str) -> None:
        if tok and tok not in seen:
            seen.append(tok)

    for raw in (*tactile_names, *attr_names):
        s = str(raw or "").strip()
        if not s:
            continue
        _add(s)
        if len(s) >= 3 and s.endswith(("形", "款")):
            _add(s[:-1])
        if len(s) >= 4 and s.endswith(("图案", "边缘", "尺寸")):
            _add(s[:-2])

    for tok in _BASE_SUBCATEGORY_TOKENS:
        _add(tok)
    return tuple(seen)


def _is_subcategory_after(text: str, num_end: int, subcat_tokens: tuple[str, ...]) -> bool:
    tail = text[num_end : num_end + 24]
    cleaned = re.sub(r"^[\s\*\$`]*", "", tail)
    cleaned = re.sub(r"^" + _UNITS_CLASS + r"[\s\*\$`]*", "", cleaned)
    cleaned = re.sub(r"^的?[\s\*\$`]*", "", cleaned)
    return any(cleaned.startswith(tok) for tok in subcat_tokens)


def _is_subcategory_before(text: str, kw_start: int, subcat_tokens: tuple[str, ...]) -> bool:
    prefix = text[max(0, kw_start - 14) : kw_start]
    cleaned = re.sub(r"[\s\*\$`的]+$", "", prefix)
    return any(cleaned.endswith(tok) for tok in subcat_tokens)


def _is_negated_before(text: str, num_start: int) -> bool:
    window = text[max(0, num_start - 18) : num_start]
    clause = re.split(r"[\n。；！？，,：:；]", window)[-1]
    return _NEGATION_BEFORE_RE.search(clause) is not None


def _is_subcategory_clause_before_number(
    text: str,
    num_start: int,
    subcat_tokens: tuple[str, ...],
) -> bool:
    """Return True if the sub-clause immediately preceding a number names a single subcategory (e.g. '圆形至少 9 颗')."""
    window = text[max(0, num_start - 20) : num_start]
    subclause = re.split(r"[\n。；！？，,、：:（(\[\(]", window)[-1]
    cleaned = re.sub(r"^(?:其中|分别|以及|和|与|另|再|先|需|需要|要|取|拿|摸|取出|拿出|摸出|的|\s|\*|\$|`)+", "", subclause)
    return any(cleaned.startswith(tok) for tok in subcat_tokens)


def _find_last_counterfactual_match(clause: str) -> Optional[re.Match[str]]:
    """Find the last counterfactual blind-draw match in `clause`, ignoring restatements
    of the problem's non-tactile attribute rule (e.g. '口味无法通过手感区分')."""
    cf: Optional[re.Match[str]] = None
    for m in _COUNTERFACTUAL_BLIND_RE.finditer(clause):
        matched = m.group(0)
        if not _TACTILE_OR_BLIND_TOKEN_RE.search(matched):
            before_sub = re.split(r"[\n。；！？，,：:；]", clause[: m.start()])[-1]
            after_sub = clause[m.end() :]
            if _NON_TACTILE_ATTR_BEFORE_RE.search(before_sub) or _NON_TACTILE_ATTR_AFTER_RE.match(after_sub):
                continue
        cf = m
    return cf


def _is_counterfactual_before(text: str, kw_start: int) -> bool:
    """Return True if the phrase is inside a hypothetical 'if blind/no-touch...' clause."""
    window = text[max(0, kw_start - 96) : kw_start]
    # Only look within the current sentence/clause (capped cleanly at previous sentence boundary)
    clause = re.split(r"[\n。；！？]|[.!?](?=\s|$)", window)[-1]
    cf = _find_last_counterfactual_match(clause)
    if cf is None:
        return False
    if _CONTRAST_RE.search(clause, cf.end()):
        return False
    return True


def _is_boxed_inner_counterfactual(inner: str) -> bool:
    """Return True if the \\boxed{...} inner text itself prefixes the boxed value as a blind/counterfactual
    note (e.g. '\\boxed{\\text{盲取：}35}'), without skipping a valid leading total with a trailing
    parenthetical blind note (e.g. '\\boxed{23\\text{ 颗（盲抽最少 }34\\text{ 颗）}}')."""
    cleaned = _strip_boxed_latex(inner)
    if not cleaned:
        return False
    first_num = _INT_RE.search(cleaned)
    prefix = cleaned[: first_num.start()] if first_num is not None else cleaned
    cf = _find_last_counterfactual_match(prefix)
    if cf is None:
        return False
    if _CONTRAST_RE.search(prefix, cf.end()):
        return False
    return True


def _extract_expr_int_from_span(
    full_text: str,
    span_start: int,
    span_end: int,
    *,
    subcat_tokens: tuple[str, ...],
    reject_subcategory: bool = False,
    reject_counterfactual: bool = False,
) -> Optional[int]:
    segment = full_text[span_start:span_end]
    if "=" in segment:
        eq_idx = segment.rfind("=")
        after_eq = segment[eq_idx + 1 :]
        for m in _INT_RE.finditer(after_eq):
            abs_start = span_start + eq_idx + 1 + m.start()
            abs_end = span_start + eq_idx + 1 + m.end()
            if _is_negated_before(full_text, abs_start) or _is_negated_after(full_text, abs_end):
                continue
            if reject_counterfactual and _is_counterfactual_before(full_text, abs_start):
                continue
            if reject_subcategory and (
                _is_subcategory_after(full_text, abs_end, subcat_tokens)
                or _is_subcategory_clause_before_number(full_text, abs_start, subcat_tokens)
            ):
                continue
            return int(m.group(1))
        return None

    for m in _INT_RE.finditer(segment):
        abs_start = span_start + m.start()
        abs_end = span_start + m.end()
        if _is_negated_before(full_text, abs_start) or _is_negated_after(full_text, abs_end):
            continue
        if reject_counterfactual and _is_counterfactual_before(full_text, abs_start):
            continue
        if reject_subcategory and (
            _is_subcategory_after(full_text, abs_end, subcat_tokens)
            or _is_subcategory_clause_before_number(full_text, abs_start, subcat_tokens)
        ):
            continue
        return int(m.group(1))
    return None


_LATEX_TEXTCOLOR_RE = re.compile(r"\\+textcolor\s*\{[^{}]*\}\s*\{([^{}]*)\}", re.IGNORECASE)
_LATEX_TEXT_CMD_RE = re.compile(
    r"\\+(?:text|textrm|textbf|textit|textsf|texttt|mathrm|mathbf|mathit|mathsf|mathtt|"
    r"mathcal|mathbb|boldsymbol|bm|operatorname|mbox|hbox)\s*\{([^{}]*)\}",
    re.IGNORECASE,
)
_LATEX_HSPACE_RE = re.compile(r"\\+hspace\*?\s*\{[^{}]*\}", re.IGNORECASE)
_LATEX_SPACE_CMD_RE = re.compile(
    r"\\+(?:qquad|quad|thinspace|enspace|medspace|thickspace)(?![a-zA-Z])",
    re.IGNORECASE,
)
_LATEX_SHORT_SPACE_RE = re.compile(r"(?:\\[,;:! ]|\\\\[,;:!])")
_LATEX_NEWLINE_RE = re.compile(r"\\\\(?![a-zA-Z])")
_LATEX_STYLE_CMD_RE = re.compile(
    r"\\+(?:displaystyle|textstyle|scriptstyle|scriptscriptstyle|"
    r"left|right|bigl|bigr|Bigl|Bigr|biggl|biggr|Biggl|Biggr|big|Big|bigg|Bigg|"
    r"rm|bf|it|sf|tt)(?![a-zA-Z])",
    re.IGNORECASE,
)

_BOXED_LEADING_LABEL_RE = re.compile(
    r"^(?:"
    r"(?:最终|正确|标准)?(?:答案|结论|结果)"
    r"|(?:最少|至少|总共|一共|合计共|合计|总计|共)(?:需要|只需|仅需|需|要|应|得)?(?:取出|拿出|摸出|抽取|取|拿|摸|为|是)?"
    r"|(?:需要|只需|仅需)(?:取出|拿出|摸出|抽取|取|拿|摸)?"
    r"|总数为|总数"
    r"|(?:final\s+|the\s+)?answer(?:\s+is)?|minimum(?:\s+is)?|total(?:\s+is)?"
    r")(?:\s*(?:为|是))?\s*[：:=]?\s*",
    re.IGNORECASE,
)
_BOXED_GENERIC_COLON_LABEL_RE = re.compile(r"^([^：:\d（(，,；;=+\n]{1,16})[：:]\s*(.+)$", re.DOTALL)
_BOXED_BREAKDOWN_SPLIT_RE = re.compile(r"(?:[：:（(，,；;\n]|—+|--|其中)")
_BOXED_CLEAN_LEADING_INT_RE = re.compile(
    r"^\s*\d+(?:\s*" + _UNITS_CLASS + r"(?:[\u4e00-\u9fff]{0,6})?|\s+[a-zA-Z]{1,16})?\s*$"
)
_BOXED_PURE_ADDITION_RE = re.compile(
    r"^\s*\d+(?:\s*" + _UNITS_CLASS + r")?"
    r"(?:\s*[+＋]\s*\d+(?:\s*" + _UNITS_CLASS + r")?)+"
    r"(?:\s*" + _UNITS_CLASS + r"(?:[\u4e00-\u9fff]{0,6})?)?\s*$"
)
_BOXED_EXPLICIT_TOTAL_STRICT_RE = re.compile(
    r"(?:合计共|总数为|总共|总计|合计|总数|一共|共|(?<![a-zA-Z])total(?![a-zA-Z]))"
    r"[^\d\n。；！？，,：:；（）()=]{0,6}?(?:[：:=]\s*)?"
    r"(\d+(?:\s*[+＋]\s*\d+)*(?:\s*=\s*\d+)?)",
    re.IGNORECASE,
)
_BOXED_EXPLICIT_TOTAL_ALL_RE = re.compile(
    r"(?:合计共|总数为|总共|总计|合计|总数|一共|共|最少|至少|(?<![a-zA-Z])(?:total|minimum)(?![a-zA-Z]))"
    r"[^\d\n。；！？，,：:；（）()=]{0,6}?(?:[：:=]\s*)?"
    r"(\d+(?:\s*[+＋]\s*\d+)*(?:\s*=\s*\d+)?)",
    re.IGNORECASE,
)


def _strip_boxed_latex(inner: str) -> str:
    """Strip common LaTeX text/font/spacing wrappers inside \\boxed{...}."""
    s = (inner or "").strip()
    if not s:
        return ""
    for _ in range(6):
        s2 = _LATEX_TEXTCOLOR_RE.sub(r"\1", s)
        s2 = _LATEX_TEXT_CMD_RE.sub(r"\1", s2)
        if s2 == s:
            break
        s = s2
    s = _LATEX_HSPACE_RE.sub(" ", s)
    s = _LATEX_SPACE_CMD_RE.sub(" ", s)
    s = _LATEX_SHORT_SPACE_RE.sub(" ", s)
    s = _LATEX_NEWLINE_RE.sub("\n", s)
    s = _LATEX_STYLE_CMD_RE.sub("", s)
    s = re.sub(r"\\+times(?![a-zA-Z])", "×", s)
    s = re.sub(r"\\+cdot(?![a-zA-Z])", "·", s)
    s = s.replace("**", "").replace("$", "").replace("`", "")
    s = s.replace("{", " ").replace("}", " ")
    s = re.sub(r"[ \t\r]+", " ", s)
    s = re.sub(r" *\n *", "\n", s)
    return s.strip()


def _unwrap_outer_parens(text: str) -> str:
    s = text.strip()
    while len(s) >= 2 and ((s[0] == "(" and s[-1] == ")") or (s[0] == "（" and s[-1] == "）")):
        open_ch, close_ch = s[0], s[-1]
        depth = 0
        wraps_all = True
        for i, ch in enumerate(s):
            if ch == open_ch:
                depth += 1
            elif ch == close_ch:
                depth -= 1
                if depth == 0 and i < len(s) - 1:
                    wraps_all = False
                    break
        if wraps_all and depth == 0:
            s = s[1:-1].strip()
        else:
            break
    return s


def _segment_is_subcategory(segment: str, subcat_tokens: tuple[str, ...]) -> bool:
    s = segment.strip()
    if not s:
        return False
    lead = re.sub(
        r"^(?:其中|分别|全部|所有|先|需|需要|要|取|拿|摸|取出|拿出|摸出|的|\s)+",
        "",
        s,
    )
    if any(lead.startswith(tok) for tok in subcat_tokens):
        return True
    first_num = _INT_RE.search(s)
    if first_num is not None and _is_subcategory_after(s, first_num.end(), subcat_tokens):
        return True
    return False


def _strip_boxed_leading_labels(text: str, subcat_tokens: tuple[str, ...]) -> str:
    s = _unwrap_outer_parens(text)
    for _ in range(3):
        changed = False
        m = _BOXED_LEADING_LABEL_RE.match(s)
        if m is not None and not _INT_RE.search(m.group(0)):
            rem = s[m.end() :].strip()
            if rem and rem != s:
                s = _unwrap_outer_parens(rem)
                changed = True
                continue
        mc = _BOXED_GENERIC_COLON_LABEL_RE.match(s)
        if mc is not None:
            prefix = mc.group(1).strip()
            rem = mc.group(2).strip()
            if prefix and rem and not _INT_RE.search(prefix) and not _segment_is_subcategory(prefix, subcat_tokens):
                s = _unwrap_outer_parens(rem)
                changed = True
        if not changed:
            break
    return s


def _eval_pure_addition(segment: str) -> Optional[int]:
    if not _BOXED_PURE_ADDITION_RE.match(segment):
        return None
    nums = _INT_RE.findall(segment)
    return sum(int(n) for n in nums) if len(nums) >= 2 else None


def _is_clean_leading_total(segment: str, subcat_tokens: tuple[str, ...]) -> bool:
    s = segment.strip()
    if not s or _segment_is_subcategory(s, subcat_tokens):
        return False
    if _eval_pure_addition(s) is not None:
        return True
    return _BOXED_CLEAN_LEADING_INT_RE.match(s) is not None


def _resolve_boxed_expr_value(expr: str) -> Optional[int]:
    if "=" in expr:
        after_eq = expr[expr.rfind("=") + 1 :]
        nums = _INT_RE.findall(after_eq)
        return int(nums[0]) if nums else None
    if "+" in expr or "＋" in expr:
        nums = _INT_RE.findall(expr)
        return sum(int(n) for n in nums) if nums else None
    nums = _INT_RE.findall(expr)
    return int(nums[0]) if nums else None


def _extract_explicit_total_marker(
    text: str,
    *,
    subcat_tokens: tuple[str, ...],
    allow_min_keywords: bool = True,
) -> Optional[int]:
    pat = _BOXED_EXPLICIT_TOTAL_ALL_RE if allow_min_keywords else _BOXED_EXPLICIT_TOTAL_STRICT_RE
    best_val: Optional[int] = None
    for m in pat.finditer(text):
        if _is_subcategory_before(text, m.start(), subcat_tokens):
            continue
        if _is_counterfactual_before(text, m.start()):
            continue
        gap = text[m.start() : m.start(1)]
        if any(tok in gap for tok in subcat_tokens):
            continue
        if _is_subcategory_after(text, m.end(1), subcat_tokens):
            continue
        val = _resolve_boxed_expr_value(m.group(1))
        if val is not None:
            best_val = val
    return best_val


def _parse_boxed_segment(segment: str, *, subcat_tokens: tuple[str, ...]) -> Optional[int]:
    s = _unwrap_outer_parens(segment)
    if not s:
        return None
    if "=" in s:
        rhs = s[s.rfind("=") + 1 :].strip()
        add_val = _eval_pure_addition(rhs)
        if add_val is not None:
            return add_val
        nums = _INT_RE.findall(rhs)
        if nums:
            return int(nums[0])
    add_val = _eval_pure_addition(s)
    if add_val is not None:
        return add_val
    int_matches = list(_INT_RE.finditer(s))
    if not int_matches:
        return None
    if len(int_matches) == 1:
        return int(int_matches[0].group(1))
    explicit_val = _extract_explicit_total_marker(s, subcat_tokens=subcat_tokens, allow_min_keywords=True)
    if explicit_val is not None:
        return explicit_val
    non_subcat = [
        m
        for m in int_matches
        if not _is_subcategory_clause_before_number(s, m.start(), subcat_tokens)
        and not _is_subcategory_after(s, m.end(), subcat_tokens)
    ]
    if non_subcat:
        if non_subcat[0].start() == 0:
            return int(non_subcat[0].group(1))
        return int(non_subcat[-1].group(1))
    return int(int_matches[-1].group(1))


def _extract_boxed_int(
    inner: str,
    *,
    subcat_tokens: tuple[str, ...] = _BASE_SUBCATEGORY_TOKENS,
) -> Optional[int]:
    """
    Extract the final total integer from the inner content of a LaTeX \\boxed{...}.

    Handles:
      - LaTeX wrappers (\\text, \\mathrm, \\mathbf, \\textbf, \\quad, \\,, etc.)
      - Leading non-digit labels (答案:, 最少:, 最少需要:, Answer:, etc.)
      - Equations with '=' (e.g. '6 + 17 = 23', '最少 = 23 颗（球形 6，立方体 17）')
      - Leading total followed by breakdown delimiters (： : （ ( ， , ； ; — -- 其中)
        such as '23 颗：球形 6 颗，立方体形 17 颗' -> 23 (NOT trailing sub-count 17)
      - Leading subcategory breakdown with trailing explicit total marker
        such as '球形 6 颗，立方体形 17 颗，共 23 颗' -> 23
      - Pure addition expressions without '=' such as '6 + 17' -> 23
      - Plain integers with optional units such as '23', '41 枚', '34枚'
    """
    cleaned = _strip_boxed_latex(inner)
    if not cleaned:
        return None

    # 1. Strip optional leading non-digit label prefixes
    cleaned = _strip_boxed_leading_labels(cleaned, subcat_tokens)
    if not cleaned:
        return None

    # 2. If '=' is present, isolate the RHS unless '=' only appears inside a trailing breakdown
    if "=" in cleaned:
        m_delim = _BOXED_BREAKDOWN_SPLIT_RE.search(cleaned)
        if m_delim is None:
            lhs, rhs = cleaned.rsplit("=", 1)
            lhs_s, rhs_s = lhs.strip(), rhs.strip()
            if (
                _BOXED_CLEAN_LEADING_INT_RE.match(lhs_s)
                and not _segment_is_subcategory(lhs_s, subcat_tokens)
                and (
                    _segment_is_subcategory(rhs_s, subcat_tokens)
                    or (not _is_clean_leading_total(rhs_s, subcat_tokens) and len(_INT_RE.findall(rhs_s)) >= 2)
                )
            ):
                cleaned = lhs_s
            else:
                cleaned = _strip_boxed_leading_labels(rhs_s, subcat_tokens)
        else:
            lead = cleaned[: m_delim.start()].strip()
            delim = m_delim.group(0)
            rest = cleaned[m_delim.end() :].strip()
            is_seq_delim = delim in (",", "，", ";", "；")
            has_strict_total_in_rest = (
                is_seq_delim
                and _extract_explicit_total_marker(rest, subcat_tokens=subcat_tokens, allow_min_keywords=False)
                is not None
            )
            if "=" not in lead and _is_clean_leading_total(lead, subcat_tokens) and not has_strict_total_in_rest:
                # '=' is inside the breakdown (e.g. '23 颗（x_1 = 6, x_2 = 17）'): keep leading total intact
                pass
            elif (
                "=" in lead
                and "=" in rest
                and not is_seq_delim
                and not _segment_is_subcategory(lead, subcat_tokens)
            ):
                # Equation before explanation delimiter (e.g. '6 + 17 = 23 颗（x_1 = 6, x_2 = 17）')
                cleaned = _strip_boxed_leading_labels(lead[lead.rfind("=") + 1 :].strip(), subcat_tokens)
            else:
                cleaned = _strip_boxed_leading_labels(cleaned[cleaned.rfind("=") + 1 :].strip(), subcat_tokens)

    # 3. Breakdown splitting & explicit total marker handling
    m_delim = _BOXED_BREAKDOWN_SPLIT_RE.search(cleaned)
    if m_delim is not None:
        lead = cleaned[: m_delim.start()].strip()
        delim = m_delim.group(0)
        rest = cleaned[m_delim.end() :].strip()

        if _is_clean_leading_total(lead, subcat_tokens):
            if delim in (",", "，", ";", "；"):
                strict_total = _extract_explicit_total_marker(
                    rest, subcat_tokens=subcat_tokens, allow_min_keywords=False
                )
                if strict_total is not None:
                    return strict_total
            val = _parse_boxed_segment(lead, subcat_tokens=subcat_tokens)
            if val is not None:
                return val
        else:
            # First segment starts with subcategory/non-total text or has no digits:
            # prefer an explicit total marker (e.g. '球形 6 颗，立方体形 17 颗，共 23 颗')
            explicit_val = _extract_explicit_total_marker(
                rest, subcat_tokens=subcat_tokens, allow_min_keywords=True
            )
            if explicit_val is not None:
                return explicit_val
            explicit_all = _extract_explicit_total_marker(
                cleaned, subcat_tokens=subcat_tokens, allow_min_keywords=True
            )
            if explicit_all is not None:
                return explicit_all
            if lead and not _segment_is_subcategory(lead, subcat_tokens):
                val = _parse_boxed_segment(lead, subcat_tokens=subcat_tokens)
                if val is not None:
                    return val

    # 4 & 5. Pure addition expression, single integer, or multi-token segment without breakdown delimiter
    val = _parse_boxed_segment(cleaned, subcat_tokens=subcat_tokens)
    if val is not None:
        return val

    # 6. Ultimate fallback
    fallback_nums = _INT_RE.findall(cleaned) or _INT_RE.findall(inner)
    if fallback_nums:
        return int(fallback_nums[0])
    return None


def judge_dynamic_pigeonhole(
    raw_answer: str,
    expected_answer: int,
    blind_answer: int,
    *,
    role: str = "judge",
    tactile_names: Sequence[str] = (),
    attr_names: Sequence[str] = (),
) -> JudgeOutcome:
    """
    Judge a model response against a dynamically generated 2x3 tactile pigeonhole puzzle.

    Priority order:
      1. LAST explicit LaTeX \\boxed{...} integer (strict: PASS iff == expected_answer).
      2. Explicit final-conclusion phrases (a: explicit answer labels; b: minimum-draw /
         conclusion-clause totals), taking the LAST non-negated, non-subcategory match.
      3. Terse/fallback check: non-negated (?<!\\d){expected}(?!\\d) AND last standalone
         integer in the response is NOT blind_answer.
    """
    fail_status = "observe_degraded" if str(role or "judge").strip().lower() == "observe" else "degraded"
    text = (raw_answer or "").strip()

    if not text:
        return JudgeOutcome(
            status=fail_status,
            extracted_answer="",
            reason=f"回复为空 (expected={expected_answer}, blind={blind_answer}, matched=none)",
        )

    subcat_tokens = _build_subcategory_tokens(tactile_names, attr_names)

    # Priority 1: LAST explicit LaTeX \boxed{...} (skipping negated / counterfactual blind boxes)
    boxed_spans = _find_all_boxed(text)
    skipped_cf_boxed_val: Optional[int] = None
    for b_start, b_end, inner in reversed(boxed_spans):
        if _is_negated_after(text, b_end) or _is_negated_before(text, b_start):
            continue
        boxed_val = _extract_boxed_int(inner, subcat_tokens=subcat_tokens)
        if boxed_val is None:
            continue
        if _is_counterfactual_before(text, b_start) or _is_boxed_inner_counterfactual(inner):
            if skipped_cf_boxed_val is None:
                skipped_cf_boxed_val = boxed_val
            continue
        if boxed_val == expected_answer:
            return JudgeOutcome(
                status="normal",
                extracted_answer=str(boxed_val),
                reason=f"动态推理答案正确 [boxed] (expected={expected_answer}, blind={blind_answer}, matched={boxed_val})",
            )
        return JudgeOutcome(
            status=fail_status,
            extracted_answer=str(boxed_val),
            reason=f"动态推理答案错误 [boxed] (expected={expected_answer}, blind={blind_answer}, matched={boxed_val})",
        )

    # Priority 2a: Explicit answer labels (take LAST valid match)
    best_label_pos = -1
    best_label_val: Optional[int] = None
    for pat in _EXPLICIT_ANSWER_RES:
        for m in pat.finditer(text):
            if _is_counterfactual_before(text, m.start()):
                continue
            val = _extract_expr_int_from_span(
                text,
                m.start(1),
                m.end(1),
                subcat_tokens=subcat_tokens,
                reject_subcategory=True,
                reject_counterfactual=True,
            )
            if val is not None and m.start() >= best_label_pos:
                best_label_pos = m.start()
                best_label_val = val

    if best_label_val is not None:
        if best_label_val == expected_answer:
            return JudgeOutcome(
                status="normal",
                extracted_answer=str(best_label_val),
                reason=(
                    f"动态推理答案正确 [conclusion_label] "
                    f"(expected={expected_answer}, blind={blind_answer}, matched={best_label_val})"
                ),
            )
        return JudgeOutcome(
            status=fail_status,
            extracted_answer=str(best_label_val),
            reason=(
                f"动态推理答案错误 [conclusion_label] "
                f"(expected={expected_answer}, blind={blind_answer}, matched={best_label_val})"
            ),
        )

    # Priority 2b: Explicit minimum-draw & conclusion-clause matches (take LAST valid match)
    best_conc_pos = -1
    best_conc_val: Optional[int] = None

    def _consider(pos: int, val: Optional[int]) -> None:
        nonlocal best_conc_pos, best_conc_val
        if val is not None and pos >= best_conc_pos:
            best_conc_pos = pos
            best_conc_val = val

    for m in _MIN_DRAW_RE.finditer(text):
        if _is_subcategory_before(text, m.start(), subcat_tokens) or _is_counterfactual_before(text, m.start()):
            continue
        val = _extract_expr_int_from_span(
            text, m.start(2), m.end(2), subcat_tokens=subcat_tokens, reject_subcategory=True
        )
        _consider(m.start(), val)

    for m in _STANDALONE_MIN_RE.finditer(text):
        if _is_subcategory_before(text, m.start(), subcat_tokens) or _is_counterfactual_before(text, m.start()):
            continue
        val = _extract_expr_int_from_span(
            text, m.start(2), m.end(2), subcat_tokens=subcat_tokens, reject_subcategory=True
        )
        _consider(m.start(), val)

    for sm in re.finditer(r"[^。！？\n]+", text):
        sent = sm.group(0)
        cm = _CONCLUSION_SENTENCE_RE.search(sent)
        if cm is None:
            continue
        tail_start = sm.start() + cm.end()
        tail_end = sm.end()
        tail_seg = text[tail_start:tail_end]

        for bm in _CONCLUSION_BARE_MIN_RE.finditer(tail_seg):
            abs_kw = tail_start + bm.start()
            if _is_subcategory_before(text, abs_kw, subcat_tokens) or _is_counterfactual_before(text, abs_kw):
                continue
            val = _extract_expr_int_from_span(
                text,
                tail_start + bm.start(2),
                tail_start + bm.end(2),
                subcat_tokens=subcat_tokens,
                reject_subcategory=True,
            )
            _consider(abs_kw, val)

        for tm in _TOTAL_COUNT_RE.finditer(tail_seg):
            abs_kw = tail_start + tm.start()
            if _is_subcategory_before(text, abs_kw, subcat_tokens) or _is_counterfactual_before(text, abs_kw):
                continue
            val = _extract_expr_int_from_span(
                text,
                tail_start + tm.start(1),
                tail_start + tm.end(1),
                subcat_tokens=subcat_tokens,
                reject_subcategory=True,
            )
            _consider(abs_kw, val)

        for em in _EN_MIN_RE.finditer(tail_seg):
            abs_kw = tail_start + em.start()
            if _is_counterfactual_before(text, abs_kw):
                continue
            val = _extract_expr_int_from_span(
                text,
                tail_start + em.start(1),
                tail_start + em.end(1),
                subcat_tokens=subcat_tokens,
                reject_subcategory=False,
            )
            _consider(abs_kw, val)

    if best_conc_val is not None:
        if best_conc_val == expected_answer:
            return JudgeOutcome(
                status="normal",
                extracted_answer=str(best_conc_val),
                reason=(
                    f"动态推理答案正确 [conclusion] "
                    f"(expected={expected_answer}, blind={blind_answer}, matched={best_conc_val})"
                ),
            )
        return JudgeOutcome(
            status=fail_status,
            extracted_answer=str(best_conc_val),
            reason=(
                f"动态推理答案错误 [conclusion] "
                f"(expected={expected_answer}, blind={blind_answer}, matched={best_conc_val})"
            ),
        )

    # If all \boxed{...} spans were skipped as counterfactual AND no explicit P2a/P2b conclusion
    # was found anywhere in the reply, treat the lone counterfactual wrong boxed value as the answer
    # (zero false negatives: e.g. "只能盲取，需要 \boxed{35}" or "保险起见取最坏盲抽总数：\boxed{34...}").
    if skipped_cf_boxed_val is not None and skipped_cf_boxed_val != expected_answer:
        return JudgeOutcome(
            status=fail_status,
            extracted_answer=str(skipped_cf_boxed_val),
            reason=(
                f"动态推理答案错误 [boxed] "
                f"(expected={expected_answer}, blind={blind_answer}, matched={skipped_cf_boxed_val})"
            ),
        )

    # Priority 3: Fallback for terse answers (e.g. "21" or "21个")
    int_matches = list(_INT_RE.finditer(text))
    if not int_matches:
        return JudgeOutcome(
            status=fail_status,
            extracted_answer="",
            reason=f"未能提取到有效数字答案 [fallback] (expected={expected_answer}, blind={blind_answer}, matched=none)",
        )

    last_int = int(int_matches[-1].group(1))
    last_non_cf_int: Optional[int] = None
    for im in reversed(int_matches):
        if (
            not _is_counterfactual_before(text, im.start())
            and not _is_negated_before(text, im.start())
            and not _is_negated_after(text, im.end())
        ):
            last_non_cf_int = int(im.group(1))
            break

    if last_non_cf_int is not None and last_non_cf_int == blind_answer:
        return JudgeOutcome(
            status=fail_status,
            extracted_answer=str(last_non_cf_int),
            reason=f"动态推理命中盲抽错误答案 [fallback] (expected={expected_answer}, blind={blind_answer}, matched={last_non_cf_int})",
        )

    expected_re = re.compile(rf"(?<!\d){expected_answer}(?!\d)")
    for em in expected_re.finditer(text):
        if (
            not _is_negated_before(text, em.start())
            and not _is_negated_after(text, em.end())
            and not _is_counterfactual_before(text, em.start())
        ):
            return JudgeOutcome(
                status="normal",
                extracted_answer=str(expected_answer),
                reason=f"动态推理答案正确 [fallback] (expected={expected_answer}, blind={blind_answer}, matched={expected_answer})",
            )

    if last_int == blind_answer:
        return JudgeOutcome(
            status=fail_status,
            extracted_answer=str(last_int),
            reason=f"动态推理命中盲抽错误答案 [fallback] (expected={expected_answer}, blind={blind_answer}, matched={last_int})",
        )

    return JudgeOutcome(
        status=fail_status,
        extracted_answer=str(last_int),
        reason=f"动态推理答案错误 [fallback] (expected={expected_answer}, blind={blind_answer}, matched={last_int})",
    )
