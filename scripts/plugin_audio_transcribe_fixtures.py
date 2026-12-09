"""Serve a loopback transcription endpoint and emit normalizer certification fixtures."""
from contextlib import ExitStack, contextmanager
from email import policy
from email.parser import BytesParser
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import threading

ROOT = Path(__file__).resolve().parents[1]
PLUGIN = ROOT / 'plugins' / 'audio-transcribe'
FORMATS = {
    'mp3': 'audio/mpeg', 'wav': 'audio/wav', 'm4a': 'audio/mp4',
    'ogg': 'audio/ogg', 'flac': 'audio/flac', 'webm': 'audio/webm',
}
API_KEY = 'audio-certify-key'


@contextmanager
def transcription_server(*, long_transcript=False):
    samples = {ext: (PLUGIN / 'fixtures' / f'tone.{ext}').read_bytes() for ext in FORMATS}
    retried = set()
    lock = threading.Lock()

    class Transcriber(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_POST(self):
            if self.path != '/v1/audio/transcriptions':
                self.send_error(404)
                return
            if self.headers.get('Authorization') != f'Bearer {API_KEY}':
                self.send_error(401)
                return
            length = int(self.headers.get('Content-Length', '0'))
            if not 0 < length <= 8 << 10:
                self.send_error(413)
                return
            content_type = self.headers.get('Content-Type', '')
            raw = f'Content-Type: {content_type}\r\n\r\n'.encode() + self.rfile.read(length)
            message = BytesParser(policy=policy.default).parsebytes(raw)
            fields = {}
            for part in message.iter_parts():
                name = part.get_param('name', header='content-disposition')
                fields[name] = part.get_payload(decode=True)
                if name == 'file':
                    ext = Path(part.get_filename() or '').suffix.removeprefix('.')
                    if part.get_content_type() != FORMATS.get(ext) or fields[name] != samples.get(ext):
                        self.send_error(422, 'unexpected audio upload')
                        return
            required = {
                'model': b'CohereLabs/cohere-transcribe-2.0-vllm', 'temperature': b'0',
                'response_format': b'verbose_json', 'timestamp_granularities[]': b'word',
                'transcript_mode': b'clean',
            }
            key = self.headers.get('Idempotency-Key')
            if 'file' not in fields or not key or any(fields.get(k) != v for k, v in required.items()):
                self.send_error(422, 'missing or incorrect transcription fields')
                return
            # The fixture language selects the upstream response independently of
            # the field under test. The default stack journey still uses auto.
            language = fields.get('language')
            want_diarize = b'true' if language in (b'en', b'fr') else None
            if fields.get('diarize') != want_diarize:
                self.send_error(422, 'unexpected diarize field')
                return
            case = (key, language)
            with lock:
                retry = case not in retried
                retried.add(case)
            if retry:
                self.send_response(429)
                self.send_header('Retry-After', '0')
                self.end_headers()
                return
            result = {
                'text': '  A café   lantern glows. ', 'language': 'english', 'duration': 0.06,
                'words': [{'word': 'café', 'start': 0.01, 'end': 0.03},
                          {'word': 'lantern', 'start': 0.03, 'end': 0.05}],
            }
            if long_transcript:
                words = ['tide'] * 619 + ['lantern']
                result.update(text=' '.join(words), duration=6.2, words=[
                    {'word': word, 'start': i / 100, 'end': (i + 1) / 100}
                    for i, word in enumerate(words)
                ])
            elif language == b'en':
                result['segments'] = [
                    {'text': 'A café', 'start': 0, 'end': 0.03, 'speaker': 'z'},
                    {'text': 'lantern glows.', 'start': 0.03, 'end': 0.06, 'speaker': 'a'},
                ]
            body = json.dumps(result).encode()
            self.send_response(200)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    with ThreadingHTTPServer(('127.0.0.1', 0), Transcriber) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield {'endpoint_url': f'http://127.0.0.1:{server.server_port}', 'api_key_env': 'AUDIO_TRANSCRIBE_API_KEY'}
        finally:
            server.shutdown()
            thread.join()



@contextmanager
def observe_storage(upstream, capture):
    """Forward the signed API requests to real S3 and record the GET windows."""
    capture.write_text('')
    lock = threading.Lock()

    class StorageProxy(BaseHTTPRequestHandler):
        protocol_version = 'HTTP/1.1'

        def log_message(self, *_):
            pass

        def forward(self):
            connection = HTTPConnection(upstream, timeout=5)
            try:
                length = int(self.headers.get('Content-Length', '0'))
                body = self.rfile.read(length) if length else None
                connection.request(self.command, self.path, body, dict(self.headers))
                response = connection.getresponse()
                data = response.read()
                if self.command == 'GET':
                    with lock, capture.open('a') as file:
                        print(json.dumps({
                            'range': self.headers.get('Range'), 'status': response.status,
                            'bytes': len(data),
                        }), file=file)
                self.send_response_only(response.status)
                for name, value in response.getheaders():
                    if name.lower() not in ('connection', 'transfer-encoding'):
                        self.send_header(name, value)
                if response.getheader('Content-Length') is None:
                    self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                if self.command != 'HEAD':
                    self.wfile.write(data)
            finally:
                connection.close()

        do_GET = do_HEAD = do_PUT = do_POST = do_DELETE = forward

    with ThreadingHTTPServer(('127.0.0.1', 0), StorageProxy) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f'http://127.0.0.1:{server.server_port}'
        finally:
            server.shutdown()
            thread.join()


def verify(stack):
    """Run the audio journey with the real plugins and loopback provider transports."""
    from fake_api import Fake
    import go_bin_cache
    import ingestion_plugin
    import multimodal_embed_plugin
    import plugin_environment
    import ports

    directory = stack.directory / 'audio-transcribe'
    directory.mkdir(parents=True, exist_ok=True)
    env = plugin_environment.inherited()
    audio = go_bin_cache.ensure('quivr-audio-transcribe', PLUGIN, '.', go=os.environ.get('GO', 'go'), env=env)
    embed = multimodal_embed_plugin.build(directory)
    configs = {stack.directory / name: (stack.directory / name).read_text() for name in ('config.json', 'worker.json')}

    def start(executable, manifest, credential, resources):
        port = ports.allocate()
        log = directory / f'{manifest.stem}-{port}.log'
        with log.open('w') as output:
            process = subprocess.Popen([str(executable)], env={
                **env, **credential, 'QUIVR_PLUGIN_HOST': '127.0.0.1', 'QUIVR_PLUGIN_PORT': str(port),
                'QUIVR_PLUGIN_MANIFEST': str(manifest), 'QUIVR_PLUGIN_SIGNING_KEYS': ring,
            }, stdout=output, stderr=output, start_new_session=True)
        resources.callback(ingestion_plugin.stop_plugin, process)
        ingestion_plugin.await_healthy(process, port, log)
        return f'http://127.0.0.1:{port}'

    try:
        with ExitStack() as resources:
            ring = resources.enter_context(multimodal_embed_plugin.signing())
            keys = json.loads(os.environ['QUIVR_ENGINE_PLUGIN_KEYS'])
            keys['audio-transcribe'] = json.loads(ring)
            os.environ['QUIVR_ENGINE_PLUGIN_KEYS'] = json.dumps(keys)
            audio_config = resources.enter_context(transcription_server(long_transcript=True))
            audio_manifest = PLUGIN / 'quivr-plugin.yaml'
            audio_endpoint = start(audio, audio_manifest, {'AUDIO_TRANSCRIBE_API_KEY': API_KEY}, resources)

            fake = resources.enter_context(Fake('embedding'))
            embed_config = json.loads((multimodal_embed_plugin.PLUGIN / 'examples' / 'embeddinggemma-2.json').read_text())
            embed_config['base_url'] = f'{fake.url}/v1'
            config_file = directory / 'embed-config.json'
            config_file.write_text(json.dumps(embed_config))
            embed_manifest = directory / 'embed-plugin.yaml'
            with embed_manifest.open('w') as output:
                subprocess.run([str(embed), 'configure', str(config_file)], stdout=output, check=True)
            spaces = json.loads(embed_manifest.read_text())['contributions']['ingestion']['spaces']
            space, = spaces
            version = spaces[space]['version']
            embed_endpoint = start(embed, embed_manifest, {'EMBED_API_KEY': 'fake-key'}, resources)

            stack.stop_processes()
            storage_capture = directory / 'storage-reads.jsonl'
            upstream = json.loads(configs[stack.directory / 'config.json'])['s3']['endpoint'].removeprefix('http://')
            storage_endpoint = resources.enter_context(observe_storage(upstream, storage_capture))
            resources.callback(stack.stop_processes)
            for path, original in configs.items():
                cfg = json.loads(original)
                if path.name == 'config.json':
                    cfg['s3']['endpoint'] = storage_endpoint
                cfg['ingestion'] = {'default': 'multimodal.embed'}
                cfg['plugins'].extend([
                    {'manifest': str(audio_manifest), 'endpoint': audio_endpoint, 'configuration': audio_config,
                     'routes': [{'media_type': media, 'mode': 'required'} for media in ('audio/x-wav', 'audio/mpeg')]},
                    {'manifest': str(embed_manifest), 'endpoint': embed_endpoint, 'configuration': embed_config,
                     'spaces': {space: 'served'}},
                ])
                path.write_text(json.dumps(cfg))
            stack.start_processes()
            stack.tests('^TestAudioTranscriptSearchAndWithdrawal$', {
                'QUIVR_TEST_AUDIO_STORAGE_CAPTURE': str(storage_capture),
                'QUIVR_TEST_AUDIO_TRANSCRIBE': f'{space}@{version}',
                'GOFLAGS': f"{os.environ.get('GOFLAGS', '')} -timeout=10s".strip(),
            })
    finally:
        for path, original in configs.items():
            path.write_text(original)
        if not stack.state.get('api_pid'):
            stack.start_processes()


def main(directory):
    directory = Path(directory).resolve()
    directory.mkdir(parents=True, exist_ok=True)
    with transcription_server() as configuration:
        fixtures = []
        def add_fixture(name, sample, media_type, description, **overrides):
            fixture = directory / f'{name}.json'
            fixture.write_text(json.dumps({
                'description': description,
                'input': {'path': str(PLUGIN / 'fixtures' / f'tone.{sample}'), 'media_type': media_type},
                'configuration': {**configuration, **overrides},
            }) + '\n')
            fixtures.append(str(fixture))

        for name, media_type in FORMATS.items():
            add_fixture(name, name, media_type, f'Synthetic tone in {media_type}')
        add_fixture('x-wav', 'wav', 'audio/x-wav', 'Synthetic tone in audio/x-wav')
        add_fixture('diarize-false', 'wav', 'audio/wav', 'Diarization explicitly disabled', diarize=False)
        add_fixture('diarize-true', 'wav', 'audio/wav', 'Diarization with two speakers', diarize=True, language='en')
        add_fixture('diarize-no-speakers', 'wav', 'audio/wav', 'Provider omits speakers', diarize=True, language='fr')
        print('\n'.join(fixtures), flush=True)
        signal.pause()


if __name__ == '__main__':
    main(sys.argv[1])
