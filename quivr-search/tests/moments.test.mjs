// moments.ts groups and formats the feed timeline. These cases pin its names,
// bounds and labels against the literal behaviour it must keep, including DST
// days, year changes and malformed timestamps.
process.env.TZ = "Europe/Paris";
const {
  dayBounds,
  daily,
  dayLabel,
  dayOf,
  hourly,
  localInstant,
  momentOf,
  moments,
  shiftDay,
  shortDay,
} = await import("../src/lib/moments.ts");

import assert from "node:assert/strict";
import test from "node:test";

const weekday = new Intl.DateTimeFormat("fr-FR", {
  weekday: "long",
  day: "numeric",
  month: "short",
});
const weekdayYear = new Intl.DateTimeFormat("fr-FR", {
  weekday: "long",
  day: "numeric",
  month: "short",
  year: "numeric",
});
const short = new Intl.DateTimeFormat("fr-FR", { weekday: "short" });

const refDayStart = (time) => new Date(time).setHours(0, 0, 0, 0);
const refStartOf = (day) => {
  const [y, m, d] = day.split("-").map(Number);
  return new Date(y, m - 1, d).getTime();
};
const refDayOf = (value) => {
  const at = new Date(value);
  const pad = (n) => String(n).padStart(2, "0");
  return `${at.getFullYear()}-${pad(at.getMonth() + 1)}-${pad(at.getDate())}`;
};
const refShiftDay = (day, count) => {
  const [y, m, d] = day.split("-").map(Number);
  return refDayOf(new Date(y, m - 1, d + count).getTime());
};
const refLocalInstant = (time) => {
  const at = new Date(time);
  const pad = (n) => String(Math.abs(n)).padStart(2, "0");
  const offset = -at.getTimezoneOffset();
  return (
    `${refDayOf(time)}T${pad(at.getHours())}:${pad(at.getMinutes())}:${pad(at.getSeconds())}` +
    `${offset < 0 ? "-" : "+"}${pad(Math.trunc(offset / 60))}:${pad(offset % 60)}`
  );
};
const refDayBounds = (day) => ({
  after: refLocalInstant(refStartOf(day)),
  before: refLocalInstant(refStartOf(refShiftDay(day, 1))),
});
const refDayLabel = (day, now) => {
  const start = refStartOf(day);
  const days = Math.round((refDayStart(now) - start) / 86400000);
  if (days === 0) return "Aujourd’hui";
  if (days === 1) return "Hier";
  const format =
    new Date(start).getFullYear() === new Date(now).getFullYear() ? weekday : weekdayYear;
  const label = format.format(start);
  return label[0].toUpperCase() + label.slice(1);
};
const refShortDay = (day, now) => {
  const label = refDayLabel(day, now);
  if (label === "Aujourd’hui") return "auj.";
  if (label === "Hier") return "hier";
  const [y, m, d] = day.split("-").map(Number);
  return short.format(new Date(y, m - 1, d));
};
const refMomentOf = (value, now) => {
  const time = value ? Date.parse(value) : NaN;
  if (Number.isNaN(time)) return { key: "older", label: "Plus ancien" };
  if (now - time < 3600000) return { key: "hour", label: "Dernière heure" };
  const days = Math.round((refDayStart(now) - refDayStart(time)) / 86400000);
  if (days <= 0) return { key: "today", label: "Aujourd’hui" };
  if (days === 1) return { key: "yesterday", label: "Hier" };
  if (days < 7) return { key: "week", label: "7 derniers jours" };
  return { key: "older", label: "Plus ancien" };
};
const refMoments = (rows, when, now) => {
  const out = [];
  for (const row of rows) {
    const moment = refMomentOf(when(row), now);
    const last = out.at(-1);
    if (last?.key === moment.key) last.rows.push(row);
    else out.push({ ...moment, rows: [row] });
  }
  return out;
};
const refDaily = (times, now, count = 7) => {
  const days = Array.from({ length: count }, (_, i) => {
    const start = new Date(now);
    start.setHours(0, 0, 0, 0);
    start.setDate(start.getDate() - (count - 1 - i));
    return { day: refDayOf(start.getTime()), count: 0 };
  });
  const index = new Map(days.map((d, i) => [d.day, i]));
  for (const value of times) {
    const i = value ? index.get(refDayOf(value)) : undefined;
    if (i !== undefined) days[i].count += 1;
  }
  return days;
};
const refHourly = (times, day, now) => {
  const [y, m, d] = day.split("-").map(Number);
  const start = new Date(y, m - 1, d).getTime();
  const end = new Date(y, m - 1, d + 1).getTime();
  const today = start === refDayStart(now);
  const counts = new Array(today ? new Date(now).getHours() + 1 : 24).fill(0);
  for (const value of times) {
    const time = value ? Date.parse(value) : NaN;
    if (time >= start && time < end && time <= now) counts[new Date(time).getHours()] += 1;
  }
  return { counts, today };
};

const NOWS = [
  Date.parse("2026-10-03T12:00:00Z"),
  Date.parse("2026-03-29T00:30:00Z"),
  Date.parse("2026-03-29T01:30:00Z"),
  Date.parse("2026-10-25T00:30:00Z"),
  Date.parse("2026-10-25T01:30:00Z"),
  Date.parse("2025-12-31T23:30:00Z"),
];
const VALUES = [
  "2026-10-03T11:30:00Z",
  "2026-10-03T10:00:00Z",
  "2026-10-02T23:30:00Z",
  "2026-10-02T23:00:00Z",
  "2026-09-29T12:00:00Z",
  "2026-03-29T00:59:00Z",
  "2026-03-29T01:00:00Z",
  "2026-10-25T00:59:00Z",
  "2026-10-25T01:00:00Z",
  "2025-12-31T22:00:00Z",
  "2027-01-01T00:00:00Z",
  "",
  "not-a-date",
  undefined,
];

test("day names, bounds and shifts keep their local meaning across DST and years", () => {
  const days = ["2026-03-28", "2026-03-29", "2026-03-30", "2026-10-24", "2026-10-25", "2026-10-26", "2025-12-31", "2026-01-01"];
  for (const day of days) {
    assert.equal(dayOf(`${day}T12:00:00+02:00`), refDayOf(`${day}T12:00:00+02:00`));
    assert.equal(dayOf(`${day}T12:00:00+01:00`), refDayOf(`${day}T12:00:00+01:00`));
    for (const count of [-2, -1, 0, 1, 2, 370]) {
      assert.equal(shiftDay(day, count), refShiftDay(day, count));
    }
    assert.deepEqual(dayBounds(day), refDayBounds(day));
    assert.equal(localInstant(refStartOf(day)), refLocalInstant(refStartOf(day)));
  }
  assert.equal(localInstant(Date.parse("2026-10-03T22:30:00Z")), "2026-10-04T00:30:00+02:00");
  assert.equal(localInstant(Date.parse("2026-01-01T23:30:00Z")), "2026-01-02T00:30:00+01:00");
});

test("moment labels agree with the previous implementation for every fixture", () => {
  for (const now of NOWS) {
    for (const value of VALUES) {
      assert.deepEqual(momentOf(value, now), refMomentOf(value, now), `${value} at ${now}`);
    }
  }
  assert.deepEqual(momentOf("2026-10-03T11:30:00Z", NOWS[0]), {
    key: "hour",
    label: "Dernière heure",
  });
  assert.deepEqual(momentOf(undefined, NOWS[0]), { key: "older", label: "Plus ancien" });
});

test("grouping rows keeps the same consecutive moments and row order", () => {
  const rows = VALUES.map((at, id) => ({ id, at }));
  const when = (row) => row.at;
  for (const now of NOWS) {
    assert.deepEqual(moments(rows, when, now), refMoments(rows, when, now));
  }
  assert.deepEqual(
    moments(
      [
        { at: "2026-10-03T11:30:00Z" },
        { at: "2026-10-03T11:00:00Z" },
        { at: undefined },
        { at: "2026-10-02T20:00:00Z" },
      ],
      (row) => row.at,
      NOWS[0],
    ).map((moment) => moment.key),
    ["hour", "today", "older", "yesterday"],
  );
});

test("daily buckets and hourly counts keep the same local days and hours", () => {
  for (const now of NOWS) {
    for (const count of [1, 7, 10]) {
      assert.deepEqual(daily(VALUES, now, count), refDaily(VALUES, now, count));
      assert.deepEqual(daily([], now, count), refDaily([], now, count));
    }
    const today = refDayOf(now);
    const yesterday = refShiftDay(today, -1);
    for (const day of [today, yesterday, refShiftDay(today, 1)]) {
      assert.deepEqual(hourly(VALUES, day, now), refHourly(VALUES, day, now));
    }
  }
  assert.deepEqual(daily(["2026-10-03T11:00:00Z", "2026-10-03T22:30:00Z"], NOWS[0], 2), [
    { day: "2026-10-02", count: 0 },
    { day: "2026-10-03", count: 1 },
  ]);
});

test("day and short-day labels keep their exact French wording", () => {
  const now = Date.parse("2026-10-03T12:00:00Z");
  for (const day of ["2026-10-03", "2026-10-02", "2026-10-01", "2025-12-31", "2026-03-29", "2026-10-25"]) {
    assert.equal(dayLabel(day, now), refDayLabel(day, now));
    assert.equal(shortDay(day, now), refShortDay(day, now));
  }
  assert.equal(dayLabel("2026-10-03", now), "Aujourd’hui");
  assert.equal(dayLabel("2026-10-02", now), "Hier");
  assert.equal(dayLabel("2026-10-01", now), "Jeudi 1 oct.");
  assert.equal(dayLabel("2025-12-31", now), "Mercredi 31 déc. 2025");
  assert.equal(shortDay("2026-10-03", now), "auj.");
  assert.equal(shortDay("2026-10-02", now), "hier");
  assert.equal(shortDay("2026-10-01", now), "jeu.");
});
