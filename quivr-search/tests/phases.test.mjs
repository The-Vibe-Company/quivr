import { test } from "node:test";
import assert from "node:assert/strict";
import { createPhaseWindow, parseServerTiming } from "../phases.mjs";

// The engine's Server-Timing header (literal, as it leaves the wire) becomes
// per-phase nearest-rank percentiles over the searches kept.
const nullMap = (entries) => Object.assign(Object.create(null), entries);

test("phases read the engine's Server-Timing and keep only the last searches", () => {
  const parsed = parseServerTiming("routing;dur=1.5, plugin;desc=x;dur=3, encode;dur=oops, cache, index;dur=-1");
  assert.equal(Object.getPrototypeOf(parsed), null);
  assert.deepEqual(parsed, nullMap({ routing: 1.5, plugin: 3 }));
  const window = createPhaseWindow(20);
  window.record("routing;dur=999");
  for (let i = 1; i <= 20; i++) window.record(`routing;dur=${i}, hydrate;dur=${i * 2}`);
  window.record(null);
  assert.deepEqual(window.summary(), {
    searches: 20,
    phases: [
      { phase: "routing", p50_ms: 10, p95_ms: 19 },
      { phase: "hydrate", p50_ms: 20, p95_ms: 38 },
    ],
  });
  assert.deepEqual(createPhaseWindow().summary(), { searches: 0, phases: [] });
});

test("parseServerTiming honors W3C quoted strings, case-insensitive dur, blank dur, and prototype-safe keys", () => {
  const parsed = parseServerTiming(
    [
      'blank;dur=',
      'spaces;dur="   "',
      'upper;DUR=2.5',
      'quoted;dur="3.25"',
      'zero;dur=0',
      'desc;desc="a, fake;dur=99; \\"still,inside\\";dur=88";dur=4.5',
      '__proto__;dur=1',
      'constructor;dur=2',
    ].join(", "),
  );
  assert.equal(Object.getPrototypeOf(parsed), null);
  assert.deepEqual(
    parsed,
    nullMap({
      upper: 2.5,
      quoted: 3.25,
      zero: 0,
      desc: 4.5,
      ["__proto__"]: 1,
      constructor: 2,
    }),
  );
  assert.equal(Object.prototype.dur, undefined);
  assert.equal(parsed.blank, undefined);
  assert.equal(parsed.spaces, undefined);
  assert.equal(parsed.fake, undefined);

  // Null-prototype metrics with constructor/__proto__ names summarize cleanly.
  const window = createPhaseWindow(5);
  window.record('__proto__;dur=1, constructor;dur=2');
  assert.deepEqual(window.summary(), {
    searches: 1,
    phases: [
      { phase: "__proto__", p50_ms: 1, p95_ms: 1 },
      { phase: "constructor", p50_ms: 2, p95_ms: 2 },
    ],
  });
});

test("the ring keeps exactly the last searches and drops phases once their search rolls over", () => {
  const window = createPhaseWindow(2);
  window.record("routing;dur=1, hydrate;dur=10");
  window.record("routing;dur=2");
  assert.deepEqual(window.summary(), {
    searches: 2,
    phases: [
      { phase: "routing", p50_ms: 1, p95_ms: 2 },
      { phase: "hydrate", p50_ms: 10, p95_ms: 10 },
    ],
  });
  // The third search overwrites the oldest slot, so hydrate leaves the window.
  window.record("encode;dur=3");
  assert.deepEqual(window.summary(), {
    searches: 2,
    phases: [
      { phase: "routing", p50_ms: 2, p95_ms: 2 },
      { phase: "encode", p50_ms: 3, p95_ms: 3 },
    ],
  });
  window.record("encode;dur=4");
  assert.deepEqual(window.summary(), {
    searches: 2,
    phases: [{ phase: "encode", p50_ms: 3, p95_ms: 4 }],
  });
});

test("summary caches until record invalidates it and returns a copy callers may mutate", () => {
  const window = createPhaseWindow(4);
  window.record("routing;dur=10");
  const first = window.summary();
  assert.deepEqual(first, {
    searches: 1,
    phases: [{ phase: "routing", p50_ms: 10, p95_ms: 10 }],
  });
  assert.deepEqual(window.summary(), first);
  // Mutating a returned snapshot must not reach the cached one.
  first.searches = 99;
  first.phases[0].p50_ms = 99;
  assert.deepEqual(window.summary(), {
    searches: 1,
    phases: [{ phase: "routing", p50_ms: 10, p95_ms: 10 }],
  });
  // A new search invalidates the cache and widens the percentiles.
  window.record("routing;dur=30");
  assert.deepEqual(window.summary(), {
    searches: 2,
    phases: [{ phase: "routing", p50_ms: 10, p95_ms: 30 }],
  });
});

test("quoted and quote-free Server-Timing headers parse to the same phases", () => {
  const cases = [
    [
      "routing;dur=1.5, encode;dur=4",
      'routing;dur="1.5", encode;dur="4"',
      nullMap({ routing: 1.5, encode: 4 }),
    ],
    [
      "plugin;desc=x;dur=3",
      'plugin;desc="a, fake;dur=99";dur="3"',
      nullMap({ plugin: 3 }),
    ],
    [
      "escape;desc=x;dur=7",
      'escape;desc="a; \\"still,inside\\"";dur="7"',
      nullMap({ escape: 7 }),
    ],
    ["blank;dur=", 'blank;dur="   "', nullMap({})],
  ];
  for (const [plain, quoted, expected] of cases) {
    const fromPlain = parseServerTiming(plain);
    const fromQuoted = parseServerTiming(quoted);
    assert.equal(Object.getPrototypeOf(fromPlain), null);
    assert.equal(Object.getPrototypeOf(fromQuoted), null);
    assert.deepEqual(fromPlain, expected);
    assert.deepEqual(fromQuoted, expected);
  }
});
