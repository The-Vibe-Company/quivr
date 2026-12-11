// The wire contract of the documentary research agent: the shapes the browser
// and the evaluator read from `GET /demo/session` and `POST /demo/agent/stream`.
//
// Types and constants only, no runtime code: the browser imports it with
// `import type`, so it adds nothing to a bundle.
//
// What never crosses this contract, in any payload, persistence or log line:
//   - the model's private reasoning (no `reasoning-*` chunk is ever written);
//   - raw tool arguments or results (no `tool-*` chunk is ever written; a
//     search or a read is reported as a sanitized `data-step` summary, and
//     what the model says of its next move as a sanitized `data-narration`);
//   - evidence from photos or their captions to the model (see `media_withheld`):
//     a photo the harness finds is shown to the browser beside the answer
//     (`data-images`), never to the model, and never cited;
//   - API keys, the model endpoint or provider error text.
import type { UIMessage } from "ai";

export const AGENT_MODES = ["fast", "deep"] as const;
export type AgentMode = (typeof AGENT_MODES)[number];

/** Ordered phases of one turn. `scope` and `verify` may be skipped in `fast` mode. */
export const AGENT_PHASES = ["scope", "search", "read", "verify", "synthesize"] as const;
export type AgentPhase = (typeof AGENT_PHASES)[number];

/** The modalities the agent can read. Photos and video are never offered to a hosted model. */
export const AGENT_MODALITIES = ["text", "audio"] as const;
export type AgentModality = (typeof AGENT_MODALITIES)[number];

/**
 * The answer the server writes whenever there is nothing verified to answer from. It is
 * the server's, not the model's: it is the same sentence whatever the model, the language
 * of the question or any wording the question asks for, so a client or an evaluator can
 * recognise a refusal by this text and by the `abstention` caveat that comes with it.
 */
export const ABSTENTION_TEXT = "Je n’ai trouvé aucune source qui permette de répondre à cette question.";

/**
 * The server's fixed outcome when the model provider's safety filter refused the request, sent with a `provider_filtered`
 * caveat. It says what happened and no more: not which part of the request the filter objected to, and never the provider's
 * words. It is not the abstention (sources were not judged) and not a transient failure (asking again is the reader's choice).
 */
export const FILTERED_TEXT = "Le fournisseur du modèle a refusé de traiter cette demande au titre de ses filtres de sécurité. Aucune réponse n’a été produite.";

/** Limits the server enforces on a request; a breach answers HTTP 400/413 `{ error }`. */
export const AGENT_REQUEST_LIMITS = {
  maxMessages: 24,
  maxTextChars: 8000,
  maxCorpora: 16,
  maxPredicates: 16,
} as const;

// ── GET /demo/session ────────────────────────────────────────────────────────

/**
 * The session fields the agent adds. Always present: with the agent off they
 * are `false`, `[]` and `""`, so a client needs no optional chaining.
 * `agent_default_model` is always a member of `agent_models` when enabled.
 */
export interface AgentSessionFields {
  agent_enabled: boolean;
  agent_models: string[];
  agent_default_model: string;
}
export interface AgentSession extends AgentSessionFields {
  corpus_id: string;
  name: string;
}

// ── POST /demo/agent/stream: request ─────────────────────────────────────────

/** A metadata predicate, exactly as `?metadata=` takes it on `/demo/explore`
 * and as the engine's `filter.metadata` takes it. At least one of `any_of`,
 * `gte`, `lte`; at most one predicate per field; dates are RFC 3339 with an offset. */
export interface MetadataFilter {
  field: string;
  any_of?: (string | number | boolean)[];
  gte?: string;
  lte?: string;
}

/**
 * The JSON body `DefaultChatTransport` posts. `messages` is the whole
 * conversation. Only the `text` parts of `user` and `assistant` messages are
 * read: every other part (`data-*`, `reasoning`, `tool-*`, `source-*`, `file`)
 * is ignored, and `[n]` citation handles in earlier assistant text are
 * dropped because a handle only means something inside its own turn. The last
 * message must be from the user.
 */
export interface AgentRequestBody {
  id?: string;
  messages: ResearchUIMessage[];
  trigger?: "submit-message" | "regenerate-message";
  messageId?: string;
  /** Must be a member of `agent_models`; omitted means `agent_default_model`. Unlisted: 400. */
  model?: string;
  /** Default `fast`. */
  mode?: AgentMode;
  /** Corpus ids to search. Intersected with the corpora the demo may read; omitted means all of them. */
  corpora?: string[];
  /** Filters every search of the turn must satisfy; the model cannot remove them. */
  predicates?: MetadataFilter[];
  /**
   * Narrows the turn to text, or to audio; omitted means both. It can only narrow:
   * a value other than `text` or `audio` (a photo, for instance) is refused with 400 rather
   * than ignored, so a modality carried from elsewhere cannot silently widen the search.
   */
  modalities?: AgentModality[];
}

// ── POST /demo/agent/stream: response (AI SDK v6 UIMessageStream over SSE) ───

/** Aggregate counters of one turn: public numbers, never content. */
export interface AgentUsage {
  /** Completed model generation steps (one per call to the model). */
  steps: number;
  /** Input + output tokens summed over the completed steps the provider reported. */
  total_tokens: number;
  input_tokens: number;
  output_tokens: number;
  /** False when a provider omitted usage for at least one step; the sums are then lower bounds. */
  usage_reported: boolean;
  /** Calls to the engine's read tools, all steps. */
  tool_calls: number;
}

/**
 * `start` carries `{ model, mode }`; the last `message-metadata` chunk before
 * `finish` adds `usage`.
 */
export interface AgentMessageMetadata {
  model: string;
  mode: AgentMode;
  usage?: AgentUsage;
}

/** `data-phase`, id = the phase, so a later chunk of the same id replaces it. */
export interface PhaseData {
  phase: AgentPhase;
  status: "active" | "done";
}

/**
 * `data-step`, id = the step id, so `running` is replaced by `done`/`error`.
 * A sanitized summary of one read-tool call: what was asked, how much came
 * back, never what came back.
 */
export interface StepData {
  kind: "facets" | "search" | "read" | "lookup";
  status: "running" | "done" | "error";
  /** `search` only: the query the model chose. */
  query?: string;
  mode?: "lexical" | "semantic" | "hybrid";
  /** Corpus ids the call was fenced to. */
  corpora?: string[];
  /** Filter labels in the interface's words, French: `Langue : français`, `Date de publication : depuis le 2026-01-01`. */
  filters?: string[];
  /** `search`: passages kept for the model. `facets`: fields counted. */
  hits?: number;
  latency_ms?: number;
  /** `read` and `lookup`. */
  record_id?: string;
  title?: string;
  /** `status: "error"` only: a fixed French sentence, never provider or engine text. */
  message?: string;
  /**
   * `search`, `done`: the documents whose passages were kept for the model, at most
   * {@link MAX_FOUND_PER_STEP}, in the engine's order, one per Record. Titles and public
   * metadata only, never a passage: photos and their captions are not among them.
   */
  found?: FoundRecord[];
  /** `lookup`, `done`: passages checked; `hits` is how many of them were kept. */
  checked?: number;
}

/** At most this many documents are listed on one search step. */
export const MAX_FOUND_PER_STEP = 8;

/** A document a search found, as a reader would name it. */
export interface FoundRecord {
  record_id: string;
  title: string;
  source?: string;
  published_at?: string;
  modality: "text" | "audio";
}

/** At most this many code points of one narration line, and this many lines per turn. */
export const NARRATION_LIMITS = { codePoints: 180, perTurn: 24 } as const;

/**
 * `data-narration`, id = `n<k>`. One short sentence the model chose to tell the reader about
 * its next research move, through the optional `annoncer` tool: public answer text, not its
 * reasoning. The server drops a line that carries a handle, an identifier, a nonce or framed
 * evidence, strips Markdown and HTML, and caps it at {@link NARRATION_LIMITS}. When the model
 * says nothing for a move, the server writes its own line from what the step shows (the query,
 * a title, counts), so each search, read, verification and answer is told.
 */
export interface NarrationData {
  text: string;
}

/**
 * `data-citation`, id = `c<handle>`. Only verified citations are sent: the
 * quote was re-read from the Part's canonical text and the Record version
 * was current and not withdrawn when the answer was checked. The model never
 * supplies offsets or quotes; they come from the observed evidence.
 */
export interface CitationData {
  /** 1-based, unique within the message. The answer cites it as `[handle]`. */
  handle: number;
  record_id: string;
  version_id: string;
  corpus_id: string;
  part_key: string;
  /** Half-open `[start, end)` range of Unicode code points in the Part's text. */
  start: number;
  end: number;
  /** Exactly the code points `[start, end)` of the Part's text. */
  quote: string;
  title: string;
  published_at?: string;
  accepted_at?: string;
  source?: string;
  /** Photos and their captions are never sent to the model, so there is no image citation. */
  modality: "text" | "audio";
  /**
   * `audio` only: the passage on the media timeline, in milliseconds, derived from the
   * transcript's own timed segments over exactly `[start, end)` and checked against the
   * Part's text. Present only when that derivation succeeded; absent means the timing is
   * unavailable, never that the passage starts at zero. The same rule holds for a passage
   * found by a search and one reached by expanding a read.
   */
  start_ms?: number;
  end_ms?: number;
  /**
   * Always true on the wire. It states provenance, not entailment: the passage exists, is the current
   * Version, is not withdrawn, and its text at `[start, end)` is exactly `quote`. It does not say that the
   * claim carrying the marker follows from the passage; that is for an evaluation to judge. A citation that
   * fails verification is dropped and reported as a caveat.
   */
  verified: true;
}

export const CAVEAT_KINDS = [
  "abstention",
  "low_confidence",
  "degraded",
  "excluded_corpora",
  "unverified_dropped",
  "unsupported_removed",
  "media_withheld",
  "budget_exhausted",
  "provider_filtered",
] as const;
export type CaveatKind = (typeof CAVEAT_KINDS)[number];

/**
 * `data-caveat`, id = the caveat id. Facts the reader needs next to the
 * answer. `id` is `<kind>` or `<kind>:<discriminator>` and is stable for the
 * same cause, so repeated causes reconcile into one part.
 */
export interface CaveatData {
  id: string;
  kind: CaveatKind;
  /** A fixed French sentence. */
  message: string;
  /** `excluded_corpora`, `degraded`: the corpus ids concerned, sorted. */
  corpora?: string[];
  /**
   * `excluded_corpora`: the metadata fields those corpora lack, or none when the corpora
   * were left out because the agent's read key does not reach them. `degraded`: the engine's reasons.
   */
  fields?: string[];
  /**
   * How many were left out. `unverified_dropped`: passages that failed verification. `media_withheld`: results.
   * `unsupported_removed`: claims, where a claim is one sentence or one list item of the model's answer, read as
   * rendered Markdown (a list number or emphasis is not content), that carried no verified citation of its own: two uncited sentences are 2, a stretch of three sentences under
   * one marker is 2 (the sentence the marker ends is kept), and a bare marker with no claim counts nothing.
   */
  count?: number;
}

/**
 * One photo of `data-images`. The harness, not the model, searched for it with the user's
 * question over the turn's corpora and predicates: no pixel, caption or field of it is sent to
 * the model, and the answer never cites it. The browser reads its thumbnail through the demo's
 * authenticated part content route, never from a storage URL.
 */
export interface ImageData {
  record_id: string;
  version_id: string;
  corpus_id: string;
  /** The image Part: `/demo/explore/records/<record_id>/versions/<version_id>/parts/<part_key>/content?variant=thumbnail`. */
  part_key: string;
  media_type?: string;
  width?: number;
  height?: number;
  headline: string;
  caption: string;
  source?: string;
  /** RFC 3339, when the engine knows it. */
  created_at?: string;
}

/**
 * `data-images`, id = `images`, written once after the citations and only when at least one
 * photo of the turn's scope matched convincingly and fits the question (at most {@link MAX_TURN_IMAGES}). Absent, there is no photo to show.
 */
export interface ImagesData {
  items: ImageData[];
}
export const MAX_TURN_IMAGES = 8;

/**
 * `data-spec`: the answer's visual view as json-render SpecStream, one RFC 6902 JSON Patch per part (no id: parts
 * accumulate), as `@json-render/react`'s `useJsonRenderMessage` reads them. The patches are the harness's, never the
 * model's: they take the browser from one verified spec to the next (catalog and rules in src/lib/viewCatalog.ts), and
 * empty the spec to withdraw a view when the answer has no cited claim.
 */
export type { SpecPatchData } from "../src/lib/viewCatalog.ts";
import type { SpecPatchData } from "../src/lib/viewCatalog.ts";

export interface ResearchDataParts {
  phase: PhaseData;
  step: StepData;
  citation: CitationData;
  caveat: CaveatData;
  images: ImagesData;
  spec: SpecPatchData;
  narration: NarrationData;
  [key: string]: unknown;
}

/**
 * The message `useChat<ResearchUIMessage>()` holds. Parts a browser sees:
 * `text`, `data-phase`, `data-step`, `data-narration`, `data-citation`, `data-caveat`, `data-images`,
 * `data-spec` and `source-document` (one per cited Record version, `sourceId` =
 * `<record_id>@<version_id>`; `data-citation` is authoritative). Nothing else:
 * the server writes no `start-step`/`finish-step`, so no `step-start` part either.
 */
export type ResearchUIMessage = UIMessage<AgentMessageMetadata, ResearchDataParts, Record<string, never>>;

/** Pre-stream failures: JSON `{ error: string }` with these statuses. */
export const AGENT_HTTP_ERRORS = {
  400: "bad request, or a model that is not in agent_models",
  401: "not signed in",
  403: "cross-origin request",
  413: "body too large",
  415: "body is not JSON",
  429: "the per-instance concurrency limit is reached; Retry-After is set",
  503: "the agent is disabled or the server is draining",
} as const;
