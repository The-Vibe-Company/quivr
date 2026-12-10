import { lazy, Suspense, useEffect, useRef } from "react";
import type { CitationData } from "../../lib/agent";
import { LoadingState } from "../ui";
import { VerifiedBadge } from "./CitationPill";

// The Explorer's own viewers, loaded on the first citation that needs them.
const RecordPage = lazy(() =>
  Promise.all([import("../explorer/RecordPage"), import("../../explorer.css")]).then(([m]) => ({ default: m.RecordPage })),
);
const AudioPlayer = lazy(() => import("../audio/AudioPlayer").then((m) => ({ default: m.AudioPlayer })));

/**
 * A citation opened in place, the conversation kept beneath: a passage of
 * text in the document page with the passage marked, a recording in the
 * player at the passage. Closing returns the focus to what opened it. (No
 * image is cited: photos and captions never reach the model.)
 */
export function SourceDrawer({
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
  if (citation.modality === "audio" && citation.audio)
    return (
      <Suspense fallback={null}>
        <AudioPlayer
          track={{
            record_id: citation.record_id,
            version_id: citation.version_id,
            title: citation.title,
            audio: citation.audio,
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
  // Closed while still in the page, so the browser hands the focus back
  // before React removes it; inert content cannot take the focus after.
  const close = () => {
    if (ref.current?.open) ref.current.close();
    onClose();
  };
  useEffect(() => {
    // Back to the pill or source card that opened it, once closed: closing
    // a dialog already taken out of the page would leave the focus on <body>.
    const opener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const dialog = ref.current!;
    dialog.showModal();
    const prior = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      if (dialog.open) dialog.close();
      document.body.style.overflow = prior;
      if (opener?.isConnected) opener.focus();
    };
  }, []);
  return (
    <dialog
      ref={ref}
      className="agent-drawer"
      aria-labelledby="agent-drawer-title"
      onCancel={(event) => {
        event.preventDefault();
        close();
      }}
      // Escape may close the dialog without a cancel event (the browser's
      // close watcher): the page follows. A close event queued by an effect
      // that reopened the dialog since (StrictMode) is not one.
      onClose={() => {
        if (!ref.current?.open) onClose();
      }}
      onClick={(event) => {
        // A click on the backdrop, outside the panel, closes it.
        if (event.target === event.currentTarget) close();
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
          <button type="button" className="agent-drawer-close" aria-label="Fermer la source" onClick={close}>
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
              onBack={close}
              onUnauthorized={onUnauthorized}
              highlight={{ partKey: citation.part_key, start: citation.start, end: citation.end, quote: citation.quote }}
            />
          </Suspense>
        </div>
      </div>
    </dialog>
  );
}
