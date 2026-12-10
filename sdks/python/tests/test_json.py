"""Storage JSON encoding: Go-compatible numbers, escaping and error parity."""
import json
import unittest
from json.encoder import _make_iterencode, encode_basestring
from unittest import mock

from quivr_plugin import _json
from quivr_plugin._json import _go_float, storage_encoded


def _reference_storage_encoded(value):
    wire = json.dumps(value, ensure_ascii=False, separators=(",", ":"), allow_nan=False)
    normalized = json.loads(wire, parse_int=float, parse_float=float)

    def floatstr(number):
        return _go_float(number)

    iterencode = _make_iterencode(
        {}, json.JSONEncoder().default, encode_basestring, None, floatstr,
        ":", ",", False, False, False,
    )
    encoded = "".join(iterencode(normalized, 0))
    encoded = (
        encoded.replace("<", r"\u003c")
        .replace(">", r"\u003e")
        .replace("&", r"\u0026")
        .replace("\u2028", r"\u2028")
        .replace("\u2029", r"\u2029")
    )
    return encoded.encode()


def _outcome(function, value):
    try:
        return ("value", function(value))
    except Exception as error:
        return ("error", type(error), str(error))


class GoNumberFormatting(unittest.TestCase):
    def test_float_formatting_matches_go(self):
        cases = [
            (0.0, b"0"),
            (-0.0, b"-0"),
            (1.0, b"1"),
            (-1.0, b"-1"),
            (1.5, b"1.5"),
            (1e-7, b"1e-7"),
            (1e-6, b"0.000001"),
            (1e20, b"100000000000000000000"),
            (1e21, b"1e+21"),
            (1e22, b"1e+22"),
            (1.2345678901234567, b"1.2345678901234567"),
        ]
        for value, expected in cases:
            with self.subTest(value=value):
                self.assertEqual(storage_encoded(value), expected)

    def test_integer_tokens_are_stored_as_float64(self):
        cases = [
            (1, b"1"),
            (-1, b"-1"),
            (2**53, b"9007199254740992"),
            (2**53 + 1, b"9007199254740992"),
            (10**20, b"100000000000000000000"),
            (10**21, b"1e+21"),
        ]
        for value, expected in cases:
            with self.subTest(value=value):
                self.assertEqual(storage_encoded(value), expected)

    def test_huge_integer_overflows_like_the_decoder(self):
        with self.assertRaises(ValueError) as caught:
            storage_encoded(10**400)
        self.assertEqual(str(caught.exception), "Out of range float values are not JSON compliant: inf")

    def test_non_finite_floats_are_rejected(self):
        for value in (float("inf"), float("-inf"), float("nan")):
            with self.subTest(value=value), self.assertRaises(ValueError) as caught:
                storage_encoded(value)
            self.assertEqual(
                str(caught.exception),
                "Out of range float values are not JSON compliant: " + repr(value),
            )


class StringEscaping(unittest.TestCase):
    def test_html_and_line_separators_are_escaped(self):
        self.assertEqual(
            storage_encoded("<>&\u2028\u2029"),
            b'"\\u003c\\u003e\\u0026\\u2028\\u2029"',
        )

    def test_keys_and_values_share_the_same_escaping(self):
        value = {"<": "a<b>c&d\u2028e\u2029"}
        self.assertEqual(
            storage_encoded(value),
            b'{"\\u003c":"a\\u003cb\\u003ec\\u0026d\\u2028e\\u2029"}',
        )

    def test_unicode_quotes_backslashes_and_controls(self):
        value = "café 🚀 日本語 \"quoted\" \\slash\\ \x00\x1f\x7f"
        self.assertEqual(
            storage_encoded(value),
            b'"caf\xc3\xa9 \xf0\x9f\x9a\x80 \xe6\x97\xa5\xe6\x9c\xac\xe8\xaa\x9e '
            b'\\"quoted\\" \\\\slash\\\\ \\u0000\\u001f\x7f"',
        )

    def test_plain_text_can_skip_escaping(self):
        value = "plain text without special characters"
        self.assertIs(_json._escape_html(value), value)


class KeyEncoding(unittest.TestCase):
    def test_string_keys_keep_insertion_order(self):
        self.assertEqual(storage_encoded({"b": 1, "a": 2}), b'{"b":1,"a":2}')

    def test_non_string_keys_match_the_reference_pipeline(self):
        value = {2: "two", 1.5: "one-half", True: "yes", None: "none"}
        self.assertEqual(
            storage_encoded(value),
            b'{"2":"two","1.5":"one-half","true":"yes","null":"none"}',
        )

    def test_integer_keys_are_not_rounded(self):
        value = {2**53 + 1: "v", 10**21: "w"}
        self.assertEqual(
            storage_encoded(value),
            b'{"9007199254740993":"v","1000000000000000000000":"w"}',
        )


class Equivalence(unittest.TestCase):
    def test_edge_cases_match_the_reference_pipeline(self):
        class IntSubclass(int):
            def __repr__(self):
                return "custom-int"

            def __float__(self):
                return 42.0

        class FloatSubclass(float):
            def __repr__(self):
                return "custom-float"

            def __float__(self):
                return 99.0

        values = [
            0,
            1,
            -1,
            2**53 + 1,
            10**21,
            10**400,
            -10**400,
            1.5,
            1e-7,
            1e-6,
            1e21,
            -0.0,
            float("inf"),
            float("-inf"),
            float("nan"),
            "<>&\u2028\u2029 café 🚀 \"quoted\" \\slash\\ \x00\x1f\x7f",
            {"a": 1, "b": [1, 2.5, "<&>"], "c": {"d": 1e-7, "e": None, "f": True}},
            [1, 2, 3],
            (1, "x"),
            {1: "int-key", 1.5: "float-key", True: "bool-key"},
            {2**53 + 1: "rounded?", 10**21: "exponent", 10**400: "huge"},
            "\ud800",
            {"\ud800": "key"},
            IntSubclass(7),
            [IntSubclass(7)],
            {IntSubclass(7): 1},
            FloatSubclass(1.5),
            [FloatSubclass(1.5)],
            {FloatSubclass(1.5): 2},
            {"": "", "x": [], "y": {}, "z": None},
            [],
            {},
            "",
            None,
            True,
            False,
        ]
        for value in values:
            with self.subTest(value=repr(value)):
                self.assertEqual(
                    _outcome(storage_encoded, value),
                    _outcome(_reference_storage_encoded, value),
                )

    def test_nested_and_compact_documents_match_the_reference_pipeline(self):
        value = {
            "records": [
                {
                    "id": record,
                    "text": "café <b>bold</b> & stuff \u2028 line " * 3,
                    "score": [0.125, 1e-7, 1e21][record % 3],
                    "count": record,
                    "flags": [True, False, None],
                    "meta": {"a": 1, "b": 2.5, "c": "<&>"},
                }
                for record in range(20)
            ]
        }
        self.assertEqual(storage_encoded(value), _reference_storage_encoded(value))


class ErrorParity(unittest.TestCase):
    def assert_same_error(self, value):
        with self.assertRaises(Exception) as expected:
            _reference_storage_encoded(value)
        with self.assertRaises(type(expected.exception)) as actual:
            storage_encoded(value)
        self.assertEqual(str(actual.exception), str(expected.exception))

    def test_unsupported_values_and_keys_raise_the_same_errors(self):
        self.assert_same_error(object())
        self.assert_same_error({object(): 1})
        self.assert_same_error({"x": object()})

    def test_circular_references_raise_the_same_error(self):
        value = []
        value.append(value)
        self.assert_same_error(value)
        mapping = {}
        mapping["self"] = mapping
        self.assert_same_error(mapping)

    def test_lone_surrogates_raise_the_same_error(self):
        self.assert_same_error("\ud800")
        self.assert_same_error({"\ud800": "key"})


class NoJsonRoundTrip(unittest.TestCase):
    def test_storage_encoded_does_not_dump_or_load(self):
        with (
            mock.patch.object(_json.json, "dumps", side_effect=AssertionError("dumps called")),
            mock.patch.object(_json.json, "loads", side_effect=AssertionError("loads called")),
        ):
            self.assertEqual(
                storage_encoded({"a": [1, "<x>"]}),
                b'{"a":[1,"\\u003cx\\u003e"]}',
            )


if __name__ == "__main__":
    unittest.main()
