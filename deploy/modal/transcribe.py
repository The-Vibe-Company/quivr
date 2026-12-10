"""Deploy with `uvx --from modal==1.6.1 modal deploy deploy/modal/transcribe.py`.

The `routing_region='eu-west'` setting requires Modal 1.4.3 or newer.

Set TRANSCRIBE_MODEL at deploy time to select the Nano variant. The Modal
secret named by TRANSCRIBE_SECRET_NAME must provide INFERENCE_API_KEY.
All three endpoints require this key as a Bearer token. Health and metrics
requests also start the GPU container when it is scaled to zero.

Multipart diarize=true (or 1) requests return verbose JSON with speaker
annotations. Set TRANSCRIBE_DIARIZE_ENABLED=0 at deploy time to disable it.
"""

import asyncio
import http.client
import os
import signal
import subprocess
import tempfile
import threading
import time
from pathlib import Path

import modal
from modal.experimental import stop_fetching_inputs

import transcribe_core as core

CONFIG = core.config_from_env(os.environ)
MODEL_DIR = '/models/transcribe'
DIARIZATION_MODEL = 'nvidia/Nemotron-3-Diarization'
DIARIZATION_REVISION = '52a432672732425e4c19765b9fec9b5810e6f4ba'
DIARIZATION_DIR = '/models/diarization'
SAMPLE_RATE = 16000
MAX_AUDIO_SECONDS = 1860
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


def cache_diarization(model, revision, directory):
    from huggingface_hub import ModelCard, hf_hub_download, snapshot_download

    card = hf_hub_download(model, 'README.md', revision=revision, token=False)
    core.require_diarization_license(ModelCard.load(card).data.license)
    snapshot_download(model, revision=revision, local_dir=directory, token=False,
                      allow_patterns=['*.json', '*.safetensors', 'README.md'])

    # Check the pinned registry image's FFmpeg and Transformers APIs at build time.
    from transformers import AutoConfig
    from transformers.models.nemotron3_diarization.modeling_nemotron3_diarization import (
        Nemotron3DiarizationSpeakerCache,
    )

    subprocess.run(['ffmpeg', '-version'], check=True, stdout=subprocess.DEVNULL)
    load_diarization_processor(directory)
    model_config = AutoConfig.from_pretrained(directory, local_files_only=True, trust_remote_code=False)
    Nemotron3DiarizationSpeakerCache(
        model_config.streaming_config,
        fifo_length=model_config.fifo_length,
        speaker_cache_update_period=model_config.speaker_cache_update_period,
    )


def load_diarization_processor(directory):
    from transformers import AutoProcessor

    processor = AutoProcessor.from_pretrained(directory, local_files_only=True, trust_remote_code=False)
    # Match the benchmark's offline-style context while carrying the speaker cache across chunks.
    processor.streaming_modes['offline'] = (340, 40)
    processor.set_streaming_mode('offline')
    return processor


app = modal.App(CONFIG.app_name)
image = (
    modal.Image.from_registry(VLLM_IMAGE, setup_dockerfile_commands=['RUN ln -sf /usr/bin/python3 /usr/local/bin/python'])
    .entrypoint([])
    .add_local_file(Path(__file__).with_name('transcribe_core.py'), '/root/transcribe_core.py', copy=True)
    .run_function(cache_model, args=(CONFIG.model, CONFIG.revision, MODEL_DIR))
)
if CONFIG.diarize_enabled:
    image = image.pip_install('librosa==0.11.0').run_function(
        cache_diarization, args=(DIARIZATION_MODEL, DIARIZATION_REVISION, DIARIZATION_DIR),
    )
image = image.env({
    'TRANSCRIBE_APP_NAME': CONFIG.app_name,
    'TRANSCRIBE_MODEL': CONFIG.model,
    'TRANSCRIBE_SECRET_NAME': CONFIG.secret_name,
    'TRANSCRIBE_MIN_CONTAINERS': str(CONFIG.min_containers),
    'TRANSCRIBE_MAX_CONTAINERS': str(CONFIG.max_containers),
    'TRANSCRIBE_MAX_PAYLOAD_BYTES': str(CONFIG.max_payload_bytes),
    'TRANSCRIBE_DIARIZE_ENABLED': str(int(CONFIG.diarize_enabled)),
    'TRANSCRIBE_GPU_MEMORY_UTILIZATION': core.format_gpu_memory_utilization(CONFIG.gpu_memory_utilization),
    'HF_HUB_OFFLINE': '1',
    'INFERENCE_REGION': 'eu',
    'VLLM_USE_V2_MODEL_RUNNER': '1',
    'VLLM_MAX_AUDIO_CLIP_FILESIZE_MB': str(core.MAX_PAYLOAD_BYTES // (1024 * 1024)),
    'VLLM_MAX_AUDIO_DECODE_DURATION_S': str(MAX_AUDIO_SECONDS),
    'VLLM_MAX_AUDIO_DECODE_BYTES': str(256 * 1024 * 1024),
})


def decode_audio(upload):
    import numpy as np

    sample_limit = MAX_AUDIO_SECONDS * SAMPLE_RATE
    # A seekable input also supports MP4 files with metadata at the end.
    with tempfile.NamedTemporaryFile() as source:
        source.write(upload)
        source.flush()
        try:
            pcm = subprocess.check_output(
                ['ffmpeg', '-nostdin', '-v', 'error', '-xerror', '-protocol_whitelist', 'file',
                 '-format_whitelist', 'wav,mp3,mpeg,mpegts,mov,flac,ogg,matroska,webm',
                 '-i', source.name, '-map', '0:a:0', '-ac', '1', '-ar', str(SAMPLE_RATE),
                 '-af', f'aresample={SAMPLE_RATE},atrim=end_sample={sample_limit + 1}',
                 '-f', 'f32le', 'pipe:1'],
                stderr=subprocess.DEVNULL, timeout=60,
            )
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
            raise core.RequestError(400, 'Audio could not be decoded for speaker diarization') from None
    audio = np.frombuffer(pcm, dtype='<f4')
    if not len(audio):
        raise core.RequestError(400, 'Decoded audio is empty')
    if len(audio) > sample_limit:
        raise core.RequestError(413, 'Decoded audio exceeds the duration limit')
    return audio


class NemotronDiarizer:
    def __init__(self, directory):
        from huggingface_hub import ModelCard

        core.require_diarization_license(ModelCard.load(Path(directory) / 'README.md').data.license)
        import torch
        from transformers import AutoModelForAudioFrameClassification

        self.processor = load_diarization_processor(directory)
        self.network = AutoModelForAudioFrameClassification.from_pretrained(
            directory, local_files_only=True, trust_remote_code=False, dtype=torch.bfloat16,
        ).to('cuda').eval()
        self.lock = threading.Lock()

    def __call__(self, upload, cancelled=None):
        audio = decode_audio(upload)
        duration = len(audio) / SAMPLE_RATE
        processor, network = self.processor, self.network
        # The feature extractor needs at least one mel frame.
        if len(audio) < processor.feature_extractor.hop_length:
            return duration, []

        import torch
        from transformers.models.nemotron3_diarization.modeling_nemotron3_diarization import (
            Nemotron3DiarizationSpeakerCache,
        )

        config = network.config
        device, dtype = network.device, network.dtype
        logits = []
        with torch.inference_mode():
            cache = Nemotron3DiarizationSpeakerCache(
                config.streaming_config,
                fifo_length=config.fifo_length,
                speaker_cache_update_period=config.speaker_cache_update_period,
            )
            # Mel extraction and host-to-device copies run outside the lock, overlapping
            # queued GPU work and the other concurrent input's forward passes.
            for features in diarization_chunks(processor, audio):
                if cancelled is not None and cancelled.is_set():
                    raise DiarizationCancelled
                inputs = transfer_inputs(features, device, dtype)
                with self.lock:
                    output = network(**inputs, speaker_cache=cache)
                    cache = output.speaker_cache
                logits.append(output.logits)
            # One device-to-host sync for the whole clip.
            merged = torch.cat(logits, dim=1).float().cpu()
        rows = processor.extract_speaker_dict(merged)[0]
        return duration, [(row['Start'], row['End'], row['Speaker']) for row in rows]


class DiarizationCancelled(Exception):
    """Raised in the diarizer thread after the request stopped waiting for it."""


def diarization_chunks(processor, audio):
    """Yield CPU mel features for each streaming chunk of the clip."""
    frame, start, end = 0, 0, processor.num_samples_first_audio_chunk
    while True:
        last = end >= len(audio)
        yield processor(
            audio[start:end], sampling_rate=SAMPLE_RATE, is_streaming=True,
            is_first_audio_chunk=frame == 0, is_last_audio_chunk=last, return_tensors='pt',
        )
        if last:
            return
        frame += processor.num_mel_frames_per_step
        start = processor.audio_chunk_start(frame)
        end = start + processor.num_samples_per_audio_chunk


def transfer_inputs(features, device, dtype):
    """Copy tensor features to the device, casting floating ones to the model dtype.

    CUDA copies come from pinned host memory so they can run asynchronously.
    """
    pin = getattr(device, 'type', device) == 'cuda'
    inputs = {}
    for name, value in features.items():
        if callable(getattr(value, 'to', None)):
            if pin and callable(getattr(value, 'pin_memory', None)):
                value = value.pin_memory()
            floating = getattr(value, 'is_floating_point', None)
            cast = dtype if callable(floating) and floating() else None
            value = value.to(device, dtype=cast, non_blocking=True)
        inputs[name] = value
    return inputs


def _close_quietly(connection):
    try:
        connection.close()
    except OSError:
        pass


class _VLLMConnectionPool:
    def __init__(self, max_size=8):
        self._max_size = max_size
        self._lock = threading.Lock()
        self._idle = []

    def acquire(self, port, timeout):
        with self._lock:
            entry = self._idle.pop() if self._idle else None
        connection = None
        if entry is not None:
            pooled_port, candidate = entry
            if pooled_port != port:
                _close_quietly(candidate)
            else:
                candidate.timeout = timeout
                if candidate.sock is not None:
                    try:
                        candidate.sock.settimeout(timeout)
                    except OSError:
                        _close_quietly(candidate)
                        candidate = None
                connection = candidate
        if connection is not None:
            return connection, True
        return http.client.HTTPConnection('127.0.0.1', port, timeout=timeout), False

    def release(self, port, connection):
        with self._lock:
            if len(self._idle) < self._max_size:
                self._idle.append((port, connection))
                return
        _close_quietly(connection)

    def close_all(self):
        with self._lock:
            idle = self._idle
            self._idle = []
        for _, connection in idle:
            _close_quietly(connection)


_VLLM_POOL = _VLLMConnectionPool()


def request_vllm(path, content_type=None, body=None, *, timeout=REQUEST_TIMEOUT):
    method = 'GET' if body is None else 'POST'
    headers = {'Connection': 'keep-alive'}
    if content_type is not None:
        headers['Content-Type'] = content_type

    port = VLLM_PORT
    connection, reused = _VLLM_POOL.acquire(port, timeout)
    while True:
        try:
            try:
                connection.request(method, path, body=body, headers=headers)
            except (http.client.RemoteDisconnected, http.client.BadStatusLine, OSError) as error:
                if reused and not isinstance(error, TimeoutError):
                    _close_quietly(connection)
                    connection = http.client.HTTPConnection('127.0.0.1', port, timeout=timeout)
                    reused = False
                    continue
                raise
            try:
                response = connection.getresponse()
            except (http.client.RemoteDisconnected, http.client.BadStatusLine, ConnectionError):
                if reused:
                    _close_quietly(connection)
                    connection = http.client.HTTPConnection('127.0.0.1', port, timeout=timeout)
                    reused = False
                    continue
                raise
            status = response.status
            mime = response.getheader('Content-Type', 'text/plain')
            payload = response.read()
            keep_alive = not response.will_close and connection.sock is not None
        except http.client.HTTPException as error:
            _close_quietly(connection)
            raise OSError('vLLM connection failed') from error
        except BaseException:
            _close_quietly(connection)
            raise
        if keep_alive:
            _VLLM_POOL.release(port, connection)
        else:
            _close_quietly(connection)
        return status, mime, payload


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
             '--host', '127.0.0.1', '--port', str(VLLM_PORT), '--trust-remote-code',
             '--gpu-memory-utilization', core.format_gpu_memory_utilization(CONFIG.gpu_memory_utilization)],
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
                        break
                except OSError:
                    pass
                time.sleep(1)
            else:
                raise RuntimeError('Timed out waiting for vLLM to become healthy')
            self.diarizer = NemotronDiarizer(DIARIZATION_DIR) if CONFIG.diarize_enabled else None
        except BaseException:
            self._stop_server()
            raise

    @modal.exit()
    def stop(self):
        self._stop_server()

    def _stop_server(self):
        _VLLM_POOL.close_all()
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

        async def diarize_audio(audio):
            # A cancelled await cannot stop the worker thread, so signal it to stop between chunks.
            cancelled = threading.Event()
            try:
                return await asyncio.to_thread(self.diarizer, audio, cancelled)
            except asyncio.CancelledError:
                cancelled.set()
                raise

        return core.create_app(os.environ['INFERENCE_API_KEY'], CONFIG, upstream,
                               diarize_audio if self.diarizer is not None else None)


def gpu_memory_used_mib():
    try:
        result = subprocess.check_output(
            ['nvidia-smi', '--query-gpu=memory.used', '--format=csv,noheader,nounits'],
            text=True, timeout=3,
        )
        return int(result.strip())
    except (OSError, subprocess.SubprocessError, ValueError):
        return None
