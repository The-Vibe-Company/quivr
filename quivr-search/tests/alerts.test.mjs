// The demo facade's alert routes (alerts.mjs) against a small fake
// core. The real flow, with the alerts plugin deciding, is tests/alerts.spec.ts.
import { test } from "node:test";
import assert from "node:assert/strict";
import http from "node:http";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { alertRoutes, excerpt } from "../alerts.mjs";
import { createRecordReads } from "../record-reads.mjs";

const KEY = "fixture-server-key";
const OWNER = "quivr-web-demo";

const LONG =
  "Le marché du samedi s’est tenu sur la place comme chaque semaine. ".repeat(
    8,
  );

test("excerpt folds accents and ligatures before matching, like the plain terms it is given", () => {
  // The ASCII fast path and the general fold path agree on both text and terms.
  assert.equal(excerpt("Le cafe ouvre.", ["cafe"]), "Le cafe ouvre.");
  assert.equal(excerpt("Le cafe ouvre.", ["café"]), "Le cafe ouvre.");

  const caught = (word, term) => {
    const out = excerpt(`${LONG}${word}`, [term]);
    assert.ok(out.startsWith("… "), `${term} is found late in the text`);
    assert.ok(out.endsWith(word), `${term} clips around ${word}`);
  };
  caught("Le café ouvre tôt.", "cafe"); // NFKD, then marks removed
  caught("Le cœur de la ville bat.", "coeur"); // œ ligature
  caught("Une encyclopædia ancienne.", "encyclopaedia"); // æ ligature
});

test("excerpt clips on word boundaries around the first matched term", () => {
  const words = Array.from(
    { length: 80 },
    (_, i) => `mot${String(i).padStart(2, "0")}`,
  );
  words[50] = "orage";
  const text = words.join(" ");
  const out = excerpt(text, ["orage"]);
  assert.ok(out.startsWith("… "));
  assert.ok(out.endsWith(" …"));
  const body = out.slice(2, -2);
  const at = text.indexOf(body);
  assert.ok(at > 0);
  assert.ok(text[at - 1] === " ", "starts on a word boundary");
  assert.ok(text[at + body.length] === " ", "ends on a word boundary");
  assert.ok(body.length <= 240);
  assert.ok(body.split(" ").every((word) => words.includes(word)));
  assert.ok(body.split(" ").includes("orage"));
});

test("a preview upstream deadline is a retryable timeout", async () => {
  const route = alertRoutes({
    records: createRecordReads(),
    upstream: async () => { throw new DOMException("deadline exceeded", "TimeoutError"); },
    jsonBody: async () => ({ expression: { kind: "keywords", match: { term: "orage" } } }),
    evaluator: "alerts@0.3.0",
  });
  const result = await route({ method: "POST" }, "/demo/alerts/preview", "demo");
  assert.equal(result.status, 504);
  assert.equal(result.data.code, "preview_deadline_exceeded");
  assert.equal(result.data.retryable, true);
});

// A fake core holding Saved Query Versions, Subscriptions, Matches and Records.
function fakeCore() {
  const seen = [];
  const queries = new Map(); // version id → SavedQueryVersion
  const subs = new Map();
  const matches = [];
  const records = new Map();
  let refuse = null;
  let forbidden = false;
  // The demo corpus's change feed: its head moves on each change.
  const feed = { head: 1 };
  // What POST /v0/subscription-previews answers.
  const preview = { evaluated: 0, matched: 0, not_ready: 0, complete: true, matches: [] };
  let n = 0;
  const query = (corpus, match) => {
    const version = {
      saved_query_id: `sq${++n}`,
      version_id: `sqv${n}`,
      definition: {
        corpus_ids: [corpus],
        expression: { kind: "keywords", match },
      },
    };
    queries.set(version.version_id, version);
    return version;
  };
  const subscription = (id, owner, version, enabled = true) =>
    subs.set(id, {
      subscription_id: id,
      name: id,
      enabled,
      deleted: false,
      owner,
      current_version: {
        subscription_id: id,
        version_id: `${id}-v1`,
        saved_query_id: version.saved_query_id,
        saved_query_version_id: version.version_id,
        evaluator: {},
        destination_id: "d",
      },
    });
  const server = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks)) : undefined;
    const send = (status, data) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(data));
    };
    // The demo creating and checking its corpus is not one of the calls these tests read.
    if (req.method === "POST" && req.url === "/v0/corpora") return send(201, { corpus_id: "demo", name: body.name });
    if (req.method === "GET" && req.url === "/v0/corpora/demo") return send(200, { corpus_id: "demo", name: "Espace démo" });
    seen.push({
      method: req.method,
      url: req.url,
      body,
      auth: req.headers.authorization,
    });
    const url = new URL(req.url, "http://x");
    const p = url.pathname;
    let m;
    if (p === "/v0/subscriptions" && req.method === "GET") {
      if (forbidden)
        return send(403, {
          code: "forbidden",
          message: "missing monitoring:read",
        });
      const owner = url.searchParams.get("owner");
      return send(200, {
        items: [...subs.values()].filter(
          (s) => s.owner === owner && s.enabled && !s.deleted,
        ),
      });
    }
    if (p === "/v0/saved-queries" && req.method === "POST") {
      const version = query(
        body.definition.corpus_ids[0],
        body.definition.expression.match,
      );
      version.definition = body.definition;
      return send(201, {
        saved_query_id: version.saved_query_id,
        name: body.name,
        deleted: false,
        current_version: version,
      });
    }
    if ((m = p.match(/^\/v0\/saved-queries\/(\w+)\/versions\/(\w+)$/)))
      return queries.has(m[2])
        ? send(200, queries.get(m[2]))
        : send(404, { code: "not_found" });
    if ((m = p.match(/^\/v0\/saved-queries\/(\w+)\/delete$/)))
      return send(200, { saved_query_id: m[1], deleted: true });
    if ((m = p.match(/^\/v0\/saved-queries\/(\w+)\/rename$/)))
      return send(200, { saved_query_id: m[1], name: body.name });
    if ((m = p.match(/^\/v0\/saved-queries\/(\w+)\/versions$/))) {
      const version = {
        saved_query_id: m[1],
        version_id: `sqv${++n}`,
        definition: body.definition,
      };
      queries.set(version.version_id, version);
      return send(201, version);
    }
    if (p === "/v0/subscriptions" && req.method === "POST") {
      if (refuse) return send(422, refuse);
      const id = `sub${++n}`;
      subs.set(id, {
        subscription_id: id,
        name: body.name,
        enabled: true,
        deleted: false,
        owner: body.owner,
        current_version: {
          subscription_id: id,
          version_id: `${id}-v1`,
          saved_query_id: body.saved_query_id,
          saved_query_version_id: body.saved_query_version_id,
          evaluator: body.evaluator,
          destination_id: body.destination_id,
        },
      });
      return send(201, subs.get(id));
    }
    if (
      (m = p.match(
        /^\/v0\/subscriptions\/(\w+)(?:\/(disable|enable|delete|rename|versions))?$/,
      ))
    ) {
      const sub = subs.get(m[1]);
      if (!sub) return send(404, { code: "not_found" });
      if (m[2] === "disable") sub.enabled = false;
      if (m[2] === "enable") sub.enabled = true;
      if (m[2] === "delete")
        Object.assign(sub, { enabled: false, deleted: true });
      if (m[2] === "rename") sub.name = body.name;
      if (m[2] === "versions") {
        sub.current_version = {
          ...sub.current_version,
          version_id: `${m[1]}-v${++n}`,
          saved_query_version_id: body.saved_query_version_id,
        };
        return send(201, sub.current_version);
      }
      return send(200, sub);
    }
    if (p === "/v0/changes" && req.method === "GET" && url.searchParams.get("corpus_id") === "demo")
      return send(200, { items: [], has_more: false, next_cursor: `head-${feed.head}` });
    if (p === "/v0/subscription-previews" && req.method === "POST")
      return send(200, preview);
    if (p === "/v0/matches")
      return send(200, {
        items: matches.filter(
          (x) => x.subscription_id === url.searchParams.get("subscription_id"),
        ),
      });
    if (p === "/v0/records/lookup" && req.method === "POST") {
      return send(200, {
        items: body.items.map(({ record_id, version_id }, index) => {
          const record = records.get(record_id);
          return record && record.version.version_id === version_id
            ? { index, record: { record_id, source: record.source, withdrawn: record.withdrawn }, version: record.version }
            : { index, error: { code: "not_found" } };
        }).reverse(),
      });
    }
    if ((m = p.match(/^\/v0\/records\/(\w+)(?:\/versions\/(\w+))?$/))) {
      const record = records.get(m[1]);
      if (!record) return send(404, { code: "not_found" });
      return send(
        200,
        m[2]
          ? record.version
          : { record_id: m[1], source: record.source, withdrawn: false },
      );
    }
    send(404, { code: "not_found", message: p });
  });
  return {
    server,
    seen,
    subs,
    matches,
    records,
    query,
    subscription,
    preview,
    feed,
    refuse: (error) => (refuse = error),
    forbid: () => (forbidden = true),
  };
}

async function start(t, env = {}) {
  const core = fakeCore();
  core.server.listen(0, "127.0.0.1");
  await once(core.server, "listening");
  const dir = await mkdtemp(join(tmpdir(), "quivr-alerts-"));
  const demo = spawn(process.execPath, ["server.mjs"], {
    env: {
      ...process.env,
      HOST: "127.0.0.1",
      PORT: "0",
      QUIVR_DEMO_WARM_FACETS: "false",
      DEMO_PASSWORD: "",
      QUIVR_API_URL: `http://127.0.0.1:${core.server.address().port}`,
      QUIVR_API_KEY: KEY,
      QUIVR_DEMO_ALERTS_EVALUATOR: "alerts@9.9.9",
      DEMO_STATE_FILE: join(dir, "state.json"),
      ...env,
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  t.after(async () => {
    if (demo.exitCode === null) {
      demo.kill();
      await once(demo, "exit");
    }
    core.server.closeAllConnections();
    core.server.close();
    await rm(dir, { recursive: true, force: true });
  });
  const ready = await Promise.race([
    once(demo.stdout, "data"),
    delay(5000, undefined, { ref: false }).then(() => {
      throw new Error("demo startup timeout");
    }),
  ]);
  const base = `http://127.0.0.1:${String(ready[0]).match(/:(\d+)/)[1]}`;
  const call = async (path, body) => {
    const response = await fetch(
      base + path,
      body === undefined
        ? {}
        : {
            method: "POST",
            headers: { Origin: base, "Content-Type": "application/json" },
            body: JSON.stringify(body),
          },
    );
    const text = await response.text();
    assert.ok(!text.includes(KEY), "the core key never reaches the browser");
    return { status: response.status, data: JSON.parse(text) };
  };
  return { core, call };
}

const idem = () => `k-${Math.random().toString(36).slice(2, 12)}`;

test("an alert is created without a destination in the demo corpus with its evaluator and owner; paused, it stays listed", async (t) => {
  const { core, call } = await start(t);
  const created = await call("/demo/alerts", {
    idempotency_key: idem(),
    name: "Orages",
    expression: { kind: "keywords", match: { term: "orage" } },
    corpus_ids: ["private-corpus"],
  });
  assert.equal(created.status, 201);
  const [saved] = core.seen.filter((r) => r.url === "/v0/saved-queries");
  assert.deepEqual(saved.body.definition.corpus_ids, ["demo"]);
  const [sub] = core.seen.filter(
    (r) => r.url === "/v0/subscriptions" && r.method === "POST",
  );
  assert.deepEqual(sub.body.evaluator, {
    plugin_id: "alerts",
    version: "9.9.9",
    configuration: {},
  });
  assert.ok(!Object.hasOwn(sub.body, "destination_id"));
  assert.equal(sub.body.owner, OWNER);
  assert.equal(sub.auth, `Bearer ${KEY}`);

  const id = created.data.alert_id;
  const paused = await call(`/demo/alerts/${id}/pause`, {
    idempotency_key: idem(),
  });
  assert.equal(paused.status, 200);
  assert.equal(paused.data.enabled, false);
  // The core lists only active Subscriptions; the facade still shows the paused one.
  const listed = await call("/demo/alerts");
  assert.deepEqual(
    listed.data.items.map((a) => [a.alert_id, a.enabled]),
    [[id, false]],
  );
  // The core does not date Subscriptions: the facade notes when it created one.
  assert.ok(Date.parse(created.data.created_at) <= Date.now());
  assert.equal(listed.data.items[0].created_at, created.data.created_at);

  const deleted = await call(`/demo/alerts/${id}/delete`, {
    idempotency_key: idem(),
  });
  assert.equal(deleted.status, 200);
  assert.deepEqual((await call("/demo/alerts")).data.items, []);
});

test("without a configured evaluator, an alert pins the alerts plugin version this repository ships", async (t) => {
  const manifest = await readFile(new URL("../../plugins/alerts/quivr-plugin.yaml", import.meta.url), "utf8");
  const shipped = manifest.match(/^version: (\S+)$/m)[1];
  const { core, call } = await start(t, { QUIVR_DEMO_ALERTS_EVALUATOR: "" });
  const created = await call("/demo/alerts", {
    idempotency_key: idem(),
    name: "Orages",
    expression: { kind: "keywords", match: { term: "orage" } },
  });
  assert.equal(created.status, 201);
  const [sub] = core.seen.filter(
    (r) => r.url === "/v0/subscriptions" && r.method === "POST",
  );
  assert.deepEqual([sub.body.evaluator.plugin_id, sub.body.evaluator.version], ["alerts", shipped]);
});

test("renaming an alert renames its Subscription and Saved Query without a new Version, and keeps what it caught", async (t) => {
  const { core, call } = await start(t);
  const expression = { kind: "keywords", match: { term: "orage" } };
  const created = await call("/demo/alerts", {
    idempotency_key: idem(),
    name: "Orages",
    expression,
  });
  const id = created.data.alert_id;
  core.matches.push({
    match_id: "m1",
    subscription_id: id,
    record_id: "r1",
    record_version_id: "r1v1",
  });
  const posts = () =>
    core.seen.filter((r) => r.method === "POST").map((r) => r.url);
  const before = posts().length;
  const renamed = await call(`/demo/alerts/${id}/edit`, {
    idempotency_key: idem(),
    name: "  Orages et grêle ",
    expression,
  });
  assert.equal(renamed.status, 200);
  assert.equal(renamed.data.name, "Orages et grêle");
  assert.equal(renamed.data.match_count, 1, "what it caught stays attached");
  assert.deepEqual(posts().slice(before), [
    `/v0/subscriptions/${id}/rename`,
    `/v0/saved-queries/${core.subs.get(id).current_version.saved_query_id}/rename`,
  ]);
  const listed = await call("/demo/alerts");
  assert.deepEqual(
    listed.data.items.map((a) => a.name),
    ["Orages et grêle"],
  );

  // New words under the same name: a new Version, no rename.
  const after = posts().length;
  const edited = await call(`/demo/alerts/${id}/edit`, {
    idempotency_key: idem(),
    name: "Orages et grêle",
    expression: { kind: "keywords", match: { term: "grêle" } },
  });
  assert.equal(edited.status, 200);
  assert.deepEqual(edited.data.expression.match, { term: "grêle" });
  assert.ok(posts().slice(after).every((url) => url.endsWith("/versions")));
  const versionPost = core.seen.find((r) => r.method === "POST" && r.url === `/v0/subscriptions/${id}/versions`);
  assert.ok(!Object.hasOwn(versionPost.body, "destination_id"));

  const empty = await call(`/demo/alerts/${id}/edit`, {
    idempotency_key: idem(),
    name: " ",
    expression,
  });
  assert.equal(empty.status, 400);
});

test("alerts of another owner or another corpus are not the demo's: reads and actions are 404 and never relayed", async (t) => {
  const { core, call } = await start(t);
  core.subscription(
    "foreign",
    "someone-else",
    core.query("demo", { term: "x" }),
  );
  core.subscription(
    "elsewhere",
    OWNER,
    core.query("private-corpus", { term: "x" }),
  );
  for (const id of ["foreign", "elsewhere"]) {
    assert.equal((await call(`/demo/alerts/${id}`)).status, 404, id);
    const before = core.seen.length;
    const paused = await call(`/demo/alerts/${id}/pause`, {
      idempotency_key: idem(),
    });
    assert.equal(paused.status, 404, id);
    assert.ok(
      core.seen.slice(before).every((r) => r.method === "GET"),
      `${id}: no mutation relayed`,
    );
  }
  // The active "elsewhere" alert of the owner is not listed either.
  assert.deepEqual((await call("/demo/alerts")).data.items, []);
});

test("an alert's page shows each caught article once, newest first, with the matched words and where they were found", async (t) => {
  const { core, call } = await start(t);
  core.subscription("mine", OWNER, core.query("demo", { term: "orage" }));
  const article = (id, title, body) =>
    core.records.set(id, {
      source: { corpus_id: "demo", namespace: "web-demo" },
      version: {
        record_id: id,
        version_id: `${id}v`,
        manifest: {
          parts: [
            { key: "t", role: "title", content: { kind: "text", text: title } },
            { key: "b", role: "body", content: { kind: "text", text: body } },
          ],
        },
      },
    });
  const filler =
    "Le marché du samedi s’est tenu comme chaque semaine sur la place. ".repeat(
      4,
    );
  article("r1", "Un orage sur la côte", "Rien à signaler.");
  article(
    "r2",
    "Bulletin du soir",
    `${filler}Un violent Orage a éclaté vers minuit.`,
  );
  const caught = (match_id, record_id, terms) =>
    core.matches.push({
      match_id,
      subscription_id: "mine",
      record_id,
      record_version_id: `${record_id}v`,
      evidence: {
        explanation: "Matched",
        details: { kind: "keywords", terms, fields: [] },
      },
    });
  caught("m1", "r1", [{ term: "orage", part_keys: ["t"] }]);
  caught("m2", "r2", [{ term: "orage", part_keys: ["b"] }]);
  caught("m3", "r1", [{ term: "orage", part_keys: ["t", "b"] }]); // a newer Match of r1

  const page = await call("/demo/alerts/mine");
  assert.equal(page.status, 200);
  const reads = core.seen.filter((r) => r.url.startsWith("/v0/records/"));
  assert.deepEqual(reads.map((r) => [r.method, r.url, r.body.items]), [
    ["POST", "/v0/records/lookup", [
      { record_id: "r1", version_id: "r1v" },
      { record_id: "r2", version_id: "r2v" },
    ]],
  ]);
  assert.equal(page.data.match_count, 2);
  assert.deepEqual(
    page.data.matches.map((m) => [m.match_id, m.title, m.source]),
    [
      ["m3", "Un orage sur la côte", "web-demo"],
      ["m2", "Bulletin du soir", "web-demo"],
    ],
  );
  assert.deepEqual(page.data.matches[0].terms, [
    { term: "orage", parts: ["title", "body"] },
  ]);
  // The excerpt starts near the matched word, not at the top of a long text.
  assert.match(
    page.data.matches[1].excerpt,
    /^… .*Orage a éclaté vers minuit\.$/,
  );
  assert.deepEqual((await call("/demo/alerts")).data.matched, {
    r1: ["mine"],
    r2: ["mine"],
  });
  core.records.get("r1").withdrawn = true;
  const revised = await call("/demo/alerts/mine");
  assert.deepEqual(
    revised.data.matches.map((m) => [m.match_id, m.available, m.title, m.source]),
    [["m3", false, "", ""], ["m2", true, "Bulletin du soir", "web-demo"]],
  );
});

test("a query the evaluator refuses is explained and leaves no saved search behind", async (t) => {
  const { core, call } = await start(t);
  core.refuse({
    code: "invalid_expression",
    message: "/match: not valid",
    field: "/saved_query_version_id",
  });
  const created = await call("/demo/alerts", {
    idempotency_key: idem(),
    name: "Refusée",
    expression: { kind: "keywords", match: { term: "" } },
  });
  assert.equal(created.status, 422);
  assert.equal(created.data.code, "invalid_expression");
  assert.ok(
    core.seen.some((r) => /^\/v0\/saved-queries\/sq\d+\/delete$/.test(r.url)),
  );
  assert.deepEqual((await call("/demo/alerts")).data.items, []);
});

test("without monitoring rights, the page learns that alerts are not enabled", async (t) => {
  const forbidden = await start(t);
  forbidden.core.forbid();
  assert.deepEqual((await forbidden.call("/demo/alerts")).data, {
    available: false,
    described: false,
    items: [],
    matched: {},
  });
});

test("a described alert reaches the core only where the deployment offers it, and its page shows the classifier's score", async (t) => {
  const off = await start(t);
  assert.equal((await off.call("/demo/alerts")).data.described, false);
  const refused = await off.call("/demo/alerts", {
    idempotency_key: idem(),
    name: "Ports",
    expression: { kind: "described", description: "Des grèves dans les ports" },
  });
  assert.equal(refused.status, 400);
  assert.ok(
    off.core.seen.every((r) => r.method === "GET"),
    "nothing is created without a classifier",
  );

  const { core, call } = await start(t, { DEMO_DESCRIBED_ALERTS: "1" });
  assert.equal((await call("/demo/alerts")).data.described, true);
  const tooShort = await call("/demo/alerts", {
    idempotency_key: idem(),
    name: "x",
    expression: { kind: "described", description: "  a " },
  });
  assert.equal(tooShort.status, 400);
  const badSources = await call("/demo/alerts", {
    idempotency_key: idem(),
    name: "x",
    expression: { kind: "described", description: "Des grèves", sources: [" "] },
  });
  assert.equal(badSources.status, 400);
  const created = await call("/demo/alerts", {
    idempotency_key: idem(),
    name: "Ports",
    expression: {
      kind: "described",
      description: "  Des grèves dans les ports ",
      threshold: 0.01,
      sources: ["wire", "wire", "feed-b"],
    },
  });
  assert.equal(created.status, 201);
  assert.equal(created.data.kind, "described");
  // The description and the watched sources go through; the deployment keeps the threshold.
  const [saved] = core.seen.filter((r) => r.url === "/v0/saved-queries");
  assert.deepEqual(saved.body.definition.expression, {
    kind: "described",
    description: "Des grèves dans les ports",
    sources: ["wire", "feed-b"],
  });
  const [sub] = core.seen.filter(
    (r) => r.url === "/v0/subscriptions" && r.method === "POST",
  );
  assert.deepEqual(sub.body.evaluator.configuration, {});
  assert.equal(sub.body.owner, OWNER);

  const id = created.data.alert_id;
  core.records.set("r1", {
    source: { corpus_id: "demo", namespace: "web-demo" },
    version: {
      record_id: "r1",
      version_id: "r1v",
      manifest: {
        parts: [
          {
            key: "b",
            role: "body",
            content: { kind: "text", text: "Les dockers cessent le travail." },
          },
        ],
      },
    },
  });
  core.matches.push({
    match_id: "m1",
    subscription_id: id,
    record_id: "r1",
    record_version_id: "r1v",
    evidence: {
      explanation: "Jev judged that the article fits the description.",
      part_keys: ["b"],
      details: { kind: "described", score: 0.92, threshold: 0.5 },
    },
  });
  const page = await call(`/demo/alerts/${id}`);
  assert.equal(page.status, 200);
  assert.equal(page.data.expression.description, "Des grèves dans les ports");
  assert.deepEqual(
    page.data.matches.map((m) => [m.title, m.score, m.threshold, m.terms]),
    [["Les dockers cessent le travail.", 0.92, 0.5, []]],
  );
});

test("a preview asks the core about the newest articles with the alert's own rules, saves nothing, and shows at most three caught articles", async (t) => {
  const { core, call } = await start(t, { DEMO_DESCRIBED_ALERTS: "1" });
  for (const id of ["r1", "r2", "r3", "r4"])
    core.records.set(id, {
      source: { corpus_id: "demo", namespace: "wire" },
      version: {
        record_id: id,
        version_id: `${id}v`,
        manifest: {
          parts: [
            { key: "t", role: "title", content: { kind: "text", text: `Orage ${id}` } },
          ],
        },
      },
    });
  Object.assign(core.preview, {
    evaluated: 50,
    matched: 4,
    matches: ["r1", "r2", "r3", "r4"].map((id) => ({
      corpus_id: "demo",
      record_id: id,
      record_version_id: `${id}v`,
      accepted_at: "2026-09-30T08:00:00Z",
      evidence: {
        evaluator: {},
        explanation: "Matched",
        part_keys: ["t"],
        details: { kind: "keywords", terms: [{ term: "orage", part_keys: ["t"] }], fields: [] },
      },
    })),
  });
  const keywords = { kind: "keywords", match: { all: [{ term: "orage" }, { not: { term: "sport" } }] } };
  const shown = await call("/demo/alerts/preview", { expression: keywords, corpus_ids: ["private"] });
  assert.equal(shown.status, 200);
  assert.deepEqual(
    [shown.data.evaluated, shown.data.matched, shown.data.items.map((i) => [i.title, i.source])],
    [50, 4, [["Orage r1", "wire"], ["Orage r2", "wire"], ["Orage r3", "wire"]]],
  );
  await call("/demo/alerts/preview", {
    expression: { kind: "described", description: "Des orages violents" },
  });
  const asked = core.seen.filter((r) => r.url === "/v0/subscription-previews");
  assert.deepEqual(
    asked.map((r) => [r.body.definition.corpus_ids, r.body.definition.expression, r.body.evaluator.plugin_id, r.body.limit]),
    [
      [["demo"], keywords, "alerts", 50],
      // Each article of a described preview is a paid classifier call.
      [["demo"], { kind: "described", description: "Des orages violents" }, "alerts", 20],
    ],
  );
  assert.ok(
    core.seen.every((r) =>
      r.method === "GET" || ["/v0/subscription-previews", "/v0/records/lookup"].includes(r.url),
    ),
    "a preview creates nothing",
  );
});

test("the list is read once while the demo corpus has not changed, and again once it has", async (t) => {
  const { core, call } = await start(t);
  const created = await call("/demo/alerts", {
    idempotency_key: idem(),
    name: "Orages",
    expression: { kind: "keywords", match: { term: "orage" } },
  });
  const id = created.data.alert_id;
  const reads = () =>
    core.seen.filter((r) => r.url.startsWith("/v0/matches")).length;
  const before = reads();
  const lists = await Promise.all([call("/demo/alerts"), call("/demo/alerts"), call("/demo/alerts")]);
  assert.deepEqual(lists.map((l) => l.data.items[0].match_count), [0, 0, 0]);
  await call("/demo/alerts");
  assert.equal(reads() - before, 1, "one read of the Matches for four lists");
  assert.equal(core.seen.filter((r) => r.url === `/v0/subscriptions/${id}`).length, 0,
    "active subscriptions are read from the owner listing");
  // A Match arrives: the change feed moves, and the next list shows it.
  core.matches.push({
    match_id: "m1",
    subscription_id: id,
    record_id: "r1",
    record_version_id: "v1",
    evidence: {},
  });
  core.feed.head++;
  const after = await call("/demo/alerts");
  assert.equal(after.data.items[0].match_count, 1);
  assert.deepEqual(after.data.matched, { r1: [id] });
});

test("the saved-query version cache is bounded and rereads an evicted version", async () => {
  const reads = [];
  const subs = new Map();
  const queries = new Map();
  for (let i = 0; i < 3; i++) {
    queries.set(`sqv${i}`, {
      saved_query_id: `sq${i}`,
      version_id: `sqv${i}`,
      definition: {
        corpus_ids: ["demo"],
        expression: { kind: "keywords", match: { term: `t${i}` } },
      },
    });
    subs.set(`sub${i}`, {
      subscription_id: `sub${i}`,
      name: `Alert ${i}`,
      enabled: true,
      deleted: false,
      owner: "owner",
      current_version: {
        saved_query_id: `sq${i}`,
        saved_query_version_id: `sqv${i}`,
      },
    });
  }
  const upstream = async (path) => {
    const url = new URL(path, "http://core");
    const version = url.pathname.match(
      /^\/v0\/saved-queries\/\w+\/versions\/(\w+)$/,
    );
    if (version) {
      reads.push(version[1]);
      return queries.has(version[1])
        ? { status: 200, data: queries.get(version[1]) }
        : { status: 404, data: { code: "not_found" } };
    }
    const sub = url.pathname.match(/^\/v0\/subscriptions\/(\w+)$/);
    if (sub) return { status: 200, data: subs.get(sub[1]) };
    if (url.pathname === "/v0/matches")
      return { status: 200, data: { items: [] } };
    return { status: 404, data: { code: "not_found" } };
  };
  const route = alertRoutes({
    upstream,
    records: createRecordReads(),
    jsonBody: async () => ({}),
    fail: (status, message) => Object.assign(new Error(message), { status }),
    evaluator: "alerts@0.4.0",
    owner: "owner",
    registry: {
      ids: () => [...subs.keys()],
      add: async () => {},
      remove: async () => {},
      created: () => undefined,
    },
    queriesMax: 2,
  });
  for (const id of ["sub0", "sub1", "sub2", "sub0", "sub1"]) {
    assert.equal(
      (await route({ method: "GET" }, `/demo/alerts/${id}`, "demo")).status,
      200,
      id,
    );
  }
  const count = (id) => reads.filter((read) => read === id).length;
  assert.deepEqual(
    { sqv0: count("sqv0"), sqv1: count("sqv1"), sqv2: count("sqv2") },
    { sqv0: 2, sqv1: 2, sqv2: 1 },
    "a cache of two keeps the newest versions and rereads the ones it evicted",
  );
});

function versionGate(status) {
  let reads = 0;
  let release;
  let gate = new Promise((resolve) => (release = resolve));
  const version = {
    saved_query_id: "sq",
    version_id: "sqv",
    definition: {
      corpus_ids: ["demo"],
      expression: { kind: "keywords", match: { term: "x" } },
    },
  };
  const sub = {
    subscription_id: "sub",
    name: "Alert",
    enabled: true,
    deleted: false,
    owner: "owner",
    current_version: {
      saved_query_id: "sq",
      saved_query_version_id: "sqv",
    },
  };
  const upstream = async (path) => {
    const url = new URL(path, "http://core");
    if (url.pathname === "/v0/saved-queries/sq/versions/sqv") {
      reads++;
      await gate;
      return status === 200
        ? { status, data: version }
        : { status, data: { code: "internal" } };
    }
    if (url.pathname === "/v0/subscriptions/sub")
      return { status: 200, data: sub };
    if (url.pathname === "/v0/matches")
      return { status: 200, data: { items: [] } };
    return { status: 404, data: { code: "not_found" } };
  };
  const route = alertRoutes({
    upstream,
    records: createRecordReads(),
    jsonBody: async () => ({}),
    fail: (status, message) => Object.assign(new Error(message), { status }),
    evaluator: "alerts@0.4.0",
    owner: "owner",
    registry: {
      ids: () => ["sub"],
      add: async () => {},
      remove: async () => {},
      created: () => undefined,
    },
  });
  return {
    route,
    reads: () => reads,
    release: () => release(),
    openGate: () => {
      gate = Promise.resolve();
    },
  };
}

test("concurrent reads of one saved-query version share a single upstream GET", async () => {
  const core = versionGate(200);
  const pages = Array.from({ length: 4 }, () =>
    core.route({ method: "GET" }, "/demo/alerts/sub", "demo"),
  );
  await delay(0);
  assert.equal(core.reads(), 1, "one GET while the other pages wait");
  core.release();
  assert.deepEqual(
    (await Promise.all(pages)).map((page) => page.status),
    [200, 200, 200, 200],
  );
  assert.equal(core.reads(), 1, "the shared answer is cached");
});

test("a failed saved-query version read is not cached and leaves no in-flight entry", async () => {
  const core = versionGate(503);
  const pages = Array.from({ length: 3 }, () =>
    core.route({ method: "GET" }, "/demo/alerts/sub", "demo"),
  );
  await delay(0);
  assert.equal(core.reads(), 1, "one GET while the other pages wait");
  core.release();
  assert.deepEqual(
    (await Promise.all(pages)).map((page) => page.status),
    [503, 503, 503],
  );
  core.openGate();
  assert.equal(
    (await core.route({ method: "GET" }, "/demo/alerts/sub", "demo")).status,
    503,
  );
  assert.equal(core.reads(), 2, "a failure is read again, not reused");
});

// A round gate: every core read queued before the next tick resolves together.
// A sequential pair of reads needs two rounds; a paired read needs one.
function roundGate() {
  let queue = [];
  let scheduled = false;
  let rounds = 0;
  return {
    get rounds() {
      return rounds;
    },
    wait() {
      return new Promise((resolve) => {
        queue.push(resolve);
        if (scheduled) return;
        scheduled = true;
        setImmediate(() => {
          scheduled = false;
          const batch = queue;
          queue = [];
          if (!batch.length) return;
          rounds++;
          for (const done of batch) done();
        });
      });
    },
  };
}

test("a Record and its Version fall back read together, halving the sequential rounds", async () => {
  const TOTAL = 8;
  const PARALLEL = 6;
  const matches = Array.from({ length: TOTAL }, (_, i) => ({
    match_id: `m${i}`,
    subscription_id: "sub0",
    record_id: `r${i}`,
    record_version_id: `r${i}v`,
    evidence: { details: { terms: [] } },
  }));
  const gate = roundGate();
  let active = 0;
  let peak = 0;
  const read = async (answer) => {
    active++;
    peak = Math.max(peak, active);
    await gate.wait();
    active--;
    return answer;
  };
  const upstream = async (path) => {
    const url = new URL(path, "http://core");
    if (url.pathname === "/v0/records/lookup")
      return { status: 405, data: { code: "unsupported" } };
    if (url.pathname === "/v0/subscriptions/sub0")
      return {
        status: 200,
        data: {
          subscription_id: "sub0",
          name: "Alert",
          enabled: true,
          deleted: false,
          owner: "owner",
          current_version: {
            saved_query_id: "sq0",
            saved_query_version_id: "sqv0",
          },
        },
      };
    if (url.pathname === "/v0/saved-queries/sq0/versions/sqv0")
      return {
        status: 200,
        data: {
          saved_query_id: "sq0",
          version_id: "sqv0",
          definition: {
            corpus_ids: ["demo"],
            expression: { kind: "keywords", match: { term: "x" } },
          },
        },
      };
    if (url.pathname === "/v0/matches")
      return { status: 200, data: { items: matches } };
    const version = url.pathname.match(
      /^\/v0\/records\/(\w+)\/versions\/(\w+)$/,
    );
    if (version)
      return read({
        status: 200,
        data: {
          record_id: version[1],
          version_id: version[2],
          manifest: { parts: [] },
        },
      });
    const record = url.pathname.match(/^\/v0\/records\/(\w+)$/);
    if (record)
      return read({
        status: 200,
        data: {
          record_id: record[1],
          source: { corpus_id: "demo", namespace: "wire" },
          withdrawn: false,
        },
      });
    return { status: 404, data: { code: "not_found" } };
  };
  const route = alertRoutes({
    upstream,
    records: createRecordReads(),
    jsonBody: async () => ({}),
    fail: (status, message) => Object.assign(new Error(message), { status }),
    evaluator: "alerts@0.4.0",
    owner: "owner",
    registry: {
      ids: () => [],
      add: async () => {},
      remove: async () => {},
      created: () => undefined,
    },
  });
  const result = await route(
    { method: "GET" },
    "/demo/alerts/sub0",
    "demo",
  );
  assert.equal(result.status, 200);
  assert.equal(result.data.matches.length, TOTAL);
  assert.ok(peak >= 2, `record and version read together (peak ${peak})`);
  assert.ok(
    peak <= 2 * PARALLEL,
    `at most two reads per worker (peak ${peak})`,
  );
  // The fallback never read a Record then waited for its Version: the same
  // work needed two rounds per batch, so the paired read halves the rounds.
  const sequential = 2 * Math.ceil(TOTAL / PARALLEL);
  assert.equal(
    gate.rounds,
    Math.ceil(TOTAL / PARALLEL),
    `paired reads need ${Math.ceil(TOTAL / PARALLEL)} rounds, not ${sequential}`,
  );
});

test("a core 5xx on an alerts read is one clean structured error", async () => {
  const route = alertRoutes({
    records: createRecordReads(),
    upstream: async (path) =>
      path.startsWith("/v0/subscriptions")
        ? {
            status: 500,
            data: { code: "internal", message: "upstream detail" },
          }
        : { status: 404, data: { code: "not_found" } },
    jsonBody: async () => ({}),
    fail: (status, message) => Object.assign(new Error(message), { status }),
    evaluator: "alerts@0.4.0",
    owner: "owner",
    registry: {
      ids: () => [],
      add: async () => {},
      remove: async () => {},
      created: () => undefined,
    },
  });
  for (const path of ["/demo/alerts/sub0", "/demo/alerts"]) {
    const result = await route({ method: "GET" }, path, "demo");
    assert.equal(result.status, 503, path);
    assert.equal(result.data.code, "demo_unavailable", path);
    assert.equal(result.data.retryable, true, path);
    assert.ok(!JSON.stringify(result).includes("upstream detail"), path);
  }
});
