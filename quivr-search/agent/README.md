# Research agent

A documentary research agent for the demo server. It reads Quivr through the MCP read tools (`search`, `facets`, `read_record`) and answers with citations the reader can open at the exact passage. The server exposes it as `POST /demo/agent/stream`, a [UIMessageStream](https://ai-sdk.dev/docs/ai-sdk-ui/stream-protocol) of server-sent events that `@ai-sdk/react` `useChat` consumes with `DefaultChatTransport`.

It is off unless configured. With it off, `GET /demo/session` reports `agent_enabled: false` and the stream answers 503.

## Configuration

| Variable | Meaning |
| --- | --- |
| `DEMO_AGENT_ENABLED` | `true` turns the agent on. Anything else, or a missing setting below, leaves it off; the server logs which setting is missing, never its value |
| `AZURE_FOUNDRY_ENDPOINT` | Base URL of an OpenAI-compatible endpoint (`https`, or `http` on loopback for a stub), for example `https://<resource>.services.ai.azure.com/openai/v1`. The agent calls its `/chat/completions` or `/responses`, per deployment (`AZURE_FOUNDRY_MODEL_APIS`) |
| `AZURE_FOUNDRY_KEY` | The endpoint's key, sent as the `api-key` header. Server-only |
| `AZURE_FOUNDRY_MODEL` | Default model id. Listed in `agent_models` even when `AZURE_FOUNDRY_MODELS` omits it |
| `AZURE_FOUNDRY_MODELS` | Comma-separated model ids a request may choose. A request naming any other model gets 400 |
| `AZURE_FOUNDRY_MODEL_APIS` | Comma-separated `<model id>=chat\|responses` pairs naming the API each listed deployment is called through; a deployment not named uses `chat`. Name `responses` for a deployment whose Chat Completions refuses tools (it answers 400): it is then called stateless, with `store: false` and its reasoning handed back encrypted. A pair that names an unlisted model or an unknown API turns the agent off, with the reason in the log. Example: `gpt-deployment=responses` |
| `QUIVR_MCP_URL` | The MCP endpoint; defaults to `QUIVR_API_URL` plus `/mcp` |
| `QUIVR_MCP_READ_API_KEY` | A read-only key for the MCP endpoint; falls back to `QUIVR_API_KEY` |
| `DEMO_AGENT_MAX_CONCURRENCY` | Turns one instance runs at once (default 16); beyond it a request gets 429. A technical guard, not a limit for any user |
| `DEMO_AGENT_INITIAL_SEARCH` | `false` stops a turn from first searching the user's question as written, over the whole scope and with only the request's own restrictions, and looks each quoted span up as a document title, each lookup one more of the mode's searches (at least one is left to the model) (default on, one of the mode's searches; a follow-up question is never searched this way). Off, the model alone writes every query: use it to compare the two on the same questions |
| `DEMO_DRAIN_MS` | On `SIGTERM`, how long turns in flight may finish before they are ended (default 25000) |

## Request and stream

The wire contract is [`contract.ts`](contract.ts) and a complete turn is [`sample-turn.ts`](sample-turn.ts). In short:

- `GET /demo/session` adds `agent_enabled`, `agent_models` and `agent_default_model`.
- The body is what `DefaultChatTransport` posts, plus `model`, `mode` (`fast` or `deep`), `corpora`, `predicates` and `modalities` (`text` and/or `audio`: it narrows and never widens, and another value is a 400). Only the `text` parts of `user` and `assistant` messages are read.
- The stream carries `text`, `data-phase`, `data-step`, `data-citation`, `data-caveat` and `source-document` parts, and the turn's `usage` counters in message metadata.

## What it guarantees

- **A citation is verified before it can be cited, and a claim is kept only with one.** A handle, quote and `[start, end)` code point offsets come from what the engine returned, never from the model. Before the answer is written, one `POST /v0/records/lookup` checks the Records (not withdrawn, current Version) and each passage is re-read from the canonical Part, and the model is offered only what passed. A marker backs the one claim (sentence or list item) it ends: an uncited sentence is dropped rather than shown under the next one's marker, a claim whose marker names nothing verified goes with it, a marker with no claim backs nothing, and an `unsupported_removed` caveat counts the claims removed. Claims are read on what a reader sees, with one scan of the Markdown syntax (list numbers and bullets, headings, quote marks, emphasis, code ticks, link addresses) shared by the sentence boundaries and the test for content: a sentence in `**bold**`, `_italic_` or « guillemets » ends where it ends, and `1. [1]` is a marker with no claim, not a claim made of its number. A split inside emphasis never leaves a stray `**`. The block structure is kept apart from which sentences survive: an item that loses its uncited first sentence and keeps a cited one is still that item, with its number or bullet, on its own line. A marker carried only by removed Markdown or HTML does not count, the citations are those of the published text (also when the provider fails mid-answer), and with nothing cited the answer is the fixed refusal. This is provenance, not entailment: nothing checks that a claim follows from the passage it cites, which an evaluation must judge.
- **Scope is the server's.** The corpora are the request's selection intersected with those the demo may read; a corpus outside it is refused before any engine call. The model is told which corpora it has (their handles are in its instructions) and a call that omits `corpus_ids` searches all of them, the normal case; it may narrow, and the schema of `search` and `facets` takes only the handles of the scope (an `enum`, for a scope of one corpus too). The enum guides the model; the fence is the server's check, which still refuses any other handle, answers with the valid ones, and counts it: a refused call spends none of the search or facet budget, so after two the tools are taken away and the turn goes on to its answer. A corpus the agent's read key cannot reach is left out and reported in an `excluded_corpora` caveat instead of failing the search. The request's `predicates` apply to every search and the model can only narrow them. Every search is fenced to text and audio.
- **One refusal.** When nothing verified answers, the text is `ABSTENTION_TEXT` from [`contract.ts`](contract.ts) with an `abstention` caveat and no citation: the server's own sentence, whatever the model, the question's language or the wording the question asks for. A provider safety filter that refuses the request (an HTTP 400 naming `content_filter`, JSON or not) is its own outcome, not an error: `FILTERED_TEXT` with a `provider_filtered` caveat and finish reason `content-filter`, never retried, rerouted to another model, rephrased or echoed.
- **Audio is timed from its transcript.** `start_ms` and `end_ms` of an audio citation come from the transcript's timed segments over exactly `[start, end)`, for a search hit and a read alike; when they cannot be derived and checked against the text they are absent.
- **Nothing private leaves.** No model reasoning and no tool arguments or results are written to a browser, a log or any store: the stream passes a chunk allowlist, failures read as one fixed sentence, and a log line holds counts only, plus on a failure its class, HTTP status, where it happened and a fixed category of the provider's `code` and `param` (a known symbolic value, else `other`: the provider's own value is never logged), never a message; a filter refusal logs outcome `filtered`, the fixed code `content_filter` and the allowlisted markers present in its body.
- **Photos stay on the server.** Nothing from photos or their captions is sent to the model, in a first turn or a follow-up (a follow-up is rebuilt from text only), and no image is cited. A `media_withheld` caveat says how many results were left out.
- **Documents are data.** Evidence is framed in nonce-tagged delimiters; text that imitates the frame is defanged, and Markdown images and HTML in the answer are removed. A passage a tool returns also names, outside the delimiters, the `read_record` arguments that read around it: the model never sees a document otherwise, so it copies them and invents no id.

## Develop and test

`npm run agent:stub` starts a stub MCP server and a stub model and prints the environment to start the demo with. The stubs prove the plumbing, not a model: a run against them is never a measure of answer quality. `npm run build:agent` bundles the agent into `dist-server/agent.mjs`, which `server.mjs` loads; `npm run build` does it too, and the web image copies the bundle so the runtime keeps no `node_modules`.

Tests: `quivr-search/tests/agent-units.test.mjs` (pure rules), `quivr-search/tests/agent.test.mjs` (the route against both stubs), `quivr-search/tests/agent-server.test.mjs` (the real server and bundle) and `quivr-search/tests/agent-contract.test.mjs` (the SDK client reads the sample).
