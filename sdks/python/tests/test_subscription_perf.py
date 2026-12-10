"""Deterministic parity checks for the subscription response fast paths."""
import unittest
from unittest import mock

from quivr_plugin._json import storage_encoded
from quivr_plugin.models import (
    EvaluatedRecord,
    Evaluation,
    RecordPart,
    SubscriptionRef,
    SubscriptionRequest,
)
from quivr_plugin.subscription import (
    MAX_EVIDENCE_DETAILS_BYTES,
    SubscriptionInvocation,
    _go_json_size,
    response_problems,
)


def make_request(ids, *, part_keys=("title", "body")):
    record = EvaluatedRecord(
        corpus_id="corpus",
        record_id="record",
        record_version_id="version",
        enriched=True,
        parts=[RecordPart(key=key, role="body", text="text") for key in part_keys],
    )
    evaluations = [
        Evaluation(
            id=ident,
            expression={"kind": "substring", "text": "text"},
            configuration={},
            subscriptions=[
                SubscriptionRef(
                    subscription_id="subscription",
                    subscription_version_id="subscription-version",
                    saved_query_id="query",
                    saved_query_version_id="query-version",
                )
            ],
        )
        for ident in ids
    ]
    return SubscriptionRequest(
        invocation_id="invocation",
        idempotency_key="key",
        organization_id="organization",
        record=record,
        evaluations=evaluations,
        configuration={},
    )


class GoJsonSizeTest(unittest.TestCase):
    def test_matches_the_go_storage_encoding_across_value_kinds(self):
        values = [
            "",
            "plain ascii text",
            "<>&\u2028\u2029",
            "café 🚀 日本語 \"quoted\" \\slash\\ \x00\x1f\x7f",
            "\b\f\n\r\t",
            "\U0001F680" * 8,
            [],
            {},
            (1, "two", 3.5),
            [1, 2.5, "<&>", None, True, False],
            {"a": 1, "b": [1, 2.5, "<&>"], "c": {"d": 1e-7, "e": None, "f": True}},
            {"": "", "x": [], "y": {}, "z": None},
            {1: "int-key", 1.5: "float-key", True: "bool-key", None: "none"},
            {2**53 + 1: "rounded?", 10**21: "exponent", 10**20: "fixed"},
            0,
            -1,
            2**53,
            2**53 + 1,
            10**20,
            10**21,
            1.5,
            1e-7,
            1e-6,
            1e20,
            1e21,
            1e22,
            -0.0,
        ]
        for value in values:
            with self.subTest(value=repr(value)):
                self.assertEqual(_go_json_size(value), len(storage_encoded(value)))

    def test_literal_go_escape_sizes(self):
        cases = {
            "<>&\u2028\u2029": b'"\\u003c\\u003e\\u0026\\u2028\\u2029"',
            "café 🚀 日本語": '"café 🚀 日本語"'.encode(),
            "quote \" backslash \\": b'"quote \\" backslash \\\\"',
            "control \x00\x1f \x7f": b'"control \\u0000\\u001f \x7f"',
        }
        for value, expected in cases.items():
            with self.subTest(value=repr(value)):
                self.assertEqual(_go_json_size(value), len(expected))

    def test_error_parity_for_unsupported_and_circular_values(self):
        circular = []
        circular.append(circular)
        mapping = {}
        mapping["self"] = mapping
        for value in (object(), {object(): 1}, {"x": object()}, circular, mapping):
            with self.subTest(value=type(value).__name__):
                with self.assertRaises(Exception) as expected:
                    len(storage_encoded(value))
                with self.assertRaises(type(expected.exception)) as actual:
                    _go_json_size(value)
                self.assertEqual(str(actual.exception), str(expected.exception))


class ResponseProblemsTest(unittest.TestCase):
    def test_large_batch_reports_duplicates_unknown_and_missing_in_order(self):
        ids = [f"e{i}" for i in range(1500)]
        request = make_request(ids)
        decisions = [{"id": ident, "decision": "no_match"} for ident in ids[:-1]]
        decisions.extend([
            {"id": ids[0], "decision": "no_match"},
            {"id": "not-requested", "decision": "no_match"},
        ])
        self.assertEqual(response_problems(request, {"decisions": decisions}), [
            f"/decisions/{len(ids) - 1}/id: evaluation {ids[0]!r} is answered more than once",
            f"/decisions/{len(ids)}/id: evaluation {'not-requested'!r} was not requested",
            f"/decisions: evaluation {ids[-1]!r} is not answered",
        ])

    def test_evidence_details_budget_uses_go_escaping_at_the_boundary(self):
        request = make_request(["e1"])

        def response(details):
            return {"decisions": [{
                "id": "e1",
                "decision": "match",
                "evidence": {"explanation": "found", "details": details},
            }]}

        exact = "x" * (MAX_EVIDENCE_DETAILS_BYTES - 8)
        self.assertEqual(_go_json_size({"p": exact}), MAX_EVIDENCE_DETAILS_BYTES)
        self.assertEqual(response_problems(request, response({"p": exact})), [])
        self.assertEqual(response_problems(request, response({"p": exact + "x"})), [
            f"/decisions/0/evidence/details: more than {MAX_EVIDENCE_DETAILS_BYTES} bytes of JSON",
        ])

        escaped = "<" * 3000
        self.assertLess(len(escaped), MAX_EVIDENCE_DETAILS_BYTES)
        self.assertGreater(_go_json_size({"p": escaped}), MAX_EVIDENCE_DETAILS_BYTES)
        self.assertEqual(response_problems(request, response({"p": escaped})), [
            f"/decisions/0/evidence/details: more than {MAX_EVIDENCE_DETAILS_BYTES} bytes of JSON",
        ])

    def test_nul_and_part_key_checks_keep_their_order(self):
        request = make_request(["e1"])
        response = {"decisions": [{
            "id": "e1",
            "decision": "match",
            "evidence": {
                "explanation": "found",
                "part_keys": ["unknown"],
                "details": {"nested": ["bad\x00"]},
            },
        }]}
        self.assertEqual(response_problems(request, response), [
            "/decisions/0/evidence/part_keys/0: 'unknown' is not a Part of the record",
            "/decisions/0/evidence: contains a NUL character",
        ])


class InvocationRecordCacheTest(unittest.TestCase):
    def test_field_converts_the_record_once_per_invocation(self):
        request = make_request(["e1"])
        invocation = SubscriptionInvocation(request=request, manifest=object())
        with mock.patch.object(request.record, "to_dict", wraps=request.record.to_dict) as to_dict:
            self.assertEqual(invocation.field("/corpus_id"), "corpus")
            self.assertEqual(invocation.field("/source/namespace", "missing"), "missing")
            self.assertEqual(invocation.field("/parts/0/key"), "title")
            self.assertEqual(to_dict.call_count, 1)


if __name__ == "__main__":
    unittest.main()
