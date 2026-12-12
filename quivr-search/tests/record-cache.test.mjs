import assert from "node:assert/strict";
import test from "node:test";
import { fetchVersion, streamExplore } from "../src/lib/explore.ts";
import { clearExplorerScope, syncFacetScope } from "../src/lib/facetCache.ts";
import {
  clearExplorerCache,
  loadRecord,
  loadVersion,
  peekRecord,
  peekVersion,
  recentExplore,
  rememberVersion,
} from "../src/lib/recordCache.ts";

test("Explorer readers share in-flight records and reuse their versions", async (t) => {
  t.after(clearExplorerCache);
  let current = "v2";
  const fetch = t.mock.method(globalThis, "fetch", async (path) =>
    Response.json(path.includes("/versions/")
      ? { version_id: "v1" }
      : { record: { record_id: "r" }, version: { version_id: current } }),
  );
  const hover = loadRecord("r", "v2");
  assert.strictEqual(loadRecord("r", "v2"), hover);
  const detail = await hover;
  assert.strictEqual(peekRecord("r", "v2"), detail);
  assert.strictEqual(await loadVersion("r", "v2"), detail.version);
  assert.strictEqual(await loadRecord("r"), detail);
  assert.equal(fetch.mock.callCount(), 1);

  current = "v3";
  assert.equal((await loadRecord("r", "v3")).version.version_id, "v3");
  await loadVersion("r", "v1");
  await loadVersion("r", "v1");
  assert.equal(fetch.mock.callCount(), 3);
});

test("recent Explorer pages are bounded, expire, and can be cleared", (t) => {
  t.after(clearExplorerCache);
  t.mock.timers.enable({ apis: ["Date"], now: 0 });
  for (let i = 0; i < 10; i++)
    recentExplore.set(String(i), { page: { items: [] }, lead: {} });
  assert.ok(recentExplore.get("0"));
  recentExplore.set("10", { page: { items: [] }, lead: {} });
  assert.equal(recentExplore.get("1"), undefined);
  assert.ok(recentExplore.get("0"));
  t.mock.timers.tick(15_000);
  assert.equal(recentExplore.get("0"), undefined);
  recentExplore.set("11", { page: { items: [] }, lead: {} });
  clearExplorerCache();
  assert.equal(recentExplore.get("11"), undefined);
});

test("a refined page drops withdrawn or superseded previews without losing readable history", async (t) => {
  t.after(clearExplorerCache);
  const page = (...ids) => ({ items: ids.map((record_id) => ({ record_id, version_id: "v1" })) });
  const fast = page("kept", "removed", "pending", "corrected");
  const deep = page("added", "kept");
  deep.items.push({ record_id: "corrected", version_id: "v2" });
  const started = Promise.withResolvers();
  const release = Promise.withResolvers();
  let correctedReads = 0;
  t.mock.method(globalThis, "fetch", async (url) => {
    if (url.startsWith("/demo/explore/stream")) {
      return new Response(`event: fast\ndata: ${JSON.stringify(fast)}\n\nevent: deep\ndata: ${JSON.stringify(deep)}\n\n`, {
        headers: { "Content-Type": "text/event-stream" },
      });
    }
    if (url.endsWith("/corrected")) {
      if (++correctedReads > 1) return Response.json({ version: { version_id: "v2" } });
      started.resolve();
      await release.promise;
    }
    if (url.endsWith("/pending") || url.endsWith("/old")) await release.promise;
    return Response.json({ record: { record_id: url.split("/").at(-1) }, version: { version_id: "v1" } });
  });
  await loadRecord("removed", "v1");
  const kept = await loadRecord("kept", "v1");
  rememberVersion("corrected", { version_id: "v0" });
  const pending = [loadRecord("pending"), loadVersion("removed", "old"), loadRecord("corrected", "v1")];
  await started.promise;
  recentExplore.set("other", { page: page("kept"), lead: {} });
  recentExplore.set("related", { page: fast, lead: {} });
  recentExplore.set("stale", { page: page("corrected"), lead: {} });
  recentExplore.set("current", { page: deep, lead: {} });
  await streamExplore(["c1"], [], { q: "document" });
  const current = loadRecord("corrected", "v2");
  release.resolve();
  const settled = await Promise.allSettled(pending);
  assert.equal((await current).version.version_id, "v2");
  for (const result of settled) assert.equal(result.reason?.name, "AbortError");
  assert.equal(peekRecord("corrected").version.version_id, "v2");
  assert.equal(peekVersion("corrected", "v0").version_id, "v0");
  assert.equal(recentExplore.get("stale"), undefined);
  assert.ok(recentExplore.get("current"));
  assert.equal(peekRecord("removed"), undefined);
  assert.equal(peekVersion("removed", "v1"), undefined);
  assert.equal(recentExplore.get("related"), undefined);
  assert.ok(recentExplore.get("other"));
  assert.strictEqual(peekRecord("kept"), kept);
  assert.strictEqual(peekVersion("kept", "v1"), kept.version);
});

test("a scope change drops pages and details, aborts shared reads and permits a fresh retry", async (t) => {
  t.after(clearExplorerCache);
  t.after(clearExplorerScope);
  const started = Promise.withResolvers();
  const release = Promise.withResolvers();
  const signals = [];
  const fetch = t.mock.method(globalThis, "fetch", async (url, init) => {
    if (url.includes("private")) {
      signals.push(init.signal);
      if (signals.length === 3) started.resolve();
      await release.promise;
      if (url.endsWith("/v0")) return Response.json({ version_id: "v0" });
    }
    return Response.json({ record: { record_id: "cached" }, version: { version_id: "v1" } });
  });
  await loadRecord("cached");
  recentExplore.set("*", { page: { items: [] }, lead: {} });
  const listing = recentExplore.startRead();
  const pending = [
    loadRecord("private"),
    loadVersion("private", "v2"),
    fetchVersion("private", "v0", new AbortController().signal).then((value) => rememberVersion("private", value)),
  ];
  await started.promise;
  syncFacetScope(["a", "b"]);
  syncFacetScope(["b", "a"]);
  assert.ok(recentExplore.get("*"), "first discovery and label changes keep the cold page");
  assert.ok(signals.every((signal) => !signal.aborted));
  assert.equal(listing.signal.aborted, false);
  syncFacetScope(["a"]);
  release.resolve();
  assert.ok(signals.every((signal) => signal.aborted));
  assert.equal(listing.signal.aborted, true);
  for (const read of pending) await assert.rejects(read, { name: "AbortError" });
  assert.equal(recentExplore.get("*"), undefined);
  assert.equal(peekRecord("cached"), undefined);
  assert.equal(peekVersion("cached", "v1"), undefined);
  assert.equal(peekRecord("private"), undefined);
  assert.equal(peekVersion("private", "v2"), undefined);
  assert.equal(peekVersion("private", "v0"), undefined);

  fetch.mock.mockImplementationOnce(async () => Response.json({ message: "Réessayez" }, { status: 503 }));
  await assert.rejects(loadRecord("private"), { status: 503 });
  await loadRecord("private");
  assert.ok(peekRecord("private"));
});

test("a remembered Version is served by peekVersion and loadVersion without a read", async (t) => {
  t.after(clearExplorerCache);
  const fetch = t.mock.method(globalThis, "fetch", async () => Response.json({ version_id: "other" }));
  const version = { version_id: "v1" };
  assert.equal(peekVersion("r", "v1"), undefined);
  rememberVersion("r", version);
  assert.strictEqual(peekVersion("r", "v1"), version);
  assert.strictEqual(await loadVersion("r", "v1"), version);
  assert.equal(peekVersion("other", "v1"), undefined);
  assert.equal(fetch.mock.callCount(), 0);
});

test("aborting an independent Version read never aborts or poisons the shared one", async (t) => {
  t.after(clearExplorerCache);
  const responses = [];
  const signals = [];
  t.mock.method(globalThis, "fetch", (_path, init) => {
    signals.push(init?.signal);
    const response = Promise.withResolvers();
    responses.push(response);
    init?.signal?.addEventListener("abort", () => response.reject(init.signal.reason), { once: true });
    return response.promise;
  });
  const shared = loadVersion("r", "v1");
  const controller = new AbortController();
  const own = fetchVersion("r", "v1", controller.signal);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(signals.length, 2);
  controller.abort();
  await assert.rejects(own, { name: "AbortError" });
  assert.equal(signals[1].aborted, true);
  assert.equal(signals[0].aborted, false);
  // A reader joining now still shares the same healthy in-flight read.
  assert.strictEqual(loadVersion("r", "v1"), shared);
  responses[0].resolve(Response.json({ version_id: "v1" }));
  assert.deepEqual(await shared, { version_id: "v1" });
  assert.deepEqual(peekVersion("r", "v1"), { version_id: "v1" });
});

test("one reader cancelling keeps a shared record read alive for the others", async (t) => {
  t.after(clearExplorerCache);
  const calls = [];
  t.mock.method(globalThis, "fetch", (_path, init) => {
    const response = Promise.withResolvers();
    calls.push({ signal: init.signal, response });
    init.signal.addEventListener("abort", () => response.reject(init.signal.reason), { once: true });
    return response.promise;
  });
  const first = new AbortController();
  const second = new AbortController();
  const leaving = loadRecord("shared", undefined, first.signal);
  const staying = loadRecord("shared", undefined, second.signal);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls.length, 1);

  first.abort();
  await assert.rejects(leaving, { name: "AbortError" });
  assert.equal(calls[0].signal.aborted, false, "the second reader still waits on the read");

  calls[0].response.resolve(Response.json({ record: { record_id: "shared" }, version: { version_id: "v1" } }));
  assert.equal((await staying).record.record_id, "shared");
  assert.equal(calls.length, 1);
  assert.ok(peekRecord("shared"));
});

test("the last reader leaving aborts the orphaned read and the next reader starts fresh", async (t) => {
  t.after(clearExplorerCache);
  const calls = [];
  t.mock.method(globalThis, "fetch", (_path, init) => {
    const response = Promise.withResolvers();
    calls.push({ signal: init.signal, response });
    init.signal.addEventListener("abort", () => response.reject(init.signal.reason), { once: true });
    return response.promise;
  });
  const only = new AbortController();
  const orphan = loadRecord("orphan", undefined, only.signal);
  await new Promise((resolve) => setImmediate(resolve));
  only.abort();
  await assert.rejects(orphan, { name: "AbortError" });
  assert.equal(calls[0].signal.aborted, true);
  assert.equal(peekRecord("orphan"), undefined);

  const retry = loadRecord("orphan");
  await new Promise((resolve) => setImmediate(resolve));
  assert.notStrictEqual(retry, orphan);
  assert.equal(calls.length, 2);
  assert.equal(calls[1].signal.aborted, false);
  calls[1].response.resolve(Response.json({ record: { record_id: "orphan" }, version: { version_id: "v1" } }));
  assert.equal((await retry).record.record_id, "orphan");
  assert.ok(peekRecord("orphan"));
});

test("a StrictMode unmount and remount does not poison the remounted read", async (t) => {
  t.after(clearExplorerCache);
  const calls = [];
  t.mock.method(globalThis, "fetch", (_path, init) => {
    const response = Promise.withResolvers();
    calls.push({ signal: init.signal, response });
    init.signal.addEventListener("abort", () => response.reject(init.signal.reason), { once: true });
    return response.promise;
  });
  const first = new AbortController();
  const strict = loadRecord("strict", "v1", first.signal);
  await new Promise((resolve) => setImmediate(resolve));
  first.abort();
  await assert.rejects(strict, { name: "AbortError" });

  const remount = loadRecord("strict", "v1");
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls.length, 2);
  assert.equal(calls[1].signal.aborted, false);
  calls[1].response.resolve(Response.json({ record: { record_id: "strict" }, version: { version_id: "v1" } }));
  assert.equal((await remount).version.version_id, "v1");
  assert.equal(peekRecord("strict", "v1")?.version.version_id, "v1");
});

test("Version reads use the same ref-counted cancellation as records", async (t) => {
  t.after(clearExplorerCache);
  const calls = [];
  t.mock.method(globalThis, "fetch", (_path, init) => {
    const response = Promise.withResolvers();
    calls.push({ signal: init.signal, response });
    init.signal.addEventListener("abort", () => response.reject(init.signal.reason), { once: true });
    return response.promise;
  });
  const first = new AbortController();
  const second = new AbortController();
  const leaving = loadVersion("r", "v1", first.signal);
  const staying = loadVersion("r", "v1", second.signal);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls.length, 1);

  first.abort();
  await assert.rejects(leaving, { name: "AbortError" });
  assert.equal(calls[0].signal.aborted, false);

  calls[0].response.resolve(Response.json({ version_id: "v1" }));
  assert.deepEqual(await staying, { version_id: "v1" });
  assert.deepEqual(peekVersion("r", "v1"), { version_id: "v1" });
  assert.equal(calls.length, 1);
});
