// The gate between the model's answer and the browser. The answer cites passages
// as `[n]`; only handles that survived verification may reach the browser. A
// handle the model invented, or one the verifier dropped, is removed from the
// text as it streams. A token split across chunks (`[1` then `2]`) is held until
// it can be judged, so nothing partial leaks through.

const TOKEN = /^\[(\d{1,3}(?:\s*[,;]\s*\d{1,3})*)\]/u;
const PREFIX = /^\[[\d\s,;]{0,30}$/u;

export class CitationGate {
  readonly cited = new Set<number>();
  /** Handles removed from the text because they were not verified. */
  removed = 0;
  #allowed: ReadonlySet<number>;
  #buffer = "";

  constructor(allowed: ReadonlySet<number>) {
    this.#allowed = allowed;
  }

  /** Feeds a delta of the answer; returns the text that may be shown now. */
  push(delta: string): string {
    this.#buffer += delta;
    let out = "";
    for (;;) {
      const at = this.#buffer.indexOf("[");
      if (at < 0) {
        out += this.#buffer;
        this.#buffer = "";
        return out;
      }
      out += this.#buffer.slice(0, at);
      const rest = this.#buffer.slice(at);
      const match = TOKEN.exec(rest);
      if (match) {
        out += this.#judge(match[1]);
        this.#buffer = rest.slice(match[0].length);
        continue;
      }
      if (PREFIX.test(rest)) {
        // Could still become a citation: wait for more text.
        this.#buffer = rest;
        return out;
      }
      out += "[";
      this.#buffer = rest.slice(1);
    }
  }

  /** The end of the answer: whatever is held was not a complete citation. */
  flush(): string {
    const rest = this.#buffer;
    this.#buffer = "";
    return rest;
  }

  #judge(list: string): string {
    const handles = list.split(/[,;]/u).map((n) => Number.parseInt(n, 10));
    const kept = handles.filter((n) => this.#allowed.has(n));
    this.removed += handles.length - kept.length;
    for (const n of kept) this.cited.add(n);
    return kept.map((n) => `[${n}]`).join("");
  }
}
