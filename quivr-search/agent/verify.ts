// Verification of evidence before it can be cited: the Record is not withdrawn and
// the Version is its current one (one batched lookup), and the quote is the exact
// text of the Part at those offsets (a re-read of the engine's canonical text).
import { codePointLength, sliceCodePoints } from "./codepoints.ts";
import type { Evidence } from "./ledger.ts";
import type { McpGateway } from "./mcp.ts";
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

/**
 * Re-reads the Part at the entry's offsets and compares the text code point for
 * code point. Offsets that do not exist in the Part, or text that differs, fail.
 */
export async function rereadMatches(entry: Evidence, mcp: McpGateway, signal: AbortSignal): Promise<boolean> {
  const length = entry.end - entry.start;
  if (length <= 0 || codePointLength(entry.quote) !== length) return false;
  let result;
  try {
    result = await mcp.call(
      "read_record",
      { record_id: entry.record_id, version_id: entry.version_id, part_keys: [entry.part_key], offset: entry.start, max_chars: length },
      signal,
    );
  } catch (error) {
    if (signal.aborted) throw error;
    return false;
  }
  if (result.withdrawn !== false || result.is_current !== true) return false;
  const parts = asArray(asObject(asObject(result.version)?.manifest)?.parts).map(asObject);
  const part = parts.find((p) => asString(p?.key) === entry.part_key);
  const text = asString(asObject(part?.content)?.text);
  if (text === undefined || asInt(part?.window_start) !== entry.start) return false;
  return sliceCodePoints(text, 0, length) === entry.quote;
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
