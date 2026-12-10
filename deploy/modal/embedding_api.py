"""Authenticated ASGI boundary for text and multimodal embeddings; pure stdlib only."""
import base64
import binascii
import hmac
import json
import math
import struct

MODEL = 'google/embeddinggemma-2'
REVISION = '914f7f89142e33e77833254d9c9b90c3cef7303b'
DIMENSIONS = 768
MAX_BODY = 16 * 1024 * 1024  # Fits 64 maximum-size texts even with sixfold JSON escaping.
MAX_MULTIMODAL_BODY = 16 * 1024 * 1024
# Packed passages (512 body tokens plus a title) exceed 2 KiB in UTF-8; the
# model's own 2,048-token window and multimodal.embed's token budget bound the input.
MAX_TEXT_BYTES = 32 * 1024
MAX_TEXT_ITEMS = 64
MAX_IMAGE_ITEMS = 32  # still bounded by MAX_MULTIMODAL_BODY (16 MiB of JSON)
MAX_IMAGE_BYTES = 4 * 1024 * 1024
DEFAULT_IMAGE_MAX_EDGE = 512
MIN_IMAGE_MAX_EDGE = 64
MAX_IMAGE_MAX_EDGE = 1024
_MAX_IMAGE_BASE64_CHARS = ((MAX_IMAGE_BYTES + 2) // 3) * 4
_SUPPORTED_IMAGE_MEDIA_TYPES = frozenset({'image/jpeg', 'image/png', 'image/webp'})
ENCODING_FORMATS = ('float', 'base64')
_TEXT_ITEM_KEYS = frozenset({'type', 'text'})
_IMAGE_ITEM_KEYS = frozenset({'type', 'media_type', 'data', 'text', 'max_edge'})


class InvalidRequest(ValueError):
    def __init__(self, param):
        self.param = param


def unique_members(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise InvalidRequest(None)
        result[key] = value
    return result


def _validate_envelope(body):
    if not isinstance(body, dict):
        raise InvalidRequest(None)
    if body.get('model') != MODEL:
        raise InvalidRequest('model')
    dimensions = body.get('dimensions', DIMENSIONS)
    if type(dimensions) is not int or dimensions != DIMENSIONS:
        raise InvalidRequest('dimensions')
    request_encoding_format(body)


def request_encoding_format(body):
    """OpenAI `encoding_format`: 'float' (default) or opt-in 'base64' little-endian float32."""
    encoding_format = body.get('encoding_format', 'float')
    if not isinstance(encoding_format, str) or encoding_format not in ENCODING_FORMATS:
        raise InvalidRequest('encoding_format')
    return encoding_format


def _validate_text(text):
    if not isinstance(text, str) or not text.strip() or '\x00' in text:
        raise InvalidRequest('input')
    try:
        if len(text.encode('utf-8')) > MAX_TEXT_BYTES:
            raise InvalidRequest('input')
    except UnicodeError:
        raise InvalidRequest('input') from None
    return text


def _has_valid_magic(raw_bytes, media_type):
    if media_type == 'image/jpeg':
        return raw_bytes.startswith(b'\xff\xd8\xff')
    if media_type == 'image/png':
        return raw_bytes.startswith(b'\x89PNG\r\n\x1a\n')
    if media_type == 'image/webp':
        return len(raw_bytes) >= 12 and raw_bytes[:4] == b'RIFF' and raw_bytes[8:12] == b'WEBP'
    return False


def _decode_image_base64(data, media_type):
    if (not isinstance(data, str) or not data or '\x00' in data
            or not data.isascii() or len(data) > _MAX_IMAGE_BASE64_CHARS):
        raise InvalidRequest('input')
    try:
        raw_bytes = base64.b64decode(data.encode('ascii'), validate=True)
    except (binascii.Error, ValueError):
        raise InvalidRequest('input') from None
    if not raw_bytes or len(raw_bytes) > MAX_IMAGE_BYTES:
        raise InvalidRequest('input')
    if not _has_valid_magic(raw_bytes, media_type):
        raise InvalidRequest('input')
    return raw_bytes


def request_texts(body):
    _validate_envelope(body)
    texts = body.get('input')
    if isinstance(texts, str):
        texts = [texts]
    if not isinstance(texts, list) or not 1 <= len(texts) <= MAX_TEXT_ITEMS:
        raise InvalidRequest('input')
    for text in texts:
        _validate_text(text)
    return texts


def request_inputs(body, *, max_items=MAX_TEXT_ITEMS):
    """Validate OpenAI text and multimodal inputs using pure stdlib checks."""
    _validate_envelope(body)
    raw_input = body.get('input')
    if isinstance(raw_input, str):
        return [{'type': 'text', 'text': _validate_text(raw_input)}]
    if not isinstance(raw_input, list) or not 1 <= len(raw_input) <= max_items:
        raise InvalidRequest('input')

    items = []
    image_count = 0
    for entry in raw_input:
        if isinstance(entry, str):
            items.append({'type': 'text', 'text': _validate_text(entry)})
            continue
        if not isinstance(entry, dict):
            raise InvalidRequest('input')
        item_type = entry.get('type')
        if item_type == 'text':
            if set(entry) != _TEXT_ITEM_KEYS:
                raise InvalidRequest('input')
            items.append({'type': 'text', 'text': _validate_text(entry['text'])})
        elif item_type == 'image_base64':
            keys = set(entry)
            if not keys <= _IMAGE_ITEM_KEYS or 'media_type' not in entry or 'data' not in entry:
                raise InvalidRequest('input')
            image_count += 1
            if image_count > MAX_IMAGE_ITEMS:
                raise InvalidRequest('input')
            media_type = entry['media_type']
            if not isinstance(media_type, str) or media_type not in _SUPPORTED_IMAGE_MEDIA_TYPES:
                raise InvalidRequest('input')
            raw_bytes = _decode_image_base64(entry['data'], media_type)
            if 'max_edge' in entry:
                max_edge = entry['max_edge']
                if type(max_edge) is not int or not MIN_IMAGE_MAX_EDGE <= max_edge <= MAX_IMAGE_MAX_EDGE:
                    raise InvalidRequest('input')
            else:
                max_edge = DEFAULT_IMAGE_MAX_EDGE
            normalized = {
                'type': 'image_base64',
                'media_type': media_type,
                'bytes': raw_bytes,
                'max_edge': max_edge,
            }
            if 'text' in entry:
                normalized['text'] = _validate_text(entry['text'])
            items.append(normalized)
        else:
            raise InvalidRequest('input')
    return items


def pack_float32_rows(vectors, count):
    """Cast rows to float32, L2 re-normalize, check finiteness, and pack as `<f4` bytes.

    Returns 3,072-byte little-endian IEEE-754 float32 buffers for NumPy-compatible arrays so
    Modal IPC skips per-float Python boxing and `response_vectors` takes its fast packed path.
    Falls back to `list[list[float]]` only when given a minimal test shim without `tobytes`.
    """
    if vectors.shape != (count, DIMENSIONS):
        raise RuntimeError('unexpected embedding shape')
    import numpy as np
    # Cast to float32 and L2 re-normalize row-wise to remove bfloat16 norm jitter.
    vectors = vectors.astype(np.float32)
    vectors /= np.maximum(np.linalg.norm(vectors, axis=1, keepdims=True), 1e-12)
    if hasattr(vectors, 'tobytes') and hasattr(np, 'ascontiguousarray') and hasattr(np, 'isfinite'):
        if not np.isfinite(vectors).all():
            raise RuntimeError('non-finite embeddings')
        packed = np.ascontiguousarray(vectors, dtype='<f4')
        return [row.tobytes() for row in packed]
    rows = vectors.tolist()
    if any(not math.isfinite(value) for row in rows for value in row):
        raise RuntimeError('non-finite embeddings')
    return rows


def encode_batch(model, texts, *, packed=False):
    """The client supplies prompt bytes; suppress SentenceTransformer defaults."""
    vectors = model.encode(texts, prompt='', batch_size=32, show_progress_bar=False,
                           convert_to_numpy=True, normalize_embeddings=True)
    if vectors.shape != (len(texts), DIMENSIONS):
        raise RuntimeError('unexpected embedding shape')
    if packed:
        return pack_float32_rows(vectors, len(texts))
    return vectors.tolist()


def pack_float32_base64(row):
    """OpenAI-standard base64 of a row as packed little-endian IEEE-754 float32."""
    return base64.b64encode(struct.pack(f'<{len(row)}f', *row)).decode('ascii')


def unpack_float32_base64(data):
    raw = base64.b64decode(data, validate=True)
    if len(raw) != 4 * DIMENSIONS:
        raise ValueError('unexpected base64 embedding length')
    return list(struct.unpack(f'<{DIMENSIONS}f', raw))


_PACKED_ROW_BYTES = 4 * DIMENSIONS
_FLOAT32_ROW_STRUCT = struct.Struct(f'<{DIMENSIONS}f')


def _all_finite_float32(values):
    """True when every unpacked float32 is finite, in one C-level pass.

    A float32 is at most about 3.4e38, so the double sum of 768 finite values cannot overflow,
    while any NaN or infinity makes the sum NaN or infinite.
    """
    return math.isfinite(sum(values))


def response_vectors(vectors, count, encoding_format='float'):
    if len(vectors) != count:
        raise RuntimeError('invalid embeddings')
    encoded = []
    for row in vectors:
        if isinstance(row, (bytes, bytearray, memoryview)):
            raw = bytes(row)
            if len(raw) != _PACKED_ROW_BYTES:
                raise RuntimeError('invalid embeddings')
            unpacked = _FLOAT32_ROW_STRUCT.unpack(raw)
            if not _all_finite_float32(unpacked):
                raise RuntimeError('invalid embeddings')
            encoded.append(base64.b64encode(raw).decode('ascii') if encoding_format == 'base64' else list(unpacked))
        else:
            if (len(row) != DIMENSIONS
                    or any(type(value) not in (int, float) or not math.isfinite(value) for value in row)):
                raise RuntimeError('invalid embeddings')
            encoded.append(pack_float32_base64(row) if encoding_format == 'base64' else row)
    return {'object': 'list', 'model': MODEL,
            'data': [{'object': 'embedding', 'index': index, 'embedding': row}
                     for index, row in enumerate(encoded)]}


def create_app(token, embed, *, embed_multimodal=None):
    """embed is the production async Modal adapter; reject auth before reading inputs."""
    if not token or not token.isascii() or any(c.isspace() for c in token):
        raise ValueError('EMBED_API_KEY must be a nonempty ASCII bearer token without whitespace')
    expected = ('Bearer ' + token).encode()
    modalities = ['text', 'image'] if embed_multimodal is not None else ['text']
    body_limit = MAX_MULTIMODAL_BODY if embed_multimodal is not None else MAX_BODY

    async def app(scope, receive, send):
        if scope['type'] == 'lifespan':
            while True:
                message = await receive()
                if message['type'] == 'lifespan.startup':
                    await send({'type': 'lifespan.startup.complete'})
                elif message['type'] == 'lifespan.shutdown':
                    await send({'type': 'lifespan.shutdown.complete'})
                    return
        if scope['type'] != 'http':
            return

        async def reply(status, body):
            raw = json.dumps(body, allow_nan=False, separators=(',', ':')).encode()
            headers = [(b'content-type', b'application/json'), (b'content-length', str(len(raw)).encode())]
            if status == 401:
                headers.append((b'www-authenticate', b'Bearer'))
            await send({'type': 'http.response.start', 'status': status, 'headers': headers})
            await send({'type': 'http.response.body', 'body': raw})

        async def error(status, code, param=None):
            await reply(status, {'error': {'message': code, 'type': 'invalid_request_error'
                                          if status < 500 else 'server_error', 'code': code, 'param': param}})

        authorization = [value for name, value in scope.get('headers', []) if name.lower() == b'authorization']
        if len(authorization) != 1 or not hmac.compare_digest(authorization[0], expected):
            await error(401, 'unauthorized')
            return
        if scope['path'] == '/health' and scope['method'] == 'GET':
            # Gateway readiness: health never wakes a GPU container.
            await reply(200, {'status': 'ok', 'model': MODEL, 'revision': REVISION,
                              'modalities': modalities})
            return
        if scope['path'] != '/v1/embeddings':
            await error(404, 'not_found')
            return
        if scope['method'] != 'POST':
            await error(405, 'method_not_allowed')
            return
        try:
            raw = bytearray()
            while True:
                message = await receive()
                if message['type'] == 'http.disconnect':
                    return
                chunk = message.get('body', b'')
                if len(raw) + len(chunk) > body_limit:
                    raise InvalidRequest(None)
                raw.extend(chunk)
                if not message.get('more_body', False):
                    break
            parsed = json.loads(raw, object_pairs_hook=unique_members)
            if embed_multimodal is None:
                texts = request_texts(parsed)
                items = None
            else:
                items = request_inputs(parsed)
                texts = [item['text'] for item in items] if all(item['type'] == 'text' for item in items) else None
        except (ValueError, UnicodeError, RecursionError) as exc:
            await error(400, 'invalid_request', getattr(exc, 'param', None))
            return
        try:
            if texts is not None:
                vectors = await embed(texts)
                count = len(texts)
            else:
                vectors = await embed_multimodal(items)
                count = len(items)
            result = response_vectors(vectors, count, request_encoding_format(parsed))
        except InvalidRequest as exc:
            await error(400, 'invalid_request', exc.param)
            return
        except Exception:
            # Dependency errors may contain inputs; never return or log their payloads.
            await error(503, 'encoding_failed')
            return
        await reply(200, result)

    return app
