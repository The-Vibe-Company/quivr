// Owner of the question that names a document by its title: the first search also looks the quoted title up, inside the
// same search, and what it finds is first in the evidence. The stub engine ranks as a limit-8 hybrid search does on
// a long question: nine notes that share its words come back first and the document, further down, does not. A model's
// own follow-up that adds a language the document is not tagged with cannot find it either. The stubs prove what the
// agent sends and offers, not how a hosted model behaves.
import assert from "node:assert/strict";
import test from "node:test";
import { ask, callTool, handleOf, parts, say, startAgent } from "./agent-fixture.mjs";

const QUOTE = "Every ferry carries one lifebuoy per ten passengers.";
const TITLED = 'In the document "Ferry Safety Charter", what was said about lifebuoys?';
const synthesis = (body) => !body.tools?.length;
const searches = (mcpCalls) => mcpCalls.filter((c) => c.name === "search").map((c) => c.args);
const env = { DEMO_AGENT_INITIAL_SEARCH: "true" };

/** The model of the live failure: one follow-up search that adds a language nobody asked for, then it writes. */
const filtering = ({ body }) => {
  if (synthesis(body)) return JSON.stringify(body.messages).includes(QUOTE) ? say(`Chaque ferry porte une bouée par dix passagers [${handleOf(body, QUOTE)}].`) : say("ABSTENTION");
  return JSON.stringify(body.messages).includes("ferry lifebuoy rule") ? say("Fin.") : callTool("search", { query: "ferry lifebuoy rule", language: "en" });
};
const abstained = (message) => parts(message, "data-caveat").some((p) => p.data.kind === "abstention");

test("a document named by its quoted title is found and cited when the question's own words and a model's filter both miss it", async (t) => {
  const { url, mcpCalls, modelRequests } = await startAgent(t, { script: filtering, env });
  const { message } = await ask(url, TITLED);

  assert.equal(parts(message, "data-citation").length, 1);
  assert.equal(parts(message, "data-citation")[0].data.quote, QUOTE);
  assert.ok(!abstained(message));
  // The document is the first passage the model is shown, with the signal that its title is the one the question names.
  const shown = JSON.stringify(modelRequests[0].body.messages);
  assert.ok(shown.indexOf(QUOTE) > 0 && shown.indexOf(QUOTE) < shown.indexOf("Quarterly note 1"));
  assert.match(shown, /titre cité/u);
  // One search in the progress the browser sees and in the budget, however many calls the engine took.
  const [first, second] = searches(mcpCalls);
  assert.equal(first.query, TITLED);
  assert.equal(second.query, "Ferry Safety Charter");
  assert.equal(parts(message, "data-step").filter((p) => p.data.kind === "search").length, 2);
});

test("the title is looked up in exactly the question's scope: same corpora, modalities and predicates, nothing wider", async (t) => {
  const { url, mcpCalls } = await startAgent(t, { script: () => say("Fin."), env });
  const restricted = [{ field: "metadata.published_at", gte: "2025-01-01T00:00:00Z" }];
  const { message } = await ask(url, TITLED, { corpora: ["crp_a"], modalities: ["text"], predicates: restricted });
  const [question, title] = searches(mcpCalls);
  assert.deepEqual({ ...title, query: question.query, mode: question.mode }, question);
  assert.equal(title.query, "Ferry Safety Charter");
  // A corpus the request left out is never searched for the title: the same document is out of reach there.
  const other = await ask(url, TITLED, { corpora: ["crp_b"] });
  assert.ok(searches(mcpCalls).slice(2).every((a) => a.corpus_ids.join() === "crp_b"));
  assert.ok(!JSON.stringify(other.message.parts).includes(QUOTE));
  assert.ok(message);
});

test("a quoted span that is not a document's title adds nothing: speech, a search term, a title that is only close", async (t) => {
  const { url, mcpCalls } = await startAgent(t, { script: filtering, env });
  for (const question of [
    'He said "we sail at dawn" in the document: what was said about lifebuoys?',
    'What was said about "lifebuoys" in the document?',
    // Shares "Charter" with a real title and is not it: a near title is not the document.
    'In the document "Harbour Annex Charter", what was said about lifebuoys?',
  ]) {
    const { message } = await ask(url, question);
    assert.deepEqual(parts(message, "data-citation"), [], question);
    assert.ok(abstained(message), question);
  }
  assert.ok(searches(mcpCalls).length >= 6);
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
  assert.ok(abstained(message));
});
