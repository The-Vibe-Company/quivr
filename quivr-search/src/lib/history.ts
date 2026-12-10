// The documents stored in the demo corpus (THE-1034): the total since the
// beginning and the count of each day, from the facade's
// /demo/admin/history, which reads the engine's exact counts in the reader's
// time zone and caches them. Read-only.
import { useCallback, useEffect, useRef, useState } from "react";
import { APIError, request } from "./search";
import type { StatsStatus } from "./adminStats";
import { pollWhileVisible } from "./numbers";

export interface History {
  time_zone: string;
  /** Every Record of the corpus, withdrawn ones and undated ones included. */
  total: number;
  /** Records without a current Version: in the total, on no day. */
  undated: number;
  /** YYYY-MM-DD, local to time_zone. */
  first_day: string;
  today: string;
  /** Days before first_day exist but are not counted (a year at most). */
  truncated: boolean;
  /** One per day from first_day to today, empty days at zero. */
  days: { day: string; count: number }[];
}

let knownZone: string | null = null;
const zone = () => {
  if (knownZone === null)
    knownZone = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  return knownZone;
};

export const fetchHistory = (signal?: AbortSignal) =>
  request<History>(
    `/demo/admin/history?tz=${encodeURIComponent(zone())}`,
    undefined,
    signal,
  );

// A day's labels never change: the formatters read UTC calendar dates only.
// Bounded so a stream of arbitrary dates cannot grow them without end.
const LABEL_LIMIT = 512;
const labelCaches: Map<string, string>[] = [];
const labelFormat = (format: Intl.DateTimeFormat) => {
  const cache = new Map<string, string>();
  labelCaches.push(cache);
  return (day: string) => {
    const cached = cache.get(day);
    if (cached !== undefined) return cached;
    const label = format.format(asDate(day));
    cache.set(day, label);
    if (cache.size > LABEL_LIMIT) {
      const oldest = cache.keys().next().value;
      if (oldest !== undefined) cache.delete(oldest);
    }
    return label;
  };
};

// The last answer, shown at once on the next mount while it is reread.
let cachedHistory: { zone: string; value: History } | null = null;
// Incremented on every cache clear so an in-flight read from an earlier
// session never repopulates the cache after sign-out or refusal.
let cacheEpoch = 0;
const peekHistory = (key: string) =>
  cachedHistory?.zone === key ? cachedHistory.value : null;
const rememberHistory = (key: string, value: History) => {
  cachedHistory = { zone: key, value };
};

/** Drop the module caches, e.g. on sign-out, refused access, or between tests. */
export const clearHistoryCache = () => {
  cacheEpoch += 1;
  cachedHistory = null;
  knownZone = null;
  for (const cache of labelCaches) cache.clear();
};

const POLL_MS = 60000;

/** The history, reread every minute while the page is visible. */
export function useHistory(onUnauthorized: () => void) {
  const [data, setData] = useState<History | null>(() => peekHistory(zone()));
  const [status, setStatus] = useState<StatsStatus>(() =>
    peekHistory(zone()) ? "ready" : "loading",
  );
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  // A slower read that finishes after a newer one must not overwrite it.
  const sequence = useRef(0);
  useEffect(() => {
    const controller = new AbortController();
    let stopPolling = () => {};
    const read = () => {
      const id = ++sequence.current;
      const gen = cacheEpoch;
      const key = zone();
      return fetchHistory(controller.signal)
        .then((next) => {
          if (
            controller.signal.aborted ||
            id !== sequence.current ||
            gen !== cacheEpoch
          )
            return;
          rememberHistory(key, next);
          setData(next);
          setStatus("ready");
        })
        .catch((e) => {
          if (controller.signal.aborted || id !== sequence.current) return;
          if (e instanceof APIError && e.status === 401) {
            clearHistoryCache();
            setData(null);
            setStatus("loading");
            return onUnauthorized();
          }
          setError(e instanceof Error ? e.message : "Chiffres indisponibles.");
          if (e instanceof APIError && e.status === 403) {
            // The key cannot read documents: polling will not change that.
            clearHistoryCache();
            setData(null);
            stopPolling();
            setStatus("unavailable");
          } else setStatus("error");
        });
    };
    // An answer kept from an earlier mount stays visible while it is reread.
    setStatus((current) => (current === "ready" ? current : "loading"));
    void read();
    stopPolling = pollWhileVisible(() => void read(), POLL_MS);
    return () => {
      sequence.current += 1;
      stopPolling();
      controller.abort();
    };
  }, [attempt, onUnauthorized]);
  const reload = useCallback(() => setAttempt((n) => n + 1), []);
  return { data, status, error, reload };
}

// A day is a calendar date: formatted in UTC so it never shifts.
const asDate = (day: string) => new Date(`${day}T00:00:00Z`);
const longDay = new Intl.DateTimeFormat("fr-FR", {
  weekday: "short",
  day: "numeric",
  month: "short",
  year: "numeric",
  timeZone: "UTC",
});
const shortDay = new Intl.DateTimeFormat("fr-FR", {
  day: "numeric",
  month: "short",
  timeZone: "UTC",
});
const fullDay = new Intl.DateTimeFormat("fr-FR", {
  day: "numeric",
  month: "long",
  year: "numeric",
  timeZone: "UTC",
});

/** "lun. 5 oct. 2026" */
export const dayLabel = labelFormat(longDay);
/** "5 oct." */
export const dayTick = labelFormat(shortDay);
/** "5 octobre 2026" */
export const dayName = labelFormat(fullDay);
