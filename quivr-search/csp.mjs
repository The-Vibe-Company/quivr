// Explicit opt-in CSP img-src origin allowlist for direct presigned thumbnails.
// Only strict http(s)://host[:port] origins are accepted; wildcards, paths,
// credentials, whitespace, and non-HTTP(S) schemes are rejected.

const BASE_IMG_SRC = "'self' data:";
const UNSAFE_ORIGIN_TOKEN = /[\u0000-\u001f\u007f\s*,;'"]/;
const UNSAFE_AUTHORITY_CHARS = /[/?#@\\]/;

/**
 * Parse a comma-separated string (or iterable of strings) into deduplicated,
 * canonical exact `http(s)://host[:port]` origins.
 */
export function parseThumbnailImgOrigins(raw, warn) {
  const entries =
    typeof raw === "string"
      ? raw.split(",")
      : raw && typeof raw[Symbol.iterator] === "function"
        ? [...raw]
        : [];
  const origins = new Set();
  for (const entry of entries) {
    if (typeof entry !== "string") {
      if (entry !== undefined && entry !== null) warn?.(String(entry));
      continue;
    }
    const token = entry.trim();
    if (!token) continue;
    if (UNSAFE_ORIGIN_TOKEN.test(token)) {
      warn?.(token);
      continue;
    }
    let parsed;
    try {
      parsed = new URL(token);
    } catch {
      warn?.(token);
      continue;
    }
    if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
      warn?.(token);
      continue;
    }
    if (!token.toLowerCase().startsWith(`${parsed.protocol}//`)) {
      warn?.(token);
      continue;
    }
    const authority = token.slice(parsed.protocol.length + 2);
    if (
      !authority ||
      UNSAFE_AUTHORITY_CHARS.test(authority) ||
      !parsed.hostname ||
      parsed.hostname.includes("*") ||
      parsed.username ||
      parsed.password ||
      parsed.port === "0" ||
      parsed.pathname !== "/" ||
      parsed.search !== "" ||
      parsed.hash !== "" ||
      parsed.origin === "null"
    ) {
      warn?.(token);
      continue;
    }
    origins.add(parsed.origin);
  }
  return [...origins];
}

/**
 * Build the demo page Content-Security-Policy header.
 * With no configured thumbnail origins, `img-src 'self' data:` is unchanged.
 */
export function buildPageCsp(thumbnailOrigins = []) {
  const origins = parseThumbnailImgOrigins(thumbnailOrigins);
  const imgSrc = origins.length ? `${BASE_IMG_SRC} ${origins.join(" ")}` : BASE_IMG_SRC;
  return `default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src ${imgSrc}; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'`;
}
