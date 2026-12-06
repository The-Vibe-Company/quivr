// The live data every page of the dashboard shares: the feed (a snapshot and
// the facade's SSE stream), the alerts with what they caught, and the
// sources. Each hook reads through the facade only.
import { useCallback, useEffect, useRef, useState } from "react";
import { APIError } from "./search";
import { feedStream, fetchFeed, newestFirst, type FeedItem } from "./feed";
import { fetchAlerts, followMonitoring, type AlertList } from "./alerts";
import { fetchConnectors, type Connector } from "./connectors";

type Status = "loading" | "ready" | "error";

const FRESH_MS = 2800;
// Articles arriving together (a source just added brings dozens) are shown
// together: the page renders once per batch, not once per article.
const ARRIVALS_MS = 250;

/**
 * The feed of the demo corpus, newest first. An article that arrives while
 * `hold()` is true (arrivals paused) waits in `pending` until `showPending`.
 */
export function useFeedStream(
  hold: () => boolean,
  onUnauthorized: () => void,
  /** The corpora followed, joined by commas; "" for the demo corpus. */
  scope = "",
  enabled = true,
) {
  const [items, setItems] = useState<FeedItem[]>([]);
  const [pending, setPending] = useState<FeedItem[]>([]);
  const [status, setStatus] = useState<Status>("loading");
  const [error, setError] = useState("");
  const [live, setLive] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [fresh, setFresh] = useState<Set<string>>(new Set());
  const [announcement, setAnnouncement] = useState("");
  const holdRef = useRef(hold);
  holdRef.current = hold;
  const pendingRef = useRef<FeedItem[]>([]);
  const itemsRef = useRef<FeedItem[]>([]);
  const scopeRef = useRef(scope);

  const flash = useCallback((ids: string[]) => {
    if (!ids.length) return;
    setFresh((current) => new Set([...current, ...ids]));
    setTimeout(
      () =>
        setFresh((current) => {
          const next = new Set(current);
          ids.forEach((id) => next.delete(id));
          return next;
        }),
      FRESH_MS,
    );
  }, []);

  const commit = useCallback(
    (nextItems: FeedItem[], nextPending: FeedItem[]) => {
      itemsRef.current = nextItems;
      pendingRef.current = nextPending;
      setItems(nextItems);
      setPending(nextPending);
    },
    [],
  );

  useEffect(() => {
    if (!enabled) return;
    // Other corpora picked: what was shown or waited belongs to the ones
    // left, so the feed starts over from their snapshot.
    if (scopeRef.current !== scope) {
      scopeRef.current = scope;
      commit([], []);
      setStatus("loading");
      setLive(false);
    }
    const controller = new AbortController();
    let retry: ReturnType<typeof setTimeout>;
    let loads = 0;
    let initialFailed = false;
    // The batch of live changes not shown yet: the lists are already in the
    // refs, the render, the highlight and the announcement wait for the batch.
    let batch: ReturnType<typeof setTimeout> | undefined;
    let arrived: string[] = [];
    // An article joined those waiting during the batch.
    let held = false;
    const stage = (nextItems: FeedItem[], nextPending: FeedItem[]) => {
      itemsRef.current = nextItems;
      pendingRef.current = nextPending;
      batch ??= setTimeout(() => {
        batch = undefined;
        commit(itemsRef.current, pendingRef.current);
        // Articles removed before the batch was shown are neither lit nor told.
        const shown = arrived.filter((id) =>
          itemsRef.current.some((i) => i.record_id === id),
        );
        flash(shown);
        const waiting = pendingRef.current.length;
        if (waiting && held)
          setAnnouncement(
            `${waiting} nouvel${waiting > 1 ? "s" : ""} article${waiting > 1 ? "s" : ""} en attente.`,
          );
        else if (shown.length > 1)
          setAnnouncement(`${shown.length} nouveaux articles.`);
        else if (shown.length === 1)
          setAnnouncement(
            `Nouveau : ${itemsRef.current.find((i) => i.record_id === shown[0])?.title}`,
          );
        arrived = [];
        held = false;
      }, ARRIVALS_MS);
    };
    // Live changes seen while a snapshot is in flight, replayed over it so an
    // article that arrives meanwhile is not dropped (null marks a removal).
    let replay: Map<string, FeedItem | null> | null = null;
    const without = (list: FeedItem[], id: string) =>
      list.filter((i) => i.record_id !== id);

    const arrive = (item: FeedItem) => {
      const shown = itemsRef.current;
      const waiting = pendingRef.current;
      if (shown.some((i) => i.record_id === item.record_id)) {
        // A new Version of a shown article updates it in place.
        stage(
          [...without(shown, item.record_id), item].sort(newestFirst),
          waiting,
        );
        return;
      }
      if (waiting.length || holdRef.current()) {
        stage(shown, [item, ...without(waiting, item.record_id)]);
        held = true;
        return;
      }
      stage([item, ...shown].sort(newestFirst), waiting);
      arrived.push(item.record_id);
    };
    const drop = (id: string) =>
      stage(without(itemsRef.current, id), without(pendingRef.current, id));

    const load = () => {
      const ticket = ++loads;
      replay = new Map();
      return fetchFeed(scope, controller.signal)
        .then((data) => {
          if (controller.signal.aborted || ticket !== loads) return;
          const waiting = new Set(pendingRef.current.map((i) => i.record_id));
          let list = data.items
            .filter((i) => !waiting.has(i.record_id))
            .sort(newestFirst);
          for (const [id, next] of replay || []) {
            list = without(list, id);
            if (next && !waiting.has(id)) list = [...list, next].sort(newestFirst);
          }
          replay = null;
          commit(list, pendingRef.current);
          // Liveness comes only from the stream's own ordered status events.
          setStatus("ready");
        })
        .catch((e) => {
          if (controller.signal.aborted || ticket !== loads) return;
          replay = null;
          if (e instanceof APIError && e.status === 401)
            return onUnauthorized();
          initialFailed = ticket === 1;
          setError(e instanceof Error ? e.message : "Le fil est indisponible.");
          setStatus("error");
        });
    };
    // Read one snapshot at startup and another after each reconnection.
    // The first open also replaces a failed startup snapshot.
    let source: EventSource | undefined;
    queueMicrotask(() => {
      if (controller.signal.aborted) return;
      const stream = new EventSource(feedStream(scope));
      source = stream;
      const initial = load();
      let catchUp = false;
      stream.onopen = () => {
        if (catchUp) void load();
        else {
          // Let the initial snapshot settle. A reconnect or reset can supersede it.
          void initial.then(() => {
            if (initialFailed && loads === 1 && !controller.signal.aborted) void load();
          });
        }
        catchUp = true;
      };
      stream.onerror = () => {
        catchUp = true;
        setLive(false);
        if (stream.readyState === EventSource.CLOSED) {
          // The facade refused the stream: the snapshot says why.
          void load();
          retry = setTimeout(() => setAttempt((n) => n + 1), 3000);
        }
      };
      stream.addEventListener("status", (event) =>
        setLive(JSON.parse((event as MessageEvent).data).live === true),
      );
      stream.addEventListener("item", (event) => {
        const item: FeedItem = JSON.parse((event as MessageEvent).data);
        replay?.set(item.record_id, item);
        arrive(item);
      });
      stream.addEventListener("remove", (event) => {
        const id = JSON.parse((event as MessageEvent).data).record_id;
        replay?.set(id, null);
        drop(id);
      });
      stream.addEventListener("reset", () => void load());
    });
    return () => {
      source?.close();
      controller.abort();
      clearTimeout(retry);
      clearTimeout(batch);
    };
  }, [attempt, onUnauthorized, commit, flash, scope, enabled]);

  const showPending = useCallback(() => {
    const waiting = pendingRef.current;
    if (!waiting.length) return;
    const ids = new Set(waiting.map((i) => i.record_id));
    commit(
      [
        ...waiting,
        ...itemsRef.current.filter((i) => !ids.has(i.record_id)),
      ].sort(newestFirst),
      [],
    );
    flash([...ids]);
  }, [commit, flash]);

  const retry = useCallback(() => {
    setStatus("loading");
    setAttempt((n) => n + 1);
  }, []);

  return {
    items,
    pending,
    status,
    error,
    live,
    fresh,
    announcement,
    showPending,
    retry,
  };
}

/** The alerts, what each caught (record id → alert ids), kept current. */
export function useAlertList(onUnauthorized: () => void, enabled = true) {
  const [list, setList] = useState<AlertList | null>(null);
  const [ready, setReady] = useState(false);
  const reload = useCallback(async (signal?: AbortSignal) => {
    try {
      const next = await fetchAlerts(signal);
      if (!signal?.aborted) setList(next);
    } catch (e) {
      if (!signal?.aborted && e instanceof APIError && e.status === 401) onUnauthorized();
    } finally {
      if (!signal?.aborted) setReady(true);
    }
  }, [onUnauthorized]);
  // While the facade first indexes, what the alerts caught is dated as it
  // goes: read again after 3 s, then less and less often.
  const waited = useRef(0);
  useEffect(() => {
    if (!enabled || !list?.dated?.building) {
      waited.current = 0;
      return;
    }
    waited.current = Math.min(60000, waited.current ? waited.current * 2 : 3000);
    const timer = setTimeout(() => void reload(), waited.current);
    return () => clearTimeout(timer);
  }, [enabled, list, reload]);
  useEffect(() => {
    if (!enabled) return;
    const controller = new AbortController();
    void reload(controller.signal);
    const stop = followMonitoring({
      onChange: (signal) => reload(signal),
      onUnauthorized,
    });
    return () => {
      controller.abort();
      stop();
    };
  }, [enabled, reload, onUnauthorized]);
  return { list, ready, reload };
}

const CONNECTORS_INTERVAL = 30000;

/** The demo's Connector Instances, reread on a slow timer and on demand. */
export function useConnectorList(onUnauthorized: () => void, enabled = true) {
  const [connectors, setConnectors] = useState<Connector[]>([]);
  const [available, setAvailable] = useState(true);
  // Reads can overlap (the timer, a menu opening): only the latest one counts.
  const latest = useRef(0);
  const reload = useCallback(
    async (signal?: AbortSignal) => {
      const read = ++latest.current;
      try {
        const list = await fetchConnectors(signal);
        if (signal?.aborted || read !== latest.current) return;
        setConnectors(list);
        setAvailable(true);
      } catch (e) {
        if (signal?.aborted || read !== latest.current) return;
        if (e instanceof APIError && e.status === 401) onUnauthorized();
        else if (e instanceof APIError && e.status === 403) setAvailable(false);
      }
    },
    [onUnauthorized],
  );
  useEffect(() => {
    if (!enabled) return;
    const controller = new AbortController();
    void reload(controller.signal);
    const timer = setInterval(() => {
      if (!document.hidden) void reload(controller.signal);
    }, CONNECTORS_INTERVAL);
    return () => {
      controller.abort();
      clearInterval(timer);
    };
  }, [enabled, reload]);
  return { connectors, available, reload };
}
