import { lazy, memo, Suspense, useCallback, useEffect, useEffectEvent, useLayoutEffect, useMemo, useRef, useState } from "react";
import { Camera, ChartBar, UploadSimple, X } from "@phosphor-icons/react";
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
  formatTimingDetail,
  predicatesOf,
  rangeLabel,
  readState,
  searchTimingMs,
  TIMELINE_FIELD,
  valueLabel,
  writeState,
  type ExploreItem,
  type ExplorerState,
  type Modality,
  type Range,
} from "../../lib/explore";
import { recentExplore } from "../../lib/recordCache";
import type { SearchProfile } from "../../types";
import type { AgentHandoff, CitationAnchor } from "../../lib/agent";
import { AgentIcon } from "../RailIcons";
import {
  formatImageTiming,
  type ImageItem,
} from "../../lib/images";
import { Notice } from "../ui";
import { PhotoGrid as ImageGrid, PhotoSkeleton } from "../images/PhotoGrid";
import { useVisualQuery } from "../images/useVisualQuery";
import { corpusSelection, CorpusSwitcher } from "./CorpusSwitcher";
import { ExplorerSearchBar } from "./ExplorerSearchBar";
import { FacetColumn, FIRST } from "./Facets";
import { Preview } from "./Preview";
import { EmptyResults, ResultPage } from "./ResultPage";
import { useExplorerNavigation } from "./useExplorerNavigation";
import { useExplorerResults } from "./useExplorerResults";
import { useFacetCounts, useNow } from "./useFacetCounts";
import { byDate, dateOf } from "./wireDays";
import { WireList, WireSkeleton } from "./WireList";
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
  const navigation = useExplorerNavigation(record, onRecord);
  const { narrow, listActive, listBox, scroller, openRecord, closeRecord } = navigation;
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
  const { single, all, documents } = useMemo(
    () => corpusSelection(corpora, picked, allPicked),
    [corpora, picked, allPicked],
  );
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
  // "Tout" keeps the document list below its image strip. An image query
  // temporarily replaces any list with the gallery of similar images.
  const pageMode = visual ? "similar" : modality === "all" ? "text" : modality;
  const gallery = pageMode === "image" || pageMode === "similar";
  const audioMode = pageMode === "audio";
  const progressive = Boolean(
    state.q && profileModes && selectedMode === "deep" && !visual && (modality === "text" || modality === "all"),
  );
  const textOnly = picked.length > 0 && picked.every((id) => corpora.some((corpus) =>
    corpus.corpus_id === id && corpus.has_images === false &&
    (corpus.has_images_until === undefined || Date.now() < corpus.has_images_until),
  ));
  // Track rows explicitly clicked during the current list so deep rerank keeps the user's pick.
  const pickedRow = useRef<{ key: string; id: string } | null>(null);
  const playAudio = useCallback((item: ExploreItem, startMs: number) => setListening({ item, startMs }), []);
  // Filters restored from the address wait for the fields' types, unless
  // the corpora could not be read.
  const typed = (corporaRead || !Object.keys(state.selection).length) && reading.length > 0;
  const near = useRef(false);
  const blobId = visual?.blobId ?? null;
  const waitingForProfile = !!(state.q && state.profile && !profiles);
  const clearPickedResult = useCallback(() => {
    pickedRow.current = null;
    setViewer(null);
    setState((s) => s.selected ? { ...s, selected: null } : s);
  }, []);
  const results = useExplorerResults({
    reading, predicates, q: state.q, modality, profile,
    enabled: listActive && typed && !waitingForProfile,
    progressive, stripProfile: profileModes?.targets.fast, textOnly, blobId, onUnauthorized,
    onStart() {
      near.current = false;
      setViewer(null);
    },
    onInvalidate: clearPickedResult,
    onResetScroll: () => navigation.resetScroll(!visual),
    onRerank(next) {
      navigation.captureAnchor();
      const selected = state.selected;
      if (!selected || next.items.some((item) => item.record_id === selected)) return;
      pickedRow.current = null;
      setState((s) => s.selected === selected ? { ...s, selected: null } : s);
    },
  });
  const {
    listKey, pageCurrent, page, lead, parallel, currentStrip,
    status, refining, retryList, more, nextCursor, loadMore, found, foundStatus,
  } = results;
  useEffect(() => {
    if (record || status !== "loading") onReady();
  }, [record, status, onReady]);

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

  // The next page loads as the end of the list comes near, the button
  // staying as a fallback; a failed page waits for its "Réessayer". Only
  // coming near loads: rows a page puts back above the reader (by date)
  // leave the end in sight, and must not chain page after page unasked.
  const sentinel = useRef<HTMLDivElement>(null);
  const loadNext = useEffectEvent(loadMore);
  const hasMore = !record && pageCurrent && !!nextCursor && more === "idle" && status === "ready" && !visual;
  useEffect(() => {
    const target = sentinel.current;
    if (!hasMore || !target) return;
    const observer = new IntersectionObserver(
      (entries) => {
        const now = entries.some((e) => e.isIntersecting);
        if (now && !near.current) loadNext();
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
  const pageItems = page?.items;
  const items = useMemo(
    () => (byDay ? byDate(pageItems || EMPTY_ITEMS) : pageItems || EMPTY_ITEMS),
    [pageItems, byDay],
  );
  useLayoutEffect(navigation.restoreAnchor, [items, navigation.restoreAnchor]);
  const first = byDay ? lead?.byDate : lead?.byRank;
  const userPickedHere = !!state.selected && pickedRow.current?.key === listKey && pickedRow.current.id === state.selected;
  const previewed = parallel && !userPickedHere && !items.some((item) => item.record_id === state.selected)
    ? first || null
    : state.selected || first || items[0]?.record_id || null;
  const previewItem = items.find((item) => item.record_id === previewed);
  const photoPage = parallel ? currentStrip?.page : page;
  // The viewer follows the gallery or the rail, in the same order as its cards.
  const photos = useMemo(
    () => (visual ? found?.items || [] : (parallel ? photoPage?.items || [] : items).map(asImage).filter((i): i is ImageItem => !!i)),
    [visual, found, parallel, photoPage, items],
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
          ...([["Textes", page], ["Images", currentStrip?.page]] as const).flatMap(([label, result]) => {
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
      ? status === "ready" && page
        ? page.bounded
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

  const filtered = !!state.q || active > 0;
  const importLabel = audioMode ? "Importer un fichier audio" : "Importer une image";
  const openImport = () => audioMode ? setImportingAudio(true) : setImporting(true);
  const empty = shown === 0 && (
    <EmptyResults mode={pageMode} filtered={filtered} imagesAbove={parallel && photos.length > 0}>
      {visual ? (
        <button type="button" className="button" onClick={clearVisual}>
          Effacer la recherche par image
        </button>
      ) : (
        <>
          {state.range && (
            <button type="button" className="button" onClick={() => filter(() => ({ range: undefined, window: undefined }))}>
              Élargir la période
            </button>
          )}
          {picks.length > 0 && (
            <button type="button" className="button" onClick={() => filter(() => ({ selection: {} }))}>
              Retirer les filtres
            </button>
          )}
          {modality !== "all" && (
            <button type="button" className="button" onClick={() => setModality("all")}>
              Tous les types
            </button>
          )}
          {state.q && (
            <button type="button" className="button" onClick={dropText}>
              Effacer la recherche
            </button>
          )}
          {(gallery || audioMode) && !filtered && (
            <button type="button" className="button" onClick={openImport}>
              <UploadSimple size={16} aria-hidden="true" />
              {importLabel}
            </button>
          )}
        </>
      )}
    </EmptyResults>
  );

  const resultPage = (
    <ResultPage
      mode={pageMode}
      results={results}
      shown={shown}
      sentinel={sentinel}
      clearImage={clearVisual}
      empty={empty}
    >
      {gallery ? (
        <PhotoGrid
          items={photos}
          label={visual ? "Images similaires" : state.q ? "Images trouvées" : "Galerie d’images"}
          corpusName={nameOf}
          onOpen={setViewer}
          onSimilar={image.similar}
          onUnauthorized={onUnauthorized}
        />
      ) : audioMode ? (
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
      ) : (
        <WireList
          items={items}
          byDay={byDay}
          selected={previewed}
          corpusOf={corpusOf}
          onSelect={select}
          onOpen={openRecord}
        />
      )}
    </ResultPage>
  );

  const keywordFallback = !!state.q && status === "ready" &&
    page?.retrieval_profile?.degraded?.some((d) => d.reason === "vectors_unavailable");
  // A notice replaces the top of the list where the sort normally sits.
  const sortInToolbar = gallery || audioMode || keywordFallback;
  const sort = state.q && !visual && (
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
              modality={modality}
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
            <button type="button" className="button explorer-import" onClick={openImport}>
              <UploadSimple size={16} aria-hidden="true" />
              <span>{importLabel}</span>
            </button>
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
            {corpora.length > 1 && (
              <CorpusSwitcher corpora={corpora} all={all} selected={single?.corpus_id} onPicked={onPicked} />
            )}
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
          {sortInToolbar && sort}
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
            {resultPage}
          </section>
        ) : audioMode ? (
          <section className="explorer-audio" aria-label="Enregistrements trouvés" ref={listBox}>
            {resultPage}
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
              {!sortInToolbar && status !== "error" && (
                sort || <span className="explorer-sort explorer-sort-fixed">Plus récentes</span>
              )}
              <div className="explorer-scroll" ref={scroller}>
                {keywordFallback && (
                  <Notice tone="info" title="Recherche par sens indisponible pendant la reconstruction, résultats par mots-clés pour les corpus concernés" />
                )}
                {resultPage}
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
              retryList();
              notify("Fichier audio importé. Il apparaît dans l’Explorer dès qu’il est transcrit.");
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
              if (visual) recentExplore.clear();
              else retryList();
              notify("Image importée. Elle apparaît dans l’Explorer dès qu’elle est indexée.");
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
