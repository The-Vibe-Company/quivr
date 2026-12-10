// Metadata predicates, normalized so that one field is one constraint however it was spelled.
//
// The demo accepts `published_at` and `metadata.published_at` as the same engine field, so a request
// can carry both. They must be folded into one predicate that holds both constraints, never
// let the later replace the earlier: a mandatory bound is only ever tightened.
import type { MetadataFilter } from "./contract.ts";

/** The engine's name of a metadata field, whichever way it was written. */
export const metadataField = (name: string): string => (name.startsWith("metadata.") ? name : `metadata.${name}`);

/**
 * The tighter of two bounds, compared as instants: 11:00+02:00 is 09:00Z, earlier than 10:00Z,
 * whatever the strings sort as. `keep` wins a tie and stays when either does not parse.
 */
export function tighter(keep: string | undefined, other: string | undefined, later: boolean): string | undefined {
  if (!keep || !other) return keep ?? other;
  const [a, b] = [Date.parse(keep), Date.parse(other)];
  if (Number.isNaN(a) || Number.isNaN(b)) return keep;
  return (later ? b > a : b < a) ? other : keep;
}

/**
 * One predicate per field. A field written twice keeps both constraints: the tighter bounds, and the
 * values both lists allow. Two lists with no value in common allow nothing, which no request can
 * mean, so that is refused rather than guessed.
 */
export function normalizePredicates(list: MetadataFilter[]): MetadataFilter[] {
  const folded = new Map<string, MetadataFilter>();
  for (const p of list) {
    const field = metadataField(p.field);
    const known = folded.get(field);
    if (!known) {
      folded.set(field, { ...p, field });
      continue;
    }
    const gte = tighter(known.gte, p.gte, true);
    const lte = tighter(known.lte, p.lte, false);
    const any_of = known.any_of && p.any_of ? known.any_of.filter((v) => p.any_of?.includes(v)) : (known.any_of ?? p.any_of);
    if (any_of && !any_of.length) throw new Error(`no value allowed by both filters on ${field}`);
    folded.set(field, { field, ...(any_of ? { any_of } : {}), ...(gte ? { gte } : {}), ...(lte ? { lte } : {}) });
  }
  return [...folded.values()];
}
