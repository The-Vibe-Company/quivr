// Verification of evidence before it can be cited: the Record is not withdrawn and
// the Version is its current one (one batched lookup), and the quote is the exact
// text of the Part at those offsets (a re-read of the engine's canonical text).
import { codePointLength, sliceCodePoints } from "./codepoints.ts";
import { transcriptTiming } from "./timing.ts";
import type { Evidence } from "./ledger.ts";
import { McpToolError, type McpGateway } from "./mcp.ts";
import { lookupOutcomeOf, type CurrentStats, type PassageStats, type PassageDrop } from "./diag.ts";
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
  stats?: CurrentStats,
): Promise<{ ok: Evidence[]; dropped: Evidence[] }> {
  const wanted = new Map<string, { record_id: string; version_id: string }>();
  for (const e of entries) wanted.set(`${e.record_id}\u0000${e.version_id}`, { record_id: e.record_id, version_id: e.version_id });
  const items = [...wanted.values()];
  const verdict = new Map<string, boolean>();
  for (let at = 0; at < items.length; at += LOOKUP_BATCH) {
    const batch = items.slice(at, at + LOOKUP_BATCH);
    let answers: unknown[] = [];
    const began = stats ? Date.now() : 0;
    try {
      answers = await lookup(batch, signal);
      if (stats) {
        if (stats.outcome === "not_run") stats.outcome = "ok";
        stats.response_bytes += JSON.stringify(answers).length;
      }
    } catch (error) {
      if (signal.aborted) throw error;
      if (stats) Object.assign(stats, lookupOutcomeOf(error));
    }
    if (stats) {
      stats.latency_ms += Date.now() - began;
      stats.items += batch.length;
    }
    batch.forEach((item, position) => {
      const answer = asArray(answers).map(asObject).find((a) => a && asInt(a.index) === position) ?? asObject(answers[position]);
      const record = asObject(answer?.record);
      const current = asString(record?.current_version_id);
      const good = Boolean(record) && record?.withdrawn === false && current === item.version_id;
      verdict.set(`${item.record_id}\u0000${item.version_id}`, good);
      if (stats) {
        if (answer) stats.answered++;
        if (good) stats.ok++;
        else if (!answer) stats.dropped_by.no_answer++;
        else if (!record) stats.dropped_by.no_record++;
        else if (record.withdrawn === true) stats.dropped_by.withdrawn++;
        else if (record.withdrawn !== false) stats.dropped_by.malformed++;
        else stats.dropped_by.stale_version++;
      }
    });
  }
  const ok: Evidence[] = [];
  const dropped: Evidence[] = [];
  for (const e of entries) (verdict.get(`${e.record_id}\u0000${e.version_id}`) ? ok : dropped).push(e);
  return { ok, dropped };
}

/** The most code points one verification read covers; passages further apart than this are read separately. */
const VERIFY_WINDOW = 6000;
/** Verification reads in flight at once. */
const VERIFY_PARALLEL = 4;

interface VerifyWindow {
  record_id: string;
  version_id: string;
  part_key: string;
  start: number;
  end: number;
  entries: Evidence[];
}

/** Passages grouped by Part, and each Part's passages into reads of bounded width. */
function windowsOf(entries: Evidence[]): VerifyWindow[] {
  const byPart = new Map<string, Evidence[]>();
  for (const e of entries) {
    const key = `${e.record_id}\u0000${e.version_id}\u0000${e.part_key}`;
    byPart.set(key, [...(byPart.get(key) ?? []), e]);
  }
  const windows: VerifyWindow[] = [];
  for (const group of byPart.values()) {
    let current: VerifyWindow | undefined;
    for (const e of [...group].sort((a, b) => a.start - b.start)) {
      if (!current || e.end - current.start > VERIFY_WINDOW) {
        current = { record_id: e.record_id, version_id: e.version_id, part_key: e.part_key, start: e.start, end: e.end, entries: [] };
        windows.push(current);
      }
      current.end = Math.max(current.end, e.end);
      current.entries.push(e);
    }
  }
  return windows;
}

/**
 * Checks every passage against the engine's canonical text before anything may cite it: the Version is
 * current and not withdrawn, and the Part's text at the passage's offsets is, code point for code point,
 * the quote. Passages of one Part are checked from one window read. An audio passage also gets its
 * playback timing from the transcript's timed segments, or none when they cannot support it.
 * Only what passes is returned, so a handle the model is given is a handle that was verified.
 */
export async function verifyPassages(entries: Evidence[], mcp: McpGateway, signal: AbortSignal, stats?: PassageStats): Promise<{ ok: Evidence[]; dropped: Evidence[] }> {
  const verdict = new Map<Evidence, Evidence | undefined>();
  const why = new Map<Evidence, PassageDrop>();
  const windows = windowsOf(entries.filter((e) => e.end > e.start && codePointLength(e.quote) === e.end - e.start));
  const lose = (w: VerifyWindow, reason: PassageDrop): void => {
    for (const e of w.entries) why.set(e, reason);
  };
  const check = async (w: VerifyWindow): Promise<void> => {
    let result;
    try {
      result = await mcp.call(
        "read_record",
        {
          record_id: w.record_id,
          version_id: w.version_id,
          part_keys: [w.part_key],
          offset: w.start,
          max_chars: w.end - w.start,
          ...(w.entries.some((e) => e.modality === "audio") ? { include_extensions: true } : {}),
        },
        signal,
      );
    } catch (error) {
      if (signal.aborted) throw error;
      lose(w, "read_error");
      return;
    }
    if (result.withdrawn !== false || result.is_current !== true) return lose(w, "withdrawn_or_stale");
    const version = asObject(result.version);
    const part = asArray(asObject(version?.manifest)?.parts).map(asObject).find((p) => asString(p?.key) === w.part_key);
    const text = asString(asObject(part?.content)?.text);
    if (text === undefined) return lose(w, "no_text");
    if (asInt(part?.window_start) !== w.start) return lose(w, "window_start_mismatch");
    for (const e of w.entries) {
      const canonical = sliceCodePoints(text, e.start - w.start, e.end - w.start);
      if (canonical !== e.quote) {
        why.set(e, "text_mismatch");
        continue;
      }
      const { start_ms: _start, end_ms: _end, ...rest } = e;
      const timing = e.modality === "audio" ? transcriptTiming(version?.extensions, e.part_key, e.start, e.end, canonical) : undefined;
      verdict.set(e, timing ? { ...rest, ...timing } : rest);
    }
  };
  // A small pool: a turn that offers many passages does not open that many connections.
  const queue = [...windows];
  await Promise.all(Array.from({ length: Math.min(VERIFY_PARALLEL, queue.length) }, async () => {
    for (let w = queue.shift(); w; w = queue.shift()) await check(w);
  }));
  const ok: Evidence[] = [];
  const dropped: Evidence[] = [];
  for (const e of entries) {
    const verified = verdict.get(e);
    if (verified) ok.push(verified);
    else {
      dropped.push(e);
      if (stats) stats.dropped_by[why.get(e) ?? "malformed_range"]++;
    }
  }
  if (stats) Object.assign(stats, { entries: entries.length, windows: windows.length, ok: ok.length });
  return { ok, dropped };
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
