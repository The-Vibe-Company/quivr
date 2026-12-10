"""Internal JSON encodings used by protocol and persistence bounds."""
from __future__ import annotations

import json
import math
import re
from json.encoder import encode_basestring
from typing import Any

_SAFE_INT = 1 << 53
_ESCAPE_RE = re.compile(r"[<>&\u2028\u2029]")
_ESCAPE_REPLACEMENTS = {
    "<": r"\u003c",
    ">": r"\u003e",
    "&": r"\u0026",
    "\u2028": r"\u2028",
    "\u2029": r"\u2029",
}


def _format_go_float(value: float) -> str:
    if value == 0:
        return "-0" if math.copysign(1.0, value) < 0 else "0"

    text = float.__repr__(value).lower()
    use_exponent = abs(value) < 1e-6 or abs(value) >= 1e21
    if "e" not in text:
        return text[:-2] if text.endswith(".0") else text

    mantissa, exponent_text = text.split("e", 1)
    exponent = int(exponent_text)
    if use_exponent:
        if mantissa.endswith(".0"):
            mantissa = mantissa[:-2]
        return f"{mantissa}e{exponent:+d}"

    sign = ""
    if mantissa.startswith("-"):
        sign, mantissa = "-", mantissa[1:]
    whole, _, fraction = mantissa.partition(".")
    digits = whole + fraction
    decimal_index = len(whole) + exponent
    if decimal_index <= 0:
        fixed = "0." + ("0" * -decimal_index) + digits
    elif decimal_index >= len(digits):
        fixed = digits + ("0" * (decimal_index - len(digits)))
    else:
        fixed = digits[:decimal_index] + "." + digits[decimal_index:]
    return sign + fixed


def _go_float(value: float) -> str:
    """Format a Python float as Go's encoding/json formats float64 values."""
    if not math.isfinite(value):
        raise ValueError("Out of range float values are not JSON compliant: " + repr(value))
    return _format_go_float(value)


def _go_json_float(value: float) -> str:
    return _go_float(float.__float__(value))


def _go_int(number: int) -> str:
    if type(number) is int:
        if -_SAFE_INT <= number <= _SAFE_INT:
            return int.__repr__(number)
        try:
            return _format_go_float(float(number))
        except OverflowError:
            return _go_float(float(int.__repr__(number)))
    return _go_float(float(int.__repr__(number)))


def _escape_match(match: re.Match[str]) -> str:
    return _ESCAPE_REPLACEMENTS[match.group()]


def _escape_html(encoded: str) -> str:
    if _ESCAPE_RE.search(encoded) is None:
        return encoded
    return _ESCAPE_RE.sub(_escape_match, encoded)


def _make_iterencode_go(
    markers: dict[int, Any] | None,
    default: Any,
    encoder: Any,
    floatstr: Any,
    intstr: Any,
    intkey: Any,
    key_separator: str,
    item_separator: str,
    sort_keys: bool,
    skipkeys: bool,
):
    def _iterencode_list(lst: list[Any] | tuple[Any, ...]):
        if not lst:
            yield "[]"
            return
        if markers is not None:
            markerid = id(lst)
            if markerid in markers:
                raise ValueError("Circular reference detected")
            markers[markerid] = lst
        buf = "["
        first = True
        for value in lst:
            if first:
                first = False
            else:
                buf = item_separator
            if isinstance(value, str):
                yield buf + encoder(value)
            elif value is None:
                yield buf + "null"
            elif value is True:
                yield buf + "true"
            elif value is False:
                yield buf + "false"
            elif isinstance(value, int):
                yield buf + intstr(value)
            elif isinstance(value, float):
                yield buf + floatstr(value)
            else:
                yield buf
                if isinstance(value, (list, tuple)):
                    yield from _iterencode_list(value)
                elif isinstance(value, dict):
                    yield from _iterencode_dict(value)
                else:
                    yield from _iterencode(value)
        yield "]"
        if markers is not None:
            del markers[markerid]

    def _iterencode_dict(dct: dict[Any, Any]):
        if not dct:
            yield "{}"
            return
        if markers is not None:
            markerid = id(dct)
            if markerid in markers:
                raise ValueError("Circular reference detected")
            markers[markerid] = dct
        yield "{"
        first = True
        items = sorted(dct.items()) if sort_keys else dct.items()
        for key, value in items:
            if isinstance(key, str):
                pass
            elif isinstance(key, float):
                key = floatstr(key)
            elif key is True:
                key = "true"
            elif key is False:
                key = "false"
            elif key is None:
                key = "null"
            elif isinstance(key, int):
                key = intkey(key)
            elif skipkeys:
                continue
            else:
                raise TypeError(
                    f"keys must be str, int, float, bool or None, "
                    f"not {key.__class__.__name__}"
                )
            if first:
                first = False
            else:
                yield item_separator
            yield encoder(key)
            yield key_separator
            if isinstance(value, str):
                yield encoder(value)
            elif value is None:
                yield "null"
            elif value is True:
                yield "true"
            elif value is False:
                yield "false"
            elif isinstance(value, int):
                yield intstr(value)
            elif isinstance(value, float):
                yield floatstr(value)
            else:
                if isinstance(value, (list, tuple)):
                    yield from _iterencode_list(value)
                elif isinstance(value, dict):
                    yield from _iterencode_dict(value)
                else:
                    yield from _iterencode(value)
        yield "}"
        if markers is not None:
            del markers[markerid]

    def _iterencode(value: Any):
        if isinstance(value, str):
            yield encoder(value)
        elif value is None:
            yield "null"
        elif value is True:
            yield "true"
        elif value is False:
            yield "false"
        elif isinstance(value, int):
            yield intstr(value)
        elif isinstance(value, float):
            yield floatstr(value)
        elif isinstance(value, (list, tuple)):
            yield from _iterencode_list(value)
        elif isinstance(value, dict):
            yield from _iterencode_dict(value)
        else:
            if markers is not None:
                markerid = id(value)
                if markerid in markers:
                    raise ValueError("Circular reference detected")
                markers[markerid] = value
            value = default(value)
            yield from _iterencode(value)
            if markers is not None:
                del markers[markerid]

    return _iterencode


class _GoStorageEncoder(json.JSONEncoder):
    """Compact encoder with Go's float formatting and JSON string escaping."""

    def __init__(self) -> None:
        super().__init__(ensure_ascii=False, separators=(",", ":"), allow_nan=False)

    def iterencode(self, value: Any, _one_shot: bool = False):
        markers = {} if self.check_circular else None
        iterencode = _make_iterencode_go(
            markers, self.default, encode_basestring, _go_json_float, _go_int,
            int.__repr__, self.key_separator, self.item_separator,
            self.sort_keys, self.skipkeys,
        )
        return iterencode(value)


def storage_encoded(value: Any) -> bytes:
    """Encode compact JSON with the escaping used by Go's persisted JSON."""
    # Connector and ingestion responses arrive at the engine as JSON. Its
    # generic decoder stores every JSON number as float64 before marshalling
    # the persisted value, so format integer tokens as float64 while encoding.
    encoded = "".join(_GoStorageEncoder().iterencode(value))
    return _escape_html(encoded).encode()
