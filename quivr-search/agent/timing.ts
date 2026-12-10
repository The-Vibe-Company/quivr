// Playback timing of an audio passage, from the transcript's own timed segments.
//
// The audio transcript plugin records, for each segment, the code point range it covers in
// a Part's text and the milliseconds it spans. A passage is timed only from segments that
// overlap its exact `[start, end)` range, and only when the segments agree with the
// Part's text. Anything less returns nothing: a missing timing is honest, a guessed one
// would play the wrong second.
import { sliceCodePoints } from "./codepoints.ts";
import { asArray, asInt, asObject, asString } from "./util.ts";

/** The extension namespace the audio transcript plugin writes its timed segments under. */
export const TRANSCRIPT_NAMESPACE = "audio-transcribe.transcript";

export interface Timing {
  start_ms: number;
  end_ms: number;
}

/**
 * @param extensions the Version's extensions, as `read_record` returns them with `include_extensions`
 * @param window the text of the Part from code point `start` to `end`, as the engine returned it
 */
export function transcriptTiming(extensions: unknown, partKey: string, start: number, end: number, window: string): Timing | undefined {
  const data = asObject(asObject(asObject(extensions)?.[TRANSCRIPT_NAMESPACE])?.data);
  const overlapping = [];
  for (const raw of asArray(data?.segments)) {
    const segment = asObject(raw);
    if (!segment || asString(segment.part_key) !== partKey) continue;
    const [from, to, startMs, endMs] = [asInt(segment.start_rune), asInt(segment.end_rune), asInt(segment.start_ms), asInt(segment.end_ms)];
    if (from === undefined || to === undefined || startMs === undefined || endMs === undefined || from >= to || startMs > endMs) continue;
    if (from < end && to > start) overlapping.push({ from, to, startMs, endMs, text: asString(segment.text) });
  }
  if (!overlapping.length) return undefined;
  // A segment wholly inside the passage must say what the Part says there.
  for (const s of overlapping) {
    if (s.from >= start && s.to <= end && s.text !== undefined && s.text.trim() !== sliceCodePoints(window, s.from - start, s.to - start).trim()) return undefined;
  }
  return { start_ms: Math.min(...overlapping.map((s) => s.startMs)), end_ms: Math.max(...overlapping.map((s) => s.endMs)) };
}
