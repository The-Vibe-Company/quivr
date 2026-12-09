"""An open-source classifier over the ``POST /v1/classify`` contract.

The endpoint (for example the reranker deployment in ``deploy/modal``) scores one
article against 1 to 64 alert descriptions and answers
``{"data": [{"index", "score", "raw_margin"}]}``. Errors map like ``Jev``: the
plugin never turns a failure into a ``no_match``.

Two opt-in-free defaults come from polarity research: the article goes first
(one shared prefix across alerts) and the instruction asks for the same direction
as the alert, so a reversed outcome (a rate cut for a hike) is a "no". Both stay
overridable. Optional article polarity probes add one extra call per article, never
per alert; see ``HTTPClassifier.article_polarity_margins``. Optional title NLI soft features
(``alerts.title_nli``) add one local CPU call per article; see ``HTTPClassifier.title_nli_terms``.
"""
from __future__ import annotations

import http.client
import json
import math
import os
import ssl
import urllib.error
import urllib.request
import weakref
from threading import Lock
from typing import Any

from quivr_plugin import RetryableError, TerminalError

from .title_nli import MIN_PROBABILITY, ONNXTitleNLIScorer, TitleNLIScorer

URL_VARIABLE = "ALERTS_CLASSIFY_URL"
DEFAULT_MODEL = "Qwen/Qwen3-Reranker-4B"
DEFAULT_ROLE_ORDER = "article_first"
ROLE_ORDERS = ("canonical", "article_first")
TIMEOUT_SECONDS = 15.0
# The endpoint's limits: 1..64 alerts of at most 2048 bytes, an article of at most 16 KiB.
MAX_ALERTS = 64
MAX_ALERT_BYTES = 2048
MAX_ARTICLE_BYTES = 16 * 1024
MAX_INSTRUCTION_BYTES = 2048
MAX_RESPONSE_BYTES = 256 * 1024
MAX_CALIBRATION = 1e6
MAX_FIELD_CHARACTERS = 256

# The default rubric: the article must report the alert's event in the same direction.
POLARITY_INSTRUCTION = (
    "The Query is a news ARTICLE and the Document is a news ALERT description. Answer yes only if the article's main "
    "subject (or a substantial part of it) is the event or development the alert describes AND it goes in the SAME "
    "direction. The article may use other words or another language. Answer no if the article reports the opposite or "
    "reversed outcome \u2014 for example a rate cut instead of a hike, a merger approved instead of blocked, restrictions "
    "lifted or eased instead of imposed or tightened, a strike averted or called off instead of happening, prices "
    "falling instead of rising. Also answer no if the article is about something else or mentions the topic only in passing."
)

# Optional article polarity probes: two alert-independent statements judged once per article.
PROBE_INSTRUCTION = "Judge whether the statement in the Document is true for the text in the Query. The texts may be in different languages."
PROBE_STATEMENTS = (
    "The article reports that an expected, threatened or ongoing event was cancelled, called off, averted, lifted, eased, "
    "denied, rejected, blocked, abandoned, reversed or ended, or that a feared problem did not happen or was resolved.",
    "The article reports that something decreased, fell, was cut, frozen, reduced, removed or scrapped.",
)
# (w_neg, w_down): the weights of the two probe margins in the joint logit, calibrated with the joint
# parameters listed under "Article polarity probes" in README.md.
DEFAULT_PROBE_WEIGHTS = (-0.0952, -0.1447)
# (w_lpC, w_lpE): the weights of log(p_contradiction) and log(p_entailment) of the title NLI pair, calibrated with
# the joint parameters listed under "Title NLI" in README.md.
DEFAULT_TITLE_NLI_WEIGHTS = (-0.3580, 0.3528)
TITLE_NLI_VARIABLES = ("ALERTS_CLASSIFY_TITLE_NLI_MODEL_PATH", "ALERTS_CLASSIFY_TITLE_NLI_TOKENIZER_PATH",
                       "ALERTS_CLASSIFY_TITLE_NLI_LABELS", "ALERTS_CLASSIFY_TITLE_NLI_WEIGHTS")

_RETRYABLE_STATUSES = (408, 429)
_HTTP_CONNECTIONS = {"http": http.client.HTTPConnection, "https": http.client.HTTPSConnection}
_MAX_IDLE_CONNECTIONS = 4
_STALE_CONNECTION = (http.client.RemoteDisconnected, BrokenPipeError, ConnectionResetError,
                     ConnectionAbortedError, ssl.SSLEOFError, ssl.SSLZeroReturnError)


class _NoRedirects(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def _close_connections(connections: list[http.client.HTTPConnection]) -> None:
    for connection in connections:
        connection.close()


def _clean(text: str) -> str:
    """Text the endpoint accepts: no NUL and no lone surrogate."""
    return text.replace("\x00", " ").encode("utf-8", "replace").decode("utf-8")


def _bytes(text: str) -> int:
    return len(text.encode("utf-8"))


def _cut(text: str, limit: int) -> str:
    """The longest prefix of text within limit UTF-8 bytes, ending on a word boundary when it can."""
    if _bytes(text) <= limit:
        return text
    prefix = text.encode("utf-8")[:limit].decode("utf-8", "ignore")
    boundary = prefix.rstrip().rfind(" ")
    return (prefix[:boundary] if boundary > 0 else prefix).rstrip()


def render_article(state: dict[str, Any], limit: int = MAX_ARTICLE_BYTES) -> str:
    """The article state as compact text: the title, one line per metadata field, then the text, within limit bytes."""
    lines = []
    if state.get("title"):
        lines.append(_clean(str(state["title"])))
    for name, value in state.items():
        if name in ("title", "text"):
            continue
        shown = ", ".join(str(v) for v in value) if isinstance(value, list) else str(value)
        lines.append(f"{name}: {_clean(shown)[:MAX_FIELD_CHARACTERS]}")
    head = "\n".join(lines)
    text = _clean(str(state.get("text") or ""))
    article = f"{head}\n\n{text}" if head and text else head or text
    return _cut(article.strip(), limit)


def _flag(env: dict[str, str], name: str) -> bool:
    raw = env.get(name, "").strip().lower()
    if raw in ("", "0", "false", "no", "off"):
        return False
    if raw in ("1", "true", "yes", "on"):
        return True
    raise TerminalError("classifier_misconfigured", f"{name} must be true or false.")


def _valid_weights(weights: tuple[float, ...]) -> bool:
    return len(weights) == 2 and all(math.isfinite(w) and abs(w) <= MAX_CALIBRATION for w in weights)


def _weights(env: dict[str, str], name: str, default: tuple[float, float] = DEFAULT_PROBE_WEIGHTS,
             names: str = "w_neg and w_down") -> tuple[float, float]:
    raw = env.get(name, "").strip()
    if not raw:
        return default
    parts = raw.replace(",", " ").split()
    try:
        values = tuple(float(p) for p in parts)
    except ValueError:
        values = ()
    if not _valid_weights(values):
        raise TerminalError("classifier_misconfigured", f"{name} must be two finite numbers, {names}.")
    return values  # type: ignore[return-value]


def _title_nli(env: dict[str, str]) -> TitleNLIScorer | None:
    """The ONNX title NLI scorer when ALERTS_CLASSIFY_TITLE_NLI_MODEL_PATH is set, else None (the default)."""
    model = env.get("ALERTS_CLASSIFY_TITLE_NLI_MODEL_PATH", "").strip()
    if not model:
        stray = [name for name in TITLE_NLI_VARIABLES[1:] if env.get(name, "").strip()]
        if stray:
            raise TerminalError("classifier_misconfigured", f"{stray[0]} needs ALERTS_CLASSIFY_TITLE_NLI_MODEL_PATH.")
        return None
    labels = env.get("ALERTS_CLASSIFY_TITLE_NLI_LABELS", "").replace(",", " ").split()
    return ONNXTitleNLIScorer(model, env.get("ALERTS_CLASSIFY_TITLE_NLI_TOKENIZER_PATH", "").strip(), labels=labels or None)


def _number(env: dict[str, str], name: str, default: float) -> float:
    raw = env.get(name, "").strip()
    if not raw:
        return default
    try:
        value = float(raw)
    except ValueError:
        raise TerminalError("classifier_misconfigured", f"{name} must be a number.") from None
    if not math.isfinite(value):
        raise TerminalError("classifier_misconfigured", f"{name} must be finite.")
    return value


class HTTPClassifier:
    """A ``described.Classifier`` that calls an open ``/v1/classify`` endpoint.

    ``instruction`` is the polarity-aware ``POLARITY_INSTRUCTION`` unless given; an explicit empty string
    sends none, so the endpoint's own default applies. ``role_order="canonical"`` keeps the previous framing.
    ``article_polarity_probes`` (off by default) lets ``described.decide`` ask ``article_polarity_margins``
    once per article and add ``w_neg * z_neg + w_down * z_down`` to a joint logit. ``title_nli`` (None by default)
    lets it ask ``title_nli_terms`` once per article and add ``w_lpC * log(p_contradiction) + w_lpE * log(p_entailment)``.
    """

    name = "HTTP classifier"

    def __init__(self, url: str, *, api_key: str = "", model: str = DEFAULT_MODEL, role_order: str = DEFAULT_ROLE_ORDER,
                 instruction: str | None = None, calibration_a: float = 1.0, calibration_b: float = 0.0,
                 timeout: float = TIMEOUT_SECONDS, article_polarity_probes: bool = False,
                 article_probe_instruction: str = PROBE_INSTRUCTION,
                 article_probe_weights: tuple[float, float] = DEFAULT_PROBE_WEIGHTS,
                 title_nli: TitleNLIScorer | None = None,
                 title_nli_weights: tuple[float, float] = DEFAULT_TITLE_NLI_WEIGHTS) -> None:
        if role_order not in ROLE_ORDERS:
            raise TerminalError("classifier_misconfigured", f"ALERTS_CLASSIFY_ROLE_ORDER must be one of {', '.join(ROLE_ORDERS)}.")
        if calibration_a <= 0 or max(abs(calibration_a), abs(calibration_b)) > MAX_CALIBRATION:
            raise TerminalError("classifier_misconfigured", "ALERTS_CLASSIFY_CAL_A must be positive and the calibration at most 1e6.")
        if instruction is None:
            instruction = POLARITY_INSTRUCTION
        if _bytes(instruction) > MAX_INSTRUCTION_BYTES:
            raise TerminalError("classifier_misconfigured", f"ALERTS_CLASSIFY_INSTRUCTION must be at most {MAX_INSTRUCTION_BYTES} bytes.")
        if not article_probe_instruction.strip() or _bytes(article_probe_instruction) > MAX_INSTRUCTION_BYTES:
            raise TerminalError("classifier_misconfigured", f"ALERTS_CLASSIFY_PROBE_INSTRUCTION must be 1 to {MAX_INSTRUCTION_BYTES} bytes.")
        if not _valid_weights(tuple(article_probe_weights)):
            raise TerminalError("classifier_misconfigured", "ALERTS_CLASSIFY_PROBE_WEIGHTS must be two finite numbers, w_neg and w_down.")
        if not _valid_weights(tuple(title_nli_weights)):
            raise TerminalError("classifier_misconfigured", "ALERTS_CLASSIFY_TITLE_NLI_WEIGHTS must be two finite numbers, w_lpC and w_lpE.")
        self.url = url
        self.model = model
        self._key = api_key
        self._role_order = role_order
        self._instruction = instruction
        self._a = calibration_a
        self._b = calibration_b
        # Public for the standalone title NLI logit, ``sigmoid(cal_a * raw_margin + nli_term + cal_b)``.
        self.cal_a = float(calibration_a)
        self.cal_b = float(calibration_b)
        self._timeout = timeout
        self.article_polarity_probes = article_polarity_probes
        self._probe_instruction = article_probe_instruction
        self.article_probe_weights = (float(article_probe_weights[0]), float(article_probe_weights[1]))
        self.title_nli = title_nli
        self.title_nli_weights = (float(title_nli_weights[0]), float(title_nli_weights[1]))
        self._pool_url = url
        self._idle: list[http.client.HTTPConnection] = []
        self._pool_lock = Lock()
        weakref.finalize(self, _close_connections, self._idle)

    @classmethod
    def from_environment(cls, environ: dict[str, str] | None = None) -> "HTTPClassifier | None":
        env = os.environ if environ is None else environ
        url = env.get(URL_VARIABLE, "").strip()
        if not url:
            return None
        return cls(
            url,
            api_key=env.get("ALERTS_CLASSIFY_API_KEY", "").strip(),
            model=env.get("ALERTS_CLASSIFY_MODEL", "").strip() or DEFAULT_MODEL,
            role_order=env.get("ALERTS_CLASSIFY_ROLE_ORDER", "").strip() or DEFAULT_ROLE_ORDER,
            instruction=env.get("ALERTS_CLASSIFY_INSTRUCTION", "").strip() or None,
            calibration_a=_number(env, "ALERTS_CLASSIFY_CAL_A", 1.0),
            calibration_b=_number(env, "ALERTS_CLASSIFY_CAL_B", 0.0),
            timeout=_number(env, "ALERTS_CLASSIFY_TIMEOUT_SECONDS", TIMEOUT_SECONDS),
            article_polarity_probes=_flag(env, "ALERTS_CLASSIFY_ARTICLE_PROBES"),
            article_probe_instruction=env.get("ALERTS_CLASSIFY_PROBE_INSTRUCTION", "").strip() or PROBE_INSTRUCTION,
            article_probe_weights=_weights(env, "ALERTS_CLASSIFY_PROBE_WEIGHTS"),
            title_nli=_title_nli(env),
            title_nli_weights=_weights(env, "ALERTS_CLASSIFY_TITLE_NLI_WEIGHTS", DEFAULT_TITLE_NLI_WEIGHTS, "w_lpC and w_lpE"),
        )

    def judge(self, state: dict[str, Any], descriptions: list[str]) -> dict[str, float]:
        return {d: score for d, (score, _) in self.judge_with_margins(state, descriptions).items()}

    def judge_with_margins(self, state: dict[str, Any], descriptions: list[str]) -> dict[str, tuple[float, float]]:
        """``{description: (score, raw_margin)}``; one request per 64 descriptions, the article rendered once."""
        article = render_article(state)
        if not article:
            return {d: (0.0, -math.inf) for d in descriptions}
        alerts = [_clean(" ".join(d.split())) for d in descriptions]
        for alert in alerts:
            if not alert or _bytes(alert) > MAX_ALERT_BYTES:
                raise TerminalError("classifier_refused_request", f"An alert description must be 1 to {MAX_ALERT_BYTES} bytes.")
        results: dict[str, tuple[float, float]] = {}
        for start in range(0, len(alerts), MAX_ALERTS):
            chunk = alerts[start:start + MAX_ALERTS]
            for description, answer in zip(descriptions[start:start + MAX_ALERTS], self._classify(article, chunk)):
                results[description] = answer
        return results

    def article_polarity_margins(self, state: dict[str, Any]) -> tuple[float, float]:
        """``(z_art_neg, z_art_down)``: the raw margins of the two alert-independent statements about the article.

        One request per article, whatever the number of alerts. Failures raise like ``judge``; they are never
        replaced by a neutral value, because the joint weights were fitted with the probes.
        """
        article = render_article(state)
        if not article:
            return (0.0, 0.0)
        (_, z_neg), (_, z_down) = self._classify(article, list(PROBE_STATEMENTS), probe=True)
        return (z_neg, z_down)

    def title_nli_terms(self, state: dict[str, Any], descriptions: list[str]) -> dict[str, float]:
        """``{description: w_lpC * log(p_contradiction) + w_lpE * log(p_entailment)}`` of (title, description) pairs.

        One scorer call for all the descriptions of an article; probabilities are clamped to [1e-6, 1] before the
        log. An article without a title, or no description, makes no call and returns ``{}``: those pairs keep the
        joint logit without the title terms. Failures raise like ``judge`` and are never replaced by a neutral value.
        """
        title = " ".join(_clean(str(state.get("title") or "")).split())
        if self.title_nli is None or not title or not descriptions:
            return {}
        pairs = [(title, " ".join(_clean(d).split())) for d in descriptions]
        answers = self.title_nli.score(pairs)
        if not isinstance(answers, list) or len(answers) != len(pairs) or not all(
                isinstance(a, tuple) and len(a) == 2 and all(type(p) in (int, float) and 0.0 <= p <= 1.0 for p in a) for a in answers):
            raise TerminalError("classifier_invalid_answer", "The title NLI scorer answered without valid probabilities.")
        w_c, w_e = self.title_nli_weights
        return {d: w_c * math.log(max(p_c, MIN_PROBABILITY)) + w_e * math.log(max(p_e, MIN_PROBABILITY))
                for d, (p_c, p_e) in zip(descriptions, answers)}

    def _body(self, article: str, alerts: list[str], *, probe: bool = False) -> bytes:
        body: dict[str, Any] = {"article": article, "alerts": alerts, "role_order": "article_first" if probe else self._role_order}
        instruction = self._probe_instruction if probe else self._instruction
        if instruction:
            body["instruction"] = instruction
        if not probe and (self._a, self._b) != (1.0, 0.0):
            body.update(calibration_a=self._a, calibration_b=self._b)
        return json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode("utf-8")

    def _classify(self, article: str, alerts: list[str], *, probe: bool = False) -> list[tuple[float, float]]:
        headers = {"Content-Type": "application/json", "Accept": "application/json",
                   "User-Agent": f"Python-urllib/{urllib.request.__version__}"}
        if self._key:
            headers["Authorization"] = f"Bearer {self._key}"
        request = urllib.request.Request(self.url, data=self._body(article, alerts, probe=probe), headers=headers, method="POST")
        try:
            raw = self._post(request)
        except urllib.error.HTTPError as error:
            error.close()
            raise self._status_error(error.code) from None
        except (OSError, http.client.HTTPException) as error:
            reason = getattr(error, "reason", error)
            raise RetryableError("classifier_unavailable", f"The classifier is unavailable ({type(reason).__name__}); the core retries.") from None
        return self._parse(raw, len(alerts))

    def _post(self, request: urllib.request.Request) -> bytes:
        connect = _HTTP_CONNECTIONS.get(request.type)
        proxies = urllib.request.getproxies()
        if (connect is None or not request.host or request.full_url != self._pool_url
                or (proxies.get(request.type) and not urllib.request.proxy_bypass(request.host))):
            # Keep urllib's proxy authentication, CONNECT and bypass behaviour.
            opener = urllib.request.build_opener(urllib.request.ProxyHandler(proxies), _NoRedirects())
            with opener.open(request, timeout=self._timeout) as response:  # noqa: S310 (operator-configured URL)
                return response.read(MAX_RESPONSE_BYTES + 1)

        with self._pool_lock:
            connection = self._idle.pop() if self._idle else None
        headers = {name.title(): value for name, value in request.header_items()}
        headers["Host"] = request.host
        while True:
            reused = connection is not None
            if connection is None:
                connection = connect(request.host, timeout=self._timeout)
            keep = False
            try:
                try:
                    connection.request("POST", request.selector, request.data, headers)
                    response = connection.getresponse()
                except _STALE_CONNECTION:
                    if not reused:
                        raise
                    # This POST only scores text. A stale idle socket can be replayed
                    # once on a fresh connection, before a response has arrived.
                    continue
                with response:
                    if not 200 <= response.status < 300:
                        raise self._status_error(response.status)
                    raw = response.read(MAX_RESPONSE_BYTES + 1)
                    reusable = (len(raw) <= MAX_RESPONSE_BYTES and response.isclosed()
                                and response.length in (0, None) and connection.sock is not None)
                if reusable:
                    with self._pool_lock:
                        if len(self._idle) < _MAX_IDLE_CONNECTIONS:
                            self._idle.append(connection)
                            keep = True
                return raw
            finally:
                if not keep:
                    connection.close()
                    connection = None

    @staticmethod
    def _status_error(status: int) -> Exception:
        if status in (401, 403):
            return TerminalError("classifier_unauthorized", "The classifier refused the API key: check ALERTS_CLASSIFY_API_KEY on the alerts plugin.")
        if status in _RETRYABLE_STATUSES or status >= 500:
            return RetryableError("classifier_unavailable", f"The classifier is unavailable (HTTP {status}); the core retries.")
        return TerminalError("classifier_refused_request", f"The classifier refused the request (HTTP {status}).")

    @staticmethod
    def _parse(raw: bytes, count: int) -> list[tuple[float, float]]:
        invalid = TerminalError("classifier_invalid_answer", "The classifier answered without valid bounded scores.")
        if len(raw) > MAX_RESPONSE_BYTES:
            raise invalid
        try:
            data = json.loads(raw).get("data")
        except (ValueError, AttributeError):
            raise invalid from None
        if not isinstance(data, list) or len(data) != count:
            raise invalid
        answers: list[tuple[float, float] | None] = [None] * count
        for entry in data:
            if not isinstance(entry, dict):
                raise invalid
            index, score, margin = entry.get("index"), entry.get("score"), entry.get("raw_margin")
            if type(index) is not int or not 0 <= index < count or answers[index] is not None:
                raise invalid
            if any(type(v) not in (int, float) or not math.isfinite(v) for v in (score, margin)) or not 0.0 <= score <= 1.0:
                raise invalid
            answers[index] = (float(score), float(margin))
        return [a for a in answers if a is not None]
