import { createContext, useContext, type ReactNode } from "react";
import { defineRegistry, JSONUIProvider, Renderer, useJsonRenderMessage, type ComponentContext, type DataPart } from "@json-render/react";
import { Timeline, TimelineDescription, TimelineItem, TimelineTime, TimelineTitle } from "@ui-sdk/react/timeline";
import type { CitationData } from "../../lib/agent";
import { proxyThumbnailUrlOf } from "../../lib/images";
import { viewCatalog } from "../../lib/viewCatalog";
import { CitationPill, PendingPill } from "./CitationPill";

// The renderers of the view catalog (src/lib/viewCatalog.ts), registered with json-render's
// `defineRegistry`, which requires one per catalog component. Every prop was verified by the
// harness; every string is plain text, drawn as text, never as Markdown or HTML.

export interface ViewContext {
  citations: Map<number, CitationData>;
  onInspect: (citation: CitationData, from: HTMLElement | null) => void;
  /** Opens one of the turn's photos in the image viewer. */
  onOpenPhoto: (recordId: string) => void;
}
const Ctx = createContext<ViewContext | null>(null);
const useView = () => useContext(Ctx)!;
type Props<K extends keyof typeof viewCatalog.data.components> = ComponentContext<typeof viewCatalog, K>;

const { registry } = defineRegistry(viewCatalog, {
  components: {
    View: ({ props, children }) => (
      <section className="agent-blocks" aria-label={props.title || "Vue de la réponse"}>
        {props.title && <h3 className="agent-blocks-title">{props.title}</h3>}
        {children}
      </section>
    ),
    Timeline: TimelineView,
    Chart: ChartView,
    Table: TableView,
    Stats: StatsView,
    Quote: QuoteView,
    Callout: CalloutView,
    Comparison: ComparisonView,
    Gallery: GalleryView,
  },
});

/** The answer's view, from its `data-spec` parts (json-render SpecStream), as the harness verified it. */
export function AnswerView({ parts, ctx }: { parts: DataPart[]; ctx: ViewContext }) {
  const { spec, hasSpec } = useJsonRenderMessage(parts);
  if (!hasSpec || !spec?.root) return null;
  return (
    <Ctx.Provider value={ctx}>
      <JSONUIProvider registry={registry}>
        <Renderer spec={spec} registry={registry} />
      </JSONUIProvider>
    </Ctx.Provider>
  );
}

function Pills({ handles }: { handles: readonly number[] | undefined }) {
  const ctx = useView();
  if (!handles?.length) return null;
  return (
    <span className="agent-block-pills">
      {handles.map((h) => {
        const c = ctx.citations.get(h);
        return c ? <CitationPill key={h} citation={c} onOpen={(from) => ctx.onInspect(c, from)} /> : <PendingPill key={h} handle={h} />;
      })}
    </span>
  );
}

function Block({ kind, label, title, children }: { kind: string; label: string; title?: string; children: ReactNode }) {
  return (
    <section className="agent-block" data-kind={kind} aria-label={title || label}>
      {title && <h4 className="agent-block-title">{title}</h4>}
      {children}
    </section>
  );
}

function TimelineView({ props: block }: Props<"Timeline">) {
  return (
    <Block kind="timeline" label="Chronologie" title={block.title}>
      <Timeline className="agent-timeline" aria-label={block.title || "Chronologie"}>
        {block.events.map((e, i) => (
          <TimelineItem key={i} className="agent-timeline-item">
            <TimelineTime className="agent-timeline-time" dateTime={/^\d{4}(-\d{2}){0,2}$/u.test(e.date) ? e.date : undefined}>
              {e.date}
            </TimelineTime>
            <TimelineTitle className="agent-timeline-title" dir="auto">
              {e.title} <Pills handles={e.handles} />
            </TimelineTitle>
            {e.text && (
              <TimelineDescription className="agent-timeline-text" dir="auto">
                {e.text}
              </TimelineDescription>
            )}
          </TimelineItem>
        ))}
      </Timeline>
    </Block>
  );
}

function TableView({ props: block }: Props<"Table">) {
  return (
    <Block kind="table" label="Comparaison" title={block.title}>
      <div className="agent-table-scroll">
        <table className="agent-table">
          <thead>
            <tr>
              {block.columns.map((c, i) => (
                <th key={i} scope="col">
                  {c}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {block.rows.map((row, r) => (
              <tr key={r}>
                {row.cells.map((cell, i) => {
                  const Cell = i === 0 ? "th" : "td";
                  return (
                    <Cell key={i} {...(i === 0 ? { scope: "row" } : {})} dir="auto">
                      {cell.text} <Pills handles={cell.handles} />
                    </Cell>
                  );
                })}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </Block>
  );
}

function StatsView({ props: block }: Props<"Stats">) {
  return (
    <Block kind="stats" label="Chiffres clés">
      <ul className="agent-stats">
        {block.items.map((item, i) => (
          <li key={i} className="agent-stat">
            <span className="agent-stat-value">{"facet" in item ? numbers.format(Number(item.value)) : item.value}</span>
            <span className="agent-stat-label" dir="auto">
              {item.label} {"handles" in item ? <Pills handles={item.handles} /> : <span className="agent-stat-source">· comptage du moteur</span>}
            </span>
          </li>
        ))}
      </ul>
    </Block>
  );
}

function QuoteView({ props: block }: Props<"Quote">) {
  return (
    <Block kind="quote" label="Citation">
      <figure className="agent-quote">
        <blockquote dir="auto">« {block.text} »</blockquote>
        <figcaption>
          {block.attribution && <span dir="auto">{block.attribution} </span>}
          <Pills handles={[block.handle]} />
        </figcaption>
      </figure>
    </Block>
  );
}

function CalloutView({ props: block }: Props<"Callout">) {
  return (
    <aside className="agent-block agent-callout" data-kind="callout" data-tone={block.tone} role="note">
      <span dir="auto">{block.text}</span> <Pills handles={block.handles} />
    </aside>
  );
}

function ComparisonView({ props: block }: Props<"Comparison">) {
  return (
    <Block kind="comparison" label="Comparaison" title={block.title}>
      <div className="agent-comparison">
        {block.items.map((item, i) => (
          <section key={i} className="agent-comparison-item" aria-label={item.name}>
            <h5 dir="auto">{item.name}</h5>
            <ul>
              {item.points.map((p, j) => (
                <li key={j} dir="auto">
                  {p.text} <Pills handles={p.handles} />
                </li>
              ))}
            </ul>
          </section>
        ))}
      </div>
    </Block>
  );
}

function GalleryView({ props: block }: Props<"Gallery">) {
  const ctx = useView();
  return (
    <Block kind="gallery" label="Photos" title={block.title}>
      <ul className="agent-gallery">
        {(block.images ?? []).map((image) => (
          <li key={image.record_id}>
            <button type="button" className="agent-gallery-item" onClick={() => ctx.onOpenPhoto(image.record_id)} title={image.caption || image.headline}>
              <img
                src={proxyThumbnailUrlOf({ record_id: image.record_id, version_id: image.version_id, media: { part_key: image.part_key, media_type: image.media_type || "" } })}
                alt={image.headline}
                loading="lazy"
                decoding="async"
              />
            </button>
          </li>
        ))}
      </ul>
    </Block>
  );
}

// ── Chart: a Vega-Lite subset (mark bar | line | area | arc; one category and one count), drawn as SVG ──

const numbers = new Intl.NumberFormat("fr-FR", { maximumFractionDigits: 2 });
/** Categorical slots in fixed order (agent.css), never cycled: a fifth slice and beyond fold into "Autres". */
const SLOTS = 4;
const slot = (i: number) => `var(--series-${i + 1})`;
const W = 560;
const H = 200;
const PAD = { top: 12, right: 8, bottom: 28, left: 40 };

/** A round top for the axis: 1, 2, 5 × 10ⁿ. */
function niceMax(max: number): number {
  if (max <= 0) return 1;
  const step = 10 ** Math.floor(Math.log10(max));
  return ([1, 2, 5, 10].find((m) => m * step >= max) ?? 10) * step;
}

type VegaLite = NonNullable<Props<"Chart">["props"]["vegaLite"]>;
type Values = VegaLite["data"]["values"];

function ChartView({ props }: Props<"Chart">) {
  // The Vega-Lite subset the harness built from this turn's counts; without it, nothing is drawn.
  const vl = props.vegaLite;
  if (!vl) return null;
  const values = vl.data.values;
  const arc = vl.mark.type === "arc";
  const [category, quantity] = arc ? [vl.encoding.color, vl.encoding.theta] : [vl.encoding.x, vl.encoding.y];
  const block = { title: props.title };
  const tip = (label: string, count: number) => `${label} : ${numbers.format(count)}`;
  return (
    <Block kind="chart" label="Graphique" title={block.title}>
      {arc ? <Pie values={values} title={props.title} tip={tip} /> : <Cartesian vl={vl} title={props.title} tip={tip} />}
      {arc && (
        <ul className="agent-chart-legend">
          {slicesOf(values).map((s, i) => (
            <li key={s.value}>
              <span className="agent-chart-swatch" style={{ background: i < SLOTS ? slot(i) : "var(--series-other)" }} aria-hidden="true" />
              {s.value} ({numbers.format(s.count)})
            </li>
          ))}
        </ul>
      )}
      <p className="agent-block-note">Comptage du moteur pour cette recherche.</p>
      <details className="agent-block-data">
        <summary>Voir les données</summary>
        <table className="agent-table">
          <thead>
            <tr>
              <th scope="col">{category?.title}</th>
              <th scope="col">{quantity?.title}</th>
            </tr>
          </thead>
          <tbody>
            {values.map((v) => (
              <tr key={v.value}>
                <th scope="row">{v.value}</th>
                <td>{numbers.format(v.count)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </details>
    </Block>
  );
}

function Cartesian({ vl, title, tip }: { vl: VegaLite; title: string; tip: (label: string, count: number) => string }) {
  const values = vl.data.values;
  const hi = niceMax(Math.max(...values.map((v) => v.count)));
  const innerW = W - PAD.left - PAD.right;
  const innerH = H - PAD.top - PAD.bottom;
  const y = (v: number) => PAD.top + innerH - (v / hi) * innerH;
  const band = innerW / values.length;
  const every = Math.ceil(values.length / 8);
  const points = values.map((v, i) => [PAD.left + band * (i + 0.5), y(v.count), v] as const);
  const line = points.map(([x, py]) => `${x},${py}`).join(" ");
  return (
    <svg className="agent-chart-plot" viewBox={`0 0 ${W} ${H}`} role="img" aria-label={title} data-tips="" tabIndex={0}>
      {[0, 0.5, 1].map((f) => (
        <g key={f} className="agent-chart-grid">
          <line x1={PAD.left} x2={W - PAD.right} y1={y(f * hi)} y2={y(f * hi)} />
          <text x={PAD.left - 6} y={y(f * hi)} dy="0.32em" textAnchor="end">
            {numbers.format(f * hi)}
          </text>
        </g>
      ))}
      {values.map((v, i) =>
        i % every === 0 ? (
          <text key={v.value} className="agent-chart-label" x={PAD.left + band * (i + 0.5)} y={H - 8} textAnchor="middle">
            {v.value.length > 12 ? `${v.value.slice(0, 11)}…` : v.value}
          </text>
        ) : null,
      )}
      {vl.mark.type === "bar" &&
        values.map((v, i) => {
          const width = Math.max(2, band - 6);
          return (
            <rect
              key={v.value}
              x={PAD.left + band * i + 3}
              y={y(v.count)}
              width={width}
              height={Math.max(1, y(0) - y(v.count))}
              rx={Math.min(4, width / 2)}
              style={{ fill: slot(0) }}
              data-tip={tip(v.value, v.count)}
            />
          );
        })}
      {vl.mark.type === "area" && (
        <polygon className="agent-chart-area" points={`${PAD.left + band * 0.5},${y(0)} ${line} ${PAD.left + band * (values.length - 0.5)},${y(0)}`} style={{ fill: slot(0) }} />
      )}
      {vl.mark.type !== "bar" && (
        <g>
          <polyline className="agent-chart-line" points={line} style={{ stroke: slot(0) }} />
          {points.map(([x, py, v]) => (
            <circle key={v.value} cx={x} cy={py} r={4} style={{ fill: slot(0) }} data-tip={tip(v.value, v.count)} />
          ))}
        </g>
      )}
    </svg>
  );
}

/** The slices of a pie: the four largest, then "Autres". */
function slicesOf(values: Values) {
  const sorted = [...values].sort((a, b) => b.count - a.count);
  if (sorted.length <= SLOTS + 1) return sorted;
  return [...sorted.slice(0, SLOTS), { value: "Autres", count: sorted.slice(SLOTS).reduce((sum, v) => sum + v.count, 0) }];
}

function Pie({ values, title, tip }: { values: Values; title: string; tip: (label: string, count: number) => string }) {
  const slices = slicesOf(values);
  const total = slices.reduce((sum, s) => sum + s.count, 0) || 1;
  const [cx, cy, r] = [H / 2, H / 2, H / 2 - 8];
  let angle = -Math.PI / 2;
  return (
    <svg className="agent-chart-plot" data-kind="pie" viewBox={`0 0 ${H} ${H}`} role="img" aria-label={title} data-tips="" tabIndex={0}>
      {slices.map((s, i) => {
        const sweep = (s.count / total) * Math.PI * 2;
        const [a0, a1] = [angle, (angle += sweep)];
        const fill = i < SLOTS ? slot(i) : "var(--series-other)";
        if (sweep >= Math.PI * 2 - 1e-6) return <circle key={s.value} cx={cx} cy={cy} r={r} style={{ fill }} data-tip={tip(s.value, s.count)} />;
        const large = sweep > Math.PI ? 1 : 0;
        const d = `M${cx},${cy} L${cx + r * Math.cos(a0)},${cy + r * Math.sin(a0)} A${r},${r} 0 ${large} 1 ${cx + r * Math.cos(a1)},${cy + r * Math.sin(a1)} Z`;
        return <path key={s.value} d={d} className="agent-chart-slice" style={{ fill }} data-tip={tip(s.value, s.count)} />;
      })}
    </svg>
  );
}
