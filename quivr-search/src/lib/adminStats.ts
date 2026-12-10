// The engine's rollups (THE-795) through the facade, for the Admin tab's
// sections: plugin calls, searches, processing steps and top queries over the
// last hour, day or week. Read-only; the facade caches each read a few
// seconds, so every section can poll.
import { useCallback, useEffect, useRef, useState } from "react";
import { APIError, request } from "./search.ts";

export type StatsWindow = "1h" | "24h" | "7d";

/** A series over the whole window; latencies are present when count > 0. */
export interface StatsSummary {
  count: number;
  errors: number;
  p50_ms?: number;
  p95_ms?: number;
  mean_ms?: number;
  last_error_code?: string;
  last_error_at?: string;
}

/** One non-empty bucket of `resolution_seconds`; empty buckets are omitted. */
export interface StatsPoint {
  start: string;
  count: number;
  errors: number;
  p50_ms: number;
  p95_ms: number;
}

interface Series {
  summary: StatsSummary;
  points: StatsPoint[];
}

export interface StatsList<T> {
  window: StatsWindow;
  resolution_seconds: number;
  from: string;
  to: string;
  items: T[];
}

export interface PluginCallStats extends Series {
  plugin_id: string;
  plugin_version: string;
  operation: string;
}

export interface SearchStats extends Series {
  mode: "lexical" | "semantic" | "hybrid";
  profile: string;
  results: number;
  /** Searches slower than the profile's latency objective (THE-828). */
  over_objective: number;
}

export interface StepStats extends Series {
  step: string;
}

/** One non-empty bucket of a counted read (THE-798). */
export interface CountPoint {
  start: string;
  count: number;
}

export interface TopQueryList {
  window: StatsWindow;
  /** Query text is counted per hour. */
  resolution_seconds: number;
  recording: boolean;
  items: { query: string; count: number; points: CountPoint[] }[];
}

/** Documents received: the largest source namespaces, and every one's total. */
export interface ReceivedStatsList
  extends StatsList<{ source_namespace: string; count: number; points: CountPoint[] }> {
  total: number;
  sources: number;
}

/** Matches committed by alerts, per evaluator plugin. */
export interface MatchStatsList
  extends StatsList<{ evaluator: string; count: number; points: CountPoint[] }> {
  total: number;
}

export interface StatsKinds {
  plugins: StatsList<PluginCallStats>;
  searches: StatsList<SearchStats>;
  steps: StatsList<StepStats>;
  received: ReceivedStatsList;
  matches: MatchStatsList;
  "top-queries": TopQueryList;
}

export const fetchStats = <K extends keyof StatsKinds>(
  kind: K,
  window: StatsWindow,
  signal?: AbortSignal,
  limit?: number,
) =>
  request<StatsKinds[K]>(
    `/demo/admin/stats/${kind}?window=${window}${limit ? `&limit=${limit}` : ""}`,
    undefined,
    signal,
  );

/**
 * Every bucket of a sparse series over its window, empty ones at zero, oldest
 * first: `from` to `to` in steps of `resolution_seconds`.
 */
export function fillPoints(
  list: { from: string; to: string; resolution_seconds: number },
  points: StatsPoint[],
) {
  const step = list.resolution_seconds * 1000;
  const from = Math.floor(Date.parse(list.from) / step) * step;
  const to = Date.parse(list.to);
  const byStart = new Map(
    points.map((p) => [Math.floor(Date.parse(p.start) / step) * step, p]),
  );
  const out: StatsPoint[] = [];
  for (let t = from; t < to; t += step)
    out.push(
      byStart.get(t) || {
        start: new Date(t).toISOString(),
        count: 0,
        errors: 0,
        p50_ms: 0,
        p95_ms: 0,
      },
    );
  return out;
}

export type StatsStatus = "loading" | "ready" | "unavailable" | "error";

const POLL_MS = 15000;
// A just-read rollup is reused for this long, so several sections showing the
// same window share one poll instead of fanning out.
const SHARED_MS = 5000;
// Bounded: a page asks for a handful of windows, never an unbounded history.
const SHARED_LIMIT = 32;

interface Recent<T> {
  at: number;
  value: T;
}

interface InFlight<T> {
  controller: AbortController;
  promise: Promise<T>;
  waiters: number;
}

const recent = new Map<string, Recent<unknown>>();
const pending = new Map<string, InFlight<unknown>>();
// The newest read is the only one that may fill the cache: responses can
// arrive out of order when a retry overtakes a slow poll.
const newest = new Map<string, number>();
let reads = 0;
// A read started before a session was refused must never repopulate the cache.
let epoch = 0;

const statsKey = (
  kind: keyof StatsKinds,
  window: StatsWindow,
  limit?: number,
) => `${kind}:${window}:${limit ?? ""}`;

/** Forget every cached rollup, e.g. after the session is refused. */
export function clearAdminStats() {
  epoch++;
  recent.clear();
  pending.clear();
  newest.clear();
}

/**
 * The 1 h rollup that judges plugin states: a section showing another window
 * must fall back to the dedicated read, never borrow its own 24 h or 7 d
 * numbers as the last hour.
 */
export function hourWindowStats<T extends { window: StatsWindow }>(
  window: StatsWindow,
  current: T | null,
  fallback: T | null,
) {
  return window === "1h" && current?.window === "1h" ? current : fallback;
}

/**
 * Share one request between callers without binding it to any one caller's
 * lifecycle: an unmounting section releases its place, and the request is only
 * cancelled once every section has gone. A sibling still watching the same
 * numbers therefore never sees an AbortError caused by another section.
 */
function joinRead<T>(
  key: string,
  entry: InFlight<T>,
  signal: AbortSignal | undefined,
) {
  entry.waiters++;
  let released = false;
  const release = () => {
    if (released) return;
    released = true;
    signal?.removeEventListener("abort", release);
    entry.waiters--;
    if (entry.waiters > 0) return;
    if (pending.get(key) === entry) pending.delete(key);
    entry.controller.abort();
  };
  if (signal?.aborted) release();
  else signal?.addEventListener("abort", release, { once: true });
  return entry.promise.finally(release);
}

/**
 * One rollup over the facade's shared reads. A poll reuses a value read in the
 * last few seconds or joins an identical request already in flight, so several
 * sections watching the same window make one round trip. A mount or an
 * explicit retry reads the current numbers itself, so a newly opened tab never
 * mistakes another section's snapshot for its own.
 */
export function readAdminStats<K extends keyof StatsKinds>(
  kind: K,
  window: StatsWindow,
  signal: AbortSignal | undefined,
  limit: number | undefined,
  startNew: boolean,
) {
  const key = statsKey(kind, window, limit);
  if (!startNew) {
    const fresh = recent.get(key);
    if (fresh && Date.now() - fresh.at < SHARED_MS)
      return Promise.resolve(fresh.value as StatsKinds[K]);
    const inFlight = pending.get(key) as InFlight<StatsKinds[K]> | undefined;
    if (inFlight && !inFlight.controller.signal.aborted)
      return joinRead(key, inFlight, signal);
  }
  const ticket = ++reads;
  const gen = epoch;
  const controller = new AbortController();
  const read = fetchStats(kind, window, controller.signal, limit)
    .then((value) => {
      // A read from before a refusal, or an older response, must not replace
      // the current snapshot in the cache.
      if (gen !== epoch) return value;
      if (ticket < (newest.get(key) ?? 0)) return value;
      newest.set(key, ticket);
      recent.delete(key);
      recent.set(key, { at: Date.now(), value });
      while (recent.size > SHARED_LIMIT) recent.delete(recent.keys().next().value!);
      return value;
    })
    .finally(() => {
      if (pending.get(key)?.controller === controller) pending.delete(key);
    });
  const entry: InFlight<StatsKinds[K]> = { controller, promise: read, waiters: 0 };
  pending.set(key, entry);
  return joinRead(key, entry, signal);
}

export interface AdminStatsOptions {
  /** A section reusing another read of the same numbers skips its own poll. */
  enabled?: boolean;
  /** A section that reuses another window's read does not poll on its own. */
  poll?: boolean;
}

/**
 * One rollup, reread every 15 s while the page is visible. `unavailable`
 * means the deployment does not give the web app observability:read.
 */
export function useAdminStats<K extends keyof StatsKinds>(
  kind: K,
  window: StatsWindow,
  onUnauthorized: () => void,
  limit?: number,
  { enabled = true, poll = true }: AdminStatsOptions = {},
) {
  const [data, setData] = useState<StatsKinds[K] | null>(null);
  const [status, setStatus] = useState<StatsStatus>("loading");
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  // Responses can arrive out of order (a slow poll after a manual retry):
  // only the newest read may write, so older numbers never replace newer ones.
  const latest = useRef(0);
  const refused = useRef(onUnauthorized);
  refused.current = onUnauthorized;
  useEffect(() => {
    if (!enabled) return;
    const controller = new AbortController();
    const read = (startNew: boolean) => {
      const ticket = ++latest.current;
      return readAdminStats(kind, window, controller.signal, limit, startNew)
        .then((next) => {
          if (ticket !== latest.current || controller.signal.aborted) return;
          setData(next);
          setStatus("ready");
        })
        .catch((e) => {
          if (controller.signal.aborted || ticket !== latest.current) return;
          if (e instanceof APIError && e.status === 401) {
            clearAdminStats();
            return refused.current();
          }
          setError(e instanceof Error ? e.message : "Chiffres indisponibles.");
          if (e instanceof APIError && e.status === 403) {
            // Not enabled on this deployment: polling will not change that.
            clearInterval(timer);
            setStatus("unavailable");
          } else setStatus("error");
        });
    };
    setStatus("loading");
    void read(true);
    if (!poll) {
      return () => controller.abort();
    }
    const timer = setInterval(() => {
      if (!document.hidden) void read(false);
    }, POLL_MS);
    return () => {
      controller.abort();
      clearInterval(timer);
    };
  }, [kind, window, limit, attempt, enabled, poll]);
  const reload = useCallback(() => setAttempt((n) => n + 1), []);
  return { data, status, error, reload };
}
