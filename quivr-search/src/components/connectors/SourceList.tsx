// The light helpers about sources: failure words, stats, the week sparkline
// and names. Kept free of the source cards (SourceCards.tsx), so modules that
// only need them, such as the logos every tab shows, never pull in the
// Sources tab's card list.
import type { Connector, ConnectorKind } from "../../lib/connectors";
import { daily, dayLabel } from "../../lib/moments";
import { plural } from "../../lib/format";

// Plain words for the failure codes of the rss kind (https://docs.quivr.thevibecompany.co/guides/connect-a-source#rss-and-atom-feeds);
// other kinds fall back to their code.
export const FAILURES: Record<string, string> = {
  not_found: "flux introuvable (404)",
  gone: "flux supprimé par le site (410)",
  unauthorized: "accès refusé par le site",
  forbidden: "accès refusé par le site",
  http_status: "le site a répondu par une erreur",
  malformed_feed: "le document n’est pas un flux lisible",
  response_too_large: "flux trop volumineux",
  timeout: "le site ne répond pas",
  dns_error: "adresse introuvable",
  connection_error: "connexion impossible",
  tls_error: "certificat du site invalide",
  too_many_redirects: "trop de redirections",
  insecure_redirect: "redirection non sécurisée",
  address_not_allowed: "adresse privée refusée",
};

export { groupSources } from "../../lib/connectors";

/** Resuming recreates the instance, so only credential-free ones can. */
export const resumable = (c: Connector, kind?: ConnectorKind) =>
  !c.enabled && !c.credential && kind?.credential !== "required";

/** A source's numbers, counted by the facade over all its articles. */
export interface SourceStats {
  /** Articles of the source in all. */
  all: number;
  /** Of which an alert caught. */
  caught: number;
  /** Articles per day over the last seven days, oldest first. */
  week: number[];
  /** When its oldest article arrived, in milliseconds. */
  first: number;
}

/** A source the facade counted no article for. */
export const NO_ARTICLES: SourceStats = { all: 0, caught: 0, week: [], first: Infinity };

/**
 * Articles per day over the last week, or since the source was added: a
 * resumed source is a new instance, so its first article may be older.
 */
export function weekRates(c: Connector, stats: SourceStats | null | undefined, now: number) {
  const week = daily([], now).map((d, i) => ({ ...d, count: stats?.week[i] || 0 }));
  const lastWeek = week.reduce((n, d) => n + d.count, 0);
  const start = Math.min(Date.parse(c.created_at), stats?.all ? stats.first : Infinity);
  const days = Math.min(7, Math.max(1, Math.ceil((now - start) / 86400000)));
  return { week, perDay: Math.round(lastWeek / days), most: Math.max(1, ...week.map((d) => d.count)) };
}

/** The articles received on each of the last seven days, today last. */
export function WeekSpark({
  week,
  most,
  now,
  counted = true,
}: {
  week: { day: string; count: number }[];
  most: number;
  now: number;
  /** False until the facade counted them: no day claims zero meanwhile. */
  counted?: boolean;
}) {
  return (
    <div
      className="sc-spark"
      role="img"
      tabIndex={0}
      data-tips
      aria-label={`Articles reçus sur 7 jours : ${counted ? week.map((d) => d.count).join(", ") : "comptage en cours"}`}
    >
      {week.map((d, i) => (
        <span
          key={d.day}
          data-now={i === week.length - 1 || undefined}
          data-zero={(counted && !d.count) || undefined}
          data-tip={counted ? `${dayLabel(d.day, now)} · ${plural(d.count, "article")}` : undefined}
          style={d.count ? { height: `${Math.max(8, (d.count / most) * 100)}%` } : undefined}
        />
      ))}
    </div>
  );
}

/** The name a source shows: the one given to it, else its namespace. */
export const nameOf = (c: Connector) => c.display_name || c.source_namespace;
