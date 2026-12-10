"""The subscription Contribution (Plugin API 0.2): alert rules.

A subscription handler receives one Record Version's text Parts and a batch of
distinct evaluations (a Saved Query expression and a Subscription
configuration each) and returns one decision per evaluation::

    @plugin.subscription
    def evaluate(invocation: SubscriptionInvocation) -> list[Decision]:
        decisions = []
        for evaluation in invocation.evaluations:
            keys = [p.key for p in invocation.parts if evaluation.expression["text"] in p.text]
            if keys:
                decisions.append(match(evaluation, "The text appears.", part_keys=keys))
            else:
                decisions.append(no_match(evaluation))
        return decisions

A decision must depend only on the record, the expression and the
configurations: the core batches and deduplicates evaluations freely, and
replays with the same idempotency key must give the same answer.
"""
from __future__ import annotations

import logging
from dataclasses import dataclass, field
from json.encoder import encode_basestring
from typing import Any

from ._json import _go_int, _go_json_float
from .manifest import LoadedManifest
from .models import Decision, EvaluatedRecord, Evaluation, Evidence, RecordPart, RecordProvenance, RecordSource, SubscriptionRequest, SubscriptionResponse

# Evidence bounds, mirroring the monitoring engine's Match evidence bounds.
MAX_EXPLANATION_CHARACTERS = 4096
MAX_EVIDENCE_PART_KEYS = 100
MAX_EVIDENCE_DETAILS_BYTES = 16 << 10


@dataclass
class SubscriptionInvocation:
    """What a subscription handler receives for one batch."""

    request: SubscriptionRequest
    manifest: LoadedManifest
    logger: logging.Logger = field(default_factory=lambda: logging.getLogger("quivr_plugin.invocation"))
    _record_dict: dict[str, Any] | None = field(default=None, init=False, repr=False, compare=False)

    @property
    def record(self) -> EvaluatedRecord:
        return self.request.record

    @property
    def parts(self) -> list[RecordPart]:
        """The text Parts of the evaluated Record Version, in Manifest order."""
        return self.request.record.parts

    @property
    def enriched(self) -> bool:
        """True when the Version has embedding coverage; a rule that needs it answers not_ready until then."""
        return self.request.record.enriched

    @property
    def source(self) -> RecordSource | None:
        """Source Namespace, Record Key and Source Position of the evaluated Version."""
        return self.request.record.source

    @property
    def provenance(self) -> RecordProvenance | None:
        """Who produced the Version: origin client or connector, producer, connector kind, normalization."""
        return self.request.record.provenance

    @property
    def accepted_at(self) -> str | None:
        """When Quivr accepted the revision (RFC 3339, UTC)."""
        return self.request.record.accepted_at

    def field(self, pointer: str, default: Any = None) -> Any:
        """Read a value of the evaluated record by JSON Pointer, for example
        ``/provenance/producer``, ``/source/namespace`` or
        ``/extensions/example.editorial/data/author``; ``default`` when absent."""
        document = self._record_dict
        if document is None:
            document = self._record_dict = self.request.record.to_dict()
        return record_field(document, pointer, default)

    @property
    def evaluations(self) -> list[Evaluation]:
        """The distinct evaluations to decide; answer each exactly once."""
        return self.request.evaluations

    @property
    def configuration(self) -> dict[str, Any]:
        """Plugin (installer) configuration, already validated against the manifest configuration schema."""
        return self.request.configuration


def record_field(document: dict[str, Any], pointer: str, default: Any = None) -> Any:
    """Resolve an RFC 6901 JSON Pointer in a record document; ``default`` when a step is missing."""
    if pointer == "":
        return document
    if not pointer.startswith("/"):
        raise ValueError(f"{pointer!r} is not a JSON Pointer; start it with /")
    value: Any = document
    for token in pointer[1:].split("/"):
        token = token.replace("~1", "/").replace("~0", "~")
        if isinstance(value, dict) and token in value:
            value = value[token]
        elif isinstance(value, list) and token.isdigit() and int(token) < len(value):
            value = value[int(token)]
        else:
            return default
    return value


def _id(evaluation: Evaluation | str) -> str:
    return evaluation if isinstance(evaluation, str) else evaluation.id


def match(evaluation: Evaluation | str, explanation: str, *, part_keys: list[str] | None = None,
          details: dict[str, Any] | None = None) -> Decision:
    """The Record Version satisfies the evaluation. The evidence is stored with the Match."""
    return Decision(id=_id(evaluation), decision="match",
                    evidence=Evidence(explanation=explanation, part_keys=part_keys, details=details))


def no_match(evaluation: Evaluation | str, explanation: str | None = None) -> Decision:
    """The Record Version does not satisfy the evaluation."""
    return Decision(id=_id(evaluation), decision="no_match",
                    evidence=Evidence(explanation=explanation) if explanation else None)


def not_ready(evaluation: Evaluation | str, explanation: str | None = None) -> Decision:
    """The evaluation cannot be decided yet (for example before enrichment); the core evaluates again later."""
    return Decision(id=_id(evaluation), decision="not_ready",
                    evidence=Evidence(explanation=explanation) if explanation else None)


def _go_string_size(value: str) -> int:
    encoded = encode_basestring(value)
    size = len(encoded) if encoded.isascii() else len(encoded.encode("utf-8"))
    if "<" in encoded or ">" in encoded or "&" in encoded:
        size += 5 * (encoded.count("<") + encoded.count(">") + encoded.count("&"))
    if "\u2028" in encoded or "\u2029" in encoded:
        size += 3 * (encoded.count("\u2028") + encoded.count("\u2029"))
    return size


def _go_json_size(value: Any) -> int:
    # Length of the value as Go's encoding/json marshals the stored form: compact
    # UTF-8, with <, > and & escaped as \\u003c and so on, U+2028 and U+2029
    # escaped, and numbers formatted as the engine's float64 round trip. The walk
    # never builds the full JSON document.
    active: set[int] = set()

    def size(item: Any) -> int:
        if isinstance(item, str):
            return _go_string_size(item)
        if item is None:
            return 4
        if item is True:
            return 4
        if item is False:
            return 5
        if isinstance(item, int):
            return len(_go_int(item))
        if isinstance(item, float):
            return len(_go_json_float(item))
        if isinstance(item, (list, tuple)):
            marker = id(item)
            if marker in active:
                raise ValueError("Circular reference detected")
            active.add(marker)
            try:
                if not item:
                    return 2
                total = len(item) + 1
                for child in item:
                    total += size(child)
                return total
            finally:
                active.discard(marker)
        if isinstance(item, dict):
            marker = id(item)
            if marker in active:
                raise ValueError("Circular reference detected")
            active.add(marker)
            try:
                if not item:
                    return 2
                total = len(item) + 1
                for key, child in item.items():
                    if isinstance(key, str):
                        pass
                    elif isinstance(key, float):
                        key = _go_json_float(key)
                    elif key is True:
                        key = "true"
                    elif key is False:
                        key = "false"
                    elif key is None:
                        key = "null"
                    elif isinstance(key, int):
                        key = int.__repr__(key)
                    else:
                        raise TypeError(
                            f"keys must be str, int, float, bool or None, "
                            f"not {key.__class__.__name__}"
                        )
                    total += _go_string_size(key) + 1 + size(child)
                return total
            finally:
                active.discard(marker)
        raise TypeError(f"Object of type {item.__class__.__name__} is not JSON serializable")

    return size(value)


def _contains_nul(value: Any) -> bool:
    if isinstance(value, str):
        return "\x00" in value
    if isinstance(value, dict):
        return any(_contains_nul(k) or _contains_nul(v) for k, v in value.items())
    if isinstance(value, list):
        return any(_contains_nul(v) for v in value)
    return False


def response_problems(request: SubscriptionRequest, response: dict[str, Any]) -> list[str]:
    """Rules the response schema cannot express: exactly one decision per requested
    evaluation, evidence for every match, Part keys that exist, and details of at most 16 KiB."""
    problems = []
    requested = [e.id for e in request.evaluations]
    requested_ids = set(requested)
    known_parts = {p.key for p in request.record.parts}
    answered: set[str] = set()
    for i, decision in enumerate(response.get("decisions", [])):
        ident = decision.get("id")
        if ident not in requested_ids:
            problems.append(f"/decisions/{i}/id: evaluation {ident!r} was not requested")
        elif ident in answered:
            problems.append(f"/decisions/{i}/id: evaluation {ident!r} is answered more than once")
        answered.add(ident)
        evidence = decision.get("evidence")
        if decision.get("decision") == "match" and not evidence:
            problems.append(f"/decisions/{i}: a match needs evidence with an explanation")
        if evidence:
            for j, key in enumerate(evidence.get("part_keys") or []):
                if key not in known_parts:
                    problems.append(f"/decisions/{i}/evidence/part_keys/{j}: {key!r} is not a Part of the record")
            if "details" in evidence and _go_json_size(evidence["details"]) > MAX_EVIDENCE_DETAILS_BYTES:
                problems.append(f"/decisions/{i}/evidence/details: more than {MAX_EVIDENCE_DETAILS_BYTES} bytes of JSON")
            if _contains_nul(evidence):
                problems.append(f"/decisions/{i}/evidence: contains a NUL character")
    for ident in requested:
        if ident not in answered:
            problems.append(f"/decisions: evaluation {ident!r} is not answered")
    return problems


def as_response(result: Any) -> SubscriptionResponse:
    """Accept a SubscriptionResponse, a list of Decision models or dicts, or a response dict."""
    if isinstance(result, SubscriptionResponse):
        return result
    if isinstance(result, dict):
        return SubscriptionResponse.from_dict(result)
    decisions = [d if isinstance(d, Decision) else Decision.from_dict(d) for d in result]
    return SubscriptionResponse(decisions=decisions)
