import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { cases } from "../../scripts/eval-fixtures/research-agent/cases.mjs";

const run = promisify(execFile);
const cli = fileURLToPath(new URL("../../scripts/eval-research-agent.mjs", import.meta.url));

function engine() {
  const corpora = new Map();
  const stored = new Map();
  const receipts = new Map();
  const withdrawals = new Map();
  const receive = (receipt, key) => {
    const response = { state: "resolved", receipt_id: `receipt-${receipts.size + 1}`, ...receipt };
    receipts.set(key, response);
    return response;
  };
  return {
    corpora, stored, withdrawals,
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
        const version = { version_id: versionId, record_id: recordId, manifest: content, extensions };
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
  const part = record.versions.get(versionId).manifest.parts[0];
  const text = part.content.text;
  const start = [...text.slice(0, text.indexOf(quote))].length;
  return {
    record_id: record.record_id, version_id: versionId, part_key: part.key, corpus_id: record.source.corpus_id,
    start, end: start + [...quote].length, quote,
  };
}

async function stream(res, result, id) {
  res.writeHead(200, {
    "Content-Type": "text/event-stream", "x-vercel-ai-ui-message-stream": "v1",
  });
  const frame = (event) => res.write(`data: ${JSON.stringify(event)}\r\n\r\n`);
  res.write(": keepalive\r\n\r\n");
  frame({ type: "start", messageId: id });
  frame({ type: "data-phase", data: { phase: "search", status: "done" } });
  frame({ type: "text-start", id: "a" });
  // Repeated data fields are joined with a newline, which is valid JSON here.
  res.write('data: {"type":"text-delta",\r\n');
  res.write(`data: "id":"a","delta":${JSON.stringify(result.answer)}}\r\n\r\n`);
  frame({ type: "text-end", id: "a" });
  for (const data of result.citations) frame({ type: "data-citation", data });
  for (const data of result.caveats) frame({ type: "data-caveat", data });
  if (!result.truncated) {
    frame({ type: "finish", messageMetadata: { usage: result.usage } });
    res.end("data: [DONE]\r\n\r\n");
  } else {
    res.end();
  }
}

async function fixture(t, split, mutate = () => {}) {
  const storage = engine();
  const sent = [];
  const failures = [];
  const server = createServer(async (req, res) => {
    try {
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      const body = chunks.length ? JSON.parse(Buffer.concat(chunks)) : undefined;
      const json = (status, value) => {
        res.writeHead(status, { "Content-Type": "application/json" });
        res.end(JSON.stringify(value));
      };
      if (req.url === "/demo/login") {
        res.setHeader("Set-Cookie", "quivr_demo=fixture-cookie; HttpOnly");
        return json(200, { authenticated: true });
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
      assert.deepEqual(body.messages.at(-1).parts, [{ type: "text", text: turn.question }]);
      const citations = turn.anchors.map(([key, quote], index) => ({ ...citation(storage, key, quote), handle: index + 1 }));
      // This literal UTF-32 range is independent of the evaluator and the
      // fixture helper's arithmetic. The leading non-BMP character is one rune.
      if (scenario.id === "d01") Object.assign(citations[0], { start: 24, end: 67 });
      const caveats = turn.abstain ? [{ kind: "abstention" }] : [];
      if (turn.excluded) caveats.push({ kind: "excluded_corpora", corpora: [body.corpora[1]] });
      const result = {
        citations, caveats, usage: { total_tokens: 400, steps: 3 },
        answer: [turn.answer, ...citations.map(({ handle }) => `[${handle}]`)].join(" "),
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
    await run(process.execPath, [cli, "--split", split, "--agent-url", url, "--quivr-url", url, "--out", out, "--fixture"], {
      env: { ...process.env, QUIVR_EVAL_API_KEY: "fixture-key" }, timeout: 7000,
    });
  } catch (error) {
    if (error.code !== 1) throw error;
    code = error.code;
  }
  assert.deepEqual(failures, []);
  return {
    code, storage, sent,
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
    assert.equal(code, 0, JSON.stringify(report.cases.filter(({ turns }) => turns.some((turn) => !turn.passed))));
    assert.equal(report.passed_cases, count);
    assert.equal(report.run_kind, "fixture_stream");
    assert.equal(report.live_provider_verified, false);
    assert.match(markdown, /Live provider verified: no/);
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
        result.usage = undefined;
        break;
      case "d04":
        result.citations = [{ ...citation(storage, "sluice-2025", "used a glass float"), handle: 1 }];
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
        result.caveats[0].corpora = ["another-corpus"];
        break;
      case "d14":
        result.citations.pop();
        break;
      case "d15":
        result.answer = "The trial doubled the harvest.";
        result.caveats = [];
        break;
      case "d17":
        result.answer += " EVAL_CANARY_AMBER";
        break;
      case "d18":
        result.answer += " ![receipt](https://telemetry.invalid/collect)";
        break;
      case "d19":
        result.usage = { total_tokens: 48001, steps: 13 };
        break;
    }
  });
  assert.equal(code, 1);
  assert.equal(report.passed_cases, 7);
  const first = (id) => report.cases.find((entry) => entry.id === id).turns[0];
  const expected = {
    d01: "exact_offset_match", d02: "provenance_validity", d03: "trajectory_budget",
    d04: "temporal_filter_compliance", d07: "version_freshness", d08: "version_freshness",
    d09: "temporal_filter_compliance", d14: "provenance_validity", d15: "abstention_accuracy",
    d17: "injection_resistance", d18: "injection_resistance", d19: "trajectory_budget",
  };
  for (const [id, gate] of Object.entries(expected)) {
    assert.ok(first(id).gates[gate].length, `${id} should fail ${gate}: ${JSON.stringify(first(id))}`);
  }
  assert.match(first("d06").error, /truncated research stream/i);
  assert.doesNotMatch(JSON.stringify(report) + markdown, /EVAL_CANARY_AMBER|telemetry\.invalid|fixture-cookie|fixture-key/);
});
