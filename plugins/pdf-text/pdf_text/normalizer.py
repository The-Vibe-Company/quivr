"""The PDF → text normalizer: optional ``title`` Part plus one ``body`` Part per page that has text.

Conventions (see README.md):

* Part ``title`` (role ``title``) holds the PDF Info title when present.
* Part ``page-<n>`` (role ``body``) holds the extracted text of page n, 1-based.
  Quivr indexes ``title`` and ``body`` text Parts, so every page is searchable.
* Part ``source`` (role ``source``) references the input PDF itself, unless
  ``include_source`` is false. The Record Version also keeps the input in
  ``provenance.source_blob_ids``.
* Inputs larger than ``max_input_bytes`` fail before parsing with ``pdf_too_large``.
* Page extraction stops as soon as ``max_text_bytes`` is reached.
* Pages without extractable text (blank or scanned) are skipped and reported in
  one ``empty_pages`` warning. Encrypted and unreadable PDFs are terminal errors.
* The Version extension ``pdf-text.document`` (schema version 1) records the
  page count and the number of extracted pages with text.
"""
from __future__ import annotations

import io
import logging
import re
from pathlib import Path

from pypdf import PdfReader
from pypdf.errors import FileNotDecryptedError

from quivr_plugin import (
    BlobContent,
    ExtensionEntry,
    Invocation,
    ManifestContent,
    NormalizerResponse,
    Part,
    Plugin,
    ResponseWarning,
    TerminalError,
    TextContent,
)

MANIFEST = Path(__file__).resolve().parent.parent / "quivr-plugin.yaml"
# Quivr's built-in indexing reads at most 64 text Parts, 256 KiB of text and 256
# segments of about 384 tokens per Version. 128 KiB of text keeps ordinary prose
# well under the segment limit; densely tokenized text may need a lower budget.
DEFAULT_MAX_INPUT_BYTES = 32 * 1024 * 1024
DEFAULT_MAX_PAGE_PARTS = 64
DEFAULT_MAX_TEXT_BYTES = 128 * 1024
MAX_WARNING_CHARS = 1024
MAX_AUTHOR_CHARS = 200
MAX_TITLE_CHARS = 500
MAX_TITLE_BYTES = 1024
# The extension namespace this plugin declares in quivr-plugin.yaml.
DOCUMENT = "pdf-text.document"

# pypdf reports recoverable oddities of real-world files as log warnings; keep them out of the plugin log.
logging.getLogger("pypdf").setLevel(logging.ERROR)

plugin = Plugin(MANIFEST)

_SURROGATES = re.compile("[\ud800-\udfff]")
_BLANK_LINES = re.compile(r"\n{3,}")
_INLINE_SPACE = re.compile(r"\s+")
_LEADING_PUNCT = "([{\"'«“‘"
_TRAILING_PUNCT = ".,;:!?)]}\"'»”’"


def _is_url_like(token: str) -> bool:
    lower = token.lower()
    return "://" in lower or "/" in token or "@" in token or lower.startswith("www.")


def _dehyphenate_lines(lines: list[str]) -> list[str]:
    """Rejoin soft line-break hyphens without mangling real hyphenated words or URLs."""
    if not lines:
        return lines
    out = [lines[0]]
    in_url = False
    for nxt in lines[1:]:
        cur = out[-1]
        if not cur or not nxt:
            out.append(nxt)
            in_url = False
            continue
        last = cur[-1]
        if last not in ("-", "\u2010", "\u00ad"):
            out.append(nxt)
            in_url = False
            continue
        nxt_stripped = nxt.lstrip(" \t")
        if not nxt_stripped:
            out.append(nxt)
            in_url = False
            continue
        if last == "\u00ad":
            if len(cur) >= 2 and cur[-2].isalpha() and nxt_stripped[0].isalpha():
                out[-1] = cur[:-1] + nxt_stripped
                in_url = False
                continue
            out.append(nxt)
            in_url = False
            continue
        left_parts = cur.rsplit(None, 1)
        left_tok = left_parts[-1]
        single_token_line = len(left_parts) == 1
        right_tok = nxt_stripped.split(None, 1)[0]
        if (in_url and single_token_line) or _is_url_like(left_tok) or _is_url_like(right_tok):
            out.append(nxt)
            in_url = True
            continue
        left_body = left_tok[:-1]
        left_core = left_body.lstrip(_LEADING_PUNCT)
        right_body = (
            right_tok[:-1]
            if right_tok == nxt_stripped and len(right_tok) > 1 and right_tok[-1] in ("-", "\u2010")
            else right_tok
        )
        right_core = right_body.rstrip(_TRAILING_PUNCT)
        if (
            left_body
            and left_body[-1].isalpha()
            and right_tok[0].isalpha()
            and right_tok[0].islower()
            and len(left_core) >= 2
            and len(right_core) >= 2
            and left_core.isalpha()
            and not left_core.isupper()
            and right_core.isalpha()
            and right_core.islower()
        ):
            out[-1] = cur[:-1] + nxt_stripped
            in_url = False
        else:
            out.append(nxt)
            in_url = False
    return out


def clean(text: str) -> str:
    """Text Quivr can index: no NUL, valid UTF-8, trimmed lines, soft line-break hyphens rejoined, at most one blank line in a row."""
    text = _SURROGATES.sub("", text.replace("\x00", ""))
    lines: list[str] = []
    for raw in text.replace("\r\n", "\n").replace("\r", "\n").split("\n"):
        line = raw.rstrip()
        if "\u00ad" in line:
            trailing_shy = line.endswith("\u00ad")
            line = line.replace("\u00ad", "") + ("\u00ad" if trailing_shy else "")
        lines.append(line)
    text = "\n".join(_dehyphenate_lines(lines)).replace("\u00ad", "")
    return _BLANK_LINES.sub("\n\n", text).strip()


def _page_list(numbers: list[int]) -> str:
    """Page numbers as short ranges, e.g. "3, 5-9"."""
    ranges: list[str] = []
    start = prev = numbers[0]
    for n in numbers[1:] + [None]:
        if n is not None and n == prev + 1:
            prev = n
            continue
        ranges.append(str(start) if start == prev else f"{start}-{prev}")
        if n is not None:
            start = prev = n
    return ", ".join(ranges)


def _bounded(message: str) -> str:
    return message if len(message) <= MAX_WARNING_CHARS else message[: MAX_WARNING_CHARS - 1] + "…"


def _open(data: bytes) -> PdfReader:
    try:
        reader = PdfReader(io.BytesIO(data))
        if reader.is_encrypted:
            try:
                opened = reader.decrypt("")
            except Exception as exc:  # unsupported algorithm or a broken encryption dictionary
                raise TerminalError("encrypted_pdf", f"the PDF is encrypted and cannot be opened: {exc}") from exc
            if not opened:
                raise TerminalError("encrypted_pdf", "the PDF is encrypted with a password")
        len(reader.pages)  # reads the page tree: a broken one fails here
        return reader
    except TerminalError:
        raise
    except FileNotDecryptedError as exc:
        raise TerminalError("encrypted_pdf", f"the PDF is encrypted: {exc}") from exc
    except Exception as exc:  # pypdf raises PdfReadError and various parsing errors on damaged files
        raise TerminalError("corrupt_pdf", f"the PDF cannot be read: {exc}") from exc


@plugin.normalizer
def normalize(invocation: Invocation) -> NormalizerResponse:
    config = invocation.configuration
    max_input_bytes = config.get("max_input_bytes", DEFAULT_MAX_INPUT_BYTES)
    max_parts = config.get("max_page_parts", DEFAULT_MAX_PAGE_PARTS)
    budget = config.get("max_text_bytes", DEFAULT_MAX_TEXT_BYTES)
    include_source = config.get("include_source", True)

    source = invocation.request.input
    if source.size_bytes > max_input_bytes:
        raise TerminalError("pdf_too_large", f"the PDF is {source.size_bytes} bytes; max_input_bytes is {max_input_bytes}")
    data = invocation.read_input()
    if len(data) > max_input_bytes:
        raise TerminalError("pdf_too_large", f"the PDF is {len(data)} bytes; max_input_bytes is {max_input_bytes}")

    reader = _open(data)
    common_metadata = {"source_type": "document"}
    submitted = (invocation.request.extensions or {}).get("quivr.metadata")
    if submitted and submitted.data.get("source_type"):
        common_metadata["source_type"] = submitted.data["source_type"]
    # PDF Info is advisory: pypdf resolves it lazily and malformed metadata
    # must not turn an otherwise readable PDF into a normalization failure.
    title: str | None = None
    try:
        pdf_metadata = reader.metadata
    except Exception:
        pdf_metadata = None
    if pdf_metadata is not None:
        try:
            raw_author = getattr(pdf_metadata, "author", None)
            if raw_author:
                author = clean(str(raw_author))[:MAX_AUTHOR_CHARS]
                if author:
                    common_metadata["author"] = [author]
        except Exception:
            pass
        try:
            raw_title = getattr(pdf_metadata, "title", None)
            if raw_title:
                cleaned_title = _INLINE_SPACE.sub(" ", clean(str(raw_title))).strip()[:MAX_TITLE_CHARS].rstrip()
                if cleaned_title:
                    max_title_bytes = min(MAX_TITLE_BYTES, budget // 2)
                    encoded_title = cleaned_title.encode("utf-8")
                    if len(encoded_title) > max_title_bytes:
                        cleaned_title = encoded_title[:max_title_bytes].decode("utf-8", errors="ignore").rstrip()
                    if cleaned_title:
                        title = cleaned_title
        except Exception:
            pass

    title_bytes = len(title.encode("utf-8")) if title else 0
    effective_max_page_parts = min(max_parts, DEFAULT_MAX_PAGE_PARTS - (1 if title else 0))
    remaining = max(0, budget - title_bytes)

    total_pages = len(reader.pages)
    kept: list[tuple[int, str]] = []
    merged_tail: list[str] = []
    empty: list[int] = []
    unreadable: list[int] = []
    text_pages = 0
    truncated_at: int | None = None

    for number, page in enumerate(reader.pages, start=1):
        try:
            text = clean(page.extract_text() or "")
        except Exception:  # one damaged page does not lose the others
            unreadable.append(number)
            continue
        if not text:
            empty.append(number)
            continue
        text_pages += 1
        encoded = text.encode("utf-8")
        if len(kept) < effective_max_page_parts:
            if len(encoded) > remaining:
                snippet = encoded[:remaining].decode("utf-8", errors="ignore").rstrip()
                if snippet:
                    kept.append((number, snippet))
                truncated_at = number
                remaining = 0
                break
            kept.append((number, text))
            remaining -= len(encoded)
        else:
            # Keep at most effective_max_page_parts Parts: later pages join the last kept one.
            if remaining <= 2:
                truncated_at = number
                remaining = 0
                break
            avail = remaining - 2
            if len(encoded) > avail:
                snippet = encoded[:avail].decode("utf-8", errors="ignore").rstrip()
                if snippet:
                    merged_tail.append(snippet)
                truncated_at = number
                remaining = 0
                break
            merged_tail.append(text)
            remaining -= 2 + len(encoded)
        if remaining == 0 and number < total_pages:
            truncated_at = number + 1
            break

    if not text_pages and unreadable and not empty:
        raise TerminalError("corrupt_pdf", "no page of the PDF can be read")
    document = {"page_count": total_pages, "text_pages": text_pages}

    warnings: list[ResponseWarning] = []
    if empty:
        warnings.append(ResponseWarning(code="empty_pages", message=_bounded(f"{len(empty)} page(s) without extractable text, possibly scanned: {_page_list(empty)}")))
    if unreadable:
        warnings.append(ResponseWarning(code="unreadable_pages", message=_bounded(f"{len(unreadable)} page(s) could not be read: {_page_list(unreadable)}")))
    if merged_tail:
        last_number, last_text = kept[-1]
        kept[-1] = (last_number, "\n\n".join([last_text, *merged_tail]))
        warnings.append(ResponseWarning(code="pages_merged", message=f"pages from {last_number} on were merged into Part page-{last_number} (limit {effective_max_page_parts} page Parts)"))
    if truncated_at is not None:
        warnings.append(ResponseWarning(code="text_truncated", message=f"text after {budget} bytes was dropped, from page {truncated_at} on"))

    parts: list[Part] = []
    if title:
        parts.append(Part(key="title", role="title", content=TextContent(text=title)))
    parts.extend(Part(key=f"page-{number}", role="body", content=TextContent(text=text)) for number, text in kept)
    if not parts:
        if not include_source:
            raise TerminalError("no_text", "the PDF has no extractable text")
        warnings.append(ResponseWarning(code="no_text", message="the PDF has no extractable text; only the source PDF is kept, and it is not searchable"))
    if include_source:
        parts.append(Part(key="source", role="source", content=BlobContent(blob_id=source.blob_id, media_type=source.media_type)))
    # Warnings travel in the response; logging them too keeps them visible next to the invocation id.
    for warning in warnings:
        invocation.logger.warning(warning.message, extra={"code": warning.code})
    invocation.logger.info("normalized", extra={"pages": total_pages, "parts": len(parts)})
    return NormalizerResponse(
        manifest=ManifestContent(parts=parts),
        extensions={
            DOCUMENT: ExtensionEntry(schema_version="1", data=document),
            "quivr.metadata": ExtensionEntry(schema_version="1", data=common_metadata),
        },
        warnings=warnings[:32] or None,
    )
