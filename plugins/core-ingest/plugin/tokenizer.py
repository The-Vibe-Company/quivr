"""Persistent pinned tokenizer of the core.ingest plugin. stdout is protocol JSON, never diagnostics or source logs.

Loads the pinned tokenizer once (checking the tokenizers version and the tokenizer.json digest): one
JSON request per stdin line, one JSON response per stdout line. The first line is "ready" once the
tokenizer is loaded. A request over the batch limits gets "null"; any framing problem ends the process.
"""
import hashlib, json, pathlib, sys
import tokenizers
from tokenizers import Tokenizer

TOKENIZERS_VERSION = '0.23.2'
TOKENIZER_SHA256 = '0b44a9d7b51c3c62626640cda0e2c2f70fdacdc25bbbd68038369d14ebdf4c39'
MAX_REQUEST_BYTES = 4 * 1024 * 1024
MAX_ITEMS = 512
MAX_TEXT_BYTES = 2 * 1024 * 1024
STDIO_BUFFER = 1 << 20


def load(path):
    if tokenizers.__version__ != TOKENIZERS_VERSION: raise ValueError('tokenizer version mismatch')
    data = pathlib.Path(path).read_bytes()
    if hashlib.sha256(data).hexdigest() != TOKENIZER_SHA256: raise ValueError('tokenizer checksum mismatch')
    tokenizer = Tokenizer.from_str(data.decode('utf-8')); tokenizer.no_truncation(); tokenizer.no_padding()
    return tokenizer


# Compact separators: the Go side only parses the JSON, so the default ", "/": " padding is wasted bytes.
encode_json = json.JSONEncoder(ensure_ascii=True, separators=(',', ':')).encode


def utf8_len(text):
    # ASCII strings are their own UTF-8 encoding; anything else is encoded, which still rejects lone surrogates.
    return len(text) if text.isascii() else len(text.encode('utf-8'))


def encode(tokenizer, request):
    if len(request) > MAX_ITEMS or sum(utf8_len(x['text']) for x in request) > MAX_TEXT_BYTES: raise ValueError('tokenizer batch limit')
    # Rust encode_batch takes one add_special_tokens flag per call: group the items by flag, encode each group in
    # one call (a lone item keeps the single encode) and put the results back in request order.
    plain, special = [], []
    for index, item in enumerate(request):
        flag = item['special']
        if flag is True: special.append(index)
        elif flag is False: plain.append(index)
        else: raise TypeError('tokenizer special flag')
    result = [None] * len(request)
    for indexes, flag in ((plain, False), (special, True)):
        if len(indexes) == 1:
            encodings = (tokenizer.encode(request[indexes[0]]['text'], add_special_tokens=flag),)
        elif indexes:
            encodings = tokenizer.encode_batch([request[i]['text'] for i in indexes], add_special_tokens=flag)
        else:
            continue
        for i, encoded in zip(indexes, encodings):
            result[i] = {'tokens': len(encoded), 'offsets': encoded.offsets}
    return result


def serve():
    tokenizer = load(sys.argv[1])
    # Nothing has been read or written yet: reopen stdio as 1 MiB binary buffers (one syscall per typical response).
    stdin = open(sys.stdin.fileno(), 'rb', buffering=STDIO_BUFFER, closefd=False)
    stdout = open(sys.stdout.fileno(), 'wb', buffering=STDIO_BUFFER, closefd=False)
    stdout.write(b'ready\n'); stdout.flush()
    while True:
        line = stdin.readline(MAX_REQUEST_BYTES + 2)
        if not line: return
        if not line.endswith(b'\n'): raise ValueError('tokenizer request framing')
        try:
            response = encode_json(encode(tokenizer, json.loads(line))).encode('ascii')
        except Exception:
            response = b'null'
        stdout.write(response); stdout.write(b'\n'); stdout.flush()


try: serve()
except Exception:
    sys.stderr.write('tokenizer server failed\n'); sys.exit(1)
