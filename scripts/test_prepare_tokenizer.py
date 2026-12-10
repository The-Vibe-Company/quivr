"""Pinned preparation owns downloads, cache integrity and the emitted settings."""
import contextlib
import hashlib
import io
import json
import pathlib
import subprocess
import tempfile
import threading
import unittest
from urllib.error import HTTPError
from unittest import mock

import prepare_tokenizer


class PrepareTokenizerTests(unittest.TestCase):
    def test_throttled_fetch_retries_after_header_and_offline_rejects_corruption(self):
        data = b'core tokenizer'
        digest = hashlib.sha256(data).hexdigest()
        profile = {**prepare_tokenizer.PROFILE, 'tokenizer_sha256': digest}
        url = f"https://huggingface.co/{profile['model_repository']}/resolve/{profile['model_revision']}/tokenizer.json"
        with tempfile.TemporaryDirectory() as tmp, \
                mock.patch.object(prepare_tokenizer, 'ROOT', pathlib.Path(tmp)), \
                mock.patch.object(prepare_tokenizer, 'PROFILE', profile), \
                mock.patch.object(prepare_tokenizer, 'prepare_runtime', return_value='/fixture/python'):
            target = pathlib.Path(tmp) / '.scratch/tokenizer/tokenizer.json'
            throttled = HTTPError(url, 429, 'Too Many Requests', {'Retry-After': '3'}, None)
            with mock.patch('urllib.request.urlopen', side_effect=[throttled, io.BytesIO(data)]) as request, \
                    mock.patch('time.sleep') as wait:
                self.assertEqual(prepare_tokenizer.prepare()['model'], str(target))
                self.assertEqual(request.call_count, 2)
                wait.assert_called_once_with(3)
            self.assertEqual(target.read_bytes(), data)
            with mock.patch('urllib.request.urlopen', side_effect=AssertionError('offline fetch')):
                prepare_tokenizer.prepare(offline=True)
                target.write_bytes(b'corrupt')
                with self.assertRaisesRegex(RuntimeError, 'invalid cached tokenizer'):
                    prepare_tokenizer.prepare(offline=True)

    def test_missing_asset_is_not_retried(self):
        with tempfile.TemporaryDirectory() as tmp:
            target = pathlib.Path(tmp) / 'tokenizer.json'
            missing = HTTPError('https://huggingface.co/example', 404, 'Not Found', {}, None)
            with mock.patch('urllib.request.urlopen', side_effect=missing) as request, \
                    self.assertRaises(HTTPError):
                prepare_tokenizer.prepare_asset('example/model', 'a' * 40, 'b' * 64, target, limit=64)
            request.assert_called_once()
            self.assertFalse(target.exists())

    def test_hosted_pins_download_only_requested_model_and_reuse_verified_cache(self):
        data = b'{"model": "external tokenizer"}'
        digest = hashlib.sha256(data).hexdigest()
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(prepare_tokenizer, 'ROOT', pathlib.Path(tmp)):
            root = pathlib.Path(tmp)
            python = root / '.scratch/tokenizer/venv/bin/python'
            python.parent.mkdir(parents=True)
            python.touch()
            with mock.patch('subprocess.run', return_value=subprocess.CompletedProcess([], 0)), \
                    mock.patch('urllib.request.urlopen', return_value=io.BytesIO(data)) as download:
                output = io.StringIO()
                with contextlib.redirect_stdout(output):
                    prepare_tokenizer.main(['--hosted', '--repository', 'example/model', '--revision', 'a' * 40,
                                            '--sha256', digest])
                config = json.loads(output.getvalue())
                self.assertEqual(config, {'python': str(python),
                                         'model': str(root / '.scratch/tokenizer' / (digest + '.json')),
                                         'sha256': digest})
                self.assertEqual(pathlib.Path(config['model']).read_bytes(), data)
                self.assertFalse((root / '.scratch/tokenizer/tokenizer.json').exists())
                download.assert_called_once_with('https://huggingface.co/example/model/resolve/' + 'a' * 40 + '/tokenizer.json', timeout=60)
            with mock.patch('subprocess.run', return_value=subprocess.CompletedProcess([], 0)), \
                    mock.patch('urllib.request.urlopen', side_effect=AssertionError('cache must be offline')):
                prepare_tokenizer.prepare_hosted('example/model', 'a' * 40, digest)
                prepare_tokenizer.prepare_hosted('model', 'a' * 40, digest)

    def test_bad_download_never_replaces_output_and_invalid_pins_fail_before_install(self):
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(prepare_tokenizer, 'ROOT', pathlib.Path(tmp)):
            target = pathlib.Path(tmp) / 'custom/tokenizer.json'
            target.parent.mkdir()
            target.write_bytes(b'existing tokenizer')
            python = pathlib.Path(tmp) / '.scratch/tokenizer/venv/bin/python'
            python.parent.mkdir(parents=True)
            python.touch()
            with mock.patch('subprocess.run', return_value=subprocess.CompletedProcess([], 0)), \
                    mock.patch('urllib.request.urlopen', return_value=io.BytesIO(b'wrong bytes')):
                with self.assertRaisesRegex(RuntimeError, 'checksum'):
                    prepare_tokenizer.prepare_hosted('example/model', 'a' * 40, 'b' * 64, target)
            self.assertEqual(target.read_bytes(), b'existing tokenizer')
            with mock.patch('subprocess.run', side_effect=AssertionError('invalid pins must not install')):
                for repository, revision, digest in [('https://example.org/model', 'a' * 40, 'b' * 64),
                                                      ('../model', 'a' * 40, 'b' * 64),
                                                      ('example/model', 'main', 'b' * 64),
                                                      ('example/model', 'a' * 40, 'bad')]:
                    with self.subTest(repository=repository, revision=revision, digest=digest), self.assertRaises(ValueError):
                        prepare_tokenizer.prepare_hosted(repository, revision, digest)
            with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                prepare_tokenizer.main(['--hosted'])

    def test_warm_asset_is_digested_as_a_stream(self):
        data = b'cached tokenizer' * 4096
        digest = hashlib.sha256(data).hexdigest()
        with tempfile.TemporaryDirectory() as tmp:
            target = pathlib.Path(tmp) / 'tokenizer.json'
            target.write_bytes(data)
            with mock.patch.object(pathlib.Path, 'read_bytes', side_effect=AssertionError('warm cache must stream')), \
                    mock.patch('urllib.request.urlopen', side_effect=AssertionError('warm cache must not fetch')):
                prepare_tokenizer.prepare_asset('example/model', 'a' * 40, digest, target, limit=len(data))
            self.assertEqual(target.read_bytes(), data)

    def test_warm_runtime_trusts_the_venv_version_stamp_before_importing(self):
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(prepare_tokenizer, 'ROOT', pathlib.Path(tmp)):
            root = pathlib.Path(tmp)
            venv = root / '.scratch/tokenizer/venv'
            python = venv / 'bin/python'
            python.parent.mkdir(parents=True)
            python.touch()
            (venv / 'pyvenv.cfg').write_text('home = /usr/bin\nversion = 3.12.3\n')
            metadata = venv / 'lib/python3.12/site-packages/tokenizers-0.23.2.dist-info/METADATA'
            metadata.parent.mkdir(parents=True)
            version = prepare_tokenizer.PROFILE['implementation_version']
            metadata.write_text(f'Metadata-Version: 2.1\nName: tokenizers\nVersion: {version}\n')
            with mock.patch('subprocess.run', side_effect=AssertionError('warm metadata must skip import check')):
                self.assertEqual(prepare_tokenizer.prepare_runtime(), python)
            metadata.write_text('Metadata-Version: 2.1\nName: tokenizers\nVersion: 0.0.0\n')
            with mock.patch('subprocess.run', return_value=subprocess.CompletedProcess([], 0)) as check:
                self.assertEqual(prepare_tokenizer.prepare_runtime(), python)
            check.assert_called_once()

    def test_stale_other_minor_metadata_is_not_trusted(self):
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(prepare_tokenizer, 'ROOT', pathlib.Path(tmp)):
            root = pathlib.Path(tmp)
            venv = root / '.scratch/tokenizer/venv'
            python = venv / 'bin/python'
            python.parent.mkdir(parents=True)
            python.touch()
            (venv / 'pyvenv.cfg').write_text('home = /usr/bin\nversion = 3.13.1\n')
            version = prepare_tokenizer.PROFILE['implementation_version']
            stale = venv / 'lib/python3.12/site-packages/tokenizers-0.23.2.dist-info/METADATA'
            stale.parent.mkdir(parents=True)
            stale.write_text(f'Metadata-Version: 2.1\nName: tokenizers\nVersion: {version}\n')
            (venv / 'lib/python3.13/site-packages').mkdir(parents=True)
            self.assertFalse(prepare_tokenizer._runtime_metadata_matches(python))
            with mock.patch('subprocess.run', return_value=subprocess.CompletedProcess([], 0)) as check:
                self.assertEqual(prepare_tokenizer.prepare_runtime(), python)
            check.assert_called_once()

    def test_metadata_only_reads_the_rfc822_header_section(self):
        with tempfile.TemporaryDirectory() as tmp:
            venv = pathlib.Path(tmp) / 'venv'
            python = venv / 'bin/python'
            python.parent.mkdir(parents=True)
            python.touch()
            (venv / 'pyvenv.cfg').write_text('version_info = 3.12.3.final.0\n')
            version = prepare_tokenizer.PROFILE['implementation_version']
            metadata = venv / 'lib/python3.12/site-packages/tokenizers-0.23.2.dist-info/METADATA'
            metadata.parent.mkdir(parents=True)
            metadata.write_text(f'Metadata-Version: 2.1\nName: tokenizers\nVersion: 0.0.0\n\nVersion: {version}\n')
            self.assertFalse(prepare_tokenizer._runtime_metadata_matches(python))

    def test_offline_missing_asset_fails_before_runtime_or_venv(self):
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(prepare_tokenizer, 'ROOT', pathlib.Path(tmp)):
            with mock.patch.object(prepare_tokenizer, 'prepare_runtime', side_effect=AssertionError('runtime must not run')), \
                    mock.patch('venv.EnvBuilder.create', side_effect=AssertionError('venv must not be created')):
                with self.assertRaisesRegex(RuntimeError, 'missing or invalid cached tokenizer'):
                    prepare_tokenizer.prepare(offline=True)
                with self.assertRaisesRegex(RuntimeError, 'missing or invalid cached tokenizer'):
                    prepare_tokenizer.prepare_hosted('example/model', 'a' * 40, 'b' * 64, offline=True)
            self.assertFalse((pathlib.Path(tmp) / '.scratch/tokenizer/venv').exists())

    def test_asset_error_takes_precedence_over_runtime_error(self):
        def asset():
            raise RuntimeError('asset failure')
        def runtime():
            raise RuntimeError('runtime failure')
        with self.assertRaisesRegex(RuntimeError, 'asset failure'):
            prepare_tokenizer._prepare_together(asset, runtime)

    def test_prepare_and_hosted_overlap_asset_with_runtime(self):
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(prepare_tokenizer, 'ROOT', pathlib.Path(tmp)):
            root = pathlib.Path(tmp)
            python = pathlib.Path('/fixture/python')
            digest = 'b' * 64
            cases = [
                ('prepare', lambda: prepare_tokenizer.prepare(),
                 {'python': str(python), 'model': str(root / '.scratch/tokenizer/tokenizer.json')}),
                ('hosted', lambda: prepare_tokenizer.prepare_hosted('example/model', 'a' * 40, digest),
                 {'python': str(python), 'model': str(root / '.scratch/tokenizer' / (digest + '.json')),
                  'sha256': digest}),
            ]
            for name, call, expected in cases:
                with self.subTest(mode=name):
                    barrier = threading.Barrier(2)
                    def asset(*args, **kwargs):
                        barrier.wait(timeout=5)
                    def runtime(*args, **kwargs):
                        barrier.wait(timeout=5)
                        return python
                    with mock.patch.object(prepare_tokenizer, 'prepare_core_asset', side_effect=asset), \
                            mock.patch.object(prepare_tokenizer, 'prepare_asset', side_effect=asset), \
                            mock.patch.object(prepare_tokenizer, 'prepare_runtime', side_effect=runtime):
                        self.assertEqual(call(), expected)

    def test_prefetch_downloads_both_assets_concurrently(self):
        barrier = threading.Barrier(2)
        def staged(*args, **kwargs):
            barrier.wait(timeout=5)
        with tempfile.TemporaryDirectory() as tmp, \
                mock.patch.object(prepare_tokenizer, 'prepare_core_asset', side_effect=staged) as core, \
                mock.patch.object(prepare_tokenizer, 'prepare_asset', side_effect=staged) as gemma:
            prepare_tokenizer.main(['--prefetch', tmp])
        core.assert_called_once_with(pathlib.Path(tmp) / 'tokenizer.json', False)
        gemma.assert_called_once_with(*prepare_tokenizer.gemma_pin(),
                                      pathlib.Path(tmp) / 'embeddinggemma-2.json',
                                      limit=64 * 1024 * 1024, offline=False)

    def test_no_arguments_emit_original_core_bytes(self):
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(prepare_tokenizer, 'ROOT', pathlib.Path(tmp)):
            root = pathlib.Path(tmp)
            python = root / '.scratch/tokenizer/venv/bin/python'
            python.parent.mkdir(parents=True)
            python.touch()
            data = b'core tokenizer'
            profile = {**prepare_tokenizer.PROFILE, 'tokenizer_sha256': hashlib.sha256(data).hexdigest()}
            with mock.patch.object(prepare_tokenizer, 'PROFILE', profile), \
                    mock.patch('subprocess.run', return_value=subprocess.CompletedProcess([], 0)), \
                    mock.patch('urllib.request.urlopen', return_value=io.BytesIO(data)):
                output = io.StringIO()
                with contextlib.redirect_stdout(output):
                    prepare_tokenizer.main([])
            expected = '{"python": "' + str(python) + '", "model": "' + str(root / '.scratch/tokenizer/tokenizer.json') + '"}\n'
            self.assertEqual(output.getvalue(), expected)
