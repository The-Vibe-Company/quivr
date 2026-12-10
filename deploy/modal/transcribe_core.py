"""Standard-library ASGI gateway for the research transcription service."""

import asyncio
import hmac
import json
import math
import re
from dataclasses import dataclass
from email.parser import BytesHeaderParser
from email.policy import default
from itertools import groupby
from uuid import uuid4

DEFAULT_APP_NAME = 'quivr-transcribe-research'
DEFAULT_MODEL = 'CohereLabs/cohere-transcribe-2.0-vllm'
MODEL_REVISIONS = {
    DEFAULT_MODEL: 'faabecdb2427a8a7d2ea1715927cb8cf8caf4f25',
    'CohereLabs/cohere-transcribe-2.0-nano-vllm': 'afd6933fb4202af436a027b70aa3f8cab490769c',
}
MAX_PAYLOAD_BYTES = 100 * 1024 * 1024
DEFAULT_GPU_MEMORY_UTILIZATION = 0.80
MIN_GPU_MEMORY_UTILIZATION = 0.10
MAX_GPU_MEMORY_UTILIZATION = 0.95
TRANSCRIPTIONS = '/v1/audio/transcriptions'
AUDIO_TYPES = {
    'wav': ('audio/wav', 'audio/x-wav', 'audio/wave', 'audio/vnd.wave'),
    'mp3': ('audio/mpeg', 'audio/mp3'),
    'mpga': ('audio/mpeg', 'audio/mpga'),
    'mpeg': ('audio/mpeg', 'video/mpeg'),
    'mp4': ('audio/mp4', 'video/mp4'),
    'm4a': ('audio/mp4', 'audio/m4a', 'audio/x-m4a'),
    'flac': ('audio/flac', 'audio/x-flac'),
    'ogg': ('audio/ogg', 'application/ogg'),
    'webm': ('audio/webm', 'video/webm'),
}
FORM_FIELDS = {
    'model', 'response_format', 'timestamp_granularities[]', 'language',
    'transcript_mode', 'temperature', 'diarize',
}


@dataclass(frozen=True)
class Config:
    app_name: str
    model: str
    revision: str
    secret_name: str
    min_containers: int
    max_containers: int
    max_payload_bytes: int
    diarize_enabled: bool
    gpu_memory_utilization: float = DEFAULT_GPU_MEMORY_UTILIZATION


def format_gpu_memory_utilization(value):
    text = str(value)
    whole, _, frac = text.partition('.')
    return f'{whole}.{frac.ljust(2, "0")}'


def config_from_env(env):
    app_name = env.get('TRANSCRIBE_APP_NAME', DEFAULT_APP_NAME)
    if not re.fullmatch(r'[a-z0-9][a-z0-9-]{0,63}', app_name) or 'quivr-inference' in app_name:
        raise ValueError('TRANSCRIBE_APP_NAME must be a valid research app name')
    model = env.get('TRANSCRIBE_MODEL', DEFAULT_MODEL)
    if model not in MODEL_REVISIONS:
        raise ValueError('TRANSCRIBE_MODEL must select a pinned Cohere Transcribe 2 model')
    minimum = int(env.get('TRANSCRIBE_MIN_CONTAINERS', '0'))
    maximum = int(env.get('TRANSCRIBE_MAX_CONTAINERS', '1'))
    if not 0 <= minimum <= maximum == 1:
        raise ValueError('required container bounds: 0 <= min_containers <= max_containers == 1')
    limit = int(env.get('TRANSCRIBE_MAX_PAYLOAD_BYTES', str(MAX_PAYLOAD_BYTES)))
    if not 0 < limit <= MAX_PAYLOAD_BYTES:
        raise ValueError('TRANSCRIBE_MAX_PAYLOAD_BYTES must be between 1 byte and 100 MiB')
    secret = env.get('TRANSCRIBE_SECRET_NAME', 'quivr-inference')
    if not secret.strip():
        raise ValueError('TRANSCRIBE_SECRET_NAME must be nonempty')
    diarize_enabled = env.get('TRANSCRIBE_DIARIZE_ENABLED', '1')
    if diarize_enabled not in ('0', '1'):
        raise ValueError('TRANSCRIBE_DIARIZE_ENABLED must be 0 or 1')
    raw_gpu_memory_utilization = env.get(
        'TRANSCRIBE_GPU_MEMORY_UTILIZATION',
        format_gpu_memory_utilization(DEFAULT_GPU_MEMORY_UTILIZATION),
    )
    try:
        gpu_memory_utilization = float(raw_gpu_memory_utilization)
    except ValueError:
        raise ValueError('TRANSCRIBE_GPU_MEMORY_UTILIZATION must be a float in (0.10, 0.95]') from None
    if not (
        math.isfinite(gpu_memory_utilization)
        and MIN_GPU_MEMORY_UTILIZATION < gpu_memory_utilization <= MAX_GPU_MEMORY_UTILIZATION
    ):
        raise ValueError('TRANSCRIBE_GPU_MEMORY_UTILIZATION must be a float in (0.10, 0.95]')
    return Config(app_name, model, MODEL_REVISIONS[model], secret, minimum, maximum, limit,
                  diarize_enabled == '1', gpu_memory_utilization)


def require_apache_license(license_id):
    if license_id != 'apache-2.0':
        raise ValueError('pinned model card must declare apache-2.0')


def require_diarization_license(license_id):
    if license_id != 'openmdw-1.1':
        raise ValueError('pinned diarization model card must declare openmdw-1.1')


class RequestError(ValueError):
    def __init__(self, status, message):
        super().__init__(message)
        self.status = status


async def read_body(receive, content_length, limit):
    if content_length is not None:
        if not content_length.isdigit() or len(content_length) > 20:
            raise RequestError(400, 'Invalid Content-Length')
        if int(content_length) > limit:
            raise RequestError(413, 'Upload exceeds the payload limit')
    body = bytearray()
    while True:
        event = await receive()
        if event['type'] == 'http.disconnect':
            return None
        chunk = event.get('body', b'')
        if len(body) + len(chunk) > limit:
            raise RequestError(413, 'Upload exceeds the payload limit')
        body.extend(chunk)
        if not event.get('more_body', False):
            return body


def parse_upload(content_type, body, model):
    parser = BytesHeaderParser(policy=default)
    header = parser.parsebytes(b'Content-Type: ' + content_type + b'\r\n\r\n')
    if header.get_content_type() != 'multipart/form-data':
        raise RequestError(415, 'Use multipart/form-data with an audio file')
    boundary = header.get_boundary() or ''
    if not re.fullmatch(r"[0-9A-Za-z'()+_,./:=? -]{1,70}", boundary) or boundary.endswith(' '):
        raise RequestError(400, 'Invalid multipart boundary')

    # Scan only MIME delimiter lines. Parse headers separately to preserve binary audio bytes.
    delimiter = re.compile(rb'(?:\A|\r\n)--' + re.escape(boundary.encode()) + rb'(--)?(?:\r\n|\Z)')
    markers = delimiter.finditer(body)
    marker = next(markers, None)
    if marker is None or marker.start() != 0:
        raise RequestError(400, 'Invalid multipart body')
    fields = {}
    audio = None
    while not marker[1]:
        start = marker.end()
        marker = next(markers, None)
        if marker is None:
            raise RequestError(400, 'Missing closing multipart boundary')
        header_end = body.find(b'\r\n\r\n', start, min(start + 4096, marker.start()))
        if header_end < 0:
            raise RequestError(400, 'Invalid multipart part headers')
        headers = parser.parsebytes(body[start:header_end] + b'\r\n\r\n')
        if (headers.defects or headers.get_content_disposition() != 'form-data'
                or len(headers.get_all('Content-Disposition', [])) != 1
                or len(headers.get_all('Content-Type', [])) > 1
                or 'Content-Transfer-Encoding' in headers):
            raise RequestError(400, 'Invalid multipart part headers')
        name = headers.get_param('name', header='content-disposition')
        filename = headers.get_filename()
        payload_start = header_end + 4
        if name == 'file' and audio is None:
            extension = (filename or '').rpartition('.')[2].lower() if filename and '.' in filename else ''
            allowed_types = AUDIO_TYPES.get(extension)
            mime = headers.get_content_type() if 'Content-Type' in headers else 'application/octet-stream'
            if not allowed_types or mime not in (*allowed_types, 'application/octet-stream'):
                raise RequestError(415, 'Unsupported audio extension or media type')
            if payload_start >= marker.start():
                raise RequestError(400, 'Audio file is empty')
            audio = (f'audio.{extension}', allowed_types[0], memoryview(body)[payload_start:marker.start()])
        elif name in FORM_FIELDS and name not in fields and filename is None:
            if marker.start() - payload_start > 256:
                raise RequestError(400, 'Transcription field is too long')
            try:
                fields[name] = body[payload_start:marker.start()].decode('utf-8')
            except UnicodeDecodeError:
                raise RequestError(400, 'Transcription fields must be UTF-8') from None
        else:
            raise RequestError(400, 'Unsupported or duplicate multipart field')
    if audio is None:
        raise RequestError(400, 'An audio file is required')

    short_model = model.rsplit('/', 1)[-1]
    if fields.get('model', model) not in (model, 'cohere', short_model, short_model.removesuffix('-vllm')):
        raise RequestError(400, 'Requested model is unavailable')
    fields['model'] = model
    response_format = fields.setdefault('response_format', 'json')
    if response_format not in ('json', 'verbose_json', 'text'):
        raise RequestError(400, 'Unsupported response_format')
    diarize_flag = fields.get('diarize', 'false')
    if diarize_flag not in ('false', '0', 'true', '1'):
        raise RequestError(400, 'diarize must be true, false, 1, or 0')
    if diarize_flag in ('true', '1'):
        fields['response_format'] = response_format = 'verbose_json'
        fields.setdefault('timestamp_granularities[]', 'word')
    if 'timestamp_granularities[]' in fields and (
        fields['timestamp_granularities[]'] != 'word' or response_format != 'verbose_json'
    ):
        raise RequestError(400, 'Word timestamps require verbose_json')
    if fields.get('transcript_mode', 'verbatim') not in ('clean', 'verbatim'):
        raise RequestError(400, 'transcript_mode must be clean or verbatim')
    if fields.get('language') == 'auto':
        del fields['language']
    elif 'language' in fields and not re.fullmatch(r'[a-z]{2}', fields['language']):
        raise RequestError(400, 'language must be a two-letter code or auto')
    if not re.fullmatch(r'0(?:\.0+)?', fields.get('temperature', '0')):
        raise RequestError(400, 'temperature must be zero')
    fields['temperature'] = '0'
    return fields, audio


def multipart_upload(fields, filename, mime, audio):
    boundary = uuid4().hex
    parts = [
        f'--{boundary}\r\nContent-Disposition: form-data; name="{name}"\r\n\r\n{value}\r\n'.encode()
        for name, value in fields.items()
    ]
    parts.extend([
        (f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="{filename}"\r\n'
         f'Content-Type: {mime}\r\n\r\n').encode(),
        audio,
        f'\r\n--{boundary}--\r\n'.encode(),
    ])
    return f'multipart/form-data; boundary={boundary}', b''.join(parts)


def parse_transcription(body):
    try:
        result = json.loads(body)
        if isinstance(result, dict) and isinstance(result.get('text'), str):
            return result
    except ValueError:
        pass
    raise RequestError(502, 'Invalid response from transcription server')


def normalize_transcription(body, response_format):
    result = parse_transcription(body)
    # vLLM returns a JSON object even for response_format=text.
    if response_format == 'text':
        try:
            return 'text/plain; charset=utf-8', result['text'].encode('utf-8')
        except UnicodeEncodeError:
            raise RequestError(502, 'Invalid response from transcription server') from None
    return 'application/json', body


def annotate_transcription(result, duration, turns):
    words = result.get('words')
    if words is None and not result['text'].strip():
        words = []
    if not isinstance(words, list) or (not words and result['text'].strip()):
        raise RequestError(502, 'Transcription server did not return word timestamps')

    annotated = []
    for word in words:
        try:
            start, end = word['start'], word['end']
            if not isinstance(word['word'], str) or not 0 <= start <= end or not math.isfinite(end):
                raise ValueError
        except (KeyError, TypeError, ValueError, OverflowError):
            raise RequestError(502, 'Invalid word timestamps from transcription server') from None
        end = min(end, duration)
        annotated.append(dict(word, start=min(start, end), end=end, speaker=None))

    pending = iter(sorted(turns))
    following = next(pending, None)
    active = []
    for word in sorted(annotated, key=lambda word: word['start'] + word['end']):
        start, end = word['start'], word['end']
        midpoint = (start + end) / 2
        # Include a turn ending at the clip boundary for a word clamped to that point.
        active = [turn for turn in active if turn[1] > midpoint or turn[1] == midpoint == duration]
        while following is not None and following[0] <= midpoint:
            if following[1] > midpoint or following[1] == midpoint == duration:
                active.append(following)
            following = next(pending, None)
        if active:
            _, _, speaker = min(active, key=lambda turn: (
                -(min(end, turn[1]) - max(start, turn[0])), turn[2],
            ))
            word['speaker'] = f'speaker_{speaker}'

    speakers = list(dict.fromkeys(word['speaker'] for word in annotated if word['speaker'] is not None))
    segments = []
    for speaker, group in groupby(annotated, key=lambda word: word['speaker']):
        group = list(group)
        segments.append({
            'id': len(segments),
            'start': group[0]['start'],
            'end': max(word['end'] for word in group),
            'text': ' '.join(word['word'].strip() for word in group),
            'speaker': speaker,
        })
    return dict(result, words=annotated, speakers=speakers, segments=segments)


def _consume_outcome(task):
    if not task.cancelled():
        task.exception()


async def cancel_task(task):
    """Cancel a task and wait for it without raising its outcome."""
    # Retrieve a late failure even if this coroutine is itself cancelled while waiting.
    task.add_done_callback(_consume_outcome)
    task.cancel()
    await asyncio.wait((task,))


def create_app(api_key, config, upstream, diarize_audio=None):
    """Build an ASGI app using a transport that returns (status, content_type, bytes)."""
    if not re.fullmatch(r'[!-~]+', api_key):
        raise ValueError('INFERENCE_API_KEY must contain only visible ASCII characters')
    expected = b'Bearer ' + api_key.encode('ascii')

    async def app(scope, receive, send):
        if scope['type'] == 'lifespan':
            while True:
                event = await receive()
                if event['type'] == 'lifespan.shutdown':
                    await send({'type': 'lifespan.shutdown.complete'})
                    return
                await send({'type': 'lifespan.startup.complete'})

        if scope['type'] == 'websocket':
            await send({'type': 'websocket.close', 'code': 1000})
        if scope['type'] != 'http':
            return

        headers = dict(scope['headers'])
        path = scope['path']
        authorization = [value for name, value in scope['headers'] if name == b'authorization']
        extra_headers = []
        try:
            if len(authorization) != 1 or not hmac.compare_digest(authorization[0], expected):
                extra_headers.append((b'www-authenticate', b'Bearer'))
                raise RequestError(401, 'Bearer authentication required')
            methods = {TRANSCRIPTIONS: 'POST', '/health': 'GET', '/metrics': 'GET'}
            if path not in methods:
                raise RequestError(404, 'Unknown endpoint')
            if scope['method'] != methods[path]:
                extra_headers.append((b'allow', methods[path].encode()))
                raise RequestError(405, 'Method not allowed')

            if path == TRANSCRIPTIONS:
                body = await read_body(receive, headers.get(b'content-length'), config.max_payload_bytes)
                if body is None:
                    return
                fields, audio = parse_upload(headers.get(b'content-type', b''), body, config.model)
                diarize = fields.pop('diarize', 'false') in ('true', '1')
                if diarize and (not config.diarize_enabled or diarize_audio is None):
                    raise RequestError(503, 'Speaker diarization is unavailable')
                content_type, upload = multipart_upload(fields, *audio)
                # Diarize on the GPU while vLLM transcribes; transcription errors still take precedence.
                diarize_task = asyncio.create_task(diarize_audio(audio[2])) if diarize else None
                del body, audio
                try:
                    status, _, response = await upstream(path, content_type, upload)
                    del upload
                    if status != 200:
                        raise RequestError(status if 400 <= status < 500 else 502,
                                           'Transcription server rejected the request')
                    result = parse_transcription(response) if diarize else None
                except BaseException:
                    if diarize_task is not None:
                        await cancel_task(diarize_task)
                    raise
                if diarize:
                    duration, turns = await diarize_task
                    content_type = 'application/json'
                    response = json.dumps(annotate_transcription(result, duration, turns)).encode()
                else:
                    content_type, response = normalize_transcription(response, fields['response_format'])
            else:
                status, content_type, response = await upstream(path, None, None)
                if status != 200:
                    raise RequestError(503, 'Transcription server unavailable')
                if path == '/health':
                    content_type = 'application/json'
                    response = json.dumps({'status': 'ok', 'model': config.model}).encode()
        except OSError:
            status = 502 if path == TRANSCRIPTIONS else 503
            content_type = 'application/json'
            response = b'{"error":{"message":"Transcription server unavailable","type":"server_error"}}'
        except RequestError as error:
            status = error.status
            content_type = 'application/json'
            error_type = 'invalid_request_error' if status < 500 else 'server_error'
            response = json.dumps({'error': {'message': str(error), 'type': error_type}}).encode()

        await send({
            'type': 'http.response.start',
            'status': status,
            'headers': [(b'content-type', content_type.encode()), *extra_headers],
        })
        await send({'type': 'http.response.body', 'body': response})

    return app
