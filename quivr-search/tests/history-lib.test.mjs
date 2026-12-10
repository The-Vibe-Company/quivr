// History's client rules: French UTC day labels stay exact and are formatted
// once per day in bounded caches, the time zone is resolved once, and the hook
// serves the last answer while it revalidates, drops stale replies, pauses
// while hidden, and tears down its poll and listeners on unmount.
import assert from "node:assert/strict";
import test from "node:test";
import { register } from "node:module";

// history.ts calls React hooks, which a node --test process has no renderer
// for. This module keeps one render's state and refs and records its effect so
// the hook can be mounted, driven through visibility changes, and unmounted.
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

const {
  clearHistoryCache,
  dayLabel,
  dayName,
  dayTick,
  fetchHistory,
  useHistory,
} = await import("../src/lib/history.ts");

const history = (total) => ({
  time_zone: "Europe/Paris",
  total,
  undated: 0,
  first_day: "2026-10-01",
  today: "2026-10-05",
  truncated: false,
  days: [{ day: "2026-10-05", count: total }],
});

const settle = async () => {
  for (let i = 0; i < 4; i += 1) await new Promise((resolve) => setImmediate(resolve));
};

function fakeDocument(initial = "visible") {
  const listeners = new Set();
  return {
    visibilityState: initial,
    added: 0,
    removed: 0,
    addEventListener(type, listener) {
      assert.equal(type, "visibilitychange");
      this.added += 1;
      listeners.add(listener);
    },
    removeEventListener(type, listener) {
      assert.equal(type, "visibilitychange");
      this.removed += 1;
      listeners.delete(listener);
    },
    change(state) {
      this.visibilityState = state;
      for (const listener of [...listeners]) listener();
    },
    get listeners() {
      return listeners.size;
    },
  };
}

const install = (t, fetchImpl) => {
  const saved = { fetch: globalThis.fetch, document: globalThis.document };
  const document = fakeDocument();
  globalThis.fetch = fetchImpl;
  globalThis.document = document;
  t.after(() => {
    for (const [key, value] of Object.entries(saved)) {
      if (value === undefined) delete globalThis[key];
      else globalThis[key] = value;
    }
  });
  return document;
};

const mount = (t, onUnauthorized = () => {}) => {
  const harness = {
    stateIndex: 0,
    refIndex: 0,
    states: [],
    refs: [],
    effects: [],
  };
  globalThis.__reactHarness = harness;
  useHistory(onUnauthorized);
  assert.equal(harness.effects.length, 1, "one effect after mounting");
  const cleanup = harness.effects[0]();
  let cleaned = false;
  const once = () => {
    if (cleaned) return;
    cleaned = true;
    cleanup();
  };
  t.after(() => {
    once();
    delete globalThis.__reactHarness;
  });
  return { harness, cleanup: once, status: () => harness.states[1] };
};

test("day labels keep their exact French UTC strings", () => {
  assert.equal(dayLabel("2026-10-05"), "lun. 5 oct. 2026");
  assert.equal(dayTick("2026-10-05"), "5 oct.");
  assert.equal(dayName("2026-10-05"), "5 octobre 2026");
});

test("a day is formatted once, and each label cache stays bounded", (t) => {
  clearHistoryCache();
  t.after(clearHistoryCache);
  const descriptor = Object.getOwnPropertyDescriptor(
    Intl.DateTimeFormat.prototype,
    "format",
  );
  let formats = 0;
  Object.defineProperty(Intl.DateTimeFormat.prototype, "format", {
    configurable: true,
    get() {
      const format = descriptor.get.call(this);
      return (date) => {
        formats += 1;
        return format(date);
      };
    },
  });
  t.after(() =>
    Object.defineProperty(Intl.DateTimeFormat.prototype, "format", descriptor),
  );

  dayLabel("2026-10-05");
  const first = formats;
  assert.equal(dayLabel("2026-10-05"), "lun. 5 oct. 2026");
  assert.equal(formats, first, "a repeated day comes from the cache");

  clearHistoryCache();
  const days = Array.from({ length: 513 }, (_, i) =>
    new Date(Date.UTC(2020, 0, 1) + i * 86_400_000).toISOString().slice(0, 10),
  );
  for (const day of days) dayName(day);
  const filled = formats;
  dayName(days[0]);
  assert.equal(formats, filled + 1, "the oldest of 513 days was evicted");
  const reread = formats;
  dayName(days[512]);
  assert.equal(formats, reread, "the newest day is still cached");
});

test("the time zone is resolved once and reused by every read", async (t) => {
  clearHistoryCache();
  t.after(clearHistoryCache);
  const resolved = t.mock.method(Intl.DateTimeFormat.prototype, "resolvedOptions");
  const fetch = t.mock.method(globalThis, "fetch", async () =>
    Response.json(history(1)),
  );

  await fetchHistory();
  const resolvedOnce = resolved.mock.callCount();
  await fetchHistory();

  assert.equal(resolved.mock.callCount(), resolvedOnce, "the zone is cached");
  assert.equal(fetch.mock.callCount(), 2);
  assert.equal(
    fetch.mock.calls[0].arguments[0],
    fetch.mock.calls[1].arguments[0],
    "both reads ask for the same zone",
  );
  assert.match(fetch.mock.calls[0].arguments[0], /^\/demo\/admin\/history\?tz=/);
});

test("the last answer is shown at once while it is reread", async (t) => {
  clearHistoryCache();
  t.after(clearHistoryCache);
  let calls = 0;
  install(
    t,
    t.mock.method(globalThis, "fetch", async () =>
      Response.json(history(++calls)),
    ),
  );

  const first = mount(t);
  await settle();
  assert.equal(first.harness.states[0].total, 1);
  assert.equal(first.status(), "ready");
  first.cleanup();

  const second = mount(t);
  assert.equal(second.harness.states[0].total, 1, "the cache answers before the read");
  assert.equal(second.status(), "ready", "no loading skeleton over a warm answer");
  await settle();
  assert.equal(second.harness.states[0].total, 2, "the reread replaces the cache");
  assert.equal(calls, 2);
});

test("without a document the hook reads once and schedules no listener", async (t) => {
  clearHistoryCache();
  t.after(clearHistoryCache);
  const saved = globalThis.document;
  delete globalThis.document;
  t.after(() => {
    if (saved !== undefined) globalThis.document = saved;
  });
  let calls = 0;
  t.mock.method(globalThis, "fetch", async () =>
    Response.json(history(++calls)),
  );

  const mounted = mount(t);
  await settle();
  assert.equal(calls, 1);
  assert.equal(mounted.harness.states[0].total, 1);
});

test("an older answer arriving last never overwrites a newer one", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  clearHistoryCache();
  t.after(clearHistoryCache);
  const responses = [];
  install(
    t,
    t.mock.method(globalThis, "fetch", () => {
      const response = Promise.withResolvers();
      responses.push(response);
      return response.promise;
    }),
  );

  const mounted = mount(t);
  await settle();
  assert.equal(responses.length, 1, "the first read");
  t.mock.timers.tick(60_000);
  await settle();
  assert.equal(responses.length, 2, "the poll starts another read");

  responses[1].resolve(Response.json(history(20)));
  await settle();
  assert.equal(mounted.harness.states[0].total, 20);

  responses[0].resolve(Response.json(history(10)));
  await settle();
  assert.equal(mounted.harness.states[0].total, 20, "the stale answer is dropped");
});

test("a hidden tab pauses, a shown one wakes, and unmount clears the listener", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  clearHistoryCache();
  t.after(clearHistoryCache);
  let calls = 0;
  const signals = [];
  const document = install(
    t,
    t.mock.method(globalThis, "fetch", (_path, init) => {
      calls += 1;
      signals.push(init?.signal);
      return Promise.resolve(Response.json(history(calls)));
    }),
  );

  const mounted = mount(t);
  await settle();
  assert.equal(calls, 1, "the first read runs at once");
  assert.equal(document.listeners, 1);

  t.mock.timers.tick(60_000);
  await settle();
  assert.equal(calls, 2, "the visible tab polls every minute");

  document.change("hidden");
  t.mock.timers.tick(180_000);
  await settle();
  assert.equal(calls, 2, "a hidden tab asks nothing");

  document.change("visible");
  t.mock.timers.tick(0);
  await settle();
  assert.equal(calls, 3, "showing the page refreshes at once");

  mounted.cleanup();
  assert.equal(document.listeners, 0);
  assert.equal(document.added, 1);
  assert.equal(document.removed, 1);
  assert.equal(signals.at(-1)?.aborted, true, "the read is aborted on unmount");
  t.mock.timers.tick(180_000);
  await settle();
  assert.equal(calls, 3, "no poll survives the unmount");
});

test("a 403 halts polling without asking the page to sign out", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  clearHistoryCache();
  t.after(clearHistoryCache);
  let calls = 0;
  let unauthorized = 0;
  install(
    t,
    t.mock.method(globalThis, "fetch", async () => {
      calls += 1;
      return Response.json({ message: "Interdit" }, { status: 403 });
    }),
  );

  const mounted = mount(t, () => (unauthorized += 1));
  await settle();
  assert.equal(mounted.status(), "unavailable");
  t.mock.timers.tick(180_000);
  await settle();
  assert.equal(calls, 1, "a refused key stops the poll");
  assert.equal(unauthorized, 0);
});

test("a 401 asks the page to sign out and leaves the poll running", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  clearHistoryCache();
  t.after(clearHistoryCache);
  let calls = 0;
  let unauthorized = 0;
  install(
    t,
    t.mock.method(globalThis, "fetch", async () => {
      calls += 1;
      return Response.json({ message: "Session expirée" }, { status: 401 });
    }),
  );

  const mounted = mount(t, () => (unauthorized += 1));
  await settle();
  assert.equal(unauthorized, 1);
  assert.equal(mounted.status(), "loading");
  t.mock.timers.tick(60_000);
  await settle();
  assert.equal(calls, 2, "a renewal may still make the next poll useful");
  assert.equal(unauthorized, 2);
});

test("a 401 clears the warm cache and data so the next session starts empty", async (t) => {
  clearHistoryCache();
  t.after(clearHistoryCache);
  let calls = 0;
  let unauthorized = 0;
  const third = Promise.withResolvers();
  install(
    t,
    t.mock.method(globalThis, "fetch", () => {
      calls += 1;
      if (calls === 1) return Promise.resolve(Response.json(history(42)));
      if (calls === 2)
        return Promise.resolve(
          Response.json({ message: "Session expirée" }, { status: 401 }),
        );
      return third.promise;
    }),
  );

  const first = mount(t);
  await settle();
  assert.equal(first.harness.states[0].total, 42);
  assert.equal(first.status(), "ready");
  first.cleanup();

  const second = mount(t, () => (unauthorized += 1));
  assert.equal(second.harness.states[0].total, 42, "starts warm from cache");
  await settle();
  assert.equal(unauthorized, 1);
  assert.equal(second.harness.states[0], null, "401 clears active data");
  assert.equal(second.status(), "loading");
  second.cleanup();

  const nextSession = mount(t);
  assert.equal(
    nextSession.harness.states[0],
    null,
    "subsequent session does not hydrate previous session history",
  );
  assert.equal(nextSession.status(), "loading");
  nextSession.cleanup();
});

test("a 403 from a warm cache clears data and cache and transitions to unavailable", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  clearHistoryCache();
  t.after(clearHistoryCache);
  let calls = 0;
  let unauthorized = 0;
  const third = Promise.withResolvers();
  install(
    t,
    t.mock.method(globalThis, "fetch", () => {
      calls += 1;
      if (calls === 1) return Promise.resolve(Response.json(history(42)));
      if (calls === 2)
        return Promise.resolve(
          Response.json({ message: "Interdit" }, { status: 403 }),
        );
      return third.promise;
    }),
  );

  const first = mount(t);
  await settle();
  assert.equal(first.harness.states[0].total, 42);
  assert.equal(first.status(), "ready");
  first.cleanup();

  const second = mount(t, () => (unauthorized += 1));
  assert.equal(second.harness.states[0].total, 42, "starts warm from cache");
  assert.equal(second.status(), "ready");
  await settle();
  assert.equal(second.harness.states[0], null, "403 clears stale data");
  assert.equal(second.status(), "unavailable");
  assert.equal(unauthorized, 0);

  t.mock.timers.tick(180_000);
  await settle();
  assert.equal(calls, 2, "403 stops polling");
  second.cleanup();

  const remount = mount(t);
  assert.equal(
    remount.harness.states[0],
    null,
    "403 clears module cache so remount does not flash stale data",
  );
  assert.equal(remount.status(), "loading");
  remount.cleanup();
});

test("clearHistoryCache discards an in-flight read from an earlier session", async (t) => {
  clearHistoryCache();
  t.after(clearHistoryCache);
  const first = Promise.withResolvers();
  const second = Promise.withResolvers();
  let calls = 0;
  install(
    t,
    t.mock.method(globalThis, "fetch", () => {
      calls += 1;
      return calls === 1 ? first.promise : second.promise;
    }),
  );

  const mounted = mount(t);
  await settle();
  clearHistoryCache();
  first.resolve(Response.json(history(99)));
  await settle();
  assert.equal(mounted.harness.states[0], null);
  mounted.cleanup();

  const next = mount(t);
  assert.equal(next.harness.states[0], null, "pre-clear read did not repopulate cache");
  assert.equal(next.status(), "loading");
  next.cleanup();
});
