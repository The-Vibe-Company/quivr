import assert from "node:assert/strict";
import test from "node:test";
import { evaluateFacetSnapshot, evaluateSearchLatency } from "../scripts/demo-canary-evaluation.mjs";

test("live canary requires a fresh snapshot and gates cold and warm search on core time", () => {
  const now = Date.parse("2026-01-08T12:00:00Z");
  const snapshot = evaluateFacetSnapshot({ as_of: "2026-01-01T12:00:00Z", approximate: true }, now);
  assert.deepEqual(snapshot.failures, []);
  assert.match(snapshot.measurements.join("\n"), /approximate=true\.[\s\S]*snapshot age: 7\.00 days/);
  assert.match(evaluateFacetSnapshot({ approximate: true }, now).failures[0], /missing a valid as_of/);
  assert.match(evaluateFacetSnapshot({ as_of: "2026-01-08" }, now).failures[0], /missing a valid as_of/);
  assert.match(evaluateFacetSnapshot({ as_of: "2026-02-30T12:00:00Z" }, now).failures[0], /missing a valid as_of/);
  const stale = evaluateFacetSnapshot({ as_of: "2025-12-31T12:00:00Z" }, now);
  assert.match(stale.failures[0], /older than 7 days/);

  const samples = (coreTimes, clientMs) => coreTimes.map((core) => ({
    clientMs,
    serverTiming: `routing;dur=3, core;dur=${core};desc="1 call"`,
  }));
  const atBudget = samples([40, 300, 42, 40, 41], 450);
  const cached = Array.from({ length: 5 }, () => ({
    clientMs: 410,
    serverTiming: 'core;dur=0.0;desc="0 calls"',
  }));
  const passing = evaluateSearchLatency({ cold: atBudget, warm: cached });
  assert.deepEqual(passing.failures, []);
  assert.match(passing.measurements.join("\n"), /cold client p95: 450\.00 ms/);
  assert.match(passing.measurements.join("\n"), /cold server p95 \(core\): 300\.00 ms/);
  assert.match(passing.measurements.join("\n"), /warm server p95 \(core\): 0\.00 ms/);

  const slow = samples([40, 300.1, 37, 41, 45], 500);
  const failing = evaluateSearchLatency({
    cold: slow,
    warm: [...cached.slice(2), { clientMs: 80, serverTiming: null }, { clientMs: 80, serverTiming: "core;dur=oops" }],
  });
  assert.equal(failing.failures.length, 3);
  assert.match(failing.failures[0], /cold server p95 \(core\): 300\.10 ms .*Budget exceeded/);
  assert.match(failing.failures[1], /warm sample 4: missing Server-Timing header/);
  assert.match(failing.failures[2], /warm sample 5: Server-Timing is missing a valid core;dur=/);
  assert.ok(failing.measurements.some((line) => line.includes("warm client p95")));
  assert.ok(failing.measurements.every((line) => !line.includes("warm server p95")));
});
