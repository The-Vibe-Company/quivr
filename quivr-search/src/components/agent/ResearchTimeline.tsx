import { useEffect, useId, useRef, useState } from "react";
import { ScrollRow } from "./ScrollRow";
import { latencyLabel, PHASES, type CitationData, type FoundRecord, type PhaseData, type StepData } from "../../lib/agent";

const KIND_LABELS: Record<StepData["kind"], string> = {
  facets: "Facettes",
  search: "Recherche",
  read: "Lecture",
  lookup: "Vérification",
};
const MODE_LABELS = { lexical: "mots-clés", semantic: "sens", hybrid: "hybride" } as const;

/** One line of the research as the stream told it, in the order it arrived. */
export type TraceItem = { id: string; narration: string } | { id: string; step: StepData };

const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n > 1 ? many : one}`;

/** "0:07", "1:32": elapsed time as a running clock. */
export function clockOf(ms: number) {
  const s = Math.max(0, Math.floor(ms / 1000));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
}

/** The running counters of a trace: searches made, documents seen, passages checked and kept. */
export function traceCounts(trace: TraceItem[]) {
  const records = new Set<string>();
  let searches = 0;
  let checked: number | undefined;
  let kept: number | undefined;
  for (const item of trace) {
    if (!("step" in item)) continue;
    const { step } = item;
    if (step.kind === "search" && step.status !== "error") searches++;
    for (const f of step.found ?? []) records.add(f.record_id);
    if (step.kind === "read" && step.status === "done" && step.record_id) records.add(step.record_id);
    if (step.kind === "lookup" && step.status === "done" && step.checked !== undefined) {
      checked = Math.max(checked ?? 0, step.checked);
      kept = step.hits;
    }
  }
  return { searches, documents: records.size, checked, kept };
}

/** A clock that ticks once a second while `live`, so running steps and the total count up. */
function useTicker(live: boolean, now: () => number) {
  const [, setAt] = useState(0);
  useEffect(() => {
    if (!live) return;
    const timer = window.setInterval(() => setAt(now()), 1000);
    return () => window.clearInterval(timer);
  }, [live, now]);
}

const defaultNow = () => performance.now();

/**
 * The research as the harness observed it, live: the phase it is in, the
 * sentences the agent chose to say about its next move, each search with the
 * documents it found, each read and the verification. It stays open while the
 * agent searches and folds into one summary line once the answer starts,
 * unless the reader opened or closed it themselves. Nothing here is the
 * model's private reasoning: every line is a sanitized part of the stream.
 */
export function ResearchTimeline({
  phases,
  trace,
  sources,
  live,
  notes = [],
  cited,
  onOpen,
  corpusName,
  now = defaultNow,
}: {
  phases: PhaseData[];
  trace: TraceItem[];
  sources: number;
  live: boolean;
  /** Caveats said in the summary: a short label, the full message on hover. */
  notes?: Array<{ id: string; label: string; message: string }>;
  /** The answer's citations by Record: a found document that is cited opens its passage. */
  cited?: ReadonlyMap<string, CitationData>;
  onOpen?: (citation: CitationData, from: HTMLElement | null) => void;
  corpusName?: (id: string) => string;
  /** The clock, in milliseconds; injected by tests. */
  now?: () => number;
}) {
  const id = useId();
  const [open, setOpen] = useState(live);
  const chosen = useRef(false);
  useEffect(() => {
    if (!chosen.current) setOpen(live);
  }, [live]);

  // When each line was first seen, and when the research started and ended, on this page.
  const seen = useRef(new Map<string, number>());
  const started = useRef<number | undefined>(undefined);
  const [ended, setEnded] = useState<number | undefined>(undefined);
  useTicker(live, now);
  const at = now();
  if (live && started.current === undefined) started.current = now();
  for (const item of trace) if (!seen.current.has(item.id)) seen.current.set(item.id, now());
  useEffect(() => {
    if (!live && started.current !== undefined) setEnded((was) => was ?? now());
  }, [live, now]);
  const elapsed = started.current === undefined ? undefined : (live ? at : (ended ?? at)) - started.current;

  const status = new Map(phases.map((p) => [p.phase, p.status]));
  const current = [...PHASES].reverse().find(([phase]) => status.get(phase) === "active");
  const counts = traceCounts(trace);
  const narration = [...trace].reverse().find((item): item is { id: string; narration: string } => "narration" in item);
  const summary = live
    ? current
      ? `${current[1]}…`
      : "Recherche en cours…"
    : [
        plural(counts.searches, "recherche"),
        plural(counts.documents, "document vu", "documents vus"),
        plural(sources, "source vérifiée", "sources vérifiées"),
        ...(elapsed !== undefined && elapsed >= 1000 ? [latencyLabel(elapsed)] : []),
      ].join(" · ");
  const stats = [
    plural(counts.searches, "recherche"),
    plural(counts.documents, "document vu", "documents vus"),
    ...(counts.checked !== undefined ? [plural(counts.checked, "passage vérifié", "passages vérifiés")] : []),
  ];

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
        <span className="agent-timeline-summary">
          {summary}
          {notes.map((n) => (
            <span key={n.id} className="agent-timeline-note" title={n.message}>
              {" · "}
              {n.label}
            </span>
          ))}
        </span>
        {live && elapsed !== undefined && (
          <span className="agent-timeline-clock" aria-hidden="true">
            {clockOf(elapsed)}
          </span>
        )}
        <svg width={14} height={14} viewBox="0 0 24 24" fill="none" aria-hidden="true" className="agent-timeline-caret">
          <path d="m6 9 6 6 6-6" stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      </button>
      {/* Only the agent's own sentences are announced, not every row or chip. */}
      <p className="visually-hidden" aria-live="polite">
        {live && narration ? narration.narration : ""}
      </p>
      <div id={id} className="agent-timeline-body" hidden={!open}>
        <div className="agent-activity-head">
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
          <p className="agent-activity-stats">
            {stats.map((s) => (
              <span key={s.replace(/^\d+ /u, "")}>{s}</span>
            ))}
          </p>
        </div>
        {trace.length > 0 && (
          <ol className="agent-steps" aria-label="Recherches et lectures">
            {trace.map((item) =>
              "narration" in item ? (
                <li key={item.id} className="agent-narration" dir="auto">
                  {item.narration}
                </li>
              ) : (
                <ToolStepCard
                  key={item.id}
                  step={item.step}
                  running={live && item.step.status === "running" ? at - (seen.current.get(item.id) ?? at) : undefined}
                  cited={cited}
                  onOpen={onOpen}
                  corpusName={corpusName}
                />
              ),
            )}
          </ol>
        )}
      </div>
    </section>
  );
}

/** What a step did, in a reader's words. */
function stepWhat(step: StepData): string {
  if (step.kind === "read") return `« ${step.title || step.record_id || "Document"} »`;
  if (step.kind === "lookup") {
    if (step.checked !== undefined && step.status === "done")
      return `${plural(step.checked, "passage vérifié", "passages vérifiés")}, ${plural(step.hits ?? 0, "retenu")}`;
    return step.title || "Citations contre le texte en vigueur";
  }
  if (step.kind === "search") return step.query ? `« ${step.query} »` : "";
  return step.query || "Répartition du corpus";
}

export function ToolStepCard({
  step,
  running,
  cited,
  onOpen,
  corpusName = (c) => c,
}: {
  step: StepData;
  /** Milliseconds this step has been running, while live. */
  running?: number;
  cited?: ReadonlyMap<string, CitationData>;
  onOpen?: (citation: CitationData, from: HTMLElement | null) => void;
  corpusName?: (id: string) => string;
}) {
  const corpora = step.corpora ?? [];
  return (
    <li className="agent-step" data-kind={step.kind} data-status={step.status}>
      <span className="agent-step-icon" aria-hidden="true">
        <StepIcon kind={step.kind} />
      </span>
      <div className="agent-step-main">
        <p className="agent-step-line">
          <span className="agent-step-kind">{step.kind === "read" ? "Lecture de" : KIND_LABELS[step.kind]}</span>
          <span className="agent-step-what" dir="auto">
            {stepWhat(step)}
          </span>
        </p>
        {!!(step.mode || corpora.length || step.filters?.length) && (
          <p className="agent-step-meta">
            {step.mode && <span>{MODE_LABELS[step.mode]}</span>}
            {corpora.length > 0 && (
              <span title={corpora.map(corpusName).join(", ")}>
                {corpora.length > 2 ? `${corpora.length} corpus` : corpora.map(corpusName).join(", ")}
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
          <>
            <span className="agent-spinner" role="status" aria-label="En cours" />
            {running !== undefined && running >= 1000 && (
              <span className="agent-step-badge" data-tone="quiet" aria-hidden="true">
                {Math.floor(running / 1000)} s
              </span>
            )}
          </>
        ) : step.status === "error" ? (
          <span className="agent-step-badge" data-tone="error" title={step.message}>
            Échec
          </span>
        ) : (
          <>
            {step.hits !== undefined && step.kind !== "lookup" && (
              <span className="agent-step-badge">{plural(step.hits, "résultat")}</span>
            )}
            {step.latency_ms !== undefined && (
              <span className="agent-step-badge" data-tone="quiet">
                {latencyLabel(step.latency_ms)}
              </span>
            )}
          </>
        )}
      </span>
      {!!step.found?.length && (
        <ScrollRow className="agent-found" label="Documents trouvés">
          {step.found.map((doc, i) => (
            <li key={doc.record_id} style={{ animationDelay: `${Math.min(i, 7) * 40}ms` }}>
              <FoundChip doc={doc} citation={cited?.get(doc.record_id)} onOpen={onOpen} />
            </li>
          ))}
        </ScrollRow>
      )}
    </li>
  );
}

const shortDate = (iso?: string) => {
  if (!iso) return "";
  const date = new Date(iso.length === 10 ? `${iso}T00:00:00Z` : iso);
  return Number.isNaN(date.getTime()) ? "" : date.toLocaleDateString("fr-FR", { day: "numeric", month: "short", year: "numeric", timeZone: "UTC" });
};

/** A tint from 0 to 5 that stays the same for the same source. */
const tintOf = (text: string) => [...text].reduce((h, c) => (h * 31 + c.codePointAt(0)!) >>> 0, 7) % 6;

/**
 * A document a search found: its initial, title, source and date. A cited
 * one is a button that opens the cited passage; the others are plain text.
 */
export function FoundChip({
  doc,
  citation,
  onOpen,
}: {
  doc: FoundRecord;
  citation?: CitationData;
  onOpen?: (citation: CitationData, from: HTMLElement | null) => void;
}) {
  const origin = doc.source || doc.title;
  const initial = (origin.match(/[\p{L}\p{N}]/u)?.[0] ?? "•").toLocaleUpperCase("fr");
  const meta = [doc.source, shortDate(doc.published_at), doc.modality === "audio" ? "audio" : ""].filter(Boolean).join(" · ");
  const body = (
    <>
      <span className="agent-found-initial" data-tint={tintOf(origin)} aria-hidden="true">
        {initial}
      </span>
      <span className="agent-found-text">
        <span className="agent-found-title" dir="auto">
          {doc.title}
        </span>
        {meta && <span className="agent-found-meta">{meta}</span>}
      </span>
    </>
  );
  if (citation && onOpen)
    return (
      <button
        type="button"
        className="agent-found-chip"
        data-cited=""
        title={`${doc.title} : ouvrir la source citée`}
        onClick={(event) => onOpen(citation, event.currentTarget)}
      >
        {body}
        <span className="visually-hidden"> (source citée {citation.handle})</span>
      </button>
    );
  return (
    <span className="agent-found-chip" title={doc.title}>
      {body}
    </span>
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
