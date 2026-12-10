import assert from "node:assert/strict";
import test from "node:test";
import { evaluateSearchLatency, facetFailures } from "../scripts/demo-canary-evaluation.mjs";

test("live canary gates snapshot markers and cold and warm search p95", () => {
  const snapshot = { as_of: "2026-01-01T12:00:00Z" };
  const atBudget = [39, 300, 42, 40, 41];
  const fast = [22, 38, 23, 24, 20];

  assert.deepEqual(facetFailures(snapshot), []);
  assert.match(facetFailures({})[0], /missing a valid as_of/);
  assert.match(facetFailures({ as_of: "unknown" })[0], /missing a valid as_of/);
  assert.match(facetFailures({ ...snapshot, approximate: true })[0], /approximate=true/);

  const passing = evaluateSearchLatency({ cold: atBudget, warm: fast });
  assert.deepEqual(passing.failures, []);
  assert.match(passing.measurements[0], /cold p95: 300\.00 ms \(5 requests\)/);
  assert.match(passing.measurements[1], /warm p95: 38\.00 ms \(5 requests\)/);

  const slow = [40, 300.01, 37, 41, 45];
  const failing = evaluateSearchLatency({ cold: slow, warm: slow });
  assert.equal(failing.failures.length, 2);
  assert.match(failing.failures[0], /cold p95: 300\.01 ms .*Budget exceeded/);
  assert.match(failing.failures[1], /warm p95: 300\.01 ms .*Budget exceeded/);
});
