// The alert preview keeps a bounded cache of successful engine answers, reads
// only the feed rows it caught, and keeps the exact per-day rate over the
// articles the engine judged. These tests pin those cheap-path rules without
// rendering the component.
import assert from "node:assert/strict";
import test from "node:test";
import { register } from "node:module";

// Node strips types from .ts but not JSX; source components import their
// siblings without extensions, as Vite resolves them. Transform .tsx with the
// same Oxc transform Vite's rolldown build uses, and try the .ts(x) extension.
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
  createPreviewCache,
  previewFromCache,
  matchedFeedItems,
  previewRatePerDay,
  PREVIEW_CACHE_MAX,
  PREVIEW_CACHE_TTL_MS,
} = await import("../src/components/alerts/AlertPreview.tsx");

const preview = (matched, evaluated = 10) => ({
  evaluated,
  matched,
  complete: true,
  items: [],
});

test("the preview cache is bounded and evicts the least recently read expression", () => {
  let now = 0;
  const cache = createPreviewCache({ now: () => now });
  assert.equal(PREVIEW_CACHE_MAX, 16);
  assert.equal(PREVIEW_CACHE_TTL_MS, 30_000);
  for (let i = 0; i < PREVIEW_CACHE_MAX; i += 1) cache.set(`e${i}`, preview(i));
  cache.get("e0");
  cache.set("overflow", preview(99));

  assert.equal(cache.size, PREVIEW_CACHE_MAX);
  assert.equal(cache.get("e0")?.matched, 0);
  assert.equal(cache.get("e1"), undefined);
  assert.equal(cache.get("overflow")?.matched, 99);
});

test("a cached preview expires after its TTL", () => {
  let now = 1000;
  const cache = createPreviewCache({ now: () => now });
  cache.set("hours", preview(1));
  now += PREVIEW_CACHE_TTL_MS;
  assert.equal(cache.get("hours"), undefined);
  assert.equal(cache.size, 0);
});

test("a fresh preview is reused, while an error or an abort is never cached", async () => {
  const cache = createPreviewCache({ now: () => 0 });
  const expression = { kind: "keywords", match: { term: "orage" } };
  let calls = 0;
  const succeeds = async () => ({ ...preview(2), calls: ++calls });

  const first = await previewFromCache(expression, undefined, { cache, fetch: succeeds });
  const second = await previewFromCache(expression, undefined, { cache, fetch: succeeds });
  assert.equal(first.cached, false);
  assert.equal(second.cached, true);
  assert.equal(calls, 1);
  assert.equal(second.preview.calls, 1);

  const failing = async () => {
    throw new Error("engine down");
  };
  await assert.rejects(
    previewFromCache({ kind: "keywords", match: { term: "grève" } }, undefined, {
      cache,
      fetch: failing,
    }),
    /engine down/,
  );
  assert.equal(cache.size, 1);

  const controller = new AbortController();
  const aborts = async () => {
    controller.abort();
    return preview(1);
  };
  await previewFromCache({ kind: "keywords", match: { term: "port" } }, controller.signal, {
    cache,
    fetch: aborts,
  });
  assert.equal(cache.size, 1);
});

test("the preview reads only the feed rows it caught, not the whole feed", () => {
  const feed = Array.from({ length: 1000 }, (_, i) => ({
    record_id: `r${i}`,
    version_id: `v${i}`,
  }));
  let reads = 0;
  const guarded = feed.map((item) =>
    new Proxy(item, {
      get(target, key) {
        if (key === "record_id") reads += 1;
        return target[key];
      },
    }),
  );

  const byRecord = matchedFeedItems(guarded, [{ record_id: "r990" }, { record_id: "r3" }]);
  assert.equal(byRecord.get("r990"), guarded[990]);
  assert.equal(byRecord.get("r3"), guarded[3]);
  assert.equal(byRecord.size, 2);
  assert.equal(reads, 991);
});

test("the per-day rate keeps the exact span of the newest judged articles", () => {
  const now = Date.parse("2026-10-04T15:00:00Z");
  const at = (hours, field = "published_at") => ({
    record_id: `r${hours}`,
    version_id: `v${hours}`,
    [field]: new Date(now - hours * 3600000).toISOString(),
  });
  // Deliberately unsorted: the judged articles reach back one, two or three
  // hours from now, so the rate is matched divided by that span in days.
  const feed = [at(10), at(3, "received_at"), at(1), at(2)];

  assert.equal(previewRatePerDay(feed, 1, 3, now), 72);
  assert.equal(previewRatePerDay(feed, 2, 3, now), 36);
  assert.equal(previewRatePerDay(feed, 3, 3, now), 24);
  assert.equal(previewRatePerDay(feed, 0, 3, now), null);
  assert.equal(previewRatePerDay(feed, 3, 0, now), null);

  // A span shorter than an hour uses the one-hour floor of the denominator.
  assert.equal(previewRatePerDay([at(0.5)], 1, 2, now), 48);
});
