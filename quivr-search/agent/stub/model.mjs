// A stand-in for a hosted model's OpenAI-compatible `POST …/chat/completions` and
// `POST …/responses` (both streaming; the Responses one stateless). It answers from a script, so the research agent can be developed
// and tested without a model or credentials. A run against this stub proves the
// plumbing; it says nothing about how a real model behaves.
import http from "node:http";

export const STUB_MODEL_KEY = "stub-model-key";
/** Private reasoning the stub emits on every turn; it must never reach a browser. */
export const REASONING_CANARY = "PRIVATE-REASONING-CANARY-5521";
/** What a stateless Responses reply carries for the provider's own reasoning; it must never reach a browser. */
export const ENCRYPTED_REASONING = "ENCRYPTED-REASONING-BLOB-9917";

const textOf = (content) =>
  typeof content === "string" ? content : Array.isArray(content) ? content.map((p) => p?.text ?? "").join("") : "";


/** The text of a Responses `input` content: a string, or `input_text` / `output_text` parts. */
const inputText = (content) => (typeof content === "string" ? content : (content ?? []).map((p) => p?.text ?? "").join(""));

/**
 * Gives a Responses request the chat-style `messages` view the scripts read: the
 * instructions as the system message, text items as their role, tool outputs as `tool`.
 * `input` stays as sent, so a test can also assert on the stateless items themselves.
 */
function normalizeResponses(body) {
  const messages = [];
  if (body.instructions) messages.push({ role: "system", content: body.instructions });
  for (const item of body.input ?? []) {
    if (item.type === "function_call_output") messages.push({ role: "tool", tool_call_id: item.call_id, content: item.output });
    else if (item.type === "function_call") messages.push({ role: "assistant", content: "", tool_calls: [{ id: item.call_id, function: { name: item.name, arguments: item.arguments } }] });
    else if (item.type === "reasoning") continue;
    else if (item.role) messages.push({ role: item.role === "developer" ? "system" : item.role, content: inputText(item.content) });
  }
  body.messages = messages;
}

/** Writes one reply as the Responses API's server-sent events. */
function respond(res, body, reply, usage, turn) {
  const send = (type, event) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...event })}\n\n`);
  let index = 0;
  send("response.created", { response: { id: "resp_stub", object: "response", created_at: 1_700_000_000, status: "in_progress", model: body.model } });
  if (reply.reasoning) {
    const item = { type: "reasoning", id: "rs_stub", summary: [] };
    send("response.output_item.added", { output_index: index, item: { ...item, encrypted_content: null } });
    send("response.reasoning_summary_part.added", { item_id: item.id, summary_index: 0, part: { type: "summary_text", text: "" } });
    send("response.reasoning_summary_text.delta", { item_id: item.id, summary_index: 0, delta: reply.reasoning });
    send("response.reasoning_summary_part.done", { item_id: item.id, summary_index: 0 });
    send("response.output_item.done", { output_index: index++, item: { ...item, summary: [{ type: "summary_text", text: reply.reasoning }], encrypted_content: ENCRYPTED_REASONING } });
  }
  if (reply.text) {
    const item = { type: "message", id: "msg_stub", role: "assistant", status: "in_progress", content: [] };
    send("response.output_item.added", { output_index: index, item });
    for (const word of reply.text.split(/(?<=\s)/u)) if (word) send("response.output_text.delta", { item_id: item.id, output_index: index, content_index: 0, delta: word });
    send("response.output_item.done", { output_index: index++, item: { ...item, status: "completed", content: [{ type: "output_text", text: reply.text, annotations: [] }] } });
  }
  (reply.toolCalls ?? []).forEach((call, n) => {
    const item = { type: "function_call", id: `fc_stub_${n}`, call_id: `call_${turn}_${n}`, name: call.name, status: "in_progress" };
    const args = JSON.stringify(call.args);
    send("response.output_item.added", { output_index: index, item: { ...item, arguments: "" } });
    send("response.function_call_arguments.delta", { item_id: item.id, output_index: index, delta: args });
    send("response.function_call_arguments.done", { item_id: item.id, output_index: index, arguments: args });
    send("response.output_item.done", { output_index: index++, item: { ...item, status: "completed", arguments: args } });
  });
  send("response.completed", {
    response: {
      id: "resp_stub", object: "response", status: "completed", model: body.model, incomplete_details: null,
      ...(usage ? { usage: { input_tokens: usage.prompt_tokens, output_tokens: usage.completion_tokens, total_tokens: usage.total_tokens, input_tokens_details: { cached_tokens: 0 }, output_tokens_details: { reasoning_tokens: 0 } } } : {}),
    },
  });
  res.end();
}

/**
 * The default policy: research with one `search`, then stop; synthesize from the
 * first handle of the evidence packet, or abstain when there is none.
 * @param {{ body: any, step: number }} call
 */
export function defaultScript({ body }) {
  const messages = body.messages ?? [];
  const lastUser = [...messages].reverse().find((m) => m.role === "user");
  if (body.tools?.length) {
    const searched = messages.some((m) => m.role === "tool");
    if (!searched) {
      return { reasoning: REASONING_CANARY, toolCalls: [{ name: "search", args: { query: textOf(lastUser?.content).slice(0, 200) } }] };
    }
    return { reasoning: REASONING_CANARY, text: "Recherche terminée." };
  }
  // Synthesis: no tools offered. The evidence packet lists `[n] title` lines.
  const packet = messages.map((m) => textOf(m.content)).join("\n");
  const handle = /^\[(\d+)\] /mu.exec(packet)?.[1];
  return {
    reasoning: REASONING_CANARY,
    text: handle ? `D’après les sources, le pont a ouvert le 3 mars 2025 [${handle}].` : "Je n’ai pas trouvé de source qui réponde à la question.",
  };
}

/**
 * @param {{ key?: string, script?: typeof defaultScript, onRequest?: (request: { body: any, headers: http.IncomingHttpHeaders, url: string, closed: Promise<void> }) => void }} [options]
 * A script may return `{ reasoning?, text?, toolCalls?, usage?, hold?, fail? }` (`fail: { status, message, code?, param? }` refuses the request; `fail: { status, raw, contentType? }` refuses it with a body that is not JSON); `usage: null` omits usage,
 * and `hold` is a promise the reply waits for (a test uses it to keep a call open).
 */
export function createStubModel(options = {}) {
  const key = options.key ?? STUB_MODEL_KEY;
  const script = options.script ?? defaultScript;
  let step = 0;
  return http.createServer(async (req, res) => {
    const responses = req.url?.endsWith("/responses");
    if (req.method !== "POST" || !(responses || req.url?.endsWith("/chat/completions"))) { res.writeHead(404).end(); return; }
    if (req.headers["api-key"] !== key) {
      res.writeHead(401, { "Content-Type": "application/json" }).end(JSON.stringify({ error: { message: "bad key" } }));
      return;
    }
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
    if (responses) normalizeResponses(body);
    const closed = new Promise((resolve) => res.on("close", resolve));
    options.onRequest?.({ body, headers: req.headers, url: req.url, closed });
    const turn = step++;
    const reply = (await script({ body, step: turn })) ?? {};
    if (reply.hold) await reply.hold;
    if (reply.cutAfter) {
      // The connection drops after some text, as a provider failing mid-answer does.
      res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
      if (responses) {
        const send = (type, event) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...event })}\n\n`);
        send("response.created", { response: { id: "resp_stub", object: "response", created_at: 1_700_000_000, status: "in_progress", model: body.model } });
        send("response.output_item.added", { output_index: 0, item: { type: "message", id: "msg_stub", role: "assistant", status: "in_progress", content: [] } });
        for (const delta of reply.cutAfter) send("response.output_text.delta", { item_id: "msg_stub", output_index: 0, content_index: 0, delta });
      } else {
        const send = (delta) => res.write(`data: ${JSON.stringify({ id: "chatcmpl-stub", object: "chat.completion.chunk", model: body.model, choices: [{ index: 0, delta, finish_reason: null }] })}\n\n`);
        send({ role: "assistant", content: "" });
        for (const delta of reply.cutAfter) send({ content: delta });
      }
      setTimeout(() => res.destroy(), 20);
      return;
    }
    if (reply.fail?.raw !== undefined) {
      // A refusal whose body is not JSON, as a gateway or a safety filter writes it: `raw` is sent as is.
      res.writeHead(reply.fail.status, { "Content-Type": reply.fail.contentType ?? "text/plain; charset=utf-8" }).end(reply.fail.raw);
      return;
    }
    if (reply.fail) {
      // A provider that refuses the request, as a deployment that cannot call tools on this API does.
      res.writeHead(reply.fail.status, { "Content-Type": "application/json" }).end(JSON.stringify({ error: { message: reply.fail.message, code: "code" in reply.fail ? reply.fail.code : "stub_refusal", ...("param" in reply.fail ? { param: reply.fail.param } : {}) } }));
      return;
    }
    if (res.destroyed) return;
    const usage = reply.usage === null ? undefined : (reply.usage ?? { prompt_tokens: 100, completion_tokens: 20, total_tokens: 120 });
    if (responses) {
      res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
      return respond(res, body, reply, usage, turn);
    }
    if (body.stream !== true) {
      // The non-streaming chat shape.
      res.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify({
        id: "chatcmpl-stub", object: "chat.completion", model: body.model,
        choices: [{
          index: 0, finish_reason: reply.toolCalls?.length ? "tool_calls" : "stop",
          message: {
            role: "assistant", content: reply.text ?? "",
            ...(reply.reasoning ? { reasoning_content: reply.reasoning } : {}),
            ...(reply.toolCalls?.length ? { tool_calls: reply.toolCalls.map((call, index) => ({ id: `call_${turn}_${index}`, type: "function", function: { name: call.name, arguments: JSON.stringify(call.args) } })) } : {}),
          },
        }],
        ...(usage ? { usage } : {}),
      }));
      return;
    }
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    const send = (delta, finish = null) =>
      res.write(`data: ${JSON.stringify({ id: "chatcmpl-stub", object: "chat.completion.chunk", model: body.model, choices: [{ index: 0, delta, finish_reason: finish }] })}\n\n`);
    send({ role: "assistant", content: "" });
    if (reply.reasoning) send({ reasoning_content: reply.reasoning });
    for (const word of (reply.text ?? "").split(/(?<=\s)/u)) if (word) send({ content: word });
    (reply.toolCalls ?? []).forEach((call, index) =>
      send({ tool_calls: [{ index, id: `call_${turn}_${index}`, type: "function", function: { name: call.name, arguments: JSON.stringify(call.args) } }] }),
    );
    send({}, reply.toolCalls?.length ? "tool_calls" : "stop");
    if (usage) {
      res.write(`data: ${JSON.stringify({ id: "chatcmpl-stub", object: "chat.completion.chunk", model: body.model, choices: [], usage })}\n\n`);
    }
    res.write("data: [DONE]\n\n");
    res.end();
  });
}
