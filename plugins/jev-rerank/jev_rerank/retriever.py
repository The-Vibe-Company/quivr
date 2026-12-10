"""Re-rank core.retrieve's hybrid ranking, with pair caching and fallback."""
from __future__ import annotations

import hashlib
import logging
import os
import threading
import time
from collections import OrderedDict

from .client import Jev, MODEL, RUBRIC_VERSION, Result

TOKENIZER_SHA256 = "0b44a9d7b51c3c62626640cda0e2c2f70fdacdc25bbbd68038369d14ebdf4c39"
DEFAULT_URL = "https://api.typesafe.ai/v1/systemone"
MAX_CLIENTS = 8
log = logging.getLogger("quivr_plugin.jev_rerank")


def load_tokenizer(path: str, digest: str):
    """Read, verify by SHA-256 and configure the tokenizer; no lock is held for this I/O."""
    import tokenizers
    from tokenizers import Tokenizer
    if tokenizers.__version__ != "0.23.2":
        raise ValueError("tokenizer version")
    with open(path, "rb") as source:
        raw = source.read()
    if hashlib.sha256(raw).hexdigest() != digest:
        raise ValueError("tokenizer digest")
    tokenizer = Tokenizer.from_str(raw.decode())
    tokenizer.no_truncation()
    tokenizer.no_padding()
    return tokenizer


def cut(tokenizer, text: str, encoding, bound: int) -> str:
    """The longest prefix ending on a clean token boundary that re-encodes within bound tokens.

    Candidate cuts follow tokens whose character span does not overlap the next token's.
    The largest cut is tried first, as it nearly always fits; otherwise the cuts are
    bisected, since a longer prefix never re-encodes to fewer tokens.
    """
    offsets = encoding.offsets
    if len(offsets) <= bound:
        return text
    cuts = [retained for retained in range(1, bound + 1) if offsets[retained][0] >= offsets[retained - 1][1]]

    def fits(index: int) -> bool:
        prefix = text[:offsets[cuts[index] - 1][1]]
        return len(tokenizer.encode(prefix, add_special_tokens=False)) <= bound

    if not cuts:
        return ""
    if fits(len(cuts) - 1):
        return text[:offsets[cuts[-1] - 1][1]]
    low, high, best = 0, len(cuts) - 2, -1
    while low <= high:
        middle = (low + high) // 2
        if fits(middle):
            best, low = middle, middle + 1
        else:
            high = middle - 1
    return text[:offsets[cuts[best] - 1][1]] if best >= 0 else ""


def dedupe(candidates, limit: int) -> list:
    """Keep each candidate whose span overlaps no earlier kept span of the same record part.

    Kept spans are grouped by (record_id, version_id, part_key), so a candidate is only
    compared with its own part's kept spans, and the scan stops once limit spans are kept.
    """
    unique, kept_by_part = [], {}
    for candidate in candidates:
        if 0 <= limit <= len(unique):
            break
        kept = kept_by_part.setdefault((candidate.record_id, candidate.version_id, candidate.part_key), [])
        if any(candidate.start < end and start < candidate.end for start, end in kept):
            continue
        kept.append((candidate.start, candidate.end))
        unique.append(candidate)
    return unique[:limit]


class Retriever:
    def __init__(self) -> None:
        self.cache: OrderedDict[tuple, float] = OrderedDict()
        self.lock = threading.Lock()
        self.tokenizers = {}
        # Clients are keyed by the exact credential and endpoint, so a rotated key or
        # another endpoint never reuses a client built for different credentials.
        self.clients: OrderedDict[tuple[str, str], Jev] = OrderedDict()
        self.clients_lock = threading.Lock()

    def client(self, key: str, url: str) -> Jev:
        with self.clients_lock:
            client = self.clients.get((key, url))
            if client is None:
                client = self.clients[(key, url)] = Jev(key, url)
                evicted = [self.clients.popitem(last=False)[1] for _ in range(len(self.clients) - MAX_CLIENTS)]
            else:
                self.clients.move_to_end((key, url))
                evicted = []
        for old in evicted:
            self._close_client(old)
        return client

    def close(self) -> None:
        with self.clients_lock:
            clients = list(self.clients.values())
            self.clients.clear()
        for client in clients:
            self._close_client(client)

    @staticmethod
    def _close_client(client) -> None:
        close = getattr(client, "close", None)
        if callable(close):
            close()

    def tokenizer(self, path: str, digest: str):
        with self.lock:
            tokenizer = self.tokenizers.get((path, digest))
        if tokenizer is not None:
            return tokenizer
        loaded = load_tokenizer(path, digest)
        with self.lock:
            tokenizer = self.tokenizers.get((path, digest))
            if tokenizer is None:
                tokenizer = loaded
                self.tokenizers = {(path, digest): tokenizer}
        return tokenizer

    def trim_all(self, texts: list[str], count: str, path: str, digest: str) -> list[str]:
        if count == "full":
            return list(texts)
        tokenizer = self.tokenizer(path, digest)
        bound = int(count)
        encode_batch = getattr(tokenizer, "encode_batch", None)
        if callable(encode_batch):
            encodings = encode_batch(list(texts), add_special_tokens=False)
        else:
            encodings = [tokenizer.encode(text, add_special_tokens=False) for text in texts]
        return [cut(tokenizer, text, encoding, bound) for text, encoding in zip(texts, encodings)]

    def trim(self, text: str, count: str, path: str, digest: str) -> str:
        return self.trim_all([text], count, path, digest)[0]

    def search(self, request):
        start = time.monotonic()
        config = request.configuration
        count, trim, ranking = (str(config.get("candidate_count", 30)), str(config.get("trim_tokens", "full")), config.get("ranking", "noul"))
        if request.round == 1:
            return {"requests": [{"primitive": "profile", "profile": {
                "name": "core.retrieve/default", "mode": "hybrid", "limit": int(count)}}]}
        candidates = [candidate for served in request.served for candidate in served.candidates]
        deadline = start + min(2.0, max(0, request.budget.remaining_time_ms / 1000 - 0.01)) if request.budget else start + 2.0
        cost_limit = min(1.0, request.budget.remaining_cost_cents) if request.budget else 1.0
        unique = dedupe(candidates, int(count))
        scores, keys, passages = {}, {}, {}
        normalized = " ".join(request.query.text.split())
        digest = config.get("tokenizer_sha256", TOKENIZER_SHA256)
        namespace = (request.organization_id, MODEL, RUBRIC_VERSION, trim, digest, normalized)
        cache_hits = 0
        capacity = int(config.get("cache_entries", 4096))
        with self.lock:
            while len(self.cache) > capacity:
                self.cache.popitem(last=False)
            for position, candidate in enumerate(unique):
                key = (*namespace, candidate.segment_id)
                name = f"p{position}"
                keys[name] = key
                if key in self.cache:
                    scores[candidate.segment_id] = self.cache[key]
                    self.cache.move_to_end(key)
                    cache_hits += 1
                else:
                    passages[name] = candidate.text
        result = Result()
        key = os.environ.get("TYPESAFE_API_KEY", "").strip()
        if not key:
            result.reason = "API key not configured"
        elif passages:
            try:
                passages = dict(zip(passages, self.trim_all(list(passages.values()), trim, config.get("tokenizer_path", ""), digest)))
            except (OSError, ValueError, ImportError):
                result.reason = "tokenizer unavailable"
            if not result.reason:
                result = self.client(key, os.environ.get("TYPESAFE_API_URL", "").strip() or DEFAULT_URL).judge(
                    normalized, passages, deadline, cost_limit)
            if not result.reason:
                with self.lock:
                    for position, probability in result.scores.items():
                        scores[unique[int(position[1:])].segment_id] = probability
                        if capacity:
                            self.cache[keys[position]] = probability
                            self.cache.move_to_end(keys[position])
                    while len(self.cache) > capacity:
                        self.cache.popitem(last=False)
        log.info("Jev rerank round", extra={"event": "jev_rerank", "profile": request.profile,
                 "k": int(count), "trim": trim, "ranking": ranking, "model": result.model or MODEL,
                 "rubric": RUBRIC_VERSION, "paid_calls": result.paid_calls, "cost_cents": result.cost_cents,
                 "input_tokens": result.input_tokens, "pairs": len(unique), "cache_hits": cache_hits,
                 "estimated_tokens": result.estimated_tokens,
                 "fallback": bool(result.reason), "reason": result.reason})
        if result.reason:
            return self.answer(candidates, request.limit, {}, "re-ranker unavailable: " + result.reason, result)
        ordered = sorted(unique, key=lambda candidate: (-scores[candidate.segment_id], -candidate.score, candidate.segment_id))
        fused = None
        if ranking == "rrf":
            noul_rank = {candidate.segment_id: position + 1 for position, candidate in enumerate(ordered)}
            hybrid_rank = {candidate.segment_id: position + 1 for position, candidate in enumerate(unique)}
            fused = {candidate.segment_id: 1 / (60 + noul_rank[candidate.segment_id]) + 1 / (60 + hybrid_rank[candidate.segment_id]) for candidate in unique}
            ordered.sort(key=lambda candidate: (-fused[candidate.segment_id], -candidate.score, candidate.segment_id))
        return self.answer(ordered, request.limit, scores, f"Jev {MODEL}, rubric {RUBRIC_VERSION}, {ranking}", result, fused)

    @staticmethod
    def answer(candidates, limit, scores, explanation, usage, ranking_scores=None):
        return {"ranking": {"hits": [{"segment_id": candidate.segment_id,
                "score": (ranking_scores or scores).get(candidate.segment_id, candidate.score),
                "explanation": explanation + (f"; noul={scores[candidate.segment_id]:.6g}" if candidate.segment_id in scores else "")}
                for candidate in candidates[:limit]]},
                "usage": {"paid_calls": usage.paid_calls, "cost_cents": usage.cost_cents}}
