"""Fail when a denylisted term appears in the repository or in piped text.

The denylist stores salted SHA-256 digests, never the terms themselves, so the
list can live in a public repository. Terms are compared as whole words after
splitting on punctuation, and also on case and digit changes, one or two words
long. File paths are checked as well as file contents.

    python3 scripts/denylist.py                 # scan tracked and untracked files
    python3 scripts/denylist.py --stdin < msg   # check a commit message or PR body
    python3 scripts/denylist.py --hash "term"   # print the line to add to the list

Hashing hides the terms from casual reading and search, not from a brute-force
guess of short words.
"""
import argparse
from concurrent.futures import ProcessPoolExecutor
from functools import lru_cache
import hashlib
from itertools import chain
import os
import pathlib
import re
import subprocess
import sys
import unicodedata

ROOT = pathlib.Path(__file__).resolve().parent.parent
DENYLIST = ROOT / 'scripts' / 'denylist.sha256'
SALT = 'quivr-denylist:'
MAX_WORDS = 2
_SALT_BYTES = SALT.encode()
# An uppercase run before lowercase leaves its last letter for the next word.
_CASE_WORD = re.compile(r'[A-Z]?[a-z]+|[A-Z]+(?![a-z])|[0-9]+')
_WORD = re.compile(r'[A-Za-z0-9]+')
# Checksums are opaque, not prose: go.sum/lock-file digests and long standalone
# base64 or hex tokens. Paths and identifiers keep being split into words.
_CHECKSUM = re.compile(r'(?:\bh1:|\bsha(?:1|256|384|512)-)[A-Za-z0-9+/]+=*')
_BLOB = re.compile(r'''(?<![^\s"'`])[A-Za-z0-9+/]{40,}=*(?![^\s"'`,])''')
_DIGIT = re.compile(r'[0-9]')
_HEX_BLOB = re.compile(r'^[0-9A-Fa-f]{40,}$')
_PROSE_SEGMENT = re.compile(r'[A-Z]?[a-z]{3,}')


def _fold(text):
    """NFKD-fold diacritics to ASCII so accented variants match plain denylist entries."""
    if text.isascii():
        return text
    return ''.join(ch for ch in unicodedata.normalize('NFKD', text) if unicodedata.category(ch) != 'Mn')


def _is_opaque_blob(value):
    # Random hex/base64 checksums have many digits. Pure hex and base64 with
    # +/= punctuation are always opaque; unpadded alphanumeric base64 mixes
    # uppercase, lowercase, and digits without prose/CamelCase word runs.
    if len(_DIGIT.findall(value)) < 4:
        return False
    if _HEX_BLOB.match(value) or any(ch in value for ch in '+/='):
        return True
    if any(ch.isupper() for ch in value) and any(ch.islower() for ch in value):
        prose_chars = sum(len(seg) for seg in _PROSE_SEGMENT.findall(value))
        return prose_chars * 2 < len(value)
    return False


def _opaque(text):
    if 'h1:' in text or 'sha' in text:
        text = _CHECKSUM.sub(' ', text)
    if len(text) >= 40:
        text = _BLOB.sub(lambda m: ' ' if _is_opaque_blob(m.group()) else m.group(), text)
    return text


def _raw_words(text):
    if text.isascii():
        return _WORD.findall(text.lower())
    return list(map(str.lower, _WORD.findall(text)))


def _raw_tokens(text):
    return list(map(str.lower, _CASE_WORD.findall(_opaque(text))))


def words(text):
    return _raw_words(_fold(text))


def tokens(text):
    return _raw_tokens(_fold(text))


def digest(term):
    return hashlib.sha256(_SALT_BYTES + ' '.join(words(term)).encode()).hexdigest()


def load(path):
    lines = pathlib.Path(path).read_text().splitlines()
    return {line.strip() for line in lines if line.strip() and not line.startswith('#')}


def _bigrams(split):
    return map(' '.join, zip(split, split[1:]))


def _find_in_text(text, is_denied):
    ascii_only = text.isascii()
    prev_last = [None] * (2 if ascii_only else 4)
    for number, line in enumerate(text.splitlines(), 1):
        folded = _fold(line)
        splits = (_raw_words(folded), _raw_tokens(folded))
        if not ascii_only:
            splits += splits if folded == line else (_raw_words(line), _raw_tokens(line))
        seen = set()
        first_previous = prev_last[0]
        for idx, split in enumerate(splits):
            previous = prev_last[idx]
            prev_last[idx] = split[-1] if split else None
            if idx and split == splits[0] and previous == first_previous:
                continue
            if not split:
                continue
            across_line = () if previous is None else (previous + ' ' + split[0],)
            for term in chain(across_line, split, _bigrams(split)):
                if term not in seen and is_denied(term):
                    seen.add(term)
                    yield number, term


def find_in_text(text, hashes):
    seen_clean = set()

    def is_denied(term):
        if term in seen_clean:
            return False
        if hashlib.sha256(_SALT_BYTES + term.encode()).hexdigest() in hashes:
            return True
        seen_clean.add(term)
        return False

    yield from _find_in_text(text, is_denied)


def files(root):
    out = subprocess.run(
        ['git', '-C', str(root), 'ls-files', '-z', '--cached', '--others', '--exclude-standard'],
        check=True, capture_output=True,
    ).stdout
    return [pathlib.Path(name) for name in out.decode().split('\0') if name]


@lru_cache(maxsize=32768)
def _case_parts(word):
    return tuple(map(str.lower, _CASE_WORD.findall(word)))


def _collect_candidates(batch):
    root, paths = batch
    snapshots = []
    candidates = set()

    def collect(text):
        # Every in-line or adjacent-line pair also occurs in the flattened
        # stream. Extra pairs across empty lines are checked during reporting.
        raw = _WORD.findall(text)
        whole = list(map(str.lower, raw))
        visible = _opaque(text)
        if visible != text:
            raw = _WORD.findall(visible)
        case_split = list(chain.from_iterable(map(_case_parts, raw)))
        candidates.update(whole)
        candidates.update(_bigrams(whole))
        if case_split != whole:
            candidates.update(case_split)
            candidates.update(_bigrams(case_split))

    def collect_variants(text):
        collect(text)
        if not text.isascii():
            lines = text.splitlines()
            folded_lines = list(map(_fold, lines))
            for i, (line, folded) in enumerate(zip(lines, folded_lines)):
                if line != folded:
                    # Only a changed line can introduce folded candidates.
                    # Include both neighbors for adjacent-line bigrams.
                    collect('\n'.join(folded_lines[max(0, i - 1):i + 2]))

    for rel in paths:
        collect_variants(str(rel))
        path = root / rel
        text = None
        if path.is_file() and not path.is_symlink():
            data = path.read_bytes()
            if b'\0' not in data:
                text = data.decode('utf-8', 'replace')
                collect_variants(text)
        snapshots.append((rel, text))

    return candidates, snapshots


def _hashes_bytes(hashes):
    parsed = set()
    for value in hashes:
        try:
            parsed.add(bytes.fromhex(value))
        except (TypeError, ValueError):
            continue
    return frozenset(parsed)


_WORKER_HASHES = frozenset()
_WORKER_SEEN_CLEAN = set()
_WORKER_SHA256 = hashlib.sha256(_SALT_BYTES)


def _init_worker(hashes):
    global _WORKER_HASHES, _WORKER_SEEN_CLEAN, _WORKER_SHA256
    _WORKER_HASHES = _hashes_bytes(hashes)
    _WORKER_SEEN_CLEAN = set()
    _WORKER_SHA256 = hashlib.sha256(_SALT_BYTES)


def _is_denied_candidate(term):
    candidate = _WORKER_SHA256.copy()
    candidate.update(term.encode('ascii'))
    return candidate.digest() in _WORKER_HASHES


def _scan_batch(batch):
    candidates, snapshots = _collect_candidates(batch)
    unchecked = candidates - _WORKER_SEEN_CLEAN
    denied = {term for term in unchecked if _is_denied_candidate(term)}
    _WORKER_SEEN_CLEAN.update(unchecked - denied)
    if not denied:
        return []
    is_denied = denied.__contains__
    found = []
    for rel, text in snapshots:
        for _, term in _find_in_text(str(rel), is_denied):
            found.append((rel, 0, term))
        if text is not None:
            for number, term in _find_in_text(text, is_denied):
                found.append((rel, number, term))
    return found


def scan(root, hashes, *, workers=1):
    root = pathlib.Path(root)
    paths = files(root)
    batch_size = 64
    batches = [(root, paths[i:i + batch_size]) for i in range(0, len(paths), batch_size)]
    worker_count = min(workers, len(batches))
    if worker_count <= 1:
        _init_worker(hashes)
        return list(chain.from_iterable(map(_scan_batch, batches)))
    with ProcessPoolExecutor(
        max_workers=worker_count, initializer=_init_worker, initargs=(hashes,),
    ) as pool:
        return list(chain.from_iterable(pool.map(_scan_batch, batches)))


def main(argv=None, stdin=sys.stdin, stdout=sys.stdout, *, scan_workers=1):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('--denylist', default=str(DENYLIST))
    parser.add_argument('--root', default=str(ROOT))
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--stdin', action='store_true', help='check text read from standard input')
    mode.add_argument('--hash', metavar='TERM', help='print the digest line for TERM')
    args = parser.parse_args(argv)
    if args.hash is not None:
        if not 1 <= len(words(args.hash)) <= MAX_WORDS:
            parser.error(f'a term must be 1 to {MAX_WORDS} words')
        print(digest(args.hash), file=stdout)
        return 0
    hashes = load(args.denylist)
    if args.stdin:
        found = [('<stdin>', n, t) for n, t in find_in_text(stdin.read(), hashes)]
    else:
        found = scan(args.root, hashes, workers=scan_workers)
    for path, number, term in found:
        print(f'{path}:{number}: denylisted term "{term}"', file=stdout)
    if found:
        print(f'{len(found)} denylisted occurrence(s); see scripts/denylist.py', file=stdout)
        return 1
    return 0


if __name__ == '__main__':
    cpu_count = len(os.sched_getaffinity(0)) if hasattr(os, 'sched_getaffinity') else os.cpu_count()
    sys.exit(main(scan_workers=min(12, cpu_count or 1)))
