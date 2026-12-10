import { memo, useCallback, useEffect, useMemo, useRef, type KeyboardEvent } from "react";
import { partContentUrl, type ExploreItem } from "../../lib/explore";
import { loadRecord } from "../../lib/recordCache";

/** When a document dates from: its publication, else its arrival. */
export const dateOf = (item: ExploreItem) =>
  String(item.metadata["metadata.published_at"]?.[0] || item.published_at || item.received_at || "");

const dayFormat = new Intl.DateTimeFormat("fr-FR", { day: "numeric", month: "long" });
const datedFormat = new Intl.DateTimeFormat("fr-FR", { day: "numeric", month: "long", year: "numeric" });
const headingFormat = new Intl.DateTimeFormat("fr-FR", { weekday: "long", day: "numeric", month: "long" });
const datedHeadingFormat = new Intl.DateTimeFormat("fr-FR", { weekday: "long", day: "numeric", month: "long", year: "numeric" });
const timeFormat = new Intl.DateTimeFormat("fr-FR", { hour: "2-digit", minute: "2-digit" });
const shortDayFormat = new Intl.DateTimeFormat("fr-FR", { day: "2-digit", month: "2-digit" });
const dayKeyFormat = new Intl.DateTimeFormat("sv-SE");

const thisYear = new Date().getFullYear();
const sameYear = (at: Date) => at.getFullYear() === thisYear;

// Allow for two headline lines, a subject line, and row padding, or a thumbnail.
const estimatedRowHeight = 68;

const format = (iso: string, formatter: Intl.DateTimeFormat) => {
  const at = new Date(iso);
  return Number.isNaN(at.getTime()) ? "" : formatter.format(at);
};

/** "22 décembre", the year added outside the current one. */
export function dayLabel(iso: string) {
  const at = new Date(iso);
  if (Number.isNaN(at.getTime())) return "Sans date";
  return (sameYear(at) ? dayFormat : datedFormat).format(at);
}

/** "Lundi 22 décembre", for a day's header in the list. */
function dayHeading(iso: string) {
  const at = new Date(iso);
  if (Number.isNaN(at.getTime())) return "Sans date";
  const label = (sameYear(at) ? headingFormat : datedHeadingFormat).format(at);
  return label.charAt(0).toUpperCase() + label.slice(1);
}

/** "09:41", in the reader's time. */
export const timeLabel = (iso: string) => format(iso, timeFormat);
const shortDay = (iso: string) => format(iso, shortDayFormat);
const dayKey = (iso: string) => format(iso, dayKeyFormat);

type WireRowData = {
  item: ExploreItem;
  at: string;
  corpus: string;
  date: string;
  time: string;
};

type WireDay = { id: string; key: string; label: string; rows: WireRowData[] };

/**
 * Each row's labels and corpus are worked out once per list change, and rows
 * are grouped under the day header they belong to (or one relevance group).
 * Group IDs are keyed by day occurrence (not array index) so prepending a new
 * day during progressive SSE updates never unmounts existing day groups.
 */
export function wireDays(items: ExploreItem[], byDay: boolean, corpusOf: (item: ExploreItem) => string) {
  const days: WireDay[] = [];
  const seen = new Map<string, number>();
  for (const item of items) {
    const at = dateOf(item);
    const key = byDay ? dayKey(at) : "all";
    if (days.at(-1)?.key !== key) {
      const count = seen.get(key) || 0;
      seen.set(key, count + 1);
      const id = count === 0 ? key : `${key}#${count}`;
      days.push({ id, key, label: byDay ? dayHeading(at) : "Les plus pertinents d’abord", rows: [] });
    }
    days.at(-1)!.rows.push({
      item,
      at,
      corpus: corpusOf(item),
      date: byDay ? "" : shortDay(at),
      time: timeLabel(at),
    });
  }
  return days;
}

/**
 * Documents newest first by when they date from. The engine lists them by
 * arrival, so a correction that arrived later than its neighbours, or an
 * archive read out of order, would break the day headers: what is loaded is
 * put back in date order, undated documents last, ties kept as listed.
 */
export function byDate(items: ExploreItem[]) {
  const at = (item: ExploreItem) => Date.parse(dateOf(item));
  return items
    .map((item, i) => ({ item, i, t: at(item) }))
    .sort((a, b) =>
      Number.isNaN(a.t) || Number.isNaN(b.t)
        ? Number(Number.isNaN(a.t)) - Number(Number.isNaN(b.t)) || a.i - b.i
        : b.t - a.t || a.i - b.i,
    )
    .map(({ item }) => item);
}

/**
 * The wire list (THE-1204, THE-1211): one dense row per document under a
 * day header that stays on top while its rows scroll, or one run of rows by
 * relevance. A row shows its time, language, version when corrected,
 * headline and subjects, its corpus when several are read, and its image's
 * thumbnail when it has one. It is a listbox: a click or ↑/↓ selects a row for
 * the preview, Enter or a double click opens it.
 */
export const WireList = memo(function WireList({
  items,
  byDay,
  selected,
  corpusOf,
  onSelect,
  onOpen,
}: {
  items: ExploreItem[];
  /** Grouped under day headers; otherwise in the order given, each row dated. */
  byDay: boolean;
  selected: string | null;
  corpusOf: (item: ExploreItem) => string;
  /** A row picked, by a click or by the keys. */
  onSelect: (id: string, by: "click" | "key") => void;
  onOpen: (id: string) => void;
}) {
  const list = useRef<HTMLDivElement>(null);
  // Keys move the focus with the selection; a click selects where it is.
  const follow = useRef(false);
  useEffect(() => {
    if (!follow.current || !selected) return;
    follow.current = false;
    list.current?.querySelector<HTMLElement>(`[data-record="${CSS.escape(selected)}"]`)?.focus();
  }, [selected]);

  const index = useMemo(() => {
    const indices = new Map<string, number>();
    items.forEach((item, i) => {
      if (!indices.has(item.record_id)) indices.set(item.record_id, i);
    });
    return indices;
  }, [items]);

  const groups = useMemo(() => wireDays(items, byDay, corpusOf), [byDay, corpusOf, items]);

  // One timer serves the row under the pointer or the focus, instead of one
  // per row; it is cancelled when the list changes or unmounts.
  const warmTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const cancelWarm = useCallback(() => {
    clearTimeout(warmTimer.current);
    warmTimer.current = undefined;
  }, []);
  const warm = useCallback(
    (recordId: string, versionId?: string) => {
      cancelWarm();
      if ((navigator as Navigator & { connection?: { saveData?: boolean } }).connection?.saveData) return;
      warmTimer.current = setTimeout(() => {
        warmTimer.current = undefined;
        void loadRecord(recordId, versionId).catch(() => {});
      }, 80);
    },
    [cancelWarm],
  );
  useEffect(() => cancelWarm, [items, cancelWarm]);

  // The row previewed: the one selected when loaded, else the first; a
  // document restored from the address and not loaded yet marks none, and
  // the keys start from the first row.
  const current = !selected ? items[0]?.record_id : index.has(selected) ? selected : undefined;
  const stop = current || items[0]?.record_id;

  const keys = (event: KeyboardEvent<HTMLDivElement>) => {
    const at = current === undefined ? -1 : index.get(current) ?? -1;
    const to =
      event.key === "ArrowDown" ? at + 1
      : event.key === "ArrowUp" ? at - 1
      : event.key === "Home" ? 0
      : event.key === "End" ? items.length - 1
      : undefined;
    if (event.key === "Enter" && current) {
      event.preventDefault();
      onOpen(current);
      return;
    }
    if (to === undefined) return;
    event.preventDefault();
    const next = items[Math.max(0, Math.min(items.length - 1, to))];
    if (!next) return;
    follow.current = true;
    onSelect(next.record_id, "key");
  };

  return (
    <div className="wire-list" role="listbox" aria-label="Documents" ref={list} onKeyDown={keys} data-by-day={byDay || undefined}>
      {groups.map((group) => (
        <div
          key={group.id}
          className="wire-group"
          role="group"
          aria-labelledby={`wire-day-${group.id}`}
          style={{ containIntrinsicBlockSize: `auto ${30 + group.rows.length * estimatedRowHeight}px` }}
        >
          <div className="wire-day" id={`wire-day-${group.id}`}>
            {group.label}
          </div>
          {group.rows.map((row) => (
            <WireRow
              key={row.item.record_id}
              item={row.item}
              at={row.at}
              date={row.date}
              time={row.time}
              byDay={byDay}
              corpus={row.corpus}
              selected={row.item.record_id === current}
              tabStop={row.item.record_id === stop}
              onWarm={warm}
              onCancel={cancelWarm}
              onSelect={onSelect}
              onOpen={onOpen}
            />
          ))}
        </div>
      ))}
    </div>
  );
});

const WireRow = memo(function WireRow({
  item,
  at,
  date,
  time,
  byDay,
  corpus,
  selected,
  tabStop,
  onWarm,
  onCancel,
  onSelect,
  onOpen,
}: {
  item: ExploreItem;
  at: string;
  date: string;
  time: string;
  byDay: boolean;
  corpus: string;
  selected: boolean;
  tabStop: boolean;
  onWarm: (id: string, version?: string) => void;
  onCancel: () => void;
  onSelect: (id: string, by: "click" | "key") => void;
  onOpen: (id: string) => void;
}) {
  const language = String(item.metadata["metadata.language"]?.[0] || "");
  const subjects = (item.metadata["metadata.subjects"] || item.metadata["metadata.tags"] || [])
    .slice(0, 4)
    .map(String);
  const thumb =
    item.media?.part_key && item.version_id
      ? partContentUrl(item.record_id, item.version_id, item.media.part_key, "thumbnail")
      : undefined;
  return (
    <div
      role="option"
      className="wire-row"
      data-record={item.record_id}
      data-media={thumb ? "true" : undefined}
      aria-selected={selected}
      tabIndex={tabStop ? 0 : -1}
      onMouseEnter={() => onWarm(item.record_id, item.version_id)}
      onMouseLeave={onCancel}
      onFocus={() => onWarm(item.record_id, item.version_id)}
      onBlur={onCancel}
      onClick={() => onSelect(item.record_id, "click")}
      onDoubleClick={() => onOpen(item.record_id)}
    >
      <time className="wire-time" dateTime={at}>
        {!byDay && <span className="wire-date">{date}</span>}
        {time}
      </time>
      <span className="wire-lang" title={language ? `Langue : ${language}` : undefined}>
        {language.slice(0, 3).toUpperCase()}
      </span>
      <span className="wire-text">
        <span className="wire-headline">
          {(item.version || 1) > 1 && (
            <span className="wire-version" title={`Version ${item.version}`}>
              v{item.version}
            </span>
          )}
          <span className="wire-title" dir="auto">
            {item.title || "Sans titre"}
          </span>
        </span>
        {(subjects.length > 0 || corpus || thumb) && (
          <span className="wire-subjects">
            {thumb && <span className="wire-badge" data-kind="image">Image</span>}
            {corpus && <span className="wire-badge wire-corpus">{corpus}</span>}
            {subjects.join(" · ")}
          </span>
        )}
      </span>
      {thumb && (
        <span className="wire-thumb" aria-hidden="true">
          <img
            key={thumb}
            src={thumb}
            alt=""
            width={64}
            height={48}
            loading="lazy"
            decoding="async"
            onError={(event) => {
              event.currentTarget.dataset.failed = "true";
            }}
          />
        </span>
      )}
    </div>
  );
});

/** Rows shaped like the list's while the first page loads; the label is announced once. */
export function WireSkeleton({ rows = 12 }: { rows?: number }) {
  return (
    <div className="wire-skeleton">
      <p role="status" className="visually-hidden">
        Chargement des documents…
      </p>
      <div aria-hidden="true">
        <div className="wire-day">
          <span className="skeleton-bar" style={{ width: 120 }} />
        </div>
        {Array.from({ length: rows }, (_, i) => (
          <div className="wire-row" key={i}>
            <span className="skeleton-bar" style={{ width: 34 }} />
            <span className="skeleton-bar" style={{ width: 18 }} />
            <span className="wire-text">
              <span className="skeleton-bar" style={{ width: `${55 + ((i * 37) % 40)}%` }} />
              <span className="skeleton-bar skeleton-soft" style={{ width: `${18 + ((i * 23) % 20)}%` }} />
            </span>
          </div>
        ))}
      </div>
    </div>
  );
}
