"""Serialization round-trips against the normative Plugin Protocol fixtures."""
import dataclasses
import json
import time
import types
import typing
import unittest
from dataclasses import dataclass
from pathlib import Path

import yaml

from quivr_plugin import Credential, models
from quivr_plugin._codec import Model
from quivr_plugin.credential import REDACTED
from quivr_plugin.schema import protocol_errors

REPO = Path(__file__).resolve().parents[3]
FIXTURES = REPO / "contracts/plugins/v0/fixtures"

MODELS = {
    "normalizer-request.schema.json": models.NormalizerRequest,
    "normalizer-response.schema.json": models.NormalizerResponse,
    "discovery.schema.json": models.Discovery,
    "health.schema.json": models.Health,
    "error.schema.json": models.ErrorEnvelope,
    "plugin-manifest.schema.json": models.PluginManifest,
    "plugin-fixture.schema.json": models.InvocationFixture,
    "authentication-fixture.schema.json": models.AuthenticationFixture,
    "subscription-request.schema.json": models.SubscriptionRequest,
    "subscription-response.schema.json": models.SubscriptionResponse,
    "subscription-fixture.schema.json": models.SubscriptionFixture,
    "connector-fetch-request.schema.json": models.ConnectorFetchRequest,
    "connector-fetch-response.schema.json": models.ConnectorFetchResponse,
    "connector-check-credential-request.schema.json": models.ConnectorCredentialRequest,
    "connector-check-credential-response.schema.json": models.ConnectorCredentialResponse,
    "connector-fixture.schema.json": models.ConnectorFixture,
    "connector-describe-attachment-request.schema.json": models.ConnectorDescribeAttachmentRequest,
    "connector-describe-attachment-response.schema.json": models.ConnectorDescribeAttachmentResponse,
    "connector-upload-attachment-request.schema.json": models.ConnectorUploadAttachmentRequest,
    "connector-upload-attachment-response.schema.json": models.ConnectorUploadAttachmentResponse,
    "connector-receive-request.schema.json": models.ConnectorReceiveRequest,
    "connector-receive-response.schema.json": models.ConnectorReceiveResponse,
    "ingestion-segment-and-embed-request.schema.json": models.SegmentAndEmbedRequest,
    "ingestion-segment-and-embed-response.schema.json": models.SegmentAndEmbedResponse,
    "ingestion-embed-query-request.schema.json": models.EmbedQueryRequest,
    "ingestion-embed-query-response.schema.json": models.EmbedQueryResponse,
    "ingestion-fixture.schema.json": models.IngestionFixture,
    "retrieval-search-request.schema.json": models.SearchRequest,
    "retrieval-search-response.schema.json": models.SearchResponse,
    "retrieval-fixture.schema.json": models.RetrievalFixture,
}


def load(case):
    path = FIXTURES / case["file"]
    text = path.read_text(encoding="utf-8")
    return yaml.safe_load(text) if path.suffix == ".yaml" else json.loads(text)


class NormativeFixtureRoundTrip(unittest.TestCase):
    def cases(self):
        index = json.loads((FIXTURES / "index.json").read_text())
        return index["cases"]

    def test_every_fixture_schema_has_a_model(self):
        self.assertEqual({c["schema"] for c in self.cases()} - set(MODELS), set())

    def test_schema_valid_fixtures_round_trip_exactly(self):
        count = 0
        for case in self.cases():
            if not case["schema_valid"]:
                continue
            with self.subTest(case["file"]):
                value = load(case)
                model = MODELS[case["schema"]].from_dict(value)
                self.assertEqual(model.to_dict(), value)
                self.assertEqual(protocol_errors(case["schema"], model.to_dict()), [])
                count += 1
        self.assertGreater(count, 10)

    def test_schema_outcome_matches_the_index(self):
        for case in self.cases():
            with self.subTest(case["file"]):
                self.assertEqual(protocol_errors(case["schema"], load(case)) == [], case["schema_valid"])

    def test_decoding_rejects_unknown_fields_and_wrong_kinds(self):
        with self.assertRaisesRegex(ValueError, "unknown field"):
            models.NormalizerResponse.from_dict(json.loads((FIXTURES / "responses/unknown-field.json").read_text()))
        with self.assertRaisesRegex(ValueError, "expected one of"):
            models.NormalizerResponse.from_dict(json.loads((FIXTURES / "responses/wrong-manifest-kind.json").read_text()))
        with self.assertRaisesRegex(ValueError, "missing required field sha256"):
            models.NormalizerRequest.from_dict(json.loads((FIXTURES / "requests/missing-sha256.json").read_text()))
        authentication = json.loads((FIXTURES / "authentication/cases.json").read_text())
        del authentication["cases"][0]["body"]
        with self.assertRaisesRegex(ValueError, "missing required field body"):
            models.AuthenticationFixture.from_dict(authentication)

    def test_unions_decode_by_kind(self):
        request = models.NormalizerRequest.from_dict(json.loads((FIXTURES / "requests/signed-url.json").read_text()))
        self.assertIsInstance(request.input.reference, models.SignedUrlReference)
        request = models.NormalizerRequest.from_dict(json.loads((FIXTURES / "requests/file-reference.json").read_text()))
        self.assertIsInstance(request.input.reference, models.FileReference)
        part = models.Part(key="a", role="section", content=models.TextContent(text="hello"))
        self.assertEqual(part.to_dict(), {"key": "a", "role": "section", "content": {"kind": "text", "text": "hello"}})


@dataclass(kw_only=True)
class _RecursiveNode(Model):
    name: str
    child: "_RecursiveNode | None" = None
    children: "list[_RecursiveNode] | None" = None


@dataclass(kw_only=True)
class _UnsupportedField(Model):
    value: set[int]


class CodecParityAndErrors(unittest.TestCase):
    def test_nested_error_paths_are_exact(self):
        with self.assertRaises(ValueError) as caught:
            models.Part.from_dict({"key": "p", "role": "body", "content": {"kind": "text", "text": 4}})
        self.assertEqual(str(caught.exception), "Part.content.text: expected a string")

        with self.assertRaises(ValueError) as caught:
            models.ManifestContent.from_dict({
                "kind": "manifest",
                "parts": [{"key": "p", "role": "body", "content": {"kind": "text", "text": 4}}],
            })
        self.assertEqual(str(caught.exception), "ManifestContent.parts[0].content.text: expected a string")

        with self.assertRaises(ValueError) as caught:
            models.Part.from_dict({
                "key": "p",
                "role": "body",
                "content": {"kind": "text", "text": "x"},
                "extensions": {"example.meta": {"schema_version": 1, "data": {}}},
            })
        self.assertEqual(str(caught.exception), "Part.extensions.example.meta.schema_version: expected a string")

        with self.assertRaises(ValueError) as caught:
            models.Part.from_dict({
                "key": "p",
                "role": "body",
                "content": {"kind": "text", "text": "x"},
                "extensions": {"example.meta": {"schema_version": "1", "data": {}, "extra": True}},
            })
        self.assertEqual(str(caught.exception), "Part.extensions.example.meta: unknown field(s) extra")

    def test_literal_union_and_unsupported_messages_are_exact(self):
        with self.assertRaises(ValueError) as caught:
            models.TextContent.from_dict({"kind": "blob", "text": "x"})
        self.assertEqual(str(caught.exception), "TextContent.kind: expected one of ['text'], got 'blob'")

        with self.assertRaises(ValueError) as caught:
            models.Part.from_dict({"key": "p", "role": "body", "content": {"kind": "other"}})
        self.assertEqual(str(caught.exception), "Part.content: value matches none of ['TextContent', 'BlobContent']")

        with self.assertRaises(TypeError) as caught:
            _UnsupportedField.from_dict({"value": []})
        self.assertEqual(str(caught.exception), "_UnsupportedField.value: unsupported annotation set[int]")

    def test_explicit_null_survives_and_constructed_defaults_stay_omitted(self):
        decoded = models.Part.from_dict({
            "key": "p",
            "parent_key": None,
            "role": "body",
            "content": {"kind": "text", "text": "x"},
        })
        self.assertEqual(decoded.to_dict(), {
            "key": "p",
            "parent_key": None,
            "role": "body",
            "content": {"kind": "text", "text": "x"},
        })
        constructed = models.Part(key="p", role="body", content=models.TextContent(text="x"))
        self.assertEqual(constructed.to_dict(), {
            "key": "p",
            "role": "body",
            "content": {"kind": "text", "text": "x"},
        })

    def test_credentials_are_redacted_at_every_depth(self):
        secret = Credential({"token": "private-token"})
        entry = models.ExtensionEntry(schema_version="1", data={
            "credential": secret,
            "nested": {"values": [secret, {"again": secret}]},
        })
        encoded = entry.to_dict()
        self.assertEqual(encoded["data"]["credential"], REDACTED)
        self.assertEqual(encoded["data"]["nested"]["values"], [REDACTED, {"again": REDACTED}])
        self.assertNotIn("private-token", repr(encoded))

    def test_recursive_and_forward_references_round_trip(self):
        value = {
            "name": "a",
            "child": {"name": "b", "child": None, "children": [{"name": "c"}]},
            "children": [],
        }
        node = _RecursiveNode.from_dict(value)
        self.assertIsInstance(node.child, _RecursiveNode)
        self.assertEqual(node.to_dict(), value)

        with self.assertRaises(ValueError) as caught:
            _RecursiveNode.from_dict({
                "name": "a",
                "children": [{"name": "b"}, {"name": "c", "child": {"name": 3}}],
            })
        self.assertEqual(str(caught.exception), "_RecursiveNode.children[1].child.name: expected a string")


_REFERENCE_HINTS = {}
_REFERENCE_PRIMITIVES = frozenset((str, int, float, bool, type(None)))
_REFERENCE_NUMBERS = frozenset((float, int))


def _reference_hints(cls):
    if cls not in _REFERENCE_HINTS:
        _REFERENCE_HINTS[cls] = typing.get_type_hints(cls)
    return _REFERENCE_HINTS[cls]


def _reference_encode(value):
    if type(value) in _REFERENCE_PRIMITIVES:
        return value
    if isinstance(value, Credential):
        return REDACTED
    if isinstance(value, Model):
        out = {}
        for field in dataclasses.fields(value):
            item = getattr(value, field.name)
            if (item is not None or field.default is dataclasses.MISSING
                    or field.name in getattr(value, "_present_fields", ())):
                out[field.name] = _reference_encode(item)
        return out
    if isinstance(value, dict):
        return {key: _reference_encode(item) for key, item in value.items()}
    if type(value) is list and (not value or set(map(type, value)).issubset(_REFERENCE_NUMBERS)):
        return list(value)
    if isinstance(value, (list, tuple)):
        return [_reference_encode(item) for item in value]
    return value


def _reference_decode(tp, data, path):
    if tp is typing.Any:
        return data
    origin = typing.get_origin(tp)
    if origin in (typing.Union, types.UnionType):
        options = typing.get_args(tp)
        if data is None and type(None) in options:
            return None
        options = [option for option in options if option is not type(None)]
        if len(options) == 1:
            return _reference_decode(options[0], data, path)
        return _reference_decode_union(options, data, path)
    if origin is typing.Literal:
        if data not in typing.get_args(tp):
            raise ValueError(f"{path}: expected one of {list(typing.get_args(tp))}, got {data!r}")
        return data
    if origin is list:
        if not isinstance(data, list):
            raise ValueError(f"{path}: expected an array")
        (item,) = typing.get_args(tp)
        if item is float and (not data or set(map(type, data)).issubset(_REFERENCE_NUMBERS)):
            return list(data)
        return [_reference_decode(item, value, f"{path}[{i}]") for i, value in enumerate(data)]
    if origin is dict:
        if not isinstance(data, dict):
            raise ValueError(f"{path}: expected an object")
        _, item = typing.get_args(tp)
        return {key: _reference_decode(item, value, f"{path}.{key}") for key, value in data.items()}
    if isinstance(tp, type) and issubclass(tp, Model):
        return _reference_decode_model(tp, data, path)
    if tp is bool:
        if not isinstance(data, bool):
            raise ValueError(f"{path}: expected a boolean")
        return data
    if tp is int:
        if isinstance(data, bool) or not isinstance(data, int):
            raise ValueError(f"{path}: expected an integer")
        return data
    if tp is float:
        if isinstance(data, bool) or not isinstance(data, (int, float)):
            raise ValueError(f"{path}: expected a number")
        return data
    if tp is str:
        if not isinstance(data, str):
            raise ValueError(f"{path}: expected a string")
        return data
    raise TypeError(f"{path}: unsupported annotation {tp!r}")


def _reference_decode_model(cls, data, path):
    if not isinstance(data, dict):
        raise ValueError(f"{path}: expected an object")
    hints = _reference_hints(cls)
    names = {field.name for field in dataclasses.fields(cls)}
    unknown = sorted(set(data) - names)
    if unknown:
        raise ValueError(f"{path}: unknown field(s) {', '.join(unknown)}")
    values = {}
    for field in dataclasses.fields(cls):
        if field.name in data:
            values[field.name] = _reference_decode(hints[field.name], data[field.name], f"{path}.{field.name}")
        elif field.default is dataclasses.MISSING:
            raise ValueError(f"{path}: missing required field {field.name}")
    model = cls(**values)
    model._present_fields = frozenset(values)
    return model


def _reference_decode_union(options, data, path):
    if isinstance(data, dict):
        for option in options:
            if isinstance(option, type) and issubclass(option, Model):
                kind = _reference_hints(option).get("kind")
                if kind is not None and data.get("kind") in typing.get_args(kind):
                    return _reference_decode_model(option, data, path)
    raise ValueError(f"{path}: value matches none of {[getattr(o, '__name__', o) for o in options]}")


def _reference_round_trip(cls, value):
    return _reference_encode(_reference_decode_model(cls, value, cls.__name__))


class CodecMicroBenchmark(unittest.TestCase):
    CASES = (
        ("requests/retrieval/search-round-2.json", models.SearchRequest),
        ("authentication/cases.json", models.AuthenticationFixture),
        ("responses/connector/too-many-items.json", models.ConnectorFetchResponse),
    )

    def best_of(self, run, loops=5):
        best = float("inf")
        for _ in range(loops):
            started = time.perf_counter()
            run()
            best = min(best, time.perf_counter() - started)
        return best

    def test_compiled_codec_matches_the_reference_and_is_faster(self):
        cases = []
        for name, cls in self.CASES:
            value = json.loads((FIXTURES / name).read_text())
            self.assertEqual(_reference_round_trip(cls, value), cls.from_dict(value).to_dict(), name)
            cls.from_dict(value)
            _reference_round_trip(cls, value)
            cases.append((cls, value))

        repetitions = 30

        def reference():
            for _ in range(repetitions):
                for cls, value in cases:
                    _reference_round_trip(cls, value)

        def compiled():
            for _ in range(repetitions):
                for cls, value in cases:
                    cls.from_dict(value).to_dict()

        reference_time = self.best_of(reference)
        compiled_time = self.best_of(compiled)
        speedup = reference_time / compiled_time
        self.assertGreaterEqual(
            speedup, 2.0,
            f"compiled codec {compiled_time * 1000:.2f} ms vs reference "
            f"{reference_time * 1000:.2f} ms ({speedup:.2f}x)",
        )


if __name__ == "__main__":
    unittest.main()
