// Paired benchmark of `variant=preview` part content through the BFF.
//
//   node perf/preview-cache.mjs [server-dir] [rounds] [preview-KiB]
//
// A fake core answers previews after a fixed delay. Each round uses fresh
// records, so record authorization, the preview cache and in-flight work all
// start cold. It measures, per round:
//   - fanout_cold: 24 concurrent identical preview requests (a grid re-render);
//   - mixed_cold: 24 concurrent requests over 6 distinct previews (4 each);
//   - warm: 24 sequential repeats of a preview already read once;
//   - fanout_warm: 24 concurrent repeats of a preview already read once.
// It prints wall time p50/p95 (until every body is read), the time until the
// last response head arrived (`headers_p50_ms`), and how many content requests
// reached the core (`content_calls`) and sent the full body (`body_reads`).
// On loopback, many concurrent bodies can stall ~200 ms in TCP; the head time
// and the core counts do not depend on that transport artifact.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import http from "node:http";
import { resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { createInterface } from "node:readline";

const dir = process.argv[2] ? resolve(process.argv[2]) : fileURLToPath(new URL("../", import.meta.url));
const rounds = Number(process.argv[3] || 15);
const FANOUT = 24;
const preview = Buffer.alloc(Number(process.argv[4] || 96) * 1024, 7);
const UPSTREAM_DELAY_MS = 8;
let contentCalls = 0;
let bodyReads = 0;
let headers = 0;

const core = http.createServer(async (req, res) => {
  const url = new URL(req.url, "http://localhost");
  const path = url.pathname;
  const json = (status, data) => {
    res.writeHead(status, { "Content-Type": "application/json" });
    res.end(JSON.stringify(data));
  };
  if (path === "/v0/corpora" && req.method === "POST") return json(201, { corpus_id: "demo" });
  if (path === "/v0/corpora/demo") return json(200, { corpus_id: "demo" });
  const content = path.match(/^\/v0\/records\/([^/]+)\/versions\/([^/]+)\/parts\/([^/]+)\/content$/);
  if (content) {
    contentCalls++;
    await new Promise((done) => setTimeout(done, UPSTREAM_DELAY_MS));
    const etag = `"preview-${content[1]}"`;
    if (req.headers["if-none-match"] === etag) {
      res.writeHead(304, { ETag: etag });
      return res.end();
    }
    bodyReads++;
    res.writeHead(200, { "Content-Type": "image/jpeg", "Content-Length": preview.length, ETag: etag });
    return res.end(preview);
  }
  const record = path.match(/^\/v0\/records\/([^/]+)$/);
  if (record) {
    await new Promise((done) => setTimeout(done, 1));
    return json(200, { record_id: record[1], source: { corpus_id: "demo", namespace: "photos" } });
  }
  json(404, {});
});
core.listen(0, "127.0.0.1");
await once(core, "listening");
const demo = spawn(process.execPath, ["server.mjs"], {
  cwd: dir,
  env: { ...process.env, QUIVR_API_URL: `http://127.0.0.1:${core.address().port}`, QUIVR_API_KEY: "fixture", DEMO_PASSWORD: "", QUIVR_DEMO_CORPORA: "", HOST: "127.0.0.1", PORT: "0" },
  stdio: ["ignore", "pipe", "inherit"],
});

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
const round3 = (value) => Math.round(value * 1000) / 1000;
function quantile(values, q) {
  const sorted = [...values].sort((a, b) => a - b);
  return round3(sorted[Math.min(sorted.length - 1, Math.ceil(sorted.length * q) - 1)]);
}
function summarize(samples) {
  const pick = (name) => samples.map((sample) => sample[name]);
  return {
    p50_ms: quantile(pick("ms"), 0.5),
    p95_ms: quantile(pick("ms"), 0.95),
    headers_p50_ms: quantile(pick("headers"), 0.5),
    content_calls: quantile(pick("contentCalls"), 0.5),
    body_reads: quantile(pick("bodyReads"), 0.5),
  };
}

try {
  const base = await listeningURL();
  const path = (id) => `/demo/explore/records/${id}/versions/v-${id}/parts/image/content?variant=preview`;
  async function get(id) {
    const response = await fetch(base + path(id));
    headers = Math.max(headers, performance.now());
    assert.equal(response.status, 200);
    assert.equal((await response.arrayBuffer()).byteLength, preview.length);
  }
  async function measure(run) {
    contentCalls = 0;
    bodyReads = 0;
    const started = performance.now();
    headers = started;
    await run();
    return { ms: performance.now() - started, headers: headers - started, contentCalls, bodyReads };
  }
  // Warm the process and the keep-alive pool.
  await get("warmup");
  const fanoutCold = [];
  const mixedCold = [];
  const warm = [];
  const fanoutWarm = [];
  for (let round = 0; round < rounds; round++) {
    const one = `fan-${round}`;
    fanoutCold.push(await measure(() => Promise.all(Array.from({ length: FANOUT }, () => get(one)))));
    mixedCold.push(await measure(() => Promise.all(Array.from({ length: FANOUT }, (_, i) => get(`mix-${round}-${i % 6}`)))));
    for (let i = 0; i < FANOUT; i++) warm.push(await measure(() => get(one)));
    fanoutWarm.push(await measure(() => Promise.all(Array.from({ length: FANOUT }, () => get(one)))));
  }
  console.log(JSON.stringify({
    server_dir: dir,
    rounds,
    fanout: FANOUT,
    preview_bytes: preview.length,
    fanout_cold: summarize(fanoutCold),
    mixed_cold: summarize(mixedCold),
    warm: summarize(warm),
    fanout_warm: summarize(fanoutWarm),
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
