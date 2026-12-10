// Owner of the guarantees an answer rests on, as an independent premerge review found them wanting:
// a handle is verified before it can be cited, an empty evidence set always refuses, scope and the
// photo fence hold for every tool result the model reads, mandatory bounds survive time zones, and a
// browser that leaves or a drain frees a turn even while it is still connecting to the engine.
// Ordinary local fixtures only: a stub engine and a stub model over HTTP.
import assert from "node:assert/strict";
import test from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { ABSTENTION_TEXT } from "../agent/contract.ts";
import { connectMcp } from "../agent/mcp.ts";
import { ask, callTool, handleOf, parts, say, seenBy, startAgent } from "./agent-fixture.mjs";

const synthesis = (body) => !body.tools?.length;
const toolResults = (body) => body.messages.filter((m) => m.role === "tool").length;
const until = async (condition, what, ms = 5000) => {
  const deadline = AbortSignal.timeout(ms);
  while (!condition()) {
    if (deadline.aborted) assert.fail(`timed out waiting for ${what}`);
    await delay(5);
  }
};
const lastToolOutput = (request) => JSON.stringify(request.body.messages.filter((m) => m.role === "tool").at(-1)?.content ?? request.body.input ?? "");
const handlesIn = (text) => [...text.matchAll(/\[(\d+)\]/gu)].map((m) => Number(m[1]));

test("a handle reaches the browser only for a passage verified before the answer was written", async (t) => {
  const search = ({ body }) =>
    synthesis(body)
      ? say("Ouvert le 3 mars [1]. Salué par les riverains [2].")
      : [callTool("search", { query: "pont haubans ouverture", corpus_ids: ["crp_a"] }), say("Fin.")][toolResults(body)];

  await t.test("the one passage whose canonical text differs is never offered, cited or left in the text", async (sub) => {
    // The canonical text differs from the excerpt from code point 97 on: the first passage holds, the second does not.
    const { url, modelRequests } = await startAgent(sub, { script: search, mcp: { diverge: { record_id: "rec_bridge", from: 97 } } });
    const { message, chunks } = await ask(url, "Quand le pont a-t-il ouvert ?", { modalities: ["text"] });
    const answer = modelRequests.find((r) => synthesis(r.body));
    // Evidence headers are `[n] title` at the start of a line of the packet (the prompt's own example is not one).
    const offered = [...JSON.parse(JSON.stringify(answer.body.messages.at(-1).content)).matchAll(/^\[(\d+)\] /gmu)].map((m) => Number(m[1]));
    assert.deepEqual(offered, [1], "only the verified passage was offered");
    const text = parts(message, "text").map((p) => p.text).join("");
    const cited = parts(message, "data-citation").map((p) => p.data.handle);
    // Text, citations and caveats agree: every handle shown has its citation, and nothing else is shown.
    assert.deepEqual([...new Set(handlesIn(text))], cited);
    assert.deepEqual(cited, [1]);
    assert.ok(parts(message, "data-caveat").some((p) => p.data.kind === "unverified_dropped"));
    // And the checking happened first: no text chunk precedes the last verification step.
    const lastCheck = chunks.map((c, i) => (c.type === "data-step" && c.data.kind === "lookup" && c.data.status === "done" ? i : -1)).reduce((a, b) => Math.max(a, b));
    assert.ok(lastCheck >= 0 && lastCheck < chunks.findIndex((c) => c.type === "text-start"));
  });

  await t.test("when the sole passage fails verification no handle, no answer and no citation is shown, only the refusal", async (sub) => {
    const { url, modelRequests } = await startAgent(sub, { script: search, mcp: { diverge: { record_id: "rec_bridge", from: 0 } } });
    const { message, raw } = await ask(url, "Quand le pont a-t-il ouvert ?", { modalities: ["text"] });
    assert.equal(parts(message, "text").map((p) => p.text).join(""), ABSTENTION_TEXT);
    assert.ok(!/\[\d+\]/u.test(raw) && !raw.includes("Ouvert le 3 mars"));
    assert.equal(parts(message, "data-citation").length, 0);
    assert.deepEqual(parts(message, "data-caveat").map((p) => p.data.kind).sort(), ["abstention", "unverified_dropped"]);
    assert.equal(modelRequests.filter((r) => synthesis(r.body)).length, 0, "no model was asked to write an answer it could not support");
  });
});

test("a quotation of the cited passage keeps its marker through the whole turn, an unrelated one does not", async (t) => {
  const SENTENCE = "The harbour footbridge opened to walkers on 3 March 2025, after two years of works.";
  const answering = (write) => ({ body }) =>
    synthesis(body) ? say(write(handleOf(body, "The harbour footbridge"))) : [callTool("search", { query: "harbour footbridge" }), say("Fin.")][toolResults(body)];
  const real = await startAgent(t, { script: answering((n) => `« ${SENTENCE} » — *Harbour footbridge* [${n}]`) });
  const { message } = await ask(real.url, "Quote the harbour footbridge note.");
  const text = parts(message, "text").map((p) => p.text).join("");
  // The quotation is published, under the handle of the passage that holds it, and nothing was removed.
  assert.match(text, new RegExp(`^« ${SENTENCE} » \\[(\\d+)\\] — \\*Harbour footbridge\\* \\[\\1\\]$`, "u"));
  assert.equal(parts(message, "data-citation").length, 1);
  assert.ok(!parts(message, "data-caveat").some((p) => p.data.kind === "unsupported_removed"));
  // The same attribution after a quotation the passage does not hold: the quotation goes, the attribution stays.
  const invented = await startAgent(t, { script: answering((n) => `« The footbridge cost forty million euros in total. » — *Harbour footbridge* [${n}]`) });
  const other = await ask(invented.url, "Quote the harbour footbridge note.");
  assert.match(parts(other.message, "text").map((p) => p.text).join(""), /^— \*Harbour footbridge\* \[\d+\]$/u);
  assert.ok(parts(other.message, "data-caveat").some((p) => p.data.kind === "unsupported_removed"));
});

test("with no verified evidence the answer is always the server's refusal, even when research never searched", async (t) => {
  const { url, modelRequests } = await startAgent(t, {
    script: ({ body }) => (synthesis(body) ? say("Le pont a ouvert le 3 mars 2025.") : say("Fin.")),
  });
  const { message, raw } = await ask(url, "Quand le pont a-t-il ouvert ?");
  assert.equal(parts(message, "text").map((p) => p.text).join(""), ABSTENTION_TEXT);
  assert.ok(!raw.includes("Le pont a ouvert le 3 mars"), "an unsupported factual answer never reaches the client");
  assert.ok(parts(message, "data-caveat").some((p) => p.data.kind === "abstention"));
  assert.equal(modelRequests.filter((r) => synthesis(r.body)).length, 0);
  // The one research step that ended without a tool call is the only generation step.
  assert.equal(message.metadata.usage.steps, 1);
});

test("the photo fence and the modality scope hold for every tool result the model reads", async (t) => {
  const facetsCalls = (mcpCalls) => mcpCalls.filter((c) => c.name === "facets");
  const askFacets = (fields) => ({ body, step }) => (synthesis(body) ? say("Rien.") : step === 0 ? callTool("facets", { fields }) : say("Fin."));

  await t.test("facets are counted one modality at a time, merged, and never include a photo's values", async (sub) => {
    const { url, mcpCalls, modelRequests } = await startAgent(sub, { script: askFacets([{ field: "subjects" }]) });
    const { raw } = await ask(url, "Que contiennent les corpus ?", { mode: "deep" });
    assert.deepEqual(facetsCalls(mcpCalls).map((c) => c.args.modality).sort(), ["audio", "text"]);
    const output = lastToolOutput(modelRequests.find((r) => toolResults(r.body) === 1));
    assert.match(output, /travaux \(2\)/u);
    assert.match(output, /radio \(1\)/u);
    assert.ok(!(output + raw).includes("PHOTO-ONLY-SUBJECT"));
  });

  await t.test("a turn narrowed to text counts text only", async (sub) => {
    const { url, mcpCalls, modelRequests } = await startAgent(sub, { script: askFacets([{ field: "subjects" }]) });
    await ask(url, "Que contiennent les corpus ?", { mode: "deep", modalities: ["text"] });
    assert.deepEqual(facetsCalls(mcpCalls).map((c) => c.args.modality), ["text"]);
    assert.ok(!lastToolOutput(modelRequests.find((r) => toolResults(r.body) === 1)).includes("radio"));
  });

  await t.test("a field outside the approved list is never counted for the model", async (sub) => {
    const { url, mcpCalls } = await startAgent(sub, { script: askFacets([{ field: "caption_text" }]) });
    await ask(url, "Que contiennent les corpus ?", { mode: "deep" });
    assert.deepEqual(facetsCalls(mcpCalls), []);
  });

  await t.test("a read gives each Part of a mixed record its own modality, whatever the hit that led to it", async (sub) => {
    // rec_mixed holds a written body (text) and a recording's transcript (audio, under an audio blob).
    const run = async (modalities) => {
      const { url, modelRequests } = await startAgent(sub, {
        script: ({ body }) =>
          synthesis(body) ? say("Rien.") : [callTool("search", { query: "mixte" }), callTool("read_record", { record_id: "rec_mixed", around_offset: 0 }), say("Fin.")][toolResults(body)],
      });
      const { message } = await ask(url, "Que dit le dossier mixte ?", { modalities });
      return { read: lastToolOutput(modelRequests.find((r) => toolResults(r.body) === 2)), message };
    };
    const textOnly = await run(["text"]);
    assert.match(textOnly.read, /texte écrit/u);
    assert.ok(!textOnly.read.includes("Extrait audio"), "a sibling Part of another modality is not read into a text-only turn");
    const audioOnly = await run(["audio"]);
    assert.match(audioOnly.read, /Extrait audio/u);
    assert.ok(!audioOnly.read.includes("texte écrit"));
    const both = await run(["text", "audio"]);
    assert.ok(both.read.includes("texte écrit") && both.read.includes("Extrait audio"));
  });

  await t.test("the modality of a read passage is its own Part's, so a citation of the sibling is audio", async (sub) => {
    const { url } = await startAgent(sub, {
      script: ({ body }) =>
        synthesis(body)
          ? say(`Écrit [${handleOf(body, "Dossier mixte")}] et dit [${handleOf(body, "Speaker 1")}].`)
          : [callTool("search", { query: "mixte" }), callTool("read_record", { record_id: "rec_mixed", around_offset: 0 }), say("Fin.")][toolResults(body)],
    });
    const { message } = await ask(url, "Que dit le dossier mixte ?", { modalities: ["text", "audio"] });
    assert.deepEqual(parts(message, "data-citation").map((p) => [p.data.part_key, p.data.modality]).sort(), [["body", "text"], ["transcript", "audio"]]);
  });
});

test("a mandatory lower bound survives a model bound written in another time zone", async (t) => {
  const { url, mcpCalls } = await startAgent(t, {
    script: ({ body }) => (synthesis(body) ? say("Rien.") : [callTool("search", { query: "pont", published_from: "2025-03-01T11:00:00+02:00" }), say("Fin.")][toolResults(body)]),
  });
  await ask(url, "Quoi ?", { predicates: [{ field: "metadata.published_at", gte: "2025-03-01T10:00:00Z" }] });
  const [bound] = mcpCalls.find((c) => c.name === "search").args.filter.metadata;
  // 11:00+02:00 is 09:00Z, looser than the mandatory 10:00Z, so the mandatory bound stays.
  assert.deepEqual(bound, { field: "metadata.published_at", gte: "2025-03-01T10:00:00Z" });
});

test("a browser that leaves frees its turn even while the agent is still connecting to the engine", async (t) => {
  for (const method of ["initialize", "tools/list"]) {
    await t.test(`while ${method} is pending`, async (sub) => {
      let stalled;
      const { agent, url, logs, modelRequests } = await startAgent(sub, {
        mcp: { holdRpc: (name, { closed }) => (name === method ? ((stalled = closed), closed) : undefined) },
      });
      const leave = new AbortController();
      const asked = ask(url, "Quoi ?", { signal: leave.signal }).catch(() => undefined);
      await until(() => stalled !== undefined, `${method} to reach the engine`);
      assert.equal(agent.active, 1);
      leave.abort();
      await asked;
      await stalled; // the engine saw its request closed
      await until(() => logs.length === 1, "the turn's log");
      assert.equal(logs[0].outcome, "aborted");
      await until(() => agent.active === 0, "the turn slot to be freed");
      assert.equal(modelRequests.length, 0, "no model call was made for a turn that never connected");
    });
  }
});

test("the engine handshake is bounded: an engine that never answers is given up on", async (t) => {
  // The stub never answers initialize; a 1 ms setup deadline stands for the real 10 s one.
  const { mcpServer } = await startAgent(t, { mcp: { holdRpc: (_name, { closed }) => closed } });
  await assert.rejects(
    connectMcp({ url: `http://127.0.0.1:${mcpServer.address().port}/mcp`, key: "stub-read-key", correlationId: "deadline", setupTimeoutMs: 1 }),
    (error) => error instanceof Error,
  );
});

test("a Part read by key keeps its provenance: the recording above it is resolved, and what cannot be resolved is not read", async (t) => {
  const readBy = (record_id, part_key) => ({ body, step }) =>
    synthesis(body) ? say("Rien.") : step === 0 ? callTool("search", { query: record_id === "rec_orphan" ? "orphelin" : "mixte" }) : step === 1 ? callTool("read_record", { record_id, part_key }) : say("Fin.");
  const readOutput = (modelRequests) => lastToolOutput(modelRequests.find((r) => toolResults(r.body) === 2));

  await t.test("the transcript asked for by key is audio, because its recording is looked up first", async (sub) => {
    const { url, mcpCalls, modelRequests } = await startAgent(sub, { script: readBy("rec_mixed", "transcript") });
    const { message } = await ask(url, "Que dit le dossier mixte ?", { modalities: ["audio"] });
    assert.match(readOutput(modelRequests), /Extrait audio/u, "the transcript was read in an audio-only turn");
    // The narrowed reply holds no recording, so the agent asked the engine for it by key.
    // Then only the verification read of the offered passage, which is of the transcript again.
    const reads = mcpCalls.filter((c) => c.name === "read_record").map((c) => c.args.part_keys?.join());
    assert.deepEqual(reads.slice(0, 2), ["transcript", "source"]);
    assert.ok(reads.slice(2).every((k) => k === "transcript"));
    assert.ok(!parts(message, "data-caveat").some((p) => p.data.kind === "media_withheld"));
  });

  await t.test("the same read in a text-only turn reads nothing: the Part is audio, whatever the key", async (sub) => {
    const { url, modelRequests } = await startAgent(sub, { script: readBy("rec_mixed", "transcript") });
    await ask(url, "Que dit le dossier mixte ?", { modalities: ["text"] });
    assert.ok(!readOutput(modelRequests).includes("Extrait audio"));
  });

  await t.test("a Part whose parent cannot be found is unknown and is withheld, never read as text", async (sub) => {
    const { url, mcpCalls, modelRequests } = await startAgent(sub, { script: readBy("rec_orphan", "body") });
    const { message } = await ask(url, "Que dit le document orphelin ?");
    assert.ok(!readOutput(modelRequests).includes("provenance de ce texte"));
    assert.equal(parts(message, "data-caveat").find((p) => p.data.kind === "media_withheld")?.data.count, 1);
    const reads = mcpCalls.filter((c) => c.name === "read_record").map((c) => c.args.part_keys?.join());
    assert.deepEqual(reads.slice(0, 2), ["body", "ghost"], "the missing parent was asked for, and the engine had none");
  });
});

test("a mandatory bound given under both spellings of a field keeps the tighter one, as the production parser accepts it", async (t) => {
  const { url, mcpCalls } = await startAgent(t, {
    script: ({ body }) => (synthesis(body) ? say("Rien.") : [callTool("search", { query: "pont" }), say("Fin.")][toolResults(body)]),
  });
  await ask(url, "Quoi ?", {
    predicates: [
      { field: "published_at", gte: "2025-03-01T10:00:00Z" },
      { field: "metadata.published_at", gte: "2025-03-01T09:00:00Z" },
    ],
  });
  assert.deepEqual(mcpCalls.find((c) => c.name === "search").args.filter.metadata, [{ field: "metadata.published_at", gte: "2025-03-01T10:00:00Z" }]);
  // Both spellings of a list intersect; two lists with nothing in common are refused.
  const none = await fetch(url, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ messages: [{ role: "user", parts: [{ type: "text", text: "Q" }] }], predicates: [{ field: "language", any_of: ["fr"] }, { field: "metadata.language", any_of: ["en"] }] }) });
  assert.equal(none.status, 400);
});
