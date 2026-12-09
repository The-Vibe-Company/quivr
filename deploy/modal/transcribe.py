"""Deploy with `uvx --from modal==1.6.1 modal deploy deploy/modal/transcribe.py`.

The `routing_region='eu-west'` setting requires Modal 1.4.3 or newer.

Set TRANSCRIBE_MODEL at deploy time to select the Nano variant. The Modal
secret named by TRANSCRIBE_SECRET_NAME must provide INFERENCE_API_KEY.
All three endpoints require this key as a Bearer token. Health and metrics
requests also start the GPU container when it is scaled to zero.
"""

import asyncio
import http.client
import os
import signal
import subprocess
import time
from pathlib import Path

import modal
from modal.experimental import stop_fetching_inputs

import transcribe_core as core

CONFIG = core.config_from_env(os.environ)
MODEL_DIR = '/models/transcribe'
VLLM_PORT = 8000
STARTUP_TIMEOUT = 600
REQUEST_TIMEOUT = 300
VLLM_IMAGE = (
    'vllm/vllm-openai:cohere-asr-v2'
    '@sha256:e9017cae8e0c7ef40f68fe4dd811b355a327fb88bf5d0449b9e6d5f4b3480901'
)


def cache_model(model, revision, directory):
    from huggingface_hub import ModelCard, hf_hub_download, snapshot_download

    card = hf_hub_download(model, 'README.md', revision=revision)
    core.require_apache_license(ModelCard.load(card).data.license)
    snapshot_download(model, revision=revision, local_dir=directory,
                      allow_patterns=['*.json', '*.jinja', '*.safetensors', 'README.md'])


app = modal.App(CONFIG.app_name)
image = (
    modal.Image.from_registry(VLLM_IMAGE, setup_dockerfile_commands=['RUN ln -sf /usr/bin/python3 /usr/local/bin/python'])
    .entrypoint([])
    .add_local_file(Path(__file__).with_name('transcribe_core.py'), '/root/transcribe_core.py', copy=True)
    .run_function(cache_model, args=(CONFIG.model, CONFIG.revision, MODEL_DIR))
    .env({
        'TRANSCRIBE_APP_NAME': CONFIG.app_name,
        'TRANSCRIBE_MODEL': CONFIG.model,
        'TRANSCRIBE_SECRET_NAME': CONFIG.secret_name,
        'TRANSCRIBE_MIN_CONTAINERS': str(CONFIG.min_containers),
        'TRANSCRIBE_MAX_CONTAINERS': str(CONFIG.max_containers),
        'TRANSCRIBE_MAX_PAYLOAD_BYTES': str(CONFIG.max_payload_bytes),
        'HF_HUB_OFFLINE': '1',
        'INFERENCE_REGION': 'eu',
        'VLLM_USE_V2_MODEL_RUNNER': '1',
        'VLLM_MAX_AUDIO_CLIP_FILESIZE_MB': str(core.MAX_PAYLOAD_BYTES // (1024 * 1024)),
        'VLLM_MAX_AUDIO_DECODE_DURATION_S': '1860',
        'VLLM_MAX_AUDIO_DECODE_BYTES': str(256 * 1024 * 1024),
    })
)


def request_vllm(path, content_type=None, body=None, *, timeout=REQUEST_TIMEOUT):
    connection = http.client.HTTPConnection('127.0.0.1', VLLM_PORT, timeout=timeout)
    try:
        method = 'GET' if body is None else 'POST'
        headers = {} if content_type is None else {'Content-Type': content_type}
        connection.request(method, path, body=body, headers=headers)
        response = connection.getresponse()
        return response.status, response.getheader('Content-Type', 'text/plain'), response.read()
    except http.client.HTTPException as error:
        raise OSError('vLLM connection failed') from error
    finally:
        connection.close()


@app.cls(
    image=image,
    gpu='H100',
    region='eu',
    routing_region='eu-west',
    min_containers=CONFIG.min_containers,
    max_containers=CONFIG.max_containers,
    scaledown_window=300,
    timeout=REQUEST_TIMEOUT,
    startup_timeout=STARTUP_TIMEOUT + 30,
    memory=8192,
    secrets=[modal.Secret.from_name(CONFIG.secret_name, required_keys=['INFERENCE_API_KEY'])],
)
@modal.concurrent(max_inputs=2)
class Transcribe:
    @modal.enter()
    def start(self):
        from huggingface_hub import ModelCard

        core.require_apache_license(ModelCard.load(f'{MODEL_DIR}/README.md').data.license)
        env = os.environ.copy()
        env.pop('INFERENCE_API_KEY', None)
        self.server = subprocess.Popen(
            ['vllm', 'serve', MODEL_DIR, '--served-model-name', CONFIG.model,
             '--host', '127.0.0.1', '--port', str(VLLM_PORT), '--trust-remote-code'],
            env=env,
            start_new_session=True,
        )
        deadline = time.monotonic() + STARTUP_TIMEOUT
        try:
            while time.monotonic() < deadline:
                if self.server.poll() is not None:
                    raise RuntimeError(f'vLLM exited at startup ({self.server.returncode})')
                try:
                    if request_vllm('/health', timeout=1)[0] == 200:
                        return
                except OSError:
                    pass
                time.sleep(1)
            raise RuntimeError('Timed out waiting for vLLM to become healthy')
        except BaseException:
            self._stop_server()
            raise

    @modal.exit()
    def stop(self):
        self._stop_server()

    def _stop_server(self):
        server = getattr(self, 'server', None)
        if server is None:
            return
        self.server = None
        try:
            os.killpg(server.pid, signal.SIGTERM)
        except ProcessLookupError:
            return
        try:
            server.wait(timeout=5)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(server.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            server.wait()

    @modal.asgi_app()
    def web(self):
        async def upstream(path, content_type, body):
            try:
                status, mime, payload = await asyncio.to_thread(request_vllm, path, content_type, body)
            except OSError:
                if self.server.poll() is not None:
                    await stop_fetching_inputs.aio()
                raise
            if path == '/metrics' and status == 200:
                used_mib = await asyncio.to_thread(gpu_memory_used_mib)
                if used_mib is not None:
                    payload += (
                        '\n# TYPE transcribe_gpu_vram_used_bytes gauge\n'
                        f'transcribe_gpu_vram_used_bytes {used_mib * 1024 * 1024}\n'
                    ).encode()
            return status, mime, payload

        return core.create_app(os.environ['INFERENCE_API_KEY'], CONFIG, upstream)


def gpu_memory_used_mib():
    try:
        result = subprocess.check_output(
            ['nvidia-smi', '--query-gpu=memory.used', '--format=csv,noheader,nounits'],
            text=True, timeout=3,
        )
        return int(result.strip())
    except (OSError, subprocess.SubprocessError, ValueError):
        return None
