// The three tools the model may call. Each one:
//   1. fences the call to the turn's corpus scope and budget before any engine call;
//   2. calls the engine over MCP and reduces the result to what the egress rule admits;
//   3. records passages in the ledger with engine-observed offsets;
//   4. reports a sanitized `data-step` to the browser;
//   5. returns the model nothing but nonce-framed evidence text.
// The engine's raw result never leaves `execute`: it is not returned, streamed or logged.
import { tool, type ToolSet } from "ai";
import { z } from "zod";
import { codePointLength, passagesOf } from "./codepoints.ts";
import type { MetadataFilter } from "./contract.ts";
import { admitHit, admitPart, modelMetadata } from "./egress.ts";
import { frameEvidence, type Evidence } from "./ledger.ts";
import { McpToolError } from "./mcp.ts";
import { corporaOf } from "./verify.ts";
import { filterLabels, STEP_ERRORS, type Turn } from "./turn.ts";
import { asArray, asInt, asObject, asString, type Json } from "./util.ts";

/** What a tool returns to the model loop: text, already framed and fenced. */
interface ModelText {
  text: string;
}

const PASSAGE_CODE_POINTS = 480;
const field = (name: string): string => (name.startsWith("metadata.") ? name : `metadata.${name}`);

const DAY = /^\d{4}-\d{2}-\d{2}$/u;
const INSTANT = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/u;

/** A date the model gave, as the RFC 3339 bound the engine takes, or undefined when it is not a date. */
export function dateBound(value: string, end: boolean): string | undefined {
  if (DAY.test(value)) return end ? `${value}T23:59:59.999Z` : `${value}T00:00:00Z`;
  return INSTANT.test(value) ? value : undefined;
}

/**
 * The turn's mandatory predicates plus what the model asked to narrow by. The model
 * can only narrow: a bound is combined with the mandatory one by taking the tighter
 * value, and a value list on a mandatory field is the mandatory one.
 */
export function mergePredicates(mandatory: MetadataFilter[], asked: MetadataFilter[]): MetadataFilter[] {
  const merged = new Map<string, MetadataFilter>();
  for (const p of mandatory) merged.set(field(p.field), { ...p, field: field(p.field) });
  for (const p of asked) {
    const key = field(p.field);
    const known = merged.get(key);
    if (!known) {
      merged.set(key, { ...p, field: key });
      continue;
    }
    const gte = [known.gte, p.gte].filter((v): v is string => Boolean(v)).sort().at(-1);
    const lte = [known.lte, p.lte].filter((v): v is string => Boolean(v)).sort()[0];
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
  const body = entries.length ? entries.map((e) => frameEvidence(e, turn.options.nonce)).join("\n\n") : empty;
  return { text: notes.length ? `${body}\n\nSignaux :\n${notes.map((n) => `- ${n}`).join("\n")}` : body };
}

const refuse = (message: string): ModelText => ({ text: message });

export function buildTools(turn: Turn): ToolSet {
  const { scope } = turn.options;
  const scopeSet = new Set(scope);

  const search = tool({
    description:
      "Cherche des passages dans les corpus. Renvoie des passages numérotés [n] avec leur provenance. " +
      "Filtres facultatifs : published_from / published_to (AAAA-MM-JJ), language (ex. fr). Un corpus hors périmètre est refusé.",
    inputSchema: z.object({
      query: z.string().min(1).max(500),
      mode: z.enum(["lexical", "semantic", "hybrid"]).optional(),
      corpus_ids: z.array(z.string().min(1)).min(1).max(16).optional(),
      published_from: z.string().max(40).optional(),
      published_to: z.string().max(40).optional(),
      language: z.string().min(2).max(12).optional(),
      limit: z.number().int().min(1).max(20).optional(),
    }),
    async execute(input): Promise<ModelText> {
      const id = turn.stepId();
      const corpora = input.corpus_ids ?? scope;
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
        return refuse("Corpus hors périmètre : choisis parmi les corpus de la recherche.");
      }
      if (turn.counts.search >= turn.budget.search) {
        turn.budgetExhausted = true;
        turn.step(id, { ...base, status: "error", message: STEP_ERRORS.budget });
        return refuse("Budget de recherches atteint : arrête-toi.");
      }
      turn.counts.search++;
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
        const title = asString(hit.title) ?? "Document sans titre";
        const published_at = meta.published_at;
        const accepted_at = asString(hit.accepted_at);
        const source = meta.source ?? asString(asObject(hit.source)?.namespace);
        turn.seen.set(record_id, { corpus_id, title, modality, ...(published_at ? { published_at } : {}), ...(accepted_at ? { accepted_at } : {}), ...(source ? { source } : {}) });
        for (const p of passagesOf(text, start, PASSAGE_CODE_POINTS)) {
          kept.push(
            turn.ledger.add({
              record_id, version_id, corpus_id, part_key, start: p.start, end: p.end, quote: p.text, title, modality,
              ...(published_at ? { published_at } : {}), ...(accepted_at ? { accepted_at } : {}), ...(source ? { source } : {}),
        // No timing yet: a passage cut from a hit is timed from the canonical transcript when it is cited.
              ...(hit.low_confidence === true ? { low_confidence: true } : {}),
            }),
          );
        }
      };
      const unplaced: Json[] = [];
      for (const raw of asArray(result.items)) {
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
      const notes = signals(turn, result);
      turn.step(id, { ...base, status: "done", hits: kept.length, latency_ms: Math.round(turn.options.now() - started) });
      return framed(turn, kept, notes, "Aucun passage trouvé.");
    },
    toModelOutput: ({ output }) => ({ type: "text", value: (output as ModelText).text }),
  });

  const readRecord = tool({
    description:
      "Lit un document déjà trouvé par `search` (record_id, et version_id du passage) autour d’une position : around_offset = début du passage. " +
      "Renvoie les passages voisins numérotés [n]. Ne lit que des documents trouvés par une recherche.",
    inputSchema: z.object({
      record_id: z.string().min(1).max(200),
      version_id: z.string().min(1).max(200).optional(),
      part_key: z.string().min(1).max(200).optional(),
      around_offset: z.number().int().min(0).optional(),
      offset: z.number().int().min(0).optional(),
      max_chars: z.number().int().min(200).max(6000).optional(),
    }),
    async execute(input): Promise<ModelText> {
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
      const parts = asArray(asObject(version?.manifest)?.parts).map(asObject);
      let candidates: { part_key: string; start: number; end: number; text: string }[] = [];
      for (const part of parts) {
        if (!part || !admitPart(part)) {
          if (part) turn.withheld++;
          continue;
        }
        const part_key = asString(part.key);
        const text = asString(asObject(part.content)?.text);
        if (!part_key || text === undefined) continue;
        const base0 = asInt(part.window_start) ?? 0;
        for (const p of passagesOf(text, base0, PASSAGE_CODE_POINTS)) candidates.push({ part_key, ...p });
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
            title: known.title, modality: known.modality,
            ...(known.published_at ? { published_at: known.published_at } : {}), ...(known.accepted_at ? { accepted_at: known.accepted_at } : {}),
            ...(known.source ? { source: known.source } : {}),
          }),
        );
      }
      turn.step(id, { ...base, status: "done", hits: kept.length, latency_ms: Math.round(turn.options.now() - started) });
      return framed(turn, kept, [], "Rien à lire dans cette fenêtre.");
    },
    toModelOutput: ({ output }) => ({ type: "text", value: (output as ModelText).text }),
  });

  const facets = tool({
    description:
      "Compte les documents par valeur de champ (metadata.language, metadata.subjects, …) ou par date (metadata.published_at avec interval day|month|year), " +
      "pour savoir ce que contiennent les corpus avant de chercher. Ne renvoie pas de passages.",
    inputSchema: z.object({
      fields: z.array(z.object({ field: z.string().min(1).max(80), interval: z.enum(["day", "month", "year"]).optional(), limit: z.number().int().min(1).max(30).optional() })).min(1).max(4),
      corpus_ids: z.array(z.string().min(1)).min(1).max(16).optional(),
    }),
    async execute(input): Promise<ModelText> {
      const id = turn.stepId();
      const corpora = input.corpus_ids ?? scope;
      const base = { kind: "facets" as const, corpora, filters: filterLabels(turn.options.predicates) };
      turn.phase("scope");
      if (!corpora.every((c) => scopeSet.has(c))) {
        turn.step(id, { ...base, corpora: corpora.filter((c) => scopeSet.has(c)), status: "error", message: STEP_ERRORS.outOfScope });
        return refuse("Corpus hors périmètre.");
      }
      if (turn.counts.facets >= turn.budget.facets) {
        turn.budgetExhausted = turn.budget.facets > 0;
        turn.step(id, { ...base, status: "error", message: STEP_ERRORS.budget });
        return refuse("Plus de comptages disponibles.");
      }
      turn.counts.facets++;
      turn.step(id, { ...base, status: "running" });
      const started = turn.options.now();
      let result: Json;
      try {
        result = await turn.options.mcp.call(
          "facets",
          { corpus_ids: corpora, fields: input.fields.map((f) => ({ ...f, field: field(f.field) })), accuracy: "fast", ...(turn.options.predicates.length ? { filter: { metadata: turn.options.predicates } } : {}) },
          turn.options.signal,
        );
      } catch (error) {
        if (turn.options.signal.aborted || !(error instanceof McpToolError)) throw error;
        turn.step(id, { ...base, status: "error", message: STEP_ERRORS.failed });
        return refuse("Le comptage a échoué.");
      }
      const lines: string[] = [];
      for (const raw of asArray(result.items)) {
        const item = asObject(raw);
        const name = asString(item?.field);
        if (!name) continue;
        const buckets = asArray(item?.buckets)
          .map(asObject)
          .filter((b): b is Json => b !== undefined)
          .slice(0, 12)
          .map((b) => `${String(b.value).slice(0, 80)} (${asInt(b.count) ?? "?"})`);
        lines.push(`${name} : ${buckets.join(", ") || "aucune valeur"}`);
      }
      const notes = signals(turn, result);
      turn.step(id, { ...base, status: "done", hits: lines.length, latency_ms: Math.round(turn.options.now() - started) });
      return { text: `${lines.join("\n") || "Aucun comptage."}${notes.length ? `\n\nSignaux :\n${notes.map((n) => `- ${n}`).join("\n")}` : ""}` };
    },
    toModelOutput: ({ output }) => ({ type: "text", value: (output as ModelText).text }),
  });

  return turn.budget.facets > 0 ? { search, read_record: readRecord, facets } : { search, read_record: readRecord };
}
