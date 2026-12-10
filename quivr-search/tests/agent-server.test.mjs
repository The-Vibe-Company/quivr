// Owner of what only the real server shows: the agent behind the demo's gates, its
// fields on /demo/session, and a SIGTERM drain, with the bundle the build produces
// (dist-server/agent.mjs) loaded by server.mjs. The engine's corpus API is a fake;
// the stub MCP and the stub model are the same as agent.test.mjs uses.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import http from "node:http";
import test from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { createStubMcp, lookupStub, STUB_KEY } from "../agent/stub/mcp.mjs";
import { createStubModel, defaultScript, STUB_MODEL_KEY } from "../agent/stub/model.mjs";

const root = fileURLToPath(new URL("..", import.meta.url));
// The server loads the bundle the build makes; make it from the current sources.
execFileSync(process.execPath, ["agent/build.mjs"], { cwd: root, stdio: "pipe" });

const listen = (server) => new Promise((resolve) => server.listen(0, "127.0.0.1", () => resolve(server.address().port)));

/** The engine as the demo server sees it: its corpora, and the record lookup the agent verifies with. */
function fakeCore() {
  return http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const json = (status, body) => res.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(body));
    const corpus = (id) => ({ corpus_id: id, name: id, effective_retrieval: { fields: [] } });
    if (req.method === "POST" && req.url === "/v0/corpora") return json(201, corpus("crp_a"));
    if (req.method === "GET" && req.url.startsWith("/v0/corpora?")) return json(200, { items: [corpus("crp_a"), corpus("crp_b")] });
    if (req.method === "GET" && req.url.startsWith("/v0/corpora/")) return json(200, corpus(req.url.split("/").pop()));
    if (req.method === "POST" && req.url === "/v0/records/lookup") return json(200, { items: lookupStub(JSON.parse(Buffer.concat(chunks)).items) });
    return json(404, { code: "not_found" });
  });
}

async function startServer(t, { env = {}, script = defaultScript, mcp: mcpOptions = {} } = {}) {
  const modelRequests = [];
  const [core, mcp, model] = [fakeCore(), createStubMcp(mcpOptions), createStubModel({ script, onRequest: (r) => modelRequests.push(r) })];
  const [corePort, mcpPort, modelPort] = [await listen(core), await listen(mcp), await listen(model)];
  const child = spawn(process.execPath, ["server.mjs"], {
    cwd: root,
    env: {
      ...process.env,
      HOST: "127.0.0.1",
      PORT: "0",
      QUIVR_DEMO_WARM_FACETS: "false",
      DEMO_PASSWORD: "",
      QUIVR_API_URL: `http://127.0.0.1:${corePort}`,
      QUIVR_API_KEY: "fixture-server-key",
      QUIVR_DEMO_CORPORA: "crp_b",
      DEMO_AGENT_ENABLED: "true",
      AZURE_FOUNDRY_ENDPOINT: `http://127.0.0.1:${modelPort}/openai/v1`,
      AZURE_FOUNDRY_KEY: STUB_MODEL_KEY,
      AZURE_FOUNDRY_MODELS: "model-a,model-b",
      QUIVR_MCP_URL: `http://127.0.0.1:${mcpPort}/mcp`,
      QUIVR_MCP_READ_API_KEY: STUB_KEY,
      ...env,
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  const output = [];
  child.stdout.on("data", (chunk) => output.push(String(chunk)));
  child.stderr.on("data", (chunk) => output.push(String(chunk)));
  t.after(async () => {
    if (child.exitCode === null && child.signalCode === null) {
      child.kill("SIGKILL");
      await once(child, "exit");
    }
    for (const server of [core, mcp, model]) {
      server.closeAllConnections();
      server.close();
    }
  });
  const [first] = await Promise.race([
    once(child.stdout, "data"),
    delay(10_000, undefined, { ref: false }).then(() => {
      throw new Error("demo startup timeout");
    }),
  ]);
  const port = String(first).match(/127\.0\.0\.1:(\d+)/)?.[1];
  assert.ok(port, output.join(""));
  return { base: `http://127.0.0.1:${port}`, child, modelRequests, output };
}

const question = (text) => ({ messages: [{ id: "u1", role: "user", parts: [{ type: "text", text }] }] });
const postJson = (url, body, headers = {}) =>
  fetch(url, { method: "POST", headers: { "content-type": "application/json", ...headers }, body: JSON.stringify(body) });

test("the demo reports the agent in its session and keeps the stream behind its password and same-origin gates", async (t) => {
  const { base } = await startServer(t, { env: { DEMO_PASSWORD: "open sesame" } });
  assert.equal((await fetch(`${base}/demo/session`)).status, 401);
  assert.equal((await postJson(`${base}/demo/agent/stream`, question("Quoi ?"), { origin: base })).status, 401);

  const login = await postJson(`${base}/demo/login`, { password: "open sesame" });
  const cookie = login.headers.get("set-cookie").split(";")[0];
  const session = await (await fetch(`${base}/demo/session`, { headers: { cookie } })).json();
  assert.deepEqual(session, {
    corpus_id: "crp_a",
    name: "Espace démo",
    agent_enabled: true,
    agent_models: ["model-a", "model-b"],
    agent_default_model: "model-a",
  });

  const crossOrigin = await postJson(`${base}/demo/agent/stream`, question("Quoi ?"), { cookie, origin: "https://elsewhere.example" });
  assert.equal(crossOrigin.status, 403);
  const refusedModel = await postJson(`${base}/demo/agent/stream`, { ...question("Quoi ?"), model: "model-z" }, { cookie, origin: base });
  assert.deepEqual([refusedModel.status, (await refusedModel.json()).error], [400, "Modèle non autorisé."]);

  // The whole path through the bundle, with the corpora the server found: the demo's and the configured one.
  const stream = await postJson(`${base}/demo/agent/stream`, { ...question("Quand le pont à haubans a-t-il ouvert ?"), model: "model-b" }, { cookie, origin: base });
  assert.equal(stream.status, 200);
  assert.match(stream.headers.get("content-type"), /text\/event-stream/u);
  const sse = await stream.text();
  const citation = /"type":"data-citation".*?"data":(\{.*?\})\}/u.exec(sse);
  assert.ok(citation, sse);
  assert.deepEqual([JSON.parse(citation[1]).record_id, JSON.parse(citation[1]).start, JSON.parse(citation[1]).end], ["rec_bridge", 24, 95]);
  assert.match(sse, /"messageMetadata":\{"model":"model-b","mode":"fast"\}/u);
  assert.ok(sse.trimEnd().endsWith("data: [DONE]"));
});

test("without agent settings the session says so, the stream answers 503, and the demo still serves", async (t) => {
  const { base } = await startServer(t, { env: { DEMO_AGENT_ENABLED: "" } });
  const session = await (await fetch(`${base}/demo/session`)).json();
  assert.deepEqual([session.agent_enabled, session.agent_models, session.agent_default_model], [false, [], ""]);
  const stream = await postJson(`${base}/demo/agent/stream`, question("Quoi ?"), { origin: base });
  assert.equal(stream.status, 503);
  assert.equal((await fetch(`${base}/healthz`)).status, 204);
});

test("SIGTERM stops new work, lets a turn in flight finish, then ends the process", async (t) => {
  let release;
  const held = new Promise((resolve) => (release = resolve));
  const reached = Promise.withResolvers();
  const { base, child, modelRequests } = await startServer(t, {
    script: (call) => {
      if (call.body.tools?.length) {
        reached.resolve();
        return { ...defaultScript(call), hold: held };
      }
      return defaultScript(call);
    },
  });
  const turn = postJson(`${base}/demo/agent/stream`, question("Quand le pont à haubans a-t-il ouvert ?"), { origin: base });
  await reached.promise;
  assert.equal(modelRequests.length, 1);

  child.kill("SIGTERM");
  // The instance reports itself unhealthy (503), or no longer accepts connections: a connection that
  // was open when it began to close may still be served, so either answer shows the drain has begun.
  const deadline = AbortSignal.timeout(5000);
  for (;;) {
    const health = await fetch(`${base}/healthz`).then((r) => r.status, () => "refused");
    if (health === 503 || health === "refused") break;
    if (deadline.aborted) assert.fail(`the server still reported healthy after SIGTERM (${health})`);
    await delay(10);
  }
  // No new agent work is taken either way.
  const another = await postJson(`${base}/demo/agent/stream`, question("Autre ?"), { origin: base }).then((r) => r.status, () => "refused");
  assert.ok(another === 503 || another === "refused", `a new turn was accepted during the drain (${another})`);
  assert.equal(child.exitCode, null, "the process waits for the turn in flight");
  assert.equal(child.signalCode, null);

  release();
  const response = await turn;
  const sse = await response.text();
  assert.match(sse, /"type":"data-citation"/u, "the turn in flight completed with its citation");
  assert.ok(sse.trimEnd().endsWith("data: [DONE]"));
  const [code, signal] = await once(child, "exit");
  assert.ok(code === 0 || signal === "SIGTERM", `exit ${code} ${signal}`);
});

test("a turn that outlasts the drain period is ended with the fixed failure sentence", async (t) => {
  const reached = Promise.withResolvers();
  const { base, child } = await startServer(t, {
    env: { DEMO_DRAIN_MS: "50" },
    script: (call) => {
      reached.resolve();
      return { ...defaultScript(call), hold: new Promise(() => {}) };
    },
  });
  const turn = postJson(`${base}/demo/agent/stream`, question("Quoi ?"), { origin: base });
  await reached.promise;
  child.kill("SIGTERM");
  const sse = await (await turn).text();
  assert.match(sse, /"type":"error","errorText":"L’agent n’a pas pu terminer la recherche\. Réessayez dans un instant\."/u);
  assert.ok(!/"type":"data-citation"/u.test(sse));
  const [code, signal] = await once(child, "exit");
  assert.ok(code === 0 || signal === "SIGTERM", `exit ${code} ${signal}`);
});

test("a drain ends a turn still connecting to the engine, instead of waiting on a handshake that never finishes", async (t) => {
  const reached = Promise.withResolvers();
  let engineClosed;
  const { base, child, modelRequests } = await startServer(t, {
    env: { DEMO_DRAIN_MS: "50" },
    mcp: { holdRpc: (method, { closed }) => (method === "initialize" ? ((engineClosed = closed), reached.resolve(), closed) : undefined) },
  });
  const turn = postJson(`${base}/demo/agent/stream`, question("Quoi ?"), { origin: base });
  await reached.promise;
  child.kill("SIGTERM");
  // The turn is aborted after the grace period, which cancels the pending handshake: the response
  // ends with the fixed failure sentence, the engine's request is closed, and the process leaves.
  const sse = await (await turn).text();
  assert.match(sse, /"type":"error","errorText":"L’agent n’a pas pu terminer la recherche\. Réessayez dans un instant\."/u);
  await engineClosed;
  const [code, signal] = await once(child, "exit");
  assert.ok(code === 0 || signal === "SIGTERM", `exit ${code} ${signal}`);
  assert.equal(modelRequests.length, 0);
});
