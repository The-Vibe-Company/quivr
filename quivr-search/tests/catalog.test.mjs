import { test } from "node:test";
import assert from "node:assert/strict";
import { createCatalog, statsQuery, topicsQuery } from "../catalog.mjs";

const NOW = "2026-03-10T12:00:00Z";
const source = { corpus_id: "demo", namespace: "archive" };
const recordOf = (id) => ({ record_id: id, current_version_id: `v-${id}`, withdrawn: false, source });
const versionOf = (id, accepted_at) => ({
  version_id: `v-${id}`,
  accepted_at,
  manifest: { parts: [{ role: "title", content: { kind: "text", text: `Titre ${id}` } }] },
});

// A fake engine over literal articles: counts and listings by acceptance
// time, Record lookups and single Version reads. `counted` overrides a
// day's count, as an engine whose day holds more than a page would.
function engine(articles, { lookup = "supported", counted = {}, missing = new Set(), hold } = {}) {
  const calls = [];
  const byId = new Map(articles.map((a) => [a.id, a]));
  const upstream = async (path, method = "GET", body) => {
    const url = new URL(path, "http://core");
    const p = url.searchParams;
    calls.push({ path: url.pathname, after: p.get("accepted_after"), before: p.get("accepted_before"), items: body?.items });
    const inside = (a) =>
      (!p.get("accepted_after") || Date.parse(a.at) >= Date.parse(p.get("accepted_after"))) &&
      (!p.get("accepted_before") || Date.parse(a.at) < Date.parse(p.get("accepted_before")));
    if (url.pathname === "/v0/records/count")
      return { status: 200, data: { count: counted[p.get("accepted_after")] ?? articles.filter(inside).length } };
    if (url.pathname === "/v0/records") {
      assert.equal(p.get("order"), "accepted_at_desc");
      const items = articles.filter(inside).sort((a, b) => Date.parse(b.at) - Date.parse(a.at)).map((a) => recordOf(a.id));
      return { status: 200, data: { items } };
    }
    if (url.pathname === "/v0/records/lookup") {
      assert.equal(method, "POST");
      if (lookup === "unsupported") return { status: 405, data: {} };
      await hold;
      return { status: 200, data: { items: body.items.map((entry, index) =>
        missing.has(entry.record_id)
          ? { index, error: { code: "not_found", retryable: false } }
          : { index, record: recordOf(entry.record_id), version: versionOf(entry.record_id, byId.get(entry.record_id).at) }) } };
    }
    const [, , , id] = url.pathname.split("/");
    const article = byId.get(decodeURIComponent(id));
    return { status: 200, data: versionOf(article.id, article.at) };
  };
  return { calls, upstream };
}

const settle = async (read) => {
  for (let i = 0; i < 10000; i++) {
    const value = await read();
    if (!value.building) return value;
    await new Promise(setImmediate);
  }
  throw new Error("still building");
};
const built = (catalog) => settle(() => catalog.feed(statsQuery({})));
// Each indexed article's time, in seconds, as the alerts' dates carry it.
const dates = (catalog, ids) =>
  Object.fromEntries(
    Object.entries(catalog.alerts({ items: [], matched: Object.fromEntries(ids.map((id) => [id, true])) }).dated.records)
      .map(([id, [, , seconds]]) => [id, new Date(seconds * 1000).toISOString()]),
  );

test("a day of at most a page is listed once and dated exactly by one lookup, a fuller one by the hour", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.parse(NOW) });
  const articles = [
    { id: "late", at: "2026-03-09T22:30:15.000Z" },
    { id: "early", at: "2026-03-09T05:10:00.000Z" },
  ];
  const hourly = { late: "2026-03-09T22:00:00.000Z", early: "2026-03-09T05:00:00.000Z" };
  const cases = [
    { name: "supported", lookups: 1, lists: 1, expected: Object.fromEntries(articles.map((a) => [a.id, a.at])) },
    // An engine without the lookup cannot date them: the day is listed again by the hour.
    { name: "unsupported", options: { lookup: "unsupported" }, lookups: 1, lists: 25, expected: hourly },
    { name: "full", options: { counted: { "2026-03-09T00:00:00.000Z": 101 } }, lookups: 0, lists: 24, expected: hourly },
  ];
  for (const { name, options, lookups, lists, expected } of cases) {
    const { calls, upstream } = engine(articles, options);
    const catalog = createCatalog({ upstream, corpus: "demo", caught: async () => ({}) });
    await built(catalog);
    const day = calls.filter((c) => c.path === "/v0/records");
    assert.equal(day.length, lists, name);
    if (name === "supported")
      assert.deepEqual([day[0].after, day[0].before], ["2026-03-09T00:00:00.000Z", "2026-03-10T00:00:00.000Z"]);
    const asked = calls.filter((c) => c.path === "/v0/records/lookup");
    assert.equal(asked.length, lookups, name);
    if (lookups)
      assert.deepEqual(asked[0].items, [
        { record_id: "late", version_id: "v-late" },
        { record_id: "early", version_id: "v-early" },
      ]);
    assert.deepEqual(dates(catalog, ["late", "early"]), expected, name);
  }
});

test("titles are read a hundred Versions per lookup, once each, and alone on an older engine", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.parse(NOW) });
  const articles = Array.from({ length: 150 }, (_, i) => ({
    id: `a${String(i).padStart(3, "0")}`,
    at: new Date(Date.parse("2026-03-09T00:00:00Z") + i * 60000).toISOString(),
  }));
  // The day holds more than a page, so the build lists it by the hour and reads no title.
  const counted = { "2026-03-09T00:00:00.000Z": 150 };
  const q = topicsQuery(new URLSearchParams({ after: "2026-03-09T00:00:00Z", before: "2026-03-10T00:00:00Z" }));
  for (const lookup of ["supported", "unsupported"]) {
    let release;
    const hold = new Promise((resolve) => (release = resolve));
    const { calls, upstream } = engine(articles, { lookup, counted, missing: new Set(["a007"]), hold });
    const catalog = createCatalog({ upstream, corpus: "demo", caught: async () => ({}) });
    await built(catalog);
    assert.equal(calls.filter((c) => c.path === "/v0/records/lookup").length, 0, lookup);
    // Asked twice while the first reads are on their way.
    assert.equal((await catalog.titles(q)).building, true);
    await new Promise(setImmediate);
    await catalog.titles(q);
    release();
    const { known } = await settle(() => catalog.titles(q));
    const asked = calls.filter((c) => c.path === "/v0/records/lookup");
    const single = calls.filter((c) => c.path.includes("/versions/")).map((c) => c.path.split("/")[3]);
    const ids = articles.map((a) => a.id);
    if (lookup === "supported") {
      assert.ok(asked.every((c) => c.items.length <= 100), lookup);
      assert.deepEqual(asked.flatMap((c) => c.items.map((e) => e.record_id)).sort(), ids, lookup);
      assert.deepEqual(single, [], lookup);
      // A Version the engine says is gone is not read again alone.
      assert.equal(known.length, 149, lookup);
    } else {
      // At most one refused lookup per batch of a hundred.
      assert.ok(asked.length <= 2, lookup);
      assert.deepEqual(single.sort(), ids, lookup);
      assert.equal(known.length, 150, lookup);
    }
  }
});

test("each alert counts the articles at or after its start, unsorted and undated alike", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.parse(NOW) });
  const articles = [
    { id: "a", at: "2026-03-09T01:00:00.000Z" },
    { id: "b", at: "2026-03-09T05:00:00.000Z" },
    { id: "c", at: "2026-03-09T22:30:00.000Z" },
  ];
  const { upstream } = engine(articles);
  const catalog = createCatalog({ upstream, corpus: "demo", caught: async () => ({}) });
  await built(catalog);
  // Out of order, duplicated, before, between, at and after the articles;
  // a missing, empty or unusable date counts from the oldest article.
  const items = [
    { alert_id: "before", created_at: "2026-03-09T00:00:00.000Z" },
    { alert_id: "at", created_at: "2026-03-09T05:00:00.000Z" },
    { alert_id: "between", created_at: "2026-03-09T06:00:00.000Z" },
    { alert_id: "after", created_at: "2026-03-09T23:00:00.000Z" },
    { alert_id: "missing" },
    { alert_id: "empty", created_at: "" },
    { alert_id: "unparseable", created_at: "not a date" },
    { alert_id: "duplicate", created_at: "2026-03-09T05:00:00.000Z" },
    { alert_id: "reversed", created_at: "2026-03-09T22:30:00.000Z" },
  ];
  const { items: out, dated } = catalog.alerts({ items, matched: {} });
  assert.deepEqual(
    out.map((alert) => [alert.alert_id, alert.arrived]),
    [
      ["before", 3],
      ["at", 2],
      ["between", 1],
      ["after", 0],
      ["missing", 3],
      ["empty", 3],
      ["unparseable", 3],
      ["duplicate", 2],
      ["reversed", 1],
    ],
  );
  assert.equal(dated.oldest, "2026-03-09T01:00:00.000Z");
});

test("arrival counts on an empty index are zero, undated alerts included", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.parse(NOW) });
  const { upstream } = engine([]);
  const catalog = createCatalog({ upstream, corpus: "demo", caught: async () => ({}) });
  await built(catalog);
  const { items, dated } = catalog.alerts({
    items: [{ alert_id: "dated", created_at: "2026-03-09T00:00:00.000Z" }, { alert_id: "undated" }],
    matched: {},
  });
  assert.deepEqual(items.map((alert) => alert.arrived), [0, 0]);
  assert.equal(dated.oldest, null);
});

test("concurrent topic misses share one run and return the same value", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.parse(NOW) });
  const articles = [
    { id: "a", at: "2026-03-09T01:00:00.000Z" },
    { id: "b", at: "2026-03-09T02:00:00.000Z" },
  ];
  const { upstream } = engine(articles);
  let catches = 0;
  const catalog = createCatalog({
    upstream,
    corpus: "demo",
    caught: async () => {
      catches += 1;
      return {};
    },
  });
  await built(catalog);
  // Only the misses after the build count here.
  catches = 0;
  const q = topicsQuery(
    new URLSearchParams({
      after: "2026-03-09T00:00:00Z",
      before: "2026-03-10T00:00:00Z",
      alert: "a1",
    }),
  );
  const first = catalog.topics(q);
  const second = catalog.topics(q);
  const [a, b] = await Promise.all([first, second]);
  assert.equal(catches, 1);
  assert.equal(a, b);
  assert.deepEqual(a.items, b.items);
});
