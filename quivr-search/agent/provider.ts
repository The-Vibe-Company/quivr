// The model behind one request, built for the API its deployment speaks.
//
// Chat Completions (`/chat/completions`) serves most deployments. A deployment that cannot
// call tools there is listed as `responses` in the configuration and is called through
// the Responses API, stateless: nothing is stored by the provider (`store: false`), no
// response id is chained, and the provider's own reasoning items travel inside the
// request as encrypted content, kept in memory for the next step and never written to a
// browser, a log or a store. Both are called with streaming, the shape that was probed.
import { createOpenAI } from "@ai-sdk/openai";
import { createOpenAICompatible } from "@ai-sdk/openai-compatible";
import type { LanguageModel } from "ai";
import { apiOf, type AgentConfig, type ModelApi } from "./config.ts";

export const MAX_OUTPUT_TOKENS = 4096;

type ProviderOptions = Record<string, Record<string, string | number | boolean | string[]>>;

export interface ModelChoice {
  api: ModelApi;
  model: LanguageModel;
  providerOptions: ProviderOptions;
  /** Call settings that differ by API (the output limit is a body field only on Chat Completions). */
  settings: { maxOutputTokens?: number };
  /** Whether the provider's reasoning must go back with the next step (Responses, stateless). */
  keepReasoning: boolean;
}

export function modelFor(config: AgentConfig, id: string, fetchImpl?: typeof fetch): ModelChoice {
  const api = apiOf(config, id);
  if (api === "responses") {
    // Azure authenticates with the `api-key` header; the provider's bearer header is replaced.
    const keyed: typeof fetch = async (input, init) => {
      const headers = new Headers(init?.headers);
      headers.delete("authorization");
      headers.set("api-key", config.apiKey);
      return (fetchImpl ?? fetch)(input, { ...init, headers });
    };
    const provider = createOpenAI({ baseURL: config.endpoint, apiKey: "replaced-by-api-key-header", fetch: keyed });
    return {
      api,
      model: provider.responses(id),
      providerOptions: { openai: { store: false, include: ["reasoning.encrypted_content"] } },
      settings: { maxOutputTokens: MAX_OUTPUT_TOKENS },
      keepReasoning: true,
    };
  }
  const provider = createOpenAICompatible({
    name: "azure-foundry",
    baseURL: config.endpoint,
    headers: { "api-key": config.apiKey },
    includeUsage: true,
    ...(fetchImpl ? { fetch: fetchImpl } : {}),
  });
  return {
    api,
    model: provider.chatModel(id),
    // Reasoning models spend tokens before text, and reject `max_tokens`.
    providerOptions: { "azure-foundry": { max_completion_tokens: MAX_OUTPUT_TOKENS } },
    settings: {},
    keepReasoning: false,
  };
}
