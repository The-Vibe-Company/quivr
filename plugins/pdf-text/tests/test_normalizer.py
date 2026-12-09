"""Unit tests for pdf-text. Run from plugins/pdf-text: python3 -m unittest discover -s tests"""
import importlib.util
import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from pypdf import PdfReader, PdfWriter
from quivr_plugin.testing import expect_response, invoke_fixture

from pdf_text.normalizer import plugin

ROOT = Path(__file__).resolve().parent.parent
FIXTURES = ROOT / "fixtures"

_spec = importlib.util.spec_from_file_location("make_fixtures", ROOT / "scripts" / "make_fixtures.py")
make_fixtures = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(make_fixtures)


class Fixtures(unittest.TestCase):
    def test_committed_fixtures_match_the_generator(self):
        for relative, build in make_fixtures.FILES.items():
            self.assertEqual((ROOT / relative).read_bytes(), build(), f"{relative}: run python3 scripts/make_fixtures.py")


class Normalizer(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)

    def fixture(self, data: bytes, configuration=None) -> Path:
        (self.dir / "doc.pdf").write_bytes(data)
        fixture = {"input": {"path": "doc.pdf", "media_type": "application/pdf"}}
        if configuration is not None:
            fixture["configuration"] = configuration
        path = self.dir / "fixture.json"
        path.write_text(json.dumps(fixture))
        return path

    def invoke(self, data: bytes, configuration=None):
        return invoke_fixture(plugin, self.fixture(data, configuration))

    def test_sample_fixture_has_one_body_part_per_page_with_text(self):
        reply = invoke_fixture(plugin, FIXTURES / "sample.json")
        response = expect_response(reply)
        parts = response.manifest.parts
        self.assertEqual([(p.key, p.role) for p in parts], [("page-1", "body"), ("page-2", "body"), ("source", "source")])
        self.assertIn("observatory", parts[0].content.text)
        self.assertIn("heliotrope aurora", parts[1].content.text)
        self.assertNotIn("heliotrope", parts[0].content.text)
        self.assertEqual(parts[2].content.kind, "blob")
        self.assertEqual(parts[2].content.media_type, "application/pdf")
        self.assertEqual([w.code for w in response.warnings], ["empty_pages"])
        self.assertIn("3", response.warnings[0].message)

    def test_document_extension_counts_pages(self):
        response = expect_response(invoke_fixture(plugin, FIXTURES / "sample.json"))
        entry = response.extensions["pdf-text.document"]
        self.assertEqual(entry.schema_version, "1")
        self.assertEqual(entry.data, {"page_count": 3, "text_pages": 2})

    def test_common_metadata_uses_pdf_author_when_present(self):
        source = make_fixtures.build_pdf([["Metadata page"]])
        writer = PdfWriter(clone_from=PdfReader(io.BytesIO(source)))
        writer.add_metadata({"/Author": "Ada Example"})
        output = io.BytesIO()
        writer.write(output)

        response = expect_response(self.invoke(output.getvalue(), {"include_source": False}))
        entry = response.extensions["quivr.metadata"]
        self.assertEqual(entry.schema_version, "1")
        self.assertEqual(entry.data, {"source_type": "document", "author": ["Ada Example"]})

        # Normalization adds document metadata without relabeling its source.
        from quivr_plugin.testing import build_request
        from quivr_plugin.models import ExtensionEntry
        request = build_request(self.fixture(output.getvalue()))
        request.extensions = {"quivr.metadata": ExtensionEntry(schema_version="1", data={"source_type": "mail"})}
        reply = plugin.handle("POST", "/v0/contributions/normalizer", json.dumps(request.to_dict()).encode())
        self.assertEqual(expect_response(reply).extensions["quivr.metadata"].data["source_type"], "mail")

    def test_broken_pdf_info_is_advisory(self):
        class Page:
            def extract_text(self):
                return "Readable page"

        class Reader:
            pages = [Page()]

            @property
            def metadata(self):
                raise ValueError("malformed Info dictionary")

        with patch("pdf_text.normalizer._open", return_value=Reader()):
            response = expect_response(self.invoke(b"placeholder", {"include_source": False}))
        self.assertEqual(response.extensions["quivr.metadata"].data, {"source_type": "document"})
        self.assertEqual(response.manifest.parts[0].content.text, "Readable page")

    def test_source_part_references_the_input_blob(self):
        from quivr_plugin.testing import build_request
        request = build_request(FIXTURES / "sample.json")
        response = expect_response(invoke_fixture(plugin, FIXTURES / "sample.json"))
        self.assertEqual(response.manifest.parts[-1].content.blob_id, request.input.blob_id)

    def test_source_part_can_be_left_out(self):
        response = expect_response(invoke_fixture(plugin, FIXTURES / "sample.json", configuration={"include_source": False}))
        self.assertEqual([p.key for p in response.manifest.parts], ["page-1", "page-2"])

    def test_pages_beyond_the_limit_are_merged_into_the_last_part(self):
        data = make_fixtures.build_pdf([[f"Page number {i} text"] for i in range(1, 6)])
        response = expect_response(self.invoke(data, {"max_page_parts": 2, "include_source": False}))
        parts = response.manifest.parts
        self.assertEqual([p.key for p in parts], ["page-1", "page-2"])
        self.assertIn("Page number 5", parts[1].content.text)
        self.assertEqual([w.code for w in response.warnings], ["pages_merged"])

    def test_text_beyond_the_budget_is_dropped(self):
        data = make_fixtures.build_pdf([["A" * 80] * 20 for _ in range(3)])
        response = expect_response(self.invoke(data, {"max_text_bytes": 2000, "include_source": False}))
        total = sum(len(p.content.text.encode()) for p in response.manifest.parts)
        self.assertLessEqual(total, 2000)
        self.assertIn("text_truncated", [w.code for w in response.warnings])

    def test_a_pdf_without_text_keeps_only_its_source_with_a_warning(self):
        response = expect_response(self.invoke(make_fixtures.build_pdf([[], []])))
        self.assertEqual([p.key for p in response.manifest.parts], ["source"])
        self.assertEqual([w.code for w in response.warnings], ["empty_pages", "no_text"])

    def test_empty_page_warning_stays_bounded(self):
        data = make_fixtures.build_pdf([["Only text"]] + [[] for _ in range(600)])
        response = expect_response(self.invoke(data))
        self.assertEqual(len(response.warnings), 1)
        self.assertLessEqual(len(response.warnings[0].message), 1024)
        self.assertIn("600", response.warnings[0].message)

    def test_a_pdf_without_text_and_without_source_is_a_terminal_error(self):
        reply = self.invoke(make_fixtures.build_pdf([[]]), {"include_source": False})
        self.assertEqual(reply.status, 422)
        self.assertEqual(reply.body["code"], "no_text")
        self.assertFalse(reply.body["retryable"])

    def test_corrupt_pdf_is_a_terminal_error(self):
        for data in [b"%PDF-1.4\nthis is not a PDF body\n", b"not a pdf at all", make_fixtures.build_pdf([["cut"]])[:60]]:
            reply = self.invoke(data)
            self.assertEqual(reply.status, 422, data)
            self.assertEqual(reply.body["code"], "corrupt_pdf")
            self.assertFalse(reply.body["retryable"])

    @staticmethod
    def encrypted(text: str, user_password: str, algorithm: str) -> bytes:
        writer = PdfWriter(clone_from=PdfReader(io.BytesIO(make_fixtures.build_pdf([[text]]))))
        writer.encrypt(user_password=user_password, owner_password="owner", algorithm=algorithm)
        buffer = io.BytesIO()
        writer.write(buffer)
        return buffer.getvalue()

    def test_encrypted_pdf_is_a_terminal_error(self):
        for algorithm in ["RC4-128", "AES-128", "AES-256"]:
            reply = self.invoke(self.encrypted("Secret page", "not-empty", algorithm))
            self.assertEqual(reply.status, 422, algorithm)
            self.assertEqual(reply.body["code"], "encrypted_pdf", algorithm)

    def test_pdf_encrypted_with_an_empty_user_password_is_read(self):
        # Owner-password-only PDFs, often AES-encrypted, open without a password.
        for algorithm in ["RC4-128", "AES-128", "AES-256"]:
            response = expect_response(self.invoke(self.encrypted("Readable page", "", algorithm), {"include_source": False}))
            self.assertIn("Readable page", response.manifest.parts[0].content.text, algorithm)

    def test_text_is_valid_for_indexing(self):
        from pdf_text.normalizer import clean
        self.assertEqual(clean("a\x00b\ud800c  \n\n\n\nd "), "abc\n\nd")

    def test_invalid_configuration_is_rejected(self):
        for bad in [{"max_page_parts": 0}, {"max_input_bytes": 1023}, {"max_input_bytes": 104857601}]:
            reply = invoke_fixture(plugin, FIXTURES / "sample.json", configuration=bad)
            self.assertEqual(reply.status, 400, bad)
            self.assertEqual(reply.body["code"], "invalid_configuration", bad)

    def test_max_input_bytes_rejects_oversized_pdf_before_reading_or_parsing(self):
        data = make_fixtures.build_pdf([["A" * 80] * 30])
        self.assertGreater(len(data), 1024)
        with patch("pdf_text.normalizer._open") as mock_open, patch("quivr_plugin.server.read_input") as mock_read:
            reply = self.invoke(data, {"max_input_bytes": 1024})
        self.assertEqual(reply.status, 422)
        self.assertEqual(reply.body["code"], "pdf_too_large")
        self.assertFalse(reply.body["retryable"])
        mock_read.assert_not_called()
        mock_open.assert_not_called()

    def test_max_input_bytes_defensive_check_after_read(self):
        data = make_fixtures.build_pdf([["Small page"]])
        from quivr_plugin.testing import build_request
        request = build_request(self.fixture(data), configuration={"max_input_bytes": 1024})
        request.input.size_bytes = 500  # smaller than max_input_bytes, but read_input returns > 1024 bytes
        with patch("quivr_plugin.server.read_input", return_value=b"x" * 2048), patch("pdf_text.normalizer._open") as mock_open:
            reply = plugin.invoke(request)
        self.assertEqual(reply.status, 422)
        self.assertEqual(reply.body["code"], "pdf_too_large")
        self.assertFalse(reply.body["retryable"])
        mock_open.assert_not_called()

    def test_max_input_bytes_allows_pdf_at_exact_limit(self):
        data = make_fixtures.build_pdf([["Exact limit page"] * 25])
        self.assertGreaterEqual(len(data), 1024)
        response = expect_response(self.invoke(data, {"max_input_bytes": len(data), "include_source": False}))
        self.assertEqual([p.key for p in response.manifest.parts], ["page-1"])

    def test_early_stop_does_not_extract_pages_past_max_text_bytes(self):
        extracted: list[int] = []

        class CountingPage:
            def __init__(self, idx: int):
                self.idx = idx

            def extract_text(self):
                extracted.append(self.idx)
                return f"Page {self.idx}: " + ("x" * 600)

        class Reader:
            metadata = None
            pages = [CountingPage(i) for i in range(1, 101)]

        with patch("pdf_text.normalizer._open", return_value=Reader()):
            response = expect_response(self.invoke(b"placeholder", {"max_text_bytes": 1500, "include_source": False}))

        self.assertEqual(extracted, [1, 2, 3])
        self.assertEqual(response.extensions["pdf-text.document"].data, {"page_count": 100, "text_pages": 3})
        total = sum(len(p.content.text.encode("utf-8")) for p in response.manifest.parts)
        self.assertLessEqual(total, 1500)
        self.assertEqual([w.code for w in response.warnings], ["text_truncated"])
        self.assertIn("page 3", response.warnings[0].message)

    def test_early_stop_on_exact_budget_boundary(self):
        extracted: list[int] = []

        class ExactPage:
            def __init__(self, idx: int, text: str):
                self.idx = idx
                self.text = text

            def extract_text(self):
                extracted.append(self.idx)
                return self.text

        # Exact fit before trailing pages: stops without extracting page 2 or 3.
        class MultiReader:
            metadata = None
            pages = [ExactPage(1, "A" * 1024), ExactPage(2, "B" * 100), ExactPage(3, "C" * 100)]

        with patch("pdf_text.normalizer._open", return_value=MultiReader()):
            response = expect_response(self.invoke(b"placeholder", {"max_text_bytes": 1024, "include_source": False}))
        self.assertEqual(extracted, [1])
        self.assertEqual([w.code for w in response.warnings], ["text_truncated"])
        self.assertIn("page 2", response.warnings[0].message)

        # Exact fit on the final page: no truncation warning.
        extracted.clear()

        class SingleReader:
            metadata = None
            pages = [ExactPage(1, "A" * 1024)]

        with patch("pdf_text.normalizer._open", return_value=SingleReader()):
            response = expect_response(self.invoke(b"placeholder", {"max_text_bytes": 1024, "include_source": False}))
        self.assertEqual(extracted, [1])
        self.assertIsNone(response.warnings)

    def test_early_stop_with_page_merging_respects_budget(self):
        extracted: list[int] = []

        class CountingPage:
            def __init__(self, idx: int):
                self.idx = idx

            def extract_text(self):
                extracted.append(self.idx)
                return f"P{self.idx} " + ("z" * 400)

        class Reader:
            metadata = None
            pages = [CountingPage(i) for i in range(1, 51)]

        with patch("pdf_text.normalizer._open", return_value=Reader()):
            response = expect_response(
                self.invoke(b"placeholder", {"max_page_parts": 2, "max_text_bytes": 1200, "include_source": False})
            )
        self.assertEqual(extracted, [1, 2, 3])
        self.assertEqual([p.key for p in response.manifest.parts], ["page-1", "page-2"])
        total = sum(len(p.content.text.encode("utf-8")) for p in response.manifest.parts)
        self.assertLessEqual(total, 1200)
        self.assertEqual([w.code for w in response.warnings], ["pages_merged", "text_truncated"])

    def test_title_part_emitted_when_pdf_metadata_title_present(self):
        source = make_fixtures.build_pdf([["Body text on page one"]])
        writer = PdfWriter(clone_from=PdfReader(io.BytesIO(source)))
        writer.add_metadata({"/Title": "  Observatory\n  Annual  Report  ", "/Author": "Ada Example"})
        output = io.BytesIO()
        writer.write(output)

        response = expect_response(self.invoke(output.getvalue()))
        parts = response.manifest.parts
        self.assertEqual([(p.key, p.role) for p in parts], [("title", "title"), ("page-1", "body"), ("source", "source")])
        self.assertEqual(parts[0].content.text, "Observatory Annual Report")
        self.assertEqual(response.extensions["quivr.metadata"].data, {"source_type": "document", "author": ["Ada Example"]})

    def test_blank_or_whitespace_title_is_omitted(self):
        source = make_fixtures.build_pdf([["Page one"]])
        writer = PdfWriter(clone_from=PdfReader(io.BytesIO(source)))
        writer.add_metadata({"/Title": "   \n\t  "})
        output = io.BytesIO()
        writer.write(output)

        response = expect_response(self.invoke(output.getvalue(), {"include_source": False}))
        self.assertEqual([(p.key, p.role) for p in response.manifest.parts], [("page-1", "body")])

    def test_title_counts_toward_text_budget_and_part_limit(self):
        class Page:
            def __init__(self, idx: int):
                self.idx = idx

            def extract_text(self):
                return f"Page {self.idx}"

        class Meta:
            author = None
            title = "Long Title " + ("T" * 1000)

        class Reader:
            metadata = Meta()
            pages = [Page(i) for i in range(1, 70)]

        with patch("pdf_text.normalizer._open", return_value=Reader()):
            response = expect_response(self.invoke(b"placeholder", {"max_page_parts": 64, "max_text_bytes": 1024}))

        parts = response.manifest.parts
        # Title (1) + at most 63 body parts + source (1) = at most 65 total parts.
        self.assertLessEqual(len(parts), 65)
        text_parts = [p for p in parts if p.role in ("title", "body")]
        self.assertLessEqual(len(text_parts), 64)
        self.assertEqual(text_parts[0].role, "title")
        total_bytes = sum(len(p.content.text.encode("utf-8")) for p in text_parts)
        self.assertLessEqual(total_bytes, 1024)
        # Title is bounded so body text is not starved.
        self.assertGreater(len(text_parts), 1)

    def test_title_alone_keeps_pdf_searchable_when_pages_are_blank(self):
        source = make_fixtures.build_pdf([[], []])
        writer = PdfWriter(clone_from=PdfReader(io.BytesIO(source)))
        writer.add_metadata({"/Title": "Scanned Atlas"})
        output = io.BytesIO()
        writer.write(output)

        response = expect_response(self.invoke(output.getvalue(), {"include_source": False}))
        self.assertEqual([(p.key, p.role) for p in response.manifest.parts], [("title", "title")])
        self.assertEqual(response.manifest.parts[0].content.text, "Scanned Atlas")
        self.assertEqual([w.code for w in response.warnings], ["empty_pages"])

    def test_broken_title_field_does_not_lose_author_or_body(self):
        class Page:
            def extract_text(self):
                return "Readable page"

        class Meta:
            author = "Ada Example"

            @property
            def title(self):
                raise RuntimeError("corrupt title")

        class Reader:
            metadata = Meta()
            pages = [Page()]

        with patch("pdf_text.normalizer._open", return_value=Reader()):
            response = expect_response(self.invoke(b"placeholder", {"include_source": False}))
        self.assertEqual([(p.key, p.role) for p in response.manifest.parts], [("page-1", "body")])
        self.assertEqual(response.extensions["quivr.metadata"].data, {"source_type": "document", "author": ["Ada Example"]})

    def test_dehyphenation_soft_line_breaks_and_edge_cases(self):
        from pdf_text.normalizer import clean

        # Soft line-break hyphens that should rejoin.
        rejoin_cases = [
            ("examp-\nle", "example"),
            ("Observa-\ntory notes", "Observatory notes"),
            ("(observa-\ntory),", "(observatory),"),
            ("examp-\n  le", "example"),
            ("inter-\nnation-\nal", "international"),
            ("examp\u00ad\nle", "example"),
            ("ex\u00adample", "example"),
            ("examp\u2010\nle", "example"),
            ("résul-\ntat", "résultat"),
            ("über-\nraschend", "überraschend"),
            ("line one\nexamp-\nle two", "line one\nexample two"),
        ]
        for raw, expected in rejoin_cases:
            with self.subTest(raw=raw):
                self.assertEqual(clean(raw), expected)

        # Real hyphenated words, compounds, acronyms, numbers, dashes, and URLs must stay intact.
        preserve_cases = [
            "well-known fact",
            "state-of-the-art system",
            "state-of-\nthe-art",
            "up-to-\ndate",
            "well-\nknown-fact",
            "foo-\nbar--",
            "e-\nmail",
            "x-\nray",
            "t-\nshirt",
            "a-\nb",
            "API-\ndriven",
            "PDF-\nbased",
            "New-\nYork",
            "TCP-\nIP",
            "UTF-\n8",
            "COVID-\n19",
            "3-\ndimensional",
            "10-\n20",
            "foo -\nbar",
            "foo--\nbar",
            "foo-\n\nbar",
            "https://example.com/some-\npath/page",
            "https://example.com/very-\nlong-\npath",
            "www.example.org/foo-\nbar",
            "contact@sub-\ndomain.example",
            "my-\ndomain.com",
        ]
        for raw in preserve_cases:
            with self.subTest(raw=raw):
                self.assertEqual(clean(raw), raw)

        # URL preserved while later soft hyphen on the continuation line still rejoins.
        self.assertEqual(
            clean("https://example.com/my-\npath and observa-\ntory"),
            "https://example.com/my-\npath and observatory",
        )

    def test_dehyphenation_end_to_end_in_pdf(self):
        data = make_fixtures.build_pdf([
            ["The observa-", "tory logged a well-known", "https://example.org/sky-", "report today."],
        ])
        response = expect_response(self.invoke(data, {"include_source": False}))
        text = response.manifest.parts[0].content.text
        self.assertIn("observatory logged a well-known", text)
        self.assertIn("https://example.org/sky-\nreport today.", text)


if __name__ == "__main__":
    unittest.main()
