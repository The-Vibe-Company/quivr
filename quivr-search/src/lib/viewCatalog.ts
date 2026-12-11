// The research agent's generative UI catalog, on json-render (@json-render/core): the only
// components the model may compose beside its answer. The model writes a json-render spec
// as SpecStream JSONL patches in its answer (```spec fence, inline mode); the harness compiles
// them, verifies every element against this turn's evidence with the rule of its component,
// and sends the browser only the verified spec, again as SpecStream patches (`data-spec`). The
// browser renders it with json-render's React renderer and the registry of
// `src/components/agent/ViewRenderers.tsx` (`defineRegistry` requires one renderer per entry).
//
// One component is one entry in `components` (props schema and description, which json-render
// turns into the model's instructions) plus its rule in `RULES` (typed by the catalog, so an entry
// without a rule does not compile). See quivr-search/agent/README.md, "The view catalog".
import { defineCatalog, defineSchema, type PromptContext, type Spec } from "@json-render/core";
import { schema as reactSchema } from "@json-render/react/schema";
import { z } from "zod";
import type { ImageData } from "../../agent/contract.ts";

/** The fields `facets` may count; the same list as agent/egress.ts FACET_FIELDS. */
const FACET_FIELDS = ["language", "published_at", "subjects", "tags", "country", "place", "source", "source_type", "author"] as const;

/** What a view may be verified against: only what this turn observed and verified. */
export interface ViewEvidence {
  /** Handle → the exact text of a passage verified this turn and offered to the answer. */
  quotes: ReadonlyMap<number, string>;
  /** What this turn's `facets` calls counted: field (no `metadata.` prefix) → value → count; NaN when counted twice, differently. */
  counts: ReadonlyMap<string, ReadonlyMap<string, number>>;
  /** The photos the harness itself found for this turn (never shown to the model). */
  images: readonly ImageData[];
}

const text = (max: number) => z.string().min(1).max(max);
const handles = z.array(z.number().int().min(1)).min(1).max(6).describe("numéros [n] des passages fournis qui l’établissent");
const BY_SERVER = "rempli par le serveur : ne l’écris pas";
const imageSchema = z.object({
  record_id: z.string(),
  version_id: z.string(),
  corpus_id: z.string(),
  part_key: z.string(),
  media_type: z.string().optional(),
  width: z.number().optional(),
  height: z.number().optional(),
  headline: z.string(),
  caption: z.string(),
  source: z.string().optional(),
  created_at: z.string().optional(),
});
const channel = z.object({ field: z.enum(["value", "count"]), type: z.enum(["ordinal", "nominal", "quantitative"]), title: z.string() });

/**
 * The model's instructions for a view, from the catalog: json-render's documented `promptTemplate` hook. Its default
 * prompt teaches state, actions, bindings, watchers and "realistic sample data", none of which a verified view may
 * hold; this one teaches the SpecStream format, the components and the rule that nothing unverifiable survives.
 */
/** The props the model writes: without the fields the server fills in. */
function modelProps(props: z.ZodType): z.ZodType {
  if (!(props instanceof z.ZodObject)) return props;
  const shape = props.shape as Record<string, z.ZodType>;
  const filled = Object.keys(shape).filter((k) => shape[k].description === BY_SERVER);
  return filled.length ? props.omit(Object.fromEntries(filled.map((k) => [k, true])) as never) : props;
}

function viewPrompt({ catalog, formatZodType }: PromptContext): string {
  const components = (catalog as { components: Record<string, { props: z.ZodType; description: string; slots?: string[] }> }).components;
  const list = Object.entries(components)
    .map(([name, c]) => `- ${name} : ${formatZodType(modelProps(c.props))} — ${c.description}`)
    .join("\n");
  return `Vue visuelle (facultative, en plus du texte, jamais à sa place). Après ta réponse en texte, tu peux ajouter UNE vue : des lignes JSONL (RFC 6902 JSON Patch, une opération par ligne) dans un bloc \`\`\`spec. D’abord la racine, puis chaque élément ; un élément a \`type\`, \`props\` et \`children\` (vide sauf pour \`View\`) :
\`\`\`spec
{"op":"add","path":"/root","value":"view"}
{"op":"add","path":"/elements/view","value":{"type":"View","props":{},"children":["frise"]}}
{"op":"add","path":"/elements/frise","value":{"type":"Timeline","props":{"events":[{"date":"2025-03-03","title":"…","handles":[1]}]},"children":[]}}
\`\`\`
Composants (aucun autre) :
${list}
Règles de la vue :
- Chronologie → Timeline ; nombre ou répartition (dans le temps, par source, par langue…) → Chart ou Stats depuis les « Comptages » ; comparaison → Table ou Comparison. Sinon, pas de vue.
- Chaque élément cite les numéros [n] des passages fournis qui l’établissent (\`handles\`). N’invente, n’arrondis et n’additionne aucun nombre : un graphique prend ses nombres du serveur.
- Pas de \`state\`, de \`visible\`, de \`on\`, de \`repeat\` ni d’expression \`$…\` : le serveur les retire, comme tout élément qu’il ne peut pas vérifier.
- Écris toujours la réponse en texte, citée comme d’habitude, et ne décris pas la vue dans le texte.`;
}

/** json-render's React spec schema, with the instructions above. */
const viewSchema = defineSchema(() => reactSchema.definition, { promptTemplate: viewPrompt });

export const viewCatalog = defineCatalog(viewSchema, {
  components: {
    View: {
      props: z.object({ title: text(120).optional() }),
      slots: ["default"],
      description: "La racine de la vue : un titre facultatif et, comme enfants, les composants ci-dessous (6 au plus).",
    },
    Timeline: {
      props: z.object({
        title: text(120).optional(),
        events: z.array(z.object({ date: text(40), title: text(120), text: text(280).optional(), handles })).min(2).max(20),
      }),
      description: "Chronologie : une suite d’événements datés (question « quand », « dans quel ordre »). Chaque événement cite les passages qui le datent.",
    },
    Chart: {
      props: z.object({
        title: text(120),
        mark: z.enum(["bar", "line", "area", "arc"]),
        facet: z.enum(FACET_FIELDS).describe("le champ compté par `facets`, listé sous « Comptages »"),
        sort: z.enum(["value", "-count"]).optional(),
        limit: z.number().int().min(2).max(30).optional(),
        x_title: text(40).optional(),
        y_title: text(40).optional(),
        vegaLite: z
          .object({ mark: z.object({ type: z.enum(["bar", "line", "area", "arc"]) }), data: z.object({ values: z.array(z.object({ value: z.string(), count: z.number() })) }), encoding: z.record(z.string(), channel) })
          .optional()
          .describe(BY_SERVER),
      }),
      description: "Graphique d’un comptage `facets` de cette recherche (répartition ou évolution) : `mark` bar, line, area ou arc, et le champ compté. Tu ne fournis aucun nombre : le serveur injecte les valeurs comptées.",
    },
    Table: {
      props: z.object({
        title: text(120).optional(),
        columns: z.array(text(60)).min(2).max(6),
        rows: z.array(z.object({ cells: z.array(z.object({ text: text(200), handles: z.array(z.number().int().min(1)).max(6) })).min(2).max(6) })).min(2).max(20),
      }),
      description: "Tableau comparatif : plusieurs éléments (lignes) sur les mêmes critères (colonnes). La première cellule nomme la ligne ; chaque autre cellule cite au moins un passage.",
    },
    Stats: {
      props: z.object({
        items: z
          .array(
            z.object({
              label: text(60),
              facet: z.object({ field: z.enum(FACET_FIELDS), value: text(80) }).optional().describe("une valeur comptée par `facets` : le serveur écrit son nombre"),
              value: text(40).optional().describe("sans `facet` : le chiffre tel qu’il est écrit dans le passage cité"),
              handles: handles.optional(),
            }),
          )
          .min(1)
          .max(4),
      }),
      description: "Chiffres clés (1 à 4 cartes) : un comptage `facets`, ou un chiffre recopié mot pour mot d’un passage fourni, avec son numéro.",
    },
    Quote: {
      props: z.object({ text: text(400), handle: z.number().int().min(1), attribution: text(80).optional() }),
      description: "Citation clé mise en exergue : un extrait recopié mot pour mot d’un seul passage fourni, avec son numéro.",
    },
    Callout: {
      props: z.object({ tone: z.enum(["info", "warning"]), text: text(300), handles }),
      description: "Encadré : un point d’attention ou une limite des sources, en une ou deux phrases, cité.",
    },
    Comparison: {
      props: z.object({
        title: text(120).optional(),
        items: z.array(z.object({ name: text(60), points: z.array(z.object({ text: text(200), handles })).min(1).max(6) })).min(2).max(4),
      }),
      description: "Comparaison côte à côte de 2 à 4 éléments (positions, options, versions), chacun avec ses points cités.",
    },
    Gallery: {
      props: z.object({ title: text(120).optional(), images: z.array(imageSchema).optional().describe(BY_SERVER) }),
      description: "Galerie des photos que le serveur a trouvées pour cette question. Tu ne les vois pas : demande-la seulement si des photos aideraient le lecteur ; sans photo, elle est retirée.",
    },
  },
  actions: {},
});

type Components = typeof viewCatalog.data.components;
export type ViewType = keyof Components;
export type ViewProps<K extends ViewType> = z.infer<Components[K]["props"]>;

// ── The rules ────────────────────────────────────────────────────────────────

/** One line of plain text: control characters out, spaces collapsed, cut to `max` code points. */
export const plain = (value: string, max: number): string =>
  Array.from(value.replace(/[\p{Cc}\p{Zl}\p{Zp}]+/gu, " ").replace(/\s+/gu, " ").trim())
    .slice(0, max)
    .join("");
const optional = (value: string | undefined, max: number) => (value && plain(value, max) ? plain(value, max) : undefined);
const verifiedOf = (hs: readonly number[] | undefined, e: ViewEvidence): number[] => [...new Set(hs ?? [])].filter((h) => e.quotes.has(h));
const quotedBy = (s: string, hs: readonly number[], e: ViewEvidence): boolean => hs.some((h) => e.quotes.get(h)?.includes(s) ?? false);
const strip = <T extends object>(o: T): T => Object.fromEntries(Object.entries(o).filter(([, v]) => v !== undefined)) as T;

/**
 * The rule of each component: its verified props, or undefined to drop it. A rule rebuilds the props from
 * what it checked, so nothing it did not check (an expression, a binding, a server field) passes through.
 */
const RULES: { [K in ViewType]: (input: ViewProps<K>, e: ViewEvidence) => ViewProps<K> | undefined } = {
  View: (input) => strip({ title: optional(input.title, 120) }),

  Timeline(input, e) {
    const events = input.events.flatMap((ev) => {
      const cited = verifiedOf(ev.handles, e);
      const [date, title] = [plain(ev.date, 40), plain(ev.title, 120)];
      return cited.length && date && title ? [strip({ date, title, text: optional(ev.text, 280), handles: cited })] : [];
    });
    return events.length ? strip({ title: optional(input.title, 120), events }) : undefined;
  },

  Chart(input, e) {
    // The numbers are the harness's: every value this turn counted for the field, never one the model wrote.
    const counted = e.counts.get(input.facet);
    const all = [...(counted ?? [])].map(([value, count]) => ({ value, count }));
    if (all.length < 2 || !all.every((v) => Number.isFinite(v.count))) return undefined;
    const temporal = input.facet === "published_at";
    const order = input.sort ?? (temporal ? "value" : "-count");
    const values = all
      .sort((a, b) => (order === "value" ? a.value.localeCompare(b.value) : b.count - a.count))
      .slice(0, input.limit ?? 30)
      .map((v) => ({ value: plain(v.value, 60), count: v.count }));
    const category = { field: "value" as const, type: temporal ? ("ordinal" as const) : ("nominal" as const), title: optional(input.x_title, 40) ?? input.facet };
    const quantity = { field: "count" as const, type: "quantitative" as const, title: optional(input.y_title, 40) ?? "Documents" };
    return strip({
      title: plain(input.title, 120),
      mark: input.mark,
      facet: input.facet,
      // A Vega-Lite subset of the chart, for the renderer: data from the counts, never from the model.
      vegaLite: {
        mark: { type: input.mark },
        data: { values },
        encoding: (input.mark === "arc" ? { theta: quantity, color: category } : { x: category, y: quantity }) as Record<string, typeof quantity | typeof category>,
      },
    });
  },

  Table(input, e) {
    const columns = input.columns.map((c) => plain(c, 60));
    const rows = input.rows.flatMap((row) => {
      if (row.cells.length !== columns.length) return [];
      const cells = row.cells.map((c) => ({ text: plain(c.text, 200), handles: verifiedOf(c.handles, e) }));
      return cells[0].text && cells.slice(1).every((c) => c.text && c.handles.length) ? [{ cells }] : [];
    });
    return rows.length >= 2 && columns.every(Boolean) ? strip({ title: optional(input.title, 120), columns, rows }) : undefined;
  },

  Stats(input, e) {
    const items = input.items.flatMap((item): ViewProps<"Stats">["items"] => {
      const label = plain(item.label, 60);
      if (!label) return [];
      if (item.facet) {
        const count = e.counts.get(item.facet.field)?.get(item.facet.value);
        return count !== undefined && Number.isFinite(count) ? [{ label, facet: { field: item.facet.field, value: plain(item.facet.value, 80) }, value: String(count) }] : [];
      }
      const value = item.value?.trim() ?? "";
      const cited = verifiedOf(item.handles, e).filter((h) => quotedBy(value, [h], e));
      return value && /\p{N}/u.test(value) && cited.length ? [{ label, value: plain(value, 40), handles: cited }] : [];
    });
    return items.length ? { items } : undefined;
  },

  Quote(input, e) {
    const quote = input.text.trim().replace(/^[«“"]\s*|\s*[»”"]$/gu, "");
    if (Array.from(quote).length < 12 || !quotedBy(quote, [input.handle], e)) return undefined;
    return strip({ text: quote, handle: input.handle, attribution: optional(input.attribution, 80) });
  },

  Callout(input, e) {
    const cited = verifiedOf(input.handles, e);
    const body = plain(input.text, 300);
    return cited.length && body ? { tone: input.tone, text: body, handles: cited } : undefined;
  },

  Comparison(input, e) {
    const items = input.items.flatMap((item) => {
      const points = item.points.flatMap((p) => {
        const cited = verifiedOf(p.handles, e);
        const body = plain(p.text, 200);
        return cited.length && body ? [{ text: body, handles: cited }] : [];
      });
      const name = plain(item.name, 60);
      return name && points.length ? [{ name, points }] : [];
    });
    return items.length >= 2 ? strip({ title: optional(input.title, 120), items }) : undefined;
  },

  // The photos are the harness's own image results, whatever the model wrote.
  Gallery: (input, e) => (e.images.length ? strip({ title: optional(input.title, 120), images: e.images.map((i) => ({ ...i })) }) : undefined),
};

/** The catalog as the answer step reads it. */
export const catalogPrompt = (): string => viewCatalog.prompt();

/** At most this many components under the root. */
export const MAX_VIEW_BLOCKS = 6;
/** The root of every verified spec. */
export const VIEW_ROOT = "view";
const KEY = /^[A-Za-z0-9_-]{1,40}$/u;

/** Verifies one element the model wrote; undefined when its type is not in the catalog or it fails its rule. */
export function verifyElement(type: unknown, props: unknown, e: ViewEvidence): { type: ViewType; props: object } | undefined {
  if (typeof type !== "string" || !Object.hasOwn(viewCatalog.data.components, type)) return undefined;
  // Read as the model may write it: a field the server fills in is dropped here, never taken from the model.
  const parsed = modelProps(viewCatalog.data.components[type as ViewType].props).safeParse(props ?? {});
  if (!parsed.success) return undefined;
  const out = (RULES[type as ViewType] as (input: unknown, e: ViewEvidence) => object | undefined)(parsed.data, e);
  return out ? { type: type as ViewType, props: out } : undefined;
}

/**
 * The verified spec of what the model wrote so far: one `View` root, then up to {@link MAX_VIEW_BLOCKS} of its
 * children that pass their rule, in order. Only `type`, `props` and `children` are kept: no state, binding,
 * visibility condition, action or slot of the model's reaches the renderer. A leaf at the root is put under a `View`.
 */
export function verifySpec(raw: unknown, e: ViewEvidence): Spec {
  const spec = (raw ?? {}) as { root?: unknown; elements?: Record<string, { type?: unknown; props?: unknown; children?: unknown }> };
  const elements = spec.elements && typeof spec.elements === "object" ? spec.elements : {};
  const root = typeof spec.root === "string" ? elements[spec.root] : undefined;
  if (!root) return { root: "", elements: {} };
  const atRoot = root.type === "View";
  const keys = atRoot ? (Array.isArray(root.children) ? root.children : []) : [spec.root];
  const out: Spec = { root: VIEW_ROOT, elements: {} };
  const children: string[] = [];
  for (const key of keys) {
    if (typeof key !== "string" || !KEY.test(key) || key === VIEW_ROOT || children.includes(key) || children.length >= MAX_VIEW_BLOCKS) continue;
    const element = elements[key];
    if (!element || element.type === "View") continue;
    const verified = verifyElement(element.type, element.props, e);
    if (!verified) continue;
    out.elements[key] = { type: verified.type, props: verified.props as Record<string, unknown>, children: [] };
    children.push(key);
  }
  if (!children.length) return { root: "", elements: {} };
  const view = verifyElement("View", atRoot ? root.props : {}, e)!;
  out.elements[VIEW_ROOT] = { type: "View", props: view.props as Record<string, unknown>, children };
  return out;
}

/** The handles a verified spec rests on: published as citations with the answer. */
export function specHandles(spec: Spec): number[] {
  const out = new Set<number>();
  const walk = (v: unknown, key = ""): void => {
    if (Array.isArray(v)) v.forEach((x) => walk(x, key === "handles" ? "handle" : ""));
    else if (v && typeof v === "object") for (const [k, x] of Object.entries(v)) walk(x, k);
    else if ((key === "handle" || key === "handles") && typeof v === "number") out.add(v);
  };
  walk(spec.elements);
  return [...out];
}

/** `data-spec`, as json-render's AI SDK parts carry SpecStream: one verified JSON Patch per part. */
export interface SpecPatchData {
  type: "patch";
  patch: { op: "add" | "remove" | "replace" | "move" | "copy" | "test"; path: string; value?: unknown; from?: string };
}
