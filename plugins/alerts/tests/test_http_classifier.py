"""The open /v1/classify backend against a real local HTTP server, never a model or a vendor.

The fake endpoint follows deploy/modal/inference_h100_core.py: 1..64 alerts per request,
`score = sigmoid(calibration_a * raw_margin + calibration_b)`, `raw_margin` +3 for an alert whose
first word appears in the article and -3 otherwise.

Run: python3 -m unittest discover -s tests
"""
import json
import math
import os
import sys
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from types import SimpleNamespace
from unittest.mock import patch

from quivr_plugin import RetryableError, TerminalError

from alerts import rule
from alerts.http_classifier import HTTPClassifier, MAX_RESPONSE_BYTES
from alerts.jev import Jev
from alerts.title_nli import ONNXTitleNLIScorer
from support import handler_decisions, reply

STRIKE = "Dockers on strike at a harbour"
VISAS = "Diplomatic tensions over visas"
STATE = {"title": "Harbour staff walk out over pay", "source": "wire", "author": "Jane Doe",
         "text": "Dockers at the northern harbour began a walkout on Tuesday."}
SPACE = "text-space-1"
PARTS = [
    {"key": "title", "role": "title", "text": STATE["title"]},
    {"key": "body", "role": "body", "text": STATE["text"], "vectors": [{"segment_id": "body-1", "vector": [1, 0]}]},
]


# The pre-registered polarity rubric and probe statements, spelled out so an accidental edit fails a test.
POLARITY = ("The Query is a news ARTICLE and the Document is a news ALERT description. Answer yes only if the article's main "
            "subject (or a substantial part of it) is the event or development the alert describes AND it goes in the SAME "
            "direction. The article may use other words or another language. Answer no if the article reports the opposite or "
            "reversed outcome \u2014 for example a rate cut instead of a hike, a merger approved instead of blocked, restrictions "
            "lifted or eased instead of imposed or tightened, a strike averted or called off instead of happening, prices "
            "falling instead of rising. Also answer no if the article is about something else or mentions the topic only in passing.")
PROBE_INSTRUCTION = "Judge whether the statement in the Document is true for the text in the Query. The texts may be in different languages."
PROBES = ["The article reports that an expected, threatened or ongoing event was cancelled, called off, averted, lifted, eased, "
          "denied, rejected, blocked, abandoned, reversed or ended, or that a feared problem did not happen or was resolved.",
          "The article reports that something decreased, fell, was cut, frozen, reduced, removed or scrapped."]


def sigmoid(value):
    return 1.0 / (1.0 + math.exp(-value))


class Endpoint(unittest.TestCase):
    """Each test talks to a fresh local server that records every request it receives."""

    def setUp(self):
        self.requests = []
        self.status = 200
        self.raw = None          # a literal response body replacing the computed one
        self.margins = None      # a list of margins replacing the computed ones
        self.margins_for = None  # a function of the request body returning margins, replacing the computed ones
        self.status_for = None   # a function of the request body returning the status
        self.release = threading.Event()
        test = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"
            disable_nagle_algorithm = True
            wbufsize = -1

            def log_message(self, *args):
                pass

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                test.requests.append({"path": self.path, "headers": dict(self.headers), "body": body,
                                      "peer": self.client_address})
                status = test.status_for(body) if test.status_for else test.status
                if status == "hang":
                    test.release.wait(10)
                    self.close_connection = True
                    return
                if status == "drop":
                    self.close_connection = True
                    return
                if status != 200:
                    payload = b'{"error":{"code":"nope"}}'
                    self.send_response(status)
                else:
                    a, b = body.get("calibration_a", 1.0), body.get("calibration_b", 0.0)
                    margins = (test.margins_for(body) if test.margins_for else None) or test.margins or [3.0 if alert.split()[0].lower() in body["article"].lower() else -3.0
                                               for alert in body["alerts"]]
                    payload = test.raw if test.raw is not None else json.dumps({
                        "object": "list", "model": "test-model", "role_order": body.get("role_order", "canonical"),
                        "data": [{"object": "classification", "index": i, "score": sigmoid(a * m + b), "raw_margin": m}
                                 for i, m in enumerate(margins)]}).encode()
                    self.send_response(200)
                if status == 302:
                    self.send_header("Location", "/redirected")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.02}, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.addCleanup(self.release.set)
        self.url = f"http://127.0.0.1:{server.server_address[1]}/v1/classify"

    def client(self, **kwargs):
        return HTTPClassifier(self.url, **kwargs)


class Wire(Endpoint):
    def test_the_default_request_puts_the_article_first_with_the_polarity_instruction_and_no_calibration(self):
        self.assertEqual(self.client().judge(STATE, [STRIKE, VISAS]), {STRIKE: sigmoid(3), VISAS: sigmoid(-3)})
        (request,) = self.requests
        self.assertEqual(request["path"], "/v1/classify")
        self.assertEqual(request["body"], {
            "article": "Harbour staff walk out over pay\nsource: wire\nauthor: Jane Doe\n\n"
                       "Dockers at the northern harbour began a walkout on Tuesday.",
            "alerts": [STRIKE, VISAS], "role_order": "article_first", "instruction": POLARITY})
        self.assertNotIn("Authorization", request["headers"])
        self.assertEqual(request["headers"]["Content-Type"], "application/json")

    def test_the_environment_sets_the_key_model_order_instruction_and_calibration(self):
        client = HTTPClassifier.from_environment({
            "ALERTS_CLASSIFY_URL": self.url, "ALERTS_CLASSIFY_API_KEY": " secret ", "ALERTS_CLASSIFY_MODEL": "org/model",
            "ALERTS_CLASSIFY_ROLE_ORDER": "canonical", "ALERTS_CLASSIFY_INSTRUCTION": "Judge the fit",
            "ALERTS_CLASSIFY_CAL_A": "2", "ALERTS_CLASSIFY_CAL_B": "-1", "ALERTS_CLASSIFY_TIMEOUT_SECONDS": "5"})
        self.assertEqual(client.model, "org/model")
        self.assertEqual(client.judge(STATE, [STRIKE]), {STRIKE: sigmoid(2 * 3 - 1)})
        (request,) = self.requests
        self.assertEqual(request["headers"]["Authorization"], "Bearer secret")
        self.assertEqual({k: v for k, v in request["body"].items() if k != "article"},
                         {"alerts": [STRIKE], "role_order": "canonical", "instruction": "Judge the fit",
                          "calibration_a": 2.0, "calibration_b": -1.0})

    def test_explicit_settings_keep_their_exact_previous_behaviour(self):
        canonical = self.client(role_order="canonical", instruction="Judge the fit", calibration_a=2.0, calibration_b=-1.0)
        canonical.judge(STATE, [STRIKE])
        self.assertEqual({k: v for k, v in self.requests[-1]["body"].items() if k != "article"},
                         {"alerts": [STRIKE], "role_order": "canonical", "instruction": "Judge the fit",
                          "calibration_a": 2.0, "calibration_b": -1.0})
        # An explicit empty instruction is the endpoint's own default, as before; only an omitted one is the polarity rubric.
        self.client(role_order="canonical", instruction="").judge(STATE, [STRIKE])
        self.assertEqual(self.requests[-1]["body"], {**self.requests[-1]["body"], "role_order": "canonical"})
        self.assertNotIn("instruction", self.requests[-1]["body"])
        self.assertNotIn("calibration_a", self.requests[-1]["body"])
        # A blank environment value keeps the default rubric, and the probes stay off.
        client = HTTPClassifier.from_environment({"ALERTS_CLASSIFY_URL": self.url, "ALERTS_CLASSIFY_INSTRUCTION": "  "})
        client.judge(STATE, [STRIKE])
        self.assertEqual(self.requests[-1]["body"]["instruction"], POLARITY)
        self.assertEqual(len(self.requests), 3)
        self.assertFalse(client.article_polarity_probes)

    def test_defaults_and_misconfiguration(self):
        self.assertIsNone(HTTPClassifier.from_environment({"ALERTS_CLASSIFY_URL": "  "}))
        client = HTTPClassifier.from_environment({"ALERTS_CLASSIFY_URL": self.url})
        self.assertEqual((client.model, client._role_order, client._a, client._b, client._timeout),
                         ("Qwen/Qwen3-Reranker-4B", "article_first", 1.0, 0.0, 15.0))
        for name, value in [("ROLE_ORDER", "reversed"), ("CAL_A", "0"), ("CAL_A", "abc"), ("CAL_B", "nan"), ("TIMEOUT_SECONDS", "inf"),
                            ("INSTRUCTION", "é" * 1100), ("ARTICLE_PROBES", "maybe"), ("PROBE_INSTRUCTION", "é" * 1100),
                            ("PROBE_WEIGHTS", "1"), ("PROBE_WEIGHTS", "1,2,3"), ("PROBE_WEIGHTS", "a,b"), ("PROBE_WEIGHTS", "nan,1")]:
            with self.subTest(name=name, value=value):
                with self.assertRaises(TerminalError) as caught:
                    HTTPClassifier.from_environment({"ALERTS_CLASSIFY_URL": self.url, f"ALERTS_CLASSIFY_{name}": value})
                self.assertEqual(caught.exception.code, "classifier_misconfigured")

    def test_more_than_64_alerts_are_split_into_requests_of_at_most_64_over_the_same_article(self):
        descriptions = [f"Topic{i} dockers" if i % 2 else f"Other{i} news" for i in range(130)]
        scores = self.client().judge_with_margins(STATE, descriptions)
        self.assertEqual([len(r["body"]["alerts"]) for r in self.requests], [64, 64, 2])
        self.assertEqual(len({r["body"]["article"] for r in self.requests}), 1)
        self.assertEqual(list(scores), descriptions)
        self.assertEqual(set(scores.values()), {(sigmoid(-3), -3.0)})

    def test_an_article_and_an_alert_stay_within_the_endpoint_limits(self):
        article = HTTPClassifier(self.url)
        long_state = {"title": "T", "text": "été " * 10_000}
        article.judge(long_state, [STRIKE])
        sent = self.requests[0]["body"]["article"]
        self.assertLessEqual(len(sent.encode()), 16 * 1024)
        self.assertTrue(sent.endswith("été"))
        with self.assertRaises(TerminalError) as caught:
            article.judge(STATE, ["é" * 1100])
        self.assertEqual(caught.exception.code, "classifier_refused_request")
        self.assertEqual(len(self.requests), 1)

    def test_an_empty_article_scores_zero_without_a_request(self):
        self.assertEqual(self.client().judge_with_margins({}, [STRIKE]), {STRIKE: (0.0, -math.inf)})
        self.assertEqual(self.requests, [])


class Errors(Endpoint):
    def classify_error(self, **server):
        for name, value in server.items():
            setattr(self, name, value)
        with self.assertRaises((TerminalError, RetryableError)) as caught:
            self.client(timeout=server.pop("timeout", 5)).judge(STATE, [STRIKE])
        return type(caught.exception).__name__, caught.exception.code

    def test_http_statuses_map_like_jev(self):
        for status, want in [(401, ("TerminalError", "classifier_unauthorized")), (403, ("TerminalError", "classifier_unauthorized")),
                             (429, ("RetryableError", "classifier_unavailable")), (500, ("RetryableError", "classifier_unavailable")),
                             (503, ("RetryableError", "classifier_unavailable")), (400, ("TerminalError", "classifier_refused_request")),
                             (404, ("TerminalError", "classifier_refused_request")), (422, ("TerminalError", "classifier_refused_request"))]:
            with self.subTest(status=status):
                self.assertEqual(self.classify_error(status=status), want)

    def test_a_post_redirect_is_refused(self):
        self.assertEqual(self.classify_error(status=302), ("TerminalError", "classifier_refused_request"))
        self.assertEqual([request["path"] for request in self.requests], ["/v1/classify"])

    def test_an_oversized_body_is_terminal_and_the_connection_is_discarded(self):
        client = self.client()
        self.raw = b'{"data":[{"index":0,"score":0.5,"raw_margin":0}]}' + b" " * MAX_RESPONSE_BYTES
        with self.assertRaises(TerminalError) as caught:
            client.judge(STATE, [STRIKE])
        self.assertEqual(caught.exception.code, "classifier_invalid_answer")
        self.raw = None
        self.assertEqual(client.judge(STATE, [STRIKE]), {STRIKE: sigmoid(3)})
        self.assertNotEqual(self.requests[0]["peer"], self.requests[1]["peer"])

    def test_a_stale_keep_alive_is_replayed_once_and_a_fresh_failure_is_retryable(self):
        client = self.client()
        self.assertEqual(client.judge(STATE, [STRIKE]), {STRIKE: sigmoid(3)})
        self.status_for = lambda body: "drop" if len(self.requests) == 2 else 200
        self.assertEqual(client.judge(STATE, [STRIKE]), {STRIKE: sigmoid(3)})
        self.assertEqual(self.requests[0]["peer"], self.requests[1]["peer"])
        self.assertNotEqual(self.requests[1]["peer"], self.requests[2]["peer"])

        self.status_for = lambda body: "drop"
        with self.assertRaises(RetryableError) as caught:
            client.judge(STATE, [STRIKE])
        self.assertEqual(caught.exception.code, "classifier_unavailable")
        self.assertEqual(len(self.requests), 5)
        self.assertEqual(self.requests[2]["peer"], self.requests[3]["peer"])
        self.assertNotEqual(self.requests[3]["peer"], self.requests[4]["peer"])

    def test_a_timeout_and_an_unreachable_endpoint_are_retryable(self):
        self.status = "hang"
        with self.assertRaises(RetryableError) as caught:
            self.client(timeout=0.2).judge(STATE, [STRIKE])
        self.assertEqual(caught.exception.code, "classifier_unavailable")
        with self.assertRaises(RetryableError) as caught:
            HTTPClassifier("http://127.0.0.1:9/v1/classify", timeout=2).judge(STATE, [STRIKE])
        self.assertEqual(caught.exception.code, "classifier_unavailable")

    def test_a_malformed_answer_is_terminal_and_never_a_no_match(self):
        entry = {"object": "classification", "index": 0, "score": 0.5, "raw_margin": 0.0}
        bad = [b"not json", b"[]", b"{}", b'{"data":{}}', b'{"data":[]}',
               *(json.dumps({"data": [{**entry, **change}]}).encode() for change in [
                   {"score": 1.5}, {"score": -0.1}, {"score": True}, {"score": "0.5"}, {"raw_margin": None}, {"index": 1}, {"index": True}]),
               b'{"data":[{"index":0,"score":NaN,"raw_margin":0}]}', b'{"data":[{"index":0,"score":0.5,"raw_margin":Infinity}]}',
               json.dumps({"data": [entry, entry]}).encode()]
        for raw in bad:
            with self.subTest(raw=raw):
                self.assertEqual(self.classify_error(raw=raw), ("TerminalError", "classifier_invalid_answer"))


class Environment(Endpoint):
    def configured(self, **env):
        return patch.dict(os.environ, {"TYPESAFE_API_KEY": "", "ALERTS_CLASSIFY_URL": "", **env})

    def test_the_open_endpoint_takes_precedence_and_jev_remains_the_fallback(self):
        with self.configured():
            self.assertIsNone(rule.default_classifier())
        with self.configured(TYPESAFE_API_KEY="k"):
            self.assertIsInstance(rule.default_classifier(), Jev)
        with self.configured(ALERTS_CLASSIFY_URL=self.url):
            self.assertIsInstance(rule.default_classifier(), HTTPClassifier)
        with self.configured(TYPESAFE_API_KEY="k", ALERTS_CLASSIFY_URL=self.url):
            self.assertIsInstance(rule.default_classifier(), HTTPClassifier)
        self.assertIs(rule.classifier, rule.default_classifier)

    def test_described_evaluations_reuse_the_connection_until_configuration_changes(self):
        evaluations = [({"kind": "described", "description": STRIKE, "meaning_check": "classifier"}, {})]
        for key in ("first", "first", "second"):
            with self.configured(ALERTS_CLASSIFY_URL=self.url, ALERTS_CLASSIFY_API_KEY=key):
                answer = reply(evaluations, parts=PARTS)
            self.assertEqual(answer.status, 200, answer.body)
        first, second, changed = self.requests
        self.assertEqual(first["peer"], second["peer"])
        self.assertNotEqual(second["peer"], changed["peer"])
        self.assertEqual([request["headers"]["Authorization"] for request in self.requests],
                         ["Bearer first", "Bearer first", "Bearer second"])

    def test_meaning_check_classifier_and_jev_are_decided_by_the_same_backend(self):
        evaluations = [({"kind": "described", "description": STRIKE, "meaning_check": check}, {}) for check in ("classifier", "jev")]
        evaluations += [({"kind": "described", "description": VISAS, "meaning_check": "classifier"}, {}),
                        ({"kind": "keywords_and_meaning", "match": {"term": "harbour"}, "description": STRIKE, "meaning_check": "classifier"}, {})]
        with self.configured(ALERTS_CLASSIFY_URL=self.url, ALERTS_CLASSIFY_API_KEY="secret"):
            answer = reply(evaluations, parts=PARTS)
        self.assertEqual(answer.status, 200, answer.body)
        self.assertEqual([d["decision"] for d in answer.body["decisions"]], ["match", "match", "no_match", "match"])
        self.assertEqual(len(self.requests), 1)
        self.assertEqual(self.requests[0]["body"]["alerts"], [VISAS, STRIKE])  # sorted
        details = answer.body["decisions"][3]["evidence"]["details"]
        self.assertEqual((details["meaning_check"], details["classifier"], details["model"]), ("classifier", "HTTP classifier", "Qwen/Qwen3-Reranker-4B"))

    def test_unknown_selectors_stay_refused_and_a_meaning_kind_stays_local(self):
        for expression in [{"kind": "described", "description": STRIKE, "meaning_check": "other"},
                           {"kind": "meaning", "description": STRIKE, "meaning_check": "classifier"}]:
            with self.subTest(expression=expression):
                self.assertEqual(reply([(expression, {})]).status, 400)

    def test_a_classifier_failure_is_reported_never_decided(self):
        self.status = 503
        with self.configured(ALERTS_CLASSIFY_URL=self.url):
            answer = reply([({"kind": "described", "description": STRIKE, "meaning_check": "classifier"}, {})], parts=PARTS)
        self.assertEqual((answer.status, answer.body["code"], answer.body["retryable"]), (503, "classifier_unavailable", True))


class Stage1(Endpoint):
    """The cosine gate prunes before the endpoint is asked; joint calibration needs the raw margin."""

    def ask(self, evaluations, query_vectors, configuration=None):
        classifier = self.client()
        with patch.object(rule, "classifier", lambda: classifier):
            return handler_decisions(
                [({"kind": "described", "description": d, "meaning_check": "classifier"}, c) for d, c in evaluations],
                parts=PARTS, query_vectors=query_vectors, configuration=configuration or {},
                record={"vector_space_id": SPACE, "vectors_ready": True})

    def near(self, vector):
        return {"vector_space_id": SPACE, "vector": vector}

    def test_without_a_gate_threshold_every_alert_is_asked(self):
        decisions = self.ask([(STRIKE, {}), (VISAS, {})], [self.near([0, 1]), self.near([1, 0])])
        self.assertEqual([d["decision"] for d in decisions], ["match", "no_match"])
        self.assertEqual(self.requests[0]["body"]["alerts"], sorted([STRIKE, VISAS]))

    def test_alerts_strictly_below_the_gate_are_pruned_without_a_call(self):
        gate = {"stage1_gate_threshold": 0.5}
        decisions = self.ask([(STRIKE, gate), (VISAS, gate)], [self.near([0, 1]), self.near([-1, 0])])
        self.assertEqual([d["decision"] for d in decisions], ["no_match", "no_match"])
        self.assertIn("below the stage 1 gate", decisions[0]["evidence"]["explanation"])
        self.assertEqual(self.requests, [])

    def test_only_the_survivors_are_asked_and_the_gate_is_inclusive(self):
        gate = {"stage1_gate_threshold": 1.0}
        decisions = self.ask([(VISAS, gate), (STRIKE, gate)], [self.near([0, 1]), self.near([3, 0])])
        self.assertEqual([d["decision"] for d in decisions], ["no_match", "match"])
        self.assertEqual([r["body"]["alerts"] for r in self.requests], [[STRIKE]])
        self.assertEqual(decisions[1]["evidence"]["details"]["stage1_similarity"], 1.0)

    def test_an_installer_gate_applies_and_a_subscription_overrides_it(self):
        installer = {"described": {"stage1_gate_threshold": 0.9}}
        decisions = self.ask([(STRIKE, {}), (STRIKE + " today", {"stage1_gate_threshold": 0.0})], [self.near([0, 1]), self.near([0, 1])], installer)
        self.assertEqual([d["decision"] for d in decisions], ["no_match", "match"])
        self.assertEqual([r["body"]["alerts"] for r in self.requests], [[STRIKE + " today"]])

    def test_a_pair_that_cannot_be_compared_is_not_gated(self):
        gate = {"stage1_gate_threshold": 0.99}
        decisions = self.ask([(STRIKE, gate), (STRIKE + " today", gate)], [None, {"vector_space_id": "other", "vector": [0, 1]}])
        self.assertEqual([d["decision"] for d in decisions], ["match", "match"])
        self.assertEqual(len(self.requests[0]["body"]["alerts"]), 2)

    def test_joint_calibration_replaces_the_score_of_surviving_pairs(self):
        joint = {"stage1_gate_threshold": 0.0, "joint_wz": 0.5, "joint_wc": 2.0, "joint_b": -1.0}
        rescue = {**joint, "joint_wz": 1.0, "joint_b": 3.0}
        decisions = self.ask([(STRIKE, joint), (VISAS, rescue)], [self.near([3, 4]), self.near([1, 0])])
        # Stage-2 margins are +3 and -3 (a no_match on its own); the best cosines are 0.6 and 1.0.
        details = decisions[0]["evidence"]["details"]
        self.assertEqual((details["score"], details["joint"], details["stage1_similarity"]), (round(sigmoid(1.5 + 1.2 - 1.0), 4), True, 0.6))
        self.assertEqual(decisions[1]["decision"], "match")
        self.assertEqual(decisions[1]["evidence"]["details"]["score"], round(sigmoid(-3.0 + 2.0 + 3.0), 4))

    def test_incomplete_joint_parameters_keep_the_stage_2_score(self):
        decisions = self.ask([(STRIKE, {"stage1_gate_threshold": 0.0, "joint_wz": 5.0})], [self.near([1, 0])])
        self.assertEqual(decisions[0]["evidence"]["details"]["score"], round(sigmoid(3), 4))
        self.assertFalse(decisions[0]["evidence"]["details"]["joint"])

    def test_the_parameters_are_part_of_the_configuration_schemas(self):
        expression = {"kind": "described", "description": STRIKE, "meaning_check": "classifier"}
        for configuration, status in [({"stage1_gate_threshold": 0.4, "joint_wz": 1, "joint_wc": 1, "joint_b": 0}, 200),
                                      ({"stage1_gate_threshold": 2}, 400), ({"joint_wz": "1"}, 400)]:
            with self.subTest(configuration=configuration), patch.object(rule, "classifier", lambda: self.client()):
                self.assertEqual(reply([(expression, configuration)], parts=PARTS).status, status)

    def test_a_classifier_without_margins_keeps_its_own_scores(self):
        class Plain:
            name, model = "Plain", "plain"

            def judge(self, state, descriptions):
                return {d: 0.9 for d in descriptions}

        evaluation = ({"kind": "described", "description": VISAS, "meaning_check": "classifier"},
                      {"stage1_gate_threshold": 0.0, "joint_wz": 1, "joint_wc": 1, "joint_b": -9})
        with patch.object(rule, "classifier", Plain):
            (decision,) = handler_decisions([evaluation], parts=PARTS, query_vectors=[self.near([1, 0])],
                                            record={"vector_space_id": SPACE, "vectors_ready": True})
        self.assertEqual((decision["decision"], decision["evidence"]["details"]["score"]), ("match", 0.9))


class Probes(Endpoint):
    """Article polarity probes: one extra call per article, added to the joint logit; off unless asked for."""

    # The deploy values of the probe model (no probes: 0.7686, 23.2620, -16.9474), as literal reference numbers.
    PROBED = {"stage1_gate_threshold": 0.6, "joint_wz": 0.7619, "joint_wc": 28.0997, "joint_b": -22.4142}
    PLAIN = {"stage1_gate_threshold": 0.6, "joint_wz": 0.7686, "joint_wc": 23.2620, "joint_b": -16.9474}

    def ask(self, evaluations, classifier, query_vector=None):
        with patch.object(rule, "classifier", lambda: classifier):
            return handler_decisions(
                [({"kind": "described", "description": d, "meaning_check": "classifier"}, c) for d, c in evaluations],
                parts=PARTS, query_vectors=[query_vector] * len(evaluations),
                record={"vector_space_id": SPACE, "vectors_ready": True})

    def near(self, vector):  # [4, 3] against the stored [1, 0]: cosine 0.8
        return {"vector_space_id": SPACE, "vector": vector}

    def probe_margins(self, neg, down):
        self.margins_for = lambda body: [neg, down] if body["alerts"] == PROBES else None

    def score(self, decisions, index=0):
        return decisions[index]["evidence"]["details"]["score"]

    def test_probes_are_off_by_default_and_the_p2_joint_logit_matches_the_reference(self):
        decisions = self.ask([(STRIKE, self.PLAIN)], self.client(), self.near([4, 3]))
        # 0.7686 * 3 + 23.2620 * 0.8 - 16.9474 = 3.968
        self.assertEqual(self.score(decisions), 0.9814)
        self.assertEqual(len(self.requests), 1)
        self.assertNotIn("article_probes", decisions[0]["evidence"]["details"])

    def test_one_probe_call_serves_every_alert_and_adds_the_weighted_margins_to_the_logit(self):
        self.probe_margins(2.0, -1.0)
        alerts = [(STRIKE, self.PROBED), (STRIKE + " today", self.PROBED), (VISAS, self.PROBED)]
        decisions = self.ask(alerts, self.client(article_polarity_probes=True), self.near([4, 3]))
        alert_calls = [r for r in self.requests if r["body"]["alerts"] != PROBES]
        probe_calls = [r for r in self.requests if r["body"]["alerts"] == PROBES]
        self.assertEqual((len(alert_calls), len(probe_calls)), (1, 1))
        self.assertEqual(len(alert_calls[0]["body"]["alerts"]), 3)
        # 0.7619 * 3 + 28.0997 * 0.8 + (-0.0952 * 2) + (-0.1447 * -1) - 22.4142 = 2.30556
        self.assertEqual(self.score(decisions), 0.9093)
        self.assertEqual(self.score(decisions, 1), 0.9093)
        # VISAS has the raw margin -3: 0.7619 * -3 + 22.47976 - 0.0457 - 22.4142 = -2.26, a no_match.
        self.assertEqual([d["decision"] for d in decisions], ["match", "match", "no_match"])
        self.assertTrue(decisions[0]["evidence"]["details"]["article_probes"])
        probe = probe_calls[0]["body"]
        self.assertEqual({k: v for k, v in probe.items() if k != "article"},
                         {"alerts": PROBES, "role_order": "article_first", "instruction": PROBE_INSTRUCTION})
        self.assertEqual(probe["article"], alert_calls[0]["body"]["article"])

    def test_probe_weights_instruction_and_calibration_are_their_own(self):
        self.probe_margins(2.0, -1.0)
        client = self.client(article_polarity_probes=True, article_probe_instruction="Is it true?", article_probe_weights=(0.5, 0.25),
                             instruction="Judge the fit", role_order="canonical", calibration_a=2.0, calibration_b=-1.0)
        decisions = self.ask([(STRIKE, self.PROBED)], client, self.near([4, 3]))
        # The alert margin is the raw +3, whatever the endpoint's calibration: the joint logit uses raw margins only.
        self.assertEqual(self.score(decisions), round(sigmoid(0.7619 * 3 + 28.0997 * 0.8 + 0.5 * 2 + 0.25 * -1 - 22.4142), 4))
        alerts, probe = (r["body"] for r in self.requests)
        self.assertEqual((alerts["role_order"], alerts["instruction"], alerts["calibration_a"]), ("canonical", "Judge the fit", 2.0))
        self.assertEqual({k: v for k, v in probe.items() if k != "article"},
                         {"alerts": PROBES, "role_order": "article_first", "instruction": "Is it true?"})

    def test_probes_are_not_asked_when_no_pair_is_scored_jointly(self):
        client = self.client(article_polarity_probes=True)
        self.ask([(STRIKE, {})], client, self.near([4, 3]))                                    # no joint parameters
        self.ask([(STRIKE, {"joint_wz": 1, "joint_wc": 1, "joint_b": 0})], client, self.near([4, 3]))   # no gate: no cosine
        self.ask([(STRIKE, {**self.PROBED, "stage1_gate_threshold": 0.9})], client, self.near([4, 3]))  # pruned: nothing asked
        self.assertEqual([r["body"]["alerts"] for r in self.requests][:2], [[STRIKE], [STRIKE]])
        self.assertEqual(len(self.requests), 2)

    def test_a_probe_failure_is_reported_and_never_replaced_by_a_neutral_value(self):
        for status, error, code in [(503, RetryableError, "classifier_unavailable"), (401, TerminalError, "classifier_unauthorized"),
                                    (422, TerminalError, "classifier_refused_request")]:
            self.status_for = lambda body, status=status: status if body["alerts"] == PROBES else 200
            with self.subTest(status=status), self.assertRaises(error) as caught:
                self.ask([(STRIKE, self.PROBED)], self.client(article_polarity_probes=True), self.near([4, 3]))
            self.assertEqual(caught.exception.code, code)
        self.status_for = None
        self.raw = b'{"data":[]}'
        with self.assertRaises(TerminalError) as caught:
            self.client().article_polarity_margins(STATE)
        self.assertEqual(caught.exception.code, "classifier_invalid_answer")

    def test_an_empty_article_has_neutral_probes_without_a_request(self):
        self.assertEqual(self.client().article_polarity_margins({}), (0.0, 0.0))
        self.assertEqual(self.requests, [])

    def test_the_environment_enables_the_probes_and_sets_their_instruction_and_weights(self):
        env = {"ALERTS_CLASSIFY_URL": self.url}
        client = HTTPClassifier.from_environment(env)
        self.assertEqual((client.article_polarity_probes, client.article_probe_weights), (False, (-0.0952, -0.1447)))
        for value in ("1", "true", "YES", "on"):
            self.assertTrue(HTTPClassifier.from_environment({**env, "ALERTS_CLASSIFY_ARTICLE_PROBES": value}).article_polarity_probes)
        for value in ("", "0", "false", "off"):
            self.assertFalse(HTTPClassifier.from_environment({**env, "ALERTS_CLASSIFY_ARTICLE_PROBES": value}).article_polarity_probes)
        client = HTTPClassifier.from_environment({**env, "ALERTS_CLASSIFY_ARTICLE_PROBES": "true", "ALERTS_CLASSIFY_PROBE_INSTRUCTION": "Is it true?",
                                                  "ALERTS_CLASSIFY_PROBE_WEIGHTS": "0.5, -0.25"})
        self.probe_margins(1.0, 1.0)
        self.assertEqual(client.article_probe_weights, (0.5, -0.25))
        self.assertEqual(client.article_polarity_margins(STATE), (1.0, 1.0))
        self.assertEqual(self.requests[0]["body"]["instruction"], "Is it true?")

    def test_jev_and_a_classifier_without_probes_keep_the_plain_joint_score(self):
        self.assertFalse(getattr(Jev, "article_polarity_probes", False))

        class Margins:
            name, model = "Margins", "margins"

            def judge_with_margins(self, state, descriptions):
                return {d: (0.5, 3.0) for d in descriptions}

            def judge(self, state, descriptions):
                return {d: 0.5 for d in descriptions}

        decisions = self.ask([(STRIKE, self.PLAIN)], Margins(), self.near([4, 3]))
        self.assertEqual(self.score(decisions), 0.9814)
        self.assertEqual(self.requests, [])


class FakeNLI:
    """A TitleNLIScorer that answers fixed (p_contradiction, p_entailment) per description and records its calls."""

    name = "fake NLI"

    def __init__(self, answers=None, error=None, raw=None):
        self.answers, self.error, self.raw, self.calls = answers or {}, error, raw, []

    def score(self, pairs):
        self.calls.append(list(pairs))
        if self.error:
            raise self.error
        return self.raw if self.raw is not None else [self.answers.get(hypothesis, (0.1, 0.1)) for _, hypothesis in pairs]


class TitleNLI(Endpoint):
    """Title NLI soft features: one scorer call per article, log-probabilities added to the joint logit; off unless set."""

    # Reference full-fit joint values of the title NLI model, with w_lpC, w_lpE = -0.3580, 0.3528.
    JOINT = {"stage1_gate_threshold": 0.6, "joint_wz": 0.7013, "joint_wc": 22.8464, "joint_b": -16.9639}

    def ask(self, evaluations, classifier, query_vectors, parts=PARTS):
        with patch.object(rule, "classifier", lambda: classifier):
            return handler_decisions(
                [({"kind": "described", "description": d, "meaning_check": "classifier"}, c) for d, c in evaluations],
                parts=parts, query_vectors=[{"vector_space_id": SPACE, "vector": v} for v in query_vectors],
                record={"vector_space_id": SPACE, "vectors_ready": True})

    def details(self, decisions, index=0):
        return decisions[index]["evidence"]["details"]

    def test_title_nli_is_off_by_default_and_keeps_the_joint_score(self):
        client = HTTPClassifier.from_environment({"ALERTS_CLASSIFY_URL": self.url})
        self.assertIsNone(client.title_nli)
        self.assertEqual(client.title_nli_weights, (-0.3580, 0.3528))
        decisions = self.ask([(STRIKE, self.JOINT)], client, [[4, 3]])
        # 0.7013 * 3 + 22.8464 * 0.8 - 16.9639 = 3.41712, cosine 0.8 against the stored [1, 0].
        self.assertEqual(self.details(decisions)["score"], 0.9682)
        self.assertNotIn("title_nli", self.details(decisions))
        self.assertEqual(len(self.requests), 1)

    def test_one_call_judges_every_gated_pair_and_a_contradicting_title_flips_the_decision(self):
        nli = FakeNLI({STRIKE: (0.05, 0.80), STRIKE + " today": (0.97, 0.0)})
        decisions = self.ask([(STRIKE, self.JOINT), (STRIKE + " today", self.JOINT), (VISAS, self.JOINT)],
                             self.client(title_nli=nli), [[4, 3], [4, 3], [-1, 0]])
        title = STATE["title"]
        self.assertEqual(nli.calls, [[(title, STRIKE), (title, STRIKE + " today")]])  # VISAS is pruned by the gate
        # 3.41712 - 0.3580 * ln(0.05) + 0.3528 * ln(0.80) = 4.41087
        self.assertEqual((decisions[0]["decision"], self.details(decisions)["score"]), ("match", 0.988))
        self.assertTrue(self.details(decisions)["title_nli"])
        # p_entailment 0 is clamped to 1e-6: 3.41712 - 0.3580 * ln(0.97) + 0.3528 * ln(1e-6) = -1.44609, a no_match
        # although the classifier alone (raw margin +3) and the plain joint score (0.9682) say match.
        self.assertEqual(decisions[1]["decision"], "no_match")
        self.assertIn("0.19", decisions[1]["evidence"]["explanation"])
        self.assertEqual(decisions[2]["decision"], "no_match")

    def test_no_call_for_a_pruned_pair_or_without_a_title(self):
        nli = FakeNLI()
        client = self.client(title_nli=nli)
        self.ask([(STRIKE, {**self.JOINT, "stage1_gate_threshold": 0.9})], client, [[4, 3]])          # pruned
        decisions = self.ask([(STRIKE, self.JOINT)], client, [[4, 3]], parts=PARTS[1:])             # no title Part
        self.assertEqual(nli.calls, [])
        self.assertEqual(self.details(decisions)["score"], 0.9682)
        self.assertNotIn("title_nli", self.details(decisions))

    def standalone(self, evaluations, classifier, parts=PARTS):
        """Described alerts without a query vector: no cosine, so never jointly scored."""
        with patch.object(rule, "classifier", lambda: classifier):
            return handler_decisions([({"kind": "described", "description": d, **({"meaning_check": m} if m else {})}, c)
                                      for d, c, m in evaluations], parts=parts)

    def test_a_standalone_alert_adds_the_title_terms_to_the_calibrated_margin(self):
        nli = FakeNLI({STRIKE: (0.05, 0.80), VISAS: (0.97, 0.0)})
        # The reference full-fit standalone values.
        client = self.client(title_nli=nli, calibration_a=0.7375, calibration_b=-0.6591, title_nli_weights=(-0.3479, 0.3216))
        for check in (None, "classifier", "jev"):
            nli.calls.clear()
            with self.subTest(meaning_check=check):
                decisions = self.standalone([(STRIKE, {}, check), (VISAS, {}, check)], client)
                title = STATE["title"]
                self.assertEqual(nli.calls, [[(title, VISAS), (title, STRIKE)]])
                # 0.7375 * 3 - 0.3479 * ln(0.05) + 0.3216 * ln(0.80) - 0.6591 = 2.53158
                expected = sigmoid(0.7375 * 3 - 0.3479 * math.log(0.05) + 0.3216 * math.log(0.80) - 0.6591)
                details = self.details(decisions)
                self.assertEqual((decisions[0]["decision"], details["score"]), ("match", round(expected, 4)))
                self.assertTrue(details["title_nli"])
                self.assertNotIn("stage1_similarity", details)
                self.assertNotIn("joint", details)
                self.assertEqual(decisions[1]["decision"], "no_match")
        self.assertEqual((client.cal_a, client.cal_b), (0.7375, -0.6591))
        env = HTTPClassifier.from_environment({"ALERTS_CLASSIFY_URL": self.url, "ALERTS_CLASSIFY_CAL_A": "0.7375",
                                               "ALERTS_CLASSIFY_CAL_B": "-0.6591"})
        self.assertEqual((env.cal_a, env.cal_b), (0.7375, -0.6591))
        default = HTTPClassifier.from_environment({"ALERTS_CLASSIFY_URL": self.url})
        self.assertEqual((default.cal_a, default.cal_b), (1.0, 0.0))

    def test_a_mixed_batch_makes_one_title_nli_call_for_joint_and_standalone_alerts(self):
        nli = FakeNLI({STRIKE: (0.05, 0.80), STRIKE + " today": (0.05, 0.80)})
        client = self.client(title_nli=nli)
        decisions = self.ask([(STRIKE, self.JOINT), (STRIKE + " today", {})], client, [[4, 3], None])
        title = STATE["title"]
        self.assertEqual(nli.calls, [[(title, STRIKE), (title, STRIKE + " today")]])
        self.assertEqual(len(self.requests), 1)
        joint, standalone = self.details(decisions), self.details(decisions, 1)
        # The joint formula is unchanged: 3.41712 - 0.3580 * ln(0.05) + 0.3528 * ln(0.80) = 4.41087.
        self.assertEqual((joint["score"], joint["joint"], joint["title_nli"]), (0.988, True, True))
        self.assertEqual(standalone["score"], round(sigmoid(3 - 0.3580 * math.log(0.05) + 0.3528 * math.log(0.80)), 4))
        self.assertTrue(standalone["title_nli"])
        self.assertNotIn("joint", standalone)

    def test_a_standalone_alert_without_a_title_keeps_the_endpoint_score(self):
        nli = FakeNLI()
        decisions = self.standalone([(STRIKE, {}, None)], self.client(title_nli=nli, calibration_a=2.0, calibration_b=-1.0),
                                    parts=PARTS[1:])
        self.assertEqual(nli.calls, [])
        details = self.details(decisions)
        self.assertEqual(details["score"], round(sigmoid(2.0 * 3 - 1.0), 4))
        self.assertNotIn("title_nli", details)

    def test_without_title_nli_or_with_jev_a_standalone_alert_is_unchanged(self):
        decisions = self.standalone([(STRIKE, {}, None)], self.client(calibration_a=2.0, calibration_b=-1.0))
        self.assertEqual(self.details(decisions)["score"], round(sigmoid(2.0 * 3 - 1.0), 4))
        self.assertNotIn("title_nli", self.details(decisions))
        self.assertIsNone(getattr(Jev, "title_nli", None))
        self.assertFalse(hasattr(Jev, "judge_with_margins"))

        class JevLike:
            name, model = "Jev", "jev"
            title_nli = None

            def __init__(self):
                self.calls = []

            def judge(self, state, descriptions):
                self.calls.append(descriptions)
                return {d: 0.7 for d in descriptions}

        jev_like, sent = JevLike(), len(self.requests)
        decisions = self.standalone([(STRIKE, {}, "jev")], jev_like)
        self.assertEqual(jev_like.calls, [[STRIKE]])
        self.assertEqual(self.details(decisions)["score"], 0.7)
        self.assertNotIn("title_nli", self.details(decisions))
        self.assertEqual(len(self.requests), sent)

    def test_a_scorer_failure_or_invalid_answer_is_reported_and_never_neutral(self):
        cases = [(FakeNLI(error=RetryableError("classifier_unavailable", "busy")), RetryableError, "classifier_unavailable"),
                 (FakeNLI(error=TerminalError("classifier_misconfigured", "bad")), TerminalError, "classifier_misconfigured"),
                 *((FakeNLI(raw=raw), TerminalError, "classifier_invalid_answer")
                   for raw in ([], [(0.5, 0.5), (0.5, 0.5)], [(1.5, 0.1)], [(float("nan"), 0.1)], [(0.5,)], "0.5"))]
        for nli, error, code in cases:
            with self.subTest(raw=nli.raw, error=nli.error), self.assertRaises(error) as caught:
                self.ask([(STRIKE, self.JOINT)], self.client(title_nli=nli), [[4, 3]])
            self.assertEqual(caught.exception.code, code)

    def test_the_environment_configures_the_onnx_scorer_and_refuses_invalid_settings(self):
        env = {"ALERTS_CLASSIFY_URL": self.url}
        model = {"ALERTS_CLASSIFY_TITLE_NLI_MODEL_PATH": "/nonexistent/model.onnx"}
        fakes = {name: SimpleNamespace() for name in ("onnxruntime", "numpy", "tokenizers")}
        weights = "ALERTS_CLASSIFY_TITLE_NLI_WEIGHTS"
        with patch.object(ONNXTitleNLIScorer, "__init__", lambda self, *a, **k: setattr(self, "args", (a, k))):
            client = HTTPClassifier.from_environment({**env, **model, "ALERTS_CLASSIFY_TITLE_NLI_TOKENIZER_PATH": " /t/tokenizer.json ",
                                                      "ALERTS_CLASSIFY_TITLE_NLI_LABELS": "contradiction, neutral, entailment",
                                                      weights: "-0.5, 0.25"})
            for value in ("1", "1,2,3", "a,b", "nan,1", "1e9,0"):
                with self.subTest(weights=value), self.assertRaises(TerminalError) as caught:
                    HTTPClassifier.from_environment({**env, **model, weights: value})
                self.assertEqual(caught.exception.code, "classifier_misconfigured")
                self.assertIn("w_lpC and w_lpE", caught.exception.message)
        self.assertEqual(client.title_nli.args, (("/nonexistent/model.onnx", "/t/tokenizer.json"),
                                                 {"labels": ["contradiction", "neutral", "entailment"]}))
        self.assertEqual(client.title_nli_weights, (-0.5, 0.25))
        invalid = [({name: "x"}, "needs ALERTS_CLASSIFY_TITLE_NLI_MODEL_PATH") for name in (
            "ALERTS_CLASSIFY_TITLE_NLI_TOKENIZER_PATH", "ALERTS_CLASSIFY_TITLE_NLI_LABELS", weights)]
        invalid += [(model, "/nonexistent/model.onnx is not a file")]
        for extra, reason in invalid:
            with self.subTest(extra=extra), patch.dict(sys.modules, fakes), self.assertRaises(TerminalError) as caught:
                HTTPClassifier.from_environment({**env, **extra})
            self.assertEqual(caught.exception.code, "classifier_misconfigured")
            self.assertIn(reason, caught.exception.message)
        # Enabled without the runtime installed fails clearly instead of scoring without the title terms.
        with patch.dict(sys.modules, {"onnxruntime": None}), self.assertRaises(TerminalError) as caught:
            HTTPClassifier.from_environment({**env, **model})
        self.assertIn("onnxruntime is not installed", caught.exception.message)


if __name__ == "__main__":
    unittest.main()
