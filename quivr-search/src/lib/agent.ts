// The research agent's browser contract (OpenBoard #35975, #35973): what
// `POST /demo/agent/stream` sends as AI SDK UIMessageStream parts, what the
// page posts back, and the pure helpers the view draws with. The types mirror
// the harness's quivr-search/agent/contract.ts. Nothing here imports the AI
// SDK at run time, so the shell can read these types and the Explorer
// handoff without loading the agent's chunk.
import type { UIMessage } from "ai";
import type { MetadataFilter } from "./explore";
import type { ImageItem } from "./images";
import type { SpecPatchData } from "./viewCatalog";

/** "Rapide" or "Approfondi": how much the agent may search before it answers. */
export type AgentMode = "fast" | "deep";

/** What `GET /demo/session` adds when the facade serves the agent. */
export interface AgentSession {
  agent_enabled?: boolean;
  agent_models?: string[];
  agent_default_model?: string;
}

/** A stage of the research, in the order the timeline shows them. */
export type ResearchPhase = "scope" | "search" | "read" | "verify" | "synthesize";
export const PHASES: ReadonlyArray<[ResearchPhase, string]> = [
  ["scope", "Exploration des facettes"],
  ["search", "Recherche multi-requêtes"],
  ["read", "Lecture des sources"],
  ["verify", "Vérification des citations"],
  ["synthesize", "Synthèse"],
];

export interface PhaseData {
  phase: ResearchPhase;
  status: "active" | "done";
}

/**
 * A step the harness observed, summarized server-side: never a raw tool
 * output, never the model's private reasoning.
 */
export interface StepData {
  kind: "facets" | "search" | "read" | "lookup";
  status: "running" | "done" | "error";
  query?: string;
  mode?: "lexical" | "semantic" | "hybrid";
  corpora?: string[];
  /** Filters applied, as labels a person reads. */
  filters?: string[];
  hits?: number;
  latency_ms?: number;
  record_id?: string;
  title?: string;
  /** On an error: a fixed sentence, never provider or engine text. */
  message?: string;
  /** A search: the documents it kept, by title, at most eight. */
  found?: FoundRecord[];
  /** A verification: passages checked; `hits` is how many were kept. */
  checked?: number;
}

/** A document a search found, as a reader names it: never a passage. */
export interface FoundRecord {
  record_id: string;
  title: string;
  source?: string;
  published_at?: string;
  modality: "text" | "audio";
}

/** One sentence the agent chose to tell the reader about its next move: public text, never its reasoning. */
export interface NarrationData {
  text: string;
}

/** A passage the harness verified against the current Version's text. */
export interface CitationData {
  handle: number;
  record_id: string;
  version_id: string;
  corpus_id: string;
  part_key: string;
  /** Unicode code points into the Part's text, end excluded. */
  start: number;
  end: number;
  quote: string;
  title: string;
  published_at?: string;
  accepted_at?: string;
  source?: string;
  /** Photos and their captions never reach the model: no image citation. */
  modality: "text" | "audio";
  /**
   * Audio: the passage on the media timeline, present only when the server
   * derived it from the transcript's timed segments. Absent means unknown,
   * never zero: the transcript opens at the passage, with no seek.
   */
  start_ms?: number;
  end_ms?: number;
  verified: true;
}

export interface CaveatData {
  id: string;
  kind:
    | "abstention"
    | "low_confidence"
    | "degraded"
    | "excluded_corpora"
    | "unverified_dropped"
    | "unsupported_removed"
    | "media_withheld"
    | "budget_exhausted"
    | "provider_filtered";
  message: string;
  corpora?: string[];
  /** `excluded_corpora`: the fields those corpora lack; none means the agent may not read them. */
  fields?: string[];
  count?: number;
}

/** Where a citation points: its Record, the exact Version and Part, and the code points in it. A photo has no passage. */
export interface CitationAnchor {
  record: string;
  version: string;
  highlight?: { partKey: string; start: number; end: number; quote: string };
}

/**
 * A photo the harness found beside the answer (`data-images`). It was never
 * shown to the model and is never cited; its thumbnail is read through the
 * demo's authenticated part content route.
 */
export interface ImageData {
  record_id: string;
  version_id: string;
  corpus_id: string;
  part_key: string;
  media_type?: string;
  width?: number;
  height?: number;
  headline: string;
  caption: string;
  source?: string;
  created_at?: string;
}

/** A photo of `data-images` in the shape the Explorer's image viewer reads. */
export const imageItemOf = (image: ImageData): ImageItem => ({
  record_id: image.record_id,
  version_id: image.version_id,
  corpus_id: image.corpus_id,
  headline: image.headline,
  caption: image.caption,
  source: image.source || "",
  created_at: image.created_at || null,
  media: {
    part_key: image.part_key,
    media_type: image.media_type || "",
    ...(image.width ? { width: image.width } : {}),
    ...(image.height ? { height: image.height } : {}),
  },
});

export const anchorOf = (c: CitationData): CitationAnchor => ({
  record: c.record_id,
  version: c.version_id,
  highlight: { partKey: c.part_key, start: c.start, end: c.end, quote: c.quote },
});

/** The modalities the agent reads; photos and video never reach a hosted model. */
export type AgentModality = "text" | "audio";

/** The server's fixed refusal, sent with an `abstention` caveat and no citation. */
export const ABSTENTION_TEXT = "Je n’ai trouvé aucune source qui permette de répondre à cette question.";

export interface AgentMetadata {
  model?: string;
  mode?: AgentMode;
  usage?: {
    steps: number;
    total_tokens: number;
    input_tokens: number;
    output_tokens: number;
    usage_reported: boolean;
    tool_calls: number;
  };
}

export type ResearchUIMessage = UIMessage<
  AgentMetadata,
  { phase: PhaseData; step: StepData; narration: NarrationData; citation: CitationData; caveat: CaveatData; images: { items: ImageData[] }; spec: SpecPatchData },
  Record<string, never>
>;

/** What the Explorer hands the agent: its search and filters, as scope. */
export interface AgentHandoff {
  query: string;
  /** The corpora picked; none for every corpus. */
  corpora: string[];
  /** The Explorer's type of content; none for every type. */
  modality?: "text" | "audio" | "image";
  predicates: MetadataFilter[];
  /** The Explorer's own address, to go back to it as it was. */
  explorerParams: string;
  /** A label per predicate, in the same order. */
  labels: string[];
}

/** The scope the agent searches within, as chips the reader may remove. */
export interface AgentScope {
  corpora: string[];
  /** A photo scope is kept, shown as unsupported, and never sent or dropped. */
  modality?: "text" | "audio" | "image";
  predicates: Array<{ filter: MetadataFilter; label: string }>;
  explorerParams?: string;
}

/** The body the page adds to useChat's request. */
export function requestBody(model: string, mode: AgentMode, scope: AgentScope) {
  return {
    model,
    mode,
    ...(scope.corpora.length ? { corpora: scope.corpora } : {}),
    // Only narrows: the server refuses anything but text or audio (a photo
    // scope is stopped before sending, see unsupportedScope).
    ...(scope.modality === "text" || scope.modality === "audio" ? { modalities: [scope.modality] } : {}),
    ...(scope.predicates.length ? { predicates: scope.predicates.map((p) => p.filter) } : {}),
  };
}

/**
 * Whether two scopes send the same request: same corpora, type and filters.
 * A conversation only carries on within one scope; see AgentView.
 */
export const sameScope = (a: AgentScope, b: AgentScope) =>
  JSON.stringify(requestBody("", "fast", a)) === JSON.stringify(requestBody("", "fast", b));

export function scopeOfHandoff(handoff: AgentHandoff): AgentScope {
  return {
    corpora: handoff.corpora,
    modality: handoff.modality,
    predicates: handoff.predicates.map((filter, i) => ({ filter, label: handoff.labels[i] || filter.field })),
    explorerParams: handoff.explorerParams,
  };
}

/**
 * Why the agent cannot search this scope, or nothing: photos never reach a
 * hosted model, and the scope is not widened behind the reader's back.
 */
export function unsupportedScope(scope: Pick<AgentScope, "modality">) {
  return scope.modality === "image"
    ? "L’agent ne lit pas les photos. Retirez ce type de contenu pour interroger les textes et l’audio."
    : "";
}

const MODEL_KEY = "quivr.agent.model";

/** The model picked last in this browser if still offered, else the default. */
export function initialModel(session: AgentSession, storage: Pick<Storage, "getItem"> | undefined = globalThis.localStorage) {
  const offered = session.agent_models || [];
  let saved: string | null = null;
  try {
    saved = storage?.getItem(MODEL_KEY) ?? null;
  } catch {
    saved = null;
  }
  if (saved && offered.includes(saved)) return saved;
  if (session.agent_default_model && offered.includes(session.agent_default_model)) return session.agent_default_model;
  return offered[0] || session.agent_default_model || "";
}

export function saveModel(model: string, storage: Pick<Storage, "setItem"> | undefined = globalThis.localStorage) {
  try {
    storage?.setItem(MODEL_KEY, model);
  } catch {
    // Private browsing: the pick lasts this visit only.
  }
}

/** A model's name for the switcher: its deployment id, a little tidied. */
export function modelLabel(id: string) {
  return id.replace(/-latest$/, "").replace(/-\d{4}$/, "");
}

/**
 * The answer's `[n]` markers as Markdown links to `#cite-n`, for the handles
 * the harness verified only: an unknown number stays plain text, and a
 * marker already written as a link, or inside code, is left alone. The server
 * writes the markers of a claim as one adjacent series (`[1][3]`): each marker
 * of a series is a link. A marker followed by `(`, `:` or a `[` that opens
 * something other than another number (`[1][note]`) is a Markdown link or
 * reference the answer wrote itself, and stays as written.
 */
export function linkCitations(markdown: string, handles: ReadonlySet<number>, streaming = false) {
  let fenced = false;
  // While the answer streams, every marker links (a pending pill until its citation arrives),
  // and a marker cut by the end of a chunk (`[1`, `[12,`) waits for the next one.
  if (streaming) markdown = markdown.replace(/\[\d{0,3}(?:,\s*\d{0,3})*,?\s*$/u, "");
  return markdown
    .split("\n")
    .map((line) => {
      if (/^\s*(```|~~~)/.test(line)) {
        fenced = !fenced;
        return line;
      }
      if (fenced) return line;
      return line
        .split(/(`[^`]*`)/)
        .map((piece, i) =>
          i % 2
            ? piece
            : piece.replace(/\[(\d{1,3})\](?!\(|:|\[(?!\d{1,3}\]))/g, (marker, n: string) =>
                streaming || handles.has(Number(n)) ? `[${n}](#cite-${n})` : marker,
              ),
        )
        .join("");
    })
    .join("\n");
}

/** The handle a `#cite-n` link names, or undefined. */
export const citeHandle = (href: string | undefined) => {
  const match = /^#cite-(\d+)$/.exec(href || "");
  return match ? Number(match[1]) : undefined;
};

/**
 * Where to mark a citation in a Part's text as shown: the text is drawn
 * trimmed at its start, and offsets count Unicode code points (an emoji is
 * one). The span must hold exactly the quote; otherwise nothing is marked,
 * rather than another passage that happens to read the same.
 */
export function highlightRange(
  text: string,
  highlight: { start?: number; end?: number; quote?: string },
): [before: string, marked: string, after: string] | null {
  const points = Array.from(text);
  const lead = Array.from(text.slice(0, text.length - text.trimStart().length)).length;
  const shown = Array.from(text.trim());
  const { start, end, quote } = highlight;
  if (start === undefined || end === undefined || end <= start || start < lead || end > points.length) return null;
  const marked = points.slice(start, end).join("");
  if (quote !== undefined && marked !== quote && marked.trim() !== quote.trim()) return null;
  const from = Math.min(start - lead, shown.length);
  const to = Math.min(end - lead, shown.length);
  return to > from ? [shown.slice(0, from).join(""), shown.slice(from, to).join(""), shown.slice(to).join("")] : null;
}

/** "il y a 3 s"-free latency for a step badge: "420 ms", "1,2 s". */
export function latencyLabel(ms: number | undefined) {
  if (ms === undefined || !Number.isFinite(ms)) return "";
  return ms < 1000 ? `${Math.round(ms)} ms` : `${(ms / 1000).toLocaleString("fr-FR", { maximumFractionDigits: 1 })} s`;
}

/** "Audio · 1:05" style timestamp for an audio citation. */
export function clockLabel(ms: number) {
  const total = Math.max(0, Math.floor(ms / 1000));
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = String(total % 60).padStart(2, "0");
  return h ? `${h}:${String(m).padStart(2, "0")}:${s}` : `${m}:${s}`;
}
