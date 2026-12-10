"""Checks for the hashed term denylist guard."""
import hashlib
import io
import pathlib
import subprocess
import tempfile
import unittest

if __package__:
    from . import denylist as d
else:
    import denylist as d

# Dummy terms used only by these tests.
TERMS = {d.digest('zorblax'), d.digest('acme widgets')}


class Tokens(unittest.TestCase):
    def test_splits_case_and_punctuation(self):
        self.assertEqual(
            d.tokens('ZorblaxPlugin plugin-zorblax zorblax.alerts XMLParser'),
            ['zorblax', 'plugin', 'plugin', 'zorblax', 'zorblax', 'alerts', 'xml', 'parser'],
        )


class Findings(unittest.TestCase):
    def matches(self, text):
        return [(line, term) for line, term in d.find_in_text(text, TERMS)]

    def test_single_term_in_any_form(self):
        for text in ('ZORBLAX', 'ZorBlax', 'Zorblax2026', 'plugin-zorblax/', 'the ZorblaxPlugin', 'id: zorblax.alerts'):
            self.assertEqual(self.matches(text), [(1, 'zorblax')], text)

    def test_two_word_term(self):
        self.assertEqual(self.matches('ok\nAcme  Widgets inc'), [(2, 'acme widgets')])
        self.assertEqual(self.matches('acme-widgets'), [(1, 'acme widgets')])

    def test_partial_words_and_clean_text_pass(self):
        self.assertEqual(self.matches('zorblaxes acme gadgets widgets'), [])

    def test_checksums_are_opaque(self):
        blob = 'Q2kLmNpRsT9Zorblax3xuVwQ2kLmNpRsTuVwQ2kLmNpRs='
        unpadded = 'Q2kLmNpRsT9Zorblax3xuVwQ2kLmNpRsTuVwQ2kLmNpR'
        mixed_hex = 'deadBEEF0123456789abcdefABCDEF0123456789deadBEEF'
        text = f'h1:9Zorblax3xQ2kLmNpRsTuVw= sha512-aZORBLAX1bQ2kLmNpRsTu "{blob}" "{unpadded}" "{mixed_hex}"'
        self.assertEqual(self.matches(text), [])
        self.assertTrue(d._is_opaque_blob(mixed_hex))
        self.assertTrue(d._is_opaque_blob(unpadded))

    def test_legacy_pre_nfkd_hash_still_matches(self):
        # Legacy pre-NFKD hash of "Zörblax" dropped "ö" and stored "z rblax".
        legacy_hash = hashlib.sha256((d.SALT + 'z rblax').encode()).hexdigest()
        self.assertEqual([(line, term) for line, term in d.find_in_text('Zörblax', {legacy_hash})], [(1, 'z rblax')])

    def test_folded_and_raw_bigrams_preserve_order_on_the_next_line(self):
        legacy_hash = hashlib.sha256((d.SALT + 'acm widgets').encode()).hexdigest()
        self.assertEqual(
            list(d.find_in_text('Acmé\nWidgets', TERMS | {legacy_hash})),
            [(2, 'acme widgets'), (2, 'acm widgets')],
        )

    def test_matches_repeat_on_every_line_in_stream_order(self):
        self.assertEqual(
            self.matches('Acme-Widgets Zörblax Zorblax\nAcme-Widgets Zörblax Zorblax\n'
                         'Ａｃｍｅ.Wi\u0301dgets ｚｏｒｂｌａｘ'),
            [(1, 'zorblax'), (1, 'acme widgets'),
             (2, 'zorblax'), (2, 'acme widgets'),
             (3, 'zorblax'), (3, 'acme widgets')],
        )

    def test_versioned_identifiers_and_paths_still_match(self):
        for text in ('internal/ZorblaxPlugin/v2', 'ZorblaxPluginV2Handler', 'github.com/org/ZorblaxDocs/tree/v2',
                     'docs/Zorblax2026Report.md', 'key=ZorblaxAlerts2',
                     'internal/adapters/ZorblaxPlugin/handlers/v2', 'ZorblaxPluginV2HandlerFactoryImplementation2x'):
            self.assertEqual(self.matches(text), [(1, 'zorblax')], text)
        self.assertEqual(self.matches('AcmeWidgetsV2Service'), [(1, 'acme widgets')])

    def test_digest_normalizes_the_term(self):
        self.assertEqual(d.digest('  Acme-Widgets '), d.digest('acme widgets'))
        self.assertEqual(d.digest('Zörblax'), d.digest('zorblax'))

    def test_diacritics_adjacent_line_bigrams_and_long_camelcase_ids_match(self):
        self.assertEqual(self.matches('Zörblax and Écme'), [(1, 'zorblax')])
        self.assertEqual(self.matches('Acmé\nWídgets'), [(2, 'acme widgets')])
        self.assertEqual(self.matches('Acme\n\nWidgets'), [])
        self.assertEqual(
            self.matches('Zorblax2026HandlerV2ServiceFactory2027Implementation'),
            [(1, 'zorblax')],
        )
        self.assertEqual(
            self.matches('AcmeWidgets2026HandlerV2ServiceFactory2027Impl'),
            [(1, 'acme widgets')],
        )


class Repository(unittest.TestCase):
    def test_scans_tracked_and_untracked_text_but_not_ignored_or_binary(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            subprocess.run(['git', 'init', '-q', tmp], check=True)
            (root / '.gitignore').write_text('ignored.txt\n')
            (root / 'tracked.md').write_text('clean\nzorblax\n')
            subprocess.run(['git', '-C', tmp, 'add', '.'], check=True)
            (root / 'untracked.md').write_text('Acme\nWídgets\nAcmé\nWidgets\nzorblax\n')
            (root / 'ignored.txt').write_text('zorblax\n')
            (root / 'image.bin').write_bytes(b'\x00zorblax')
            (root / 'Zörblax-notes.md').write_text('Acme\n\nWidgets\n')
            found = d.scan(root, TERMS)
        self.assertEqual(
            sorted((str(path), line, term) for path, line, term in found),
            [('Zörblax-notes.md', 0, 'zorblax'), ('tracked.md', 2, 'zorblax'),
             ('untracked.md', 2, 'acme widgets'), ('untracked.md', 4, 'acme widgets'),
             ('untracked.md', 5, 'zorblax')],
        )

    def test_denylist_file_ignores_comments(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = pathlib.Path(tmp) / 'list'
            path.write_text('# comment\n\n' + d.digest('zorblax') + '\n')
            self.assertEqual(d.load(path), {d.digest('zorblax')})


class WorkerParity(unittest.TestCase):
    def test_worker_paths_report_identical_findings_and_order(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            subprocess.run(['git', 'init', '-q', tmp], check=True)
            contents = {f'f{i:03}.txt': f'clean {i}\n' for i in range(150)}
            contents['f010.txt'] = 'clean\nZorblax\n'
            contents['f080.txt'] = 'Acme\nWídgets\n'
            legacy_hash = hashlib.sha256((d.SALT + 'z rblax').encode()).hexdigest()
            contents['f140.txt'] = 'Zörblax\n'
            for name, text in contents.items():
                (root / name).write_text(text)
            hashes = TERMS | {legacy_hash}
            single = d.scan(root, hashes, workers=1)
            multi = d.scan(root, hashes, workers=4)
        self.assertEqual(single, multi)
        self.assertEqual(
            [(path.name, line, term) for path, line, term in multi],
            [('f010.txt', 2, 'zorblax'), ('f080.txt', 2, 'acme widgets'),
             ('f140.txt', 1, 'zorblax'), ('f140.txt', 1, 'z rblax')],
        )

    def test_malformed_hashes_are_ignored(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            subprocess.run(['git', 'init', '-q', tmp], check=True)
            (root / 'file.txt').write_text('Zorblax\n')
            self.assertEqual(d.scan(root, {'not-hex', 'abc'}), [])


class Command(unittest.TestCase):
    def test_stdin_mode_reports_and_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = pathlib.Path(tmp) / 'list'
            path.write_text(d.digest('zorblax') + '\n')
            out = io.StringIO()
            code = d.main(['--denylist', str(path), '--stdin'], stdin=io.StringIO('a\nZorblax\n'), stdout=out)
            self.assertEqual(code, 1)
            self.assertEqual(
                out.getvalue(),
                '<stdin>:2: denylisted term "zorblax"\n'
                '1 denylisted occurrence(s); see scripts/denylist.py\n',
            )
            clean = d.main(['--denylist', str(path), '--stdin'], stdin=io.StringIO('fine'), stdout=io.StringIO())
            self.assertEqual(clean, 0)

    def test_hash_mode_prints_the_salted_normalized_digest(self):
        out = io.StringIO()
        code = d.main(['--hash', 'Ａｃｍｅ-Wídgets'], stdout=out)
        self.assertEqual(code, 0)
        self.assertEqual(out.getvalue(), hashlib.sha256(b'quivr-denylist:acme widgets').hexdigest() + '\n')


if __name__ == '__main__':
    unittest.main()
