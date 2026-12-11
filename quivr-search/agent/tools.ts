// The three tools the model may call. Each one:
//   1. fences the call to the turn's corpus scope and budget before any engine call;
//   2. calls the engine over MCP and reduces the result to what the egress rule admits;
//   3. records passages in the ledger with engine-observed offsets;
//   4. reports a sanitized `data-step` to the browser;
//   5. returns the model nothing but nonce-framed evidence text.
// The engine's raw result never leaves `execute`: it is not returned, streamed or logged.
import { tool, type ModelMessage, type ToolSet } from "ai";
import { z } from "zod";
import { codePointLength, passagesOf } from "./codepoints.ts";
import { MAX_FOUND_PER_STEP, type FoundRecord, type MetadataFilter } from "./contract.ts";
import { admitHit, classifyParts, FACET_FIELDS, mediaDerivedRole, missingParents, modelMetadata } from "./egress.ts";
import { frameEvidence, plainTitle, type Evidence } from "./ledger.ts";
import { fallbackTitle, readableSource } from "./narration.ts";
import { McpToolError } from "./mcp.ts";
import { metadataField, normalizePredicates, tighter } from "./predicates.ts";
import { corporaOf } from "./verify.ts";
import { filterLabels, MAX_SCOPE_REFUSALS, STEP_ERRORS, type Turn } from "./turn.ts";
import { asArray, asInt, asObject, asString, type Json } from "./util.ts";

/** What a tool returns to the model loop: text, already framed and fenced. */
interface ModelText {
  text: string;
}

const PASSAGE_CODE_POINTS = 480;
const field = metadataField;

const DAY = /^\d{4}-\d{2}-\d{2}$/u;
const INSTANT = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/u;

/** A date the model gave, as the RFC 3339 bound the engine takes, or undefined when it is not a real date. */
export function dateBound(value: string, end: boolean): string | undefined {
  if (DAY.test(value)) {
    const bound = end ? `${value}T23:59:59.999Z` : `${value}T00:00:00Z`;
    // 2025-02-31 reads as a date but is not one: it must come back the same day.
    const date = new Date(bound);
    return !Number.isNaN(date.getTime()) && date.toISOString().startsWith(value) ? bound : undefined;
  }
  return INSTANT.test(value) && !Number.isNaN(Date.parse(value)) ? value : undefined;
}

/**
 * The turn's mandatory predicates plus what the model asked to narrow by. The model
 * can only narrow: a bound is combined with the mandatory one by taking the tighter
 * instant, and a value list on a mandatory field is the mandatory one.
 */
export function mergePredicates(mandatory: MetadataFilter[], asked: MetadataFilter[]): MetadataFilter[] {
  // The mandatory predicates first, one per field even when a field was written in two spellings.
  const merged = new Map<string, MetadataFilter>(normalizePredicates(mandatory).map((p) => [p.field, p]));
  for (const p of normalizePredicates(asked)) {
    const key = field(p.field);
    const known = merged.get(key);
    if (!known) {
      merged.set(key, { ...p, field: key });
      continue;
    }
    const gte = tighter(known.gte, p.gte, true);
    const lte = tighter(known.lte, p.lte, false);
    merged.set(key, { field: key, ...(known.any_of ? { any_of: known.any_of } : p.any_of ? { any_of: p.any_of } : {}), ...(gte ? { gte } : {}), ...(lte ? { lte } : {}) });
  }
  return [...merged.values()];
}

function signals(turn: Turn, result: Json): string[] {
  const notes: string[] = [];
  if (result.low_confidence === true) {
    turn.lowConfidence = true;
    turn.caveat("low_confidence");
    notes.push("low_confidence: le moteur n’a rien trouvé de convaincant ; ne présente pas ces passages comme des preuves.");
  }
  for (const raw of asArray(result.degraded)) {
    const d = asObject(raw);
    const corpora = asArray(d?.corpus_ids).filter((c): c is string => typeof c === "string");
    const reason = asString(d?.reason);
    turn.caveat("degraded", { corpora, ...(reason ? { fields: [reason] } : {}) });
    notes.push(`degraded: ${reason ?? "méthode moins précise"} pour ${corpora.join(", ") || "un corpus"}.`);
  }
  for (const raw of asArray(result.excluded_corpora)) {
    const x = asObject(raw);
    const id = asString(x?.corpus_id);
    if (!id) continue;
    const fields = asArray(x?.fields).filter((f): f is string => typeof f === "string");
    turn.caveat("excluded_corpora", { corpora: [id], fields });
    notes.push(`excluded_corpora: ${id} n’a pas ${fields.join(", ") || "le champ demandé"} et n’a pas été interrogé.`);
  }
  return notes;
}

function framed(turn: Turn, entries: Evidence[], notes: string[], empty: string): ModelText {
  const body = entries.length ? entries.map((e) => frameEvidence(e, turn.options.nonce, { locator: true })).join("\n\n") : empty;
  return { text: notes.length ? `${body}\n\nSignaux :\n${notes.map((n) => `- ${n}`).join("\n")}` : body };
}

const refuse = (message: string): ModelText => ({ text: message });

/**
 * The `corpus_ids` parameter of a tool, offered whatever the size of the scope (one corpus included, so that a
 * handle the model invents is refused there as anywhere). The scope belongs to the server: a call that omits
 * it searches the whole scope, which is the normal case. A model may narrow it, and what it is offered to
 * narrow to is the handles of the scope, in the schema it reads (an `enum`) and in the prompt, so it never has
 * to guess one.
 *
 * What is checked here stays the server's check, in `execute`: the enum guides the model, it is not
 * the fence. A handle outside the scope is refused with the valid ones (see `scopeRefusal`), never dropped,
 * never widened to the scope and never passed to the engine.
 */
function corpusChoice(scope: readonly string[]) {
  return {
    corpus_ids: z
      .array(z.string().min(1).max(200).meta({ enum: [...scope] }))
      .min(1)
      .max(16)
      .optional()
      .describe("Facultatif. Omets-le pour chercher dans tous les corpus du périmètre. Pour restreindre : uniquement des identifiants de l’énumération, copiés exactement."),
  };
}

/**
 * What the model is told when it named a corpus outside the scope. It counts: a refused call spends no
 * search or facet budget, so at `MAX_SCOPE_REFUSALS` the model is told to stop (and the run takes the tools away).
 * The handle it named is not repeated; the valid ones are.
 */
function scopeRefusal(turn: Turn, scope: readonly string[]): ModelText {
  turn.counts.scopeRefused++;
  if (turn.counts.scopeRefused >= MAX_SCOPE_REFUSALS) return refuse("Corpus hors périmètre, encore : n’appelle plus d’outil et rédige avec ce que tu as.");
  return refuse(`Corpus hors périmètre. Omets corpus_ids pour chercher dans tout le périmètre, ou choisis parmi : ${scope.join(", ")}.`);
}

/**
 * The ancestors a narrowed read left out, as manifest Parts (no text), found by asking the engine for
 * the missing parents by key until the chain ends. One that cannot be fetched is simply not returned,
 * and the Part under it stays unknown.
 */
async function ancestorsOf(turn: Turn, record_id: string, version_id: string, parts: unknown[]): Promise<unknown[]> {
  const found: unknown[] = [];
  let wanted = missingParents(parts);
  for (let depth = 0; wanted.length && depth < 8; depth++) {
    let result: Json;
    try {
      result = await turn.options.mcp.call("read_record", { record_id, version_id, part_keys: wanted, max_chars: 1 }, turn.options.signal);
    } catch (error) {
      if (turn.options.signal.aborted || !(error instanceof McpToolError)) throw error;
      return found;
    }
    const got = asArray(asObject(asObject(result.version)?.manifest)?.parts);
    if (!got.length) return found;
    found.push(...got);
    wanted = missingParents([...parts, ...found]);
  }
  return found;
}

const QUOTED = /«([^»]{3,200})»|“([^”]{3,200})”|„([^“”]{3,200})[“”]|‹([^›]{3,200})›|"([^"]{3,200})"/gu;
const MAX_NAMED = 2;

/** A title or a span compared as the engine's own title text is: width, case, punctuation and spacing aside. */
export const titleKey = (text: string): string => text.normalize("NFKC").toLocaleLowerCase().replace(/[^\p{L}\p{N}]+/gu, " ").trim();

/**
 * The spans a question puts in quotation marks: the only places it can name a document by its title without a
 * word list in any language. A span is a candidate, nothing more. It counts as a title when the engine returns a
 * document whose title it is (see `runSearch`), so speech, a quoted search term or a title that is only close
 * is never taken for one.
 */
export function quotedSpans(question: string): string[] {
  const seen = new Set<string>();
  const spans: string[] = [];
  for (const match of question.matchAll(QUOTED)) {
    const span = (match.slice(1).find((g) => g !== undefined) ?? "").trim();
    const key = titleKey(span);
    if (!key || seen.has(key)) continue;
    seen.add(key);
    spans.push(span);
  }
  return spans.slice(0, MAX_NAMED);
}

/** What a search gives back: the text for the model and, for a title look-up, the document it found. */
export interface SearchOutcome extends ModelText {
  /** The document with the exact title, and whether the only text found of it is the headline itself. */
  titled?: { record_id: string; version_id: string; headlineOnly: boolean };
}

/** The arguments of a search, as the tool takes them and as the turn itself makes them. */
export interface SearchInput {
  query: string;
  mode?: "lexical" | "semantic" | "hybrid";
  corpus_ids?: string[];
  published_from?: string;
  published_to?: string;
  language?: string;
  limit?: number;
}

/**
 * One search of the turn, whoever asks for it: the model through the `search` tool, or the turn itself for the
 * question as the user wrote it. The scope fence, the search budget, the steps, the egress fence and the ledger are
 * the same for both: there is one way to put evidence in front of the model.
 *
 * `title` makes it the look-up of a quoted span that may be a document's title: a search like any other, on the
 * budget and in the steps, over the same scope, modalities and predicates, of which only a hit whose title is that
 * span is kept. What the model is told is what the engine found: a document with that exact title.
 */
export async function runSearch(turn: Turn, input: SearchInput, title?: string, opening = false): Promise<SearchOutcome> {
  const { scope } = turn.options;
  const scopeSet = new Set(scope);
  const id = turn.stepId();
  const corpora = input.corpus_ids ? [...new Set(input.corpus_ids)] : scope;
  const asked: MetadataFilter[] = [];
  const from = input.published_from ? dateBound(input.published_from, false) : undefined;
  const to = input.published_to ? dateBound(input.published_to, true) : undefined;
  if ((input.published_from && !from) || (input.published_to && !to))
    return refuse("Dates invalides : utilise AAAA-MM-JJ.");
  if (from || to) asked.push({ field: "metadata.published_at", ...(from ? { gte: from } : {}), ...(to ? { lte: to } : {}) });
  if (input.language) asked.push({ field: "metadata.language", any_of: [input.language] });
  const predicates = mergePredicates(turn.options.predicates, asked);
  const base = { kind: "search" as const, query: input.query, mode: input.mode ?? ("hybrid" as const), corpora, filters: filterLabels(predicates) };
  turn.phase("search");
  if (!corpora.every((c) => scopeSet.has(c))) {
    turn.step(id, { ...base, corpora: corpora.filter((c) => scopeSet.has(c)), status: "error", message: STEP_ERRORS.outOfScope });
    return scopeRefusal(turn, scope);
  }
  if (turn.counts.search >= turn.budget.search) {
    turn.budgetExhausted = true;
    turn.step(id, { ...base, status: "error", message: STEP_ERRORS.budget });
    return refuse("Budget de recherches atteint : arrête-toi.");
  }
  turn.counts.search++;
  turn.tell(searchLines(turn, base.query, base.filters, title, opening));
  turn.step(id, { ...base, status: "running" });
  const started = turn.options.now();
  let result: Json;
  try {
    result = await turn.options.mcp.call(
      "search",
      {
        query: input.query,
        corpus_ids: corpora,
        mode: base.mode,
        limit: Math.min(input.limit ?? turn.budget.searchLimit, turn.budget.searchLimit),
        filter: { modalities: [...turn.options.modalities], ...(predicates.length ? { metadata: predicates } : {}) },
      },
      turn.options.signal,
    );
  } catch (error) {
    if (turn.options.signal.aborted || !(error instanceof McpToolError)) throw error;
    turn.step(id, { ...base, status: "error", message: STEP_ERRORS.failed });
    return refuse("La recherche a échoué ; tu peux réessayer autrement.");
  }
  const kept: Evidence[] = [];
  let withheld = 0;
  // Records the ledger takes from a hit once its corpus is known and inside the scope.
  const take = (hit: Json, corpus_id: string): void => {
    const excerpt = asObject(hit.excerpt) as Json;
    const text = asString(excerpt.text) as string;
    const start = asInt(excerpt.start) as number;
    const record_id = asString(hit.record_id) as string;
    const version_id = asString(hit.version_id) as string;
    const part_key = asString(hit.part_key) as string;
    if (!scopeSet.has(corpus_id)) return;
    const meta = modelMetadata(hit.common_metadata);
    const modality = asString(hit.modality) === "audio" ? ("audio" as const) : ("text" as const);
    const published_at = meta.published_at;
    const accepted_at = asString(hit.accepted_at);
    // A source as a reader names it (an address as its host, no provider code), and a title even when the engine has none.
    const rawSource = meta.source ?? asString(asObject(hit.source)?.namespace);
    const source = readableSource(rawSource);
    const title = asString(hit.title) ?? fallbackTitle(asString(asObject(hit.source)?.record_key), { published_at, source: rawSource });
    turn.seen.set(record_id, { corpus_id, title, modality, ...(published_at ? { published_at } : {}), ...(accepted_at ? { accepted_at } : {}), ...(source ? { source } : {}) });
    for (const p of passagesOf(text, start, PASSAGE_CODE_POINTS)) {
      const entry = turn.ledger.add({
        record_id, version_id, corpus_id, part_key, start: p.start, end: p.end, quote: p.text, title, modality,
        ...(published_at ? { published_at } : {}), ...(accepted_at ? { accepted_at } : {}), ...(source ? { source } : {}),
        // No timing yet: a passage cut from a hit is timed from the canonical transcript when it is cited.
        ...(hit.low_confidence === true ? { low_confidence: true } : {}),
      });
      // The same passage found by the title and by the question is shown once.
      if (!kept.includes(entry)) kept.push(entry);
    }
  };
  const unplaced: Json[] = [];
  const wanted = title === undefined ? undefined : titleKey(title);
  const items = asArray(result.items).filter((raw) => wanted === undefined || titleKey(asString(asObject(raw)?.title) ?? "") === wanted);
  for (const raw of items) {
    const hit = asObject(raw);
    if (!hit) continue;
    // The egress fence first (photos and what comes from them), then the turn's own scope:
    // an audio hit in a text-only turn is simply out of scope, and is not withheld media.
    if (!admitHit(hit)) {
      withheld++;
      continue;
    }
    if (!admitHit(hit, turn.options.modalities)) continue;
    const excerpt = asObject(hit.excerpt);
    const text = asString(excerpt?.text);
    const start = asInt(excerpt?.start);
    const end = asInt(excerpt?.end);
    // A hit whose range does not match its text cannot be cited exactly.
    if (!text || start === undefined || end === undefined || codePointLength(text) !== end - start) {
      turn.unverified++;
      continue;
    }
    if (!asString(hit.record_id) || !asString(hit.version_id) || !asString(hit.part_key)) continue;
    // The hit names its corpus, or the search covered one corpus only; otherwise the engine's lookup places it.
    const corpus_id = asString(asObject(hit.source)?.corpus_id) ?? (corpora.length === 1 ? corpora[0] : undefined);
    if (corpus_id) take(hit, corpus_id);
    else unplaced.push(hit);
  }
  if (unplaced.length) {
    const placed = await corporaOf(unplaced.map((h) => ({ record_id: h.record_id as string, version_id: h.version_id as string })), turn.options.lookup, turn.options.signal);
    for (const hit of unplaced) {
      const corpus_id = placed.get(hit.record_id as string);
      // A hit that cannot be placed is left out: the corpus fence fails closed.
      if (corpus_id) take(hit, corpus_id);
      else turn.unverified++;
    }
  }
  if (withheld) {
    turn.withheld += withheld;
    turn.caveat("media_withheld", { count: turn.withheld });
  }
  if (turn.unverified) turn.caveat("unverified_dropped", { count: turn.unverified });
  // The engine's signals belong to the question's own search: a look-up of a title that finds nothing is not one.
  const notes = wanted === undefined ? signals(turn, result) : [];
  // What is told is read from the ledger's own entries, as the engine returned them: a document with this exact title.
  const found = wanted !== undefined ? kept[0] : undefined;
  // The only text the engine returned of that document is its headline: the excerpt is the title, not the document.
  const headlineOnly = found !== undefined && kept.filter((e) => e.record_id === found.record_id).every((e) => titleKey(e.quote) === wanted);
  if (found)
    notes.push(`le moteur a trouvé un document au titre exact : « ${plainTitle(found.title)} » ${[...new Set(kept.map((e) => `[${e.handle}]`))].join(" ")} ; ${headlineOnly ? "cet extrait est le titre lui-même, pas le texte du document ; " : ""}lis-le avec read_record si l’extrait ne suffit pas.`);
  turn.step(id, { ...base, status: "done", hits: kept.length, latency_ms: Math.round(turn.options.now() - started), ...foundOf(kept) });
  const text = framed(turn, kept, notes, wanted === undefined ? "Aucun passage trouvé." : "Aucun document n’a ce titre exact.").text;
  return { text, ...(found ? { titled: { record_id: found.record_id, version_id: found.version_id, headlineOnly } } : {}) };
}

/** What the harness says of a search it runs, from what its step shows: the query, the filters, the count seen. */
function searchLines(turn: Turn, query: string, filters: string[], title: string | undefined, opening: boolean): string[] {
  if (title !== undefined) return [`Je cherche le document intitulé « ${title} ».`, "Je cherche un document cité par son titre."];
  if (opening) return ["Je cherche d’abord la question telle qu’elle est posée."];
  const seen = turn.seen.size;
  const why = seen ? ` pour compléter les ${seen} document${seen > 1 ? "s" : ""} déjà vu${seen > 1 ? "s" : ""}` : "";
  const narrowed = filters.length ? ` (${filters.slice(0, 2).join(", ")})` : "";
  return [`Je cherche « ${query} »${narrowed}${why}.`, `Je lance une nouvelle recherche${why}.`];
}

/** The documents a search kept, one per Record, as the reader names them: never a passage. */
function foundOf(kept: Evidence[]): { found?: FoundRecord[] } {
  const found = new Map<string, FoundRecord>();
  for (const e of kept) {
    if (found.size >= MAX_FOUND_PER_STEP) break;
    if (found.has(e.record_id)) continue;
    found.set(e.record_id, {
      record_id: e.record_id, title: plainTitle(e.title), modality: e.modality,
      ...(e.source ? { source: plainTitle(e.source) } : {}), ...(e.published_at ? { published_at: e.published_at.slice(0, 10) } : {}),
    });
  }
  return found.size ? { found: [...found.values()] } : {};
}

/** The longest query the `search` tool takes; the user's question is clipped to it, never reworded. */
const QUERY_CODE_POINTS = 500;

/**
 * The first search of a turn is the user's own question, as written, over the whole scope. A model's first query is
 * a rewrite of it, often with a language or a date range nobody asked for, and a filter or a rewrite can only lose
 * passages the question itself would have found. So the turn runs it once, before the model is asked anything, and
 * the model starts from its result: nothing is added to the request's predicates, modalities or corpora, the search
 * spends one of the mode's searches like any other, and what it finds is verified like the rest.
 *
 * Returns the exchange as the model's own history (a `search` call and its framed evidence), or nothing when the
 * turn has no search to spend.
 */
export async function searchQuestion(turn: Turn, question: string): Promise<ModelMessage[]> {
  if (turn.budget.search < 1 || !question) return [];
  const query = Array.from(question).slice(0, QUERY_CODE_POINTS).join("");
  const asked: { toolCallId: string; toolName: "search" | "read_record"; input: Record<string, string>; text: string }[] = [];
  // Each quoted span is its own search of the budget, first so that its passages lead the evidence. The question's
  // own search and one search of the model's are kept: a span past that is left to the model.
  const spans = quotedSpans(question).slice(0, Math.max(0, turn.budget.search - 2));
  for (const [i, span] of spans.entries()) {
    const found = await runSearch(turn, { query: span, mode: "hybrid" }, span);
    asked.push({ toolCallId: `initial_title_search_${i + 1}`, toolName: "search", input: { query: span }, text: found.text });
    // A title hit that is only the headline says nothing of the document: its text is read, as a read of the
    // budget, when the model is left a read of its own after it.
    if (found.titled?.headlineOnly && turn.budget.read - turn.counts.read >= 2) {
      const input = { record_id: found.titled.record_id, version_id: found.titled.version_id };
      asked.push({ toolCallId: `initial_title_read_${i + 1}`, toolName: "read_record", input, text: (await runRead(turn, input, true)).text });
    }
  }
  asked.push({ toolCallId: "initial_search", toolName: "search", input: { query }, text: (await runSearch(turn, { query, mode: "hybrid" }, undefined, true)).text });
  return [
    { role: "assistant", content: asked.map((a) => ({ type: "tool-call" as const, toolCallId: a.toolCallId, toolName: a.toolName, input: a.input })) },
    { role: "tool", content: asked.map((a) => ({ type: "tool-result" as const, toolCallId: a.toolCallId, toolName: a.toolName, output: { type: "text" as const, value: a.text } })) },
  ];
}

/** What a read takes, as the `read_record` tool takes it. */
export interface ReadInput {
  record_id: string;
  version_id?: string;
  part_key?: string;
  around_offset?: number;
  offset?: number;
  max_chars?: number;
}

/**
 * One read of the turn, whoever asks for it: the model through `read_record`, or the turn itself for the document a
 * quoted title found (`afterTitle`). The read budget, the steps, the scope, withdrawal and currency checks, the egress
 * fence and the ledger are the same for both. After a title, the headline Part (the Part the manifest gives the role
 * `title`) is left out when the document has any other text, since the title hit already is the headline.
 */
export async function runRead(turn: Turn, input: ReadInput, afterTitle = false): Promise<ModelText> {
  const { scope } = turn.options;
  const scopeSet = new Set(scope);
  const id = turn.stepId();
  const known = turn.seen.get(input.record_id);
  turn.phase("read");
  const base = { kind: "read" as const, record_id: input.record_id, ...(known ? { title: known.title } : {}) };
  if (!known) {
    turn.step(id, { ...base, status: "error", message: STEP_ERRORS.unknownRecord });
    return refuse("Ce document n’a pas été trouvé par une recherche : lis seulement des documents déjà trouvés.");
  }
  if (turn.counts.read >= turn.budget.read) {
    turn.budgetExhausted = true;
    turn.step(id, { ...base, status: "error", message: STEP_ERRORS.budget });
    return refuse("Budget de lectures atteint : arrête-toi.");
  }
  turn.counts.read++;
  turn.tell([
    ...(known && known.title !== "Document sans titre" ? [`Je lis « ${plainTitle(known.title)} » pour situer le passage dans son contexte.`] : []),
    "Je lis un document trouvé pour situer le passage dans son contexte.",
  ]);
  turn.step(id, { ...base, status: "running" });
  const started = turn.options.now();
  const window = Math.min(input.max_chars ?? turn.budget.readChars, turn.budget.readChars);
  let result: Json;
  try {
    result = await turn.options.mcp.call(
      "read_record",
      {
        record_id: input.record_id,
        ...(input.version_id ? { version_id: input.version_id } : {}),
        ...(input.part_key ? { part_keys: [input.part_key] } : {}),
        ...(input.around_offset !== undefined ? { around_offset: input.around_offset } : input.offset !== undefined ? { offset: input.offset } : {}),
        max_chars: window,
      },
      turn.options.signal,
    );
  } catch (error) {
    if (turn.options.signal.aborted || !(error instanceof McpToolError)) throw error;
    turn.step(id, { ...base, status: "error", message: STEP_ERRORS.failed });
    return refuse("La lecture a échoué.");
  }
  const record = asObject(result.record);
  const version = asObject(result.version);
  const corpus_id = asString(asObject(record?.source)?.corpus_id);
  const version_id = asString(version?.version_id);
  if (!corpus_id || !scopeSet.has(corpus_id) || !version_id) {
    turn.step(id, { ...base, status: "error", message: STEP_ERRORS.outOfScope });
    return refuse("Ce document est hors périmètre.");
  }
  if (result.withdrawn !== false || result.is_current !== true) {
    turn.unverified++;
    turn.caveat("unverified_dropped", { count: turn.unverified });
    turn.step(id, { ...base, status: "done", hits: 0, latency_ms: Math.round(turn.options.now() - started) });
    return refuse(
      result.withdrawn === true
        ? "Ce document a été retiré : ne l’utilise pas."
        : "Cette version a été remplacée : relis le document sans version_id pour obtenir la version courante.",
    );
  }
  const kept: Evidence[] = [];
  const manifestParts = asArray(asObject(version?.manifest)?.parts);
  // A read narrowed to some Parts leaves out their parents, and a parent is what says whether a
  // Part is a picture's caption or a recording's transcript: fetch the missing ancestors first.
  const kinds = classifyParts([...manifestParts, ...(await ancestorsOf(turn, input.record_id, version_id, manifestParts))]);
  let candidates: { part_key: string; modality: "text" | "audio"; start: number; end: number; text: string }[] = [];
  for (const raw of manifestParts) {
    const part = asObject(raw);
    const part_key = asString(part?.key);
    const text = asString(asObject(part?.content)?.text);
    // Only text is ever read; a blob is never sent.
    if (!part || !part_key || asString(asObject(part.content)?.kind) !== "text" || text === undefined) continue;
    // Each Part is judged on its own: what a picture produced is withheld, and a Part of a
    // modality outside the turn's scope is left out, whatever the hit that led here was.
    const modality = kinds.get(part_key) ?? "unknown";
    // What a picture produced, and a Part whose provenance could not be resolved, are withheld:
    // missing context never authorizes text.
    if (modality === "media" || modality === "unknown" || mediaDerivedRole(part)) {
      turn.withheld++;
      continue;
    }
    if (!turn.options.modalities.includes(modality)) continue;
    const base0 = asInt(part.window_start) ?? 0;
    for (const p of passagesOf(text, base0, PASSAGE_CODE_POINTS)) candidates.push({ part_key, modality, ...p });
  }
  // After a title, the text is what is not the headline; a document with nothing else is said to be only its headline.
  let headlineOnly = false;
  if (afterTitle) {
    const headlines = new Set(manifestParts.map((part) => (asString(asObject(part)?.role) === "title" ? asString(asObject(part)?.key) : undefined)));
    const text = candidates.filter((c) => !headlines.has(c.part_key));
    headlineOnly = text.length === 0;
    if (!headlineOnly) candidates = text;
  }
  if (turn.withheld) turn.caveat("media_withheld", { count: turn.withheld });
  // Keep the passages nearest the requested position when there are more than the budget allows.
  const centre = input.around_offset ?? input.offset ?? 0;
  if (candidates.length > turn.budget.passagesPerRead)
    candidates = [...candidates].sort((a, b) => Math.abs(a.start - centre) - Math.abs(b.start - centre)).slice(0, turn.budget.passagesPerRead);
  candidates.sort((a, b) => a.start - b.start);
  for (const c of candidates) {
    kept.push(
      turn.ledger.add({
        record_id: input.record_id, version_id, corpus_id, part_key: c.part_key, start: c.start, end: c.end, quote: c.text,
        title: known.title, modality: c.modality,
        ...(known.published_at ? { published_at: known.published_at } : {}), ...(known.accepted_at ? { accepted_at: known.accepted_at } : {}),
        ...(known.source ? { source: known.source } : {}),
      }),
    );
  }
  turn.step(id, { ...base, status: "done", hits: kept.length, latency_ms: Math.round(turn.options.now() - started) });
  const notes = headlineOnly && kept.length ? ["ce document n’a pas d’autre texte que son titre : ne présente pas ce titre comme son contenu."] : [];
  return framed(turn, kept, notes, "Rien à lire dans cette fenêtre.");
}

export function buildTools(turn: Turn): ToolSet {
  const { scope } = turn.options;
  const scopeSet = new Set(scope);

  const search = tool({
    description:
      "Cherche des passages dans les corpus. Renvoie des passages numérotés [n] avec leur provenance. " +
      "Filtres facultatifs : published_from / published_to (AAAA-MM-JJ), language (ex. fr) ; à n’utiliser que si la question les demande explicitement, car un filtre écarte des passages. Sans corpus_ids, la recherche porte sur tout le périmètre.",
    inputSchema: z.object({
      query: z.string().min(1).max(500),
      mode: z.enum(["lexical", "semantic", "hybrid"]).optional(),
      ...corpusChoice(scope),
      published_from: z.string().max(40).optional(),
      published_to: z.string().max(40).optional(),
      language: z.string().min(2).max(12).optional(),
      limit: z.number().int().min(1).max(20).optional(),
    }),
    execute: async (input) => ({ text: (await runSearch(turn, input)).text }),
    toModelOutput: ({ output }) => ({ type: "text", value: (output as ModelText).text }),
  });

  const readRecord = tool({
    description:
      "Lit le texte autour d’un passage déjà fourni. Recopie tels quels les champs du `lecture` de ce passage (record_id, version_id, part_key, around_offset) ; n’en invente aucun. " +
      "Renvoie les passages voisins numérotés [n]. Ne lit que des documents trouvés par une recherche.",
    inputSchema: z.object({
      record_id: z.string().min(1).max(200),
      version_id: z.string().min(1).max(200).optional(),
      part_key: z.string().min(1).max(200).optional(),
      around_offset: z.number().int().min(0).optional(),
      offset: z.number().int().min(0).optional(),
      max_chars: z.number().int().min(200).max(6000).optional(),
    }),
    execute: (input) => runRead(turn, input),
    toModelOutput: ({ output }) => ({ type: "text", value: (output as ModelText).text }),
  });

  // The one public channel of the model: a sentence for the reader about its next move. Optional, free
  // of budget, and answered the same whatever the server did with it.
  const announce = tool({
    description:
      "Facultatif. Dis au lecteur, en une phrase courte (moins de 25 mots), ce que tu vas chercher ou lire et pourquoi, dans la langue de la question, " +
      "par exemple « Je cherche les déclarations de mars 2025 pour compléter la chronologie ». Appelle-le dans le même tour que l’outil qu’il annonce. " +
      "Le lecteur voit cette phrase : jamais d’identifiant, de numéro de passage, de lien ni d’extrait de document.",
    inputSchema: z.object({ phrase: z.string().min(1).max(600) }),
    execute: async ({ phrase }) => {
      turn.narrate(phrase);
      return { text: "Noté." };
    },
    toModelOutput: ({ output }) => ({ type: "text", value: (output as ModelText).text }),
  });

  const facets = tool({
    description:
      "Compte les documents par valeur de champ (language, subjects, tags, country, place, source, source_type, author) ou par date (published_at avec interval day|month|year), " +
      "pour savoir ce que contiennent les corpus avant de chercher. Ne renvoie pas de passages. Seuls ces champs sont comptés.",
    inputSchema: z.object({
      fields: z.array(z.object({ field: z.enum(FACET_FIELDS), interval: z.enum(["day", "month", "year"]).optional(), limit: z.number().int().min(1).max(30).optional() })).min(1).max(4),
      ...corpusChoice(scope),
    }),
    async execute(input): Promise<ModelText> {
      const id = turn.stepId();
      const corpora = input.corpus_ids ? [...new Set(input.corpus_ids)] : scope;
      const base = { kind: "facets" as const, corpora, filters: filterLabels(turn.options.predicates) };
      turn.phase("scope");
      if (!corpora.every((c) => scopeSet.has(c))) {
        turn.step(id, { ...base, corpora: corpora.filter((c) => scopeSet.has(c)), status: "error", message: STEP_ERRORS.outOfScope });
        return scopeRefusal(turn, scope);
      }
      if (turn.counts.facets >= turn.budget.facets) {
        turn.budgetExhausted = turn.budget.facets > 0;
        turn.step(id, { ...base, status: "error", message: STEP_ERRORS.budget });
        return refuse("Plus de comptages disponibles.");
      }
      turn.counts.facets++;
      turn.tell(["Je regarde ce que contiennent les corpus (dates, langues, sujets) pour cibler les recherches."]);
      turn.step(id, { ...base, status: "running" });
      const started = turn.options.now();
      const fields = input.fields.map((f) => ({ ...f, field: field(f.field), ...(f.field === "published_at" && !f.interval ? { interval: "month" as const } : {}) }));
      let results: Json[];
      try {
        // The engine counts one modality at a time, so each modality of the turn is counted on its own:
        // what a photo carries is never in a count the model reads, and the counts are merged here.
        results = await Promise.all(
          turn.options.modalities.map((modality) =>
            turn.options.mcp.call(
              "facets",
              { corpus_ids: corpora, fields, modality, accuracy: "fast", ...(turn.options.predicates.length ? { filter: { metadata: turn.options.predicates } } : {}) },
              turn.options.signal,
            ),
          ),
        );
      } catch (error) {
        if (turn.options.signal.aborted || !(error instanceof McpToolError)) throw error;
        turn.step(id, { ...base, status: "error", message: STEP_ERRORS.failed });
        return refuse("Le comptage a échoué.");
      }
      const counted = new Map<string, Map<string, number>>();
      for (const result of results) {
        for (const raw of asArray(result.items)) {
          const item = asObject(raw);
          const name = asString(item?.field);
          if (!name) continue;
          const values = counted.get(name) ?? new Map<string, number>();
          counted.set(name, values);
          for (const bucket of asArray(item?.buckets).map(asObject)) {
            if (!bucket) continue;
            const value = String(bucket.value).slice(0, 80);
            values.set(value, (values.get(value) ?? 0) + (asInt(bucket.count) ?? 0));
          }
        }
      }
      // What a chart may plot: exactly what was counted, under the field name the model reads. A value counted again over
      // another scope is ambiguous, and no longer plottable.
      for (const [name, values] of counted) {
        const key = name.replace(/^metadata\./u, "");
        const known = turn.facetCounts.get(key) ?? new Map<string, number>();
        turn.facetCounts.set(key, known);
        for (const [value, count] of values) known.set(value, known.has(value) && known.get(value) !== count ? Number.NaN : count);
      }
      const lines = [...counted].map(([name, values]) => {
        // Dates read oldest first; any other field, most frequent first.
        const ordered = [...values].sort((a, b) => (name.endsWith("published_at") ? a[0].localeCompare(b[0]) : b[1] - a[1]));
        return `${name} : ${ordered.slice(0, 12).map(([value, count]) => `${value} (${count})`).join(", ") || "aucune valeur"}`;
      });
      const notes = results.flatMap((result) => signals(turn, result));
      turn.step(id, { ...base, status: "done", hits: lines.length, latency_ms: Math.round(turn.options.now() - started) });
      return { text: `${lines.join("\n") || "Aucun comptage."}${notes.length ? `\n\nSignaux :\n${[...new Set(notes)].map((n) => `- ${n}`).join("\n")}` : ""}` };
    },
    toModelOutput: ({ output }) => ({ type: "text", value: (output as ModelText).text }),
  });

  return turn.budget.facets > 0 ? { search, read_record: readRecord, facets, annoncer: announce } : { search, read_record: readRecord, annoncer: announce };
}
