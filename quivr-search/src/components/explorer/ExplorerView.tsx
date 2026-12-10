import { lazy, memo, Suspense, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { Camera, ChartBar, Image as ImageIcon, MagnifyingGlass, UploadSimple, Waveform, X } from "@phosphor-icons/react";
import { APIError } from "../../lib/search";
import {
  COMMON_TYPES,
  corpusNames,
  exclusionNotice,
  fieldLabel,
  type Corpus,
  type Exclusion,
  type Field,
} from "../../lib/corpora";
import {
  ageLabel,
  countLabel,
  estimateLabel,
  explorerProfiles,
  fetchExplore,
  formatTimingDetail,
  predicatesOf,
  preserveStageLead,
  rangeLabel,
  readState,
  reconcileExplorePage,
  searchTimingMs,
  streamExplore,
  TIMELINE_FIELD,
  valueLabel,
  writeState,
  type ExploreItem,
  type ExplorePage,
  type ExploreStage,
  type ExplorerState,
  type Modality,
  type PageLead,
  type Range,
} from "../../lib/explore";
import { recentExplore } from "../../lib/recordCache";
import type { SearchProfile } from "../../types";
import type { AgentHandoff, CitationAnchor } from "../../lib/agent";
import { AgentIcon } from "../RailIcons";
import {
  formatImageTiming,
  searchImages,
  type ImageItem,
  type ImagesSearchResponse,
} from "../../lib/images";
import { EmptyState, Notice } from "../ui";
import { PhotoGrid as ImageGrid, PhotoSkeleton } from "../images/PhotoGrid";
import { IMAGE_ACCEPT, useVisualQuery, type VisualQuery } from "../images/useVisualQuery";
import { FacetColumn, FIRST } from "./Facets";
import { Preview } from "./Preview";
import { useFacetCounts, useNow } from "./useFacetCounts";
import { byDate, dateOf, WireList, WireSkeleton } from "./WireList";
import "../../explorer.css";

// Loaded when first shown: the full page of a document, the timeline once
// opened, the image viewer and the import form.
const RecordPage = lazy(() => import("./RecordPage").then((m) => ({ default: m.RecordPage })));
const Timeline = lazy(() => import("./Timeline").then((m) => ({ default: m.Timeline })));
const ImageLightbox = lazy(() =>
  import("../images/ImageLightbox").then((m) => ({ default: m.ImageLightbox })),
);
const UploadImage = lazy(() => import("../UploadImage").then((m) => ({ default: m.UploadImage })));
// "Tous", as the facade reads it: every corpus the demo reads (explore.mjs).
const EVERY_CORPUS = ["*"];
// Audio, loaded once its mode is picked: the recordings, the player, the import.
const AudioResults = lazy(() => import("../audio/AudioResults").then((m) => ({ default: m.AudioResults })));
const AudioPlayer = lazy(() => import("../audio/AudioPlayer").then((m) => ({ default: m.AudioPlayer })));
const UploadAudio = lazy(() => import("../UploadAudio").then((m) => ({ default: m.UploadAudio })));

// Below this width the page is one column and a row opens its document.
const NARROW = "(max-width: 1099px)";
const SEARCH_DELAY_MS = 180;
const PhotoGrid = memo(ImageGrid);

// The modes of the switcher: texts and images together, images alone in the
// gallery, texts alone, recordings with their transcripts.
const MODALITIES = [
  ["all", "Tout", "Textes et images en parallèle"],
  ["image", "Images", "Images seules, en galerie"],
  ["text", "Textes", "Textes seuls"],
  ["audio", "Audio", "Enregistrements, cherchables dans leur transcription"],
] as const;
const SEARCH_PROFILES = [
  ["fast", "Rapide", "Recherche hybride sans reclassement"],
  ["deep", "Approfondie", "Recherche avec reclassement des résultats"],
] as const;
// How many results a search by image shows.
const VISUAL_LIMIT = 48;
const PARALLEL_MODALITIES = ["text", "image"] as const;
const IMAGE_STRIP_LIMIT = 16;
const EMPTY_ITEMS: ExploreItem[] = [];
// The common fields after the first ones, offered under "Autres champs".
const REST = COMMON_TYPES.map(([name]) => name).filter((name) => name !== TIMELINE_FIELD && !FIRST.includes(name));

/** A document with an image, as the gallery and its viewer show it. */
const asImage = (item: ExploreItem): ImageItem | null =>
  item.media
    ? {
        record_id: item.record_id,
        version_id: item.version_id,
        corpus_id: item.corpus_id || "",
        headline: item.title || "Sans titre",
        caption: item.excerpt || "",
        source: String(item.metadata?.["metadata.source"]?.[0] || ""),
        created_at: dateOf(item) || null,
        media: item.media,
        ...(item.score !== undefined ? { score: item.score } : {}),
        ...(item.modality ? { modality: item.modality } : {}),
      }
    : null;

const narrowQuery = () => window.matchMedia(NARROW);
const subscribeNarrow = (change: () => void) => {
  const query = narrowQuery();
  query.addEventListener("change", change);
  return () => query.removeEventListener("change", change);
};

/**
 * The Explorer (THE-1171, THE-1204), the tab after the Fil: every corpus
 * the demo reads, texts and images alike. On top, one search, by words or
 * by an image, then the mode (Tout, Images, Textes), the corpora and the timeline,
 * folded until asked for. Texts read in three columns: the facets with their
 * counts, the wire list, the preview of the document selected. Images, and
 * any search by image, show as a gallery with its viewer. The address keeps
 * the whole view, and a document opens on its own page.
 */
export function ExplorerView({
  corpus,
  corpora,
  corporaRead,
  profiles,
  picked,
  all: allPicked,
  onPicked,
  record,
  onRecord,
  onReady,
  initial,
  onState,
  notify,
  onUnauthorized,
  onAskAgent,
  recordAnchor,
}: {
  /** The demo corpus, where an image imported goes. */
  corpus: string;
  corpora: Corpus[];
  /** Whether the corpora were read, or could not be. */
  corporaRead: boolean;
  profiles: SearchProfile[] | undefined;
  /** The corpora read; none until "Tous" knows them. */
  picked: string[];
  /** Whether "Tous" is picked: every corpus. */
  all: boolean;
  /** The corpora picked; none for "Tous". */
  onPicked: (ids: string[]) => void;
  record: string | null;
  onRecord: (id: string | null) => void;
  onReady: () => void;
  /** The address the view starts from. */
  initial: string;
  /** The view's own part of the address, on each change. */
  onState: (params: string) => void;
  notify: (text: string) => void;
  onUnauthorized: () => void;
  /** Hands the search and its filters to the Agent, when the facade serves it. */
  onAskAgent?: (handoff: AgentHandoff) => void;
  /** A citation the Agent opened here: its Record shows the cited Version and passage. */
  recordAnchor?: CitationAnchor | null;
}) {
  const [state, setState] = useState<ExplorerState>(() => readState(new URLSearchParams(initial)));
  const [searchReset, setSearchReset] = useState(0);
  const [page, setPage] = useState<ExplorePage | null>(null);
  const [pageKey, setPageKey] = useState("");
  const [imageStrip, setImageStrip] = useState<{ key: string; page?: ExplorePage; elapsedMs?: number } | null>(null);
  const [status, setStatus] = useState<"loading" | "ready" | "error">("loading");
  const [refining, setRefining] = useState(false);
  const [error, setError] = useState("");
  const [more, setMore] = useState<"idle" | "loading" | "error">("idle");
  // With nothing selected, the preview shows the list's first row as first
  // drawn, by date and by rank: a later page putting a newer row on top
  // does not move it.
  const [lead, setLead] = useState<{ key: string; byDate?: string; byRank?: string } | null>(null);
  const [attempt, setAttempt] = useState(0);
  // Whether the other common fields were opened: they are counted then.
  const [moreOpen, setMoreOpen] = useState(false);
  // The timeline stays folded, and uncounted, until opened, unless the
  // address picks a period.
  const [timelineOpen, setTimelineOpen] = useState(() => !!(state.range || state.window));
  // The facets column, folded away on request on a desktop.
  const [facetsOpen, setFacetsOpen] = useState(true);
  const [viewer, setViewer] = useState<number | null>(null);
  const [importing, setImporting] = useState(false);
  const [importingAudio, setImportingAudio] = useState(false);
  // The recording open in the player, and where it starts.
  const [listening, setListening] = useState<{ item: ExploreItem; startMs: number } | null>(null);
  const narrow = useSyncExternalStore(subscribeNarrow, () => narrowQuery().matches);
  const [listOpened, setListOpened] = useState(!record);
  const listActive = listOpened || !record;
  useEffect(() => {
    if (!record) setListOpened(true);
  }, [record]);
  useEffect(() => {
    if (record || status !== "loading") onReady();
  }, [record, status, onReady]);
  // A search by image replaces the search by words.
  const dropText = useCallback(() => {
    setSearchReset((n) => n + 1);
    setState((s) =>
      s.q ? { ...s, q: "", selected: null, sort: "relevance" } : s,
    );
  }, []);
  // What each read names: "Tous" asks the facade for every corpus it reads
  // (?corpora=*), so a cold Explorer lists and counts at once instead of
  // waiting for the corpora, and their arrival asks for nothing again.
  const reading = useMemo(() => (allPicked ? EVERY_CORPUS : picked), [allPicked, picked]);
  const single = picked.length === 1 ? corpora.find((c) => c.corpus_id === picked[0]) : undefined;
  const image = useVisualQuery({
    corpus: single?.corpus_id || corpus,
    disabled: importing || viewer !== null,
    onStart: dropText,
    onUnauthorized,
  });
  const visual = image.visual;
  const profileModes = profiles && explorerProfiles(profiles);
  const defaultMode = profileModes?.defaultMode;
  const selectedMode = state.profile ?? defaultMode;
  // With no explicit choice, use the engine's configured default.
  const profile = state.q && state.profile ? profileModes?.targets[state.profile] : undefined;

  useEffect(() => {
    if (profiles && !profileModes && state.profile)
      setState((s) => ({ ...s, profile: undefined }));
  }, [profiles, profileModes, state.profile]);
  useEffect(() => onState(writeState(state, defaultMode).toString()), [state, defaultMode, onState]);
  // Another corpus picked starts the list again, with nothing selected.
  const corporaShown = useRef(reading.join(","));
  useEffect(() => {
    if (corporaShown.current === reading.join(",")) return;
    corporaShown.current = reading.join(",");
    setState((s) => (s.selected ? { ...s, selected: null } : s));
  }, [reading]);
  const clearVisual = image.clear;
  const showedVisual = useRef(!!visual);
  useEffect(() => {
    if (showedVisual.current === !!visual) return;
    showedVisual.current = !!visual;
    recentExplore.clear();
  }, [visual]);
  const commitQuery = useCallback((q: string) => {
    if (q) clearVisual();
    setState((s) =>
      s.q === q
        ? s
        : { ...s, q, selected: null, sort: q ? s.sort : "relevance" },
    );
  }, [clearVisual]);

  // Every field of the corpora read, for its type: the picked corpora's
  // first, so a name two corpora share takes the type of the one browsed.
  const types = useMemo(() => {
    // The common fields' types are known before the corpora are read.
    const out = new Map<string, Field["type"]>(COMMON_TYPES);
    const order = [...corpora].sort(
      (a, b) => Number(!picked.includes(a.corpus_id)) - Number(!picked.includes(b.corpus_id)),
    );
    const own = new Set<string>();
    for (const c of order)
      for (const f of [...c.common, ...c.own])
        if (!own.has(f.name)) {
          own.add(f.name);
          out.set(f.name, f.type);
        }
    return out;
  }, [corpora, picked]);
  // Once the corpora are read, a field none of them declares leaves the
  // address: a shared link naming one filters nothing.
  useEffect(() => {
    if (!corpora.length) return;
    const unknown = Object.keys(state.selection).filter((field) => !types.has(field));
    if (!unknown.length) return;
    setState((s) => {
      const selection = { ...s.selection };
      for (const field of unknown) delete selection[field];
      return { ...s, selection };
    });
  }, [corpora, types, state.selection]);
  const modality: Modality =
    state.modality === "image" || state.modality === "text" || state.modality === "audio" ? state.modality : "all";
  const predicates = useMemo(
    () => predicatesOf(state.selection, types, state.range),
    [state.selection, state.range, types],
  );
  // Images, or any search by image, show as a gallery.
  const gallery = modality === "image" || !!visual;
  // Recordings show as cards that open the player; a search by image leaves them.
  const audioMode = modality === "audio" && !visual;
  const parallel = modality === "all" && !!state.q && !visual;
  const progressive = Boolean(
    state.q && profileModes && selectedMode === "deep" && !visual && (modality === "text" || parallel),
  );
  const textOnly = picked.length > 0 && picked.every((id) => corpora.some((corpus) =>
    corpus.corpus_id === id && corpus.has_images === false &&
    (corpus.has_images_until === undefined || Date.now() < corpus.has_images_until),
  ));
  const listKey = JSON.stringify([reading, predicates, state.q, modality, profile]);
  // Track rows explicitly clicked during the current list so deep rerank keeps the user's pick.
  const pickedRow = useRef<{ key: string; id: string } | null>(null);
  // The list's current reads: a filter or corpus change aborts the page of
  // "more" still on its way, which belongs to the list it leaves.
  const reads = useRef<AbortController | null>(null);
  const moreReading = useRef<AbortController | null>(null);
  // The list's own scroll, on a desktop.
  const scroller = useRef<HTMLDivElement>(null);
  const listBox = useRef<HTMLElement>(null);
  const listPosition = useRef<{ window: number; list: number; focused: HTMLElement | null }>(null);
  // Pixel-locks the visible row when progressive SSE deep reranking updates a scrolled list.
  const scrollAnchor = useRef<{ recordId: string; offsetTop: number } | null>(null);
  const openRecord = useCallback((id: string) => {
    listPosition.current = {
      window: window.scrollY,
      list: (scroller.current || listBox.current)?.scrollTop || 0,
      focused: document.activeElement instanceof HTMLElement ? document.activeElement : null,
    };
    onRecord(id);
  }, [onRecord]);
  const closeRecord = useCallback(() => onRecord(null), [onRecord]);
  const playAudio = useCallback((item: ExploreItem, startMs: number) => setListening({ item, startMs }), []);
  useLayoutEffect(() => {
    if (record) {
      window.scrollTo(0, 0);
      return;
    }
    const old = listPosition.current;
    if (!old) return;
    listPosition.current = null;
    (scroller.current || listBox.current)?.scrollTo({ top: old.list });
    window.scrollTo(0, old.window);
    old.focused?.focus({ preventScroll: true });
  }, [record]);
  // Filters restored from the address wait for the fields' types, unless
  // the corpora could not be read.
  const typed = (corporaRead || !Object.keys(state.selection).length) && reading.length > 0;
  // The fields counted, each on its own and fast first, never holding the
  // list back: the timeline once opened; for texts, the first common
  // fields, a corpus's own when it is picked alone, the others once opened
  // or filtered on. The gallery counts no text field.
  const ownSchema = single?.own;
  const own = useMemo(() => (ownSchema || []).map((f) => f.name), [ownSchema]);
  const countedFields = [
    ...(timelineOpen ? [TIMELINE_FIELD] : []),
    ...(gallery || audioMode
      ? []
      : [...FIRST, ...own, ...(moreOpen || REST.some((name) => state.selection[name]?.length) ? REST : [])]),
  ];
  const { counts, retry: retryCounts } = useFacetCounts({
    corpora: reading,
    predicates,
    window: state.window,
    modality,
    fields: countedFields,
    enabled: listActive && typed && !visual,
    paused: Boolean(state.q && status === "loading"),
    onUnauthorized,
  });

  // A search by image: its own results, from the image search.
  const [found, setFound] = useState<ImagesSearchResponse | null>(null);
  const [foundStatus, setFoundStatus] = useState<"loading" | "ready" | "error">("loading");
  const [foundError, setFoundError] = useState("");
  const blobId = visual?.blobId || "";
  const scope = allPicked ? "" : picked.join(",");
  useEffect(() => {
    if (!blobId) return;
    const controller = new AbortController();
    setFoundStatus("loading");
    setViewer(null);
    searchImages(
      { query_blob_id: blobId, ...(scope ? { corpora: scope.split(",") } : {}), limit: VISUAL_LIMIT },
      controller.signal,
    )
      .then((data) => {
        setFound(data);
        setFoundStatus("ready");
        listBox.current?.scrollTo({ top: 0 });
      })
      .catch((e) => {
        if (controller.signal.aborted) return;
        if (e instanceof APIError && e.status === 401) return onUnauthorized();
        setFoundError(e instanceof APIError ? e.message : "Les images ne s’affichent pas.");
        setFoundStatus("error");
      });
    return () => controller.abort();
  }, [blobId, scope, attempt, onUnauthorized]);

  const searchingByImage = !!visual;
  const waitingForProfile = !!(state.q && state.profile && !profiles);
  useEffect(() => {
    if (!listActive || !typed || searchingByImage || waitingForProfile) return;
    const controller = new AbortController();
    reads.current = controller;
    near.current = false;
    const signal = controller.signal;
    const show = (
      data: ExplorePage,
      first: PageLead,
      { resetScroll = true } = {},
    ) => {
      setPage(data);
      setPageKey(listKey);
      setLead((prev) =>
        prev && prev.key === listKey && prev.byDate === first.byDate && prev.byRank === first.byRank
          ? prev
          : { key: listKey, ...first },
      );
      setStatus("ready");
      if (!resetScroll) return;
      scrollAnchor.current = null;
      // A different result list starts at the top.
      (gallery || audioMode ? listBox.current : scroller.current)?.scrollTo({ top: 0 });
      if (listBox.current && listBox.current.getBoundingClientRect().top < 0)
        listBox.current.scrollIntoView({ block: "start" });
    };
    const leadOf = (data: ExplorePage): PageLead => ({
      byDate: byDate(data.items)[0]?.record_id,
      byRank: data.items[0]?.record_id,
    });
    const captureScrollAnchor = () => {
      const container = scroller.current;
      if (!container || container.scrollTop <= 0) {
        scrollAnchor.current = null;
        return;
      }
      const containerRect = container.getBoundingClientRect();
      const selectedRow = container.querySelector<HTMLElement>('[role="option"][aria-selected="true"]');
      if (selectedRow) {
        const rect = selectedRow.getBoundingClientRect();
        if (rect.bottom > containerRect.top && rect.top < containerRect.bottom) {
          const recordId = selectedRow.dataset.record;
          if (recordId) {
            scrollAnchor.current = { recordId, offsetTop: rect.top - containerRect.top };
            return;
          }
        }
      }
      const stickyTop = containerRect.top + 30;
      for (const row of container.querySelectorAll<HTMLElement>('[role="option"][data-record]')) {
        const rect = row.getBoundingClientRect();
        if (rect.bottom > stickyTop) {
          const recordId = row.dataset.record;
          if (recordId) scrollAnchor.current = { recordId, offsetTop: rect.top - containerRect.top };
          return;
        }
      }
      scrollAnchor.current = null;
    };

    // Synchronous cache fast path: avoid a 1-frame loading flicker or image-strip teardown.
    const cached = recentExplore.get(listKey);
    if (cached) {
      setRefining(false);
      setMore("idle");
      setViewer(null);
      show(cached.page, cached.lead);
      setImageStrip(cached.parallel ? { key: listKey, ...cached.parallel } : null);
      return () => controller.abort();
    }

    setStatus("loading");
    setRefining(false);
    setMore("idle");
    setViewer(null);
    setImageStrip(null);
    const showError = (e: unknown) => {
      if (signal.aborted) return;
      setRefining(false);
      if (e instanceof APIError && e.status === 401) {
        controller.abort();
        return onUnauthorized();
      }
      setError(e instanceof APIError ? e.message : "Les documents ne s’affichent pas.");
      setStatus("error");
    };
    const keyFor = (mode: Modality) =>
      JSON.stringify([reading, predicates, state.q, mode, profile]);
    const loadText = async (textModality: Modality): Promise<{ page: ExplorePage; cacheable: boolean }> => {
      if (!progressive) {
        const data = await fetchExplore(reading, predicates, { q: state.q, modality: textModality, profile }, signal);
        signal.throwIfAborted();
        show(data, leadOf(data));
        return { page: data, cacheable: true };
      }
      let painted = false;
      let lastStage: ExploreStage | null = null;
      let lastStagePage: ExplorePage | null = null;
      let lastStageLead: PageLead | null = null;
      try {
        const data = await streamExplore(
          reading,
          predicates,
          { q: state.q, modality: textModality, profile },
          {
            onStage(stage, stagePage) {
              if (signal.aborted) return;
              const firstPaint = !painted;
              const reconciled = firstPaint ? stagePage : reconcileExplorePage(lastStagePage, stagePage);
              const nextLead = leadOf(reconciled);
              const activeLead = firstPaint ? nextLead : preserveStageLead(lastStageLead, nextLead, reconciled.items);
              if (!firstPaint && reconciled.items !== lastStagePage?.items) captureScrollAnchor();
              painted = true;
              lastStage = stage;
              lastStagePage = reconciled;
              lastStageLead = activeLead;
              show(reconciled, activeLead, { resetScroll: firstPaint });
              setRefining(stage === "fast");
            },
          },
          signal,
        );
        signal.throwIfAborted();
        const finalPage = lastStagePage ?? data;
        if (!painted) show(finalPage, leadOf(finalPage));
        // Only cache final deep (or non-SSE fallback) results under the deep key; never pin degraded fast.
        return { page: finalPage, cacheable: lastStage !== "fast" };
      } finally {
        if (!signal.aborted) setRefining(false);
      }
    };
    Promise.resolve().then(async () => {
      signal.throwIfAborted();
      if (!parallel) {
        const { page: data, cacheable } = await loadText(modality);
        if (signal.aborted) return;
        const first = leadOf(data);
        if (cacheable) recentExplore.set(listKey, { page: data, lead: first });
        return;
      }
      const started = performance.now();
      // Render each workspace as soon as its own search settles.
      const modes = textOnly ? PARALLEL_MODALITIES.slice(0, 1) : PARALLEL_MODALITIES;
      const settled = await Promise.allSettled(modes.map(async (mode) => {
        try {
          if (mode === "text") return await loadText("text");
          const data = await fetchExplore(reading, predicates, {
            q: state.q,
            modality: "image",
            limit: IMAGE_STRIP_LIMIT,
            profile: profileModes?.targets.fast,
          }, signal);
          signal.throwIfAborted();
          setImageStrip({ key: listKey, page: data });
          return { page: data, cacheable: true };
        } catch (e) {
          if (mode === "text" || (e instanceof APIError && e.status === 401)) showError(e);
          if (mode === "image" && !signal.aborted) setImageStrip({ key: listKey });
          throw e;
        }
      }));
      if (signal.aborted) return;
      const results = new Map(modes.map((mode, index) => [mode, settled[index]]));
      const text = results.get("text");
      const images = results.get("image");
      const elapsedMs = Math.round(performance.now() - started);
      const strip = { page: images?.status === "fulfilled" ? images.value.page : undefined, elapsedMs };
      setImageStrip({ key: listKey, ...strip });
      if (text?.status === "fulfilled" && (!images || images.status === "fulfilled")) {
        const textPage = text.value.page;
        const textLead = leadOf(textPage);
        if (text.value.cacheable) {
          recentExplore.set(listKey, { page: textPage, lead: textLead, parallel: strip });
          recentExplore.set(keyFor("text"), { page: textPage, lead: textLead });
        }
        if (
          images?.status === "fulfilled" &&
          !images.value.page.bounded &&
          images.value.page.items.length < IMAGE_STRIP_LIMIT
        )
          recentExplore.set(keyFor("image"), { page: images.value.page, lead: leadOf(images.value.page) });
      }
    }).catch(showError);
    return () => controller.abort();
    // The key holds the corpora, predicates, query, modality and search profile.
    // Hints arriving from the background counts read apply to the next search.
  }, [listKey, attempt, listActive, typed, searchingByImage, waitingForProfile, onUnauthorized]);

  const pageCurrent = pageKey === listKey;
  // The facade returns one bounded set of search hits. Cursors belong to browsing.
  const nextCursor = state.q ? undefined : page?.next_cursor;
  const loadMore = () => {
    const controller = reads.current;
    if (!pageCurrent || !page || !nextCursor || more === "loading" || !controller || moreReading.current === controller) return;
    moreReading.current = controller;
    setMore("loading");
    fetchExplore(reading, predicates, { cursor: nextCursor, modality }, controller.signal)
      .then((next) => {
        if (controller.signal.aborted) return;
        const shown = new Set(page.items.map((item) => item.record_id));
        const combined = { ...next, items: [...page.items, ...next.items.filter((item) => !shown.has(item.record_id))] };
        setPage(combined);
        setMore("idle");
      })
      .catch((e) => {
        if (controller.signal.aborted) return;
        if (e instanceof APIError && e.status === 401) return onUnauthorized();
        setMore("error");
      })
      .finally(() => {
        if (moreReading.current === controller) moreReading.current = null;
      });
  };

  // The corpora that do not fit scroll sideways, the edge faded while some
  // remain hidden past it.
  const switchRef = useRef<HTMLDivElement>(null);
  const [switchOverflow, setSwitchOverflow] = useState(false);
  useEffect(() => {
    const element = switchRef.current;
    if (!element) return;
    const measure = () =>
      setSwitchOverflow(element.scrollLeft + element.clientWidth < element.scrollWidth - 1);
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    element.addEventListener("scroll", measure, { passive: true });
    return () => {
      observer.disconnect();
      element.removeEventListener("scroll", measure);
    };
  }, [narrow, corpora, listActive]);

  // The next page loads as the end of the list comes near, the button
  // staying as a fallback; a failed page waits for its "Réessayer". Only
  // coming near loads: rows a page puts back above the reader (by date)
  // leave the end in sight, and must not chain page after page unasked.
  const sentinel = useRef<HTMLDivElement>(null);
  const near = useRef(false);
  const loadNext = useRef(loadMore);
  loadNext.current = loadMore;
  const hasMore = !record && pageCurrent && !!nextCursor && more === "idle" && status === "ready" && !visual;
  useEffect(() => {
    const target = sentinel.current;
    if (!hasMore || !target) return;
    const observer = new IntersectionObserver(
      (entries) => {
        const now = entries.some((e) => e.isIntersecting);
        if (now && !near.current) loadNext.current();
        near.current = now;
      },
      // On a narrow screen the page scrolls; on desktop the list or gallery scrolls itself.
      { root: narrow ? null : gallery || audioMode ? listBox.current : scroller.current, rootMargin: "0px 0px 600px 0px" },
    );
    observer.observe(target);
    return () => observer.disconnect();
  }, [hasMore, narrow, gallery, audioMode, page]);

  // A filter change starts the list again, with nothing selected.
  const filter = useCallback((change: (s: ExplorerState) => Partial<ExplorerState>) => {
    setState((s) => ({ ...s, ...change(s), selected: null }));
  }, []);
  // Stable, so selecting a document does not draw the filters column again.
  const toggle = useCallback((field: string, value: string) =>
    filter((s) => {
      const values = s.selection[field] || [];
      const next = values.includes(value) ? values.filter((v) => v !== value) : [...values, value];
      const selection = { ...s.selection, [field]: next };
      if (!next.length) delete selection[field];
      return { selection };
    }), [filter]);
  // A corpus's own date picks one period, or none.
  const pickPeriod = useCallback((field: string, period: string | undefined) =>
    filter((s) => {
      const selection = { ...s.selection, [field]: period ? [period] : [] };
      if (!period) delete selection[field];
      return { selection };
    }), [filter]);
  const openMore = useCallback(() => setMoreOpen(true), []);
  const setRange = useCallback((range: Range | undefined) => filter(() => ({ range })), [filter]);
  const setWindow = useCallback((window: Range | undefined) => setState((s) => ({ ...s, window })), []);
  const setModality = (next: Modality) => {
    // Another mode leaves a search by image.
    if (visual) image.clear();
    filter(() => ({
      modality: next === "all" ? undefined : next,
      sort: "relevance",
    }));
  };
  const clearAll = () => filter(() => ({ selection: {}, range: undefined, window: undefined }));
  // On a narrow screen there is no preview: a click opens the document.
  const select = useCallback((id: string, by: "click" | "key") => {
    if (narrow && by === "click") openRecord(id);
    else {
      pickedRow.current = { key: listKey, id };
      setState((s) => s.selected === id ? s : { ...s, selected: id });
    }
  }, [narrow, openRecord, listKey]);

  // Each row names its corpus: one lookup, not a scan of every corpus.
  const corpusById = useMemo(() => new Map(corpora.map((c) => [c.corpus_id, c])), [corpora]);
  const nameOf = useCallback((id?: string) => (id && corpusById.get(id)?.name) || id || "", [corpusById]);
  const corpusOf = useCallback((item: ExploreItem) => picked.length > 1 ? nameOf(item.corpus_id) : "", [picked.length, nameOf]);
  const all = allPicked || (corpora.length > 0 && corpora.every((c) => picked.includes(c.corpus_id)));
  // How many documents the corpora picked hold, once each is counted.
  const counted = corpora.filter((c) => picked.includes(c.corpus_id));
  const documents =
    counted.length === new Set(picked).size && counted.every((c) => c.documents !== undefined)
      ? counted.reduce((n, c) => n + c.documents!, 0)
      : undefined;
  // The timeline's counts, and its total, for the filters shown.
  const timelineCount = counts.get(TIMELINE_FIELD);
  const fresh = timelineCount?.current ? timelineCount : undefined;
  // Whether the count says how old it is: the only age shown outside the timeline.
  const ageShown =
    !visual && !gallery && modality === "all" && !state.q &&
    !(!predicates.length && documents !== undefined) &&
    fresh?.total !== undefined && !!fresh.as_of;
  // Ages shown here and in the timeline are read again together, and only
  // while one of them is on screen.
  const now = useNow(!!fresh?.as_of && ((timelineOpen && !visual) || ageShown));
  // Only filters the requests carry show as active: a field of unknown type is not.
  const picks = Object.entries(state.selection)
    .filter(([field]) => types.has(field))
    .flatMap(([field, values]) => values.map((value) => ({ field, value })));
  // The mode is not a filter: it shows as the switcher's choice.
  const active = picks.length + (state.range ? 1 : 0);
  // The corpora left out, as the list and the common fields' counts of the
  // same filters report them.
  const listExcluded = status === "ready" && pageCurrent ? page?.excluded_corpora : undefined;
  const excluded = useMemo(() => mergeExclusions([
    ...(listExcluded || []),
    ...[...counts]
      .filter(([field, count]) => field.startsWith("metadata.") && count.current)
      .flatMap(([, count]) => count.excluded_corpora || []),
  ]), [listExcluded, counts]);
  const timeline = timelineCount?.fields?.[0];
  // Browsing, or a search sorted by date, groups rows by day; a search otherwise keeps its rank.
  const byDay = !state.q || state.sort !== "relevance";
  const workspacePage = page;
  const workspaceItems = workspacePage?.items;
  const items = useMemo(
    () => (byDay ? byDate(workspaceItems || EMPTY_ITEMS) : workspaceItems || EMPTY_ITEMS),
    [workspaceItems, byDay],
  );
  useLayoutEffect(() => {
    const anchor = scrollAnchor.current;
    const container = scroller.current;
    if (!anchor || !container) return;
    scrollAnchor.current = null;
    const target = container.querySelector<HTMLElement>(`[role="option"][data-record="${CSS.escape(anchor.recordId)}"]`);
    if (!target) return;
    const zoom = parseFloat(getComputedStyle(document.documentElement).zoom) || 1;
    const delta = target.getBoundingClientRect().top - container.getBoundingClientRect().top - anchor.offsetTop;
    if (Math.abs(delta) >= 1) container.scrollTop += delta / zoom;
  }, [items]);
  const first = lead?.key === listKey ? (byDay ? lead.byDate : lead.byRank) : undefined;
  const userPickedHere = !!state.selected && pickedRow.current?.key === listKey && pickedRow.current.id === state.selected;
  const previewed = parallel && !userPickedHere && !items.some((item) => item.record_id === state.selected)
    ? first || null
    : state.selected || first || items[0]?.record_id || null;
  const previewItem = items.find((item) => item.record_id === previewed);
  const currentStrip = parallel && imageStrip?.key === listKey ? imageStrip : null;
  const photoPage = parallel ? currentStrip?.page : page;
  const galleryItems = useMemo(() => {
    const raw = workspaceItems || EMPTY_ITEMS;
    if (!state.q || state.sort === "recent") return byDate(raw);
    return raw;
  }, [workspaceItems, state.q, state.sort]);
  // The viewer follows the gallery or the rail, in the same order as its cards.
  const photos = useMemo(
    () => (visual ? found?.items || [] : (parallel ? photoPage?.items || [] : galleryItems).map(asImage).filter((i): i is ImageItem => !!i)),
    [visual, found, parallel, photoPage, galleryItems],
  );
  const stripLoading = parallel && !textOnly && !currentStrip && typed && !waitingForProfile;
  const visualReady = !!visual && !!blobId && foundStatus === "ready" && !!found;
  const timingMs = visual
    ? undefined
    : parallel ? currentStrip?.elapsedMs
    : state.q && status === "ready" ? searchTimingMs(page?.timing) : undefined;
  const timingText = visualReady
    ? formatImageTiming(found!.timing, found!.mode)
    : timingMs !== undefined ? `${countLabel(timingMs)} ms` : "";
  const timingDetail = visualReady
    ? formatTimingDetail(found!.timing?.phases)
    : parallel && timingMs !== undefined
      ? [
          "Durée des recherches en parallèle",
          ...([["Textes", workspacePage], ["Images", currentStrip?.page]] as const).flatMap(([label, result]) => {
            const detail = formatTimingDetail(result?.timing);
            return detail ? [`${label} : ${detail}`] : [];
          }),
        ].join("\n")
    : timingMs !== undefined ? formatTimingDetail(page?.timing) : "";
  const noun = (n: number, word: string) => `${word}${n > 1 ? "s" : ""}`;
  const shown = gallery ? photos.length : items.length;
  const unit = gallery ? "image" : audioMode ? "enregistrement" : "document";
  const count = visual
    ? visualReady
      ? `${countLabel(found!.total)} ${noun(found!.total, "image")} ${noun(found!.total, "similaire")}`
      : ""
    : state.q
      ? status === "ready" && workspacePage
        ? workspacePage.bounded
          ? `${countLabel(shown)} ${noun(shown, "premier")} ${noun(shown, "résultat")}`
          : `${countLabel(shown)} ${noun(shown, "résultat")}`
        : ""
      : !predicates.length && modality === "all" && documents !== undefined
        ? `${countLabel(documents)} ${noun(documents, "document")}`
        : fresh?.total !== undefined && !gallery && modality === "all"
          ? // Counts go by publication date: without a range, undated documents are not counted.
            `${estimateLabel(fresh.total, fresh.approximate)} ${noun(fresh.total, "document")}${state.range ? "" : fresh.total > 1 ? " datés" : " daté"}${fresh.as_of && ageLabel(fresh.as_of, now) ? `, comptés ${ageLabel(fresh.as_of, now)}` : ""}`
          : status === "ready" && page
            ? // What is loaded, and more to come.
              `${countLabel(shown)}${nextCursor ? "+" : ""} ${noun(shown, unit)}`
            : "";
  // Corpora the gallery leaves out, said quietly: a corpus of texts alone has no image to show.
  // Both explore.mjs (fields: [], reason: "modality_filter_unavailable") and images.mjs (fields: ["modality"])
  // signal modality-only exclusions; operational reasons (filter_too_broad, unavailable, etc.) keep exclusionNotice.
  const galleryExcluded = gallery ? (visual ? found?.excluded_corpora || [] : page?.excluded_corpora || []) : [];
  const galleryNote = galleryExcluded.length
    ? galleryExcluded.every((e) =>
        e.fields.length ? e.fields.every((f) => f === "modality") : !e.reason || e.reason === "modality_filter_unavailable",
      )
      ? `${galleryExcluded.length > 1 ? "Sans images ici" : "Sans image ici"} : ${corpusNames(galleryExcluded.map((e) => e.corpus_id), corpora)}.`
      : exclusionNotice(galleryExcluded, corpora)
    : "";

  const facetColumn = (
    <FacetColumn
      counts={counts}
      own={own}
      rest={REST}
      more={countedFields.includes(REST[0])}
      onMore={openMore}
      onRetry={retryCounts}
      single={single}
      excluded={excluded}
      corpora={corpora}
      selection={state.selection}
      onToggle={toggle}
      onPick={pickPeriod}
    />
  );

  const switcher = corpora.length > 1 && (
    <div
      className="explorer-switch"
      role="group"
      aria-label="Corpus"
      ref={switchRef}
      data-overflow={switchOverflow || undefined}
    >
      <button type="button" aria-pressed={all} onClick={() => onPicked([])}>
        Tous
        {corpora.every((c) => c.documents !== undefined) && (
          <span className="explorer-switch-count">
            {countLabel(corpora.reduce((n, c) => n + (c.documents || 0), 0))}
          </span>
        )}
      </button>
      {corpora.map((c) => (
        <button
          key={c.corpus_id}
          type="button"
          aria-pressed={!all && single?.corpus_id === c.corpus_id}
          onClick={() => onPicked([c.corpus_id])}
        >
          {c.name}
          {c.documents !== undefined && <span className="explorer-switch-count">{countLabel(c.documents)}</span>}
        </button>
      ))}
    </div>
  );

  const moreButton = (
    pageCurrent && nextCursor && !visual ? (
      <div className="explorer-more" ref={sentinel}>
        {more === "error" ? (
          <>
            <p className="error-text" role="alert">
              La suite ne s’affiche pas.
            </p>
            <button type="button" className="button" onClick={loadMore}>
              Réessayer
            </button>
          </>
        ) : (
          <button type="button" className="link-button" disabled={more === "loading"} onClick={loadMore}>
            {more === "loading"
              ? "Chargement…"
              : gallery
                ? "Afficher plus d’images"
                : audioMode
                  ? "Afficher plus d’enregistrements"
                  : "Afficher plus de documents"}
          </button>
        )}
      </div>
    ) : null
  );

  const empty = (
    <EmptyState
      className="empty-state"
      icon={
        gallery ? <ImageIcon size={26} aria-hidden="true" /> : audioMode ? <Waveform size={26} aria-hidden="true" /> : undefined
      }
      title={
        visual
          ? "Aucune image similaire."
          : audioMode
            ? state.q || active
              ? "Aucun passage pour ces critères."
              : "Aucun enregistrement pour l’instant."
          : gallery
            ? state.q || active
              ? "Aucune image pour ces critères."
              : "Aucune image pour l’instant."
            : parallel && photos.length > 0
              ? "Aucun texte pour ces critères."
            : state.q || active
              ? "Aucun document pour ces critères."
              : "Aucun document pour l’instant."
      }
      actions={
        <>
          {visual && (
            <button type="button" className="button" onClick={image.clear}>
              Effacer la recherche par image
            </button>
          )}
          {!visual && state.range && (
            <button type="button" className="button" onClick={() => filter(() => ({ range: undefined, window: undefined }))}>
              Élargir la période
            </button>
          )}
          {!visual && picks.length > 0 && (
            <button type="button" className="button" onClick={() => filter(() => ({ selection: {} }))}>
              Retirer les filtres
            </button>
          )}
          {!visual && modality !== "all" && (
            <button type="button" className="button" onClick={() => setModality("all")}>
              Tous les types
            </button>
          )}
          {!visual && state.q && (
            <button type="button" className="button" onClick={dropText}>
              Effacer la recherche
            </button>
          )}
          {gallery && !visual && !state.q && !active && (
            <button type="button" className="button" onClick={() => setImporting(true)}>
              <UploadSimple size={16} aria-hidden="true" />
              Importer une image
            </button>
          )}
          {audioMode && !state.q && !active && (
            <button type="button" className="button" onClick={() => setImportingAudio(true)}>
              <UploadSimple size={16} aria-hidden="true" />
              Importer un fichier audio
            </button>
          )}
        </>
      }
    >
      {visual
        ? "Essayez une autre image de référence, ou élargissez aux autres corpus."
        : audioMode
          ? state.q || active
            ? "Essayez d’autres mots, élargissez la période ou retirez un filtre."
            : "Importez un fichier MP3, WAV, M4A, OGG, FLAC ou WebM : sa transcription le rend cherchable, passage par passage."
        : parallel && photos.length > 0
          ? "Les images trouvées sont disponibles ci-dessus."
        : state.q || active
          ? "Élargissez la période ou retirez un filtre pour voir plus de documents."
          : gallery
            ? "Importez une image JPEG, PNG ou WebP ou connectez un dossier d’images."
            : "Les documents de ce corpus apparaîtront ici dès leur arrivée."}
    </EmptyState>
  );

  const retryList = useCallback(() => {
    recentExplore.clear();
    setAttempt((n) => n + 1);
  }, []);

  // The gallery: the search by image's results, or the documents with an image.
  const galleryStatus = visual ? (blobId ? foundStatus : "loading") : status;
  const galleryBody =
    galleryStatus === "error" ? (
      <Notice
        title="Les images ne s’affichent pas."
        onRetry={retryList}
        actions={
          visual ? (
            <button type="button" className="button" onClick={image.clear}>
              Revenir à la galerie
            </button>
          ) : undefined
        }
      >
        {visual ? foundError : error}
      </Notice>
    ) : photos.length === 0 && (galleryStatus === "loading" || (!visual && !pageCurrent)) ? (
      <PhotoSkeleton />
    ) : photos.length === 0 ? (
      !visual && nextCursor ? (
        <EmptyState
          icon={<ImageIcon size={26} aria-hidden="true" />}
          title="Aucune image sur cette page."
          actions={moreButton}
        >
          Les pages suivantes peuvent contenir des images.
        </EmptyState>
      ) : empty
    ) : (
      <div data-pending={galleryStatus === "loading" || undefined} className="explorer-rows">
        {!visual && page?.low_confidence && photos.length > 0 && (
          <Notice tone="info" title="Aucune correspondance exacte">
            Voici les images les plus proches.
          </Notice>
        )}
        <PhotoGrid
          items={photos}
          label={visual ? "Images similaires" : state.q ? "Images trouvées" : "Galerie d’images"}
          corpusName={nameOf}
          onOpen={setViewer}
          onSimilar={image.similar}
          onUnauthorized={onUnauthorized}
        />
        {moreButton ||
          (photos.length > 0 && !visual && (
            <p className="explorer-end">
              Fin de la galerie · {countLabel(photos.length)} image{photos.length > 1 ? "s" : ""}
            </p>
          ))}
      </div>
    );

  // The recordings: cards that open the player at the passage found.
  const audioBody =
    status === "error" ? (
      <Notice title="Les enregistrements ne s’affichent pas." onRetry={retryList}>
        {error}
      </Notice>
    ) : items.length === 0 && (status === "loading" || !pageCurrent) ? (
      <WireSkeleton />
    ) : items.length === 0 && !nextCursor ? (
      empty
    ) : (
      <div data-pending={status === "loading" || undefined} className="explorer-rows">
        <Suspense fallback={<WireSkeleton />}>
          <AudioResults
            items={items}
            query={state.q}
            playing={listening?.item.record_id ?? null}
            corpusOf={corpusOf}
            onPlay={playAudio}
            onOpen={openRecord}
          />
        </Suspense>
        {moreButton ||
          (items.length > 0 && (
            <p className="explorer-end">
              Fin de la liste · {countLabel(items.length)} enregistrement{items.length > 1 ? "s" : ""}
            </p>
          ))}
      </div>
    );

  const documentPage = record && (
    <main className="board explorer-board" data-record>
      <h1 className="visually-hidden">Explorer</h1>
      <Suspense fallback={<WireSkeleton rows={6} />}>
        <RecordPage
          key={record}
          id={record}
          expectedVersion={items.find((item) => item.record_id === record)?.version_id}
          version={recordAnchor?.record === record ? recordAnchor.version : undefined}
          highlight={recordAnchor?.record === record ? recordAnchor.highlight : undefined}
          onBack={closeRecord}
          onUnauthorized={onUnauthorized}
        />
      </Suspense>
    </main>
  );

  const list = listActive && (
    <main className="board explorer-board" hidden={!!record} data-gallery={gallery || undefined} {...image.drop}>
      <h1 className="visually-hidden">Explorer</h1>
      {image.dragging && (
        <div className="explorer-drop" aria-hidden="true">
          <div className="explorer-drop-card">
            <Camera size={28} aria-hidden="true" />
            <p>Déposez une image pour trouver des visuels similaires</p>
            <span>JPEG, PNG ou WebP · 10 Mo max</span>
          </div>
        </div>
      )}
      <div className="explorer">
        <header className="explorer-head">
          <div className="explorer-search-row">
            <ExplorerSearchBar
              key={searchReset}
              query={state.q}
              onCommitQuery={commitQuery}
              visual={visual}
              uploading={image.uploading}
              gallery={gallery}
              audio={audioMode}
              documents={documents}
              clearImage={clearVisual}
              searchFile={image.searchFile}
            />
            {onAskAgent && (
              <button
                type="button"
                className="button explorer-import explorer-ask-agent"
                onClick={() =>
                  onAskAgent({
                    query: state.q,
                    corpora: allPicked ? [] : picked,
                    // Kept as is, a photo scope included: the Agent says what it cannot search.
                    modality: modality === "all" ? undefined : modality,
                    predicates,
                    explorerParams: writeState(state, defaultMode).toString(),
                    labels: predicates.map((p) => {
                      if (p.field === TIMELINE_FIELD && state.range) return `Période : ${rangeLabel(state.range)}`;
                      const values = state.selection[p.field] || [];
                      if (!p.any_of) return `${fieldLabel(p.field)} : ${rangeLabel({ from: String(values[0]), to: String(values[0]) })}`;
                      return `${fieldLabel(p.field)} : ${p.any_of.map((v) => valueLabel(v, types.get(p.field), p.field)).join(", ")}`;
                    }),
                  })
                }
              >
                <AgentIcon size={16} />
                <span>Demander à l’agent</span>
              </button>
            )}
            {audioMode ? (
              <button type="button" className="button explorer-import" onClick={() => setImportingAudio(true)}>
                <UploadSimple size={16} aria-hidden="true" />
                <span>Importer un fichier audio</span>
              </button>
            ) : (
              <button type="button" className="button explorer-import" onClick={() => setImporting(true)}>
                <UploadSimple size={16} aria-hidden="true" />
                <span>Importer une image</span>
              </button>
            )}
          </div>
          {image.error && (
            <p className="explorer-note" data-tone="error" role="alert">
              <span>
                <strong>Impossible d’analyser cette image.</strong> {image.error}
              </span>
              <button type="button" className="link-button" onClick={image.dismissError}>
                Fermer
              </button>
            </p>
          )}
          <div className="explorer-controls">
            <div className="explorer-modality" role="group" aria-label="Type de contenu">
              {MODALITIES.map(([value, label, tip]) => (
                <button
                  key={value}
                  type="button"
                  title={tip}
                  aria-pressed={visual ? value === "image" : modality === value}
                  onClick={() => setModality(value)}
                >
                  {label}
                </button>
              ))}
            </div>
            {!visual && !image.uploading && profileModes && (
              <div className="explorer-modality" role="group" aria-label="Mode de recherche">
                {SEARCH_PROFILES.map(([value, label, tip]) => (
                  <button
                    key={value}
                    type="button"
                    title={tip}
                    aria-pressed={selectedMode === value}
                    onClick={() => {
                      if (selectedMode !== value) filter(() => ({ profile: value }));
                    }}
                  >
                    {label}
                  </button>
                ))}
              </div>
            )}
            {switcher}
            {!visual && (
              <button
                type="button"
                className="explorer-chrono"
                aria-expanded={timelineOpen}
                aria-controls="explorer-timeline"
                onClick={() => setTimelineOpen((open) => !open)}
              >
                <ChartBar size={14} aria-hidden="true" />
                Chronologie
              </button>
            )}
          </div>
        </header>
        {timelineOpen && !visual && (
          <div id="explorer-timeline">
            <Suspense fallback={<div className="timeline timeline-loading" aria-hidden="true" />}>
              <Timeline
                facet={timeline}
                stale={!fresh}
                approximate={timelineCount?.approximate}
                asOf={fresh?.as_of}
                error={timelineCount?.error}
                now={now}
                onRetry={retryCounts}
                range={state.range}
                window={state.window}
                onRange={setRange}
                onWindow={setWindow}
              />
            </Suspense>
          </div>
        )}
        <div className="explorer-toolbar">
          <div className="explorer-picks" role="group" aria-label="Filtres actifs">
            <span className="explorer-count" role="status">
              {count}
              {state.q && count && <span className="explorer-query"> pour « {state.q} »</span>}
            </span>
            {timingText && (
              <span className="explorer-timing" title={timingDetail || undefined}>
                {timingText}
              </span>
            )}
            {refining && (
              <span className="explorer-refining" aria-live="polite">
                <span className="explorer-refining-dot" aria-hidden="true" />
                Affinage…
              </span>
            )}
            {!visual && state.range && (
              <button type="button" className="pick-chip" onClick={() => filter(() => ({ range: undefined }))}>
                <span className="pick-field">Période</span> {rangeLabel(state.range)}
                <X size={12} aria-hidden="true" />
                <span className="visually-hidden">, retirer ce filtre</span>
              </button>
            )}
            {!visual &&
              picks.map(({ field, value }) => (
                <button key={`${field}:${value}`} type="button" className="pick-chip" onClick={() => toggle(field, value)}>
                  <span className="pick-field">{fieldLabel(field)}</span> {valueLabel(value, types.get(field), field)}
                  <X size={12} aria-hidden="true" />
                  <span className="visually-hidden">, retirer ce filtre</span>
                </button>
              ))}
            {!visual && active > 0 && (
              <button type="button" className="link-button explorer-clear" onClick={clearAll}>
                Tout effacer
              </button>
            )}
          </div>
          {(gallery || audioMode) && !visual && state.q && (
            <label className="explorer-sort">
              <span className="visually-hidden">Trier</span>
              <select
                value={state.sort}
                onChange={(event) =>
                  setState((s) => ({ ...s, sort: event.target.value === "recent" ? "recent" : "relevance" }))
                }
              >
                <option value="relevance">Pertinence</option>
                <option value="recent">Plus récentes</option>
              </select>
            </label>
          )}
          {!gallery && !audioMode && !narrow && (
            <button
              type="button"
              className="link-button explorer-facets-toggle"
              aria-expanded={facetsOpen}
              onClick={() => setFacetsOpen((open) => !open)}
            >
              {facetsOpen ? "Masquer les filtres" : `Afficher les filtres${active ? ` (${active})` : ""}`}
            </button>
          )}
        </div>
        {galleryNote && (
          <p className="explorer-note" role="note">
            {galleryNote}
          </p>
        )}
        {parallel && (photos.length > 0 || stripLoading) && (
          <section className="explorer-image-strip" aria-label="Images trouvées">
            <header className="explorer-image-strip-head">
              <h2>Images</h2>
              {photos.length > 0 && (
                <>
                  <span className="explorer-image-strip-count">
                    {countLabel(photos.length)}{currentStrip?.page?.bounded ? "+" : ""} {noun(photos.length, "image")}
                  </span>
                  <button type="button" className="link-button" onClick={() => setModality("image")}>
                    Voir toutes les images
                  </button>
                </>
              )}
            </header>
            {stripLoading ? <PhotoSkeleton count={6} /> : (
              <PhotoGrid items={photos} label="Miniatures" corpusName={nameOf} onOpen={setViewer} onSimilar={image.similar} onUnauthorized={onUnauthorized} />
            )}
          </section>
        )}
        {gallery ? (
          <section className="explorer-gallery" aria-label="Images trouvées" ref={listBox}>
            {galleryBody}
          </section>
        ) : audioMode ? (
          <section className="explorer-audio" aria-label="Enregistrements trouvés" ref={listBox}>
            {audioBody}
          </section>
        ) : (
          <div className="explorer-columns" data-facets={narrow || facetsOpen ? undefined : "closed"}>
            {narrow ? (
              <details className="facets-drawer">
                <summary>Filtres{active ? ` (${active})` : ""}</summary>
                {facetColumn}
              </details>
            ) : (
              facetsOpen && facetColumn
            )}
            <section className="explorer-list" aria-label="Documents trouvés" ref={listBox}>
              {state.q && (
                <label className="explorer-sort">
                  <span className="visually-hidden">Trier</span>
                  <select
                    value={state.sort}
                    onChange={(event) =>
                      setState((s) => ({ ...s, sort: event.target.value === "recent" ? "recent" : "relevance" }))
                    }
                  >
                    <option value="relevance">Pertinence</option>
                    <option value="recent">Plus récentes</option>
                  </select>
                </label>
              )}
              {!state.q && <span className="explorer-sort explorer-sort-fixed">Plus récentes</span>}
              <div className="explorer-scroll" ref={scroller}>
                {state.q && status === "ready" && workspacePage?.retrieval_profile?.degraded?.some((d) => d.reason === "vectors_unavailable") && (
                  <Notice tone="info" title="Recherche par sens indisponible pendant la reconstruction, résultats par mots-clés pour les corpus concernés" />
                )}
                {items.length === 0 && status !== "error" && (status === "loading" || !pageCurrent) ? (
                  <WireSkeleton />
                ) : status === "error" ? (
                  <Notice title="Les documents ne s’affichent pas." onRetry={retryList}>
                    {error}
                  </Notice>
                ) : workspacePage && items.length === 0 && !nextCursor ? (
                  empty
                ) : (
                  workspacePage && (
                    <div data-pending={status === "loading" || undefined} className="explorer-rows">
                      <WireList
                        items={items}
                        byDay={byDay}
                        selected={previewed}
                        corpusOf={corpusOf}
                        onSelect={select}
                        onOpen={openRecord}
                      />
                      {moreButton ||
                        (items.length > 0 && (
                          <p className="explorer-end">
                            Fin de la liste · {countLabel(items.length)} document{items.length > 1 ? "s" : ""}
                          </p>
                        ))}
                    </div>
                  )
                )}
              </div>
            </section>
            {!narrow && (
              <aside className="explorer-preview" aria-label="Aperçu">
                {previewed ? (
                  <Preview
                    key={`${previewed}:${previewItem?.version_id || ""}`}
                    id={previewed}
                    item={previewItem}
                    onOpen={openRecord}
                    onUnauthorized={onUnauthorized}
                  />
                ) : (
                  <p className="facets-note">
                    {status === "ready" ? "Choisissez un document pour le lire ici." : ""}
                  </p>
                )}
              </aside>
            )}
          </div>
        )}
      </div>
      {viewer !== null && photos[viewer] && (
        <Suspense fallback={null}>
          <ImageLightbox
            items={photos}
            index={viewer}
            corpusName={nameOf}
            onIndex={setViewer}
            onClose={() => setViewer(null)}
            onSimilar={(item, blob) => {
              setViewer(null);
              image.similar(item, blob);
            }}
            onExplore={(id) => {
              setViewer(null);
              openRecord(id);
            }}
            onUnauthorized={onUnauthorized}
          />
        </Suspense>
      )}
      {listening && listening.item.audio && (
        <Suspense fallback={null}>
          <AudioPlayer
            key={`${listening.item.record_id}:${listening.startMs}`}
            track={{
              record_id: listening.item.record_id,
              version_id: listening.item.version_id,
              title: listening.item.title || "Enregistrement sans titre",
              audio: listening.item.audio,
            }}
            startMs={listening.startMs}
            query={state.q}
            onClose={() => setListening(null)}
            onOpenRecord={(id) => {
              setListening(null);
              openRecord(id);
            }}
            onUnauthorized={onUnauthorized}
          />
        </Suspense>
      )}
      {importingAudio && (
        <Suspense
          fallback={
            <div className="toast-region" role="status">
              <p className="toast">Chargement…</p>
            </div>
          }
        >
          <UploadAudio
            corpus={corpus}
            onClose={() => setImportingAudio(false)}
            onAdded={() => {
              recentExplore.clear();
              notify("Fichier audio importé. Il apparaît dans l’Explorer dès qu’il est transcrit.");
              setAttempt((n) => n + 1);
            }}
            onOpen={(id) => {
              setImportingAudio(false);
              openRecord(id);
            }}
            onUnauthorized={onUnauthorized}
          />
        </Suspense>
      )}
      {importing && (
        <Suspense
          fallback={
            <div className="toast-region" role="status">
              <p className="toast">Chargement…</p>
            </div>
          }
        >
          <UploadImage
            corpus={corpus}
            onClose={() => setImporting(false)}
            onAdded={() => {
              recentExplore.clear();
              notify("Image importée. Elle apparaît dans l’Explorer dès qu’elle est indexée.");
              if (!visual) setAttempt((n) => n + 1);
            }}
            onOpen={(id) => {
              setImporting(false);
              openRecord(id);
            }}
            onUnauthorized={onUnauthorized}
          />
        </Suspense>
      )}
    </main>
  );

  return <>{documentPage}{list}</>;
}

const ExplorerSearchBar = memo(function ExplorerSearchBar({
  query,
  onCommitQuery,
  visual,
  uploading,
  gallery,
  audio,
  documents,
  clearImage,
  searchFile,
}: {
  query: string;
  onCommitQuery: (query: string) => void;
  visual: VisualQuery | null;
  uploading: boolean;
  gallery: boolean;
  /** Searching recordings: the words are looked for in their transcripts. */
  audio: boolean;
  documents?: number;
  clearImage: () => void;
  searchFile: (file?: File) => Promise<void>;
}) {
  const [input, setInput] = useState(query);
  const searchField = useRef<HTMLInputElement>(null);
  const fileInput = useRef<HTMLInputElement>(null);
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const submitText = () => {
    clearTimeout(timer.current);
    onCommitQuery(input.trim());
  };
  useEffect(() => {
    const typed = input.trim();
    if (typed === query) return;
    timer.current = setTimeout(() => onCommitQuery(typed), SEARCH_DELAY_MS);
    return () => clearTimeout(timer.current);
  }, [input, query, onCommitQuery]);

  return (
    <form
      role="search"
      className="explorer-search"
      data-active={!!input || !!visual || undefined}
      onSubmit={(event) => {
        event.preventDefault();
        submitText();
      }}
    >
      <span className="explorer-search-icon" aria-hidden="true">
        <MagnifyingGlass size={18} />
      </span>
      {visual && (
        <span className="explorer-visual" role="status">
          {visual.previewSrc ? (
            <img src={visual.previewSrc} alt="" className="explorer-visual-thumb" />
          ) : (
            <span className="explorer-visual-thumb">
              <ImageIcon size={14} aria-hidden="true" />
            </span>
          )}
          <span className="explorer-visual-label">
            <span className="explorer-visual-kind">
              {uploading ? "Analyse de l’image…" : visual.kind === "similar" ? "Images similaires à" : "Recherche par image"}
            </span>{" "}
            <span className="explorer-visual-name">{visual.label}</span>
          </span>
          <button
            type="button"
            className="explorer-visual-clear"
            aria-label="Effacer la recherche par image"
            onClick={() => {
              clearImage();
              searchField.current?.focus();
            }}
          >
            <X size={12} aria-hidden="true" />
          </button>
        </span>
      )}
      <input
        id="explorer-search"
        ref={searchField}
        type="search"
        aria-label="Chercher dans les documents"
        placeholder={
          visual
            ? "Ou tapez des mots pour chercher par texte"
            : gallery
              ? "Décrire l’image cherchée : un lieu, un objet, une scène…"
              : audio
                ? "Chercher un passage dans les enregistrements"
              : documents !== undefined
                ? `Chercher dans ${countLabel(documents)} document${documents > 1 ? "s" : ""}`
                : "Chercher dans les documents"
        }
        value={input}
        maxLength={500}
        autoComplete="off"
        onChange={(event) => setInput(event.target.value)}
        onKeyDown={(event) => {
          if (event.key === "Escape" && input) {
            event.preventDefault();
            setInput("");
          }
        }}
      />
      {input ? (
        <button
          type="button"
          className="explorer-search-clear"
          onClick={() => {
            setInput("");
            searchField.current?.focus();
          }}
        >
          Effacer
        </button>
      ) : (
        !visual && (
          <kbd className="bar-kbd" aria-hidden="true">
            /
          </kbd>
        )
      )}
      <input
        ref={fileInput}
        type="file"
        accept={IMAGE_ACCEPT}
        className="visually-hidden"
        tabIndex={-1}
        aria-label="Rechercher par image"
        onChange={(event) => {
          const chosen = event.target.files?.[0];
          event.target.value = "";
          if (chosen) void searchFile(chosen);
        }}
      />
      <button
        type="button"
        className="explorer-camera"
        title="Rechercher par image : choisissez ou déposez une photo"
        disabled={uploading}
        onClick={() => fileInput.current?.click()}
      >
        <Camera size={18} aria-hidden="true" />
        <span className="visually-hidden">Rechercher par image</span>
      </button>
    </form>
  );
});

/** One exclusion per corpus, with every field it lacks, or else why it was left out. */
function mergeExclusions(list: Exclusion[]) {
  const out = new Map<string, { fields: Set<string>; reason?: Exclusion["reason"] }>();
  for (const e of list) {
    const known = out.get(e.corpus_id);
    out.set(e.corpus_id, { fields: new Set([...(known?.fields || []), ...e.fields]), reason: known?.reason ?? e.reason });
  }
  return [...out].map(([corpus_id, { fields, reason }]): Exclusion => ({
    corpus_id,
    fields: [...fields],
    ...(reason && !fields.size ? { reason } : {}),
  }));
}
