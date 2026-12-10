// Owner of per-deployment provider routing: the same research turn through Chat
// Completions and through the stateless Responses API, against a stub that speaks both.
// What is shown is what the agent sends and what it lets out; how a hosted model answers
// is not shown, and a stub run is never a live run.
import assert from "node:assert/strict";
import { ABSTENTION_TEXT } from "../agent/contract.ts";
import test from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import {
  ask,
  BRIDGE_TEXT,
  callTool,
  ENCRYPTED_REASONING,
  handleOf,
  readOf,
  parts,
  post,
  REASONING_CANARY,
  say,
  startAgent,
  STUB_KEY,
  STUB_MODEL_KEY,
} from "./agent-fixture.mjs";

// model-a is called through Chat Completions (the default), model-b through Responses.
const ENV = { AZURE_FOUNDRY_MODEL_APIS: "model-b=responses" };
const ADAPTERS = [
  { name: "Chat Completions", model: "model-a", path: "/openai/v1/chat/completions" },
  { name: "stateless Responses", model: "model-b", path: "/openai/v1/responses" },
];
const toolOutputs = (body) => body.messages.filter((m) => m.role === "tool").length;
const research = ({ body }) =>
  !body.tools?.length
    ? say(`Le pont a ouvert [${handleOf(body, "Le pont à haubans a ouvert")}]. Les riverains l’ont salué [${handleOf(body, "Les riverains")}].`)
    : toolOutputs(body) === 0
      ? callTool("search", { query: "pont haubans ouverture" })
      : toolOutputs(body) === 1
        ? callTool("read_record", readOf(body, "Le pont à haubans a ouvert"))
        : say("Fin.");
const codePoints = (text, start, end) => Array.from(text).slice(start, end).join("");

for (const { name, model, path } of ADAPTERS) {
  test(`${name}: the deployment is called on its own path with the wire its API needs`, async (t) => {
    const { url, modelRequests } = await startAgent(t, { env: ENV, script: research });
    await ask(url, "Quand le pont a-t-il ouvert ?", { model });
    assert.equal(modelRequests.length, 4);
    for (const request of modelRequests) {
      assert.equal(request.url, path);
      assert.equal(request.headers["api-key"], STUB_MODEL_KEY);
      assert.equal(request.headers.authorization, undefined, "no bearer header: Azure takes the api-key header");
      assert.equal(request.body.model, model);
      assert.equal(request.body.stream, true);
    }
    const [first] = modelRequests.map((r) => r.body);
    assert.deepEqual(first.tools.map((tool) => tool.name ?? tool.function.name), ["search", "read_record"]);
    if (model === "model-a") {
      assert.equal(first.max_completion_tokens, 4096);
      assert.ok(!("max_tokens" in first) && !("store" in first));
    } else {
      // Stateless: nothing stored by the provider, nothing chained, the provider's reasoning handed back encrypted.
      for (const { body } of modelRequests) {
        assert.equal(body.store, false);
        assert.deepEqual(body.include, ["reasoning.encrypted_content"]);
        assert.ok(!("previous_response_id" in body));
        assert.equal(body.max_output_tokens, 4096);
        assert.ok(!("max_completion_tokens" in body));
      }
      assert.ok(first.tools.every((tool) => tool.type === "function"));
    }
  });

  test(`${name}: a multi-step turn continues statelessly, cites exactly, and totals its usage`, async (t) => {
    const { url, modelRequests, logs } = await startAgent(t, { env: ENV, script: research });
    const { message } = await ask(url, "Quand le pont a-t-il ouvert ?", { model });

    // Each tool output goes back under the id of the call that asked for it, in the next request.
    const step = (n) => modelRequests[n].body;
    if (model === "model-a") {
      assert.deepEqual(step(1).messages.filter((m) => m.role === "tool").map((m) => m.tool_call_id), ["call_0_0"]);
      assert.deepEqual(step(2).messages.filter((m) => m.role === "tool").map((m) => m.tool_call_id), ["call_0_0", "call_1_0"]);
      assert.ok(!JSON.stringify(step(2)).includes(REASONING_CANARY), "reasoning is not sent back on Chat Completions");
    } else {
      const calls = (n) => step(n).input.filter((i) => i.type === "function_call").map((i) => i.call_id);
      const outputs = (n) => step(n).input.filter((i) => i.type === "function_call_output").map((i) => i.call_id);
      assert.deepEqual([calls(1), outputs(1)], [["call_0_0"], ["call_0_0"]]);
      assert.deepEqual([calls(2), outputs(2)], [["call_0_0", "call_1_0"], ["call_0_0", "call_1_0"]]);
      // The provider's reasoning goes back as an encrypted item, once per earlier step, never chained by id.
      assert.deepEqual(step(2).input.filter((i) => i.type === "reasoning").map((i) => i.encrypted_content), [ENCRYPTED_REASONING, ENCRYPTED_REASONING]);
      assert.ok(step(2).input.every((i) => i.type !== "item_reference"));
    }
    // The tool output the model reads is framed evidence, never the engine's raw result.
    const lastOutput = (n) => (model === "model-a" ? step(n).messages.filter((m) => m.role === "tool").at(-1).content : step(n).input.filter((i) => i.type === "function_call_output").at(-1).output);
    assert.match(lastOutput(2), /<quivr_evidence nonce="[0-9a-f]+">/u);
    assert.ok(!lastOutput(2).includes("retrieval_profile"));

    // The answer's citations are the ledger's, with exact code point offsets.
    const [opening, neighbour] = parts(message, "data-citation").map((p) => p.data);
    assert.deepEqual([opening.start, opening.end, neighbour.start, neighbour.end], [24, 95, 97, 133]);
    for (const c of [opening, neighbour]) assert.equal(codePoints(BRIDGE_TEXT, c.start, c.end), c.quote);
    // Four generation steps (search, read, end of research, answer) at 120 tokens each.
    assert.deepEqual(message.metadata.usage, { steps: 4, total_tokens: 480, input_tokens: 400, output_tokens: 80, usage_reported: true, tool_calls: 2 });
    assert.deepEqual(logs.map((l) => l.outcome), ["ok"]);
  });

  // What an answer publishes: claims a verified passage backs, and nothing else, however the model wrote it.
  const answering = (write) => ({ body }) =>
    !body.tools?.length
      ? write(handleOf(body, "Le pont à haubans a ouvert"), handleOf(body, "Les riverains"))
      : [callTool("search", { query: "pont haubans ouverture", corpus_ids: ["crp_a"] }), say("Fin.")][toolOutputs(body)];
  const visible = (message) => parts(message, "text").map((p) => p.text).join("");
  const caveats = (message) => parts(message, "data-caveat").map((p) => p.data.kind).sort();
  const markersOf = (text) => [...new Set([...text.matchAll(/\[(\d+)\]/gu)].map((m) => Number(m[1])))].sort();

  test(`${name}: a mixed answer keeps the supported claims and loses the unsupported one with its marker`, async (t) => {
    const { url } = await startAgent(t, {
      env: ENV,
      script: answering((a, b) => say(`Le pont a ouvert le 3 mars [${a}]. Il a coûté 40 millions [9]. Les riverains l’ont salué [${b}].`)),
    });
    const { message, raw } = await ask(url, "Que sait-on du pont ?", { model, modalities: ["text"] });
    assert.equal(visible(message), "Le pont a ouvert le 3 mars [1]. Les riverains l’ont salué [2].");
    assert.ok(!raw.includes("40 millions"), "the unsupported claim is nowhere in the stream");
    // The citations are exactly the markers of the text: both directions.
    assert.deepEqual(parts(message, "data-citation").map((p) => p.data.handle).sort(), markersOf(visible(message)));
    const removed = parts(message, "data-caveat").find((p) => p.data.kind === "unsupported_removed");
    assert.equal(removed.data.count, 1);
    assert.ok(!caveats(message).includes("abstention"));
  });

  // A marker backs only the sentence it ends: an uncited sentence is never published under the next one's citation.
  const claims = (a, b) => ({
    between: `Le pont a ouvert le 3 mars [${a}]. Les travaux ont coûté 40 millions. Les riverains ont salué l’ouverture [${b}].`,
    around: `Il fait très beau. Le pont a ouvert le 3 mars [${a}]. Les travaux ont coûté 40 millions. Les riverains ont salué l’ouverture [${b}]. Merci de votre attention.`,
  });
  const GROUNDED = "Le pont a ouvert le 3 mars [1]. Les riverains ont salué l’ouverture [2]";

  test(`${name}: a complete answer loses every uncited sentence, before, between and after the cited ones`, async (t) => {
    for (const [where, count, shape] of [["between", 1, "between"], ["before, between and after", 3, "around"]]) {
      const { url } = await startAgent(t, { env: ENV, script: answering((a, b) => say(claims(a, b)[shape])) });
      const { message, raw } = await ask(url, "Que sait-on du pont ?", { model, modalities: ["text"] });
      assert.equal(visible(message), `${GROUNDED}.`, where);
      for (const lost of ["40 millions", "très beau", "Merci"]) assert.ok(!raw.includes(lost), `${where}: ${lost}`);
      assert.deepEqual(parts(message, "data-citation").map((p) => p.data.handle).sort(), markersOf(visible(message)), where);
      assert.equal(parts(message, "data-caveat").find((p) => p.data.kind === "unsupported_removed").data.count, count, `${where}: one per claim removed`);
    }
  });

  test(`${name}: an interrupted answer keeps the cited claims and none of the uncited ones, and says what was left out`, async (t) => {
    // Cut right after the later marker (held back), and after more text (settled, tail dropped).
    for (const [where, rest] of [["right after the later marker", []], ["after more text", [" Puis les travaux ont coûté 40 millions."]]]) {
      const { url } = await startAgent(t, { env: ENV, script: answering((a, b) => ({ cutAfter: [claims(a, b).between.slice(0, -1), ...rest] })) });
      const { message, chunks, raw } = await ask(url, "Que sait-on du pont ?", { model, modalities: ["text"] });
      assert.equal(visible(message), GROUNDED, where);
      assert.ok(!raw.includes("40 millions"), where);
      assert.deepEqual(parts(message, "data-citation").map((p) => p.data.handle).sort(), [1, 2], where);
      const at = (type) => chunks.findIndex((c) => c.type === type);
      assert.ok(at("text-end") < at("data-citation") && at("data-citation") < at("error"), `${where}: ${chunks.map((c) => c.type).join()}`);
      // The sentence that was left out is reported on this path too (plus the tail, when there is one).
      assert.equal(parts(message, "data-caveat").find((p) => p.data.kind === "unsupported_removed").data.count, 1 + rest.length, where);
    }
  });

  test(`${name}: an answer that is only markers backs nothing and is the fixed refusal, complete or interrupted`, async (t) => {
    for (const reply of ["[1]", "[1][2]", "[1]. [2]"]) {
      const { url } = await startAgent(t, { env: ENV, script: answering((a, b) => say(reply.replace("[1]", `[${a}]`).replace("[2]", `[${b}]`))) });
      const { message } = await ask(url, "Que sait-on du pont ?", { model, modalities: ["text"] });
      assert.equal(visible(message), ABSTENTION_TEXT, reply);
      assert.equal(parts(message, "data-citation").length, 0, reply);
      assert.deepEqual(caveats(message), ["abstention"], "no claim was removed, so no claim count is reported");
    }
    // Interrupted after a bare marker: nothing was published, so no text and no citation, only the failure.
    const { url } = await startAgent(t, { env: ENV, script: answering((a) => ({ cutAfter: [`[${a}]`] })) });
    const { message, chunks } = await ask(url, "Que sait-on du pont ?", { model, modalities: ["text"] });
    assert.equal(visible(message), "");
    assert.equal(parts(message, "data-citation").length, 0);
    assert.ok(chunks.some((c) => c.type === "error") && !chunks.some((c) => c.type === "text-start"));
  });

  // The same rules on text the way models write it: emphasis around a sentence, and numbered lists.
  const markdown = (a, b) => ({
    bold: `Le pont a ouvert le 3 mars [${a}]. **Les travaux ont coûté 40 millions.** Les riverains ont salué l’ouverture [${b}].`,
    italic: `Le pont a ouvert le 3 mars [${a}]. _Les travaux ont coûté 40 millions._ Les riverains ont salué l’ouverture [${b}].`,
    quoted: `Le pont a ouvert le 3 mars [${a}]. « Les travaux ont coûté 40 millions. » Les riverains ont salué l’ouverture [${b}].`,
    list: `1. Le pont a ouvert le 3 mars [${a}]\n2. Les travaux ont coûté 40 millions\n3. Les riverains ont salué l’ouverture [${b}]`,
    // An item that opens with an uncited sentence and ends with a cited one stays an item.
    item: `1. Le pont a ouvert le 3 mars [${a}]\n2. **Les travaux ont coûté 40 millions.** Les riverains ont salué l’ouverture [${b}]`,
  });
  const ITEMS = "1. Le pont a ouvert le 3 mars [1]\n2. Les riverains ont salué l’ouverture [2]";

  test(`${name}: an uncited sentence in bold, italic or quotes is dropped like any other, complete or interrupted`, async (t) => {
    for (const shape of ["bold", "italic", "quoted"]) {
      const complete = await startAgent(t, { env: ENV, script: answering((a, b) => say(markdown(a, b)[shape])) });
      const done = await ask(complete.url, "Que sait-on du pont ?", { model, modalities: ["text"] });
      assert.equal(visible(done.message), `${GROUNDED}.`, shape);
      assert.ok(!done.raw.includes("40 millions"), `${shape}: complete`);
      assert.deepEqual(parts(done.message, "data-citation").map((p) => p.data.handle).sort(), markersOf(visible(done.message)), shape);
      assert.equal(parts(done.message, "data-caveat").find((p) => p.data.kind === "unsupported_removed").data.count, 1, shape);

      // Cut right after the later marker (held back), and after more text.
      for (const [where, rest] of [["right after the later marker", []], ["after more text", [" **Puis ça a coûté 40 millions.**"]]]) {
        const interrupted = await startAgent(t, { env: ENV, script: answering((a, b) => ({ cutAfter: [markdown(a, b)[shape].slice(0, -1), ...rest] })) });
        const cut = await ask(interrupted.url, "Que sait-on du pont ?", { model, modalities: ["text"] });
        assert.equal(visible(cut.message), GROUNDED, `${shape}: ${where}`);
        assert.ok(!cut.raw.includes("40 millions"), `${shape}: ${where}`);
        assert.deepEqual(parts(cut.message, "data-citation").map((p) => p.data.handle).sort(), [1, 2], `${shape}: ${where}`);
        const at = (type) => cut.chunks.findIndex((c) => c.type === type);
        assert.ok(at("text-end") < at("data-citation") && at("data-citation") < at("error"), `${shape}: ${where}`);
        assert.equal(parts(cut.message, "data-caveat").find((p) => p.data.kind === "unsupported_removed").data.count, 1 + rest.length, `${shape}: ${where}`);
      }
    }
  });

  test(`${name}: an item that loses its first sentence keeps its number and its line, complete or interrupted`, async (t) => {
    const complete = await startAgent(t, { env: ENV, script: answering((a, b) => say(markdown(a, b).item)) });
    const done = await ask(complete.url, "Que sait-on du pont ?", { model, modalities: ["text"] });
    assert.equal(visible(done.message), ITEMS);
    assert.ok(!done.raw.includes("40 millions"));
    assert.deepEqual(parts(done.message, "data-citation").map((p) => p.data.handle).sort(), [1, 2]);
    assert.equal(parts(done.message, "data-caveat").find((p) => p.data.kind === "unsupported_removed").data.count, 1);
    // Cut right after the later marker (held back), and after more text (the next item, uncited).
    for (const [where, rest] of [["right after the later marker", []], ["after more text", ["\n3. **Merci de votre attention.**"]]]) {
      const interrupted = await startAgent(t, { env: ENV, script: answering((a, b) => ({ cutAfter: [markdown(a, b).item, ...rest] })) });
      const cut = await ask(interrupted.url, "Que sait-on du pont ?", { model, modalities: ["text"] });
      assert.equal(visible(cut.message), ITEMS, where);
      assert.ok(!cut.raw.includes("40 millions") && !cut.raw.includes("Merci"), where);
      assert.deepEqual(parts(cut.message, "data-citation").map((p) => p.data.handle).sort(), [1, 2], where);
      const at = (type) => cut.chunks.findIndex((c) => c.type === type);
      assert.ok(at("text-end") < at("data-citation") && at("data-citation") < at("error"), where);
      assert.equal(parts(cut.message, "data-caveat").find((p) => p.data.kind === "unsupported_removed").data.count, 1 + rest.length, where);
    }
  });

  test(`${name}: a numbered list of markers alone backs nothing, and a list with content keeps its numbers`, async (t) => {
    // Complete: the fixed refusal, no citation, and no claim was removed so no count.
    for (const reply of ["1. [1]\n2. [2]", "1) [1]\n2) [2]", "- [1]\n- [2]"]) {
      const { url } = await startAgent(t, { env: ENV, script: answering((a, b) => say(reply.replace("[1]", `[${a}]`).replace("[2]", `[${b}]`))) });
      const { message } = await ask(url, "Que sait-on du pont ?", { model, modalities: ["text"] });
      assert.equal(visible(message), ABSTENTION_TEXT, JSON.stringify(reply));
      assert.equal(parts(message, "data-citation").length, 0, JSON.stringify(reply));
      assert.deepEqual(caveats(message), ["abstention"], JSON.stringify(reply));
    }
    // Interrupted, in the item's marker, after it, or after the first item: nothing was published, only the failure.
    for (const cut of ["1. [1]\n2. [2", "1. [1]\n2. [2]", "1. [1]\n2."]) {
      const { url } = await startAgent(t, { env: ENV, script: answering((a, b) => ({ cutAfter: [cut.replace("[1]", `[${a}]`).replace("[2", `[${b}`)] })) });
      const { message, chunks } = await ask(url, "Que sait-on du pont ?", { model, modalities: ["text"] });
      assert.equal(visible(message), "", JSON.stringify(cut));
      assert.equal(parts(message, "data-citation").length, 0, JSON.stringify(cut));
      assert.ok(chunks.some((c) => c.type === "error") && !chunks.some((c) => c.type === "text-start"), JSON.stringify(cut));
    }
    // Real content in a numbered list: the cited items stay numbered, the uncited one goes and is counted.
    const { url } = await startAgent(t, { env: ENV, script: answering((a, b) => say(markdown(a, b).list)) });
    const done = await ask(url, "Que sait-on du pont ?", { model, modalities: ["text"] });
    assert.equal(visible(done.message), "1. Le pont a ouvert le 3 mars [1]\n3. Les riverains ont salué l’ouverture [2]");
    assert.ok(!done.raw.includes("40 millions"));
    assert.deepEqual(parts(done.message, "data-citation").map((p) => p.data.handle).sort(), [1, 2]);
    assert.equal(parts(done.message, "data-caveat").find((p) => p.data.kind === "unsupported_removed").data.count, 1);
    // Interrupted with content in the list: both cited items, their citations, then the failure; the uncited item never.
    for (const [where, rest] of [["right after the later marker", []], ["after another item", ["\n4. Merci de votre attention"]]]) {
      const interrupted = await startAgent(t, { env: ENV, script: answering((a, b) => ({ cutAfter: [markdown(a, b).list, ...rest] })) });
      const cut = await ask(interrupted.url, "Que sait-on du pont ?", { model, modalities: ["text"] });
      assert.equal(visible(cut.message), "1. Le pont a ouvert le 3 mars [1]\n3. Les riverains ont salué l’ouverture [2]", where);
      assert.ok(!cut.raw.includes("40 millions") && !cut.raw.includes("Merci"), where);
      assert.deepEqual(parts(cut.message, "data-citation").map((p) => p.data.handle).sort(), [1, 2], where);
      const at = (type) => cut.chunks.findIndex((c) => c.type === type);
      assert.ok(at("text-end") < at("data-citation") && at("data-citation") < at("error"), where);
      assert.equal(parts(cut.message, "data-caveat").find((p) => p.data.kind === "unsupported_removed").data.count, 1 + rest.length, where);
    }
  });

  test(`${name}: an answer none of whose claims is backed is the fixed refusal, never the claim`, async (t) => {
    for (const reply of ["Le pont a ouvert en juillet [9].", "Le pont a ouvert en juillet."]) {
      const { url } = await startAgent(t, { env: ENV, script: answering(() => say(reply)) });
      const { message, raw } = await ask(url, "Quand le pont a-t-il ouvert ?", { model, modalities: ["text"] });
      assert.equal(visible(message), ABSTENTION_TEXT, reply);
      assert.ok(!raw.includes("juillet"));
      assert.equal(parts(message, "data-citation").length, 0);
      assert.deepEqual(caveats(message), ["abstention", "unsupported_removed"]);
    }
  });

  test(`${name}: a provider failure after a verified claim leaves text and citations that agree, then reports the failure`, async (t) => {
    // Cut right after the marker (the claim is still held back) and after more text (the claim has been settled).
    for (const [where, rest] of [["right after the marker", []], ["after more text", [" puis il a coûté très cher"]]]) {
      const { url, logs } = await startAgent(t, {
        env: ENV,
        script: answering((a) => ({ cutAfter: [`Le pont a ouvert le 3 mars [${a}]`, ...rest] })),
      });
      const { message, chunks, raw } = await ask(url, "Quand le pont a-t-il ouvert ?", { model, modalities: ["text"] });
      assert.equal(visible(message), "Le pont a ouvert le 3 mars [1]", where);
      assert.ok(!raw.includes("coûté"), where);
      assert.deepEqual(parts(message, "data-citation").map((p) => p.data.handle), [1], where);
      const at = (type) => chunks.findIndex((c) => c.type === type);
      // The text closes, its citation follows, and only then does the failure come.
      assert.ok(at("text-end") < at("data-citation") && at("data-citation") < at("error"), `${where}: ${chunks.map((c) => c.type).join()}`);
      assert.equal(chunks.find((c) => c.type === "error").errorText, "L’agent n’a pas pu terminer la recherche. Réessayez dans un instant.");
      assert.equal(logs[0].outcome, "error");
    }
  });

  test(`${name}: a marker that only a removed tag carried does not count, so no citation is published for it`, async (t) => {
    const { url } = await startAgent(t, {
      env: ENV,
      script: answering((a) => say(`<span title="[${a}]">Le pont a ouvert le 3 mars</span>.`)),
    });
    const { message, raw } = await ask(url, "Quand le pont a-t-il ouvert ?", { model, modalities: ["text"] });
    assert.equal(visible(message), ABSTENTION_TEXT);
    assert.ok(!raw.includes("<span") && !raw.includes("Le pont a ouvert le 3 mars"));
    assert.equal(parts(message, "data-citation").length, 0);
  });

  test(`${name}: no reasoning, encrypted reasoning, key or provider text reaches a browser or a log`, async (t) => {
    const { url, logs } = await startAgent(t, { env: ENV, script: research });
    const { chunks, raw } = await ask(url, "Quand le pont a-t-il ouvert ?", { model });
    const everything = raw + JSON.stringify(logs);
    for (const secret of [REASONING_CANARY, ENCRYPTED_REASONING, STUB_MODEL_KEY, STUB_KEY, "rs_stub", "resp_stub", "call_0_0"])
      assert.ok(!everything.includes(secret), `leaked ${secret}`);
    for (const chunk of chunks) assert.match(chunk.type, /^(start|finish|message-metadata|text-start|text-delta|text-end|source-document|data-(phase|step|citation|caveat))$/u);
  });

  test(`${name}: a client that leaves aborts the provider call behind it`, async (t) => {
    let arrived;
    const reached = new Promise((resolve) => (arrived = resolve));
    const { url, modelRequests, logs } = await startAgent(t, {
      env: ENV,
      script: () => ({ ...callTool("search", { query: "pont" }), hold: reached.then(() => new Promise(() => {})) }),
    });
    const leave = new AbortController();
    const asked = ask(url, "Quoi ?", { model, signal: leave.signal }).catch(() => undefined);
    const deadline = AbortSignal.timeout(5000);
    while (!modelRequests.length) {
      if (deadline.aborted) assert.fail("the provider was never called");
      await delay(5);
    }
    arrived();
    leave.abort();
    await asked;
    await modelRequests[0].closed;
    while (!logs.length) {
      if (deadline.aborted) assert.fail("no log line");
      await delay(5);
    }
    assert.equal(logs[0].outcome, "aborted");
    assert.equal(modelRequests.length, 1);
  });
}

test("a deployment that cannot call tools on Chat Completions fails as the live one did, and nothing of the refusal leaks", async (t) => {
  // This is the failure routing exists to avoid: model-b configured as chat, refused with tools.
  const echo = "PROVIDER-ECHO-CANARY-3318";
  const errors = t.mock.method(console, "error", () => undefined);
  const { url, logs } = await startAgent(t, {
    script: ({ body }) => (body.tools?.length ? { fail: { status: 400, message: `tools are not supported: ${echo}` } } : say("Rien.")),
  });
  const { message, raw } = await ask(url, "Quoi ?", { model: "model-b" }).catch((error) => ({ message: undefined, raw: String(error) }));
  assert.ok(!raw.includes(echo));
  assert.ok(!(message ? JSON.stringify(message) : "").includes(echo));
  assert.equal(logs.length, 1);
  assert.deepEqual([logs[0].outcome, logs[0].error_status], ["error", 400]);
  assert.ok(!JSON.stringify(logs).includes(echo));
  assert.ok(!JSON.stringify(errors.mock.calls.map((c) => c.arguments.map(String))).includes(echo), "the provider's text is not printed to the server console");
  const sse = await (await fetch(url, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ model: "model-b", messages: [{ role: "user", parts: [{ type: "text", text: "Quoi ?" }] }] }) })).text();
  assert.match(sse, /"type":"error","errorText":"L’agent n’a pas pu terminer la recherche\. Réessayez dans un instant\."/u);
  assert.ok(!sse.includes(echo));
});

test("the session shows the allowlist only: which API a deployment uses is not published", async (t) => {
  const { agent, url } = await startAgent(t, { env: ENV });
  assert.deepEqual(agent.sessionFields(), { agent_enabled: true, agent_models: ["model-a", "model-b"], agent_default_model: "model-a" });
  assert.ok(!JSON.stringify(agent.sessionFields()).includes("responses"));
  const refused = await post(url, { model: "model-c", messages: [{ role: "user", parts: [{ type: "text", text: "Bonjour" }] }] });
  assert.equal(refused.status, 400);
});
