import { test } from "node:test";
import assert from "node:assert/strict";
import { createFeed, newestFirst } from "../feed.mjs";

test("a cold feed page batches versions and uses single reads on an older engine", async () => {
  const params = new URLSearchParams({
    after: "2026-01-01T00:00:00Z", before: "2026-01-02T00:00:00Z",
  });
  const listed = ["two", "one"].map((id) => ({
    record_id: id, current_version_id: `v-${id}`, source: { corpus_id: "demo", namespace: "archive" },
  }));
  const version = (id) => ({
    version_id: `v-${id}`, accepted_at: "2026-01-01T12:00:00Z",
    manifest: { parts: [{ role: "title", content: { kind: "text", text: `Article ${id}` } }] },
  });
  for (const lookup of ["supported", "unsupported", "version-miss"]) {
    const calls = [];
    const feed = createFeed({
      corpus: "demo",
      upstream: async (path, method = "GET", body) => {
        calls.push(path.split("?")[0]);
        if (path.startsWith("/v0/records?")) return { status: 200, data: { items: listed } };
        if (path === "/v0/records/lookup") {
          assert.equal(method, "POST");
          if (lookup === "version-miss" && !body.items[0].version_id) {
            assert.deepEqual(body.items, [{ record_id: "two" }]);
            return { status: 200, data: { items: [{ index: 0, record: listed[0] }] } };
          }
          assert.deepEqual(body.items, [
            { record_id: "two", version_id: "v-two" },
            { record_id: "one", version_id: "v-one" },
          ]);
          if (lookup === "unsupported") return { status: 405, data: {} };
          return { status: 200, data: { items: [
            { index: 1, record: listed[1], version: version("one") },
            lookup === "version-miss"
              ? { index: 0, error: { code: "not_found", retryable: false } }
              : { index: 0, record: listed[0], version: version("two") },
          ] } };
        }
        return { status: 200, data: version(path.split("/")[3]) };
      },
    });

    assert.deepEqual((await feed.page(params)).items.map((item) => item.title), ["Article two", "Article one"]);
    const fallback = {
      supported: [],
      unsupported: ["/v0/records/two/versions/v-two", "/v0/records/one/versions/v-one"],
      "version-miss": ["/v0/records/lookup", "/v0/records/two/versions/v-two"],
    };
    assert.deepEqual(calls, ["/v0/records", "/v0/records/lookup", ...fallback[lookup]]);
  }
});

// /demo/feed/days: counts a minute old answer at once and are counted again
// behind, once; much older ones, or a corpus left, wait for a recount.
test("day counts are served stale while one recount runs, and dropped when the corpus is left", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.parse("2026-03-10T12:00:00Z") });
  let generation = 1;
  let hold = null;
  const asked = [];
  const feed = createFeed({
    corpus: "demo",
    upstream: async (path) => {
      assert.match(path, /^\/v0\/records\/count\?/);
      asked.push(path);
      if (hold) await hold;
      return { status: 200, data: { count: generation } };
    },
  });
  // Two days: the total, two days and what is older.
  const params = new URLSearchParams({
    bounds: ["2026-03-11T00:00:00Z", "2026-03-10T00:00:00Z", "2026-03-09T00:00:00Z"].join(","),
  });
  const counted = (n) => ({ total: n, days: [n, n], older: n });
  const days = async () => {
    const { as_of, ...rest } = await feed.days(params);
    return rest;
  };

  assert.deepEqual(await days(), counted(1));
  assert.equal(asked.length, 4);
  // Within the minute: the same counts, nothing asked.
  generation = 2;
  t.mock.timers.tick(59_000);
  assert.deepEqual(await days(), counted(1));
  assert.equal(asked.length, 4);

  // Past it: answered at once while the engine is held, counted again once.
  let release;
  hold = new Promise((resolve) => (release = resolve));
  t.mock.timers.tick(2_000);
  assert.deepEqual(await days(), counted(1));
  assert.deepEqual(await days(), counted(1));
  assert.equal(asked.length, 8);
  release();
  hold = null;
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(await days(), counted(2));
  assert.equal(asked.length, 8);

  // Ten minutes on, they are too old to show: the request waits for the recount.
  generation = 3;
  t.mock.timers.tick(10 * 60_000);
  assert.deepEqual(await days(), counted(3));
  assert.equal(asked.length, 12);

  // A corpus no longer read keeps nothing.
  generation = 4;
  feed.stop();
  assert.deepEqual(await days(), counted(4));
  assert.equal(asked.length, 16);
});

// A full feed drops its oldest item, ties broken as newestFirst sorts them:
// at the same time, the greatest Record id is the oldest.
test("a full feed drops its oldest item for a live arrival", async (t) => {
  const at = "2026-01-01T12:00:00Z";
  const id = (n) => `r${String(n).padStart(4, "0")}`;
  const listed = Array.from({ length: 1000 }, (_, n) => ({
    record_id: id(n), current_version_id: `v-${id(n)}`, withdrawn: false, source: { corpus_id: "demo", namespace: "archive" },
  }));
  const record = (rid) => listed.find((r) => r.record_id === rid) ||
    { record_id: rid, current_version_id: `v-${rid}`, withdrawn: false, source: { corpus_id: "demo", namespace: "archive" } };
  const encoder = new TextEncoder();
  // The live arrivals: a tie that sorts after every item, then one that sorts before most.
  const arrivals = ["r9999", "r0000a"];
  // The reconnection after the stream ends waits on a timer that never fires.
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(globalThis, "fetch", async () => new Response(new ReadableStream({
    start(controller) {
      for (const rid of arrivals)
        controller.enqueue(encoder.encode(
          `id: c-${rid}\nevent: change\ndata: ${JSON.stringify({ resource: { kind: "record", id: rid }, occurred_at: at })}\n\n`,
        ));
      controller.close();
    },
  })));
  const feed = createFeed({
    core: "http://core",
    key: "key",
    corpus: "demo",
    upstream: async (path) => {
      const url = new URL(path, "http://core");
      if (url.pathname === "/v0/changes") return { status: 200, data: { next_cursor: "c0" } };
      if (url.pathname === "/v0/records") {
        const from = Number(url.searchParams.get("page_cursor") || 0);
        return { status: 200, data: { items: listed.slice(from, from + 100), next_page_cursor: from + 100 < 1000 ? String(from + 100) : undefined } };
      }
      if (url.pathname === "/v0/records/lookup") return { status: 405, data: {} };
      const [, , , rid, versions] = url.pathname.split("/");
      if (!versions) return { status: 200, data: record(rid) };
      return { status: 200, data: {
        version_id: `v-${rid}`, accepted_at: at,
        manifest: { parts: [{ role: "title", content: { kind: "text", text: `Article ${rid}` } }] },
      } };
    },
  });
  const shown = [];
  let ended;
  const consumed = new Promise((resolve) => (ended = resolve));
  feed.listen((event, data) => {
    // The stream went quiet once every arrival was read.
    if (event === "status" && !data.live) ended();
    if (event === "item" && arrivals.includes(data.record_id)) shown.push(data.record_id);
  });
  feed.start();
  await consumed;
  feed.stop();
  // r9999 was the oldest once added, so it left at once; r0000a pushed r0999 out.
  assert.deepEqual(shown, ["r0000a"]);
  const { items } = await feed.snapshot();
  assert.deepEqual(items.slice(0, 2).map((item) => item.record_id), ["r0000", "r0000a"]);
});

test("snapshot caches sorted items, isolates caller mutations, and invalidates on insert, update, removal, and eviction", async (t) => {
  const encoder = new TextEncoder();
  const records = new Map([
    ["r2", { record_id: "r2", current_version_id: "v-r2-1", withdrawn: false, source: { corpus_id: "demo", namespace: "src" } }],
    ["r1", { record_id: "r1", current_version_id: "v-r1-1", withdrawn: false, source: { corpus_id: "demo", namespace: "src" } }],
    ["r3", { record_id: "r3", current_version_id: "v-r3-1", withdrawn: false, source: { corpus_id: "demo", namespace: "src" } }],
  ]);
  const versions = new Map([
    ["v-r1-1", { version_id: "v-r1-1", accepted_at: "2026-02-01T10:00:00.000Z", manifest: { parts: [{ role: "title", content: { kind: "text", text: "One" } }] } }],
    ["v-r2-1", { version_id: "v-r2-1", accepted_at: "2026-02-01T11:00:00.000Z", manifest: { parts: [{ role: "title", content: { kind: "text", text: "Two" } }] } }],
    ["v-r3-1", { version_id: "v-r3-1", accepted_at: "2026-02-01T12:00:00.000Z", manifest: { parts: [{ role: "title", content: { kind: "text", text: "Three" } }] } }],
  ]);
  let streamController;
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(globalThis, "fetch", async () => new Response(new ReadableStream({
    start(controller) {
      streamController = controller;
    },
  })));
  const feed = createFeed({
    core: "http://core",
    key: "key",
    corpus: "demo",
    upstream: async (path) => {
      const url = new URL(path, "http://core");
      if (url.pathname === "/v0/changes") return { status: 200, data: { next_cursor: "c0" } };
      if (url.pathname === "/v0/records") return { status: 200, data: { items: [...records.values()] } };
      if (url.pathname === "/v0/records/lookup") return { status: 405, data: {} };
      const [, , , rid, seg, vid] = url.pathname.split("/");
      if (!seg) {
        const rec = records.get(rid);
        return rec ? { status: 200, data: rec } : { status: 404, data: {} };
      }
      const ver = versions.get(vid);
      return ver ? { status: 200, data: ver } : { status: 404, data: {} };
    },
  });

  const waitFor = (wantEvent, wantId) =>
    new Promise((resolve) => {
      const off = feed.listen((event, data) => {
        if (event === wantEvent && (!wantId || data?.record_id === wantId)) {
          off();
          resolve(data);
        }
      });
    });

  const liveReady = waitFor("status");
  const initial = await feed.snapshot();
  await liveReady;
  assert.deepEqual(initial.items.map((item) => item.record_id), ["r3", "r2", "r1"]);

  // Caller mutations on a returned snapshot cannot corrupt the cached slice.
  const firstRef = initial.items[0];
  initial.items.reverse();
  initial.items.pop();
  initial.items.push({ record_id: "tampered" });
  initial.live = false;

  const cached = await feed.snapshot();
  assert.notEqual(cached.items, initial.items);
  assert.equal(cached.items[0], firstRef);
  assert.equal(cached.live, true);
  assert.deepEqual(cached.items.map((item) => item.record_id), ["r3", "r2", "r1"]);

  const pushChange = (id, rid, at) => {
    streamController.enqueue(encoder.encode(
      `id: ${id}\nevent: change\ndata: ${JSON.stringify({ resource: { kind: "record", id: rid }, occurred_at: at })}\n\n`,
    ));
  };

  // Insert invalidates cached snapshot.
  records.set("r4", { record_id: "r4", current_version_id: "v-r4-1", withdrawn: false, source: { corpus_id: "demo", namespace: "src" } });
  versions.set("v-r4-1", { version_id: "v-r4-1", accepted_at: "2026-02-01T13:00:00.000Z", manifest: { parts: [{ role: "title", content: { kind: "text", text: "Four" } }] } });
  const inserted = waitFor("item", "r4");
  pushChange("c1", "r4", "2026-02-01T13:00:00.000Z");
  await inserted;
  assert.deepEqual((await feed.snapshot()).items.map((item) => item.record_id), ["r4", "r3", "r2", "r1"]);

  // Update/correction invalidates cached snapshot.
  records.set("r1", { record_id: "r1", current_version_id: "v-r1-2", withdrawn: false, source: { corpus_id: "demo", namespace: "src" } });
  versions.set("v-r1-2", { version_id: "v-r1-2", accepted_at: "2026-02-01T14:00:00.000Z", manifest: { parts: [{ role: "title", content: { kind: "text", text: "One corrected" } }] } });
  const updated = waitFor("item", "r1");
  pushChange("c2", "r1", "2026-02-01T14:00:00.000Z");
  await updated;
  const afterUpdate = await feed.snapshot();
  assert.deepEqual(afterUpdate.items.map((item) => item.record_id), ["r1", "r4", "r3", "r2"]);
  assert.equal(afterUpdate.items[0].title, "One corrected");

  // Removal invalidates cached snapshot.
  records.delete("r4");
  const removed = waitFor("remove", "r4");
  pushChange("c3", "r4", "2026-02-01T15:00:00.000Z");
  await removed;
  assert.deepEqual((await feed.snapshot()).items.map((item) => item.record_id), ["r1", "r3", "r2"]);

  streamController.close();
  feed.stop();
});

test("warm snapshot cache invalidates when a full feed evicts its oldest item", async (t) => {
  const at = "2026-01-01T12:00:00.000Z";
  const id = (n) => `r${String(n).padStart(4, "0")}`;
  const listed = Array.from({ length: 1000 }, (_, n) => ({
    record_id: id(n), current_version_id: `v-${id(n)}`, withdrawn: false, source: { corpus_id: "demo", namespace: "archive" },
  }));
  const byId = new Map(listed.map((r) => [r.record_id, r]));
  const encoder = new TextEncoder();
  let streamController;
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(globalThis, "fetch", async () => new Response(new ReadableStream({
    start(controller) {
      streamController = controller;
    },
  })));
  const feed = createFeed({
    core: "http://core",
    key: "key",
    corpus: "demo",
    upstream: async (path) => {
      const url = new URL(path, "http://core");
      if (url.pathname === "/v0/changes") return { status: 200, data: { next_cursor: "c0" } };
      if (url.pathname === "/v0/records") {
        const from = Number(url.searchParams.get("page_cursor") || 0);
        return { status: 200, data: { items: listed.slice(from, from + 100), next_page_cursor: from + 100 < 1000 ? String(from + 100) : undefined } };
      }
      if (url.pathname === "/v0/records/lookup") return { status: 405, data: {} };
      const [, , , rid, seg] = url.pathname.split("/");
      if (!seg) return { status: 200, data: byId.get(rid) };
      return { status: 200, data: {
        version_id: `v-${rid}`,
        accepted_at: rid === "r-newest" ? "2026-01-02T00:00:00.000Z" : at,
        manifest: { parts: [{ role: "title", content: { kind: "text", text: `Article ${rid}` } }] },
      } };
    },
  });

  // Populate the snapshot cache before any live eviction happens.
  const warm = await feed.snapshot();
  assert.equal(warm.items.length, 300);
  assert.equal(warm.items[0].record_id, "r0000");

  byId.set("r-newest", {
    record_id: "r-newest", current_version_id: "v-r-newest", withdrawn: false, source: { corpus_id: "demo", namespace: "archive" },
  });
  const arrived = new Promise((resolve) => {
    const off = feed.listen((event, data) => {
      if (event === "item" && data.record_id === "r-newest") {
        off();
        resolve();
      }
    });
  });
  streamController.enqueue(encoder.encode(
    `id: c1\nevent: change\ndata: ${JSON.stringify({ resource: { kind: "record", id: "r-newest" }, occurred_at: "2026-01-02T00:00:00.000Z" })}\n\n`,
  ));
  await arrived;

  const afterEviction = await feed.snapshot();
  assert.equal(afterEviction.items.length, 300);
  assert.deepEqual(afterEviction.items.slice(0, 3).map((item) => item.record_id), ["r-newest", "r0000", "r0001"]);
  streamController.close();
  feed.stop();
});

test("newestFirst matches localeCompare ordering on ISO timestamps, undated items, and ASCII record ids", () => {
  const refNewestFirst = (a, b) =>
    (b.received_at || b.published_at || "").localeCompare(a.received_at || a.published_at || "") ||
    a.record_id.localeCompare(b.record_id);

  const items = [
    { record_id: "0194b1a0-0000-7000-8000-000000000002", received_at: "2026-03-10T08:00:00.000Z" },
    { record_id: "0194b1a0-0000-7000-8000-000000000001", received_at: "2026-03-10T08:00:00.000Z" },
    { record_id: "r0001", received_at: "2026-03-10T08:00:00.001Z", published_at: "2025-01-01T00:00:00.000Z" },
    { record_id: "r0000a", received_at: "2026-03-10T08:00:00.000Z" },
    { record_id: "r0000", received_at: "2026-03-10T08:00:00.000Z" },
    { record_id: "r0010", published_at: "2026-03-10T08:00:00.000Z" },
    { record_id: "r0009", published_at: "2026-03-09T23:59:59.999Z" },
    { record_id: "r9999", received_at: "2024-12-31T23:59:59.000Z" },
    { record_id: "undated-2" },
    { record_id: "undated-1" },
  ];

  const expected = [...items].sort(refNewestFirst).map((item) => item.record_id);
  const actual = [...items].sort(newestFirst).map((item) => item.record_id);
  assert.deepEqual(actual, expected);

  for (const a of items) {
    assert.equal(newestFirst(a, a), 0);
    for (const b of items) {
      assert.equal(
        Math.sign(newestFirst(a, b)),
        Math.sign(refNewestFirst(a, b)),
        `${a.record_id} vs ${b.record_id}`,
      );
      assert.equal(newestFirst(a, b), -newestFirst(b, a) || 0);
    }
  }
});

test("describeRecords and days drain queues in FIFO order within concurrency caps and keep listing order", async () => {
  // Part A: describeRecords (HYDRATE_CONCURRENCY = 6)
  const listed = Array.from({ length: 18 }, (_, i) => {
    const id = `r${String(i).padStart(2, "0")}`;
    return { record_id: id, current_version_id: `v-${id}`, source: { corpus_id: "demo", namespace: "src" } };
  });
  const startedRecords = [];
  const pendingRecords = [];
  let inFlightRecords = 0;
  let maxInFlightRecords = 0;

  const feed = createFeed({
    corpus: "demo",
    upstream: async (path) => {
      if (path === "/v0/records/lookup") return { status: 405, data: {} };
      const [, , , rid] = path.split("/");
      startedRecords.push(rid);
      inFlightRecords += 1;
      maxInFlightRecords = Math.max(maxInFlightRecords, inFlightRecords);
      await new Promise((resolve) => pendingRecords.push(resolve));
      inFlightRecords -= 1;
      return {
        status: 200,
        data: {
          version_id: `v-${rid}`,
          accepted_at: "2026-01-01T12:00:00.000Z",
          manifest: { parts: [{ role: "title", content: { kind: "text", text: `Title ${rid}` } }] },
        },
      };
    },
  });

  const describedPromise = feed.describeRecords(listed);
  // Release each wave in reverse order so completion order differs from dispatch order.
  while (startedRecords.length < listed.length || pendingRecords.length > 0) {
    await new Promise((resolve) => setImmediate(resolve));
    if (pendingRecords.length > 0) pendingRecords.pop()();
  }
  const described = await describedPromise;
  assert.deepEqual(startedRecords, listed.map((r) => r.record_id), "FIFO dispatch order");
  assert.ok(maxInFlightRecords <= 6 && maxInFlightRecords > 1, `expected concurrency in (1, 6], got ${maxInFlightRecords}`);
  assert.deepEqual(described.map((item) => item.record_id), listed.map((r) => r.record_id), "listing order preserved");

  // Part B: days (COUNT_CONCURRENCY = 4)
  const bounds = Array.from({ length: 9 }, (_, i) => `2026-03-${String(10 - i).padStart(2, "0")}T00:00:00Z`);
  const expectedRanges = [
    "",
    ...bounds.slice(1).map((after, i) => `${after}..${bounds[i]}`),
    `..${bounds.at(-1)}`,
  ];
  const startedRanges = [];
  const pendingCounts = [];
  let inFlightCounts = 0;
  let maxInFlightCounts = 0;

  const countFeed = createFeed({
    corpus: "demo",
    upstream: async (path) => {
      const url = new URL(path, "http://core");
      const after = url.searchParams.get("accepted_after") || "";
      const before = url.searchParams.get("accepted_before") || "";
      const key = after || before ? `${after}..${before}` : "";
      startedRanges.push(key);
      inFlightCounts += 1;
      maxInFlightCounts = Math.max(maxInFlightCounts, inFlightCounts);
      await new Promise((resolve) => pendingCounts.push(resolve));
      inFlightCounts -= 1;
      return { status: 200, data: { count: expectedRanges.indexOf(key) + 10 } };
    },
  });

  const daysPromise = countFeed.days(new URLSearchParams({ bounds: bounds.join(",") }));
  while (startedRanges.length < expectedRanges.length || pendingCounts.length > 0) {
    await new Promise((resolve) => setImmediate(resolve));
    if (pendingCounts.length > 0) pendingCounts.pop()();
  }
  const days = await daysPromise;
  assert.deepEqual(startedRanges, expectedRanges, "FIFO range dispatch order");
  assert.ok(maxInFlightCounts <= 4 && maxInFlightCounts > 1, `expected concurrency in (1, 4], got ${maxInFlightCounts}`);
  assert.equal(days.total, 10);
  assert.deepEqual(days.days, [11, 12, 13, 14, 15, 16, 17, 18]);
  assert.equal(days.older, 19);

  // Part C: a worker failure rejects describeRecords with 503 and stops dispatching the remaining tail.
  const failStarted = [];
  const failFeed = createFeed({
    corpus: "demo",
    upstream: async (path) => {
      if (path === "/v0/records/lookup") return { status: 405, data: {} };
      const [, , , rid] = path.split("/");
      failStarted.push(rid);
      await new Promise((resolve) => setImmediate(resolve));
      if (rid === "r00") return { status: 500, data: {} };
      return {
        status: 200,
        data: {
          version_id: `v-${rid}`,
          accepted_at: "2026-01-01T12:00:00.000Z",
          manifest: { parts: [{ role: "title", content: { kind: "text", text: `Title ${rid}` } }] },
        },
      };
    },
  });
  await assert.rejects(failFeed.describeRecords(listed), (error) => error.status === 503);
  assert.ok(failStarted.length < listed.length, `expected queue to stop early on error, started ${failStarted.length}/${listed.length}`);
});

const percentile = (values, p) => {
  const sorted = [...values].sort((a, b) => a - b);
  return sorted[Math.min(sorted.length - 1, Math.floor(sorted.length * p))];
};

async function pairedAsync(before, after, { warmup = 3, runs = 15 } = {}) {
  for (let i = 0; i < warmup; i++) {
    await before();
    await after();
  }
  const old = [];
  const next = [];
  for (let i = 0; i < runs; i++) {
    let t0 = performance.now();
    await before();
    old.push(performance.now() - t0);
    t0 = performance.now();
    await after();
    next.push(performance.now() - t0);
  }
  return {
    beforeP50: percentile(old, 0.5),
    beforeP95: percentile(old, 0.95),
    afterP50: percentile(next, 0.5),
    afterP95: percentile(next, 0.95),
  };
}

test("paired micro-benchmark: cached snapshot, ASCII newestFirst, and index-head queue", async (t) => {
  const refNewestFirst = (a, b) =>
    (b.received_at || b.published_at || "").localeCompare(a.received_at || a.published_at || "") ||
    a.record_id.localeCompare(b.record_id);

  // Deterministically shuffled 1,000-item fixture with ISO-8601 timestamps and tie groups.
  const baseMs = Date.parse("2026-03-10T12:00:00.000Z");
  const fixture = Array.from({ length: 1000 }, (_, i) => {
    const j = (i * 397 + 17) % 1000;
    return {
      record_id: `0194b1a0-0000-7000-8000-${String((j * 7919) % 100000).padStart(12, "0")}`,
      version_id: `v${j}`,
      received_at: new Date(baseMs - Math.floor(j / 4) * 1000).toISOString(),
    };
  });

  // 1. Sort comparator: localeCompare vs ASCII newestFirst (1,000 shuffled items).
  let refSorted;
  let newSorted;
  const sortBench = await pairedAsync(
    () => {
      refSorted = [...fixture].sort(refNewestFirst);
    },
    () => {
      newSorted = [...fixture].sort(newestFirst);
    },
    { warmup: 10, runs: 40 },
  );
  assert.deepEqual(newSorted.map((x) => x.record_id), refSorted.map((x) => x.record_id));

  // 2. Repeated snapshot() reads (20 reads per sample) on a 1,000-item feed:
  //    uncached localeCompare sort vs cached feed.snapshot().
  const listed = fixture.map((item) => ({
    record_id: item.record_id,
    current_version_id: item.version_id,
    withdrawn: false,
    source: { corpus_id: "demo", namespace: "src" },
  }));
  const listedById = new Map(listed.map((r) => [r.record_id, r]));
  const versionById = new Map(
    fixture.map((item) => [
      item.version_id,
      {
        version_id: item.version_id,
        accepted_at: item.received_at,
        manifest: { parts: [{ role: "title", content: { kind: "text", text: `T ${item.record_id}` } }] },
      },
    ]),
  );
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(globalThis, "fetch", async () => new Response(new ReadableStream({
    start(controller) {
      controller.close();
    },
  })));
  const feed = createFeed({
    core: "http://core",
    key: "key",
    corpus: "demo",
    upstream: async (path, _method, body) => {
      const url = new URL(path, "http://core");
      if (url.pathname === "/v0/changes") return { status: 200, data: { next_cursor: "c0" } };
      if (url.pathname === "/v0/records") {
        const from = Number(url.searchParams.get("page_cursor") || 0);
        return {
          status: 200,
          data: {
            items: listed.slice(from, from + 100),
            next_page_cursor: from + 100 < listed.length ? String(from + 100) : undefined,
          },
        };
      }
      if (url.pathname === "/v0/records/lookup") {
        return {
          status: 200,
          data: {
            items: body.items.map((entry, index) => ({
              index,
              record: listedById.get(entry.record_id),
              version: versionById.get(entry.version_id),
            })),
          },
        };
      }
      return { status: 404, data: {} };
    },
  });
  await feed.opened();
  const initialSnap = await feed.snapshot();
  const itemMap = new Map(fixture.map((item) => [item.record_id, item]));
  const SNAP_BURST = 20;
  let refSnapIds;
  let cachedSnapIds;
  const snapBench = await pairedAsync(
    async () => {
      for (let k = 0; k < SNAP_BURST; k++) {
        refSnapIds = (await Promise.resolve([...itemMap.values()].sort(refNewestFirst).slice(0, 300))).map(
          (x) => x.record_id,
        );
      }
    },
    async () => {
      for (let k = 0; k < SNAP_BURST; k++) {
        cachedSnapIds = (await feed.snapshot()).items.map((x) => x.record_id);
      }
    },
    { warmup: 3, runs: 15 },
  );
  assert.deepEqual(cachedSnapIds, refSnapIds);
  assert.deepEqual(initialSnap.items.map((x) => x.record_id), refSnapIds);

  // 3. Queue drain on 16,384 cached records: pre-change describeListed queue.shift() loop vs production feed.describeRecords().
  const listed16k = Array.from({ length: 16384 }, (_, i) => listed[i % listed.length]);
  let shiftIds;
  let cursorIds;
  const queueBench = await pairedAsync(
    async () => {
      const out = [];
      const queue = listed16k
        .filter((record) => !record.withdrawn && record.current_version_id && record.source?.corpus_id === "demo")
        .map((record, index) => ({ record, index }));
      await Promise.all(
        Array.from({ length: 6 }, async () => {
          for (let next; (next = queue.shift()); ) {
            out[next.index] = itemMap.get(next.record.record_id);
          }
        }),
      );
      shiftIds = out.filter(Boolean).map((x) => x.record_id);
    },
    async () => {
      const out = await feed.describeRecords(listed16k);
      cursorIds = out.map((x) => x.record_id);
    },
    { warmup: 2, runs: 7 },
  );
  assert.deepEqual(cursorIds, shiftIds);

  feed.stop();

  t.diagnostic(
    `newestFirst 1k shuffled sort: before p50/p95 ${sortBench.beforeP50.toFixed(3)}/${sortBench.beforeP95.toFixed(3)} ms, ` +
      `after p50/p95 ${sortBench.afterP50.toFixed(3)}/${sortBench.afterP95.toFixed(3)} ms ` +
      `(${(sortBench.beforeP50 / sortBench.afterP50).toFixed(2)}x)`,
  );
  t.diagnostic(
    `snapshot 1k feed x ${SNAP_BURST}: before p50/p95 ${snapBench.beforeP50.toFixed(3)}/${snapBench.beforeP95.toFixed(3)} ms, ` +
      `after p50/p95 ${snapBench.afterP50.toFixed(3)}/${snapBench.afterP95.toFixed(3)} ms ` +
      `(${(snapBench.beforeP50 / snapBench.afterP50).toFixed(1)}x)`,
  );
  t.diagnostic(
    `describeRecords 16k items (shift ref vs index-head): before p50/p95 ${queueBench.beforeP50.toFixed(3)}/${queueBench.beforeP95.toFixed(3)} ms, ` +
      `after p50/p95 ${queueBench.afterP50.toFixed(3)}/${queueBench.afterP95.toFixed(3)} ms ` +
      `(${(queueBench.beforeP50 / queueBench.afterP50).toFixed(2)}x)`,
  );
});
