import assert from "node:assert/strict";
import test from "node:test";

// The helpers use the machine's local calendar day. Pin the zone before the
// module (and its Intl formatters) loads so every case below is reproducible.
process.env.TZ = "Europe/Paris";

const { longTime, shortTime } = await import("../src/lib/format.ts");

const clock = new Intl.DateTimeFormat("fr-FR", {
  hour: "2-digit",
  minute: "2-digit",
});
const day = new Intl.DateTimeFormat("fr-FR", { day: "numeric", month: "short" });

const MINUTE = 60000;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;

// The implementation these helpers replace: one Date per formatted value and
// a toDateString comparison for "today". Kept here as the parity oracle.
function referenceShortTime(value, now) {
  const at = new Date(value);
  const minutes = Math.floor((now - at.getTime()) / MINUTE);
  if (minutes < 1) return "maint.";
  if (minutes < 60) return `${minutes} min`;
  return at.toDateString() === new Date(now).toDateString()
    ? clock.format(at)
    : day.format(at);
}

function referenceLongTime(value, now) {
  const minutes = Math.floor((now - new Date(value).getTime()) / MINUTE);
  if (minutes < 1) return "à l’instant";
  if (minutes < 60) return `il y a ${minutes} min`;
  if (minutes < 24 * 60) return `il y a ${Math.floor(minutes / 60)} h`;
  return `le ${day.format(new Date(value))}`;
}

function outcome(fn) {
  try {
    return { value: fn() };
  } catch (error) {
    return { error: error?.constructor?.name };
  }
}

function assertParity(value, now) {
  const where = `${JSON.stringify(value)} at ${
    Number.isFinite(now) ? new Date(now).toISOString() : String(now)
  }`;
  assert.deepEqual(
    outcome(() => shortTime(value, now)),
    outcome(() => referenceShortTime(value, now)),
    `shortTime ${where}`,
  );
  assert.deepEqual(
    outcome(() => longTime(value, now)),
    outcome(() => referenceLongTime(value, now)),
    `longTime ${where}`,
  );
}

test("matches the reference in every age branch across ordinary and DST days", () => {
  const nows = [
    "2026-10-25T11:00:00Z", // Paris, fall-back midday (25-hour local day)
    "2026-10-25T21:30:00Z",
    "2026-10-25T22:30:00Z",
    "2026-10-25T23:30:00Z",
    "2026-03-29T10:00:00Z", // Paris, spring-forward midday (23-hour local day)
    "2026-03-28T23:30:00Z",
    "2026-05-01T00:30:00+02:00",
    "2026-05-01T23:30:00+02:00",
    "2026-05-02T00:30:00+02:00",
    "2026-01-15T12:00:00+01:00",
  ].map(Date.parse);
  const deltas = [
    -90 * DAY,
    -2 * DAY,
    -26 * HOUR,
    -25 * HOUR,
    -24 * HOUR,
    -23 * HOUR,
    -13 * HOUR,
    -61 * MINUTE,
    -60 * MINUTE,
    -59 * MINUTE,
    -1,
    0,
    MINUTE,
    HOUR,
    DAY,
  ];

  for (const now of nows) {
    for (const delta of deltas) {
      assertParity(new Date(now + delta).toISOString(), now);
    }
  }
});

test("refreshes the cached bounds when now crosses local midnight", () => {
  const before = Date.parse("2026-05-01T00:30:00+02:00");
  const previousDay = "2026-04-30T23:30:00+02:00";
  const sameDay = "2026-05-01T00:15:00+02:00";

  // Exactly 60 minutes old and on the previous local day: a day label, not a clock.
  assertParity(previousDay, before);
  assert.equal(shortTime(previousDay, before), "30 avr.");
  assertParity(sameDay, before);
  assert.equal(shortTime(sameDay, before), "15 min");

  // Populate the cache on 1 May, then move now past midnight with a value
  // that is still on 1 May. A stale [start, end) would keep showing a clock.
  const late = Date.parse("2026-05-01T23:30:00+02:00");
  const value = "2026-05-01T00:30:00+02:00";
  assertParity(value, late);
  assert.equal(shortTime(value, late), "00:30");

  const afterMidnight = Date.parse("2026-05-02T00:30:00+02:00");
  assertParity(value, afterMidnight);
  assert.equal(shortTime(value, afterMidnight), "1 mai");
});

test("keeps one local day identity across 23- and 25-hour DST days", () => {
  // Spring forward: 29 March 2026 is 23 hours long in Paris.
  const springNow = Date.parse("2026-03-29T12:00:00+02:00");
  const springSameDay = "2026-03-29T00:30:00+01:00";
  const springPreviousDay = "2026-03-28T23:30:00+01:00";
  assertParity(springSameDay, springNow);
  assert.equal(shortTime(springSameDay, springNow), "00:30");
  assertParity(springPreviousDay, springNow);
  assert.equal(shortTime(springPreviousDay, springNow), "28 mars");

  // Fall back: 25 October 2026 is 25 hours long in Paris.
  const fallNow = Date.parse("2026-10-25T12:00:00+01:00");
  const fallSameDay = "2026-10-25T02:30:00+02:00";
  const fallPreviousDay = "2026-10-24T23:30:00+02:00";
  assertParity(fallSameDay, fallNow);
  assert.equal(shortTime(fallSameDay, fallNow), "02:30");
  assertParity(fallPreviousDay, fallNow);
  assert.equal(shortTime(fallPreviousDay, fallNow), "24 oct.");
});

test("throws exactly like the reference for invalid dates and now values", () => {
  const now = Date.parse("2026-05-01T12:00:00Z");
  for (const value of ["", "not-a-date", "2026-13-45T99:99:99Z"]) {
    assertParity(value, now);
  }
  assertParity("2026-05-01T11:00:00Z", NaN);
  assertParity("not-a-date", NaN);
});

test("keeps labels correct while the bounded day cache evicts old entries", () => {
  const first = Date.parse("2020-01-01T12:00:00Z");
  const now = Date.parse("2026-05-01T12:00:00Z");

  // More distinct local days than the 512-entry cap, then repeat the oldest
  // ones so an evicted key has to be formatted again correctly.
  for (let index = 0; index < 700; index++) {
    assertParity(new Date(first + index * DAY).toISOString(), now);
  }
  for (let index = 0; index < 20; index++) {
    assertParity(new Date(first + index * DAY).toISOString(), now);
  }
});

test("falls back to direct labels when the process timezone changes after load", () => {
  const now = Date.parse("2026-10-25T11:00:00Z");
  const values = [
    "2026-10-22T22:00:00Z",
    "2026-10-23T23:00:00Z",
    "2026-10-25T00:00:00Z",
    "2026-03-29T01:30:00Z",
  ];

  // Warm the label cache under the formatters' original zone first.
  for (const value of values) assertParity(value, now);

  process.env.TZ = "America/New_York";
  try {
    for (let delta = -3 * DAY; delta <= 3 * DAY; delta += HOUR) {
      assertParity(new Date(now + delta).toISOString(), now);
    }
  } finally {
    process.env.TZ = "Europe/Paris";
  }

  for (const value of values) assertParity(value, now);
});

