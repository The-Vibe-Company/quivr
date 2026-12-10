"""Deterministic parity checks for the credential redaction fast paths."""
import logging
import random
import sys
import types
import unittest
from unittest import mock

from quivr_plugin.credential import REDACTED, Credential, CredentialLogger


def legacy_redact(credential: Credential, text: str) -> str:
    """The previous per-secret replace loop, kept to prove output parity."""
    for secret in credential._secrets:
        text = text.replace(secret, REDACTED)
    return text


class RedactionTest(unittest.TestCase):
    def test_longest_secret_wins_when_secrets_overlap(self):
        credential = Credential({"short": "xyzw", "long": "wxyzab"})
        self.assertEqual(credential.redact("a wxyzab b xyzw c"), "a [redacted] b [redacted] c")
        self.assertEqual(credential.redact("wxyzab"), "[redacted]")

    def test_secret_containing_another_is_scrubbed_whole(self):
        cases = [
            (["secret", "secret123"], "a secret123 b secret c", "a [redacted] b [redacted] c"),
            (["tok-inner-tok", "inner"], "x tok-inner-tok inner", "x [redacted] [redacted]"),
            (["abcdefgh", "efgh"], "abcdefghefgh", "[redacted][redacted]"),
            (["k3y-alpha", "k3y-beta"], "k3y-alphak3y-betak3y-alpha", "[redacted][redacted][redacted]"),
        ]
        for values, text, expected in cases:
            with self.subTest(values=values):
                credential = Credential({"values": values})
                self.assertEqual(credential.redact(text), expected)
                self.assertEqual(credential.redact(text), legacy_redact(credential, text))

    def test_regex_metacharacters_are_matched_literally(self):
        for secret in ("a+b.(c)", "x|y*[z]", r"back\slash$", "^start?end$", "(group)[]{}"):
            with self.subTest(secret=secret):
                credential = Credential({"token": secret})
                text = f"before {secret} after"
                self.assertEqual(credential.redact(text), f"before {REDACTED} after")
                self.assertEqual(credential.redact(text), legacy_redact(credential, text))
                self.assertEqual(credential.redact(text.replace(secret, "safe")), text.replace(secret, "safe"))

    def test_json_and_repr_escaped_forms_are_redacted(self):
        secret = 'pa"ss\\word'
        credential = Credential({"token": secret})
        text = '{"p":"pa\\"ss\\\\word"} raw pa"ss\\word'
        self.assertEqual(credential.redact(text), '{"p":"[redacted]"} raw [redacted]')
        self.assertEqual(credential.redact(text), legacy_redact(credential, text))

        unicode = Credential({"token": "caf\u00e9\U0001F680"})
        text = '"caf\\u00e9\\ud83d\\ude80" and caf\u00e9\U0001F680'
        self.assertEqual(unicode.redact(text), '"[redacted]" and [redacted]')

    def test_empty_short_and_missing_secrets_do_not_change_text(self):
        for credential in (Credential(None), Credential({}), Credential({"tiny": "abc", "blank": ""})):
            for text in ("", "no secret here", "abc"):
                with self.subTest(credential=credential._secrets, text=text):
                    self.assertIs(credential.redact(text), text)

    def test_clean_text_keeps_identity_and_empty_input_is_unchanged(self):
        credential = Credential({"token": "secret-token"})
        for text in ("", "nothing to see"):
            with self.subTest(text=text):
                self.assertIs(credential.redact(text), text)

    def test_random_overlapping_secrets_never_leak(self):
        rng = random.Random(1)
        alphabet = "xyz01"

        def word(length):
            return "".join(rng.choice(alphabet) for _ in range(length))

        for _ in range(500):
            values = [word(4 + rng.randrange(5)) for _ in range(1 + rng.randrange(4))]
            if len(values) > 1 and rng.randrange(3) == 0:
                base = rng.choice(values)
                values.append(base + word(rng.randrange(3)))
                values.append(word(rng.randrange(3)) + base[: len(base) // 2 + 2])
            credential = Credential({"values": values})
            text = "".join(rng.choice([rng.choice(credential._secrets), word(rng.randrange(6))])
                           for _ in range(rng.randrange(8)))
            redacted = credential.redact(text)
            for secret in credential._secrets:
                self.assertNotIn(secret, redacted)


class RedactValueTest(unittest.TestCase):
    def test_nested_containers_are_redacted_and_tuples_become_lists_when_changed(self):
        credential = Credential({"token": "secret-token"})
        value = {
            "list": ["secret-token", 1],
            "tuple": ("secret-token", {"nested": "secret-token"}),
            "credential": Credential({"token": "secret-token"}),
            "number": 2.5,
        }
        self.assertEqual(credential.redact_value(value), {
            "list": [REDACTED, 1],
            "tuple": [REDACTED, {"nested": REDACTED}],
            "credential": REDACTED,
            "number": 2.5,
        })

    def test_unchanged_values_keep_their_identity(self):
        credential = Credential({"token": "secret-token"})
        mapping = {"safe": [1, (2, 3)]}
        sequence = [1, ("safe", 3)]
        pair = ("safe", 4)
        for value in (mapping, sequence, pair):
            with self.subTest(value=value):
                self.assertIs(credential.redact_value(value), value)

    def test_keyless_values_are_returned_untouched(self):
        for credential in (Credential(None), Credential({}), Credential({"pin": "123"})):
            for value in ("text", ["text"], ("text",), {"text": ("text",)}, 3, True, None):
                with self.subTest(credential=credential._secrets, value=value):
                    self.assertIs(credential.redact_value(value), value)

    def test_empty_secret_redactors_redact_nested_and_top_level_credentials(self):
        secret_cred = Credential({"token": "secret-token"})
        for credential in (Credential(None), Credential({}), Credential({"pin": "123"})):
            with self.subTest(credential=credential._value):
                self.assertEqual(credential.redact_value(secret_cred), REDACTED)

                mapping = {"cred": secret_cred, "safe": "ok"}
                self.assertEqual(credential.redact_value(mapping), {"cred": REDACTED, "safe": "ok"})
                self.assertIs(mapping["cred"], secret_cred)

                items = [secret_cred, 1]
                self.assertEqual(credential.redact_value(items), [REDACTED, 1])
                self.assertIs(items[0], secret_cred)

                pair = (secret_cred, 2)
                redacted_pair = credential.redact_value(pair)
                self.assertEqual(redacted_pair, [REDACTED, 2])
                self.assertIsInstance(redacted_pair, list)

                deep = {"a": [{"b": (secret_cred, "ok")}]}
                self.assertEqual(credential.redact_value(deep), {"a": [{"b": [REDACTED, "ok"]}]})

                proxy = types.MappingProxyType({"cred": secret_cred})
                self.assertEqual(credential.redact_value(proxy), {"cred": REDACTED})

                self.assertEqual(credential.redact_value({1: "a"}), {"1": "a"})
                self.assertEqual(credential.redact_value(b"raw"), "b'raw'")

    def test_scalar_and_non_json_values_match_the_old_contract(self):
        credential = Credential({"token": "secret-token"})
        for value in (None, True, False, 0, 3, 2.5):
            self.assertIs(credential.redact_value(value), value)
        self.assertEqual(credential.redact_value(b"secret-token"), "b'[redacted]'")
        self.assertEqual(credential.redact_value({("secret-token",): 1}), {"('[redacted]',)": 1})


class Destination:
    name = "credential-test"
    level = logging.DEBUG

    def __init__(self):
        self.records = []

    def getEffectiveLevel(self):
        return self.level

    def handle(self, record):
        self.records.append(record)


class CredentialLoggerTest(unittest.TestCase):
    def make_logger(self, credential, invocation_id="invocation-secret"):
        destination = Destination()
        with mock.patch("quivr_plugin.credential.logging.getLogger", return_value=destination):
            logger = CredentialLogger(credential, invocation_id)
        return logger, destination

    def record(self, msg, args=(), extra=None, exc_info=None):
        record = logging.LogRecord("source", logging.INFO, __file__, 1, msg, args, exc_info)
        for key, value in (extra or {}).items():
            setattr(record, key, value)
        return record

    def test_handle_redacts_message_args_extras_and_tracebacks(self):
        secret = "secret-token"
        credential = Credential({"token": secret})
        logger, destination = self.make_logger(credential, f"run-{secret}")
        try:
            raise RuntimeError(f"failed with {secret}")
        except RuntimeError:
            record = self.record("token %s", (secret,), {
                "nested": {"value": secret},
                "tuple": (secret, 7),
                "count": 3,
                "credential": Credential({"token": secret}),
            }, exc_info=sys.exc_info())
        original_msg, original_args, original_nested = record.msg, record.args, record.nested
        logger.handle(record)
        safe = destination.records[0]
        self.assertEqual(safe.msg, f"token {REDACTED}")
        self.assertEqual(safe.args, ())
        self.assertEqual(safe.nested, {"value": REDACTED})
        self.assertEqual(safe.tuple, [REDACTED, 7])
        self.assertEqual(safe.count, 3)
        self.assertEqual(safe.credential, REDACTED)
        self.assertEqual(safe.invocation_id, f"run-{REDACTED}")
        self.assertIsNone(safe.exc_info)
        self.assertIn(REDACTED, safe.exc_text)
        self.assertNotIn(secret, safe.exc_text)
        self.assertEqual(record.msg, original_msg)
        self.assertEqual(record.args, original_args)
        self.assertEqual(record.nested, original_nested)

    def test_keyless_handle_normalizes_message_and_keeps_clean_fields(self):
        logger, destination = self.make_logger(Credential(None), "run-1")
        nested = ("safe", 1)
        record = self.record("count %s", (5,), {"nested": nested, "count": 3})
        logger.handle(record)
        safe = destination.records[0]
        self.assertEqual(safe.msg, "count 5")
        self.assertEqual(safe.args, ())
        self.assertIs(safe.nested, nested)
        self.assertEqual(safe.count, 3)
        self.assertEqual(safe.invocation_id, "run-1")
        self.assertEqual(record.msg, "count %s")
        self.assertEqual(record.args, (5,))

    def test_empty_secret_logger_redacts_credentials_and_normalizes_record(self):
        secret_cred = Credential({"token": "secret-token"})
        for credential in (Credential(None), Credential({}), Credential({"pin": "123"})):
            with self.subTest(credential=credential._value):
                logger, destination = self.make_logger(credential, "run-1")
                clean_tuple = ("safe", 3)
                try:
                    raise RuntimeError("boom")
                except RuntimeError:
                    record = self.record(
                        "cred=%s count=%d",
                        (secret_cred, 2),
                        {
                            "credential": secret_cred,
                            "nested_dict": {"cred": secret_cred, "ok": "x"},
                            "nested_list": [secret_cred, 1],
                            "nested_tuple": (secret_cred, 2),
                            "clean_tuple": clean_tuple,
                            "count": 4,
                        },
                        exc_info=sys.exc_info(),
                    )
                original_msg, original_args, original_exc_info = record.msg, record.args, record.exc_info
                logger.handle(record)
                safe = destination.records[0]
                self.assertEqual(safe.msg, f"cred={REDACTED} count=2")
                self.assertEqual(safe.args, ())
                self.assertIsNone(safe.exc_info)
                self.assertIsNotNone(safe.exc_text)
                self.assertIn("RuntimeError: boom", safe.exc_text)
                self.assertEqual(safe.credential, REDACTED)
                self.assertEqual(safe.nested_dict, {"cred": REDACTED, "ok": "x"})
                self.assertEqual(safe.nested_list, [REDACTED, 1])
                self.assertEqual(safe.nested_tuple, [REDACTED, 2])
                self.assertIs(safe.clean_tuple, clean_tuple)
                self.assertEqual(safe.count, 4)
                self.assertEqual(safe.invocation_id, "run-1")
                self.assertEqual(record.msg, original_msg)
                self.assertEqual(record.args, original_args)
                self.assertIs(record.exc_info, original_exc_info)
                self.assertIs(record.credential, secret_cred)

    def test_keyed_clean_record_keeps_non_string_fields_untouched(self):
        logger, destination = self.make_logger(Credential({"token": "secret-token"}), "run-1")
        nested = {"safe": ("still", 2)}
        record = self.record("clean", (), {"nested": nested, "count": 3})
        logger.handle(record)
        safe = destination.records[0]
        self.assertIs(safe.nested, nested)
        self.assertIs(safe.count, 3)
        self.assertEqual(safe.invocation_id, "run-1")


if __name__ == "__main__":
    unittest.main()
