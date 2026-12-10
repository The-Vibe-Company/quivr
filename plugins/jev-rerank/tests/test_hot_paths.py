"""Exactness and concurrency of the retriever's deduplication, trimming and client reuse."""
from __future__ import annotations

import hashlib
import os
import random
import tempfile
import threading
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from test_retrieval import call, invocation

from quivr_plugin import Plugin
from jev_rerank import retriever as module
from jev_rerank.client import Jev, Result
from jev_rerank.retriever import MAX_CLIENTS, Retriever, dedupe

MANIFEST = Path(__file__).resolve().parents[1] / "quivr-plugin.yaml"


def quadratic_dedupe(candidates, limit):
    """The pairwise overlap rule: drop a span that overlaps any earlier kept span of its part."""
    unique = []
    for candidate in candidates:
        if any(candidate.record_id == kept.record_id and candidate.version_id == kept.version_id
               and candidate.part_key == kept.part_key and candidate.start < kept.end and kept.start < candidate.end
               for kept in unique):
            continue
        unique.append(candidate)
    return unique[:limit]


def linear_cut(tokenizer, text, bound):
    """Scan every clean token boundary downwards and keep the first prefix within bound."""
    encoding = tokenizer.encode(text, add_special_tokens=False)
    if len(encoding.offsets) <= bound:
        return text
    retained = bound
    while retained:
        end = encoding.offsets[retained - 1][1]
        if encoding.offsets[retained][0] < end:
            retained -= 1
            continue
        if len(tokenizer.encode(text[:end], add_special_tokens=False).ids) <= bound:
            return text[:end]
        retained -= 1
    return ""


def expanding_tokenizer(directory):
    """Whitespace words where a trailing X re-encodes as 300 extra tokens, so long cuts overflow."""
    from tokenizers import Regex, Tokenizer, models, normalizers, pre_tokenizers
    tokenizer = Tokenizer(models.WordLevel({"[UNK]": 0, "word": 1, "X": 2}, unk_token="[UNK]"))
    tokenizer.normalizer = normalizers.Replace(Regex("X$"), "X" + " word" * 300)
    tokenizer.pre_tokenizer = pre_tokenizers.Whitespace()
    path = Path(directory) / "tokenizer.json"
    tokenizer.save(str(path))
    return tokenizer, str(path), hashlib.sha256(path.read_bytes()).hexdigest()


class Deduplication(unittest.TestCase):
    def test_grouped_overlap_matches_pairwise_rule_and_order(self):
        rng = random.Random(34264)
        for _ in range(400):
            candidates = []
            for index in range(rng.randint(0, 60)):
                start = rng.randint(0, 40)
                # Empty and inverted spans keep the strict comparison honest.
                end = start + rng.randint(-3, 12)
                candidates.append(SimpleNamespace(segment_id=f"s{index}", record_id=rng.choice("ab"),
                                                  version_id=rng.choice("vw"), part_key=rng.choice(["body", "title"]),
                                                  start=start, end=end))
            for limit in (0, 1, 3, 20, 50):
                self.assertEqual([c.segment_id for c in dedupe(candidates, limit)],
                                 [c.segment_id for c in quadratic_dedupe(candidates, limit)])


class Trimming(unittest.TestCase):
    def test_bisected_cut_matches_linear_scan_when_long_cuts_overflow(self):
        with tempfile.TemporaryDirectory() as directory:
            tokenizer, path, digest = expanding_tokenizer(directory)
            retriever = Retriever()
            texts = [" ".join(["word"] * words + ["X"] * marks) for words, marks in
                     [(0, 300), (1, 300), (60, 300), (127, 10), (128, 10), (300, 0), (5, 0), (0, 0)]]
            texts.append(" ".join(rng_word for rng_word in random.Random(7).choices(["word", "X"], k=400)))
            for bound in (128, 256):
                trimmed = retriever.trim_all(texts, str(bound), path, digest)
                self.assertEqual(trimmed, [linear_cut(tokenizer, text, bound) for text in texts])
                self.assertEqual(trimmed, [retriever.trim(text, str(bound), path, digest) for text in texts])
                for text, prefix in zip(texts, trimmed):
                    self.assertTrue(text.startswith(prefix))
                    self.assertLessEqual(len(tokenizer.encode(prefix, add_special_tokens=False)), bound)

    def test_tokenizer_loads_outside_the_lock_and_one_verified_copy_is_kept(self):
        with tempfile.TemporaryDirectory() as directory:
            _, path, digest = expanding_tokenizer(directory)
            retriever = Retriever()
            # Both loads must be in flight together; a load under self.lock would break the barrier.
            barrier = threading.Barrier(2, timeout=5)
            real = module.load_tokenizer

            def load(*args):
                barrier.wait()
                return real(*args)

            results = []
            with patch.object(module, "load_tokenizer", side_effect=load):
                threads = [threading.Thread(target=lambda: results.append(retriever.tokenizer(path, digest)))
                           for _ in range(2)]
                for thread in threads:
                    thread.start()
                for thread in threads:
                    thread.join()
            self.assertEqual(len(results), 2)
            self.assertIs(results[0], results[1])
            self.assertIs(retriever.tokenizers[(path, digest)], results[0])
            with self.assertRaisesRegex(ValueError, "tokenizer digest"):
                Retriever().trim("word", "128", path, "0" * 64)


class ClientReuse(unittest.TestCase):
    def test_client_is_reused_per_exact_key_and_endpoint(self):
        retriever = Retriever()
        plugin = Plugin(MANIFEST)
        plugin.retrieval(retriever.search)
        seen = []
        with patch.object(Jev, "judge", autospec=True, side_effect=lambda client, *args: seen.append(client) or
                          Result(reason="deadline")):
            for key, url in [("key-a", ""), ("key-a", ""), ("key-b", ""), ("key-a", "https://other.test/v1")]:
                with patch.dict(os.environ, {"TYPESAFE_API_KEY": key, "TYPESAFE_API_URL": url}):
                    call(plugin, invocation())
        self.assertIs(seen[0], seen[1])
        self.assertEqual([(client.key, client.url.hostname) for client in seen],
                         [("key-a", "api.typesafe.ai"), ("key-a", "api.typesafe.ai"),
                          ("key-b", "api.typesafe.ai"), ("key-a", "other.test")])
        self.assertEqual(len({id(client) for client in seen}), 3)

    def test_cache_is_bounded_shared_across_threads_and_closed(self):
        retriever = Retriever()
        barrier = threading.Barrier(16, timeout=5)
        clients = []

        def fetch():
            barrier.wait()
            clients.append(retriever.client("key", "https://api.test/v1"))

        threads = [threading.Thread(target=fetch) for _ in range(16)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()
        self.assertEqual(len({id(client) for client in clients}), 1)
        closed = []
        with patch.object(Jev, "close", create=True, new=lambda client: closed.append(client)):
            for index in range(MAX_CLIENTS + 2):
                retriever.client(f"key-{index}", "https://api.test/v1")
            self.assertEqual(len(retriever.clients), MAX_CLIENTS)
            self.assertNotIn(("key", "https://api.test/v1"), retriever.clients)
            self.assertEqual([client.key for client in closed], ["key", "key-0", "key-1"])
            retriever.close()
        self.assertEqual(retriever.clients, {})
        self.assertEqual(len(closed), 3 + MAX_CLIENTS)


if __name__ == "__main__":
    unittest.main()
