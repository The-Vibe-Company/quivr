"""Verify the narrowly specified HS256 engine request token, before dispatch."""
from __future__ import annotations

import base64
import hashlib
import hmac
import json
import os
import re
import threading
import time

ENV_KEYS = "QUIVR_PLUGIN_SIGNING_KEYS"
TOKEN_TYPE = "quivr-engine+jwt"

_BASE64URL = re.compile(r"\A[A-Za-z0-9_-]+\Z")
_BASE64URL_VALUES = {
    character: index
    for index, character in enumerate("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_")
}
_RING_LOCK = threading.Lock()
_RING_CACHE = None


def _decode(value: str) -> bytes:
    if not isinstance(value, str) or not _BASE64URL.match(value):
        raise ValueError("invalid base64url")
    remainder = len(value) % 4
    if remainder == 1:
        raise ValueError("invalid base64url")
    # Reject non-canonical trailing bits as well as padding and whitespace.
    if remainder == 2 and _BASE64URL_VALUES[value[-1]] & 0b1111:
        raise ValueError("invalid base64url")
    if remainder == 3 and _BASE64URL_VALUES[value[-1]] & 0b11:
        raise ValueError("invalid base64url")
    return base64.b64decode(value + "=" * (-len(value) % 4), altchars=b"-_", validate=True)


def _object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate JSON member")
        result[key] = value
    return result


def _json(raw):
    return json.loads(raw.decode("utf-8") if isinstance(raw, bytes) else raw, object_pairs_hook=_object)


def _key(raw):
    if not isinstance(raw, dict) or not isinstance(raw.get("id"), str) or not raw["id"]:
        raise ValueError("invalid key")
    secret = _decode(raw.get("secret"))
    start, end = raw.get("not_before", 0), raw.get("not_after", 0)
    if type(start) is not int or type(end) is not int or start < 0 or end < 0 or (end and end <= start) or len(secret) < 32:
        raise ValueError("invalid key")
    return raw["id"], secret, start, end


def _parse_ring(raw):
    try:
        document = _json(raw)
        keys = document["keys"]
        if not isinstance(keys, list) or not keys or len(keys) > 16:
            return None
        parsed = {}
        for raw_key in keys:
            key_id, secret, start, end = _key(raw_key)
            if key_id in parsed:
                return None
            parsed[key_id] = (secret, start, end)
        active = document.get("active")
        if active not in parsed:
            return None
        return active, parsed
    except (ValueError, TypeError, KeyError, IndexError, UnicodeError, OverflowError, RecursionError):
        return None


def _current_ring():
    global _RING_CACHE
    with _RING_LOCK:
        raw = os.environ.get(ENV_KEYS, "")
        cached = _RING_CACHE
        if cached is not None and cached[0] == raw:
            return cached[1]
        ring = _parse_ring(raw)
        _RING_CACHE = (raw, ring)
        return ring


def verify(authorization: str, audience: str, method: str, target: str, body: bytes) -> bool:
    """Fail closed; diagnostics must never contain tokens or key material."""
    try:
        if not authorization.startswith("Bearer ") or len(authorization) > 8192:
            return False
        header64, claims64, signature64 = authorization[7:].split(".")
        header = _json(_decode(header64))
        if not isinstance(header, dict) or set(header) != {"alg", "typ", "kid"} or header["alg"] != "HS256" or header["typ"] != TOKEN_TYPE:
            return False
        now = int(time.time())
        ring = _current_ring()
        if ring is None:
            return False
        _, keys = ring
        key = keys.get(header["kid"])
        if key is None:
            return False
        selected, start, end = key
        if start > now or (end and now >= end):
            return False
        expected = hmac.digest(selected, (header64 + "." + claims64).encode("ascii"), "sha256")
        if not hmac.compare_digest(expected, _decode(signature64)):
            return False
        claims = _json(_decode(claims64))
        if not isinstance(claims, dict) or set(claims) != {"aud", "plugin_id", "contribution", "method", "target", "iat", "exp", "body_sha256"}:
            return False
        issued, expiry = claims["iat"], claims["exp"]
        if type(issued) is not int or type(expiry) is not int or issued < 0 or issued > now or expiry <= now or not 0 < expiry - issued <= 60:
            return False
        contribution = target.split("?", 1)[0].split("/")[3] if target.startswith("/v0/contributions/") else "discovery"
        return (claims["aud"] == audience and claims["plugin_id"] == audience
                and claims["contribution"] == contribution and claims["method"] == method
                and claims["target"] == target and claims["body_sha256"] == hashlib.sha256(body).hexdigest())
    except (ValueError, TypeError, KeyError, IndexError, UnicodeError, OverflowError, RecursionError):
        return False
