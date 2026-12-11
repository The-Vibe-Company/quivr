// The photos shown beside an answer. The harness searches them itself, with the user's
// question, over the turn's corpora and predicates, through the demo's own image search
// (the Explorer's server-side path and its access checks). Nothing of what it finds is
// sent to the model or written into the answer: the browser alone sees it, as one
// `data-images` part after the citations.
import { MAX_TURN_IMAGES, type ImageData, type MetadataFilter } from "./contract.ts";
import { asArray, asObject, asString, type Json } from "./util.ts";

/** What the server's image search answers: `{ items, low_confidence? }` in the shape of `/demo/images/search`. */
export type ImageSearch = (
  request: { query: string; corpora: string[]; predicates: MetadataFilter[]; limit: number },
  signal: AbortSignal,
) => Promise<unknown>;

/** How long a turn waits for its photos once its answer is written; past it, the answer goes out without them. */
export const IMAGE_SEARCH_TIMEOUT_MS = 10_000;

const dim = (v: unknown): number | undefined => (typeof v === "number" && Number.isFinite(v) && v > 0 ? Math.round(v) : undefined);
const date = (v: unknown): string | undefined => {
  const s = asString(v);
  return s && !Number.isNaN(Date.parse(s)) ? s : undefined;
};

/**
 * The photos of a search answer that may be shown: in the turn's scope, an image Part named,
 * a convincing match (a search that abstained, or a hit it only guessed, is left out), one per
 * Record, at most {@link MAX_TURN_IMAGES}. Only the listed fields are kept: no storage URL, score
 * or engine explanation reaches the browser.
 */
export function turnImages(answer: unknown, scope: readonly string[]): ImageData[] {
  const result = asObject(answer);
  if (!result || result.low_confidence === true) return [];
  const out: ImageData[] = [];
  const seen = new Set<string>();
  for (const raw of asArray(result.items)) {
    const item = asObject(raw);
    if (!item || item.low_confidence === true) continue;
    const media: Json = asObject(item.media) ?? {};
    const [record_id, version_id, corpus_id, part_key] = [asString(item.record_id), asString(item.version_id), asString(item.corpus_id), asString(media.part_key)];
    if (!record_id || !version_id || !corpus_id || !part_key || !scope.includes(corpus_id) || seen.has(record_id)) continue;
    const mediaType = asString(media.media_type);
    if (mediaType && !mediaType.startsWith("image/")) continue;
    seen.add(record_id);
    const [width, height, source, created_at] = [dim(media.width), dim(media.height), asString(item.source), date(item.created_at)];
    out.push({
      record_id,
      version_id,
      corpus_id,
      part_key,
      ...(mediaType ? { media_type: mediaType } : {}),
      ...(width ? { width } : {}),
      ...(height ? { height } : {}),
      headline: asString(item.headline) ?? "",
      caption: asString(item.caption) ?? "",
      ...(source ? { source } : {}),
      ...(created_at ? { created_at } : {}),
    });
    if (out.length >= MAX_TURN_IMAGES) break;
  }
  return out;
}

/**
 * Starts the turn's photo search. It never fails the turn: a failure, a timeout or an abort is no photo.
 * The query is the user's question as written, cut to what the image search takes.
 */
export function searchTurnImages(
  search: ImageSearch | undefined,
  request: { question: string; corpora: string[]; predicates: MetadataFilter[] },
  signal: AbortSignal,
): Promise<ImageData[]> {
  const query = [...request.question.trim()].slice(0, 500).join("");
  if (!search || !query || !request.corpora.length) return Promise.resolve([]);
  const bounded = AbortSignal.any([signal, AbortSignal.timeout(IMAGE_SEARCH_TIMEOUT_MS)]);
  return search({ query, corpora: request.corpora, predicates: request.predicates, limit: MAX_TURN_IMAGES * 2 }, bounded)
    .then((answer) => turnImages(answer, request.corpora))
    .catch(() => []);
}
