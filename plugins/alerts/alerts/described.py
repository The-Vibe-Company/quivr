"""The described alert kind: a plain-language description judged by a classifier.

Every described evaluation of a batch is decided by one classifier call: the
article is sent once as the state, with one yes/no question per distinct
description. There is no keyword pre-filter; an alert limited to some
sources (``sources``) is decided no_match for an article from another source
before the call, which then does not ask its description. A match is a score at or above
the threshold; the classifier's own confidence, when it has one, is never used.

The classifier sits behind the small ``Classifier`` protocol so another one
(for example an in-house model) can replace TypeSafe's Jev without touching the
rule. It raises the SDK's ``RetryableError`` or ``TerminalError`` when it
cannot decide; unavailability never becomes a ``no_match``.
"""
from __future__ import annotations

import json
import math
from dataclasses import dataclass
from typing import Any, Protocol

from quivr_plugin import Decision, Evaluation, match, no_match, record_field

from . import vectors
from .keywords import BUILT_IN_FIELDS, DEFAULT_TEXT_ROLES
from .text import same_value

# Calibrated on calibration/set.json (see README.md, "Described alerts").
DEFAULT_THRESHOLD = 0.5
# The serialized state stays under this many bytes: far under TypeSafe's
# 32k-token budget for the state plus the longest question, and small enough
# that one request holds the state with many descriptions.
MAX_STATE_BYTES = 48_000
MAX_TITLE_CHARACTERS = 1_000
MAX_FIELD_CHARACTERS = 256
MAX_FIELD_ITEMS = 16
MAX_PART_KEYS = 100


class Classifier(Protocol):
    """Judges how well an article fits each description."""

    name: str
    model: str

    def judge(self, state: dict[str, Any], descriptions: list[str]) -> dict[str, float]:
        """A score in [0, 1] (the probability that the article fits) for every description."""
        ...


@dataclass
class State:
    """What the classifier sees of one article, and which Parts that is."""

    value: dict[str, Any]
    part_keys: list[str]
    truncated: bool


def _size(value: Any) -> int:
    return len(json.dumps(value, ensure_ascii=False, separators=(",", ":")).encode("utf-8"))


# UTF-8 bytes each ASCII character takes inside a JSON string serialized with
# ensure_ascii=False: the two-byte escapes and six-byte \u00XX control escapes.
_CHAR_WIDTHS = [1] * 0x80
for _code in range(0x20):
    _CHAR_WIDTHS[_code] = 6
for _code in (0x08, 0x09, 0x0A, 0x0C, 0x0D, 0x22, 0x5C):
    _CHAR_WIDTHS[_code] = 2

# The same widths as replacement text, so one translate+encode measures a
# whole slice in C without materializing its JSON form.
_ESCAPE_WIDTH = {_code: "x" * 6 for _code in range(0x20)}
for _code in (0x08, 0x09, 0x0A, 0x0C, 0x0D, 0x22, 0x5C):
    _ESCAPE_WIDTH[_code] = "xx"

# Chunks bound the Python loop to the one chunk where the budget runs out.
_CUT_CHUNK = 512


def _char_bytes(char: str) -> int:
    code = ord(char)
    if code < 0x80:
        return _CHAR_WIDTHS[code]
    return len(char.encode("utf-8"))


def _escaped_bytes(text: str) -> int:
    """The UTF-8 bytes of text as a JSON string body, matching ``json.dumps(..., ensure_ascii=False)``."""
    return len(text.translate(_ESCAPE_WIDTH).encode("utf-8"))


def _string_size(text: str) -> int:
    """The JSON string size of text with its quotes, matching ``_size(text)``."""
    return 2 + _escaped_bytes(text)


def _cut(text: str, budget: int) -> str:
    """The longest prefix of text, ending on a word boundary, whose JSON string takes at most budget bytes."""
    remaining = budget - 2
    used = 0
    index = 0
    length = len(text)
    while index < length:
        end = min(index + _CUT_CHUNK, length)
        chunk_size = _escaped_bytes(text[index:end])
        if used + chunk_size <= remaining:
            used += chunk_size
            index = end
            continue
        while index < end:
            width = _char_bytes(text[index])
            if used + width > remaining:
                break
            used += width
            index += 1
        break
    if index == length:
        return text
    prefix = text[:index]
    boundary = prefix.rstrip().rfind(" ")
    return prefix[:boundary].rstrip() if boundary > 0 else prefix


def _metadata(value: Any) -> Any:
    if isinstance(value, str):
        return value[:MAX_FIELD_CHARACTERS] or None
    if isinstance(value, (bool, int, float)):
        return value
    if isinstance(value, list):
        items = [_metadata(v) for v in value if not isinstance(v, (list, dict))][:MAX_FIELD_ITEMS]
        return [v for v in items if v is not None] or None
    return None


def article_state(record: dict[str, Any], configuration: dict[str, Any]) -> State:
    """The article as the classifier sees it: title, source and mapped metadata, then the text.

    Text comes from the Parts whose role is in ``text_roles``, in Part order.
    Title Parts go to ``title``; the others are joined into ``text``, which is
    cut at a word boundary so the state stays under ``MAX_STATE_BYTES``.
    """
    roles = set(configuration.get("text_roles") or DEFAULT_TEXT_ROLES)
    parts = [p for p in record.get("parts", []) if p["role"] in roles and p["text"].strip()]
    titles = [p for p in parts if p["role"] == "title"]
    bodies = [p for p in parts if p["role"] != "title"]
    value: dict[str, Any] = {}
    title = " ".join(" ".join(p["text"].split()) for p in titles)
    if title:
        value["title"] = title[:MAX_TITLE_CHARACTERS]
    # The source and every field the installer mapped (such as author or category).
    for name, pointer in {"source": BUILT_IN_FIELDS["source"], **configuration.get("fields", {})}.items():
        field = _metadata(record_field(record, pointer))
        if field is not None:
            value[name] = field
    keys = [p["key"] for p in titles]
    truncated = False
    text = ""
    text_size = 0
    budget = MAX_STATE_BYTES - _size({**value, "text": ""})
    for part in bodies:
        part_size = _string_size(part["text"])
        joined_size = part_size if not text else text_size + part_size + 2
        if joined_size <= budget:
            text = (text + "\n\n" + part["text"]) if text else part["text"]
            text_size = joined_size
            keys.append(part["key"])
            continue
        joined = (text + "\n\n" + part["text"]) if text else part["text"]
        kept = _cut(joined, budget)
        if len(kept) > len(text) + 2:
            keys.append(part["key"])
            text = kept
        truncated = True
        break
    if text:
        value["text"] = text
    return State(value=value, part_keys=keys[:MAX_PART_KEYS], truncated=truncated)


def description_of(evaluation: Evaluation) -> str:
    """The description as it is asked: runs of spaces collapsed, so trivially different spellings share a question."""
    return " ".join(evaluation.expression["description"].split())


def outside_sources(evaluation: Evaluation, record: dict[str, Any]) -> str | None:
    """The article's Source Namespace when the alert watches other sources only, else None.

    Namespaces compare like the keyword ``source`` filter: folded whole values.
    """
    sources = evaluation.expression.get("sources")
    if not sources:
        return None
    namespace = str(record_field(record, BUILT_IN_FIELDS["source"]) or "")
    return None if same_value(namespace) in {same_value(s) for s in sources} else namespace


def threshold_of(evaluation: Evaluation, configuration: dict[str, Any]) -> float:
    default = configuration.get("described", {}).get("threshold", DEFAULT_THRESHOLD)
    return float(evaluation.configuration.get("threshold", default))


def sigmoid(value: float) -> float:
    if math.isnan(value):
        return 0.0
    if value >= 0:
        return 1.0 / (1.0 + math.exp(-value))
    exp = math.exp(value)
    return exp / (1.0 + exp)


def _setting(evaluation: Evaluation, configuration: dict[str, Any], name: str) -> Any:
    """A Subscription setting, else the installer's ``described`` setting, else None."""
    return evaluation.configuration.get(name, configuration.get("described", {}).get(name))


def stage1_threshold(evaluation: Evaluation, configuration: dict[str, Any]) -> float | None:
    """The cosine below which an alert is ruled out before the classifier; None (the default) disables the gate."""
    value = _setting(evaluation, configuration, "stage1_gate_threshold")
    return None if value is None else float(value)


def joint_calibration(evaluation: Evaluation, configuration: dict[str, Any]) -> tuple[float, float, float] | None:
    """``(joint_wz, joint_wc, joint_b)`` when all three are configured, else None."""
    values = [_setting(evaluation, configuration, name) for name in ("joint_wz", "joint_wc", "joint_b")]
    return None if any(v is None for v in values) else (float(values[0]), float(values[1]), float(values[2]))


def decide(evaluations: list[Evaluation], record: dict[str, Any], configuration: dict[str, Any], classifier: Classifier,
          prepared: vectors.PreparedVectors | None = None) -> list[Decision]:
    """Decide every described evaluation of a batch with one classifier judgement.

    An evaluation with a configured ``stage1_gate_threshold`` and a query vector is first compared with the stored
    article vectors: below the threshold it is a ``no_match`` without being asked. When the vectors cannot be
    compared, the gate lets it through. Evaluations with ``joint_wz``, ``joint_wc`` and ``joint_b`` are scored
    ``sigmoid(joint_wz * raw_margin + joint_wc * max_cosine + joint_b)`` instead of by the classifier's own score.
    When the classifier has ``article_polarity_probes`` on, its two article probes are asked once for the whole batch
    (never per alert, and not at all when no pair is jointly scored) and add ``w_neg * z_neg + w_down * z_down``
    to that logit. When the classifier has a ``title_nli`` scorer, the (title, description) pairs of every asked alert
    are judged in one call for the batch, and ``w_lpC * log(p_contradiction) + w_lpE * log(p_entailment)`` joins the
    joint logit; an alert that is not jointly scored (no joint values, or no cosine) is then scored
    ``sigmoid(cal_a * raw_margin + nli_term + cal_b)`` with the classifier's own calibration. An article without a
    title skips it. A probe or NLI failure propagates like any classifier failure.
    """
    who = f"{classifier.name} ({classifier.model})"
    cosines: dict[str, float] = {}
    pruned: dict[str, Decision] = {}
    for evaluation in evaluations:
        gate = stage1_threshold(evaluation, configuration)
        if gate is None:
            continue
        if prepared is None:
            prepared = vectors.prepare(record)
        cosine = vectors.max_cosine(prepared, evaluation)
        if cosine is None:
            continue
        cosines[evaluation.id] = cosine
        if cosine < gate:
            pruned[evaluation.id] = no_match(evaluation, f"Best vector similarity {cosine:.4f} is below the stage 1 gate {gate:.4f}; {classifier.name} was not asked.")
    asked = [e for e in evaluations if e.id not in pruned]
    if not asked:
        # Every evaluation was ruled out by the Stage-1 vector gate: the article state is never built.
        return [pruned[evaluation.id] for evaluation in evaluations]
    state = article_state(record, configuration)
    descriptions = sorted({description_of(e) for e in asked})
    margins: dict[str, tuple[float, float]] = {}
    scores: dict[str, float] = {}
    probe_term: float | None = None
    nli_terms: dict[str, float] = {}
    title_nli = getattr(classifier, "title_nli", None) is not None
    if hasattr(classifier, "judge_with_margins") and (
            title_nli or any(joint_calibration(e, configuration) for e in asked)):
        margins = classifier.judge_with_margins(state.value, descriptions)  # type: ignore[attr-defined]
        scores = {description: score for description, (score, _) in margins.items()}
        joint_descriptions = sorted({description_of(e) for e in asked if joint_calibration(e, configuration) and e.id in cosines})
        if getattr(classifier, "article_polarity_probes", False) and joint_descriptions:
            probes = classifier.article_polarity_margins(state.value)  # type: ignore[attr-defined]
            probe_term = sum(w * z for w, z in zip(classifier.article_probe_weights, probes))  # type: ignore[attr-defined]
        if title_nli:
            # Jointly scored and standalone descriptions alike: one scorer call for the whole batch.
            nli_terms = classifier.title_nli_terms(state.value, descriptions)  # type: ignore[attr-defined]
    else:
        scores = classifier.judge(state.value, descriptions)
    decisions = []
    for evaluation in evaluations:
        if evaluation.id in pruned:
            decisions.append(pruned[evaluation.id])
            continue
        description = description_of(evaluation)
        score = scores[description]
        joint = joint_calibration(evaluation, configuration)
        cosine = cosines.get(evaluation.id)
        if joint is not None and cosine is not None and description in margins:
            score = sigmoid(joint[0] * margins[description][1] + joint[1] * cosine + (probe_term or 0.0)
                            + nli_terms.get(description, 0.0) + joint[2])
            standalone_nli = False
        else:
            standalone_nli = title_nli and description in margins and description in nli_terms
            if standalone_nli:
                score = sigmoid(getattr(classifier, "cal_a", 1.0) * margins[description][1] + nli_terms[description]
                                + getattr(classifier, "cal_b", 0.0))
        score = round(score, 4)
        threshold = threshold_of(evaluation, configuration)
        if score < threshold:
            decisions.append(no_match(evaluation, f"{who} scored the article {score:.2f}, below the threshold {threshold:.2f}."))
            continue
        details = {"kind": "described", "classifier": classifier.name, "model": classifier.model, "score": score,
                   "threshold": threshold, "truncated": state.truncated}
        if cosine is not None:
            details["stage1_similarity"] = round(cosine, 6)
            details["joint"] = joint is not None
            if joint is not None and probe_term is not None:
                details["article_probes"] = True
            if joint is not None and description in nli_terms:
                details["title_nli"] = True
        if standalone_nli:
            details["title_nli"] = True
        explanation = f"{who} judged that the article fits the description: score {score:.2f}, threshold {threshold:.2f}."
        decisions.append(match(evaluation, explanation, part_keys=state.part_keys or None, details=details))
    return decisions
