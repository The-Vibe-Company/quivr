import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import http from "node:http";
import { resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { createInterface } from "node:readline";
import { brotliCompressSync, constants } from "node:zlib";

const samples = 21;
const alertSize = 30;
const records = Array.from({ length: 48 }, (_, i) => ({
  record_id: `record-${i}`, current_version_id: `version-${i}`,
  source: { corpus_id: "demo", namespace: "archive" },
}));
const versionRecords = Array.from({ length: samples }, (_, i) => ({
  record_id: `version-probe-${i}`, source: { corpus_id: "demo", namespace: "archive" },
}));
const searchRecords = Array.from({ length: samples }, (_, i) => ({
  record_id: `search-probe-${i}`, source: { corpus_id: "demo", namespace: "archive" },
}));
const alertRecords = Array.from({ length: samples * alertSize }, (_, i) => ({
  record_id: `alert-record-${i}`, current_version_id: `alert-version-${i}`,
  source: { corpus_id: "demo", namespace: "archive" },
}));
const byId = new Map([...records, ...versionRecords, ...searchRecords, ...alertRecords].map((r) => [r.record_id, r]));
const media = { part_key: "image", media_type: "image/jpeg", blob_id: "example-image" };
const version = (id) => ({
  version_id: id, accepted_at: "2026-01-01T12:00:00Z",
  manifest: { title: "Harbor", parts: [{ part_key: "image", media_type: "image/jpeg", content: { kind: "blob", blob_id: "example-image" } }] },
});
const bytes = Buffer.alloc(24 * 1024, 1);
const routes = [];
let storageReads = 0;
const core = http.createServer(async (req, res) => {
  const url = new URL(req.url, "http://localhost");
  const path = url.pathname;
  routes.push(path);
  if (path.endsWith("/content")) {
    if (req.headers["if-none-match"] === '"fixture"') {
      res.writeHead(304, { ETag: '"fixture"' });
      return res.end();
    }
    storageReads++;
    // A fixed upstream delay keeps transport changes measurable on loopback.
    await new Promise((done) => setTimeout(done, 8));
    res.writeHead(200, { "Content-Type": "image/jpeg", "Content-Length": bytes.length, ETag: '"fixture"' });
    return res.end(bytes);
  }
  // Simulate roughly 1 ms of RPC latency on each probe-related call.
  if (/^\/v0\/(search\/profiles|subscriptions\/|saved-queries\/|matches|records\/(lookup|alert-record-|version-probe-|search-probe-))/.test(path))
    await new Promise((done) => setTimeout(done, 1));
  let data;
  let status = 200;
  if (path === "/v0/corpora" && req.method === "POST") {
    status = 201;
    data = { corpus_id: "demo" };
  } else if (path === "/v0/corpora/demo") {
    data = { corpus_id: "demo" };
  } else if (path === "/v0/search") {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const body = JSON.parse(Buffer.concat(chunks));
    if (body.query === "search-probe") {
      data = { items: searchRecords.map((record, i) => ({ ...record, version_id: `search-version-${i}`, rank: i + 1 })) };
    } else data = { items: records.map(({ record_id, current_version_id, source }, i) => ({
      record_id, version_id: current_version_id, source, title: "Harbor",
      common_metadata: { source: "Archive", caption: "Ships at dawn" }, media, rank: i + 1,
    })) };
  } else if (path === "/v0/search/profiles") {
    data = { items: [{ name: "default" }] };
  } else if (path.startsWith("/v0/subscriptions/")) {
    data = {
      subscription_id: path.split("/").at(-1), owner: "quivr-web-demo", enabled: true,
      current_version: { saved_query_id: "query", saved_query_version_id: "query-version" },
    };
  } else if (path === "/v0/saved-queries/query/versions/query-version") {
    data = { definition: { corpus_ids: ["demo"], expression: { kind: "keywords" } } };
  } else if (path === "/v0/matches") {
    const i = Number(url.searchParams.get("subscription_id").split("-").at(-1));
    data = { items: alertRecords.slice((i - 1) * alertSize, i * alertSize).map((record) => ({
      match_id: record.record_id, record_id: record.record_id, record_version_id: record.current_version_id,
    })) };
  } else if (path === "/v0/records/lookup") {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const { items } = JSON.parse(Buffer.concat(chunks));
    data = { items: items.map((item, index) => ({
      index, record: byId.get(item.record_id),
      version: item.version_id ? version(item.version_id) : undefined,
    })) };
  } else if (path === "/v0/records") {
    // The feed uses records distinct from image search versions.
    data = { items: records.slice(0, 40).map((r) => ({ ...r, current_version_id: "feed-" + r.current_version_id })) };
  } else if (path.includes("/versions/")) {
    data = version(path.split("/").at(-1));
  } else {
    data = byId.get(path.split("/").at(-1));
    if (!data) { status = 404; data = {}; }
  }
  res.writeHead(status, { "Content-Type": "application/json" });
  res.end(JSON.stringify(data));
});
core.listen(0, "127.0.0.1");
await once(core, "listening");
const demo = spawn(process.execPath, ["server.mjs"], {
  cwd: process.argv[2] ? resolve(process.argv[2]) : fileURLToPath(new URL("../", import.meta.url)),
  env: { QUIVR_API_URL: `http://127.0.0.1:${core.address().port}`, QUIVR_API_KEY: "fixture", DEMO_PASSWORD: "", QUIVR_DEMO_CORPORA: "", HOST: "127.0.0.1", PORT: "0" },
  stdio: ["ignore", "pipe", "inherit"],
});
function median(values) {
  values.sort((a, b) => a - b);
  const middle = Math.floor(values.length / 2);
  const value = values.length % 2 ? values[middle] : (values[middle - 1] + values[middle]) / 2;
  return Math.round(value * 1000) / 1000;
}
function summarize(values) {
  const sorted = values.map((sample) => sample.ms).sort((a, b) => a - b);
  return {
    p50_ms: median(sorted),
    p95_ms: Math.round(sorted[Math.ceil(sorted.length * 0.95) - 1] * 1000) / 1000,
    core_calls: median(values.map((sample) => sample.calls)),
  };
}
async function listeningURL() {
  const lines = createInterface({ input: demo.stdout, crlfDelay: Infinity });
  const timeout = setTimeout(() => lines.close(), 5_000);
  try {
    for await (const line of lines) {
      const address = /^Quivr demo listening on (127\.0\.0\.1:\d+)$/.exec(line)?.[1];
      if (address) return `http://${address}`;
    }
    throw new Error("Demo exited or timed out before announcing its listening address");
  } finally {
    clearTimeout(timeout);
    lines.close();
    demo.stdout.resume();
  }
}

try {
  const base = await listeningURL();
  async function request(path, options, expectedItems, select = (data) => data.items) {
    routes.length = 0;
    storageReads = 0;
    const started = performance.now();
    const response = await fetch(base + path, options);
    assert.equal(response.status, 200, path);
    if (expectedItems !== undefined) {
      assert.match(response.headers.get("content-type"), /^application\/json/);
      assert.equal(select(await response.json()).length, expectedItems);
    } else {
      await response.arrayBuffer();
    }
    return { calls: routes.length, storageReads, ms: performance.now() - started };
  }
  await request("/demo/session");
  const images = await request("/demo/images/search", {
    method: "POST", headers: { "Content-Type": "application/json", Origin: base },
    body: JSON.stringify({ query: "harbor" }),
  }, 48);
  const feed = await request("/demo/feed/page?after=2026-01-01T00:00:00Z&before=2026-01-02T00:00:00Z", undefined, 40);
  const cold = [];
  const warm = [];
  for (let i = 0; i < samples; i++) {
    const path = `/demo/explore/records/record-${i}/versions/version-${i}/parts/image/content?variant=thumbnail`;
    cold.push(await request(path));
    warm.push(await request(path));
  }
  const profiles = [await request("/v0/search/profiles", undefined, 1)];
  const profileWarm = [];
  const versionCold = [];
  const versionWarm = [];
  const searchFollowup = [];
  const alertCold = [];
  const alertWarm = [];
  await request("/v0/search", {
    method: "POST", headers: { "Content-Type": "application/json", Origin: base },
    body: JSON.stringify({ query: "search-probe", corpus_ids: ["demo"] }),
  }, samples);
  // Prime the saved query without warming any of the measured records.
  await request("/demo/alerts/alert-0", undefined, 0, (data) => data.matches);
  for (let i = 0; i < samples; i++) {
    profileWarm.push(await request("/v0/search/profiles", undefined, 1));
    const versionPath = `/v0/records/version-probe-${i}/versions/probe-version-${i}`;
    versionCold.push(await request(versionPath));
    versionWarm.push(await request(versionPath));
    searchFollowup.push(await request(`/v0/records/search-probe-${i}/versions/search-version-${i}`));
    const alertPath = `/demo/alerts/alert-${i + 1}`;
    alertCold.push(await request(alertPath, undefined, alertSize, (data) => data.matches.filter((m) => m.available)));
    alertWarm.push(await request(alertPath, undefined, alertSize, (data) => data.matches.filter((m) => m.available)));
  }
  const hits = Array.from({ length: 1600 }, (_, i) => ({
    id: i, title: "A publication from the archive",
    body: `The page includes a photo and an accompanying caption ${i * 3497}.`,
  }));
  const raw = JSON.stringify({ hits, note: "" });
  const payload = Buffer.from(JSON.stringify({ hits, note: " ".repeat(200_000 - raw.length) }));
  const compress = (quality) => brotliCompressSync(payload, { params: {
    [constants.BROTLI_PARAM_QUALITY]: quality,
    [constants.BROTLI_PARAM_SIZE_HINT]: payload.length,
  } });
  const timings = { 5: [], 2: [] };
  compress(5);
  compress(2);
  for (let i = 0; i < 50; i++) {
    for (const quality of i % 2 ? [2, 5] : [5, 2]) {
      const start = process.cpuUsage();
      compress(quality);
      const { user, system } = process.cpuUsage(start);
      timings[quality].push((user + system) / 1000);
    }
  }
  console.log(JSON.stringify({
    profiles_cold: summarize(profiles),
    profiles_warm: summarize(profileWarm),
    version_cold: summarize(versionCold),
    version_warm: summarize(versionWarm),
    version_after_search: summarize(searchFollowup),
    alert_cold: summarize(alertCold),
    alert_warm: summarize(alertWarm),
    images_core_calls: images.calls, feed_core_calls: feed.calls,
    brotli_payload_bytes: payload.length,
    brotli_q5_cpu_ms: median(timings[5]), brotli_q2_cpu_ms: median(timings[2]),
    brotli_q5_bytes: compress(5).length, brotli_q2_bytes: compress(2).length,
    thumbnail_cold_ms: median(cold.map((sample) => sample.ms)),
    thumbnail_warm_ms: median(warm.map((sample) => sample.ms)),
    thumbnail_warm_core_calls: median(warm.map((sample) => sample.calls)),
    thumbnail_warm_storage_reads: median(warm.map((sample) => sample.storageReads)),
  }, null, 2));
} finally {
  if (demo.exitCode === null && demo.signalCode === null) {
    const exited = once(demo, "exit");
    demo.kill();
    await exited;
  }
  core.closeAllConnections();
  core.close();
}
