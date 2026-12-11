// Route a search across the authorized corpora. The Explorer owns the
// result cache and document hydration, including the remaining time budget.
import {
  AUDIO_SOURCE_TYPES, IMAGE_SOURCE_TYPES, TEXT_SOURCE_TYPES,
  exclusionReason, modalityExclusionReason, rejectionCode, searchSourceTypes,
} from "./explore-filters.mjs";
import { createModalityCache } from "./modality-cache.mjs";
import { READ_TIMEOUT_MS, SEARCH_TIMEOUT_MS } from "./search-request.mjs";

const SOURCE_TYPES = { image: IMAGE_SOURCE_TYPES, text: TEXT_SOURCE_TYPES, audio: AUDIO_SOURCE_TYPES };
// Refusals that concern one corpus of several: the others still answer.
const SEARCH_ISOLATED = new Set(["modality_filter_unavailable", "filter_too_broad"]);
const MODALITY_SEARCH_ISOLATED = new Set([
  "modality_filter_unavailable",
  "metadata_filter_unavailable",
  "unsupported_search",
  "filter_too_broad",
]);

function isModalitySearchIsolated(response) {
  if (!response || response.status !== 422) return false;
  return MODALITY_SEARCH_ISOLATED.has(rejectionCode(response));
}

function isModalityFallbackCandidate(response) {
  if (!response || (response.status !== 400 && response.status !== 422)) return false;
  const code = rejectionCode(response);
  if (
    response.status === 422 &&
    (code === "modality_filter_unavailable" || code === "unsupported_search")
  )
    return true;
  if (
    code === "invalid_request" ||
    code === "unknown_field" ||
    code === "validation_error" ||
    code === "invalid_schema"
  )
    return true;
  const field = String(response.data?.field || "").toLowerCase();
  if (field.includes("modalit")) return true;
  const msg = String(response.data?.message || "").toLowerCase();
  return msg.includes("modalit");
}

// A lexical answer marked as missing vectors for the corpora searched,
// leaving out those a filter excluded.
function vectorsUnavailable(data, requested) {
  const excluded = new Set((data?.excluded_corpora || []).map((e) => e.corpus_id));
  const ids = requested.filter((id) => !excluded.has(id));
  const profile = data?.retrieval_profile || {};
  const degraded = profile.degraded || [];
  if (!ids.length) return data;
  return {
    ...data,
    retrieval_profile: {
      ...profile,
      degraded: degraded.some((d) => d.reason === "vectors_unavailable")
        ? degraded
        : [...degraded, { reason: "vectors_unavailable", corpus_ids: ids }],
    },
  };
}

function mergeRanked(ok, limit) {
  const mergedItems = [];
  const seenExcluded = new Set();
  const mergedExcluded = [];
  const degraded = [];
  let retrievalProfile;
  let serverTiming;
  // Order cross-corpus hits by per-corpus rank (raw scores are not
  // comparable across corpora), breaking ties deterministically.
  for (const { response: res } of ok) {
    if (!serverTiming && res.serverTiming) serverTiming = res.serverTiming;
    if (!retrievalProfile && res.data?.retrieval_profile) retrievalProfile = { ...res.data.retrieval_profile };
    for (const d of res.data?.retrieval_profile?.degraded || []) degraded.push(d);
    for (const ex of res.data?.excluded_corpora || []) {
      if (ex?.corpus_id && !seenExcluded.has(ex.corpus_id)) {
        seenExcluded.add(ex.corpus_id);
        mergedExcluded.push(ex);
      }
    }
    const laneItems = res.data?.items || [];
    for (let idx = 0; idx < laneItems.length; idx++) {
      const hit = laneItems[idx];
      if (!hit?.record_id) continue;
      const rank = typeof hit.rank === "number" && Number.isFinite(hit.rank) ? hit.rank : idx + 1;
      mergedItems.push({ hit, rank });
    }
  }
  if (degraded.length) {
    retrievalProfile = { ...(retrievalProfile || {}), degraded };
  }
  mergedItems.sort((a, b) => {
    if (a.rank !== b.rank) return a.rank - b.rank;
    return String(a.hit.record_id).localeCompare(String(b.hit.record_id));
  });
  const seen = new Set();
  const items = [];
  for (const { hit } of mergedItems) {
    if (seen.has(hit.record_id)) continue;
    seen.add(hit.record_id);
    items.push({ ...hit, rank: items.length + 1 });
    if (items.length >= limit) break;
  }
  return {
    status: 200,
    ...(serverTiming ? { serverTiming } : {}),
    data: {
      items,
      ...(mergedExcluded.length ? { excluded_corpora: mergedExcluded } : {}),
      ...(retrievalProfile ? { retrieval_profile: retrievalProfile } : {}),
    },
  };
}

export function createSearchRouter({ upstream, records, onRecovery }) {
  const options = {
    upstream, records, onRecovery,
    refusal: (response) => isModalitySearchIsolated(response) ? modalityExclusionReason(response) : null,
    probeTimeout: READ_TIMEOUT_MS,
  };
  const caches = {
    image: createModalityCache(options),
    text: createModalityCache(options),
  };

  async function search({ ids, predicates, query, modality, profile, limit }, signal, budget) {
    const request = { query, corpus_ids: ids, limit, ...(profile ? { profile } : {}) };
    const isolated = modality === "all"
      ? (res) => res?.status === 422 && SEARCH_ISOLATED.has(res.data?.code)
      : isModalitySearchIsolated;

    // During a rebuild, retry a missing encoder by keywords and mark the
    // answer degraded. Legacy image filters also have a lexical fallback.
    async function once(scope, body, legacyImage = false) {
      const sent = { ...body, corpus_ids: scope };
      const send = (payload) => upstream("/v0/search", "POST", payload, budget(SEARCH_TIMEOUT_MS), signal);
      const response = await send(sent);
      signal.throwIfAborted();
      const noModel = response.status === 503 && response.data?.code === "model_unavailable";
      const imageRefused = legacyImage && response.status === 422 && response.data?.code === "modality_filter_unavailable";
      if (!noModel && !imageRefused) return response;
      const lexical = await send({ ...sent, mode: "lexical" });
      signal.throwIfAborted();
      return noModel && lexical.status === 200
        ? { ...lexical, data: vectorsUnavailable(lexical.data, scope) }
        : lexical;
    }

    // Ask each corpus alone. Recombine the survivors for a single engine
    // ranking only when the set changed. A failed recombination can still
    // use each corpus's answer without retrying its refusal.
    async function apart(body, refused, cache) {
      const alone = await Promise.all(ids.map(async (id) => {
        try {
          return { id, response: await once([id], body) };
        } catch (error) {
          if (signal.aborted) throw error;
          return { id, response: null };
        }
      }));
      signal.throwIfAborted();
      const ok = [];
      const left = [];
      for (const entry of alone) {
        const { id, response } = entry;
        if (response?.status === 200) {
          cache?.forget(id);
          ok.push(entry);
        } else {
          if (response) cache?.remember(id, response, body);
          const reason = cache ? modalityExclusionReason(response) : exclusionReason(response);
          left.push({ corpus_id: id, fields: [], reason });
        }
      }
      if (!ok.length) {
        const other = alone.find((entry) => !isolated(entry.response));
        return { response: other ? (other.response ?? { status: 503, data: {} }) : refused, left: [] };
      }
      if (ok.length === 1) return { response: ok[0].response, left };
      if (ok.length < ids.length) {
        const response = await once(ok.map(({ id }) => id), body).catch((error) => {
          if (signal.aborted) throw error;
          return null;
        });
        if (response?.status === 200) return { response, left };
      }
      return { response: mergeRanked(ok, limit), left };
    }

    async function mixed(body, cache, legacyImage = false) {
      if (cache && ids.length > 1) {
        const { candidates, skipped } = cache.split(ids, body);
        if (!candidates.length) {
          // All-legacy text can still search by source type. The image
          // strip reports exclusions without paying another round trip.
          if (modality === "text" && skipped.some((e) => e.reason === "modality_filter_unavailable"))
            return { response: { status: 422, data: { code: "modality_filter_unavailable" } }, left: [] };
          return { response: { status: 200, data: { items: [] } }, left: skipped };
        }
        if (skipped.length) {
          const response = await once(candidates, body);
          if (response.status === 200) return { response, left: skipped };
          for (const id of candidates) cache.forget(id);
        }
      }
      const response = await once(ids, body, legacyImage);
      if (ids.length > 1 && isolated(response)) return apart(body, response, cache);
      return { response, left: [] };
    }

    const metadata = predicates.length ? { metadata: predicates } : {};
    if (modality === "all") return mixed(predicates.length ? { ...request, filter: metadata } : request);
    const body = { ...request, filter: { modalities: [modality], ...metadata } };
    // Audio tries the legacy predicate before splitting across corpora.
    const native = modality === "audio"
      ? { response: await once(ids, body), left: [] }
      : await mixed(body, caches[modality]);
    const { response } = native;
    const fallback = modality === "image"
      ? isModalityFallbackCandidate(response)
      : response.status === 422 && rejectionCode(response) === "modality_filter_unavailable";
    if (!fallback) {
      if (modality === "audio" && ids.length > 1 && isolated(response)) return apart(body, response);
      return native;
    }
    const filters = searchSourceTypes(predicates, SOURCE_TYPES[modality]);
    if (!filters) return null; // No source type satisfies both constraints.
    const legacy = { ...request, filter: { metadata: filters } };
    const result = await mixed(legacy, undefined, modality === "image");
    return { ...result, fallback: "source_type_metadata" };
  }

  return {
    search,
    dropCorpora(ids) {
      for (const id of ids) {
        caches.image.forget(id);
        caches.text.forget(id);
      }
    },
  };
}
