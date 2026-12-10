"""Optional title NLI soft features for the joint score of the open classifier backend.

A ``TitleNLIScorer`` judges (article title, alert description) pairs as premise and hypothesis and returns the
probabilities ``(p_contradiction, p_entailment)`` of each pair. ``HTTPClassifier`` adds
``w_lpC * log(p_contradiction) + w_lpE * log(p_entailment)`` to the joint logit, so an alert whose title reports
the opposite outcome is pushed down. ``ONNXTitleNLIScorer`` runs an FP32 ONNX export of an NLI cross-encoder on
the CPU (never a GPU): an INT8 export collapsed the reference model towards "neutral" in our measurements, so a
quantized graph is refused. ``onnxruntime``, ``numpy`` and ``tokenizers`` are only imported when it is configured.
"""
from __future__ import annotations

import functools
import json
import mmap
import os
from pathlib import Path
from typing import Any, Protocol, Sequence

from quivr_plugin import RetryableError, TerminalError

# Index order of the logits of mDeBERTa-v3-base-mnli-fever-anli and most MNLI exports.
DEFAULT_LABELS = ("entailment", "neutral", "contradiction")
MAX_TOKENS = 256
MIN_PROBABILITY = 1e-6
# Operators that only appear in quantized graphs. Their names are stored as plain strings in the protobuf.
QUANTIZED_OPERATORS = (b"MatMulInteger", b"DynamicQuantizeLinear", b"QLinearMatMul", b"ConvInteger", b"DequantizeLinear")


def misconfigured(message: str) -> TerminalError:
    return TerminalError("classifier_misconfigured", message)


class TitleNLIScorer(Protocol):
    """Judges whether each alert description follows from, or contradicts, the article title."""

    name: str

    def score(self, pairs: Sequence[tuple[str, str]]) -> list[tuple[float, float]]:
        """``(p_contradiction, p_entailment)`` in [0, 1] for every ``(title, description)`` pair, in order.

        Raises ``RetryableError`` or ``TerminalError`` when it cannot judge; never a neutral value.
        """
        ...


def label_indices(labels: Sequence[str]) -> tuple[int, int, int]:
    """``(entailment, contradiction, count)`` from label names in logit order."""
    names = [str(label).strip().lower() for label in labels]
    entailment = [i for i, n in enumerate(names) if n.startswith("entail")]
    contradiction = [i for i, n in enumerate(names) if n.startswith("contradict")]
    if len(names) < 2 or len(entailment) != 1 or len(contradiction) != 1:
        raise misconfigured("ALERTS_CLASSIFY_TITLE_NLI_LABELS must name each of entailment and contradiction once, in logit order.")
    return entailment[0], contradiction[0], len(names)


def labels_of(model_path: Path, labels: Sequence[str] | None) -> Sequence[str]:
    """Explicit labels, else ``id2label`` of a ``config.json`` beside the model, else ``DEFAULT_LABELS``."""
    if labels:
        return labels
    config = model_path.parent / "config.json"
    if not config.is_file():
        return DEFAULT_LABELS
    try:
        id2label = json.loads(config.read_text(encoding="utf-8")).get("id2label")
        if id2label:
            return [id2label[str(i)] for i in range(len(id2label))]
    except (ValueError, KeyError, AttributeError, OSError):
        raise misconfigured(f"{config} has no readable id2label; set ALERTS_CLASSIFY_TITLE_NLI_LABELS.") from None
    return DEFAULT_LABELS


def probabilities(logits: Sequence[Sequence[float]], entailment: int, contradiction: int) -> list[tuple[float, float]]:
    """Stable softmax of the whole batch of NLI logits, as ``(p_contradiction, p_entailment)`` per row."""
    import numpy  # noqa: PLC0415 (optional dependency)

    array = numpy.asarray(logits, dtype=numpy.float64)
    if array.ndim == 1 and array.shape[0] == 0:
        return []
    if array.ndim != 2 or array.shape[1] == 0:
        raise TerminalError("classifier_invalid_answer", "The title NLI model returned non-finite logits.")
    if not bool(numpy.all(numpy.isfinite(array))):
        raise TerminalError("classifier_invalid_answer", "The title NLI model returned non-finite logits.")
    shifted = array - numpy.max(array, axis=1, keepdims=True)
    exps = numpy.exp(shifted)
    normalized = exps / numpy.sum(exps, axis=1, keepdims=True)
    return [(float(normalized[i, contradiction]), float(normalized[i, entailment])) for i in range(array.shape[0])]


def refuse_quantized(path: Path) -> None:
    """Refuse an ONNX graph that holds quantization operators: only FP32 keeps the calibrated probabilities."""
    with path.open("rb") as handle, mmap.mmap(handle.fileno(), 0, access=mmap.ACCESS_READ) as data:
        for operator in QUANTIZED_OPERATORS:
            if data.find(operator) != -1:
                raise misconfigured(f"{path} is a quantized ({operator.decode()}) ONNX model; title NLI needs the FP32 export.")


MAX_INTRA_OP_THREADS = 4
INTER_OP_THREADS = 1


def _intra_op_threads() -> int:
    """Bound ONNX intra-op workers to a small per-process budget instead of every host core."""
    return min(MAX_INTRA_OP_THREADS, os.cpu_count() or 1)


def _session_options(onnxruntime: Any) -> Any:
    """CPU session options with a bounded thread budget and no idle spin-wait across co-located workers."""
    options = onnxruntime.SessionOptions()
    options.intra_op_num_threads = _intra_op_threads()
    options.inter_op_num_threads = INTER_OP_THREADS
    options.add_session_config_entry("session.intra_op.allow_spinning", "0")
    options.add_session_config_entry("session.inter_op.allow_spinning", "0")
    return options


@functools.lru_cache(maxsize=4)
def _load(model_path: str, tokenizer_path: str) -> tuple[Any, Any]:
    """One CPU session and tokenizer per model, shared by every classifier built from the environment."""
    import onnxruntime  # noqa: PLC0415 (optional dependency)
    from tokenizers import Tokenizer  # noqa: PLC0415

    refuse_quantized(Path(model_path))
    try:
        session = onnxruntime.InferenceSession(model_path, sess_options=_session_options(onnxruntime),
                                               providers=["CPUExecutionProvider"])
        tokenizer = Tokenizer.from_file(tokenizer_path)
    except Exception as error:  # noqa: BLE001 (any load failure is a configuration problem)
        raise misconfigured(f"The title NLI model or tokenizer cannot be loaded ({type(error).__name__}).") from None
    if any(i.type != "tensor(int64)" for i in session.get_inputs()) or session.get_outputs()[0].type != "tensor(float)":
        raise misconfigured(f"{model_path} must take int64 token inputs and return FP32 logits.")
    tokenizer.enable_truncation(max_length=MAX_TOKENS)
    tokenizer.enable_padding()
    return session, tokenizer


class ONNXTitleNLIScorer:
    """An FP32 ONNX NLI cross-encoder on the CPU, loaded on first use.

    ``tokenizer_path`` defaults to ``tokenizer.json`` beside the model. ``labels`` names the logits in order; by
    default they come from ``config.json`` beside the model, else ``DEFAULT_LABELS``. ``session`` and ``tokenizer``
    may be injected (for example by tests); otherwise ``onnxruntime`` and ``tokenizers`` must be installed.
    """

    name = "ONNX title NLI"

    def __init__(self, model_path: str, tokenizer_path: str = "", *, labels: Sequence[str] | None = None,
                 session: Any = None, tokenizer: Any = None) -> None:
        model = Path(model_path)
        tokenizer_file = Path(tokenizer_path) if tokenizer_path else model.parent / "tokenizer.json"
        if session is None or tokenizer is None:
            for module in ("onnxruntime", "numpy", "tokenizers"):
                try:
                    __import__(module)
                except ImportError:
                    raise misconfigured(f"ALERTS_CLASSIFY_TITLE_NLI_MODEL_PATH is set but {module} is not installed: "
                                        "pip install onnxruntime numpy tokenizers.") from None
            for path, variable in ((model, "MODEL_PATH"), (tokenizer_file, "TOKENIZER_PATH")):
                if not path.is_file():
                    raise misconfigured(f"ALERTS_CLASSIFY_TITLE_NLI_{variable} {path} is not a file.")
        self.model_path = str(model)
        self.tokenizer_path = str(tokenizer_file)
        self._entailment, self._contradiction, self._count = label_indices(labels_of(model, labels))
        self._session = session
        self._tokenizer = tokenizer

    def score(self, pairs: Sequence[tuple[str, str]]) -> list[tuple[float, float]]:
        if not pairs:
            return []
        if self._session is None or self._tokenizer is None:
            self._session, self._tokenizer = _load(self.model_path, self.tokenizer_path)
        import numpy  # noqa: PLC0415 (optional dependency)

        encodings = self._tokenizer.encode_batch([tuple(p) for p in pairs])
        columns = {"input_ids": [e.ids for e in encodings], "attention_mask": [e.attention_mask for e in encodings],
                   "token_type_ids": [e.type_ids for e in encodings]}
        feed = {i.name: numpy.asarray(columns[i.name], dtype=numpy.int64) for i in self._session.get_inputs()}
        try:
            (logits, *_) = self._session.run(None, feed)
        except MemoryError:
            raise RetryableError("classifier_unavailable", "The title NLI model ran out of memory; the core retries.") from None
        except Exception as error:  # noqa: BLE001 (a failed run never becomes a neutral value)
            raise TerminalError("classifier_refused_request", f"The title NLI model failed ({type(error).__name__}).") from None
        shape = getattr(logits, "shape", None)
        if shape is None:
            rows = getattr(logits, "tolist", lambda: logits)()
            if len(rows) != len(pairs) or any(len(row) != self._count for row in rows):
                raise TerminalError("classifier_invalid_answer", "The title NLI model returned logits of the wrong shape.")
            return probabilities(rows, self._entailment, self._contradiction)
        if len(shape) != 2 or shape[0] != len(pairs) or shape[1] != self._count:
            raise TerminalError("classifier_invalid_answer", "The title NLI model returned logits of the wrong shape.")
        return probabilities(logits, self._entailment, self._contradiction)
