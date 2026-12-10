import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { browserFacetCache, clearFacetCache, type CachedFacet } from "../../lib/facetCache.ts";
import { APIError } from "../../lib/search.ts";
import { fetchFacets, TIMELINE_FIELD, type Facets, type MetadataFilter, type Modality, type Range } from "../../lib/explore.ts";

// Requests one view runs at once: the engine admits eight counts per instance.
const AT_ONCE = 3;
const FAST_BATCH_SIZE = 3;
// Filter values per corpus set change slowly: keep them for the session's
// working time, bounded. The timeline's counts follow every filter and expire sooner.
const CACHE_KEYS = 200;
// Leave room for the BFF's 15-minute stale window within a 32-minute budget.
const OPTIONS_FRESH_MS = 17 * 60_000;
const TIMELINE_FRESH_MS = 20_000;
// How often the age of the timeline's stored counts is read again.
const AGE_TICK_MS = 30000;

/** The time now, read again every 30 s while `active`, for the timeline's age. */
export function useNow(active: boolean) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!active) return;
    setNow(Date.now());
    const timer = setInterval(() => setNow(Date.now()), AGE_TICK_MS);
    return () => clearInterval(timer);
  }, [active]);
  return now;
}

/** One field's values, and the scope (`key`) they were read for. */
export interface FieldCount extends Partial<Facets> {
  key: string;
  /** Whether these values were read for the scope shown now. */
  current: boolean;
  /** Why the last read failed; the values last read stay shown. */
  error?: string;
}

/** What one field is read for. */
export interface Scope {
  key: string;
  corpora: string[];
  field: string;
  predicates: MetadataFilter[];
  window?: Range;
  modality?: Modality;
  /** Common fields read for the corpora alone share one request. */
  shared: boolean;
}

/**
 * What a field is read for. The sidebar's filters only list the values a
 * corpus set offers, so they are read once per corpus set: a filter ticked,
 * another mode or another span asks for nothing. A date field keeps its own
 * period, which picks the step it zooms to. The timeline follows every filter.
 */
export function scopeOf(
  corpora: string[],
  field: string,
  predicates: MetadataFilter[],
  window: Range | undefined,
  modality: Modality | undefined,
): Scope {
  if (field === TIMELINE_FIELD) {
    const mode = modality === "text" || modality === "audio" ? modality : undefined;
    return {
      key: JSON.stringify(["timeline", corpora, predicates, window || null, mode || null]),
      corpora,
      field,
      predicates,
      window,
      modality: mode,
      shared: false,
    };
  }
  const own = predicates.filter((p) => p.field === field && p.any_of === undefined);
  return {
    key: JSON.stringify(["options", corpora, field, own]),
    corpora,
    field,
    predicates: own,
    shared: !own.length && field.startsWith("metadata."),
  };
}

/** Where the engine's reads go; a test supplies its own deterministic reader. */
export type FetchFacets = typeof fetchFacets;

export interface FacetCountsEngineOptions {
  /** Reads uncached facet values. Defaults to the demo facade. */
  read?: FetchFacets;
  /** The clock used for cache freshness. Defaults to `Date.now`. */
  now?: () => number;
  /** Called after stored counts or errors change. */
  onChange?: () => void;
  /** Called when a read is refused because the session ended. */
  onUnauthorized?: () => void;
  /**
   * How long to wait before dispatching new uncached reads, so rapid scope
   * changes (a search query or filter clicks settling) coalesce into one read.
   * `0` dispatches at once, preserving the sidebar's existing behaviour.
   */
  settleMs?: number;
}

/**
 * The facet cache and its dispatch queue, without React. The hook below wires
 * it to render state; tests drive it directly with a deterministic reader and
 * clock. Pausing keeps stored values visible, stops new uncached reads (and
 * `refineExact` work, should a caller add it) while a text search owns the
 * engine, and resumes the queue when the search settles.
 */
export class FacetCountsEngine {
  cache: Map<string, CachedFacet>;
  errors = new Map<string, string>();
  // Requests under way, by scope key, and the reads waiting for a slot. A
  // batch maps each of its fields to its one controller: `running` holds the
  // requests themselves, so a batch of three fields takes one slot, not three.
  inflight = new Map<string, AbortController>();
  running = new Set<AbortController>();
  queue: Scope[] = [];
  // The last values shown per field, for the corpora shown, while new ones load.
  shown = new Map<string, FieldCount>();
  scopes: Scope[] = [];
  enabled = false;
  paused = false;
  disposed = false;
  corporaKey = "";
  settleTimer: ReturnType<typeof setTimeout> | undefined;
  settleMs: number;
  read: FetchFacets;
  now: () => number;
  onChange: () => void;
  onUnauthorized: () => void;

  constructor(options: FacetCountsEngineOptions = {}) {
    this.read = options.read || fetchFacets;
    this.cache = this.read === fetchFacets ? browserFacetCache : new Map();
    this.now = options.now || Date.now;
    this.onChange = options.onChange || (() => {});
    this.onUnauthorized = options.onUnauthorized || (() => {});
    this.settleMs = options.settleMs || 0;
  }

  setSettleMs(ms: number) {
    if (ms === this.settleMs) return;
    this.settleMs = ms;
    if (this.settleTimer !== undefined) this.cancelSettle();
    if (!this.disposed && this.enabled && !this.paused && this.queue.length) this.schedule();
  }

  fresh(scope: Scope) {
    const hit = this.cache.get(scope.key);
    return !!hit && this.now() - hit.at < (scope.field === TIMELINE_FIELD ? TIMELINE_FRESH_MS : OPTIONS_FRESH_MS);
  }

  cancelSettle() {
    if (this.settleTimer === undefined) return;
    clearTimeout(this.settleTimer);
    this.settleTimer = undefined;
  }

  schedule() {
    this.cancelSettle();
    if (this.settleMs <= 0) {
      this.pump();
      return;
    }
    this.settleTimer = setTimeout(() => {
      this.settleTimer = undefined;
      this.pump();
    }, this.settleMs);
  }

  /** Drops the dimmed fallback values when the corpora shown change. */
  prepare(corporaKey: string) {
    if (this.corporaKey === corporaKey) return;
    this.corporaKey = corporaKey;
    this.shown.clear();
  }

  /** Keeps queued/under-way reads that the scopes shown still want. */
  prune() {
    const wanted = new Set(this.scopes.map((s) => s.key));
    this.queue = this.queue.filter((s) => wanted.has(s.key));
    for (const [key, controller] of [...this.inflight]) {
      if (wanted.has(key)) continue;
      // A batch still serving a wanted field keeps going.
      const shared = [...this.inflight].some(([k, c]) => c === controller && wanted.has(k));
      if (!shared) {
        controller.abort();
        this.running.delete(controller);
      }
      this.inflight.delete(key);
    }
  }

  enqueue() {
    for (const s of this.scopes) {
      if (this.fresh(s) || this.errors.has(s.key) || this.inflight.has(s.key)) continue;
      if (this.queue.some((q) => q.key === s.key)) continue;
      this.queue.push(s);
    }
  }

  /** Stops this view's timers and reads; stored values stay for a remount. */
  stop() {
    this.cancelSettle();
    for (const c of this.running) c.abort();
    this.inflight.clear();
    this.running.clear();
    this.queue = [];
  }

  /**
   * Applies the scopes shown and whether reads may run. Cached values are
   * untouched, so they keep rendering while `paused`; resume drains the queue.
   */
  setScopes(scopes: Scope[], { enabled, paused, corporaKey }: { enabled: boolean; paused: boolean; corporaKey: string }) {
    if (this.disposed) return;
    const resumed = this.paused && !paused;
    this.scopes = scopes;
    this.enabled = enabled;
    this.paused = paused;
    this.prepare(corporaKey);
    this.cancelSettle();
    if (!enabled) {
      this.stop();
      return;
    }
    this.prune();
    if (paused) return;
    this.enqueue();
    if (!this.queue.length) return;
    // Resume drains queued reads at once; ordinary scope changes settle first.
    if (resumed) this.pump();
    else this.schedule();
  }

  retry() {
    this.errors.clear();
    this.onChange();
  }

  pump() {
    this.cancelSettle();
    if (this.disposed || !this.enabled || this.paused ||
        (this.read === fetchFacets && this.cache !== browserFacetCache)) return;
    while (this.running.size < AT_ONCE && this.queue.length) {
      const first = this.queue.shift()!;
      const batch = [first];
      if (first.shared) {
        for (let i = 0; i < this.queue.length && batch.length < FAST_BATCH_SIZE;) {
          const next = this.queue[i];
          if (next.shared && next.corpora.join(",") === first.corpora.join(",")) {
            batch.push(...this.queue.splice(i, 1));
          } else i++;
        }
      }
      const controller = new AbortController();
      this.running.add(controller);
      for (const s of batch) this.inflight.set(s.key, controller);
      const read =
        batch.length === 1
          ? this.read(first.corpora, first.predicates, first.window, { field: first.field, accuracy: "fast", modality: first.modality }, controller.signal)
          : this.read(first.corpora, [], undefined, { fields: batch.map((s) => s.field), accuracy: "fast" }, controller.signal);
      read
        .then((data) => {
          if (controller.signal.aborted ||
              (this.read === fetchFacets && this.cache !== browserFacetCache)) return;
          for (const s of batch) {
            const value = batch.length === 1 ? data : { ...data, fields: data.fields.filter((f) => f.field === s.field) };
            this.cache.delete(s.key);
            this.cache.set(s.key, { at: this.now(), data: value });
            this.errors.delete(s.key);
          }
          while (this.cache.size > CACHE_KEYS) {
            const oldest = this.cache.keys().next();
            if (oldest.done) break;
            this.cache.delete(oldest.value);
          }
        })
        .catch((e) => {
          if (controller.signal.aborted ||
              (this.read === fetchFacets && this.cache !== browserFacetCache)) return;
          if (e instanceof APIError && e.status === 401) {
            // Signed out: every read stops and nothing read stays.
            this.stop();
            if (this.read === fetchFacets) clearFacetCache();
            else this.cache.clear();
            this.errors.clear();
            this.shown.clear();
            this.onUnauthorized();
            this.onChange();
            return;
          }
          const message = e instanceof APIError ? e.message : "Les filtres ne s’affichent pas.";
          for (const s of batch) this.errors.set(s.key, message);
        })
        .finally(() => {
          this.running.delete(controller);
          for (const s of batch) if (this.inflight.get(s.key) === controller) this.inflight.delete(s.key);
          if (!controller.signal.aborted) {
            this.onChange();
            this.pump();
          }
        });
    }
  }

  /** The values shown: those read for the scope shown, else the last values read for the same corpora. */
  countsFor(scopes: Scope[]) {
    const out = new Map<string, FieldCount>();
    for (const s of scopes) {
      const hit = this.cache.get(s.key);
      const error = this.errors.get(s.key);
      if (hit) {
        const count: FieldCount = { ...hit.data, key: s.key, current: true, ...(error ? { error } : {}) };
        this.shown.set(s.field, count);
        out.set(s.field, count);
        continue;
      }
      const last = this.shown.get(s.field);
      if (last) out.set(s.field, { ...last, current: false, ...(error ? { error } : { error: undefined }) });
      else if (error) out.set(s.field, { key: s.key, current: false, error });
    }
    return out;
  }

  /** Stops every read and timer, and releases values owned by this engine. */
  dispose() {
    if (this.disposed) return;
    this.disposed = true;
    this.stop();
    if (this.read !== fetchFacets) this.cache.clear();
    this.errors.clear();
    this.shown.clear();
  }
}

/**
 * The values each filter offers, read fast once per corpus set and kept in
 * memory; no exact recount ever follows. Fields shown later join the reads.
 * A `401` clears everything and signs out; `retry` asks again for what failed.
 * `paused` keeps stored values on screen but holds new uncached reads until the
 * active text search settles.
 */
export function useFacetCounts({
  corpora,
  predicates,
  window,
  modality,
  fields,
  enabled,
  paused = false,
  settleMs = 0,
  onUnauthorized,
}: {
  corpora: string[];
  predicates: MetadataFilter[];
  window?: Range;
  /** The mode shown: only the timeline counts by mode. */
  modality?: Modality;
  fields: string[];
  enabled: boolean;
  /** Hold new uncached reads while a search owns the engine; cached values stay. */
  paused?: boolean;
  /** Debounce new reads so rapid search/filter changes coalesce. Defaults to none. */
  settleMs?: number;
  onUnauthorized: () => void;
}) {
  const [version, setVersion] = useState(0);
  const [attempt, setAttempt] = useState(0);
  const bump = useCallback(() => setVersion((v) => v + 1), []);
  const unauthorized = useRef(onUnauthorized);
  unauthorized.current = onUnauthorized;

  const corporaKey = corpora.join(",");
  const timelineOn = fields.includes(TIMELINE_FIELD);
  // Only the timeline depends on the filters, the span and the mode.
  const timelineKey = timelineOn
    ? JSON.stringify([predicates, window || null, modality === "text" || modality === "audio" ? modality : null])
    : "";
  const ownPeriods = JSON.stringify(predicates.filter((p) => p.any_of === undefined && fields.includes(p.field)));
  const fieldsKey = fields.join("\n");
  const scopes = useMemo(
    () => fields.map((field) => scopeOf(corpora, field, predicates, window, modality)),
    // Each scope's key names what it depends on; the keys above hold them.
    [corporaKey, fieldsKey, timelineKey, ownPeriods],
  );

  const store = useMemo(() => new FacetCountsEngine({
    onChange: bump,
    onUnauthorized: () => unauthorized.current(),
  }), [bump, browserFacetCache]);

  useEffect(() => {
    store.setSettleMs(settleMs);
  }, [store, settleMs]);

  useEffect(() => {
    store.setScopes(scopes, { enabled, paused, corporaKey });
  }, [store, scopes, enabled, paused, attempt, corporaKey]);

  useEffect(() => () => store.stop(), [store]);

  /** Asks again for what failed. */
  const retry = useCallback(() => {
    store.retry();
    setAttempt((n) => n + 1);
  }, [store]);

  // The values shown: those read for the scope shown, else the last values
  // read for the same corpora, dimmed while new ones load.
  store.prepare(corporaKey);
  const counts = useMemo(() => store.countsFor(scopes), [store, scopes, version, attempt]);

  return { counts, retry };
}
