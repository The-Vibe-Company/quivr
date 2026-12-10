// Owner of how a turn's corpus scope is shown to the model and enforced against it (OpenBoard #39635).
// A real GPT on Azure was told how many corpora it could search but not which, and its tool schema took
// any string, so it invented handles ("demo", "default", a name) and was refused before the search or
// facet counters moved, again and again. The scope is the server's: a call that omits `corpus_ids` searches
// all of it; the model may narrow, only to handles it is shown; a handle outside the scope is refused with the
// valid ones and never reaches the engine; and refusals cannot run a turn out of steps.
// The same turns through Chat Completions and the stateless Responses API, against stubs that speak both;
// how a hosted model behaves is not shown here, and a stub run is never a live run.
import assert from "node:assert/strict";
import test from "node:test";
import { ABSTENTION_TEXT } from "../agent/contract.ts";
import { ask, callTool, handleOf, parts, say, startAgent } from "./agent-fixture.mjs";

// model-a is called through Chat Completions (the default), model-b through Responses.
const ENV = { AZURE_FOUNDRY_MODEL_APIS: "model-b=responses" };
const ADAPTERS = [
  { name: "Chat Completions", model: "model-a" },
  { name: "stateless Responses", model: "model-b" },
];
const synthesis = (body) => !body.tools?.length;
const toolResults = (body) => body.messages.filter((m) => m.role === "tool").length;
/** The tools the model was offered, with the parameters schema each adapter sends. */
const offered = (body) =>
  Object.fromEntries((body.tools ?? []).map((tool) => [tool.name ?? tool.function.name, tool.parameters ?? tool.function.parameters]));
const systemOf = (body) => body.messages.find((m) => m.role === "system").content;
const searches = (mcpCalls) => mcpCalls.filter((c) => c.name === "search");
const stepsOf = (message, kind) => parts(message, "data-step").filter((p) => p.data.kind === kind).map((p) => p.data);
const OPENING = "Le pont à haubans a ouvert";

for (const { name, model } of ADAPTERS) {
  const run = (t, script, options = {}) => startAgent(t, { env: ENV, script, ...options });

  test(`${name}: the model is shown the valid handles, in the prompt and as the only values the schema takes`, async (t) => {
    const { url, modelRequests } = await run(t, ({ body }) => (synthesis(body) ? say("Rien.") : [callTool("search", { query: "pont" }), say("Fin.")][toolResults(body)]));
    await ask(url, "Quand le pont a-t-il ouvert ?", { model, mode: "deep" });
    const first = modelRequests[0].body;
    // The schema each adapter sends: an enum of exactly the scope, and the parameter stays optional.
    for (const tool of ["search", "facets"]) {
      const schema = offered(first)[tool];
      assert.deepEqual(schema.properties.corpus_ids.items.enum, ["crp_a", "crp_b"], tool);
      assert.ok(!schema.required?.includes("corpus_ids"), `${tool}: omitting it must stay possible`);
    }
    // The prompt names them, says omission is the normal case, and says not to invent one.
    const system = systemOf(first);
    assert.match(system, /2 corpus \(identifiants : crp_a, crp_b\)/u);
    assert.match(system, /n’indique pas `corpus_ids`/u);
    assert.match(system, /n’en invente jamais/u);
    // No other corpus is named: the one the demo may not read does not appear to the model.
    assert.ok(!JSON.stringify(first).includes("crp_private"));
  });

  test(`${name}: a call that omits corpus_ids searches the whole scope the server owns`, async (t) => {
    const { url, mcpCalls, modelRequests } = await run(t, ({ body }) =>
      synthesis(body) ? say(`Le pont a ouvert [${handleOf(body, OPENING)}].`) : [callTool("search", { query: "pont haubans" }), say("Fin.")][toolResults(body)],
    );
    const { message } = await ask(url, "Quand le pont a-t-il ouvert ?", { model, modalities: ["text"] });
    assert.deepEqual(searches(mcpCalls).map((c) => c.args.corpus_ids), [["crp_a", "crp_b"]]);
    assert.deepEqual(stepsOf(message, "search").at(-1).corpora, ["crp_a", "crp_b"]);
    assert.equal(parts(message, "data-citation").length, 1);
    assert.equal(modelRequests.filter((r) => synthesis(r.body)).length, 1);
  });

  test(`${name}: explicit narrowing to a handle of the scope is kept, and reaches the engine as asked`, async (t) => {
    const { url, mcpCalls } = await run(t, ({ body }) =>
      synthesis(body) ? say("Rien de sûr.") : [callTool("search", { query: "journal du matin", corpus_ids: ["crp_b"] }), say("Fin.")][toolResults(body)],
    );
    const { message } = await ask(url, "Que dit le journal ?", { model });
    assert.deepEqual(searches(mcpCalls).map((c) => c.args.corpus_ids), [["crp_b"]]);
    assert.deepEqual(stepsOf(message, "search").at(-1).corpora, ["crp_b"]);
    // Naming a handle twice is one corpus.
    const again = await run(t, ({ body }) => (synthesis(body) ? say("Rien.") : [callTool("search", { query: "pont", corpus_ids: ["crp_a", "crp_a"] }), say("Fin.")][toolResults(body)]));
    await ask(again.url, "Quoi ?", { model });
    assert.deepEqual(searches(again.mcpCalls).map((c) => c.args.corpus_ids), [["crp_a"]]);
  });

  test(`${name}: an invented handle never reaches the engine, is answered with the valid ones, and the next call can be right`, async (t) => {
    const { url, mcpCalls, modelRequests } = await run(t, ({ body }) =>
      synthesis(body)
        ? say(`Le pont a ouvert [${handleOf(body, OPENING)}].`)
        : [callTool("search", { query: "pont haubans", corpus_ids: ["demo"] }), callTool("search", { query: "pont haubans" }), say("Fin.")][toolResults(body)],
    );
    const { message } = await ask(url, "Quand le pont a-t-il ouvert ?", { model, modalities: ["text"] });
    assert.deepEqual(searches(mcpCalls).map((c) => c.args.corpus_ids), [["crp_a", "crp_b"]], "only the corrected call reached the engine");
    const [refused, done] = stepsOf(message, "search").filter((s) => s.status !== "running");
    assert.deepEqual([refused.status, refused.message, refused.corpora], ["error", "Corpus hors périmètre : appel refusé.", []], "the invented handle is not echoed back");
    assert.equal(done.status, "done");
    // The model is told what is valid, and not what it invented.
    const told = JSON.stringify(modelRequests.find((r) => toolResults(r.body) === 1).body.messages.at(-1));
    assert.match(told, /Omets corpus_ids pour chercher dans tout le périmètre, ou choisis parmi : crp_a, crp_b/u);
    assert.ok(!told.includes("demo"));
    assert.equal(parts(message, "data-citation").length, 1);
  });

  test(`${name}: handles outside the scope are refused, mixed with valid ones too, and never widen or reach the engine`, async (t) => {
    // crp_private is a corpus of the engine the demo may not read; "crp_b" is valid but in a call with it.
    for (const ids of [["crp_private"], ["crp_a", "crp_private"], ["crp_b", "demo"]]) {
      const { url, mcpCalls } = await run(t, ({ body }) => (synthesis(body) ? say("Rien.") : [callTool("search", { query: "pont", corpus_ids: ids }), say("Fin.")][toolResults(body)]));
      const { message } = await ask(url, "Quoi ?", { model });
      assert.deepEqual(searches(mcpCalls), [], JSON.stringify(ids));
      assert.equal(stepsOf(message, "search").at(-1).status, "error", JSON.stringify(ids));
    }
    // A request narrowed to one readable corpus narrows the scope too: crp_b is not shown, and a call that names it is
    // refused like any other outside handle, not answered from crp_a.
    const { url, mcpCalls, modelRequests } = await run(t, ({ body }) =>
      synthesis(body) ? say("Rien.") : [callTool("search", { query: "pont", corpus_ids: ["crp_b"] }), say("Fin.")][toolResults(body)],
    );
    await ask(url, "Quoi ?", { model, corpora: ["crp_a", "crp_private"] });
    assert.deepEqual(searches(mcpCalls), []);
    assert.ok(!JSON.stringify(modelRequests[0].body).includes("crp_b"), "a corpus outside the request's scope is not shown");
  });

  test(`${name}: with a single corpus the same optional enum is offered, and omission is still the normal call`, async (t) => {
    const { url, mcpCalls, modelRequests } = await run(t, ({ body }) =>
      synthesis(body) ? say("Rien.") : [callTool("search", { query: "pont" }), say("Fin.")][toolResults(body)],
    );
    await ask(url, "Quoi ?", { model, corpora: ["crp_a"] });
    const first = modelRequests[0].body;
    assert.deepEqual(offered(first).search.properties.corpus_ids.items.enum, ["crp_a"]);
    assert.ok(!offered(first).search.required.includes("corpus_ids"));
    assert.match(systemOf(first), /1 corpus \(identifiant : crp_a\)/u);
    assert.match(systemOf(first), /n’indique pas `corpus_ids`/u);
    assert.deepEqual(searches(mcpCalls).map((c) => c.args.corpus_ids), [["crp_a"]]);
    // Naming the one handle is a valid narrowing, and reaches the engine as asked.
    const named = await run(t, ({ body }) => (synthesis(body) ? say("Rien.") : [callTool("search", { query: "pont", corpus_ids: ["crp_a"] }), say("Fin.")][toolResults(body)]));
    await ask(named.url, "Quoi ?", { model, corpora: ["crp_a"] });
    assert.deepEqual(searches(named.mcpCalls).map((c) => c.args.corpus_ids), [["crp_a"]]);
  });

  test(`${name}: with a single corpus an invalid or mixed narrowing is refused, and no search or count reaches the engine`, async (t) => {
    for (const tool of ["search", "facets"]) {
      for (const ids of [["demo"], ["crp_b"], ["crp_private"], ["crp_a", "demo"], ["demo", "crp_a"]]) {
        const args = tool === "search" ? { query: "pont", corpus_ids: ids } : { fields: [{ field: "language" }], corpus_ids: ids };
        const { url, mcpCalls, modelRequests } = await run(t, ({ body }) => (synthesis(body) ? say("Rien.") : [callTool(tool, args), say("Fin.")][toolResults(body)]));
        const { message } = await ask(url, "Quoi ?", { model, mode: "deep", corpora: ["crp_a"] });
        const label = `${tool} ${JSON.stringify(ids)}`;
        // The only engine traffic is the scope discovery before the model is asked: nothing after the refused call.
        assert.deepEqual(mcpCalls.map((c) => c.name), ["list_corpora"], label);
        const step = stepsOf(message, tool).at(-1);
        assert.deepEqual([step.status, step.message, step.corpora], ["error", "Corpus hors périmètre : appel refusé.", ids.includes("crp_a") ? ["crp_a"] : []], label);
        const told = JSON.stringify(modelRequests.find((r) => toolResults(r.body) === 1).body.messages.at(-1));
        assert.match(told, /choisis parmi : crp_a\./u, label);
        assert.ok(!/demo|crp_b|crp_private/u.test(told), `${label}: nothing invented is echoed`);
        assert.equal(parts(message, "text").map((p) => p.text).join(""), ABSTENTION_TEXT, label);
      }
    }
  });

  test(`${name}: a model that keeps naming corpora outside the scope runs out of tools after two refusals, not out of steps`, async (t) => {
    for (const mode of ["fast", "deep"]) {
      // Every tool-enabled step asks for a corpus that does not exist, whatever it was told.
      const { url, mcpCalls, modelRequests } = await run(t, ({ body }) =>
        synthesis(body)
          ? say("Rien de sûr.")
          : callTool(mode === "deep" && toolResults(body) === 0 ? "facets" : "search", {
              query: "pont",
              fields: [{ field: "language" }],
              corpus_ids: ["demo"],
            }),
      );
      const { message } = await ask(url, "Quand le pont a-t-il ouvert ?", { model, mode });
      assert.deepEqual(mcpCalls.filter((c) => c.name === "search" || c.name === "facets"), [], `${mode}: nothing reached the engine`);
      const withTools = modelRequests.filter((r) => !synthesis(r.body));
      assert.equal(withTools.length, 2, `${mode}: two refused calls, then no tools`);
      const afterSecond = modelRequests.find((r) => toolResults(r.body) === 2);
      assert.ok(afterSecond && synthesis(afterSecond.body), `${mode}: the step after the second refusal has no tools`);
      assert.match(JSON.stringify(afterSecond.body.messages.at(-1)), /n’appelle plus d’outil/u, `${mode}: the second refusal says to stop`);
      // The turn goes on to its answer: nothing verified, so the server's refusal, and no step was left running.
      assert.equal(parts(message, "text").map((p) => p.text).join(""), ABSTENTION_TEXT, mode);
      assert.ok(parts(message, "data-caveat").some((p) => p.data.kind === "abstention"), mode);
      assert.ok(!message.parts.some((p) => p.type === "data-step" && p.data.status === "running"), mode);
    }
  });

  test(`${name}: refusals do not use up the budget of a model that then asks correctly`, async (t) => {
    const { url, mcpCalls } = await run(t, ({ body }) =>
      synthesis(body)
        ? say(`Le pont a ouvert [${handleOf(body, OPENING)}].`)
        : [callTool("search", { query: "pont", corpus_ids: ["demo"] }), callTool("search", { query: "pont haubans", corpus_ids: ["crp_a"] }), say("Fin.")][toolResults(body)],
    );
    const { message } = await ask(url, "Quand le pont a-t-il ouvert ?", { model, modalities: ["text"] });
    assert.deepEqual(searches(mcpCalls).map((c) => c.args.corpus_ids), [["crp_a"]]);
    assert.equal(parts(message, "data-citation").length, 1);
    assert.ok(!parts(message, "data-caveat").some((p) => p.data.kind === "budget_exhausted"));
  });
}
