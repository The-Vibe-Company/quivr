import { lazy, Suspense, useEffect, useRef, useState } from "react";
import { anchorOf, type CitationAnchor, type CitationData } from "../../lib/agent";
import type { AudioInfo } from "../../lib/audio";
import type { VersionDetail } from "../../lib/explore";
import { APIError, request } from "../../lib/search";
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
  /** Opens the Explorer on the cited Version and passage. */
  onExplorer: (anchor: CitationAnchor) => void;
  onUnauthorized: () => void;
}) {
  if (citation.modality === "audio" && citation.start_ms !== undefined)
    return <TimedAudio citation={citation} onClose={onClose} onExplorer={onExplorer} onUnauthorized={onUnauthorized} />;
  return (
    <TextDrawer
      citation={citation}
      note={citation.modality === "audio" ? "Minutage indisponible : la transcription s’ouvre au passage cité." : undefined}
      onClose={onClose}
      onExplorer={onExplorer}
      onUnauthorized={onUnauthorized}
    />
  );
}

/**
 * A timed audio citation: the recording's own Part, read from the cited
 * Version, plays from the passage. A Version with no audio Part opens the
 * transcript at the passage instead.
 */
function TimedAudio({
  citation,
  onClose,
  onExplorer,
  onUnauthorized,
}: {
  citation: CitationData;
  onClose: () => void;
  /** Opens the Explorer on the cited Version and passage. */
  onExplorer: (anchor: CitationAnchor) => void;
  onUnauthorized: () => void;
}) {
  const [audio, setAudio] = useState<AudioInfo | null | undefined>(undefined);
  useEffect(() => {
    const controller = new AbortController();
    request<VersionDetail>(
      `/v0/records/${encodeURIComponent(citation.record_id)}/versions/${encodeURIComponent(citation.version_id)}`,
      undefined,
      controller.signal,
    )
      .then((version) => {
        const part = version.manifest.parts.find(
          (p) => p.content.kind === "blob" && p.content.media_type.startsWith("audio/"),
        );
        setAudio(part && part.content.kind === "blob" ? { part_key: part.key, media_type: part.content.media_type } : null);
      })
      .catch((error) => {
        if (controller.signal.aborted) return;
        if (error instanceof APIError && error.status === 401) return onUnauthorized();
        setAudio(null);
      });
    return () => controller.abort();
  }, [citation.record_id, citation.version_id, onUnauthorized]);
  if (audio === undefined)
    return (
      <div className="toast-region" role="status">
        <p className="toast">Ouverture de l’enregistrement…</p>
      </div>
    );
  if (!audio)
    return (
      <TextDrawer
        citation={citation}
        note="Enregistrement indisponible : la transcription s’ouvre au passage cité."
        onClose={onClose}
        onExplorer={onExplorer}
        onUnauthorized={onUnauthorized}
      />
    );
  return (
    <Suspense fallback={null}>
      <AudioPlayer
        track={{ record_id: citation.record_id, version_id: citation.version_id, title: citation.title, audio }}
        startMs={citation.start_ms}
        query={citation.quote}
        onClose={onClose}
        onOpenRecord={(id) => {
          onClose();
          // The recording opens in the Explorer on the cited Version and transcript passage.
          onExplorer(id === citation.record_id ? anchorOf(citation) : { ...anchorOf(citation), record: id });
        }}
        onUnauthorized={onUnauthorized}
      />
    </Suspense>
  );
}

function TextDrawer({
  citation,
  note,
  onClose,
  onExplorer,
  onUnauthorized,
}: {
  citation: CitationData;
  /** Why an audio citation opens here rather than in the player. */
  note?: string;
  onClose: () => void;
  /** Opens the Explorer on the cited Version and passage. */
  onExplorer: (anchor: CitationAnchor) => void;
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
          {/* On a phone the words give way to the icon; the name stays. */}
          <button
            type="button"
            className="button small quiet agent-drawer-explore"
            aria-label="Ouvrir dans l’Explorer"
            onClick={() => onExplorer(anchorOf(citation))}
          >
            <svg width={16} height={16} viewBox="0 0 24 24" fill="none" aria-hidden="true">
              <path d="M12 6H6a2 2 0 0 0-2 2v10a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2v-6M11 13l9-9M15 4h5v5" stroke="currentColor" strokeWidth={1.8} strokeLinecap="round" strokeLinejoin="round" />
            </svg>
            <span className="agent-drawer-explore-label">Ouvrir dans l’Explorer</span>
          </button>
          <button type="button" className="agent-drawer-close" aria-label="Fermer la source" onClick={close}>
            <svg width={16} height={16} viewBox="0 0 24 24" aria-hidden="true">
              <path d="M18 6 6 18M6 6l12 12" stroke="currentColor" strokeWidth={2} strokeLinecap="round" />
            </svg>
          </button>
        </header>
        <div className="agent-drawer-body">
          {note && (
            <p className="agent-drawer-note" role="note">
              {note}
            </p>
          )}
          <Suspense fallback={<LoadingState label="Chargement du document…" rows={3} />}>
            {/* The cited Version, read by its id: never the document's latest in its place. */}
            <RecordPage
              id={citation.record_id}
              version={citation.version_id}
              onBack={close}
              onUnauthorized={onUnauthorized}
              highlight={anchorOf(citation).highlight}
            />
          </Suspense>
        </div>
      </div>
    </dialog>
  );
}
