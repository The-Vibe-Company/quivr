// The research agent's entry point, bundled to `dist-server/agent.mjs` for the
// demo server. The browser imports only `contract.ts`, as types.
export { createResearchAgent } from "./route.ts";
export type { AgentOptions, AgentRoute } from "./route.ts";
export type * from "./contract.ts";
