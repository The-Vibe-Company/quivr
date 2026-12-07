// Dedicated Images BFF facade (OpenBoard #3650): visual gallery feed and
// multimodal search (Text->Image and Image->Image via query_blob_id) over the
// corpora the demo reads, with graceful fallback for pre-0.23 generations.
import { describe } from "./feed.mjs";
import { parseServerTiming } from "./phases.mjs";

const DEFAULT_FEED_LIMIT = 60;
const DEFAULT_SEARCH_LIMIT = 48;
const MAX_LIMIT = 100;
const MAX_FALLBACK_PAGES = 10;
const MAX_CORPORA = 16;
const QUERY_CHARS = 500;
const HYDRATE_CONCURRENCY = 6;
const LOOKUP_LIMIT = 100;
const LOOKUP_RETRY_MS = 5 * 60_000;
const MAX_VERSIONS = 5000;
const NO_MODALITY_TTL_MS = 30_000;
const BLOB_ID_RE = /^[A-Za-z0-9:._-]{1,128}$/;
const IMAGE_SOURCE_TYPES = ["image", "photo"];

const failure = (status, message, code) =>
  Object.assign(new Error(message), { status, ...(code ? { code } : {}) });

const nonEmpty = (value) =>
  typeof value === "string" && value.trim() ? value.trim() : "";

const validTimestamp = (value) => {
  const raw = nonEmpty(value);
  return raw && !Number.isNaN(Date.parse(raw)) ? raw : "";
};

const timestampMs = (value) => {
  const raw = nonEmpty(value);
  if (!raw) return Number.NEGATIVE_INFINITY;
  const ms = Date.parse(raw);
  return Number.isNaN(ms) ? Number.NEGATIVE_INFINITY : ms;
};

const positiveDim = (value) =>
  typeof value === "number" && Number.isFinite(value) && value > 0
    ? Math.round(value)
    : undefined;

const finiteNumber = (value) =>
  typeof value === "number" && Number.isFinite(value) ? value : undefined;

const normalizeMedia = (raw) => {
  if (!raw || typeof raw !== "object") return null;
  const partKey = nonEmpty(raw.part_key);
  if (!partKey) return null;
  const media = {
    part_key: partKey,
    media_type: nonEmpty(raw.media_type),
  };
  const blobId = nonEmpty(raw.blob_id);
  if (blobId) media.blob_id = blobId;
  const width = positiveDim(raw.width);
  const height = positiveDim(raw.height);
  if (width !== undefined) media.width = width;
  if (height !== undefined) media.height = height;
  return media;
};

const isBlobSchemaRejected = (response) => {
  if (!response || (response.status !== 400 && response.status !== 422))
    return false;
  const code = String(response.data?.code || "").toLowerCase();
  if (code === "unknown_query_blob") return true;
  const field = String(response.data?.field || "").toLowerCase();
  if (field.includes("query_blob_id")) return true;
  const msg = String(response.data?.message || "").toLowerCase();
  if (msg.includes("modalit")) return false;
  return (
    msg.includes("query_blob_id") ||
    msg.includes("query is required") ||
    msg.includes("missing required property")
  );
};

const isQueryBlobRejected = (response) => {
  if (isBlobSchemaRejected(response)) return true;
  if (!response || (response.status !== 400 && response.status !== 422))
    return false;
  return String(response.data?.code || "").toLowerCase() === "unsupported_search";
};

const isCorpusCapabilityRejection = (response) => {
  if (!response || isBlobSchemaRejected(response)) return false;
  const code = String(response.data?.code || "").toLowerCase();
  if (response.status === 409) return code === "modality_filter_unavailable";
  if (response.status !== 400 && response.status !== 422) return false;
  return (
    code === "modality_filter_unavailable" ||
    code === "metadata_filter_unavailable" ||
    code === "unsupported_search" ||
    code === "filter_too_broad"
  );
};

const shouldFallbackModality = (response) => {
  if (!response || isQueryBlobRejected(response)) return false;
  const code = String(response.data?.code || "").toLowerCase();
  if (response.status === 409) return code === "modality_filter_unavailable";
  if (response.status !== 400 && response.status !== 422) return false;
  if (
    code === "modality_filter_unavailable" ||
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
};

const byScoreThenRank = (a, b) => {
  const sa = finiteNumber(a?.score);
  const sb = finiteNumber(b?.score);
  if (sa !== undefined && sb !== undefined && sa !== sb) return sb - sa;
  if (sa !== undefined && sb === undefined) return -1;
  if (sa === undefined && sb !== undefined) return 1;
  return (a?.rank ?? 0) - (b?.rank ?? 0);
};

const newestFirst = (a, b) => {
  const ta = timestampMs(a.created_at);
  const tb = timestampMs(b.created_at);
  if (ta !== tb) return tb - ta;
  return (
    (b.created_at || "").localeCompare(a.created_at || "") ||
    a.record_id.localeCompare(b.record_id)
  );
};

const toImageItem = (record, version) => {
  const described = describe(record, version, version.accepted_at);
  const media = normalizeMedia(described.media);
  if (!media) return null;

  const metaA = version.extensions?.["image-metadata.image"]?.data;
  const metaB = version.extensions?.["crossmodal.image.metadata"]?.data;
  const commonMeta = version.extensions?.["quivr.metadata"]?.data;
  const meta =
    metaA && typeof metaA === "object"
      ? metaA
      : metaB && typeof metaB === "object"
        ? metaB
        : null;

  const captionPart = (version.manifest?.parts || []).find(
    (p) => p.content?.kind === "text" && p.role === "caption" && nonEmpty(p.content.text),
  );

  const headline =
    nonEmpty(meta?.headline) ||
    nonEmpty(meta?.title) ||
    nonEmpty(described.title) ||
    record.record_id;
  const rawCaption =
    nonEmpty(meta?.caption) ||
    nonEmpty(captionPart?.content?.text) ||
    nonEmpty(described.excerpt);
  const caption = rawCaption && rawCaption !== headline ? rawCaption : "";
  const source =
    nonEmpty(meta?.credit) ||
    nonEmpty(meta?.source) ||
    nonEmpty(commonMeta?.source) ||
    nonEmpty(record.source?.namespace) ||
    nonEmpty(described.namespace);
  const createdAt =
    validTimestamp(meta?.captured_at) ||
    validTimestamp(commonMeta?.published_at) ||
    validTimestamp(described.published_at) ||
    validTimestamp(version.accepted_at) ||
    validTimestamp(described.received_at) ||
    null;

  return {
    record_id: record.record_id,
    version_id: version.version_id,
    corpus_id: record.source?.corpus_id || described.corpus_id || "",
    headline,
    caption,
    source,
    created_at: createdAt,
    media,
  };
};

const parseLimit = (raw, fallback) => {
  if (raw === undefined || raw === null || raw === "") return fallback;
  const n = typeof raw === "number" ? raw : Number(raw);
  if (!Number.isInteger(n) || n < 1) throw failure(400, "Limite invalide.");
  return Math.min(n, MAX_LIMIT);
};

export function createImages({ upstream, readable, history }) {
  // Immutable Version cache and Record source cache, bounded like explore.mjs.
  const versions = new Map();
  const sources = new Map();
  // Short-lived hint of corpora whose active generation rejects modality search
  // (used only to skip failing corpora on multi-corpus "Tous" requests).
  const noModalityUntil = new Map();

  function rememberNoModality(corpusId) {
    noModalityUntil.set(corpusId, Date.now() + NO_MODALITY_TTL_MS);
    if (noModalityUntil.size > MAX_CORPORA * 4) {
      noModalityUntil.delete(noModalityUntil.keys().next().value);
    }
  }

  async function resolveCorpora(requested) {
    const allowed = await readable();
    if (!requested || !requested.length) return allowed.slice(0, MAX_CORPORA);
    const allowedSet = new Set(allowed);
    if (
      !Array.isArray(requested) ||
      requested.length > MAX_CORPORA ||
      new Set(requested).size !== requested.length ||
      requested.some((id) => typeof id !== "string" || !id || !allowedSet.has(id))
    )
      throw failure(403, "Corpus non autorisé.");
    return requested;
  }

  function makeTimedUpstream() {
    let coreMs = 0;
    const call = async (path, method = "GET", body, timeout = 8000, signal) => {
      const t0 = performance.now();
      try {
        return await upstream(path, method, body, timeout, signal);
      } finally {
        coreMs += performance.now() - t0;
      }
    };
    return { call, ms: () => Math.round(coreMs) };
  }

  function rememberVersion(recordId, versionId, data) {
    if (!versionId || !data) return;
    versions.delete(versionId);
    versions.set(versionId, data);
    if (versions.size > MAX_VERSIONS) versions.delete(versions.keys().next().value);
    history?.note(recordId, versionId, data?.accepted_at);
  }

  function rememberSource(recordId, source) {
    if (!recordId || !source?.corpus_id) return;
    sources.delete(recordId);
    sources.set(recordId, source);
    if (sources.size > MAX_VERSIONS) sources.delete(sources.keys().next().value);
  }

  let lookupUnsupportedUntil = 0;

  async function prefetch(call, entries, signal) {
    const absent = new Set();
    const forbidden = new Set();
    const wanted = [];
    const asked = new Set();
    for (const { record_id: recordId, version_id: versionId, hasSource } of entries) {
      if (!recordId || asked.has(recordId)) continue;
      const needsSource = !hasSource && !sources.has(recordId);
      const needsVersion = Boolean(versionId) && !versions.has(versionId);
      if (!needsSource && !needsVersion) continue;
      asked.add(recordId);
      wanted.push(
        needsVersion
          ? { record_id: recordId, version_id: versionId }
          : { record_id: recordId },
      );
    }
    if (!wanted.length || Date.now() < lookupUnsupportedUntil) {
      return { absent, forbidden };
    }
    for (let at = 0; at < wanted.length; at += LOOKUP_LIMIT) {
      const items = wanted.slice(at, at + LOOKUP_LIMIT);
      let response;
      try {
        response = await call("/v0/records/lookup", "POST", { items }, 8000, signal);
      } catch (error) {
        if (signal?.aborted) throw error;
        return { absent, forbidden };
      }
      const answered =
        response?.status === 200 && Array.isArray(response.data?.items)
          ? response.data.items
          : null;
      if (
        [404, 405, 501].includes(response?.status) ||
        (response?.status === 200 && answered?.length !== items.length)
      ) {
        lookupUnsupportedUntil = Date.now() + LOOKUP_RETRY_MS;
        return { absent, forbidden };
      }
      if (!answered) return { absent, forbidden };
      answered.forEach((item, index) => {
        const idx =
          Number.isInteger(item?.index) && item.index >= 0 && item.index < items.length
            ? item.index
            : index;
        const entry = items[idx];
        if (item?.record?.source?.corpus_id) {
          rememberSource(entry.record_id, item.record.source);
        }
        if (entry.version_id && item?.version?.version_id === entry.version_id) {
          rememberVersion(entry.record_id, entry.version_id, item.version);
        } else if (item?.error && !item.error.retryable) {
          if (item.error.code === "forbidden") forbidden.add(entry.record_id);
          else if (item.error.code === "not_found") absent.add(entry.record_id);
        }
      });
    }
    return { absent, forbidden };
  }

  async function fetchVersion(call, recordId, versionId, signal) {
    if (versions.has(versionId)) {
      const cached = versions.get(versionId);
      versions.delete(versionId);
      versions.set(versionId, cached);
      return cached;
    }
    const response = await call(
      `/v0/records/${encodeURIComponent(recordId)}/versions/${encodeURIComponent(versionId)}`,
      "GET",
      undefined,
      8000,
      signal,
    );
    if (response.status === 404 || response.status === 403) return null;
    if (response.status !== 200)
      throw failure(503, "Les images sont momentanément indisponibles. Réessayez.");
    rememberVersion(recordId, versionId, response.data);
    return response.data;
  }

  async function fetchSource(call, recordId, signal) {
    if (sources.has(recordId)) {
      const cached = sources.get(recordId);
      sources.delete(recordId);
      sources.set(recordId, cached);
      return cached;
    }
    const response = await call(
      `/v0/records/${encodeURIComponent(recordId)}`,
      "GET",
      undefined,
      8000,
      signal,
    );
    if (response.status === 404 || response.status === 403) return null;
    if (response.status !== 200)
      throw failure(503, "Les images sont momentanément indisponibles. Réessayez.");
    rememberSource(recordId, response.data.source);
    return response.data.source;
  }

  async function hydrateRecords(call, records, signal) {
    const seen = new Set();
    const unique = [];
    for (const r of records) {
      if (!r || r.withdrawn || !r.record_id || !r.current_version_id) continue;
      if (seen.has(r.record_id)) continue;
      seen.add(r.record_id);
      rememberSource(r.record_id, r.source);
      unique.push(r);
    }
    if (!unique.length) return [];
    const { absent, forbidden } = await prefetch(
      call,
      unique.map((record) => ({
        record_id: record.record_id,
        version_id: record.current_version_id,
        hasSource: true,
      })),
      signal,
    );
    signal?.throwIfAborted();
    const out = new Array(unique.length);
    const queue = [];
    for (let index = 0; index < unique.length; index++) {
      const record = unique[index];
      if (absent.has(record.record_id) || forbidden.has(record.record_id)) continue;
      if (versions.has(record.current_version_id)) {
        const cached = versions.get(record.current_version_id);
        versions.delete(record.current_version_id);
        versions.set(record.current_version_id, cached);
        out[index] = toImageItem(record, cached);
        continue;
      }
      queue.push({ record, index });
    }
    if (queue.length > 0) {
      await Promise.all(
        Array.from({ length: Math.min(HYDRATE_CONCURRENCY, queue.length) }, async () => {
          for (let next; !signal?.aborted && (next = queue.shift()); ) {
            const data = await fetchVersion(
              call,
              next.record.record_id,
              next.record.current_version_id,
              signal,
            );
            if (data) out[next.index] = toImageItem(next.record, data);
          }
        }),
      );
    }
    signal?.throwIfAborted();
    return out.filter(Boolean);
  }

  async function estimateImageTotal(call, ids, signal) {
    if (!ids.length) return undefined;
    const response = await call(
      "/v0/facets",
      "POST",
      {
        corpus_ids: ids,
        fields: [{ field: "metadata.source_type", limit: 20 }],
        filter: {
          metadata: [{ field: "metadata.source_type", any_of: IMAGE_SOURCE_TYPES }],
        },
        accuracy: "fast",
      },
      3000,
      signal,
    ).catch(() => null);
    if (response?.status !== 200) return undefined;
    const buckets = response.data?.items?.[0]?.buckets;
    if (!Array.isArray(buckets)) return undefined;
    const sum = buckets.reduce(
      (acc, b) => acc + (typeof b?.count === "number" ? b.count : 0),
      0,
    );
    return Number.isInteger(sum) ? sum : undefined;
  }

  async function scanUnfilteredImages(
    call,
    corpusIds,
    limit,
    signal,
    { maxPages = MAX_FALLBACK_PAGES, stopOnEmpty = false } = {},
  ) {
    const pageLimit = Math.min(MAX_LIMIT, Math.max(limit * 2, 60));
    const collected = [];
    const seen = new Set();
    let cursor = "";
    for (let page = 0; page < maxPages && collected.length < limit; page++) {
      const plainQuery = new URLSearchParams({
        corpus_ids: corpusIds.join(","),
        order: "accepted_at_desc",
        limit: String(pageLimit),
      });
      if (cursor) plainQuery.set("page_cursor", cursor);
      const response = await call(
        `/v0/records?${plainQuery}`,
        "GET",
        undefined,
        8000,
        signal,
      );
      if (response.status !== 200) {
        if (page === 0)
          throw failure(
            503,
            "Les images sont momentanément indisponibles. Réessayez.",
          );
        break;
      }
      const pageRecords = Array.isArray(response.data?.items)
        ? response.data.items
        : [];
      const hydrated = await hydrateRecords(call, pageRecords, signal);
      for (const item of hydrated) {
        if (seen.has(item.record_id)) continue;
        seen.add(item.record_id);
        collected.push(item);
      }
      if (stopOnEmpty && hydrated.length === 0) break;
      const next = nonEmpty(response.data?.next_page_cursor);
      if (!next || next === cursor || !pageRecords.length) break;
      cursor = next;
    }
    return collected;
  }

  function mergePerCorpusSearch(entries, limit) {
    const combinedHits = [];
    const excluded = [];
    const excludedSeen = new Set();
    let retrievalProfile;
    let serverTiming = null;

    for (const entry of entries) {
      if (entry.excluded) {
        if (!excludedSeen.has(entry.corpusId)) {
          excludedSeen.add(entry.corpusId);
          excluded.push({ corpus_id: entry.corpusId, fields: ["modality"] });
        }
        continue;
      }
      const res = entry.response;
      if (!res || res.status !== 200) continue;
      if (!serverTiming && res.serverTiming) serverTiming = res.serverTiming;
      if (!retrievalProfile && res.data?.retrieval_profile)
        retrievalProfile = res.data.retrieval_profile;
      if (Array.isArray(res.data?.excluded_corpora)) {
        for (const ex of res.data.excluded_corpora) {
          if (ex?.corpus_id && !excludedSeen.has(ex.corpus_id)) {
            excludedSeen.add(ex.corpus_id);
            excluded.push(ex);
          }
        }
      }
      if (Array.isArray(res.data?.items)) {
        for (const hit of res.data.items) {
          if (!hit?.record_id) continue;
          combinedHits.push(
            hit.corpus_id || !entry.corpusId
              ? hit
              : { ...hit, corpus_id: entry.corpusId },
          );
        }
      }
    }

    combinedHits.sort(byScoreThenRank);
    const seen = new Set();
    const deduped = [];
    for (const hit of combinedHits) {
      if (seen.has(hit.record_id)) continue;
      seen.add(hit.record_id);
      deduped.push({ ...hit, rank: deduped.length + 1 });
      if (deduped.length >= limit) break;
    }

    return {
      status: 200,
      serverTiming,
      data: {
        items: deduped,
        ...(excluded.length ? { excluded_corpora: excluded } : {}),
        ...(retrievalProfile ? { retrieval_profile: retrievalProfile } : {}),
      },
    };
  }

  return {
    /** GET /demo/images/feed?corpora=...&limit=60 */
    async feed(params, signal) {
      const started = performance.now();
      const rawCorpora = params.get("corpora");
      const requested =
        rawCorpora && rawCorpora.trim()
          ? rawCorpora.split(",").map((s) => s.trim())
          : undefined;
      const ids = await resolveCorpora(requested);
      const limit = parseLimit(params.get("limit"), DEFAULT_FEED_LIMIT);

      if (!ids.length) {
        return {
          items: [],
          total: 0,
          corpora: [],
          timing: { total_ms: Math.round(performance.now() - started), core_ms: 0 },
        };
      }

      const timed = makeTimedUpstream();
      const imagePredicate = [
        { field: "metadata.source_type", any_of: IMAGE_SOURCE_TYPES },
      ];
      const makeFilteredPath = (corpusIds) => {
        const filteredQuery = new URLSearchParams({
          corpus_ids: corpusIds.join(","),
          order: "accepted_at_desc",
          limit: String(limit),
          metadata: JSON.stringify(imagePredicate),
        });
        return `/v0/records?${filteredQuery}`;
      };

      const response = await timed.call(
        makeFilteredPath(ids),
        "GET",
        undefined,
        8000,
        signal,
      );

      let records = [];
      let excluded = [];
      let broadIds = [];
      let failedCount = 0;
      let hasMoreIds = [];

      if (response.status === 200) {
        records = Array.isArray(response.data?.items) ? response.data.items : [];
        excluded = Array.isArray(response.data?.excluded_corpora)
          ? response.data.excluded_corpora
              .map((e) => e?.corpus_id)
              .filter((id) => typeof id === "string" && ids.includes(id))
          : [];
        if (response.data?.next_page_cursor) hasMoreIds = ids;
      } else if (
        response.status === 422 &&
        response.data?.code === "metadata_filter_unavailable"
      ) {
        const scanned = await scanUnfilteredImages(timed.call, ids, limit, signal);
        return {
          items: scanned.slice(0, limit),
          total: scanned.length,
          corpora: ids,
          timing: {
            total_ms: Math.round(performance.now() - started),
            core_ms: timed.ms(),
          },
        };
      } else if (
        ids.length === 1 &&
        response.status === 422 &&
        response.data?.code === "filter_too_broad"
      ) {
        // Large text-only corpus exceeded the metadata read budget: check page 1
        // bounded instead of failing the Images page with 503.
        const scanned = await scanUnfilteredImages(
          timed.call,
          ids,
          limit,
          signal,
          { maxPages: 1, stopOnEmpty: true },
        ).catch(() => []);
        return {
          items: scanned.slice(0, limit),
          total: scanned.length,
          corpora: ids,
          timing: {
            total_ms: Math.round(performance.now() - started),
            core_ms: timed.ms(),
          },
        };
      } else if (ids.length > 1) {
        // One huge or pre-0.23 corpus must never poison fast image corpora on "Tous".
        const perCorpus = await Promise.all(
          ids.map(async (id) => ({
            id,
            res: await timed
              .call(makeFilteredPath([id]), "GET", undefined, 8000, signal)
              .catch((err) => {
                if (signal?.aborted) throw err;
                return { status: 503, data: {} };
              }),
          })),
        );
        let handled = 0;
        for (const { id, res } of perCorpus) {
          if (res.status === 200) {
            handled++;
            if (Array.isArray(res.data?.items)) records.push(...res.data.items);
            if (
              Array.isArray(res.data?.excluded_corpora) &&
              res.data.excluded_corpora.some((e) => e?.corpus_id === id)
            ) {
              excluded.push(id);
            } else if (res.data?.next_page_cursor) {
              hasMoreIds.push(id);
            }
          } else if (
            res.status === 422 &&
            res.data?.code === "metadata_filter_unavailable"
          ) {
            handled++;
            excluded.push(id);
          } else if (
            res.status === 422 &&
            res.data?.code === "filter_too_broad"
          ) {
            handled++;
            broadIds.push(id);
          } else {
            failedCount++;
          }
        }
        if (handled === 0)
          throw failure(503, "Les images sont momentanément indisponibles. Réessayez.");
        if (!records.length && excluded.length === ids.length) {
          const scanned = await scanUnfilteredImages(timed.call, ids, limit, signal);
          return {
            items: scanned.slice(0, limit),
            total: scanned.length,
            corpora: ids,
            timing: {
              total_ms: Math.round(performance.now() - started),
              core_ms: timed.ms(),
            },
          };
        }
      } else {
        throw failure(503, "Les images sont momentanément indisponibles. Réessayez.");
      }

      const primaryItems = await hydrateRecords(timed.call, records, signal);
      const excludedItems = excluded.length
        ? await scanUnfilteredImages(timed.call, excluded, limit, signal, {
            maxPages: primaryItems.length >= limit ? 2 : MAX_FALLBACK_PAGES,
            stopOnEmpty: primaryItems.length > 0,
          }).catch(() => [])
        : [];
      // A cold image corpus can briefly hit filter_too_broad on its first
      // filtered listing; check page 1 bounded before concluding there are
      // zero images across the selected corpora. When another corpus already
      // returned indexed images, skip scanning large text-only broad corpora
      // so a million-doc text archive does not add 60 version reads per load.
      const broadItems =
        !primaryItems.length && broadIds.length
          ? (
              await Promise.all(
                broadIds.map((id) =>
                  scanUnfilteredImages(timed.call, [id], limit, signal, {
                    maxPages: 1,
                    stopOnEmpty: true,
                  }).catch((err) => {
                    if (signal?.aborted) throw err;
                    failedCount++;
                    return [];
                  }),
                ),
              )
            ).flat()
          : [];
      if (!primaryItems.length && !excludedItems.length && !broadItems.length && failedCount > 0)
        throw failure(503, "Les images sont momentanément indisponibles. Réessayez.");

      let merged = primaryItems;
      if (excludedItems.length || broadItems.length || records.length > primaryItems.length || ids.length > 1) {
        const byId = new Map();
        for (const item of [...primaryItems, ...excludedItems, ...broadItems]) {
          if (!byId.has(item.record_id)) byId.set(item.record_id, item);
        }
        merged = [...byId.values()].sort(newestFirst);
      }

      const items = merged.slice(0, limit);
      let total = merged.length;
      if (hasMoreIds.length) {
        // Count only corpora that actually returned images so huge text-only corpora
        // never trigger a 3s facets timeout on every gallery load.
        const matchedCorpora = [
          ...new Set(primaryItems.map((i) => i.corpus_id).filter(Boolean)),
        ];
        const countIds = matchedCorpora.length
          ? matchedCorpora.filter((id) => hasMoreIds.includes(id))
          : hasMoreIds;
        const estimated = await estimateImageTotal(
          timed.call,
          countIds.length ? countIds : matchedCorpora,
          signal,
        );
        if (estimated !== undefined) {
          const combined = estimated + excludedItems.length;
          if (combined >= total) total = combined;
        }
      }

      return {
        items,
        total,
        corpora: ids,
        timing: {
          total_ms: Math.round(performance.now() - started),
          core_ms: timed.ms(),
        },
      };
    },

    /** POST /demo/images/search */
    async search(body, signal) {
      const started = performance.now();
      if (!body || typeof body !== "object" || Array.isArray(body))
        throw failure(400, "Requête invalide.");
      if (body.query !== undefined && typeof body.query !== "string")
        throw failure(400, "Requête invalide.");
      if (body.query_blob_id !== undefined && typeof body.query_blob_id !== "string")
        throw failure(400, "Requête invalide.");
      if (body.corpora !== undefined && !Array.isArray(body.corpora))
        throw failure(400, "Requête invalide.");

      const query = typeof body.query === "string" ? body.query.trim() : "";
      const queryBlobId =
        typeof body.query_blob_id === "string" ? body.query_blob_id.trim() : "";

      if (!query && !queryBlobId)
        throw failure(
          400,
          "Saisissez un texte ou choisissez une image pour rechercher.",
        );
      if (query && queryBlobId)
        throw failure(
          400,
          "Indiquez soit un texte, soit une image, mais pas les deux.",
        );
      if (query.length > QUERY_CHARS)
        throw failure(422, "Cette recherche est trop longue.");
      if (queryBlobId && !BLOB_ID_RE.test(queryBlobId))
        throw failure(400, "Identifiant d’image invalide.");

      const ids = await resolveCorpora(body.corpora);
      const limit = parseLimit(body.limit, DEFAULT_SEARCH_LIMIT);
      const mode = query ? "text_to_image" : "image_to_image";

      if (!ids.length) {
        return {
          data: {
            mode,
            items: [],
            total: 0,
            corpora: [],
            timing: { total_ms: Math.round(performance.now() - started), core_ms: 0 },
          },
          serverTiming: null,
        };
      }

      const timed = makeTimedUpstream();
      let response;
      let fallback = "";

      const buildPrimaryBody = (corpusIds) =>
        query
          ? {
              query,
              corpus_ids: corpusIds,
              limit,
              filter: { modalities: ["image"] },
            }
          : {
              query_blob_id: queryBlobId,
              corpus_ids: corpusIds,
              limit,
              filter: { modalities: ["image"] },
            };

      // Across mixed "Tous" selections (text-only + multimodal corpora), probe
      // per corpus when a combined modality search is rejected so multimodal
      // corpora still return visual hits without failing on pre-0.23 corpora.
      async function runPrimarySearch() {
        if (ids.length > 1) {
          const now = Date.now();
          const candidates = ids.filter((id) => (noModalityUntil.get(id) ?? 0) <= now);
          const skipped = ids.filter((id) => (noModalityUntil.get(id) ?? 0) > now);
          if (candidates.length > 0 && skipped.length > 0) {
            const fast = await timed.call(
              "/v0/search",
              "POST",
              buildPrimaryBody(candidates),
              10000,
              signal,
            );
            if (fast.status === 200) {
              return mergePerCorpusSearch(
                [
                  {
                    corpusId: candidates.length === 1 ? candidates[0] : "",
                    response: fast,
                  },
                  ...skipped.map((corpusId) => ({ corpusId, excluded: true })),
                ],
                limit,
              );
            }
            for (const id of candidates) noModalityUntil.delete(id);
          }
        }

        const combined = await timed.call(
          "/v0/search",
          "POST",
          buildPrimaryBody(ids),
          10000,
          signal,
        );
        if (
          combined.status === 200 ||
          ids.length <= 1 ||
          !isCorpusCapabilityRejection(combined)
        ) {
          return combined;
        }

        const perCorpus = await Promise.all(
          ids.map(async (corpusId) => {
            const res = await timed
              .call(
                "/v0/search",
                "POST",
                buildPrimaryBody([corpusId]),
                10000,
                signal,
              )
              .catch((err) => {
                if (signal?.aborted) throw err;
                return { status: 503, data: {} };
              });
            if (res.status === 200) {
              noModalityUntil.delete(corpusId);
              return { corpusId, response: res };
            }
            if (isCorpusCapabilityRejection(res)) {
              rememberNoModality(corpusId);
              return { corpusId, excluded: true };
            }
            return { corpusId, response: res };
          }),
        );
        if (perCorpus.some((entry) => entry.response?.status === 200)) {
          return mergePerCorpusSearch(perCorpus, limit);
        }
        return combined;
      }

      if (query) {
        response = await runPrimarySearch();
        if (shouldFallbackModality(response)) {
          fallback = "source_type_metadata";
          const fallbackBody = {
            query,
            corpus_ids: ids,
            limit,
            filter: {
              metadata: [
                { field: "metadata.source_type", any_of: IMAGE_SOURCE_TYPES },
              ],
            },
          };
          response = await timed.call(
            "/v0/search",
            "POST",
            fallbackBody,
            10000,
            signal,
          );
          if (
            (response.status === 503 &&
              response.data?.code === "model_unavailable") ||
            (response.status === 422 &&
              response.data?.code === "modality_filter_unavailable")
          ) {
            response = await timed.call(
              "/v0/search",
              "POST",
              { ...fallbackBody, mode: "lexical" },
              10000,
              signal,
            );
          }
        }
        if (response.status !== 200) {
          const code = response.data?.code;
          if (response.status === 422 && code === "query_too_long")
            throw failure(422, "Cette recherche est trop longue.");
          if (
            response.status === 422 &&
            (code === "metadata_filter_unavailable" ||
              code === "modality_filter_unavailable")
          )
            throw failure(
              422,
              "Un corpus choisi doit être reconstruit avant de filtrer ses images.",
              code,
            );
          if (response.status === 422 && code === "unsupported_search")
            throw failure(
              422,
              "La recherche d’images n’est pas disponible sur ces corpus.",
              "unsupported_search",
            );
          if (response.status === 422)
            throw failure(422, "Cette recherche n’est pas valide.");
          throw failure(
            503,
            "La recherche d’images est momentanément indisponible. Réessayez.",
          );
        }
      } else {
        // ADR 0010 Slice 3 public multimodal search contract (query_blob_id + filter.modalities).
        // Pre-Slice-3 cores rejecting query_blob_id fail fast with a clear 422 instead of retrying.
        response = await runPrimarySearch();
        if (shouldFallbackModality(response)) {
          // Keep an image-capable metadata predicate first so non-image hits do not starve the limit.
          fallback = "source_type_metadata";
          response = await timed.call(
            "/v0/search",
            "POST",
            {
              query_blob_id: queryBlobId,
              corpus_ids: ids,
              limit,
              filter: {
                metadata: [
                  { field: "metadata.source_type", any_of: IMAGE_SOURCE_TYPES },
                ],
              },
            },
            10000,
            signal,
          );
          if (
            !isQueryBlobRejected(response) &&
            (response.status === 400 ||
              response.status === 409 ||
              (response.status === 422 &&
                response.data?.code === "metadata_filter_unavailable"))
          ) {
            // Over-fetch when unfiltered so removing non-image hits after hydration still fills `limit`.
            fallback = "unfiltered_image_query";
            const overfetchLimit = Math.min(MAX_LIMIT, Math.max(limit * 3, 60));
            response = await timed.call(
              "/v0/search",
              "POST",
              {
                query_blob_id: queryBlobId,
                corpus_ids: ids,
                limit: overfetchLimit,
              },
              10000,
              signal,
            );
          }
        }
        if (response.status !== 200) {
          const code = response.data?.code;
          if (
            response.status === 503 ||
            code === "model_unavailable" ||
            code === "vectors_unavailable"
          )
            throw failure(
              503,
              "Aucun espace vectoriel image n’est actif pour la recherche par image. Réessayez plus tard.",
              code || "image_vectors_unavailable",
            );
          if (response.status === 422 || response.status === 400)
            throw failure(
              422,
              "La recherche par image similaire n’est pas prise en charge sur ces corpus (espace vectoriel image inactif).",
              code || "unsupported_image_search",
            );
          throw failure(
            503,
            "La recherche par image est momentanément indisponible. Réessayez.",
          );
        }
      }

      const rawHits = Array.isArray(response.data?.items)
        ? [...response.data.items]
        : [];
      rawHits.sort((a, b) => (a?.rank ?? 0) - (b?.rank ?? 0));
      const seen = new Set();
      const hits = rawHits.filter(
        (hit) => hit?.record_id && !seen.has(hit.record_id) && seen.add(hit.record_id),
      );

      const enriched = new Array(hits.length);
      const pending = [];
      for (let index = 0; index < hits.length; index++) {
        const hit = hits[index];
        const hitMedia = normalizeMedia(hit.media);
        const hitHeadline = nonEmpty(hit.headline) || nonEmpty(hit.title);
        const hitCaption = nonEmpty(hit.caption) || nonEmpty(hit.excerpt?.text);
        const hitCorpus = nonEmpty(hit.corpus_id);
        const score = finiteNumber(hit.score);
        const modality = nonEmpty(hit.modality) || "image";
        const rank = finiteNumber(hit.rank) ?? index + 1;
        const explanation = nonEmpty(hit.explanation);

        // Use hydrated hit.media directly when it already carries full metadata.
        if (hitMedia && hitHeadline && hitCorpus) {
          enriched[index] = {
            record_id: hit.record_id,
            version_id: hit.version_id,
            corpus_id: hitCorpus,
            headline: hitHeadline,
            caption: hitCaption !== hitHeadline ? hitCaption : "",
            source: nonEmpty(hit.source) || nonEmpty(hit.namespace),
            created_at:
              nonEmpty(hit.created_at) || nonEmpty(hit.published_at) || null,
            media: hitMedia,
            modality,
            rank,
            ...(score !== undefined ? { score } : {}),
            ...(explanation ? { explanation } : {}),
          };
          continue;
        }

        pending.push({
          hit,
          index,
          hitMedia,
          hitHeadline,
          hitCaption,
          hitCorpus,
          score,
          modality,
          rank,
          explanation,
        });
      }

      const finalizeHit = (entry, source, versionData) => {
        const {
          hit,
          index,
          hitMedia,
          hitHeadline,
          hitCaption,
          hitCorpus,
          score,
          modality,
          rank,
          explanation,
        } = entry;
        if (versionData) {
          const base = toImageItem(
            {
              record_id: hit.record_id,
              source: source || { corpus_id: hitCorpus, namespace: "" },
              current_version_id: hit.version_id,
            },
            versionData,
          );
          const mergedMedia = hitMedia
            ? { ...(base?.media || {}), ...hitMedia }
            : base?.media || null;
          if (mergedMedia) {
            const headline = hitHeadline || base?.headline || hit.record_id;
            const caption =
              hitCaption && hitCaption !== headline
                ? hitCaption
                : base?.caption || "";
            enriched[index] = {
              record_id: hit.record_id,
              version_id: hit.version_id,
              corpus_id:
                base?.corpus_id || hitCorpus || source?.corpus_id || "",
              headline,
              caption,
              source: base?.source || nonEmpty(hit.source),
              created_at: base?.created_at || null,
              media: mergedMedia,
              modality,
              rank,
              ...(score !== undefined ? { score } : {}),
              ...(explanation ? { explanation } : {}),
            };
            return;
          }
        }

        // Last resort: core hydrated hit.media even if the version fetch missed.
        if (hitMedia) {
          const headline = hitHeadline || hitCaption || hit.record_id;
          enriched[index] = {
            record_id: hit.record_id,
            version_id: hit.version_id,
            corpus_id: hitCorpus || source?.corpus_id || "",
            headline,
            caption: hitCaption && hitCaption !== headline ? hitCaption : "",
            source:
              nonEmpty(hit.source) ||
              nonEmpty(source?.namespace) ||
              nonEmpty(hit.namespace),
            created_at: nonEmpty(hit.created_at) || null,
            media: hitMedia,
            modality,
            rank,
            ...(score !== undefined ? { score } : {}),
            ...(explanation ? { explanation } : {}),
          };
        }
      };

      if (pending.length > 0) {
        const { absent, forbidden } = await prefetch(
          timed.call,
          pending.map(({ hit, hitCorpus }) => ({
            record_id: hit.record_id,
            version_id: hit.version_id,
            hasSource: Boolean(hitCorpus),
          })),
          signal,
        );
        signal?.throwIfAborted();

        const queue = [];
        for (const entry of pending) {
          const { hit, hitCorpus } = entry;
          if (forbidden.has(hit.record_id)) continue;
          if (absent.has(hit.record_id)) {
            const source = hitCorpus
              ? { corpus_id: hitCorpus, namespace: nonEmpty(hit.namespace) }
              : null;
            finalizeHit(entry, source, null);
            continue;
          }
          const inlineSource = hitCorpus
            ? { corpus_id: hitCorpus, namespace: nonEmpty(hit.namespace) }
            : null;
          const cachedSource =
            inlineSource || (sources.has(hit.record_id) ? sources.get(hit.record_id) : null);
          const hasCachedVersion = !hit.version_id || versions.has(hit.version_id);
          if (cachedSource && hasCachedVersion) {
            if (!inlineSource) {
              sources.delete(hit.record_id);
              sources.set(hit.record_id, cachedSource);
            }
            let cachedVersion = null;
            if (hit.version_id) {
              cachedVersion = versions.get(hit.version_id);
              versions.delete(hit.version_id);
              versions.set(hit.version_id, cachedVersion);
            }
            finalizeHit(entry, cachedSource, cachedVersion);
            continue;
          }
          queue.push(entry);
        }

        if (queue.length > 0) {
          await Promise.all(
            Array.from(
              { length: Math.min(HYDRATE_CONCURRENCY, queue.length) },
              async () => {
                for (let next; !signal?.aborted && (next = queue.shift()); ) {
                  const { hit, hitCorpus } = next;
                  // Fallback to individual cached Record source & immutable Version reads.
                  const [source, versionData] = await Promise.all([
                    hitCorpus
                      ? { corpus_id: hitCorpus, namespace: nonEmpty(hit.namespace) }
                      : fetchSource(timed.call, hit.record_id, signal),
                    hit.version_id
                      ? fetchVersion(timed.call, hit.record_id, hit.version_id, signal)
                      : null,
                  ]);
                  finalizeHit(next, source, versionData);
                }
              },
            ),
          );
        }
      }
      signal?.throwIfAborted();

      const items = enriched.filter(Boolean).slice(0, limit);
      const phases = parseServerTiming(response.serverTiming);
      const data = {
        mode,
        items,
        total: items.length,
        corpora: ids,
        ...(fallback ? { fallback } : {}),
        ...(response.data?.excluded_corpora?.length
          ? { excluded_corpora: response.data.excluded_corpora }
          : {}),
        ...(response.data?.retrieval_profile
          ? { retrieval_profile: response.data.retrieval_profile }
          : {}),
        timing: {
          total_ms: Math.round(performance.now() - started),
          core_ms: timed.ms(),
          ...(Object.keys(phases).length ? { phases } : {}),
        },
      };

      return { data, serverTiming: response.serverTiming || null };
    },
  };
}
