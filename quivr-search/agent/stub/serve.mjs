// Local development without an engine or a hosted model: starts the stub MCP and
// the stub model, and prints the environment to start the demo with.
//
//   node agent/stub/serve.mjs
//   DEMO_AGENT_ENABLED=true … node server.mjs      # the lines this prints
//
// The stub answers from a few neutral documents. It proves the plumbing, not a model.
import { createStubMcp, STUB_KEY } from "./mcp.mjs";
import { createStubModel, STUB_MODEL_KEY } from "./model.mjs";

const listen = (server, port) => new Promise((resolve) => server.listen(port, "127.0.0.1", () => resolve(server.address().port)));
const mcp = await listen(createStubMcp(), Number(process.env.STUB_MCP_PORT) || 5190);
const model = await listen(createStubModel(), Number(process.env.STUB_MODEL_PORT) || 5191);

console.log(`Stub MCP   http://127.0.0.1:${mcp}/mcp   (corpora crp_a, crp_b)
Stub model http://127.0.0.1:${model}/openai/v1

Start the demo against them:

DEMO_AGENT_ENABLED=true \\
AZURE_FOUNDRY_ENDPOINT=http://127.0.0.1:${model}/openai/v1 \\
AZURE_FOUNDRY_KEY=${STUB_MODEL_KEY} \\
AZURE_FOUNDRY_MODELS=model-a,model-b \\
QUIVR_MCP_URL=http://127.0.0.1:${mcp}/mcp \\
QUIVR_MCP_READ_API_KEY=${STUB_KEY} \\
npm run build:agent && node server.mjs
`);
