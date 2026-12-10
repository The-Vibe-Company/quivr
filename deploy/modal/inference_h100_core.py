"""Pure-Python core of the unified single-GPU inference server (no Modal, torch or numpy).

Everything the GPU container decides *before* touching a tensor lives here so CI can prove it
without a GPU: the one-GPU deploy guard, the three-lane strict-priority scheduler with
cross-request length bucketing and a closed-loop AIMD bulk throttle, the `/v1/classify`
contract with Platt calibration, Prometheus exposition and the authenticated ASGI boundary.
`inference_h100.py` wires these pieces to the real models. See that file for the operator guide.
"""
import asyncio
import base64
import bisect
import collections
import contextlib
import dataclasses
import enum
import hmac
import io
import json
import logging
import math
import os
import time

import embedding_api as emb
import reranker_api as rr

logger = logging.getLogger(__name__)

# --------------------------------------------------------------------------- deploy-time guard

MAX_GPU_CONTAINERS = 1
DEFAULT_GPU = 'H100'
GPU_SKUS = frozenset(('H100', 'L40S', 'A100-40GB', 'L4'))


def validate_container_limits(min_containers, max_containers):
    """Refuse any configuration that could ever run more than one GPU container."""
    for value in (min_containers, max_containers):
        if type(value) is not int:
            raise ValueError('container limits must be integers')
    if max_containers > MAX_GPU_CONTAINERS:
        raise ValueError(
            f'max_containers={max_containers} exceeds the unified server ceiling of '
            f'{MAX_GPU_CONTAINERS} single-device GPU container')
    if max_containers < 1 or not 0 <= min_containers <= max_containers:
        raise ValueError('require 0 <= min_containers <= max_containers == 1')
    return min_containers, max_containers


def validate_gpu_spec(gpu):
    """Accept one explicit SKU without count or fallback syntax."""
    if not isinstance(gpu, str) or gpu not in GPU_SKUS:
        raise ValueError(f'INFERENCE_GPU must be one of {", ".join(sorted(GPU_SKUS))} (one device)')
    return gpu


# --------------------------------------------------------------------------- lanes and priority

class Lane(enum.IntEnum):
    L0 = 0  # live-interactive: /rerank and small live embeds
    L1 = 1  # live-async: /v1/classify and streaming ingest
    L2 = 2  # bulk: rebuild and backfill embedding


LANE_NAMES = {Lane.L0: 'live-interactive', Lane.L1: 'live-async', Lane.L2: 'bulk'}
PRIORITY_LANES = {'live': Lane.L0, 'async': Lane.L1, 'bulk': Lane.L2}
PRIORITY_HEADER = b'x-quivr-priority'
WORKLOAD_HEADER = b'x-quivr-embedding-workload'
# A request with no explicit priority is live only for single-item calls (a search query),
# and bulk for multi-item document batches so small document tails pool in L2 instead of
# preempting L0 with tiny GPU slices.
SMALL_LIVE_BATCH = 1


class InvalidRequest(ValueError):
    def __init__(self, param=None):
        super().__init__(param)
        self.param = param


class Overloaded(Exception):
    """The bulk lane is full: map to HTTP 429 with Retry-After."""

    def __init__(self, retry_after):
        super().__init__('overloaded')
        self.retry_after = retry_after


def resolve_embed_lane(body, header_value, item_count):
    """Pick the lane from the body field and/or header; a conflict or unknown value is invalid."""
    values = [body['priority']] if 'priority' in body else []
    if header_value is not None:
        values.append(header_value)
    if any(not isinstance(value, str) or value not in PRIORITY_LANES for value in values):
        raise InvalidRequest('priority')
    if len(set(values)) > 1:
        raise InvalidRequest('priority')
    if not values:
        return Lane.L0 if item_count <= SMALL_LIVE_BATCH else Lane.L2
    return PRIORITY_LANES[values[0]]


# --------------------------------------------------------------------------- length bucketing

LENGTH_BUCKETS = (64, 128, 256, 384, 512, 640, 768)
_OVERSIZE_STEP = 128  # beyond the last bucket, pad to the next multiple (model window is 2,048)


def bucket_length(tokens):
    """Smallest padded length that holds `tokens`."""
    index = bisect.bisect_left(LENGTH_BUCKETS, tokens)
    if index < len(LENGTH_BUCKETS):
        return LENGTH_BUCKETS[index]
    return -(-tokens // _OVERSIZE_STEP) * _OVERSIZE_STEP


def plan_microbatches(lengths, token_budget):
    """Group item indices by length bucket; each micro-batch pads to <= `token_budget` tokens.

    Items sort by length so a batch holds similar lengths. A batch always holds at least one item.
    """
    if type(token_budget) is not int or token_budget < 1:
        raise ValueError('token_budget must be a positive integer')
    by_bucket = {}
    for index, tokens in sorted(enumerate(lengths), key=lambda pair: (pair[1], pair[0])):
        by_bucket.setdefault(bucket_length(tokens), []).append(index)
    batches = []
    for bucket in sorted(by_bucket):
        current = []
        for index in by_bucket[bucket]:
            if current and (len(current) + 1) * bucket > token_budget:
                batches.append(current)
                current = []
            current.append(index)
        if current:
            batches.append(current)
    return batches


# --------------------------------------------------------------------------- AIMD bulk throttle

def percentile95(samples):
    """Nearest-rank 95th percentile; 0.0 without samples."""
    if not samples:
        return 0.0
    ordered = sorted(samples)
    return ordered[max(0, math.ceil(0.95 * len(ordered)) - 1)]


class AimdThrottle:
    """Closed loop on the bulk token budget: halve when L0's p95 queue wait is over target.

    Recovery grows the budget by 10% (and at least `increase_step` tokens, so it climbs from the
    floor) up to the cap. A decrease clears the sample window so the next decision judges the new,
    smaller budget instead of stale waits.
    """

    def __init__(self, *, initial, floor, cap, target_ms=10.0, decrease_factor=0.5,
                 increase_factor=0.10, increase_step=64, window=128):
        if not 1 <= floor <= initial <= cap:
            raise ValueError('require 1 <= floor <= initial <= cap')
        if not 0 < decrease_factor < 1 or increase_factor <= 0 or increase_step < 1 or window < 1:
            raise ValueError('invalid AIMD parameters')
        self.budget = initial
        self.floor = floor
        self.cap = cap
        self.target_ms = target_ms
        self.decrease_factor = decrease_factor
        self.increase_factor = increase_factor
        self.increase_step = increase_step
        self._waits = collections.deque(maxlen=window)

    def observe(self, l0_wait_ms):
        self._waits.append(l0_wait_ms)

    def update(self):
        if self._waits and percentile95(self._waits) > self.target_ms:
            self.budget = max(self.floor, int(self.budget * self.decrease_factor))
            self._waits.clear()
        else:
            grown = max(int(self.budget * (1 + self.increase_factor)), self.budget + self.increase_step)
            self.budget = min(self.cap, grown)
        return self.budget


# --------------------------------------------------------------------------- scheduler

@dataclasses.dataclass
class SchedulerConfig:
    l0_token_budget: int = 4096
    l1_token_budget: int = 8192
    bulk_token_budget_initial: int = 32768
    bulk_token_budget_min: int = 16384  # keep >=32-64 passages per H100 slice so eager overhead never traps L2
    bulk_token_budget_cap: int = 65536
    # Image and joint items cost far more GPU time and activation memory per padded token than
    # text, so their bulk slices get their own lower floor and a hard item cap: the text floor of
    # 16,384 tokens would otherwise force 64-image slices next to the resident reranker.
    bulk_image_max_units: int = 16
    bulk_text_max_units: int = emb.MAX_TEXT_ITEMS
    bulk_image_budget_min: int = 4096
    l0_wait_target_ms: float = 50.0
    l2_queue_cap_units: int = 8192
    bulk_rpc_limit: int = 8  # per gateway container, before submitting to the shared GPU
    slice_target_ms: float = 50.0  # bulk micro-batch wall time the budget is trimmed to
    classify_chunk_alerts: int = 16  # canonical pairs are all full length: bound one slice
    l1_starvation_ms: float = 500.0  # an L1 head this old goes ahead of L0 (once)
    l2_starvation_ms: float = 2000.0  # an L2 head this old goes ahead of L0 (once)
    metrics_window: int = 256
    busy_window_s: float = 60.0
    retry_after_min_s: int = 1
    retry_after_max_s: int = 30


def scheduler_config_from_env(env):
    config = SchedulerConfig()
    key = 'INFERENCE_SLICE_TARGET_MS'
    try:
        config.slice_target_ms = float(env.get(key, config.slice_target_ms))
        if not math.isfinite(config.slice_target_ms) or config.slice_target_ms <= 0:
            raise ValueError
    except ValueError:
        raise ValueError(f'{key} must be a positive finite number') from None

    key = 'INFERENCE_BULK_TEXT_MAX_ITEMS'
    try:
        config.bulk_text_max_units = int(env.get(key, config.bulk_text_max_units))
        if config.bulk_text_max_units not in (emb.MAX_TEXT_ITEMS, 128):
            raise ValueError
    except ValueError:
        raise ValueError(f'{key} must be 64 or 128') from None

    key = 'INFERENCE_BULK_RPC_LIMIT'
    try:
        config.bulk_rpc_limit = int(env.get(key, config.bulk_rpc_limit))
        if not 1 <= config.bulk_rpc_limit <= 32:
            raise ValueError
    except ValueError:
        raise ValueError(f'{key} must be an integer from 1 to 32') from None
    return config


class Job:
    __slots__ = ('lane', 'results', 'remaining', 'future')

    def __init__(self, lane, size, future):
        self.lane = lane
        self.results = [None] * size
        self.remaining = size
        self.future = future


class _Unit:
    __slots__ = ('job', 'index', 'payload', 'tokens', 'key', 'enqueued')

    def __init__(self, job, index, payload, tokens, key, enqueued):
        self.job = job
        self.index = index
        self.payload = payload
        self.tokens = tokens
        self.key = key  # (modality, bucket) for poolable embeds; None for work that runs alone
        self.enqueued = enqueued


@dataclasses.dataclass
class Slice:
    """One bounded unit of GPU work: a pooled embed micro-batch or a step of a scoring request."""
    lane: Lane
    kind: str  # 'embed' or 'score'
    key: object
    units: list
    padded_tokens: int
    budget: int
    # CPU-prefetch state (only with `PriorityScheduler(prefetch=...)`): `prefetch` is the future of
    # the CPU preprocessing started while the GPU ran the previous slice; `prepared` is its result
    # handed to `execute`, or None when the slice was not prefetched or the prefetch failed (the
    # executor then preprocesses inline, exactly as without prefetch).
    prefetch: object = dataclasses.field(default=None, repr=False, compare=False)
    prepared: object = dataclasses.field(default=None, repr=False, compare=False)

    @property
    def payloads(self):
        return [unit.payload for unit in self.units]


@dataclasses.dataclass(frozen=True)
class ScoreContinuation:
    """Suspended scoring state, local to the GPU container."""
    steps: object


def _unit_images(unit):
    """PIL-like images a unit's payload owns: an image item, or the image of a joint item."""
    payload = unit.payload
    if isinstance(payload, MultimodalScoreRequest):
        return [image for _, image in payload.documents if image is not None]
    if isinstance(payload, dict):
        payload = payload.get('image')
    return [payload] if callable(getattr(payload, 'close', None)) else []


def _close_images(units):
    """Close every image the `units` own; each unit reaches this exactly once.

    Once `submit_embed` accepts a request, the scheduler owns its images: a request that fails,
    is cancelled or completes never closes them itself, because another slice of the same request
    may still be executing on the GPU thread or preprocessing on the CPU thread. The scheduler
    closes a unit's images at the single point where the unit leaves it: after its slice executed
    (and that slice's prefetch, if any, finished), when it is purged from a queue, or when a
    dropped held slice's CPU prefetch finished.
    """
    for unit in units:
        for image in _unit_images(unit):
            try:
                image.close()
            except Exception:  # noqa: BLE001 - closing is best effort and must never fail a slice
                pass


def _prefetch_result(future):
    """The prefetched features, or None (inline preprocessing) when the prefetch failed or is unfinished."""
    if not future.done() or future.cancelled() or future.exception() is not None:
        return None
    return future.result()


def _close_after(future, units):
    """Close the units' images once `future` (CPU prefetch of their slice) is done, or now without one.

    The CPU thread may still be reading the pixels while the prefetch is pending, so the close
    waits for it; a failed or unused prefetch result is marked retrieved, as it is not an error.
    """
    def done(fut):
        if fut is not None and not fut.cancelled():
            fut.exception()  # mark retrieved: a failed, unused prefetch is not an error
        _close_images(units)

    if future is None or future.done():
        done(future)
    else:
        future.add_done_callback(done)


_IMAGE_BUDGET_FLOOR_MAX = 4096


def _cost_class(modality):
    """'text' for text embeds; 'image' for image and joint text+image embeds."""
    return 'text' if modality == 'text' else 'image'


class PriorityScheduler:
    """Strict L0 > L1 > L2 dispatch over bounded slices; the GPU runs one slice at a time.

    Slices are never preempted. Scoring yields after a forward so waiting L0 encodes can run, and
    the AIMD throttle sizes bulk slices against the L0 wait target.
    `next_slice`/`finish_slice` are synchronous and deterministic; `run` is the asyncio worker.

    With `prefetch` (an async callable taking a `Slice`), `run` overlaps CPU preprocessing with
    the GPU: while slice N executes, the head embed slice of the highest non-empty lane (N+1) is
    taken from its queue and `prefetch` runs on it, at most one at a time. That held slice stays
    the head of its lane, so priorities and aging are unchanged: L0 work that arrives meanwhile
    is dispatched first, inline, never behind the held slice or its unfinished preprocessing.
    """

    def __init__(self, execute=None, *, clock=time.monotonic, config=None, prefetch=None):
        self.config = config or SchedulerConfig()
        self._execute = execute
        self._prefetch = prefetch
        self._clock = clock
        cfg = self.config
        self.aimd = AimdThrottle(initial=cfg.bulk_token_budget_initial, floor=cfg.bulk_token_budget_min,
                                 cap=cfg.bulk_token_budget_cap, target_ms=cfg.l0_wait_target_ms)
        self._queues = {lane: collections.deque() for lane in Lane}
        self._waits = {lane: collections.deque(maxlen=cfg.metrics_window) for lane in Lane}
        self._busy = collections.deque()
        self._started = clock()
        self._tokens_per_ms = {'text': None, 'image': None}  # measured bulk throughput per cost class
        self._just_promoted = False
        self._last_slice_lane = None
        self._slice_s = 0.02
        self.backpressure_429_total = 0
        self._wake = asyncio.Event()
        self._closed = False
        self._held = None  # the prefetched slice waiting for its turn (see `run`)

    # -- submission ---------------------------------------------------------------------------

    def _new_job(self, lane, size):
        return Job(lane, size, asyncio.get_running_loop().create_future())

    def _purge(self, lane):
        """Drop queued units whose request already finished (cancelled or failed by a sibling slice).

        No slice holds them, so their images are closed right away.
        """
        queue = self._queues[lane]
        if any(unit.job.future.done() for unit in queue):
            self._queues[lane] = collections.deque(u for u in queue if not u.job.future.done())
            _close_images([u for u in queue if u.job.future.done()])

    def submit_embed(self, lane, items):
        """Queue `(modality, payload, tokens)` items; the future resolves to vectors in order."""
        lane = Lane(lane)
        if lane is Lane.L2:
            self._purge(lane)
            if len(self._queues[lane]) + len(items) > self.config.l2_queue_cap_units:
                self.backpressure_429_total += 1
                raise Overloaded(self.retry_after())
        job = self._new_job(lane, len(items))
        now = self._clock()
        for index, (modality, payload, tokens) in enumerate(items):
            key = (modality, bucket_length(max(1, tokens)))
            self._queues[lane].append(_Unit(job, index, payload, max(1, tokens), key, now))
        self._wake.set()
        return job.future

    def submit_score(self, lane, requests, tokens=1):
        """Queue scoring requests; the future resolves to their complete results in order."""
        lane = Lane(lane)
        job = self._new_job(lane, len(requests))
        now = self._clock()
        for index, payload in enumerate(requests):
            self._queues[lane].append(_Unit(job, index, payload, tokens, None, now))
        self._wake.set()
        return job.future

    def _resume_score(self, unit, continuation):
        lane = unit.job.lane
        unit.payload = continuation
        queue = self._queues[lane]
        if lane is Lane.L0:
            # Let waiting encodes run before another forward. Keep the continuation ahead of
            # fresh scores so only one request per lane retains its working KV cache on CUDA.
            embeds = collections.deque(u for u in queue if u.key is not None)
            embeds.append(unit)
            embeds.extend(u for u in queue if u.key is None)
            self._queues[lane] = embeds
        else:
            queue.appendleft(unit)

    # -- dispatch -----------------------------------------------------------------------------

    def bulk_budget(self, modality='text'):
        """AIMD budget, trimmed so one bulk micro-batch of `modality` takes about `slice_target_ms`.

        Text and image work (images and joint text+image items) keep separate throughput
        estimates, so a fast text stream never sizes an image slice and vice versa. Image slices
        use a floor of at most 4,096 tokens instead of the text floor.
        """
        cfg = self.config
        cost = _cost_class(modality)
        budget = self.aimd.budget
        tokens_per_ms = self._tokens_per_ms[cost]
        if tokens_per_ms:
            budget = int(min(budget, tokens_per_ms * cfg.slice_target_ms))
        if cost == 'text':
            return max(cfg.bulk_token_budget_min, budget)
        floor = min(cfg.bulk_token_budget_min, cfg.bulk_image_budget_min, _IMAGE_BUDGET_FLOOR_MAX)
        return max(1, floor, budget)

    def _budget(self, lane, modality='text'):
        if lane is Lane.L0:
            return self.config.l0_token_budget
        if lane is Lane.L1:
            return self.config.l1_token_budget
        return self.bulk_budget(modality)

    def _max_units(self, lane, modality):
        """Keep image slices bounded on every lane and cap pooled bulk text slices."""
        if _cost_class(modality) != 'text':
            return max(1, self.config.bulk_image_max_units)
        return self.config.bulk_text_max_units if lane is Lane.L2 else None

    def _aged_lane(self, held=None):
        """The lane whose head has waited past its starvation bound, L1 before L2; else None.

        A `held` (prefetched) slice was taken from the front of its lane, so it counts as that
        lane's head.
        """
        now = self._clock()
        for lane, limit_ms in ((Lane.L1, self.config.l1_starvation_ms), (Lane.L2, self.config.l2_starvation_ms)):
            self._purge(lane)
            queue = self._queues[lane]
            heads = [queue[0].enqueued] if queue else []
            if held is not None and held.lane is lane:
                heads.append(min(unit.enqueued for unit in held.units))
            if heads and (now - min(heads)) * 1000.0 >= limit_ms:
                return lane
        return None

    def _lane_order(self, aged):
        return (aged, *(ln for ln in Lane if ln is not aged)) if aged is not None else tuple(Lane)

    def next_slice(self, held=None):
        """Strict L0 > L1 > L2, except one aged L1 or L2 slice may go first.

        Without aging, continuous live search traffic would starve live alerting and rebuilds
        forever. Aging promotes exactly one slice per call, so L0 still gets every other slice and
        waits behind at most one extra bounded slice: a promotion is never followed by another.
        `held` is a slice already taken by `take_prefetch_slice`: it is the head of its lane and
        is returned (as is) when that lane's turn comes.
        """
        aged = None if self._just_promoted else self._aged_lane(held)
        self._just_promoted = aged is not None
        for lane in self._lane_order(aged):
            if held is not None and held.lane is lane:
                self._record_dispatch(held)
                return held
            piece = self._take(lane)
            if piece is not None:
                self._record_dispatch(piece)
                return piece
        return None

    def held_runs_next(self, held):
        """True when `next_slice(held)` would return `held` now (no state changes)."""
        aged = None if self._just_promoted else self._aged_lane(held)
        for lane in self._lane_order(aged):
            if lane is held.lane:
                return True
            self._purge(lane)
            if self._queues[lane]:
                return False
        return True

    def take_prefetch_slice(self):
        """Take the next embed slice of the highest non-empty lane for CPU prefetch, or None.

        The slice leaves its queue but is not dispatched (no wait sample, no aging decision):
        `next_slice(held=...)` dispatches it later in priority order. Scoring work is never
        prefetched.
        """
        for lane in Lane:
            self._purge(lane)
            queue = self._queues[lane]
            if queue:
                return self._take(lane) if queue[0].key is not None else None
        return None

    def _take(self, lane):
        """Remove and return the next slice of `lane`, or None when the lane is empty."""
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
            # A full slice (item cap reached, or no wider unit can fit the token budget) cannot
            # take any nearby unit: every candidate has bucket >= max_bucket, so the O(Q log Q)
            # nearby scan below would skip them all. Skipping it is exactly equivalent.
            full = ((max_units is not None and len(chosen) >= max_units)
                    or (len(chosen) + 1) * max_bucket > budget)
            if lane is Lane.L2 and not full:
                taken = {id(unit) for unit in chosen}
                # Top up sparse L2 slices with nearby same-modality buckets within budget so
                # mixed-length requests never shatter into tiny GPU calls, while capping
                # bucket widening once a slice already has >= 16 items to avoid padding waste.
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
            # Pop only up to the deepest chosen unit and put the skipped ones back in order:
            # O(depth of the slice) instead of rebuilding the whole O(Q) backlog every slice.
            taken = {id(unit) for unit in chosen}
            skipped, missing = [], len(taken)
            while missing:
                unit = queue.popleft()
                if id(unit) in taken:
                    missing -= 1
                else:
                    skipped.append(unit)
            queue.extendleft(reversed(skipped))
            chosen.sort(key=lambda unit: unit.tokens)
            padded = len(chosen) * max_bucket
        return Slice(lane, 'embed' if head.key is not None else 'score', head.key, chosen, padded, budget)

    def _record_dispatch(self, piece):
        """Account a slice that goes to the GPU now: its queue wait and the L0 AIMD signal."""
        lane = piece.lane
        wait_ms = max((self._clock() - unit.enqueued) * 1000.0 for unit in piece.units)
        resumed = piece.kind == 'score' and isinstance(piece.units[0].payload, ScoreContinuation)
        if not resumed:
            self._waits[lane].append(wait_ms)
        if not resumed and lane is Lane.L0 and (self._last_slice_lane is None or self._last_slice_lane is Lane.L2):
            self.aimd.observe(wait_ms)
        self._last_slice_lane = lane

    def finish_slice(self, piece, results, duration_s):
        if len(results) != len(piece.units):
            return self.fail_slice(piece, RuntimeError('slice result count mismatch'))
        now = self._clock()
        self._busy.append((now, piece.lane, duration_s))
        self._slice_s = 0.8 * self._slice_s + 0.2 * duration_s
        if (piece.kind == 'embed' and piece.lane is not Lane.L0 and duration_s > 0
                and len(piece.units) >= 4 and self._full_slice(piece)):
            sample = piece.padded_tokens / (duration_s * 1000.0)
            cost = _cost_class(piece.key[0])
            previous = self._tokens_per_ms[cost]
            self._tokens_per_ms[cost] = sample if previous is None else 0.8 * previous + 0.2 * sample
        for unit, result in zip(piece.units, results):
            job = unit.job
            if job.future.done():
                continue
            if piece.kind == 'score' and isinstance(result, ScoreContinuation):
                self._resume_score(unit, result)
                continue
            job.results[unit.index] = result
            job.remaining -= 1
            if job.remaining == 0:
                job.future.set_result(job.results)

    def _full_slice(self, piece):
        """A slice that filled half its token budget, or its item cap, measures real throughput."""
        max_units = self._max_units(piece.lane, piece.key[0])
        return (piece.padded_tokens >= 0.5 * piece.budget
                or (max_units is not None and len(piece.units) >= max_units))

    def fail_slice(self, piece, error):
        for unit in piece.units:
            if not unit.job.future.done():
                unit.job.future.set_exception(error)

    async def run(self):
        """Worker loop: always dispatch the highest-priority bounded slice next.

        With `prefetch`, at most one slice is held (taken from its queue, CPU preprocessing in
        flight or done) while another executes. The held slice is dispatched only when it is the
        head of the highest-priority lane with work and its preprocessing has finished; until
        then new arrivals are re-checked, so an L0 request never waits behind it.
        """
        try:
            while not self._closed:
                held = self._held
                if held is not None:
                    live = [unit for unit in held.units if not unit.job.future.done()]
                    if not live or (len(live) < len(held.units) and held.prefetch.done()):
                        # Prefetched features cover the original batch. Re-plan surviving units.
                        self._requeue_held()
                        continue
                if held is not None and not held.prefetch.done() and self.held_runs_next(held):
                    # Held slice is next but still preprocessing: wait for that, or for new work.
                    await self._wait_for(held.prefetch)
                    continue
                piece = self.next_slice(held)
                if piece is None:
                    self._wake.clear()
                    await self._wake.wait()
                    continue
                if piece is held:
                    self._held = None
                    piece.prepared = _prefetch_result(piece.prefetch)
                await self._dispatch(piece)
                await asyncio.sleep(0)
        finally:
            self._requeue_held()

    async def _wait_for(self, future):
        """Wait until `future` is done or new work is submitted, whichever comes first."""
        self._wake.clear()
        waiter = asyncio.ensure_future(self._wake.wait())
        try:
            await asyncio.wait((future, waiter), return_when=asyncio.FIRST_COMPLETED)
        finally:
            waiter.cancel()

    async def _dispatch(self, piece):
        """Execute `piece`; meanwhile take and CPU-prefetch the next embed slice (1-deep)."""
        started = self._clock()
        execution = asyncio.ensure_future(self._execute(piece))
        try:
            while self._prefetch is not None and self._held is None and not execution.done():
                held = self.take_prefetch_slice()
                if held is None:
                    await self._wait_for(execution)  # new work may arrive while the GPU runs
                    continue
                held.prefetch = asyncio.ensure_future(self._prefetch(held))
                self._held = held
            try:
                results = await execution
            except Exception as error:  # noqa: BLE001 - the error reaches the waiting requests
                self.fail_slice(piece, error)
            else:
                self.finish_slice(piece, results, self._clock() - started)
            # The GPU let go of these units; a held slice dispatched before its prefetch finished
            # is still read by the CPU thread, so the close then waits for that prefetch.
            if piece.kind == 'embed':
                _close_after(piece.prefetch, piece.units)
        finally:
            if not execution.done():
                execution.cancel()

    def _requeue_held(self):
        """On worker exit, return the held slice's live units to the front of their lane."""
        held, self._held = self._held, None
        if held is None:
            return
        live = sorted((unit for unit in held.units if not unit.job.future.done()), key=lambda unit: unit.enqueued)
        self._queues[held.lane].extendleft(reversed(live))
        _close_after(held.prefetch, [unit for unit in held.units if unit.job.future.done()])

    def close(self):
        self._closed = True
        self._wake.set()

    # -- observability ------------------------------------------------------------------------

    def queue_depth(self, lane):
        self._purge(lane)
        return len(self._queues[lane])

    def retry_after(self):
        queued = sum(unit.tokens for unit in self._queues[Lane.L2])
        seconds = math.ceil(queued / max(1, self.bulk_budget()) * self._slice_s)
        return min(self.config.retry_after_max_s, max(self.config.retry_after_min_s, seconds))

    def wait_p95_ms(self, lane):
        return percentile95(self._waits[lane])

    def busy_ratio(self, lane):
        now = self._clock()
        window = self.config.busy_window_s
        while self._busy and self._busy[0][0] < now - window:
            self._busy.popleft()
        elapsed = min(window, max(now - self._started, 1e-9))
        return min(1.0, sum(d for end, ln, d in self._busy if ln is lane) / elapsed)

    def metrics_text(self):
        return render_metrics(
            waits={lane: self.wait_p95_ms(lane) for lane in Lane},
            busy={lane: self.busy_ratio(lane) for lane in Lane},
            depth={lane: self.queue_depth(lane) for lane in Lane},
            bulk_token_budget=self.aimd.budget,
            bulk_effective_budget=self.bulk_budget(),
            backpressure_429_total=self.backpressure_429_total)


def _number(value):
    return repr(int(value)) if float(value).is_integer() else repr(round(float(value), 6))


def render_metrics(*, waits, busy, depth, bulk_token_budget, bulk_effective_budget, backpressure_429_total):
    """Prometheus text exposition format 0.0.4."""
    lines = []

    def family(name, kind, help_text, samples):
        lines.append(f'# HELP {name} {help_text}')
        lines.append(f'# TYPE {name} {kind}')
        lines.extend(f'{name}{labels} {_number(value)}' for labels, value in samples)

    family('lane_queue_wait_ms', 'gauge', 'p95 queue wait in milliseconds over recent slices, by lane.',
           [(f'{{lane="{lane.name}"}}', waits[lane]) for lane in Lane])
    family('lane_queue_depth', 'gauge', 'Queued work units, by lane.',
           [(f'{{lane="{lane.name}"}}', depth[lane]) for lane in Lane])
    family('bulk_token_budget', 'gauge', 'AIMD-controlled padded-token budget of one bulk micro-batch.',
           [('', bulk_token_budget)])
    family('bulk_effective_token_budget', 'gauge', 'Bulk budget after trimming to the micro-batch time target.',
           [('', bulk_effective_budget)])
    family('gpu_busy_ratio', 'gauge', 'Share of the last minute the GPU executed slices, by lane.',
           [(f'{{lane="{lane.name}"}}', busy[lane]) for lane in Lane])
    family('l2_backpressure_429_total', 'counter', 'Bulk requests refused with HTTP 429.',
           [('', backpressure_429_total)])
    return '\n'.join(lines) + '\n'


METRICS_CONTENT_TYPE = b'text/plain; version=0.0.4; charset=utf-8'
COMPACT_SEPARATORS = (',', ':')


# --------------------------------------------------------------------------- /v1/classify

CLASSIFY_INSTRUCTION = ('Given an alert description and a news article, judge whether the article '
                        'matches what the alert describes')
ROLE_ORDERS = ('canonical', 'article_first')
MAX_CLASSIFY_BODY = 1024 * 1024
MAX_ARTICLE_BYTES = 16 * 1024
MAX_ALERT_BYTES = 2048
MAX_ALERTS = 64
MAX_CALIBRATION = 1e6
_CLASSIFY_KEYS = frozenset({'article', 'alerts', 'instruction', 'role_order',
                            'calibration_a', 'calibration_b'})


@dataclasses.dataclass(frozen=True)
class ClassifyRequest:
    article: str
    alerts: list
    instruction: str | None
    role_order: str
    calibration_a: float
    calibration_b: float


def _calibration_value(body, name):
    value = body[name]
    if (type(value) not in (int, float) or not math.isfinite(value) or abs(value) > MAX_CALIBRATION):
        raise InvalidRequest(name)
    return float(value)


def parse_classify_request(body):
    """Validate one article against 1..MAX_ALERTS alert descriptions."""
    if not isinstance(body, dict) or not _CLASSIFY_KEYS >= set(body):
        raise InvalidRequest()
    try:
        article = rr.checked_text(body.get('article'), MAX_ARTICLE_BYTES, 'article')
        alerts = body.get('alerts')
        if not isinstance(alerts, list) or not 1 <= len(alerts) <= MAX_ALERTS:
            raise InvalidRequest('alerts')
        for alert in alerts:
            rr.checked_text(alert, MAX_ALERT_BYTES, 'alerts')
        instruction = body.get('instruction')
        if instruction is not None:
            rr.checked_text(instruction, rr.MAX_INSTRUCTION_BYTES, 'instruction')
    except rr.InvalidRequest as exc:
        raise InvalidRequest(exc.args[0] if exc.args else None) from None
    role_order = body.get('role_order', 'canonical')
    if not isinstance(role_order, str) or role_order not in ROLE_ORDERS:
        raise InvalidRequest('role_order')
    if ('calibration_a' in body) != ('calibration_b' in body):
        raise InvalidRequest('calibration_b' if 'calibration_a' in body else 'calibration_a')
    a, b = 1.0, 0.0  # identity Platt: the plain sigmoid of the raw margin
    if 'calibration_a' in body:
        a = _calibration_value(body, 'calibration_a')
        b = _calibration_value(body, 'calibration_b')
        if a <= 0:
            raise InvalidRequest('calibration_a')  # a non-positive slope would invert the ranking
    return ClassifyRequest(article, alerts, instruction, role_order, a, b)


def classify_pairs(request):
    """`(query, document)` pairs for the reranker prompt, in alert order.

    `canonical` is the model's own orientation (the alert is the query, the article the document)
    so the long article follows each alert. `article_first` makes the article the query: every
    pair then starts with the same instruction and article, a long shared token prefix whose
    KV cache the scorer computes once for all alerts.
    """
    if request.role_order == 'article_first':
        return [(request.article, alert) for alert in request.alerts]
    return [(alert, request.article) for alert in request.alerts]


def fit_elastic_text(text, build_prompts, count_tokens, encode, decode, max_tokens):
    """Longest right-truncated prefix of `text` whose every prompt fits `max_tokens`, else None.

    `build_prompts(candidate)` returns the full prompts (one per alert) with `candidate` in the
    elastic slot, `count_tokens(prompts)` their token counts, `encode`/`decode` map the text to
    token ids and back. Text that already fits is returned unchanged, so a short article scores
    exactly as before. None means the instruction and an alert alone overflow the window.
    """
    over = max(count_tokens(build_prompts(text))) - max_tokens
    if over <= 0:
        return text
    ids = encode(text)
    keep = len(ids) - over
    while keep > 0:
        candidate = decode(ids[:keep])
        over = max(count_tokens(build_prompts(candidate))) - max_tokens
        if over <= 0:
            return candidate
        keep -= over  # re-tokenizing the cut text can differ by a token or two at the seam
    return '' if max(count_tokens(build_prompts(''))) <= max_tokens else None


def chunk_alerts(count, size):
    return [list(range(start, min(start + size, count))) for start in range(0, count, size)]


def platt(margin, a, b):
    """Calibrated probability sigmoid(a * margin + b), in [0, 1]."""
    return rr.sigmoid(a * margin + b)


def classify_response(margins, request, model):
    if len(margins) != len(request.alerts) or any(
            type(m) not in (int, float) or not math.isfinite(m) for m in margins):
        raise RuntimeError('invalid classification margins')
    return {'object': 'list', 'model': model, 'role_order': request.role_order,
            'data': [{'object': 'classification', 'index': index,
                      'score': platt(margin, request.calibration_a, request.calibration_b),
                      'raw_margin': margin}
                     for index, margin in enumerate(margins)]}


# --------------------------------------------------------------------------- image preparation

MAX_IMAGE_PIXELS = 40_000_000
EXIF_ORIENTATION_TAG = 274
_EXIF_TRANSPOSED_ORIENTATIONS = frozenset(range(2, 9))  # 1 (or no tag) is already upright


def needs_exif_transpose(image):
    """True only when the EXIF orientation tag asks for a flip or rotation."""
    return image.getexif().get(EXIF_ORIENTATION_TAG, 1) in _EXIF_TRANSPOSED_ORIENTATIONS


def _open_rgb_image(image_bytes):
    """Decode an image once with bomb/size guards, conditional EXIF orient and RGB conversion."""
    from PIL import Image, ImageOps

    Image.MAX_IMAGE_PIXELS = MAX_IMAGE_PIXELS
    bomb_error = getattr(Image, 'DecompressionBombError', ValueError)
    try:
        with Image.open(io.BytesIO(image_bytes)) as opened:
            width, height = opened.size
            if width < 1 or height < 1 or width * height > MAX_IMAGE_PIXELS:
                raise emb.InvalidRequest('input')
            # exif_transpose copies the whole image even when nothing turns; skip it when upright.
            oriented = ImageOps.exif_transpose(opened) if needs_exif_transpose(opened) else opened
            try:
                return oriented.convert('RGB')
            finally:
                if oriented is not opened:
                    oriented.close()
    except emb.InvalidRequest:
        raise
    except (ValueError, OSError, SyntaxError, bomb_error):
        raise emb.InvalidRequest('input') from None


def prepare_image(image_bytes, max_edge=emb.DEFAULT_IMAGE_MAX_EDGE):
    """GPU-side helper: decode, EXIF-orient, convert to RGB and downscale to <= max_edge."""
    from PIL import Image

    if type(max_edge) is not int or not emb.MIN_IMAGE_MAX_EDGE <= max_edge <= emb.MAX_IMAGE_MAX_EDGE:
        raise emb.InvalidRequest('input')
    rgb = _open_rgb_image(image_bytes)
    width, height = rgb.size
    if max(width, height) > max_edge:
        if width >= height:
            new_size = (max_edge, max(1, round(height * max_edge / width)))
        else:
            new_size = (max(1, round(width * max_edge / height)), max_edge)
        try:
            return rgb.resize(new_size, Image.Resampling.BICUBIC)
        except (ValueError, OSError, SyntaxError):
            raise emb.InvalidRequest('input') from None
        finally:
            rgb.close()
    return rgb


# --------------------------------------------------------------------------- multimodal rerank (opt-in)

# POST /v1/rerank-multimodal scores (query, photo [+ caption]) pairs with Qwen/Qwen3-VL-Reranker-2B,
# co-located in the same container and CUDA context as the embedder and the text reranker. It is
# disabled (HTTP 503, nothing loaded) unless MM_RERANKER_MODEL names a pinned model at deploy time.
MM_RERANK_ROUTE = '/v1/rerank-multimodal'
MM_MAX_BODY = 10 * 1024 * 1024  # 32 x 256 KiB x 4/3 base64 + text
MM_MAX_DOCUMENTS = 32
MM_MAX_QUERY_BYTES = 2048
MM_MAX_INSTRUCTION_BYTES = 2048
MM_MAX_TEXT_BYTES = 8 * 1024
MM_MAX_IMAGE_BYTES = 256 * 1024  # decoded; the engine's thumbnail bound
MM_DEFAULT_IMAGE_EDGE = 512  # the engine's thumbnail edge
MM_MIN_IMAGE_EDGE = 256
MM_MAX_IMAGE_EDGE = 1024
MM_IMAGE_MEDIA_TYPES = frozenset({'image/jpeg', 'image/png', 'image/webp'})
MM_GRID = 32  # Qwen3-VL patch (16) x spatial merge (2): one visual token per 32 x 32 pixels
MM_MAX_BATCH_TOKENS = 12288
MM_MAX_BATCH_SIZE = 32
MM_TEXT_TOKEN_ESTIMATE_BASE = 64  # system + instruction + markers, before the query and document text
# Token ids of "yes" / "no" in the Qwen3-VL tokenizer (1_LogitScore/config.json of the model).
MM_YES_TOKEN_ID = 9693
MM_NO_TOKEN_ID = 2152
# Prompt protocol of the Qwen3-VL-Reranker model card (scripts/qwen3_vl_reranker.py).
MM_SYSTEM = ('Judge whether the Document meets the requirements based on the Query and the Instruct '
             'provided. Note that the answer can only be "yes" or "no".')
MM_INSTRUCTION = ('Given a news photo search query, judge whether the photo (its visual content and, '
                  'when present, its caption and metadata) directly illustrates the query')
# Wire compatibility: unknown keys (at the top level, in a document, an image or an aspect) are ignored,
# so a newer plugin can send fields this server does not know yet; a known key with a malformed value is
# still a 400. Score-changing modes are per-request opt-ins and are echoed in the response, so a plugin
# can tell which score distribution it got (see mm_response_ranks).
MM_MAX_BUDGET_MS = 60_000

# Aspect verification outcome, echoed as `aspect_status` when the request sets `aspect_verify: true`.
MM_ASPECT_VERIFIED = 'verified'  # pass 2 ran: the margins are the aspect-combined ones
MM_ASPECT_DISABLED = 'disabled'  # the server does not allow it (MM_ASPECT_VERIFY off): pass-1 margins
MM_ASPECT_NO_ENTITY = 'no_entity'  # the request has no entity aspect: pass-1 margins
MM_ASPECT_SKIPPED_BUDGET = 'skipped_budget'  # too little of `budget_ms` left for pass 2: pass-1 margins
MM_ASPECT_FAILED = 'failed'  # pass 2 failed (overload, GPU error, input too long): pass-1 margins

# Aspect-decomposed entity verification: a per-request opt-in (`aspect_verify: true`) that the server
# allows only with MM_ASPECT_VERIFY=on. An `<entity> <descriptor>` query ("<person> portrait") carries
# `aspects: [{text, role: entity|descriptor}]`. Pass 1 is unchanged. Pass 2 rescores the pass-1 top
# MM_ASPECT_TOP_K with the entity span(s) as the query, an identity-strict instruction and a larger image
# edge, and each margin becomes m - lambda * softplus(theta - m_entity). A photo that matches only the
# descriptor then sinks. Not requested (the default) costs nothing and returns the pass-1 margins unchanged.
MM_MAX_ASPECTS = 8
MM_MAX_ASPECT_ENTITIES = 2
MM_MAX_ASPECT_TEXT_BYTES = 256
MM_ASPECT_ROLES = frozenset({'entity', 'descriptor'})
_MM_ASPECT_KEYS = frozenset({'text', 'role'})
MM_ASPECT_DEFAULT_TOP_K = 8
MM_ASPECT_DEFAULT_IMAGE_EDGE = 640  # <= 400 visual tokens per photo
MM_ASPECT_INSTRUCTION = ('Judge whether the specific person or named entity in the query is shown in this photo. '
                         'Use the caption and metadata, especially any listed depicted persons, to identify who is '
                         'shown; a person only mentioned in the caption but not shown does not count.')
_IMAGE_MAGIC = ((b'\xff\xd8\xff', 'image/jpeg'), (b'\x89PNG\r\n\x1a\n', 'image/png'))


def validate_mm_image_max_edge(value):
    """Validate the multimodal reranker default/per-request max image edge."""
    if type(value) is not int or not MM_MIN_IMAGE_EDGE <= value <= MM_MAX_IMAGE_EDGE:
        raise ValueError(
            f'MM_IMAGE_MAX_EDGE must be an integer between {MM_MIN_IMAGE_EDGE} and {MM_MAX_IMAGE_EDGE}')
    return value


def mm_image_max_edge_from_env(env=None):
    """Read and validate `MM_IMAGE_MAX_EDGE` (default `MM_DEFAULT_IMAGE_EDGE` = 512)."""
    raw = (os.environ if env is None else env).get('MM_IMAGE_MAX_EDGE')
    if raw is None:
        return MM_DEFAULT_IMAGE_EDGE
    if not isinstance(raw, str) or not raw.strip():
        raise ValueError('MM_IMAGE_MAX_EDGE must be a non-empty integer')
    try:
        parsed = int(raw.strip())
    except ValueError:
        raise ValueError('MM_IMAGE_MAX_EDGE must be an integer') from None
    return validate_mm_image_max_edge(parsed)


def _env_switch(env, name):
    raw = env.get(name)
    value = 'off' if raw is None else raw.strip().lower() if isinstance(raw, str) else None
    if value not in ('on', 'off'):
        raise ValueError(f'{name} must be on or off')
    return value == 'on'


def mm_weak_caption_image_only_from_env(env=None):
    """Read `MM_WEAK_CAPTION_IMAGE_ONLY` (on / off, default off): whether the server allows the mode.

    The mode itself is a per-request opt-in (`weak_caption_image_only: true`). When requested and
    allowed, a document that has an image and is flagged `weak_caption` (a short caption that says
    nothing about the query) is scored on its image alone, and reported in `image_only` mode: a generic
    caption anchors even a VLM on its text. Otherwise the flag is accepted and ignored.
    """
    return _env_switch(os.environ if env is None else env, 'MM_WEAK_CAPTION_IMAGE_ONLY')


@dataclasses.dataclass(frozen=True)
class MultimodalAspectConfig:
    """Aspect-decomposed entity verification knobs (MM_ASPECT_*). `verify` is the ceiling: with it off
    (the default) a request's `aspect_verify` opt-in is refused, and echoed as `disabled`."""
    verify: bool = False
    top_k: int = MM_ASPECT_DEFAULT_TOP_K
    instruction: str = MM_ASPECT_INSTRUCTION
    image_edge: int = MM_ASPECT_DEFAULT_IMAGE_EDGE
    lam: float = 1.0
    theta: float = 0.0


def mm_aspect_config_from_env(env=None):
    """Read and validate MM_ASPECT_VERIFY (on / off, default off), MM_ASPECT_TOP_K (1-32, default 8),
    MM_ASPECT_INSTRUCTION, MM_ASPECT_IMAGE_EDGE (256-1024, default 640), MM_ASPECT_LAMBDA (>= 0, default 1)
    and MM_ASPECT_THETA (default 0)."""
    env = os.environ if env is None else env

    def number(name, cast, default, valid, bounds):
        raw = env.get(name)
        if raw is None:
            return default
        try:
            value = cast(raw.strip())
        except (AttributeError, ValueError):
            raise ValueError(f'{name} must be {bounds}') from None
        if not valid(value):
            raise ValueError(f'{name} must be {bounds}')
        return value

    instruction = env.get('MM_ASPECT_INSTRUCTION', MM_ASPECT_INSTRUCTION)
    try:
        instruction = rr.checked_text(instruction, MM_MAX_INSTRUCTION_BYTES, 'MM_ASPECT_INSTRUCTION')
    except rr.InvalidRequest:
        raise ValueError(f'MM_ASPECT_INSTRUCTION must be non-blank text of at most {MM_MAX_INSTRUCTION_BYTES} '
                         'bytes') from None
    return MultimodalAspectConfig(
        verify=_env_switch(env, 'MM_ASPECT_VERIFY'),
        top_k=number('MM_ASPECT_TOP_K', int, MM_ASPECT_DEFAULT_TOP_K,
                     lambda v: 1 <= v <= MM_MAX_DOCUMENTS, f'an integer between 1 and {MM_MAX_DOCUMENTS}'),
        instruction=instruction,
        image_edge=number('MM_ASPECT_IMAGE_EDGE', int, MM_ASPECT_DEFAULT_IMAGE_EDGE,
                          lambda v: MM_MIN_IMAGE_EDGE <= v <= MM_MAX_IMAGE_EDGE,
                          f'an integer between {MM_MIN_IMAGE_EDGE} and {MM_MAX_IMAGE_EDGE}'),
        lam=number('MM_ASPECT_LAMBDA', float, 1.0, lambda v: math.isfinite(v) and v >= 0,
                   'a finite number >= 0'),
        theta=number('MM_ASPECT_THETA', float, 0.0, math.isfinite, 'a finite number'),
    )


# Validated at import, so a bad MM_ASPECT_* value fails the container at startup rather than every
# request of every route (the frontend is built lazily on the first one).
MM_ASPECT_CONFIG = mm_aspect_config_from_env()


@dataclasses.dataclass(frozen=True)
class MultimodalDocument:
    text: str | None
    image: bytes | None  # encoded JPEG / PNG / WebP, <= MM_MAX_IMAGE_BYTES
    image_only: bool = False  # its weak caption was dropped (weak_caption_image_only requested and allowed)


@dataclasses.dataclass(frozen=True)
class MultimodalRerankRequest:
    query: str
    instruction: str | None
    documents: tuple
    max_image_edge: int = MM_DEFAULT_IMAGE_EDGE
    raw_score: bool = False
    aspects: tuple = ()  # ((text, 'entity' | 'descriptor'), ...) in query order
    aspect_verify: bool = False  # per-request opt-in to aspect verification (echoed in the response)
    weak_caption_image_only: bool = False  # per-request opt-in to image-only weak captions (echoed per doc)
    budget_ms: int | None = None  # time the GPU container may spend; pass 2 is skipped when it runs short


class MultimodalMargins(list):
    """Margins of a multimodal rerank (a plain list to every caller) plus the aspect verification outcome.

    `aspect_status` is one of the MM_ASPECT_* outcomes when the request set `aspect_verify`, else None.
    A list subclass, so it crosses the Modal boundary and compares equal to the bare margins.
    """

    def __init__(self, margins=(), aspect_status=None):
        super().__init__(margins)
        self.aspect_status = aspect_status


@dataclasses.dataclass(frozen=True)
class MultimodalScoreRequest:
    """One multimodal scoring slice: decoded, grid-snapped images (or None) per document."""
    query: str
    instruction: str
    documents: tuple  # (text or None, PIL image or None) per document, in request order
    prepared: object = dataclasses.field(default=None, repr=False, compare=False)


def _mm_text(value, limit, param, *, required):
    if value is None and not required:
        return None
    try:
        return rr.checked_text(value, limit, param)
    except rr.InvalidRequest:
        raise InvalidRequest(param) from None


def sniff_image_type(data):
    for magic, media_type in _IMAGE_MAGIC:
        if data.startswith(magic):
            return media_type
    if len(data) >= 12 and data[:4] == b'RIFF' and data[8:12] == b'WEBP':
        return 'image/webp'
    return None


def _mm_image(value):
    if isinstance(value, dict):
        if 'data' not in value:
            raise InvalidRequest('documents')
        media_type = value.get('media_type')
        if media_type is not None and media_type not in MM_IMAGE_MEDIA_TYPES:
            raise InvalidRequest('documents')
        value = value['data']
    else:
        media_type = None
    if not isinstance(value, str) or not value or len(value) > 4 * (MM_MAX_IMAGE_BYTES // 3 + 1):
        raise InvalidRequest('documents')
    try:
        data = base64.b64decode(value, validate=True)
    except (ValueError, TypeError):
        raise InvalidRequest('documents') from None
    sniffed = sniff_image_type(data)
    if not data or len(data) > MM_MAX_IMAGE_BYTES or sniffed is None or media_type not in (None, sniffed):
        raise InvalidRequest('documents')
    return data


def _mm_aspects(value):
    """Validate `aspects`: 1-8 `{text, role}` objects, at most two of them entities."""
    if not isinstance(value, list) or not 1 <= len(value) <= MM_MAX_ASPECTS:
        raise InvalidRequest('aspects')
    aspects = []
    for aspect in value:
        if not isinstance(aspect, dict) or not _MM_ASPECT_KEYS <= set(aspect):
            raise InvalidRequest('aspects')
        role = aspect['role']
        if not isinstance(role, str) or role not in MM_ASPECT_ROLES:
            raise InvalidRequest('aspects')
        aspects.append((_mm_text(aspect['text'], MM_MAX_ASPECT_TEXT_BYTES, 'aspects', required=True), role))
    if sum(role == 'entity' for _, role in aspects) > MM_MAX_ASPECT_ENTITIES:
        raise InvalidRequest('aspects')
    return tuple(aspects)


def mm_entity_query(aspects):
    """The pass-2 query: the entity spans in query order, or None when there is none."""
    entities = [text.strip() for text, role in aspects if role == 'entity']
    return ' '.join(entities) if entities else None


def _mm_bool(body, name):
    value = body.get(name, False)
    if type(value) is not bool:
        raise InvalidRequest(name)
    return value


def parse_multimodal_rerank_request(body, *, default_max_image_edge=None, weak_caption_image_only=None):
    """Validate a /v1/rerank-multimodal body on CPU, before any GPU dispatch.

    Unknown keys are ignored (a newer plugin may send fields this server does not know); known keys
    with malformed values are rejected. `weak_caption_image_only` (default: MM_WEAK_CAPTION_IMAGE_ONLY)
    is the server ceiling: only a request that also sets `weak_caption_image_only: true` has each
    document with an image and `weak_caption: true` keep only its image, so it is scored, and reported,
    in `image_only` mode.
    """
    if not isinstance(body, dict):
        raise InvalidRequest()
    allowed = (mm_weak_caption_image_only_from_env() if weak_caption_image_only is None
               else bool(weak_caption_image_only))
    requested = _mm_bool(body, 'weak_caption_image_only')
    aspect_verify = _mm_bool(body, 'aspect_verify')
    budget_ms = body.get('budget_ms')
    if 'budget_ms' in body and (type(budget_ms) is not int or not 1 <= budget_ms <= MM_MAX_BUDGET_MS):
        raise InvalidRequest('budget_ms')
    image_only = requested and allowed
    query = _mm_text(body.get('query'), MM_MAX_QUERY_BYTES, 'query', required=True)
    instruction = _mm_text(body.get('instruction'), MM_MAX_INSTRUCTION_BYTES, 'instruction', required=False)
    documents = body.get('documents')
    if not isinstance(documents, list) or not 1 <= len(documents) <= MM_MAX_DOCUMENTS:
        raise InvalidRequest('documents')
    parsed = []
    for document in documents:
        if not isinstance(document, dict):
            raise InvalidRequest('documents')
        if 'image' in document and 'image_base64' in document:
            raise InvalidRequest('documents')
        text = _mm_text(document.get('text'), MM_MAX_TEXT_BYTES, 'documents', required=False)
        raw_image = document.get('image', document.get('image_base64'))
        image = None if raw_image is None else _mm_image(raw_image)
        if text is None and image is None:
            raise InvalidRequest('documents')
        weak_caption = document.get('weak_caption', False)
        if type(weak_caption) is not bool:
            raise InvalidRequest('documents')
        dropped = weak_caption and image_only and image is not None and text is not None
        parsed.append(MultimodalDocument(None, image, image_only=True) if dropped
                      else MultimodalDocument(text, image))
    fallback_edge = (mm_image_max_edge_from_env() if default_max_image_edge is None
                     else validate_mm_image_max_edge(default_max_image_edge))
    edge = body.get('max_image_edge', fallback_edge)
    if type(edge) is not int or not MM_MIN_IMAGE_EDGE <= edge <= MM_MAX_IMAGE_EDGE:
        raise InvalidRequest('max_image_edge')
    raw_score = body.get('raw_score', False)
    if type(raw_score) is not bool:
        raise InvalidRequest('raw_score')
    aspects = _mm_aspects(body['aspects']) if 'aspects' in body else ()
    return MultimodalRerankRequest(query, instruction, tuple(parsed), edge, raw_score, aspects,
                                   aspect_verify, requested, budget_ms)


def mm_messages(instruction, query, text, has_image):
    """Chat messages of one (query, document) pair, exactly as the model card's reranker builds them.

    User content: '<Instruct>: ' + instruction, '<Query>:', the query, '\n<Document>:', then the image
    placeholder (when the document has one) and the document text; 'NULL' for an empty document.
    """
    content = [{'type': 'text', 'text': '<Instruct>: ' + (instruction or MM_INSTRUCTION)},
               {'type': 'text', 'text': '<Query>:'}, {'type': 'text', 'text': query},
               {'type': 'text', 'text': '\n<Document>:'}]
    if has_image:
        content.append({'type': 'image'})
    if text:
        content.append({'type': 'text', 'text': text})
    if not has_image and not text:
        content.append({'type': 'text', 'text': 'NULL'})
    return [{'role': 'system', 'content': [{'type': 'text', 'text': MM_SYSTEM}]},
            {'role': 'user', 'content': content}]


def smart_resize(height, width, factor=MM_GRID, min_pixels=4 * MM_GRID * MM_GRID,
                 max_pixels=MM_DEFAULT_IMAGE_EDGE * MM_DEFAULT_IMAGE_EDGE):
    """Qwen-VL resize rule: both sides multiples of `factor`, area within [min_pixels, max_pixels].

    The area bound is strict. Clamping the short side of an extreme strip up to `factor` (a 2 x 100000
    photo) would otherwise leave the long side scaled for the original area and grow the image far
    past the budget (3,577 visual tokens at max_pixels 512^2). The long side is then cut to fit.
    """
    hb, wb = max(factor, round(height / factor) * factor), max(factor, round(width / factor) * factor)
    if hb * wb > max_pixels:
        beta = math.sqrt(height * width / max_pixels)
        hb = max(factor, math.floor(height / beta / factor) * factor)
        wb = max(factor, math.floor(width / beta / factor) * factor)
    elif hb * wb < min_pixels:
        beta = math.sqrt(min_pixels / (height * width))
        hb, wb = math.ceil(height * beta / factor) * factor, math.ceil(width * beta / factor) * factor
    if hb * wb > max_pixels:
        if wb >= hb:
            wb = max(factor, max_pixels // hb // factor * factor)
        else:
            hb = max(factor, max_pixels // wb // factor * factor)
    return hb, wb


def visual_tokens(image):
    return (image.height // MM_GRID) * (image.width // MM_GRID)


def prepare_mm_image(image_bytes, max_edge=None):
    """Decode once with `prepare_image`'s guards, then single-pass snap to the Qwen grid (<= max_edge^2 pixels).

    The processor is then called with do_resize=False, so the visual-token budget is deterministic:
    at most (max_edge / 32)^2 tokens per photo (256 at the default 512).
    """
    from PIL import Image

    edge = mm_image_max_edge_from_env() if max_edge is None else max_edge
    if type(edge) is not int or not MM_MIN_IMAGE_EDGE <= edge <= MM_MAX_IMAGE_EDGE:
        raise emb.InvalidRequest('input')
    rgb = _open_rgb_image(image_bytes)
    height, width = smart_resize(rgb.height, rgb.width, max_pixels=edge * edge)
    if (height, width) == (rgb.height, rgb.width):
        return rgb
    try:
        return rgb.resize((width, height), Image.Resampling.BICUBIC)
    except (ValueError, OSError, SyntaxError):
        raise emb.InvalidRequest('input') from None
    finally:
        rgb.close()


def mm_shared_text_prefix_len(sequences, stop_token_ids=(), *, min_suffix_len=1, token_type_sequences=None):
    """Longest shared pure-text token prefix across multimodal sequences.

    Stops strictly before any vision/image/video token id in `stop_token_ids` and before any
    non-zero entry in `token_type_sequences` (`mm_token_type_ids`), so identical-resolution
    photos never share image placeholder tokens in the KV prefix cache.
    """
    prefix_len = rr.shared_token_prefix_len(sequences, min_suffix_len=min_suffix_len)
    if prefix_len <= 0:
        return 0
    stop = frozenset(token_id for token_id in stop_token_ids if token_id is not None)
    if stop:
        first = sequences[0]
        for index in range(prefix_len):
            if first[index] in stop:
                prefix_len = index
                break
    if prefix_len > 0 and token_type_sequences is not None:
        if len(token_type_sequences) != len(sequences):
            return 0
        for types in token_type_sequences:
            if len(types) < prefix_len:
                return 0
            for index in range(prefix_len):
                if types[index] != 0:
                    prefix_len = index
                    break
            if prefix_len <= 0:
                break
    return prefix_len


def left_padded_suffix_gather_indices(masks, prefix_len):
    """Column indices that strip `prefix_len` shared prefix tokens per left-padded row, or None.

    Returns `(pad_lengths, gather_indices)` where each row of `gather_indices` has length
    `seq_len - prefix_len` and preserves leading pad columns on the left. Returns `None` if any
    row is not strictly left-padded or has fewer than `prefix_len + 1` real tokens.
    """
    if prefix_len <= 0 or not masks:
        return None
    seq_len = len(masks[0])
    new_len = seq_len - prefix_len
    if new_len < 1:
        return None
    pad_lengths = []
    gather = []
    for mask in masks:
        if len(mask) != seq_len:
            return None
        try:
            pad_len = mask.index(1)
        except ValueError:
            return None
        real_len = seq_len - pad_len
        if real_len <= prefix_len or any(m != 0 for m in mask[:pad_len]) or any(m != 1 for m in mask[pad_len:]):
            return None
        pad_lengths.append(pad_len)
        gather.append([c if c < pad_len else c + prefix_len for c in range(new_len)])
    return pad_lengths, gather


def mm_estimate_tokens(text, image):
    """Upper-bound-ish token estimate of one pair, used only to plan padded batches."""
    tokens = MM_TEXT_TOKEN_ESTIMATE_BASE + (estimate_tokens_by_bytes([text])[0] if text else 1)
    return tokens + (visual_tokens(image) if image is not None else 0)


def check_mm_label_ids(yes_id, no_id):
    """The yes/no ids the scorer reads must be the model's; a mismatch would rank silently wrong."""
    if (yes_id, no_id) != (MM_YES_TOKEN_ID, MM_NO_TOKEN_ID):
        raise ValueError('multimodal reranker yes/no token ids do not match the pinned model')


def check_mm_logit_score_config(config):
    """Assert 1_LogitScore/config.json scores logit(yes) - logit(no) with the pinned ids, when it names them."""
    if not isinstance(config, dict):
        raise ValueError('unexpected 1_LogitScore config')
    true_id = config.get('true_token_id', MM_YES_TOKEN_ID)
    false_id = config.get('false_token_id', MM_NO_TOKEN_ID)
    if (true_id, false_id) != (MM_YES_TOKEN_ID, MM_NO_TOKEN_ID):
        raise ValueError('multimodal reranker 1_LogitScore ids do not match the pinned model')


def mm_margins(rows, count):
    """`[[no, yes], ...]` last-position logits -> finite yes-minus-no margins, one per pair."""
    if len(rows) != count:
        raise RuntimeError('unexpected multimodal logits shape')
    margins = [rr.logit_margin(row) for row in rows]
    if any(len(row) != 2 or not math.isfinite(margin) for row, margin in zip(rows, margins)):
        raise RuntimeError('non-finite multimodal margins')
    return margins


def softplus(x):
    """Numerically stable log(1 + e^x)."""
    return max(x, 0.0) + math.log1p(math.exp(-abs(x)))


def mm_aspect_top_indices(margins, top_k):
    """Indices of the `top_k` highest pass-1 margins, best first; ties keep request order."""
    return sorted(range(len(margins)), key=lambda index: (-margins[index], index))[:top_k]


def mm_aspect_margins(margins, verified, entity_margins, lam, theta):
    """Combine pass-1 margins with the entity margins of the `verified` documents (a soft minimum).

    A verified document's margin becomes `m - lam * softplus(theta - m_entity)`: a photo that clearly
    shows the entity loses almost nothing, one that does not loses about `lam * (theta - m_entity)`.
    Every other document gets the largest penalty of the verified set. Those documents ranked below
    every verified one in pass 1, so none of them can overtake a verified document.
    """
    if not verified or len(verified) != len(entity_margins) or len(set(verified)) != len(verified):
        raise RuntimeError('invalid aspect verification margins')
    penalties = {index: lam * softplus(theta - entity) for index, entity in zip(verified, entity_margins)}
    worst = max(penalties.values())
    return [margin - penalties.get(index, worst) for index, margin in enumerate(margins)]


def close_mm_images(request):
    for _, image in request.documents:
        if image is not None:
            try:
                image.close()
            except Exception:  # noqa: BLE001 - closing is best effort and must never fail a slice
                pass


def mm_response_ranks(margins, request, aspect_status=None):
    """Same shape and ordering as /rerank: sorted by margin in logit space, with each doc's mode.

    `mode` is `image_text`, `text`, `image` (no text was sent) or `image_only` (a weak caption that was
    dropped: only when the request opted in to `weak_caption_image_only` and the server allowed it).
    When the request set `aspect_verify`, every rank also echoes the response-level outcome:
    `aspect_verified` (pass-2 margins) and `aspect_status` (one of the MM_ASPECT_* outcomes). A request
    that opts in to neither gets exactly the pre-handshake bytes.
    """
    if len(margins) != len(request.documents) or any(
            type(margin) not in (int, float) or not math.isfinite(margin) for margin in margins):
        raise RuntimeError('invalid rerank margins')
    if request.aspect_verify and aspect_status is None:
        raise RuntimeError('missing aspect verification outcome')
    ranks = []
    for index in sorted(range(len(margins)), key=margins.__getitem__, reverse=True):
        margin = margins[index]
        document = request.documents[index]
        mode = 'image_text' if document.image is not None and document.text else (
            'image_only' if document.image_only else 'image' if document.image is not None else 'text')
        rank = {'index': index, 'score': margin if request.raw_score else rr.sigmoid(margin),
                'raw_score': margin, 'mode': mode}
        if request.aspect_verify:
            rank['aspect_verified'] = aspect_status == MM_ASPECT_VERIFIED
            rank['aspect_status'] = aspect_status
        ranks.append(rank)
    return ranks


# --------------------------------------------------------------------------- frontend and wire adapters

IMAGE_TOKEN_ESTIMATE = 256  # soft-token estimate used only to pick a bucket for image items


@dataclasses.dataclass(frozen=True)
class ScoreRequest:
    """One reranker scoring slice: `(query, document)` pairs sharing an instruction."""
    pairs: tuple
    instruction: str | None
    truncate: bool
    direction: str
    # 'query' or 'document': the pair side that is shortened (on the right, to fit the window) while
    # the instruction and the other side stay whole. None truncates the whole prompt as `direction`.
    elastic: str | None = None
    prepared: object = dataclasses.field(default=None, repr=False, compare=False)


def estimate_tokens_by_bytes(texts):
    """Fallback length estimate (about four UTF-8 bytes per token) when no tokenizer is available."""
    return [max(1, -(-len(text.encode('utf-8')) // 4)) for text in texts]


class InferenceFrontend:
    """Turn whole requests into scheduler work in the GPU container: one call per request.

    `execute` runs one `Slice` on the GPU (in the single CUDA thread) and returns one result per
    unit. Embedding vectors are float lists; a scoring result is a margin list, or None when a
    pair exceeds the model window.
    """

    def __init__(self, execute, *, estimate_tokens=estimate_tokens_by_bytes, prepare=prepare_image,
                 config=None, clock=time.monotonic, prefetch=None, prepare_mm=prepare_mm_image,
                 prepare_score=None, prepare_mm_score=None, mm_aspect=None):
        self._estimate_tokens = estimate_tokens
        self._prepare = prepare
        self._prepare_mm = prepare_mm
        self._prepare_score = prepare_score
        self._prepare_mm_score = prepare_mm_score
        self._mm_aspect = MM_ASPECT_CONFIG if mm_aspect is None else mm_aspect
        self._clock = clock
        self._scheduler = PriorityScheduler(execute, clock=clock, config=config, prefetch=prefetch)
        self._worker = None

    @property
    def scheduler(self):
        return self._scheduler

    def _ensure_worker(self):
        if self._worker is None or self._worker.done():
            self._worker = asyncio.get_running_loop().create_task(self._scheduler.run())

    async def _prepare_images(self, items):
        """Decode every image item concurrently; return the images in item order.

        If any image fails, every image that did open is closed before the first failure (in item
        order) is raised, so a bad sibling never leaks decoded pixels.
        """
        loop = asyncio.get_running_loop()
        futures = [loop.run_in_executor(None, self._prepare, item['bytes'],
                                        item.get('max_edge', emb.DEFAULT_IMAGE_MAX_EDGE))
                   for item in items if item['type'] != 'text']
        if not futures:
            return []
        try:
            # shield: on cancellation the decodes keep running and close their own results.
            results = await asyncio.gather(*(asyncio.shield(future) for future in futures),
                                           return_exceptions=True)
        except asyncio.CancelledError:
            for future in futures:
                future.add_done_callback(_close_prepared)
            raise
        errors = [result for result in results if isinstance(result, BaseException)]
        if errors:
            for result in results:
                if not isinstance(result, BaseException):
                    result.close()
            invalid = [error for error in errors if isinstance(error, (emb.InvalidRequest, InvalidRequest))]
            raise (invalid or errors)[0]
        return results

    async def embed(self, items, lane):
        """Embed `items`; their decoded images belong to the scheduler once it accepts the request.

        Before that (an invalid item or a synchronous `Overloaded`) the images are closed here.
        Afterwards they never are: a failure or cancellation of this request can arrive while
        another slice of it still runs on the GPU thread or preprocesses on the CPU thread, so the
        scheduler closes each image once no slice references it (see `_close_images`).
        """
        self._ensure_worker()
        texts = [item['text'] for item in items if 'text' in item]
        counts = iter(self._estimate_tokens(texts)) if texts else iter(())
        entries, images = [], []
        try:
            images = await self._prepare_images(items)
            prepared = iter(images)
            for item in items:
                if item['type'] == 'text':
                    entries.append(('text', item['text'], next(counts)))
                    continue
                image = next(prepared)
                if 'text' in item:
                    # `text` first keeps the prompt tokens right after <bos> (the legacy contract).
                    paired = item.get('paired_full_frame', False)
                    vision_tokens = IMAGE_TOKEN_ESTIMATE * (2 if paired else 1)
                    entries.append(('paired' if paired else 'joint', {'text': item['text'], 'image': image},
                                    next(counts) + vision_tokens))
                else:
                    entries.append(('image', image, IMAGE_TOKEN_ESTIMATE))
            future = self._scheduler.submit_embed(lane, entries)
        except BaseException:
            for image in images:
                image.close()
            raise
        return await future

    async def rerank(self, request):
        self._ensure_worker()
        score = ScoreRequest(tuple((request.query, text) for text in request.texts), request.instruction,
                             request.truncate, request.truncation_direction)
        if self._prepare_score is not None:
            score = await self._prepare_score(score)
            if score is None:
                return None
        return (await self._scheduler.submit_score(Lane.L0, [score]))[0]

    async def rerank_multimodal(self, request):
        """Score the pairs; when the request opts in (`aspect_verify`), the server allows it
        (MM_ASPECT_VERIFY on) and an entity aspect is present, verify the top ones.

        Pass 2 goes through the same decode, prepare and scheduler path as pass 1, scoring the
        pass-1 top `top_k` with the entity query, the aspect instruction and a larger
        image edge. It is best effort: when it fails for any reason, or when less of `budget_ms` is
        left than pass 1 took (the estimate of pass 2), the pass-1 margins are returned. Without the
        opt-in the result is the bare pass-1 margin list, exactly as before; with it, a
        `MultimodalMargins` whose `aspect_status` says which margins they are. None when a pass-1
        pair exceeds the model window.
        """
        started = self._clock()
        margins = await self._score_multimodal(request.query, request.instruction or MM_INSTRUCTION,
                                               request.documents, request.max_image_edge)
        if margins is None:
            return None
        if not request.aspect_verify:
            return margins
        aspect = self._mm_aspect
        entity = mm_entity_query(request.aspects)
        if not aspect.verify:
            return MultimodalMargins(margins, MM_ASPECT_DISABLED)
        if entity is None:
            return MultimodalMargins(margins, MM_ASPECT_NO_ENTITY)
        remaining = None
        if request.budget_ms is not None:
            elapsed = self._clock() - started
            remaining = request.budget_ms / 1000 - elapsed
            if remaining < elapsed:
                return MultimodalMargins(margins, MM_ASPECT_SKIPPED_BUDGET)
        verified = mm_aspect_top_indices(margins, aspect.top_k)
        timeout = asyncio.timeout(remaining)
        try:
            async with timeout:
                entity_margins = await self._score_multimodal(
                    entity, aspect.instruction, [request.documents[index] for index in verified],
                    max(request.max_image_edge, aspect.image_edge))
            if entity_margins is None:
                return MultimodalMargins(margins, MM_ASPECT_FAILED)
            combined = mm_aspect_margins(margins, verified, entity_margins, aspect.lam, aspect.theta)
        except Exception:  # noqa: BLE001 - pass 2 is best effort: the pass-1 margins still stand
            status = MM_ASPECT_SKIPPED_BUDGET if timeout.expired() else MM_ASPECT_FAILED
            return MultimodalMargins(margins, status)
        return MultimodalMargins(combined, MM_ASPECT_VERIFIED)

    async def _score_multimodal(self, query, instruction, documents, max_image_edge):
        """Decode the documents' images concurrently on CPU, then queue one L0 scoring job.

        The GPU thread runs the pairs in padded-token-bounded batches (at most 32 pairs, ~12 k tokens
        each) and closes the images once scored; an invalid image closes every decoded sibling.
        """
        self._ensure_worker()
        loop = asyncio.get_running_loop()
        at = [index for index, document in enumerate(documents) if document.image is not None]
        futures = [loop.run_in_executor(None, self._prepare_mm, documents[index].image,
                                        max_image_edge) for index in at]
        images = {}
        if futures:
            try:
                results = await asyncio.gather(*(asyncio.shield(future) for future in futures),
                                               return_exceptions=True)
            except asyncio.CancelledError:
                for future in futures:
                    future.add_done_callback(_close_prepared)
                raise
            errors = [result for result in results if isinstance(result, BaseException)]
            if errors:
                for result in results:
                    if not isinstance(result, BaseException):
                        result.close()
                invalid = [error for error in errors if isinstance(error, (emb.InvalidRequest, InvalidRequest))]
                raise (invalid or errors)[0]
            images = dict(zip(at, results))
        score = MultimodalScoreRequest(query, instruction,
                                       tuple((document.text, images.get(index))
                                             for index, document in enumerate(documents)))
        tokens = sum(mm_estimate_tokens(text, image) for text, image in score.documents)
        if self._prepare_mm_score is not None:
            prep = asyncio.ensure_future(self._prepare_mm_score(score))
            try:
                score = await asyncio.shield(prep)
            except asyncio.CancelledError:
                prep.add_done_callback(lambda fut: _consume_future_and_close_mm(fut, score))
                raise
        return (await self._scheduler.submit_score(Lane.L0, [score], tokens))[0]

    async def classify(self, request):
        self._ensure_worker()
        pairs = classify_pairs(request)
        # `article_first` pairs share one instruction + article prefix, so all alerts go in one
        # scoring job: the scorer builds that prefix's KV cache once instead of once per chunk,
        # and the suffixes (one alert each) are short. Canonical pairs are all full length, so
        # they stay in bounded chunks. The article is shortened on the right to fit the window,
        # never the instruction or the alert; a request that cannot fit still returns None.
        article_first = request.role_order == 'article_first'
        size = len(pairs) if article_first else self._scheduler.config.classify_chunk_alerts
        elastic = 'query' if article_first else 'document'
        scores = [ScoreRequest(tuple(pairs[i] for i in chunk), request.instruction or CLASSIFY_INSTRUCTION,
                               True, 'right', elastic) for chunk in chunk_alerts(len(pairs), size)]
        if self._prepare_score is not None:
            prepared_scores = []
            for score in scores:
                prepared = await self._prepare_score(score)
                if prepared is None:
                    return None
                prepared_scores.append(prepared)
            scores = prepared_scores
        results = await self._scheduler.submit_score(Lane.L1, scores)
        if any(margins is None for margins in results):
            return None
        return [margin for margins in results for margin in margins]

    async def metrics(self):
        return self._scheduler.metrics_text()

    def close(self):
        self._scheduler.close()
        if self._worker is not None:
            self._worker.cancel()


def _close_prepared(future):
    """Done callback: close an image whose request was cancelled while it was decoding."""
    if not future.cancelled() and future.exception() is None:
        future.result().close()


def _consume_future_and_close_mm(future, score):
    """Done callback: mark any prep failure retrieved and close any images not yet closed."""
    if future.cancelled():
        close_mm_images(score)
    elif future.exception() is None:
        close_mm_images(future.result())


async def to_wire(call):
    """Convert expected failures to plain dicts so they cross the Modal boundary unchanged."""
    try:
        return await call
    except Overloaded as exc:
        return {'overloaded': exc.retry_after}
    except emb.InvalidRequest as exc:
        return {'invalid': exc.param}


def from_wire(value):
    if isinstance(value, dict) and 'overloaded' in value:
        raise Overloaded(value['overloaded'])
    if isinstance(value, dict) and 'invalid' in value:
        raise emb.InvalidRequest(value['invalid'])
    return value


class ModalBackend:
    """CPU-gateway adapter: exactly one GPU-class input per admitted HTTP request."""

    def __init__(self, inference, *, bulk_rpc_limit=SchedulerConfig.bulk_rpc_limit,
                 routing_region=None, spawn_invalid_error=()):
        self._inference = inference
        self._bulk_rpc_limit = bulk_rpc_limit
        self._bulk_in_flight = 0
        self._use_remote = bool(routing_region)
        self._spawn_invalid_error = spawn_invalid_error

    async def _call_gpu(self, method, *args):
        if self._use_remote:
            return from_wire(await method.remote.aio(*args))

        def consume_submission_error(done):
            if not done.cancelled():
                done.exception()

        submission = asyncio.create_task(method.spawn.aio(*args))
        try:
            try:
                call = await asyncio.shield(submission)
            except self._spawn_invalid_error as exc:
                # Modal rejects spawn before admitting the input on regional input planes.
                if 'Calling .spawn() on functions deployed to an input plane' not in str(exc):
                    raise
                self._use_remote = True
            else:
                return from_wire(await call.get.aio())
        except asyncio.CancelledError:
            # Even cancellation during submission needs the handle to cancel the remote input.
            # Bound cleanup so an unavailable RPC cannot hold a bulk slot. Without a handle the
            # gateway can only stop its submission attempt; the platform input timeout is the fallback.
            try:
                with contextlib.suppress(Exception):
                    async with asyncio.timeout(2):
                        call = await asyncio.shield(submission)
                        await call.cancel.aio()
            finally:
                # Retrieve a late transport failure even after the cleanup window closes.
                submission.add_done_callback(consume_submission_error)
                submission.cancel()
            raise

        return from_wire(await method.remote.aio(*args))

    async def embed(self, items, lane):
        if lane != Lane.L2:
            return await self._call_gpu(self._inference.embed, items, lane)
        if self._bulk_in_flight >= self._bulk_rpc_limit:
            raise Overloaded(SchedulerConfig.retry_after_min_s)
        self._bulk_in_flight += 1
        try:
            return await self._call_gpu(self._inference.embed, items, lane)
        finally:
            self._bulk_in_flight -= 1

    async def rerank(self, request):
        return await self._call_gpu(self._inference.rerank, request)

    async def classify(self, request):
        return await self._call_gpu(self._inference.classify, request)

    async def rerank_multimodal(self, request):
        return await self._call_gpu(self._inference.rerank_multimodal, request)

    async def metrics(self):
        return await self._inference.metrics.remote.aio()


# --------------------------------------------------------------------------- ASGI boundary

class _ClientDisconnected(Exception):
    pass


async def _until_disconnect(call, receive):
    async def watch():
        while (await receive())['type'] != 'http.disconnect':
            pass

    request = asyncio.create_task(call)
    disconnect = asyncio.create_task(watch())
    try:
        done, _ = await asyncio.wait((request, disconnect), return_when=asyncio.FIRST_COMPLETED)
        if request in done:
            return request.result()
        disconnect.result()
        raise _ClientDisconnected
    finally:
        request.cancel()
        disconnect.cancel()
        await asyncio.gather(request, disconnect, return_exceptions=True)


def create_app(token, backend, *, embedder_revision=emb.REVISION, reranker_model, reranker_revision,
               reranker_config=None,
               mm_reranker_model=None, mm_reranker_revision=None, mm_image_max_edge=None,
               mm_weak_caption_image_only=None, paired_embeddings=False, prioritize_search=False,
               bulk_text_max_items=emb.MAX_TEXT_ITEMS, gpu=DEFAULT_GPU):
    """Authenticate, validate on CPU, then hand whole requests to `backend` in one call each.

    `backend` provides `async embed(items, lane)`, `async rerank(request)`,
    `async classify(request)` and `async metrics()`; it raises `Overloaded` when bulk is full.
    With `mm_reranker_model` set it also provides `async rerank_multimodal(request)`; otherwise
    POST /v1/rerank-multimodal answers 503 `multimodal_reranker_disabled` and every other route
    behaves exactly as without it. `mm_weak_caption_image_only` defaults to
    MM_WEAK_CAPTION_IMAGE_ONLY, read once here.
    """
    if not token or any(not '!' <= c <= '~' for c in token):
        raise ValueError('INFERENCE_API_KEY must be a nonempty printable ASCII bearer token without spaces')
    if mm_image_max_edge is not None:
        mm_image_max_edge = validate_mm_image_max_edge(mm_image_max_edge)
    if mm_weak_caption_image_only is None:
        mm_weak_caption_image_only = mm_weak_caption_image_only_from_env()
    expected = ('Bearer ' + token).encode()
    routes = {'/health': 'GET', '/metrics': 'GET', '/v1/embeddings': 'POST',
              '/rerank': 'POST', '/v1/classify': 'POST', MM_RERANK_ROUTE: 'POST'}
    if paired_embeddings:
        routes['/v1/embeddings-paired'] = 'POST'

    health_cache = {}

    def health_body():
        """Serialized /health payload, cached per value of its only module-level field.

        Every other field is bound when the app is built, so the bytes only change if
        `emb.MODEL` does; the cache key makes that case serialize fresh bytes.
        """
        key = emb.MODEL
        raw = health_cache.get(key)
        if raw is None:
            health = {'status': 'ok', 'gpu': gpu, 'embedder': {'model': key, 'revision': embedder_revision},
                      'reranker': {'model': reranker_model, 'revision': reranker_revision},
                      'modalities': ['text', 'image'], 'lanes': [lane.name for lane in Lane]}
            if mm_reranker_model is not None:
                health['mm_reranker'] = {'model': mm_reranker_model, 'revision': mm_reranker_revision}
            if paired_embeddings:
                health['paired_embeddings'] = True
            health_cache.clear()
            raw = health_cache[key] = json.dumps(health, allow_nan=False).encode()
        return raw

    async def app(scope, receive, send):
        if scope['type'] == 'lifespan':
            while True:
                message = await receive()
                if message['type'] == 'lifespan.startup':
                    await send({'type': 'lifespan.startup.complete'})
                elif message['type'] == 'lifespan.shutdown':
                    await send({'type': 'lifespan.shutdown.complete'})
                    return
        if scope['type'] != 'http':
            return

        async def respond(status, raw, content_type=b'application/json', extra=()):
            headers = [(b'content-type', content_type), (b'content-length', str(len(raw)).encode()), *extra]
            await send({'type': 'http.response.start', 'status': status, 'headers': headers})
            await send({'type': 'http.response.body', 'body': raw})

        async def reply(status, body, extra=(), compact=False):
            separators = COMPACT_SEPARATORS if compact else None
            await respond(status, json.dumps(body, allow_nan=False, separators=separators).encode(), extra=extra)

        async def error(status, code, param=None, extra=()):
            kind = 'rate_limit_error' if status == 429 else 'invalid_request_error' if status < 500 else 'server_error'
            await reply(status, {'error': {'message': code, 'type': kind, 'code': code, 'param': param}},
                        extra=extra)

        headers = scope.get('headers', [])
        authorization = [value for name, value in headers if name.lower() == b'authorization']
        if len(authorization) != 1 or not hmac.compare_digest(authorization[0], expected):
            await error(401, 'unauthorized', extra=[(b'www-authenticate', b'Bearer')])
            return
        path, method = scope['path'], scope['method']
        if path not in routes:
            await error(404, 'not_found')
            return
        if method != routes[path]:
            await error(405, 'method_not_allowed')
            return
        if path == '/health':
            await respond(200, health_body())
            return
        if path == MM_RERANK_ROUTE and mm_reranker_model is None:
            await error(503, 'multimodal_reranker_disabled')
            return
        async def unexpected_error(code, exc):
            # Dependency exception messages can contain request inputs.
            logger.error('route=%s code=%s exception=%s', path, code, type(exc).__name__)
            await error(503, code)

        if path == '/metrics':
            try:
                text = await backend.metrics()
            except Exception as exc:
                await unexpected_error('metrics_unavailable', exc)
                return
            await respond(200, text.encode(), METRICS_CONTENT_TYPE)
            return

        paired = path == '/v1/embeddings-paired'
        embedding = paired or path == '/v1/embeddings'
        limit = emb.MAX_MULTIMODAL_BODY if embedding else {
            '/rerank': rr.MAX_BODY, '/v1/classify': MAX_CLASSIFY_BODY, MM_RERANK_ROUTE: MM_MAX_BODY,
        }[path]
        try:
            raw = bytearray()
            while True:
                message = await receive()
                if message['type'] == 'http.disconnect':
                    return
                chunk = message.get('body', b'')
                if len(raw) + len(chunk) > limit:
                    raise InvalidRequest()
                raw.extend(chunk)
                if not message.get('more_body', False):
                    break
            parsed = json.loads(raw, object_pairs_hook=emb.unique_members)
            if embedding:
                items = emb.request_inputs(parsed, max_items=bulk_text_max_items)
                if paired:
                    if any(item['type'] != 'image_base64' or 'text' not in item for item in items):
                        raise InvalidRequest('input')
                    for item in items:
                        item['paired_full_frame'] = True
                encoding_format = emb.request_encoding_format(parsed)
                header = [value for name, value in headers if name.lower() == PRIORITY_HEADER]
                if len(header) > 1:
                    raise InvalidRequest('priority')
                lane = resolve_embed_lane(parsed, header[0].decode('latin-1').strip().lower() if header else None,
                                          len(items))
                # Paired vectors are only used for document ingestion. Other routes
                # need the caller's workload marker even for a single document item.
                if prioritize_search and lane is Lane.L0 and (paired or any(
                        name.lower() == WORKLOAD_HEADER and value.strip().lower() == b'ingestion'
                        for name, value in headers)):
                    lane = Lane.L2
                if len(items) > emb.MAX_TEXT_ITEMS and (lane is not Lane.L2 or
                        any(item['type'] != 'text' for item in items)):
                    raise InvalidRequest('input')
                request = items
            elif path == '/rerank':
                request = rr.parse_request(parsed)
            elif path == MM_RERANK_ROUTE:
                request = parse_multimodal_rerank_request(parsed, default_max_image_edge=mm_image_max_edge,
                                                          weak_caption_image_only=mm_weak_caption_image_only)
            else:
                request = parse_classify_request(parsed)
        except (ValueError, UnicodeError, RecursionError) as exc:
            param = getattr(exc, 'param', None)
            if param is None and isinstance(exc, rr.InvalidRequest) and exc.args:
                param = exc.args[0]
            await error(400, 'invalid_request', param)
            return

        try:
            if embedding:
                vectors = await _until_disconnect(backend.embed(request, int(lane)), receive)
                count = len(request)
                if paired:
                    if len(vectors) != count or any(len(pair) != 2 for pair in vectors):
                        raise RuntimeError('unexpected paired embedding count')
                    vectors = [vector for pair in vectors for vector in pair]
                    count *= 2
                result = emb.response_vectors(vectors, count, encoding_format)
            elif path == '/rerank':
                margins = await _until_disconnect(backend.rerank(request), receive)
                result = rr.response_ranks(margins, request) if margins is not None else None
            elif path == MM_RERANK_ROUTE:
                margins = await _until_disconnect(backend.rerank_multimodal(request), receive)
                result = (mm_response_ranks(margins, request, getattr(margins, 'aspect_status', None))
                          if margins is not None else None)
            else:
                margins = await _until_disconnect(backend.classify(request), receive)
                result = classify_response(margins, request, reranker_model) if margins is not None else None
        except _ClientDisconnected:
            return
        except Overloaded as exc:
            await error(429, 'rate_limited', extra=[(b'retry-after', str(exc.retry_after).encode())])
            return
        except emb.InvalidRequest as exc:
            await error(400, 'invalid_request', exc.param)
            return
        except Exception as exc:
            code = 'encoding_failed' if embedding else {
                '/rerank': 'reranking_failed', MM_RERANK_ROUTE: 'reranking_failed',
            }.get(path, 'classification_failed')
            await unexpected_error(code, exc)
            return
        if result is None:
            param = {'/v1/embeddings-paired': 'input', '/rerank': 'texts',
                     MM_RERANK_ROUTE: 'documents'}.get(path, 'article')
            await error(400, 'input_too_long', param)
            return
        extra = ()
        if path == '/rerank' and reranker_config is not None:
            scale = b'yes-no-margin' if request.raw_score else b'sigmoid-yes-no-margin'
            extra = ((b'x-quivr-reranker-config', reranker_config.encode('ascii')),
                     (b'x-quivr-reranker-score-scale', scale))
        # Compact JSON on the hot vector/score routes; other routes keep their byte form.
        await reply(200, result, extra=extra, compact=embedding or path == '/rerank')

    return app
