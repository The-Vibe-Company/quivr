// A provider that refuses a request must leave a log that says what kind of refusal it was, where in the turn,
// and whether the request carried tools: the status alone cannot tell a rejected shape from a filtered prompt.
// Nothing the provider wrote as prose, and nothing of the request, is ever logged.
import assert from "node:assert/strict";
import test from "node:test";
import { codeCategory, KNOWN_CODES, KNOWN_FIELDS, paramCategory } from "../agent/error-fields.ts";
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

test("a provider refusal is logged by category: a known code, and the request field its parameter names", async (t) => {
  const log = await refused(t, () => ({ fail: { status: 400, message: `bad input: ${ECHO}`, code: "invalid_request_error", param: "messages.2.content" } }));
  assert.deepEqual([log.outcome, log.error_status, log.error_code, log.error_param], ["error", 400, "invalid_request_error", "messages"]);
  assert.ok(!JSON.stringify(log).includes(ECHO));
});

test("no value the agent does not know reaches a log, however harmless it looks: it is the category `other`", async (t) => {
  // Identifier-shaped, token-shaped, one-word and near-miss values: a provider can put anything in these two fields.
  const canaries = ["acme_private_tenant_4471", "sk_live_abcDEF1234567890", "Dupont", "Invalid_Request_Error", "invalid_request_error ", "content-filter", "messages"];
  for (const value of canaries) {
    const log = await refused(t, () => ({ fail: { status: 400, message: "x", code: value === "messages" ? "messages" : value, param: value } }));
    const wanted = value === "messages" ? ["other", "messages"] : ["other", "other"];
    assert.deepEqual([log.error_code, log.error_param], wanted, JSON.stringify(value));
    if (value !== "messages") assert.ok(!JSON.stringify(log).includes(value.trim()), `${value} reached the log`);
  }
});

test("a numeric code or a structured value is the category `other`, never its value", async (t) => {
  const log = await refused(t, () => ({ fail: { status: 400, message: "x", code: 4471, param: { id: ECHO } } }));
  assert.deepEqual([log.error_code, log.error_param], ["other", "other"]);
  assert.ok(!JSON.stringify(log).includes(ECHO) && !JSON.stringify(log).includes("4471"));
});

test("every known code and field passes as itself, and a parameter is reduced to its field", () => {
  for (const code of KNOWN_CODES) assert.equal(codeCategory({ data: { error: { code } } }), code);
  for (const field of KNOWN_FIELDS) {
    assert.equal(paramCategory({ data: { error: { param: field } } }), field);
    assert.equal(paramCategory({ data: { error: { param: `${field}.12.content[3]` } } }), field, "its path below the field is dropped");
  }
  assert.equal(paramCategory({ data: { error: { param: "messages_private_4471.0" } } }), "other");
  assert.equal(codeCategory({ data: { error: {} } }), undefined);
  assert.equal(codeCategory(undefined), undefined);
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
