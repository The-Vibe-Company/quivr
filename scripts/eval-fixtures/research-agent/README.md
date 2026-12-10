# Documentary research evaluation

Run the cold bootstrap on Linux x86-64 with Docker Compose, Go 1.27.4, Node 22,
Python 3, Git, and free Docker storage. The bootstrap owns an isolated Compose
project and runs the engine, normalizers, and demo on loopback.

From an authorized clone containing this evaluator revision, prepare the other
two pinned checkouts. Keep the runner at the exact head being evaluated.

```sh
git fetch origin main refs/pull/4755/head
root="$(mktemp -d "${TMPDIR:-/tmp}/quivr-research.XXXXXX")"
runner="$(git rev-parse --show-toplevel)"
git worktree add --detach "$root/engine" 584f8e8545c81e0897a6616f1003e7674068d186
git worktree add --detach "$root/harness" 5dd89c7a9e804021ff1e57013004b432dd523126
boot="$runner/scripts/eval-fixtures/research-agent/cold.py"
python3 "$boot" "$root/engine" "$root/harness" "$runner" dev "$root/dev" --prepare-only
python3 "$boot" "$root/engine" "$root/harness" "$runner" heldout "$root/heldout" --prepare-only
```

Preflight verifies the checkout pins, frozen inputs, exported refusal and all
three model routes without provider credentials or Docker. For a full run, set
these variables privately and select each deployment explicitly.

| Setting | Value |
| --- | --- |
| `AZURE_FOUNDRY_ENDPOINT` | Real HTTPS Foundry base ending in `/openai/v1` |
| `AZURE_FOUNDRY_KEY` | Foundry API key valid for the selected deployment |
| `AZURE_FOUNDRY_MODEL` | `gpt-6.2-sol`, `DeepSeek-V4.1-Flash-1017`, or `mistral-large-4-latest` |
| `EVAL_EMBEDDING_URL` | HTTPS OpenAI-compatible base for pinned 768-dimensional EmbeddingGemma 2 |
| `EMBED_API_KEY` | Bearer key for that embeddings endpoint |

The bootstrap uses stateless Responses for GPT and Chat Completions for
DeepSeek and Mistral. It generates its own isolated API keys, demo password,
and transcriber key. Run dev first, then heldout once the real indexed retrieval,
bounded reads, citations, and upstream activity are verified.

```sh
python3 "$boot" "$root/engine" "$root/harness" "$runner" dev "$root/dev-$AZURE_FOUNDRY_MODEL"
# Run after verifying dev on the live stack.
python3 "$boot" "$root/engine" "$root/harness" "$runner" heldout "$root/heldout-$AZURE_FOUNDRY_MODEL"
```

Each invocation uses a separate empty stack. Child environments use an
allowlist and send credentials only to their owning process. Install, build,
stack startup, evaluation and teardown have deadlines. The runner seeds its
split and waits for vector enrichment. The local audio fixture generates WAVs with
authored diarized transcripts for a required `audio/wav` normalizer route.
The research model receives evidence only through the public demo and MCP
paths. Keep `cases.mjs`, `corpus.mjs`, and `audio.mjs` frozen.

To run directly against an independently configured synthetic test stack, set
`QUIVR_EVAL_API_KEY` with corpus, content and blob read/write permissions, plus
`DEMO_PASSWORD` when enabled. Give the demo and its non-delegated MCP read key
access to the split's named dated and undated fixture corpora.

```sh
node scripts/eval-research-agent.mjs --split dev \
  --agent-url http://127.0.0.1:5183 --quivr-url http://127.0.0.1:8080 \
  --out /tmp/research-eval-dev
```

Mechanics gates check required literal wording, authored playback, canonical citations, refusal,
freshness, predicates, injection and usage. The SSE cap is 8 MiB. Lexical hits are diagnostic only.
Set `EVAL_JUDGE_URL` (full chat completions endpoint), `EVAL_JUDGE_MODEL` and `EVAL_JUDGE_KEY`
on a direct invocation to assess the propositions needed from the frozen reference answer.
The cold bootstrap leaves the judge disabled, so factual answers remain unassessed. Exit `2`
means incomplete quality, `1` means a hard failure or assessed contradiction, and `0` means
mechanics passed and all required reference propositions were assessed as supported.

Both reports include the resolved model, scorer digest and assessment coverage. Use the safe
per-turn counters in `report.json` to find successful searches, reads and citations in one turn.
Share only inspected reports and `bootstrap.json`. Keep credentials, private state and raw logs local.
Corroborate Foundry activity with redacted provider evidence before calling an outcome live.

## Dev stage diagnostic (temporary, local, opt-in)

Add `--diagnose` to a dev run (never held-out) to record where the support for an answerable turn
disappears. It appends one line of counts, booleans and enumerated values per dev turn to
`diag.jsonl`, and writes `diag-summary.json`. Share only those two files and `report.json`/`bootstrap.json`
after inspection; keep `diag-table.private.json` (the dev questions) and the logs local. Without the flag nothing
is recorded. See `quivr-search/agent/diag.ts`.

The diagnostic also records, per model search and read call, the argument shape, how many hits the engine returned, how many the agent
kept and why it rejected the rest, and whether a hit covers an anchor; and it asks the engine's search the turn's own question (and a
keyword form of the anchor's words) in each mode, outside the model loop, to report the rank of the anchor's passage. Those extra
read-only searches cost no model calls and spend none of the turn's budget.
