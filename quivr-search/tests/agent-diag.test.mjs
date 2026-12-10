// The local dev stage diagnostic (agent/diag.ts): off by default, dev questions only, one line of counts
// and enums per turn, and the first stage at which an anchor of the answer disappears. Neutral stub corpus.
import assert from "node:assert/strict";
import { existsSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { parseTable, safe } from "../agent/diag.ts";
import { REASONING_CANARY } from "../agent/stub/model.mjs";
import { ask, callTool, handleOf, say, startAgent } from "./agent-fixture.mjs";

const QUESTION = "Quand le pont a-t-il ouvert ?";
const ANCHOR = "a ouvert le 3 mars 2025";
const synthesis = (body) => !body.tools?.length;
const cited = (body) => say(`Le pont a ouvert le 3 mars 2025 [${handleOf(body, "Le pont à haubans a ouvert")}].`);

function setup() {
  const dir = mkdtempSync(join(tmpdir(), "diag-"));
  const table = join(dir, "table.json");
  const out = join(dir, "diag.jsonl");
  writeFileSync(table, JSON.stringify({ split: "dev", probes: [{ key: "d01.1", question: QUESTION, anchors: [ANCHOR] }] }));
  return { table, out, env: { QUIVR_AGENT_DIAG_TABLE: table, QUIVR_AGENT_DIAG_OUT: out } };
}
const scripted = (answer) => ({ body }) => (synthesis(body) ? answer(body) : body.messages.some((m) => m.role === "tool") ? say("Fin.") : callTool("search", { query: "pont à haubans" }));
const lines = (out) => readFileSync(out, "utf8").split("\n").filter(Boolean).map((l) => JSON.parse(l));

test("it is off unless both settings are given, and records only dev questions of the table", async (t) => {
  const { table, out, env } = setup();
  for (const partial of [{}, { QUIVR_AGENT_DIAG_TABLE: table }, { QUIVR_AGENT_DIAG_OUT: out }]) {
    const { url } = await startAgent(t, { env: partial, script: scripted(cited) });
    await ask(url, QUESTION, { corpora: ["crp_a"] });
    assert.equal(existsSync(out), false, "no file without both settings");
  }
  const { url } = await startAgent(t, { env, script: scripted(cited) });
  await ask(url, "Une autre question, hors de la table ?", { corpora: ["crp_a"] });
  assert.equal(existsSync(out), false, "a turn outside the table writes nothing");
  await ask(url, QUESTION, { corpora: ["crp_a"] });
  assert.equal(lines(out).length, 1);
});

test("a table that is not the dev split's is refused", () => {
  assert.throws(() => parseTable({ split: "heldout", probes: [{ key: "d01.1", question: "q", anchors: [] }] }));
  assert.throws(() => parseTable({ split: "dev", probes: [{ key: "h01.1", question: "q", anchors: [] }] }));
  assert.equal(safe({ case: "d01.1", note: "free text" }), false, "an unlisted key fails the record closed");
  assert.equal(safe({ result: "some model sentence" }), false, "a string that is not an enum fails the record closed");
});

// One answerable turn, one stage varied; what the diagnostic says and where the support first disappeared.
const stages = [
  ["cited", cited, {}, { first_loss: "none_lost", result: "cited" }],
  ["model writes the sentinel", () => say("ABSTENTION"), {}, { first_loss: "synthesis", result: "sentinel" }],
  ["model writes nothing", () => ({ reasoning: REASONING_CANARY }), {}, { first_loss: "synthesis", result: "empty" }],
  ["markers it was not offered", () => say("Le pont a ouvert le 3 mars 2025 [9]."), {}, { first_loss: "synthesis", result: "invalid_markers_only" }],
  ["no markers", () => say("Le pont a ouvert le 3 mars 2025."), {}, { first_loss: "synthesis", result: "no_markers" }],
  ["marker before the claim", (body) => say(`[${handleOf(body, "Le pont à haubans a ouvert")}] Le pont a ouvert le 3 mars 2025.`), {}, { first_loss: "synthesis", result: "valid_markers_dropped" }],
  ["lookup fails", cited, { lookup: async () => { throw Object.assign(new Error("lookup failed"), { reason: "http_status", status: 503 }); } }, { first_loss: "verify_current", result: "not_run" }],
  ["lookup times out", cited, { lookup: async () => { throw Object.assign(new Error("x"), { name: "TimeoutError" }); } }, { first_loss: "verify_current", result: "not_run" }],
];
for (const [name, answer, options, want] of stages) {
  test(`stage split: ${name}`, async (t) => {
    const { env, out } = setup();
    const { url } = await startAgent(t, { env, script: scripted(answer), ...options });
    await ask(url, QUESTION, { corpora: ["crp_a"] });
    const [r] = lines(out);
    assert.deepEqual([r.first_loss, r.synthesis.result], [want.first_loss, want.result]);
    assert.equal(safe(r), true);
    if (name.startsWith("lookup")) assert.equal(r.verify_current.outcome, name.endsWith("fails") ? "http_status" : "timeout");
    if (name === "cited") {
      assert.deepEqual([r.anchors.in_ledger, r.anchors.in_current, r.anchors.in_offered, r.anchors.in_cited, r.final.citations], [1, 1, 1, 1, 1]);
      assert.equal(r.tools.search_passages > 0 && r.verify_passages.ok > 0 && r.synthesis.finish_reason === "stop", true);
    }
  });
}

test("a record holds counts and enums only: no text, question, id or reasoning", async (t) => {
  const { env, out } = setup();
  const { url } = await startAgent(t, { env, script: scripted(cited) });
  await ask(url, QUESTION, { corpora: ["crp_a"] });
  const raw = readFileSync(out, "utf8");
  for (const secret of ["pont", "haubans", "rec_bridge", "ver_bridge", "crp_a", "body", REASONING_CANARY, "stub-read-key", "http", ANCHOR]) assert.equal(raw.includes(secret), false, `the file must not hold ${secret}`);
});
