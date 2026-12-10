// Owner of per-deployment provider routing: the same research turn through Chat
// Completions and through the stateless Responses API, against a stub that speaks both.
// What is shown is what the agent sends and what it lets out; how a hosted model answers
// is not shown, and a stub run is never a live run.
import assert from "node:assert/strict";
import test from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import {
  ask,
  BRIDGE_TEXT,
  callTool,
  ENCRYPTED_REASONING,
  handleOf,
  parts,
  post,
  REASONING_CANARY,
  say,
  startAgent,
  STUB_KEY,
  STUB_MODEL_KEY,
} from "./agent-fixture.mjs";

// model-a is called through Chat Completions (the default), model-b through Responses.
const ENV = { AZURE_FOUNDRY_MODEL_APIS: "model-b=responses" };
const ADAPTERS = [
  { name: "Chat Completions", model: "model-a", path: "/openai/v1/chat/completions" },
  { name: "stateless Responses", model: "model-b", path: "/openai/v1/responses" },
];
const toolOutputs = (body) => body.messages.filter((m) => m.role === "tool").length;
const research = ({ body }) =>
  !body.tools?.length
    ? say(`Le pont a ouvert [${handleOf(body, "Le pont à haubans a ouvert")}]. Les riverains l’ont salué [${handleOf(body, "Les riverains")}].`)
    : [callTool("search", { query: "pont haubans ouverture" }), callTool("read_record", { record_id: "rec_bridge", around_offset: 24 }), say("Fin.")][toolOutputs(body)];
const codePoints = (text, start, end) => Array.from(text).slice(start, end).join("");

for (const { name, model, path } of ADAPTERS) {
  test(`${name}: the deployment is called on its own path with the wire its API needs`, async (t) => {
    const { url, modelRequests } = await startAgent(t, { env: ENV, script: research });
    await ask(url, "Quand le pont a-t-il ouvert ?", { model });
    assert.equal(modelRequests.length, 4);
    for (const request of modelRequests) {
      assert.equal(request.url, path);
      assert.equal(request.headers["api-key"], STUB_MODEL_KEY);
      assert.equal(request.headers.authorization, undefined, "no bearer header: Azure takes the api-key header");
      assert.equal(request.body.model, model);
      assert.equal(request.body.stream, true);
    }
    const [first] = modelRequests.map((r) => r.body);
    assert.deepEqual(first.tools.map((tool) => tool.name ?? tool.function.name), ["search", "read_record"]);
    if (model === "model-a") {
      assert.equal(first.max_completion_tokens, 4096);
      assert.ok(!("max_tokens" in first) && !("store" in first));
    } else {
      // Stateless: nothing stored by the provider, nothing chained, the provider's reasoning handed back encrypted.
      for (const { body } of modelRequests) {
        assert.equal(body.store, false);
        assert.deepEqual(body.include, ["reasoning.encrypted_content"]);
        assert.ok(!("previous_response_id" in body));
        assert.equal(body.max_output_tokens, 4096);
        assert.ok(!("max_completion_tokens" in body));
      }
      assert.ok(first.tools.every((tool) => tool.type === "function"));
    }
  });

  test(`${name}: a multi-step turn continues statelessly, cites exactly, and totals its usage`, async (t) => {
    const { url, modelRequests, logs } = await startAgent(t, { env: ENV, script: research });
    const { message } = await ask(url, "Quand le pont a-t-il ouvert ?", { model });

    // Each tool output goes back under the id of the call that asked for it, in the next request.
    const step = (n) => modelRequests[n].body;
    if (model === "model-a") {
      assert.deepEqual(step(1).messages.filter((m) => m.role === "tool").map((m) => m.tool_call_id), ["call_0_0"]);
      assert.deepEqual(step(2).messages.filter((m) => m.role === "tool").map((m) => m.tool_call_id), ["call_0_0", "call_1_0"]);
      assert.ok(!JSON.stringify(step(2)).includes(REASONING_CANARY), "reasoning is not sent back on Chat Completions");
    } else {
      const calls = (n) => step(n).input.filter((i) => i.type === "function_call").map((i) => i.call_id);
      const outputs = (n) => step(n).input.filter((i) => i.type === "function_call_output").map((i) => i.call_id);
      assert.deepEqual([calls(1), outputs(1)], [["call_0_0"], ["call_0_0"]]);
      assert.deepEqual([calls(2), outputs(2)], [["call_0_0", "call_1_0"], ["call_0_0", "call_1_0"]]);
      // The provider's reasoning goes back as an encrypted item, once per earlier step, never chained by id.
      assert.deepEqual(step(2).input.filter((i) => i.type === "reasoning").map((i) => i.encrypted_content), [ENCRYPTED_REASONING, ENCRYPTED_REASONING]);
      assert.ok(step(2).input.every((i) => i.type !== "item_reference"));
    }
    // The tool output the model reads is framed evidence, never the engine's raw result.
    const lastOutput = (n) => (model === "model-a" ? step(n).messages.filter((m) => m.role === "tool").at(-1).content : step(n).input.filter((i) => i.type === "function_call_output").at(-1).output);
    assert.match(lastOutput(2), /<quivr_evidence nonce="[0-9a-f]+">/u);
    assert.ok(!lastOutput(2).includes("retrieval_profile"));

    // The answer's citations are the ledger's, with exact code point offsets.
    const [opening, neighbour] = parts(message, "data-citation").map((p) => p.data);
    assert.deepEqual([opening.start, opening.end, neighbour.start, neighbour.end], [24, 95, 97, 133]);
    for (const c of [opening, neighbour]) assert.equal(codePoints(BRIDGE_TEXT, c.start, c.end), c.quote);
    // Four generation steps (search, read, end of research, answer) at 120 tokens each.
    assert.deepEqual(message.metadata.usage, { steps: 4, total_tokens: 480, input_tokens: 400, output_tokens: 80, usage_reported: true, tool_calls: 2 });
    assert.deepEqual(logs.map((l) => l.outcome), ["ok"]);
  });

  test(`${name}: no reasoning, encrypted reasoning, key or provider text reaches a browser or a log`, async (t) => {
    const { url, logs } = await startAgent(t, { env: ENV, script: research });
    const { chunks, raw } = await ask(url, "Quand le pont a-t-il ouvert ?", { model });
    const everything = raw + JSON.stringify(logs);
    for (const secret of [REASONING_CANARY, ENCRYPTED_REASONING, STUB_MODEL_KEY, STUB_KEY, "rs_stub", "resp_stub", "call_0_0"])
      assert.ok(!everything.includes(secret), `leaked ${secret}`);
    for (const chunk of chunks) assert.match(chunk.type, /^(start|finish|message-metadata|text-start|text-delta|text-end|source-document|data-(phase|step|citation|caveat))$/u);
  });

  test(`${name}: a client that leaves aborts the provider call behind it`, async (t) => {
    let arrived;
    const reached = new Promise((resolve) => (arrived = resolve));
    const { url, modelRequests, logs } = await startAgent(t, {
      env: ENV,
      script: () => ({ ...callTool("search", { query: "pont" }), hold: reached.then(() => new Promise(() => {})) }),
    });
    const leave = new AbortController();
    const asked = ask(url, "Quoi ?", { model, signal: leave.signal }).catch(() => undefined);
    const deadline = AbortSignal.timeout(5000);
    while (!modelRequests.length) {
      if (deadline.aborted) assert.fail("the provider was never called");
      await delay(5);
    }
    arrived();
    leave.abort();
    await asked;
    await modelRequests[0].closed;
    while (!logs.length) {
      if (deadline.aborted) assert.fail("no log line");
      await delay(5);
    }
    assert.equal(logs[0].outcome, "aborted");
    assert.equal(modelRequests.length, 1);
  });
}

test("a deployment that cannot call tools on Chat Completions fails as the live one did, and nothing of the refusal leaks", async (t) => {
  // This is the failure routing exists to avoid: model-b configured as chat, refused with tools.
  const echo = "PROVIDER-ECHO-CANARY-3318";
  const errors = t.mock.method(console, "error", () => undefined);
  const { url, logs } = await startAgent(t, {
    script: ({ body }) => (body.tools?.length ? { fail: { status: 400, message: `tools are not supported: ${echo}` } } : say("Rien.")),
  });
  const { message, raw } = await ask(url, "Quoi ?", { model: "model-b" }).catch((error) => ({ message: undefined, raw: String(error) }));
  assert.ok(!raw.includes(echo));
  assert.ok(!(message ? JSON.stringify(message) : "").includes(echo));
  assert.equal(logs.length, 1);
  assert.deepEqual([logs[0].outcome, logs[0].error_status], ["error", 400]);
  assert.ok(!JSON.stringify(logs).includes(echo));
  assert.ok(!JSON.stringify(errors.mock.calls.map((c) => c.arguments.map(String))).includes(echo), "the provider's text is not printed to the server console");
  const sse = await (await fetch(url, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ model: "model-b", messages: [{ role: "user", parts: [{ type: "text", text: "Quoi ?" }] }] }) })).text();
  assert.match(sse, /"type":"error","errorText":"L’agent n’a pas pu terminer la recherche\. Réessayez dans un instant\."/u);
  assert.ok(!sse.includes(echo));
});

test("the session shows the allowlist only: which API a deployment uses is not published", async (t) => {
  const { agent, url } = await startAgent(t, { env: ENV });
  assert.deepEqual(agent.sessionFields(), { agent_enabled: true, agent_models: ["model-a", "model-b"], agent_default_model: "model-a" });
  assert.ok(!JSON.stringify(agent.sessionFields()).includes("responses"));
  const refused = await post(url, { model: "model-c", messages: [{ role: "user", parts: [{ type: "text", text: "Bonjour" }] }] });
  assert.equal(refused.status, 400);
});
