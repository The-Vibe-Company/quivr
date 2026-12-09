"""Measure a live research endpoint using speech synthesized locally by eSpeak."""

import argparse
import io
import json
import math
import os
import re
import shutil
import statistics
import subprocess
import sys
import time
import wave
from urllib.error import HTTPError
from urllib.parse import unquote, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener

from transcribe_core import TRANSCRIPTIONS, multipart_upload

DURATIONS_SECONDS = (10, 300, 1800)
SYNTHETIC_TEXT = 'The morning light fell across the garden. A small bird landed beside the path.'
VRAM_METRIC = 'transcribe_gpu_vram_used_bytes'


def research_origin(url):
    url = url.strip()
    parsed = urlsplit(url)
    if 'quivr-inference' in unquote(url).lower():
        raise ValueError('benchmarking a production inference URL is prohibited')
    if (parsed.scheme != 'https' or not parsed.hostname or parsed.username is not None
            or parsed.password is not None or parsed.path not in ('', '/') or parsed.query
            or parsed.fragment or not re.fullmatch(r'[a-zA-Z0-9.-]+(?::[0-9]+)?', parsed.netloc)):
        raise ValueError('--url must be the HTTPS origin of a research deployment')
    return f'https://{parsed.netloc}'


class ResultRedirects(HTTPRedirectHandler):
    """Follow Modal result polling redirects only within the original endpoint."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        old = urlsplit(req.full_url)
        new = urlsplit(newurl)
        if (code != 303 or (new.scheme, new.netloc, new.path) != (old.scheme, old.netloc, old.path)
                or 'quivr-inference' in unquote(newurl).lower() or not new.query):
            raise HTTPError(req.full_url, code, 'Unexpected benchmark redirect', headers, fp)
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def synthetic_speech():
    executable = shutil.which('espeak-ng') or shutil.which('espeak')
    if executable is None:
        raise ValueError('install eSpeak NG or eSpeak to synthesize the benchmark fixture')
    return subprocess.check_output(
        [executable, '--stdout', '-v', 'en-us', '-s', '145', SYNTHETIC_TEXT], timeout=10,
    )


def repeat_wav(speech, seconds):
    with wave.open(io.BytesIO(speech), 'rb') as source:
        params = source.getparams()
        frame_width = params.nchannels * params.sampwidth
        # eSpeak's streaming WAV header can advertise a placeholder frame count.
        pcm = source.readframes(params.framerate * 30)
    frame_count = len(pcm) // frame_width
    if frame_count == 0:
        raise ValueError('speech synthesizer returned an empty clip')
    repeats, remainder = divmod(params.framerate * seconds, frame_count)
    buffer = io.BytesIO()
    with wave.open(buffer, 'wb') as output:
        output.setparams(params)
        output.setnframes(0)
        for _ in range(repeats):
            output.writeframesraw(pcm)
        output.writeframesraw(pcm[:remainder * frame_width])
    return buffer.getvalue()


def summarize(seconds, cold, warm):
    ordered = sorted(warm)
    return {
        'audio_seconds': seconds,
        'idle_request_seconds': cold,
        'warm_samples': len(warm),
        'warm_p50_seconds': statistics.median(warm),
        'warm_p95_seconds': ordered[math.ceil(len(ordered) * 0.95) - 1],
        'cold_rtfx': seconds / cold,
        'warm_rtfx': seconds * len(warm) / sum(warm),
        'warm_requests_per_second': len(warm) / sum(warm),
    }


def benchmark(origin, key, timeout, warm_samples, idle_seconds):
    opener = build_opener(ResultRedirects())
    speech = synthetic_speech()
    for seconds in DURATIONS_SECONDS:
        mime, payload = multipart_upload({
            'model': 'cohere',
            'response_format': 'verbose_json',
            'timestamp_granularities[]': 'word',
            'language': 'en',
            'transcript_mode': 'clean',
            'temperature': '0',
        }, 'synthetic.wav', 'audio/wav', repeat_wav(speech, seconds))
        transcription = Request(
            origin + TRANSCRIPTIONS, data=payload,
            headers={'Authorization': f'Bearer {key}', 'Content-Type': mime},
        )
        print(f'Idling {idle_seconds:g}s before the {seconds}s clip', file=sys.stderr, flush=True)
        time.sleep(idle_seconds)

        latencies = []
        for _ in range(warm_samples + 1):
            start = time.perf_counter()
            with opener.open(transcription, timeout=timeout) as response:
                result = json.load(response)
            latencies.append(time.perf_counter() - start)
            if not isinstance(result, dict) or not isinstance(result.get('text'), str):
                raise ValueError('expected a JSON transcription with a text field')
        report = summarize(seconds, latencies[0], latencies[1:])
        metrics = Request(origin + '/metrics', headers={'Authorization': f'Bearer {key}'})
        with opener.open(metrics, timeout=timeout) as response:
            data = response.read().decode()
        match = re.search(rf'^{VRAM_METRIC} (\d+)$', data, re.MULTILINE)
        report['warm_gpu_vram_used_bytes'] = int(match[1]) if match else None
        print(json.dumps(report), flush=True)


def main(argv=None):
    parser = argparse.ArgumentParser(
        description=__doc__,
        epilog='Set INFERENCE_API_KEY for the research deployment. Install eSpeak NG or eSpeak locally. '
               'The cold estimate assumes the app scaled to zero while idle and received no other traffic.',
    )
    parser.add_argument('--url', required=True, help='HTTPS origin of the research app')
    parser.add_argument('--warm-samples', type=int, default=5, help='sequential warm requests per clip (default: 5)')
    parser.add_argument('--idle-seconds', type=float, default=330, help='idle time before each clip (default: 330)')
    parser.add_argument('--timeout', type=float, default=900, help='HTTP socket timeout in seconds (default: 900)')
    args = parser.parse_args(argv)
    if 'CI' in os.environ or 'GITHUB_ACTIONS' in os.environ:
        parser.error('live transcription benchmarks are disabled in CI')
    try:
        origin = research_origin(args.url)
    except ValueError as error:
        parser.error(str(error))
    if (args.warm_samples < 1 or not math.isfinite(args.idle_seconds) or args.idle_seconds <= 300
            or not math.isfinite(args.timeout) or args.timeout <= 0):
        parser.error('require positive warm samples and timeout, and more than 300 seconds of idle time')
    key = os.environ.get('INFERENCE_API_KEY', '')
    if not key.strip():
        parser.error('set INFERENCE_API_KEY')
    try:
        benchmark(origin, key, args.timeout, args.warm_samples, args.idle_seconds)
    except HTTPError as error:
        parser.exit(1, f'Benchmark failed with HTTP {error.code}\n')
    except (OSError, ValueError, wave.Error, subprocess.SubprocessError) as error:
        parser.exit(1, f'Benchmark failed: {error}\n')


if __name__ == '__main__':
    main()
