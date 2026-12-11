// Owner of the answer's visual view (OpenBoard #44496): the model composes it from the json-render catalog
// only (src/lib/viewCatalog.ts), as SpecStream patches in a ```spec fence of its answer, and the harness checks
// every element against this turn's evidence before a browser sees it, as json-render `data-spec` patches. A
// handle stands only if it names a passage verified this turn; a chart's numbers are the harness's own facet
// counts; a quoted figure or quotation must be in its passage code point for code point; a gallery holds only
// the harness's own photo results; nothing but type, props and children survives. What fails is dropped. The
// route tests run the real answer step against the stub model and MCP: plumbing, not a model.
import assert from "node:assert/strict";
import test from "node:test";
import { buildSpecFromParts } from "@json-render/react";
import { catalogPrompt, specHandles, verifyElement, verifySpec } from "../src/lib/viewCatalog.ts";
import { ask, callTool, handleOf, parts, say, startAgent } from "./agent-fixture.mjs";

const PHOTO = { record_id: "rec_photo_1", version_id: "ver_photo_1", corpus_id: "crp_a", part_key: "image", headline: "Le pont", caption: "" };
const evidence = {
  quotes: new Map([
    [1, "Le pont à haubans a ouvert le 3 mars 2025 après deux ans de chantier."],
    [2, "Le chantier a coûté 41 millions d’euros."],
  ]),
  counts: new Map([
    ["published_at", new Map([["2025-03", 4], ["2025-04", 1]])],
    ["source", new Map([["agence", 3], ["radio", Number.NaN]])],
  ]),
  images: [PHOTO],
};
/** The verified props of one element the model wrote, or undefined. */
const verify = (type, props, e = evidence) => verifyElement(type, props, e)?.props;

test("a timeline keeps the events that cite a verified passage, and only their verified handles", () => {
  assert.deepEqual(verify("Timeline", { events: [{ date: "2023", title: "Début\ndu chantier", handles: [1, 7] }, { date: "2025", title: "Inventé", handles: [9] }] }), {
    events: [{ date: "2023", title: "Début du chantier", handles: [1] }],
  });
  assert.equal(verify("Timeline", { events: [{ date: "2025", title: "A", handles: [9] }, { date: "2026", title: "B", handles: [8] }] }), undefined);
});

test("a chart's data are this turn's facet counts, as a Vega-Lite subset, never the model's numbers", () => {
  const forged = { mark: { type: "bar" }, data: { values: [{ value: "2025-03", count: 99 }] }, encoding: {} };
  assert.deepEqual(verify("Chart", { title: "Articles par mois", mark: "bar", facet: "published_at", vegaLite: forged }), {
    title: "Articles par mois",
    mark: "bar",
    facet: "published_at",
    vegaLite: {
      mark: { type: "bar" },
      data: { values: [{ value: "2025-03", count: 4 }, { value: "2025-04", count: 1 }] },
      encoding: { x: { field: "value", type: "ordinal", title: "published_at" }, y: { field: "count", type: "quantitative", title: "Documents" } },
    },
  });
  assert.deepEqual(Object.keys(verify("Chart", { title: "Part", mark: "arc", facet: "published_at" }).vegaLite.encoding), ["theta", "color"]);
  for (const [why, facet] of [["a field never counted", "language"], ["a value counted twice, differently", "source"]])
    assert.equal(verify("Chart", { title: "T", mark: "bar", facet }), undefined, why);
});

test("key figures are a counted value or a figure written in their cited passage", () => {
  const out = verify("Stats", {
    items: [
      { label: "Articles en mars", facet: { field: "published_at", value: "2025-03" }, value: "12" },
      { label: "Coût", value: "41 millions", handles: [2, 1] },
      { label: "Coût inventé", value: "50 millions", handles: [2] },
      { label: "Jamais compté", facet: { field: "published_at", value: "2025-09" } },
    ],
  });
  assert.deepEqual(out.items, [
    { label: "Articles en mars", facet: { field: "published_at", value: "2025-03" }, value: "4" },
    { label: "Coût", value: "41 millions", handles: [2] },
  ]);
});

test("a quotation, a callout, a comparison and a table stand only on verified passages", () => {
  assert.deepEqual(verify("Quote", { text: "« a ouvert le 3 mars 2025 »", handle: 1 }), { text: "a ouvert le 3 mars 2025", handle: 1 });
  assert.equal(verify("Quote", { text: "a ouvert le 4 mars 2025", handle: 1 }), undefined, "not in the passage");
  assert.equal(verify("Quote", { text: "a ouvert le 3 mars 2025", handle: 2 }), undefined, "in another passage");
  assert.equal(verify("Callout", { tone: "info", text: "Un seul témoin.", handles: [9] }), undefined);
  assert.equal(verify("Comparison", { items: [{ name: "A", points: [{ text: "x", handles: [1] }] }, { name: "B", points: [{ text: "y", handles: [9] }] }] }), undefined, "one side left with nothing verified");
  const row = (name, a) => ({ cells: [{ text: name, handles: [] }, { text: "x", handles: a }] });
  assert.deepEqual(verify("Table", { columns: ["Pont", "Ouverture"], rows: [row("A", [1]), row("B", [9]), row("C", [2])] }).rows.map((r) => r.cells[0].text), ["A", "C"]);
  assert.equal(verify("Button", { label: "x" }), undefined, "outside the catalog");
  assert.equal(verify("Callout", { tone: "info", text: { $state: "/secret" }, handles: [1] }), undefined, "an expression is not text");
});

test("a gallery holds the harness's own photos, whatever the model wrote, and none without them", () => {
  assert.deepEqual(verify("Gallery", { images: [{ record_id: "rec_injected" }] }), { images: [PHOTO] });
  assert.equal(verify("Gallery", {}, { ...evidence, images: [] }), undefined);
});

test("a spec keeps one View root with its verified children, and nothing but type, props and children", () => {
  const spec = verifySpec(
    {
      root: "main",
      state: { secret: 1 },
      elements: {
        main: { type: "View", props: { title: "Le pont" }, children: ["t", "bad", "q", "missing", "t"], visible: { $state: "/x" } },
        t: { type: "Timeline", props: { events: [{ date: "2023", title: "A", handles: [1] }, { date: "2025", title: "B", handles: [1] }] }, children: [], on: { press: { action: "setState" } } },
        bad: { type: "Callout", props: { tone: "info", text: "x", handles: [9] }, children: [] },
        q: { type: "Quote", props: { text: "Le chantier a coûté 41 millions", handle: 2 }, children: [] },
      },
    },
    evidence,
  );
  assert.deepEqual(Object.keys(spec), ["root", "elements"]);
  assert.deepEqual(spec.elements.view, { type: "View", props: { title: "Le pont" }, children: ["t", "q"] });
  assert.deepEqual(Object.keys(spec.elements.t), ["type", "props", "children"]);
  assert.deepEqual(specHandles(spec).sort(), [1, 2]);
  // A leaf at the root is put under a View; nothing verified is no view.
  assert.deepEqual(verifySpec({ root: "q", elements: { q: spec.elements.q } }, evidence).elements.view.children, ["q"]);
  assert.deepEqual(verifySpec({ root: "bad", elements: { bad: { type: "Callout", props: { tone: "info", text: "x", handles: [9] } } } }, evidence), { root: "", elements: {} });
});

const OPENING = "Le pont à haubans a ouvert";
const synthesis = (body) => !body.tools?.length;
const toolResults = (body) => body.messages.filter((m) => m.role === "tool").length;
const photo = { record_id: "rec_photo_9", version_id: "ver_photo_9", corpus_id: "crp_a", headline: "Le pont la nuit", caption: "", media: { part_key: "image", media_type: "image/jpeg" } };
/** An answer with a view: prose, then SpecStream patches in a ```spec fence, as the catalog's instructions ask. */
const withView = (prose, elements) =>
  [
    prose,
    "",
    "```spec",
    JSON.stringify({ op: "add", path: "/root", value: "main" }),
    JSON.stringify({ op: "add", path: "/elements/main", value: { type: "View", props: { title: "Le pont" }, children: Object.keys(elements) } }),
    ...Object.entries(elements).map(([key, value]) => JSON.stringify({ op: "add", path: `/elements/${key}`, value: { ...value, children: [] } })),
    JSON.stringify({ op: "add", path: "/state/secret", value: "x" }),
    "```",
  ].join("\n");

test("the answer step publishes the verified view as json-render patches, with its citations, and drops what it cannot trace", async (t) => {
  const { url, modelRequests } = await startAgent(t, {
    images: async () => ({ items: [photo] }),
    script: ({ body }) => {
      if (!synthesis(body))
        return [callTool("facets", { fields: [{ field: "published_at", interval: "month" }] }), callTool("search", { query: "pont haubans" }), say("Fin.")][toolResults(body)];
      const h = handleOf(body, OPENING);
      return say(
        withView(`Le pont a ouvert le 3 mars 2025 [${h}].`, {
          frise: { type: "Timeline", props: { events: [{ date: "2023", title: "Annonce", handles: [handleOf(body, "Speaker 2")] }, { date: "2025-03-03", title: "Ouverture", handles: [h] }, { date: "2026", title: "Inventé", handles: [h + 50] }] } },
          mois: { type: "Chart", props: { title: "Articles par mois", mark: "bar", facet: "published_at" } },
          cout: { type: "Stats", props: { items: [{ label: "Coût", value: "99 millions", handles: [h] }] } },
          photos: { type: "Gallery", props: {} },
        }),
      );
    },
  });
  const { message } = await ask(url, "Quand le pont a-t-il ouvert ?", { mode: "deep" });
  // The prose went through the claim gate, without the fence.
  const text = parts(message, "text").map((p) => p.text).join("");
  assert.match(text, /^Le pont a ouvert le 3 mars 2025 \[\d+\]\.\s*$/u);
  // The view is the browser's own json-render spec, built from the harness's patches.
  const spec = buildSpecFromParts(message.parts);
  assert.deepEqual(spec.elements.view.children, ["frise", "mois", "photos"]);
  assert.equal(spec.state, undefined);
  assert.deepEqual(spec.elements.frise.props.events.map((e) => e.title), ["Annonce", "Ouverture"]);
  // The stub engine counted 2 and 1 for each of the two modalities.
  assert.deepEqual(spec.elements.mois.props.vegaLite.data.values, [{ value: "2025-03-01T00:00:00Z", count: 4 }, { value: "2025-04-01T00:00:00Z", count: 2 }]);
  assert.deepEqual(spec.elements.photos.props.images.map((i) => i.record_id), ["rec_photo_9"]);
  // A handle only the view cites is published as a citation too, so its pill opens the passage.
  assert.deepEqual(parts(message, "data-citation").map((p) => p.data.handle).sort(), spec.elements.frise.props.events.flatMap((e) => e.handles).sort());
  // The answer step was given the catalog and the counts, and nothing of the photo.
  const answerStep = modelRequests.map((r) => r.body).find(synthesis);
  const seen = JSON.stringify(answerStep);
  assert.ok(seen.includes(JSON.stringify(catalogPrompt()).slice(1, 200)), "the catalog's instructions");
  assert.match(seen, /published_at : 2025-03-01T00:00:00Z \(4\)/u);
  for (const request of modelRequests) assert.ok(!JSON.stringify(request.body).includes("Le pont la nuit"), "a photo reached the model");
});

test("a view the answer streamed is withdrawn when the answer has no cited claim", async (t) => {
  const { url } = await startAgent(t, {
    script: ({ body }) => {
      if (!synthesis(body)) return [callTool("search", { query: "pont haubans" }), say("Fin.")][toolResults(body)];
      return say(withView("Je ne sais pas.", { note: { type: "Callout", props: { tone: "info", text: "Une seule source.", handles: [handleOf(body, OPENING)] } } }));
    },
  });
  const { message } = await ask(url, "Quand le pont a-t-il ouvert ?");
  assert.ok(parts(message, "data-spec").length > 0, "shown while it streamed");
  assert.deepEqual(buildSpecFromParts(message.parts)?.elements ?? {}, {});
  assert.deepEqual(parts(message, "data-citation"), []);
});
