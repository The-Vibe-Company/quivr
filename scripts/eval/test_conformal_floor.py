"""Deterministic unit tests for split-conformal & LTT zero-relevance calibration."""
import contextlib
import io
import json
import pathlib
import random
import tempfile
import unittest
import sys

EVAL_DIR = pathlib.Path(__file__).resolve().parent
if str(EVAL_DIR) not in sys.path:
    sys.path.insert(0, str(EVAL_DIR))

import conformal_floor as cf  # noqa: E402

EXAMPLE_DIR = EVAL_DIR / 'examples' / 'conformal'

BASE_PIPELINE = cf.PipelineSpec(
    reranker='Qwen/Qwen3-Reranker-4B',
    instruction_sha='a1b2c3d4e5f60718293a4b5c6d7e8f9012345678',
    top_k=50,
    embedder='google/embeddinggemma-2',
)

# A fully fingerprinted deployment: every knob that changes the score distribution is stated.
SCORE_SCALE = {
    'reranker_quant': 'bf16',
    'reranker_attn': 'sdpa',
    'reranker_compile': False,
    'reranker_funnel': None,
    'mm_reranker': 'Qwen/Qwen3-VL-Reranker-2B@rev-a',
    'mm_instruction_sha': '0f8c3d7b2a9e',
    'mm_aspect_verify': False,
    'mm_aspect_top_k': 8,
    'mm_aspect_image_edge': 640,
    'mm_aspect_lambda': 1.0,
    'mm_aspect_theta': 0.0,
    'mm_aspect_instruction_sha': '9a8b7c6d5e4f',
    'mm_weak_caption_image_only': False,
    'mm_image_max_edge': 512,
    'modality_calibration': 'minmax',
    'rerank_multimodal_scale': 0.0,
    'rerank_multimodal_bias': 0.0,
    'rerank_score_space': 'logit',
}
# A changed value for each knob, as a deploy or plugin config change would produce.
SCORE_SCALE_CHANGED = {
    'reranker_quant': 'fp8',
    'reranker_attn': 'fa3',
    'reranker_compile': True,
    'reranker_funnel': 'Qwen/Qwen3-Reranker-0.6B:30:5',
    'mm_reranker': None,
    'mm_instruction_sha': '111111111111',
    'mm_aspect_verify': True,
    'mm_aspect_top_k': 16,
    'mm_aspect_image_edge': 768,
    'mm_aspect_lambda': 3.0,
    'mm_aspect_theta': 0.5,
    'mm_aspect_instruction_sha': '222222222222',
    'mm_weak_caption_image_only': True,
    'mm_image_max_edge': 640,
    'modality_calibration': 'carz_moor_gap',
    'rerank_multimodal_scale': 0.8,
    'rerank_multimodal_bias': -1.25,
    'rerank_score_space': 'probability',
}
PINNED_PIPELINE = cf.PipelineSpec.from_dict({**BASE_PIPELINE.to_canonical_dict(), **SCORE_SCALE})


def make_record(
    qid: str,
    *,
    split: str = 'cal',
    answerable: bool = False,
    top1_margin: float | None = -1.5,
    top1_carz: float | None = None,
    n_returned: int = 50,
    pipeline: cf.PipelineSpec = BASE_PIPELINE,
) -> cf.QueryRecord:
    return cf.QueryRecord(
        query_id=qid,
        split=split,
        answerable=answerable,
        top1_margin=top1_margin,
        top1_carz=top1_carz,
        n_returned=n_returned,
        pipeline=pipeline,
    )


class SplitConformalGuaranteeTest(unittest.TestCase):
    def test_exchangeable_simulation_2000_trials_controls_fpr_for_each_alpha(self):
        """2,000 exchangeable trials per alpha: empirical no-answer FPR <= alpha + 0.01."""
        trials = 2000
        n_cal = 40
        for seed_offset, alpha in enumerate(cf.DEFAULT_ALPHAS):
            with self.subTest(distribution='continuous', alpha=alpha):
                rng = random.Random(1000 + seed_offset)
                fp_count = 0
                for _ in range(trials):
                    # Draw n_cal + 1 exchangeable scores from the same distribution.
                    draws = [rng.gauss(-1.0, 1.2) for _ in range(n_cal + 1)]
                    cal_recs = [make_record(f'c{i}', top1_margin=draws[i]) for i in range(n_cal)]
                    test_rec = make_record('test', split='eval', top1_margin=draws[-1])
                    fit = cf.fit_split_conformal(cal_recs, alpha)
                    self.assertTrue(fit['feasible'])
                    if cf.query_returns_items(test_rec, fit['abstention_logit_floor'], fit['abstention_carz_floor']):
                        fp_count += 1
                emp_fpr = fp_count / trials
                self.assertLessEqual(
                    emp_fpr,
                    alpha + 0.01,
                    f'continuous exchangeable FPR {emp_fpr:.4f} exceeded alpha+0.01={alpha + 0.01:.4f}',
                )

            with self.subTest(distribution='discrete_ties', alpha=alpha):
                rng = random.Random(2000 + seed_offset)
                fp_count = 0
                for _ in range(trials):
                    # Heavy ties on a small 5-value discrete support.
                    draws = [float(rng.choice((-2, -1, 0, 1, 2))) for _ in range(n_cal + 1)]
                    cal_recs = [make_record(f'd{i}', top1_margin=draws[i]) for i in range(n_cal)]
                    test_rec = make_record('test', split='eval', top1_margin=draws[-1])
                    fit = cf.fit_split_conformal(cal_recs, alpha)
                    self.assertTrue(fit['feasible'])
                    if cf.query_returns_items(test_rec, fit['abstention_logit_floor'], fit['abstention_carz_floor']):
                        fp_count += 1
                emp_fpr = fp_count / trials
                self.assertLessEqual(
                    emp_fpr,
                    alpha + 0.01,
                    f'tied exchangeable FPR {emp_fpr:.4f} exceeded alpha+0.01={alpha + 0.01:.4f}',
                )


class LTTJointGridTest(unittest.TestCase):
    def test_binomial_cdf_and_clopper_pearson_identities(self):
        # k=0 closed form: P(Bin(n, p) == 0) = (1 - p)^n, UCB = 1 - delta^(1/n)
        self.assertAlmostEqual(cf.binomial_cdf(0, 50, 0.1), 0.9 ** 50, places=12)
        self.assertAlmostEqual(cf.clopper_pearson_upper(0, 50, 0.05), 1.0 - (0.05 ** (1.0 / 50)), places=12)
        self.assertEqual(cf.binomial_cdf(10, 10, 0.3), 1.0)
        self.assertEqual(cf.binomial_cdf(-1, 10, 0.3), 0.0)
        self.assertEqual(cf.clopper_pearson_upper(10, 10, 0.05), 1.0)
        # Equivalence: UCB(k, n, delta) <= alpha  <=>  binomial_cdf(k, n, alpha) <= delta
        for k, n, delta in ((1, 80, 0.01), (3, 120, 0.05), (5, 200, 0.025)):
            ucb = cf.clopper_pearson_upper(k, n, delta)
            self.assertAlmostEqual(cf.binomial_cdf(k, n, ucb), delta, places=9)

    def test_ltt_returns_feasible_joint_thresholds_and_minimizes_false_abstention(self):
        rng = random.Random(77)
        cal = []
        # 80 no-answer queries: low logit, low CARZ (< 3.5) except a couple near 4.0
        for i in range(80):
            cal.append(make_record(
                f'no-{i}',
                answerable=False,
                top1_margin=rng.uniform(-3.0, -0.4),
                top1_carz=3.9 if i < 6 else rng.uniform(1.5, 3.3),
            ))
        # 80 answerable queries: 70 high-logit, 10 captionless photos rescued only by CARZ >= 5.0
        for i in range(70):
            cal.append(make_record(
                f'ans-txt-{i}',
                answerable=True,
                top1_margin=rng.uniform(0.6, 3.5),
                top1_carz=None,
            ))
        for i in range(10):
            cal.append(make_record(
                f'ans-vis-{i}',
                answerable=True,
                top1_margin=-1.5,
                top1_carz=rng.uniform(5.1, 6.2),
            ))

        res = cf.fit_ltt_grid(
            cal,
            alpha=0.1,
            delta=0.1,
            logit_grid=(-1.0, 0.0, 0.5, 1.0, 2.0),
            carz_grid=(3.5, 4.2, 5.0, 6.5),
            fwer_method='holm',
        )
        self.assertTrue(res['feasible'])
        sel = res['selected']
        self.assertTrue(sel['certified'])
        self.assertLessEqual(sel['clopper_pearson_ucb_fwer'], 0.1 + 1e-9)
        # Must reject carz_floor=3.5 (6/80 FPs -> fails Clopper-Pearson at alpha=0.1)
        # and avoid carz_floor=6.5 (which would falsely abstain the 10 captionless photos).
        self.assertIn(sel['abstention_carz_floor'], (4.2, 5.0))
        self.assertEqual(sel['cal_answerable_fa'], 0)
        self.assertEqual(sel['cal_no_answer_fp'], 0)

    def test_ltt_returns_clear_refusal_when_grid_infeasible(self):
        # All no-answer queries score high, so no grid point can certify FPR <= 0.1.
        cal = [
            make_record(f'no-{i}', answerable=False, top1_margin=2.5, top1_carz=5.5)
            for i in range(30)
        ] + [
            make_record(f'ans-{i}', answerable=True, top1_margin=3.0, top1_carz=6.0)
            for i in range(20)
        ]
        res = cf.fit_ltt_grid(
            cal,
            alpha=0.1,
            delta=0.05,
            logit_grid=(-1.0, 0.0, 1.0, 2.0),
            carz_grid=(4.2, 5.0),
        )
        self.assertFalse(res['feasible'])
        self.assertEqual(res['refusal_code'], 'infeasible_ltt_grid')
        self.assertIn('FWER', res['refusal_reason'])
        self.assertGreater(res['min_p_value'], res['fwer_threshold_min'])


class EdgeCasesAndRefusalsTest(unittest.TestCase):
    def test_small_n_exact_boundary_for_each_alpha(self):
        # Minimum n is ceil(1/alpha) - 1: 19 for 0.05, 9 for 0.1, 4 for 0.2.
        for alpha, expected_min_n in ((0.05, 19), (0.1, 9), (0.2, 4), (0.3, 3)):
            self.assertEqual(cf.min_conformal_samples(alpha), expected_min_n)

            too_few = [make_record(f'q{i}', top1_margin=-float(i)) for i in range(expected_min_n - 1)]
            refused = cf.fit_split_conformal(too_few, alpha)
            self.assertFalse(refused['feasible'])
            self.assertEqual(refused['refusal_code'], 'insufficient_samples')

            exact = [make_record(f'q{i}', top1_margin=-float(i)) for i in range(expected_min_n)]
            ok = cf.fit_split_conformal(exact, alpha)
            self.assertTrue(ok['feasible'])
            self.assertEqual(ok['order_index'], expected_min_n)

    def test_all_tied_scores_preserve_zero_fpr_under_gte_gate(self):
        cal = [make_record(f't{i}', top1_margin=0.25) for i in range(25)]
        fit = cf.fit_split_conformal(cal, 0.1)
        self.assertTrue(fit['feasible'])
        self.assertTrue(fit['has_ties_at_tau'])
        self.assertEqual(fit['order_statistic'], 0.25)
        self.assertGreater(fit['abstention_logit_floor'], 0.25)
        # Tied future no-answer query with exact score 0.25 must abstain!
        tied_test = make_record('test-tied', split='eval', top1_margin=0.25)
        self.assertFalse(
            cf.query_returns_items(tied_test, fit['abstention_logit_floor'], fit['abstention_carz_floor'])
        )
        # Strictly higher score still passes.
        higher_test = make_record('test-hi', split='eval', top1_margin=0.26)
        self.assertTrue(
            cf.query_returns_items(higher_test, fit['abstention_logit_floor'], fit['abstention_carz_floor'])
        )

    def test_mixed_pipeline_hashes_refused_for_every_pipeline_field(self):
        variants = (
            cf.PipelineSpec(
                reranker='Qwen/Qwen3-Reranker-0.6B',
                instruction_sha=BASE_PIPELINE.instruction_sha,
                top_k=BASE_PIPELINE.top_k,
                embedder=BASE_PIPELINE.embedder,
            ),
            cf.PipelineSpec(
                reranker=BASE_PIPELINE.reranker,
                instruction_sha='ffffffffffffffffffffffffffffffffffffffff',
                top_k=BASE_PIPELINE.top_k,
                embedder=BASE_PIPELINE.embedder,
            ),
            cf.PipelineSpec(
                reranker=BASE_PIPELINE.reranker,
                instruction_sha=BASE_PIPELINE.instruction_sha,
                top_k=30,
                embedder=BASE_PIPELINE.embedder,
            ),
            cf.PipelineSpec(
                reranker=BASE_PIPELINE.reranker,
                instruction_sha=BASE_PIPELINE.instruction_sha,
                top_k=BASE_PIPELINE.top_k,
                embedder='other/embedder-v1',
            ),
        )
        for idx, alt_pipe in enumerate(variants):
            with self.subTest(variant=idx):
                records = [
                    make_record('q1', pipeline=BASE_PIPELINE),
                    make_record('q2', pipeline=alt_pipe),
                ]
                with self.assertRaises(cf.CalibrationRefusal) as ctx:
                    cf.calibrate(records)
                self.assertEqual(ctx.exception.code, 'mixed_pipeline_hash')
                self.assertEqual(len(ctx.exception.details['distinct_hashes']), 2)

    def test_unscored_and_empty_records_and_plugin_bounds_refusal(self):
        # n_returned=0 always abstains; top1_margin=None with n_returned>0 cannot abstain via logit floor.
        empty_rec = make_record('empty', top1_margin=None, n_returned=0)
        self.assertFalse(cf.query_returns_items(empty_rec, -10.0, 4.2))
        unscored_rec = make_record('unscored', top1_margin=None, n_returned=10)
        self.assertTrue(cf.query_returns_items(unscored_rec, 29.0, 19.0))

        # Too many unscored no-answer queries causes out_of_plugin_bounds refusal.
        bad_cal = [make_record(f'u{i}', top1_margin=None, n_returned=10) for i in range(15)]
        res = cf.fit_split_conformal(bad_cal, 0.1)
        self.assertFalse(res['feasible'])
        self.assertEqual(res['refusal_code'], 'out_of_plugin_bounds')

        # Non-finite values rejected at parse boundary.
        with self.assertRaises(ValueError):
            make_record('nan', top1_margin=float('nan'))


class ScoreScaleFingerprintTest(unittest.TestCase):
    """Rule 10: every score-changing knob is part of the PipelineSpec fingerprint."""

    def test_fixtures_cover_exactly_the_required_knobs(self):
        self.assertEqual(set(SCORE_SCALE), set(cf.SCORE_SCALE_PIPELINE_KEYS))
        self.assertEqual(set(SCORE_SCALE_CHANGED), set(cf.SCORE_SCALE_PIPELINE_KEYS))
        for key in ('reranker_quant', 'reranker_attn', 'reranker_compile', 'reranker_funnel', 'mm_aspect_verify',
                    'mm_weak_caption_image_only', 'mm_image_max_edge', 'modality_calibration',
                    'rerank_multimodal_scale', 'rerank_multimodal_bias', 'mm_reranker', 'mm_aspect_top_k',
                    'mm_aspect_image_edge', 'mm_aspect_lambda', 'mm_aspect_theta', 'mm_aspect_instruction_sha'):
            self.assertIn(key, cf.SCORE_SCALE_PIPELINE_KEYS)
        self.assertEqual(PINNED_PIPELINE.missing_score_scale_keys(), [])
        PINNED_PIPELINE.require_score_scale()

    def test_every_knob_changes_the_hash_and_mixed_calibrations_are_refused(self):
        for key, changed in SCORE_SCALE_CHANGED.items():
            with self.subTest(key=key):
                variant = cf.PipelineSpec.from_dict({**PINNED_PIPELINE.to_canonical_dict(), key: changed})
                self.assertNotEqual(variant.pipeline_hash(), PINNED_PIPELINE.pipeline_hash())
                records = [make_record('q1', pipeline=PINNED_PIPELINE), make_record('q2', pipeline=variant)]
                with self.assertRaises(cf.CalibrationRefusal) as ctx:
                    cf.calibrate(records, require_score_scale=True)
                self.assertEqual(ctx.exception.code, 'mixed_pipeline_hash')
                self.assertEqual(ctx.exception.details['differing_fields'], [key])
        # Stating a knob as null (does not apply) is a different fingerprint from leaving it out.
        dropped = {k: v for k, v in PINNED_PIPELINE.to_canonical_dict().items() if k != 'reranker_funnel'}
        self.assertNotEqual(cf.PipelineSpec.from_dict(dropped).pipeline_hash(), PINNED_PIPELINE.pipeline_hash())

    def test_unpinned_pipelines_are_refused_when_required(self):
        cal = [make_record(f'c{i}', top1_margin=-3.0 + i * 0.01) for i in range(40)]
        with self.assertRaises(cf.CalibrationRefusal) as ctx:
            cf.calibrate(cal, require_score_scale=True)
        self.assertEqual(ctx.exception.code, 'unpinned_score_scale')
        self.assertEqual(ctx.exception.details['missing_score_scale_keys'], list(cf.SCORE_SCALE_PIPELINE_KEYS))
        for key in cf.SCORE_SCALE_PIPELINE_KEYS:
            with self.subTest(missing=key):
                partial = cf.PipelineSpec.from_dict(
                    {k: v for k, v in PINNED_PIPELINE.to_canonical_dict().items() if k != key})
                records = [make_record(f'p{i}', top1_margin=-3.0 + i * 0.01, pipeline=partial) for i in range(40)]
                with self.assertRaises(cf.CalibrationRefusal) as ctx:
                    cf.calibrate(records, require_score_scale=True)
                self.assertEqual(ctx.exception.details['missing_score_scale_keys'], [key])
                self.assertIn(key, str(ctx.exception))
        pinned = [make_record(f'k{i}', top1_margin=-3.0 + i * 0.01, pipeline=PINNED_PIPELINE) for i in range(40)]
        result = cf.calibrate(pinned, require_score_scale=True)
        self.assertEqual((result['score_scale_pinned'], result['missing_score_scale_keys']), (True, []))
        self.assertEqual({k: result['pipeline'][k] for k in SCORE_SCALE}, SCORE_SCALE)
        report = cf.render_markdown_report(result)
        self.assertIn('**rerank_multimodal_scale:** `0.0`', report)
        self.assertNotIn('Unpinned score scale', report)
        # Library default stays lenient (legacy callers) but stamps the artifact.
        legacy = cf.calibrate(cal)
        self.assertEqual((legacy['score_scale_pinned'], legacy['missing_score_scale_keys']),
                         (False, list(cf.SCORE_SCALE_PIPELINE_KEYS)))
        self.assertIn('Unpinned score scale', cf.render_markdown_report(legacy))

    def test_knob_values_must_be_json_scalars(self):
        for bad in ({'x': 1}, [1], float('nan'), float('inf')):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                cf.PipelineSpec.from_dict({**PINNED_PIPELINE.to_canonical_dict(), 'reranker_quant': bad})
        for good in (None, 'fp8', True, 0, -1.5, 10 ** 400):
            with self.subTest(good=good):
                cf.PipelineSpec.from_dict({**PINNED_PIPELINE.to_canonical_dict(), 'rerank_multimodal_bias': good})
        # A huge JSON integer is a valid (exact) value, never an OverflowError from the CLI.
        huge = json.loads('{"x": 1' + '0' * 400 + '}')['x']
        spec = cf.PipelineSpec.from_dict({**PINNED_PIPELINE.to_canonical_dict(), 'mm_aspect_top_k': huge})
        self.assertEqual(len(spec.pipeline_hash()), 64)
        # Unrelated extra keys keep their existing free-form behaviour.
        cf.PipelineSpec.from_dict({**PINNED_PIPELINE.to_canonical_dict(), 'notes': {'free': ['form']}})


class EvalRunReaderAndCLITest(unittest.TestCase):
    def test_reads_scripts_eval_run_output_directory(self):
        with tempfile.TemporaryDirectory() as tmp:
            run_dir = pathlib.Path(tmp)
            report = {
                'run': {'instruction_sha': 'abc123def456', 'embedder': 'google/embeddinggemma-2'},
                'sets': {
                    'scifact': {
                        'systems': {
                            'hybrid/newsroom.retrieve/deep': {
                                'profile': 'newsroom.retrieve/deep',
                                'scored_limit': 50,
                                'reranker': {'model': 'Qwen/Qwen3-Reranker-4B', 'k': 50},
                                'mean': {'ndcg@10': 0.72},
                                'per_query': {'ndcg@10': {'q1': 0.8, 'q2': 0.0}},
                            }
                        }
                    }
                },
            }
            (run_dir / 'report.json').write_text(json.dumps(report), encoding='utf-8')
            (run_dir / 'qrels.tsv').write_text(
                'query-id\tcorpus-id\tscore\nq1\td1\t2\nq2\td2\t0\n',
                encoding='utf-8',
            )
            responses = [
                {'query_id': 'q1', 'items': [{'record_id': 'd1', 'rerank_score': 2.4}]},
                {'query_id': 'q2', 'items': [{'record_id': 'd2', 'rerank_score': -1.9, 'visual_carz': 2.1}]},
            ]
            (run_dir / 'responses.jsonl').write_text(
                '\n'.join(json.dumps(r) for r in responses) + '\n',
                encoding='utf-8',
            )

            records = cf.load_eval_run_records(run_dir)
            self.assertEqual(len(records), 2)
            by_id = {r.query_id: r for r in records}
            self.assertTrue(by_id['q1'].answerable)
            self.assertAlmostEqual(by_id['q1'].top1_margin, 2.4)
            self.assertFalse(by_id['q2'].answerable)
            self.assertAlmostEqual(by_id['q2'].top1_margin, -1.9)
            self.assertAlmostEqual(by_id['q2'].top1_carz, 2.1)
            self.assertEqual(by_id['q1'].pipeline.embedder, 'google/embeddinggemma-2')
            self.assertEqual(by_id['q1'].pipeline_hash, by_id['q2'].pipeline_hash)
            self.assertEqual(by_id['q1'].pipeline.missing_score_scale_keys(), list(cf.SCORE_SCALE_PIPELINE_KEYS))

            # --pipeline pins the score-scale knobs; an explicit null ("does not apply") survives the
            # override, while a null core field still means "keep the artifact's value".
            override = {**SCORE_SCALE, 'reranker_funnel': None, 'mm_reranker': None, 'embedder': None}
            pinned = cf.load_eval_run_records(run_dir, pipeline_override=override)
            spec = pinned[0].pipeline
            self.assertEqual(spec.missing_score_scale_keys(), [])
            self.assertIsNone(spec.extra['reranker_funnel'])
            self.assertIsNone(spec.extra['mm_reranker'])
            self.assertEqual(spec.embedder, 'google/embeddinggemma-2')
            spec.require_score_scale()
            # Through the CLI: pinned, the run passes the fingerprint gate (and two queries are then too
            # few to calibrate); unpinned, it is refused before any fit.
            err = io.StringIO()
            with contextlib.redirect_stderr(err):
                code = cf.main(['--input', str(run_dir), '--pipeline', json.dumps(override),
                                '--json-out', str(run_dir / 'cal.json')])
            self.assertEqual(code, 2)
            cal = json.loads((run_dir / 'cal.json').read_text(encoding='utf-8'))
            self.assertEqual((cal['refusal_code'], cal['score_scale_pinned']), ('insufficient_samples', True))
            self.assertEqual({k: cal['pipeline'][k] for k in SCORE_SCALE},
                             {**SCORE_SCALE, 'reranker_funnel': None, 'mm_reranker': None})
            err = io.StringIO()
            with contextlib.redirect_stderr(err):
                code = cf.main(['--input', str(run_dir), '--json-out', str(run_dir / 'unpinned.json')])
            self.assertEqual(code, 2)
            self.assertIn('unpinned_score_scale', err.getvalue())
            self.assertFalse((run_dir / 'unpinned.json').exists())

    def test_cli_smoke_on_example_fixture_and_refusal_exit_code(self):
        legacy_path = EXAMPLE_DIR / 'calibration_sample.jsonl'
        self.assertTrue(legacy_path.is_file())
        with tempfile.TemporaryDirectory() as tmp:
            # The example fixture predates the score-scale fingerprint: the CLI refuses it by default.
            err_buf = io.StringIO()
            with contextlib.redirect_stderr(err_buf):
                stale_code = cf.main(['--input', str(legacy_path), '--out-dir', str(pathlib.Path(tmp) / 'stale')])
            self.assertEqual(stale_code, 2)
            self.assertIn('unpinned_score_scale', err_buf.getvalue())
            self.assertFalse((pathlib.Path(tmp) / 'stale').exists())
            # ...and calibrates it only on explicit request, stamping the artifact as unpinned.
            legacy_out = pathlib.Path(tmp) / 'legacy'
            self.assertEqual(cf.main(['--input', str(legacy_path), '--allow-unpinned-score-scale',
                                      '--out-dir', str(legacy_out)]), 0)
            legacy_json = json.loads((legacy_out / 'calibration.json').read_text(encoding='utf-8'))
            self.assertFalse(legacy_json['score_scale_pinned'])
            self.assertIsNone(legacy_json['newsroom_config'])
            self.assertFalse((legacy_out / 'newsroom_config.json').exists())
            self.assertIn('Unpinned score scale', (legacy_out / 'report.md').read_text(encoding='utf-8'))

            sample_path = pathlib.Path(tmp) / 'pinned.jsonl'
            pinned_rows = []
            for line in legacy_path.read_text(encoding='utf-8').splitlines():
                row = json.loads(line)
                row['pipeline'].update(SCORE_SCALE)
                pinned_rows.append(row)
            sample_path.write_text(
                '\n'.join(json.dumps(row) for row in pinned_rows) + '\n', encoding='utf-8',
            )
            text_path = pathlib.Path(tmp) / 'text-only.jsonl'
            text_path.write_text(
                '\n'.join(json.dumps({**row, 'top1_carz': None}) for row in pinned_rows) + '\n',
                encoding='utf-8',
            )
            out_dir = pathlib.Path(tmp) / 'out'
            config_out = pathlib.Path(tmp) / 'explicit-config.json'
            options = [
                '--alphas', '0.05,0.1,0.2',
                '--target-alpha', '0.1',
                '--delta', '0.1',
                '--out-dir', str(out_dir),
            ]
            code = cf.main(['--input', str(text_path), *options, '--config-out', str(config_out)])
            self.assertEqual(code, 0)

            cfg = json.loads((out_dir / 'newsroom_config.json').read_text(encoding='utf-8'))
            self.assertEqual(
                set(cfg),
                {'abstention_logit_floor', 'relevance_cutoff_min_keep'},
            )
            self.assertGreaterEqual(cfg['abstention_logit_floor'], cf.LOGIT_FLOOR_MIN)
            self.assertLessEqual(cfg['abstention_logit_floor'], cf.LOGIT_FLOOR_MAX)
            self.assertEqual(cfg['relevance_cutoff_min_keep'], 0)
            self.assertEqual(json.loads(config_out.read_text(encoding='utf-8')), cfg)

            cal_json = json.loads((out_dir / 'calibration.json').read_text(encoding='utf-8'))
            self.assertTrue(cal_json['feasible'])
            self.assertTrue(cal_json['score_scale_pinned'])
            self.assertEqual(len(cal_json['pipeline_hash']), 64)
            self.assertNotEqual(cal_json['pipeline_hash'], legacy_json['pipeline_hash'])
            he = cal_json['heldout_evaluation']
            self.assertGreaterEqual(he['no_answer_abstention_rate'], 0.8)
            self.assertLessEqual(he['answerable_false_abstention_rate'], 0.03)

            report_md = (out_dir / 'report.md').read_text(encoding='utf-8')
            self.assertIn(cal_json['pipeline_hash'], report_md)
            self.assertIn('Held-out empirical No-Answer FPR', report_md)

            # A report-only run removes the deployable config left in the reused directory.
            self.assertEqual(cf.main(['--input', str(sample_path), *options]), 0)
            historical = json.loads((out_dir / 'calibration.json').read_text(encoding='utf-8'))
            self.assertTrue(historical['feasible'])
            self.assertTrue(historical['score_scale_pinned'])
            self.assertIsNone(historical['newsroom_config'])
            self.assertFalse((out_dir / 'newsroom_config.json').exists())
            self.assertIn('Historical visual CARZ calibration',
                          (out_dir / 'report.md').read_text(encoding='utf-8'))

            err_buf = io.StringIO()
            with contextlib.redirect_stderr(err_buf):
                code = cf.main(['--input', str(sample_path), *options, '--config-out', str(config_out)])
            self.assertEqual(code, 2)
            self.assertFalse(config_out.exists())
            self.assertIn('Use text-only calibration data or omit --config-out', err_buf.getvalue())

            # Mixed hash JSONL exits with code 2 (refusal).
            mixed_path = pathlib.Path(tmp) / 'mixed.jsonl'
            lines = sample_path.read_text(encoding='utf-8').splitlines()[:4]
            row0 = json.loads(lines[0])
            row1 = json.loads(lines[1])
            row1['pipeline']['top_k'] = 25
            mixed_path.write_text(json.dumps(row0) + '\n' + json.dumps(row1) + '\n', encoding='utf-8')
            err_buf = io.StringIO()
            with contextlib.redirect_stderr(err_buf):
                refusal_code = cf.main(['--input', str(mixed_path)])
            self.assertEqual(refusal_code, 2)
            self.assertIn('mixed_pipeline_hash', err_buf.getvalue())


if __name__ == '__main__':
    unittest.main()
