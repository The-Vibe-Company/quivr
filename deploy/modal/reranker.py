"""Deploy a pinned TEI-compatible reranker on Modal. See deploy/modal/README.md."""
import copy
import os
import pathlib

import modal

ROOT = pathlib.Path(__file__).resolve().parent
MODELS = {
    'Qwen/Qwen3-Reranker-4B': ('22e683669bc0f0bd69640a1354a6d0aebcfeede5', 'apache-2.0', 'qwen', 4096),
    'Qwen/Qwen3-Reranker-0.6B': ('e61197ed45024b0ed8a2d74b80b4d909f1255473', 'apache-2.0', 'qwen', 4096),
    'BAAI/bge-reranker-v2-m3': ('953dc6f6f85a1b2dbfca4c34a2796e7dde08d41e', 'apache-2.0', 'classifier', 8192),
    'BAAI/bge-reranker-base': ('2cfc18c9415c912f9d8155881c133215df768a70', 'mit', 'classifier', 512),
}
MODEL = os.environ.get('RERANKER_MODEL', 'Qwen/Qwen3-Reranker-4B')
if MODEL not in MODELS:
    raise ValueError('RERANKER_MODEL must select a pinned model supported by this app')
REVISION, LICENSE, MODEL_KIND, MAX_TOKENS = MODELS[MODEL]
MIN_CONTAINERS = int(os.environ.get('RERANKER_MIN_CONTAINERS', '0'))
MAX_CONTAINERS = int(os.environ.get('RERANKER_MAX_CONTAINERS', '2'))
SCALEDOWN_WINDOW = int(os.environ.get('RERANKER_SCALEDOWN_WINDOW', '300'))
MAX_BATCH_TOKENS = int(os.environ.get('RERANKER_MAX_BATCH_TOKENS', '12288'))
MAX_BATCH_SIZE = int(os.environ.get('RERANKER_MAX_BATCH_SIZE', '32'))
if not 0 <= MIN_CONTAINERS <= MAX_CONTAINERS or MAX_CONTAINERS < 1:
    raise ValueError('require 0 <= RERANKER_MIN_CONTAINERS <= RERANKER_MAX_CONTAINERS and a positive maximum')
if SCALEDOWN_WINDOW < 1 or MAX_BATCH_TOKENS < 1 or MAX_BATCH_SIZE < 1:
    raise ValueError('scaledown window and dynamic batching bounds must be positive integers')
WEB_MIN_CONTAINERS = 1 if MIN_CONTAINERS > 0 else 0


def cache_model(model, revision, license_id):
    from huggingface_hub import ModelCard, hf_hub_download, snapshot_download

    card = ModelCard.load(hf_hub_download(model, 'README.md', revision=revision))
    if card.data.license != license_id:
        raise ValueError('pinned model card license does not match the expected license')
    snapshot_download(model, revision=revision, local_dir='/model',
                      allow_patterns=['README.md', '*.json', '*.txt', '*.model', '*.safetensors'])


def _cache_seq_length(cache):
    if hasattr(cache, 'get_seq_length'):
        return cache.get_seq_length()
    layers = getattr(cache, 'layers', None)
    if layers and getattr(layers[0], 'keys', None) is not None:
        return layers[0].keys.shape[-2]
    key_cache = getattr(cache, 'key_cache', None)
    if key_cache and key_cache[0] is not None:
        return key_cache[0].shape[-2]
    if isinstance(cache, tuple) and cache and isinstance(cache[0], tuple) and cache[0] and cache[0][0] is not None:
        return cache[0][0].shape[-2]
    return None


def _expand_prefix_cache(base_cache, batch_size):
    """Build a zero-deepcopy batch view of `base_cache` (batch=1 -> batch=`batch_size`).

    `DynamicCache` layers append suffix keys/values via `torch.cat`, which reads stride-0
    `.expand(...)` views directly into the output buffer without mutating `base_cache`.
    """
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
        if getattr(base_cache, 'is_sliding', False) or getattr(base_cache, 'max_cache_len', None) is not None:
            return None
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
                not isinstance(layer, tuple) or not layer
                or any(t is None or t.shape[0] != 1 for t in layer)
                for layer in base_cache):
            return None
        return tuple(tuple(t.expand(batch_size, *t.shape[1:]) for t in layer) for layer in base_cache)
    if (callable(getattr(base_cache, 'batch_repeat_interleave', None))
            and not getattr(base_cache, 'is_sliding', False)
            and getattr(base_cache, 'max_cache_len', None) is None
            and getattr(base_cache, 'batch_size', 1) == 1):
        cache = copy.copy(base_cache)
        cache.batch_repeat_interleave(batch_size)
        return cache
    return None


def _cuda_is_active():
    import torch

    cuda = getattr(torch, 'cuda', None)
    is_available = getattr(cuda, 'is_available', None)
    return bool(callable(is_available) and is_available())


def _is_tensor_like(value, torch_mod):
    tensor_type = getattr(torch_mod, 'Tensor', None)
    if isinstance(tensor_type, type) and isinstance(value, tensor_type):
        return True
    return callable(getattr(value, 'to', None))


def _pin_and_to_cuda(value, *, cuda_active=None):
    """Pin CPU tensors and transfer asynchronously to CUDA when CUDA is active."""
    import collections.abc
    import torch

    if cuda_active is None:
        cuda_active = _cuda_is_active()
    if isinstance(value, collections.abc.Mapping):
        return {key: _pin_and_to_cuda(item, cuda_active=cuda_active) for key, item in value.items()}
    if isinstance(value, list):
        return [_pin_and_to_cuda(item, cuda_active=cuda_active) for item in value]
    if isinstance(value, tuple):
        return tuple(_pin_and_to_cuda(item, cuda_active=cuda_active) for item in value)
    if _is_tensor_like(value, torch):
        if not cuda_active:
            return value
        device = getattr(value, 'device', None)
        if device is None or getattr(device, 'type', 'cpu') == 'cpu':
            pin = getattr(value, 'pin_memory', None)
            is_pinned = getattr(value, 'is_pinned', None)
            if callable(pin) and not (callable(is_pinned) and is_pinned()):
                try:
                    value = pin()
                except RuntimeError:
                    pass
        try:
            return value.to('cuda', non_blocking=True)
        except TypeError:
            return value.to('cuda')
    return value


app = modal.App('quivr-reranker')
gpu_image = (modal.Image.debian_slim(python_version='3.12')
             .pip_install('torch==2.8.0', index_url='https://download.pytorch.org/whl/cu126')
             .pip_install('transformers==5.19.0', 'huggingface-hub==2.5.0', 'sentencepiece==0.2.1')
             .env({'HF_HOME': '/opt/huggingface', 'HF_HUB_DISABLE_TELEMETRY': '1',
                   'TOKENIZERS_PARALLELISM': 'false'})
             .run_function(cache_model, args=(MODEL, REVISION, LICENSE))
             .env({'HF_HUB_OFFLINE': '1', 'TRANSFORMERS_OFFLINE': '1', 'RERANKER_MODEL': MODEL})
             .add_local_file(ROOT / 'reranker_api.py', '/root/reranker_api.py', copy=True))


# Leave host memory for the checkpoint and model tensors during CPU snapshot & GPU restore.
@app.cls(image=gpu_image, gpu=['L4', 'A10G', 'L40S'], cpu=4,
         memory=24576 if MODEL == 'Qwen/Qwen3-Reranker-4B' else 8192, timeout=90,
         min_containers=MIN_CONTAINERS, max_containers=MAX_CONTAINERS,
         scaledown_window=SCALEDOWN_WINDOW, enable_memory_snapshot=True)
class Reranker:
    @modal.enter(snap=True)
    def load(self):
        import torch
        from huggingface_hub import ModelCard
        from transformers import AutoModelForCausalLM, AutoModelForSequenceClassification, AutoTokenizer
        from reranker_api import QWEN_PREFIX, QWEN_SUFFIX

        if ModelCard.load('/model/README.md').data.license != LICENSE:
            raise ValueError('baked model card license does not match the expected license')
        self.tokenizer = AutoTokenizer.from_pretrained('/model', local_files_only=True, trust_remote_code=False)
        model_class = AutoModelForSequenceClassification
        if MODEL_KIND == 'qwen':
            model_class = AutoModelForCausalLM
            self.tokenizer.padding_side = 'left'
            self.prefix = self.tokenizer.encode(QWEN_PREFIX, add_special_tokens=False)
            self.suffix = self.tokenizer.encode(QWEN_SUFFIX, add_special_tokens=False)
            self.label_ids = [self.tokenizer.convert_tokens_to_ids(label) for label in ('no', 'yes')]
        self.model = model_class.from_pretrained(
            '/model', local_files_only=True, trust_remote_code=False, use_safetensors=True,
            dtype=torch.bfloat16,
        ).eval()

    @modal.enter(snap=False)
    def attach_gpu(self):
        self.model = self.model.to('cuda').eval()

    def prepare(self, query, texts, instruction, truncate, direction):
        from reranker_api import classifier_query, qwen_pair

        self.tokenizer.truncation_side = direction
        if MODEL_KIND == 'qwen':
            pairs = [qwen_pair(query, text, instruction) for text in texts]
            budget = MAX_TOKENS - len(self.prefix) - len(self.suffix)
            bodies = self.tokenizer(pairs, add_special_tokens=False, truncation=truncate,
                                    max_length=budget, verbose=False)['input_ids']
            return [{'input_ids': self.prefix + body + self.suffix} for body in bodies]
        queries = [classifier_query(query, instruction)] * len(texts)
        features = self.tokenizer(queries, texts, truncation=truncate, max_length=MAX_TOKENS,
                                  verbose=False)
        return [dict(zip(features, row)) for row in zip(*features.values())]

    def _build_prefix_cache(self, inputs):
        import torch
        from reranker_api import shared_token_prefix_len

        prefix_len = shared_token_prefix_len([pair['input_ids'] for pair in inputs], min_suffix_len=1)
        if prefix_len <= 0:
            return 0, None
        try:
            device = 'cuda' if _cuda_is_active() else 'cpu'
            prefix_ids = torch.tensor([inputs[0]['input_ids'][:prefix_len]], dtype=torch.long, device=device)
            prefix_out = self.model(input_ids=prefix_ids, use_cache=True, logits_to_keep=1)
            base_cache = getattr(prefix_out, 'past_key_values', None)
            if base_cache is None or _cache_seq_length(base_cache) != prefix_len:
                return 0, None
            return prefix_len, base_cache
        except (RuntimeError, ValueError, TypeError, IndexError):
            return 0, None

    def _score_qwen_with_prefix(self, batch_inputs, prefix_len, base_cache):
        import torch

        batch_size = len(batch_inputs)
        cache = _expand_prefix_cache(base_cache, batch_size)
        if cache is None or _cache_seq_length(cache) != prefix_len:
            return None
        suffix_inputs = [{'input_ids': pair['input_ids'][prefix_len:]} for pair in batch_inputs]
        suffix_batch = _pin_and_to_cuda(self.tokenizer.pad(suffix_inputs, padding=True, return_tensors='pt'))
        prefix_mask = torch.ones(
            (batch_size, prefix_len),
            dtype=suffix_batch['attention_mask'].dtype,
            device=getattr(suffix_batch['attention_mask'], 'device', 'cuda' if _cuda_is_active() else 'cpu'),
        )
        full_mask = torch.cat([prefix_mask, suffix_batch['attention_mask']], dim=1)
        position_ids = full_mask.long().cumsum(-1) - 1
        position_ids.masked_fill_(full_mask == 0, 1)
        position_ids = position_ids[:, prefix_len:]
        logits = self.model(
            input_ids=suffix_batch['input_ids'],
            attention_mask=full_mask,
            position_ids=position_ids,
            past_key_values=cache,
            use_cache=True,
            logits_to_keep=1,
        ).logits[:, -1, self.label_ids]
        if tuple(logits.shape) != (batch_size, len(self.label_ids)):
            return None
        return logits

    def _score_qwen_standard(self, batch_inputs):
        batch = _pin_and_to_cuda(self.tokenizer.pad(batch_inputs, padding=True, return_tensors='pt'))
        return self.model(**batch, use_cache=False, logits_to_keep=1).logits[:, -1, self.label_ids]

    @modal.method()
    def score(self, query, texts, instruction, truncate, direction):
        import torch
        from reranker_api import logit_margin, score_dynamic_batches

        inputs = self.prepare(query, texts, instruction, truncate, direction)
        if any(len(pair['input_ids']) > MAX_TOKENS for pair in inputs):
            return None
        with torch.inference_mode():
            prefix_len, base_cache = self._build_prefix_cache(inputs) if MODEL_KIND == 'qwen' else (0, None)

            def score_batch(batch_inputs):
                nonlocal base_cache
                if MODEL_KIND == 'qwen':
                    logits = None
                    if base_cache is not None:
                        try:
                            logits = self._score_qwen_with_prefix(batch_inputs, prefix_len, base_cache)
                        except (RuntimeError, ValueError, TypeError, IndexError):
                            logits = None
                        if logits is None:
                            base_cache = None
                    if logits is None:
                        logits = self._score_qwen_standard(batch_inputs)
                else:
                    batch = _pin_and_to_cuda(self.tokenizer.pad(batch_inputs, padding=True, return_tensors='pt'))
                    logits = self.model(**batch).logits
                return [logit_margin(row) for row in logits.float().tolist()]

            return score_dynamic_batches(
                inputs,
                score_batch,
                max_batch_tokens=MAX_BATCH_TOKENS,
                max_batch_size=MAX_BATCH_SIZE,
            )


# The bearer key exists only on the CPU gateway.
web_image = (modal.Image.debian_slim(python_version='3.12')
             .env({'RERANKER_MODEL': MODEL})
             .add_local_file(ROOT / 'reranker_api.py', '/root/reranker_api.py', copy=True))


@app.function(image=web_image, secrets=[modal.Secret.from_name('quivr-reranker', required_keys=['RERANKER_API_KEY'])],
              min_containers=WEB_MIN_CONTAINERS, max_containers=4, scaledown_window=SCALEDOWN_WINDOW, timeout=90)
@modal.concurrent(max_inputs=16)
@modal.asgi_app()
def web():
    from reranker_api import create_app

    reranker = Reranker()

    async def score(request):
        return await reranker.score.remote.aio(request.query, request.texts, request.instruction,
                                               request.truncate, request.truncation_direction)

    return create_app(os.environ['RERANKER_API_KEY'], score, model=MODEL, revision=REVISION)
