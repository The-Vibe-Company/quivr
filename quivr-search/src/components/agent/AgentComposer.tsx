import { useEffect, useId, useRef, useState, type KeyboardEvent } from "react";
import { modelLabel, unsupportedScope, type AgentMode, type AgentScope } from "../../lib/agent";

const TYPE_LABELS = { text: "Textes", audio: "Audio", image: "Photos" } as const;

const MODES: Array<[AgentMode, string, string]> = [
  ["fast", "Rapide", "Quelques recherches, une réponse en quelques secondes"],
  ["deep", "Approfondi", "Plus de requêtes et de lectures avant de répondre"],
];

/**
 * The question box: the prompt, the model and the mode it is sent with, and
 * the scope the Explorer handed over, as chips that can each be removed.
 * Enter sends, Shift+Enter starts a new line.
 */
export function AgentComposer({
  value,
  onChange,
  onSubmit,
  onStop,
  busy,
  models,
  model,
  onModel,
  mode,
  onMode,
  scope,
  onScope,
  corpusName,
  onExplorer,
}: {
  value: string;
  onChange: (value: string) => void;
  onSubmit: () => void;
  onStop: () => void;
  busy: boolean;
  models: string[];
  model: string;
  onModel: (model: string) => void;
  mode: AgentMode;
  onMode: (mode: AgentMode) => void;
  scope: AgentScope;
  onScope: (scope: AgentScope) => void;
  corpusName: (id: string) => string;
  onExplorer?: () => void;
}) {
  const field = useRef<HTMLTextAreaElement>(null);
  // The box grows with the question, up to a few lines.
  useEffect(() => {
    const el = field.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight, 220)}px`;
  }, [value]);
  const keys = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if (event.key === "Enter" && !event.shiftKey && !event.nativeEvent.isComposing) {
      event.preventDefault();
      onSubmit();
    }
  };
  const chips = [
    ...scope.corpora.map((id) => ({
      key: `corpus:${id}`,
      label: corpusName(id),
      kind: "Corpus",
      remove: () => onScope({ ...scope, corpora: scope.corpora.filter((c) => c !== id) }),
    })),
    ...(scope.modality
      ? [
          {
            key: "modality",
            label: TYPE_LABELS[scope.modality],
            kind: "Type",
            remove: () => onScope({ ...scope, modality: undefined }),
          },
        ]
      : []),
    ...scope.predicates.map((p, i) => ({
      key: `filter:${i}:${p.filter.field}`,
      label: p.label,
      kind: "Filtre",
      remove: () => onScope({ ...scope, predicates: scope.predicates.filter((_, j) => j !== i) }),
    })),
  ];
  const unsupported = unsupportedScope(scope);
  const ready = !!value.trim() && !!model && !unsupported;

  return (
    <form
      className="agent-composer"
      data-busy={busy || undefined}
      onSubmit={(event) => {
        event.preventDefault();
        if (busy) onStop();
        else onSubmit();
      }}
    >
      {/* The way back to the Explorer outlives the chips: the saved search is still there. */}
      {(chips.length > 0 || onExplorer) && (
        <div className="agent-scope" role="group" aria-label="Périmètre de la recherche">
          {chips.map((chip) => (
            <span key={chip.key} className="agent-chip" data-unsupported={(chip.key === "modality" && !!unsupported) || undefined}>
              <span className="agent-chip-kind">{chip.kind}</span>
              <span className="agent-chip-label">{chip.label}</span>
              <button
                type="button"
                className="agent-chip-remove"
                aria-label={`Retirer ${chip.kind.toLowerCase()} ${chip.label}`}
                onClick={chip.remove}
              >
                <svg width={12} height={12} viewBox="0 0 24 24" aria-hidden="true">
                  <path d="M18 6 6 18M6 6l12 12" stroke="currentColor" strokeWidth={2} strokeLinecap="round" />
                </svg>
              </button>
            </span>
          ))}
          {onExplorer && (
            <button type="button" className="agent-chip-link" onClick={onExplorer}>
              Revenir à l’Explorer
            </button>
          )}
        </div>
      )}
      {unsupported && (
        <p className="agent-unsupported" role="alert" id="agent-unsupported">
          {unsupported}
        </p>
      )}
      <label className="visually-hidden" htmlFor="agent-prompt">
        Votre question
      </label>
      <textarea
        ref={field}
        id="agent-prompt"
        className="agent-prompt"
        rows={1}
        placeholder="Demandez une synthèse, une chronologie, une vérification…"
        value={value}
        maxLength={4000}
        onChange={(event) => onChange(event.target.value)}
        onKeyDown={keys}
        aria-keyshortcuts="Enter"
        aria-describedby={unsupported ? "agent-unsupported" : undefined}
      />
      <div className="agent-composer-bar">
        <ModelMenu models={models} model={model} onModel={onModel} />
        <div className="agent-modes" role="radiogroup" aria-label="Profondeur de recherche">
          {MODES.map(([value, label, tip]) => (
            <button
              key={value}
              type="button"
              role="radio"
              aria-checked={mode === value}
              title={tip}
              className="agent-mode"
              onClick={() => onMode(value)}
              onKeyDown={(event) => {
                if (event.key !== "ArrowLeft" && event.key !== "ArrowRight") return;
                event.preventDefault();
                const next = MODES[(MODES.findIndex(([v]) => v === value) + 1) % MODES.length][0];
                onMode(next);
                (event.currentTarget.parentElement?.querySelector(`[data-mode="${next}"]`) as HTMLElement | null)?.focus();
              }}
              data-mode={value}
              tabIndex={mode === value ? 0 : -1}
            >
              {label}
            </button>
          ))}
        </div>
        <span className="agent-composer-spacer" />
        {busy ? (
          <button type="submit" className="agent-send" data-action="stop" aria-label="Arrêter la recherche">
            <svg width={14} height={14} viewBox="0 0 24 24" aria-hidden="true">
              <rect x="6" y="6" width="12" height="12" rx="2.5" fill="currentColor" />
            </svg>
          </button>
        ) : (
          <button type="submit" className="agent-send" aria-label="Envoyer la question" disabled={!ready}>
            <svg width={16} height={16} viewBox="0 0 24 24" fill="none" aria-hidden="true">
              <path d="M12 19V5M5 12l7-7 7 7" stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeLinejoin="round" />
            </svg>
          </button>
        )}
      </div>
    </form>
  );
}

/** The model switcher: a button and a menu of the models the facade offers. */
function ModelMenu({ models, model, onModel }: { models: string[]; model: string; onModel: (model: string) => void }) {
  const [open, setOpen] = useState(false);
  const id = useId();
  const button = useRef<HTMLButtonElement>(null);
  const menu = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    menu.current?.querySelector<HTMLElement>('[aria-checked="true"], [role="menuitemradio"]')?.focus();
    const away = (event: PointerEvent) => {
      if (!menu.current?.contains(event.target as Node) && !button.current?.contains(event.target as Node)) setOpen(false);
    };
    document.addEventListener("pointerdown", away);
    return () => document.removeEventListener("pointerdown", away);
  }, [open]);
  if (models.length < 2)
    return (
      <span className="agent-model" data-static>
        <ModelGlyph />
        {modelLabel(model) || "Modèle indisponible"}
      </span>
    );
  const close = (focus = true) => {
    setOpen(false);
    if (focus) button.current?.focus();
  };
  const keys = (event: KeyboardEvent<HTMLDivElement>) => {
    const items = [...(menu.current?.querySelectorAll<HTMLElement>('[role="menuitemradio"]') || [])];
    const at = items.indexOf(document.activeElement as HTMLElement);
    const move = (to: number) => {
      event.preventDefault();
      items[(to + items.length) % items.length]?.focus();
    };
    if (event.key === "ArrowDown") move(at + 1);
    else if (event.key === "ArrowUp") move(at - 1);
    else if (event.key === "Home") move(0);
    else if (event.key === "End") move(items.length - 1);
    else if (event.key === "Escape") {
      event.preventDefault();
      event.stopPropagation();
      close();
    } else if (event.key === "Tab") close(false);
  };
  return (
    <div className="agent-model-wrap">
      <button
        ref={button}
        type="button"
        className="agent-model"
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={id}
        aria-label={`Modèle : ${modelLabel(model)}`}
        onClick={() => setOpen((o) => !o)}
        onKeyDown={(event) => {
          if (event.key === "ArrowDown" || event.key === "ArrowUp") {
            event.preventDefault();
            setOpen(true);
          }
        }}
      >
        <ModelGlyph />
        <span>{modelLabel(model)}</span>
        <svg width={12} height={12} viewBox="0 0 24 24" fill="none" aria-hidden="true" className="agent-model-caret">
          <path d="m6 9 6 6 6-6" stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      </button>
      {open && (
        <div ref={menu} id={id} className="agent-model-menu" role="menu" aria-label="Modèles" onKeyDown={keys}>
          {models.map((m) => (
            <button
              key={m}
              type="button"
              role="menuitemradio"
              aria-checked={m === model}
              className="agent-model-option"
              tabIndex={-1}
              onClick={() => {
                onModel(m);
                close();
              }}
            >
              <span className="agent-model-name">{modelLabel(m)}</span>
              <span className="agent-model-id">{m}</span>
              <svg width={14} height={14} viewBox="0 0 24 24" fill="none" aria-hidden="true" className="agent-model-check">
                <path d="m5 12 5 5L20 7" stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeLinejoin="round" />
              </svg>
            </button>
          ))}
        </div>
      )}
    </div>
  );
}

const ModelGlyph = () => (
  <svg width={14} height={14} viewBox="0 0 24 24" fill="none" aria-hidden="true" className="agent-model-glyph">
    <path
      d="M12 3l1.9 5.1L19 10l-5.1 1.9L12 17l-1.9-5.1L5 10l5.1-1.9z"
      stroke="currentColor"
      strokeWidth={1.6}
      strokeLinejoin="round"
    />
  </svg>
);
