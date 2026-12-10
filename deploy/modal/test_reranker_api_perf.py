"""Parity tests for the reranker_api hot-path shortcuts, plus an opt-in paired benchmark.

Unit run: `python3 -m unittest test_reranker_api_perf` (no wall-clock assertions).
Benchmark: `python3 test_reranker_api_perf.py --bench`.
"""
import asyncio
import json
import pathlib
import random
import sys
import time
import unittest

HERE = pathlib.Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import reranker_api as api  # noqa: E402

TOKEN = 'placeholder-token'
AUTH = (b'authorization', b'Bearer ' + TOKEN.encode())


# --- Reference implementations: the code as it was before the shortcuts (the oracles). ---

def ref_checked_text(text, limit, param):
    try:
        if isinstance(text, str) and text.strip() and '\x00' not in text and len(text.encode()) <= limit:
            return text
    except UnicodeError:
        pass
    raise api.InvalidRequest(param)


def ref_estimate_token_length(item):
    if isinstance(item, dict) and 'input_ids' in item:
        return len(item['input_ids'])
    if isinstance(item, str):
        return max(1, len(item.encode('utf-8')))
    return len(item)


def ref_shared_token_prefix_len(sequences, *, min_suffix_len=1):
    if type(min_suffix_len) is not int or min_suffix_len < 0:
        raise ValueError('min_suffix_len must be a non-negative integer')
    if len(sequences) < 2:
        return 0
    limit = min(len(seq) for seq in sequences) - min_suffix_len
    if limit <= 0:
        return 0
    first = sequences[0]
    prefix_len = 0
    while prefix_len < limit:
        token = first[prefix_len]
        if any(seq[prefix_len] != token for seq in sequences[1:]):
            break
        prefix_len += 1
    return prefix_len


def outcome(fn, *args, **kwargs):
    try:
        return ('ok', fn(*args, **kwargs))
    except Exception as exc:  # noqa: BLE001 - parity of exception type and args is the assertion
        return ('err', type(exc), exc.args)


def run(app, *, path='/rerank', method='POST', headers=(AUTH,), chunks=(b'',)):
    messages = [{'type': 'http.request', 'body': chunk, 'more_body': i < len(chunks) - 1}
                for i, chunk in enumerate(chunks)]
    sent = []

    async def receive():
        return messages.pop(0)

    async def send(message):
        sent.append(message)

    asyncio.run(app({'type': 'http', 'headers': list(headers), 'method': method, 'path': path}, receive, send))
    return sent


def make_app(margins=None, seen=None):
    async def score(request):
        if seen is not None:
            seen.append(request)
        return list(margins) if margins is not None else [float(i) for i in range(len(request.texts))]
    return api.create_app(TOKEN, score, model='test/model', revision='test-revision')


TEXT_CASES = [
    'x', ' x ', 'x' * 8192, 'x' * 8193, 'é' * 4096, 'é' * 4097, 'a' * 8191 + 'é', 'a' * 8190 + 'é',
    '\U0001f600' * 2048, '\U0001f600' * 2049, ' ', '\t\n', '', 'a\x00b', '\x00', '\ud800', 'a\udfff',
    '\x7f' * 10, '\x80', 'ascii ', '　', None, 1, b'bytes', ['x'],
]


class CheckedTextParityTest(unittest.TestCase):
    def test_matches_reference_for_all_limits(self):
        rng = random.Random(7)
        alphabet = 'ab \x00é\U0001f600\ud800　\n'
        cases = list(TEXT_CASES) + [''.join(rng.choice(alphabet) for _ in range(rng.randrange(0, 12)))
                                    for _ in range(2000)]
        for text in cases:
            for limit in (0, 1, 2, 4, 5, 11, 2048, 8192):
                with self.subTest(text=repr(text)[:40], limit=limit):
                    self.assertEqual(outcome(api.checked_text, text, limit, 'p'),
                                     outcome(ref_checked_text, text, limit, 'p'))

    def test_estimate_token_length_matches_reference(self):
        items = [t for t in TEXT_CASES if isinstance(t, str) and '\ud800' not in t and '\udfff' not in t]
        items += [{'input_ids': [1, 2, 3]}, [1, 2], (1,), '']
        for item in items:
            with self.subTest(item=repr(item)[:40]):
                self.assertEqual(outcome(api.estimate_token_length, item), outcome(ref_estimate_token_length, item))
        # Lone surrogates still raise exactly as before.
        self.assertEqual(outcome(api.estimate_token_length, '\ud800'), outcome(ref_estimate_token_length, '\ud800'))


class SharedPrefixParityTest(unittest.TestCase):
    def test_matches_reference_on_random_sequences(self):
        rng = random.Random(11)
        for _ in range(3000):
            base = [rng.randrange(4) for _ in range(rng.randrange(0, 12))]
            seqs = []
            for _ in range(rng.randrange(0, 5)):
                cut = rng.randrange(0, len(base) + 1)
                seqs.append(base[:cut] + [rng.randrange(4) for _ in range(rng.randrange(0, 5))])
            if rng.random() < 0.3:
                seqs = [tuple(s) for s in seqs]
            for min_suffix in (0, 1, 3):
                self.assertEqual(api.shared_token_prefix_len(seqs, min_suffix_len=min_suffix),
                                 ref_shared_token_prefix_len(seqs, min_suffix_len=min_suffix))

    def test_validation_errors_match(self):
        for bad in (-1, 1.0, True, None):
            self.assertEqual(outcome(api.shared_token_prefix_len, [[1], [1]], min_suffix_len=bad),
                             outcome(ref_shared_token_prefix_len, [[1], [1]], min_suffix_len=bad))


class AppContractTest(unittest.TestCase):
    def test_health_is_cached_compact_and_stable(self):
        app = make_app()
        first = run(app, path='/health', method='GET')
        second = run(app, path='/health', method='GET')
        for sent in (first, second):
            start, body = sent
            self.assertEqual(start['status'], 200)
            self.assertEqual(body['body'], b'{"status":"ok","model":"test/model","revision":"test-revision"}')
            self.assertEqual(start['headers'], [(b'content-type', b'application/json'),
                                                (b'content-length', str(len(body['body'])).encode())])
        # Callers mutating one response's header list must not leak into the next response.
        first[0]['headers'].append((b'x-mutated', b'1'))
        self.assertNotIn((b'x-mutated', b'1'), run(app, path='/health', method='GET')[0]['headers'])

    def test_replies_are_compact_json_with_same_values(self):
        body = json.dumps({'query': 'q', 'texts': ['a', 'b', 'c'], 'return_text': True}).encode()
        start, payload = run(make_app(margins=[0.5, -1.0, 2.0]), chunks=[body])
        self.assertEqual(start['status'], 200)
        self.assertNotIn(b', ', payload['body'])
        self.assertNotIn(b': ', payload['body'])
        ranks = json.loads(payload['body'])
        self.assertEqual([r['index'] for r in ranks], [2, 0, 1])
        self.assertEqual([r['text'] for r in ranks], ['c', 'a', 'b'])
        self.assertEqual([r['raw_score'] for r in ranks], [2.0, 0.5, -1.0])
        self.assertEqual(dict(start['headers'])[b'content-length'], str(len(payload['body'])).encode())

    def test_auth_header_scan_semantics(self):
        app = make_app()
        for headers, status in [
            ((), 401), ((AUTH,), 200), ((AUTH, AUTH), 401), (((b'Authorization', AUTH[1]),), 200),
            (((b'AUTHORIZATION', AUTH[1]), (b'x-other', b'y')), 200),
            (((b'authorization', b'Bearer wrong'),), 401), ((AUTH, (b'authorization', b'Bearer wrong')), 401),
        ]:
            with self.subTest(headers=headers):
                start, body = run(app, path='/health', method='GET', headers=headers)
                self.assertEqual(start['status'], status)
                if status == 401:
                    self.assertIn((b'www-authenticate', b'Bearer'), start['headers'])
                    self.assertEqual(json.loads(body['body']), {'error': {'code': 'unauthorized', 'param': None}})

    def test_status_codes_unchanged(self):
        app = make_app()
        self.assertEqual(run(app, path='/nope', method='GET')[0]['status'], 404)
        self.assertEqual(run(app, path='/health', method='POST')[0]['status'], 405)
        self.assertEqual(run(app, path='/rerank', method='GET')[0]['status'], 405)

    def test_single_and_multi_chunk_bodies_parse_identically(self):
        body = json.dumps({'query': 'q', 'texts': ['a', 'é', 'c'], 'instruction': 'Find'}).encode()
        splits = [[body], [body[:5], body[5:]], [b'', body], [body, b''], [bytearray(body)],
                  [body[i:i + 3] for i in range(0, len(body), 3)]]
        results = []
        for chunks in splits:
            seen = []
            start, payload = run(make_app(seen=seen), chunks=chunks)
            self.assertEqual(start['status'], 200)
            results.append((seen[0], payload['body']))
        self.assertTrue(all(result == results[0] for result in results))

    def test_body_limits_and_duplicate_keys(self):
        app = make_app()
        for chunks in ([b' ' * (api.MAX_BODY + 1)], [b' ' * api.MAX_BODY, b'x'],
                       [b'{"query":"x","query":"y","texts":["z"]}'], [b'{"query":'], [b'\xff']):
            with self.subTest(size=sum(map(len, chunks))):
                start, payload = run(app, chunks=chunks)
                self.assertEqual(start['status'], 400)
                self.assertEqual(json.loads(payload['body'])['error']['code'], 'invalid_request')
        exact = b'{"query":"q","texts":["t"]}'
        start, _ = run(app, chunks=[exact + b' ' * (api.MAX_BODY - len(exact))])
        self.assertEqual(start['status'], 200)


# --- Paired benchmark ---

def bench(label, fn, *, repeat=7, number=200):
    best = float('inf')
    for _ in range(repeat):
        start = time.perf_counter()
        for _ in range(number):
            fn()
        best = min(best, (time.perf_counter() - start) / number)
    return best


def main():
    rng = random.Random(0)
    words = ['alpha', 'beta', 'gamma', 'delta', 'epsilon', 'zeta', 'eta', 'theta']
    texts = [' '.join(rng.choice(words) for _ in range(1200))[:8000] for _ in range(128)]
    seqs = [[7] * 400 + [rng.randrange(1000) for _ in range(300)] for _ in range(64)]
    # A real prefix of 400 shared tokens; the per-token slice previously copied 63 references each step.
    pairs = [
        ('checked_text x128 (8KB ASCII)', lambda: [ref_checked_text(t, 8192, 't') for t in texts],
         lambda: [api.checked_text(t, 8192, 't') for t in texts]),
        ('estimate_token_length x128', lambda: [ref_estimate_token_length(t) for t in texts],
         lambda: [api.estimate_token_length(t) for t in texts]),
        ('shared_token_prefix_len 64x700', lambda: ref_shared_token_prefix_len(seqs),
         lambda: api.shared_token_prefix_len(seqs)),
    ]
    app = make_app(margins=[0.0] * 128)
    body = json.dumps({'query': 'q', 'texts': texts}).encode()
    health_old = lambda: json.dumps({'status': 'ok', 'model': 'test/model', 'revision': 'test-revision'},  # noqa: E731
                                    allow_nan=False).encode()
    pairs.append(('/health encode', health_old, lambda: None))
    headers = [(b'host', b'x'), (b'user-agent', b'y'), (b'content-type', b'application/json'), AUTH,
               (b'accept', b'*/*'), (b'content-length', str(len(body)).encode())]
    pairs.append(('header scan + body decode (1MB)',
                  lambda: (len([v for n, v in headers if n.lower() == b'authorization']),
                           json.loads(bytearray(body), object_pairs_hook=api.unique_members)),
                  lambda: (sum(1 for n, _ in headers if n.lower() == b'authorization'),
                           json.loads(body, object_pairs_hook=api.unique_members))))
    ranks = [{'index': i, 'score': 0.5, 'raw_score': 0.25} for i in range(128)]
    pairs.append(('reply JSON 128 ranks', lambda: json.dumps(ranks, allow_nan=False).encode(),
                  lambda: json.dumps(ranks, allow_nan=False, separators=(',', ':')).encode()))
    spaced, compact = json.dumps(ranks).encode(), json.dumps(ranks, separators=(',', ':')).encode()
    print(f'reply JSON 128 ranks bytes: {len(spaced)} -> {len(compact)}')
    print(f'{"case":40} {"before":>12} {"after":>12} {"speedup":>8}')
    for label, before, after in pairs:
        b, a = bench(label, before), bench(label, after)
        print(f'{label:40} {b * 1e6:10.2f}us {a * 1e6:10.2f}us {b / max(a, 1e-9):7.2f}x')
    # Full ASGI /rerank and /health round trips on the new app (absolute numbers).
    for label, fn in [('ASGI /rerank 128x8KB', lambda: run(app, chunks=[body])),
                      ('ASGI /health', lambda: run(app, path='/health', method='GET'))]:
        print(f'{label:40} {bench(label, fn, number=50) * 1e6:10.2f}us')


if __name__ == '__main__':
    if '--bench' in sys.argv:
        main()
    else:
        unittest.main()
