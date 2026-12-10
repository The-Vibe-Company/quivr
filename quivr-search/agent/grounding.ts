// The final visible answer is made only of grounded claims.
//
// The model writes claims and puts the number of the passage that supports each one right after it:
// `Le pont a ouvert le 3 mars [1].` A claim is the text up to a citation marker. It is published only
// if its marker names a passage that was verified before the answer was written; otherwise the claim
// goes with its marker, because a claim whose support is gone is a claim nothing backs. Text after the
// last marker that says something is such a claim too. What is published is therefore always
// grounded, and the citations of an answer are exactly the verified markers of its published text.
//
// It works on the stream, holding only what it needs to decide, so the answer appears claim by claim.
const NUMBERS = String.raw`\d{1,3}(?:\s*[,;]\s*\d{1,3})*`;
/** A run of adjacent markers: `[1]`, `[1, 2]`, `[1][3]`. */
const RUN = new RegExp(String.raw`^\[${NUMBERS}\](?:\s*\[${NUMBERS}\])*`, "u");
/** The start of a marker that more text could complete. */
const PREFIX = /^\[[\d\s,;]{0,30}$/u;
const SAYS_SOMETHING = /[\p{L}\p{N}]/u;

export class ClaimGrounder {
  /** The verified handles that appear in the published text. */
  readonly handles = new Set<number>();
  /** Claims left out for want of a verified marker. */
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
    if (SAYS_SOMETHING.test(tail)) {
      this.removed++;
      // The full stop right after the last kept marker is that claim's own, whatever follows it.
      const stop = /^[.!?…]+/u.exec(tail);
      if (stop && this.published) out += stop[0];
    } else if (this.published) {
      // Closing punctuation belongs to the claim before it.
      out += tail.trimEnd();
    }
    return out;
  }

  #settle(markers: string): string {
    const claim = this.#claim;
    this.#claim = "";
    const verified = [...new Set([...markers.matchAll(/\d+/gu)].map((m) => Number(m[0])))].filter((n) => this.#allowed.has(n));
    if (!verified.length) {
      if (SAYS_SOMETHING.test(claim)) this.removed++;
      return "";
    }
    for (const n of verified) this.handles.add(n);
    this.published = true;
    return claim + verified.map((n) => `[${n}]`).join("");
  }
}
