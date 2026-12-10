// Verification of evidence before it can be cited: the Record is not withdrawn and
// the Version is its current one (one batched lookup), and the quote is the exact
// text of the Part at those offsets (a re-read of the engine's canonical text).
import { codePointLength, sliceCodePoints } from "./codepoints.ts";
import { transcriptTiming, type Timing } from "./timing.ts";
import type { Evidence } from "./ledger.ts";
import { McpToolError, type McpGateway } from "./mcp.ts";
import { asArray, asInt, asObject, asString } from "./util.ts";

/** Answers `POST /v0/records/lookup` for `items`; resolves its `items` array as the engine returned it. */
export type Lookup = (items: { record_id: string; version_id: string }[], signal: AbortSignal) => Promise<unknown[]>;

const LOOKUP_BATCH = 100;

/**
 * Splits evidence into what is current and not withdrawn, and what is not. A
 * record the lookup could not answer for is not verified, so it is dropped.
 */
export async function verifyCurrent(
  entries: Evidence[],
  lookup: Lookup,
  signal: AbortSignal,
): Promise<{ ok: Evidence[]; dropped: Evidence[] }> {
  const wanted = new Map<string, { record_id: string; version_id: string }>();
  for (const e of entries) wanted.set(`${e.record_id}\u0000${e.version_id}`, { record_id: e.record_id, version_id: e.version_id });
  const items = [...wanted.values()];
  const verdict = new Map<string, boolean>();
  for (let at = 0; at < items.length; at += LOOKUP_BATCH) {
    const batch = items.slice(at, at + LOOKUP_BATCH);
    let answers: unknown[] = [];
    try {
      answers = await lookup(batch, signal);
    } catch (error) {
      if (signal.aborted) throw error;
    }
    batch.forEach((item, position) => {
      const answer = asArray(answers).map(asObject).find((a) => a && asInt(a.index) === position) ?? asObject(answers[position]);
      const record = asObject(answer?.record);
      const current = asString(record?.current_version_id);
      verdict.set(
        `${item.record_id}\u0000${item.version_id}`,
        Boolean(record) && record?.withdrawn === false && current === item.version_id,
      );
    });
  }
  const ok: Evidence[] = [];
  const dropped: Evidence[] = [];
  for (const e of entries) (verdict.get(`${e.record_id}\u0000${e.version_id}`) ? ok : dropped).push(e);
  return { ok, dropped };
}

export interface Reread {
  /** The Part's text at the entry's offsets is exactly the quote, and the Version is current and not withdrawn. */
  ok: boolean;
  /** Audio only: the passage's playback timing from the canonical transcript segments, when they support it. */
  timing?: Timing;
}

/**
 * Re-reads the Part at the entry's offsets and compares the text code point for
 * code point. Offsets that do not exist in the Part, or text that differs, fail. For an
 * audio passage the same read also returns the transcript's timed segments, which give
 * its playback timing.
 */
export async function reread(entry: Evidence, mcp: McpGateway, signal: AbortSignal): Promise<Reread> {
  const length = entry.end - entry.start;
  if (length <= 0 || codePointLength(entry.quote) !== length) return { ok: false };
  let result;
  try {
    result = await mcp.call(
      "read_record",
      {
        record_id: entry.record_id,
        version_id: entry.version_id,
        part_keys: [entry.part_key],
        offset: entry.start,
        max_chars: length,
        ...(entry.modality === "audio" ? { include_extensions: true } : {}),
      },
      signal,
    );
  } catch (error) {
    if (signal.aborted) throw error;
    return { ok: false };
  }
  if (result.withdrawn !== false || result.is_current !== true) return { ok: false };
  const version = asObject(result.version);
  const parts = asArray(asObject(version?.manifest)?.parts).map(asObject);
  const part = parts.find((p) => asString(p?.key) === entry.part_key);
  const text = asString(asObject(part?.content)?.text);
  if (text === undefined || asInt(part?.window_start) !== entry.start) return { ok: false };
  if (sliceCodePoints(text, 0, length) !== entry.quote) return { ok: false };
  if (entry.modality !== "audio") return { ok: true };
  const timing = transcriptTiming(version?.extensions, entry.part_key, entry.start, entry.end, text);
  return timing ? { ok: true, timing } : { ok: true };
}

/** Whether the passage still reads as it was observed; see {@link reread}. */
export async function rereadMatches(entry: Evidence, mcp: McpGateway, signal: AbortSignal): Promise<boolean> {
  return (await reread(entry, mcp, signal)).ok;
}

/**
 * The corpus of each record, as the engine's lookup states it (`record.source.corpus_id`),
 * for hits that did not carry one. A record the lookup cannot place is absent.
 */
export async function corporaOf(
  items: { record_id: string; version_id: string }[],
  lookup: Lookup,
  signal: AbortSignal,
): Promise<Map<string, string>> {
  const unique = [...new Map(items.map((i) => [`${i.record_id}\u0000${i.version_id}`, i])).values()];
  const placed = new Map<string, string>();
  for (let at = 0; at < unique.length; at += LOOKUP_BATCH) {
    const batch = unique.slice(at, at + LOOKUP_BATCH);
    let answers: unknown[] = [];
    try {
      answers = await lookup(batch, signal);
    } catch (error) {
      if (signal.aborted) throw error;
    }
    batch.forEach((item, position) => {
      const answer = asArray(answers).map(asObject).find((a) => a && asInt(a.index) === position) ?? asObject(answers[position]);
      const corpus = asString(asObject(asObject(answer?.record)?.source)?.corpus_id);
      if (corpus) placed.set(item.record_id, corpus);
    });
  }
  return placed;
}

/**
 * The corpora the agent's read key reaches, from the engine's own `list_corpora`; undefined when
 * the engine cannot say (the turn then relies on each call's own refusal). Asking once, first,
 * lets a corpus the key cannot read be reported and left out instead of failing every search
 * that names it, since the engine refuses an unauthorized corpus rather than skipping it.
 */
export async function reachableCorpora(mcp: McpGateway, signal: AbortSignal): Promise<Set<string> | undefined> {
  const ids = new Set<string>();
  let cursor: string | undefined;
  for (let page = 0; page < 20; page++) {
    let result;
    try {
      result = await mcp.call("list_corpora", cursor ? { page_cursor: cursor } : {}, signal);
    } catch (error) {
      if (signal.aborted || !(error instanceof McpToolError)) throw error;
      return undefined;
    }
    for (const item of asArray(result.items)) {
      const id = asString(asObject(item)?.corpus_id);
      if (id) ids.add(id);
    }
    cursor = asString(result.next_page_cursor);
    if (!cursor) return ids;
  }
  return undefined;
}
