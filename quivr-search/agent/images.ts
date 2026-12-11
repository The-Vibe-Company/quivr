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

// Whether a photo fits the question. The engine ranks photos for any query, so its best hit for a
// question about figures can be any photo; its score is no floor either, since its scale depends on
// the retrieval mode. A photo is kept when its public headline or caption shares a meaningful word
// with the question, or when the question asks for photos. A word is meaningful when it has at least
// four letters, is not a digit run and is not a common French or English function word; words are
// compared without case or accents, a final s or x, and past their sixth letter.
const STOPWORDS = new Set(
  (
    "alors aussi autre autres avant avec avoir cela celle celui cette chez comme comment dans depuis donc dont elle elles " +
    "encore entre faire fait leur leurs mais meme moins montre montrez nous notre peut plus pour pourquoi quand " +
    "quel quelle quelles quels quoi sans selon sont sous suis tous tout toute toutes tres vous votre " +
    "about after also been before does from have here into more most show tell than that their them then there these " +
    "they this were what when where which while will with would your"
  ).split(" "),
);
/** Stems of the words that ask for photos: photo(s), photographie(s), image(s), picture(s), illustration(s), cliché(s), visuel(s). */
const PHOTO_WORDS = ["photo", "photog", "image", "pictur", "illust", "cliche", "visuel"];
function terms(text: string): Set<string> {
  const out = new Set<string>();
  for (const word of text.normalize("NFD").replace(/\p{M}/gu, "").toLowerCase().split(/[^\p{L}\p{N}]+/u)) {
    if (word.length < 4 || /^\p{N}+$/u.test(word) || STOPWORDS.has(word)) continue;
    out.add(word.replace(/[sx]$/u, "").slice(0, 6));
  }
  return out;
}

/**
 * The photos of a search answer that may be shown: in the turn's scope, an image Part named,
 * a convincing match (a search that abstained, or a hit it only guessed, is left out) that fits
 * the question (see {@link terms}), one per Record, at most {@link MAX_TURN_IMAGES}. Only the listed
 * fields are kept: no storage URL, score or engine explanation reaches the browser.
 */
export function turnImages(answer: unknown, scope: readonly string[], question: string): ImageData[] {
  const result = asObject(answer);
  if (!result || result.low_confidence === true) return [];
  const wanted = terms(question);
  const asked = PHOTO_WORDS.some((w) => wanted.has(w));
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
    const [headline, caption] = [asString(item.headline) ?? "", asString(item.caption) ?? ""];
    if (!asked && ![...terms(`${headline} ${caption}`)].some((t) => wanted.has(t))) continue;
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
      headline,
      caption,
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
    .then((answer) => turnImages(answer, request.corpora, query))
    .catch(() => []);
}
