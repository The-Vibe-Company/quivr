// The indexed round trip of the research agent, on what the Go engine really sent: a search hit,
// the bounded read the model asks for, and the engine's own window read that verifies the answer.
// tests/fixtures/mcp-wire.json is recorded by TestMCPWireTheResearchAgentReads (internal/transport/httpapi),
// so a change of the engine's wire fails there first. The scripted model uses only what it was sent.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { ask, callTool, handleOf, parts, readOf, say, startAgent } from "./agent-fixture.mjs";

const wire = JSON.parse(readFileSync(new URL("./fixtures/mcp-wire.json", import.meta.url), "utf8"));
const synthesis = (body) => !body.tools?.length;
const toolResults = (body) => body.messages.filter((m) => m.role === "tool").length;
const codePoints = (text, start, end) => Array.from(text).slice(start, end).join("");
const [agentRead, verifierRead] = wire.reads;

test("a search hit is expanded by a bounded read the model can ask for, and what it read is cited verified", async (t) => {
  const { url, mcpCalls } = await startAgent(t, {
    mcp: { replay: wire, authorized: [wire.corpus_id] },
    readable: [wire.corpus_id],
    // The public records lookup, as the engine answered for this Record and Version (and for no other).
    lookup: async (items) => {
      assert.deepEqual(items, wire.lookup.request.items);
      return wire.lookup.response.items;
    },
    script: ({ body }) => {
      if (synthesis(body)) return say(`Le pont a ouvert [${handleOf(body, "Le pont à haubans a ouvert")}]. Les riverains l’ont salué [${handleOf(body, "Les riverains")}].`);
      const step = toolResults(body);
      if (step === 0) return callTool("search", { query: "pont à haubans" });
      // Only what the search output showed the model: the engine's ids are not its to guess.
      if (step === 1) return callTool("read_record", { ...readOf(body, "Le pont à haubans a ouvert"), max_chars: agentRead.request.max_chars });
      return say("Fin.");
    },
  });
  const { message } = await ask(url, "Quand le pont a-t-il ouvert ?", { corpora: [wire.corpus_id] });

  // The scorer counts a read as one with passages when its step is done with hits.
  const read = parts(message, "data-step").find((p) => p.data.kind === "read");
  assert.deepEqual([read.data.status, read.data.hits > 0], ["done", true]);
  // The engine saw the recorded requests: the bounded read, then the verifier's window over what was offered.
  assert.deepEqual(mcpCalls.filter((c) => c.name === "read_record").map((c) => c.args), [agentRead.request, verifierRead.request]);

  const [hit, neighbour] = parts(message, "data-citation").map((p) => p.data);
  assert.deepEqual([hit.record_id, hit.version_id, hit.corpus_id, hit.part_key, hit.start, hit.end], [wire.hit.record_id, wire.hit.version_id, wire.corpus_id, wire.hit.part_key, wire.hit.start, wire.hit.end]);
  assert.equal(hit.quote, wire.hit.text);
  // The neighbour exists only in the bounded read, at offsets the engine's window gives, and is cut where the window ends.
  const window = agentRead.response.version.manifest.parts[0];
  assert.ok(neighbour.start > hit.end && neighbour.end === window.window_end && window.has_more === true);
  for (const citation of [hit, neighbour]) {
    assert.equal(citation.verified, true);
    assert.equal(codePoints(wire.part_text, citation.start, citation.end), citation.quote);
    assert.notEqual(wire.part_text.slice(citation.start, citation.end), citation.quote, "offsets count code points, not UTF-16 units");
  }
});
