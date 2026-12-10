"""Authenticated TEI rerank boundary with no Modal or ML dependencies."""
import hmac
import json
import math
from dataclasses import dataclass

MAX_BODY = 8 * 1024 * 1024
MAX_TEXT_BYTES = 8 * 1024
MAX_TEXTS = 128
MAX_INSTRUCTION_BYTES = 2048
DEFAULT_MAX_BATCH_TOKENS = 12288
DEFAULT_MAX_BATCH_SIZE = 32

# Prompt protocol from the Qwen3-Reranker model card.
QWEN_PREFIX = (
    '<|im_start|>system\nJudge whether the Document meets the requirements based on the '
    'Query and the Instruct provided. Note that the answer can only be "yes" or "no".'
    '<|im_end|>\n<|im_start|>user\n'
)
QWEN_SUFFIX = '<|im_end|>\n<|im_start|>assistant\n<think>\n\n</think>\n\n'
QWEN_INSTRUCTION = 'Given a web search query, retrieve relevant passages that answer the query'
QWEN_DOCUMENT_PREFIX = '<Document>: '


class InvalidRequest(ValueError):
    pass


@dataclass(frozen=True)
class RerankRequest:
    query: str
    texts: list[str]
    instruction: str | None
    truncate: bool
    truncation_direction: str
    raw_score: bool
    return_text: bool


def unique_members(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise InvalidRequest()
        result[key] = value
    return result


def checked_text(text, limit, param):
    try:
        if isinstance(text, str) and text.strip() and '\x00' not in text and (
            # ASCII strings encode one byte per character: O(1) after the cached isascii() flag check.
            len(text) if text.isascii() else len(text.encode())
        ) <= limit:
            return text
    except UnicodeError:
        pass
    raise InvalidRequest(param)


def parse_request(body):
    if not isinstance(body, dict):
        raise InvalidRequest()
    query = checked_text(body.get('query'), MAX_TEXT_BYTES, 'query')
    texts = body.get('texts')
    if not isinstance(texts, list) or not 1 <= len(texts) <= MAX_TEXTS:
        raise InvalidRequest('texts')
    for text in texts:
        checked_text(text, MAX_TEXT_BYTES, 'texts')

    instruction = body.get('instruction')
    if instruction is not None:
        checked_text(instruction, MAX_INSTRUCTION_BYTES, 'instruction')

    for option in ('raw_score', 'raw_scores', 'truncate', 'return_text'):
        if option == 'truncate' and body.get(option) is None:
            continue
        if type(body.get(option, False)) is not bool:
            raise InvalidRequest(option)
    if 'raw_score' in body and 'raw_scores' in body and body['raw_score'] != body['raw_scores']:
        raise InvalidRequest('raw_score')
    raw_score = body.get('raw_score', body.get('raw_scores', False))
    direction = body.get('truncation_direction', 'Right')
    if not isinstance(direction, str) or direction.lower() not in ('left', 'right'):
        raise InvalidRequest('truncation_direction')
    return RerankRequest(query, texts, instruction, bool(body.get('truncate')), direction.lower(),
                         raw_score, body.get('return_text', False))


def qwen_query_prefix(query, instruction):
    return f'<Instruct>: {instruction or QWEN_INSTRUCTION}\n<Query>: {query}\n'


def qwen_pair(query, text, instruction):
    return qwen_query_prefix(query, instruction) + QWEN_DOCUMENT_PREFIX + text


def classifier_query(query, instruction):
    return f'{instruction}\n{query}' if instruction is not None else query


def estimate_token_length(item):
    """Exact token count for tokenized features/sequences, or conservative UTF-8 byte bound for raw text."""
    if isinstance(item, dict) and 'input_ids' in item:
        return len(item['input_ids'])
    if isinstance(item, str):
        return max(1, len(item) if item.isascii() else len(item.encode('utf-8')))
    return len(item)


def plan_dynamic_batches(items, *, max_batch_tokens=DEFAULT_MAX_BATCH_TOKENS,
                         max_batch_size=DEFAULT_MAX_BATCH_SIZE, length_fn=estimate_token_length):
    """Group item indices ascending by length within padded-token and batch-size budgets.

    Each returned batch is a list of original 0-based indices. Because items are sorted ascending,
    adding an item of length L to a batch of size k gives a padded tensor footprint of (k + 1) * L.
    A single item whose own length exceeds max_batch_tokens forms a singleton batch.
    """
    if type(max_batch_tokens) is not int or max_batch_tokens < 1:
        raise ValueError('max_batch_tokens must be a positive integer')
    if type(max_batch_size) is not int or max_batch_size < 1:
        raise ValueError('max_batch_size must be a positive integer')
    if not items:
        return []
    ordered = []
    for index, item in enumerate(items):
        length = length_fn(item)
        if type(length) is not int or length < 0:
            raise ValueError('item token length must be a non-negative integer')
        ordered.append((length, index))
    ordered.sort()

    batches = []
    current = []
    for length, index in ordered:
        next_size = len(current) + 1
        if current and (next_size > max_batch_size or next_size * length > max_batch_tokens):
            batches.append(current)
            current = []
        current.append(index)
    if current:
        batches.append(current)
    return batches


def unsort_scores(batches, batch_scores):
    """Restore per-batch scores back to original 0..N-1 input order."""
    if len(batches) != len(batch_scores):
        raise ValueError('batch_scores count must match batches count')
    total = sum(len(batch) for batch in batches)
    restored = [None] * total
    for indices, scores in zip(batches, batch_scores):
        if len(indices) != len(scores):
            raise ValueError('score batch length must match index batch length')
        for index, score in zip(indices, scores):
            if type(index) is not int or not 0 <= index < total or restored[index] is not None:
                raise ValueError('batches must be a permutation of 0..N-1')
            restored[index] = score
    return restored


def score_dynamic_batches(items, score_batch, *, max_batch_tokens=DEFAULT_MAX_BATCH_TOKENS,
                          max_batch_size=DEFAULT_MAX_BATCH_SIZE, length_fn=estimate_token_length):
    """Score items in length-sorted token-budget batches and restore original request order."""
    batches = plan_dynamic_batches(
        items, max_batch_tokens=max_batch_tokens, max_batch_size=max_batch_size, length_fn=length_fn,
    )
    batch_scores = [score_batch([items[index] for index in indices]) for indices in batches]
    return unsort_scores(batches, batch_scores)


def shared_token_prefix_len(sequences, *, min_suffix_len=1):
    """Longest common token prefix length across sequences while retaining min_suffix_len tokens."""
    if type(min_suffix_len) is not int or min_suffix_len < 0:
        raise ValueError('min_suffix_len must be a non-negative integer')
    if len(sequences) < 2:
        return 0
    limit = min(len(seq) for seq in sequences) - min_suffix_len
    if limit <= 0:
        return 0
    first = sequences[0]
    others = sequences[1:]
    prefix_len = 0
    while prefix_len < limit:
        token = first[prefix_len]
        for seq in others:
            if seq[prefix_len] != token:
                return prefix_len
        prefix_len += 1
    return prefix_len


def plan_packed_batches(items, *, max_batch_tokens=DEFAULT_MAX_BATCH_TOKENS,
                        max_batch_size=DEFAULT_MAX_BATCH_SIZE, length_fn=estimate_token_length):
    """Group item indices ascending by length within an unpadded (packed varlen) token budget.

    Unlike `plan_dynamic_batches`, packed FlashAttention varlen rows carry zero padding tokens, so
    the token footprint of a batch is `sum(lengths)` rather than `len(batch) * max(lengths)`.
    A single item whose own length exceeds `max_batch_tokens` still forms a singleton batch.
    """
    if type(max_batch_tokens) is not int or max_batch_tokens < 1:
        raise ValueError('max_batch_tokens must be a positive integer')
    if type(max_batch_size) is not int or max_batch_size < 1:
        raise ValueError('max_batch_size must be a positive integer')
    if not items:
        return []
    ordered = []
    for index, item in enumerate(items):
        length = length_fn(item)
        if type(length) is not int or length < 0:
            raise ValueError('item token length must be a non-negative integer')
        ordered.append((length, index))
    ordered.sort()

    batches = []
    current = []
    current_tokens = 0
    for length, index in ordered:
        if current and (len(current) + 1 > max_batch_size or current_tokens + length > max_batch_tokens):
            batches.append(current)
            current = []
            current_tokens = 0
        current.append(index)
        current_tokens += length
    if current:
        batches.append(current)
    return batches


def pack_sequence_metadata(sequences):
    """Pack variable-length token-id sequences into one unpadded row with per-sequence position resets.

    Returns a dict with:
      - `input_ids`: flat concatenated token ids of length `T = sum(len(s) for s in sequences)`
      - `position_ids`: flat per-sequence `0..len(s)-1` positions of length `T`
      - `cu_seqlens`: cumulative lengths `[0, L_0, L_0 + L_1, ..., T]` (length `len(sequences) + 1`)
      - `max_seqlen`: maximum individual sequence length
      - `last_token_indices`: index of each sequence's final token in the flat packed row
    """
    if not sequences:
        raise ValueError('sequences must be non-empty')
    flat_ids = []
    position_ids = []
    cu_seqlens = [0]
    last_token_indices = []
    max_seqlen = 0
    offset = 0
    for seq in sequences:
        length = len(seq)
        if length < 1:
            raise ValueError('each sequence must contain at least one token')
        flat_ids.extend(seq)
        position_ids.extend(range(length))
        offset += length
        cu_seqlens.append(offset)
        last_token_indices.append(offset - 1)
        if length > max_seqlen:
            max_seqlen = length
    return {
        'input_ids': flat_ids,
        'position_ids': position_ids,
        'cu_seqlens': cu_seqlens,
        'max_seqlen': max_seqlen,
        'last_token_indices': last_token_indices,
    }


def should_use_prefix_kv_with_varlen(lengths, prefix_len, *, max_batch_tokens=DEFAULT_MAX_BATCH_TOKENS,
                                     max_batch_size=DEFAULT_MAX_BATCH_SIZE, min_savings_ratio=0.35):
    """Decide whether shared prefix KV beats padding-free varlen packing for `fa2`/`fa3`.

    `flash_attn_varlen_func` expects contiguous per-sequence slices (`cu_seqlens_k`), so a single
    packed row `(1, sum(S_i))` cannot share one `(1, H, P, D)` prefix `past_key_values` across
    packed suffixes without leaking cross-document attention or duplicating prefix KV `B` times.
    We therefore keep the prefix-KV path when the shared prefix saves at least `min_savings_ratio`
    of total tokens (e.g. `/v1/classify` `article_first` or single-document static-prefix reuse),
    and use padding-free full-sequence varlen packing (`use_cache=False`) otherwise.
    """
    if not lengths or prefix_len <= 0:
        return False
    if any(length <= prefix_len for length in lengths):
        return False
    if len(lengths) == 1:
        return True
    total_full = sum(lengths)
    if total_full <= 0:
        return False
    suffix_lengths = [length - prefix_len for length in lengths]
    suffix_batches = plan_dynamic_batches(
        suffix_lengths, max_batch_tokens=max_batch_tokens, max_batch_size=max_batch_size,
        length_fn=lambda length: length,
    )
    padded_suffix_tokens = sum(len(batch) * max(suffix_lengths[i] for i in batch) for batch in suffix_batches)
    return (prefix_len + padded_suffix_tokens) <= (1.0 - min_savings_ratio) * total_full


def logit_margin(logits):
    """Single relevance logit or positive minus negative class logits."""
    if len(logits) == 1:
        return logits[0]
    if len(logits) == 2:
        return logits[1] - logits[0]
    raise RuntimeError('expected one or two logits per pair')


def sigmoid(margin):
    # The negative branch avoids overflow on even very negative logits.
    if margin < 0:
        exp_margin = math.exp(margin)
        return exp_margin / (1 + exp_margin)
    return 1 / (1 + math.exp(-margin))


def response_ranks(margins, request):
    if len(margins) != len(request.texts) or any(
        type(margin) not in (int, float) or not math.isfinite(margin) for margin in margins
    ):
        raise RuntimeError('invalid rerank margins')
    # Sort in logit space so probability saturation cannot change the ranking.
    ranks = []
    for index in sorted(range(len(margins)), key=margins.__getitem__, reverse=True):
        margin = margins[index]
        rank = {'index': index, 'score': margin if request.raw_score else sigmoid(margin),
                'raw_score': margin}
        if request.return_text:
            rank['text'] = request.texts[index]
        ranks.append(rank)
    return ranks


def create_app(token, score, *, model, revision):
    """Score asynchronously in request order, returning None on token overflow."""
    if not token or any(not '!' <= c <= '~' for c in token):
        raise ValueError('RERANKER_API_KEY must be a nonempty printable ASCII bearer token without spaces')
    expected = ('Bearer ' + token).encode()
    # /health depends only on create_app arguments, so it is encoded once on first use (lazily, so an
    # unserializable model/revision still fails at request time exactly as before).
    health = []

    async def app(scope, receive, send):
        if scope['type'] == 'lifespan':
            while True:
                message = await receive()
                if message['type'] == 'lifespan.startup':
                    await send({'type': 'lifespan.startup.complete'})
                elif message['type'] == 'lifespan.shutdown':
                    await send({'type': 'lifespan.shutdown.complete'})
                    return
        if scope['type'] != 'http':
            return

        async def send_raw(status, raw, headers):
            await send({'type': 'http.response.start', 'status': status, 'headers': headers})
            await send({'type': 'http.response.body', 'body': raw})

        async def reply(status, body):
            raw = json.dumps(body, allow_nan=False, separators=(',', ':')).encode()
            headers = [(b'content-type', b'application/json'), (b'content-length', str(len(raw)).encode())]
            if status == 401:
                headers.append((b'www-authenticate', b'Bearer'))
            await send_raw(status, raw, headers)

        async def error(status, code, param=None):
            await reply(status, {'error': {'code': code, 'param': param}})

        authorization = None
        authorization_count = 0
        for name, value in scope.get('headers', ()):
            if name.lower() == b'authorization':
                authorization = value
                authorization_count += 1
        if authorization_count != 1 or not hmac.compare_digest(authorization, expected):
            await error(401, 'unauthorized')
            return
        path, method = scope['path'], scope['method']
        if path == '/health' and method == 'GET':
            if not health:
                raw = json.dumps({'status': 'ok', 'model': model, 'revision': revision},
                                 allow_nan=False, separators=(',', ':')).encode()
                health.append((raw, ((b'content-type', b'application/json'),
                                     (b'content-length', str(len(raw)).encode()))))
            raw, headers = health[0]
            # A fresh list per response: ASGI servers and middleware may mutate the headers list.
            await send_raw(200, raw, list(headers))
            return
        if path not in ('/health', '/rerank'):
            await error(404, 'not_found')
            return
        if path != '/rerank' or method != 'POST':
            await error(405, 'method_not_allowed')
            return
        try:
            raw = None
            while True:
                message = await receive()
                if message['type'] == 'http.disconnect':
                    return
                chunk = message.get('body', b'')
                more_body = message.get('more_body', False)
                if raw is None and not more_body and type(chunk) is bytes:
                    # Single-chunk body (the common case): parse the bytes without a bytearray copy.
                    if len(chunk) > MAX_BODY:
                        raise InvalidRequest()
                    raw = chunk
                    break
                if raw is None:
                    raw = bytearray()
                if len(raw) + len(chunk) > MAX_BODY:
                    raise InvalidRequest()
                raw.extend(chunk)
                if not more_body:
                    break
            request = parse_request(json.loads(raw, object_pairs_hook=unique_members))
        except (ValueError, RecursionError) as exc:
            param = exc.args[0] if isinstance(exc, InvalidRequest) and exc.args else None
            await error(400, 'invalid_request', param)
            return

        try:
            margins = await score(request)
            ranks = response_ranks(margins, request) if margins is not None else None
        except Exception:
            # Dependency errors can contain input text. Return only a stable error code.
            await error(503, 'reranking_failed')
            return
        if ranks is None:
            await error(400, 'input_too_long', 'texts')
            return
        await reply(200, ranks)

    return app
