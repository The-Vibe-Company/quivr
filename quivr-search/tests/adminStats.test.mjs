import assert from "node:assert/strict";
import test from "node:test";
import {
  clearAdminStats,
  hourWindowStats,
  readAdminStats,
} from "../src/lib/adminStats.ts";

const series = (window, marker) => ({
  window,
  resolution_seconds: 3600,
  from: "2026-09-30T11:00:00Z",
  to: "2026-09-30T12:00:00Z",
  marker,
  items: [],
});

test("a sibling section keeps its shared read when another unmounts", async (t) => {
  t.after(clearAdminStats);
  clearAdminStats();
  const response = Promise.withResolvers();
  const fetch = t.mock.method(globalThis, "fetch", () => response.promise);
  const unmounted = new AbortController();
  const watching = new AbortController();

  const leaving = readAdminStats("steps", "1h", unmounted.signal, undefined, true);
  const sibling = readAdminStats("steps", "1h", watching.signal, undefined, false);
  await Promise.resolve();
  assert.equal(fetch.mock.callCount(), 1, "the second section joins the in-flight read");

  unmounted.abort();
  response.resolve(Response.json(series("1h", "shared")));
  assert.equal((await sibling).marker, "shared");
  assert.equal((await leaving).marker, "shared");
});

test("a read from before a refusal never refills the cache", async (t) => {
  t.after(clearAdminStats);
  clearAdminStats();
  const stale = Promise.withResolvers();
  const fresh = Promise.withResolvers();
  let calls = 0;
  const fetch = t.mock.method(globalThis, "fetch", () =>
    ++calls === 1 ? stale.promise : fresh.promise,
  );

  const before = readAdminStats("steps", "1h", undefined, undefined, true);
  await Promise.resolve();
  clearAdminStats();
  stale.resolve(Response.json(series("1h", "stale")));
  assert.equal((await before).marker, "stale");

  const after = readAdminStats("steps", "1h", undefined, undefined, false);
  await Promise.resolve();
  assert.equal(fetch.mock.callCount(), 2, "the refused read's answer was not cached");
  fresh.resolve(Response.json(series("1h", "fresh")));
  assert.equal((await after).marker, "fresh");
});

test("plugin states never read another window as the last hour", () => {
  const day = series("24h", "day");
  const hour = series("1h", "hour");

  assert.equal(hourWindowStats("1h", day, hour), hour);
  assert.equal(hourWindowStats("1h", hour, day), hour);
  assert.equal(hourWindowStats("24h", day, hour), hour);
  assert.equal(hourWindowStats("1h", null, hour), hour);
});
