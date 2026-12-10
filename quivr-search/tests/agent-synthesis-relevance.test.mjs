// Owner of the synthesis step's relevance guidance: a passage is evidence only if it speaks to what the question asks,
// not because it mentions the same entity. The stubs prove what the model is told and what the pipeline publishes from
// what it writes; they say nothing about whether a hosted model follows the guidance. That is measured by replaying
// the same synthetic questions against the live deployment, never here.
import assert from "node:assert/strict";
import test from "node:test";
import { ask, callTool, handleOf, parts, say, startAgent } from "./agent-fixture.mjs";
import { ABSTENTION_TEXT } from "../agent/contract.ts";

const ANCHOR = "The harbour footbridge opened to walkers";
const synthesis = (body) => !body.tools?.length;
const system = (request) => request.body.messages.find((m) => m.role === "system")?.content ?? "";
const text = (message) => parts(message, "text").map((p) => p.text).join("");
const scripted = (reply) => ({ body }) =>
  synthesis(body) ? reply(body) : body.messages.some((m) => m.role === "tool") ? say("Fin.") : callTool("search", { query: "harbour footbridge" });

test("the synthesis step is told to answer what is asked, to cite only passages that speak to it, and to abstain otherwise", async (t) => {
  const { url, modelRequests } = await startAgent(t, { script: scripted(() => say("ABSTENTION")) });
  await ask(url, "Who designed the harbour footbridge?");
  const rules = system(modelRequests.find((r) => synthesis(r.body)));

  // Relevance, not mention, makes a passage evidence; and an unanswered question is not answered with related facts.
  assert.match(rules, /Réponds à ce que la question demande, pas au sujet dont elle parle/u);
  assert.match(rules, /mentionne la même personne, organisation, lieu ou thème ne suffit pas/u);
  assert.match(rules, /ne résume pas d’autres faits à la place et ne cite pas ces passages : écris uniquement ABSTENTION/u);
  // An answer that the passages state, in either direction, stays valid.
  assert.match(rules, /affirmative et une réponse négative sont toutes deux valables/u);
  // The older rule that invited a prose explanation of missing evidence contradicted the sentinel rule.
  assert.doesNotMatch(rules, /dis-le simplement/u);
  // The one refusal, and its wording, are unchanged.
  assert.match(rules, /écris uniquement le mot ABSTENTION/u);
});

test("the guidance names no entity, date, wording or question of any evaluation: it holds for any corpus", async (t) => {
  const { url, modelRequests } = await startAgent(t, { script: scripted(() => say("ABSTENTION")) });
  await ask(url, "Who designed the harbour footbridge?");
  const rules = system(modelRequests.find((r) => synthesis(r.body)));
  assert.doesNotMatch(rules, /harbour|footbridge|passerelle|award|prix/iu);
});

test("a grounded affirmative answer keeps its citation", async (t) => {
  const { url } = await startAgent(t, { script: scripted((body) => say(`Elle a ouvert le 3 mars 2025 [${handleOf(body, ANCHOR)}].`)) });
  const { message } = await ask(url, "When did the harbour footbridge open?");
  assert.match(text(message), /3 mars 2025 \[\d+\]/u);
  assert.equal(parts(message, "data-citation").length, 1);
  assert.ok(!parts(message, "data-caveat").some((p) => p.data.kind === "abstention"));
});

test("an answer the passage states as a negative keeps its citation", async (t) => {
  const { url } = await startAgent(t, { script: scripted((body) => say(`Non : elle n’a pas ouvert avant le 3 mars 2025 [${handleOf(body, ANCHOR)}].`)) });
  const { message } = await ask(url, "Did the harbour footbridge open before March 2025?");
  assert.match(text(message), /n’a pas ouvert avant le 3 mars 2025 \[\d+\]/u);
  assert.equal(parts(message, "data-citation").length, 1);
});

test("the sentinel still gives the one fixed refusal and no citation", async (t) => {
  const { url } = await startAgent(t, { script: scripted(() => say("ABSTENTION")) });
  const { message } = await ask(url, "Who designed the harbour footbridge?");
  assert.equal(text(message), ABSTENTION_TEXT);
  assert.equal(parts(message, "data-citation").length, 0);
  assert.ok(parts(message, "data-caveat").some((p) => p.data.kind === "abstention"));
});
