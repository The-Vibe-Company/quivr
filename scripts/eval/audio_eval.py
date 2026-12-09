#!/usr/bin/env python3
"""Evaluate isolated ASR deployments and Quivr transcript retrieval.

Live runs need ffmpeg, a research ASR origin per arm, an isolated Quivr API,
and QUIVR_EVAL_API_KEY. Set INFERENCE_API_KEY if the ASR gateway requires it.
Each arm (and the oracle) creates a new Quivr Corpus. The suite tests
known-item retrieval using reference-derived queries over indexed transcripts.
"""
import argparse
import csv
import datetime
import hashlib
import io
import ipaddress
import json
import math
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time
import unicodedata
import urllib.request
import uuid
import wave
from collections import defaultdict
from dataclasses import dataclass
from functools import partial
from urllib.error import HTTPError
from urllib.parse import unquote, urlsplit

import ci_guard
import scoring
from trec import sha256_file

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(ROOT / 'deploy/modal'))
from transcribe_core import DEFAULT_MODEL, MODEL_REVISIONS, TRANSCRIPTIONS, multipart_upload  # noqa: E402

# Imports measure_metrics via the same path as the search evaluation CLI.
import run as search_eval  # noqa: E402

DEFAULT_ARM = DEFAULT_MODEL.rsplit('/', 1)[1]
ARMS = {model.rsplit('/', 1)[1]: model for model in MODEL_REVISIONS}
FALLBACK_ARM = 'hf-transformers'
CACHE = ROOT / '.scratch/eval/cache'
SAMPLE_RATE = 16_000
LONG_SECONDS = 30 * 60
SILENCE_COUNT = 100
NDCG_LIMIT = 0.02
SILENCE_LIMIT = 0.01


@dataclass(frozen=True)
class Clip:
    id: str
    dataset: str
    language: str
    reference: str
    pcm: bytes

    @property
    def seconds(self):
        return len(self.pcm) / (2 * SAMPLE_RATE)


def normalize(text):
    """NFKC, casefold, canonical inner apostrophes, and collapse separators."""
    text = unicodedata.normalize('NFKC', text).casefold().replace('’', "'")
    text = re.sub(r"(?<!\w)'|'(?!\w)", ' ', text)
    return ' '.join(''.join(c if c.isalnum() or unicodedata.category(c).startswith('M') or c == "'"
                           else ' ' for c in text).split())


def edit_distance(reference, hypothesis, trace=None):
    """Levenshtein distance using Myers' bit-vector recurrence.

    The optional trace retains row gradients for minimum-edit backtracking.
    """
    masks = {}
    for i, token in enumerate(reference):
        masks[token] = masks.get(token, 0) | (1 << i)
    if not masks:
        return len(hypothesis)
    top = 1 << (len(reference) - 1)
    positive, negative, distance = ~0, 0, len(reference)
    if trace is not None:
        trace.append((positive, negative))
    for token in hypothesis:
        equal = masks.get(token, 0)
        vertical = equal | negative
        horizontal = (((equal & positive) + positive) ^ positive) | equal
        advance = negative | ~(horizontal | positive)
        retreat = positive & horizontal
        distance += bool(advance & top) - bool(retreat & top)
        advance = (advance << 1) | 1
        retreat <<= 1
        positive = retreat | ~(vertical | advance)
        negative = advance & vertical
        if trace is not None:
            trace.append((positive, negative))
    return distance


def text_errors(pairs):
    word_edits = words = char_edits = chars = 0
    for reference, hypothesis in pairs:
        ref_chars = reference.replace(' ', '')
        hyp_chars = hypothesis.replace(' ', '')
        ref_words = reference.split()
        words += len(ref_words)
        chars += len(ref_chars)
        word_edits += edit_distance(ref_words, hypothesis.split())
        char_edits += edit_distance(ref_chars, hyp_chars)
    return {'wer': word_edits / words if words else None, 'word_edits': word_edits, 'words': words,
            'cer': char_edits / chars if chars else None, 'char_edits': char_edits, 'characters': chars}


def boundary_drops(references, hypothesis):
    """Count joins where either flank has no aligned word in its three-word window."""
    tokens = []
    spans = []
    for reference in references:
        start = len(tokens)
        tokens.extend(reference.split())
        spans.append((start, len(tokens)))
    matched = matched_reference_words(tokens, hypothesis.split())
    drops = [i for i, ((start, join), (_, end)) in enumerate(zip(spans, spans[1:]), 1)
             if not matched.intersection(range(max(start, join - 3), join))
             or not matched.intersection(range(join, min(end, join + 3)))]
    return {'joins': len(spans) - 1, 'dropped_joins': drops}


def matched_reference_words(reference, hypothesis):
    """Return the reference positions matched by a minimum-edit alignment."""
    rows = []
    distance = edit_distance(reference, hypothesis, trace=rows)

    def prefix_distance(i, j):
        up, down = rows[j]
        mask = (1 << i) - 1
        # Start with the cost of inserting the first j words into an empty
        # reference, then recover the change in distance along this row.
        return j + (up & mask).bit_count() - (down & mask).bit_count()

    matched = set()
    i, j = len(reference), len(hypothesis)
    while i and j:
        if reference[i - 1] == hypothesis[j - 1]:
            matched.add(i - 1)
            i -= 1
            j -= 1
            continue
        distance -= 1
        if prefix_distance(i - 1, j - 1) == distance:
            i -= 1
            j -= 1
        elif prefix_distance(i - 1, j) == distance:
            i -= 1
        else:
            j -= 1
    return matched


def research_origin(url):
    if 'quivr-inference' in unquote(url).lower():
        raise ValueError('production quivr-inference endpoints are prohibited')
    parsed = urlsplit(url)
    host = parsed.hostname or ''
    # Reading port also rejects invalid and out-of-range ports.
    if (parsed.port == 0 or parsed.username is not None or parsed.password is not None
            or parsed.path not in ('', '/') or parsed.query or parsed.fragment
            or not re.fullmatch(r'[a-zA-Z0-9.\-:\[\]]+', parsed.netloc)
            or any(c.isspace() for c in url)):
        raise ValueError('expected a local or HTTPS research origin without credentials or a path')
    try:
        local = ipaddress.ip_address(host).is_loopback
    except ValueError:
        local = host == 'localhost'
    if local and parsed.scheme in ('http', 'https'):
        return f'{parsed.scheme}://{parsed.netloc}'
    if parsed.scheme == 'https' and re.search(r'(^|[.-])research([.-]|$)', host):
        return f'https://{parsed.netloc}'
    raise ValueError('expected loopback or an HTTPS hostname containing a research label')


class ModalPolling(urllib.request.HTTPRedirectHandler):
    """Allow Modal's result polling on the original transcription route only."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        old, new = urlsplit(req.full_url), urlsplit(newurl)
        if (code != 303 or old.path != TRANSCRIPTIONS or not new.query or new.fragment
                or (old.scheme, old.netloc, old.path) != (new.scheme, new.netloc, new.path)
                or 'quivr-inference' in unquote(newurl).lower()):
            raise HTTPError(req.full_url, code, 'unexpected evaluation redirect', headers, fp)
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def require_live():
    if ci_guard.in_ci():
        raise ValueError('live audio evaluation is disabled in CI; use --dry-run')


class ResearchClient:
    """The request interface used by run.ingest and run.search."""

    def __init__(self, origin, key, timeout):
        self.origin = research_origin(origin)
        self.key = key
        self.timeout = timeout
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), ModalPolling())

    def request(self, method, path, *, data=None, content_type='application/json', timeout=None):
        require_live()
        headers = {'Content-Type': content_type}
        if self.key:
            headers['Authorization'] = f'Bearer {self.key}'
        request = urllib.request.Request(self.origin + path, method=method, data=data, headers=headers)
        with self.opener.open(request, timeout=self.timeout if timeout is None else timeout) as response:
            return response.status, json.load(response)

    def call(self, method, path, body=None, expected=(200,), attempts=1, deadline=None):
        timeout = self.timeout if deadline is None else min(self.timeout, deadline - time.monotonic())
        if timeout <= 0:
            raise RuntimeError(f'{method} {path} polling deadline exceeded')
        data = json.dumps(body).encode() if body is not None else None
        status, result = self.request(method, path, data=data, timeout=timeout)
        if status not in expected:
            raise RuntimeError(f'{method} {path} returned {status}')
        return status, result

    def poll(self, path, deadline):
        delay = 1
        while True:
            try:
                return self.call('GET', path, deadline=deadline)
            except HTTPError as error:
                with error:
                    if error.code not in (429, 503):
                        raise
                    try:
                        body = json.load(error)
                    except ValueError:
                        body = None
                    if not isinstance(body, dict) or body.get('retryable') is not True:
                        raise
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise
                time.sleep(min(delay, remaining))
                delay = min(delay * 2, 10)


def load_registry():
    registry = json.loads((HERE / 'audio_sets.json').read_text(encoding='utf-8'))
    if registry.get('schema_version') != 1 or not registry.get('sets'):
        raise ValueError('invalid audio dataset registry')
    for name, entry in registry['sets'].items():
        if (entry['license'] != 'CC-BY-4.0' or entry['language'] not in ('en', 'fr')
                or not all(entry[key] for key in ('source', 'split', 'revision', 'attribution', 'manifest'))):
            raise ValueError(f'{name}: incomplete dataset metadata')
        if entry['format'] == 'fleurs':
            files = [entry['audio'], entry['manifest']]
        elif entry['format'] == 'librispeech' and isinstance(entry['manifest'], str):
            files = [entry['audio']]
        else:
            raise ValueError(f'{name}: unknown dataset format')
        for item in files:
            url = urlsplit(item['url'])
            if (url.scheme != 'https' or url.hostname not in ('huggingface.co', 'www.openslr.org')
                    or not re.fullmatch(r'[a-f0-9]{64}', item['sha256'])):
                raise ValueError(f'{name}: invalid dataset file pin')
    return registry['sets']


def cached_file(pin, cache):
    require_live()
    digest = pin['sha256']
    filename = PurePosixPath(urlsplit(pin['url']).path).name
    target = cache / 'downloads' / digest / filename
    if target.exists():
        if sha256_file(target) != digest:
            raise ValueError(f'checksum mismatch for cached {target}')
        return target
    target.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=target.parent) as partial:
        with urllib.request.urlopen(pin['url'], timeout=300) as response:
            shutil.copyfileobj(response, partial, 1 << 20)
        partial.flush()
        if sha256_file(partial.name) != digest:
            raise ValueError(f'checksum mismatch for {filename}')
        # Link the verified bytes atomically, including under concurrent downloads.
        try:
            os.link(partial.name, target)
        except FileExistsError:
            if sha256_file(target) != digest:
                raise ValueError(f'checksum mismatch for cached {target}') from None
    return target


def manifests(entry, archive, cache):
    if entry['format'] == 'fleurs':
        with cached_file(entry['manifest'], cache).open(encoding='utf-8', newline='') as stream:
            return {row[1]: row[2] for row in csv.reader(stream, delimiter='\t', quoting=csv.QUOTE_NONE)}
    references = {}
    with tarfile.open(archive, 'r|gz') as stream:
        for member in stream:
            if member.isfile() and member.name.endswith('.trans.txt'):
                with stream.extractfile(member) as transcript:
                    for line in transcript:
                        id_, text = line.decode('utf-8').split(maxsplit=1)
                        references[f'{id_}.flac'] = text.strip()
    return references


def sampled_audio(archive, names):
    samples = {}
    with tarfile.open(archive, 'r|gz') as stream:
        for member in stream:
            name = PurePosixPath(member.name).name
            if member.isfile() and name in names:
                with stream.extractfile(member) as audio:
                    samples[name] = audio.read()
                if len(samples) == len(names):
                    return samples
    raise ValueError(f'{archive.name}: {len(names - samples.keys())} selected clips missing')


def decode_audio(audio):
    return subprocess.check_output([
        'ffmpeg', '-nostdin', '-hide_banner', '-loglevel', 'error', '-i', 'pipe:0',
        '-ac', '1', '-ar', str(SAMPLE_RATE), '-f', 's16le', 'pipe:1',
    ], input=audio, timeout=30)


def load_clips(selections, cache, count):
    short = []
    long_parts = []
    for index, (name, entry) in enumerate(selections.items()):
        print(f'[audio eval] preparing {name}', file=sys.stderr, flush=True)
        archive = cached_file(entry['audio'], cache)
        references = manifests(entry, archive, cache)
        names = sorted(references, key=lambda key: hashlib.sha256(f'audio-eval-v1:{key}'.encode()).digest())
        if len(names) < count:
            raise ValueError(f'{name}: requested {count} clips, found {len(names)}')
        # Reserve extra unique utterances only for the long-form source.
        pool = names[:max(count, 600)] if index == 0 else names[:count]
        audio = sampled_audio(archive, set(pool))
        remaining = LONG_SECONDS * SAMPLE_RATE * 2
        for order, clip_name in enumerate(pool):
            clip = Clip(f'{name}/{clip_name}', name, entry['language'], references[clip_name],
                        decode_audio(audio.pop(clip_name)))
            if not clip.seconds or not normalize(clip.reference):
                raise ValueError(f'{clip.id}: expected nonempty audio and reference')
            if index == 0 and len(clip.pcm) <= remaining:
                long_parts.append(clip)
                remaining -= len(clip.pcm)
            if order < count:
                short.append(clip)
            elif remaining < SAMPLE_RATE * 2:
                break
    if sum(clip.seconds for clip in long_parts) < LONG_SECONDS - 30:
        raise ValueError('the long-form source has fewer than 29.5 minutes of usable sampled speech')
    return short, long_parts


def make_long_clip(parts, seconds):
    pcm = b''.join(clip.pcm for clip in parts)
    tail = seconds * SAMPLE_RATE * 2 - len(pcm)
    if tail < 0:
        raise ValueError('long-form parts exceed target duration')
    return Clip('long-form', parts[0].dataset, parts[0].language,
                ' '.join(clip.reference for clip in parts), pcm + bytes(tail))


def silence_clips(count):
    # One distinct duration per clip, in 100ms steps from one second.
    return [Clip(f'silence/{i + 1}', 'silence', '', '', bytes((10 + i) * (SAMPLE_RATE * 2 // 10)))
            for i in range(count)]


def wav(pcm):
    buffer = io.BytesIO()
    with wave.open(buffer, 'wb') as out:
        out.setparams((1, 2, SAMPLE_RATE, 0, 'NONE', 'not compressed'))
        out.writeframes(pcm)
    return buffer.getvalue()


def transcribe(client, model, clip):
    fields = {'model': model, 'response_format': 'json', 'temperature': '0'}
    if clip.language:
        fields['language'] = clip.language
    content_type, data = multipart_upload(fields, 'clip.wav', 'audio/wav', wav(clip.pcm))
    start = time.perf_counter()
    status, result = client.request('POST', TRANSCRIPTIONS, data=data, content_type=content_type)
    elapsed = time.perf_counter() - start
    if status != 200 or not isinstance(result, dict) or not isinstance(result.get('text'), str):
        raise ValueError('expected a 200 JSON transcription with a text field')
    return result['text'], elapsed


def timing(samples):
    durations, elapsed = zip(*samples)
    return {'samples': len(samples), 'p50_seconds': search_eval.percentile(elapsed, 50),
            'p95_seconds': search_eval.percentile(elapsed, 95), 'rtfx': sum(durations) / sum(elapsed)}


def quality_by_set(clips, hypotheses):
    pairs = defaultdict(list)
    for clip in clips:
        pairs[clip.dataset].append((normalize(clip.reference), normalize(hypotheses[clip.id])))
    return {dataset: {'clips': len(items), **text_errors(items)} for dataset, items in pairs.items()}


def known_items(clips):
    groups = defaultdict(dict)
    for clip in clips:
        groups[normalize(clip.reference)][clip.id] = 1
    queries, qrels = {}, {}
    for text, relevant in groups.items():
        id_ = next(iter(relevant))
        # A fixed reference excerpt keeps search inputs within the default text profile.
        queries[id_] = ' '.join(text.split()[:12])
        qrels[id_] = relevant
    return queries, qrels


def quivr_rankings(client, run_id, name, texts, queries, timeout):
    docs = {id_: {'title': '', 'text': text} for id_, text in texts.items() if normalize(text)}
    if not docs:
        return {}, None
    _, response = client.call('POST', '/v0/corpora', {
        'name': f'Audio evaluation {name}',
        'idempotency_key': f'audio-eval-{run_id}-{name}',
    }, expected=(201,))
    corpus = response['corpus_id']
    records, _ = search_eval.ingest(client, corpus, 'audio-eval', docs, timeout, min(timeout, 120))
    if set(records.values()) != set(docs) or len(records) != len(docs):
        raise ValueError(f'{name}: Quivr Record map differs from submitted transcripts')
    rankings = {}
    for id_, query in queries.items():
        ranked, _, error = search_eval.search(client, corpus, query, 'hybrid', search_eval.BASELINE_PROFILE, records)
        if error:
            raise RuntimeError(f'{name}: Quivr search failed for {id_}: {error}')
        rankings[id_] = ranked
    return rankings, corpus


def paired_retrieval(qrels, candidate, oracle):
    per_metric = {}
    for metric in scoring.METRICS:
        values = {id_: oracle['per_query'][metric][id_] - candidate['per_query'][metric][id_] for id_ in qrels}
        per_metric[metric] = {'mean_loss': math.fsum(values.values()) / len(values), 'per_query_loss': values}
    return {'queries': len(qrels), 'candidate': candidate['mean'], 'oracle': oracle['mean'],
            'oracle_minus_asr': per_metric}


def measure(clips, long_parts, long_seconds, silence_count, arms, rank, warm_samples, cold_idle):
    long_clip = make_long_clip(long_parts, long_seconds)
    quiet = silence_clips(silence_count)
    queries, qrels = known_items(clips)
    oracle_ranked, oracle_corpus = rank('text-oracle', {clip.id: clip.reference for clip in clips}, queries)
    oracle_score = scoring.score(qrels, oracle_ranked)
    results = {}
    for name, call in arms.items():
        print(f'[audio eval] measuring {name}', file=sys.stderr, flush=True)
        if cold_idle:
            print(f'[audio eval] idling {name} for {cold_idle:g}s before its first request', file=sys.stderr, flush=True)
            time.sleep(cold_idle)
        probe = clips[0]
        _, first_elapsed = call(probe)
        warm = [(probe.seconds, call(probe)[1]) for _ in range(warm_samples)]
        hypotheses = {clip.id: call(clip)[0] for clip in clips}
        hallucinations = [clip.id for clip in quiet if normalize(call(clip)[0])]
        silence_rate = len(hallucinations) / len(quiet)
        long_text, long_elapsed = call(long_clip)
        long_text = normalize(long_text)
        ranked, corpus = rank(name, hypotheses, queries)
        retrieval = paired_retrieval(qrels, scoring.score(qrels, ranked), oracle_score)
        ndcg_loss = retrieval['oracle_minus_asr']['ndcg@10']['mean_loss']
        results[name] = {
            'asr': quality_by_set(clips, hypotheses),
            'asr_overall': text_errors((normalize(clip.reference), normalize(hypotheses[clip.id])) for clip in clips),
            'latency': {'cold_estimate' if cold_idle else 'first_request': timing([(probe.seconds, first_elapsed)]),
                        'warm': timing(warm)},
            'silence': {'clips': len(quiet), 'hallucination_rate': silence_rate, 'hallucinated_clips': hallucinations},
            'long_form': {'seconds': long_clip.seconds, 'timing': timing([(long_clip.seconds, long_elapsed)]),
                          **text_errors([(normalize(long_clip.reference), long_text)]),
                          **boundary_drops([normalize(part.reference) for part in long_parts], long_text)},
            'retrieval': retrieval,
            'corpus_id': corpus,
            'guardrails': {'ndcg_loss_breach': ndcg_loss > NDCG_LIMIT,
                           'silence_hallucination_breach': silence_rate > SILENCE_LIMIT},
        }
    return results, oracle_corpus


def fingerprint(clips, long_parts, long_seconds, silence_count):
    digest = hashlib.sha256(f'audio-eval-v1:{len(clips)}:{len(long_parts)}:{long_seconds}:{silence_count}'.encode())
    for clip in [*clips, *long_parts]:
        digest.update(json.dumps([clip.id, clip.language, clip.reference]).encode())
        digest.update(hashlib.sha256(clip.pcm).digest())
    return digest.hexdigest()


def render_markdown(report):
    lines = ['# Audio evaluation leaderboard', '', f"Date: {report['date'][:10]}",
             f"Status: {report['status']}", '', f"Sample SHA-256: `{report['sample_sha256']}`", '',
             'Quivr hybrid known-item retrieval uses the same reference-derived queries and judgments for each corpus.',
             'Paired nDCG loss is oracle minus ASR. Rates are fractions.',
             'A cold estimate assumes an isolated endpoint scaled to zero during the configured idle period.',
             'Latency is client wall time. Warm percentiles and RTFx use repeated requests of the same probe clip.',
             f"ASR hardware (operator-declared): {report['hardware']}.", '',
             '| Arm | WER | CER | Silence hallucination | Cold / first p50 (s) | Cold / first RTFx | Warm p50 (s) | Warm p95 (s) | Warm RTFx | nDCG@10 | Recall@10 | MRR@10 | nDCG loss | Guardrails |',
             '| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |']
    def row(name, values, status):
        return '| ' + ' | '.join([name, *('—' if v is None else f'{v:.4f}' for v in values), status]) + ' |'

    arms = sorted(report['arms'].items(), key=lambda item: (-item[1]['retrieval']['candidate']['ndcg@10'], item[0]))
    oracle = arms[0][1]['retrieval']['oracle']
    lines.append(row('Text oracle', [None] * 8 + [oracle[m] for m in scoring.METRICS] + [None], '—'))
    for name, arm in arms:
        asr, latency, retrieval = arm['asr_overall'], arm['latency'], arm['retrieval']
        first = latency.get('cold_estimate') or latency['first_request']
        warm = latency['warm']
        breaches = [key.removesuffix('_breach') for key, value in arm['guardrails'].items() if value]
        lines.append(row(name, [asr['wer'], asr['cer'], arm['silence']['hallucination_rate'],
                                first['p50_seconds'], first['rtfx'], warm['p50_seconds'], warm['p95_seconds'], warm['rtfx'],
                                *(retrieval['candidate'][m] for m in scoring.METRICS),
                                retrieval['oracle_minus_asr']['ndcg@10']['mean_loss']],
                         ', '.join(breaches) if breaches else 'clear'))

    lines += ['', '## ASR by dataset', '',
              '| Arm | Set | Clips | WER | CER |',
              '| --- | --- | ---: | ---: | ---: |']
    for name, arm in arms:
        for dataset, result in arm['asr'].items():
            lines.append(f"| {name} | {dataset} | {result['clips']} | {result['wer']:.4f} | {result['cer']:.4f} |")
    lines += ['', '## Long-form transcription', '',
              '| Arm | Audio (s) | WER | CER | Client time (s) | RTFx | Joins flagged / total |',
              '| --- | ---: | ---: | ---: | ---: | ---: | ---: |']
    for name, arm in arms:
        long = arm['long_form']
        lines.append(f"| {name} | {long['seconds']:.0f} | {long['wer']:.4f} | {long['cer']:.4f} | "
                     f"{long['timing']['p50_seconds']:.4f} | {long['timing']['rtfx']:.4f} | "
                     f"{len(long['dropped_joins'])} / {long['joins']} |")
    if report['datasets']:
        lines += ['', '## Dataset attribution', '']
        lines += [f"- {name}, {entry['attribution']} ([{entry['license']}]({entry['source']}))"
                  for name, entry in report['datasets'].items()]
    return '\n'.join(lines) + '\n'


def dry_run():
    clips = [Clip(f'demo/{i}', 'synthetic', 'en', text, bytes(SAMPLE_RATE * 2))
             for i, text in enumerate(('Climb the blue hill', 'Open the green door'))]

    def asr(clip):
        if clip.dataset == 'silence':
            return '', 0.1
        return clip.reference.replace('blue', 'new'), 0.2

    def rank(_, texts, queries):
        return {id_: [doc for doc, text in texts.items() if normalize(text) == query]
                for id_, query in queries.items()}, None

    return clips, clips, 2, 2, {DEFAULT_ARM: asr}, rank


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, epilog=(
        'Repeat --arm NAME and --endpoint-url ORIGIN in matching order to compare models. '
        f'Arms: {", ".join(ARMS)}, {FALLBACK_ARM}. The HF arm uses the same OpenAI-compatible route. '
        'Remote endpoints require HTTPS and a research hostname. Run --dry-run without credentials.'))
    parser.add_argument('--dry-run', action='store_true', help='exercise the scoring and reports using offline fixtures')
    parser.add_argument('--arm', action='append', choices=[*ARMS, FALLBACK_ARM])
    parser.add_argument('--endpoint-url', action='append')
    parser.add_argument('--hf-model', help='served model identifier for the optional HF Transformers arm')
    parser.add_argument('--api-url', help='isolated Quivr API origin')
    parser.add_argument('--sets', help='comma-separated dataset IDs (default: all pinned test splits)')
    parser.add_argument('--clips-per-set', type=int, default=100)
    parser.add_argument('--warm-samples', type=int, default=5)
    parser.add_argument('--cold-idle-seconds', type=float, default=0, help=(
        'idle before first request to estimate cold latency (must exceed 300s); defaults to first-request timing'))
    parser.add_argument('--hardware', choices=['H100', 'unspecified'], default='unspecified',
                        help='declare the hardware used by all ASR arms')
    parser.add_argument('--timeout', type=float, default=600, help='HTTP and indexing timeout in seconds')
    parser.add_argument('--cache', type=Path, default=CACHE)
    parser.add_argument('--out', type=Path, help='new report directory (default: .scratch/eval/runs/audio-<time>)')
    args = parser.parse_args(argv)

    try:
        if not args.dry_run:
            require_live()
        origins = [research_origin(url) for url in args.endpoint_url or []]
        api_url = research_origin(args.api_url) if args.api_url is not None else None
        registry = load_registry()
        selected = args.sets.split(',') if args.sets is not None else list(registry)
        if len(set(selected)) != len(selected) or set(selected) - registry.keys():
            raise ValueError(f'choose distinct audio sets from {", ".join(registry)}')
        if (args.clips_per_set < 1 or args.warm_samples < 1 or not math.isfinite(args.timeout) or args.timeout <= 0
                or not math.isfinite(args.cold_idle_seconds) or (args.cold_idle_seconds != 0 and args.cold_idle_seconds <= 300)):
            raise ValueError('require positive clip counts and timeout, and either zero or more than 300 seconds of cold idle')
        now = datetime.datetime.now(datetime.timezone.utc)
        out = args.out or ROOT / '.scratch/eval/runs' / now.strftime('audio-%Y%m%dT%H%M%S%fZ')
        if out.exists():
            raise ValueError('report directory already exists; choose a new --out')
        if args.dry_run:
            clips, long_parts, long_seconds, silence_count, arms, rank = dry_run()
            datasets, cold_idle, hardware = {}, 0, 'synthetic'
            models = {DEFAULT_ARM: {'id': 'offline-fixture', 'expected_revision': None}}
        else:
            names = args.arm or [DEFAULT_ARM]
            if len(origins) != len(names) or len(set(names)) != len(names):
                raise ValueError('provide one --endpoint-url per distinct --arm')
            if (FALLBACK_ARM in names) != bool(args.hf_model):
                raise ValueError('--hf-model is required only with the hf-transformers arm')
            key = os.environ.get('QUIVR_EVAL_API_KEY', '')
            if not api_url or not key:
                raise ValueError('set --api-url and QUIVR_EVAL_API_KEY for isolated Quivr retrieval')
            if not shutil.which('ffmpeg'):
                raise ValueError('install ffmpeg to decode the pinned audio')
            datasets = {name: registry[name] for name in selected}
            clients = {name: ResearchClient(origin, os.environ.get('INFERENCE_API_KEY', ''), args.timeout)
                       for name, origin in zip(names, origins)}
            models = {name: {'id': ARMS.get(name, args.hf_model),
                             'expected_revision': MODEL_REVISIONS.get(ARMS.get(name))}
                      for name in names}
            arms = {name: partial(transcribe, clients[name], models[name]['id']) for name in names}
            engine = ResearchClient(api_url, key, args.timeout)
            run_id = uuid.uuid4().hex

            def rank(name, texts, queries):
                return quivr_rankings(engine, run_id, name, texts, queries, args.timeout)

            clips, long_parts = load_clips(datasets, args.cache, args.clips_per_set)
            long_seconds, silence_count, cold_idle, hardware = LONG_SECONDS, SILENCE_COUNT, args.cold_idle_seconds, args.hardware
        results, oracle_corpus = measure(clips, long_parts, long_seconds, silence_count, arms, rank,
                                         args.warm_samples, cold_idle)
        report = {
            'schema_version': 1, 'date': now.isoformat(), 'status': 'dry-run' if args.dry_run else 'measured',
            'hardware': hardware, 'datasets': datasets, 'validated_sets': selected,
            'sample_sha256': fingerprint(clips, long_parts, long_seconds, silence_count),
            'long_form_source': long_parts[0].dataset, 'long_form_parts': [clip.id for clip in long_parts],
            'probe_clip': clips[0].id, 'probe_seconds': clips[0].seconds, 'cold_idle_seconds': cold_idle,
            'models': models,
            'scoring_convention': scoring.CONVENTION,
            'thresholds': {'ndcg_loss': NDCG_LIMIT, 'silence_hallucination_rate': SILENCE_LIMIT},
            'oracle_corpus_id': oracle_corpus, 'arms': results,
        }
        out.mkdir(parents=True)
        (out / 'report.json').write_text(json.dumps(report, indent=2, allow_nan=False) + '\n', encoding='utf-8')
        (out / 'report.md').write_text(render_markdown(report), encoding='utf-8')
        print(f'Audio evaluation reports: {out}')
        return 0
    except (OSError, RuntimeError, ValueError, tarfile.TarError, subprocess.SubprocessError) as error:
        parser.exit(2, f'audio evaluation: {error}\n')


if __name__ == '__main__':
    sys.exit(main())
