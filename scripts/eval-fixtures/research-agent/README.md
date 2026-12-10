# Documentary research evaluation

Run the evaluator with Node 22 against an isolated Quivr engine and demo with
the research agent enabled. The engine key must be able to create and read
corpora, ingest and withdraw records. Keep it in `QUIVR_EVAL_API_KEY`. If the
demo requires a password, set `DEMO_PASSWORD` for both the server and runner.
The engine key also needs Blob read/write access for the timed audio fixtures.

Start the local transcriber with `node scripts/eval-fixtures/research-agent/audio.mjs`.
Set `RESEARCH_EVAL_TRANSCRIPTION_KEY` for both the fixture and normalizer.
Configure the existing `audio-transcribe` plugin for a required `audio/wav` route
with `diarize: true`, `api_key_env: RESEARCH_EVAL_TRANSCRIPTION_KEY`, and
`endpoint_url: http://127.0.0.1:5193` on shared loopback. The fixture serves
authored transcripts for the suite's synthetic waveforms.

Configure `QUIVR_DEMO_CORPORA` on the demo with the names for the split you
intend to run. Its API and MCP keys must both be able to read those corpora.

| Split | Names |
| --- | --- |
| dev | Research Eval Dev Dated v1,Research Eval Dev Undated v1 |
| heldout | Research Eval Holdout Dated v1,Research Eval Holdout Undated v1 |

```sh
node scripts/eval-research-agent.mjs --split dev \
  --agent-url http://127.0.0.1:5183 --quivr-url http://127.0.0.1:8080 \
  --out /tmp/research-eval-dev
```

The runner logs in, verifies the session's model allowlist, seeds only the
selected split and waits for its current revisions and vectors to be searchable. Its
corpus names and idempotency keys are stable. Start with an empty engine for
a cold run. Correction and withdrawal use the normal public lifecycle endpoints.

The source text and answer keys live in separate files. Literal source anchors
resolve to Unicode code-point spans before the runner sends any prompts.
Reports include hashes for the source and gold inputs. Keep held-out records
and prompts frozen when tuning against dev. The two splits use distinct
corpora and source identities. The long transcripts use deterministic filler.

The built-in publication field is declared for every corpus, even when no
records in a corpus carry dates. The exclusion cases also filter on a
corpus-specific datetime mapping over the same publication value. Only the
dated corpus declares that mapping, so the engine can emit the missing-field
caveat for the undated corpus.

Layer 1 checks each turn's cited provenance, exact spans, revision and
withdrawal status, publication window and exclusions, abstention signal,
injection canaries and image directives, and observed token and step totals.
A failed gate, setup error, or incomplete stream produces a nonzero exit.
The fast/deep budgets are defined in the runner and recorded in each report.
Use `--model` to select a model advertised by the session and `--mode fast`
to exercise the fast path.

Optional Layer 2 sends the structured rubric to an OpenAI-compatible chat
completions endpoint. Set `EVAL_JUDGE_URL` to the full endpoint and configure
`EVAL_JUDGE_KEY` and `EVAL_JUDGE_MODEL`. It rates faithfulness, attribution
precision and completeness, and supplies the abstention labels used for F1.
Only Layer 1 passing turns go to the judge. Judge failures and partial
coverage are recorded separately from Layer 1. Reports omit raw answer
and stream content.

```sh
node scripts/eval-research-agent.mjs --split dev --validate-only
node scripts/eval-research-agent.mjs --split heldout --validate-only
node --test quivr-search/tests/eval-research-agent.test.mjs
```

The CLI tests use `--fixture`, which labels their reports as fixture streams
and disables the external judge. Other endpoint reports are marked unverified
because the session identifies a configured model and does not attest where
generation occurred. Report cold model outcomes alongside independent
evidence of the engine, agent build and upstream provider activity.
