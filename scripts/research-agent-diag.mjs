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
import { records } from "./eval-fixtures/research-agent/corpus.mjs";
import { parseTable, safe } from "../quivr-search/agent/diag.ts";

const [command, path] = process.argv.slice(2);

if (command === "table" && path) {
  // Anchors as the scorer computes them (eval-research-agent.mjs): the literal and its code point span in the record's final text.
  const dev = new Map(records.dev.map((record) => [record.key, record]));
  const spanOf = ([key, literal]) => {
    const text = dev.get(key).versions.at(-1);
    const start = [...text.slice(0, text.indexOf(literal))].length;
    return { text: literal, start, end: start + [...literal].length };
  };
  const probes = cases.dev.flatMap((scenario) =>
    scenario.turns.map((turn, index) => ({
      key: `${scenario.id}.${index + 1}`,
      question: turn.question,
      anchors: turn.anchors.map(spanOf),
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
    // Anchor matcher equivalence on the ledger: the text test and the scorer's span test must agree.
    matcher: { turns_substring_only: sum((r) => r.anchors.in_ledger_substring_only), turns_offsets_only: sum((r) => r.anchors.in_ledger_offsets_only), anchors_in_ledger_substring: sum((r) => r.anchors.in_ledger), anchors_in_ledger_offsets: sum((r) => r.anchors.in_ledger_offsets) },
    // The model's own search calls: how many, what the engine returned, what the agent kept and why it did not keep the rest.
    model_searches: {
      calls: sum((r) => r.searches.length),
      by_outcome: countBy(records.flatMap((r) => r.searches), (c) => c.outcome),
      by_mode: countBy(records.flatMap((r) => r.searches).filter((c) => c.outcome === "ok"), (c) => c.mode),
      hits: sum((r) => r.searches.reduce((n, c) => n + (c.hits ?? 0), 0)),
      admitted: sum((r) => r.searches.reduce((n, c) => n + (c.admitted ?? 0), 0)),
      calls_with_zero_hits: records.flatMap((r) => r.searches).filter((c) => c.outcome === "ok" && c.hits === 0).length,
      calls_low_confidence: records.flatMap((r) => r.searches).filter((c) => c.low_confidence).length,
      calls_degraded: records.flatMap((r) => r.searches).filter((c) => c.degraded > 0).length,
      rejected: merge((r) => r.searches.reduce((o, c) => { for (const [k, v] of Object.entries(c.rejected ?? {})) o[k] = (o[k] ?? 0) + v; return o; }, {})),
      calls_with_anchor_hit: records.flatMap((r) => r.searches).filter((c) => c.hits_covering_anchor > 0).length,
      calls_where_query_has_all_anchor_terms: records.flatMap((r) => r.searches).filter((c) => c.anchor_terms > 0 && c.anchor_terms_in_query === c.anchor_terms).length,
      calls_where_query_has_no_anchor_term: records.flatMap((r) => r.searches).filter((c) => c.anchor_terms > 0 && c.anchor_terms_in_query === 0).length,
    },
    model_reads: { calls: sum((r) => r.reads.length), by_outcome: countBy(records.flatMap((r) => r.reads), (c) => c.outcome), covering_anchor: records.flatMap((r) => r.reads).filter((c) => c.covers_anchor > 0).length },
    // The engine asked the question itself, outside the model, per query form and mode: for answerable turns, how often the
    // anchor-bearing passage is returned and at which rank.
    engine_probe: Object.fromEntries(["question", "terms"].flatMap((form) => ["lexical", "semantic", "hybrid"].map((mode) => {
      const calls = answerable.flatMap((r) => r.engine_probe.filter((c) => c.form === form && c.mode === mode));
      const rank = (c) => c.first_anchor_rank;
      return [`${form}/${mode}`, {
        turns: calls.length, errors: calls.filter((c) => c.outcome === "error").length, zero_hits: calls.filter((c) => c.outcome === "ok" && c.hits === 0).length,
        low_confidence: calls.filter((c) => c.low_confidence).length, anchor_hit: calls.filter((c) => rank(c) > 0).length,
        rank_1: calls.filter((c) => rank(c) === 1).length, rank_2_3: calls.filter((c) => rank(c) >= 2 && rank(c) <= 3).length, rank_4_plus: calls.filter((c) => rank(c) >= 4).length,
        // The span test has no record identity (the scorer adds it), so offsets_only can be a chance match with another record;
        // substring_only is the one that would show a matcher problem: text found where the span test finds nothing.
        text_found_span_not: calls.filter((c) => c.first_anchor_rank > 0 && c.first_anchor_rank_offsets === 0).length,
        span_found_text_not: calls.filter((c) => c.first_anchor_rank === 0 && c.first_anchor_rank_offsets > 0).length,
      }];
    }))),
    tool_totals: { search_passages: sum((r) => r.tools.search_passages), read_passages: sum((r) => r.tools.read_passages), reads_with_passages: sum((r) => r.tools.reads_with_passages) },
    outcomes: tally((r) => r.outcome),
    per_turn: records.map((r) => ({
      case: r.case, first_loss: r.first_loss, anchors: `${r.anchors.in_ledger}/${r.anchors.in_offered}/${r.anchors.in_cited} of ${r.anchors.total}`,
      synthesis: r.synthesis.result, finish: r.synthesis.finish_reason, citations: r.final.citations,
      searches: `${r.searches.length} calls, ${r.searches.reduce((n, c) => n + (c.hits ?? 0), 0)} hits, ${r.searches.reduce((n, c) => n + (c.admitted ?? 0), 0)} admitted, anchor-bearing hit in ${r.searches.filter((c) => c.hits_covering_anchor > 0).length}`,
      engine_best_rank: Object.fromEntries(r.engine_probe.filter((c) => c.outcome === "ok").map((c) => [`${c.form}/${c.mode}`, c.first_anchor_rank])),
    })),
  };
  function countBy(list, pick) {
    const out = {};
    for (const x of list) out[pick(x)] = (out[pick(x)] ?? 0) + 1;
    return out;
  }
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
