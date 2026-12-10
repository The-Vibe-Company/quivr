// The Alerts rail badge counts every catch this browser has not read without
// grouping them by alert or sorting: countUnreadCatches must agree exactly
// with catches(...).byRecord, the map the alerts page reads.
import assert from "node:assert/strict";
import test from "node:test";
import { register } from "node:module";

// alerts.ts imports its siblings without extensions, as Vite resolves them;
// Node's type stripping needs the extension to load them here.
const loader = `export async function resolve(specifier, context, nextResolve) {
  if (specifier.startsWith(".") && !/\\.[cm]?[jt]s$/.test(specifier)) {
    try { return await nextResolve(specifier + ".ts", context); } catch {}
  }
  return nextResolve(specifier, context);
}`;
register("data:text/javascript," + encodeURIComponent(loader));
const { catches, countUnreadCatches } = await import("../src/lib/alerts.ts");

const feed = (id, version, receivedAt = "2026-01-02T00:00:00Z") => ({
  record_id: id,
  version_id: version,
  namespace: "Dépêches",
  title: id,
  excerpt: "",
  received_at: receivedAt,
});

const list = ({ available = true, matched, dated } = {}) => ({
  available,
  described: false,
  items: [],
  matched: matched || {},
  dated,
});

// The count the old badge computed from catches' per-record map.
const fromCatches = (alerts, items, isUnread) => {
  let count = 0;
  for (const item of catches(alerts, items).byRecord.values())
    if (isUnread(item)) count += 1;
  return count;
};

const parity = (alerts, items, isUnread) =>
  assert.equal(
    countUnreadCatches(alerts, items, isUnread),
    fromCatches(alerts, items, isUnread),
  );

test("a null or unavailable alert list catches nothing", () => {
  const unread = () => true;
  assert.equal(countUnreadCatches(null, [], unread), 0);
  parity(null, [], unread);
  const unavailable = list({ available: false, matched: { r1: ["a1"] } });
  assert.equal(countUnreadCatches(unavailable, [feed("r1", "v1")], unread), 0);
  parity(unavailable, [feed("r1", "v1")], unread);
});

test("the feed's article dates a catch in preference to the facade's index", () => {
  const alerts = list({
    matched: { r1: ["a1"] },
    dated: { namespaces: ["Index"], records: { r1: ["v-index", 0, 1] }, oldest: null, building: false },
  });
  const items = [feed("r1", "v-feed")];
  // Only the feed version counts as unread here: an index-first count would be 0.
  const onlyFeed = (item) => item.version_id === "v-feed" && item.namespace === "Dépêches";
  assert.equal(countUnreadCatches(alerts, items, onlyFeed), 1);
  parity(alerts, items, onlyFeed);
  // The index version alone would count instead if it were used.
  assert.equal(countUnreadCatches(alerts, items, (item) => item.version_id === "v-index"), 0);
  parity(alerts, items, (item) => item.version_id === "v-index");
});

test("a catch the feed lacks is dated by the facade's index", () => {
  const alerts = list({
    matched: { old: ["a1"], fresh: ["a2"] },
    dated: {
      namespaces: ["Archives"],
      records: { old: ["v-old", 0, 1_700_000_000] },
      oldest: null,
      building: false,
    },
  });
  const items = [feed("fresh", "v-fresh", "2026-01-03T00:00:00Z")];
  const unread = (item) => item.received_at > "2026-01-01T00:00:00Z";
  // The index dates `old` in 2023, so it is read; only `fresh` is unread.
  assert.equal(countUnreadCatches(alerts, items, unread), 1);
  parity(alerts, items, unread);
  // An index date after the cutoff counts it.
  const later = (item) => item.received_at > "2025-01-01T00:00:00Z";
  assert.equal(countUnreadCatches(alerts, items, later), 1);
  parity(alerts, items, later);
});

test("a catch without a feed article or an index date is skipped", () => {
  const alerts = list({ matched: { ghost: ["a1"], known: ["a2"] } });
  const items = [feed("known", "v-known")];
  const unread = () => true;
  assert.equal(countUnreadCatches(alerts, items, unread), 1);
  parity(alerts, items, unread);
});

test("read and unread catches mix without double counting a shared article", () => {
  const alerts = list({
    matched: {
      r1: ["a1", "a2"],
      r2: ["a1"],
      r3: ["a2"],
      r4: ["a3"],
      ghost: ["a4"],
    },
    dated: {
      namespaces: ["Archives", "Dépêches"],
      records: {
        r4: ["v4", 1, 1_800_000_000],
      },
      oldest: null,
      building: false,
    },
  });
  const items = [
    feed("r1", "v1"),
    feed("r2", "v2"),
    feed("r3", "v3"),
    feed("r5", "v5"),
  ];
  // Every unique caught article counts once, read or not; `ghost` has no date.
  const read = new Set(["r2:v2"]);
  const isUnread = (item) => !read.has(`${item.record_id}:${item.version_id}`);
  assert.equal(countUnreadCatches(alerts, items, isUnread), 3);
  parity(alerts, items, isUnread);
});
