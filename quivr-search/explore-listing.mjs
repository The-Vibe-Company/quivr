// Listing and continuation cursors for Explorer. A mixed listing can fall
// back to one lane per corpus, retaining engine order across page boundaries.
import { createHash } from "node:crypto";
import { describe } from "./feed.mjs";
import {
  abortCorpusReads, coalesce, createSearchBudget, failure, READ_TIMEOUT_MS, SEARCH_TIMEOUT_MS,
} from "./search-request.mjs";
import { EXCLUSION_REASONS, exclusionReason, rejectionCode, withModalityPredicates } from "./explore-filters.mjs";

const LIST_ISOLATED = new Set(["filter_too_broad"]);
const MODALITY_LIST_ISOLATED = new Set(["filter_too_broad", "metadata_filter_unavailable"]);
const MAX_FALLBACK_PAGES = 5;
const MAX_SPLIT_HINTS = 64;
const SPLIT_HINT_TTL_MS = 30_000;
// How long an engine that refused ?modality= on a listing is read without it.
const NATIVE_LIST_RETRY_MS = 10 * 60_000;
// Merge candidates of a split listing read in one lookup, at most (the
// engine's lookup bound): the rest, if the merge needs them, one by one.
const MERGE_PREFETCH = 100;
// A listing cursor of the facade's own, for corpora listed one by one.
const SPLIT_CURSOR = "split1.";
// Rows of one engine page a split cursor may say were shown, at most.
const MAX_PAGE_SKIP = 1000;

// The engine's refusal of a listing page, as the Explorer says it.
function listRefusal(response) {
  const code = response?.data?.code;
  if (response?.status === 422 && code === "metadata_filter_unavailable")
    return failure(
      422,
      "Un corpus choisi ne peut pas encore être filtré par métadonnées : il doit être reconstruit.",
      "metadata_filter_unavailable",
    );
  if (response?.status === 422 && code === "filter_too_broad")
    return failure(422, "Ce filtre couvre trop de documents : précisez-le, par exemple avec une période.", "filter_too_broad");
  if (response?.status === 409) return failure(409, "La liste a changé. Rechargez-la.");
  if (response?.status === 422) return failure(422, "Ce filtre n’est pas valide.");
  return failure(503, "Ces documents sont momentanément indisponibles. Réessayez.");
}

function recordsPath(ids, predicates, limit, cursor, modality = "all") {
  const query = new URLSearchParams({
    corpus_ids: ids.join(","),
    order: "accepted_at_desc",
    limit: String(limit),
  });
  if (predicates.length) query.set("metadata", JSON.stringify(predicates));
  if (modality !== "all") query.set("modality", modality);
  if (cursor) query.set("page_cursor", cursor);
  return `/v0/records?${query}`;
}

// A partially consumed first page has no engine cursor to bind its filter.
const filterDigest = (predicates) => createHash("sha256").update(JSON.stringify(predicates)).digest("base64url");

// Where a split listing is: for each corpus still listed, the engine
// cursor of the page it reads (null for the first), how many of that
// page's rows were shown and the last one shown; the corpora left out;
// and the corpora whose rows were already exhausted.
function writeSplit(lanes, excluded, done, modality, predicates) {
  if (!lanes.size) return undefined;
  const state = {
    l: [...lanes].map(([id, lane]) => [id, lane.cursor, lane.skip, lane.last]),
    x: excluded.map((e) => [e.corpus_id, e.reason ?? null, e.fields]),
    d: done,
    f: filterDigest(predicates),
    ...(modality === "all" ? {} : { m: modality }),
  };
  return SPLIT_CURSOR + Buffer.from(JSON.stringify(state)).toString("base64url");
}

// A split cursor read back; one for other corpora or filters, or not one
// of ours, is a list that changed, as the engine says of its own cursors.
function readSplit(cursor, ids, predicates, modality) {
  const changed = () => failure(409, "La liste a changé. Rechargez-la.");
  let state;
  try {
    state = JSON.parse(Buffer.from(cursor.slice(SPLIT_CURSOR.length), "base64url").toString("utf8"));
  } catch {
    throw changed();
  }
  const known = new Set(ids);
  const fields = new Set(withModalityPredicates(predicates, modality).map((p) => p.field));
  const text = (v) => v === null || (typeof v === "string" && v.length > 0);
  const lane = (l) =>
    Array.isArray(l) && l.length === 4 && known.has(l[0]) && text(l[1]) && Number.isInteger(l[2]) && l[2] >= 0 && l[2] <= MAX_PAGE_SKIP && text(l[3]);
  const left = (x) =>
    Array.isArray(x) && x.length === 3 && known.has(x[0]) && (x[1] === null || EXCLUSION_REASONS.has(x[1])) &&
    Array.isArray(x[2]) && x[2].every((f) => fields.has(f));
  const done = Array.isArray(state?.d) ? state.d : [];
  if (
    !state ||
    // Older cursors predate the digest and still carry their field checks.
    (state.f !== undefined && state.f !== filterDigest(predicates)) ||
    (state.m ?? "all") !== modality ||
    !Array.isArray(state.l) ||
    !state.l.length ||
    !state.l.every(lane) ||
    !Array.isArray(state.x) ||
    !state.x.every(left) ||
    (state.d !== undefined && (!Array.isArray(state.d) || !state.d.every((id) => known.has(id))))
  )
    throw changed();
  const laneIds = state.l.map((l) => l[0]);
  const leftIds = state.x.map((x) => x[0]);
  const allIds = [...laneIds, ...leftIds, ...done];
  const allSet = new Set(allIds);
  if (
    new Set(laneIds).size !== laneIds.length ||
    new Set(leftIds).size !== leftIds.length ||
    new Set(done).size !== done.length ||
    allIds.length !== ids.length ||
    allSet.size !== ids.length ||
    !ids.every((id) => allSet.has(id))
  )
    throw changed();
  return {
    lanes: new Map(state.l.map(([id, at, skip, last]) => [id, { cursor: at, skip, last }])),
    excluded: state.x.map(([corpus_id, reason, f]) => ({ corpus_id, fields: f, ...(reason ? { reason } : {}) })),
    done,
  };
}

export function createListing({ upstream, records, rememberSources, hydrate, version, prefetch }) {
  let corpusGeneration = 0;
  const inFlight = new Map();
  // Remember how to ask, never the answer. Each split still reads every corpus,
  // so a rebuilt corpus contributes its latest rows on the very next request.
  const splitHints = new Map();

  // Older engines reject unknown query parameters before decoding the cursor.
  // Repeat the legacy predicates when that engine issues the next cursor.
  // Such an engine is read the legacy way for a while (as images.mjs does),
  // so each lane of a split listing does not pay the refused read again.
  let nativeListUnsupportedUntil = 0;
  async function browseOnce(ids, predicates, limit, cursor, modality, budget, signal) {
    const generation = corpusGeneration;
    const read = async (filters, mode) => {
      const ms = budget(READ_TIMEOUT_MS);
      if (!ms) throw listRefusal();
      const page = await upstream(recordsPath(ids, filters, limit, cursor, mode), "GET", undefined, ms, signal);
      signal?.throwIfAborted();
      return page;
    };
    const legacy = () => read(withModalityPredicates(predicates, modality), "all");
    if (modality !== "all" && Date.now() < nativeListUnsupportedUntil) return legacy();
    const response = await read(predicates, modality);
    if (modality !== "all" && response.status === 422 && rejectionCode(response) === "invalid_query") {
      const fallback = await legacy();
      // Only an engine that answers the legacy read is taken to lack the parameter.
      if (fallback.status === 200 && generation === corpusGeneration) nativeListUnsupportedUntil = Date.now() + NATIVE_LIST_RETRY_MS;
      return fallback;
    }
    return response;
  }

  // Fallback for image browse on corpora without metadata filtering: scan
  // unfiltered listing pages and keep only records carrying an image Blob Part.
  async function scanUnfilteredImages(ids, limit, signal, budget, { maxPages = MAX_FALLBACK_PAGES } = {}) {
    const revision = records.revision;
    const pageLimit = Math.min(100, Math.max(limit * 2, 50));
    const collected = [];
    const seen = new Set();
    const acceptedAt = new Map();
    let cursor = "";
    let bounded = false;
    for (let page = 0; page < maxPages && collected.length < limit; page++) {
      const timeout = budget(READ_TIMEOUT_MS);
      if (timeout <= 0) {
        if (page === 0) throw failure(503, "Ces documents sont momentanément indisponibles. Réessayez.");
        bounded = true;
        break;
      }
      const path = recordsPath(ids, [], pageLimit, cursor);
      const response = await upstream(path, "GET", undefined, timeout, signal);
      if (response.status !== 200) {
        if (page === 0) throw failure(503, "Ces documents sont momentanément indisponibles. Réessayez.");
        bounded = true;
        break;
      }
      const pageRecords = Array.isArray(response.data?.items) ? response.data.items : [];
      signal?.throwIfAborted();
      const hydrated = await hydrate(records.visible(pageRecords, revision), signal, budget);
      let truncatedPage = false;
      for (const entry of hydrated) {
        if (seen.has(entry.record.record_id)) continue;
        if (!describe(entry.record, entry.version, entry.version.accepted_at).media) continue;
        if (collected.length >= limit) {
          truncatedPage = true;
          break;
        }
        seen.add(entry.record.record_id);
        const at = Date.parse(entry.version.accepted_at);
        acceptedAt.set(entry.record.record_id, Number.isFinite(at) ? at : -Infinity);
        collected.push(entry.record);
      }
      const next = typeof response.data?.next_page_cursor === "string" ? response.data.next_page_cursor.trim() : "";
      const hasMore = Boolean(next && next !== cursor && pageRecords.length);
      if (truncatedPage || (collected.length >= limit && hasMore)) {
        bounded = true;
        break;
      }
      if (!hasMore) break;
      if (page + 1 >= maxPages) {
        bounded = true;
        break;
      }
      cursor = next;
    }
    return { items: collected, acceptedAt, ...(bounded ? { bounded: true } : {}) };
  }

  async function scanBroadCorpora(targetIds, limit, signal, listBudget) {
    const failedIds = new Set();
    const emptyIds = new Set();
    const acceptedAt = new Map();
    const results = await Promise.all(
      targetIds.map((id) =>
        scanUnfilteredImages([id], limit, signal, listBudget, { maxPages: 1 })
          .then((res) => ({ id, res }))
          .catch((err) => {
            if (signal?.aborted) throw err;
            failedIds.add(id);
            return { id, res: { items: [], bounded: false } };
          }),
      ),
    );
    const seen = new Set();
    const items = [];
    let bounded = false;
    for (const { id, res } of results) {
      if (res.bounded) bounded = true;
      if (!failedIds.has(id) && !res.items.length) emptyIds.add(id);
      for (const rec of res.items) {
        if (seen.has(rec.record_id)) continue;
        seen.add(rec.record_id);
        const at = res.acceptedAt?.get(rec.record_id);
        acceptedAt.set(rec.record_id, at ?? -Infinity);
        items.push(rec);
      }
    }
    items.sort((a, b) => {
      const da = acceptedAt.get(a.record_id) ?? -Infinity;
      const db = acceptedAt.get(b.record_id) ?? -Infinity;
      if (da !== db) return db - da;
      return String(b.record_id).localeCompare(String(a.record_id));
    });
    return {
      items: items.slice(0, limit),
      bounded: bounded || items.length > limit,
      failedIds,
      emptyIds,
    };
  }

  // One corpus's next rows of a split listing. A page read again may have
  // moved: its rows already shown end at the last one shown when it is still
  // there. A corpus that fails, other than for a listing that changed, is
  // left out; one the browser left stops all.
  async function lanePage(id, lane, predicates, limit, signal, budget, modality) {
    const revision = records.revision;
    let { cursor, skip, last } = lane;
    try {
      for (let reads = 0; reads < 3; reads++) {
        const timeout = budget(READ_TIMEOUT_MS);
        if (timeout <= 0) return { id, deferred: true, lane: { cursor, skip, last } };
        const response = await browseOnce([id], predicates, limit, cursor, modality, budget, signal);
        if (response.status !== 200) return { id, response };
        const items = response.data?.items || [];
        signal?.throwIfAborted();
        rememberSources(records.visible(items, revision));
        const at = last ? items.findIndex((r) => r.record_id === last) : -1;
        const from = at >= 0 ? at + 1 : Math.min(skip, items.length);
        const next = response.data?.next_page_cursor;
        if (from < items.length || !next)
          return { id, ok: true, cursor, skip: from, last, items: items.slice(from), next, excluded: response.data?.excluded_corpora || [] };
        [cursor, skip, last] = [next, 0, null];
      }
      return { id, deferred: true, lane: { cursor, skip, last } };
    } catch (error) {
      if (signal?.aborted) throw error;
      return { id, response: null };
    }
  }

  // Once all the heads are known, load acceptance times lazily. Leave
  // unconsumed rows on their original page for the continuation cursor.
  async function mergeHeads(ok, limit, signal, budget) {
    const accepted = new Map();
    const readAccepted = async (record) => {
      if (!record?.current_version_id || accepted.has(record.record_id)) return true;
      const timeout = budget(READ_TIMEOUT_MS);
      if (timeout <= 0) return false;
      const data = await version(record.record_id, record.current_version_id, signal, timeout).catch((error) => {
        if (signal?.aborted) throw error;
        return null;
      });
      const at = Date.parse(data?.accepted_at);
      accepted.set(record.record_id, Number.isFinite(at) ? at : -Infinity);
      return true;
    };
    const heads = ok.map((r) => ({ ...r, taken: 0 }));
    let budgetExhausted = false;
    if (ok.length > 1) {
      // The rows the merge may compare, read in one lookup into the cache
      // version() reads, lanes interleaved so each lane's next rows come
      // first: the merge below then costs no round trip per emitted row.
      const candidates = [];
      for (let at = 0; at < limit && candidates.length < MERGE_PREFETCH; at++)
        for (const h of heads) {
          const r = h.items[at];
          if (r?.current_version_id && !r.withdrawn && candidates.length < MERGE_PREFETCH) candidates.push(r);
        }
      const timeout = budget(READ_TIMEOUT_MS);
      if (candidates.length && timeout > 0) {
        const { absent } = await prefetch(
          candidates.map((r) => ({ record_id: r.record_id, version_id: r.current_version_id, source: r.source })),
          signal,
          timeout,
        ).catch((error) => {
          if (signal?.aborted) throw error;
          return { absent: new Set() };
        });
        // A Record the engine answered absent sorts as one whose Version is unreadable.
        for (const id of absent) accepted.set(id, -Infinity);
      }
      // Hydrate only the current head of each surviving lane, then lazily read
      // the next row of whichever lane emits — bounding reads to at most
      // ok.length + items.length instead of every fetched row in every lane.
      const ready = await Promise.all(heads.map((h) => (h.items.length ? readAccepted(h.items[0]) : true)));
      signal?.throwIfAborted();
      budgetExhausted = ready.some((r) => r === false);
    }
    const time = (r) => accepted.get(r.record_id) ?? -Infinity;
    const newer = (a, b) => time(a) > time(b) || (time(a) === time(b) && a.record_id > b.record_id);
    const items = [];
    while (items.length < limit && !budgetExhausted) {
      let best;
      for (const h of heads)
        if (h.taken < h.items.length && (!best || newer(h.items[h.taken], best.items[best.taken]))) best = h;
      if (!best) break;
      items.push(best.items[best.taken++]);
      if (best.taken === best.items.length && best.next) break;
      if (ok.length > 1 && items.length < limit && best.taken < best.items.length) {
        const loaded = await readAccepted(best.items[best.taken]);
        signal?.throwIfAborted();
        if (!loaded) {
          budgetExhausted = true;
          break;
        }
      }
    }
    if (budgetExhausted && items.length === 0)
      throw failure(503, "Ces documents sont momentanément indisponibles. Réessayez.");
    return { items, heads };
  }

  // The corpora listed one by one, merged newest first by their current
  // Version's acceptance time (read once, kept for the page's rows), then by
  // Record id. A corpus whose read rows run out while it has more ends the
  // page there, so no later page holds a newer row.
  async function listApart(ids, predicates, limit, { lanes, excluded, done = [] }, signal, budget, isolatedCodes = LIST_ISOLATED, modality = "all") {
    const read = await Promise.all(ids.filter((id) => lanes.has(id)).map((id) => lanePage(id, lanes.get(id), predicates, limit, signal, budget, modality)));
    const deferred = read.filter((r) => r.deferred);
    const failed = read.filter((r) => !r.ok && !r.deferred);
    const changed = failed.find((r) => r.response?.status === 409);
    if (changed) throw listRefusal(changed.response);
    const ok = read.filter((r) => r.ok);
    const left = new Map(excluded.map((e) => [e.corpus_id, e]));
    for (const e of ok.flatMap((r) => r.excluded)) if (!left.has(e.corpus_id)) left.set(e.corpus_id, e);
    for (const r of failed) left.set(r.id, { corpus_id: r.id, fields: [], reason: exclusionReason(r.response) });
    // A filtered lane can advance through several empty pages. Until its
    // next head is known, a row from another lane could be out of order.
    if (deferred.some((entry) => entry.lane.cursor !== lanes.get(entry.id).cursor)) {
      const pending = new Map(lanes);
      for (const entry of deferred) pending.set(entry.id, entry.lane);
      for (const id of left.keys()) pending.delete(id);
      const pendingExcluded = [...left.values()];
      return {
        items: [],
        ...(pendingExcluded.length ? { excluded_corpora: pendingExcluded } : {}),
        next_page_cursor: writeSplit(pending, pendingExcluded, done, modality, predicates),
      };
    }
    if (!ok.length) {
      // None answers: a refusal other than the filter's breadth says why, else that one.
      if (!failed.length || deferred.length) throw failure(503, "Ces documents sont momentanément indisponibles. Réessayez.");
      const other = failed.find((r) => !(r.response?.status === 422 && isolatedCodes.has(r.response.data?.code)));
      throw listRefusal(other ? other.response : failed[0].response);
    }
    const { items, heads } = await mergeHeads(ok, limit, signal, budget);
    const after = new Map();
    for (const h of heads) {
      if (h.taken < h.items.length)
        after.set(h.id, { cursor: h.cursor, skip: h.skip + h.taken, last: h.taken ? h.items[h.taken - 1].record_id : h.last });
      else if (h.next) after.set(h.id, { cursor: h.next, skip: 0, last: null });
    }
    for (const d of deferred) after.set(d.id, d.lane);
    const exhausted = new Set(done);
    for (const h of heads) if (!after.has(h.id) && !left.has(h.id)) exhausted.add(h.id);
    const next_page_cursor = writeSplit(after, [...left.values()], [...exhausted], modality, predicates);
    return {
      items,
      ...(left.size ? { excluded_corpora: [...left.values()] } : {}),
      ...(next_page_cursor ? { next_page_cursor } : {}),
    };
  }

  // One listing page of the corpora under the predicates, newest first.
  // A filter too broad for one corpus of several (a large corpus next to
  // small ones) leaves that corpus out instead of the whole list: the
  // corpora are then listed one by one and merged, newest first, under a
  // cursor of the facade's own.
  async function readPage({ ids, predicates, limit, cursor, modality }, signal, listBudget, splitKey) {
    const generation = corpusGeneration;
    const isolatedCodes = modality === "all" ? LIST_ISOLATED : MODALITY_LIST_ISOLATED;

    if (cursor?.startsWith(SPLIT_CURSOR))
      return listApart(ids, predicates, limit, readSplit(cursor, ids, predicates, modality), signal, listBudget, isolatedCodes, modality);
    const hinted = splitKey && splitHints.get(splitKey)?.until > Date.now();
    const response = hinted ? null : await browseOnce(ids, predicates, limit, cursor, modality, listBudget, signal);
    if (response?.status === 200) {
      signal?.throwIfAborted();
      return response.data;
    }

    // Single-corpus bare image browse never fails with 422/503 on pre-0.23 or oversized text-only corpora.
    if (ids.length === 1 && modality === "image" && !predicates.length && !cursor) {
      const code = rejectionCode(response);
      if (response.status === 422 && code === "metadata_filter_unavailable") {
        return scanUnfilteredImages(ids, limit, signal, listBudget);
      }
      if (response.status === 422 && code === "filter_too_broad") {
        const scanned = await scanUnfilteredImages(ids, limit, signal, listBudget, { maxPages: 1 });
        return {
          ...scanned,
          excluded_corpora: [{ corpus_id: ids[0], fields: [], reason: "filter_too_broad" }],
        };
      }
    }

    const stableRefusal = response?.status === 422 && isolatedCodes.has(response.data?.code);
    const shouldSplit = splitKey && (hinted || stableRefusal || (modality !== "all" && response.status >= 500));
    if (!shouldSplit) throw listRefusal(response);

    const lanes = new Map(ids.map((id) => [id, { cursor: null, skip: 0, last: null }]));
    try {
      const split = await listApart(ids, predicates, limit, { lanes, excluded: [], done: [] }, signal, listBudget, isolatedCodes, modality);
      signal?.throwIfAborted();
      if (generation === corpusGeneration) {
        if (!split.excluded_corpora?.some((entry) => isolatedCodes.has(entry.reason))) {
          splitHints.delete(splitKey);
        } else if (stableRefusal) {
          splitHints.delete(splitKey);
          splitHints.set(splitKey, { ids, until: Date.now() + SPLIT_HINT_TTL_MS });
          if (splitHints.size > MAX_SPLIT_HINTS) splitHints.delete(splitHints.keys().next().value);
        }
      }
      // An empty page with a cursor is waiting for the next ordered head.
      // The bounded image scan is only a last resort for an exhausted list.
      if (split.next_page_cursor) return split;
      if (modality === "image" && !predicates.length && !split.items?.length) {
        const broadIds = (split.excluded_corpora || [])
          .filter((e) => e?.reason === "filter_too_broad" && e?.corpus_id)
          .map((e) => e.corpus_id);
        if (broadIds.length) {
          const scanned = await scanBroadCorpora(broadIds, limit, signal, listBudget);
          if (scanned.items.length) {
            const matched = new Set(scanned.items.map((r) => r.source?.corpus_id).filter(Boolean));
            const remainingExcluded = (split.excluded_corpora || [])
              .filter((e) => !matched.has(e.corpus_id))
              .map((e) =>
                scanned.failedIds.has(e.corpus_id)
                  ? { corpus_id: e.corpus_id, fields: [], reason: "unavailable" }
                  : e,
              );
            return {
              items: scanned.items,
              ...(remainingExcluded.length ? { excluded_corpora: remainingExcluded } : {}),
              ...(scanned.bounded ? { bounded: true } : {}),
            };
          }
        }
      }
      return split;
    } catch (error) {
      if (hinted && generation === corpusGeneration) splitHints.delete(splitKey);
      if (modality === "image" && !predicates.length && error.code === "metadata_filter_unavailable") {
        return scanUnfilteredImages(ids, limit, signal, listBudget);
      }
      if (modality === "image" && !predicates.length && error.code === "filter_too_broad") {
        const scanned = await scanBroadCorpora(ids, limit, signal, listBudget);
        if (scanned.items.length) {
          const excluded_corpora = [
            ...[...scanned.failedIds].map((corpus_id) => ({ corpus_id, fields: [], reason: "unavailable" })),
            ...[...scanned.emptyIds].map((corpus_id) => ({ corpus_id, fields: [], reason: "filter_too_broad" })),
          ];
          return {
            items: scanned.items,
            ...(excluded_corpora.length ? { excluded_corpora } : {}),
            ...(scanned.bounded ? { bounded: true } : {}),
          };
        }
        if (scanned.failedIds.size > 0) throw failure(503, "Ces documents sont momentanément indisponibles. Réessayez.");
        return { items: [] };
      }
      throw error;
    }
  }

  return {
    // Simultaneous readers of one page share its engine work, including
    // hydration. Once it settles only the routing hint can be reused.
    list(ids, predicates, limit, cursor, modality, signal) {
      const params = [ids, predicates, modality, limit, cursor || null];
      const splitKey = !cursor && ids.length > 1 && (predicates.length || modality !== "all") ? JSON.stringify(params) : null;
      const revision = records.revision;
      const key = JSON.stringify([...params, revision]);
      const request = { ids, predicates, limit, cursor, modality };
      return coalesce(inFlight, key, signal, SEARCH_TIMEOUT_MS, async (shared) => {
        const { remaining } = createSearchBudget(shared);
        const { items = [], ...page } = await readPage(request, shared, remaining, splitKey);
        const rows = await hydrate(records.visible(items, revision), shared, remaining);
        const visible = revision === records.revision
          ? rows : rows.filter(({ record }) => !records.droppedSince(record.record_id, revision));
        return { ...page, rows: visible };
      }, SEARCH_TIMEOUT_MS);
    },
    dropCorpora(ids) {
      corpusGeneration++;
      abortCorpusReads(inFlight, ids);
      nativeListUnsupportedUntil = 0;
      for (const [key, hint] of splitHints) {
        if (hint.ids.some((id) => ids.has(id))) splitHints.delete(key);
      }
    },
  };
}
