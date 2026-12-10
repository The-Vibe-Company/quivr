import assert from "node:assert/strict";
import test from "node:test";
import { demoCorpora } from "../corpora.mjs";

// One event-loop turn, enough for a background refresh to settle without a
// wall-clock wait.
const flush = () => new Promise((resolve) => setImmediate(resolve));

test("configured corpora resolve once, then serve stale while one refresh revalidates", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  let listCalls = 0;
  let listStatus = 200;
  let items = [
    { corpus_id: "archive-old", name: "Archive" },
    { corpus_id: "archive-retired", name: "Retired" },
  ];
  let gate;
  const evicted = [];
  const corpora = demoCorpora({
    configured: "Archive,archive-retired",
    onDropped: (ids) => evicted.push(...ids),
    upstream: async (path, method) => {
      if (path === "/v0/corpora" && method === "POST")
        return { status: 201, data: { corpus_id: "demo" } };
      assert.match(path, /^\/v0\/corpora\?/);
      listCalls++;
      if (gate) return gate;
      return { status: listStatus, data: { items } };
    },
  });

  // The first read waits for the names; afterwards the list is cached.
  assert.equal(await corpora.check(), "");
  assert.deepEqual(await corpora.readable(), ["demo", "archive-old", "archive-retired"]);
  assert.equal(listCalls, 1);

  items = [
    { corpus_id: "archive-new", name: "Archive" },
    { corpus_id: "archive-retired", name: "Retired", archived: true },
  ];
  t.mock.timers.tick(59_999);
  assert.deepEqual(await corpora.readable(), ["demo", "archive-old", "archive-retired"]);
  assert.equal(listCalls, 1);

  // At expiry the known list answers at once and one lookup refreshes it.
  const { promise, resolve } = Promise.withResolvers();
  gate = promise;
  t.mock.timers.tick(1);
  const stale = await Promise.all([corpora.readable(), corpora.readable()]);
  assert.deepEqual(stale, [
    ["demo", "archive-old", "archive-retired"],
    ["demo", "archive-old", "archive-retired"],
  ]);
  assert.equal(listCalls, 2, "concurrent stale reads share one refresh");

  resolve({ status: 200, data: { items } });
  await flush();
  assert.deepEqual(await corpora.readable(), ["demo", "archive-new"]);
  assert.deepEqual(evicted, ["archive-old", "archive-retired"]);
  assert.equal(listCalls, 2, "a fresh list is reused until it expires");

  // An explicit fresh read waits for a failed lookup, then drops expired ids.
  gate = undefined;
  listStatus = 503;
  t.mock.timers.tick(60_000);
  assert.deepEqual(await corpora.readable({ fresh: true }), ["demo"], "expired ids do not survive a failed explicit lookup");
  assert.deepEqual(evicted, ["archive-old", "archive-retired", "archive-new"]);

  listStatus = 200;
  assert.deepEqual(await corpora.readable(), ["demo"]);
  await flush();
  assert.deepEqual(await corpora.readable(), ["demo", "archive-new"]);
});

test("the synchronous readable cache never waits on a refresh", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  const { promise, resolve } = Promise.withResolvers();
  let gate;
  const corpora = demoCorpora({
    configured: "Archive",
    upstream: async (path, method) => {
      if (method === "POST") return { status: 201, data: { corpus_id: "demo" } };
      return gate ?? { status: 200, data: { items: [{ corpus_id: "archive", name: "Archive" }] } };
    },
  });

  assert.deepEqual(corpora.readableCached(), []);
  await corpora.readable();
  assert.deepEqual(corpora.readableCached(), ["demo", "archive"]);

  // An expired list is still reported synchronously while its refresh runs.
  gate = promise;
  t.mock.timers.tick(60_000);
  const pending = corpora.readable();
  assert.deepEqual(corpora.readableCached(), ["demo", "archive"]);
  resolve({ status: 200, data: { items: [{ corpus_id: "archive-next", name: "Archive" }] } });
  assert.deepEqual(await pending, ["demo", "archive"]);
  await flush();
  assert.deepEqual(corpora.readableCached(), ["demo", "archive-next"]);
});

test("ordinary confirmations serve stale state while an explicit check awaits eviction", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  const { promise, resolve } = Promise.withResolvers();
  const dropped = [];
  let checks = 0;
  let gate;
  const corpora = demoCorpora({
    configured: "Archive",
    onDropped: (ids) => dropped.push(...ids),
    upstream: async (path, method) => {
      if (method === "POST") return { status: 201, data: { corpus_id: "demo" } };
      if (path.startsWith("/v0/corpora?"))
        return { status: 200, data: { items: [{ corpus_id: "archive", name: "Archive" }] } };
      assert.equal(path, "/v0/corpora/demo");
      checks++;
      return gate ?? promise;
    },
  });

  await corpora.ready();
  await corpora.readable();
  t.mock.timers.tick(24_999);
  assert.equal(await corpora.confirm(), true);
  assert.equal(checks, 0);
  t.mock.timers.tick(1);
  // Past the refresh window the stale corpus answers immediately.
  assert.equal(await corpora.confirm(), true);
  await flush();
  assert.equal(checks, 1);
  assert.equal(await corpora.confirm(), true);
  await flush();
  assert.equal(checks, 1, "one background check is shared");
  assert.deepEqual(dropped, []);

  // The background check's 404 forgets the demo and configured corpora.
  gate = undefined;
  resolve({ status: 404 });
  await flush();
  assert.equal(corpora.demo(), undefined);
  assert.deepEqual(corpora.readableCached(), []);
  assert.deepEqual(dropped, ["demo", "archive"]);
});

test("an explicit confirmation waits for a transient failure past the check window", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  const dropped = [];
  const statuses = [503, 403, 200, 404];
  const corpora = demoCorpora({
    onDropped: (ids) => dropped.push(...ids),
    upstream: async (path, method) => method === "POST"
      ? { status: 201, data: { corpus_id: "demo" } }
      : { status: statuses.shift() },
  });
  await corpora.ready();
  // Before the check window a transient failure is ignored, even when asked.
  t.mock.timers.tick(25_000);
  assert.equal(await corpora.confirm({ fresh: true }), true);
  // Past it, an explicit check reports the failure and keeps the identity.
  t.mock.timers.tick(5_000);
  await assert.rejects(corpora.confirm({ fresh: true }), { status: 503 });
  assert.equal(corpora.demo(), "demo");
  assert.equal(await corpora.confirm({ fresh: true }), true);
  assert.deepEqual(dropped, []);
  // A fresh 404 still forgets the corpus immediately.
  t.mock.timers.tick(25_000);
  assert.equal(await corpora.confirm({ fresh: true }), false);
  assert.equal(corpora.demo(), undefined);
  assert.deepEqual(dropped, ["demo"]);
});
