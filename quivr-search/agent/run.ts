// One turn of the research agent, as a UIMessageStream.
//
//   research  a tool loop (search / read_record / facets) the model drives, within a budget;
//   verify    the evidence is checked: not withdrawn, the current Version;
//   synthesize the answer is written from the verified evidence only, with no tools,
//              and only verified `[n]` handles reach the browser.
//
// Nothing the browser receives comes from the model except answer text. Reasoning,
// tool arguments and tool results are consumed here and never written.
import { randomBytes, randomUUID } from "node:crypto";
import {
  createUIMessageStream,
  pruneMessages,
  stepCountIs,
  streamText,
  type LanguageModelUsage,
  type ModelMessage,
} from "ai";
import { codePointLength } from "./codepoints.ts";
import type { AgentConfig } from "./config.ts";
import { ABSTENTION_TEXT, FILTERED_TEXT, type AgentUsage } from "./contract.ts";
import { AnswerGate } from "./gate.ts";
import { ViewBuilder } from "./view.ts";
import { catalogPrompt, specHandles } from "../src/lib/viewCatalog.ts";
import { createJsonRenderTransform, SPEC_DATA_PART_TYPE } from "@json-render/core";
import type { ImageData } from "./contract.ts";
import { searchTurnImages, type ImageSearch } from "./images.ts";
import { citationOf, frameEvidence, type Evidence } from "./ledger.ts";
import { connectMcp, type McpGateway } from "./mcp.ts";
import { researchSystem, synthesisPrompt, synthesisSystem } from "./prompt.ts";
import { codeCategory, paramCategory } from "./error-fields.ts";
import { modelFor } from "./provider.ts";
import { providerRefusal } from "./refusal.ts";
import type { ParsedRequest } from "./request.ts";
import { buildTools, searchQuestion } from "./tools.ts";
import { MAX_SCOPE_REFUSALS, Turn, type Chunk } from "./turn.ts";
import { reachableCorpora, verifyCurrent, verifyPassages, type Lookup } from "./verify.ts";

/** The only text a browser gets about a failure. Never provider, engine or exception text. */
export const FAILURE_TEXT = "L’agent n’a pas pu terminer la recherche. Réessayez dans un instant.";

export interface TurnLog {
  event: "agent_turn";
  model: string;
  mode: string;
  /** `filtered`: the provider's safety filter refused the request (see refusal.ts); a decision, not a failure. */
  outcome: "ok" | "aborted" | "error" | "filtered";
  steps: number;
  tool_calls: number;
  total_tokens: number;
  duration_ms: number;
  /** An error's class and HTTP status, never its message: a message may echo prompts or results. */
  error_class?: string;
  error_status?: number;
  /** The category of the provider's `error.code` and `error.param`: a known value, or `other` (see error-fields.ts). Never the value. */
  error_code?: string;
  error_param?: string;
  /** `filtered` only: the allowlisted names present in the provider's refusal (a fixed list; present is not "fired"). */
  error_markers?: string[];
  /** Where the failure was: the research loop (with its step, from 0, and whether the request offered tools) or the synthesis. */
  error_stage?: "research" | "synthesis";
  error_step?: number;
  error_tools?: boolean;
}

export interface RunDeps {
  config: AgentConfig;
  lookup: Lookup;
  /** Makes the cited Records openable by this browser session. */
  seed?: (items: { record_id: string; corpus_id: string }[]) => void;
  log?: (entry: TurnLog) => void;
  /** The server's image search, for the photos shown beside the answer and never sent to the model. */
  images?: ImageSearch;
  fetch?: typeof fetch;
  now?: () => number;
  today?: () => string;
  connect?: typeof connectMcp;
}

const sum = (n: number | undefined): number => (typeof n === "number" && Number.isFinite(n) ? n : 0);

/** The usage of generation steps, as the contract reports it. */
export function usageOf(steps: { usage: LanguageModelUsage }[], toolCalls: number): AgentUsage {
  let input = 0;
  let output = 0;
  let total = 0;
  let reported = true;
  for (const { usage } of steps) {
    const stepTotal = usage.totalTokens ?? (usage.inputTokens !== undefined || usage.outputTokens !== undefined ? sum(usage.inputTokens) + sum(usage.outputTokens) : undefined);
    if (stepTotal === undefined) reported = false;
    input += sum(usage.inputTokens);
    output += sum(usage.outputTokens);
    total += sum(stepTotal);
  }
  return { steps: steps.length, total_tokens: total, input_tokens: input, output_tokens: output, usage_reported: reported, tool_calls: toolCalls };
}

const TOOL_RESULT_HEAD = /^\[\d+\] .*$/gmu;

/**
 * Compaction of the research loop's memory: tool results older than the last
 * `keep` are replaced by the list of passage headings they recorded. The ledger
 * still holds the passages, and the final answer is written from it.
 */
export function compactMessages(messages: ModelMessage[], keep = 2): ModelMessage[] {
  const toolIndexes = messages.flatMap((m, i) => (m.role === "tool" ? [i] : []));
  const old = new Set(toolIndexes.slice(0, Math.max(0, toolIndexes.length - keep)));
  return messages.map((m, i) => {
    if (m.role !== "tool" || !old.has(i)) return m;
    return {
      ...m,
      content: m.content.map((part) => {
        if (part.type !== "tool-result" || part.output.type !== "text") return part;
        const heads = part.output.value.match(TOOL_RESULT_HEAD);
        return heads ? { ...part, output: { type: "text" as const, value: `(déjà consigné) ${heads.join(" ; ")}` } } : part;
      }),
    };
  });
}

/** The last stage before the wire: only the parts of the contract pass, stripped of provider metadata. */
export function allowlist(): TransformStream<Chunk, Chunk> {
  return new TransformStream<Chunk, Chunk>({
    transform(chunk, controller) {
      switch (chunk.type) {
        case "start":
          controller.enqueue({ type: "start", ...(chunk.messageId ? { messageId: chunk.messageId } : {}), messageMetadata: chunk.messageMetadata });
          return;
        case "finish":
          controller.enqueue({ type: "finish", ...(chunk.finishReason ? { finishReason: chunk.finishReason } : {}) });
          return;
        case "message-metadata":
          controller.enqueue({ type: "message-metadata", messageMetadata: chunk.messageMetadata });
          return;
        case "start-step":
        case "finish-step":
          controller.enqueue({ type: chunk.type });
          return;
        case "text-start":
        case "text-end":
          controller.enqueue({ type: chunk.type, id: chunk.id });
          return;
        case "text-delta":
          controller.enqueue({ type: "text-delta", id: chunk.id, delta: chunk.delta });
          return;
        case "source-document":
          controller.enqueue({ type: "source-document", sourceId: chunk.sourceId, mediaType: chunk.mediaType, title: chunk.title });
          return;
        case "error":
          controller.enqueue({ type: "error", errorText: FAILURE_TEXT });
          return;
        case "abort":
          controller.enqueue({ type: "abort" });
          return;
        case "data-phase":
        case "data-step":
        case "data-narration":
        case "data-citation":
        case "data-caveat":
        case "data-images":
        case "data-spec":
          controller.enqueue({ type: chunk.type, id: chunk.id, data: chunk.data } as Chunk);
          return;
        default:
          // reasoning-*, tool-*, file, source-url, any other data-*: never leaves the server.
          return;
      }
    },
  });
}

const errorStatus = (error: unknown): number | undefined => {
  const status = (error as { statusCode?: unknown; status?: unknown } | null)?.statusCode ?? (error as { status?: unknown } | null)?.status;
  return typeof status === "number" ? status : undefined;
};

/** What a failure adds to the log: a refusal by the provider's filter as fixed fields, any other failure as the category of its code and parameter. */
function failureFields(error: unknown): Pick<TurnLog, "error_code" | "error_param" | "error_markers"> {
  const refusal = providerRefusal(error);
  if (refusal) return { error_code: "content_filter", ...(refusal.markers.length ? { error_markers: refusal.markers } : {}) };
  const [code, param] = [codeCategory(error), paramCategory(error)];
  return { ...(code ? { error_code: code } : {}), ...(param ? { error_param: param } : {}) };
}

/** The counts a view may chart, as the answer step reads them: one line per field, its values oldest or most frequent first. */
export function countLines(counts: ReadonlyMap<string, ReadonlyMap<string, number>>): string[] {
  return [...counts]
    .map(([field, values]) => {
      const kept = [...values].filter(([, n]) => Number.isFinite(n));
      const ordered = kept.sort((a, b) => (field === "published_at" ? a[0].localeCompare(b[0]) : b[1] - a[1]));
      return kept.length ? `${field} : ${ordered.slice(0, 30).map(([value, n]) => `${value} (${n})`).join(", ")}` : "";
    })
    .filter(Boolean);
}

export function runTurn(deps: RunDeps, request: ParsedRequest, signal: AbortSignal): ReadableStream<Chunk> {
  const now = deps.now ?? (() => performance.now());
  const startedAt = now();
  const messageId = `msg_${randomUUID()}`;
  const metadata = { model: request.model, mode: request.mode } as const;
  let logged = false;
  // Where the turn is, for the log of a failure: set as each model request is prepared, cleared once the research is over.
  let where: Pick<TurnLog, "error_stage" | "error_step" | "error_tools"> = {};
  let usage: AgentUsage = { steps: 0, total_tokens: 0, input_tokens: 0, output_tokens: 0, usage_reported: false, tool_calls: 0 };
  const log = (outcome: TurnLog["outcome"], error?: unknown): void => {
    if (logged) return;
    logged = true;
    deps.log?.({
      event: "agent_turn", model: request.model, mode: request.mode, outcome, steps: usage.steps, tool_calls: usage.tool_calls,
      total_tokens: usage.total_tokens, duration_ms: Math.round(now() - startedAt),
      ...(error instanceof Error ? { error_class: error.name } : {}), ...(errorStatus(error) !== undefined ? { error_status: errorStatus(error) } : {}),
      ...(error !== undefined ? { ...failureFields(error), ...where } : {}),
    });
  };

  const stream = createUIMessageStream<never>({
    onError: (error) => {
      log(signal.aborted ? "aborted" : "error", error);
      return FAILURE_TEXT;
    },
    execute: async ({ writer }) => {
      const write = (chunk: Chunk): void => writer.write(chunk as never);
      const { config } = deps;
      write({ type: "start", messageId, messageMetadata: metadata });
      const nonce = randomBytes(12).toString("hex");
      const mcp: McpGateway = await (deps.connect ?? connectMcp)({ url: config.mcpUrl, key: config.mcpKey, correlationId: messageId, signal });
      try {
        // Which of the turn's corpora the agent's own key reaches: the others are reported and left out.
        const reachable = await reachableCorpora(mcp, signal);
        const scope = reachable ? request.corpora.filter((c) => reachable.has(c)) : request.corpora;
        const turn = new Turn({ scope, predicates: request.predicates, modalities: request.modalities, mode: request.mode, nonce, mcp, lookup: deps.lookup, signal, write, now });
        // The provider's safety filter refused the request. That is final: the turn ends in fixed words, and nothing is
        // retried, rerouted to another model, rephrased or stripped of context to get past it. `wrote`: text of the
        // answer is already out, so only the caveat follows.
        const finishFiltered = (error: unknown, steps: { usage: LanguageModelUsage }[], wrote: boolean): void => {
          if (!wrote) {
            const id = `t_${randomUUID()}`;
            write({ type: "text-start", id });
            write({ type: "text-delta", id, delta: FILTERED_TEXT });
            write({ type: "text-end", id });
          }
          turn.caveat("provider_filtered");
          turn.finishPhase();
          usage = usageOf(steps, turn.toolCalls);
          write({ type: "message-metadata", messageMetadata: { ...metadata, usage } });
          write({ type: "finish", finishReason: "content-filter" });
          log("filtered", error);
        };
        const unreachable = request.corpora.filter((c) => !scope.includes(c));
        if (unreachable.length) turn.caveat("excluded_corpora", { corpora: unreachable });
        if (!scope.length) {
          // Nothing to search: the refusal is the server's, and no model is asked.
          const id = `t_${randomUUID()}`;
          write({ type: "text-start", id });
          write({ type: "text-delta", id, delta: ABSTENTION_TEXT });
          write({ type: "text-end", id });
          turn.caveat("abstention");
          usage = usageOf([], 0);
          write({ type: "message-metadata", messageMetadata: { ...metadata, usage } });
          write({ type: "finish", finishReason: "stop" });
          log("ok");
          return;
        }
        const { model, providerOptions, settings, keepReasoning } = modelFor(config, request.model, deps.fetch);
        const today = (deps.today ?? (() => new Date().toISOString().slice(0, 10)))();
        const conversation: ModelMessage[] = request.history.map((m) => ({ role: m.role, content: m.text }));
        const question = request.history.at(-1)?.text ?? "";
        // The photos beside the answer: searched by the harness with the question as the user wrote it, over the same
        // corpora and predicates, while the model researches. Nothing of them is ever given to the model.
        let found: ImageData[] = [];
        const photos = searchTurnImages(deps.images, { question, corpora: scope, predicates: request.predicates }, signal).then((images) => (found = images));

        // 1. Research.
        const tools = buildTools(turn);
        // The user's own words are searched first, over the whole scope, before any model-written query. A
        // follow-up is not: it leans on the conversation before it, which only the model reads.
        const initial = config.initialSearch && request.history.filter((m) => m.role === "user").length === 1 ? await searchQuestion(turn, question) : [];
        let failure: unknown;
        const research = streamText({
          model,
          system: researchSystem({ mode: request.mode, nonce, today, corpora: scope, modalities: request.modalities, initial: initial.length > 0 }),
          messages: [...conversation, ...initial],
          tools,
          stopWhen: stepCountIs(turn.budget.steps),
          providerOptions,
          ...settings,
          abortSignal: signal,
          // Errors of a stream are reported, not thrown: keep the first and raise it below.
          onError: ({ error }) => {
            failure ??= error;
          },
          prepareStep: ({ stepNumber, messages }) => {
            // Reasoning goes back only where the provider needs it to continue statelessly.
            const compact = compactMessages(pruneMessages({ messages, reasoning: keepReasoning ? "none" : "all" }));
            const spent =
              turn.counts.search >= turn.budget.search && turn.counts.read >= turn.budget.read && turn.counts.facets >= turn.budget.facets;
            // A model that keeps naming corpora outside the scope spends no budget: past its refusals, no more tools.
            if (stepNumber >= turn.budget.steps - 1 || spent || turn.counts.scopeRefused >= MAX_SCOPE_REFUSALS) {
              // The last step carries no tools: whatever the model writes ends the loop.
              if (stepNumber >= turn.budget.steps - 1 && stepNumber > 0) turn.budgetExhausted = true;
              where = { error_stage: "research", error_step: stepNumber, error_tools: false };
              return { activeTools: [], messages: compact };
            }
            where = { error_stage: "research", error_step: stepNumber, error_tools: true };
            return { messages: compact };
          },
        });
        await research.consumeStream({ onError: (error) => void (failure ??= error) });
        signal.throwIfAborted();
        if (failure) {
          if (!providerRefusal(failure)) throw failure;
          finishFiltered(failure, [], false);
          return;
        }
        where = {};
        const steps = (await research.steps).map((s) => ({ usage: s.usage }));

        // 2. Verify.
        turn.phase("verify");
        const passages = turn.ledger.all().length;
        if (passages) turn.tell([`Je vérifie ${passages} passage${passages > 1 ? "s" : ""} contre le texte en vigueur de chaque document.`], true);
        const verifyId = turn.stepId();
        turn.step(verifyId, { kind: "lookup", status: "running" });
        const { ok, dropped } = await verifyCurrent(turn.ledger.all(), deps.lookup, signal);
        turn.ledger.remove(dropped.map((e) => e.handle));
        if (dropped.length) {
          turn.unverified += dropped.length;
          turn.caveat("unverified_dropped", { count: turn.unverified });
        }
        // The evidence the answer may use, within its budget, and checked against the engine's canonical
        // text *before* it is offered: a handle the model is given is a handle that was verified, so the
        // text, the citations and the caveats of the answer cannot disagree.
        const budgeted: Evidence[] = [];
        let spentCodePoints = 0;
        for (const e of ok) {
          const cost = codePointLength(e.quote) + 80;
          if (spentCodePoints + cost > turn.budget.packetCodePoints) break;
          spentCodePoints += cost;
          budgeted.push(e);
        }
        turn.step(verifyId, { kind: "lookup", status: "done", checked: ok.length + dropped.length, hits: budgeted.length });
        const rereadId = turn.stepId();
        if (budgeted.length) turn.step(rereadId, { kind: "lookup", status: "running" });
        const checked = await verifyPassages(budgeted, mcp, signal);
        const offered = checked.ok;
        turn.ledger.remove(checked.dropped.map((e) => e.handle));
        if (checked.dropped.length) {
          turn.unverified += checked.dropped.length;
          turn.caveat("unverified_dropped", { count: turn.unverified });
        }
        if (budgeted.length) turn.step(rereadId, { kind: "lookup", status: "done", checked: budgeted.length, hits: offered.length });

        // 3. Synthesize.
        turn.phase("synthesize");
        if (offered.length) turn.tell([`Je rédige la réponse à partir de ${offered.length} passage${offered.length > 1 ? "s" : ""} vérifié${offered.length > 1 ? "s" : ""}.`], true);
        const gate = new AnswerGate(new Set(offered.map((e) => e.handle)), new Map(offered.map((e) => [e.handle, e.quote])));
        const textId = `t_${randomUUID()}`;
        let synthesisSteps: { usage: LanguageModelUsage }[] = [];
        let textOpen = false;
        let wrote = false;
        // The citations of the answer are the verified markers of the text actually published. The gate
        // verifies a claim before it releases it (agent/claims.ts), so a citation is written right after
        // the text that first carries its marker, while the answer streams, and never before it.
        const announced = new Set<number>();
        const sources = new Set<string>();
        const announce = (backing: ReadonlySet<number> = new Set()): void => {
          for (const e of offered) {
            if (announced.has(e.handle) || !(gate.cited.has(e.handle) || backing.has(e.handle))) continue;
            announced.add(e.handle);
            write({ type: "data-citation", id: `c${e.handle}`, data: citationOf(e) });
            const sourceId = `${e.record_id}@${e.version_id}`;
            if (!sources.has(sourceId)) {
              sources.add(sourceId);
              write({ type: "source-document", sourceId, mediaType: "text/plain", title: e.title });
            }
          }
        };
        const emit = (text: string): void => {
          if (!text) return;
          wrote = true;
          if (!textOpen) {
            write({ type: "text-start", id: textId });
            textOpen = true;
          }
          write({ type: "text-delta", id: textId, delta: text });
          announce();
        };
        // The visual view the model may compose from the catalog, verified leaf by leaf against this turn's evidence.
        const view =
          config.views && offered.length
            ? new ViewBuilder(
                () => ({ quotes: new Map(offered.map((e) => [e.handle, e.quote])), counts: turn.facetCounts, images: found }),
                (data) => write({ type: "data-spec", data } as Chunk),
              )
            : undefined;
        // However the turn ends, the text closes with every citation of what was published.
        let published: Evidence[] | undefined;
        const publish = (): Evidence[] => {
          if (published) return published;
          if (textOpen) {
            write({ type: "text-end", id: textId });
            textOpen = false;
          }
          announce();
          // The view stands only beside an answer with a cited claim; the passages it rests on are published with it.
          const backing = new Set(view ? specHandles(view.publish(gate.anyCited)) : []);
          announce(backing);
          published = offered.filter((e) => gate.cited.has(e.handle) || backing.has(e.handle));
          deps.seed?.(published.map((e) => ({ record_id: e.record_id, corpus_id: e.corpus_id })));
          return published;
        };
        if (!offered.length) {
          // Nothing verified to answer from, whether or not a search was made: the refusal is the server's
          // fixed sentence, and no model is asked to write an answer it has no evidence for.
          emit(ABSTENTION_TEXT);
        } else {
          const notes: string[] = [];
          if (turn.lowConfidence) notes.push("le moteur a signalé low_confidence : rien de convaincant n’a été trouvé.");
          if (turn.budgetExhausted) notes.push("la recherche a atteint son budget : la réponse peut être incomplète.");
          let synthesisFailure: unknown;
          where = { error_stage: "synthesis" };
          const result = streamText({
            model,
            system: synthesisSystem({ nonce, today, catalog: view ? catalogPrompt() : undefined }),
            messages: [
              ...conversation.slice(0, -1),
              {
                role: "user",
                content: synthesisPrompt({
                  question,
                  evidence: offered.map((e) => frameEvidence(e, nonce)).join("\n\n"),
                  notes,
                  counts: view ? countLines(turn.facetCounts) : [],
                }),
              },
            ],
            providerOptions,
            ...settings,
            abortSignal: signal,
            onError: ({ error }) => {
              synthesisFailure ??= error;
            },
          });
          const answer = result.toUIMessageStream<never>({ sendStart: false, sendFinish: false, sendReasoning: false, sendSources: false, onError: () => FAILURE_TEXT });
          // With a view, json-render's AI SDK transform splits the answer: prose goes to the gate, the ```spec
          // patches to the view's verifier, and neither reaches the browser as the model wrote it.
          const ui = view ? answer.pipeThrough(createJsonRenderTransform() as unknown as TransformStream<Chunk, Chunk>) : answer;
          try {
            for await (const raw of ui as unknown as AsyncIterable<Chunk>) {
              if (raw.type === "text-delta") emit(gate.push(raw.delta));
              else if ((raw.type as string) === SPEC_DATA_PART_TYPE) view?.push((raw as unknown as { data: { patch?: unknown } }).data.patch);
              else if (raw.type === "error") throw synthesisFailure ?? new Error("synthesis failed");
            }
            emit(gate.flush());
            synthesisSteps = (await result.steps).map((s) => ({ usage: s.usage }));
          } catch (error) {
            // What was published carries verified citations, and a claim still held back that is complete and verified is
            // too; an unfinished one is dropped. Their citations go out with them, then the failure is reported.
            emit(gate.flush());
            // The claims left out of what was published are reported on this path as on the other.
            if (gate.removed) {
              turn.unsupported = gate.removed;
              turn.caveat("unsupported_removed", { count: turn.unsupported });
            }
            publish();
            if (signal.aborted || !providerRefusal(error)) throw error;
            finishFiltered(error, steps, wrote);
            return;
          }
          // No cited claim, or the model said so: the refusal is the server's, written in place of an answer.
          if (!gate.anyCited) emit(ABSTENTION_TEXT);
        }
        if (gate.removed) {
          turn.unsupported = gate.removed;
          turn.caveat("unsupported_removed", { count: turn.unsupported });
        }

        // 4. Close the answer: its text and its citations together, then the photos found beside it.
        const verified = publish();
        const images = await photos;
        signal.throwIfAborted();
        if (images.length) write({ type: "data-images", id: "images", data: { items: images } });
        // Photos found after the view was published fill a gallery it asked for.
        view?.publish(gate.anyCited);
        if (!verified.length) turn.caveat("abstention");
        if (turn.budgetExhausted) turn.caveat("budget_exhausted");
        turn.finishPhase();

        usage = usageOf([...steps, ...synthesisSteps], turn.toolCalls);
        write({ type: "message-metadata", messageMetadata: { ...metadata, usage } });
        write({ type: "finish", finishReason: "stop" });
        log("ok");
      } finally {
        await mcp.close();
      }
    },
  });
  return stream.pipeThrough(allowlist()) as ReadableStream<Chunk>;
}
