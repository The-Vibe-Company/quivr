"""Unified single-GPU inference server: EmbeddingGemma 2 and Qwen3-Reranker in one CUDA context.

Importing this file never launches compute. Local SDK: modal==1.6.1. Deploy from the repository
root with `modal deploy deploy/modal/inference_h100.py`. The legacy `embeddinggemma.py` and
`reranker.py` apps are untouched and keep working.

Hard ceiling: one GPU in total. INFERENCE_GPU defaults to H100 and max_containers is capped at 1.
The GPU floor defaults to 1. Set `INFERENCE_WARM_WINDOW_UTC` to schedule the floor, including
pre-warm. The embedder is always BF16 (there is no precision knob); only the reranker may opt
into FP8.

Routes (all need `Authorization: Bearer $INFERENCE_API_KEY`, held only by the CPU gateway):
  POST /v1/embeddings  OpenAI-style, text and images; `encoding_format` "float" (default) or
                       "base64" (little-endian float32); lane by `priority` field or
                       `X-Quivr-Priority` header: "live" (L0), "async" (L1), "bulk" (L2). Without
                       either, a single input is live and any multi-input batch is bulk.
  POST /rerank         TEI-compatible, always lane L0.
  POST /v1/rerank-multimodal  opt-in (MM_RERANKER_MODEL): {query, instruction?, documents: [{text?,
                       image_base64? | image: {data, media_type?}}] (1-32), max_image_edge?, raw_score?}
                       -> the /rerank response shape plus `mode` per document; yes/no logit margins of
                       Qwen3-VL-Reranker in ONE lane-L0 slice. 503 `multimodal_reranker_disabled` when off.
  POST /v1/classify    one `article`, 1-64 `alerts`, optional `instruction`, `role_order`
                       ("canonical" | "article_first") and Platt `calibration_a` (> 0) /
                       `calibration_b`; returns `score` = sigmoid(a * raw_margin + b) and
                       `raw_margin` per alert, in input order, from the already-loaded reranker
                       weights (no extra VRAM). Lane L1. `article_first` shares one instruction +
                       article token prefix across alerts, so all alerts are one slice and its KV
                       cache is computed once. An article too long for the window is cut on the
                       right (never the instruction or an alert) instead of failing.
  GET  /metrics        Prometheus text: lane_queue_wait_ms{lane}, bulk_token_budget,
                       gpu_busy_ratio{lane}, l2_backpressure_429_total (+ queue depth).
  GET  /health         readiness; never wakes the GPU.

One GPU thread runs bounded slices in strict L0 > L1 > L2 order. Bulk embeds from different
requests pool into length buckets (64/128/256/384/512/640/768) under `bulk_token_budget`, which a
closed loop halves when L0's p95 queue wait passes 50 ms and regrows by 10%. A full bulk queue
returns HTTP 429 with Retry-After. Image and joint text+image slices keep their own throughput
estimate, a 4,096-token floor and at most 16 items. Aging keeps L0 bursts from starving the others: an L1 head
queued for 500 ms (L2: 2 s) runs ahead of L0, one slice at a time, never two in a row. While the
GPU thread runs one embed slice, a single CPU thread tokenizes / patch-preprocesses the next queued
embed slice (1-deep prefetch). That held slice keeps its place as the head of its lane: an L0
arrival still goes first and preprocesses inline, never waiting for the held slice's CPU work.
Confirm slice timing and VRAM usage on an H100 under mixed search and ingestion load.

Settings (environment at deploy time): INFERENCE_SLICE_TARGET_MS (default 50, use 20 for
the previous target) trims L2 slices using measured throughput. INFERENCE_BULK_TEXT_MAX_ITEMS
(default 64) accepts 128 for an opt-in bulk text experiment, pairing it with multimodal.embed
`batch_size: 128`. The token budget can split a request into smaller GPU slices. L0 can
preempt queued bulk work at slice boundaries. INFERENCE_MIN_CONTAINERS (default 1),
INFERENCE_MAX_CONTAINERS (default 1, never above 1), RERANKER_MODEL (Qwen3-Reranker-4B or 0.6B),
RERANKER_ATTN ("sdpa" default, "fa2" for FlashAttention-2, or "fa3" for FlashAttention-3; fa2/fa3
enable padding-free 1-row varlen packing via cu_seqlens + position_ids resets when prefix-KV does
not dominate, and automatically keep Wave-1 prefix-KV when shared prefixes save >= 35% of tokens),
RERANKER_MAX_BATCH_SIZE (packed sequence limit: default 32, range 1-128),
RERANKER_MAX_BATCH_TOKENS (packed token budget: default 12288, range 4096-12288).
Standard padded scoring and fallback keep the 32-sequence and 12288-token limits.
RERANKER_COMPILE ("0" default or "1": regionally compiles decoder blocks with mode="default",
dynamic=True, bounded recompiles, and load-time bucket warmup; live H100 BF16 K=20: 70.6 ms,
-36.5% vs eager, 0 NaNs, Spearman 0.9998),
EMBEDDER_COMPILE ("0"/"off" default, "regional", or "1"/"full"; anything else falls back to off):
torch.compile for EmbeddingGemma 2 with dynamic=True. "regional" compiles each block of
language_model.layers; "full" compiles the whole embedder forward. Live H100 BF16: full q1
23.79 -> 7.86 ms, b64 37.93 -> 17.77 ms (cos >= 0.99991) after a 230.8 s cold compile;
regional q1 29.17 -> 16.60 ms, b64 41.37 -> 27.36 ms (cos >= 0.9999) after 24.0 s. The enter
hook warms q1 and b8 text slices, so compilation never runs inside a request, and the startup
timeout rises to 600 s. Only text slices are warmed: the first image slice can still compile.
EMBEDDER_COMPILE_CACHE_VOLUME (used only when compiling; default
"quivr-inference-inductor-cache", "off" to disable) mounts a Modal Volume at /cache/inductor as
TORCHINDUCTOR_CACHE_DIR with the FX graph and AOTAutograd caches on, committed after warmup.
RERANKER_QUANT ("bf16" default or "fp8": torchao PerTensor W8A8 excluding lm_head — NEVER PerRow,
which produces NaNs on torchao==0.13.0 under torch.compile and VLM; live H100 PerTensor + compile
K=20: 63.7 ms total / 56.8 ms GPU, 0 NaNs, Spearman 0.9944; validate parity with the 200-pair
EN/FR harness in rerank_funnel.py before rollout),
Successful /rerank responses carry X-Quivr-Reranker-Config (including default values) and
X-Quivr-Reranker-Score-Scale. The attention mode describes the
configuration, which can fall back to padded scoring. With raw_score=true the score is an
unsaturated yes-no-margin. Otherwise the score is sigmoid-yes-no-margin.
RERANKER_FUNNEL (unset/empty default = off; strictly opt-in since compiled 4B K=20 at 70.6 ms
beats 0.6B(80)->4B(20) at 219.9 ms on H100; "<small_model>:<keep>:<protect>" such as
"Qwen/Qwen3-Reranker-0.6B:24:8", or the validated preset "qwen3-0.6b-m20" =
"Qwen/Qwen3-Reranker-0.6B:20:0", co-loads 0.6B (~1.2 GB bf16) with top-keep union first-protect
head protection, affine tail margins, and reranker_funnel_* /metrics; an identical 0.6B/4B
tokenizer is shared so each request is tokenized once),
MM_RERANKER_MODEL ("off" default, or Qwen/Qwen3-VL-Reranker-2B: Apache-2.0, +4.26 GB BF16 weights
co-located in the same container and CUDA context; ~16-19 GB of 80 GB in total),
MM_PREFIX_CACHE ("0"/"off" default or "1"/"on": opt-in VLM shared text-prefix KV cache; off by
default because live H100 bakeoff measured +7.6 ms slower at K=20 with 0.125 max_abs_diff jitter
vs use_cache=False; text-4B prefix cache stays enabled),
MM_IMAGE_MAX_EDGE (default 512, range 256-1024: default max image edge for multimodal reranking),
MM_ASPECT_VERIFY, MM_ASPECT_TOP_K, MM_ASPECT_IMAGE_EDGE, MM_ASPECT_LAMBDA, MM_ASPECT_THETA,
MM_ASPECT_INSTRUCTION, and MM_WEAK_CAPTION_IMAGE_ONLY (see the core env parsers for defaults).
Create secret `quivr-inference` with `INFERENCE_API_KEY`, as for the legacy apps.
"""
import collections
import dataclasses
from datetime import datetime, timezone
import inspect
import json
import os
import pathlib
import re
import shlex
import sys
import time
import types

import modal

ROOT = pathlib.Path(__file__).resolve().parent
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

import inference_h100_core as core  # noqa: E402 - needs ROOT on sys.path
import rerank_funnel as funnel  # noqa: E402 - needs ROOT on sys.path


MINUTES_PER_DAY = 24 * 60


def _warm_window_from_env(window, lead):
    if not window:
        return None
    match = re.fullmatch(r'([01][0-9]|2[0-3]):([0-5][0-9])-([01][0-9]|2[0-3]):([0-5][0-9])', window)
    if not match:
        raise ValueError('INFERENCE_WARM_WINDOW_UTC must be HH:MM-HH:MM in UTC')
    start_hour, start_minute, end_hour, end_minute = map(int, match.groups())
    start = start_hour * 60 + start_minute
    end = end_hour * 60 + end_minute
    duration = (end - start) % MINUTES_PER_DAY
    if duration == 0:
        raise ValueError('INFERENCE_WARM_WINDOW_UTC start and end must differ')
    try:
        prewarm = int(lead)
    except ValueError:
        raise ValueError('INFERENCE_PREWARM_MINUTES must be an integer') from None
    if not 0 < prewarm < MINUTES_PER_DAY - duration:
        raise ValueError('INFERENCE_PREWARM_MINUTES must be positive and shorter than the off-hours')
    return (start - prewarm) % MINUTES_PER_DAY, duration + prewarm


GPU = core.validate_gpu_spec(os.environ.get('INFERENCE_GPU', core.DEFAULT_GPU))
EMBEDDER = ('google/embeddinggemma-2', '914f7f89142e33e77833254d9c9b90c3cef7303b', 'apache-2.0')
RERANKERS = {
    'Qwen/Qwen3-Reranker-4B': ('22e683669bc0f0bd69640a1354a6d0aebcfeede5', 'apache-2.0', 4096),
    'Qwen/Qwen3-Reranker-0.6B': ('e61197ed45024b0ed8a2d74b80b4d909f1255473', 'apache-2.0', 4096),
}
RERANKER_ATTN_IMPLEMENTATIONS = {
    'sdpa': None,
    'fa2': 'flash_attention_2',
    'fa3': 'flash_attention_3',
}
RERANKER_MODEL = os.environ.get('RERANKER_MODEL', 'Qwen/Qwen3-Reranker-4B')
if RERANKER_MODEL not in RERANKERS:
    raise ValueError('RERANKER_MODEL must be Qwen/Qwen3-Reranker-4B or Qwen/Qwen3-Reranker-0.6B')
RERANKER_REVISION, RERANKER_LICENSE, RERANKER_MAX_TOKENS = RERANKERS[RERANKER_MODEL]
RERANKER_QUANT = os.environ.get('RERANKER_QUANT', 'bf16')
if RERANKER_QUANT not in ('bf16', 'fp8'):
    raise ValueError('RERANKER_QUANT must be bf16 or fp8')
# The pinned torchao PerTensor W8A8 path requires compute capability 8.9 or newer.
if RERANKER_QUANT == 'fp8' and GPU == 'A100-40GB':
    raise ValueError(f'RERANKER_QUANT=fp8 is unsupported on {GPU}; use bf16')
RERANKER_ATTN = os.environ.get('RERANKER_ATTN', 'sdpa')
if RERANKER_ATTN not in RERANKER_ATTN_IMPLEMENTATIONS:
    raise ValueError('RERANKER_ATTN must be sdpa, fa2, or fa3')
if RERANKER_ATTN == 'fa3' and GPU != 'H100':
    raise ValueError(f'RERANKER_ATTN=fa3 requires H100; use sdpa or fa2 on {GPU}')
RERANKER_COMPILE = os.environ.get('RERANKER_COMPILE', '0')
if RERANKER_COMPILE not in ('0', '1'):
    raise ValueError('RERANKER_COMPILE must be 0 or 1')
RERANKER_COMPILE_ENABLED = RERANKER_COMPILE == '1'
EMBEDDER_COMPILE_MODES = {
    '0': 'off', 'off': 'off', 'false': 'off', 'no': 'off', '': 'off',
    'regional': 'regional',
    '1': 'full', 'full': 'full', 'on': 'full', 'true': 'full',
}
EMBEDDER_COMPILE_DEFAULT_CACHE_VOLUME = 'quivr-inference-inductor-cache'
INDUCTOR_CACHE_MOUNT = '/cache/inductor'
EMBEDDER_COMPILE_STARTUP_TIMEOUT = 600  # cold full compile measured 230.8 s on H100; regional 24.0 s
EMBEDDER_WARMUP_TEXTS = (
    'warmup',
    'Quivr embedder warmup passage with a few more tokens than the single query.',
)


def _embedder_compile_mode(raw):
    """Normalize EMBEDDER_COMPILE to 'off', 'regional' or 'full'; unknown values fall back to 'off'."""
    value = (raw or '').strip().lower()
    mode = EMBEDDER_COMPILE_MODES.get(value)
    if mode is None:
        print(f'EMBEDDER_COMPILE={raw!r} is not one of 0/off, regional, 1/full; falling back to off',
              file=sys.stderr)
        return 'off'
    return mode


def _inductor_cache_volume_name(raw, compile_mode):
    """Volume name holding the Inductor cache, or None. Only consulted when the embedder compiles."""
    if compile_mode == 'off':
        return None
    value = (raw if raw is not None else EMBEDDER_COMPILE_DEFAULT_CACHE_VOLUME).strip()
    if value.lower() in ('', '0', 'off', 'false', 'no'):
        return None
    if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._-]{0,63}', value):
        raise ValueError('EMBEDDER_COMPILE_CACHE_VOLUME must be a Modal volume name or off')
    return value


def _inductor_cache_env(cache_dir):
    """Environment that points Inductor's FX graph, AOTAutograd and Triton caches at `cache_dir`."""
    return {
        'TORCHINDUCTOR_CACHE_DIR': cache_dir,
        'TORCHINDUCTOR_FX_GRAPH_CACHE': '1',
        'TORCHINDUCTOR_AUTOGRAD_CACHE': '1',
        'TRITON_CACHE_DIR': f'{cache_dir}/triton',
    }


def _configure_inductor_cache(environ, cache_dir):
    """Apply the cache environment (before torch compiles anything) and create the directories."""
    if not cache_dir:
        return {}
    settings = _inductor_cache_env(cache_dir)
    environ.update(settings)
    pathlib.Path(settings['TRITON_CACHE_DIR']).mkdir(parents=True, exist_ok=True)
    return settings


def _find_embedder_layers(embedder):
    """The transformer block list of the embedder's text tower (language_model.layers first)."""
    named_modules = getattr(embedder, 'named_modules', None)
    if not callable(named_modules):
        return None
    candidates = [(name, module) for name, module in named_modules()
                  if (name == 'layers' or name.endswith('.layers')) and hasattr(module, '__len__') and len(module)]
    for name, module in candidates:
        if name == 'language_model.layers' or name.endswith('.language_model.layers'):
            return module
    text_candidates = [module for name, module in candidates
                       if not any(part in name for part in ('vision', 'audio'))]
    return max(text_candidates, key=len) if text_candidates else None


def compile_embedder_regional(embedder, *, mode='default', dynamic=True):
    """Compile each embedder transformer block in place; returns the number of compiled blocks."""
    layers = _find_embedder_layers(embedder)
    if not layers:
        return 0
    return funnel.compile_decoder_layers(types.SimpleNamespace(layers=layers), mode=mode, dynamic=dynamic)


def compile_embedder_full(embedder, *, mode='default', dynamic=True):
    """Compile the whole embedder forward in place, keeping `encode`, `tokenize` and attributes."""
    compile_method = getattr(embedder, 'compile', None)
    if callable(compile_method):
        compile_method(mode=mode, dynamic=dynamic)
    else:
        import torch
        embedder.forward = torch.compile(embedder.forward, mode=mode, dynamic=dynamic)
    return embedder


def compile_embedder(embedder, compile_mode):
    if compile_mode == 'regional':
        return compile_embedder_regional(embedder)
    if compile_mode == 'full':
        compile_embedder_full(embedder)
        return 1
    return 0


EMBEDDER_COMPILE = _embedder_compile_mode(os.environ.get('EMBEDDER_COMPILE', '0'))
EMBEDDER_COMPILE_ENABLED = EMBEDDER_COMPILE != 'off'
EMBEDDER_COMPILE_CACHE_VOLUME = _inductor_cache_volume_name(
    os.environ.get('EMBEDDER_COMPILE_CACHE_VOLUME'), EMBEDDER_COMPILE)
RERANKER_FUNNEL_RAW = os.environ.get('RERANKER_FUNNEL', '')
RERANKER_FUNNEL = funnel.parse_funnel_config(
    RERANKER_FUNNEL_RAW, primary_model=RERANKER_MODEL, allowed_models=RERANKERS)
# Opt-in multimodal (photo + caption) reranker, co-located on the same single GPU. "off" loads nothing
# and keeps every existing route byte-identical; POST /v1/rerank-multimodal then answers 503.
MM_RERANKERS = {
    'Qwen/Qwen3-VL-Reranker-2B': ('4bd860ac4f15ad1897a214615cccc700f8f71818', 'apache-2.0'),
}
MM_RERANKER_MODEL = os.environ.get('MM_RERANKER_MODEL', 'off')
if MM_RERANKER_MODEL != 'off' and MM_RERANKER_MODEL not in MM_RERANKERS:
    raise ValueError('MM_RERANKER_MODEL must be off or Qwen/Qwen3-VL-Reranker-2B')
MM_RERANKER_ENABLED = MM_RERANKER_MODEL != 'off'
MM_RERANKER_REVISION, MM_RERANKER_LICENSE = MM_RERANKERS.get(MM_RERANKER_MODEL, (None, None))
_MM_PREFIX_CACHE_RAW = os.environ.get('MM_PREFIX_CACHE', '0').strip().lower()
if _MM_PREFIX_CACHE_RAW in ('0', 'off', 'false'):
    MM_PREFIX_CACHE_ENABLED = False
elif _MM_PREFIX_CACHE_RAW in ('1', 'on', 'true'):
    MM_PREFIX_CACHE_ENABLED = True
else:
    raise ValueError('MM_PREFIX_CACHE must be 0/off or 1/on')
MM_PREFIX_CACHE = '1' if MM_PREFIX_CACHE_ENABLED else '0'
MM_IMAGE_MAX_EDGE = core.mm_image_max_edge_from_env(os.environ)
PAIRED_IMAGE_EMBEDDINGS = os.environ.get('PAIRED_IMAGE_EMBEDDINGS', '0')
if PAIRED_IMAGE_EMBEDDINGS not in ('0', '1'):
    raise ValueError('PAIRED_IMAGE_EMBEDDINGS must be 0 or 1')
PRIORITIZE_SEARCH = os.environ.get('INFERENCE_PRIORITIZE_SEARCH', '0')
if PRIORITIZE_SEARCH not in ('0', '1'):
    raise ValueError('INFERENCE_PRIORITIZE_SEARCH must be 0 or 1')
MIN_CONTAINERS, MAX_CONTAINERS = core.validate_container_limits(
    int(os.environ.get('INFERENCE_MIN_CONTAINERS', '1')),
    int(os.environ.get('INFERENCE_MAX_CONTAINERS', '1')))
WARM_WINDOW_UTC = os.environ.get('INFERENCE_WARM_WINDOW_UTC', '').strip()
PREWARM_MINUTES = os.environ.get('INFERENCE_PREWARM_MINUTES', '10')
WARM_WINDOW = _warm_window_from_env(WARM_WINDOW_UTC, PREWARM_MINUTES)
PLACEMENT = {}
if region := os.environ.get('INFERENCE_REGION', '').strip():
    PLACEMENT['region'] = region
if routing_region := os.environ.get('INFERENCE_ROUTING_REGION', '').strip():
    if not all('routing_region' in inspect.signature(decorator).parameters
               for decorator in (modal.App.cls, modal.App.function)):
        raise RuntimeError('INFERENCE_ROUTING_REGION requires Modal SDK 1.4.3 or newer. '
                           'Install the deployment SDK with python -m pip install modal==1.6.1')
    PLACEMENT['routing_region'] = routing_region
MAX_BATCH_TOKENS = 12288  # reranker token budget per forward pass
MAX_BATCH_SIZE = 32


def _packed_batch_limit(key, default, minimum, maximum):
    try:
        limit = int(os.environ.get(key, default))
    except ValueError:
        limit = 0
    if not minimum <= limit <= maximum:
        raise ValueError(f'{key} must be an integer from {minimum} to {maximum}')
    return limit


# Only varlen packing can fit extra sequences without increasing the activation token budget.
PACKED_MAX_BATCH_SIZE = _packed_batch_limit('RERANKER_MAX_BATCH_SIZE', MAX_BATCH_SIZE, 1, 128)
PACKED_MAX_BATCH_TOKENS = _packed_batch_limit(
    'RERANKER_MAX_BATCH_TOKENS', MAX_BATCH_TOKENS, RERANKER_MAX_TOKENS, MAX_BATCH_TOKENS)
STATIC_PREFIX_CACHE_MAX = 8  # bounded LRU of static system+instruction KV caches per reranker
EMBEDDING_VISION_INPUTS = ('pixel_values', 'image_position_ids')

DEPLOY_ENV = {
    'INFERENCE_GPU': GPU,
    'RERANKER_MODEL': RERANKER_MODEL,
    'RERANKER_QUANT': RERANKER_QUANT,
    'RERANKER_ATTN': RERANKER_ATTN,
    'RERANKER_COMPILE': RERANKER_COMPILE,
    'RERANKER_MAX_BATCH_SIZE': str(PACKED_MAX_BATCH_SIZE),
    'RERANKER_MAX_BATCH_TOKENS': str(PACKED_MAX_BATCH_TOKENS),
    'RERANKER_FUNNEL': RERANKER_FUNNEL_RAW,
    'MM_RERANKER_MODEL': MM_RERANKER_MODEL,
    'MM_PREFIX_CACHE': MM_PREFIX_CACHE,
    'MM_IMAGE_MAX_EDGE': str(MM_IMAGE_MAX_EDGE),
    'PAIRED_IMAGE_EMBEDDINGS': PAIRED_IMAGE_EMBEDDINGS,
    'INFERENCE_PRIORITIZE_SEARCH': PRIORITIZE_SEARCH,
    # Preserve raw overrides and let the core supply defaults for omitted keys.
    **{key: os.environ[key] for key in (
        'INFERENCE_SLICE_TARGET_MS',
        'INFERENCE_BULK_TEXT_MAX_ITEMS',
        'INFERENCE_BULK_RPC_LIMIT',
        'MM_ASPECT_VERIFY',
        'MM_ASPECT_TOP_K',
        'MM_ASPECT_IMAGE_EDGE',
        'MM_ASPECT_LAMBDA',
        'MM_ASPECT_THETA',
        'MM_ASPECT_INSTRUCTION',
        'MM_WEAK_CAPTION_IMAGE_ONLY',
    ) if key in os.environ},
}
if EMBEDDER_COMPILE_ENABLED:
    # Opt-in only: the default image environment (and so the default deployment) stays byte-identical.
    DEPLOY_ENV['EMBEDDER_COMPILE'] = EMBEDDER_COMPILE
    DEPLOY_ENV['EMBEDDER_COMPILE_CACHE_VOLUME'] = EMBEDDER_COMPILE_CACHE_VOLUME or 'off'
SCHEDULER_CONFIG = core.scheduler_config_from_env(DEPLOY_ENV)
core.mm_aspect_config_from_env(DEPLOY_ENV)
core.mm_weak_caption_image_only_from_env(DEPLOY_ENV)


def cache_model(model, revision, license_id, local_dir, ignore_patterns=None, allow_patterns=None):
    from huggingface_hub import ModelCard, hf_hub_download, snapshot_download
    card = ModelCard.load(hf_hub_download(model, 'README.md', revision=revision))
    if card.data.license != license_id:
        raise ValueError('pinned model card licence does not match the expected licence')
    snapshot_download(model, revision=revision, local_dir=local_dir,
                      ignore_patterns=ignore_patterns, allow_patterns=allow_patterns)


def _local_files(image):
    for name in ('embedding_api.py', 'reranker_api.py', 'inference_h100_core.py', 'rerank_funnel.py'):
        image = image.add_local_file(ROOT / name, f'/root/{name}', copy=True)
    return image


app = modal.App('quivr-inference')
_cu126_index = 'https://download.pytorch.org/whl/cu126'
# The official FA3 wheel requires Torch >=2.9. Keep its TorchVision and TorchAO builds aligned.
_torch_version, _vision_version, _torchao_version = (
    ('2.9.1+cu126', '0.24.1+cu126', '0.15.0+cu126') if RERANKER_ATTN == 'fa3'
    else ('2.8.0+cu126', '0.23.0+cu126', '0.13.0+cu126')
)
_gpu_packages = [
    f'torch=={_torch_version}', f'torchvision=={_vision_version}',
    'sentence-transformers==6.1.0', 'transformers==5.19.0', 'sentencepiece==0.2.1', 'pillow==13.0.0',
]
_abi_checks = [
    'import torch, torchvision, transformers, sentence_transformers',
    'from transformers import PreTrainedModel',
    f'assert torch.__version__ == {_torch_version!r}, torch.__version__',
    f'assert torchvision.__version__ == {_vision_version!r}, torchvision.__version__',
]
if RERANKER_QUANT == 'fp8':
    _gpu_packages.append(f'torchao=={_torchao_version}')
    _abi_checks.extend([
        'import torchao',
        'from torchao.quantization import Float8DynamicActivationFloat8WeightConfig, PerTensor, quantize_',
        # TorchAO can swallow native extension load errors.
        'from pathlib import Path',
        'libraries = {str(path.resolve()) for path in Path(torchao.__file__).parent.glob("_C*.so")}',
        'assert libraries and libraries <= torch.ops.loaded_libraries, "TorchAO native libraries failed to load"',
    ])
if RERANKER_ATTN == 'fa2':
    # Use the upstream binary for Python 3.12, Torch 2.8 (C++11 ABI), and CUDA 12.
    _gpu_packages.append(
        'flash-attn @ https://github.com/Dao-AILab/flash-attention/releases/download/v2.8.3/'
        'flash_attn-2.8.3+cu12torch2.8cxx11abiTRUE-cp312-cp312-linux_x86_64.whl'
        '#sha256=f25da18657a87fc83dc1bfb8b7751b82246e9db355510226b674fd437c34b5fb'
    )
    _abi_checks.append('import flash_attn')
elif RERANKER_ATTN == 'fa3':
    # The wheel ships the native interface Transformers imports, so it works offline.
    _gpu_packages.append(
        f'flash-attn-3 @ {_cu126_index}/flash_attn_3-3.0.1-cp310-abi3-manylinux_2_28_x86_64.whl'
        '#sha256=ad5a4df356a786e817dd2ba2e63bb6406dc13d1695fae0b6ba090b8968832ad9'
    )
    _abi_checks.extend([
        'import flash_attn_interface',
        'from flash_attn_interface import flash_attn_func, flash_attn_varlen_func, flash_attn_with_kvcache',
    ])
_gpu_image = (
    modal.Image.debian_slim(python_version='3.12')
    # Resolve the optional wheels together with both explicit Torch-family pins.
    .pip_install(*_gpu_packages, extra_index_url=_cu126_index)
    .run_commands(f'HF_HUB_OFFLINE=1 TRANSFORMERS_OFFLINE=1 python -c {shlex.quote("; ".join(_abi_checks))}')
)
gpu_image = (
    _local_files(_gpu_image)
    .env({'HF_HOME': '/opt/huggingface', 'HF_HUB_DISABLE_TELEMETRY': '1', 'TOKENIZERS_PARALLELISM': 'false'})
    .run_function(cache_model, args=(EMBEDDER[0], EMBEDDER[1], EMBEDDER[2], '/models/embedder',
                                     ['*.bin', '*.h5', '*.msgpack', '*.ot', 'onnx/*']))
    .run_function(cache_model, args=(RERANKER_MODEL, RERANKER_REVISION, RERANKER_LICENSE, '/models/reranker',
                                     None, ['README.md', '*.json', '*.txt', '*.model', '*.safetensors']))
    )
if RERANKER_FUNNEL is not None:
    gpu_image = gpu_image.run_function(
        cache_model, args=(RERANKER_FUNNEL.model, RERANKER_FUNNEL.revision, RERANKER_FUNNEL.license_id,
                           '/models/funnel_reranker', None,
                           ['README.md', '*.json', '*.txt', '*.model', '*.safetensors']))
if MM_RERANKER_ENABLED:
    gpu_image = gpu_image.run_function(
        cache_model, args=(MM_RERANKER_MODEL, MM_RERANKER_REVISION, MM_RERANKER_LICENSE, '/models/mm_reranker',
                           None, ['README.md', '*.json', '*.txt', '*.jinja', '*.safetensors', '1_LogitScore/*']))
gpu_image = gpu_image.env({
    'HF_HUB_OFFLINE': '1', 'TRANSFORMERS_OFFLINE': '1', 'TOKENIZERS_PARALLELISM': 'true',
    **DEPLOY_ENV,
})
# Persistent Inductor cache, mounted only when EMBEDDER_COMPILE is on and a volume is configured.
INFERENCE_VOLUMES = {}
EMBEDDER_COMPILE_OPTIONS = {}
inductor_cache_volume = None
if EMBEDDER_COMPILE_ENABLED:
    # Cold compile runs inside the enter hook; give it room beyond the 90 s request timeout.
    EMBEDDER_COMPILE_OPTIONS['startup_timeout'] = EMBEDDER_COMPILE_STARTUP_TIMEOUT
if EMBEDDER_COMPILE_CACHE_VOLUME is not None:
    inductor_cache_volume = modal.Volume.from_name(EMBEDDER_COMPILE_CACHE_VOLUME, create_if_missing=True)
    INFERENCE_VOLUMES[INDUCTOR_CACHE_MOUNT] = inductor_cache_volume
    EMBEDDER_COMPILE_OPTIONS['volumes'] = INFERENCE_VOLUMES
    gpu_image = gpu_image.env(_inductor_cache_env(INDUCTOR_CACHE_MOUNT))


def _cache_seq_length(cache):
    if hasattr(cache, 'get_seq_length'):
        return cache.get_seq_length()
    layers = getattr(cache, 'layers', None)
    if layers and getattr(layers[0], 'keys', None) is not None:
        return layers[0].keys.shape[-2]
    if isinstance(cache, tuple) and cache and isinstance(cache[0], tuple) and cache[0]:
        return cache[0][0].shape[-2]
    return None


def _expand_prefix_cache(base_cache, batch_size):
    """Build a zero-deepcopy batch view of `base_cache` (batch=1 -> batch=`batch_size`).

    `DynamicCache` layers append suffix keys/values via `torch.cat`, which reads stride-0
    `.expand(...)` views directly into the output buffer without mutating `base_cache`.
    """
    import copy
    if base_cache is None or batch_size < 1:
        return None
    layers = getattr(base_cache, 'layers', None)
    if layers is not None:
        if not layers:
            return None
        expanded_layers = []
        for layer in layers:
            if getattr(layer, 'is_sliding', False) or getattr(layer, 'max_cache_len', None) is not None:
                return None
            keys = getattr(layer, 'keys', None)
            values = getattr(layer, 'values', None)
            if keys is None or values is None or keys.shape[0] != 1 or values.shape[0] != 1:
                return None
            new_layer = copy.copy(layer)
            if batch_size > 1:
                new_layer.keys = keys.expand(batch_size, *keys.shape[1:])
                new_layer.values = values.expand(batch_size, *values.shape[1:])
            expanded_layers.append(new_layer)
        cache = copy.copy(base_cache)
        cache.layers = expanded_layers
        return cache
    key_cache = getattr(base_cache, 'key_cache', None)
    value_cache = getattr(base_cache, 'value_cache', None)
    if key_cache is not None and value_cache is not None:
        if not key_cache or len(key_cache) != len(value_cache):
            return None
        if any(k is None or v is None or k.shape[0] != 1 or v.shape[0] != 1
               for k, v in zip(key_cache, value_cache)):
            return None
        cache = copy.copy(base_cache)
        cache.key_cache = [k.expand(batch_size, *k.shape[1:]) for k in key_cache]
        cache.value_cache = [v.expand(batch_size, *v.shape[1:]) for v in value_cache]
        return cache
    if isinstance(base_cache, tuple):
        if not base_cache or any(
                not isinstance(layer, tuple) or not layer or any(t.shape[0] != 1 for t in layer)
                for layer in base_cache):
            return None
        return tuple(tuple(t.expand(batch_size, *t.shape[1:]) for t in layer) for layer in base_cache)
    return None


def _pin_memory(value):
    """Pin CPU tensors in nested structures so CUDA H2D transfers run asynchronously via DMA."""
    import collections.abc
    try:
        import torch
    except ImportError:
        return value
    if isinstance(value, torch.Tensor):
        device = getattr(value, 'device', None)
        if device is None or getattr(device, 'type', 'cpu') == 'cpu':
            pin = getattr(value, 'pin_memory', None)
            is_pinned = getattr(value, 'is_pinned', None)
            if callable(pin) and not (callable(is_pinned) and is_pinned()):
                try:
                    return pin()
                except RuntimeError:
                    return value
        return value
    if isinstance(value, collections.abc.Mapping):
        return {key: _pin_memory(item) for key, item in value.items()}
    if isinstance(value, list):
        return [_pin_memory(item) for item in value]
    if isinstance(value, tuple):
        return tuple(_pin_memory(item) for item in value)
    return value


def _to_cuda_bf16(value):
    """Move tensors (in nested mappings, lists and tuples) to CUDA, preserving input dtypes.

    Floating inputs such as `pixel_values` stay float32 on H2D (matching `SentenceTransformer.encode`)
    so the vision encoder casts internally without quantizing normalized pixels before patch
    projection; verified on H100 to lift joint text+image cosine parity from 0.99982 to 0.999999.
    """
    import collections.abc

    import torch
    if isinstance(value, torch.Tensor):
        return value.to('cuda', non_blocking=True)
    if isinstance(value, collections.abc.Mapping):
        return {key: _to_cuda_bf16(item) for key, item in value.items()}
    if isinstance(value, list):
        return [_to_cuda_bf16(item) for item in value]
    if isinstance(value, tuple):
        return tuple(_to_cuda_bf16(item) for item in value)
    return value


def _tensor_rows_2d(value):
    """Return `value` as a list of integer rows if it is a 2D sequence/tensor, else None."""
    if value is None or isinstance(value, (str, bytes)):
        return None
    tolist = getattr(value, 'tolist', None)
    rows = tolist() if callable(tolist) else value
    if (not isinstance(rows, list) or not rows
            or any(not isinstance(row, list) or not row for row in rows)
            or any(not isinstance(elem, int) or isinstance(elem, bool) for row in rows for elem in row)):
        return None
    return rows


def _mm_vision_stop_token_ids(model, processor):
    """All vision/image/video special token ids that must never enter a shared text KV prefix."""
    stop = set()
    config = getattr(model, 'config', None)
    for attr in ('image_token_id', 'video_token_id', 'vision_start_token_id',
                 'vision_end_token_id', 'vision_token_id'):
        token_id = getattr(config, attr, None)
        if type(token_id) is int:
            stop.add(token_id)
    tokenizer = getattr(processor, 'tokenizer', None)
    convert = getattr(tokenizer, 'convert_tokens_to_ids', None)
    if callable(convert):
        unk_id = getattr(tokenizer, 'unk_token_id', None)
        for token in ('<|vision_start|>', '<|vision_end|>', '<|image_pad|>', '<|video_pad|>'):
            try:
                token_id = convert(token)
            except Exception:  # noqa: BLE001 - best-effort special-token lookup
                continue
            if type(token_id) is int and token_id >= 0 and token_id != unk_id:
                stop.add(token_id)
    return stop


def _strip_left_padded_prefix(features, prefix_len, expected_prefix_ids=None):
    """Strip `prefix_len` real prefix tokens per left-padded row, keeping vision tensors intact."""
    try:
        import torch
    except ImportError:
        return None

    input_ids = features.get('input_ids')
    attention_mask = features.get('attention_mask')
    id_rows = _tensor_rows_2d(input_ids)
    mask_rows = _tensor_rows_2d(attention_mask)
    if id_rows is None or mask_rows is None or len(id_rows) != len(mask_rows):
        return None
    checked = core.left_padded_suffix_gather_indices(mask_rows, prefix_len)
    if checked is None:
        return None
    pad_lengths, gather_rows = checked
    if expected_prefix_ids is not None:
        if len(expected_prefix_ids) != prefix_len:
            return None
        for row, pad_len in zip(id_rows, pad_lengths):
            if row[pad_len:pad_len + prefix_len] != expected_prefix_ids:
                return None
    seq_len = len(id_rows[0])
    gather_index = torch.tensor(gather_rows, dtype=torch.long, device=getattr(input_ids, 'device', None))
    suffix = dict(features)
    for key in ('input_ids', 'attention_mask', 'mm_token_type_ids', 'token_type_ids'):
        tensor = features.get(key)
        if tensor is None:
            continue
        shape = getattr(tensor, 'shape', None)
        if shape is None or len(shape) != 2 or tuple(shape) != (len(id_rows), seq_len):
            if key in ('input_ids', 'attention_mask'):
                return None
            continue
        suffix[key] = tensor.gather(1, gather_index)
    return suffix


def _get_or_build_static_prefix_cache(cache_store, model, static_ids):
    """Fetch or compute the batch=1 KV cache for static `static_ids` (bounded LRU)."""
    import torch

    key = tuple(static_ids)
    cached = cache_store.get(key)
    if cached is not None:
        cache_store.move_to_end(key)
        return cached
    ids_tensor = torch.tensor([list(static_ids)], dtype=torch.long, device='cuda')
    try:
        out = model(input_ids=ids_tensor, use_cache=True, logits_to_keep=1)
    finally:
        _clear_model_rope_deltas(model)
    base_cache = getattr(out, 'past_key_values', None)
    if base_cache is None or _cache_seq_length(base_cache) != len(static_ids):
        yield
        return None
    cache_store[key] = base_cache
    while len(cache_store) > STATIC_PREFIX_CACHE_MAX:
        cache_store.popitem(last=False)
    del out
    yield
    return base_cache


def _clear_model_rope_deltas(model):
    inner = getattr(model, 'model', None)
    if inner is not None and hasattr(inner, 'rope_deltas'):
        inner.rope_deltas = None


def _is_mrope_model(model):
    """True for Qwen3-VL-style M-RoPE models that expect 4-channel `(4, B, S)` position_ids."""
    inner = getattr(model, 'model', None)
    return (hasattr(inner, 'get_rope_index') or hasattr(model, 'get_rope_index')
            or hasattr(inner, 'rope_deltas'))


def _build_prefix_cache_from_ids(model, cache_store, prefix_ids, static_ids=None, *, multimodal=False):
    """Build batch=1 KV cache for `prefix_ids`, reusing cached `static_ids` KV when it matches."""
    import torch

    _clear_model_rope_deltas(model)
    prefix_len = len(prefix_ids)
    if prefix_len <= 0:
        return 0, None
    use_mrope = multimodal or _is_mrope_model(model)
    try:
        if (static_ids and len(static_ids) <= prefix_len
                and list(prefix_ids[:len(static_ids)]) == list(static_ids)):
            static_cache = yield from _get_or_build_static_prefix_cache(cache_store, model, static_ids)
            _clear_model_rope_deltas(model)
            if static_cache is not None:
                if len(static_ids) == prefix_len:
                    return prefix_len, static_cache
                seed_cache = _expand_prefix_cache(static_cache, 1)
                if seed_cache is not None:
                    delta_ids = torch.tensor([list(prefix_ids[len(static_ids):])], dtype=torch.long, device='cuda')
                    full_mask = torch.ones((1, prefix_len), dtype=torch.long, device='cuda')
                    text_positions = torch.arange(len(static_ids), prefix_len, dtype=torch.long,
                                                  device='cuda').unsqueeze(0)
                    # Qwen3-VL requires explicit 4-channel (4, 1, delta_len) position_ids so
                    # extending seed_cache never consumes stale rope_deltas from prior calls.
                    position_ids = text_positions.unsqueeze(0).expand(4, -1, -1) if use_mrope else text_positions
                    out = model(input_ids=delta_ids, attention_mask=full_mask, position_ids=position_ids,
                                past_key_values=seed_cache, use_cache=True, logits_to_keep=1)
                    extended = getattr(out, 'past_key_values', None)
                    del out, seed_cache
                    _clear_model_rope_deltas(model)
                    yield
                    if extended is not None and _cache_seq_length(extended) == prefix_len:
                        return prefix_len, extended
    except (RuntimeError, ValueError, TypeError, IndexError, KeyError, AttributeError):
        _clear_model_rope_deltas(model)
        yield
    try:
        _clear_model_rope_deltas(model)
        ids_tensor = torch.tensor([list(prefix_ids)], dtype=torch.long, device='cuda')
        out = model(input_ids=ids_tensor, use_cache=True, logits_to_keep=1)
        _clear_model_rope_deltas(model)
        base_cache = getattr(out, 'past_key_values', None)
        del out
        yield
        if base_cache is None or _cache_seq_length(base_cache) != prefix_len:
            return 0, None
        return prefix_len, base_cache
    except (RuntimeError, ValueError, TypeError, IndexError, KeyError, AttributeError):
        _clear_model_rope_deltas(model)
        yield
        return 0, None


def _compute_mm_position_ids(model, suffix_features, prefix_len, full_mask):
    """Compute exact 4-channel `(4, B, S)` position_ids for Qwen3-VL suffix tokens after a text prefix."""
    import torch

    suffix_ids = suffix_features['input_ids']
    suffix_mask = suffix_features['attention_mask']
    text_positions = full_mask.long().cumsum(-1) - 1
    text_positions.masked_fill_(full_mask == 0, 1)
    text_positions = text_positions[:, prefix_len:]
    image_grid_thw = suffix_features.get('image_grid_thw')
    video_grid_thw = suffix_features.get('video_grid_thw')
    if image_grid_thw is not None or video_grid_thw is not None:
        rope_owner = getattr(model, 'model', None)
        get_rope_index = getattr(rope_owner, 'get_rope_index', None) or getattr(model, 'get_rope_index', None)
        if get_rope_index is None:
            return None
        rope_kwargs = {'attention_mask': suffix_mask}
        if image_grid_thw is not None:
            rope_kwargs['image_grid_thw'] = image_grid_thw
        if video_grid_thw is not None:
            rope_kwargs['video_grid_thw'] = video_grid_thw
        if 'mm_token_type_ids' in suffix_features and suffix_features['mm_token_type_ids'] is not None:
            try:
                params = inspect.signature(get_rope_index).parameters
            except (TypeError, ValueError):
                params = {}
            if 'mm_token_type_ids' in params:
                rope_kwargs['mm_token_type_ids'] = suffix_features['mm_token_type_ids']
        rope_out = get_rope_index(suffix_ids, **rope_kwargs)
        vision_positions = rope_out[0] if isinstance(rope_out, tuple) else rope_out
        if getattr(vision_positions, 'ndim', None) != 3 or vision_positions.shape[0] != 3:
            return None
        target_device = getattr(text_positions, 'device', None)
        if target_device is not None and getattr(vision_positions, 'device', None) != target_device:
            vision_positions = vision_positions.to(target_device)
        # Prefix is pure text: every active suffix token shifts by (+prefix_len, +prefix_len, +prefix_len).
        shift = suffix_mask.unsqueeze(0).to(vision_positions.dtype) * prefix_len
        vision_positions = vision_positions + shift
    else:
        vision_positions = text_positions.unsqueeze(0).expand(3, -1, -1)
    return torch.cat([text_positions.unsqueeze(0), vision_positions], dim=0)


def _pinned_left_pad(batch_inputs, pad_token_id):
    """Left-pad `input_ids` rows into pinned `input_ids`/`attention_mask` tensors without a tokenizer.

    Byte-identical to `tokenizer.pad(..., padding=True, return_tensors='pt')` for a left-padding
    tokenizer, but needs no tokenizer lock, so the GPU thread can build Stage-2 batches without
    contending with the CPU prefetch threads.
    """
    import torch

    rows = [list(pair['input_ids']) for pair in batch_inputs]
    width = max(len(row) for row in rows)
    input_ids = [[pad_token_id] * (width - len(row)) + row for row in rows]
    attention_mask = [[0] * (width - len(row)) + [1] * len(row) for row in rows]
    return {
        'input_ids': _pin_memory(torch.tensor(input_ids, dtype=torch.long)),
        'attention_mask': _pin_memory(torch.tensor(attention_mask, dtype=torch.long)),
    }


def _pack_score_inputs(batch_inputs):
    """Build pinned 1-row FlashAttention varlen tensors (`cu_seqlens` + `position_ids` resets)."""
    import torch
    from reranker_api import pack_sequence_metadata

    meta = pack_sequence_metadata([pair['input_ids'] for pair in batch_inputs])
    int32 = getattr(torch, 'int32', torch.long)
    cu_seqlens = _pin_memory(torch.tensor(meta['cu_seqlens'], dtype=int32))
    return {
        'input_ids': _pin_memory(torch.tensor([meta['input_ids']], dtype=torch.long)),
        'position_ids': _pin_memory(torch.tensor([meta['position_ids']], dtype=torch.long)),
        'cu_seq_lens_q': cu_seqlens,
        'max_length_q': meta['max_seqlen'],
        'max_length_k': meta['max_seqlen'],
        'last_token_indices': _pin_memory(torch.tensor(meta['last_token_indices'], dtype=torch.long)),
        'last_token_list': meta['last_token_indices'],
        'num_seqs': len(batch_inputs),
        'total_tokens': len(meta['input_ids']),
    }


def _warmup_reranker(model, *, attn_mode='sdpa', max_tokens=RERANKER_MAX_TOKENS,
                     buckets=funnel.RERANKER_WARMUP_BUCKETS, pad_token_id=0):
    """Warm up representative bucket lengths at container load so compile cost never hits live L0."""
    import torch

    int32 = getattr(torch, 'int32', torch.long)
    with torch.inference_mode():
        for length in buckets:
            if length > max_tokens or length < 2:
                continue
            if attn_mode in ('fa2', 'fa3'):
                first = length // 2
                second = length - first
                packed = _to_cuda_bf16({
                    'input_ids': torch.tensor([[pad_token_id] * length], dtype=torch.long),
                    'position_ids': torch.tensor([list(range(first)) + list(range(second))], dtype=torch.long),
                    'cu_seq_lens_q': torch.tensor([0, first, length], dtype=int32),
                    'last_token_indices': torch.tensor([first - 1, length - 1], dtype=torch.long),
                })
                model(
                    input_ids=packed['input_ids'],
                    position_ids=packed['position_ids'],
                    cu_seq_lens_q=packed['cu_seq_lens_q'],
                    cu_seq_lens_k=packed['cu_seq_lens_q'],
                    max_length_q=max(first, second),
                    max_length_k=max(first, second),
                    use_cache=False,
                    logits_to_keep=packed['last_token_indices'],
                )
            else:
                padded = _to_cuda_bf16({
                    'input_ids': torch.tensor([[pad_token_id] * length, [pad_token_id] * length], dtype=torch.long),
                    'attention_mask': torch.ones((2, length), dtype=torch.long),
                })
                model(**padded, use_cache=False, logits_to_keep=1)
    cuda = getattr(torch, 'cuda', None)
    if cuda is not None and callable(getattr(cuda, 'is_available', None)) and cuda.is_available():
        synchronize = getattr(cuda, 'synchronize', None)
        if callable(synchronize):
            synchronize()


# One container, one CUDA context, many concurrent requests: a single scheduler thread owns the GPU.
@app.cls(image=gpu_image, gpu=GPU, cpu=8, memory=32768, timeout=90,
         min_containers=0 if WARM_WINDOW else MIN_CONTAINERS, max_containers=MAX_CONTAINERS,
         scaledown_window=300,
         **EMBEDDER_COMPILE_OPTIONS, **PLACEMENT)
@modal.concurrent(max_inputs=256)
class Inference:
    @modal.enter()
    def load(self):
        self._gpu_worker_start_time = time.time()
        self._gpu_worker_started = time.monotonic()
        if EMBEDDER_COMPILE_CACHE_VOLUME is not None:
            # Before torch is imported, so Inductor reads the persistent cache location.
            _configure_inductor_cache(os.environ, INDUCTOR_CACHE_MOUNT)
        import concurrent.futures

        import torch
        from huggingface_hub import ModelCard
        from sentence_transformers import SentenceTransformer
        from transformers import AutoModelForCausalLM, AutoTokenizer
        from reranker_api import QWEN_PREFIX, QWEN_SUFFIX

        for directory, license_id in (('/models/embedder', EMBEDDER[2]), ('/models/reranker', RERANKER_LICENSE)):
            if ModelCard.load(f'{directory}/README.md').data.license != license_id:
                raise ValueError('baked model card licence does not match the expected licence')
        # The embedder is BF16 only: cosine fidelity against the BF16 reference must stay >= 0.9999.
        # The torchvision image-processor backend cut CPU preprocess by 38% (bs=16 images, H100) with
        # BF16 cosine >= 0.999999 against the PIL default and no cold-start cost.
        self.embedder = SentenceTransformer('/models/embedder', device='cuda', local_files_only=True,
                                            config_kwargs={'audio_config': None},
                                            model_kwargs={'dtype': torch.bfloat16},
                                            processor_kwargs={'backend': 'torchvision'})
        self.embedder.to(dtype=torch.bfloat16)
        torch.set_float32_matmul_precision('high')
        if EMBEDDER_COMPILE_ENABLED:
            # Opt-in, BF16 only, dynamic=True; warmed up at the end of this hook (see _warmup_embedder).
            compile_embedder(self.embedder, EMBEDDER_COMPILE)
        self.tokenizer = AutoTokenizer.from_pretrained('/models/reranker', local_files_only=True,
                                                       trust_remote_code=False)
        self.tokenizer.padding_side = 'left'
        # Separate CPU tokenizer instance for L1 /v1/classify so L1 bursts never lock-contend with L0 /rerank.
        self.classify_tokenizer = AutoTokenizer.from_pretrained('/models/reranker', local_files_only=True,
                                                                trust_remote_code=False)
        self.classify_tokenizer.padding_side = 'left'
        self.prefix = self.tokenizer.encode(QWEN_PREFIX, add_special_tokens=False)
        self.suffix = self.tokenizer.encode(QWEN_SUFFIX, add_special_tokens=False)
        self.label_ids = [self.tokenizer.convert_tokens_to_ids(label) for label in ('no', 'yes')]
        reranker_kwargs = {
            'local_files_only': True,
            'trust_remote_code': False,
            'use_safetensors': True,
            'dtype': torch.bfloat16,
        }
        attn_impl = RERANKER_ATTN_IMPLEMENTATIONS[RERANKER_ATTN]
        if attn_impl is not None:
            reranker_kwargs['attn_implementation'] = attn_impl
        self.reranker = AutoModelForCausalLM.from_pretrained('/models/reranker', **reranker_kwargs).to('cuda').eval()
        if RERANKER_QUANT == 'fp8':
            # Use PerTensor() (NEVER PerRow(), which caused NaNs on 88.3% of Qwen3-VL pairs
            # and under torch.compile(Qwen3-Reranker-4B) in live 1x H100 bakeoff).
            from torchao.quantization import Float8DynamicActivationFloat8WeightConfig, PerTensor, quantize_
            quantize_(self.reranker, Float8DynamicActivationFloat8WeightConfig(granularity=PerTensor()),
                      filter_fn=lambda module, name: isinstance(module, torch.nn.Linear) and 'lm_head' not in name)
        if RERANKER_COMPILE_ENABLED:
            # Quantize BEFORE regional compile (mode='default', dynamic=True) so Inductor fuses FP8
            # activation scaling with _scaled_mm; also speeds up BF16 K=20 by -36.5% (70.6 ms on H100).
            funnel.compile_decoder_layers(self.reranker, mode='default', dynamic=True)
            pad_id = getattr(self.tokenizer, 'pad_token_id', None)
            _warmup_reranker(self.reranker, attn_mode=RERANKER_ATTN, max_tokens=RERANKER_MAX_TOKENS,
                             pad_token_id=0 if pad_id is None else pad_id)
        self.funnel_reranker = self.funnel_tokenizer = None
        self.funnel_prefix = self.funnel_suffix = self.funnel_label_ids = None
        self._funnel_metrics = None
        if RERANKER_FUNNEL is not None:
            self._load_funnel_reranker()
        self.mm_reranker = self.mm_processor = None
        if MM_RERANKER_ENABLED:
            self._load_mm_reranker()
        self.embed_tokenizer = getattr(self.embedder, 'tokenizer', None)
        self.gpu_thread = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='cuda')
        self._init_preprocess_worker()
        self.frontend = None
        if EMBEDDER_COMPILE_ENABLED:
            self._warmup_embedder()

    def _warmup_embedder(self):
        """Compile the embedder at load (q1, then b8) so no request ever pays the cold compile.

        Runs through `_run_slice`, the exact live path (inference_mode, preprocessing, H2D), so the
        dynamo guards match live traffic. Then persists the Inductor cache when a volume is mounted.
        """
        import torch

        started = time.monotonic()
        for count in (1, 8):
            texts = [EMBEDDER_WARMUP_TEXTS[index % len(EMBEDDER_WARMUP_TEXTS)] for index in range(count)]
            rows = self._run_slice('embed', ('text',), texts)
            if len(rows) != count:
                raise RuntimeError('embedder warmup returned an unexpected number of rows')
        cuda = getattr(torch, 'cuda', None)
        if cuda is not None and callable(getattr(cuda, 'is_available', None)) and cuda.is_available():
            cuda.synchronize()
        print(f'embedder compile={EMBEDDER_COMPILE} warmup {time.monotonic() - started:.1f}s', file=sys.stderr)
        if inductor_cache_volume is not None:
            try:
                inductor_cache_volume.commit()
            except Exception as error:  # a cache we cannot persist must never stop serving
                print(f'inductor cache commit failed: {error!r}', file=sys.stderr)

    def _load_funnel_reranker(self):
        """Co-load the compact Stage-1 funnel reranker (e.g. Qwen3-Reranker-0.6B, ~1.2 GB bf16)."""
        import torch
        from huggingface_hub import ModelCard
        from transformers import AutoModelForCausalLM, AutoTokenizer
        from reranker_api import QWEN_PREFIX, QWEN_SUFFIX

        directory = '/models/funnel_reranker'
        if ModelCard.load(f'{directory}/README.md').data.license != RERANKER_FUNNEL.license_id:
            raise ValueError('baked model card licence does not match the expected licence')
        funnel_tokenizer = AutoTokenizer.from_pretrained(directory, local_files_only=True,
                                                         trust_remote_code=False)
        funnel_tokenizer.padding_side = 'left'
        funnel_prefix = funnel_tokenizer.encode(QWEN_PREFIX, add_special_tokens=False)
        funnel_suffix = funnel_tokenizer.encode(QWEN_SUFFIX, add_special_tokens=False)
        funnel_label_ids = [funnel_tokenizer.convert_tokens_to_ids(label) for label in ('no', 'yes')]
        self._bind_funnel_tokenizer(funnel_tokenizer, funnel_prefix, funnel_suffix, funnel_label_ids)
        # Stage-1 funnel model stays BF16 (~1.2 GB) so candidate selection has zero quantization drift.
        model_kwargs = {
            'local_files_only': True,
            'trust_remote_code': False,
            'use_safetensors': True,
            'dtype': torch.bfloat16,
        }
        attn_impl = RERANKER_ATTN_IMPLEMENTATIONS[RERANKER_ATTN]
        if attn_impl is not None:
            model_kwargs['attn_implementation'] = attn_impl
        self.funnel_reranker = AutoModelForCausalLM.from_pretrained(directory, **model_kwargs).to('cuda').eval()
        if RERANKER_COMPILE_ENABLED:
            funnel.compile_decoder_layers(self.funnel_reranker, mode='default', dynamic=True)
            pad_id = getattr(self.funnel_tokenizer, 'pad_token_id', None)
            _warmup_reranker(self.funnel_reranker, attn_mode=RERANKER_ATTN, max_tokens=RERANKER_FUNNEL.max_tokens,
                             pad_token_id=0 if pad_id is None else pad_id)
        self._funnel_metrics = funnel.FunnelMetrics()

    def _bind_funnel_tokenizer(self, tokenizer, prefix, suffix, label_ids):
        """Bind the Stage-1 tokenizer, reusing `self.tokenizer` when both are provably identical.

        Qwen3-Reranker-0.6B and -4B ship the same tokenizer (vocab, specials, prompt prefix/suffix,
        yes/no label ids, `tokenizer.json`), so sharing the instance lets `_prepare_score_request`
        tokenize each funnel request once instead of twice. Any difference keeps them separate.
        """
        primary = getattr(self, 'tokenizer', None)
        shared = primary is not None and funnel.tokenizers_shareable(
            primary, tokenizer,
            primary_ids=(self.prefix, self.suffix, self.label_ids),
            candidate_ids=(prefix, suffix, label_ids))
        if shared:
            self.funnel_tokenizer = primary
            self.funnel_prefix, self.funnel_suffix = self.prefix, self.suffix
            self.funnel_label_ids = list(self.label_ids)
        else:
            self.funnel_tokenizer = tokenizer
            self.funnel_prefix, self.funnel_suffix, self.funnel_label_ids = prefix, suffix, label_ids
        self.funnel_tokenizer_shared = shared
        return shared

    def _load_mm_reranker(self):
        """Load the opt-in VL reranker next to the embedder and text reranker (same CUDA context)."""
        import json

        import torch
        from huggingface_hub import ModelCard
        from transformers import AutoModelForImageTextToText, AutoProcessor
        directory = '/models/mm_reranker'
        if ModelCard.load(f'{directory}/README.md').data.license != MM_RERANKER_LICENSE:
            raise ValueError('baked model card licence does not match the expected licence')
        try:
            self.mm_processor = AutoProcessor.from_pretrained(directory, local_files_only=True,
                                                              backend='torchvision')
        except (TypeError, ValueError, ImportError):
            self.mm_processor = AutoProcessor.from_pretrained(directory, local_files_only=True)
        self.mm_processor.tokenizer.padding_side = 'left'
        vocab = self.mm_processor.tokenizer.get_vocab()
        core.check_mm_label_ids(vocab.get('yes'), vocab.get('no'))
        score_config = pathlib.Path(directory, '1_LogitScore', 'config.json')
        if score_config.exists():
            core.check_mm_logit_score_config(json.loads(score_config.read_text()))
        self.mm_reranker = AutoModelForImageTextToText.from_pretrained(
            directory, local_files_only=True, use_safetensors=True, dtype=torch.bfloat16,
            attn_implementation='sdpa').to('cuda').eval()

    def _init_preprocess_worker(self):
        """Dedicated CPU preprocess threads (embed prefetch + L0 rerank + L1 classify + VL) off GPU."""
        import concurrent.futures
        import threading
        self.cpu_thread = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='preprocess')
        self.preprocess_lock = threading.Lock()  # held by the CPU prefetch while it preprocesses
        self.score_cpu_thread = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='score_prep')
        self.score_preprocess_lock = threading.Lock()
        self.classify_cpu_thread = concurrent.futures.ThreadPoolExecutor(
            max_workers=1, thread_name_prefix='classify_prep')
        self.classify_preprocess_lock = threading.Lock()
        self.mm_cpu_thread = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='mm_prep')
        self.mm_preprocess_lock = threading.Lock()
        self._static_prefix_caches = collections.OrderedDict()
        self._funnel_static_prefix_caches = collections.OrderedDict()
        self._mm_static_prefix_caches = collections.OrderedDict()
        self._static_prefix_ids = {}
        self._funnel_static_prefix_ids = {}
        self._mm_static_prefix_ids = {}

    def _frontend(self):
        import asyncio
        if self.frontend is None:
            loop = asyncio.get_running_loop()

            async def execute(piece):
                return await loop.run_in_executor(self.gpu_thread, self._run_slice, piece.kind, piece.key,
                                                  piece.payloads, piece.prepared)

            async def prefetch(piece):
                return await loop.run_in_executor(self.cpu_thread, self._prefetch_slice, piece.key[0],
                                                  piece.payloads)

            prepare_score = None
            if getattr(self, 'tokenizer', None) is not None and hasattr(self, 'score_cpu_thread'):
                classify_pool = getattr(self, 'classify_cpu_thread', self.score_cpu_thread)

                async def prepare_score(score):
                    # Separate L1 /v1/classify (elastic != None) from L0 /rerank so L1 bursts never
                    # head-of-line block L0 CPU tokenization.
                    pool = classify_pool if score.elastic is not None else self.score_cpu_thread
                    return await loop.run_in_executor(pool, self._prepare_score_request, score)

            prepare_mm_score = None
            if getattr(self, 'mm_processor', None) is not None and hasattr(self, 'mm_cpu_thread'):
                async def prepare_mm_score(score):
                    return await loop.run_in_executor(self.mm_cpu_thread, self._prepare_mm_request, score)

            self.frontend = core.InferenceFrontend(execute, estimate_tokens=core.estimate_tokens_by_bytes,
                                                   config=SCHEDULER_CONFIG,
                                                   prefetch=prefetch, prepare_score=prepare_score,
                                                   prepare_mm_score=prepare_mm_score)
        return self.frontend

    def _estimate_tokens(self, texts):
        return core.estimate_tokens_by_bytes(texts)

    # ---- CPU preprocess threads: tokenization and image patching, never CUDA ----------------

    @staticmethod
    def _embed_payloads(modality, payloads):
        if modality == 'joint':
            # `text` strictly before `image`: the prompt tokens follow <bos> (the legacy contract).
            return [{'text': payload['text'], 'image': payload['image']} for payload in payloads]
        return payloads

    def _preprocess(self, modality, payloads):
        """CPU features (a mapping of tensors) for the embedder, or None to fall back to `encode`.

        Runs on the CPU prefetch thread or inline on the GPU thread; it never touches CUDA.
        """
        import collections.abc
        preprocess = getattr(self.embedder, 'preprocess', None)
        if modality == 'text' and preprocess is None:
            preprocess = self.embedder.tokenize
        if preprocess is None:
            return None
        try:
            features = preprocess(payloads)
        except (TypeError, ValueError, KeyError, AttributeError, NotImplementedError):
            if modality == 'text':
                raise
            return None
        if not isinstance(features, collections.abc.Mapping):
            if modality == 'text':
                raise RuntimeError('unexpected text features')
            return None
        return features

    def _prepare_embedding_pair(self, payloads, preprocess):
        import torch

        pure = preprocess('image', [item['image'] for item in payloads])
        joint = preprocess('joint', self._embed_payloads('joint', payloads))
        if pure is None or joint is None:
            raise RuntimeError('paired embeddings require direct multimodal preprocessing')
        for name in EMBEDDING_VISION_INPUTS:
            left, right = pure[name], joint[name]
            if (left.shape != right.shape or left.shape[0] != len(payloads)
                    or left.dtype != right.dtype or not torch.equal(left, right)):
                raise RuntimeError('paired image processor inputs differ')
        return pure, {name: value for name, value in joint.items() if name not in EMBEDDING_VISION_INPUTS}

    def _prefetch_slice(self, modality, payloads):
        """CPU thread: preprocess and pin a queued embed slice while the GPU runs the previous one.

        Any failure (including a fast-tokenizer 'Already borrowed' clash with the GPU thread) only
        drops the prefetch: the slice is then preprocessed inline, exactly as without prefetch, so
        errors still reach the request from the same place. `None` features are kept as a miss.
        """
        with self.preprocess_lock:
            if modality == 'paired':
                features = self._prepare_embedding_pair(payloads, self._preprocess)
            else:
                features = self._preprocess(modality, self._embed_payloads(modality, payloads))
        if features is None:
            raise LookupError('no prefetched features')  # inline path decides: encode() fallback
        return _pin_memory(features)

    def _preprocess_inline(self, modality, payloads):
        """GPU thread: preprocess without waiting on the CPU prefetch, unless the tokenizer clashes.

        The first attempt takes no lock, so a live (L0) slice never waits for an in-flight bulk
        prefetch. Only when the shared fast tokenizer reports a concurrent mutation does it retry
        once under the prefetch lock.
        """
        try:
            return self._preprocess(modality, payloads)
        except RuntimeError as error:
            if 'Already borrowed' not in str(error):
                raise
        with self.preprocess_lock:
            return self._preprocess(modality, payloads)

    def _text_static_prefix_ids(self, instruction, *, tokenizer=None, prefix=None, cache_attr='_static_prefix_ids'):
        """Token ids for the static `<system> + <Instruct>: {instruction}\\n<Query>:` prefix."""
        from reranker_api import QWEN_INSTRUCTION
        tokenizer = self.tokenizer if tokenizer is None else tokenizer
        prefix = self.prefix if prefix is None else prefix
        key = instruction or QWEN_INSTRUCTION
        cache = getattr(self, cache_attr, None)
        if cache is None:
            cache = {}
            setattr(self, cache_attr, cache)
        ids = cache.get(key)
        if ids is None:
            encode = getattr(tokenizer, 'encode', None)
            if not callable(encode):
                return None
            # Stop at `<Query>:` (before the space) so BPE merging `' ' + first_word` cannot break match.
            body = encode(f'<Instruct>: {key}\n<Query>:', add_special_tokens=False)
            ids = list(prefix) + list(body)
            if len(cache) >= STATIC_PREFIX_CACHE_MAX * 4:
                cache.clear()
            cache[key] = ids
        return ids

    def _mm_static_prefix_ids_for(self, instruction, sample_prompt):
        """Token ids for the static VLM `<system> + <Instruct>: {instruction}<Query>:` prefix."""
        key = instruction or core.MM_INSTRUCTION
        cache = getattr(self, '_mm_static_prefix_ids', None)
        if cache is None:
            cache = self._mm_static_prefix_ids = {}
        ids = cache.get(key)
        if ids is not None:
            return ids
        tokenizer = getattr(self.mm_processor, 'tokenizer', None)
        encode = getattr(tokenizer, 'encode', None)
        if not callable(encode) or not isinstance(sample_prompt, str):
            return None
        marker = '<Query>:'
        pos = sample_prompt.find(marker)
        if pos < 0:
            return None
        ids = list(encode(sample_prompt[:pos + len(marker)], add_special_tokens=False))
        if not ids:
            return None
        if len(cache) >= STATIC_PREFIX_CACHE_MAX * 4:
            cache.clear()
        cache[key] = ids
        return ids

    @staticmethod
    def _score_prefix_len(inputs, static_ids):
        """Shared prefix-KV length for `inputs` (common token prefix, else the static prompt prefix)."""
        from reranker_api import shared_token_prefix_len

        prefix_len = shared_token_prefix_len([pair['input_ids'] for pair in inputs], min_suffix_len=1)
        if (prefix_len <= 0 and static_ids and len(inputs[0]['input_ids']) > len(static_ids)
                and inputs[0]['input_ids'][:len(static_ids)] == static_ids):
            prefix_len = len(static_ids)
        return prefix_len

    def _stage2_pad_fn(self):
        """Lock-free pinned pad for Stage-2 (falls back to the locked tokenizer pad when unsafe)."""
        tokenizer = getattr(self, 'tokenizer', None)
        pad_token_id = getattr(tokenizer, 'pad_token_id', None)
        if type(pad_token_id) is int and getattr(tokenizer, 'padding_side', None) == 'left':
            return lambda batch: _pinned_left_pad(batch, pad_token_id)
        return self._pad_score_inputs

    def _build_score_plan(self, inputs, *, static_ids, pad_fn, attn_mode=None, prefix_len=None, suffixes=None):
        """Build pinned batch tensors (packed varlen for fa2/fa3 or Wave-1 prefix-KV/standard).

        `prefix_len` / `suffixes` are optional precomputed hints (Stage-2 funnel plans): a prefix
        length shared by every row of `inputs` and the matching per-row `input_ids[prefix_len:]`
        slices, so the GPU thread neither re-scans prefixes nor re-slices rows.
        """
        from reranker_api import (
            plan_dynamic_batches,
            plan_packed_batches,
            should_use_prefix_kv_with_varlen,
        )

        attn_mode = RERANKER_ATTN if attn_mode is None else attn_mode
        lengths = [len(pair['input_ids']) for pair in inputs]
        if prefix_len is None:
            prefix_len = self._score_prefix_len(inputs, static_ids)
            suffixes = None
        if suffixes is not None and len(suffixes) != len(inputs):
            suffixes = None
        prefix_ids = inputs[0]['input_ids'][:prefix_len] if prefix_len > 0 else []

        # `flash_attn_varlen_func` packed rows cannot share a single (1, H, P, D) past_key_values
        # prefix across multiple packed suffixes without leaking cross-sequence attention or
        # duplicating prefix KV B times. Use padding-free varlen packing unless prefix-KV saves
        # a dominant share of tokens (e.g. /v1/classify article_first or single-doc static prefix).
        use_packed = (
            attn_mode in ('fa2', 'fa3')
            and not should_use_prefix_kv_with_varlen(
                lengths, prefix_len, max_batch_tokens=MAX_BATCH_TOKENS, max_batch_size=MAX_BATCH_SIZE)
        )
        if use_packed:
            packed_indices = plan_packed_batches(inputs, max_batch_tokens=PACKED_MAX_BATCH_TOKENS,
                                                 max_batch_size=PACKED_MAX_BATCH_SIZE)
            packed_batches = []
            for indices in packed_indices:
                batch_inputs = [inputs[i] for i in indices]
                packed_batches.append((indices, batch_inputs, _pack_score_inputs(batch_inputs)))
            return {
                'prefix_len': 0,
                'prefix_ids': [],
                'static_ids': static_ids,
                'batches': [],
                'packed_batches': packed_batches,
            }

        batch_indices = plan_dynamic_batches(inputs, max_batch_tokens=MAX_BATCH_TOKENS,
                                             max_batch_size=MAX_BATCH_SIZE)
        batches = []
        for indices in batch_indices:
            batch_inputs = [inputs[i] for i in indices]
            suffix_batch = None
            standard_batch = None
            if prefix_len > 0:
                if suffixes is not None:
                    suffix_inputs = [{'input_ids': suffixes[i]} for i in indices]
                else:
                    suffix_inputs = [{'input_ids': pair['input_ids'][prefix_len:]} for pair in batch_inputs]
                suffix_batch = pad_fn(suffix_inputs)
            else:
                standard_batch = pad_fn(batch_inputs)
            batches.append((indices, batch_inputs, suffix_batch, standard_batch))
        return {
            'prefix_len': prefix_len,
            'prefix_ids': prefix_ids,
            'static_ids': static_ids,
            'batches': batches,
            'packed_batches': None,
        }

    def _prepare_score_request(self, request):
        """CPU thread: tokenize, plan batches, pre-pad/pack and pin host tensors for rerank/classify."""
        import contextlib

        use_classify_tok = (
            request.elastic is not None
            and getattr(self, 'classify_tokenizer', None) is not None
        )
        tokenizer = self.classify_tokenizer if use_classify_tok else self.tokenizer
        lock = getattr(self, 'classify_preprocess_lock' if use_classify_tok else 'score_preprocess_lock', None)
        with (lock if lock is not None else contextlib.nullcontext()):
            inputs = self._prepare(request, tokenizer=tokenizer)
            if inputs is None or any(len(pair['input_ids']) > RERANKER_MAX_TOKENS for pair in inputs):
                return None
            static_ids = self._text_static_prefix_ids(
                request.instruction, tokenizer=tokenizer,
                cache_attr='_classify_static_prefix_ids' if use_classify_tok else '_static_prefix_ids')
            pad_primary = lambda batch: _pin_memory(dict(tokenizer.pad(batch, padding=True,  # noqa: E731
                                                                       return_tensors='pt')))
            funnel_model = getattr(self, 'funnel_reranker', None)
            use_funnel = (
                RERANKER_FUNNEL is not None
                and funnel_model is not None
                and request.elastic is None
                and len(inputs) > RERANKER_FUNNEL.keep
            )
            if use_funnel:
                funnel_tok = getattr(self, 'funnel_tokenizer', None) or self.tokenizer
                funnel_prefix = getattr(self, 'funnel_prefix', None)
                if funnel_prefix is None:
                    funnel_prefix = self.prefix
                funnel_suffix = getattr(self, 'funnel_suffix', None)
                if funnel_suffix is None:
                    funnel_suffix = self.suffix
                if (funnel_tok is self.tokenizer and funnel_prefix == self.prefix
                        and funnel_suffix == self.suffix and RERANKER_FUNNEL.max_tokens >= RERANKER_MAX_TOKENS):
                    # Shared tokenizer (Qwen3 0.6B + 4B): tokenize once for both stages.
                    stage1_inputs = inputs
                    stage1_static_ids = static_ids
                else:
                    stage1_inputs = self._prepare(
                        request, tokenizer=funnel_tok, prefix=funnel_prefix, suffix=funnel_suffix,
                        max_tokens=RERANKER_FUNNEL.max_tokens)
                    if (stage1_inputs is None
                            or any(len(pair['input_ids']) > RERANKER_FUNNEL.max_tokens for pair in stage1_inputs)):
                        return None
                    stage1_static_ids = self._text_static_prefix_ids(
                        request.instruction, tokenizer=funnel_tok, prefix=funnel_prefix,
                        cache_attr='_funnel_static_prefix_ids')
                pad_stage1 = lambda batch: _pin_memory(dict(funnel_tok.pad(batch, padding=True,  # noqa: E731
                                                                           return_tensors='pt')))
                stage1_plan = self._build_score_plan(stage1_inputs, static_ids=stage1_static_ids, pad_fn=pad_stage1)
                # Pre-split the Stage-2 static prefix here (CPU thread): any kept subset shares it, so
                # the GPU thread only gathers precomputed suffixes and pads them into pinned tensors.
                stage2_prefix_len = self._score_prefix_len(inputs, static_ids)
                prepared = {
                    'funnel': True,
                    'inputs': inputs,
                    'static_ids': static_ids,
                    'stage1': stage1_plan,
                    'stage2_prefix_len': stage2_prefix_len,
                    'stage2_suffixes': ([pair['input_ids'][stage2_prefix_len:] for pair in inputs]
                                        if stage2_prefix_len > 0 else None),
                }
            else:
                prepared = self._build_score_plan(inputs, static_ids=static_ids, pad_fn=pad_primary)
        return dataclasses.replace(request, prepared=prepared)

    def _prepare_mm_request(self, request):
        """CPU thread: render prompts, run `mm_processor`, split text prefix, pin tensors, close PIL images."""
        import contextlib
        from reranker_api import plan_dynamic_batches

        try:
            if self.mm_processor is None:
                raise RuntimeError('multimodal reranker is not loaded')
            lock = getattr(self, 'mm_preprocess_lock', None)
            raw_batches = []
            with (lock if lock is not None else contextlib.nullcontext()):
                prompts = [self.mm_processor.apply_chat_template(
                    core.mm_messages(request.instruction, request.query, text, image is not None),
                    tokenize=False, add_generation_prompt=True) for text, image in request.documents]
                items = list(range(len(request.documents)))
                estimates = [core.mm_estimate_tokens(text, image) for text, image in request.documents]
                batch_indices = plan_dynamic_batches(items, max_batch_tokens=core.MM_MAX_BATCH_TOKENS,
                                                     max_batch_size=core.MM_MAX_BATCH_SIZE,
                                                     length_fn=estimates.__getitem__)
                for indices in batch_indices:
                    images = [request.documents[i][1] for i in indices if request.documents[i][1] is not None]
                    kwargs = {'text': [prompts[i] for i in indices], 'padding': True, 'return_tensors': 'pt'}
                    if images:
                        kwargs.update(images=images, do_resize=False)
                    raw_batches.append((indices, dict(self.mm_processor(**kwargs))))
                static_ids = self._mm_static_prefix_ids_for(request.instruction, prompts[0]) if prompts else None
        finally:
            core.close_mm_images(request)

        prefix_len = 0
        prefix_ids = []
        if MM_PREFIX_CACHE_ENABLED:
            # Extract unpadded token sequences across every batch to find the shared pure-text prefix.
            unpadded_ids = []
            unpadded_types = []
            has_types = True
            can_cache_prefix = bool(raw_batches)
            for _, features in raw_batches:
                id_rows = _tensor_rows_2d(features.get('input_ids'))
                mask_rows = _tensor_rows_2d(features.get('attention_mask'))
                if id_rows is None or mask_rows is None or len(id_rows) != len(mask_rows):
                    can_cache_prefix = False
                    break
                type_rows = _tensor_rows_2d(features.get('mm_token_type_ids'))
                if type_rows is None or len(type_rows) != len(id_rows):
                    has_types = False
                for row_idx, (ids, mask) in enumerate(zip(id_rows, mask_rows)):
                    try:
                        pad_len = mask.index(1)
                    except ValueError:
                        can_cache_prefix = False
                        break
                    if any(m != 0 for m in mask[:pad_len]) or any(m != 1 for m in mask[pad_len:]):
                        can_cache_prefix = False
                        break
                    unpadded_ids.append(ids[pad_len:])
                    if has_types:
                        unpadded_types.append(type_rows[row_idx][pad_len:])
                if not can_cache_prefix:
                    break

            if can_cache_prefix and unpadded_ids:
                stop_ids = _mm_vision_stop_token_ids(getattr(self, 'mm_reranker', None), self.mm_processor)
                token_types = unpadded_types if has_types else None
                prefix_len = core.mm_shared_text_prefix_len(
                    unpadded_ids, stop_ids, min_suffix_len=1, token_type_sequences=token_types)
                if (prefix_len <= 0 and static_ids and len(unpadded_ids) == 1
                        and len(unpadded_ids[0]) > len(static_ids)
                        and unpadded_ids[0][:len(static_ids)] == static_ids
                        and not any(tok in stop_ids for tok in static_ids)
                        and (token_types is None or all(t == 0 for t in token_types[0][:len(static_ids)]))):
                    prefix_len = len(static_ids)
                if prefix_len > 0:
                    prefix_ids = unpadded_ids[0][:prefix_len]

        batches = []
        for indices, features in raw_batches:
            pinned_features = _pin_memory(features)
            suffix_features = None
            if MM_PREFIX_CACHE_ENABLED and prefix_len > 0:
                stripped = _strip_left_padded_prefix(pinned_features, prefix_len, prefix_ids)
                if stripped is not None:
                    suffix_features = _pin_memory(stripped)
            batches.append((indices, pinned_features, suffix_features))

        prepared = {
            'prefix_len': prefix_len,
            'prefix_ids': prefix_ids,
            'static_ids': static_ids,
            'batches': batches,
        }
        cleared_docs = tuple((text, None) for text, _ in request.documents)
        return core.MultimodalScoreRequest(request.query, request.instruction, cleared_docs, prepared=prepared)

    # ---- GPU thread only: everything below runs inside the single CUDA thread -----------------

    def _run_slice(self, kind, key, payloads, prepared=None):
        import torch
        with torch.inference_mode():
            if kind == 'embed':
                return self._embed_slice(key[0], payloads, prepared)
            request, = payloads
            if isinstance(request, core.ScoreContinuation):
                continuation = request
            else:
                steps = (self._mm_score(request) if isinstance(request, core.MultimodalScoreRequest)
                         else self._score(request))
                continuation = core.ScoreContinuation(steps)
            try:
                next(continuation.steps)
            except StopIteration as done:
                return [done.value]
            return [continuation]

    def _mm_score_with_prefix(self, suffix_features, prefix_len, base_cache, count):
        import torch

        cuda_suffix = _to_cuda_bf16(suffix_features)
        suffix_mask = cuda_suffix['attention_mask']
        batch_size = suffix_mask.shape[0]
        if batch_size != count:
            return None
        cache = _expand_prefix_cache(base_cache, batch_size)
        if cache is None or _cache_seq_length(cache) != prefix_len:
            return None
        prefix_mask = torch.ones((batch_size, prefix_len), dtype=suffix_mask.dtype,
                                 device=getattr(suffix_mask, 'device', 'cuda'))
        full_mask = torch.cat([prefix_mask, suffix_mask], dim=1)
        position_ids = _compute_mm_position_ids(self.mm_reranker, cuda_suffix, prefix_len, full_mask)
        if position_ids is None:
            return None
        model_inputs = dict(cuda_suffix)
        model_inputs['attention_mask'] = full_mask
        model_inputs['position_ids'] = position_ids
        logits = self.mm_reranker(**model_inputs, past_key_values=cache, use_cache=True,
                                  logits_to_keep=1).logits[:, -1, :]
        rows = logits[:, [core.MM_NO_TOKEN_ID, core.MM_YES_TOKEN_ID]].float().tolist()
        return core.mm_margins(rows, count)

    def _mm_score_standard(self, features, count):
        cuda_features = _to_cuda_bf16(features)
        _clear_model_rope_deltas(self.mm_reranker)
        try:
            logits = self.mm_reranker(**cuda_features, use_cache=False, logits_to_keep=1).logits[:, -1, :]
        finally:
            _clear_model_rope_deltas(self.mm_reranker)
        return core.mm_margins(logits[:, [core.MM_NO_TOKEN_ID, core.MM_YES_TOKEN_ID]].float().tolist(), count)

    def _mm_score(self, request):
        """Yes-minus-no margins of Qwen3-VL-Reranker with shared text-prefix KV cache and fallback.

        Shared `<System><Instruct><Query>` text tokens are cached once per request (reusing the
        static `<System><Instruct>` KV cache across requests), expanded without deepcopy, and
        combined with exact 3D M-RoPE positions for each batch's visual/text suffix. Any prefix
        cache mismatch or failure falls back transparently to standard `use_cache=False` scoring.
        """
        from reranker_api import unsort_scores
        if self.mm_reranker is None:
            core.close_mm_images(request)
            raise RuntimeError('multimodal reranker is not loaded')
        if request.prepared is None:
            request = self._prepare_mm_request(request)
        prepared = request.prepared
        prefix_len = prepared['prefix_len'] if MM_PREFIX_CACHE_ENABLED else 0
        base_cache = None
        if prefix_len > 0:
            mm_cache_store = getattr(self, '_mm_static_prefix_caches', None)
            if mm_cache_store is None:
                mm_cache_store = self._mm_static_prefix_caches = collections.OrderedDict()
            prefix_len, base_cache = yield from _build_prefix_cache_from_ids(
                self.mm_reranker, mm_cache_store, prepared['prefix_ids'], prepared['static_ids'],
                multimodal=True)

        batch_indices = []
        batch_scores = []
        for indices, features, suffix_features in prepared['batches']:
            if batch_indices:
                yield
            batch_indices.append(indices)
            margins = None
            if base_cache is not None and suffix_features is not None:
                try:
                    margins = self._mm_score_with_prefix(suffix_features, prefix_len, base_cache, len(indices))
                except (RuntimeError, ValueError, TypeError, IndexError, KeyError, AttributeError):
                    margins = None
                finally:
                    _clear_model_rope_deltas(self.mm_reranker)
                if margins is None:
                    base_cache = None
                    yield
            if margins is None:
                margins = self._mm_score_standard(features, len(indices))
            batch_scores.append(margins)
        return unsort_scores(batch_indices, batch_scores)

    def _embed_paired_slice(self, payloads, prepared):
        import numpy as np
        from types import SimpleNamespace

        if prepared is None:
            prepared = self._prepare_embedding_pair(payloads, self._preprocess_inline)
        pure, joint = _to_cuda_bf16(prepared)
        joint.update({name: pure[name] for name in EMBEDDING_VISION_INPUTS})

        # All model forwards run on the single scheduler CUDA thread. Scope the
        # projected features and override to these two synchronous forwards.
        model = self.embedder[0].model
        original = model.get_image_features
        prior_override = vars(model).get('get_image_features')
        projected = None
        calls = 0

        def reuse(pixels, positions, **kwargs):
            nonlocal projected, calls
            if (calls == 2 or pixels is not pure['pixel_values'] or positions is not pure['image_position_ids']
                    or kwargs != {'return_dict': True}):
                raise RuntimeError('unexpected paired vision invocation')
            calls += 1
            if projected is not None:
                return SimpleNamespace(pooler_output=projected)
            output = original(pixels, positions, **kwargs)
            projected = output.pooler_output
            return output

        model.get_image_features = reuse
        try:
            pure_vectors = self._normalize_embeddings(pure, len(payloads))
            joint_vectors = self._normalize_embeddings(joint, len(payloads))
        finally:
            if prior_override is None:
                del model.get_image_features
            else:
                model.get_image_features = prior_override
        if calls != 2:
            raise RuntimeError('unexpected number of paired vision calls')
        if not np.isfinite(pure_vectors).all() or not np.isfinite(joint_vectors).all():
            raise RuntimeError('non-finite paired embeddings')
        return [(p.tobytes(), j.tobytes()) for p, j in zip(pure_vectors, joint_vectors, strict=True)]

    def _embed_slice(self, modality, payloads, prepared=None):
        import numpy as np
        if modality == 'paired':
            return self._embed_paired_slice(payloads, prepared)
        payloads = self._embed_payloads(modality, payloads)
        vectors = self._forward_bf16(modality, payloads, prepared)
        if vectors is None:
            vectors = self.embedder.encode(payloads, prompt='', batch_size=len(payloads), show_progress_bar=False,
                                           convert_to_numpy=True, normalize_embeddings=True)
            if vectors.shape != (len(payloads), core.emb.DIMENSIONS):
                raise RuntimeError('unexpected embedding shape')
            # float32 and row-wise L2 re-normalization remove bfloat16 norm jitter.
            vectors = np.ascontiguousarray(vectors, dtype='<f4')
            vectors /= np.maximum(np.linalg.norm(vectors, axis=1, keepdims=True), 1e-12)
        if not np.isfinite(vectors).all():
            raise RuntimeError('non-finite embeddings')
        return [row.tobytes() for row in vectors]

    def _forward_bf16(self, modality, payloads, prepared=None):
        """One direct BF16 forward pass: preprocess, move to CUDA, L2-normalize on the GPU.

        Text, image and joint slices skip SentenceTransformer.encode's per-call overhead.
        `prepared` holds CPU features already computed by the prefetch thread; otherwise the
        payloads are preprocessed here. Floating point inputs such as `pixel_values` keep their
        float32 dtype on H2D (see `_to_cuda_bf16`). Returns float32 rows, or None when this
        sentence-transformers build cannot preprocess the multimodal payloads, in which case the
        caller falls back to `encode`.
        """
        features = prepared if prepared is not None else self._preprocess_inline(modality, payloads)
        if features is None:
            return None
        return self._normalize_embeddings(_to_cuda_bf16(features), len(payloads))

    def _normalize_embeddings(self, features, count):
        import numpy as np
        import torch

        embeddings = self.embedder(features)['sentence_embedding']
        if embeddings.shape != (count, core.emb.DIMENSIONS):
            raise RuntimeError('unexpected embedding shape')
        embeddings = torch.nn.functional.normalize(embeddings.float(), p=2, dim=1, eps=1e-12)
        return np.ascontiguousarray(embeddings.cpu().numpy(), dtype='<f4')

    def _prepare(self, request, *, tokenizer=None, prefix=None, suffix=None, max_tokens=None):
        """Token ids per pair, or None when even the instruction and an alert overflow the window."""
        from reranker_api import QWEN_DOCUMENT_PREFIX, qwen_pair, qwen_query_prefix
        tokenizer = self.tokenizer if tokenizer is None else tokenizer
        prefix = self.prefix if prefix is None else prefix
        suffix = self.suffix if suffix is None else suffix
        max_tokens = RERANKER_MAX_TOKENS if max_tokens is None else max_tokens
        budget = max_tokens - len(prefix) - len(suffix)
        pairs = request.pairs
        if request.elastic is not None:
            side = 0 if request.elastic == 'query' else 1
            elastic = pairs[0][side]
            if any(pair[side] != elastic for pair in pairs):
                raise ValueError('elastic side must be shared by every pair')

            # Both pinned Qwen tokenizers pre-split before "<Document" (see the shared-query branch
            # below), so a prompt's ids are its query part's ids followed by its document part's ids.
            # Tokenize each alert part and the elastic part once; when the longest pair overflows,
            # fit only the elastic part against what the longest alert leaves. The over-budget count
            # of every trim step equals the full-prompt one, so the cut is identical.
            if side == 0:
                def part(text):
                    return qwen_query_prefix(text, request.instruction)
                fixed_texts = [QWEN_DOCUMENT_PREFIX + document for _, document in pairs]
            else:
                def part(text):
                    return QWEN_DOCUMENT_PREFIX + text
                fixed_texts = [qwen_query_prefix(query, request.instruction) for query, _ in pairs]
            *fixed, shared = tokenizer([*fixed_texts, part(elastic)], add_special_tokens=False,
                                       verbose=False)['input_ids']
            longest = max(map(len, fixed))
            if longest + len(shared) > budget:
                last = [None, None]

                def count(prompts):
                    (ids,) = tokenizer(prompts, add_special_tokens=False, verbose=False)['input_ids']
                    last[:] = prompts[0], ids
                    return [len(ids)]

                fitted = core.fit_elastic_text(
                    elastic, lambda text: [part(text)], count,
                    lambda text: tokenizer.encode(text, add_special_tokens=False),
                    lambda ids: tokenizer.decode(ids, skip_special_tokens=False,
                                                 clean_up_tokenization_spaces=False),
                    budget - longest)
                if fitted is None:
                    return None
                if last[0] != part(fitted):  # fit_elastic_text returns the candidate it counted last
                    count([part(fitted)])
                shared = last[1]
            if side == 0:
                return [{'input_ids': prefix + shared + ids + suffix} for ids in fixed]
            return [{'input_ids': prefix + ids + shared + suffix} for ids in fixed]
        else:
            tokenizer.truncation_side = request.direction
            query = pairs[0][0] if pairs else None
            if budget > 0 and len(pairs) > 1 and all(q == query for q, _ in pairs):
                # Both pinned Qwen tokenizers pre-split before "<Document". Keep the newline
                # with the query: trailing query punctuation and whitespace can merge with it.
                # The fixed marker also keeps document whitespace and punctuation joins intact.
                shared, *documents = tokenizer(
                    [qwen_query_prefix(query, request.instruction),
                     *(QWEN_DOCUMENT_PREFIX + text for _, text in pairs)],
                    add_special_tokens=False, truncation=False, verbose=False)['input_ids']
                if not request.truncate:
                    start = prefix + shared
                    return [{'input_ids': start + doc + suffix} for doc in documents]
                bodies = [shared + doc for doc in documents]
                if request.direction == 'left':
                    bodies = [body[-budget:] for body in bodies]
                else:
                    bodies = [body[:budget] for body in bodies]
                return [{'input_ids': prefix + body + suffix} for body in bodies]
            prompts, truncate = [qwen_pair(query, text, request.instruction) for query, text in pairs], request.truncate
        bodies = tokenizer(prompts, add_special_tokens=False, truncation=truncate,
                           max_length=budget, verbose=False)['input_ids']
        return [{'input_ids': prefix + body + suffix} for body in bodies]

    def _pad_score_inputs(self, inputs, *, tokenizer=None):
        import contextlib
        tokenizer = self.tokenizer if tokenizer is None else tokenizer
        lock = getattr(self, 'score_preprocess_lock', None)
        with (lock if lock is not None else contextlib.nullcontext()):
            return _pin_memory(dict(tokenizer.pad(inputs, padding=True, return_tensors='pt')))

    def _score_packed(self, batch_inputs, *, model=None, label_ids=None, prepared_packed=None):
        """Padding-free 1-row FlashAttention varlen forward pass (`cu_seqlens` + `position_ids`)."""
        model = self.reranker if model is None else model
        if _is_mrope_model(model):
            return None  # This path uses text-only 2D position IDs.
        label_ids = self.label_ids if label_ids is None else label_ids
        if prepared_packed is None:
            prepared_packed = _pack_score_inputs(batch_inputs)
        cuda_packed = _to_cuda_bf16(prepared_packed)
        num_seqs = cuda_packed['num_seqs']
        total_tokens = cuda_packed['total_tokens']
        out = model(
            input_ids=cuda_packed['input_ids'],
            position_ids=cuda_packed['position_ids'],
            cu_seq_lens_q=cuda_packed['cu_seq_lens_q'],
            cu_seq_lens_k=cuda_packed['cu_seq_lens_q'],
            max_length_q=cuda_packed['max_length_q'],
            max_length_k=cuda_packed['max_length_k'],
            use_cache=False,
            logits_to_keep=cuda_packed['last_token_indices'],
        )
        raw_logits = out.logits
        if len(raw_logits.shape) != 3 or raw_logits.shape[0] != 1:
            return None
        if raw_logits.shape[1] == num_seqs:
            logits = raw_logits[0, :, label_ids]
        elif raw_logits.shape[1] == total_tokens:
            selected = raw_logits[0, cuda_packed['last_token_list'], :]
            logits = selected[:, label_ids]
        else:
            return None
        return logits if tuple(logits.shape) == (num_seqs, len(label_ids)) else None

    def _score_with_prefix(self, batch_inputs, prefix_len, base_cache, prepared_suffix=None,
                           *, model=None, label_ids=None, pad_fn=None):
        import torch
        model = self.reranker if model is None else model
        if _is_mrope_model(model):
            return None
        label_ids = self.label_ids if label_ids is None else label_ids
        pad_fn = self._pad_score_inputs if pad_fn is None else pad_fn
        if prepared_suffix is None:
            suffix_inputs = [{'input_ids': pair['input_ids'][prefix_len:]} for pair in batch_inputs]
            prepared_suffix = pad_fn(suffix_inputs)
        suffix = _to_cuda_bf16(prepared_suffix)
        batch_size = suffix['input_ids'].shape[0]
        cache = _expand_prefix_cache(base_cache, batch_size)
        if cache is None or _cache_seq_length(cache) != prefix_len:
            return None
        suffix_mask = suffix['attention_mask']
        prefix_mask = torch.ones((batch_size, prefix_len), dtype=suffix_mask.dtype,
                                 device=suffix_mask.device)
        full_mask = torch.cat([prefix_mask, suffix_mask], dim=1)
        position_ids = suffix_mask.long().cumsum(-1) + (prefix_len - 1)
        position_ids.masked_fill_(suffix_mask == 0, 1)
        logits = model(input_ids=suffix['input_ids'], attention_mask=full_mask,
                       position_ids=position_ids, past_key_values=cache,
                       use_cache=True, logits_to_keep=1).logits[:, -1, label_ids]
        return logits if tuple(logits.shape) == (batch_size, len(label_ids)) else None

    def _score_standard(self, batch_inputs, prepared_batch=None, *, model=None, label_ids=None, pad_fn=None):
        model = self.reranker if model is None else model
        label_ids = self.label_ids if label_ids is None else label_ids
        pad_fn = self._pad_score_inputs if pad_fn is None else pad_fn
        if prepared_batch is None:
            prepared_batch = pad_fn(batch_inputs)
        batch = _to_cuda_bf16(prepared_batch)
        _clear_model_rope_deltas(model)
        try:
            return model(**batch, use_cache=False, logits_to_keep=1).logits[:, -1, label_ids]
        finally:
            _clear_model_rope_deltas(model)

    def _score_prepared(self, prepared, *, model, cache_store, label_ids, pad_fn):
        """Execute a prepared batch plan (packed varlen or prefix-KV/padded) with safe fallback."""
        from reranker_api import logit_margin, plan_dynamic_batches, unsort_scores

        packed_batches = prepared.get('packed_batches')
        if packed_batches is not None:
            batch_indices = []
            batch_scores = []
            packed_ok = True
            for indices, batch_inputs, packed_batch in packed_batches:
                if batch_indices:
                    yield
                batch_indices.append(indices)
                logits = None
                if packed_ok:
                    try:
                        logits = self._score_packed(batch_inputs, model=model, label_ids=label_ids,
                                                    prepared_packed=packed_batch)
                    except (RuntimeError, ValueError, TypeError, IndexError, KeyError, AttributeError):
                        logits = None
                    if logits is None:
                        packed_ok = False
                        yield
                if logits is None:
                    # An unpadded slice may exceed the memory budget once left-padded.
                    fallback_batches = plan_dynamic_batches(
                        batch_inputs, max_batch_tokens=MAX_BATCH_TOKENS, max_batch_size=MAX_BATCH_SIZE)
                    fallback_scores = []
                    for i, subset in enumerate(fallback_batches):
                        if i:
                            yield
                        logits = self._score_standard([batch_inputs[j] for j in subset],
                                                      model=model, label_ids=label_ids, pad_fn=pad_fn)
                        fallback_scores.append([logit_margin(row) for row in logits.float().tolist()])
                        del logits
                    batch_scores.append(unsort_scores(fallback_batches, fallback_scores))
                else:
                    batch_scores.append([logit_margin(row) for row in logits.float().tolist()])
                    del logits
            return unsort_scores(batch_indices, batch_scores)

        prefix_len = prepared['prefix_len']
        base_cache = None
        if prefix_len > 0:
            prefix_len, base_cache = yield from _build_prefix_cache_from_ids(
                model, cache_store, prepared['prefix_ids'], prepared['static_ids'])

        batch_indices = []
        batch_scores = []
        for indices, batch_inputs, suffix_batch, standard_batch in prepared['batches']:
            if batch_indices:
                yield
            batch_indices.append(indices)
            logits = None
            if base_cache is not None:
                try:
                    logits = self._score_with_prefix(batch_inputs, prefix_len, base_cache,
                                                     prepared_suffix=suffix_batch,
                                                     model=model, label_ids=label_ids, pad_fn=pad_fn)
                except (RuntimeError, ValueError, TypeError, IndexError, KeyError, AttributeError):
                    logits = None
                if logits is None:
                    base_cache = None
                    yield
            if logits is None:
                logits = self._score_standard(batch_inputs, prepared_batch=standard_batch,
                                              model=model, label_ids=label_ids, pad_fn=pad_fn)
            batch_scores.append([logit_margin(row) for row in logits.float().tolist()])
            del logits
        return unsort_scores(batch_indices, batch_scores)

    def _score(self, request):
        """Yes-minus-no margins for the pairs, or None when a pair exceeds the model window."""
        if request.prepared is None:
            request = self._prepare_score_request(request)
            if request is None:
                return None
        prepared = request.prepared
        cache_store = getattr(self, '_static_prefix_caches', None)
        if cache_store is None:
            cache_store = self._static_prefix_caches = collections.OrderedDict()

        funnel_model = getattr(self, 'funnel_reranker', None)
        funnel_metrics = getattr(self, '_funnel_metrics', None)
        if prepared.get('funnel') and RERANKER_FUNNEL is not None and funnel_model is not None:
            funnel_cache_store = getattr(self, '_funnel_static_prefix_caches', None)
            if funnel_cache_store is None:
                funnel_cache_store = self._funnel_static_prefix_caches = collections.OrderedDict()
            funnel_tok = getattr(self, 'funnel_tokenizer', None) or self.tokenizer
            funnel_label_ids = getattr(self, 'funnel_label_ids', None) or self.label_ids
            pad_funnel = lambda batch: self._pad_score_inputs(batch, tokenizer=funnel_tok)  # noqa: E731
            stage1_margins = yield from self._score_prepared(
                prepared['stage1'], model=funnel_model, cache_store=funnel_cache_store,
                label_ids=funnel_label_ids, pad_fn=pad_funnel)
            yield
            kept_indices, dropped_indices = funnel.select_funnel_candidates(
                stage1_margins, RERANKER_FUNNEL.keep, RERANKER_FUNNEL.protect)
            kept_inputs = [prepared['inputs'][idx] for idx in kept_indices]
            stage2_suffixes = prepared.get('stage2_suffixes')
            pad_stage2 = self._stage2_pad_fn()
            stage2_plan = self._build_score_plan(
                kept_inputs, static_ids=prepared['static_ids'], pad_fn=pad_stage2,
                prefix_len=prepared.get('stage2_prefix_len'),
                suffixes=None if stage2_suffixes is None else [stage2_suffixes[idx] for idx in kept_indices])
            kept_margins = yield from self._score_prepared(
                stage2_plan, model=self.reranker, cache_store=cache_store,
                label_ids=self.label_ids, pad_fn=pad_stage2)
            merged = funnel.merge_funnel_margins(stage1_margins, kept_indices, kept_margins, dropped_indices)
            if funnel_metrics is not None:
                funnel_metrics.record_funnel(len(kept_indices), len(dropped_indices))
            return merged

        margins = yield from self._score_prepared(
            prepared, model=self.reranker, cache_store=cache_store,
            label_ids=self.label_ids, pad_fn=self._pad_score_inputs)
        if RERANKER_FUNNEL is not None and funnel_model is not None and request.elastic is None and funnel_metrics is not None:
            funnel_metrics.record_bypass(len(request.pairs))
        return margins

    # ---- one remote call per HTTP request -----------------------------------------------------

    @modal.method()
    async def embed(self, items, lane):
        return await core.to_wire(self._frontend().embed(items, lane))

    @modal.method()
    async def rerank(self, request):
        return await core.to_wire(self._frontend().rerank(request))

    @modal.method()
    async def rerank_multimodal(self, request):
        return await core.to_wire(self._frontend().rerank_multimodal(request))

    @modal.method()
    async def classify(self, request):
        return await core.to_wire(self._frontend().classify(request))

    @modal.method()
    async def metrics(self):
        from torch import cuda

        text = await self._frontend().metrics()
        device = cuda.get_device_properties(0)
        gpu_metrics = (
            ('gpu_worker_start_time_seconds', 'Unix time when the worker began loading models.',
             self._gpu_worker_start_time),
            ('gpu_worker_uptime_seconds', 'Seconds since the worker began loading models.',
             round(time.monotonic() - self._gpu_worker_started, 3)),
            ('gpu_vram_total_bytes', 'Device memory capacity.', device.total_memory),
            ('gpu_vram_peak_allocated_bytes', 'Peak bytes allocated by PyTorch since worker start.',
             cuda.max_memory_allocated(0)),
            ('gpu_vram_peak_reserved_bytes', 'Peak bytes reserved by PyTorch since worker start.',
             cuda.max_memory_reserved(0)),
        )
        text += ('# HELP gpu_device_info CUDA device serving inference.\n'
                 '# TYPE gpu_device_info gauge\n'
                 f'gpu_device_info{{name={json.dumps(device.name, ensure_ascii=False)}}} 1\n')
        for name, help_text, value in gpu_metrics:
            text += f'# HELP {name} {help_text}\n# TYPE {name} gauge\n{name} {value}\n'
        funnel_metrics = getattr(self, '_funnel_metrics', None)
        if funnel_metrics is not None:
            text += funnel_metrics.render_prometheus()
        return text


# Authentication and validation run on CPU before any GPU dispatch; GPU containers never see the key.
web_image = _local_files(modal.Image.debian_slim(python_version='3.12')).env(DEPLOY_ENV)


@app.function(image=web_image,
              secrets=[modal.Secret.from_name('quivr-inference', required_keys=['INFERENCE_API_KEY'])],
              min_containers=1, max_containers=4, scaledown_window=300, timeout=90, **PLACEMENT)
@modal.concurrent(max_inputs=64)
@modal.asgi_app()
def web():
    backend = core.ModalBackend(Inference(), bulk_rpc_limit=SCHEDULER_CONFIG.bulk_rpc_limit,
                                routing_region=PLACEMENT.get('routing_region'),
                                spawn_invalid_error=modal.exception.InvalidError)
    return core.create_app(os.environ['INFERENCE_API_KEY'], backend,
                           gpu=GPU,
                           embedder_revision=EMBEDDER[1], reranker_model=RERANKER_MODEL,
                           reranker_revision=RERANKER_REVISION,
                           reranker_config=(
                               f'quant={RERANKER_QUANT}, attn={RERANKER_ATTN}, compile={RERANKER_COMPILE}, '
                               f'packed_max_batch_size={PACKED_MAX_BATCH_SIZE}, '
                               f'packed_max_batch_tokens={PACKED_MAX_BATCH_TOKENS}, '
                               f'funnel={"on" if RERANKER_FUNNEL else "off"}'
                           ),
                           mm_reranker_model=MM_RERANKER_MODEL if MM_RERANKER_ENABLED else None,
                           mm_reranker_revision=MM_RERANKER_REVISION,
                           mm_image_max_edge=MM_IMAGE_MAX_EDGE,
                           paired_embeddings=PAIRED_IMAGE_EMBEDDINGS == '1',
                           prioritize_search=PRIORITIZE_SEARCH == '1',
                           bulk_text_max_items=SCHEDULER_CONFIG.bulk_text_max_units)


if WARM_WINDOW:
    @app.function(
        image=web_image.env({
            'INFERENCE_WARM_WINDOW_UTC': WARM_WINDOW_UTC,
            'INFERENCE_PREWARM_MINUTES': PREWARM_MINUTES,
        }),
        schedule=modal.Cron('* * * * *'), max_containers=1, scaledown_window=5, timeout=30,
    )
    def reconcile_warm_window():
        start, duration = WARM_WINDOW
        now = datetime.now(timezone.utc)
        minute = now.hour * 60 + now.minute
        minimum = int((minute - start) % MINUTES_PER_DAY < duration)
        # The same unparameterized class instance serves requests. Raising its floor
        # starts the existing load hook without a synthetic request or a second pool.
        Inference().update_autoscaler(min_containers=minimum, max_containers=MAX_CONTAINERS)
