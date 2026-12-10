// Times and source states as the dashboard shows them, in plain French.
import type { DisplayState } from "../components/connectors/HealthBadge";

const clock = new Intl.DateTimeFormat("fr-FR", {
  hour: "2-digit",
  minute: "2-digit",
});
const day = new Intl.DateTimeFormat("fr-FR", { day: "numeric", month: "short" });

/** "HH:MM" */
export const hhmm = (value: string) => clock.format(new Date(value));

type DayBounds = {
  start: number;
  end: number;
  startProbe: Date;
  endProbe: Date;
  startOffset: number;
  endOffset: number;
};

let dayBounds: DayBounds | undefined;
const DAY_LABELS_LIMIT = 512;
type DayLabel = { label: string; offset: number };
const dayLabels = new Map<number, DayLabel>();
// If the process timezone is changed after the formatters are created, their
// zone no longer matches the local calendar. These probes only run on a cache
// miss or when one day's offset moves, never on the ordinary cache hit.
const zoneProbes = (() => {
  const year = new Date().getFullYear();
  return [year, year + 1].flatMap((probeYear) =>
    Array.from({ length: 12 }, (_, month) => {
      const probe = new Date(probeYear, month, 15, 12, 0, 0, 0);
      return { probe, offset: probe.getTimezoneOffset() };
    }),
  );
})();

function zoneRulesStable() {
  for (const { probe, offset } of zoneProbes) {
    if (probe.getTimezoneOffset() !== offset) return false;
  }
  return true;
}

// The [start, end) epoch bounds of now's local calendar day. Recompute when
// now leaves the day or the local timezone rules move its edges (DST or a
// timezone change), so the per-row check stays a numeric range test.
function localDayBounds(now: number): DayBounds {
  const cached = dayBounds;
  if (cached) {
    const sameRules =
      cached.startProbe.getTimezoneOffset() === cached.startOffset &&
      cached.endProbe.getTimezoneOffset() === cached.endOffset;
    if (sameRules && now >= cached.start && now < cached.end) return cached;
    if (!sameRules) dayLabels.clear();
  }
  const startProbe = new Date(now);
  startProbe.setHours(0, 0, 0, 0);
  const endProbe = new Date(startProbe);
  endProbe.setDate(endProbe.getDate() + 1);
  endProbe.setHours(0, 0, 0, 0);
  const bounds = {
    start: startProbe.getTime(),
    end: endProbe.getTime(),
    startProbe,
    endProbe,
    startOffset: startProbe.getTimezoneOffset(),
    endOffset: endProbe.getTimezoneOffset(),
  };
  dayBounds = bounds;
  return bounds;
}

function dayLabel(at: number): string {
  const date = new Date(at);
  if (Number.isNaN(date.getTime())) return day.format(date);
  const offset = date.getTimezoneOffset();
  const key =
    date.getFullYear() * 10000 + (date.getMonth() + 1) * 100 + date.getDate();
  const cached = dayLabels.get(key);
  if (cached !== undefined) {
    // Same offset means the formatter still sees the same local date. A
    // different one is either this day's DST jump or a changed timezone; the
    // probes tell them apart so a foreign key never serves a cached label.
    return cached.offset === offset || zoneRulesStable()
      ? cached.label
      : day.format(date);
  }
  if (!zoneRulesStable()) return day.format(date);
  const label = day.format(date);
  if (dayLabels.size >= DAY_LABELS_LIMIT) {
    const oldest = dayLabels.keys().next().value;
    if (oldest !== undefined) dayLabels.delete(oldest);
  }
  dayLabels.set(key, { label, offset });
  return label;
}

/** For a feed row: "maint.", "12 min", "21:41" today, "12 sept." before. */
export function shortTime(value: string, now = Date.now()) {
  const at = Date.parse(value);
  const minutes = Math.floor((now - at) / 60000);
  if (minutes < 1) return "maint.";
  if (minutes < 60) return `${minutes} min`;
  const bounds = localDayBounds(now);
  return at >= bounds.start && at < bounds.end
    ? clock.format(new Date(at))
    : dayLabel(at);
}

/** "à l’instant", "il y a 12 min", "il y a 3 h", "le 12 sept." */
export function longTime(value: string, now = Date.now()) {
  const at = Date.parse(value);
  const minutes = Math.floor((now - at) / 60000);
  if (minutes < 1) return "à l’instant";
  if (minutes < 60) return `il y a ${minutes} min`;
  if (minutes < 24 * 60) return `il y a ${Math.floor(minutes / 60)} h`;
  return `le ${dayLabel(at)}`;
}

export const plural = (n: number, one: string, many = one + "s") =>
  `${n} ${n > 1 ? many : one}`;

export type Tone = "ok" | "quiet" | "warn" | "error";

const STATES: Record<DisplayState, { label: string; tone: Tone }> = {
  active: { label: "À jour", tone: "ok" },
  silent: { label: "Rien de neuf depuis un moment", tone: "ok" },
  starting: { label: "Premier relevé en cours…", tone: "quiet" },
  paused: { label: "En pause", tone: "quiet" },
  disabled: { label: "Désactivée", tone: "quiet" },
  failing: { label: "Ne répond plus", tone: "error" },
  access_error: { label: "Accès refusé", tone: "error" },
  credential_expiring: { label: "Connexion à renouveler", tone: "warn" },
};

/** How a source's state reads in a list: a few words and a tone. */
export const sourceState = (state: DisplayState) =>
  STATES[state] || { label: state, tone: "quiet" as Tone };

/** States that ask the reader to look at the source. */
export const needsCheck = (state: DisplayState) =>
  state === "failing" ||
  state === "access_error" ||
  state === "credential_expiring";

/** What to tell the reader about a source that needs a look. */
export function sourceProblem(state: DisplayState) {
  switch (state) {
    case "failing":
      return "Le site ne répond pas. Quivr réessaie tout seul ; les articles déjà reçus sont conservés.";
    case "access_error":
      return "L’accès a été refusé. Renouvelez la connexion pour recevoir de nouveau les articles.";
    case "credential_expiring":
      return "La connexion expire bientôt. Renouvelez-la pour continuer à recevoir les articles.";
    default:
      return "";
  }
}
