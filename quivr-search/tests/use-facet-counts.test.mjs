import assert from "node:assert/strict";
import test from "node:test";
import { FacetCountsEngine, scopeOf } from "../src/components/explorer/useFacetCounts.ts";

const scope = (field, corpora = ["demo"]) => scopeOf(corpora, field, [], undefined, undefined);

const answer = (fields, value) => ({
  fields: fields.map((field) => ({ field, type: "string", values: [{ value, count: 1 }] })),
});

const flush = async () => {
  for (let i = 0; i < 8; i++) await Promise.resolve();
};

test("paused keeps cached values and queues uncached reads for resume", async () => {
  const calls = [];
  let releaseResume;
  const resume = new Promise((resolve) => { releaseResume = resolve; });
  const engine = new FacetCountsEngine({
    now: () => 1000,
    read: async (_corpora, _predicates, _window, options) => {
      const fields = options.fields || [options.field];
      calls.push(fields);
      if (calls.length === 1) return answer(fields, "cached");
      await resume;
      return answer(fields, "resumed");
    },
  });
  const language = scope("metadata.language");
  const subjects = scope("metadata.subjects");

  engine.setScopes([language], { enabled: true, paused: false, corporaKey: "demo" });
  await flush();
  assert.deepEqual(calls, [["metadata.language"]]);
  assert.equal(engine.countsFor([language]).get("metadata.language")?.fields[0].values[0].value, "cached");

  // A long settle window must not hold up resume, but must hold new work now.
  engine.setSettleMs(60_000);
  engine.setScopes([language, subjects], { enabled: true, paused: true, corporaKey: "demo" });
  const paused = engine.countsFor([language, subjects]);
  assert.equal(paused.get("metadata.language")?.current, true);
  assert.equal(paused.get("metadata.language")?.fields[0].values[0].value, "cached");
  assert.equal(paused.get("metadata.subjects"), undefined);
  assert.equal(engine.settleTimer, undefined);
  await flush();
  assert.deepEqual(calls, [["metadata.language"]]);

  // Resume drains the queued scope at once, without waiting for the settle timer.
  engine.setScopes([language, subjects], { enabled: true, paused: false, corporaKey: "demo" });
  await flush();
  assert.deepEqual(calls, [["metadata.language"], ["metadata.subjects"]]);
  releaseResume();
  await flush();
  assert.equal(engine.countsFor([language, subjects]).get("metadata.subjects")?.current, true);
  assert.equal(engine.countsFor([language, subjects]).get("metadata.subjects")?.fields[0].values[0].value, "resumed");

  engine.dispose();
});

test("the settle window coalesces rapid scope changes and pause cancels it", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"], now: 0 });
  const calls = [];
  const engine = new FacetCountsEngine({
    settleMs: 200,
    read: async (_corpora, _predicates, _window, options) => {
      const fields = options.fields || [options.field];
      calls.push(fields);
      return answer(fields, "settled");
    },
  });
  const language = scope("metadata.language");
  const subjects = scope("metadata.subjects");

  engine.setScopes([language], { enabled: true, paused: false, corporaKey: "demo" });
  assert.deepEqual(calls, []);
  t.mock.timers.tick(100);
  engine.setScopes([subjects], { enabled: true, paused: false, corporaKey: "demo" });
  t.mock.timers.tick(100);
  assert.deepEqual(calls, []);
  t.mock.timers.tick(100);
  await flush();
  assert.deepEqual(calls, [["metadata.subjects"]]);
  engine.dispose();

  const pausedCalls = [];
  const paused = new FacetCountsEngine({
    settleMs: 200,
    read: async (_corpora, _predicates, _window, options) => {
      const fields = options.fields || [options.field];
      pausedCalls.push(fields);
      return answer(fields, "late");
    },
  });
  paused.setScopes([language], { enabled: true, paused: false, corporaKey: "demo" });
  paused.setScopes([language], { enabled: true, paused: true, corporaKey: "demo" });
  assert.equal(paused.settleTimer, undefined);
  t.mock.timers.tick(1000);
  await flush();
  assert.deepEqual(pausedCalls, []);
  paused.dispose();
});

test("leaving the view clears the settle timer and aborts in-flight reads without leaks", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"], now: 0 });
  const signals = [];
  const engine = new FacetCountsEngine({
    settleMs: 50,
    read: (_corpora, _predicates, _window, _options, signal) => {
      signals.push(signal);
      return new Promise((_resolve, reject) => {
        signal.addEventListener("abort", () => reject(signal.reason), { once: true });
      });
    },
  });
  const language = scope("metadata.language");

  engine.setScopes([language], { enabled: true, paused: false, corporaKey: "demo" });
  assert.equal(signals.length, 0);
  t.mock.timers.tick(50);
  await flush();
  assert.equal(signals.length, 1);
  assert.equal(signals[0].aborted, false);

  engine.stop();
  await flush();
  assert.equal(signals[0].aborted, true);
  assert.equal(engine.settleTimer, undefined);
  assert.equal(engine.running.size, 0);
  assert.equal(engine.inflight.size, 0);
  assert.equal(engine.queue.length, 0);

  t.mock.timers.tick(1000);
  await flush();
  assert.equal(signals.length, 1);

  // A StrictMode remount starts the same view again after its cleanup.
  engine.setScopes([language], { enabled: true, paused: false, corporaKey: "demo" });
  t.mock.timers.tick(50);
  await flush();
  assert.equal(signals.length, 2);
  assert.equal(signals[1].aborted, false);

  engine.dispose();
  await flush();
  assert.equal(signals[1].aborted, true);
  assert.equal(engine.cache.size, 0);
  assert.equal(engine.shown.size, 0);
});
