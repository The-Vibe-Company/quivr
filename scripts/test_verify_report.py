"""Redaction replaces overlapping secrets in one pass and leaves clean artifacts alone."""
import pathlib
import tempfile
import unittest
from unittest import mock

import verify_report as vr


class Redaction(unittest.TestCase):
    def test_longest_secret_wins_when_secrets_overlap(self):
        self.assertEqual(vr.redact_text('xabcdx', ['abc', 'abcd']), 'x[REDACTED]x')

    def test_secrets_are_matched_literally(self):
        self.assertEqual(vr.redact_text('x a+b.(c) y and aaab', ['a+b.(c)']), 'x [REDACTED] y and aaab')

    def test_empty_secrets_leave_text_unchanged(self):
        self.assertEqual(vr.redact_text('secret a+b.(c)', []), 'secret a+b.(c)')

    def test_clean_tree_is_not_rewritten(self):
        with tempfile.TemporaryDirectory() as directory:
            log = pathlib.Path(directory, 'api.log')
            log.write_text('no generated secrets here')
            with mock.patch.object(pathlib.Path, 'write_text') as write_text:
                self.assertEqual(vr.redact_tree(directory, ['a' * 32]), [])
                write_text.assert_not_called()
            self.assertEqual(log.read_text(), 'no generated secrets here')

    def test_tree_without_secrets_is_not_rewritten(self):
        with tempfile.TemporaryDirectory() as directory:
            log = pathlib.Path(directory, 'api.log')
            log.write_text('anything')
            with mock.patch.object(pathlib.Path, 'write_text') as write_text:
                self.assertEqual(vr.redact_tree(directory, []), [])
                write_text.assert_not_called()


if __name__ == '__main__':
    unittest.main()
