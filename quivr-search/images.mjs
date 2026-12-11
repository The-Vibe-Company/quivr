// Dedicated Images BFF facade (OpenBoard #3650): visual gallery feed and
// multimodal search (Text->Image and Image->Image via query_blob_id) over the
// corpora the demo reads, with graceful fallback for pre-0.23 generations.
import { createRecordReads } from "./record-reads.mjs";
import { describe } from "./feed.mjs";
import { parseServerTiming } from "./phases.mjs";
import { parseThumbnailImgOrigins } from "./csp.mjs";

const DEFAULT_FEED_LIMIT = 60;
const DEFAULT_SEARCH_LIMIT = 48;
const MAX_LIMIT = 100;
const MAX_FALLBACK_PAGES = 10;
const MAX_CORPORA = 16;
const QUERY_CHARS = 500;
const HYDRATE_CONCURRENCY = 6;
const NO_MODALITY_TTL_MS = 30_000;
// How long past its TTL a modality rejection still leaves its corpus out of a
// mixed search while one background probe re-checks it (as explore.mjs does):
// an expired entry no longer costs a refused search and a per-corpus fan-out.
const NO_MODALITY_STALE_MS = 10 * 60_000;
// How long an engine that refused `?modality=image` on listings is read
// through the metadata predicate instead, before the native filter is retried.
const NATIVE_LIST_RETRY_MS = 10 * 60_000;
// Gallery image totals: served fresh for a minute, then served stale for up
// to ten while one background count refreshes them.
const IMAGE_TOTAL_FRESH_MS = 60_000;
const IMAGE_TOTAL_STALE_MS = 10 * 60_000;
const MAX_IMAGE_TOTALS = 64;
// Search hits shown without a caption warm their Versions in the background,
// at most this many Records at once.
const MAX_CAPTION_WARMS = 256;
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

const validHttpUrl = (value, allowedOrigins) => {
  if (!allowedOrigins || allowedOrigins.size === 0) return "";
  const raw = nonEmpty(value);
  if (!raw) return "";
  try {
    const parsed = new URL(raw);
    if (
      (parsed.protocol !== "http:" && parsed.protocol !== "https:") ||
      !parsed.hostname ||
      parsed.username ||
      parsed.password
    )
      return "";
    if (!allowedOrigins.has(parsed.origin)) return "";
    return raw;
  } catch {
    return "";
  }
};

const proxyThumbnailUrl = (recordId, versionId, partKey) => {
  const r = nonEmpty(recordId);
  const v = nonEmpty(versionId);
  const p = nonEmpty(partKey);
  if (!r || !v || !p) return "";
  return `/demo/explore/records/${encodeURIComponent(r)}/versions/${encodeURIComponent(v)}/parts/${encodeURIComponent(p)}/content?variant=thumbnail`;
};

const withThumbnailUrl = (media, recordId, versionId, allowedOrigins) => {
  if (!media) return null;
  const direct = validHttpUrl(media.thumbnail_url, allowedOrigins);
  if (direct) return media.thumbnail_url === direct ? media : { ...media, thumbnail_url: direct };
  const fallback = proxyThumbnailUrl(recordId, versionId, media.part_key);
  if (fallback) {
    const { thumbnail_url: _omitUrl, thumbnail_expires_at: _omitExp, ...rest } = media;
    return { ...rest, thumbnail_url: fallback };
  }
  if ("thumbnail_url" in media || "thumbnail_expires_at" in media) {
    const { thumbnail_url: _omitUrl, thumbnail_expires_at: _omitExp, ...rest } = media;
    return rest;
  }
  return media;
};

const normalizeMedia = (raw, allowedOrigins) => {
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
  const thumbnailUrl = validHttpUrl(raw.thumbnail_url, allowedOrigins);
  if (thumbnailUrl) {
    media.thumbnail_url = thumbnailUrl;
    const expiresAt = validTimestamp(raw.thumbnail_expires_at);
    if (expiresAt) media.thumbnail_expires_at = expiresAt;
  }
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

const isIncludeMediaRejected = (response, allowGenericUnknown = false) => {
  if (!response || (response.status !== 400 && response.status !== 422))
    return false;
  const field = String(response.data?.field || "").toLowerCase();
  if (field.includes("include_media")) return true;
  const msg = String(response.data?.message || "").toLowerCase();
  if (msg.includes("include_media")) return true;
  if (!allowGenericUnknown || isQueryBlobRejected(response)) return false;
  const code = String(response.data?.code || "").toLowerCase();
  return code === "unknown_field" || code === "invalid_schema";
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

const toImageItem = (record, version, preferredHeadline) => {
  const described = describe(record, version, version.accepted_at);
  const media = withThumbnailUrl(
    normalizeMedia(described.media),
    record.record_id,
    version.version_id,
  );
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
    preferredHeadline ||
    nonEmpty(meta?.headline) ||
    nonEmpty(meta?.title) ||
    nonEmpty(described.title) ||
    record.record_id;
  const rawCaption =
    nonEmpty(meta?.caption) ||
    nonEmpty(captionPart?.content?.text) ||
    nonEmpty(commonMeta?.caption);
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

export function createImages({
  upstream,
  readable,
  history,
  records: recordReads = createRecordReads(),
  thumbnailOrigins = [],
}) {
  const { sources } = recordReads;
  const allowedThumbnailOrigins = new Set(parseThumbnailImgOrigins(thumbnailOrigins));
  const includeMediaParam = allowedThumbnailOrigins.size > 0 ? { include_media: true } : {};
  // Short-lived hint of corpora whose active generation rejects modality search
  // (used only to skip failing corpora on multi-corpus "Tous" requests).
  const noModalityUntil = new Map();
  const modalityProbes = new Set();
  // Image totals by the corpora counted. Every caller reaches this through
  // resolveCorpora(), so a key only ever names corpora that caller may read.
  const imageTotals = new Map();
  const captionWarms = new Set();
  let nativeListUnsupportedUntil = 0;

  function rememberNoModality(corpusId) {
    noModalityUntil.delete(corpusId);
    noModalityUntil.set(corpusId, Date.now() + NO_MODALITY_TTL_MS);
    if (noModalityUntil.size > MAX_CORPORA * 4) {
      noModalityUntil.delete(noModalityUntil.keys().next().value);
    }
  }

  // Splits the corpora of a mixed image search into those to search and those
  // a cached rejection leaves out. A rejection past its TTL but within
  // NO_MODALITY_STALE_MS still leaves its corpus out while one background
  // probe of that corpus alone refreshes or clears it. When stale rejections
  // alone would leave nothing to search, the corpora are searched in line.
  function splitModalityCache(ids, probeBody) {
    const now = Date.now();
    const candidates = [];
    const skipped = [];
    const stale = [];
    for (const id of ids) {
      const until = noModalityUntil.get(id);
      if (until !== undefined && until > now) skipped.push(id);
      else if (until !== undefined && until + NO_MODALITY_STALE_MS > now) stale.push(id);
      else {
        if (until !== undefined) noModalityUntil.delete(id);
        candidates.push(id);
      }
    }
    if (stale.length && candidates.length) {
      for (const id of stale) revalidateModality(id, probeBody);
      skipped.push(...stale);
    } else {
      for (const id of stale) {
        noModalityUntil.delete(id);
        candidates.push(id);
      }
    }
    return { candidates, skipped };
  }

  // One probe at a time per corpus, detached from the browser request: the
  // smallest image search of that corpus alone. A refusal is cached again; an
  // answer, or a failure that says nothing of the filter, clears the entry.
  function revalidateModality(id, probeBody) {
    if (modalityProbes.has(id)) return;
    modalityProbes.add(id);
    const scope = recordReads.signal([id]);
    const { include_media: _omit, ...probe } = probeBody;
    (async () =>
      upstream("/v0/search", "POST", { ...probe, corpus_ids: [id], limit: 1 }, 10000, scope))()
      .then(
        (response) => {
          if (scope.aborted) return;
          if (isCorpusCapabilityRejection(response)) rememberNoModality(id);
          else noModalityUntil.delete(id);
        },
        () => noModalityUntil.delete(id),
      )
      .finally(() => modalityProbes.delete(id));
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
    recordReads.setVersion(recordId, versionId, data);
    history?.note(recordId, versionId, data?.accepted_at);
  }

  function rememberSource(recordId, source) {
    if (!recordId || !source?.corpus_id) return;
    sources.set(recordId, source);
  }

  async function prefetch(call, entries, signal) {
    const absent = new Set();
    const forbidden = new Set();
    const confirmedSources = new Map();
    const wanted = [];
    const asked = new Set();
    for (const { record_id: recordId, version_id: versionId, hasSource } of entries) {
      if (!recordId || asked.has(recordId)) continue;
      // Legacy hits need a current Record authorization. Cached source
      // identities alone cannot establish that a Record remains readable.
      const needsSource = !hasSource;
      const needsVersion = Boolean(versionId) && !recordReads.getVersion(recordId, versionId);
      if (!needsSource && !needsVersion) continue;
      asked.add(recordId);
      wanted.push(
        needsVersion
          ? { record_id: recordId, version_id: versionId }
          : { record_id: recordId },
      );
    }
    await recordReads.lookup(call, wanted, (entry, item) => {
      if (item?.record?.withdrawn) {
        recordReads.dropRecord(entry.record_id);
        forbidden.add(entry.record_id);
        return;
      }
      if (item?.record?.source?.corpus_id) {
        rememberSource(entry.record_id, item.record.source);
        confirmedSources.set(entry.record_id, item.record.source);
      }
      if (entry.version_id && item?.version?.version_id === entry.version_id) {
        rememberVersion(entry.record_id, entry.version_id, item.version);
      } else if (item?.error && !item.error.retryable) {
        if (item.error.code === "forbidden" || item.error.code === "not_found")
          recordReads.dropRecord(entry.record_id);
        if (item.error.code === "forbidden") forbidden.add(entry.record_id);
        else if (item.error.code === "not_found") absent.add(entry.record_id);
      }
    }, 8000, signal);
    return { absent, forbidden, confirmedSources };
  }

  async function fetchVersion(call, recordId, versionId, signal) {
    const cached = recordReads.getVersion(recordId, versionId);
    if (cached) return cached;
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
    signal?.throwIfAborted();
    rememberVersion(recordId, versionId, response.data);
    return response.data;
  }

  async function fetchSource(call, recordId, signal) {
    const response = await call(
      `/v0/records/${encodeURIComponent(recordId)}`,
      "GET",
      undefined,
      8000,
      signal,
    );
    if (response.status === 404 || response.status === 403 || response.data?.withdrawn) {
      recordReads.dropRecord(recordId);
      return null;
    }
    if (response.status !== 200)
      throw failure(503, "Les images sont momentanément indisponibles. Réessayez.");
    signal?.throwIfAborted();
    rememberSource(recordId, response.data.source);
    return response.data.source;
  }

  async function hydrateRecords(call, records, signal) {
    signal?.throwIfAborted();
    const seen = new Set();
    const unique = [];
    for (const r of records) {
      if (r?.withdrawn) recordReads.dropRecord(r.record_id);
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
      const cached = recordReads.getVersion(record.record_id, record.current_version_id);
      if (cached) {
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

  // The image total of some corpora, stale-while-revalidate. A miss counts
  // once for every concurrent gallery load; a stale total is served at once
  // while one detached count refreshes it. Failed counts are not cached.
  //
  // The shared count runs against `upstream` with its own AbortController,
  // scoped only to the corpora (so a corpus mutation cancels it) and aborted
  // once every active waiter has disconnected. Each caller races its own
  // request signal locally: caller #1 hanging up neither fails caller #2 nor
  // drops the count, and no caller's core_ms is charged for a detached count.
  function cachedImageTotal(countIds, signal) {
    if (!countIds.length) return Promise.resolve(undefined);
    const key = [...countIds].sort().join(",");
    const now = Date.now();
    const entry = imageTotals.get(key);

    const startRefresh = () => {
      const controller = new AbortController();
      const scope = recordReads.signal(countIds);
      const cancelWithScope = () => controller.abort(scope.reason);
      if (scope.aborted) cancelWithScope();
      else scope.addEventListener("abort", cancelWithScope, { once: true });

      const refreshEntry = {
        ids: countIds,
        value: entry?.value,
        at: entry?.at ?? 0,
        waiters: 0,
        controller,
      };
      const pending = estimateImageTotal(upstream, countIds, controller.signal)
        .then((value) => {
          const current = imageTotals.get(key);
          if (current !== refreshEntry) return value;
          if (value === undefined || controller.signal.aborted) {
            if (refreshEntry.value === undefined) imageTotals.delete(key);
            else refreshEntry.pending = undefined;
            return value;
          }
          imageTotals.delete(key);
          imageTotals.set(key, { ids: countIds, value, at: Date.now() });
          if (imageTotals.size > MAX_IMAGE_TOTALS)
            imageTotals.delete(imageTotals.keys().next().value);
          return value;
        })
        .finally(() => scope.removeEventListener("abort", cancelWithScope));
      refreshEntry.pending = pending;
      imageTotals.set(key, refreshEntry);
      return refreshEntry;
    };

    // Race the shared count against this caller's own signal. A caller that
    // hangs up leaves the count running for the other waiters; the last one
    // to leave cancels it too.
    const wait = (refreshEntry) =>
      new Promise((resolve, reject) => {
        refreshEntry.waiters++;
        let settled = false;
        const leave = () => {
          refreshEntry.waiters--;
          signal?.removeEventListener("abort", onAbort);
        };
        const onAbort = () => {
          if (settled) return;
          settled = true;
          leave();
          if (refreshEntry.waiters === 0) refreshEntry.controller.abort(signal.reason);
          reject(signal.reason ?? new Error("The image count was cancelled."));
        };
        if (signal) {
          if (signal.aborted) {
            onAbort();
            return;
          }
          signal.addEventListener("abort", onAbort, { once: true });
        }
        refreshEntry.pending.then(
          (value) => {
            if (settled) return;
            settled = true;
            leave();
            resolve(value);
          },
          (error) => {
            if (settled) return;
            settled = true;
            leave();
            reject(error);
          },
        );
      });

    const join = (refreshEntry) =>
      signal ? wait(refreshEntry) : refreshEntry.pending;

    if (entry?.value !== undefined && now - entry.at < IMAGE_TOTAL_FRESH_MS)
      return Promise.resolve(entry.value);
    if (entry?.value !== undefined && now - entry.at < IMAGE_TOTAL_STALE_MS) {
      if (!entry.pending) startRefresh();
      return Promise.resolve(entry.value);
    }
    if (entry?.pending) return join(entry);
    return join(startRefresh());
  }

  // Reads the Versions of search hits shown without a caption, detached from
  // the request, so the next search or gallery load shows their canonical
  // caption from the Version cache without one more read in its own path.
  function warmCaptions(entries, ids) {
    const wanted = entries
      .filter((e) => !captionWarms.has(e.record_id))
      .slice(0, Math.max(0, MAX_CAPTION_WARMS - captionWarms.size));
    if (!wanted.length) return;
    for (const { record_id: id } of wanted) captionWarms.add(id);
    const scope = recordReads.signal(ids);
    (async () => {
      const { absent, forbidden } = await prefetch(upstream, wanted, scope);
      const rest = wanted.filter(
        ({ record_id: id, version_id: vid }) =>
          !absent.has(id) && !forbidden.has(id) && !recordReads.getVersion(id, vid),
      );
      const queue = rest.slice();
      await Promise.all(
        Array.from({ length: Math.min(HYDRATE_CONCURRENCY, queue.length) }, async () => {
          for (let next; !scope.aborted && (next = queue.shift()); ) {
            await fetchVersion(upstream, next.record_id, next.version_id, scope);
          }
        }),
      );
    })()
      .catch(() => {})
      .finally(() => {
        for (const { record_id: id } of wanted) captionWarms.delete(id);
      });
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
    dropCorpora(ids) {
      const dropped = new Set(ids);
      for (const id of dropped) noModalityUntil.delete(id);
      for (const [key, entry] of imageTotals) {
        if (entry.ids.some((id) => dropped.has(id))) imageTotals.delete(key);
      }
    },
    /** GET /demo/images/feed?corpora=...&limit=60 */
    async feed(params, signal) {
      const started = performance.now();
      const rawCorpora = params.get("corpora");
      const requested =
        rawCorpora && rawCorpora.trim()
          ? rawCorpora.split(",").map((s) => s.trim())
          : undefined;
      const ids = await resolveCorpora(requested);
      signal = recordReads.signal(ids, signal);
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

      // The native image filter (as explore.mjs lists) reads the passage
      // index, so one huge text corpus no longer turns the gallery into a
      // filter_too_broad fan-out. Any refusal falls back to the metadata
      // predicate below; an engine that does not know the parameter at all
      // (422 invalid_query, pre-0.23) is read that way for a while.
      let response;
      if (Date.now() >= nativeListUnsupportedUntil) {
        const nativeQuery = new URLSearchParams({
          corpus_ids: ids.join(","),
          order: "accepted_at_desc",
          limit: String(limit),
          modality: "image",
        });
        const native = await timed
          .call(`/v0/records?${nativeQuery}`, "GET", undefined, 8000, signal)
          .catch((err) => {
            if (signal?.aborted) throw err;
            return null;
          });
        if (native?.status === 200) response = native;
        else if (
          native?.status === 422 &&
          String(native.data?.code || "").toLowerCase() === "invalid_query"
        )
          nativeListUnsupportedUntil = Date.now() + NATIVE_LIST_RETRY_MS;
      }
      response ||= await timed.call(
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

      // Count only corpora the image listing actually returned so huge
      // text-only corpora never trigger a 3s facets timeout on every gallery
      // load. The count runs beside hydration instead of after it.
      const listedCorpora = [
        ...new Set(
          records
            .map((r) => r?.source?.corpus_id)
            .filter((id) => typeof id === "string" && ids.includes(id)),
        ),
      ];
      const countIds = listedCorpora.length
        ? listedCorpora.filter((id) => hasMoreIds.includes(id))
        : hasMoreIds;
      const totalPromise = hasMoreIds.length
        ? cachedImageTotal(countIds.length ? countIds : listedCorpora, signal)
        : Promise.resolve(undefined);
      const [primaryItems, estimated] = await Promise.all([
        hydrateRecords(timed.call, records, signal),
        totalPromise,
      ]);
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

      signal.throwIfAborted();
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
      if (estimated !== undefined) {
        const combined = estimated + excludedItems.length;
        if (combined >= total) total = combined;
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

    /**
     * POST /demo/images/search. `options.metadata`, server-side callers only (the research
     * agent's mandatory predicates): every image search of the call must also satisfy them.
     */
    async search(body, signal, options = {}) {
      const metadata = Array.isArray(options.metadata) ? options.metadata : [];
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
      signal = recordReads.signal(ids, signal);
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
              ...includeMediaParam,
              filter: { modalities: ["image"], ...(metadata.length ? { metadata } : {}) },
            }
          : {
              query_blob_id: queryBlobId,
              corpus_ids: corpusIds,
              limit,
              ...includeMediaParam,
              filter: { modalities: ["image"], ...(metadata.length ? { metadata } : {}) },
            };

      async function callSearch(searchBody, allowGenericUnknown = false) {
        const res = await timed.call("/v0/search", "POST", searchBody, 10000, signal);
        if (searchBody.include_media && isIncludeMediaRejected(res, allowGenericUnknown)) {
          const { include_media: _omit, ...withoutMedia } = searchBody;
          return timed.call("/v0/search", "POST", withoutMedia, 10000, signal);
        }
        return res;
      }

      // Across mixed "Tous" selections (text-only + multimodal corpora), probe
      // per corpus when a combined modality search is rejected so multimodal
      // corpora still return visual hits without failing on pre-0.23 corpora.
      async function runPrimarySearch() {
        if (ids.length > 1) {
          const { candidates, skipped } = splitModalityCache(ids, buildPrimaryBody([]));
          if (candidates.length > 0 && skipped.length > 0) {
            const fast = await callSearch(buildPrimaryBody(candidates));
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

        const combined = await callSearch(buildPrimaryBody(ids));
        if (
          combined.status === 200 ||
          ids.length <= 1 ||
          !isCorpusCapabilityRejection(combined)
        ) {
          return combined;
        }

        const perCorpus = await Promise.all(
          ids.map(async (corpusId) => {
            const res = await callSearch(buildPrimaryBody([corpusId]))
              .catch((err) => {
                if (signal?.aborted) throw err;
                return { status: 503, data: {} };
              });
            if (res.status === 200) {
              noModalityUntil.delete(corpusId);
              return { corpusId, response: res };
            }
            if (isCorpusCapabilityRejection(res)) {
              signal.throwIfAborted();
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
            ...includeMediaParam,
            filter: {
              metadata: [
                { field: "metadata.source_type", any_of: IMAGE_SOURCE_TYPES },
                ...metadata,
              ],
            },
          };
          response = await callSearch(fallbackBody, true);
          if (
            (response.status === 503 &&
              response.data?.code === "model_unavailable") ||
            (response.status === 422 &&
              response.data?.code === "modality_filter_unavailable")
          ) {
            response = await callSearch({ ...fallbackBody, mode: "lexical" }, true);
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
          response = await callSearch({
            query_blob_id: queryBlobId,
            corpus_ids: ids,
            limit,
            ...includeMediaParam,
            filter: {
              metadata: [
                { field: "metadata.source_type", any_of: IMAGE_SOURCE_TYPES },
                ...metadata,
              ],
            },
          }, true);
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
            response = await callSearch({
              query_blob_id: queryBlobId,
              corpus_ids: ids,
              limit: overfetchLimit,
              ...includeMediaParam,
            }, true);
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

      signal.throwIfAborted();
      const rawHits = Array.isArray(response.data?.items)
        ? [...response.data.items]
        : [];
      rawHits.sort((a, b) => (a?.rank ?? 0) - (b?.rank ?? 0));
      const seen = new Set();
      const hits = rawHits.filter(
        (hit) => hit?.record_id && !seen.has(hit.record_id) && seen.add(hit.record_id),
      );
      // Hits the engine only guessed at (it abstained): a caller that shows only convincing matches leaves them out.
      const guessed = new Set(hits.filter((hit) => hit.low_confidence === true).map((hit) => hit.record_id));

      const enriched = new Array(hits.length);
      const pending = [];
      const uncaptioned = [];
      for (let index = 0; index < hits.length; index++) {
        const hit = hits[index];
        const hitMedia = normalizeMedia(hit.media, allowedThumbnailOrigins);
        const metadata = hit.common_metadata;
        const hitHeadline = nonEmpty(hit.headline) || nonEmpty(hit.title) || nonEmpty(metadata?.title);
        const hitCaption = nonEmpty(hit.caption) || nonEmpty(metadata?.caption);
        const hitCorpus = nonEmpty(hit.source?.corpus_id) || nonEmpty(hit.corpus_id);
        const namespace = nonEmpty(hit.source?.namespace) || nonEmpty(hit.source) || nonEmpty(hit.namespace);
        if (hitCorpus && !ids.includes(hitCorpus)) continue;
        if (hitCorpus) rememberSource(hit.record_id, { corpus_id: hitCorpus, namespace });
        const sourceName = nonEmpty(metadata?.source) || nonEmpty(metadata?.credit) || namespace;
        const createdAt = validTimestamp(metadata?.published_at) || validTimestamp(hit.created_at) ||
          validTimestamp(hit.published_at) || validTimestamp(hit.accepted_at) || null;
        const score = finiteNumber(hit.score);
        const modality = nonEmpty(hit.modality) || "image";
        const rank = finiteNumber(hit.rank) ?? index + 1;
        const explanation = nonEmpty(hit.explanation);

        // A match excerpt can come from any Part, so only an explicit caption
        // is shown from the hit. A hit without one is still shown at once when
        // it carries its media, headline and corpus: its canonical caption is
        // read from a Version already cached, or else warmed in the background
        // for the next search instead of costing this one a Version read.
        const hasCaption = Boolean(hitCaption) && hitCaption !== hitHeadline;
        const cachedVersion = hit.version_id
          ? recordReads.getVersion(hit.record_id, hit.version_id)
          : undefined;
        if (hitMedia && hitHeadline && hitCorpus && (hasCaption || !cachedVersion)) {
          if (!hasCaption && hit.version_id)
            uncaptioned.push({ record_id: hit.record_id, version_id: hit.version_id, hasSource: true });
          enriched[index] = {
            record_id: hit.record_id,
            version_id: hit.version_id,
            corpus_id: hitCorpus,
            headline: hitHeadline,
            caption: hasCaption ? hitCaption : "",
            source: sourceName,
            created_at: createdAt,
            media: withThumbnailUrl(hitMedia, hit.record_id, hit.version_id, allowedThumbnailOrigins),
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
          namespace,
          sourceName,
          createdAt,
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
          namespace,
          sourceName,
          createdAt,
          score,
          modality,
          rank,
          explanation,
        } = entry;
        if (versionData) {
          const base = toImageItem(
            {
              record_id: hit.record_id,
              source: source || { corpus_id: hitCorpus, namespace },
              current_version_id: hit.version_id,
            },
            versionData,
            hitHeadline,
          );
          const baseMedia = base?.media
            ? (({ thumbnail_url: _proxy, ...rest }) => rest)(base.media)
            : null;
          const mergedMedia = withThumbnailUrl(
            hitMedia ? { ...(baseMedia || {}), ...hitMedia } : base?.media || null,
            hit.record_id,
            hit.version_id || versionData.version_id,
            allowedThumbnailOrigins,
          );
          if (mergedMedia) {
            const headline = hitHeadline || base?.headline || hit.record_id;
            const caption =
              [hitCaption, base?.caption]
                .find((candidate) => candidate && candidate !== headline) || "";
            enriched[index] = {
              record_id: hit.record_id,
              version_id: hit.version_id,
              corpus_id:
                base?.corpus_id || hitCorpus || source?.corpus_id || "",
              headline,
              caption,
              source: base?.source || sourceName,
              created_at: base?.created_at || createdAt,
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
          const caption = hitCaption;
          const headline = hitHeadline || caption || hit.record_id;
          enriched[index] = {
            record_id: hit.record_id,
            version_id: hit.version_id,
            corpus_id: hitCorpus || source?.corpus_id || "",
            headline,
            caption: caption && caption !== headline ? caption : "",
            source: sourceName || nonEmpty(source?.namespace),
            created_at: createdAt,
            media: withThumbnailUrl(hitMedia, hit.record_id, hit.version_id, allowedThumbnailOrigins),
            modality,
            rank,
            ...(score !== undefined ? { score } : {}),
            ...(explanation ? { explanation } : {}),
          };
        }
      };

      if (pending.length > 0) {
        const { absent, forbidden, confirmedSources } = await prefetch(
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
          const { hit, hitCorpus, namespace } = entry;
          if (forbidden.has(hit.record_id)) continue;
          if (absent.has(hit.record_id)) {
            if (!hitCorpus) continue;
            const source = hitCorpus
              ? { corpus_id: hitCorpus, namespace }
              : null;
            finalizeHit(entry, source, null);
            continue;
          }
          const inlineSource = hitCorpus
            ? { corpus_id: hitCorpus, namespace }
            : null;
          const cachedSource =
            inlineSource || confirmedSources.get(hit.record_id);
          const cachedVersion = recordReads.getVersion(hit.record_id, hit.version_id);
          if (cachedSource && (!hit.version_id || cachedVersion)) {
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
                  const { hit, hitCorpus, namespace } = next;
                  // Fallback to individual cached Record source & immutable Version reads.
                  const [source, versionData] = await Promise.all([
                    hitCorpus
                      ? { corpus_id: hitCorpus, namespace }
                      : confirmedSources.get(hit.record_id) || fetchSource(timed.call, hit.record_id, signal),
                    hit.version_id
                      ? fetchVersion(timed.call, hit.record_id, hit.version_id, signal)
                      : null,
                  ]);
                  signal.throwIfAborted();
                  if (source && ids.includes(source.corpus_id)) {
                    if (versionData) recordReads.setVersion(hit.record_id, hit.version_id, versionData);
                    finalizeHit(next, source, versionData);
                  }
                }
              },
            ),
          );
        }
      }
      signal?.throwIfAborted();
      if (uncaptioned.length) warmCaptions(uncaptioned, ids);

      const items = enriched
        .filter((item) => item && ids.includes(item.corpus_id))
        .slice(0, limit)
        .map((item) => (guessed.has(item.record_id) ? { ...item, low_confidence: true } : item));
      const phases = parseServerTiming(response.serverTiming);
      const data = {
        mode,
        items,
        total: items.length,
        corpora: ids,
        ...(fallback ? { fallback } : {}),
        ...(response.data?.low_confidence === true ? { low_confidence: true } : {}),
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
