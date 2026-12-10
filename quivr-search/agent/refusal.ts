// A model provider's safety filter refusing a request, recognised from the failed response and nothing else.
//
// The refusal seen live is an HTTP 400 whose body is NOT JSON and names `content_filter`, so it is read from the
// response text, not from a parsed envelope. What this returns is a decision to respect: the caller ends the turn in
// fixed words and does not retry, reroute, strip context or ask another model. It returns no provider text: the
// markers are a fixed allowlist, and the body itself is never kept, logged or sent anywhere.
import { asObject } from "./util.ts";

/**
 * Names the provider's filter body may carry, from a fixed list. Their presence is not a ruling on which one fired:
 * a provider can list every category it checked, fired or not.
 */
export const FILTER_MARKERS = [
  "jailbreak",
  "indirect_attack",
  "hate",
  "sexual",
  "violence",
  "self_harm",
  "protected_material_text",
  "protected_material_code",
] as const;
export type FilterMarker = (typeof FILTER_MARKERS)[number];

export interface ProviderRefusal {
  /** The allowlisted markers present in the refusal, in list order. */
  markers: FilterMarker[];
}

/** Only this much of a body is read: a filter's refusal is short, and nothing here needs more. */
const SCANNED_CHARS = 65_536;

const whole = (token: string): RegExp => new RegExp(`(?<![A-Za-z0-9_])${token}(?![A-Za-z0-9_])`, "iu");
const FILTER = whole("content_filter");
const MARKER_PATTERNS = FILTER_MARKERS.map((marker) => [marker, whole(marker)] as const);

/**
 * The refusal an error carries, or nothing. It is one only for an HTTP 400 that names `content_filter` as a whole token,
 * in a body of any shape or in a JSON envelope's `error.code`. Any other status, and a lookalike such as
 * `content_filter_results` in a validation message, stays an ordinary failure.
 */
export function providerRefusal(error: unknown): ProviderRefusal | undefined {
  const failed = error as { statusCode?: unknown; responseBody?: unknown; data?: unknown } | null;
  if (failed?.statusCode !== 400) return undefined;
  const body = typeof failed.responseBody === "string" ? failed.responseBody.slice(0, SCANNED_CHARS) : "";
  const named = asObject(asObject(failed.data)?.error)?.code === "content_filter";
  if (!named && !FILTER.test(body)) return undefined;
  return { markers: MARKER_PATTERNS.filter(([, pattern]) => pattern.test(body)).map(([marker]) => marker) };
}
