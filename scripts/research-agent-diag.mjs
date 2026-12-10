#!/usr/bin/env node
// TEMPORARY dev-only diagnostic helper for the research agent's stage counts (see quivr-search/agent/diag.ts).
//
//   node scripts/research-agent-diag.mjs table  OUT.json     the dev probe table (frozen dev questions + anchor literals)
//   node scripts/research-agent-diag.mjs summary DIAG.jsonl  counts per stage, safe to share
//
// The table holds the dev split's synthetic questions: keep it private next to the run. The JSONL and the
// summary hold counts, booleans and enumerated values only. This reads the dev cases; it never reads the
// held-out list and refuses any other split.
import { readFileSync, writeFileSync } from "node:fs";
import { cases } from "./eval-fixtures/research-agent/cases.mjs";
import { parseTable, safe } from "../quivr-search/agent/diag.ts";

const [command, path] = process.argv.slice(2);

if (command === "table" && path) {
  const probes = cases.dev.flatMap((scenario) =>
    scenario.turns.map((turn, index) => ({
      key: `${scenario.id}.${index + 1}`,
      question: turn.question,
      // The frozen anchors' literals: each is a unique substring of the source text.
      anchors: turn.anchors.map(([, literal]) => literal),
    })),
  );
  const table = parseTable({ split: "dev", probes });
  writeFileSync(path, JSON.stringify(table) + "\n", { mode: 0o600 });
  console.log(`dev probe table: ${table.probes.length} turns, ${table.probes.filter((p) => p.anchors.length).length} with anchors`);
} else if (command === "summary" && path) {
  const lines = readFileSync(path, "utf8").split("\n").filter(Boolean);
  const records = [];
  let rejected = 0;
  for (const line of lines) {
    try {
      const record = JSON.parse(line);
      if (safe(record)) records.push(record);
      else rejected++;
    } catch {
      rejected++;
    }
  }
  const tally = (pick) => {
    const out = {};
    for (const r of records) {
      const key = String(pick(r));
      out[key] = (out[key] ?? 0) + 1;
    }
    return out;
  };
  const sum = (pick) => records.reduce((n, r) => n + (pick(r) ?? 0), 0);
  const answerable = records.filter((r) => r.anchors.total > 0);
  const merge = (pick) => {
    const out = {};
    for (const r of records) for (const [k, v] of Object.entries(pick(r))) out[k] = (out[k] ?? 0) + v;
    return out;
  };
  const summary = {
    lines: lines.length,
    rejected_lines: rejected,
    turns: records.length,
    answerable_turns: answerable.length,
    // Where the support for an answerable turn's anchors first disappears.
    first_loss_answerable: tally_by(answerable, (r) => r.first_loss),
    anchors_answerable: {
      in_ledger: answerable.filter((r) => r.anchors.all_in_ledger).length,
      in_offered: answerable.filter((r) => r.anchors.all_in_offered).length,
      in_cited: answerable.filter((r) => r.anchors.all_in_cited).length,
    },
    synthesis_result_all: tally((r) => r.synthesis.result),
    synthesis_finish_reason: tally((r) => r.synthesis.finish_reason),
    synthesis_first_token: tally((r) => r.synthesis.first_token),
    lookup_outcome: tally((r) => r.verify_current.outcome),
    current_drops: merge((r) => r.verify_current.dropped_by),
    passage_drops: merge((r) => r.verify_passages.dropped_by),
    budget: { turns_with_cut: records.filter((r) => r.budget.cut > 0).length, cut_from_read: sum((r) => r.budget.cut_from_read) },
    research_finish: merge((r) => r.research.finish),
    tool_totals: { search_passages: sum((r) => r.tools.search_passages), read_passages: sum((r) => r.tools.read_passages), reads_with_passages: sum((r) => r.tools.reads_with_passages) },
    outcomes: tally((r) => r.outcome),
    per_turn: records.map((r) => ({
      case: r.case, first_loss: r.first_loss, anchors: `${r.anchors.in_ledger}/${r.anchors.in_offered}/${r.anchors.in_cited} of ${r.anchors.total}`,
      synthesis: r.synthesis.result, finish: r.synthesis.finish_reason, citations: r.final.citations,
    })),
  };
  function tally_by(list, pick) {
    const out = {};
    for (const r of list) out[pick(r)] = (out[pick(r)] ?? 0) + 1;
    return out;
  }
  console.log(JSON.stringify(summary, null, 2));
} else {
  console.error("usage: research-agent-diag.mjs table OUT.json | summary DIAG.jsonl");
  process.exit(2);
}
