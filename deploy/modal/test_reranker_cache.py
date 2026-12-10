"""Unit tests for deploy/modal/reranker.py zero-deepcopy KV prefix cache and pinned H2D transfers."""
import contextlib
import importlib.util
import pathlib
import sys
import types
import unittest
from unittest.mock import patch

MODAL_DIR = pathlib.Path(__file__).resolve().parent
RERANKER_PATH = MODAL_DIR / 'reranker.py'
RERANKER_API_PATH = MODAL_DIR / 'reranker_api.py'


def _load_reranker_api():
    spec = importlib.util.spec_from_file_location('reranker_api', RERANKER_API_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _load_reranker():
    class FakeImage:
        def __getattr__(self, _name):
            return lambda *args, **kwargs: self

    class FakeApp:
        def __init__(self, name):
            self.name = name

        def cls(self, **kwargs):
            return lambda target: target

        def function(self, **kwargs):
            return lambda target: target

    fake_modal = types.ModuleType('modal')
    fake_modal.App = FakeApp
    fake_modal.Image = types.SimpleNamespace(debian_slim=lambda **kwargs: FakeImage())
    fake_modal.Secret = types.SimpleNamespace(from_name=lambda *args, **kwargs: ('secret', args, kwargs))
    fake_modal.enter = lambda **kwargs: (lambda fn: fn)
    fake_modal.method = lambda **kwargs: (lambda fn: fn)
    fake_modal.concurrent = lambda **kwargs: (lambda fn: fn)
    fake_modal.asgi_app = lambda **kwargs: (lambda fn: fn)

    spec = importlib.util.spec_from_file_location('reranker_unit_test', RERANKER_PATH)
    module = importlib.util.module_from_spec(spec)
    with patch.dict(sys.modules, {'modal': fake_modal}):
        spec.loader.exec_module(module)
    return module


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
    """Minimal multi-dim tensor for GPU-free prefix-cache & H2D tests; forbids deepcopy and contiguous."""

    def __init__(self, data, *, dtype='long', device='cpu', pinned=False, is_stride0_view=False,
                 fail_pin=False, transfer_log=None):
        self.data = data
        self.dtype = dtype
        self.device = types.SimpleNamespace(type=device if isinstance(device, str) else device.type)
        self._pinned = pinned
        self.is_stride0_view = is_stride0_view
        self._fail_pin = fail_pin
        self.transfer_log = transfer_log if transfer_log is not None else []
        self.pin_calls = 0

    def __deepcopy__(self, memo):
        raise AssertionError('copy.deepcopy must never be called on prefix-cache tensors')

    def contiguous(self):
        raise AssertionError('.contiguous() must never be called on stride-0 prefix-cache views')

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
        self.transfer_log.append(('pin_memory', self.device.type))
        if self.device.type != 'cpu':
            raise RuntimeError('cannot pin non-CPU tensor')
        if self._fail_pin:
            raise RuntimeError('simulated pin_memory failure')
        return MiniTensor(self.tolist(), dtype=self.dtype, device=self.device.type,
                          pinned=True, transfer_log=self.transfer_log)

    def to(self, device_or_dtype, dtype=None, non_blocking=False):
        if device_or_dtype in ('long', 'float', 'bfloat16'):
            return MiniTensor(self.tolist(), dtype=device_or_dtype, device=self.device.type,
                              pinned=self._pinned, transfer_log=self.transfer_log)
        dev = device_or_dtype.type if hasattr(device_or_dtype, 'type') else str(device_or_dtype)
        self.transfer_log.append(('to', dev, non_blocking, self._pinned))
        return MiniTensor(self.tolist(), dtype=dtype or self.dtype, device=dev,
                          pinned=self._pinned, transfer_log=self.transfer_log)

    def long(self):
        return MiniTensor(_map_leaves(self.data, int), dtype='long', device=self.device.type,
                          pinned=self._pinned, transfer_log=self.transfer_log)

    def float(self):
        return MiniTensor(_map_leaves(self.data, float), dtype='float', device=self.device.type,
                          pinned=self._pinned, transfer_log=self.transfer_log)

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
                          device=self.device.type, pinned=self._pinned,
                          is_stride0_view=True, transfer_log=self.transfer_log)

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

        return MiniTensor(rec(self.data), dtype=self.dtype, device=self.device.type,
                          pinned=self._pinned, transfer_log=self.transfer_log)

    def masked_fill_(self, mask, value):
        self.data = _zip_leaves(self.data, mask.data, lambda x, m: value if m else x)
        return self

    def __eq__(self, other):
        if isinstance(other, MiniTensor):
            return MiniTensor(_zip_leaves(self.data, other.data, lambda a, b: a == b),
                              dtype='bool', device=self.device.type)
        return MiniTensor(_map_leaves(self.data, lambda a: a == other),
                          dtype='bool', device=self.device.type)

    def __sub__(self, other):
        other_data = other.data if isinstance(other, MiniTensor) else other
        return MiniTensor(_zip_leaves(self.data, other_data, lambda a, b: a - b),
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
        if isinstance(result, list):
            return MiniTensor(result, dtype=self.dtype, device=self.device.type,
                              pinned=self._pinned, transfer_log=self.transfer_log)
        return result


def _fake_torch_module(*, cuda_available=True):
    mod = types.ModuleType('torch')
    mod.Tensor = MiniTensor
    mod.long = 'long'
    mod.bfloat16 = 'bfloat16'
    mod.inference_mode = contextlib.nullcontext
    mod.cuda = types.SimpleNamespace(is_available=lambda: cuda_available)

    def tensor(data, dtype='long', device='cpu'):
        dev = device.type if hasattr(device, 'type') else (device or 'cpu')
        return MiniTensor(data, dtype=dtype, device=dev)

    def ones(shape, dtype='long', device='cpu'):
        dev = device.type if hasattr(device, 'type') else (device or 'cpu')

        def build(dims):
            return 1 if not dims else [build(dims[1:]) for _ in range(dims[0])]

        return MiniTensor(build(shape), dtype=dtype, device=dev)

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
    mod.cat = cat
    return mod


class FakeDynamicLayer:
    """Matches transformers 5.x DynamicLayer: `.keys` / `.values` concatenated on update."""

    def __init__(self, keys=None, values=None, *, is_sliding=False, max_cache_len=None):
        self.keys = keys
        self.values = values
        self.is_sliding = is_sliding
        self.max_cache_len = max_cache_len
        self.is_initialized = keys is not None

    def update(self, key_states, value_states):
        ft = _fake_torch_module()
        if not self.is_initialized:
            self.keys = key_states
            self.values = value_states
            self.is_initialized = True
        else:
            self.keys = ft.cat([self.keys, key_states], dim=-2)
            self.values = ft.cat([self.values, value_states], dim=-2)
        return self.keys, self.values


class FakeDynamicCacheV5:
    """Matches transformers 5.x DynamicCache with `.layers`."""

    def __init__(self, layers):
        self.layers = layers

    def get_seq_length(self):
        return self.layers[0].keys.shape[-2] if self.layers and self.layers[0].keys is not None else 0


class FakeDynamicCacheV4:
    """Matches transformers 4.x DynamicCache with `.key_cache` / `.value_cache`."""

    def __init__(self, key_cache, value_cache, *, is_sliding=False, max_cache_len=None):
        self.key_cache = list(key_cache)
        self.value_cache = list(value_cache)
        self.is_sliding = is_sliding
        self.max_cache_len = max_cache_len
        self._seen_tokens = key_cache[0].shape[-2] if key_cache and key_cache[0] is not None else 0

    def get_seq_length(self):
        return self.key_cache[0].shape[-2] if self.key_cache and self.key_cache[0] is not None else 0

    def update(self, key_states, value_states, layer_idx=0):
        ft = _fake_torch_module()
        self.key_cache[layer_idx] = ft.cat([self.key_cache[layer_idx], key_states], dim=-2)
        self.value_cache[layer_idx] = ft.cat([self.value_cache[layer_idx], value_states], dim=-2)
        if layer_idx == 0:
            self._seen_tokens += key_states.shape[-2]
        return self.key_cache[layer_idx], self.value_cache[layer_idx]


class CharTokenizer:
    """Deterministic left-padding tokenizer returning CPU MiniTensors with transfer logs."""

    def __init__(self):
        self.truncation_side = 'right'
        self.padding_side = 'left'
        self.padded_batches = []

    def __call__(self, texts, *args, add_special_tokens=False, truncation=False, max_length=None, verbose=False):
        if args:
            # Classifier path: (queries, docs)
            docs = args[0]
            ids = [[ord(c) for c in f'{q}|{d}'] for q, d in zip(texts, docs)]
            return {'input_ids': [row[:max_length] if truncation else row for row in ids]}
        ids = [[ord(c) for c in text] for text in texts]
        return {'input_ids': [row[:max_length] if truncation else row for row in ids]}

    def pad(self, items, padding=True, return_tensors='pt'):
        max_len = max(len(item['input_ids']) for item in items)
        ids, masks = [], []
        for item in items:
            pad_len = max_len - len(item['input_ids'])
            ids.append([0] * pad_len + list(item['input_ids']))
            masks.append([0] * pad_len + [1] * len(item['input_ids']))
        id_log, mask_log = [], []
        batch = {
            'input_ids': MiniTensor(ids, dtype='long', device='cpu', transfer_log=id_log),
            'attention_mask': MiniTensor(masks, dtype='long', device='cpu', transfer_log=mask_log),
        }
        self.padded_batches.append((id_log, mask_log))
        return batch


class CausalRerankerModel:
    """Deterministic causal attention stand-in supporting v5 layers, v4 key_cache, and tuple caches."""

    def __init__(self, *, cache_kind='layers', fail_on_prefix_use=False, sliding=False):
        self.cache_kind = cache_kind
        self.fail_on_prefix_use = fail_on_prefix_use
        self.sliding = sliding
        self.calls = []
        self.created_base_caches = []

    def __call__(self, *, input_ids, attention_mask=None, position_ids=None,
                 past_key_values=None, use_cache=False, logits_to_keep=1):
        id_rows = input_ids.tolist()
        batch_size, seq_len = len(id_rows), len(id_rows[0])
        self.calls.append({
            'batch_size': batch_size,
            'seq_len': seq_len,
            'has_past': past_key_values is not None,
            'use_cache': use_cache,
            'device': input_ids.device.type,
        })
        if self.fail_on_prefix_use and past_key_values is not None:
            raise RuntimeError('simulated prefix cache failure')
        if attention_mask is None:
            mask_rows = [[1] * seq_len for _ in range(batch_size)]
        else:
            mask_rows = attention_mask.tolist()
        if position_ids is None:
            pos_rows = []
            for row in mask_rows:
                positions, acc = [], 0
                for m in row:
                    positions.append(acc if m else 1)
                    acc += m
                pos_rows.append(positions[-seq_len:])
        else:
            pos_rows = position_ids.tolist()

        suffix_mask_rows = [row[-seq_len:] for row in mask_rows]
        k_data = [[[[float(tok) if m else 0.0, float(pos) if m else 0.0]
                    for tok, pos, m in zip(id_rows[b], pos_rows[b], suffix_mask_rows[b])]]
                  for b in range(batch_size)]
        v_data = [[[[float(tok) * 0.5 if m else 0.0, float(pos) + 1.0 if m else 0.0]
                    for tok, pos, m in zip(id_rows[b], pos_rows[b], suffix_mask_rows[b])]]
                  for b in range(batch_size)]
        k_tensor = MiniTensor(k_data, dtype='float', device=input_ids.device.type)
        v_tensor = MiniTensor(v_data, dtype='float', device=input_ids.device.type)

        if past_key_values is None:
            if not use_cache:
                cache = None
            elif self.cache_kind == 'layers':
                cache = FakeDynamicCacheV5([
                    FakeDynamicLayer(k_tensor, v_tensor, is_sliding=self.sliding),
                    FakeDynamicLayer(k_tensor, v_tensor, is_sliding=self.sliding),
                ])
            elif self.cache_kind == 'key_cache':
                cache = FakeDynamicCacheV4([k_tensor, k_tensor], [v_tensor, v_tensor], is_sliding=self.sliding)
            elif self.cache_kind == 'tuple':
                cache = ((k_tensor, v_tensor), (k_tensor, v_tensor))
            else:
                raise ValueError(self.cache_kind)
            if cache is not None:
                self.created_base_caches.append(cache)
            full_k = k_data
            full_v = v_data
        else:
            cache = past_key_values
            if isinstance(cache, FakeDynamicCacheV5):
                merged_k, merged_v = cache.layers[0].update(k_tensor, v_tensor)
                cache.layers[1].update(k_tensor, v_tensor)
                full_k, full_v = merged_k.tolist(), merged_v.tolist()
            elif isinstance(cache, FakeDynamicCacheV4):
                merged_k, merged_v = cache.update(k_tensor, v_tensor, layer_idx=0)
                cache.update(k_tensor, v_tensor, layer_idx=1)
                full_k, full_v = merged_k.tolist(), merged_v.tolist()
            elif isinstance(cache, tuple):
                ft = _fake_torch_module()
                merged_k = ft.cat([cache[0][0], k_tensor], dim=-2)
                merged_v = ft.cat([cache[0][1], v_tensor], dim=-2)
                full_k, full_v = merged_k.tolist(), merged_v.tolist()
            else:
                raise TypeError(type(cache))

        logits = []
        for b in range(batch_size):
            yes_score = 0.0
            no_score = 0.0
            for (tok, pos), (v_tok, v_pos) in zip(full_k[b][0], full_v[b][0]):
                if tok != 0.0:
                    yes_score += (tok * 0.01) * (1.0 + pos * 0.001) + v_tok * 0.002
                    no_score += (tok * 0.005) + v_pos * 0.0003
            logits.append([[0.0, no_score, yes_score]])
        return types.SimpleNamespace(
            logits=MiniTensor(logits, dtype='float', device=input_ids.device.type),
            past_key_values=cache,
        )


def _snapshot_cache(cache):
    """Capture deep value snapshots and tensor identities of a base cache."""
    if isinstance(cache, FakeDynamicCacheV5):
        return [(id(layer.keys), id(layer.values), layer.keys.shape, layer.values.shape,
                 layer.keys.tolist(), layer.values.tolist())
                for layer in cache.layers]
    if isinstance(cache, FakeDynamicCacheV4):
        return (cache._seen_tokens,
                [(id(k), id(v), k.shape, v.shape, k.tolist(), v.tolist())
                 for k, v in zip(cache.key_cache, cache.value_cache)])
    if isinstance(cache, tuple):
        return [(id(k), id(v), k.shape, v.shape, k.tolist(), v.tolist())
                for k, v in cache]
    raise TypeError(type(cache))


class ExpandPrefixCacheTest(unittest.TestCase):
    def setUp(self):
        self.module = _load_reranker()
        self.k0 = MiniTensor([[[[1.0, 2.0], [3.0, 4.0]]]], dtype='float', device='cuda')  # (1, 1, 2, 2)
        self.v0 = MiniTensor([[[[5.0, 6.0], [7.0, 8.0]]]], dtype='float', device='cuda')

    def test_expand_all_supported_cache_types_zero_deepcopy_and_zero_base_mutation(self):
        # 1. Transformers 5.x DynamicCache (.layers): stride-0 view for B>1 and shallow copy for B=1.
        base_v5 = FakeDynamicCacheV5([FakeDynamicLayer(self.k0, self.v0), FakeDynamicLayer(self.k0, self.v0)])
        snap_v5 = _snapshot_cache(base_v5)
        for batch_size in (4, 1, 3, 2):
            expanded = self.module._expand_prefix_cache(base_v5, batch_size)
            self.assertIsNotNone(expanded)
            self.assertIsNot(expanded, base_v5)
            self.assertEqual(self.module._cache_seq_length(expanded), 2)
            self.assertEqual(expanded.layers[0].keys.shape, (batch_size, 1, 2, 2))
            self.assertEqual(expanded.layers[0].values.shape, (batch_size, 1, 2, 2))
            if batch_size > 1:
                self.assertTrue(expanded.layers[0].keys.is_stride0_view)
                self.assertTrue(expanded.layers[0].values.is_stride0_view)
            suffix = MiniTensor([[[[9.0, 10.0]]] for _ in range(batch_size)], dtype='float', device='cuda')
            expanded.layers[0].update(suffix, suffix)
            expanded.layers[1].update(suffix, suffix)
            self.assertEqual(expanded.layers[0].keys.shape, (batch_size, 1, 3, 2))
            self.assertEqual(_snapshot_cache(base_v5), snap_v5)

        # 2. Transformers 4.x DynamicCache (.key_cache / .value_cache).
        base_v4 = FakeDynamicCacheV4([self.k0, self.k0], [self.v0, self.v0])
        snap_v4 = _snapshot_cache(base_v4)
        for batch_size in (3, 1, 5):
            expanded_v4 = self.module._expand_prefix_cache(base_v4, batch_size)
            self.assertIsNotNone(expanded_v4)
            self.assertIsNot(expanded_v4, base_v4)
            self.assertEqual(self.module._cache_seq_length(expanded_v4), 2)
            self.assertEqual(expanded_v4.key_cache[0].shape, (batch_size, 1, 2, 2))
            self.assertTrue(expanded_v4.key_cache[0].is_stride0_view)
            suffix = MiniTensor([[[[11.0, 12.0]]] for _ in range(batch_size)], dtype='float', device='cuda')
            expanded_v4.update(suffix, suffix, layer_idx=0)
            expanded_v4.update(suffix, suffix, layer_idx=1)
            self.assertEqual(expanded_v4.key_cache[0].shape, (batch_size, 1, 3, 2))
            self.assertEqual(expanded_v4._seen_tokens, 3)
            self.assertEqual(_snapshot_cache(base_v4), snap_v4)

        # 3. Legacy tuple cache: pure stride-0 views without .contiguous().
        base_tuple = ((self.k0, self.v0), (self.k0, self.v0))
        snap_tuple = _snapshot_cache(base_tuple)
        for batch_size in (3, 1, 2):
            expanded_tuple = self.module._expand_prefix_cache(base_tuple, batch_size)
            self.assertIsNotNone(expanded_tuple)
            self.assertEqual(self.module._cache_seq_length(expanded_tuple), 2)
            self.assertEqual(expanded_tuple[0][0].shape, (batch_size, 1, 2, 2))
            self.assertTrue(expanded_tuple[0][0].is_stride0_view)
            self.assertEqual(_snapshot_cache(base_tuple), snap_tuple)

    def test_expand_returns_none_for_unsafe_or_invalid_caches(self):
        batch2 = MiniTensor([[[[1.0]]], [[[2.0]]]], dtype='float', device='cuda')

        # Sliding and capped (static) layers in v5 DynamicCache.
        sliding_layer = FakeDynamicLayer(self.k0, self.v0, is_sliding=True)
        capped_layer = FakeDynamicLayer(self.k0, self.v0, max_cache_len=16)
        uninitialized_layer = FakeDynamicLayer(None, None)
        wrong_batch_layer = FakeDynamicLayer(batch2, batch2)
        self.assertIsNone(self.module._expand_prefix_cache(FakeDynamicCacheV5([sliding_layer]), 2))
        self.assertIsNone(self.module._expand_prefix_cache(FakeDynamicCacheV5([capped_layer]), 2))
        self.assertIsNone(self.module._expand_prefix_cache(FakeDynamicCacheV5([uninitialized_layer]), 2))
        self.assertIsNone(self.module._expand_prefix_cache(FakeDynamicCacheV5([wrong_batch_layer]), 2))
        self.assertIsNone(self.module._expand_prefix_cache(FakeDynamicCacheV5([]), 2))

        # Sliding, capped, mismatched, empty, or wrong-batch v4 caches.
        self.assertIsNone(self.module._expand_prefix_cache(
            FakeDynamicCacheV4([self.k0], [self.v0], is_sliding=True), 2))
        self.assertIsNone(self.module._expand_prefix_cache(
            FakeDynamicCacheV4([self.k0], [self.v0], max_cache_len=32), 2))
        self.assertIsNone(self.module._expand_prefix_cache(
            FakeDynamicCacheV4([self.k0], [self.v0, self.v0]), 2))
        self.assertIsNone(self.module._expand_prefix_cache(FakeDynamicCacheV4([], []), 2))
        self.assertIsNone(self.module._expand_prefix_cache(FakeDynamicCacheV4([batch2], [batch2]), 2))

        # Malformed tuple caches and invalid inputs.
        self.assertIsNone(self.module._expand_prefix_cache((), 2))
        self.assertIsNone(self.module._expand_prefix_cache(((),), 2))
        self.assertIsNone(self.module._expand_prefix_cache(((None, self.v0),), 2))
        self.assertIsNone(self.module._expand_prefix_cache(((batch2, batch2),), 2))
        self.assertIsNone(self.module._expand_prefix_cache(None, 2))
        self.assertIsNone(self.module._expand_prefix_cache(object(), 2))
        self.assertIsNone(self.module._expand_prefix_cache(
            FakeDynamicCacheV5([FakeDynamicLayer(self.k0, self.v0)]), 0))


class PinnedTransferTest(unittest.TestCase):
    def test_pin_and_to_cuda_pins_cpu_tensors_and_transfers_async_when_cuda_active(self):
        module = _load_reranker()
        fake_torch = _fake_torch_module(cuda_available=True)

        cpu_log, pinned_log, cuda_log, broken_log = [], [], [], []
        cpu_t = MiniTensor([[1, 2]], device='cpu', transfer_log=cpu_log)
        already_pinned = MiniTensor([[3, 4]], device='cpu', pinned=True, transfer_log=pinned_log)
        cuda_t = MiniTensor([[5, 6]], device='cuda', transfer_log=cuda_log)
        broken_pin = MiniTensor([[7, 8]], device='cpu', fail_pin=True, transfer_log=broken_log)

        with patch.dict(sys.modules, {'torch': fake_torch}):
            out = module._pin_and_to_cuda({
                'cpu': cpu_t,
                'nested': [already_pinned, cuda_t],
                'pair': (broken_pin, 'metadata'),
            })

        self.assertEqual(out['cpu'].device.type, 'cuda')
        self.assertEqual(cpu_log, [('pin_memory', 'cpu'), ('to', 'cuda', True, True)])
        self.assertEqual(out['nested'][0].device.type, 'cuda')
        self.assertEqual(pinned_log, [('to', 'cuda', True, True)])
        self.assertEqual(out['nested'][1].device.type, 'cuda')
        self.assertEqual(cuda_log, [('to', 'cuda', True, False)])
        self.assertEqual(out['pair'][0].device.type, 'cuda')
        self.assertEqual(broken_log, [('pin_memory', 'cpu'), ('to', 'cuda', True, False)])
        self.assertEqual(out['pair'][1], 'metadata')

    def test_pin_and_to_cuda_is_noop_when_cuda_inactive(self):
        module = _load_reranker()
        fake_torch = _fake_torch_module(cuda_available=False)

        cpu_log = []
        cpu_t = MiniTensor([[1, 2]], device='cpu', transfer_log=cpu_log)
        with patch.dict(sys.modules, {'torch': fake_torch}):
            out = module._pin_and_to_cuda({'input_ids': cpu_t})

        self.assertIs(out['input_ids'], cpu_t)
        self.assertEqual(out['input_ids'].device.type, 'cpu')
        self.assertEqual(cpu_log, [])

    def test_pin_and_to_cuda_duck_types_without_torch_tensor_and_falls_back_on_to_signature(self):
        module = _load_reranker()
        stub_torch = types.ModuleType('torch')
        stub_torch.cuda = types.SimpleNamespace(is_available=lambda: True)

        class StubTensor:
            def __init__(self):
                self.moved_to = []

            def to(self, device):
                self.moved_to.append(device)
                return self

        class StubBatch(dict):
            def to(self, _device):
                raise AssertionError('Mapping wrapper .to() must not bypass per-tensor transfer')

        tensor = StubTensor()
        batch = StubBatch(input_ids=tensor, label='kept')
        with patch.dict(sys.modules, {'torch': stub_torch}):
            out = module._pin_and_to_cuda(batch)

        self.assertIs(out['input_ids'], tensor)
        self.assertEqual(tensor.moved_to, ['cuda'])
        self.assertEqual(out['label'], 'kept')

        # Also verify when stub torch exposes neither Tensor nor cuda.
        minimal_torch = types.ModuleType('torch')
        untouched = StubTensor()
        with patch.dict(sys.modules, {'torch': minimal_torch}):
            out_cpu = module._pin_and_to_cuda(StubBatch(input_ids=untouched))
        self.assertIs(out_cpu['input_ids'], untouched)
        self.assertEqual(untouched.moved_to, [])


class RerankerParityAndFallbackTest(unittest.TestCase):
    def _build_reranker(self, module, model):
        reranker = object.__new__(module.Reranker)
        reranker.tokenizer = CharTokenizer()
        reranker.prefix = [11, 12, 13]
        reranker.suffix = [14, 15]
        reranker.label_ids = [1, 2]
        reranker.model = model
        return reranker

    def test_exact_parity_zero_base_mutation_and_pinned_async_h2d_across_varying_microbatches(self):
        module = _load_reranker()
        api = _load_reranker_api()
        # Lengths chosen so MAX_BATCH_SIZE=3, MAX_BATCH_TOKENS=360 produces sequential
        # micro-batches of differing sizes [3, 2, 1] against a single shared base_cache.
        texts = [
            'a' * 220,
            'short',
            'medium length document text ' + 'm' * 65,
            'tiny',
            'another medium passage ' + 'n' * 75,
            'brief',
        ]

        for cache_kind in ('layers', 'key_cache', 'tuple'):
            with self.subTest(cache_kind=cache_kind):
                fake_torch = _fake_torch_module(cuda_available=True)
                model = CausalRerankerModel(cache_kind=cache_kind)
                reranker = self._build_reranker(module, model)

                with patch.dict(sys.modules, {'torch': fake_torch, 'reranker_api': api}), \
                     patch.object(module, 'MODEL_KIND', 'qwen'), \
                     patch.object(module, 'MAX_BATCH_SIZE', 3), \
                     patch.object(module, 'MAX_BATCH_TOKENS', 360):
                    # Reference uncached scores computed via _score_qwen_standard on every document.
                    inputs = reranker.prepare('harbour storm', texts, 'judge relevance', False, 'right')
                    ref_logits = reranker._score_qwen_standard(inputs).float().tolist()
                    expected_scores = [api.logit_margin(row) for row in ref_logits]

                    # Reset instrumentation before cached scoring across sequential micro-batches (sizes 3, 2, 1).
                    model.calls.clear()
                    model.created_base_caches.clear()
                    reranker.tokenizer.padded_batches.clear()

                    snapshots_before_call = []
                    orig_expand = module._expand_prefix_cache

                    def tracking_expand(base_cache, batch_size):
                        snapshots_before_call.append((batch_size, _snapshot_cache(base_cache)))
                        return orig_expand(base_cache, batch_size)

                    with patch.object(module, '_expand_prefix_cache', side_effect=tracking_expand):
                        got_scores = reranker.score('harbour storm', texts, 'judge relevance', False, 'right')

                # 1. Exact numerical parity across every document in original order.
                self.assertEqual(len(got_scores), len(expected_scores))
                for idx, (got, exp) in enumerate(zip(got_scores, expected_scores)):
                    self.assertAlmostEqual(got, exp, places=12, msg=f'cache_kind={cache_kind} idx={idx}')

                # 2. Sequential micro-batches had differing batch sizes [3, 2, 1] and all used prefix cache.
                self.assertEqual(len(model.calls), 4)
                self.assertFalse(model.calls[0]['has_past'])  # prefix build (batch=1)
                self.assertEqual(model.calls[0]['batch_size'], 1)
                self.assertEqual([c['batch_size'] for c in model.calls[1:]], [3, 2, 1])
                self.assertTrue(all(c['has_past'] for c in model.calls[1:]))
                self.assertTrue(all(c['device'] == 'cuda' for c in model.calls))

                # 3. Zero mutation of base_cache tensors before, between, and after all micro-batches.
                self.assertEqual(len(model.created_base_caches), 1)
                base_cache = model.created_base_caches[0]
                self.assertEqual([b for b, _ in snapshots_before_call], [3, 2, 1])
                first_snapshot = snapshots_before_call[0][1]
                for _, snap in snapshots_before_call[1:]:
                    self.assertEqual(snap, first_snapshot)
                self.assertEqual(_snapshot_cache(base_cache), first_snapshot)

                # 4. Every padded micro-batch tensor used .pin_memory().to('cuda', non_blocking=True).
                self.assertEqual(len(reranker.tokenizer.padded_batches), 3)
                for id_log, mask_log in reranker.tokenizer.padded_batches:
                    self.assertEqual(id_log, [('pin_memory', 'cpu'), ('to', 'cuda', True, True)])
                    self.assertEqual(mask_log, [('pin_memory', 'cpu'), ('to', 'cuda', True, True)])

    def test_sliding_cache_and_runtime_error_fall_back_cleanly_with_exact_parity(self):
        module = _load_reranker()
        api = _load_reranker_api()
        texts = ['alpha doc', 'beta document longer', 'gamma doc']

        for scenario, kwargs in (
            ('sliding_layer', {'cache_kind': 'layers', 'sliding': True}),
            ('runtime_error_in_cached_forward', {'cache_kind': 'layers', 'fail_on_prefix_use': True}),
        ):
            with self.subTest(scenario=scenario):
                fake_torch = _fake_torch_module(cuda_available=True)
                ref_model = CausalRerankerModel(cache_kind='layers')
                ref_reranker = self._build_reranker(module, ref_model)
                model = CausalRerankerModel(**kwargs)
                reranker = self._build_reranker(module, model)

                with patch.dict(sys.modules, {'torch': fake_torch, 'reranker_api': api}), \
                     patch.object(module, 'MODEL_KIND', 'qwen'), \
                     patch.object(module, 'MAX_BATCH_SIZE', 2), \
                     patch.object(module, 'MAX_BATCH_TOKENS', 10000):
                    inputs = ref_reranker.prepare('query', texts, 'instr', False, 'right')
                    expected = [api.logit_margin(r) for r in
                                ref_reranker._score_qwen_standard(inputs).float().tolist()]
                    got = reranker.score('query', texts, 'instr', False, 'right')

                self.assertEqual(len(got), len(expected))
                for got_val, exp_val in zip(got, expected):
                    self.assertAlmostEqual(got_val, exp_val, places=12)

                # Once fallback triggers on batch 1, batch 2 skips prefix cache and runs standard directly.
                standard_calls = [c for c in model.calls if not c['has_past'] and not c['use_cache']]
                self.assertEqual([c['batch_size'] for c in standard_calls], [2, 1])

                # Fallback standard batches still used pinned async H2D transfers.
                for id_log, mask_log in reranker.tokenizer.padded_batches:
                    self.assertEqual(id_log, [('pin_memory', 'cpu'), ('to', 'cuda', True, True)])
                    self.assertEqual(mask_log, [('pin_memory', 'cpu'), ('to', 'cuda', True, True)])

    def test_classifier_path_uses_pinned_async_h2d_when_cuda_active_and_cpu_when_inactive(self):
        module = _load_reranker()
        api = _load_reranker_api()

        class ClassifierModel:
            def __init__(self):
                self.devices = []

            def __call__(self, *, input_ids, attention_mask):
                self.devices.append(input_ids.device.type)
                rows = [[float(sum(row)) * 0.01] for row in input_ids.tolist()]
                return types.SimpleNamespace(logits=MiniTensor(rows, dtype='float', device=input_ids.device.type))

        for cuda_active, expected_device in ((True, 'cuda'), (False, 'cpu')):
            with self.subTest(cuda_active=cuda_active):
                fake_torch = _fake_torch_module(cuda_available=cuda_active)
                model = ClassifierModel()
                reranker = self._build_reranker(module, model)
                with patch.dict(sys.modules, {'torch': fake_torch, 'reranker_api': api}), \
                     patch.object(module, 'MODEL_KIND', 'classifier'), \
                     patch.object(module, 'MAX_BATCH_SIZE', 2):
                    scores = reranker.score('q', ['doc1', 'doc2', 'doc3'], None, False, 'right')

                self.assertEqual(len(scores), 3)
                self.assertEqual(model.devices, [expected_device, expected_device])
                for id_log, mask_log in reranker.tokenizer.padded_batches:
                    if cuda_active:
                        self.assertEqual(id_log, [('pin_memory', 'cpu'), ('to', 'cuda', True, True)])
                        self.assertEqual(mask_log, [('pin_memory', 'cpu'), ('to', 'cuda', True, True)])
                    else:
                        self.assertEqual(id_log, [])
                        self.assertEqual(mask_log, [])


if __name__ == '__main__':
    unittest.main()
