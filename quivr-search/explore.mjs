// The Explorer (THE-1171): browse the documents of the corpora the demo
// reads, newest first, narrowed by metadata, and open one with all it holds.
//
// Fields come from two places. The nine common fields of the reserved
// `quivr.metadata` extension apply to every corpus (`metadata.language`…);
// a corpus adds its own typed mappings declared with the `filter` role,
// read through their `source_pointer`. The listing filters with the engine's
// metadata predicates and relays which corpora a field excluded.
//
// Facet values go through one seam, `facets()`, counted by the engine
// (`POST /v0/facets`, THE-1184) under the same corpora and predicates as the
// list. A date field gives a histogram whose step suits the period picked;
// the publication date is the page's timeline (THE-1204), counted outside the
// range it picks, within the span it shows. A fast count (THE-1387) may come
// from the engine's stored counts, dated, or from a sample, approximate.
//
// A text query searches the same corpora under the same predicates
// (`POST /v0/search`), its documents shown as the list's rows.
//
// The engine lists no Record's Versions: the history shows those the demo
// read since it started (the feeds reread each new Version), bounded.
import { createSearchRouter } from "./explore-search.mjs";
import { createListing } from "./explore-listing.mjs";
import { IMAGE_SOURCE_TYPES, rejectionCode, withModalityPredicates } from "./explore-filters.mjs";
import { createRecordReads } from "./record-reads.mjs";
import { describe } from "./feed.mjs";
import { parseServerTiming } from "./phases.mjs";
import {
  abortCorpusReads, coalesce, createSearchBudget, failure, READ_TIMEOUT_MS, SEARCH_TIMEOUT_MS, serializeError,
} from "./search-request.mjs";

export { READ_TIMEOUT_MS, SEARCH_TIMEOUT_MS };

export const COMMON_FIELDS = [
  ["language", "string"],
  ["published_at", "datetime"],
  ["source_type", "string"],
  ["source", "string"],
  ["author", "string_array"],
  ["subjects", "string_array"],
  ["tags", "string_array"],
  ["country", "string_array"],
  ["place", "string_array"],
].map(([name, type]) => ({
  name: `metadata.${name}`,
  type,
  source_pointer: `/extensions/quivr.metadata/data/${name}`,
}));

const commonFieldsByName = new Map(COMMON_FIELDS.map((field) => [field.name, field]));

const PAGE = 25;
// A search shows its best documents, this many hits at most.
const SEARCH_LIMIT = 50;
const QUERY_CHARS = 500;
// The field the timeline counts.
export const TIMELINE_FIELD = "metadata.published_at";
// The engine returns at most this many values per field, the most frequent.
const FACET_VALUES = 100;
// Counting may take the engine up to 25 s, and it admits eight counts at
// once per instance: one Explorer view sends at most three.
const FACET_TIMEOUT_MS = 30000;
const FACET_CONCURRENCY = 3;
// The engine counts at most this many fields per request.
const FACET_FIELDS = 16;
const MAX_FACET_CACHE = 128;
const FACET_FRESH_MS = 60_000;
const FACET_APPROX_FRESH_MS = 20_000;
const FACET_STALE_MS = 15 * 60_000;
const DEFAULT_FACET_FIELDS = ["metadata.language", "metadata.subjects", "metadata.country"];
// Short-lived search result cache (bounded LRU) for repeated queries.
export const MAX_SEARCH_CACHE = 64;
export const SEARCH_CACHE_TTL_MS = 15_000;
// Marks pages served from the BFF searchCache so server.mjs does not re-record stale Server-Timing.
export const FROM_SEARCH_CACHE = Symbol("quivr.explore.fromSearchCache");
const VALID_MODALITIES = new Set(["all", "image", "text", "audio"]);
// The audio-transcribe plugin's Version extension: timed transcript segments.
const TRANSCRIPT_EXTENSION = "audio-transcribe.transcript";
// Unpicked dates: months, or days when they span at most this many months,
// or years when they span more than this many.
const DAYS_UP_TO_MONTHS = 2;
const YEARS_FROM_MONTHS = 36;
const CORPUS_TTL_MS = 60000;
const CORPUS_STALE_MS = CORPUS_TTL_MS + 10 * 60_000;
const PROFILE_TTL_MS = 60_000;
const MAX_BLOBS = 5;
const DETAIL_READ_MS = 8_000;
// Blob metadata is content-addressed and immutable: the most recent answers
// stay cached, bounded so a long-lived process never grows without limit.
export const MAX_BLOB_METADATA = 128;
const HYDRATE_CONCURRENCY = 12;
const MAX_HISTORY_RECORDS = 20000;
const MAX_HISTORY_VERSIONS = 50;
const FIELD = /^(metadata\.)?[a-z][a-z0-9_]{0,63}$/;
const RFC3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?(Z|[+-]\d{2}:\d{2})$/;

/** The value at a JSON Pointer (RFC 6901) in a document, or undefined. */
export function pointerValue(doc, pointer) {
  if (typeof pointer !== "string" || !pointer.startsWith("/")) return undefined;
  let at = doc;
  for (const raw of pointer.slice(1).split("/")) {
    const key = raw.replace(/~1/g, "/").replace(/~0/g, "~");
    if (at === null || typeof at !== "object" || !Object.hasOwn(at, key)) return undefined;
    at = at[key];
  }
  return at;
}

/** A field's values in a Version, as a list of scalars (an array field gives each element). */
export function fieldValues(version, field) {
  const value = pointerValue(version, field.source_pointer);
  const list = Array.isArray(value) ? value : value === undefined || value === null ? [] : [value];
  return list.filter((v) => ["string", "number", "boolean"].includes(typeof v));
}

/** Every field of a corpus a filter can use: the common ones, then its own. */
export function fieldsOf(corpus) {
  const own = (corpus?.effective_retrieval?.fields || [])
    .filter((f) => Array.isArray(f.roles) && f.roles.includes("filter") && FIELD.test(f.name || ""))
    .map(({ name, type, source_pointer }) => ({ name, type, source_pointer }));
  return { common: COMMON_FIELDS, own };
}

/**
 * The metadata predicates a browser sends (?metadata=<JSON array>), checked
 * for shape only: the engine judges types and values.
 */
export function predicatesOf(raw) {
  if (!raw) return [];
  let list;
  try {
    list = JSON.parse(raw);
  } catch {
    throw failure(422, "Ce filtre n’est pas valide.");
  }
  const scalar = (v) =>
    (typeof v === "string" && v.length <= 200) || typeof v === "number" || typeof v === "boolean";
  if (
    !Array.isArray(list) ||
    list.length > 16 ||
    new Set(list.map((p) => p?.field)).size !== list.length ||
    !list.every(
      (p) =>
        p &&
        typeof p === "object" &&
        FIELD.test(p.field || "") &&
        Object.keys(p).every((k) => ["field", "any_of", "gte", "lte"].includes(k)) &&
        (p.any_of === undefined ||
          (Array.isArray(p.any_of) && p.any_of.length >= 1 && p.any_of.length <= 50 && p.any_of.every(scalar))) &&
        (p.gte === undefined || RFC3339.test(p.gte)) &&
        (p.lte === undefined || RFC3339.test(p.lte)) &&
        (p.any_of || p.gte || p.lte),
    )
  )
    throw failure(422, "Ce filtre n’est pas valide.");
  return list;
}

/**
 * The span the timeline shows (?window=<from>,<to>, RFC 3339), checked for
 * shape and order; undefined when absent.
 */
export function windowOf(raw) {
  if (!raw) return undefined;
  const [gte, lte, ...rest] = raw.split(",");
  if (rest.length || !RFC3339.test(gte || "") || !RFC3339.test(lte || "") || !(Date.parse(gte) < Date.parse(lte)))
    throw failure(422, "Cette période n’est pas valide.");
  return { gte, lte };
}

/** The modality filter a browser sends (?modality=all|image|text|audio), default "all". */
export function modalityOf(raw) {
  if (!raw) return "all";
  if (!VALID_MODALITIES.has(raw)) throw failure(422, "Ce type de contenu n’est pas valide.");
  return raw;
}

const SEARCH_PROFILES = new Set(["fast", "deep", "default"]);

function resolveSearchProfile(profiles, name) {
  return profiles.find((p) => Array.isArray(p?.aliases) && p.aliases.includes(name))
    ?? profiles.find((p) => p?.name === name);
}

/**
 * Resolves a two-stage progressive plan `{ fast, deep }` when the requested
 * profile targets a plugin-backed `deep` profile (explicitly `"deep"`, or
 * omitted/`"default"` when `"default"` aliases `"deep"`) and a distinct fast
 * profile is available. Returns `null` otherwise.
 */
function resolveProgressiveProfiles(profileList, requestedProfile) {
  if (!Array.isArray(profileList) || !profileList.length) return null;
  const deep = resolveSearchProfile(profileList, "deep");
  if (deep?.provider?.kind !== "plugin") return null;
  const defaultProfile = resolveSearchProfile(profileList, "default");
  const defaultIsDeep = defaultProfile === deep;
  const fast = resolveSearchProfile(profileList, "fast");
  const fastTarget =
    fast && fast !== deep
      ? "fast"
      : defaultProfile && defaultProfile !== deep
        ? "default"
        : null;
  if (!fastTarget) return null;
  const wantsDeep =
    requestedProfile === "deep" ||
    ((requestedProfile === undefined || requestedProfile === "default") && defaultIsDeep);
  if (!wantsDeep) return null;
  return { fast: fastTarget, deep: "deep", defaultIsDeep };
}

const DONE_FRAMES = {
  deep: 'event: done\ndata: {"stage":"deep"}\n\n',
  fast: 'event: done\ndata: {"stage":"fast"}\n\n',
  fastDegraded: 'event: done\ndata: {"stage":"fast","degraded":true}\n\n',
};

function raceAbort(promise, signal) {
  if (!signal) return Promise.resolve(promise);
  if (signal.aborted) {
    Promise.resolve(promise).catch(() => {});
    return Promise.reject(signal.reason);
  }
  return new Promise((resolve, reject) => {
    const onAbort = () => reject(signal.reason);
    signal.addEventListener("abort", onAbort, { once: true });
    Promise.resolve(promise).then(
      (value) => {
        signal.removeEventListener("abort", onAbort);
        resolve(value);
      },
      (error) => {
        signal.removeEventListener("abort", onAbort);
        reject(error);
      },
    );
  });
}

const nonEmpty = (value) => (typeof value === "string" && value.trim() ? value.trim() : "");
const positiveDim = (value) =>
  typeof value === "number" && Number.isFinite(value) && value > 0 ? Math.round(value) : undefined;
const finiteNumber = (value) => (typeof value === "number" && Number.isFinite(value) ? value : undefined);
function isImageItem(item) {
  if (!item) return false;
  if (item.media?.part_key || item.modality === "image") return true;
  const sourceTypes = item.metadata?.["metadata.source_type"];
  return Array.isArray(sourceTypes) && sourceTypes.some((v) => IMAGE_SOURCE_TYPES.includes(String(v).toLowerCase()));
}

const isAudioType = (value) => typeof value === "string" && value.trim().toLowerCase().startsWith("audio/");
const nonNegativeMs = (value) =>
  typeof value === "number" && Number.isSafeInteger(value) && value >= 0 ? value : undefined;

/** A hit's audio Blob Part, as SearchHitMedia names it; never an image's media. */
function hitAudio(raw) {
  if (!raw || typeof raw !== "object") return null;
  const partKey = nonEmpty(raw.part_key);
  if (!partKey || !(raw.modality === "audio" || isAudioType(raw.media_type))) return null;
  const audio = { part_key: partKey, media_type: nonEmpty(raw.media_type).toLowerCase() };
  const duration = nonNegativeMs(raw.duration_ms);
  if (duration) audio.duration_ms = duration;
  return audio;
}

/** A hit's place on the media timeline (SearchHitTemporal), when it is well formed. */
function hitTemporal(raw) {
  if (!raw || typeof raw !== "object") return null;
  const start = nonNegativeMs(raw.start_ms);
  const end = nonNegativeMs(raw.end_ms);
  if (start === undefined || end === undefined || end < start) return null;
  return { start_ms: start, end_ms: end };
}

/**
 * The audio a Version carries, for the list: its Blob Part, duration and
 * language from the audio-transcribe transcript, and the passage a search
 * matched with the transcript words spoken then. The whole transcript stays
 * on the Record read, which the player loads when opened.
 */
function describeAudio(version, fromHit, temporal, excerpt) {
  const part = (version?.manifest?.parts || []).find(
    (p) => p?.key && p.content?.kind === "blob" && isAudioType(p.content.media_type),
  );
  const base = part
    ? { part_key: part.key, media_type: part.content.media_type.trim().toLowerCase() }
    : fromHit
      ? { part_key: fromHit.part_key, media_type: fromHit.media_type }
      : null;
  if (!base) return undefined;
  const transcript = version?.extensions?.[TRANSCRIPT_EXTENSION]?.data;
  const segments = Array.isArray(transcript?.segments) ? transcript.segments : [];
  const duration = nonNegativeMs(transcript?.duration_ms) || fromHit?.duration_ms;
  const language = nonEmpty(transcript?.language);
  const audio = { ...base };
  if (duration) audio.duration_ms = duration;
  if (language) audio.language = language;
  if (segments.length) audio.segments = Math.min(segments.length, 512);
  const speakers = speakerCount(segments);
  if (speakers) audio.speakers = speakers;
  if (temporal) {
    const spoken = segments
      .filter((s) => nonNegativeMs(s?.start_ms) !== undefined && nonNegativeMs(s?.end_ms) !== undefined &&
        s.end_ms > temporal.start_ms && s.start_ms < Math.max(temporal.end_ms, temporal.start_ms + 1))
      .map((s) => collapseText(s.text))
      .filter(Boolean)
      .join(" ");
    const text = clipText(spoken || collapseText(excerpt), 320);
    audio.match = { ...temporal, ...(text ? { text } : {}) };
  }
  return audio;
}

/**
 * How many speakers take a turn in a diarized transcript: the distinct
 * `speaker` of the segments the player shows (timed, with words), as its
 * speaker filter lists them; 0 when none is named.
 */
function speakerCount(segments) {
  const names = new Set();
  for (const s of segments.slice(0, 512)) {
    if (!s || typeof s !== "object" || !collapseText(s.text)) continue;
    const start = nonNegativeMs(s.start_ms);
    const end = nonNegativeMs(s.end_ms);
    if (start === undefined || end === undefined || end < start) continue;
    const name = collapseText(s.speaker).slice(0, 64);
    if (name) names.add(name);
  }
  return names.size;
}

const collapseText = (text) => (typeof text === "string" ? text.replace(/\s+/g, " ").trim() : "");
function clipText(text, size) {
  if (text.length <= size) return text;
  const cut = text.slice(0, size);
  const space = cut.lastIndexOf(" ");
  return `${(space > size * 0.6 ? cut.slice(0, space) : cut).trimEnd()}…`;
}

function normalizeMedia(raw) {
  if (!raw || typeof raw !== "object") return null;
  const partKey = nonEmpty(raw.part_key);
  if (!partKey) return null;
  // Audio is described apart (hitAudio): the list and gallery read media as an image.
  if (raw.modality === "audio" || isAudioType(raw.media_type)) return null;
  const media = { part_key: partKey, media_type: nonEmpty(raw.media_type) };
  const blobId = nonEmpty(raw.blob_id);
  if (blobId) media.blob_id = blobId;
  const width = positiveDim(raw.width);
  const height = positiveDim(raw.height);
  if (width !== undefined) media.width = width;
  if (height !== undefined) media.height = height;
  return media;
}

function mergeMedia(fromVersion, fromHit) {
  if (!fromVersion) return fromHit || undefined;
  if (!fromHit) return fromVersion;
  const merged = {
    part_key: nonEmpty(fromVersion.part_key) || fromHit.part_key,
    media_type: nonEmpty(fromVersion.media_type) || fromHit.media_type,
  };
  const blobId = nonEmpty(fromVersion.blob_id) || nonEmpty(fromHit.blob_id);
  if (blobId) merged.blob_id = blobId;
  const width = positiveDim(fromVersion.width) ?? positiveDim(fromHit.width);
  const height = positiveDim(fromVersion.height) ?? positiveDim(fromHit.height);
  if (width !== undefined) merged.width = width;
  if (height !== undefined) merged.height = height;
  return merged;
}

const PERIOD = { year: 4, month: 7, day: 10 };

// An instant in UTC; Date.UTC would read the years 0–99 as 1900–1999.
const utc = (year, month, day) => new Date(0).setUTCFullYear(year, month, day);

/** The UTC instants that bound a period: "2026", "2026-10" or "2026-10-05". */
function periodBounds(period) {
  const [year, month = 1, day = 1] = period.split("-").map(Number);
  const start = utc(year, month - 1, day);
  const next =
    period.length === PERIOD.year
      ? utc(year + 1, 0, 1)
      : period.length === PERIOD.month
        ? utc(year, month, 1)
        : utc(year, month - 1, day + 1);
  return { gte: new Date(start).toISOString(), lte: new Date(next - 1).toISOString() };
}

/** The period a date predicate picks, if its bounds are exactly a year, a month or a day. */
function periodOf(predicate) {
  if (!predicate?.gte || !predicate?.lte || predicate.any_of) return undefined;
  const start = Date.parse(predicate.gte);
  if (Number.isNaN(start)) return undefined;
  const iso = new Date(start).toISOString();
  return Object.values(PERIOD)
    .map((length) => iso.slice(0, length))
    .find((period) => {
      const bounds = periodBounds(period);
      return Date.parse(bounds.gte) === start && Date.parse(bounds.lte) === Date.parse(predicate.lte);
    });
}

/**
 * How a date field is counted: its step, and the predicate its own count
 * keeps. A year picked shows its months, a month its days, a day the days of
 * its month so the others stay offered; nothing picked starts with months.
 */
function histogramOf(predicate) {
  if (!predicate) return { interval: "month", scope: undefined, adapt: true };
  const period = periodOf(predicate);
  if (period?.length === PERIOD.year) return { interval: "month", scope: predicate };
  if (period?.length === PERIOD.month) return { interval: "day", scope: predicate };
  if (period) return { interval: "day", scope: { field: predicate.field, ...periodBounds(period.slice(0, PERIOD.month)) } };
  // Bounds of another span: the step that keeps it readable.
  return { interval: stepOf(predicate), scope: predicate };
}

/** The step that keeps a span readable: days within two months, months within three years. */
function stepOf({ gte, lte }) {
  const days = (Date.parse(lte || gte) - Date.parse(gte || lte)) / 864e5;
  return days <= 62 ? "day" : days <= 3 * 366 ? "month" : "year";
}

/**
 * How the timeline is counted: outside the range it picks, so the documents
 * around it stay drawn, and within the span it shows, at the step that span
 * asks; unbounded, it starts with months as an unpicked date does.
 */
function timelineOf(field, window) {
  if (!window) return { interval: "month", scope: undefined, adapt: true };
  return { interval: stepOf(window), scope: { field, ...window } };
}

const monthIndex = (value) => Number(value.slice(0, 4)) * 12 + Number(value.slice(5, 7));

/**
 * Each field's values counted by the engine, most frequent first; a date
 * field's are periods in time order ("2026", "2026-10", "2026-10-05"). A
 * field's own predicate is left out of its count, so its other values stay
 * offered; a date keeps the period it zooms in. The timeline's field
 * (`timeline.field`) leaves its whole range out and keeps the span shown
 * (`timeline.window`), and `total` then counts the dated documents every
 * predicate keeps. `count` posts one `POST /v0/facets` body and returns the
 * engine's answer. The corpora excluded are those of the common fields'
 * count under every predicate, as the list's: a corpus's own fields, counted
 * apart, 16 at a time, exclude nothing the page would announce.
 */
async function countFacets({ count, ids, fields, predicates, timeline, accuracy }) {
  const own = new Map(predicates.map((p) => [p.field, p]));
  const histograms = new Map(
    fields
      .filter((f) => f.type === "datetime")
      .map((f) => [
        f.name,
        f.name === timeline?.field ? timelineOf(f.name, timeline.window) : histogramOf(own.get(f.name)),
      ]),
  );
  const ask = (names, kept, intervals = {}) =>
    count({
      corpus_ids: ids,
      fields: names.map((field) => {
        const interval = intervals[field] || histograms.get(field)?.interval;
        return { field, limit: FACET_VALUES, ...(interval ? { interval } : {}) };
      }),
      ...(kept.length ? { filter: { metadata: kept } } : {}),
      ...(accuracy === "fast" ? { accuracy } : {}),
    }).then((answer) => {
      counted.push(answer);
      return answer;
    });
  // Every answer, for how its counts were made.
  const counted = [];
  // Fields counted under every predicate, and each other one under its own.
  const shared = [];
  const alone = [];
  const keptBy = new Map();
  for (const field of fields) {
    const p = own.get(field.name);
    const histogram = histograms.get(field.name);
    if ((!p && !histogram?.scope) || (histogram && histogram.scope === p)) {
      shared.push(field.name);
      keptBy.set(field.name, predicates);
    } else {
      const kept = [...predicates.filter((x) => x !== p), ...(histogram?.scope ? [histogram.scope] : [])];
      alone.push({ field: field.name, kept });
      keptBy.set(field.name, kept);
    }
  }
  // The common fields' count under every predicate also names the corpora
  // the predicates exclude.
  const common = shared.filter((name) => name.startsWith("metadata."));
  const ownShared = shared.filter((name) => !name.startsWith("metadata."));
  // The timeline counted apart: its total is its years under every predicate.
  const totalApart = timeline && !shared.includes(timeline.field);
  // Without a common field shared, as when one field is asked alone, the
  // list names the corpora the predicates exclude: no extra count.
  const tasks = [
    ...(common.length ? [() => ask(common, predicates)] : []),
    ...Array.from({ length: Math.ceil(ownShared.length / FACET_FIELDS) }, (_, i) => () =>
      ask(ownShared.slice(i * FACET_FIELDS, (i + 1) * FACET_FIELDS), predicates),
    ),
    ...alone.map(({ field, kept }) => () => ask([field], kept)),
    ...(totalApart ? [() => ask([timeline.field], predicates, { [timeline.field]: "year" })] : []),
  ];
  // A failed count stops the others from starting; those running end first.
  const answers = [];
  let next = 0;
  let failed = false;
  const workers = await Promise.allSettled(
    Array.from({ length: Math.min(FACET_CONCURRENCY, tasks.length) }, async () => {
      for (let i; !failed && (i = next++) < tasks.length; )
        answers[i] = await tasks[i]().catch((error) => {
          failed = true;
          throw error;
        });
    }),
  );
  const rejected = workers.find((w) => w.status === "rejected");
  if (rejected) throw rejected.reason;
  const all = common.length ? answers[0] : undefined;
  const years = totalApart ? answers.pop() : undefined;
  const others = answers.slice(common.length ? 1 : 0);
  const buckets = new Map();
  for (const item of [...(all?.items || []), ...others.flatMap((o) => o.items)])
    buckets.set(item.field, item.buckets);
  const intervals = new Map([...histograms].map(([name, h]) => [name, h.interval]));

  // Unbounded dates over a short span are counted again by day; over a long
  // one, by year: summed from the months, or asked again when the months
  // were cut at the engine's bound. Each keeps the predicates it was counted under.
  const again = [];
  for (const [name, histogram] of histograms) {
    if (!histogram.adapt) continue;
    const months = buckets.get(name) || [];
    if (!months.length) continue;
    const span = monthIndex(months.at(-1).value) - monthIndex(months[0].value) + 1;
    if (span <= DAYS_UP_TO_MONTHS) again.push([name, "day"]);
    else if (months.length >= FACET_VALUES) again.push([name, "year"]);
    else if (span > YEARS_FROM_MONTHS) {
      const years = new Map();
      for (const b of months) years.set(b.value.slice(0, 4), (years.get(b.value.slice(0, 4)) || 0) + b.count);
      buckets.set(name, [...years].map(([value, n]) => ({ value: `${value}-01-01T00:00:00Z`, count: n })));
      intervals.set(name, "year");
    }
  }
  // Keep the extra requests within the same per-request concurrency limit.
  for (let start = 0; start < again.length; start += FACET_CONCURRENCY) {
    await Promise.all(again.slice(start, start + FACET_CONCURRENCY).map(async ([name, interval]) => {
      const data = await ask([name], keptBy.get(name), { [name]: interval });
      for (const item of data.items) {
        buckets.set(item.field, item.buckets);
        intervals.set(item.field, interval);
      }
    }));
  }

  const sum = (list = []) => list.reduce((n, b) => n + b.count, 0);
  // The oldest stored counts date them all; one estimate makes them all approximate.
  const asOf = counted
    .map((a) => a.as_of)
    .filter((t) => t && !Number.isNaN(Date.parse(t)))
    .sort((a, b) => Date.parse(a) - Date.parse(b))[0];
  return {
    fields: fields.map((field) => {
      const interval = intervals.get(field.name);
      const values = (buckets.get(field.name) || []).map(({ value, count: n }) => ({
        value: interval ? String(value).slice(0, PERIOD[interval]) : value,
        count: n,
      }));
      return { field: field.name, type: field.type, ...(interval ? { interval } : {}), values };
    }),
    // A field asked alone names the corpora its own count excluded.
    ...((all || others[0])?.excluded_corpora?.length ? { excluded_corpora: (all || others[0]).excluded_corpora } : {}),
    ...(timeline
      ? { total: years ? sum(years.items[0]?.buckets) : sum(buckets.get(timeline.field)) }
      : {}),
    ...(asOf ? { as_of: asOf } : {}),
    ...(counted.some((a) => a.approximate) ? { approximate: true } : {}),
  };
}

/** The Versions the demo read of each Record, newest last, bounded. */
export function createHistory() {
  const records = new Map();
  let rev = 0;
  return {
    note(record, version, acceptedAt) {
      if (!record || !version) return;
      const list = records.get(record) || [];
      if (!list.some((v) => v.version_id === version)) {
        list.push({ version_id: version, ...(acceptedAt ? { accepted_at: acceptedAt } : {}) });
        list.sort((a, b) => (a.accepted_at || "").localeCompare(b.accepted_at || ""));
        if (list.length > MAX_HISTORY_VERSIONS) list.shift();
        rev++;
      }
      records.delete(record);
      records.set(record, list);
      if (records.size > MAX_HISTORY_RECORDS) records.delete(records.keys().next().value);
    },
    of: (record) => [...(records.get(record) || [])],
    revision: () => rev,
  };
}

/** ?corpora=* asks for "Tous": every corpus the demo reads. */
export const ALL_CORPORA = "*";

export function createExplorer({ upstream, readable, picked: pickedOf, demo, history, facetAccuracy, records: recordReads = createRecordReads(), profiles: readProfiles }) {
  // "Tous" is resolved here, from the corpora the demo reads, so a cold
  // Explorer lists and counts at once instead of reading the corpora first.
  // The ids it resolves to pass the same checks as ids a browser names.
  async function picked(params) {
    if (params.get("corpora") !== ALL_CORPORA) return pickedOf(params);
    const every = new URLSearchParams(params);
    every.set("corpora", (await readable()).join(","));
    return pickedOf(every);
  }
  // What a facet request without ?accuracy= asks for. Exact unless the
  // deployment opts into fast counts (QUIVR_DEMO_FACET_ACCURACY).
  const defaultAccuracy = facetAccuracy === "fast" ? "fast" : "exact";
  const facetCache = new Map();
  const facetsInFlight = new Map();
  const searchCache = new Map();
  const searchInFlight = new Map();
  let searchCacheGeneration = 0;
  let profilesCache = null;
  const profilesInFlight = new Map();
  async function loadProfiles(signal) {
    signal?.throwIfAborted();
    if (readProfiles) {
      try {
        const response = await raceAbort(readProfiles(), signal);
        return response?.status === 200 && Array.isArray(response.data?.items)
          ? response.data.items
          : [];
      } catch (error) {
        if (signal?.aborted) throw error;
        return [];
      }
    }
    if (profilesCache && Date.now() - profilesCache.at < PROFILE_TTL_MS) {
      return profilesCache.items;
    }
    try {
      return await coalesce(profilesInFlight, "profiles", signal, READ_TIMEOUT_MS, async (sharedSignal, sharedTimeout) => {
        if (profilesCache && Date.now() - profilesCache.at < PROFILE_TTL_MS) {
          return profilesCache.items;
        }
        const response = await upstream("/v0/search/profiles", "GET", undefined, sharedTimeout, sharedSignal);
        sharedSignal.throwIfAborted();
        if (response?.status === 200 && Array.isArray(response.data?.items)) {
          profilesCache = { at: Date.now(), items: response.data.items };
          return profilesCache.items;
        }
        return [];
      });
    } catch (error) {
      if (signal?.aborted) throw error;
      return [];
    }
  }
  function evictSearchCacheForCorpus(id) {
    searchCacheGeneration++;
    for (const [key, cached] of searchCache) {
      if (cached.ids.includes(id)) searchCache.delete(key);
    }
  }
  // Corpora as the engine describes them, served stale-while-revalidate past a minute.
  const corpora = new Map();
  const corporaInFlight = new Map();
  // A Record's detail read is shared by concurrent callers while it runs; no
  // answer, failed or not, is kept once it has settled.
  const recordsInFlight = new Map();
  // Successful blob metadata, content-addressed so immutable, most recent last.
  const blobMetadata = new Map();
  const blobsInFlight = new Map();
  async function corpus(id, signal) {
    signal?.throwIfAborted();
    const known = corpora.get(id);
    const age = known ? Date.now() - known.at : Infinity;
    if (known && age < CORPUS_TTL_MS) return known.value;
    const refresh = (waiter) =>
      coalesce(corporaInFlight, id, waiter, READ_TIMEOUT_MS, async (sharedSignal, sharedTimeout) => {
        const fresh = corpora.get(id);
        if (fresh && Date.now() - fresh.at < CORPUS_TTL_MS) return fresh.value;
        const response = await upstream(`/v0/corpora/${encodeURIComponent(id)}`, "GET", undefined, sharedTimeout, sharedSignal);
        sharedSignal.throwIfAborted();
        if (response.status >= 500) throw failure(503, "Le moteur est momentanément indisponible. Réessayez.");
        // A corpus the key cannot read, or that is gone, is not offered; any
        // other answer is passing, and the corpus is described again later.
        if (response.status === 403 || response.status === 404) {
          corpora.delete(id);
          throw failure(404, "Corpus introuvable.");
        }
        if (response.status !== 200) throw failure(503, "Le moteur est momentanément indisponible. Réessayez.");
        const data = response.data;
        const value = {
          corpus_id: id,
          name: data.name || (id === demo() ? "Espace démo" : id),
          demo: id === demo(),
          ...fieldsOf(data),
        };
        corpora.set(id, { at: Date.now(), value });
        return value;
      });
    if (known && age < CORPUS_STALE_MS) {
      if (!corporaInFlight.has(id)) refresh().catch(() => {});
      return known.value;
    }
    return refresh(signal);
  }

  const corpusStats = new Map();
  let corpusGeneration = 0;
  function statsFor(id) {
    let entry = corpusStats.get(id);
    if (entry?.refresh || (entry && Date.now() < entry.until)) return entry;
    entry = { ...entry, until: Date.now() + CORPUS_TTL_MS };
    corpusStats.set(id, entry);
    const params = new URLSearchParams({ corpus_id: id });
    const documents = upstream(`/v0/records/count?${params}`, "GET", undefined, SEARCH_TIMEOUT_MS)
      .then((response) => {
        if (response.status === 200 && Number.isInteger(response.data?.count)) entry.documents = response.data.count;
      });
    // An unfiltered, one-item image listing distinguishes a text-only corpus
    // from an empty result for a particular query. Older engines may refuse it.
    params.set("modality", "image");
    params.set("limit", "1");
    const images = upstream(`/v0/records?${params}`)
      .then(({ status, data }) => {
        if (status === 200 && Array.isArray(data?.items) && !data.excluded_corpora?.length) {
          entry.has_images = Boolean(data.items.length || data.next_page_cursor);
        }
      });
    entry.refresh = Promise.allSettled([documents, images]).then(() => { entry.refresh = undefined; });
    // A failed refresh may keep the count, but cannot renew a capability hint.
    delete entry.has_images;
    return entry;
  }

  const { sources } = recordReads;
  const versionsInFlight = new Map();
  async function version(record, id, signal, timeout = READ_TIMEOUT_MS) {
    signal?.throwIfAborted();
    const cached = recordReads.getVersion(record, id);
    if (cached) return cached;
    const revision = recordReads.revision;
    const key = recordReads.flightKey(record, id);
    return coalesce(versionsInFlight, key, signal, timeout, async (sharedSignal, sharedTimeout) => {
      const cached = recordReads.getVersion(record, id);
      if (cached) return cached;
      const response = await upstream(
        `/v0/records/${encodeURIComponent(record)}/versions/${encodeURIComponent(id)}`,
        "GET",
        undefined,
        sharedTimeout,
        sharedSignal,
      );
      if (recordReads.droppedSince(record, revision) || response.status === 404) return null;
      if (response.status !== 200) throw failure(503, "Ces documents sont momentanément indisponibles. Réessayez.");
      sharedSignal.throwIfAborted();
      rememberVersion(record, id, response.data);
      return response.data;
    });
  }
  function rememberVersion(record, id, data) {
    recordReads.setVersion(record, id, data);
    history.note(record, id, data.accepted_at);
  }

  // Reads the Records and Versions of a page not known yet in one request
  // (POST /v0/records/lookup), under the same authorization as their single
  // reads, into the caches those reads fill. Returns the Record IDs the engine
  // answered absent or inaccessible, whose row is left out without another
  // read. An entry it could not answer now, or an engine without the lookup
  // read, is left to the single reads.
  async function prefetch(entries, signal, timeout = READ_TIMEOUT_MS, sharedSources) {
    const absent = new Set();
    const confirmedSources = new Map();
    const wanted = [];
    const asked = new Set();
    for (const { record_id: record, version_id: id, source } of entries) {
      if (!record || asked.has(record)) continue;
      const knownSource = source?.corpus_id ? source : sharedSources?.get(record);
      const needsSource = !knownSource?.corpus_id;
      const needsVersion = Boolean(id) && !recordReads.getVersion(record, id);
      if (!needsSource && !needsVersion) continue;
      asked.add(record);
      // A Version already cached is not read again with its Record.
      wanted.push(needsVersion ? { record_id: record, version_id: id } : { record_id: record });
    }
    const revision = recordReads.revision;
    await recordReads.lookup(upstream, wanted, (entry, item) => {
      if (recordReads.droppedSince(entry.record_id, revision)) {
        absent.add(entry.record_id);
        return;
      }
      if (item?.record?.withdrawn) {
        recordReads.dropRecord(entry.record_id);
        sharedSources?.delete(entry.record_id);
        absent.add(entry.record_id);
        return;
      }
      if (item?.record?.source?.corpus_id) {
        rememberSource(entry.record_id, item.record.source);
        confirmedSources.set(entry.record_id, item.record.source);
        sharedSources?.set(entry.record_id, item.record.source);
      }
      if (entry.version_id && item?.version?.version_id === entry.version_id)
        rememberVersion(entry.record_id, entry.version_id, item.version);
      else if (item?.error && !item.error.retryable && ["not_found", "forbidden"].includes(item.error.code)) {
        recordReads.dropRecord(entry.record_id);
        sharedSources?.delete(entry.record_id);
        absent.add(entry.record_id);
      }
    }, timeout, signal);
    return { absent, confirmedSources };
  }

  const router = createSearchRouter({ upstream, records: recordReads, onRecovery: evictSearchCacheForCorpus });
  const listing = createListing({ upstream, records: recordReads, rememberSources, hydrate, version, prefetch });

  // The best documents for a text under the predicates, as listing rows
  // would carry them: one per Record, in rank order. Repeated queries reuse a
  // short-lived bounded LRU cache, and concurrent identical queries coalesce.
  function searchKey(ids, predicates, query, modality, profile, limit, revision) {
    const params = [ids, modality, profile ?? "", limit, query, predicates];
    if (revision !== undefined) params.push(revision);
    return JSON.stringify(params);
  }
  function getCachedSearchEntry(key) {
    const cached = searchCache.get(key);
    if (!cached) return undefined;
    const stale = cached.revision !== recordReads.revision &&
      cached.value.rows.some((row) => recordReads.droppedSince(row.record.record_id, cached.revision));
    if (!stale && Date.now() - cached.at < SEARCH_CACHE_TTL_MS) {
      cached.revision = recordReads.revision;
      searchCache.delete(key);
      searchCache.set(key, cached);
      return cached;
    }
    searchCache.delete(key);
    return undefined;
  }
  function findWarmDeepEntry(ids, predicates, query, modality, plan, limit) {
    const direct = getCachedSearchEntry(searchKey(ids, predicates, query, modality, plan.deep, limit));
    if (direct) return direct;
    if (!plan.defaultIsDeep) return undefined;
    return (
      getCachedSearchEntry(searchKey(ids, predicates, query, modality, undefined, limit)) ||
      getCachedSearchEntry(searchKey(ids, predicates, query, modality, "default", limit))
    );
  }
  function peekFreshCorpora(ids) {
    const now = Date.now();
    const infos = new Map();
    for (const id of ids) {
      const known = corpora.get(id);
      if (!known || now - known.at >= CORPUS_TTL_MS) return null;
      infos.set(id, known.value);
    }
    return infos;
  }
  function infosMatch(a, b, ids) {
    if (a === b) return true;
    if (!a || !b || a.size !== b.size) return false;
    for (const id of ids) {
      if (a.get(id) !== b.get(id)) return false;
    }
    return true;
  }
  async function searchWithEntry(ids, predicates, query, modality, profile, limit, signal, sharedSources) {
    signal?.throwIfAborted();
    const key = searchKey(ids, predicates, query, modality, profile, limit);
    const cached = getCachedSearchEntry(key);
    if (cached) {
      if (sharedSources && Array.isArray(cached.value.rows)) {
        for (const r of cached.value.rows) {
          if (r?.record?.record_id && r.record.source?.corpus_id) {
            sharedSources.set(r.record.record_id, r.record.source);
          }
        }
      }
      return { data: cached.value, entry: cached, fromCache: true };
    }
    // The LRU checks individual rows for withdrawals. A pending query cannot
    // know its rows yet, so only join readers from the same revision.
    const revision = recordReads.revision;
    return coalesce(
      searchInFlight,
      searchKey(ids, predicates, query, modality, profile, limit, revision),
      signal,
      SEARCH_TIMEOUT_MS,
      async (sharedSignal) => {
        const fresh = getCachedSearchEntry(key);
        if (fresh) return { data: fresh.value, entry: fresh, fromCache: true };
        const generation = searchCacheGeneration;
        const value = await runSearch(ids, predicates, query, modality, profile, limit, sharedSignal, sharedSources);
        sharedSignal.throwIfAborted();
        // Do not pin degraded or legacy-fallback answers in cache so a recovering
        // encoder or rebuilt corpus is retried promptly.
        const isDegraded = Boolean(value.fallback || value.retrieval_profile?.degraded?.length);
        let entry = null;
        if (!isDegraded && generation === searchCacheGeneration && revision === recordReads.revision) {
          entry = { at: Date.now(), revision, value, ids: [...ids], built: null };
          searchCache.delete(key);
          searchCache.set(key, entry);
          if (searchCache.size > MAX_SEARCH_CACHE) searchCache.delete(searchCache.keys().next().value);
        }
        return { data: value, entry, fromCache: false };
      },
      SEARCH_TIMEOUT_MS,
    );
  }

  async function runSearch(ids, predicates, query, modality, profile, limit, signal, sharedSources) {
    const { timeout: budget, remaining } = createSearchBudget(signal);
    const revision = recordReads.revision;
    const dropped = (id) => recordReads.droppedSince(id, revision);

    const routed = await router.search({ ids, predicates, query, modality, profile, limit }, signal, budget);
    if (!routed) return { rows: [] };
    const { response, left, fallback } = routed;
    if (response.status === 422 && response.data?.code === "metadata_filter_unavailable")
      throw failure(
        422,
        "Un corpus choisi ne peut pas encore être filtré par métadonnées : il doit être reconstruit.",
        "metadata_filter_unavailable",
      );
    if (response.status === 422 && response.data?.code === "modality_filter_unavailable")
      throw failure(
        422,
        "Un corpus choisi ne peut pas encore être filtré par type de contenu : il doit être reconstruit.",
        "modality_filter_unavailable",
      );
    if (response.status === 422 && response.data?.code === "filter_too_broad")
      throw failure(422, "Ce filtre couvre trop de documents : précisez-le, par exemple avec une période.", "filter_too_broad");
    if (response.status === 422 && response.data?.code === "query_too_long")
      throw failure(422, "Cette recherche est trop longue.");
    if (response.status === 422 && response.data?.code === "unsupported_search")
      throw failure(422, "La recherche par sens est indisponible. Réessayez par mots-clés.", "unsupported_search");
    if (response.status === 401 || response.status === 403)
      throw failure(403, "Corpus non autorisé.");
    if (response.status === 409)
      throw failure(409, "La recherche est en conflit. Réessayez.", response.data?.code);
    if (response.status === 422) throw failure(422, "Cette recherche n’est pas valide.");
    if (response.status !== 200) throw failure(503, "La recherche est momentanément indisponible. Réessayez.");
    const excluded = [...(response.data.excluded_corpora || []), ...left];
    const seen = new Set();
    const hits = [...(response.data.items || [])]
      .sort((a, b) => (a.rank ?? 0) - (b.rank ?? 0))
      .filter((hit) => hit?.record_id && !dropped(hit.record_id) && !seen.has(hit.record_id) && seen.add(hit.record_id));
    // A fan-out may merge multiple rankings. Only label a wholly abstained page.
    const lowConfidence = hits.length > 0 && hits.every(
      (hit) => typeof hit.explanation === "string" && hit.explanation.endsWith(" [newsroom:low_confidence=abstained]"),
    );
    const toSearchRow = (hit, source, versionData) => {
      const hitMedia = normalizeMedia(hit.media);
      const audio = hitAudio(hit.media);
      const temporal = hitTemporal(hit.temporal);
      const score = finiteNumber(hit.score);
      const hitModality = nonEmpty(hit.modality);
      return {
        record: {
          record_id: hit.record_id,
          source,
          withdrawn: false,
          current_version_id: hit.version_id,
          ...(hitMedia ? { _hitMedia: hitMedia } : {}),
          ...(audio ? { _audio: audio } : {}),
          ...(temporal ? { _temporal: temporal, _excerpt: nonEmpty(hit.excerpt?.text) } : {}),
          ...(score !== undefined ? { _score: score } : {}),
          ...(hitModality ? { _modality: hitModality } : {}),
        },
        version: versionData,
      };
    };
    const hydratedRows = [];
    const scopedHits = hits.filter((hit) => !hit.source?.corpus_id || ids.includes(hit.source.corpus_id));
    for (const hit of scopedHits) if (hit.source?.corpus_id) rememberSource(hit.record_id, hit.source);
    // Any hit with inline source, version, and display text can render list and
    // initial-preview rows directly without hydrating full Versions (even when a
    // corpus declares custom filter fields or Go omitted an empty common_metadata).
    // Full Record opens always fetch the canonical Version via record().
    // Image-only hits without inline text and audio hits (which need transcript
    // segment/speaker metadata) stay on the lookup hydration fallback.
    const compact = new Set(
      scopedHits
        .filter((hit) =>
          hit.version_id &&
          hit.source?.corpus_id &&
          hit.modality !== "audio" &&
          !hitAudio(hit.media) &&
          (hit.common_metadata == null ||
            (typeof hit.common_metadata === "object" && !Array.isArray(hit.common_metadata))) &&
          (nonEmpty(hit.title) || nonEmpty(hit.text) || nonEmpty(hit.excerpt?.text)),
        )
        .map((hit) => hit.record_id),
    );
    const needsHydration = scopedHits.filter((hit) => !compact.has(hit.record_id));
    const lookupTimeout = remaining(READ_TIMEOUT_MS);
    const { absent, confirmedSources } = needsHydration.length && lookupTimeout
      ? await prefetch(needsHydration, signal, lookupTimeout, sharedSources)
      : { absent: new Set(), confirmedSources: new Map() };
    signal?.throwIfAborted();
    const versionErrors = [];
    const queue = [];
    let resolvedCount = 0;
    let hydrationFailed = false;
    for (let index = 0; index < scopedHits.length; index++) {
      const hit = scopedHits[index];
      if (absent.has(hit.record_id) || dropped(hit.record_id)) continue;
      if (compact.has(hit.record_id)) {
        // Use the same row formatter as browsing without caching a partial
        // Version. Opening the Record reads its full Version and provenance.
        const metadata = hit.common_metadata ?? {};
        hydratedRows[index] = toSearchRow(hit, hit.source, {
          version_id: hit.version_id,
          accepted_at: nonEmpty(hit.accepted_at) || undefined,
          manifest: { parts: [
            { role: "title", content: { kind: "text", text: nonEmpty(hit.title) } },
            { role: "body", content: { kind: "text", text: nonEmpty(hit.text) || nonEmpty(hit.excerpt?.text) } },
          ] },
          extensions: {
            "quivr.metadata": { data: metadata },
            "connector.rss": { data: { item: { published: metadata.published_at, link: hit.link } } },
          },
        });
        resolvedCount++;
        continue;
      }
      const inlineSource = hit.source?.corpus_id ? hit.source : null;
      const cachedSource = inlineSource || confirmedSources.get(hit.record_id) || sharedSources?.get(hit.record_id);
      const cachedVersion = recordReads.getVersion(hit.record_id, hit.version_id);
      if (cachedSource && (!hit.version_id || cachedVersion)) {
        resolvedCount++;
        if (cachedVersion) hydratedRows[index] = toSearchRow(hit, cachedSource, cachedVersion);
        continue;
      }
      queue.push([index, hit]);
    }
    if (queue.length > 0) {
      let queueHead = 0;
      await Promise.all(
        Array.from({ length: Math.min(HYDRATE_CONCURRENCY, queue.length) }, async () => {
          for (let next; !signal?.aborted && queueHead < queue.length && (next = queue[queueHead++]); ) {
            const [index, hit] = next;
            if (dropped(hit.record_id)) continue;
            const readTimeout = remaining(READ_TIMEOUT_MS);
            if (!readTimeout) {
              hydrationFailed = true;
              break;
            }
            const inlineSource = hit.source?.corpus_id ? hit.source : null;
            if (inlineSource) rememberSource(hit.record_id, inlineSource);
            const knownSource = inlineSource || confirmedSources.get(hit.record_id) || sharedSources?.get(hit.record_id);
            const sourcePromise = knownSource
              ? Promise.resolve(knownSource)
              : sourceOf(hit.record_id, signal, readTimeout).then(
                  (resolved) => {
                    if (resolved?.corpus_id) sharedSources?.set(hit.record_id, resolved);
                    return resolved;
                  },
                  (error) => {
                    if (signal?.aborted) throw error;
                    hydrationFailed = true;
                    return null;
                  },
                );
            const versionController = new AbortController();
            const abortVersion = () => versionController.abort(signal.reason);
            if (signal) {
              if (signal.aborted) versionController.abort(signal.reason);
              else signal.addEventListener("abort", abortVersion, { once: true });
            }
            const versionPromise = hit.version_id
              ? version(hit.record_id, hit.version_id, versionController.signal, readTimeout).then(
                  (data) => ({ ok: true, data }),
                  (error) => {
                    if (signal?.aborted) throw error;
                    return { ok: false, error };
                  },
                )
              : Promise.resolve({ ok: true, data: null });
            // Prevent unhandledRejection if sourcePromise throws before versionPromise is awaited.
            versionPromise.catch(() => {});
            let source;
            try {
              source = await sourcePromise;
              if (!source) {
                // Detach immediately when the Record is absent/unavailable instead of
                // waiting on an unnecessary Version read or its timeout.
                versionController.abort(new Error("source unavailable"));
                continue;
              }
              const prefetched = await versionPromise;
              if (!prefetched.ok) {
                versionErrors[index] = prefetched.error;
                continue;
              }
              resolvedCount++;
              if (prefetched.data) {
                signal?.throwIfAborted();
                recordReads.setVersion(hit.record_id, hit.version_id, prefetched.data);
                hydratedRows[index] = toSearchRow(hit, source, prefetched.data);
              }
            } finally {
              if (signal) signal.removeEventListener("abort", abortVersion);
            }
          }
        }),
      );
    }
    signal?.throwIfAborted();
    const firstVersionError = versionErrors.find(Boolean);
    if (firstVersionError) throw firstVersionError;
    if (hits.length > 0 && resolvedCount === 0 && hydrationFailed)
      throw failure(503, "La recherche est momentanément indisponible. Réessayez.");
    const timing = parseServerTiming(response.serverTiming);
    const rows = hydratedRows.filter((value) =>
      value && !dropped(value.record.record_id) && ids.includes(value.record.source?.corpus_id));
    return {
      rows,
      ...(lowConfidence && rows.length ? { low_confidence: true } : {}),
      ...(excluded.length ? { excluded_corpora: excluded } : {}),
      retrieval_profile: response.data.retrieval_profile,
      // As many passages as asked: more documents may match.
      bounded: (response.data.items || []).length >= limit,
      ...(fallback ? { fallback } : {}),
      ...(Object.keys(timing).length ? { timing } : {}),
    };
  }

  // Every waiter can leave independently. The final one cancels the shared read.
  function readDetail(inFlight, id, path, signal) {
    return coalesce(inFlight, id, signal, DETAIL_READ_MS,
      (shared, timeout) => upstream(path, "GET", undefined, timeout, shared),
      DETAIL_READ_MS,
    );
  }

  // Blob metadata is content-addressed, so a successful read never changes.
  // Keep the most recent answers; a failed read is left out to be read again.
  async function readBlob(blob, signal) {
    signal.throwIfAborted();
    const cached = blobMetadata.get(blob);
    if (cached !== undefined) {
      blobMetadata.delete(blob);
      blobMetadata.set(blob, cached);
      return cached;
    }
    const response = await readDetail(blobsInFlight, blob, `/v0/blobs/${encodeURIComponent(blob)}`, signal)
      .catch(() => null);
    signal.throwIfAborted();
    if (response?.status !== 200 || response.data === undefined) return;
    blobMetadata.delete(blob);
    blobMetadata.set(blob, response.data);
    if (blobMetadata.size > MAX_BLOB_METADATA) blobMetadata.delete(blobMetadata.keys().next().value);
    return response.data;
  }

  // A Record's source identity, which never changes: read once, the latest kept.
  const sourcesInFlight = new Map();
  function rememberSource(recordId, source) {
    if (!recordId || !source?.corpus_id) return;
    sources.set(recordId, source);
  }
  function rememberSources(items) {
    if (!Array.isArray(items)) return;
    for (const item of items) {
      if (item?.withdrawn) {
        recordReads.dropRecord(item.record_id);
      } else rememberSource(item?.record_id, item?.source);
    }
  }
  async function sourceOf(record, signal, timeout = READ_TIMEOUT_MS) {
    signal?.throwIfAborted();
    const revision = recordReads.revision;
    const key = recordReads.flightKey(record);
    return coalesce(sourcesInFlight, key, signal, timeout, async (sharedSignal, sharedTimeout) => {
      const response = await upstream(`/v0/records/${encodeURIComponent(record)}`, "GET", undefined, sharedTimeout, sharedSignal);
      if (recordReads.droppedSince(record, revision)) return null;
      if ([403, 404].includes(response.status) || response.data?.withdrawn) {
        recordReads.dropRecord(record);
        return null;
      }
      if (response.status !== 200) throw failure(503, "Ces documents sont momentanément indisponibles. Réessayez.");
      sharedSignal.throwIfAborted();
      rememberSource(record, response.data.source);
      return response.data.source;
    });
  }

  // One count of field values, as the engine answers it.
  async function count(body, signal, modality) {
    const read = async (request) => {
      signal.throwIfAborted();
      const response = await upstream("/v0/facets", "POST", request, FACET_TIMEOUT_MS, signal);
      signal.throwIfAborted();
      return response;
    };
    let response = await read(modality === "all" ? body : { ...body, modality });
    if (modality !== "all" && response.status === 422 && ["invalid_schema", "invalid_query"].includes(rejectionCode(response))) {
      const metadata = withModalityPredicates(body.filter?.metadata || [], modality);
      response = await read({ ...body, filter: { ...body.filter, metadata } });
    }
    if (response.status === 422 && response.data?.code === "metadata_filter_unavailable")
      throw failure(
        422,
        "Un corpus choisi doit être reconstruit avant que ses valeurs soient comptées.",
        "metadata_filter_unavailable",
      );
    if (response.status === 422) throw failure(422, "Ce filtre n’est pas valide.");
    if (response.status !== 200) throw failure(503, "Les nombres sont momentanément indisponibles. Réessayez.");
    return response.data;
  }

  // The current Version of each listed Record, in order; withdrawn ones left out.
  async function hydrate(records, signal, remaining) {
    signal?.throwIfAborted();
    rememberSources(records);
    const shown = records.filter((r) => !r.withdrawn && r.current_version_id);
    if (!shown.length) return [];
    const readTimeout = () => {
      const ms = remaining(READ_TIMEOUT_MS);
      if (!ms) throw failure(503, "Ces documents sont momentanément indisponibles. Réessayez.");
      return ms;
    };
    const missing = shown
      .filter((r) => !recordReads.getVersion(r.record_id, r.current_version_id))
      .map((r) => ({ record_id: r.record_id, version_id: r.current_version_id, source: r.source }));
    const { absent } = missing.length ? await prefetch(missing, signal, readTimeout()) : { absent: new Set() };
    signal?.throwIfAborted();
    const out = [];
    const queue = [];
    for (let index = 0; index < shown.length; index++) {
      const record = shown[index];
      if (absent.has(record.record_id)) continue;
      const cached = recordReads.getVersion(record.record_id, record.current_version_id);
      if (cached) {
        out[index] = { record, version: cached };
        continue;
      }
      queue.push({ record, index });
    }
    if (queue.length > 0) {
      let queueHead = 0;
      await Promise.all(
        Array.from({ length: Math.min(HYDRATE_CONCURRENCY, queue.length) }, async () => {
          for (let next; !signal?.aborted && queueHead < queue.length && (next = queue[queueHead++]); ) {
            const data = await version(next.record.record_id, next.record.current_version_id, signal, readTimeout());
            if (data) out[next.index] = { record: next.record, version: data };
          }
        }),
      );
    }
    signal?.throwIfAborted();
    return out.filter(Boolean);
  }

  // A document as the list shows it: its title, text start, date and every field's values.
  function row({ record, version: data }, info) {
    const item = describe(record, data, data.accepted_at);
    const media = mergeMedia(item.media, record._hitMedia);
    if (media) item.media = media;
    const audio = describeAudio(data, record._audio, record._temporal, record._excerpt);
    if (audio) item.audio = audio;
    const metadata = {};
    for (const field of [...info.common, ...info.own]) {
      const values = fieldValues(data, field);
      if (values.length) metadata[field.name] = values;
    }
    // Its place among the Versions the demo read of it: 1 for the first.
    const known = history.of(record.record_id);
    const at = known.findIndex((v) => v.version_id === data.version_id);
    return {
      ...item,
      metadata,
      version: at >= 0 ? at + 1 : Math.max(1, known.length),
      ...(record._score !== undefined ? { score: record._score } : {}),
      ...(record._modality ? { modality: record._modality } : {}),
    };
  }

  async function parsePageParams(params) {
    const ids = await picked(params);
    const predicates = predicatesOf(params.get("metadata"));
    const modality = modalityOf(params.get("modality"));
    const query = (params.get("q") || "").trim();
    if (query.length > QUERY_CHARS) throw failure(422, "Cette recherche est trop longue.");
    const requestedProfiles = params.getAll("profile");
    const profile = requestedProfiles.length === 1 && SEARCH_PROFILES.has(requestedProfiles[0])
      ? requestedProfiles[0]
      : undefined;
    const rawLimit = params.get("limit");
    const limit = query && rawLimit !== null ? Number(rawLimit) : SEARCH_LIMIT;
    if (query && (!Number.isInteger(limit) || limit < 1 || limit > SEARCH_LIMIT))
      throw failure(422, "Ce nombre de résultats n’est pas valide.");
    return { ids, predicates, modality, query, profile, limit, cursor: params.get("cursor") };
  }

  function buildPage(data, infos, modality, signal) {
    const rows = data.rows;
    signal?.throwIfAborted();
    const mapped = rows.map((r) => row(r, infos.get(r.record.source?.corpus_id) || { common: COMMON_FIELDS, own: [] }));
    const page = {
      items: modality === "text"
        ? mapped.filter((item) => !isImageItem(item))
        : modality === "audio" ? mapped.filter((item) => item.audio) : mapped,
    };
    if (data.next_page_cursor) page.next_cursor = data.next_page_cursor;
    if (data.excluded_corpora?.length) page.excluded_corpora = data.excluded_corpora;
    if (data.retrieval_profile) page.retrieval_profile = data.retrieval_profile;
    if (data.bounded) page.bounded = true;
    if (data.low_confidence) page.low_confidence = true;
    if (data.fallback) page.fallback = data.fallback;
    if (data.timing) page.timing = data.timing;
    if (data?.[FROM_SEARCH_CACHE]) page[FROM_SEARCH_CACHE] = true;
    return page;
  }

  async function resolveSearchPage({ data, entry, fromCache }, infos, modality, signal) {
    const histRev = typeof history?.revision === "function" ? history.revision() : null;
    if (
      entry?.built &&
      histRev !== null &&
      entry.built.historyRev === histRev &&
      infosMatch(entry.built.infos, infos, entry.ids)
    ) {
      const page = fromCache
        ? (entry.built.cachedPage ??= { ...entry.built.page, [FROM_SEARCH_CACHE]: true })
        : entry.built.page;
      return { page, frames: entry.built.frames };
    }
    const page = buildPage(data, infos, modality, signal);
    if (entry && histRev !== null) {
      const built = {
        page,
        cachedPage: fromCache ? { ...page, [FROM_SEARCH_CACHE]: true } : null,
        infos,
        historyRev: histRev,
        frames: new Map(),
      };
      entry.built = built;
      return { page: fromCache ? built.cachedPage : page, frames: built.frames };
    }
    if (fromCache) page[FROM_SEARCH_CACHE] = true;
    return { page, frames: null };
  }

  function sseFrameFor(event, page, frames) {
    if (frames) {
      let frame = frames.get(event);
      if (!frame) {
        frame = `event: ${event}\ndata: ${JSON.stringify(page)}\n\n`;
        frames.set(event, frame);
      }
      return frame;
    }
    return `event: ${event}\ndata: ${JSON.stringify(page)}\n\n`;
  }

  // A page can wait for corpus descriptions or a previous SSE write after the
  // search finishes. Recheck it at delivery without altering a shared page.
  function visiblePage(page, revision) {
    const items = recordReads.visible(page.items, revision);
    if (items.length === page.items.length) return page;
    const visible = { ...page, items };
    if (!items.length) delete visible.low_confidence;
    return visible;
  }

  /**
   * GET /demo/explore/facets: fields and their bucket counts. Fast reads
   * may use engine snapshots or samples, and share a bounded SWR cache.
   */
  async function facets(params, signal, { waitForRefresh = false } = {}) {
    signal?.throwIfAborted();
    const ids = await raceAbort(picked(params), signal);
    signal?.throwIfAborted();
    const predicates = predicatesOf(params.get("metadata"));
    const modality = modalityOf(params.get("modality"));
    const accuracy = params.get("accuracy") || defaultAccuracy;
    if (!["exact", "fast"].includes(accuracy)) throw failure(422, "Cette précision de comptage n’est pas valide.");
    const field = params.get("field");
    const multiple = params.get("fields");
    const names = multiple === null ? (field ? [field] : []) : multiple.split(",");
    if ((multiple !== null && (params.has("field") || params.getAll("fields").length > 1)) ||
        names.length > FACET_FIELDS || new Set(names).size !== names.length ||
        names.some((name) => !FIELD.test(name)))
      throw failure(422, "Ce filtre n’est pas valide.");
    const timeline = !names.length || names.includes(TIMELINE_FIELD)
      ? { field: TIMELINE_FIELD, window: windowOf(params.get("window")) }
      : undefined;
    const read = async (sharedSignal) => {
      let fields = names.map((name) => commonFieldsByName.get(name));
      // A single corpus can override the type of a common field. The corpus
      // lookup uses its cached schema when available.
      if (ids.length === 1 || !names.length || fields.some((spec) => !spec)) {
        const infos = await Promise.all(ids.map((id) => corpus(id, sharedSignal)));
        fields = [...COMMON_FIELDS, ...(ids.length === 1 ? infos[0].own : [])];
        if (names.length) {
          const byName = new Map(fields.map((spec) => [spec.name, spec]));
          fields = names.map((name) => byName.get(name));
          if (fields.some((spec) => !spec)) throw failure(422, "Ce filtre n’est pas valide.");
        }
      }
      return countFacets({
        count: (body) => count(body, sharedSignal, modality),
        ids,
        fields,
        predicates,
        accuracy,
        timeline,
      });
    };
    if (accuracy === "exact") {
      // Unlike shared fast counts, exact reads have no in-flight cache
      // entry for dropCorpora to cancel. Tie them to the selected scope.
      const scope = recordReads.signal(ids, signal);
      scope.throwIfAborted();
      const value = await read(scope);
      scope.throwIfAborted();
      return value;
    }

    // The same set of fields shares a count, even when callers display it
    // in a different order.
    const ordered = (value) => {
      if (!names.length || value.fields.every((field, i) => field.field === names[i])) return value;
      const byName = new Map(value.fields.map((field) => [field.field, field]));
      return { ...value, fields: names.map((name) => byName.get(name)) };
    };
    const key = JSON.stringify([ids.toSorted(), modality, names.toSorted(), predicates, timeline]);
    const cached = facetCache.get(key);
    const age = cached ? Date.now() - cached.at : Infinity;
    const usable = age < FACET_STALE_MS;
    if (usable) {
      facetCache.delete(key);
      facetCache.set(key, cached);
      const freshMs = cached.value.approximate ? FACET_APPROX_FRESH_MS : FACET_FRESH_MS;
      if (age < freshMs) return ordered(cached.value);
    }
    const refresh = (waiter) => coalesce(facetsInFlight, key, waiter, FACET_TIMEOUT_MS, async (sharedSignal) => {
      const value = await read(sharedSignal);
      sharedSignal.throwIfAborted();
      facetCache.delete(key);
      facetCache.set(key, { at: Date.now(), value, ids });
      if (facetCache.size > MAX_FACET_CACHE) facetCache.delete(facetCache.keys().next().value);
      return value;
    }, FACET_TIMEOUT_MS);
    if (usable && !waitForRefresh) {
      if (!facetsInFlight.has(key)) refresh().catch(() => {});
      return ordered(cached.value);
    }
    return ordered(await refresh(signal));
  }

  return {
    /** GET /demo/corpora: the corpora the demo reads and their fields. */
    async corpora({ fresh = false, waitForCounts = false } = {}) {
      // A corpus the engine temporarily cannot describe is listed by id. An
      // explicit refresh resolves configured names immediately.
      const fallback = (id) => ({
        corpus_id: id,
        name: id === demo() ? "Espace démo" : id,
        demo: id === demo(),
        common: COMMON_FIELDS,
        own: [],
      });
      const ids = await readable({ fresh });
      const generation = corpusGeneration;
      let countsRefreshing = false;
      const items = await Promise.all(ids.map(async (id) => {
        const described = await corpus(id).catch((error) => (error.status === 404 ? null : fallback(id)));
        if (!described || generation !== corpusGeneration) return null;
        const stats = statsFor(id);
        if (waitForCounts) await stats.refresh;
        else if (stats.refresh) countsRefreshing = true;
        if (corpusStats.get(id) !== stats) return null;
        const hasImages = Date.now() < stats.until ? stats.has_images : undefined;
        return {
          ...described,
          documents: stats.documents,
          has_images: hasImages,
          has_images_until: hasImages === undefined ? undefined : stats.until,
        };
      }));
      if (generation !== corpusGeneration) return this.corpora({ fresh, waitForCounts });
      return { items: items.filter(Boolean), ...(countsRefreshing ? { counts_refreshing: true } : {}) };
    },
    /** GET /demo/explore: a page of documents, newest first, or a search's best (?q=). */
    async page(params, signal) {
      const revision = recordReads.revision;
      const { ids, predicates, modality, query, profile, limit, cursor } = await parsePageParams(params);
      signal = recordReads.signal(ids, signal);
      const dataPromise = query
        ? searchWithEntry(ids, predicates, query, modality, profile, limit, signal)
        : listing.list(ids, predicates, PAGE, cursor, modality, signal);
      const corporaController = new AbortController();
      const abortCorpora = () => corporaController.abort(signal.reason);
      if (signal) {
        if (signal.aborted) corporaController.abort(signal.reason);
        else signal.addEventListener("abort", abortCorpora, { once: true });
      }
      const corporaPromise = Promise.all(ids.map((id) =>
        corpus(id, corporaController.signal).catch((err) => {
          // Search can render hydrated hits with common fields while a describe is unavailable.
          if (!query || corporaController.signal.aborted || err.status === 404) throw err;
          return null;
        }),
      ));
      // Prevent unhandledRejection if search/list rejects before corporaPromise is awaited.
      corporaPromise.catch(() => {});
      let result;
      let infos;
      try {
        result = await dataPromise;
        infos = new Map((await corporaPromise).filter(Boolean).map((c) => [c.corpus_id, c]));
      } finally {
        if (signal) signal.removeEventListener("abort", abortCorpora);
        if (!infos) corporaController.abort();
      }
      const page = query
        ? (await resolveSearchPage(result, infos, modality, signal)).page
        : buildPage(result, infos, modality, signal);
      signal.throwIfAborted();
      return visiblePage(page, revision);
    },
    /**
     * GET /demo/explore/stream: progressive two-stage SSE search.
     * Validates parameters before invoking `onStart`, then streams:
     * - `fast` immediately when a distinct fast profile exists for a deep search
     * - `deep` once reranking completes (reusing cached versions/sources from fast)
     * - `done` when finished cleanly (including when deep fails after fast succeeded)
     * - `error` when no result could be emitted or the displayed scope was revoked
     */
    async stream(params, { onStart, onEvent, signal: clientSignal } = {}) {
      const revision = recordReads.revision;
      const { ids, predicates, modality, query, profile, limit, cursor } = await parsePageParams(params);
      const signal = recordReads.signal(ids, clientSignal);
      signal.throwIfAborted();
      onStart?.();
      if (signal.aborted) return;

      let delivered;
      const sendPage = (stage, page, frames) => {
        if (signal.aborted) return;
        delivered = visiblePage(page, revision);
        return onEvent?.(stage, delivered, sseFrameFor(stage, delivered, delivered === page ? frames : null));
      };
      const finish = (stage, degraded = false) => {
        if (clientSignal?.aborted) return;
        if (signal.aborted) return onEvent?.("error", serializeError(signal.reason));
        if (delivered && visiblePage(delivered, revision) !== delivered) {
          return onEvent?.("error", serializeError(failure(409, "Un document a été retiré. Réessayez.")));
        }
        return degraded
          ? onEvent?.("done", { stage, degraded }, DONE_FRAMES.fastDegraded)
          : onEvent?.("done", { stage }, DONE_FRAMES[stage]);
      };

      let corporaController;
      let abortCorpora;
      let corporaPromise;
      let infosPromise;
      let corporaSettled = false;
      const resolveCorpora = () => {
        if (infosPromise) return infosPromise;
        const fresh = peekFreshCorpora(ids);
        if (fresh) {
          corporaSettled = true;
          infosPromise = Promise.resolve(fresh);
          return infosPromise;
        }
        corporaController = new AbortController();
        abortCorpora = () => corporaController.abort(signal.reason);
        if (signal.aborted) abortCorpora();
        else signal.addEventListener("abort", abortCorpora, { once: true });
        corporaPromise = Promise.all(ids.map((id) =>
          corpus(id, corporaController.signal).catch((err) => {
            if (!query || corporaController.signal.aborted || err.status === 404) throw err;
            return null;
          }),
        ));
        corporaPromise.catch(() => {});
        infosPromise = corporaPromise.then((list) => {
          corporaSettled = true;
          return new Map(list.filter(Boolean).map((c) => [c.corpus_id, c]));
        });
        return infosPromise;
      };

      let fastController;
      let deepController;
      let abortStages;
      try {
        let profileList;
        try {
          profileList = query ? await loadProfiles(signal) : [];
        } catch (error) {
          if (clientSignal?.aborted) return;
          await onEvent?.("error", serializeError(error));
          return;
        }
        const plan = query ? resolveProgressiveProfiles(profileList, profile) : null;

        if (!plan) {
          // Start corpus metadata resolution concurrently with search/list.
          resolveCorpora().catch(() => {});
          try {
            const stage = profile === "fast" ? "fast" : "deep";
            if (query) {
              const result = await searchWithEntry(ids, predicates, query, modality, profile, limit, signal);
              const infos = await resolveCorpora();
              const { page, frames } = await resolveSearchPage(result, infos, modality, signal);
              await sendPage(stage, page, frames);
            } else {
              const data = await listing.list(ids, predicates, PAGE, cursor, modality, signal);
              const infos = await resolveCorpora();
              const page = buildPage(data, infos, modality, signal);
              await sendPage(stage, page, null);
            }
            await finish(stage);
          } catch (error) {
            if (clientSignal?.aborted) return;
            await onEvent?.("error", serializeError(error));
          }
          return;
        }

        // If deep is already warm in cache (including under default when default aliases deep),
        // emit the cached deep frame directly without firing any upstream fast or deep search.
        const cachedDeepEntry = findWarmDeepEntry(ids, predicates, query, modality, plan, limit);
        if (cachedDeepEntry) {
          try {
            const infos = await resolveCorpora();
            const { page: deepPage, frames } = await resolveSearchPage(
              { data: cachedDeepEntry.value, entry: cachedDeepEntry, fromCache: true },
              infos,
              modality,
              signal,
            );
            await sendPage("deep", deepPage, frames);
            await finish("deep");
          } catch (error) {
            if (clientSignal?.aborted) return;
            await onEvent?.("error", serializeError(error));
          }
          return;
        }

        // Start corpus metadata resolution concurrently with both search stages.
        resolveCorpora().catch(() => {});

        fastController = new AbortController();
        deepController = new AbortController();
        abortStages = () => {
          fastController.abort(signal.reason);
          deepController.abort(signal.reason);
        };
        if (signal.aborted) abortStages();
        else signal.addEventListener("abort", abortStages, { once: true });

        // Share confirmed record sources between fast and deep passes of this stream.
        const sharedSources = new Map();
        const runStage = async (stageProfile, stageSignal) => {
          const result = await searchWithEntry(
            ids,
            predicates,
            query,
            modality,
            stageProfile,
            limit,
            stageSignal,
            sharedSources,
          );
          const infos = await resolveCorpora();
          return resolveSearchPage(result, infos, modality, stageSignal);
        };

        let emittedFast = false;
        let emittedDeep = false;
        let fastError = null;
        let deepError = null;
        // Serialize SSE writes so fast and deep frames never interleave out of order.
        let writeChain = Promise.resolve();
        const emit = (event, page, frames) => {
          writeChain = writeChain.then(() => sendPage(event, page, frames));
          return writeChain;
        };

        const fastPromise = runStage(plan.fast, fastController.signal).then(
          async ({ page: fastPage, frames }) => {
            if (signal.aborted || emittedDeep) return;
            emittedFast = true;
            await emit("fast", fastPage, frames);
          },
          (error) => {
            fastError = error;
          },
        );

        const deepPromise = runStage(plan.deep, deepController.signal).then(
          async ({ page: deepPage, frames }) => {
            if (signal.aborted) return;
            emittedDeep = true;
            // Deep beat fast: cancel fast immediately so we never regress from deep to fast.
            if (!emittedFast && !fastController.signal.aborted) {
              fastController.abort(new Error("superseded by deep"));
            }
            await emit("deep", deepPage, frames);
          },
          (error) => {
            deepError = error;
          },
        );

        await Promise.all([fastPromise, deepPromise]);
        await writeChain;
        if (clientSignal?.aborted) return;

        if (emittedDeep) {
          await finish("deep");
        } else if (emittedFast && ![403, 409].includes(deepError?.status)) {
          // A transient failure can keep fast results. Lost access cannot.
          await finish("fast", true);
        } else {
          await onEvent?.("error", serializeError(signal.aborted ? signal.reason : (deepError || fastError)));
        }
      } finally {
        if (abortCorpora) signal.removeEventListener("abort", abortCorpora);
        if (abortStages) signal.removeEventListener("abort", abortStages);
        if (corporaController && !corporaSettled) corporaController.abort();
      }
    },
    facets,
    warmDefaultFacets(signal) {
      return facets(new URLSearchParams({
        corpora: ALL_CORPORA,
        fields: DEFAULT_FACET_FIELDS.join(","),
        accuracy: "fast",
      }), signal, { waitForRefresh: true });
    },
    /** Invalidate scope-dependent Explorer caches. */
    dropCorpora(ids) {
      corpusGeneration++;
      searchCacheGeneration++;
      for (const id of ids) {
        corpora.delete(id);
        corporaInFlight.get(id)?.controller.abort(failure(403, "Corpus non autorisé."));
        corporaInFlight.delete(id);
        corpusStats.delete(id);
      }
      router.dropCorpora(ids);
      listing.dropCorpora(ids);
      for (const [key, cached] of facetCache) {
        if (cached.ids.some((id) => ids.has(id))) facetCache.delete(key);
      }
      abortCorpusReads(facetsInFlight, ids);
      for (const [key, cached] of searchCache) {
        if (cached.ids.some((id) => ids.has(id))) searchCache.delete(key);
      }
      abortCorpusReads(searchInFlight, ids);
    },
    /**
     * GET /demo/explore/records/{id}: the Record, its current Version, the
     * Versions the demo read, its corpus's fields and its source files'
     * descriptions (the engine serves no file's bytes).
     */
    async record(id, clientSignal) {
      const revision = recordReads.revision;
      const key = recordReads.flightKey(id);
      const response = await readDetail(recordsInFlight, key, `/v0/records/${encodeURIComponent(id)}`, clientSignal);
      clientSignal?.throwIfAborted();
      if (recordReads.droppedSince(id, revision)) throw failure(404, "Document introuvable.");
      if (response.status >= 500) throw failure(503, "Ce document est momentanément indisponible. Réessayez.");
      const record = response.data;
      if ([403, 404].includes(response.status) || record?.withdrawn) {
        recordReads.dropRecord(id);
      }
      if (response.status !== 200 || record?.withdrawn || !(await readable()).includes(record.source?.corpus_id) ||
          recordReads.droppedSince(id, revision))
        throw failure(404, "Document introuvable.");
      const signal = recordReads.signal([record.source.corpus_id], clientSignal);
      signal.throwIfAborted();
      rememberSource(id, record.source);
      const readVersion = async () => {
        const current = record.current_version_id ? await version(id, record.current_version_id, signal) : null;
        const reads = await Promise.all(
          (current?.provenance?.source_blob_ids || []).slice(0, MAX_BLOBS).map((blob) => readBlob(blob, signal)),
        );
        return { current, blobs: reads.filter((data) => data !== undefined) };
      };
      const [{ current, blobs }, info] = await Promise.all([readVersion(), corpus(record.source.corpus_id, signal)]);
      signal.throwIfAborted();
      if (recordReads.droppedSince(id, revision)) throw failure(404, "Document introuvable.");
      // The current Version heads the history, even one read long ago.
      if (current) history.note(id, current.version_id, current.accepted_at);
      return {
        record,
        version: current,
        versions: history.of(id).reverse(),
        corpus: info,
        blobs,
      };
    },
  };
}
