"""Keyword alerts decided through the plugin's subscription route, as the core calls it.

Run: python3 -m unittest discover -s tests
"""
import itertools
import logging
import os
import random
import threading
import re
import time
import unicodedata
import unittest
from collections import defaultdict
from pathlib import Path
from unittest.mock import patch

from quivr_plugin import record_field, system_one
from quivr_plugin.testing import expected_decisions, invoke_subscription_fixture

from alerts import keywords, rule, text
from alerts.http_classifier import HTTPClassifier
from alerts.jev import Jev
from alerts.keywords import Article, evaluate
from alerts.rule import plugin
from support import decide, decision, reply

FIXTURES = Path(__file__).resolve().parent.parent / "fixtures"
T = lambda text: {"term": text}  # noqa: E731


class Terms(unittest.TestCase):
    def test_case_accents_and_punctuation_are_ignored(self):
        for term in ["greve", "GRÈVE", "Grève", "airbus", "l'intersyndicale", "intersyndicale d'Airbus"]:
            with self.subTest(term=term):
                self.assertEqual(decision(T(term)), "match")

    def test_words_match_whole(self):
        # "bus" is inside "Airbus" and "salarié" inside "salariés": neither is the whole word.
        for term in ["bus", "salarié", "Tou"]:
            with self.subTest(term=term):
                self.assertEqual(decision(T(term)), "no_match")

    def test_a_phrase_matches_consecutive_words_in_order(self):
        self.assertEqual(decision(T("appelle à la grève")), "match")
        self.assertEqual(decision(T("grève appelle")), "no_match")
        self.assertEqual(decision(T("salariés grève")), "no_match")

    def test_ligatures_and_compatibility_forms_fold(self):
        parts = [{"key": "body", "role": "body", "text": "Une œuvre ﬁnancée par l'Œuvre des Pupilles"}]
        self.assertEqual(decision(T("oeuvre financee"), parts=parts), "match")

    def test_only_title_and_body_are_searched_by_default(self):
        self.assertEqual(decision(T("manifestation")), "no_match")
        self.assertEqual(decision(T("manifestation"), configuration={"text_roles": ["caption"]}), "match")

    def test_a_term_without_letters_or_digits_never_matches(self):
        self.assertEqual(decision(T("%")), "no_match")


# The folding and phrase scan as first written, kept as the reference the fast paths must reproduce exactly.
_LEGACY_WORD = re.compile(r"[^\W_]+")
_LEGACY_LIGATURES = str.maketrans({"œ": "oe", "Œ": "OE", "æ": "ae", "Æ": "AE", "ø": "o", "Ø": "O", "đ": "d", "Đ": "D", "ł": "l", "Ł": "L"})


def legacy_fold(value):
    decomposed = unicodedata.normalize("NFKD", value.translate(_LEGACY_LIGATURES))
    return "".join(c for c in decomposed if not unicodedata.combining(c)).casefold()


def legacy_words(value):
    return _LEGACY_WORD.findall(legacy_fold(value))


class LegacyWordIndex:
    def __init__(self, value):
        self.words = legacy_words(value)
        self.positions = defaultdict(list)
        for i, word in enumerate(self.words):
            self.positions[word].append(i)

    def contains(self, phrase):
        return bool(phrase) and any(self.words[start:start + len(phrase)] == phrase for start in self.positions.get(phrase[0], ()))


SAMPLES = [
    "", " ", "Airbus", "AIRBUS a320-NEO, l'usine_de Toulouse!", "tab\tnew\nline\r\x0b\x0c end", "a_b __c__ 42x 3.14",
    "\x00\x7f ~`!@#$%^&*()[]{}<>?/\\|", "Grève à l'usine d'Airbus : les salariés appellent à la grève",
    "Œuvre, cœur, Ærø, Łódź, Đakovo, ﬁnancée, ﬀ, ½, ²³, Ⅻ, ㎏, ｆｕｌｌ ｗｉｄｔｈ", "naïve façade crème brûlée NOËL",
    "e\u0301 e\u0300\u0323 a\u20dd n\u0303\u0303 \u0301lone", "Straße STRASSE ß ẞ ŉ ǰ İstanbul ı ﬅ",
    "الإضراب في مصنع إيرباص، يُضرِبُ العُمّال ٣٤٥", "罢工 工厂 東京都の工場でストライキ 서울 파업 ＡＢＣ１２３",
    "Ελληνικά ΣΟΦΟΣ σοφος ς Ὀδυσσεύς", "Привет, Ёлка! ё й", "עברית שָׁלוֹם", "हिन्दी हड़ताल", "ไทย นัดหยุดงาน",
    "emoji 👍🏽 family 👨‍👩‍👧 flag 🇫🇷 a\u200db", "\U0001d400\U0001d7d8 mathematical bold", "trailing combining\u0301",
]


class Folding(unittest.TestCase):
    """The ASCII fast path, the combining-mark table and the term cache change no folded word."""

    def test_fold_words_and_same_value_match_the_reference(self):
        cases = SAMPLES + [left + right for left, right in itertools.product(SAMPLES[:8], SAMPLES[8:])]
        # Folding works code point by code point; mixes of letters and stacked marks check it holds in context.
        marks = [chr(code) for code in range(0x300, 0x370)] + ["\u0591", "\u064b", "\u0651", "\u093c", "\u302a", "\u20dd", "\u0345"]
        letters = list("aeiouAEIOU ß'-_") + ["é", "İ", "ǰ", "Σ", "ﬁ", "œ", "가", "ᄀ", "Ꭰ", "ꭰ", "ع", "字", "①"]
        generator = random.Random(34276)
        ascii_characters = [chr(code) for code in range(128)]
        cases += ["".join(generator.choice(ascii_characters) for _ in range(generator.randint(0, 40))) for _ in range(2000)]
        cases += ["".join(generator.choice(marks if generator.random() < 0.4 else letters) for _ in range(generator.randint(1, 24)))
                  for _ in range(2000)]
        for value in cases:
            with self.subTest(value=value):
                self.assertEqual(text.fold(value), legacy_fold(value))
                self.assertEqual(text.words(value), legacy_words(value))
                self.assertEqual(text.phrase(value), tuple(legacy_words(value)))
                self.assertEqual(text.same_value(value), " ".join(legacy_fold(value).split()))
        # Every code point of the multilingual planes outside the surrogates, in blocks mixing scripts, marks and spaces.
        for start in range(0, 0x20000, 4096):
            value = "".join(chr(code) for code in range(start, start + 4096) if not 0xD800 <= code < 0xE000)
            with self.subTest(block=hex(start)):
                self.assertEqual(text.fold(value), legacy_fold(value))
                self.assertEqual(text.words(value), legacy_words(value))

    def test_phrase_scan_matches_the_reference(self):
        body = ("de la grève de la usine de la de la Ville. La grève de l'usine à la Ville de Paris. "
                "Le grève, la grève; DE LA GRÈVE de la de la de la fin")
        vocabulary = sorted(set(legacy_words(body))) + ["absent"]
        index, reference = text.WordIndex(body), LegacyWordIndex(body)
        phrases = [[]] + [[w] for w in vocabulary] + [list(p) for p in itertools.product(vocabulary, repeat=2)]
        found = legacy_words(body)
        phrases += [found[i:i + n] for n in (3, 4, 7) for i in range(len(found) - n + 1)]
        phrases += [found[:n] + ["absent"] for n in (1, 3)] + [found[-3:] + [found[0]], found + ["fin"], found]
        phrases += [["de", "la"] * 3, ["la", "de", "la", "de"], ["de", "la", "de", "la", "de", "la", "fin"]]
        for wanted in phrases:
            with self.subTest(phrase=wanted):
                expected = reference.contains(wanted)
                self.assertEqual(index.contains(wanted), expected)
                self.assertEqual(index.contains(tuple(wanted)), expected)

    def test_keyword_evaluation_before_after_benchmark(self):
        # A long article of common words and a batch of phrase alerts anchored on them, as one subscription sees it.
        filler = "de la le les des et à en du que un une pour sur dans par au est avec ce qui ".split()
        body = " ".join(filler[i % len(filler)] + (" Grève à l'usine" if i % 97 == 0 else "") for i in range(4000))
        record = {"parts": [{"key": "title", "role": "title", "text": "Grève chez un constructeur"},
                            {"key": "body", "role": "body", "text": body}]}
        terms = [f"de la {w}" for w in ("grève", "ville", "fin")] + ["à l'usine", "la le les", "et à en du que", "absent"]
        repetitions = 40

        started = time.perf_counter()
        for _ in range(repetitions):
            parts = [(part["key"], LegacyWordIndex(part["text"])) for part in record["parts"]]
            before = [[key for key, index in parts if index.contains(legacy_words(term))] for term in terms]
        legacy_seconds = time.perf_counter() - started
        started = time.perf_counter()
        for _ in range(repetitions):
            article = Article.prepare(record, {})
            after = [list(evaluate({"term": term}, article).terms.get(term, [])) for term in terms]
        current_seconds = time.perf_counter() - started
        self.assertEqual(after, before)
        # Report timings for local inspection only; wall-clock assertions flake on shared CI runners.
        print(f"\nkeyword phrases {len(terms)} terms x {repetitions} articles: before {legacy_seconds:.6f}s, after {current_seconds:.6f}s")


class EagerArticle:
    """The article as first written: every Part indexed and every field read on each use, kept as the reference."""

    def __init__(self, record, configuration):
        roles = set(configuration.get("text_roles") or keywords.DEFAULT_TEXT_ROLES)
        self.record = record
        self.parts = [(p["key"], text.WordIndex(p["text"])) for p in record.get("parts", []) if p["role"] in roles]
        self.fields = {**keywords.BUILT_IN_FIELDS, **configuration.get("fields", {})}

    def value(self, name):
        pointer = name if name.startswith("/") else self.fields.get(name)
        return None if pointer is None else record_field(self.record, pointer)


class CountingWordIndex(text.WordIndex):
    __slots__ = ()
    built = 0

    def __init__(self, value):
        type(self).built += 1
        super().__init__(value)


class FixedClassifier:
    """A described.Classifier scoring every description the same, without a network."""

    name = "Fixed"
    model = "fixed-1"

    def __init__(self, score=0.9):
        self.score = score
        self.calls = 0

    def judge(self, state, descriptions):
        self.calls += 1
        return {description: self.score for description in descriptions}


class LazyArticle(unittest.TestCase):
    """Word indexes are built only for keyword terms; field values are read once per article."""

    def setUp(self):
        CountingWordIndex.built = 0
        index = patch.object(keywords, "WordIndex", CountingWordIndex)
        index.start()
        self.addCleanup(index.stop)
        previous = rule.classifier
        self.judge = FixedClassifier()
        rule.classifier = lambda: self.judge
        self.addCleanup(setattr, rule, "classifier", previous)

    def test_a_described_only_batch_builds_no_word_index(self):
        evaluations = [({"kind": "described", "description": f"alert {i}"}, {}) for i in range(5)]
        evaluations.append(({"kind": "described", "description": "elsewhere", "sources": ["blogs"]}, {}))
        answer = reply(evaluations)
        self.assertEqual(answer.status, 200, answer.body)
        self.assertEqual([d["decision"] for d in answer.body["decisions"]], ["match"] * 5 + ["no_match"])
        self.assertEqual(self.judge.calls, 1)
        self.assertEqual(CountingWordIndex.built, 0)

    def test_not_ready_and_field_only_batches_build_no_word_index(self):
        answer = reply([({"kind": "described", "description": "strike", "meaning_check": "classifier"}, {}),
                        ({"kind": "keywords", "match": {"field": "source", "equals": "wire"}}, {})], enriched=False)
        self.assertEqual([d["decision"] for d in answer.body["decisions"]], ["not_ready", "match"])
        self.assertEqual(CountingWordIndex.built, 0)

    def test_keyword_terms_index_each_searched_part_once_per_batch(self):
        evaluations = [({"kind": "keywords", "match": T("grève")}, {}), ({"kind": "keywords", "match": T("Boeing")}, {}),
                       ({"kind": "keywords_or_meaning", "match": T("Airbus"), "description": "strike", "meaning_check": "classifier"}, {}),
                       ({"kind": "described", "description": "strike", "meaning_check": "classifier"}, {})]
        answer = reply(evaluations)
        self.assertEqual([d["decision"] for d in answer.body["decisions"]], ["match", "no_match", "match", "match"])
        # Title and body are searched; the caption is not.
        self.assertEqual(CountingWordIndex.built, 2)

    def test_keywords_and_meaning_evidence_is_unchanged(self):
        answer = reply([({"kind": "keywords_and_meaning", "match": T("grève"), "description": "strike", "meaning_check": "classifier"}, {})])
        evidence = answer.body["decisions"][0]["evidence"]
        self.assertEqual(evidence["part_keys"], ["title", "body"])
        self.assertEqual(evidence["details"]["keywords"]["terms"], [{"term": "grève", "part_keys": ["title", "body"]}])

    def test_keys_never_build_an_index(self):
        article = Article.prepare({"parts": [{"key": "t", "role": "title", "text": "a"}, {"key": "c", "role": "caption", "text": "b"},
                                             {"key": "b", "role": "body", "text": "c"}]}, {})
        self.assertEqual(article.keys, ["t", "b"])
        self.assertFalse(article.indexed)
        self.assertIs(article.parts, article.parts)
        self.assertTrue(article.indexed)
        self.assertEqual([key for key, _ in article.parts], article.keys)

    def test_outcomes_match_the_eager_reference(self):
        record = {"parts": [{"key": "title", "role": "title", "text": "Airbus : grève à Toulouse"},
                            {"key": "body", "role": "body", "text": "L'intersyndicale appelle à la grève. Économie, social."},
                            {"key": "caption", "role": "caption", "text": "Photo de sport"}],
                  "source": {"namespace": "wire"}, "provenance": {"producer": "newsdesk", "origin": "client"},
                  "extensions": {"example.news": {"data": {"author": "Jane Doé", "categories": ["Économie", "Social"], "pages": 3}}}}
        mapping = {"fields": {"author": "/extensions/example.news/data/author", "category": "/extensions/example.news/data/categories"}}
        leaves = [T("grève"), T("Airbus"), T("sport"), T("à la grève"), T("absent"), {"field": "source", "equals": "WIRE"},
                  {"field": "category", "equals": "economie"}, {"field": "author", "equals": "jane doe"},
                  {"field": "/extensions/example.news/data/pages", "equals": 3}, {"field": "unmapped", "equals": "x"}]
        trees = list(leaves) + [{"not": leaf} for leaf in leaves]
        trees += [{group: list(pair)} for group in ("all", "any") for pair in itertools.combinations(leaves, 2)]
        trees += [{"all": [T("grève"), {"any": [{"field": "category", "equals": "sport"}, {"not": T("sport")}]}]}]
        # The unmapped field logs a warning on every use, eager or lazy; silence it here.
        logging.disable(logging.WARNING)
        self.addCleanup(logging.disable, logging.NOTSET)
        for configuration in ({}, mapping, {**mapping, "text_roles": ["caption", "body"]}):
            for tree in trees:
                with self.subTest(configuration=configuration, tree=tree):
                    self.assertEqual(evaluate(tree, Article.prepare(record, configuration)), evaluate(tree, EagerArticle(record, configuration)))

    def test_field_values_are_read_once_per_pointer(self):
        record = {"source": {"namespace": "wire"}, "parts": []}
        tree = {"any": [{"field": "source", "equals": value} for value in ("a", "b", "c", "wire")]
                + [{"field": "/source/namespace", "equals": "d"}]}
        article = Article.prepare(record, {})
        with patch.object(keywords, "record_field", wraps=record_field) as reads:
            for _ in range(3):
                self.assertTrue(evaluate(tree, article).satisfied)
        self.assertEqual(reads.call_count, 1)

    def test_an_unmapped_field_is_logged_on_every_use(self):
        article = Article.prepare({"parts": []}, {})
        with self.assertLogs("alerts.keywords", "WARNING") as logs:
            for _ in range(3):
                self.assertIsNone(article.value("author"))
        self.assertEqual(len(logs.records), 3)


class JevClient(unittest.TestCase):
    """The default classifier reuses one Jev client until its environment changes."""

    def setUp(self):
        saved = (rule._http_classifier_config, rule._http_classifier, rule._jev_config, rule._jev)
        self.addCleanup(self.restore, saved)

    @staticmethod
    def restore(saved):
        rule._http_classifier_config, rule._http_classifier, rule._jev_config, rule._jev = saved

    @staticmethod
    def configured(**env):
        return patch.dict(os.environ, {"TYPESAFE_API_KEY": "", "TYPESAFE_API_URL": "", "ALERTS_CLASSIFY_URL": "", **env})

    def test_one_client_per_environment(self):
        with self.configured(TYPESAFE_API_KEY="first"):
            client = rule.default_classifier()
            self.assertIsInstance(client, Jev)
            self.assertIs(rule.default_classifier(), client)
        with self.configured(TYPESAFE_API_KEY="second"):
            second = rule.default_classifier()
            self.assertIsNot(second, client)
            self.assertEqual(second._client.key, "second")
        with self.configured(TYPESAFE_API_KEY="second", TYPESAFE_API_URL="http://127.0.0.1:9/v1/systemone"):
            moved = rule.default_classifier()
            self.assertIsNot(moved, second)
            self.assertEqual(moved._client.url.port, 9)
        with self.configured():
            self.assertIsNone(rule.default_classifier())
        with patch.dict(os.environ, {"TYPESAFE_API_KEY": "first"}):
            os.environ.pop("TYPESAFE_API_URL", None)
            os.environ.pop("ALERTS_CLASSIFY_URL", None)
            self.assertEqual(rule.default_classifier()._client.url.geturl(), system_one.URL)
        with self.configured(TYPESAFE_API_KEY="first", ALERTS_CLASSIFY_URL="http://127.0.0.1:9/v1/classify"):
            self.assertIsInstance(rule.default_classifier(), HTTPClassifier)

    def test_concurrent_requests_share_one_client(self):
        with self.configured(TYPESAFE_API_KEY="shared"):
            barrier = threading.Barrier(16)
            seen = []

            def resolve():
                barrier.wait()
                seen.append(rule.default_classifier())

            threads = [threading.Thread(target=resolve) for _ in range(16)]
            for thread in threads:
                thread.start()
            for thread in threads:
                thread.join()
        self.assertEqual(len(seen), 16)
        self.assertEqual({id(client) for client in seen}, {id(seen[0])})

    def test_lazy_article_and_pooled_client_before_after_benchmark(self):
        # A long article, a meaning-only batch and a filter-heavy keyword batch, as one subscription sees them.
        body = " ".join("Grève à l'usine d'Airbus, les salariés appellent à la grève jeudi." for _ in range(400))
        record = {"parts": [{"key": "title", "role": "title", "text": "Grève chez un constructeur"},
                            {"key": "body", "role": "body", "text": body}],
                  "source": {"namespace": "wire"}, "provenance": {"producer": "newsdesk", "origin": "client"}}
        filters = {"any": [{"field": name, "equals": f"v{i}"} for i in range(8) for name in ("source", "producer", "origin")]}
        repetitions = 60

        with self.configured(TYPESAFE_API_KEY="bench"):
            started = time.perf_counter()
            for _ in range(repetitions):
                eager = EagerArticle(record, {})
                before = (evaluate(filters, eager), [Jev.from_environment() for _ in range(4)][-1]._client.key)
            legacy_seconds = time.perf_counter() - started
            started = time.perf_counter()
            for _ in range(repetitions):
                article = Article.prepare(record, {})
                after = (evaluate(filters, article), [rule.default_classifier() for _ in range(4)][-1]._client.key)
            current_seconds = time.perf_counter() - started
        self.assertEqual(after, before)
        self.assertFalse(article.indexed)
        # Report timings for local inspection only; wall-clock assertions flake on shared CI runners.
        print(f"\nmeaning-only article + {len(filters['any'])} field filters x {repetitions} articles: "
              f"before {legacy_seconds:.6f}s, after {current_seconds:.6f}s ({legacy_seconds / max(current_seconds, 1e-9):.1f}x)")


class Groups(unittest.TestCase):
    def test_all_any_not(self):
        cases = [
            ({"all": [T("Airbus"), T("grève")]}, "match"),
            ({"all": [T("Airbus"), T("Boeing")]}, "no_match"),
            ({"any": [T("Boeing"), T("grève")]}, "match"),
            ({"any": [T("Boeing"), T("Embraer")]}, "no_match"),
            ({"all": [T("Airbus"), {"not": T("sport")}]}, "match"),
            # "sport" appears only in the caption, which is not searched.
            ({"all": [T("Airbus"), {"not": T("syndicats")}]}, "no_match"),
            ({"not": T("Boeing")}, "match"),
            ({"all": [T("Airbus"), {"any": [T("strike"), T("grève")]}, {"not": T("sport")}]}, "match"),
        ]
        for match, want in cases:
            with self.subTest(match=match):
                self.assertEqual(decision(match), want)


class Fields(unittest.TestCase):
    EXTENSIONS = {"extensions": {"example.news": {"schema_version": "1", "data": {"author": "Jane Doé", "categories": ["Économie", "Social"]}}}}
    MAPPING = {"fields": {"author": "/extensions/example.news/data/author", "category": "/extensions/example.news/data/categories"}}

    def ask(self, match, **kwargs):
        return decision(match, record=self.EXTENSIONS, configuration=self.MAPPING, **kwargs)

    def test_built_in_fields_read_protocol_metadata(self):
        self.assertEqual(decision({"field": "source", "equals": "wire"}), "match")
        self.assertEqual(decision({"field": "source", "equals": "blogs"}), "no_match")
        self.assertEqual(decision({"field": "producer", "equals": "NEWSDESK"}), "match")
        connector = {"provenance": {"origin": "connector", "producer": "ci-1", "connector": {"instance_id": "ci-1", "kind": "rss"}}}
        self.assertEqual(decision({"field": "connector", "equals": "ci-1"}, record=connector), "match")
        self.assertEqual(decision({"field": "connector_kind", "equals": "rss"}, record=connector), "match")
        self.assertEqual(decision({"field": "connector", "equals": "ci-1"}), "no_match")

    def test_mapped_fields_compare_without_case_or_accents(self):
        self.assertEqual(self.ask({"field": "author", "equals": "jane doe"}), "match")
        self.assertEqual(self.ask({"field": "author", "equals": "Jane"}), "no_match")

    def test_a_list_field_matches_when_one_element_does(self):
        self.assertEqual(self.ask({"field": "category", "equals": "economie"}), "match")
        self.assertEqual(self.ask({"field": "category", "equals": "sport"}), "no_match")

    def test_an_unmapped_field_has_no_value(self):
        self.assertEqual(decision({"field": "author", "equals": "Jane Doé"}, record=self.EXTENSIONS), "no_match")

    def test_a_pointer_reads_metadata_without_a_mapping(self):
        self.assertEqual(decision({"field": "/extensions/example.news/data/author", "equals": "jane doe"}, record=self.EXTENSIONS), "match")

    def test_non_string_values_compare_as_json(self):
        record = {"extensions": {"example.news": {"schema_version": "1", "data": {"pages": 3, "breaking": True}}}}
        self.assertEqual(decision({"field": "/extensions/example.news/data/pages", "equals": 3}, record=record), "match")
        self.assertEqual(decision({"field": "/extensions/example.news/data/breaking", "equals": True}, record=record), "match")
        self.assertEqual(decision({"field": "/extensions/example.news/data/breaking", "equals": "yes"}, record=record), "no_match")

    def test_a_filter_combines_with_terms(self):
        self.assertEqual(self.ask({"all": [T("grève"), {"field": "author", "equals": "Jane Doe"}]}), "match")
        self.assertEqual(self.ask({"all": [T("grève"), {"not": {"field": "category", "equals": "social"}}]}), "no_match")


class Evidence(unittest.TestCase):
    def test_a_match_names_the_terms_and_the_parts_where_they_matched(self):
        answer = decide({"all": [T("Airbus"), {"any": [T("strike"), T("syndicats")]}, {"not": T("sport")}]})
        evidence = answer["evidence"]
        self.assertEqual(evidence["explanation"], 'Matched "Airbus" in title, body; "syndicats" in body.')
        self.assertEqual(evidence["part_keys"], ["title", "body"])
        self.assertEqual(evidence["details"], {"kind": "keywords", "terms": [
            {"term": "Airbus", "part_keys": ["title", "body"]}, {"term": "syndicats", "part_keys": ["body"]}], "fields": []})

    def test_a_filter_match_names_the_field_and_its_value(self):
        evidence = decide({"field": "source", "equals": "WIRE"})["evidence"]
        self.assertEqual(evidence["explanation"], 'Matched source "wire".')
        self.assertEqual(evidence["details"]["fields"], [{"field": "source", "value": "wire"}])
        self.assertNotIn("part_keys", evidence)

    def test_a_query_matched_only_by_exclusions_says_so(self):
        evidence = decide({"not": T("Boeing")})["evidence"]
        self.assertEqual(evidence["explanation"], "Matched: none of the excluded terms appear.")

    def test_evidence_stays_within_the_protocol_bounds(self):
        # 200 Parts with long keys and 64 matching phrases would overflow the details bound unless trimmed.
        parts = [{"key": f"part-{i:03d}-" + "k" * 100, "role": "body", "text": " ".join(f"mot{j}" for j in range(64))} for i in range(200)]
        answer = decide({"any": [T(f"mot{j}") for j in range(64)]}, parts=parts)
        self.assertEqual(answer["decision"], "match")
        self.assertLessEqual(len(answer["evidence"]["part_keys"]), 100)
        self.assertLessEqual(len(answer["evidence"]["explanation"]), 4096)


class Enrichment(unittest.TestCase):
    def test_wait_for_enrichment_answers_not_ready_until_enriched(self):
        self.assertEqual(decision(T("grève"), subscription={"wait_for_enrichment": True}, enriched=False), "not_ready")
        self.assertEqual(decision(T("grève"), subscription={"wait_for_enrichment": True}, enriched=True), "match")

    def test_keyword_alerts_do_not_wait_by_default(self):
        self.assertEqual(decision(T("grève"), enriched=False), "match")


class Batches(unittest.TestCase):
    def test_every_evaluation_of_a_batch_gets_its_own_decision(self):
        answer = reply([({"kind": "keywords", "match": T("grève")}, {}), ({"kind": "keywords", "match": T("Boeing")}, {}),
                        ({"kind": "keywords", "match": T("grève")}, {"wait_for_enrichment": True})], enriched=False)
        self.assertEqual([(d["id"], d["decision"]) for d in answer.body["decisions"]], [("e1", "match"), ("e2", "no_match"), ("e3", "not_ready")])


class Schema(unittest.TestCase):
    """The core validates saved searches against the declared schema; the plugin refuses the same values."""

    def refused(self, expression, configuration=None):
        answer = reply([(expression, configuration or {})])
        return answer.status, answer.body.get("code")

    def test_malformed_queries_are_refused(self):
        deep = T("x")
        for _ in range(7):
            deep = {"not": deep}
        for expression in [
            {"kind": "keywords"},
            {"kind": "described", "text": "a plain-language description"},
            {"kind": "keywords", "match": {"term": "  "}},
            {"kind": "keywords", "match": {"all": []}},
            {"kind": "keywords", "match": {"term": "a", "all": [T("b")]}},
            {"kind": "keywords", "match": {"field": "Author", "equals": "x"}},
            {"kind": "keywords", "match": {"field": "/record_id", "equals": "x"}},
            {"kind": "keywords", "match": deep},
        ]:
            with self.subTest(expression=expression):
                self.assertEqual(self.refused(expression), (400, "invalid_expression"))

    def test_six_nested_groups_are_accepted(self):
        deep = T("Boeing")
        for _ in range(6):
            deep = {"not": deep}
        self.assertEqual(decision(deep), "no_match")

    def test_unknown_subscription_settings_are_refused(self):
        self.assertEqual(self.refused({"kind": "keywords", "match": T("a")}, {"wait_for_enrichment": "yes"}), (400, "invalid_subscription_configuration"))


class Fixture(unittest.TestCase):
    def test_sample_fixture_gives_its_expected_decisions(self):
        path = FIXTURES / "sample.json"
        response = invoke_subscription_fixture(plugin, path)
        self.assertEqual({d.id: d.decision for d in response.decisions}, expected_decisions(path))


if __name__ == "__main__":
    unittest.main()
