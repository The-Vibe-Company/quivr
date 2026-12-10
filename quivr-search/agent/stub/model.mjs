// A stand-in for a hosted model's OpenAI-compatible `POST …/chat/completions`
// (streaming). It answers from a script, so the research agent can be developed
// and tested without a model or credentials. A run against this stub proves the
// plumbing; it says nothing about how a real model behaves.
import http from "node:http";

export const STUB_MODEL_KEY = "stub-model-key";
/** Private reasoning the stub emits on every turn; it must never reach a browser. */
export const REASONING_CANARY = "PRIVATE-REASONING-CANARY-5521";

const textOf = (content) =>
  typeof content === "string" ? content : Array.isArray(content) ? content.map((p) => p?.text ?? "").join("") : "";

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
 * @param {{ key?: string, script?: typeof defaultScript, onRequest?: (request: { body: any, headers: http.IncomingHttpHeaders, closed: Promise<void> }) => void }} [options]
 * A script may return `{ reasoning?, text?, toolCalls?, usage?, hold? }`; `usage: null` omits usage,
 * and `hold` is a promise the reply waits for (a test uses it to keep a call open).
 */
export function createStubModel(options = {}) {
  const key = options.key ?? STUB_MODEL_KEY;
  const script = options.script ?? defaultScript;
  let step = 0;
  return http.createServer(async (req, res) => {
    if (req.method !== "POST" || !req.url?.endsWith("/chat/completions")) { res.writeHead(404).end(); return; }
    if (req.headers["api-key"] !== key) {
      res.writeHead(401, { "Content-Type": "application/json" }).end(JSON.stringify({ error: { message: "bad key" } }));
      return;
    }
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
    const closed = new Promise((resolve) => res.on("close", resolve));
    options.onRequest?.({ body, headers: req.headers, closed });
    const reply = (await script({ body, step: step++ })) ?? {};
    if (reply.hold) await reply.hold;
    if (res.destroyed) return;
    const usage = reply.usage === null ? undefined : (reply.usage ?? { prompt_tokens: 100, completion_tokens: 20, total_tokens: 120 });
    if (body.stream !== true) {
      // The non-streaming shape, which the research loop uses.
      res.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify({
        id: "chatcmpl-stub", object: "chat.completion", model: body.model,
        choices: [{
          index: 0, finish_reason: reply.toolCalls?.length ? "tool_calls" : "stop",
          message: {
            role: "assistant", content: reply.text ?? "",
            ...(reply.reasoning ? { reasoning_content: reply.reasoning } : {}),
            ...(reply.toolCalls?.length ? { tool_calls: reply.toolCalls.map((call, index) => ({ id: `call_${index}`, type: "function", function: { name: call.name, arguments: JSON.stringify(call.args) } })) } : {}),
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
      send({ tool_calls: [{ index, id: `call_${index}`, type: "function", function: { name: call.name, arguments: JSON.stringify(call.args) } }] }),
    );
    send({}, reply.toolCalls?.length ? "tool_calls" : "stop");
    if (usage) {
      res.write(`data: ${JSON.stringify({ id: "chatcmpl-stub", object: "chat.completion.chunk", model: body.model, choices: [], usage })}\n\n`);
    }
    res.write("data: [DONE]\n\n");
    res.end();
  });
}
