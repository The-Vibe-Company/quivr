import { memo, useEffect, useRef, useState, type ReactNode } from "react";
import { WarningCircle } from "@phosphor-icons/react";
import { exclusionNotice, fieldLabel, type Corpus, type Exclusion } from "../../lib/corpora";
import { periodLabel, valueLabel, type Facet, type Interval, type Scalar } from "../../lib/explore";
import { LoadingState } from "../ui";
import type { FieldCount } from "./useFacetCounts";

// A facet shows this many values, then offers the rest this many at a time.
const SHOWN_VALUES = 6;
const MORE_VALUES = 20;
// The common fields shown first, in this order; the others wait in a group.
export const FIRST = ["metadata.language", "metadata.subjects", "metadata.country"];

/**
 * The filters column (THE-1204): Langue, Sujets, Pays, then the corpus's own
 * fields when one corpus is picked, then the other common fields, read once
 * opened. It lists the values to filter on, without live counts: they are
 * read once per corpus set, so ticking a value, changing mode or span asks
 * for nothing more. A notice names the corpora a filter left out. Memoized:
 * selecting a document does not draw it again.
 */
export const FacetColumn = memo(function FacetColumn({
  counts,
  own,
  rest,
  more,
  onMore,
  onRetry,
  single,
  excluded,
  corpora,
  selection,
  onToggle,
  onPick,
}: {
  /** Each field's values, as last read. */
  counts: Map<string, FieldCount>;
  /** The corpus's own fields. */
  own: string[];
  /** The common fields after the first ones. */
  rest: string[];
  /** Whether the other common fields are read. */
  more: boolean;
  /** The other common fields were opened: read them. */
  onMore: () => void;
  onRetry: () => void;
  single?: Corpus;
  excluded: Exclusion[];
  corpora: Corpus[];
  selection: Record<string, string[]>;
  onToggle: (field: string, value: string) => void;
  onPick: (field: string, period: string | undefined) => void;
}) {
  const box = (field: string) => {
    const count = counts.get(field);
    const facet = count?.fields?.[0];
    const label = fieldLabel(field);
    if (!facet)
      return count?.error ? (
        <section key={field} className="facet" aria-label={label}>
          <h3>{label}</h3>
          <p className="facets-note" role="status">
            {count.error}{" "}
            <button type="button" className="link-button" onClick={onRetry}>
              Réessayer<span className="visually-hidden"> {label}</span>
            </button>
          </p>
        </section>
      ) : (
        <section key={field} className="facet" aria-label={label} aria-busy="true">
          <h3>{label}</h3>
          <LoadingState rows={1} />
        </section>
      );
    const shown = { facet, stale: !count.current, error: count.error, onRetry };
    return facet.interval ? (
      <DateFacet key={field} {...shown} picked={selection[field]?.[0]} onPick={(period) => onPick(field, period)} />
    ) : (
      <FacetBox key={field} {...shown} picked={selection[field] || []} onToggle={(value) => onToggle(field, value)} />
    );
  };
  return (
    <aside className="facets" aria-label="Filtres" tabIndex={-1}>
      {excluded.length > 0 && (
        <p className="facets-warning" role="note">
          <WarningCircle size={16} aria-hidden="true" />
          <span>{exclusionNotice(excluded, corpora)}</span>
        </p>
      )}
      {FIRST.map(box)}
      {single && own.length > 0 && (
        <>
          <h2 className="facets-corpus">Champs de {single.name}</h2>
          {own.map(box)}
        </>
      )}
      {rest.length > 0 && (
        <details
          className="facets-more"
          open={rest.some((field) => selection[field]?.length) || undefined}
          onToggle={(event) => event.currentTarget.open && onMore()}
        >
          <summary>Autres champs</summary>
          {more && rest.map(box)}
          {more &&
            rest.every((field) => counts.get(field)?.fields?.[0]?.values.length === 0 && !selection[field]?.length) && (
              <p className="facets-note">Aucune valeur pour ces filtres.</p>
            )}
        </details>
      )}
    </aside>
  );
});

/** How a facet's values were read, for its box. */
interface Shown {
  facet: Facet;
  /** Values read for another scope, while new ones load. */
  stale: boolean;
  /** Why the values could not be read. */
  error?: string;
  onRetry: () => void;
}

/** The head of a facet: its name, and why the last read failed, with a way to ask again. */
function FacetHead({ label, error, onRetry, children }: Omit<Shown, "facet" | "stale"> & { label: string; children?: ReactNode }) {
  return (
    <>
      <div className="facet-head">
        <h3>{label}</h3>
        {children}
      </div>
      {error && (
        <p className="facets-note facet-error" role="status">
          {error}{" "}
          <button type="button" className="link-button" onClick={onRetry}>
            Réessayer<span className="visually-hidden"> {label}</span>
          </button>
        </p>
      )}
    </>
  );
}

/** The values to tick, the first few then the rest on demand. */
function ValueList({
  values,
  label,
  pressed,
  onClick,
}: {
  values: { key: string; label: string }[];
  label?: string;
  pressed: (key: string) => boolean;
  onClick: (key: string) => void;
}) {
  const [limit, setLimit] = useState(SHOWN_VALUES);
  const shown = values.slice(0, limit);
  const rest = values.length - shown.length;
  return (
    <>
      <ul aria-label={label}>
        {shown.map((value) => (
          <li key={value.key}>
            <button type="button" className="facet-value" aria-pressed={pressed(value.key)} onClick={() => onClick(value.key)}>
              <span className="menu-check" aria-hidden="true" />
              <span className="facet-label" dir="auto">
                {value.label}
              </span>
            </button>
          </li>
        ))}
      </ul>
      {rest > 0 ? (
        <button type="button" className="link-button" onClick={() => setLimit(limit + MORE_VALUES)}>
          {Math.min(rest, MORE_VALUES)} de plus
        </button>
      ) : (
        values.length > SHOWN_VALUES && (
          <button type="button" className="link-button" onClick={() => setLimit(SHOWN_VALUES)}>
            Moins de valeurs
          </button>
        )
      )}
    </>
  );
}

/** One facet: its values to tick, a value picked always offered. */
function FacetBox({
  facet,
  picked,
  onToggle,
  ...head
}: Shown & {
  picked: string[];
  onToggle: (value: string) => void;
}) {
  const box = useRef<HTMLElement>(null);
  // A value picked stays offered even when the values read do not list it.
  const values: Scalar[] = [
    ...picked.filter((v) => !facet.values.some((x) => String(x.value) === v)),
    ...facet.values.map((v) => v.value),
  ];
  if (!values.length && !head.error) return null;
  const label = fieldLabel(facet.field);
  return (
    <section className="facet" aria-label={label} ref={box} aria-busy={head.stale || undefined} data-stale={head.stale || undefined}>
      <FacetHead label={label} error={head.error} onRetry={head.onRetry}>
        {picked.length > 0 && (
          <button
            type="button"
            className="facet-clear"
            onClick={() => {
              const column = box.current?.closest<HTMLElement>(".facets");
              picked.forEach(onToggle);
              // The button goes with the picks: once drawn again, the focus
              // moves to the values left, else to the filters column.
              requestAnimationFrame(() =>
                (box.current?.querySelector<HTMLElement>(".facet-value") || column)?.focus(),
              );
            }}
          >
            Effacer<span className="visually-hidden"> {label}</span>
          </button>
        )}
      </FacetHead>
      <ValueList
        values={values.map((value) => ({ key: String(value), label: valueLabel(value, facet.type, facet.field) }))}
        pressed={(value) => picked.includes(value)}
        onClick={onToggle}
      />
    </section>
  );
}

const STEP: Record<Interval, string> = {
  year: "Périodes par année",
  month: "Périodes par mois",
  day: "Périodes par jour",
};

/** The period around a picked one: a day's month, a month's year, nothing around a year. */
const widen = (period: string) => (period.length > 4 ? period.slice(0, period.length - 3) : undefined);

/**
 * A corpus's own date field: the periods its documents fall in, in time
 * order. A period picks it; the list then zooms in (a year offers its
 * months, a month its days), and the path above widens back.
 */
function DateFacet({
  facet,
  picked,
  onPick,
  ...head
}: Shown & {
  picked?: string;
  onPick: (period: string | undefined) => void;
}) {
  // A pick from here zooms the list once the new periods arrive: focus, if it
  // fell to the page meanwhile, goes to the period picked or the first offered.
  const section = useRef<HTMLElement>(null);
  const refocus = useRef(false);
  useEffect(() => {
    const here = section.current;
    if (!refocus.current || !here) return;
    refocus.current = false;
    if (document.activeElement && document.activeElement !== document.body) return;
    (
      here.querySelector<HTMLElement>('.facet-value[aria-pressed="true"]') ||
      here.querySelector<HTMLElement>(".facet-value") ||
      here.querySelector<HTMLElement>("[aria-current]")
    )?.focus();
  }, [facet]);
  const periods = facet.values.filter(({ count }) => count > 0).map(({ value }) => String(value));
  const label = fieldLabel(facet.field);
  // The path to the period picked: every date, its year, its month.
  const path = picked ? [4, 7, 10].filter((n) => n <= picked.length).map((n) => picked.slice(0, n)) : [];
  const pick = (period: string | undefined) => {
    refocus.current = true;
    onPick(period);
  };
  if (!periods.length && !picked && !head.error) return null;
  return (
    <section
      className="facet facet-dates"
      aria-label={label}
      ref={section}
      aria-busy={head.stale || undefined}
      data-stale={head.stale || undefined}
      onBlur={(event) => {
        if (event.relatedTarget && !event.currentTarget.contains(event.relatedTarget)) refocus.current = false;
      }}
    >
      <FacetHead label={label} error={head.error} onRetry={head.onRetry} />
      {picked && (
        <ol className="facet-path" aria-label="Période choisie">
          <li>
            <button type="button" className="link-button" onClick={() => pick(undefined)}>
              Toutes les dates
            </button>
          </li>
          {path.map((p) => (
            <li key={p}>
              {p === picked ? (
                <span aria-current="true" tabIndex={-1}>
                  {periodLabel(p)}
                </span>
              ) : (
                <button type="button" className="link-button" onClick={() => pick(p)}>
                  {periodLabel(p)}
                </button>
              )}
            </li>
          ))}
        </ol>
      )}
      {periods.length > 0 ? (
        <ValueList
          key={facet.interval}
          label={STEP[facet.interval!]}
          values={periods.map((p) => ({ key: p, label: periodLabel(p) }))}
          pressed={(p) => p === picked}
          onClick={(p) => pick(p === picked ? widen(p) : p)}
        />
      ) : (
        <p className="facets-note">Aucun document daté dans cette période.</p>
      )}
    </section>
  );
}
