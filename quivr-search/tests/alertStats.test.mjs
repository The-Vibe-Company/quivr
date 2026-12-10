import assert from "node:assert/strict";
import test from "node:test";
import { alertStats } from "../src/lib/alertStats.ts";
import { daily } from "../src/lib/moments.ts";

// The alert sheet's numbers, fused into one pass over the caught articles
// (THE-1017). The reference below is the previous per-list scan: both must
// agree on every window, bucket and source, including invalid dates.

const NOW = Date.parse("2026-10-04T15:00:00");
const HOUR = 3600000;
const DAY = 24 * HOUR;
let n = 0;

/** An article that arrived `ago` milliseconds before NOW. */
const at = (ago, namespace = "Dépêches") => ({
  record_id: `r${++n}`,
  version_id: `v${n}`,
  namespace,
  title: "",
  excerpt: "",
  received_at: new Date(NOW - ago).toISOString(),
});

const dayMonth = new Intl.DateTimeFormat("fr-FR", { day: "numeric", month: "short" });

const reference = ({ createdAt, caught, oldest, arrived, now, total }) => {
  const times = caught
    .map((item) => Date.parse(item.received_at || item.published_at || ""))
    .filter((time) => !Number.isNaN(time));
  const created = createdAt ? Date.parse(createdAt) : NaN;
  const dated = !Number.isNaN(created);
  const since = dated ? created : oldest;
  const age = since === null ? 0 : Math.max(0, now - since);
  const between = (from, to) => times.filter((t) => t > from && t <= to).length;
  const week = between(now - 7 * DAY, now);
  const growth =
    since !== null && age >= 14 * DAY && oldest !== null && oldest <= now - 14 * DAY
      ? (() => {
          const before = between(now - 14 * DAY, now - 7 * DAY);
          return { week, before, change: before ? Math.round(((week - before) / before) * 100) : null };
        })()
      : null;
  const count = dated ? total : times.length;
  const perDay = count && since !== null ? count / Math.max(age / DAY, 1 / 24) : null;
  const share = since !== null && arrived ? Math.min(1, between(since - 1, now) / arrived) : null;

  let mode = "days";
  let bars;
  let average = null;
  if (since === null || age < 2 * DAY) {
    mode = "hours";
    const top = new Date(now).setMinutes(0, 0, 0);
    bars = Array.from({ length: 24 }, (_, i) => {
      const start = top - (23 - i) * HOUR;
      return {
        key: String(start),
        label: `${new Date(start).getHours()} h`,
        count: between(start - 1, start + HOUR - 1),
        recent: true,
      };
    });
  } else {
    const size = Math.min(30, Math.max(7, Math.ceil(age / DAY) + 1));
    const iso = times.map((t) => new Date(t).toISOString());
    const days = daily(iso, now, size + 6);
    bars = days.slice(6).map((d, i) => ({
      key: d.day,
      label: dayMonth.format(new Date(`${d.day}T12:00:00`)),
      count: d.count,
      recent: i >= size - 7,
    }));
    if (size >= 14)
      average = bars.map((_, i) => days.slice(i, i + 7).reduce((sum, d) => sum + d.count, 0) / 7);
  }

  const bySource = new Map();
  for (const item of caught) bySource.set(item.namespace, (bySource.get(item.namespace) || 0) + 1);
  const hours = new Array(24).fill(0);
  for (const t of times) hours[new Date(t).getHours()] += 1;

  return {
    since,
    dated,
    young: dated && age < 7 * DAY,
    feedSince: oldest,
    week,
    growth,
    perDay,
    share,
    mode,
    bars,
    average,
    sources: [...bySource]
      .map(([namespace, count]) => ({ namespace, count }))
      .sort((a, b) => b.count - a.count),
    hours,
  };
};

const run = (createdAt, caught, index, total = caught.length) =>
  alertStats({ createdAt, caught, ...index, now: NOW, total });

const cases = [
  [
    "a recent alert by the hour",
    {
      createdAt: new Date(NOW - 5 * HOUR).toISOString(),
      caught: [at(1 * HOUR), at(2 * HOUR), at(2.5 * HOUR), at(30 * DAY, "Sites")],
      oldest: NOW - 4 * HOUR,
      arrived: 6,
      total: 5,
      now: NOW,
    },
  ],
  [
    "an undated alert from the index's window",
    {
      caught: [at(1 * HOUR), at(8 * DAY, "Sites"), at(9 * DAY), at(9 * DAY)],
      oldest: NOW - 30 * HOUR,
      arrived: 4,
      total: 12,
      now: NOW,
    },
  ],
  [
    "growth over two weeks of bars",
    {
      createdAt: new Date(NOW - 20 * DAY).toISOString(),
      caught: [at(1 * DAY), at(2 * DAY, "Sites"), at(9 * DAY), at(10 * DAY)],
      oldest: NOW - 21 * DAY,
      arrived: 5,
      total: 4,
      now: NOW,
    },
  ],
  [
    "an invalid creation date and invalid article dates",
    {
      createdAt: "not-a-date",
      caught: [
        { ...at(1 * DAY), received_at: "", published_at: "2026-10-03T10:00:00Z" },
        { ...at(2 * DAY), received_at: "not-a-date" },
        at(8 * DAY, "Sites"),
      ],
      oldest: NOW - 25 * DAY,
      arrived: 3,
      total: 7,
      now: NOW,
    },
  ],
  [
    "nothing caught and no index",
    {
      caught: [],
      oldest: null,
      arrived: 0,
      total: 0,
      now: NOW,
    },
  ],
];

for (const [name, input] of cases)
  test(`the fused pass matches the previous scan: ${name}`, () => {
    assert.deepEqual(
      run(input.createdAt, input.caught, input, input.total),
      reference(input),
    );
  });

test("an invalid article date still counts its source but no time bucket", () => {
  const caught = [
    { ...at(1 * HOUR), received_at: "not-a-date", namespace: "Sites" },
    at(2 * HOUR),
    at(3 * HOUR),
  ];
  const stats = run(new Date(NOW - 5 * HOUR).toISOString(), caught, {
    oldest: NOW - 4 * HOUR,
    arrived: 3,
  });
  assert.deepEqual(stats.sources, [
    { namespace: "Dépêches", count: 2 },
    { namespace: "Sites", count: 1 },
  ]);
  assert.equal(stats.bars.reduce((sum, bar) => sum + bar.count, 0), 2);
  assert.equal(stats.hours.reduce((sum, count) => sum + count, 0), 2);
});

test("each hour bucket keeps the same bounds, future articles included", () => {
  const top = new Date(NOW).setMinutes(0, 0, 0);
  const caught = [
    at(-20 * 60 * 1000),
    at(1 * HOUR),
    at(2 * HOUR + 30 * 60 * 1000),
  ];
  const stats = run(new Date(NOW - 5 * HOUR).toISOString(), caught, {
    oldest: NOW - 4 * HOUR,
    arrived: 3,
  });
  const expected = caught.filter((item) => {
    const t = Date.parse(item.received_at);
    return t > top - 23 * HOUR - 1 && t <= top + HOUR - 1;
  }).length;
  assert.equal(stats.bars.reduce((sum, bar) => sum + bar.count, 0), expected);
  assert.equal(stats.week, 2);
});
