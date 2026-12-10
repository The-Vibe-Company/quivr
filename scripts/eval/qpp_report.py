#!/usr/bin/env python3
"""Query Performance Prediction (QPP) diagnostic and speed-vs-precision ledger writer.

Evaluates whether per-query Stage-1 and cross-modal features predict when
reranking meaningfully improves ranking quality (delta nDCG@10 >= 0.01), builds
depth-savings vs nDCG-loss curves against an oracle and seeded random baseline,
and emits deterministic rows in the campaign speed-precision ledger TSV schema.

Uses Python stdlib only and is fully deterministic with explicit seeds.

Per-query features analyzed:
  1. ``distShapeQPP``: matches ``plugins/newsroom-retrieve/plugin/scoring.go``
     (``(mean(top5) - mean(rank25..50)) / (pop_std + 1e-9)``; 0 when n < 6).
  2. ``dense_lex_jaccard10``: Jaccard@10 overlap between Stage-1 dense and
     lexical candidate record IDs (matches ``computeStage1Confidence``).
  3. ``top_margin``: Stage-1 relative score drop ``clamp01((top1 - top10) / top1)``.
  4. ``top1_logit``: raw top-1 reranker logit margin (when present).
  5. ``vlm_text_disagreement``: multimodal VLM vs text disagreement (only
     included when present in the input).

Input modes:
  - Single paired JSONL (``--input paired.jsonl``): one JSON object per query
    with ``query_id``, ``stage1_ndcg10``, ``reranked_ndcg10``, optional
    pre-computed features or raw Stage-1 candidate lists, ``rerank_depth``,
    and optional latencies (``stage1_ms``, ``reranked_ms``).
  - Separate Stage-1 & reranked files (``--stage1 <path> --reranked <path>``):
    accepts either JSONL per-query dumps or ``scripts/eval/run.py``
    ``report.json`` outputs (matched by ``query_id``), with optional
    ``--signals <jsonl>`` supplying per-query QPP features.
"""
import argparse
import csv
from dataclasses import dataclass
import hashlib
import io
import json
import math
import pathlib
import random
import sys
from typing import Any, Callable, Sequence

FEATURE_NAMES = (
    'distShapeQPP',
    'dense_lex_jaccard10',
    'top_margin',
    'top1_logit',
    'vlm_text_disagreement',
)

DEFAULT_HELP_THRESHOLD = 0.01
DEFAULT_RERANK_DEPTH = 50
DEFAULT_SKIP_RATES = (0.0, 0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 1.0)
DEFAULT_RANDOM_TRIALS = 200
DEFAULT_SEED = 42
DEFAULT_TRACK_COLUMN = 'W2-conformal-qpp_measured'

# Default standalone speed x precision campaign ledger TSV columns.
# When --ledger-template is provided, the template's exact header is preserved.
DEFAULT_LEDGER_COLUMNS = (
    'metric_id',
    'category',
    'suite',
    'metric',
    'unit',
    'direction',
    'baseline',
    'target',
    'W2-conformal-qpp_measured',
    'delta',
    'notes',
)


def _is_finite_number(value: Any) -> bool:
    return type(value) in (int, float) and math.isfinite(value)


def _sanitize_tsv_cell(value: Any) -> str:
    if value is None:
        return ''
    text = str(value)
    return text.replace('\t', ' ').replace('\r', ' ').replace('\n', ' ').strip()


def dist_shape_qpp(scores: Sequence[float]) -> float:
    """Exact port of plugins/newsroom-retrieve/plugin/scoring.go:distShapeQPP."""
    n = len(scores)
    if n < 6:
        return 0.0
    vals = [float(s) for s in scores]
    if not all(math.isfinite(v) for v in vals):
        raise ValueError('dist_shape_qpp scores must be finite')
    mean = sum(vals) / n
    var = sum((v - mean) ** 2 for v in vals) / n
    std = math.sqrt(var)
    if std < 1e-9:
        return 0.0
    top_mean = sum(vals[:5]) / 5.0
    lo = min(24, n - 1)
    hi = min(50, n)
    mid_slice = vals[lo:hi]
    mid_mean = sum(mid_slice) / max(1, len(mid_slice))
    return (top_mean - mid_mean) / (std + 1e-9)


def dense_lex_jaccard10(dense_ids: Sequence[str], lexical_ids: Sequence[str]) -> float:
    """Exact port of Jaccard@10 from computeStage1Confidence in scoring.go."""
    d_top = set(dense_ids[:10])
    l_top = set(lexical_ids[:10])
    if not d_top or not l_top:
        return 0.0
    union = len(d_top | l_top)
    return (len(d_top & l_top) / union) if union else 0.0


def stage1_top_margin(fused_scores: Sequence[float]) -> float:
    """Exact port of ScoreMargin from computeStage1Confidence in scoring.go."""
    if len(fused_scores) < 2:
        return 0.0
    top = float(fused_scores[0])
    ref = float(fused_scores[min(9, len(fused_scores) - 1)])
    if not (math.isfinite(top) and math.isfinite(ref)) or top <= 0.0:
        return 0.0
    return min(1.0, max(0.0, (top - ref) / top))


def compute_vlm_text_disagreement(raw: dict[str, Any]) -> float | None:
    """Extract or compute VLM/text disagreement when multimodal signals are present."""
    if raw.get('vlm_text_disagreement') is not None:
        val = raw['vlm_text_disagreement']
        if not _is_finite_number(val):
            raise ValueError(f'vlm_text_disagreement must be finite; got {val!r}')
        return float(val)
    vlm_rank = raw.get('vlm_ranking')
    txt_rank = raw.get('text_ranking')
    if isinstance(vlm_rank, list) and isinstance(txt_rank, list) and vlm_rank and txt_rank:
        return 1.0 - dense_lex_jaccard10([str(x) for x in vlm_rank], [str(x) for x in txt_rank])
    vlm_m = raw.get('vlm_top1_margin')
    txt_m = raw.get('text_top1_margin')
    if vlm_m is not None and txt_m is not None:
        if not (_is_finite_number(vlm_m) and _is_finite_number(txt_m)):
            raise ValueError('vlm_top1_margin and text_top1_margin must be finite')
        return abs(float(vlm_m) - float(txt_m))
    return None


@dataclass(frozen=True)
class PairedQueryRecord:
    """Paired Stage-1 vs reranked evaluation record for one query."""

    query_id: str
    stage1_ndcg10: float
    reranked_ndcg10: float
    features: dict[str, float | None]
    rerank_depth: int = DEFAULT_RERANK_DEPTH
    stage1_ms: float | None = None
    reranked_ms: float | None = None

    def __post_init__(self):
        if not isinstance(self.query_id, str) or not self.query_id.strip():
            raise ValueError('query_id must be a non-empty string')
        if not _is_finite_number(self.stage1_ndcg10) or not (0.0 <= float(self.stage1_ndcg10) <= 1.0):
            raise ValueError(f'stage1_ndcg10 must be in [0, 1]; got {self.stage1_ndcg10!r}')
        if not _is_finite_number(self.reranked_ndcg10) or not (0.0 <= float(self.reranked_ndcg10) <= 1.0):
            raise ValueError(f'reranked_ndcg10 must be in [0, 1]; got {self.reranked_ndcg10!r}')
        if type(self.rerank_depth) is not int or self.rerank_depth < 1:
            raise ValueError(f'rerank_depth must be a positive integer; got {self.rerank_depth!r}')
        for name, val in self.features.items():
            if val is not None and not _is_finite_number(val):
                raise ValueError(f'feature {name!r} must be finite or null; got {val!r}')
        for label, lat in (('stage1_ms', self.stage1_ms), ('reranked_ms', self.reranked_ms)):
            if lat is not None and (not _is_finite_number(lat) or float(lat) < 0.0):
                raise ValueError(f'{label} must be non-negative finite or null; got {lat!r}')

    @property
    def delta_ndcg10(self) -> float:
        return float(self.reranked_ndcg10) - float(self.stage1_ndcg10)

    @classmethod
    def from_dict(
        cls,
        raw: dict[str, Any],
        *,
        default_depth: int = DEFAULT_RERANK_DEPTH,
        line_number: int | None = None,
    ) -> 'PairedQueryRecord':
        loc = f' at line {line_number}' if line_number is not None else ''
        if not isinstance(raw, dict):
            raise ValueError(f'record{loc} must be a JSON object')
        qid = raw.get('query_id') or raw.get('qid') or raw.get('_id')
        if not qid:
            raise ValueError(f'record{loc} missing query_id')
        if 'stage1_ndcg10' not in raw or 'reranked_ndcg10' not in raw:
            raise ValueError(f'record{loc} ({qid!r}) requires stage1_ndcg10 and reranked_ndcg10')

        nested_feats = raw.get('features') if isinstance(raw.get('features'), dict) else {}

        def _get(*keys: str) -> Any:
            for k in keys:
                if k in raw and raw[k] is not None:
                    return raw[k]
                if k in nested_feats and nested_feats[k] is not None:
                    return nested_feats[k]
            return None

        # 1. distShapeQPP
        dshape = _get('distShapeQPP', 'dist_shape_qpp', 'dense_gap')
        if dshape is None:
            dense_scores = _get('dense_scores', 'stage1_dense_scores')
            if isinstance(dense_scores, list):
                dshape = dist_shape_qpp(dense_scores)

        # 2. dense/lex Jaccard@10
        jacc = _get('dense_lex_jaccard10', 'jaccard10', 'jaccard_at_10')
        if jacc is None:
            d_ids = _get('dense_ids', 'stage1_dense_ids')
            l_ids = _get('lexical_ids', 'stage1_lexical_ids')
            if isinstance(d_ids, list) and isinstance(l_ids, list):
                jacc = dense_lex_jaccard10([str(x) for x in d_ids], [str(x) for x in l_ids])

        # 3. top_margin
        margin = _get('top_margin', 'score_margin', 'stage1_margin')
        if margin is None:
            fused = _get('fused_scores', 'stage1_scores')
            if isinstance(fused, list):
                margin = stage1_top_margin(fused)

        # 4. top1_logit
        logit = _get('top1_logit', 'top1_margin', 'rerank_top1_logit')
        if logit is None:
            r_scores = _get('rerank_scores')
            if isinstance(r_scores, list) and r_scores:
                logit = r_scores[0]

        # 5. vlm_text_disagreement (when present)
        merged_for_vlm = {**nested_feats, **raw}
        vlm_dis = compute_vlm_text_disagreement(merged_for_vlm)

        features: dict[str, float | None] = {
            'distShapeQPP': float(dshape) if dshape is not None else None,
            'dense_lex_jaccard10': float(jacc) if jacc is not None else None,
            'top_margin': float(margin) if margin is not None else None,
            'top1_logit': float(logit) if logit is not None else None,
            'vlm_text_disagreement': vlm_dis,
        }
        depth_raw = raw.get('rerank_depth', default_depth)
        stage1_ms = raw.get('stage1_ms')
        reranked_ms = raw.get('reranked_ms')
        return cls(
            query_id=str(qid),
            stage1_ndcg10=float(raw['stage1_ndcg10']),
            reranked_ndcg10=float(raw['reranked_ndcg10']),
            features=features,
            rerank_depth=int(depth_raw) if type(depth_raw) is int else depth_raw,
            stage1_ms=float(stage1_ms) if stage1_ms is not None else None,
            reranked_ms=float(reranked_ms) if reranked_ms is not None else None,
        )


def load_paired_jsonl(
    path: str | pathlib.Path,
    *,
    default_depth: int = DEFAULT_RERANK_DEPTH,
) -> list[PairedQueryRecord]:
    """Read paired Stage-1 vs reranked records from JSONL, sorted deterministically by query_id."""
    file_path = pathlib.Path(path)
    records: list[PairedQueryRecord] = []
    seen: set[str] = set()
    for lineno, line in enumerate(file_path.read_text(encoding='utf-8').splitlines(), start=1):
        stripped = line.strip()
        if not stripped:
            continue
        try:
            obj = json.loads(stripped)
        except json.JSONDecodeError as exc:
            raise ValueError(f'{file_path}:{lineno}: invalid JSON: {exc}') from exc
        rec = PairedQueryRecord.from_dict(obj, default_depth=default_depth, line_number=lineno)
        if rec.query_id in seen:
            raise ValueError(f'{file_path}:{lineno}: duplicate query_id {rec.query_id!r}')
        seen.add(rec.query_id)
        records.append(rec)
    if not records:
        raise ValueError(f'{file_path}: no paired records found')
    records.sort(key=lambda r: r.query_id)
    return records


def _extract_ndcg_map(
    path: pathlib.Path,
    *,
    set_name: str | None = None,
    system_name: str | None = None,
) -> tuple[dict[str, float], dict[str, dict[str, Any]]]:
    """Read per-query ndcg@10 and optional per-query metadata from JSONL or scripts/eval report.json."""
    if path.suffix.lower() == '.json':
        payload = json.loads(path.read_text(encoding='utf-8'))
        sets = payload.get('sets')
        if not isinstance(sets, dict) or not sets:
            raise ValueError(f'{path}: missing non-empty "sets" mapping')
        if set_name is None:
            if len(sets) == 1:
                set_name = next(iter(sets))
            else:
                raise ValueError(f'multiple sets in {path}; specify --set from: {", ".join(sorted(sets))}')
        if set_name not in sets:
            raise ValueError(f'unknown set {set_name!r} in {path}')
        systems = sets[set_name].get('systems')
        if not isinstance(systems, dict) or not systems:
            raise ValueError(f'{path}: set {set_name!r} has no systems')
        if system_name is None:
            if len(systems) == 1:
                system_name = next(iter(systems))
            else:
                raise ValueError(
                    f'multiple systems in {path} set {set_name!r}; choose from: {", ".join(sorted(systems))}'
                )
        if system_name not in systems:
            raise ValueError(f'unknown system {system_name!r} in {path}')
        sys_entry = systems[system_name]
        per_q = sys_entry.get('per_query') or {}
        ndcg_map = per_q.get('ndcg@10')
        if not isinstance(ndcg_map, dict) or not ndcg_map:
            raise ValueError(f'{path}: system {system_name!r} lacks per_query["ndcg@10"]')
        meta: dict[str, dict[str, Any]] = {}
        raw_sig = sys_entry.get('per_query_signals')
        if isinstance(raw_sig, list):
            for entry in raw_sig:
                qid = entry.get('query_id') or entry.get('qid')
                if qid:
                    meta[str(qid)] = dict(entry)
        elif isinstance(raw_sig, dict):
            for qid, val in raw_sig.items():
                meta[str(qid)] = dict(val) if isinstance(val, dict) else {}
        return {str(k): float(v) for k, v in ndcg_map.items()}, meta

    ndcg_map = {}
    meta = {}
    for lineno, line in enumerate(path.read_text(encoding='utf-8').splitlines(), start=1):
        stripped = line.strip()
        if not stripped:
            continue
        obj = json.loads(stripped)
        qid = obj.get('query_id') or obj.get('qid') or obj.get('_id')
        if not qid:
            raise ValueError(f'{path}:{lineno}: missing query_id')
        val = obj.get('ndcg@10', obj.get('ndcg10'))
        if val is None:
            raise ValueError(f'{path}:{lineno}: missing ndcg@10 / ndcg10')
        ndcg_map[str(qid)] = float(val)
        meta[str(qid)] = obj
    return ndcg_map, meta


def load_separate_runs(
    stage1_path: str | pathlib.Path,
    reranked_path: str | pathlib.Path,
    *,
    set_name: str | None = None,
    stage1_system: str | None = None,
    reranked_system: str | None = None,
    signals_path: str | pathlib.Path | None = None,
    default_depth: int = DEFAULT_RERANK_DEPTH,
) -> list[PairedQueryRecord]:
    """Join two run outputs (Stage-1 and reranked) on their common query IDs."""
    s1_ndcg, s1_meta = _extract_ndcg_map(
        pathlib.Path(stage1_path), set_name=set_name, system_name=stage1_system,
    )
    rr_ndcg, rr_meta = _extract_ndcg_map(
        pathlib.Path(reranked_path), set_name=set_name, system_name=reranked_system,
    )
    sig_meta: dict[str, dict[str, Any]] = {}
    if signals_path:
        sp = pathlib.Path(signals_path)
        for lineno, line in enumerate(sp.read_text(encoding='utf-8').splitlines(), start=1):
            stripped = line.strip()
            if not stripped:
                continue
            obj = json.loads(stripped)
            qid = obj.get('query_id') or obj.get('qid') or obj.get('_id')
            if not qid:
                raise ValueError(f'{sp}:{lineno}: missing query_id')
            sig_meta[str(qid)] = obj

    common_ids = sorted(set(s1_ndcg) & set(rr_ndcg))
    if not common_ids:
        raise ValueError('no overlapping query_ids between Stage-1 and reranked runs')

    records: list[PairedQueryRecord] = []
    for qid in common_ids:
        merged: dict[str, Any] = {}
        merged.update(s1_meta.get(qid, {}))
        merged.update(rr_meta.get(qid, {}))
        merged.update(sig_meta.get(qid, {}))
        merged['query_id'] = qid
        merged['stage1_ndcg10'] = s1_ndcg[qid]
        merged['reranked_ndcg10'] = rr_ndcg[qid]
        if 'latency_ms' in s1_meta.get(qid, {}) and 'stage1_ms' not in merged:
            merged['stage1_ms'] = s1_meta[qid]['latency_ms']
        if 'latency_ms' in rr_meta.get(qid, {}) and 'reranked_ms' not in merged:
            merged['reranked_ms'] = rr_meta[qid]['latency_ms']
        records.append(PairedQueryRecord.from_dict(merged, default_depth=default_depth))
    return records


class _FenwickTree:
    """Integer prefix-sum tree used by Knight's O(N log N) Kendall tau-b."""

    __slots__ = ('_size', '_tree')

    def __init__(self, size: int) -> None:
        self._size = size
        self._tree = [0] * (size + 1)

    def add(self, index: int, delta: int = 1) -> None:
        while index <= self._size:
            self._tree[index] += delta
            index += index & -index

    def prefix_sum(self, index: int) -> int:
        total = 0
        while index > 0:
            total += self._tree[index]
            index -= index & -index
        return total


def kendall_tau_b(xs: Sequence[float], ys: Sequence[float]) -> dict[str, Any]:
    """Exact Kendall tau-b via Knight's O(N log N) Fenwick algorithm (stdlib only)."""
    if len(xs) != len(ys):
        raise ValueError('xs and ys must have equal length')
    if not all(_is_finite_number(v) for v in xs) or not all(_is_finite_number(v) for v in ys):
        raise ValueError('kendall_tau_b requires finite numeric inputs')
    n = len(xs)
    if n < 2:
        return {
            'tau': None,
            'p_value': None,
            'n': n,
            'concordant': 0,
            'discordant': 0,
            'ties_x': 0,
            'ties_y': 0,
            'ties_xy': 0,
        }

    y_ranks = {value: rank for rank, value in enumerate(sorted(set(ys)))}
    order = sorted(range(n), key=lambda i: (xs[i], ys[i]))
    bit = _FenwickTree(len(y_ranks))

    concordant = 0
    discordant = 0
    ties_x = 0
    ties_y = 0
    ties_xy = 0
    seen = 0
    start = 0
    while start < n:
        end = start + 1
        x_value = xs[order[start]]
        while end < n and xs[order[end]] == x_value:
            end += 1

        group_ties_xy = 0
        cursor = start
        while cursor < end:
            run_end = cursor + 1
            y_value = ys[order[cursor]]
            while run_end < end and ys[order[run_end]] == y_value:
                run_end += 1
            run_length = run_end - cursor
            group_ties_xy += run_length * (run_length - 1) // 2
            cursor = run_end

        group_size = end - start
        ties_xy += group_ties_xy
        ties_x += group_size * (group_size - 1) // 2 - group_ties_xy

        for pos in range(start, end):
            rank = y_ranks[ys[order[pos]]] + 1
            less = bit.prefix_sum(rank - 1)
            less_or_equal = bit.prefix_sum(rank)
            concordant += less
            ties_y += less_or_equal - less
            discordant += seen - less_or_equal

        for pos in range(start, end):
            bit.add(y_ranks[ys[order[pos]]] + 1)
        seen += group_size
        start = end

    denom_sq = (concordant + discordant + ties_x) * (concordant + discordant + ties_y)
    if denom_sq <= 0:
        return {
            'tau': None,
            'p_value': None,
            'n': n,
            'concordant': concordant,
            'discordant': discordant,
            'ties_x': ties_x,
            'ties_y': ties_y,
            'ties_xy': ties_xy,
        }

    s_stat = concordant - discordant
    tau = s_stat / math.sqrt(denom_sq)

    # Tie-group counts for exact asymptotic variance of S (Kendall 1970, matching scipy).
    def _tie_groups(vals: Sequence[float]) -> list[int]:
        counts: dict[float, int] = {}
        for v in vals:
            counts[v] = counts.get(v, 0) + 1
        return [c for c in counts.values() if c > 1]

    tx_groups = _tie_groups(xs)
    ty_groups = _tie_groups(ys)
    v0 = n * (n - 1) * (2 * n + 5)
    vt = sum(t * (t - 1) * (2 * t + 5) for t in tx_groups)
    vu = sum(u * (u - 1) * (2 * u + 5) for u in ty_groups)
    v1 = sum(t * (t - 1) for t in tx_groups) * sum(u * (u - 1) for u in ty_groups)
    v2 = (
        sum(t * (t - 1) * (t - 2) for t in tx_groups)
        * sum(u * (u - 1) * (u - 2) for u in ty_groups)
    )
    var_s = (v0 - vt - vu) / 18.0
    if n > 1:
        var_s += v1 / (2.0 * n * (n - 1))
    if n > 2:
        var_s += v2 / (9.0 * n * (n - 1) * (n - 2))

    if var_s <= 0.0:
        p_value = None
    else:
        z = abs(s_stat) / math.sqrt(var_s)
        p_value = math.erfc(z / math.sqrt(2.0))

    return {
        'tau': tau,
        'p_value': p_value,
        'n': n,
        'concordant': concordant,
        'discordant': discordant,
        'ties_x': ties_x,
        'ties_y': ties_y,
        'ties_xy': ties_xy,
    }


def auroc_score(scores: Sequence[float], labels: Sequence[bool]) -> float | None:
    """Exact Mann-Whitney U AUROC via sorted average ranks with 0.5 tie handling."""
    if len(scores) != len(labels):
        raise ValueError('scores and labels must have equal length')
    if not all(_is_finite_number(s) for s in scores):
        raise ValueError('auroc_score requires finite numeric scores')
    n = len(scores)
    positives = sum(1 for y in labels if y)
    negatives = n - positives
    if not positives or not negatives:
        return None

    order = sorted(range(n), key=lambda i: scores[i])
    positive_rank_twice = 0
    start = 0
    while start < n:
        end = start + 1
        score = scores[order[start]]
        while end < n and scores[order[end]] == score:
            end += 1
        group_positives = sum(1 for i in order[start:end] if labels[i])
        positive_rank_twice += group_positives * (start + end + 1)
        start = end

    wins_twice = positive_rank_twice - positives * (positives + 1)
    return (wins_twice / 2.0) / (positives * negatives)


def _percentile(values: Sequence[float], pct: float) -> float | None:
    if not values:
        return None
    ordered = sorted(values)
    idx = min(len(ordered) - 1, max(0, math.ceil(pct / 100.0 * len(ordered)) - 1))
    return ordered[idx]


def _deterministic_tie_key(seed: int, query_id: str) -> str:
    return hashlib.sha256(f'{seed}:{query_id}'.encode('utf-8')).hexdigest()


def compute_depth_savings_curve(
    records: Sequence[PairedQueryRecord],
    score_fn: Callable[[PairedQueryRecord], float],
    *,
    higher_skips: bool,
    skip_rates: Sequence[float] = DEFAULT_SKIP_RATES,
    seed: int = DEFAULT_SEED,
) -> list[dict[str, Any]]:
    """Evaluate depth savings vs nDCG@10 loss across skip fractions.

    Skipped queries drop reranking (depth 0, Stage-1 nDCG@10); remaining
    queries run full reranking (depth ``rerank_depth``, reranked nDCG@10).
    """
    n = len(records)
    if n == 0:
        return []
    full_ndcg = sum(r.reranked_ndcg10 for r in records) / n
    full_depth = sum(r.rerank_depth for r in records) / n
    has_latency = all(r.stage1_ms is not None and r.reranked_ms is not None for r in records)

    ordered = sorted(
        records,
        key=lambda r: (
            -score_fn(r) if higher_skips else score_fn(r),
            _deterministic_tie_key(seed, r.query_id),
        ),
    )

    curve: list[dict[str, Any]] = []
    for rate in skip_rates:
        n_skip = min(n, max(0, int(round(float(rate) * n))))
        skipped = ordered[:n_skip]
        kept = ordered[n_skip:]
        mean_ndcg = (
            sum(r.stage1_ndcg10 for r in skipped) + sum(r.reranked_ndcg10 for r in kept)
        ) / n
        mean_depth = sum(r.rerank_depth for r in kept) / n
        depth_savings_pct = 100.0 * (1.0 - mean_depth / full_depth) if full_depth > 0 else 0.0
        ndcg_loss = full_ndcg - mean_ndcg
        if abs(ndcg_loss) < 1e-12:
            ndcg_loss = 0.0
        retention_pct = (100.0 * mean_ndcg / full_ndcg) if full_ndcg > 0 else None
        point: dict[str, Any] = {
            'target_skip_rate': float(rate),
            'actual_skip_rate': n_skip / n,
            'n_skipped': n_skip,
            'mean_depth': mean_depth,
            'depth_savings_pct': depth_savings_pct,
            'mean_ndcg10': mean_ndcg,
            'ndcg_loss': ndcg_loss,
            'ndcg_retention_pct': retention_pct,
        }
        if has_latency:
            lats = [r.stage1_ms for r in skipped] + [r.reranked_ms for r in kept]
            point['p50_ms'] = _percentile(lats, 50.0)
            point['p95_ms'] = _percentile(lats, 95.0)
        curve.append(point)
    return curve


def compute_random_baseline_curve(
    records: Sequence[PairedQueryRecord],
    *,
    skip_rates: Sequence[float] = DEFAULT_SKIP_RATES,
    trials: int = DEFAULT_RANDOM_TRIALS,
    seed: int = DEFAULT_SEED,
) -> list[dict[str, Any]]:
    """Deterministic Monte-Carlo average of random-skipping depth-savings curves."""
    n = len(records)
    if n == 0:
        return []
    rng = random.Random(seed)
    base_order = sorted(records, key=lambda r: r.query_id)
    values = [
        (float(r.stage1_ndcg10), float(r.reranked_ndcg10), float(r.rerank_depth))
        for r in base_order
    ]
    full_ndcg = sum(reranked for _, reranked, _ in values) / n
    full_depth = sum(depth for _, _, depth in values) / n

    skip_points = [
        (float(rate), min(n, max(0, int(round(float(rate) * n)))))
        for rate in skip_rates
    ]
    accum = {float(r): {'ndcg': 0.0, 'depth': 0.0} for r in skip_rates}
    for _ in range(trials):
        perm = list(values)
        rng.shuffle(perm)
        prefix_stage1 = [0.0] * (n + 1)
        prefix_reranked = [0.0] * (n + 1)
        prefix_depth = [0.0] * (n + 1)
        stage1_sum = 0.0
        reranked_sum = 0.0
        depth_sum = 0.0
        for idx in range(n):
            stage1_sum += perm[idx][0]
            reranked_sum += perm[idx][1]
            depth_sum += perm[idx][2]
            prefix_stage1[idx + 1] = stage1_sum
            prefix_reranked[idx + 1] = reranked_sum
            prefix_depth[idx + 1] = depth_sum
        for rate, n_skip in skip_points:
            ndcg = (
                prefix_stage1[n_skip]
                + (reranked_sum - prefix_reranked[n_skip])
            ) / n
            depth = (depth_sum - prefix_depth[n_skip]) / n
            accum[rate]['ndcg'] += ndcg
            accum[rate]['depth'] += depth

    curve: list[dict[str, Any]] = []
    for rate in skip_rates:
        n_skip = min(n, max(0, int(round(float(rate) * n))))
        mean_ndcg = accum[float(rate)]['ndcg'] / trials
        mean_depth = accum[float(rate)]['depth'] / trials
        loss = full_ndcg - mean_ndcg
        if abs(loss) < 1e-12:
            loss = 0.0
        curve.append({
            'target_skip_rate': float(rate),
            'actual_skip_rate': n_skip / n,
            'n_skipped': n_skip,
            'mean_depth': mean_depth,
            'depth_savings_pct': 100.0 * (1.0 - mean_depth / full_depth) if full_depth > 0 else 0.0,
            'mean_ndcg10': mean_ndcg,
            'ndcg_loss': loss,
            'ndcg_retention_pct': (100.0 * mean_ndcg / full_ndcg) if full_ndcg > 0 else None,
        })
    return curve


def _max_depth_savings_under_loss(curve: Sequence[dict[str, Any]], max_loss: float) -> float:
    eligible = [pt['depth_savings_pct'] for pt in curve if pt['ndcg_loss'] <= max_loss + 1e-12]
    return max(eligible) if eligible else 0.0


def analyze_qpp(
    records: Sequence[PairedQueryRecord],
    *,
    help_threshold: float = DEFAULT_HELP_THRESHOLD,
    skip_rates: Sequence[float] = DEFAULT_SKIP_RATES,
    random_trials: int = DEFAULT_RANDOM_TRIALS,
    seed: int = DEFAULT_SEED,
) -> dict[str, Any]:
    """Run full QPP diagnostic over paired Stage-1 vs reranked queries."""
    if not records:
        raise ValueError('cannot run QPP diagnostic on empty record set')
    if not _is_finite_number(help_threshold):
        raise ValueError(f'help_threshold must be finite; got {help_threshold!r}')

    ordered = sorted(records, key=lambda r: r.query_id)
    n = len(ordered)
    deltas = [r.delta_ndcg10 for r in ordered]
    helps = [d >= float(help_threshold) for d in deltas]
    stage1_mean = sum(r.stage1_ndcg10 for r in ordered) / n
    reranked_mean = sum(r.reranked_ndcg10 for r in ordered) / n
    mean_delta = sum(deltas) / n
    helps_count = sum(1 for h in helps if h)

    oracle_curve = compute_depth_savings_curve(
        ordered,
        lambda r: r.delta_ndcg10,
        higher_skips=False,  # skip smallest delta_ndcg10 first
        skip_rates=skip_rates,
        seed=seed,
    )
    random_curve = compute_random_baseline_curve(
        ordered,
        skip_rates=skip_rates,
        trials=random_trials,
        seed=seed,
    )

    feature_reports: dict[str, Any] = {}
    for fname in FEATURE_NAMES:
        subset = [r for r in ordered if r.features.get(fname) is not None]
        if not subset:
            feature_reports[fname] = {
                'present': False,
                'n': 0,
                'coverage': 0.0,
                'kendall_tau_b': None,
                'kendall_p_value': None,
                'auroc': None,
                'auroc_negated': None,
                'best_auroc': None,
                'skip_direction': None,
                'max_depth_savings_at_loss_0005': None,
                'max_depth_savings_at_loss_0010': None,
                'curve': [],
            }
            continue

        xs = [float(r.features[fname]) for r in subset]
        ys = [r.delta_ndcg10 for r in subset]
        sub_helps = [d >= float(help_threshold) for d in ys]
        kt = kendall_tau_b(xs, ys)
        auc = auroc_score(xs, sub_helps)
        auc_neg = (1.0 - auc) if auc is not None else None
        best_auc = max(auc, auc_neg) if auc is not None else None

        # Choose skip polarity from feature-to-delta association:
        # negative tau (or auroc < 0.5) => higher feature means rerank helps less => higher skips.
        if kt['tau'] is not None:
            higher_skips = kt['tau'] <= 0.0
        elif auc is not None:
            higher_skips = auc <= 0.5
        else:
            higher_skips = True

        curve = compute_depth_savings_curve(
            subset,
            lambda r, key=fname: float(r.features[key]),
            higher_skips=higher_skips,
            skip_rates=skip_rates,
            seed=seed,
        )
        feature_reports[fname] = {
            'present': True,
            'n': len(subset),
            'coverage': len(subset) / n,
            'subset_stage1_mean_ndcg10': sum(r.stage1_ndcg10 for r in subset) / len(subset),
            'subset_reranked_mean_ndcg10': sum(r.reranked_ndcg10 for r in subset) / len(subset),
            'kendall_tau_b': kt['tau'],
            'kendall_p_value': kt['p_value'],
            'auroc': auc,
            'auroc_negated': auc_neg,
            'best_auroc': best_auc,
            'skip_direction': 'higher_skips' if higher_skips else 'lower_skips',
            'max_depth_savings_at_loss_0005': _max_depth_savings_under_loss(curve, 0.005),
            'max_depth_savings_at_loss_0010': _max_depth_savings_under_loss(curve, 0.010),
            'curve': curve,
        }

    # Prefer full-coverage features for the apples-to-apples all-query Pareto comparison;
    # fall back to partial-coverage features only if no full-coverage feature is present.
    def _feature_rank_key(item):
        fname, info = item
        return (
            -(info['best_auroc'] if info['best_auroc'] is not None else -1.0),
            -(abs(info['kendall_tau_b']) if info['kendall_tau_b'] is not None else -1.0),
            fname,
        )

    present_features = [(fname, info) for fname, info in feature_reports.items() if info['present']]
    full_cov_features = [(fname, info) for fname, info in present_features if info['n'] == n]
    best_feature = None
    if full_cov_features:
        full_cov_features.sort(key=_feature_rank_key)
        best_feature = full_cov_features[0][0]
    elif present_features:
        present_features.sort(key=_feature_rank_key)
        best_feature = present_features[0][0]
    best_any_feature = sorted(present_features, key=_feature_rank_key)[0][0] if present_features else None

    has_latency = all(r.stage1_ms is not None and r.reranked_ms is not None for r in ordered)
    latency_summary = None
    if has_latency:
        s1_lats = [r.stage1_ms for r in ordered]
        rr_lats = [r.reranked_ms for r in ordered]
        latency_summary = {
            'stage1_p50_ms': _percentile(s1_lats, 50.0),
            'stage1_p95_ms': _percentile(s1_lats, 95.0),
            'reranked_p50_ms': _percentile(rr_lats, 50.0),
            'reranked_p95_ms': _percentile(rr_lats, 95.0),
        }

    return {
        'schema_version': 1,
        'seed': seed,
        'help_threshold': float(help_threshold),
        'summary': {
            'n_queries': n,
            'stage1_mean_ndcg10': stage1_mean,
            'reranked_mean_ndcg10': reranked_mean,
            'mean_delta_ndcg10': mean_delta,
            'rerank_helps_count': helps_count,
            'rerank_helps_rate': helps_count / n,
            'mean_full_rerank_depth': sum(r.rerank_depth for r in ordered) / n,
            'best_feature': best_feature,
            'best_any_feature': best_any_feature,
            'latency': latency_summary,
        },
        'features': feature_reports,
        'oracle': {
            'max_depth_savings_at_loss_0005': _max_depth_savings_under_loss(oracle_curve, 0.005),
            'max_depth_savings_at_loss_0010': _max_depth_savings_under_loss(oracle_curve, 0.010),
            'curve': oracle_curve,
        },
        'random_baseline': {
            'trials': random_trials,
            'max_depth_savings_at_loss_0005': _max_depth_savings_under_loss(random_curve, 0.005),
            'max_depth_savings_at_loss_0010': _max_depth_savings_under_loss(random_curve, 0.010),
            'curve': random_curve,
        },
    }


def read_ledger_header(path: str | pathlib.Path) -> list[str]:
    """Read the exact TSV header columns from an existing campaign ledger file."""
    file_path = pathlib.Path(path)
    first_line = ''
    for line in file_path.read_text(encoding='utf-8').splitlines():
        if line.strip():
            first_line = line
            break
    if not first_line:
        raise ValueError(f'{file_path}: empty ledger TSV')
    header = first_line.split('\t')
    if len(header) < 2 or any(not col.strip() for col in header):
        raise ValueError(f'{file_path}: invalid TSV header {first_line!r}')
    return header


def _resolve_ledger_columns(
    *,
    template_path: str | pathlib.Path | None = None,
    track_column: str = DEFAULT_TRACK_COLUMN,
) -> list[str]:
    if template_path is not None:
        columns = read_ledger_header(template_path)
        if track_column not in columns:
            raise ValueError(
                f'track column {track_column!r} not found in ledger template header: {columns}'
            )
        return columns
    return [
        track_column if col == DEFAULT_TRACK_COLUMN else col
        for col in DEFAULT_LEDGER_COLUMNS
    ]


def _fmt_num(val: float | None, digits: int = 4) -> str:
    if val is None or not _is_finite_number(val):
        return ''
    return f'{float(val):.{digits}f}'


def build_ledger_rows(
    report: dict[str, Any],
    *,
    columns: Sequence[str] | None = None,
    template_path: str | pathlib.Path | None = None,
    track_column: str = DEFAULT_TRACK_COLUMN,
    suite: str = 'default',
    conformal_result: dict[str, Any] | None = None,
) -> tuple[list[str], list[dict[str, str]]]:
    """Build deterministic campaign ledger TSV rows matching the exact header schema."""
    header = (
        list(columns)
        if columns is not None
        else _resolve_ledger_columns(template_path=template_path, track_column=track_column)
    )
    if track_column not in header:
        raise ValueError(f'track column {track_column!r} missing from header {header}')

    summary = report['summary']
    specs: list[dict[str, Any]] = [
        {
            'metric_id': f'{suite}:qpp:stage1_ndcg10',
            'category': 'qpp_diagnostic',
            'suite': suite,
            'metric': 'stage1_mean_ndcg10',
            'unit': 'ndcg@10',
            'direction': 'higher',
            'baseline': _fmt_num(summary['stage1_mean_ndcg10']),
            'target': '',
            'measured': _fmt_num(summary['stage1_mean_ndcg10']),
            'delta': '0.0000',
            'notes': f"n={summary['n_queries']}",
        },
        {
            'metric_id': f'{suite}:qpp:reranked_ndcg10',
            'category': 'qpp_diagnostic',
            'suite': suite,
            'metric': 'reranked_mean_ndcg10',
            'unit': 'ndcg@10',
            'direction': 'higher',
            'baseline': _fmt_num(summary['stage1_mean_ndcg10']),
            'target': '',
            'measured': _fmt_num(summary['reranked_mean_ndcg10']),
            'delta': _fmt_num(summary['mean_delta_ndcg10']),
            'notes': f"helps>={report['help_threshold']}: {summary['rerank_helps_rate']:.4f}",
        },
        {
            'metric_id': f'{suite}:qpp:oracle_depth_savings_0005',
            'category': 'qpp_pareto',
            'suite': suite,
            'metric': 'oracle_depth_savings_at_ndcg_loss<=0.005',
            'unit': 'pct',
            'direction': 'higher',
            'baseline': '0.0',
            'target': '',
            'measured': _fmt_num(report['oracle']['max_depth_savings_at_loss_0005'], 2),
            'delta': _fmt_num(report['oracle']['max_depth_savings_at_loss_0005'], 2),
            'notes': 'oracle upper bound',
        },
    ]

    for fname in FEATURE_NAMES:
        finfo = report['features'][fname]
        if not finfo['present']:
            continue
        specs.append({
            'metric_id': f'{suite}:qpp:{fname}:kendall_tau_b',
            'category': 'qpp_feature',
            'suite': suite,
            'metric': f'{fname}_kendall_tau_b',
            'unit': 'tau',
            'direction': 'higher_abs',
            'baseline': '0.0000',
            'target': '',
            'measured': _fmt_num(finfo['kendall_tau_b']),
            'delta': _fmt_num(finfo['kendall_tau_b']),
            'notes': f"n={finfo['n']} p={_fmt_num(finfo['kendall_p_value'])}",
        })
        specs.append({
            'metric_id': f'{suite}:qpp:{fname}:auroc',
            'category': 'qpp_feature',
            'suite': suite,
            'metric': f'{fname}_best_auroc_rerank_helps',
            'unit': 'auroc',
            'direction': 'higher',
            'baseline': '0.5000',
            'target': '>=0.6500',
            'measured': _fmt_num(finfo['best_auroc']),
            'delta': _fmt_num(
                (finfo['best_auroc'] - 0.5) if finfo['best_auroc'] is not None else None
            ),
            'notes': f"raw={_fmt_num(finfo['auroc'])} dir={finfo['skip_direction']}",
        })
        specs.append({
            'metric_id': f'{suite}:qpp:{fname}:depth_savings_0005',
            'category': 'qpp_pareto',
            'suite': suite,
            'metric': f'{fname}_depth_savings_at_ndcg_loss<=0.005',
            'unit': 'pct',
            'direction': 'higher',
            'baseline': '0.0',
            'target': '',
            'measured': _fmt_num(finfo['max_depth_savings_at_loss_0005'], 2),
            'delta': _fmt_num(finfo['max_depth_savings_at_loss_0005'], 2),
            'notes': f"loss<=0.010: {_fmt_num(finfo['max_depth_savings_at_loss_0010'], 2)}%",
        })

    # Pareto operating points for the best present feature (at 20%, 40%, 60% skip).
    best_feat = summary.get('best_feature')
    if best_feat and report['features'][best_feat]['present']:
        feat_info = report['features'][best_feat]
        feat_baseline = feat_info.get('subset_reranked_mean_ndcg10', summary['reranked_mean_ndcg10'])
        for pt in feat_info['curve']:
            if round(pt['target_skip_rate'], 2) in (0.2, 0.4, 0.6):
                pct_label = int(round(pt['target_skip_rate'] * 100))
                lat_note = (
                    f" p95={pt['p95_ms']:.1f}ms" if pt.get('p95_ms') is not None else ''
                )
                specs.append({
                    'metric_id': f'{suite}:qpp:pareto_{best_feat}_skip{pct_label}',
                    'category': 'qpp_pareto',
                    'suite': suite,
                    'metric': f'{best_feat}_ndcg10_at_skip_{pct_label}pct',
                    'unit': 'ndcg@10',
                    'direction': 'higher',
                    'baseline': _fmt_num(feat_baseline),
                    'target': '',
                    'measured': _fmt_num(pt['mean_ndcg10']),
                    'delta': _fmt_num(-pt['ndcg_loss']),
                    'notes': f"n={feat_info['n']} depth_savings={pt['depth_savings_pct']:.1f}%{lat_note}",
                })

    # Optional conformal abstention held-out rows if calibration.json is supplied.
    if conformal_result and conformal_result.get('feasible') and conformal_result.get('heldout_evaluation'):
        he = conformal_result['heldout_evaluation']
        specs.extend([
            {
                'metric_id': f'{suite}:conformal:no_answer_abstention_rate',
                'category': 'conformal_abstention',
                'suite': suite,
                'metric': 'zero_relevance_abstention_rate',
                'unit': 'rate',
                'direction': 'higher',
                'baseline': '0.0000',
                'target': '>=0.8000',
                'measured': _fmt_num(he.get('no_answer_abstention_rate')),
                'delta': _fmt_num(he.get('no_answer_abstention_rate')),
                'notes': f"alpha={conformal_result.get('target_alpha')} pipe={str(conformal_result.get('pipeline_hash', ''))[:12]}",
            },
            {
                'metric_id': f'{suite}:conformal:answerable_false_abstention_rate',
                'category': 'conformal_abstention',
                'suite': suite,
                'metric': 'answerable_false_abstention_rate',
                'unit': 'rate',
                'direction': 'lower',
                'baseline': '0.0000',
                'target': '<=0.0300',
                'measured': _fmt_num(he.get('answerable_false_abstention_rate')),
                'delta': _fmt_num(he.get('answerable_false_abstention_rate')),
                'notes': f"alpha={conformal_result.get('target_alpha')} pipe={str(conformal_result.get('pipeline_hash', ''))[:12]}",
            },
        ])

    rows: list[dict[str, str]] = []
    for spec in specs:
        row: dict[str, str] = {col: '' for col in header}
        for col in header:
            lower = col.lower()
            if col == track_column:
                row[col] = _sanitize_tsv_cell(spec['measured'])
            elif col in spec:
                row[col] = _sanitize_tsv_cell(spec[col])
            elif lower in ('benchmark', 'dataset', 'eval_set', 'slice'):
                row[col] = _sanitize_tsv_cell(spec['suite'])
            elif lower in ('metric_name', 'name'):
                row[col] = _sanitize_tsv_cell(spec['metric'])
            elif lower in ('group', 'domain', 'pillar', 'track'):
                row[col] = _sanitize_tsv_cell(spec['category'])
            elif lower.startswith('baseline') or lower.endswith('_baseline'):
                row[col] = _sanitize_tsv_cell(spec['baseline'])
            elif lower.endswith('_target') and track_column.replace('_measured', '_target') == col:
                row[col] = _sanitize_tsv_cell(spec['target'])
        rows.append(row)
    return header, rows


def render_ledger_tsv(header: Sequence[str], rows: Sequence[dict[str, str]]) -> str:
    """Serialize header and rows to deterministic LF-terminated TSV."""
    buf = io.StringIO()
    writer = csv.DictWriter(
        buf,
        fieldnames=list(header),
        delimiter='\t',
        lineterminator='\n',
        extrasaction='raise',
    )
    writer.writeheader()
    for row in rows:
        writer.writerow({col: _sanitize_tsv_cell(row.get(col, '')) for col in header})
    return buf.getvalue()


def render_markdown_report(report: dict[str, Any]) -> str:
    """Render deterministic Markdown QPP diagnostic report."""
    s = report['summary']
    lines = [
        '# Query Performance Prediction (QPP) & Depth-Savings Diagnostic Report',
        '',
        '## Paired Run Summary (Stage-1 vs Reranked)',
        '',
        f"- **Queries:** `{s['n_queries']}`",
        f"- **Stage-1 mean nDCG@10:** `{_fmt_num(s['stage1_mean_ndcg10'])}`",
        f"- **Reranked mean nDCG@10:** `{_fmt_num(s['reranked_mean_ndcg10'])}`",
        f"- **Mean delta nDCG@10:** `{s['mean_delta_ndcg10']:+.4f}`",
        f"- **Rerank helps (>= {report['help_threshold']:.2f}):** "
        f"`{s['rerank_helps_count']}/{s['n_queries']}` (`{s['rerank_helps_rate']:.1%}`)",
        f"- **Full rerank mean depth:** `{s['mean_full_rerank_depth']:.1f}`",
        f"- **Best single QPP feature:** `{s['best_feature'] or 'none'}`",
        '',
        '## Per-Query Feature Predictiveness',
        '',
        '| Feature | n | Kendall tau-b | p-value | Raw AUROC | Best AUROC | Direction | '
        'Max Savings (loss<=0.005) | Max Savings (loss<=0.010) |',
        '| --- | ---: | ---: | ---: | ---: | ---: | --- | ---: | ---: |',
    ]

    for fname in FEATURE_NAMES:
        fi = report['features'][fname]
        if not fi['present']:
            lines.append(f'| `{fname}` | 0 | — | — | — | — | absent | — | — |')
            continue
        lines.append(
            f"| `{fname}` | {fi['n']} | {_fmt_num(fi['kendall_tau_b']) or '—'} | "
            f"{_fmt_num(fi['kendall_p_value']) or '—'} | {_fmt_num(fi['auroc']) or '—'} | "
            f"{_fmt_num(fi['best_auroc']) or '—'} | {fi['skip_direction']} | "
            f"{fi['max_depth_savings_at_loss_0005']:.1f}% | "
            f"{fi['max_depth_savings_at_loss_0010']:.1f}% |"
        )

    lines.extend([
        '',
        '## Depth-Savings vs nDCG@10 Loss Curve',
        '',
        f"- **Oracle max depth savings:** "
        f"`{report['oracle']['max_depth_savings_at_loss_0005']:.1f}%` (loss <= 0.005), "
        f"`{report['oracle']['max_depth_savings_at_loss_0010']:.1f}%` (loss <= 0.010)",
        f"- **Random baseline max depth savings (seed={report['seed']}):** "
        f"`{report['random_baseline']['max_depth_savings_at_loss_0005']:.1f}%` (loss <= 0.005), "
        f"`{report['random_baseline']['max_depth_savings_at_loss_0010']:.1f}%` (loss <= 0.010)",
        '',
    ])

    best_feat = s.get('best_feature')
    best_curve = report['features'][best_feat]['curve'] if best_feat else []
    oracle_curve = report['oracle']['curve']
    rand_curve = report['random_baseline']['curve']

    if best_feat and best_curve:
        lines.extend([
            f'| Skip Rate | Depth Savings | `{best_feat}` nDCG Loss | Oracle nDCG Loss | Random nDCG Loss |',
            '| ---: | ---: | ---: | ---: | ---: |',
        ])
        for b_pt, o_pt, r_pt in zip(best_curve, oracle_curve, rand_curve):
            lines.append(
                f"| {b_pt['actual_skip_rate']:.0%} | {b_pt['depth_savings_pct']:.1f}% | "
                f"{b_pt['ndcg_loss']:+.4f} | {o_pt['ndcg_loss']:+.4f} | {r_pt['ndcg_loss']:+.4f} |"
            )

        best_auc = report['features'][best_feat]['best_auroc']
        if best_auc is not None and best_auc < 0.65:
            lines.extend([
                '',
                '> **Diagnostic caveat:** The strongest unsupervised QPP feature has '
                f'`best_auroc = {best_auc:.4f} < 0.65`. Consistent with dense/cross-encoder '
                'QPP literature, heuristic score-shape features should not be trusted blindly '
                'for aggressive reranker skipping without learned depth verification.',
            ])
    lines.append('')
    return '\n'.join(lines)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description='Evaluate QPP features against delta nDCG@10 and write speed-precision ledger rows.',
    )
    parser.add_argument('--input', help='Single paired JSONL file (Stage-1 vs reranked).')
    parser.add_argument('--stage1', help='Stage-1 run file (JSONL or scripts/eval report.json).')
    parser.add_argument('--reranked', help='Reranked run file (JSONL or scripts/eval report.json).')
    parser.add_argument('--set', dest='set_name', help='Evaluation set name when reading report.json.')
    parser.add_argument('--stage1-system', help='Stage-1 system key in report.json.')
    parser.add_argument('--reranked-system', help='Reranked system key in report.json.')
    parser.add_argument('--signals', help='Optional companion per-query QPP signals JSONL.')
    parser.add_argument(
        '--help-threshold',
        type=float,
        default=DEFAULT_HELP_THRESHOLD,
        help='Minimum delta nDCG@10 defining "rerank helps" (default: 0.01).',
    )
    parser.add_argument(
        '--default-depth',
        type=int,
        default=DEFAULT_RERANK_DEPTH,
        help='Default full rerank depth when omitted per query (default: 50).',
    )
    parser.add_argument(
        '--random-trials',
        type=int,
        default=DEFAULT_RANDOM_TRIALS,
        help='Number of deterministic random baseline trials (default: 200).',
    )
    parser.add_argument('--seed', type=int, default=DEFAULT_SEED, help='Deterministic RNG seed (default: 42).')
    parser.add_argument('--suite', default='default', help='Suite/benchmark identifier for ledger rows.')
    parser.add_argument(
        '--ledger-template',
        help='Optional existing ledger TSV whose exact column header will be matched.',
    )
    parser.add_argument(
        '--track-column',
        default=DEFAULT_TRACK_COLUMN,
        help=f'Ledger column to populate with measured values (default: {DEFAULT_TRACK_COLUMN}).',
    )
    parser.add_argument(
        '--conformal-json',
        help='Optional conformal_floor.py calibration.json to include abstention rows in the ledger.',
    )
    parser.add_argument('--out-dir', help='Directory to write qpp_report.json, qpp_report.md, ledger_rows.tsv.')
    parser.add_argument('--json-out', help='Path to write JSON diagnostic output.')
    parser.add_argument('--report-out', help='Path to write Markdown diagnostic report.')
    parser.add_argument('--ledger-out', help='Path to write campaign ledger TSV rows.')
    return parser


def main(argv: Sequence[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)

    if bool(args.input) == bool(args.stage1 or args.reranked):
        print('error: supply either --input <paired.jsonl> OR both --stage1 and --reranked', file=sys.stderr)
        return 1
    if (args.stage1 and not args.reranked) or (args.reranked and not args.stage1):
        print('error: --stage1 and --reranked must be provided together', file=sys.stderr)
        return 1

    try:
        if args.input:
            records = load_paired_jsonl(args.input, default_depth=args.default_depth)
        else:
            records = load_separate_runs(
                args.stage1,
                args.reranked,
                set_name=args.set_name,
                stage1_system=args.stage1_system,
                reranked_system=args.reranked_system,
                signals_path=args.signals,
                default_depth=args.default_depth,
            )
        report = analyze_qpp(
            records,
            help_threshold=args.help_threshold,
            random_trials=args.random_trials,
            seed=args.seed,
        )
        conformal_result = (
            json.loads(pathlib.Path(args.conformal_json).read_text(encoding='utf-8'))
            if args.conformal_json
            else None
        )
        header, rows = build_ledger_rows(
            report,
            template_path=args.ledger_template,
            track_column=args.track_column,
            suite=args.suite,
            conformal_result=conformal_result,
        )
        tsv_text = render_ledger_tsv(header, rows)
        report_md = render_markdown_report(report)
    except (ValueError, OSError) as err:
        print(f'error: {err}', file=sys.stderr)
        return 1

    out_dir = pathlib.Path(args.out_dir) if args.out_dir else None
    if out_dir is not None:
        out_dir.mkdir(parents=True, exist_ok=True)
        (out_dir / 'qpp_report.json').write_text(
            json.dumps(report, indent=2, allow_nan=False) + '\n',
            encoding='utf-8',
        )
        (out_dir / 'qpp_report.md').write_text(report_md, encoding='utf-8')
        (out_dir / 'ledger_rows.tsv').write_text(tsv_text, encoding='utf-8')

    if args.json_out:
        p = pathlib.Path(args.json_out)
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(json.dumps(report, indent=2, allow_nan=False) + '\n', encoding='utf-8')
    if args.report_out:
        p = pathlib.Path(args.report_out)
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(report_md, encoding='utf-8')
    if args.ledger_out:
        p = pathlib.Path(args.ledger_out)
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(tsv_text, encoding='utf-8')

    if not any((out_dir, args.json_out, args.report_out, args.ledger_out)):
        print(json.dumps(report, indent=2, allow_nan=False))
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
