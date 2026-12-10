// A local, opt-in, dev-only stage diagnostic for the research agent. TEMPORARY: it lives on a
// diagnostic branch and is not meant to be merged.
//
// It answers one question about an answerable turn: at which stage did the support for its answer
// disappear? For each turn it writes ONE line of counts, booleans and enumerated values. It never
// writes response text, quotes, questions, model payloads, reasoning, keys, URLs or record ids.
//
// Off by default. It is on only when BOTH settings name a file:
//   QUIVR_AGENT_DIAG_TABLE  the dev probe table (`scripts/research-agent-diag.mjs table`): the frozen
//                           dev questions and their anchor literals. A table of another split is refused.
//   QUIVR_AGENT_DIAG_OUT    the JSONL file the counts are appended to (created with mode 0600).
// A turn whose last user message is not exactly a dev question of the table is not recorded at all, so
// a real user's turn is never written even if both settings are left on.
import { appendFileSync, readFileSync } from "node:fs";
import type { Evidence } from "./ledger.ts";

export const DIAG_VERSION = 1;

/** A dev case key: `d05.1` is the first turn of case `d05`. Nothing else is ever recorded. */
const CASE_KEY = /^d\d{2}\.\d$/u;

export interface DiagProbe {
  key: string;
  question: string;
  anchors: string[];
}
export interface DiagTable {
  split: "dev";
  probes: DiagProbe[];
}

export const FINISH_REASONS = ["stop", "length", "content-filter", "tool-calls", "error", "other", "unknown", "none"] as const;
export const LOOKUP_OUTCOMES = ["ok", "timeout", "http_status", "bad_shape", "error", "not_run"] as const;
export const CURRENT_DROPS = ["no_answer", "no_record", "withdrawn", "stale_version", "malformed"] as const;
export const PASSAGE_DROPS = ["malformed_range", "read_error", "withdrawn_or_stale", "no_text", "window_start_mismatch", "text_mismatch"] as const;
export const FIRST_TOKENS = ["none", "sentinel", "text"] as const;
export const SYNTHESIS_RESULTS = ["not_run", "failed", "empty", "sentinel", "no_markers", "invalid_markers_only", "valid_markers_dropped", "cited"] as const;
export const FIRST_LOSS = ["not_applicable", "none_lost", "retrieval", "verify_current", "packet_budget", "verify_passages", "synthesis"] as const;
export const OUTCOMES = ["ok", "aborted", "error"] as const;

export type FinishReason = (typeof FINISH_REASONS)[number];
export type LookupOutcome = (typeof LOOKUP_OUTCOMES)[number];
export type CurrentDrop = (typeof CURRENT_DROPS)[number];
export type PassageDrop = (typeof PASSAGE_DROPS)[number];
export type SynthesisResult = (typeof SYNTHESIS_RESULTS)[number];

/** What `verifyCurrent` reports about its lookup, when asked. */
export interface CurrentStats {
  outcome: LookupOutcome;
  status: number;
  items: number;
  answered: number;
  ok: number;
  dropped_by: Record<CurrentDrop, number>;
  latency_ms: number;
  response_bytes: number;
}
/** What `verifyPassages` reports about its re-reads, when asked. */
export interface PassageStats {
  entries: number;
  windows: number;
  ok: number;
  dropped_by: Record<PassageDrop, number>;
}

export const newCurrentStats = (): CurrentStats => ({
  outcome: "not_run", status: 0, items: 0, answered: 0, ok: 0,
  dropped_by: { no_answer: 0, no_record: 0, withdrawn: 0, stale_version: 0, malformed: 0 }, latency_ms: 0, response_bytes: 0,
});
export const newPassageStats = (): PassageStats => ({
  entries: 0, windows: 0, ok: 0,
  dropped_by: { malformed_range: 0, read_error: 0, withdrawn_or_stale: 0, no_text: 0, window_start_mismatch: 0, text_mismatch: 0 },
});

/** The lookup's failure as an enum: never its message. */
export function lookupOutcomeOf(error: unknown): { outcome: LookupOutcome; status: number } {
  const e = error as { name?: unknown; reason?: unknown; status?: unknown } | null;
  const status = typeof e?.status === "number" && Number.isInteger(e.status) ? e.status : 0;
  if (e?.name === "TimeoutError" || e?.name === "AbortError") return { outcome: "timeout", status };
  if (e?.reason === "http_status" || e?.reason === "bad_shape") return { outcome: e.reason, status };
  return { outcome: "error", status };
}

const finishOf = (value: unknown): FinishReason => (typeof value === "string" && (FINISH_REASONS as readonly string[]).includes(value) ? (value as FinishReason) : value === undefined ? "unknown" : "other");
const count = (n: unknown): number => (typeof n === "number" && Number.isFinite(n) && n >= 0 ? Math.round(n) : 0);

/** Anchors found in each stage's passages: how many of the case's anchor literals some passage contains. */
function anchorsIn(anchors: readonly string[], quotes: readonly string[]): number {
  return anchors.filter((a) => quotes.some((q) => q.includes(a))).length;
}

const MARKERS = /\[(\d{1,3}(?:\s*[,;]\s*\d{1,3})*)\]/gu;

export class StageProbe {
  readonly #entry: DiagProbe;
  readonly #write: (line: string) => void;
  readonly #origins = new Map<number, Set<"search" | "read">>();
  #ledger: Evidence[] = [];
  #current: Evidence[] = [];
  #budgeted: Evidence[] = [];
  #offered: Evidence[] = [];
  #cited: Evidence[] = [];
  readonly #research = { steps: 0, search: 0, read: 0, facets: 0, scope_refused: 0, budget_exhausted: false, finish: {} as Record<string, number> };
  readonly #tool = { search_calls: 0, search_hits: 0, search_passages: 0, reads_with_passages: 0, read_passages: 0, reads_over_window: 0 };
  readonly currentStats = newCurrentStats();
  readonly passageStats = newPassageStats();
  #cut = 0;
  #cutFromRead = 0;
  #packetLimit = 0;
  #offeredCodePoints = 0;
  #synthesis = {
    ran: false, failed: false, finish: "none" as FinishReason, input_tokens: 0, output_tokens: 0, reasoning_tokens: 0,
    raw_chars: 0, first_token: "none" as (typeof FIRST_TOKENS)[number], markers_total: 0, markers_valid: 0, markers_invalid: 0,
    claims_removed: 0, cited_handles: 0, published_chars: 0, sentinel: false, any_cited: false,
  };
  #raw = "";
  #scope = 0;
  #noScope = false;
  #published = 0;
  #started = Date.now();

  constructor(entry: DiagProbe, write: (line: string) => void) {
    this.#entry = entry;
    this.#write = write;
  }

  scope(corpora: number): void {
    this.#scope = corpora;
    this.#noScope = corpora === 0;
  }

  /** A search or read put these passages in the ledger. */
  fromTool(kind: "search" | "read", entries: readonly Evidence[]): void {
    for (const e of entries) {
      const set = this.#origins.get(e.handle) ?? new Set();
      set.add(kind);
      this.#origins.set(e.handle, set);
    }
    if (kind === "search") this.#tool.search_passages += entries.length;
    else {
      this.#tool.read_passages += entries.length;
      if (entries.length) this.#tool.reads_with_passages++;
    }
  }
  searchResult(hits: number): void {
    this.#tool.search_calls++;
    this.#tool.search_hits += hits;
  }
  /** A bounded read returned a Part longer than the read window. */
  readOverWindow(): void {
    this.#tool.reads_over_window++;
  }

  researchStep(finishReason: unknown): void {
    this.#research.steps++;
    const f = finishOf(finishReason);
    this.#research.finish[f] = (this.#research.finish[f] ?? 0) + 1;
  }
  researchEnd(counts: { search: number; read: number; facets: number; scopeRefused: number }, budgetExhausted: boolean): void {
    Object.assign(this.#research, { search: counts.search, read: counts.read, facets: counts.facets, scope_refused: counts.scopeRefused, budget_exhausted: budgetExhausted });
  }

  ledger(entries: readonly Evidence[]): void {
    this.#ledger = [...entries];
  }
  current(ok: readonly Evidence[]): void {
    this.#current = [...ok];
  }
  budget(budgeted: readonly Evidence[], ok: readonly Evidence[], limit: number, codePoints: number): void {
    this.#budgeted = [...budgeted];
    this.#packetLimit = limit;
    this.#offeredCodePoints = codePoints;
    const kept = new Set(budgeted.map((e) => e.handle));
    for (const e of ok) {
      if (kept.has(e.handle)) continue;
      this.#cut++;
      if (this.#origins.get(e.handle)?.has("read")) this.#cutFromRead++;
    }
  }
  offered(entries: readonly Evidence[]): void {
    this.#offered = [...entries];
  }

  synthesisStart(): void {
    this.#synthesis.ran = true;
  }
  /** The model's raw text stays in memory only, to count markers; it is never written. */
  synthesisDelta(delta: string): void {
    if (this.#synthesis.first_token === "none") {
      const first = delta.trimStart();
      if (first) this.#synthesis.first_token = first.toUpperCase().startsWith("ABSTENTION") ? "sentinel" : "text";
    }
    this.#synthesis.raw_chars += delta.length;
    this.#raw += delta;
  }
  synthesisEnd(done: { finishReason?: unknown; usage?: { inputTokens?: number; outputTokens?: number; outputTokenDetails?: { reasoningTokens?: number }; reasoningTokens?: number }; failed?: boolean }): void {
    const s = this.#synthesis;
    s.finish = done.failed ? "error" : finishOf(done.finishReason);
    s.failed = Boolean(done.failed);
    s.input_tokens = count(done.usage?.inputTokens);
    s.output_tokens = count(done.usage?.outputTokens);
    s.reasoning_tokens = count(done.usage?.outputTokenDetails?.reasoningTokens ?? done.usage?.reasoningTokens);
  }
  gate(gate: { removed: number; cited: ReadonlySet<number>; abstained: boolean; anyCited: boolean }): void {
    const s = this.#synthesis;
    const offered = new Set(this.#offered.map((e) => e.handle));
    for (const m of this.#raw.matchAll(MARKERS)) {
      for (const n of m[1].matchAll(/\d+/gu)) {
        s.markers_total++;
        if (offered.has(Number(n[0]))) s.markers_valid++;
        else s.markers_invalid++;
      }
    }
    this.#raw = "";
    s.claims_removed = gate.removed;
    s.cited_handles = gate.cited.size;
    s.sentinel = gate.abstained;
    s.any_cited = gate.anyCited;
  }
  published(cited: readonly Evidence[], chars: number): void {
    this.#cited = [...cited];
    this.#published = chars;
  }

  #synthesisResult(): SynthesisResult {
    const s = this.#synthesis;
    if (!s.ran) return "not_run";
    if (s.any_cited) return "cited";
    if (s.failed) return "failed";
    if (s.raw_chars === 0 || s.first_token === "none") return "empty";
    if (s.sentinel) return "sentinel";
    if (s.markers_total === 0) return "no_markers";
    if (s.markers_valid === 0) return "invalid_markers_only";
    return "valid_markers_dropped";
  }

  /** The record for this turn: counts, booleans and enumerated values only. */
  record(outcome: (typeof OUTCOMES)[number]): Record<string, unknown> {
    const stages = [
      ["ledger", this.#ledger], ["current", this.#current], ["budgeted", this.#budgeted], ["offered", this.#offered], ["cited", this.#cited],
    ] as const;
    const total = this.#entry.anchors.length;
    const found = Object.fromEntries(stages.map(([name, list]) => [name, anchorsIn(this.#entry.anchors, list.map((e) => e.quote))]));
    const via = (kind: "search" | "read"): number => anchorsIn(this.#entry.anchors, this.#ledger.filter((e) => this.#origins.get(e.handle)?.has(kind)).map((e) => e.quote));
    const all = (n: number): boolean | null => (total ? n >= total : null);
    // The first stage at which an anchor of the answer is no longer present.
    let first: (typeof FIRST_LOSS)[number] = "not_applicable";
    if (total) {
      first = "none_lost";
      const order: [(typeof FIRST_LOSS)[number], number][] = [
        ["retrieval", found.ledger], ["verify_current", found.current], ["packet_budget", found.budgeted], ["verify_passages", found.offered], ["synthesis", found.cited],
      ];
      for (const [stage, n] of order) {
        if (n < total) {
          first = stage;
          break;
        }
      }
    }
    return {
      v: DIAG_VERSION,
      case: this.#entry.key,
      outcome,
      duration_ms: Date.now() - this.#started,
      scope_corpora: this.#scope,
      no_scope: this.#noScope,
      research: { ...this.#research, finish: { ...this.#research.finish } },
      tools: { ...this.#tool },
      ledger: { passages: this.#ledger.length },
      verify_current: { ...this.currentStats, dropped_by: { ...this.currentStats.dropped_by } },
      verify_passages: { ...this.passageStats, dropped_by: { ...this.passageStats.dropped_by } },
      budget: { limit_code_points: this.#packetLimit, offered_code_points: this.#offeredCodePoints, cut: this.#cut, cut_from_read: this.#cutFromRead, offered: this.#offered.length },
      synthesis: { result: this.#synthesisResult(), finish_reason: this.#synthesis.finish, input_tokens: this.#synthesis.input_tokens, output_tokens: this.#synthesis.output_tokens, reasoning_tokens: this.#synthesis.reasoning_tokens, raw_chars: this.#synthesis.raw_chars, first_token: this.#synthesis.first_token, markers_total: this.#synthesis.markers_total, markers_valid: this.#synthesis.markers_valid, markers_invalid: this.#synthesis.markers_invalid, claims_removed: this.#synthesis.claims_removed, cited_handles: this.#synthesis.cited_handles, published_chars: this.#published },
      anchors: {
        total, in_ledger: found.ledger, in_current: found.current, in_budgeted: found.budgeted, in_offered: found.offered, in_cited: found.cited,
        in_ledger_via_search: via("search"), in_ledger_via_read: via("read"),
        all_in_ledger: all(found.ledger), all_in_offered: all(found.offered), all_in_cited: all(found.cited),
      },
      first_loss: first,
      final: { citations: this.#cited.length, refused: this.#cited.length === 0 },
    };
  }

  flush(outcome: (typeof OUTCOMES)[number]): void {
    const record = this.record(outcome);
    if (!safe(record)) return;
    this.#write(`${JSON.stringify(record)}\n`);
  }
}

// What a record may contain. Anything else, a string that is not an enumerated value or a key not listed
// here, fails the whole record closed: a turn's text can never reach the file by a mistake in the probe.
const ENUMS = new Set<string>([...FINISH_REASONS, ...LOOKUP_OUTCOMES, ...FIRST_TOKENS, ...SYNTHESIS_RESULTS, ...FIRST_LOSS, ...OUTCOMES]);
const KEYS = new Set<string>([
  "v", "case", "outcome", "duration_ms", "scope_corpora", "no_scope", "research", "tools", "ledger", "verify_current", "verify_passages", "budget", "synthesis", "anchors", "first_loss", "final",
  "steps", "search", "read", "facets", "scope_refused", "budget_exhausted", "finish", ...FINISH_REASONS,
  "search_calls", "search_hits", "search_passages", "reads_with_passages", "read_passages", "reads_over_window",
  "passages",
  "outcome", "status", "items", "answered", "ok", "dropped_by", "latency_ms", "response_bytes", ...CURRENT_DROPS,
  "entries", "windows", ...PASSAGE_DROPS,
  "limit_code_points", "offered_code_points", "cut", "cut_from_read", "offered",
  "result", "finish_reason", "input_tokens", "output_tokens", "reasoning_tokens", "raw_chars", "first_token", "markers_total", "markers_valid", "markers_invalid", "claims_removed", "cited_handles", "published_chars",
  "total", "in_ledger", "in_current", "in_budgeted", "in_offered", "in_cited", "in_ledger_via_search", "in_ledger_via_read", "all_in_ledger", "all_in_offered", "all_in_cited",
  "citations", "refused",
]);

export function safe(value: unknown, key = ""): boolean {
  if (value === null || typeof value === "boolean") return true;
  if (typeof value === "number") return Number.isFinite(value);
  if (typeof value === "string") return key === "case" ? CASE_KEY.test(value) : ENUMS.has(value);
  if (Array.isArray(value)) return false;
  if (typeof value === "object") return Object.entries(value as Record<string, unknown>).every(([k, v]) => KEYS.has(k) && safe(v, k));
  return false;
}

export interface Diag {
  /** The probe for a turn whose last user message is a dev question of the table, else undefined. */
  begin(question: string): StageProbe | undefined;
}

/** Validates a dev probe table; throws on anything that is not the dev split's. */
export function parseTable(raw: unknown): DiagTable {
  const t = raw as Partial<DiagTable> | null;
  if (!t || t.split !== "dev" || !Array.isArray(t.probes) || !t.probes.length) throw new Error("diagnostic table is not a dev table");
  for (const p of t.probes) {
    if (!p || !CASE_KEY.test(p.key) || typeof p.question !== "string" || !p.question || !Array.isArray(p.anchors) || p.anchors.some((a) => typeof a !== "string" || !a || a.length > 600))
      throw new Error("diagnostic table has an invalid probe");
  }
  if (new Set(t.probes.map((p) => p.question)).size !== t.probes.length) throw new Error("diagnostic table has a repeated question");
  return t as DiagTable;
}

/** The diagnostic the environment asks for, or undefined (the default). A bad table leaves it off. */
export function readDiag(env: Record<string, string | undefined>): Diag | undefined {
  const tablePath = env.QUIVR_AGENT_DIAG_TABLE?.trim();
  const outPath = env.QUIVR_AGENT_DIAG_OUT?.trim();
  if (!tablePath || !outPath) return undefined;
  let table: DiagTable;
  try {
    table = parseTable(JSON.parse(readFileSync(tablePath, "utf8")));
  } catch {
    return undefined;
  }
  const byQuestion = new Map(table.probes.map((p) => [p.question, p]));
  return {
    begin(question) {
      const entry = byQuestion.get(question);
      if (!entry) return undefined;
      return new StageProbe(entry, (line) => {
        try {
          appendFileSync(outPath, line, { mode: 0o600 });
        } catch {
          // A diagnostic never fails a turn.
        }
      });
    },
  };
}
