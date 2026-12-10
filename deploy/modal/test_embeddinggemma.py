"""Unit tests for deploy/modal/embeddinggemma.py multimodal encoding behavior."""
import asyncio
import base64
import importlib.util
import json
import math
import pathlib
import pickle
import struct
import sys
import threading
import types
import unittest
from unittest.mock import AsyncMock, patch

MODAL_DIR = pathlib.Path(__file__).resolve().parent
EMBEDDING_API_PATH = MODAL_DIR / 'embedding_api.py'
EMBEDDINGGEMMA_PATH = MODAL_DIR / 'embeddinggemma.py'


def _load_embedding_api():
    spec = importlib.util.spec_from_file_location('embedding_api', EMBEDDING_API_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _load_embeddinggemma():
    class FakeImage:
        def __getattr__(self, _name):
            return lambda *args, **kwargs: self

    class FakeApp:
        def __init__(self, name):
            self.name = name

        def cls(self, **kwargs):
            return lambda target: target

        def function(self, **kwargs):
            return lambda target: target

    fake_modal = types.ModuleType('modal')
    fake_modal.App = FakeApp
    fake_modal.Image = types.SimpleNamespace(debian_slim=lambda **kwargs: FakeImage())
    fake_modal.Secret = types.SimpleNamespace(from_name=lambda *args, **kwargs: ('secret', args, kwargs))
    fake_modal.enter = lambda: (lambda fn: fn)
    fake_modal.batched = lambda **kwargs: (lambda fn: fn)
    fake_modal.concurrent = lambda **kwargs: (lambda fn: fn)
    fake_modal.asgi_app = lambda: (lambda fn: fn)

    spec = importlib.util.spec_from_file_location('embeddinggemma_unit_test', EMBEDDINGGEMMA_PATH)
    module = importlib.util.module_from_spec(spec)
    with patch.dict(sys.modules, {'modal': fake_modal}):
        spec.loader.exec_module(module)
    return module


def _f32(value: float) -> float:
    return struct.unpack('<f', struct.pack('<f', float(value)))[0]


def _reference_l2_rows(np_mod, use_real_numpy, rows, *, float16=False):
    """Exact origin/main float32 cast + row-wise L2 normalization reference."""
    arr = _make_array(np_mod, use_real_numpy, rows, float16=float16).astype(np_mod.float32)
    arr /= np_mod.maximum(np_mod.linalg.norm(arr, axis=1, keepdims=True), 1e-12)
    return arr.tolist()


class _FakeFloat32Row:
    def __init__(self, values, dtype='float32'):
        self._values = list(values)
        self.dtype = dtype

    def tobytes(self):
        return struct.pack(f'<{len(self._values)}f', *self._values)


class _FakeBoolMask:
    def __init__(self, flag: bool):
        self._flag = flag

    def all(self):
        return self._flag


class _FakeFloat32Array:
    """Minimal float32 2D array shim when numpy is not installed."""

    def __init__(self, rows, dtype='float64'):
        self._rows = [list(row) for row in rows]
        self.dtype = dtype
        cols = len(self._rows[0]) if self._rows else 0
        self.shape = (len(self._rows), cols)

    def astype(self, dtype):
        if dtype in ('float32', '<f4'):
            return _FakeFloat32Array([[_f32(v) for v in row] for row in self._rows], dtype='<f4')
        return _FakeFloat32Array(self._rows, dtype=dtype)

    def __itruediv__(self, other):
        if isinstance(other, _FakeFloat32Array):
            for r_idx, row in enumerate(self._rows):
                denom = other._rows[r_idx][0]
                self._rows[r_idx] = [_f32(v / denom) if self.dtype in ('float32', '<f4') else v / denom for v in row]
            return self
        raise TypeError('unsupported divisor')

    def __iter__(self):
        for row in self._rows:
            yield _FakeFloat32Row(row, dtype=self.dtype)

    def tobytes(self):
        return b''.join(row.tobytes() for row in self)

    def tolist(self):
        return [list(row) for row in self._rows]


def _fake_numpy_module():
    np_mod = types.ModuleType('numpy')
    np_mod.float32 = 'float32'

    def norm(arr, axis=None, keepdims=False):
        if axis != 1 or not keepdims:
            raise ValueError('expected axis=1, keepdims=True')
        out = [[math.sqrt(sum(v * v for v in row))] for row in arr._rows]
        return _FakeFloat32Array(out, dtype=arr.dtype)

    def maximum(arr, floor):
        out = [[v if math.isnan(v) else max(v, floor) for v in row] for row in arr._rows]
        return _FakeFloat32Array(out, dtype=arr.dtype)

    def isfinite(arr):
        return _FakeBoolMask(all(math.isfinite(v) for row in arr._rows for v in row))

    def ascontiguousarray(arr, dtype=None):
        return arr.astype(dtype) if dtype is not None else arr

    np_mod.linalg = types.SimpleNamespace(norm=norm)
    np_mod.maximum = maximum
    np_mod.isfinite = isfinite
    np_mod.ascontiguousarray = ascontiguousarray
    return np_mod


def _numpy_env():
    try:
        import numpy as np
        return np, True
    except ModuleNotFoundError:
        return _fake_numpy_module(), False


def _make_array(np_mod, use_real_numpy, rows, *, float16=False):
    if use_real_numpy:
        return np_mod.asarray(rows, dtype=np_mod.float16 if float16 else np_mod.float32)
    return _FakeFloat32Array(rows, dtype='bfloat16' if float16 else 'float32')


def _shutdown_encoder(encoder):
    executor = getattr(encoder, '_image_executor', None)
    if executor is not None:
        executor.shutdown(wait=True)
        encoder._image_executor = None


class _FakePILImage:
    def __init__(self, size=(256, 256), tag='img'):
        self.size = size
        self.tag = tag
        self.closed = False

    def close(self):
        self.closed = True


class EmbeddingGemmaMultimodalTest(unittest.TestCase):
    def test_model_and_dimensions_invariants(self):
        api = _load_embedding_api()
        module = _load_embeddinggemma()
        self.assertEqual(module.MODEL, 'google/embeddinggemma-2')
        self.assertEqual(api.MODEL, 'google/embeddinggemma-2')
        self.assertEqual(module.REVISION, '914f7f89142e33e77833254d9c9b90c3cef7303b')
        self.assertEqual(api.REVISION, module.REVISION)
        self.assertEqual(api.DIMENSIONS, 768)
        self.assertEqual(module.IMAGE_PREP_WORKERS, 4)

    def test_joint_key_order_and_float32_l2_renormalization(self):
        api = _load_embedding_api()
        module = _load_embeddinggemma()
        np, use_real_numpy = _numpy_env()

        encode_calls = []
        raw_dtypes = []

        class _TrackingArray:
            def __init__(self, inner):
                self._inner = inner
                self.shape = inner.shape

            def astype(self, dtype):
                raw_dtypes.append(dtype)
                return self._inner.astype(dtype)

        class FakeModel:
            def encode(self, batch, **kwargs):
                encode_calls.append(list(batch))
                rows = []
                for idx, entry in enumerate(batch):
                    row = [0.0] * api.DIMENSIONS
                    if isinstance(entry, dict):
                        # Simulated bfloat16 +0.26% norm jitter (norm ~ 1.0026).
                        row[0] = 0.6 * 1.0026
                        row[1] = 0.8 * 1.0026
                    elif idx == 0:
                        # Simulated bfloat16 -0.26% norm jitter (norm ~ 0.9974).
                        row[0] = 0.8 * 0.9974
                        row[1] = 0.6 * 0.9974
                    else:
                        # All-zero vector exercises the 1e-12 denominator floor.
                        pass
                    rows.append(row)
                return _TrackingArray(_make_array(np, use_real_numpy, rows, float16=True))

        encoder = module.Encoder()
        self.addCleanup(_shutdown_encoder, encoder)
        encoder.model = FakeModel()
        items = [
            {'bytes': b'pure-1', 'max_edge': 512},
            {'bytes': b'joint-1', 'max_edge': 512, 'text': 'title: Harbour | text: Fishing boats at dusk'},
            {'bytes': b'pure-zero', 'max_edge': 512},
        ]

        patch_mods = {'embedding_api': api}
        if not use_real_numpy:
            patch_mods['numpy'] = np

        with patch.dict(sys.modules, patch_mods), \
             patch.object(module, '_prepare_image', side_effect=lambda raw, edge=512: _FakePILImage()):
            vectors = encoder.encode(items)

        self.assertEqual(len(encode_calls), 2)
        pure_batch, joint_batch = encode_calls[0], encode_calls[1]
        self.assertEqual(len(pure_batch), 2)
        self.assertEqual(len(joint_batch), 1)

        # Verify joint dict puts 'text' strictly before 'image'.
        self.assertEqual(list(joint_batch[0].keys()), ['text', 'image'])
        self.assertEqual(joint_batch[0]['text'], 'title: Harbour | text: Fishing boats at dusk')

        # Verify float32 cast was invoked for both pure and joint batches.
        self.assertEqual(raw_dtypes, [np.float32, np.float32])

        # Verify every output row is packed little-endian <f4 bytes (3,072 bytes/vector).
        for packed in vectors:
            self.assertIsInstance(packed, bytes)
            self.assertEqual(len(packed), 4 * api.DIMENSIONS)

        unpacked = [list(struct.unpack(f'<{api.DIMENSIONS}f', raw)) for raw in vectors]

        # Verify row-wise L2 re-normalization restores unit length and handles zero rows safely.
        norm_pure = math.sqrt(sum(v * v for v in unpacked[0]))
        norm_joint = math.sqrt(sum(v * v for v in unpacked[1]))
        self.assertAlmostEqual(norm_pure, 1.0, places=5)
        self.assertAlmostEqual(norm_joint, 1.0, places=5)
        self.assertAlmostEqual(unpacked[0][0], 0.8, places=3)
        self.assertAlmostEqual(unpacked[0][1], 0.6, places=3)
        self.assertAlmostEqual(unpacked[1][0], 0.6, places=3)
        self.assertAlmostEqual(unpacked[1][1], 0.8, places=3)
        self.assertTrue(all(math.isfinite(v) and v == 0.0 for v in unpacked[2]))

    def test_text_and_mixed_batches_return_bit_identical_packed_float32_bytes(self):
        api = _load_embedding_api()
        module = _load_embeddinggemma()
        np, use_real_numpy = _numpy_env()

        def _seed_row(seed):
            return [math.sin(seed * 0.7 + j * 0.03) for j in range(api.DIMENSIONS)]

        encode_kwargs = []

        class FakeModel:
            def encode(self, batch, **kwargs):
                encode_kwargs.append((len(batch), kwargs))
                rows = []
                for entry in batch:
                    if isinstance(entry, str):
                        seed = float(sum(entry.encode('utf-8')))
                    elif isinstance(entry, dict):
                        seed = 500.0 + len(entry['text'])
                    else:
                        seed = float(entry.size[0])
                    rows.append(_seed_row(seed))
                return _make_array(np, use_real_numpy, rows)

        encoder = module.Encoder()
        self.addCleanup(_shutdown_encoder, encoder)
        encoder.model = FakeModel()
        patch_mods = {'embedding_api': api}
        if not use_real_numpy:
            patch_mods['numpy'] = np

        with patch.dict(sys.modules, patch_mods):
            # Pure-text batch uses encode_batch(..., packed=True) with prompt='' and returns 3,072-byte rows.
            texts = ['title: Alpha | text: First passage', 'title: Beta | text: Second passage']
            packed_texts = encoder.encode(texts)
            unpacked_reference = api.encode_batch(encoder.model, texts, packed=False)
            self.assertEqual(len(packed_texts), 2)
            self.assertEqual(encode_kwargs[0][1]['prompt'], '')
            self.assertEqual(encode_kwargs[0][1]['batch_size'], 32)
            self.assertTrue(encode_kwargs[0][1]['normalize_embeddings'])
            expected_rows = _reference_l2_rows(np, use_real_numpy, unpacked_reference)
            for raw, expected_f32 in zip(packed_texts, expected_rows):
                self.assertIsInstance(raw, bytes)
                self.assertEqual(len(raw), 4 * api.DIMENSIONS)
                self.assertEqual(raw, struct.pack(f'<{api.DIMENSIONS}f', *expected_f32))

            # Non-finite values are rejected before packing.
            for bad_value in (float('nan'), float('inf'), float('-inf')):
                class PoisonModel:
                    def encode(self, batch, **kwargs):
                        row = [0.0] * api.DIMENSIONS
                        row[17] = bad_value
                        return _make_array(np, use_real_numpy, [row])

                with self.assertRaisesRegex(RuntimeError, 'non-finite embeddings'):
                    api.encode_batch(PoisonModel(), ['poison'], packed=True)

    def test_openai_wire_compatibility_float_base64_and_compact_json(self):
        api = _load_embedding_api()
        module = _load_embeddinggemma()
        np, use_real_numpy = _numpy_env()

        raw_rows = [
            [math.cos((i + 1) * 0.5 + j * 0.01) for j in range(api.DIMENSIONS)]
            for i in range(3)
        ]

        class FakeModel:
            def encode(self, batch, **kwargs):
                return _make_array(np, use_real_numpy, raw_rows[:len(batch)])

        encoder = module.Encoder()
        self.addCleanup(_shutdown_encoder, encoder)
        encoder.model = FakeModel()
        patch_mods = {'embedding_api': api}
        if not use_real_numpy:
            patch_mods['numpy'] = np

        with patch.dict(sys.modules, patch_mods):
            packed_vectors = encoder.encode(['doc 0', 'doc 1', 'doc 2'])

        expected_rows = _reference_l2_rows(np, use_real_numpy, raw_rows)

        async def _run_asgi():
            async def embed_fn(_texts):
                return packed_vectors

            app = api.create_app('test-token', embed_fn)

            async def call(payload):
                messages = []
                body_bytes = json.dumps(payload).encode()
                receive = AsyncMock(return_value={'type': 'http.request', 'body': body_bytes, 'more_body': False})

                async def send(msg):
                    messages.append(msg)

                await app(
                    {'type': 'http', 'method': 'POST', 'path': '/v1/embeddings',
                     'headers': [(b'authorization', b'Bearer test-token')]},
                    receive,
                    send,
                )
                return messages[0]['status'], messages[1]['body']

            base_req = {'model': api.MODEL, 'input': ['doc 0', 'doc 1', 'doc 2'], 'dimensions': api.DIMENSIONS}
            st_default, raw_default = await call(base_req)
            st_float, raw_float = await call({**base_req, 'encoding_format': 'float'})
            st_b64, raw_b64 = await call({**base_req, 'encoding_format': 'base64'})
            return (st_default, raw_default), (st_float, raw_float), (st_b64, raw_b64)

        (st_default, raw_default), (st_float, raw_float), (st_b64, raw_b64) = asyncio.run(_run_asgi())
        self.assertEqual((st_default, st_float, st_b64), (200, 200, 200))
        self.assertEqual(raw_default, raw_float)

        parsed_float = json.loads(raw_float)
        parsed_b64 = json.loads(raw_b64)

        # Compact JSON uses separators=(',', ':') with no extra delimiter whitespace.
        self.assertEqual(raw_float, json.dumps(parsed_float, allow_nan=False, separators=(',', ':')).encode())
        self.assertEqual(raw_b64, json.dumps(parsed_b64, allow_nan=False, separators=(',', ':')).encode())
        self.assertLess(len(raw_float), len(json.dumps(parsed_float, allow_nan=False).encode()))

        # Bit-identical float32 values across float, base64, and legacy list[float] paths.
        legacy_float = api.response_vectors(expected_rows, 3, 'float')
        legacy_b64 = api.response_vectors(expected_rows, 3, 'base64')
        self.assertEqual(parsed_float, legacy_float)
        self.assertEqual(parsed_b64, legacy_b64)
        for idx, expected in enumerate(expected_rows):
            self.assertEqual(parsed_float['data'][idx]['embedding'], expected)
            self.assertEqual(api.unpack_float32_base64(parsed_b64['data'][idx]['embedding']), expected)
            self.assertEqual(
                base64.b64decode(parsed_b64['data'][idx]['embedding'], validate=True),
                packed_vectors[idx],
            )

    def test_parallel_image_prep_reuses_executor_and_isolates_per_item_errors(self):
        api = _load_embedding_api()
        module = _load_embeddinggemma()
        np, use_real_numpy = _numpy_env()

        class FakeModel:
            def encode(self, batch, **kwargs):
                rows = []
                for entry in batch:
                    if isinstance(entry, str):
                        seed = 10.0 + len(entry)
                    elif isinstance(entry, dict):
                        seed = 200.0 + len(entry['text'])
                    else:
                        seed = float(entry.size[0])
                    rows.append([seed, 1.0] + [0.0] * (api.DIMENSIONS - 2))
                return _make_array(np, use_real_numpy, rows)

        encoder = module.Encoder()
        self.addCleanup(_shutdown_encoder, encoder)
        encoder.model = FakeModel()
        patch_mods = {'embedding_api': api}
        if not use_real_numpy:
            patch_mods['numpy'] = np

        # 1. Single image runs inline without creating the thread pool.
        opened_single = []
        with patch.dict(sys.modules, patch_mods), \
             patch.object(module, '_prepare_image',
                          side_effect=lambda raw, edge=512: (opened_single.append(_FakePILImage((edge, edge))) or opened_single[-1])):
            single_out = encoder.encode([{'bytes': b'one', 'max_edge': 320}])
        self.assertIsNone(getattr(encoder, '_image_executor', None))
        self.assertEqual(len(single_out), 1)
        self.assertIsInstance(single_out[0], bytes)
        self.assertTrue(opened_single[0].closed)

        # 2. >1 images execute concurrently across 4 threads (proven via Barrier, no sleep).
        barrier = threading.Barrier(4, timeout=2.0)
        worker_threads = set()
        worker_lock = threading.Lock()
        opened_parallel = []

        def _concurrent_prepare(raw, edge=512):
            with worker_lock:
                worker_threads.add(threading.get_ident())
            barrier.wait()
            img = _FakePILImage((edge, edge), tag=raw.decode('ascii'))
            with worker_lock:
                opened_parallel.append(img)
            return img

        with patch.dict(sys.modules, patch_mods), \
             patch.object(module, '_prepare_image', side_effect=_concurrent_prepare):
            parallel_out = encoder.encode([
                {'bytes': b'img-0', 'max_edge': 128},
                {'bytes': b'img-1', 'max_edge': 256},
                {'bytes': b'img-2', 'max_edge': 384},
                {'bytes': b'img-3', 'max_edge': 512},
            ])
        self.assertEqual(len(worker_threads), 4)
        first_executor = encoder._image_executor
        self.assertIsNotNone(first_executor)
        self.assertEqual(first_executor._max_workers, 4)
        self.assertEqual(len(parallel_out), 4)
        self.assertTrue(all(img.closed for img in opened_parallel))

        # 3. Second multi-image batch reuses the exact same executor and isolates InvalidRequest per item.
        opened_mixed = []

        def _mixed_prepare(raw, edge=512):
            if raw.startswith(b'bad'):
                raise api.InvalidRequest('input')
            img = _FakePILImage((edge, edge), tag=raw.decode('ascii'))
            opened_mixed.append(img)
            return img

        mixed_items = [
            {'bytes': b'bad-0', 'max_edge': 512},
            'caption one',
            {'bytes': b'good-2', 'max_edge': 200},
            {'bytes': b'bad-3', 'max_edge': 512},
            {'bytes': b'joint-4', 'max_edge': 300, 'text': 'joint text'},
            {'bytes': b'good-5', 'max_edge': 400},
        ]
        with patch.dict(sys.modules, patch_mods), \
             patch.object(module, '_prepare_image', side_effect=_mixed_prepare):
            mixed_out = encoder.encode(mixed_items)

        self.assertIs(encoder._image_executor, first_executor)
        self.assertIsNone(mixed_out[0])
        self.assertIsNone(mixed_out[3])
        expected_seeds = {1: 10.0 + len('caption one'), 2: 200.0, 4: 200.0 + len('joint text'), 5: 400.0}
        for idx, seed in expected_seeds.items():
            self.assertIsInstance(mixed_out[idx], bytes)
            self.assertEqual(len(mixed_out[idx]), 4 * api.DIMENSIONS)
            expected = _reference_l2_rows(np, use_real_numpy, [[seed, 1.0] + [0.0] * (api.DIMENSIONS - 2)])[0]
            self.assertEqual(mixed_out[idx], struct.pack(f'<{api.DIMENSIONS}f', *expected))
        self.assertEqual(len(opened_mixed), 3)
        self.assertTrue(all(img.closed for img in opened_mixed))

        # 4. Unexpected worker failure still closes every opened sibling image.
        opened_on_crash = []

        def _crashing_prepare(raw, edge=512):
            if raw == b'boom':
                raise RuntimeError('unexpected decode failure')
            img = _FakePILImage((edge, edge))
            opened_on_crash.append(img)
            return img

        with patch.dict(sys.modules, patch_mods), \
             patch.object(module, '_prepare_image', side_effect=_crashing_prepare):
            with self.assertRaisesRegex(RuntimeError, 'unexpected decode failure'):
                encoder.encode([
                    {'bytes': b'ok-a', 'max_edge': 256},
                    {'bytes': b'boom', 'max_edge': 256},
                    {'bytes': b'ok-b', 'max_edge': 256},
                ])
        self.assertEqual(len(opened_on_crash), 2)
        self.assertTrue(all(img.closed for img in opened_on_crash))

    def test_paired_ipc_and_json_wire_efficiency_with_bit_parity(self):
        api = _load_embedding_api()
        np, use_real_numpy = _numpy_env()
        batch_size = 32
        raw_rows = [
            [math.sin(i * 1.13 + j * 0.017) for j in range(api.DIMENSIONS)]
            for i in range(batch_size)
        ]
        float_rows = _reference_l2_rows(np, use_real_numpy, raw_rows)
        packed_rows = [struct.pack(f'<{api.DIMENSIONS}f', *row) for row in float_rows]

        # Paired IPC payload size comparison (Modal serializes return values with pickle/cloudpickle).
        before_ipc_bytes = len(pickle.dumps(float_rows, protocol=pickle.HIGHEST_PROTOCOL))
        after_ipc_bytes = len(pickle.dumps(packed_rows, protocol=pickle.HIGHEST_PROTOCOL))
        self.assertGreater(before_ipc_bytes / after_ipc_bytes, 2.0)

        # Verify exact bit-parity on both OpenAI wire formats.
        before_float_resp = api.response_vectors(float_rows, batch_size, 'float')
        after_float_resp = api.response_vectors(packed_rows, batch_size, 'float')
        before_b64_resp = api.response_vectors(float_rows, batch_size, 'base64')
        after_b64_resp = api.response_vectors(packed_rows, batch_size, 'base64')
        self.assertEqual(after_float_resp, before_float_resp)
        self.assertEqual(after_b64_resp, before_b64_resp)

        # Compact JSON saves significant bytes on float responses while decoding identically.
        before_json = json.dumps(before_float_resp, allow_nan=False).encode()
        after_json = json.dumps(after_float_resp, allow_nan=False, separators=(',', ':')).encode()
        self.assertLess(len(after_json), len(before_json))
        self.assertEqual(json.loads(after_json), json.loads(before_json))


if __name__ == '__main__':
    unittest.main()
