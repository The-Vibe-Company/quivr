"""Coordinator-deployed L4 embedding service. Importing this file never launches compute.

Local SDK: modal==1.6.1. Deploy from the repository root; see deploy/modal/README.md.
EMBED_MIN_CONTAINERS=0 scales the GPU to zero; set a positive count for warm queries.
"""
from concurrent.futures import ThreadPoolExecutor
import os
import pathlib
import threading

import modal

MODEL = 'google/embeddinggemma-2'
REVISION = '914f7f89142e33e77833254d9c9b90c3cef7303b'
ROOT = pathlib.Path(__file__).resolve().parent
MIN_CONTAINERS = int(os.environ.get('EMBED_MIN_CONTAINERS', '0'))
MAX_CONTAINERS = int(os.environ.get('EMBED_MAX_CONTAINERS', '2'))
if not 0 <= MIN_CONTAINERS <= MAX_CONTAINERS or MAX_CONTAINERS < 1:
    raise ValueError('require 0 <= EMBED_MIN_CONTAINERS <= EMBED_MAX_CONTAINERS and a positive maximum')


def cache_model():
    from huggingface_hub import ModelCard, hf_hub_download, snapshot_download
    # ModelCard.load takes no revision: read the pinned README itself.
    card = ModelCard.load(hf_hub_download(MODEL, 'README.md', revision=REVISION))
    if card.data.license != 'apache-2.0':
        raise ValueError('pinned model card licence must be Apache-2.0')
    snapshot_download(MODEL, revision=REVISION, local_dir='/model',
                      ignore_patterns=['*.bin', '*.h5', '*.msgpack', '*.ot', 'onnx/*'])


app = modal.App('quivr-embeddinggemma')
# Match the proven bake-off stack, including the processor's vision imports.
gpu_image = (modal.Image.debian_slim(python_version='3.12')
             .pip_install('torch==2.8.0', 'torchvision==0.23.0', index_url='https://download.pytorch.org/whl/cu126')
             .pip_install('sentence-transformers==6.1.0', 'transformers==5.19.0', 'pillow==13.0.0')
             .env({'HF_HOME': '/opt/huggingface', 'HF_HUB_DISABLE_TELEMETRY': '1',
                   'TOKENIZERS_PARALLELISM': 'false'})
             .run_function(cache_model)
             .env({'HF_HUB_OFFLINE': '1', 'TRANSFORMERS_OFFLINE': '1'})
             .add_local_file(ROOT / 'embedding_api.py', '/root/embedding_api.py', copy=True))


MAX_IMAGE_PIXELS = 40_000_000
DEFAULT_IMAGE_MAX_EDGE = 512
IMAGE_PREP_WORKERS = 4
_EXECUTOR_INIT_LOCK = threading.Lock()


def _prepare_image(image_bytes: bytes, max_edge: int = DEFAULT_IMAGE_MAX_EDGE):
    """GPU-only helper: decode, EXIF-orient, convert to RGB, and downscale to <= max_edge."""
    import io
    from PIL import Image, ImageOps
    from embedding_api import InvalidRequest

    if type(max_edge) is not int or not 64 <= max_edge <= 1024:
        raise InvalidRequest('input')
    Image.MAX_IMAGE_PIXELS = MAX_IMAGE_PIXELS
    bomb_error = getattr(Image, 'DecompressionBombError', ValueError)
    try:
        with Image.open(io.BytesIO(image_bytes)) as opened:
            width, height = opened.size
            if width < 1 or height < 1 or width * height > MAX_IMAGE_PIXELS:
                raise InvalidRequest('input')
            oriented = ImageOps.exif_transpose(opened)
            try:
                rgb = oriented.convert('RGB')
            finally:
                if oriented is not opened:
                    oriented.close()
        width, height = rgb.size
        longest = max(width, height)
        if longest > max_edge:
            if width >= height:
                new_size = (max_edge, max(1, round(height * max_edge / width)))
            else:
                new_size = (max(1, round(width * max_edge / height)), max_edge)
            resized = rgb.resize(new_size, Image.Resampling.BICUBIC)
            rgb.close()
            return resized
        return rgb
    except InvalidRequest:
        raise
    except (ValueError, OSError, SyntaxError, bomb_error):
        raise InvalidRequest('input') from None


def _prepare_image_isolated(item):
    """Prepare one image item, isolating InvalidRequest to None for batch sibling safety."""
    from embedding_api import InvalidRequest
    try:
        return _prepare_image(item['bytes'], item.get('max_edge', DEFAULT_IMAGE_MAX_EDGE))
    except InvalidRequest:
        # Isolate per-item decode/pixel-bound failures so sibling requests in
        # the same dynamic GPU batch still succeed; web() maps None to HTTP 400.
        return None


# A list lets Modal fall back when one GPU type has no capacity; all fit the model.
@app.cls(image=gpu_image, gpu=['L4', 'A10G', 'L40S'], cpu=4, memory=8192, timeout=90,
         min_containers=MIN_CONTAINERS, max_containers=MAX_CONTAINERS, scaledown_window=60)
class Encoder:
    def _get_image_executor(self):
        executor = getattr(self, '_image_executor', None)
        if executor is None:
            with _EXECUTOR_INIT_LOCK:
                executor = getattr(self, '_image_executor', None)
                if executor is None:
                    executor = ThreadPoolExecutor(
                        max_workers=IMAGE_PREP_WORKERS,
                        thread_name_prefix='image-prep',
                    )
                    self._image_executor = executor
        return executor

    @modal.enter()
    def load(self):
        from huggingface_hub import ModelCard
        from sentence_transformers import SentenceTransformer
        import torch
        # Recheck the baked model card before loading any weights.
        if ModelCard.load('/model/README.md').data.license != 'apache-2.0':
            raise ValueError('pinned model card licence must be Apache-2.0')
        self._get_image_executor()
        self.model = SentenceTransformer('/model', device='cuda', local_files_only=True,
            config_kwargs={'audio_config': None},
            model_kwargs={'torch_dtype': torch.bfloat16})

    # Modal allows a single @modal.batched method and no other @modal.method on the
    # same class. Accepting either text strings or image dicts lets text and image
    # requests share one warm GPU container with dynamic batching.
    @modal.batched(max_batch_size=32, wait_ms=20)
    def encode(self, items: list) -> list[bytes | None]:
        from embedding_api import encode_batch, pack_float32_rows

        if all(isinstance(item, str) for item in items):
            return encode_batch(self.model, items, packed=True)

        results: list[bytes | None] = [None] * len(items)
        text_indices, text_inputs = [], []
        image_entries = []
        for index, item in enumerate(items):
            if isinstance(item, str):
                text_indices.append(index)
                text_inputs.append(item)
            else:
                image_entries.append((index, item))

        pure_indices, pure_inputs = [], []
        joint_indices, joint_inputs = [], []
        images = []
        try:
            prepared_images = []
            if len(image_entries) == 1:
                image = _prepare_image_isolated(image_entries[0][1])
                if image is not None:
                    images.append(image)
                prepared_images.append(image)
            elif len(image_entries) > 1:
                executor = self._get_image_executor()
                futures = [executor.submit(_prepare_image_isolated, item) for _, item in image_entries]
                first_error = None
                for future in futures:
                    try:
                        image = future.result()
                    except BaseException as exc:
                        if first_error is None:
                            first_error = exc
                    else:
                        if image is not None:
                            images.append(image)
                        prepared_images.append(image)
                if first_error is not None:
                    raise first_error

            for (index, item), image in zip(image_entries, prepared_images):
                if image is None:
                    continue
                text = item.get('text')
                if text is not None:
                    joint_indices.append(index)
                    # Keep 'text' first so title/text prompt tokens stay at position 1
                    # right after <bos> even when text has no explicit <|image|> token.
                    joint_inputs.append({'text': text, 'image': image})
                else:
                    pure_indices.append(index)
                    pure_inputs.append(image)

            if text_inputs:
                for index, vector in zip(text_indices, encode_batch(self.model, text_inputs, packed=True)):
                    results[index] = vector

            for indices, batch in ((pure_indices, pure_inputs), (joint_indices, joint_inputs)):
                if not batch:
                    continue
                vectors = self.model.encode(
                    batch,
                    prompt='',
                    batch_size=8,
                    show_progress_bar=False,
                    convert_to_numpy=True,
                    normalize_embeddings=True,
                )
                for index, vector in zip(indices, pack_float32_rows(vectors, len(batch))):
                    results[index] = vector
        finally:
            for image in images:
                image.close()
        return results

# Authentication and validation run on CPU before any GPU dispatch. GPU containers
# receive no bearer secret. Both layers scale to zero by default.
web_image = (modal.Image.debian_slim(python_version='3.12')
             .add_local_file(ROOT / 'embedding_api.py', '/root/embedding_api.py', copy=True))


@app.function(image=web_image, secrets=[modal.Secret.from_name('quivr-embeddinggemma', required_keys=['EMBED_API_KEY'])],
              min_containers=0, max_containers=4, scaledown_window=60, timeout=90)
@modal.concurrent(max_inputs=32)
@modal.asgi_app()
def web():
    import asyncio
    from embedding_api import InvalidRequest, create_app
    encoder = Encoder()

    async def embed(texts):
        # Each call supplies one text; Modal assembles dynamic GPU batches and
        # gather preserves OpenAI's request order even when calls complete out of order.
        return await asyncio.gather(*(encoder.encode.remote.aio(text) for text in texts))

    async def encode_one(item):
        payload = item['text'] if item['type'] == 'text' else item
        vector = await encoder.encode.remote.aio(payload)
        if vector is None:
            raise InvalidRequest('input')
        return vector

    async def embed_multimodal(items):
        # Each call supplies one item to the unified @modal.batched encoder while
        # gather preserves exact OpenAI request index order.
        return await asyncio.gather(*(encode_one(item) for item in items))

    return create_app(os.environ['EMBED_API_KEY'], embed, embed_multimodal=embed_multimodal)
