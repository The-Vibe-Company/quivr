// Owner of what happens after the engine returns a document whose title the question quoted: when the only text of the
// hit is the headline itself, the turn reads the document's body, as a normal read of the read budget, so the model is
// not left to cite a headline for an article. The stub keeps an article's headline in a Part of its own, as a
// syndicated article does, and its body never repeats the title. The stubs prove what the agent reads, spends and
// offers, not how a hosted model behaves.
import assert from "node:assert/strict";
import test from "node:test";
import { ask, callTool, handleOf, parts, readOf, say, startAgent } from "./agent-fixture.mjs";

const BODY = "Excavation of the east basin starts in June.";
const WIRE = "What does the article « Harbour Dredging Update » say about the schedule?";
const env = { DEMO_AGENT_INITIAL_SEARCH: "true" };
const synthesis = (body) => !body.tools?.length;
// The research's own reads; the verifier's re-reads of a passage always name its Part and its offset.
const research = (c) => c.name === "search" || (c.name === "read_record" && c.args.offset === undefined && !c.args.part_keys);
const reads = (mcpCalls) => mcpCalls.filter((c) => c.name === "read_record" && research(c)).map((c) => c.args);
const names = (mcpCalls) => mcpCalls.filter(research).map((c) => c.name);
const steps = (message, kind) => parts(message, "data-step").filter((p) => p.data.kind === kind).map((p) => p.data.status);
const abstained = (message) => parts(message, "data-caveat").some((p) => p.data.kind === "abstention");
const citing = ({ body }) => (synthesis(body) ? (JSON.stringify(body.messages).includes(BODY) ? say(`Les travaux commencent en juin [${handleOf(body, BODY)}].`) : say("ABSTENTION")) : say("Fin."));

test("a headline-only hit on a quoted title is followed by a bounded read of the body, which is cited", async (t) => {
  const { url, mcpCalls, modelRequests, logs } = await startAgent(t, { script: citing, env });
  const { message } = await ask(url, WIRE);

  assert.equal(parts(message, "data-citation").length, 1);
  assert.equal(parts(message, "data-citation")[0].data.quote, BODY);
  assert.equal(parts(message, "data-citation")[0].data.part_key, "body");
  assert.ok(!abstained(message));
  // One read of the record, the version the hit named, no Part named and the mode's window; after the title search.
  assert.deepEqual(reads(mcpCalls), [{ record_id: "rec_wire", version_id: "ver_wire_1", max_chars: 3000 }]);
  assert.deepEqual(names(mcpCalls), ["search", "read_record", "search"]);
  // It is a read of the budget and a step of its own; the model is told the hit was the headline.
  assert.deepEqual(steps(message, "read"), ["done"]);
  assert.equal(logs[0].tool_calls, 3);
  const shown = JSON.stringify(modelRequests[0].body.messages);
  assert.match(shown, /extrait est le titre/u);
  assert.ok(shown.indexOf(BODY) > 0);
});

test("the model keeps a read of its own: the turn's read uses one of the two, and a third is refused", async (t) => {
  const { url, logs } = await startAgent(t, {
    script: ({ body }) => {
      if (synthesis(body)) return say("ABSTENTION");
      const own = body.messages.filter((m) => m.role === "assistant" && JSON.stringify(m).includes("read_record")).length;
      // The first exchange already holds the turn's read; the model asks for two more.
      return own < 3 ? callTool("read_record", readOf(body, BODY)) : say("Fin.");
    },
    env,
  });
  const { message } = await ask(url, WIRE);
  assert.deepEqual(steps(message, "read"), ["done", "done", "error"]);
  // Title search, the turn's read, the question's search and the model's one read; the refused read is not a call.
  assert.equal(logs[0].tool_calls, 4);
});

test("a hit that already carries the document's text is not read again", async (t) => {
  const { url, mcpCalls } = await startAgent(t, { script: () => say("Fin."), env });
  await ask(url, 'In the document « Ferry Safety Charter », what was said about lifebuoys?');
  assert.deepEqual(reads(mcpCalls), []);
});

test("a document whose only text is its headline is read and said to have nothing else", async (t) => {
  const { url, mcpCalls, modelRequests } = await startAgent(t, { script: () => say("Fin."), env });
  await ask(url, "What does « Dockside Headline Digest » contain?");
  assert.equal(reads(mcpCalls).length, 1);
  assert.match(JSON.stringify(modelRequests[0].body.messages), /pas d’autre texte que son titre/u);
});

test("the body read is verified like any other passage: a withdrawn record is not cited", async (t) => {
  const { url } = await startAgent(t, {
    script: citing, env,
    lookup: async (items) => items.map((item, index) => ({ index, record: { record_id: item.record_id, source: { corpus_id: "crp_a" }, withdrawn: item.record_id === "rec_wire", current_version_id: item.version_id } })),
  });
  const { message } = await ask(url, WIRE);
  assert.deepEqual(parts(message, "data-citation"), []);
  assert.ok(abstained(message));
});

test("a document outside the request's corpora is neither found nor read", async (t) => {
  const { url, mcpCalls } = await startAgent(t, { script: citing, env });
  const { message } = await ask(url, WIRE, { corpora: ["crp_b"] });
  assert.deepEqual(reads(mcpCalls), []);
  assert.deepEqual(parts(message, "data-citation"), []);
});
