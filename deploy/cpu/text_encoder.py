"""Loopback-only, offline CPU text embeddings for the hosted query path."""

import argparse
import functools
import http.server
import importlib.metadata
import io
import json
import os
import pathlib
import socket
import socketserver
import threading
import time

from deploy.modal.embedding_api import (
    DIMENSIONS,
    MODEL,
    InvalidRequest,
    encode_batch,
    request_encoding_format,
    request_texts,
    response_vectors,
    unique_members,
)
from scripts.prepare_query_encoder import verify_model


MODEL_REVISION = '914f7f89142e33e7'
SOURCE_REVISION = '914f7f89142e33e77833254d9c9b90c3cef7303b'
RUNTIME_LOCK_PATH = pathlib.Path('/app/third_party/query-encoder/model-lock.json')
REPOSITORY_LOCK_PATH = pathlib.Path(__file__).resolve().parents[2] / 'third_party' / 'query-encoder' / 'model-lock.json'
DEFAULT_MODEL_DIR = pathlib.Path('/opt/query-encoder/model')
DEFAULT_PORT = 9995
DEFAULT_THREADS = 4
DEFAULT_TIMEOUT_MS = 1000
MIN_TIMEOUT_MS = 1
MAX_TIMEOUT_MS = 10000
MAX_BODY = 512 * 1024
MAX_RUNNING = 2
MAX_RUNNING_CAP = 8
MAX_WAITING = 16
MAX_HANDLERS = 32
WARMUP_TEXT = 'task: search result | query: readiness'
HEADER_TIMEOUT_SECONDS = MAX_TIMEOUT_MS / 1000
KEEPALIVE_TIMEOUT_SECONDS = 30.0
BACKEND_AUTO = 'auto'
BACKEND_ONNX = 'onnx'
BACKEND_PYTORCH = 'pytorch'
SUPPORTED_BACKENDS = (BACKEND_AUTO, BACKEND_ONNX, BACKEND_PYTORCH)
DEFAULT_ONNX_MODEL_FILE = 'onnx/model_quantized.onnx'
MAX_SEQUENCE_LENGTH = 2048
DEFAULT_QUERY_MAX_TOKENS = 256
MIN_QUERY_MAX_TOKENS = 32
# Startup warmup length: a representative short query, so startup stays fast.
WARMUP_TOKENS = 32
MULTIMODAL_FEATURE_DIM = 512
ONNX_MATMUL_NBITS_ACCURACY_LEVEL = 4
_MULTIMODAL_INPUTS = ('image_features', 'video_features', 'audio_features')


class RequestFailure(Exception):
    def __init__(self, status, code, param=None):
        self.status = status
        self.code = code
        self.param = param


def _default_lock_path():
    return RUNTIME_LOCK_PATH if RUNTIME_LOCK_PATH.exists() else REPOSITORY_LOCK_PATH


def _metadata(lock, *, threads=None, backend=None, precision=None,
              onnxruntime_version=None, torch_version=None):
    if (lock.get('model') != MODEL or lock.get('model_revision') != MODEL_REVISION
            or lock.get('source_revision') != SOURCE_REVISION
            or lock.get('dimensions') != DIMENSIONS):
        raise RuntimeError('query encoder lock identity does not match the service')
    metadata = {
        'status': 'ok',
        'model': MODEL,
        'model_revision': MODEL_REVISION,
        'source_revision': SOURCE_REVISION,
        'dimensions': DIMENSIONS,
    }
    if threads is not None:
        metadata['threads'] = threads
        if backend is not None:
            metadata['backend'] = backend
        if precision is not None:
            metadata['precision'] = precision
        if backend == BACKEND_ONNX:
            metadata.update({
                'onnxruntime_version': onnxruntime_version or 'unknown',
                'tokenizers_version': _distribution_version('tokenizers'),
                'numpy_version': _distribution_version('numpy'),
            })
        else:
            metadata.update({
                'torch_version': torch_version or 'unknown',
                'sentence_transformers_version': _distribution_version('sentence-transformers'),
                'transformers_version': _distribution_version('transformers'),
                'pillow_version': _distribution_version('pillow'),
            })
    return metadata


def _distribution_version(name):
    try:
        return importlib.metadata.version(name)
    except importlib.metadata.PackageNotFoundError:
        return 'unknown'


def _bounded_threads(threads):
    if type(threads) is not int or not 1 <= threads <= 32:
        raise ValueError('threads must be an integer from 1 to 32')
    return threads


def _available_cpus():
    return max(1, os.cpu_count() or DEFAULT_THREADS)


def _resolve_threads(threads=None):
    """Select total CPU thread budget from explicit config, env override, or host CPUs."""
    if threads is not None:
        return _bounded_threads(threads)
    raw = os.environ.get('QUIVR_QUERY_ENCODER_THREADS')
    if raw is not None and raw.strip():
        stripped = raw.strip()
        if not stripped.isascii() or not stripped.isdecimal():
            raise ValueError('QUIVR_QUERY_ENCODER_THREADS must be an integer')
        return _bounded_threads(int(stripped))
    return min(DEFAULT_THREADS, _available_cpus())


def _resolve_max_running(*, threads=None, max_running=None):
    """Select concurrent inference slots and cap them at the CPU thread budget."""
    effective_threads = (
        threads if type(threads) is int and threads >= 1 else _resolve_threads()
    )
    if max_running is not None:
        if type(max_running) is not int or not 1 <= max_running <= MAX_RUNNING_CAP:
            raise ValueError(f'max_running must be an integer from 1 to {MAX_RUNNING_CAP}')
        return min(max_running, effective_threads)
    raw = os.environ.get('QUIVR_QUERY_ENCODER_MAX_RUNNING')
    if raw is not None and raw.strip():
        stripped = raw.strip()
        if not stripped.isascii() or not stripped.isdecimal():
            raise ValueError('QUIVR_QUERY_ENCODER_MAX_RUNNING must be an integer')
        value = int(stripped)
        if not 1 <= value <= MAX_RUNNING_CAP:
            raise ValueError(
                f'QUIVR_QUERY_ENCODER_MAX_RUNNING must be from 1 to {MAX_RUNNING_CAP}'
            )
        return min(value, effective_threads)
    return min(MAX_RUNNING, effective_threads)


def _resolve_intra_op_threads(*, threads, max_running):
    """Split the total thread budget across concurrent slots without oversubscribing CPUs."""
    return max(1, _bounded_threads(threads) // max_running)


def _resolve_max_tokens(max_tokens=None):
    """Select query truncation length from explicit config, env override, or query default."""
    if max_tokens is not None:
        if type(max_tokens) is not int or not MIN_QUERY_MAX_TOKENS <= max_tokens <= MAX_SEQUENCE_LENGTH:
            raise ValueError(
                f'max_tokens must be an integer from {MIN_QUERY_MAX_TOKENS} to {MAX_SEQUENCE_LENGTH}'
            )
        return max_tokens
    raw = os.environ.get('QUIVR_QUERY_ENCODER_MAX_TOKENS')
    if raw is not None and raw.strip():
        stripped = raw.strip()
        if not stripped.isascii() or not stripped.isdecimal():
            raise ValueError('QUIVR_QUERY_ENCODER_MAX_TOKENS must be an integer')
        value = int(stripped)
        if not MIN_QUERY_MAX_TOKENS <= value <= MAX_SEQUENCE_LENGTH:
            raise ValueError(
                f'QUIVR_QUERY_ENCODER_MAX_TOKENS must be from {MIN_QUERY_MAX_TOKENS} to {MAX_SEQUENCE_LENGTH}'
            )
        return value
    return DEFAULT_QUERY_MAX_TOKENS


def _resolve_backend(lock, backend=None):
    """Select onnx or pytorch from explicit config, env override, or lock contents."""
    raw = backend if backend is not None else os.environ.get('QUIVR_QUERY_ENCODER_BACKEND', BACKEND_AUTO)
    if not isinstance(raw, str):
        raise ValueError('query encoder backend must be auto, onnx or pytorch')
    selected = raw.strip().lower() or BACKEND_AUTO
    if selected not in SUPPORTED_BACKENDS:
        raise ValueError('query encoder backend must be auto, onnx or pytorch')
    files = lock.get('files', {})
    has_onnx = bool(lock.get('model_file') and str(lock['model_file']).endswith('.onnx')) or any(
        name.endswith('.onnx') for name in files
    )
    has_pytorch = 'model.safetensors' in files
    if selected == BACKEND_AUTO:
        lock_backend = lock.get('backend')
        if lock_backend in (BACKEND_ONNX, BACKEND_PYTORCH):
            selected = lock_backend
        else:
            selected = BACKEND_ONNX if has_onnx else BACKEND_PYTORCH
    if selected == BACKEND_ONNX and not has_onnx:
        raise RuntimeError('onnx backend requires a locked ONNX model asset')
    if selected == BACKEND_PYTORCH and not has_pytorch:
        raise RuntimeError('pytorch backend requires a locked PyTorch model asset')
    return selected


def _onnx_model_file(lock):
    model_file = lock.get('model_file')
    if model_file:
        return model_file
    if DEFAULT_ONNX_MODEL_FILE in lock.get('files', {}):
        return DEFAULT_ONNX_MODEL_FILE
    candidates = sorted(name for name in lock.get('files', {}) if name.endswith('.onnx'))
    if len(candidates) != 1:
        raise RuntimeError('unable to identify a single ONNX model file in lock')
    return candidates[0]


def _patch_matmul_nbits_accuracy_level(raw, accuracy_level=ONNX_MATMUL_NBITS_ACCURACY_LEVEL):
    """Set MatMulNBits accuracy_level in an ONNX ModelProto without extra dependencies.

    ONNX Runtime CPU executes MatMulNBits with accuracy_level=4 using its fast
    MLAS INT8 GEMM kernels (AVX-512 VNNI / AVX2) instead of slow FP32 weight
    dequantization, while keeping the on-disk verified model file untouched on
    read-only container filesystems.
    """
    if type(accuracy_level) is not int or not 0 <= accuracy_level <= 4:
        raise ValueError('accuracy_level must be an integer from 0 to 4')

    def read_varint(buf, pos):
        value = 0
        shift = 0
        while True:
            byte = buf[pos]
            pos += 1
            value |= (byte & 0x7F) << shift
            if not (byte & 0x80):
                return value, pos
            shift += 7
            if shift > 63:
                raise ValueError('invalid protobuf varint')

    def encode_varint(value):
        out = bytearray()
        while True:
            byte = value & 0x7F
            value >>= 7
            if value:
                out.append(byte | 0x80)
            else:
                out.append(byte)
                return bytes(out)

    def encode_bytes_field(field_no, data):
        return encode_varint((field_no << 3) | 2) + encode_varint(len(data)) + data

    def encode_varint_field(field_no, value):
        return encode_varint((field_no << 3) | 0) + encode_varint(value)

    def iter_fields(buf):
        pos = 0
        end = len(buf)
        while pos < end:
            start = pos
            tag, pos = read_varint(buf, pos)
            field_no = tag >> 3
            wire_type = tag & 7
            if wire_type == 0:
                value, pos = read_varint(buf, pos)
            elif wire_type == 1:
                if pos + 8 > end:
                    raise ValueError('truncated protobuf fixed64')
                value, pos = buf[pos:pos + 8], pos + 8
            elif wire_type == 2:
                length, pos = read_varint(buf, pos)
                if pos + length > end:
                    raise ValueError('truncated protobuf length-delimited field')
                value, pos = buf[pos:pos + length], pos + length
            elif wire_type == 5:
                if pos + 4 > end:
                    raise ValueError('truncated protobuf fixed32')
                value, pos = buf[pos:pos + 4], pos + 4
            else:
                raise ValueError(f'unsupported protobuf wire type: {wire_type}')
            yield field_no, wire_type, value, buf[start:pos]

    def attr_name(attr_bytes):
        for field_no, wire_type, value, _ in iter_fields(attr_bytes):
            if field_no == 1 and wire_type == 2:
                return value
        return b''

    # AttributeProto: name(1)='accuracy_level', i(3)=accuracy_level, type(20)=INT(2).
    acc_attr = (
        encode_bytes_field(1, b'accuracy_level')
        + encode_varint_field(3, accuracy_level)
        + encode_varint_field(20, 2)
    )

    def patch_node(node_bytes):
        fields = list(iter_fields(node_bytes))
        if not any(field_no == 4 and wire_type == 2 and value == b'MatMulNBits'
                   for field_no, wire_type, value, _ in fields):
            return node_bytes
        out = bytearray()
        for field_no, wire_type, value, raw_field in fields:
            if field_no == 5 and wire_type == 2 and attr_name(value) == b'accuracy_level':
                continue
            out.extend(raw_field)
        out.extend(encode_bytes_field(5, acc_attr))
        return bytes(out)

    def patch_graph(graph_bytes):
        out = bytearray()
        for field_no, wire_type, value, raw_field in iter_fields(graph_bytes):
            if field_no == 1 and wire_type == 2:
                out.extend(encode_bytes_field(1, patch_node(value)))
            else:
                out.extend(raw_field)
        return bytes(out)

    out = bytearray()
    for field_no, wire_type, value, raw_field in iter_fields(raw):
        if field_no == 7 and wire_type == 2:
            out.extend(encode_bytes_field(7, patch_graph(value)))
        else:
            out.extend(raw_field)
    return bytes(out)


class OnnxTextEncoder:
    """Offline CPU text encoder backed by ONNX Runtime and HuggingFace tokenizers."""

    def __init__(self, session, tokenizer, np_module, *, max_length=MAX_SEQUENCE_LENGTH):
        self._session = session
        self._tokenizer = tokenizer
        self._np = np_module
        self._input_names = {item.name for item in session.get_inputs()}
        self._output_names = [item.name for item in session.get_outputs()]
        self._has_sentence_embedding = 'sentence_embedding' in self._output_names
        if not self._has_sentence_embedding and 'last_hidden_state' not in self._output_names:
            raise RuntimeError('ONNX graph must expose sentence_embedding or last_hidden_state')
        pad_id = tokenizer.token_to_id('<pad>')
        self._pad_id = 0 if pad_id is None else pad_id
        tokenizer.enable_padding(pad_id=self._pad_id, pad_token='<pad>')
        tokenizer.enable_truncation(max_length=max_length)
        # A singleton has no padded positions under batch-longest padding.
        # Reuse small masks across queries of the same token length.
        @functools.lru_cache(maxsize=32)
        def single_mask(length):
            mask = np_module.asarray([[1] * length], dtype=np_module.int64)
            mask.flags.writeable = False
            return mask

        self._single_mask = single_mask
        self._empty_features = np_module.zeros((0, MULTIMODAL_FEATURE_DIM), dtype=np_module.float32)
        self._empty_features.flags.writeable = False
        self._has_single_encode = callable(getattr(tokenizer, 'encode', None))
        self._supports_newaxis = hasattr(self._empty_features, '__getitem__')

    def encode(self, texts, *, prompt='', batch_size=32, show_progress_bar=False,
               convert_to_numpy=True, normalize_embeddings=True):
        del show_progress_bar
        np = self._np
        if isinstance(texts, str):
            texts = [texts]
        if prompt:
            texts = [prompt + text for text in texts]
        if not texts:
            return np.zeros((0, DIMENSIONS), dtype=np.float32)
        if len(texts) == 1:
            ids = (
                self._tokenizer.encode(texts[0]).ids
                if self._has_single_encode
                else self._tokenizer.encode_batch(texts)[0].ids
            )
            input_ids = (
                np.asarray(ids, dtype=np.int64)[None, :]
                if self._supports_newaxis
                else np.asarray([ids], dtype=np.int64)
            )
            attention_mask = self._single_mask(len(ids))
            result = self._embed(input_ids, attention_mask, normalize_embeddings)
            return result if convert_to_numpy else result.tolist()
        chunks = []
        step = max(1, int(batch_size))
        for start in range(0, len(texts), step):
            batch = texts[start:start + step]
            encoded = self._tokenizer.encode_batch(batch)
            input_ids = np.asarray([item.ids for item in encoded], dtype=np.int64)
            attention_mask = np.asarray([item.attention_mask for item in encoded], dtype=np.int64)
            chunks.append(self._embed(input_ids, attention_mask, normalize_embeddings))
        result = chunks[0] if len(chunks) == 1 else np.concatenate(chunks, axis=0)
        return result if convert_to_numpy else result.tolist()

    def warmup(self):
        """Run one synthetic WARMUP_TOKENS-token encode so the first real query skips ORT cold start.

        Queries themselves are never padded (padding costs more compute than it saves on CPU);
        only this synthetic input is padded, with attention_mask 0 past the real tokens.
        """
        np = self._np
        item = self._tokenizer.encode_batch([WARMUP_TEXT])[0]
        pad = max(0, WARMUP_TOKENS - len(item.ids))
        input_ids = np.asarray([list(item.ids) + [self._pad_id] * pad], dtype=np.int64)
        attention_mask = np.asarray([list(item.attention_mask) + [0] * pad], dtype=np.int64)
        return self._embed(input_ids, attention_mask, True).tolist()

    def _embed(self, input_ids, attention_mask, normalize_embeddings):
        np = self._np
        feeds = {'input_ids': input_ids, 'attention_mask': attention_mask}
        for name in _MULTIMODAL_INPUTS:
            if name in self._input_names:
                feeds[name] = self._empty_features
        if self._has_sentence_embedding:
            vectors = self._session.run(['sentence_embedding'], feeds)[0]
        else:
            hidden = self._session.run(['last_hidden_state'], feeds)[0]
            mask = attention_mask[:, :, None].astype(np.float32)
            denom = np.maximum(mask.sum(axis=1), 1e-12)
            vectors = (hidden * mask).sum(axis=1) / denom
        vectors = np.asarray(vectors, dtype=np.float32)
        if normalize_embeddings:
            norms = np.linalg.norm(vectors, axis=1, keepdims=True)
            vectors = vectors / np.maximum(norms, 1e-12)
        return vectors


def _load_onnx_model(model_dir, lock, threads, *, intra_op_threads=None, max_tokens=DEFAULT_QUERY_MAX_TOKENS):
    import numpy as np
    import onnxruntime as ort
    from tokenizers import Tokenizer

    model_root = pathlib.Path(model_dir)
    model_path = model_root / pathlib.PurePosixPath(_onnx_model_file(lock))
    tokenizer_path = model_root / 'tokenizer.json'
    effective_intra_op = threads if intra_op_threads is None else intra_op_threads

    options = ort.SessionOptions()
    options.intra_op_num_threads = effective_intra_op
    options.inter_op_num_threads = 1
    options.graph_optimization_level = ort.GraphOptimizationLevel.ORT_ENABLE_ALL
    # Passive wakeup (allow_spinning=0) avoided unbounded ORT spinning on CPUs
    # shared with co-located Go API workers. A 1 ms spin window with backoff
    # capped at 8 lets workers pick up the next operator and bounds how long
    # they can spin while idle. In the paired concurrency benchmark, the tuned
    # encoder reduced p95 by 29.9% and increased throughput by 40%.
    options.add_session_config_entry('session.intra_op.allow_spinning', '1')
    options.add_session_config_entry('session.intra_op.spin_duration_us', '1000')
    options.add_session_config_entry('session.intra_op.spin_backoff_max', '8')
    options.add_session_config_entry(
        'session.model_external_initializers_file_folder_path',
        str(model_path.parent),
    )
    model_bytes = _patch_matmul_nbits_accuracy_level(
        model_path.read_bytes(),
        accuracy_level=ONNX_MATMUL_NBITS_ACCURACY_LEVEL,
    )
    session = ort.InferenceSession(
        model_bytes,
        sess_options=options,
        providers=['CPUExecutionProvider'],
    )
    tokenizer = Tokenizer.from_file(str(tokenizer_path))
    model = OnnxTextEncoder(session, tokenizer, np, max_length=max_tokens)
    return model, {
        'threads': threads,
        'intra_op_threads': effective_intra_op,
        'max_tokens': max_tokens,
        'backend': BACKEND_ONNX,
        'precision': lock.get('precision', 'int8'),
        'onnxruntime_version': str(ort.__version__),
        'tokenizers_version': _distribution_version('tokenizers'),
        'numpy_version': _distribution_version('numpy'),
    }


def _load_pytorch_model(model_dir, lock, threads, *, intra_op_threads=None, max_tokens=DEFAULT_QUERY_MAX_TOKENS):
    import torch
    from sentence_transformers import SentenceTransformer

    effective_intra_op = threads if intra_op_threads is None else intra_op_threads
    torch.set_num_threads(effective_intra_op)
    torch.set_num_interop_threads(1)
    model = SentenceTransformer(
        str(model_dir),
        local_files_only=True,
        device='cpu',
        config_kwargs={'vision_config': None, 'audio_config': None},
        model_kwargs={'torch_dtype': torch.float32},
    )
    if hasattr(model, 'max_seq_length'):
        model.max_seq_length = max_tokens
    return model, {
        'threads': threads,
        'intra_op_threads': effective_intra_op,
        'max_tokens': max_tokens,
        'backend': BACKEND_PYTORCH,
        'precision': lock.get('precision', 'float32'),
        'torch_version': str(torch.__version__),
        'sentence_transformers_version': _distribution_version('sentence-transformers'),
        'transformers_version': _distribution_version('transformers'),
        'pillow_version': _distribution_version('pillow'),
    }


def load_model(model_dir=DEFAULT_MODEL_DIR, *, threads=None, lock_path=None, backend=None,
               max_running=None, max_tokens=None):
    """Verify assets, load the CPU text model, and warm it before readiness."""
    threads = _resolve_threads(threads)
    effective_max_running = _resolve_max_running(threads=threads, max_running=max_running)
    effective_max_tokens = _resolve_max_tokens(max_tokens)
    os.environ['HF_HUB_OFFLINE'] = '1'
    os.environ['TRANSFORMERS_OFFLINE'] = '1'
    os.environ.setdefault('OMP_WAIT_POLICY', 'PASSIVE')
    lock = verify_model(model_dir, lock_path=lock_path or _default_lock_path())
    identity = _metadata(lock)
    selected_backend = _resolve_backend(lock, backend=backend)

    # Runtime imports happen only after the complete asset tree has passed its lock.
    if selected_backend == BACKEND_ONNX:
        # Concurrent calls share one session's pool. ORT creates N - 1 workers
        # for N intra-op threads, since each running request also supplies a caller.
        intra_op_threads = max(1, threads - effective_max_running + 1)
        model, runtime_metadata = _load_onnx_model(
            model_dir, lock, threads,
            intra_op_threads=intra_op_threads, max_tokens=effective_max_tokens,
        )
    else:
        intra_op_threads = _resolve_intra_op_threads(threads=threads, max_running=effective_max_running)
        model, runtime_metadata = _load_pytorch_model(
            model_dir, lock, threads,
            intra_op_threads=intra_op_threads, max_tokens=effective_max_tokens,
        )
    runtime_metadata['max_running'] = effective_max_running
    # One synthetic warmup before readiness. The ONNX encoder pads it to WARMUP_TOKENS;
    # the PyTorch path has no fixed shapes, so it warms with the plain text.
    warm_vectors = model.warmup() if selected_backend == BACKEND_ONNX else encode_batch(model, [WARMUP_TEXT])
    response_vectors(warm_vectors, 1)
    identity.update(runtime_metadata)
    return model, identity


def _timeout_ms(headers):
    values = headers.get_all('X-Quivr-Timeout-Ms', [])
    if len(values) > 1:
        raise RequestFailure(400, 'invalid_request')
    if not values:
        return DEFAULT_TIMEOUT_MS
    raw = values[0].strip()
    if (not raw or len(raw) > len(str(MAX_TIMEOUT_MS)) or not raw.isascii()
            or not raw.isdecimal()):
        raise RequestFailure(400, 'invalid_request')
    value = int(raw)
    if not MIN_TIMEOUT_MS <= value <= MAX_TIMEOUT_MS:
        raise RequestFailure(400, 'invalid_request')
    return value


def _reject_json_constant(value):
    raise ValueError('non-finite JSON number')


class HeaderReader(io.RawIOBase):
    """Apply an absolute deadline at each socket refill of the HTTP buffer."""

    def __init__(self, connection, deadline):
        super().__init__()
        self.connection = connection
        self.deadline = deadline

    def readable(self):
        return True

    def remaining(self):
        remaining = self.deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError('HTTP header deadline exceeded')
        return remaining

    def readinto(self, buffer):
        if self.deadline is not None:
            self.connection.settimeout(self.remaining())
        return self.connection.recv_into(buffer)


class EncoderHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    server_version = 'QuivrQueryEncoder'
    sys_version = ''

    def log_message(self, *_args):
        # Requests and dependency diagnostics must never enter service logs.
        return

    def log_error(self, *_args):
        return

    def __init__(self, request, client_address, server, *, header_deadline):
        self.header_reader = HeaderReader(request, header_deadline)
        self.keepalive_reuse = False
        super().__init__(request, client_address, server)

    def setup(self):
        super().setup()
        self.rfile.close()
        self.rfile = io.BufferedReader(self.header_reader)

    def handle_one_request(self):
        if self.keepalive_reuse:
            # The idle deadline covers receipt of the entire next request line.
            self.header_reader.deadline = time.monotonic() + KEEPALIVE_TIMEOUT_SECONDS
        try:
            super().handle_one_request()
        finally:
            self.keepalive_reuse = True

    def parse_request(self):
        # A complete line can come from the buffer without a socket refill.
        self.header_reader.remaining()
        if self.keepalive_reuse:
            self.header_reader.deadline = time.monotonic() + HEADER_TIMEOUT_SECONDS
        try:
            parsed = super().parse_request()
            if parsed:
                self.header_reader.remaining()
            return parsed
        finally:
            # The body and inference use the propagated request deadline.
            self.header_reader.deadline = None
            self.connection.settimeout(HEADER_TIMEOUT_SECONDS)

    def handle_expect_100(self):
        self.connection.settimeout(self.header_reader.remaining())
        return super().handle_expect_100()

    def send_error(self, code, *_args, **_kwargs):
        # BaseHTTPRequestHandler's default error page can echo request details.
        if self.header_reader.deadline is not None:
            self.header_reader.remaining()
            self.header_reader.deadline = None
        status = code if 400 <= code <= 599 else 400
        self._error(status, 'invalid_request')

    def _reply_bytes(self, status, raw, *, deadline=None, keep_alive=False):
        should_keep_alive = keep_alive and not self.close_connection and status < 400
        try:
            if deadline is not None:
                remaining = deadline - time.monotonic()
                self.connection.settimeout(max(0.01, min(1.0, remaining)))
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(raw)))
            if should_keep_alive:
                self.send_header('Connection', 'keep-alive')
                self.send_header('Keep-Alive', f'timeout={int(KEEPALIVE_TIMEOUT_SECONDS)}')
            else:
                self.send_header('Connection', 'close')
            self.end_headers()
            self.wfile.write(raw)
            self.wfile.flush()
            if should_keep_alive:
                self.close_connection = False
                self.connection.settimeout(KEEPALIVE_TIMEOUT_SECONDS)
            else:
                self.close_connection = True
        except (BrokenPipeError, ConnectionResetError, OSError):
            # A disconnected caller cannot receive a useful response. The
            # inference thread still reaches its finally block before ending.
            self.close_connection = True

    def _reply(self, status, body, *, deadline=None, keep_alive=False):
        raw = json.dumps(body, allow_nan=False, separators=(',', ':')).encode('utf-8')
        self._reply_bytes(status, raw, deadline=deadline, keep_alive=keep_alive)

    def _error(self, status, code, param=None, *, deadline=None):
        self._reply(status, {
            'error': {
                'message': code,
                'type': 'server_error' if status >= 500 else 'invalid_request_error',
                'code': code,
                'param': param,
            },
        }, deadline=deadline)

    def _deadline(self):
        started = time.monotonic()
        timeout_ms = _timeout_ms(self.headers)
        return started + timeout_ms / 1000

    def _read_body(self, deadline):
        if self.headers.get('Transfer-Encoding'):
            raise RequestFailure(400, 'invalid_request')
        values = self.headers.get_all('Content-Length', [])
        if len(values) != 1:
            raise RequestFailure(400, 'invalid_request')
        raw_length = values[0].strip()
        if not raw_length or not raw_length.isascii() or not raw_length.isdecimal():
            raise RequestFailure(400, 'invalid_request')
        if len(raw_length) > len(str(MAX_BODY)):
            raise RequestFailure(400, 'invalid_request')
        length = int(raw_length)
        if length > MAX_BODY:
            raise RequestFailure(400, 'invalid_request')
        body = bytearray()
        read_chunk = getattr(self.rfile, 'read1', self.rfile.read)
        while len(body) < length:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise RequestFailure(504, 'deadline_exceeded')
            try:
                # Recompute the socket timeout for every bounded read. A
                # client dripping one byte per read cannot extend the deadline.
                self.connection.settimeout(max(0.001, remaining))
                chunk = read_chunk(min(64 * 1024, length - len(body)))
            except (TimeoutError, socket.timeout):
                if deadline <= time.monotonic():
                    raise RequestFailure(504, 'deadline_exceeded') from None
                raise RequestFailure(408, 'request_timeout') from None
            except OSError:
                raise RequestFailure(408, 'request_timeout') from None
            if not chunk:
                raise RequestFailure(400, 'invalid_request')
            body.extend(chunk)
        return bytes(body)

    def _parse_body(self, raw):
        """Return the texts and the requested OpenAI `encoding_format`.

        'base64' answers each vector as its packed little-endian float32
        bytes: about a quarter of the decimal JSON, and no float formatting.
        """
        try:
            body = json.loads(
                raw,
                object_pairs_hook=unique_members,
                parse_constant=_reject_json_constant,
            )
            return request_texts(body), request_encoding_format(body)
        except (InvalidRequest, ValueError, UnicodeError, RecursionError):
            raise RequestFailure(400, 'invalid_request') from None

    def do_GET(self):
        if self.path == '/health':
            self._reply_bytes(200, self.server.health_body, keep_alive=True)
        else:
            self._error(404, 'not_found')

    def do_POST(self):
        if self.path != '/v1/embeddings':
            self._error(404, 'not_found')
            return

        try:
            deadline = self._deadline()
        except RequestFailure as failure:
            self._error(failure.status, failure.code, failure.param)
            return

        if not self.server.admission.acquire(blocking=False):
            self._error(503, 'overloaded', deadline=deadline)
            return
        admitted = True
        running = False
        try:
            texts, encoding_format = self._parse_body(self._read_body(deadline))
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise RequestFailure(504, 'deadline_exceeded')
            if not self.server.running.acquire(timeout=remaining):
                raise RequestFailure(504, 'deadline_exceeded')
            running = True
            if deadline <= time.monotonic():
                raise RequestFailure(504, 'deadline_exceeded')
            packed = encoding_format == 'base64'
            try:
                try:
                    vectors = encode_batch(self.server.model, texts, packed=packed)
                except (AttributeError, ImportError) if packed else ():
                    vectors = encode_batch(self.server.model, texts)
            except Exception:
                self._error(503, 'encoding_failed', deadline=deadline)
                return
            # CPU inference cannot be interrupted safely. Keep the running
            # semaphore until encode_batch has actually returned, then discard
            # vectors if the plugin's deadline elapsed during inference.
            if deadline <= time.monotonic():
                raise RequestFailure(504, 'deadline_exceeded')
            try:
                result = response_vectors(vectors, len(texts), encoding_format)
            except Exception:
                self._error(503, 'encoding_failed', deadline=deadline)
                return
            self._reply(200, result, deadline=deadline, keep_alive=True)
        except RequestFailure as failure:
            self._error(failure.status, failure.code, failure.param, deadline=deadline)
        finally:
            if running:
                self.server.running.release()
            if admitted:
                self.server.admission.release()


class LoopbackEncoderHandler(EncoderHandler):
    # Headers and JSON are separate writes. On reused loopback sockets, Nagle
    # can hold the body until the client sends a delayed ACK for the headers.
    disable_nagle_algorithm = True


def _send_overload(request):
    body = b'{"error":{"message":"overloaded","type":"server_error","code":"overloaded","param":null}}'
    response = (b'HTTP/1.1 503 Service Unavailable\r\n'
                + b'Content-Type: application/json\r\n'
                + ('Content-Length: ' + str(len(body)) + '\r\n').encode('ascii')
                + b'Connection: close\r\n\r\n'
                + body)
    try:
        request.settimeout(0.25)
        request.sendall(response)
    except OSError:
        pass


class BoundedHTTPServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    """Threaded HTTP server with a hard cap on handler threads."""

    daemon_threads = True
    allow_reuse_address = True
    request_queue_size = 32

    def __init__(self, server_address, handler_cls, model, metadata, *,
                 max_handlers=MAX_HANDLERS, max_running=None, max_waiting=MAX_WAITING):
        if type(max_handlers) is not int or max_handlers < 1:
            raise ValueError('max_handlers must be positive')
        threads = metadata.get('threads') if isinstance(metadata, dict) else None
        metadata_running = metadata.get('max_running') if isinstance(metadata, dict) else None
        resolved_running = _resolve_max_running(
            threads=threads,
            max_running=max_running if max_running is not None else metadata_running,
        )
        if type(max_waiting) is not int or max_waiting < 0:
            raise ValueError('max_waiting must be non-negative')
        self.max_running = resolved_running
        self.max_waiting = max_waiting
        self._handler_slots = threading.BoundedSemaphore(max_handlers)
        self.model = model
        self.metadata = metadata
        self.health_body = json.dumps(
            metadata, allow_nan=False, separators=(',', ':'),
        ).encode('utf-8')
        self.admission = threading.BoundedSemaphore(resolved_running + max_waiting)
        self.running = threading.Semaphore(resolved_running)
        super().__init__(server_address, handler_cls)

    def process_request(self, request, client_address):
        if not self._handler_slots.acquire(blocking=False):
            _send_overload(request)
            self.shutdown_request(request)
            return
        try:
            # Charge handler scheduling to the first header deadline.
            deadline = time.monotonic() + HEADER_TIMEOUT_SECONDS
            thread = threading.Thread(
                target=self.process_request_thread,
                args=(request, client_address, deadline),
                daemon=self.daemon_threads,
            )
            thread.start()
        except BaseException:
            self._handler_slots.release()
            self.shutdown_request(request)
            raise

    def process_request_thread(self, request, client_address, deadline):
        try:
            self.RequestHandlerClass(request, client_address, self, header_deadline=deadline)
        except Exception:
            self.handle_error(request, client_address)
        finally:
            try:
                self.shutdown_request(request)
            finally:
                self._handler_slots.release()

    def handle_error(self, *_args):
        # Do not emit dependency errors or request content through the stdlib logger.
        return


def create_server(model, *, metadata=None, host='127.0.0.1', port=DEFAULT_PORT,
                  max_handlers=MAX_HANDLERS, max_running=None, max_waiting=MAX_WAITING):
    if host != '127.0.0.1':
        raise ValueError('query encoder must bind loopback')
    metadata = metadata or {
        'status': 'ok', 'model': MODEL, 'model_revision': MODEL_REVISION,
        'source_revision': SOURCE_REVISION, 'dimensions': DIMENSIONS,
    }
    return BoundedHTTPServer((host, port), LoopbackEncoderHandler, model, metadata,
                             max_handlers=max_handlers, max_running=max_running,
                             max_waiting=max_waiting)


def _parser():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--model-dir', type=pathlib.Path, default=DEFAULT_MODEL_DIR)
    parser.add_argument('--port', type=int, default=DEFAULT_PORT)
    parser.add_argument('--threads', type=int, default=None)
    parser.add_argument('--backend', choices=SUPPORTED_BACKENDS,
                        default=os.environ.get('QUIVR_QUERY_ENCODER_BACKEND', BACKEND_AUTO))
    parser.add_argument('--lock-path', type=pathlib.Path, default=None)
    return parser


def main(argv=None):
    args = _parser().parse_args(argv)
    if not 1 <= args.port <= 65535:
        raise SystemExit('port must be from 1 to 65535')
    try:
        model, metadata = load_model(args.model_dir, threads=args.threads,
                                     lock_path=args.lock_path, backend=args.backend)
        server = create_server(model, port=args.port, metadata=metadata,
                               max_running=metadata.get('max_running'))
    except Exception:
        # Startup diagnostics stay generic: asset and dependency details belong
        # in the supervisor's private health record, never in the HTTP API/log.
        print('query encoder failed to start', file=os.sys.stderr)
        return 1
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
