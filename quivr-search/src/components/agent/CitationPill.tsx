import { useId, useRef, useState } from "react";
import { clockLabel, type CitationData } from "../../lib/agent";
import { formatAbsolute } from "../../lib/connectors";

const MODALITY_LABELS = { text: "Texte", audio: "Audio" } as const;

const when = (iso?: string) => {
  if (!iso) return "";
  const date = new Date(iso);
  return Number.isNaN(date.getTime()) ? "" : formatAbsolute(iso);
};

/** Where a citation sits: "Audio · 1:05" or "Texte". */
export const locator = (c: CitationData) =>
  c.modality === "audio" && c.start_ms !== undefined
    ? `${MODALITY_LABELS.audio} · ${clockLabel(c.start_ms)}`
    : MODALITY_LABELS[c.modality];

/**
 * A verified citation in the answer: `[n]` as a pill whose hover or focus
 * shows the source and the passage, and whose click opens it in place.
 */
export function CitationPill({
  citation,
  onOpen,
}: {
  citation: CitationData;
  onOpen: (from: HTMLElement | null) => void;
}) {
  const id = useId();
  const [shown, setShown] = useState(false);
  const leave = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const show = () => {
    clearTimeout(leave.current);
    setShown(true);
  };
  const hide = () => {
    clearTimeout(leave.current);
    leave.current = setTimeout(() => setShown(false), 120);
  };
  return (
    <span className="agent-cite" onMouseEnter={show} onMouseLeave={hide}>
      <button
        type="button"
        className="agent-cite-pill"
        data-modality={citation.modality}
        aria-describedby={shown ? id : undefined}
        aria-label={`Source ${citation.handle} : ${citation.title}`}
        onFocus={show}
        onBlur={hide}
        onKeyDown={(event) => {
          if (event.key === "Escape" && shown) {
            event.stopPropagation();
            setShown(false);
          }
        }}
        onClick={(event) => {
          setShown(false);
          onOpen(event.currentTarget);
        }}
      >
        {citation.handle}
      </button>
      {shown && (
        <span id={id} role="tooltip" className="agent-cite-card">
          <span className="agent-cite-card-head">
            <span className="agent-cite-card-title">{citation.title}</span>
            <VerifiedBadge />
          </span>
          <span className="agent-cite-card-meta">
            {[citation.source, when(citation.published_at), locator(citation)].filter(Boolean).join(" · ")}
          </span>
          <span className="agent-cite-card-quote" dir="auto">
            {citation.quote}
          </span>
        </span>
      )}
    </span>
  );
}

/**
 * A marker whose citation has not arrived yet while the answer streams: the
 * pill's size and number, inert, until the citation upgrades it in place.
 */
export const PendingPill = ({ handle }: { handle: number }) => (
  <span className="agent-cite">
    <span className="agent-cite-pill" data-pending="" aria-hidden="true">
      {handle}
    </span>
  </span>
);

/** A source under the answer, compact: its number, title and where. The passage is in the drawer. */
export function SourceCard({ citation, onOpen }: { citation: CitationData; onOpen: (from: HTMLElement | null) => void }) {
  return (
    <button
      type="button"
      className="agent-source"
      data-modality={citation.modality}
      onClick={(event) => onOpen(event.currentTarget)}
    >
      <span className="agent-source-handle" aria-hidden="true">
        {citation.handle}
      </span>
      <span className="agent-source-body">
        <span className="agent-source-title" dir="auto">
          <span className="visually-hidden">Source {citation.handle} : </span>
          {citation.title}
        </span>
        <span className="agent-source-meta">
          {[citation.source, when(citation.published_at), locator(citation)].filter(Boolean).join(" · ")}
        </span>
      </span>
    </button>
  );
}

export const VerifiedBadge = () => (
  <span className="agent-verified" title="Passage vérifié dans la version en vigueur">
    <svg width={12} height={12} viewBox="0 0 24 24" fill="none" aria-hidden="true">
      <path d="m5 12 5 5L20 7" stroke="currentColor" strokeWidth={2.4} strokeLinecap="round" strokeLinejoin="round" />
    </svg>
    Vérifié
  </span>
);
