// Polling keeps a hidden tab still: its timer is cleared, one refresh runs
// when the page is shown again, and unmounting removes both timer and listener.
import assert from "node:assert/strict";
import test from "node:test";
import { register } from "node:module";

// numbers.ts imports its siblings without extensions, as Vite resolves them;
// Node's type stripping needs the extension to load them here.
const loader = `export async function resolve(specifier, context, nextResolve) {
  if (specifier.startsWith(".") && !/\\.[cm]?[jt]s$/.test(specifier)) {
    try { return await nextResolve(specifier + ".ts", context); } catch {}
  }
  return nextResolve(specifier, context);
}`;
register("data:text/javascript," + encodeURIComponent(loader));
const { pollWhileVisible } = await import("../src/lib/numbers.ts");

function visibility(initial = "visible") {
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

test("a hidden tab holds its poll, then refreshes once and resumes when shown", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const source = visibility();
  let refreshes = 0;
  const stop = pollWhileVisible(() => (refreshes += 1), 1000, source);

  assert.equal(source.listeners, 1);
  t.mock.timers.tick(999);
  assert.equal(refreshes, 0);
  t.mock.timers.tick(1);
  assert.equal(refreshes, 1);

  source.change("hidden");
  t.mock.timers.tick(5000);
  assert.equal(refreshes, 1);

  source.change("visible");
  t.mock.timers.tick(0);
  assert.equal(refreshes, 2);
  t.mock.timers.tick(999);
  assert.equal(refreshes, 2);
  t.mock.timers.tick(1);
  assert.equal(refreshes, 3);

  stop();
  assert.equal(source.listeners, 0);
  assert.equal(source.added, 1);
  assert.equal(source.removed, 1);
  t.mock.timers.tick(10000);
  assert.equal(refreshes, 3);
});

test("a page already hidden waits for visibility before its first poll", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const source = visibility("hidden");
  let refreshes = 0;
  const stop = pollWhileVisible(() => (refreshes += 1), 1000, source);

  t.mock.timers.tick(10000);
  assert.equal(refreshes, 0);

  source.change("visible");
  t.mock.timers.tick(0);
  assert.equal(refreshes, 1);
  t.mock.timers.tick(1000);
  assert.equal(refreshes, 2);

  stop();
  assert.equal(source.listeners, 0);
});

test("the delay is read again after each poll", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const source = visibility();
  let refreshes = 0;
  let wait = 500;
  const stop = pollWhileVisible(
    () => {
      refreshes += 1;
      wait = 2000;
    },
    () => wait,
    source,
  );

  t.mock.timers.tick(500);
  assert.equal(refreshes, 1);
  t.mock.timers.tick(1999);
  assert.equal(refreshes, 1);
  t.mock.timers.tick(1);
  assert.equal(refreshes, 2);
  stop();
});
