"""Owner tests for the Python ingestion Contribution routes."""
import json
import math
from pathlib import Path
import statistics
import struct
import tempfile
import time
import unittest
from unittest import mock

import yaml

from quivr_plugin import Plugin, SegmentAndEmbedRequest, EmbedQueryRequest
from quivr_plugin.models import SegmentAndEmbedResponse
from quivr_plugin.schema import _format, _validator

REPO = Path(__file__).resolve().parents[3]
SEGMENT = "/v0/contributions/ingestion/segment_and_embed"
QUERY = "/v0/contributions/ingestion/embed_query"
MAX_FLOAT32 = 3.4028234663852886e38


def _legacy_finite_float32(value):
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return False
    try:
        numeric = float(value)
    except (OverflowError, ValueError):
        return False
    if not math.isfinite(numeric) or abs(numeric) > MAX_FLOAT32:
        return False
    try:
        struct.pack("!f", numeric)
    except (OverflowError, struct.error):
        return False
    return True


def _legacy_response_path(manifest, document):
    """Pre-optimization output check: full schema traversal, per-float checks, two encodes."""
    response = SegmentAndEmbedResponse.from_dict(document).to_dict()
    problems = _format(_validator("ingestion-segment-and-embed-response.schema.json").iter_errors(response))
    if problems:
        raise AssertionError(problems)
    for segment in response["segments"]:
        for vector in segment["vectors"].values():
            if not all(_legacy_finite_float32(value) for value in vector):
                raise AssertionError("invalid vector")
    payload = json.dumps(response, ensure_ascii=False, separators=(",", ":"), allow_nan=False).encode()
    if len(payload) > manifest.ingestion_max_response_bytes:
        raise AssertionError("too large")
    return json.dumps(response, ensure_ascii=False, separators=(",", ":"), allow_nan=False).encode()


class Ingestion(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        manifest = yaml.safe_load((REPO / "contracts/plugins/v0/fixtures/manifests/valid/ingestion.yaml").read_text())
        manifest["configuration"] = {
            "schema": {
                "type": "object",
                "additionalProperties": False,
                "properties": {"mode": {"type": "string"}},
            }
        }
        self.path = Path(self.directory.name) / "quivr-plugin.yaml"
        self.path.write_text(yaml.safe_dump(manifest))
        self.plugin = Plugin(self.path)
        self.segment_request = {
            "invocation_id": "segment-1",
            "idempotency_key": "key-1",
            "contribution": "ingestion",
            "organization_id": "org",
            "configuration": {},
            "version": {"corpus_id": "corpus", "record_id": "record", "record_version_id": "version"},
            "parts": [{"key": "body", "role": "body", "text": "hello world"}],
            "spaces": ["example.words.small"],
        }
        self.query_request = {
            "invocation_id": "query-1",
            "contribution": "ingestion",
            "organization_id": "org",
            "configuration": {},
            "space": "example.words.small",
            "query": {"modality": "text", "text": "hello"},
        }

    def invoke(self, path, request):
        return self.plugin.handle("POST", path, json.dumps(request).encode())

    def test_normative_response_cases_match_the_contract_oracle(self):
        index = json.loads((REPO / "contracts/plugins/v0/fixtures/index.json").read_text())
        cases = [
            case for case in index["cases"]
            if case["schema"] in {
                "ingestion-segment-and-embed-response.schema.json",
                "ingestion-embed-query-response.schema.json",
            }
        ]
        self.assertGreater(len(cases), 1)
        for case in cases:
            with self.subTest(case=case["file"]):
                plugin = Plugin(REPO / "contracts/plugins/v0/fixtures" / case["manifest"])
                request = json.loads((REPO / "contracts/plugins/v0/fixtures" / case["request"]).read_text())
                response = json.loads((REPO / "contracts/plugins/v0/fixtures" / case["file"]).read_text())
                schema = case["schema"]
                seen = []
                if schema == "ingestion-segment-and-embed-response.schema.json":
                    def segment(typed_request):
                        seen.append(typed_request)
                        return response
                    plugin.segment_and_embed(segment)
                    path = SEGMENT
                else:
                    def query(typed_request):
                        seen.append(typed_request)
                        return response
                    plugin.embed_query(query)
                    path = QUERY
                reply = plugin.handle("POST", path, json.dumps(request).encode())
                self.assertEqual(len(seen), 1)
                typed_request = seen[0]
                if path == SEGMENT:
                    self.assertIsInstance(typed_request, SegmentAndEmbedRequest)
                    if request["parts"]:
                        self.assertEqual(typed_request.parts[0].text, request["parts"][0]["text"])
                    else:
                        self.assertTrue(typed_request.blob_parts)
                        self.assertEqual(typed_request.blob_parts[0].blob_id, request["blob_parts"][0]["blob_id"])
                else:
                    self.assertIsInstance(typed_request, EmbedQueryRequest)
                    self.assertEqual(typed_request.space, request["space"])
                self.assertEqual(typed_request.to_dict(), request)
                self.assertEqual(reply.status == 200, case["valid"], reply.body)
                if not case["valid"]:
                    self.assertEqual(reply.body["code"], "invalid_response", reply.body)

    def test_pages_require_manifest_opt_in_before_dispatch(self):
        manifest = yaml.safe_load((REPO / "contracts/plugins/v0/fixtures/manifests/valid/ingestion-paged.yaml").read_text())
        manifest["contributions"]["ingestion"]["paging"] = False
        self.path.write_text(yaml.safe_dump(manifest))
        plugin = Plugin(self.path)
        @plugin.segment_and_embed
        def segment(_request):
            self.fail("undeclared paging reached the handler")
        request = json.loads((REPO / "contracts/plugins/v0/fixtures/requests/ingestion/page.json").read_text())
        reply = plugin.handle("POST", SEGMENT, json.dumps(request).encode())
        self.assertEqual((reply.status, reply.body["code"]), (400, "invalid_request"), reply.body)

    def test_unknown_space_is_rejected_before_the_handler_runs(self):
        @self.plugin.embed_query
        def query(request):
            self.fail("unknown space reached the handler")

        request = json.loads(json.dumps(self.query_request))
        request["space"] = "example.words.unknown"
        reply = self.invoke(QUERY, request)
        self.assertEqual((reply.status, reply.body["code"]), (400, "unknown_space"), reply.body)

    def test_provenance_bound_uses_stored_json_size(self):
        cases = [
            ("HTML-heavy provenance metadata", {"metadata": "<&" * 400}),
            ("Go fixed-float provenance exceeds stored 4 KiB", {"values": [1e-6] * 500}),
        ]
        for description, provenance in cases:
            with self.subTest(description=description):
                @self.plugin.segment_and_embed
                def segment(_request, provenance=provenance):
                    return {"segments": [{
                        "part_key": "body", "start": 0, "end": 5,
                        "vectors": {"example.words.small": [1, 0, 0, 0]},
                        "provenance": provenance,
                    }]}

                reply = self.invoke(SEGMENT, self.segment_request)
                self.assertEqual(reply.status, 500, reply.body)
                self.assertEqual(reply.body.get("code"), "invalid_response", reply.body)

    def test_multimodal_blob_regions_and_pre_020_rejection(self):
        # Pre-0.20 plugin must reject segments carrying region metadata.
        @self.plugin.segment_and_embed
        def segment_pre_020(_request):
            return {"segments": [{
                "part_key": "body", "start": 0, "end": 5,
                "region": {"coordinate_system": "normalized_bbox", "x": 0, "y": 0, "width": 1, "height": 1},
                "vectors": {"example.words.small": [1, 0, 0, 0]},
            }]}

        reply = self.invoke(SEGMENT, self.segment_request)
        self.assertEqual((reply.status, reply.body.get("code")), (500, "invalid_response"), reply.body)

        # 0.20 plugin accepts distinct normalized regions on a Blob Part and rejects duplicate/OOB regions.
        mm_plugin = Plugin(REPO / "contracts/plugins/v0/fixtures/manifests/valid/ingestion-multimodal.yaml")
        mm_req = json.loads((REPO / "contracts/plugins/v0/fixtures/requests/ingestion/segment-and-embed-blob.json").read_text())

        @mm_plugin.segment_and_embed
        def segment_valid(_request):
            return {"segments": [
                {
                    "part_key": "image", "start": 0, "end": 0,
                    "region": {"coordinate_system": "normalized_bbox", "x": 0.0, "y": 0.0, "width": 0.5, "height": 0.5},
                    "vectors": {"example.vision.image": [1, 0, 0, 0]},
                },
                {
                    "part_key": "image", "start": 0, "end": 0,
                    "region": {"coordinate_system": "normalized_bbox", "x": 0.5, "y": 0.0, "width": 0.5, "height": 0.5},
                    "vectors": {"example.vision.image": [0, 1, 0, 0]},
                },
            ]}

        ok_reply = mm_plugin.handle("POST", SEGMENT, json.dumps(mm_req).encode())
        self.assertEqual(ok_reply.status, 200, ok_reply.body)

        @mm_plugin.segment_and_embed
        def segment_dup(_request):
            r = {"coordinate_system": "normalized_bbox", "x": 0.0, "y": 0.0, "width": 0.5, "height": 0.5}
            return {"segments": [
                {"part_key": "image", "start": 0, "end": 0, "region": r, "vectors": {"example.vision.image": [1, 0, 0, 0]}},
                {"part_key": "image", "start": 0, "end": 0, "region": r, "vectors": {"example.vision.image": [0, 1, 0, 0]}},
            ]}

        dup_reply = mm_plugin.handle("POST", SEGMENT, json.dumps(mm_req).encode())
        self.assertEqual((dup_reply.status, dup_reply.body.get("code")), (500, "invalid_response"), dup_reply.body)

    def test_vectors_reject_non_finite_bools_strings_and_wrong_types(self):
        cases = {
            "nan": [float("nan"), 0, 0, 0],
            "positive_inf": [float("inf"), 0, 0, 0],
            "negative_inf": [float("-inf"), 0, 0, 0],
            "bool": [True, 0, 0, 0],
            "string": ["bad", 0, 0, 0],
            "wrong_type": "not-a-vector",
        }
        for label, vector in cases.items():
            with self.subTest(case=label, route="segment"):
                @self.plugin.segment_and_embed
                def segment(_request, vector=vector):
                    return {"segments": [{
                        "part_key": "body", "start": 0, "end": 5,
                        "vectors": {"example.words.small": vector},
                    }]}

                reply = self.invoke(SEGMENT, self.segment_request)
                self.assertEqual((reply.status, reply.body.get("code")), (500, "invalid_response"), reply.body)

            with self.subTest(case=label, route="query"):
                @self.plugin.embed_query
                def query(_request, vector=vector):
                    return {"vector": vector}

                reply = self.invoke(QUERY, self.query_request)
                self.assertEqual((reply.status, reply.body.get("code")), (500, "invalid_response"), reply.body)

    def test_successful_response_is_encoded_once(self):
        import quivr_plugin.ingestion as ingestion_module
        import quivr_plugin.server as server_module

        @self.plugin.segment_and_embed
        def segment(_request):
            return {"segments": [{
                "part_key": "body", "start": 0, "end": 5,
                "vectors": {"example.words.small": [1, 0, 0, 0]},
            }]}

        encoded = []
        real_encoded = ingestion_module._encoded

        def counting_encoded(value):
            encoded.append(value)
            return real_encoded(value)

        with mock.patch.object(ingestion_module, "_encoded", side_effect=counting_encoded), \
                mock.patch.object(server_module.json, "dumps", wraps=server_module.json.dumps) as dumps:
            reply = self.invoke(SEGMENT, self.segment_request)

        self.assertEqual(reply.status, 200, reply.body)
        self.assertEqual(len(encoded), 1)
        self.assertIsNotNone(reply._payload)
        self.assertEqual(reply.encode(), reply._payload)
        body_encodes = [call for call in dumps.call_args_list
                        if call.args and isinstance(call.args[0], dict) and "segments" in call.args[0]]
        self.assertEqual(len(body_encodes), 1, "ingestion HTTP response must serialize JSON only once")

    def test_vector_elision_preserves_exact_schema_errors(self):
        from quivr_plugin.schema import protocol_errors

        document = {"segments": [{
            "part_key": "body", "start": 0, "end": 5,
            "vectors": {"example.words.small": [0.25] * 768},
        }]}
        self.assertEqual(protocol_errors("ingestion-segment-and-embed-response.schema.json", document), [])
        self.assertEqual(len(document["segments"][0]["vectors"]["example.words.small"]), 768)

        container_bad = {"segments": [{
            "part_key": "body", "start": 0, "end": 5, "extra": True,
            "vectors": {"example.words.small": [0.25, 0.75]},
        }]}
        problems = protocol_errors("ingestion-segment-and-embed-response.schema.json", container_bad)
        self.assertTrue(problems)
        self.assertNotIn("[0.0]", "; ".join(problems))

    def test_paired_benchmark_elides_vectors_and_encodes_once(self):
        chunks, dimensions = 64, 768
        manifest = yaml.safe_load((REPO / "contracts/plugins/v0/fixtures/manifests/valid/ingestion.yaml").read_text())
        manifest["configuration"] = {
            "schema": {"type": "object", "additionalProperties": False, "properties": {"mode": {"type": "string"}}},
        }
        manifest["contributions"]["ingestion"]["spaces"] = {
            "bench.space": {
                "version": "1", "model": "bench/model", "dimensions": dimensions,
                "metric": "dot", "indexes": ["text"], "query_modalities": ["text"],
            },
        }
        manifest["contributions"]["ingestion"]["limits"] = {"max_segments": 1024, "max_response_bytes": 16 << 20}
        path = Path(self.directory.name) / "bench.yaml"
        path.write_text(yaml.safe_dump(manifest))
        plugin = Plugin(path)
        text = "".join(f"{index:010d}" for index in range(chunks))
        segments = [{
            "part_key": "body", "start": index * 10, "end": index * 10 + 10,
            "vectors": {"bench.space": [0.01 * (index + 1)] * dimensions},
        } for index in range(chunks)]

        @plugin.segment_and_embed
        def segment(_request):
            return {"segments": segments}

        request = {
            "invocation_id": "bench", "idempotency_key": "bench", "contribution": "ingestion",
            "organization_id": "org", "configuration": {},
            "version": {"corpus_id": "corpus", "record_id": "record", "record_version_id": "version"},
            "parts": [{"key": "body", "role": "body", "text": text}],
            "spaces": ["bench.space"],
        }
        body = json.dumps(request).encode()
        reply = plugin.handle("POST", SEGMENT, body)
        self.assertEqual(reply.status, 200, reply.body)
        document = {"segments": segments}
        _legacy_response_path(plugin.manifest, document)

        after, before = [], []
        for _ in range(5):
            started = time.perf_counter()
            reply = plugin.handle("POST", SEGMENT, body)
            after.append(time.perf_counter() - started)
            self.assertEqual(reply.status, 200, reply.body)
            started = time.perf_counter()
            _legacy_response_path(plugin.manifest, document)
            before.append(time.perf_counter() - started)

        before_ms = statistics.median(before) * 1000
        after_ms = statistics.median(after) * 1000
        print(f"64 chunks x 768-d: before {before_ms:.1f} ms/call, after {after_ms:.1f} ms/call, "
              f"saved {before_ms - after_ms:.1f} ms/call")
        self.assertGreaterEqual(before_ms - after_ms, 20.0,
                                f"expected at least 20 ms saved, before {before_ms:.1f} after {after_ms:.1f}")


if __name__ == "__main__":
    unittest.main()
