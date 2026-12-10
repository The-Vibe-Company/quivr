"""The FP32 ONNX title NLI scorer around a fake runtime: no model, no download, no onnxruntime needed.

Run: python3 -m unittest discover -s tests
"""
import json
import math
import sys
import tempfile
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from quivr_plugin import RetryableError, TerminalError

from alerts import title_nli
from alerts.title_nli import ONNXTitleNLIScorer, probabilities


class FakeArray:
    """Minimal 1-D/2-D numeric array so the vectorized softmax runs without numpy installed."""

    def __init__(self, data, dtype=None):
        self.data = data
        self.dtype = dtype
        if isinstance(data, list) and data and isinstance(data[0], list):
            self.ndim, self.shape = 2, (len(data), len(data[0]))
        elif isinstance(data, list):
            self.ndim, self.shape = 1, (len(data),)
        else:
            self.ndim, self.shape = 0, ()

    def tolist(self):
        return self.data

    def __sub__(self, other):
        if isinstance(other, FakeArray) and other.ndim == 2 and other.shape[1] == 1:
            return FakeArray([[value - other.data[i][0] for value in row] for i, row in enumerate(self.data)], self.dtype)
        return FakeArray([[value - other.data[i][j] for j, value in enumerate(row)] for i, row in enumerate(self.data)],
                         self.dtype)

    def __truediv__(self, other):
        if isinstance(other, FakeArray) and other.ndim == 2 and other.shape[1] == 1:
            return FakeArray([[value / other.data[i][0] for value in row] for i, row in enumerate(self.data)], self.dtype)
        return FakeArray([[value / other.data[i][j] for j, value in enumerate(row)] for i, row in enumerate(self.data)],
                         self.dtype)

    def __getitem__(self, key):
        if isinstance(key, tuple):
            row, column = key
            return self.data[row][column]
        return self.data[key]


class FakeNumpy:
    int64 = "int64"
    float64 = "float64"

    @staticmethod
    def asarray(data, dtype=None):
        if isinstance(data, FakeArray):
            return FakeArray(data.data, dtype or data.dtype)
        return FakeArray(data, dtype)

    @staticmethod
    def isfinite(array):
        if array.ndim == 1:
            return FakeArray([math.isfinite(value) for value in array.data], "bool")
        return FakeArray([[math.isfinite(value) for value in row] for row in array.data], "bool")

    @staticmethod
    def all(array):
        if isinstance(array, FakeArray):
            values = array.data if array.ndim == 1 else [value for row in array.data for value in row]
            return all(values)
        return all(array)

    @staticmethod
    def max(array, axis=1, keepdims=True):
        assert axis == 1 and keepdims
        return FakeArray([[max(row)] for row in array.data], array.dtype)

    @staticmethod
    def exp(array):
        return FakeArray([[math.exp(value) for value in row] for row in array.data], array.dtype)

    @staticmethod
    def sum(array, axis=1, keepdims=True):
        assert axis == 1 and keepdims
        return FakeArray([[math.fsum(row)] for row in array.data], array.dtype)


class Tokenizer:
    def __init__(self):
        self.batches = []

    def encode_batch(self, pairs):
        self.batches.append(pairs)
        return [SimpleNamespace(ids=[len(p), len(h)], attention_mask=[1, 1], type_ids=[0, 1]) for p, h in pairs]


class Session:
    def __init__(self, logits=None, error=None, inputs=("input_ids", "attention_mask")):
        self.logits, self.error, self.feeds = logits, error, []
        self.inputs = [SimpleNamespace(name=n) for n in inputs]

    def get_inputs(self):
        return self.inputs

    def run(self, outputs, feed):
        self.feeds.append(feed)
        if self.error:
            raise self.error
        return [self.logits]


def rounded(answers):
    return [tuple(round(p, 6) for p in answer) for answer in answers]


def reference_probabilities(logits, entailment, contradiction):
    """The per-row Python softmax the scorer used before the batch NumPy path."""
    out = []
    for row in logits:
        values = [float(value) for value in row]
        if not values or not all(math.isfinite(value) for value in values):
            raise TerminalError("classifier_invalid_answer", "The title NLI model returned non-finite logits.")
        top = max(values)
        exps = [math.exp(value - top) for value in values]
        total = sum(exps)
        out.append((exps[contradiction] / total, exps[entailment] / total))
    return out


class Scorer(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dir = Path(directory.name)
        self.model = self.dir / "model.onnx"
        self.model.write_bytes(b"\x08\x07 graph of MatMul Softmax Add")
        (self.dir / "tokenizer.json").write_text("{}")
        patcher = patch.dict(sys.modules, {"numpy": FakeNumpy})
        patcher.start()
        self.addCleanup(patcher.stop)

    def scorer(self, session, labels=None):
        return ONNXTitleNLIScorer(str(self.model), labels=labels, session=session, tokenizer=Tokenizer())

    def test_one_run_returns_the_softmax_of_contradiction_and_entailment_in_the_configured_order(self):
        rows = [[2.0, 0.0, -1.0], [-3.0, 0.5, 4.0]]
        # Default order: entailment, neutral, contradiction. softmax([2, 0, -1]) = (0.843795, 0.114195, 0.042010).
        session = Session(rows)
        scorer = self.scorer(session)
        got = scorer.score([("Title A", "Alert A"), ("Title A", "Alert B")])
        self.assertEqual(rounded(got), [(0.04201, 0.843795), (0.969829, 0.000884)])
        self.assertEqual(scorer._tokenizer.batches, [[("Title A", "Alert A"), ("Title A", "Alert B")]])
        # Only the inputs the graph declares are fed, as int64.
        feed = session.feeds[0]
        self.assertEqual(set(feed), {"input_ids", "attention_mask"})
        self.assertEqual(feed["input_ids"].dtype, "int64")
        self.assertEqual(feed["input_ids"].tolist(), [[7, 7], [7, 7]])
        self.assertEqual(feed["attention_mask"].tolist(), [[1, 1], [1, 1]])
        # config.json beside the model wins over the default; explicit labels win over both.
        (self.dir / "config.json").write_text(json.dumps({"id2label": {"0": "CONTRADICTION", "1": "NEUTRAL", "2": "ENTAILMENT"}}))
        self.assertEqual(rounded(self.scorer(Session(rows[:1])).score([("t", "a")])), [(0.843795, 0.04201)])
        self.assertEqual(rounded(self.scorer(Session(rows[:1]), labels=["neutral", "entailment", "contradiction"]).score([("t", "a")])),
                         [(0.04201, 0.114195)])
        self.assertEqual(self.scorer(Session(None)).score([]), [])

    def test_invalid_labels_and_paths_are_configuration_errors(self):
        for labels in (["entailment", "neutral"], ["entailment", "entailment", "contradiction"], ["yes", "no", "maybe"]):
            with self.subTest(labels=labels), self.assertRaises(TerminalError) as caught:
                self.scorer(Session(None), labels=labels)
            self.assertEqual(caught.exception.code, "classifier_misconfigured")
        (self.dir / "config.json").write_text('{"id2label": {"1": "entailment"}}')
        with self.assertRaises(TerminalError):
            self.scorer(Session(None))
        runtime = {"onnxruntime": SimpleNamespace(), "tokenizers": SimpleNamespace()}
        with patch.dict(sys.modules, runtime), self.assertRaises(TerminalError) as caught:
            ONNXTitleNLIScorer(str(self.model), str(self.dir / "missing.json"))
        self.assertIn("TOKENIZER_PATH", caught.exception.message)

    def test_a_quantized_graph_is_refused_before_it_is_loaded(self):
        self.model.write_bytes(b"\x08\x07 graph of MatMulInteger DynamicQuantizeLinear")
        loaded = []
        runtime = {"onnxruntime": SimpleNamespace(InferenceSession=lambda *a, **k: loaded.append(a)),
                   "tokenizers": SimpleNamespace(Tokenizer=SimpleNamespace(from_file=lambda path: loaded.append(path)))}
        with patch.dict(sys.modules, runtime):
            scorer = ONNXTitleNLIScorer(str(self.model))
            with self.assertRaises(TerminalError) as caught:
                scorer.score([("t", "a")])
        self.assertEqual(caught.exception.code, "classifier_misconfigured")
        self.assertIn("FP32", caught.exception.message)
        self.assertEqual(loaded, [])

    def test_a_failed_run_or_a_bad_output_raises_and_is_never_neutral(self):
        cases = [(Session(error=MemoryError()), RetryableError, "classifier_unavailable"),
                 (Session(error=RuntimeError("bad input")), TerminalError, "classifier_refused_request"),
                 (Session([[0.0, 0.0, 0.0]] * 2), TerminalError, "classifier_invalid_answer"),
                 (Session([[0.0, 0.0]]), TerminalError, "classifier_invalid_answer"),
                 (Session([[float("nan"), 0.0, 0.0]]), TerminalError, "classifier_invalid_answer"),
                 (Session(FakeArray([[0.0, 0.0, 0.0]] * 2)), TerminalError, "classifier_invalid_answer"),
                 (Session(FakeArray([[0.0, 0.0]])), TerminalError, "classifier_invalid_answer"),
                 (Session(FakeArray([[float("nan"), 0.0, 0.0]])), TerminalError, "classifier_invalid_answer")]
        for session, error, code in cases:
            with self.subTest(code=code, logits=session.logits), self.assertRaises(error) as caught:
                self.scorer(session).score([("t", "a")])
            self.assertEqual(caught.exception.code, code)

    def test_array_logits_use_the_vectorized_path_with_the_same_label_mapping(self):
        logits = FakeArray([[2.0, 0.0, -1.0]])
        self.assertEqual(rounded(self.scorer(Session(logits)).score([("t", "a")])), [(0.04201, 0.843795)])


class Softmax(unittest.TestCase):
    def setUp(self):
        patcher = patch.dict(sys.modules, {"numpy": FakeNumpy})
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_batch_softmax_matches_the_per_row_reference_for_extreme_and_tied_logits(self):
        batches = [
            [[2.0, 0.0, -1.0], [-3.0, 0.5, 4.0]],
            [[1000.0, -1000.0, 0.0], [-1000.0, 999.0, 0.0], [1e4, 1e4, 1e4]],
            [[0.0, 0.0, 0.0], [5.0, 5.0, 0.0], [-5.0, -5.0, -5.0]],
            [[1.0, 2.0, 3.0]],
        ]
        for logits in batches:
            with self.subTest(logits=logits):
                got = probabilities(logits, 0, 2)
                expected = reference_probabilities(logits, 0, 2)
                self.assertEqual(len(got), len(expected))
                for actual, wanted in zip(got, expected):
                    for left, right in zip(actual, wanted):
                        self.assertAlmostEqual(left, right, places=12)

    def test_empty_batch_and_invalid_rows(self):
        self.assertEqual(probabilities([], 0, 2), [])
        for logits in ([[float("nan"), 0.0, 0.0]], [[float("inf"), 0.0, 0.0]], [[]]):
            with self.subTest(logits=logits), self.assertRaises(TerminalError) as caught:
                probabilities(logits, 0, 2)
            self.assertEqual(caught.exception.code, "classifier_invalid_answer")


class SessionOptions(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dir = Path(directory.name)
        self.model = self.dir / "model.onnx"
        self.model.write_bytes(b"\x08\x07 graph of MatMul Softmax Add")
        self.tokenizer = self.dir / "tokenizer.json"
        self.tokenizer.write_text("{}")
        title_nli._load.cache_clear()
        self.addCleanup(title_nli._load.cache_clear)

    def test_thread_budget_is_bounded_by_host_cores_and_the_cap(self):
        for cpu_count, expected in ((None, 1), (0, 1), (1, 1), (2, 2), (8, 4), (128, 4)):
            with self.subTest(cpu_count=cpu_count), patch.object(title_nli.os, "cpu_count", return_value=cpu_count):
                self.assertEqual(title_nli._intra_op_threads(), expected)

    def test_session_options_disable_spinning_and_bound_both_pools(self):
        class FakeSessionOptions:
            def __init__(self):
                self.intra_op_num_threads = None
                self.inter_op_num_threads = None
                self.entries = {}

            def add_session_config_entry(self, key, value):
                self.entries[key] = value

        with patch.object(title_nli.os, "cpu_count", return_value=64):
            options = title_nli._session_options(SimpleNamespace(SessionOptions=FakeSessionOptions))
        self.assertEqual(options.intra_op_num_threads, 4)
        self.assertEqual(options.inter_op_num_threads, 1)
        self.assertEqual(options.entries["session.intra_op.allow_spinning"], "0")
        self.assertEqual(options.entries["session.inter_op.allow_spinning"], "0")

    def test_load_constructs_the_inference_session_with_those_options(self):
        recorded = {}

        class FakeSessionOptions:
            def __init__(self):
                self.intra_op_num_threads = None
                self.inter_op_num_threads = None
                self.entries = {}

            def add_session_config_entry(self, key, value):
                self.entries[key] = value

        class FakeSession:
            def __init__(self, path, sess_options=None, providers=None):
                recorded.update(path=path, options=sess_options, providers=providers)

            def get_inputs(self):
                return [SimpleNamespace(type="tensor(int64)"), SimpleNamespace(type="tensor(int64)")]

            def get_outputs(self):
                return [SimpleNamespace(type="tensor(float)")]

        class FakeTokenizer:
            @classmethod
            def from_file(cls, path):
                recorded["tokenizer_path"] = path
                return cls()

            def enable_truncation(self, **kwargs):
                recorded["truncation"] = kwargs

            def enable_padding(self, **kwargs):
                recorded["padding"] = kwargs

        runtime = {"onnxruntime": SimpleNamespace(SessionOptions=FakeSessionOptions, InferenceSession=FakeSession),
                   "tokenizers": SimpleNamespace(Tokenizer=FakeTokenizer)}
        with patch.dict(sys.modules, runtime), patch.object(title_nli.os, "cpu_count", return_value=32):
            title_nli._load(str(self.model), str(self.tokenizer))
        options = recorded["options"]
        self.assertEqual(options.intra_op_num_threads, 4)
        self.assertEqual(options.inter_op_num_threads, 1)
        self.assertEqual(options.entries["session.intra_op.allow_spinning"], "0")
        self.assertEqual(options.entries["session.inter_op.allow_spinning"], "0")
        self.assertEqual(recorded["providers"], ["CPUExecutionProvider"])
        self.assertEqual(recorded["tokenizer_path"], str(self.tokenizer))


class SoftmaxBenchmark(unittest.TestCase):
    def test_batch_softmax_before_after_benchmark(self):
        try:
            import numpy
        except ImportError:
            self.skipTest("numpy is not installed")
        if not hasattr(numpy, "__version__"):
            self.skipTest("numpy is not installed")
        rows = [[((row * 17 + column * 11) % 61) - 30 + (row % 5) * 0.25 for column in range(5)] for row in range(512)]
        logits = numpy.asarray(rows, dtype=numpy.float32)
        repetitions = 200
        started = time.perf_counter()
        for _ in range(repetitions):
            reference_probabilities(logits.tolist(), 0, 4)
        before = time.perf_counter() - started
        started = time.perf_counter()
        for _ in range(repetitions):
            probabilities(logits, 0, 4)
        after = time.perf_counter() - started
        expected = reference_probabilities(rows, 0, 4)
        current = probabilities(logits, 0, 4)
        for actual, wanted in zip(current, expected):
            for left, right in zip(actual, wanted):
                self.assertAlmostEqual(left, right, places=12)
        print(f"\nsoftmax {len(rows)} rows x {repetitions}: before {before:.6f}s, after {after:.6f}s "
              f"({before / after:.1f}x)")
        self.assertLess(after, before)


if __name__ == "__main__":
    unittest.main()
