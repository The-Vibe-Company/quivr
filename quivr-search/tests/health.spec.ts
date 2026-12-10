import { test, expect } from "@playwright/test";
import {
  bottleneck,
  mergePoints,
  pluginRows,
  stepRows,
  type Waiting,
} from "../src/lib/health";
import type {
  PluginCallStats,
  StatsPoint,
  StepStats,
} from "../src/lib/adminStats";

// The owner of the Admin tab's judgements (THE-797): when a step is slow
// against its own usual time, which step the sentence names, and when a
// plugin is healthy, degraded, down or idle. The sections only render these.

const TO = Date.parse("2026-09-30T12:00:00Z");
const MIN = 60000;
/** One point per minute of the last hour; `at(minutesAgo)` shapes it. */
const minutes = (at: (ago: number) => Partial<StatsPoint> | null) => {
  const points: StatsPoint[] = [];
  for (let ago = 59; ago >= 0; ago--) {
    const p = at(ago);
    if (p)
      points.push({
        start: new Date(TO - (ago + 1) * MIN).toISOString(),
        count: 1,
        errors: 0,
        p50_ms: 0,
        p95_ms: 0,
        ...p,
      });
  }
  return points;
};
const list = <T>(items: T[]) => ({
  window: "1h" as const,
  resolution_seconds: 60,
  from: new Date(TO - 60 * MIN).toISOString(),
  to: new Date(TO).toISOString(),
  items,
});
const step = (name: string, points: StatsPoint[]): StepStats => {
  const count = points.reduce((n, p) => n + p.count, 0);
  return {
    step: name,
    summary: {
      count,
      errors: 0,
      p50_ms: points[0]?.p50_ms,
      p95_ms: points[0]?.p95_ms,
    },
    points,
  };
};
const call = (points: StatsPoint[]): PluginCallStats => ({
  plugin_id: "p",
  plugin_version: "1",
  operation: "segment_and_embed",
  summary: {
    count: points.reduce((n, p) => n + p.count, 0),
    errors: points.reduce((n, p) => n + p.errors, 0),
  },
  points,
});
// The vectors step at `usual` ms for 50 minutes, then `recent` ms.
const vectors = (usual: number, recent: number, recentCount = 1) =>
  step(
    "enriched",
    minutes((ago) =>
      ago < 10 ? { p95_ms: recent, count: recentCount } : { p95_ms: usual },
    ),
  );
const judge = (
  s: StepStats,
  waiting: Partial<Record<string, Waiting>> = {},
) => {
  const rows = stepRows(list([s]), null, waiting);
  return {
    row: rows.find((r) => r.key === "vectors")!,
    verdict: bottleneck(rows, "1h", TO),
  };
};

test("une étape est ralentie à deux fois son p95 habituel, au-dessus de son plancher", () => {
  const cases: [string, StepStats, boolean][] = [
    ["twice its usual", vectors(1500, 3000), true],
    ["just under twice", vectors(1500, 2900), false],
    ["twice, under the 1 s floor", vectors(300, 900), false],
    [
      "too few recent calls",
      step(
        "enriched",
        minutes((ago) =>
          ago < 2 ? { p95_ms: 9000 } : ago < 10 ? null : { p95_ms: 1500 },
        ),
      ),
      false,
    ],
    [
      "too little history",
      step(
        "enriched",
        minutes((ago) => (ago < 15 ? { p95_ms: 9000 } : null)),
      ),
      false,
    ],
  ];
  for (const [name, s, slow] of cases)
    expect(judge(s).row.slow, name).toBe(slow);
});

test("la phrase nomme l’étape ralentie, sinon une file qui dure, sinon la plus longue", () => {
  const slow = judge(vectors(1500, 4500), { vectors: { count: 3 } }).verdict;
  expect(slow).toEqual({
    tone: "warn",
    step: "vectors",
    text: "L’étape « Vecteurs » ralentit tout : 4,5 s au p95 ces 10 dernières minutes, contre 1,5 s d’habitude. 3 documents attendent à cette étape.",
  });
  // A queue whose oldest document waits longer than twice the usual p95.
  const since = new Date(TO - 5 * MIN).toISOString();
  const queued = judge(vectors(1500, 1500), {
    vectors: { count: 4, oldest_since: since },
  }).verdict;
  expect(queued.step).toBe("vectors");
  expect(queued.text).toBe(
    "Des documents s’accumulent à l’étape « Vecteurs » : 4 documents en attente, le plus ancien depuis 5 min.",
  );
  expect(
    judge(vectors(1500, 1500), { vectors: { count: 1, oldest_since: since } })
      .verdict.text,
  ).toBe(
    "Un document attend à l’étape « Vecteurs » depuis 5\u00a0min, plus longtemps que d’habitude.",
  );
  // A document waiting under a minute is ordinary work, even for a step
  // that usually takes a second or has no measure yet (seen in CI: an
  // alert decision 16 s after the text became searchable).
  const fresh = new Date(TO - 30000).toISOString();
  expect(
    judge(vectors(1500, 1500), { vectors: { count: 4, oldest_since: fresh } })
      .verdict.tone,
  ).toBe("ok");
  expect(
    bottleneck(
      stepRows(list([vectors(1500, 1500)]), null, {
        alerts: { count: 1, oldest_since: fresh },
      }),
      "1h",
      TO,
    ).tone,
  ).toBe("ok");
  expect(judge(vectors(1500, 1500)).verdict.text).toBe(
    "Tout s’écoule normalement. L’étape la plus longue est « Vecteurs », 1,5 s au p95, comme d’habitude.",
  );
  expect(bottleneck(stepRows(list([]), null), "1h", TO).tone).toBe("quiet");
});

test("un plugin est en panne, dégradé, rétabli ou au repos selon ses dernières minutes", () => {
  // The hour of calls the Plugins section reads, for one plugin.
  const state = (at: (ago: number) => Partial<StatsPoint> | null) => {
    const hour = list([call(minutes(at))]);
    return pluginRows([], hour, hour)[0];
  };
  const cases: [
    string,
    (ago: number) => Partial<StatsPoint> | null,
    string,
    RegExp,
  ][] = [
    [
      "every call of the last minute fails",
      (ago) => ({ count: 10, errors: ago < 2 ? 10 : 0 }),
      "down",
      /20 appels sur 20 en échec/,
    ],
    [
      "the one call of a quiet minute fails",
      (ago) =>
        ago === 0 ? { count: 1, errors: 1 } : ago < 3 ? null : { count: 1 },
      "degraded",
      /1 appel sur 2 en échec/,
    ],
    [
      "one call in ten fails",
      (ago) => ({ count: 10, errors: ago === 0 ? 1 : 0 }),
      "degraded",
      /1 appel sur 20 en échec/,
    ],
    [
      "calls succeed again after failures",
      (ago) => ({ count: 10, errors: ago >= 2 && ago < 4 ? 10 : 0 }),
      "ok",
      /^Rétabli/,
    ],
    [
      "failures older than five minutes",
      (ago) => ({ count: 10, errors: ago > 6 ? 10 : 0 }),
      "ok",
      /^50 appels réussis/,
    ],
    [
      "no call for five minutes",
      (ago) => (ago < 5 ? null : { count: 10, errors: 10 }),
      "idle",
      /Aucun appel/,
    ],
  ];
  for (const [name, at, want, reason] of cases) {
    const got = state(at);
    expect(got.state, name).toBe(want);
    expect(got.reason, name).toMatch(reason);
  }
});

// The fused merge and plugin index are pure rules: one bucket grid, sparse
// points placed by time, and each plugin's rows grouped once instead of
// rescanning every series per plugin.
const span = (from: string, to: string, resolution_seconds = 60) => ({
  window: "1h" as const,
  resolution_seconds,
  from,
  to,
});
const pt = (
  start: string,
  count: number,
  errors: number,
  p50_ms: number,
  p95_ms: number,
): StatsPoint => ({ start, count, errors, p50_ms, p95_ms });
const zero = (start: string) => pt(start, 0, 0, 0, 0);

test("mergePoints fills one grid and count-weights sparse series together", () => {
  const window = span("2026-09-30T11:00:00Z", "2026-09-30T11:05:00Z");
  const series = [
    {
      points: [
        pt("2026-09-30T11:00:00Z", 2, 0, 10, 100),
        pt("2026-09-30T11:02:00Z", 1, 1, 30, 300),
      ],
    },
    {
      points: [
        pt("2026-09-30T11:00:00Z", 1, 2, 40, 400),
        pt("2026-09-30T11:04:00Z", 3, 1, 5, 50),
      ],
    },
  ];

  expect(mergePoints(window, series)).toEqual([
    pt("2026-09-30T11:00:00.000Z", 3, 2, 20, 200),
    zero("2026-09-30T11:01:00.000Z"),
    pt("2026-09-30T11:02:00.000Z", 1, 1, 30, 300),
    zero("2026-09-30T11:03:00.000Z"),
    pt("2026-09-30T11:04:00.000Z", 3, 1, 5, 50),
  ]);
  expect(mergePoints(window, [])).toEqual(
    ["11:00", "11:01", "11:02", "11:03", "11:04"].map((time) =>
      zero(`2026-09-30T${time}:00.000Z`),
    ),
  );
});

test("mergePoints ignores NaN, before-window and past-end timestamps", () => {
  const window = span("2026-09-30T11:00:00Z", "2026-09-30T11:04:00Z");
  const points = [
    pt("2026-09-30T11:00:00Z", 2, 1, 10, 100),
    pt("not a date", 100, 100, 1, 1),
    pt("2026-09-30T10:59:59Z", 100, 100, 1, 1),
    pt("2026-09-30T11:04:00Z", 100, 100, 1, 1),
    pt("2026-09-30T11:01:30Z", 1, 0, 20, 200),
  ];

  expect(mergePoints(window, [{ points }])).toEqual([
    pt("2026-09-30T11:00:00.000Z", 2, 1, 10, 100),
    pt("2026-09-30T11:01:00.000Z", 1, 0, 20, 200),
    zero("2026-09-30T11:02:00.000Z"),
    zero("2026-09-30T11:03:00.000Z"),
  ]);
  expect(
    mergePoints(span("not a date", "2026-09-30T11:04:00Z"), [{ points }]),
  ).toEqual([]);
});

test("pluginRows groups interleaved series once, active plugins first", () => {
  const window = span("2026-09-30T11:00:00Z", "2026-09-30T11:03:00Z");
  const call = (plugin_id: string, operation: string, points: StatsPoint[]) => ({
    plugin_id,
    plugin_version: "1",
    operation,
    summary: {
      count: points.reduce((n, p) => n + p.count, 0),
      errors: points.reduce((n, p) => n + p.errors, 0),
    },
    points,
  });
  const windowItems = [
    call("a", "op1", [pt("2026-09-30T11:00:00Z", 2, 1, 10, 100)]),
    call("b", "op2", [pt("2026-09-30T11:00:00Z", 1, 0, 20, 200)]),
    call("a", "op2", [pt("2026-09-30T11:01:00Z", 3, 0, 30, 300)]),
    call("b", "op1", [pt("2026-09-30T11:02:00Z", 4, 2, 40, 400)]),
  ];
  const rows = pluginRows(
    [
      { plugin_id: "a", version: "1", roles: ["ingestion"] },
      { plugin_id: "c", version: "2", roles: ["retrieval"] },
    ],
    { ...window, items: windowItems },
    null,
  );

  expect(rows.map((r) => r.plugin_id)).toEqual(["a", "c", "b"]);
  const a = rows[0];
  expect(a.count).toBe(5);
  expect(a.errors).toBe(1);
  expect(a.operations.map((o) => [o.operation, o.count])).toEqual([
    ["op2", 3],
    ["op1", 2],
  ]);
  expect(a.spark).toEqual([0.5, 0, null]);
  const b = rows[2];
  expect(b.count).toBe(5);
  expect(b.errors).toBe(2);
  expect(b.spark).toEqual([0, null, 0.5]);
  expect(rows[1].count).toBe(0);
  expect(rows[1].state).toBe("idle");
});
