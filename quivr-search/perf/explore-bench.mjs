// Paired latency and upstream-call benchmark for a cold and warm multi-corpus
// `GET /demo/explore` (OpenBoard #33824). It drives createExplorer().page()
// directly against a fake engine whose per-route latencies model the live
// demo's shape: a "Tous" listing over two corpora that answer a filtered
// listing and one archive too large for it, so the facade lists the corpora
// one by one (listApart) and merges them newest first.
//
//   node perf/explore-bench.mjs                         # the working tree
//   node perf/explore-bench.mjs --module before=<path> --module after=<path>
//
// Modules given together run interleaved, sample by sample, so drift on the
// host affects both sides alike. Each module path must sit beside
// explore.mjs because it imports its siblings relatively.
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
  modules.push({ name: "current", path: resolve(import.meta.dirname, "../explore.mjs") });

// Modelled engine latencies, in ms.
const LATENCY = {
  list: 60, // GET /v0/records, one corpus, filtered
  tooBroad: 150, // a too-broad metadata listing's refusal
  invalidQuery: 30, // a pre-0.23 engine refusing ?modality=
  lookupBase: 40, // POST /v0/records/lookup
  lookupPerItem: 1,
  version: 25, // GET one Version
  corpus: 20, // GET /v0/corpora/{id}
};
const WIRES = "wires";
const BLOGS = "blogs";
const ARCHIVE = "archive";
const CORPORA = [WIRES, BLOGS, ARCHIVE];
const PER_LANE = 60;

const sleep = (ms) => new Promise((done) => setTimeout(done, ms));
// Two lanes whose rows interleave in time, so the merge alternates.
const lane = (corpus, offset) =>
  Array.from({ length: PER_LANE }, (_, i) => ({
    record_id: `${corpus}_${String(i).padStart(3, "0")}`,
    source: { corpus_id: corpus, namespace: "pool" },
    withdrawn: false,
    current_version_id: `ver_${corpus}_${i}`,
    _at: Date.UTC(2026, 10, 30, 12) - (2 * i + offset) * 60_000,
  }));
const lanes = new Map([[WIRES, lane(WIRES, 0)], [BLOGS, lane(BLOGS, 1)]]);
const records = new Map([...lanes.values()].flat().map((r) => [r.record_id, r]));
const versions = new Map(
  [...records.values()].map((r) => [
    r.current_version_id,
    {
      record_id: r.record_id,
      version_id: r.current_version_id,
      accepted_at: new Date(r._at).toISOString(),
      manifest: { parts: [{ key: "title", role: "title", content: { kind: "text", text: `Title ${r.record_id}` } }] },
      extensions: { "quivr.metadata": { schema_version: "1", data: { language: "fr", source_type: "image" } } },
    },
  ]),
);
const wire = ({ _at, ...r }) => r;

function engine({ legacy = false } = {}) {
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
      count("list");
      const ids = url.searchParams.get("corpus_ids").split(",");
      if (legacy && url.searchParams.has("modality")) {
        await sleep(LATENCY.invalidQuery);
        return { status: 422, data: { code: "invalid_query" } };
      }
      if (ids.includes(ARCHIVE)) {
        await sleep(LATENCY.tooBroad);
        return { status: 422, data: { code: "filter_too_broad" } };
      }
      await sleep(LATENCY.list);
      const limit = Number(url.searchParams.get("limit"));
      const from = Number(url.searchParams.get("page_cursor") || 0);
      const rows = lanes.get(ids[0]).slice(from, from + limit);
      const next = from + limit < PER_LANE ? String(from + limit) : undefined;
      return { status: 200, data: { items: rows.map(wire), ...(next ? { next_page_cursor: next } : {}) } };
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
            record: wire(records.get(entry.record_id)),
            ...(entry.version_id ? { version: versions.get(entry.version_id) } : {}),
          })),
        },
      };
    }
    if (url.pathname.startsWith("/v0/records/")) {
      count("version");
      await sleep(LATENCY.version);
      return { status: 200, data: versions.get(decodeURIComponent(url.pathname.split("/")[5])) };
    }
    if (url.pathname.startsWith("/v0/corpora/")) {
      count("corpus");
      await sleep(LATENCY.corpus);
      return { status: 200, data: { name: url.pathname.split("/")[3] } };
    }
    count("other");
    return { status: 404, data: {} };
  }
  const idle = async () => {
    while (inFlight) await sleep(5);
  };
  return { upstream, counts, idle };
}

const language = JSON.stringify([{ field: "metadata.language", any_of: ["fr"] }]);
const SCENARIOS = [
  {
    name: "tous_filtered_cold",
    params: { corpora: CORPORA.join(","), metadata: language },
  },
  {
    name: "tous_filtered_warm",
    warm: true,
    params: { corpora: CORPORA.join(","), metadata: language },
  },
  {
    name: "tous_filtered_burst_4",
    concurrent: 4,
    params: { corpora: CORPORA.join(","), metadata: language },
  },
  {
    name: "tous_filtered_page_2",
    warm: true,
    nextPage: true,
    params: { corpora: CORPORA.join(","), metadata: language },
  },
  {
    name: "tous_image_cold",
    params: { corpora: CORPORA.join(","), modality: "image" },
  },
  {
    // A pre-0.23 engine refuses ?modality=: the second request is measured.
    name: "tous_image_legacy_2nd",
    engine: { legacy: true },
    warm: true,
    params: { corpora: CORPORA.join(","), modality: "image" },
  },
];

const loaded = await Promise.all(
  modules.map(async (m) => {
    const mod = await import(pathToFileURL(m.path).href);
    return { ...m, createExplorer: mod.createExplorer, createHistory: mod.createHistory };
  }),
);

async function measure(mod, scenario) {
  const eng = engine(scenario.engine);
  const make = () =>
    mod.createExplorer({
      upstream: eng.upstream,
      readable: async () => CORPORA,
      picked: async (params) => params.get("corpora").split(","),
      demo: () => WIRES,
      history: mod.createHistory(),
      records: createRecordReads(),
    });
  const explorer = make();
  const params = new URLSearchParams(scenario.params);
  if (scenario.warm) {
    // The Versions read stay cached: the second request measures the listing.
    const first = await explorer.page(params);
    if (scenario.nextPage) {
      if (!first.next_cursor) throw new Error("Missing continuation cursor");
      params.set("cursor", first.next_cursor);
    }
    await eng.idle();
    eng.counts.clear();
  }
  const t0 = performance.now();
  const pages = await Promise.all(Array.from({ length: scenario.concurrent ?? 1 }, () => explorer.page(params)));
  const ms = performance.now() - t0;
  const done = new Map(eng.counts);
  await eng.idle();
  const calls = [...done.entries()].filter(([k]) => k !== "lookup:items").reduce((a, [, n]) => a + n, 0);
  return {
    ms,
    calls,
    list: done.get("list") || 0,
    version: done.get("version") || 0,
    lookup: done.get("lookup") || 0,
    items: pages[0].items.length,
    order: JSON.stringify(pages.map((page) => page.items.map((item) => item.record_id))),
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
      list: median(r.map((x) => x.list)),
      version: median(r.map((x) => x.version)),
      lookup: median(r.map((x) => x.lookup)),
      items: median(r.map((x) => x.items)),
      same_rows: orders.size === 1,
    });
  }
}
console.log(JSON.stringify({ samples, latency_ms: LATENCY, rows }, null, 2));
const header = ["scenario", "module", "median_ms", "p90_ms", "p95_ms", "upstream_calls", "list", "version", "lookup", "items", "same_rows"];
console.log(`| ${header.join(" | ")} |`);
console.log(`| ${header.map(() => "---").join(" | ")} |`);
for (const row of rows) console.log(`| ${header.map((h) => row[h]).join(" | ")} |`);
