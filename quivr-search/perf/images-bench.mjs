// Paired latency and upstream-call benchmark for the Images facade
// (OpenBoard #33726). It drives createImages() directly against a fake
// engine whose per-route latencies model the live demo's shape: a "Tous"
// gallery over one photo corpus, one text corpus and one archive too large
// for a metadata-filtered listing, then a 48-hit photo search whose hits
// carry captions only sometimes.
//
//   node perf/images-bench.mjs                         # the working tree
//   node perf/images-bench.mjs --module before=<path> --module after=<path>
//
// Modules given together run interleaved, sample by sample, so drift on the
// host affects both sides alike. Each module path must sit beside images.mjs
// because it imports its siblings relatively.
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";
import { createRecordReads } from "../record-reads.mjs";

const args = process.argv.slice(2);
const modules = [];
let samples = 15;
for (let i = 0; i < args.length; i++) {
  if (args[i] === "--module") {
    const [name, path] = args[++i].split("=");
    modules.push({ name, path: resolve(path) });
  } else if (args[i] === "--samples") samples = Number(args[++i]);
}
if (!modules.length)
  modules.push({ name: "current", path: resolve(import.meta.dirname, "../images.mjs") });

// Modelled engine latencies, in ms.
const LATENCY = {
  nativeList: 90, // /v0/records?modality=image over the passage index
  filteredList: 120, // /v0/records?metadata=... on a corpus within budget
  tooBroad: 400, // the read budget a too-broad metadata listing burns first
  plainList: 100, // unfiltered listing page
  lookupBase: 60, // POST /v0/records/lookup
  lookupPerItem: 2,
  version: 20, // GET one Version
  facets: 350, // POST /v0/facets image total
  search: 250, // POST /v0/search
};
const PHOTOS = "photos";
const WIRES = "wires";
const ARCHIVE = "archive";
const CORPORA = [PHOTOS, WIRES, ARCHIVE];
const FEED_LIMIT = 60;
const SEARCH_HITS = 48;

const sleep = (ms) => new Promise((done) => setTimeout(done, ms));
const photoIds = Array.from({ length: 120 }, (_, i) => `photo_${String(i).padStart(3, "0")}`);
const recordOf = (id) => ({
  record_id: id,
  source: { corpus_id: PHOTOS, namespace: "photo-pool" },
  withdrawn: false,
  current_version_id: `ver_${id}`,
});
const versionOf = (id, i) => ({
  record_id: id,
  version_id: `ver_${id}`,
  accepted_at: `2026-11-${String(1 + (i % 28)).padStart(2, "0")}T10:00:00Z`,
  manifest: {
    parts: [
      { key: "image", role: "image", content: { kind: "blob", blob_id: `blob_${id}`, media_type: "image/jpeg" } },
      { key: "title", role: "title", content: { kind: "text", text: `Photo ${id}` } },
      // Half the Versions carry a caption Part; a hit projects only some.
      ...(i % 2 === 0
        ? [{ key: "caption", role: "caption", content: { kind: "text", text: `Caption ${id}` } }]
        : []),
    ],
  },
  extensions: {
    "image-metadata.image": { schema_version: "1", data: { width: 1600, height: 1200, headline: `Photo ${id}` } },
  },
});
const versions = new Map(photoIds.map((id, i) => [`ver_${id}`, versionOf(id, i)]));

function engine({ native = true } = {}) {
  // Calls are counted when they complete, so a request is charged only with
  // the upstream work it waited for, not background work it set off.
  const counts = new Map();
  let inFlight = 0;
  const add = (key, n = 1) => counts.set(key, (counts.get(key) || 0) + n);
  const upstream = async (path, method = "GET", body) => {
    inFlight++;
    const keys = [];
    try {
      return await answer(path, method, body, (key, n = 1) => keys.push([key, n]));
    } finally {
      for (const [key, n] of keys) add(key, n);
      inFlight--;
    }
  };
  async function answer(path, method, body, count) {
    const url = new URL(path, "http://engine");
    if (url.pathname === "/v0/records" && method === "GET") {
      const ids = url.searchParams.get("corpus_ids").split(",");
      const page = { items: ids.includes(PHOTOS) ? photoIds.slice(0, FEED_LIMIT).map(recordOf) : [], next_page_cursor: ids.includes(PHOTOS) ? "c2" : undefined };
      if (url.searchParams.has("modality")) {
        count("list:native");
        await sleep(LATENCY.nativeList);
        if (!native) return { status: 422, data: { code: "invalid_query" } };
        return { status: 200, data: page };
      }
      if (url.searchParams.has("metadata")) {
        count("list:metadata");
        if (ids.includes(ARCHIVE)) {
          await sleep(LATENCY.tooBroad);
          return { status: 422, data: { code: "filter_too_broad" } };
        }
        await sleep(LATENCY.filteredList);
        return { status: 200, data: page };
      }
      count("list:plain");
      await sleep(LATENCY.plainList);
      return { status: 200, data: { items: [] } };
    }
    if (url.pathname === "/v0/records/lookup") {
      count("lookup");
      count("lookup:items", body.items.length);
      await sleep(LATENCY.lookupBase + LATENCY.lookupPerItem * body.items.length);
      return {
        status: 200,
        data: {
          items: body.items.map((entry, index) => ({
            index,
            record: recordOf(entry.record_id),
            ...(entry.version_id ? { version: versions.get(entry.version_id) } : {}),
          })),
        },
      };
    }
    if (url.pathname.startsWith("/v0/records/")) {
      count("version");
      await sleep(LATENCY.version);
      const vid = url.pathname.split("/")[5];
      return { status: 200, data: versions.get(vid) };
    }
    if (url.pathname === "/v0/facets") {
      count("facets");
      await sleep(LATENCY.facets);
      return { status: 200, data: { items: [{ buckets: [{ value: "photo", count: 4200 }] }] } };
    }
    if (url.pathname === "/v0/search") {
      count("search");
      await sleep(LATENCY.search);
      return {
        status: 200,
        data: {
          items: photoIds.slice(0, SEARCH_HITS).map((id, i) => ({
            record_id: id,
            version_id: `ver_${id}`,
            source: { corpus_id: PHOTOS, namespace: "photo-pool" },
            title: `Photo ${id}`,
            // Captions are optional: one hit in three projects one.
            common_metadata: {
              published_at: "2026-11-02T10:00:00Z",
              ...(i % 3 === 0 ? { caption: `Caption ${id}` } : {}),
            },
            rank: i + 1,
            score: 1 - i / 100,
            modality: "image",
            media: { part_key: "image", media_type: "image/jpeg", blob_id: `blob_${id}`, width: 1600, height: 1200 },
          })),
        },
      };
    }
    count("other");
    return { status: 404, data: {} };
  }
  const idle = async () => {
    while (inFlight) await sleep(5);
  };
  return { upstream, counts, idle };
}

const SCENARIOS = [
  {
    name: "gallery_cold",
    run: (images) => images.feed(new URLSearchParams({ corpora: CORPORA.join(","), limit: String(FEED_LIMIT) })),
  },
  {
    name: "gallery_warm",
    warm: true,
    run: (images) => images.feed(new URLSearchParams({ corpora: CORPORA.join(","), limit: String(FEED_LIMIT) })),
  },
  {
    name: "gallery_legacy_engine",
    engine: { native: false },
    run: (images) => images.feed(new URLSearchParams({ corpora: CORPORA.join(","), limit: String(FEED_LIMIT) })),
  },
  {
    name: "search48_cold",
    run: (images) => images.search({ query: "harbour at dawn", corpora: [PHOTOS] }),
  },
  {
    name: "search48_warm",
    warm: true,
    run: (images) => images.search({ query: "harbour at dawn", corpora: [PHOTOS] }),
  },
];

const loaded = await Promise.all(
  modules.map(async (m) => ({ ...m, createImages: (await import(pathToFileURL(m.path).href)).createImages })),
);

async function measure(mod, scenario) {
  const eng = engine(scenario.engine);
  const images = mod.createImages({
    upstream: eng.upstream,
    readable: async () => CORPORA,
    records: createRecordReads(),
  });
  if (scenario.warm) {
    await scenario.run(images);
    await eng.idle();
    eng.counts.clear();
  }
  const t0 = performance.now();
  const result = await scenario.run(images);
  const ms = performance.now() - t0;
  // Snapshot before background work (refreshes, caption warms) completes.
  const done = new Map(eng.counts);
  const requestCalls = [...done.values()].reduce((a, b) => a + b, 0) - (done.get("lookup:items") || 0);
  const lookupItems = done.get("lookup:items") || 0;
  await eng.idle();
  const items = result.items || result.data?.items || [];
  return {
    ms,
    calls: requestCalls,
    lookupItems,
    items: items.length,
    order: items.map((item) => item.record_id).join(","),
    captions: items.filter((i) => i.caption).length,
    total: result.total ?? result.data?.total,
  };
}

const median = (xs) => {
  const s = [...xs].sort((a, b) => a - b);
  return s[Math.floor(s.length / 2)];
};
const percentile = (xs, p) => {
  const s = [...xs].sort((a, b) => a - b);
  return s[Math.ceil(s.length * p) - 1];
};

const rows = [];
for (const scenario of SCENARIOS) {
  const results = new Map(loaded.map((m) => [m.name, []]));
  for (let i = 0; i < samples; i++) {
    // Alternate the order each sample so neither side always runs first.
    const order = i % 2 ? [...loaded].reverse() : loaded;
    for (const mod of order) results.get(mod.name).push(await measure(mod, scenario));
  }
  const orders = new Set(loaded.flatMap((m) => results.get(m.name).map((r) => r.order)));
  for (const mod of loaded) {
    const r = results.get(mod.name);
    rows.push({
      scenario: scenario.name,
      module: mod.name,
      median_ms: Math.round(median(r.map((x) => x.ms))),
      p90_ms: Math.round(percentile(r.map((x) => x.ms), 0.90)),
      p95_ms: Math.round(percentile(r.map((x) => x.ms), 0.95)),
      upstream_calls: median(r.map((x) => x.calls)),
      lookup_items: median(r.map((x) => x.lookupItems)),
      items: median(r.map((x) => x.items)),
      captions: median(r.map((x) => x.captions)),
      total: median(r.map((x) => x.total)),
      same_rows: orders.size === 1,
    });
  }
}
console.log(JSON.stringify({ samples, latency_ms: LATENCY, rows }, null, 2));
const header = ["scenario", "module", "median_ms", "p90_ms", "p95_ms", "upstream_calls", "lookup_items", "items", "captions", "total", "same_rows"];
console.log(`| ${header.join(" | ")} |`);
console.log(`| ${header.map(() => "---").join(" | ")} |`);
for (const row of rows) console.log(`| ${header.map((h) => row[h]).join(" | ")} |`);
