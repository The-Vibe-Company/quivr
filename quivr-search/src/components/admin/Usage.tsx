// How the deployment is used (THE-798): documents received per source,
// searches per mode with their latency, alerts triggered and the most
// frequent queries, over 24 hours or 7 days. Read from the engine's rollups
// through the facade (/demo/admin/stats/{received,searches,matches,
// top-queries}); each block loads, fails and empties on its own.
import {
  memo,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { ArrowClockwise, EyeSlash } from "@phosphor-icons/react";
import { AdminSection, WindowPicker, type SectionProps } from "./AdminSection";
import { Columns, Sparkline, Trend } from "./UsageChart";
import {
  useAdminStats,
  type MatchStatsList,
  type ReceivedStatsList,
  type SearchStats,
  type StatsList,
  type StatsStatus,
  type StatsWindow,
  type TopQueryList,
} from "../../lib/adminStats";
import { short } from "../../lib/admin";
import {
  WINDOW_LABELS,
  binsOf,
  hourlySpan,
  spanOf,
  coarse,
  coarseRanges,
  count,
  countsIn,
  matchValues,
  modeRows,
  modeSeries,
  plural,
  sourceSeries,
  type Bin,
  type UsageWindow,
} from "../../lib/usage";
import "../../usage.css";

const WINDOWS: UsageWindow[] = ["24h", "7d"];
const TOP_QUERIES = 10;
// Sources read to stack five and fold the next ones into "Autres".
const SOURCES_READ = 20;
const MINUTE = 60000;

export function Usage({ onUnauthorized, bare }: SectionProps) {
  const [window, setWindow] = useState<UsageWindow>("24h");
  const received = useAdminStats(
    "received",
    window,
    onUnauthorized,
    SOURCES_READ,
  );
  const searches = useAdminStats("searches", window, onUnauthorized);
  const matches = useAdminStats("matches", window, onUnauthorized);
  const queries = useAdminStats(
    "top-queries",
    window,
    onUnauthorized,
    TOP_QUERIES,
  );
  const reads = [received, searches, matches, queries];
  // A source keeps its colour for as long as the page is open.
  const slots = useRef(new Map<string, number>()).current;
  // The clock only moves the columns of a read that carries no server span;
  // once every block has from, to and resolution_seconds, no minute is needed.
  const needsClock = !reads.every((read) => hasServerSpan(read.data));
  const now = useMinute(needsClock);

  // Each block shows its own shapes while it loads.
  const section = reads.every((r) => r.status === "unavailable")
    ? "unavailable"
    : "ready";
  return (
    <AdminSection
      id="usage"
      title="Utilisation"
      bare={bare}
      status={section}
      aside={
        <WindowPicker
          value={window}
          onChange={(w: StatsWindow) => setWindow(w as UsageWindow)}
          label="Période de l’utilisation"
          options={WINDOWS}
        />
      }
    >
      <div className="usage-grid">
        <ReceivedBlock
          data={received.data}
          status={received.status}
          error={received.error}
          reload={received.reload}
          window={window}
          now={now}
          slots={slots}
        />
        <SearchesBlock
          data={searches.data}
          status={searches.status}
          error={searches.error}
          reload={searches.reload}
          window={window}
          now={now}
        />
        <MatchesBlock
          data={matches.data}
          status={matches.status}
          error={matches.error}
          reload={matches.reload}
          window={window}
          now={now}
        />
        <QueriesBlock
          data={queries.data}
          status={queries.status}
          error={queries.error}
          reload={queries.reload}
          window={window}
          now={now}
        />
      </div>
    </AdminSection>
  );
}

/** The window a block's numbers were read over, as it draws them. */
interface View {
  window: UsageWindow;
  name: string;
  bins: Bin[];
}

interface Read<T> {
  data: T | null;
  status: StatsStatus;
  error: string;
  reload: () => void;
}

interface BlockProps<T> {
  data: T | null;
  status: StatsStatus;
  error: string;
  reload: () => void;
  window: UsageWindow;
  now: number;
}

interface SpanRead {
  window?: StatsWindow;
  from?: string;
  to?: string;
  resolution_seconds?: number;
}

const hasServerSpan = (data: SpanRead | null | undefined) =>
  !!data?.from && !!data?.to && !!data.resolution_seconds;

function viewOf(data: SpanRead | null, window: UsageWindow, now: number): View {
  // Numbers kept from the previous window are drawn as that window.
  const shown = (data?.window || window) as UsageWindow;
  // A read with from and to is drawn in columns of its own buckets; the top
  // queries, counted per hour, carry neither.
  const span =
    data?.from && data.to && data.resolution_seconds
      ? spanOf({
          from: data.from,
          to: data.to,
          resolution_seconds: data.resolution_seconds,
        })
      : hourlySpan(shown, now);
  return {
    window: shown,
    name: WINDOW_LABELS[shown],
    bins: binsOf(span, shown),
  };
}

/** A read's columns, recomputed only when its span or window changes. */
function useView(data: SpanRead | null, window: UsageWindow, now: number) {
  const clock = hasServerSpan(data) ? 0 : now;
  return useMemo(() => viewOf(data, window, clock), [data, window, clock]);
}

const ReceivedBlock = memo(function ReceivedBlock({
  data,
  status,
  error,
  reload,
  window,
  now,
  slots,
}: BlockProps<ReceivedStatsList> & { slots: Map<string, number> }) {
  const view = useView(data, window, now);
  const computed = useMemo(
    () => (data ? sourceSeries(data, view.bins, slots) : null),
    [data, view.bins, slots],
  );
  return (
    <Block
      read={{ data, status, error, reload }}
      window={window}
      title="Documents reçus"
      skeleton="chart"
      render={(list) => {
        const { series, others } = computed!;
        return (
          <>
            <Figure
              value={count(list.total)}
              unit={list.total > 1 ? "documents" : "document"}
              detail={
                list.sources
                  ? `de ${plural(list.sources, "source")} en ${view.name}`
                  : `en ${view.name}`
              }
            />
            {list.total === 0 ? (
              <Empty>
                Ajoutez un texte ou une source : chaque nouveau document compte
                ici dès que Quivr l’accepte, avec sa source.
              </Empty>
            ) : (
              <>
                <Columns
                  bins={view.bins}
                  window={view.window}
                  series={series}
                  unit={["document", "documents"]}
                  label={`Documents reçus par source, ${view.name}`}
                />
                <ul className="usage-legend" aria-label="Sources">
                  {series.map((s) => (
                    <li key={s.id} data-muted={s.slot === 0 || undefined}>
                      <span
                        className="usage-swatch"
                        data-slot={s.slot}
                        aria-hidden="true"
                      />
                      <span
                        className="usage-legend-label"
                        title={s.id || undefined}
                      >
                        {s.slot === 0
                          ? plural(
                              others.sources,
                              "autre source",
                              "autres sources",
                            )
                          : s.label}
                      </span>
                      <span className="usage-legend-value">{count(s.total)}</span>
                      <span className="usage-legend-share">
                        {share(s.total, list.total)}
                      </span>
                    </li>
                  ))}
                </ul>
              </>
            )}
          </>
        );
      }}
    />
  );
});

const SearchesBlock = memo(function SearchesBlock({
  data,
  status,
  error,
  reload,
  window,
  now,
}: BlockProps<StatsList<SearchStats>>) {
  const view = useView(data, window, now);
  const rows = useMemo(
    () => (data ? modeRows(data, view.bins) : []),
    [data, view.bins],
  );
  const series = useMemo(
    () => (data ? modeSeries(data, view.bins, rows) : []),
    [data, view.bins, rows],
  );
  const totals = useMemo(() => {
    const total = rows.reduce((sum, r) => sum + r.count, 0);
    const errors = rows.reduce((sum, r) => sum + r.errors, 0);
    const slow = rows.reduce((sum, r) => sum + r.overObjective, 0);
    const busiest = rows.reduce<(typeof rows)[number] | undefined>(
      (a, b) => (!a || b.count > a.count ? b : a),
      undefined,
    );
    return { total, errors, slow, busiest };
  }, [rows]);
  const { total, errors, slow, busiest } = totals;
  return (
    <Block
      read={{ data, status, error, reload }}
      window={window}
      title="Recherches"
      skeleton="chart"
      render={() => (
        <>
          <Figure
            value={count(total)}
            unit={total > 1 ? "recherches" : "recherche"}
            detail={
              busiest?.p95 !== undefined
                ? `en ${view.name} · p95 ${short(busiest.p95)} (${busiest.label.toLowerCase()})`
                : `en ${view.name}`
            }
            alert={
              [
                errors ? plural(errors, "échec") : "",
                slow ? `${count(slow)} hors objectif de temps` : "",
              ]
                .filter(Boolean)
                .join(" · ") || undefined
            }
          />
          {total === 0 ? (
            <Empty>
              Cherchez un mot dans la barre du haut : chaque recherche compte
              ici avec son temps de réponse.
            </Empty>
          ) : (
            <>
              <Columns
                bins={view.bins}
                window={view.window}
                series={series}
                unit={["recherche", "recherches"]}
                label={`Recherches par mode, ${view.name}`}
              />
              <table className="usage-modes">
                <caption className="visually-hidden">
                  Recherches et temps de réponse par mode, {view.name}
                </caption>
                <thead>
                  <tr>
                    <th scope="col">Mode</th>
                    <th scope="col">Nombre</th>
                    <th scope="col">p50</th>
                    <th scope="col">p95</th>
                    <th scope="col">
                      Évolution
                      <span className="visually-hidden"> du p95</span>
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {rows.map((r) => (
                    <tr key={r.mode}>
                      <th scope="row">
                        <span className="usage-mode">
                          <span
                            className="usage-swatch"
                            data-slot={r.slot}
                            aria-hidden="true"
                          />
                          {r.label}
                          <span className="usage-hint"> {r.hint}</span>
                        </span>
                      </th>
                      <td>{count(r.count)}</td>
                      <td>{r.p50 === undefined ? "—" : short(r.p50)}</td>
                      <td>{r.p95 === undefined ? "—" : short(r.p95)}</td>
                      <td className="usage-modes-trend">
                        <Sparkline
                          values={r.p95s}
                          slot={r.slot}
                          label={`p95 le plus lent : ${short(Math.max(0, ...r.p95s.map((v) => v ?? 0)))}`}
                        />
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </>
          )}
        </>
      )}
    />
  );
});

const MatchesBlock = memo(function MatchesBlock({
  data,
  status,
  error,
  reload,
  window,
  now,
}: BlockProps<MatchStatsList>) {
  const view = useView(data, window, now);
  const values = useMemo(
    () => (data ? matchValues(data, view.bins) : []),
    [data, view.bins],
  );
  const series = useMemo(
    () =>
      data
        ? [
            {
              id: "matches",
              label: "Articles attrapés",
              slot: 0,
              values,
              total: data.total,
            },
          ]
        : [],
    [data, values],
  );
  return (
    <Block
      read={{ data, status, error, reload }}
      window={window}
      title="Alertes déclenchées"
      skeleton="chart"
      render={(list) => (
        <>
          <Figure
            value={count(list.total)}
            unit={list.total > 1 ? "articles attrapés" : "article attrapé"}
            detail={`par vos alertes en ${view.name}`}
          />
          {list.total === 0 ? (
            <Empty>
              Chaque article qu’une alerte attrape compte ici, y compris la
              nouvelle version d’un article corrigé.
            </Empty>
          ) : (
            <>
              <Columns
                bins={view.bins}
                window={view.window}
                tone="hot"
                series={series}
                unit={["article attrapé", "articles attrapés"]}
                label={`Articles attrapés par les alertes, ${view.name}`}
              />
              {list.items.length > 1 && (
                <p className="usage-foot">
                  {list.items
                    .map((i) => `${i.evaluator} ${count(i.count)}`)
                    .join(" · ")}
                </p>
              )}
            </>
          )}
        </>
      )}
    />
  );
});

const QueriesBlock = memo(function QueriesBlock({
  data,
  status,
  error,
  reload,
  window,
  now,
}: BlockProps<TopQueryList>) {
  const view = useView(data, window, now);
  const ranges = useMemo(
    () => coarseRanges(view.bins, view.window),
    [view.bins, view.window],
  );
  const queries = useMemo(
    () =>
      data
        ? data.items.map((q) => {
            const values = countsIn(view.bins, q.points);
            return { q, values, columns: coarse(values, view.window) };
          })
        : [],
    [data, view.bins, view.window],
  );
  return (
    <Block
      read={{ data, status, error, reload }}
      window={window}
      title="Requêtes fréquentes"
      skeleton="list"
      render={(list) =>
        !list.recording ? (
          <Recording />
        ) : list.items.length === 0 ? (
          <Empty>
            Aucune requête en {view.name}. Les recherches faites depuis la barre
            du haut s’afficheront ici, les plus fréquentes d’abord.
          </Empty>
        ) : (
          <ol
            className="usage-queries"
            aria-label={`Requêtes les plus fréquentes, ${view.name}`}
          >
            {queries.map(({ q, values, columns }, i) => (
              <li key={q.query}>
                <span className="usage-rank" aria-hidden="true">
                  {i + 1}
                </span>
                <span className="usage-query" title={q.query}>
                  {q.query}
                </span>
                <Trend
                  values={columns}
                  label={trendLabel(values)}
                  tips={columns.map((n, c) => `${ranges[c]} · ${count(n)} fois`)}
                />
                <span className="usage-query-count">
                  {count(q.count)}
                  <span className="visually-hidden"> fois</span>
                </span>
              </li>
            ))}
          </ol>
        )
      }
    />
  );
});

/**
 * One block: its title, then its content once read. A new window keeps the
 * previous numbers, dimmed, until the new ones arrive; a failure keeps them
 * too and says so.
 */
function Block<T extends { window: StatsWindow }>({
  read,
  window,
  title,
  skeleton,
  render,
}: {
  read: Read<T>;
  window: UsageWindow;
  title: string;
  skeleton: "chart" | "list";
  render: (data: T) => ReactNode;
}) {
  const stale = !!read.data && read.data.window !== window;
  return (
    <section
      className="usage-block"
      aria-label={title}
      aria-busy={read.status === "loading" || undefined}
      data-stale={stale || undefined}
    >
      <h3>{title}</h3>
      {read.status === "unavailable" ? (
        <p className="usage-note">
          Ce chiffre n’est pas activé sur ce déploiement.
        </p>
      ) : read.status === "error" && !read.data ? (
        <Failure message={read.error} onRetry={read.reload} />
      ) : !read.data ? (
        <Skeleton kind={skeleton} />
      ) : (
        <>
          {read.status === "error" && (
            <Failure message={read.error} onRetry={read.reload} />
          )}
          <div className="usage-body">{render(read.data)}</div>
        </>
      )}
    </section>
  );
}

function Figure({
  value,
  unit,
  detail,
  alert,
}: {
  value: string;
  unit: string;
  detail: string;
  alert?: string;
}) {
  return (
    <p className="usage-figure">
      <span className="usage-figure-value">{value}</span>{" "}
      <span className="usage-figure-unit">{unit}</span>{" "}
      <span className="usage-figure-detail">
        {detail}
        {alert && <span className="usage-figure-alert"> · {alert}</span>}
      </span>
    </p>
  );
}

function Empty({ children }: { children: ReactNode }) {
  return <p className="usage-empty">{children}</p>;
}

function Failure({
  message,
  onRetry,
}: {
  message: string;
  onRetry: () => void;
}) {
  return (
    <p className="usage-note" role="alert">
      {message || "Chiffres indisponibles."}{" "}
      <button type="button" className="link-button" onClick={onRetry}>
        <ArrowClockwise size={13} aria-hidden="true" /> Réessayer
      </button>
    </p>
  );
}

/** The top queries when the deployment does not keep query text. */
function Recording() {
  return (
    <div className="usage-recording" role="status">
      <EyeSlash
        size={20}
        weight="regular"
        aria-hidden="true"
        className="usage-recording-icon"
      />
      <div>
        <p className="usage-recording-title">
          Le texte des recherches n’est pas enregistré
        </p>
        <p>
          Quivr compte les recherches sans garder ce qui a été tapé. Pour voir
          les requêtes les plus fréquentes, activez{" "}
          <code>observability.record_query_text</code> dans la configuration du
          moteur.
        </p>
        <p className="usage-recording-why">
          Désactivé par défaut : une requête peut contenir un nom ou une
          information confidentielle. Une fois activé, le texte est gardé 7
          jours.
        </p>
      </div>
    </div>
  );
}

function Skeleton({ kind }: { kind: "chart" | "list" }) {
  return (
    <div className="usage-skeleton" data-kind={kind} aria-hidden="true">
      <span className="usage-skeleton-figure" />
      {kind === "chart" ? (
        <span className="usage-skeleton-chart">
          {Array.from({ length: 24 }, (_, i) => (
            <span key={i} style={{ height: `${28 + ((i * 37) % 60)}%` }} />
          ))}
        </span>
      ) : (
        Array.from({ length: 5 }, (_, i) => (
          <span key={i} className="usage-skeleton-row" />
        ))
      )}
    </div>
  );
}

const share = (part: number, total: number) => {
  const pct = total ? (part / total) * 100 : 0;
  return pct >= 1 || pct === 0 ? `${Math.round(pct)} %` : "< 1 %";
};

function trendLabel(values: number[]) {
  const half = Math.floor(values.length / 2);
  const early = values.slice(0, half).reduce((a, b) => a + b, 0);
  const late = values.slice(half).reduce((a, b) => a + b, 0);
  return late > early ? "en hausse" : late < early ? "en baisse" : "stable";
}

/**
 * Now, to the minute: the columns move on as the clock does. A hidden tab
 * holds the clock, and a read that carries its own span never needs one.
 */
function useMinute(enabled: boolean) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!enabled || typeof document === "undefined") return;
    const tick = () => setNow(Date.now());
    let timer: ReturnType<typeof setInterval> | null = null;
    const stop = () => {
      if (timer !== null) {
        clearInterval(timer);
        timer = null;
      }
    };
    const start = () => {
      stop();
      timer = setInterval(tick, MINUTE);
    };
    const onVisibility = () => {
      if (document.hidden) stop();
      else {
        tick();
        start();
      }
    };
    if (!document.hidden) start();
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      stop();
      document.removeEventListener("visibilitychange", onVisibility);
    };
  }, [enabled]);
  return now;
}
