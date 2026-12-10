"""Owner-boundary tests for pinned query-encoder assets."""
import hashlib
import io
import json
import os
import pathlib
import sys
import tempfile
import threading
import types
import unittest
from unittest.mock import patch
from contextlib import redirect_stdout

from deploy.cpu import text_encoder
from scripts import prepare_query_encoder


class QueryEncoderAssetsTest(unittest.TestCase):
    def lock(self, root, files):
        lock = {
            'model': 'fixture/model',
            'model_revision': 'fixture-revision',
            'source_revision': 'fixture-revision-full',
            'dimensions': 768,
            'files': files,
        }
        path = root / 'model-lock.json'
        path.write_text(json.dumps(lock))
        return path

    def test_verify_only_never_downloads_and_reports_corrupt_asset(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            asset = root / 'model' / 'config.json'
            asset.parent.mkdir()
            asset.write_bytes(b'corrupt')
            lock = self.lock(root, {'config.json': {
                'sha256': hashlib.sha256(b'expected').hexdigest(), 'size': 7}})
            with patch.object(prepare_query_encoder.urllib.request, 'urlopen',
                              side_effect=AssertionError('verify-only downloaded')):
                with self.assertRaisesRegex(RuntimeError, 'checksum mismatch.*config.json'):
                    prepare_query_encoder.prepare(root / 'model', verify_only=True,
                                                  lock_path=lock)

    def test_fresh_preparation_leaves_downloaded_asset_readable(self):
        payload = b'fixture config\n'

        class Response:
            def __init__(self):
                self.remaining = payload

            def __enter__(self):
                return self

            def __exit__(self, *_args):
                return False

            def read1(self, size):
                chunk, self.remaining = self.remaining[:size], self.remaining[size:]
                return chunk

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            lock = self.lock(root, {'config.json': {
                'sha256': hashlib.sha256(payload).hexdigest(), 'size': len(payload)}})
            with patch.object(prepare_query_encoder.urllib.request, 'urlopen',
                              return_value=Response()):
                prepare_query_encoder.prepare(root / 'model', lock_path=lock)
            asset = root / 'model' / 'config.json'
            self.assertEqual(asset.stat().st_mode & 0o777, 0o644)
            self.assertEqual(asset.read_bytes(), payload)

    def test_cached_asset_is_hashed_exactly_once(self):
        payload = b'cached config\n'
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            asset = root / 'model' / 'config.json'
            asset.parent.mkdir()
            asset.write_bytes(payload)
            asset.chmod(0o644)
            lock = self.lock(root, {'config.json': {
                'sha256': hashlib.sha256(payload).hexdigest(), 'size': len(payload)}})
            original = prepare_query_encoder._digest
            hashed = []

            def count(path):
                hashed.append(path)
                return original(path)

            with patch.object(prepare_query_encoder, '_digest', side_effect=count), \
                    patch.object(prepare_query_encoder.urllib.request, 'urlopen',
                                 side_effect=AssertionError('cache hit downloaded')):
                prepare_query_encoder.prepare(root / 'model', lock_path=lock)
            self.assertEqual(hashed, [asset])

    def test_downloaded_asset_is_not_rehashed_after_streaming(self):
        payload = b'downloaded config\n'

        class Response:
            def __init__(self):
                self.remaining = payload

            def __enter__(self):
                return self

            def __exit__(self, *_args):
                return False

            def read1(self, size):
                chunk, self.remaining = self.remaining[:size], self.remaining[size:]
                return chunk

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            lock = self.lock(root, {'config.json': {
                'sha256': hashlib.sha256(payload).hexdigest(), 'size': len(payload)}})
            with patch.object(prepare_query_encoder, '_digest',
                              side_effect=AssertionError('downloaded asset rehashed')), \
                    patch.object(prepare_query_encoder.urllib.request, 'urlopen',
                                 return_value=Response()):
                prepare_query_encoder.prepare(root / 'model', lock_path=lock)
            self.assertEqual((root / 'model' / 'config.json').read_bytes(), payload)

    def test_size_mismatch_rejects_before_hashing(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = pathlib.Path(tmp) / 'config.json'
            path.write_bytes(b'too long')
            with patch.object(prepare_query_encoder, '_digest',
                              side_effect=AssertionError('wrong-sized asset was hashed')):
                with self.assertRaisesRegex(RuntimeError, 'size mismatch.*config.json'):
                    prepare_query_encoder._verify_asset(
                        path, {'sha256': 'a' * 64, 'size': 1}, 'config.json')

    def test_missing_assets_download_concurrently(self):
        payload = b'parallel payload\n'
        names = ['a.bin', 'b.bin', 'c.bin']
        barrier = threading.Barrier(len(names))

        class Response:
            def __init__(self):
                self.remaining = payload

            def __enter__(self):
                return self

            def __exit__(self, *_args):
                return False

            def read1(self, size):
                chunk, self.remaining = self.remaining[:size], self.remaining[size:]
                return chunk

        def urlopen(_url, timeout=None):
            barrier.wait(timeout=3)
            return Response()

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            files = {name: {'sha256': hashlib.sha256(payload).hexdigest(),
                            'size': len(payload)} for name in names}
            lock = self.lock(root, files)
            with patch.object(prepare_query_encoder.urllib.request, 'urlopen',
                              side_effect=urlopen) as download:
                prepare_query_encoder.prepare(root / 'model', lock_path=lock)
            self.assertEqual(download.call_count, len(names))
            for name in names:
                self.assertEqual((root / 'model' / name).read_bytes(), payload)

    def test_checksum_failure_propagates_without_leaving_partial_asset(self):
        expected = b'expected config\n'
        corrupted = b'X' * len(expected)

        class Response:
            def __init__(self, body):
                self.remaining = body

            def __enter__(self):
                return self

            def __exit__(self, *_args):
                return False

            def read1(self, size):
                chunk, self.remaining = self.remaining[:size], self.remaining[size:]
                return chunk

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            lock = self.lock(root, {'config.json': {
                'sha256': hashlib.sha256(expected).hexdigest(), 'size': len(expected)}})
            with patch.object(prepare_query_encoder.urllib.request, 'urlopen',
                              return_value=Response(corrupted)):
                with self.assertRaisesRegex(RuntimeError, 'checksum mismatch.*config.json'):
                    prepare_query_encoder.prepare(root / 'model', lock_path=lock)
            asset = root / 'model' / 'config.json'
            self.assertFalse(asset.exists())
            self.assertEqual(list(asset.parent.glob('.config.json.*.partial')), [])

    def test_file_digest_falls_back_when_hashlib_lacks_it(self):
        payload = b'fallback payload'
        with tempfile.TemporaryDirectory() as tmp:
            path = pathlib.Path(tmp) / 'asset.bin'
            path.write_bytes(payload)
            with patch.object(prepare_query_encoder.hashlib, 'file_digest',
                              side_effect=AttributeError):
                actual, size = prepare_query_encoder._digest(path)
            self.assertEqual(actual, hashlib.sha256(payload).hexdigest())
            self.assertEqual(size, len(payload))

    def test_mirror_uses_original_revision_relative_model_path(self):
        payload = b'mirrored config\n'

        class Response:
            def __init__(self):
                self.remaining = payload

            def __enter__(self):
                return self

            def __exit__(self, *_args):
                return False

            def read1(self, _size):
                chunk, self.remaining = self.remaining, b''
                return chunk

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            lock = self.lock(root, {'config.json': {
                'sha256': hashlib.sha256(payload).hexdigest(), 'size': len(payload)}})
            with patch.object(prepare_query_encoder.urllib.request, 'urlopen',
                              return_value=Response()) as download:
                prepare_query_encoder.prepare(
                    root / 'model', lock_path=lock,
                    mirror_base_url='https://mirror.example/hf/',
                )
            self.assertEqual(
                download.call_args.args[0],
                'https://mirror.example/hf/fixture/model/resolve/fixture-revision-full/config.json?download=true',
            )

    def test_mirror_url_must_be_an_explicit_http_url(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            lock = self.lock(root, {'config.json': {
                'sha256': hashlib.sha256(b'expected').hexdigest(), 'size': 8}})
            with patch.object(prepare_query_encoder.urllib.request, 'urlopen',
                              side_effect=AssertionError('invalid mirror downloaded')):
                for mirror in ('', 'file:///tmp/model', 'https://mirror.example/a?token=secret',
                               'https://mirror.example/../escape'):
                    with self.subTest(mirror=mirror), self.assertRaises(ValueError):
                        prepare_query_encoder.prepare(
                            root / 'model', lock_path=lock, mirror_base_url=mirror,
                        )

    def test_cli_forwards_mirror_without_changing_lock_identity(self):
        lock = {
            'model': 'fixture/model',
            'model_revision': 'fixture-revision',
            'source_revision': 'fixture-revision-full',
            'dimensions': 768,
            'files': {'config.json': {'sha256': 'a' * 64, 'size': 1}},
        }
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(prepare_query_encoder, 'prepare', return_value=lock) as prepare, \
                redirect_stdout(io.StringIO()):
            prepare_query_encoder.main([
                '--output', str(pathlib.Path(tmp) / 'model'),
                '--verify-only', '--mirror', 'https://mirror.example/hf/',
            ])
        prepare.assert_called_once_with(
            pathlib.Path(tmp) / 'model', verify_only=True,
            mirror_base_url='https://mirror.example/hf/',
        )

    def test_missing_asset_fails_before_any_model_loader_can_use_directory(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            lock = self.lock(root, {'model.safetensors': {
                'sha256': hashlib.sha256(b'weights').hexdigest(), 'size': 7}})
            with self.assertRaisesRegex(RuntimeError, 'missing pinned model asset.*model.safetensors'):
                prepare_query_encoder.verify_model(root / 'model', lock_path=lock)

    def test_runtime_verification_rejects_missing_asset_before_model_construction(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            lock = self.lock(root, {'model.safetensors': {
                'sha256': hashlib.sha256(b'weights').hexdigest(), 'size': 7}})
            constructed = []

            class FakeTorch:
                __version__ = 'fixture'
                float32 = object()

                @staticmethod
                def set_num_threads(_threads):
                    raise AssertionError('model dependencies loaded before asset verification')

                @staticmethod
                def set_num_interop_threads(_threads):
                    raise AssertionError('model dependencies loaded before asset verification')

            fake_sentence_transformers = types.SimpleNamespace(
                SentenceTransformer=lambda *args, **kwargs: constructed.append((args, kwargs)))
            with patch.dict(os.environ, {}, clear=False), patch.dict(sys.modules, {
                    'torch': FakeTorch, 'sentence_transformers': fake_sentence_transformers}):
                with self.assertRaisesRegex(RuntimeError, 'missing pinned model asset'):
                    text_encoder.load_model(root / 'model', lock_path=lock)
            self.assertEqual(constructed, [])

    def test_asset_repository_and_revision_override_download_origin_without_changing_identity(self):
        payload = b'onnx graph\n'

        class Response:
            def __init__(self):
                self.remaining = payload

            def __enter__(self):
                return self

            def __exit__(self, *_args):
                return False

            def read1(self, _size):
                chunk, self.remaining = self.remaining, b''
                return chunk

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            lock_data = {
                'model': 'google/embeddinggemma-2',
                'model_revision': '914f7f89142e33e7',
                'source_revision': '914f7f89142e33e77833254d9c9b90c3cef7303b',
                'dimensions': 768,
                'backend': 'onnx',
                'precision': 'int8',
                'model_file': 'onnx/model_quantized.onnx',
                'asset_repository': 'onnx-community/embeddinggemma-2-ONNX',
                'asset_revision': 'daa72c51243991dfcaf9f9137d2c573d8f7790c0',
                'files': {'onnx/model_quantized.onnx': {
                    'sha256': hashlib.sha256(payload).hexdigest(), 'size': len(payload)}},
            }
            lock = root / 'model-lock.json'
            lock.write_text(json.dumps(lock_data))
            with patch.object(prepare_query_encoder.urllib.request, 'urlopen',
                              return_value=Response()) as download:
                result = prepare_query_encoder.prepare(
                    root / 'model', lock_path=lock,
                    mirror_base_url='https://mirror.example/hf/',
                )
            self.assertEqual(
                download.call_args.args[0],
                'https://mirror.example/hf/onnx-community/embeddinggemma-2-ONNX/resolve/'
                'daa72c51243991dfcaf9f9137d2c573d8f7790c0/onnx/model_quantized.onnx?download=true',
            )
            self.assertEqual(result['model'], 'google/embeddinggemma-2')
            self.assertEqual(result['source_revision'], '914f7f89142e33e77833254d9c9b90c3cef7303b')

            for bad_patch in (
                {'backend': 'tensorrt'},
                {'model_file': 'onnx/missing.onnx'},
                {'model_file': 'config.json'},
                {'asset_repository': '../escape'},
                {'asset_revision': 'bad/rev'},
            ):
                with self.subTest(bad_patch=bad_patch):
                    bad_lock = root / 'bad-lock.json'
                    bad_files = {**lock_data['files'], 'config.json': {
                        'sha256': hashlib.sha256(b'{}').hexdigest(), 'size': 2}}
                    bad_lock.write_text(json.dumps({**lock_data, 'files': bad_files, **bad_patch}))
                    with self.assertRaises(RuntimeError):
                        prepare_query_encoder.verify_model(root / 'model', lock_path=bad_lock)

    def test_checked_in_lock_has_external_revision_hashes_and_sizes(self):
        lock = json.loads(prepare_query_encoder.LOCK_PATH.read_text())
        self.assertEqual(lock['model'], 'google/embeddinggemma-2')
        self.assertEqual(lock['source_revision'],
                         '914f7f89142e33e77833254d9c9b90c3cef7303b')
        self.assertEqual(lock['backend'], 'onnx')
        self.assertEqual(lock['precision'], 'int8')
        self.assertEqual(lock['model_file'], 'onnx/model_quantized.onnx')
        self.assertEqual(lock['asset_repository'], 'onnx-community/embeddinggemma-2-ONNX')
        self.assertEqual(lock['asset_revision'],
                         'daa72c51243991dfcaf9f9137d2c573d8f7790c0')
        self.assertEqual(lock['files']['onnx/model_quantized.onnx'], {
            'sha256': 'd06edd601f851c633a2519304cbeb8dc6170d7ceb61b436625c17fb9b6e74953',
            'size': 495165,
        })
        self.assertEqual(lock['files']['onnx/model_quantized.onnx_data'], {
            'sha256': '278a7ff1248c3618e4bd11a607fc54f7bdc7778854230f3956d3f86bd9db4f3b',
            'size': 313724928,
        })
        self.assertEqual(lock['files']['tokenizer.json'], {
            'sha256': '4d777ef5bdc1aa36227abdfb77c3e49e7b9c892d16e1b6bda41c393504828be4',
            'size': 32170510,
        })

        pytorch_lock = json.loads(
            (prepare_query_encoder.LOCK_PATH.parent / 'model-lock-pytorch.json').read_text()
        )
        self.assertEqual(pytorch_lock['backend'], 'pytorch')
        self.assertEqual(pytorch_lock['precision'], 'float32')
        for key in ('model', 'model_revision', 'source_revision', 'dimensions'):
            self.assertEqual(pytorch_lock[key], lock[key])
        self.assertEqual(pytorch_lock['files']['model.safetensors'], {
            'sha256': '197a32965d4b1105faf060417baa899e193fb73cd401f42ec9295234d5553d79',
            'size': 1488915288,
        })
        self.assertEqual(pytorch_lock['files']['tokenizer.json'],
                         lock['files']['tokenizer.json'])


if __name__ == '__main__':
    unittest.main()
