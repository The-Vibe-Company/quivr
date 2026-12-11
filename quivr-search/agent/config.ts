// Agent configuration, read once from the environment. A missing or invalid
// setting disables the agent (`agent_enabled: false`, 503 on the stream); it never
// stops the demo from starting. No real endpoint is hardcoded anywhere.
import type { AgentSessionFields } from "./contract.ts";

export const MODEL_APIS = ["chat", "responses"] as const;
export type ModelApi = (typeof MODEL_APIS)[number];

export interface AgentConfig {
  enabled: boolean;
  /** Why the agent is off, naming settings only, never values. */
  reason?: string;
  /** Base URL of an OpenAI-compatible endpoint, e.g. `https://<resource>.services.ai.azure.com/openai/v1`. */
  endpoint: string;
  apiKey: string;
  models: string[];
  defaultModel: string;
  /**
   * The API each deployment is called through. A deployment absent here uses Chat
   * Completions; a deployment that cannot call tools there (it answers 400) is listed as
   * `responses` and is called through the stateless Responses API (`store: false`).
   */
  apis: Record<string, ModelApi>;
  mcpUrl: string;
  mcpKey: string;
  /** Per instance technical guard on simultaneous turns, not a usage limit of any user. */
  maxConcurrent: number;
  /**
   * Whether a turn first searches the user's question as written (on by default). Off, the model alone decides what
   * is searched: the setting exists to compare the two on the same questions, and to go back.
   */
  initialSearch: boolean;
  /**
   * Whether the answer may carry a verified visual view, a json-render spec from the catalog (src/lib/viewCatalog.ts),
   * beside its text (on by default). Off, the model is not told of the catalog and the answer is text only.
   */
  views: boolean;
}

type Env = Record<string, string | undefined>;

const clean = (v: string | undefined): string => (v ?? "").trim();
const isLoopback = (host: string): boolean => host === "localhost" || host === "127.0.0.1" || host === "[::1]";

export function readAgentConfig(env: Env): AgentConfig {
  const models = [...new Set(clean(env.AZURE_FOUNDRY_MODELS).split(",").map((m) => m.trim()).filter(Boolean))];
  const configured = clean(env.AZURE_FOUNDRY_MODEL);
  const defaultModel = configured || models[0] || "";
  // The default is always selectable.
  if (defaultModel && !models.includes(defaultModel)) models.unshift(defaultModel);
  const core = clean(env.QUIVR_API_URL).replace(/\/$/u, "");
  const config: AgentConfig = {
    enabled: false,
    endpoint: clean(env.AZURE_FOUNDRY_ENDPOINT).replace(/\/$/u, ""),
    apiKey: clean(env.AZURE_FOUNDRY_KEY),
    models,
    defaultModel,
    apis: {},
    mcpUrl: clean(env.QUIVR_MCP_URL) || (core ? `${core}/mcp` : ""),
    mcpKey: clean(env.QUIVR_MCP_READ_API_KEY) || clean(env.QUIVR_API_KEY),
    maxConcurrent: Math.max(1, Number.parseInt(clean(env.DEMO_AGENT_MAX_CONCURRENCY), 10) || 16),
    initialSearch: clean(env.DEMO_AGENT_INITIAL_SEARCH).toLowerCase() !== "false",
    views: clean(env.DEMO_AGENT_VIEWS).toLowerCase() !== "false",
  };
  // `id=api` pairs, e.g. `model-a=responses,model-b=chat`. Only selectable models are read.
  const apis: Record<string, ModelApi> = {};
  const unknown: string[] = [];
  for (const entry of clean(env.AZURE_FOUNDRY_MODEL_APIS).split(",").map((e) => e.trim()).filter(Boolean)) {
    const at = entry.lastIndexOf("=");
    const id = entry.slice(0, at).trim();
    const api = entry.slice(at + 1).trim();
    if (at < 1 || !(MODEL_APIS as readonly string[]).includes(api)) unknown.push(entry);
    else if (models.includes(id)) apis[id] = api as ModelApi;
    else unknown.push(entry);
  }
  config.apis = apis;
  if (clean(env.DEMO_AGENT_ENABLED) !== "true") return { ...config, reason: "DEMO_AGENT_ENABLED is not true" };
  if (unknown.length)
    return { ...config, reason: `AZURE_FOUNDRY_MODEL_APIS has an entry that is not "<listed model>=chat|responses" (${unknown.length})` };
  const missing = [
    ["AZURE_FOUNDRY_ENDPOINT", config.endpoint],
    ["AZURE_FOUNDRY_KEY", config.apiKey],
    ["AZURE_FOUNDRY_MODEL or AZURE_FOUNDRY_MODELS", config.defaultModel],
    ["QUIVR_API_URL or QUIVR_MCP_URL", config.mcpUrl],
    ["QUIVR_MCP_READ_API_KEY or QUIVR_API_KEY", config.mcpKey],
  ]
    .filter(([, value]) => !value)
    .map(([name]) => name);
  if (missing.length) return { ...config, reason: `missing ${missing.join(", ")}` };
  try {
    const url = new URL(config.endpoint);
    if (url.protocol !== "https:" && !(url.protocol === "http:" && isLoopback(url.hostname)))
      return { ...config, reason: "AZURE_FOUNDRY_ENDPOINT must be an https URL" };
    new URL(config.mcpUrl);
  } catch {
    return { ...config, reason: "AZURE_FOUNDRY_ENDPOINT or the MCP URL is not a URL" };
  }
  return { ...config, enabled: true };
}

/** The API a deployment is called through. */
export const apiOf = (config: AgentConfig, model: string): ModelApi => config.apis[model] ?? "chat";

/** The fields `GET /demo/session` adds; always present. */
export function sessionFields(config: AgentConfig): AgentSessionFields {
  return config.enabled
    ? { agent_enabled: true, agent_models: [...config.models], agent_default_model: config.defaultModel }
    : { agent_enabled: false, agent_models: [], agent_default_model: "" };
}
