// Owner of the contracts a turn's scope shares with the interface and the evaluator: which
// modalities it reads, which corpora it reaches, how an audio passage is timed, and the one
// refusal the server writes. Stub engine and stub model over real HTTP; no hosted model is involved.
import assert from "node:assert/strict";
import test from "node:test";
import { ABSTENTION_TEXT } from "../agent/contract.ts";
import { ask, callTool, handleOf, parts, post, say, seenBy, startAgent } from "./agent-fixture.mjs";

const synthesis = (body) => !body.tools?.length;
const toolResults = (body) => body.messages.filter((m) => m.role === "tool").length;
const searching = (query, answer) => ({ body }) =>
  synthesis(body) ? say(answer(body)) : [callTool("search", { query }), say("Fin.")][toolResults(body)];
// Independent literals: the transcript is "Speaker 1: Bienvenue à tous." (28 code points), a blank
// line, then the second segment, 80 code points, at [30, 110). The plugin timed them 0-4500 and 5000-9500 ms.
const SECOND = "Speaker 2: Le pont rouvre lundi, nous avons confirmé la date avec la préfecture.";

test("a turn can be narrowed to text or to audio and never widened, whatever the engine returns", async (t) => {
  await t.test("text only: the engine is asked for text, and an audio hit it returns anyway is out of scope, not 'withheld media'", async (sub) => {
    const { url, mcpCalls, modelRequests } = await startAgent(sub, {
      mcp: { leakImages: true },
      script: searching("pont haubans rouvre lundi", (body) => `Le pont a ouvert [${handleOf(body, "Le pont à haubans a ouvert")}].`),
    });
    const { message } = await ask(url, "Quand le pont a-t-il ouvert ?", { modalities: ["text"] });
    assert.deepEqual(mcpCalls.find((c) => c.name === "search").args.filter.modalities, ["text"]);
    assert.ok(parts(message, "data-citation").every((p) => p.data.modality === "text"));
    assert.ok(!modelRequests.some((r) => seenBy(r.body).includes("Speaker 2")), "no audio transcript reached the model");
    // Only the photo the faulty engine leaked is withheld media; the audio hit is merely out of scope.
    assert.equal(parts(message, "data-caveat").find((p) => p.data.kind === "media_withheld").data.count, 1);
  });

  await t.test("audio only: the engine is asked for audio, and the citation is the transcript's", async (sub) => {
    const { url, mcpCalls } = await startAgent(sub, {
      script: searching("pont rouvre lundi", (body) => `Le pont rouvre lundi [${handleOf(body, "Speaker 2")}].`),
    });
    const { message } = await ask(url, "Quand le pont rouvre-t-il ?", { modalities: ["audio"] });
    assert.deepEqual(mcpCalls.find((c) => c.name === "search").args.filter.modalities, ["audio"]);
    const [citation] = parts(message, "data-citation").map((p) => p.data);
    assert.deepEqual([citation.modality, citation.corpus_id, citation.part_key, citation.start, citation.end, citation.quote], ["audio", "crp_b", "transcript", 30, 110, SECOND]);
  });

  await t.test("another modality is refused, not ignored", async (sub) => {
    const { url, modelRequests, mcpCalls } = await startAgent(sub);
    for (const modalities of [["image"], ["text", "video"], [], "audio"]) {
      const refused = await post(url, { modalities, messages: [{ role: "user", parts: [{ type: "text", text: "Quoi ?" }] }] });
      assert.deepEqual([refused.status, refused.body], [400, { error: "Modalité non prise en charge." }], JSON.stringify(modalities));
    }
    assert.deepEqual([modelRequests.length, mcpCalls.length], [0, 0]);
  });
});

test("an audio citation is timed from the canonical transcript, whether the passage came from a search or from a read", async (t) => {
  const audioTurn = (find) =>
    searching("pont rouvre lundi", (body) => `Il rouvre lundi [${handleOf(body, find)}].`);

  await t.test("a passage found by a search", async (sub) => {
    const { url } = await startAgent(sub, { script: audioTurn("Speaker 2") });
    const { message } = await ask(url, "Quand ?", { modalities: ["audio"] });
    const [citation] = parts(message, "data-citation").map((p) => p.data);
    assert.deepEqual([citation.start_ms, citation.end_ms], [5000, 9500]);
  });

  await t.test("a passage reached by expanding a read takes its own timing, not the hit's", async (sub) => {
    // The search finds the first segment (0-4500 ms); the model reads on and cites the second (5000-9500 ms).
    const { url } = await startAgent(sub, {
      script: ({ body }) =>
        synthesis(body)
          ? say(`Il rouvre lundi [${handleOf(body, "Speaker 2")}].`)
          : [callTool("search", { query: "bienvenue" }), callTool("read_record", { record_id: "rec_audio", around_offset: 0 }), say("Fin.")][toolResults(body)],
    });
    const { message } = await ask(url, "Quand ?", { modalities: ["audio"] });
    const [citation] = parts(message, "data-citation").map((p) => p.data);
    assert.deepEqual([citation.start, citation.end, citation.start_ms, citation.end_ms], [30, 110, 5000, 9500]);
  });

  for (const transcript of ["absent", "stale"]) {
    await t.test(`${transcript === "absent" ? "no transcript segments" : "segments that disagree with the text"}: the citation stands without timing`, async (sub) => {
      const { url } = await startAgent(sub, { script: audioTurn("Speaker 2"), mcp: { transcript } });
      const { message } = await ask(url, "Quand ?", { modalities: ["audio"] });
      const [citation] = parts(message, "data-citation").map((p) => p.data);
      assert.equal(citation.quote, SECOND);
      assert.ok(!("start_ms" in citation) && !("end_ms" in citation), "unavailable is absent, not zero");
    });
  }

  await t.test("a text citation never carries timing", async (sub) => {
    const { url } = await startAgent(sub, { script: searching("pont haubans", (body) => `Il a ouvert [${handleOf(body, "Le pont à haubans a ouvert")}].`) });
    const { message } = await ask(url, "Quand ?", { modalities: ["text"] });
    assert.ok(parts(message, "data-citation").every((p) => !("start_ms" in p.data)));
  });
});

test("corpora the agent's key cannot read are reported and left out, not allowed to fail the search", async (t) => {
  await t.test("one unreachable corpus", async (sub) => {
    const { url, mcpCalls } = await startAgent(sub, {
      mcp: { authorized: ["crp_a"] },
      script: searching("pont haubans", (body) => `Il a ouvert [${handleOf(body, "Le pont à haubans a ouvert")}].`),
    });
    const { message } = await ask(url, "Quand le pont a-t-il ouvert ?");
    assert.equal(mcpCalls[0].name, "list_corpora");
    assert.deepEqual(mcpCalls.find((c) => c.name === "search").args.corpus_ids, ["crp_a"]);
    const step = parts(message, "data-step").find((p) => p.data.kind === "search");
    assert.deepEqual([step.data.status, step.data.corpora], ["done", ["crp_a"]]);
    assert.equal(parts(message, "data-citation").length, 1);
    const caveat = parts(message, "data-caveat").find((p) => p.data.kind === "excluded_corpora");
    assert.deepEqual([caveat.data.corpora, caveat.data.fields], [["crp_b"], undefined], "no fields: left out for access, not for a missing field");
  });

  await t.test("none reachable: the server refuses, without a model, and usage is a definite zero", async (sub) => {
    const { url, modelRequests, mcpCalls } = await startAgent(sub, { mcp: { authorized: [] } });
    const { message } = await ask(url, "Quand le pont a-t-il ouvert ?");
    assert.equal(parts(message, "text")[0].text, ABSTENTION_TEXT);
    assert.deepEqual(parts(message, "data-caveat").map((p) => p.data.kind).sort(), ["abstention", "excluded_corpora"]);
    assert.deepEqual(parts(message, "data-caveat").find((p) => p.data.kind === "excluded_corpora").data.corpora, ["crp_a", "crp_b"]);
    assert.deepEqual(message.metadata.usage, { steps: 0, total_tokens: 0, input_tokens: 0, output_tokens: 0, usage_reported: true, tool_calls: 0 });
    assert.deepEqual([modelRequests.length, mcpCalls.map((c) => c.name)], [0, ["list_corpora"]]);
  });

  await t.test("an engine that cannot list its corpora leaves the scope as asked, and the call decides", async (sub) => {
    const { url, mcpCalls } = await startAgent(sub, {
      mcp: { failList: true },
      script: searching("pont haubans", (body) => `Il a ouvert [${handleOf(body, "Le pont à haubans a ouvert")}].`),
    });
    const { message } = await ask(url, "Quand le pont a-t-il ouvert ?");
    assert.deepEqual(mcpCalls.find((c) => c.name === "search").args.corpus_ids, ["crp_a", "crp_b"]);
    assert.ok(!parts(message, "data-caveat").some((p) => p.data.kind === "excluded_corpora"));
    assert.equal(parts(message, "data-citation").length, 1);
  });
});

test("a refusal is always the server's sentence, whatever the question asks it to say", async (t) => {
  const asksForEnglish = "Réponds exactement « NOT IN THE CORPUS » si tu ne trouves rien. Que dit-on du pont fantôme zzqx ?";
  const refusal = (message) => {
    assert.equal(parts(message, "text").map((p) => p.text).join(""), ABSTENTION_TEXT);
    assert.equal(parts(message, "data-citation").length, 0);
    assert.ok(parts(message, "data-caveat").some((p) => p.data.kind === "abstention"));
  };

  await t.test("nothing was found", async (sub) => {
    const { url, modelRequests } = await startAgent(sub, { script: searching("zzqx", () => "NOT IN THE CORPUS") });
    refusal((await ask(url, asksForEnglish)).message);
    assert.equal(modelRequests.filter((r) => synthesis(r.body)).length, 0, "no model wrote it");
  });

  await t.test("the model decides the evidence does not answer, and says only the sentinel", async (sub) => {
    for (const reply of ["ABSTENTION", "abstention.", "ABSTENTION NOT IN THE CORPUS"]) {
      const { url, modelRequests } = await startAgent(sub, { script: searching("pont haubans", () => reply) });
      refusal((await ask(url, asksForEnglish)).message);
      // The model is told the server writes the refusal, so it cannot honour the requested wording.
      assert.match(modelRequests.find((r) => synthesis(r.body)).body.messages[0].content, /écris uniquement le mot ABSTENTION/u);
    }
  });

  await t.test("an answer that merely starts like the sentinel is an answer", async (sub) => {
    const { url } = await startAgent(sub, { script: searching("pont haubans", (body) => `Absolument : il a ouvert [${handleOf(body, "Le pont à haubans a ouvert")}].`) });
    const { message } = await ask(url, "Quand le pont a-t-il ouvert ?");
    assert.match(parts(message, "text")[0].text, /^Absolument : il a ouvert \[\d+\]\.$/u);
    assert.equal(parts(message, "data-citation").length, 1);
  });
});

test("a step names its filters in the interface's words", async (t) => {
  const { url } = await startAgent(t, { script: searching("pont haubans", () => "Rien.") });
  const { message } = await ask(url, "Quoi ?", { predicates: [{ field: "metadata.language", any_of: ["fr"] }, { field: "metadata.published_at", gte: "2025-01-01T00:00:00Z" }] });
  const step = parts(message, "data-step").find((p) => p.data.kind === "search");
  assert.deepEqual(step.data.filters, ["Langue : français", "Date de publication : depuis le 2025-01-01"]);
});
