import assert from "node:assert/strict";
import test from "node:test";
import { demoCorpora } from "../corpora.mjs";

test("ordinary reads revalidate configured corpora after 60 seconds", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  let listCalls = 0;
  let listStatus = 200;
  let items = [
    { corpus_id: "archive-old", name: "Archive" },
    { corpus_id: "archive-retired", name: "Retired" },
  ];
  const evicted = [];
  const corpora = demoCorpora({
    configured: "Archive,archive-retired",
    onDropped: (ids) => evicted.push(...ids),
    upstream: async (path, method) => {
      if (path === "/v0/corpora" && method === "POST")
        return { status: 201, data: { corpus_id: "demo" } };
      assert.match(path, /^\/v0\/corpora\?/);
      listCalls++;
      return { status: listStatus, data: { items } };
    },
  });

  assert.equal(await corpora.check(), "");
  assert.deepEqual(await corpora.readable(), ["demo", "archive-old", "archive-retired"]);
  items = [
    { corpus_id: "archive-new", name: "Archive" },
    { corpus_id: "archive-retired", name: "Retired", archived: true },
  ];
  t.mock.timers.tick(59_999);
  assert.deepEqual(await corpora.readable(), ["demo", "archive-old", "archive-retired"]);
  assert.equal(listCalls, 1);

  t.mock.timers.tick(1);
  const reads = await Promise.all([corpora.readable(), corpora.readable()]);
  t.diagnostic(`at 60000 ms: lists=${listCalls}, allowed=${reads[0].length}, evicted=${evicted.length}`);
  assert.deepEqual(reads, [["demo", "archive-new"], ["demo", "archive-new"]]);
  assert.deepEqual(evicted, ["archive-old", "archive-retired"]);
  assert.equal(listCalls, 2, "concurrent reads should share a refresh");

  listStatus = 503;
  assert.deepEqual(await corpora.readable({ fresh: true }), ["demo", "archive-new"]);
  t.mock.timers.tick(60_000);
  assert.deepEqual(await corpora.readable(), ["demo"], "expired IDs must not survive a failed lookup");
  assert.deepEqual(evicted, ["archive-old", "archive-retired", "archive-new"]);

  listStatus = 200;
  assert.deepEqual(await corpora.readable(), ["demo", "archive-new"]);
});

test("ordinary confirmations serve stale state while an explicit check awaits eviction", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  const { promise, resolve } = Promise.withResolvers();
  const dropped = [];
  let checks = 0;
  const corpora = demoCorpora({
    onDropped: (ids) => dropped.push(...ids),
    upstream: async (path, method) => {
      if (method === "POST") return { status: 201, data: { corpus_id: "demo" } };
      assert.equal(path, "/v0/corpora/demo");
      checks++;
      return promise;
    },
  });

  await corpora.ready();
  t.mock.timers.tick(24_999);
  assert.equal(await corpora.confirm(), true);
  assert.equal(checks, 0);
  t.mock.timers.tick(1);
  assert.equal(await corpora.confirm(), true);
  assert.equal(await corpora.confirm(), true);
  assert.equal(checks, 1);
  assert.deepEqual(dropped, []);
  t.mock.timers.tick(5_000);
  const fresh = corpora.confirm();
  resolve({ status: 404 });
  assert.equal(await fresh, false);
  assert.equal(corpora.demo(), undefined);
  assert.deepEqual(dropped, ["demo"]);
});


test("an expired confirmation preserves the corpus on errors and retries after backoff", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  const dropped = [];
  const statuses = [403, 409, 503, 200];
  const corpora = demoCorpora({
    onDropped: (ids) => dropped.push(...ids),
    upstream: async (path, method) => method === "POST"
      ? { status: 201, data: { corpus_id: "demo" } }
      : { status: statuses.shift() },
  });
  await corpora.ready();
  t.mock.timers.tick(30_000);
  for (const remaining of [3, 2, 1]) {
    await assert.rejects(corpora.confirm(), { status: 503 });
    assert.equal(corpora.demo(), "demo");
    await assert.rejects(corpora.confirm(), { status: 503 });
    assert.equal(statuses.length, remaining);
    t.mock.timers.tick(2000);
  }
  assert.deepEqual(dropped, []);
  assert.equal(await corpora.confirm(), true);
});
