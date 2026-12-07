r"""Capture and compare BF16 and FP8 reranker margins on an isolated Modal H100 app.

Keep inference settings fixed across captures and deploy with an explicit research name:

    INFERENCE_GPU=H100 INFERENCE_MIN_CONTAINERS=0 INFERENCE_MAX_CONTAINERS=1 \
      INFERENCE_WARM_WINDOW_UTC='' MM_RERANKER_MODEL=off RERANKER_FUNNEL='' \
      RERANKER_ATTN=fa3 RERANKER_COMPILE=1 RERANKER_QUANT=bf16 \
      modal deploy --name quivr-inference-fp8-research deploy/modal/inference_h100.py

Set INFERENCE_API_KEY for the research app and use its printed web origin for capture.
The fixture is a JSON array of /rerank request bodies with at least 11 texts each.
Save the BF16 capture, then redeploy the same app with RERANKER_QUANT=fp8 and repeat. Use compare with
the chosen raw margin and top-10 overlap thresholds. The result measures score
parity for the configured modes. Use a CUDA trace to confirm actual kernel execution.
"""

import argparse
import hashlib
import http.client
import json
import math
import os
from pathlib import Path
import re
from urllib.parse import urlsplit

from embedding_api import MODEL
from probe_inference import https_origin
from reranker_api import parse_request


def research_host(value):
    host = urlsplit(https_origin(value))
    if not re.fullmatch(r'[a-z0-9-]+--quivr-inference-[a-z0-9-]+-research-web\.modal\.run', host.netloc):
        raise argparse.ArgumentTypeError('expected a named quivr-inference-*-research Modal web origin')
    return host.hostname


def fetch(host, token, path, payload=None):
    connection = http.client.HTTPSConnection(host, timeout=90)
    headers = {'Authorization': f'Bearer {token}', 'Content-Type': 'application/json'}
    try:
        connection.request('GET' if payload is None else 'POST', path, body=payload, headers=headers)
        response = connection.getresponse()
        if response.status != 200:
            raise ValueError(f'{path} returned HTTP {response.status}')
        return json.load(response), dict((key.lower(), value) for key, value in response.getheaders())
    finally:
        connection.close()


def valid_reranker(value):
    return isinstance(value, dict) and all(
        isinstance(value.get(key), str) and value[key].strip() for key in ('model', 'revision'))


def finite_score(value):
    try:
        return type(value) in (int, float) and math.isfinite(value)
    except OverflowError:
        return False


def validate_capture(value, name):
    if not isinstance(value, dict) or not valid_reranker(value.get('reranker')):
        raise ValueError(f'{name} capture must include a reranker model and revision')
    config = value.get('config')
    if not isinstance(config, dict) or not all(isinstance(setting, str) for setting in config.values()):
        raise ValueError(f'{name} capture config must be an object with string values')
    margins = value.get('margins')
    if not isinstance(margins, dict) or not margins or any(
            not isinstance(scores, list) or len(scores) <= 10 or not all(map(finite_score, scores))
            for scores in margins.values()):
        raise ValueError(f'{name} capture must include a nonempty margins object with at least 11 finite scores per case')


def capture(host, token, requests):
    if not isinstance(requests, list) or not requests:
        raise ValueError('fixture must be a nonempty JSON array of /rerank requests')
    bodies = []
    for request in requests:
        parsed = parse_request(request)
        if len(parsed.texts) <= 10:
            raise ValueError('top-10 overlap requires at least 11 texts per request')
        body = {key: value for key, value in request.items() if key != 'raw_scores'}
        body['raw_score'] = True
        bodies.append((json.dumps(body, sort_keys=True).encode(), len(parsed.texts)))
    health, _ = fetch(host, token, '/health')
    if (not isinstance(health, dict) or health.get('gpu') != 'H100'
            or not isinstance(health.get('embedder'), dict) or health['embedder'].get('model') != MODEL):
        raise ValueError('/health must advertise H100 and EmbeddingGemma 2')
    if not valid_reranker(health.get('reranker')):
        raise ValueError('/health must include a reranker model and revision')

    scores = {}
    config = None
    for body, count in bodies:
        result, headers = fetch(host, token, '/rerank', body)
        seen_config = headers.get('x-quivr-reranker-config')
        if (not seen_config or headers.get('x-quivr-reranker-score-scale') != 'yes-no-margin'
                or (config is not None and config != seen_config)):
            raise ValueError('missing or inconsistent reranker configuration or raw margin scale')
        config = seen_config
        if not isinstance(result, list) or any(not isinstance(row, dict) for row in result):
            raise ValueError('/rerank response must be a JSON array of row objects')
        indices = [row.get('index') for row in result]
        if (any(type(index) is not int for index in indices)
                or sorted(indices) != list(range(count))):
            raise ValueError('rerank response must include each document index once')
        if any(not finite_score(row.get('raw_score')) or not finite_score(row.get('score'))
               or row['score'] != row['raw_score'] for row in result):
            raise ValueError('rerank score must equal the finite raw margin')
        margins = {row['index']: row['raw_score'] for row in result}
        scores[hashlib.sha256(body).hexdigest()] = [margins[i] for i in range(len(indices))]

    settings = dict(part.split('=', 1) for part in config.split(', '))
    if settings.get('funnel') != 'off':
        raise ValueError('reranker comparison requires the funnel to be off')
    return {'reranker': health['reranker'], 'config': settings, 'margins': scores}


def compare(before, after, max_delta, min_overlap):
    def top10(margins):
        return set(sorted(range(len(margins)), key=margins.__getitem__, reverse=True)[:10])

    validate_capture(before, 'BF16')
    validate_capture(after, 'FP8')
    left, right = before['margins'], after['margins']
    baseline_config = dict(before['config'])
    candidate_config = dict(after['config'])
    if (before['reranker'] != after['reranker'] or baseline_config.pop('quant', None) != 'bf16'
            or candidate_config.pop('quant', None) != 'fp8' or baseline_config != candidate_config
            or baseline_config.get('funnel') != 'off'
            or left.keys() != right.keys()):
        raise ValueError('expected the same model, fixture and settings with BF16 and FP8 and the funnel off')

    worst_delta = 0.0
    worst_overlap = 1.0
    for key, baseline in left.items():
        candidate = right[key]
        if len(baseline) != len(candidate):
            raise ValueError('captures must have matching margin counts per request')
        worst_delta = max(worst_delta, max(abs(a - b) for a, b in zip(baseline, candidate)))
        worst_overlap = min(worst_overlap, len(top10(baseline) & top10(candidate)) / 10)
    return {'cases': len(left), 'max_abs_margin_delta': worst_delta, 'min_top10_overlap': worst_overlap,
            'passed': worst_delta <= max_delta and worst_overlap >= min_overlap}


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest='command', required=True)
    capture_parser = commands.add_parser('capture')
    capture_parser.add_argument('--origin', type=research_host, required=True)
    capture_parser.add_argument('--fixture', type=Path, required=True)
    compare_parser = commands.add_parser('compare')
    compare_parser.add_argument('bf16', type=Path)
    compare_parser.add_argument('fp8', type=Path)
    compare_parser.add_argument('--max-abs-margin-delta', type=float, required=True)
    compare_parser.add_argument('--min-top10-overlap', type=float, required=True)
    args = parser.parse_args()

    try:
        if args.command == 'capture':
            token = os.environ.get('INFERENCE_API_KEY')
            if not token:
                parser.error('set INFERENCE_API_KEY for the research app')
            print(json.dumps(capture(args.origin, token, json.loads(args.fixture.read_text())), allow_nan=False))
            return 0
        if not math.isfinite(args.max_abs_margin_delta) or args.max_abs_margin_delta < 0:
            parser.error('--max-abs-margin-delta must be finite and nonnegative')
        if not 0 <= args.min_top10_overlap <= 1:
            parser.error('--min-top10-overlap must be between 0 and 1')
        results = compare(json.loads(args.bf16.read_text()), json.loads(args.fp8.read_text()),
                          args.max_abs_margin_delta, args.min_top10_overlap)
        print(json.dumps(results, allow_nan=False))
        return 0 if results['passed'] else 1
    except (ValueError, KeyError, OSError, http.client.HTTPException) as exc:
        parser.exit(1, f'{exc}\n')


if __name__ == '__main__':
    raise SystemExit(main())
