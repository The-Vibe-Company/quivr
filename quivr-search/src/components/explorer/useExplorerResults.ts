import { useCallback, useEffect, useEffectEvent, useMemo, useRef, useState } from "react";
import {
  fetchExplore,
  invalidatesExplorer,
  preserveStageLead,
  reconcileExplorePage,
  streamExplore,
  type ExplorePage,
  type MetadataFilter,
  type Modality,
  type PageLead,
  type SearchTarget,
} from "../../lib/explore";
import { searchImages, type ImagesSearchResponse } from "../../lib/images";
import { clearExplorerCache, recentExplore } from "../../lib/recordCache";
import { APIError } from "../../lib/search";
import { pageLead } from "./wireDays";

const IMAGE_STRIP_LIMIT = 16;
const VISUAL_LIMIT = 48;

interface Query {
  reading: string[];
  predicates: MetadataFilter[];
  q: string;
  modality: Modality;
  profile?: SearchTarget;
}

interface Options extends Query {
  enabled: boolean;
  progressive: boolean;
  stripProfile?: SearchTarget;
  textOnly: boolean;
  /** Null for normal browsing, empty while a query image is uploading. */
  blobId: string | null;
  onUnauthorized: () => void;
  onStart: () => void;
  onInvalidate: () => void;
  onResetScroll: () => void;
  onRerank: (next: ExplorePage) => void;
}

type Results = { page: ExplorePage; lead: PageLead };
type Strip = { key: string; page?: ExplorePage; elapsedMs?: number };
type Display = "first" | "reranked" | "unchanged";

// The engine's implicit profile and its "default" alias are equivalent.
// A fast image strip can only fill a gallery entry for that same profile.
function keyFor({ reading, predicates, q, modality, profile }: Query) {
  return JSON.stringify([reading, predicates, q, modality, profile === "default" ? undefined : profile]);
}

async function readPage(
  { reading, predicates, q, modality, profile }: Query,
  progressive: boolean,
  signal: AbortSignal,
  show: (results: Results, display: Display, refining: boolean) => void,
) {
  const options = { q, modality, profile };
  let previous: Results | undefined;
  let naturalLead: PageLead | undefined;
  let cacheable = true;
  const data = progressive
    ? await streamExplore(reading, predicates, options, {
        onStage(stage, incoming) {
          signal.throwIfAborted();
          const page = reconcileExplorePage(previous?.page ?? null, incoming);
          const display = !previous ? "first" : page.items === previous.page.items ? "unchanged" : "reranked";
          if (!naturalLead || display !== "unchanged") naturalLead = pageLead(page.items);
          const lead = previous && display === "unchanged"
            ? previous.lead
            : preserveStageLead(previous?.lead, naturalLead, page.items);
          previous = { page, lead };
          cacheable = stage === "deep";
          show(previous, display, !cacheable);
        },
      }, signal)
    : await fetchExplore(reading, predicates, options, signal);
  signal.throwIfAborted();
  // The temporary fast-stage anchor belongs to the mounted list. A cached
  // page starts with its own first result, as a fresh JSON result would.
  const final = { page: previous?.page ?? data, lead: naturalLead ?? pageLead(data.items) };
  if (!previous) show(final, "first", false);
  return { final, cacheable };
}

/** One controller owns a result list, its optional image strip and all later pages. */
export function useExplorerResults(options: Options) {
  const { reading, predicates, q, modality, profile, enabled, blobId, onUnauthorized, onInvalidate } = options;
  const visual = blobId !== null;
  const readable = recentExplore.signal;
  const parallel = modality === "all" && !!q && !visual;
  const listKey = useMemo(() => keyFor({ reading, predicates, q, modality, profile }),
    [reading, predicates, q, modality, profile]);
  const [results, setResults] = useState<(Results & { key: string }) | null>(null);
  const [strip, setStrip] = useState<Strip | null>(null);
  const [status, setStatus] = useState<"loading" | "ready" | "error">("loading");
  const [refining, setRefining] = useState(false);
  const [error, setError] = useState("");
  const [more, setMore] = useState<"idle" | "loading" | "error">("idle");
  const [attempt, setAttempt] = useState(0);
  const reads = useRef<AbortController | null>(null);
  const moreReading = useRef<AbortController | null>(null);
  const onStart = useEffectEvent(options.onStart);
  const resetScroll = useEffectEvent(options.onResetScroll);
  const rerank = useEffectEvent(options.onRerank);
  const retryList = useCallback(() => {
    recentExplore.clear();
    setAttempt((n) => n + 1);
  }, []);
  const reportError = useCallback((e: unknown) => {
    setRefining(false);
    if (invalidatesExplorer(e)) {
      reads.current?.abort();
      clearExplorerCache();
      setResults(null);
      setStrip({ key: listKey });
      setMore("idle");
      onInvalidate();
      if (e instanceof APIError && e.status === 401) return onUnauthorized();
    }
    setError(e instanceof APIError ? e.message : "Les documents ne s’affichent pas.");
    setStatus("error");
  }, [listKey, onInvalidate, onUnauthorized]);

  const wasVisual = useRef(visual);
  useEffect(() => {
    if (wasVisual.current === visual) return;
    wasVisual.current = visual;
    recentExplore.clear();
  }, [visual]);

  // Keep the gallery mounted while a similar-image search refreshes its
  // thumbnails. A different corpus selection must never reuse those rows.
  const scope = reading[0] === "*" ? "" : reading.join(",");
  const [matches, setMatches] = useState<{
    blobId: string; scope: string; attempt: number; data?: ImagesSearchResponse; error?: string;
  } | null>(null);
  useEffect(() => {
    if (!blobId || readable.aborted) {
      setMatches(null);
      return;
    }
    const controller = recentExplore.startRead();
    const { signal } = controller;
    onStart();
    searchImages({ query_blob_id: blobId, ...(scope ? { corpora: scope.split(",") } : {}), limit: VISUAL_LIMIT }, signal)
      .then((data) => {
        if (signal.aborted) return;
        setMatches({ blobId, scope, attempt, data });
        resetScroll();
      })
      .catch((e) => {
        if (signal.aborted) return;
        if (invalidatesExplorer(e)) clearExplorerCache();
        if (e instanceof APIError && e.status === 401) return onUnauthorized();
        setMatches({ blobId, scope, attempt, error: e instanceof APIError ? e.message : "Les images ne s’affichent pas." });
      });
    return () => controller.abort();
  }, [blobId, scope, attempt, onUnauthorized, readable]);

  // Capability hints arriving during a read apply to the next query.
  const currentQuery = useEffectEvent(() => options);
  useEffect(() => {
    if (!enabled || visual || readable.aborted) return;
    const query = currentQuery();
    const { progressive, stripProfile, textOnly } = query;
    const controller = recentExplore.startRead();
    const { signal } = controller;
    reads.current = controller;
    onStart();
    setRefining(false);
    setMore("idle");

    const show = (data: Results, display: Display, pending: boolean) => {
      if (display === "reranked") rerank(data.page);
      setResults({ key: listKey, ...data });
      setStatus("ready");
      setRefining(pending);
      if (display === "first") resetScroll();
    };
    const cached = recentExplore.get(listKey);
    if (cached) {
      show(cached, "first", false);
      setStrip(cached.parallel ? { key: listKey, ...cached.parallel } : null);
      return () => controller.abort();
    }

    setStatus("loading");
    setStrip(null);
    const showError = (e: unknown) => {
      if (!signal.aborted) reportError(e);
    };
    const loadMain = async () => {
      try {
        return await readPage(parallel ? { ...query, modality: "text" } : query, progressive, signal, show);
      } catch (e) {
        showError(e);
      } finally {
        if (!signal.aborted) setRefining(false);
      }
    };
    const loadStrip = async () => {
      try {
        const page = await fetchExplore(query.reading, query.predicates, {
          q: query.q, modality: "image", limit: IMAGE_STRIP_LIMIT, profile: stripProfile,
        }, signal);
        if (!signal.aborted) setStrip({ key: listKey, page });
        return page;
      } catch (e) {
        if (invalidatesExplorer(e)) showError(e);
        if (!signal.aborted) setStrip({ key: listKey });
      }
    };
    const load = async () => {
      if (!parallel) {
        const result = await loadMain();
        if (!signal.aborted && result?.cacheable) recentExplore.set(listKey, result.final);
        return;
      }
      const started = performance.now();
      // Each pane paints independently. Cache only a complete pair.
      const [text, images] = await Promise.all([loadMain(), textOnly ? undefined : loadStrip()]);
      if (signal.aborted) return;
      const parallelPage = { page: images, elapsedMs: Math.round(performance.now() - started) };
      setStrip({ key: listKey, ...parallelPage });
      if (!text || (!images && !textOnly)) return;
      if (text.cacheable) {
        recentExplore.set(listKey, { ...text.final, parallel: parallelPage });
        recentExplore.set(keyFor({ ...query, modality: "text" }), text.final);
      }
      if (images && !images.bounded && images.items.length < IMAGE_STRIP_LIMIT) {
        const key = keyFor({ ...query, modality: "image", profile: stripProfile });
        recentExplore.set(key, { page: images, lead: pageLead(images.items) });
      }
    };
    void load().catch(showError);
    return () => controller.abort();
  }, [listKey, attempt, enabled, visual, parallel, reportError, readable]);

  const pageCurrent = results?.key === listKey;
  // Search results are bounded. Only browsing can continue from a cursor.
  const nextCursor = q ? undefined : results?.page.next_cursor;
  const loadMore = () => {
    const controller = reads.current;
    if (!pageCurrent || !nextCursor || more === "loading" || !controller ||
      controller.signal.aborted || moreReading.current === controller) return;
    moreReading.current = controller;
    setMore("loading");
    fetchExplore(reading, predicates, { cursor: nextCursor, modality }, controller.signal)
      .then((next) => {
        if (controller.signal.aborted) return;
        const shown = new Set(results.page.items.map((item) => item.record_id));
        const items = [...results.page.items, ...next.items.filter((item) => !shown.has(item.record_id))];
        setResults({ ...results, page: { ...next, items } });
        setMore("idle");
      })
      .catch((e) => {
        if (controller.signal.aborted) return;
        if (invalidatesExplorer(e)) return reportError(e);
        setMore("error");
      })
      .finally(() => {
        if (moreReading.current === controller) moreReading.current = null;
      });
  };

  const current = matches?.scope === scope ? matches : null;
  const foundStatus = current?.blobId !== blobId || current?.attempt !== attempt
    ? "loading" : current.error !== undefined ? "error" : "ready";
  return {
    listKey, pageCurrent, page: results?.page ?? null, lead: pageCurrent ? results.lead : undefined,
    parallel, currentStrip: parallel && strip?.key === listKey ? strip : null,
    status, refining, error, retryList, more, nextCursor, loadMore,
    found: current?.data, foundError: current?.error, foundStatus,
  };
}
