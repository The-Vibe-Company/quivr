"""Deterministic unit tests for QPP diagnostic and campaign ledger TSV output."""
import csv
import io
import json
import math
import pathlib
import random
import sys
import tempfile
import time
import unittest

EVAL_DIR = pathlib.Path(__file__).resolve().parent
if str(EVAL_DIR) not in sys.path:
    sys.path.insert(0, str(EVAL_DIR))

import conformal_floor as cf  # noqa: E402
import qpp_report as qr  # noqa: E402

EXAMPLE_DIR = EVAL_DIR / 'examples' / 'conformal'


class QPPFeatureExtractorsTest(unittest.TestCase):
    def test_dist_shape_qpp_matches_newsroom_retrieve_scoring_go(self):
        # n < 6 -> 0.0
        self.assertEqual(qr.dist_shape_qpp([0.9, 0.8, 0.7, 0.6, 0.5]), 0.0)
        # Constant scores -> 0.0
        self.assertEqual(qr.dist_shape_qpp([0.5] * 30), 0.0)
        # Known 30-element distribution: top 5 are 1.0, remaining 25 are 0.2
        scores = [1.0] * 5 + [0.2] * 25
        mean = (5 * 1.0 + 25 * 0.2) / 30.0
        std = math.sqrt((5 * (1.0 - mean) ** 2 + 25 * (0.2 - mean) ** 2) / 30.0)
        expected = (1.0 - 0.2) / (std + 1e-9)
        self.assertAlmostEqual(qr.dist_shape_qpp(scores), expected, places=12)

    def test_dense_lex_jaccard10_and_stage1_top_margin(self):
        dense = [f'd{i}' for i in range(12)]
        lex = ['d0', 'd1', 'd2', 'l3', 'l4', 'l5', 'l6', 'l7', 'l8', 'l9', 'd10']
        # Only top-10 of each are compared: 3 overlap, union = 17
        self.assertAlmostEqual(qr.dense_lex_jaccard10(dense, lex), 3.0 / 17.0, places=12)
        self.assertEqual(qr.dense_lex_jaccard10([], lex), 0.0)

        self.assertAlmostEqual(qr.stage1_top_margin([0.8, 0.7, 0.6, 0.4]), (0.8 - 0.4) / 0.8, places=12)
        self.assertEqual(qr.stage1_top_margin([0.5]), 0.0)
        self.assertEqual(qr.stage1_top_margin([-0.2, -0.5]), 0.0)

    def test_vlm_text_disagreement_present_computed_and_absent(self):
        self.assertAlmostEqual(
            qr.compute_vlm_text_disagreement({'vlm_text_disagreement': 0.42}),
            0.42,
        )
        # Computed from rankings: 2/10 overlap -> union=18 -> 1 - 2/18 = 16/18
        vlm_r = ['a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j']
        txt_r = ['a', 'b', 'x1', 'x2', 'x3', 'x4', 'x5', 'x6', 'x7', 'x8']
        self.assertAlmostEqual(
            qr.compute_vlm_text_disagreement({'vlm_ranking': vlm_r, 'text_ranking': txt_r}),
            1.0 - 2.0 / 18.0,
            places=12,
        )
        # Computed from VLM/text margin difference
        self.assertAlmostEqual(
            qr.compute_vlm_text_disagreement({'vlm_top1_margin': 2.5, 'text_top1_margin': -0.5}),
            3.0,
        )
        # Absent when no multimodal signals present
        self.assertIsNone(qr.compute_vlm_text_disagreement({'query_id': 'q1'}))


class QPPStatisticsTest(unittest.TestCase):
    def test_kendall_tau_b_exact_values_and_ties(self):
        # Strictly concordant
        pos = qr.kendall_tau_b([1, 2, 3, 4, 5], [10, 20, 30, 40, 50])
        self.assertAlmostEqual(pos['tau'], 1.0, places=12)
        self.assertLess(pos['p_value'], 0.05)

        # Strictly discordant
        neg = qr.kendall_tau_b([1, 2, 3, 4, 5], [50, 40, 30, 20, 10])
        self.assertAlmostEqual(neg['tau'], -1.0, places=12)

        # Exact tie-adjusted tau-b: xs=[1, 1, 2, 3], ys=[1, 2, 2, 3]
        # Pairs (i<j):
        # (0,1): dx=0, dy=-1 -> T_x
        # (0,2): dx=-1, dy=-1 -> C
        # (0,3): dx=-2, dy=-2 -> C
        # (1,2): dx=-1, dy=0 -> T_y
        # (1,3): dx=-2, dy=-1 -> C
        # (2,3): dx=-1, dy=-1 -> C
        # C=4, D=0, T_x=1, T_y=1 => tau_b = 4 / sqrt(5 * 5) = 0.8
        tied = qr.kendall_tau_b([1, 1, 2, 3], [1, 2, 2, 3])
        self.assertAlmostEqual(tied['tau'], 0.8, places=12)

        # Constant vector -> undefined tau
        const = qr.kendall_tau_b([1, 1, 1, 1], [1, 2, 3, 4])
        self.assertIsNone(const['tau'])
        self.assertIsNone(const['p_value'])

    def test_auroc_exact_separation_ties_and_single_class(self):
        self.assertAlmostEqual(qr.auroc_score([0.1, 0.2, 0.8, 0.9], [False, False, True, True]), 1.0)
        self.assertAlmostEqual(qr.auroc_score([0.9, 0.8, 0.2, 0.1], [False, False, True, True]), 0.0)
        self.assertAlmostEqual(qr.auroc_score([0.5, 0.5, 0.5, 0.5], [False, True, False, True]), 0.5)
        self.assertIsNone(qr.auroc_score([0.1, 0.2], [True, True]))
        self.assertIsNone(qr.auroc_score([0.1, 0.2], [False, False]))

    def test_depth_savings_curve_oracle_dominates_random_and_endpoints_exact(self):
        records = qr.load_paired_jsonl(EXAMPLE_DIR / 'qpp_paired_sample.jsonl')
        report = qr.analyze_qpp(records, seed=123)
        oracle = report['oracle']['curve']
        rand = report['random_baseline']['curve']

        # Endpoint invariants: skip=0% => loss=0, skip=100% => loss=mean_delta
        self.assertAlmostEqual(oracle[0]['ndcg_loss'], 0.0, places=12)
        self.assertAlmostEqual(oracle[0]['depth_savings_pct'], 0.0, places=12)
        self.assertAlmostEqual(
            oracle[-1]['ndcg_loss'],
            report['summary']['mean_delta_ndcg10'],
            places=12,
        )
        self.assertAlmostEqual(oracle[-1]['depth_savings_pct'], 100.0, places=12)

        # Oracle nDCG loss <= random baseline nDCG loss at every skip fraction
        for o_pt, r_pt in zip(oracle, rand):
            self.assertLessEqual(o_pt['ndcg_loss'], r_pt['ndcg_loss'] + 1e-9)

        # Depth savings monotonically non-decreasing
        savings = [pt['depth_savings_pct'] for pt in oracle]
        self.assertEqual(savings, sorted(savings))


def _reference_kendall_tau_b(xs, ys):
    n = len(xs)
    if n < 2:
        return {
            'tau': None,
            'p_value': None,
            'n': n,
            'concordant': 0,
            'discordant': 0,
            'ties_x': 0,
            'ties_y': 0,
            'ties_xy': 0,
        }
    concordant = discordant = ties_x = ties_y = ties_xy = 0
    for i in range(n):
        for j in range(i + 1, n):
            dx = xs[i] - xs[j]
            dy = ys[i] - ys[j]
            if dx == 0.0 and dy == 0.0:
                ties_xy += 1
            elif dx == 0.0:
                ties_x += 1
            elif dy == 0.0:
                ties_y += 1
            elif (dx > 0.0 and dy > 0.0) or (dx < 0.0 and dy < 0.0):
                concordant += 1
            else:
                discordant += 1
    denom_sq = (concordant + discordant + ties_x) * (concordant + discordant + ties_y)
    base = {
        'n': n,
        'concordant': concordant,
        'discordant': discordant,
        'ties_x': ties_x,
        'ties_y': ties_y,
        'ties_xy': ties_xy,
    }
    if denom_sq <= 0:
        return {'tau': None, 'p_value': None, **base}

    def _groups(vals):
        counts = {}
        for value in vals:
            counts[value] = counts.get(value, 0) + 1
        return [c for c in counts.values() if c > 1]

    tx_groups = _groups(xs)
    ty_groups = _groups(ys)
    v0 = n * (n - 1) * (2 * n + 5)
    vt = sum(t * (t - 1) * (2 * t + 5) for t in tx_groups)
    vu = sum(u * (u - 1) * (2 * u + 5) for u in ty_groups)
    v1 = sum(t * (t - 1) for t in tx_groups) * sum(u * (u - 1) for u in ty_groups)
    v2 = (
        sum(t * (t - 1) * (t - 2) for t in tx_groups)
        * sum(u * (u - 1) * (u - 2) for u in ty_groups)
    )
    var_s = (v0 - vt - vu) / 18.0
    if n > 1:
        var_s += v1 / (2.0 * n * (n - 1))
    if n > 2:
        var_s += v2 / (9.0 * n * (n - 1) * (n - 2))
    s_stat = concordant - discordant
    tau = s_stat / math.sqrt(denom_sq)
    p_value = None if var_s <= 0.0 else math.erfc((abs(s_stat) / math.sqrt(var_s)) / math.sqrt(2.0))
    return {'tau': tau, 'p_value': p_value, **base}


def _reference_auroc(scores, labels):
    pos = [float(s) for s, y in zip(scores, labels) if y]
    neg = [float(s) for s, y in zip(scores, labels) if not y]
    if not pos or not neg:
        return None
    wins = 0.0
    for ps in pos:
        for ns in neg:
            if ps > ns:
                wins += 1.0
            elif ps == ns:
                wins += 0.5
    return wins / (len(pos) * len(neg))


def _reference_random_baseline(records, *, skip_rates, trials, seed):
    n = len(records)
    if n == 0:
        return []
    rng = random.Random(seed)
    base_order = sorted(records, key=lambda r: r.query_id)
    full_ndcg = sum(r.reranked_ndcg10 for r in base_order) / n
    full_depth = sum(r.rerank_depth for r in base_order) / n
    accum = {float(r): {'ndcg': 0.0, 'depth': 0.0} for r in skip_rates}
    for _ in range(trials):
        perm = list(base_order)
        rng.shuffle(perm)
        for rate in skip_rates:
            n_skip = min(n, max(0, int(round(float(rate) * n))))
            ndcg = (
                sum(r.stage1_ndcg10 for r in perm[:n_skip])
                + sum(r.reranked_ndcg10 for r in perm[n_skip:])
            ) / n
            depth = sum(r.rerank_depth for r in perm[n_skip:]) / n
            accum[float(rate)]['ndcg'] += ndcg
            accum[float(rate)]['depth'] += depth
    curve = []
    for rate in skip_rates:
        n_skip = min(n, max(0, int(round(float(rate) * n))))
        mean_ndcg = accum[float(rate)]['ndcg'] / trials
        mean_depth = accum[float(rate)]['depth'] / trials
        loss = full_ndcg - mean_ndcg
        if abs(loss) < 1e-12:
            loss = 0.0
        curve.append({
            'target_skip_rate': float(rate),
            'actual_skip_rate': n_skip / n,
            'n_skipped': n_skip,
            'mean_depth': mean_depth,
            'depth_savings_pct': 100.0 * (1.0 - mean_depth / full_depth) if full_depth > 0 else 0.0,
            'mean_ndcg10': mean_ndcg,
            'ndcg_loss': loss,
            'ndcg_retention_pct': (100.0 * mean_ndcg / full_ndcg) if full_ndcg > 0 else None,
        })
    return curve


class RankAlgorithmParityTest(unittest.TestCase):
    def _assert_kendall_parity(self, xs, ys):
        expected = _reference_kendall_tau_b(xs, ys)
        actual = qr.kendall_tau_b(xs, ys)
        self.assertEqual(expected.keys(), actual.keys())
        for key in expected:
            if isinstance(expected[key], float):
                self.assertLessEqual(abs(expected[key] - actual[key]), 1e-12, key)
            else:
                self.assertEqual(expected[key], actual[key], key)

    def _assert_auroc_parity(self, scores, labels):
        expected = _reference_auroc(scores, labels)
        actual = qr.auroc_score(scores, labels)
        if expected is None:
            self.assertIsNone(actual)
        else:
            self.assertLessEqual(abs(expected - actual), 1e-12)

    def test_kendall_matches_reference_on_randomized_ties_and_edge_cases(self):
        rng = random.Random(2024)
        levels = [0, 1, 2, 3, 5, 8, 13]
        for _ in range(300):
            n = rng.randint(0, 24)
            xs = [rng.choice(levels) for _ in range(n)]
            ys = [rng.choice(levels) for _ in range(n)]
            self._assert_kendall_parity(xs, ys)
        for _ in range(100):
            n = rng.randint(0, 20)
            xs = [rng.choice(levels) if rng.random() < 0.5 else rng.random() for _ in range(n)]
            ys = [rng.choice(levels) if rng.random() < 0.5 else rng.random() for _ in range(n)]
            self._assert_kendall_parity(xs, ys)

        self._assert_kendall_parity([], [])
        self._assert_kendall_parity([7], [3])
        self._assert_kendall_parity([2, 2, 2, 2], [5, 5, 5, 5])
        self._assert_kendall_parity([1, 1, 1, 1], [1, 2, 3, 4])
        self._assert_kendall_parity([1, 2, 3, 4, 5], [10, 20, 30, 40, 50])
        self._assert_kendall_parity([1, 2, 3, 4, 5], [50, 40, 30, 20, 10])
        self._assert_kendall_parity([1, 1, 2, 3], [1, 2, 2, 3])

    def test_auroc_matches_reference_on_randomized_ties_and_edge_cases(self):
        rng = random.Random(2025)
        score_levels = [0.0, 0.25, 0.5, 1.0, 2.0]
        for _ in range(400):
            n = rng.randint(0, 30)
            scores = [rng.choice(score_levels) if rng.random() < 0.6 else rng.random() for _ in range(n)]
            labels = [rng.random() < 0.5 for _ in range(n)]
            self._assert_auroc_parity(scores, labels)

        self._assert_auroc_parity([], [])
        self._assert_auroc_parity([0.3], [True])
        self._assert_auroc_parity([0.3], [False])
        self._assert_auroc_parity([0.5] * 8, [True, False] * 4)
        self._assert_auroc_parity([0.1, 0.2, 0.8, 0.9], [False, False, True, True])
        self._assert_auroc_parity([0.9, 0.8, 0.2, 0.1], [False, False, True, True])
        self._assert_auroc_parity([0.1, 0.2], [True, True])
        self._assert_auroc_parity([0.1, 0.2], [False, False])

    def test_random_baseline_matches_reference_and_preserves_rng_sequence(self):
        rng = random.Random(2026)
        for n, trials in ((0, 5), (1, 5), (2, 10), (17, 12), (60, 8)):
            records = [
                qr.PairedQueryRecord(
                    query_id=f'q{i:03d}',
                    stage1_ndcg10=rng.random(),
                    reranked_ndcg10=rng.random(),
                    features={},
                    rerank_depth=rng.randint(1, 100),
                )
                for i in range(n)
            ]
            rng.shuffle(records)
            expected = _reference_random_baseline(
                records, skip_rates=qr.DEFAULT_SKIP_RATES, trials=trials, seed=99,
            )
            actual = qr.compute_random_baseline_curve(
                records, skip_rates=qr.DEFAULT_SKIP_RATES, trials=trials, seed=99,
            )
            self.assertEqual(len(expected), len(actual))
            for exp_pt, act_pt in zip(expected, actual):
                for key in exp_pt:
                    if isinstance(exp_pt[key], float):
                        self.assertLessEqual(abs(exp_pt[key] - act_pt[key]), 1e-12, key)
                    else:
                        self.assertEqual(exp_pt[key], act_pt[key], key)
            repeat = qr.compute_random_baseline_curve(
                records, skip_rates=qr.DEFAULT_SKIP_RATES, trials=trials, seed=99,
            )
            self.assertEqual(actual, repeat)

    def test_rank_algorithm_timing_measurement(self):
        rng = random.Random(2027)
        n = 1200
        xs = [rng.choice([0, 1, 2, 3, 4]) if rng.random() < 0.4 else rng.random() for _ in range(n)]
        ys = [rng.choice([0, 1, 2, 3, 4]) if rng.random() < 0.4 else rng.random() for _ in range(n)]
        labels = [rng.random() < 0.5 for _ in range(n)]
        records = [
            qr.PairedQueryRecord(
                query_id=f'q{i:04d}',
                stage1_ndcg10=rng.random(),
                reranked_ndcg10=rng.random(),
                features={},
                rerank_depth=rng.randint(1, 100),
            )
            for i in range(400)
        ]

        def _measure(fn):
            started = time.perf_counter()
            result = fn()
            return result, time.perf_counter() - started

        ref_tau, ref_tau_s = _measure(lambda: _reference_kendall_tau_b(xs, ys))
        fast_tau, fast_tau_s = _measure(lambda: qr.kendall_tau_b(xs, ys))
        ref_auc, ref_auc_s = _measure(lambda: _reference_auroc(xs, labels))
        fast_auc, fast_auc_s = _measure(lambda: qr.auroc_score(xs, labels))
        ref_rand, ref_rand_s = _measure(
            lambda: _reference_random_baseline(
                records, skip_rates=qr.DEFAULT_SKIP_RATES, trials=10, seed=5,
            )
        )
        fast_rand, fast_rand_s = _measure(
            lambda: qr.compute_random_baseline_curve(
                records, skip_rates=qr.DEFAULT_SKIP_RATES, trials=10, seed=5,
            )
        )

        self.assertEqual(ref_tau['concordant'], fast_tau['concordant'])
        self.assertEqual(ref_tau['discordant'], fast_tau['discordant'])
        self.assertLessEqual(abs(ref_auc - fast_auc), 1e-12)
        self.assertEqual(len(ref_rand), len(fast_rand))
        for exp_pt, act_pt in zip(ref_rand, fast_rand):
            for key in exp_pt:
                if isinstance(exp_pt[key], float):
                    self.assertLessEqual(abs(exp_pt[key] - act_pt[key]), 1e-12, key)
                else:
                    self.assertEqual(exp_pt[key], act_pt[key], key)
        print(
            '\nrank timing: '
            f'kendall reference={ref_tau_s:.4f}s optimized={fast_tau_s:.4f}s; '
            f'auroc reference={ref_auc_s:.4f}s optimized={fast_auc_s:.4f}s; '
            f'random-baseline reference={ref_rand_s:.4f}s optimized={fast_rand_s:.4f}s',
            file=sys.stderr,
        )


class DeterminismAndLedgerSchemaTest(unittest.TestCase):
    def test_qpp_report_is_byte_for_byte_deterministic_including_under_input_shuffle(self):
        fixture = EXAMPLE_DIR / 'qpp_paired_sample.jsonl'
        lines = [line for line in fixture.read_text(encoding='utf-8').splitlines() if line.strip()]
        rng = random.Random(999)
        shuffled_lines = list(lines)
        rng.shuffle(shuffled_lines)

        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = pathlib.Path(tmp)
            shuffled_path = tmp_path / 'shuffled.jsonl'
            shuffled_path.write_text('\n'.join(shuffled_lines) + '\n', encoding='utf-8')
            out_a = tmp_path / 'run_a'
            out_b = tmp_path / 'run_b'

            self.assertEqual(qr.main(['--input', str(fixture), '--seed', '42', '--out-dir', str(out_a)]), 0)
            self.assertEqual(qr.main(['--input', str(shuffled_path), '--seed', '42', '--out-dir', str(out_b)]), 0)

            for fname in ('qpp_report.json', 'qpp_report.md', 'ledger_rows.tsv'):
                self.assertEqual(
                    (out_a / fname).read_text(encoding='utf-8'),
                    (out_b / fname).read_text(encoding='utf-8'),
                    f'{fname} differed across shuffled input order',
                )

    def test_ledger_column_schema_matches_template_and_standalone_headers(self):
        records = qr.load_paired_jsonl(EXAMPLE_DIR / 'qpp_paired_sample.jsonl')
        report = qr.analyze_qpp(records, seed=42)

        # 1. Standalone default schema
        header, rows = qr.build_ledger_rows(report, suite='standalone-test')
        self.assertEqual(tuple(header), qr.DEFAULT_LEDGER_COLUMNS)
        tsv_text = qr.render_ledger_tsv(header, rows)
        parsed_lines = tsv_text.splitlines()
        self.assertEqual(parsed_lines[0].split('\t'), list(qr.DEFAULT_LEDGER_COLUMNS))
        self.assertGreater(len(parsed_lines), 10)
        for line in parsed_lines[1:]:
            self.assertEqual(len(line.split('\t')), len(qr.DEFAULT_LEDGER_COLUMNS))
            self.assertNotIn('nan', line.lower())

        # 2. Campaign multi-track wide template schema (matching speed_precision_ledger.tsv)
        wide_header = [
            'metric_id',
            'category',
            'suite',
            'metric',
            'unit',
            'direction',
            'v2.11.0_baseline',
            'W1-precision_target',
            'W1-precision_measured',
            'W2-conformal-qpp_target',
            'W2-conformal-qpp_measured',
            'notes',
        ]
        with tempfile.TemporaryDirectory() as tmp:
            tpl_path = pathlib.Path(tmp) / 'speed_precision_ledger.tsv'
            tpl_path.write_text('\t'.join(wide_header) + '\n', encoding='utf-8')

            cal_records = cf.load_jsonl_records(EXAMPLE_DIR / 'calibration_sample.jsonl')
            cal_res = cf.calibrate(cal_records, target_alpha=0.1, delta=0.1)

            tpl_hdr, tpl_rows = qr.build_ledger_rows(
                report,
                template_path=tpl_path,
                track_column='W2-conformal-qpp_measured',
                suite='campaign-v3',
                conformal_result=cal_res,
            )
            self.assertEqual(tpl_hdr, wide_header)
            tsv_out = qr.render_ledger_tsv(tpl_hdr, tpl_rows)
            reader = list(csv.DictReader(io.StringIO(tsv_out), delimiter='\t'))
            self.assertEqual(reader[0].keys(), set(wide_header))
            # Unrelated track columns stay untouched (empty); our track column is populated.
            for row in reader:
                self.assertEqual(row['W1-precision_target'], '')
                self.assertEqual(row['W1-precision_measured'], '')
                self.assertNotEqual(row['W2-conformal-qpp_measured'], '')
            metric_ids = {row['metric_id'] for row in reader}
            self.assertIn('campaign-v3:conformal:no_answer_abstention_rate', metric_ids)
            self.assertIn('campaign-v3:qpp:distShapeQPP:kendall_tau_b', metric_ids)
            self.assertIn('campaign-v3:qpp:distShapeQPP:auroc', metric_ids)

    def test_reads_paired_scripts_eval_report_json_and_handles_absent_vlm(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = pathlib.Path(tmp)
            s1_report = {
                'sets': {
                    'miracl-fr': {
                        'systems': {
                            'hybrid/stage1': {
                                'per_query': {'ndcg@10': {'q1': 0.85, 'q2': 0.30, 'q3': 0.78, 'q4': 0.25}},
                            }
                        }
                    }
                }
            }
            rr_report = {
                'sets': {
                    'miracl-fr': {
                        'systems': {
                            'hybrid/deep': {
                                'per_query': {'ndcg@10': {'q1': 0.85, 'q2': 0.65, 'q3': 0.79, 'q4': 0.60}},
                            }
                        }
                    }
                }
            }
            signals = [
                {'query_id': 'q1', 'distShapeQPP': 3.2, 'dense_lex_jaccard10': 0.7, 'top_margin': 0.4, 'top1_logit': 3.1},
                {'query_id': 'q2', 'distShapeQPP': 0.6, 'dense_lex_jaccard10': 0.1, 'top_margin': 0.05, 'top1_logit': 0.2},
                {'query_id': 'q3', 'distShapeQPP': 2.8, 'dense_lex_jaccard10': 0.6, 'top_margin': 0.35, 'top1_logit': 2.7},
                {'query_id': 'q4', 'distShapeQPP': 0.4, 'dense_lex_jaccard10': 0.15, 'top_margin': 0.08, 'top1_logit': -0.1},
            ]
            s1_path = tmp_path / 'stage1_report.json'
            rr_path = tmp_path / 'rerank_report.json'
            sig_path = tmp_path / 'signals.jsonl'
            s1_path.write_text(json.dumps(s1_report), encoding='utf-8')
            rr_path.write_text(json.dumps(rr_report), encoding='utf-8')
            sig_path.write_text('\n'.join(json.dumps(s) for s in signals) + '\n', encoding='utf-8')

            out_dir = tmp_path / 'out'
            code = qr.main([
                '--stage1', str(s1_path),
                '--reranked', str(rr_path),
                '--signals', str(sig_path),
                '--set', 'miracl-fr',
                '--stage1-system', 'hybrid/stage1',
                '--reranked-system', 'hybrid/deep',
                '--out-dir', str(out_dir),
            ])
            self.assertEqual(code, 0)
            payload = json.loads((out_dir / 'qpp_report.json').read_text(encoding='utf-8'))
            self.assertEqual(payload['summary']['n_queries'], 4)
            # vlm_text_disagreement absent cleanly without error
            self.assertFalse(payload['features']['vlm_text_disagreement']['present'])
            # Perfect negative rank predictor on this 4-query set => best_auroc == 1.0
            self.assertAlmostEqual(payload['features']['distShapeQPP']['best_auroc'], 1.0)


if __name__ == '__main__':
    unittest.main()
