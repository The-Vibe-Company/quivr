"""Local meaning checks over the core's stored Part and query vectors."""
from __future__ import annotations

from dataclasses import dataclass
import math
from typing import Any

from quivr_plugin import Decision, Evaluation, TerminalError, match, no_match, not_ready

_NUMBER_TYPES = frozenset((float, int))


def _unit(vector: Any) -> list[float] | None:
    if not isinstance(vector, list) or not vector:
        return None
    types = set(map(type, vector))
    if not types.issubset(_NUMBER_TYPES):
        if any(isinstance(value, bool) or not isinstance(value, (int, float)) for value in vector):
            return None
    try:
        values = vector if types == {float} else list(map(float, vector))
    except (OverflowError, ValueError):
        return None
    norm_sq = math.sumprod(values, values)
    if 0.0 < norm_sq < math.inf and math.isfinite(norm_sq):
        inv_norm = 1.0 / math.sqrt(norm_sq)
        return [value * inv_norm for value in values]
    # Zero, overflow or underflow needs the scale fallback; NaN/Inf never match.
    if not math.isfinite(sum(values)) and not all(map(math.isfinite, values)):
        return None
    scale = max(map(abs, values))
    if scale == 0.0:
        return None
    inv_scale = 1.0 / scale
    if math.isfinite(inv_scale) and inv_scale != 0.0:
        scaled = [value * inv_scale for value in values]
    else:
        scaled = [value / scale for value in values]
    norm = math.sqrt(math.sumprod(scaled, scaled))
    inv_norm = 1.0 / norm
    return [value * inv_norm for value in scaled]


@dataclass(frozen=True)
class PreparedVectors:
    """Pre-normalized article segment vectors grouped by dimension, built once per request."""

    space: str
    ready: bool
    by_dim: dict[int, list[tuple[list[float], str, str]]]


def prepare(record: dict[str, Any]) -> PreparedVectors:
    """Normalize every valid segment vector of record once so all evaluations reuse them."""
    space = record.get("vector_space_id")
    ready = record.get("vectors_ready") is True and isinstance(space, str) and bool(space)
    by_dim: dict[int, list[tuple[list[float], str, str]]] = {}
    if not ready:
        return PreparedVectors(space=space if isinstance(space, str) else "", ready=False, by_dim=by_dim)
    for part in record.get("parts", []):
        part_key = part["key"]
        for segment in part.get("vectors") or ():
            vector = _unit(segment.get("vector"))
            if vector is None:
                continue
            by_dim.setdefault(len(vector), []).append((vector, part_key, segment["segment_id"]))
    return PreparedVectors(space=space, ready=True, by_dim=by_dim)


def _query_vector_fields(evaluation: Evaluation) -> tuple[str | None, Any]:
    qv = getattr(evaluation, "query_vector", None)
    if qv is None:
        return None, None
    if isinstance(qv, dict):
        return qv.get("vector_space_id"), qv.get("vector")
    return getattr(qv, "vector_space_id", None), getattr(qv, "vector", None)


def _best_segment(prepared: PreparedVectors, query_vector: list[float]) -> tuple[float, str, str] | None:
    """The (similarity, part key, segment ID) of the segment closest to a unit query vector, if any share its dimensions."""
    best: tuple[float, str, str] | None = None
    for vector, part_key, segment_id in prepared.by_dim.get(len(query_vector)) or ():
        similarity = math.sumprod(query_vector, vector)
        if similarity > 1.0:
            similarity = 1.0
        elif similarity < -1.0:
            similarity = -1.0
        if best is None or similarity > best[0]:
            best = (similarity, part_key, segment_id)
    return best


def max_cosine(prepared: PreparedVectors, evaluation: Evaluation) -> float | None:
    """The best cosine similarity between the evaluation's query vector and the article's segments.

    None when the comparison is not possible (vectors not ready, another vector space, an invalid vector or other
    dimensions): a caller using it as a gate then lets the pair through.
    """
    query_space, raw_query_vector = _query_vector_fields(evaluation)
    query_vector = _unit(raw_query_vector)
    if not prepared.ready or query_space != prepared.space or query_vector is None:
        return None
    best = _best_segment(prepared, query_vector)
    return None if best is None else best[0]


def decide(
    record: dict[str, Any],
    evaluation: Evaluation,
    configuration: dict[str, Any],
    *,
    prepared: PreparedVectors | None = None,
) -> Decision:
    if prepared is None:
        prepared = prepare(record)
    query_space, raw_query_vector = _query_vector_fields(evaluation)
    if not prepared.ready or query_space != prepared.space:
        return not_ready(evaluation, "Waiting for article and query vectors in the same vector space.")
    query_vector = _unit(raw_query_vector)
    if query_vector is None:
        return not_ready(evaluation, "Waiting for a valid query vector.")
    best = _best_segment(prepared, query_vector)
    if best is None:
        return not_ready(evaluation, "Waiting for valid article vectors with the query's dimensions.")
    similarity, part_key, segment_id = best
    space = prepared.space
    threshold = evaluation.configuration.get("threshold", configuration.get("vectors", {}).get("thresholds", {}).get(space))
    if threshold is None:
        raise TerminalError("vector_threshold_required", f"Set vectors.thresholds[{space!r}] on the alerts plugin "
                            "or threshold on this Subscription; cosine thresholds must be calibrated for the vector space.")
    threshold = float(threshold)
    if similarity < threshold:
        return no_match(evaluation, f"Best vector similarity {similarity:.4f} is below the threshold {threshold:.4f}.")
    details = {"kind": evaluation.expression["kind"], "meaning_check": "vectors", "similarity": round(similarity, 6),
               "threshold": threshold, "vector_space_id": space, "segment_id": segment_id}
    return match(evaluation, f"Part {part_key}, segment {segment_id} fits the description: "
                 f"vector similarity {similarity:.4f}, threshold {threshold:.4f}.", part_keys=[part_key], details=details)
