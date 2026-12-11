// What the model may tell the reader about its next research move: one short sentence it chose to
// write through the optional `annoncer` tool. It is public answer text, never its reasoning, so it is
// held to the answer's rules and stricter: a line that carries an identifier, a nonce, framed evidence,
// HTML or an address is dropped whole rather than repaired, and what is left is plain text, capped.
import { NARRATION_LIMITS } from "./contract.ts";
import { codePointLength, sliceCodePoints } from "./codepoints.ts";

// Format and bidi controls, zero-width characters and C0/C1 controls read as a space.
const CONTROL = /[\p{Cc}\p{Cf}]+/gu;
const UUID = /[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-/iu;
// A long run of letters and digits mixed with both: what an id, a key or a nonce looks like, not a word.
const ID_LIKE = /(?=[\p{L}\p{N}_-]*\p{N})(?=[\p{L}\p{N}_-]*\p{L})[\p{L}\p{N}_-]{16,}/u;
const UNSAFE = /quivr_evidence|<\s*\/?\s*[a-z!]|[a-z][a-z0-9+.-]*:\/\/|www\.|data:/iu;
const LINK = /!?\[([^\]]*)\]\([^)]*\)/gu;
const MARKER = /\[\s*\d+(?:\s*[,;]\s*\d+)*\s*\]/gu;
const MARKDOWN = /[*_`#>~|\\]+/gu;

/**
 * A narration line as the browser may show it, or undefined when it must not leave. `forbidden` holds
 * the turn's nonce and the identifiers it has seen (Records, Versions): a line naming any of them is dropped.
 */
export function publicNarration(raw: unknown, forbidden: { nonce: string; ids: Iterable<string> }): string | undefined {
  if (typeof raw !== "string") return undefined;
  const flat = raw.normalize("NFC").replace(CONTROL, " ");
  const lower = flat.toLowerCase();
  if (forbidden.nonce && lower.includes(forbidden.nonce.toLowerCase())) return undefined;
  if (UNSAFE.test(flat) || UUID.test(flat) || ID_LIKE.test(flat)) return undefined;
  for (const id of forbidden.ids) if (id.length >= 6 && lower.includes(id.toLowerCase())) return undefined;
  const text = flat.replace(LINK, "$1").replace(MARKER, "").replace(MARKDOWN, "").replace(/\s+/gu, " ").replace(/\s+([.,;:!?…])/gu, "$1").trim();
  if ((text.match(/\p{L}/gu) ?? []).length < 3) return undefined;
  if (codePointLength(text) <= NARRATION_LIMITS.codePoints) return text;
  const cut = sliceCodePoints(text, 0, NARRATION_LIMITS.codePoints - 1);
  const space = cut.lastIndexOf(" ");
  return `${(space > cut.length / 2 ? cut.slice(0, space) : cut).replace(/[\s.,;:]+$/u, "")}…`;
}

/** Whether a token reads as an identifier (a long mix of letters and digits, a UUID), not as words. */
export const idLike = (text: string): boolean => UUID.test(text) || ID_LIKE.test(text);

/**
 * A source as a reader names it, or undefined when nothing readable is left: an address becomes its host, a
 * `provider:` prefix is dropped, a slug reads as words, and a bare code (`XYZ-PH`, `ab12`) is not a name.
 */
export function readableSource(raw: string | undefined): string | undefined {
  if (!raw) return undefined;
  let text = raw.normalize("NFC").replace(CONTROL, " ").trim();
  const url = /^[a-z][a-z0-9+.-]*:\/\/([^/?#\s:@]+)/iu.exec(text) ?? /^(www\.[^/?#\s]+)/iu.exec(text);
  if (url) return url[1].toLowerCase().replace(/^www\./u, "") || undefined;
  text = text.replace(/^(?:[\p{L}\p{N}_.-]+:)+/u, "").trim();
  if (!text || idLike(text)) return undefined;
  // A code: no lowercase letter, and digits or separators. `ACME` stays, `XYZ-PH` and `R12` do not.
  if (!/\p{Ll}/u.test(text) && /[\d_-]/u.test(text)) return undefined;
  if (/^[\p{Ll}\p{N}]+(?:[-_][\p{Ll}\p{N}]+)+$/u.test(text)) {
    const words = text.replace(/[-_]+/gu, " ");
    text = words.charAt(0).toLocaleUpperCase("fr") + words.slice(1);
  }
  return (text.match(/\p{L}/gu) ?? []).length >= 2 ? sliceCodePoints(text, 0, 60) : undefined;
}

/**
 * The title of a Record the engine gave none: its record key when the key reads as words (the last segment of a
 * path or address, its extension and separators dropped), else a label from its date or source. Never a passage.
 */
export function fallbackTitle(recordKey: string | undefined, meta: { published_at?: string; source?: string }): string {
  if (recordKey) {
    let last = recordKey.trim().split(/[?#]/u, 1)[0].split(/[/\\]+/u).filter(Boolean).at(-1) ?? "";
    try {
      last = decodeURIComponent(last);
    } catch {
      // Kept as it is.
    }
    const words = last.replace(/\.[a-z0-9]{1,5}$/iu, "").replace(/[-_.+]+/gu, " ").replace(CONTROL, " ").replace(/\s+/gu, " ").trim();
    const letters = (words.match(/\p{L}/gu) ?? []).length;
    if (letters >= 4 && !idLike(words) && /\p{Ll}{3,}/u.test(words))
      return sliceCodePoints(words.charAt(0).toLocaleUpperCase("fr") + words.slice(1), 0, 120);
  }
  const source = readableSource(meta.source);
  const day = meta.published_at?.slice(0, 10);
  if (source && day) return `${source}, ${day}`;
  if (source) return `Document ${source}`;
  if (day) return `Document du ${day}`;
  return "Document sans titre";
}
