import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useChat } from "@ai-sdk/react";
import { DefaultChatTransport } from "ai";
import {
  initialModel,
  modelLabel,
  requestBody,
  saveModel,
  scopeOfHandoff,
  type AgentHandoff,
  type AgentMode,
  type AgentScope,
  type AgentSession,
  type CitationData,
  type ResearchUIMessage,
} from "../../lib/agent";
import type { Corpus } from "../../lib/corpora";
import { AgentComposer } from "./AgentComposer";
import { AgentTurn } from "./AgentTurn";
import { SourceDrawer } from "./SourceDrawer";
import { loadMarkdown } from "./loadMarkdown";
import "../../agent.css";

/** Neutral starters: they read any corpus of news, documents or recordings. */
const STARTERS: Array<{ title: string; prompt: string }> = [
  {
    title: "Faire le point",
    prompt: "Quels sont les faits marquants de la semaine dans mes sources, avec leurs dates ?",
  },
  {
    title: "Retracer une chronologie",
    prompt: "Retrace la chronologie des intempéries signalées récemment, source par source.",
  },
  {
    title: "Comparer des versions",
    prompt: "Quels documents ont été corrigés depuis leur première publication, et qu’est-ce qui a changé ?",
  },
  {
    title: "Vérifier une affirmation",
    prompt: "Trouve les passages qui confirment ou contredisent : « les transports ont été interrompus ».",
  },
];

// The facade's answer to a refused stream, in words a reader can act on.
async function refusal(response: Response) {
  let code = "";
  try {
    const data = (await response.clone().json()) as { code?: string; message?: string };
    code = data.code || "";
  } catch {
    code = "";
  }
  if (response.status === 400 && code.includes("model")) return "Ce modèle n’est plus proposé. Choisissez-en un autre.";
  if (response.status === 503) return "L’agent est indisponible pour le moment.";
  if (response.status === 429) return "L’agent est très demandé. Réessayez dans un instant.";
  return "La recherche n’a pas pu aboutir. Réessayez.";
}

export function AgentView({
  session,
  corpora,
  handoff,
  onHandoff,
  onExplorer,
  onUnauthorized,
}: {
  session: AgentSession;
  corpora: Corpus[];
  /** What the Explorer handed over, once. */
  handoff: AgentHandoff | null;
  onHandoff: () => void;
  /** Opens the Explorer on its address, or on a document. */
  onExplorer: (params: string, record?: string) => void;
  onUnauthorized: () => void;
}) {
  const models = session.agent_models || [];
  const [model, setModel] = useState(() => initialModel(session));
  const [mode, setMode] = useState<AgentMode>("fast");
  const [scope, setScope] = useState<AgentScope>(() =>
    handoff ? scopeOfHandoff(handoff) : { corpora: [], predicates: [] },
  );
  const [input, setInput] = useState(handoff?.query || "");
  const [inspected, setInspected] = useState<CitationData | null>(null);
  const opener = useRef<HTMLElement | null>(null);

  // A handoff that arrives while the page is open replaces the scope.
  const taken = useRef(handoff);
  useEffect(() => {
    if (!handoff) return;
    if (taken.current !== handoff) {
      setScope(scopeOfHandoff(handoff));
      setInput(handoff.query);
    }
    taken.current = handoff;
    onHandoff();
    requestAnimationFrame(() => document.getElementById("agent-prompt")?.focus());
  }, [handoff, onHandoff]);

  // The request reads the latest pick when sent, not when the hook was made.
  const latest = useRef({ model, mode, scope });
  latest.current = { model, mode, scope };
  const unauthorized = useRef(onUnauthorized);
  unauthorized.current = onUnauthorized;
  const transport = useMemo(
    () =>
      new DefaultChatTransport<ResearchUIMessage>({
        api: "/demo/agent/stream",
        credentials: "same-origin",
        body: () => requestBody(latest.current.model, latest.current.mode, latest.current.scope),
        fetch: async (input, init) => {
          const response = await fetch(input, init);
          if (response.status === 401) {
            unauthorized.current();
            throw new Error("Votre session a expiré.");
          }
          if (!response.ok) throw new Error(await refusal(response));
          return response;
        },
      }),
    [],
  );
  const { messages, sendMessage, status, stop, regenerate, error, clearError } = useChat<ResearchUIMessage>({
    transport,
    experimental_throttle: 50,
  });
  const busy = status === "submitted" || status === "streaming";

  // The answer renderer loads while the first question is typed.
  const typing = !!input;
  useEffect(() => {
    if (typing) void loadMarkdown().catch(() => {});
  }, [typing]);

  const pick = useCallback((next: string) => {
    setModel(next);
    saveModel(next);
  }, []);
  const send = useCallback(
    (text: string) => {
      const prompt = text.trim();
      if (!prompt || busy || !model) return;
      clearError();
      void sendMessage({ text: prompt });
      setInput("");
    },
    [busy, model, sendMessage, clearError],
  );
  const inspect = useCallback((citation: CitationData, from: HTMLElement | null) => {
    opener.current = from;
    setInspected(citation);
  }, []);
  const closeInspector = useCallback(() => {
    setInspected(null);
    // Back to the pill or source card that opened it.
    const from = opener.current;
    requestAnimationFrame(() => from?.isConnected && from.focus());
  }, []);

  // New content follows the reader down unless they scrolled up to read.
  const end = useRef<HTMLDivElement>(null);
  const pinned = useRef(true);
  useEffect(() => {
    const onScroll = () => {
      pinned.current = window.innerHeight + window.scrollY >= document.documentElement.scrollHeight - 160;
    };
    window.addEventListener("scroll", onScroll, { passive: true });
    return () => window.removeEventListener("scroll", onScroll);
  }, []);
  useEffect(() => {
    if (pinned.current && messages.length) end.current?.scrollIntoView({ block: "end" });
  }, [messages]);

  const names = useMemo(() => new Map(corpora.map((c) => [c.corpus_id, c.name])), [corpora]);
  const composer = (
    <AgentComposer
      value={input}
      onChange={setInput}
      onSubmit={() => send(input)}
      onStop={() => void stop()}
      busy={busy}
      models={models}
      model={model}
      onModel={pick}
      mode={mode}
      onMode={setMode}
      scope={scope}
      onScope={setScope}
      corpusName={(id) => names.get(id) || id}
      onExplorer={scope.explorerParams !== undefined ? () => onExplorer(scope.explorerParams || "") : undefined}
    />
  );
  const lastAssistant = messages.map((m) => m.role).lastIndexOf("assistant");

  return (
    <main className="board agent-board" data-empty={!messages.length || undefined}>
      <h1 className="visually-hidden">Agent de recherche</h1>
      {!messages.length ? (
        <section className="agent-welcome" aria-labelledby="agent-welcome-title">
          <p className="agent-eyebrow">
            <span className="agent-eyebrow-dot" aria-hidden="true" />
            Recherche documentaire
          </p>
          <h2 id="agent-welcome-title" className="agent-hero">
            Posez une question, l’agent cherche et cite ses sources.
          </h2>
          <p className="agent-lede">
            Il interroge vos corpus, lit les passages utiles et ne garde que les citations vérifiées dans le texte
            d’origine.
          </p>
          {composer}
          <ul className="agent-starters" aria-label="Exemples de questions">
            {STARTERS.map((s) => (
              <li key={s.title}>
                <button
                  type="button"
                  className="agent-starter"
                  onClick={() => {
                    setInput(s.prompt);
                    document.getElementById("agent-prompt")?.focus();
                  }}
                >
                  <span className="agent-starter-title">{s.title}</span>
                  <span className="agent-starter-text">{s.prompt}</span>
                </button>
              </li>
            ))}
          </ul>
        </section>
      ) : (
        <div className="agent-thread">
          <ol className="agent-turns" aria-label="Conversation">
            {messages.map((message, i) => (
              <AgentTurn
                key={message.id}
                message={message}
                streaming={busy && i === messages.length - 1}
                last={i === lastAssistant}
                fallbackModel={modelLabel(model)}
                onInspect={inspect}
                onRegenerate={i === lastAssistant && !busy ? () => void regenerate() : undefined}
              />
            ))}
            {status === "submitted" && messages.at(-1)?.role === "user" && (
              <li className="agent-turn" data-role="assistant" aria-busy="true">
                <p className="agent-pending" role="status">
                  <span className="agent-spinner" aria-hidden="true" />
                  L’agent prépare sa recherche…
                </p>
              </li>
            )}
          </ol>
          {error && (
            <div className="agent-error" role="alert">
              <p>
                <strong>La recherche s’est interrompue.</strong> {error.message}
              </p>
              <button type="button" className="button small" onClick={() => void regenerate()}>
                Réessayer
              </button>
            </div>
          )}
          <div ref={end} />
          <div className="agent-dock">{composer}</div>
        </div>
      )}
      {inspected && (
        <SourceDrawer
          citation={inspected}
          corpusName={(id) => names.get(id) || id}
          onClose={closeInspector}
          onExplorer={(record) => onExplorer("", record)}
          onUnauthorized={onUnauthorized}
        />
      )}
    </main>
  );
}
