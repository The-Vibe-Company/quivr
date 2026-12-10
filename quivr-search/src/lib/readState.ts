// Which articles this browser has read. The engine does not track reading, so
// the state lives in localStorage only: an article is unread when it arrived
// after this browser's first visit (minus an hour, so a first visit is not
// empty) and was not opened here since.
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import type { FeedItem } from "./feed";

const KEY = "quivr-demo.read.v1";
const MAX = 2000;
const FIRST_VISIT_WINDOW = 3600_000;
export const READ_SAVE_MS = 200;

interface Stored {
  since: string;
  read: string[];
}

type Keyed = Pick<FeedItem, "record_id" | "version_id">;

export const readId = (item: Keyed) => `${item.record_id}:${item.version_id}`;

export function loadReadState(
  storage: Pick<Storage, "getItem" | "setItem"> = localStorage,
): Stored {
  try {
    const saved = JSON.parse(storage.getItem(KEY) || "null");
    if (
      saved &&
      typeof saved.since === "string" &&
      Array.isArray(saved.read)
    )
      return saved;
  } catch {
    // Unreadable storage: start as a first visit.
  }
  const fresh = {
    since: new Date(Date.now() - FIRST_VISIT_WINDOW).toISOString(),
    read: [],
  };
  saveReadState(fresh, storage);
  return fresh;
}

export function saveReadState(
  state: Stored,
  storage: Pick<Storage, "setItem"> = localStorage,
) {
  try {
    storage.setItem(KEY, JSON.stringify(state));
  } catch {
    // Without storage, reading still works for this page's lifetime.
  }
}

/** Coalesces rapid read-state snapshots into one write, with a synchronous flush. */
export function createReadWriter(
  persist: (state: Stored) => void,
  delay = READ_SAVE_MS,
) {
  let timer: ReturnType<typeof setTimeout> | null = null;
  let pending: Stored | null = null;
  const flush = () => {
    if (timer !== null) {
      clearTimeout(timer);
      timer = null;
    }
    if (pending === null) return;
    const state = pending;
    pending = null;
    persist(state);
  };
  const write = (state: Stored) => {
    pending = state;
    if (timer !== null) clearTimeout(timer);
    timer = setTimeout(flush, delay);
  };
  return { write, flush };
}

/**
 * Appends the unseen articles in one pass. `known` is the O(1) guard kept
 * beside the state; it follows the appended and trimmed ids so markRead never
 * scans the array.
 */
export function withReadItems(
  state: Stored,
  items: Iterable<Keyed>,
  known: Set<string> = new Set(state.read),
): Stored {
  let read: string[] | null = null;
  for (const item of items) {
    const key = readId(item);
    if (known.has(key)) continue;
    known.add(key);
    if (read === null) read = state.read.slice();
    read.push(key);
  }
  if (read === null) return state;
  const overflow = read.length - MAX;
  if (overflow > 0) {
    for (let index = 0; index < overflow; index += 1) known.delete(read[index]);
    read.splice(0, overflow);
  }
  return { ...state, read };
}

export function useReadState() {
  const [state, setState] = useState(loadReadState);
  // The committed state and its id guard, for handlers and effects: marking an
  // article already read then asks for no render.
  const current = useRef(state);
  const model = useRef<{
    known: Set<string>;
    writer: ReturnType<typeof createReadWriter>;
  } | null>(null);
  if (model.current === null)
    model.current = {
      known: new Set(state.read),
      writer: createReadWriter(saveReadState),
    };
  const { known, writer } = model.current;
  useLayoutEffect(() => {
    current.current = state;
  }, [state]);
  useEffect(() => {
    const flush = () => writer.flush();
    window.addEventListener("pagehide", flush);
    window.addEventListener("beforeunload", flush);
    document.addEventListener("visibilitychange", flush);
    return () => {
      window.removeEventListener("pagehide", flush);
      window.removeEventListener("beforeunload", flush);
      document.removeEventListener("visibilitychange", flush);
      writer.flush();
    };
  }, [writer]);
  const commit = useCallback(
    (next: Stored) => {
      if (next === current.current) return;
      current.current = next;
      setState(next);
      writer.write(next);
    },
    [writer],
  );
  const isUnread = useCallback(
    (item: Pick<FeedItem, "record_id" | "version_id" | "received_at" | "published_at">) => {
      const at = item.received_at || item.published_at;
      return !!at && at > state.since && !known.has(readId(item));
    },
    [state.since, state.read, known],
  );
  const markRead = useCallback(
    (item: Keyed) => {
      if (known.has(readId(item))) return;
      const next = withReadItems(current.current, [item], known);
      if (next !== current.current) commit(next);
    },
    [commit, known],
  );
  // "Tout marquer comme lu": every article given, at once.
  const markAllRead = useCallback(
    (items: Keyed[]) => {
      if (!items.length) return;
      const next = withReadItems(current.current, items, known);
      if (next !== current.current) commit(next);
    },
    [commit, known],
  );
  // "Tout marquer comme lu" with nothing picked: every article so far, the
  // ones the page never loaded included, so the counts Quivr gives agree.
  const markEverythingRead = useCallback(() => {
    known.clear();
    const next = { since: new Date().toISOString(), read: [] };
    commit(next);
  }, [commit, known]);
  return {
    isUnread,
    markRead,
    markAllRead,
    markEverythingRead,
    /** For the facade's counts: the first visit and the articles read since. */
    since: state.since,
    readIds: state.read,
  };
}
