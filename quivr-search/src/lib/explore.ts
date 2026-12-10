// The Explorer through the demo facade (explore.mjs): documents of the
// corpora picked, newest first or as a search ranks them, narrowed by
// metadata; the values each field offers and the timeline; and one document
// with all it holds. The view's state lives in the address (THE-1204).
import { APIError, readJSON, request, resolveSearchProfile } from "./search.ts";
import { diffWords } from "./diff.ts";
import type { AudioInfo } from "./audio.ts";
import type { FeedItem } from "./feed";
import type { Corpus, Exclusion, Field } from "./corpora";
import type { Availability, SearchProfile, SearchResponse } from "../types";

export type Scalar = string | number | boolean;

export interface ExploreItem extends FeedItem {
  /** Each field's values in the document's current Version, by filter name. */
  metadata: Record<string, Scalar[]>;
  /** Its place among the Versions the demo read of it: 1 for the first. */
  version?: number;
  /** Similarity / relevance score when returned by search. */
  score?: number;
  /** Winning hit modality ("text" | "image" | …) when returned by search. */
  modality?: string;
  /** The audio the Version carries, and the passage a search matched in it. */
  audio?: AudioInfo;
}

export interface ExplorePage {
  items: ExploreItem[];
  next_cursor?: string;
  excluded_corpora?: Exclusion[];
  retrieval_profile?: SearchResponse["retrieval_profile"];
  /** A search that reached its bound: more documents may match. */
  bounded?: boolean;
  /** Deep search abstained and returned its closest fast hits. */
  low_confidence?: boolean;
  /** Fallback strategy used when all corpora rejected modality filtering. */
  fallback?: string;
  /** Parsed engine Server-Timing phase durations (ms) for searches, when reported. */
  timing?: Record<string, number>;
}

export type Interval = "day" | "month" | "year";

export interface Facet {
  field: string;
  type: Field["type"];
  /**
   * A date field's step: its values are periods ("2026", "2026-10",
   * "2026-10-05") in time order. Other fields' come most frequent first.
   */
  interval?: Interval;
  values: { value: Scalar; count: number }[];
}

export interface Facets {
  fields: Facet[];
  /** The corpora the active filters leave out, as the engine reports them. */
  excluded_corpora?: Exclusion[];
  /** The dated documents every filter keeps. */
  total?: number;
  /**
   * When the oldest of the corpora's stored counts that answered was taken
   * (RFC 3339): each corpus's counts are exact as of its own, and refresh
   * while they are read.
   */
  as_of?: string;
  /** The counts are estimates from a sample of the documents. */
  approximate?: boolean;
}

/** How exactly a count is wanted: quickly, possibly stored or estimated, or exactly. */
export type Accuracy = "fast" | "exact";

/** A predicate on a field, as the engine takes it. */
export interface MetadataFilter {
  field: string;
  any_of?: Scalar[];
  gte?: string;
  lte?: string;
}

export interface Part {
  key: string;
  parent_key?: string;
  role: string;
  content: { kind: "text"; text: string } | { kind: "blob"; blob_id: string; media_type: string };
}

export interface VersionDetail {
  record_id: string;
  version_id: string;
  accepted_at?: string;
  manifest: { parts: Part[] };
  extensions?: Record<string, { schema_version?: string; data?: unknown }>;
  provenance?: {
    source_blob_ids?: string[];
    producer?: string;
    producer_version?: string;
  };
  availability: Availability;
}

export interface Blob {
  blob_id: string;
  size_bytes: number;
  sha256: string;
  media_type: string;
}

export interface RecordDetail {
  record: {
    record_id: string;
    source: { corpus_id: string; namespace: string; record_key: string };
    withdrawn: boolean;
    current_version_id?: string;
  };
  version: VersionDetail | null;
  /** The Versions the demo read of this document, newest first. */
  versions: { version_id: string; accepted_at?: string }[];
  corpus: Corpus;
  blobs: Blob[];
}

/**
 * What is picked in each facet, by field: values as the address keeps them,
 * or one period for a date; typed for the engine by predicatesOf.
 */
export type Selection = Record<string, string[]>;

/** A year, a month or a day, in UTC: "2026", "2026-10", "2026-10-05". */
export const PERIOD = /^\d{4}(-(0[1-9]|1[0-2])(-(0[1-9]|[12]\d|3[01]))?)?$/;

/** A period as the instants that bound it, in UTC. */
export function periodBounds(period: string) {
  const [year, month = 1, day = 1] = period.split("-").map(Number);
  // Date.UTC would read the years 0–99 as 1900–1999.
  const utc = (y: number, m: number, d: number) => new Date(0).setUTCFullYear(y, m, d);
  const next =
    period.length === 4
      ? utc(year + 1, 0, 1)
      : period.length === 7
        ? utc(year, month, 1)
        : utc(year, month - 1, day + 1);
  return {
    gte: new Date(utc(year, month - 1, day)).toISOString(),
    lte: new Date(next - 1).toISOString(),
  };
}

/** The field the timeline counts and its range filters. */
export const TIMELINE_FIELD = "metadata.published_at";

/** A span of whole periods, both included: two days, two months or two years. */
export interface Range {
  from: string;
  to: string;
}

/** A range as the instants that bound it, in UTC. */
export const rangeBounds = ({ from, to }: Range) => ({ gte: periodBounds(from).gte, lte: periodBounds(to).lte });

/** A value as the engine takes it for a field of this type. */
const typed = (value: Scalar, type?: Field["type"]): Scalar =>
  type === "number" && typeof value === "string" && value.trim() && !Number.isNaN(Number(value))
    ? Number(value)
    : type === "boolean" && typeof value === "string"
      ? value === "true"
      : value;

/** The content variant served by the streaming part content proxy. */
export type ContentVariant = "thumbnail" | "preview" | "original";

/** Proxy URL for a Blob Part's content bytes (`thumbnail`, `preview`, or `original`). */
export const partContentUrl = (
  recordId: string,
  versionId: string,
  partKey: string,
  variant: ContentVariant = "thumbnail",
) =>
  `/demo/explore/records/${encodeURIComponent(recordId)}/versions/${encodeURIComponent(versionId)}/parts/${encodeURIComponent(partKey)}/content?variant=${variant}`;

export type Modality = "all" | "text" | "image" | "audio";

/** Modes ranked by relevance unless the reader asks for the most recent. */
const ranked = (modality?: Modality) => modality === "image" || modality === "audio";

/**
 * The engine's predicates for what is picked: a value list per field, one
 * period for another date field, and the timeline's range. The mode is not
 * a predicate here: it goes to the facade as `?modality=` (`fetchExplore`,
 * `fetchFacets`), which searches images with the engine's native
 * `filter.modalities` and scopes texts, browsing and counts by
 * `metadata.source_type`, keeping a source type picked as is.
 */
export function predicatesOf(selection: Selection, types: Map<string, Field["type"]>, range?: Range) {
  const out = Object.entries(selection)
    // A field of unknown type cannot be filtered on yet, and a date value
    // that is not a period cannot bound one: both are left out.
    .filter(
      ([field, values]) =>
        values.length &&
        field !== TIMELINE_FIELD &&
        types.has(field) &&
        (types.get(field) !== "datetime" || PERIOD.test(String(values[0]))),
    )
    .map(([field, values]): MetadataFilter =>
      types.get(field) === "datetime"
        ? { field, ...periodBounds(String(values[0])) }
        : { field, any_of: values.map((v) => typed(v, types.get(field))) },
    );
  if (range) out.push({ field: TIMELINE_FIELD, ...rangeBounds(range) });
  return out.sort((a, b) => a.field.localeCompare(b.field));
}

export type Sort = "recent" | "relevance";
export type ExplorerProfile = "fast" | "deep";
type SearchTarget = ExplorerProfile | "default";

/** The Explorer can switch modes when the engine offers two distinct profiles. */
export function explorerProfiles(profiles: SearchProfile[]) {
  const deep = resolveSearchProfile(profiles, "deep");
  if (deep?.provider.kind !== "plugin") return;
  const defaultIsDeep = resolveSearchProfile(profiles, "default") === deep;
  const fast = resolveSearchProfile(profiles, "fast");
  const fastTarget = fast && fast !== deep ? "fast" : "default";
  if (fastTarget === "default" && defaultIsDeep) return;
  return {
    targets: { fast: fastTarget, deep: "deep" },
    defaultMode: defaultIsDeep ? "deep" : "fast",
  } as const;
}

/** What the Explorer shows, as its address keeps it. */
export interface ExplorerState {
  q: string;
  selection: Selection;
  range?: Range;
  /** The span the timeline shows, when narrowed to it. */
  window?: Range;
  sort: Sort;
  /** The document in the preview. */
  selected: string | null;
  /** Optional modality filter (`"image"` | `"text"` | `"audio"`; omitted when `"all"`). */
  modality?: Modality;
  profile?: ExplorerProfile;
}

// A period that names a real day: "2026-02-31" does not.
const real = (period: string) => periodBounds(period).gte.slice(0, period.length) === period;

const rangeOf = (raw: string | null): Range | undefined => {
  const [from, to, ...rest] = (raw || "").split("..");
  return !rest.length &&
    from &&
    to &&
    PERIOD.test(from) &&
    PERIOD.test(to) &&
    from.length === to.length &&
    real(from) &&
    real(to) &&
    from <= to
    ? { from, to }
    : undefined;
};

/** The Explorer's state from its address. */
export function readState(params: URLSearchParams): ExplorerState {
  const selection: Selection = {};
  for (const pick of params.getAll("f")) {
    const at = pick.indexOf(":");
    if (at <= 0) continue;
    const field = pick.slice(0, at);
    const value = pick.slice(at + 1);
    if (!value || field === TIMELINE_FIELD) continue;
    const values = (selection[field] ||= []);
    if (!values.includes(value)) values.push(value);
  }
  const rawModality = params.get("modality");
  const modality: Modality | undefined =
    rawModality === "image" || rawModality === "text" || rawModality === "audio" ? rawModality : undefined;
  const defaultSort: Sort = ranked(modality) ? "relevance" : "recent";
  const rawSort = params.get("sort");
  const sort: Sort = rawSort === "relevance" || rawSort === "recent" ? rawSort : defaultSort;
  const profile = params.get("profile");
  return {
    q: params.get("q") || "",
    selection,
    range: rangeOf(params.get("range")),
    window: rangeOf(params.get("window")),
    sort,
    selected: params.get("selected"),
    ...(modality ? { modality } : {}),
    ...(profile === "fast" || profile === "deep" ? { profile } : {}),
  };
}

/** The address of a state, defaults left out. */
export function writeState(state: ExplorerState, defaultMode?: ExplorerProfile) {
  const p = new URLSearchParams();
  if (state.q) p.set("q", state.q);
  for (const [field, values] of Object.entries(state.selection))
    for (const value of values) p.append("f", `${field}:${value}`);
  if (state.range) p.set("range", `${state.range.from}..${state.range.to}`);
  if (state.window) p.set("window", `${state.window.from}..${state.window.to}`);
  const defaultSort: Sort = ranked(state.modality) ? "relevance" : "recent";
  if (state.sort !== defaultSort) p.set("sort", state.sort);
  if (state.selected) p.set("selected", state.selected);
  if (state.modality === "image" || state.modality === "text" || state.modality === "audio")
    p.set("modality", state.modality);
  if (state.profile && state.profile !== defaultMode) p.set("profile", state.profile);
  return p;
}

const query = (corpora: string[], predicates: MetadataFilter[], extra: Record<string, string> = {}) => {
  const params = new URLSearchParams({ corpora: corpora.join(","), ...extra });
  if (predicates.length) params.set("metadata", JSON.stringify(predicates));
  return params;
};

// The facade returns a single bounded page of search results. Only
// browsing uses a cursor, so a cursor request never carries search options.
type ExploreRequest = { modality?: Modality } & (
  | { cursor: string; q?: never; profile?: never; limit?: never }
  | { cursor?: never; q?: string; profile?: SearchTarget; limit?: never }
  | { cursor?: never; q: string; profile?: SearchTarget; limit?: number }
);

export const fetchExplore = (
  corpora: string[],
  predicates: MetadataFilter[],
  { cursor, q, modality, profile, limit }: ExploreRequest,
  signal?: AbortSignal,
) =>
  request<ExplorePage>(
    `/demo/explore?${query(corpora, predicates, {
      ...(cursor ? { cursor } : {}),
      ...(q ? { q, ...(profile ? { profile } : {}), ...(limit !== undefined ? { limit: String(limit) } : {}) } : {}),
      ...(modality === "image" || modality === "text" || modality === "audio" ? { modality } : {}),
    })}`,
    undefined,
    signal,
    "GET",
    q ? 40_000 : 35_000,
  );

export type ExploreStage = "fast" | "deep";

export interface StreamExploreCallbacks {
  onStage?: (stage: ExploreStage, page: ExplorePage) => void;
}

const STREAM_SEARCH_TIMEOUT_MS = 40_000;

function streamApiError(
  status: number,
  data?: { code?: string; message?: string; retryable?: boolean; field?: string },
) {
  if (data?.code === "demo_corpus_changed" && typeof location !== "undefined") location.reload();
  return new APIError(
    status,
    data?.code === "query_too_long"
      ? "Cette requête est trop longue. Raccourcissez-la."
      : data?.code === "unsupported_search"
        ? "La recherche par sens est indisponible. Réessayez par mots-clés."
        : typeof data?.message === "string" && data.message
          ? data.message
          : "La demande a échoué.",
    data?.retryable === true,
    typeof data?.code === "string" ? data.code : "",
    typeof data?.field === "string" ? data.field : "",
  );
}

function parseSSEBlock(block: string): { event: string; data: string } | null {
  let event = "message";
  const dataLines: string[] = [];
  for (const rawLine of block.split("\n")) {
    if (!rawLine || rawLine.startsWith(":")) continue;
    const colon = rawLine.indexOf(":");
    const field = colon === -1 ? rawLine : rawLine.slice(0, colon);
    let value = colon === -1 ? "" : rawLine.slice(colon + 1);
    if (value.startsWith(" ")) value = value.slice(1);
    if (field === "event") event = value;
    else if (field === "data") dataLines.push(value);
  }
  if (!dataLines.length) return null;
  return { event, data: dataLines.join("\n") };
}

/**
 * Progressive two-stage SSE search over `GET /demo/explore/stream`.
 * Emits `fast` results as soon as they arrive and `deep` once reranked,
 * falling back seamlessly to `fetchExplore` JSON when SSE is unavailable.
 */
export async function streamExplore(
  corpora: string[],
  predicates: MetadataFilter[],
  opts: { q: string; modality?: Modality; profile?: SearchTarget; limit?: number },
  callbacks: StreamExploreCallbacks = {},
  signal?: AbortSignal,
): Promise<ExplorePage> {
  if (signal) {
    // Match request(): give effect cleanup a microtask to cancel a discarded read.
    await Promise.resolve();
    signal.throwIfAborted();
  }
  const path = `/demo/explore/stream?${query(corpora, predicates, {
    q: opts.q,
    ...(opts.profile ? { profile: opts.profile } : {}),
    ...(opts.limit !== undefined ? { limit: String(opts.limit) } : {}),
    ...(opts.modality === "image" || opts.modality === "text" || opts.modality === "audio"
      ? { modality: opts.modality }
      : {}),
  })}`;
  let detach = () => {};
  const deadline = AbortSignal.timeout(STREAM_SEARCH_TIMEOUT_MS);
  let combined: AbortSignal = deadline;
  if (signal && typeof AbortSignal.any === "function") {
    combined = AbortSignal.any([signal, deadline]);
  } else if (signal) {
    const controller = new AbortController();
    const abort = () => controller.abort(signal.reason);
    const expire = () => controller.abort(deadline.reason);
    signal.addEventListener("abort", abort, { once: true });
    deadline.addEventListener("abort", expire, { once: true });
    detach = () => {
      signal.removeEventListener("abort", abort);
      deadline.removeEventListener("abort", expire);
    };
    combined = controller.signal;
  }

  let response: Response;
  try {
    response = await fetch(path, {
      method: "GET",
      headers: { Accept: "text/event-stream" },
      signal: combined,
    });
  } catch (error) {
    detach();
    if (signal?.aborted) throw error;
    throw new APIError(503, "Connexion interrompue. Réessayez dans un instant.", true);
  }

  // Seamless fallback to JSON when the endpoint is absent or mocked without SSE.
  if (response.status === 404 || response.status === 405 || response.status === 501) {
    detach();
    void response.body?.cancel().catch(() => {});
    return fetchExplore(corpora, predicates, opts, signal);
  }

  if (!response.ok) {
    let data: { code?: string; message?: string; retryable?: boolean; field?: string } | undefined;
    try {
      data = await readJSON(response);
    } catch {
      // Non-JSON error body: preserve HTTP status below.
    } finally {
      detach();
    }
    if (signal?.aborted) signal.throwIfAborted();
    if (data) throw streamApiError(response.status, data);
    const retryable = response.status === 408 || response.status === 429 || response.status >= 500;
    throw new APIError(
      response.status,
      retryable ? "Connexion interrompue. Réessayez dans un instant." : "La demande a échoué.",
      retryable,
    );
  }

  const contentType = response.headers.get("content-type")?.split(";", 1)[0].trim().toLowerCase();
  if (contentType !== "text/event-stream" || !response.body) {
    detach();
    void response.body?.cancel().catch(() => {});
    return fetchExplore(corpora, predicates, opts, signal);
  }

  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  let latest: ExplorePage | undefined;
  let sawDeep = false;
  let done = false;
  let streamError: APIError | undefined;

  const handleFrame = (event: string, rawData: string) => {
    if (signal?.aborted) return;
    if (event === "fast" || event === "deep") {
      const page = JSON.parse(rawData) as ExplorePage;
      if (event === "fast" && sawDeep) return;
      if (event === "deep") sawDeep = true;
      latest = page;
      callbacks.onStage?.(event, page);
    } else if (event === "done") {
      done = true;
    } else if (event === "error") {
      const payload = JSON.parse(rawData) as {
        status?: number;
        code?: string;
        message?: string;
        retryable?: boolean;
        field?: string;
      };
      streamError = streamApiError(payload.status ?? 503, payload);
    }
  };

  const drainBuffer = (flush: boolean) => {
    if (buffer.includes("\r")) buffer = buffer.replace(/\r\n/g, "\n");
    let start = 0;
    for (;;) {
      const sep = buffer.indexOf("\n\n", start);
      if (sep === -1) break;
      const block = buffer.slice(start, sep);
      start = sep + 2;
      if (!block.trim()) continue;
      const frame = parseSSEBlock(block);
      if (frame) handleFrame(frame.event, frame.data);
      if (done || streamError) {
        buffer = "";
        return;
      }
    }
    if (flush) {
      const tail = start === 0 ? buffer : buffer.slice(start);
      buffer = "";
      if (tail.trim()) {
        const frame = parseSSEBlock(tail);
        if (frame) handleFrame(frame.event, frame.data);
      }
    } else if (start > 0) {
      buffer = buffer.slice(start);
    }
  };

  try {
    while (!done && !streamError) {
      const { value, done: eof } = await reader.read();
      if (signal?.aborted) signal.throwIfAborted();
      if (value) {
        buffer += decoder.decode(value, { stream: true });
        drainBuffer(false);
      }
      if (eof) {
        buffer += decoder.decode();
        drainBuffer(true);
        break;
      }
    }
  } catch (error) {
    if (signal?.aborted) throw error;
    // If fast results were already painted, keep them cleanly instead of wiping the view.
    if (latest) return latest;
    throw new APIError(503, "Connexion interrompue. Réessayez dans un instant.", true);
  } finally {
    detach();
    void reader.cancel().catch(() => {});
    reader.releaseLock();
  }

  if (signal?.aborted) signal.throwIfAborted();
  if (streamError && !latest) throw streamError;
  if (latest) return latest;
  throw new APIError(503, "Connexion interrompue. Réessayez dans un instant.", true);
}

function sameScalarList(a: Scalar[] | undefined, b: Scalar[] | undefined): boolean {
  if (a === b) return true;
  if (!a || !b || a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false;
  return true;
}

function sameMetadata(a: Record<string, Scalar[]>, b: Record<string, Scalar[]>): boolean {
  if (a === b) return true;
  const aKeys = Object.keys(a);
  const bKeys = Object.keys(b);
  if (aKeys.length !== bKeys.length) return false;
  for (const key of aKeys) {
    if (!Object.hasOwn(b, key) || !sameScalarList(a[key], b[key])) return false;
  }
  return true;
}

function sameMedia(a: ExploreItem["media"], b: ExploreItem["media"]): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  return (
    a.part_key === b.part_key &&
    a.media_type === b.media_type &&
    a.blob_id === b.blob_id &&
    a.width === b.width &&
    a.height === b.height
  );
}

function sameAudio(a: ExploreItem["audio"], b: ExploreItem["audio"]): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  return (
    a.part_key === b.part_key &&
    a.media_type === b.media_type &&
    a.duration_ms === b.duration_ms &&
    a.language === b.language &&
    a.segments === b.segments &&
    a.speakers === b.speakers &&
    a.match?.start_ms === b.match?.start_ms &&
    a.match?.end_ms === b.match?.end_ms &&
    a.match?.text === b.match?.text
  );
}

/**
 * True when two ExploreItem payloads render identically in the wire list and
 * preview (ignoring transient ranking scores that change between fast/deep).
 * Ignoring `score` is safe because progressive SSE currently applies only to
 * text/parallel modes (not PhotoGrid score badges).
 */
export function sameExploreItem(a: ExploreItem, b: ExploreItem): boolean {
  if (a === b) return true;
  return (
    a.record_id === b.record_id &&
    a.version_id === b.version_id &&
    a.corpus_id === b.corpus_id &&
    a.namespace === b.namespace &&
    a.title === b.title &&
    a.excerpt === b.excerpt &&
    a.received_at === b.received_at &&
    a.published_at === b.published_at &&
    a.link === b.link &&
    a.updated_at === b.updated_at &&
    a.previous_version_id === b.previous_version_id &&
    a.version === b.version &&
    a.modality === b.modality &&
    sameMedia(a.media, b.media) &&
    sameAudio(a.audio, b.audio) &&
    sameMetadata(a.metadata, b.metadata)
  );
}

/**
 * Reuses stable `ExploreItem` references across progressive `fast` -> `deep`
 * SSE updates so memoized rows avoid re-rendering and unchanged top-N lists
 * keep the exact previous `items` array reference.
 */
export function reconcileExplorePage(previous: ExplorePage | null, next: ExplorePage): ExplorePage {
  if (!previous || !previous.items.length || !next.items.length) return next;
  const prevItems = previous.items;
  const nextItems = next.items;
  const prevById = new Map<string, ExploreItem>();
  for (const item of prevItems) prevById.set(item.record_id, item);

  let sameOrder = prevItems.length === nextItems.length;
  let reusedAny = false;
  const merged = new Array<ExploreItem>(nextItems.length);
  for (let i = 0; i < nextItems.length; i++) {
    const incoming = nextItems[i];
    const existing = prevById.get(incoming.record_id);
    if (existing && sameExploreItem(existing, incoming)) {
      merged[i] = existing;
      reusedAny = true;
      if (sameOrder && prevItems[i] !== existing) sameOrder = false;
    } else {
      merged[i] = incoming;
      sameOrder = false;
    }
  }
  if (sameOrder) return { ...next, items: prevItems };
  if (reusedAny) return { ...next, items: merged };
  return next;
}

export interface PageLead {
  byDate?: string;
  byRank?: string;
}

/**
 * Keeps the auto-previewed lead record from `fast` anchored across a `deep`
 * update whenever that record is still present in the refined list.
 */
export function preserveStageLead(
  previous: PageLead | null | undefined,
  next: PageLead,
  items: ExploreItem[],
): PageLead {
  if (!previous) return next;
  const ids = new Set(items.map((item) => item.record_id));
  return {
    byDate: previous.byDate && ids.has(previous.byDate) ? previous.byDate : next.byDate,
    byRank: previous.byRank && ids.has(previous.byRank) ? previous.byRank : next.byRank,
  };
}

// An exact count may take the engine 25 s, and the
// facade chains a few; a fast one answers within seconds.
export const fetchFacets = (
  corpora: string[],
  predicates: MetadataFilter[],
  window: Range | undefined,
  { field, fields, accuracy, modality }: (
    { field: string; fields?: never } | { field?: never; fields: string[] }
  ) & { accuracy: Accuracy; modality?: Modality },
  signal?: AbortSignal,
) => {
  const bounds = window && rangeBounds(window);
  return request<Facets>(
    `/demo/explore/facets?${query(corpora, predicates, {
      ...(field === undefined ? { fields: fields.join(",") } : { field }),
      accuracy,
      ...(bounds ? { window: `${bounds.gte},${bounds.lte}` } : {}),
      // Textes and Audio count their own documents; the gallery counts no text field.
      ...(modality === "text" || modality === "audio" ? { modality } : {}),
    })}`,
    undefined,
    signal,
    "GET",
    accuracy === "fast" ? 30000 : 90000,
  );
};

export const fetchRecordDetail = (id: string, signal?: AbortSignal) =>
  request<RecordDetail>(`/demo/explore/records/${encodeURIComponent(id)}`, undefined, signal);

// Reusable French locale formatters hoisted to module scope so hot render
// paths avoid allocating Intl formatters on every call.
const periodMonthFormat = new Intl.DateTimeFormat("fr-FR", { month: "long", year: "numeric", timeZone: "UTC" });
const periodDayFormat = new Intl.DateTimeFormat("fr-FR", { day: "numeric", month: "long", year: "numeric", timeZone: "UTC" });
const shortMonthYearFormat = new Intl.DateTimeFormat("fr-FR", { month: "short", year: "numeric", timeZone: "UTC" });
const shortMonthFormat = new Intl.DateTimeFormat("fr-FR", { month: "short", timeZone: "UTC" });
const shortDayYearFormat = new Intl.DateTimeFormat("fr-FR", { day: "numeric", month: "short", year: "numeric", timeZone: "UTC" });
const shortDayFormat = new Intl.DateTimeFormat("fr-FR", { day: "numeric", month: "short", timeZone: "UTC" });
const shortFallbackYearFormat = new Intl.DateTimeFormat("fr-FR", { year: "numeric", timeZone: "UTC" });
const shortFallbackFormat = new Intl.DateTimeFormat("fr-FR", { timeZone: "UTC" });
const ageDateFormat = new Intl.DateTimeFormat("fr-FR");
const dateTimeFormat = new Intl.DateTimeFormat("fr-FR", { dateStyle: "long", timeStyle: "short" });
const countFormat = new Intl.NumberFormat("fr-FR");
const decimal1Format = new Intl.NumberFormat("fr-FR", { maximumFractionDigits: 1 });
const decimal4Format = new Intl.NumberFormat("fr-FR", { maximumFractionDigits: 4 });

const formatUtcPeriod = (period: string, formatter: Intl.DateTimeFormat) => {
  const at = Date.parse(`${period.length === 7 ? `${period}-01` : period}T00:00:00Z`);
  return Number.isNaN(at) ? "Invalid Date" : formatter.format(at);
};

/** "2026", "octobre 2026" or "5 octobre 2026" for a period. */
export const periodLabel = (period: string) =>
  period.length === 4 ? period : formatUtcPeriod(period, period.length === 7 ? periodMonthFormat : periodDayFormat);

/** A period, short: "2026", "oct. 2026", "5 oct. 2026"; the year left out on request. */
export function shortPeriod(period: string, withYear = true) {
  if (period.length === 4) return period;
  const formatter =
    period.length === 7
      ? withYear
        ? shortMonthYearFormat
        : shortMonthFormat
      : period.length === 10
        ? withYear
          ? shortDayYearFormat
          : shortDayFormat
        : withYear
          ? shortFallbackYearFormat
          : shortFallbackFormat;
  return formatUtcPeriod(period, formatter);
}

/** "3 – 5 oct. 2026", "sept. – oct. 2026", or one period alone. */
export function rangeLabel({ from, to }: Range) {
  if (from === to) return shortPeriod(from);
  // Two days of one month name it once: "3 – 5 oct. 2026".
  if (from.length === 10 && from.slice(0, 7) === to.slice(0, 7)) return `${Number(from.slice(8))} – ${shortPeriod(to)}`;
  return `${shortPeriod(from, from.slice(0, 4) !== to.slice(0, 4))} – ${shortPeriod(to)}`;
}

/** "12 400" for a count. */
export const countLabel = (n: number) => countFormat.format(n);

/** The earliest of instants written in RFC 3339, compared as instants. */
export const earliest = (instants: string[]) =>
  instants.filter((t) => !Number.isNaN(Date.parse(t))).sort((a, b) => Date.parse(a) - Date.parse(b))[0];

/** A count, marked "≈" when it is an estimate. */
export const estimateLabel = (n: number, approximate?: boolean) => `${approximate ? "≈ " : ""}${countLabel(n)}`;

/**
 * How long ago stored counts were taken: "à l’instant", "il y a 4 min",
 * "il y a 2 h"; nothing for a date that cannot be read.
 */
export function ageLabel(asOf: string, now = Date.now()) {
  const taken = Date.parse(asOf);
  if (Number.isNaN(taken)) return "";
  const minutes = Math.floor((now - taken) / 60000);
  if (minutes < 1) return "à l’instant";
  if (minutes < 60) return `il y a ${minutes} min`;
  const hours = Math.floor(minutes / 60);
  return hours < 24 ? `il y a ${hours} h` : `le ${ageDateFormat.format(taken)}`;
}

const languages = new Intl.DisplayNames(["fr"], { type: "language", fallback: "code" });

/** A value as a facet or the metadata table shows it: a language by its name. */
export function valueLabel(value: Scalar, type?: Field["type"], field?: string) {
  if (typeof value === "boolean") return value ? "Oui" : "Non";
  if (field === "metadata.language" && typeof value === "string")
    try {
      return languages.of(value) || value;
    } catch {
      return value;
    }
  if (type === "datetime" && typeof value === "string") {
    if (PERIOD.test(value)) return periodLabel(value);
    const at = Date.parse(value);
    if (!Number.isNaN(at)) return dateTimeFormat.format(at);
  }
  return String(value);
}

/** "12,4 Ko" for a size in bytes. */
export function sizeLabel(bytes: number) {
  if (bytes < 1024) return `${bytes} o`;
  const units = ["Ko", "Mo", "Go"];
  let n = bytes / 1024;
  let i = 0;
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024;
    i += 1;
  }
  return `${decimal1Format.format(n)} ${units[i]}`;
}

export const fetchVersion = (record: string, version: string, signal?: AbortSignal) =>
  request<VersionDetail>(
    `/v0/records/${encodeURIComponent(record)}/versions/${encodeURIComponent(version)}`,
    undefined,
    signal,
  );

/** The value at a JSON Pointer (RFC 6901) in a document, or undefined. */
export function pointerValue(doc: unknown, pointer: string): unknown {
  if (!pointer.startsWith("/")) return undefined;
  let at = doc;
  for (const raw of pointer.slice(1).split("/")) {
    const key = raw.replace(/~1/g, "/").replace(/~0/g, "~");
    if (at === null || typeof at !== "object" || !Object.hasOwn(at, key)) return undefined;
    at = (at as Record<string, unknown>)[key];
  }
  return at;
}

/** A field's values in a Version, as scalars: an array field gives each element. */
export function fieldValues(version: VersionDetail, field: Field): Scalar[] {
  const value = pointerValue(version, field.source_pointer);
  const list = Array.isArray(value) ? value : value === undefined || value === null ? [] : [value];
  return list.filter((v): v is Scalar => ["string", "number", "boolean"].includes(typeof v));
}

export interface ImageCamera {
  make?: string;
  model?: string;
  lens?: string;
}

export interface ImageExposure {
  f_number?: number;
  exposure_time_s?: number;
  iso?: number;
  focal_length_mm?: number;
}

export interface ImageLocation {
  sublocation?: string;
  city?: string;
  state?: string;
  country?: string;
}

/** Structured facts from the `image-metadata.image` extension (v1). */
export interface ImageMetadata {
  width?: number;
  height?: number;
  format?: string;
  exif_orientation?: number;
  camera?: ImageCamera;
  exposure?: ImageExposure;
  location?: ImageLocation;
  captured_at?: string;
  title?: string;
  headline?: string;
  caption?: string;
  keywords?: string[];
  creator?: string[];
  credit?: string;
  source?: string;
  copyright?: string;
}

const asRecord = (value: unknown): Record<string, unknown> | null =>
  value !== null && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null;
const nonEmpty = (value: unknown): string | undefined =>
  typeof value === "string" && value.trim() ? value.trim() : undefined;
const positiveNum = (value: unknown): number | undefined =>
  typeof value === "number" && Number.isFinite(value) && value > 0 ? value : undefined;
const stringList = (value: unknown): string[] | undefined => {
  if (!Array.isArray(value)) return undefined;
  const items = value.map(nonEmpty).filter((v): v is string => !!v);
  return items.length ? items : undefined;
};

/** The Version's primary image Blob Part, if any. */
export function imagePartOf(version: VersionDetail | null | undefined) {
  const parts = version?.manifest?.parts || [];
  return (
    parts.find(
      (p): p is Part & { content: { kind: "blob"; blob_id: string; media_type: string } } =>
        p.content.kind === "blob" && p.role === "image",
    ) ||
    parts.find(
      (p): p is Part & { content: { kind: "blob"; blob_id: string; media_type: string } } =>
        p.content.kind === "blob" && p.content.media_type.toLowerCase().startsWith("image/"),
    )
  );
}

/** Structured EXIF/IPTC facts from `version.extensions["image-metadata.image"].data`. */
export function imageMetadataOf(version: VersionDetail | null | undefined): ImageMetadata | null {
  const raw = asRecord(version?.extensions?.["image-metadata.image"]?.data);
  if (!raw) return null;
  const out: ImageMetadata = {};
  const width = positiveNum(raw.width);
  const height = positiveNum(raw.height);
  const format = nonEmpty(raw.format);
  const orientation = positiveNum(raw.exif_orientation);
  if (width !== undefined) out.width = width;
  if (height !== undefined) out.height = height;
  if (format) out.format = format;
  if (orientation !== undefined) out.exif_orientation = orientation;

  const camRaw = asRecord(raw.camera);
  if (camRaw) {
    const camera: ImageCamera = {};
    const make = nonEmpty(camRaw.make);
    const model = nonEmpty(camRaw.model);
    const lens = nonEmpty(camRaw.lens);
    if (make) camera.make = make;
    if (model) camera.model = model;
    if (lens) camera.lens = lens;
    if (Object.keys(camera).length) out.camera = camera;
  }

  const expRaw = asRecord(raw.exposure);
  if (expRaw) {
    const exposure: ImageExposure = {};
    const fNumber = positiveNum(expRaw.f_number);
    const timeS = positiveNum(expRaw.exposure_time_s);
    const iso = positiveNum(expRaw.iso);
    const focal = positiveNum(expRaw.focal_length_mm);
    if (fNumber !== undefined) exposure.f_number = fNumber;
    if (timeS !== undefined) exposure.exposure_time_s = timeS;
    if (iso !== undefined) exposure.iso = Math.round(iso);
    if (focal !== undefined) exposure.focal_length_mm = focal;
    if (Object.keys(exposure).length) out.exposure = exposure;
  }

  const locRaw = asRecord(raw.location);
  if (locRaw) {
    const location: ImageLocation = {};
    const sublocation = nonEmpty(locRaw.sublocation);
    const city = nonEmpty(locRaw.city);
    const state = nonEmpty(locRaw.state);
    const country = nonEmpty(locRaw.country);
    if (sublocation) location.sublocation = sublocation;
    if (city) location.city = city;
    if (state) location.state = state;
    if (country) location.country = country;
    if (Object.keys(location).length) out.location = location;
  }

  const capturedAt = nonEmpty(raw.captured_at);
  const title = nonEmpty(raw.title);
  const headline = nonEmpty(raw.headline);
  const caption = nonEmpty(raw.caption);
  const keywords = stringList(raw.keywords);
  const creator = stringList(raw.creator);
  const credit = nonEmpty(raw.credit);
  const source = nonEmpty(raw.source);
  const copyright = nonEmpty(raw.copyright);
  if (capturedAt) out.captured_at = capturedAt;
  if (title) out.title = title;
  if (headline) out.headline = headline;
  if (caption) out.caption = caption;
  if (keywords) out.keywords = keywords;
  if (creator) out.creator = creator;
  if (credit) out.credit = credit;
  if (source) out.source = source;
  if (copyright) out.copyright = copyright;

  return Object.keys(out).length ? out : null;
}

const shortNumber = (n: number) =>
  Number.isInteger(n) ? String(n) : decimal1Format.format(n);

function formatExposureTime(seconds: number) {
  if (seconds < 1) {
    const denom = Math.round(1 / seconds);
    if (denom >= 2 && Math.abs(seconds - 1 / denom) / seconds < 0.01) {
      return `1/${denom} s`;
    }
  }
  return `${decimal4Format.format(seconds)} s`;
}

/** Structured EXIF/IPTC facts formatted as `[label, value]` pairs for display. */
export function imageFactRows(meta: ImageMetadata, { includeKeywords = false } = {}): [string, string][] {
  const rows: [string, string][] = [];
  if (meta.width && meta.height) {
    rows.push(["Dimensions", `${countLabel(meta.width)} × ${countLabel(meta.height)} px`]);
  }
  if (meta.format) {
    rows.push(["Format", meta.format.toUpperCase()]);
  }
  if (meta.camera) {
    const { make, model, lens } = meta.camera;
    const body =
      make && model
        ? model.toLowerCase().startsWith(make.toLowerCase())
          ? model
          : `${make} ${model}`
        : model || make || "";
    const cameraText = [body, lens].filter(Boolean).join(" · ");
    if (cameraText) rows.push(["Appareil", cameraText]);
  }
  if (meta.exposure) {
    const { focal_length_mm, f_number, exposure_time_s, iso } = meta.exposure;
    const parts: string[] = [];
    if (focal_length_mm !== undefined) parts.push(`${shortNumber(focal_length_mm)} mm`);
    if (f_number !== undefined) parts.push(`f/${shortNumber(f_number)}`);
    if (exposure_time_s !== undefined) {
      parts.push(formatExposureTime(exposure_time_s));
    }
    if (iso !== undefined) parts.push(`ISO ${iso}`);
    if (parts.length) rows.push(["Exposition", parts.join(" · ")]);
  }
  if (meta.captured_at) {
    rows.push(["Prise de vue", valueLabel(meta.captured_at, "datetime")]);
  }
  if (meta.location) {
    const loc = [meta.location.sublocation, meta.location.city, meta.location.state, meta.location.country]
      .filter(Boolean)
      .join(", ");
    if (loc) rows.push(["Lieu", loc]);
  }
  if (meta.creator?.length) rows.push(["Auteur", meta.creator.join(", ")]);
  if (meta.credit) rows.push(["Crédit", meta.credit]);
  if (meta.source) rows.push(["Source", meta.source]);
  if (meta.copyright) rows.push(["Droits", meta.copyright]);
  if (includeKeywords && meta.keywords?.length) rows.push(["Mots-clés", meta.keywords.join(", ")]);
  return rows;
}

/** Structured common editorial metadata from `version.extensions["quivr.metadata"].data`. */
export interface CommonMetadata {
  language?: string;
  published_at?: string;
  source?: string;
  source_type?: string;
  author?: string[];
  place?: string[];
  country?: string[];
  subjects?: string[];
  tags?: string[];
}

export function commonMetadataOf(version: VersionDetail | null | undefined): CommonMetadata | null {
  const raw = asRecord(version?.extensions?.["quivr.metadata"]?.data);
  if (!raw) return null;
  const out: CommonMetadata = {};
  const language = nonEmpty(raw.language);
  const publishedAt = nonEmpty(raw.published_at);
  const source = nonEmpty(raw.source);
  const sourceType = nonEmpty(raw.source_type);
  const author = stringList(raw.author);
  const place = stringList(raw.place);
  const country = stringList(raw.country);
  const subjects = stringList(raw.subjects);
  const tags = stringList(raw.tags);
  if (language) out.language = language;
  if (publishedAt) out.published_at = publishedAt;
  if (source) out.source = source;
  if (sourceType) out.source_type = sourceType;
  if (author) out.author = author;
  if (place) out.place = place;
  if (country) out.country = country;
  if (subjects) out.subjects = subjects;
  if (tags) out.tags = tags;
  return Object.keys(out).length ? out : null;
}

/** Editorial metadata facts from `quivr.metadata` formatted as `[label, value]` pairs. */
export function commonMetadataFactRows(meta: CommonMetadata): [string, string][] {
  const rows: [string, string][] = [];
  if (meta.published_at) {
    rows.push(["Publication", valueLabel(meta.published_at, "datetime")]);
  }
  if (meta.author?.length) {
    rows.push(["Auteur", meta.author.join(", ")]);
  }
  const locationParts: string[] = [];
  const seenLocation = new Set<string>();
  for (const part of [...(meta.place || []), ...(meta.country || [])]) {
    const key = part.toLowerCase();
    if (!seenLocation.has(key)) {
      seenLocation.add(key);
      locationParts.push(part);
    }
  }
  if (locationParts.length) {
    rows.push(["Lieu", locationParts.join(", ")]);
  }
  if (meta.language) {
    rows.push(["Langue", valueLabel(meta.language, undefined, "metadata.language")]);
  }
  if (meta.source) {
    rows.push(["Source", meta.source]);
  }
  if (meta.subjects?.length) {
    rows.push(["Sujets", meta.subjects.join(", ")]);
  }
  if (meta.tags?.length) {
    rows.push(["Mots-clés", meta.tags.join(", ")]);
  }
  return rows;
}

/** Filename extracted from a Record's source key, used as fallback title for untitled images. */
export function filenameFrom(recordKey?: string) {
  if (!recordKey) return "";
  const clean = recordKey.trim().split(/[?#]/, 1)[0];
  const last = clean.split(/[/\\]+/).filter(Boolean).at(-1) || "";
  try {
    return decodeURIComponent(last).replace(/\s+/g, " ").trim();
  } catch {
    return last.replace(/\s+/g, " ").trim();
  }
}

/** Total search duration (ms) from Server-Timing phases, or undefined when empty. */
export function searchTimingMs(timing?: Record<string, number>): number | undefined {
  if (!timing) return undefined;
  const entries = Object.entries(timing).filter(
    ([, ms]) => typeof ms === "number" && Number.isFinite(ms) && ms >= 0,
  );
  if (!entries.length) return undefined;
  const total = timing.total ?? timing.app;
  if (typeof total === "number" && Number.isFinite(total) && total >= 0) return Math.round(total);
  return Math.round(entries.reduce((sum, [, ms]) => sum + ms, 0));
}

/** Phase-by-phase tooltip summary of a search response's Server-Timing map. */
export function formatTimingDetail(timing?: Record<string, number>): string {
  if (!timing) return "";
  return Object.entries(timing)
    .filter(([, ms]) => typeof ms === "number" && Number.isFinite(ms) && ms >= 0)
    .map(([phase, ms]) => `${phase} : ${decimal1Format.format(ms)} ms`)
    .join(" · ");
}

/**
 * A Version's title and readable texts, the HTML it was cut from left out.
 * Captions (`role === "caption"`) and raw technical metadata blobs
 * (`role === "metadata"`) are returned separately so callers can render
 * captions cleanly and omit raw metadata dumps when structured EXIF/IPTC
 * facts are displayed.
 */
export function textsOf(version: VersionDetail) {
  const parts = version.manifest.parts.filter(
    (p): p is Part & { content: { kind: "text"; text: string } } =>
      p.content.kind === "text" && p.role !== "source_html" && !!p.content.text.trim(),
  );
  const title = parts.find((p) => p.role === "title");
  const rest = parts.filter((p) => p !== title).map((p) => ({ key: p.key, role: p.role, text: p.content.text }));
  return {
    title: title?.content.text.trim() || "",
    texts: rest.filter((p) => p.role !== "caption" && p.role !== "metadata"),
    captions: rest.filter((p) => p.role === "caption"),
    metadata: rest.filter((p) => p.role === "metadata"),
  };
}

/** How many words a Version's title, captions and texts hold. */
export function wordCount(version: VersionDetail) {
  const { title, captions, texts } = textsOf(version);
  return [title, ...captions.map((c) => c.text), ...texts.map((t) => t.text)]
    .join(" ")
    .split(/\s+/)
    .filter(Boolean).length;
}

/**
 * What changed from one Version to the next, in a line: "titre corrigé ·
 * +2 §", "texte retouché (3 mots)", or "sans changement de texte".
 */
export function changeSummary(before: VersionDetail, after: VersionDetail) {
  const a = textsOf(before);
  const b = textsOf(after);
  const bodyA = [...a.captions, ...a.texts];
  const bodyB = [...b.captions, ...b.texts];
  const out: string[] = [];
  if (a.title.trim() !== b.title.trim()) out.push("titre corrigé");
  const paragraphs = bodyB.length - bodyA.length;
  if (paragraphs) out.push(`${paragraphs > 0 ? "+" : "−"}${Math.abs(paragraphs)} §`);
  else {
    // Words replaced count once: the larger of those added and removed.
    const changes = diffWords(bodyA.map((t) => t.text).join("\n\n"), bodyB.map((t) => t.text).join("\n\n"));
    const words = (kind: string) =>
      changes.filter((c) => c.kind === kind).reduce((n, c) => n + c.text.split(/\s+/).filter(Boolean).length, 0);
    const changed = Math.max(words("added"), words("removed"));
    if (changed) out.push(`texte retouché (${changed} mot${changed > 1 ? "s" : ""})`);
  }
  return out.join(" · ") || "sans changement de texte";
}

const PERIOD_LENGTH: Record<Interval, number> = { year: 4, month: 7, day: 10 };

// Beyond this many periods, the bars are those counted, without the gaps.
const MAX_BARS = 400;

/**
 * The periods between two, both included, at one step: "2026-09",
 * "2026-10"…; undefined when there would be more than MAX_BARS.
 */
export function periodsBetween(first: string, last: string, interval: Interval) {
  const out: string[] = [];
  const at = new Date(`${first.padEnd(10, "-01").slice(0, 10)}T00:00:00Z`);
  const length = PERIOD_LENGTH[interval];
  for (;;) {
    const period = at.toISOString().slice(0, length);
    out.push(period);
    if (period >= last) return out;
    if (out.length >= MAX_BARS) return undefined;
    if (interval === "year") at.setUTCFullYear(at.getUTCFullYear() + 1);
    else if (interval === "month") at.setUTCMonth(at.getUTCMonth() + 1);
    else at.setUTCDate(at.getUTCDate() + 1);
  }
}

/** A range's first and last periods at another step: its days, months or years. */
export const rangeAt = (range: Range, interval: Interval): Range => ({
  from: periodBounds(range.from).gte.slice(0, PERIOD_LENGTH[interval]),
  to: periodBounds(range.to).lte.slice(0, PERIOD_LENGTH[interval]),
});

/** Whether a period and a range share an instant. */
export function overlaps(period: string, range: Range) {
  const p = periodBounds(period);
  const r = rangeBounds(range);
  return p.gte <= r.lte && r.gte <= p.lte;
}
