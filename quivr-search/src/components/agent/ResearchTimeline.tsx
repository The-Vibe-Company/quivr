import { useEffect, useId, useRef, useState } from "react";
import { latencyLabel, PHASES, type PhaseData, type StepData } from "../../lib/agent";

const KIND_LABELS: Record<StepData["kind"], string> = {
  facets: "Facettes",
  search: "Recherche",
  read: "Lecture",
  lookup: "Vérification",
};
const MODE_LABELS = { lexical: "mots-clés", semantic: "sens", hybrid: "hybride" } as const;

/**
 * The research as the harness observed it: the phase it is in, and each
 * search, read and check with what it asked and what came back. It stays
 * open while the agent searches and folds once the answer starts, unless the
 * reader opened or closed it themselves.
 */
export function ResearchTimeline({
  phases,
  steps,
  sources,
  live,
  notes = [],
}: {
  phases: PhaseData[];
  steps: Array<StepData & { id: string }>;
  sources: number;
  live: boolean;
  /** Caveats said in the summary: a short label, the full message on hover. */
  notes?: Array<{ id: string; label: string; message: string }>;
}) {
  const id = useId();
  const [open, setOpen] = useState(live);
  const chosen = useRef(false);
  useEffect(() => {
    if (!chosen.current) setOpen(live);
  }, [live]);
  const status = new Map(phases.map((p) => [p.phase, p.status]));
  const current = [...PHASES].reverse().find(([phase]) => status.get(phase) === "active");
  const searches = steps.filter((s) => s.kind === "search").length;
  const summary = live
    ? current
      ? `${current[1]}…`
      : "Recherche en cours…"
    : [
        `${searches} recherche${searches > 1 ? "s" : ""}`,
        `${steps.length} étape${steps.length > 1 ? "s" : ""}`,
        `${sources} source${sources > 1 ? "s" : ""} vérifiée${sources > 1 ? "s" : ""}`,
      ].join(" · ");

  return (
    <section className="agent-timeline" data-live={live || undefined} aria-label="Déroulé de la recherche">
      <button
        type="button"
        className="agent-timeline-toggle"
        aria-expanded={open}
        aria-controls={id}
        onClick={() => {
          chosen.current = true;
          setOpen((o) => !o);
        }}
      >
        <span className="agent-timeline-pulse" aria-hidden="true" />
        <span className="agent-timeline-summary" aria-live={live ? "polite" : undefined}>
          {summary}
          {notes.map((n) => (
            <span key={n.id} className="agent-timeline-note" title={n.message}>
              {" · "}
              {n.label}
            </span>
          ))}
        </span>
        <svg width={14} height={14} viewBox="0 0 24 24" fill="none" aria-hidden="true" className="agent-timeline-caret">
          <path d="m6 9 6 6 6-6" stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      </button>
      <div id={id} className="agent-timeline-body" hidden={!open}>
        <ol className="agent-phases" aria-label="Étapes">
          {PHASES.map(([phase, label]) => (
            <li key={phase} className="agent-phase" data-status={status.get(phase) || "pending"}>
              <span className="agent-phase-dot" aria-hidden="true" />
              <span className="agent-phase-label">{label}</span>
              <span className="visually-hidden">
                {status.get(phase) === "done" ? " (terminée)" : status.get(phase) === "active" ? " (en cours)" : " (à venir)"}
              </span>
            </li>
          ))}
        </ol>
        {steps.length > 0 && (
          <ol className="agent-steps" aria-label="Recherches et lectures">
            {steps.map((step) => (
              <ToolStepCard key={step.id} step={step} />
            ))}
          </ol>
        )}
      </div>
    </section>
  );
}

export function ToolStepCard({ step }: { step: StepData }) {
  const what =
    step.kind === "read"
      ? step.title || step.record_id || "Document"
      : step.kind === "lookup"
        ? step.title || "Citations contre le texte en vigueur"
        : step.query || (step.kind === "facets" ? "Répartition du corpus" : "");
  return (
    <li className="agent-step" data-kind={step.kind} data-status={step.status}>
      <span className="agent-step-icon" aria-hidden="true">
        <StepIcon kind={step.kind} />
      </span>
      <div className="agent-step-main">
        <p className="agent-step-line">
          <span className="agent-step-kind">{KIND_LABELS[step.kind]}</span>
          <span className="agent-step-what" dir="auto">
            {step.kind === "search" && what ? `« ${what} »` : what}
          </span>
        </p>
        {!!(step.mode || step.corpora?.length || step.filters?.length) && (
          <p className="agent-step-meta">
            {step.mode && <span>{MODE_LABELS[step.mode]}</span>}
            {!!step.corpora?.length && (
              <span>
                {step.corpora.length} corpus
              </span>
            )}
            {step.filters?.map((f) => (
              <span key={f} className="agent-step-filter">
                {f}
              </span>
            ))}
          </p>
        )}
      </div>
      <span className="agent-step-figures">
        {step.status === "running" ? (
          <span className="agent-spinner" role="status" aria-label="En cours" />
        ) : step.status === "error" ? (
          <span className="agent-step-badge" data-tone="error">
            Échec
          </span>
        ) : (
          <>
            {step.hits !== undefined && (
              <span className="agent-step-badge">
                {step.hits} résultat{step.hits > 1 ? "s" : ""}
              </span>
            )}
            {step.latency_ms !== undefined && (
              <span className="agent-step-badge" data-tone="quiet">
                {latencyLabel(step.latency_ms)}
              </span>
            )}
          </>
        )}
      </span>
    </li>
  );
}

function StepIcon({ kind }: { kind: StepData["kind"] }) {
  const common = { stroke: "currentColor", strokeWidth: 1.7, strokeLinecap: "round" as const, strokeLinejoin: "round" as const };
  return (
    <svg width={14} height={14} viewBox="0 0 24 24" fill="none">
      {kind === "search" ? (
        <>
          <circle cx="10" cy="10" r="6" {...common} />
          <path d="m20 20-5.5-5.5" {...common} />
        </>
      ) : kind === "read" ? (
        <path d="M4 5h6a2 2 0 0 1 2 2v12a2 2 0 0 0-2-2H4zM20 5h-6a2 2 0 0 0-2 2v12a2 2 0 0 1 2-2h6z" {...common} />
      ) : kind === "lookup" ? (
        <path d="M12 3l7 3v5c0 4.5-3 8-7 10-4-2-7-5.5-7-10V6zM9 12l2 2 4-4" {...common} />
      ) : (
        <path d="M4 6h16M7 12h10M10 18h4" {...common} />
      )}
    </svg>
  );
}
