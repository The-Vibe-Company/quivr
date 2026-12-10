// Owner of the wire contract of POST /demo/agent/stream: what a browser built
// on @ai-sdk/react reads. The sample turn goes through the SDK's own client
// path (DefaultChatTransport, then readUIMessageStream), so a chunk it would
// reject, or a part it would not fold into the message, fails here.
import assert from "node:assert/strict";
import test from "node:test";
import { DefaultChatTransport, readUIMessageStream } from "ai";
import { ABSTENTION_TEXT } from "../agent/contract.ts";
import { SAMPLE_ABSTENTION_TURN_CHUNKS, SAMPLE_AUDIO_CITATION_CHUNK, SAMPLE_PART_TEXT, SAMPLE_TURN_CHUNKS, sampleTurnSse } from "../agent/sample-turn.ts";

async function fold(sse) {
  const transport = new DefaultChatTransport({
    api: "/demo/agent/stream",
    fetch: async () => new Response(sse, { headers: { "content-type": "text/event-stream" } }),
  });
  const stream = await transport.sendMessages({
    chatId: "c1",
    messages: [{ id: "u1", role: "user", parts: [{ type: "text", text: "Quand le pont a-t-il ouvert ?" }] }],
    trigger: "submit-message",
    abortSignal: undefined,
  });
  let last;
  for await (const message of readUIMessageStream({ stream })) last = message;
  return last;
}

test("a sample turn folds into the message a browser renders", async () => {
  const message = await fold(sampleTurnSse());
  assert.deepEqual(
    [...new Set(message.parts.map((p) => p.type))].sort(),
    ["data-caveat", "data-citation", "data-phase", "data-step", "source-document", "text"],
  );
  // Data parts that share an id reconcile: one step, one part per phase.
  const steps = message.parts.filter((p) => p.type === "data-step");
  assert.equal(steps.length, 1);
  assert.equal(steps[0].data.status, "done");
  assert.deepEqual(
    message.parts.filter((p) => p.type === "data-phase").map((p) => [p.data.phase, p.data.status]),
    [["search", "done"], ["verify", "done"], ["synthesize", "done"]],
  );
  assert.equal(message.parts.find((p) => p.type === "text").text, "Le pont a ouvert le 3 mars 2025 [1].");
  assert.deepEqual(message.metadata.usage, {
    steps: 2,
    total_tokens: 1873,
    input_tokens: 1610,
    output_tokens: 263,
    usage_reported: true,
    tool_calls: 1,
  });
});

test("the sample never carries private reasoning or raw tool output", () => {
  const types = new Set(SAMPLE_TURN_CHUNKS.map((c) => c.type));
  for (const forbidden of ["reasoning-start", "reasoning-delta", "reasoning-end", "tool-input-start", "tool-input-available", "tool-output-available"])
    assert.ok(!types.has(forbidden), forbidden);
});

test("a citation's offsets count Unicode code points, not UTF-16 units", () => {
  const { data } = SAMPLE_TURN_CHUNKS.find((c) => c.type === "data-citation");
  // Literal arithmetic: 24 characters precede the quote (22 + two newlines), the quote is
  // 71 code points, and the bridge emoji is one code point but two UTF-16 units.
  assert.equal(data.start, 24);
  assert.equal(data.end, 95);
  assert.equal(Array.from(SAMPLE_PART_TEXT).slice(24, 95).join(""), data.quote);
  assert.notEqual(SAMPLE_PART_TEXT.slice(24, 95), data.quote);
});

test("a refusal is the fixed sentence with an abstention caveat and no citation", async () => {
  const message = await fold(sampleTurnSse(SAMPLE_ABSTENTION_TURN_CHUNKS));
  assert.equal(message.parts.find((p) => p.type === "text").text, ABSTENTION_TEXT);
  assert.deepEqual(message.parts.filter((p) => p.type === "data-caveat").map((p) => p.data.kind), ["abstention"]);
  assert.equal(message.parts.filter((p) => p.type === "data-citation").length, 0);
  assert.equal(message.metadata.usage.usage_reported, true);
});

test("an audio citation anchors on transcript code points and carries playback timing apart from them", async () => {
  const { data } = SAMPLE_AUDIO_CITATION_CHUNK;
  // Literal arithmetic: the second segment of the transcript starts after 28 code points and a blank line.
  assert.deepEqual([data.modality, data.start, data.end, Array.from(data.quote).length], ["audio", 30, 110, 80]);
  assert.equal(data.end - data.start, Array.from(data.quote).length);
  assert.deepEqual([data.start_ms, data.end_ms], [5000, 9500]);
  const message = await fold(sampleTurnSse([...SAMPLE_TURN_CHUNKS.slice(0, -2), SAMPLE_AUDIO_CITATION_CHUNK, ...SAMPLE_TURN_CHUNKS.slice(-2)]));
  assert.deepEqual(message.parts.filter((p) => p.type === "data-citation").map((p) => p.data.modality), ["text", "audio"]);
});
