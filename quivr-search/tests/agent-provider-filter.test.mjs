// A provider's safety filter that refuses a request is a decision to respect, not a fault to work around: the turn
// ends with its own outcome, said in fixed words and distinct from a transient failure, and nothing retries it,
// reroutes it to another model, strips what the provider objected to, or echoes what the provider wrote.
// The envelope tested is the one seen live: a 400 whose body is not JSON.
import assert from "node:assert/strict";
import test from "node:test";
import { FILTERED_TEXT, ABSTENTION_TEXT } from "../agent/contract.ts";
import { defaultScript } from "../agent/stub/model.mjs";
import { ask, parts, startAgent } from "./agent-fixture.mjs";

const ECHO = "ECHOED-PRIVATE-QUESTION-5530";
const QUESTION = `Quand le pont a-t-il ouvert ? ${ECHO}`;
// An identifier-shaped value in the refusal body, next to the markers: nothing of the body but the markers may be logged.
const TENANT = "acme_private_tenant_4471";
const BLOCKED = `The response was filtered due to the prompt triggering content_filter. jailbreak: detected. tenant=${TENANT} input: ${ECHO}`;
const refuse = { fail: { status: 400, raw: BLOCKED } };
const PROVIDER_WORDS = /content_filter|jailbreak|filtered due|Azure/iu;

async function run(t, script, options = {}) {
  const agent = await startAgent(t, { script, ...options });
  const result = await ask(agent.url, QUESTION, { mode: "fast" });
  return { agent, ...result };
}

test("a non-JSON safety refusal ends the turn as a filtered outcome, in fixed words, with no error", async (t) => {
  const { message, chunks, raw } = await run(t, () => refuse);
  assert.equal(parts(message, "text").map((p) => p.text).join(""), FILTERED_TEXT);
  const caveats = parts(message, "data-caveat");
  assert.deepEqual(caveats.map((c) => c.data.kind), ["provider_filtered"]);
  assert.equal(chunks.some((c) => c.type === "error"), false, "not the transient failure");
  assert.equal(chunks.find((c) => c.type === "finish")?.finishReason, "content-filter");
  assert.equal(parts(message, "data-citation").length, 0);
  // Nothing the provider wrote, and nothing of the question, reaches the browser.
  assert.ok(!raw.includes(ECHO) && !raw.includes(TENANT) && !PROVIDER_WORDS.test(raw));
});

test("the refusal is final: one model request, no other model, no search, no synthesis", async (t) => {
  const { agent } = await run(t, () => refuse);
  assert.equal(agent.modelRequests.length, 1);
  assert.deepEqual([...new Set(agent.modelRequests.map((r) => r.body.model))], ["model-a"]);
  // The only engine call is the scope check made before any model call: no search, read or facet count follows the refusal.
  assert.deepEqual(agent.mcpCalls.map((c) => c.name), ["list_corpora"]);
});

test("the refusal is logged as its own outcome with bounded fixed fields and no echo", async (t) => {
  const { agent } = await run(t, () => refuse);
  assert.equal(agent.logs.length, 1);
  const log = agent.logs[0];
  assert.deepEqual(
    [log.outcome, log.error_status, log.error_code, log.error_markers, log.error_stage, log.error_step, log.error_tools],
    ["filtered", 400, "content_filter", ["jailbreak"], "research", 0, true],
  );
  assert.ok(!JSON.stringify(log).includes(ECHO) && !JSON.stringify(log).includes(TENANT) && !/filtered due/u.test(JSON.stringify(log)));
});

test("a JSON envelope that names the filter is the same outcome", async (t) => {
  const { agent, message, raw } = await run(t, () => ({ fail: { status: 400, message: `input: ${ECHO}`, code: "content_filter" } }));
  assert.equal(parts(message, "text").map((p) => p.text).join(""), FILTERED_TEXT);
  assert.equal(agent.logs[0].outcome, "filtered");
  assert.ok(!raw.includes(ECHO) && !JSON.stringify(agent.logs).includes(ECHO));
});

test("what is not the filter stays the transient failure: no marker, a lookalike, or another status", async (t) => {
  for (const [label, fail] of [
    ["non-JSON 400 without a marker", { status: 400, raw: `bad request ${ECHO}` }],
    ["a lookalike token", { status: 400, raw: `unknown parameter content_filter_results ${ECHO}` }],
    // Not 429 or 5xx: the SDK retries those with a backoff, which is its own behaviour and not under test.
    ["the marker on a 403", { status: 403, raw: `content_filter ${ECHO}` }],
    ["the marker on a 422", { status: 422, raw: `content_filter ${ECHO}` }],
  ]) {
    const { agent, message, chunks, raw } = await run(t, () => ({ fail }));
    assert.equal(chunks.some((c) => c.type === "error"), true, label);
    assert.equal(parts(message, "data-caveat").length, 0, label);
    assert.notEqual(agent.logs.at(-1).outcome, "filtered", label);
    assert.ok(!raw.includes(ECHO), label);
  }
});

test("a refusal of the synthesis is the filtered outcome, never the abstention that says no source was found", async (t) => {
  const { agent, message } = await run(t, (call) => (call.body.tools?.length ? defaultScript(call) : refuse));
  const text = parts(message, "text").map((p) => p.text).join("");
  assert.equal(text, FILTERED_TEXT);
  assert.notEqual(text, ABSTENTION_TEXT);
  assert.deepEqual(parts(message, "data-caveat").map((c) => c.data.kind), ["provider_filtered"]);
  assert.deepEqual([agent.logs[0].outcome, agent.logs[0].error_stage], ["filtered", "synthesis"]);
  // The research already made is not run again to get a different answer.
  assert.equal(agent.modelRequests.length, 3);
});
