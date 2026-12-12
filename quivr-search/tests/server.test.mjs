import { test } from "node:test";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import http from "node:http";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { setTimeout as delay } from "node:timers/promises";
import { existsSync, readFileSync } from "node:fs";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import zlib from "node:zlib";
import { describe as describeRecord } from "../feed.mjs";

test("the upload receipt timeout covers the header and keep-alive timeouts", () => {
  // Observe the configured HTTP server at startup without opening a port.
  execFileSync(process.execPath, ["--input-type=module", "--eval", `
    import assert from "node:assert/strict";
    import http from "node:http";
    import { mock } from "node:test";

    const listen = mock.method(http.Server.prototype, "listen", function () {
      assert.ok(this.requestTimeout >= this.headersTimeout,
        \`request timeout \${this.requestTimeout}ms must cover header timeout \${this.headersTimeout}ms\`);
      assert.ok(this.requestTimeout >= 70_000,
        \`request timeout \${this.requestTimeout}ms must allow at least 70 seconds\`);
      assert.ok(this.headersTimeout > this.keepAliveTimeout,
        \`header timeout \${this.headersTimeout}ms must exceed keep-alive timeout \${this.keepAliveTimeout}ms\`);
      return this;
    });
    await import("./server.mjs");
    assert.equal(listen.mock.callCount(), 1);
  `], {
    cwd: new URL("../", import.meta.url),
    env: {
      HOST: "127.0.0.1",
      QUIVR_API_URL: "http://127.0.0.1:1",
      QUIVR_API_KEY: "fixture-server-key",
      QUIVR_DEMO_WARM_FACETS: "false",
    },
  });
});

test("upstream read failures remain retryable; out-of-corpus resources stay hidden", async (t) => {
  const upstream = http.createServer((req, res) => {
    const outside = req.url.includes("outside");
    res.writeHead(outside ? 200 : 503, { "Content-Type": "application/json" });
    res.end(
      JSON.stringify(
        outside
          ? { source: { corpus_id: "private-corpus" } }
          : {
              code: "dependency_unavailable",
              message: "Temporarily unavailable",
              retryable: true,
            },
      ),
    );
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port);
  for (const route of [
    "/v0/records/known",
    "/v0/records/known/versions/version",
    "/v0/ingestion-receipts/known",
  ]) {
    const response = await fetch(base + route);
    assert.equal(response.status, 503, route);
    assert.deepEqual(await response.json(), {
      code: "dependency_unavailable",
      message: "Temporarily unavailable",
      retryable: true,
    });
  }
  for (const route of [
    "/v0/records/outside",
    "/v0/records/outside/versions/version",
    "/v0/ingestion-receipts/outside",
  ]) {
    assert.equal(
      (await fetch(base + route)).status,
      404,
      route,
    );
  }
});

// The demo in front of a fake core whose demo corpus, created by the demo,
// is "demo" and stays there; every other call reaches the fake as it is.
async function startDemo(t, upstreamPort, env = {}) {
  const demoCorpus = (res, status) => {
    res.writeHead(status, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } }));
  };
  const core = http.createServer((req, res) => {
    if (req.method === "POST" && req.url === "/v0/corpora") return demoCorpus(res, 201);
    const relay = http.request(
      { host: "127.0.0.1", port: upstreamPort, method: req.method, path: req.url, headers: req.headers },
      (answer) => {
        // A fake that does not describe the demo corpus still has it.
        if (answer.statusCode === 404 && req.method === "GET" && req.url === "/v0/corpora/demo") {
          answer.resume();
          return demoCorpus(res, 200);
        }
        res.writeHead(answer.statusCode, answer.headers);
        answer.pipe(res);
      },
    );
    relay.on("error", () => res.destroy());
    req.pipe(relay);
  });
  core.listen(0, "127.0.0.1");
  await once(core, "listening");
  t.after(() => {
    core.closeAllConnections();
    core.close();
  });
  return (await spawnDemo(t, core.address().port, env)).base;
}

async function spawnDemo(t, upstreamPort, env = {}) {
  const demo = spawn(process.execPath, ["server.mjs"], {
    env: {
      ...process.env,
      HOST: "127.0.0.1",
      PORT: "0",
      QUIVR_DEMO_WARM_FACETS: "false",
      DEMO_PASSWORD: "",
      QUIVR_API_URL: `http://127.0.0.1:${upstreamPort}`,
      QUIVR_API_KEY: "fixture-server-key",
      ...env,
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  // What the demo logs as errors, line by line.
  const errors = [];
  demo.stderr.on("data", (chunk) => errors.push(...String(chunk).split("\n").filter(Boolean)));
  t.after(async () => {
    if (demo.exitCode === null) {
      demo.kill();
      await once(demo, "exit");
    }
  });
  const ready = await Promise.race([
    once(demo.stdout, "data"),
    delay(5000, undefined, { ref: false }).then(() => {
      throw new Error("demo startup timeout");
    }),
  ]);
  const port = String(ready[0]).match(/127\.0\.0\.1:(\d+)/)?.[1];
  assert.ok(port);
  return { base: `http://127.0.0.1:${port}`, errors };
}

test("search relays the chosen profile and shares profile reads until core refuses authorization", async (t) => {
  const seen = [];
  const profiles = {
    items: [
      { name: "default", provider: { kind: "plugin", plugin_id: "core.retrieve" } },
      { name: "deep", provider: { kind: "plugin", plugin_id: "jev.rerank" } },
    ],
  };
  let refused = false;
  const upstream = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    seen.push({ method: req.method, url: req.url, body: Buffer.concat(chunks).toString("utf8") });
    const status = refused && req.url === "/v0/records/denied" ? 401 : 200;
    res.writeHead(status, {
      "Content-Type": "application/json",
      "Server-Timing": "routing;dur=1.5, encode;dur=4",
    });
    res.end(
      JSON.stringify(
        req.url === "/v0/search/profiles"
          ? profiles
          : req.url === "/v0/records/article/versions/revision"
            ? { version_id: "revision" }
            : { items: [{ record_id: "article", source: { corpus_id: "demo" } }], retrieval_profile: { name: "deep", version: "v" } },
      ),
    );
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port);

  const readProfiles = () => fetch(base + "/v0/search/profiles");
  const profileCalls = () => seen.filter((r) => r.url === "/v0/search/profiles").length;
  for (const list of await Promise.all(Array.from({ length: 4 }, readProfiles))) {
    assert.equal(list.status, 200);
    assert.deepEqual(await list.json(), profiles);
  }
  const warm = await readProfiles();
  assert.deepEqual(await warm.json(), profiles);
  assert.equal(warm.headers.get("server-timing"), null);
  assert.equal(profileCalls(), 1);
  refused = true;
  assert.equal((await fetch(base + "/v0/records/denied")).status, 404);
  assert.deepEqual(await (await readProfiles()).json(), profiles);
  assert.equal(profileCalls(), 2);
  const body = { query: "q", mode: "hybrid", profile: "deep", limit: 50, corpus_ids: ["demo"] };
  const search = await fetch(base + "/v0/search", {
    method: "POST",
    headers: { Origin: base, "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  assert.equal(search.status, 200);
  assert.deepEqual(JSON.parse(seen.at(-1).body), body);
  // The engine's phases reach the browser, with the facade's own core time
  // after them, and feed the Admin tab's per-phase numbers.
  assert.match(search.headers.get("server-timing"), /^routing;dur=1\.5, encode;dur=4, core;dur=[\d.]+;desc="\d+ calls?"$/);
  const firstVersion = seen.length;
  const versionPath = "/v0/records/article/versions/revision";
  for (let i = 0; i < 2; i++) {
    const version = await fetch(base + versionPath);
    assert.equal(version.status, 200);
    assert.deepEqual(await version.json(), { version_id: "revision" });
  }
  assert.deepEqual(seen.slice(firstVersion).map((r) => r.url), [versionPath, versionPath]);
  const phases = await fetch(base + "/demo/admin/search-phases");
  assert.deepEqual(await phases.json(), {
    searches: 1,
    phases: [
      { phase: "routing", p50_ms: 1.5, p95_ms: 1.5 },
      { phase: "encode", p50_ms: 4, p95_ms: 4 },
    ],
  });
});

test("the Explorer relays search phases without hashing a dynamic search answer", async (t) => {
  const seen = [];
  const upstream = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    seen.push({ method: req.method, url: req.url, body: Buffer.concat(chunks).toString("utf8") });
    const json = (status, data, headers = {}) => {
      res.writeHead(status, { "Content-Type": "application/json", ...headers });
      res.end(JSON.stringify(data));
    };
    const url = new URL(req.url, "http://core");
    if (url.pathname === "/v0/corpora/demo")
      return json(200, { corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } });
    if (url.pathname === "/v0/search" && req.method === "POST") {
      return json(
        200,
        {
          items: [{
            record_id: "rec_1",
            version_id: "v1",
            rank: 1,
            source: { corpus_id: "demo", namespace: "web-demo", record_key: "rec_1" },
            common_metadata: {},
            title: "Harbor",
            text: "The harbor at dawn.",
          }],
        },
        { "Server-Timing": "routing;dur=2.5, encode;dur=7" },
      );
    }
    return json(200, { items: [] });
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port);

  const found = await fetch(base + "/demo/explore?corpora=demo&q=harbor");
  assert.equal(found.status, 200);
  assert.deepEqual((await found.json()).items.map((item) => item.record_id), ["rec_1"]);
  // The engine's phases are relayed before the facade's own core time.
  assert.match(
    found.headers.get("server-timing"),
    /^routing;dur=2\.5, encode;dur=7, core;dur=[\d.]+;desc="\d+ calls?"$/,
  );
  // A query answer changes with the corpus, so it carries no SHA-256 ETag.
  assert.equal(found.headers.get("etag"), null);
  assert.equal(found.headers.get("cache-control"), "private, no-cache");

  // A browse page still has a stable answer to revalidate.
  const browse = await fetch(base + "/demo/explore?corpora=demo");
  assert.equal(browse.status, 200);
  assert.match(browse.headers.get("etag"), /^W\/"[^"]+"$/);

  const phases = await fetch(base + "/demo/admin/search-phases");
  assert.deepEqual(await phases.json(), {
    searches: 1,
    phases: [
      { phase: "routing", p50_ms: 2.5, p95_ms: 2.5 },
      { phase: "encode", p50_ms: 7, p95_ms: 7 },
    ],
  });
  // A repeat search served from the BFF searchCache must not re-record stale Server-Timing.
  const cached = await fetch(base + "/demo/explore?corpora=demo&q=harbor");
  assert.equal(cached.status, 200);
  assert.deepEqual((await cached.json()).items.map((item) => item.record_id), ["rec_1"]);
  const phasesAfterCache = await fetch(base + "/demo/admin/search-phases");
  assert.equal((await phasesAfterCache.json()).searches, 1);
  // The search reached the engine once, unchanged apart from the Explorer's limits.
  const searches = seen.filter((call) => call.method === "POST" && new URL(call.url, "http://core").pathname === "/v0/search");
  assert.equal(searches.length, 1);
  assert.deepEqual(JSON.parse(searches[0].body).corpus_ids, ["demo"]);
});

test("closing a search or document request closes its pending engine connection", { timeout: 5000 }, async (t) => {
  let arrived;
  const core = http.createServer((req, res) => {
    if (req.url === "/v0/corpora") {
      req.resume();
      res.writeHead(201, { "Content-Type": "application/json" });
      return res.end('{"corpus_id":"demo"}');
    }
    if (req.url === "/v0/search" || req.url === "/v0/records/doc") {
      const disconnected = Promise.withResolvers();
      res.once("close", disconnected.resolve);
      req.once("end", () => arrived.resolve({ disconnected: disconnected.promise }));
      req.resume();
    }
  });
  core.listen(0, "127.0.0.1");
  await once(core, "listening");
  t.after(() => {
    core.closeAllConnections();
    core.close();
  });
  const { base } = await spawnDemo(t, core.address().port);
  for (const [path, body] of [
    ["/v0/search", { query: "harbor", corpus_ids: ["demo"] }],
    ["/demo/images/search", { query_blob_id: "blob_seed", corpora: ["demo"] }],
    ["/demo/explore/records/doc"],
  ]) {
    arrived = Promise.withResolvers();
    const browser = new AbortController();
    const response = fetch(base + path, {
      method: body ? "POST" : "GET",
      headers: { Origin: base, "Content-Type": "application/json" },
      body: JSON.stringify(body),
      signal: browser.signal,
    });
    const { disconnected } = await Promise.race([
      arrived.promise,
      response.then((res) => assert.fail(`${path} answered early: ${res.status}`)),
    ]);
    browser.abort();
    await assert.rejects(response, { name: "AbortError" });
    await disconnected;
  }
});

test("connector routes are fenced to the demo corpus and mutations must be same-origin", async (t) => {
  const seen = [];
  const upstream = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const body = Buffer.concat(chunks).toString("utf8");
    seen.push({
      method: req.method,
      url: req.url,
      body,
      auth: req.headers.authorization,
    });
    const instance = (id) => ({
      connector_id: id,
      corpus_id: id === "connector_outside" ? "private-corpus" : "demo",
    });
    let data = { ok: true };
    const match = req.url.match(/^\/v0\/connectors\/([\w-]+)/);
    if (match) data = instance(match[1]);
    res.writeHead(200, { "Content-Type": "application/json" });
    res.end(JSON.stringify(data));
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port);
  const origin = { Origin: base, "Content-Type": "application/json" };
  const call = (path, init = {}) => fetch(base + path, init);

  // Reads: the list and the change feed are forced to the demo corpus.
  assert.equal((await call("/v0/connector-kinds")).status, 200);
  await call("/v0/connectors?corpus_id=private-corpus&page_cursor=abc");
  await call("/v0/changes?corpus_id=private-corpus&cursor=c1");
  const list = seen.find((r) => r.url.startsWith("/v0/connectors?"));
  const feed = seen.find((r) => r.url.startsWith("/v0/changes?"));
  assert.equal(
    new URL(list.url, "http://x").searchParams.get("corpus_id"),
    "demo",
  );
  assert.equal(
    new URL(list.url, "http://x").searchParams.get("page_cursor"),
    "abc",
  );
  assert.equal(
    new URL(feed.url, "http://x").searchParams.get("corpus_id"),
    "demo",
  );
  assert.equal(new URL(feed.url, "http://x").searchParams.get("cursor"), "c1");
  assert.equal(list.auth, "Bearer fixture-server-key");

  // Instances of another corpus stay hidden, for reads and every mutation.
  assert.equal((await call("/v0/connectors/connector_outside")).status, 404);
  for (const [method, suffix] of [
    ["POST", "/disable"],
    ["PUT", "/credential"],
    ["PUT", "/schedule"],
    ["POST", "/runs"],
  ]) {
    const before = seen.length;
    const response = await call(`/v0/connectors/connector_outside${suffix}`, {
      method,
      headers: origin,
      body: JSON.stringify({ idempotency_key: "k", secret: { token: "t" } }),
    });
    assert.equal(response.status, 404, suffix);
    assert.ok(
      seen.slice(before).every((r) => r.method === "GET"),
      `${suffix} must not be relayed`,
    );
  }
  const rotated = await call("/v0/connectors/connector_demo/credential", {
    method: "PUT",
    headers: origin,
    body: JSON.stringify({ idempotency_key: "k", secret: { token: "t" } }),
  });
  assert.equal(rotated.status, 200);
  assert.equal(seen.at(-1).method, "PUT");
  assert.equal(seen.at(-1).url, "/v0/connectors/connector_demo/credential");

  // Creation is limited to the demo corpus and a namespace of its own; another
  // corpus is one the page's session no longer knows.
  const create = (body, headers = origin) =>
    call("/v0/connectors", {
      method: "POST",
      headers,
      body: JSON.stringify(body),
    });
  assert.equal((await create({ corpus_id: "private-corpus" })).status, 409);
  assert.equal(
    (await create({ corpus_id: "demo", source_namespace: "web-demo" })).status,
    422,
  );
  assert.equal(
    (await create({ corpus_id: "demo", source_namespace: "wire" })).status,
    200,
  );

  // Mutations need this origin: cross-origin, or no Origin and no same-origin fetch metadata, is refused.
  const json = { "Content-Type": "application/json" };
  const before = seen.length;
  assert.equal(
    (
      await create(
        { corpus_id: "demo", source_namespace: "wire" },
        { ...json, Origin: "https://untrusted.example" },
      )
    ).status,
    403,
  );
  assert.equal(
    (await create({ corpus_id: "demo", source_namespace: "wire" }, json))
      .status,
    403,
  );
  assert.equal(
    (
      await call("/v0/connectors/connector_demo/schedule", {
        method: "PUT",
        headers: { ...json, "Sec-Fetch-Site": "cross-site" },
        body: JSON.stringify({ interval_seconds: 60 }),
      })
    ).status,
    403,
  );
  assert.equal(seen.length, before, "refused mutations reach the core");
  assert.equal(
    (
      await create(
        { corpus_id: "demo", source_namespace: "wire" },
        { ...json, "Sec-Fetch-Site": "same-origin" },
      )
    ).status,
    200,
  );
  // Unknown connector sub-routes stay closed.
  assert.equal(
    (await call("/v0/connectors/connector_demo/checkpoint")).status,
    404,
  );
});

test("sources: suggestions, guarded discovery and creation, renaming, removal hides every instance", async (t) => {
  const seen = [];
  const instances = {
    connector_a1: { source_namespace: "Example news", enabled: false },
    connector_a2: { source_namespace: "Example news", enabled: true },
    connector_b: { source_namespace: "Other", enabled: true },
    connector_outside: {
      source_namespace: "Example news",
      enabled: true,
      corpus_id: "private-corpus",
    },
  };
  const view = (id) => ({
    connector_id: id,
    corpus_id: "demo",
    ...instances[id],
  });
  const upstream = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    seen.push({
      method: req.method,
      url: req.url,
      body: Buffer.concat(chunks).toString("utf8"),
    });
    let data = { ok: true };
    const disable = req.url.match(/^\/v0\/connectors\/([\w-]+)\/disable$/);
    const one = req.url.match(/^\/v0\/connectors\/([\w-]+)$/);
    if (req.url.startsWith("/v0/connectors?"))
      data = {
        items: Object.keys(instances)
          .map(view)
          .filter((c) => c.corpus_id === "demo"),
      };
    else if (disable) {
      instances[disable[1]].enabled = false;
      data = view(disable[1]);
    } else if (one) data = view(one[1]);
    res.writeHead(200, { "Content-Type": "application/json" });
    res.end(JSON.stringify(data));
  });
  const site = http.createServer((req, res) => {
    res.writeHead(200, { "Content-Type": "application/rss+xml" });
    res.end(
      '<rss version="2.0"><channel><title>Local feed</title></channel></rss>',
    );
  });
  upstream.listen(0, "127.0.0.1");
  site.listen(0, "127.0.0.1");
  await Promise.all([once(upstream, "listening"), once(site, "listening")]);
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
    site.close();
  });
  const feed = `http://127.0.0.1:${site.address().port}/feed.xml`;
  const base = await startDemo(t, upstream.address().port, {
    DEMO_FEED_SUGGESTIONS: JSON.stringify([
      { title: "Example news", url: "https://news.example.org/rss" },
      { title: "Broken" },
    ]),
    DEMO_FEED_PRIVATE_ORIGINS: new URL(feed).origin,
  });
  const origin = { Origin: base, "Content-Type": "application/json" };
  const post = (path, body, headers = origin) =>
    fetch(base + path, {
      method: "POST",
      headers,
      body: JSON.stringify(body),
    });

  const listed = await (await fetch(base + "/demo/feeds/suggestions")).json();
  assert.deepEqual(listed, {
    items: [{ title: "Example news", url: "https://news.example.org/rss" }],
  });

  const found = await post("/demo/feeds/discover", { url: feed });
  assert.equal(found.status, 200);
  assert.deepEqual(await found.json(), {
    feeds: [{ url: feed, title: "Local feed" }],
  });
  const refused = await post("/demo/feeds/discover", {
    url: "http://10.0.0.1/feed",
  });
  assert.equal(refused.status, 422);
  assert.equal((await refused.json()).code, "private_address");
  assert.equal(
    (
      await post(
        "/demo/feeds/discover",
        { url: feed },
        {
          "Content-Type": "application/json",
          Origin: "https://untrusted.example",
        },
      )
    ).status,
    403,
  );

  // An rss instance is only relayed when its URL passes the same guard.
  const before = seen.length;
  const privateCreate = await post("/v0/connectors", {
    corpus_id: "demo",
    source_namespace: "Private",
    kind: "rss",
    config: { url: "http://169.254.169.254/latest" },
  });
  assert.equal(privateCreate.status, 422);
  assert.equal((await privateCreate.json()).code, "private_address");
  assert.equal(seen.length, before, "a private feed must not reach the core");
  assert.equal(
    (
      await post("/v0/connectors", {
        corpus_id: "demo",
        source_namespace: "Local",
        kind: "rss",
        config: { url: feed },
      })
    ).status,
    200,
  );

  // Removal disables the enabled instances of the namespace and hides them all.
  assert.equal(
    (await post("/demo/sources/remove", { connector_id: "connector_outside" }))
      .status,
    404,
  );
  const removed = await post("/demo/sources/remove", {
    connector_id: "connector_a1",
  });
  assert.equal(removed.status, 200);
  assert.deepEqual((await removed.json()).removed.sort(), [
    "connector_a1",
    "connector_a2",
  ]);
  const disables = seen.filter((r) => r.url.endsWith("/disable"));
  assert.deepEqual(
    disables.map((r) => r.url),
    ["/v0/connectors/connector_a2/disable"],
  );
  assert.equal(
    JSON.parse(disables[0].body).idempotency_key,
    "demo-remove:connector_a2",
  );
  const after = await (await fetch(base + "/v0/connectors")).json();
  assert.deepEqual(
    after.items.map((c) => c.connector_id),
    ["connector_b"],
  );
  assert.equal((await fetch(base + "/v0/connectors/connector_a2")).status, 404);
  assert.equal((await fetch(base + "/v0/connectors/connector_b")).status, 200);

  // A source's name is the facade's: shown with its instances, and an empty
  // name gives the source its namespace back. The core is not asked.
  const writes = seen.length;
  assert.equal(
    (await post("/demo/sources/rename", { connector_id: "connector_outside", name: "X" })).status,
    404,
  );
  const renamed = await post("/demo/sources/rename", { connector_id: "connector_b", name: "  Le   fil " });
  assert.deepEqual(await renamed.json(), { source_namespace: "Other", display_name: "Le fil" });
  assert.equal((await (await fetch(base + "/v0/connectors")).json()).items[0].display_name, "Le fil");
  assert.equal((await (await fetch(base + "/v0/connectors/connector_b")).json()).display_name, "Le fil");
  await post("/demo/sources/rename", { connector_id: "connector_b", name: "" });
  assert.equal((await (await fetch(base + "/v0/connectors")).json()).items[0].display_name, undefined);
  assert.equal(
    seen.slice(writes).filter((r) => r.method === "POST").length,
    0,
    "renaming never writes to the core",
  );
});

test("source logos: an RSS source of the demo corpus only, raster images served from this origin", async (t) => {
  const png = Buffer.from("89504e470d0a1a0a0000000d494844520000004000000040", "hex");
  const hits = [];
  const site = http.createServer((req, res) => {
    hits.push(req.url);
    const host = `http://${req.headers.host}`;
    const send = (type, body) => {
      res.writeHead(200, { "Content-Type": type });
      res.end(body);
    };
    if (req.url === "/feed") send("application/rss+xml", `<rss><channel><link>${host}/home</link><item/></channel></rss>`);
    else if (req.url === "/home") send("text/html", '<link rel="apple-touch-icon" href="/icon.png">');
    else if (req.url === "/icon.png") send("image/png", png);
    else if (req.url === "/bare") send("application/rss+xml", "<rss><channel><item/></channel></rss>");
    else {
      res.writeHead(404);
      res.end();
    }
  });
  site.listen(0, "127.0.0.1");
  await once(site, "listening");
  const origin = `http://127.0.0.1:${site.address().port}`;
  const connectors = {
    rss_ok: { kind: "rss", config: { url: `${origin}/feed` } },
    rss_bare: { kind: "rss", config: { url: `${origin}/bare` } },
    rss_outside: { kind: "rss", config: { url: `${origin}/feed` }, corpus_id: "private-corpus" },
    other_kind: { kind: "webhook", config: { url: `${origin}/feed` } },
  };
  let ownerReads = 0;
  const upstream = http.createServer((req, res) => {
    if (req.method === "POST" && req.url === "/v0/connectors/rss_ok/disable") {
      req.resume();
      delete connectors.rss_ok;
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end("{}");
    }
    const id = req.url.match(/^\/v0\/connectors\/([\w-]+)$/)?.[1];
    if (id === "rss_ok") ownerReads++;
    const found = id && connectors[id];
    res.writeHead(found ? 200 : 404, { "Content-Type": "application/json" });
    res.end(
      JSON.stringify(
        found
          ? { connector_id: id, corpus_id: "demo", source_namespace: "Example news", ...found }
          : { code: "not_found", message: "Not found" },
      ),
    );
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
    site.close();
  });
  const base = await startDemo(t, upstream.address().port, {
    DEMO_FEED_PRIVATE_ORIGINS: origin,
  });
  const logo = await fetch(`${base}/demo/sources/logo/rss_ok`);
  assert.equal(logo.status, 200);
  assert.equal(logo.headers.get("content-type"), "image/png");
  assert.equal(logo.headers.get("x-content-type-options"), "nosniff");
  assert.match(logo.headers.get("content-security-policy"), /default-src 'none'.*sandbox.*frame-ancestors 'none'/);
  assert.match(logo.headers.get("cache-control"), /^private/);
  assert.deepEqual(Buffer.from(await logo.arrayBuffer()), png);
  // A second request is served from the cache, without fetching the site again.
  const fetched = hits.length;
  assert.equal((await fetch(`${base}/demo/sources/logo/rss_ok`)).status, 200);
  assert.equal(hits.length, fetched);
  assert.equal(ownerReads, 1);
  const disabled = await fetch(`${base}/v0/connectors/rss_ok/disable`, {
    method: "POST",
    headers: { Origin: base, "Content-Type": "application/json" },
    body: "{}",
  });
  assert.equal(disabled.status, 200);
  assert.equal((await fetch(`${base}/demo/sources/logo/rss_ok`)).status, 404);
  assert.equal(ownerReads, 3, "the mutation and the next logo read both recheck ownership");
  // Another corpus, another kind, an unknown connector and a site without an
  // icon all answer 404.
  for (const id of ["rss_outside", "other_kind", "missing", "rss_bare"])
    assert.equal((await fetch(`${base}/demo/sources/logo/${id}`)).status, 404, id);
  // A site without an icon is not asked again by the browser for an hour.
  const bare = await fetch(`${base}/demo/sources/logo/rss_bare`);
  assert.equal(bare.headers.get("cache-control"), "private, max-age=3600");
});

test("the Veille feed scans the catalog, relays live Records newest first and never exposes the key", async (t) => {
  const records = {
    rec_rss: { namespace: "wire", version: "v_rss" },
    rec_hand: { namespace: "web-demo", version: "v_hand" },
    rec_gone: { namespace: "wire", version: "v_gone", withdrawn: true },
    rec_other: { namespace: "wire", version: "v_other", corpus: "private" },
  };
  const text = (key, role, value, extra = {}) => ({
    key,
    role,
    content: { kind: "text", text: value },
    ...extra,
  });
  const versions = {
    v_rss: {
      accepted_at: "2026-09-28T07:00:00Z",
      manifest: {
        parts: [
          text("title", "title", "Feed headline"),
          text("body", "body", "Body   of the\narticle"),
          text("body_html", "source_html", "<p>Body</p>", {
            parent_key: "body",
          }),
        ],
      },
      extensions: {
        "connector.rss": {
          schema_version: "1",
          data: {
            item: {
              published: "2026-09-01T08:00:00Z",
              link: "https://news.example.org/headline",
            },
          },
        },
      },
    },
    // A corrected article whose feed gives a link that is not a web address.
    v_rss2: {
      accepted_at: "2026-09-29T10:02:00Z",
      manifest: {
        parts: [
          text("title", "title", "Feed headline, corrected"),
          text("body", "body", "Corrected body"),
        ],
      },
      extensions: {
        "connector.rss": {
          schema_version: "1",
          data: { item: { link: "javascript:alert(1)" } },
        },
      },
    },
    v_hand: {
      accepted_at: "2026-09-28T06:00:00Z",
      manifest: { parts: [text("text", "body", "Pasted note\nSecond line")] },
    },
    v_new: {
      accepted_at: "2026-09-29T09:59:59Z",
      manifest: { parts: [text("text", "body", "Fresh arrival\nIts excerpt")] },
    },
  };
  const seen = [];
  let stream;
  const streamOpened = Promise.withResolvers();
  const upstream = http.createServer((req, res) => {
    seen.push({ url: req.url, auth: req.headers.authorization });
    const url = new URL(req.url, "http://x");
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (url.pathname === "/v0/changes/stream") {
      assert.equal(url.searchParams.get("cursor"), "c0");
      assert.equal(url.searchParams.get("corpus_id"), "demo");
      res.writeHead(200, { "Content-Type": "text/event-stream" });
      res.write(": resumed\n\n");
      stream = res;
      streamOpened.resolve();
      return;
    }
    if (url.pathname === "/v0/changes")
      return json(200, { items: [], next_cursor: "c0", has_more: false });
    if (url.pathname === "/v0/records") {
      assert.equal(url.searchParams.get("corpus_id"), "demo");
      // Newest first, so a restart keeps the latest articles.
      assert.equal(url.searchParams.get("order"), "accepted_at_desc");
      return json(200, {
        items: Object.keys(records).map((record_id) => ({ record_id })),
      });
    }
    const match = url.pathname.match(
      /^\/v0\/records\/(\w+)(?:\/versions\/(\w+))?$/,
    );
    const record = match && records[match[1]];
    if (!record) return json(404, { code: "not_found" });
    if (match[2])
      return json(200, {
        record_id: match[1],
        version_id: match[2],
        ...versions[match[2]],
      });
    json(200, {
      record_id: match[1],
      source: {
        corpus_id: record.corpus || "demo",
        namespace: record.namespace,
        record_key: match[1],
      },
      withdrawn: !!record.withdrawn,
      current_version_id: record.version,
    });
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port);

  const snapshot = await (await fetch(base + "/demo/feed")).json();
  assert.deepEqual(
    snapshot.items.map((item) => item.record_id),
    ["rec_rss", "rec_hand"],
    "withdrawn and out-of-corpus Records stay out; newest arrival first",
  );
  // A catalog scan, as after a restart, dates items by their Version's
  // acceptance, not by the source's publication date.
  assert.deepEqual(snapshot.items[0], {
    record_id: "rec_rss",
    version_id: "v_rss",
    corpus_id: "demo",
    namespace: "wire",
    title: "Feed headline",
    excerpt: "Body of the article",
    received_at: "2026-09-28T07:00:00.000Z",
    published_at: "2026-09-01T08:00:00.000Z",
    link: "https://news.example.org/headline",
  });
  assert.equal(snapshot.items[1].title, "Pasted note");
  assert.equal(snapshot.items[1].excerpt, "Second line");
  assert.ok(seen.every((r) => r.auth === "Bearer fixture-server-key"));

  // Live: a Record event reaches subscribers as a hydrated item.
  const controller = new AbortController();
  t.after(() => controller.abort());
  const live = await fetch(base + "/demo/feed/stream", {
    signal: controller.signal,
  });
  assert.equal(live.status, 200);
  assert.match(live.headers.get("content-type"), /^text\/event-stream/);
  const reader = live.body.getReader();
  const decoder = new TextDecoder();
  let received = "";
  const until = async (pattern) => {
    while (!pattern.test(received)) {
      const { value, done } = await reader.read();
      assert.ok(!done, "stream closed");
      received += decoder.decode(value, { stream: true });
    }
  };
  await streamOpened.promise;
  records.rec_new = { namespace: "web-demo", version: "v_new" };
  const change = (id, cursor) =>
    stream.write(
      `id: ${cursor}\nevent: change\ndata: ${JSON.stringify({
        event_id: cursor,
        type: "record.materialized",
        schema_version: "1",
        occurred_at: "2026-09-29T10:00:00Z",
        resource: { kind: "record", id, corpus_id: "demo" },
        cursor,
      })}\n\n`,
    );
  change("rec_new", "c1");
  await until(/event: item\ndata: [^\n]*"rec_new"/);
  const after = await (await fetch(base + "/demo/feed")).json();
  assert.equal(after.items[0].record_id, "rec_new");
  assert.equal(
    after.items[0].received_at,
    "2026-09-29T09:59:59.000Z",
    "the Version's acceptance, not the event's occurred_at",
  );
  assert.equal(after.items[0].title, "Fresh arrival");
  assert.equal(after.items[0].excerpt, "Its excerpt");
  assert.equal(after.items[0].updated_at, undefined, "a first Version");

  // A new Version with the same title and text (a feed re-dating its items)
  // is not a correction.
  versions.v_new2 = { ...versions.v_new, accepted_at: "2026-09-29T10:05:00Z" };
  records.rec_new.version = "v_new2";
  change("rec_new", "c1a");
  await until(/event: item\ndata: [^\n]*"v_new2"/);
  const redated = (await (await fetch(base + "/demo/feed")).json()).items[0];
  assert.equal(redated.version_id, "v_new2");
  assert.equal(redated.updated_at, undefined, "same text, no correction");

  // A new Version of a known article whose text changed is a correction,
  // dated by that Version's acceptance; a link that is not a web address is
  // dropped.
  records.rec_rss.version = "v_rss2";
  change("rec_rss", "c1b");
  await until(/event: item\ndata: [^\n]*"v_rss2"/);
  const corrected = (await (await fetch(base + "/demo/feed")).json()).items.find(
    (item) => item.record_id === "rec_rss",
  );
  assert.equal(corrected.title, "Feed headline, corrected");
  assert.equal(corrected.updated_at, "2026-09-29T10:02:00.000Z");
  assert.equal(corrected.previous_version_id, "v_rss", "the text it replaces");
  assert.equal(corrected.link, undefined);
  // Re-dating the corrected text keeps pointing at what the correction replaced.
  versions.v_rss3 = versions.v_rss2;
  records.rec_rss.version = "v_rss3";
  change("rec_rss", "c1c");
  await until(/event: item\ndata: [^\n]*"v_rss3"/);
  const kept = (await (await fetch(base + "/demo/feed")).json()).items.find(
    (item) => item.record_id === "rec_rss",
  );
  assert.equal(kept.previous_version_id, "v_rss");

  // A withdrawal removes the item for every reader.
  records.rec_hand.withdrawn = true;
  change("rec_hand", "c2");
  await until(/event: remove\ndata: \{"record_id":"rec_hand"\}/);
  const final = await (await fetch(base + "/demo/feed")).json();
  assert.deepEqual(
    final.items.map((item) => item.record_id),
    ["rec_new", "rec_rss"],
  );
  assert.ok(!received.includes("fixture-server-key"));
  assert.ok(!JSON.stringify(final).includes("fixture-server-key"));

  // An expired cursor mid-stream resynchronizes from the catalog, then
  // tells readers to reread the snapshot.
  const scans = seen.filter((r) => r.url.startsWith("/v0/records?")).length;
  stream.write(
    `event: stream_error\ndata: ${JSON.stringify({ code: "cursor_expired", message: "expired", retryable: false })}\n\n`,
  );
  stream.end();
  await until(/event: reset\n/);
  assert.equal(
    seen.filter((r) => r.url.startsWith("/v0/records?")).length,
    scans + 1,
  );
});

test("an older day of the feed is listed by date and day counts are cached", async (t) => {
  const seen = [];
  const record = (id, extra = {}) => ({
    record_id: id,
    source: { corpus_id: "demo", namespace: "wire", record_key: id },
    withdrawn: false,
    current_version_id: `v_${id}`,
    ...extra,
  });
  const upstream = http.createServer((req, res) => {
    const url = new URL(req.url, "http://x");
    seen.push(url);
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (url.pathname === "/v0/records/count") {
      const after = url.searchParams.get("accepted_after");
      const before = url.searchParams.get("accepted_before");
      if (!after && !before) return json(200, { count: 1234 });
      if (!after) return json(200, { count: before.startsWith("2026-10-02") ? 7 : 0 });
      return json(200, { count: after.startsWith("2026-10-03") ? 3 : 5 });
    }
    if (url.pathname === "/v0/records") {
      if (url.searchParams.get("page_cursor") === "stale")
        return json(409, { code: "cursor_scope_changed" });
      if (url.searchParams.get("page_cursor") === "broken")
        return json(200, { items: [record("broken")] });
      return json(200, {
        items: [
          record("old1"),
          record("gone", { withdrawn: true }),
          record("pending", { current_version_id: undefined }),
          record("old2"),
        ],
        next_page_cursor: "p2",
      });
    }
    const version = url.pathname.match(/^\/v0\/records\/(\w+)\/versions\/(\w+)$/);
    if (version?.[1] === "broken") return json(500, { code: "internal" });
    if (version)
      return json(200, {
        record_id: version[1],
        version_id: version[2],
        accepted_at: "2026-10-02T09:00:00Z",
        manifest: {
          parts: [{ key: "title", role: "title", content: { kind: "text", text: `Title ${version[1]}` } }],
        },
      });
    json(404, { code: "not_found" });
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port);

  // A day in the browser's time zone, newest first, from the page before.
  const after = "2026-10-02T00:00:00+02:00";
  const before = "2026-10-03T00:00:00+02:00";
  const day = new URLSearchParams({ after, before, cursor: "p1" });
  const page = await (await fetch(`${base}/demo/feed/page?${day}`)).json();
  const listed = seen.find((u) => u.pathname === "/v0/records");
  assert.deepEqual(Object.fromEntries(listed.searchParams), {
    corpus_id: "demo",
    order: "accepted_at_desc",
    accepted_after: after,
    accepted_before: before,
    limit: "40",
    page_cursor: "p1",
  });
  assert.deepEqual(
    page.items.map((item) => [item.record_id, item.title, item.received_at]),
    [
      ["old1", "Title old1", "2026-10-02T09:00:00.000Z"],
      ["old2", "Title old2", "2026-10-02T09:00:00.000Z"],
    ],
    "withdrawn Records and Records without a Version stay out, in listing order",
  );
  assert.equal(page.next_cursor, "p2");
  const stale = await fetch(`${base}/demo/feed/page?${new URLSearchParams({ after, before, cursor: "stale" })}`);
  assert.equal(stale.status, 409);
  // A Version that cannot be read now fails the page, to be retried, rather
  // than leave its Record out of a day the cursor has moved past.
  const broken = await fetch(`${base}/demo/feed/page?${new URLSearchParams({ after, before, cursor: "broken" })}`);
  assert.equal(broken.status, 503);
  for (const bad of [
    { after: "2026-10-02", before },
    { after: before, before: after },
    { after: "2026-10-02T00:00:00", before },
  ]) {
    const refused = await fetch(`${base}/demo/feed/page?${new URLSearchParams(bad)}`);
    assert.equal(refused.status, 422, JSON.stringify(bad));
  }

  // Counts: the total, one per day between the bounds, and what is older.
  const bounds = ["2026-10-04T00:00:00+02:00", "2026-10-03T00:00:00+02:00", "2026-10-02T00:00:00+02:00"].join(",");
  const counted = await (await fetch(`${base}/demo/feed/days?${new URLSearchParams({ bounds })}`)).json();
  assert.deepEqual({ ...counted, as_of: undefined }, { total: 1234, days: [3, 5], older: 7, as_of: undefined });
  assert.ok(!Number.isNaN(Date.parse(counted.as_of)));
  const calls = seen.filter((u) => u.pathname === "/v0/records/count").length;
  assert.equal(calls, 4);
  const again = await (await fetch(`${base}/demo/feed/days?${new URLSearchParams({ bounds })}`)).json();
  assert.deepEqual(again, counted, "a second reader within a minute shares the counts");
  assert.equal(seen.filter((u) => u.pathname === "/v0/records/count").length, calls);
  const reversed = await fetch(`${base}/demo/feed/days?${new URLSearchParams({ bounds: bounds.split(",").reverse().join(",") })}`);
  assert.equal(reversed.status, 422);
});

test("the Veille feed and Admin routes need the demo session", async (t) => {
  const seen = [];
  const upstream = http.createServer((req, res) => {
    seen.push(req.url);
    res.writeHead(500);
    res.end();
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port, {
    DEMO_PASSWORD: "fixture-demo-password",
  });
  for (const route of [
    "/demo/feed",
    "/demo/feed/stream",
    "/demo/feed/page",
    "/demo/feed/days",
    "/demo/admin",
    "/demo/admin/stream",
    "/demo/admin/documents/v/timeline",
    "/demo/admin/stats/steps",
    "/demo/admin/search-phases",
    "/demo/admin/history",
    "/demo/sources/logo/connector_any",
    "/demo/explore/records/rec_1/versions/ver_1/parts/image/content",
    "/demo/explore/facets?corpora=*&field=metadata.language&accuracy=fast",
  ]) {
    const response = await fetch(base + route);
    assert.equal(response.status, 401, route);
    assert.equal(response.headers.get("cache-control"), "no-store", route);
  }
  assert.deepEqual(seen, [], "nothing reaches the core without a session");
});

test("the Veille feed and the Admin tab explain a key without access", async (t) => {
  const upstream = http.createServer((req, res) => {
    res.writeHead(403, { "Content-Type": "application/json" });
    res.end(
      JSON.stringify({
        code: "forbidden",
        message: "forbidden",
        retryable: false,
      }),
    );
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port);
  const response = await fetch(base + "/demo/feed");
  assert.equal(response.status, 403);
  assert.match((await response.json()).message, /changements/);
  // The stream is refused too, so the browser retries instead of waiting.
  const stream = await fetch(base + "/demo/feed/stream", { signal: AbortSignal.timeout(3000) });
  assert.equal(stream.status, 403);
  await stream.body?.cancel();
  // The Admin tab says which right its key lacks.
  const admin = await fetch(base + "/demo/admin");
  assert.equal(admin.status, 403);
  assert.match((await admin.json()).message, /observability:read/);
  const phases = await fetch(base + "/demo/admin/search-phases");
  assert.equal(phases.status, 403);
  assert.match((await phases.json()).message, /observability:read/);
});

test("the Admin tab relays the demo corpus's documents live, fences timelines and stays read-only", async (t) => {
  const now = Date.now();
  const at = (ms) => new Date(now - ms).toISOString();
  const docs = [
    {
      version_id: "v_ready", record_id: "r1", corpus_id: "demo", source_namespace: "wire", record_key: "k1",
      title: "Ready", state: "retrieval_ready", is_current: true,
      steps: { accepted_at: at(9000), materialized_at: at(8900), segmented_at: at(8800), retrieval_ready_at: at(8700) },
    },
    {
      version_id: "v_other", record_id: "r2", corpus_id: "private", source_namespace: "wire", record_key: "k2",
      state: "received", is_current: true, steps: { accepted_at: at(5000) },
    },
  ];
  const seen = [];
  let stream;
  const streamOpened = Promise.withResolvers();
  const upstream = http.createServer((req, res) => {
    seen.push({ method: req.method, url: req.url, auth: req.headers.authorization });
    const url = new URL(req.url, "http://x");
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (url.pathname === "/v0/changes/stream") {
      res.writeHead(200, { "Content-Type": "text/event-stream" });
      res.write(": resumed\n\n");
      stream = res;
      streamOpened.resolve();
      return;
    }
    if (url.pathname === "/v0/changes")
      return json(200, { items: [], next_cursor: "c0", has_more: false });
    if (url.pathname === "/v0/records") return json(200, { items: [] });
    // The scan's second page is refused: the first one is kept.
    if (url.pathname === "/v0/admin/documents")
      return url.searchParams.get("page_cursor")
        ? json(422, { code: "invalid_cursor" })
        : json(200, { items: docs, next_page_cursor: "p2" });
    if (url.pathname === "/v0/admin/stats/steps")
      return json(200, {
        window: url.searchParams.get("window"), resolution_seconds: 900, from: at(3_600_000), to: at(0),
        items: [{ step: "accepted_to_searchable", summary: { count: 120, errors: 0, p95_ms: 1500 }, points: [] }],
      });
    const timeline = url.pathname.match(/^\/v0\/admin\/documents\/(\w+)\/timeline$/);
    if (timeline) {
      const doc = docs.find((d) => d.version_id === timeline[1]);
      return doc
        ? json(200, { document: doc, steps: [{ step: "accepted", at: doc.steps.accepted_at }] })
        : json(404, { code: "not_found" });
    }
    if (url.pathname === "/v0/admin/stats/plugins")
      return json(200, {
        window: url.searchParams.get("window"), resolution_seconds: 900, from: at(0), to: at(0), items: [],
      });
    json(404, { code: "not_found" });
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port);

  const snapshot = await (await fetch(base + "/demo/admin")).json();
  assert.deepEqual(snapshot.documents.map((d) => d.version_id), ["v_ready"], "only the demo corpus");
  assert.deepEqual(
    snapshot.documents[0].flow.map((c) => c.state),
    ["done", "done", "done", "run", "run"],
  );
  assert.equal(snapshot.stats.hours_of, "searchable", "the engine's step rollups count");
  assert.equal(snapshot.stats.per_minute, 2);
  assert.equal(snapshot.stats.searchable_p95_ms, 1500);

  // Live: a change in the demo corpus pushes the new document to the stream.
  const controller = new AbortController();
  t.after(() => controller.abort());
  const live = await fetch(base + "/demo/admin/stream", { signal: controller.signal });
  assert.equal(live.status, 200);
  const reader = live.body.getReader();
  const decoder = new TextDecoder();
  let received = "";
  const until = async (pattern) => {
    while (!pattern.test(received)) {
      const { value, done } = await reader.read();
      assert.ok(!done, "stream closed");
      received += decoder.decode(value, { stream: true });
    }
  };
  await streamOpened.promise;
  docs.unshift({
    version_id: "v_new", record_id: "r3", corpus_id: "demo", source_namespace: "web-demo", record_key: "k3",
    state: "received", is_current: true, steps: { accepted_at: at(0) },
  });
  stream.write(
    `id: c1\nevent: change\ndata: ${JSON.stringify({
      event_id: "c1", type: "record.accepted", schema_version: "1", occurred_at: at(0),
      resource: { kind: "record", id: "r3" }, cursor: "c1",
    })}\n\n`,
  );
  await until(/event: documents\ndata: [^\n]*"v_new"/);
  // The next step of that document is sent alone: only what changed.
  received = "";
  docs[0].steps.materialized_at = at(0);
  stream.write(
    `id: c2\nevent: change\ndata: ${JSON.stringify({
      event_id: "c2", type: "record.materialized", schema_version: "1", occurred_at: at(0),
      resource: { kind: "record", id: "r3" }, cursor: "c2",
    })}\n\n`,
  );
  await until(/event: documents\ndata: [^\n]*"materialized_at"[^\n]*\n/);
  assert.doesNotMatch(received, /"v_ready"/);

  // Timelines and rollups: fenced, relayed, never written.
  assert.equal((await fetch(base + "/demo/admin/documents/v_ready/timeline")).status, 200);
  for (const id of ["v_other", "v_unknown"])
    assert.equal((await fetch(base + `/demo/admin/documents/${id}/timeline`)).status, 404, id);
  const plugins = await fetch(base + "/demo/admin/stats/plugins?window=24h");
  assert.equal((await plugins.json()).window, "24h");
  assert.equal((await fetch(base + "/demo/admin/stats/plugins?window=1y")).status, 422);
  assert.equal((await fetch(base + "/demo/admin/stats/anything")).status, 404);
  const post = await fetch(base + "/demo/admin/stats/plugins", {
    method: "POST",
    headers: { Origin: base, "Content-Type": "application/json" },
    body: "{}",
  });
  assert.equal(post.status, 404);
  assert.ok(seen.every((r) => r.method === "GET"), "the Admin tab never writes to the core");
  assert.ok(seen.every((r) => r.auth === "Bearer fixture-server-key"));
  assert.ok(!received.includes("fixture-server-key"));
  assert.ok(!JSON.stringify(snapshot).includes("fixture-server-key"));
});

// A raw GET, so the test sees the bytes and headers on the wire.
const raw = (url, headers = {}) =>
  new Promise((resolve, reject) =>
    http
      .get(url, { headers }, (res) => {
        const chunks = [];
        res.on("data", (chunk) => chunks.push(chunk));
        res.on("end", () =>
          resolve({ status: res.statusCode, headers: res.headers, body: Buffer.concat(chunks) }),
        );
      })
      .on("error", reject),
  );
const decode = ({ headers, body }) =>
  headers["content-encoding"] === "br"
    ? zlib.brotliDecompressSync(body)
    : headers["content-encoding"] === "gzip"
      ? zlib.gunzipSync(body)
      : body;

test("answers are compressed, revalidated with an ETag and say what they waited on in the core", async (t) => {
  const items = Array.from({ length: 50 }, (_, i) => ({
    connector_id: `c${i}`,
    corpus_id: "demo",
    kind: "rss",
    source_namespace: `Source ${i}`,
    enabled: true,
  }));
  const upstream = http.createServer((req, res) => {
    res.writeHead(200, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ items }));
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port);
  for (const coding of ["br", "gzip"]) {
    // The session checks the demo corpus exists, so the read just after it
    // makes its own call only.
    await fetch(`${base}/demo/session`);
    const first = await raw(`${base}/v0/connectors`, { "Accept-Encoding": coding });
    assert.equal(first.status, 200);
    assert.equal(first.headers["content-encoding"], coding);
    assert.match(first.headers.etag, /^W\/"[^"]+"$/);
    assert.equal(first.headers.vary, "Accept-Encoding");
    assert.deepEqual(JSON.parse(decode(first)).items, items);
    assert.equal(first.headers["cache-control"], "private, no-cache");
    assert.match(first.headers["server-timing"], /^core;dur=[\d.]+;desc="1 call"$/);
    // The same answer read again is a 304 without a body.
    const again = await raw(`${base}/v0/connectors`, {
      "Accept-Encoding": coding === "br" ? "gzip" : "identity",
      "If-None-Match": first.headers.etag.replace(/^W\//, ""),
    });
    assert.equal(again.status, 304);
    assert.equal(again.headers.vary, "Accept-Encoding");
    assert.equal(again.headers.etag, first.headers.etag);
    assert.equal(again.body.length, 0);
  }
  // A coding the client refuses (q=0) is never chosen.
  const refused = await raw(`${base}/v0/connectors`, { "Accept-Encoding": "br;q=0, gzip" });
  assert.equal(refused.headers["content-encoding"], "gzip");
  // Without Accept-Encoding the answer is plain; errors are never stored.
  const plain = await raw(`${base}/v0/connectors`);
  assert.equal(plain.headers["content-encoding"], undefined);
  assert.deepEqual(JSON.parse(plain.body).items, items);
  const missing = await raw(`${base}/demo/unknown`);
  assert.equal(missing.headers["cache-control"], "no-store");

  // The built bundle, when present (npm run build runs before npm test).
  const index = new URL("../dist/index.html", import.meta.url);
  if (!existsSync(index)) return t.diagnostic("dist/ missing: run npm run build to check the bundle");
  const script = readFileSync(index, "utf8").match(/src="(\/assets\/[^"]+\.js)"/)[1];
  const asset = await raw(base + script, { "Accept-Encoding": "br, gzip" });
  assert.equal(asset.headers["content-encoding"], "br");
  assert.equal(asset.headers["cache-control"], "public,max-age=31536000,immutable");
  assert.deepEqual(decode(asset), readFileSync(new URL("../dist" + script, import.meta.url)));
  assert.ok(asset.body.length < decode(asset).length / 3);
  // The build compressed it once (vite.config.ts): every demo start sends those
  // bytes instead of spending seconds of CPU compressing the bundle again.
  assert.deepEqual(asset.body, readFileSync(new URL("../dist" + script + ".br", import.meta.url)));
  const gzipped = await raw(base + script, { "Accept-Encoding": "gzip" });
  assert.deepEqual(gzipped.body, readFileSync(new URL("../dist" + script + ".gz", import.meta.url)));
  // Those forms answer through Accept-Encoding only, never as files of their own.
  assert.equal((await raw(base + script + ".br")).status, 404);
});

test("the demo's numbers count every article of the corpus, beyond the feed's latest 300", async (t) => {
  const { fakeCore } = await import("../scripts/fake-core.mjs");
  const now = Date.now();
  const HOUR = 3600000;
  const DAY = 24 * HOUR;
  // The feed's own scan reads the newest 1,000 articles and keeps 300; only
  // the index reads the 120 older ones, their hours and their titles.
  const core = fakeCore({
    records: [
      ...Array.from({ length: 1000 }, (_, i) => ({
        id: `new${i}`,
        namespace: "Dépêches exemple",
        at: now - (i + 1) * 60000,
        title: `Marché de Noël : étape ${i}`,
      })),
      ...Array.from({ length: 120 }, (_, i) => ({
        id: `old${i}`,
        namespace: "Revue technique",
        at: now - 3 * DAY - (i + 1) * 60000,
        title: `Archives municipales : lot ${i}`,
      })),
    ],
    alerts: [
      ["sub_arch", "Archives", ["archives"]],
      ["sub_new", "Volcans", ["volcan"]],
    ],
  });
  core.server.listen(0, "127.0.0.1");
  await once(core.server, "listening");
  t.after(() => {
    core.server.closeAllConnections();
    core.server.close();
  });
  const iso = (time) => new Date(time).toISOString();
  // The demo noted when it created sub_new; sub_arch was there before it.
  const dir = await mkdtemp(join(tmpdir(), "quivr-demo-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const state = join(dir, "state.json");
  await writeFile(state, JSON.stringify({ created: { sub_new: iso(now - DAY) } }));
  const base = await startDemo(t, core.server.address().port, {
    DEMO_STATE_FILE: state,
  });
  // Today and the three days before, newest first.
  const bounds = [iso(now + HOUR), iso(now - DAY), iso(now - 4 * DAY)];
  const stats = async (body) => {
    const response = await fetch(`${base}/demo/feed/stats`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Origin: base },
      body: JSON.stringify(body),
    });
    return { status: response.status, data: await response.json() };
  };
  const get = async (path) => (await fetch(base + path)).json();
  // Waits until the facade's answer holds, up to a deadline.
  async function until(read, holds, what) {
    const deadline = Date.now() + 5000;
    for (;;) {
      const value = await read();
      if (holds(value)) return value;
      if (Date.now() > deadline) assert.fail(`${what}: ${JSON.stringify(value)}`);
      await delay(25);
    }
  }

  assert.equal((await get("/demo/feed")).items.length, 300);
  const all = await until(() => stats({ buckets: bounds }).then((r) => r.data), (d) => !d.building, "index built");
  assert.deepEqual(
    { total: all.total, buckets: all.buckets, sources: all.sources, alerts: all.alerts, any: all.any_alert },
    {
      total: 1120,
      buckets: [1000, 120],
      sources: { "Dépêches exemple": 1000, "Revue technique": 120 },
      alerts: { sub_arch: 120 },
      any: 120,
    },
  );
  // A picked source narrows the total and the bars, not its own menu.
  const picked = (await stats({ buckets: bounds, sources: ["Revue technique"] })).data;
  assert.deepEqual([picked.total, picked.buckets, picked.sources], [120, [0, 120], all.sources]);
  // Cached counts do not reload data; corpus-existence checks may still reach the core.
  const dataCalls = () => Object.fromEntries(
    Object.entries(core.calls()).filter(([route]) => route !== "/v0/corpora/demo"),
  );
  const calls = dataCalls();
  // Force corpus revalidation without waiting for its cache to expire.
  await get("/demo/session");
  await stats({ buckets: bounds, alerts: ["sub_arch"] });
  assert.deepEqual(dataCalls(), calls);

  // Topics come from every title of the period, the older ones included.
  const period = new URLSearchParams({ after: bounds[2], before: bounds[0] });
  const topics = await until(() => get(`/demo/feed/topics?${period}`), (d) => !d.building, "titles read");
  assert.deepEqual(topics.items.find((x) => x.label === "Archives"), { label: "Archives", count: 120 });
  period.append("source", "Dépêches exemple");
  const narrowed = await get(`/demo/feed/topics?${period}`);
  assert.equal(narrowed.items.some((x) => x.label === "Archives"), false);

  // The Sources page's numbers, and the alerts' catches dated by the index.
  const sources = await get(`/demo/sources/stats?bounds=${bounds.join(",")}`);
  assert.deepEqual(sources.sources["Revue technique"].days, [0, 120]);
  assert.deepEqual(
    [sources.sources["Revue technique"].all, sources.sources["Revue technique"].caught],
    [120, 120],
  );
  const alerts = await get("/demo/alerts");
  assert.equal(Object.keys(alerts.dated.records).length, 120);
  assert.deepEqual(alerts.dated.namespaces, ["Revue technique"]);
  // Arrivals count from the oldest article indexed, or from when the demo
  // created the alert.
  assert.equal(alerts.dated.oldest, iso(now - 3 * DAY - 120 * 60000));
  const arrived = Object.fromEntries(alerts.items.map((a) => [a.alert_id, a.arrived]));
  assert.deepEqual(arrived, { sub_arch: 1120, sub_new: 1000 });

  // A correction moves an older article to today; a withdrawal removes one.
  core.correct("old0", "Archives municipales : lot corrigé");
  await until(() => stats({ buckets: bounds }).then((r) => r.data.buckets), (b) => b[0] === 1001, "corrected");
  core.withdraw("new0");
  const after = await until(() => stats({ buckets: bounds }).then((r) => r.data), (d) => d.total === 1119, "withdrawn");
  assert.deepEqual(after.buckets, [1000, 119]);

  for (const bad of [{ buckets: [...bounds].reverse() }, { read: "some" }, { sources: "Revue technique" }])
    assert.equal((await stats(bad)).status, 422, JSON.stringify(bad));
  assert.equal((await fetch(`${base}/demo/feed/topics`)).status, 422);
  // Topics cover a week or a day: a longer period would read too many titles.
  const long = new URLSearchParams({ after: iso(now - 9 * DAY), before: iso(now) });
  assert.equal((await fetch(`${base}/demo/feed/topics?${long}`)).status, 422);
});

test("the corpora the demo reads: search, feed and Explorer span them, any other is refused", async (t) => {
  // Two corpora read (demo, wires), one not (private). wires maps its own
  // filterable field, desk; the demo corpus maps none.
  const corpora = {
    demo: { corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } },
    wires: {
      corpus_id: "wires",
      name: "Dépêches",
      effective_retrieval: {
        fields: [
          { name: "desk", type: "string", source_pointer: "/extensions/wire.item/data/desk", roles: ["filter"] },
          { name: "slug", type: "string", source_pointer: "/extensions/wire.item/data/slug", roles: ["search"] },
        ],
      },
    },
  };
  const records = {
    rec_note: { corpus: "demo", version: "v_note", at: "2026-10-05T08:00:00Z", text: "Port : note du matin", language: "fr" },
    rec_wire: { corpus: "wires", version: "v_wire2", at: "2026-10-05T09:00:00Z", text: "Port reopens", language: "en", desk: "economy", blobs: ["blob_1"] },
    rec_secret: { corpus: "private", version: "v_secret", at: "2026-10-05T10:00:00Z", text: "Hidden" },
  };
  const version = (id, r, text = r.text) => ({
    record_id: id,
    version_id: r.version,
    accepted_at: r.at,
    manifest: { parts: [{ key: "title", role: "title", content: { kind: "text", text } }] },
    extensions: {
      "quivr.metadata": { schema_version: "1", data: { language: r.language } },
      ...(r.desk ? { "wire.item": { schema_version: "1", data: { desk: r.desk } } } : {}),
    },
    provenance: { source_blob_ids: r.blobs || [] },
  });
  const listings = [];
  const searches = [];
  const counts = [];
  const upstream = http.createServer(async (req, res) => {
    const url = new URL(req.url, "http://x");
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (url.pathname === "/v0/changes/stream") {
      // The second corpus's change stream is down: its feed is not live.
      if (url.searchParams.get("corpus_id") === "wires") return json(503, { code: "unavailable" });
      res.writeHead(200, { "Content-Type": "text/event-stream" });
      res.write(": live\n\n");
      return;
    }
    if (url.pathname === "/v0/changes") return json(200, { items: [], next_cursor: "c0", has_more: false });
    if (url.pathname === "/v0/search") {
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      const asked = JSON.parse(Buffer.concat(chunks).toString("utf8"));
      searches.push(asked);
      // Two passages of one document, then another; a desk filter keeps the
      // wire alone, as the demo corpus has no desk.
      const hit = (record_id, version_id, rank) => ({ record_id, version_id, rank });
      const desk = asked.filter?.metadata?.some((p) => p.field === "desk");
      return json(200, {
        items: [...(desk ? [] : [hit("rec_note", "v_note", 3)]), hit("rec_wire", "v_wire2", 1), hit("rec_wire", "v_wire2", 2)],
        ...(desk ? { excluded_corpora: [{ corpus_id: "demo", fields: ["desk"] }] } : {}),
        retrieval_profile: { name: "default", version: "v" },
      });
    }
    if (url.pathname === "/v0/facets") {
      // One desk value; the demo corpus lacks desk, when it is filtered on.
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      const body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
      counts.push(body);
      const desk = body.filter?.metadata?.some((p) => p.field === "desk");
      return json(200, {
        items: body.fields.map(({ field }) => ({ field, buckets: field === "desk" ? [{ value: "economy", count: 1 }] : [] })),
        ...(body.accuracy === "fast" ? { approximate: true } : {}),
        ...(desk && body.corpus_ids.includes("demo") ? { excluded_corpora: [{ corpus_id: "demo", fields: ["desk"] }] } : {}),
      });
    }
    if (url.pathname === "/v0/corpora") return json(200, { items: Object.values(corpora) });
    const corpus = url.pathname.match(/^\/v0\/corpora\/(\w+)$/);
    if (corpus) return corpora[corpus[1]] ? json(200, corpora[corpus[1]]) : json(404, { code: "not_found" });
    if (url.pathname === "/v0/blobs/blob_1")
      return json(200, { blob_id: "blob_1", size_bytes: 2048, sha256: "ab".repeat(32), media_type: "application/xml" });
    // Records accepted within the asked bounds, if any.
    const after = Date.parse(url.searchParams.get("accepted_after") || "") || -Infinity;
    const before = Date.parse(url.searchParams.get("accepted_before") || "") || Infinity;
    const within = (r) => Date.parse(r.at) >= after && Date.parse(r.at) < before;
    if (url.pathname === "/v0/records/count") {
      const corpus = url.searchParams.get("corpus_id");
      return json(200, { count: Object.values(records).filter((r) => r.corpus === corpus && within(r)).length });
    }
    if (url.pathname === "/v0/records") {
      listings.push(Object.fromEntries(url.searchParams));
      const asked = (url.searchParams.get("corpus_ids") || url.searchParams.get("corpus_id")).split(",");
      const filtered = url.searchParams.has("metadata");
      return json(200, {
        items: Object.entries(records)
          .filter(([, r]) => asked.includes(r.corpus) && within(r) && (!filtered || r.corpus !== "demo"))
          .sort(([, a], [, b]) => b.at.localeCompare(a.at))
          .map(([record_id, r]) => ({
            record_id,
            source: { corpus_id: r.corpus, namespace: "wire", record_key: record_id },
            withdrawn: false,
            current_version_id: r.version,
          })),
        ...(filtered && asked.includes("demo") ? { excluded_corpora: [{ corpus_id: "demo", fields: ["desk"] }] } : {}),
      });
    }
    const match = url.pathname.match(/^\/v0\/records\/(\w+)(?:\/versions\/(\w+))?$/);
    const record = match && records[match[1]];
    if (!record) return json(404, { code: "not_found" });
    if (match[2] === "v_wire1") return json(200, version(match[1], { ...record, version: "v_wire1", at: "2026-10-05T07:00:00Z" }, "Port closed"));
    if (match[2]) return json(200, version(match[1], record));
    json(200, {
      record_id: match[1],
      source: { corpus_id: record.corpus, namespace: "wire", record_key: match[1] },
      withdrawn: false,
      current_version_id: record.version,
    });
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port, { QUIVR_DEMO_CORPORA: "Dépêches" });
  const get = async (path) => {
    const response = await fetch(base + path);
    return { status: response.status, data: await response.json() };
  };

  // The corpora read, with the common fields and each one's filterable own fields.
  const listed = (await get("/demo/corpora?counts=wait")).data.items;
  assert.deepEqual(listed.map((c) => [c.corpus_id, c.name, c.demo]), [["demo", "Espace démo", true], ["wires", "Dépêches", false]]);
  assert.ok(listed[1].common.some((f) => f.name === "metadata.language"));
  assert.deepEqual(listed[1].own.map((f) => f.name), ["desk"]);
  // Each with how many documents it holds, for the Explorer's corpus switcher.
  assert.deepEqual(listed.map((c) => c.documents), [1, 1]);

  // Search spans the corpora read; one more corpus is refused before the core.
  const search = (corpus_ids) =>
    fetch(base + "/v0/search", {
      method: "POST",
      headers: { "Content-Type": "application/json", Origin: base },
      body: JSON.stringify({ query: "port", mode: "lexical", limit: 10, corpus_ids }),
    });
  assert.equal((await search(["demo", "wires"])).status, 200);
  assert.equal((await search(["wires", "private"])).status, 403);
  assert.deepEqual(searches.map((s) => s.corpus_ids), [["demo", "wires"]]);

  // The Explorer lists newest first with the predicates as sent, each row with
  // its fields' values, and relays the corpora a field excluded.
  const predicates = [{ field: "desk", any_of: ["economy"] }];
  const page = await get(`/demo/explore?corpora=demo,wires&metadata=${encodeURIComponent(JSON.stringify(predicates))}`);
  assert.equal(page.status, 200);
  assert.deepEqual(listings.at(-1), {
    corpus_ids: "demo,wires",
    order: "accepted_at_desc",
    limit: "25",
    metadata: JSON.stringify(predicates),
  });
  assert.deepEqual(page.data.items.map((i) => [i.record_id, i.corpus_id, i.metadata]), [
    ["rec_wire", "wires", { "metadata.language": ["en"], desk: ["economy"] }],
  ]);
  assert.deepEqual(page.data.excluded_corpora, [{ corpus_id: "demo", fields: ["desk"] }]);
  // A text searches the same corpora under the same predicates, relaying
  // the exclusions; its documents come one row each, in rank order.
  const found = await get(`/demo/explore?corpora=demo,wires&q=port&metadata=${encodeURIComponent(JSON.stringify(predicates))}`);
  assert.deepEqual(searches.at(-1), {
    query: "port",
    corpus_ids: ["demo", "wires"],
    limit: 50,
    filter: { metadata: predicates },
  });
  assert.deepEqual(found.data.items.map((i) => i.record_id), ["rec_wire"]);
  assert.deepEqual(found.data.excluded_corpora, [{ corpus_id: "demo", fields: ["desk"] }]);
  const ranked = await get("/demo/explore?corpora=demo,wires&q=port");
  assert.deepEqual(ranked.data.items.map((i) => [i.record_id, i.corpus_id, i.version]), [
    ["rec_wire", "wires", 1],
    ["rec_note", "demo", 1],
  ]);
  // Explicit ?modality=image flows through /demo/explore to POST /v0/search with filter.modalities.
  const imgSearch = await get("/demo/explore?corpora=demo,wires&q=port&modality=image");
  assert.equal(imgSearch.status, 200);
  assert.deepEqual(searches.at(-1), {
    query: "port",
    corpus_ids: ["demo", "wires"],
    limit: 50,
    filter: { modalities: ["image"] },
  });
  assert.equal((await get("/demo/explore?corpora=demo&modality=video")).status, 422);
  // The engine counts the facets under the same corpora and predicates, and
  // its exclusions are relayed. A corpus's own fields are counted only when it
  // is picked alone, and a field's own filter is left out of its count.
  const filtered = `metadata=${encodeURIComponent(JSON.stringify(predicates))}`;
  const both = await get(`/demo/explore/facets?corpora=demo,wires&${filtered}`);
  assert.deepEqual(both.data.excluded_corpora, [{ corpus_id: "demo", fields: ["desk"] }]);
  const alone = await get(`/demo/explore/facets?corpora=wires&${filtered}`);
  // The counts of one view run concurrently: compared in any order.
  const asked = (b) => JSON.stringify([b.corpus_ids, b.filter?.metadata, b.fields.map((f) => f.field).filter((f) => !f.startsWith("metadata."))]);
  assert.deepEqual(
    counts.map(asked).sort(),
    [
      [["demo", "wires"], predicates, []],
      [["wires"], predicates, []],
      [["wires"], undefined, ["desk"]],
    ]
      .map((x) => JSON.stringify(x))
      .sort(),
  );
  assert.deepEqual(counts.find((b) => b.corpus_ids.length === 2).fields.find((f) => f.field === "metadata.published_at"), {
    field: "metadata.published_at",
    limit: 100,
    interval: "month",
  });
  assert.deepEqual(alone.data.fields.find((f) => f.field === "desk"), {
    field: "desk",
    type: "string",
    values: [{ value: "economy", count: 1 }],
  });
  const batchPath = "/demo/explore/facets?corpora=wires&fields=metadata.language,metadata.subjects,metadata.country&accuracy=fast";
  const batchFields = ["metadata.language", "metadata.subjects", "metadata.country"];
  const countsBeforeBatch = counts.length;
  const batch = await fetch(base + batchPath);
  assert.equal(batch.status, 200);
  assert.equal(batch.headers.get("cache-control"), "private, no-cache");
  assert.equal(batch.headers.get("vary"), "Accept-Encoding, Cookie");
  const sample = await batch.json();
  assert.equal(sample.approximate, true);
  assert.deepEqual(sample.fields.map((f) => f.field), batchFields);
  const countsAfterBatch = counts.length;
  assert.equal(countsAfterBatch - countsBeforeBatch, 1);
  assert.deepEqual(counts[countsBeforeBatch].fields.map((f) => f.field), batchFields);
  const etag = batch.headers.get("etag");
  assert.match(etag, /^W\//);
  const revalidated = await fetch(base + batchPath, { headers: { "If-None-Match": etag } });
  assert.equal(revalidated.status, 304);
  assert.equal(revalidated.headers.get("cache-control"), "private, no-cache");
  assert.equal(revalidated.headers.get("vary"), "Accept-Encoding, Cookie");
  assert.equal(counts.length, countsAfterBatch);
  for (const path of [batchPath.replace("accuracy=fast", "accuracy=exact"), `${batchPath}&${filtered}`]) {
    const response = await fetch(base + path);
    assert.equal(response.status, 200);
    assert.equal(response.headers.get("cache-control"), "no-store");
  }
  for (const path of [
    "/demo/explore?corpora=private",
    "/demo/explore/facets?corpora=wires,private",
    "/demo/feed?corpora=demo,private",
  ])
    assert.equal((await get(path)).status, 403, path);
  assert.equal((await get(`/demo/explore?metadata=${encodeURIComponent('[{"field":"Bad"}]')}`)).status, 422);

  // One document: its current Version, the Versions the demo read, its
  // corpus's fields and its source files described. Others are not found.
  assert.equal((await get("/v0/records/rec_wire/versions/v_wire1")).status, 200);
  const doc = await get("/demo/explore/records/rec_wire");
  assert.equal(doc.data.version.version_id, "v_wire2");
  assert.deepEqual(doc.data.versions.map((v) => v.version_id), ["v_wire2", "v_wire1"]);
  assert.equal(doc.data.corpus.corpus_id, "wires");
  assert.deepEqual(doc.data.blobs.map((b) => b.media_type), ["application/xml"]);
  assert.equal((await get("/demo/explore/records/rec_secret")).status, 404);
  assert.equal((await get("/v0/records/rec_secret")).status, 404);

  // The feed merges the corpora picked, newest first.
  const feed = await get("/demo/feed?corpora=demo,wires");
  assert.deepEqual(feed.data.items.map((i) => [i.record_id, i.corpus_id]), [["rec_wire", "wires"], ["rec_note", "demo"]]);
  assert.deepEqual((await get("/demo/feed")).data.items.map((i) => i.record_id), ["rec_note"]);
  // Its numbers too: each corpus's day counts and index summed, one listing
  // for a day's page, and topics over both corpora's titles.
  const day = { after: "2026-10-05T00:00:00Z", before: "2026-10-06T00:00:00Z" };
  const days = await get(`/demo/feed/days?corpora=demo,wires&bounds=${day.before},${day.after}`);
  assert.deepEqual([days.data.total, days.data.days, days.data.older], [2, [2], 0]);
  const dayPage = await get(`/demo/feed/page?corpora=demo,wires&after=${day.after}&before=${day.before}`);
  assert.deepEqual(dayPage.data.items.map((i) => i.record_id), ["rec_wire", "rec_note"]);
  assert.equal(listings.at(-1).corpus_ids, "demo,wires");
  const stats = await fetch(base + "/demo/feed/stats?corpora=demo,wires", {
    method: "POST",
    headers: { "Content-Type": "application/json", Origin: base },
    body: JSON.stringify({ ...day, buckets: [day.before, day.after], read: "all" }),
  }).then((r) => r.json());
  assert.deepEqual([stats.total, stats.buckets, stats.sources.wire], [2, [2], 2]);
  const topics = await get(`/demo/feed/topics?corpora=demo,wires&after=${day.after}&before=${day.before}`);
  assert.ok(
    topics.data.items.some((topic) => topic.label.toLowerCase() === "port" && topic.count === 2),
    JSON.stringify(topics.data.items),
  );

  // The merged stream is live only when every corpus's feed is: the demo
  // corpus's alone goes live, both together stay off while one is down.
  const statusOf = async (path, wanted) => {
    const response = await fetch(base + path, { signal: AbortSignal.timeout(5000) });
    const reader = response.body.getReader();
    let text = "";
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) return undefined;
        text += new TextDecoder().decode(value);
        const statuses = [...text.matchAll(/event: status\ndata: (.*)\n/g)].map((m) => JSON.parse(m[1]).live);
        if (statuses.length && (wanted === undefined || statuses.includes(wanted))) return statuses.at(-1);
      }
    } finally {
      await reader.cancel();
    }
  };
  assert.equal(await statusOf("/demo/feed/stream", true), true);
  assert.equal(await statusOf("/demo/feed/stream?corpora=demo,wires"), false);

  // Another corpus is read, never written to: the page that asks reloads its session.
  const write = await fetch(base + "/v0/records", {
    method: "POST",
    headers: { "Content-Type": "application/json", Origin: base },
    body: JSON.stringify({ source: { corpus_id: "wires", namespace: "web-demo", record_key: "k" }, content: { kind: "text", text: "x" } }),
  });
  assert.equal(write.status, 409);
  assert.equal((await write.json()).code, "demo_corpus_changed");
});

test("after the engine's databases are reset, the demo forgets its corpora and finds them again", async (t) => {
  // The engine's corpora, renewed by each reset: the demo's own and one named "Archive".
  let generation = 1;
  const demoID = () => `demo-${generation}`;
  const listed = () => [
    { corpus_id: demoID(), name: "Espace démo" },
    { corpus_id: `archive-${generation}`, name: "Archive" },
  ];
  const known = (id) => listed().some((c) => c.corpus_id === id);
  // The change streams open, by corpus.
  const streams = new Map();
  const upstream = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString("utf8")) : {};
    const url = new URL(req.url, "http://core");
    const corpus = url.searchParams.get("corpus_id");
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    const gone = () => json(404, { code: "not_found", message: "Not found" });
    if (url.pathname === "/v0/corpora" && req.method === "POST") return json(201, { corpus_id: demoID(), name: body.name });
    if (url.pathname === "/v0/corpora") return json(200, { items: listed() });
    const one = url.pathname.match(/^\/v0\/corpora\/([\w-]+)$/);
    if (one) return known(one[1]) ? json(200, { ...listed().find((c) => c.corpus_id === one[1]), effective_retrieval: { fields: [] } }) : gone();
    if (url.pathname === "/v0/connectors" && req.method === "POST")
      return known(body.corpus_id) ? json(201, { connector_id: "connector_new", ...body }) : gone();
    if (corpus && !known(corpus)) return gone();
    if (url.pathname === "/v0/changes/stream") {
      res.writeHead(200, { "Content-Type": "text/event-stream" });
      res.write(": live\n\n");
      streams.set(corpus, res);
      res.on("close", () => streams.get(corpus) === res && streams.delete(corpus));
      return;
    }
    if (url.pathname === "/v0/changes") return json(200, { items: [], next_cursor: "c0", has_more: false });
    if (url.pathname === "/v0/records") return json(200, { items: [] });
    if (url.pathname === "/v0/records/count") return json(200, { count: 0 });
    if (url.pathname === "/v0/admin/documents") return json(200, { items: [] });
    gone();
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const { base, errors } = await spawnDemo(t, upstream.address().port, {
    QUIVR_DEMO_CORPORA: "Archive, corpus-from-before",
  });
  const until = async (what, done) => {
    for (const deadline = Date.now() + 3000; !done(); await delay(20))
      assert.ok(Date.now() < deadline, `timed out waiting for ${what}`);
  };
  const get = async (path) => (await fetch(base + path)).json();
  const addSource = (corpus_id) =>
    fetch(base + "/v0/connectors", {
      method: "POST",
      headers: { "Content-Type": "application/json", Origin: base },
      body: JSON.stringify({ corpus_id, kind: "fixture", source_namespace: "wire", config: {} }),
    });

  // One line at startup names the variable and the entry that matches no corpus.
  await until("the startup check", () => errors.length);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /^QUIVR_DEMO_CORPORA: .*"corpus-from-before"/);
  assert.doesNotMatch(errors[0], /Archive/);

  assert.equal((await get("/demo/session")).corpus_id, "demo-1");
  assert.deepEqual((await get("/demo/corpora")).items.map((c) => c.corpus_id), ["demo-1", "archive-1"]);
  // A browser follows the demo corpus's feed and its Admin tab.
  const follow = async (path) => {
    const response = await fetch(base + path);
    assert.equal(response.status, 200, path);
    assert.match(response.headers.get("content-type"), /^text\/event-stream/, path);
    return response.body.getReader();
  };
  const followed = [await follow("/demo/feed/stream"), await follow("/demo/admin/stream")];
  await until("the demo corpus's change stream", () => streams.has("demo-1"));

  // The databases are wiped while the demo runs; the page reloads. The demo
  // forgets the corpus, leaves its change stream and runs on new corpora,
  // the archive found by its name.
  generation = 2;
  assert.equal((await get("/demo/session")).corpus_id, "demo-2");
  await until("the old change stream to close", () => !streams.has("demo-1"));
  // The browser's streams of the old corpus end, so it reconnects to the new one.
  const ended = Promise.all(
    followed.map(async (stream) => {
      for (let read; !(read = await stream.read()).done; );
    }),
  );
  await Promise.race([
    ended,
    delay(3000, undefined, { ref: false }).then(() => assert.fail("a browser stream of the old corpus stayed open")),
  ]);
  assert.deepEqual((await get("/demo/corpora")).items.map((c) => c.corpus_id), ["demo-2", "archive-2"]);
  assert.equal((await addSource("demo-2")).status, 201);
  // A tab opened before the reset writes to its old corpus: it reloads.
  const stale = await addSource("demo-1");
  assert.equal(stale.status, 409);
  assert.equal((await stale.json()).code, "demo_corpus_changed");

  // Wiped again, a page left open writes first: the engine no longer has the
  // corpus, so the demo forgets it and the page reloads.
  generation = 3;
  const lost = await addSource("demo-2");
  assert.equal(lost.status, 409);
  assert.equal((await lost.json()).code, "demo_corpus_changed");
  assert.equal((await get("/demo/session")).corpus_id, "demo-3");
  assert.equal(errors.length, 1);
});

test("admin routes use QUIVR_ADMIN_URL and QUIVR_ADMIN_KEY when separated", async (t) => {
  const functionalSeen = [];
  const adminSeen = [];
  let allowFunctionalAdmin = false;
  const functional = http.createServer((req, res) => {
    functionalSeen.push({ url: req.url, auth: req.headers.authorization });
    if (!allowFunctionalAdmin && req.url.startsWith("/v0/admin")) {
      res.writeHead(404, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({ code: "not_found", message: "not found", retryable: false }));
    }
    res.writeHead(200, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ items: [] }));
  });
  const admin = http.createServer((req, res) => {
    adminSeen.push({ url: req.url, auth: req.headers.authorization });
    if (req.headers.authorization !== "Bearer fixture-admin-key") {
      res.writeHead(401, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({ code: "invalid_api_key", message: "invalid api key", retryable: false }));
    }
    res.writeHead(200, { "Content-Type": "application/json" });
    if (req.url === "/v0/admin/active-plugins") {
      return res.end(JSON.stringify({ items: [] }));
    }
    res.end(JSON.stringify({ items: [] }));
  });
  for (const server of [functional, admin]) {
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    t.after(() => {
      server.closeAllConnections();
      server.close();
    });
  }
  const base = await startDemo(t, functional.address().port, {
    QUIVR_ADMIN_URL: `http://127.0.0.1:${admin.address().port}`,
    QUIVR_ADMIN_KEY: "fixture-admin-key",
  });
  const response = await fetch(base + "/demo/admin/plugins");
  assert.equal(response.status, 200);
  assert.ok(adminSeen.some((entry) => entry.url === "/v0/admin/active-plugins" && entry.auth === "Bearer fixture-admin-key"));
  assert.ok(!functionalSeen.some((entry) => entry.url.startsWith("/v0/admin")));
  // Explicit empty strings (such as cleared Railway variables) fall back to combined mode cleanly.
  allowFunctionalAdmin = true;
  const combinedBase = await startDemo(t, functional.address().port, {
    QUIVR_ADMIN_URL: "",
    QUIVR_ADMIN_KEY: "",
  });
  const combinedResponse = await fetch(combinedBase + "/demo/admin/plugins");
  assert.equal(combinedResponse.status, 200);
  assert.ok(
    functionalSeen.some(
      (entry) => entry.url === "/v0/admin/active-plugins" && entry.auth === "Bearer fixture-server-key",
    ),
  );
  // Setting only one of QUIVR_ADMIN_URL or QUIVR_ADMIN_KEY must refuse startup.
  for (const partial of [
    { QUIVR_ADMIN_URL: `http://127.0.0.1:${admin.address().port}`, QUIVR_ADMIN_KEY: "" },
    { QUIVR_ADMIN_URL: "", QUIVR_ADMIN_KEY: "fixture-admin-key" },
  ]) {
    const child = spawn(process.execPath, ["server.mjs"], {
      env: {
        ...process.env,
        HOST: "127.0.0.1",
        PORT: "0",
        QUIVR_DEMO_WARM_FACETS: "false",
        DEMO_PASSWORD: "",
        QUIVR_API_URL: `http://127.0.0.1:${functional.address().port}`,
        QUIVR_API_KEY: "fixture-server-key",
        ...partial,
      },
      stdio: ["ignore", "pipe", "pipe"],
    });
    const stderr = [];
    child.stderr.on("data", (chunk) => stderr.push(String(chunk)));
    const [code] = await Promise.race([
      once(child, "close"),
      delay(5000, undefined, { ref: false }).then(() => {
        child.kill();
        throw new Error("partial admin configuration did not stop the server");
      }),
    ]);
    assert.notEqual(code, 0);
    assert.match(stderr.join(""), /QUIVR_ADMIN_URL and QUIVR_ADMIN_KEY/);
  }
});

test("part content proxy streams bytes with corpus fence, ETag 304, variant checks, and safe headers", async (t) => {
  const thumbBytes = Buffer.from("ffd8ffe000104a464946", "hex");
  // > 2 MiB payload proves the streaming route bypasses upstreamCall's 2 MiB JSON cap.
  const largeOriginal = Buffer.alloc((2 << 20) + 1024, 0x42);
  const svgBytes = Buffer.from("<svg xmlns='http://www.w3.org/2000/svg'><script>alert(1)</script></svg>");
  const rawBytes = Buffer.from([1, 2, 3, 4]);
  const seen = [];
  const upstream = http.createServer((req, res) => {
    seen.push({
      method: req.method,
      url: req.url,
      auth: req.headers.authorization,
      ifNoneMatch: req.headers["if-none-match"],
    });
    const url = new URL(req.url, "http://x");
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    const rec = url.pathname.match(/^\/v0\/records\/([\w-]+)$/);
    if (rec) {
      if (rec[1] === "rec_img")
        return json(200, { record_id: "rec_img", source: { corpus_id: "demo", namespace: "photos", record_key: "harbor.jpg" } });
      if (rec[1] === "rec_other")
        return json(200, { record_id: "rec_other", source: { corpus_id: "private-corpus", namespace: "photos", record_key: "secret.jpg" } });
      return json(404, { code: "not_found", message: "Not found" });
    }
    const content = url.pathname.match(
      /^\/v0\/records\/([^/]+)\/versions\/([^/]+)\/parts\/([^/]+)\/content$/,
    );
    if (content) {
      const recordId = decodeURIComponent(content[1]);
      const versionId = decodeURIComponent(content[2]);
      const partKey = decodeURIComponent(content[3]);
      const variant = url.searchParams.get("variant");
      const matchesEtag = (header, target) =>
        (header || "")
          .split(",")
          .some((candidate) => {
            const cleaned = candidate.trim().replace(/^W\//, "");
            return cleaned === "*" || cleaned === target;
          });
      if (recordId !== "rec_img" || versionId !== "v_1" || partKey === "missing")
        return json(404, { code: "not_found", message: "Not found" });
      if ((partKey === "image" || partKey === "image:0") && variant === "thumbnail") {
        const etag = '"thumb-sha256"';
        if (matchesEtag(req.headers["if-none-match"], etag)) {
          res.writeHead(304, { ETag: etag });
          return res.end();
        }
        res.writeHead(200, {
          "Content-Type": "image/jpeg",
          "Content-Length": String(thumbBytes.length),
          ETag: etag,
          "Cache-Control": "private, no-store",
        });
        return res.end(thumbBytes);
      }
      if (partKey === "image" && variant === "original") {
        const gzipped = zlib.gzipSync(largeOriginal);
        res.writeHead(200, {
          "Content-Type": "image/png",
          "Content-Length": String(gzipped.length),
          "Content-Encoding": "gzip",
          ETag: '"orig-sha256"',
        });
        return res.end(gzipped);
      }
      if (partKey === "vector") {
        res.writeHead(200, {
          "Content-Type": "image/svg+xml; charset=utf-8",
          ETag: '"svg-sha256"',
        });
        return res.end(svgBytes);
      }
      if (partKey === "mystery") {
        res.writeHead(200, {});
        return res.end(rawBytes);
      }
      return json(404, { code: "not_found", message: "Not found" });
    }
    json(404, { code: "not_found" });
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port);
  const expectedCsp =
    "default-src 'none'; sandbox; frame-ancestors 'none'; base-uri 'none'; form-action 'none'";

  // The default thumbnail is served inline with strict CSP and a weak validator.
  const thumb = await fetch(`${base}/demo/explore/records/rec_img/versions/v_1/parts/image/content`);
  assert.equal(thumb.status, 200);
  assert.equal(thumb.headers.get("content-type"), "image/jpeg");
  assert.equal(thumb.headers.get("content-disposition"), "inline");
  assert.equal(thumb.headers.get("etag"), 'W/"thumb-sha256"');
  assert.equal(thumb.headers.get("cache-control"), "private, no-cache");
  assert.equal(thumb.headers.get("x-content-type-options"), "nosniff");
  assert.equal(thumb.headers.get("content-security-policy"), expectedCsp);
  assert.deepEqual(Buffer.from(await thumb.arrayBuffer()), thumbBytes);
  const thumbCall = seen.find((r) => r.url.includes("/parts/image/content"));
  assert.equal(thumbCall.url, "/v0/records/rec_img/versions/v_1/parts/image/content?variant=thumbnail");
  assert.equal(thumbCall.auth, "Bearer fixture-server-key");

  // The engine rechecks content access with the cached validator before the
  // facade answers exact and multi-value weak browser validators.
  for (const validator of ['"thumb-sha256"', '"other-sha256", W/"thumb-sha256"']) {
    const notModified = await fetch(
      `${base}/demo/explore/records/rec_img/versions/v_1/parts/image/content?variant=thumbnail`,
      { headers: { "If-None-Match": validator } },
    );
    assert.equal(notModified.status, 304, validator);
    assert.equal(notModified.headers.get("etag"), 'W/"thumb-sha256"', validator);
    assert.equal(notModified.headers.get("cache-control"), "private, no-cache", validator);
    assert.equal(notModified.headers.get("x-content-type-options"), "nosniff", validator);
    assert.equal(notModified.headers.get("content-security-policy"), expectedCsp, validator);
    assert.equal((await notModified.arrayBuffer()).byteLength, 0, validator);
    assert.equal(seen.at(-1).ifNoneMatch, '"thumb-sha256"');
  }

  // Encoded Part keys containing characters outside \w.- (e.g. colons) decode and proxy cleanly.
  const encodedKey = await fetch(
    `${base}/demo/explore/records/rec_img/versions/v_1/parts/${encodeURIComponent("image:0")}/content`,
  );
  assert.equal(encodedKey.status, 200);
  assert.equal(
    seen.at(-1).url,
    "/v0/records/rec_img/versions/v_1/parts/image%3A0/content?variant=thumbnail",
  );
  assert.deepEqual(Buffer.from(await encodedKey.arrayBuffer()), thumbBytes);

  // Decode an encoded upstream part while streaming > 2 MiB past the JSON buffer cap.
  const orig = await fetch(
    `${base}/demo/explore/records/rec_img/versions/v_1/parts/image/content?variant=original`,
  );
  assert.equal(orig.status, 200);
  assert.equal(orig.headers.get("content-type"), "image/png");
  assert.equal(orig.headers.get("content-disposition"), "inline");
  assert.equal(orig.headers.get("cache-control"), "private, no-cache");
  assert.equal(orig.headers.get("content-length"), null);
  assert.equal(orig.headers.get("content-encoding"), null);
  assert.deepEqual(Buffer.from(await orig.arrayBuffer()), largeOriginal);

  // Non-raster types (SVG) and missing Content-Type are forced to attachment and safe defaults.
  const svg = await fetch(
    `${base}/demo/explore/records/rec_img/versions/v_1/parts/vector/content?variant=original`,
  );
  assert.equal(svg.status, 200);
  assert.equal(svg.headers.get("content-type"), "image/svg+xml");
  assert.equal(svg.headers.get("content-disposition"), "attachment");
  assert.equal(svg.headers.get("content-security-policy"), expectedCsp);
  assert.deepEqual(Buffer.from(await svg.arrayBuffer()), svgBytes);

  const mystery = await fetch(
    `${base}/demo/explore/records/rec_img/versions/v_1/parts/mystery/content?variant=preview`,
  );
  assert.equal(mystery.status, 200);
  assert.equal(mystery.headers.get("content-type"), "application/octet-stream");
  assert.equal(mystery.headers.get("content-disposition"), "attachment");
  assert.deepEqual(Buffer.from(await mystery.arrayBuffer()), rawBytes);

  // Repeated part-content requests for the same authorized record reuse cached corpus auth (1 GET /v0/records/rec_img total).
  assert.equal(
    seen.filter((r) => r.method === "GET" && r.url === "/v0/records/rec_img").length,
    1,
    "verified record->corpus auth must be reused across part content requests for the same record",
  );

  // Cross-corpus records, unknown records, and missing parts stay hidden (404, no-store), never streaming content.
  const beforeCross = seen.length;
  const crossRes = await fetch(`${base}/demo/explore/records/rec_other/versions/v_1/parts/image/content`);
  assert.equal(crossRes.status, 404);
  assert.equal(crossRes.headers.get("cache-control"), "no-store");
  assert.ok(
    seen.slice(beforeCross).every((r) => !r.url.includes("/parts/")),
    "cross-corpus record must be fenced before fetching part content",
  );
  const beforeUnknown = seen.length;
  const unknownRes = await fetch(`${base}/demo/explore/records/rec_unknown/versions/v_1/parts/image/content`);
  assert.equal(unknownRes.status, 404);
  assert.equal(unknownRes.headers.get("cache-control"), "no-store");
  assert.ok(
    seen.slice(beforeUnknown).every((r) => !r.url.includes("/parts/")),
    "unknown record must be fenced before fetching part content",
  );
  const missingPartRes = await fetch(`${base}/demo/explore/records/rec_img/versions/v_1/parts/missing/content`);
  assert.equal(missingPartRes.status, 404);
  assert.equal(missingPartRes.headers.get("cache-control"), "no-store");

  // Invalid variant values and unsafe/malformed path segments are rejected with no-store before hitting upstream.
  const beforeBad = seen.length;
  for (const query of ["?variant=full", "?variant="]) {
    const res = await fetch(
      `${base}/demo/explore/records/rec_img/versions/v_1/parts/image/content${query}`,
    );
    assert.equal(res.status, 422, query);
    assert.equal(res.headers.get("cache-control"), "no-store", query);
  }
  for (const badPart of ["bad%2Fkey", "bad%5Ckey", "bad%00key", "%ZZ"]) {
    const res = await fetch(
      `${base}/demo/explore/records/rec_img/versions/v_1/parts/${badPart}/content`,
    );
    assert.equal(res.status, 400, badPart);
    assert.equal(res.headers.get("cache-control"), "no-store", badPart);
  }
  assert.equal(
    (await raw(`${base}/demo/explore/records/rec_img/versions/v_1/parts/%2e%2e/content`)).status,
    404,
  );
  assert.equal(seen.length, beforeBad, "invalid variant or segment must not hit upstream");
});

test("describe handles normalized image versions with child text parts while excluding source_html", () => {
  const imageBlob = {
    key: "image",
    role: "image",
    content: { kind: "blob", blob_id: "blob_img_1", media_type: "image/jpeg" },
  };
  const child = (key, role, text) => ({
    key,
    role,
    parent_key: "image",
    content: { kind: "text", text },
  });

  // Full image-metadata normalized version: title + caption + metadata + excluded source_html.
  const full = describeRecord(
    {
      record_id: "rec_1",
      source: { corpus_id: "demo", namespace: "photos", record_key: "albums/2026/harbor.jpg" },
    },
    {
      version_id: "v_1",
      manifest: {
        parts: [
          imageBlob,
          child("title", "title", "Harbor at dawn"),
          child("metadata", "metadata", "Camera: ExampleCam\nImage: JPEG, 1600 x 1200 pixels"),
          child("caption", "caption", "Fishing boats leaving the pier"),
          child("body_html", "source_html", "<p>Raw markup</p>"),
          {
            key: "nested_note",
            role: "body",
            parent_key: "title",
            content: { kind: "text", text: "Ignored child of non-blob part" },
          },
        ],
      },
      extensions: {
        "image-metadata.image": {
          schema_version: "1",
          data: { width: 1600, height: 1200, format: "jpeg" },
        },
      },
    },
    "2026-10-05T08:00:00.000Z",
  );
  assert.deepEqual(full, {
    record_id: "rec_1",
    version_id: "v_1",
    corpus_id: "demo",
    namespace: "photos",
    title: "Harbor at dawn",
    excerpt: "Fishing boats leaving the pier",
    media: {
      part_key: "image",
      media_type: "image/jpeg",
      blob_id: "blob_img_1",
      width: 1600,
      height: 1200,
    },
    received_at: "2026-10-05T08:00:00.000Z",
  });

  // No title part, caption present: title falls back to caption snippet.
  const captionFallback = describeRecord(
    {
      record_id: "rec_2",
      source: { corpus_id: "demo", namespace: "photos", record_key: "albums/dawn.jpg" },
    },
    {
      version_id: "v_2",
      manifest: {
        parts: [
          imageBlob,
          child("caption", "caption", "Sunrise over the breakwater\nCalm tide"),
          child("metadata", "metadata", "Image: JPEG, 1600 x 1200 pixels"),
        ],
      },
    },
  );
  assert.equal(captionFallback.title, "Sunrise over the breakwater");
  assert.equal(captionFallback.excerpt, "Calm tide");

  // No title and no caption, only metadata: title falls back to filename from record_key, excerpt keeps metadata.
  const filenameFallback = describeRecord(
    {
      record_id: "rec_3",
      source: { corpus_id: "demo", namespace: "photos", record_key: "uploads/2026/bridge%20view.png" },
    },
    {
      version_id: "v_3",
      manifest: {
        parts: [
          {
            key: "image",
            role: "image",
            content: { kind: "blob", blob_id: "blob_img_3", media_type: "image/png" },
          },
          child("metadata", "metadata", "Image: PNG, 800 x 600 pixels"),
          child("body_html", "source_html", "<div>Must never appear</div>"),
        ],
      },
      extensions: {
        "crossmodal.image.metadata": {
          schema_version: "1",
          data: { width: 800, height: 600 },
        },
      },
    },
  );
  assert.equal(filenameFallback.title, "bridge view.png");
  assert.equal(filenameFallback.excerpt, "Image: PNG, 800 x 600 pixels");
  assert.deepEqual(filenameFallback.media, {
    part_key: "image",
    media_type: "image/png",
    blob_id: "blob_img_3",
    width: 800,
    height: 600,
  });

  // Non-image text record with body_html child keeps source_html excluded and has no media descriptor.
  const textOnly = describeRecord(
    { record_id: "rec_4", source: { corpus_id: "demo", namespace: "wire", record_key: "doc-4" } },
    {
      version_id: "v_4",
      manifest: {
        parts: [
          { key: "body", role: "body", content: { kind: "text", text: "Plain title\nPlain body" } },
          {
            key: "body_html",
            role: "source_html",
            parent_key: "body",
            content: { kind: "text", text: "<p>HTML</p>" },
          },
        ],
      },
    },
  );
  assert.equal(textOnly.title, "Plain title");
  assert.equal(textOnly.excerpt, "Plain body");
  assert.equal(textOnly.media, undefined);

  // Image Blob Part without a blob_id omits blob_id from the media descriptor.
  const noBlobId = describeRecord(
    { record_id: "rec_5", source: { corpus_id: "demo", namespace: "photos", record_key: "plain.jpg" } },
    {
      version_id: "v_5",
      manifest: {
        parts: [{ key: "image", role: "image", content: { kind: "blob", media_type: "image/jpeg" } }],
      },
    },
  );
  assert.deepEqual(noBlobId.media, { part_key: "image", media_type: "image/jpeg" });
  assert.equal("blob_id" in noBlobId.media, false);
});

// Minimal valid raster fixtures (>= 12 bytes with real JPEG, PNG, and WebP magic headers).
const SAMPLE_PNG = Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
  "base64",
);
const SAMPLE_JPEG = Buffer.from([
  0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46, 0x49, 0x46, 0x00, 0x01,
  0x01, 0x01, 0x00, 0x48, 0x00, 0x48, 0x00, 0x00, 0xff, 0xd9,
]);
const SAMPLE_WEBP = Buffer.from(
  "UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA=",
  "base64",
);

const sha256Hex = (buf) => createHash("sha256").update(buf).digest("hex");

test("POST /demo/uploads/image drives upload handshake for ingest and query modes, enforces corpus fence and rejects PUT redirects", async (t) => {
  const storagePuts = [];
  let redirectHit = false;
  const storage = http.createServer(async (req, res) => {
    if (req.url === "/redirect-target") {
      redirectHit = true;
      res.writeHead(200);
      res.end();
      return;
    }
    if (req.url === "/redirect") {
      res.writeHead(302, { Location: `http://127.0.0.1:${storage.address().port}/redirect-target` });
      res.end();
      return;
    }
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    storagePuts.push({
      method: req.method,
      url: req.url,
      headers: req.headers,
      bytes: Buffer.concat(chunks),
    });
    res.writeHead(200);
    res.end();
  });
  storage.listen(0, "127.0.0.1");
  await once(storage, "listening");
  t.after(() => {
    storage.closeAllConnections();
    storage.close();
  });

  const sessions = new Map();
  const records = [];
  let seq = 0;
  let forceRedirectOnce = false;
  let transientResetOnce = false;
  let confirmCalls = 0;
  const core = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString("utf8")) : undefined;
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (req.method === "GET" && req.url.startsWith("/v0/corpora?")) {
      return json(200, {
        items: [
          { corpus_id: "demo", name: "Espace démo" },
          { corpus_id: "extra", name: "Extra" },
        ],
      });
    }
    if (req.method === "POST" && req.url === "/v0/uploads") {
      seq++;
      const uploadId = `upl_${seq}`;
      const uploadUrl = forceRedirectOnce
        ? `http://127.0.0.1:${storage.address().port}/redirect`
        : `http://127.0.0.1:${storage.address().port}/put/${uploadId}`;
      forceRedirectOnce = false;
      const session = {
        upload_id: uploadId,
        state: "awaiting_upload",
        upload_method: "PUT",
        upload_url: uploadUrl,
        upload_headers: { "x-upload-signature": `sig-${seq}` },
        req: body,
        polls: 0,
        confirms: 0,
        transientReset: transientResetOnce,
      };
      transientResetOnce = false;
      sessions.set(uploadId, session);
      return json(201, {
        upload_id: session.upload_id,
        state: session.state,
        upload_method: session.upload_method,
        upload_url: session.upload_url,
        upload_headers: session.upload_headers,
      });
    }
    const confirmMatch = req.url.match(/^\/v0\/uploads\/([^/]+)\/confirm$/);
    if (req.method === "POST" && confirmMatch) {
      const session = sessions.get(confirmMatch[1]);
      if (!session) return json(404, { code: "not_found", message: "missing", retryable: false });
      confirmCalls++;
      session.confirms++;
      if (session.transientReset && session.confirms === 1) {
        // Simulate transient verification failure that reverts session to awaiting_upload.
        session.state = "awaiting_upload";
        return json(202, { upload_id: session.upload_id, state: "awaiting_upload" });
      }
      session.state = "verifying";
      return json(202, { upload_id: session.upload_id, state: "verifying" });
    }
    const pollMatch = req.url.match(/^\/v0\/uploads\/([^/]+)$/);
    if (req.method === "GET" && pollMatch) {
      const session = sessions.get(pollMatch[1]);
      if (!session) return json(404, { code: "not_found", message: "missing", retryable: false });
      if (session.state === "awaiting_upload") {
        // Never transitions on GET alone; requires /confirm retry.
        return json(200, { upload_id: session.upload_id, state: "awaiting_upload" });
      }
      session.polls++;
      if (session.polls < 2) {
        return json(200, { upload_id: session.upload_id, state: "verifying" });
      }
      session.state = "verified";
      session.blob_id = `blob_${session.upload_id}`;
      return json(200, {
        upload_id: session.upload_id,
        state: "verified",
        blob_id: session.blob_id,
      });
    }
    if (req.method === "POST" && req.url === "/v0/records") {
      records.push(body);
      const recordId = `rec_${records.length}`;
      return json(202, {
        receipt_id: `rcpt_${records.length}`,
        state: "resolved",
        record_id: recordId,
        version_id: `ver_${records.length}`,
        availability: { state: "searchable", searchable: true, is_current: true },
        processing: { state: "idle" },
        diagnostics: [],
      });
    }
    return json(404, { code: "not_found", message: "missing", retryable: false });
  });
  core.listen(0, "127.0.0.1");
  await once(core, "listening");
  t.after(() => {
    core.closeAllConnections();
    core.close();
  });

  const base = await startDemo(t, core.address().port, {
    QUIVR_DEMO_CORPORA: "extra",
  });

  // 1. Ingest mode for JPEG, PNG, and WebP with filename sanitization & <= 120 char cap.
  const samples = [
    {
      type: "image/jpeg",
      bytes: SAMPLE_JPEG,
      filename: "../../Pont d'été (1).jpg",
      expectSuffix: "Pont-d-ete-1-.jpg",
    },
    {
      type: "image/png",
      // Large enough to span multiple reads before the signed PUT.
      bytes: Buffer.concat([SAMPLE_PNG, Buffer.alloc(256 << 10, 0x5a)]),
      filename: `${"a".repeat(150)}.png`,
      expectSuffix: `${"a".repeat(116)}.png`,
    },
    {
      type: "image/webp",
      bytes: SAMPLE_WEBP,
      filename: "",
      expectKeyPattern: /^img\/[0-9a-f-]+\.webp$/,
    },
  ];
  for (const sample of samples) {
    const params = new URLSearchParams();
    if (sample.filename) params.set("filename", sample.filename);
    const res = await fetch(`${base}/demo/uploads/image${params.size ? `?${params}` : ""}`, {
      method: "POST",
      headers: {
        Origin: base,
        "Content-Type": sample.type,
      },
      body: sample.bytes,
    });
    assert.equal(res.status, 202, sample.type);
    const data = await res.json();
    assert.match(data.blob_id, /^blob_upl_/);
    assert.equal(data.record_id, data.receipt.record_id);

    const put = storagePuts.at(-1);
    assert.equal(put.method, "PUT");
    assert.deepEqual(put.bytes, sample.bytes);
    assert.equal(put.headers["content-length"], String(sample.bytes.length));
    assert.deepEqual([...sessions.values()].at(-1).req, {
      size_bytes: sample.bytes.length,
      sha256: sha256Hex(sample.bytes),
      media_type: sample.type,
    });
    assert.equal(put.headers["content-type"], undefined, "PUT must only send granted upload_headers, never synthesize Content-Type");
    assert.match(put.headers["x-upload-signature"], /^sig-/);
    assert.equal(put.headers.authorization, undefined, "core API key must never be sent to storage PUT");

    const rec = records.at(-1);
    assert.equal(rec.source.corpus_id, "demo");
    assert.equal(rec.source.namespace, "web-demo");
    assert.deepEqual(rec.content, {
      kind: "blob",
      blob_id: data.blob_id,
      media_type: sample.type,
    });
    const lastSeg = rec.source.record_key.split("/").at(-1);
    assert.ok(lastSeg.length <= 120, `filename suffix <= 120 chars: ${lastSeg.length}`);
    assert.ok(!rec.source.record_key.includes(".."), "no path traversal in record_key");
    if (sample.expectSuffix) {
      assert.equal(lastSeg, sample.expectSuffix, sample.filename);
    } else {
      assert.match(rec.source.record_key, sample.expectKeyPattern);
    }
  }
  assert.equal(records.length, 3);

  // 1b. Client idempotency_key produces deterministic record_key and idempotency_key across retries,
  //     and transient awaiting_upload reverts retry POST /confirm instead of polling GET forever.
  transientResetOnce = true;
  const confirmsBefore = confirmCalls;
  for (let i = 0; i < 2; i++) {
    const res = await fetch(
      `${base}/demo/uploads/image?filename=harbor.png&idempotency_key=stable-retry-key-01`,
      {
        method: "POST",
        headers: { Origin: base, "Content-Type": "image/png" },
        body: SAMPLE_PNG,
      },
    );
    assert.equal(res.status, 202);
  }
  assert.equal(records.length, 5);
  assert.equal(records[3].idempotency_key, "upload-image:stable-retry-key-01");
  assert.equal(records[4].idempotency_key, "upload-image:stable-retry-key-01");
  assert.equal(records[3].source.record_key, "img/stable-retry-key-01/harbor.png");
  assert.equal(records[4].source.record_key, "img/stable-retry-key-01/harbor.png");
  assert.ok(confirmCalls >= confirmsBefore + 3, "transient awaiting_upload must trigger a /confirm retry");

  // 2. Query mode returns blob metadata without creating a Record (default and readable corpus).
  for (const corpusParam of ["", "&corpus_id=extra"]) {
    const res = await fetch(`${base}/demo/uploads/image?mode=query${corpusParam}`, {
      method: "POST",
      headers: {
        Origin: base,
        "Content-Type": "image/png",
      },
      body: SAMPLE_PNG,
    });
    assert.equal(res.status, 200);
    const data = await res.json();
    assert.deepEqual(data, {
      blob_id: data.blob_id,
      media_type: "image/png",
      size_bytes: SAMPLE_PNG.length,
      sha256: sha256Hex(SAMPLE_PNG),
    });
  }
  assert.equal(records.length, 5, "mode=query must never submit a Record");

  // 3. Cross-corpus fence: ingest only allows the writable demo corpus; query only allows readable().
  for (const query of [
    "?mode=ingest&corpus_id=extra",
    "?mode=ingest&corpus_id=private-corpus",
    "?mode=query&corpus_id=private-corpus",
  ]) {
    const res = await fetch(`${base}/demo/uploads/image${query}`, {
      method: "POST",
      headers: { Origin: base, "Content-Type": "image/png" },
      body: SAMPLE_PNG,
    });
    assert.equal(res.status, 403, query);
  }
  assert.equal(records.length, 5);

  // 4. Redirects on PUT <upload_url> are rejected and never followed.
  forceRedirectOnce = true;
  const redirRes = await fetch(`${base}/demo/uploads/image?mode=query`, {
    method: "POST",
    headers: { Origin: base, "Content-Type": "image/jpeg" },
    body: SAMPLE_JPEG,
  });
  assert.equal(redirRes.status, 502);
  assert.equal(redirectHit, false, "PUT redirect target must never be requested");
});

function uploadResponse(base, path, headers, body) {
  return new Promise((resolve, reject) => {
    let settled = false;
    let status;
    const framing = headers["Content-Length"] ?? headers["Transfer-Encoding"];
    const request = http.request(new URL(path, base), {
      method: "POST",
      headers: { Origin: base, Connection: "close", ...headers },
    }, (response) => {
      status = response.statusCode;
      response.setEncoding("utf8");
      let data = "";
      response.on("data", (chunk) => { data += chunk; });
      response.once("error", (error) => fail("response error", error));
      response.once("end", () => {
        if (settled) return;
        cleanup();
        resolve({ status, headers: response.headers, data });
      });
    });
    const timer = setTimeout(() => fail("timed out after 10 seconds"), 10_000).unref();
    function cleanup() {
      settled = true;
      clearTimeout(timer);
      request.destroy();
    }
    function fail(reason, cause) {
      if (settled) return;
      cleanup();
      const phase = status === undefined ? "before response headers" : `after HTTP ${status} headers`;
      const detail = cause ? `: ${cause.message}` : "";
      reject(new Error(`POST ${path} (${framing}) ${reason} ${phase}${detail}`, { cause }));
    }
    request.once("error", (error) => fail("request error", error));
    request.once("close", () => fail("connection closed before the response ended"));
    request.flushHeaders();
    // Declared lengths need no payload. For chunked uploads, send only
    // enough bytes to cross the limit and wait for rejection before cleanup.
    if (body === undefined) request.end();
    else request.write(body);
  });
}

test("POST /demo/uploads/image enforces auth, CSRF, magic bytes, and 10 MiB size cap", async (t) => {
  const corePaths = [];
  const upstream = http.createServer((req, res) => {
    corePaths.push(`${req.method} ${req.url}`);
    res.writeHead(404, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ code: "not_found", message: "missing", retryable: false }));
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });

  const base = await startDemo(t, upstream.address().port, {
    DEMO_PASSWORD: "fixture-demo-password",
  });

  // Unauthenticated (same-origin, no cookie) -> 401.
  const unauth = await fetch(`${base}/demo/uploads/image`, {
    method: "POST",
    headers: { Origin: base, "Content-Type": "image/png" },
    body: SAMPLE_PNG,
  });
  assert.equal(unauth.status, 401);

  // Log in to obtain quivr_demo session cookie.
  const loginRes = await fetch(`${base}/demo/login`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ password: "fixture-demo-password" }),
  });
  assert.equal(loginRes.status, 200);
  const cookie = loginRes.headers.get("set-cookie").split(";")[0];

  // Cross-origin CSRF -> 403 (with valid session cookie).
  const crossOrigin = await fetch(`${base}/demo/uploads/image`, {
    method: "POST",
    headers: {
      Origin: "https://evil.example",
      Cookie: cookie,
      "Content-Type": "image/png",
    },
    body: SAMPLE_PNG,
  });
  assert.equal(crossOrigin.status, 403);

  const crossSite = await fetch(`${base}/demo/uploads/image`, {
    method: "POST",
    headers: {
      "Sec-Fetch-Site": "cross-site",
      Cookie: cookie,
      "Content-Type": "image/png",
    },
    body: SAMPLE_PNG,
  });
  assert.equal(crossSite.status, 403);

  // Magic-byte mismatch: PNG bytes declared as JPEG -> 415.
  const mismatch = await fetch(`${base}/demo/uploads/image`, {
    method: "POST",
    headers: { Origin: base, Cookie: cookie, "Content-Type": "image/jpeg" },
    body: SAMPLE_PNG,
  });
  assert.equal(mismatch.status, 415);

  // Non-image payload declared as PNG -> 415.
  const notImage = await fetch(`${base}/demo/uploads/image`, {
    method: "POST",
    headers: { Origin: base, Cookie: cookie, "Content-Type": "image/png" },
    body: Buffer.from("<svg xmlns='http://www.w3.org/2000/svg'><script>alert(1)</script></svg>"),
  });
  assert.equal(notImage.status, 415);

  // Unsupported Content-Type -> 415.
  const unsupported = await fetch(`${base}/demo/uploads/image`, {
    method: "POST",
    headers: { Origin: base, Cookie: cookie, "Content-Type": "image/gif" },
    body: Buffer.from("GIF89a0123456789"),
  });
  assert.equal(unsupported.status, 415);

  // Empty body -> 400.
  const empty = await fetch(`${base}/demo/uploads/image`, {
    method: "POST",
    headers: { Origin: base, Cookie: cookie, "Content-Type": "image/png" },
    body: Buffer.alloc(0),
  });
  assert.equal(empty.status, 400);

  // Invalid mode and invalid idempotency_key -> 400.
  const badMode = await fetch(`${base}/demo/uploads/image?mode=delete`, {
    method: "POST",
    headers: { Origin: base, Cookie: cookie, "Content-Type": "image/png" },
    body: SAMPLE_PNG,
  });
  assert.equal(badMode.status, 400);

  const badKey = await fetch(`${base}/demo/uploads/image?idempotency_key=bad/key`, {
    method: "POST",
    headers: { Origin: base, Cookie: cookie, "Content-Type": "image/png" },
    body: SAMPLE_PNG,
  });
  assert.equal(badKey.status, 400);

  // Oversized (> 10 MiB) rejected with 413 (via Content-Length and via streamed chunks).
  const oversized = Buffer.alloc(10 * 1024 * 1024 + 1);
  SAMPLE_PNG.copy(oversized, 0);
  const imageHeaders = { Cookie: cookie, "Content-Type": "image/png" };
  const declared = await uploadResponse(base, "/demo/uploads/image", {
    ...imageHeaders,
    "Content-Length": String(oversized.length),
  });
  assert.equal(declared.status, 413, "Content-Length > 10 MiB");
  const streamed = await uploadResponse(base, "/demo/uploads/image", {
    ...imageHeaders,
    "Transfer-Encoding": "chunked",
  }, oversized);
  assert.equal(streamed.status, 413, "Streamed > 10 MiB");

  // Zero /v0/uploads or /v0/records calls may have reached core.
  assert.deepEqual(
    corePaths.filter((p) => p.includes("/v0/uploads") || p.includes("/v0/records")),
    [],
    `rejected uploads must never reach /v0/uploads or /v0/records (saw: ${corePaths.join(", ")})`,
  );
});

test("part content proxy seeds auth from Explorer/Images feeds, keeps 401/503 no-store, and fails closed when a corpus is dropped", async (t) => {
  const thumbBytes = SAMPLE_JPEG;
  let extraReadable = true;
  let quarantine = false;
  const seen = [];
  const makeRecord = (recordId, corpusId) => ({
    record_id: recordId,
    source: { corpus_id: corpusId, namespace: "photos", record_key: `${recordId}.jpg` },
    current_version_id: `ver_${recordId}`,
  });
  const makeVersion = (recordId) => ({
    version_id: `ver_${recordId}`,
    accepted_at: "2026-10-05T08:00:00Z",
    manifest: {
      parts: [
        {
          key: "image",
          role: "image",
          content: { kind: "blob", blob_id: `blob_${recordId}`, media_type: "image/jpeg" },
        },
        {
          key: "title",
          role: "title",
          parent_key: "image",
          content: { kind: "text", text: `Title ${recordId}` },
        },
      ],
    },
  });

  const core = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString("utf8")) : undefined;
    const url = new URL(req.url, "http://127.0.0.1");
    seen.push({ method: req.method, path: url.pathname, validator: req.headers["if-none-match"] });
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (req.method === "GET" && url.pathname === "/v0/corpora") {
      return json(200, {
        items: [
          { corpus_id: "demo", name: "Espace démo" },
          ...(extraReadable ? [{ corpus_id: "extra", name: "Extra" }] : []),
        ],
      });
    }
    if (req.method === "GET" && url.pathname === "/v0/corpora/demo") {
      return json(200, { corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } });
    }
    if (req.method === "GET" && url.pathname === "/v0/corpora/extra") {
      return extraReadable
        ? json(200, { corpus_id: "extra", name: "Extra", effective_retrieval: { fields: [] } })
        : json(404, { code: "not_found" });
    }
    if (req.method === "GET" && url.pathname === "/v0/records/count") {
      return json(200, { count: 1 });
    }
    if (req.method === "GET" && url.pathname === "/v0/records") {
      return json(200, {
        items: [makeRecord("rec_demo", "demo"), makeRecord("rec_extra", "extra")],
      });
    }
    if (req.method === "POST" && url.pathname === "/v0/records/lookup") {
      return json(200, {
        items: body.items.map((entry, index) => ({
          index,
          record: makeRecord(entry.record_id, entry.record_id === "rec_extra" ? "extra" : "demo"),
          ...(entry.version_id ? { version: makeVersion(entry.record_id) } : {}),
        })),
      });
    }
    if (req.method === "GET" && url.pathname === "/v0/records/rec_flaky") {
      return json(503, { code: "dependency_unavailable", message: "Unavailable", retryable: true });
    }
    if (req.method === "GET" && url.pathname === "/v0/records/rec_extra") {
      return json(200, makeRecord("rec_extra", "extra"));
    }
    const content = url.pathname.match(/^\/v0\/records\/([^/]+)\/versions\/([^/]+)\/parts\/([^/]+)\/content$/);
    if (req.method === "GET" && content) {
      if (quarantine && content[1] === "rec_extra") return json(404, { code: "not_found" });
      const etag = `"etag-${content[1]}"`;
      if (req.headers["if-none-match"] === etag) {
        res.writeHead(304, { ETag: etag });
        return res.end();
      }
      res.writeHead(200, {
        "Content-Type": "image/jpeg",
        "Content-Length": String(thumbBytes.length),
        ETag: etag,
      });
      return res.end(thumbBytes);
    }
    json(404, { code: "not_found" });
  });
  core.listen(0, "127.0.0.1");
  await once(core, "listening");
  t.after(() => {
    core.closeAllConnections();
    core.close();
  });

  const base = await startDemo(t, core.address().port, {
    DEMO_PASSWORD: "secret",
    QUIVR_DEMO_CORPORA: "extra",
  });

  // 1. Unauthenticated thumbnail request fails closed (401, no-store) without hitting core records/parts.
  const beforeUnauth = seen.length;
  const unauth = await fetch(`${base}/demo/explore/records/rec_demo/versions/ver_rec_demo/parts/image/content`);
  assert.equal(unauth.status, 401);
  assert.equal(unauth.headers.get("cache-control"), "no-store");
  assert.equal(unauth.headers.get("clear-site-data"), null);
  assert.deepEqual(
    seen.slice(beforeUnauth).filter((c) => c.path.startsWith("/v0/records/")),
    [],
  );

  // Log in for authenticated requests.
  const login = await fetch(`${base}/demo/login`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ password: "secret" }),
  });
  assert.equal(login.status, 200);
  const cookie = login.headers.get("set-cookie").split(";")[0];

  // 2. Loading /demo/images/feed seeds verified record->corpus auth so subsequent <img> requests skip GET /v0/records/:id.
  const feedRes = await fetch(`${base}/demo/images/feed`, { headers: { Cookie: cookie } });
  assert.equal(feedRes.status, 200);
  const feedData = await feedRes.json();
  assert.equal(feedData.items.length, 2);

  const beforeThumbs = seen.length;
  for (const id of ["rec_demo", "rec_extra"]) {
    const res = await fetch(`${base}/demo/explore/records/${id}/versions/ver_${id}/parts/image/content`, {
      headers: { Cookie: cookie },
    });
    assert.equal(res.status, 200, id);
    assert.equal(res.headers.get("cache-control"), "private, no-cache", id);
    assert.deepEqual(Buffer.from(await res.arrayBuffer()), thumbBytes);
  }
  const thumbCalls = seen.slice(beforeThumbs);
  assert.equal(
    thumbCalls.filter((c) => /^\/v0\/records\/[^/]+$/.test(c.path)).length,
    0,
    "thumbnails seeded from /demo/images/feed must not trigger extra GET /v0/records/:id calls",
  );
  assert.equal(
    thumbCalls.filter((c) => c.path.includes("/parts/")).length,
    2,
  );

  const extraThumb = `${base}/demo/explore/records/rec_extra/versions/ver_rec_extra/parts/image/content`;
  const beforeWarm = seen.length;
  const warm = await fetch(extraThumb, { headers: { Cookie: cookie } });
  assert.deepEqual(Buffer.from(await warm.arrayBuffer()), thumbBytes);
  assert.equal(seen.length, beforeWarm + 1);
  assert.equal(seen.at(-1).validator, '"etag-rec_extra"', "warm bytes are revalidated by the engine");
  assert.equal((await fetch(extraThumb)).status, 401, "cached bytes still require a session");
  assert.equal(seen.length, beforeWarm + 1);

  quarantine = true;
  assert.equal((await fetch(extraThumb, { headers: { Cookie: cookie } })).status, 404,
    "a cached thumbnail cannot disclose a version that the engine has since quarantined");
  quarantine = false;
  const refilled = await fetch(extraThumb, { headers: { Cookie: cookie } });
  assert.equal(refilled.status, 200);
  await refilled.arrayBuffer();

  // 3. Upstream 503 during record authorization returns 503 with Cache-Control: no-store.
  const flaky = await fetch(`${base}/demo/explore/records/rec_flaky/versions/ver_1/parts/image/content`, {
    headers: { Cookie: cookie },
  });
  assert.equal(flaky.status, 503);
  assert.equal(flaky.headers.get("cache-control"), "no-store");

  // 4. Dropping "extra" from readable() immediately revokes cached auth and fails closed (404, no-store).
  extraReadable = false;
  const cached = await fetch(`${base}/demo/corpora`, { headers: { Cookie: cookie } });
  assert.equal(cached.headers.get("cache-control"), "private, no-cache");
  assert.match(cached.headers.get("vary"), /Cookie/i);
  const refreshed = await fetch(`${base}/demo/corpora?fresh=1`, { headers: { Cookie: cookie } });
  assert.equal(refreshed.status, 200);

  const beforeRevoked = seen.length;
  const revoked = await fetch(`${base}/demo/explore/records/rec_extra/versions/ver_rec_extra/parts/image/content`, {
    headers: { Cookie: cookie },
  });
  assert.equal(revoked.status, 404);
  assert.equal(revoked.headers.get("cache-control"), "no-store");
  assert.ok(
    seen.slice(beforeRevoked).every((c) => !c.path.includes("/parts/")),
    "revoked corpus record must fail closed without fetching part content",
  );

  extraReadable = true;
  assert.equal((await fetch(`${base}/demo/corpora?fresh=1`, { headers: { Cookie: cookie } })).status, 200);
  const beforeRestored = seen.length;
  const restored = await fetch(extraThumb, { headers: { Cookie: cookie } });
  assert.equal(restored.status, 200);
  assert.deepEqual(Buffer.from(await restored.arrayBuffer()), thumbBytes);
  const restoredReads = seen.slice(beforeRestored).filter((c) => c.path.includes("/parts/"));
  assert.equal(restoredReads.length, 1);
  assert.equal(restoredReads[0].validator, undefined, "the dropped corpus's cached bytes were evicted");
});

// Audio (THE-32683): the player seeks by byte ranges the facade forwards, and
// an audio file goes through the same verified upload session as an image.
test("part content proxy forwards one byte range of an original as 206 and audio uploads are sniffed and ingested", async (t) => {
  const audio = Buffer.alloc(1000);
  for (let i = 0; i < audio.length; i++) audio[i] = i % 251;
  const ranges = [];
  const records = [];
  const core = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    const url = new URL(req.url, "http://x");
    if (url.pathname === "/v0/records/rec_talk")
      return json(200, { record_id: "rec_talk", source: { corpus_id: "demo", namespace: "web-demo", record_key: "audio/talk.mp3" } });
    if (url.pathname === "/v0/records/rec_talk/versions/v_1/parts/audio/content") {
      ranges.push({ variant: url.searchParams.get("variant"), range: req.headers.range });
      const range = req.headers.range?.match(/^bytes=(\d+)-(\d*)$/);
      if (range && Number(range[1]) >= audio.length) {
        res.writeHead(416, { "Content-Range": `bytes */${audio.length}` });
        return res.end();
      }
      if (range) {
        const start = Number(range[1]);
        const end = range[2] ? Math.min(Number(range[2]), audio.length - 1) : audio.length - 1;
        res.writeHead(206, {
          "Content-Type": "audio/mpeg",
          "Content-Length": String(end - start + 1),
          "Content-Range": `bytes ${start}-${end}/${audio.length}`,
          "Accept-Ranges": "bytes",
          ETag: '"audio-sha256"',
        });
        return res.end(audio.subarray(start, end + 1));
      }
      res.writeHead(200, {
        "Content-Type": "audio/mpeg",
        "Content-Length": String(audio.length),
        "Accept-Ranges": "bytes",
        ETag: '"audio-sha256"',
      });
      return res.end(audio);
    }
    if (req.method === "POST" && url.pathname === "/v0/uploads") {
      const body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
      return json(201, { upload_id: "upl_1", state: "verified", blob_id: `blob_${body.media_type.replace("/", "_")}` });
    }
    if (req.method === "POST" && url.pathname === "/v0/records") {
      records.push(JSON.parse(Buffer.concat(chunks).toString("utf8")));
      return json(202, {
        receipt_id: "rcpt_1",
        state: "pending",
        record_id: "rec_new",
        processing: { state: "running" },
        diagnostics: [],
      });
    }
    json(404, { code: "not_found", message: "missing" });
  });
  core.listen(0, "127.0.0.1");
  await once(core, "listening");
  t.after(() => {
    core.closeAllConnections();
    core.close();
  });
  const base = await startDemo(t, core.address().port);
  const original = `${base}/demo/explore/records/rec_talk/versions/v_1/parts/audio/content?variant=original`;

  // A seek: one closed range, answered 206 with only those bytes.
  const seek = await fetch(original, { headers: { Range: "bytes=100-199" } });
  assert.equal(seek.status, 206);
  assert.equal(seek.headers.get("content-range"), "bytes 100-199/1000");
  assert.equal(seek.headers.get("accept-ranges"), "bytes");
  assert.equal(seek.headers.get("content-type"), "audio/mpeg");
  assert.equal(seek.headers.get("content-disposition"), "inline");
  assert.equal(seek.headers.get("x-content-type-options"), "nosniff");
  assert.deepEqual(Buffer.from(await seek.arrayBuffer()), audio.subarray(100, 200));
  assert.deepEqual(ranges.at(-1), { variant: "original", range: "bytes=100-199" });

  // The player's first read is open-ended.
  const head = await fetch(original, { headers: { Range: "bytes=0-" } });
  assert.equal(head.status, 206);
  assert.equal(head.headers.get("content-range"), "bytes 0-999/1000");
  assert.equal((await head.arrayBuffer()).byteLength, 1000);

  // No range: the whole file, still saying ranges are accepted.
  const whole = await fetch(original);
  assert.equal(whole.status, 200);
  assert.equal(whole.headers.get("accept-ranges"), "bytes");
  assert.equal(ranges.at(-1).range, undefined);
  await whole.arrayBuffer();

  // Past the end: 416 with the size, no body.
  const beyond = await fetch(original, { headers: { Range: "bytes=5000-" } });
  assert.equal(beyond.status, 416);
  assert.equal(beyond.headers.get("content-range"), "bytes */1000");
  await beyond.arrayBuffer();

  // Several ranges, or a range on a derivative, are not forwarded.
  const many = await fetch(original, { headers: { Range: "bytes=0-1,5-6" } });
  assert.equal(many.status, 200);
  assert.equal(ranges.at(-1).range, undefined);
  await many.arrayBuffer();
  const thumbnail = await fetch(original.replace("variant=original", "variant=thumbnail"), { headers: { Range: "bytes=10-19" } });
  assert.equal(thumbnail.status, 200);
  assert.deepEqual(ranges.at(-1), { variant: "thumbnail", range: undefined });
  await thumbnail.arrayBuffer();

  // Upload: a WAV whose bytes match its declared type is ingested as audio.
  const wav = Buffer.concat([Buffer.from("RIFF"), Buffer.alloc(4), Buffer.from("WAVEfmt "), Buffer.alloc(32)]);
  const upload = (type, bytes, query = "") =>
    fetch(`${base}/demo/uploads/audio?filename=Conseil%20du%20port.wav&idempotency_key=audio-key-0001${query}`, {
      method: "POST",
      headers: { Origin: base, "Content-Type": type },
      body: bytes,
    });
  const uploadStatus = async (type, bytes, query) => {
    const res = await upload(type, bytes, query);
    await res.arrayBuffer();
    return res.status;
  };
  const ok = await upload("audio/wav", wav);
  assert.equal(ok.status, 202);
  assert.equal((await ok.json()).record_id, "rec_new");
  assert.equal(records.length, 1);
  assert.deepEqual(records[0].content, { kind: "blob", blob_id: "blob_audio_wav", media_type: "audio/wav" });
  assert.equal(records[0].source.record_key, "audio/audio-key-0001/Conseil-du-port.wav");
  assert.equal(records[0].idempotency_key, "upload-audio:audio-key-0001");

  // MP3 bytes declared as WAV, an image type, and a query upload are refused before any engine call.
  const mp3 = Buffer.concat([Buffer.from("ID3"), Buffer.from([3, 0, 0, 0, 0, 0, 0]), Buffer.alloc(16)]);
  assert.equal(await uploadStatus("audio/wav", mp3), 415);
  assert.equal(await uploadStatus("image/png", wav), 415);
  assert.equal(await uploadStatus("audio/wav", wav, "&mode=query"), 400);
  assert.equal(records.length, 1);

  // Each format by its own signature; look-alikes are refused.
  const pad = (head) => Buffer.concat([head, Buffer.alloc(64)]);
  const ebml = (docType) =>
    pad(Buffer.concat([Buffer.from([0x1a, 0x45, 0xdf, 0xa3, 0x9f, 0x42, 0x86, 0x81, 0x01, 0x42, 0x82, 0x80 + docType.length]), Buffer.from(docType)]));
  const ftyp = (brand) => pad(Buffer.concat([Buffer.from([0, 0, 0, 0x20]), Buffer.from(`ftyp${brand}`)]));
  for (const [type, bytes, status] of [
    ["audio/ogg", pad(Buffer.from("OggS")), 202],
    ["audio/flac", pad(Buffer.from("fLaC")), 202],
    ["audio/webm", ebml("webm"), 202],
    ["audio/mp4", ftyp("M4A "), 202],
    ["audio/mpeg", pad(Buffer.from([0xff, 0xfb, 0x90, 0x64])), 202],
    ["audio/webm", ebml("matroska"), 415],
    ["audio/mp4", ftyp("heic"), 415],
    ["audio/mpeg", pad(Buffer.from([0xff, 0xfe, 0x41, 0x00])), 415],
  ]) assert.equal(await uploadStatus(type, bytes), status, `${type} ${bytes.subarray(0, 12).toString("hex")}`);
  assert.equal(records.length, 6);

  // The facade must close even when the client requests keep-alive.
  for (const connection of ["close", "keep-alive"]) {
    const refused = await uploadResponse(base, "/demo/uploads/audio?idempotency_key=audio-key-0002", {
      Connection: connection,
      "Content-Type": "audio/wav",
      "Content-Length": String(25 * 1024 * 1024 + 1),
    });
    assert.equal(refused.status, 413, connection);
    assert.equal(refused.headers.connection, "close", connection);
    assert.deepEqual(JSON.parse(refused.data), {
      code: "demo_request_failed",
      message: "Le fichier audio dépasse la taille maximale de 25 Mo.",
      retryable: false,
    });
  }
  assert.equal(records.length, 6);
});

test("a preview request starts a fresh engine read while an abandoned read unwinds", () => {
  execFileSync(process.execPath, ["--input-type=module", "--eval", `
    import assert from "node:assert/strict";
    import { EventEmitter, once } from "node:events";
    import http from "node:http";
    import { Readable } from "node:stream";
    import { mock } from "node:test";

    const started = Promise.withResolvers();
    const aborted = Promise.withResolvers();
    let abandoned;
    let previewReads = 0;
    mock.method(http, "request", (url, { method, signal }, receive) => {
      const request = new EventEmitter();
      request.end = () => {
        const preview = url.pathname.endsWith("/content");
        if (preview && ++previewReads === 1) {
          abandoned = request;
          // Hold the transport's error until after the replacement answers.
          signal.addEventListener("abort", aborted.resolve, { once: true });
          started.resolve();
          return;
        }
        const corpus = { corpus_id: "demo", effective_retrieval: { fields: [] } };
        const data = url.pathname.startsWith("/v0/corpora") ? corpus : { source: { corpus_id: "demo" } };
        receive(Object.assign(Readable.from([Buffer.from(preview ? "image bytes" : JSON.stringify(data))]), {
          statusCode: method === "POST" ? 201 : 200,
          headers: preview ? { "content-type": "image/jpeg", etag: '"photo"' } : { "content-type": "application/json" },
        }));
      };
      return request;
    });
    let server;
    const listen = http.Server.prototype.listen;
    mock.method(http.Server.prototype, "listen", function (...args) {
      server = this;
      return listen.apply(this, args);
    });
    await import("./server.mjs");
    if (!server.listening) await once(server, "listening");
    try {
      const url = "http://127.0.0.1:" + server.address().port
        + "/demo/explore/records/photo/versions/v1/parts/image/content?variant=preview";
      const leaving = new AbortController();
      const first = assert.rejects(fetch(url, { signal: leaving.signal }), { name: "AbortError" });
      await started.promise;
      leaving.abort();
      await Promise.all([first, aborted.promise]);

      const replacement = await fetch(url, { signal: AbortSignal.timeout(2000) });
      assert.equal(replacement.status, 200);
      assert.equal(await replacement.text(), "image bytes");
      assert.equal(previewReads, 2);
    } finally {
      abandoned?.emit("error", new Error("abandoned preview cancelled"));
      server.closeAllConnections();
      server.close();
    }
  `], {
    cwd: new URL("../", import.meta.url),
    env: {
      HOST: "127.0.0.1",
      PORT: "0",
      QUIVR_DEMO_WARM_FACETS: "false",
      QUIVR_API_URL: "http://127.0.0.1:1",
      QUIVR_API_KEY: "fixture-server-key",
    },
    timeout: 5000,
  });
});

// Image previews (OpenBoard #33496): concurrent requests share one engine read,
// the bytes are kept within strict caps, and every use is still revalidated by
// the engine behind the session and corpus gates.
test("previews share one engine read, stay revalidated, bounded and scoped, and never cache ranges, errors or audio", async (t) => {
  const preview = Buffer.concat([SAMPLE_JPEG, Buffer.alloc(2048, 3)]);
  const big = Buffer.alloc(300 * 1024, 5);
  const budget = Buffer.alloc(256 * 1024, 9);
  const audio = Buffer.alloc(1024, 1);
  const seen = [];
  const quarantined = new Set();
  let hold;
  let failing = false;
  const core = http.createServer(async (req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (url.pathname === "/v0/corpora" && req.method === "GET")
      return json(200, { items: [{ corpus_id: "demo", name: "Espace démo" }] });
    if (url.pathname === "/v0/corpora/demo")
      return json(200, { corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } });
    const record = url.pathname.match(/^\/v0\/records\/([^/]+)$/);
    if (record) {
      const corpus = record[1] === "rec_private" ? "private-corpus" : "demo";
      return json(200, { record_id: record[1], source: { corpus_id: corpus, namespace: "photos" } });
    }
    const content = url.pathname.match(/^\/v0\/records\/([^/]+)\/versions\/([^/]+)\/parts\/([^/]+)\/content$/);
    if (!content) return json(404, { code: "not_found" });
    const [, recordId, , partKey] = content.map(decodeURIComponent);
    seen.push({
      recordId,
      partKey,
      variant: url.searchParams.get("variant"),
      validator: req.headers["if-none-match"],
      range: req.headers.range,
    });
    if (hold) await hold;
    if (failing) return json(503, { code: "dependency_unavailable", retryable: true });
    if (quarantined.has(recordId)) return json(404, { code: "not_found" });
    const etag = `"${recordId}-${partKey}"`;
    if (req.headers["if-none-match"] === etag) {
      res.writeHead(304, { ETag: etag });
      return res.end();
    }
    if (partKey === "image") {
      res.writeHead(200, { "Content-Type": "image/jpeg", "Content-Length": String(preview.length), ETag: etag });
      return res.end(preview);
    }
    if (partKey === "big") {
      res.writeHead(200, { "Content-Type": "image/jpeg", "Content-Length": String(big.length), ETag: etag });
      return res.end(big);
    }
    if (partKey === "chunked") {
      // No length: the facade learns it is over the cap while reading.
      res.writeHead(200, { "Content-Type": "image/jpeg", ETag: etag });
      for (let at = 0; at < big.length; at += 64 * 1024) res.write(big.subarray(at, at + 64 * 1024));
      return res.end();
    }
    if (partKey === "budget") {
      res.writeHead(200, { "Content-Type": "image/webp", "Content-Length": String(budget.length), ETag: etag });
      return res.end(budget);
    }
    if (partKey === "audio") {
      res.writeHead(200, { "Content-Type": "audio/mpeg", "Content-Length": String(audio.length), ETag: etag });
      return res.end(audio);
    }
    if (partKey === "untagged") {
      res.writeHead(200, { "Content-Type": "image/jpeg", "Content-Length": String(preview.length) });
      return res.end(preview);
    }
    json(404, { code: "not_found" });
  });
  core.listen(0, "127.0.0.1");
  await once(core, "listening");
  t.after(() => {
    core.closeAllConnections();
    core.close();
  });
  const base = await startDemo(t, core.address().port, { DEMO_PASSWORD: "secret", DEMO_PREVIEW_TTL_MS: "400" });
  const login = await fetch(`${base}/demo/login`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ password: "secret" }),
  });
  assert.equal(login.status, 200);
  const cookie = login.headers.get("set-cookie").split(";")[0];
  const url = (recordId, partKey = "image", variant = "preview") =>
    `${base}/demo/explore/records/${recordId}/versions/v_1/parts/${partKey}/content?variant=${variant}`;
  const get = (target, headers = {}, init = {}) => fetch(target, { ...init, headers: { Cookie: cookie, ...headers } });
  const reads = (recordId, partKey = "image") => seen.filter((c) => c.recordId === recordId && c.partKey === partKey);
  const expectedCsp =
    "default-src 'none'; sandbox; frame-ancestors 'none'; base-uri 'none'; form-action 'none'";

  // A cold grid: 24 identical previews in flight read the engine once.
  let release;
  hold = new Promise((resolve) => { release = resolve; });
  const fanout = Array.from({ length: 24 }, () => get(url("rec_a")));
  while (reads("rec_a").length < 1) await delay(5);
  await delay(100);
  release();
  hold = undefined;
  const answers = await Promise.all(fanout);
  for (const answer of answers) {
    assert.equal(answer.status, 200);
    assert.equal(answer.headers.get("content-type"), "image/jpeg");
    assert.equal(answer.headers.get("content-disposition"), "inline");
    assert.equal(answer.headers.get("cache-control"), "private, no-cache");
    assert.equal(answer.headers.get("x-content-type-options"), "nosniff");
    assert.equal(answer.headers.get("content-security-policy"), expectedCsp);
    assert.equal(answer.headers.get("etag"), 'W/"rec_a-image"');
    assert.equal(answer.headers.get("content-length"), String(preview.length));
    assert.deepEqual(Buffer.from(await answer.arrayBuffer()), preview);
  }
  assert.deepEqual(reads("rec_a"), [
    { recordId: "rec_a", partKey: "image", variant: "preview", validator: undefined, range: undefined },
  ]);

  // A warm preview is still revalidated by the engine with the kept validator,
  // and a concurrent warm grid shares that one revalidation.
  hold = new Promise((resolve) => { release = resolve; });
  const warmFanout = Array.from({ length: 24 }, () => get(url("rec_a")));
  while (reads("rec_a").length < 2) await delay(5);
  await delay(100);
  release();
  hold = undefined;
  for (const answer of await Promise.all(warmFanout)) {
    assert.equal(answer.status, 200);
    assert.deepEqual(Buffer.from(await answer.arrayBuffer()), preview);
  }
  assert.equal(reads("rec_a").length, 2);
  assert.equal(reads("rec_a")[1].validator, '"rec_a-image"');

  // A browser holding the bytes gets a 304 once the engine confirms them.
  const notModified = await get(url("rec_a"), { "If-None-Match": 'W/"rec_a-image"' });
  assert.equal(notModified.status, 304);
  assert.equal(notModified.headers.get("etag"), 'W/"rec_a-image"');
  assert.equal(notModified.headers.get("cache-control"), "private, no-cache");
  assert.equal(notModified.headers.get("content-security-policy"), expectedCsp);
  assert.equal((await notModified.arrayBuffer()).byteLength, 0);
  assert.equal(reads("rec_a").length, 3);
  assert.equal(reads("rec_a")[2].validator, '"rec_a-image"');

  // Kept bytes still need a session, and never reach a record of another corpus.
  const beforeGates = seen.length;
  const anonymous = await fetch(url("rec_a"));
  assert.equal(anonymous.status, 401);
  assert.equal(anonymous.headers.get("cache-control"), "no-store");
  const outside = await get(url("rec_private"));
  assert.equal(outside.status, 404);
  assert.equal(seen.length, beforeGates, "gates answer before any part content read");

  // A Range request reads the engine on its own, without the kept validator.
  const ranged = await get(url("rec_a"), { Range: "bytes=0-9" });
  assert.equal(ranged.status, 200);
  assert.deepEqual(Buffer.from(await ranged.arrayBuffer()), preview);
  assert.deepEqual(reads("rec_a").at(-1), {
    recordId: "rec_a", partKey: "image", variant: "preview", validator: undefined, range: undefined,
  });

  // The engine quarantining a version hides the kept bytes and forgets them.
  quarantined.add("rec_a");
  const hidden = await get(url("rec_a"));
  assert.equal(hidden.status, 404);
  assert.equal(hidden.headers.get("cache-control"), "no-store");
  quarantined.delete("rec_a");
  const refetched = await get(url("rec_a"));
  assert.equal(refetched.status, 200);
  assert.deepEqual(Buffer.from(await refetched.arrayBuffer()), preview);
  assert.equal(reads("rec_a").at(-1).validator, undefined, "a quarantined preview was evicted");

  // Engine errors are shared by the waiting requests but never kept.
  failing = true;
  const failed = await Promise.all([get(url("rec_err")), get(url("rec_err"))]);
  assert.deepEqual(failed.map((r) => r.status), [503, 503]);
  assert.ok(failed.every((r) => r.headers.get("cache-control") === "no-store"));
  assert.equal(reads("rec_err").length, 1);
  failing = false;
  const recovered = await get(url("rec_err"));
  assert.equal(recovered.status, 200);
  await recovered.arrayBuffer();
  assert.equal(reads("rec_err").at(-1).validator, undefined);

  // Over the per-preview cap (declared or discovered while reading), audio and
  // untagged answers stream through every request and are never kept.
  for (const [partKey, bytes, type] of [
    ["big", big, "image/jpeg"],
    ["chunked", big, "image/jpeg"],
    ["audio", audio, "audio/mpeg"],
    ["untagged", preview, "image/jpeg"],
  ]) {
    const together = await Promise.all([get(url("rec_b", partKey)), get(url("rec_b", partKey))]);
    for (const answer of together) {
      assert.equal(answer.status, 200, partKey);
      assert.equal(answer.headers.get("content-type"), type, partKey);
      assert.deepEqual(Buffer.from(await answer.arrayBuffer()), bytes, partKey);
    }
    const again = await get(url("rec_b", partKey));
    assert.deepEqual(Buffer.from(await again.arrayBuffer()), bytes, partKey);
    assert.ok(reads("rec_b", partKey).every((c) => c.validator === undefined), `${partKey} is never kept`);
  }

  // Thumbnails and originals keep their own paths; originals are never kept.
  const original = await get(url("rec_c", "image", "original"));
  await original.arrayBuffer();
  await (await get(url("rec_c", "image", "original"))).arrayBuffer();
  assert.ok(reads("rec_c").every((c) => c.validator === undefined && c.variant === "original"));

  // A request leaving does not cancel the read the others wait on.
  hold = new Promise((resolve) => { release = resolve; });
  const leaving = new AbortController();
  const left = get(url("rec_d"), {}, { signal: leaving.signal }).catch((error) => error);
  const staying = get(url("rec_d"));
  while (reads("rec_d").length < 1) await delay(5);
  await delay(30);
  leaving.abort();
  assert.equal((await left).name, "AbortError");
  release();
  hold = undefined;
  const stayed = await staying;
  assert.equal(stayed.status, 200);
  assert.deepEqual(Buffer.from(await stayed.arrayBuffer()), preview);
  assert.equal(reads("rec_d").length, 1);

  // Kept previews expire after their TTL and are read in full again.
  await delay(450);
  await (await get(url("rec_d"))).arrayBuffer();
  assert.equal(reads("rec_d").at(-1).validator, undefined, "an expired preview is read again in full");

  // The byte budget (32 MiB of previews up to 256 KiB) evicts the least recently used.
  for (let i = 0; i < 130; i++) {
    const answer = await get(url(`rec_lru_${i}`, "budget"));
    assert.equal(answer.status, 200);
    assert.equal((await answer.arrayBuffer()).byteLength, budget.length);
  }
  await (await get(url("rec_lru_129", "budget"))).arrayBuffer();
  assert.equal(reads("rec_lru_129", "budget").at(-1).validator, '"rec_lru_129-budget"', "the newest is kept");
  await (await get(url("rec_lru_0", "budget"))).arrayBuffer();
  assert.equal(reads("rec_lru_0", "budget").at(-1).validator, undefined, "the oldest was evicted by the byte budget");
});

// Thumbnails (OpenBoard #34017): concurrent requests for one immutable
// thumbnail share a single engine read, the shared flight keeps the exact
// head the engine answered, and a caller that leaves only stops its own wait.
test("concurrent thumbnails share one engine read and release a stream when its last caller leaves", async (t) => {
  const thumbBytes = SAMPLE_JPEG;
  const oversized = Buffer.alloc((2 << 20) + 1, 0x42);
  let streaming;
  let contentReads = 0;
  let hold;
  const validators = [];
  const core = http.createServer(async (req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (req.method === "GET" && url.pathname === "/v0/corpora")
      return json(200, { items: [{ corpus_id: "demo", name: "Espace démo" }] });
    if (req.method === "POST" && url.pathname === "/v0/corpora")
      return json(201, { corpus_id: "demo", name: "Espace démo" });
    if (req.method === "GET" && url.pathname === "/v0/corpora/demo")
      return json(200, { corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } });
    if (req.method === "GET" && url.pathname === "/v0/records/rec_thumb")
      return json(200, { record_id: "rec_thumb", source: { corpus_id: "demo", namespace: "photos" }, current_version_id: "v_1" });
    const content = url.pathname.match(
      /^\/v0\/records\/([^/]+)\/versions\/([^/]+)\/parts\/([^/]+)\/content$/,
    );
    if (req.method === "GET" && content) {
      contentReads += 1;
      validators.push(req.headers["if-none-match"]);
      if (hold) await hold;
      const etag = '"thumb-shared"';
      if (content[3] === "chunked") {
        streaming = res;
        res.writeHead(200, { "Content-Type": "image/jpeg", ETag: etag });
        res.write(oversized);
        return;
      }
      if (req.headers["if-none-match"] === etag) {
        res.writeHead(304, { ETag: etag });
        return res.end();
      }
      res.writeHead(200, {
        "Content-Type": "image/jpeg",
        "Content-Length": String(thumbBytes.length),
        ETag: etag,
      });
      return res.end(thumbBytes);
    }
    json(404, { code: "not_found" });
  });
  core.listen(0, "127.0.0.1");
  await once(core, "listening");
  t.after(() => {
    core.closeAllConnections();
    core.close();
  });
  // Observe the facade's upstream disconnect directly, without the test relay.
  const { base } = await spawnDemo(t, core.address().port);
  const thumbURL = `${base}/demo/explore/records/rec_thumb/versions/v_1/parts/image/content?variant=thumbnail`;
  const expectedCsp =
    "default-src 'none'; sandbox; frame-ancestors 'none'; base-uri 'none'; form-action 'none'";

  // Before: 20 cold requests would read the engine 20 times. After: they
  // share one read and every answer carries the engine's exact head.
  let release;
  hold = new Promise((resolve) => { release = resolve; });
  const cold = Array.from({ length: 20 }, () => fetch(thumbURL));
  while (contentReads < 1) await delay(5);
  await delay(80);
  assert.equal(contentReads, 1, "one in-flight read answers every waiter");
  release();
  hold = undefined;
  for (const answer of await Promise.all(cold)) {
    assert.equal(answer.status, 200);
    assert.equal(answer.headers.get("content-type"), "image/jpeg");
    assert.equal(answer.headers.get("content-disposition"), "inline");
    assert.equal(answer.headers.get("cache-control"), "private, no-cache");
    assert.equal(answer.headers.get("etag"), 'W/"thumb-shared"');
    assert.equal(answer.headers.get("x-content-type-options"), "nosniff");
    assert.equal(answer.headers.get("content-security-policy"), expectedCsp);
    assert.equal(answer.headers.get("content-length"), String(thumbBytes.length));
    assert.deepEqual(Buffer.from(await answer.arrayBuffer()), thumbBytes);
  }
  assert.equal(contentReads, 1, "20 concurrent cold fetches -> 1 upstream call");
  assert.deepEqual(validators, [undefined], "the cold read forwards no browser validator");

  // A warm grid shares one revalidation too, and the engine still rechecks it.
  const warmBefore = contentReads;
  hold = new Promise((resolve) => { release = resolve; });
  const warm = Array.from({ length: 20 }, () => fetch(thumbURL));
  while (contentReads < warmBefore + 1) await delay(5);
  await delay(80);
  release();
  hold = undefined;
  for (const answer of await Promise.all(warm)) {
    assert.equal(answer.status, 200);
    assert.deepEqual(Buffer.from(await answer.arrayBuffer()), thumbBytes);
  }
  assert.equal(contentReads, warmBefore + 1, "20 concurrent warm fetches -> 1 upstream revalidation");
  assert.equal(validators.at(-1), '"thumb-shared"', "the shared revalidation uses the kept validator");

  // Caller 1 leaving must not fail caller 2 or start a second engine read.
  const abortBefore = contentReads;
  hold = new Promise((resolve) => { release = resolve; });
  const staying = fetch(thumbURL);
  while (contentReads < abortBefore + 1) await delay(5);
  const leaving = new AbortController();
  const left = fetch(thumbURL, { signal: leaving.signal }).catch((error) => error);
  await delay(80);
  leaving.abort();
  assert.equal((await left).name, "AbortError", "the leaving caller is the only one rejected");
  release();
  hold = undefined;
  const stayed = await staying;
  assert.equal(stayed.status, 200);
  assert.deepEqual(Buffer.from(await stayed.arrayBuffer()), thumbBytes);
  assert.equal(contentReads, abortBefore + 1, "the leaving caller did not abort or duplicate the shared read");

  // The engine has crossed the byte cap without declaring a length. It
  // sends nothing else, so only a downstream cancellation can free it.
  const large = await fetch(thumbURL.replace("/image/", "/chunked/"));
  const reader = large.body.getReader();
  let received = 0;
  while (received < oversized.length) {
    const chunk = await reader.read();
    assert.ok(!chunk.done, "the part is still streaming");
    received += chunk.value.length;
  }
  const closed = once(streaming, "close", { signal: AbortSignal.timeout(2000) });
  await reader.cancel();
  await assert.doesNotReject(closed, "the abandoned thumbnail must release the engine connection");
});

// Connector kinds (OpenBoard #34017): a short stale-while-revalidate cache
// keeps repeated UI loads off the core, and a connector mutation invalidates it.
test("connector kinds are cached stale-while-revalidate and invalidated by mutations", async (t) => {
  let revision = "v1";
  let kindReads = 0;
  const core = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const url = new URL(req.url, "http://127.0.0.1");
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (req.method === "GET" && url.pathname === "/v0/corpora")
      return json(200, { items: [{ corpus_id: "demo", name: "Espace démo" }] });
    if (req.method === "GET" && url.pathname === "/v0/corpora/demo")
      return json(200, { corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } });
    if (req.method === "GET" && url.pathname === "/v0/connector-kinds") {
      kindReads += 1;
      return json(200, { items: [{ kind: "rss" }, { kind: "web" }], revision });
    }
    if (req.method === "POST" && url.pathname === "/v0/connectors")
      return json(200, {
        connector_id: "connector_x",
        corpus_id: "demo",
        source_namespace: "wire-demo",
        kind: "web",
      });
    json(404, { code: "not_found" });
  });
  core.listen(0, "127.0.0.1");
  await once(core, "listening");
  t.after(() => {
    core.closeAllConnections();
    core.close();
  });
  const base = await startDemo(t, core.address().port, { DEMO_CONNECTOR_KINDS_MS: "200" });
  const kinds = async () => {
    const response = await fetch(`${base}/v0/connector-kinds`);
    return { status: response.status, data: await response.json() };
  };

  // Repeated loads within the fresh window read the core once.
  const first = await Promise.all(Array.from({ length: 4 }, kinds));
  for (const answer of first) {
    assert.equal(answer.status, 200);
    assert.deepEqual(answer.data, { items: [{ kind: "rss" }, { kind: "web" }], revision: "v1" });
  }
  assert.equal(kindReads, 1, "a cold burst of connector-kind loads reads the core once");

  // Within the fresh window the kept list is served, even after the engine changed.
  revision = "v2";
  assert.equal((await kinds()).data.revision, "v1");
  assert.equal(kindReads, 1, "a fresh hit does not reach the core");

  // Past the fresh window the stale list is served while one revalidation runs,
  // then the new list is kept.
  await delay(300);
  assert.equal((await kinds()).data.revision, "v1", "a stale hit answers immediately");
  let refreshed;
  const deadline = Date.now() + 2000;
  do {
    refreshed = await kinds();
    if (refreshed.data.revision === "v2") break;
    await delay(20);
  } while (Date.now() < deadline);
  assert.equal(refreshed.data.revision, "v2");
  assert.equal(kindReads, 2, "one background revalidation refreshes the kept list");

  // A connector mutation drops the list so the next load reads the core.
  revision = "v3";
  const created = await fetch(`${base}/v0/connectors`, {
    method: "POST",
    headers: { Origin: base, "Content-Type": "application/json" },
    body: JSON.stringify({ corpus_id: "demo", source_namespace: "wire-demo", kind: "web" }),
  });
  assert.equal(created.status, 200);
  await created.arrayBuffer();
  assert.equal((await kinds()).data.revision, "v3");
  assert.equal(kindReads, 3, "the connector mutation invalidated the cache");
});

// Catalog reads (OpenBoard #34017, Audit #1 P2 #8): the index is built with
// the facade's shared record/version cache, so versions the Explorer already
// read are not read again from the engine for the build.
test("the catalog reuses the shared record and version cache", async (t) => {
  const acceptedAt = new Date().toISOString();
  const record = {
    record_id: "rec_shared",
    source: { corpus_id: "demo", namespace: "wire", record_key: "rec_shared" },
    withdrawn: false,
    current_version_id: "v_shared",
  };
  const version = {
    record_id: "rec_shared",
    version_id: "v_shared",
    accepted_at: acceptedAt,
    manifest: {
      parts: [{ key: "title", role: "title", content: { kind: "text", text: "Shared title" } }],
    },
  };
  let lookups = 0;
  let versionReads = 0;
  const within = (after, before) =>
    Date.parse(acceptedAt) >= after && Date.parse(acceptedAt) < before;
  const core = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const url = new URL(req.url, "http://127.0.0.1");
    const json = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    if (req.method === "GET" && url.pathname === "/v0/corpora")
      return json(200, { items: [{ corpus_id: "demo", name: "Espace démo" }] });
    if (req.method === "GET" && url.pathname === "/v0/corpora/demo")
      return json(200, { corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } });
    if (req.method === "GET" && url.pathname === "/v0/changes")
      return json(200, { items: [], next_cursor: "c0" });
    if (req.method === "GET" && url.pathname === "/v0/changes/stream")
      return json(404, { code: "not_found" });
    if (req.method === "GET" && url.pathname === "/v0/subscriptions")
      return json(404, { code: "not_found" });
    if (req.method === "GET" && url.pathname === "/v0/records/count") {
      const after = Date.parse(url.searchParams.get("accepted_after") || "") || -Infinity;
      const before = Date.parse(url.searchParams.get("accepted_before") || "") || Infinity;
      return json(200, { count: within(after, before) ? 1 : 0 });
    }
    if (req.method === "GET" && url.pathname === "/v0/records") {
      const after = Date.parse(url.searchParams.get("accepted_after") || "") || -Infinity;
      const before = Date.parse(url.searchParams.get("accepted_before") || "") || Infinity;
      return json(200, { items: within(after, before) ? [record] : [] });
    }
    if (req.method === "POST" && url.pathname === "/v0/records/lookup") {
      lookups += 1;
      const body = JSON.parse(Buffer.concat(chunks).toString("utf8") || "{}");
      return json(200, {
        items: (body.items || []).map((entry, index) => ({
          index,
          record: { ...record, record_id: entry.record_id },
          version: { ...version, version_id: entry.version_id },
        })),
      });
    }
    if (req.method === "GET" && url.pathname === "/v0/records/rec_shared")
      return json(200, record);
    if (req.method === "GET" && url.pathname === "/v0/records/rec_shared/versions/v_shared") {
      versionReads += 1;
      return json(200, version);
    }
    json(404, { code: "not_found" });
  });
  core.listen(0, "127.0.0.1");
  await once(core, "listening");
  t.after(() => {
    core.closeAllConnections();
    core.close();
  });
  const base = await startDemo(t, core.address().port);

  // The Explorer reads the Record and its Version into the shared cache.
  const primed = await fetch(`${base}/demo/explore/records/rec_shared`);
  assert.equal(primed.status, 200);
  assert.equal((await primed.json()).version.version_id, "v_shared");
  assert.equal(versionReads, 1);
  assert.equal(lookups, 0);

  // The catalog build finds that Version in the shared cache instead of
  // reading it again, by lookup or by a single Version read.
  const built = async () => {
    const response = await fetch(`${base}/demo/sources/stats`);
    assert.equal(response.status, 200);
    return response.json();
  };
  const deadline = Date.now() + 5000;
  let stats;
  do {
    stats = await built();
    if (!stats.building) break;
    await delay(25);
  } while (Date.now() < deadline);
  assert.equal(stats.building, false, "the catalog build finished");
  assert.equal(versionReads, 1, "the catalog did not read the cached Version again");
  assert.equal(lookups, 0, "the catalog did not look up a Version already cached");
});

test("JSON upstream calls decode single-chunk, multi-chunk, gzipped, and capped bodies directly", async (t) => {
  const acceptedAt = new Date().toISOString();
  const largeLookupText = "x".repeat(2_200_000);
  const upstream = http.createServer(async (req, res) => {
    const reqChunks = [];
    for await (const chunk of req) reqChunks.push(chunk);
    const url = new URL(req.url, "http://127.0.0.1");
    if (req.method === "GET" && url.pathname === "/v0/connectors") {
      const mode = url.searchParams.get("page_cursor") || "single";
      if (mode === "single") {
        res.writeHead(200, {
          "Content-Type": "application/json",
          "Server-Timing": "db;dur=1.2",
        });
        return res.end(JSON.stringify({ items: [{ connector_id: "c1", corpus_id: "demo", source_namespace: "wire" }] }));
      }
      if (mode === "chunked") {
        res.writeHead(200, { "Content-Type": "application/json" });
        const full = JSON.stringify({ items: [{ connector_id: "c2", corpus_id: "demo", source_namespace: "wire" }] });
        for (let i = 0; i < full.length; i += 17) res.write(full.slice(i, i + 17));
        return res.end();
      }
      if (mode === "gzip") {
        const gz = zlib.gzipSync(
          JSON.stringify({ items: [{ connector_id: "c3", corpus_id: "demo", source_namespace: "wire" }] }),
        );
        res.writeHead(200, { "Content-Type": "application/json", "Content-Encoding": "gzip" });
        return res.end(gz);
      }
      if (mode === "oversized") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ items: [{ connector_id: "big", corpus_id: "demo", pad: "a".repeat((2 << 20) + 1024) }] }));
      }
    }
    if (req.method === "GET" && url.pathname === "/v0/records") {
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({
        items: [{
          record_id: "rec_big_lookup",
          source: { corpus_id: "demo", namespace: "wire", record_key: "rec_big_lookup" },
          withdrawn: false,
          current_version_id: "v_big",
        }],
      }));
    }
    if (req.method === "POST" && url.pathname === "/v0/records/lookup") {
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({
        items: [{
          index: 0,
          record: {
            record_id: "rec_big_lookup",
            source: { corpus_id: "demo", namespace: "wire", record_key: "rec_big_lookup" },
            withdrawn: false,
            current_version_id: "v_big",
          },
          version: {
            record_id: "rec_big_lookup",
            version_id: "v_big",
            accepted_at: acceptedAt,
            manifest: { parts: [{ key: "body", role: "body", content: { kind: "text", text: largeLookupText } }] },
          },
        }],
      }));
    }
    res.writeHead(404, { "Content-Type": "application/json" });
    res.end('{"code":"not_found"}');
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });
  const base = await startDemo(t, upstream.address().port);

  // Single-chunk response preserves Server-Timing and body.
  const single = await fetch(`${base}/v0/connectors?page_cursor=single`);
  assert.equal(single.status, 200);
  assert.match(single.headers.get("server-timing"), /^db;dur=1\.2, core;dur=[\d.]+;desc="\d+ calls?"$/);
  assert.equal((await single.json()).items[0].connector_id, "c1");

  // Multi-chunk response reassembles cleanly.
  const chunked = await fetch(`${base}/v0/connectors?page_cursor=chunked`);
  assert.equal(chunked.status, 200);
  assert.equal((await chunked.json()).items[0].connector_id, "c2");

  // Gzip-encoded upstream JSON is decompressed on the Node Readable path.
  const gzipped = await fetch(`${base}/v0/connectors?page_cursor=gzip`);
  assert.equal(gzipped.status, 200);
  assert.equal((await gzipped.json()).items[0].connector_id, "c3");

  // Responses over 2 MiB on standard endpoints are rejected as 502.
  const oversized = await fetch(`${base}/v0/connectors?page_cursor=oversized`);
  assert.equal(oversized.status, 502);

  // /v0/records/lookup keeps its 32 MiB cap (a >2 MiB lookup still succeeds).
  const explored = await fetch(`${base}/demo/explore`);
  assert.equal(explored.status, 200);
  const page = await explored.json();
  assert.equal(page.items[0].record_id, "rec_big_lookup");
});

test("Accept-Encoding fast-path preserves q=0 refusal and GET 200 JSON reuses compressed LRU entries", async (t) => {
  let revision = 0;
  const payloadFor = (rev) => ({
    lru_probe: true,
    revision: rev,
    items: Array.from({ length: 40 }, (_, i) => ({
      connector_id: `c_${rev}_${i}`,
      corpus_id: "demo",
      kind: "rss",
      source_namespace: `Source ${rev}-${i}`,
      enabled: true,
    })),
  });
  const upstream = http.createServer((req, res) => {
    req.resume();
    if (req.method === "POST" && req.url === "/v0/corpora") {
      res.writeHead(201, { "Content-Type": "application/json" });
      return res.end('{"corpus_id":"demo","name":"Espace démo","effective_retrieval":{"fields":[]}}');
    }
    if (req.method === "GET" && req.url === "/v0/corpora/demo") {
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end('{"corpus_id":"demo","name":"Espace démo","effective_retrieval":{"fields":[]}}');
    }
    res.writeHead(200, { "Content-Type": "application/json" });
    res.end(JSON.stringify(payloadFor(revision)));
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });

  // Run server.mjs in an async child process with zlib.brotliCompress and zlib.gzip
  // wrapped so we can directly observe compression cache hits and misses while the
  // parent event loop services the fake upstream.
  const child = spawn(process.execPath, ["--input-type=module", "--eval", `
    import assert from "node:assert/strict";
    import http from "node:http";
    import zlib from "node:zlib";

    let brCalls = 0;
    let gzipCalls = 0;
    const origBr = zlib.brotliCompress;
    const origGzip = zlib.gzip;
    // Ignore background pre-compression of built dist/ assets at startup;
    // count only compressions of this test's JSON probe payload.
    const isProbePayload = (buf) =>
      Buffer.isBuffer(buf) && buf.includes('"lru_probe":true');
    zlib.brotliCompress = function (buf, ...rest) {
      if (isProbePayload(buf)) brCalls++;
      return origBr.call(this, buf, ...rest);
    };
    zlib.gzip = function (buf, ...rest) {
      if (isProbePayload(buf)) gzipCalls++;
      return origGzip.call(this, buf, ...rest);
    };

    const portPromise = new Promise((resolve) => {
      const origListen = http.Server.prototype.listen;
      http.Server.prototype.listen = function (...args) {
        this.once("listening", () => resolve(this.address().port));
        return origListen.apply(this, args);
      };
    });
    await import("./server.mjs");
    const port = await portPromise;

    const req = (path, headers = {}, method = "GET", body) => new Promise((resolve, reject) => {
      const r = http.request({ host: "127.0.0.1", port, path, method, headers }, (res) => {
        const chunks = [];
        res.on("data", (c) => chunks.push(c));
        res.on("end", () => resolve({ status: res.statusCode, headers: res.headers, body: Buffer.concat(chunks) }));
      });
      r.on("error", reject);
      r.end(body);
    });
    const decode = ({ headers, body }) =>
      headers["content-encoding"] === "br" ? zlib.brotliDecompressSync(body) :
      headers["content-encoding"] === "gzip" ? zlib.gunzipSync(body) : body;

    // 1. Accept-Encoding fast-path (no ";") and slow-path (with ";") cases.
    const cases = [
      ["gzip, deflate, br, zstd", "br"],
      ["GZIP, DEFLATE", "gzip"],
      ["  BR  ", "br"],
      ["x-gzip", undefined],
      ["zbr, br2, mygzip", undefined],
      ["br;q=0, gzip", "gzip"],
      ["br;q=0.000, gzip", "gzip"],
      ["br; q=0 , gzip; q=0.8", "gzip"],
      ["br;q=0, gzip;q=0", undefined],
      ["br;q=0.5, gzip;q=1.0", "br"],
      ["br;q=0, br", "br"],
    ];
    for (const [header, expected] of cases) {
      const res = await req("/v0/connectors", { "Accept-Encoding": header });
      assert.equal(res.status, 200, header);
      assert.equal(res.headers["content-encoding"], expected, header);
      assert.equal(res.headers.vary, "Accept-Encoding", header);
      assert.equal(JSON.parse(decode(res)).revision, 0, header);
    }

    // 2. Compressed GET 200 JSON LRU cache hit: brotli and gzip each compressed only once
    // across all matching GET 200 requests above and repeated requests below.
    assert.equal(brCalls, 1, "br compressed once for identical GET 200 ETag");
    assert.equal(gzipCalls, 1, "gzip compressed once for identical GET 200 ETag");
    const repeatBr = await req("/v0/connectors", { "Accept-Encoding": "br" });
    assert.equal(repeatBr.headers["content-encoding"], "br");
    assert.equal(repeatBr.headers.vary, "Accept-Encoding");
    assert.equal(brCalls, 1, "repeated br GET 200 served from compressed LRU");

    // 3. POST 200 is compressed but NOT cached in the GET 200 LRU.
    const brBeforePost = brCalls;
    for (let i = 0; i < 2; i++) {
      const post = await req(
        "/v0/search",
        {
          Origin: \`http://127.0.0.1:\${port}\`,
          "Content-Type": "application/json",
          "Accept-Encoding": "br",
        },
        "POST",
        JSON.stringify({ query: "q", corpus_ids: ["demo"] }),
      );
      assert.equal(post.status, 200);
      assert.equal(post.headers["content-encoding"], "br");
      assert.equal(post.headers.vary, "Accept-Encoding");
      assert.equal(post.headers["cache-control"], "no-store");
    }
    assert.equal(brCalls, brBeforePost + 2, "POST 200 responses bypass GET compressed LRU");

    process.exit(0);
  `], {
    cwd: new URL("../", import.meta.url),
    env: {
      HOST: "127.0.0.1",
      PORT: "0",
      QUIVR_DEMO_WARM_FACETS: "false",
      DEMO_PASSWORD: "",
      QUIVR_API_URL: `http://127.0.0.1:${upstream.address().port}`,
      QUIVR_API_KEY: "fixture-server-key",
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  let stdout = "";
  let stderr = "";
  child.stdout.on("data", (chunk) => { stdout += chunk; });
  child.stderr.on("data", (chunk) => { stderr += chunk; });
  const [exitCode] = await once(child, "exit");
  assert.equal(exitCode, 0, stderr || stdout);
  assert.equal(stdout.includes("listening"), true);

  // Also verify LRU eviction past 64 distinct GET 200 payloads returns exact data for every revision.
  const base = await startDemo(t, upstream.address().port);
  for (let rev = 1; rev <= 70; rev++) {
    revision = rev;
    const res = await raw(`${base}/v0/connectors`, { "Accept-Encoding": "br" });
    assert.equal(res.status, 200);
    assert.equal(res.headers["content-encoding"], "br");
    assert.equal(res.headers.vary, "Accept-Encoding");
    assert.equal(JSON.parse(decode(res)).revision, rev);
  }
});

test("logoFor enforces the 16 MiB byte cap with O(1) byte accounting", async (t) => {
  // Valid 500 KiB PNG (under feeds.mjs MAX_LOGO_BYTES = 512 KiB).
  const bigPng = Buffer.alloc(500 << 10, 0x2a);
  Buffer.from("89504e470d0a1a0a0000000d494844520000004000000040", "hex").copy(bigPng, 0);
  const iconHits = new Map();
  const site = http.createServer((req, res) => {
    const host = `http://${req.headers.host}`;
    const feedMatch = req.url.match(/^\/feed\/(\d+)$/);
    if (feedMatch) {
      res.writeHead(200, { "Content-Type": "application/rss+xml" });
      return res.end(`<rss><channel><link>${host}/home/${feedMatch[1]}</link><item/></channel></rss>`);
    }
    const homeMatch = req.url.match(/^\/home\/(\d+)$/);
    if (homeMatch) {
      res.writeHead(200, { "Content-Type": "text/html" });
      return res.end(`<link rel="apple-touch-icon" href="/icon/${homeMatch[1]}.png">`);
    }
    const iconMatch = req.url.match(/^\/icon\/(\d+)\.png$/);
    if (iconMatch) {
      const id = iconMatch[1];
      iconHits.set(id, (iconHits.get(id) || 0) + 1);
      res.writeHead(200, { "Content-Type": "image/png" });
      return res.end(bigPng);
    }
    res.writeHead(404);
    res.end();
  });
  site.listen(0, "127.0.0.1");
  await once(site, "listening");
  const origin = `http://127.0.0.1:${site.address().port}`;
  const upstream = http.createServer((req, res) => {
    const match = req.url.match(/^\/v0\/connectors\/rss_(\d+)$/);
    if (match) {
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({
        connector_id: `rss_${match[1]}`,
        corpus_id: "demo",
        kind: "rss",
        source_namespace: `Feed ${match[1]}`,
        config: { url: `${origin}/feed/${match[1]}` },
      }));
    }
    res.writeHead(404, { "Content-Type": "application/json" });
    res.end('{"code":"not_found"}');
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
    site.closeAllConnections();
    site.close();
  });
  const base = await startDemo(t, upstream.address().port, {
    DEMO_FEED_PRIVATE_ORIGINS: origin,
  });

  // 34 * 500 KiB = 17,000 KiB > 16 MiB (16,384 KiB), so the oldest logos are evicted.
  for (let i = 0; i < 34; i++) {
    const r = await fetch(`${base}/demo/sources/logo/rss_${i}`);
    assert.equal(r.status, 200, `rss_${i}`);
    assert.equal((await r.arrayBuffer()).byteLength, bigPng.length);
  }
  assert.equal(iconHits.get("0"), 1);
  assert.equal(iconHits.get("33"), 1);

  // The newest logo is still cached; the oldest logo was evicted and is refetched.
  assert.equal((await fetch(`${base}/demo/sources/logo/rss_33`)).status, 200);
  assert.equal(iconHits.get("33"), 1, "newest logo remains cached");
  assert.equal((await fetch(`${base}/demo/sources/logo/rss_0`)).status, 200);
  assert.equal(iconHits.get("0"), 2, "oldest logo was evicted when byte cap was exceeded");
});

test("GET /demo/explore/stream streams fast before deep with X-Accel-Buffering: no, propagates close aborts, and keeps /demo/explore intact", async (t) => {
  const PROFILES = [
    { name: "deep", aliases: ["deep", "default"], provider: { kind: "plugin", plugin_id: "rerank" } },
    { name: "default", aliases: ["fast"], provider: { kind: "engine" } },
  ];
  let deepGate = Promise.withResolvers();
  let fastGate = null;
  const started = { fast: Promise.withResolvers(), deep: Promise.withResolvers() };
  const aborted = { fast: false, deep: false };
  const upstreamClosed = { fast: Promise.withResolvers(), deep: Promise.withResolvers() };

  const hit = (recordId, versionId, title, rank, score) => ({
    record_id: recordId,
    version_id: versionId,
    rank,
    score,
    title,
    text: `Body for ${title}`,
    source: { corpus_id: "demo", namespace: "wire", record_key: recordId },
    common_metadata: { published_at: "2026-06-01T10:00:00Z", source_type: "news_item" },
  });

  const upstream = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString("utf8")) : undefined;

    if (req.method === "POST" && req.url === "/v0/corpora") {
      res.writeHead(201, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({ corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } }));
    }
    if (req.method === "GET" && req.url === "/v0/corpora/demo") {
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({ corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } }));
    }
    if (req.method === "GET" && req.url === "/v0/search/profiles") {
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({ items: PROFILES }));
    }
    if (req.method === "POST" && req.url === "/v0/search") {
      const stage = body?.profile === "fast" ? "fast" : "deep";
      res.on("close", () => {
        if (!res.writableEnded) {
          aborted[stage] = true;
          upstreamClosed[stage].resolve();
        }
      });
      started[stage]?.resolve();
      if (stage === "fast") {
        if (fastGate) await fastGate.promise;
        if (res.destroyed) return;
        res.writeHead(200, {
          "Content-Type": "application/json",
          "Server-Timing": "routing;dur=2, encode;dur=12, fuse;dur=6",
        });
        return res.end(JSON.stringify({
          items: [
            hit("rec_fast_1", "ver_fast_1", "Fast first", 1, 0.8),
            hit("rec_fast_2", "ver_fast_2", "Fast second", 2, 0.7),
          ],
        }));
      }
      if (deepGate) await deepGate.promise;
      if (res.destroyed) return;
      res.writeHead(200, {
        "Content-Type": "application/json",
        "Server-Timing": "routing;dur=2, rerank;dur=350",
      });
      return res.end(JSON.stringify({
        items: [
          hit("rec_fast_2", "ver_fast_2", "Fast second", 1, 0.99),
          hit("rec_deep_3", "ver_deep_3", "Deep promoted", 2, 0.91),
        ],
      }));
    }
    res.writeHead(404, { "Content-Type": "application/json" });
    res.end('{"code":"not_found"}');
  });
  upstream.listen(0, "127.0.0.1");
  await once(upstream, "listening");
  t.after(() => {
    upstream.closeAllConnections();
    upstream.close();
  });

  const { base } = await spawnDemo(t, upstream.address().port);

  // 1. Invalid parameters fail with HTTP 422 JSON BEFORE opening an SSE stream.
  const bad = await fetch(`${base}/demo/explore/stream?q=port&limit=999`);
  assert.equal(bad.status, 422);
  assert.match(bad.headers.get("content-type") || "", /application\/json/);

  // 2. GET /demo/explore/stream emits event: fast immediately while deep is still held,
  //    then emits event: deep + event: done once released, with X-Accel-Buffering: no.
  const streamRes = await fetch(`${base}/demo/explore/stream?q=port&modality=text`);
  assert.equal(streamRes.status, 200);
  assert.equal(streamRes.headers.get("content-type"), "text/event-stream; charset=utf-8");
  assert.equal(streamRes.headers.get("cache-control"), "no-store");
  assert.equal(streamRes.headers.get("x-accel-buffering"), "no");

  const reader = streamRes.body.getReader();
  const decoder = new TextDecoder();
  let buf = "";
  const readNextFrame = async () => {
    for (;;) {
      const idx = buf.indexOf("\n\n");
      if (idx !== -1) {
        const block = buf.slice(0, idx);
        buf = buf.slice(idx + 2);
        const lines = block.split("\n");
        const event = lines.find((l) => l.startsWith("event:"))?.slice(6).trim();
        const data = JSON.parse(lines.find((l) => l.startsWith("data:"))?.slice(5).trim() || "null");
        return { event, data };
      }
      const { value, done } = await reader.read();
      if (done) return null;
      buf += decoder.decode(value, { stream: true });
    }
  };

  // Fast arrives while deepGate is still locked!
  const firstFrame = await readNextFrame();
  assert.equal(firstFrame.event, "fast");
  assert.deepEqual(firstFrame.data.items.map((i) => i.record_id), ["rec_fast_1", "rec_fast_2"]);
  assert.deepEqual(firstFrame.data.timing, { routing: 2, encode: 12, fuse: 6 });
  await started.deep.promise;

  // Release deep: receive deep + done, then stream closes cleanly.
  deepGate.resolve();
  const secondFrame = await readNextFrame();
  assert.equal(secondFrame.event, "deep");
  assert.deepEqual(secondFrame.data.items.map((i) => i.record_id), ["rec_fast_2", "rec_deep_3"]);
  assert.deepEqual(secondFrame.data.timing, { routing: 2, rerank: 350 });
  const thirdFrame = await readNextFrame();
  assert.equal(thirdFrame.event, "done");
  assert.deepEqual(thirdFrame.data, { stage: "deep" });
  assert.equal(await readNextFrame(), null);

  // Repeating the same streamed query hits the warm deep cache and does not re-record Server-Timing.
  const phasesBeforeCachedStream = await (await fetch(`${base}/demo/admin/search-phases`)).json();
  const cachedStreamRes = await fetch(`${base}/demo/explore/stream?q=port&modality=text`);
  assert.equal(cachedStreamRes.status, 200);
  const cachedStreamBody = await cachedStreamRes.text();
  assert.match(cachedStreamBody, /event: deep/);
  assert.doesNotMatch(cachedStreamBody, /event: fast/);
  const phasesAfterCachedStream = await (await fetch(`${base}/demo/admin/search-phases`)).json();
  assert.equal(phasesAfterCachedStream.searches, phasesBeforeCachedStream.searches);

  // 3. Non-streaming GET /demo/explore remains 100% intact with JSON + Server-Timing.
  const jsonRes = await fetch(`${base}/demo/explore?q=json-check&modality=text`);
  assert.equal(jsonRes.status, 200);
  assert.match(jsonRes.headers.get("content-type") || "", /application\/json/);
  assert.match(jsonRes.headers.get("server-timing") || "", /rerank;dur=350/);
  const jsonPage = await jsonRes.json();
  assert.deepEqual(jsonPage.items.map((i) => i.record_id), ["rec_fast_2", "rec_deep_3"]);

  // 4. Closing the SSE client connection cancels BOTH in-flight upstream searches immediately.
  fastGate = Promise.withResolvers();
  deepGate = Promise.withResolvers();
  started.fast = Promise.withResolvers();
  started.deep = Promise.withResolvers();
  aborted.fast = false;
  aborted.deep = false;
  upstreamClosed.fast = Promise.withResolvers();
  upstreamClosed.deep = Promise.withResolvers();

  const abortController = new AbortController();
  const pendingRes = await fetch(`${base}/demo/explore/stream?q=abort-both&modality=text`, {
    signal: abortController.signal,
  });
  assert.equal(pendingRes.status, 200);
  await Promise.all([started.fast.promise, started.deep.promise]);
  abortController.abort();
  void pendingRes.body?.cancel().catch(() => {});
  await Promise.all([upstreamClosed.fast.promise, upstreamClosed.deep.promise]);
  assert.deepEqual(aborted, { fast: true, deep: true }, "res.on('close') must cancel both upstream fast and deep searches");
  fastGate.resolve();
  deepGate.resolve();
});
