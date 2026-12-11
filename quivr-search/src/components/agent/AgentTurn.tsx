import { lazy, memo, Suspense, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import type { CaveatData, CitationData, ImageData, PhaseData, ResearchUIMessage } from "../../lib/agent";
import { imageItemOf, modelLabel } from "../../lib/agent";
import { proxyThumbnailUrlOf } from "../../lib/images";
import { fieldLabel } from "../../lib/corpora";
import { ResearchTimeline, type TraceItem } from "./ResearchTimeline";
import { loadMarkdown } from "./loadMarkdown";
import { SourceCard } from "./CitationPill";

// Streamdown and its Markdown parsers load with the first answer, not with the page.
const MarkdownMessage = lazy(() => loadMarkdown().then((m) => ({ default: m.MarkdownMessage })));
// The Explorer's image viewer loads with the first photo opened.
// The verified view (json-render and its renderers) loads with the first view, not with the page.
const AnswerView = lazy(() => import("./ViewRenderers").then((m) => ({ default: m.AnswerView })));
const ImageLightbox = lazy(() => import("../images/ImageLightbox").then((m) => ({ default: m.ImageLightbox })));

const CAVEAT_TITLES: Record<CaveatData["kind"], string> = {
  abstention: "Pas de réponse sûre",
  low_confidence: "Confiance limitée",
  degraded: "Recherche dégradée",
  excluded_corpora: "Corpus écartés",
  unverified_dropped: "Citations écartées",
  media_withheld: "Images non transmises",
  budget_exhausted: "Recherche écourtée",
  provider_filtered: "Demande refusée par le fournisseur",
};

/** Caveats said as a muted segment of the research summary, not as a box. */
const FOLDED: Partial<Record<CaveatData["kind"], (count?: number) => string>> = {
  budget_exhausted: () => "recherche écourtée",
  unverified_dropped: (n) =>
    n ? `${n} citation${n > 1 ? "s" : ""} non vérifiée${n > 1 ? "s" : ""} retirée${n > 1 ? "s" : ""}` : "citations non vérifiées retirées",
};

/**
 * One turn of the conversation. An assistant turn shows only what the
 * harness observed and verified: its phases and search steps, its caveats,
 * the answer, and the passages it cites. Reasoning and raw tool parts, if a
 * stream ever carried them, are not drawn.
 */
export const AgentTurn = memo(function AgentTurn({
  message,
  streaming,
  last,
  fallbackModel,
  corpusName,
  onInspect,
  onOpenRecord,
  onUnauthorized,
  onRegenerate,
}: {
  message: ResearchUIMessage;
  streaming: boolean;
  last: boolean;
  fallbackModel: string;
  corpusName: (id: string) => string;
  onInspect: (citation: CitationData, from: HTMLElement | null) => void;
  /** Opens a photo's document in the Explorer, at its Version. */
  onOpenRecord: (recordId: string, versionId: string) => void;
  onUnauthorized: () => void;
  onRegenerate?: () => void;
}) {
  const [viewer, setViewer] = useState<number | null>(null);
  const view = useMemo(() => {
    const phases: PhaseData[] = [];
    const trace: TraceItem[] = [];
    const caveats: CaveatData[] = [];
    const citations = new Map<number, CitationData>();
    let text = "";
    let images: ImageData[] = [];
    const spec: (typeof message.parts)[number][] = [];
    message.parts.forEach((part, i) => {
      if (part.type === "text") text += part.text;
      else if (part.type === "data-phase") phases.push(part.data);
      else if (part.type === "data-step") trace.push({ id: part.id || `step-${i}`, step: part.data });
      else if (part.type === "data-narration") trace.push({ id: part.id || `narration-${i}`, narration: part.data.text });
      else if (part.type === "data-caveat") caveats.push(part.data);
      else if (part.type === "data-citation") citations.set(part.data.handle, part.data);
      else if (part.type === "data-images") images = part.data.items;
      else if (part.type === "data-spec") spec.push(part);
    });
    // A found document opens the first passage the answer cites of it.
    const cited = new Map<string, CitationData>();
    for (const c of [...citations.values()].sort((a, b) => a.handle - b.handle)) if (!cited.has(c.record_id)) cited.set(c.record_id, c);
    return { phases, trace, caveats, citations, cited, text, photos: images.map(imageItemOf), spec };
  }, [message.parts]);

  if (message.role === "user") {
    const text = message.parts.map((p) => (p.type === "text" ? p.text : "")).join("");
    return (
      <li className="agent-turn" data-role="user">
        <p className="agent-question" dir="auto">
          {text}
        </p>
      </li>
    );
  }
  const refused = view.caveats.some((c) => c.kind === "abstention" || c.kind === "provider_filtered") && !view.citations.size;
  const model = message.metadata?.model ? modelLabel(message.metadata.model) : fallbackModel;
  const sources = [...view.citations.values()].sort((a, b) => a.handle - b.handle);
  const answering = streaming && !!view.text;
  const timeline = view.phases.length > 0 || view.trace.length > 0;
  // Without a summary line to carry them, folded caveats keep their box.
  const folded = timeline ? view.caveats.filter((c) => FOLDED[c.kind]) : [];
  const photos = view.photos;
  // Shown photos say it better than a box: they were found for the reader, and still never given to the model.
  // An abstention with photos is not a failure: the photos answer the request, and the box would say otherwise.
  const pictured = photos.length > 0 && !answering;
  const quiet = pictured ? view.caveats.find((c) => c.kind === "abstention") : undefined;
  const boxed = view.caveats.filter((c) => !folded.includes(c) && c !== quiet && !(photos.length && c.kind === "media_withheld"));
  return (
    <li className="agent-turn" data-role="assistant" aria-busy={streaming || undefined}>
      <div className="agent-turn-head">
        <span className="agent-avatar" aria-hidden="true" />
        <span className="agent-turn-name">Agent</span>
        {model && <span className="agent-badge" title="Modèle utilisé">{model}</span>}
        {message.metadata?.mode && (
          <span className="agent-badge" data-tone="quiet">
            {message.metadata.mode === "deep" ? "Approfondi" : "Rapide"}
          </span>
        )}
      </div>
      {timeline && (
        <ResearchTimeline
          phases={view.phases}
          trace={view.trace}
          sources={sources.length}
          cited={view.cited}
          onOpen={onInspect}
          corpusName={corpusName}
          live={streaming && !view.text}
          notes={folded.map((c) => ({ id: c.id, label: FOLDED[c.kind]!(c.count), message: c.message }))}
        />
      )}
      {boxed.map((caveat) => (
        <Caveat key={caveat.id} caveat={caveat} corpusName={corpusName} />
      ))}
      {quiet && (
        <p className="agent-abstained" role="note">
          Aucun texte vérifié ne répond directement — voici les photos correspondantes.
        </p>
      )}
      {/* A refusal is the server's caveat, not the model's words: shown once, as the caveat. */}
      {view.text && !refused && (
        <Suspense
          fallback={
            <p className="agent-markdown agent-plain" dir="auto">
              {view.text}
            </p>
          }
        >
          <MarkdownMessage text={view.text} citations={view.citations} streaming={answering} onInspect={onInspect} />
        </Suspense>
      )}
      {sources.length > 0 && !answering && (
        <section className="agent-sources" aria-label="Sources citées">
          <h3 className="agent-sources-title">
            Sources <span>{sources.length}</span>
          </h3>
          <SourceRow>
            {sources.map((c) => (
              <li key={c.handle}>
                <SourceCard citation={c} onOpen={(from) => onInspect(c, from)} />
              </li>
            ))}
          </SourceRow>
        </section>
      )}
      {!refused && view.spec.length > 0 && (
        <Suspense fallback={null}>
          <AnswerView
            parts={view.spec as never}
            ctx={{
              citations: view.citations,
              onInspect,
              onOpenPhoto: (recordId: string) => {
                const at = photos.findIndex((p) => p.record_id === recordId);
                if (at >= 0) setViewer(at);
              },
            }}
          />
        </Suspense>
      )}
      {/* A gallery in the view already shows the photos: agent.css hides this row beside one. */}
      {photos.length > 0 && !answering && (
        <section className="agent-sources agent-images" aria-label="Images">
          <h3 className="agent-sources-title">
            Images <span>{photos.length}</span>
          </h3>
          <SourceRow>
            {photos.map((photo, i) => (
              <li key={photo.record_id}>
                <button type="button" className="agent-image" onClick={() => setViewer(i)} title={photo.caption || photo.headline}>
                  <img
                    src={proxyThumbnailUrlOf(photo)}
                    alt={photo.headline}
                    loading="lazy"
                    decoding="async"
                    width={160}
                    height={120}
                  />
                  <span className="agent-image-title" dir="auto">
                    {photo.headline}
                  </span>
                </button>
              </li>
            ))}
          </SourceRow>
        </section>
      )}
      {viewer !== null && photos[viewer] && (
        <Suspense fallback={null}>
          <ImageLightbox
            items={photos}
            index={viewer}
            corpusName={corpusName}
            onIndex={setViewer}
            onClose={() => setViewer(null)}
            onExplore={(recordId) => {
              const photo = photos.find((p) => p.record_id === recordId);
              setViewer(null);
              onOpenRecord(recordId, photo?.version_id || "");
            }}
            onUnauthorized={onUnauthorized}
          />
        </Suspense>
      )}
      {last && onRegenerate && (
        <div className="agent-turn-actions">
          <button type="button" className="agent-action" onClick={onRegenerate}>
            <svg width={14} height={14} viewBox="0 0 24 24" fill="none" aria-hidden="true">
              <path
                d="M20 11a8 8 0 1 0-2.3 5.7M20 4v7h-7"
                stroke="currentColor"
                strokeWidth={1.8}
                strokeLinecap="round"
                strokeLinejoin="round"
              />
            </svg>
            Régénérer
          </button>
        </div>
      )}
    </li>
  );
});

/**
 * A caveat beside the answer. Corpora left out are named: for access when no
 * field is given (the agent may not read them), else for the fields they lack.
 */
function Caveat({ caveat, corpusName }: { caveat: CaveatData; corpusName: (id: string) => string }) {
  const excluded = caveat.kind === "excluded_corpora" && !!caveat.corpora?.length;
  const access = excluded && !caveat.fields?.length;
  const title = access ? "Corpus inaccessibles" : CAVEAT_TITLES[caveat.kind] || "À noter";
  return (
    <div className="agent-caveat" data-kind={caveat.kind} data-access={access || undefined} role="note">
      <strong>{title}</strong>
      <span>{caveat.message}</span>
      {excluded && (
        <span className="agent-caveat-detail">
          {access ? "Non interrogés, faute d’accès : " : "Non interrogés : "}
          {caveat.corpora!.map(corpusName).join(", ")}
          {!access && ` (sans ${caveat.fields!.map(fieldLabel).join(", ")})`}
        </span>
      )}
    </div>
  );
}

/**
 * The sources as one row that scrolls sideways (wheel, trackpad, swipe), its
 * edges faded where more sources lie beyond. A vertical wheel over it scrolls
 * the conversation: the row only scrolls on the x axis.
 */
function SourceRow({ children }: { children: ReactNode }) {
  const ref = useRef<HTMLOListElement>(null);
  const [edges, setEdges] = useState({ start: false, end: false });
  useEffect(() => {
    const row = ref.current;
    if (!row) return;
    const measure = () => {
      // scrollLeft is negative in a right-to-left row.
      const left = Math.abs(row.scrollLeft);
      const rest = row.scrollWidth - row.clientWidth - left;
      setEdges((was) => {
        const now = { start: left > 1, end: rest > 1 };
        return was.start === now.start && was.end === now.end ? was : now;
      });
    };
    measure();
    row.addEventListener("scroll", measure, { passive: true });
    const resized = new ResizeObserver(measure);
    resized.observe(row);
    return () => {
      row.removeEventListener("scroll", measure);
      resized.disconnect();
    };
  }, []);
  return (
    <ol
      ref={ref}
      className="agent-source-list"
      data-more-start={edges.start || undefined}
      data-more-end={edges.end || undefined}
    >
      {children}
    </ol>
  );
}
