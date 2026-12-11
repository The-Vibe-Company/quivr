// The state of one turn of the agent: what the model may still spend, what it has
// observed, and the data parts a browser sees about it. All browser-visible parts
// are written through here, so a part type that is not written here cannot leave.
import type { UIMessageChunk } from "ai";
import {
  AGENT_PHASES,
  type AgentMessageMetadata,
  type AgentModality,
  type AgentMode,
  type AgentPhase,
  type CaveatData,
  type CaveatKind,
  type MetadataFilter,
  NARRATION_LIMITS,
  type ResearchDataParts,
  type StepData,
} from "./contract.ts";
import { EvidenceLedger } from "./ledger.ts";
import { publicNarration } from "./narration.ts";
import type { McpGateway } from "./mcp.ts";
import type { Lookup } from "./verify.ts";

export type Chunk = UIMessageChunk<AgentMessageMetadata, ResearchDataParts>;

export interface Budget {
  /** Model generation steps of the research loop. */
  steps: number;
  search: number;
  read: number;
  facets: number;
  searchLimit: number;
  readChars: number;
  passagesPerRead: number;
  /** Code points of verified evidence offered to the final answer. */
  packetCodePoints: number;
}

/**
 * How many calls naming a corpus outside the scope end a turn's use of tools. The first is answered with the
 * valid handles, which is all a model needs to correct itself. A refused call spends none of the search or
 * facet budget, so without this bound a model that kept inventing handles would use every step of the turn
 * for nothing: at this many, the tools are taken away and the turn goes on to its answer with what it has.
 */
export const MAX_SCOPE_REFUSALS = 2;

export const BUDGETS: Record<AgentMode, Budget> = {
  fast: { steps: 5, search: 3, read: 2, facets: 0, searchLimit: 8, readChars: 3000, passagesPerRead: 12, packetCodePoints: 12_000 },
  deep: { steps: 12, search: 8, read: 8, facets: 3, searchLimit: 10, readChars: 6000, passagesPerRead: 24, packetCodePoints: 36_000 },
};

const CAVEAT_MESSAGES: Record<CaveatKind, string> = {
  abstention: "Aucune source vérifiée ne permet de répondre à cette question.",
  low_confidence: "Le moteur n’a rien trouvé de convaincant : les passages sont des suppositions, pas des preuves.",
  degraded: "Certains corpus ont été interrogés avec une méthode moins précise.",
  excluded_corpora: "Des corpus n’ont pas été interrogés : le champ demandé leur manque, ou l’agent n’y a pas accès.",
  unverified_dropped: "Des sources n’ont pas pu être vérifiées (retirées, remplacées ou illisibles) et ont été écartées.",
  unsupported_removed: "Des affirmations sans citation vérifiée ont été retirées de la réponse.",
  media_withheld: "Des photos et leurs légendes n’ont pas été transmises au modèle.",
  budget_exhausted: "La recherche a atteint son budget : la réponse peut être incomplète.",
  provider_filtered: "Le filtre de sécurité du fournisseur a refusé la demande. Ce n’est pas une panne passagère : elle n’a pas été relancée et aucun autre modèle n’a été sollicité.",
};

export const STEP_ERRORS = {
  failed: "La recherche n’a pas abouti.",
  outOfScope: "Corpus hors périmètre : appel refusé.",
  budget: "Budget de recherche atteint : appel ignoré.",
  unknownRecord: "Ce document n’a pas été trouvé par une recherche : lecture refusée.",
} as const;

export interface SeenRecord {
  corpus_id: string;
  title: string;
  modality: "text" | "audio";
  published_at?: string;
  accepted_at?: string;
  source?: string;
}

export interface TurnOptions {
  scope: string[];
  predicates: MetadataFilter[];
  /** What the turn may read; every search is fenced to it. */
  modalities: readonly AgentModality[];
  mode: AgentMode;
  nonce: string;
  mcp: McpGateway;
  /** The engine's record lookup: verifies Versions, and places a hit that names no corpus. */
  lookup: Lookup;
  signal: AbortSignal;
  write: (chunk: Chunk) => void;
  now: () => number;
}

export class Turn {
  readonly options: TurnOptions;
  readonly budget: Budget;
  readonly ledger = new EvidenceLedger();
  /** Records a search surfaced this turn: a read may only open these. */
  readonly seen = new Map<string, SeenRecord>();
  readonly counts = { search: 0, read: 0, facets: 0, calls: 0, scopeRefused: 0 };
  /** Results the egress fence kept from the model. */
  withheld = 0;
  /** Passages dropped for failing verification. */
  unverified = 0;
  /** Claims left out of the answer because none of them carries a verified citation. */
  unsupported = 0;
  lowConfidence = false;
  budgetExhausted = false;
  /** Every count a `facets` call returned this turn, `field` → value → count: the only numbers a chart may plot without a citation. */
  readonly facetCounts = new Map<string, Map<string, number>>();
  #phase = -1;
  #caveats = new Map<string, CaveatData>();
  #steps = 0;
  #narrations: string[] = [];
  #modelSaid = false;

  constructor(options: TurnOptions) {
    this.options = options;
    this.budget = BUDGETS[options.mode];
  }

  /** A new step id, `s1`, `s2`, … */
  stepId(): string {
    return `s${++this.#steps}`;
  }

  step(id: string, data: StepData): void {
    this.options.write({ type: "data-step", id, data });
  }

  /**
   * Tells the reader, in the model's one public sentence, what it does next. A line that may not leave
   * (see {@link publicNarration}), repeats the last one or exceeds the turn's count is dropped: whether
   * it was shown is not the model's business, so the answer to the model is the same. A line shown stands
   * for the next move, so the harness does not add its own.
   */
  narrate(raw: unknown): void {
    if (this.#emit(raw)) this.#modelSaid = true;
  }

  /**
   * The harness's own line for a move it runs, built only from what the stream already shows (the query, a
   * title, counts): the first of `lines` that may leave. Skipped when the model has just said its own line
   * for this move, unless `always` (a step of the harness the model never announces: verify, synthesize).
   */
  tell(lines: string[], always = false): void {
    const said = this.#modelSaid;
    this.#modelSaid = false;
    if (said && !always) return;
    for (const line of lines) if (this.#emit(line)) return;
  }

  #emit(raw: unknown): boolean {
    if (this.#narrations.length >= NARRATION_LIMITS.perTurn) return false;
    const ids = [...this.seen.keys(), ...this.ledger.all().flatMap((e) => [e.record_id, e.version_id])];
    const text = publicNarration(raw, { nonce: this.options.nonce, ids });
    if (!text || this.#narrations.at(-1) === text) return false;
    this.#narrations.push(text);
    this.options.write({ type: "data-narration", id: `n${this.#narrations.length}`, data: { text } });
    return true;
  }

  /** Moves to `phase`, finishing the one before; a phase never goes backwards. */
  phase(phase: AgentPhase): void {
    const next = AGENT_PHASES.indexOf(phase);
    if (next <= this.#phase) return;
    if (this.#phase >= 0) this.finishPhase();
    this.#phase = next;
    this.options.write({ type: "data-phase", id: phase, data: { phase, status: "active" } });
  }

  finishPhase(): void {
    if (this.#phase < 0) return;
    const phase = AGENT_PHASES[this.#phase];
    this.options.write({ type: "data-phase", id: phase, data: { phase, status: "done" } });
  }

  /** Adds or updates a caveat; the same id reconciles into one part with the union of its corpora. */
  caveat(kind: CaveatKind, extra: { key?: string; corpora?: string[]; fields?: string[]; count?: number } = {}): void {
    const id = extra.key ? `${kind}:${extra.key}` : kind;
    const known = this.#caveats.get(id);
    const union = (a: string[] = [], b: string[] = []): string[] => [...new Set([...a, ...b])].sort();
    const next: CaveatData = {
      id,
      kind,
      message: CAVEAT_MESSAGES[kind],
      ...(known?.corpora || extra.corpora ? { corpora: union(known?.corpora, extra.corpora) } : {}),
      ...(known?.fields || extra.fields ? { fields: union(known?.fields, extra.fields) } : {}),
      ...(extra.count !== undefined ? { count: extra.count } : known?.count !== undefined ? { count: known.count } : {}),
    };
    if (known && JSON.stringify(known) === JSON.stringify(next)) return;
    this.#caveats.set(id, next);
    this.options.write({ type: "data-caveat", id, data: next });
  }

  get toolCalls(): number {
    return this.counts.search + this.counts.read + this.counts.facets;
  }
}

const FIELD_LABELS: Record<string, string> = {
  language: "Langue",
  published_at: "Date de publication",
  subjects: "Sujets",
  tags: "Étiquettes",
  country: "Pays",
  place: "Lieu",
  source: "Source",
  source_type: "Type de source",
  author: "Auteur",
};
const languageNames = new Intl.DisplayNames(["fr"], { type: "language" });

function fieldLabel(field: string): string {
  const name = field.replace(/^metadata\./u, "");
  const known = FIELD_LABELS[name];
  if (known) return known;
  const spaced = name.replace(/_/gu, " ");
  return spaced.charAt(0).toUpperCase() + spaced.slice(1);
}

function valueLabel(field: string, value: string | number | boolean): string {
  if (typeof value === "boolean") return value ? "oui" : "non";
  if (field.replace(/^metadata\./u, "") === "language" && typeof value === "string") {
    try {
      return languageNames.of(value) ?? value;
    } catch {
      return value;
    }
  }
  return String(value);
}

/** Labels of predicates for a step, in the words of the interface: `Langue : français`. */
export function filterLabels(predicates: MetadataFilter[]): string[] {
  const out: string[] = [];
  for (const p of predicates) {
    const label = fieldLabel(p.field);
    if (p.gte && p.lte) out.push(`${label} : du ${p.gte.slice(0, 10)} au ${p.lte.slice(0, 10)}`);
    else if (p.gte) out.push(`${label} : depuis le ${p.gte.slice(0, 10)}`);
    else if (p.lte) out.push(`${label} : jusqu’au ${p.lte.slice(0, 10)}`);
    if (p.any_of) out.push(`${label} : ${p.any_of.map((v) => valueLabel(p.field, v)).join(" ou ")}`);
  }
  return out;
}
