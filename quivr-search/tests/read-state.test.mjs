// Read state keeps an O(1) id guard beside its array, deduplicates "mark all"
// in one pass, and coalesces localStorage writes without losing the last click.
import assert from "node:assert/strict";
import test from "node:test";
import { register } from "node:module";

// The hook is exercised with a tiny React runtime: production code is untouched,
// and the fake only keeps hooks' state, refs and effects between renders.
const fakeReact = `
const slots = [];
let cursor = 0;
let effects = [];
const changed = (a, b) =>
  !a || !b || a.length !== b.length || a.some((value, index) => !Object.is(value, b[index]));
function slot() {
  while (cursor >= slots.length) slots.push({});
  return slots[cursor++];
}
export function __reset() {
  slots.length = 0;
  cursor = 0;
  effects = [];
}
export function __begin() {
  cursor = 0;
  effects = [];
}
export function __end() {
  const pending = effects;
  effects = [];
  for (const entry of pending) {
    if (entry.cleanup) entry.cleanup();
    entry.cleanup = entry.fn();
  }
}
export function __unmount() {
  for (const entry of slots) {
    if (!entry.cleanup) continue;
    entry.cleanup();
    entry.cleanup = null;
  }
}
export function useState(initial) {
  const entry = slot();
  if (!("value" in entry))
    entry.value = typeof initial === "function" ? initial() : initial;
  const set = (next) => {
    const value = typeof next === "function" ? next(entry.value) : next;
    if (!Object.is(value, entry.value)) entry.value = value;
  };
  return [entry.value, set];
}
export function useRef(initial) {
  const entry = slot();
  if (!("ref" in entry)) entry.ref = { current: initial };
  return entry.ref;
}
function effect(fn, deps) {
  const entry = slot();
  if (!("deps" in entry) || changed(entry.deps, deps)) {
    entry.deps = deps;
    entry.fn = fn;
    effects.push(entry);
  }
}
export function useEffect(fn, deps) {
  effect(fn, deps);
}
export function useLayoutEffect(fn, deps) {
  effect(fn, deps);
}
export function useCallback(fn, deps) {
  const entry = slot();
  if (!("value" in entry) || changed(entry.deps, deps)) {
    entry.value = fn;
    entry.deps = deps;
  }
  return entry.value;
}
export function useMemo(fn, deps) {
  const entry = slot();
  if (!("value" in entry) || changed(entry.deps, deps)) {
    entry.value = fn();
    entry.deps = deps;
  }
  return entry.value;
}
`;
const reactUrl = "data:text/javascript;base64," + Buffer.from(fakeReact).toString("base64");
const loader = `
export async function resolve(specifier, context, nextResolve) {
  if (specifier === "react")
    return { url: ${JSON.stringify(reactUrl)}, format: "module", shortCircuit: true };
  if (specifier.startsWith(".") && !/\\.[cm]?[jt]s$/.test(specifier)) {
    try { return await nextResolve(specifier + ".ts", context); } catch {}
  }
  return nextResolve(specifier, context);
}`;
register("data:text/javascript," + encodeURIComponent(loader));

const react = await import(reactUrl);
const {
  createReadWriter,
  loadReadState,
  readId,
  saveReadState,
  useReadState,
  withReadItems,
  READ_SAVE_MS,
} = await import("../src/lib/readState.ts");

const KEY = "quivr-demo.read.v1";
const LIMIT = 2000;
const item = (index, at = "2026-02-01T00:00:00.000Z") => ({
  record_id: `r${index}`,
  version_id: `v${index}`,
  received_at: at,
});

function memoryStorage(initial) {
  const data = new Map();
  if (initial !== undefined) data.set(KEY, initial);
  let writes = 0;
  return {
    getItem(key) {
      return data.has(key) ? data.get(key) : null;
    },
    setItem(key, value) {
      writes += 1;
      data.set(key, value);
    },
    removeItem(key) {
      data.delete(key);
    },
    raw() {
      return data.get(KEY);
    },
    get writes() {
      return writes;
    },
  };
}

function eventSource() {
  const listeners = new Map();
  return {
    addEventListener(type, listener) {
      const set = listeners.get(type) ?? new Set();
      set.add(listener);
      listeners.set(type, set);
    },
    removeEventListener(type, listener) {
      listeners.get(type)?.delete(listener);
    },
    emit(type) {
      for (const listener of [...(listeners.get(type) ?? [])]) listener({ type });
    },
    count(type) {
      return listeners.get(type)?.size ?? 0;
    },
  };
}

function browser(t, storage) {
  const source = eventSource();
  const saved = new Map(
    ["localStorage", "window", "document"].map((name) => [
      name,
      Object.getOwnPropertyDescriptor(globalThis, name),
    ]),
  );
  globalThis.localStorage = storage;
  globalThis.window = source;
  globalThis.document = source;
  t.after(() => {
    for (const [name, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, name, descriptor);
      else delete globalThis[name];
    }
  });
  return source;
}

function mount() {
  react.__reset();
  const render = () => {
    react.__begin();
    const value = useReadState();
    react.__end();
    return value;
  };
  return {
    render,
    unmount: () => react.__unmount(),
  };
}

test("valid saved state is reused without a write; unreadable storage starts a first visit", (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.UTC(2026, 4, 1, 12) });
  const valid = JSON.stringify({
    since: "2026-01-01T00:00:00.000Z",
    read: ["a:b"],
  });
  const kept = memoryStorage(valid);
  assert.deepEqual(loadReadState(kept), {
    since: "2026-01-01T00:00:00.000Z",
    read: ["a:b"],
  });
  assert.equal(kept.writes, 0);

  const broken = memoryStorage("{not json");
  const fresh = loadReadState(broken);
  assert.deepEqual(fresh.read, []);
  assert.equal(fresh.since, new Date(Date.UTC(2026, 4, 1, 11)).toISOString());
  assert.equal(broken.writes, 1);
  assert.deepEqual(JSON.parse(broken.raw()), fresh);
});

test("read persistence coalesces rapid snapshots and flushes the latest at once", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  assert.equal(READ_SAVE_MS, 200);
  const writes = [];
  const writer = createReadWriter((state) => writes.push(state));
  const first = { since: "s", read: ["a"] };
  const second = { since: "s", read: ["a", "b"] };
  const third = { since: "s", read: ["a", "b", "c"] };

  writer.write(first);
  t.mock.timers.tick(100);
  writer.write(second);
  t.mock.timers.tick(READ_SAVE_MS - 1);
  assert.deepEqual(writes, []);
  t.mock.timers.tick(1);
  assert.deepEqual(writes, [second]);

  writer.write(third);
  writer.flush();
  assert.deepEqual(writes, [second, third], "a flush does not wait for the delay");
  t.mock.timers.tick(READ_SAVE_MS * 2);
  assert.deepEqual(writes, [second, third], "the flushed timer is cancelled");
  writer.flush();
  assert.deepEqual(writes, [second, third], "a flush with nothing pending writes nothing");
});

test("mark all deduplicates stored and repeated ids in one pass", () => {
  const state = { since: "s", read: ["r0:v0", "r1:v1"] };
  const known = new Set(state.read);
  const next = withReadItems(
    state,
    [item(1), item(2), item(2), item(3), item(2)],
    known,
  );
  assert.deepEqual(next.read, ["r0:v0", "r1:v1", "r2:v2", "r3:v3"]);
  for (const key of next.read) assert.equal(known.has(key), true);
  assert.equal(
    withReadItems(next, [item(1)], known),
    next,
    "already-read items keep the same state",
  );
});

test("the 2,000-id cap keeps the newest ids and evicts them from the guard", () => {
  const state = {
    since: "s",
    read: Array.from({ length: LIMIT }, (_, index) => `r${index}:v${index}`),
  };
  const known = new Set(state.read);
  const next = withReadItems(
    state,
    Array.from({ length: 150 }, (_, index) => item(index + LIMIT)),
    known,
  );
  assert.equal(next.read.length, LIMIT);
  assert.equal(next.read[0], "r150:v150");
  assert.equal(next.read.at(-1), `r${LIMIT + 149}:v${LIMIT + 149}`);
  assert.equal(known.has("r0:v0"), false);
  assert.equal(known.has("r149:v149"), false);
  assert.equal(known.has(`r${LIMIT}:v${LIMIT}`), true);
  assert.equal(known.size, LIMIT);
});

test("marking one read never scans the 2,000-id array with includes", (t) => {
  t.mock.timers.enable({
    apis: ["setTimeout", "Date"],
    now: Date.UTC(2026, 0, 15, 12),
  });
  const read = Array.from({ length: LIMIT }, (_, index) => `r${index}:v${index}`);
  const storage = memoryStorage(
    JSON.stringify({ since: "2026-01-01T00:00:00.000Z", read }),
  );
  const source = browser(t, storage);
  const harness = mount();
  let value = harness.render();
  Object.defineProperty(value.readIds, "includes", {
    value() {
      throw new Error("markRead scanned the read array");
    },
  });

  const fresh = item(LIMIT);
  assert.equal(value.isUnread(fresh), true);
  assert.doesNotThrow(() => value.markRead(fresh));
  assert.equal(value.isUnread(fresh), false);

  value = harness.render();
  assert.equal(value.readIds.length, LIMIT);
  assert.equal(value.readIds.includes("r0:v0"), false);
  assert.equal(value.readIds.at(-1), readId(fresh));

  source.emit("pagehide");
  const saved = JSON.parse(storage.raw());
  assert.equal(saved.read.at(-1), readId(fresh));
  harness.unmount();
});

test("a click followed by a reload is persisted by pagehide", (t) => {
  t.mock.timers.enable({
    apis: ["setTimeout", "Date"],
    now: Date.UTC(2026, 0, 15, 12),
  });
  const storage = memoryStorage();
  const source = browser(t, storage);
  const first = mount();
  let value = first.render();
  const opened = item(1, "2026-01-15T12:00:00.000Z");

  assert.equal(value.isUnread(opened), true);
  value.markRead(opened);
  assert.equal(value.isUnread(opened), false);
  assert.equal(storage.writes, 1, "the first visit wrote once; the click is still queued");
  source.emit("pagehide");
  assert.equal(storage.writes, 2);
  first.unmount();
  assert.equal(source.count("pagehide"), 0);
  assert.equal(source.count("beforeunload"), 0);
  assert.equal(source.count("visibilitychange"), 0);

  const reloaded = mount();
  value = reloaded.render();
  assert.equal(value.isUnread(opened), false);
  assert.deepEqual(value.readIds, [readId(opened)]);
  reloaded.unmount();
});

test("rapid clicks coalesce into one write and visibility, unload and pagehide all flush", (t) => {
  t.mock.timers.enable({
    apis: ["setTimeout", "Date"],
    now: Date.UTC(2026, 0, 15, 12),
  });
  const storage = memoryStorage();
  const source = browser(t, storage);
  const harness = mount();
  let value = harness.render();

  value.markRead(item(1));
  value.markRead(item(2));
  value.markRead(item(1));
  assert.equal(storage.writes, 1, "only the first visit has been written");
  t.mock.timers.tick(READ_SAVE_MS);
  assert.equal(storage.writes, 2, "three clicks produce one coalesced write");
  assert.deepEqual(JSON.parse(storage.raw()).read, ["r1:v1", "r2:v2"]);

  value.markRead(item(3));
  source.emit("visibilitychange");
  assert.equal(storage.writes, 3);
  assert.deepEqual(JSON.parse(storage.raw()).read, ["r1:v1", "r2:v2", "r3:v3"]);

  value.markRead(item(4));
  source.emit("beforeunload");
  assert.equal(storage.writes, 4);
  assert.deepEqual(JSON.parse(storage.raw()).read, [
    "r1:v1",
    "r2:v2",
    "r3:v3",
    "r4:v4",
  ]);

  value.markRead(item(5));
  source.emit("pagehide");
  assert.equal(storage.writes, 5);
  assert.deepEqual(JSON.parse(storage.raw()).read, [
    "r1:v1",
    "r2:v2",
    "r3:v3",
    "r4:v4",
    "r5:v5",
  ]);

  value = harness.render();
  assert.deepEqual(value.readIds, ["r1:v1", "r2:v2", "r3:v3", "r4:v4", "r5:v5"]);
  assert.equal(source.count("pagehide"), 1);
  assert.equal(source.count("beforeunload"), 1);
  assert.equal(source.count("visibilitychange"), 1);
  harness.unmount();
});

test("mark everything read clears the guard and persists the new visit", (t) => {
  t.mock.timers.enable({
    apis: ["setTimeout", "Date"],
    now: Date.UTC(2026, 0, 15, 12),
  });
  const storage = memoryStorage(
    JSON.stringify({
      since: "2025-12-01T00:00:00.000Z",
      read: ["r1:v1"],
    }),
  );
  const source = browser(t, storage);
  const harness = mount();
  let value = harness.render();
  const earlier = item(2, "2026-01-01T00:00:00.000Z");
  assert.equal(value.isUnread(earlier), true);

  value.markEverythingRead();
  value = harness.render();
  assert.deepEqual(value.readIds, []);
  assert.equal(value.isUnread(earlier), false);
  assert.equal(
    value.since,
    new Date(Date.UTC(2026, 0, 15, 12)).toISOString(),
  );

  source.emit("pagehide");
  assert.deepEqual(JSON.parse(storage.raw()), {
    since: "2026-01-15T12:00:00.000Z",
    read: [],
  });
  harness.unmount();
});

test("a storage quota error neither escapes nor loses this page's read state", (t) => {
  t.mock.timers.enable({
    apis: ["setTimeout", "Date"],
    now: Date.UTC(2026, 0, 15, 12),
  });
  const quota = {
    getItem() {
      return null;
    },
    setItem() {
      throw new Error("quota exceeded");
    },
  };
  const source = browser(t, quota);
  assert.doesNotThrow(() =>
    saveReadState({ since: "s", read: ["a:b"] }, quota),
  );

  const harness = mount();
  const value = harness.render();
  const opened = item(1, "2026-01-15T12:00:00.000Z");
  assert.equal(value.isUnread(opened), true);
  assert.doesNotThrow(() => value.markRead(opened));
  assert.equal(value.isUnread(opened), false);
  assert.doesNotThrow(() => source.emit("pagehide"));
  assert.equal(value.isUnread(opened), false);
  harness.unmount();
});
