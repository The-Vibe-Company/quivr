// Turns a request body into what the agent may act on, or refuses it. Everything
// that decides what the model sees or may reach is decided here, not by the model:
// the model allowlist, the corpus scope, the mandatory predicates, and a history
// rebuilt from text only.
import { AGENT_MODALITIES, AGENT_MODES, AGENT_REQUEST_LIMITS, type AgentModality, type AgentMode, type MetadataFilter } from "./contract.ts";
import type { AgentConfig } from "./config.ts";
import { normalizePredicates } from "./predicates.ts";
import { asArray, asObject, asString } from "./util.ts";

/** An error with the HTTP status the route answers, and a message safe to show. */
export class AgentHttpError extends Error {
  readonly status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

export interface HistoryMessage {
  role: "user" | "assistant";
  text: string;
}

export interface ParsedRequest {
  model: string;
  mode: AgentMode;
  /** The corpora this turn may search: the request's selection intersected with what the demo may read. */
  corpora: string[];
  /** Predicates every search of the turn must satisfy. */
  predicates: MetadataFilter[];
  /** What the turn may read: text, audio, or both. Never wider than the agent's own fence. */
  modalities: AgentModality[];
  /** The conversation, text only; the last message is the user's question. */
  history: HistoryMessage[];
}

export interface ParseDeps {
  /** The corpora the demo may read now. */
  readable: string[];
  /** Validates `?metadata=`-style predicates from their JSON text; throws on a bad shape. */
  predicatesOf: (raw: string) => MetadataFilter[];
}

// A handle only means something inside the turn that issued it.
const HANDLES = /[ \t]?\[\d{1,3}(?:[ \t]*[,;][ \t]*\d{1,3})*\]/gu;

/** The user-facing text of one message: its `text` parts, nothing else. */
function textOf(message: Record<string, unknown>): string {
  return asArray(message.parts)
    .map((part) => {
      const p = asObject(part);
      return p && p.type === "text" && typeof p.text === "string" ? p.text : "";
    })
    .join("");
}

export function parseAgentRequest(body: unknown, config: AgentConfig, deps: ParseDeps): ParsedRequest {
  const request = asObject(body);
  if (!request) throw new AgentHttpError(400, "Requête invalide.");

  const model = request.model === undefined ? config.defaultModel : asString(request.model);
  if (!model || !config.models.includes(model)) throw new AgentHttpError(400, "Modèle non autorisé.");

  const mode = request.mode === undefined ? "fast" : request.mode;
  if (!AGENT_MODES.includes(mode as AgentMode)) throw new AgentHttpError(400, "Mode inconnu.");

  const messages = asArray(request.messages);
  if (!messages.length || messages.length > AGENT_REQUEST_LIMITS.maxMessages)
    throw new AgentHttpError(400, "Conversation invalide.");
  const history: HistoryMessage[] = [];
  for (const raw of messages) {
    const message = asObject(raw);
    if (!message) throw new AgentHttpError(400, "Conversation invalide.");
    // Only the two conversational roles are read: a client cannot add instructions as `system`.
    if (message.role !== "user" && message.role !== "assistant") continue;
    let text = textOf(message);
    if (message.role === "assistant") text = text.replace(HANDLES, "");
    text = text.trim();
    if (!text) continue;
    if (Array.from(text).length > AGENT_REQUEST_LIMITS.maxTextChars)
      throw new AgentHttpError(400, "Le message est trop long.");
    history.push({ role: message.role, text });
  }
  if (history.at(-1)?.role !== "user") throw new AgentHttpError(400, "La dernière question est absente.");

  let corpora = deps.readable;
  if (request.corpora !== undefined) {
    const asked = asArray(request.corpora);
    if (
      !Array.isArray(request.corpora) ||
      asked.length > AGENT_REQUEST_LIMITS.maxCorpora ||
      !asked.every((c) => typeof c === "string" && c)
    )
      throw new AgentHttpError(400, "Corpus invalides.");
    const wanted = new Set(asked as string[]);
    corpora = deps.readable.filter((id) => wanted.has(id));
  }
  corpora = corpora.slice(0, AGENT_REQUEST_LIMITS.maxCorpora);
  if (!corpora.length) throw new AgentHttpError(400, "Aucun corpus lisible dans la sélection.");

  let predicates: MetadataFilter[] = [];
  if (request.predicates !== undefined) {
    try {
      // One constraint per field, whichever spellings the request used for it.
      predicates = normalizePredicates(deps.predicatesOf(JSON.stringify(request.predicates)));
    } catch {
      throw new AgentHttpError(400, "Ce filtre n’est pas valide.");
    }
  }
  let modalities: AgentModality[] = [...AGENT_MODALITIES];
  if (request.modalities !== undefined) {
    const asked = asArray(request.modalities);
    // Anything but text or audio is refused, not ignored: a photo scope must not quietly become "both".
    if (
      !Array.isArray(request.modalities) ||
      !asked.length ||
      !asked.every((m) => (AGENT_MODALITIES as readonly unknown[]).includes(m))
    )
      throw new AgentHttpError(400, "Modalité non prise en charge.");
    modalities = AGENT_MODALITIES.filter((m) => asked.includes(m));
  }
  return { model, mode: mode as AgentMode, corpora, predicates, modalities, history };
}
