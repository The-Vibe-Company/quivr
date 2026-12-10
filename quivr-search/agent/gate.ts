// A model that obeys instructions hidden in a document could write a Markdown image
// whose address carries data out (`![x](https://host/?d=…)`), or raw HTML. The answer
// is plain Markdown for the demo's renderer: images and raw tags are removed here, as
// the answer streams, whatever the renderer later does. Partial tokens are held back.
import { CitedClaims } from "./claims.ts";

const IMAGE_FULL = /^!\[[^\]\n]{0,300}\]\([^)\n]{0,1000}\)/u;
const IMAGE_PREFIX = /^!(?:\[[^\]\n]{0,300}(?:\](?:\([^)\n]{0,1000})?)?)?$/u;
const TAG_FULL = /^<\/?[A-Za-z][^<>]{0,300}>/u;
const TAG_PREFIX = /^<\/?(?:[A-Za-z][^<>]{0,300})?$/u;

export class MarkdownGuard {
  /** Images and tags removed from the answer. */
  removed = 0;
  #buffer = "";

  push(delta: string): string {
    this.#buffer += delta;
    let out = "";
    for (;;) {
      const at = this.#buffer.search(/[!<]/u);
      if (at < 0) {
        out += this.#buffer;
        this.#buffer = "";
        return out;
      }
      out += this.#buffer.slice(0, at);
      const rest = this.#buffer.slice(at);
      const match = IMAGE_FULL.exec(rest) ?? TAG_FULL.exec(rest);
      if (match) {
        this.removed++;
        this.#buffer = rest.slice(match[0].length);
        continue;
      }
      if (IMAGE_PREFIX.test(rest) || TAG_PREFIX.test(rest)) {
        this.#buffer = rest;
        return out;
      }
      out += rest[0];
      this.#buffer = rest.slice(1);
    }
  }

  flush(): string {
    const rest = this.#buffer;
    this.#buffer = "";
    return rest;
  }
}

/** The word the model writes, alone, when the passages do not answer; the server writes the refusal itself. */
export const ABSTAIN_SENTINEL = "ABSTENTION";

/**
 * Turns an answer that is only the sentinel into an abstention. The refusal is the server's
 * fixed sentence whatever the model, the question's language or any wording the question asks
 * for, so a refusal reads the same on every path. Only as much of the start of the answer is
 * held as it takes to tell whether it is the sentinel: an ordinary answer is not delayed.
 */
export class AbstentionGate {
  abstained = false;
  #state: "deciding" | "passing" | "abstaining" = "deciding";
  #held = "";

  push(delta: string): string {
    if (this.#state === "passing") return delta;
    if (this.#state === "abstaining") return "";
    this.#held += delta;
    const start = this.#held.trimStart().toUpperCase();
    if (!start) return "";
    if (start.startsWith(ABSTAIN_SENTINEL)) {
      this.#state = "abstaining";
      this.abstained = true;
      this.#held = "";
      return "";
    }
    if (ABSTAIN_SENTINEL.startsWith(start)) return "";
    this.#state = "passing";
    const out = this.#held;
    this.#held = "";
    return out;
  }

  /** What was held when the answer ended: a short answer that only began like the sentinel. */
  flush(): string {
    const rest = this.#state === "deciding" ? this.#held : "";
    this.#held = "";
    return rest;
  }
}

/**
 * Everything the answer passes through on its way to the browser, in this order: the abstention
 * sentinel, then Markdown images and HTML are removed (so that only what a reader sees can carry a
 * marker), then only claims that carry a verified citation are kept (see claims.ts: provenance, not entailment).
 */
export class AnswerGate {
  readonly abstention = new AbstentionGate();
  readonly markdown = new MarkdownGuard();
  readonly claims: CitedClaims;

  constructor(allowed: ReadonlySet<number>, passages?: ReadonlyMap<number, string>) {
    this.claims = new CitedClaims(allowed, passages);
  }

  /** The answer was the sentinel: the caller writes the fixed refusal in its place. */
  get abstained(): boolean {
    return this.abstention.abstained;
  }

  /** The verified handles of the published text, and only those. */
  get cited(): ReadonlySet<number> {
    return this.claims.handles;
  }

  /** Claims left out because none of them carries a verified citation. */
  get removed(): number {
    return this.claims.removed;
  }

  /** Whether any cited claim has been published. */
  get anyCited(): boolean {
    return this.claims.published;
  }

  push(delta: string): string {
    return this.claims.push(this.markdown.push(this.abstention.push(delta)));
  }

  flush(): string {
    const visible = this.markdown.push(this.abstention.flush()) + this.markdown.flush();
    return this.claims.push(visible) + this.claims.flush();
  }
}
