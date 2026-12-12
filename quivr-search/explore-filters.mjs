// Legacy source-type filters and the per-corpus reasons shared by listing,
// search and facets when the engine cannot apply a predicate.
export const IMAGE_SOURCE_TYPES = ["image", "photo"];
export const TEXT_SOURCE_TYPES = [
  "news_item",
  "rss",
  "document",
  "mail",
  "social",
  "text",
  "article",
  "web",
];
export const AUDIO_SOURCE_TYPES = ["audio", "podcast"];

// Why a corpus of several was left out, beyond the fields it lacks.
export const EXCLUSION_REASONS = new Set(["filter_too_broad", "modality_filter_unavailable", "metadata_filter_unavailable", "unavailable"]);
export const exclusionReason = (response) =>
  response?.status === 422 && EXCLUSION_REASONS.has(response.data?.code) ? response.data.code : "unavailable";
export const modalityExclusionReason = (response) => {
  const code = String(response?.data?.code || "").toLowerCase();
  if (response?.status === 422 && EXCLUSION_REASONS.has(code)) return code;
  if (response?.status === 422 && code === "unsupported_search")
    return "modality_filter_unavailable";
  return "unavailable";
};
export const rejectionCode = (response) => String(response?.data?.code || "").toLowerCase();

function withSourceType(predicates, values) {
  if (predicates.some((p) => p.field === "metadata.source_type")) return predicates;
  return [...predicates, { field: "metadata.source_type", any_of: values }];
}

// The legacy search still needs the modality constraint when a source type is selected.
export function searchSourceTypes(predicates, allowed, { first = false } = {}) {
  const sourceType = predicates.find((p) => p.field === "metadata.source_type");
  const anyOf = sourceType?.any_of ? allowed.filter((value) => sourceType.any_of.includes(value)) : allowed;
  if (!anyOf.length) return null;
  const filter = { ...sourceType, field: "metadata.source_type", any_of: anyOf };
  if (first) return [filter, ...predicates.filter((p) => p !== sourceType)];
  if (!sourceType) return [...predicates, filter];
  return predicates.map((p) => p === sourceType ? filter : p);
}

/** The predicates scoped to a mode by source type; a source type picked stays as picked. */
export function withModalityPredicates(predicates, modality) {
  if (modality === "image") return withSourceType(predicates, IMAGE_SOURCE_TYPES);
  if (modality === "text") return withSourceType(predicates, TEXT_SOURCE_TYPES);
  if (modality === "audio") return withSourceType(predicates, AUDIO_SOURCE_TYPES);
  return predicates;
}
