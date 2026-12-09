// A word-level diff between two texts of an article, for the reader's
// correction notice. Versions are immutable, so both texts are read as they
// are; the comparison runs in the browser.

export interface Change {
  kind: "same" | "removed" | "added";
  text: string;
}

/**
 * The work allowed for matching the middle of two texts, in word steps: the
 * diff costs about (words of both texts) × (words changed). Past it, the
 * middle is shown as removed then added.
 */
const MAX_COST = 16_000_000;

// Each word keeps its trailing spaces, so runs join back into the text.
const words = (text: string) => text.trim().match(/\S+\s*/g) || [];

function push(out: Change[], kind: Change["kind"], text: string) {
  const last = out.at(-1);
  if (last?.kind === kind) last.text += text;
  else out.push({ kind, text });
}

// One step of the edit script over the middle: a word kept, removed or added.
const SAME = 0;
const REMOVED = 1;
const ADDED = 2;

/**
 * The shortest edit script from `a` to `b` (Myers' O((n+m)D) algorithm, in
 * linear space: each part is split at its middle snake). Words are compared
 * by number. Steps go to `ops` as [kind, index] pairs, the index into `a` for
 * kept and removed words, into `b` for added ones. Returns false, with `ops`
 * unspecified, when the texts differ by more than `limit` words.
 */
function myers(
  a: Int32Array,
  b: Int32Array,
  ops: number[],
  limit: number,
): boolean {
  const solve = (
    aLo: number,
    aHi: number,
    bLo: number,
    bHi: number,
    bound: number,
  ): boolean => {
    // The common start and end are kept as they are.
    while (aLo < aHi && bLo < bHi && a[aLo] === b[bLo]) {
      ops.push(SAME, aLo);
      aLo++;
      bLo++;
    }
    let tail = 0;
    while (aHi > aLo && bHi > bLo && a[aHi - 1] === b[bHi - 1]) {
      aHi--;
      bHi--;
      tail++;
    }
    const n = aHi - aLo;
    const m = bHi - bLo;
    if (!n) for (let j = bLo; j < bHi; j++) ops.push(ADDED, j);
    else if (!m) for (let i = aLo; i < aHi; i++) ops.push(REMOVED, i);
    else {
      const full = Math.ceil((n + m) / 2);
      const steps = Math.min(full, Math.ceil(bound / 2) + 1);
      const split = middle(aLo, n, bLo, m, steps);
      if (split) {
        const [x, y] = split;
        // Each half differs by fewer words than the whole: no bound needed.
        solve(aLo, aLo + x, bLo, bLo + y, Infinity);
        solve(aLo + x, aHi, bLo + y, bHi, Infinity);
      } else if (steps < full) return false;
      else {
        // No word in common: all of `a` goes, all of `b` comes.
        for (let i = aLo; i < aHi; i++) ops.push(REMOVED, i);
        for (let j = bLo; j < bHi; j++) ops.push(ADDED, j);
      }
    }
    for (let i = aHi; i < aHi + tail; i++) ops.push(SAME, i);
    return true;
  };

  // Where a shortest path from (0, 0) to (n, m) crosses its middle, found by
  // searching forward and backward, `maxD` steps at most, until they meet.
  const middle = (
    aLo: number,
    n: number,
    bLo: number,
    m: number,
    maxD: number,
  ): [number, number] | null => {
    const offset = maxD;
    const size = 2 * maxD + 2;
    const v1 = new Int32Array(size).fill(-1);
    const v2 = new Int32Array(size).fill(-1);
    v1[offset + 1] = 0;
    v2[offset + 1] = 0;
    const delta = n - m;
    // Paths of odd delta meet on a forward step, of even delta on a backward one.
    const front = (delta & 1) !== 0;
    let k1start = 0;
    let k1end = 0;
    let k2start = 0;
    let k2end = 0;
    for (let d = 0; d < maxD; d++) {
      for (let k1 = -d + k1start; k1 <= d - k1end; k1 += 2) {
        const k1o = offset + k1;
        let x1 =
          k1 === -d || (k1 !== d && v1[k1o - 1] < v1[k1o + 1])
            ? v1[k1o + 1]
            : v1[k1o - 1] + 1;
        let y1 = x1 - k1;
        while (x1 < n && y1 < m && a[aLo + x1] === b[bLo + y1]) {
          x1++;
          y1++;
        }
        v1[k1o] = x1;
        if (x1 > n) k1end += 2;
        else if (y1 > m) k1start += 2;
        else if (front) {
          const k2o = offset + delta - k1;
          if (k2o >= 0 && k2o < size && v2[k2o] !== -1 && x1 >= n - v2[k2o])
            return [x1, y1];
        }
      }
      for (let k2 = -d + k2start; k2 <= d - k2end; k2 += 2) {
        const k2o = offset + k2;
        let x2 =
          k2 === -d || (k2 !== d && v2[k2o - 1] < v2[k2o + 1])
            ? v2[k2o + 1]
            : v2[k2o - 1] + 1;
        let y2 = x2 - k2;
        while (
          x2 < n &&
          y2 < m &&
          a[aLo + n - x2 - 1] === b[bLo + m - y2 - 1]
        ) {
          x2++;
          y2++;
        }
        v2[k2o] = x2;
        if (x2 > n) k2end += 2;
        else if (y2 > m) k2start += 2;
        else if (!front) {
          const k1o = offset + delta - k2;
          if (k1o >= 0 && k1o < size && v1[k1o] !== -1) {
            const x1 = v1[k1o];
            const y1 = offset + x1 - k1o;
            if (x1 >= n - x2) return [x1, y1];
          }
        }
      }
    }
    return null;
  };

  return solve(0, a.length, 0, b.length, limit);
}

/** The runs of words kept, removed from `before` and added in `after`. */
export function diffWords(before: string, after: string): Change[] {
  const a = words(before);
  const b = words(after);
  // Each distinct word (without its spaces) is read once, as a number.
  const ids = new Map<string, number>();
  const intern = (list: string[]) => {
    const keys = new Int32Array(list.length);
    list.forEach((w, i) => {
      const key = w.trimEnd();
      let id = ids.get(key);
      if (id === undefined) ids.set(key, (id = ids.size));
      keys[i] = id;
    });
    return keys;
  };
  const keysA = intern(a);
  const keysB = intern(b);
  const out: Change[] = [];
  const ops: number[] = [];
  const limit = Math.max(
    1024,
    Math.floor(MAX_COST / Math.max(1, a.length + b.length)),
  );
  if (!myers(keysA, keysB, ops, limit)) {
    // Too different to match: the common start and end, then the middle.
    let start = 0;
    while (start < a.length && start < b.length && keysA[start] === keysB[start])
      start++;
    let endA = a.length;
    let endB = b.length;
    while (endA > start && endB > start && keysA[endA - 1] === keysB[endB - 1]) {
      endA--;
      endB--;
    }
    for (let j = 0; j < start; j++) push(out, "same", b[j]);
    for (let i = start; i < endA; i++) push(out, "removed", a[i]);
    for (let j = start; j < endB; j++) push(out, "added", b[j]);
    for (let j = endB; j < b.length; j++) push(out, "same", b[j]);
    return out;
  }
  // Between two kept words, what was removed comes before what was added.
  let removed = "";
  let added = "";
  const settle = () => {
    if (removed) push(out, "removed", removed);
    if (added) push(out, "added", added);
    removed = added = "";
  };
  let j = 0;
  for (let p = 0; p < ops.length; p += 2) {
    const kind = ops[p];
    const index = ops[p + 1];
    if (kind === SAME) {
      settle();
      push(out, "same", b[j++]);
    } else if (kind === REMOVED) removed += a[index];
    else {
      added += b[index];
      j++;
    }
  }
  settle();
  return out;
}

const count = (changes: Change[], kind: Change["kind"]) =>
  changes
    .filter((c) => c.kind === kind)
    .reduce((sum, c) => sum + words(c.text).length, 0);

const plural = (n: number, word: string) =>
  `${n} ${word}${n > 1 ? "s" : ""}`;

/** One line saying how much changed, in plain French. */
export function summarize(changes: Change[]) {
  const removed = count(changes, "removed");
  const added = count(changes, "added");
  if (!removed && !added) return "Le texte est identique.";
  const parts = [];
  if (removed) parts.push(`${plural(removed, "mot")} retiré${removed > 1 ? "s" : ""}`);
  if (added) parts.push(`${plural(added, "mot")} ajouté${added > 1 ? "s" : ""}`);
  return parts.join(", ") + ".";
}
