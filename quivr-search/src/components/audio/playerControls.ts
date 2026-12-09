// The audio player's pure controls: which key does what, where a pointer on
// the scrub bar lands, and what each transcript row draws. No DOM, no React,
// so the unit tests read them directly.
import { overlaps, SPEAKER_TONES, type Transcript } from "../../lib/audio.ts";

/** ← and → step this far back and forward through the recording. */
export const KEY_SKIP_MS = 5_000;
/** Page Up and Page Down on the scrub bar step this far. */
export const PAGE_SKIP_MS = 60_000;

/** The fields that keep their own keys: typing in them never plays, pauses or seeks. */
export const EDITABLE_SELECTOR = 'input, select, textarea, [contenteditable]:not([contenteditable="false"])';

export type PlayerKeyAction = { kind: "toggle" } | { kind: "skip"; deltaMs: number } | null;

export interface PlayerKey {
  key: string;
  altKey?: boolean;
  ctrlKey?: boolean;
  metaKey?: boolean;
  /** The key went to a text field, a select or editable content. */
  editable?: boolean;
  /** The key went to a button, which keeps its own Space. */
  button?: boolean;
}

/** What a key pressed inside the player does, or null to leave it to the browser. */
export function playerKeyAction(event: PlayerKey): PlayerKeyAction {
  if (event.editable) return null;
  // Alt+← is the browser's Back; Ctrl and Meta are the system's.
  if (event.altKey || event.ctrlKey || event.metaKey) return null;
  switch (event.key) {
    case " ":
    case "Spacebar":
    case "k":
    case "K":
      return event.button ? null : { kind: "toggle" };
    case "ArrowLeft":
      return { kind: "skip", deltaMs: -KEY_SKIP_MS };
    case "ArrowRight":
      return { kind: "skip", deltaMs: KEY_SKIP_MS };
    default:
      return null;
  }
}

interface Closest {
  closest?: (selector: string) => unknown;
}

/** Reads a key event's target the way playerKeyAction needs it. */
export function keyTarget(target: unknown): { editable: boolean; button: boolean } {
  const node = target as Closest | null;
  if (!node || typeof node.closest !== "function") return { editable: false, button: false };
  return { editable: !!node.closest(EDITABLE_SELECTOR), button: !!node.closest("button") };
}

/** Where on the scrub bar a pointer at clientX lands, in ms, clamped to the recording. */
export function scrubPosition(clientX: number, box: { left: number; width: number }, total: number): number {
  if (!(box.width > 0) || !(total > 0)) return 0;
  return Math.max(0, Math.min(1, (clientX - box.left) / box.width)) * total;
}

/** A seek target kept inside the recording, a little short of its end so it does not end at once. */
export function clampSeek(ms: number, duration?: number): number {
  const end = duration && duration > 0 ? duration : Number.POSITIVE_INFINITY;
  return Math.max(0, Math.min(Number.isFinite(ms) ? ms : 0, Math.max(0, end - 50)));
}

/** What one transcript row draws beyond its segment: worked out once per transcript, not per frame. */
export interface TranscriptRowInfo {
  index: number;
  /** The speaker's colour, from their place among the transcript's speakers. */
  tone: number;
  /** A new speaker takes the floor here. */
  turn: boolean;
  /** The row overlaps the passage the search matched. */
  matched: boolean;
}

export function transcriptRows(
  segments: Transcript["segments"],
  speakers: readonly string[],
  match?: { start_ms: number; end_ms: number },
): TranscriptRowInfo[] {
  const toneOf = new Map<string, number>();
  speakers.forEach((speaker, at) => {
    if (!toneOf.has(speaker)) toneOf.set(speaker, at % SPEAKER_TONES);
  });
  return segments.map((segment, index) => ({
    index,
    tone: segment.speaker ? (toneOf.get(segment.speaker) ?? 0) : 0,
    turn: !!segment.speaker && segment.speaker !== segments[index - 1]?.speaker,
    matched: !!match && overlaps(segment, match),
  }));
}

/** The rows a speaker filter shows: every row, or the picked speaker's turns. */
export function visibleRows(
  rows: readonly TranscriptRowInfo[],
  segments: Transcript["segments"],
  only: string | null,
): readonly TranscriptRowInfo[] {
  return only === null ? rows : rows.filter((row) => segments[row.index].speaker === only);
}
