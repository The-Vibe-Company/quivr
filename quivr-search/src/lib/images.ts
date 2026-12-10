import { request } from "./search.ts";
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
    25000,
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

/** Format a date in compact French editorial style. */
export function formatImageDate(iso: string | null | undefined): string {
  if (!iso) return "";
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return "";
  return imageDateFormat.format(ts);
}

const SAFE_DIRECT_THUMBNAIL = /^https?:\/\/[^/\s]+/i;

/**
 * Resolves an image's thumbnail URL: prefers a validated direct HTTP(S)
 * `media.thumbnail_url` (when not expired) or BFF proxy URL from `images.mjs`,
 * falling back to `fallback` otherwise.
 */
export function thumbnailUrlOf(
  item: Pick<ImageItem, "record_id" | "version_id" | "media">,
  fallback: string,
  now = Date.now(),
): string {
  const raw = item.media.thumbnail_url?.trim();
  if (!raw) return fallback;
  if (item.media.thumbnail_expires_at) {
    const expiresAt = Date.parse(item.media.thumbnail_expires_at);
    if (!Number.isNaN(expiresAt) && expiresAt <= now) return fallback;
  }
  if (SAFE_DIRECT_THUMBNAIL.test(raw) || raw.startsWith("/demo/explore/records/")) return raw;
  return fallback;
}
