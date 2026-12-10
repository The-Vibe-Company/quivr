import { lazy, Suspense, useEffect, useRef } from "react";
import type { CitationData } from "../../lib/agent";
import type { ImageItem } from "../../lib/images";
import { LoadingState } from "../ui";
import { VerifiedBadge } from "./CitationPill";

// The Explorer's own viewers, loaded on the first citation that needs them.
const RecordPage = lazy(() =>
  Promise.all([import("../explorer/RecordPage"), import("../../explorer.css")]).then(([m]) => ({ default: m.RecordPage })),
);
const AudioPlayer = lazy(() => import("../audio/AudioPlayer").then((m) => ({ default: m.AudioPlayer })));
const ImageLightbox = lazy(() => import("../images/ImageLightbox").then((m) => ({ default: m.ImageLightbox })));

/**
 * A citation opened in place, the conversation kept beneath: a passage of
 * text in the document page with the passage marked, a recording in the
 * player at the passage, an image in the lightbox. Closing returns the focus
 * to what opened it.
 */
export function SourceDrawer({
  citation,
  corpusName,
  onClose,
  onExplorer,
  onUnauthorized,
}: {
  citation: CitationData;
  corpusName: (id: string) => string;
  onClose: () => void;
  onExplorer: (record: string) => void;
  onUnauthorized: () => void;
}) {
  if (citation.modality === "audio" && citation.audio)
    return (
      <Suspense fallback={null}>
        <AudioPlayer
          track={{
            record_id: citation.record_id,
            version_id: citation.version_id,
            title: citation.title,
            audio: { ...citation.audio, part_key: citation.audio.part_key },
          }}
          startMs={citation.start_ms || 0}
          query={citation.quote}
          onClose={onClose}
          onOpenRecord={(id) => {
            onClose();
            onExplorer(id);
          }}
          onUnauthorized={onUnauthorized}
        />
      </Suspense>
    );
  if (citation.modality === "image" && citation.image) {
    const item: ImageItem = {
      record_id: citation.record_id,
      version_id: citation.version_id,
      corpus_id: citation.corpus_id,
      headline: citation.title,
      caption: citation.quote,
      source: citation.source || "",
      created_at: citation.published_at || null,
      media: citation.image,
    };
    return (
      <Suspense fallback={null}>
        <ImageLightbox
          items={[item]}
          index={0}
          corpusName={corpusName}
          onIndex={() => {}}
          onClose={onClose}
          onSimilar={() => {
            onClose();
            onExplorer(citation.record_id);
          }}
          onExplore={(id) => {
            onClose();
            onExplorer(id);
          }}
          onUnauthorized={onUnauthorized}
        />
      </Suspense>
    );
  }
  return <TextDrawer citation={citation} onClose={onClose} onExplorer={onExplorer} onUnauthorized={onUnauthorized} />;
}

function TextDrawer({
  citation,
  onClose,
  onExplorer,
  onUnauthorized,
}: {
  citation: CitationData;
  onClose: () => void;
  onExplorer: (record: string) => void;
  onUnauthorized: () => void;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const dialog = ref.current!;
    dialog.showModal();
    const prior = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      if (dialog.open) dialog.close();
      document.body.style.overflow = prior;
    };
  }, []);
  return (
    <dialog
      ref={ref}
      className="agent-drawer"
      aria-labelledby="agent-drawer-title"
      onCancel={(event) => {
        event.preventDefault();
        onClose();
      }}
      onClick={(event) => {
        // A click on the backdrop, outside the panel, closes it.
        if (event.target === event.currentTarget) onClose();
      }}
    >
      <div className="agent-drawer-panel">
        <header className="agent-drawer-head">
          <span className="agent-source-handle" aria-hidden="true">
            {citation.handle}
          </span>
          <div className="agent-drawer-heading">
            <p id="agent-drawer-title" className="agent-drawer-title">
              Source {citation.handle}
            </p>
            <VerifiedBadge />
          </div>
          <button type="button" className="button small quiet" onClick={() => onExplorer(citation.record_id)}>
            Ouvrir dans l’Explorer
          </button>
          <button type="button" className="agent-drawer-close" aria-label="Fermer la source" onClick={onClose}>
            <svg width={16} height={16} viewBox="0 0 24 24" aria-hidden="true">
              <path d="M18 6 6 18M6 6l12 12" stroke="currentColor" strokeWidth={2} strokeLinecap="round" />
            </svg>
          </button>
        </header>
        <div className="agent-drawer-body">
          <Suspense fallback={<LoadingState label="Chargement du document…" rows={3} />}>
            <RecordPage
              id={citation.record_id}
              expectedVersion={citation.version_id}
              onBack={onClose}
              onUnauthorized={onUnauthorized}
              highlight={{ partKey: citation.part_key, start: citation.start, end: citation.end, quote: citation.quote }}
            />
          </Suspense>
        </div>
      </div>
    </dialog>
  );
}
