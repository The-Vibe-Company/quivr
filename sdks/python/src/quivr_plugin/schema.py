"""JSON Schema validation against the bundled Plugin Protocol v0 schemas."""
from __future__ import annotations

import json
import math
from functools import cache, lru_cache
from importlib import resources
from typing import Any

from jsonschema import Draft202012Validator, validators
from referencing import Registry, Resource
from referencing.jsonschema import DRAFT202012

_BASE = "https://quivr.invalid/contracts/"
_VECTOR_ELEMENT_TYPES = frozenset((float, int))
_VECTOR_SENTINEL = [0.0]
_MAX_VECTOR_LENGTH = 4096
_MAX_FLOAT32 = 3.4028234663852886e38
_INGESTION_RESPONSE_SCHEMAS = frozenset((
    "ingestion-segment-and-embed-response.schema.json",
    "ingestion-embed-query-response.schema.json",
))


def _is_valid_vector(vector: Any, *, dimensions: int | None = None, float32: bool = False) -> bool:
    """Fast-path check for JSON Schema vector arrays of finite numbers, never bools.

    Passing ``dimensions`` requires that exact length instead of the schema's
    1..4096 default. ``float32`` also enforces the Plugin Protocol's finite
    32-bit range. The C-level sum/map passes keep 768-float checks native.
    """
    if type(vector) is not list:
        return False
    length = len(vector)
    if dimensions is None:
        if length < 1 or length > _MAX_VECTOR_LENGTH:
            return False
    elif length != dimensions:
        return False
    if not set(map(type, vector)).issubset(_VECTOR_ELEMENT_TYPES):
        return False
    try:
        finite = math.isfinite(sum(vector))
    except (TypeError, OverflowError):
        finite = False
    if not finite:
        # A finite sum can overflow if large finite values add up, so fall
        # back to checking each element before rejecting the vector.
        try:
            if not all(map(math.isfinite, vector)):
                return False
        except (TypeError, OverflowError):
            return False
    if float32:
        try:
            return max(map(abs, vector)) <= _MAX_FLOAT32
        except (TypeError, OverflowError, ValueError):
            return False
    return True


def _elide_valid_ingestion_vectors(document: Any) -> Any:
    """Return a shallow view of an ingestion response with valid numeric vectors replaced by [0.0].

    Invalid vectors are left untouched so jsonschema reports the exact schema error and pointer.
    """
    if not isinstance(document, dict):
        return document
    out: dict[str, Any] | None = None

    segments = document.get("segments")
    if isinstance(segments, list):
        new_segments: list[Any] | None = None
        for i, segment in enumerate(segments):
            if not isinstance(segment, dict):
                continue
            vectors = segment.get("vectors")
            if not isinstance(vectors, dict):
                continue
            new_vectors: dict[str, Any] | None = None
            for space, vector in vectors.items():
                if type(vector) is list and len(vector) > 1 and _is_valid_vector(vector):
                    if new_vectors is None:
                        new_vectors = dict(vectors)
                    new_vectors[space] = _VECTOR_SENTINEL
            if new_vectors is not None:
                if new_segments is None:
                    new_segments = list(segments)
                new_segments[i] = {**segment, "vectors": new_vectors}
        if new_segments is not None:
            out = {**document, "segments": new_segments}

    vector = document.get("vector")
    if type(vector) is list and len(vector) > 1 and _is_valid_vector(vector):
        if out is None:
            out = dict(document)
        out["vector"] = _VECTOR_SENTINEL

    return document if out is None else out


def _elide_valid_subscription_vectors(document: Any) -> Any:
    """Return a shallow view of a subscription request with valid numeric vectors replaced by [0.0].

    Invalid vectors are left untouched so jsonschema reports the exact schema error and pointer.
    """
    if not isinstance(document, dict):
        return document
    out: dict[str, Any] | None = None

    record = document.get("record")
    if isinstance(record, dict):
        parts = record.get("parts")
        if isinstance(parts, list):
            new_parts: list[Any] | None = None
            for i, part in enumerate(parts):
                if not isinstance(part, dict):
                    continue
                vectors = part.get("vectors")
                if not isinstance(vectors, list) or not vectors:
                    continue
                new_vectors: list[Any] | None = None
                for j, seg in enumerate(vectors):
                    if isinstance(seg, dict):
                        vec = seg.get("vector")
                        if type(vec) is list and len(vec) > 1 and _is_valid_vector(vec):
                            if new_vectors is None:
                                new_vectors = list(vectors)
                            new_vectors[j] = {**seg, "vector": _VECTOR_SENTINEL}
                if new_vectors is not None:
                    if new_parts is None:
                        new_parts = list(parts)
                    new_parts[i] = {**part, "vectors": new_vectors}
            if new_parts is not None:
                out = {**document, "record": {**record, "parts": new_parts}}

    evaluations = document.get("evaluations")
    if isinstance(evaluations, list):
        new_evals: list[Any] | None = None
        for i, ev in enumerate(evaluations):
            if not isinstance(ev, dict):
                continue
            qv = ev.get("query_vector")
            if isinstance(qv, dict):
                vec = qv.get("vector")
                if type(vec) is list and len(vec) > 1 and _is_valid_vector(vec):
                    if new_evals is None:
                        new_evals = list(evaluations)
                    new_evals[i] = {**ev, "query_vector": {**qv, "vector": _VECTOR_SENTINEL}}
        if new_evals is not None:
            if out is None:
                out = {**document, "evaluations": new_evals}
            else:
                out["evaluations"] = new_evals

    return document if out is None else out


@cache
def _registry() -> Registry:
    root = resources.files("quivr_plugin") / "schemas"
    items = []
    for folder in ("shared/v0", "plugins/v0"):
        directory = root.joinpath(*folder.split("/"))
        for entry in sorted(directory.iterdir(), key=lambda e: e.name):
            if entry.name.endswith(".json"):
                contents = json.loads(entry.read_text(encoding="utf-8"))
                items.append((f"{_BASE}{folder}/{entry.name}", Resource.from_contents(contents, default_specification=DRAFT202012)))
    return Registry().with_resources(items)


@cache
def _validator(schema_file: str) -> Draft202012Validator:
    return Draft202012Validator({"$ref": f"{_BASE}plugins/v0/{schema_file}"}, registry=_registry())


def _items_with_engine_checked_parts(validator, items, instance, schema):
    if items != {"$ref": "#/$defs/Part"}:
        yield from Draft202012Validator.VALIDATORS["items"](validator, items, instance, schema)


_EngineCheckedPartsValidator = validators.extend(
    Draft202012Validator, {"items": _items_with_engine_checked_parts},
)


@cache
def _engine_checked_parts_validator():
    # Enter the bundled response schema through its resource so relative refs
    # resolve normally, while retaining the alternate items keyword.
    uri = f"{_BASE}plugins/v0/normalizer-response.schema.json"
    registry = _registry()
    return _EngineCheckedPartsValidator(
        {"$id": uri, **registry[uri].contents}, registry=registry,
    )


def normalizer_response_errors(value: Any, *, engine_checks_parts: bool = False) -> list[str]:
    if engine_checks_parts:
        return validate_with(_engine_checked_parts_validator(), value)
    return protocol_errors("normalizer-response.schema.json", value)


def _format(errors) -> list[str]:
    out = []
    for error in sorted(errors, key=lambda e: (list(map(str, e.absolute_path)), e.message)):
        path = "/" + "/".join(str(p) for p in error.absolute_path)
        out.append(f"{path}: {error.message}")
    return out


def protocol_errors(schema_file: str, value: Any) -> list[str]:
    """Return "<JSON pointer>: <message>" problems of value against a protocol schema file,
    such as "normalizer-request.schema.json"."""
    validator = _validator(schema_file)
    if schema_file == "subscription-request.schema.json":
        candidate = _elide_valid_subscription_vectors(value)
    elif schema_file in _INGESTION_RESPONSE_SCHEMAS:
        candidate = _elide_valid_ingestion_vectors(value)
    else:
        candidate = value
    if candidate is not value and next(validator.iter_errors(candidate), None) is None:
        return []
    return _format(validator.iter_errors(value))


@lru_cache(maxsize=128)
def _compiled_validator(document: str) -> Draft202012Validator:
    # Copy the schema from its content key: callers may mutate their input,
    # while the cached validator retains its own immutable checked copy.
    schema = json.loads(document)
    Draft202012Validator.check_schema(schema)
    return Draft202012Validator(schema)


def compile_schema(schema: Any) -> Draft202012Validator:
    """Return a cached, checked Draft 2020-12 validator for a plugin-declared schema."""
    document = json.dumps(schema, sort_keys=True, separators=(",", ":"))
    return _compiled_validator(document)


def validate_with(validator: Draft202012Validator, value: Any) -> list[str]:
    """Validate value using a precompiled Draft 2020-12 validator."""
    return _format(validator.iter_errors(value))


def schema_errors(schema: Any, value: Any) -> list[str]:
    """Validate value against a plugin-declared JSON Schema 2020-12 document."""
    return validate_with(compile_schema(schema), value)
