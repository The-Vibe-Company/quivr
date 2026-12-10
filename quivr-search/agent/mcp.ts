// The agent's only way to the engine: Quivr's MCP read tools over Streamable HTTP
// (`POST /mcp`, stateless, one bearer key per request). Only four read tools are ever
// called, whatever the key could reach, and nothing here logs arguments or results.
import { createMCPClient } from "@ai-sdk/mcp";
import { asArray, asObject, asString, type Json } from "./util.ts";

export const MCP_TOOLS = ["list_corpora", "search", "facets", "read_record"] as const;
export type McpToolName = (typeof MCP_TOOLS)[number];

/** A tool call the engine refused or failed; `message` is for the model, never for a browser. */
export class McpToolError extends Error {
  readonly tool: string;
  constructor(tool: string) {
    super(`the ${tool} call was refused or failed`);
    this.tool = tool;
  }
}

export interface McpGateway {
  call(name: McpToolName, args: Json, signal: AbortSignal): Promise<Json>;
  close(): Promise<void>;
}

export interface McpOptions {
  url: string;
  key: string;
  correlationId: string;
  /** Per call deadline, ms. */
  timeoutMs?: number;
  /** The turn's signal: a browser that leaves, or a drain, cancels the handshake and the discovery too. */
  signal?: AbortSignal;
  /** Deadline of the handshake and tool discovery together, ms. */
  setupTimeoutMs?: number;
}

type ToolLike = { execute?: (args: Json, options: { toolCallId: string; messages: []; abortSignal?: AbortSignal }) => Promise<unknown> };

/** Parses a `CallToolResult` into the JSON the engine's tool returned. */
export function parseToolResult(name: string, result: unknown): Json {
  const r = asObject(result);
  if (!r || r.isError === true) throw new McpToolError(name);
  const structured = asObject(r.structuredContent);
  if (structured) return structured;
  for (const block of asArray(r.content)) {
    const text = asString(asObject(block)?.text);
    if (text === undefined) continue;
    try {
      const parsed = asObject(JSON.parse(text));
      if (parsed) return parsed;
    } catch {
      // Not JSON: fall through to the failure below.
    }
  }
  throw new McpToolError(name);
}

export async function connectMcp(options: McpOptions): Promise<McpGateway> {
  // One bound for the whole setup: the turn's own signal, and a deadline for an engine that never answers.
  const setup = AbortSignal.any([...(options.signal ? [options.signal] : []), AbortSignal.timeout(options.setupTimeoutMs ?? 10_000)]);
  const client = await createMCPClient({
    transport: {
      type: "http",
      url: options.url,
      headers: { Authorization: `Bearer ${options.key}`, "X-Correlation-Id": options.correlationId },
    },
    initializationOptions: { signal: setup },
  });
  let tools: Record<string, ToolLike>;
  try {
    // `tools()` takes no signal; the same discovery in two steps does.
    const definitions = await client.listTools({ options: { signal: setup } });
    tools = client.toolsFromDefinitions(definitions) as unknown as Record<string, ToolLike>;
  } catch (error) {
    await client.close().catch(() => undefined);
    throw error;
  }
  const timeoutMs = options.timeoutMs ?? 20_000;
  return {
    async call(name, args, signal) {
      const tool = tools[name];
      if (!MCP_TOOLS.includes(name) || !tool?.execute) throw new McpToolError(name);
      const abortSignal = AbortSignal.any([signal, AbortSignal.timeout(timeoutMs)]);
      let result: unknown;
      try {
        result = await tool.execute(args, { toolCallId: options.correlationId, messages: [], abortSignal });
      } catch (error) {
        if (signal.aborted) throw error;
        throw new McpToolError(name);
      }
      return parseToolResult(name, result);
    },
    close: () => client.close().catch(() => undefined),
  };
}
