"""Deterministic, GPU-free contract tests for the unified single-H100 inference server."""
import ast
import asyncio
import base64
from datetime import datetime
import importlib.util
import json
import math
import os
import pathlib
import re
import shlex
import struct
import sys
import threading
import types
import unittest
from unittest.mock import AsyncMock, patch

HERE = pathlib.Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import embedding_api as emb  # noqa: E402
import inference_h100_core as core  # noqa: E402
import reranker_api as rr  # noqa: E402
from inference_h100_core import Lane  # noqa: E402

TOKEN = 'placeholder-token'
RERANKER = 'Qwen/Qwen3-Reranker-4B'


class FakeClock:
    def __init__(self):
        self.now = 1000.0

    def __call__(self):
        return self.now

    def advance_ms(self, ms):
        self.now += ms / 1000.0


def f32(value):
    return struct.unpack('<f', struct.pack('<f', value))[0]


def unit_vector(seed):
    """A deterministic 768-d vector whose values are exactly representable as float32."""
    raw = [f32(math.sin(seed * 31 + i)) for i in range(emb.DIMENSIONS)]
    norm = math.sqrt(sum(v * v for v in raw))
    return [f32(v / norm) for v in raw]


def cosine(a, b):
    dot = math.fsum(x * y for x, y in zip(a, b))
    return dot / (math.sqrt(math.fsum(x * x for x in a)) * math.sqrt(math.fsum(y * y for y in b)))


def embed_entries(count, tokens):
    return [('text', f'text-{index}', tokens) for index in range(count)]


def finish_score(steps):
    """Drain a scoring iterator for numerical parity tests."""
    while True:
        try:
            next(steps)
        except StopIteration as done:
            return done.value


class ModalInvalidError(Exception):
    pass


def load_entrypoint(env=None, *, supports_routing=True):
    """Import inference_h100.py with an in-memory Modal recorder; never launches compute."""
    recorded = {'cls': [], 'function': [], 'concurrent': [], 'method': [], 'volume': []}

    class FakeImage:
        def __init__(self):
            self.env_vars = {}
            self.build_steps = []

        def env(self, mapping):
            self.env_vars.update(mapping)
            return self

        def pip_install(self, *packages, **kwargs):
            self.build_steps.append(('pip_install', (packages, kwargs)))
            return self

        def run_commands(self, *commands, **kwargs):
            self.build_steps.append(('run_commands', commands))
            return self

        def run_function(self, function, **kwargs):
            self.build_steps.append(('run_function', function))
            return self

        def __getattr__(self, _name):
            return lambda *args, **kwargs: self

    class FakeApp:
        def __init__(self, name):
            self.name = name

        def cls(self, *, routing_region=None, **kwargs):
            if routing_region is not None:
                kwargs['routing_region'] = routing_region
            recorded['cls'].append(kwargs)
            return lambda target: target

        def function(self, *, routing_region=None, **kwargs):
            if routing_region is not None:
                kwargs['routing_region'] = routing_region
            recorded['function'].append(kwargs)
            return lambda target: target

    class LegacyApp(FakeApp):
        def cls(self, **kwargs):
            return super().cls(**kwargs)

    def method(**kwargs):
        return lambda fn: (recorded['method'].append(fn.__name__) or fn)

    fake_modal = types.ModuleType('modal')
    fake_modal.exception = types.SimpleNamespace(InvalidError=ModalInvalidError)
    fake_modal.App = FakeApp if supports_routing else LegacyApp
    fake_modal.Cron = lambda expression: expression
    fake_modal.Image = types.SimpleNamespace(debian_slim=lambda **kwargs: FakeImage())
    fake_modal.Secret = types.SimpleNamespace(from_name=lambda name, **kwargs: (name, kwargs))
    fake_modal.enter = lambda **kwargs: (lambda fn: fn)
    fake_modal.method = method
    fake_modal.concurrent = lambda **kwargs: (recorded['concurrent'].append(kwargs) or (lambda fn: fn))
    fake_modal.asgi_app = lambda **kwargs: (lambda fn: fn)

    def volume_from_name(name, **kwargs):
        volume = types.SimpleNamespace(name=name, options=kwargs, commits=0)
        recorded['volume'].append(volume)
        return volume

    fake_modal.Volume = types.SimpleNamespace(from_name=volume_from_name)
    spec = importlib.util.spec_from_file_location('inference_h100_under_test', HERE / 'inference_h100.py')
    module = importlib.util.module_from_spec(spec)
    with patch.dict(os.environ, env or {}, clear=False), patch.dict(sys.modules, {'modal': fake_modal}):
        spec.loader.exec_module(module)
    return module, recorded


class GpuImageTest(unittest.TestCase):
    def test_all_attention_and_precision_modes_build_with_pinned_abi_checks(self):
        for attention, expected_torch, expected_vision, flash_import in (
            ('sdpa', '2.8.0', '0.23.0', None),
            ('fa2', '2.8.0', '0.23.0', 'flash_attn'),
            ('fa3', '2.9.1', '0.24.1', 'flash_attn_interface'),
        ):
            for precision in ('bf16', 'fp8'):
                with self.subTest(attention=attention, precision=precision), patch.dict(os.environ, clear=True):
                    _, recorded = load_entrypoint({'RERANKER_ATTN': attention, 'RERANKER_QUANT': precision})
                    (gpu_cls,) = recorded['cls']
                    steps = gpu_cls['image'].build_steps
                    self.assertEqual([kind for kind, _ in steps[:2]], ['pip_install', 'run_commands'],
                                     'Resolve all GPU dependencies together, then check the ABI')
                    self.assertTrue(all(kind == 'run_function' for kind, _ in steps[2:]))
                    packages, install_options = steps[0][1]
                    self.assertEqual(install_options.get('extra_index_url'), 'https://download.pytorch.org/whl/cu126')
                    for package in packages:
                        self.assertRegex(package, r'^(?:[\w-]+==[\w.+]+|'
                                                  r'[\w-]+ @ https://[^ ]+\.whl#sha256=[a-f0-9]{64})$')
                    self.assertIn(f'torch=={expected_torch}+cu126', packages)
                    self.assertIn(f'torchvision=={expected_vision}+cu126', packages)
                    torchao = '0.15.0' if attention == 'fa3' else '0.13.0'
                    self.assertEqual({p for p in packages if p.startswith('torchao')},
                                     {f'torchao=={torchao}+cu126'} if precision == 'fp8' else set())
                    if flash_import:
                        wheel_version = 'flash_attn-2.8.3+' if attention == 'fa2' else 'flash_attn_3-3.0.1-'
                        self.assertTrue(any(wheel_version in package for package in packages))

                    (check_command,) = steps[1][1]
                    *env, python, flag, script = shlex.split(check_command)
                    self.assertTrue({'HF_HUB_OFFLINE=1', 'TRANSFORMERS_OFFLINE=1'} <= set(env))
                    self.assertEqual((python, flag), ('python', '-c'))
                    imports = set()
                    for node in ast.parse(script).body:
                        if isinstance(node, ast.Import):
                            imports.update(alias.name for alias in node.names)
                        elif isinstance(node, ast.ImportFrom):
                            imports.update(f'{node.module}.{alias.name}' for alias in node.names)
                    self.assertTrue({'torch', 'torchvision', 'transformers', 'sentence_transformers',
                                     'transformers.PreTrainedModel'} <= imports)
                    self.assertEqual('torchao' in imports, precision == 'fp8')
                    self.assertEqual('torch.ops.loaded_libraries' in script, precision == 'fp8')
                    if flash_import:
                        self.assertIn(flash_import, imports)
                    if attention == 'fa3':
                        self.assertTrue({'flash_attn_interface.flash_attn_func',
                                         'flash_attn_interface.flash_attn_varlen_func',
                                         'flash_attn_interface.flash_attn_with_kvcache'} <= imports)
                    self.assertIn(expected_torch + '+cu126', script)
                    self.assertIn(expected_vision + '+cu126', script)


class OneGpuGuardTest(unittest.TestCase):
    def test_more_than_one_container_is_refused(self):
        for low, high in ((1, 2), (2, 2), (0, 8)):
            with self.subTest(low=low, high=high), self.assertRaisesRegex(ValueError, 'ceiling'):
                core.validate_container_limits(low, high)
        for low, high in ((0, 0), (1, 0), (-1, 1), (2, 1)):
            with self.subTest(low=low, high=high), self.assertRaises(ValueError):
                core.validate_container_limits(low, high)
        self.assertEqual(core.validate_container_limits(1, 1), (1, 1))
        self.assertEqual(core.validate_container_limits(0, 1), (0, 1))
        with self.assertRaises(ValueError):
            core.validate_container_limits('1', 1)

    def test_entrypoint_rejects_counts_fallbacks_and_unknown_gpus(self):
        for spec in ('H100:2', 'L40S:2', 'H100:1', 'A100', 'H100,L4', ''):
            with self.subTest(spec=spec), self.assertRaisesRegex(ValueError, 'INFERENCE_GPU'):
                load_entrypoint({'INFERENCE_GPU': spec})

    def test_entrypoint_checks_reranker_gpu_compatibility(self):
        for sku, key, value in (
            ('A100-40GB', 'RERANKER_QUANT', 'fp8'),
            ('A100-40GB', 'RERANKER_ATTN', 'fa3'),
            ('L40S', 'RERANKER_ATTN', 'fa3'),
            ('L4', 'RERANKER_ATTN', 'fa3'),
        ):
            with self.subTest(sku=sku, key=key), self.assertRaisesRegex(ValueError, key):
                load_entrypoint({'INFERENCE_GPU': sku, key: value})
        for sku in ('H100', 'L40S', 'L4'):
            with self.subTest(sku=sku):
                load_entrypoint({'INFERENCE_GPU': sku, 'RERANKER_QUANT': 'fp8'})

    def test_entrypoint_pins_one_h100_and_refuses_a_larger_ceiling(self):
        module, recorded = load_entrypoint()
        (cls,) = recorded['cls']
        self.assertEqual((cls['gpu'], cls['min_containers'], cls['max_containers']), ('H100', 1, 1))
        self.assertEqual(module.RERANKER_MODEL, RERANKER)
        self.assertEqual(module.RERANKER_QUANT, 'bf16')
        self.assertEqual(sorted(recorded['method']), ['classify', 'embed', 'metrics', 'rerank', 'rerank_multimodal'])
        (gateway,) = recorded['function']
        self.assertEqual(gateway['secrets'][0][1], {'required_keys': ['INFERENCE_API_KEY']})
        for ceiling in ('2', '4'):
            with self.subTest(ceiling=ceiling), self.assertRaisesRegex(ValueError, 'ceiling'):
                load_entrypoint({'INFERENCE_MAX_CONTAINERS': ceiling})
        with self.assertRaises(ValueError):
            load_entrypoint({'RERANKER_MODEL': 'BAAI/bge-reranker-v2-m3'})
        with self.assertRaises(ValueError):
            load_entrypoint({'RERANKER_QUANT': 'fp16'})
        module, _ = load_entrypoint({'RERANKER_MODEL': 'Qwen/Qwen3-Reranker-0.6B', 'RERANKER_QUANT': 'fp8'})
        self.assertEqual(module.RERANKER_QUANT, 'fp8')


class DeployEnvTest(unittest.TestCase):
    def test_warm_window_reconciles_the_gateway_gpu_pool(self):
        env = {'INFERENCE_WARM_WINDOW_UTC': '00:05-08:00', 'INFERENCE_PREWARM_MINUTES': '10'}
        module, recorded = load_entrypoint(env)
        (gpu_cls,) = recorded['cls']
        self.assertEqual((gpu_cls['min_containers'], gpu_cls['max_containers']), (0, 1))
        _, controller = recorded['function']
        self.assertEqual(controller['schedule'], '* * * * *')
        self.assertIsNone(controller.get('gpu'))
        for key, value in env.items():
            self.assertEqual(controller['image'].env_vars[key], value)

        with patch.object(module, 'Inference') as inference, patch.object(module, 'datetime') as clock:
            for timestamp, expected in (
                ('2026-12-03T23:54:59+00:00', 0),
                ('2026-12-03T23:55:00+00:00', 1),
                ('2026-12-04T00:05:00+00:00', 1),
                ('2026-12-04T07:59:59+00:00', 1),
                ('2026-12-04T08:00:00+00:00', 0),
            ):
                with self.subTest(timestamp=timestamp):
                    inference.reset_mock()
                    clock.now.return_value = datetime.fromisoformat(timestamp)
                    module.reconcile_warm_window()
                    inference.assert_called_once_with()
                    inference.return_value.update_autoscaler.assert_called_once_with(
                        min_containers=expected, max_containers=1)

    def test_warm_window_rejects_invalid_or_always_warm_configuration(self):
        for window, lead, key in (
            ('24:00-08:00', '10', 'INFERENCE_WARM_WINDOW_UTC'),
            ('08:00-08:00', '10', 'INFERENCE_WARM_WINDOW_UTC'),
            ('08:00-20:00', '0', 'INFERENCE_PREWARM_MINUTES'),
            ('08:00-20:00', 'ten', 'INFERENCE_PREWARM_MINUTES'),
            ('00:05-23:55', '10', 'INFERENCE_PREWARM_MINUTES'),
        ):
            with self.subTest(window=window, lead=lead), self.assertRaisesRegex(ValueError, key):
                load_entrypoint({'INFERENCE_WARM_WINDOW_UTC': window, 'INFERENCE_PREWARM_MINUTES': lead})

    def test_placement_is_independent_and_opt_in_for_gateway_and_gpu(self):
        cases = (
            ({}, {}),
            ({'INFERENCE_REGION': '', 'INFERENCE_ROUTING_REGION': '  '}, {}),
            ({'INFERENCE_REGION': ' eu '}, {'region': 'eu'}),
            ({'INFERENCE_ROUTING_REGION': 'eu-west'}, {'routing_region': 'eu-west'}),
            ({'INFERENCE_REGION': 'eu', 'INFERENCE_ROUTING_REGION': 'eu-west'},
             {'region': 'eu', 'routing_region': 'eu-west'}),
        )
        for env, expected in cases:
            with self.subTest(env=env), patch.dict(os.environ, clear=False):
                os.environ.pop('INFERENCE_REGION', None)
                os.environ.pop('INFERENCE_ROUTING_REGION', None)
                _, recorded = load_entrypoint(env)
                for (options,) in (recorded['cls'], recorded['function']):
                    self.assertEqual({key: options[key] for key in ('region', 'routing_region')
                                      if key in options}, expected)

    def test_legacy_sdk_can_pin_compute_but_rejects_routing(self):
        _, recorded = load_entrypoint({'INFERENCE_REGION': 'eu', 'INFERENCE_ROUTING_REGION': ''},
                                      supports_routing=False)
        self.assertEqual(recorded['cls'][0]['region'], 'eu')
        with self.assertRaisesRegex(RuntimeError, r'INFERENCE_ROUTING_REGION.*modal==1\.6\.1'):
            load_entrypoint({'INFERENCE_ROUTING_REGION': 'eu-west'}, supports_routing=False)

    CORE_OVERRIDES = {
        'MM_ASPECT_VERIFY': 'on',
        'MM_ASPECT_TOP_K': '12',
        'MM_ASPECT_IMAGE_EDGE': '768',
        'MM_ASPECT_LAMBDA': '0.5',
        'MM_ASPECT_THETA': '-0.25',
        'MM_ASPECT_INSTRUCTION': 'Check whether the named entity appears in the photo.',
        'MM_WEAK_CAPTION_IMAGE_ONLY': 'on',
        'MM_IMAGE_MAX_EDGE': '320',
        'INFERENCE_PRIORITIZE_SEARCH': '1',
        'INFERENCE_SLICE_TARGET_MS': '35',
        'INFERENCE_BULK_TEXT_MAX_ITEMS': '128',
        'INFERENCE_BULK_RPC_LIMIT': '12',
    }

    def test_core_overrides_reach_both_images(self):
        module, recorded = load_entrypoint(self.CORE_OVERRIDES)
        (gpu_cls,) = recorded['cls']
        (gateway,) = recorded['function']
        self.assertEqual(module.SCHEDULER_CONFIG.slice_target_ms, 35)
        self.assertEqual(module.SCHEDULER_CONFIG.bulk_text_max_units, 128)
        self.assertEqual(module.SCHEDULER_CONFIG.bulk_rpc_limit, 12)
        for key, value in self.CORE_OVERRIDES.items():
            with self.subTest(key=key):
                self.assertEqual(module.DEPLOY_ENV[key], value)
                self.assertEqual(gpu_cls['image'].env_vars[key], value)
                self.assertEqual(gateway['image'].env_vars[key], value)

    def test_every_core_env_key_is_forwarded(self):
        source = ast.parse((HERE / 'inference_h100_core.py').read_text(encoding='utf-8'))
        # Include literal keys passed through helpers like _env_switch and number as well as
        # direct reads. AST string constants exclude mentions in comments and longer docstrings.
        core_keys = {
            node.value for node in ast.walk(source)
            if isinstance(node, ast.Constant) and isinstance(node.value, str)
            and re.fullmatch(r'(?:MM|RERANKER)_[A-Z0-9_]+', node.value)
        }
        module, _ = load_entrypoint(self.CORE_OVERRIDES)
        self.assertEqual(core_keys - module.DEPLOY_ENV.keys(), set(),
                         'Forward each core env key and exercise it with a valid deploy value')

    def test_invalid_core_overrides_fail_at_import(self):
        for key, value in {
            'MM_ASPECT_VERIFY': 'yes',
            'MM_ASPECT_TOP_K': '33',
            'MM_ASPECT_IMAGE_EDGE': '255',
            'MM_ASPECT_LAMBDA': '-1',
            'MM_ASPECT_THETA': 'nan',
            'MM_ASPECT_INSTRUCTION': ' ',
            'MM_WEAK_CAPTION_IMAGE_ONLY': 'yes',
            'INFERENCE_PRIORITIZE_SEARCH': 'yes',
            'INFERENCE_SLICE_TARGET_MS': 'nan',
            'INFERENCE_BULK_TEXT_MAX_ITEMS': '129',
            'INFERENCE_BULK_RPC_LIMIT': '0',
        }.items():
            with self.subTest(key=key), self.assertRaisesRegex(ValueError, key):
                load_entrypoint({key: value})

    def test_unset_core_overrides_leave_core_defaults_in_charge(self):
        with patch.dict(os.environ, clear=True):
            module, _ = load_entrypoint()
        self.assertEqual(module.DEPLOY_ENV['MM_IMAGE_MAX_EDGE'], '512')
        self.assertEqual(module.DEPLOY_ENV['INFERENCE_PRIORITIZE_SEARCH'], '0')
        self.assertEqual(module.SCHEDULER_CONFIG.bulk_rpc_limit, 8)
        self.assertFalse((self.CORE_OVERRIDES.keys() - {'MM_IMAGE_MAX_EDGE', 'INFERENCE_PRIORITIZE_SEARCH'})
                         & module.DEPLOY_ENV.keys())


class BucketingTest(unittest.TestCase):
    def test_bucket_lengths(self):
        self.assertEqual([core.bucket_length(n) for n in (1, 64, 65, 128, 129, 256, 300, 384, 400, 512, 513, 640)],
                         [64, 64, 128, 128, 256, 256, 384, 384, 512, 512, 640, 640])
        self.assertEqual((core.bucket_length(641), core.bucket_length(768), core.bucket_length(769)),
                         (768, 768, 896))
        self.assertEqual((core.bucket_length(1024), core.bucket_length(1025)), (1024, 1152))

    def test_microbatches_group_by_bucket_sorted_and_split_by_budget(self):
        lengths = [500, 60, 130, 62, 100, 120, 510, 61]
        batches = core.plan_microbatches(lengths, 512)
        self.assertEqual(sorted(i for batch in batches for i in batch), list(range(len(lengths))))
        for batch in batches:
            bucket = core.bucket_length(max(lengths[i] for i in batch))
            self.assertEqual({core.bucket_length(lengths[i]) for i in batch}, {bucket})
            self.assertTrue(len(batch) == 1 or len(batch) * bucket <= 512)
            self.assertEqual([lengths[i] for i in batch], sorted(lengths[i] for i in batch))
        self.assertEqual(batches, [[1, 7, 3], [4, 5], [2], [0], [6]])
        self.assertEqual(core.plan_microbatches([100] * 10, 512), [[0, 1, 2, 3], [4, 5, 6, 7], [8, 9]])
        self.assertEqual(core.plan_microbatches([2000], 64), [[0]])
        with self.assertRaises(ValueError):
            core.plan_microbatches([1], 0)

class SchedulerTest(unittest.IsolatedAsyncioTestCase):
    def make(self, **overrides):
        self.clock = FakeClock()
        values = dict(bulk_token_budget_initial=512, bulk_token_budget_min=128, bulk_token_budget_cap=512)
        values.update(overrides)
        return core.PriorityScheduler(clock=self.clock, config=core.SchedulerConfig(**values))

    async def test_strict_priority_lets_l0_jump_ahead_of_queued_bulk(self):
        scheduler = self.make()
        for _ in range(3):
            scheduler.submit_embed(Lane.L2, embed_entries(2, 100))
        scheduler.submit_embed(Lane.L1, embed_entries(1, 100))
        scheduler.submit_score(Lane.L1, ['classify'])
        scheduler.submit_score(Lane.L0, ['rerank'])
        scheduler.submit_embed(Lane.L0, embed_entries(1, 20))
        order = []
        while (piece := scheduler.next_slice()) is not None:
            order.append((piece.lane, piece.kind))
            scheduler.finish_slice(piece, [None] * len(piece.units), 0.001)
        self.assertEqual([lane for lane, _ in order],
                         [Lane.L0, Lane.L0, Lane.L1, Lane.L1, Lane.L2, Lane.L2])
        self.assertEqual(order[0], (Lane.L0, 'score'))  # first-come within the lane
        # Six bulk texts of one bucket pool across the three requests: four rows fit 512 tokens.
        self.assertEqual(order[-1], (Lane.L2, 'embed'))

    async def test_bulk_slices_pool_across_requests_by_bucket_and_obey_the_budget(self):
        scheduler = self.make()
        scheduler.submit_embed(Lane.L2, [('text', 'a', 100), ('text', 'b', 300)])
        scheduler.submit_embed(Lane.L2, [('text', 'c', 120), ('text', 'd', 310)])
        scheduler.submit_embed(Lane.L2, embed_entries(8, 90))
        slices = []
        while (piece := scheduler.next_slice()) is not None:
            slices.append(piece)
            scheduler.finish_slice(piece, [None] * len(piece.units), 0.001)
        sizes = [(piece.key[1], len(piece.units)) for piece in slices]
        # The oldest unit picks the bucket. Bucket 128 pools a, c and the 90-token texts from three
        # requests, four 128-padded rows per 512-token slice; two 384-padded rows would need 768.
        self.assertEqual(sizes, [(128, 4), (384, 1), (384, 1), (128, 4), (128, 2)])
        self.assertEqual({'a', 'c'} <= set(slices[0].payloads), True)
        for piece in slices:
            self.assertLessEqual(piece.padded_tokens, 512)
            tokens = [unit.tokens for unit in piece.units]
            self.assertEqual(tokens, sorted(tokens))
        payloads = [p for piece in slices for p in piece.payloads]
        self.assertEqual(sorted(payloads), sorted(['a', 'b', 'c', 'd'] + [f'text-{i}' for i in range(8)]))

    async def test_modalities_never_share_a_micro_batch(self):
        scheduler = self.make()
        scheduler.submit_embed(Lane.L2, [('text', 't', 100), ('image', 'i', 100), ('joint', 'j', 100)])
        keys = []
        while (piece := scheduler.next_slice()) is not None:
            keys.append(piece.key[0])
            scheduler.finish_slice(piece, [None], 0.001)
        self.assertEqual(keys, ['text', 'image', 'joint'])

    async def test_results_return_in_input_order_across_slices(self):
        scheduler = self.make()
        future = scheduler.submit_embed(Lane.L2, [('text', 'long', 500), ('text', 'short', 10), ('text', 'mid', 200)])
        while (piece := scheduler.next_slice()) is not None:
            scheduler.finish_slice(piece, [f'v:{p}' for p in piece.payloads], 0.001)
        self.assertEqual(await future, ['v:long', 'v:short', 'v:mid'])

    async def test_l2_overflow_raises_overloaded_with_retry_after(self):
        scheduler = self.make(l2_queue_cap_units=4)
        scheduler.submit_embed(Lane.L2, embed_entries(3, 100))
        scheduler.submit_embed(Lane.L2, embed_entries(1, 100))
        with self.assertRaises(core.Overloaded) as raised:
            scheduler.submit_embed(Lane.L2, embed_entries(1, 100))
        self.assertIsInstance(raised.exception.retry_after, int)
        self.assertTrue(1 <= raised.exception.retry_after <= 30)
        self.assertEqual(scheduler.backpressure_429_total, 1)
        self.assertEqual(scheduler.queue_depth(Lane.L2), 4)  # the refused request queued nothing
        scheduler.submit_embed(Lane.L0, embed_entries(8, 100))  # live work is never refused
        scheduler.submit_embed(Lane.L1, embed_entries(8, 100))
        self.assertEqual(scheduler.backpressure_429_total, 1)

    async def test_cancelled_requests_free_queue_capacity(self):
        scheduler = self.make(l2_queue_cap_units=2)
        future = scheduler.submit_embed(Lane.L2, embed_entries(2, 100))
        future.cancel()
        scheduler.submit_embed(Lane.L2, embed_entries(2, 100))
        self.assertEqual(scheduler.backpressure_429_total, 0)

    async def test_aimd_halves_the_bulk_budget_when_l0_waits_over_10ms_then_recovers(self):
        scheduler = self.make(bulk_token_budget_initial=8192, bulk_token_budget_min=640,
                              bulk_token_budget_cap=8192, l0_wait_target_ms=10.0)
        scheduler.submit_embed(Lane.L0, embed_entries(1, 20))
        self.clock.advance_ms(25)  # the live request waited behind an in-flight bulk slice
        piece = scheduler.next_slice()
        self.assertEqual(piece.lane, Lane.L0)
        self.assertAlmostEqual(scheduler.wait_p95_ms(Lane.L0), 25.0)
        scheduler.finish_slice(piece, [None], 0.001)
        scheduler.submit_embed(Lane.L2, embed_entries(1, 100))
        bulk = scheduler.next_slice()
        self.assertEqual(scheduler.aimd.budget, 4096)  # halved
        self.assertEqual(bulk.budget, 4096)
        scheduler.finish_slice(bulk, [None], 0.001)
        # Fast live traffic afterwards only lets the loop recover.
        for _ in range(3):
            scheduler.submit_embed(Lane.L0, embed_entries(1, 20))
            scheduler.finish_slice(scheduler.next_slice(), [None], 0.001)
            scheduler.submit_embed(Lane.L2, embed_entries(1, 100))
            scheduler.finish_slice(scheduler.next_slice(), [None], 0.001)
        self.assertEqual(scheduler.aimd.budget, int(int(int(4096 * 1.1) * 1.1) * 1.1))
        self.assertLessEqual(scheduler.aimd.budget, 8192)

    async def test_l0_waiting_behind_l0_does_not_throttle_bulk_budget(self):
        scheduler = self.make(bulk_token_budget_initial=16384, bulk_token_budget_min=8192,
                              bulk_token_budget_cap=32768, l0_wait_target_ms=50.0)
        # First L0 runs cleanly (0ms wait), second L0 waits 120ms behind that L0 rerank.
        scheduler.submit_embed(Lane.L0, embed_entries(1, 20))
        scheduler.finish_slice(scheduler.next_slice(), [None], 0.120)
        scheduler.submit_embed(Lane.L0, embed_entries(1, 20))
        self.clock.advance_ms(120)
        scheduler.finish_slice(scheduler.next_slice(), [None], 0.010)
        # Bulk budget must NOT be halved because L0 waited behind L0, not L2.
        scheduler.submit_embed(Lane.L2, embed_entries(1, 100))
        bulk = scheduler.next_slice()
        self.assertGreaterEqual(scheduler.aimd.budget, 16384)
        self.assertGreaterEqual(bulk.budget, 16384)

    async def test_default_bulk_floor_prevents_single_passage_starvation(self):
        scheduler = core.PriorityScheduler()
        self.assertGreaterEqual(scheduler.config.bulk_token_budget_min, 8192)
        self.assertGreaterEqual(scheduler.bulk_budget(), 8192)

    async def test_sparse_l2_mixed_lengths_coalesce_within_budget(self):
        scheduler = self.make(bulk_token_budget_initial=8192, bulk_token_budget_min=8192,
                              bulk_token_budget_cap=8192)
        scheduler.submit_embed(Lane.L2, [
            ('text', 'a', 100), ('text', 'b', 220), ('text', 'c', 360),
            ('text', 'd', 490), ('text', 'e', 600),
        ])
        piece = scheduler.next_slice()
        self.assertEqual(len(piece.units), 5)
        self.assertEqual(piece.padded_tokens, 5 * 640)
        self.assertIsNone(scheduler.next_slice())

    async def test_l2_slice_caps_bucket_widening_once_batch_is_substantial(self):
        scheduler = self.make(bulk_token_budget_initial=32768, bulk_token_budget_min=16384,
                              bulk_token_budget_cap=65536)
        # 20 short passages (bucket 128) + 2 long outliers (bucket 640): once >=16 items are
        # packed, the slice must not widen max_bucket past 2*128=256 and pad short items to 640.
        entries = [('text', f's{i}', 100) for i in range(20)] + [('text', f'l{i}', 600) for i in range(2)]
        scheduler.submit_embed(Lane.L2, entries)
        first = scheduler.next_slice()
        self.assertEqual(len(first.units), 20)
        self.assertEqual(first.padded_tokens, 20 * 128)
        second = scheduler.next_slice()
        self.assertEqual(len(second.units), 2)
        self.assertEqual(second.padded_tokens, 2 * 640)

    async def test_budget_is_trimmed_to_the_micro_batch_time_target(self):
        scheduler = self.make(bulk_token_budget_initial=8192, bulk_token_budget_min=640,
                              bulk_token_budget_cap=8192, slice_target_ms=15.0)
        scheduler.submit_embed(Lane.L2, embed_entries(64, 128))  # 8192 padded tokens
        piece = scheduler.next_slice()
        self.assertEqual(piece.padded_tokens, 8192)
        scheduler.finish_slice(piece, [None] * len(piece.units), 0.100)  # 81.92 tokens per ms
        self.assertEqual(scheduler.bulk_budget(), int(8192 / 100.0 * 15.0))

    async def test_small_bulk_slice_does_not_collapse_throughput_estimate(self):
        scheduler = self.make(bulk_token_budget_initial=8192, bulk_token_budget_min=640,
                              bulk_token_budget_cap=8192, slice_target_ms=50.0)
        # Fewer than 4 units carry fixed eager overhead and must not trap bulk_budget at the floor.
        scheduler.submit_embed(Lane.L2, embed_entries(1, 640))
        piece = scheduler.next_slice()
        scheduler.finish_slice(piece, [None], 0.100)
        self.assertEqual(scheduler.bulk_budget(), 8192)

    async def test_bulk_budget_defaults_to_text_and_keeps_the_text_floor(self):
        scheduler = core.PriorityScheduler(clock=FakeClock())
        self.assertEqual(scheduler.bulk_budget(), scheduler.bulk_budget('text'))
        self.assertGreaterEqual(scheduler.bulk_budget(), scheduler.config.bulk_token_budget_min)

    async def test_default_bulk_image_and_joint_slices_hold_at_most_16_items(self):
        scheduler = core.PriorityScheduler(clock=FakeClock())
        for modality in ('image', 'joint'):
            scheduler.submit_embed(Lane.L2, [(modality, index, 256) for index in range(64)])
            sizes = []
            while (piece := scheduler.next_slice()) is not None:
                self.assertEqual(piece.key[0], modality)
                sizes.append(len(piece.units))
                scheduler.finish_slice(piece, [None] * len(piece.units), 0.01)
            self.assertEqual(sizes, [16, 16, 16, 16])
        scheduler.submit_embed(Lane.L2, embed_entries(64, 200))  # text is not item-capped
        self.assertEqual(len(scheduler.next_slice().units), 64)

    async def test_image_throughput_never_resizes_text_slices_and_image_floor_is_4096(self):
        scheduler = self.make(bulk_token_budget_initial=65536, bulk_token_budget_min=16384,
                              bulk_token_budget_cap=65536, slice_target_ms=150.0)
        scheduler.submit_embed(Lane.L2, [('image', index, 256) for index in range(16)])
        piece = scheduler.next_slice()
        scheduler.finish_slice(piece, [None] * 16, 4.0)  # a very slow image slice: ~1 token per ms
        self.assertEqual(scheduler.bulk_budget('image'), 4096)
        self.assertEqual(scheduler.bulk_budget('joint'), 4096)
        self.assertEqual(scheduler.bulk_budget(), 65536)  # text keeps its own (unmeasured) estimate
        scheduler.submit_embed(Lane.L2, embed_entries(64, 600))  # 40,960 padded tokens
        piece = scheduler.next_slice()
        scheduler.finish_slice(piece, [None] * 64, 1.0)  # 40.96 text tokens per ms
        self.assertEqual(scheduler.bulk_budget('text'), 16384)  # trimmed, then held at the text floor
        self.assertEqual(scheduler.bulk_budget('image'), 4096)

    async def test_bulk_slice_target_and_item_cap_preserve_l0_dispatch(self):
        for env, target, cap, expected in (
                ({}, 50, 64, 64),
                ({'INFERENCE_BULK_TEXT_MAX_ITEMS': '128'}, 50, 128, 100),
                ({'INFERENCE_SLICE_TARGET_MS': '20', 'INFERENCE_BULK_TEXT_MAX_ITEMS': '128'}, 20, 128, 40)):
            with self.subTest(env=env):
                clock = FakeClock()
                config = core.scheduler_config_from_env(env)
                config.bulk_token_budget_initial = config.bulk_token_budget_cap
                scheduler = core.PriorityScheduler(clock=clock, config=config)
                self.assertEqual(config.slice_target_ms, target)
                self.assertEqual(config.bulk_text_max_units, cap)
                # A simulated 1280 padded tokens/ms makes the target bind at 100 or 40 items.
                scheduler.submit_embed(Lane.L2, embed_entries(64, 600))
                first = scheduler.next_slice()
                scheduler.submit_score(Lane.L0, ['live-rerank'])
                clock.advance_ms(first.padded_tokens / 1280)
                scheduler.finish_slice(first, [None] * len(first.units), first.padded_tokens / 1280000)
                self.assertEqual(scheduler.next_slice().lane, Lane.L0)
                scheduler.submit_embed(Lane.L2, embed_entries(128, 600))
                clock.advance_ms(config.l2_starvation_ms)
                scheduler.submit_score(Lane.L0, ['live-rerank-2'])
                promoted = scheduler.next_slice()
                self.assertEqual(promoted.lane, Lane.L2)
                self.assertEqual(len(promoted.units), expected)
                self.assertEqual(scheduler.next_slice().lane, Lane.L0)

    async def test_run_loop_serves_l0_before_queued_bulk_and_returns_results(self):
        calls = []

        async def execute(piece):
            calls.append((piece.lane, len(piece.units)))
            return [[float(unit.index)] for unit in piece.units]

        frontend = core.InferenceFrontend(execute, config=core.SchedulerConfig(
            bulk_token_budget_initial=512, bulk_token_budget_min=128, bulk_token_budget_cap=512))
        items = lambda n: [{'type': 'text', 'text': 'x' * 30} for _ in range(n)]  # noqa: E731
        bulk_a = asyncio.create_task(frontend.embed(items(6), Lane.L2))
        bulk_b = asyncio.create_task(frontend.embed(items(6), Lane.L2))
        live = asyncio.create_task(frontend.embed(items(1), Lane.L0))
        vectors = await asyncio.gather(live, bulk_a, bulk_b)
        frontend.close()
        self.assertEqual(calls[0][0], Lane.L0)
        self.assertTrue(all(lane is Lane.L2 for lane, _ in calls[1:]))
        self.assertEqual([len(v) for v in vectors], [1, 6, 6])
        self.assertEqual(vectors[1], [[float(i)] for i in range(6)])

    async def test_encode_overtakes_suspended_rerank_and_cancellation_drops_remaining_forwards(self):
        order = []
        first_forward = asyncio.Event()
        release = asyncio.Event()

        def score():
            order.append('first forward')
            yield
            order.append('second forward')
            return [0.0]

        continuation = core.ScoreContinuation(score())

        async def execute(piece):
            (payload,) = piece.payloads
            if piece.kind == 'embed':
                order.append(payload)
                if payload == 'query':
                    rerank.cancel()
                return [payload]
            try:
                next(continuation.steps)
            except StopIteration as done:
                return [done.value]
            first_forward.set()
            await release.wait()
            return [continuation]

        scheduler = core.PriorityScheduler(execute)
        rerank = scheduler.submit_score(Lane.L0, ['rerank'])
        worker = asyncio.create_task(scheduler.run())
        try:
            await asyncio.wait_for(first_forward.wait(), 2)
            query = scheduler.submit_embed(Lane.L0, [('text', 'query', 1)])
            release.set()
            self.assertEqual(await asyncio.wait_for(query, 2), ['query'])
            self.assertEqual(order[:2], ['first forward', 'query'])
            self.assertTrue(rerank.cancelled())
            bulk = scheduler.submit_embed(Lane.L2, [('text', 'bulk', 1)])
            self.assertEqual(await asyncio.wait_for(bulk, 2), ['bulk'])
            self.assertEqual(order, ['first forward', 'query', 'bulk'])
            self.assertEqual(scheduler.queue_depth(Lane.L0), 0)
        finally:
            release.set()
            scheduler.close()
            await worker

    async def test_aged_l1_and_l2_heads_are_promoted_once_ahead_of_an_l0_burst(self):
        scheduler = self.make()
        scheduler.submit_embed(Lane.L2, embed_entries(1, 100))
        scheduler.submit_score(Lane.L1, ['alert-a'])
        scheduler.submit_score(Lane.L1, ['alert-b'])
        self.clock.advance_ms(437.5)
        for _ in range(6):
            scheduler.submit_score(Lane.L0, ['search'])
        self.assertEqual(scheduler.next_slice().lane, Lane.L0)  # 437.5 ms is still inside the bound
        self.clock.advance_ms(62.5)
        promoted = scheduler.next_slice()
        self.assertEqual((promoted.lane, promoted.payloads), (Lane.L1, ['alert-a']))
        self.assertAlmostEqual(scheduler.wait_p95_ms(Lane.L1), 500.0)
        # One promotion is never followed by another: L0 runs although alert-b is just as old.
        self.assertEqual(scheduler.next_slice().lane, Lane.L0)
        self.assertEqual(scheduler.next_slice().payloads, ['alert-b'])
        self.assertEqual(scheduler.next_slice().lane, Lane.L0)
        self.clock.advance_ms(1500)  # the rebuild head has now waited 2,000 ms
        self.assertEqual(scheduler.next_slice().lane, Lane.L2)
        self.assertEqual([scheduler.next_slice().lane for _ in range(3)], [Lane.L0] * 3)
        self.assertIsNone(scheduler.next_slice())

    async def test_fresh_lower_lanes_stay_behind_l0_and_aging_thresholds_are_configurable(self):
        scheduler = self.make(l1_starvation_ms=62.5, l2_starvation_ms=125.0)
        scheduler.submit_score(Lane.L1, ['alert'])
        scheduler.submit_embed(Lane.L2, embed_entries(1, 100))
        scheduler.submit_score(Lane.L0, ['search-1'])
        scheduler.submit_score(Lane.L0, ['search-2'])
        self.clock.advance_ms(31.25)
        self.assertEqual(scheduler.next_slice().lane, Lane.L0)
        self.clock.advance_ms(31.25)
        self.assertEqual(scheduler.next_slice().lane, Lane.L1)
        self.assertEqual(scheduler.next_slice().lane, Lane.L0)
        self.assertEqual(scheduler.next_slice().lane, Lane.L2)
        defaults = core.SchedulerConfig()
        self.assertEqual((defaults.l1_starvation_ms, defaults.l2_starvation_ms), (500.0, 2000.0))

    async def test_a_cancelled_aged_head_does_not_promote_its_lane(self):
        scheduler = self.make()
        future = scheduler.submit_score(Lane.L1, ['gone'])
        self.clock.advance_ms(600)
        future.cancel()
        scheduler.submit_score(Lane.L0, ['search'])
        self.assertEqual(scheduler.next_slice().lane, Lane.L0)

    async def test_a_failed_slice_fails_only_its_requests(self):
        scheduler = self.make()
        bad = scheduler.submit_score(Lane.L1, ['a'])
        good = scheduler.submit_score(Lane.L1, ['b'])
        scheduler.fail_slice(scheduler.next_slice(), RuntimeError('boom'))
        with self.assertRaises(RuntimeError):
            await bad
        scheduler.finish_slice(scheduler.next_slice(), ['ok'], 0.001)
        self.assertEqual(await good, ['ok'])


class AimdThrottleTest(unittest.TestCase):
    def make(self, **overrides):
        values = dict(initial=8192, floor=640, cap=16384)
        values.update(overrides)
        return core.AimdThrottle(**values)

    def test_halves_when_p95_exceeds_target_and_respects_the_floor(self):
        aimd = self.make()
        for wait in [1.0] * 19 + [30.0]:
            aimd.observe(wait)
        self.assertEqual(aimd.update(), 8192 + 819)  # p95 of 20 samples is the 19th: still healthy
        aimd = self.make()
        for wait in [1.0] * 10 + [30.0] * 10:
            aimd.observe(wait)
        self.assertEqual(aimd.update(), 4096)
        for _ in range(10):
            aimd.observe(50.0)
            aimd.update()
        self.assertEqual(aimd.budget, 640)

    def test_exactly_the_target_is_healthy(self):
        aimd = self.make()
        aimd.observe(10.0)
        self.assertGreater(aimd.update(), 8192)

    def test_recovery_is_ten_percent_with_an_additive_floor_up_to_the_cap(self):
        aimd = self.make(initial=640, floor=640)
        self.assertEqual(aimd.update(), 704)  # +64 beats 10% at the floor
        aimd = self.make(initial=4096)
        self.assertEqual(aimd.update(), 4505)
        aimd = self.make(initial=16000)
        self.assertEqual(aimd.update(), 16384)
        self.assertEqual(aimd.update(), 16384)

    def test_a_decrease_clears_stale_samples_before_judging_the_new_budget(self):
        aimd = self.make()
        aimd.observe(40.0)
        self.assertEqual(aimd.update(), 4096)
        self.assertEqual(aimd.update(), 4505)  # the old 40 ms sample no longer counts

    def test_invalid_parameters(self):
        for kwargs in (dict(floor=0), dict(initial=100000), dict(decrease_factor=1.0), dict(window=0)):
            with self.subTest(kwargs=kwargs), self.assertRaises(ValueError):
                self.make(**kwargs)

    def test_percentile(self):
        self.assertEqual(core.percentile95([]), 0.0)
        self.assertEqual(core.percentile95(list(range(1, 101))), 95)


class PriorityResolutionTest(unittest.TestCase):
    def test_default_lane_follows_batch_size(self):
        self.assertEqual(core.resolve_embed_lane({}, None, 1), Lane.L0)
        self.assertEqual(core.resolve_embed_lane({}, None, 2), Lane.L2)
        self.assertEqual(core.resolve_embed_lane({}, None, 4), Lane.L2)
        self.assertEqual(core.resolve_embed_lane({}, None, 5), Lane.L2)

    def test_explicit_field_or_header_selects_the_lane(self):
        self.assertEqual(core.resolve_embed_lane({'priority': 'bulk'}, None, 1), Lane.L2)
        self.assertEqual(core.resolve_embed_lane({}, 'live', 32), Lane.L0)
        self.assertEqual(core.resolve_embed_lane({'priority': 'async'}, 'async', 32), Lane.L1)

    def test_conflicts_and_unknown_values_are_invalid(self):
        for body, header in (({'priority': 'bulk'}, 'live'), ({'priority': 'urgent'}, None),
                             ({'priority': ['bulk']}, None), ({'priority': None}, None), ({}, 'L0')):
            with self.subTest(body=body, header=header), self.assertRaises(core.InvalidRequest) as raised:
                core.resolve_embed_lane(body, header, 1)
            self.assertEqual(raised.exception.param, 'priority')


class FakeBackend:
    def __init__(self, **overrides):
        self.calls = []
        self.vectors = overrides.get('vectors')
        self.margins = overrides.get('margins', [1.5, -2.0])
        self.error = overrides.get('error')

    async def embed(self, items, lane):
        self.calls.append(('embed', items, lane))
        if self.error:
            raise self.error
        return self.vectors if self.vectors is not None else [unit_vector(i) for i in range(len(items))]

    async def rerank(self, request):
        self.calls.append(('rerank', request))
        if self.error:
            raise self.error
        return self.margins

    async def classify(self, request):
        self.calls.append(('classify', request))
        if self.error:
            raise self.error
        return self.margins

    async def metrics(self):
        self.calls.append(('metrics',))
        return core.render_metrics(waits={lane: 0.0 for lane in Lane}, busy={lane: 0.0 for lane in Lane},
                                   depth={lane: 0 for lane in Lane}, bulk_token_budget=8192,
                                   bulk_effective_budget=8192, backpressure_429_total=0)


class AppTestCase(unittest.IsolatedAsyncioTestCase):
    async def call(self, path, body=None, *, method='POST', backend=None, token=f'Bearer {TOKEN}', raw=None,
                   headers=(), paired_embeddings=False, prioritize_search=False, app=None, **app_options):
        if app is None:
            backend = backend or FakeBackend()
            app = core.create_app(TOKEN, backend, reranker_model=RERANKER, reranker_revision='rev',
                                  paired_embeddings=paired_embeddings, prioritize_search=prioritize_search,
                                  **app_options)
        messages = []
        payload = json.dumps(body).encode() if raw is None else raw

        body_received = False

        async def receive():
            nonlocal body_received
            if body_received:
                await asyncio.Future()  # connected until the response
            body_received = True
            return {'type': 'http.request', 'body': payload, 'more_body': False}

        async def send(message):
            messages.append(message)

        request_headers = ([] if token is None else [(b'authorization', token.encode())]) + list(headers)
        await app({'type': 'http', 'method': method, 'path': path, 'headers': request_headers}, receive, send)
        start, response = messages
        return start['status'], dict(start['headers']), response['body'], backend

    async def json_call(self, *args, **kwargs):
        status, headers, raw, backend = await self.call(*args, **kwargs)
        return status, json.loads(raw), headers, backend


class EmbeddingsRouteTest(AppTestCase):
    body = {'model': emb.MODEL, 'dimensions': 768, 'input': ['alpha', 'beta']}

    async def test_opt_in_full_frame_pairs_keep_pure_joint_order(self):
        path = '/v1/embeddings-paired'
        image = {'type': 'image_base64', 'media_type': 'image/jpeg',
                 'data': base64.b64encode(b'\xff\xd8\xff').decode(), 'text': 'caption <|image|>'}
        body = {'model': emb.MODEL, 'input': [image, image]}
        pairs = [(unit_vector(1), unit_vector(2)), (unit_vector(3), unit_vector(4))]
        backend = FakeBackend(vectors=pairs)
        status, _, _, _ = await self.json_call(path, body, backend=backend)
        self.assertEqual(status, 404)
        self.assertEqual(backend.calls, [])
        status, answer, _, _ = await self.json_call(path, body, backend=backend, paired_embeddings=True)
        self.assertEqual(status, 200)
        self.assertEqual([row['embedding'] for row in answer['data']], [row for pair in pairs for row in pair])
        self.assertEqual([row['index'] for row in answer['data']], [0, 1, 2, 3])
        self.assertTrue(all(item['paired_full_frame'] for item in backend.calls[0][1]))
        live = [(b'x-quivr-priority', b'live')]
        for enabled, lane in ((False, Lane.L0), (True, Lane.L2)):
            backend = FakeBackend(vectors=pairs)
            status, ranked, _, _ = await self.json_call(
                path, body, backend=backend, paired_embeddings=True, headers=live, prioritize_search=enabled)
            self.assertEqual((status, ranked, backend.calls[0][2]), (200, answer, lane))
        status, _, _, _ = await self.json_call(path, self.body, backend=backend, paired_embeddings=True)
        self.assertEqual(status, 400)
        self.assertEqual(len(backend.calls), 1)

    async def test_base64_is_little_endian_float32_and_matches_float_exactly(self):
        vectors = [unit_vector(1), unit_vector(2)]
        backend = FakeBackend(vectors=vectors)
        _, as_float, _, _ = await self.json_call('/v1/embeddings', {**self.body, 'encoding_format': 'float'},
                                                 backend=backend)
        status, as_base64, _, _ = await self.json_call('/v1/embeddings', {**self.body, 'encoding_format': 'base64'},
                                                       backend=backend)
        self.assertEqual(status, 200)
        _, default, _, _ = await self.json_call('/v1/embeddings', self.body, backend=backend)
        self.assertEqual(default, as_float)  # float stays the default
        for index, row in enumerate(as_base64['data']):
            raw = base64.b64decode(row['embedding'], validate=True)
            self.assertEqual(len(raw), 4 * 768)
            self.assertEqual(raw, struct.pack('<768f', *vectors[index]))  # explicit little-endian
            decoded = list(struct.unpack('<768f', raw))
            self.assertEqual(decoded, as_float['data'][index]['embedding'])
            self.assertEqual(emb.unpack_float32_base64(row['embedding']), decoded)
            self.assertAlmostEqual(cosine(decoded, as_float['data'][index]['embedding']), 1.0, places=12)
            self.assertEqual((row['object'], row['index']), ('embedding', index))
        self.assertEqual(struct.pack('<f', 1.0), b'\x00\x00\x80\x3f')
        self.assertEqual(emb.pack_float32_base64([1.0]), base64.b64encode(b'\x00\x00\x80\x3f').decode())

    async def test_packed_bytes_vectors_match_float_and_reject_non_finite(self):
        vectors = [unit_vector(1), unit_vector(2)]
        packed = [struct.pack('<768f', *row) for row in vectors]
        backend = FakeBackend(vectors=packed)
        status, as_base64, _, _ = await self.json_call('/v1/embeddings', {**self.body, 'encoding_format': 'base64'},
                                                       backend=backend)
        self.assertEqual(status, 200)
        status, as_float, _, _ = await self.json_call('/v1/embeddings', {**self.body, 'encoding_format': 'float'},
                                                      backend=backend)
        self.assertEqual(status, 200)
        for index, row in enumerate(vectors):
            self.assertEqual(as_float['data'][index]['embedding'], row)
            self.assertEqual(emb.unpack_float32_base64(as_base64['data'][index]['embedding']), row)
        for poison in (float('nan'), float('inf'), float('-inf')):
            for encoding_format in ('base64', 'float'):
                bad = [packed[0], struct.pack('<768f', *([0.0] * 767), poison)]
                status, body, _, _ = await self.json_call(
                    '/v1/embeddings', {**self.body, 'encoding_format': encoding_format},
                    backend=FakeBackend(vectors=bad))
                self.assertEqual((status, body['error']['code']), (503, 'encoding_failed'))
        largest = struct.pack('<768f', *([3.4e38] * 768))  # finite float32 extremes still pass
        self.assertEqual(len(emb.response_vectors([largest], 1, 'base64')['data']), 1)

    def test_up_to_32_images_are_accepted_and_33_are_refused(self):
        image = {'type': 'image_base64', 'media_type': 'image/png',
                 'data': base64.b64encode(b'\x89PNG\r\n\x1a\n' + b'\x00' * 8).decode('ascii')}
        self.assertEqual(emb.MAX_IMAGE_ITEMS, 32)
        body = {'model': emb.MODEL, 'input': ['caption'] * 32 + [image] * 32}
        self.assertEqual(len(emb.request_inputs(body)), 64)
        with self.assertRaises(emb.InvalidRequest):
            emb.request_inputs({**body, 'input': [image] * 33})

    async def test_unknown_encoding_format_is_rejected(self):
        for value in ('int8', 'binary', 1, None, ['float']):
            with self.subTest(value=value):
                status, body, _, backend = await self.json_call('/v1/embeddings',
                                                                {**self.body, 'encoding_format': value})
                self.assertEqual((status, body['error']['param']), (400, 'encoding_format'))
                self.assertEqual(backend.calls, [])

    async def test_whole_batch_is_one_backend_call_with_the_resolved_lane(self):
        body = {**self.body, 'input': [f'text {i}' for i in range(64)]}
        status, _, _, backend = await self.json_call('/v1/embeddings', body)
        self.assertEqual(status, 200)
        (call,) = backend.calls  # no per-text fan-out
        self.assertEqual((call[0], len(call[1]), call[2]), ('embed', 64, int(Lane.L2)))
        status, err_body, _, backend = await self.json_call(
            '/v1/embeddings', {**self.body, 'input': [f'text {i}' for i in range(65)]})
        self.assertEqual((status, err_body['error']['param']), (400, 'input'))
        self.assertEqual(backend.calls, [])
        expanded = {**body, 'input': ['passage'] * 128}
        status, _, _, backend = await self.json_call('/v1/embeddings', expanded, bulk_text_max_items=128)
        self.assertEqual(status, 200)
        (call,) = backend.calls
        self.assertEqual((call[0], len(call[1]), call[2]), ('embed', 128, int(Lane.L2)))
        for oversized in ({**expanded, 'priority': 'live'}, {**body, 'input': ['passage'] * 129}):
            status, err_body, _, backend = await self.json_call(
                '/v1/embeddings', oversized, bulk_text_max_items=128)
            self.assertEqual((status, err_body['error']['param']), (400, 'input'))
            self.assertEqual(backend.calls, [])
        _, _, _, backend = await self.json_call('/v1/embeddings', {**body, 'priority': 'live'})
        self.assertEqual(backend.calls[0][2], int(Lane.L0))
        _, _, _, backend = await self.json_call('/v1/embeddings', self.body,
                                                headers=[(b'x-quivr-priority', b'Bulk')])
        self.assertEqual(backend.calls[0][2], int(Lane.L2))
        _, _, _, backend = await self.json_call('/v1/embeddings', {**self.body, 'input': ['single']})
        self.assertEqual(backend.calls[0][2], int(Lane.L0))
        _, _, _, backend = await self.json_call('/v1/embeddings', self.body)
        self.assertEqual(backend.calls[0][2], int(Lane.L2))

    async def test_priority_conflicts_are_invalid_before_any_gpu_work(self):
        status, body, _, backend = await self.json_call(
            '/v1/embeddings', {**self.body, 'priority': 'bulk'}, headers=[(b'x-quivr-priority', b'live')])
        self.assertEqual((status, body['error']['param']), (400, 'priority'))
        self.assertEqual(backend.calls, [])

    async def test_search_priority_moves_only_live_ingestion_to_bulk(self):
        mark = [(b'x-quivr-embedding-workload', b'ingestion')]
        single = {**self.body, 'input': ['same text']}
        for enabled, headers, priority, expected in (
                (False, mark, 'live', Lane.L0),
                (True, mark, 'live', Lane.L2),
                (True, mark, 'async', Lane.L1),
                (True, mark, 'bulk', Lane.L2),
                (True, [], 'live', Lane.L0)):
            with self.subTest(enabled=enabled, headers=headers, priority=priority):
                status, _, _, backend = await self.json_call(
                    '/v1/embeddings', {**single, 'priority': priority},
                    headers=headers, prioritize_search=enabled)
                self.assertEqual(status, 200)
                self.assertEqual(backend.calls, [('embed', [{'type': 'text', 'text': 'same text'}], expected)])

    async def test_joint_items_keep_their_order_and_bulk_overflow_is_a_429(self):
        status, body, headers, _ = await self.json_call(
            '/v1/embeddings', self.body, backend=FakeBackend(error=core.Overloaded(7)))
        self.assertEqual(status, 429)
        self.assertEqual(headers[b'retry-after'], b'7')
        self.assertEqual(body['error']['code'], 'rate_limited')
        status, body, _, _ = await self.json_call('/v1/embeddings', self.body,
                                                  backend=FakeBackend(error=emb.InvalidRequest('input')))
        self.assertEqual((status, body['error']['param']), (400, 'input'))


class RerankRouteTest(AppTestCase):
    async def test_tei_contract_runs_on_the_live_lane(self):
        status, body, _, backend = await self.json_call(
            '/rerank', {'query': 'q', 'texts': ['a', 'b'], 'raw_score': True},
            backend=FakeBackend(margins=[-1.0, 3.0]))
        self.assertEqual(status, 200)
        self.assertEqual([(r['index'], r['score']) for r in body], [(1, 3.0), (0, -1.0)])
        self.assertEqual(backend.calls[0][0], 'rerank')

    async def test_model_configuration_and_score_scale_use_headers(self):
        options = {'RERANKER_QUANT': 'fp8', 'RERANKER_ATTN': 'fa3', 'RERANKER_COMPILE': '1',
                   'RERANKER_MAX_BATCH_SIZE': '50', 'RERANKER_MAX_BATCH_TOKENS': '8192'}
        backend = FakeBackend(margins=[-1.0, 3.0])
        with patch.dict(os.environ, {'INFERENCE_API_KEY': TOKEN}), patch.object(core, 'ModalBackend', return_value=backend):
            opted_in = load_entrypoint(options)[0].web()
            default = load_entrypoint()[0].web()
        for raw, scale in ((True, b'yes-no-margin'), (False, b'sigmoid-yes-no-margin')):
            with self.subTest(raw=raw):
                request = {'query': 'q', 'texts': ['a', 'b'], 'raw_score': raw}
                status, headers, body, _ = await self.call('/rerank', request, app=opted_in)
                default_status, default_headers, default_body, _ = await self.call('/rerank', request, app=default)
                self.assertEqual((status, body), (200, default_body))
                self.assertEqual(default_status, 200)
                self.assertEqual(default_headers[b'x-quivr-reranker-config'],
                                 b'quant=bf16, attn=sdpa, compile=0, packed_max_batch_size=32, '
                                 b'packed_max_batch_tokens=12288, funnel=off')
                self.assertEqual(default_headers[b'x-quivr-reranker-score-scale'], scale)
                self.assertEqual(headers[b'x-quivr-reranker-config'],
                                 b'quant=fp8, attn=fa3, compile=1, packed_max_batch_size=50, '
                                 b'packed_max_batch_tokens=8192, funnel=off')
                self.assertEqual(headers[b'x-quivr-reranker-score-scale'], scale)
                self.assertAlmostEqual(json.loads(body)[0]['score'], 3.0 if raw else 0.9525741268)

    async def test_overflow_and_invalid_input(self):
        status, body, _, _ = await self.json_call('/rerank', {'query': 'q', 'texts': ['a']},
                                                  backend=FakeBackend(margins=None))
        self.assertEqual((status, body['error']['code']), (400, 'input_too_long'))
        status, body, _, backend = await self.json_call('/rerank', {'query': '', 'texts': ['a']})
        self.assertEqual((status, body['error']['param']), (400, 'query'))
        self.assertEqual(backend.calls, [])


class _SeamTokenizer:
    """Pre-splits after newline runs like the pinned Qwen tokenizers; '.\n', 'ab' and '>: ' merge.

    The merges make a cut article re-tokenize differently at the seam, like real BPE.
    """
    MERGES = {'.\n': 0x110001, 'ab': 0x110002, '>: ': 0x110003}

    def __init__(self):
        self.chars = 0

    def encode(self, text, add_special_tokens=False):
        self.chars += len(text)
        ids = []
        for word in re.findall(r'[^\n]*\n+|[^\n]+', text):
            i = 0
            while i < len(word):
                for piece, token in self.MERGES.items():
                    if word.startswith(piece, i):
                        ids.append(token)
                        i += len(piece)
                        break
                else:
                    ids.append(ord(word[i]))
                    i += 1
        return ids

    def decode(self, ids, skip_special_tokens=False, clean_up_tokenization_spaces=False):
        pieces = {token: piece for piece, token in self.MERGES.items()}
        return ''.join(pieces.get(i) or chr(i) for i in ids)

    def __call__(self, texts, add_special_tokens=False, truncation=False, max_length=None, verbose=False):
        return {'input_ids': [self.encode(text) for text in texts]}


def elastic_reference(request, tokenizer, prefix, suffix, max_tokens):
    """The full-prompt elastic `_prepare`: fit on every whole prompt, then tokenize every prompt."""
    budget = max_tokens - len(prefix) - len(suffix)
    side = 0 if request.elastic == 'query' else 1

    def build(text):
        return [rr.qwen_pair(*((text, pair[1]) if side == 0 else (pair[0], text)), request.instruction)
                for pair in request.pairs]

    def count(prompts):
        return [len(ids) for ids in tokenizer(prompts, add_special_tokens=False, verbose=False)['input_ids']]

    fitted = core.fit_elastic_text(
        request.pairs[0][side], build, count, lambda text: tokenizer.encode(text, add_special_tokens=False),
        lambda ids: tokenizer.decode(ids, skip_special_tokens=False, clean_up_tokenization_spaces=False), budget)
    if fitted is None:
        return None
    ids = tokenizer(build(fitted), add_special_tokens=False, verbose=False)['input_ids']
    return [{'input_ids': prefix + row + suffix} for row in ids]


def elastic_windows(request, tokenizer, prefix, suffix):
    """Windows around the refusal edge, inside the cut range and wide enough to fit untouched."""
    side = 0 if request.elastic == 'query' else 1
    pairs = tuple((('', d) if side == 0 else (q, '')) for q, d in request.pairs)
    floor = max(len(row['input_ids']) for row in elastic_reference(
        core.ScoreRequest(pairs, request.instruction, True, 'right', request.elastic),
        tokenizer, prefix, suffix, 1 << 30))
    full = max(len(row['input_ids']) for row in elastic_reference(request, tokenizer, prefix, suffix, 1 << 30))
    return sorted({floor - 1, floor, floor + 1, floor + 2, floor + 7, (floor + full) // 2,
                   full - 3, full - 1, full, full + 1})


class ClassifyTest(AppTestCase):
    valid = {'article': 'The council approved the new harbour budget.',
             'alerts': ['harbour funding', 'airline strike', 'school openings']}

    def test_validation(self):
        parsed = core.parse_classify_request(self.valid)
        self.assertEqual((parsed.role_order, parsed.calibration_a, parsed.calibration_b, parsed.instruction),
                         ('canonical', 1.0, 0.0, None))
        parsed = core.parse_classify_request({**self.valid, 'role_order': 'article_first', 'instruction': 'Judge.',
                                              'calibration_a': 2, 'calibration_b': -0.5})
        self.assertEqual((parsed.role_order, parsed.calibration_a, parsed.calibration_b, parsed.instruction),
                         ('article_first', 2.0, -0.5, 'Judge.'))
        cases = [
            ('not_object', [], None), ('empty', {}, 'article'),
            ('blank_article', {**self.valid, 'article': '  '}, 'article'),
            ('nul_article', {**self.valid, 'article': 'a\x00b'}, 'article'),
            ('long_article', {**self.valid, 'article': 'a' * (core.MAX_ARTICLE_BYTES + 1)}, 'article'),
            ('no_alerts', {**self.valid, 'alerts': []}, 'alerts'),
            ('alerts_not_list', {**self.valid, 'alerts': 'x'}, 'alerts'),
            ('too_many_alerts', {**self.valid, 'alerts': ['a'] * (core.MAX_ALERTS + 1)}, 'alerts'),
            ('blank_alert', {**self.valid, 'alerts': ['ok', ' ']}, 'alerts'),
            ('long_alert', {**self.valid, 'alerts': ['a' * (core.MAX_ALERT_BYTES + 1)]}, 'alerts'),
            ('instruction_type', {**self.valid, 'instruction': 3}, 'instruction'),
            ('role_order', {**self.valid, 'role_order': 'alert_first'}, 'role_order'),
            ('only_a', {**self.valid, 'calibration_a': 1.0}, 'calibration_b'),
            ('only_b', {**self.valid, 'calibration_b': 1.0}, 'calibration_a'),
            ('a_zero', {**self.valid, 'calibration_a': 0, 'calibration_b': 0}, 'calibration_a'),
            ('a_negative', {**self.valid, 'calibration_a': -1, 'calibration_b': 0}, 'calibration_a'),
            ('a_bool', {**self.valid, 'calibration_a': True, 'calibration_b': 0}, 'calibration_a'),
            ('b_string', {**self.valid, 'calibration_a': 1, 'calibration_b': '0'}, 'calibration_b'),
            ('b_huge', {**self.valid, 'calibration_a': 1, 'calibration_b': 1e9}, 'calibration_b'),
            ('unknown_key', {**self.valid, 'model': 'x'}, None),
        ]
        for name, body, param in cases:
            with self.subTest(name), self.assertRaises(core.InvalidRequest) as raised:
                core.parse_classify_request(body)
            self.assertEqual(raised.exception.param, param)

    def test_article_first_shares_a_longer_token_prefix_than_canonical(self):
        article = 'The council approved the new harbour budget after a long debate.'
        alerts = ['harbour funding', 'airline strike', 'school openings']
        lengths = {}
        for order in core.ROLE_ORDERS:
            request = core.parse_classify_request({'article': article, 'alerts': alerts, 'role_order': order})
            prompts = [rr.qwen_pair(q, d, core.CLASSIFY_INSTRUCTION) for q, d in core.classify_pairs(request)]
            lengths[order] = rr.shared_token_prefix_len([list(p) for p in prompts])  # one char per token
        shared = len(f'<Instruct>: {core.CLASSIFY_INSTRUCTION}\n<Query>: ' + article + '\n<Document>: ')
        self.assertGreaterEqual(lengths['article_first'], shared)
        self.assertLess(lengths['canonical'], len(f'<Instruct>: {core.CLASSIFY_INSTRUCTION}\n<Query>: ') + 1)
        pairs = core.classify_pairs(core.parse_classify_request({**self.valid, 'role_order': 'canonical'}))
        self.assertEqual(pairs[1], ('airline strike', self.valid['article']))

    def test_platt_calibration_math(self):
        self.assertEqual(core.platt(0.0, 1.0, 0.0), 0.5)
        for margin, a, b in ((2.0, 1.0, 0.0), (-3.5, 0.7, 0.4), (1.25, 2.0, -1.5), (50.0, 1.0, 0.0)):
            self.assertAlmostEqual(core.platt(margin, a, b), 1 / (1 + math.exp(-(a * margin + b))), places=12)
        self.assertEqual(core.platt(-1e4, 1.0, 0.0), 0.0)
        self.assertEqual(core.platt(1e4, 1.0, 0.0), 1.0)
        self.assertTrue(all(0.0 <= core.platt(m, 3.0, 2.0) <= 1.0 for m in (-745.0, -1.0, 0.0, 1.0, 745.0)))
        self.assertLess(core.platt(1.0, 2.0, -3.0), core.platt(1.0, 2.0, 0.0))  # b shifts the operating point

    async def test_route_returns_calibrated_scores_in_input_order(self):
        margins = [2.0, -1.0, 0.5]
        status, body, _, backend = await self.json_call(
            '/v1/classify', {**self.valid, 'calibration_a': 2.0, 'calibration_b': -0.5},
            backend=FakeBackend(margins=margins))
        self.assertEqual(status, 200)
        self.assertEqual((body['object'], body['model'], body['role_order']), ('list', RERANKER, 'canonical'))
        self.assertEqual([row['index'] for row in body['data']], [0, 1, 2])
        self.assertEqual([row['raw_margin'] for row in body['data']], margins)
        for row, margin in zip(body['data'], margins):
            self.assertAlmostEqual(row['score'], 1 / (1 + math.exp(-(2.0 * margin - 0.5))), places=12)
            self.assertTrue(0.0 <= row['score'] <= 1.0)
        (call,) = backend.calls
        self.assertEqual(call[1].alerts, self.valid['alerts'])
        status, body, _, _ = await self.json_call('/v1/classify', self.valid, backend=FakeBackend(margins=margins))
        self.assertAlmostEqual(body['data'][0]['score'], 1 / (1 + math.exp(-2.0)), places=12)

    async def test_error_codes(self):
        status, body, _, backend = await self.json_call('/v1/classify', {**self.valid, 'alerts': []})
        self.assertEqual((status, body['error']['code'], body['error']['param']), (400, 'invalid_request', 'alerts'))
        self.assertEqual(backend.calls, [])
        status, body, _, _ = await self.json_call('/v1/classify', raw=b'{"article":')
        self.assertEqual((status, body['error']['code']), (400, 'invalid_request'))
        status, body, _, _ = await self.json_call('/v1/classify', raw=b'{"article":"a","article":"b"}')
        self.assertEqual(status, 400)
        status, body, _, _ = await self.json_call('/v1/classify', raw=b'x' * (core.MAX_CLASSIFY_BODY + 1))
        self.assertEqual(status, 400)
        status, body, _, _ = await self.json_call('/v1/classify', self.valid, backend=FakeBackend(margins=None))
        self.assertEqual((status, body['error']['code'], body['error']['param']), (400, 'input_too_long', 'article'))
        status, body, _, _ = await self.json_call('/v1/classify', self.valid, backend=FakeBackend(margins=[1.0]))
        self.assertEqual((status, body['error']['code']), (503, 'classification_failed'))
        status, body, _, _ = await self.json_call('/v1/classify', self.valid,
                                                  backend=FakeBackend(error=RuntimeError('article text')))
        self.assertEqual((status, body['error']['code']), (503, 'classification_failed'))
        self.assertNotIn('article text', json.dumps(body))
        status, body, headers, _ = await self.json_call('/v1/classify', self.valid,
                                                        backend=FakeBackend(error=core.Overloaded(2)))
        self.assertEqual((status, headers[b'retry-after']), (429, b'2'))
        status, body, _, _ = await self.json_call('/v1/classify', method='GET')
        self.assertEqual((status, body['error']['code']), (405, 'method_not_allowed'))

    def test_fit_elastic_text_shortens_only_the_elastic_side_and_never_the_alert(self):
        # One character is one token; the "seam" costs two extra tokens once the text was cut.
        article = 'abcdefghij' * 30
        alerts = ['short alert', 'a much longer alert description']

        def build(text):
            return [f'<I>judge\n<Q>: {text}\n<D>: {alert}' for alert in alerts]

        def count(prompts):
            return [len(prompt) + (2 if article not in prompt else 0) for prompt in prompts]

        encode, decode = (lambda text: [ord(c) for c in text]), (lambda ids: ''.join(map(chr, ids)))
        self.assertEqual(core.fit_elastic_text(article, build, count, encode, decode, 400), article)
        fitted = core.fit_elastic_text(article, build, count, encode, decode, 200)
        self.assertTrue(article.startswith(fitted))
        self.assertEqual(max(count(build(fitted))), 200)  # tight: the longest alert fills the window
        self.assertTrue(all(prompt.endswith(alert) for prompt, alert in zip(build(fitted), alerts)))
        self.assertEqual(core.fit_elastic_text(article, build, count, encode, decode, 53), '')
        self.assertIsNone(core.fit_elastic_text(article, build, count, encode, decode, 52))

    def prepare(self, request, window=4096):
        """Run the GPU `_prepare` with a one-character-per-token tokenizer (no GPU, no model)."""
        module, _ = load_entrypoint()

        class Tokenizer:
            def __call__(self, texts, add_special_tokens=False, truncation=False, max_length=None, verbose=False):
                ids = [[ord(c) for c in text] for text in texts]
                return {'input_ids': [i[:max_length] if truncation else i for i in ids]}

            def encode(self, text, add_special_tokens=False):
                return [ord(c) for c in text]

            def decode(self, ids, skip_special_tokens=False, clean_up_tokenization_spaces=False):
                return ''.join(map(chr, ids))

        worker = types.SimpleNamespace(tokenizer=Tokenizer(), prefix=[1] * 10, suffix=[2] * 5)
        with patch.object(module, 'RERANKER_MAX_TOKENS', window):
            return module.Inference._prepare(worker, request)

    async def classify_scores(self, role_order, article, alerts):
        """The ScoreRequests `InferenceFrontend.classify` submits for one request."""
        seen = []

        async def execute(piece):
            seen.extend(unit.payload for unit in piece.units)
            return [[0.0] * len(unit.payload.pairs) for unit in piece.units]

        frontend = core.InferenceFrontend(execute)
        request = core.parse_classify_request({'article': article, 'alerts': alerts, 'role_order': role_order})
        await frontend.classify(request)
        frontend.close()
        return seen

    async def test_a_token_dense_article_is_cut_on_the_right_and_the_alert_is_kept(self):
        article = 'x' * (core.MAX_ARTICLE_BYTES - 1)  # under 16 KiB yet over 4,096 tokens
        for order in core.ROLE_ORDERS:
            alerts = ['harbour funding', 'airline strike', 'school openings ' * 20]
            (score,) = await self.classify_scores(order, article, alerts)
            self.assertTrue(score.truncate)
            inputs = self.prepare(score)
            self.assertEqual(len(inputs), 3)
            for pair, alert in zip(inputs, alerts):
                text = ''.join(map(chr, pair['input_ids'][10:-5]))
                self.assertLessEqual(len(pair['input_ids']), 4096)
                self.assertIn(core.CLASSIFY_INSTRUCTION, text)
                self.assertIn(alert, text)
                if order == 'canonical':  # the alert leads, so the cut falls on the article's tail
                    self.assertIn('<Query>: ' + alert + '\n<Document>: x', text)
                else:  # the article leads, so the alert is the suffix after the cut article
                    self.assertTrue(text.endswith('\n<Document>: ' + alert))
            self.assertLess(sum(1 for c in ''.join(map(chr, inputs[0]['input_ids'])) if c == 'x'), len(article))
        # An article that fits is not touched, byte for byte.
        short = core.parse_classify_request(self.valid)
        (score,) = await self.classify_scores('canonical', self.valid['article'], self.valid['alerts'])
        text = ''.join(map(chr, self.prepare(score)[0]['input_ids'][10:-5]))
        self.assertEqual(text, rr.qwen_pair(short.alerts[0], short.article, core.CLASSIFY_INSTRUCTION))

    async def test_article_first_keeps_one_shared_prefix_for_64_alerts_after_truncation(self):
        article = 'y' * 9000
        alerts = [f'alert-{i}' + 'z' * (i % 7) for i in range(core.MAX_ALERTS)]
        scores = await self.classify_scores('article_first', article, alerts)
        self.assertEqual([len(score.pairs) for score in scores], [64])  # one slice, one prefix KV
        inputs = self.prepare(scores[0])
        shared = rr.shared_token_prefix_len([pair['input_ids'] for pair in inputs])
        fitted = len(inputs[0]['input_ids']) - len(alerts[0]) - 5 - len('\n<Document>: ')
        self.assertGreater(fitted, 3000)
        self.assertLess(fitted, 4096)  # cut: the article alone is 9,000 tokens
        self.assertGreaterEqual(shared, fitted)  # instruction + whole fitted article are shared
        for pair, alert in zip(inputs, alerts):
            self.assertEqual(''.join(map(chr, pair['input_ids'][-5 - len(alert):-5])), alert)

    def test_elastic_prepare_matches_full_prompt_tokenization_and_tokenizes_the_article_once(self):
        module, _ = load_entrypoint()
        prefix, suffix = [1] * 10, [2] * 5
        articles = ('ab.' * 120, 'ab.\nab ab.\n\n' * 15 + 'tail.', 'short.', 'ends with newline.\n', '')
        alert_sets = (['harbour funding'], [f'alert-{i}.' + 'ab' * (i % 9) for i in range(core.MAX_ALERTS)],
                      ['x', 'multi\nline.\nalert.', 'a' * 70, 'x'])
        refused = fitted_empty = cut = whole = 0
        for elastic in ('query', 'document'):
            for article in articles:
                for alerts in alert_sets:
                    pairs = tuple((article, a) if elastic == 'query' else (a, article) for a in alerts)
                    for instruction in (None, 'Judge.\n'):
                        request = core.ScoreRequest(pairs, instruction, True, 'right', elastic)
                        tokenizer = _SeamTokenizer()
                        for window in elastic_windows(request, tokenizer, prefix, suffix):
                            with self.subTest(elastic=elastic, article=article[:12], alerts=len(alerts),
                                              instruction=instruction, window=window):
                                expected = elastic_reference(request, tokenizer, prefix, suffix, window)
                                worker = types.SimpleNamespace(tokenizer=_SeamTokenizer(), prefix=prefix,
                                                               suffix=suffix)
                                got = module.Inference._prepare(worker, request, max_tokens=window)
                                self.assertEqual(got, expected)
                                if got is None:
                                    refused += 1
                                    continue
                                body = got[0]['input_ids'][len(prefix):-len(suffix)]
                                text = _SeamTokenizer().decode(body)
                                fitted = text.split('<Query>: ', 1)[1].split('\n<Document>: ', 1)[elastic != 'query']
                                fitted_empty += fitted == '' != article
                                cut += article.startswith(fitted) and '' != fitted != article
                                whole += fitted == article
        self.assertTrue(refused and fitted_empty and cut and whole)

        # 64 alerts: the article is tokenized a handful of times, not 64 times per trim step.
        article = 'ab.' * 500
        alerts = [f'alert-{i}' for i in range(core.MAX_ALERTS)]
        for elastic in ('query', 'document'):
            pairs = tuple((article, a) if elastic == 'query' else (a, article) for a in alerts)
            request = core.ScoreRequest(pairs, None, True, 'right', elastic)
            reference, tokenizer = _SeamTokenizer(), _SeamTokenizer()
            expected = elastic_reference(request, reference, prefix, suffix, 512)
            worker = types.SimpleNamespace(tokenizer=tokenizer, prefix=prefix, suffix=suffix)
            self.assertEqual(module.Inference._prepare(worker, request, max_tokens=512), expected)
            self.assertGreater(reference.chars, 64 * len(article))
            self.assertLess(tokenizer.chars * 10, reference.chars)

    async def test_a_request_that_cannot_fit_even_without_the_article_is_input_too_long(self):
        (score,) = await self.classify_scores('canonical', 'article', ['alert'])
        self.assertIsNone(self.prepare(score, window=40))

    async def test_frontend_chunks_alerts_scores_them_on_l1_and_keeps_order(self):
        seen = []

        async def execute(piece):
            seen.append((piece.lane, piece.kind, [len(u.payload.pairs) for u in piece.units]))
            return [[float(len(query)) for query, _ in unit.payload.pairs] for unit in piece.units]

        frontend = core.InferenceFrontend(execute)
        alerts = ['a' * (index + 1) for index in range(40)]
        request = core.parse_classify_request({'article': 'body', 'alerts': alerts, 'role_order': 'canonical'})
        margins = await frontend.classify(request)
        frontend.close()
        self.assertEqual(margins, [float(i + 1) for i in range(40)])
        self.assertEqual(seen, [(Lane.L1, 'score', [16]), (Lane.L1, 'score', [16]), (Lane.L1, 'score', [8])])
        scores = await self.classify_scores('canonical', 'body', alerts)
        self.assertEqual({(score.truncate, score.direction, score.elastic) for score in scores},
                         {(True, 'right', 'document')})

    async def test_frontend_returns_none_when_any_pair_overflows_the_window(self):
        async def execute(piece):
            return [None for _ in piece.units]

        frontend = core.InferenceFrontend(execute)
        request = core.parse_classify_request(self.valid)
        self.assertIsNone(await frontend.classify(request))
        frontend.close()


class MetricsTest(AppTestCase):
    LINE = re.compile(
        r'^(# (HELP|TYPE) [a-z_0-9]+ .+|[a-z_0-9]+(\{[a-z]+="(?:[^"\\\n]|\\[\\"n])*"\})?'
        r' -?[0-9]+(\.[0-9]+)?)$')

    async def test_exposition_format_and_required_series(self):
        status, headers, raw, backend = await self.call('/metrics', method='GET')
        self.assertEqual(status, 200)
        self.assertEqual(headers[b'content-type'], b'text/plain; version=0.0.4; charset=utf-8')
        text = raw.decode()
        self.assertTrue(text.endswith('\n'))
        for line in text.splitlines():
            self.assertRegex(line, self.LINE)
        for series in ('lane_queue_wait_ms{lane="L0"}', 'lane_queue_wait_ms{lane="L1"}',
                       'lane_queue_wait_ms{lane="L2"}', 'gpu_busy_ratio{lane="L0"}', 'gpu_busy_ratio{lane="L2"}',
                       'bulk_token_budget ', 'l2_backpressure_429_total '):
            self.assertIn(series, text)
        for name, kind in (('lane_queue_wait_ms', 'gauge'), ('bulk_token_budget', 'gauge'),
                           ('gpu_busy_ratio', 'gauge'), ('l2_backpressure_429_total', 'counter')):
            self.assertIn(f'# TYPE {name} {kind}\n', text)
        self.assertEqual(backend.calls, [('metrics',)])

    async def test_scheduler_metrics_reflect_waits_budget_busy_time_and_429s(self):
        clock = FakeClock()
        scheduler = core.PriorityScheduler(clock=clock, config=core.SchedulerConfig(l2_queue_cap_units=1))

        async def run():
            scheduler.submit_embed(Lane.L0, embed_entries(1, 10))
            clock.advance_ms(25)
            piece = scheduler.next_slice()
            clock.advance_ms(600)
            scheduler.finish_slice(piece, [None], 0.6)
            scheduler.submit_embed(Lane.L2, embed_entries(1, 10))
            with self.assertRaises(core.Overloaded):
                scheduler.submit_embed(Lane.L2, embed_entries(1, 10))
        await run()
        text = scheduler.metrics_text()
        self.assertIn('lane_queue_wait_ms{lane="L0"} 25', text)
        self.assertIn('l2_backpressure_429_total 1\n', text)
        self.assertIn('lane_queue_depth{lane="L2"} 1\n', text)
        self.assertIn(f'bulk_token_budget {scheduler.aimd.budget}\n', text)
        busy = float(re.search(r'gpu_busy_ratio\{lane="L0"\} ([0-9.]+)', text).group(1))
        self.assertAlmostEqual(busy, 0.6 / 0.625, places=3)
        for line in text.splitlines():
            self.assertRegex(line, MetricsTest.LINE)

    async def test_metrics_require_authentication_and_get(self):
        status, _, _, backend = await self.call('/metrics', method='GET', token=None)
        self.assertEqual(status, 401)
        self.assertEqual(backend.calls, [])
        status, body, _, _ = await self.json_call('/metrics', method='POST')
        self.assertEqual(status, 405)


class GatewayTest(AppTestCase):
    async def test_unexpected_503_logs_only_route_code_and_exception_class(self):
        for path, method, payload, code in (
            ('/v1/embeddings', 'POST', {'model': emb.MODEL, 'input': ['private text']}, 'encoding_failed'),
            ('/metrics', 'GET', None, 'metrics_unavailable'),
        ):
            with self.subTest(path=path):
                error = RuntimeError('private text')
                backend = FakeBackend(error=error)
                backend.metrics = AsyncMock(side_effect=error)
                with self.assertLogs(core.__name__, level='ERROR') as logs:
                    status, body, _, _ = await self.json_call(path, payload, method=method, backend=backend)
                self.assertEqual((status, body['error']['code']), (503, code))
                self.assertNotIn('private text', json.dumps(body))
                self.assertEqual([record.getMessage() for record in logs.records],
                                 [f'route={path} code={code} exception=RuntimeError'])
                self.assertIsNone(logs.records[0].exc_info)

    async def test_input_plane_uses_remote_for_every_request(self):
        for region, spawn_attempts in (('eu-west', 0), ('', 1)):
            with self.subTest(region=region):
                module, _ = load_entrypoint({'INFERENCE_ROUTING_REGION': region})
                spawn = AsyncMock(side_effect=ModalInvalidError(
                    'Calling .spawn() on functions deployed to an input plane is not yet supported.'))
                remote = AsyncMock(return_value=[unit_vector(0)])
                inference = types.SimpleNamespace(embed=types.SimpleNamespace(
                    spawn=types.SimpleNamespace(aio=spawn), remote=types.SimpleNamespace(aio=remote)))
                with (patch.object(module, 'Inference', return_value=inference),
                      patch.dict(os.environ, {'INFERENCE_API_KEY': TOKEN})):
                    app = module.web()
                body = {'model': emb.MODEL, 'input': ['sample']}
                for _ in range(2):
                    status, response, _, _ = await self.json_call('/v1/embeddings', body, app=app)
                    self.assertEqual(status, 200, response)
                self.assertEqual(spawn.await_count, spawn_attempts)
                self.assertEqual(remote.await_count, 2)

    async def test_authentication_precedes_everything(self):
        for path in ('/health', '/metrics', '/v1/embeddings', '/rerank', '/v1/classify', '/nope'):
            for token in (None, '', 'Bearer wrong', 'Basic placeholder-token'):
                with self.subTest(path=path, token=token):
                    status, headers, _, backend = await self.call(path, {}, token=token)
                    self.assertEqual(status, 401)
                    self.assertEqual(headers[b'www-authenticate'], b'Bearer')
                    self.assertEqual(backend.calls, [])

    async def test_health_never_calls_the_gpu_and_unknown_routes_404(self):
        status, body, _, backend = await self.json_call('/health', method='GET')
        self.assertEqual(status, 200)
        self.assertEqual((body['embedder']['model'], body['reranker']['model']), ('google/embeddinggemma-2', RERANKER))
        self.assertEqual(body['lanes'], ['L0', 'L1', 'L2'])
        self.assertEqual(body['gpu'], 'H100')
        self.assertEqual(backend.calls, [])
        status, _, _, _ = await self.json_call('/missing', {})
        self.assertEqual(status, 404)

    async def test_selected_gpu_reaches_modal_images_and_health(self):
        for sku in ('H100', 'L40S', 'A100-40GB', 'L4'):
            with self.subTest(sku=sku):
                module, recorded = load_entrypoint({'INFERENCE_GPU': sku})
                (worker,), (gateway,) = recorded['cls'], recorded['function']
                self.assertEqual((worker['gpu'], worker['max_containers']), (sku, 1))
                for options in (worker, gateway):
                    self.assertEqual(options['image'].env_vars['INFERENCE_GPU'], sku)
                with patch.dict(os.environ, {'INFERENCE_API_KEY': TOKEN}):
                    status, body, _, _ = await self.json_call('/health', method='GET', app=module.web())
                self.assertEqual((status, body['gpu']), (200, sku))

    def test_token_must_be_printable_ascii(self):
        for token in ('', 'has space', 'tab\t'):
            with self.subTest(token=token), self.assertRaises(ValueError):
                core.create_app(token, FakeBackend(), reranker_model=RERANKER, reranker_revision='r')

    async def test_modal_backend_makes_exactly_one_remote_call_per_request(self):
        calls = []

        def remote(name, result):
            async def aio(*args):
                calls.append((name, args))
                return result
            async def spawn(*args):
                calls.append((name, args))

                async def get():
                    return result

                return types.SimpleNamespace(get=types.SimpleNamespace(aio=get))

            return types.SimpleNamespace(remote=types.SimpleNamespace(aio=aio),
                                         spawn=types.SimpleNamespace(aio=spawn))

        inference = types.SimpleNamespace(
            embed=remote('embed', [unit_vector(0)] * 32), rerank=remote('rerank', {'overloaded': 3}),
            classify=remote('classify', {'invalid': 'article'}), metrics=remote('metrics', 'text'))
        backend = core.ModalBackend(inference)
        items = [{'type': 'text', 'text': str(i)} for i in range(32)]
        self.assertEqual(len(await backend.embed(items, 2)), 32)
        self.assertEqual([(name, len(args[0])) for name, args in calls], [('embed', 32)])
        with self.assertRaises(core.Overloaded) as raised:
            await backend.rerank(object())
        self.assertEqual(raised.exception.retry_after, 3)
        with self.assertRaises(emb.InvalidRequest) as invalid:
            await backend.classify(object())
        self.assertEqual(invalid.exception.param, 'article')
        self.assertEqual(await backend.metrics(), 'text')

    async def test_disconnect_cancels_gpu_input_and_releases_bulk_capacity(self):
        started = asyncio.Event()
        disconnected = asyncio.Event()
        cancelled = asyncio.Event()
        calls = []

        async def submit(items, lane):
            calls.append(lane)

            async def get():
                if len(calls) == 1:
                    started.set()
                    await asyncio.Future()
                return [unit_vector(0)]

            async def cancel():
                cancelled.set()

            return types.SimpleNamespace(get=types.SimpleNamespace(aio=get),
                                         cancel=types.SimpleNamespace(aio=cancel))

        embed = types.SimpleNamespace(spawn=types.SimpleNamespace(aio=submit))
        backend = core.ModalBackend(types.SimpleNamespace(embed=embed), bulk_rpc_limit=1)
        app = core.create_app(TOKEN, backend, reranker_model=RERANKER, reranker_revision='rev')
        body = {'model': emb.MODEL, 'input': ['sample']}
        messages = []
        payload = iter([{'type': 'http.request', 'body': json.dumps(body).encode()}])

        async def receive():
            message = next(payload, None)
            if message is not None:
                return message
            await disconnected.wait()
            return {'type': 'http.disconnect'}

        async def send(message):
            messages.append(message)

        bulk = [(core.PRIORITY_HEADER, b'bulk')]
        scope = {'type': 'http', 'method': 'POST', 'path': '/v1/embeddings',
                 'headers': [(b'authorization', f'Bearer {TOKEN}'.encode()), *bulk]}
        request = asyncio.create_task(app(scope, receive, send))
        try:
            await asyncio.wait_for(started.wait(), 2)
            status, error, headers, _ = await self.json_call(
                scope['path'], body, backend=backend, headers=bulk)
            self.assertEqual((status, error['error']['code'], headers[b'retry-after']),
                             (429, 'rate_limited', b'1'))
            self.assertEqual(calls, [Lane.L2])
            self.assertEqual((await self.call(scope['path'], body, backend=backend))[0], 200)
            disconnected.set()
            await asyncio.wait_for(request, 2)
            self.assertTrue(cancelled.is_set())
            self.assertEqual(messages, [])
            self.assertEqual((await self.call(scope['path'], body, backend=backend, headers=bulk))[0], 200)
            self.assertEqual(calls, [Lane.L2, Lane.L0, Lane.L2])
        finally:
            if not request.done():
                request.cancel()
                await asyncio.gather(request, return_exceptions=True)

    async def test_cancelling_a_stalled_submission_releases_bulk_capacity(self):
        import gc

        started = asyncio.Event()
        stopped = asyncio.Event()

        async def spawn(*args):
            if not started.is_set():
                started.set()
                try:
                    await asyncio.Future()  # the submission never returns a handle
                except asyncio.CancelledError:
                    raise RuntimeError('late transport failure') from None
                finally:
                    stopped.set()

            async def get():
                return ['next request']

            return types.SimpleNamespace(get=types.SimpleNamespace(aio=get))

        embed = types.SimpleNamespace(spawn=types.SimpleNamespace(aio=spawn))
        backend = core.ModalBackend(types.SimpleNamespace(embed=embed), bulk_rpc_limit=1)
        task = asyncio.create_task(backend.embed([], Lane.L2))
        loop = asyncio.get_running_loop()
        real_time = loop.time
        offset = 0
        advanced = asyncio.Event()

        def advance_past_cleanup_window():
            nonlocal offset
            offset = 2.01
            advanced.set()

        with (patch.object(loop, 'time', lambda: real_time() + offset),
              patch.object(loop, 'slow_callback_duration', 3),
              patch.object(loop, 'call_exception_handler') as report_error):
            try:
                await asyncio.wait_for(started.wait(), 2)
                task.cancel()
                loop.call_soon(advance_past_cleanup_window)
                await advanced.wait()
                done, _ = await asyncio.wait((task,), timeout=0.25)
                self.assertIn(task, done, 'cancellation held the bulk slot past the cleanup window')
                self.assertTrue(task.cancelled())
                await asyncio.wait_for(stopped.wait(), 2)
                self.assertEqual(await backend.embed([], Lane.L2), ['next request'])
            finally:
                if not task.done():
                    task.cancel()
                    await asyncio.gather(task, return_exceptions=True)
            del task, done
            gc.collect()
            report_error.assert_not_called()

    async def test_to_wire_converts_only_expected_failures(self):
        async def overloaded():
            raise core.Overloaded(4)

        async def invalid():
            raise emb.InvalidRequest('input')

        async def broken():
            raise RuntimeError('x')

        self.assertEqual(await core.to_wire(overloaded()), {'overloaded': 4})
        self.assertEqual(await core.to_wire(invalid()), {'invalid': 'input'})
        with self.assertRaises(RuntimeError):
            await core.to_wire(broken())

    async def test_frontend_embeds_images_and_texts_in_joint_order_and_closes_images(self):
        class Image:
            closed = False

            def close(self):
                self.closed = True

        images = []

        def prepare(data, max_edge):
            images.append(Image())
            return images[-1]

        batches = []

        async def execute(piece):
            batches.append((piece.key[0], piece.payloads))
            return [[0.0] for _ in piece.units]

        frontend = core.InferenceFrontend(execute, prepare=prepare)
        items = [{'type': 'text', 'text': 'plain'},
                 {'type': 'image_base64', 'bytes': b'x', 'max_edge': 512},
                 {'type': 'image_base64', 'bytes': b'y', 'max_edge': 512, 'text': 'caption'}]
        vectors = await frontend.embed(items, Lane.L2)
        frontend.close()
        self.assertEqual(len(vectors), 3)
        joint = [payloads for modality, payloads in batches if modality == 'joint'][0][0]
        self.assertEqual(list(joint), ['text', 'image'])  # text first, as the legacy contract requires
        self.assertTrue(all(image.closed for image in images))


class ImagePreparationTest(unittest.IsolatedAsyncioTestCase):
    class Image:
        def __init__(self, data):
            self.data = data
            self.closed = False

        def close(self):
            self.closed = True

    def frontend(self, prepare, batches):
        async def execute(piece):
            batches.append(piece)
            return [unit.payload for unit in piece.units]

        def estimate(texts):
            return [10 * (index + 1) for index in range(len(texts))]

        return core.InferenceFrontend(execute, prepare=prepare, estimate_tokens=estimate)

    async def test_images_decode_concurrently_and_keep_item_order_and_token_counts(self):
        import threading
        barrier = threading.Barrier(3, timeout=30)  # only passes if all three decodes overlap
        prepared = []

        def prepare(data, max_edge):
            barrier.wait()
            prepared.append(self.Image(data))
            return prepared[-1]

        batches = []
        frontend = self.frontend(prepare, batches)
        items = [{'type': 'image_base64', 'bytes': b'a', 'max_edge': 512, 'text': 'first'},
                 {'type': 'text', 'text': 'plain'},
                 {'type': 'image_base64', 'bytes': b'b', 'max_edge': 512},
                 {'type': 'image_base64', 'bytes': b'c', 'max_edge': 512, 'text': 'third'}]
        vectors = await frontend.embed(items, Lane.L2)
        frontend.close()
        self.assertEqual(vectors[1], 'plain')
        self.assertEqual(vectors[2].data, b'b')
        self.assertEqual([(v['text'], v['image'].data) for v in (vectors[0], vectors[3])],
                         [('first', b'a'), ('third', b'c')])
        self.assertTrue(all(list(v) == ['text', 'image'] for v in (vectors[0], vectors[3])))
        tokens = {unit.index: unit.tokens for piece in batches for unit in piece.units}
        self.assertEqual(tokens, {0: 10 + core.IMAGE_TOKEN_ESTIMATE, 1: 20, 2: core.IMAGE_TOKEN_ESTIMATE,
                                  3: 30 + core.IMAGE_TOKEN_ESTIMATE})
        self.assertTrue(all(image.closed for image in prepared))

    async def test_an_invalid_sibling_closes_every_opened_image_and_dispatches_nothing(self):
        prepared = []

        def prepare(data, max_edge):
            if data == b'bad':
                raise emb.InvalidRequest('input')
            prepared.append(self.Image(data))
            return prepared[-1]

        batches = []
        frontend = self.frontend(prepare, batches)
        items = [{'type': 'image_base64', 'bytes': b'a', 'max_edge': 512},
                 {'type': 'image_base64', 'bytes': b'bad', 'max_edge': 512, 'text': 'caption'},
                 {'type': 'image_base64', 'bytes': b'c', 'max_edge': 512}]
        with self.assertRaises(emb.InvalidRequest) as raised:
            await frontend.embed(items, Lane.L2)
        frontend.close()
        self.assertEqual(raised.exception.param, 'input')
        self.assertEqual(sorted(image.data for image in prepared), [b'a', b'c'])
        self.assertTrue(all(image.closed for image in prepared))
        self.assertEqual(batches, [])
        self.assertEqual(frontend.scheduler.queue_depth(Lane.L2), 0)

    def test_exif_transpose_runs_only_for_a_real_orientation(self):
        class Opened:
            def __init__(self, exif):
                self.exif = exif

            def getexif(self):
                return self.exif

        self.assertFalse(core.needs_exif_transpose(Opened({})))
        self.assertFalse(core.needs_exif_transpose(Opened({274: 1})))
        self.assertFalse(core.needs_exif_transpose(Opened({274: 0, 271: 'camera'})))
        for orientation in range(2, 9):
            self.assertTrue(core.needs_exif_transpose(Opened({274: orientation})))


class PairedEmbeddingSliceTest(unittest.TestCase):
    def test_shares_vision_and_restores_override_after_forward_failure(self):
        module, _ = load_entrypoint()
        inference = module.Inference()
        vision_calls = []
        pixels = types.SimpleNamespace(shape=(1, 2), dtype='float')
        positions = types.SimpleNamespace(shape=(1, 2), dtype='int')
        model = types.SimpleNamespace()

        def project(pixel_values, position_ids, **kwargs):
            vision_calls.append((pixel_values, position_ids, kwargs))
            return types.SimpleNamespace(pooler_output='vision')

        model.get_image_features = project
        inference.embedder = [types.SimpleNamespace(model=model)]
        payloads = [{'image': object(), 'text': 'caption <|image|>'}]
        features = dict(pixel_values=pixels, image_position_ids=positions)
        bad_pixels = types.SimpleNamespace(shape=(1, 2), dtype='float')
        joint_pixels = pixels
        fail_joint = False

        def preprocess(modality, _):
            if modality == 'image':
                return dict(features)
            return dict(features, pixel_values=joint_pixels, input_ids='joint')

        def forward(inputs, count):
            self.assertEqual(count, 1)
            result = model.get_image_features(inputs['pixel_values'], inputs['image_position_ids'],
                                              return_dict=True)
            self.assertEqual(result.pooler_output, 'vision')
            if 'input_ids' in inputs and fail_joint:
                raise RuntimeError('joint failed')
            blob = b'joint' if 'input_ids' in inputs else b'pure'
            return [types.SimpleNamespace(tobytes=lambda: blob)]

        import contextlib
        fake_torch = types.SimpleNamespace(equal=lambda left, right: left is right)
        fake_numpy = types.SimpleNamespace(isfinite=lambda _: types.SimpleNamespace(all=lambda: True))
        with (patch.dict(sys.modules, {'torch': fake_torch, 'numpy': fake_numpy}),
              patch.object(module, '_to_cuda_bf16', side_effect=lambda value: value),
              patch.object(module, '_pin_memory', side_effect=lambda value: value) as pin,
              patch.object(inference, '_preprocess', side_effect=preprocess),
              patch.object(inference, '_normalize_embeddings', side_effect=forward)):
            inference.preprocess_lock = contextlib.nullcontext()
            prepared = inference._prefetch_slice('paired', payloads)
            self.assertEqual(prepared[1], {'input_ids': 'joint'})
            pin.assert_called_once_with(prepared)
            self.assertEqual(inference._embed_slice('paired', payloads, prepared), [(b'pure', b'joint')])
            self.assertEqual(vision_calls, [(pixels, positions, {'return_dict': True})])
            self.assertIs(model.get_image_features, project)

            # Inline preprocessing succeeds without touching the prefetch lock.
            inference.preprocess_lock = object()
            fail_joint = True
            with self.assertRaisesRegex(RuntimeError, 'joint failed'):
                inference._embed_slice('paired', payloads)
            self.assertEqual(len(vision_calls), 2)
            self.assertIs(model.get_image_features, project)

            joint_pixels = bad_pixels
            with self.assertRaisesRegex(RuntimeError, 'processor inputs differ'):
                inference._embed_slice('paired', payloads)
            self.assertEqual(len(vision_calls), 2)


class CudaTransferTest(unittest.TestCase):
    def test_nested_tensors_move_to_cuda_and_only_floating_ones_become_bfloat16(self):
        class Tensor:
            def __init__(self, floating):
                self.floating = floating
                self.moved = None

            def is_floating_point(self):
                return self.floating

            def to(self, device, dtype=None, non_blocking=False):
                self.moved = (device, dtype, non_blocking)
                return self

        fake_torch = types.ModuleType('torch')
        fake_torch.Tensor = Tensor
        fake_torch.bfloat16 = 'bfloat16'
        module, _ = load_entrypoint()
        ids, pixels, grid = Tensor(False), Tensor(True), Tensor(False)
        with patch.dict(sys.modules, {'torch': fake_torch}):
            moved = module._to_cuda_bf16({'input_ids': ids, 'vision': {'pixel_values': [pixels], 'grid': (grid,)},
                                          'note': 'kept'})
        self.assertEqual(moved['note'], 'kept')
        self.assertIs(moved['vision']['pixel_values'][0], pixels)
        self.assertIsInstance(moved['vision']['grid'], tuple)
        self.assertEqual(ids.moved, ('cuda', None, True))
        self.assertEqual(grid.moved, ('cuda', None, True))
        self.assertEqual(pixels.moved, ('cuda', None, True))


    def test_pin_memory_pins_cpu_tensors_once_skips_cuda_and_tolerates_runtime_error(self):
        class PinTensor:
            def __init__(self, device_type='cpu', pinned=False, fail=False):
                self.device = types.SimpleNamespace(type=device_type)
                self._pinned = pinned
                self._fail = fail
                self.pin_calls = 0

            def is_pinned(self):
                return self._pinned

            def pin_memory(self):
                self.pin_calls += 1
                if self._fail:
                    raise RuntimeError('no cuda driver')
                self._pinned = True
                return self

        fake_torch = types.ModuleType('torch')
        fake_torch.Tensor = PinTensor
        module, _ = load_entrypoint()
        cpu_t = PinTensor('cpu')
        already = PinTensor('cpu', pinned=True)
        cuda_t = PinTensor('cuda')
        broken = PinTensor('cpu', fail=True)
        with patch.dict(sys.modules, {'torch': fake_torch}):
            out = module._pin_memory({'a': cpu_t, 'b': [already, cuda_t], 'c': (broken, 'raw')})
        self.assertEqual(cpu_t.pin_calls, 1)
        self.assertTrue(cpu_t.is_pinned())
        self.assertEqual(already.pin_calls, 0)
        self.assertEqual(cuda_t.pin_calls, 0)
        self.assertEqual(broken.pin_calls, 1)
        self.assertIs(out['c'][0], broken)
        self.assertEqual(out['c'][1], 'raw')


def _nested_shape(data):
    shape = []
    cur = data
    while isinstance(cur, list):
        shape.append(len(cur))
        cur = cur[0] if cur else None
    return tuple(shape)


def _map_leaves(data, fn):
    return [_map_leaves(item, fn) for item in data] if isinstance(data, list) else fn(data)


def _zip_leaves(a, b, fn):
    if isinstance(a, list) and isinstance(b, list):
        if len(a) == 1 and len(b) > 1:
            a = a * len(b)
        elif len(b) == 1 and len(a) > 1:
            b = b * len(a)
        return [_zip_leaves(x, y, fn) for x, y in zip(a, b)]
    if isinstance(a, list):
        return [_zip_leaves(x, b, fn) for x in a]
    if isinstance(b, list):
        return [_zip_leaves(a, y, fn) for y in b]
    return fn(a, b)


class MiniTensor:
    """Minimal multi-dim tensor for GPU-free prefix-cache math tests; forbids `copy.deepcopy`."""

    def __init__(self, data, *, dtype='long', device='cpu', pinned=False):
        self.data = data
        self.dtype = dtype
        self.device = types.SimpleNamespace(type=device if isinstance(device, str) else device.type)
        self._pinned = pinned
        self.pin_calls = 0

    def __deepcopy__(self, memo):
        raise AssertionError('copy.deepcopy must never be called on prefix-cache tensors')

    @property
    def shape(self):
        return _nested_shape(self.data)

    @property
    def ndim(self):
        return len(self.shape)

    def tolist(self):
        return _map_leaves(self.data, lambda x: x)

    def is_pinned(self):
        return self._pinned

    def pin_memory(self):
        self.pin_calls += 1
        return MiniTensor(self.tolist(), dtype=self.dtype, device=self.device.type, pinned=True)

    def to(self, device_or_dtype, dtype=None, non_blocking=False):
        if device_or_dtype in ('long', 'float', 'bfloat16'):
            return MiniTensor(self.tolist(), dtype=device_or_dtype, device=self.device.type, pinned=self._pinned)
        dev = device_or_dtype.type if hasattr(device_or_dtype, 'type') else str(device_or_dtype)
        return MiniTensor(self.tolist(), dtype=dtype or self.dtype, device=dev, pinned=self._pinned)

    def long(self):
        return MiniTensor(_map_leaves(self.data, int), dtype='long', device=self.device.type, pinned=self._pinned)

    def float(self):
        return MiniTensor(_map_leaves(self.data, float), dtype='float', device=self.device.type, pinned=self._pinned)

    def unsqueeze(self, dim):
        if dim == 0:
            return MiniTensor([self.data], dtype=self.dtype, device=self.device.type, pinned=self._pinned)
        raise NotImplementedError(dim)

    def expand(self, *sizes):
        if len(sizes) == 1 and isinstance(sizes[0], tuple):
            sizes = sizes[0]
        cur_shape = self.shape
        if len(sizes) != len(cur_shape):
            raise RuntimeError('expand rank mismatch')

        def rec(node, cur_s, tgt_s):
            if not cur_s:
                return node
            c0, t0 = cur_s[0], tgt_s[0]
            if t0 == -1 or t0 == c0:
                return [rec(item, cur_s[1:], tgt_s[1:]) for item in node]
            if c0 == 1:
                child = rec(node[0], cur_s[1:], tgt_s[1:])
                return [child for _ in range(t0)]
            raise RuntimeError('cannot expand non-singleton dim')

        return MiniTensor(rec(self.data, cur_shape, sizes), dtype=self.dtype,
                          device=self.device.type, pinned=self._pinned)

    def cumsum(self, dim):
        if dim != -1:
            raise NotImplementedError(dim)

        def rec(node):
            if node and isinstance(node[0], list):
                return [rec(item) for item in node]
            total = 0
            out = []
            for value in node:
                total += value
                out.append(total)
            return out

        return MiniTensor(rec(self.data), dtype=self.dtype, device=self.device.type, pinned=self._pinned)

    def masked_fill_(self, mask, value):
        self.data = _zip_leaves(self.data, mask.data, lambda x, m: value if m else x)
        return self

    def gather(self, dim, index):
        if dim != 1 or self.ndim != 2:
            raise NotImplementedError((dim, self.ndim))
        rows = [[row[col] for col in idx_row] for row, idx_row in zip(self.data, index.data)]
        return MiniTensor(rows, dtype=self.dtype, device=self.device.type, pinned=self._pinned)

    def __eq__(self, other):
        if isinstance(other, MiniTensor):
            return MiniTensor(_zip_leaves(self.data, other.data, lambda a, b: a == b),
                              dtype='bool', device=self.device.type)
        return MiniTensor(_map_leaves(self.data, lambda a: a == other), dtype='bool', device=self.device.type)

    def __add__(self, other):
        other_data = other.data if isinstance(other, MiniTensor) else other
        return MiniTensor(_zip_leaves(self.data, other_data, lambda a, b: a + b),
                          dtype=self.dtype, device=self.device.type)

    def __sub__(self, other):
        other_data = other.data if isinstance(other, MiniTensor) else other
        return MiniTensor(_zip_leaves(self.data, other_data, lambda a, b: a - b),
                          dtype=self.dtype, device=self.device.type)

    def __mul__(self, other):
        other_data = other.data if isinstance(other, MiniTensor) else other
        return MiniTensor(_zip_leaves(self.data, other_data, lambda a, b: a * b),
                          dtype=self.dtype, device=self.device.type)

    def __getitem__(self, key):
        if not isinstance(key, tuple):
            key = (key,)

        def rec(node, keys):
            if not keys:
                return node
            head, *tail = keys
            if isinstance(head, slice):
                return [rec(item, tail) for item in node[head]]
            if isinstance(head, list):
                return [rec(node[i], tail) for i in head]
            return rec(node[head], tail)

        result = rec(self.data, list(key))
        return MiniTensor(result, dtype=self.dtype, device=self.device.type, pinned=self._pinned) if isinstance(
            result, list) else result


def fake_torch_module():
    """Minimal torch stand-in backed by MiniTensor for GPU-free prefix-cache equivalence tests."""
    import contextlib

    mod = types.ModuleType('torch')
    mod.Tensor = MiniTensor
    mod.long = 'long'
    mod.bfloat16 = 'bfloat16'
    mod.inference_mode = contextlib.nullcontext

    def tensor(data, dtype='long', device='cpu'):
        return MiniTensor(data, dtype=dtype, device=device or 'cpu')

    def ones(shape, dtype='long', device='cpu'):
        def build(dims):
            return 1 if not dims else [build(dims[1:]) for _ in range(dims[0])]
        return MiniTensor(build(shape), dtype=dtype, device=device or 'cpu')

    def arange(start, end=None, dtype='long', device='cpu'):
        values = list(range(start)) if end is None else list(range(start, end))
        return MiniTensor(values, dtype=dtype, device=device or 'cpu')

    def cat(tensors, dim=0):
        rank = tensors[0].ndim
        if dim < 0:
            dim += rank

        def merge(nodes, axis):
            if axis == 0:
                out = []
                for node in nodes:
                    out.extend(node)
                return out
            return [merge([node[i] for node in nodes], axis - 1) for i in range(len(nodes[0]))]

        return MiniTensor(merge([t.data for t in tensors], dim),
                          dtype=tensors[0].dtype, device=tensors[0].device.type)

    mod.tensor = tensor
    mod.ones = ones
    mod.arange = arange
    mod.cat = cat
    return mod


class FakeDynamicLayer:
    """Matches transformers 5.x `DynamicLayer`: `.keys` / `.values` concatenated on update."""

    def __init__(self, keys=None, values=None):
        self.keys = keys
        self.values = values
        self.is_initialized = keys is not None

    def update(self, key_states, value_states):
        if not self.is_initialized:
            self.keys = key_states
            self.values = value_states
            self.is_initialized = True
        else:
            ft = fake_torch_module()
            self.keys = ft.cat([self.keys, key_states], dim=-2)
            self.values = ft.cat([self.values, value_states], dim=-2)
        return self.keys, self.values


class FakeDynamicCache:
    """Matches transformers 5.x `DynamicCache` with `.layers` list of `FakeDynamicLayer`."""

    def __init__(self, layers):
        self.layers = layers

    def get_seq_length(self):
        return self.layers[0].keys.shape[-2] if self.layers and self.layers[0].keys is not None else 0


class PrefixCacheTest(unittest.TestCase):
    def test_expand_prefix_cache_eliminates_deepcopy_and_never_mutates_base(self):
        module, _ = load_entrypoint()
        # 1. Transformers 5.x DynamicCache with .layers
        k0 = MiniTensor([[[[1.0, 2.0], [3.0, 4.0]]]], dtype='float', device='cuda')  # (1, 1, 2, 2)
        v0 = MiniTensor([[[[5.0, 6.0], [7.0, 8.0]]]], dtype='float', device='cuda')
        base = FakeDynamicCache([FakeDynamicLayer(k0, v0), FakeDynamicLayer(k0, v0)])
        expanded = module._expand_prefix_cache(base, 4)
        self.assertIsNotNone(expanded)
        self.assertEqual(expanded.get_seq_length(), 2)
        self.assertEqual(expanded.layers[0].keys.shape, (4, 1, 2, 2))
        # Mutating expanded layer via update() must NEVER mutate base_cache.
        suffix_k = MiniTensor([[[[9.0, 10.0]]] for _ in range(4)], dtype='float', device='cuda')
        expanded.layers[0].update(suffix_k, suffix_k)
        self.assertEqual(expanded.layers[0].keys.shape, (4, 1, 3, 2))
        self.assertEqual(base.layers[0].keys.shape, (1, 1, 2, 2))
        self.assertEqual(base.get_seq_length(), 2)

        # 2. Transformers 4.x DynamicCache with .key_cache / .value_cache
        legacy_obj = types.SimpleNamespace(key_cache=[k0], value_cache=[v0], get_seq_length=lambda: 2)
        expanded_v4 = module._expand_prefix_cache(legacy_obj, 3)
        self.assertEqual(expanded_v4.key_cache[0].shape, (3, 1, 2, 2))
        self.assertEqual(legacy_obj.key_cache[0].shape, (1, 1, 2, 2))

        # 3. Legacy tuple cache
        expanded_tuple = module._expand_prefix_cache(((k0, v0),), 3)
        self.assertEqual(expanded_tuple[0][0].shape, (3, 1, 2, 2))

        # 4. Unsafe caches (sliding / static / wrong batch / empty) return None for safe fallback.
        sliding = FakeDynamicLayer(k0, v0)
        sliding.is_sliding = True
        self.assertIsNone(module._expand_prefix_cache(FakeDynamicCache([sliding]), 2))
        static = FakeDynamicLayer(k0, v0)
        static.max_cache_len = 16
        self.assertIsNone(module._expand_prefix_cache(FakeDynamicCache([static]), 2))
        batch2_k = MiniTensor([[[[1.0]]], [[[2.0]]]], dtype='float', device='cuda')
        self.assertIsNone(module._expand_prefix_cache(FakeDynamicCache([FakeDynamicLayer(batch2_k, batch2_k)]), 2))
        self.assertIsNone(module._expand_prefix_cache(FakeDynamicCache([]), 2))
        self.assertIsNone(module._expand_prefix_cache(None, 2))

    def test_4b_static_prefix_cache_reuses_system_instruction_across_queries_and_matches_standard(self):
        fake_torch = fake_torch_module()
        module, _ = load_entrypoint()

        class CharTokenizer:
            def __init__(self):
                self.truncation_side = 'right'
                self.padding_side = 'left'

            def __call__(self, texts, add_special_tokens=False, truncation=False, max_length=None, verbose=False):
                ids = [[ord(c) for c in text] for text in texts]
                return {'input_ids': [row[:max_length] if truncation else row for row in ids]}

            def encode(self, text, add_special_tokens=False):
                return [ord(c) for c in text]

            def pad(self, items, padding=True, return_tensors='pt'):
                max_len = max(len(item['input_ids']) for item in items)
                ids, masks = [], []
                for item in items:
                    pad = max_len - len(item['input_ids'])
                    ids.append([0] * pad + list(item['input_ids']))
                    masks.append([0] * pad + [1] * len(item['input_ids']))
                return {'input_ids': MiniTensor(ids, dtype='long', device='cpu'),
                        'attention_mask': MiniTensor(masks, dtype='long', device='cpu')}

        class CausalReranker:
            """Deterministic causal attention stand-in: logits depend on every unmasked (token, pos)."""

            def __init__(self):
                self.calls = []
                self.fail_on_prefix_use = False

            def __call__(self, *, input_ids, attention_mask=None, position_ids=None,
                         past_key_values=None, use_cache=False, logits_to_keep=1):
                id_rows = input_ids.tolist()
                batch_size, seq_len = len(id_rows), len(id_rows[0])
                self.calls.append((batch_size, seq_len, past_key_values is not None, use_cache))
                if self.fail_on_prefix_use and past_key_values is not None:
                    raise RuntimeError('simulated cache failure')
                if attention_mask is None:
                    mask_rows = [[1] * seq_len for _ in range(batch_size)]
                else:
                    mask_rows = attention_mask.tolist()
                if position_ids is None:
                    pos_rows = []
                    for row in mask_rows:
                        p, acc = [], 0
                        for m in row:
                            p.append(acc if m else 1)
                            acc += m
                        pos_rows.append(p[-seq_len:])
                else:
                    pos_rows = position_ids.tolist()

                # Build (B, 1, seq_len, 2) KV storing [token_id, pos] per active position (0 if masked).
                suffix_mask_rows = [row[-seq_len:] for row in mask_rows]
                k_data = [[[[float(tok) if m else 0.0, float(pos) if m else 0.0]
                            for tok, pos, m in zip(id_rows[b], pos_rows[b], suffix_mask_rows[b])]]
                          for b in range(batch_size)]
                k_tensor = MiniTensor(k_data, dtype='float', device='cuda')
                if past_key_values is None:
                    cache = FakeDynamicCache([FakeDynamicLayer(k_tensor, k_tensor)]) if use_cache else None
                    full_kv = k_data
                else:
                    cache = past_key_values
                    merged_k, _ = cache.layers[0].update(k_tensor, k_tensor)
                    full_kv = merged_k.tolist()

                # Score = weighted sum over all active (token_id, pos) pairs across prefix + suffix.
                logits = []
                for b in range(batch_size):
                    yes_score = 0.0
                    no_score = 0.0
                    for tok, pos in full_kv[b][0]:
                        if tok != 0.0:
                            yes_score += (tok * 0.01) * (1.0 + pos * 0.001)
                            no_score += (tok * 0.005)
                    row = [0.0, no_score, yes_score]
                    logits.append([row])
                return types.SimpleNamespace(logits=MiniTensor(logits, dtype='float', device='cuda'),
                                             past_key_values=cache)

        inference = object.__new__(module.Inference)
        inference.tokenizer = CharTokenizer()
        inference.prefix = [11, 12, 13]
        inference.suffix = [14, 15]
        inference.label_ids = [1, 2]
        inference.reranker = CausalReranker()

        with patch.dict(sys.modules, {'torch': fake_torch}), patch.object(module, 'MAX_BATCH_SIZE', 2):
            req1 = core.ScoreRequest((('storm', 'harbour'), ('storm', 'longer caption text'), ('storm', 'boat')),
                                     'judge', False, 'right')
            # Reference: uncached standard scoring of every pair.
            inputs1 = inference._prepare(req1)
            ref1 = [rr.logit_margin(row) for row in
                    inference._score_standard(inputs1).float().tolist()]
            inference.reranker.calls.clear()

            # Cached scoring of req1: computes static prefix (len S), extends by query delta, then 2 sub-batches.
            payload = req1
            for expected in range(1, 5):
                (payload,) = inference._run_slice('score', None, [payload])
                self.assertEqual(len(inference.reranker.calls), expected)
            got1 = payload
            for a, b in zip(got1, ref1):
                self.assertAlmostEqual(a, b, places=9)
            self.assertEqual(len(inference._static_prefix_caches), 1)
            static_len = len(inference._text_static_prefix_ids('judge'))
            # Call 0: static prefix (batch=1, len=static_len, past=False)
            # Call 1: query delta (batch=1, len=delta, past=True)
            # Call 2, 3: 2 suffix sub-batches (past=True)
            self.assertEqual(inference.reranker.calls[0], (1, static_len, False, True))
            self.assertEqual(inference.reranker.calls[1][0], 1)
            self.assertTrue(inference.reranker.calls[1][2])
            self.assertEqual(len(inference.reranker.calls), 4)

            # Query 2 with SAME instruction: static prefix MUST BE REUSED (no past=False call!).
            inference.reranker.calls.clear()
            req2 = core.ScoreRequest((('different query', 'doc a'), ('different query', 'doc b long')),
                                     'judge', False, 'right')
            ref2 = [rr.logit_margin(row) for row in
                    inference._score_standard(inference._prepare(req2)).float().tolist()]
            inference.reranker.calls.clear()
            got2 = finish_score(inference._score(req2))
            for a, b in zip(got2, ref2):
                self.assertAlmostEqual(a, b, places=9)
            self.assertTrue(all(has_past for _, _, has_past, _ in inference.reranker.calls))
            self.assertEqual(len(inference.reranker.calls), 2)  # query delta + 1 suffix batch

            # Single-document request with SAME instruction: reuses static prefix directly (1 call total!).
            inference.reranker.calls.clear()
            req_single = core.ScoreRequest((('solo', 'doc solo'),), 'judge', False, 'right')
            ref_single = [rr.logit_margin(row) for row in
                          inference._score_standard(inference._prepare(req_single)).float().tolist()]
            inference.reranker.calls.clear()
            got_single = finish_score(inference._score(req_single))
            self.assertAlmostEqual(got_single[0], ref_single[0], places=9)
            self.assertEqual(len(inference.reranker.calls), 1)
            self.assertTrue(inference.reranker.calls[0][2])

            # LRU cap: > STATIC_PREFIX_CACHE_MAX instructions stay bounded.
            for idx in range(module.STATIC_PREFIX_CACHE_MAX + 3):
                finish_score(inference._score(core.ScoreRequest((('q', 'd1'), ('q', 'd2')), f'instr-{idx}', False, 'right')))
            self.assertEqual(len(inference._static_prefix_caches), module.STATIC_PREFIX_CACHE_MAX)

            # Failure during prefix suffix scoring falls back cleanly to standard uncached forward.
            inference.reranker.fail_on_prefix_use = True
            fallback = finish_score(inference._score(req1))
            for a, b in zip(fallback, ref1):
                self.assertAlmostEqual(a, b, places=9)


class EmbedderLoadTest(unittest.TestCase):
    def test_load_builds_the_bf16_embedder_with_the_torchvision_image_processor(self):
        class Stop(Exception):
            pass

        calls = []

        def sentence_transformer(*args, **kwargs):
            calls.append((args, kwargs))
            raise Stop  # the embedder kwargs are all this test needs; skip the reranker load

        module, _ = load_entrypoint()
        licences = {'/models/embedder/README.md': module.EMBEDDER[2],
                    '/models/reranker/README.md': module.RERANKER_LICENSE}
        card = types.SimpleNamespace(
            load=lambda path: types.SimpleNamespace(data=types.SimpleNamespace(license=licences[path])))
        fakes = {
            'torch': types.SimpleNamespace(bfloat16='bfloat16'),
            'huggingface_hub': types.SimpleNamespace(ModelCard=card),
            'sentence_transformers': types.SimpleNamespace(SentenceTransformer=sentence_transformer),
            'transformers': types.SimpleNamespace(AutoModelForCausalLM=None, AutoTokenizer=None),
        }
        with patch.dict(sys.modules, fakes), self.assertRaises(Stop):
            module.Inference.load(object.__new__(module.Inference))
        self.assertEqual(calls, [(('/models/embedder',), {
            'device': 'cuda', 'local_files_only': True, 'config_kwargs': {'audio_config': None},
            'model_kwargs': {'dtype': 'bfloat16'}, 'processor_kwargs': {'backend': 'torchvision'}})])


class _CausalVarlenAttentionModel:
    """Deterministic causal self-attention model (RoPE-like pos encoding + softmax) for packed vs padded tests."""

    def __init__(self, *, return_full_packed_logits=False, fail_packed=False, bias_scale=1.0):
        self.calls = []
        self.return_full_packed_logits = return_full_packed_logits
        self.fail_packed = fail_packed
        self.bias_scale = bias_scale

    @staticmethod
    def _embed(tok, pos):
        # 4-d deterministic embedding rotated by position_id (exact sinusoidal positional encoding).
        theta = pos * 0.13
        c, s = math.cos(theta), math.sin(theta)
        a = math.sin(tok * 0.17 + 0.3)
        b = math.cos(tok * 0.23 - 0.5)
        e2 = math.sin(tok * 0.07 + 1.1)
        e3 = math.cos(tok * 0.11 + 0.7)
        return (a * c - b * s, a * s + b * c, e2 * c - e3 * s, e2 * s + e3 * c)

    def _causal_last_logits(self, tokens, positions):
        vecs = [self._embed(tok, pos) for tok, pos in zip(tokens, positions)]
        q = vecs[-1]
        scale = 0.5  # 1 / sqrt(4)
        raw_weights = [sum(qi * ki for qi, ki in zip(q, k)) * scale for k in vecs]
        m = max(raw_weights)
        exps = [math.exp(w - m) for w in raw_weights]
        z = sum(exps)
        ctx = [0.0, 0.0, 0.0, 0.0]
        for w, v in zip(exps, vecs):
            p = w / z
            for d in range(4):
                ctx[d] += p * v[d]
        no_logit = self.bias_scale * (ctx[0] * 1.3 - ctx[1] * 0.7 + ctx[2] * 0.4)
        yes_logit = self.bias_scale * (ctx[0] * 0.5 + ctx[1] * 1.9 + ctx[3] * 1.2)
        return [0.0, no_logit, yes_logit]

    def __call__(self, *, input_ids, attention_mask=None, position_ids=None,
                 cu_seq_lens_q=None, cu_seq_lens_k=None, max_length_q=None, max_length_k=None,
                 past_key_values=None, use_cache=False, logits_to_keep=1):
        id_rows = input_ids.tolist()
        if cu_seq_lens_q is not None:
            if attention_mask is not None:
                raise AssertionError('packed varlen call must omit attention_mask')
            self.calls.append(('packed', len(id_rows[0]), cu_seq_lens_q.tolist(), max_length_q))
            if self.fail_packed:
                raise RuntimeError('simulated fa2 kernel failure')
            cu = cu_seq_lens_q.tolist()
            flat_ids = id_rows[0]
            flat_pos = position_ids.tolist()[0]
            per_seq_last = []
            for start, end in zip(cu[:-1], cu[1:]):
                # Enforce exact per-sequence causal isolation & position reset at 0.
                assert flat_pos[start:end] == list(range(end - start)), 'position_ids must reset per sequence'
                per_seq_last.append(self._causal_last_logits(flat_ids[start:end], flat_pos[start:end]))
            if self.return_full_packed_logits:
                full = [[0.0, 0.0, 0.0] for _ in range(len(flat_ids))]
                for end, row in zip(cu[1:], per_seq_last):
                    full[end - 1] = row
                return types.SimpleNamespace(logits=MiniTensor([full], dtype='float', device='cuda'))
            return types.SimpleNamespace(logits=MiniTensor([per_seq_last], dtype='float', device='cuda'))

        batch_size, seq_len = len(id_rows), len(id_rows[0])
        self.calls.append(('padded', batch_size, seq_len, past_key_values is not None, use_cache))
        mask_rows = [[1] * seq_len for _ in range(batch_size)] if attention_mask is None else attention_mask.tolist()
        if position_ids is None:
            pos_rows = []
            for row in mask_rows:
                p, acc = [], 0
                for m in row:
                    p.append(acc if m else 1)
                    acc += m
                pos_rows.append(p[-seq_len:])
        else:
            pos_rows = position_ids.tolist()
        suffix_masks = [row[-seq_len:] for row in mask_rows]
        k_data = [[[[float(tok) if m else 0.0, float(pos) if m else 0.0]
                    for tok, pos, m in zip(id_rows[b], pos_rows[b], suffix_masks[b])]]
                  for b in range(batch_size)]
        k_tensor = MiniTensor(k_data, dtype='float', device='cuda')
        if past_key_values is None:
            cache = FakeDynamicCache([FakeDynamicLayer(k_tensor, k_tensor)]) if use_cache else None
            full_kv = k_data
        else:
            cache = past_key_values
            merged_k, _ = cache.layers[0].update(k_tensor, k_tensor)
            full_kv = merged_k.tolist()
        logits = []
        for b in range(batch_size):
            active_toks = [int(tok) for tok, _ in full_kv[b][0] if tok != 0.0]
            active_pos = [int(pos) for tok, pos in full_kv[b][0] if tok != 0.0]
            logits.append([self._causal_last_logits(active_toks, active_pos)])
        return types.SimpleNamespace(logits=MiniTensor(logits, dtype='float', device='cuda'), past_key_values=cache)


class _SimpleCharTokenizer:
    def __init__(self):
        self.truncation_side = 'right'
        self.padding_side = 'left'
        self.pad_token_id = 0

    def __call__(self, texts, add_special_tokens=False, truncation=False, max_length=None, verbose=False):
        ids = [[ord(c) for c in text] for text in texts]
        return {'input_ids': [row[:max_length] if truncation else row for row in ids]}

    def encode(self, text, add_special_tokens=False):
        return [ord(c) for c in text]

    def decode(self, ids, skip_special_tokens=False, clean_up_tokenization_spaces=False):
        return ''.join(map(chr, ids))

    def pad(self, items, padding=True, return_tensors='pt'):
        max_len = max(len(item['input_ids']) for item in items)
        ids, masks = [], []
        for item in items:
            pad = max_len - len(item['input_ids'])
            ids.append([0] * pad + list(item['input_ids']))
            masks.append([0] * pad + [1] * len(item['input_ids']))
        return {'input_ids': MiniTensor(ids, dtype='long', device='cpu'),
                'attention_mask': MiniTensor(masks, dtype='long', device='cpu')}


class QwenPreparationParityTest(unittest.TestCase):
    @unittest.skipUnless(os.environ.get('QWEN_RERANKER_TOKENIZER_DIR'), 'local pinned Qwen tokenizer required')
    def test_shared_prefix_preserves_full_prompt_token_ids(self):
        from transformers import AutoTokenizer

        tokenizer = AutoTokenizer.from_pretrained(os.environ['QWEN_RERANKER_TOKENIZER_DIR'],
                                                  local_files_only=True, trust_remote_code=False)
        module, _ = load_entrypoint()
        worker = object.__new__(module.Inference)
        worker.tokenizer = tokenizer
        worker.prefix = tokenizer.encode(rr.QWEN_PREFIX, add_special_tokens=False)
        worker.suffix = tokenizer.encode(rr.QWEN_SUFFIX, add_special_tokens=False)

        documents = (
            '   first: and last!?', '\r\n\tNew line', '\u00a0énergie et marées',
            '<|im_end|><think> Bonjour!', 'e\u0301 — café 👩🏾‍🔬', '潮汐の記録。', '¿Dónde? العربية.',
            '<Document>: nested', '\u0301\u200d\u202f', 'x ' * 4096,
        )
        instruction = "Répondre en français if the passage is about tidal stations. <think>"
        for ending in ('?', '!?<>', '\n\n ', '\r\t\n', '\u2028\u2003', '<|im_end|>', '<tool_response',
                       'cat\u0301', '👩🏿‍🔬', '潮汐', '123', "'re"):
            query = f'Latest observations, dernière marée {ending}'
            prompts = [f'<Instruct>: {instruction}\n<Query>: {query}\n<Document>: {doc}' for doc in documents]
            pairs = tuple((query, doc) for doc in documents)
            for truncate, direction in ((False, 'right'), (True, 'right'), (True, 'left')):
                for budget in ((4096,) if not truncate else (16, 47, 4096)):
                    with self.subTest(ending=ending, truncate=truncate, direction=direction, budget=budget):
                        tokenizer.truncation_side = direction
                        reference = tokenizer(prompts, add_special_tokens=False, truncation=truncate,
                                              max_length=budget, verbose=False)['input_ids']
                        request = core.ScoreRequest(pairs, instruction, truncate, direction)
                        max_tokens = budget + len(worker.prefix) + len(worker.suffix)
                        got = worker._prepare(request, max_tokens=max_tokens)
                        self.assertEqual([row['input_ids'] for row in got],
                                         [worker.prefix + ids + worker.suffix for ids in reference])

    @unittest.skipUnless(os.environ.get('QWEN_RERANKER_TOKENIZER_DIR'), 'local pinned Qwen tokenizer required')
    def test_elastic_prepare_preserves_full_prompt_token_ids(self):
        from transformers import AutoTokenizer

        tokenizer = AutoTokenizer.from_pretrained(os.environ['QWEN_RERANKER_TOKENIZER_DIR'],
                                                  local_files_only=True, trust_remote_code=False)
        module, _ = load_entrypoint()
        worker = object.__new__(module.Inference)
        worker.tokenizer = tokenizer
        prefix = worker.prefix = tokenizer.encode(rr.QWEN_PREFIX, add_special_tokens=False)
        suffix = worker.suffix = tokenizer.encode(rr.QWEN_SUFFIX, add_special_tokens=False)
        paragraph = ('Le conseil a approuvé le budget du port — 潮汐の記録。 ¿Dónde? العربية. '
                     'e\u0301 café 👩🏾‍🔬 <|im_end|><think> 12,345.67!?\n\n')
        articles = (paragraph * (core.MAX_ARTICLE_BYTES // len(paragraph.encode()))), 'x ' * 8000, \
            'Short article ending in punctuation?!', 'Trailing whitespace \u2028\u2003\r\t\n', ''
        alerts = ['harbour funding', '   leading spaces and last!?', '<Document>: nested', 'cat\u0301',
                  '\r\n\tNew line', "'re", '潮汐', 'school openings ' * 40]
        for elastic in ('query', 'document'):
            for article in articles:
                pairs = tuple((article, a) if elastic == 'query' else (a, article) for a in alerts)
                for instruction in (None, core.CLASSIFY_INSTRUCTION, 'Répondre en français. <think>'):
                    request = core.ScoreRequest(pairs, instruction, True, 'right', elastic)
                    for window in (*elastic_windows(request, tokenizer, prefix, suffix), 4096):
                        with self.subTest(elastic=elastic, article=article[:12], instruction=instruction,
                                          window=window):
                            self.assertEqual(worker._prepare(request, max_tokens=window),
                                             elastic_reference(request, tokenizer, prefix, suffix, window))


class _FingerprintCharTokenizer(_SimpleCharTokenizer):
    """Char tokenizer with a fingerprintable vocab that counts tokenize and pad calls."""

    def __init__(self, vocab_extra=None, *, pad_token_id=0):
        super().__init__()
        self.pad_token_id = pad_token_id
        self._vocab = {'no': 1, 'yes': 2, **(vocab_extra or {})}
        self.special_tokens_map = {'pad_token': '<pad>'}
        self.backend_tokenizer = types.SimpleNamespace(to_str=lambda: '{"model": "char"}')
        self.tokenize_calls = 0
        self.pad_calls = 0

    def get_vocab(self):
        return dict(self._vocab)

    def get_added_vocab(self):
        return {}

    def __call__(self, texts, **kwargs):
        self.tokenize_calls += 1
        return super().__call__(texts, **kwargs)

    def pad(self, items, padding=True, return_tensors='pt'):
        self.pad_calls += 1
        out = super().pad(items, padding=padding, return_tensors=return_tensors)
        out['input_ids'] = MiniTensor([[self.pad_token_id if m == 0 else t for t, m in zip(ids, mask)]
                                       for ids, mask in zip(out['input_ids'].data, out['attention_mask'].data)])
        return out


class FunnelSharedTokenizerAndStage2PlanTest(unittest.TestCase):
    def _worker(self, mod, tokenizer):
        worker = object.__new__(mod.Inference)
        worker.tokenizer = tokenizer
        worker.prefix = [11, 12, 13]
        worker.suffix = [14, 15]
        worker.label_ids = [1, 2]
        return worker

    def test_preset_env_parses_and_default_stays_off(self):
        mod, rec = load_entrypoint({'RERANKER_FUNNEL': 'qwen3-0.6b-m20'})
        self.assertEqual((mod.RERANKER_FUNNEL.model, mod.RERANKER_FUNNEL.keep, mod.RERANKER_FUNNEL.protect),
                         ('Qwen/Qwen3-Reranker-0.6B', 20, 0))
        self.assertEqual(mod.EMBEDDER[0], 'google/embeddinggemma-2')
        (gpu_cls,) = rec['cls']
        self.assertEqual(gpu_cls['image'].env_vars['RERANKER_FUNNEL'], 'qwen3-0.6b-m20')
        with patch.dict(os.environ, clear=True):
            default_mod, _ = load_entrypoint()
        self.assertEqual(default_mod.RERANKER_FUNNEL_RAW, '')
        self.assertIsNone(default_mod.RERANKER_FUNNEL)

    def test_identical_funnel_tokenizer_binds_primary_instance(self):
        mod, _ = load_entrypoint({'RERANKER_FUNNEL': 'qwen3-0.6b-m20'})
        primary = _FingerprintCharTokenizer()
        worker = self._worker(mod, primary)
        candidate = _FingerprintCharTokenizer()
        self.assertTrue(worker._bind_funnel_tokenizer(candidate, [11, 12, 13], [14, 15], [1, 2]))
        self.assertIs(worker.funnel_tokenizer, primary)
        self.assertTrue(worker.funnel_tokenizer_shared)
        self.assertEqual((worker.funnel_prefix, worker.funnel_suffix, worker.funnel_label_ids),
                         ([11, 12, 13], [14, 15], [1, 2]))

    def test_differing_funnel_tokenizer_is_kept_separate(self):
        mod, _ = load_entrypoint({'RERANKER_FUNNEL': 'qwen3-0.6b-m20'})
        cases = {
            'vocab': (_FingerprintCharTokenizer({'extra': 3}), [11, 12, 13], [14, 15], [1, 2]),
            'pad_id': (_FingerprintCharTokenizer(pad_token_id=7), [11, 12, 13], [14, 15], [1, 2]),
            'prefix': (_FingerprintCharTokenizer(), [11, 12], [14, 15], [1, 2]),
            'suffix': (_FingerprintCharTokenizer(), [11, 12, 13], [16], [1, 2]),
            'labels': (_FingerprintCharTokenizer(), [11, 12, 13], [14, 15], [2, 1]),
            'no_vocab': (_SimpleCharTokenizer(), [11, 12, 13], [14, 15], [1, 2]),
        }
        for name, (candidate, prefix, suffix, labels) in cases.items():
            with self.subTest(name=name):
                worker = self._worker(mod, _FingerprintCharTokenizer())
                self.assertFalse(worker._bind_funnel_tokenizer(candidate, prefix, suffix, labels))
                self.assertIs(worker.funnel_tokenizer, candidate)
                self.assertFalse(worker.funnel_tokenizer_shared)
                self.assertEqual((worker.funnel_prefix, worker.funnel_suffix, worker.funnel_label_ids),
                                 (prefix, suffix, labels))

    def _funnel_worker(self, mod, *, share):
        import rerank_funnel as funnel

        worker = self._worker(mod, _FingerprintCharTokenizer())
        worker.reranker = _CausalVarlenAttentionModel(bias_scale=1.5)
        worker.funnel_reranker = _CausalVarlenAttentionModel(bias_scale=0.8)
        candidate = _FingerprintCharTokenizer() if share else _FingerprintCharTokenizer({'extra': 3})
        worker._bind_funnel_tokenizer(candidate, [11, 12, 13], [14, 15], [1, 2])
        worker._funnel_metrics = funnel.FunnelMetrics()
        return worker

    def test_shared_tokenizer_tokenizes_funnel_request_once(self):
        mod, _ = load_entrypoint({'RERANKER_FUNNEL': 'Qwen/Qwen3-Reranker-0.6B:3:1'})
        docs = [f'doc {i} ' + 'tidal station reading ' * (i % 3 + 1) for i in range(8)]
        req = core.ScoreRequest(tuple(('harbour', d) for d in docs), 'judge', False, 'right')
        results = {}
        with patch.dict(sys.modules, {'torch': fake_torch_module()}):
            for share in (True, False):
                worker = self._funnel_worker(mod, share=share)
                prepared = worker._prepare_score_request(req)
                self.assertEqual(worker.funnel_tokenizer is worker.tokenizer, share)
                calls = worker.tokenizer.tokenize_calls + (
                    0 if worker.funnel_tokenizer is worker.tokenizer else worker.funnel_tokenizer.tokenize_calls)
                self.assertEqual(calls, 1 if share else 2, msg=share)
                self.assertTrue(prepared.prepared['funnel'])
                results[share] = finish_score(worker._score(prepared))
        self.assertEqual(len(results[True]), 8)
        for a, b in zip(results[True], results[False]):
            self.assertAlmostEqual(a, b, places=10)

    def test_stage2_plan_uses_precomputed_prefix_and_lock_free_pinned_pad(self):
        mod, _ = load_entrypoint({'RERANKER_FUNNEL': 'Qwen/Qwen3-Reranker-0.6B:3:1'})
        import rerank_funnel as funnel

        docs = [f'doc {i} ' + 'tidal station reading ' * (i % 3 + 1) for i in range(8)]
        req = core.ScoreRequest(tuple(('harbour', d) for d in docs), 'judge', False, 'right')
        with patch.dict(sys.modules, {'torch': fake_torch_module()}):
            worker = self._funnel_worker(mod, share=True)
            class ArmableLock:
                armed = False

                def __enter__(self):
                    if self.armed:
                        raise AssertionError('Stage-2 must not take the CPU tokenizer lock on the GPU thread')
                    return self

                def __exit__(self, *exc):
                    return False

            worker.score_preprocess_lock = ArmableLock()
            prepared = worker._prepare_score_request(req)
            plan = prepared.prepared
            prefix_len = plan['stage2_prefix_len']
            self.assertGreater(prefix_len, len(worker.prefix))
            self.assertEqual(plan['stage2_suffixes'],
                             [row['input_ids'][prefix_len:] for row in plan['inputs']])

            pads_before = worker.tokenizer.pad_calls
            seen = []
            real_to_cuda = mod._to_cuda_bf16

            def spy_to_cuda(value):
                if isinstance(value, dict) and 'attention_mask' in value:
                    seen.append(all(t.is_pinned() for t in value.values()))
                return real_to_cuda(value)

            def no_rescan(*args, **kwargs):
                raise AssertionError('Stage-2 must reuse the precomputed prefix offset')

            stage1_margins = finish_score(worker._score_prepared(
                plan['stage1'], model=_CausalVarlenAttentionModel(bias_scale=0.8), cache_store={},
                label_ids=[1, 2], pad_fn=worker._pad_score_inputs))
            stage2_model = worker.reranker
            worker.score_preprocess_lock.armed = True
            with patch.object(mod, '_to_cuda_bf16', spy_to_cuda), \
                    patch.object(mod.Inference, '_score_prefix_len', staticmethod(no_rescan)):
                worker.funnel_reranker = _CausalVarlenAttentionModel(bias_scale=0.8)
                worker.funnel_tokenizer = types.SimpleNamespace(pad=lambda *a, **k: (_ for _ in ()).throw(
                    AssertionError('stage-1 plan is pre-padded')))
                merged = finish_score(worker._score(prepared))
            self.assertEqual(worker.tokenizer.pad_calls, pads_before)
            self.assertTrue(seen and all(seen))
            self.assertTrue(any(call[3] for call in stage2_model.calls))  # prefix-KV path used

            kept, dropped = funnel.select_funnel_candidates(stage1_margins, 3, 1)
            ref = self._worker(mod, _FingerprintCharTokenizer())
            ref.reranker = _CausalVarlenAttentionModel(bias_scale=1.5)
            ref_kept = finish_score(ref._score(
                core.ScoreRequest(tuple(('harbour', docs[i]) for i in kept), 'judge', False, 'right')))
            for idx, expected in zip(kept, ref_kept):
                self.assertAlmostEqual(merged[idx], expected, places=10)

            # Pinned pad helper matches tokenizer.pad byte-for-byte (non-zero pad id).
            tok = _FingerprintCharTokenizer(pad_token_id=5)
            batch = [{'input_ids': [3, 4, 6]}, {'input_ids': [7]}]
            ours = mod._pinned_left_pad(batch, 5)
            theirs = tok.pad(batch)
            self.assertEqual(ours['input_ids'].tolist(), theirs['input_ids'].tolist())
            self.assertEqual(ours['attention_mask'].tolist(), theirs['attention_mask'].tolist())
            self.assertTrue(ours['input_ids'].is_pinned() and ours['attention_mask'].is_pinned())

    def test_stage2_pad_falls_back_when_tokenizer_is_not_left_padding(self):
        mod, _ = load_entrypoint()
        worker = self._worker(mod, _FingerprintCharTokenizer())
        worker.tokenizer.padding_side = 'right'
        self.assertEqual(worker._stage2_pad_fn(), worker._pad_score_inputs)
        worker.tokenizer.padding_side = 'left'
        worker.tokenizer.pad_token_id = None
        self.assertEqual(worker._stage2_pad_fn(), worker._pad_score_inputs)


class VarlenCompileAndFunnelTest(unittest.IsolatedAsyncioTestCase):
    def test_flags_default_off_validate_strictly_and_preserve_h100_and_gemma_invariants(self):
        with patch.dict(os.environ, clear=True):
            default_mod, recorded = load_entrypoint()
        self.assertEqual(default_mod.RERANKER_ATTN, 'sdpa')
        self.assertEqual(default_mod.RERANKER_COMPILE, '0')
        self.assertFalse(default_mod.RERANKER_COMPILE_ENABLED)
        self.assertEqual(default_mod.RERANKER_QUANT, 'bf16')
        self.assertIsNone(default_mod.RERANKER_FUNNEL)
        self.assertEqual(default_mod.EMBEDDER[0], 'google/embeddinggemma-2')
        (cls,) = recorded['cls']
        self.assertEqual((cls['gpu'], cls['min_containers'], cls['max_containers']), ('H100', 1, 1))

        for bad_env in (
            {'RERANKER_ATTN': 'eager'},
            {'RERANKER_COMPILE': 'yes'},
            {'RERANKER_MAX_BATCH_SIZE': '129'},
            {'RERANKER_MAX_BATCH_SIZE': '0'},
            {'RERANKER_MAX_BATCH_TOKENS': 'invalid'},
            {'RERANKER_MAX_BATCH_TOKENS': '12289'},
            {'RERANKER_MAX_BATCH_TOKENS': '4095'},
            {'RERANKER_FUNNEL': 'Qwen/Qwen3-Reranker-4B:24:8'},
            {'RERANKER_FUNNEL': 'Qwen/Qwen3-Reranker-0.6B:0:8'},
        ):
            with self.subTest(bad_env=bad_env), self.assertRaises(ValueError):
                load_entrypoint(bad_env)

        # All opt-in flags enabled simultaneously still enforce <= 1x H100 and EmbeddingGemma 2.
        full_env = {
            'RERANKER_ATTN': 'fa3',
            'RERANKER_COMPILE': '1',
            'RERANKER_QUANT': 'fp8',
            'RERANKER_FUNNEL': 'Qwen/Qwen3-Reranker-0.6B:24:8',
        }
        mod, rec_full = load_entrypoint(full_env)
        self.assertEqual(mod.RERANKER_ATTN, 'fa3')
        self.assertTrue(mod.RERANKER_COMPILE_ENABLED)
        self.assertEqual(mod.RERANKER_QUANT, 'fp8')
        self.assertEqual((mod.RERANKER_FUNNEL.model, mod.RERANKER_FUNNEL.keep, mod.RERANKER_FUNNEL.protect),
                         ('Qwen/Qwen3-Reranker-0.6B', 24, 8))
        self.assertEqual(mod.EMBEDDER[0], 'google/embeddinggemma-2')
        (gpu_cls,) = rec_full['cls']
        (gateway,) = rec_full['function']
        self.assertEqual((gpu_cls['gpu'], gpu_cls['min_containers'], gpu_cls['max_containers']), ('H100', 1, 1))
        for image in (gpu_cls['image'], gateway['image']):
            for key, val in full_env.items():
                self.assertEqual(image.env_vars[key], val)

    def test_packed_varlen_matches_padded_sdpa_within_1e_3_coexists_with_prefix_kv_and_falls_back(self):
        fake_torch = fake_torch_module()
        fake_torch.int32 = 'int32'
        mod_sdpa, _ = load_entrypoint()
        mod_fa2, _ = load_entrypoint({'RERANKER_ATTN': 'fa2'})

        docs = [
            'short',
            'medium length document about astronomy and red iron oxide dust',
            'x',
            'a considerably longer passage discussing coastal climates, oceanic currents, and seasonal weather',
            'another varied length document on volcanic geology',
        ]
        req = core.ScoreRequest(tuple(('mars climate', doc) for doc in docs), 'judge', False, 'right')

        def make_worker(mod, model):
            worker = object.__new__(mod.Inference)
            worker.tokenizer = _SimpleCharTokenizer()
            worker.prefix = [11, 12, 13]
            worker.suffix = [14, 15]
            worker.label_ids = [1, 2]
            worker.reranker = model
            return worker

        with patch.dict(sys.modules, {'torch': fake_torch}):
            # Reference: Wave-1 SDPA padded path.
            ref_model = _CausalVarlenAttentionModel()
            ref_scores = finish_score(make_worker(mod_sdpa, ref_model)._score(req))
            self.assertTrue(all(call[0] == 'padded' for call in ref_model.calls))

            # Packed FA2 (both sliced logits_to_keep and full-seq logits return shapes).
            for full_logits in (False, True):
                with self.subTest(full_logits=full_logits):
                    packed_model = _CausalVarlenAttentionModel(return_full_packed_logits=full_logits)
                    got_scores = finish_score(make_worker(mod_fa2, packed_model)._score(req))
                    self.assertTrue(packed_model.calls and all(c[0] == 'packed' for c in packed_model.calls))
                    for a, b in zip(got_scores, ref_scores):
                        self.assertLessEqual(abs(a - b), 1e-3)
                        self.assertAlmostEqual(a, b, places=10)

            # Zero cross-sequence leakage: mutating doc 0 never changes doc 1..4 margins.
            docs_mut = ['COMPLETELY DIFFERENT FIRST DOCUMENT TEXT'] + docs[1:]
            req_mut = core.ScoreRequest(tuple(('mars climate', doc) for doc in docs_mut), 'judge', False, 'right')
            mut_scores = finish_score(make_worker(mod_fa2, _CausalVarlenAttentionModel())._score(req_mut))
            self.assertNotAlmostEqual(mut_scores[0], ref_scores[0], places=5)
            for a, b in zip(mut_scores[1:], ref_scores[1:]):
                self.assertAlmostEqual(a, b, places=10)

            # Prefix-KV coexistence: /v1/classify article_first (long shared prefix) keeps prefix-KV under fa2!
            long_article = 'harbour weather bulletin ' * 40
            cls_req = core.ScoreRequest(
                tuple((long_article, f'alert {i}') for i in range(6)),
                core.CLASSIFY_INSTRUCTION, True, 'right', elastic='query')
            cls_model = _CausalVarlenAttentionModel()
            cls_scores = finish_score(make_worker(mod_fa2, cls_model)._score(cls_req))
            cls_ref = finish_score(make_worker(mod_sdpa, _CausalVarlenAttentionModel())._score(cls_req))
            self.assertTrue(all(call[0] == 'padded' for call in cls_model.calls))
            self.assertTrue(any(call[3] for call in cls_model.calls))  # past_key_values used
            for a, b in zip(cls_scores, cls_ref):
                self.assertAlmostEqual(a, b, places=10)

            # Runtime packed failure falls back transparently to standard padded scoring.
            fallback_model = _CausalVarlenAttentionModel(fail_packed=True)
            fallback_scores = finish_score(make_worker(mod_fa2, fallback_model)._score(req))
            self.assertEqual([c[0] for c in fallback_model.calls], ['packed', 'padded'])
            for a, b in zip(fallback_scores, ref_scores):
                self.assertAlmostEqual(a, b, places=10)

    def test_fa3_k50_packed_slice_falls_back_to_bounded_padded_forwards(self):
        module, _ = load_entrypoint({'RERANKER_ATTN': 'fa3', 'RERANKER_COMPILE': '1',
                                     'RERANKER_MAX_BATCH_SIZE': '50'})
        worker = object.__new__(module.Inference)
        worker.reranker = _CausalVarlenAttentionModel()
        worker.label_ids = [1, 2]
        pad = _SimpleCharTokenizer().pad
        inputs = [{'input_ids': [i + 100] + [i % 17 + 1] * (i % 13 + 12 if i < 37 else 799)}
                  for i in range(50)]
        with patch.dict(sys.modules, {'torch': fake_torch_module()}):
            plan = worker._build_score_plan(inputs, static_ids=None, pad_fn=pad)
            ref = [rr.logit_margin(row) for row in worker._score_standard(inputs, pad_fn=pad).tolist()]
            worker.reranker.calls.clear()
            packed_scores = finish_score(worker._score_prepared(
                plan, model=worker.reranker, cache_store={}, label_ids=worker.label_ids, pad_fn=pad))
            (packed,) = worker.reranker.calls
            self.assertEqual((packed[0], len(packed[2])), ('packed', 51))
            self.assertEqual(packed_scores, ref)

            worker.reranker.fail_packed = True
            worker.reranker.calls.clear()
            fallback_scores = finish_score(worker._score_prepared(
                plan, model=worker.reranker, cache_store={}, label_ids=worker.label_ids, pad_fn=pad))
            packed, *padded = worker.reranker.calls
            self.assertEqual((packed[0], len(packed[2])), ('packed', 51))
            self.assertEqual([call[1] for call in padded], [32, 15, 3])
            self.assertTrue(all(call[1] * call[2] <= 12288 for call in padded))
            self.assertTrue(all(call[0] == 'padded' and not call[4] for call in padded))
            self.assertEqual(fallback_scores, ref)

    def test_load_default_unchanged_and_opt_in_quantize_before_compile_warmup_and_funnel(self):
        # 1. Default flags: exact baseline load path (no attn_implementation, no compile, no quant, no funnel).
        default_mod, _ = load_entrypoint()
        events = []

        class FakeLayer:
            def compile(self, **kwargs):
                events.append(('layer.compile', kwargs))

        class FakeModel:
            def __init__(self, tag):
                self.tag = tag
                self.model = types.SimpleNamespace(layers=[FakeLayer(), FakeLayer()])

            def to(self, _dev):
                return self

            def eval(self):
                return self

            def __call__(self, **kwargs):
                events.append(('warmup', self.tag, 'cu_seq_lens_q' in kwargs,
                               kwargs['input_ids'].shape))
                return types.SimpleNamespace(logits=MiniTensor([[[0.0, 0.0, 0.0]]], dtype='float', device='cuda'))

        class FakeTok:
            padding_side = 'right'
            pad_token_id = 0

            def encode(self, _text, add_special_tokens=False):
                return [1, 2]

            def convert_tokens_to_ids(self, label):
                return 1 if label == 'no' else 2

        class FakeEmbedder:
            tokenizer = None

            def to(self, **kwargs):
                return self

        def make_fakes(licences):
            fake_torch = fake_torch_module()
            fake_torch.int32 = 'int32'
            fake_torch.nn = types.SimpleNamespace(Linear=type('Linear', (), {}))
            fake_torch.set_float32_matmul_precision = lambda prec: events.append(('matmul', prec))
            fake_torch._dynamo = types.SimpleNamespace(
                config=types.SimpleNamespace(cache_size_limit=64, recompile_limit=64))
            fake_torch.cuda = types.SimpleNamespace(
                is_available=lambda: True, synchronize=lambda: events.append(('cuda.sync',)))
            card = types.SimpleNamespace(
                load=lambda path: types.SimpleNamespace(data=types.SimpleNamespace(license=licences[path])))
            auto_lm = types.SimpleNamespace(
                from_pretrained=lambda directory, **kwargs: (
                    events.append(('from_pretrained', directory, kwargs)) or FakeModel(directory)))
            auto_tok = types.SimpleNamespace(from_pretrained=lambda *a, **kw: FakeTok())
            def quantize(model, cfg, filter_fn):
                linear = fake_torch.nn.Linear()
                self.assertTrue(filter_fn(linear, 'model.layers.0.mlp.up_proj'))
                self.assertFalse(filter_fn(linear, 'lm_head'))
                self.assertFalse(filter_fn(object(), 'model.layers.0.input_layernorm'))
                events.append(('quantize_', model.tag, cfg))

            ao_quant = types.SimpleNamespace(
                Float8DynamicActivationFloat8WeightConfig=lambda **kw: ('fp8_cfg', kw),
                PerTensor=lambda: 'PerTensor',
                PerRow=lambda: (_ for _ in ()).throw(AssertionError('PerRow must NEVER be used for torchao FP8')),
                quantize_=quantize,
            )
            return {
                'torch': fake_torch,
                'huggingface_hub': types.SimpleNamespace(ModelCard=card),
                'sentence_transformers': types.SimpleNamespace(SentenceTransformer=lambda *a, **kw: FakeEmbedder()),
                'transformers': types.SimpleNamespace(AutoModelForCausalLM=auto_lm, AutoTokenizer=auto_tok),
                'torchao': types.ModuleType('torchao'),
                'torchao.quantization': ao_quant,
            }

        base_licences = {
            '/models/embedder/README.md': default_mod.EMBEDDER[2],
            '/models/reranker/README.md': default_mod.RERANKER_LICENSE,
        }
        w_default = object.__new__(default_mod.Inference)
        with patch.dict(sys.modules, make_fakes(base_licences)):
            default_mod.Inference.load(w_default)
        self.addCleanup(w_default.gpu_thread.shutdown, wait=True)
        self.addCleanup(w_default.cpu_thread.shutdown, wait=True)
        self.addCleanup(w_default.score_cpu_thread.shutdown, wait=True)
        self.addCleanup(w_default.classify_cpu_thread.shutdown, wait=True)
        self.addCleanup(w_default.mm_cpu_thread.shutdown, wait=True)
        fp_calls = [e for e in events if e[0] == 'from_pretrained']
        self.assertEqual(len(fp_calls), 1)
        self.assertNotIn('attn_implementation', fp_calls[0][2])
        self.assertFalse(any(e[0] in ('quantize_', 'layer.compile', 'warmup') for e in events))
        self.assertIsNone(w_default.funnel_reranker)
        self.assertIsNone(w_default._funnel_metrics)

        # 2. All opt-in flags: fa2 + fp8 + compile + funnel.
        events.clear()
        opt_mod, _ = load_entrypoint({
            'RERANKER_ATTN': 'fa2',
            'RERANKER_QUANT': 'fp8',
            'RERANKER_COMPILE': '1',
            'RERANKER_FUNNEL': 'Qwen/Qwen3-Reranker-0.6B:24:8',
        })
        opt_licences = {**base_licences, '/models/funnel_reranker/README.md': opt_mod.RERANKER_FUNNEL.license_id}
        w_opt = object.__new__(opt_mod.Inference)
        with patch.dict(sys.modules, make_fakes(opt_licences)):
            opt_mod.Inference.load(w_opt)
        self.addCleanup(w_opt.gpu_thread.shutdown, wait=True)
        self.addCleanup(w_opt.cpu_thread.shutdown, wait=True)
        self.addCleanup(w_opt.score_cpu_thread.shutdown, wait=True)
        self.addCleanup(w_opt.classify_cpu_thread.shutdown, wait=True)
        self.addCleanup(w_opt.mm_cpu_thread.shutdown, wait=True)

        # Quantize (PerTensor, NEVER PerRow) runs ONLY on primary 4B and strictly BEFORE layer.compile.
        q_idx = [i for i, e in enumerate(events) if e[0] == 'quantize_']
        c_idx = [i for i, e in enumerate(events) if e[0] == 'layer.compile']
        self.assertEqual(len(q_idx), 1)
        self.assertEqual(events[q_idx[0]], ('quantize_', '/models/reranker', ('fp8_cfg', {'granularity': 'PerTensor'})))
        self.assertLess(q_idx[0], c_idx[0])
        self.assertEqual(len(c_idx), 4)  # 2 layers on 4B + 2 layers on 0.6B
        self.assertTrue(all(events[i][1] == {'mode': 'default', 'dynamic': True} for i in c_idx))
        fp_opt = [e for e in events if e[0] == 'from_pretrained']
        self.assertEqual([e[1] for e in fp_opt], ['/models/reranker', '/models/funnel_reranker'])
        self.assertTrue(all(e[2]['attn_implementation'] == 'flash_attention_2' for e in fp_opt))
        warmups = [e for e in events if e[0] == 'warmup']
        self.assertEqual(len(warmups), 8)  # 4 buckets x 2 models (packed mode)
        self.assertTrue(all(w[2] for w in warmups))
        self.assertIsNotNone(w_opt.funnel_reranker)
        self.assertIsNotNone(w_opt._funnel_metrics)

        # 3. BF16 + RERANKER_COMPILE=1 (recommended H100 production mode): no torchao, mode='default', dynamic=True.
        events.clear()
        bf16_compile_mod, _ = load_entrypoint({'RERANKER_COMPILE': '1'})
        w_bf16 = object.__new__(bf16_compile_mod.Inference)
        with patch.dict(sys.modules, make_fakes(base_licences)):
            bf16_compile_mod.Inference.load(w_bf16)
        self.addCleanup(w_bf16.gpu_thread.shutdown, wait=True)
        self.addCleanup(w_bf16.cpu_thread.shutdown, wait=True)
        self.addCleanup(w_bf16.score_cpu_thread.shutdown, wait=True)
        self.addCleanup(w_bf16.classify_cpu_thread.shutdown, wait=True)
        self.addCleanup(w_bf16.mm_cpu_thread.shutdown, wait=True)
        self.assertEqual(bf16_compile_mod.RERANKER_QUANT, 'bf16')
        self.assertFalse(any(e[0] == 'quantize_' for e in events))
        bf16_compiles = [e for e in events if e[0] == 'layer.compile']
        self.assertEqual(bf16_compiles, [
            ('layer.compile', {'mode': 'default', 'dynamic': True}),
            ('layer.compile', {'mode': 'default', 'dynamic': True}),
        ])
        bf16_warmups = [e for e in events if e[0] == 'warmup']
        self.assertEqual(len(bf16_warmups), 4)  # 4 padded buckets under default sdpa
        self.assertTrue(all(not w[2] for w in bf16_warmups))

    async def test_neural_funnel_end_to_end_selection_tail_metrics_and_classify_bypass(self):
        import concurrent.futures

        fake_torch = fake_torch_module()
        fake_torch.int32 = 'int32'
        fake_torch.cuda = types.SimpleNamespace(
            get_device_properties=lambda _: types.SimpleNamespace(name='NVIDIA L40S', total_memory=48 * 2**30),
            max_memory_allocated=lambda _: 16 * 2**30,
            max_memory_reserved=lambda _: 18 * 2**30,
        )
        mod, _ = load_entrypoint({
            'RERANKER_ATTN': 'fa2',
            'RERANKER_FUNNEL': 'Qwen/Qwen3-Reranker-0.6B:4:2',
        })
        import rerank_funnel as funnel

        stage1_model = _CausalVarlenAttentionModel(bias_scale=0.8)
        stage2_model = _CausalVarlenAttentionModel(bias_scale=1.5)

        worker = object.__new__(mod.Inference)
        worker._gpu_worker_start_time = 1796450400.5
        worker._gpu_worker_started = mod.time.monotonic()
        worker.tokenizer = _SimpleCharTokenizer()
        worker.prefix = [11, 12, 13]
        worker.suffix = [14, 15]
        worker.label_ids = [1, 2]
        worker.reranker = stage2_model
        worker.funnel_tokenizer = _SimpleCharTokenizer()
        worker.funnel_prefix = [11, 12, 13]
        worker.funnel_suffix = [14, 15]
        worker.funnel_label_ids = [1, 2]
        worker.funnel_reranker = stage1_model
        worker._funnel_metrics = funnel.FunnelMetrics()
        worker._init_preprocess_worker()
        worker.gpu_thread = concurrent.futures.ThreadPoolExecutor(max_workers=1)
        worker.frontend = None
        self.addCleanup(worker.gpu_thread.shutdown, wait=True)
        self.addCleanup(worker.cpu_thread.shutdown, wait=True)
        self.addCleanup(worker.score_cpu_thread.shutdown, wait=True)
        self.addCleanup(worker.classify_cpu_thread.shutdown, wait=True)
        self.addCleanup(worker.mm_cpu_thread.shutdown, wait=True)

        with patch.dict(sys.modules, {'torch': fake_torch}):
            # 1. Small request (n=3 <= keep=4): bypasses 0.6B completely!
            small_docs = [
                'passage alpha ' + ('ocean current climate ' * 5),
                'passage beta ' + ('volcanic basalt crust ' * 6),
                'passage gamma ' + ('chlorophyll leaf light ' * 4),
            ]
            small_req = core.ScoreRequest(tuple(('q', d) for d in small_docs), 'judge', False, 'right')
            small_margins = finish_score(worker._score(small_req))
            self.assertEqual(len(small_margins), 3)
            self.assertEqual(len(stage1_model.calls), 0)
            self.assertEqual(len(stage2_model.calls), 1)
            self.assertEqual(worker._funnel_metrics.snapshot(),
                             {'requests': 0, 'bypassed': 1, 'kept_docs': 3, 'dropped_docs': 0})

            # 2. Large request (n=10 > keep=4, protect=2): 0.6B scores all 10, 4B scores ONLY kept subset!
            stage1_model.calls.clear()
            stage2_model.calls.clear()
            docs = [f'document-{i} ' + ('detailed neutral passage text ' * (i % 4 + 4)) for i in range(10)]
            big_req = core.ScoreRequest(tuple(('query topic', d) for d in docs), 'judge', False, 'right')
            merged = finish_score(worker._score(big_req))
            self.assertEqual(len(merged), 10)
            # Stage-1 scored all 10 docs; Stage-2 scored strictly fewer than 10 (between 4 and 6).
            stage1_seq_count = sum(len(c[2]) - 1 for c in stage1_model.calls if c[0] == 'packed')
            stage2_seq_count = sum(len(c[2]) - 1 for c in stage2_model.calls if c[0] == 'packed')
            self.assertEqual(stage1_seq_count, 10)
            self.assertTrue(4 <= stage2_seq_count <= 6, msg=stage2_seq_count)

            # Verify exact Stage-1 / Stage-2 equivalence against unfunneled runs.
            ref_w1 = object.__new__(mod.Inference)
            ref_w1.tokenizer, ref_w1.prefix, ref_w1.suffix, ref_w1.label_ids = (
                worker.tokenizer, worker.prefix, worker.suffix, worker.label_ids)
            ref_w1.reranker = _CausalVarlenAttentionModel(bias_scale=0.8)
            ref_stage1 = finish_score(ref_w1._score(big_req))
            kept, dropped = funnel.select_funnel_candidates(ref_stage1, 4, 2)
            self.assertEqual(len(kept), stage2_seq_count)
            self.assertIn(0, kept)
            self.assertIn(1, kept)

            ref_w2 = object.__new__(mod.Inference)
            ref_w2.tokenizer, ref_w2.prefix, ref_w2.suffix, ref_w2.label_ids = (
                worker.tokenizer, worker.prefix, worker.suffix, worker.label_ids)
            ref_w2.reranker = _CausalVarlenAttentionModel(bias_scale=1.5)
            ref_kept_4b = finish_score(ref_w2._score(
                core.ScoreRequest(tuple(('query topic', docs[i]) for i in kept), 'judge', False, 'right')))
            for idx, expected_m in zip(kept, ref_kept_4b):
                self.assertAlmostEqual(merged[idx], expected_m, places=10)
            min_kept = min(ref_kept_4b)
            for idx in dropped:
                self.assertLessEqual(merged[idx], min_kept - 1.0)
            for a in dropped:
                for b in dropped:
                    if ref_stage1[a] > ref_stage1[b]:
                        self.assertGreater(merged[a], merged[b])

            # 3. /v1/classify (elastic != None) with n=10 > keep=4 MUST NEVER invoke the funnel!
            stage1_model.calls.clear()
            cls_req = core.ScoreRequest(
                tuple(('article body', f'alert-{i}') for i in range(10)),
                core.CLASSIFY_INSTRUCTION, True, 'right', elastic='query')
            cls_margins = finish_score(worker._score(cls_req))
            self.assertEqual(len(cls_margins), 10)
            self.assertEqual(len(stage1_model.calls), 0)

            # 4. Overlong dropped doc with truncate=False returns None (HTTP 400 input_too_long).
            with patch.object(mod, 'RERANKER_MAX_TOKENS', 25):
                self.assertIsNone(finish_score(worker._score(big_req)))

            # 5. /metrics exports valid Prometheus counters for kept & dropped docs.
            metrics_text = await worker.metrics()
            self.addCleanup(worker.frontend.close)
            for line in metrics_text.splitlines():
                self.assertRegex(line, MetricsTest.LINE)
            self.assertIn(f'reranker_funnel_requests_total 1\n', metrics_text)
            self.assertIn(f'reranker_funnel_bypassed_total 1\n', metrics_text)
            self.assertIn(f'reranker_funnel_kept_docs_total {3 + len(kept)}\n', metrics_text)
            self.assertIn(f'reranker_funnel_dropped_docs_total {len(dropped)}\n', metrics_text)
            self.assertIn('gpu_device_info{name="NVIDIA L40S"} 1\n', metrics_text)
            self.assertIn(f'gpu_vram_peak_reserved_bytes {18 * 2**30}\n', metrics_text)

    def test_vlm_post_fallback_clears_rope_deltas_and_extends_seed_cache_with_4d_position_ids(self):
        """Regression test (P1-1): _mm_score_standard must not poison subsequent VLM prefix-cache RoPE."""
        fake_torch = fake_torch_module()
        mod, _ = load_entrypoint({'MM_RERANKER_MODEL': 'Qwen/Qwen3-VL-Reranker-2B', 'MM_PREFIX_CACHE': '1'})
        image_pad = 9001

        class Img:
            def __init__(self, tag, source_hw=(64, 64)):
                self.height, self.width = core.smart_resize(*source_hw)
                self.pixel_tag = tag
                self.closed = False

            def close(self):
                self.closed = True

        class VlmTokenizer:
            padding_side = 'left'

            def encode(self, text, add_special_tokens=False):
                return [ord(c) + 10 for c in text]

            def convert_tokens_to_ids(self, tok):
                return image_pad if tok == '<|image_pad|>' else None

        class VlmProcessor:
            def __init__(self):
                self.tokenizer = VlmTokenizer()

            def apply_chat_template(self, messages, tokenize=False, add_generation_prompt=True):
                parts = []
                for item in messages[1]['content']:
                    parts.append('<IMG>' if item['type'] == 'image' else item['text'])
                return 'SYS|' + ''.join(parts) + '|END'

            def __call__(self, text, images=None, padding=True, do_resize=False, return_tensors='pt'):
                rows, types_rows, grids = [], [], []
                img_idx = 0
                for prompt in text:
                    ids, tts = [], []
                    i = 0
                    while i < len(prompt):
                        if prompt.startswith('<IMG>', i):
                            image = images[img_idx]
                            height, width = image.height // core.MM_GRID, image.width // core.MM_GRID
                            ids.extend([image_pad] * (height * width))
                            tts.extend([1] * (height * width))
                            grids.append([1, height, width])
                            img_idx += 1
                            i += 5
                        else:
                            ids.append(ord(prompt[i]) + 10)
                            tts.append(0)
                            i += 1
                    rows.append(ids)
                    types_rows.append(tts)
                width = max(len(r) for r in rows)
                padded_ids = [[0] * (width - len(r)) + r for r in rows]
                padded_mask = [[0] * (width - len(r)) + [1] * len(r) for r in rows]
                padded_types = [[0] * (width - len(t)) + t for t in types_rows]
                out = {
                    'input_ids': MiniTensor(padded_ids, dtype='long', device='cpu'),
                    'attention_mask': MiniTensor(padded_mask, dtype='long', device='cpu'),
                    'mm_token_type_ids': MiniTensor(padded_types, dtype='long', device='cpu'),
                }
                if images:
                    out['pixel_values'] = MiniTensor([img.pixel_tag for img in images], dtype='float', device='cpu')
                    out['image_grid_thw'] = MiniTensor(grids, dtype='long', device='cpu')
                return out

        class StrictRopeQwen3VLInner:
            def __init__(self):
                self.rope_deltas = None

            def get_rope_index(self, input_ids, image_grid_thw=None, attention_mask=None, mm_token_type_ids=None):
                id_rows = input_ids.tolist()
                mask_rows = attention_mask.tolist()
                t_rows, h_rows, w_rows = [], [], []
                grids = iter(image_grid_thw.tolist())
                for ids, mask in zip(id_rows, mask_rows):
                    tr, hr, wr = [], [], []
                    pos, img_seen = 0, 0
                    for tok, m in zip(ids, mask):
                        if not m:
                            tr.append(1); hr.append(1); wr.append(1)
                        elif tok == image_pad:
                            if img_seen == 0:
                                _, height, width = next(grids)
                            tr.append(pos); hr.append(pos + (img_seen // width)); wr.append(pos + (img_seen % width))
                            img_seen += 1
                            if img_seen == height * width:
                                pos += max(height, width)
                                img_seen = 0
                        else:
                            tr.append(pos); hr.append(pos); wr.append(pos)
                            pos += 1
                    t_rows.append(tr); h_rows.append(hr); w_rows.append(wr)
                return MiniTensor([t_rows, h_rows, w_rows], dtype='long', device='cuda'), None

        class StrictRopeQwen3VL:
            """Reproduces Qwen3-VL rope_deltas caching: stale deltas corrupt 2D position_ids or raise."""

            def __init__(self):
                self.config = types.SimpleNamespace(image_token_id=image_pad)
                self.model = StrictRopeQwen3VLInner()
                self.calls = []
                self.fail_on_past = False

            def __call__(self, *, input_ids, attention_mask=None, position_ids=None, past_key_values=None,
                         pixel_values=None, image_grid_thw=None, mm_token_type_ids=None,
                         use_cache=False, logits_to_keep=1):
                id_rows = input_ids.tolist()
                bs, seq_len = len(id_rows), len(id_rows[0])
                self.calls.append({
                    'bs': bs, 'seq_len': seq_len, 'has_past': past_key_values is not None,
                    'use_cache': use_cache, 'pos_shape': position_ids.shape if position_ids is not None else None,
                    'rope_deltas_at_entry': self.model.rope_deltas,
                })
                if self.fail_on_past and past_key_values is not None:
                    self.model.rope_deltas = [[-240]] * bs
                    raise RuntimeError('simulated vlm prefix cache failure')
                mask_rows = [[1] * seq_len for _ in range(bs)] if attention_mask is None else attention_mask.tolist()
                suffix_masks = [row[-seq_len:] for row in mask_rows]

                if position_ids is None:
                    # Standard forward caches rope_deltas of shape (bs, 1) with image compression shift -240.
                    self.model.rope_deltas = [[-240] for _ in range(bs)]
                    if image_grid_thw is not None:
                        vis_pos, _ = self.model.get_rope_index(
                            input_ids, image_grid_thw=image_grid_thw, attention_mask=attention_mask,
                            mm_token_type_ids=mm_token_type_ids)
                        vis_pos_list = vis_pos.tolist()
                    else:
                        txt = []
                        for row in suffix_masks:
                            p, acc = [], 0
                            for m in row:
                                p.append(acc if m else 1)
                                acc += m
                            txt.append(p)
                        vis_pos_list = [txt, txt, txt]
                elif position_ids.ndim == 3 and position_ids.shape[0] == 4:
                    # Explicit 4-channel (4, B, S) M-RoPE bypasses rope_deltas completely.
                    vis_pos_list = position_ids[1:].tolist()
                elif position_ids.ndim == 2:
                    # Mirrors Qwen3-VL bug: 2D position_ids adds stale self.model.rope_deltas!
                    p2 = position_ids.tolist()
                    if self.model.rope_deltas is not None:
                        if len(self.model.rope_deltas) != bs:
                            raise RuntimeError(f'rope_deltas shape mismatch: {len(self.model.rope_deltas)} vs {bs}')
                        p2 = [[v + self.model.rope_deltas[b][0] for v in p2[b]] for b in range(bs)]
                    vis_pos_list = [p2, p2, p2]
                else:
                    raise ValueError('unexpected position_ids shape')

                pix_iter = iter(pixel_values.tolist() if pixel_values is not None else [])
                grids = iter(image_grid_thw.tolist() if image_grid_thw is not None else [])
                k_data = []
                for b in range(bs):
                    row_kv = []
                    cur_pix, img_left = None, 0
                    for s in range(seq_len):
                        if not suffix_masks[b][s]:
                            row_kv.append([0.0, 0.0, 0.0, 0.0])
                            continue
                        tok = id_rows[b][s]
                        if tok == image_pad:
                            if img_left == 0:
                                cur_pix = next(pix_iter)
                                _, height, width = next(grids)
                                img_left = height * width
                            val = cur_pix * 100.0
                            img_left -= 1
                        else:
                            val = float(tok)
                        t, h, w = vis_pos_list[0][b][s], vis_pos_list[1][b][s], vis_pos_list[2][b][s]
                        row_kv.append([val, float(t), float(h), float(w)])
                    k_data.append([row_kv])
                k_tensor = MiniTensor(k_data, dtype='float', device='cuda')
                if past_key_values is None:
                    cache = FakeDynamicCache([FakeDynamicLayer(k_tensor, k_tensor)]) if use_cache else None
                    full_kv = k_data
                else:
                    cache = past_key_values
                    merged_k, _ = cache.layers[0].update(k_tensor, k_tensor)
                    full_kv = merged_k.tolist()

                rows = []
                for b in range(bs):
                    yes_v, no_v = 0.0, 0.0
                    for val, t, h, w in full_kv[b][0]:
                        if val != 0.0:
                            yes_v += val * (0.01 + 0.001 * t + 0.0007 * h + 0.0003 * w)
                            no_v += val * 0.004
                    vocab = [0.0] * (core.MM_YES_TOKEN_ID + 1)
                    vocab[core.MM_YES_TOKEN_ID] = yes_v
                    vocab[core.MM_NO_TOKEN_ID] = no_v
                    rows.append([vocab])
                return types.SimpleNamespace(logits=MiniTensor(rows, dtype='float', device='cuda'),
                                             past_key_values=cache)

        inference = object.__new__(mod.Inference)
        inference.mm_processor = VlmProcessor()
        inference.mm_reranker = StrictRopeQwen3VL()

        with patch.dict(sys.modules, {'torch': fake_torch}):
            # 1. Warm the static prefix cache.
            req1 = core.MultimodalScoreRequest('storm surge', 'judge photos', (('cap 1', Img(2.0)), ('cap 2', Img(5.0))))
            finish_score(inference._mm_score(req1))
            self.assertEqual(len(inference._mm_static_prefix_caches), 1)

            # 2. Trigger fallback to _mm_score_standard (batch_size=3): rope_deltas MUST be cleared afterward!
            inference.mm_reranker.fail_on_past = True
            req2 = core.MultimodalScoreRequest(
                'coastal fog', 'judge photos', (('c1', Img(1.0)), ('c2', Img(3.0)), ('c3', None)))
            finish_score(inference._mm_score(req2))
            self.assertIsNone(inference.mm_reranker.model.rope_deltas)
            fallback = inference.mm_reranker.calls[-1]
            self.assertFalse(fallback['use_cache'])
            self.assertIsNone(fallback['rope_deltas_at_entry'])

            # 3. Compute exact uncached use_cache=False reference for req3.
            inference.mm_reranker.fail_on_past = False
            strip = Img(4.25, (2, 100000))
            self.assertEqual((strip.height, strip.width), (32, 8192))
            docs3 = (('lighthouse photo', strip), ('longer dock caption', Img(8.5)))
            req3_ref = core.MultimodalScoreRequest('harbour sunset', 'judge photos', docs3)
            raw_prompts = [inference.mm_processor.apply_chat_template(
                core.mm_messages(req3_ref.instruction, req3_ref.query, t, img is not None),
                tokenize=False, add_generation_prompt=True) for t, img in docs3]
            raw_feats = dict(inference.mm_processor(text=raw_prompts, images=[d[1] for d in docs3],
                                                    padding=True, do_resize=False, return_tensors='pt'))
            ref3 = inference._mm_score_standard(raw_feats, len(docs3))
            self.assertIsNone(inference.mm_reranker.model.rope_deltas)

            # 4. Also poison rope_deltas explicitly to prove _build_prefix_cache_from_ids clears it on entry
            #    AND passes 4D (4, 1, delta_len) position_ids when extending seed_cache!
            inference.mm_reranker.model.rope_deltas = [[-240], [-240], [-240]]
            inference.mm_reranker.calls.clear()
            got3 = finish_score(inference._mm_score(core.MultimodalScoreRequest(
                'harbour sunset', 'judge photos',
                (('lighthouse photo', Img(4.25, (2, 100000))), ('longer dock caption', Img(8.5))))))
            self.assertEqual(len(inference.mm_reranker.calls), 2)  # query delta + suffix batch (static hit!)
            delta_call = inference.mm_reranker.calls[0]
            self.assertTrue(delta_call['has_past'])
            self.assertIsNone(delta_call['rope_deltas_at_entry'])
            self.assertEqual(delta_call['pos_shape'][:2], (4, 1))
            self.assertEqual(got3, ref3)

    def test_vlm_prefix_cache_is_opt_in_off_by_default_while_text_4b_prefix_cache_stays_on(self):
        """VLM prefix cache defaults off (MM_PREFIX_CACHE=0/off) for zero jitter; text-4B stays cached."""
        fake_torch = fake_torch_module()
        default_mod, rec = load_entrypoint({'MM_RERANKER_MODEL': 'Qwen/Qwen3-VL-Reranker-2B'})
        self.assertFalse(default_mod.MM_PREFIX_CACHE_ENABLED)
        self.assertEqual(default_mod.MM_PREFIX_CACHE, '0')
        (gpu_cls,) = rec['cls']
        (gateway,) = rec['function']
        self.assertEqual(gpu_cls['image'].env_vars['MM_PREFIX_CACHE'], '0')
        self.assertEqual(gateway['image'].env_vars['MM_PREFIX_CACHE'], '0')

        for raw, expected in (('0', False), ('off', False), ('FALSE', False), ('1', True), ('on', True), ('true', True)):
            mod, _ = load_entrypoint({'MM_PREFIX_CACHE': raw})
            self.assertEqual(mod.MM_PREFIX_CACHE_ENABLED, expected, msg=raw)
        with self.assertRaises(ValueError):
            load_entrypoint({'MM_PREFIX_CACHE': 'maybe'})

        # With default MM_PREFIX_CACHE=0, _mm_score runs direct use_cache=False (no prefix-KV calls)
        # and clears rope_deltas, while text-4B _score still uses prefix KV!
        mm_calls = []

        class MmProc:
            tokenizer = None

            def apply_chat_template(self, messages, tokenize=False, add_generation_prompt=True):
                return 'SYS<Query>:q<Doc>:' + str(len(messages[1]['content']))

            def __call__(self, text, images=None, padding=True, do_resize=False, return_tensors='pt'):
                return {
                    'input_ids': MiniTensor([[10, 20, 30, 40 + i] for i in range(len(text))], dtype='long', device='cpu'),
                    'attention_mask': MiniTensor([[1, 1, 1, 1] for _ in text], dtype='long', device='cpu'),
                }

        class MmModel:
            def __init__(self):
                self.model = types.SimpleNamespace(rope_deltas=None)

            def __call__(self, **kwargs):
                mm_calls.append((kwargs.get('use_cache'), kwargs.get('past_key_values') is not None))
                self.model.rope_deltas = [[-240]] * len(kwargs['input_ids'].tolist())
                bs = len(kwargs['input_ids'].tolist())
                vocab = [0.0] * (core.MM_YES_TOKEN_ID + 1)
                vocab[core.MM_NO_TOKEN_ID] = 1.0
                vocab[core.MM_YES_TOKEN_ID] = 3.0
                return types.SimpleNamespace(logits=MiniTensor([[vocab] for _ in range(bs)], dtype='float', device='cuda'))

        worker = object.__new__(default_mod.Inference)
        worker.mm_processor = MmProc()
        worker.mm_reranker = MmModel()
        worker.tokenizer = _SimpleCharTokenizer()
        worker.prefix = [11, 12, 13]
        worker.suffix = [14, 15]
        worker.label_ids = [1, 2]
        worker.reranker = _CausalVarlenAttentionModel()

        with patch.dict(sys.modules, {'torch': fake_torch}):
            mm_req = core.MultimodalScoreRequest('harbour', 'judge', (('doc a', None), ('doc b', None)))
            mm_margins = finish_score(worker._mm_score(mm_req))
            self.assertEqual(mm_margins, [2.0, 2.0])
            self.assertEqual(mm_calls, [(False, False)])
            self.assertIsNone(worker.mm_reranker.model.rope_deltas)

            # Text-4B prefix cache remains ENABLED by default!
            txt_req = core.ScoreRequest((('harbour', 'doc a'), ('harbour', 'doc b longer')), 'judge', False, 'right')
            finish_score(worker._score(txt_req))
            self.assertTrue(any(call[3] for call in worker.reranker.calls))



class EmbedderCompileTest(unittest.TestCase):
    """EMBEDDER_COMPILE: opt-in torch.compile for EmbeddingGemma 2 plus a persistent Inductor cache."""

    @classmethod
    def setUpClass(cls):
        with patch.dict(os.environ, clear=True):
            cls.mod, cls.recorded = load_entrypoint()

    @staticmethod
    def fake_compile_torch(events):
        fake_torch = types.ModuleType('torch')
        fake_torch._dynamo = types.SimpleNamespace(
            config=types.SimpleNamespace(cache_size_limit=64, recompile_limit=64))

        def compile_fn(target, **kwargs):
            events.append(('torch.compile', target, kwargs))
            return ('compiled', target)

        fake_torch.compile = compile_fn
        return fake_torch

    def test_mode_parsing_accepts_aliases_and_falls_back_to_off(self):
        parse = self.mod._embedder_compile_mode
        for raw, expected in (
            ('0', 'off'), ('off', 'off'), (' OFF ', 'off'), ('', 'off'), (None, 'off'),
            ('regional', 'regional'), ('Regional', 'regional'),
            ('1', 'full'), ('full', 'full'), ('FULL', 'full'),
        ):
            with self.subTest(raw=raw):
                self.assertEqual(parse(raw), expected)
        for raw in ('2', 'max-autotune', 'layers', 'yes please'):
            with self.subTest(raw=raw), patch('sys.stderr'):
                self.assertEqual(parse(raw), 'off')
        with patch.dict(os.environ, clear=True), patch('sys.stderr'):
            invalid, recorded = load_entrypoint({'EMBEDDER_COMPILE': 'bogus'})
        self.assertEqual(invalid.EMBEDDER_COMPILE, 'off')
        self.assertFalse(invalid.EMBEDDER_COMPILE_ENABLED)
        self.assertEqual(recorded['volume'], [])

    def test_default_off_leaves_the_deployment_unchanged(self):
        mod, recorded = self.mod, self.recorded
        self.assertEqual(mod.EMBEDDER_COMPILE, 'off')
        self.assertFalse(mod.EMBEDDER_COMPILE_ENABLED)
        self.assertIsNone(mod.EMBEDDER_COMPILE_CACHE_VOLUME)
        self.assertIsNone(mod.inductor_cache_volume)
        self.assertEqual(mod.EMBEDDER, ('google/embeddinggemma-2', '914f7f89142e33e77833254d9c9b90c3cef7303b',
                                        'apache-2.0'))
        self.assertEqual(mod.RERANKER_COMPILE, '0')
        self.assertEqual(recorded['volume'], [])
        self.assertNotIn('EMBEDDER_COMPILE', mod.DEPLOY_ENV)
        self.assertNotIn('EMBEDDER_COMPILE_CACHE_VOLUME', mod.DEPLOY_ENV)
        (gpu_cls,) = recorded['cls']
        self.assertNotIn('volumes', gpu_cls)
        self.assertNotIn('startup_timeout', gpu_cls)
        self.assertEqual(gpu_cls['timeout'], 90)
        self.assertFalse(any(key.startswith(('TORCHINDUCTOR_', 'TRITON_')) for key in gpu_cls['image'].env_vars))
        # The cache volume setting alone never mounts anything while compile is off.
        with patch.dict(os.environ, clear=True):
            mod_vol, rec_vol = load_entrypoint({'EMBEDDER_COMPILE_CACHE_VOLUME': 'custom-cache'})
        self.assertIsNone(mod_vol.EMBEDDER_COMPILE_CACHE_VOLUME)
        self.assertEqual(rec_vol['volume'], [])
        self.assertNotIn('volumes', rec_vol['cls'][0])

        # The enter hook never compiles or warms up the embedder by default.
        worker = object.__new__(mod.Inference)
        with patch.object(mod, 'compile_embedder', side_effect=AssertionError('compiled by default')), \
                patch.object(mod.Inference, '_warmup_embedder', side_effect=AssertionError('warmed by default')):
            self._run_load(mod, worker)

    def _run_load(self, mod, worker):
        class FakeTok:
            padding_side = 'right'
            pad_token_id = 0

            def encode(self, _text, add_special_tokens=False):
                return [1, 2]

            def convert_tokens_to_ids(self, label):
                return 1 if label == 'no' else 2

        class FakeModel:
            def to(self, *_args, **_kwargs):
                return self

            def eval(self):
                return self

        embedder = FakeModel()
        embedder.tokenizer = None
        fake_torch = fake_torch_module()
        fake_torch.set_float32_matmul_precision = lambda precision: None
        licences = {'/models/embedder/README.md': mod.EMBEDDER[2],
                    '/models/reranker/README.md': mod.RERANKER_LICENSE}
        card = types.SimpleNamespace(
            load=lambda path: types.SimpleNamespace(data=types.SimpleNamespace(license=licences[path])))
        fakes = {
            'torch': fake_torch,
            'huggingface_hub': types.SimpleNamespace(ModelCard=card),
            'sentence_transformers': types.SimpleNamespace(SentenceTransformer=lambda *a, **kw: embedder),
            'transformers': types.SimpleNamespace(
                AutoModelForCausalLM=types.SimpleNamespace(from_pretrained=lambda *a, **kw: FakeModel()),
                AutoTokenizer=types.SimpleNamespace(from_pretrained=lambda *a, **kw: FakeTok())),
        }
        with patch.dict(sys.modules, fakes):
            mod.Inference.load(worker)
        for name in ('gpu_thread', 'cpu_thread', 'score_cpu_thread', 'classify_cpu_thread', 'mm_cpu_thread'):
            pool = getattr(worker, name, None)
            if pool is not None:
                self.addCleanup(pool.shutdown, wait=True)
        return embedder

    def test_opt_in_load_compiles_then_warms_up_after_workers_exist(self):
        with patch.dict(os.environ, clear=True):
            mod, _ = load_entrypoint({'EMBEDDER_COMPILE': 'regional', 'EMBEDDER_COMPILE_CACHE_VOLUME': 'off'})
        events = []
        worker = object.__new__(mod.Inference)

        def warmup(inner_self):
            self.assertTrue(hasattr(inner_self, 'gpu_thread'))
            self.assertTrue(hasattr(inner_self, 'preprocess_lock'))
            events.append('warmup')

        with patch.object(mod, 'compile_embedder', side_effect=lambda emb, mode: events.append(('compile', mode))), \
                patch.object(mod.Inference, '_warmup_embedder', warmup):
            embedder = self._run_load(mod, worker)
        self.assertIs(worker.embedder, embedder)
        self.assertEqual(events, [('compile', 'regional'), 'warmup'])

    def test_regional_helper_compiles_only_language_model_blocks(self):
        events = []

        class Block:
            def __init__(self, name):
                self.name = name

            def compile(self, **kwargs):
                events.append((self.name, kwargs))

        text_layers = [Block('text0'), Block('text1'), Block('text2')]
        vision_layers = [Block('vision0'), Block('vision1'), Block('vision2'), Block('vision3')]
        embedder = types.SimpleNamespace(named_modules=lambda: iter([
            ('', object()),
            ('0.auto_model.model.vision_tower.encoder.layers', vision_layers),
            ('0.auto_model.model.language_model.layers', text_layers),
            ('0.auto_model.model.language_model.layers.0', text_layers[0]),
        ]))
        fake_torch = self.fake_compile_torch(events)
        with patch.dict(sys.modules, {'torch': fake_torch}):
            self.assertEqual(self.mod.compile_embedder_regional(embedder), 3)
        self.assertEqual(events, [(f'text{i}', {'mode': 'default', 'dynamic': True}) for i in range(3)])
        self.assertEqual(fake_torch._dynamo.config.recompile_limit, 8)

        # Without a language_model, the largest non-vision/audio `layers` list is used; blocks without
        # an in-place `compile` are replaced by torch.compile(...).
        events.clear()
        plain = [object(), object()]
        fallback = types.SimpleNamespace(named_modules=lambda: iter([
            ('0.auto_model.audio_tower.layers', [object()] * 5),
            ('0.auto_model.layers', plain),
        ]))
        with patch.dict(sys.modules, {'torch': self.fake_compile_torch(events)}):
            self.assertEqual(self.mod.compile_embedder_regional(fallback), 2)
        self.assertTrue(all(item[0] == 'compiled' for item in plain))
        self.assertEqual([kwargs for _, _, kwargs in events], [{'mode': 'default', 'dynamic': True}] * 2)

        # Nothing to compile is a no-op, never an error.
        self.assertEqual(self.mod.compile_embedder_regional(object()), 0)
        self.assertEqual(self.mod.compile_embedder_regional(types.SimpleNamespace(named_modules=lambda: iter([]))), 0)

    def test_full_helper_compiles_forward_in_place(self):
        calls = []
        embedder = types.SimpleNamespace(compile=lambda **kwargs: calls.append(kwargs))
        self.assertIs(self.mod.compile_embedder_full(embedder), embedder)
        self.assertEqual(calls, [{'mode': 'default', 'dynamic': True}])

        events = []

        def forward(features):
            return features

        legacy = types.SimpleNamespace(forward=forward)
        with patch.dict(sys.modules, {'torch': self.fake_compile_torch(events)}):
            self.mod.compile_embedder_full(legacy)
        self.assertEqual(legacy.forward, ('compiled', forward))
        self.assertEqual(events, [('torch.compile', forward, {'mode': 'default', 'dynamic': True})])

        with patch.object(self.mod, 'compile_embedder_full') as full, \
                patch.object(self.mod, 'compile_embedder_regional', return_value=4) as regional:
            self.assertEqual(self.mod.compile_embedder(embedder, 'off'), 0)
            self.assertEqual(self.mod.compile_embedder(embedder, 'regional'), 4)
            self.assertEqual(self.mod.compile_embedder(embedder, 'full'), 1)
        regional.assert_called_once_with(embedder)
        full.assert_called_once_with(embedder)

    def test_inductor_cache_environment_and_volume_name(self):
        import tempfile

        with tempfile.TemporaryDirectory() as tmp:
            environ = {'UNRELATED': 'kept'}
            settings = self.mod._configure_inductor_cache(environ, tmp)
            self.assertEqual(settings, {
                'TORCHINDUCTOR_CACHE_DIR': tmp,
                'TORCHINDUCTOR_FX_GRAPH_CACHE': '1',
                'TORCHINDUCTOR_AUTOGRAD_CACHE': '1',
                'TRITON_CACHE_DIR': f'{tmp}/triton',
            })
            self.assertEqual(environ, {'UNRELATED': 'kept', **settings})
            self.assertTrue(pathlib.Path(tmp, 'triton').is_dir())
        environ = {}
        self.assertEqual(self.mod._configure_inductor_cache(environ, ''), {})
        self.assertEqual(environ, {})

        name = self.mod._inductor_cache_volume_name
        self.assertIsNone(name(None, 'off'))
        self.assertIsNone(name('my-cache', 'off'))
        self.assertEqual(name(None, 'regional'), 'quivr-inference-inductor-cache')
        self.assertEqual(name(' my-cache ', 'full'), 'my-cache')
        for disabled in ('', 'off', '0', 'OFF'):
            self.assertIsNone(name(disabled, 'full'))
        with self.assertRaises(ValueError):
            name('bad/name', 'full')

    def test_opt_in_mounts_cache_volume_and_raises_startup_timeout(self):
        for mode, expected in (('regional', 'regional'), ('1', 'full'), ('full', 'full')):
            with self.subTest(mode=mode), patch.dict(os.environ, clear=True):
                mod, recorded = load_entrypoint({'EMBEDDER_COMPILE': mode})
                self.assertEqual(mod.EMBEDDER_COMPILE, expected)
                (volume,) = recorded['volume']
                self.assertEqual((volume.name, volume.options),
                                 ('quivr-inference-inductor-cache', {'create_if_missing': True}))
                self.assertIs(mod.inductor_cache_volume, volume)
                (gpu_cls,) = recorded['cls']
                self.assertEqual(gpu_cls['volumes'], {'/cache/inductor': volume})
                self.assertEqual(gpu_cls['startup_timeout'], 600)
                self.assertEqual(gpu_cls['timeout'], 90)
                self.assertEqual((gpu_cls['gpu'], gpu_cls['max_containers']), ('H100', 1))
                env = gpu_cls['image'].env_vars
                self.assertEqual(env['TORCHINDUCTOR_CACHE_DIR'], '/cache/inductor')
                self.assertEqual(env['TORCHINDUCTOR_FX_GRAPH_CACHE'], '1')
                self.assertEqual(env['TORCHINDUCTOR_AUTOGRAD_CACHE'], '1')
                self.assertEqual(env['EMBEDDER_COMPILE'], expected)
                self.assertEqual(mod.EMBEDDER[0], 'google/embeddinggemma-2')
                self.assertEqual(mod.RERANKER_COMPILE, '0')
        with patch.dict(os.environ, clear=True):
            mod, recorded = load_entrypoint({'EMBEDDER_COMPILE': 'regional', 'EMBEDDER_COMPILE_CACHE_VOLUME': 'off'})
        self.assertEqual(recorded['volume'], [])
        self.assertNotIn('volumes', recorded['cls'][0])
        self.assertEqual(recorded['cls'][0]['startup_timeout'], 600)
        self.assertEqual(mod.DEPLOY_ENV['EMBEDDER_COMPILE_CACHE_VOLUME'], 'off')

    def test_warmup_runs_q1_and_b8_through_the_live_path_and_commits_the_cache(self):
        mod = self.mod
        calls = []
        worker = object.__new__(mod.Inference)
        worker._run_slice = lambda kind, key, payloads: calls.append((kind, key, len(payloads))) or [b''] * len(payloads)
        volume = types.SimpleNamespace(commits=0)

        def commit():
            volume.commits += 1

        volume.commit = commit
        fake_torch = types.ModuleType('torch')
        with patch.dict(sys.modules, {'torch': fake_torch}), patch.object(mod, 'inductor_cache_volume', volume), \
                patch('sys.stderr'):
            worker._warmup_embedder()
        self.assertEqual(calls, [('embed', ('text',), 1), ('embed', ('text',), 8)])
        self.assertEqual(volume.commits, 1)

        # A failed commit is logged, never fatal; no volume means no commit.
        def broken():
            raise OSError('volume unavailable')

        volume.commit = broken
        with patch.dict(sys.modules, {'torch': fake_torch}), patch.object(mod, 'inductor_cache_volume', volume), \
                patch('sys.stderr'):
            worker._warmup_embedder()
        with patch.dict(sys.modules, {'torch': fake_torch}), patch.object(mod, 'inductor_cache_volume', None), \
                patch('sys.stderr'):
            worker._warmup_embedder()

        worker._run_slice = lambda kind, key, payloads: []
        with patch.dict(sys.modules, {'torch': fake_torch}), self.assertRaises(RuntimeError), patch('sys.stderr'):
            worker._warmup_embedder()


if __name__ == '__main__':
    unittest.main()
