// The Evidence Ledger: every passage the model may cite, with a handle the
// server assigned. Handles, offsets and quotes come from what the engine
// returned, never from the model: the model only names a handle.
import { sliceCodePoints } from "./codepoints.ts";
import type { CitationData } from "./contract.ts";

export interface Evidence {
  handle: number;
  record_id: string;
  version_id: string;
  corpus_id: string;
  part_key: string;
  start: number;
  end: number;
  quote: string;
  title: string;
  published_at?: string;
  accepted_at?: string;
  source?: string;
  modality: "text" | "audio";
  start_ms?: number;
  end_ms?: number;
  /** The engine marked this hit as a guess, not as evidence. */
  low_confidence?: boolean;
}

export type NewEvidence = Omit<Evidence, "handle">;

export class EvidenceLedger {
  #entries = new Map<number, Evidence>();
  #byKey = new Map<string, number>();
  #next = 1;

  /** Records a passage and returns its handle; the same passage keeps the same handle. */
  add(item: NewEvidence): Evidence {
    const key = `${item.record_id}\u0000${item.version_id}\u0000${item.part_key}\u0000${item.start}\u0000${item.end}`;
    const known = this.#byKey.get(key);
    if (known !== undefined) {
      const entry = this.#entries.get(known) as Evidence;
      // A hit seen again keeps its strongest label: confident beats a guess.
      if (entry.low_confidence && !item.low_confidence) delete entry.low_confidence;
      return entry;
    }
    const entry: Evidence = { ...item, handle: this.#next++ };
    this.#entries.set(entry.handle, entry);
    this.#byKey.set(key, entry.handle);
    return entry;
  }

  get(handle: number): Evidence | undefined {
    return this.#entries.get(handle);
  }

  all(): Evidence[] {
    return [...this.#entries.values()];
  }

  /** Removes passages the verifier rejected, so the model is not offered them again. */
  remove(handles: Iterable<number>): void {
    for (const handle of handles) this.#entries.delete(handle);
  }

  get size(): number {
    return this.#entries.size;
  }
}

/** The wire shape of a verified citation. */
export function citationOf(e: Evidence): CitationData {
  return {
    handle: e.handle,
    record_id: e.record_id,
    version_id: e.version_id,
    corpus_id: e.corpus_id,
    part_key: e.part_key,
    start: e.start,
    end: e.end,
    quote: e.quote,
    title: e.title,
    ...(e.published_at ? { published_at: e.published_at } : {}),
    ...(e.accepted_at ? { accepted_at: e.accepted_at } : {}),
    ...(e.source ? { source: e.source } : {}),
    modality: e.modality,
    ...(e.start_ms !== undefined ? { start_ms: e.start_ms } : {}),
    ...(e.end_ms !== undefined ? { end_ms: e.end_ms } : {}),
    verified: true,
  };
}

// Text that imitates the evidence delimiter cannot close a block early: the
// nonce is unknown to whoever wrote the document, and lookalikes are defanged.
const DELIMITER = /<(\/?)\s*quivr_evidence/giu;
const defang = (text: string): string => text.replace(DELIMITER, "‹$1quivr_evidence");

/** A title as a line of text: delimiter lookalikes defanged, whitespace collapsed, bounded. */
export const plainTitle = (title: string): string => sliceCodePoints(defang(title).replace(/\s+/gu, " "), 0, 160);

/**
 * Where to read around a passage, as `read_record` takes it. The research tools frame nothing else of a
 * document, so this is how a model can name one: it copies these fields and invents none. Only a locator
 * the tool would accept is shown.
 */
export function readLocator(e: Evidence): string | undefined {
  if ([e.record_id, e.version_id, e.part_key].some((id) => id.length < 1 || id.length > 200)) return undefined;
  return JSON.stringify({ record_id: e.record_id, version_id: e.version_id, part_key: e.part_key, around_offset: e.start });
}

/**
 * One passage as the model reads it: a handle, its provenance, and the text inside nonce-tagged delimiters.
 * `locator` adds the read locator to the head, outside the delimiters, for the tools that let the model read on;
 * the answer's own evidence is framed without it.
 */
export function frameEvidence(e: Evidence, nonce: string, options: { locator?: boolean } = {}): string {
  const meta = [e.published_at ? `publié ${e.published_at.slice(0, 10)}` : "", e.source ?? "", e.modality === "audio" ? "audio" : ""]
    .filter(Boolean)
    .join(", ");
  const guess = e.low_confidence ? " (supposition du moteur, pas une preuve)" : "";
  const locator = options.locator ? readLocator(e) : undefined;
  const head = `[${e.handle}] ${plainTitle(e.title)}${meta ? ` (${defang(meta)})` : ""}${guess}${locator ? ` · lecture : ${defang(locator)}` : ""}`;
  return `${head}\n<quivr_evidence nonce="${nonce}">${defang(e.quote)}</quivr_evidence>`;
}
