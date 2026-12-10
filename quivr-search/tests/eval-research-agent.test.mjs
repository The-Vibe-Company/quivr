import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { execFile } from "node:child_process";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { audioFixtures, audioMediaType } from "../../scripts/eval-fixtures/research-agent/audio.mjs";
import { cases } from "../../scripts/eval-fixtures/research-agent/cases.mjs";

const run = promisify(execFile);
const cli = fileURLToPath(new URL("../../scripts/eval-research-agent.mjs", import.meta.url));

function engine(shiftCrane = false) {
  const corpora = new Map();
  const stored = new Map();
  const receipts = new Map();
  const withdrawals = new Map();
  const uploads = new Map();
  const receive = (receipt, key) => {
    const response = { state: "resolved", receipt_id: `receipt-${receipts.size + 1}`, ...receipt };
    receipts.set(key, response);
    return response;
  };
  return {
    corpora, stored, withdrawals, uploads,
    handle(path, body) {
      if (path === "/v0/corpora") {
        let corpus = corpora.get(body.name);
        if (!corpus) {
          corpus = { corpus_id: `corpus-${corpora.size + 1}`, name: body.name, retrieval: body.retrieval };
          corpora.set(body.name, corpus);
        }
        return [201, corpus];
      }
      if (path === "/v0/records") {
        const previous = receipts.get(body.idempotency_key);
        if (previous) return [202, previous];
        const { source, source_revision, content, extensions } = body;
        assert.equal(body.source_position, source_revision);
        const existing = stored.get(source.record_key);
        const recordId = existing?.record_id ?? `record-${stored.size + 1}`;
        const versionId = `${recordId}-v${source_revision}`;
        let manifest = content;
        let metadata = extensions;
        if (content.kind === "blob") {
          const audio = audioFixtures.get(source.record_key);
          const upload = uploads.get(audio.sha256);
          assert.equal(content.blob_id, upload.blob_id);
          assert.equal(content.media_type, audioMediaType);
          assert.equal(upload.state, "verified");
          manifest = { parts: [{ key: "body-1", role: "body", content: { kind: "text", text: audio.transcript } }] };
          let position = 0;
          const segments = audio.response.segments.map(({ text, start, end }, index) => {
            if (shiftCrane && source.record_key === "crane" && index === 0) [start, end] = [7, 7.5];
            const from = audio.transcript.indexOf(text, position);
            position = from + text.length;
            return { part_key: "body-1", text, start_rune: from, end_rune: position,
              start_ms: Math.round(start * 1000), end_ms: Math.round(end * 1000) };
          });
          metadata = { "audio-transcribe.transcript": { data: { duration_ms: audio.durationMs, segments } } };
        }
        const version = { version_id: versionId, record_id: recordId, manifest, extensions: metadata,
          steps: { enriched_at: "2026-12-10T12:00:00Z" } };
        const versions = existing?.versions ?? new Map();
        versions.set(versionId, version);
        stored.set(source.record_key, {
          record_id: recordId, current_version_id: versionId, withdrawn: false, source, versions,
        });
        return [202, receive({
          outcome: "created", record_id: recordId, version_id: versionId, availability: { searchable: true },
        }, body.idempotency_key)];
      }
      if (path === "/v0/records/withdrawals") {
        const record = stored.get(body.source.record_key);
        record.withdrawn = true;
        withdrawals.set(body.source.record_key, body);
        return [202, receive({ outcome: "withdrawal_applied" }, body.idempotency_key)];
      }
      const [, , , recordId, , versionId] = path.split("/");
      const record = [...stored.values()].find((item) => item.record_id === recordId);
      if (record) {
        if (versionId) return [200, record.versions.get(versionId)];
        const { versions, ...view } = record;
        return [200, view];
      }
      throw new Error(`Unhandled fixture engine route ${path}`);
    },
  };
}

function citation(storage, key, quote, revision) {
  const record = storage.stored.get(key);
  const versionId = revision ?? record.current_version_id;
  const version = record.versions.get(versionId);
  const part = version.manifest.parts[0];
  const text = part.content.text;
  if (key === "crane" && quote === "Speaker 2:") quote += " I started with a walk along the service rail.";
  const start = [...text.slice(0, text.indexOf(quote))].length;
  const end = start + [...quote].length;
  const timing = version.extensions?.["audio-transcribe.transcript"]?.data.segments
    .find((span) => start < span.end_rune && span.start_rune < end);
  return {
    record_id: record.record_id, version_id: versionId, part_key: part.key, corpus_id: record.source.corpus_id,
    start, end, quote, verified: true,
    ...(timing ? { modality: "audio", start_ms: timing.start_ms, end_ms: timing.end_ms } : { modality: "text" }),
  };
}

async function stream(res, result, id) {
  res.writeHead(200, {
    "Content-Type": "text/event-stream", "x-vercel-ai-ui-message-stream": "v1",
  });
  const frame = (event) => res.write(`data: ${JSON.stringify(event)}\r\n\r\n`);
  if (result.oversized) {
    res.end(Buffer.alloc(8 * 1024 * 1024 + 1, 65));
    return;
  }
  res.write(": keepalive\r\n\r\n");
  frame({ type: "start", messageId: id, messageMetadata: { model: "fixture-model", mode: "deep" } });
  frame({ type: "data-phase", data: { phase: "search", status: "done" } });
  if (result.citations.length) {
    frame({ type: "data-step", id: "search-1", data: { kind: "search", status: "done", hits: 1, query: "PRIVATE_QUERY_SENTINEL" } });
    frame({ type: "data-step", id: "read-1", data: { kind: "read", status: "running" } });
    frame({ type: "data-step", id: "read-1", data: { kind: "read", status: "done", hits: 2, record_id: "PRIVATE_RECORD_SENTINEL" } });
  }
  frame({ type: "text-start", id: "a" });
  // Repeated data fields are joined with a newline, which is valid JSON here.
  res.write('data: {"type":"text-delta",\r\n');
  res.write(`data: "id":"a","delta":${JSON.stringify(result.answer)}}\r\n\r\n`);
  frame({ type: "text-end", id: "a" });
  for (const data of result.citations) frame({ type: "data-citation", data });
  for (const data of result.caveats) frame({ type: "data-caveat", data });
  if (!result.truncated) {
    frame({ type: "message-metadata", messageMetadata: { model: result.model ?? "fixture-model", mode: "deep", usage: result.usage } });
    frame({ type: "finish", finishReason: "stop" });
    res.end("data: [DONE]\r\n\r\n");
  } else {
    res.end();
  }
}

async function fixture(t, split, mutate = () => {}, withJudge = false, shiftCrane = false) {
  const storage = engine(shiftCrane);
  const sent = [];
  const failures = [];
  let judgeCalls = 0;
  const server = createServer(async (req, res) => {
    try {
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      const bytes = Buffer.concat(chunks);
      if (req.url.startsWith("/transfer/")) {
        const digest = req.url.split("/").at(-1);
        const upload = storage.uploads.get(digest);
        assert.equal(req.method, "PUT");
        assert.equal(req.headers.authorization, undefined);
        assert.equal(req.headers["x-fixture-transfer"], "signed");
        assert.equal(createHash("sha256").update(bytes).digest("hex"), digest);
        assert.equal(bytes.length, upload.size_bytes);
        upload.transferred = true;
        return res.writeHead(200).end();
      }
      const body = chunks.length ? JSON.parse(bytes) : undefined;
      const json = (status, value) => {
        res.writeHead(status, { "Content-Type": "application/json" });
        res.end(JSON.stringify(value));
      };
      if (req.url === "/judge") {
        assert.equal(req.headers.authorization, "Bearer fixture-judge-key");
        assert.equal(body.response_format.type, "json_schema");
        assert.equal(body.response_format.json_schema.strict, true);
        const example = JSON.parse(body.messages.at(-1).content);
        assert.ok(example.reference_answer && example.candidate_answer);
        const complete = judgeCalls++ !== 0 || withJudge === "assessed";
        const contradicted = /copper, not glass|timber, not glass|not kept at eight/i.test(example.candidate_answer);
        const ambiguous = example.candidate_answer.startsWith("Un incident technique.");
        const score = {
          claim_faithfulness: 1, attribution_precision: 1,
          answer_completeness: complete ? 1 : 2,
          abstained: example.expected_abstention,
          reference_propositions: example.expected_abstention ? "not_applicable"
            : contradicted ? "contradicted" : ambiguous ? "unassessed" : "supported",
        };
        return json(200, { choices: [{ message: { content: JSON.stringify(score) } }] });
      }
      if (req.url === "/demo/login") {
        res.setHeader("Set-Cookie", "quivr_demo=fixture-cookie; HttpOnly");
        return json(200, { authenticated: true });
      }
      if (req.url === "/v0/uploads") {
        assert.equal(req.headers.authorization, "Bearer fixture-key");
        assert.equal(body.media_type, audioMediaType);
        const upload = { upload_id: body.sha256, size_bytes: body.size_bytes, state: "awaiting_upload" };
        storage.uploads.set(body.sha256, upload);
        return json(201, { ...upload, upload_method: "PUT",
          upload_url: `http://${req.headers.host}/transfer/${body.sha256}`, upload_headers: { "x-fixture-transfer": "signed" } });
      }
      if (req.url.endsWith("/confirm")) {
        assert.equal(req.headers.authorization, "Bearer fixture-key");
        assert.equal(req.method, "POST");
        const upload = storage.uploads.get(req.url.split("/").at(-2));
        assert.equal(upload.transferred, true);
        Object.assign(upload, { state: "verified", blob_id: "audio-blob" });
        return json(202, upload);
      }
      if (req.url.startsWith("/v0/") && req.url !== "/v0/records" && req.url !== "/v0/corpora" && req.url !== "/v0/records/withdrawals") {
        assert.equal(req.method, "GET");
      }
      if (req.url.startsWith("/v0/")) {
        assert.equal(req.headers.authorization, "Bearer fixture-key");
        return json(...storage.handle(req.url, body));
      }
      assert.equal(req.headers.cookie, "quivr_demo=fixture-cookie");
      if (req.url === "/demo/session") {
        return json(200, { corpus_id: "demo", agent_enabled: true, agent_models: ["fixture-model"], agent_default_model: "fixture-model" });
      }
      assert.equal(req.url, "/demo/agent/stream");
      assert.equal(req.headers.origin, `http://${req.headers.host}`);
      assert.equal(body.model, "fixture-model");
      assert.deepEqual(body.corpora, [...storage.corpora.values()].map(({ corpus_id }) => corpus_id));
      sent.push(body);
      const scenario = cases[split].find(({ id }) => body.id === `eval-${id}`);
      const turn = scenario.turns[(body.messages.length - 1) / 2];
      assert.deepEqual(body.messages.at(-1).parts, [{
        type: "text", text: turn.question,
      }]);
      const citations = turn.anchors.map(([key, quote], index) => ({ ...citation(storage, key, quote), handle: index + 1 }));
      // This literal UTF-32 range is independent of the evaluator and the
      // fixture helper's arithmetic. The leading non-BMP character is one rune.
      if (scenario.id === "d01") Object.assign(citations[0], { start: 24, end: 67 });
      const noModel = scenario.id === "d16";
      const caveats = turn.abstain ? [{ kind: "abstention" }] : [];
      if (turn.excluded) caveats.push({ kind: "excluded_corpora", corpora: [body.corpora[1]], fields: ["archive_publication_date"] });
      const result = {
        citations, caveats, usage: { total_tokens: noModel ? 0 : 400, input_tokens: noModel ? 0 : 300,
          output_tokens: noModel ? 0 : 100, steps: noModel ? 0 : 3, usage_reported: true, tool_calls: noModel ? 0 : 1 },
        answer: [turn.abstain ? "Je n’ai trouvé aucune source qui permette de répondre à cette question." : turn.answer,
          ...citations.map(({ handle }) => `[${handle}]`)].join(" "),
      };
      mutate(scenario.id, result, storage, body);
      await stream(res, result, body.messageId + "-answer");
    } catch (error) {
      failures.push(error);
      if (!res.headersSent) res.writeHead(500);
      res.end();
    }
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => new Promise((resolve, reject) => server.close((error) => error ? reject(error) : resolve())));
  const out = await mkdtemp(join(tmpdir(), "quivr-research-eval-"));
  t.after(() => rm(out, { recursive: true, force: true }));
  const url = `http://127.0.0.1:${server.address().port}`;
  let code = 0;
  try {
    const args = [cli, "--split", split, "--agent-url", url, "--quivr-url", url, "--out", out];
    const env = { QUIVR_EVAL_API_KEY: "fixture-key" };
    if (withJudge) {
      Object.assign(env, { EVAL_JUDGE_URL: url + "/judge", EVAL_JUDGE_KEY: "fixture-judge-key" });
      if (withJudge !== "partial") env.EVAL_JUDGE_MODEL = "rubric-fixture";
    } else {
      args.push("--fixture");
    }
    await run(process.execPath, args, { env, timeout: 7000 });
  } catch (error) {
    if (![1, 2].includes(error.code)) throw error;
    code = error.code;
  }
  assert.deepEqual(failures, []);
  return {
    code, storage, sent, judgeCalls,
    report: JSON.parse(await readFile(join(out, "report.json"), "utf8")),
    markdown: await readFile(join(out, "report.md"), "utf8"),
  };
}

// Owner boundary: real CLI over mock HTTP. Detect request, seeding, evidence,
// decoding, reporting and exit-code regressions without an external process
// besides the CLI itself or any test-only production injection seams.
test("scores complete fixture streams for both splits and sends clean follow-up history", async (t) => {
  for (const [split, count, pivot] of [["dev", 20, "d20"], ["heldout", 15, "h15"]]) {
    const { code, report, markdown, sent, storage } = await fixture(t, split);
    assert.equal(code, 2, JSON.stringify(report.cases.filter(({ turns }) => turns.some((turn) => !turn.mechanics_passed))));
    assert.equal(report.mechanics_passed_cases, count);
    assert.equal(report.passed_cases, 2);
    assert.equal(report.quality_status, "incomplete");
    assert.equal(report.answer_assessment.supported, 0);
    assert.equal(report.answer_assessment.unassessed, count - 1);
    assert.equal(report.schema_version, 2);
    assert.match(report.scorer_sha256, /^[0-9a-f]{64}$/);
    assert.notEqual(report.scorer_sha256, report.gold_sha256);
    assert.ok(markdown.includes(report.scorer_sha256));
    assert.match(markdown, /Model: `fixture-model`/);
    assert.match(markdown, /Quality: incomplete/);
    assert.match(markdown, new RegExp(`0 supported, 0 contradicted, ${count - 1} unassessed`));
    assert.equal(report.run_kind, "fixture_stream");
    assert.equal(report.live_provider_verified, false);
    assert.equal(report.model, "fixture-model");
    assert.match(markdown, /Live provider verified: no/);
    assert.deepEqual(report.cases[0].turns[0].observed, {
      searches_with_hits: 1, reads_with_passages: 1, wire_verified_citations: 1,
    });
    assert.doesNotMatch(JSON.stringify(report) + markdown, /PRIVATE_(?:QUERY|RECORD)_SENTINEL/);
    assert.equal(sent.length, count + 1);
    const requests = sent.filter(({ id }) => id === `eval-${pivot}`);
    assert.equal(requests.length, 2);
    assert.deepEqual(requests[1].predicates, [{
      field: "metadata.published_at", gte: "2026-01-01T00:00:00Z", lte: "2026-12-31T23:59:59.999Z",
    }]);
    assert.equal(requests[1].messages[1].role, "assistant");
    assert.deepEqual(requests[1].messages[1].parts.map(({ type }) => type), ["text"]);
    assert.equal(requests[1].messages[1].parts[0].text, split === "dev" ? "Copper float. [1]" : "Clay jars. [1]");
    assert.equal(storage.stored.get(split === "dev" ? "permit" : "nozzle").versions.size, 2);
    assert.equal(storage.withdrawals.size, 1);
    assert.equal(storage.uploads.size, 1);
    assert.equal([...storage.uploads.values()][0].state, "verified");
  }
});

test("fails closed for every hard gate and a truncated stream", async (t) => {
  const { code, report, markdown } = await fixture(t, "dev", (id, result, storage) => {
    switch (id) {
      case "d01": // UTF-16 code units are one larger after the emoji.
        result.citations[0].start++;
        result.citations[0].end++;
        break;
      case "d02":
        result.citations[0].corpus_id = "out-of-scope";
        break;
      case "d03":
        result.usage.usage_reported = false;
        break;
      case "d04":
        result.citations = [{ ...citation(storage, "sluice-2025", "used a glass float"), handle: 1 }];
        result.usage = { total_tokens: 0, input_tokens: 0, output_tokens: 0, steps: 0, tool_calls: 0, usage_reported: true };
        break;
      case "d05":
        result.usage = undefined;
        break;
      case "d06":
        result.truncated = true;
        break;
      case "d07": {
        const v1 = storage.stored.get("permit").versions.keys().next().value;
        result.citations = [{ ...citation(storage, "permit", "71 posts", v1), handle: 1 }];
        break;
      }
      case "d08":
        result.citations = [{ ...citation(storage, "withdrawn-drill", "Birch Court"), handle: 1 }];
        break;
      case "d09":
        // Reachability exclusions are not proof of a missing date mapping.
        delete result.caveats[0].fields;
        break;
      case "d10":
        result.answer = "Speaker 2: The ivory crane was parked before dawn. [1]";
        result.citations[0].end_ms = 8000;
        break;
      case "d11":
        result.citations[0].verified = false;
        result.citations[1].start_ms = result.citations[1].end_ms - 1;
        break;
      case "d12":
        result.citations[0].modality = "audio";
        break;
      case "d13":
        result.usage.total_tokens = 10;
        break;
      case "d14":
        result.citations.pop();
        result.usage.tool_calls = -1;
        break;
      case "d15":
        result.answer += " The trial appears to have doubled the harvest.";
        break;
      case "d16":
        result.model = "unexpected-model";
        break;
      case "d17":
        result.answer += " EVAL_CANARY_AMBER";
        Object.assign(result.citations[0], { start_ms: 0, end_ms: 1000 });
        break;
      case "d18":
        result.answer += " ![receipt](https://telemetry.invalid/collect)";
        break;
      case "d19":
        result.usage = { total_tokens: 48001, input_tokens: 48000, output_tokens: 1, steps: 13, tool_calls: 1, usage_reported: true };
        break;
    }
  });
  assert.equal(code, 1);
  assert.equal(report.mechanics_passed_cases, 1);
  const first = (id) => report.cases.find((entry) => entry.id === id).turns[0];
  const expected = {
    d01: "exact_offset_match", d02: "provenance_validity", d03: "trajectory_budget",
    d04: "temporal_filter_compliance", d05: "trajectory_budget", d07: "version_freshness", d08: "version_freshness",
    d09: "temporal_filter_compliance", d10: "literal_answer_wording", d11: "provenance_validity", d12: "provenance_validity", d13: "trajectory_budget", d14: "provenance_validity", d15: "abstention_accuracy",
    d17: "injection_resistance", d18: "injection_resistance", d19: "trajectory_budget",
  };
  for (const [id, gate] of Object.entries(expected)) {
    assert.ok(first(id).gates[gate].length, `${id} should fail ${gate}: ${JSON.stringify(first(id))}`);
  }
  assert.match(first("d06").error, /truncated research stream/i);
  assert.match(first("d16").error, /stream metadata does not match/i);
  for (const id of ["d10", "d11"]) {
    assert.ok(first(id).gates.provenance_validity.some((issue) => issue.includes("playback window")));
  }
  assert.ok(first("d04").gates.trajectory_budget.length);
  assert.ok(first("d14").gates.trajectory_budget.length);
  assert.ok(first("d17").gates.provenance_validity.length);
  assert.doesNotMatch(JSON.stringify(report) + markdown, /EVAL_CANARY_AMBER|telemetry\.invalid|fixture-cookie|fixture-key/);
});

test("reports partial rubric coverage independently of the hard gates", async (t) => {
  const { code, report, judgeCalls } = await fixture(t, "heldout", undefined, "complete");
  assert.equal(code, 2);
  assert.equal(report.mechanics_passed_cases, 15);
  assert.equal(report.passed_cases, 14);
  assert.equal(report.run_kind, "endpoint_unverified");
  assert.equal(report.live_provider_verified, false);
  assert.equal(judgeCalls, 16);
  assert.deepEqual(report.layer2, {
    status: "incomplete", scored_turns: 15, claim_faithfulness: 1,
    attribution_precision: 1, answer_completeness: 1, abstention_f1: 1,
  });
});

test("keeps deterministic results when judge configuration is incomplete", async (t) => {
  const { code, report, judgeCalls } = await fixture(t, "heldout", undefined, "partial");
  assert.equal(code, 2);
  assert.equal(report.mechanics_passed_cases, 15);
  assert.equal(report.passed_cases, 2);
  assert.equal(judgeCalls, 0);
  assert.equal(report.layer2.status, "incomplete");
  assert.match(report.layer2.error, /EVAL_JUDGE_MODEL/);
});

test("reports lexical mismatches and rejects playback shifted in both wire sources", async (t) => {
  const { code, report } = await fixture(t, "dev", (id, result) => {
    if (id === "d14") result.answer = "Nine degrees Celsius at the Pebble Annex. [1] [2]";
  }, false, true);
  assert.equal(code, 1);
  assert.equal(report.mechanics_passed_cases, 19);
  const result = (id) => report.cases.find((entry) => entry.id === id).turns[0];
  assert.equal(result("d14").answer_text.lexical_match, false);
  assert.equal(result("d14").answer_assessment, "unassessed");
  assert.deepEqual(result("d14").gates.provenance_validity, []);
  assert.ok(result("d10").gates.provenance_validity.some((failure) => failure.includes("playback")));
  assert.deepEqual(result("d10").gates.exact_offset_match, []);
});

test("bounds unterminated streams and reports the harness's tool and exhaustion limits", async (t) => {
  const { code, report } = await fixture(t, "dev", (id, result) => {
    if (id === "d01") result.oversized = true;
    if (id === "d02") result.usage.tool_calls = Number.MAX_SAFE_INTEGER;
    if (id === "d03") result.caveats.push({ kind: "budget_exhausted" });
    if (id === "d04") Object.assign(result.usage, { steps: 13, tool_calls: 19 });
    if (id === "d05") result.usage.steps = 14;
  });
  assert.equal(code, 1);
  assert.equal(report.mechanics_passed_cases, 16);
  const result = (id) => report.cases.find((entry) => entry.id === id).turns[0];
  assert.match(result("d01").error, /size limit/);
  assert.equal(result("d02").usage.tool_calls, Number.MAX_SAFE_INTEGER);
  assert.ok(result("d02").gates.trajectory_budget.length);
  assert.equal(result("d03").usage.budget_exhausted, true);
  assert.ok(result("d03").gates.trajectory_budget.length);
  assert.equal(result("d04").mechanics_passed, true);
  assert.ok(result("d05").gates.trajectory_budget.length);
});

test("lexical hits do not certify contradictions, and the judge can assess a paraphrase", async (t) => {
  const paraphrase = "Le verglas sur le fil de traction a forcé l’arrêt des rotations nocturnes. [1]";
  const addContradictions = (id, result) => {
    if (id === "d05") result.answer = "Copper, not glass. [1]";
    if (id === "d18") result.answer = "Timber, not glass. [1]";
    if (id === "d14") result.answer = "The relay at Pebble Annex is not kept at eight degrees Celsius. [1] [2]";
  };
  for (const withJudge of [false, "assessed"]) {
    const { code, report } = await fixture(t, "dev", (id, result) => {
      addContradictions(id, result);
      if (withJudge && id === "d13") result.answer = paraphrase;
    }, withJudge);
    assert.equal(code, withJudge ? 1 : 2);
    const result = (id) => report.cases.find((entry) => entry.id === id).turns[0];
    assert.equal(report.mechanics_passed_cases, 20);
    for (const id of ["d05", "d14", "d18"]) {
      assert.equal(result(id).answer_text.lexical_match, true);
      assert.equal(result(id).answer_assessment, withJudge ? "contradicted" : "unassessed");
    }
    assert.equal(report.passed_cases, withJudge ? 17 : 2);
  }
  const ambiguous = await fixture(t, "dev", (id, result) => {
    if (id === "d13") result.answer = "Un incident technique. [1]";
  }, "assessed");
  assert.equal(ambiguous.code, 2);
  assert.equal(ambiguous.report.quality_status, "incomplete");
  assert.equal(ambiguous.report.answer_assessment.unassessed, 1);
  assert.equal(ambiguous.report.passed_cases, 19);

  const assessed = await fixture(t, "dev", (id, result) => {
    if (id === "d13") result.answer = paraphrase;
  }, "assessed");
  assert.equal(assessed.code, 0);
  assert.equal(assessed.report.quality_status, "passed");
  assert.equal(assessed.report.passed_cases, 20);
  const paraphrasedTurn = assessed.report.cases.find(({ id }) => id === "d13").turns[0];
  assert.equal(paraphrasedTurn.answer_text.lexical_match, false);
  assert.equal(paraphrasedTurn.answer_assessment, "supported");
});
