"""Plugin Protocol v0 server adapter.

A ``Plugin`` binds a manifest to a normalizer and/or a subscription handler
(see quivr_plugin.subscription) and serves the protocol routes over HTTP with
the standard library::

    plugin = Plugin(Path(__file__).parent.parent / "quivr-plugin.yaml")

    @plugin.normalizer
    def normalize(invocation: Invocation) -> NormalizerResponse:
        text = invocation.read_input().decode()
        ...

    if __name__ == "__main__":
        plugin.serve()
"""
from __future__ import annotations

import json
import logging
import math
import os
import re
import signal
import socket
import threading
import time
import traceback
from collections.abc import Callable
from dataclasses import dataclass, field
from .tracing import request_context
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

from .blob import read_input
from .connector import (
    CREDENTIAL_PATH,
    DESCRIBE_ATTACHMENT_PATH,
    FETCH_PATH,
    MAX_CONNECTOR_REQUEST_BYTES,
    RECEIVE_PATH,
    UPLOAD_ATTACHMENT_PATH,
    Connector,
    ConnectorRouteHandler,
    invoke_connector,
)
from .errors import PluginError, TerminalError
from .ingestion import EMBED_QUERY_PATH, MAX_INGESTION_REQUEST_BYTES, SEGMENT_AND_EMBED_PATH, invoke_ingestion
from .logs import configure_logging, invocation_context
from .manifest import LoadedManifest, load_manifest, negotiate_plugin_api
from .models import Discovery, Health, NormalizerRequest, NormalizerResponse, PluginIdentity, SearchRequest, SearchResponse, SubscriptionRequest
from .schema import normalizer_response_errors, protocol_errors
from .subscription import SubscriptionInvocation, as_response, response_problems
from .signing import ENV_KEYS, verify
from .api_versions import FEATURE_SINCE

DISCOVERY_PATH = "/v0/discovery"
HEALTH_PATH = "/v0/health"
NORMALIZER_PATH = "/v0/contributions/normalizer"
SUBSCRIPTION_PATH = "/v0/contributions/subscription"
RETRIEVAL_PATH = "/v0/contributions/retrieval/search"
MANIFEST_DIGEST_HEADER = "X-Quivr-Manifest-Digest"
DEFAULT_REQUEST_QUEUE_SIZE = 128
DEFAULT_IDLE_TIMEOUT = 60.0
DEFAULT_SHUTDOWN_TIMEOUT = 30.0
MAX_REQUEST_BYTES = 1 << 20
# A subscription request carries the text of a Record Version; the core keeps it within 16 MiB.
MAX_SUBSCRIPTION_REQUEST_BYTES = 16 << 20
MAX_RETRIEVAL_REQUEST_BYTES = 64 << 20


def max_request_bytes(path: str) -> int:
    """Largest request body accepted on a route."""
    route = path.split("?", 1)[0]
    if route in (FETCH_PATH, CREDENTIAL_PATH):
        return MAX_CONNECTOR_REQUEST_BYTES
    if route in (RECEIVE_PATH, DESCRIBE_ATTACHMENT_PATH, UPLOAD_ATTACHMENT_PATH):
        return MAX_CONNECTOR_REQUEST_BYTES
    if route in (SEGMENT_AND_EMBED_PATH, EMBED_QUERY_PATH):
        return MAX_INGESTION_REQUEST_BYTES
    if route == SUBSCRIPTION_PATH:
        return MAX_SUBSCRIPTION_REQUEST_BYTES
    if route == RETRIEVAL_PATH:
        return MAX_RETRIEVAL_REQUEST_BYTES
    return MAX_REQUEST_BYTES

log = logging.getLogger("quivr_plugin.server")


def _server_version() -> str:
    """Read the package version lazily so importing server stays acyclic."""
    from . import __version__

    return f"quivr-plugin-sdk/{__version__}"


@dataclass
class Invocation:
    """What a normalizer receives for one invocation."""

    request: NormalizerRequest
    manifest: LoadedManifest
    logger: logging.Logger = field(default_factory=lambda: logging.getLogger("quivr_plugin.invocation"))
    _data: bytes | None = field(default=None, repr=False)

    @property
    def configuration(self) -> dict[str, Any]:
        """Plugin configuration, already validated against the manifest configuration schema."""
        return self.request.configuration

    def read_input(self) -> bytes:
        """Input Blob bytes, fetched once and verified against the declared size and SHA-256."""
        if self._data is None:
            self._data = read_input(self.request.input)
        return self._data


Normalizer = Callable[[Invocation], "NormalizerResponse | dict[str, Any]"]
SubscriptionHandler = Callable[[SubscriptionInvocation], Any]
RetrievalHandler = Callable[[SearchRequest], SearchResponse | dict[str, Any]]
HealthCheck = Callable[[], None]


@dataclass(frozen=True)
class Reply:
    """A protocol response: HTTP status and JSON body."""

    status: int
    body: dict[str, Any]
    _payload: bytes | None = field(default=None, repr=False, compare=False)

    def encode(self) -> bytes:
        """Return the UTF-8 compact JSON payload, reusing pre-serialized bytes when available."""
        if self._payload is not None:
            return self._payload
        return json.dumps(self.body, ensure_ascii=False, separators=(",", ":")).encode()


class _PluginHTTPServer(ThreadingHTTPServer):
    """Threaded HTTP server with production listen backlog, address reuse, and in-flight tracking."""

    request_queue_size = DEFAULT_REQUEST_QUEUE_SIZE
    allow_reuse_address = True
    daemon_threads = True

    def __init__(
        self,
        server_address: tuple[str, int],
        handler_class: type[BaseHTTPRequestHandler],
        listener: socket.socket | None = None,
    ) -> None:
        self._draining = threading.Event()
        self._in_flight_cond = threading.Condition()
        self._in_flight = 0
        super().__init__(server_address, handler_class, bind_and_activate=listener is None)
        if listener is not None:
            self.socket.close()
            self.socket = listener
            self.server_address = listener.getsockname()
            self.server_name = socket.getfqdn(self.server_address[0])
            self.server_port = self.server_address[1]

    def begin_request(self) -> None:
        with self._in_flight_cond:
            self._in_flight += 1

    def end_request(self) -> None:
        with self._in_flight_cond:
            self._in_flight -= 1
            if self._in_flight == 0:
                self._in_flight_cond.notify_all()

    def wait_in_flight(self, timeout: float | None = DEFAULT_SHUTDOWN_TIMEOUT) -> bool:
        """Wait until all active requests finish or timeout elapses."""
        with self._in_flight_cond:
            return self._in_flight_cond.wait_for(lambda: self._in_flight == 0, timeout=timeout)


def _validate_positive_timeout(name: str, value: float | None) -> float | None:
    if value is None:
        return None
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(value) or value <= 0:
        raise ValueError(f"{name} must be a positive finite number or None")
    return float(value)


_HEALTH_CODE = re.compile(r"\A[a-z][a-z0-9_]{0,63}\Z")
_MIN_SECRET_LENGTH = 4
_REDACTED = "[redacted]"


def _extract_json_string_values(raw: str) -> list[tuple[str, str]]:
    """Scan JSON string literal values even in malformed JSON or duplicate keys."""
    out: list[tuple[str, str]] = []
    last_key = ""
    i = 0
    n = len(raw)
    while i < n:
        if raw[i] != '"':
            i += 1
            continue
        start = i
        i += 1
        closed = False
        while i < n:
            if raw[i] == "\\":
                i += 2
                continue
            if raw[i] == '"':
                closed = True
                break
            i += 1
        if closed:
            lit = raw[start : i + 1]
            try:
                val = json.loads(lit)
                if not isinstance(val, str):
                    val = raw[start + 1 : i]
            except ValueError:
                val = raw[start + 1 : i]
            i += 1
        else:
            val = raw[start + 1 :]
        j = i
        while j < n and raw[j] in " \t\r\n":
            j += 1
        if closed and j < n and raw[j] == ":":
            last_key = val
            continue
        if val:
            out.append((last_key, val))
        last_key = ""
    return out


def _health_secrets(manifest: LoadedManifest) -> list[str]:
    """Collect signing ring values and manifest-declared secrets for health redaction."""
    seen: set[str] = set()

    def add(value: str) -> None:
        if not value:
            return
        seen.add(value)
        escaped = json.dumps(value)[1:-1]
        if escaped and escaped != value:
            seen.add(escaped)

    ring = os.environ.get(ENV_KEYS, "")
    if ring:
        add(ring)
        for key, value in _extract_json_string_values(ring):
            if key == "secret" or len(value) >= _MIN_SECRET_LENGTH:
                add(value)
    for secret in manifest.model.secrets or ():
        add(os.environ.get(secret.name, ""))
    return sorted(seen, key=len, reverse=True)


def _redact(text: str, secrets: list[str]) -> str:
    for secret in secrets:
        text = text.replace(secret, _REDACTED)
    return text


def _sanitize_health_code(code: Any, secrets: list[str]) -> str:
    if not isinstance(code, str) or not _HEALTH_CODE.fullmatch(code) or _redact(code, secrets) != code:
        return "unhealthy"
    return code


def _error(status: int, code: str, message: str, retryable: bool = False) -> Reply:
    return Reply(status, {"code": code, "message": message[:1024] or code, "retryable": retryable})


def _from_exception(exc: PluginError) -> Reply:
    return Reply(exc.status, exc.envelope().to_dict())


class Plugin:
    """A plugin process: one manifest, its Contributions' handlers, the Plugin Protocol v0 routes."""

    def __init__(
        self,
        manifest: str | Path | None = None,
        *,
        engine_checks_normalizer_parts: bool = False,
        normalizer_response_limit_error: TerminalError | None = None,
    ) -> None:
        """Load the manifest file (or directory), defaulting to QUIVR_PLUGIN_MANIFEST.

        A normalizer that constructs valid Parts and serves only to the engine
        may rely on its Part validation. Dict responses still undergo model
        decoding. Set a limit error for oversized serialized responses.
        """
        if manifest is None:
            manifest = os.environ.get("QUIVR_PLUGIN_MANIFEST")
            if not manifest:
                raise ValueError("pass the quivr-plugin.yaml path or set QUIVR_PLUGIN_MANIFEST")
        self.manifest = load_manifest(manifest)
        self._engine_checks_normalizer_parts = engine_checks_normalizer_parts
        self._normalizer_response_limit_error = normalizer_response_limit_error
        self._normalizer: Normalizer | None = None
        self._subscription: SubscriptionHandler | None = None
        self._retrieval: RetrievalHandler | None = None
        self._segment_and_embed = None
        self._embed_query = None
        self._connectors: dict[str, Connector] = {}
        self._connector_routes: dict[str, dict[str, Callable]] = {}
        self._health: HealthCheck | None = None

    def normalizer(self, fn: Normalizer) -> Normalizer:
        """Decorator registering the normalizer Contribution."""
        self._normalizer = fn
        return fn

    def subscription(self, fn: SubscriptionHandler) -> SubscriptionHandler:
        """Decorator registering the subscription Contribution (an alert rule).

        The function receives a SubscriptionInvocation and returns a SubscriptionResponse,
        a list of Decision models (see quivr_plugin.match, no_match, not_ready) or their dicts.
        """
        self._subscription = fn
        return fn

    def health_check(self, fn: HealthCheck) -> HealthCheck:
        """Decorator registering a readiness check; raise a PluginError to report not ready (503)."""
        self._health = fn
        return fn

    def retrieval(self, fn: RetrievalHandler) -> RetrievalHandler:
        """Register a retrieval handler; each invocation answers one candidate round."""
        self._retrieval = fn
        return fn

    def segment_and_embed(self, fn):
        """Decorator registering the ingestion ``segment_and_embed`` handler."""
        self._segment_and_embed = fn
        return fn

    def embed_query(self, fn):
        """Decorator registering the ingestion ``embed_query`` handler."""
        self._embed_query = fn
        return fn

    def connector(self, kind: str):
        """Register a class or instance implementing one declared connector kind."""
        contribution = self.manifest.model.contributions.connector
        if contribution is None or kind not in contribution.kinds:
            raise ValueError(f"connector kind {kind!r} is not declared in the manifest")

        def register(implementation):
            instance = implementation() if isinstance(implementation, type) else implementation
            if not all(callable(getattr(instance, operation, None)) for operation in ("fetch", "check_credential")):
                raise TypeError("a connector must implement fetch and check_credential")
            self._connectors[kind] = instance
            return implementation

        return register

    def connector_route(self, kind: str, name: str) -> Callable[[ConnectorRouteHandler], ConnectorRouteHandler]:
        """Register a handler for one declared secure Connector API route."""
        contribution = self.manifest.model.contributions.connector
        if contribution is None or kind not in contribution.kinds:
            raise ValueError(f"connector kind {kind!r} is not declared in the manifest")
        declared = contribution.kinds[kind]
        if declared.api is None or name not in {route.name for route in declared.api.routes}:
            raise ValueError(f"connector route {name!r} for kind {kind!r} is not declared in the manifest")

        def register(handler: ConnectorRouteHandler) -> ConnectorRouteHandler:
            if not callable(handler):
                raise TypeError(f"connector route {name!r} for kind {kind!r} needs a callable handler")
            handlers = self._connector_routes.setdefault(kind, {})
            if name in handlers:
                raise ValueError(f"connector route {name!r} for kind {kind!r} is already registered")
            handlers[name] = handler
            return handler

        return register

    def check_registered(self) -> None:
        """Raise when a declared Contribution or connector operation is unregistered."""
        declared = self.manifest.model.contributions
        if declared.normalizer is not None and self._normalizer is None:
            raise ValueError("the manifest declares normalizer; register it with Plugin.normalizer")
        if declared.subscription is not None and self._subscription is None:
            raise ValueError("the manifest declares subscription; register it with Plugin.subscription")
        if declared.ingestion is not None:
            missing = [name for name, handler in (("segment_and_embed", self._segment_and_embed),
                                                   ("embed_query", self._embed_query)) if handler is None]
            if missing:
                raise ValueError("the manifest declares ingestion; register " + ", ".join(missing))
        if declared.retrieval is not None and self._retrieval is None:
            raise ValueError("the manifest declares retrieval; register it with Plugin.retrieval")
        connector = declared.connector
        if connector is None:
            return
        missing_kinds = [kind for kind in connector.kinds if kind not in self._connectors]
        if missing_kinds:
            raise ValueError(f"no implementation registered for connector kinds {sorted(missing_kinds)!r}")
        for kind_name, implementation in self._connectors.items():
            kind = connector.kinds[kind_name]
            receiver = callable(getattr(implementation, "receive", None))
            if "push" in (kind.modes or []) and not receiver:
                if kind.api is None:
                    raise ValueError(f"connector kind {kind_name!r} declares push; register receive")
                missing = [route.name for route in kind.api.routes
                           if not callable(self._connector_routes.get(kind_name, {}).get(route.name))]
                if missing:
                    raise ValueError(f"connector kind {kind_name!r} declares API routes; register {', '.join(sorted(missing))} or receive")
            if connector.attachments is not None:
                missing = [name for name in ("describe_attachment", "upload_attachment")
                           if not callable(getattr(implementation, name, None))]
                if missing:
                    raise ValueError(f"connector kind {kind_name!r} declares attachments; register {', '.join(missing)}")

    def discovery(self) -> Discovery:
        m = self.manifest.model
        return Discovery(
            plugin_api=self.manifest.plugin_api,
            plugin=PluginIdentity(id=m.id, version=m.version),
            manifest_digest=self.manifest.digest,
            contributions=self.manifest.contributions,
        )

    # Protocol dispatch, independent of the HTTP transport.

    def handle(self, method: str, path: str, body: bytes = b"") -> Reply:
        """Answer one protocol request; used by the HTTP server and by quivr_plugin.testing."""
        routes = {
            DISCOVERY_PATH: "GET",
            HEALTH_PATH: "GET",
            NORMALIZER_PATH: "POST",
            SUBSCRIPTION_PATH: "POST",
            FETCH_PATH: "POST",
            CREDENTIAL_PATH: "POST",
            RECEIVE_PATH: "POST",
            DESCRIBE_ATTACHMENT_PATH: "POST",
            UPLOAD_ATTACHMENT_PATH: "POST",
            SEGMENT_AND_EMBED_PATH: "POST",
            EMBED_QUERY_PATH: "POST",
            RETRIEVAL_PATH: "POST",
        }
        path = path.split("?", 1)[0]
        if path not in routes:
            return _error(404, "not_found", f"no Plugin Protocol v0 route {path}")
        if method != routes[path]:
            return _error(405, "method_not_allowed", f"{path} accepts {routes[path]} only")
        if path == DISCOVERY_PATH:
            return Reply(200, self.discovery().to_dict())
        if path in (FETCH_PATH, CREDENTIAL_PATH, RECEIVE_PATH, DESCRIBE_ATTACHMENT_PATH, UPLOAD_ATTACHMENT_PATH):
            status, document = invoke_connector(self.manifest, self._connectors, path, body, self._connector_routes)
            return Reply(status, document)
        if path in (SEGMENT_AND_EMBED_PATH, EMBED_QUERY_PATH):
            status, document, payload = invoke_ingestion(
                self.manifest,
                {"segment_and_embed": self._segment_and_embed, "embed_query": self._embed_query},
                path,
                body,
            )
            return Reply(status, document, _payload=payload)
        if path == HEALTH_PATH:
            if self._health is None:
                return Reply(200, Health().to_dict())
            secrets = _health_secrets(self.manifest)
            try:
                self._health()
            except PluginError as exc:
                env = exc.envelope().to_dict()
                code = _sanitize_health_code(env.get("code"), secrets)
                message = _redact(str(env.get("message", "")), secrets).strip() or code
                if len(message) > 1024:
                    message = message[:1023] + "…"
                env["code"] = code
                env["message"] = message
                env["retryable"] = True
                if "error_class" in env and env["error_class"] != "transient":
                    if env.get("retry_after_seconds", 0) > 0:
                        env["error_class"] = "transient"
                    else:
                        env.pop("error_class", None)
                return Reply(503, env)
            except Exception:  # a failing check means not ready, never a dropped connection
                log.error(
                    "health check raised an unexpected exception\n%s",
                    _redact(traceback.format_exc(), secrets),
                )
                return _error(503, "unhealthy", "the health check raised an unexpected exception; see the plugin logs", True)
            return Reply(200, Health().to_dict())
        if path == SUBSCRIPTION_PATH:
            return self._evaluate(body)
        if path == RETRIEVAL_PATH:
            return self._search(body)
        return self._invoke(body)

    def _search(self, body: bytes) -> Reply:
        contribution = self.manifest.model.contributions.retrieval
        if contribution is None or self._retrieval is None:
            return _error(501, "not_implemented", "the plugin declares or registers no retrieval Contribution")
        if len(body) > MAX_RETRIEVAL_REQUEST_BYTES:
            return _error(413, "request_too_large", "retrieval request exceeds the body bound")
        try:
            document = json.loads(body)
        except (UnicodeDecodeError, ValueError):
            return _error(400, "invalid_request", "retrieval request is not JSON")
        problems = protocol_errors("retrieval-search-request.schema.json", document)
        if problems:
            return _error(400, "invalid_request", "; ".join(problems))
        request = SearchRequest.from_dict(document)
        if request.profile not in contribution.profiles:
            return _error(400, "unknown_profile", "the retrieval profile is not declared")
        with invocation_context(request.invocation_id, ""):
            try:
                self.manifest.validate_configuration(request.configuration)
                result = self._retrieval(request)
                result = result.to_dict() if isinstance(result, SearchResponse) else result
            except PluginError as exc:
                return _from_exception(exc)
            except Exception:
                log.error("retrieval handler failed")
                return _error(503, "unexpected_error", "the retrieval handler failed", True)
        problems = protocol_errors("retrieval-search-response.schema.json", result)
        if problems:
            return _error(500, "invalid_response", "the retrieval response violates the protocol")
        for req_item in result.get("requests") or ():
            if (req_item.get("k") or 0) > 100 and not self.manifest.strictly_speaks("deep_candidate_pools"):
                return _error(500, "invalid_response", f"k above 100 requires Plugin API {FEATURE_SINCE['deep_candidate_pools']}")
            if req_item.get("include_lead") and not self.manifest.strictly_speaks("rich_retrieval_candidates"):
                return _error(500, "invalid_response", f"include_lead requires Plugin API {FEATURE_SINCE['rich_retrieval_candidates']}")
        return Reply(200, result)

    def invoke(self, request: NormalizerRequest | dict[str, Any]) -> Reply:
        """Run the normalizer route in process for a request model or JSON object."""
        data = request.to_dict() if isinstance(request, NormalizerRequest) else request
        return self.handle("POST", NORMALIZER_PATH, json.dumps(data).encode())

    def evaluate(self, request: SubscriptionRequest | dict[str, Any]) -> Reply:
        """Run the subscription route in process for a request model or JSON object."""
        data = request.to_dict() if isinstance(request, SubscriptionRequest) else request
        return self.handle("POST", SUBSCRIPTION_PATH, json.dumps(data).encode())

    def _evaluate(self, body: bytes) -> Reply:
        if self.manifest.model.contributions.subscription is None or self._subscription is None:
            return _error(501, "not_implemented", "the plugin declares or registers no subscription Contribution")
        if len(body) > MAX_SUBSCRIPTION_REQUEST_BYTES:
            return _error(413, "request_too_large", f"request body exceeds {MAX_SUBSCRIPTION_REQUEST_BYTES} bytes")
        try:
            document = json.loads(body)
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            return _error(400, "invalid_request", f"request body is not JSON: {exc}")
        problems = protocol_errors("subscription-request.schema.json", document)
        if problems:
            return _error(400, "invalid_request", "; ".join(problems))
        request = SubscriptionRequest.from_dict(document)
        with invocation_context(request.invocation_id, request.idempotency_key):
            started = time.monotonic()
            reply = self._run_subscription(request)
            log.info(
                "subscription invocation finished",
                extra={
                    "status": reply.status,
                    "code": reply.body.get("code") if reply.status != 200 else None,
                    "evaluations": len(request.evaluations),
                    "duration_ms": round((time.monotonic() - started) * 1000, 1),
                },
            )
            return reply

    def _run_subscription(self, request: SubscriptionRequest) -> Reply:
        manifest = self.manifest
        for i, evaluation in enumerate(request.evaluations):
            problems = manifest.validate_expression(evaluation.expression)
            if problems:
                return _error(400, "invalid_expression", f"evaluation {evaluation.id}: " + "; ".join(f"/evaluations/{i}/expression{p}" for p in problems))
            problems = manifest.validate_subscription_configuration(evaluation.configuration)
            if problems:
                return _error(400, "invalid_subscription_configuration", f"evaluation {evaluation.id}: " + "; ".join(f"/evaluations/{i}/configuration{p}" for p in problems))
        try:
            manifest.validate_configuration(request.configuration)
            result = self._subscription(SubscriptionInvocation(request=request, manifest=manifest))
        except PluginError as exc:
            log.warning("subscription failed: %s", exc.message, extra={"code": exc.code, "retryable": exc.retryable})
            return _from_exception(exc)
        except Exception:  # an unexpected bug: report it, never crash the server
            log.exception("subscription handler raised an unexpected exception")
            return _error(500, "internal_error", "the subscription handler raised an unexpected exception; see the plugin logs")
        try:
            document = as_response(result).to_dict()
        except (TypeError, ValueError, KeyError) as exc:
            log.error("subscription handler returned an invalid response: %s", exc)
            return _error(500, "invalid_response", f"the subscription handler returned an invalid response: {exc}")
        problems = protocol_errors("subscription-response.schema.json", document) or response_problems(request, document)
        if problems:
            log.error("subscription response violates the protocol", extra={"problems": problems})
            return _error(500, "invalid_response", "the subscription response violates the protocol: " + "; ".join(problems))
        payload = json.dumps(document, ensure_ascii=False, separators=(",", ":")).encode()
        if len(payload) > manifest.subscription_max_response_bytes:
            return _from_exception(TerminalError(
                "response_too_large",
                f"the subscription response is {len(payload)} bytes; the manifest declares at most {manifest.subscription_max_response_bytes}",
                status=500))
        return Reply(200, document, _payload=payload)

    def _invoke(self, body: bytes) -> Reply:
        if self.manifest.model.contributions.normalizer is None:
            return _error(501, "not_implemented", "the plugin declares no normalizer Contribution")
        if self._normalizer is None:
            return _error(501, "not_implemented", "the plugin registered no normalizer")
        if len(body) > MAX_REQUEST_BYTES:
            return _error(413, "request_too_large", f"request body exceeds {MAX_REQUEST_BYTES} bytes")
        try:
            document = json.loads(body)
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            return _error(400, "invalid_request", f"request body is not JSON: {exc}")
        problems = protocol_errors("normalizer-request.schema.json", document)
        if problems:
            return _error(400, "invalid_request", "; ".join(problems))
        request = NormalizerRequest.from_dict(document)
        with invocation_context(request.invocation_id, request.idempotency_key):
            started = time.monotonic()
            reply = self._run(request)
            log.info(
                "normalizer invocation finished",
                extra={
                    "status": reply.status,
                    "code": reply.body.get("code") if reply.status != 200 else None,
                    "duration_ms": round((time.monotonic() - started) * 1000, 1),
                },
            )
            return reply

    def _run(self, request: NormalizerRequest) -> Reply:
        manifest = self.manifest
        if request.input.media_type not in manifest.media_types:
            return _error(400, "unsupported_media_type",
                          f"media type {request.input.media_type} is not declared by this plugin ({', '.join(manifest.media_types)})")
        try:
            manifest.validate_configuration(request.configuration)
            result = self._normalizer(Invocation(request=request, manifest=manifest))
        except PluginError as exc:
            log.warning("normalizer failed: %s", exc.message, extra={"code": exc.code, "retryable": exc.retryable})
            return _from_exception(exc)
        except Exception:  # an unexpected bug: report it, never crash the server
            log.exception("normalizer raised an unexpected exception")
            return _error(500, "internal_error", "the normalizer raised an unexpected exception; see the plugin logs")
        try:
            response = result if isinstance(result, NormalizerResponse) else NormalizerResponse.from_dict(result)
            document = response.to_dict()
            if "part_media" in document or "derivatives" in document:
                required_api = FEATURE_SINCE["normalizer_derivatives"]
                negotiated_api = negotiate_plugin_api(manifest.model.compatibility.plugin_api)
                if negotiated_api is None or tuple(map(int, negotiated_api.split("."))) < tuple(map(int, required_api.split("."))):
                    return _error(500, "invalid_response",
                                  f"part_media and derivatives require negotiated Plugin API {required_api}")
            payload = None
            if (limit_error := self._normalizer_response_limit_error) is not None:
                payload = json.dumps(document, ensure_ascii=False, separators=(",", ":")).encode()
                if len(payload) > manifest.max_response_bytes:
                    log.warning("normalizer failed: %s", limit_error.message,
                                extra={"code": limit_error.code, "retryable": limit_error.retryable})
                    return _from_exception(limit_error)
        except (TypeError, ValueError) as exc:
            log.error("normalizer returned an invalid response: %s", exc)
            return _error(500, "invalid_response", f"the normalizer returned an invalid response: {exc}")
        problems = normalizer_response_errors(
            document, engine_checks_parts=self._engine_checks_normalizer_parts,
        )
        if problems:
            log.error("normalizer response violates the protocol schema", extra={"problems": problems})
            return _error(500, "invalid_response", "the normalizer response violates the protocol schema: " + "; ".join(problems))
        if payload is None:
            payload = json.dumps(document, ensure_ascii=False, separators=(",", ":")).encode()
        if len(payload) > manifest.max_response_bytes:
            return _from_exception(TerminalError(
                "response_too_large",
                f"the normalizer response is {len(payload)} bytes; the manifest declares at most {manifest.max_response_bytes}",
                status=500))
        return Reply(200, document, _payload=payload)

    # HTTP transport.

    def make_server(
        self,
        host: str = "127.0.0.1",
        port: int = 0,
        *,
        idle_timeout: float | None = DEFAULT_IDLE_TIMEOUT,
        listener: socket.socket | None = None,
    ) -> ThreadingHTTPServer:
        """Build a threaded HTTP server that owns the supplied listener or binds host:port."""
        timeout_seconds = _validate_positive_timeout("idle_timeout", idle_timeout)
        self.check_registered()
        plugin = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"
            server_version = _server_version()
            # Headers and small JSON bodies are written separately. Send
            # each promptly instead of waiting for the client's delayed ACK.
            disable_nagle_algorithm = True
            timeout = timeout_seconds

            def handle(self) -> None:
                try:
                    super().handle()
                except (BrokenPipeError, ConnectionResetError, ConnectionAbortedError):
                    # The engine may give up at its invocation deadline. A
                    # disconnected peer is not a plugin failure or traceback.
                    self.close_connection = True
                    log.debug("plugin caller disconnected")

            def _serve(self, method: str) -> None:
                server = self.server
                if isinstance(server, _PluginHTTPServer):
                    server.begin_request()
                try:
                    with request_context(self.headers):
                        self._serve_traced(method)
                finally:
                    if isinstance(server, _PluginHTTPServer):
                        server.end_request()

            def _serve_traced(self, method: str) -> None:
                if isinstance(self.server, _PluginHTTPServer) and self.server._draining.is_set():
                    reply = _error(503, "shutting_down", "the plugin server is shutting down", True)
                    self.close_connection = True
                elif self.headers.get_all("Transfer-Encoding"):
                    reply = _error(501, "not_implemented", "Transfer-Encoding is not supported")
                    self.close_connection = True
                elif len(content_lengths := self.headers.get_all("Content-Length", [])) > 1:
                    reply = _error(400, "invalid_request", "duplicate Content-Length header")
                    self.close_connection = True
                else:
                    if content_lengths:
                        raw_length = content_lengths[0].strip()
                        if raw_length.isascii() and raw_length.isdigit():
                            trimmed = raw_length.lstrip("0") or "0"
                            if len(trimmed) > 18:
                                length = max_request_bytes(self.path) + 1
                            else:
                                length = int(trimmed)
                        else:
                            length = -1
                    else:
                        raw_length = "0"
                        length = 0
                    if length < 0:
                        reply = _error(400, "invalid_request", f"invalid Content-Length {raw_length!r}")
                        self.close_connection = True
                    elif length > max_request_bytes(self.path):
                        reply = _error(413, "request_too_large", f"request body exceeds {max_request_bytes(self.path)} bytes")
                        self.close_connection = True
                    else:
                        body = self.rfile.read(length) if length else b""
                        try:
                            signed = tuple(map(int, plugin.manifest.plugin_api.split("."))) >= tuple(map(int, FEATURE_SINCE["signed_calls"].split(".")))
                            health = method == "GET" and self.path.split("?", 1)[0] == HEALTH_PATH
                            if signed and not health and (len(self.headers.get_all("Authorization", [])) != 1 or not verify(
                                self.headers.get("Authorization", ""), plugin.manifest.model.id,
                                method, self.path, body,
                            )):
                                reply = _error(401, "invalid_engine_token", "engine request authentication failed")
                            else:
                                reply = plugin.handle(method, HEALTH_PATH if health else self.path, body)
                        except Exception:  # last resort: every answer carries the envelope
                            log.exception("unexpected error while handling %s %s", method, self.path)
                            reply = _error(500, "internal_error", "the plugin failed to handle the request; see the plugin logs")
                payload = reply.encode()
                self.send_response(reply.status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                if self.path.split("?", 1)[0].startswith("/v0/"):
                    self.send_header(MANIFEST_DIGEST_HEADER, plugin.manifest.digest)
                if isinstance(self.server, _PluginHTTPServer) and self.server._draining.is_set():
                    self.close_connection = True
                if self.close_connection:
                    self.send_header("Connection", "close")
                self.end_headers()
                if method != "HEAD":
                    self.wfile.write(payload)

            def do_GET(self) -> None:  # noqa: N802
                self._serve("GET")

            def do_POST(self) -> None:  # noqa: N802
                self._serve("POST")

            def do_PUT(self) -> None:  # noqa: N802
                self._serve("PUT")

            def do_PATCH(self) -> None:  # noqa: N802
                self._serve("PATCH")

            def do_DELETE(self) -> None:  # noqa: N802
                self._serve("DELETE")

            def do_HEAD(self) -> None:  # noqa: N802
                self._serve("HEAD")

            def do_OPTIONS(self) -> None:  # noqa: N802
                self._serve("OPTIONS")

            def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
                log.debug("http %s", format % args)

        return _PluginHTTPServer((host, port), Handler, listener)

    def serve(
        self,
        host: str | None = None,
        port: int | None = None,
        *,
        log_level: int | str = logging.INFO,
        idle_timeout: float | None = DEFAULT_IDLE_TIMEOUT,
        shutdown_timeout: float | None = DEFAULT_SHUTDOWN_TIMEOUT,
    ) -> None:
        """Serve until interrupted. QUIVR_PLUGIN_LISTEN_FD supplies the bound address
        and overrides explicit host and port arguments. For a new listener, host
        and port default to QUIVR_PLUGIN_HOST / QUIVR_PLUGIN_PORT, then 127.0.0.1:8080."""
        drain_timeout = _validate_positive_timeout("shutdown_timeout", shutdown_timeout)
        configure_logging(log_level)
        inherited_fd = os.environ.pop("QUIVR_PLUGIN_LISTEN_FD", "")
        if inherited_fd:
            try:
                fd = int(inherited_fd)
            except ValueError:
                raise ValueError("QUIVR_PLUGIN_LISTEN_FD must be a descriptor number >= 3") from None
            if fd < 3:
                raise ValueError("QUIVR_PLUGIN_LISTEN_FD must be a descriptor number >= 3")
            listener = socket.socket(fileno=fd)
            try:
                listener.set_inheritable(False)
                listener.setblocking(True)
                host, port = listener.getsockname()[:2]
                server = self.make_server(host, port, idle_timeout=idle_timeout, listener=listener)
            except BaseException:
                listener.close()
                raise
        else:
            host = host or os.environ.get("QUIVR_PLUGIN_HOST") or "127.0.0.1"
            port = port if port is not None else int(os.environ.get("QUIVR_PLUGIN_PORT") or 8080)
            server = self.make_server(host, port, idle_timeout=idle_timeout)
        m = self.manifest.model
        log.info("plugin listening", extra={"plugin": m.id, "version": m.version, "address": f"http://{host}:{server.server_port}",
                                            "manifest_digest": self.manifest.digest})

        stopping = threading.Event()

        def stop(signum, frame) -> None:
            if stopping.is_set():
                return
            stopping.set()
            if isinstance(server, _PluginHTTPServer):
                server._draining.set()
            threading.Thread(target=server.shutdown, daemon=True).start()

        previous_handlers: dict[signal.Signals, Any] = {}
        if threading.current_thread() is threading.main_thread():
            for sig in (signal.SIGTERM, signal.SIGINT):
                previous_handlers[sig] = signal.getsignal(sig)
                signal.signal(sig, stop)
        try:
            server.serve_forever()
        except KeyboardInterrupt:
            if isinstance(server, _PluginHTTPServer):
                server._draining.set()
        finally:
            server.server_close()
            if isinstance(server, _PluginHTTPServer):
                server.wait_in_flight(timeout=drain_timeout)
            for sig, previous in previous_handlers.items():
                signal.signal(sig, previous)
