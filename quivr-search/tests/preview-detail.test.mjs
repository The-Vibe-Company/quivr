import assert from "node:assert/strict";
import test from "node:test";
import { register } from "node:module";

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

const { PREVIEW_DETAIL_DELAY_MS, schedulePreviewDetail } = await import(
  "../src/components/explorer/Preview.tsx"
);

test("an inline item delays its detail read and a cancelled timer never starts it", () => {
  assert.equal(PREVIEW_DETAIL_DELAY_MS, 150);
  const events = [];
  let scheduled;
  let cancelled = false;
  const cancel = schedulePreviewDetail(() => events.push("start"), {
    hasItem: true,
    cached: false,
    schedule: (run, delay) => {
      scheduled = { run, delay };
      return () => { cancelled = true; };
    },
  });
  assert.deepEqual(events, [], "nothing starts before the delay elapses");
  assert.equal(scheduled.delay, 150);
  cancel();
  assert.equal(cancelled, true);
  scheduled.run();
  assert.deepEqual(events, [], "a cancelled timer cannot start the read");
});

test("a cached detail or an absent inline item starts immediately without a timer", () => {
  let started = 0;
  let scheduled = 0;
  const start = () => { started += 1; };
  const schedule = () => {
    scheduled += 1;
    return () => {};
  };

  const cancelCached = schedulePreviewDetail(start, { hasItem: true, cached: true, schedule });
  assert.equal(started, 1);
  assert.equal(scheduled, 0);
  cancelCached();

  const cancelNoItem = schedulePreviewDetail(start, { hasItem: false, cached: false, schedule });
  assert.equal(started, 2);
  assert.equal(scheduled, 0);
  cancelNoItem();
});

test("an uncancelled timer starts the detail read once", () => {
  let run;
  let delay;
  let started = 0;
  const cancel = schedulePreviewDetail(() => { started += 1; }, {
    hasItem: true,
    cached: false,
    schedule: (next, ms) => {
      run = next;
      delay = ms;
      return () => {};
    },
  });
  assert.equal(started, 0);
  assert.equal(delay, 150);
  run();
  assert.equal(started, 1);
  cancel();
});
