import { test } from "node:test";
import assert from "node:assert/strict";
import { feedStats, filterOf, sourceStats, unread } from "../stats.mjs";
import { topics } from "../topics.mjs";

// The rules of the demo's counts (stats.mjs) on 1,000 synthetic articles,
// well past the feed's 300: article i arrived i % 10 days ago, from source
// i % 4, and alert "a" caught every fifth one, alert "b" every seventh.
const NOW = Date.parse("2026-10-05T12:00:00Z");
const HOUR = 3600000;
const DAY = 24 * HOUR;
const rows = Array.from({ length: 1000 }, (_, i) => ({
  record_id: `r${i}`,
  version_id: `v${i}`,
  namespace: `source-${i % 4}`,
  at: NOW - (i % 10) * DAY - HOUR,
}));
const matched = new Map();
for (let i = 0; i < 1000; i++) {
  const caught = [...(i % 5 ? [] : ["a"]), ...(i % 7 ? [] : ["b"])];
  if (caught.length) matched.set(`r${i}`, caught);
}
// Ten days as bounds, newest first: bar k holds [NOW - (k+1) days, NOW - k days).
const days = Array.from({ length: 11 }, (_, k) => NOW - k * DAY);

test("every article counts, and each facet's counts leave that facet out", () => {
  const all = feedStats(rows, { buckets: days }, matched);
  assert.equal(all.total, 1000);
  assert.deepEqual(all.buckets, new Array(10).fill(100));
  assert.deepEqual({ ...all.sources }, { "source-0": 250, "source-1": 250, "source-2": 250, "source-3": 250 });
  // 200 caught by a, 143 by b, 29 by both.
  assert.deepEqual([{ ...all.alerts }, all.any_alert], [{ a: 200, b: 143 }, 314]);

  // Source 1 over the last three days: odd articles, so only day 1 holds
  // any. The bars keep their own days, for the source on each.
  const picked = feedStats(
    rows,
    { after: NOW - 3 * DAY, before: NOW, buckets: days, sources: ["source-1"] },
    matched,
  );
  assert.equal(picked.total, 50);
  assert.deepEqual(picked.buckets, [0, 50, 0, 50, 0, 50, 0, 50, 0, 50]);
  // Its menu still counts every source of the period, for picking another.
  assert.equal(Object.values(picked.sources).reduce((a, b) => a + b, 0), 300);
  assert.equal(picked.sources["source-1"], 50);
  // An alert narrows the sources' counts but not its own menu.
  const caught = feedStats(rows, { alerts: ["b"] }, matched);
  assert.deepEqual([caught.total, caught.alerts.a, caught.any_alert], [143, 200, 314]);
});

test("unread follows the browser's first visit and what it read, and muted sources leave unless picked", () => {
  // Days 0 to 2 arrived after the first visit; ten of them were read.
  const read = rows.filter((r) => r.at > NOW - 2.5 * DAY).slice(0, 10);
  const query = {
    since: NOW - 2.5 * DAY,
    readIds: read.map((r) => `${r.record_id}:${r.version_id}`),
  };
  const all = feedStats(rows, query, matched);
  assert.deepEqual([all.all, all.unread, all.total], [1000, 290, 1000]);
  const unread = feedStats(rows, { ...query, read: "unread" }, matched);
  assert.deepEqual([unread.total, unread.all, unread.unread], [290, 1000, 290]);
  // A new Version of a read article is unread again.
  const corrected = rows.map((r) => (r === read[0] ? { ...r, version_id: "v-new" } : r));
  assert.equal(feedStats(corrected, query, matched).unread, 291);

  const muted = feedStats(rows, { muted: ["source-2"] }, matched);
  assert.equal(muted.total, 750);
  assert.equal(muted.sources["source-2"], undefined);
  const both = feedStats(rows, { muted: ["source-2"], sources: ["source-2"] }, matched);
  assert.equal(both.total, 250);
});

test("a bar holds its lower bound, not its upper one", () => {
  const edge = [
    { record_id: "x", version_id: "x", namespace: "s", at: NOW },
    { record_id: "y", version_id: "y", namespace: "s", at: NOW - DAY },
    { record_id: "z", version_id: "z", namespace: "s", at: NOW + DAY },
  ];
  const s = feedStats(edge, { buckets: [NOW + DAY, NOW, NOW - DAY] }, new Map());
  assert.deepEqual(s.buckets, [1, 1]);
});

test("each source counts all its articles, those caught, its days and its oldest", () => {
  const s = sourceStats(rows, days.slice(0, 8), matched);
  assert.deepEqual(Object.keys(s).sort(), ["source-0", "source-1", "source-2", "source-3"]);
  // Source 0 holds articles 0, 4, 8…: 50 of them are multiples of 20, 36 of
  // 28, and 8 of both.
  assert.equal(s["source-0"].all, 250);
  assert.equal(s["source-0"].caught, 50 + 36 - 8);
  // Even days only, 50 each, over the last seven.
  assert.deepEqual(s["source-0"].days, [50, 0, 50, 0, 50, 0, 50]);
  assert.equal(s["source-0"].first, NOW - 8 * DAY - HOUR);
});

// The pre-fusion counts, kept as the oracle the single pass must reproduce.
function bucketOf(bounds, at) {
  if (at >= bounds[0] || at < bounds.at(-1)) return -1;
  let low = 0;
  let high = bounds.length - 1;
  while (high - low > 1) {
    const mid = (low + high) >> 1;
    if (at >= bounds[mid]) high = mid;
    else low = mid;
  }
  return low;
}

function perFacetFeedStats(rows, query, matched) {
  const every = filterOf(query, matched);
  const butRead = filterOf(query, matched, "read");
  const butSources = filterOf(query, matched, "sources");
  const butAlerts = filterOf(query, matched, "alerts");
  const since = query.since ?? Infinity;
  const readIds = new Set(query.readIds || []);
  const bounds = query.buckets || [];
  const out = {
    total: 0,
    all: 0,
    unread: 0,
    sources: Object.create(null),
    alerts: Object.create(null),
    any_alert: 0,
    buckets: bounds.slice(1).map(() => 0),
  };
  for (const row of rows) {
    if (every(row)) out.total += 1;
    if (butRead(row)) {
      out.all += 1;
      if (unread(row, since, readIds)) out.unread += 1;
    }
    if (butSources(row))
      out.sources[row.namespace] = (out.sources[row.namespace] || 0) + 1;
    if (butAlerts(row)) {
      const caught = matched.get(row.record_id);
      if (caught?.length) {
        out.any_alert += 1;
        for (const id of new Set(caught)) out.alerts[id] = (out.alerts[id] || 0) + 1;
      }
    }
    if (bounds.length > 1 && every(row, false)) {
      const i = bucketOf(bounds, row.at);
      if (i >= 0) out.buckets[i] += 1;
    }
  }
  return out;
}

const BIG_NOW = Date.parse("2026-10-05T12:00:00Z");
const bigRows = Array.from({ length: 10000 }, (_, i) => ({
  record_id: `r${i}`,
  version_id: `v${i % 7}`,
  namespace: `source-${i % 6}`,
  at: BIG_NOW - (i % 30) * DAY - (i % 24) * HOUR,
}));
const bigMatched = new Map();
for (let i = 0; i < 10000; i++) {
  const caught = [...(i % 5 ? [] : ["a"]), ...(i % 7 ? [] : ["b"]), ...(i % 11 ? [] : ["c"])];
  if (caught.length) bigMatched.set(`r${i}`, caught);
}
const bigDays = Array.from({ length: 31 }, (_, k) => BIG_NOW - k * DAY);
const bigRead = bigRows.filter((r) => r.at > BIG_NOW - 3 * DAY).slice(0, 250);
const bigQueries = [
  { buckets: bigDays },
  { buckets: bigDays, after: BIG_NOW - 10 * DAY, before: BIG_NOW },
  { buckets: bigDays, sources: ["source-1", "source-3"] },
  { buckets: bigDays, muted: ["source-2"] },
  { buckets: bigDays, muted: ["source-2"], sources: ["source-2"] },
  { buckets: bigDays, alerts: ["b"] },
  { buckets: bigDays, alerts: ["a", "c"] },
  { buckets: bigDays, since: BIG_NOW - 3 * DAY, readIds: bigRead.map((r) => `${r.record_id}:${r.version_id}`) },
  {
    buckets: bigDays,
    since: BIG_NOW - 3 * DAY,
    readIds: bigRead.map((r) => `${r.record_id}:${r.version_id}`),
    read: "unread",
  },
  {
    buckets: bigDays,
    after: BIG_NOW - 12 * DAY,
    before: BIG_NOW - 2 * DAY,
    muted: ["source-0"],
    sources: ["source-4"],
    alerts: ["a", "b"],
    since: BIG_NOW - 3 * DAY,
    readIds: bigRead.map((r) => `${r.record_id}:${r.version_id}`),
    read: "unread",
  },
];

test("the fused pass counts exactly what the per-facet filters counted on 10k rows", () => {
  for (const query of bigQueries)
    assert.deepEqual(
      feedStats(bigRows, query, bigMatched),
      perFacetFeedStats(bigRows, query, bigMatched),
      JSON.stringify(query),
    );
});

const refFold = (word) => word.normalize("NFD").replace(/\p{M}/gu, "").toLowerCase();
const refWords = (title) =>
  (title.match(/[\p{L}][\p{L}’'-]*/gu) || [])
    .map((w) => w.replace(/^(?:[ldjmntsc]|qu|jusqu|lorsqu|puisqu)['’]/i, "").replace(/['’-]+$/, ""))
    .filter(Boolean);
const refCapital = (word) => /^\p{Lu}/u.test(word);
const refAcronym = (word) => /^\p{Lu}{2,5}$/u.test(word);

// The pre-linearisation topics, on titles whose words are all non-stopwords.
function perFacetTopics(titles, limit = 8, least = 2) {
  const counts = new Map();
  const add = (label, seen) => {
    const key = refFold(label);
    if (seen.has(key)) return;
    seen.add(key);
    const known = counts.get(key);
    if (!known) counts.set(key, { label, count: 1 });
    else {
      known.count += 1;
      if (!label.includes(" ") && !refCapital(label) && refCapital(known.label)) known.label = label;
    }
  };
  for (const title of titles) {
    const seen = new Set();
    const list = refWords(title);
    for (let i = 0; i < list.length; i++) {
      if (refCapital(list[i]) && !refAcronym(list[i])) {
        let j = i;
        while (j + 1 < list.length && j - i < 2 && refCapital(list[j + 1]) && !refAcronym(list[j + 1])) j++;
        if (j > i) add(list.slice(i, j + 1).join(" "), seen);
      }
      if (list[i].length >= 4 || refAcronym(list[i])) add(list[i], seen);
    }
  }
  const names = [...counts.values()].filter((t) => t.label.includes(" ") && t.count >= least);
  return [...counts.values()]
    .filter(
      (t) =>
        t.count >= least &&
        (t.label.includes(" ") ||
          !names.some((n) => refFold(n.label).split(" ").includes(refFold(t.label)) && n.count * 2 > t.count)),
    )
    .sort((a, b) => b.count - a.count || a.label.localeCompare(b.label, "fr"))
    .slice(0, limit);
}

// Many distinct names and single words, so the old per-topic scan of every
// name is visibly slower than one folded lookup per single word.
const syllables = [
  "bel",
  "cor",
  "dan",
  "éli",
  "fau",
  "gar",
  "hél",
  "jor",
  "luc",
  "mar",
  "nél",
  "ori",
  "pau",
  "qui",
  "ros",
  "sol",
  "tam",
  "urb",
  "val",
  "zor",
];
const stem = (i) => {
  let left = i;
  let word = "";
  for (let k = 0; k < 3; k++) {
    word += syllables[left % syllables.length];
    left = Math.floor(left / syllables.length);
  }
  return word;
};
const capitalize = (word) => word[0].toUpperCase() + word.slice(1);
const firstNames = Array.from({ length: 30 }, (_, i) => capitalize(stem(i)));
const lastNames = Array.from({ length: 20 }, (_, i) => capitalize(stem(i + 5000)));
const plainWords = Array.from({ length: 300 }, (_, i) => stem(i + 9000));
const bigTitles = Array.from({ length: 10000 }, (_, i) => {
  const parts = [firstNames[Math.floor(i / lastNames.length) % firstNames.length], lastNames[i % lastNames.length]];
  for (let k = 0; k < 3 + (i % 5); k++) parts.push(plainWords[(i * 13 + k * 29) % plainWords.length]);
  return parts.join(" ");
});

test("linear topics match the single-fold reference on 10k titles", () => {
  for (const limit of [8, 20])
    for (const least of [2, 3])
      assert.deepEqual(
        topics(bigTitles, limit, least),
        perFacetTopics(bigTitles, limit, least),
        `${limit}/${least}`,
      );
});

const median = (values) => [...values].sort((a, b) => a - b)[Math.floor(values.length / 2)];

function paired(before, after, runs = 7) {
  before();
  after();
  const old = [];
  const next = [];
  for (let i = 0; i < runs; i++) {
    let started = performance.now();
    before();
    old.push(performance.now() - started);
    started = performance.now();
    after();
    next.push(performance.now() - started);
  }
  return { before: median(old), after: median(next) };
}

test("the fused stats pass and linear topics stay paired-faster on 10k rows", (t) => {
  const stats = paired(
    () => {
      for (const query of bigQueries) perFacetFeedStats(bigRows, query, bigMatched);
    },
    () => {
      for (const query of bigQueries) feedStats(bigRows, query, bigMatched);
    },
  );
  const folded = paired(
    () => perFacetTopics(bigTitles, 10),
    () => topics(bigTitles, 10),
  );
  t.diagnostic(
    `feedStats 10k x ${bigQueries.length} queries: before p50 ${stats.before.toFixed(2)} ms, ` +
      `after p50 ${stats.after.toFixed(2)} ms (${(stats.before / stats.after).toFixed(2)}x)`,
  );
  t.diagnostic(
    `topics 10k titles: before p50 ${folded.before.toFixed(2)} ms, ` +
      `after p50 ${folded.after.toFixed(2)} ms (${(folded.before / folded.after).toFixed(2)}x)`,
  );
  assert.ok(stats.after < stats.before * 2, "feedStats regressed past 2x the per-facet cost");
  assert.ok(folded.after < folded.before * 2, "topics regressed past 2x the per-title fold cost");
});
