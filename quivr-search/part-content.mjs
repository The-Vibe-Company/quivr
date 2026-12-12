import { Readable } from "node:stream";
import { pipeline } from "node:stream/promises";
import { failure } from "./search-request.mjs";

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
const CONTENT_HEADERS = {
  "Cache-Control": "private, no-cache",
  "X-Content-Type-Options": "nosniff",
  "Content-Security-Policy": CONTENT_CSP,
};
// How long a streamed original may send nothing before its connection is released.
const ORIGINAL_IDLE_MS = 60_000;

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
    ...CONTENT_HEADERS,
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

// Only a successful engine revalidation moves an entry to the back of the
// eviction queue. Its original expiry stays fixed.
function imageCache({ maxImageBytes, byteBudget, maxEntries, ttlMs }) {
  const entries = new Map();
  let bytes = 0;

  function evict(key, expected) {
    const current = entries.get(key);
    if (!current || (expected && current !== expected)) return;
    bytes -= current.bytes.length;
    entries.delete(key);
  }

  return {
    maxImageBytes,
    flights: new Map(),
    evict,
    accepts({ etag, contentType, length }) {
      return !!etag && SAFE_INLINE_IMAGES.has(contentType) && (!length || Number(length) <= maxImageBytes);
    },
    get(key) {
      const entry = entries.get(key);
      if (entry?.until !== undefined && Date.now() >= entry.until) {
        evict(key, entry);
        return undefined;
      }
      return entry;
    },
    confirm(key, entry) {
      if (entries.get(key) !== entry) return;
      entries.delete(key);
      entries.set(key, entry);
    },
    remember(key, entry) {
      evict(key);
      if (entry.bytes.length > maxImageBytes) return;
      if (ttlMs !== undefined) entry.until = Date.now() + ttlMs;
      entries.set(key, entry);
      bytes += entry.bytes.length;
      while (bytes > byteBudget || entries.size > maxEntries) evict(entries.keys().next().value);
    },
    dropCorpora(ids) {
      for (const [key, entry] of entries) {
        if (ids.has(entry.corpusId)) evict(key, entry);
      }
    },
  };
}

// A stream belongs to the first waiting reader that claims it. If everyone
// left while the engine was answering, give its connection back.
function streamOnce(headers, body) {
  let response = { status: 200, headers, body };
  if (body) setImmediate(() => {
    if (response) body.cancel().catch(() => {});
  });
  return {
    takeStream() {
      const claimed = response;
      response = undefined;
      return claimed;
    },
  };
}

// The size may be unknown, or larger after decompression. Replay the prefix
// already consumed, then let the client pull the rest at its own pace.
function withPrefix(chunks, reader) {
  return new ReadableStream({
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
  });
}

function contentError(status) {
  if (status === 404 || status === 403) return failure(404, "Contenu introuvable.");
  if (status === 400 || status === 422) return failure(status, "Requête de contenu invalide.");
  if (status === 429) return failure(429, "Trop de requêtes. Réessayez.");
  return failure(503, "Ce contenu est momentanément indisponible. Réessayez.");
}

function notModified(res, etag) {
  const head = { ...CONTENT_HEADERS };
  if (etag) head.ETag = `W/${etag.replace(/^W\//, "")}`;
  res.writeHead(304, head);
  res.end();
}

// A paused player can resume with a Range. A minute without a byte releases
// the connection, but an active original can stream for as long as it needs.
async function streamOriginal(body, res, transfer) {
  let idle;
  const quiet = () => {
    clearTimeout(idle);
    idle = setTimeout(() => transfer.abort(new DOMException("The stream stalled.", "TimeoutError")), ORIGINAL_IDLE_MS);
  };
  quiet();
  try {
    await pipeline(Readable.fromWeb(body), async function* (source) {
      for await (const chunk of source) {
        quiet();
        yield chunk;
      }
    }, res);
  } finally {
    clearTimeout(idle);
  }
}

// The server authenticates and authorizes every record before calling serve.
// The engine rechecks withdrawal and version visibility even for cached bytes.
export function createPartContent({ principal, previewTtlMs, upstreamStream, joinFlight, fresh }) {
  const thumbnails = imageCache({ maxImageBytes: 2 << 20, byteBudget: 64 << 20, maxEntries: 4096 });
  const previews = imageCache({
    maxImageBytes: 256 << 10,
    byteBudget: 32 << 20,
    maxEntries: 1024,
    // Tests may shorten the five minutes a preview is kept, never lengthen them.
    ttlMs: Math.min(Number(previewTtlMs) || Infinity, 5 * 60_000),
  });

  // One shared read uses the cache's validator only. Each caller evaluates
  // its own If-None-Match against the confirmed entry afterwards.
  async function readImage(cache, key, path, corpusId, signal) {
    const cached = cache.get(key);
    const response = await upstreamStream(path, { ifNoneMatch: cached?.upstreamTag, signal });
    const { status, headers, body } = response;
    if (status === 304 && cached) {
      await body?.cancel();
      cache.confirm(key, cached);
      return { entry: cached };
    }
    if (status !== 200 || !body) {
      await body?.cancel();
      if (status === 404 || status === 403) {
        // A separate thumbnail request may have replaced the same key.
        if (cache === previews) previews.evict(key);
        else if (cached) thumbnails.evict(key, cached);
      }
      if (cache === thumbnails && status === 200) return streamOnce(headers, null);
      return { response: { status, headers, body: null } };
    }

    const part = partContentHead(response);
    if (!cache.accepts(part)) return streamOnce(headers, body);

    const reader = body.getReader();
    const chunks = [];
    let size = 0;
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      chunks.push(value);
      size += value.byteLength;
      if (size > cache.maxImageBytes) return streamOnce(headers, withPrefix(chunks, reader));
    }
    const bytes = Buffer.concat(chunks, size);
    const entry = {
      head: { ...part.head, "Content-Length": String(bytes.length) },
      bytes,
      upstreamTag: part.etag,
      corpusId,
    };
    if (!signal.aborted) cache.remember(key, entry);
    return { entry };
  }

  async function serve(req, res, { recordId, versionId, partKey, variant, transfer, corpusId, scope }) {
    const path = `/v0/records/${encodeURIComponent(recordId)}/versions/${encodeURIComponent(versionId)}/parts/${encodeURIComponent(partKey)}/content?variant=${encodeURIComponent(variant)}`;
    const ifNoneMatch = typeof req.headers["if-none-match"] === "string" ? req.headers["if-none-match"] : undefined;
    const signal = AbortSignal.any([transfer.signal, scope]);
    const rawRange = typeof req.headers.range === "string" ? req.headers.range.replace(/\s+/g, "") : "";
    const range = variant === "original" && SINGLE_BYTE_RANGE.test(rawRange) ? rawRange : undefined;
    const preview = variant === "preview" && req.headers.range === undefined;
    const thumbnail = variant === "thumbnail";
    const key = thumbnail ? JSON.stringify([recordId, versionId, partKey, variant])
      : preview ? JSON.stringify([principal, corpusId, recordId, versionId, partKey, variant])
      : null;
    const cached = thumbnail ? thumbnails.get(key) : undefined;
    let response;
    if (key) {
      const cache = thumbnail ? thumbnails : previews;
      const shared = await joinFlight(
        cache.flights,
        key,
        (flight) => readImage(cache, key, path, corpusId, AbortSignal.any([flight, scope])),
        signal,
      );
      if (shared.entry) {
        if (scope.aborted) throw failure(404, "Document introuvable.");
        const { head, bytes } = shared.entry;
        if (ifNoneMatch?.trim() === "*" || fresh(req, head.ETag)) return notModified(res, head.ETag);
        res.writeHead(200, head);
        res.end(bytes);
        return;
      }
      response = shared.takeStream ? shared.takeStream() : shared.response;
      if (thumbnail && response && response.status !== 200) {
        if (scope.aborted) throw failure(404, "Document introuvable.");
        if (response.status === 304) return notModified(res, response.headers.get("etag"));
        throw contentError(response.status);
      }
    }

    // Originals, preview ranges and extra readers of an uncacheable stream
    // have an independent upstream request bound to their own disconnect.
    const direct = !response;
    response ??= await upstreamStream(path, {
      ifNoneMatch: cached?.upstreamTag ?? ifNoneMatch,
      range,
      signal,
      streaming: variant === "original",
    });
    const { status, headers, body } = response;
    if (status === 304) {
      await body?.cancel();
      if (scope.aborted) throw failure(404, "Document introuvable.");
      if (cached) {
        thumbnails.confirm(key, cached);
        if (ifNoneMatch?.trim() !== "*" && !fresh(req, cached.head.ETag)) {
          res.writeHead(200, cached.head);
          res.end(cached.bytes);
          return;
        }
      }
      return notModified(res, headers.get("etag") ?? cached?.upstreamTag);
    }
    if (status === 416 && range) {
      await body?.cancel();
      if (scope.aborted) throw failure(404, "Document introuvable.");
      const unsatisfied = headers.get("content-range") || "";
      res.writeHead(416, {
        ...CONTENT_HEADERS,
        ...(/^bytes \*\/\d+$/.test(unsatisfied) ? { "Content-Range": unsatisfied } : {}),
      });
      res.end();
      return;
    }
    const partial = status === 206 && !!range;
    const contentRange = partial ? headers.get("content-range") || "" : "";
    if (partial && !CONTENT_RANGE.test(contentRange)) {
      await body?.cancel();
      throw contentError(503);
    }
    if (status !== 200 && !partial) {
      await body?.cancel();
      if (cached && (status === 404 || status === 403)) thumbnails.evict(key, cached);
      throw contentError(status);
    }
    if (scope.aborted) {
      await body?.cancel();
      throw failure(404, "Document introuvable.");
    }

    const part = partContentHead(response);
    const { head, etag } = part;
    if (partial) head["Content-Range"] = contentRange;
    res.writeHead(partial ? 206 : 200, head);
    if (!body) {
      res.end();
      return;
    }
    // A claimed stream already exceeded or bypassed the cache. Reading
    // it through a second buffer can strand a cancelled reader waiting
    // for the next chunk. Only a separate engine read can still fit.
    if (direct && thumbnail && thumbnails.accepts(part)) {
      let size = 0;
      const chunks = [];
      await pipeline(Readable.fromWeb(body), async function* (source) {
        for await (const chunk of source) {
          size += chunk.length;
          if (size <= thumbnails.maxImageBytes) chunks.push(chunk);
          else if (chunks.length) chunks.length = 0;
          yield chunk;
        }
        if (chunks.length && !scope.aborted) {
          const bytes = Buffer.concat(chunks, size);
          thumbnails.remember(key, {
            head: { ...head, "Content-Length": bytes.length },
            bytes,
            upstreamTag: etag,
            corpusId,
          });
        }
      }, res);
    } else if (variant === "original") {
      await streamOriginal(body, res, transfer);
    } else {
      await pipeline(Readable.fromWeb(body), res);
    }
  }

  function dropCorpora(ids) {
    thumbnails.dropCorpora(ids);
    previews.dropCorpora(ids);
  }

  return { serve, dropCorpora };
}
