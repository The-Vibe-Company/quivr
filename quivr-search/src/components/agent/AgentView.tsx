import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useChat } from "@ai-sdk/react";
import { DefaultChatTransport } from "ai";
import {
  initialModel,
  modelLabel,
  requestBody,
  saveModel,
  sameScope,
  unsupportedScope,
  scopeOfHandoff,
  type AgentHandoff,
  type AgentMode,
  type AgentScope,
  type AgentSession,
  type CitationAnchor,
  type CitationData,
  type ResearchUIMessage,
} from "../../lib/agent";
import type { Corpus } from "../../lib/corpora";
import { AgentComposer } from "./AgentComposer";
import { useFollowBottom } from "./followBottom";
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
  let said = "";
  try {
    const data = (await response.clone().json()) as { error?: string };
    said = typeof data.error === "string" ? data.error : "";
  } catch {
    said = "";
  }
  if (response.status === 400 && said.includes("model")) return "Ce modèle n’est plus proposé. Choisissez-en un autre.";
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
  onExplorer: (params: string, anchor?: CitationAnchor) => void;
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
  // The scope the last question was sent with. A retry or a regeneration
  // repeats that question over the same corpora and filters, and puts the
  // chooser back on them so what is shown is what is sent; a new question
  // takes the chooser's.
  const sent = useRef<AgentScope>(scope);
  // Where the conversation in that scope starts. Every turn stays on screen,
  // but the model only reads the turns asked in the scope of the question:
  // an answer drawn from one corpus is never context for a question about
  // another. A question in a new scope starts a new conversation.
  const from = useRef(0);
  const unauthorized = useRef(onUnauthorized);
  unauthorized.current = onUnauthorized;
  const transport = useMemo(
    () =>
      new DefaultChatTransport<ResearchUIMessage>({
        api: "/demo/agent/stream",
        credentials: "same-origin",
        prepareSendMessagesRequest: ({ id, messages, trigger, messageId }) => ({
          body: {
            ...requestBody(latest.current.model, latest.current.mode, sent.current),
            id,
            messages: messages.slice(from.current),
            trigger,
            messageId,
          },
        }),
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
  const count = useRef(0);
  count.current = messages.length;

  // The answer renderer loads while the first question is typed.
  const typing = !!input;
  useEffect(() => {
    if (typing) void loadMarkdown().catch(() => {});
  }, [typing]);

  const pick = useCallback((next: string) => {
    setModel(next);
    saveModel(next);
  }, []);
  // New content follows the reader down unless they scrolled up to read.
  const [thread, setThread] = useState<HTMLDivElement | null>(null);
  const follow = useFollowBottom(thread, busy);
  // A retry repeats the question over the scope it was sent with, shown again in the chooser.
  const retry = useCallback(() => {
    if (unsupportedScope(sent.current)) return;
    setScope(sent.current);
    follow();
    void regenerate();
  }, [regenerate, follow]);
  const send = useCallback(
    (text: string) => {
      const prompt = text.trim();
      // A scope the agent cannot search is never sent, nor quietly widened.
      if (!prompt || busy || !model || unsupportedScope(latest.current.scope)) return;
      clearError();
      if (!sameScope(latest.current.scope, sent.current)) from.current = count.current;
      sent.current = latest.current.scope;
      follow();
      void sendMessage({ text: prompt });
      setInput("");
    },
    [busy, model, sendMessage, clearError, follow],
  );
  const inspect = useCallback((citation: CitationData) => setInspected(citation), []);
  // The drawer and the player give the focus back to what opened them.
  const closeInspector = useCallback(() => setInspected(null), []);
  // A photo's document opens in the Explorer at the Version the photo came from.
  const openRecord = useCallback(
    (record: string, version: string) => onExplorer("", { record, version }),
    [onExplorer],
  );

  const names = useMemo(() => new Map(corpora.map((c) => [c.corpus_id, c.name])), [corpora]);
  const corpusName = useCallback((id: string) => names.get(id) || id, [names]);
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
      corpora={corpora}
      corpusName={corpusName}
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
        <div className="agent-thread" ref={setThread}>
          <ol className="agent-turns" aria-label="Conversation">
            {messages.map((message, i) => (
              <AgentTurn
                key={message.id}
                message={message}
                streaming={busy && i === messages.length - 1}
                last={i === lastAssistant}
                fallbackModel={modelLabel(model)}
                corpusName={corpusName}
                onInspect={inspect}
                onOpenRecord={openRecord}
                onUnauthorized={onUnauthorized}
                onRegenerate={i === lastAssistant && !busy ? retry : undefined}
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
              <button type="button" className="button small" onClick={retry}>
                Réessayer
              </button>
            </div>
          )}
          <div className="agent-dock">{composer}</div>
        </div>
      )}
      {inspected && (
        <SourceDrawer
          citation={inspected}
          onClose={closeInspector}
          onExplorer={(anchor) => onExplorer("", anchor)}
          onUnauthorized={onUnauthorized}
        />
      )}
    </main>
  );
}
