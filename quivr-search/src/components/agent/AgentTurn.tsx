import { lazy, memo, Suspense, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import type { CaveatData, CitationData, PhaseData, ResearchUIMessage, StepData } from "../../lib/agent";
import { modelLabel } from "../../lib/agent";
import { fieldLabel } from "../../lib/corpora";
import { ResearchTimeline } from "./ResearchTimeline";
import { loadMarkdown } from "./loadMarkdown";
import { SourceCard } from "./CitationPill";

// Streamdown and its Markdown parsers load with the first answer, not with the page.
const MarkdownMessage = lazy(() => loadMarkdown().then((m) => ({ default: m.MarkdownMessage })));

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
  onRegenerate,
}: {
  message: ResearchUIMessage;
  streaming: boolean;
  last: boolean;
  fallbackModel: string;
  corpusName: (id: string) => string;
  onInspect: (citation: CitationData, from: HTMLElement | null) => void;
  onRegenerate?: () => void;
}) {
  const view = useMemo(() => {
    const phases: PhaseData[] = [];
    const steps: Array<StepData & { id: string }> = [];
    const caveats: CaveatData[] = [];
    const citations = new Map<number, CitationData>();
    let text = "";
    message.parts.forEach((part, i) => {
      if (part.type === "text") text += part.text;
      else if (part.type === "data-phase") phases.push(part.data);
      else if (part.type === "data-step") steps.push({ ...part.data, id: part.id || `step-${i}` });
      else if (part.type === "data-caveat") caveats.push(part.data);
      else if (part.type === "data-citation") citations.set(part.data.handle, part.data);
    });
    return { phases, steps, caveats, citations, text };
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
  const timeline = view.phases.length > 0 || view.steps.length > 0;
  // Without a summary line to carry them, folded caveats keep their box.
  const folded = timeline ? view.caveats.filter((c) => FOLDED[c.kind]) : [];
  const boxed = view.caveats.filter((c) => !folded.includes(c));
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
          steps={view.steps}
          sources={sources.length}
          live={streaming && !view.text}
          notes={folded.map((c) => ({ id: c.id, label: FOLDED[c.kind]!(c.count), message: c.message }))}
        />
      )}
      {boxed.map((caveat) => (
        <Caveat key={caveat.id} caveat={caveat} corpusName={corpusName} />
      ))}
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
