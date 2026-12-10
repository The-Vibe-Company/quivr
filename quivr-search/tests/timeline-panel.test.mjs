// The timeline's derived Gantt data: each step time is parsed once, the axis
// ticks and pipeline order are cheap, and the 1 Hz clock only re-renders a
// panel whose row still runs or whose document still waits to be searchable.
import assert from "node:assert/strict";
import test from "node:test";
import { register } from "node:module";

// Node strips types from .ts but not JSX. Transform .tsx with the same Oxc
// transform Vite's rolldown build uses, and try the .ts(x) extension that
// Vite resolves without one.
const transform = import.meta.resolve("rolldown/utils");
const loader = `
import { transformSync } from ${JSON.stringify(transform)};
import { readFileSync } from "node:fs";
export async function resolve(specifier, context, nextResolve) {
  if (specifier.startsWith(".") && !/\\.[cm]?[jt]sx?$/.test(specifier)) {
    for (const extension of [".ts", ".tsx"]) {
      try { return await nextResolve(specifier + extension, context); } catch {}
    }
  }
  return nextResolve(specifier, context);
}
export async function load(url, context, nextLoad) {
  if (url.endsWith(".tsx")) {
    const result = transformSync(new URL(url).pathname, readFileSync(new URL(url), "utf8"), {
      jsx: { runtime: "automatic" },
      lang: "tsx",
    });
    if (result.errors?.length) throw new Error(result.errors.map((error) => error.message).join("\\n"));
    return { format: "module", source: result.code, shortCircuit: true };
  }
  return nextLoad(url, context);
}`;
register("data:text/javascript," + encodeURIComponent(loader));

const {
  completedBars,
  contentLive,
  contentPropsEqual,
  panelPropsEqual,
  parseTimeline,
  pendingBars,
  revisionKey,
  rowLive,
  sortBars,
  ticks,
} = await import("../src/components/admin/TimelinePanel.tsx");

const T0 = Date.parse("2026-05-02T09:41:00.000Z");
const iso = (ms) => new Date(ms).toISOString();
const step = (name, offset, extra = {}) => ({
  step: name,
  at: iso(T0 + offset),
  ...extra,
});
const baseSteps = () => [
  step("accepted", 0),
  step("materialized", 120),
  step("segmented", 500),
  step("retrieval_ready", 2500, {
    since: "segmented",
    duration_ms: 2000,
    plugin_id: "core-ingest",
    plugin_version: "0.2.0",
  }),
];
const document = (over = {}) => ({
  version_id: "version-1",
  record_id: "record-1",
  corpus_id: "corpus",
  source_namespace: "hand",
  record_key: "record-1",
  state: "retrieval_ready",
  is_current: true,
  replaced: false,
  evaluation: "applicable",
  steps: {
    accepted_at: iso(T0),
    materialized_at: iso(T0 + 120),
    segmented_at: iso(T0 + 500),
    retrieval_ready_at: iso(T0 + 2500),
  },
  ...over,
});
const row = (over = {}) => ({ ...document(), flow: [], ...over });
const timeline = (over = {}) => ({
  document: document(over.document),
  steps: over.steps ?? baseSteps(),
});

test("parsing a timeline reads each step time once and anchors on acceptance", () => {
  const steps = baseSteps();
  const parse = Date.parse;
  let reads = 0;
  Date.parse = (value) => {
    reads += 1;
    return parse(value);
  };
  try {
    const parsed = parseTimeline(steps);
    assert.equal(reads, steps.length, "no step is parsed twice for the origin");
    assert.equal(parsed.origin, T0);
    assert.equal(parsed.time.segmented, T0 + 500);
    assert.equal(parsed.time.retrieval_ready, T0 + 2500);
  } finally {
    Date.parse = parse;
  }
});

test("an accepted time anchors the axis, else the earliest step does", () => {
  const withoutAccepted = [step("materialized", 300), step("segmented", 800)];
  assert.equal(parseTimeline(withoutAccepted).origin, T0 + 300);
  const withAccepted = [step("materialized", 300), step("accepted", 100)];
  assert.equal(parseTimeline(withAccepted).origin, T0 + 100);
});

test("round ticks cover the span at roughly three marks", () => {
  assert.deepEqual(ticks(3000), [0, 1000, 2000, 3000]);
  assert.deepEqual(ticks(1000), [0, 500, 1000]);
  assert.deepEqual(ticks(1), [0, 1]);
});

test("the revision key ignores the flow but follows step and replacement changes", () => {
  const first = row({
    state: "received",
    steps: { accepted_at: iso(T0) },
    flow: [{ key: "cut", state: "run", limit: null }],
  });
  const same = row({
    state: "received",
    steps: { accepted_at: iso(T0) },
    flow: [{ key: "cut", state: "done", limit: null }],
  });
  assert.equal(revisionKey(first), revisionKey(same));

  const ready = row({
    state: "received",
    steps: { accepted_at: iso(T0), retrieval_ready_at: iso(T0 + 2500) },
  });
  assert.notEqual(revisionKey(first), revisionKey(ready));
  assert.notEqual(revisionKey(first), revisionKey({ ...first, replaced: true }));
});

test("bars sort in pipeline order, unknown keys last, without mutating input", () => {
  const bars = [
    { key: "alerts", label: "Alertes", state: "todo" },
    { key: "unknown", label: "?", state: "todo" },
    { key: "received", label: "Reçu", state: "done" },
    { key: "materialized", label: "Arrivée", state: "mark" },
  ];
  assert.deepEqual(
    sortBars(bars).map((bar) => bar.key),
    ["materialized", "received", "alerts", "unknown"],
  );
  assert.equal(bars[0].key, "alerts", "the caller's array keeps its order");
});

test("completed bars reuse parsed times and keep slow cells and plugin names", () => {
  const flow = row({
    flow: [{ key: "searchable", state: "slow", limit: 1000 }],
  });
  const sheet = timeline();
  const parsed = parseTimeline(sheet.steps);

  const parse = Date.parse;
  Date.parse = () => {
    throw new Error("completed steps must not be parsed again");
  };
  try {
    const bars = completedBars(sheet, flow, parsed.time);
    const searchable = bars.find((bar) => bar.key === "retrieval_ready");
    assert.equal(searchable.state, "slow");
    assert.equal(searchable.from, parsed.time.segmented);
    assert.equal(searchable.to, parsed.time.retrieval_ready);
    assert.equal(searchable.plugin, "core-ingest 0.2.0");
  } finally {
    Date.parse = parse;
  }
});

test("a running bar grows with the 1 Hz clock", () => {
  const waiting = document({
    state: "received",
    steps: { accepted_at: iso(T0), materialized_at: iso(T0 + 120) },
  });
  const flowing = row({
    ...waiting,
    flow: [
      {
        key: "cut",
        state: "run",
        since: iso(T0 + 500),
        limit: 1000,
      },
      { key: "searchable", state: "todo", limit: 1000 },
    ],
  });
  const sheet = {
    document: waiting,
    steps: [step("accepted", 0), step("materialized", 120)],
  };
  const { time } = parseTimeline(sheet.steps);

  const early = pendingBars(sheet, flowing, time, T0 + 1500).find(
    (bar) => bar.key === "cut",
  );
  const later = pendingBars(sheet, flowing, time, T0 + 2500).find(
    (bar) => bar.key === "cut",
  );
  assert.equal(early.state, "run");
  assert.equal(early.to, T0 + 1500);
  assert.equal(early.ms, 1000);
  assert.equal(later.to, T0 + 2500);
  assert.equal(later.ms, 2000);
  assert.equal(
    pendingBars(sheet, flowing, time, T0 + 2500).find(
      (bar) => bar.key === "searchable",
    ).state,
    "todo",
  );
});

test("a row stays live while a step runs or the document waits to be searchable", () => {
  const ready = row({ flow: [{ key: "cut", state: "done", limit: null }] });
  assert.equal(rowLive(ready), false);

  const running = row({ flow: [{ key: "cut", state: "run", limit: null }] });
  assert.equal(rowLive(running), true);

  const waiting = row({
    state: "received",
    steps: { accepted_at: iso(T0) },
  });
  assert.equal(rowLive(waiting), true);

  const stopped = row({
    state: "quarantined",
    steps: { accepted_at: iso(T0) },
  });
  assert.equal(rowLive(stopped), false);
});

test("the panel skips now changes only when its row has nothing moving", () => {
  const props = {
    version: "version-1",
    row: row({ flow: [{ key: "cut", state: "done", limit: null }] }),
    titles: new Map(),
    now: T0,
    onClose: () => {},
    onOpen: () => {},
    onUnauthorized: () => {},
  };
  assert.equal(panelPropsEqual(props, { ...props, now: T0 + 1000 }), true);

  const running = {
    ...props,
    row: row({ flow: [{ key: "cut", state: "run", limit: null }] }),
  };
  assert.equal(panelPropsEqual(running, { ...running, now: T0 + 1000 }), false);

  const waiting = {
    ...props,
    row: row({ state: "received", steps: { accepted_at: iso(T0) } }),
  };
  assert.equal(panelPropsEqual(waiting, { ...waiting, now: T0 + 1000 }), false);
});

test("content skips now changes only when neither the row nor the document moves", () => {
  const heading = { current: null };
  const props = {
    timeline: timeline(),
    row: row({ flow: [{ key: "cut", state: "done", limit: null }] }),
    titles: new Map(),
    now: T0 + 3000,
    heading,
    onOpen: () => {},
  };
  assert.equal(contentLive(props.timeline, props.row), false);
  assert.equal(
    contentPropsEqual(props, { ...props, now: T0 + 4000 }),
    true,
  );

  const running = {
    ...props,
    row: row({ flow: [{ key: "cut", state: "run", limit: null }] }),
  };
  assert.equal(contentLive(running.timeline, running.row), true);
  assert.equal(
    contentPropsEqual(running, { ...running, now: T0 + 4000 }),
    false,
  );

  const waiting = {
    ...props,
    timeline: timeline({
      document: {
        state: "received",
        steps: { accepted_at: iso(T0) },
      },
    }),
  };
  assert.equal(contentLive(waiting.timeline, waiting.row), true);
  assert.equal(
    contentPropsEqual(waiting, { ...waiting, now: T0 + 4000 }),
    false,
  );
});
