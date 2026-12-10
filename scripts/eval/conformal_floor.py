#!/usr/bin/env python3
"""Finite-sample conformal & Learn-Then-Test (LTT) calibration for zero-relevance abstention.

Fits ``abstention_logit_floor`` from text reranker scores with finite-sample
false-positive-rate (FPR) guarantees on no-answer queries, using Python stdlib only.
Historical runs with visual CARZ signals can still be analyzed. They produce a
calibration report without a deployable configuration fragment.

Primary JSONL input schema (one JSON object per line)::

    {
      "query_id": "q-001",
      "split": "cal",
      "answerable": false,
      "top1_margin": -2.45,
      "top1_carz": null,
      "n_returned": 50,
      "pipeline": {
        "reranker": "Qwen/Qwen3-Reranker-4B",
        "instruction_sha": "a1b2c3d4e5f6",
        "top_k": 50,
        "embedder": "google/embeddinggemma-2"
      }
    }

Field semantics:
  - ``query_id``: non-empty string identifying the query.
  - ``split``: partition label. Calibration splits: ``cal``, ``calibration``,
    ``train``, ``dev``, ``working``. Held-out evaluation splits: ``eval``,
    ``heldout``, ``held_out``, ``test``, ``val``, ``validation``.
  - ``answerable``: boolean (``false`` for zero-relevance / no-answer queries).
  - ``top1_margin``: finite float (highest raw reranker score in
    ``rerank_score_space``) or ``null`` when no candidate was scored by a reranker.
  - ``top1_carz``: legacy visual evidence for historical runs. Omit or use
    ``null`` for text-only calibration.
  - ``n_returned``: non-negative integer count of returned items prior to abstention.
  - ``pipeline``: object with required keys ``reranker``, ``instruction_sha``,
    ``top_k``, and ``embedder``. All records must share one canonical SHA-256
    ``pipeline_hash``; mixed hashes are refused because conformal and LTT
    guarantees break under distribution/pipeline drift.
  - Score-scale fingerprint (``SCORE_SCALE_PIPELINE_KEYS``, in ``pipeline``):
    every server/plugin knob that changes the reranker score distribution the
    floors are fitted on -- ``reranker_quant`` (RERANKER_QUANT), ``reranker_attn`` (RERANKER_ATTN),
    ``reranker_compile`` (RERANKER_COMPILE), ``reranker_funnel``
    (RERANKER_FUNNEL), the VLM (``mm_reranker``, ``mm_instruction_sha``,
    ``mm_image_max_edge``), ``mm_weak_caption_image_only``
    (MM_WEAK_CAPTION_IMAGE_ONLY x the per-request opt-in), aspect verification
    (``mm_aspect_verify``: MM_ASPECT_VERIFY x the per-request ``aspect_verify``
    opt-in, plus ``mm_aspect_top_k``, ``mm_aspect_image_edge``,
    ``mm_aspect_lambda``, ``mm_aspect_theta``, ``mm_aspect_instruction_sha``),
    ``modality_calibration`` (modality centering), ``rerank_multimodal_scale`` /
    ``rerank_multimodal_bias`` (the VLM bridge) and ``rerank_score_space``.
    Values are JSON scalars; ``null`` states that a knob does not apply (e.g.
    no VLM). The CLI refuses a calibration whose
    records do not state all of them (``unpinned_score_scale``), so a
    calibration fitted before a knob existed cannot be reused silently; pass
    ``--allow-unpinned-score-scale`` only for legacy research inputs (the
    artifact is then stamped ``score_scale_pinned: false``).

Also includes a reader (``load_eval_run_records``) for existing ``scripts/eval``
run outputs (``report.json`` or run directory with optional ``candidate.json``,
``per_query_signals.jsonl`` / ``responses.jsonl``, and ``qrels.tsv``).
"""
import argparse
from bisect import bisect_right
from dataclasses import dataclass, field
from fractions import Fraction
import hashlib
import json
import math
import pathlib
import random
import sys
from typing import Any, Sequence

# Plugin schema bounds from plugins/newsroom-retrieve/quivr-plugin.yaml.
LOGIT_FLOOR_MIN = -30.0
LOGIT_FLOOR_MAX = 30.0
CARZ_FLOOR_MIN = 0.0
CARZ_FLOOR_MAX = 20.0
MIN_KEEP_MIN = 0
MIN_KEEP_MAX = 400
DEFAULT_CARZ_FLOOR = 4.2

DEFAULT_ALPHAS = (0.05, 0.1, 0.2)
DEFAULT_TARGET_ALPHA = 0.1
DEFAULT_DELTA = 0.1
DEFAULT_FWER_METHOD = 'holm'

# Fixed, data-independent candidate grids for LTT (never peek at calibration labels).
DEFAULT_LOGIT_GRID = (-3.0, -2.0, -1.0, -0.5, 0.0, 0.5, 1.0, 2.0, 3.0)
DEFAULT_CARZ_GRID = (3.5, 4.2, 5.0, 6.0)

REQUIRED_PIPELINE_KEYS = ('reranker', 'instruction_sha', 'top_k', 'embedder')
# Every knob that changes the score distribution the floors are fitted on (Rule 10). They live in
# PipelineSpec.extra, so they are part of pipeline_hash, and a calibration that does not state them is
# refused by the CLI (and by calibrate(require_score_scale=True)).
SCORE_SCALE_PIPELINE_KEYS = (
    'reranker_quant',               # RERANKER_QUANT
    'reranker_attn',                # RERANKER_ATTN
    'reranker_compile',             # RERANKER_COMPILE
    'reranker_funnel',              # RERANKER_FUNNEL
    'mm_reranker',                  # MM_RERANKER_MODEL (+ revision): the VLM itself
    'mm_instruction_sha',           # rerank_multimodal_instruction sent to the VLM
    'mm_image_max_edge',            # MM_IMAGE_MAX_EDGE / max_image_edge
    'mm_weak_caption_image_only',   # MM_WEAK_CAPTION_IMAGE_ONLY ceiling x per-request opt-in
    'mm_aspect_verify',             # MM_ASPECT_VERIFY ceiling x per-request aspect_verify
    'mm_aspect_top_k',              # MM_ASPECT_TOP_K
    'mm_aspect_image_edge',         # MM_ASPECT_IMAGE_EDGE
    'mm_aspect_lambda',             # MM_ASPECT_LAMBDA
    'mm_aspect_theta',              # MM_ASPECT_THETA
    'mm_aspect_instruction_sha',    # MM_ASPECT_INSTRUCTION
    'modality_calibration',         # per-modality centering of dense scores
    'rerank_multimodal_scale',      # VLM -> text affine bridge
    'rerank_multimodal_bias',
    'rerank_score_space',           # logit | probability
)
CAL_SPLITS = frozenset({'cal', 'calibration', 'train', 'dev', 'working'})
EVAL_SPLITS = frozenset({'eval', 'heldout', 'held_out', 'test', 'val', 'validation'})


class CalibrationRefusal(ValueError):
    """Raised when finite-sample risk control cannot be certified."""

    def __init__(self, code: str, message: str, details: dict[str, Any] | None = None):
        super().__init__(message)
        self.code = code
        self.details = details or {}

    def to_dict(self) -> dict[str, Any]:
        return {
            'refused': True,
            'refusal_code': self.code,
            'refusal_reason': str(self),
            'details': self.details,
        }


def _is_finite_number(value: Any) -> bool:
    return type(value) in (int, float) and math.isfinite(value)


def _is_score_scale_value(value: Any) -> bool:
    # Any JSON int is exact (and hashes exactly); math.isfinite would overflow on a huge one.
    if value is None or type(value) in (str, bool, int):
        return True
    return type(value) is float and math.isfinite(value)


def _validate_alpha(alpha: float) -> Fraction:
    if not _is_finite_number(alpha) or not (0.0 < float(alpha) < 1.0):
        raise ValueError(f'alpha must be finite and in (0, 1); got {alpha!r}')
    return Fraction(str(float(alpha)))


def _validate_delta(delta: float) -> float:
    if not _is_finite_number(delta) or not (0.0 < float(delta) < 1.0):
        raise ValueError(f'delta must be finite and in (0, 1); got {delta!r}')
    return float(delta)


@dataclass(frozen=True)
class PipelineSpec:
    """Canonical pipeline identity pinned to every calibration artifact."""

    reranker: str
    instruction_sha: str
    top_k: int
    embedder: str
    extra: dict[str, Any] = field(default_factory=dict)

    def __post_init__(self):
        for name in ('reranker', 'instruction_sha', 'embedder'):
            val = getattr(self, name)
            if not isinstance(val, str) or not val.strip():
                raise ValueError(f'pipeline.{name} must be a non-empty string')
        if type(self.top_k) is not int or self.top_k < 1:
            raise ValueError(f'pipeline.top_k must be a positive integer; got {self.top_k!r}')
        if not isinstance(self.extra, dict):
            raise ValueError('pipeline.extra must be a dict')
        for key in SCORE_SCALE_PIPELINE_KEYS:
            if key in self.extra and not _is_score_scale_value(self.extra[key]):
                raise ValueError(
                    f'pipeline.{key} must be a string, boolean, finite number or null; '
                    f'got {self.extra[key]!r}'
                )

    def missing_score_scale_keys(self) -> list[str]:
        """Score-scale knobs this pipeline does not state (empty when fully fingerprinted)."""
        return [key for key in SCORE_SCALE_PIPELINE_KEYS if key not in self.extra]

    def require_score_scale(self) -> None:
        """Refuse a pipeline whose score-scale fingerprint is incomplete (a possibly stale calibration)."""
        missing = self.missing_score_scale_keys()
        if missing:
            raise CalibrationRefusal(
                'unpinned_score_scale',
                'refusing calibration: pipeline does not state the score-scale knobs '
                f'{", ".join(missing)}; a calibration fitted without them may be stale for the deployed '
                'score distribution (state null for a knob that does not apply)',
                details={'missing_score_scale_keys': missing},
            )

    @classmethod
    def from_dict(cls, raw: Any) -> 'PipelineSpec':
        if not isinstance(raw, dict):
            raise ValueError('pipeline must be a JSON object')
        missing = [k for k in REQUIRED_PIPELINE_KEYS if k not in raw]
        if missing:
            raise ValueError(f'pipeline missing required keys: {", ".join(missing)}')
        extra = {k: v for k, v in raw.items() if k not in REQUIRED_PIPELINE_KEYS}
        return cls(
            reranker=raw['reranker'],
            instruction_sha=raw['instruction_sha'],
            top_k=raw['top_k'],
            embedder=raw['embedder'],
            extra=extra,
        )

    def to_canonical_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            'reranker': self.reranker,
            'instruction_sha': self.instruction_sha,
            'top_k': self.top_k,
            'embedder': self.embedder,
        }
        for key in sorted(self.extra):
            out[key] = self.extra[key]
        return out

    def pipeline_hash(self) -> str:
        payload = json.dumps(
            self.to_canonical_dict(),
            sort_keys=True,
            separators=(',', ':'),
            ensure_ascii=True,
        ).encode('utf-8')
        return hashlib.sha256(payload).hexdigest()


@dataclass(frozen=True)
class QueryRecord:
    """One query observation for abstention calibration or held-out evaluation."""

    query_id: str
    split: str
    answerable: bool
    top1_margin: float | None
    top1_carz: float | None
    n_returned: int
    pipeline: PipelineSpec
    pipeline_hash: str = ''

    def __post_init__(self):
        if not isinstance(self.query_id, str) or not self.query_id.strip():
            raise ValueError('query_id must be a non-empty string')
        if not isinstance(self.split, str) or not self.split.strip():
            raise ValueError('split must be a non-empty string')
        if type(self.answerable) is not bool:
            raise ValueError(f'answerable must be a boolean; got {self.answerable!r}')
        if self.top1_margin is not None and not _is_finite_number(self.top1_margin):
            raise ValueError(f'top1_margin must be a finite number or null; got {self.top1_margin!r}')
        if self.top1_carz is not None and not _is_finite_number(self.top1_carz):
            raise ValueError(f'top1_carz must be a finite number or null; got {self.top1_carz!r}')
        if type(self.n_returned) is not int or self.n_returned < 0:
            raise ValueError(f'n_returned must be a non-negative integer; got {self.n_returned!r}')
        if not isinstance(self.pipeline, PipelineSpec):
            raise ValueError('pipeline must be a PipelineSpec')
        computed = self.pipeline.pipeline_hash()
        if not self.pipeline_hash:
            object.__setattr__(self, 'pipeline_hash', computed)
        elif self.pipeline_hash != computed:
            raise ValueError(
                f'pipeline_hash mismatch for query {self.query_id!r}: '
                f'got {self.pipeline_hash}, expected {computed}'
            )

    @classmethod
    def from_dict(cls, raw: Any, *, line_number: int | None = None) -> 'QueryRecord':
        loc = f' at line {line_number}' if line_number is not None else ''
        if not isinstance(raw, dict):
            raise ValueError(f'record{loc} must be a JSON object')
        required = ('query_id', 'split', 'answerable', 'n_returned', 'pipeline')
        missing = [k for k in required if k not in raw]
        if missing:
            raise ValueError(f'record{loc} missing required keys: {", ".join(missing)}')
        top1_margin = raw.get('top1_margin')
        top1_carz = raw.get('top1_carz')
        pipeline = PipelineSpec.from_dict(raw['pipeline'])
        return cls(
            query_id=raw['query_id'],
            split=raw['split'],
            answerable=raw['answerable'],
            top1_margin=float(top1_margin) if top1_margin is not None else None,
            top1_carz=float(top1_carz) if top1_carz is not None else None,
            n_returned=raw['n_returned'],
            pipeline=pipeline,
            pipeline_hash=raw.get('pipeline_hash', ''),
        )


def pin_pipeline_hash(records: Sequence[QueryRecord]) -> tuple[str, PipelineSpec]:
    """Verify every record shares one pipeline hash; refuse if mixed."""
    if not records:
        raise ValueError('cannot pin pipeline hash on empty record set')
    by_hash: dict[str, PipelineSpec] = {}
    counts: dict[str, int] = {}
    for rec in records:
        by_hash.setdefault(rec.pipeline_hash, rec.pipeline)
        counts[rec.pipeline_hash] = counts.get(rec.pipeline_hash, 0) + 1
    if len(by_hash) > 1:
        specs = [spec.to_canonical_dict() for spec in by_hash.values()]
        all_keys = sorted({k for spec in specs for k in spec})
        differing_keys = [
            k for k in all_keys if len({json.dumps(s.get(k), sort_keys=True) for s in specs}) > 1
        ]
        summary = ', '.join(f'{h[:12]}({counts[h]})' for h in sorted(by_hash))
        raise CalibrationRefusal(
            'mixed_pipeline_hash',
            f'refusing calibration across {len(by_hash)} distinct pipeline hashes '
            f'[{summary}]; differing fields: {", ".join(differing_keys) or "unknown"}',
            details={
                'distinct_hashes': sorted(by_hash),
                'counts': {h: counts[h] for h in sorted(counts)},
                'differing_fields': differing_keys,
            },
        )
    pinned_hash, pinned_spec = next(iter(by_hash.items()))
    return pinned_hash, pinned_spec


def load_jsonl_records(path: str | pathlib.Path) -> list[QueryRecord]:
    """Read primary conformal calibration JSONL records."""
    file_path = pathlib.Path(path)
    records: list[QueryRecord] = []
    seen_ids: set[str] = set()
    for lineno, line in enumerate(file_path.read_text(encoding='utf-8').splitlines(), start=1):
        stripped = line.strip()
        if not stripped:
            continue
        try:
            obj = json.loads(stripped)
        except json.JSONDecodeError as exc:
            raise ValueError(f'{file_path}:{lineno}: invalid JSON: {exc}') from exc
        rec = QueryRecord.from_dict(obj, line_number=lineno)
        if rec.query_id in seen_ids:
            raise ValueError(f'{file_path}:{lineno}: duplicate query_id {rec.query_id!r}')
        seen_ids.add(rec.query_id)
        records.append(rec)
    if not records:
        raise ValueError(f'{file_path}: no JSONL records found')
    return records


def _parse_qrels_answerable(qrels_path: pathlib.Path) -> dict[str, bool]:
    """Infer answerable status per query from a TREC/BEIR qrels TSV file."""
    answerable: dict[str, bool] = {}
    for line in qrels_path.read_text(encoding='utf-8').splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        parts = stripped.split('\t') if '\t' in stripped else stripped.split()
        if len(parts) < 3:
            continue
        if parts[0].lower() in ('query-id', 'query_id', 'qid'):
            continue
        qid = parts[0]
        score_str = parts[2] if len(parts) == 3 else parts[3]
        try:
            grade = float(score_str)
        except ValueError:
            continue
        answerable[qid] = answerable.get(qid, False) or (grade > 0)
    return answerable


def _extract_top_signals_from_entry(entry: dict[str, Any]) -> tuple[float | None, float | None, int]:
    """Extract (top1_margin, top1_carz, n_returned) from a signal or /v0/search response entry."""
    if 'top1_margin' in entry or 'n_returned' in entry:
        margin = entry.get('top1_margin')
        carz = entry.get('top1_carz')
        n_ret = entry.get('n_returned')
        if n_ret is None and isinstance(entry.get('items'), list):
            n_ret = len(entry['items'])
        if n_ret is None:
            n_ret = 1 if margin is not None else 0
        if type(n_ret) is not int or n_ret < 0:
            raise ValueError(f'n_returned must be a non-negative integer; got {n_ret!r}')
        return (
            float(margin) if margin is not None else None,
            float(carz) if carz is not None else None,
            n_ret,
        )
    items = entry.get('items')
    if isinstance(items, list):
        n_ret = len(items)
        if not items:
            return None, None, 0
        margins = []
        carz_vals = []
        for item in items:
            if not isinstance(item, dict):
                continue
            for key in ('rerank_score', 'rerank_margin', 'logit_margin', 'score'):
                val = item.get(key)
                if _is_finite_number(val):
                    margins.append(float(val))
                    break
            for ckey in ('carz', 'carz_z', 'visual_carz'):
                cval = item.get(ckey)
                if _is_finite_number(cval):
                    carz_vals.append(float(cval))
                    break
        return (
            max(margins) if margins else None,
            max(carz_vals) if carz_vals else None,
            n_ret,
        )
    raise ValueError(f'entry for query {entry.get("query_id")!r} lacks top1_margin or items')


def _infer_pipeline_from_eval_run(
    report: dict[str, Any],
    system_entry: dict[str, Any],
    candidate_payload: dict[str, Any] | None,
    pipeline_override: dict[str, Any] | None,
) -> PipelineSpec:
    """Assemble a PipelineSpec from scripts/eval run artifacts and optional overrides."""
    merged: dict[str, Any] = {}
    cand = (candidate_payload or {}).get('candidate') or {}
    if isinstance(cand, dict):
        if cand.get('rerank_model'):
            merged['reranker'] = cand['rerank_model']
        if cand.get('rerank_top_k') is not None:
            merged['top_k'] = cand['rerank_top_k']
        if cand.get('embedder'):
            merged['embedder'] = cand['embedder']
    if candidate_payload and candidate_payload.get('embedder') and 'embedder' not in merged:
        merged['embedder'] = candidate_payload['embedder']

    reranker_info = system_entry.get('reranker')
    if isinstance(reranker_info, dict):
        if reranker_info.get('model') and 'reranker' not in merged:
            merged['reranker'] = reranker_info['model']
        if reranker_info.get('k') is not None and 'top_k' not in merged:
            merged['top_k'] = reranker_info['k']
        if reranker_info.get('instruction_sha'):
            merged['instruction_sha'] = reranker_info['instruction_sha']
    if system_entry.get('scored_limit') is not None and 'top_k' not in merged:
        merged['top_k'] = system_entry['scored_limit']

    run_meta = report.get('run') if isinstance(report.get('run'), dict) else {}
    if isinstance(run_meta, dict):
        if run_meta.get('embedder') and 'embedder' not in merged:
            merged['embedder'] = run_meta['embedder']
        if run_meta.get('instruction_sha') and 'instruction_sha' not in merged:
            merged['instruction_sha'] = run_meta['instruction_sha']

    if isinstance(system_entry.get('pipeline'), dict):
        merged.update(system_entry['pipeline'])
    if pipeline_override:
        # A null override means "keep the artifact's value", except for a score-scale knob, where
        # null is the explicit "does not apply" fingerprint value.
        merged.update({k: v for k, v in pipeline_override.items()
                       if v is not None or k in SCORE_SCALE_PIPELINE_KEYS})

    missing = [k for k in REQUIRED_PIPELINE_KEYS if k not in merged]
    if missing:
        raise ValueError(
            f'eval-run metadata missing required pipeline fields ({", ".join(missing)}); '
            'pass --pipeline JSON or supply complete pipeline fields in the run artifact'
        )
    return PipelineSpec.from_dict(merged)


def load_eval_run_records(
    path: str | pathlib.Path,
    *,
    set_name: str | None = None,
    system_name: str | None = None,
    split: str = 'cal',
    signals_path: str | pathlib.Path | None = None,
    qrels_path: str | pathlib.Path | None = None,
    pipeline_override: dict[str, Any] | None = None,
) -> list[QueryRecord]:
    """Read conformal calibration records from a scripts/eval run.py output.

    Accepts either a ``report.json`` file or a run directory containing
    ``report.json`` (plus optional ``candidate.json`` from ``pareto_sweep.py``,
    companion ``per_query_signals.jsonl`` / ``responses.jsonl``, and
    ``qrels.tsv``).
    """
    target = pathlib.Path(path)
    if target.is_dir():
        report_path = target / 'report.json'
        run_dir = target
    else:
        report_path = target
        run_dir = target.parent

    if not report_path.is_file():
        raise ValueError(f'eval-run report.json not found at {report_path}')
    report = json.loads(report_path.read_text(encoding='utf-8'))
    sets = report.get('sets')
    if not isinstance(sets, dict) or not sets:
        raise ValueError(f'{report_path}: missing non-empty "sets" mapping')

    if set_name is None:
        if len(sets) == 1:
            set_name = next(iter(sets))
        else:
            raise ValueError(f'multiple sets in {report_path}; specify --set from: {", ".join(sorted(sets))}')
    if set_name not in sets:
        raise ValueError(f'unknown set {set_name!r}; available: {", ".join(sorted(sets))}')

    systems = sets[set_name].get('systems')
    if not isinstance(systems, dict) or not systems:
        raise ValueError(f'{report_path}: set {set_name!r} has no systems')

    if system_name is None:
        if len(systems) == 1:
            system_name = next(iter(systems))
        else:
            raise ValueError(
                f'multiple systems in set {set_name!r}; specify --system from: {", ".join(sorted(systems))}'
            )
    if system_name not in systems:
        raise ValueError(f'unknown system {system_name!r}; available: {", ".join(sorted(systems))}')

    sys_entry = systems[system_name]
    candidate_payload = None
    cand_file = run_dir / 'candidate.json'
    if cand_file.is_file():
        candidate_payload = json.loads(cand_file.read_text(encoding='utf-8'))

    pipeline = _infer_pipeline_from_eval_run(report, sys_entry, candidate_payload, pipeline_override)

    answerable_map: dict[str, bool] = {}
    resolved_qrels = pathlib.Path(qrels_path) if qrels_path else (run_dir / 'qrels.tsv')
    if resolved_qrels.is_file():
        answerable_map = _parse_qrels_answerable(resolved_qrels)

    # Locate per-query score signals: explicit --signals, embedded per_query_signals,
    # companion JSONL in run_dir, or per_query maps in report.json.
    raw_entries: list[dict[str, Any]] = []
    companion = pathlib.Path(signals_path) if signals_path else None
    if companion is None:
        for name in ('per_query_signals.jsonl', 'responses.jsonl'):
            probe = run_dir / name
            if probe.is_file():
                companion = probe
                break

    if companion is not None:
        for lineno, line in enumerate(companion.read_text(encoding='utf-8').splitlines(), start=1):
            stripped = line.strip()
            if not stripped:
                continue
            obj = json.loads(stripped)
            if not isinstance(obj, dict):
                raise ValueError(f'{companion}:{lineno}: expected JSON object')
            raw_entries.append(obj)
    elif isinstance(sys_entry.get('per_query_signals'), list):
        raw_entries = list(sys_entry['per_query_signals'])
    elif isinstance(sys_entry.get('per_query_signals'), dict):
        for qid, val in sorted(sys_entry['per_query_signals'].items()):
            entry = dict(val) if isinstance(val, dict) else {'top1_margin': val}
            entry.setdefault('query_id', qid)
            raw_entries.append(entry)
    elif isinstance(sys_entry.get('per_query'), dict) and 'top1_margin' in sys_entry['per_query']:
        pq = sys_entry['per_query']
        margins = pq['top1_margin']
        carzs = pq.get('top1_carz', {})
        n_rets = pq.get('n_returned', {})
        ans = pq.get('answerable', {})
        for qid in sorted(margins):
            raw_entries.append({
                'query_id': qid,
                'top1_margin': margins[qid],
                'top1_carz': carzs.get(qid),
                'n_returned': n_rets.get(qid, 1 if margins[qid] is not None else 0),
                'answerable': ans.get(qid),
            })
    else:
        raise ValueError(
            f'{report_path} (set={set_name!r}, system={system_name!r}) does not contain per-query '
            'top-1 score signals; supply --signals <per_query_signals.jsonl|responses.jsonl> '
            'or embed per_query_signals in the system report'
        )

    records: list[QueryRecord] = []
    for entry in raw_entries:
        qid = entry.get('query_id') or entry.get('qid') or entry.get('_id')
        if not qid:
            raise ValueError('signal entry missing query_id')
        entry_split = entry.get('split') or split
        ans_val = entry.get('answerable')
        if ans_val is None:
            if qid in answerable_map:
                ans_val = answerable_map[qid]
            else:
                raise ValueError(
                    f'query {qid!r} missing answerable flag and not found in qrels'
                )
        elif type(ans_val) is not bool:
            raise ValueError(f'query {qid!r} answerable must be a boolean; got {ans_val!r}')
        margin, carz, n_ret = _extract_top_signals_from_entry(entry)
        entry_pipeline = (
            PipelineSpec.from_dict(entry['pipeline'])
            if isinstance(entry.get('pipeline'), dict)
            else pipeline
        )
        records.append(QueryRecord(
            query_id=str(qid),
            split=str(entry_split),
            answerable=ans_val,
            top1_margin=margin,
            top1_carz=carz,
            n_returned=n_ret,
            pipeline=entry_pipeline,
        ))
    if not records:
        raise ValueError(f'no query records extracted from eval run {path}')
    return records


def load_records(
    path: str | pathlib.Path,
    *,
    input_format: str = 'auto',
    set_name: str | None = None,
    system_name: str | None = None,
    split: str = 'cal',
    signals_path: str | pathlib.Path | None = None,
    qrels_path: str | pathlib.Path | None = None,
    pipeline_override: dict[str, Any] | None = None,
) -> list[QueryRecord]:
    """Load calibration records from JSONL or an existing scripts/eval run output."""
    target = pathlib.Path(path)
    if input_format == 'auto':
        if target.is_dir() or target.suffix.lower() == '.json':
            fmt = 'eval-run'
        else:
            fmt = 'jsonl'
    else:
        fmt = input_format

    if fmt == 'jsonl':
        return load_jsonl_records(target)
    if fmt == 'eval-run':
        return load_eval_run_records(
            target,
            set_name=set_name,
            system_name=system_name,
            split=split,
            signals_path=signals_path,
            qrels_path=qrels_path,
            pipeline_override=pipeline_override,
        )
    raise ValueError(f'unknown input_format {input_format!r}; expected auto, jsonl, or eval-run')


def partition_splits(
    records: Sequence[QueryRecord],
    *,
    auto_split_ratio: float | None = None,
    seed: int = 42,
) -> tuple[list[QueryRecord], list[QueryRecord]]:
    """Split records into (calibration, heldout) partitions.

    When explicit calibration and held-out split names exist, respects them with
    zero leakage. If ``auto_split_ratio`` is provided, deterministically
    stratifies by ``answerable`` using ``seed``.
    """
    if auto_split_ratio is not None:
        if not _is_finite_number(auto_split_ratio) or not (0.0 < float(auto_split_ratio) < 1.0):
            raise ValueError('auto_split_ratio must be in (0, 1)')
        rng = random.Random(seed)
        cal: list[QueryRecord] = []
        heldout: list[QueryRecord] = []
        for answerable_flag in (False, True):
            bucket = sorted(
                (r for r in records if r.answerable is answerable_flag),
                key=lambda r: r.query_id,
            )
            rng.shuffle(bucket)
            cut = int(round(len(bucket) * float(auto_split_ratio)))
            if bucket and len(bucket) >= 2:
                cut = max(1, min(len(bucket) - 1, cut))
            cal.extend(bucket[:cut])
            heldout.extend(bucket[cut:])
        return cal, heldout

    cal = []
    heldout = []
    unknown = set()
    for rec in records:
        norm = rec.split.strip().lower()
        if norm in CAL_SPLITS:
            cal.append(rec)
        elif norm in EVAL_SPLITS:
            heldout.append(rec)
        else:
            unknown.add(rec.split)
    if unknown:
        raise ValueError(
            f'unrecognized split labels: {", ".join(sorted(unknown))}; '
            f'expected calibration ({", ".join(sorted(CAL_SPLITS))}) or '
            f'held-out ({", ".join(sorted(EVAL_SPLITS))}) or pass --auto-split-ratio'
        )
    if not cal:
        raise ValueError('no calibration records found in input splits')
    return cal, heldout


def query_returns_items(
    record: QueryRecord,
    logit_floor: float,
    carz_floor: float,
) -> bool:
    """Evaluate the text abstention floor and the visual veto in historical runs."""
    if record.n_returned == 0:
        return False
    if record.top1_margin is None:
        return True
    if record.top1_margin >= logit_floor:
        return True
    if record.top1_carz is not None and record.top1_carz >= carz_floor:
        return True
    return False


def evaluate_thresholds(
    records: Sequence[QueryRecord],
    logit_floor: float,
    carz_floor: float,
) -> dict[str, Any]:
    """Compute empirical no-answer FPR, abstention rate, and answerable false-abstention."""
    no_ans = [r for r in records if not r.answerable]
    ans = [r for r in records if r.answerable]
    no_ans_fp = sum(1 for r in no_ans if query_returns_items(r, logit_floor, carz_floor))
    ans_fa = sum(1 for r in ans if not query_returns_items(r, logit_floor, carz_floor))
    no_ans_fpr = no_ans_fp / len(no_ans) if no_ans else None
    ans_fa_rate = ans_fa / len(ans) if ans else None
    return {
        'n_total': len(records),
        'n_no_answer': len(no_ans),
        'n_answerable': len(ans),
        'no_answer_fp': no_ans_fp,
        'no_answer_fpr': no_ans_fpr,
        'no_answer_abstention_rate': (1.0 - no_ans_fpr) if no_ans_fpr is not None else None,
        'answerable_false_abstention': ans_fa,
        'answerable_false_abstention_rate': ans_fa_rate,
        'answerable_retained_rate': (1.0 - ans_fa_rate) if ans_fa_rate is not None else None,
    }


def min_conformal_samples(alpha: float) -> int:
    """Minimum no-answer calibration queries required: ceil(1 / alpha) - 1."""
    frac = _validate_alpha(alpha)
    return math.ceil(Fraction(1, 1) / frac) - 1


def conformal_order_index(n: int, alpha: float) -> int:
    """1-indexed order statistic k = ceil((n + 1) * (1 - alpha)) using exact rationals."""
    if type(n) is not int or n < 0:
        raise ValueError(f'n must be a non-negative integer; got {n!r}')
    frac = _validate_alpha(alpha)
    return math.ceil(Fraction(n + 1, 1) * (Fraction(1, 1) - frac))


def _effective_no_answer_logit_score(record: QueryRecord) -> float:
    if record.n_returned == 0:
        return -math.inf
    if record.top1_margin is None:
        return math.inf
    return float(record.top1_margin)


def fit_split_conformal(
    no_answer_records: Sequence[QueryRecord],
    alpha: float,
    *,
    carz_floor: float = DEFAULT_CARZ_FLOOR,
) -> dict[str, Any]:
    """Fit the split-conformal no-answer threshold at miscoverage level alpha.

    Takes tau as the ceil((n + 1)(1 - alpha))-th order statistic of no-answer
    top-1 scores. Emits a tie-safe floor ``nextafter(tau, +inf)`` so that
    non-strict engine comparisons (``score >= floor``) are equivalent to strict
    ``score > tau``, preserving ``P(FP | no-answer) <= alpha`` even under ties.
    """
    _validate_alpha(alpha)
    n = len(no_answer_records)
    min_n = min_conformal_samples(alpha)
    if n < min_n:
        return {
            'feasible': False,
            'alpha': float(alpha),
            'n_cal_no_answer': n,
            'min_required_n': min_n,
            'refusal_code': 'insufficient_samples',
            'refusal_reason': (
                f'insufficient no-answer calibration queries for alpha={alpha}: '
                f'n={n} < ceil(1/{alpha})-1={min_n}'
            ),
        }

    scores = sorted(_effective_no_answer_logit_score(r) for r in no_answer_records)
    k = conformal_order_index(n, alpha)
    tau = scores[k - 1]
    has_ties_at_tau = scores.count(tau) > 1

    if math.isinf(tau) and tau > 0:
        return {
            'feasible': False,
            'alpha': float(alpha),
            'n_cal_no_answer': n,
            'min_required_n': min_n,
            'order_index': k,
            'refusal_code': 'out_of_plugin_bounds',
            'refusal_reason': (
                'too many unscored no-answer calibration queries (top1_margin is null '
                f'with n_returned > 0) to achieve FPR <= {alpha} with a logit floor'
            ),
        }

    clamped = False
    if math.isinf(tau) and tau < 0:
        logit_floor = LOGIT_FLOOR_MIN
        clamped = True
    else:
        strict_floor = math.nextafter(tau, math.inf)
        if strict_floor > LOGIT_FLOOR_MAX:
            return {
                'feasible': False,
                'alpha': float(alpha),
                'n_cal_no_answer': n,
                'min_required_n': min_n,
                'order_index': k,
                'order_statistic': tau,
                'refusal_code': 'out_of_plugin_bounds',
                'refusal_reason': (
                    f'fitted split-conformal floor {strict_floor!r} exceeds '
                    f'newsroom.retrieve max abstention_logit_floor ({LOGIT_FLOOR_MAX})'
                ),
            }
        if strict_floor < LOGIT_FLOOR_MIN:
            logit_floor = LOGIT_FLOOR_MIN
            clamped = True
        else:
            logit_floor = strict_floor

    has_visual_carz = any(r.top1_carz is not None for r in no_answer_records)
    return {
        'feasible': True,
        'alpha': float(alpha),
        'n_cal_no_answer': n,
        'min_required_n': min_n,
        'order_index': k,
        'order_statistic': None if math.isinf(tau) else tau,
        'abstention_logit_floor': logit_floor,
        'abstention_carz_floor': float(carz_floor),
        'has_ties_at_tau': has_ties_at_tau,
        'clamped_to_plugin_bounds': clamped,
        'has_visual_carz_in_cal': has_visual_carz,
        'theoretical_fpr_upper_bound': float((n + 1 - k) / (n + 1)),
    }


def binomial_cdf(k: int, n: int, p: float) -> float:
    """Exact P(Binomial(n, p) <= k) computed stably in log-space (stdlib only)."""
    if type(n) is not int or n < 0:
        raise ValueError(f'n must be a non-negative integer; got {n!r}')
    if type(k) is not int:
        raise ValueError(f'k must be an integer; got {k!r}')
    if not _is_finite_number(p) or not (0.0 <= float(p) <= 1.0):
        raise ValueError(f'p must be in [0, 1]; got {p!r}')
    return _binomial_cdf(k, n, float(p))


def _binomial_cdf(k: int, n: int, p: float) -> float:
    if k < 0:
        return 0.0
    if k >= n:
        return 1.0
    if p == 0.0:
        return 1.0
    if p == 1.0:
        return 0.0

    log_p = math.log(p)
    log_q = math.log1p(-p)

    # Term j=0 is C(n, 0) * p^0 * q^n. Each next log term follows from the
    # previous one in O(1): log C(n, j+1) - log C(n, j) = log(n-j) - log(j+1).
    log_terms = [n * log_q]
    lt = n * log_q
    for j in range(k):
        lt += math.log(n - j) - math.log(j + 1) + log_p - log_q
        log_terms.append(lt)
    max_log = max(log_terms)
    total = math.exp(max_log) * sum(math.exp(term - max_log) for term in log_terms)
    return min(1.0, max(0.0, total))


def clopper_pearson_upper(k: int, n: int, delta: float) -> float:
    """Exact one-sided (1 - delta) Clopper-Pearson upper confidence bound for p.

    Returns the largest U in [0, 1] such that P(Binomial(n, U) <= k) >= delta.
    Equivalently: U <= alpha  <=>  P(Binomial(n, alpha) <= k) <= delta.
    """
    delta = _validate_delta(delta)
    if type(n) is not int or n < 0:
        raise ValueError(f'n must be a non-negative integer; got {n!r}')
    if type(k) is not int or not (0 <= k <= n):
        raise ValueError(f'k must be an integer in [0, n]; got k={k!r}, n={n!r}')
    if n == 0 or k == n:
        return 1.0
    if k == 0:
        return 1.0 - (delta ** (1.0 / n))

    lo = k / n
    hi = 1.0
    for _ in range(70):
        mid = 0.5 * (lo + hi)
        if _binomial_cdf(k, n, mid) > delta:
            lo = mid
        else:
            hi = mid
    return hi


def fwer_reject(
    p_values: Sequence[float],
    delta: float,
    *,
    method: str = DEFAULT_FWER_METHOD,
) -> tuple[list[bool], list[float]]:
    """Return (rejected_mask, effective_alpha_thresholds) at FWER <= delta."""
    delta = _validate_delta(delta)
    m = len(p_values)
    if m == 0:
        return [], []
    if method == 'bonferroni':
        threshold = delta / m
        return [p <= threshold for p in p_values], [threshold] * m
    if method == 'holm':
        order = sorted(range(m), key=lambda i: (p_values[i], i))
        rejected = [False] * m
        thresholds = [delta / m] * m
        stop_rank = m
        for rank, idx in enumerate(order):
            thresh = delta / (m - rank)
            thresholds[idx] = thresh
            if p_values[idx] <= thresh:
                rejected[idx] = True
            else:
                stop_rank = rank
                break
        if stop_rank < m:
            stop_thresh = delta / (m - stop_rank)
            for rank in range(stop_rank, m):
                thresholds[order[rank]] = stop_thresh
        return rejected, thresholds
    if method == 'fixed_sequence':
        rejected = [False] * m
        thresholds = [delta] * m
        for idx, p_val in enumerate(p_values):
            if p_val <= delta:
                rejected[idx] = True
            else:
                break
        return rejected, thresholds
    raise ValueError(f'unknown fwer_method {method!r}; choose holm, bonferroni, or fixed_sequence')


def _validate_grid(values: Sequence[float], *, low: float, high: float, label: str) -> tuple[float, ...]:
    if not values:
        raise ValueError(f'{label} must be non-empty')
    cleaned = []
    for val in values:
        if not _is_finite_number(val) or not (low <= float(val) <= high):
            raise ValueError(f'{label} value {val!r} out of plugin bounds [{low}, {high}]')
        cleaned.append(float(val))
    # Sort descending so fixed_sequence tests most conservative thresholds first.
    return tuple(sorted(set(cleaned), reverse=True))


def _grid_return_counts(
    records: Sequence[QueryRecord],
    logit_grid: Sequence[float],
    carz_grid: Sequence[float],
) -> list[list[int]]:
    """Count ``query_returns_items`` per grid cell with binned suffix sums.

    ``logit_grid`` and ``carz_grid`` are sorted descending (most conservative
    first). A record with a scored margin ``m`` returns items at logit index
    ``i`` iff ``logit_grid[i] <= m``; carz follows the same rule. Binning every
    record once by the first grid index where its condition holds, then taking a
    2D prefix sum, yields all cells in O(N log |L| + |L| * |C|).
    """
    n_logit = len(logit_grid)
    n_carz = len(carz_grid)
    asc_logit = list(reversed(logit_grid))
    asc_carz = list(reversed(carz_grid))

    logit_hist = [0] * n_logit
    carz_hist = [0] * n_carz
    joint_hist = [[0] * n_carz for _ in range(n_logit)]
    always_returns = 0

    for record in records:
        if record.n_returned == 0:
            continue
        margin = record.top1_margin
        if margin is None:
            always_returns += 1
            continue

        # First logit index whose floor is <= margin; n_logit means never.
        logit_idx = n_logit - bisect_right(asc_logit, margin)
        if logit_idx < n_logit:
            logit_hist[logit_idx] += 1

        carz = record.top1_carz
        if carz is None:
            continue
        carz_idx = n_carz - bisect_right(asc_carz, carz)
        if carz_idx < n_carz:
            carz_hist[carz_idx] += 1
        if logit_idx < n_logit and carz_idx < n_carz:
            joint_hist[logit_idx][carz_idx] += 1

    logit_cumulative = [0] * n_logit
    running = 0
    for idx in range(n_logit):
        running += logit_hist[idx]
        logit_cumulative[idx] = running

    carz_cumulative = [0] * n_carz
    running = 0
    for idx in range(n_carz):
        running += carz_hist[idx]
        carz_cumulative[idx] = running

    # 2D prefix sum of joint counts: records whose logit and carz indices are
    # both at most (i, j), i.e. both conditions hold at that cell.
    joint_prefix = [[0] * n_carz for _ in range(n_logit)]
    for i in range(n_logit):
        row_running = 0
        for j in range(n_carz):
            row_running += joint_hist[i][j]
            joint_prefix[i][j] = row_running + (joint_prefix[i - 1][j] if i else 0)

    return [
        [
            always_returns + logit_cumulative[i] + carz_cumulative[j] - joint_prefix[i][j]
            for j in range(n_carz)
        ]
        for i in range(n_logit)
    ]


def fit_ltt_grid(
    cal_records: Sequence[QueryRecord],
    *,
    alpha: float = DEFAULT_TARGET_ALPHA,
    delta: float = DEFAULT_DELTA,
    logit_grid: Sequence[float] | None = None,
    carz_grid: Sequence[float] | None = None,
    fwer_method: str = DEFAULT_FWER_METHOD,
) -> dict[str, Any]:
    """Learn-Then-Test (LTT) joint grid search over (abstention_logit_floor, abstention_carz_floor).

    Controls P(R(lambda_hat) > alpha) <= delta via exact binomial tail /
    Clopper-Pearson p-values with FWER control across the candidate grid, then
    picks the certified point minimizing answerable false-abstention.
    """
    _validate_alpha(alpha)
    delta = _validate_delta(delta)

    no_ans_cal = [r for r in cal_records if not r.answerable]
    ans_cal = [r for r in cal_records if r.answerable]
    n0 = len(no_ans_cal)
    min_n = min_conformal_samples(alpha)
    if n0 < min_n:
        return {
            'feasible': False,
            'alpha': float(alpha),
            'delta': delta,
            'fwer_method': fwer_method,
            'n_cal_no_answer': n0,
            'n_cal_answerable': len(ans_cal),
            'min_required_n': min_n,
            'refusal_code': 'insufficient_samples',
            'refusal_reason': (
                f'insufficient no-answer calibration queries for LTT at alpha={alpha}: '
                f'n={n0} < ceil(1/{alpha})-1={min_n}'
            ),
        }

    has_carz = any(r.top1_carz is not None for r in cal_records)
    l_grid = _validate_grid(
        DEFAULT_LOGIT_GRID if logit_grid is None else logit_grid,
        low=LOGIT_FLOOR_MIN,
        high=LOGIT_FLOOR_MAX,
        label='logit_grid',
    )
    if carz_grid is None:
        c_grid = _validate_grid(
            DEFAULT_CARZ_GRID if has_carz else (DEFAULT_CARZ_FLOOR,),
            low=CARZ_FLOOR_MIN,
            high=CARZ_FLOOR_MAX,
            label='carz_grid',
        )
    else:
        c_grid = _validate_grid(carz_grid, low=CARZ_FLOOR_MIN, high=CARZ_FLOOR_MAX, label='carz_grid')

    # Ordered most conservative -> least conservative for fixed_sequence compatibility.
    no_ans_returns = _grid_return_counts(no_ans_cal, l_grid, c_grid)
    ans_returns = _grid_return_counts(ans_cal, l_grid, c_grid)
    # fp_k repeats across grid cells; memoize its bounds by fp_k (n0 and alpha/delta fixed).
    cdf_by_fp: dict[int, float] = {}
    cp_marginal_by_fp: dict[int, float] = {}
    candidates: list[dict[str, Any]] = []
    for i, lf in enumerate(l_grid):
        for j, cf in enumerate(c_grid):
            fp_k = no_ans_returns[i][j]
            fa_k = len(ans_cal) - ans_returns[i][j]
            if fp_k not in cdf_by_fp:
                cdf_by_fp[fp_k] = binomial_cdf(fp_k, n0, float(alpha))
            if fp_k not in cp_marginal_by_fp:
                cp_marginal_by_fp[fp_k] = clopper_pearson_upper(fp_k, n0, delta)
            candidates.append({
                'abstention_logit_floor': lf,
                'abstention_carz_floor': cf,
                'cal_no_answer_fp': fp_k,
                'cal_no_answer_fpr': fp_k / n0,
                'cal_answerable_fa': fa_k,
                'cal_answerable_fa_rate': (fa_k / len(ans_cal)) if ans_cal else None,
                'binomial_p_value': cdf_by_fp[fp_k],
                'clopper_pearson_ucb_marginal': cp_marginal_by_fp[fp_k],
            })

    m = len(candidates)
    p_values = [c['binomial_p_value'] for c in candidates]
    rejected, eff_deltas = fwer_reject(p_values, delta, method=fwer_method)
    fwer_delta = delta if fwer_method == 'fixed_sequence' else (delta / m)

    feasible_points: list[dict[str, Any]] = []
    cp_fwer_by_key: dict[tuple[int, float], float] = {}
    for cand, ok, eff_d in zip(candidates, rejected, eff_deltas):
        fp_k = cand['cal_no_answer_fp']
        fwer_key = (fp_k, eff_d)
        if fwer_key not in cp_fwer_by_key:
            cp_fwer_by_key[fwer_key] = clopper_pearson_upper(fp_k, n0, eff_d)
        cand['fwer_alpha_threshold'] = eff_d
        cand['clopper_pearson_ucb_fwer'] = cp_fwer_by_key[fwer_key]
        cand['certified'] = ok
        if ok:
            feasible_points.append(cand)

    if not feasible_points:
        min_p = min(p_values)
        return {
            'feasible': False,
            'alpha': float(alpha),
            'delta': delta,
            'fwer_method': fwer_method,
            'n_cal_no_answer': n0,
            'n_cal_answerable': len(ans_cal),
            'grid_size': m,
            'logit_grid': list(l_grid),
            'carz_grid': list(c_grid),
            'min_p_value': min_p,
            'fwer_threshold_min': delta if fwer_method == 'fixed_sequence' else (delta / m),
            'refusal_code': 'infeasible_ltt_grid',
            'refusal_reason': (
                f'no (logit_floor, carz_floor) point in {m}-point grid passed '
                f'{fwer_method} FWER control at alpha={alpha}, delta={delta} '
                f'(min binomial p={min_p:.6g}, threshold={fwer_delta:.6g}, n_no_answer={n0})'
            ),
        }

    def _selection_key(point: dict[str, Any]):
        fa_rate = point['cal_answerable_fa_rate']
        # Every point in feasible_points is already FWER-certified for FPR <= alpha.
        # Minimize calibration answerable false-abstention first, then break ties
        # toward lower (less aggressive) certified floors to protect unseen answerable recall.
        return (
            0.0 if fa_rate is None else fa_rate,
            point['cal_no_answer_fpr'],
            point['binomial_p_value'],
            point['abstention_logit_floor'],
            point['abstention_carz_floor'],
        )

    feasible_points.sort(key=_selection_key)
    selected = feasible_points[0]
    return {
        'feasible': True,
        'alpha': float(alpha),
        'delta': delta,
        'fwer_method': fwer_method,
        'n_cal_no_answer': n0,
        'n_cal_answerable': len(ans_cal),
        'grid_size': m,
        'feasible_count': len(feasible_points),
        'logit_grid': list(l_grid),
        'carz_grid': list(c_grid),
        'selected': selected,
        'top_feasible': feasible_points[:5],
    }


def build_newsroom_config_fragment(
    logit_floor: float,
    *,
    min_keep: int = 0,
) -> dict[str, Any]:
    """Build a pure newsroom.retrieve configuration fragment matching quivr-plugin.yaml."""
    if not _is_finite_number(logit_floor) or not (LOGIT_FLOOR_MIN <= float(logit_floor) <= LOGIT_FLOOR_MAX):
        raise ValueError(f'abstention_logit_floor must be in [{LOGIT_FLOOR_MIN}, {LOGIT_FLOOR_MAX}]')
    if type(min_keep) is not int or not (MIN_KEEP_MIN <= min_keep <= MIN_KEEP_MAX):
        raise ValueError(f'relevance_cutoff_min_keep must be an integer in [{MIN_KEEP_MIN}, {MIN_KEEP_MAX}]')
    return {
        'abstention_logit_floor': float(logit_floor),
        'relevance_cutoff_min_keep': min_keep,
    }


def calibrate(
    records: Sequence[QueryRecord],
    *,
    alphas: Sequence[float] = DEFAULT_ALPHAS,
    target_alpha: float = DEFAULT_TARGET_ALPHA,
    delta: float = DEFAULT_DELTA,
    method: str = 'ltt',
    fwer_method: str = DEFAULT_FWER_METHOD,
    logit_grid: Sequence[float] | None = None,
    carz_grid: Sequence[float] | None = None,
    auto_split_ratio: float | None = None,
    seed: int = 42,
    require_score_scale: bool = False,
) -> dict[str, Any]:
    """Run full calibration (pipeline pinning, split-conformal sweep, LTT grid, held-out eval).

    With ``require_score_scale`` (the CLI default), a pipeline that does not state every
    ``SCORE_SCALE_PIPELINE_KEYS`` knob is refused (``unpinned_score_scale``). Either way the result
    records ``score_scale_pinned`` and the missing keys.
    """
    if method not in ('ltt', 'split_conformal'):
        raise ValueError(f'method must be "ltt" or "split_conformal"; got {method!r}')

    pinned_hash, pinned_spec = pin_pipeline_hash(records)
    if require_score_scale:
        pinned_spec.require_score_scale()
    missing_score_scale = pinned_spec.missing_score_scale_keys()
    cal_records, heldout_records = partition_splits(
        records,
        auto_split_ratio=auto_split_ratio,
        seed=seed,
    )
    no_ans_cal = [r for r in cal_records if not r.answerable]
    ans_cal = [r for r in cal_records if r.answerable]

    alpha_list = sorted({float(a) for a in (*alphas, target_alpha)})
    split_conformal_results: dict[str, Any] = {}
    for alpha in alpha_list:
        sc = fit_split_conformal(no_ans_cal, alpha, carz_floor=DEFAULT_CARZ_FLOOR)
        if sc['feasible']:
            sc['cal_metrics'] = evaluate_thresholds(
                cal_records, sc['abstention_logit_floor'], sc['abstention_carz_floor'],
            )
            if heldout_records:
                sc['heldout_metrics'] = evaluate_thresholds(
                    heldout_records, sc['abstention_logit_floor'], sc['abstention_carz_floor'],
                )
        split_conformal_results[str(alpha)] = sc

    ltt_result = fit_ltt_grid(
        cal_records,
        alpha=target_alpha,
        delta=delta,
        logit_grid=logit_grid,
        carz_grid=carz_grid,
        fwer_method=fwer_method,
    )
    if ltt_result['feasible']:
        sel = ltt_result['selected']
        ltt_result['cal_metrics'] = evaluate_thresholds(
            cal_records, sel['abstention_logit_floor'], sel['abstention_carz_floor'],
        )
        if heldout_records:
            ltt_result['heldout_metrics'] = evaluate_thresholds(
                heldout_records, sel['abstention_logit_floor'], sel['abstention_carz_floor'],
            )

    selected_source = ltt_result if method == 'ltt' else split_conformal_results[str(float(target_alpha))]
    result: dict[str, Any] = {
        'schema_version': 1,
        'pipeline_hash': pinned_hash,
        'pipeline': pinned_spec.to_canonical_dict(),
        'score_scale_pinned': not missing_score_scale,
        'missing_score_scale_keys': missing_score_scale,
        'method': method,
        'target_alpha': float(target_alpha),
        'delta': float(delta),
        'splits': {
            'calibration': {
                'n_total': len(cal_records),
                'n_no_answer': len(no_ans_cal),
                'n_answerable': len(ans_cal),
            },
            'heldout': {
                'n_total': len(heldout_records),
                'n_no_answer': sum(1 for r in heldout_records if not r.answerable),
                'n_answerable': sum(1 for r in heldout_records if r.answerable),
            },
        },
        'split_conformal': split_conformal_results,
        'ltt': ltt_result,
    }

    if not selected_source['feasible']:
        result['feasible'] = False
        result['refusal_code'] = selected_source['refusal_code']
        result['refusal_reason'] = selected_source['refusal_reason']
        result['newsroom_config'] = None
        result['heldout_evaluation'] = None
        return result

    if method == 'ltt':
        sel = ltt_result['selected']
        lf, cf = sel['abstention_logit_floor'], sel['abstention_carz_floor']
    else:
        lf = selected_source['abstention_logit_floor']
        cf = selected_source['abstention_carz_floor']

    result['feasible'] = True
    result['newsroom_config'] = (
        None if any(record.top1_carz is not None for record in records)
        else build_newsroom_config_fragment(lf)
    )
    result['heldout_evaluation'] = (
        evaluate_thresholds(heldout_records, lf, cf) if heldout_records else None
    )
    return result


def _fmt(val: float | None, digits: int = 4) -> str:
    if val is None:
        return '—'
    return f'{val:.{digits}f}'


def render_markdown_report(result: dict[str, Any]) -> str:
    """Render a deterministic Markdown calibration report."""
    pipe = result['pipeline']
    splits = result['splits']
    lines = [
        '# Conformal & LTT Zero-Relevance Abstention Calibration Report',
        '',
        '## Pinned Pipeline Identity',
        '',
        f"- **Pipeline SHA-256:** `{result['pipeline_hash']}`",
        f"- **Reranker:** `{pipe['reranker']}`",
        f"- **Instruction SHA:** `{pipe['instruction_sha']}`",
        f"- **Top-K:** `{pipe['top_k']}`",
        f"- **Embedder:** `{pipe['embedder']}`",
    ]
    for key in SCORE_SCALE_PIPELINE_KEYS:
        if key in pipe:
            lines.append(f"- **{key}:** `{json.dumps(pipe[key])}`")
    lines.extend([
        '',
        '> **Drift guardrail:** Finite-sample guarantees require exchangeability under this exact '
        'pipeline hash. Recalibrate whenever the reranker model, instruction prompt, top-K, '
        'embedder, or any score-scale knob changes.',
        '',
    ])
    missing = result.get('missing_score_scale_keys') or []
    if missing:
        lines.extend([
            '> **Unpinned score scale:** this calibration does not state '
            + ', '.join(f'`{key}`' for key in missing)
            + '; it cannot prove it matches the deployed score distribution. Do not deploy its floors.',
            '',
        ])
    lines.extend([
        '## Dataset Splits',
        '',
        '| Split | Total | No-Answer | Answerable |',
        '| --- | ---: | ---: | ---: |',
        f"| Calibration | {splits['calibration']['n_total']} | "
        f"{splits['calibration']['n_no_answer']} | {splits['calibration']['n_answerable']} |",
        f"| Held-Out | {splits['heldout']['n_total']} | "
        f"{splits['heldout']['n_no_answer']} | {splits['heldout']['n_answerable']} |",
        '',
        '## Split-Conformal No-Answer Gate',
        '',
        '| alpha | Status | n0 | k | Order Stat tau | Logit Floor | Held-Out No-Ans FPR | '
        'Held-Out Abstention | Held-Out Ans False-Abst |',
        '| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |',
    ])

    for alpha_key in sorted(result['split_conformal'], key=float):
        sc = result['split_conformal'][alpha_key]
        if not sc['feasible']:
            lines.append(
                f"| {alpha_key} | REFUSED (`{sc['refusal_code']}`) | {sc['n_cal_no_answer']} | "
                f"— | — | — | — | — | — |"
            )
            continue
        hm = sc.get('heldout_metrics') or {}
        lines.append(
            f"| {alpha_key} | certified | {sc['n_cal_no_answer']} | {sc['order_index']} | "
            f"{_fmt(sc.get('order_statistic'))} | {_fmt(sc['abstention_logit_floor'])} | "
            f"{_fmt(hm.get('no_answer_fpr'))} | {_fmt(hm.get('no_answer_abstention_rate'))} | "
            f"{_fmt(hm.get('answerable_false_abstention_rate'))} |"
        )

    ltt = result['ltt']
    lines.extend([
        '',
        '## Learn-Then-Test (LTT) Joint Grid (`abstention_logit_floor`, `abstention_carz_floor`)',
        '',
        f"- **Target alpha:** `{ltt['alpha']}` | **Confidence (1 - delta):** `{1.0 - ltt['delta']:.3f}` "
        f"| **FWER control:** `{ltt['fwer_method']}`",
    ])

    if not ltt['feasible']:
        lines.append(f"- **Status:** REFUSED (`{ltt['refusal_code']}`): {ltt['refusal_reason']}")
    else:
        sel = ltt['selected']
        hm = ltt.get('heldout_metrics') or {}
        lines.extend([
            f"- **Status:** certified ({ltt['feasible_count']}/{ltt['grid_size']} grid points feasible)",
            f"- **Selected thresholds:** `abstention_logit_floor = {sel['abstention_logit_floor']:.6g}`, "
            f"`abstention_carz_floor = {sel['abstention_carz_floor']:.6g}`",
            f"- **Calibration exact binomial p-value:** `{sel['binomial_p_value']:.6g}` "
            f"(Clopper-Pearson FWER UCB: `{sel['clopper_pearson_ucb_fwer']:.4f}`)",
            f"- **Calibration empirical FPR / Ans False-Abst:** "
            f"`{_fmt(sel['cal_no_answer_fpr'])}` / `{_fmt(sel['cal_answerable_fa_rate'])}`",
            f"- **Held-out empirical No-Answer FPR:** `{_fmt(hm.get('no_answer_fpr'))}` "
            f"(Abstention rate: `{_fmt(hm.get('no_answer_abstention_rate'))}`)",
            f"- **Held-out empirical Answerable False-Abstention:** "
            f"`{_fmt(hm.get('answerable_false_abstention_rate'))}`",
        ])

    lines.extend(['', '## Selected `newsroom.retrieve` Configuration Fragment', ''])
    if result['newsroom_config'] is not None:
        lines.extend([
            f"Method: `{result['method']}` at `alpha = {result['target_alpha']}`.",
            '',
            '```json',
            json.dumps(result['newsroom_config'], indent=2),
            '```',
        ])
    elif result['feasible']:
        lines.append('Historical visual CARZ calibration is available for analysis only.')
    else:
        lines.append(
            f"**REFUSED (`{result['refusal_code']}`):** {result['refusal_reason']}"
        )
    lines.append('')
    return '\n'.join(lines)


def _parse_float_csv(raw: str) -> list[float]:
    parts = [p.strip() for p in raw.split(',') if p.strip()]
    if not parts:
        raise ValueError('expected at least one numeric value')
    return [float(p) for p in parts]


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description='Fit split-conformal and LTT zero-relevance abstention thresholds.',
    )
    parser.add_argument('--input', required=True, help='Input JSONL file or scripts/eval run.py output.')
    parser.add_argument(
        '--input-format',
        choices=('auto', 'jsonl', 'eval-run'),
        default='auto',
        help='Input format (default: auto).',
    )
    parser.add_argument('--set', dest='set_name', help='Evaluation set name when reading report.json.')
    parser.add_argument('--system', dest='system_name', help='System name when reading report.json.')
    parser.add_argument('--split', default='cal', help='Default split label for eval-run inputs.')
    parser.add_argument('--signals', help='Companion per-query signals/responses JSONL for eval-run inputs.')
    parser.add_argument('--qrels', help='Optional qrels TSV to infer answerable labels for eval-run inputs.')
    parser.add_argument('--pipeline', help='Optional JSON object overriding pipeline metadata for eval-run inputs.')
    parser.add_argument(
        '--alphas',
        default='0.05,0.1,0.2',
        help='Comma-separated split-conformal alpha levels (default: 0.05,0.1,0.2).',
    )
    parser.add_argument(
        '--target-alpha',
        type=float,
        default=DEFAULT_TARGET_ALPHA,
        help='Primary alpha for LTT and selected config fragment (default: 0.1).',
    )
    parser.add_argument(
        '--delta',
        type=float,
        default=DEFAULT_DELTA,
        help='LTT confidence failure probability delta (default: 0.1 for 90% confidence).',
    )
    parser.add_argument(
        '--method',
        choices=('ltt', 'split_conformal'),
        default='ltt',
        help='Method whose thresholds populate the newsroom config fragment (default: ltt).',
    )
    parser.add_argument(
        '--fwer-method',
        choices=('holm', 'bonferroni', 'fixed_sequence'),
        default=DEFAULT_FWER_METHOD,
        help='FWER control procedure for LTT joint grid (default: holm).',
    )
    parser.add_argument('--logit-grid', help='Comma-separated logit floor candidates for LTT.')
    parser.add_argument('--carz-grid', help='Comma-separated CARZ floor candidates for LTT.')
    parser.add_argument(
        '--auto-split-ratio',
        type=float,
        help='Optional stratified calibration fraction in (0, 1) when input lacks split separation.',
    )
    parser.add_argument('--seed', type=int, default=42, help='Deterministic RNG seed (default: 42).')
    parser.add_argument(
        '--allow-unpinned-score-scale',
        action='store_true',
        help='Calibrate records whose pipeline does not state every score-scale knob '
             f'({", ".join(SCORE_SCALE_PIPELINE_KEYS)}). Legacy research inputs only: the artifact is '
             'stamped score_scale_pinned=false. By default such a calibration is refused (exit 2).',
    )
    parser.add_argument('--out-dir', help='Directory to write newsroom_config.json, calibration.json, report.md.')
    parser.add_argument('--config-out', help='Path to write pure newsroom.retrieve JSON config fragment.')
    parser.add_argument('--report-out', help='Path to write Markdown calibration report.')
    parser.add_argument('--json-out', help='Path to write full calibration JSON artifact.')
    return parser


def main(argv: Sequence[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)

    try:
        pipeline_override = json.loads(args.pipeline) if args.pipeline else None
        alphas = _parse_float_csv(args.alphas)
        logit_grid = _parse_float_csv(args.logit_grid) if args.logit_grid else None
        carz_grid = _parse_float_csv(args.carz_grid) if args.carz_grid else None
        records = load_records(
            args.input,
            input_format=args.input_format,
            set_name=args.set_name,
            system_name=args.system_name,
            split=args.split,
            signals_path=args.signals,
            qrels_path=args.qrels,
            pipeline_override=pipeline_override,
        )
        result = calibrate(
            records,
            alphas=alphas,
            target_alpha=args.target_alpha,
            delta=args.delta,
            method=args.method,
            fwer_method=args.fwer_method,
            logit_grid=logit_grid,
            carz_grid=carz_grid,
            auto_split_ratio=args.auto_split_ratio,
            seed=args.seed,
            require_score_scale=not args.allow_unpinned_score_scale,
        )
    except CalibrationRefusal as refusal:
        print(json.dumps(refusal.to_dict(), indent=2, allow_nan=False), file=sys.stderr)
        return 2
    except (ValueError, OSError) as err:
        print(f'error: {err}', file=sys.stderr)
        return 1

    report_md = render_markdown_report(result)

    out_dir = pathlib.Path(args.out_dir) if args.out_dir else None
    config_out = pathlib.Path(args.config_out) if args.config_out else None
    config_paths = []
    if out_dir is not None:
        out_dir.mkdir(parents=True, exist_ok=True)
        (out_dir / 'calibration.json').write_text(
            json.dumps(result, indent=2, allow_nan=False) + '\n',
            encoding='utf-8',
        )
        (out_dir / 'report.md').write_text(report_md, encoding='utf-8')
        config_paths.append(out_dir / 'newsroom_config.json')

    if args.json_out:
        path = pathlib.Path(args.json_out)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(result, indent=2, allow_nan=False) + '\n', encoding='utf-8')
    if args.report_out:
        path = pathlib.Path(args.report_out)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(report_md, encoding='utf-8')
    if config_out is not None:
        config_paths.append(config_out)
    newsroom_config = result['newsroom_config']
    for path in config_paths:
        if newsroom_config is None:
            path.unlink(missing_ok=True)
        else:
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(json.dumps(newsroom_config, indent=2, allow_nan=False) + '\n', encoding='utf-8')

    if not any((out_dir, args.json_out, args.report_out, args.config_out)):
        print(json.dumps(result, indent=2, allow_nan=False))

    if not result['feasible']:
        print(
            f"refused ({result['refusal_code']}): {result['refusal_reason']}",
            file=sys.stderr,
        )
        return 2
    if config_out is not None and newsroom_config is None:
        print(
            f'error: no deployable newsroom configuration for {config_out}. '
            'Use text-only calibration data or omit --config-out to generate a report.',
            file=sys.stderr,
        )
        return 2
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
