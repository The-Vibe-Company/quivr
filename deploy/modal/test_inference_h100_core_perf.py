"""Equivalence tests for the inference_h100_core hot-path shortcuts, plus an opt-in benchmark.

Unit run: `python3 -m unittest test_inference_h100_core_perf` (no wall-clock assertions).
Benchmark: `python3 test_inference_h100_core_perf.py --bench`.
"""
import asyncio
import collections
import json
import pathlib
import random
import sys
import time
import unittest
from unittest.mock import patch

HERE = pathlib.Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import embedding_api as emb  # noqa: E402
import inference_h100_core as core  # noqa: E402
from inference_h100_core import Lane, Slice  # noqa: E402

TOKEN = 'placeholder-token'
RERANKER = 'Qwen/Qwen3-Reranker-4B'


class ReferenceScheduler(core.PriorityScheduler):
    """The scheduler with `_take` as it was before the full-slice shortcut (the oracle)."""

    def _take(self, lane):
        self._purge(lane)
        queue = self._queues[lane]
        if not queue:
            return None
        if lane is Lane.L2:
            self.aimd.update()
        head = queue[0]
        if head.key is None:
            chosen, budget = [queue.popleft()], 0
            padded = head.tokens
        else:
            modality, bucket = head.key
            budget = self._budget(lane, modality)
            max_units = self._max_units(lane, modality)
            chosen = []
            max_bucket = bucket
            for unit in queue:
                if unit.key != head.key:
                    continue
                if chosen and ((len(chosen) + 1) * max_bucket > budget
                               or (max_units is not None and len(chosen) >= max_units)):
                    break
                chosen.append(unit)
            if lane is Lane.L2:
                taken = {id(unit) for unit in chosen}
                nearby = [u for u in queue if id(u) not in taken and u.key is not None and u.key[0] == modality]
                nearby.sort(key=lambda u: abs(u.key[1] - bucket))
                for unit in nearby:
                    if max_units is not None and len(chosen) >= max_units:
                        break
                    next_bucket = max(max_bucket, unit.key[1])
                    if len(chosen) >= 16 and next_bucket > 2 * bucket:
                        continue
                    if (len(chosen) + 1) * next_bucket > budget:
                        continue
                    chosen.append(unit)
                    max_bucket = next_bucket
            taken = {id(unit) for unit in chosen}
            self._queues[lane] = collections.deque(u for u in queue if id(u) not in taken)
            chosen.sort(key=lambda unit: unit.tokens)
            padded = len(chosen) * max_bucket
        return Slice(lane, 'embed' if head.key is not None else 'score', head.key, chosen, padded, budget)


class FrozenClock:
    def __call__(self):
        return 1000.0


MODALITIES = ('text', 'image', 'joint')


def random_items(rng, count, modalities=MODALITIES, max_tokens=2048):
    return [(rng.choice(modalities), f'p{i}', rng.randint(1, max_tokens)) for i in range(count)]


def drain(scheduler_type, lane, batches, config):
    """Submit `batches` to `lane` and take slices until empty; return a comparable trace."""
    scheduler = scheduler_type(clock=FrozenClock(), config=config)
    futures = [scheduler.submit_embed(lane, items) for items in batches]
    trace = []
    while True:
        piece = scheduler._take(lane)
        if piece is None:
            break
        remaining = [(u.job is not None and futures.index(u.job.future), u.index) for u in scheduler._queues[lane]]
        trace.append((piece.lane, piece.kind, piece.key, piece.padded_tokens, piece.budget,
                      [(u.index, u.payload, u.tokens, u.key) for u in piece.units], remaining))
    return trace


class FullSliceTakeEquivalenceTest(unittest.IsolatedAsyncioTestCase):
    """`_take` must produce the exact slices, order and leftover queue of the pre-shortcut code."""

    async def assert_same(self, lane, batches, config=None):
        config = config or core.SchedulerConfig()
        self.assertEqual(drain(core.PriorityScheduler, lane, batches, config),
                         drain(ReferenceScheduler, lane, batches, config))

    async def test_randomized_mixed_queues_match_reference_on_every_lane(self):
        rng = random.Random(34600)
        configs = (core.SchedulerConfig(), core.SchedulerConfig(bulk_text_max_units=8, bulk_image_max_units=3),
                   core.SchedulerConfig(bulk_token_budget_initial=4096, bulk_token_budget_min=1024,
                                        bulk_image_budget_min=512))
        for case in range(60):
            lane = (Lane.L2, Lane.L2, Lane.L1, Lane.L0)[case % 4]
            batches = [random_items(rng, rng.randint(1, 40), max_tokens=rng.choice((64, 512, 2048)))
                       for _ in range(rng.randint(1, 6))]
            with self.subTest(case=case, lane=lane):
                await self.assert_same(lane, batches, configs[case % len(configs)])

    async def test_full_l2_slice_skips_nearby_top_up_and_sparse_slice_still_tops_up(self):
        config = core.SchedulerConfig(bulk_text_max_units=4)
        # Full by item cap: four same-bucket units, nearby buckets must stay queued.
        full = [[('text', f'a{i}', 100) for i in range(4)] + [('text', f'b{i}', 200) for i in range(3)]]
        await self.assert_same(Lane.L2, full, config)
        scheduler = core.PriorityScheduler(clock=FrozenClock(), config=config)
        scheduler.submit_embed(Lane.L2, full[0])
        first = scheduler._take(Lane.L2)
        self.assertEqual([u.payload for u in first.units], ['a0', 'a1', 'a2', 'a3'])
        # Sparse: one unit in its bucket, so nearby buckets top the slice up as before.
        sparse = [[('text', 'lone', 100)] + [('text', f'n{i}', 300) for i in range(3)]]
        await self.assert_same(Lane.L2, sparse, config)
        scheduler = core.PriorityScheduler(clock=FrozenClock(), config=config)
        scheduler.submit_embed(Lane.L2, sparse[0])
        self.assertEqual(len(scheduler._take(Lane.L2).units), 4)

    async def test_interleaved_keys_rebuild_queue_in_order(self):
        # Same-key units are not a queue prefix: the leftover queue keeps arrival order.
        batches = [[('text', 'x0', 100), ('image', 'i0', 256), ('text', 'x1', 100), ('image', 'i1', 256)]]
        await self.assert_same(Lane.L1, batches)
        await self.assert_same(Lane.L2, batches, core.SchedulerConfig(bulk_text_max_units=1))


class CompactJsonAndHealthTest(unittest.IsolatedAsyncioTestCase):
    async def call(self, path, body=None, method='POST', app=None):
        app = app or core.create_app(TOKEN, FakeBackend(), reranker_model=RERANKER, reranker_revision='rev')
        messages = []
        payload = json.dumps(body).encode() if body is not None else b''
        sent = False

        async def receive():
            nonlocal sent
            if sent:
                await asyncio.Future()
            sent = True
            return {'type': 'http.request', 'body': payload, 'more_body': False}

        async def send(message):
            messages.append(message)

        await app({'type': 'http', 'method': method, 'path': path,
                   'headers': [(b'authorization', f'Bearer {TOKEN}'.encode())]}, receive, send)
        start, response = messages
        headers = dict(start['headers'])
        self.assertEqual(int(headers[b'content-length']), len(response['body']))
        return start['status'], response['body']

    async def test_embeddings_and_rerank_use_compact_json_with_identical_values(self):
        for path, body in (('/v1/embeddings', {'model': emb.MODEL, 'dimensions': 768, 'input': ['a', 'b']}),
                           ('/rerank', {'query': 'q', 'texts': ['doc a', 'doc b']})):
            with self.subTest(path=path):
                status, raw = await self.call(path, body)
                self.assertEqual(status, 200)
                decoded = json.loads(raw)
                self.assertEqual(raw, json.dumps(decoded, allow_nan=False, separators=(',', ':')).encode())
                self.assertNotIn(b', ', raw)
                self.assertNotIn(b'": ', raw)

    async def test_health_is_cached_and_refreshed_when_the_model_changes(self):
        app = core.create_app(TOKEN, FakeBackend(), reranker_model=RERANKER, reranker_revision='rev',
                              embedder_revision='emb-rev', gpu='H100')
        status, first = await self.call('/health', method='GET', app=app)
        self.assertEqual(status, 200)
        self.assertEqual(json.loads(first), {
            'status': 'ok', 'gpu': 'H100', 'embedder': {'model': emb.MODEL, 'revision': 'emb-rev'},
            'reranker': {'model': RERANKER, 'revision': 'rev'}, 'modalities': ['text', 'image'],
            'lanes': ['L0', 'L1', 'L2']})
        _, second = await self.call('/health', method='GET', app=app)
        self.assertIs(second, first)
        with patch.object(emb, 'MODEL', 'other/model'):
            _, changed = await self.call('/health', method='GET', app=app)
        self.assertEqual(json.loads(changed)['embedder']['model'], 'other/model')
        _, restored = await self.call('/health', method='GET', app=app)
        self.assertEqual(restored, first)


class FakeBackend:
    async def embed(self, items, lane):
        return [[0.5 - i * 0.25] * emb.DIMENSIONS for i in range(len(items))]

    async def rerank(self, request):
        return [1.5, -2.0][:len(request.texts)]

    async def classify(self, request):
        return [0.0]

    async def metrics(self):
        return ''


# -- benchmark (opt-in) -----------------------------------------------------------------------

def _backlog(queue_units, mixed):
    rng = random.Random(7)
    if mixed:
        # Other buckets interleaved: a rare-bucket head yields a sparse slice that still tops up.
        return [('text', i, 100 if rng.random() < 0.9 else rng.choice((50, 200, 400))) for i in range(queue_units)]
    # Deep same-bucket backlog ahead of other lengths: every timed slice is full.
    common = queue_units * 9 // 10
    return ([('text', i, 100) for i in range(common)]
            + [('text', i, rng.choice((50, 200, 400))) for i in range(common, queue_units)])


def _bench_take(scheduler_type, queue_units, slices, repeat, mixed=False):
    best = float('inf')
    for _ in range(repeat):
        items = _backlog(queue_units, mixed)

        async def build():
            scheduler = scheduler_type(clock=FrozenClock(), config=core.SchedulerConfig(
                l2_queue_cap_units=queue_units))
            scheduler.submit_embed(Lane.L2, items)
            return scheduler
        scheduler = asyncio.run(build())
        start = time.perf_counter()
        for _ in range(slices):
            scheduler._take(Lane.L2)
        best = min(best, time.perf_counter() - start)
    return best / slices


class _NoPurge:
    """Bench-only: drop the unchanged O(Q) `_purge` done-scan to isolate the slice-building cost."""

    def _purge(self, lane):
        pass


class _NoPurgeReference(_NoPurge, ReferenceScheduler):
    pass


class _NoPurgeCurrent(_NoPurge, core.PriorityScheduler):
    pass


def bench():
    for label, (before, after) in (('_take end-to-end', (ReferenceScheduler, core.PriorityScheduler)),
                                   ('slice build (excl. unchanged _purge scan)', (_NoPurgeReference,
                                                                                 _NoPurgeCurrent))):
        for mixed in (False, True):
            for queue_units in (2048, 8192):
                old = _bench_take(before, queue_units, 8, 5, mixed)
                new = _bench_take(after, queue_units, 8, 5, mixed)
                print(f'L2 {"mixed" if mixed else "full "} {label} Q={queue_units}: before {old * 1e6:7.1f} us  '
                      f'after {new * 1e6:6.1f} us  speedup {old / new:5.1f}x')
    vectors = {'object': 'list', 'data': [{'object': 'embedding', 'index': i, 'embedding': [0.0123456789] * 768}
                                          for i in range(32)], 'model': emb.MODEL}
    ranks = [{'index': i, 'score': 0.5, 'raw_score': 0.1} for i in range(100)]
    for name, body in (('/v1/embeddings float x32', vectors), ('/rerank x100', ranks)):
        spaced = json.dumps(body, allow_nan=False).encode()
        compact = json.dumps(body, allow_nan=False, separators=core.COMPACT_SEPARATORS).encode()
        t_spaced = min(_time(lambda: json.dumps(body, allow_nan=False)) for _ in range(5))
        t_compact = min(_time(lambda: json.dumps(body, allow_nan=False, separators=core.COMPACT_SEPARATORS))
                        for _ in range(5))
        print(f'{name}: {len(spaced)} -> {len(compact)} bytes ({1 - len(compact) / len(spaced):.1%} smaller), '
              f'dumps {t_spaced * 1e6:.0f} -> {t_compact * 1e6:.0f} us')


def _time(fn, loops=50):
    start = time.perf_counter()
    for _ in range(loops):
        fn()
    return (time.perf_counter() - start) / loops


if __name__ == '__main__':
    if '--bench' in sys.argv:
        bench()
    else:
        unittest.main()
