"""Reading the input Blob of an invocation and verifying its size and SHA-256."""
from __future__ import annotations

import atexit
import hashlib
import http.client
import select
import ssl
import threading
import time
import urllib.parse
import urllib.request
from pathlib import Path

from .tracing import inject_headers
from .errors import RetryableError, TerminalError
from .models import FileReference, InputBlob

_CHUNK = 1 << 16
# HTTP statuses worth a retry: an expired signature is re-signed by the engine.
_RETRYABLE_STATUS = {401, 403, 408, 425, 429}

# Keep-alive connections are useful because a Version's Blob Parts often share
# one signed origin. Bound the idle pool so an idle plugin holds few sockets.
_POOL_IDLE_SECONDS = 30.0
_POOL_MAX_PER_ORIGIN = 8
_POOL_MAX_ORIGINS = 32
_POOL_LOCK = threading.Lock()
_POOL: dict[tuple[str, str, int], list[tuple[float, http.client.HTTPConnection]]] = {}


def _file_path(url: str) -> Path:
    parsed = urllib.parse.urlparse(url)
    if parsed.scheme != "file" or parsed.netloc not in ("", "localhost"):
        raise TerminalError("invalid_input_reference", f"unsupported file reference {url!r}")
    return Path(urllib.request.url2pathname(parsed.path))


def _read_limited(stream, limit: int) -> bytes:
    chunks, total = [], 0
    while total <= limit:
        chunk = stream.read(min(_CHUNK, limit + 1 - total))
        if not chunk:
            break
        chunks.append(chunk)
        total += len(chunk)
    return b"".join(chunks)


def _is_socket_alive(conn: http.client.HTTPConnection) -> bool:
    """Return True if an idle keep-alive socket has neither closed nor buffered unread data."""
    sock = conn.sock
    if sock is None or sock.fileno() < 0:
        return False
    try:
        pending = getattr(sock, "pending", None)
        if callable(pending) and pending() > 0:
            return False
        readable, _, exceptional = select.select([sock], [], [sock], 0)
        return not readable and not exceptional
    except (OSError, ValueError):
        return False


def _new_connection(scheme: str, host: str, port: int, timeout: float) -> http.client.HTTPConnection:
    if scheme == "https":
        return http.client.HTTPSConnection(
            host, port, timeout=timeout, context=ssl.create_default_context(),
        )
    return http.client.HTTPConnection(host, port, timeout=timeout)


def _checkout(key: tuple[str, str, int], scheme: str, host: str, port: int,
              timeout: float) -> tuple[http.client.HTTPConnection, bool]:
    stale: list[http.client.HTTPConnection] = []
    chosen: http.client.HTTPConnection | None = None
    with _POOL_LOCK:
        entries = _POOL.get(key)
        if entries:
            now = time.monotonic()
            while entries:
                expires, conn = entries.pop()
                if expires <= now or not _is_socket_alive(conn):
                    stale.append(conn)
                    continue
                chosen = conn
                break
            if not entries:
                _POOL.pop(key, None)
    for conn in stale:
        conn.close()
    if chosen is None:
        return _new_connection(scheme, host, port, timeout), False
    chosen.timeout = timeout
    if chosen.sock is not None:
        chosen.sock.settimeout(timeout)
    return chosen, True


def _checkin(key: tuple[str, str, int], conn: http.client.HTTPConnection) -> None:
    if conn.sock is None:
        conn.close()
        return
    evicted: list[http.client.HTTPConnection] = []
    now = time.monotonic()
    with _POOL_LOCK:
        if key not in _POOL and len(_POOL) >= _POOL_MAX_ORIGINS:
            oldest_key = next(iter(_POOL))
            for _, old_conn in _POOL.pop(oldest_key):
                evicted.append(old_conn)
        entries = _POOL.setdefault(key, [])
        live: list[tuple[float, http.client.HTTPConnection]] = []
        for expires, existing in entries:
            if expires <= now or existing.sock is None:
                evicted.append(existing)
            else:
                live.append((expires, existing))
        live.append((now + _POOL_IDLE_SECONDS, conn))
        while len(live) > _POOL_MAX_PER_ORIGIN:
            _, dropped = live.pop(0)
            evicted.append(dropped)
        _POOL[key] = live
    for dropped in evicted:
        dropped.close()


def _close_pool() -> None:
    with _POOL_LOCK:
        entries = [conn for bucket in _POOL.values() for _, conn in bucket]
        _POOL.clear()
    for conn in entries:
        conn.close()


atexit.register(_close_pool)


def _send(conn: http.client.HTTPConnection, target: str, headers: dict[str, str],
          limit: int) -> tuple[bytes, int, bool]:
    conn.request("GET", target, headers=headers)
    response = conn.getresponse()
    status = response.status
    if status != 200:
        response.close()
        return b"", status, False
    data = _read_limited(response, limit)
    # Only a fully drained body keeps the connection usable; an over-limit read
    # stopped early, so it must be closed rather than pooled.
    keep_alive = not response.will_close and len(data) <= limit and conn.sock is not None
    return data, status, keep_alive


def _download(url: str, headers: dict[str, str], timeout: float, limit: int) -> bytes:
    """Fetch a signed http(s) reference over a pooled keep-alive connection.

    Redirects are never followed: a 3xx is refused so a signed reference cannot
    bounce the plugin to another origin.
    """
    parsed = urllib.parse.urlsplit(url)
    scheme = parsed.scheme
    host = parsed.hostname
    if scheme not in ("http", "https") or not host:
        raise TerminalError("invalid_input_reference", f"unsupported input reference {url!r}")
    try:
        port = parsed.port or (443 if scheme == "https" else 80)
    except ValueError as exc:
        raise TerminalError("invalid_input_reference", f"unsupported input reference {url!r}") from exc
    target = parsed.path or "/"
    if parsed.query:
        target += "?" + parsed.query

    request_headers = {"Connection": "keep-alive", "Accept-Encoding": "identity", **headers}
    key = (scheme, host, port)
    conn, reused = _checkout(key, scheme, host, port, timeout)
    try:
        try:
            data, status, keep_alive = _send(conn, target, request_headers, limit)
        except (http.client.HTTPException, OSError):
            conn.close()
            if not reused:
                raise
            conn = _new_connection(scheme, host, port, timeout)
            data, status, keep_alive = _send(conn, target, request_headers, limit)
    except BaseException:
        conn.close()
        raise

    if status == 200 and keep_alive:
        _checkin(key, conn)
    else:
        conn.close()

    if status == 200:
        return data
    if 300 <= status < 400:
        raise TerminalError("input_not_found", f"input Blob download refused redirect HTTP {status}")
    if status >= 500 or status in _RETRYABLE_STATUS:
        raise RetryableError("input_unavailable", f"input Blob download failed with HTTP {status}")
    raise TerminalError("input_not_found", f"input Blob download failed with HTTP {status}")


def read_input(blob: InputBlob, *, timeout: float = 30.0) -> bytes:
    """Return the input Blob bytes after checking its declared size and SHA-256.

    Supports signed http(s) references and, for local development, file://
    references. Transport failures raise RetryableError("input_unavailable");
    a redirect, size or checksum mismatch raises TerminalError. Reads at most
    ``size_bytes + 1`` bytes.
    """
    reference = blob.reference
    limit = blob.size_bytes
    if isinstance(reference, FileReference):
        path = _file_path(reference.url)
        try:
            with path.open("rb") as stream:
                data = _read_limited(stream, limit)
        except FileNotFoundError as exc:
            raise TerminalError("input_not_found", f"input file {path} does not exist") from exc
        except OSError as exc:
            raise RetryableError("input_unavailable", f"cannot read input file {path}: {exc}") from exc
    else:
        headers: dict[str, str] = {}
        inject_headers(headers)
        try:
            data = _download(reference.url, headers, timeout, limit)
        except (http.client.HTTPException, OSError) as exc:
            raise RetryableError("input_unavailable", f"input Blob download failed: {exc}") from exc
    if len(data) != blob.size_bytes:
        shown = f"more than {limit}" if len(data) > limit else str(len(data))
        raise TerminalError("input_size_mismatch", f"input Blob has {shown} bytes; the request declares {blob.size_bytes}")
    digest = hashlib.sha256(data).hexdigest()
    if digest != blob.sha256:
        raise TerminalError("input_checksum_mismatch", f"input Blob sha256 is {digest}; the request declares {blob.sha256}")
    return data
