"""The alerts plugin: decides every evaluation of a batch for one article.

Quivr sends one Record Version (its text Parts and metadata) with a batch of
distinct evaluations, each a saved search's expression and a Subscription's
configuration, and expects one decision per evaluation. The expression's
``kind`` combines keyword and meaning checks. Meaning uses local vectors or
one batched classifier call (Jev, or an open ``/v1/classify`` endpoint), selected by ``meaning_check``.
"""
from __future__ import annotations

import os
from pathlib import Path
from threading import Lock
from typing import Callable

from quivr_plugin import Decision, Evaluation, Plugin, SubscriptionInvocation, TerminalError, match, no_match, not_ready

from . import described, evidence, vectors
from .http_classifier import HTTPClassifier
from .jev import Jev
from .keywords import Article, Outcome, evaluate as evaluate_tree

MANIFEST = Path(__file__).resolve().parent.parent / "quivr-plugin.yaml"

plugin = Plugin(MANIFEST)

# Whether a kind waits for enrichment when the Subscription does not say.
WAITS_BY_DEFAULT = {"keywords": False, "described": True, "meaning": True, "keywords_or_meaning": True, "keywords_and_meaning": True}

# Meaning checks that send text to a classifier; "classifier" is the vendor-neutral name of "jev".
CLASSIFIER_CHECKS = ("jev", "classifier")

_http_classifier_lock = Lock()
_http_classifier_config: dict[str, str] = {}
_http_classifier: HTTPClassifier | None = None
# Environment variables Jev.from_environment reads.
JEV_ENVIRONMENT = ("TYPESAFE_API_KEY", "TYPESAFE_API_URL")
# The Jev client is reused across requests until its environment changes: it is
# stateless between calls (its connections live in the shared System One pool,
# closed at exit) and safe to share between threads.
_jev_config: dict[str, str] | None = None
_jev: Jev | None = None


def default_classifier() -> described.Classifier | None:
    """The open /v1/classify backend when ALERTS_CLASSIFY_URL is set, else Jev when TYPESAFE_API_KEY is set, else None."""
    global _http_classifier_config, _http_classifier, _jev_config, _jev
    with _http_classifier_lock:
        environment = os.environ.copy()
        config = {name: value for name, value in environment.items()
                  if name.startswith("ALERTS_CLASSIFY_") or name in ("SSL_CERT_FILE", "SSL_CERT_DIR")}
        if config != _http_classifier_config:
            _http_classifier = HTTPClassifier.from_environment(config)
            _http_classifier_config = config
        if _http_classifier is not None:
            return _http_classifier
        jev_config = {name: environment[name] for name in JEV_ENVIRONMENT if name in environment}
        if jev_config != _jev_config:
            _jev = Jev.from_environment(jev_config)
            _jev_config = jev_config
        return _jev


# The classifier of described alerts. Another classifier (described.Classifier) can be installed here.
classifier: Callable[[], described.Classifier | None] = default_classifier


def decide_keywords(article: Article, evaluation: Evaluation, outcome: Outcome | None = None) -> Decision:
    if outcome is None:
        outcome = evaluate_tree(evaluation.expression["match"], article)
    if not outcome.satisfied:
        return no_match(evaluation)
    keys = evidence.part_keys(outcome, article.keys)
    details = evidence.details(outcome)
    if evaluation.expression["kind"] != "keywords":
        details.update(kind=evaluation.expression["kind"], meaning_check=evaluation.expression.get("meaning_check", "jev"),
                       matched_by="keywords")
    return match(evaluation, evidence.explanation(outcome), part_keys=keys or None, details=details)


def with_keywords(decision: Decision, article: Article, evaluation: Evaluation, outcome: Outcome | None) -> Decision:
    if decision.decision != "match" or evaluation.expression["kind"] in ("described", "meaning"):
        return decision
    meaning = decision.evidence
    details = {**meaning.details, "kind": evaluation.expression["kind"],
               "meaning_check": evaluation.expression.get("meaning_check", "jev")}
    explanation = meaning.explanation
    keys = meaning.part_keys or []
    if evaluation.expression["kind"] == "keywords_and_meaning" and outcome is not None:
        details["keywords"] = evidence.details(outcome)
        explanation = (explanation + " " + evidence.explanation(outcome))[:evidence.MAX_EXPLANATION]
        supported = set(keys) | set(evidence.part_keys(outcome, article.keys))
        keys = [part["key"] for part in article.record["parts"] if part["key"] in supported][:evidence.MAX_PART_KEYS]
    return match(evaluation, explanation, part_keys=keys or None, details=details)


def decide_described(record: dict, configuration: dict, evaluations: list[Evaluation],
                     prepared: vectors.PreparedVectors | None = None) -> list[Decision]:
    judge = classifier()
    if judge is None:
        raise TerminalError("described_unavailable", "Classifier meaning checks need ALERTS_CLASSIFY_URL or TYPESAFE_API_KEY on the alerts plugin; "
                            "use meaning_check: vectors for a local decision")
    return described.decide(evaluations, record, configuration, judge, prepared)


@plugin.subscription
def evaluate(invocation: SubscriptionInvocation) -> list[Decision]:
    record = invocation.record.to_dict()
    article = Article.prepare(record, invocation.configuration)
    decisions: dict[str, Decision] = {}
    ready_described = []
    keyword_outcomes = {}
    prepared_vectors: vectors.PreparedVectors | None = None
    for evaluation in invocation.evaluations:
        kind = evaluation.expression.get("kind")
        if kind not in WAITS_BY_DEFAULT:
            # The expression schema admits only the implemented kinds.
            raise TerminalError("unsupported_kind", f"evaluation {evaluation.id} has the unsupported kind {kind!r}")
        backend = evaluation.expression.get("meaning_check", "jev" if kind == "described" else None)
        if kind != "keywords" and (backend not in (*CLASSIFIER_CHECKS, "vectors") or kind == "meaning" and backend != "vectors"):
            raise TerminalError("unsupported_meaning_check", f"evaluation {evaluation.id} has unsupported meaning_check {backend!r}")
        outside = described.outside_sources(evaluation, record) if kind != "keywords" else None
        outcome = evaluate_tree(evaluation.expression["match"], article) if kind in ("keywords_or_meaning", "keywords_and_meaning") else None
        keyword_outcomes[evaluation.id] = outcome
        if outside is not None:
            # Decided before enrichment and before the classifier: the source alone rules it out.
            decisions[evaluation.id] = no_match(evaluation, f'The article\'s source "{outside}" is not one of the alert\'s sources.')
        elif kind == "keywords_or_meaning" and outcome.satisfied:
            decisions[evaluation.id] = decide_keywords(article, evaluation, outcome)
        elif kind == "keywords_and_meaning" and not outcome.satisfied:
            decisions[evaluation.id] = no_match(evaluation, "The keyword query is not satisfied.")
        elif evaluation.configuration.get("wait_for_enrichment", WAITS_BY_DEFAULT[kind]) and not invocation.enriched:
            decisions[evaluation.id] = not_ready(evaluation, "Waiting for the article to be enriched.")
        elif kind == "keywords":
            decisions[evaluation.id] = decide_keywords(article, evaluation)
        elif backend == "vectors":
            if prepared_vectors is None:
                prepared_vectors = vectors.prepare(record)
            decisions[evaluation.id] = with_keywords(
                vectors.decide(record, evaluation, invocation.configuration, prepared=prepared_vectors),
                article, evaluation, outcome,
            )
        else:
            ready_described.append(evaluation)
    if ready_described:
        for evaluation, decision in zip(ready_described, decide_described(record, invocation.configuration, ready_described, prepared_vectors)):
            decisions[decision.id] = with_keywords(decision, article, evaluation, keyword_outcomes[evaluation.id])
    ordered = [decisions[evaluation.id] for evaluation in invocation.evaluations]
    invocation.logger.info("evaluated", extra={"evaluations": len(ordered), "described": len(ready_described),
                                               "matches": sum(d.decision == "match" for d in ordered)})
    return ordered
