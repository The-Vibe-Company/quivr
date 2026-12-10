// The final visible answer is made only of cited claims (citation provenance, not entailment).
//
// The model writes claims and puts the number of the passage that backs each one right after it:
// `Le pont a ouvert le 3 mars [1].` A claim is one sentence, or one list item or line, as a reader sees
// it, and a marker backs the claim it ends and no other. The text between two markers can hold several
// sentences; only the last one belongs to the marker that closes the stretch, and every sentence before
// it is a claim with no marker of its own, which is dropped: it is never published under the next
// sentence's citation. A claim is published only if its marker names a passage that was verified before
// the answer was written; otherwise it goes with its marker. A marker with no claim before it (an answer
// that is only `[1]`, or a list of `1. [1]`) backs nothing and is dropped, and text after the last marker
// that says something is a claim with no marker, dropped too. What is published is therefore a set of
// claims that each carry a marker for a passage that exists, is current and matches the engine's text, and
// the citations of an answer are exactly the verified markers of its published text.
//
// Where a claim starts and ends, and whether it says anything, is decided on the visible text: one scan
// (`markupOf`) tells which characters are Markdown syntax a reader does not see, and both the sentence
// boundaries and the test for content read only what is left. A list number or bullet, a heading mark,
// a quote mark, emphasis (`**bold**`, `_italic_`, `~~struck~~`, code ticks) and a link's address are
// syntax: `**Les travaux ont coûté 40 millions.**` ends where the sentence ends, not after the stars, and
// `2. [2]` has no content because `2.` is a number the renderer writes. Emphasis a split would leave
// unpaired is paired again (a closer with no opener goes, an opener left open is closed), so a kept claim
// never shows stray syntax. Which sentences survive does not change the block structure: a kept sentence that
// is not the first of its list item or line brings that line's break and number or bullet with it (`Line`), and
// the text of the dropped sentences never comes back with it.
//
// This is provenance, not entailment: nothing here checks that a claim follows from the passage its
// marker names. That is a question of the answer's quality, and an evaluation answers it.
//
// One quotation is a claim on its own. A unit that is wholly a quotation (« … », “ … ” or "…") is kept, with the
// marker that follows it, when its text is an exact code-point substring of the canonical text of a verified passage that
// marker names, and then only under the handles of the run whose passage contains it: the marker the model wrote is
// the one used, and a handle whose passage does not hold the quotation never backs it. `« La jauge était étalonnée. » — *Titre* [1]`
// keeps its quotation, as `« La jauge était étalonnée. » [1]` does. A paraphrase, a quotation the passage does not hold
// (or holds only under another handle), a sentence that is not quoted and a quotation of fewer than MIN_QUOTE_WORDS words
// are claims with no marker and are dropped as before.
//
// It works on the stream, holding only what it needs to decide, so the answer appears claim by claim.
const NUMBERS = String.raw`\d{1,3}(?:\s*[,;]\s*\d{1,3})*`;
/** A run of adjacent markers: `[1]`, `[1, 2]`, `[1][3]`. */
const RUN = new RegExp(String.raw`^\[${NUMBERS}\](?:\s*\[${NUMBERS}\])*`, "u");
/** The start of a marker that more text could complete. */
const PREFIX = /^\[[\d\s,;]{0,30}$/u;
const SAYS_SOMETHING = /[\p{L}\p{N}]/u;
/** A unit that is only a quotation: its delimiters around the quoted text, and what closes the sentence after. */
const QUOTATION = /^(?:«|“|")\s*(.+?)\s*(?:»|”|")[\s\p{P}]*$/su;
const WORD = /[\p{L}\p{N}]+/gu;
/** Fewer words than this is a fragment that sits in nearly any passage, so it grounds nothing. */
const MIN_QUOTE_WORDS = 3;
const SPACE = /\s/u;
const STOP = /[.!?…]/u;
/** What closes a sentence after its full stop without being part of the next one: `.”`, `.)`, `.»`. */
const CLOSER = /["”’'»)\]}]/u;
/** Words whose full stop does not end a sentence, and single capital initials (`J. K. Rowling`). */
const ABBREVIATION = /(?:^|[\s(«"“'])(?:M|MM|Mme|Mlle|Mr|Mrs|Ms|Dr|Pr|Me|St|Ste|vs|cf|[A-ZÀ-Ý])$/u;

/** Block syntax at the start of a line: `>`, `-`, `1.`, `#`. */
const BLOCK = 1;
/** Inline syntax: emphasis, code ticks, an escape's backslash, a link's address. */
const INLINE = 2;

const QUOTE = />/y;
const MARK = /(?:[-*+]|\d{1,9}[.)]|#{1,6})(?=[ \t\n]|$)/y;
const CHECKBOX = /\[[ xX]\](?=[ \t])/y;
const ADDRESS = /\]\([^()\s]*(?:\s+"[^"\n]*")?\)/y;
const DELIMITER = new Set(["*", "_", "~", "`"]);
const word = (c: string | undefined): boolean => c !== undefined && SAYS_SOMETHING.test(c);
const blank = (c: string | undefined): boolean => c !== undefined && SPACE.test(c);

/**
 * Which characters of `text` are Markdown syntax rather than what a reader sees. `lineStart` says whether
 * the text begins a line (the start of the answer) or continues one (it follows a marker).
 */
function markupOf(text: string, lineStart: boolean): Uint8Array {
  const kind = new Uint8Array(text.length);
  const starts = lineStart ? [0] : [];
  for (let i = 0; i < text.length; i++) if (text[i] === "\n") starts.push(i + 1);
  for (const start of starts) {
    let at = start;
    for (;;) {
      while (text[at] === " " || text[at] === "\t") at++;
      let found: RegExpExecArray | null = null;
      for (const syntax of [QUOTE, MARK]) {
        syntax.lastIndex = at;
        if ((found = syntax.exec(text))) break;
      }
      if (!found) break;
      kind.fill(BLOCK, at, at + found[0].length);
      at += found[0].length;
      while (text[at] === " " || text[at] === "\t") at++;
      CHECKBOX.lastIndex = at;
      const box = CHECKBOX.exec(text);
      if (box) {
        kind.fill(BLOCK, at, at + box[0].length);
        at += box[0].length;
      }
    }
  }
  for (let i = 0; i < text.length; i++) {
    if (kind[i]) continue;
    const c = text[i];
    if (c === "\\" && /[!-/:-@[-`{-~]/u.test(text[i + 1] ?? "")) {
      kind[i] = INLINE;
      i++;
      continue;
    }
    if (c === "]") {
      ADDRESS.lastIndex = i;
      const address = ADDRESS.exec(text);
      if (address) {
        kind.fill(INLINE, i, i + address[0].length);
        i += address[0].length - 1;
      }
      continue;
    }
    if (!DELIMITER.has(c)) continue;
    let end = i;
    while (text[end] === c) end++;
    const [before, after] = [text[i - 1], text[end]];
    // `5 * 3` and `snake_case` are text; a lone `~` is "about".
    const syntax = c === "`" || (c === "~" ? end - i >= 2 : c === "_" ? !(word(before) && word(after)) && !(blank(before) && blank(after)) : !(blank(before) && blank(after)));
    if (syntax) kind.fill(INLINE, i, end);
    i = end - 1;
  }
  return kind;
}

/** What a reader sees of `text[from, to)`. */
function seen(text: string, kind: Uint8Array, from: number, to: number): string {
  let out = "";
  for (let i = from; i < to; i++) if (!kind[i]) out += text[i];
  return out;
}

interface Unit {
  /** The whitespace before the unit. */
  space: string;
  /** Where the unit's text starts, in the stretch. */
  start: number;
  text: string;
  /** Whether a reader sees any word or number in it: syntax and list numbers are not content. */
  says: boolean;
}

/**
 * The claims of a stretch of text from `from`: sentences, each ending at `.`, `!`, `?` or `…` (and the quote
 * marks, brackets and emphasis that close it) followed by a space or the end, and list items or lines,
 * each ending at a line break. The full stop of an abbreviation does not end one.
 */
function unitsOf(text: string, kind: Uint8Array, from: number): Unit[] {
  const units: Unit[] = [];
  let at = from;
  while (at < text.length) {
    let next = at;
    while (next < text.length && SPACE.test(text[next])) next++;
    const space = text.slice(at, next);
    if (next >= text.length) {
      if (space) units.push({ space, start: next, text: "", says: false });
      break;
    }
    let end = next;
    while (end < text.length && text[end] !== "\n") {
      if (!kind[end] && STOP.test(text[end])) {
        let run = end;
        while (run < text.length && !kind[run] && STOP.test(text[run])) run++;
        for (let n = closing(text, kind, run); n; n = closing(text, kind, run)) run += n;
        if ((run >= text.length || SPACE.test(text[run])) && !ABBREVIATION.test(seen(text, kind, next, end))) {
          end = run;
          break;
        }
        end = run;
        continue;
      }
      end++;
    }
    units.push({ space, start: next, text: text.slice(next, end), says: SAYS_SOMETHING.test(seen(text, kind, next, end)) });
    at = end;
  }
  return units;
}

const claimCount = (units: Unit[]): number => units.filter((u) => u.says).length;

/**
 * How many characters at `at` close a sentence without starting the next one: syntax (`**`), a quote mark
 * or a bracket, or the space French typography puts before a closing guillemet (`. »`). Zero if none.
 */
function closing(text: string, kind: Uint8Array, at: number): number {
  if (at >= text.length) return 0;
  if (kind[at] || CLOSER.test(text[at])) return 1;
  const space = /^[ \u00a0\u202f]+(?=»)/u.exec(text.slice(at, at + 8));
  return space ? space[0].length : 0;
}

/**
 * The block structure of one line, kept apart from which of its sentences survive: the whitespace
 * (line breaks, blank lines) before it, its block syntax (`2.`, `-`, `>`, indentation included), and whether a
 * claim of it has been published. A kept sentence that is not the first of its line brings the line's lead and
 * prefix with it, so an item that loses its first sentence is still an item, on its own line.
 */
interface Line {
  lead: string;
  prefix: string;
  kept: boolean;
}

/** The line that starts at `at` (the start of the text, or just after a line break). */
function lineAt(text: string, kind: Uint8Array, at: number): Line {
  let end = at;
  for (let i = at; i < text.length && text[i] !== "\n"; i++) {
    if (kind[i] === BLOCK) end = i + 1;
    else if (!SPACE.test(text[i])) break;
  }
  let from = at;
  while (from > 0 && SPACE.test(text[from - 1])) from--;
  return { lead: text.slice(from, at), prefix: text.slice(at, end), kept: false };
}

/**
 * How much of a stretch that follows a marker still belongs to the claim before it: its full stop and
 * whatever closes it (`.`, `.**`, `.”`, `)`), up to the first space.
 */
function tailOf(text: string, kind: Uint8Array): number {
  let i = 0;
  for (let n = 1; n; i += n) n = closing(text, kind, i) || (STOP.test(text[i] ?? "") ? 1 : 0);
  return i;
}

/**
 * `text[from, to)` with its emphasis paired against `open`, the delimiters a kept claim left open: a closer
 * that closes nothing is left out, and an opener is pushed on `open`. Text whose emphasis is already paired is unchanged.
 */
function paired(text: string, kind: Uint8Array, from: number, to: number, open: string[]): string {
  let out = "";
  for (let i = from; i < to; ) {
    if (kind[i] !== INLINE || !DELIMITER.has(text[i])) {
      out += text[i++];
      continue;
    }
    let end = i;
    while (end < to && kind[end] === INLINE && text[end] === text[i]) end++;
    const [run, c] = [text.slice(i, end), text[i]];
    if (!blank(text[i - 1]) && open.at(-1)?.[0] === c) {
      for (let left = run.length; left > 0 && open.at(-1)?.[0] === c; ) left -= open.pop()!.length;
      out += run;
    } else if (!blank(text[end])) {
      open.push(run);
      out += run;
    }
    i = end;
  }
  return out;
}

export class CitedClaims {
  /** The verified handles that appear in the published text. */
  readonly handles = new Set<number>();
  /** Claims left out: sentences or list items with no verified marker of their own. */
  removed = 0;
  /** Whether anything has been published. */
  published = false;
  #allowed: ReadonlySet<number>;
  /** The canonical text of each verified passage, by handle: what a quotation must be an exact substring of. */
  #passages: ReadonlyMap<number, string>;
  #claim = "";
  #held = "";
  /** Whether `#claim` begins a line: true for the start of the answer, false after a marker. */
  #lineStart = true;
  /** The emphasis the last kept claim left open, closed by what follows it. */
  #open: string[] = [];
  /** The line the text so far ends on. */
  #line: Line = { lead: "", prefix: "", kept: false };

  constructor(allowed: ReadonlySet<number>, passages: ReadonlyMap<number, string> = new Map()) {
    this.#allowed = allowed;
    this.#passages = passages;
  }

  /** The handles, among `markers`, whose verified passage holds the quotation that `unit` is wholly made of. */
  #quotedBy(stretch: string, kind: Uint8Array, unit: Unit, markers: readonly number[]): number[] {
    const quoted = QUOTATION.exec(seen(stretch, kind, unit.start, unit.start + unit.text.length).trim())?.[1];
    if (!quoted || (quoted.match(WORD)?.length ?? 0) < MIN_QUOTE_WORDS) return [];
    return markers.filter((n) => this.#passages.get(n)?.includes(quoted));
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
    const rest = this.#claim;
    this.#claim = "";
    const kind = markupOf(rest, this.#lineStart);
    // The full stop right after the last kept marker is that claim's own, whatever follows it.
    const tail = this.#lineStart ? 0 : tailOf(rest, kind);
    const units = unitsOf(rest, kind, tail);
    this.removed += claimCount(units);
    if (this.published) out += this.#close(rest, kind, tail || (claimCount(units) ? 0 : rest.trimEnd().length));
    return out;
  }

  /** What closes the last kept claim: `rest[0, to)` with its emphasis paired, then whatever it left open. */
  #close(rest: string, kind: Uint8Array, to: number): string {
    const out = paired(rest, kind, 0, to, this.#open) + [...this.#open].reverse().join("");
    this.#open = [];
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
    const kind = markupOf(stretch, this.#lineStart);
    // Punctuation that closes the claim before this stretch stays with that claim.
    const tail = this.#lineStart ? 0 : tailOf(stretch, kind);
    const verified = [...new Set([...markers.matchAll(/\d+/gu)].map((m) => Number(m[0])))].filter((n) => this.#allowed.has(n));
    const units = unitsOf(stretch, kind, tail);
    let last = -1;
    for (let i = units.length - 1; i >= 0 && last < 0; i--) if (units[i].says) last = i;
    // A quotation the marker's passage holds verbatim, before the claim the marker closes: settled first, as if the model had
    // written the marker right after it, under only the handles whose passage holds it; the rest of the stretch follows.
    for (let i = 0; i < last; i++) {
      const handles = units[i].says ? this.#quotedBy(stretch, kind, units[i], verified) : [];
      if (!handles.length) continue;
      const end = units[i].start + units[i].text.length;
      this.#claim = `${stretch.slice(0, end)} `;
      const head = this.#settle(handles.map((n) => `[${n}]`).join(""));
      this.#claim = stretch.slice(end);
      return head + this.#settle(markers);
    }
    const [entry, fresh] = [this.#line, this.#lineStart];
    this.#lineStart = false;
    this.removed += claimCount(units.slice(0, Math.max(last, 0)));
    const keep = last >= 0 && verified.length > 0;
    // Where the text now ends: the line it is on, and whether a claim of that line is published.
    const nl = stretch.lastIndexOf("\n");
    const line = nl >= 0 ? lineAt(stretch, kind, nl + 1) : fresh ? lineAt(stretch, kind, 0) : entry;
    this.#line = { ...line, kept: line.kept || (keep && units[last].start > nl) };
    // A dropped stretch publishes nothing, not even its stop: the next kept claim brings its own separator.
    if (last < 0) return "";
    if (!keep) {
      this.removed++;
      return "";
    }
    // The kept claim, with whatever closes it before the marker (a quote mark, a bracket).
    const open: string[] = [];
    const unit = units[last];
    const claim = paired(stretch, kind, unit.start, stretch.length, open);
    // The line the claim is on. A claim that opens its line, or follows a published claim of it, is
    // separated as written; otherwise its line's own break and block syntax come back with it.
    const at = stretch.lastIndexOf("\n", unit.start - 1) + 1;
    const own = at > 0 || fresh ? lineAt(stretch, kind, at) : entry;
    const opens = (at > 0 || fresh) && /^[ \t]*$/u.test(stretch.slice(at, unit.start));
    const lead = opens || own.kept ? unit.space : own.lead + own.prefix + (own.prefix ? " " : "");
    const out = (this.published ? this.#close(stretch, kind, tail) + lead : own.kept || opens ? "" : own.prefix + (own.prefix ? " " : "")) + claim + verified.map((n) => `[${n}]`).join("");
    this.#open = open;
    for (const n of verified) this.handles.add(n);
    this.published = true;
    return out;
  }
}
