// The final visible answer is made only of cited claims (citation provenance, not entailment).
//
// The model writes claims and puts the number of the passage that backs each one right after it:
// `Le pont a ouvert le 3 mars [1].` A claim is one sentence, or one list item or line, and a marker
// backs the claim it ends and no other. The text between two markers can hold several sentences; only
// the last one belongs to the marker that closes the stretch, and every sentence before it is a claim
// with no marker of its own, which is dropped: it is never published under the next sentence's citation.
// A claim is published only if its marker names a passage that was verified before the answer was
// written; otherwise it goes with its marker. A marker with no claim before it (an answer that is only
// `[1]`) backs nothing and is dropped, and text after the last marker that says something is a claim
// with no marker, dropped too. What is published is therefore a set of claims that each carry a marker
// for a passage that exists, is current and matches the engine's text, and the citations of an answer are
// exactly the verified markers of its published text.
//
// This is provenance, not entailment: nothing here checks that a claim follows from the passage its
// marker names. That is a question of the answer's quality, and an evaluation answers it.
//
// It works on the stream, holding only what it needs to decide, so the answer appears claim by claim.
const NUMBERS = String.raw`\d{1,3}(?:\s*[,;]\s*\d{1,3})*`;
/** A run of adjacent markers: `[1]`, `[1, 2]`, `[1][3]`. */
const RUN = new RegExp(String.raw`^\[${NUMBERS}\](?:\s*\[${NUMBERS}\])*`, "u");
/** The start of a marker that more text could complete. */
const PREFIX = /^\[[\d\s,;]{0,30}$/u;
const SAYS_SOMETHING = /[\p{L}\p{N}]/u;
const STOP = /[.!?…]/u;
/** Words whose full stop does not end a sentence, and single capital initials (`J. K. Rowling`). */
const ABBREVIATION = /(?:^|[\s(«"“'])(?:M|MM|Mme|Mlle|Mr|Mrs|Ms|Dr|Pr|Me|St|Ste|vs|cf|[A-ZÀ-Ý])$/u;

interface Unit {
  /** The whitespace before the unit. */
  space: string;
  text: string;
}

/**
 * The claims of a stretch of text: sentences, each ending at `.`, `!`, `?` or `…` followed by a space or
 * the end, and list items or lines, each ending at a line break. The full stop of an abbreviation does not end one.
 */
function unitsOf(text: string): Unit[] {
  const units: Unit[] = [];
  let at = 0;
  while (at < text.length) {
    let next = at;
    while (next < text.length && /\s/u.test(text[next])) next++;
    const space = text.slice(at, next);
    if (next >= text.length) {
      if (space) units.push({ space, text: "" });
      break;
    }
    let end = next;
    while (end < text.length && text[end] !== "\n") {
      if (STOP.test(text[end])) {
        let run = end;
        while (run < text.length && STOP.test(text[run])) run++;
        if ((run >= text.length || /\s/u.test(text[run])) && !ABBREVIATION.test(text.slice(next, end))) {
          end = run;
          break;
        }
        end = run;
        continue;
      }
      end++;
    }
    units.push({ space, text: text.slice(next, end) });
    at = end;
  }
  return units;
}

const claimCount = (units: Unit[]): number => units.filter((u) => SAYS_SOMETHING.test(u.text)).length;

export class CitedClaims {
  /** The verified handles that appear in the published text. */
  readonly handles = new Set<number>();
  /** Claims left out: sentences or list items with no verified marker of their own. */
  removed = 0;
  /** Whether anything has been published. */
  published = false;
  #allowed: ReadonlySet<number>;
  #claim = "";
  #held = "";

  constructor(allowed: ReadonlySet<number>) {
    this.#allowed = allowed;
  }

  /** Feeds visible text; returns the claims that can be published now. */
  push(delta: string): string {
    this.#held += delta;
    let out = "";
    for (;;) {
      const at = this.#held.indexOf("[");
      if (at < 0) {
        this.#claim += this.#held;
        this.#held = "";
        return out;
      }
      this.#claim += this.#held.slice(0, at);
      this.#held = this.#held.slice(at);
      const run = RUN.exec(this.#held);
      if (run) {
        const after = this.#held.slice(run[0].length);
        // Another marker may follow the whitespace that follows this one: wait to see.
        const next = after.trimStart();
        if (next === "" || PREFIX.test(next)) return out;
        out += this.#settle(run[0]);
        this.#held = after;
        continue;
      }
      if (PREFIX.test(this.#held)) return out;
      // Not a marker: ordinary text.
      this.#claim += "[";
      this.#held = this.#held.slice(1);
    }
  }

  /** The end of the answer: what is held is settled, and a closing remark that says something is dropped. */
  flush(): string {
    let out = "";
    const run = RUN.exec(this.#held);
    if (run) {
      out += this.#settle(run[0]);
      this.#held = this.#held.slice(run[0].length);
    }
    this.#claim += this.#held;
    this.#held = "";
    const tail = this.#claim;
    this.#claim = "";
    // The full stop right after the last kept marker is that claim's own, whatever follows it.
    const stop = /^[.!?…]+/u.exec(tail)?.[0] ?? "";
    this.removed += claimCount(unitsOf(tail.slice(stop.length)));
    if (this.published) out += stop || (SAYS_SOMETHING.test(tail) ? "" : tail.trimEnd());
    return out;
  }

  /**
   * A marker closes the stretch of text before it, and backs only the last claim of that stretch. The
   * sentences before it have no marker of their own and are dropped, a stretch with no claim in it (a
   * bare marker) backs nothing, and a claim whose marker names nothing verified goes with it.
   */
  #settle(markers: string): string {
    const stretch = this.#claim;
    this.#claim = "";
    const verified = [...new Set([...markers.matchAll(/\d+/gu)].map((m) => Number(m[0])))].filter((n) => this.#allowed.has(n));
    // Punctuation that closes the claim before this stretch stays with that claim.
    const stop = /^[.!?…]+/u.exec(stretch)?.[0] ?? "";
    const units = unitsOf(stretch.slice(stop.length));
    let last = -1;
    for (let i = units.length - 1; i >= 0 && last < 0; i--) if (SAYS_SOMETHING.test(units[i].text)) last = i;
    this.removed += claimCount(units.slice(0, Math.max(last, 0)));
    // A dropped stretch publishes nothing, not even its stop: the next kept claim brings its own separator.
    if (last < 0) return "";
    if (!verified.length) {
      this.removed++;
      return "";
    }
    // The kept claim, with whatever closes it before the marker (a quote mark, a bracket).
    const claim = units[last].text + units.slice(last + 1).map((u) => u.space + u.text).join("");
    const out = (this.published ? stop + units[last].space : "") + claim + verified.map((n) => `[${n}]`).join("");
    for (const n of verified) this.handles.add(n);
    this.published = true;
    return out;
  }
}
