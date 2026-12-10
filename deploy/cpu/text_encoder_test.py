"""Owner test of the loopback query encoder's `encoding_format` wire.

Run from the repository root: python3 -m unittest deploy.cpu.text_encoder_test
"""
import base64
import http.client
import json
import math
import queue
import socket
import struct
import sys
import threading
import types
import unittest
from unittest.mock import patch

from deploy.cpu import embedding_server, text_encoder
from deploy.modal import embedding_api


# float32 values a decimal round trip could disturb, padded to the model width.
VECTOR = [0.1, -0.33333334, 1e-8, 3.1415927, -2.5e12, 0.7071068] + [0.0] * (text_encoder.DIMENSIONS - 6)
FLOAT32 = list(struct.unpack(f'<{text_encoder.DIMENSIONS}f', struct.pack(f'<{text_encoder.DIMENSIONS}f', *VECTOR)))


class _Rows:
    def __init__(self, rows):
        self._rows = rows
        self.shape = (len(rows), text_encoder.DIMENSIONS)

    def tolist(self):
        return self._rows


class _Model:
    def encode(self, texts, **_kwargs):
        return _Rows([FLOAT32[:] for _ in texts])


class EncodingFormatTest(unittest.TestCase):
    def setUp(self):
        self.server = text_encoder.create_server(_Model(), port=0)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(2)

    def embed(self, **fields):
        body = {'model': text_encoder.MODEL, 'input': ['task: search result | query: harbor'], **fields}
        connection = http.client.HTTPConnection('127.0.0.1', self.server.server_port, timeout=2)
        try:
            connection.request('POST', '/v1/embeddings', body=json.dumps(body).encode(),
                               headers={'Content-Type': 'application/json'})
            response = connection.getresponse()
            return response.status, json.loads(response.read())
        finally:
            connection.close()

    def test_base64_answers_the_packed_float32_of_the_float_answer(self):
        status, floats = self.embed()
        self.assertEqual(status, 200)
        self.assertEqual(floats['data'][0]['embedding'], FLOAT32)
        status, explicit = self.embed(encoding_format='float')
        self.assertEqual((status, explicit), (200, floats))

        status, packed = self.embed(encoding_format='base64')
        self.assertEqual(status, 200)
        embedding = packed['data'][0]['embedding']
        self.assertIsInstance(embedding, str)
        raw = base64.b64decode(embedding, validate=True)
        self.assertEqual(len(raw), 4 * text_encoder.DIMENSIONS)
        self.assertEqual(list(struct.unpack(f'<{text_encoder.DIMENSIONS}f', raw)), FLOAT32)

    def test_unknown_encoding_format_is_refused(self):
        for value in ('binary', 1, None):
            status, body = self.embed(encoding_format=value)
            self.assertEqual(status, 400, value)
            self.assertEqual(body['error']['code'], 'invalid_request')

    def test_shim_fallback_works_even_when_numpy_is_importable(self):
        with patch.dict(sys.modules, {'numpy': _PackedNumpy}):
            status, packed = self.embed(encoding_format='base64')
        self.assertEqual(status, 200)
        raw = base64.b64decode(packed['data'][0]['embedding'], validate=True)
        self.assertEqual(list(struct.unpack(f'<{text_encoder.DIMENSIONS}f', raw)), FLOAT32)


class _PackedArray:
    """Minimal NumPy-compatible 2D/1D float32/int64 array for stdlib-only tests."""

    def __init__(self, data, dtype='float32'):
        self._data = data
        self.dtype = dtype
        self.flags = types.SimpleNamespace(writeable=True)
        if isinstance(data, list) and data and isinstance(data[0], list):
            self.shape = (len(data), len(data[0]))
        elif isinstance(data, list):
            self.shape = (len(data),)
        else:
            self.shape = ()
        self.tolist_calls = 0

    def astype(self, dtype):
        if dtype in ('float32', '<f4'):
            if len(self.shape) == 2:
                rows = [
                    list(struct.unpack(f'<{len(row)}f', struct.pack(f'<{len(row)}f', *row)))
                    for row in self._data
                ]
                return _PackedArray(rows, dtype=dtype)
            vals = list(struct.unpack(f'<{len(self._data)}f', struct.pack(f'<{len(self._data)}f', *self._data)))
            return _PackedArray(vals, dtype=dtype)
        return _PackedArray([row[:] if isinstance(row, list) else row for row in self._data], dtype=dtype)

    def __itruediv__(self, other):
        rows = []
        for row, denom in zip(self._data, other._data):
            scale = denom[0] if isinstance(denom, list) else denom
            vals = [v / scale for v in row]
            if self.dtype in ('float32', '<f4'):
                vals = list(struct.unpack(f'<{len(vals)}f', struct.pack(f'<{len(vals)}f', *vals)))
            rows.append(vals)
        self._data = rows
        return self

    def __truediv__(self, other):
        copy = _PackedArray([row[:] for row in self._data], dtype=self.dtype)
        copy /= other
        return copy

    def __getitem__(self, key):
        if key == (None, slice(None)) and len(self.shape) == 1:
            return _PackedArray([self._data[:]], dtype=self.dtype)
        return self._data[key]

    def __iter__(self):
        for row in self._data:
            yield _PackedArray(row, dtype=self.dtype)

    def all(self):
        if len(self.shape) == 2:
            return all(all(row) for row in self._data)
        return all(self._data)

    def tobytes(self):
        flat = self._data if len(self.shape) == 1 else [v for row in self._data for v in row]
        return struct.pack(f'<{len(flat)}f', *flat)

    def tolist(self):
        self.tolist_calls += 1
        return [row[:] if isinstance(row, list) else row for row in self._data]


class _PackedNumpy:
    int64 = 'int64'
    float32 = 'float32'

    @staticmethod
    def zeros(shape, dtype='float32'):
        if len(shape) == 2:
            return _PackedArray([[0.0] * shape[1] for _ in range(shape[0])], dtype=dtype)
        return _PackedArray([0.0] * shape[0], dtype=dtype)

    @staticmethod
    def asarray(data, dtype=None):
        if isinstance(data, _PackedArray):
            return data.astype(dtype or data.dtype)
        return _PackedArray(data, dtype=dtype or 'float32')

    @staticmethod
    def ascontiguousarray(arr, dtype='<f4'):
        return arr.astype(dtype)

    @staticmethod
    def isfinite(arr):
        if len(arr.shape) == 2:
            return _PackedArray([[math.isfinite(v) for v in row] for row in arr._data], dtype='bool')
        return _PackedArray([math.isfinite(v) for v in arr._data], dtype='bool')

    @staticmethod
    def maximum(arr, floor):
        return _PackedArray([[max(v, floor) for v in row] for row in arr._data], dtype=arr.dtype)

    @staticmethod
    def concatenate(arrays, axis=0):
        assert axis == 0
        merged = []
        for arr in arrays:
            merged.extend(arr._data)
        return _PackedArray(merged, dtype=arrays[0].dtype)

    class linalg:
        @staticmethod
        def norm(arr, axis=1, keepdims=True):
            assert axis == 1 and keepdims
            return _PackedArray([[math.sqrt(sum(v * v for v in row))] for row in arr._data], dtype=arr.dtype)


# Exact IEEE-754 float32 unit-norm vector: 2*(0.5^2) + 6*(0.25^2) + 8*(0.125^2) = 1.0.
UNIT_FLOAT32 = (
    [0.5, -0.5]
    + [0.25, -0.25] * 3
    + [0.125, -0.125] * 4
    + [0.0] * (text_encoder.DIMENSIONS - 16)
)


class PackedBase64ParityTest(unittest.TestCase):
    def setUp(self):
        self.arrays = []

        class _NumpyModel:
            def __init__(self_inner, rows):
                self_inner.rows = rows

            def encode(self_inner, texts, **_kwargs):
                arr = _PackedArray([self_inner.rows[i % len(self_inner.rows)][:] for i in range(len(texts))],
                                   dtype='float32')
                self.arrays.append(arr)
                return arr

        raw_sin = [math.sin(i + 1) for i in range(text_encoder.DIMENSIONS)]
        sin_norm = math.sqrt(sum(v * v for v in raw_sin))
        sin_f32 = list(struct.unpack(
            f'<{text_encoder.DIMENSIONS}f',
            struct.pack(f'<{text_encoder.DIMENSIONS}f', *(v / sin_norm for v in raw_sin)),
        ))
        self.model = _NumpyModel([UNIT_FLOAT32, sin_f32])
        self.server = text_encoder.create_server(self.model, port=0)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(2)

    def embed(self, texts, **fields):
        body = {'model': text_encoder.MODEL, 'input': texts, **fields}
        connection = http.client.HTTPConnection('127.0.0.1', self.server.server_port, timeout=2)
        try:
            connection.request('POST', '/v1/embeddings', body=json.dumps(body).encode(),
                               headers={'Content-Type': 'application/json'})
            response = connection.getresponse()
            return response.status, json.loads(response.read())
        finally:
            connection.close()

    def test_base64_uses_packed_bytes_with_bit_exact_float32_parity(self):
        texts = ['task: search result | query: harbor', 'task: search result | query: tide']
        with patch.dict(sys.modules, {'numpy': _PackedNumpy}):
            status_f, floats = self.embed(texts, encoding_format='float')
            self.assertEqual(status_f, 200)
            self.assertEqual(self.arrays[-1].tolist_calls, 1)

            with patch.object(embedding_api, 'pack_float32_base64',
                              side_effect=AssertionError('packed path must skip struct.pack')), \
                    patch.object(text_encoder, 'encode_batch',
                                 wraps=text_encoder.encode_batch) as spy:
                status_b, packed = self.embed(texts, encoding_format='base64')

        self.assertEqual(status_b, 200)
        spy.assert_called_once_with(self.model, texts, packed=True)
        # Packed path skips per-float Python boxing via tolist().
        self.assertEqual(self.arrays[-1].tolist_calls, 0)

        # Row 0 (exact float32 unit vector) matches float response bit-for-bit.
        raw0 = base64.b64decode(packed['data'][0]['embedding'], validate=True)
        self.assertEqual(len(raw0), 4 * text_encoder.DIMENSIONS)
        self.assertEqual(raw0, struct.pack(f'<{text_encoder.DIMENSIONS}f', *floats['data'][0]['embedding']))

        # Row 1 matches float32-renormalized little-endian IEEE-754 bytes bit-for-bit.
        row1_f = floats['data'][1]['embedding']
        row1_norm = math.sqrt(sum(v * v for v in row1_f))
        expected1 = struct.pack(f'<{text_encoder.DIMENSIONS}f', *(v / row1_norm for v in row1_f))
        raw1 = base64.b64decode(packed['data'][1]['embedding'], validate=True)
        self.assertEqual(raw1, expected1)

    def test_packed_path_rejects_non_finite_embeddings(self):
        self.model.rows = [[float('nan')] * text_encoder.DIMENSIONS]
        with patch.dict(sys.modules, {'numpy': _PackedNumpy}):
            status, body = self.embed(['task: search result | query: bad'], encoding_format='base64')
        self.assertEqual(status, 503)
        self.assertEqual(body['error']['code'], 'encoding_failed')


class _SingletonTokenizer:
    """HF-compatible tokenizer shim tracking encode() vs encode_batch() calls."""

    def __init__(self):
        self.max_length = None
        self.pad_id = None
        self.single_calls = []
        self.batch_calls = []

    def token_to_id(self, token):
        return 0 if token == '<pad>' else None

    def enable_padding(self, *, pad_id, pad_token):
        self.pad_id = pad_id

    def enable_truncation(self, *, max_length):
        self.max_length = max_length

    def _tokenize(self, text):
        return [10 + (ord(word[0]) % 97) + index for index, word in enumerate(text.split())][:self.max_length]

    def encode(self, text):
        self.single_calls.append(text)
        ids = self._tokenize(text)
        return types.SimpleNamespace(ids=ids, attention_mask=[1] * len(ids))

    def encode_batch(self, texts):
        self.batch_calls.append(list(texts))
        rows = [self._tokenize(text) for text in texts]
        width = max(len(row) for row in rows)
        return [
            types.SimpleNamespace(
                ids=row + [self.pad_id] * (width - len(row)),
                attention_mask=[1] * len(row) + [0] * (width - len(row)),
            )
            for row in rows
        ]


class _RecordingSession:
    def __init__(self):
        self.feeds = []

    def get_inputs(self):
        return [types.SimpleNamespace(name='input_ids'), types.SimpleNamespace(name='attention_mask')]

    def get_outputs(self):
        return [types.SimpleNamespace(name='sentence_embedding')]

    def run(self, _outputs, feeds):
        self.feeds.append(feeds)
        rows = []
        for ids, mask in zip(feeds['input_ids'].tolist(), feeds['attention_mask'].tolist()):
            active = [tok for tok, keep in zip(ids, mask) if keep]
            rows.append([float(sum(active)), float(len(active))] + [0.0] * (text_encoder.DIMENSIONS - 2))
        return [_PackedArray(rows, dtype='float32')]


class SingletonTokenizationTest(unittest.TestCase):
    def test_singleton_uses_encode_with_newaxis_and_matches_batch_tokens_and_truncation(self):
        tokenizer = _SingletonTokenizer()
        session = _RecordingSession()
        encoder = text_encoder.OnnxTextEncoder(session, tokenizer, _PackedNumpy, max_length=16)

        for query in ('alpha beta gamma', ' '.join(f'w{i}' for i in range(16)), ' '.join(f'w{i}' for i in range(40))):
            with self.subTest(query_words=len(query.split())):
                single_vec = encoder.encode([query], convert_to_numpy=False)
                single_feed = session.feeds[-1]
                self.assertEqual(tokenizer.single_calls[-1], query)
                self.assertEqual(tokenizer.batch_calls, [])

                expected = tokenizer.encode_batch([query])[0]
                self.assertEqual(single_feed['input_ids'].shape, (1, len(expected.ids)))
                self.assertEqual(single_feed['input_ids'].dtype, _PackedNumpy.int64)
                self.assertEqual(single_feed['input_ids'].tolist(), [expected.ids])
                self.assertEqual(single_feed['attention_mask'].tolist(), [[1] * len(expected.ids)])
                tokenizer.batch_calls.clear()

                # Multi-item batch uses encode_batch and yields the same vector for the same query.
                batch_vecs = encoder.encode([query, 'short'], convert_to_numpy=False)
                self.assertEqual(len(tokenizer.batch_calls), 1)
                self.assertEqual(single_vec[0], batch_vecs[0])
                tokenizer.batch_calls.clear()


class CachedHealthResponseTest(unittest.TestCase):
    def test_health_json_bytes_are_cached_once_in_server_init(self):
        metadata = {
            'status': 'ok',
            'model': text_encoder.MODEL,
            'model_revision': text_encoder.MODEL_REVISION,
            'source_revision': text_encoder.SOURCE_REVISION,
            'dimensions': text_encoder.DIMENSIONS,
            'backend': 'onnx',
        }
        expected_raw = json.dumps(metadata, allow_nan=False, separators=(',', ':')).encode('utf-8')
        server = text_encoder.create_server(_Model(), metadata=metadata, port=0)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            self.assertEqual(server.health_body, expected_raw)
            connection = http.client.HTTPConnection('127.0.0.1', server.server_port, timeout=2)
            try:
                with patch.object(text_encoder.json, 'dumps',
                                  side_effect=AssertionError('/health must serve pre-serialized bytes')):
                    for _ in range(3):
                        connection.request('GET', '/health')
                        response = connection.getresponse()
                        body = response.read()
                        self.assertEqual(response.status, 200)
                        self.assertEqual(body, expected_raw)
                        self.assertEqual(response.getheader('Content-Length'), str(len(expected_raw)))
                        self.assertEqual(json.loads(body), metadata)
            finally:
                connection.close()
        finally:
            server.shutdown()
            server.server_close()
            thread.join(2)


class SocketPolicyTest(unittest.TestCase):
    def test_only_the_query_encoder_disables_nagle(self):
        observed = queue.Queue()

        def inspect_socket(handler):
            observed.put(handler.connection.getsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY))

        with patch.object(text_encoder.EncoderHandler, 'handle', inspect_socket), \
                text_encoder.create_server(_Model(), port=0) as query_server, \
                embedding_server.create_server(_Model(), 'test-token', host='127.0.0.1', port=0) as network_server:
            for server, expected in ((query_server, 1), (network_server, 0)):
                with self.subTest(server=server.RequestHandlerClass.__name__):
                    worker = threading.Thread(target=server.handle_request, daemon=True)
                    worker.start()
                    with socket.create_connection(server.server_address, timeout=2):
                        self.assertEqual(observed.get(timeout=2), expected)
                    worker.join(2)


if __name__ == '__main__':
    unittest.main()
