// Offsets in Quivr count Unicode code points, not UTF-16 units: an emoji outside
// the Basic Multilingual Plane is one code point and two `string` indices. Every
// range the agent reads, cuts or cites goes through these helpers.

/** The code points `[start, end)` of `text`. */
export function sliceCodePoints(text: string, start: number, end: number): string {
  return Array.from(text).slice(start, end).join("");
}

export function codePointLength(text: string): number {
  return Array.from(text).length;
}

export interface Passage {
  /** Code point offset of the passage's first code point in its Part's text. */
  start: number;
  /** Code point offset just after its last code point. */
  end: number;
  text: string;
}

const isSpace = (c: string | undefined): boolean => c !== undefined && /\s/u.test(c);
const SENTENCE_END = new Set([".", "!", "?", "…", "。", "！", "？"]);

/**
 * Cuts a window of a Part's text into short, citable passages with exact
 * offsets: paragraphs first, then sentences, then a hard cut at `max` code
 * points. `base` is the window's first code point offset in the Part. Edge
 * whitespace is left out of each passage, never counted into its offsets.
 */
export function passagesOf(window: string, base: number, max = 480): Passage[] {
  const cps = Array.from(window);
  const out: Passage[] = [];
  const emit = (from: number, to: number): void => {
    while (from < to && isSpace(cps[from])) from++;
    while (to > from && isSpace(cps[to - 1])) to--;
    if (to > from) out.push({ start: base + from, end: base + to, text: cps.slice(from, to).join("") });
  };
  const sentences = (from: number, to: number): void => {
    let cursor = from;
    while (cursor < to) {
      let limit = Math.min(cursor + max, to);
      if (limit < to) {
        // The last sentence end inside the limit, else the last space, else the limit itself.
        let cut = -1;
        for (let i = limit - 1; i > cursor; i--) {
          if (SENTENCE_END.has(cps[i]) && isSpace(cps[i + 1])) {
            cut = i + 1;
            break;
          }
        }
        if (cut < 0) for (let i = limit - 1; i > cursor; i--) if (isSpace(cps[i])) { cut = i; break; }
        if (cut > cursor) limit = cut;
      }
      emit(cursor, limit);
      cursor = limit;
    }
  };
  let from = 0;
  let i = 0;
  while (i <= cps.length) {
    // A paragraph ends at the end of the window or at a blank line.
    if (i === cps.length || (cps[i] === "\n" && cps[i + 1] === "\n")) {
      sentences(from, i);
      while (i < cps.length && isSpace(cps[i])) i++;
      from = i;
      if (i >= cps.length) break;
      continue;
    }
    i++;
  }
  return out;
}
