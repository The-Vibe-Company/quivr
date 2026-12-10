"""Text folding and word matching shared by keyword terms and field filters.

Text is compared folded: compatibility forms decomposed (NFKD), accents and
other combining marks removed, a few ligatures spelled out, then case folded.
A word is a run of Unicode letters and digits; everything else (spaces,
punctuation, apostrophes, hyphens) separates words.
"""
from __future__ import annotations

import re
import unicodedata
from functools import lru_cache
from typing import Sequence

_WORD = re.compile(r"[^\W_]+")
# Ligatures NFKD keeps as single letters.
_LIGATURES = str.maketrans({"œ": "oe", "Œ": "OE", "æ": "ae", "Æ": "AE", "ø": "o", "Ø": "O", "đ": "d", "Đ": "D", "ł": "l", "Ł": "L"})


def _fold_slowly(text: str) -> str:
    decomposed = unicodedata.normalize("NFKD", text.translate(_LIGATURES))
    return "".join(c for c in decomposed if not unicodedata.combining(c)).casefold()


# Code points folded so far; bounded so text with every code point cannot grow it without limit.
_FOLD_TABLE_LIMIT = 1 << 16


class _FoldTable(dict):
    """A str.translate table from a code point to its folded text, filled on first sight."""

    def __missing__(self, code: int) -> str:
        folded = _fold_slowly(chr(code))
        if len(self) < _FOLD_TABLE_LIMIT:
            self[code] = folded
        return folded


_FOLD_TABLE = _FoldTable()
# For ASCII text in one pass: letters lower-cased, digits kept, every other byte a space.
_ASCII_WORD_BYTES = bytes(byte if byte < 0x80 and chr(byte).isalnum() else 0x20 for byte in range(256)).lower()


def fold(text: str) -> str:
    # Folding maps each code point on its own: NFKD decomposes characters one
    # by one, its reordering only moves combining marks, which are all removed,
    # and ligatures and case folding take no context. One translate is enough.
    if text.isascii():
        # ASCII has no ligatures or combining marks, NFKD keeps it, and its case folding is lower().
        return text.lower()
    return text.translate(_FOLD_TABLE)


def words(text: str) -> list[str]:
    """The folded words of a text, in order."""
    if text.isascii():
        # The ASCII letters and digits are exactly what _WORD matches in ASCII text.
        return text.encode("ascii").translate(_ASCII_WORD_BYTES).decode("ascii").split()
    return _WORD.findall(fold(text))


@lru_cache(maxsize=4096)
def phrase(term: str) -> tuple[str, ...]:
    """The folded words of a query term, cached: saved searches repeat the same terms on every article."""
    return tuple(words(term))


def same_value(text: str) -> str:
    """A field value folded for whole-value comparison: folded, with runs of spaces collapsed."""
    return " ".join(fold(text).split())


class WordIndex:
    """Positions of every word of one text, to find words and phrases on word boundaries."""

    __slots__ = ("_words", "_positions")

    def __init__(self, text: str) -> None:
        self._words = tuple(words(text))
        positions: dict[str, list[int]] = {}
        for i, word in enumerate(self._words):
            found = positions.get(word)
            if found is None:
                positions[word] = [i]
            else:
                found.append(i)
        self._positions = positions

    def contains(self, phrase: Sequence[str]) -> bool:
        """True when the words of phrase appear consecutively, in order."""
        n = len(phrase)
        if n == 0:
            return False
        positions = self._positions
        if n == 1:
            return phrase[0] in positions
        # Anchor on the phrase word with the fewest occurrences, so a phrase
        # with a common word ("de", "the") scans only the rare word's positions.
        anchor, rarest = 0, None
        for offset, word in enumerate(phrase):
            found = positions.get(word)
            if found is None:
                return False
            if rarest is None or len(found) < len(rarest):
                anchor, rarest = offset, found
        target = tuple(phrase)
        all_words = self._words
        last_start = len(all_words) - n
        for position in rarest:
            start = position - anchor
            if 0 <= start <= last_start and all_words[start:start + n] == target:
                return True
        return False
