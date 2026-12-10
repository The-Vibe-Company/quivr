// A provider that refuses a request must leave a log that says what kind of refusal it was, where in the turn,
// and whether the request carried tools: the status alone cannot tell a rejected shape from a filtered prompt.
// Nothing the provider wrote as prose, and nothing of the request, is ever logged.
import assert from "node:assert/strict";
import test from "node:test";
import { defaultScript } from "../agent/stub/model.mjs";
import { ask, callTool, say, startAgent } from "./agent-fixture.mjs";

const ECHO = "ECHOED-PRIVATE-QUESTION-8841";
const hasTool = (body) => (body.messages ?? []).some((m) => m.role === "tool");

async function refused(t, script) {
  const agent = await startAgent(t, { script });
  await ask(agent.url, "Quand le pont a-t-il ouvert ?", { mode: "fast" }).catch(() => undefined);
  assert.equal(agent.logs.length, 1);
  return agent.logs[0];
}

test("a provider refusal is logged with its code and parameter, never its message", async (t) => {
  const log = await refused(t, () => ({ fail: { status: 400, message: `bad input: ${ECHO}`, code: "invalid_request_error", param: "messages.2.content" } }));
  assert.deepEqual([log.outcome, log.error_status, log.error_code, log.error_param], ["error", 400, "invalid_request_error", "messages.2.content"]);
  assert.ok(!JSON.stringify(log).includes(ECHO));
});

test("a code or parameter that is not a plain identifier is not logged", async (t) => {
  const log = await refused(t, () => ({ fail: { status: 400, message: "x", code: `question: ${ECHO}`, param: "a\nb" } }));
  assert.equal(log.error_status, 400);
  assert.equal(log.error_code, undefined);
  assert.equal(log.error_param, undefined);
  assert.ok(!JSON.stringify(log).includes(ECHO));
});

test("a refusal with no code or parameter still logs its status, and no empty fields", async (t) => {
  const log = await refused(t, () => ({ fail: { status: 400, message: "x", code: null, param: null } }));
  assert.equal(log.error_status, 400);
  assert.ok(!("error_code" in log) && !("error_param" in log));
});

test("a refusal at the first research step says it, and that tools were offered", async (t) => {
  const log = await refused(t, () => ({ fail: { status: 400, message: "x" } }));
  assert.deepEqual([log.error_stage, log.error_step, log.error_tools], ["research", 0, true]);
});

test("a refusal of the last research step says it, and that no tools were offered", async (t) => {
  const log = await refused(t, ({ body }) =>
    body.tools?.length ? callTool("search", { query: "pont ouverture" }) : hasTool(body) ? { fail: { status: 400, message: "x" } } : say("Fin."),
  );
  assert.deepEqual([log.error_stage, log.error_step, log.error_tools], ["research", 4, false]);
});

test("a refusal of the synthesis names that stage, not a research step", async (t) => {
  const log = await refused(t, (call) => (call.body.tools?.length ? defaultScript(call) : { fail: { status: 400, message: "x" } }));
  assert.equal(log.error_stage, "synthesis");
  assert.ok(!("error_step" in log) && !("error_tools" in log));
});

test("a turn that succeeds carries none of these fields", async (t) => {
  const agent = await startAgent(t, {});
  await ask(agent.url, "Quand le pont a-t-il ouvert ?", { mode: "fast" });
  assert.equal(agent.logs[0].outcome, "ok");
  assert.deepEqual(Object.keys(agent.logs[0]).filter((k) => k.startsWith("error_")), []);
});
