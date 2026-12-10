"""Bounded System One Noul transport shared by classification and retrieval plugins."""
from __future__ import annotations

import atexit
import datetime
import email.utils
import http.client
import ipaddress
import json
import math
import select
import socket
import subprocess
import sys
import threading
import time
import urllib.parse
from dataclasses import dataclass, field

MODEL = "jev-1.13.0"
URL = "https://api.typesafe.ai/v1/systemone"
CENTS_PER_TOKEN = 0.042 * 100 / 1_000_000
MAX_TOKENS = 65536
MAX_REQUEST_BYTES = 120_000
MAX_RESPONSE_BYTES = 128_000


@dataclass
class Result:
    scores: dict[str, float] = field(default_factory=dict)
    paid_calls: int = 0
    input_tokens: int = 0
    estimated_tokens: int = 0
    reason: str = ""
    model: str = ""
    status: int = 0
    retryable: bool = False

    @property
    def cost_cents(self) -> float:
        return self.input_tokens * CENTS_PER_TOKEN


def payload(state: dict, questions: dict) -> bytes:
    return json.dumps({"model": MODEL, "state": state, "questions": questions},
                      ensure_ascii=False, separators=(",", ":")).encode("utf-8")


def _member_bytes(name, question) -> int:
    """UTF-8 length of one serialized ``questions`` member, excluding braces."""
    member = json.dumps({name: question}, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    return len(member) - 2


def batches(state: dict, questions: dict) -> list[dict]:
    """Fit the complete UTF-8 body under the provider cap, preserving question IDs."""
    base_bytes = len(payload(state, {}))
    groups: list[dict] = []
    group_bytes = 0
    for name, question in questions.items():
        member_bytes = _member_bytes(name, question)
        single_bytes = base_bytes + member_bytes
        if single_bytes > MAX_REQUEST_BYTES:
            raise ValueError("single question exceeds request size bound")
        if groups and group_bytes + 1 + member_bytes <= MAX_REQUEST_BYTES:
            groups[-1][name] = question
            group_bytes += 1 + member_bytes
        else:
            groups.append({name: question})
            group_bytes = single_bytes
    return groups


def retry_after(value: str | None) -> float:
    if not value:
        return 0.05
    try:
        seconds = float(value)
        return max(0, seconds) if math.isfinite(seconds) else math.inf
    except ValueError:
        try:
            date = email.utils.parsedate_to_datetime(value)
            return max(0, (date - datetime.datetime.now(datetime.timezone.utc)).total_seconds())
        except (ValueError, TypeError, OverflowError):
            return math.inf


# Isolate libc DNS in a cancellable process: socket timeouts do not bound getaddrinfo.
# Resolver stdin carries only the hostname and port, never credentials or request text.
_DNS = "import json,socket,sys; h,p=json.load(sys.stdin); print(json.dumps(socket.getaddrinfo(h,p,type=socket.SOCK_STREAM)))"

_DNS_TTL_SECONDS = 60.0
_DNS_CACHE_MAX = 128
_DNS_LOCK = threading.Lock()
_DNS_CACHE: dict[tuple[str, int], tuple[float, list]] = {}

_POOL_IDLE_SECONDS = 30.0
_POOL_MAX_PER_HOST = 8
_POOL_MAX_HOSTS = 32
_POOL_LOCK = threading.Lock()
_POOL: dict[tuple[str, str | None, int | None], list[tuple[float, http.client.HTTPConnection]]] = {}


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


def _lookup_dns(host: str, port: int) -> list | None:
    key = (host, port)
    with _DNS_LOCK:
        entry = _DNS_CACHE.get(key)
        if entry is None:
            return None
        expires, addresses = entry
        if expires > time.monotonic():
            return addresses
        _DNS_CACHE.pop(key, None)
        return None


def _store_dns(host: str, port: int, addresses: list) -> None:
    if not addresses:
        return
    now = time.monotonic()
    with _DNS_LOCK:
        if len(_DNS_CACHE) >= _DNS_CACHE_MAX and (host, port) not in _DNS_CACHE:
            expired = [k for k, (exp, _) in _DNS_CACHE.items() if exp <= now]
            for k in expired:
                _DNS_CACHE.pop(k, None)
            if len(_DNS_CACHE) >= _DNS_CACHE_MAX:
                _DNS_CACHE.pop(next(iter(_DNS_CACHE)))
        _DNS_CACHE[(host, port)] = (now + _DNS_TTL_SECONDS, addresses)


def _evict_dns(host: str, port: int) -> None:
    with _DNS_LOCK:
        _DNS_CACHE.pop((host, port), None)


def _checkout_connection(key: tuple[str, str | None, int | None]) -> http.client.HTTPConnection | None:
    stale: list[http.client.HTTPConnection] = []
    chosen: http.client.HTTPConnection | None = None
    with _POOL_LOCK:
        entries = _POOL.get(key)
        if not entries:
            return None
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
    return chosen


def _checkin_connection(key: tuple[str, str | None, int | None], conn: http.client.HTTPConnection) -> None:
    if conn.sock is None:
        conn.close()
        return
    evicted: list[http.client.HTTPConnection] = []
    now = time.monotonic()
    with _POOL_LOCK:
        if key not in _POOL and len(_POOL) >= _POOL_MAX_HOSTS:
            oldest_key = next(iter(_POOL))
            for _, old_conn in _POOL.pop(oldest_key):
                evicted.append(old_conn)
        entries = _POOL.setdefault(key, [])
        # Prune any expired idle entries for this host.
        live: list[tuple[float, http.client.HTTPConnection]] = []
        for expires, existing in entries:
            if expires <= now or existing.sock is None:
                evicted.append(existing)
            else:
                live.append((expires, existing))
        live.append((now + _POOL_IDLE_SECONDS, conn))
        while len(live) > _POOL_MAX_PER_HOST:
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


def connect_socket(address: tuple, deadline: float, connected: list, source_address=None):
    host, port = address
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise TimeoutError
    from_cache = False
    try:
        ipaddress.ip_address(host)
    except ValueError:
        cached = _lookup_dns(host, port)
        if cached is not None:
            addresses = cached
            from_cache = True
        else:
            try:
                answer = subprocess.run([sys.executable, "-I", "-c", _DNS], input=json.dumps([host, port]),
                                        capture_output=True, text=True, check=True, timeout=remaining)
                addresses = json.loads(answer.stdout)
            except subprocess.TimeoutExpired:
                raise TimeoutError from None  # subprocess.run kills and reaps the resolver.
            except (subprocess.CalledProcessError, ValueError):
                raise OSError("DNS resolution failed") from None
            if isinstance(addresses, list) and addresses:
                _store_dns(host, port, addresses)
    else:
        addresses = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM, flags=socket.AI_NUMERICHOST)
    error = OSError("DNS returned no addresses")
    for family, kind, protocol, _, destination in addresses:
        transport = socket.socket(family, kind, protocol)
        connected[:] = [transport]
        try:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError
            transport.settimeout(remaining)
            if source_address:
                transport.bind(source_address)
            transport.connect(tuple(destination))
            # HTTPSConnection uses this timeout for its TLS handshake as well.
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError
            transport.settimeout(remaining)
            return transport
        except OSError as failed:
            transport.close()
            error = failed
    if from_cache:
        _evict_dns(host, port)
    raise error


def _allowed_endpoint(url) -> bool:
    try:
        if not url.hostname or url.username or url.password or url.fragment or url.port == 0:
            return False
        if url.scheme == "https":
            return True
        return url.scheme == "http" and ipaddress.ip_address(url.hostname).is_loopback
    except ValueError:
        return False


class SystemOne:
    slots = threading.BoundedSemaphore(8)

    def __init__(self, key: str, url: str = URL) -> None:
        self.key = key
        self.url = urllib.parse.urlsplit(url)

    def judge(self, state: dict, questions: dict, deadline: float, cost_limit: float | None = None) -> Result:
        if not _allowed_endpoint(self.url):
            return Result(reason="invalid endpoint")
        if time.monotonic() >= deadline:
            return Result(reason="deadline", retryable=True)
        if not self.slots.acquire(blocking=False):
            return Result(reason="transport concurrency bound", retryable=True)
        done = threading.Event()
        result = Result()

        def run() -> None:
            try:
                self._judge(state, questions, deadline, result, cost_limit)
            except Exception:
                result.reason = "transport failure"
                result.retryable = True
            finally:
                self.slots.release()
                done.set()

        thread = threading.Thread(target=run, daemon=True)
        thread.start()
        if done.wait(max(0, deadline - time.monotonic())):
            return result
        attempted = result.paid_calls
        return Result(paid_calls=attempted, input_tokens=attempted * MAX_TOKENS,
                      estimated_tokens=attempted * MAX_TOKENS, reason="deadline", retryable=True)

    def _judge(self, state: dict, questions: dict, deadline: float, result: Result, cost_limit: float | None) -> None:
        try:
            groups = batches(state, questions)
        except ValueError:
            result.reason = "request size bound"
            return
        scores = {}
        for group in groups:
            self._ask(payload(state, group), group, deadline, result, cost_limit)
            if result.reason:
                return
            scores.update(result.scores)
            result.scores = {}
        result.scores = scores

    def _ask(self, raw: bytes, questions: dict, deadline: float, result: Result, cost_limit: float | None) -> None:
        pool_key = (self.url.scheme, self.url.hostname, self.url.port)
        for attempt in range(3):
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                result.reason = "deadline"
                result.retryable = True
                return
            if cost_limit is not None and result.cost_cents + MAX_TOKENS * CENTS_PER_TOKEN > cost_limit:
                result.reason = "cost bound"
                return
            connection = _checkout_connection(pool_key)
            reused = connection is not None
            if connection is None:
                connection_type = http.client.HTTPSConnection if self.url.scheme == "https" else http.client.HTTPConnection
                connection = connection_type(self.url.hostname, self.url.port, timeout=remaining)
            else:
                connection.timeout = remaining

            connected_socket = [connection.sock] if reused and connection.sock is not None else []
            if not reused:
                # Preserve HTTP Host and TLS SNI/certificate checks on the original hostname.
                connection._create_connection = lambda address, timeout, source_address=None: connect_socket(
                    address, deadline, connected_socket, source_address)

            expire_lock = threading.Lock()
            expired = False
            done_request = False

            def expire(current=connection, connected=connected_socket) -> None:
                nonlocal expired
                with expire_lock:
                    if done_request:
                        return
                    expired = True
                transport = connected[0] if connected else current.sock
                if transport is not None:
                    try:
                        transport.shutdown(socket.SHUT_RDWR)
                    except OSError:
                        pass
                current.close()

            timer = threading.Timer(remaining, expire)
            timer.daemon = True
            timer.start()
            keep_alive = False
            try:
                if not reused:
                    connection.connect()
                    if time.monotonic() >= deadline:
                        result.reason = "deadline"
                        result.retryable = True
                        return
                    connected_socket[:] = [connection.sock]
                elif connection.sock is not None:
                    connection.sock.settimeout(max(0.001, deadline - time.monotonic()))
                path = self.url.path or "/"
                if self.url.query:
                    path += "?" + self.url.query
                result.paid_calls += 1
                result.input_tokens += MAX_TOKENS
                result.estimated_tokens += MAX_TOKENS
                connection.request("POST", path, body=raw, headers={
                    "Authorization": "Bearer " + self.key,
                    "Content-Type": "application/json",
                    "Accept": "application/json",
                    "Connection": "keep-alive",
                })
                response = connection.getresponse()
                status = response.status
                result.status = status
                delay = retry_after(response.getheader("Retry-After"))
                if status != 200:
                    result.reason = "provider refused (payment)" if status == 402 else f"HTTP {status}"
                    result.retryable = status in (408, 429) or 500 <= status <= 599
                    if not result.retryable:
                        return
                    if attempt == 2 or delay >= deadline - time.monotonic():
                        return
                else:
                    result.retryable = False
                    chunks, size = [], 0
                    while True:
                        if time.monotonic() >= deadline:
                            result.reason = "deadline"
                            result.retryable = True
                            return
                        if connection.sock is not None:
                            connection.sock.settimeout(max(0.001, deadline - time.monotonic()))
                        chunk = response.read1(min(8192, MAX_RESPONSE_BYTES + 1 - size))
                        if not chunk:
                            break
                        chunks.append(chunk)
                        size += len(chunk)
                        if size > MAX_RESPONSE_BYTES:
                            result.reason = "response size bound"
                            return
                    try:
                        answer = json.loads(b"".join(chunks))
                        usage = answer.get("usage", {}) if isinstance(answer, dict) else {}
                        tokens = usage.get("input_tokens")
                        if type(tokens) is int and 0 <= tokens <= MAX_TOKENS:
                            result.input_tokens += tokens - MAX_TOKENS
                            result.estimated_tokens -= MAX_TOKENS
                        else:
                            raise ValueError
                        if answer.get("model") != MODEL:
                            raise ValueError
                        result.model = MODEL
                        answers = answer["answers"]
                        if not isinstance(answers, dict) or set(answers) != set(questions):
                            raise ValueError
                        scores = {}
                        for position, item in answers.items():
                            probability = item.get("noul") if isinstance(item, dict) else None
                            if type(probability) not in (int, float) or not 0 <= probability <= 1:
                                raise ValueError
                            scores[position] = float(probability)
                        if time.monotonic() >= deadline:
                            result.reason = "deadline"
                            result.retryable = True
                            return
                        keep_alive = (not response.will_close) and response.isclosed() and connection.sock is not None
                        result.scores = scores
                        result.reason = ""
                        result.retryable = False
                        return
                    except (ValueError, KeyError, TypeError, AttributeError):
                        result.reason = "invalid answer"
                        return
            except TimeoutError:
                result.reason = "deadline"
                result.retryable = True
                return
            except (OSError, http.client.HTTPException, ValueError):
                result.reason = "deadline" if time.monotonic() >= deadline else "transport failure"
                result.retryable = True
                return
            finally:
                timer.cancel()
                with expire_lock:
                    done_request = True
                    can_reuse = keep_alive and not expired
                if can_reuse and connection.sock is not None:
                    _checkin_connection(pool_key, connection)
                else:
                    connection.close()
            time.sleep(delay)
        return
