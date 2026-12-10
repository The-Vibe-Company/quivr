// A complete, valid turn of `POST /demo/agent/stream`, as the chunks the server
// writes (each one an SSE `data:` line, then `data: [DONE]`).
//
// It is the reference for browsers and evaluators: neutral data, one verified
// citation whose quote holds an accent and a character outside the Basic
// Multilingual Plane, so UTF-16 offsets would be wrong by one.
import type { UIMessageChunk } from "ai";
import type { AgentMessageMetadata, ResearchDataParts } from "./contract.ts";

export type SampleChunk = UIMessageChunk<AgentMessageMetadata, ResearchDataParts>;

/** The canonical text of Part `body`. Offsets below count its Unicode code points. */
export const SAMPLE_PART_TEXT =
  "Chronique des travaux.\n\nLe pont à haubans a ouvert le 3 mars 2025 🌉 après deux ans de chantier.\n\nLes riverains ont salué l’ouverture.";

/** `[24, 95)` is 71 code points (72 UTF-16 units: the bridge emoji is one code point, two units). */
export const SAMPLE_CITATION = { start: 24, end: 95 } as const;

const metadata: AgentMessageMetadata = { model: "model-a", mode: "fast" };

export const SAMPLE_TURN_CHUNKS: SampleChunk[] = [
  { type: "start", messageId: "msg_1", messageMetadata: metadata },
  { type: "start-step" },
  { type: "data-phase", id: "search", data: { phase: "search", status: "active" } },
  {
    type: "data-step",
    id: "s1",
    data: {
      kind: "search",
      status: "running",
      query: "ouverture du pont à haubans",
      mode: "hybrid",
      corpora: ["crp_01"],
      filters: ["published_at ≥ 2025-01-01"],
    },
  },
  {
    type: "data-step",
    id: "s1",
    data: {
      kind: "search",
      status: "done",
      query: "ouverture du pont à haubans",
      mode: "hybrid",
      corpora: ["crp_01"],
      filters: ["published_at ≥ 2025-01-01"],
      hits: 3,
      latency_ms: 412,
    },
  },
  { type: "data-phase", id: "search", data: { phase: "search", status: "done" } },
  { type: "data-phase", id: "verify", data: { phase: "verify", status: "active" } },
  { type: "data-phase", id: "verify", data: { phase: "verify", status: "done" } },
  { type: "data-phase", id: "synthesize", data: { phase: "synthesize", status: "active" } },
  { type: "text-start", id: "t1" },
  { type: "text-delta", id: "t1", delta: "Le pont a ouvert le 3 mars 2025 [1]." },
  { type: "text-end", id: "t1" },
  {
    type: "data-citation",
    id: "c1",
    data: {
      handle: 1,
      record_id: "rec_01",
      version_id: "ver_01",
      corpus_id: "crp_01",
      part_key: "body",
      start: SAMPLE_CITATION.start,
      end: SAMPLE_CITATION.end,
      quote: "Le pont à haubans a ouvert le 3 mars 2025 🌉 après deux ans de chantier.",
      title: "Chronique des travaux",
      published_at: "2025-03-03T08:00:00Z",
      source: "chronique-locale",
      modality: "text",
      verified: true,
    },
  },
  { type: "source-document", sourceId: "rec_01@ver_01", mediaType: "text/plain", title: "Chronique des travaux" },
  {
    type: "data-caveat",
    id: "excluded_corpora",
    data: {
      id: "excluded_corpora",
      kind: "excluded_corpora",
      message: "Un corpus n’a pas de date de publication et n’a pas été interrogé.",
      corpora: ["crp_02"],
      fields: ["metadata.published_at"],
    },
  },
  { type: "data-phase", id: "synthesize", data: { phase: "synthesize", status: "done" } },
  { type: "finish-step" },
  {
    type: "message-metadata",
    messageMetadata: {
      ...metadata,
      usage: {
        steps: 2,
        total_tokens: 1873,
        input_tokens: 1610,
        output_tokens: 263,
        usage_reported: true,
        tool_calls: 1,
      },
    },
  },
  { type: "finish", finishReason: "stop" },
];

/** The turn as the wire carries it: `data: <json>\n\n` per chunk, then `data: [DONE]\n\n`. */
export function sampleTurnSse(chunks: SampleChunk[] = SAMPLE_TURN_CHUNKS): string {
  return chunks.map((c) => `data: ${JSON.stringify(c)}\n\n`).join("") + "data: [DONE]\n\n";
}
