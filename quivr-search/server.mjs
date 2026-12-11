// Same-origin demo entrypoint. Core credentials and corpus scope stay server-side.
import http from "node:http";
import https from "node:https";
import { AsyncLocalStorage } from "node:async_hooks";
import { createHash, createHmac, randomUUID, timingSafeEqual } from "node:crypto";
import { promisify } from "node:util";
import { setTimeout as delay } from "node:timers/promises";
import { Readable } from "node:stream";
import { pipeline } from "node:stream/promises";
import zlib from "node:zlib";
import { readFile, readdir, rename, writeFile } from "node:fs/promises";
import { dirname, extname, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";
import { feedGuard, imageType, parseSuggestions } from "./feeds.mjs";
import { createFeed } from "./feed.mjs";
import { boundsOf, createCatalog, statsQuery, topicsQuery } from "./catalog.mjs";
import { alertRoutes } from "./alerts.mjs";
import { createAdmin } from "./admin.mjs";
import { createPhaseWindow } from "./phases.mjs";
import { activePlugins } from "./admin-plugins.mjs";
import { corporaPicker, createViews } from "./views.mjs";
import { demoCorpora } from "./corpora.mjs";
import { createExplorer, createHistory, FROM_SEARCH_CACHE, predicatesOf } from "./explore.mjs";
import { createImages } from "./images.mjs";
import { createRecordReads } from "./record-reads.mjs";
import { buildPageCsp, parseThumbnailImgOrigins } from "./csp.mjs";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "dist");
const core = process.env.QUIVR_API_URL?.replace(/\/$/, "");
const key = process.env.QUIVR_API_KEY;
const rawAdminURL = (process.env.QUIVR_ADMIN_URL || "").trim();
const rawAdminKey = (process.env.QUIVR_ADMIN_KEY || "").trim();
if (Boolean(rawAdminURL) !== Boolean(rawAdminKey))
  throw new Error(
    "Configure QUIVR_ADMIN_URL and QUIVR_ADMIN_KEY together, or omit both",
  );
const adminCore = rawAdminURL ? rawAdminURL.replace(/\/$/, "") : core;
const adminKey = rawAdminKey || key;
const password = process.env.DEMO_PASSWORD;
const host = process.env.HOST || "127.0.0.1";
const port = Number(process.env.PORT || 5183);
const secure = process.env.DEMO_SECURE_COOKIE === "true";
// Tests only: how long the Admin tab reuses a read of the engine's rollups.
const statsMs = Number(process.env.DEMO_STATS_MS);
if (!core || !key || (!password && host !== "127.0.0.1"))
  throw new Error(
    "Configure QUIVR_API_URL, QUIVR_API_KEY and DEMO_PASSWORD for public serving",
  );
// The demo corpus, and the other corpora the demo reads (THE-1171): searched,
// followed in the feed and browsed in the Explorer, never written to. A corpus
// that stops being read takes its feed, index and Admin view with it.
const corpora = demoCorpora({
  upstream: (...args) => upstream(...args),
  configured: process.env.QUIVR_DEMO_CORPORA,
  onDropped: (ids) => {
    const dropped = new Set(ids);
    recordReads.dropCorpora(dropped);
    searchProfiles = undefined;
    logoOwnershipRevision++;
    for (const [id, owner] of logoOwners) {
      if (dropped.has(owner.corpusId)) logoOwners.delete(id);
    }
    for (const [key, entry] of thumbnails) {
      if (dropped.has(entry.corpusId)) evictThumbnail(key);
    }
    for (const [key, entry] of previews) {
      if (dropped.has(entry.corpusId)) evictPreview(key, entry);
    }
    explorer.dropCorpora(dropped);
    images.dropCorpora(dropped);
    for (const id of ids) {
      liveFeeds.get(id)?.stop();
      liveFeeds.delete(id);
      catalogs.delete(id);
      if (admin?.corpus === id) admin = undefined;
    }
    for (const [recordId, entry] of recordCorpora) {
      if (dropped.has(entry.corpusId)) recordCorpora.delete(recordId);
    }
  },
});
// Sources (THE-732): feed discovery under the private-address refusal,
// deployment-provided suggestions, and removed sources hidden from lists.
const feeds = feedGuard({
  privateOrigins: (process.env.DEMO_FEED_PRIVATE_ORIGINS || "").split(","),
});
const suggestions = parseSuggestions(
  process.env.DEMO_FEED_SUGGESTIONS,
  console.warn,
);
// Source logos: the icon of the site behind each RSS source, fetched under
// the same refusal and served from this origin (the page's CSP keeps images
// same-origin). Kept a day once found, an hour when the site has none.
const LOGO_TTL = 86400000;
const LOGO_MISS_TTL = 3600000;
const MAX_LOGOS = 200;
const MAX_LOGO_CACHE_BYTES = 16 << 20;
const logos = new Map();
const logoOwners = new Map();
const LOGO_OWNER_TTL = 60_000;
let logoOwnershipRevision = 0;
let logoBytes = 0;
function evictLogo(key) {
  logoBytes -= logos.get(key)?.logo?.bytes.length || 0;
  logos.delete(key);
}
function logoFor(feedURL) {
  const known = logos.get(feedURL);
  if (known && (known.pending || Date.now() < known.until)) return known.pending || known.logo;
  const pending = feeds
    .logo(feedURL)
    .catch(() => null)
    .then((logo) => {
      evictLogo(feedURL);
      logos.set(feedURL, { logo, until: Date.now() + (logo ? LOGO_TTL : LOGO_MISS_TTL) });
      logoBytes += logo?.bytes.length || 0;
      // Oldest first, until both the count and the bytes fit.
      for (const [key, entry] of logos) {
        if (logos.size <= MAX_LOGOS && logoBytes <= MAX_LOGO_CACHE_BYTES) break;
        if (key !== feedURL && !entry.pending) evictLogo(key);
      }
      return logo;
    });
  evictLogo(feedURL);
  logos.set(feedURL, { pending });
  return pending;
}
const stateFile = process.env.DEMO_STATE_FILE;
let removed = new Set();
// Alerts (THE-734) created by the demo, oldest first, and when each was
// created here: the core does not date Subscriptions.
let alertIDs = [];
// Keyed by ids and namespaces people choose: maps without a prototype, so
// a namespace such as "__proto__" is an ordinary key.
let alertDates = Object.create(null);
// Names people gave their sources, by Source Namespace: the core names a
// source by its namespace only, which Records and alerts already use.
let sourceNames = Object.create(null);
if (stateFile)
  try {
    const saved = JSON.parse(await readFile(stateFile, "utf8"));
    removed = new Set(saved.removed || []);
    alertIDs = Array.isArray(saved.alerts) ? saved.alerts : [];
    if (saved.created && typeof saved.created === "object")
      alertDates = Object.assign(Object.create(null), saved.created);
    if (saved.names && typeof saved.names === "object")
      sourceNames = Object.assign(Object.create(null), saved.names);
  } catch (error) {
    if (error.code !== "ENOENT")
      console.warn("DEMO_STATE_FILE is unreadable; starting empty.");
  }
async function saveState() {
  if (!stateFile) return;
  const data = JSON.stringify({
    removed: [...removed],
    alerts: alertIDs,
    created: alertDates,
    names: sourceNames,
  });
  try {
    await writeFile(stateFile + ".tmp", data);
    await rename(stateFile + ".tmp", stateFile);
  } catch {
    // The removal still holds in memory until the next restart.
    console.warn("DEMO_STATE_FILE could not be written.");
  }
}
let admin;
// The phases of the searches this facade relayed, for the Admin tab.
const searchPhases = createPhaseWindow();
// One feed and one index per corpus read, made on first use.
const liveFeeds = new Map();
const catalogs = new Map();
// The Versions the demo read of each Record, for the Explorer's history.
const history = createHistory();
const recordReads = createRecordReads();
// Every article of a corpus, indexed for the demo's numbers (THE-1038).
// Alerts watch the demo corpus only.
const catalogFor = (corpus) => {
  if (!catalogs.has(corpus))
    catalogs.set(
      corpus,
      createCatalog({
        upstream,
        corpus,
        caught: () => (corpus === corpora.demo() ? alerts.matched(corpus) : {}),
        ready: () => feedFor(corpus).ready(),
        // Reuse the records and versions the feed, Explorer and Images readers
        // already cached instead of reading each Version again for the index.
        records: recordReads,
      }),
    );
  return catalogs.get(corpus);
};
const feedFor = (corpus) => {
  if (!liveFeeds.has(corpus))
    liveFeeds.set(
      corpus,
      createFeed({
        core,
        key,
        corpus,
        upstream,
        index: catalogFor(corpus),
        onVersion: history.note,
        records: recordReads,
      }),
    );
  return liveFeeds.get(corpus);
};
// The index, with the feed's change stream keeping it current.
const indexFor = (corpus) => {
  feedFor(corpus).start();
  return catalogFor(corpus);
};
const readable = (options) => corpora.readable(options);
const picked = corporaPicker({ readable, demo: corpora.demo });
const views = createViews({ feedFor, indexFor, upstream });
const explorer = createExplorer({
  upstream: (...args) => upstream(...args),
  readable,
  picked,
  demo: corpora.demo,
  history,
  records: recordReads,
  profiles: () => profiles("/v0/search/profiles"),
  facetAccuracy: process.env.QUIVR_DEMO_FACET_ACCURACY,
});
const thumbnailImgOrigins = parseThumbnailImgOrigins(
  process.env.QUIVR_THUMBNAIL_IMG_ORIGINS,
  (token) =>
    console.warn(
      `QUIVR_THUMBNAIL_IMG_ORIGINS: ignoring invalid origin ${JSON.stringify(token)}`,
    ),
);
const pageCsp = buildPageCsp(thumbnailImgOrigins);
const images = createImages({
  upstream: (...args) => upstream(...args),
  readable,
  history,
  records: recordReads,
  thumbnailOrigins: thumbnailImgOrigins,
});
// The plugins the engine runs, for the Admin tab's Plugins section (THE-797).
const plugins = activePlugins({ upstream: (...args) => upstream(...args) });
// The Admin tab (THE-796) follows the Fil's change stream of the demo corpus.
const adminFor = (corpus) =>
  (admin ||= {
    corpus,
    view: createAdmin({
      upstream,
      corpus,
      follow: (watcher) => feedFor(corpus).watch(watcher),
      statsMs: statsMs > 0 ? statsMs : undefined,
    }),
  }).view;
const alerts = alertRoutes({
  records: recordReads,
  upstream: (...args) => upstream(...args),
  jsonBody: (req) => jsonBody(req),
  fail: (status, message) => fail(status, message),
  evaluator: process.env.QUIVR_DEMO_ALERTS_EVALUATOR,
  owner: "quivr-web-demo",
  // Described alerts (THE-763) need a classifier behind the alerts plugin; the
  // deployment says so here rather than the facade probing the core with a
  // throwaway Subscription.
  described: ["1", "true"].includes(process.env.DEMO_DESCRIBED_ALERTS || ""),
  registry: {
    ids: () => [...alertIDs],
    created: (id) => alertDates[id],
    add: async (ids, at) => {
      alertIDs = [...alertIDs, ...ids.filter((id) => !alertIDs.includes(id))];
      if (at) for (const id of ids) alertDates[id] ||= at;
      await saveState();
    },
    remove: async (ids) => {
      alertIDs = alertIDs.filter((id) => !ids.includes(id));
      for (const id of ids) delete alertDates[id];
      await saveState();
    },
  },
});
const equal = (a, b) =>
  timingSafeEqual(
    createHash("sha256").update(a).digest(),
    createHash("sha256").update(b).digest(),
  );
const sign = (value) =>
  createHmac("sha256", key + (password || ""))
    .update("quivr-demo-session:" + value)
    .digest("hex");
const fail = (status, message) => Object.assign(new Error(message), { status });
// A write for a demo corpus that is no longer the demo's (its databases were
// reset): the page reloads its session on this code.
const changed = () =>
  Object.assign(fail(409, "La démo a été réinitialisée. La page se recharge."), {
    code: "demo_corpus_changed",
  });
// The engine's answer to a write on the demo corpus; a 404 because the
// corpus is gone forgets it.
async function written(response) {
  if ([404, 409].includes(response.status) && !(await corpora.confirm({ fresh: true }))) throw changed();
  return response;
}
async function jsonBody(req) {
  if (!req.headers["content-type"]?.startsWith("application/json"))
    throw fail(415, "Requête JSON attendue.");
  const chunks = [];
  let size = 0;
  for await (const chunk of req) {
    size += chunk.length;
    if (size > 1 << 20) throw fail(413, "Le texte est trop volumineux.");
    chunks.push(chunk);
  }
  try {
    return JSON.parse(Buffer.concat(chunks).toString("utf8"));
  } catch {
    throw fail(400, "Requête invalide.");
  }
}
// What the request being answered waited on in the core, for its
// Server-Timing header: calls made and time spent in them.
const coreTime = new AsyncLocalStorage();
async function upstream(path, method = "GET", body, timeout = 8000, signal) {
  const spent = coreTime.getStore();
  const started = performance.now();
  try {
    return await upstreamCall(path, method, body, timeout, signal);
  } catch (error) {
    signal?.throwIfAborted();
    throw error;
  } finally {
    if (spent) {
      spent.calls++;
      spent.ms += performance.now() - started;
    }
  }
}
function readBounded(stream, limit) {
  return new Promise((resolve, reject) => {
    if (stream.destroyed) {
      reject(stream.errored || new Error("Upstream response closed prematurely"));
      return;
    }
    const chunks = [];
    let size = 0;
    const cleanup = () => {
      stream.off("data", onData);
      stream.off("end", onEnd);
      stream.off("error", onError);
      stream.off("close", onClose);
    };
    const onData = (chunk) => {
      size += chunk.length;
      if (size > limit) {
        cleanup();
        stream.on("error", () => {});
        stream.destroy();
        reject(
          Object.assign(fail(502, "Réponse du moteur invalide."), {
            oversized: true,
          }),
        );
        return;
      }
      chunks.push(chunk);
    };
    const onEnd = () => {
      cleanup();
      resolve(chunks.length === 1 ? chunks[0] : Buffer.concat(chunks, size));
    };
    const onError = (error) => {
      cleanup();
      reject(error);
    };
    const onClose = () => {
      if (!stream.readableEnded) {
        cleanup();
        reject(stream.errored || new Error("Upstream response closed prematurely"));
      }
    };
    stream.on("data", onData);
    stream.on("end", onEnd);
    stream.on("error", onError);
    stream.on("close", onClose);
  });
}
async function upstreamCall(path, method, body, timeout, signal) {
  const isAdmin = path === "/v0/admin" || path.startsWith("/v0/admin/");
  const targetCore = isAdmin ? adminCore : core;
  const targetKey = isAdmin ? adminKey : key;
  const response = await coreRequest(targetCore + path, {
    method,
    headers: {
      Authorization: `Bearer ${targetKey}`,
      "Content-Type": "application/json",
    },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: signal ? AbortSignal.any([signal, AbortSignal.timeout(timeout)]) : AbortSignal.timeout(timeout),
    web: false,
  });
  // One lookup answers up to 100 Records and Versions, each read alone
  // within the 2 MiB bound; a larger answer is dropped and the Explorer
  // reads them one by one instead.
  const limit = path === "/v0/records/lookup" ? 32 << 20 : 2 << 20;
  const raw = await readBounded(response.body, limit);
  const data = JSON.parse(raw.toString("utf8"));
  const rawTiming = response.headers["server-timing"];
  return {
    status: response.status,
    data,
    serverTiming:
      rawTiming == null
        ? null
        : Array.isArray(rawTiming)
          ? rawTiming.join(", ")
          : rawTiming,
  };
}
// A single revalidation owns the profile snapshot for this engine key.
const PROFILE_FRESH_MS = 60_000;
const PROFILE_STALE_MS = 5 * 60_000;
let searchProfiles;
function profiles(path) {
  const entry = searchProfiles ??= {};
  const age = Date.now() - entry.readAt;
  if (age < PROFILE_FRESH_MS) return entry.response;
  entry.pending ??= upstream(path).then((response) => {
    if (response.status === 200) {
      // Server-Timing describes the current request, not the cached core read.
      entry.response = { status: 200, data: response.data };
      entry.readAt = Date.now();
    }
    return response;
  }).finally(() => {
    entry.pending = undefined;
  });
  if (age < PROFILE_STALE_MS) {
    void entry.pending.catch(() => {});
    return entry.response;
  }
  return entry.pending;
}
const CONTENT_VARIANTS = new Set(["original", "thumbnail", "preview"]);
const SAFE_INLINE_IMAGES = new Set([
  "image/jpeg",
  "image/png",
  "image/webp",
  "image/gif",
]);
// Audio the engine offers inline; the player streams it by byte ranges.
const SAFE_INLINE_AUDIO = new Set([
  "audio/mpeg",
  "audio/wav",
  "audio/x-wav",
  "audio/mp4",
  "audio/ogg",
  "audio/flac",
  "audio/webm",
]);
// One closed, open-ended or suffix byte range: what the engine serves as 206.
const SINGLE_BYTE_RANGE = /^bytes=(\d+-\d*|-\d+)$/;
const CONTENT_RANGE = /^bytes \d+-\d+\/\d+$/;
const CONTENT_CSP =
  "default-src 'none'; sandbox; frame-ancestors 'none'; base-uri 'none'; form-action 'none'";
// Revalidate part content through the session and corpus gates.
const PART_CONTENT_CACHE_CONTROL = "private, no-cache";
const MAX_THUMBNAIL_CACHE_BYTES = 64 << 20;
const MAX_THUMBNAIL_BYTES = 2 << 20;
const MAX_THUMBNAILS = 4096;
const thumbnails = new Map();
// Concurrent requests for one immutable thumbnail share one engine read; the
// flight is deleted as soon as it settles, so this map only holds in-flight
// keys.
const thumbnailFlights = new Map();
let thumbnailBytes = 0;

function evictThumbnail(key) {
  thumbnailBytes -= thumbnails.get(key)?.bytes.length ?? 0;
  thumbnails.delete(key);
}

function rememberThumbnail(key, head, bytes, upstreamTag, corpusId) {
  evictThumbnail(key);
  thumbnails.set(key, { head, bytes, upstreamTag, corpusId });
  thumbnailBytes += bytes.length;
  while (thumbnailBytes > MAX_THUMBNAIL_CACHE_BYTES || thumbnails.size > MAX_THUMBNAILS) {
    evictThumbnail(thumbnails.keys().next().value);
  }
}
// Image previews: the photo viewer and the cards ask for the same immutable
// (record, version, part) many times at once. A strict byte LRU keeps the
// bytes; every use is still revalidated by the engine (withdrawal, quarantine,
// finer authorization) and concurrent uses share one engine request. Entries
// are scoped by the facade's engine principal and the record's corpus, which
// the corpus gate rechecks before each use; dropped corpora are evicted.
const MAX_PREVIEW_CACHE_BYTES = 32 << 20;
const MAX_PREVIEW_BYTES = 256 << 10;
const MAX_PREVIEWS = 1024;
// Tests only may shorten the five minutes a preview is kept, never lengthen them.
const PREVIEW_TTL_MS = Math.min(Number(process.env.DEMO_PREVIEW_TTL_MS) || Infinity, 5 * 60_000);
const PREVIEW_PRINCIPAL = createHash("sha256").update(`quivr-demo-preview:${key}`).digest("base64url").slice(0, 16);
const previews = new Map();
const previewFlights = new Map();
let previewBytes = 0;

function evictPreview(key, entry) {
  const current = previews.get(key);
  if (!current || (entry && current !== entry)) return;
  previewBytes -= current.bytes.length;
  previews.delete(key);
}

function cachedPreview(key) {
  const entry = previews.get(key);
  if (entry && Date.now() >= entry.until) {
    evictPreview(key, entry);
    return undefined;
  }
  return entry;
}

function rememberPreview(key, entry) {
  evictPreview(key);
  if (entry.bytes.length > MAX_PREVIEW_BYTES) return;
  previews.set(key, entry);
  previewBytes += entry.bytes.length;
  while (previewBytes > MAX_PREVIEW_CACHE_BYTES || previews.size > MAX_PREVIEWS) {
    evictPreview(previews.keys().next().value);
  }
}

// Share one in-flight `start(signal)` among concurrent callers of `key`. A
// caller leaving rejects only its own wait; the shared work is aborted once
// every caller has left before it settled.
function joinFlight(flights, key, start, signal) {
  signal?.throwIfAborted();
  let entry = flights.get(key);
  if (!entry) {
    const controller = new AbortController();
    entry = { controller, waiters: 0, done: false, promise: null };
    flights.set(key, entry);
    const current = entry;
    entry.promise = (async () => {
      try {
        return await start(controller.signal);
      } finally {
        current.done = true;
        if (flights.get(key) === current) flights.delete(key);
      }
    })();
    entry.promise.catch(() => {});
  }
  entry.waiters++;
  let settled = false;
  let rejectWaiter;
  const release = (abortReason) => {
    if (settled) return;
    settled = true;
    if (signal) signal.removeEventListener("abort", onAbort);
    entry.waiters--;
    if (entry.waiters === 0 && abortReason !== undefined && !entry.done) {
      if (flights.get(key) === entry) flights.delete(key);
      entry.controller.abort(abortReason);
    }
  };
  const onAbort = () => {
    const reason = signal.reason;
    release(reason);
    rejectWaiter(reason);
  };
  return new Promise((resolve, reject) => {
    rejectWaiter = reject;
    if (signal) signal.addEventListener("abort", onAbort, { once: true });
    entry.promise.then(
      (value) => {
        if (settled) return;
        release();
        resolve(value);
      },
      (error) => {
        if (settled) return;
        release();
        reject(error);
      },
    );
  });
}

// The safe headers of part content the engine answered.
function partContentHead(upstreamRes) {
  const rawType = (upstreamRes.headers.get("content-type") || "").trim();
  const mediaType = rawType.split(";", 1)[0].trim().toLowerCase();
  const contentType = /^[a-z0-9!#$&^_.+-]+\/[a-z0-9!#$&^_.+-]+$/.test(mediaType)
    ? mediaType
    : "application/octet-stream";
  const head = {
    "Content-Type": contentType,
    "Content-Disposition": SAFE_INLINE_IMAGES.has(contentType) || SAFE_INLINE_AUDIO.has(contentType)
      ? "inline"
      : "attachment",
    "Cache-Control": PART_CONTENT_CACHE_CONTROL,
    "X-Content-Type-Options": "nosniff",
    "Content-Security-Policy": CONTENT_CSP,
  };
  const etag = upstreamRes.headers.get("etag");
  if (etag) head.ETag = `W/${etag.replace(/^W\//, "")}`;
  const rawLength = upstreamRes.headers.get("content-length");
  const length = rawLength && /^\d+$/.test(rawLength) && !upstreamRes.headers.get("content-encoding")
    ? rawLength
    : undefined;
  if (length) head["Content-Length"] = length;
  if (/^bytes$/i.test((upstreamRes.headers.get("accept-ranges") || "").trim()))
    head["Accept-Ranges"] = "bytes";
  return { head, contentType, etag, length };
}

// One engine read of an image preview, shared by the requests waiting on it.
// It settles to `{ entry }` (bytes the engine has just confirmed, cached when
// within the caps) or `{ response }`: an engine answer that is not a cacheable
// image (its body, if any, streams to the first request that claims it; any
// other request reads the engine again on its own).
async function readPreview(cacheKey, upstreamPath, corpusId, signal) {
  const cached = cachedPreview(cacheKey);
  const upstreamRes = await upstreamStream(upstreamPath, { ifNoneMatch: cached?.upstreamTag, signal });
  if (upstreamRes.status === 304 && cached) {
    await upstreamRes.body?.cancel();
    if (previews.get(cacheKey) === cached) {
      previews.delete(cacheKey);
      previews.set(cacheKey, cached);
    }
    return { entry: cached };
  }
  if (upstreamRes.status !== 200 || !upstreamRes.body) {
    await upstreamRes.body?.cancel();
    if (upstreamRes.status === 404 || upstreamRes.status === 403) evictPreview(cacheKey);
    return { response: { status: upstreamRes.status, headers: upstreamRes.headers, body: null } };
  }
  const { head, contentType, etag, length } = partContentHead(upstreamRes);
  const passthrough = (body) => {
    const result = { response: { status: 200, headers: upstreamRes.headers, body }, claimable: true };
    // Nobody left to stream it: give the engine's connection back.
    setImmediate(() => {
      if (result.claimable) body.cancel().catch(() => {});
    });
    return result;
  };
  if (!etag || !SAFE_INLINE_IMAGES.has(contentType) || (length && Number(length) > MAX_PREVIEW_BYTES))
    return passthrough(upstreamRes.body);
  const reader = upstreamRes.body.getReader();
  const chunks = [];
  let size = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    chunks.push(value);
    size += value.byteLength;
    if (size > MAX_PREVIEW_BYTES) {
      // Larger than its length said, or than the cap: stream it as read.
      return passthrough(new ReadableStream({
        start(controller) {
          for (const chunk of chunks) controller.enqueue(chunk);
        },
        async pull(controller) {
          const next = await reader.read();
          if (next.done) controller.close();
          else controller.enqueue(next.value);
        },
        cancel(reason) {
          return reader.cancel(reason);
        },
      }));
    }
  }
  const bytes = Buffer.concat(chunks, size);
  const entry = {
    head: { ...head, "Content-Length": String(bytes.length) },
    bytes,
    upstreamTag: etag,
    corpusId,
    until: Date.now() + PREVIEW_TTL_MS,
  };
  if (!signal.aborted) rememberPreview(cacheKey, entry);
  return { entry };
}

// One engine read of a thumbnail, shared by the requests waiting on it. It
// settles to `{ entry }` (bytes the engine has just confirmed, kept in the
// thumbnail cache) or `{ response }`: an engine answer that is not a cacheable
// image (its body, if any, streams to the first request that claims it; any
// other request reads the engine again on its own). The caller's own
// If-None-Match is answered from the shared entry, so it never narrows the
// shared read of the other waiters.
async function readThumbnail(cacheKey, upstreamPath, corpusId, signal) {
  const cached = thumbnails.get(cacheKey);
  const upstreamRes = await upstreamStream(upstreamPath, {
    ifNoneMatch: cached?.upstreamTag,
    signal,
  });
  if (upstreamRes.status === 304) {
    await upstreamRes.body?.cancel();
    if (cached) {
      if (thumbnails.get(cacheKey) === cached) {
        thumbnails.delete(cacheKey);
        thumbnails.set(cacheKey, cached);
      }
      return { entry: cached };
    }
    return { notModified: true, etag: upstreamRes.headers.get("etag") };
  }
  if (upstreamRes.status !== 200) {
    await upstreamRes.body?.cancel();
    if (upstreamRes.status === 404 || upstreamRes.status === 403) {
      if (cached && thumbnails.get(cacheKey) === cached) evictThumbnail(cacheKey);
    }
    return { status: upstreamRes.status };
  }
  if (!upstreamRes.body)
    return { response: { status: 200, headers: upstreamRes.headers, body: null }, claimable: true };
  const { head, contentType, etag, length } = partContentHead(upstreamRes);
  const passthrough = (body) => {
    const result = { response: { status: 200, headers: upstreamRes.headers, body }, claimable: true };
    // Nobody left to stream it: give the engine's connection back.
    setImmediate(() => {
      if (result.claimable) body.cancel().catch(() => {});
    });
    return result;
  };
  if (!etag || !SAFE_INLINE_IMAGES.has(contentType) || (length && Number(length) > MAX_THUMBNAIL_BYTES))
    return passthrough(upstreamRes.body);
  const reader = upstreamRes.body.getReader();
  const chunks = [];
  let size = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    chunks.push(value);
    size += value.byteLength;
    if (size > MAX_THUMBNAIL_BYTES) {
      // Larger than its length said, or than the cap: stream it as read.
      return passthrough(new ReadableStream({
        start(controller) {
          for (const chunk of chunks) controller.enqueue(chunk);
        },
        async pull(controller) {
          const next = await reader.read();
          if (next.done) controller.close();
          else controller.enqueue(next.value);
        },
        cancel(reason) {
          return reader.cancel(reason);
        },
      }));
    }
  }
  const bytes = Buffer.concat(chunks, size);
  const entry = {
    head: { ...head, "Content-Length": String(bytes.length) },
    bytes,
    upstreamTag: etag,
    corpusId,
  };
  if (!signal.aborted) rememberThumbnail(cacheKey, entry.head, entry.bytes, etag, corpusId);
  return { entry };
}
const MAX_IMAGE_UPLOAD_BYTES = 10 * 1024 * 1024;
const UPLOAD_IMAGE_TYPES = new Set([
  "image/jpeg",
  "image/png",
  "image/webp",
]);
const UPLOAD_IMAGE_EXT = {
  "image/jpeg": "jpg",
  "image/png": "png",
  "image/webp": "webp",
};
// Audio the audio-transcribe normalizer reads, sniffed from its first bytes.
// The body is read whole within the server's 70 s request timeout: 25 MB
// needs about 3 Mbit/s, and covers some 25 minutes of a 128 kbit/s MP3.
const MAX_AUDIO_UPLOAD_BYTES = 25 * 1024 * 1024;
// ISO base media brands of audio-only files; HEIC, AVIF and QuickTime are not.
const AUDIO_MP4_BRANDS = new Set(["M4A ", "M4B ", "mp41", "mp42", "isom", "iso2", "iso4", "iso5", "iso6", "dash", "f4a ", "3gp4", "3gp5", "3gp6"]);
// How long a streamed original may send nothing before its connection is released.
const ORIGINAL_IDLE_MS = 60_000;
const UPLOAD_AUDIO_EXT = {
  "audio/mpeg": "mp3",
  "audio/wav": "wav",
  "audio/mp4": "m4a",
  "audio/ogg": "ogg",
  "audio/flac": "flac",
  "audio/webm": "webm",
};
function audioType(bytes) {
  if (!bytes || bytes.length < 12) return "";
  const ascii = (from, to) => bytes.subarray(from, to).toString("latin1");
  if (ascii(0, 4) === "RIFF" && ascii(8, 12) === "WAVE") return "audio/wav";
  if (ascii(0, 4) === "OggS") return "audio/ogg";
  if (ascii(0, 4) === "fLaC") return "audio/flac";
  // EBML whose DocType is webm (Matroska in general is not offered inline).
  if (bytes[0] === 0x1a && bytes[1] === 0x45 && bytes[2] === 0xdf && bytes[3] === 0xa3)
    return ascii(4, 64).includes("\x42\x82\x84webm") ? "audio/webm" : "";
  if (ascii(4, 8) === "ftyp") return AUDIO_MP4_BRANDS.has(ascii(8, 12)) ? "audio/mp4" : "";
  if (ascii(0, 3) === "ID3") return "audio/mpeg";
  // An MPEG layer III frame: 11 sync bits, a known version, a valid bitrate and sample rate.
  if (bytes[0] === 0xff && (bytes[1] & 0xe0) === 0xe0 && (bytes[1] & 0x18) !== 0x08 && (bytes[1] & 0x06) === 0x02 &&
      bytes[2] >> 4 !== 0x0f && bytes[2] >> 4 !== 0 && ((bytes[2] >> 2) & 0x03) !== 0x03)
    return "audio/mpeg";
  return "";
}
// What each upload route accepts and how it names what it ingests.
const UPLOAD_KINDS = {
  image: {
    types: UPLOAD_IMAGE_TYPES,
    ext: UPLOAD_IMAGE_EXT,
    maxBytes: MAX_IMAGE_UPLOAD_BYTES,
    detect: imageType,
    modes: new Set(["ingest", "query"]),
    prefix: "img",
    idempotency: "upload-image",
    deadlineMs: 12000,
    transferMs: 8000,
    unsupported: "Format d’image non pris en charge (JPEG, PNG ou WebP attendu).",
    tooLarge: "L’image dépasse la taille maximale de 10 Mo.",
    empty: "Fichier image vide.",
    mismatch: "Le contenu du fichier ne correspond pas au format d’image déclaré.",
    slow: "La vérification de l’image a pris trop de temps. Réessayez.",
    transferFailed: "Le transfert de l’image a échoué.",
    rejected: "L’image a été refusée lors de la vérification.",
  },
  audio: {
    types: new Set(Object.keys(UPLOAD_AUDIO_EXT)),
    ext: UPLOAD_AUDIO_EXT,
    maxBytes: MAX_AUDIO_UPLOAD_BYTES,
    detect: audioType,
    modes: new Set(["ingest"]),
    prefix: "audio",
    idempotency: "upload-audio",
    deadlineMs: 60000,
    transferMs: 45000,
    unsupported: "Format audio non pris en charge (MP3, WAV, M4A, OGG, FLAC ou WebM attendu).",
    tooLarge: "Le fichier audio dépasse la taille maximale de 25 Mo.",
    empty: "Fichier audio vide.",
    mismatch: "Le contenu du fichier ne correspond pas au format audio déclaré.",
    slow: "La vérification du fichier audio a pris trop de temps. Réessayez.",
    transferFailed: "Le transfert du fichier audio a échoué.",
    rejected: "Le fichier audio a été refusé lors de la vérification.",
  },
};
const UPLOAD_POLL_MAX = 25;
const UPLOAD_POLL_DEADLINE_MS = 8500;
function sanitizeFilename(raw) {
  if (typeof raw !== "string") return "";
  const base = raw.trim().split(/[/\\]+/).pop() || "";
  const cleaned = base
    .normalize("NFD")
    .replace(/\p{M}/gu, "")
    .replace(/[\x00-\x1f\x7f?#%]/g, "")
    .replace(/\s+/g, "-")
    .replace(/[^A-Za-z0-9._-]/g, "-")
    .replace(/-+/g, "-")
    .replace(/^\.+/, "")
    .replace(/^-+|-+$/g, "");
  if (!cleaned || cleaned === "." || cleaned === "..") return "";
  if (cleaned.length <= 120) return cleaned;
  const dot = cleaned.lastIndexOf(".");
  if (dot > 0 && cleaned.length - dot <= 8) {
    const ext = cleaned.slice(dot);
    return cleaned.slice(0, 120 - ext.length).replace(/-+$/, "") + ext;
  }
  return cleaned.slice(0, 120);
}
async function uploadBlob(spec, req, url, demoCorpus, signal) {
  const rawMode = url.searchParams.get("mode");
  const mode = rawMode === null || rawMode === "" ? "ingest" : rawMode;
  if (!spec.modes.has(mode))
    throw fail(400, "Mode d’envoi invalide.");

  const rawKey = url.searchParams.get("idempotency_key");
  let uploadKey = "";
  if (rawKey !== null && rawKey !== "") {
    if (!/^[A-Za-z0-9:._-]{8,128}$/.test(rawKey))
      throw fail(400, "Clé d’idempotence invalide.");
    uploadKey = rawKey;
  }

  const rawCorpus = url.searchParams.get("corpus_id");
  const targetCorpus =
    rawCorpus === null || rawCorpus === "" ? demoCorpus : rawCorpus;
  if (mode === "ingest") {
    if (targetCorpus !== demoCorpus) throw fail(403, "Corpus non autorisé.");
  } else {
    const allowed = await readable();
    if (!allowed.includes(targetCorpus))
      throw fail(403, "Corpus non autorisé.");
  }

  const declaredType = (req.headers["content-type"] || "")
    .split(";", 1)[0]
    .trim()
    .toLowerCase();
  if (!spec.types.has(declaredType))
    throw fail(415, spec.unsupported);

  const declaredLength = req.headers["content-length"];
  if (declaredLength !== undefined) {
    const parsedLength = Number(declaredLength);
    if (Number.isFinite(parsedLength) && parsedLength > spec.maxBytes)
      throw fail(413, spec.tooLarge);
  }

  const chunks = [];
  let size = 0;
  // Keep the socket writable if the streamed upload exceeds the cap.
  for await (const chunk of req.iterator({ destroyOnReturn: false })) {
    size += chunk.length;
    if (size > spec.maxBytes)
      throw fail(413, spec.tooLarge);
    chunks.push(chunk);
  }
  const bytes = Buffer.concat(chunks, size);
  if (!bytes.length) throw fail(400, spec.empty);

  const detected = spec.detect(bytes);
  if (!detected || !spec.types.has(detected) || detected !== declaredType)
    throw fail(415, spec.mismatch);

  const sha256 = createHash("sha256").update(bytes).digest("hex");
  const deadline = Date.now() + spec.deadlineMs;
  const remainingMs = (cap = 8000) => {
    const left = deadline - Date.now();
    if (left <= 0) throw fail(503, spec.slow);
    return Math.min(cap, left);
  };

  // 1. Create an upload session in Quivr core.
  const created = await upstream(
    "/v0/uploads",
    "POST",
    {
      size_bytes: bytes.length,
      sha256,
      media_type: detected,
    },
    remainingMs(8000),
    signal,
  );
  if (created.status < 200 || created.status >= 300) return created;
  let session = created.data;
  if (!session || typeof session !== "object" || typeof session.upload_id !== "string" || !session.upload_id)
    throw fail(502, "Réponse du moteur invalide.");
  const uploadId = session.upload_id;

  // 2. Upload binary bytes and confirm when the core awaits transfer.
  if (session.state === "awaiting_upload") {
    if (session.upload_method && session.upload_method !== "PUT")
      throw fail(502, "Réponse du moteur invalide.");
    let uploadUrl;
    try {
      uploadUrl = new URL(session.upload_url);
    } catch {
      throw fail(502, "Réponse du moteur invalide.");
    }
    if (uploadUrl.protocol !== "http:" && uploadUrl.protocol !== "https:")
      throw fail(502, "Réponse du moteur invalide.");

    const putHeaders = {};
    if (session.upload_headers && typeof session.upload_headers === "object") {
      for (const [k, v] of Object.entries(session.upload_headers)) {
        if (!k || typeof v !== "string") continue;
        if (k.toLowerCase() === "host") continue;
        putHeaders[k] = v;
      }
    }

    let putRes;
    try {
      putRes = await fetch(uploadUrl.href, {
        method: "PUT",
        headers: putHeaders,
        body: bytes,
        redirect: "error",
        signal: signal
          ? AbortSignal.any([signal, AbortSignal.timeout(remainingMs(spec.transferMs))])
          : AbortSignal.timeout(remainingMs(spec.transferMs)),
      });
    } catch (error) {
      if (signal?.aborted) throw error;
      if (error?.status) throw error;
      throw fail(502, spec.transferFailed);
    }
    await putRes.body?.cancel();
    if (!putRes.ok) {
      if (putRes.status === 429 || putRes.status === 503)
        throw fail(503, "Le stockage est momentanément indisponible. Réessayez.");
      throw fail(502, spec.transferFailed);
    }

    // 3. Trigger checksum/size verification.
    const confirmed = await upstream(
      `/v0/uploads/${encodeURIComponent(uploadId)}/confirm`,
      "POST",
      undefined,
      remainingMs(8000),
      signal,
    );
    if (confirmed.status < 200 || confirmed.status >= 300) return confirmed;
    session = confirmed.data;
    if (!session || typeof session !== "object")
      throw fail(502, "Réponse du moteur invalide.");
  }

  // 4. Poll until the upload reaches verified state with a blob_id.
  // A transient verification failure returns `awaiting_upload`: retry /confirm
  // so verification restarts instead of polling GET forever.
  const pollStart = Date.now();
  let attempt = 0;
  while (session.state !== "verified") {
    if (session.state === "rejected")
      throw fail(422, session.error?.message || spec.rejected);
    if (session.state === "expired")
      throw fail(503, "La session d’envoi a expiré. Réessayez.");
    const remaining = Math.min(
      UPLOAD_POLL_DEADLINE_MS - (Date.now() - pollStart),
      deadline - Date.now(),
    );
    if (attempt >= UPLOAD_POLL_MAX || remaining <= 0)
      throw fail(503, spec.slow);
    const waitMs = Math.min(50 * Math.pow(1.5, attempt), 500, remaining);
    await delay(Math.max(10, Math.round(waitMs)), undefined, { signal });
    attempt++;
    const next =
      session.state === "awaiting_upload"
        ? await upstream(
            `/v0/uploads/${encodeURIComponent(uploadId)}/confirm`,
            "POST",
            undefined,
            remainingMs(4000),
            signal,
          )
        : await upstream(
            `/v0/uploads/${encodeURIComponent(uploadId)}`,
            "GET",
            undefined,
            remainingMs(4000),
            signal,
          );
    if (next.status < 200 || next.status >= 300) return next;
    session = next.data;
    if (!session || typeof session !== "object")
      throw fail(502, "Réponse du moteur invalide.");
  }

  const blobId = session.blob_id;
  if (typeof blobId !== "string" || !blobId)
    throw fail(502, "Réponse du moteur invalide.");

  if (mode === "query") {
    return {
      status: 200,
      data: {
        blob_id: blobId,
        media_type: detected,
        size_bytes: bytes.length,
        sha256,
      },
    };
  }

  const nonce = uploadKey || randomUUID();
  const suffix = sanitizeFilename(url.searchParams.get("filename") || "");
  const recordKey = suffix
    ? `${spec.prefix}/${nonce}/${suffix}`
    : `${spec.prefix}/${nonce}.${spec.ext[detected]}`;
  const ingest = await written(
    await upstream(
      "/v0/records",
      "POST",
      {
        idempotency_key: `${spec.idempotency}:${nonce}`,
        source: {
          corpus_id: targetCorpus,
          namespace: "web-demo",
          record_key: recordKey,
        },
        content: {
          kind: "blob",
          blob_id: blobId,
          media_type: detected,
        },
      },
      remainingMs(8000),
      signal,
    ),
  );
  if (ingest.status < 200 || ingest.status >= 300) return ingest;
  return {
    status: 202,
    data: {
      blob_id: blobId,
      receipt: ingest.data,
      record_id: ingest.data?.record_id ?? null,
    },
  };
}
function decodeSegment(raw) {
  let decoded;
  try {
    decoded = decodeURIComponent(raw);
  } catch {
    throw fail(400, "Identifiant invalide.");
  }
  if (
    !decoded ||
    decoded === "." ||
    decoded === ".." ||
    decoded.includes("/") ||
    decoded.includes("\\") ||
    /[\x00-\x1f\x7f]/.test(decoded)
  )
    throw fail(400, "Identifiant invalide.");
  return decoded;
}
// Node's built-in fetch does not expose its Agent in Node 22. Reuse the
// standard HTTP(S) agents for bounded JSON and part reads. Change streams
// keep their separate transport, so they do not hold these slots open.
const agentOptions = {
  keepAlive: true,
  keepAliveMsecs: 60_000,
  timeout: 60_000,
  maxSockets: 64,
};
const httpAgent = new http.Agent(agentOptions);
const httpsAgent = new https.Agent(agentOptions);
const decompressors = new Map([
  ["br", zlib.createBrotliDecompress],
  ["deflate", zlib.createInflate],
  ["gzip", zlib.createGunzip],
  ["x-gzip", zlib.createGunzip],
]);

function coreRequest(url, { method, headers, body, signal, web = true }) {
  const target = new URL(url);
  const transport = target.protocol === "https:" ? https : http;
  return new Promise((resolve, reject) => {
    const request = transport.request(target, {
      method,
      headers: { "Accept-Encoding": "identity", ...headers },
      signal,
      agent: transport === https ? httpsAgent : httpAgent,
    }, (response) => {
      const status = response.statusCode;
      if (status === 401) {
        searchProfiles = undefined;
        logoOwners.clear();
        logoOwnershipRevision++;
      }
      if (status >= 300 && status < 400 && status !== 304) {
        response.destroy();
        reject(new Error("Unexpected upstream redirect"));
        return;
      }
      const rawEncoding = status === 204 || status === 304 ? "" : response.headers["content-encoding"];
      const codings = rawEncoding
        ? (Array.isArray(rawEncoding) ? rawEncoding.join(",") : rawEncoding)
            .split(",")
            .map((coding) => coding.trim().toLowerCase())
            .filter((coding) => coding && coding !== "identity")
            .reverse()
        : [];
      if (codings.some((coding) => !decompressors.has(coding))) {
        response.destroy();
        reject(new Error("Unsupported upstream content encoding"));
        return;
      }
      let body = response;
      if (codings.length) {
        const decoders = codings.map((coding) => decompressors.get(coding)());
        body = decoders.at(-1);
        void pipeline(response, ...decoders).catch(() => {});
      }
      if (!web) {
        resolve({ status, headers: response.headers, body });
        return;
      }
      resolve({ status, headers: new Headers(response.headers), body: Readable.toWeb(body) });
    });
    request.on("error", (error) => reject(signal?.aborted ? signal.reason : error));
    request.end(body);
  });
}

async function upstreamStream(path, { ifNoneMatch, range, signal, streaming = false } = {}) {
  const headers = {
    Authorization: `Bearer ${key}`,
    ...(ifNoneMatch ? { "If-None-Match": ifNoneMatch } : {}),
    ...(range ? { Range: range } : {}),
  };
  if (!streaming) {
    const timeout = AbortSignal.timeout(30000);
    return coreRequest(core + path, { headers, signal: signal ? AbortSignal.any([signal, timeout]) : timeout });
  }
  // An original streams as long as the player reads it, at its pace: only
  // the answer's head is bounded; the reader leaving ends the body.
  const waiting = new AbortController();
  const timer = setTimeout(() => waiting.abort(new DOMException("The upstream did not answer in time.", "TimeoutError")), 30000);
  try {
    return await coreRequest(core + path, { headers, signal: signal ? AbortSignal.any([signal, waiting.signal]) : waiting.signal });
  } finally {
    clearTimeout(timer);
  }
}
function authenticated(req) {
  if (!password) return true;
  const cookie =
    req.headers.cookie
      ?.split("; ")
      .find((value) => value.startsWith("quivr_demo="))
      ?.slice(11) || "";
  const [expires, signature = ""] = cookie.split(".");
  return (
    Number(expires) > Date.now() &&
    Number(expires) < Date.now() + 86401000 &&
    equal(signature, sign(expires))
  );
}
// Answers are compressed when the browser accepts it: brotli, else gzip.
const brotli = promisify(zlib.brotliCompress);
const gzip = promisify(zlib.gzip);
const COMPRESS_MIN = 1024;
const ACCEPT_BR = /(?:^|,)\s*br\s*(?:,|$)/i;
const ACCEPT_GZIP = /(?:^|,)\s*gzip\s*(?:,|$)/i;
const ACCEPT_PARAM_SEP = /\s*;\s*/;
const Q_ZERO = /^q=0(\.0*)?$/;
function encoding(req) {
  const raw = req.headers["accept-encoding"];
  if (!raw) return "";
  if (!raw.includes(";")) {
    if (ACCEPT_BR.test(raw)) return "br";
    if (ACCEPT_GZIP.test(raw)) return "gzip";
    return "";
  }
  // Codings the client accepts, "br;q=0" (refused) left out.
  let hasGzip = false;
  for (const part of raw.split(",")) {
    const [name, q] = part.trim().split(ACCEPT_PARAM_SEP);
    if (q && Q_ZERO.test(q)) continue;
    const coding = name.toLowerCase();
    if (coding === "br") return "br";
    if (coding === "gzip") hasGzip = true;
  }
  return hasGzip ? "gzip" : "";
}
async function compress(body, coding) {
  if (coding === "br")
    return brotli(body, {
      params: {
        [zlib.constants.BROTLI_PARAM_QUALITY]: 2,
        [zlib.constants.BROTLI_PARAM_SIZE_HINT]: body.length,
      },
    });
  return gzip(body);
}
const MAX_COMPRESSED_JSON_ENTRIES = 64;
const MAX_COMPRESSED_JSON_BYTES = 4 << 20;
const compressedJson = new Map();
let compressedJsonBytes = 0;
function getCompressedJson(key) {
  const hit = compressedJson.get(key);
  if (!hit) return undefined;
  compressedJson.delete(key);
  compressedJson.set(key, hit);
  return hit;
}
function rememberCompressedJson(key, bytes) {
  if (bytes.length > MAX_COMPRESSED_JSON_BYTES) return;
  const prev = compressedJson.get(key);
  if (prev) {
    compressedJsonBytes -= prev.length;
    compressedJson.delete(key);
  }
  compressedJson.set(key, bytes);
  compressedJsonBytes += bytes.length;
  while (
    compressedJson.size > MAX_COMPRESSED_JSON_ENTRIES ||
    compressedJsonBytes > MAX_COMPRESSED_JSON_BYTES
  ) {
    const oldest = compressedJson.keys().next().value;
    compressedJsonBytes -= compressedJson.get(oldest).length;
    compressedJson.delete(oldest);
  }
}
const tag = (body) =>
  `"${createHash("sha256").update(body).digest("base64url").slice(0, 27)}"`;
const fresh = (req, etag) =>
  (req.headers["if-none-match"] || "")
    .split(",")
    .some((value) => value.trim().replace(/^W\//, "") === etag.replace(/^W\//, ""));
// A JSON answer. A successful read carries an ETag and is revalidated on each
// use, so a browser reading the same snapshot or list again gets a 304; a
// caller may opt a dynamic answer out of that hashing.
async function send(res, status, data, headers = {}, options = {}) {
  const req = res.req;
  const body = Buffer.from(JSON.stringify(data));
  const head = {
    "Content-Type": "application/json; charset=utf-8",
    "Cache-Control": "no-store",
    ...headers,
  };
  if (status === 413) head.Connection ??= "close";
  const spent = coreTime.getStore();
  // The engine's phases, when it sent any, then the facade's own core time.
  if (spent && (spent.calls || options.reportCoreTiming))
    head["Server-Timing"] = [
      headers["Server-Timing"],
      `core;dur=${spent.ms.toFixed(1)};desc="${spent.calls} call${spent.calls === 1 ? "" : "s"}"`,
    ]
      .filter(Boolean)
      .join(", ");
  head.Vary ??= "Accept-Encoding";
  let encoded;
  if (status === 200 && req.method === "GET") {
    // The same JSON can be sent as identity, gzip or Brotli. A dynamic
    // search answer has no stable validator to earn the SHA-256.
    const validated = options.etag !== false;
    if (validated) head.ETag = `W/${tag(body)}`;
    head["Cache-Control"] = headers["Cache-Control"] ?? "private, no-cache";
    if (validated && fresh(req, head.ETag)) {
      res.writeHead(304, head);
      res.end();
      return;
    }
    if (body.length >= COMPRESS_MIN) {
      const coding = encoding(req);
      if (coding) {
        let compressed;
        if (validated) {
          const cacheKey = `${head.ETag}:${coding}`;
          compressed = getCompressedJson(cacheKey);
          if (!compressed) {
            compressed = await compress(body, coding);
            rememberCompressedJson(cacheKey, compressed);
          }
        } else {
          compressed = await compress(body, coding);
        }
        head["Content-Encoding"] = coding;
        head["Content-Length"] = compressed.length;
        res.writeHead(status, head);
        res.end(compressed);
        return;
      }
      encoded = null;
    }
  }
  await reply(res, status, head, body, encoded);
}
// `encoded`: the body's compressed forms, or null for one sent as is.
async function reply(res, status, head, body, encoded) {
  const coding =
    body.length >= COMPRESS_MIN && encoded !== null ? encoding(res.req) : "";
  head.Vary ??= "Accept-Encoding";
  if (coding) {
    body = encoded?.[coding] || (await compress(body, coding));
    head["Content-Encoding"] = coding;
  }
  head["Content-Length"] = body.length;
  res.writeHead(status, head);
  res.end(res.req.method === "HEAD" ? undefined : body);
}
// Built files, read once: the bundle does not change while the server runs
// (a new build means a new deploy). Their compressed forms come from the build
// (vite.config.ts writes file.br and file.gz); a bundle built without them is
// compressed here instead.
const files = new Map();
const BUILT_FORM = /\.(br|gz)$/;
const builtForm = (file, compressed) =>
  readFile(file).catch((error) => {
    if (error.code === "ENOENT") return compressed();
    throw error;
  });
async function builtFile(file) {
  if (files.has(file)) return files.get(file);
  const loading = readFile(file).then(async (raw) => {
    // Images and fonts are compressed already: they go as they are.
    const packed = /\.(png|woff2)$/.test(file);
    return {
      raw,
      etag: tag(raw),
      encoded: packed
        ? null
        : raw.length < COMPRESS_MIN
          ? {}
          : {
              br: await builtForm(file + ".br", () =>
                brotli(raw, {
                  params: { [zlib.constants.BROTLI_PARAM_QUALITY]: 11 },
                }),
              ),
              gzip: await builtForm(file + ".gz", () => gzip(raw, { level: 9 })),
            },
    };
  });
  files.set(file, loading);
  // A missing file is not kept: it answers 404 each time it is asked.
  loading.catch(() => files.delete(file));
  return loading;
}
// Compressed as the server starts, off the request path: a request in the
// first second waits for the same work, never redoes it. Listening does not
// wait, so a restart answers its health check at once.
readdir(resolve(root, "assets"))
  .then((names) => [
    resolve(root, "index.html"),
    ...names
      .filter((name) => !BUILT_FORM.test(name))
      .map((name) => resolve(root, "assets", name)),
  ])
  .catch(() => [])
  .then((paths) => paths.forEach((path) => builtFile(path).catch(() => {})));
// Short-TTL bounded cache of verified record_id -> corpus_id mappings used by
// immutable version/part-content authorization. Every hit is still checked
// against readable() and dropped corpora are evicted immediately on onDropped.
const RECORD_AUTH_TTL_MS = 60_000;
const MAX_RECORD_AUTH = 20_000;
const recordCorpora = new Map();
const recordAuthInFlight = new Map();

function rememberRecordCorpus(recordId, corpusId) {
  if (
    typeof recordId !== "string" ||
    !recordId ||
    typeof corpusId !== "string" ||
    !corpusId
  )
    return;
  recordCorpora.delete(recordId);
  recordCorpora.set(recordId, {
    corpusId,
    until: Date.now() + RECORD_AUTH_TTL_MS,
  });
  if (recordCorpora.size > MAX_RECORD_AUTH) {
    recordCorpora.delete(recordCorpora.keys().next().value);
  }
}

function seedRecordCorpora(items, signal) {
  if (!Array.isArray(items) || !items.length) return;
  // The corpora already resolved for this request; a revalidation may run in
  // the background, but seeding must not wait on it.
  const allowed = new Set(corpora.readableCached());
  signal?.throwIfAborted();
  for (const item of items) {
    const source = item?.source;
    const corpusId = source?.corpus_id ?? item?.corpus_id;
    if (item?.record_id && allowed.has(corpusId)) {
      rememberRecordCorpus(item.record_id, corpusId);
    }
  }
}

function fetchRecordCorpus(id, signal) {
  return joinFlight(recordAuthInFlight, id, (shared) => upstream(
    `/v0/records/${encodeURIComponent(id)}`,
    "GET",
    undefined,
    8000,
    shared,
  ), signal);
}

async function authorizeRecordCorpus(id, signal) {
  const allowed = await readable();
  signal?.throwIfAborted();
  const cached = recordCorpora.get(id);
  if (cached) {
    if (Date.now() < cached.until) {
      if (allowed.includes(cached.corpusId)) {
        recordCorpora.delete(id);
        recordCorpora.set(id, cached);
        return { status: 200, corpusId: cached.corpusId, scope: recordReads.signal([cached.corpusId]) };
      }
      // Cached corpus is no longer in readable(): evict and fail closed.
      recordCorpora.delete(id);
      throw fail(404, "Document introuvable.");
    }
    recordCorpora.delete(id);
  }
  const record = await fetchRecordCorpus(id, signal);
  if (record.status >= 500) return record;
  const corpusId = record.data?.source?.corpus_id;
  if (record.status !== 200 || record.data?.withdrawn || !corpusId || !(await readable()).includes(corpusId)) {
    recordReads.dropRecord(id);
    recordCorpora.delete(id);
    throw fail(404, "Document introuvable.");
  }
  signal?.throwIfAborted();
  rememberRecordCorpus(id, corpusId);
  return { ...record, corpusId, scope: recordReads.signal([corpusId]) };
}

async function authorizeRecord(id, signal) {
  const record = await upstream(
    `/v0/records/${encodeURIComponent(id)}`,
    "GET",
    undefined,
    8000,
    signal,
  );
  if (record.status >= 500) return record;
  const corpusId = record.data?.source?.corpus_id;
  if (record.status !== 200 || record.data?.withdrawn || !corpusId || !(await readable()).includes(corpusId)) {
    recordReads.dropRecord(id);
    recordCorpora.delete(id);
    throw fail(404, "Document introuvable.");
  }
  rememberRecordCorpus(id, corpusId);
  return record;
}
// The kinds of connector the sources page offers change only when an admin
// changes the engine's plugins or a connector mutation runs. A short
// stale-while-revalidate cache keeps repeated UI loads off the core, serving
// the last list while one revalidation runs in the background; a mutation
// drops it so the next load reads the engine.
const CONNECTOR_KINDS_FRESH_MS =
  Number(process.env.DEMO_CONNECTOR_KINDS_MS) || 60_000;
const CONNECTOR_KINDS_STALE_MS = CONNECTOR_KINDS_FRESH_MS * 5;
let connectorKinds;
function invalidateConnectorKinds() {
  connectorKinds = undefined;
}
function connectorKindsSWR(path) {
  const entry = (connectorKinds ??= {});
  const age = Date.now() - entry.readAt;
  if (age < CONNECTOR_KINDS_FRESH_MS) return entry.response;
  entry.pending ??= upstream(path).then((response) => {
    // Server-Timing describes the current request, not the cached core read.
    if (response.status === 200) {
      entry.response = { status: 200, data: response.data };
      entry.readAt = Date.now();
    }
    return response;
  }).finally(() => {
    entry.pending = undefined;
  });
  if (age < CONNECTOR_KINDS_STALE_MS && entry.response) {
    void entry.pending.catch(() => {});
    return entry.response;
  }
  return entry.pending;
}
// Connector routes are fenced to the demo corpus: an instance of any other
// corpus is reported missing before a read or a mutation is relayed. Secrets
// in request bodies are relayed once and never logged or kept.
async function connectorRoute(req, path, url, corpus) {
  if (path === "/v0/connector-kinds" && req.method === "GET")
    return connectorKindsSWR(path);
  if (path === "/v0/connectors" && req.method === "GET") {
    const query = new URLSearchParams({ corpus_id: corpus });
    for (const name of ["page_cursor", "limit"]) {
      const value = url.searchParams.get(name);
      if (value) query.set(name, value);
    }
    const revision = logoOwnershipRevision;
    const page = await upstream(`${path}?${query}`);
    if (page.status === 200 && Array.isArray(page.data.items)) {
      page.data.items = page.data.items.filter((item) => !removed.has(item.connector_id)).map(named);
      if (revision === logoOwnershipRevision && corpora.demo() === corpus) {
        for (const item of page.data.items) rememberLogoOwner(item, corpus);
      }
    }
    return page;
  }
  if (path === "/v0/connectors" && req.method === "POST") {
    const body = await jsonBody(req);
    if (body.corpus_id !== corpus) throw changed();
    if (body.source_namespace === "web-demo")
      throw fail(422, "Cet espace de noms est réservé aux textes ajoutés.");
    if (body.kind === "rss") await feeds.check(body.config?.url);
    return withName(await written(await mutateConnector(path, "POST", body)));
  }
  const match = path.match(
    /^\/v0\/connectors\/([\w-]+)(?:\/(disable|credential|schedule|runs))?$/,
  );
  const method = { disable: "POST", credential: "PUT", schedule: "PUT", runs: "POST" }[
    match?.[2]
  ];
  if (!match || req.method !== (method || "GET")) return undefined;
  const body = method ? await jsonBody(req) : undefined;
  const current = await ownConnector(match[1], corpus);
  if (current.status >= 500) return current;
  return withName(method ? await mutateConnector(path, method, body, match[1]) : current);
}
async function mutateConnector(path, method, body, id) {
  logoOwners.delete(id);
  logoOwnershipRevision++;
  invalidateConnectorKinds();
  try {
    const response = await upstream(path, method, body);
    if (method === "POST" && path === "/v0/connectors") logoOwners.delete(response.data?.connector_id);
    return response;
  } finally {
    logoOwners.delete(id);
    logoOwnershipRevision++;
  }
}
// A connector as the browser sees it: with the name given to its source.
const named = (connector) =>
  sourceNames[connector.source_namespace]
    ? { ...connector, display_name: sourceNames[connector.source_namespace] }
    : connector;
const withName = (response) =>
  response.status < 300 && response.data?.source_namespace
    ? { ...response, data: named(response.data) }
    : response;
// Renaming a source names its namespace, every instance included; an empty
// name, or the namespace itself, gives the source its own name back.
async function renameSource(req, corpus) {
  const body = await jsonBody(req);
  if (typeof body.connector_id !== "string" || typeof body.name !== "string")
    throw fail(400, "Requête invalide.");
  const name = body.name.replace(/\s+/g, " ").trim();
  if (name.length > 80) throw fail(422, "Le nom d’une source tient en 80 caractères.");
  const current = await ownConnector(body.connector_id, corpus);
  if (current.status >= 500) return current;
  const namespace = current.data.source_namespace;
  if (!name || name === namespace) delete sourceNames[namespace];
  else sourceNames[namespace] = name;
  await saveState();
  return {
    status: 200,
    data: { source_namespace: namespace, display_name: sourceNames[namespace] || null },
  };
}
// A connector of the demo corpus that was not removed, or a 404.
async function ownConnector(id, corpus) {
  const current = await upstream(`/v0/connectors/${encodeURIComponent(id)}`);
  if (current.status >= 500) return current;
  if (
    current.status !== 200 ||
    current.data.corpus_id !== corpus ||
    removed.has(current.data.connector_id)
  )
    throw fail(404, "Connecteur introuvable.");
  return current;
}
function rememberLogoOwner(connector, corpus) {
  const { connector_id: id, corpus_id: corpusId } = connector;
  const feedURL = connector.kind === "rss" && connector.config?.url;
  if (!id || corpusId !== corpus || removed.has(id) || typeof feedURL !== "string") return;
  logoOwners.delete(id);
  logoOwners.set(id, { corpusId, feedURL, until: Date.now() + LOGO_OWNER_TTL });
  if (logoOwners.size > MAX_LOGOS) logoOwners.delete(logoOwners.keys().next().value);
}
async function connectorFeedURL(id, corpus) {
  const cached = logoOwners.get(id);
  if (cached?.corpusId === corpus && Date.now() < cached.until && !removed.has(id))
    return cached.feedURL;
  const revision = logoOwnershipRevision;
  const current = await ownConnector(id, corpus);
  if (current.status >= 500) return;
  if (revision === logoOwnershipRevision && corpora.demo() === corpus)
    rememberLogoOwner(current.data, corpus);
  return current.data.kind === "rss" ? current.data.config?.url : undefined;
}
// Removing a source disables every instance of its Source Namespace (a
// resumed source has several) and hides them. The core keeps the Records.
async function removeSource(req, corpus) {
  const body = await jsonBody(req);
  if (typeof body.connector_id !== "string")
    throw fail(400, "Requête invalide.");
  const current = await ownConnector(body.connector_id, corpus);
  if (current.status >= 500) return current;
  const namespace = current.data.source_namespace;
  const siblings = [];
  let cursor = "";
  for (let page = 0; page < 50; page++) {
    const query = new URLSearchParams({ corpus_id: corpus });
    if (cursor) query.set("page_cursor", cursor);
    const list = await upstream(`/v0/connectors?${query}`);
    if (list.status !== 200) return list;
    siblings.push(
      ...list.data.items.filter((c) => c.source_namespace === namespace),
    );
    cursor = list.data.next_page_cursor;
    if (!cursor) break;
  }
  for (const c of siblings.filter((c) => c.enabled)) {
    const done = await mutateConnector(
      `/v0/connectors/${encodeURIComponent(c.connector_id)}/disable`,
      "POST",
      { idempotency_key: `demo-remove:${c.connector_id}` },
      c.connector_id,
    );
    if (done.status !== 200) return done;
  }
  for (const { connector_id: id } of [...siblings, current.data]) {
    removed.add(id);
    logoOwners.delete(id);
  }
  logoOwnershipRevision++;
  invalidateConnectorKinds();
  await saveState();
  return { status: 200, data: { removed: siblings.map((c) => c.connector_id) } };
}
// The research agent (agent/): bundled by `npm run build` into dist-server/agent.mjs,
// so the runtime image needs no node_modules. Loaded only when enabled; a missing
// bundle or a missing setting leaves the demo running with `agent_enabled: false`.
async function lookupRecords(items, signal) {
  const response = await upstream("/v0/records/lookup", "POST", { items }, 8000, signal);
  if (response.status !== 200 || !Array.isArray(response.data?.items)) throw new Error("lookup failed");
  return response.data.items;
}
async function loadAgent() {
  if (process.env.DEMO_AGENT_ENABLED !== "true") return null;
  try {
    const { createResearchAgent } = await import("./dist-server/agent.mjs");
    const route = createResearchAgent({
      env: process.env,
      lookup: lookupRecords,
      seed: (items) => seedRecordCorpora(items),
      // Counts and identifiers only: never questions, answers, reasoning or tool results.
      log: (entry) => console.log(JSON.stringify(entry)),
    });
    if (!route.enabled) console.warn(`Research agent disabled: ${route.config.reason}.`);
    return route;
  } catch (error) {
    console.warn(`Research agent unavailable (is dist-server/agent.mjs built? npm run build:agent): ${error.code || error.name}`);
    return null;
  }
}
const agent = await loadAgent();
const agentSession = () =>
  agent?.sessionFields() ?? { agent_enabled: false, agent_models: [], agent_default_model: "" };
let draining = false;
const server = http.createServer((req, res) =>
  coreTime.run({ calls: 0, ms: 0 }, () => handle(req, res)),
);
async function handle(req, res) {
  res.setHeader("X-Content-Type-Options", "nosniff");
  res.setHeader("Referrer-Policy", "same-origin");
  res.setHeader("Content-Security-Policy", pageCsp);
  try {
    const url = new URL(req.url, "http://localhost");
    const path = url.pathname;
    if (req.method !== "GET" && req.method !== "HEAD") {
      // Mutations must come from this origin. Browsers send Origin on every
      // non-GET fetch; Sec-Fetch-Site covers the rare client that omits it.
      // Only the login may come from a non-browser client (tests, scripts).
      const origin = req.headers.origin;
      const expected = `${secure ? "https" : "http"}://${req.headers.host}`;
      const sameOrigin = origin
        ? origin === expected
        : req.headers["sec-fetch-site"] === "same-origin" ||
          (path === "/demo/login" && !req.headers["sec-fetch-site"]);
      if (!sameOrigin) throw fail(403, "Origine non autorisée.");
    }
    if (path === "/healthz" && req.method === "GET") {
      res.writeHead(draining ? 503 : 204);
      res.end();
      return;
    }
    if (path === "/demo/login" && req.method === "POST") {
      const body = await jsonBody(req);
      if (
        password &&
        (typeof body.password !== "string" || !equal(body.password, password))
      )
        throw fail(401, "Mot de passe incorrect.");
      const expires = String(Date.now() + 86400000);
      res.setHeader(
        "Set-Cookie",
        `quivr_demo=${expires}.${sign(expires)}; Path=/; HttpOnly; SameSite=Strict; Max-Age=86400${secure ? "; Secure" : ""}`,
      );
      await send(res, 200, { authenticated: true });
      return;
    }
    if (
      path === "/demo/session" ||
      path === "/demo/agent/stream" ||
      path.startsWith("/v0/") ||
      path.startsWith("/demo/feeds/") ||
      path === "/demo/sources/remove" ||
      path === "/demo/sources/rename" ||
      path.startsWith("/demo/sources/logo/") ||
      path === "/demo/uploads/image" ||
      path === "/demo/uploads/audio" ||
      path === "/demo/feed" ||
      path === "/demo/feed/stream" ||
      path === "/demo/feed/page" ||
      path === "/demo/feed/days" ||
      path === "/demo/feed/stats" ||
      path === "/demo/feed/topics" ||
      path === "/demo/corpora" ||
      path === "/demo/explore" ||
      path.startsWith("/demo/explore/") ||
      path === "/demo/images/feed" ||
      path === "/demo/images/search" ||
      path === "/demo/sources/stats" ||
      path === "/demo/alerts" ||
      path.startsWith("/demo/alerts/") ||
      path === "/demo/admin" ||
      path.startsWith("/demo/admin/")
    ) {
      if (!authenticated(req))
        throw fail(401, "Ouvrez la démo pour continuer.");
      // Ordinary requests serve the known corpus while a stale check refreshes
      // in the background. Session always waits for the latest check.
      await corpora.confirm({ fresh: path === "/demo/session" });
      const id = await corpora.ready();
      if (path === "/demo/session" && req.method === "GET") {
        await send(res, 200, { corpus_id: id, name: "Espace démo", ...agentSession() });
        return;
      }
      // The research agent: a UIMessageStream over server-sent events. It answers
      // its own errors before the stream starts and inside it.
      if (path === "/demo/agent/stream" && req.method === "POST") {
        const body = await jsonBody(req);
        if (!agent) throw fail(503, "L’agent n’est pas activé.");
        await agent.stream(req, res, body, { readable: await readable(), predicatesOf: (raw) => predicatesOf(raw) });
        return;
      }
      // The Veille page: a snapshot and a live stream of the corpora picked
      // (?corpora=a,b; the demo corpus by default).
      if (path === "/demo/feed" && req.method === "GET") {
        await send(res, 200, await views.snapshot(await picked(url.searchParams)));
        return;
      }
      if (path === "/demo/feed/stream" && req.method === "GET") {
        await views.subscribe(req, res, await picked(url.searchParams));
        return;
      }
      // Older days of the feed: one period, newest first, and day counts.
      if (path === "/demo/feed/page" && req.method === "GET") {
        await send(res, 200, await views.page(await picked(url.searchParams), url.searchParams));
        return;
      }
      if (path === "/demo/feed/days" && req.method === "GET") {
        await send(res, 200, await views.days(await picked(url.searchParams), url.searchParams));
        return;
      }
      // The demo's numbers, over every article of the corpora (catalog.mjs).
      if (path === "/demo/feed/stats" && req.method === "POST") {
        const corpora = await picked(url.searchParams);
        await send(res, 200, await views.stats(corpora, statsQuery(await jsonBody(req))));
        return;
      }
      if (path === "/demo/feed/topics" && req.method === "GET") {
        const corpora = await picked(url.searchParams);
        await send(res, 200, await views.topics(corpora, topicsQuery(url.searchParams)));
        return;
      }
      // The Explorer: the corpora read, a page of documents, facet values, one document.
      if (path === "/demo/corpora" && req.method === "GET") {
        const fresh = url.searchParams.get("fresh") === "1";
        const waitForCounts = url.searchParams.get("counts") === "wait";
        await send(res, 200, await explorer.corpora({ fresh, waitForCounts }), {
          Vary: "Accept-Encoding, Cookie",
        });
        return;
      }
      if (path === "/demo/explore/stream" && req.method === "GET") {
        // Progressive two-stage SSE search: abort both upstream stages immediately if the client leaves.
        const left = new AbortController();
        const onClose = () => {
          if (!res.writableEnded) left.abort();
        };
        res.on("close", onClose);
        if (res.destroyed || req.socket?.destroyed) left.abort();
        const writeEvent = (event, data, rawFrame) => {
          if (left.signal.aborted || res.destroyed || res.writableEnded) return;
          res.write(rawFrame ?? `event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
        };
        let keepalive;
        try {
          await explorer.stream(url.searchParams, {
            signal: left.signal,
            onStart() {
              if (left.signal.aborted || res.destroyed || res.writableEnded) return;
              req.socket?.setNoDelay?.(true);
              res.writeHead(200, {
                "Content-Type": "text/event-stream; charset=utf-8",
                "Cache-Control": "no-store",
                "X-Accel-Buffering": "no",
              });
              res.flushHeaders?.();
              keepalive = setInterval(() => {
                if (!left.signal.aborted && !res.destroyed && !res.writableEnded) {
                  res.write(": keepalive\n\n");
                }
              }, 15_000);
              keepalive.unref?.();
            },
            onEvent(event, data, rawFrame) {
              if (left.signal.aborted || res.destroyed || res.writableEnded) return;
              if (event === "fast" || event === "deep") {
                seedRecordCorpora(data.items, left.signal);
                if (!data[FROM_SEARCH_CACHE]) {
                  const timing = data.timing && Object.keys(data.timing).length
                    ? Object.entries(data.timing).map(([phase, ms]) => `${phase};dur=${ms}`).join(", ")
                    : "";
                  if (timing) searchPhases.record(timing);
                }
              }
              writeEvent(event, data, rawFrame);
            },
          });
          if (res.headersSent && !res.writableEnded && !res.destroyed) res.end();
        } catch (error) {
          if (left.signal.aborted || res.destroyed) return;
          if (res.headersSent) {
            if (!res.writableEnded) {
              const status = error.status || 503;
              writeEvent("error", {
                status,
                code:
                  error.status && error.code
                    ? error.code
                    : status === 503
                      ? "demo_unavailable"
                      : "demo_request_failed",
                message: error.status
                  ? error.message
                  : "Le moteur est momentanément indisponible. Réessayez.",
                retryable: status === 503,
              });
              res.end();
            }
            return;
          }
          throw error;
        } finally {
          if (keepalive) clearInterval(keepalive);
          res.off("close", onClose);
        }
        return;
      }
      if (path === "/demo/explore" && req.method === "GET") {
        // A browser that leaves stops the search and its document reads.
        const left = new AbortController();
        res.on("close", () => {
          if (!res.writableEnded) left.abort();
        });
        if (res.destroyed) left.abort();
        // The Explorer validates the search profile alongside the other query parameters.
        const page = await explorer.page(url.searchParams, left.signal);
        await seedRecordCorpora(page.items);
        // Relay the engine's phases as the direct search route does, and keep
        // them for the Admin tab's per-phase numbers. Skip recording stale
        // engine phases on BFF searchCache hits. Report this request's core
        // time even when the cache avoided every core call.
        const timing = !page[FROM_SEARCH_CACHE] && page.timing && Object.keys(page.timing).length
          ? Object.entries(page.timing).map(([phase, ms]) => `${phase};dur=${ms}`).join(", ")
          : "";
        if (timing) searchPhases.record(timing);
        const searching = Boolean((url.searchParams.get("q") || "").trim());
        await send(
          res,
          200,
          page,
          timing ? { "Server-Timing": timing } : {},
          { etag: !searching, reportCoreTiming: searching },
        );
        return;
      }
      if (path === "/demo/explore/facets" && req.method === "GET") {
        // A browser that leaves stops the engine's counts: it admits few at once.
        const left = new AbortController();
        res.on("close", () => {
          if (!res.writableEnded) left.abort();
        });
        if (res.destroyed) left.abort();
        const facets = await explorer.facets(url.searchParams, left.signal);
        const accuracy = url.searchParams.get("accuracy") || process.env.QUIVR_DEMO_FACET_ACCURACY;
        const cacheable = accuracy === "fast" &&
          !predicatesOf(url.searchParams.get("metadata")).length &&
          !url.searchParams.get("window") && !url.searchParams.get("modality");
        await send(res, 200, facets, {
          "Cache-Control": cacheable ? "private, no-cache" : "no-store",
          Vary: "Accept-Encoding, Cookie",
        }, { etag: cacheable });
        return;
      }
      const explored = path.match(/^\/demo\/explore\/records\/([\w-]+)$/);
      if (explored && req.method === "GET") {
        const doc = await explorer.record(explored[1]);
        if (doc?.record?.record_id && doc?.record?.source?.corpus_id) {
          await seedRecordCorpora([
            {
              record_id: doc.record.record_id,
              corpus_id: doc.record.source.corpus_id,
            },
          ]);
        }
        await send(res, 200, doc);
        return;
      }
      const partContent = path.match(
        /^\/demo\/explore\/records\/([^/]+)\/versions\/([^/]+)\/parts\/([^/]+)\/content$/,
      );
      if (partContent && req.method === "GET") {
        const recordId = decodeSegment(partContent[1]);
        const versionId = decodeSegment(partContent[2]);
        const partKey = decodeSegment(partContent[3]);
        const rawVariant = url.searchParams.get("variant");
        const variant = rawVariant === null ? "thumbnail" : rawVariant;
        if (!CONTENT_VARIANTS.has(variant))
          throw fail(422, "Variante de contenu invalide.");
        const left = new AbortController();
        res.on("close", () => {
          if (!res.writableEnded) left.abort();
        });
        if (res.destroyed) left.abort();
        const authorized = await authorizeRecordCorpus(recordId, left.signal);
        if (authorized.status >= 500) {
          await send(res, authorized.status, authorized.data);
          return;
        }
        const upstreamPath = `/v0/records/${encodeURIComponent(recordId)}/versions/${encodeURIComponent(versionId)}/parts/${encodeURIComponent(partKey)}/content?variant=${encodeURIComponent(variant)}`;
        const ifNoneMatch =
          typeof req.headers["if-none-match"] === "string"
            ? req.headers["if-none-match"]
            : undefined;
        const cacheKey = variant === "thumbnail" ? JSON.stringify([recordId, versionId, partKey, variant]) : null;
        const scope = authorized.scope;
        const signal = AbortSignal.any([left.signal, scope]);
        const cached = cacheKey && thumbnails.get(cacheKey);
        // A seek in the audio player reads one byte range of the original;
        // the engine answers 206, and the bytes stream through untouched.
        const rawRange = typeof req.headers.range === "string" ? req.headers.range.replace(/\s+/g, "") : "";
        const range = variant === "original" && SINGLE_BYTE_RANGE.test(rawRange) ? rawRange : undefined;
        // The bytes are immutable, but the engine still checks withdrawal,
        // version quarantine and finer-grained authorization before its 304.
        let upstreamRes;
        // A preview without Range is read once for every request waiting on
        // it, and its bytes come from the preview cache once the engine
        // confirms them. Ranges and originals read on their own; thumbnails
        // share one engine read below.
        if (variant === "preview" && req.headers.range === undefined) {
          const previewKey = JSON.stringify([PREVIEW_PRINCIPAL, authorized.corpusId, recordId, versionId, partKey, variant]);
          const shared = await joinFlight(
            previewFlights,
            previewKey,
            (flight) => readPreview(previewKey, upstreamPath, authorized.corpusId, AbortSignal.any([flight, scope])),
            signal,
          );
          if (shared.entry) {
            if (scope.aborted) throw fail(404, "Document introuvable.");
            const { head } = shared.entry;
            if (ifNoneMatch?.trim() === "*" || fresh(req, head.ETag)) {
              res.writeHead(304, {
                "Cache-Control": PART_CONTENT_CACHE_CONTROL,
                "X-Content-Type-Options": "nosniff",
                "Content-Security-Policy": CONTENT_CSP,
                ETag: head.ETag,
              });
              res.end();
              return;
            }
            res.writeHead(200, head);
            res.end(shared.entry.bytes);
            return;
          }
          if (!("claimable" in shared)) upstreamRes = shared.response;
          else if (shared.claimable) {
            shared.claimable = false;
            upstreamRes = shared.response;
          }
        }
        // Thumbnails of one (record, version, part) are immutable and often
        // requested together: one engine read answers every waiter, and a
        // caller that leaves only stops its own wait. The shared read is
        // bounded, cleaned when it settles leaving no rejected promise, and
        // keeps the exact head the engine's answer produced.
        if (cacheKey) {
          const shared = await joinFlight(
            thumbnailFlights,
            cacheKey,
            (flight) => readThumbnail(cacheKey, upstreamPath, authorized.corpusId, AbortSignal.any([flight, scope])),
            signal,
          );
          if (shared.entry) {
            if (scope.aborted) throw fail(404, "Document introuvable.");
            const { head } = shared.entry;
            if (ifNoneMatch?.trim() === "*" || fresh(req, head.ETag)) {
              res.writeHead(304, {
                "Cache-Control": PART_CONTENT_CACHE_CONTROL,
                "X-Content-Type-Options": "nosniff",
                "Content-Security-Policy": CONTENT_CSP,
                ETag: head.ETag,
              });
              res.end();
              return;
            }
            res.writeHead(200, head);
            res.end(shared.entry.bytes);
            return;
          }
          if (shared.notModified) {
            if (scope.aborted) throw fail(404, "Document introuvable.");
            const head = {
              "Cache-Control": PART_CONTENT_CACHE_CONTROL,
              "X-Content-Type-Options": "nosniff",
              "Content-Security-Policy": CONTENT_CSP,
            };
            if (shared.etag) head.ETag = `W/${shared.etag.replace(/^W\//, "")}`;
            res.writeHead(304, head);
            res.end();
            return;
          }
          if (shared.status !== undefined) {
            if (scope.aborted) throw fail(404, "Document introuvable.");
            if (shared.status === 404 || shared.status === 403)
              throw fail(404, "Contenu introuvable.");
            if (shared.status === 400 || shared.status === 422)
              throw fail(shared.status, "Requête de contenu invalide.");
            if (shared.status === 429)
              throw fail(429, "Trop de requêtes. Réessayez.");
            throw fail(503, "Ce contenu est momentanément indisponible. Réessayez.");
          }
          if (shared.response && shared.claimable) {
            // The first waiter streams the engine's answer; the others ask
            // again on their own, as they would without a shared read.
            shared.claimable = false;
            upstreamRes = shared.response;
          }
        }
        upstreamRes ??= await upstreamStream(upstreamPath, {
          ifNoneMatch: cached?.upstreamTag ?? ifNoneMatch,
          range,
          signal,
          streaming: variant === "original",
        });
        if (upstreamRes.status === 304) {
          await upstreamRes.body?.cancel();
          if (scope.aborted) throw fail(404, "Document introuvable.");
          if (cached) {
            if (thumbnails.get(cacheKey) === cached) {
              thumbnails.delete(cacheKey);
              thumbnails.set(cacheKey, cached);
            }
            if (ifNoneMatch?.trim() !== "*" && !fresh(req, cached.head.ETag)) {
              res.writeHead(200, cached.head);
              res.end(cached.bytes);
              return;
            }
          }
          const head = {
            "Cache-Control": PART_CONTENT_CACHE_CONTROL,
            "X-Content-Type-Options": "nosniff",
            "Content-Security-Policy": CONTENT_CSP,
          };
          const etag = upstreamRes.headers.get("etag") ?? cached?.upstreamTag;
          if (etag) head.ETag = `W/${etag.replace(/^W\//, "")}`;
          res.writeHead(304, head);
          res.end();
          return;
        }
        if (upstreamRes.status === 416 && range) {
          await upstreamRes.body?.cancel();
          if (scope.aborted) throw fail(404, "Document introuvable.");
          const unsatisfied = upstreamRes.headers.get("content-range") || "";
          res.writeHead(416, {
            "Cache-Control": PART_CONTENT_CACHE_CONTROL,
            "X-Content-Type-Options": "nosniff",
            "Content-Security-Policy": CONTENT_CSP,
            ...(/^bytes \*\/\d+$/.test(unsatisfied) ? { "Content-Range": unsatisfied } : {}),
          });
          res.end();
          return;
        }
        const partial = upstreamRes.status === 206 && !!range;
        const contentRange = partial ? upstreamRes.headers.get("content-range") || "" : "";
        if (partial && !CONTENT_RANGE.test(contentRange)) {
          await upstreamRes.body?.cancel();
          throw fail(503, "Ce contenu est momentanément indisponible. Réessayez.");
        }
        if (upstreamRes.status !== 200 && !partial) {
          await upstreamRes.body?.cancel();
          if (upstreamRes.status === 404 || upstreamRes.status === 403) {
            if (cached && thumbnails.get(cacheKey) === cached) evictThumbnail(cacheKey);
            throw fail(404, "Contenu introuvable.");
          }
          if (upstreamRes.status === 400 || upstreamRes.status === 422)
            throw fail(upstreamRes.status, "Requête de contenu invalide.");
          if (upstreamRes.status === 429)
            throw fail(429, "Trop de requêtes. Réessayez.");
          throw fail(
            503,
            "Ce contenu est momentanément indisponible. Réessayez.",
          );
        }
        if (scope.aborted) {
          await upstreamRes.body?.cancel();
          throw fail(404, "Document introuvable.");
        }
        const { head, contentType, etag, length } = partContentHead(upstreamRes);
        if (partial) head["Content-Range"] = contentRange;
        res.writeHead(partial ? 206 : 200, head);
        if (!upstreamRes.body) {
          res.end();
          return;
        }
        if (!partial && cacheKey && etag && SAFE_INLINE_IMAGES.has(contentType) &&
            (!length || Number(length) <= MAX_THUMBNAIL_BYTES)) {
          let size = 0;
          const chunks = [];
          await pipeline(Readable.fromWeb(upstreamRes.body), async function* (source) {
            for await (const chunk of source) {
              size += chunk.length;
              if (size <= MAX_THUMBNAIL_BYTES) chunks.push(chunk);
              else if (chunks.length) chunks.length = 0;
              yield chunk;
            }
            if (chunks.length && !scope.aborted) {
              const bytes = Buffer.concat(chunks, size);
              rememberThumbnail(cacheKey, {
                ...head,
                "Content-Length": bytes.length,
              }, bytes, etag, authorized.corpusId);
            }
          }, res);
        } else if (variant === "original") {
          // A stream with no byte for a minute (an engine stalled, or a player
          // paused long enough to stop reading) gives its connection back; the
          // player asks for the rest again by a Range when it resumes.
          let idle;
          const quiet = () => {
            clearTimeout(idle);
            idle = setTimeout(() => left.abort(new DOMException("The stream stalled.", "TimeoutError")), ORIGINAL_IDLE_MS);
          };
          quiet();
          try {
            await pipeline(Readable.fromWeb(upstreamRes.body), async function* (source) {
              for await (const chunk of source) {
                quiet();
                yield chunk;
              }
            }, res);
          } finally {
            clearTimeout(idle);
          }
        } else {
          await pipeline(Readable.fromWeb(upstreamRes.body), res);
        }
        return;
      }
      if (path === "/demo/images/feed" && req.method === "GET") {
        const left = new AbortController();
        res.on("close", () => {
          if (!res.writableEnded) left.abort();
        });
        if (res.destroyed) left.abort();
        const feed = await images.feed(url.searchParams, left.signal);
        await seedRecordCorpora(feed.items);
        await send(res, 200, feed);
        return;
      }
      if (path === "/demo/images/search" && req.method === "POST") {
        const left = new AbortController();
        res.on("close", () => {
          if (!res.writableEnded) left.abort();
        });
        if (res.destroyed) left.abort();
        const result = await images.search(await jsonBody(req), left.signal);
        await seedRecordCorpora(result.data?.items);
        if (result.serverTiming) searchPhases.record(result.serverTiming);
        await send(
          res,
          200,
          result.data,
          result.serverTiming ? { "Server-Timing": result.serverTiming } : {},
        );
        return;
      }
      if (path === "/demo/sources/stats" && req.method === "GET") {
        await send(res, 200, await indexFor(id).sources(boundsOf(url.searchParams.get("bounds"))));
        return;
      }
      const logo = path.match(/^\/demo\/sources\/logo\/([\w-]+)$/);
      if (logo && req.method === "GET") {
        const scope = recordReads.signal([id]);
        const feedURL = await connectorFeedURL(logo[1], id);
        scope.throwIfAborted();
        const image = typeof feedURL === "string" && (await logoFor(feedURL));
        scope.throwIfAborted();
        if (removed.has(logo[1])) throw fail(404, "Connecteur introuvable.");
        // A source without a logo is not asked again for an hour, like the
        // server's own cache of misses.
        if (!image) {
          await send(
            res,
            404,
            { code: "demo_request_failed", message: "Logo introuvable.", retryable: false },
            { "Cache-Control": `private, max-age=${LOGO_MISS_TTL / 1000}` },
          );
          return;
        }
        res.writeHead(200, {
          "Content-Type": image.type,
          "Content-Length": image.bytes.length,
          "Cache-Control": "private, max-age=86400",
          // An SVG logo opened on its own runs nothing, loads nothing and
          // cannot be framed: this replaces the pages' own policy.
          "Content-Security-Policy":
            "default-src 'none'; style-src 'unsafe-inline'; sandbox; frame-ancestors 'none'; base-uri 'none'; form-action 'none'",
        });
        res.end(image.bytes);
        return;
      }
      // The Admin tab, read-only: a snapshot, a live stream, one timeline, the
      // engine's rollups and the documents stored per day.
      if (path === "/demo/admin" && req.method === "GET") {
        await send(res, 200, await adminFor(id).snapshot());
        return;
      }
      if (path === "/demo/admin/stream" && req.method === "GET") {
        await adminFor(id).subscribe(req, res);
        return;
      }
      let response;
      const timeline = path.match(
        /^\/demo\/admin\/documents\/([\w-]+)\/timeline$/,
      );
      const stats = path.match(/^\/demo\/admin\/stats\/([\w-]+)$/);
      if (timeline && req.method === "GET")
        response = await adminFor(id).timeline(timeline[1]);
      else if (stats && req.method === "GET")
        response = await adminFor(id).stats(stats[1], url);
      else if (path === "/demo/admin/search-phases" && req.method === "GET") {
        await adminFor(id).authorize();
        response = { status: 200, data: searchPhases.summary() };
      }
      else if (path === "/demo/admin/history" && req.method === "GET")
        response = { status: 200, data: await adminFor(id).history(url) };
      else if (path === "/demo/admin/plugins" && req.method === "GET")
        response = await plugins();
      else if (path.startsWith("/demo/alerts")) {
        response = await alerts(req, path, id);
        // The list dates what each alert caught from the index.
        if (path === "/demo/alerts" && req.method === "GET" && response?.data?.available) {
          response = { ...response, data: indexFor(id).alerts(response.data) };
        }
      }
      else if (path === "/demo/feeds/suggestions" && req.method === "GET")
        response = { status: 200, data: { items: suggestions } };
      else if (path === "/demo/feeds/discover" && req.method === "POST") {
        const body = await jsonBody(req);
        response = { status: 200, data: await feeds.discover(body.url) };
      } else if (path === "/demo/sources/remove" && req.method === "POST")
        response = await removeSource(req, id);
      else if (path === "/demo/sources/rename" && req.method === "POST")
        response = await renameSource(req, id);
      else if ((path === "/demo/uploads/image" || path === "/demo/uploads/audio") && req.method === "POST") {
        const left = new AbortController();
        res.on("close", () => {
          if (!res.writableEnded) left.abort();
        });
        if (res.destroyed) left.abort();
        const spec = path === "/demo/uploads/audio" ? UPLOAD_KINDS.audio : UPLOAD_KINDS.image;
        response = await uploadBlob(spec, req, url, id, left.signal);
      } else if (path === "/v0/search" && req.method === "POST") {
        const body = await jsonBody(req);
        const allowed = await readable();
        if (
          !Array.isArray(body.corpus_ids) ||
          !body.corpus_ids.length ||
          body.corpus_ids.length > 16 ||
          new Set(body.corpus_ids).size !== body.corpus_ids.length ||
          !body.corpus_ids.every((corpus) => allowed.includes(corpus))
        )
          throw fail(403, "Corpus non autorisé.");
        // The body goes through unchanged, profile included. A deep search
        // may take up to the engine's 25 s hard cap before it answers.
        const left = new AbortController();
        res.once("close", () => {
          if (!res.writableEnded) left.abort();
        });
        if (res.destroyed) left.abort();
        const signal = recordReads.signal(body.corpus_ids, left.signal);
        response = await upstream(path, "POST", body, 27000, signal);
        if (response.status === 200) {
          await seedRecordCorpora(response.data?.items, signal);
          searchPhases.record(response.serverTiming);
        }
      } else if (path === "/v0/search/profiles" && req.method === "GET") {
        // The profiles the engine answers: the page offers deep only when listed.
        const scope = recordReads.signal([id]);
        response = await profiles(path);
        scope.throwIfAborted();
      } else if (path === "/v0/records" && req.method === "POST") {
        const body = await jsonBody(req);
        if (body.source?.namespace !== "web-demo")
          throw fail(403, "Corpus non autorisé.");
        if (body.source.corpus_id !== id) throw changed();
        response = await written(await upstream(path, "POST", body));
      } else if (path.startsWith("/v0/connector")) {
        response = await connectorRoute(req, path, url, id);
      } else if (path === "/v0/changes" && req.method === "GET") {
        const query = new URLSearchParams({ corpus_id: id, limit: "100" });
        const cursor = url.searchParams.get("cursor");
        if (cursor) query.set("cursor", cursor);
        response = await upstream(`${path}?${query}`);
      } else if (req.method === "GET") {
        const record = path.match(
          /^\/v0\/records\/([\w-]+)(?:\/versions\/([\w-]+))?$/,
        );
        const receipt = path.match(/^\/v0\/ingestion-receipts\/([\w-]+)$/);
        if (record) {
          response = record[2]
            ? await authorizeRecordCorpus(record[1])
            : await authorizeRecord(record[1]);
          if (record[2] && response.status === 200) {
            const { scope } = response;
            scope.throwIfAborted();
            // Core rechecks record ACLs, version state and relation visibility.
            response = await upstream(path, "GET", undefined, 8000, scope);
            scope.throwIfAborted();
            if (response.status === 200)
              history.note(record[1], response.data.version_id, response.data.accepted_at);
          }
        } else if (receipt) {
          response = await upstream(path);
          if (
            response.status < 500 &&
            (response.status !== 200 || response.data.source?.corpus_id !== id)
          )
            throw fail(404, "Ajout introuvable.");
        }
      }
      if (!response) throw fail(404, "Page introuvable.");
      await send(
        res,
        response.status,
        response.data,
        response.serverTiming ? { "Server-Timing": response.serverTiming } : {},
      );
      return;
    }
    if (req.method !== "GET" && req.method !== "HEAD")
      throw fail(405, "Méthode non autorisée.");
    const relative =
      decodeURIComponent(path) === "/"
        ? "/index.html"
        : decodeURIComponent(path);
    const file = resolve(root, "." + relative);
    // The compressed forms answer through Accept-Encoding, never by their own path.
    if (!file.startsWith(root + sep) || BUILT_FORM.test(file))
      throw fail(404, "Page introuvable.");
    let data;
    try {
      data = await builtFile(file);
    } catch {
      throw fail(404, "Page introuvable.");
    }
    const mime =
      {
        ".html": "text/html; charset=utf-8",
        ".js": "text/javascript",
        ".css": "text/css",
        ".svg": "image/svg+xml",
        ".png": "image/png",
        ".woff2": "font/woff2",
      }[extname(file)] || "application/octet-stream";
    const head = {
      "Content-Type": mime,
      "Cache-Control": relative.startsWith("/assets/")
        ? "public,max-age=31536000,immutable"
        : "no-cache",
      ETag: data.etag,
    };
    if (fresh(req, data.etag)) {
      res.writeHead(304, head);
      res.end();
      return;
    }
    await reply(res, 200, head, data.raw, data.encoded);
  } catch (error) {
    if (res.headersSent || res.destroyed) return void res.destroy();
    const status = error.status || 503;
    await send(res, status, {
      code:
        error.status && error.code
          ? error.code
          : status === 503
            ? "demo_unavailable"
            : "demo_request_failed",
      message: error.status
        ? error.message
        : "Le moteur est momentanément indisponible. Réessayez.",
      retryable: status === 503,
    });
  }
}
// SIGTERM (a deploy or a scale-down): stop taking new connections and new turns,
// let the turns in flight finish within DEMO_DRAIN_MS, then close what is left (the
// long-lived Fil and Explorer streams reconnect to another instance) and exit.
const DRAIN_MS = Number(process.env.DEMO_DRAIN_MS) > 0 ? Number(process.env.DEMO_DRAIN_MS) : 25_000;
process.once("SIGTERM", async () => {
  draining = true;
  console.log("SIGTERM: draining");
  server.close();
  server.closeIdleConnections();
  await agent?.drain(DRAIN_MS);
  server.closeAllConnections();
  // Leave through the signal, as an undrained process would: process.exit() waits about
  // half a second at exit when the built static files are present (measured), and a
  // handler that costs every stop that long is not worth a clean exit code.
  process.kill(process.pid, "SIGTERM");
});
server.requestTimeout = 70_000;
server.keepAliveTimeout = 65_000;
server.headersTimeout = 66_000;
server.listen(port, host, () => {
  console.log(`Quivr demo listening on ${host}:${server.address().port}`);
  corpora.check().then((problem) => problem && console.error(problem));
  // The production entry point warms the same request as the opening sidebar.
  if (process.env.QUIVR_DEMO_WARM_FACETS !== "false") {
    const warming = new AbortController();
    let warned = false;
    const warm = async () => {
      try {
        await corpora.confirm();
        await explorer.warmDefaultFacets(warming.signal);
        warned = false;
      } catch (error) {
        if (warming.signal.aborted || warned) return;
        warned = true;
        console.warn("Explorer facet warm failed, will retry at the next interval.", error.message);
      }
    };
    const timer = setInterval(warm, 5 * 60_000).unref();
    server.once("close", () => {
      clearInterval(timer);
      warming.abort();
    });
    void warm();
  }
});
