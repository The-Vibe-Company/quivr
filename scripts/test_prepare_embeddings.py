"""Owner-boundary tests for pinned multilingual-E5 assets."""
import contextlib
import hashlib
import io
import json
import pathlib
import tempfile
import threading
import unittest
from contextlib import redirect_stdout
from unittest.mock import patch

from scripts import prepare_embeddings


class Response:
    def __init__(self, payload):
        self.remaining = payload

    def __enter__(self):
        return self

    def __exit__(self, *_args):
        return False

    def read(self, size):
        chunk, self.remaining = self.remaining[:size], self.remaining[size:]
        return chunk


class PrepareEmbeddingsTest(unittest.TestCase):
    def setUp(self):
        self.platform = contextlib.ExitStack()
        self.addCleanup(self.platform.close)
        self.platform.enter_context(
            patch.object(prepare_embeddings.platform, 'system', return_value='Linux'))
        self.platform.enter_context(
            patch.object(prepare_embeddings.platform, 'machine', return_value='x86_64'))

    def lock(self, files):
        return {
            'model_revision': 'fixture-revision',
            'tei_image': 'fixture-image',
            'files': files,
        }

    def prepare(self, output, files, **kwargs):
        with patch.object(prepare_embeddings, 'LOCK', self.lock(files)):
            return prepare_embeddings.prepare(output, **kwargs)

    def test_verify_only_never_downloads_and_reports_corrupt_asset(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            asset = root / 'model' / 'config.json'
            asset.parent.mkdir()
            asset.write_bytes(b'corrupt')
            files = {'config.json': hashlib.sha256(b'expected').hexdigest()}
            with patch.object(prepare_embeddings.urllib.request, 'urlopen',
                              side_effect=AssertionError('verify-only downloaded')):
                with self.assertRaisesRegex(RuntimeError, 'checksum mismatch.*config.json'):
                    self.prepare(root / 'model', files, verify_only=True)

    def test_fresh_preparation_leaves_downloaded_asset_readable(self):
        payload = b'fixture config\n'
        files = {'config.json': hashlib.sha256(payload).hexdigest()}
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            with patch.object(prepare_embeddings.urllib.request, 'urlopen',
                              return_value=Response(payload)):
                result = self.prepare(root / 'model', files)
            asset = root / 'model' / 'config.json'
            self.assertEqual(asset.stat().st_mode & 0o777, 0o644)
            self.assertEqual(asset.read_bytes(), payload)
            self.assertEqual(result['downloaded_bytes'], len(payload))

    def test_cached_asset_is_hashed_exactly_once(self):
        payload = b'cached config\n'
        files = {'config.json': hashlib.sha256(payload).hexdigest()}
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            asset = root / 'model' / 'config.json'
            asset.parent.mkdir()
            asset.write_bytes(payload)
            asset.chmod(0o644)
            original = prepare_embeddings.digest
            hashed = []

            def count(path):
                hashed.append(path)
                return original(path)

            with patch.object(prepare_embeddings, 'digest', side_effect=count), \
                    patch.object(prepare_embeddings.urllib.request, 'urlopen',
                                 side_effect=AssertionError('cache hit downloaded')):
                result = self.prepare(root / 'model', files)
            self.assertEqual(hashed, [asset])
            self.assertEqual(result['downloaded_bytes'], 0)

    def test_downloaded_asset_is_not_rehashed_after_streaming(self):
        payload = b'downloaded config\n'
        files = {'config.json': hashlib.sha256(payload).hexdigest()}
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            with patch.object(prepare_embeddings, 'digest',
                              side_effect=AssertionError('downloaded asset rehashed')), \
                    patch.object(prepare_embeddings.urllib.request, 'urlopen',
                                 return_value=Response(payload)):
                self.prepare(root / 'model', files)
            self.assertEqual((root / 'model' / 'config.json').read_bytes(), payload)

    def test_missing_assets_download_concurrently(self):
        payload = b'parallel payload\n'
        names = ['a.bin', 'b.bin', 'c.bin']
        barrier = threading.Barrier(len(names))
        files = {name: hashlib.sha256(payload).hexdigest() for name in names}

        def urlopen(_url, timeout=None):
            barrier.wait(timeout=3)
            return Response(payload)

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            with patch.object(prepare_embeddings.urllib.request, 'urlopen',
                              side_effect=urlopen) as download:
                self.prepare(root / 'model', files)
            self.assertEqual(download.call_count, len(names))
            for name in names:
                self.assertEqual((root / 'model' / name).read_bytes(), payload)

    def test_download_workers_are_bounded(self):
        payload = b'bounded payload\n'
        names = ['a.bin', 'b.bin', 'c.bin', 'd.bin', 'e.bin', 'f.bin']
        files = {name: hashlib.sha256(payload).hexdigest() for name in names}
        original = prepare_embeddings.ThreadPoolExecutor
        captured = {}

        def factory(max_workers=None, **kwargs):
            captured['max_workers'] = max_workers
            return original(max_workers=max_workers, **kwargs)

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            with patch.object(prepare_embeddings, 'ThreadPoolExecutor', side_effect=factory), \
                    patch.object(prepare_embeddings.urllib.request, 'urlopen',
                                 side_effect=lambda *_args, **_kwargs: Response(payload)):
                self.prepare(root / 'model', files)
            self.assertEqual(captured['max_workers'], prepare_embeddings.MAX_DOWNLOAD_WORKERS)
            for name in names:
                self.assertEqual((root / 'model' / name).read_bytes(), payload)

    def test_checksum_failure_propagates_without_leaving_partial_asset(self):
        expected = b'expected config\n'
        corrupted = b'X' * len(expected)
        files = {'config.json': hashlib.sha256(expected).hexdigest()}
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            with patch.object(prepare_embeddings.urllib.request, 'urlopen',
                              return_value=Response(corrupted)):
                with self.assertRaisesRegex(RuntimeError, 'checksum mismatch.*config.json'):
                    self.prepare(root / 'model', files)
            asset = root / 'model' / 'config.json'
            self.assertFalse(asset.exists())
            self.assertEqual(list(asset.parent.glob('.config.json.*.partial')), [])

    def test_file_digest_falls_back_when_hashlib_lacks_it(self):
        payload = b'fallback payload'
        with tempfile.TemporaryDirectory() as tmp:
            path = pathlib.Path(tmp) / 'asset.bin'
            path.write_bytes(payload)
            with patch.object(prepare_embeddings.hashlib, 'file_digest',
                              side_effect=AttributeError):
                actual = prepare_embeddings.digest(path)
            self.assertEqual(actual, hashlib.sha256(payload).hexdigest())

    def test_mirror_uses_original_revision_relative_model_path(self):
        payload = b'mirrored config\n'
        files = {'config.json': hashlib.sha256(payload).hexdigest()}
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            with patch.object(prepare_embeddings.urllib.request, 'urlopen',
                              return_value=Response(payload)) as download:
                self.prepare(root / 'model', files,
                             mirror_base_url='https://mirror.example/hf/')
            self.assertEqual(
                download.call_args.args[0],
                'https://mirror.example/hf/intfloat/multilingual-e5-small/resolve/'
                'fixture-revision/config.json',
            )

    def test_mirror_url_must_be_an_explicit_http_url(self):
        files = {'config.json': hashlib.sha256(b'expected').hexdigest()}
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            with patch.object(prepare_embeddings.urllib.request, 'urlopen',
                              side_effect=AssertionError('invalid mirror downloaded')):
                for mirror in ('', 'file:///tmp/model',
                               'https://mirror.example/a?token=secret',
                               'https://mirror.example/../escape'):
                    with self.subTest(mirror=mirror), self.assertRaises(ValueError):
                        self.prepare(root / 'model', files, mirror_base_url=mirror)

    def test_cli_forwards_mirror_and_keeps_result_schema(self):
        result = {
            'model_revision': 'fixture-revision',
            'tei_image': 'fixture-image',
            'files': {'config.json': 'a' * 64},
            'downloaded_bytes': 8,
            'prepare_seconds': 0.001,
            'architecture': 'linux/amd64',
            'device': 'CPU',
            'dtype': 'float32',
            'backend': 'ONNX',
        }
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(prepare_embeddings, 'prepare', return_value=result) as prepare, \
                redirect_stdout(io.StringIO()) as stdout:
            prepare_embeddings.main([
                '--output', str(pathlib.Path(tmp) / 'model'),
                '--verify-only', '--mirror', 'https://mirror.example/hf/',
            ])
        prepare.assert_called_once_with(
            pathlib.Path(tmp) / 'model', verify_only=True,
            mirror_base_url='https://mirror.example/hf/',
        )
        payload = json.loads(stdout.getvalue())
        self.assertEqual(set(payload), set(result) | {'output', 'verify_only'})
        self.assertEqual(payload['output'], str(pathlib.Path(tmp) / 'model'))
        self.assertTrue(payload['verify_only'])


if __name__ == '__main__':
    unittest.main()
