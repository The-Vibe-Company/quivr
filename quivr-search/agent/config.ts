// Agent configuration, read once from the environment. A missing or invalid
// setting disables the agent (`agent_enabled: false`, 503 on the stream); it never
// stops the demo from starting. No real endpoint is hardcoded anywhere.
import type { AgentSessionFields } from "./contract.ts";

export interface AgentConfig {
  enabled: boolean;
  /** Why the agent is off, naming settings only, never values. */
  reason?: string;
  /** Base URL of an OpenAI-compatible endpoint, e.g. `https://<resource>.services.ai.azure.com/openai/v1`. */
  endpoint: string;
  apiKey: string;
  models: string[];
  defaultModel: string;
  mcpUrl: string;
  mcpKey: string;
  /** Per instance technical guard on simultaneous turns, not a usage limit of any user. */
  maxConcurrent: number;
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
    mcpUrl: clean(env.QUIVR_MCP_URL) || (core ? `${core}/mcp` : ""),
    mcpKey: clean(env.QUIVR_MCP_READ_API_KEY) || clean(env.QUIVR_API_KEY),
    maxConcurrent: Math.max(1, Number.parseInt(clean(env.DEMO_AGENT_MAX_CONCURRENCY), 10) || 16),
  };
  if (clean(env.DEMO_AGENT_ENABLED) !== "true") return { ...config, reason: "DEMO_AGENT_ENABLED is not true" };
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

/** The fields `GET /demo/session` adds; always present. */
export function sessionFields(config: AgentConfig): AgentSessionFields {
  return config.enabled
    ? { agent_enabled: true, agent_models: [...config.models], agent_default_model: config.defaultModel }
    : { agent_enabled: false, agent_models: [], agent_default_model: "" };
}
