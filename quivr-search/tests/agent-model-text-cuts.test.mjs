// What the agent cuts out of a document's title or metadata and sends to the model is cut by code points, as
// every other range of the agent is (see codepoints.ts). A cut by UTF-16 units splits an emoji and leaves a lone
// surrogate in the request, which JSON escapes but a strict decoder behind the provider cannot read as text.
import assert from "node:assert/strict";
import test from "node:test";
import { modelMetadata } from "../agent/egress.ts";
import { frameEvidence } from "../agent/ledger.ts";

const LONE_SURROGATE = /[\ud800-\udbff](?![\udc00-\udfff])|(?<![\ud800-\udbff])[\udc00-\udfff]/u;

const evidence = { handle: 1, record_id: "r", version_id: "v", part_key: "p", corpus_id: "c", modality: "text", start: 0, end: 5, quote: "texte" };

test("a title is cut by code points: an emoji on the cut is kept whole or left out, never split", () => {
  for (const pad of [158, 159, 160]) {
    const framed = frameEvidence({ ...evidence, title: `${"a".repeat(pad)}🌉 suite` }, "n");
    assert.ok(!LONE_SURROGATE.test(framed), `emoji after ${pad} units`);
  }
  // Text without astral characters is cut exactly where it was.
  assert.ok(frameEvidence({ ...evidence, title: "é".repeat(200) }, "n").startsWith(`[1] ${"é".repeat(160)}\n`));
  assert.ok(frameEvidence({ ...evidence, title: "🌉".repeat(200) }, "n").startsWith(`[1] ${"🌉".repeat(160)}\n`));
});

test("a metadata value is cut by code points too", () => {
  for (const pad of [198, 199, 200]) {
    const out = modelMetadata({ source: `${"s".repeat(pad)}🌉x` });
    assert.ok(!LONE_SURROGATE.test(out.source), `emoji after ${pad} units`);
  }
  assert.equal(modelMetadata({ source: "é".repeat(300) }).source, "é".repeat(200));
});
