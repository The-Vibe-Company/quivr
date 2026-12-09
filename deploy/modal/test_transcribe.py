"""Offline contracts for the transcription deployment, gateway, and benchmark."""

import asyncio
import contextlib
import io
import json
import os
import runpy
import sys
import unittest
import wave
from pathlib import Path
from unittest.mock import AsyncMock, MagicMock, patch
from urllib.error import HTTPError
from urllib.request import Request

import benchmark_transcribe as benchmark

import transcribe_core as core


class ImageTests(unittest.TestCase):
    def test_registry_image_exposes_python_for_modal_build(self):
        modal = MagicMock()
        with patch.dict(sys.modules, {'modal': modal, 'modal.experimental': modal.experimental}):
            with patch.dict(os.environ, {}, clear=True):
                runpy.run_path(str(Path(__file__).with_name('transcribe.py')))

        modal.Image.from_registry.assert_called_once()
        commands = modal.Image.from_registry.call_args.kwargs.get('setup_dockerfile_commands', [])
        self.assertIn('RUN ln -sf /usr/bin/python3 /usr/local/bin/python', commands)


def upload(*, filename='sample.wav', mime='audio/wav', fields=()):
    boundary = 'sample-boundary'
    audio = b'RIFF\x00\xff\r\n--sample-boundary-not-a-delimiter\r\nWAVE'
    file_header = (
        f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="{filename}"\r\n'
        f'Content-Type: {mime}\r\n\r\n'
    ).encode()
    parts = [
        f'--{boundary}\r\nContent-Disposition: form-data; name="{name}"\r\n\r\n{value}\r\n'.encode()
        for name, value in fields
    ]
    body = b''.join([file_header, audio, b'\r\n', *parts, f'--{boundary}--\r\n'.encode()])
    return f'multipart/form-data; boundary="{boundary}"'.encode(), body


def request(app, *, path='/v1/audio/transcriptions', method='POST', key=b'Bearer example-key',
            headers=None, chunks=()):
    request_headers = [(b'authorization', key)]
    request_headers.extend((headers or {}).items())
    messages = [
        {'type': 'http.request', 'body': chunk, 'more_body': index < len(chunks) - 1}
        for index, chunk in enumerate(chunks)
    ]
    output = []

    async def receive():
        return messages.pop(0)

    async def send(message):
        output.append(message)

    asyncio.run(app({
        'type': 'http', 'path': path, 'method': method, 'headers': request_headers,
    }, receive, send))
    return output[0]['status'], dict(output[0]['headers']), output[1]['body']


class ConfigTests(unittest.TestCase):
    def test_defaults_and_supported_model(self):
        config = core.config_from_env({})
        self.assertEqual(config.app_name, 'quivr-transcribe-research')
        self.assertEqual(config.model, 'CohereLabs/cohere-transcribe-2.0-vllm')
        self.assertEqual((config.min_containers, config.max_containers), (0, 1))
        self.assertEqual(config.max_payload_bytes, 104857600)
        self.assertEqual(config.secret_name, 'quivr-inference')
        nano = core.config_from_env({
            'TRANSCRIBE_APP_NAME': 'transcribe-experiment',
            'TRANSCRIBE_MODEL': 'CohereLabs/cohere-transcribe-2.0-nano-vllm',
            'TRANSCRIBE_SECRET_NAME': 'research-key',
        })
        self.assertEqual(nano.app_name, 'transcribe-experiment')
        self.assertEqual(nano.secret_name, 'research-key')
        self.assertEqual(config.revision, 'faabecdb2427a8a7d2ea1715927cb8cf8caf4f25')
        self.assertEqual(nano.revision, 'afd6933fb4202af436a027b70aa3f8cab490769c')

    def test_invalid_deployment_settings(self):
        for key, value in (
            ('TRANSCRIBE_MAX_CONTAINERS', '2'), ('TRANSCRIBE_MAX_CONTAINERS', '0'),
            ('TRANSCRIBE_MIN_CONTAINERS', '-1'), ('TRANSCRIBE_MIN_CONTAINERS', '2'),
            ('TRANSCRIBE_MODEL', 'example/unknown'), ('TRANSCRIBE_APP_NAME', 'quivr-inference-eu'),
            ('TRANSCRIBE_MAX_PAYLOAD_BYTES', '104857601'),
        ):
            with self.subTest(key=key, value=value), self.assertRaises(ValueError):
                core.config_from_env({key: value})

    def test_model_license_must_be_apache_2(self):
        core.require_apache_license('apache-2.0')
        for license_id in (None, 'mit', 'cc-by-nc-4.0'):
            with self.subTest(license_id=license_id), self.assertRaisesRegex(ValueError, 'apache-2.0'):
                core.require_apache_license(license_id)


class GatewayTests(unittest.TestCase):
    def setUp(self):
        self.upstream = AsyncMock(return_value=(200, 'text/html', b'{"text":"Example"}'))
        self.config = core.config_from_env({})
        self.app = core.create_app('example-key', self.config, self.upstream)

    def test_word_timestamp_upload_and_response(self):
        mime, body = upload(fields=(
            ('model', 'cohere'), ('language', 'en'), ('transcript_mode', 'clean'),
            ('temperature', '0.0'), ('response_format', 'verbose_json'),
            ('timestamp_granularities[]', 'word'),
        ))
        transcription = {'text': 'Example', 'duration': 1.0, 'words': [{'word': 'Example', 'start': 0, 'end': 1}]}
        self.upstream.return_value = (200, 'application/json', json.dumps(transcription).encode())
        status, headers, data = request(self.app, headers={b'content-type': mime}, chunks=(body[:43], body[43:]))
        self.assertEqual(status, 200)
        self.assertEqual(headers[b'content-type'], b'application/json')
        self.assertEqual(json.loads(data), transcription)
        path, forwarded_mime, forwarded = self.upstream.await_args.args
        self.assertEqual(path, '/v1/audio/transcriptions')
        self.assertIn('multipart/form-data; boundary=', forwarded_mime)
        self.assertIn(b'RIFF\x00\xff\r\n--sample-boundary-not-a-delimiter\r\nWAVE', forwarded)
        for name, value in (
            ('model', 'CohereLabs/cohere-transcribe-2.0-vllm'), ('language', 'en'), ('transcript_mode', 'clean'),
            ('temperature', '0'), ('response_format', 'verbose_json'), ('timestamp_granularities[]', 'word'),
        ):
            self.assertIn(f'name="{name}"\r\n\r\n{value}\r\n'.encode(), forwarded)

    def test_rejects_unusable_bearer_keys(self):
        for key in ('', 'two words', 'clé', 'key\n'):
            with self.subTest(key=key), self.assertRaisesRegex(ValueError, 'visible ASCII'):
                core.create_app(key, self.config, self.upstream)

    def test_rejects_websocket_with_a_protocol_close(self):
        send = AsyncMock()
        asyncio.run(self.app({'type': 'websocket'}, AsyncMock(), send))
        send.assert_awaited_once_with({'type': 'websocket.close', 'code': 1000})
        self.upstream.assert_not_awaited()

    def test_rejects_wrong_bearer_before_reading_or_dispatch(self):
        for path, method in (('/v1/audio/transcriptions', 'POST'), ('/health', 'GET'), ('/metrics', 'GET')):
            with self.subTest(path=path):
                status, headers, _ = request(self.app, path=path, method=method, key=b'Bearer wrong')
                self.assertEqual(status, 401)
                self.assertEqual(headers[b'www-authenticate'], b'Bearer')
        self.upstream.assert_not_awaited()

    def test_rejects_declared_and_streamed_overflow(self):
        config = core.config_from_env({'TRANSCRIBE_MAX_PAYLOAD_BYTES': '10'})
        app = core.create_app('example-key', config, self.upstream)
        self.assertEqual(request(app, headers={b'content-length': b'11'})[0], 413)
        status, _, _ = request(app, headers={b'content-length': b'8'}, chunks=(b'12345678', b'901'))
        self.assertEqual(status, 413)
        self.upstream.assert_not_awaited()

    def test_rejects_invalid_uploads_before_dispatch(self):
        for kwargs, expected in (
            ({'filename': 'sample.exe'}, 415), ({'mime': 'text/html'}, 415),
            ({'fields': [('temperature', '0.5')]}, 400),
            ({'fields': [('transcript_mode', 'unknown')]}, 400),
            ({'fields': [('timestamp_granularities[]', 'word')]}, 400),
            ({'fields': [('model', 'example/other')]}, 400),
        ):
            with self.subTest(kwargs=kwargs):
                mime, body = upload(**kwargs)
                self.assertEqual(request(self.app, headers={b'content-type': mime}, chunks=(body,))[0], expected)
        self.upstream.assert_not_awaited()

    def test_default_json_and_invalid_upstream_response(self):
        mime, body = upload()
        kwargs = {'headers': {b'content-type': mime}, 'chunks': (body,)}
        status, headers, data = request(self.app, **kwargs)
        self.assertEqual((status, headers[b'content-type'], json.loads(data)), (200, b'application/json', {'text': 'Example'}))
        self.upstream.return_value = (200, 'text/html', b'<html>Unavailable</html>')
        self.assertEqual(request(self.app, **kwargs)[0], 502)

    def test_text_format_unwraps_vllm_json(self):
        mime, body = upload(fields=(('response_format', 'text'),))
        status, headers, data = request(self.app, headers={b'content-type': mime}, chunks=(body,))
        self.assertEqual((status, headers[b'content-type'], data), (200, b'text/plain; charset=utf-8', b'Example'))

    def test_health_and_metrics_reflect_upstream(self):
        payload = b'transcribe_gpu_vram_used_bytes 42\n'
        self.upstream.return_value = (200, 'text/plain', payload)
        status, _, body = request(self.app, path='/health', method='GET')
        self.assertEqual((status, json.loads(body)), (200, {'status': 'ok', 'model': self.config.model}))
        self.assertEqual(request(self.app, path='/metrics', method='GET'), (200, {b'content-type': b'text/plain'}, payload))
        self.upstream.side_effect = ConnectionRefusedError
        self.assertEqual(request(self.app, path='/health', method='GET')[0], 503)


class BenchmarkTests(unittest.TestCase):
    def test_invalid_live_runs_refuse_before_benchmark(self):
        for env, args, message in (
            ({'CI': 'true'}, ['https://transcribe.example'], 'disabled in CI'),
            ({}, ['https://workspace--quivr-inference-eu-web.modal.run'], 'production inference URL'),
            ({}, ['https://transcribe.example', '--idle-seconds', '300'], 'more than 300 seconds'),
        ):
            with (self.subTest(args=args), patch.dict(os.environ, env, clear=True),
                  patch.object(benchmark, 'benchmark') as run,
                  contextlib.redirect_stderr(io.StringIO()) as stderr,
                  self.assertRaises(SystemExit) as error):
                benchmark.main(['--url', *args])
            self.assertEqual(error.exception.code, 2)
            self.assertIn(message, stderr.getvalue())
            run.assert_not_called()

    def test_redirect_restricts_result_polling_to_same_origin_and_path(self):
        original = 'https://transcribe.example/v1/audio/transcriptions'
        req = Request(original, data=b'audio', headers={'Authorization': 'Bearer example-key'})
        redirects = benchmark.ResultRedirects()
        poll_url = original + '?result=example'
        poll = redirects.redirect_request(req, None, 303, '', {}, poll_url)
        self.assertEqual((poll.full_url, poll.get_method()), (poll_url, 'GET'))
        self.assertEqual(poll.get_header('Authorization'), 'Bearer example-key')
        for status, target in (
            (303, 'https://quivr-inference.example/v1/audio/transcriptions?result=example'),
            (303, 'https://transcribe.example/elsewhere?result=example'),
            (307, poll_url),
        ):
            with self.subTest(target=target, status=status), self.assertRaises(HTTPError):
                redirects.redirect_request(req, None, status, '', {}, target)

    def test_fixture_wav_has_exact_requested_duration_and_repeats_pcm(self):
        source = io.BytesIO()
        with wave.open(source, 'wb') as clip:
            clip.setparams((1, 2, 16000, 0, 'NONE', 'not compressed'))
            clip.writeframes(b'\x00\x00\x01\x00\xff\xff')
        repeated = benchmark.repeat_wav(source.getvalue(), 10)
        with wave.open(io.BytesIO(repeated)) as clip:
            self.assertEqual((clip.getframerate(), clip.getnframes()), (16000, 160000))
            self.assertEqual(clip.readframes(7), b'\x00\x00\x01\x00\xff\xff' * 2 + b'\x00\x00')

    def test_summary_reports_latency_and_audio_throughput(self):
        summary = benchmark.summarize(10, 20, [2, 1, 1, 1, 5])
        self.assertEqual(summary['cold_rtfx'], 0.5)
        self.assertEqual(summary['warm_p50_seconds'], 1)
        self.assertEqual(summary['warm_p95_seconds'], 5)
        self.assertEqual(summary['warm_rtfx'], 5)
        self.assertEqual(summary['warm_requests_per_second'], 0.5)
