import { useEffect, useId, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { modelLabel, unsupportedScope, type AgentMode, type AgentScope } from "../../lib/agent";

const TYPE_LABELS = { text: "Textes", audio: "Audio", image: "Photos" } as const;

const MODES: Array<[AgentMode, string, string]> = [
  ["fast", "Rapide", "Quelques recherches, une réponse en quelques secondes"],
  ["deep", "Approfondi", "Plus de requêtes et de lectures avant de répondre"],
];

/**
 * The question box: the prompt, the model, the corpus and the mode it is
 * sent with, and the rest of the scope the Explorer handed over, as chips
 * that can each be removed. Enter sends, Shift+Enter starts a new line.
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
  corpora,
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
  /** The corpora the demo reads, to choose from. */
  corpora: Array<{ corpus_id: string; name: string }>;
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
  // The corpora are the chooser's; the chips are the rest of the scope.
  const chips = [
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
  // Back to every corpus, every type and no filter; the saved Explorer search stays reachable.
  const narrowed = scope.corpora.length > 0 || chips.length > 0;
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
      {(narrowed || onExplorer) && (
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
          {narrowed && (
            <button
              type="button"
              className="agent-chip-link"
              onClick={() => onScope({ corpora: [], predicates: [], explorerParams: scope.explorerParams })}
            >
              Réinitialiser le périmètre
            </button>
          )}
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
        <CorpusMenu
          corpora={corpora}
          picked={scope.corpora}
          corpusName={corpusName}
          onPick={(picked) => onScope({ ...scope, corpora: picked })}
        />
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

interface MenuOption {
  value: string;
  label: string;
  detail?: string;
}

/**
 * A button and a menu of single choices (the model, the corpus). Only one
 * option is ever checked, or none when the current value is not one of them.
 * A list of fewer than two options is shown as a plain label.
 */
function PickMenu({
  name,
  menuName,
  options,
  value,
  label,
  onPick,
  glyph,
  className = "",
}: {
  /** Prefix of the button's accessible name: "Modèle", "Corpus". */
  name: string;
  menuName: string;
  options: MenuOption[];
  value: string | undefined;
  /** What the button says. */
  label: string;
  onPick: (value: string) => void;
  glyph: ReactNode;
  /** Added to the wrapper, for the layout of one menu. */
  className?: string;
}) {
  const [open, setOpen] = useState(false);
  const id = useId();
  const button = useRef<HTMLButtonElement>(null);
  const menu = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    // The checked option, else the first: a selector list would match the first in document order.
    (menu.current?.querySelector<HTMLElement>('[aria-checked="true"]') ?? menu.current?.querySelector<HTMLElement>('[role="menuitemradio"]'))?.focus();
    const away = (event: PointerEvent) => {
      if (!menu.current?.contains(event.target as Node) && !button.current?.contains(event.target as Node)) setOpen(false);
    };
    document.addEventListener("pointerdown", away);
    return () => document.removeEventListener("pointerdown", away);
  }, [open]);
  if (options.length < 2)
    return (
      <span className={`agent-model ${className}`.trim()} data-static>
        {glyph}
        {label}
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
    <div className={`agent-model-wrap ${className}`.trim()}>
      <button
        ref={button}
        type="button"
        className="agent-model"
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={id}
        aria-label={`${name} : ${label}`}
        onClick={() => setOpen((o) => !o)}
        onKeyDown={(event) => {
          if (event.key === "ArrowDown" || event.key === "ArrowUp") {
            event.preventDefault();
            setOpen(true);
          }
        }}
      >
        {glyph}
        <span>{label}</span>
        <svg width={12} height={12} viewBox="0 0 24 24" fill="none" aria-hidden="true" className="agent-model-caret">
          <path d="m6 9 6 6 6-6" stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      </button>
      {open && (
        <div ref={menu} id={id} className="agent-model-menu" role="menu" aria-label={menuName} onKeyDown={keys}>
          {options.map((o) => (
            <button
              key={o.value}
              type="button"
              role="menuitemradio"
              aria-checked={o.value === value}
              className="agent-model-option"
              tabIndex={-1}
              onClick={() => {
                onPick(o.value);
                close();
              }}
            >
              <span className="agent-model-name">{o.label}</span>
              {o.detail && <span className="agent-model-id">{o.detail}</span>}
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

/** The model switcher: the models the facade offers. */
const ModelMenu = ({ models, model, onModel }: { models: string[]; model: string; onModel: (model: string) => void }) => (
  <PickMenu
    name="Modèle"
    menuName="Modèles"
    options={models.map((m) => ({ value: m, label: modelLabel(m), detail: m }))}
    value={model}
    label={modelLabel(model) || "Modèle indisponible"}
    onPick={onModel}
    glyph={<ModelGlyph />}
  />
);

/**
 * The corpus chooser. Every corpus is searched unless the reader picks one:
 * "Tous les corpus" is the default and the way back to it, and a pick is
 * always a single corpus, never a corpus added to others. Several corpora
 * only come from the Explorer, and are shown as such until changed.
 */
function CorpusMenu({ corpora, picked, corpusName, onPick }: {
  corpora: Array<{ corpus_id: string; name: string }>;
  picked: string[];
  corpusName: (id: string) => string;
  onPick: (corpora: string[]) => void;
}) {
  const options: MenuOption[] = [
    { value: ALL, label: "Tous les corpus" },
    ...corpora.map((c) => ({ value: c.corpus_id, label: c.name })),
  ];
  // A handed-over corpus the list does not hold (yet) stays offered, so it shows as picked.
  for (const id of picked.length === 1 ? picked : [])
    if (!options.some((o) => o.value === id)) options.push({ value: id, label: corpusName(id) });
  const label = !picked.length
    ? "Tous les corpus"
    : picked.length === 1
      ? corpusName(picked[0])
      : `${picked.length} corpus : ${picked.map(corpusName).join(", ")}`;
  // Nothing to choose between: every corpus is the only one.
  if (options.length < 3 && !picked.length) return null;
  return (
    <PickMenu
      name="Corpus"
      menuName="Corpus"
      options={options}
      value={!picked.length ? ALL : picked.length === 1 ? picked[0] : undefined}
      label={label}
      onPick={(value) => onPick(value === ALL ? [] : [value])}
      glyph={<CorpusGlyph />}
      className="agent-corpus"
    />
  );
}

// No corpus id is empty (the facade and the request refuse one), so "" names "every corpus".
const ALL = "";

const CorpusGlyph = () => (
  <svg width={14} height={14} viewBox="0 0 24 24" fill="none" aria-hidden="true" className="agent-model-glyph">
    <path d="M4 7l8-4 8 4-8 4zM4 12l8 4 8-4M4 17l8 4 8-4" stroke="currentColor" strokeWidth={1.6} strokeLinejoin="round" />
  </svg>
);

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
