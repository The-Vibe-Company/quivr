import assert from "node:assert/strict";
import test from "node:test";
import { clearExplorerCache, loadRecord, loadVersion, peekRecord, recentExplore } from "../src/lib/recordCache.ts";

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

test("a failed read can be retried and an expired session drops pending results", async (t) => {
  t.after(clearExplorerCache);
  const response = Promise.withResolvers();
  const fetch = t.mock.method(globalThis, "fetch", async () => Response.json({ record: { record_id: "private" } }));
  fetch.mock.mockImplementationOnce(async () => response.promise, 0);
  const pending = loadRecord("private");
  clearExplorerCache();
  response.resolve(Response.json({ record: { record_id: "private" } }));
  await pending;
  assert.equal(peekRecord("private"), undefined);

  fetch.mock.mockImplementationOnce(async () => Response.json({ message: "Réessayez" }, { status: 503 }));
  await assert.rejects(loadRecord("private"), { status: 503 });
  await loadRecord("private");
  assert.ok(peekRecord("private"));
});
