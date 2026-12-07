"""GPU-free verification of the trial runner's request and timing contract."""

import argparse
import base64
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import benchmark_inference as bench
import benchmark_reranker_scores as score_bench


class RerankerScoreBenchmarkTest(unittest.TestCase):
    def test_capture_accepts_named_research_origins_and_rejects_production(self):
        self.assertEqual(score_bench.research_host('https://example--quivr-inference-fp8-research-web.modal.run'),
                         'example--quivr-inference-fp8-research-web.modal.run')
        for origin in ('https://example--quivr-inference-web.modal.run',
                       'https://example.org', 'https://example--quivr-inference-fp8-research-web.modal.run:1234'):
            with self.subTest(origin=origin), self.assertRaises(argparse.ArgumentTypeError):
                score_bench.research_host(origin)

    def test_fp8_comparison_pairs_document_indices_and_requires_matching_configuration(self):
        requests = [{'query': 'coastal weather', 'texts': [f'report {i}' for i in range(11)]}]
        health = {'gpu': 'H100', 'embedder': {'model': 'google/embeddinggemma-2'},
                  'reranker': {'model': 'Qwen/Qwen3-Reranker-4B', 'revision': 'fixture'}}

        def capture(quant, margins):
            headers = {'x-quivr-reranker-config': f'quant={quant}, attn=fa3, compile=1, funnel=off',
                       'x-quivr-reranker-score-scale': 'yes-no-margin'}
            rows = [{'index': i, 'score': margins[i], 'raw_score': margins[i]}
                    for i in sorted(range(len(margins)), key=margins.__getitem__, reverse=True)]
            with patch.object(score_bench, 'fetch', side_effect=((health, {}), (rows, headers))):
                return score_bench.capture('research.test', 'fixture', requests)

        before = capture('bf16', list(range(11)))
        after = capture('fp8', [1.25, *range(1, 11)])
        result = score_bench.compare(before, after, 1.25, 0.9)
        self.assertEqual(result, {'cases': 1, 'max_abs_margin_delta': 1.25, 'min_top10_overlap': 0.9, 'passed': True})
        self.assertFalse(score_bench.compare(before, after, 1.25, 1.0)['passed'])
        after['config']['attn'] = 'sdpa'
        with self.assertRaisesRegex(ValueError, 'same model, fixture and settings'):
            score_bench.compare(before, after, 1.25, 0.9)

    def test_capture_rejects_malformed_endpoint_json(self):
        requests = [{'query': 'coastal weather', 'texts': [f'report {i}' for i in range(11)]}]
        health = {'gpu': 'H100', 'embedder': {'model': 'google/embeddinggemma-2'},
                  'reranker': {'model': 'Qwen/Qwen3-Reranker-4B', 'revision': 'fixture'}}
        headers = {'x-quivr-reranker-config': 'quant=bf16, funnel=off',
                   'x-quivr-reranker-score-scale': 'yes-no-margin'}
        rows = [{'index': i, 'score': i, 'raw_score': i} for i in range(11)]
        for broken_health, broken_rows, error in (
            (None, rows, '/health must advertise'),
            ({**health, 'embedder': []}, rows, '/health must advertise'),
            ({**health, 'reranker': {'model': 'model', 'revision': None}}, rows, '/health must include'),
            (health, {'rows': rows}, 'array of row objects'),
            (health, [None, *rows[1:]], 'array of row objects'),
            (health, [{}, *rows[1:]], 'include each document index once'),
            (health, [{'index': 0, 'score': False, 'raw_score': 0}, *rows[1:]], 'finite raw margin'),
        ):
            with self.subTest(error=error, health=broken_health), patch.object(
                    score_bench, 'fetch', side_effect=((broken_health, {}), (broken_rows, headers))):
                with self.assertRaisesRegex(ValueError, error):
                    score_bench.capture('research.test', 'fixture', requests)

    def test_compare_rejects_malformed_saved_capture_json(self):
        valid = {'reranker': {'model': 'Qwen/Qwen3-Reranker-4B', 'revision': 'fixture'},
                 'config': {'quant': 'fp8', 'funnel': 'off'}, 'margins': {'case': list(range(11))}}
        baseline = {**valid, 'config': {**valid['config'], 'quant': 'bf16'}}
        for candidate, error in (
            ([], 'reranker model and revision'),
            ({**valid, 'reranker': 'model'}, 'reranker model and revision'),
            ({**valid, 'config': ['fp8']}, 'config must be an object'),
            ({**valid, 'margins': []}, 'nonempty margins object'),
            ({**valid, 'margins': {'case': None}}, 'finite scores per case'),
            ({**valid, 'margins': {'case': [10**400, *range(10)]}}, 'finite scores per case'),
        ):
            with self.subTest(error=error), self.assertRaisesRegex(ValueError, f'FP8 capture .*{error}'):
                score_bench.compare(baseline, candidate, 1.25, 0.9)


class BenchmarkTest(unittest.TestCase):
    def test_first_request_after_idle_counts_only_if_it_starts_a_worker(self):
        with tempfile.TemporaryDirectory() as directory:
            photo_dir = Path(directory)
            for index in range(20):
                (photo_dir / f'{index:02}.jpg').write_bytes(b'\xff\xd8\xff' + bytes([index]))
            cases = [(name, path, json.dumps(body).encode(), count)
                     for name, path, body, count in bench.workloads(photo_dir)]
        for restart in (True, False):
            with self.subTest(restart=restart):
                self.check_cold_samples(cases, restart)

    def check_cold_samples(self, cases, restart):
        # Substitute a fixture transport and a clock advance for Modal's idle window.
        worker = 1
        ready = True
        after_idle = False
        cold_requests = []

        def scale_down(seconds):
            nonlocal ready, after_idle
            self.assertEqual(seconds, 330)
            ready = not restart
            after_idle = True

        def call(path, payload=None):
            nonlocal worker, ready, after_idle
            if path == '/health':
                return json.dumps({'gpu': 'L40S', 'embedder': {'model': 'google/embeddinggemma-2'},
                                   'mm_reranker': {'model': 'vl'}}).encode(), 0
            if path == '/metrics':
                self.assertFalse(after_idle, 'metrics must not wake the worker before an inference request')
                uptime = 0 if worker > 1 else 300
                return (f'gpu_worker_start_time_seconds {worker}\ngpu_worker_uptime_seconds {uptime}\n'
                        'lane_queue_wait_ms{lane="L0"} 2\ngpu_vram_peak_reserved_bytes 4096\n').encode(), 0
            body = json.loads(payload)
            if path == '/v1/embeddings':
                size = 1
                embedding = base64.b64encode(bytes(768 * 4)).decode()
                result = {'model': body['model'],
                          'data': [{'object': 'embedding', 'index': 0, 'embedding': embedding}]}
            elif path == '/rerank':
                size = len(body['texts'])
                result = [{}] * size
            else:
                size = len(body['documents'])
                result = [{'mode': 'image'}] * size
            if after_idle:
                cold_requests.append((path, size))
            after_idle = False
            elapsed = 5 if ready else 105
            if not ready:
                ready = True
                worker += 1
            return json.dumps(result).encode(), elapsed

        with patch.object(bench.time, 'sleep', scale_down):
            if not restart:
                with self.assertRaisesRegex(ValueError, 'GPU worker was already running'):
                    bench.benchmark(call, cases, warm_samples=2, cold_samples=1, idle_seconds=330)
                return
            report = bench.benchmark(call, cases, warm_samples=2, cold_samples=1, idle_seconds=330)
        self.assertEqual(cold_requests, [
            ('/v1/embeddings', 1), ('/rerank', 20), ('/rerank', 50),
            ('/v1/rerank-multimodal', 12), ('/v1/rerank-multimodal', 20),
        ])
        for entry in report['workloads'].values():
            self.assertEqual((entry['warm']['count'], entry['warm']['p50_ms'], entry['warm']['p95_ms']), (2, 5, 5))
            self.assertEqual((entry['cold']['count'], entry['cold']['p50_ms'], entry['cold']['p95_ms']), (1, 105, 105))
            self.assertEqual(entry['cold']['metrics'][0]['lane_queue_wait_ms{lane="L0"}'], '2')
            self.assertEqual(entry['warm']['metrics']['gpu_vram_peak_reserved_bytes'], '4096')

    def test_malformed_rerank_rows_are_rejected(self):
        for path in ('/rerank', '/v1/rerank-multimodal'):
            with self.subTest(path=path), self.assertRaisesRegex(ValueError, 'unexpected inference results'):
                bench.sample(lambda *_: (b'[null]', 5), path, b'{}', 1)

    def test_malformed_embedding_is_rejected(self):
        for row in ({}, {'object': 'embedding', 'index': 0, 'embedding': 'AAAA'}):
            body = json.dumps({'model': 'google/embeddinggemma-2', 'data': [row]}).encode()
            with self.subTest(row=row), self.assertRaisesRegex(ValueError, 'unexpected inference results'):
                bench.sample(lambda *_: (body, 5), '/v1/embeddings', b'{}', 1)
