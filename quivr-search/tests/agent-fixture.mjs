// Shared setup for the research agent's tests: the stub engine (MCP) and the stub
// model are real HTTP servers, the agent route is the real one, and what each side
// received is recorded so a test can assert on it. Nothing here scores a model.
import http from "node:http";
import { DefaultChatTransport, readUIMessageStream } from "ai";
import { predicatesOf } from "../explore.mjs";
import { createResearchAgent } from "../agent/index.ts";
import { createStubMcp, lookupStub, STUB_KEY } from "../agent/stub/mcp.mjs";
import { createStubModel, defaultScript, ENCRYPTED_REASONING, REASONING_CANARY, STUB_MODEL_KEY } from "../agent/stub/model.mjs";

export { ENCRYPTED_REASONING, REASONING_CANARY, STUB_KEY, STUB_MODEL_KEY };

/** The text of the document the stub engine serves as `rec_bridge`'s current Version. */
export const BRIDGE_TEXT =
  "Chronique des travaux.\n\nLe pont à haubans a ouvert le 3 mars 2025 🌉 après deux ans de chantier.\n\nLes riverains ont salué l’ouverture.";

const listen = (server) =>
  new Promise((resolve) => server.listen(0, "127.0.0.1", () => resolve(server.address().port)));

/** One reply of the stub model that calls a tool. */
export const callTool = (name, args) => ({ reasoning: REASONING_CANARY, toolCalls: [{ name, args }] });
/** One reply of the stub model that writes text. */
export const say = (text) => ({ reasoning: REASONING_CANARY, text });

const flat = (content) => (typeof content === "string" ? content : (content ?? []).map((p) => p.text ?? "").join(""));

/** The model's view: everything the hosted model was sent in a request, as one string. */
export const seenBy = (request) =>
  JSON.stringify(request.messages ?? []) + JSON.stringify(request.input ?? []) + (request.system ?? "") + (request.instructions ?? "");

/** The handle the evidence ledger gave the passage that starts with `snippet`, read from what the model received. */
export function handleOf(request, snippet) {
  const text = request.messages.map((m) => flat(m.content)).join("\n");
  const escaped = snippet.replace(/[.*+?^${}()|[\]\\]/gu, "\\$&");
  const match = new RegExp(`\\[(\\d+)\\] [^\\n]*\\n<quivr_evidence[^>]*>${escaped}`, "u").exec(text);
  if (!match) throw new Error(`no evidence starting with ${JSON.stringify(snippet)} in the model's request`);
  return Number(match[1]);
}

/**
 * The arguments of `read_record` for the passage that starts with `snippet`, copied from what the
 * model was sent: the research tools' output is all it knows about a document, so a read that needs
 * more than that cannot be made by a model, whatever a test script writes.
 */
export function readOf(request, snippet) {
  const text = request.messages.map((m) => flat(m.content)).join("\n");
  const escaped = snippet.replace(/[.*+?^${}()|[\]\\]/gu, "\\$&");
  const match = new RegExp(`\\[\\d+\\] [^\\n]*lecture : (\\{[^\\n]*\\})\\n<quivr_evidence[^>]*>${escaped}`, "u").exec(text);
  if (!match) throw new Error(`the model was never shown how to read the passage starting with ${JSON.stringify(snippet)}`);
  return JSON.parse(match[1]);
}

/**
 * Starts the stubs and the agent.
 * @param {import("node:test").TestContext} t
 * @param {{ script?: Function, env?: Record<string,string>, lookup?: Function, mcp?: object, keepAliveMs?: number, readable?: string[], seed?: Function, images?: Function }} [options]
 */
export async function startAgent(t, options = {}) {
  const mcpCalls = [];
  const modelRequests = [];
  const logs = [];
  const mcp = createStubMcp({ ...options.mcp, onCall: (call) => (mcpCalls.push(call), options.mcp?.onCall?.(call)) });
  const model = createStubModel({
    script: options.script ?? defaultScript,
    onRequest: (request) => modelRequests.push(request),
  });
  const [mcpPort, modelPort] = [await listen(mcp), await listen(model)];
  const agent = createResearchAgent({
    env: {
      DEMO_AGENT_ENABLED: "true",
      AZURE_FOUNDRY_ENDPOINT: `http://127.0.0.1:${modelPort}/openai/v1`,
      AZURE_FOUNDRY_KEY: STUB_MODEL_KEY,
      AZURE_FOUNDRY_MODEL: "model-a",
      AZURE_FOUNDRY_MODELS: "model-a,model-b",
      QUIVR_MCP_URL: `http://127.0.0.1:${mcpPort}/mcp`,
      QUIVR_MCP_READ_API_KEY: STUB_KEY,
      // Scripts here count the model's own calls; the initial search of the question is owned by agent-initial-search.test.mjs.
      DEMO_AGENT_INITIAL_SEARCH: "false",
      ...options.env,
    },
    lookup: options.lookup ?? (async (items) => lookupStub(items)),
    log: (entry) => logs.push(entry),
    ...(options.seed ? { seed: options.seed } : {}),
    ...(options.images ? { images: options.images } : {}),
    ...(options.keepAliveMs ? { keepAliveMs: options.keepAliveMs } : {}),
  });
  const ctx = { readable: options.readable ?? ["crp_a", "crp_b"], // The production predicate parser: a fake would accept shapes the real one refuses, and the reverse.
    predicatesOf };
  const web = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    await agent.stream(req, res, JSON.parse(Buffer.concat(chunks).toString("utf8")), ctx);
  });
  const port = await listen(web);
  t.after(() => {
    for (const server of [web, mcp, model]) {
      server.closeAllConnections();
      server.close();
    }
  });
  return { agent, url: `http://127.0.0.1:${port}/demo/agent/stream`, mcpCalls, modelRequests, logs, mcpServer: mcp };
}

const userMessage = (text) => ({ id: `u${Math.random()}`, role: "user", parts: [{ type: "text", text }] });

/**
 * Asks one question the way a browser does: DefaultChatTransport, then the SDK's own
 * message folding. Returns the folded message, the chunks, and the raw SSE text.
 */
export async function ask(url, text, { model, mode, corpora, predicates, modalities, history = [], signal } = {}) {
  let raw = Promise.resolve("");
  const transport = new DefaultChatTransport({
    api: url,
    body: { ...(model ? { model } : {}), ...(mode ? { mode } : {}), ...(corpora ? { corpora } : {}), ...(predicates ? { predicates } : {}), ...(modalities ? { modalities } : {}) },
    fetch: async (input, init) => {
      const response = await fetch(input, init);
      raw = response.clone().text();
      raw.catch(() => undefined); // rejects when the client aborts; only a caller that awaits it needs the error
      return response;
    },
  });
  const stream = await transport.sendMessages({
    chatId: "chat-1",
    messages: [...history, userMessage(text)],
    trigger: "submit-message",
    abortSignal: signal,
  });
  const chunks = [];
  const [forRead, forChunks] = stream.tee();
  const reading = (async () => {
    for await (const chunk of forChunks) chunks.push(chunk);
  })();
  // A client that leaves rejects both readers; the caller sees the first, this one must not be unhandled.
  reading.catch(() => undefined);
  let message;
  for await (const m of readUIMessageStream({ stream: forRead })) message = m;
  await reading;
  return { message, chunks, raw: await raw };
}

/** A plain POST for the answers that are not a stream. */
export async function post(url, body) {
  const response = await fetch(url, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify(body) });
  return { status: response.status, body: await response.json().catch(() => undefined) };
}

export const parts = (message, type) => message.parts.filter((p) => p.type === type);
