import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { APIError } from "../../lib/search";
import { fetchFacets, TIMELINE_FIELD, type Facets, type MetadataFilter, type Modality, type Range } from "../../lib/explore";

// Requests one view runs at once: the engine admits eight counts per instance.
const AT_ONCE = 3;
const FAST_BATCH_SIZE = 3;
// Filter values per corpus set change slowly: keep them for the session's
// working time, bounded. The timeline's counts follow every filter and expire sooner.
const CACHE_KEYS = 200;
const OPTIONS_FRESH_MS = 30 * 60_000;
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
interface Scope {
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
function scopeOf(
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

interface Cached {
  at: number;
  data: Facets;
}

/**
 * The values each filter offers, read fast once per corpus set and kept in
 * memory; no exact recount ever follows. Fields shown later join the reads.
 * A `401` clears everything and signs out; `retry` asks again for what failed.
 */
export function useFacetCounts({
  corpora,
  predicates,
  window,
  modality,
  fields,
  enabled,
  onUnauthorized,
}: {
  corpora: string[];
  predicates: MetadataFilter[];
  window?: Range;
  /** The mode shown: only the timeline counts by mode. */
  modality?: Modality;
  fields: string[];
  enabled: boolean;
  onUnauthorized: () => void;
}) {
  const cache = useRef(new Map<string, Cached>());
  const errors = useRef(new Map<string, string>());
  // Requests under way, by scope key, and the reads waiting for a slot. A
  // batch maps each of its fields to its one controller: `running` holds the
  // requests themselves, so a batch of three fields takes one slot, not three.
  const inflight = useRef(new Map<string, AbortController>());
  const running = useRef(new Set<AbortController>());
  const queue = useRef<Scope[]>([]);
  // The last values shown per field, for the corpora shown, while new ones load.
  const shown = useRef(new Map<string, FieldCount>());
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

  const fresh = (scope: Scope) => {
    const hit = cache.current.get(scope.key);
    return !!hit && Date.now() - hit.at < (scope.field === TIMELINE_FIELD ? TIMELINE_FRESH_MS : OPTIONS_FRESH_MS);
  };

  const pump = useCallback(() => {
    while (running.current.size < AT_ONCE && queue.current.length) {
      const first = queue.current.shift()!;
      const batch = [first];
      if (first.shared) {
        for (let i = 0; i < queue.current.length && batch.length < FAST_BATCH_SIZE;) {
          const next = queue.current[i];
          if (next.shared && next.corpora.join(",") === first.corpora.join(",")) {
            batch.push(...queue.current.splice(i, 1));
          } else i++;
        }
      }
      const controller = new AbortController();
      running.current.add(controller);
      for (const s of batch) inflight.current.set(s.key, controller);
      const read =
        batch.length === 1
          ? fetchFacets(first.corpora, first.predicates, first.window, { field: first.field, accuracy: "fast", modality: first.modality }, controller.signal)
          : fetchFacets(first.corpora, [], undefined, { fields: batch.map((s) => s.field), accuracy: "fast" }, controller.signal);
      read
        .then((data) => {
          if (controller.signal.aborted) return;
          for (const s of batch) {
            const value = batch.length === 1 ? data : { ...data, fields: data.fields.filter((f) => f.field === s.field) };
            cache.current.delete(s.key);
            cache.current.set(s.key, { at: Date.now(), data: value });
            errors.current.delete(s.key);
          }
          while (cache.current.size > CACHE_KEYS) {
            const oldest = cache.current.keys().next();
            if (oldest.done) break;
            cache.current.delete(oldest.value);
          }
        })
        .catch((e) => {
          if (controller.signal.aborted) return;
          if (e instanceof APIError && e.status === 401) {
            // Signed out: every read stops and nothing read stays.
            for (const c of running.current) c.abort();
            inflight.current.clear();
            running.current.clear();
            queue.current = [];
            cache.current.clear();
            errors.current.clear();
            shown.current.clear();
            bump();
            unauthorized.current();
            return;
          }
          const message = e instanceof APIError ? e.message : "Les filtres ne s’affichent pas.";
          for (const s of batch) errors.current.set(s.key, message);
        })
        .finally(() => {
          running.current.delete(controller);
          for (const s of batch) if (inflight.current.get(s.key) === controller) inflight.current.delete(s.key);
          if (!controller.signal.aborted) {
            bump();
            pump();
          }
        });
    }
  }, [bump]);

  // Ask for the scopes shown that are neither stored, failed nor under way;
  // reads no longer wanted stop.
  useEffect(() => {
    if (!enabled) return;
    const wanted = new Set(scopes.map((s) => s.key));
    queue.current = queue.current.filter((s) => wanted.has(s.key));
    for (const [key, controller] of [...inflight.current]) {
      if (wanted.has(key)) continue;
      // A batch still serving a wanted field keeps going.
      const shared = [...inflight.current].some(([k, c]) => c === controller && wanted.has(k));
      if (!shared) {
        controller.abort();
        running.current.delete(controller);
      }
      inflight.current.delete(key);
    }
    for (const s of scopes) {
      if (fresh(s) || errors.current.has(s.key) || inflight.current.has(s.key)) continue;
      if (queue.current.some((q) => q.key === s.key)) continue;
      queue.current.push(s);
    }
    pump();
    // `fresh` reads refs only.
  }, [scopes, enabled, attempt, pump]);

  // Leaving the view, or disabled: reads under way stop, stored values stay.
  useEffect(() => {
    if (!enabled) return;
    const keys = inflight.current;
    const requests = running.current;
    return () => {
      for (const c of requests) c.abort();
      keys.clear();
      requests.clear();
      queue.current = [];
    };
  }, [enabled]);

  /** Asks again for what failed. */
  const retry = useCallback(() => {
    errors.current.clear();
    setAttempt((n) => n + 1);
  }, []);

  // The values shown: those read for the scope shown, else the last values
  // read for the same corpora, dimmed while new ones load.
  const shownFor = useRef(corporaKey);
  if (shownFor.current !== corporaKey) {
    shownFor.current = corporaKey;
    shown.current = new Map();
  }
  const counts = useMemo(() => {
    const out = new Map<string, FieldCount>();
    for (const s of scopes) {
      const hit = cache.current.get(s.key);
      const error = errors.current.get(s.key);
      if (hit) {
        const count: FieldCount = { ...hit.data, key: s.key, current: true, ...(error ? { error } : {}) };
        shown.current.set(s.field, count);
        out.set(s.field, count);
        continue;
      }
      const last = shown.current.get(s.field);
      if (last) out.set(s.field, { ...last, current: false, ...(error ? { error } : { error: undefined }) });
      else if (error) out.set(s.field, { key: s.key, current: false, error });
    }
    return out;
    // `version` marks every read stored or failed.
  }, [scopes, version, attempt]);

  return { counts, retry };
}
