import { Fragment, memo } from "react";

const ACCENT_CLASSES: Record<string, string> = {
  a: "aàâä",
  c: "cç",
  e: "eéèêë",
  i: "iîï",
  o: "oôö",
  u: "uùûü",
  y: "yÿ",
  n: "nñ",
};

const PATTERN_CACHE_MAX = 64;
const patternCache = new Map<string, RegExp | null>();

/**
 * Construit une expression insensible aux accents : les termes de la requête
 * sont normalisés, le texte affiché ne l’est pas.
 */
function buildPattern(terms: string[]): RegExp | null {
  if (terms.length === 0) return null;
  const key = terms.join("\0");
  const cached = patternCache.get(key);
  if (cached !== undefined) {
    patternCache.delete(key);
    patternCache.set(key, cached);
    return cached;
  }
  const parts = terms
    .filter((term) => term.length > 1)
    .map((term) =>
      term
        .split("")
        .map((char) =>
          ACCENT_CLASSES[char]
            ? `[${ACCENT_CLASSES[char]}]`
            : char.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"),
        )
        .join(""),
    );
  const pattern =
    parts.length === 0
      ? null
      : new RegExp(
          `(?<![\\p{L}\\p{N}])(?:${parts.join("|")})[\\p{L}\\p{N}]*`,
          "giu",
        );
  if (patternCache.size >= PATTERN_CACHE_MAX) {
    const oldest = patternCache.keys().next().value;
    if (oldest !== undefined) patternCache.delete(oldest);
  }
  patternCache.set(key, pattern);
  return pattern;
}

function sameProps(
  prev: { text: string; terms: string[] },
  next: { text: string; terms: string[] },
): boolean {
  if (prev.text !== next.text) return false;
  if (prev.terms === next.terms) return true;
  if (prev.terms.length !== next.terms.length) return false;
  for (let i = 0; i < prev.terms.length; i += 1) {
    if (prev.terms[i] !== next.terms[i]) return false;
  }
  return true;
}

export const Highlight = memo(function Highlight({
  text,
  terms,
}: {
  text: string;
  terms: string[];
}) {
  const pattern = buildPattern(terms);

  if (!pattern) return <>{text}</>;

  const nodes: Array<string | { match: string }> = [];
  let cursor = 0;
  // String.prototype.matchAll clones the RegExp internally without mutating lastIndex.
  for (const match of text.matchAll(pattern)) {
    const start = match.index ?? 0;
    if (start > cursor) nodes.push(text.slice(cursor, start));
    nodes.push({ match: match[0] });
    cursor = start + match[0].length;
  }
  if (cursor < text.length) nodes.push(text.slice(cursor));

  return (
    <>
      {nodes.map((node, index) =>
        typeof node === "string" ? (
          <Fragment key={index}>{node}</Fragment>
        ) : (
          <mark key={index}>{node.match}</mark>
        ),
      )}
    </>
  );
}, sameProps);
