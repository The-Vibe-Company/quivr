import { useCallback, useEffect, useRef, useState } from "react";
import { APIError } from "../../lib/search";
import { fetchFacets, TIMELINE_FIELD, type Accuracy, type Facets, type MetadataFilter, type Modality, type Range } from "../../lib/explore";

// Requests one view runs at once: the engine admits eight counts per instance.
const AT_ONCE = 3;
const FAST_BATCH_SIZE = 3;
const CACHE_KEYS = 30;
const CACHE_FRESH_MS = 20_000;
const CACHE_DISPLAY_MS = 120_000;
// How often the age of stored counts is read again.
const AGE_TICK_MS = 30000;
// Delay before rechecking stored counts while a snapshot is warming.
const SNAPSHOT_WARM_WAIT_MS = 2000;

function sleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal.aborted) return resolve();
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      resolve();
    };
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

/** The time now, read again every 30 s while `active`, so ages shown agree. */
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

/** One field's counts, and the corpora, filters and span (`key`) they were read for. */
export interface FieldCount extends Partial<Facets> {
  key: string;
  /** Exact counts are on their way to replace these estimates. */
  refining?: boolean;
  /** Why the last read failed; the counts last read stay shown. */
  error?: string;
  /** Why exact counts could not replace these estimates. */
  refineError?: string;
}

/** The reads for one set of corpora, filters and span. */
interface Session {
  key: string;
  corpora: string[];
  predicates: MetadataFilter[];
  window?: Range;
  modality?: Modality;
  controller: AbortController;
  /** Fields read, or waiting to be. */
  asked: Set<string>;
  queue: string[];
  active: number;
  /** Exact counts replace estimates one field after another. */
  exact: Promise<void>;
  /** Approximate fields waiting for fast reads to finish before refining. */
  pendingRefine: string[];
  /** Fields whose counts, or whose exact counts, failed in this session. */
  failed: Set<string>;
  refineFailed: Set<string>;
}

type CachedCounts = Map<string, { at: number; count: FieldCount }>;

type Put = (field: string, change: (count?: FieldCount) => FieldCount | undefined) => void;

/**
 * Common fields sharing a filter are batched for fast counts. Timeline and
 * per-field refinements read independently. Recent counts are restored when
 * revisiting a scope. Fields shown later join the reads under way.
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
  /** The mode shown: Textes counts texts only. */
  modality?: Modality;
  fields: string[];
  enabled: boolean;
  onUnauthorized: () => void;
}) {
  const [counts, setCounts] = useState<Map<string, FieldCount>>(() => new Map());
  const latest = useRef(counts);
  latest.current = counts;
  const cache = useRef(new Map<string, CachedCounts>());
  const key = JSON.stringify([corpora, predicates, window, modality === "text" ? modality : undefined]);
  const session = useRef<Session | null>(null);
  const shownFor = useRef(corpora.join(","));
  // What a new session reads, as of the last render.
  const reading = useRef({ corpora, predicates, window, modality, fields, onUnauthorized });
  reading.current = { corpora, predicates, window, modality, fields, onUnauthorized };

  // Starts the reads a session still owes, within its bound, and returns
  // how to queue an estimate's exact count.
  const pump = useCallback((s: Session): { put: Put; refine: (name: string) => void } => {
    const { corpora, predicates, window, modality } = s;
    const { onUnauthorized } = reading.current;
    const { signal } = s.controller;
    const put: Put = (field, change) =>
      setCounts((all) => {
        const next = change(all.get(field));
        return next ? new Map(all).set(field, next) : all;
      });
    const ask = (field: string, accuracy: Accuracy) =>
      fetchFacets(corpora, predicates, window, { field, accuracy, modality }, signal);
    const save = (field: string, data: Facets, refining = false) => {
      if (signal.aborted) return;
      const entry = cache.current.get(s.key) ?? new Map<string, { at: number; count: FieldCount }>();
      const count = { ...data, key: s.key };
      entry.set(field, { count, at: Date.now() });
      cache.current.delete(s.key);
      cache.current.set(s.key, entry);
      if (cache.current.size > CACHE_KEYS) {
        const oldest = cache.current.keys().next();
        if (!oldest.done) cache.current.delete(oldest.value);
      }
      put(field, () => ({ ...count, refining }));
    };
    // Whether a failure ends the reads: this view left, or the session did.
    const over = (e: unknown) => {
      if (signal.aborted) return true;
      if (e instanceof APIError && e.status === 401) {
        // Signed out: every read of this session stops.
        s.controller.abort();
        cache.current.clear();
        setCounts(new Map());
        onUnauthorized();
        return true;
      }
      return false;
    };
    const message = (e: unknown) => (e instanceof APIError ? e.message : "Les nombres ne s’affichent pas.");
    const refineExact = (name: string) => {
      s.exact = s.exact.then(async () => {
        if (signal.aborted) return;
        try {
          const data = await ask(name, "exact");
          save(name, data);
        } catch (e) {
          if (over(e)) return;
          // The estimate stays, said to be one.
          s.refineFailed.add(name);
          put(name, (count) =>
            count?.key === s.key ? { ...count, refining: false, refineError: message(e) } : undefined,
          );
        }
      });
    };
    const snapshot = !predicates.length && !window;
    const flushRefines = () => {
      if (s.active > 0 || s.queue.length > 0 || !s.pendingRefine.length) return;
      const names = s.pendingRefine.splice(0);
      if (snapshot) {
        // Unfiltered fields should read from the corpus snapshot, which may be
        // warming in the background. Wait briefly and probe fast counts instead
        // of flooding full-table exact scans that compete with the refresh.
        s.exact = s.exact.then(async () => {
          await sleep(SNAPSHOT_WARM_WAIT_MS, signal);
          if (signal.aborted) return;
          for (let i = 0; i < names.length; i++) {
            const name = names[i];
            if (signal.aborted) return;
            try {
              const data = await ask(name, "fast");
              if (!data.approximate) {
                save(name, data);
                continue;
              }
            } catch (e) {
              if (over(e)) return;
              s.refineFailed.add(name);
              put(name, (count) =>
                count?.key === s.key ? { ...count, refining: false, refineError: message(e) } : undefined,
              );
              for (const rest of names.slice(i + 1)) {
                put(rest, (count) => (count?.key === s.key ? { ...count, refining: false } : undefined));
              }
              return;
            }
            // Snapshot is still warming; keep the fast sample estimate cleanly.
            for (const rest of names.slice(i)) {
              put(rest, (count) => (count?.key === s.key ? { ...count, refining: false } : undefined));
            }
            return;
          }
        });
        return;
      }
      for (const name of names) refineExact(name);
    };
    while (s.active < AT_ONCE && s.queue.length) {
      const name = s.queue.shift()!;
      const names = [name];
      const shared = (field: string) =>
        field.startsWith("metadata.") && field !== TIMELINE_FIELD && !predicates.some((p) => p.field === field);
      if (shared(name)) {
        for (let i = 0; i < s.queue.length && names.length < FAST_BATCH_SIZE;) {
          if (shared(s.queue[i])) names.push(...s.queue.splice(i, 1));
          else i++;
        }
      }
      s.active++;
      const read = names.length === 1
        ? ask(name, "fast")
        : fetchFacets(corpora, predicates, window, { fields: names, accuracy: "fast", modality }, signal);
      read
        .then((data) => {
          if (signal.aborted) return;
          for (const field of names) {
            const value = names.length === 1 ? data : { ...data, fields: data.fields.filter((f) => f.field === field) };
            save(field, value, data.approximate && !snapshot);
            if (data.approximate) s.pendingRefine.push(field);
          }
        })
        .catch((e) => {
          if (over(e)) return;
          for (const field of names) {
            s.failed.add(field);
            put(field, (count) => ({ ...(count || { key: "" }), error: message(e) }));
          }
        })
        .finally(() => {
          s.active--;
          if (!signal.aborted) {
            pump(s);
          }
        });
    }
    flushRefines();
    return {
      put,
      refine: snapshot ? (name) => s.pendingRefine.push(name) : refineExact,
    };
  }, []);

  // Restore cached fields and queue the reads this session still needs.
  const ask = useCallback(
    (s: Session, names: string[]) => {
      const { put } = pump(s);
      for (const name of names) {
        if (s.asked.has(name)) continue;
        s.asked.add(name);
        const cached = cache.current.get(s.key)?.get(name);
        if (cached && Date.now() - cached.at < CACHE_DISPLAY_MS) {
          put(name, () => cached.count);
          if (!cached.count.approximate && Date.now() - cached.at < CACHE_FRESH_MS) continue;
        }
        const count = latest.current.get(name);
        // A failure under other filters is not this read's: it loads again.
        if (count?.error) put(name, (c) => (c ? { ...c, error: undefined } : c));
        s.queue.push(name);
      }
      pump(s);
    },
    [pump],
  );

  // Other corpora, filters or span: the reads under way stop, new ones start.
  useEffect(() => {
    if (!enabled) return;
    const cached = cache.current.get(key);
    if (cached) {
      cache.current.delete(key);
      cache.current.set(key, cached);
    }
    if (shownFor.current !== corpora.join(",")) {
      shownFor.current = corpora.join(",");
      latest.current = new Map();
      setCounts(new Map());
    }
    const s: Session = {
      key,
      corpora: reading.current.corpora,
      predicates: reading.current.predicates,
      window: reading.current.window,
      modality: reading.current.modality,
      controller: new AbortController(),
      asked: new Set(),
      queue: [],
      active: 0,
      exact: Promise.resolve(),
      pendingRefine: [],
      failed: new Set(),
      refineFailed: new Set(),
    };
    session.current = s;
    ask(s, reading.current.fields);
    return () => s.controller.abort();
    // The key holds the corpora, the predicates, the span and the mode shown.
  }, [key, enabled, ask]);

  // More fields shown: they join the reads under way.
  const fieldsKey = fields.join("\n");
  useEffect(() => {
    if (enabled && session.current?.key === key) ask(session.current, reading.current.fields);
  }, [fieldsKey, enabled, key, ask]);

  /** Asks again for what failed: a field's counts, or an estimate's exact counts. */
  const retry = useCallback(() => {
    const s = session.current;
    if (!s || s.controller.signal.aborted) return;
    const { put, refine } = pump(s);
    for (const name of s.failed) {
      // Counts read for other filters show dimmed while they load again.
      put(name, (c) => (c ? { ...c, error: undefined } : c));
      s.queue.push(name);
    }
    for (const name of s.refineFailed) {
      put(name, (c) => c?.key === s.key ? { ...c, refineError: undefined, refining: !!s.predicates.length || !!s.window } : c);
      refine(name);
    }
    s.failed.clear();
    s.refineFailed.clear();
    pump(s);
  }, [pump]);

  // Restore a previous scope on its first render, before effects restart reads.
  const sameCorpora = shownFor.current === corpora.join(",");
  const cached = cache.current.get(key);
  let visible = sameCorpora ? counts : new Map<string, FieldCount>();
  if (cached && session.current?.key !== key) {
    visible = new Map(visible);
    const now = Date.now();
    for (const [field, { count, at }] of cached) {
      if (now - at < CACHE_DISPLAY_MS) visible.set(field, count);
    }
  }
  return { counts: visible, key, retry };
}
