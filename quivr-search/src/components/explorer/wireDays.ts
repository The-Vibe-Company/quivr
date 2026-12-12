import type { ExploreItem, PageLead } from "../../lib/explore";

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

const format = (at: Date, formatter: Intl.DateTimeFormat) => {
  return Number.isNaN(at.getTime()) ? "" : formatter.format(at);
};

/** "22 décembre", the year added outside the current one. */
export function dayLabel(iso: string) {
  const at = new Date(iso);
  if (Number.isNaN(at.getTime())) return "Sans date";
  return (sameYear(at) ? dayFormat : datedFormat).format(at);
}

/** "Lundi 22 décembre", for a day's header in the list. */
function dayHeading(at: Date) {
  if (Number.isNaN(at.getTime())) return "Sans date";
  const label = (sameYear(at) ? headingFormat : datedHeadingFormat).format(at);
  return label.charAt(0).toUpperCase() + label.slice(1);
}

/** "09:41", in the reader's time. */
export const timeLabel = (iso: string) => format(new Date(iso), timeFormat);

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
    const date = new Date(at);
    const key = byDay ? format(date, dayKeyFormat) : "all";
    if (days.at(-1)?.key !== key) {
      const count = seen.get(key) || 0;
      seen.set(key, count + 1);
      const id = count === 0 ? key : `${key}#${count}`;
      days.push({ id, key, label: byDay ? dayHeading(date) : "Les plus pertinents d’abord", rows: [] });
    }
    days.at(-1)!.rows.push({
      item,
      at,
      corpus: corpusOf(item),
      date: byDay ? "" : format(date, shortDayFormat),
      time: format(date, timeFormat),
    });
  }
  return days;
}

function timestamp(item: ExploreItem) {
  const ms = Date.parse(dateOf(item));
  return Number.isNaN(ms) ? -Infinity : ms;
}

// The preview needs the newest document even in relevance mode. Find it
// without sorting a second list. The first entry wins ties and undated pages.
export function pageLead(items: ExploreItem[]): PageLead {
  const byRank = items[0]?.record_id;
  let byDate = byRank;
  let latest = -Infinity;
  for (const item of items) {
    const ms = timestamp(item);
    if (ms > latest) {
      latest = ms;
      byDate = item.record_id;
    }
  }
  return { byDate, byRank };
}

/**
 * The engine lists by arrival. A stable sort by publication date keeps day
 * headers together even after corrections, with undated documents last.
 */
export function byDate(items: ExploreItem[]) {
  return items
    .map((item) => ({ item, ms: timestamp(item) }))
    .sort((a, b) => a.ms === b.ms ? 0 : b.ms - a.ms)
    .map(({ item }) => item);
}
