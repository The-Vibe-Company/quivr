// Owner of the first search of a turn: the user's question as written, over the whole scope, with only the
// request's own restrictions. The stub engine honours the date and language filters it is sent, so what a model
// adds on its own (a language, a date range, a rewrite) can lose a passage the question itself finds. The stubs prove
// what the agent sends and offers, not how a hosted model writes its queries.
import assert from "node:assert/strict";
import test from "node:test";
import { ask, callTool, handleOf, parts, say, startAgent } from "./agent-fixture.mjs";

const QUESTION = "When did the harbour footbridge open?";
const ANCHOR = "The harbour footbridge opened to walkers";
const synthesis = (body) => !body.tools?.length;
const toolResults = (body) => body.messages.filter((m) => m.role === "tool").length;
const searches = (mcpCalls) => mcpCalls.filter((c) => c.name === "search").map((c) => c.args);
const cited = (message) => parts(message, "data-citation").map((p) => p.data.quote ?? p.data.text ?? JSON.stringify(p.data));

/**
 * A model that writes what the regression looked like: a rewrite in the demo's language, with a language filter
 * and a date window it was never asked for. Its own search finds nothing; it then writes from what it has.
 */
const rewriting = ({ body }) => {
  if (synthesis(body)) {
    return body.messages.some((m) => JSON.stringify(m.content).includes(ANCHOR)) ? say(`Il a ouvert le 3 mars 2025 [${handleOf(body, ANCHOR)}].`) : say("ABSTENTION");
  }
  // One rewrite of its own, whatever it has been shown so far.
  return JSON.stringify(body.messages).includes("inauguration") ? say("Recherche terminée.") : callTool("search", { query: "inauguration passerelle du port", language: "fr", published_from: "2025-04-01" });
};

test("the question as written is searched first, so what a model's own filtered rewrite misses is still cited", async (t) => {
  const on = await startAgent(t, { script: rewriting, env: { DEMO_AGENT_INITIAL_SEARCH: "true" } });
  const withInitial = await ask(on.url, QUESTION);
  const off = await startAgent(t, { script: rewriting });
  const without = await ask(off.url, QUESTION);

  // The control: the model alone, with its own language and date filters, finds nothing and the turn refuses.
  assert.equal(parts(without.message, "data-citation").length, 0);
  assert.ok(parts(without.message, "data-caveat").some((p) => p.data.kind === "abstention"));
  // The same model, the same script: the first search carried the answer.
  assert.equal(parts(withInitial.message, "data-citation").length, 1);
  assert.ok(!parts(withInitial.message, "data-caveat").some((p) => p.data.kind === "abstention"));
  assert.match(withInitial.message.parts.find((p) => p.type === "text").text, /3 mars 2025 \[\d+\]/u);
  // The model's own search, filters included, still ran as it wrote it, after the question's.
  const sent = searches(on.mcpCalls);
  assert.equal(sent.length, 2);
  assert.deepEqual(sent[1].filter.metadata.map((m) => m.field).sort(), ["metadata.language", "metadata.published_at"]);
});

test("the first search is exactly the question over the whole scope and the request's restrictions, nothing added", async (t) => {
  const { url, mcpCalls, modelRequests } = await startAgent(t, { script: () => say("Fin."), env: { DEMO_AGENT_INITIAL_SEARCH: "true" } });
  const restricted = [{ field: "metadata.published_at", gte: "2025-03-01T00:00:00Z", lte: "2025-03-31T23:59:59Z" }];
  await ask(url, QUESTION, { corpora: ["crp_a"], modalities: ["text"], predicates: restricted });
  await ask(url, QUESTION);

  const [bounded, open] = searches(mcpCalls);
  // Neither the language of the demo nor a date is invented; what the request said reaches the engine untouched.
  assert.deepEqual(bounded, { query: QUESTION, corpus_ids: ["crp_a"], mode: "hybrid", limit: 8, filter: { modalities: ["text"], metadata: restricted } });
  assert.deepEqual(open, { query: QUESTION, corpus_ids: ["crp_a", "crp_b"], mode: "hybrid", limit: 8, filter: { modalities: ["text", "audio"] } });
  // The model starts from what the engine returned, as the answer of a search it "made", with a locator to read around.
  const first = modelRequests[0].body.messages;
  assert.equal(first.filter((m) => m.role === "tool").length, 1);
  assert.match(JSON.stringify(first), /lecture/u);
});

test("the first search spends one search of the budget and shows as one: the model gets the rest, and nothing goes over", async (t) => {
  const { url, mcpCalls, logs } = await startAgent(t, {
    script: ({ body }) => (synthesis(body) ? say("ABSTENTION") : toolResults(body) < 4 ? callTool("search", { query: `variante ${toolResults(body)}` }) : say("Fin.")),
    env: { DEMO_AGENT_INITIAL_SEARCH: "true" },
  });
  const { message } = await ask(url, QUESTION);

  // fast: 3 searches. The question's, then two of the model's; the third it asks for is refused before the engine.
  assert.equal(searches(mcpCalls).length, 3);
  assert.deepEqual(parts(message, "data-step").filter((p) => p.data.kind === "search").map((p) => [p.data.status, p.data.query]), [
    ["done", QUESTION], ["done", "variante 1"], ["done", "variante 2"], ["error", "variante 3"],
  ]);
  assert.equal(logs[0].tool_calls, 3);
  assert.ok(parts(message, "data-caveat").some((p) => p.data.kind === "budget_exhausted"));
});

test("a follow-up is not searched by the server: its words lean on the conversation, which only the model reads", async (t) => {
  const { url, mcpCalls, modelRequests } = await startAgent(t, { script: () => say("Fin."), env: { DEMO_AGENT_INITIAL_SEARCH: "true" } });
  const earlier = [
    { id: "u0", role: "user", parts: [{ type: "text", text: QUESTION }] },
    { id: "a0", role: "assistant", parts: [{ type: "text", text: "Le 3 mars 2025." }] },
  ];
  await ask(url, "And who opened it?", { history: earlier });

  assert.deepEqual(searches(mcpCalls), []);
  assert.equal(modelRequests[0].body.messages.filter((m) => m.role === "tool").length, 0);
});

test("what the first search finds is verified like any other passage: a withdrawn record is never cited", async (t) => {
  const { url } = await startAgent(t, {
    script: ({ body }) => (synthesis(body) ? say(`Il a ouvert [${handleOf(body, ANCHOR)}].`) : say("Fin.")),
    lookup: async (items) => items.map((item, index) => ({ index, record: { record_id: item.record_id, source: { corpus_id: "crp_a" }, withdrawn: true, current_version_id: item.version_id } })),
    env: { DEMO_AGENT_INITIAL_SEARCH: "true" },
  });
  const { message } = await ask(url, QUESTION);

  assert.deepEqual(cited(message), []);
  assert.ok(parts(message, "data-caveat").some((p) => p.data.kind === "unverified_dropped"));
  assert.ok(parts(message, "data-caveat").some((p) => p.data.kind === "abstention"));
});
