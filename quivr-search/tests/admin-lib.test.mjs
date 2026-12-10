// The Admin stream's client rules: French durations keep a non-breaking
// space, the flow sorts newest first, the first stream open reuses the
// snapshot instead of fetching twice, a snapshot keeps newer stream steps,
// and fresh-row expiry shares one timer that unmounting clears.
import assert from "node:assert/strict";
import test from "node:test";
import { register } from "node:module";

// admin.ts calls React hooks, which a node --test process has no renderer for.
// This module keeps one render's state, refs and effect so the stream can be
// mounted, driven through its EventSource, and unmounted here.
const fakeReact = `
export function useState(initial) {
  const h = globalThis.__reactHarness;
  const index = h.stateIndex++;
  if (index === h.states.length)
    h.states.push(typeof initial === "function" ? initial() : initial);
  const set = (value) => {
    h.states[index] = typeof value === "function" ? value(h.states[index]) : value;
  };
  return [h.states[index], set];
}
export function useRef(initial) {
  const h = globalThis.__reactHarness;
  const index = h.refIndex++;
  if (index === h.refs.length) h.refs.push({ current: initial });
  return h.refs[index];
}
export function useEffect(effect) {
  globalThis.__reactHarness.effects.push(effect);
}
export function useCallback(callback) {
  return callback;
}
`;
const reactModule = "data:text/javascript," + encodeURIComponent(fakeReact);
const loader = `
const react = ${JSON.stringify(reactModule)};
export async function resolve(specifier, context, nextResolve) {
  if (specifier === "react") return { url: react, shortCircuit: true };
  if (specifier.startsWith(".") && !/\\.[cm]?[jt]s$/.test(specifier)) {
    try { return await nextResolve(specifier + ".ts", context); } catch {}
  }
  return nextResolve(specifier, context);
}`;
register("data:text/javascript," + encodeURIComponent(loader));

const { duration, short, useAdminStream } = await import("../src/lib/admin.ts");
const NBSP = "\u00a0";

class FakeEventSource {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSED = 2;
  static instances = [];

  constructor(url) {
    this.url = url;
    this.readyState = FakeEventSource.CONNECTING;
    this.listeners = new Map();
    FakeEventSource.instances.push(this);
  }

  addEventListener(type, listener) {
    const list = this.listeners.get(type) ?? [];
    list.push(listener);
    this.listeners.set(type, list);
  }

  emit(type, payload) {
    const event = { data: JSON.stringify(payload) };
    for (const listener of this.listeners.get(type) ?? []) listener(event);
  }

  open() {
    this.readyState = FakeEventSource.OPEN;
    this.onopen?.();
  }

  fail(readyState = FakeEventSource.CONNECTING) {
    this.readyState = readyState;
    this.onerror?.();
  }

  close() {
    this.readyState = FakeEventSource.CLOSED;
  }
}

const install = (t, fetchImpl) => {
  FakeEventSource.instances = [];
  const saved = {
    EventSource: globalThis.EventSource,
    fetch: globalThis.fetch,
    requestAnimationFrame: globalThis.requestAnimationFrame,
  };
  globalThis.EventSource = FakeEventSource;
  globalThis.fetch = fetchImpl;
  globalThis.requestAnimationFrame = (callback) => {
    callback();
    return 0;
  };
  t.after(() => {
    for (const [key, value] of Object.entries(saved)) {
      if (value === undefined) delete globalThis[key];
      else globalThis[key] = value;
    }
  });
};

const mount = (t) => {
  const harness = {
    stateIndex: 0,
    refIndex: 0,
    states: [],
    refs: [],
    effects: [],
  };
  globalThis.__reactHarness = harness;
  useAdminStream(() => {});
  assert.equal(harness.effects.length, 1, "one effect after mounting");
  harness.cleanup = harness.effects[0]();
  t.after(() => {
    harness.cleanup?.();
    delete globalThis.__reactHarness;
  });
  return harness;
};

const stream = () => FakeEventSource.instances.at(-1);
const freshOf = (harness) =>
  harness.states.find((value) => value instanceof Set);
const rowsOf = (harness) => harness.states.find(Array.isArray);

const doc = (version_id, accepted_at) => ({
  version_id,
  steps: accepted_at ? { accepted_at } : {},
});

const snapshot = (documents = []) =>
  Response.json({ documents, stats: {}, live: false });

const settle = async () => {
  for (let i = 0; i < 3; i += 1) {
    await new Promise((resolve) => setImmediate(resolve));
  }
};

test("durations keep French formatting with a non-breaking space", () => {
  assert.equal(duration(12), `12${NBSP}ms`);
  assert.equal(duration(999), `999${NBSP}ms`);
  assert.equal(duration(1000), `1,00${NBSP}s`);
  assert.equal(duration(1840), `1,84${NBSP}s`);
  assert.equal(duration(42_100), `42,1${NBSP}s`);
  assert.equal(duration(185_000), `3${NBSP}min 05${NBSP}s`);
  assert.equal(duration(7_800_000), `2${NBSP}h 10${NBSP}min`);

  assert.equal(short(640), `640${NBSP}ms`);
  assert.equal(short(1840), `1,8${NBSP}s`);
  assert.equal(short(42_000), `42${NBSP}s`);
  assert.equal(short(185_000), `3${NBSP}min`);
  assert.equal(short(7_200_000), `2${NBSP}h`);
});

test("the flow keeps the newest accepted documents first", (t) => {
  install(t, () => new Promise(() => {}));
  const harness = mount(t);
  stream().emit("documents", {
    items: [
      doc("b", "2026-01-01T00:00:00Z"),
      doc("c", "2026-01-02T00:00:00Z"),
      doc("a", "2026-01-01T00:00:00Z"),
      doc("d", ""),
    ],
  });

  assert.deepEqual(
    rowsOf(harness).map((row) => row.version_id),
    ["c", "b", "a", "d"],
  );
});

test("a reconnection rereads the snapshot but the first open does not", async (t) => {
  let calls = 0;
  install(t, () => {
    calls += 1;
    return Promise.resolve(snapshot());
  });
  const harness = mount(t);
  const source = stream();

  source.open();
  await settle();
  assert.equal(calls, 1, "the first open reuses the initial snapshot");

  source.fail(FakeEventSource.CONNECTING);
  assert.equal(calls, 1, "a lost stream does not refetch by itself");

  source.open();
  await settle();
  assert.equal(calls, 2, "a reconnection rereads the snapshot");

  harness.cleanup();
});

test("a snapshot keeps the newer steps the stream already delivered", async (t) => {
  const pending = Promise.withResolvers();
  install(t, () => pending.promise);
  const harness = mount(t);

  stream().emit("documents", {
    items: [
      {
        version_id: "v",
        steps: {
          accepted_at: "2026-01-01T00:00:00Z",
          materialized_at: "2026-01-01T00:00:01Z",
          segmented_at: "2026-01-01T00:00:02Z",
        },
      },
    ],
  });
  pending.resolve(
    snapshot([
      {
        version_id: "v",
        steps: { accepted_at: "2026-01-01T00:00:00Z" },
      },
    ]),
  );
  await settle();

  assert.deepEqual(
    Object.keys(rowsOf(harness)[0].steps).sort(),
    ["accepted_at", "materialized_at", "segmented_at"],
  );
});

test("fresh rows expire on their own deadline and unmount clears the timer", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout", "Date"], now: 1000 });
  install(t, () => new Promise(() => {}));
  const harness = mount(t);
  const source = stream();

  source.emit("documents", {
    items: [doc("a", "2026-01-01T00:00:00Z"), doc("b", "2026-01-01T00:00:01Z")],
  });
  assert.deepEqual([...freshOf(harness)].sort(), ["a", "b"]);

  t.mock.timers.tick(1999);
  assert.deepEqual([...freshOf(harness)].sort(), ["a", "b"]);

  source.emit("documents", {
    items: [doc("c", "2026-01-01T00:00:02Z")],
  });
  t.mock.timers.tick(1);
  assert.deepEqual([...freshOf(harness)], ["c"], "the first burst expires on time");

  t.mock.timers.tick(1998);
  assert.deepEqual([...freshOf(harness)], ["c"]);
  t.mock.timers.tick(1);
  assert.equal(freshOf(harness).size, 0, "a later burst keeps its own deadline");

  source.emit("documents", {
    items: [doc("d", "2026-01-01T00:00:03Z")],
  });
  assert.deepEqual([...freshOf(harness)], ["d"]);

  harness.cleanup();
  t.mock.timers.tick(2000);
  assert.deepEqual(
    [...freshOf(harness)],
    ["d"],
    "unmounting cleared the expiry timer",
  );
});
