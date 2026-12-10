import { test } from "node:test";
import assert from "node:assert/strict";
import { createViews } from "../views.mjs";

const tick = () => new Promise((resolve) => setImmediate(resolve));

test("a multi-corpus page hydrates every corpus together and keeps the listing order", async () => {
  const records = [
    { record_id: "b1", current_version_id: "vb1", source: { corpus_id: "b" } },
    { record_id: "a1", current_version_id: "va1", source: { corpus_id: "a" } },
    { record_id: "b2", current_version_id: "vb2", source: { corpus_id: "b" } },
    { record_id: "a2", current_version_id: "va2", source: { corpus_id: "a" } },
  ];
  const started = [];
  const release = new Map();
  const feeds = Object.fromEntries(
    ["a", "b"].map((id) => [
      id,
      {
        describeRecords(own) {
          started.push(id);
          return new Promise((resolve) => {
            release.set(id, () => resolve(own.map((record) => ({ ...record, title: `${id}:${record.record_id}` }))));
          });
        },
      },
    ]),
  );
  const views = createViews({
    feedFor: (id) => feeds[id],
    indexFor: () => {
      throw new Error("topics are not read here");
    },
    upstream: async (path) => {
      const url = new URL(path, "http://core");
      assert.equal(url.pathname, "/v0/records");
      assert.equal(url.searchParams.get("corpus_ids"), "a,b");
      return { status: 200, data: { items: records, next_page_cursor: "next" } };
    },
  });

  const params = new URLSearchParams({
    after: "2026-03-09T00:00:00Z",
    before: "2026-03-10T00:00:00Z",
  });
  const pending = views.page(["a", "b"], params);
  await tick();
  // Both corpus reads start before either answers, then the page keeps the
  // listing's order rather than the order the reads finish in.
  assert.deepEqual([...started].sort(), ["a", "b"]);
  release.get("b")();
  release.get("a")();
  const page = await pending;
  assert.deepEqual(page.items.map((item) => item.record_id), ["b1", "a1", "b2", "a2"]);
  assert.deepEqual(page.items.map((item) => item.title), ["b:b1", "a:a1", "b:b2", "a:a2"]);
  assert.equal(page.next_cursor, "next");
});

test("merged topics are cached by building state and coalesce concurrent reads", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.parse("2026-03-10T12:00:00Z") });
  let building = true;
  const calls = { a: 0, b: 0 };
  const gates = [];
  const releaseAll = () => {
    for (const { resolve } of gates.splice(0)) resolve();
  };
  const views = createViews({
    feedFor: () => {
      throw new Error("feeds are not read here");
    },
    indexFor: (id) => ({
      titles: async () => {
        calls[id] += 1;
        await new Promise((resolve) => gates.push({ id, resolve }));
        return {
          known: [{ title: "Alpha Beta", at: Date.now() }],
          building,
          partial: false,
          complete_after: "2026-03-10T12:00:00Z",
        };
      },
    }),
    upstream: async () => {
      throw new Error("the engine is not read here");
    },
  });
  const q = {
    after: Date.parse("2026-03-09T00:00:00Z"),
    before: Date.parse("2026-03-10T00:00:00Z"),
  };

  // Two viewers read the same uncached answer: each corpus is asked once.
  const first = views.topics(["a", "b"], q);
  const second = views.topics(["a", "b"], q);
  await tick();
  assert.deepEqual(calls, { a: 1, b: 1 });
  releaseAll();
  const [one, two] = await Promise.all([first, second]);
  assert.equal(one, two);
  assert.deepEqual(one.items[0], { label: "Alpha Beta", count: 2 });
  assert.equal(one.building, true);

  // A building answer is reused for two seconds only.
  t.mock.timers.tick(1999);
  assert.equal(await views.topics(["a", "b"], q), one);
  assert.equal(calls.a, 1);
  t.mock.timers.tick(2);
  const fourth = views.topics(["a", "b"], q);
  await tick();
  assert.equal(calls.a, 2);
  releaseAll();
  await fourth;

  // A complete answer stays fresh for fifteen seconds, then is read again.
  building = false;
  t.mock.timers.tick(2001);
  const completeRead = views.topics(["a", "b"], q);
  await tick();
  assert.equal(calls.a, 3);
  releaseAll();
  const complete = await completeRead;
  assert.equal(complete.building, false);
  t.mock.timers.tick(14999);
  assert.equal(await views.topics(["a", "b"], q), complete);
  assert.equal(calls.a, 3);
  t.mock.timers.tick(2);
  const stale = views.topics(["a", "b"], q);
  await tick();
  assert.equal(calls.a, 4);
  releaseAll();
  await stale;
});

function fakeRequest() {
  return { socket: { destroyed: false }, on() {} };
}

function fakeResponse() {
  const writes = [];
  const res = {
    writes,
    headersSent: false,
    destroyed: false,
    writeHead() {
      res.headersSent = true;
    },
    write(text) {
      writes.push(text);
    },
    end() {
      res.ended = true;
    },
    destroy() {
      res.destroyed = true;
    },
  };
  return res;
}

function fakeFeed() {
  const listeners = new Set();
  let live = false;
  return {
    live: () => live,
    setLive(value) {
      live = value;
    },
    opened: async () => {},
    listen(listener) {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    emit(event, data) {
      for (const listener of listeners) listener(event, data);
    },
  };
}

test("one SSE frame is serialized once for every viewer while status stays per client", async () => {
  const feed = fakeFeed();
  const views = createViews({
    feedFor: () => feed,
    indexFor: () => {
      throw new Error("topics are not read here");
    },
    upstream: async () => {
      throw new Error("the engine is not read here");
    },
  });

  const first = fakeResponse();
  await views.subscribe(fakeRequest(), first, ["a"]);
  feed.setLive(true);
  const second = fakeResponse();
  await views.subscribe(fakeRequest(), second, ["a"]);
  // Each viewer's opening status is computed from the liveness it saw.
  assert.match(first.writes[0], /event: status\ndata: \{"live":false\}\n\n$/);
  assert.match(second.writes[0], /event: status\ndata: \{"live":true\}\n\n$/);
  first.writes.length = 0;
  second.writes.length = 0;

  const item = { record_id: "r1", title: "Alpha Beta" };
  const frame = `event: item\ndata: ${JSON.stringify(item)}\n\n`;
  const original = JSON.stringify;
  let serialized = 0;
  JSON.stringify = function (...args) {
    serialized += 1;
    return original.apply(this, args);
  };
  try {
    feed.emit("item", item);
    assert.equal(serialized, 1);
    assert.deepEqual(first.writes, [frame]);
    assert.deepEqual(second.writes, [frame]);
    // The same object, seen again, reuses its frame.
    feed.emit("item", item);
    assert.equal(serialized, 1);
    first.writes.length = 0;
    second.writes.length = 0;
    // Status is never shared: each client computes its own frame.
    serialized = 0;
    feed.emit("status", { ignored: true });
    assert.equal(serialized, 2);
    assert.deepEqual(first.writes, ['event: status\ndata: {"live":true}\n\n']);
    assert.deepEqual(second.writes, ['event: status\ndata: {"live":true}\n\n']);
  } finally {
    JSON.stringify = original;
  }
});
