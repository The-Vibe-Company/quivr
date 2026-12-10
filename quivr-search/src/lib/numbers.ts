// Numbers the facade counts over every article (quivr-search/catalog.mjs),
// asked again when what they count changes, every minute, every few seconds
// while the facade is still indexing, and after new articles arrive.
import { useEffect, useRef, useState } from "react";
import { APIError } from "./search";

const REFRESH_MS = 60000;
const BUILDING_MS = 1000;

export interface PageVisibility {
  readonly visibilityState: DocumentVisibilityState;
  addEventListener(type: "visibilitychange", listener: () => void): void;
  removeEventListener(type: "visibilitychange", listener: () => void): void;
}

const currentVisibility = (): PageVisibility | null =>
  typeof document === "undefined" ? null : document;

/**
 * Runs `refresh` every `delay` milliseconds while the page is visible. A hidden
 * tab holds its timer; showing the page refreshes once and resumes. Returns the
 * teardown that clears the timer and its listener.
 */
export function pollWhileVisible(
  refresh: () => void,
  delay: number | (() => number),
  source: PageVisibility | null = currentVisibility(),
) {
  const wait = typeof delay === "function" ? delay : () => delay;
  let timer: ReturnType<typeof setTimeout> | null = null;
  let stopped = false;
  const clear = () => {
    if (timer !== null) {
      clearTimeout(timer);
      timer = null;
    }
  };
  const arm = (ms: number) => {
    if (stopped) return;
    clear();
    timer = setTimeout(() => {
      timer = null;
      if (stopped) return;
      if (source?.visibilityState !== "hidden") refresh();
      if (!stopped) arm(wait());
    }, ms);
  };
  const onVisibility = () => {
    if (stopped) return;
    if (source?.visibilityState === "hidden") clear();
    else arm(0);
  };
  if (source) {
    if (source.visibilityState !== "hidden") arm(wait());
    source.addEventListener("visibilitychange", onVisibility);
  }
  return () => {
    stopped = true;
    clear();
    source?.removeEventListener("visibilitychange", onVisibility);
  };
}

/**
 * The answer for `key` (null asks nothing), the previous one meanwhile:
 * `current` says whether it answers this key.
 * `arrivals` changes when articles arrive: they are counted again at most
 * every `every` milliseconds.
 * `seed`, an answer a page kept from its last visit, is shown at once when it
 * answers the same key, while the numbers are asked again.
 */
export function useNumbers<T extends { building: boolean }>(
  key: string | null,
  load: (signal: AbortSignal) => Promise<T>,
  onUnauthorized: () => void,
  arrivals?: unknown,
  every = 15000,
  seed?: { key: string; value: T } | null,
) {
  const [data, setData] = useState<{ key: string; value: T } | null>(() =>
    seed && seed.key === key ? seed : null,
  );
  const [tick, setTick] = useState(0);
  const [failures, setFailures] = useState(0);
  // A refresh waits for the answer on its way rather than cancel it.
  const busy = useRef(false);
  const again = useRef(false);
  const loader = useRef(load);
  loader.current = load;
  const unauthorized = useRef(onUnauthorized);
  unauthorized.current = onUnauthorized;
  const fetched = useRef(0);

  useEffect(() => {
    if (key === null) return;
    const controller = new AbortController();
    // Asked once the render settles; a newer filter aborts an older answer.
    const timer = setTimeout(() => {
      busy.current = true;
      loader
        .current(controller.signal)
        .then((value) => {
          fetched.current = Date.now();
          setData({ key, value });
        })
        .catch((error) => {
          if (controller.signal.aborted) return;
          if (error instanceof APIError && error.status === 401) return unauthorized.current();
          // The last numbers of this filter stay until the next refresh;
          // another filter's are dropped rather than shown for this one.
          setData((last) => (last && last.key !== key ? null : last));
          setFailures((n) => n + 1);
        })
        .finally(() => {
          if (controller.signal.aborted) return;
          busy.current = false;
          if (again.current) {
            again.current = false;
            setTick((n) => n + 1);
          }
        });
    }, 0);
    return () => {
      clearTimeout(timer);
      controller.abort();
      busy.current = false;
      again.current = false;
    };
  }, [key, tick]);

  useEffect(() => {
    if (key === null) return;
    return pollWhileVisible(
      () => {
        if (!busy.current) setTick((n) => n + 1);
      },
      () => (data?.value.building ? BUILDING_MS : REFRESH_MS),
    );
  }, [key, data, tick, failures]);

  const firstArrivals = useRef(arrivals);
  useEffect(() => {
    if (arrivals === undefined || arrivals === firstArrivals.current) return;
    firstArrivals.current = undefined;
    // Before the first answer, the request on its way is asked again once in.
    if (!fetched.current) {
      if (busy.current) again.current = true;
      return;
    }
    const wait = Math.max(0, fetched.current + every - Date.now());
    const timer = setTimeout(() => {
      // Showing the page refreshes anyway; a hidden tab asks nothing.
      if (currentVisibility()?.visibilityState === "hidden") return;
      // An answer on its way may predate the arrival: ask again once it is in.
      if (busy.current) again.current = true;
      else setTick((n) => n + 1);
    }, wait);
    return () => clearTimeout(timer);
  }, [arrivals, every]);

  if (key === null || !data) return null;
  return { value: data.value, current: data.key === key };
}
