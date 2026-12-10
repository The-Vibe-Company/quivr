// What a log may say of a provider's `error.code` and `error.param`: a fixed category, never the value.
//
// Both fields are written by the provider and can hold anything, including an identifier of a customer, a tenant or a
// token. A pattern that accepts "a short plain identifier" accepts those too, so none is used: a value is logged only
// when it is, exactly, one of the symbolic values below, and any other value that is present is the category `other`.
// The sets grow only from a value seen in a real refusal and known not to be private.
import { asObject } from "./util.ts";

/** Symbolic `error.code` values of OpenAI-compatible and Azure deployments. Exact, case-sensitive matches only. */
export const KNOWN_CODES = [
  "content_filter",
  "invalid_request_error",
  "invalid_prompt",
  "invalid_value",
  "invalid_type",
  "unsupported_value",
  "unsupported_parameter",
  "missing_required_parameter",
  "string_above_max_length",
  "context_length_exceeded",
  "rate_limit_exceeded",
  "insufficient_quota",
  "invalid_api_key",
  "model_not_found",
  "BadRequest",
  "DeploymentNotFound",
] as const;

/** The request's own top-level fields: a `param` names one of them, and the path below it is dropped. */
export const KNOWN_FIELDS = [
  "messages",
  "input",
  "instructions",
  "tools",
  "tool_choice",
  "model",
  "stream",
  "stream_options",
  "store",
  "include",
  "max_completion_tokens",
  "max_tokens",
  "temperature",
] as const;

export type KnownCode = (typeof KNOWN_CODES)[number];
export type KnownField = (typeof KNOWN_FIELDS)[number];
/** What is logged for a value that is present and not known. */
export const OTHER = "other";

const CODES: ReadonlySet<string> = new Set(KNOWN_CODES);
const FIELDS: ReadonlySet<string> = new Set(KNOWN_FIELDS);

const fieldOf = (error: unknown, field: "code" | "param"): unknown => asObject(asObject((error as { data?: unknown } | null)?.data)?.error)?.[field];

/** A known code as itself, `other` for any other value that is present, nothing when the provider gave none. */
export function codeCategory(error: unknown): KnownCode | typeof OTHER | undefined {
  const value = fieldOf(error, "code");
  if (value === undefined || value === null || value === "") return undefined;
  return typeof value === "string" && CODES.has(value) ? (value as KnownCode) : OTHER;
}

/**
 * The request field a `param` names, as itself, for `messages.2.content` or `tools[0].function`: only the part before the
 * first `.` or `[`, and only when that is a known field. `other` for any other value that is present.
 */
export function paramCategory(error: unknown): KnownField | typeof OTHER | undefined {
  const value = fieldOf(error, "param");
  if (value === undefined || value === null || value === "") return undefined;
  if (typeof value !== "string") return OTHER;
  const field = value.split(/[.[]/u, 1)[0] ?? "";
  return FIELDS.has(field) ? (field as KnownField) : OTHER;
}
