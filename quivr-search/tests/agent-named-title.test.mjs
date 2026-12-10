// Owner of the question that names a document by its quoted title. The first search of a turn also looks each quoted
// span up on its own, as a search of the model's budget with its own step, and keeps only a document whose title it
// is. The stub engine ranks as a limit-8 hybrid search does on a long question: nine notes that share its words come
// back first and the document, further down, does not. A model's own follow-up that adds a language the document is
// not tagged with cannot find it either. The stubs prove what the agent sends, spends and offers, not how a hosted
// model behaves.
import assert from "node:assert/strict";
import test from "node:test";
import { ask, callTool, handleOf, parts, say, startAgent } from "./agent-fixture.mjs";

const QUOTE = "Every ferry carries one lifebuoy per ten passengers.";
const TITLED = 'In the document « Ferry Safety Charter », what was said about lifebuoys?';
const synthesis = (body) => !body.tools?.length;
const searches = (mcpCalls) => mcpCalls.filter((c) => c.name === "search").map((c) => c.args);
const env = { DEMO_AGENT_INITIAL_SEARCH: "true" };
const searchSteps = (message) => parts(message, "data-step").filter((p) => p.data.kind === "search").map((p) => [p.data.query, p.data.status]);
const caveats = (message) => parts(message, "data-caveat").map((p) => p.data.kind);

/** The model of the live failure: one follow-up search that adds a language nobody asked for, then it writes. */
const filtering = ({ body }) => {
  if (synthesis(body)) return JSON.stringify(body.messages).includes(QUOTE) ? say(`Chaque ferry porte une bouée par dix passagers [${handleOf(body, QUOTE)}].`) : say("ABSTENTION");
  return JSON.stringify(body.messages).includes("ferry lifebuoy rule") ? say("Fin.") : callTool("search", { query: "ferry lifebuoy rule", language: "en" });
};

test("a document named by its quoted title is found and cited when the question's own words and a model's filter both miss it", async (t) => {
  const { url, mcpCalls, modelRequests, logs } = await startAgent(t, { script: filtering, env });
  const { message } = await ask(url, TITLED);

  assert.equal(parts(message, "data-citation").length, 1);
  assert.equal(parts(message, "data-citation")[0].data.quote, QUOTE);
  assert.ok(!caveats(message).includes("abstention"));
  // The document is the first passage the model is shown, under what the engine found, not under what the user meant.
  const shown = JSON.stringify(modelRequests[0].body.messages);
  assert.ok(shown.indexOf(QUOTE) > 0 && shown.indexOf(QUOTE) < shown.indexOf("Quarterly note 1"));
  assert.match(shown, /titre exact : « Ferry Safety Charter »/u);
});

test("each look-up of a title is one search of the budget and one step, and the model keeps a search of its own", async (t) => {
  const { url, mcpCalls, logs } = await startAgent(t, { script: filtering, env });
  const { message } = await ask(url, TITLED);

  // fast has 3 searches: the title, the question, and the model's own follow-up, which still runs.
  assert.deepEqual(searches(mcpCalls).map((a) => a.query), ["Ferry Safety Charter", TITLED, "ferry lifebuoy rule"]);
  assert.deepEqual(searchSteps(message), [["Ferry Safety Charter", "done"], [TITLED, "done"], ["ferry lifebuoy rule", "done"]]);
  assert.equal(logs[0].tool_calls, 3);
  assert.ok(!caveats(message).includes("budget_exhausted"));
});

test("two quoted spans cost two searches only where the model keeps room: one in fast, both in deep", async (t) => {
  const two = 'Between « Ferry Safety Charter » and « Lifebuoy Inspection Log », what was said about lifebuoys?';
  const fast = await startAgent(t, { script: filtering, env });
  const quick = await ask(fast.url, two);
  assert.deepEqual(searchSteps(quick.message).map(([q]) => q), ["Ferry Safety Charter", two, "ferry lifebuoy rule"]);
  assert.equal(fast.logs[0].tool_calls, 3);

  const deep = await startAgent(t, { script: filtering, env });
  const full = await ask(deep.url, two, { mode: "deep" });
  assert.deepEqual(searchSteps(full.message).map(([q]) => q), ["Ferry Safety Charter", "Lifebuoy Inspection Log", two, "ferry lifebuoy rule"]);
  assert.equal(deep.logs[0].tool_calls, 4);
});

test("the title is looked up in exactly the question's scope: same corpora, modalities and predicates, nothing wider", async (t) => {
  const { url, mcpCalls } = await startAgent(t, { script: () => say("Fin."), env });
  const restricted = [{ field: "metadata.published_at", gte: "2025-01-01T00:00:00Z" }];
  await ask(url, TITLED, { corpora: ["crp_a"], modalities: ["text"], predicates: restricted });
  const [title, question] = searches(mcpCalls);
  assert.deepEqual({ ...title, query: question.query }, question);
  assert.equal(title.query, "Ferry Safety Charter");
  // A corpus the request left out is never searched for the title: the same document is out of reach there.
  const other = await ask(url, TITLED, { corpora: ["crp_b"] });
  assert.ok(searches(mcpCalls).slice(2).every((a) => a.corpus_ids.join() === "crp_b"));
  assert.ok(!JSON.stringify(other.message.parts).includes(QUOTE));
});

test("a quoted span that is not a document's title adds nothing: speech, a search term, a title that is only close", async (t) => {
  const { url } = await startAgent(t, { script: filtering, env });
  for (const question of [
    'He said « we sail at dawn » in the document: what was said about lifebuoys?',
    'What was said about « lifebuoys » in the document?',
    // Shares "Charter" with a real title and is not it: a near title is not the document.
    'In the document « Harbour Annex Charter », what was said about lifebuoys?',
  ]) {
    const { message } = await ask(url, question);
    assert.deepEqual(parts(message, "data-citation"), [], question);
    assert.ok(caveats(message).includes("abstention"), question);
  }
});

test("a quoted phrase that is also a document's title is reported as what the engine found, never as the user's choice", async (t) => {
  const { url, modelRequests } = await startAgent(t, { script: () => say("Fin."), env });
  await ask(url, "Who said « Lifebuoy Inspection Log » first?");
  const shown = JSON.stringify(modelRequests[0].body.messages);
  assert.match(shown, /titre exact : « Lifebuoy Inspection Log »/u);
  assert.doesNotMatch(shown, /cité|demandé|choisi/u);
});

test("a question with no quoted span is searched once, as before", async (t) => {
  const { url, mcpCalls } = await startAgent(t, { script: () => say("Fin."), env });
  await ask(url, "What was said about lifebuoys in the document?");
  assert.equal(searches(mcpCalls).length, 1);
});

test("the document found by its title is verified like any other: a withdrawn record is not cited", async (t) => {
  const { url } = await startAgent(t, {
    script: filtering, env,
    lookup: async (items) => items.map((item, index) => ({ index, record: { record_id: item.record_id, source: { corpus_id: "crp_a" }, withdrawn: item.record_id === "rec_charter", current_version_id: item.version_id } })),
  });
  const { message } = await ask(url, TITLED);
  assert.deepEqual(parts(message, "data-citation"), []);
  assert.ok(caveats(message).includes("abstention"));
});
