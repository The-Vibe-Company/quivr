import { DEMO_SEARCH_TIMEOUT_MS, request } from "./search.ts";
import { partContentUrl } from "./explore.ts";
import type { Exclusion } from "./corpora";
import type { SearchResponse } from "../types";

export interface ImageMedia {
  part_key: string;
  media_type: string;
  blob_id?: string;
  width?: number;
  height?: number;
  thumbnail_url?: string;
  thumbnail_expires_at?: string;
}

export interface ImageItem {
  record_id: string;
  version_id: string;
  corpus_id: string;
  headline: string;
  caption: string;
  source: string;
  created_at: string | null;
  media: ImageMedia;
  score?: number;
  rank?: number;
  modality?: string;
  explanation?: string;
}

export interface ImageTiming {
  total_ms: number;
  core_ms?: number;
  phases?: Record<string, number>;
}

export type ImageSearchMode = "text_to_image" | "image_to_image";

export interface ImagesSearchResponse {
  mode: ImageSearchMode;
  items: ImageItem[];
  total: number;
  corpora: string[];
  fallback?: string;
  excluded_corpora?: Exclusion[];
  retrieval_profile?: SearchResponse["retrieval_profile"];
  timing?: ImageTiming;
}

export type ImageSearchPayload =
  | {
      query: string;
      query_blob_id?: never;
      corpora?: string[];
      limit?: number;
    }
  | {
      query_blob_id: string;
      query?: never;
      corpora?: string[];
      limit?: number;
    };

export function searchImages(
  payload: ImageSearchPayload,
  signal?: AbortSignal,
): Promise<ImagesSearchResponse> {
  return request<ImagesSearchResponse>(
    "/demo/images/search",
    payload,
    signal,
    "POST",
    DEMO_SEARCH_TIMEOUT_MS,
  );
}

const scoreFormat = new Intl.NumberFormat("fr-FR", { maximumFractionDigits: 2 });
const imageDateFormat = new Intl.DateTimeFormat("fr-FR", {
  day: "numeric",
  month: "short",
  year: "numeric",
});

/** Format a similarity score cleanly for card badges. */
export function formatScore(score?: number): string {
  if (typeof score !== "number" || !Number.isFinite(score)) return "";
  if (score >= 0 && score <= 1) return `${Math.round(score * 100)} %`;
  return scoreFormat.format(score);
}

/** Format the subtle search timing pill: e.g. "42 ms · Texte → Image". */
export function formatImageTiming(
  timing: ImageTiming | undefined,
  mode: ImageSearchMode,
): string {
  const ms = timing?.core_ms ?? timing?.total_ms;
  const label = mode === "text_to_image" ? "Texte → Image" : "Image → Image";
  if (typeof ms !== "number" || !Number.isFinite(ms)) return label;
  return `${Math.round(ms)} ms · ${label}`;
}

const UNSAFE_ORIGIN_TOKEN = /[\u0000-\u001f\u007f\s*,;'"]/;
const UNSAFE_AUTHORITY_CHARS = /[/?#@\\]/;

function normalizeAllowedOrigins(allowedOrigins: Iterable<string>): Set<string> {
  const allowed = new Set<string>();
  for (const entry of allowedOrigins) {
    if (typeof entry !== "string") continue;
    const token = entry.trim();
    if (!token || UNSAFE_ORIGIN_TOKEN.test(token)) continue;
    try {
      const parsed = new URL(token);
      if (parsed.protocol !== "http:" && parsed.protocol !== "https:") continue;
      if (!token.toLowerCase().startsWith(`${parsed.protocol}//`)) continue;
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
      )
        continue;
      allowed.add(parsed.origin);
    } catch {
      // Ignore malformed origin entries.
    }
  }
  return allowed;
}

/** Same-origin BFF proxy URL for an image item's thumbnail. */
export function proxyThumbnailUrlOf(
  item: Pick<ImageItem, "record_id" | "version_id" | "media">,
): string {
  return partContentUrl(item.record_id, item.version_id, item.media.part_key, "thumbnail");
}

/**
 * Resolve the thumbnail URL to render in `<img>`:
 * prefers a validated direct `media.thumbnail_url` (same-origin `/...` path or
 * `http(s)://` URL matching `allowedOrigins` when supplied) and falls back to
 * the BFF proxy URL otherwise.
 */
export function thumbnailUrlOf(
  item: Pick<ImageItem, "record_id" | "version_id" | "media">,
  allowedOrigins?: Iterable<string>,
): string {
  const proxy = proxyThumbnailUrlOf(item);
  const raw = typeof item.media.thumbnail_url === "string" ? item.media.thumbnail_url.trim() : "";
  if (!raw) return proxy;
  if (raw.startsWith("/")) {
    return raw.startsWith("//") || raw.startsWith("/\\") || /\s/.test(raw) ? proxy : raw;
  }
  try {
    const parsed = new URL(raw);
    if (
      (parsed.protocol !== "http:" && parsed.protocol !== "https:") ||
      !parsed.hostname ||
      parsed.username ||
      parsed.password
    )
      return proxy;
    if (allowedOrigins !== undefined) {
      const allowed = normalizeAllowedOrigins(allowedOrigins);
      if (!allowed.has(parsed.origin)) return proxy;
    }
    return raw;
  } catch {
    return proxy;
  }
}

/** Format a date in compact French editorial style. */
export function formatImageDate(iso: string | null | undefined): string {
  if (!iso) return "";
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return "";
  return imageDateFormat.format(ts);
}
