"""Deterministic, GPU-free unit & property tests for rerank_funnel.py (funnel, compile, FP8 parity)."""
import math
import pathlib
import random
import re
import sys
import threading
import types
import unittest
from unittest.mock import patch

HERE = pathlib.Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import rerank_funnel as funnel  # noqa: E402

RERANKERS = {
    'Qwen/Qwen3-Reranker-4B': ('22e683669bc0f0bd69640a1354a6d0aebcfeede5', 'apache-2.0', 4096),
    'Qwen/Qwen3-Reranker-0.6B': ('e61197ed45024b0ed8a2d74b80b4d909f1255473', 'apache-2.0', 4096),
}
PROM_LINE = re.compile(
    r'^(# (HELP|TYPE) [a-z_0-9]+ .+|[a-z_0-9]+(\{[a-z]+="[A-Za-z0-9]+"\})? -?[0-9]+(\.[0-9]+)?)$'
)


class FunnelConfigTest(unittest.TestCase):
    def test_unset_or_empty_returns_none(self):
        for raw in (None, '', '   '):
            self.assertIsNone(funnel.parse_funnel_config(
                raw, primary_model='Qwen/Qwen3-Reranker-4B', allowed_models=RERANKERS))

    def test_valid_config_parses_pinned_06b_model(self):
        cfg = funnel.parse_funnel_config(
            'Qwen/Qwen3-Reranker-0.6B:24:8',
            primary_model='Qwen/Qwen3-Reranker-4B',
            allowed_models=RERANKERS,
        )
        self.assertEqual(cfg.model, 'Qwen/Qwen3-Reranker-0.6B')
        self.assertEqual(cfg.revision, 'e61197ed45024b0ed8a2d74b80b4d909f1255473')
        self.assertEqual(cfg.license_id, 'apache-2.0')
        self.assertEqual(cfg.max_tokens, 4096)
        self.assertEqual((cfg.keep, cfg.protect), (24, 8))

        cfg_zero_protect = funnel.parse_funnel_config(
            'Qwen/Qwen3-Reranker-0.6B:16:0',
            primary_model='Qwen/Qwen3-Reranker-4B',
            allowed_models=RERANKERS,
        )
        self.assertEqual((cfg_zero_protect.keep, cfg_zero_protect.protect), (16, 0))

    def test_invalid_configs_raise_value_error(self):
        bad_values = [
            'Qwen/Qwen3-Reranker-0.6B',
            'Qwen/Qwen3-Reranker-0.6B:24',
            'Qwen/Qwen3-Reranker-4B:24:8',        # not in compact ALLOWED_FUNNEL_MODELS
            'BAAI/bge-reranker-base:24:8',        # unknown / unpinned model
            'Qwen/Qwen3-Reranker-0.6B:0:8',       # keep < 1
            'Qwen/Qwen3-Reranker-0.6B:129:8',     # keep > MAX_TEXTS
            'Qwen/Qwen3-Reranker-0.6B:24:-1',     # protect < 0
            'Qwen/Qwen3-Reranker-0.6B:24:129',    # protect > MAX_TEXTS
            'Qwen/Qwen3-Reranker-0.6B:24.5:8',    # non-int keep
            'Qwen/Qwen3-Reranker-0.6B:24:abc',    # non-int protect
            123,
        ]
        for raw in bad_values:
            with self.subTest(raw=raw), self.assertRaises(ValueError):
                funnel.parse_funnel_config(
                    raw, primary_model='Qwen/Qwen3-Reranker-4B', allowed_models=RERANKERS)

        # Funneling a model into itself is refused.
        with self.assertRaises(ValueError):
            funnel.parse_funnel_config(
                'Qwen/Qwen3-Reranker-0.6B:24:8',
                primary_model='Qwen/Qwen3-Reranker-0.6B',
                allowed_models=RERANKERS,
            )


class FunnelPresetTest(unittest.TestCase):
    def test_qwen3_06b_m20_preset_expands_to_validated_triple(self):
        self.assertEqual(funnel.FUNNEL_PRESETS['qwen3-0.6b-m20'], 'Qwen/Qwen3-Reranker-0.6B:20:0')
        explicit = funnel.parse_funnel_config(
            'Qwen/Qwen3-Reranker-0.6B:20:0', primary_model='Qwen/Qwen3-Reranker-4B', allowed_models=RERANKERS)
        for raw in ('qwen3-0.6b-m20', '  qwen3-0.6b-m20 ', 'QWEN3-0.6B-M20'):
            with self.subTest(raw=raw):
                cfg = funnel.parse_funnel_config(
                    raw, primary_model='Qwen/Qwen3-Reranker-4B', allowed_models=RERANKERS)
                self.assertEqual(cfg, explicit)
                self.assertEqual((cfg.model, cfg.keep, cfg.protect, cfg.max_tokens),
                                 ('Qwen/Qwen3-Reranker-0.6B', 20, 0, 4096))
                self.assertEqual(cfg.revision, 'e61197ed45024b0ed8a2d74b80b4d909f1255473')

    def test_preset_still_enforces_validation_and_unknown_names_fail(self):
        # The preset's 0.6B small model must still differ from the primary model.
        with self.assertRaises(ValueError):
            funnel.parse_funnel_config(
                'qwen3-0.6b-m20', primary_model='Qwen/Qwen3-Reranker-0.6B', allowed_models=RERANKERS)
        for raw in ('qwen3-0.6b-m21', 'qwen3-4b-m20', 'm20'):
            with self.subTest(raw=raw), self.assertRaises(ValueError):
                funnel.parse_funnel_config(raw, primary_model='Qwen/Qwen3-Reranker-4B', allowed_models=RERANKERS)
        # Default stays off.
        self.assertIsNone(funnel.parse_funnel_config(
            '', primary_model='Qwen/Qwen3-Reranker-4B', allowed_models=RERANKERS))


class FakeFastTokenizer:
    """Tokenizer stand-in exposing the attributes `tokenizer_fingerprint` reads."""

    def __init__(self, vocab=None, *, added=None, specials=None, pad_token_id=0, padding_side='left',
                 backend_json='{"model": "bpe"}'):
        self._vocab = dict(vocab or {'no': 1, 'yes': 2, 'a': 3, 'b': 4})
        self._added = dict(added or {'<|im_end|>': 99})
        self.special_tokens_map = dict(specials or {'eos_token': '<|im_end|>', 'pad_token': '<|endoftext|>'})
        self.pad_token_id = pad_token_id
        self.padding_side = padding_side
        if backend_json is not None:
            self.backend_tokenizer = types.SimpleNamespace(to_str=lambda: backend_json)

    def get_vocab(self):
        return dict(self._vocab)

    def get_added_vocab(self):
        return dict(self._added)


class TokenizerFingerprintTest(unittest.TestCase):
    IDS = ([7, 8], [9], [1, 2])

    def test_identical_tokenizers_are_shareable(self):
        a, b = FakeFastTokenizer(), FakeFastTokenizer()
        self.assertIsNotNone(funnel.tokenizer_fingerprint(a, prefix=[7, 8], suffix=[9], label_ids=[1, 2]))
        self.assertTrue(funnel.tokenizers_shareable(a, b, primary_ids=self.IDS, candidate_ids=self.IDS))
        self.assertTrue(funnel.tokenizers_shareable(a, a, primary_ids=self.IDS, candidate_ids=self.IDS))
        # No fast backend JSON on either side: still shareable on vocab/specials/ids alone.
        self.assertTrue(funnel.tokenizers_shareable(
            FakeFastTokenizer(backend_json=None), FakeFastTokenizer(backend_json=None),
            primary_ids=self.IDS, candidate_ids=self.IDS))

    def test_any_difference_prevents_sharing(self):
        base = FakeFastTokenizer()
        variants = {
            'vocab': FakeFastTokenizer({'no': 1, 'yes': 2, 'a': 3, 'c': 4}),
            'vocab_id': FakeFastTokenizer({'no': 1, 'yes': 2, 'a': 3, 'b': 5}),
            'added': FakeFastTokenizer(added={'<|im_end|>': 100}),
            'specials': FakeFastTokenizer(specials={'eos_token': '</s>', 'pad_token': '<|endoftext|>'}),
            'pad_id': FakeFastTokenizer(pad_token_id=5),
            'padding_side': FakeFastTokenizer(padding_side='right'),
            'json': FakeFastTokenizer(backend_json='{"model": "unigram"}'),
            'json_missing': FakeFastTokenizer(backend_json=None),
        }
        for name, other in variants.items():
            with self.subTest(name=name):
                self.assertFalse(funnel.tokenizers_shareable(
                    base, other, primary_ids=self.IDS, candidate_ids=self.IDS))
        for name, ids in {'prefix': ([7], [9], [1, 2]), 'suffix': ([7, 8], [10], [1, 2]),
                          'labels': ([7, 8], [9], [2, 1])}.items():
            with self.subTest(name=name):
                self.assertFalse(funnel.tokenizers_shareable(
                    base, FakeFastTokenizer(), primary_ids=self.IDS, candidate_ids=ids))

    def test_tokenizer_without_vocab_is_never_shared(self):
        opaque = types.SimpleNamespace(pad_token_id=0, padding_side='left')
        self.assertIsNone(funnel.tokenizer_fingerprint(opaque, prefix=[1], suffix=[2], label_ids=[3, 4]))
        self.assertFalse(funnel.tokenizers_shareable(
            opaque, types.SimpleNamespace(pad_token_id=0, padding_side='left'),
            primary_ids=self.IDS, candidate_ids=self.IDS))
        empty = FakeFastTokenizer()
        empty._vocab = {}
        self.assertIsNone(funnel.tokenizer_fingerprint(empty, prefix=[1], suffix=[2], label_ids=[3, 4]))


class FunnelSelectionAndMergePropertyTest(unittest.TestCase):
    def test_n_le_keep_keeps_everything_and_drops_nothing(self):
        for n, keep, protect in ((1, 24, 8), (10, 24, 8), (24, 24, 8), (5, 5, 0)):
            margins = [float(i) for i in range(n)]
            kept, dropped = funnel.select_funnel_candidates(margins, keep, protect)
            self.assertEqual(kept, list(range(n)))
            self.assertEqual(dropped, [])

    def test_selection_protects_stage1_head_and_breaks_ties_deterministically(self):
        # First 4 docs have the worst Stage-1 0.6B margins, yet protect=4 MUST keep them.
        margins = [-10.0, -9.0, -8.0, -7.0, 5.0, 5.0, 5.0, 4.0, 3.0, 2.0]
        kept, dropped = funnel.select_funnel_candidates(margins, keep=4, protect=4)
        # Top 4 by margin (tie-broken by index): {4, 5, 6, 7}; protected head: {0, 1, 2, 3}.
        self.assertEqual(kept, [0, 1, 2, 3, 4, 5, 6, 7])
        self.assertEqual(dropped, [8, 9])

        # Tie-breaking across all identical margins picks the earliest indices first.
        kept_ties, dropped_ties = funnel.select_funnel_candidates([1.0] * 10, keep=3, protect=0)
        self.assertEqual(kept_ties, [0, 1, 2])
        self.assertEqual(dropped_ties, [3, 4, 5, 6, 7, 8, 9])

    def test_randomized_property_selection_protection_and_order_preserving_tail(self):
        rng = random.Random(7674)
        for trial in range(100):
            n = rng.randint(2, 80)
            keep = rng.randint(1, max(1, n - 1))
            protect = rng.randint(0, min(16, n))
            # Mix continuous floats, negatives, and intentional ties.
            stage1 = [round(rng.uniform(-12.0, 12.0), 1) for _ in range(n)]
            kept, dropped = funnel.select_funnel_candidates(stage1, keep, protect)

            # 1. Exact partition of 0..n-1, both sorted ascending.
            self.assertEqual(kept, sorted(kept))
            self.assertEqual(dropped, sorted(dropped))
            self.assertEqual(sorted(kept + dropped), list(range(n)))
            self.assertTrue(set(kept).isdisjoint(dropped))

            # 2. Cardinality and protection invariants.
            self.assertGreaterEqual(len(kept), keep)
            self.assertLessEqual(len(kept), min(n, keep + protect))
            for head_idx in range(min(protect, n)):
                self.assertIn(head_idx, kept)
            if dropped:
                # Every dropped doc has stage1 score <= at least `keep` kept docs.
                max_dropped = max(stage1[i] for i in dropped)
                count_ge = sum(1 for i in kept if stage1[i] >= max_dropped)
                self.assertGreaterEqual(count_ge, keep)

            # 3. Merge with simulated Stage-2 4B margins (different scale / offset).
            stage2_kept = [round(rng.uniform(-8.0, 10.0), 3) for _ in kept]
            merged = funnel.merge_funnel_margins(stage1, kept, stage2_kept, dropped)
            self.assertEqual(len(merged), n)
            self.assertTrue(all(math.isfinite(m) for m in merged))

            # Exact Stage-2 margins preserved on every kept doc.
            for idx, m4b in zip(kept, stage2_kept):
                self.assertEqual(merged[idx], m4b)

            if dropped:
                min_kept = min(stage2_kept)
                # Every dropped margin is strictly below min_kept (at most min_kept - 1.0).
                for idx in dropped:
                    self.assertLessEqual(merged[idx], min_kept - 1.0)
                    self.assertLess(merged[idx], min_kept)
                # Strict order preservation among dropped docs.
                for a in dropped:
                    for b in dropped:
                        if stage1[a] > stage1[b]:
                            self.assertGreater(merged[a], merged[b], msg=f'trial={trial} a={a} b={b}')
                        elif stage1[a] == stage1[b]:
                            self.assertEqual(merged[a], merged[b], msg=f'trial={trial} a={a} b={b}')

    def test_merge_edge_cases_constant_dropped_outlier_spread_and_explicit_span(self):
        # All dropped docs share identical 0.6B margin -> all map to min_kept - 1.0.
        merged = funnel.merge_funnel_margins(
            [5.0, 4.0, -2.0, -2.0], [0, 1], [3.5, 1.5], [2, 3])
        self.assertEqual(merged, [3.5, 1.5, 0.5, 0.5])

        # Single dropped doc -> maps to min_kept - 1.0.
        merged_one = funnel.merge_funnel_margins([5.0, 4.0, -9.0], [0, 1], [2.0, -1.0], [2])
        self.assertEqual(merged_one, [2.0, -1.0, -2.0])

        # Empty dropped list -> returns kept margins unchanged.
        merged_none = funnel.merge_funnel_margins([1.0, 2.0], [0, 1], [0.5, 4.5], [])
        self.assertEqual(merged_none, [0.5, 4.5])

        # Extreme outlier dropped spread is bounded by kept_span so z-score std stays sane.
        stage1 = [5.0, 4.0, -1.0, -2.0, -1000.0]
        merged_clamped = funnel.merge_funnel_margins(stage1, [0, 1], [6.0, 2.0], [2, 3, 4])
        # kept_span = 4.0, min_kept = 2.0 -> dropped interval is [2 - 1 - 4, 2 - 1] = [-3.0, 1.0].
        self.assertAlmostEqual(merged_clamped[2], 1.0, places=9)
        self.assertAlmostEqual(merged_clamped[4], -3.0, places=9)
        self.assertTrue(-3.0 < merged_clamped[3] < 1.0)

        # Explicit span parameter maps exactly into [min_kept - 1 - span, min_kept - 1].
        merged_explicit = funnel.merge_funnel_margins(
            [5.0, 4.0, 0.0, -5.0, -10.0], [0, 1], [3.0, 1.0], [2, 3, 4], span=2.0)
        self.assertAlmostEqual(merged_explicit[2], 0.0, places=9)    # min_kept - 1
        self.assertAlmostEqual(merged_explicit[3], -1.0, places=9)   # midpoint
        self.assertAlmostEqual(merged_explicit[4], -2.0, places=9)   # min_kept - 1 - span

    def test_validation_rejects_bad_inputs(self):
        with self.assertRaises(ValueError):
            funnel.select_funnel_candidates([float('nan'), 1.0], 1, 0)
        with self.assertRaises(ValueError):
            funnel.select_funnel_candidates([1.0, 2.0], 0, 0)
        with self.assertRaises(ValueError):
            funnel.select_funnel_candidates([1.0, 2.0], 1, -1)
        with self.assertRaises(ValueError):
            funnel.merge_funnel_margins([1.0, 2.0], [0], [1.0], [0])   # duplicate index
        with self.assertRaises(ValueError):
            funnel.merge_funnel_margins([1.0, 2.0], [], [], [0, 1])    # empty kept
        with self.assertRaises(ValueError):
            funnel.merge_funnel_margins([1.0, 2.0, 3.0], [0], [1.0], [1, 2], span=0.0)


class FunnelMetricsTest(unittest.TestCase):
    def test_thread_safe_counters_and_prometheus_format(self):
        metrics = funnel.FunnelMetrics()
        barrier = threading.Barrier(4)

        def worker():
            barrier.wait()
            for _ in range(25):
                metrics.record_funnel(kept=26, dropped=24)
                metrics.record_bypass(kept=10)

        threads = [threading.Thread(target=worker) for _ in range(4)]
        for t in threads:
            t.start()
        for t in threads:
            t.join()

        snap = metrics.snapshot()
        self.assertEqual(snap, {
            'requests': 100,
            'bypassed': 100,
            'kept_docs': 100 * (26 + 10),
            'dropped_docs': 100 * 24,
        })
        text = metrics.render_prometheus()
        self.assertTrue(text.endswith('\n'))
        for line in text.splitlines():
            self.assertRegex(line, PROM_LINE)
        self.assertIn('reranker_funnel_requests_total 100\n', text)
        self.assertIn('reranker_funnel_bypassed_total 100\n', text)
        self.assertIn('reranker_funnel_kept_docs_total 3600\n', text)
        self.assertIn('reranker_funnel_dropped_docs_total 2400\n', text)


class RegionalCompileAndGraphBreakTest(unittest.TestCase):
    def test_compile_decoder_layers_bounds_recompiles_and_compiles_each_block(self):
        compiled_calls = []

        class BlockWithCompileMethod:
            def __init__(self, idx):
                self.idx = idx

            def compile(self, **kwargs):
                compiled_calls.append(('method', self.idx, kwargs))

        class PlainBlock:
            def __init__(self, idx):
                self.idx = idx

        dynamo_cfg = types.SimpleNamespace(cache_size_limit=64, recompile_limit=64)
        fake_torch = types.ModuleType('torch')
        fake_torch._dynamo = types.SimpleNamespace(config=dynamo_cfg)

        def fake_compile(fn, **kwargs):
            compiled_calls.append(('torch.compile', fn.idx, kwargs))
            return ('compiled', fn)

        fake_torch.compile = fake_compile

        model = types.SimpleNamespace(
            model=types.SimpleNamespace(layers=[BlockWithCompileMethod(0), BlockWithCompileMethod(1), PlainBlock(2)])
        )
        with patch.dict(sys.modules, {'torch': fake_torch}):
            count = funnel.compile_decoder_layers(model, dynamic=True, max_recompiles=6)
        self.assertEqual(count, 3)
        self.assertEqual(dynamo_cfg.cache_size_limit, 6)
        self.assertEqual(dynamo_cfg.recompile_limit, 6)
        self.assertEqual(compiled_calls, [
            ('method', 0, {'mode': 'default', 'dynamic': True}),
            ('method', 1, {'mode': 'default', 'dynamic': True}),
            ('torch.compile', 2, {'mode': 'default', 'dynamic': True}),
        ])
        self.assertEqual(model.model.layers[2][0], 'compiled')

        with patch.dict(sys.modules, {'torch': fake_torch}), self.assertRaises(ValueError):
            funnel.compile_decoder_layers(model, max_recompiles=0)

    def test_decoder_hot_path_zero_graph_breaks_explain(self):
        try:
            import torch
        except ImportError:
            torch = None

        if torch is not None:
            # Real CPU tiny Qwen3-style decoder layer (RMSNorm + Causal Self-Attn + SwiGLU MLP).
            class TinyDecoderLayer(torch.nn.Module):
                def __init__(self, dim=16, heads=2):
                    super().__init__()
                    self.heads = heads
                    self.head_dim = dim // heads
                    self.qkv = torch.nn.Linear(dim, 3 * dim, bias=False)
                    self.o_proj = torch.nn.Linear(dim, dim, bias=False)
                    self.gate_up = torch.nn.Linear(dim, 2 * dim, bias=False)
                    self.down = torch.nn.Linear(dim, dim, bias=False)

                def forward(self, x):
                    b, s, d = x.shape
                    normed = x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + 1e-6)
                    q, k, v = self.qkv(normed).chunk(3, dim=-1)
                    q = q.view(b, s, self.heads, self.head_dim).transpose(1, 2)
                    k = k.view(b, s, self.heads, self.head_dim).transpose(1, 2)
                    v = v.view(b, s, self.heads, self.head_dim).transpose(1, 2)
                    attn = torch.nn.functional.scaled_dot_product_attention(q, k, v, is_causal=True)
                    attn = attn.transpose(1, 2).contiguous().view(b, s, d)
                    x = x + self.o_proj(attn)
                    normed2 = x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + 1e-6)
                    gate, up = self.gate_up(normed2).chunk(2, dim=-1)
                    return x + self.down(torch.nn.functional.silu(gate) * up)

            layer = TinyDecoderLayer().eval()
            sample = torch.randn(1, 12, 16)
            report = funnel.check_decoder_graph_breaks(layer, sample)
            self.assertEqual(report.graph_break_count, 0, msg=f'unexpected graph breaks: {report.break_reasons}')
            self.assertGreaterEqual(report.graph_count, 1)
        else:
            # Pure-Python environment: verify `check_decoder_graph_breaks` invokes `torch._dynamo.explain`
            # and reports both clean (0 graph breaks) and broken (>0 graph breaks) blocks accurately.
            seen = []

            def fake_explain(fn):
                def run(*args, **kwargs):
                    seen.append((fn, args, kwargs))
                    if getattr(fn, 'has_break', False):
                        return types.SimpleNamespace(
                            graph_count=2, graph_break_count=1, break_reasons=['python print in forward'])
                    return types.SimpleNamespace(graph_count=1, graph_break_count=0, break_reasons=[])
                return run

            fake_torch = types.ModuleType('torch')
            fake_torch._dynamo = types.SimpleNamespace(explain=fake_explain)
            clean_layer = types.SimpleNamespace(has_break=False)
            broken_layer = types.SimpleNamespace(has_break=True)

            with patch.dict(sys.modules, {'torch': fake_torch}):
                ok_report = funnel.check_decoder_graph_breaks(clean_layer, 'hidden', position_ids='pos')
                bad_report = funnel.check_decoder_graph_breaks(broken_layer, 'hidden')

            self.assertEqual((ok_report.graph_count, ok_report.graph_break_count, ok_report.break_reasons),
                             (1, 0, ()))
            self.assertEqual((bad_report.graph_count, bad_report.graph_break_count, bad_report.break_reasons),
                             (2, 1, ('python print in forward',)))
            self.assertEqual(seen[0], (clean_layer, ('hidden',), {'position_ids': 'pos'}))


class Fp8ParityHarnessTest(unittest.TestCase):
    def test_200_en_fr_fixtures_are_balanced_and_structured(self):
        fixtures = funnel.fp8_parity_fixtures()
        self.assertEqual(len(fixtures), 200)
        en = [pair for pair in fixtures if pair.lang == 'en']
        fr = [pair for pair in fixtures if pair.lang == 'fr']
        self.assertEqual(len(en), 100)
        self.assertEqual(len(fr), 100)
        by_query = {}
        for pair in fixtures:
            self.assertTrue(pair.query.strip())
            self.assertTrue(pair.document.strip())
            by_query.setdefault(pair.query_id, []).append(pair.document)
        self.assertEqual(len(by_query), 10)
        for qid, docs in by_query.items():
            self.assertEqual(len(docs), 20, msg=qid)
            self.assertEqual(len(set(docs)), 20, msg=qid)

    def test_spearman_and_top_k_overlap_math(self):
        self.assertAlmostEqual(funnel.spearman_rank_correlation([1, 2, 3, 4], [10, 20, 30, 40]), 1.0, places=12)
        self.assertAlmostEqual(funnel.spearman_rank_correlation([1, 2, 3, 4], [40, 30, 20, 10]), -1.0, places=12)
        # Exact tie handling.
        self.assertAlmostEqual(funnel.spearman_rank_correlation([1, 1, 2, 3], [5, 5, 6, 7]), 1.0, places=12)
        self.assertEqual(funnel.top_k_overlap(list(range(20)), list(range(20)), k=10), 1.0)
        # Swap rank #10 (idx 10, score 10) with rank #11 (idx 9, score 9) -> 9/10 overlap = 0.90.
        swapped = list(range(20))
        swapped[9], swapped[10] = swapped[10], swapped[9]
        self.assertAlmostEqual(funnel.top_k_overlap(list(range(20)), swapped, k=10), 0.9, places=12)

    def test_harness_enforces_spearman_and_top10_overlap_gates(self):
        # Deterministic synthetic BF16 margins (distinct descending per-query scores) vs tiny FP8 jitter.
        def score_bf16(query, docs):
            base = (len(query) % 5) * 0.1
            return [base + 8.0 - 0.7 * i for i in range(len(docs))]

        rng = random.Random(42)
        jitter = [rng.uniform(-0.04, 0.04) for _ in range(20)]

        def score_fp8_good(query, docs):
            return [m + jitter[i] for i, m in enumerate(score_bf16(query, docs))]

        report_ok = funnel.run_fp8_parity_harness(score_bf16, score_fp8_good)
        self.assertEqual(report_ok.pair_count, 200)
        self.assertTrue(report_ok.passed, msg=report_ok.failures)
        self.assertGreaterEqual(report_ok.spearman, 0.995)
        self.assertGreaterEqual(report_ok.top10_overlap, 0.95)
        self.assertLessEqual(report_ok.max_abs_diff, 0.05)

        # Degraded FP8 scorer that scrambles mid-ranks MUST fail both gates.
        def score_fp8_bad(query, docs):
            ref = score_bf16(query, docs)
            return list(reversed(ref))

        report_bad = funnel.run_fp8_parity_harness(score_bf16, score_fp8_bad)
        self.assertFalse(report_bad.passed)
        self.assertEqual(len(report_bad.failures), 2)
        self.assertIn('spearman', report_bad.failures[0])
        self.assertIn('top10_overlap', report_bad.failures[1])


if __name__ == '__main__':
    unittest.main()
