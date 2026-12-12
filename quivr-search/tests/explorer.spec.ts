import { test, expect, type Page } from "@playwright/test";
import http from "node:http";
import { once } from "node:events";
import type { Facet } from "../src/lib/explore";
import { daysAgo, fakeEngine, type Engine } from "./fake-engine";

// The Explorer (THE-1171, THE-1204) and the corpora the feed spans, against
// the fake engine's two synthetic corpora: the demo corpus and « Dépêches
// d’agence », which maps a field of its own, desk, and whose first dispatch
// was corrected once. Each step says what the facade answers next; how the
// facade filters, pages and counts is tested in server.test.mjs and
// explore.test.mjs. These specs check what the page asks and shows.

// The four dispatches, as the facade lists them: the last read first.
const WIRES = ["rec_wcup", "rec_wport", "rec_wgrain", "rec_wvote"];
const facet = (field: string, values: [string, number][], interval?: Facet["interval"]): Facet => ({
  field,
  type: interval ? "datetime" : "string",
  ...(interval ? { interval } : {}),
  values: values.map(([value, count]) => ({ value, count })),
});
// The dispatches' publication days, by UTC period like the facade's counts.
const day = (n: number) => daysAgo(n, 12).slice(0, 10);
const WIRE_FACETS = {
  total: 4,
  fields: [
    facet("metadata.language", [["en", 2], ["fr", 2]]),
    facet("metadata.published_at", [[day(2), 1], [day(1), 2], [day(0), 1]], "day"),
    facet("desk", [["economy", 2], ["politics", 1], ["sport", 1]]),
  ],
};

let engine: Engine;
// What the facade answers the Explorer's next list and facets.
const answer = (listed: string[], facets: Engine["explorer"]["facets"] = WIRE_FACETS, excluded?: Engine["explorer"]["excluded"]) =>
  Object.assign(engine.explorer, { listed, facets, excluded });
test.beforeEach(async ({ page }) => {
  engine = await fakeEngine(page);
  answer(WIRES);
  await page.setViewportSize({ width: 1440, height: 900 });
});
test.afterEach(async () => {
  await engine.close();
});

const rows = (page: Page) => page.getByRole("listbox", { name: "Documents" }).getByRole("option");
const headlines = (page: Page) => rows(page).locator(".wire-title");
const corpus = (page: Page, name: string) =>
  page.getByRole("group", { name: "Corpus", exact: true }).getByRole("button", { name: new RegExp(`^${name}`) });
const facets = (page: Page, name: string) =>
  page.getByRole("complementary", { name: "Filtres" }).getByRole("region", { name });
// A facet's values as shown: labels only, never a live count.
const counts = (page: Page, name: string) => facets(page, name).getByRole("listitem");
const pills = (page: Page) => page.getByRole("group", { name: "Filtres actifs" });
const preview = (page: Page) => page.getByRole("complementary", { name: "Aperçu" });
// The address the next Explorer list is read from, its next pages left
// out. Start it before the action.
const listed = (page: Page) =>
  page
    .waitForRequest(
      (r) => new URL(r.url()).pathname === "/demo/explore" && !new URL(r.url()).searchParams.has("cursor"),
      { timeout: 10_000 },
    )
    .then((r) => new URL(r.url()).searchParams);
// The timeline count for the next view. Other fields can still be queued for
// the preceding view (THE-1336); their requests cannot identify this action.
const facetFields = (params: URLSearchParams) => (params.get("fields") || params.get("field") || "").split(",");
const counted = (page: Page) =>
  page
    .waitForRequest((r) => {
      const url = new URL(r.url());
      return url.pathname === "/demo/explore/facets" && url.searchParams.get("field") === "metadata.published_at";
    }, { timeout: 10_000 })
    .then((r) => new URL(r.url()).searchParams);

test("l’Explorer reprend le mode par défaut et conserve le mode choisi au rechargement", async ({ page }) => {
  const modes = page.getByRole("group", { name: "Mode de recherche" });
  const fast = modes.getByRole("button", { name: "Rapide", exact: true });
  const deep = modes.getByRole("button", { name: "Approfondie", exact: true });
  const address = "/?view=explorer&corpora=wires&modality=image&q=port";
  answer(["rec_photo"]);

  engine.options.profiles = [{ name: "default", provider: { kind: "engine" } }];
  let next = listed(page);
  await page.goto(`${address}&profile=deep`);
  expect((await next).get("profile")).toBeNull();
  await expect(page).not.toHaveURL(/profile=/);
  await expect(modes).toHaveCount(0);

  engine.options.profiles = [
    { name: "deep", aliases: ["deep", "default"], provider: { kind: "plugin" } },
    { name: "default", aliases: ["fast"], provider: { kind: "engine" } },
  ];
  next = listed(page);
  await page.reload();
  expect((await next).get("profile")).toBeNull();
  await expect(deep).toHaveAttribute("aria-pressed", "true");
  await expect(fast).toHaveAttribute("aria-pressed", "false");

  next = listed(page);
  await fast.click();
  let params = await next;
  expect([params.get("q"), params.get("profile")]).toEqual(["port", "fast"]);
  await expect(page).toHaveURL(/profile=fast/);

  next = listed(page);
  await page.reload();
  expect((await next).get("profile")).toBe("fast");
  await expect(fast).toHaveAttribute("aria-pressed", "true");

  next = listed(page);
  await deep.click();
  params = await next;
  expect([params.get("q"), params.get("profile")]).toEqual(["port", "deep"]);
  await expect(deep).toHaveAttribute("aria-pressed", "true");
  await expect(page).not.toHaveURL(/profile=/);

  const similar = page.getByRole("button", { name: "Trouver des images similaires à Harbor at dawn" });
  await page.locator(".photo-card").filter({ hasText: "Harbor at dawn" }).hover();
  await similar.click();
  await expect(modes).toHaveCount(0);
});

test("l’Explorer a son onglet après le Fil, s’ouvre sur Tous, passe d’un corpus à l’autre, filtre par facettes et dit quels corpus il exclut", async ({ page }) => {
  // The Fil is the home page; the Explorer is the second tab.
  await page.goto("/");
  const nav = page.getByRole("navigation", { name: "Sections" });
  expect(await nav.locator(".rail-tab").evaluateAll((tabs) => tabs.map((t) => (t as HTMLElement).dataset.tip))).toEqual([
    "Fil",
    "Explorer",
    "Alertes",
    "Sources",
    "Admin",
  ]);
  await expect(nav.getByRole("link", { name: "Fil" })).toHaveAttribute("aria-current", "page");
  await expect(nav.getByRole("link", { name: "Fil" })).toHaveAttribute("href", "/");
  await expect(nav.getByRole("link", { name: "Explorer" })).toHaveAttribute("href", "/?view=explorer");
  await expect(nav.getByRole("link", { name: "Images" })).toHaveCount(0);
  await expect(page.getByRole("list", { name: "Derniers éléments" }).locator(".row")).toHaveCount(8);

  // Opened, the Explorer reads every corpus ("*"), the search ready, the
  // timeline folded and not counted.
  const asked = askedFacets(page);
  answer(engine.ws.articles.map((a) => a.record_id), { fields: [] });
  let next = listed(page);
  await nav.getByRole("link", { name: "Explorer" }).click();
  expect((await next).get("corpora")).toBe("*");
  await expect(nav.getByRole("link", { name: "Explorer" })).toHaveAttribute("aria-current", "page");
  expect(new URL(page.url()).search).toBe("?view=explorer");
  await expect(headlines(page).first()).toHaveText("Orages : la grêle frappe les vergers de la vallée");
  await expect(corpus(page, "Tous")).toHaveAttribute("aria-pressed", "true");
  await expect(corpus(page, "Espace démo")).toHaveAttribute("aria-pressed", "false");
  await expect(page.getByRole("searchbox", { name: "Chercher dans les documents" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Chronologie" })).toHaveAttribute("aria-expanded", "false");
  await expect(page.getByRole("region", { name: "Chronologie" })).toHaveCount(0);
  // Each corpus says how many documents it holds.
  await expect(corpus(page, "Dépêches d’agence")).toHaveText("Dépêches d’agence4");
  await expect(page.getByRole("heading", { name: "Champs de Espace démo" })).toHaveCount(0);
  await expect.poll(() => asked).toContain("metadata.language:fast");
  expect(asked.filter((a) => a.startsWith("metadata.published_at"))).toEqual([]);

  // One corpus at a time and its own field. Its rows come by date, though
  // the cup final was read last, and the next page loads on its own as the
  // end of the list shows.
  answer(WIRES);
  next = listed(page);
  await corpus(page, "Dépêches d’agence").click();
  expect((await next).get("corpora")).toBe("wires");
  await expect(page.getByRole("searchbox", { name: "Chercher dans les documents" })).toHaveAttribute(
    "placeholder",
    "Chercher dans 4 documents",
  );
  await expect(headlines(page)).toHaveText([
    "Port reopens after three-day closure",
    "Récolte de blé : les prix reculent",
    "Cup final moved to Sunday",
    "Le conseil vote le budget",
  ]);
  await expect(counts(page, "Desk")).toHaveText(["economy", "politics", "sport"]);
  await expect(counts(page, "Langue")).toHaveText(["anglais", "français"]);
  await expect(pills(page).getByRole("status")).toHaveText("4 documents");

  // A value asks for the engine's predicate and shows as a pill; with a
  // filter and the timeline folded, the count is the documents listed. The
  // filters column asks for nothing more: its values are the corpus's.
  answer(["rec_wcup", "rec_wport"], { ...WIRE_FACETS, total: 2 });
  next = listed(page);
  const facetsBefore = asked.length;
  await facets(page, "Langue").getByRole("button", { name: /^anglais/ }).click();
  expect(JSON.parse((await next).get("metadata")!)).toEqual([{ field: "metadata.language", any_of: ["en"] }]);
  await expect(headlines(page)).toHaveText(["Port reopens after three-day closure", "Cup final moved to Sunday"]);
  await expect(pills(page).getByRole("button", { name: /^Langue anglais/ })).toBeVisible();
  await expect(pills(page).getByRole("status")).toHaveText("2 documents");
  expect(asked.slice(facetsBefore)).toEqual([]);
  // Opened, the timeline is counted, and the count is the dated documents.
  const dated = counted(page);
  await page.getByRole("button", { name: "Chronologie" }).click();
  expect(JSON.parse((await dated).get("metadata")!)).toEqual([{ field: "metadata.language", any_of: ["en"] }]);
  await expect(page.getByRole("region", { name: "Chronologie" })).toBeVisible();
  await expect(pills(page).getByRole("status")).toHaveText("2 documents datés");

  // The corpus's own field, then every corpus: the field stays picked, the
  // demo corpus is left out and the filters column says so.
  answer(["rec_wcup"], { ...WIRE_FACETS, total: 1 });
  next = listed(page);
  await facets(page, "Desk").getByRole("button", { name: /^sport/ }).click();
  expect(JSON.parse((await next).get("metadata")!)).toContainEqual({ field: "desk", any_of: ["sport"] });
  await expect(headlines(page)).toHaveText(["Cup final moved to Sunday"]);
  answer(["rec_wcup"], { ...WIRE_FACETS, total: 1 }, [{ corpus_id: "demo", fields: ["desk"] }]);
  next = listed(page);
  await corpus(page, "Tous").click();
  expect((await next).get("corpora")).toBe("*");
  await expect(page).not.toHaveURL(/corpora=/);
  await expect(page).toHaveURL(/view=explorer/);
  await expect(page.getByRole("note")).toHaveText("Le corpus « Espace démo » est exclu : il n’a pas le champ « Desk ».");
  // A corpus's own field is offered only while it is picked alone.
  await expect(facets(page, "Desk")).toHaveCount(0);
  await expect(headlines(page)).toHaveText(["Cup final moved to Sunday"]);
  // Removing the field's pill drops its predicate; "Tout effacer" the rest.
  answer(["rec_wcup", "rec_wport"], { ...WIRE_FACETS, total: 2 });
  next = listed(page);
  await pills(page).getByRole("button", { name: /^Desk sport/ }).click();
  expect(JSON.parse((await next).get("metadata")!)).toEqual([{ field: "metadata.language", any_of: ["en"] }]);
  await expect(page.getByRole("note")).toHaveCount(0);
  answer([...engine.ws.articles, ...engine.ws.wires].map((a) => a.record_id));
  await pills(page).getByRole("button", { name: "Tout effacer" }).click();
  await expect(page).not.toHaveURL(/metadata=/);
  await expect(pills(page).getByRole("button")).toHaveCount(0);
  await expect(headlines(page).first()).toHaveText("Orages : la grêle frappe les vergers de la vallée");
});

test("la marque ramène au Fil vidé, et les anciennes adresses ouvrent toujours leur page", async ({ page }) => {
  // From the Explorer, the brand goes home: the Fil, its address bare.
  await page.goto("/?view=explorer&corpora=wires&q=port");
  await expect(page.getByRole("searchbox", { name: "Chercher dans les documents" })).toHaveValue("port");
  await page.getByRole("link", { name: "Quivr Veille, accueil" }).click();
  await expect(page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: "Fil" })).toHaveAttribute(
    "aria-current",
    "page",
  );
  await expect(page.getByRole("list", { name: "Derniers éléments" }).locator(".row")).toHaveCount(8);
  expect(new URL(page.url()).search).toBe("");
  // The Fil's search and its reader are cleared too.
  const storm = engine.ws.articles[0];
  await page.goto(`/?q=port&record=${storm.record_id}&doc=${storm.version_id}`);
  await expect(page.getByRole("searchbox", { name: "Rechercher dans le fil" })).toHaveValue("port");
  await page.getByRole("link", { name: "Quivr Veille, accueil" }).click();
  await expect(page.getByRole("searchbox", { name: "Rechercher dans le fil" })).toHaveValue("");
  expect(new URL(page.url()).search).toBe("");
  // The Fil's older addresses still open it; the Explorer keeps its own.
  for (const old of ["/?view=feed", "/?view=veille"]) {
    await page.goto(old);
    await expect(page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: "Fil" })).toHaveAttribute(
      "aria-current",
      "page",
    );
  }
  await page.goto("/?view=explorer&corpora=wires");
  await expect(corpus(page, "Dépêches d’agence")).toHaveAttribute("aria-pressed", "true");
  await expect(page).toHaveURL(/\/\?view=explorer&corpora=wires$/);
});

test("la chronologie choisit une période en glissant, et l’adresse garde la vue au rechargement", async ({ page }) => {
  const now = Date.now();
  await page.clock.setFixedTime(now);
  await page.goto("/?view=explorer&corpora=wires");
  const toggle = page.getByRole("button", { name: "Chronologie" });
  const opened = counted(page);
  await toggle.click();
  expect((await opened).get("accuracy")).toBe("fast");
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  const bars = page.getByRole("region", { name: "Chronologie" }).getByRole("group", { name: "Documents par jour" });
  const bar = bars.getByRole("button");
  await expect(bar).toHaveCount(3);
  await expect(rows(page)).toHaveCount(4);

  // A drag from the first day to the second picks both, as one date filter.
  const from = (await bar.nth(0).boundingBox())!;
  const to = (await bar.nth(1).boundingBox())!;
  answer(["rec_wcup", "rec_wgrain", "rec_wvote"], { ...WIRE_FACETS, total: 3 });
  let next = listed(page);
  await page.mouse.move(from.x + from.width / 2, from.y + from.height / 2);
  await page.mouse.down();
  await page.mouse.move(to.x + to.width / 2, to.y + to.height / 2, { steps: 4 });
  await page.mouse.up();
  const [range] = JSON.parse((await next).get("metadata")!);
  expect(range).toMatchObject({ field: "metadata.published_at", gte: expect.stringContaining(day(2)), lte: expect.stringContaining(day(1)) });
  await expect(bar.nth(0)).toHaveAttribute("aria-pressed", "true");
  await expect(bar.nth(1)).toHaveAttribute("aria-pressed", "true");
  await expect(bar.nth(2)).toHaveAttribute("aria-pressed", "false");
  await expect(headlines(page)).toHaveText([
    "Récolte de blé : les prix reculent",
    "Cup final moved to Sunday",
    "Le conseil vote le budget",
  ]);
  await expect(pills(page).getByRole("button", { name: /^Période/ })).toBeVisible();
  await expect(pills(page).getByRole("status")).toHaveText("3 documents");

  // Zoomed in, the timeline asks for the range's span and shows it alone;
  // the overview widens it back.
  // Zoomed, only the timeline is read again: the filters column keeps its values.
  const facetReads = askedFacets(page);
  const asked = counted(page);
  await page.getByRole("button", { name: "Zoomer sur la période" }).click();
  expect((await asked).get("window")).toBe(`${range.gte},${range.lte}`);
  await expect(bar).toHaveCount(2);
  expect(facetReads.filter((a) => !a.startsWith("metadata.published_at:"))).toEqual([]);
  // Expire the cached overview so returning to it issues a timeline request.
  await page.clock.setFixedTime(now + 30_000);
  const overview = counted(page);
  await page.getByRole("button", { name: "Vue d’ensemble" }).click();
  expect((await overview).has("window")).toBe(false);
  await expect(bar).toHaveCount(3);

  // A value and a document picked: the address keeps them all.
  answer(["rec_wgrain", "rec_wvote"], { ...WIRE_FACETS, total: 2 });
  next = listed(page);
  await facets(page, "Langue").getByRole("button", { name: /^français/ }).click();
  expect(JSON.parse((await next).get("metadata")!)).toContainEqual({ field: "metadata.language", any_of: ["fr"] });
  await expect(headlines(page)).toHaveText(["Récolte de blé : les prix reculent", "Le conseil vote le budget"]);
  await rows(page).nth(1).click();
  await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText("Le conseil vote le budget");
  await expect(page).toHaveURL(/selected=rec_wvote/);
  await page.reload();
  await expect(headlines(page)).toHaveText(["Récolte de blé : les prix reculent", "Le conseil vote le budget"]);
  // The period in the address opens the timeline.
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await expect(pills(page).getByRole("button", { name: /^Langue français/ })).toBeVisible();
  await expect(bar.nth(1)).toHaveAttribute("aria-pressed", "true");
  await expect(rows(page).nth(1)).toHaveAttribute("aria-selected", "true");
  await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText("Le conseil vote le budget");

  // The period's pill removes the range.
  await pills(page).getByRole("button", { name: /^Période/ }).click();
  await expect(bar.nth(1)).toHaveAttribute("aria-pressed", "false");
  await expect(page).not.toHaveURL(/range=/);
});

// Large corpora (THE-1387): counts come back fast first.
// Answers the fake engine holds back, by "field:accuracy", released when
// the step that waits for them is done, and after each test in any case.
let releases: (() => void)[] = [];
const hold = (key: string) => {
  let release!: () => void;
  engine.explorer.hold ??= new Map();
  engine.explorer.hold.set(key, new Promise<void>((resolve) => (release = resolve)));
  releases.push(release);
  return release;
};
test.afterEach(() => {
  releases.forEach((release) => release());
  releases = [];
});
// The facets the page asks for, as "field:accuracy", in order.
const askedFacets = (page: Page) => {
  const asked: string[] = [];
  page.on("request", (r) => {
    const url = new URL(r.url());
    if (url.pathname === "/demo/explore/facets")
      asked.push(...facetFields(url.searchParams).map((name) => `${name}:${url.searchParams.get("accuracy")}`));
  });
  return asked;
};

// The filters column lists values only (OpenBoard #33350): no count, no
// share bar, no estimate, no age, and never an exact recount. Its values are
// read once per corpus set: a value ticked, another mode or another span
// asks for none again.
test("les filtres listent leurs valeurs sans nombres et ne se relisent qu’au changement de corpus", async ({ page }) => {
  const asOf = new Date(Date.now() - 3 * 60000).toISOString();
  engine.explorer.fast = (field) =>
    field === "metadata.language"
      ? { ...WIRE_FACETS, approximate: true, fields: [facet("metadata.language", [["en", 1200], ["fr", 800]])] }
      : { ...WIRE_FACETS, as_of: asOf };
  const asked = askedFacets(page);
  await page.goto("/?view=explorer&corpora=wires");
  const column = page.getByRole("complementary", { name: "Filtres" });
  await expect(counts(page, "Langue")).toHaveText(["anglais", "français"]);
  await expect(counts(page, "Desk")).toHaveText(["economy", "politics", "sport"]);
  await expect(facets(page, "Langue").getByRole("button", { name: "anglais" })).toHaveAttribute("aria-pressed", "false");
  await expect(column).not.toContainText(/\d/);
  await expect(column).not.toContainText("estimation");
  await expect(column).not.toContainText("Nombres comptés");
  await expect(column.locator(".menu-count, .facet-share, .facet-estimate")).toHaveCount(0);
  await expect.poll(() => asked.length).toBeGreaterThan(0);
  const loaded = [...asked];
  expect(loaded.every((a) => a.endsWith(":fast"))).toBe(true);

  // A value ticked filters the list, and asks for no values again.
  answer(["rec_wport", "rec_wcup"], { ...WIRE_FACETS, total: 2 });
  let next = listed(page);
  await facets(page, "Desk").getByRole("button", { name: "politics" }).click();
  expect(JSON.parse((await next).get("metadata")!)).toEqual([{ field: "desk", any_of: ["politics"] }]);
  await expect(headlines(page)).toHaveText(["Port reopens after three-day closure", "Cup final moved to Sunday"]);
  await expect(facets(page, "Desk").getByRole("button", { name: "politics" })).toHaveAttribute("aria-pressed", "true");
  // Another mode, and back: still nothing asked.
  const modality = page.getByRole("group", { name: "Type de contenu" });
  next = listed(page);
  await modality.getByRole("button", { name: "Textes" }).click();
  expect((await next).get("modality")).toBe("text");
  await expect(counts(page, "Langue")).toHaveText(["anglais", "français"]);
  // Both lists were read already: the client serves them without asking again.
  await modality.getByRole("button", { name: "Tout" }).click();
  await expect(page).not.toHaveURL(/modality=/);
  // Cleared, the list is the corpus's again, still from the client cache.
  answer(WIRES);
  await facets(page, "Desk").getByRole("button", { name: "Effacer Desk" }).click();
  await expect(page).not.toHaveURL(/metadata=/);
  await expect(rows(page)).toHaveCount(4);
  expect(asked).toEqual(loaded);
  expect(asked.some((a) => a.endsWith(":exact"))).toBe(false);

  // Another corpus set reads its values once; coming back reuses the stored ones.
  await corpus(page, "Tous").click();
  await expect.poll(() => asked.length).toBeGreaterThan(loaded.length);
  await expect(counts(page, "Langue")).toHaveText(["anglais", "français"]);
  const all = asked.length;
  await corpus(page, "Dépêches d’agence").click();
  await expect(counts(page, "Desk")).toHaveText(["economy", "politics", "sport"]);
  expect(asked).toHaveLength(all);
});

test("un champ du corpus se compte et se réessaie seul, les autres champs se comptent à l’ouverture", async ({ page }) => {
  const asked = askedFacets(page);
  const desk = hold("desk:fast");
  engine.explorer.fail = new Set(["desk:fast"]);
  await page.goto("/?view=explorer&corpora=wires");
  await expect(counts(page, "Langue")).toHaveText(["anglais", "français"]);
  await expect(facets(page, "Desk")).toHaveAttribute("aria-busy", "true");
  await expect(rows(page)).toHaveCount(4);
  desk();
  await expect(facets(page, "Desk")).toContainText("Les nombres sont momentanément indisponibles.");

  engine.explorer.fail.clear();
  const before = asked.length;
  await facets(page, "Desk").getByRole("button", { name: "Réessayer Desk" }).click();
  await expect(counts(page, "Desk")).toHaveText(["economy", "politics", "sport"]);
  expect(asked.slice(before)).toEqual(["desk:fast"]);

  expect(asked.filter((a) => a.startsWith("metadata.source"))).toEqual([]);
  const opened = page.waitForRequest((r) => facetFields(new URL(r.url()).searchParams).includes("metadata.source"));
  await page.getByText("Autres champs").click();
  expect((await opened).url()).toContain("accuracy=fast");
  await expect(page.getByRole("complementary", { name: "Filtres" })).toContainText("Aucune valeur pour ces filtres.");
  expect(asked.filter((a) => a === "metadata.language:fast")).toHaveLength(1);
});

test("le clavier parcourt la liste, l’aperçu montre les versions, Entrée ouvre le document", async ({ page }) => {
  await page.goto("/?view=explorer&corpora=wires");
  // The first row is previewed: corrected once, with what changed.
  const card = preview(page);
  await expect(card.getByRole("heading", { level: 2 })).toHaveText("Port reopens after three-day closure");
  await expect(card.getByText("corrigée", { exact: true })).toBeVisible();
  await expect(rows(page).first()).toContainText("v2");
  const versions = card.getByRole("region", { name: "Versions" }).getByRole("listitem");
  await expect(versions).toHaveCount(2);
  await expect(versions.first()).toContainText("titre corrigé");
  await expect(versions.last()).toContainText("première version");
  await expect(card.getByRole("definition").first()).toHaveText("transport");

  // ↓ and ↑ move the selection and the preview follows, without moving the
  // list; on a desktop only the columns scroll, never the page.
  const list = page.getByRole("region", { name: "Documents trouvés" });
  const frame = await list.boundingBox();
  await rows(page).first().focus();
  await page.keyboard.press("ArrowDown");
  await expect(rows(page).nth(1)).toHaveAttribute("aria-selected", "true");
  await expect(rows(page).nth(1)).toBeFocused();
  await expect(card.getByRole("heading", { level: 2 })).toHaveText("Récolte de blé : les prix reculent");
  expect(await list.boundingBox()).toEqual(frame);
  expect(await page.evaluate(() => document.documentElement.scrollHeight <= window.innerHeight)).toBe(true);
  await expect(card.getByText("corrigée", { exact: true })).toHaveCount(0);
  await page.keyboard.press("ArrowUp");
  await expect(card.getByRole("heading", { level: 2 })).toHaveText("Port reopens after three-day closure");

  // The source opens on demand.
  await card.getByRole("button", { name: "Source XML" }).click();
  await expect(card.getByRole("region", { name: "Source XML" }).locator("pre")).toContainText('"desk": "economy"');

  // Enter opens the full document.
  await rows(page).first().focus();
  await page.keyboard.press("Enter");
  await expect(page).toHaveURL(/record=rec_wport/);
  await expect(page.getByRole("article").getByRole("heading", { level: 2 })).toHaveText(
    "Port reopens after three-day closure",
  );
});

test("la recherche cherche dans le corpus choisi, et une liste vide propose d’élargir", async ({ page }) => {
  await page.goto("/?view=explorer&corpora=wires");
  await expect(rows(page)).toHaveCount(4);
  const search = page.getByRole("searchbox", { name: "Chercher dans les documents" });
  answer(["rec_wport"]);
  let next = listed(page);
  await search.fill("port");
  const asked = await next;
  expect([asked.get("q"), asked.get("corpora")]).toEqual(["port", "wires"]);
  await expect(headlines(page)).toHaveText(["Port reopens after three-day closure"]);
  await expect(pills(page).getByRole("status")).toHaveText("1 résultat pour « port »");
  await expect(page).toHaveURL(/q=port/);

  answer([]);
  next = listed(page);
  await search.fill("introuvable");
  await next;
  await expect(page.locator(".empty-state").getByRole("heading", { name: "Aucun document pour ces critères." })).toBeVisible();
  answer(WIRES);
  // The browse list was read before the search: it comes back from the cache.
  await page.getByRole("button", { name: "Effacer la recherche" }).click();
  await expect(page).not.toHaveURL(/q=/);
  await expect(rows(page)).toHaveCount(4);
});

for (const view of ["explorer", "feed"] as const) {
  test(`${view} annonce le repli par mots-clés et efface l’avis après reprise`, async ({ page }, info) => {
    const path = view === "explorer" ? "/demo/explore" : "/v0/search";
    const seed = page.waitForResponse((r) => new URL(r.url()).pathname === path);
    await page.goto(view === "explorer" ? "/?view=explorer&corpora=wires" : "/?corpora=demo,wires&q=port");
    const data = await (await seed).json();
    let degraded = true;
    let empty = false;
    let refused = false;
    let release!: () => void;
    const pending = new Promise<void>((resolve) => { release = resolve; });
    await page.route(view === "explorer" ? "**/demo/explore?**" : "**/v0/search", async (route) => {
      await pending;
      await route.fulfill({
        status: refused ? 422 : 200,
        json: refused ? { code: "unsupported_search" } : {
          ...data,
          items: empty ? [] : data.items,
          next_cursor: undefined,
          retrieval_profile: {
            name: "default", version: "v",
            ...(degraded ? { degraded: [{ reason: "vectors_unavailable", corpus_ids: ["wires"] }] } : {}),
          },
        },
      });
    });
    const search = page.getByRole("searchbox", { name: view === "explorer" ? "Chercher dans les documents" : "Rechercher dans le fil" });
    await search.fill("port encore");
    // A delayed fallback must not interrupt someone using the sort control.
    const sort = page.getByLabel("Trier");
    if (view === "explorer") await sort.focus();
    release();
    const notice = page.getByRole("status").filter({ hasText: "Recherche par sens indisponible pendant la reconstruction, résultats par mots-clés" });
    await expect(notice).toBeVisible();
    if (view === "explorer") await expect(sort).toBeFocused();
    const results = view === "explorer" ? rows(page) : page.getByRole("list", { name: "Derniers éléments" }).locator(".row");
    await expect(results.filter({ hasText: "Port reopens after three-day closure" })).toHaveCount(1);
    await page.screenshot({ path: info.outputPath(`${view}-fallback-desktop.png`), fullPage: true });
    await page.setViewportSize({ width: 390, height: 844 });
    await expect(notice).toBeVisible();
    if (view === "explorer") {
      await expect(sort).toBeVisible();
      const gap = await notice.evaluate((banner, select) =>
        banner.getBoundingClientRect().top - select.getBoundingClientRect().bottom, await sort.elementHandle());
      expect(gap).toBeGreaterThanOrEqual(0);
    }
    await page.screenshot({ path: info.outputPath(`${view}-fallback-mobile.png`), fullPage: true });

    empty = true;
    await search.fill("introuvable");
    await expect(page.getByRole("heading", { name: view === "explorer" ? "Aucun document pour ces critères." : "Aucun article ne parle de ça." })).toBeVisible();
    await expect(notice).toBeVisible();
    degraded = false;
    empty = false;
    await search.fill("reprise");
    await expect(results.filter({ hasText: "Port reopens after three-day closure" })).toHaveCount(1);
    await expect(notice).toHaveCount(0);
    refused = true;
    await search.fill("sens");
    await expect(page.getByRole("alert")).toContainText("La recherche par sens est indisponible. Réessayez par mots-clés.");
    await search.fill("");
    await expect(notice).toHaveCount(0);
  });
}

test("sur un écran étroit, l’Explorer tient en une colonne et une ligne ouvre son document", async ({ page }) => {
  await page.setViewportSize({ width: 800, height: 900 });
  await page.goto("/?view=explorer&corpora=wires");
  await expect(rows(page)).toHaveCount(4);
  await expect(preview(page)).toHaveCount(0);
  const list = (await page.getByRole("region", { name: "Documents trouvés" }).boundingBox())!;
  const filters = (await page.getByText("Filtres", { exact: true }).boundingBox())!;
  // One column: the folded filters above the list, both full width.
  expect(filters.y).toBeLessThan(list.y);
  await rows(page).first().click();
  await expect(page).toHaveURL(/record=rec_wport/);
});

test("un document de l’Explorer montre son texte, ses métadonnées, ce qui a changé et sa source brute", async ({
  page,
}) => {
  await page.goto("/?view=explorer&corpora=wires");
  await preview(page).getByRole("button", { name: "Ouvrir" }).click();
  await expect(page).toHaveURL(/record=rec_wport/);
  const article = page.getByRole("article");
  await expect(article.getByRole("heading", { level: 2 })).toHaveText("Port reopens after three-day closure");
  const meta = article.getByRole("region", { name: "Métadonnées" });
  for (const [label, value] of [
    ["Langue", "anglais"],
    ["Sujets", "transport"],
    ["Desk", "economy"],
    ["Corpus", "Dépêches d’agence"],
  ])
    await expect(meta.locator("dl > div").filter({ has: page.getByRole("term").getByText(label, { exact: true }) })).toHaveText(label + value);

  // Two Versions: the current one compared with the earlier, word by word.
  const changes = article.getByRole("region", { name: /Changements depuis la version/ });
  await expect(changes.locator("del").first()).toContainText("remains closed");
  await expect(changes.locator("ins").first()).toContainText("reopens");
  await article.getByRole("button", { name: /Version 1/ }).click();
  await expect(article.getByRole("heading", { level: 2 })).toHaveText("Port remains closed for a third day");
  await expect(article.getByText("Vous lisez une version antérieure.")).toBeVisible();

  // The raw source opens on demand: the current Version's source file
  // described, and its extensions.
  await article.getByRole("button", { name: "Revenir à la version actuelle" }).click();
  await expect(article.getByRole("heading", { level: 2 })).toHaveText("Port reopens after three-day closure");
  const raw = article.locator("details");
  await expect(raw.locator("pre")).toBeHidden();
  await raw.getByText("Source brute").click();
  await expect(raw.getByRole("list", { name: "Fichiers sources" })).toContainText("application/vnd.iptc.g2.newsitem+xml");
  await expect(raw.locator("pre")).toContainText('"desk": "economy"');

  await article.getByRole("button", { name: "Tous les documents" }).click();
  await expect(rows(page)).toHaveCount(4);

  // Clicking the Explorer rail tab while viewing a document also returns to the list.
  await preview(page).getByRole("button", { name: "Ouvrir" }).click();
  await expect(page).toHaveURL(/record=rec_wport/);
  await page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: "Explorer" }).click();
  await expect(rows(page)).toHaveCount(4);
  await expect(page).not.toHaveURL(/record=/);
});

test("le fil et la recherche couvrent les corpus choisis, et une dépêche arrive en direct", async ({ page }) => {
  await page.goto("/");
  const rows = page.getByRole("list", { name: "Derniers éléments" }).locator(".row");
  await expect(rows).toHaveCount(8);
  const filters = page.getByRole("group", { name: "Filtrer le fil" });
  await filters.getByRole("button", { name: /^Corpus/ }).click();
  await page.getByRole("dialog", { name: "Corpus" }).getByRole("button", { name: "Dépêches d’agence" }).click();
  await page.keyboard.press("Escape");
  await expect(page).toHaveURL(/corpora=demo%2Cwires|corpora=demo,wires/);
  await expect(rows).toHaveCount(12);
  // A row of the other corpus names it.
  await expect(rows.filter({ hasText: "Port reopens" }).locator(".row-corpus")).toHaveText("Dépêches d’agence");
  await expect(rows.filter({ hasText: "Orages : la grêle" }).locator(".row-corpus")).toHaveCount(0);

  // A new item of that corpus arrives live in the feed.
  engine.arriveWire();
  await expect(rows.first()).toContainText("Flash : le tunnel rouvre à la circulation");

  // Search spans both corpora.
  const searched = page.waitForRequest((r) => new URL(r.url()).pathname === "/v0/search");
  await page.getByRole("searchbox", { name: "Rechercher dans le fil" }).fill("port");
  expect((await searched).postDataJSON().corpus_ids).toEqual(["demo", "wires"]);
  await expect(rows.filter({ hasText: "Port reopens after three-day closure" })).toHaveCount(1);
});

test("l’Explorer affiche les miniatures, les faits EXIF/IPTC, le filtre de modalité et le temps de recherche", async ({ page }) => {
  const cspViolations: string[] = [];
  await page.addInitScript(() => {
    (window as unknown as { __csp: string[] }).__csp = [];
    document.addEventListener("securitypolicyviolation", (event) => {
      (window as unknown as { __csp: string[] }).__csp.push(event.violatedDirective);
    });
  });

  answer(["rec_photo", "rec_wport"]);
  await page.goto("/?view=explorer&corpora=wires");

  // Wire row renders a lazy thumbnail with fixed dimensions and loaded PNG bytes.
  const photoRow = rows(page).filter({ hasText: "Harbor at dawn" });
  const thumb = photoRow.locator(".wire-thumb img");
  await expect(thumb).toHaveAttribute("loading", "lazy");
  await expect(thumb).toHaveAttribute("decoding", "async");
  await expect(thumb).toHaveAttribute("width", "64");
  await expect(thumb).toHaveAttribute("height", "48");
  await expect(photoRow.locator(".wire-badge")).toHaveText(["Image"]);
  await expect(thumb).toHaveAttribute(
    "src",
    "/demo/explore/records/rec_photo/versions/ver_photo/parts/image/content?variant=thumbnail",
  );
  await expect
    .poll(() => thumb.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth > 0))
    .toBe(true);

  // Preview renders preview image, clean caption (without raw metadata dump), and EXIF/IPTC facts.
  const card = preview(page);
  await expect(card.getByRole("heading", { level: 2 })).toHaveText("Harbor at dawn");
  const previewImg = card.locator(".explorer-image-trigger img");
  await expect(previewImg).toHaveAttribute(
    "src",
    "/demo/explore/records/rec_photo/versions/ver_photo/parts/image/content?variant=preview",
  );
  await expect
    .poll(() => previewImg.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth > 0))
    .toBe(true);
  await expect(card.locator(".preview-lede")).toHaveText("Fishing boats moored beside the northern pier.");
  await expect(card).not.toContainText("RAW_TECH_META");
  const exif = card.getByRole("region", { name: "EXIF / IPTC" });
  await expect(exif).toContainText("1\u202f600 × 1\u202f200 px");
  await expect(exif).toContainText("PNG");
  await expect(exif).toContainText("ExampleCam M5 · 50mm f/1.8");
  await expect(exif).toContainText("50 mm · f/2,8 · 1/250 s · ISO 400");
  await expect(exif).toContainText("Old Pier, Harborville, Exampleland");
  await expect(exif).toContainText("Alex Photographer");
  await expect(exif).toContainText("Example Photo Pool");

  // Preview falls back cleanly from variant=preview to variant=thumbnail on 404.
  engine.explorer.failPreview = true;
  await page.reload();
  await expect(card.getByRole("heading", { level: 2 })).toHaveText("Harbor at dawn");
  await expect(previewImg).toHaveAttribute(
    "src",
    "/demo/explore/records/rec_photo/versions/ver_photo/parts/image/content?variant=thumbnail",
  );
  await expect
    .poll(() => previewImg.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth > 0))
    .toBe(true);
  engine.explorer.failPreview = false;

  // Clicking the preview opens the original image in a modal dialog with a new-tab link.
  await card.getByRole("button", { name: /Afficher l’image originale/ }).click();
  const dialog = page.getByRole("dialog", { name: "Harbor at dawn" });
  await expect(dialog.locator(".explorer-lightbox-stage img")).toHaveAttribute(
    "src",
    "/demo/explore/records/rec_photo/versions/ver_photo/parts/image/content?variant=original",
  );
  await expect(dialog.getByRole("link", { name: /Ouvrir dans un nouvel onglet/ })).toHaveAttribute(
    "href",
    "/demo/explore/records/rec_photo/versions/ver_photo/parts/image/content?variant=original",
  );
  await dialog.getByRole("button", { name: "Fermer l’image" }).click();
  await expect(dialog).toHaveCount(0);

  // Opening the full RecordPage shows image, caption, EXIF/IPTC card, and updated Source brute note.
  await card.getByRole("button", { name: "Ouvrir" }).click();
  await expect(page).toHaveURL(/record=rec_photo/);
  const article = page.getByRole("article");
  await expect(article.locator(".explorer-image-trigger img")).toHaveAttribute(
    "src",
    "/demo/explore/records/rec_photo/versions/ver_photo/parts/image/content?variant=preview",
  );
  await expect(article.locator(".record-caption")).toHaveText("Fishing boats moored beside the northern pier.");
  await expect(article.locator(".record-text")).not.toContainText("RAW_TECH_META");
  const recordExif = article.getByRole("region", { name: "EXIF / IPTC" });
  await expect(recordExif).toContainText("ExampleCam M5 · 50mm f/1.8");
  await expect(recordExif).toContainText("harbor, boats");
  await article.locator("details").getByText("Source brute").click();
  await expect(article.locator("details")).toContainText("L’image est servie directement par le proxy de contenu.");
  await expect(article.locator("details")).not.toContainText("ne sert pas encore les octets");
  await article.getByRole("button", { name: "Tous les documents" }).click();

  // The mode goes to the facade as ?modality=, the filters left as picked:
  // Images turns the page into the gallery, kept in the address.
  const modality = page.getByRole("group", { name: "Type de contenu" });
  answer(["rec_photo"], { ...WIRE_FACETS, total: 1 });
  let next = listed(page);
  await modality.getByRole("button", { name: "Images" }).click();
  let asked = await next;
  expect([asked.get("modality"), asked.has("metadata")]).toEqual(["image", false]);
  await expect(page).toHaveURL(/modality=image/);
  await expect(modality.getByRole("button", { name: "Images" })).toHaveAttribute("aria-pressed", "true");
  await expect(page.getByRole("region", { name: "Images trouvées" }).locator(".photo-card")).toHaveText([/Harbor at dawn/]);
  await expect(rows(page)).toHaveCount(0);
  const closestNotice = page.getByRole("heading", { name: "Aucune correspondance exacte" });
  await expect(closestNotice).toBeHidden();
  engine.explorer.lowConfidence = true;
  engine.explorer.timing = { routing: 12.2, encode: 24.4, fuse: 5.4 };
  await page.goto("/?view=explorer&corpora=wires&modality=image&q=quay");
  await expect(closestNotice).toBeVisible();
  await expect(page.getByText("Voici les images les plus proches.")).toBeVisible();
  await expect(page.getByRole("region", { name: "Images trouvées" }).locator(".photo-card")).toHaveText([/Harbor at dawn/]);
  await expect(pills(page).locator(".explorer-timing")).toHaveText("42 ms");
  engine.explorer.lowConfidence = false;
  await expect(modality.getByRole("button", { name: "Images" })).toHaveAttribute("aria-pressed", "true");

  // Textes: the reading room again, texts alone.
  answer(["rec_wport"], { ...WIRE_FACETS, total: 1 });
  next = listed(page);
  // The gallery shows no filters column: Textes reads its values once, fast,
  // for the corpus alone; Tout then asks for none.
  const facetReads = askedFacets(page);
  await modality.getByRole("button", { name: "Textes" }).click();
  asked = await next;
  expect([asked.get("modality"), asked.has("metadata")]).toEqual(["text", false]);
  await expect(page).toHaveURL(/modality=text/);
  await expect(headlines(page)).toHaveText(["Port reopens after three-day closure"]);
  await expect(counts(page, "Langue")).toHaveText(["anglais", "français"]);
  expect([...facetReads].sort()).toEqual(["desk:fast", "metadata.country:fast", "metadata.language:fast", "metadata.subjects:fast"]);
  const textReads = facetReads.length;

  // Tout browse lists texts and images together.
  next = listed(page);
  await page.getByRole("searchbox", { name: "Chercher dans les documents" }).fill("");
  expect((await next).has("q")).toBe(false);
  answer(["rec_photo", "rec_wport"]);
  next = listed(page);
  await modality.getByRole("button", { name: "Tout" }).click();
  asked = await next;
  expect([asked.has("modality"), asked.has("metadata")]).toEqual([false, false]);
  await expect(page).not.toHaveURL(/modality=/);
  await expect(headlines(page)).toHaveText(["Harbor at dawn", "Port reopens after three-day closure"]);
  expect(facetReads).toHaveLength(textReads);

  cspViolations.push(...(await page.evaluate(() => (window as unknown as { __csp: string[] }).__csp)));
  expect(cspViolations).toEqual([]);
});

test("Tout lance les recherches en parallèle et présente les images dans un rail", async ({ page }) => {
  engine.options.profiles = [
    { name: "default", provider: { kind: "engine" } },
    { name: "deep", provider: { kind: "plugin" } },
  ];
  // Enough hits to require scrolling inside the rail even on a desktop.
  const original = engine.ws.photos.find((photo) => photo.record_id === "rec_photo")!;
  const extras = Array.from({ length: 15 }, (_, i) => ({
    ...original, record_id: `rec_example_${i}`, title: `Photo exemple ${i + 1}`,
  }));
  engine.ws.photos.push(...extras);
  answer(["rec_photo", "rec_photo_tram", ...extras.map((photo) => photo.record_id), "rec_wport"]);
  engine.explorer.timing = { routing: 12.2, encode: 24.4, fuse: 5.4 };
  let releaseText!: () => void;
  let releaseImages!: () => void;
  const text = new Promise<void>((resolve) => { releaseText = resolve; });
  const images = new Promise<void>((resolve) => { releaseImages = resolve; });
  await page.route((url) => url.pathname === "/demo/explore" && url.searchParams.has("q"), async (route) => {
    const params = new URL(route.request().url()).searchParams;
    if (params.get("modality") === "text") await text;
    if (params.get("modality") === "image" && params.has("limit")) await images;
    await route.fallback();
  });
  const requests: URLSearchParams[] = [];
  const facetRequests: string[] = [];
  page.on("request", (request) => {
    const url = new URL(request.url());
    if (["/demo/explore", "/demo/explore/search"].includes(url.pathname) && url.searchParams.has("q"))
      requests.push(url.searchParams);
    if (url.pathname === "/demo/explore/facets")
      facetRequests.push(url.search);
  });
  const strip = page.locator("section.explorer-image-strip");
  const workspace = page.getByRole("region", { name: "Documents trouvés" });
  try {
    await page.goto("/?view=explorer&corpora=wires");
    await expect(headlines(page).filter({ hasText: "Harbor at dawn" })).toBeVisible();
    await expect(facets(page, "Langue").getByRole("button").first()).toBeVisible();
    const facetsBeforeQuery = facetRequests.length;
    await page.getByRole("searchbox", { name: "Chercher dans les documents" }).fill("harbor");
    await expect.poll(() => requests.map((params) => params.get("modality")).sort()).toEqual(["image", "text"]);
    expect(requests.map((params) => [params.get("q"), params.get("corpora")])).toEqual([
      ["harbor", "wires"], ["harbor", "wires"],
    ]);
    const imageRequest = requests.find((params) => params.get("modality") === "image");
    expect(imageRequest?.get("profile")).toBe("default");
    expect(imageRequest?.get("limit")).toBe("16");
    await expect(strip.locator("[aria-busy=true]")).toBeVisible();
    // The previous list stays on screen, dimmed, until the new one answers.
    await expect(workspace.locator(".explorer-rows[data-pending]")).toBeVisible();
    await expect(headlines(page).filter({ hasText: "Harbor at dawn" })).toBeVisible();
    releaseText();
    await expect(headlines(page)).toHaveText(["Port reopens after three-day closure"]);
    await expect(workspace.locator("[data-media='true']")).toHaveCount(0);
    await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText("Port reopens after three-day closure");
    await expect(strip.locator("[aria-busy=true]")).toBeVisible();
    // Changing the query in Tout mode must never reload the left-sidebar facets.
    expect(facetRequests.length).toBe(facetsBeforeQuery);
  } finally {
    releaseText();
    releaseImages();
  }
  await expect(strip.getByRole("heading", { name: "Images", exact: true })).toBeVisible();
  await expect(strip.getByText("16+ images")).toBeVisible();
  const thumbnails = strip.locator(".photo-card img");
  await expect(thumbnails.nth(3)).toHaveAttribute("fetchpriority", "high");
  await expect(thumbnails.nth(5)).toHaveAttribute("loading", "eager");
  await expect(thumbnails.nth(6)).toHaveAttribute("loading", "lazy");
  expect((await strip.boundingBox())!.y).toBeLessThan((await workspace.boundingBox())!.y);
  await expect(workspace.getByRole("combobox", { name: "Trier" })).toBeVisible();
  await expect(pills(page).getByRole("status")).toHaveText("1 résultat pour « harbor »");
  await expect(pills(page).locator(".explorer-timing")).toHaveText(/\d+\s*ms/);
  await expect(pills(page).locator(".explorer-timing")).toHaveAttribute("title", /Textes : routing.*\nImages : routing/);

  let lightBackground = "";
  for (const scheme of ["light", "dark"] as const) {
    await page.emulateMedia({ colorScheme: scheme });
    const background = await strip.evaluate((el) => getComputedStyle(el).backgroundColor);
    if (scheme === "light") lightBackground = background;
    else expect(background).not.toBe(lightBackground);
    for (const vp of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
      await page.setViewportSize(vp);
      const rail = strip.getByRole("list");
      expect(await rail.evaluate((el) => el.scrollWidth > el.clientWidth)).toBe(true);
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(vp.width);
    }
  }

  const thumbnail = strip.getByRole("button", { name: /Ouvrir l’image : Harbor at dawn/ });
  await expect.poll(() => thumbnail.locator("img").evaluate((img: HTMLImageElement) => img.naturalWidth)).toBeGreaterThan(0);
  await thumbnail.click();
  const lightbox = page.getByRole("dialog", { name: "Harbor at dawn" });
  await expect(lightbox.getByRole("button", { name: "Similaires" })).toBeVisible();
  await lightbox.getByRole("button", { name: "Image suivante" }).click();
  const nextImage = page.getByRole("dialog", { name: "Morning tram crossing the bridge" });
  await expect(nextImage).toBeVisible();
  await nextImage.getByRole("button", { name: "Fermer la visionneuse" }).click();
  expect(requests.map((params) => params.get("modality")).sort()).toEqual(["image", "text"]);

  await strip.getByRole("button", { name: "Voir toutes les images" }).click();
  await expect(page.getByRole("group", { name: "Type de contenu" }).getByRole("button", { name: "Images" }))
    .toHaveAttribute("aria-pressed", "true");
  await expect(page.getByRole("region", { name: "Images trouvées" }).locator(".photo-card")).toHaveCount(17);
  await expect(strip).toHaveCount(0);
  expect(Object.fromEntries(new URL(page.url()).searchParams)).toMatchObject({ q: "harbor", corpora: "wires", modality: "image" });
  expect(Object.fromEntries(requests.at(-1)!)).toEqual({ q: "harbor", corpora: "wires", modality: "image" });

  await page.getByRole("group", { name: "Type de contenu" }).getByRole("button", { name: "Tout" }).click();
  await thumbnail.click();
  await lightbox.getByRole("button", { name: "Similaires" }).click();
  await expect(page.getByRole("list", { name: "Images similaires" })).toBeVisible();
  expect(engine.imageSearches.at(-1)).toMatchObject({ query_blob_id: "blob_rec_photo", corpora: ["wires"] });
});

test("Tout gère les recherches sans images ou sans textes", async ({ page }) => {
  await page.route((url) => url.pathname === "/demo/explore" && url.searchParams.get("modality") === "image" &&
    url.searchParams.get("q") === "indisponible", (route) =>
    route.fulfill({ status: 422, json: { code: "modality_filter_unavailable" } }));
  const strip = page.getByRole("region", { name: "Images trouvées" });
  const search = page.getByRole("searchbox", { name: "Chercher dans les documents" });
  const timing = pills(page).locator(".explorer-timing");
  await page.goto("/?view=explorer&corpora=wires&q=texte");
  await expect(headlines(page)).toHaveCount(4);
  await expect(timing).toBeVisible();
  await expect(strip).toHaveCount(0);

  await search.fill("indisponible");
  await expect(pills(page).getByRole("status")).toHaveText("4 résultats pour « indisponible »");
  await expect(timing).toBeVisible();
  await expect(strip).toHaveCount(0);
  await expect(page.getByRole("alert")).toHaveCount(0);

  answer(["rec_photo"]);
  await search.fill("images seules");
  await expect(strip.getByText("1 image")).toBeVisible();
  await expect(page.getByRole("heading", { name: "Aucun texte pour ces critères." })).toBeVisible();

  answer([]);
  await search.fill("introuvable");
  await expect(page.getByRole("heading", { name: "Aucun document pour ces critères." })).toBeVisible();
  await expect(timing).toBeVisible();
  await expect(strip).toHaveCount(0);
});

test("Tout skips the image strip when all selected corpora are text-only", async ({ page }) => {
  answer(["rec_wport", "rec_photo"]);
  await page.route("**/demo/corpora", async (route) => {
    await route.fulfill({ json: { items: [
      { corpus_id: "wires", name: "Archive", demo: false, common: [], own: [], documents: 2, has_images: false },
    ] } });
  });
  const modalities: string[] = [];
  page.on("request", (request) => {
    const url = new URL(request.url());
    if (url.pathname === "/demo/explore" && url.searchParams.get("q") === "port")
      modalities.push(url.searchParams.get("modality") || "");
  });

  await page.goto("/?view=explorer&q=port");
  await expect(headlines(page)).toHaveText(["Port reopens after three-day closure"]);
  await expect(page.locator(".explorer-image-strip")).toHaveCount(0);
  expect(modalities).toEqual(["text"]);
});

test("une recherche et ses modes réutilisent le cache client sans nouvelle lecture", async ({ page }) => {
  answer(["rec_wport", "rec_wgrain", "rec_photo"]);
  const reads: string[] = [];
  page.on("request", (request) => {
    const url = new URL(request.url());
    if (url.pathname === "/demo/explore" && url.searchParams.has("q"))
      reads.push(url.searchParams.get("modality") || "all");
  });

  await page.goto("/?view=explorer&corpora=wires&q=port");
  await expect(rows(page)).toHaveCount(2);
  await expect.poll(() => reads.length).toBe(2);
  const cached = reads.length;
  const modality = page.getByRole("group", { name: "Type de contenu" });

  // Tout filled the text entry at once: Textes needs no other read.
  await modality.getByRole("button", { name: "Textes" }).click();
  await expect(rows(page)).toHaveCount(2);
  expect(reads.length).toBe(cached);

  // The strip filled the image entry too: Images needs no other read.
  await modality.getByRole("button", { name: "Images" }).click();
  await expect(page.getByRole("region", { name: "Images trouvées" }).locator(".photo-card")).toHaveCount(1);
  expect(reads.length).toBe(cached);

  // Coming back to Tout reuses its own entry, not a fresh pair of searches.
  await modality.getByRole("button", { name: "Tout" }).click();
  await expect(rows(page)).toHaveCount(2);
  expect(reads.length).toBe(cached);

  // Retrying after a failed search refreshes cleanly without permanently disabling recentExplore.
  let failOnce = true;
  await page.route((url) => url.pathname === "/demo/explore" && url.searchParams.get("q") === "retry-cache", (route) => {
    if (failOnce && route.request().url().includes("modality=text")) {
      failOnce = false;
      return route.fulfill({ status: 503, json: { message: "Erreur temporaire." } });
    }
    return route.fallback();
  });
  await page.getByRole("searchbox", { name: "Chercher dans les documents" }).fill("retry-cache");
  await expect(page.getByRole("button", { name: "Réessayer" })).toBeVisible();
  await page.getByRole("button", { name: "Réessayer" }).click();
  await expect(rows(page)).toHaveCount(2);
  const afterRetry = reads.length;
  await modality.getByRole("button", { name: "Textes" }).click();
  await expect(rows(page)).toHaveCount(2);
  expect(reads.length).toBe(afterRetry);
});

test("Tout garde le rail d’images sur le profil rapide quand Approfondie est choisie", async ({ page }) => {
  answer(["rec_wport", "rec_photo"]);
  engine.options.profiles = [
    { name: "default", provider: { kind: "engine" } },
    { name: "deep", aliases: ["deep"], provider: { kind: "plugin" } },
    { name: "fast", aliases: ["fast"], provider: { kind: "engine" } },
  ];
  const profiles = page.waitForRequest("**/v0/search/profiles");
  await page.goto("/?view=explorer&corpora=wires");
  await profiles;

  const searches: URLSearchParams[] = [];
  page.on("request", (request) => {
    const url = new URL(request.url());
    if (url.pathname === "/demo/explore" && url.searchParams.has("q")) searches.push(url.searchParams);
  });
  const modes = page.getByRole("group", { name: "Mode de recherche" });
  await modes.getByRole("button", { name: "Approfondie" }).click();
  await page.getByRole("searchbox", { name: "Chercher dans les documents" }).fill("port");

  await expect.poll(() => searches.length).toBe(2);
  expect(searches.find((params) => params.get("modality") === "text")?.get("profile")).toBe("deep");
  expect(searches.find((params) => params.get("modality") === "image")?.get("profile")).toBe("fast");

  // The fast strip is complete, but cannot answer a deep gallery search.
  await expect(pills(page).locator(".explorer-timing")).toBeVisible();
  await expect(page.locator(".explorer-image-strip .photo-card")).toHaveCount(1);
  answer(["rec_photo_tram"]);
  await page.getByRole("group", { name: "Type de contenu" }).getByRole("button", { name: "Images" }).click();
  await expect(page.getByRole("button", { name: /Ouvrir l’image : Morning tram/ })).toBeVisible();
  expect(searches.at(-1)?.get("profile")).toBe("deep");
});

test("la recherche approfondie affiche les résultats rapides immédiatement puis affine sans perdre la sélection", async ({ page }) => {
  engine.options.profiles = [
    { name: "deep", aliases: ["deep", "default"], provider: { kind: "plugin" } },
    { name: "default", aliases: ["fast"], provider: { kind: "engine" } },
  ];
  const makeItem = (id: string, title: string, publishedAt: string) => ({
    record_id: id,
    version_id: engine.ws.wires.find((wire) => wire.record_id === id)!.version_id,
    corpus_id: "wires",
    source: "Wire",
    title,
    excerpt: `Texte de ${title}`,
    received_at: publishedAt,
    published_at: publishedAt,
    metadata: { "metadata.published_at": [publishedAt], "metadata.source_type": ["news_item"] },
  });
  const fastItems = [
    makeItem("rec_wport", "Port reopens after three-day closure", daysAgo(0, 12)),
    makeItem("rec_wgrain", "Récolte de blé : les prix reculent", daysAgo(1, 12)),
  ];
  let deepItems = [
    makeItem("rec_wvote", "Le conseil vote le budget", daysAgo(0, 14)),
    makeItem("rec_wport", "Port reopens after three-day closure", daysAgo(0, 12)),
    makeItem("rec_wgrain", "Récolte de blé : les prix reculent", daysAgo(1, 12)),
  ];

  let releaseDeep!: () => void;
  let deepPending = new Promise<void>((resolve) => { releaseDeep = resolve; });
  let degradeDeep = false;
  let revoked = false;
  const streamServer = http.createServer(async (_req, res) => {
    res.writeHead(200, {
      "Content-Type": "text/event-stream; charset=utf-8",
      "Cache-Control": "no-store",
      "X-Accel-Buffering": "no",
      "Access-Control-Allow-Origin": "*",
    });
    res.write(`event: fast\ndata: ${JSON.stringify({ items: fastItems, timing: { fuse: 18 } })}\n\n`);
    await deepPending;
    if (res.destroyed) return;
    if (revoked) {
      res.write('event: error\ndata: {"status":409,"message":"La liste des corpus a changé."}\n\n');
    } else if (degradeDeep) {
      res.write(`event: done\ndata: ${JSON.stringify({ stage: "fast", degraded: true })}\n\n`);
    } else {
      res.write(`event: deep\ndata: ${JSON.stringify({ items: deepItems, timing: { rerank: 340 } })}\n\n`);
      res.write(`event: done\ndata: ${JSON.stringify({ stage: "deep" })}\n\n`);
    }
    res.end();
  });
  streamServer.listen(0, "127.0.0.1");
  await once(streamServer, "listening");
  const { port } = streamServer.address() as { port: number };
  try {
    await page.route("**/demo/explore/stream**", (route) => {
      const target = new URL(route.request().url());
      return route.continue({ url: `http://127.0.0.1:${port}${target.pathname}${target.search}` });
    });

    const profilesReq = page.waitForRequest("**/v0/search/profiles");
    await page.goto("/?view=explorer&corpora=wires&modality=text");
    await profilesReq;

    // 1. Trigger a deep text search: fast results appear immediately with "Affinage…" and NO skeleton!
    const search = page.getByRole("searchbox", { name: "Chercher dans les documents" });
    await search.fill("port");
    await expect(headlines(page)).toHaveText([
      "Port reopens after three-day closure",
      "Récolte de blé : les prix reculent",
    ]);
    await expect(page.locator(".explorer-refining")).toHaveText("Affinage…");
    await expect(pills(page).locator(".explorer-timing")).toHaveText("18 ms");
    await expect(page.locator(".explorer-rows[data-pending]")).toHaveCount(0);

    // 2. User clicks the second row while deep is still refining.
    await rows(page).nth(1).click();
    await expect(rows(page).nth(1)).toHaveAttribute("aria-selected", "true");
    await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText("Récolte de blé : les prix reculent");

    // 3. Release deep: rows smoothly update, refining indicator clears, timing updates,
    //    AND the user's clicked record stays selected in both list and preview!
    releaseDeep();
    await expect(headlines(page)).toHaveText([
      "Le conseil vote le budget",
      "Port reopens after three-day closure",
      "Récolte de blé : les prix reculent",
    ]);
    await expect(page.locator(".explorer-refining")).toHaveCount(0);
    await expect(pills(page).locator(".explorer-timing")).toHaveText("340 ms");
    await expect(page.getByRole("option", { name: /Récolte de blé/ })).toHaveAttribute("aria-selected", "true");
    await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText("Récolte de blé : les prix reculent");

    // A withdrawal can arrive while the selected document is already open.
    deepItems = [fastItems[0]];
    deepPending = new Promise<void>((resolve) => { releaseDeep = resolve; });
    await search.fill("document");
    await expect(page.locator(".explorer-refining")).toHaveText("Affinage…");
    await rows(page).nth(1).click();
    await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText("Récolte de blé : les prix reculent");
    await expect(page).toHaveURL(/selected=rec_wgrain/);
    await rows(page).nth(1).press("Enter");
    const article = page.getByRole("article");
    await expect(article.getByRole("heading", { level: 2 })).toHaveText("Récolte de blé : les prix reculent");
    const wires = engine.ws.wires;
    engine.ws.wires = wires.filter((wire) => wire.record_id !== "rec_wgrain");
    releaseDeep();
    await expect(page.getByText("Document introuvable.", { exact: true })).toBeVisible();
    await expect(article).toHaveCount(0);
    await page.getByRole("button", { name: "Tous les documents" }).click();
    engine.ws.wires = wires;
    await expect(headlines(page)).toHaveText(["Port reopens after three-day closure"]);
    await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText("Port reopens after three-day closure");
    await expect(page).not.toHaveURL(/selected=/);

    // Falling off the first page need not mean a withdrawal. The reader
    // stays on the historical Version after the document is read again.
    deepItems = [fastItems[1]];
    deepPending = new Promise<void>((resolve) => { releaseDeep = resolve; });
    await search.fill("historique");
    await expect(page.locator(".explorer-refining")).toHaveText("Affinage…");
    await rows(page).first().press("Enter");
    await article.getByRole("button", { name: /Version 1/ }).click();
    await expect(article.getByRole("heading", { level: 2 })).toHaveText("Port remains closed for a third day");
    const refreshed = page.waitForResponse("**/demo/explore/records/rec_wport");
    releaseDeep();
    await refreshed;
    await expect(article.getByRole("heading", { level: 2 })).toHaveText("Port remains closed for a third day");
    await article.getByRole("button", { name: "Revenir à la version actuelle" }).click();
    await expect(article.getByRole("heading", { level: 2 })).toHaveText("Port reopens after three-day closure");
    await article.getByRole("button", { name: "Tous les documents" }).click();

    // When deep degrades, the fast results stay visible without an alert.
    degradeDeep = true;
    deepPending = new Promise<void>((resolve) => { releaseDeep = resolve; });
    await search.fill("blé");
    await expect(page.locator(".explorer-refining")).toHaveText("Affinage…");
    await expect(headlines(page)).toHaveText([
      "Port reopens after three-day closure",
      "Récolte de blé : les prix reculent",
    ]);
    releaseDeep();
    await expect(page.locator(".explorer-refining")).toHaveCount(0);
    await expect(headlines(page)).toHaveText([
      "Port reopens after three-day closure",
      "Récolte de blé : les prix reculent",
    ]);
    await expect(page.getByRole("alert")).toHaveCount(0);

    // In Tout, a rejected deep stage invalidates both panes and the explicit pick.
    answer(["rec_wport", "rec_photo"]);
    const profiles = page.waitForRequest("**/v0/search/profiles");
    await page.goto("/?view=explorer&corpora=wires");
    await profiles;
    revoked = true;
    deepPending = new Promise<void>((resolve) => { releaseDeep = resolve; });
    await search.fill("retrait");
    await expect(page.locator(".explorer-refining")).toHaveText("Affinage…");
    const strip = page.getByRole("region", { name: "Images trouvées" });
    await expect(strip.locator(".photo-card")).toHaveCount(1);
    await rows(page).nth(1).click();
    await expect(page).toHaveURL(/selected=rec_wgrain/);
    await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText(fastItems[1].title);
    releaseDeep();
    await expect(page.getByText("La liste des corpus a changé.")).toBeVisible();
    await expect(rows(page)).toHaveCount(0);
    await expect(strip).toHaveCount(0);
    await expect(page).not.toHaveURL(/selected=/);
    await expect(preview(page).getByRole("heading", { level: 2 })).toHaveCount(0);
    await expect(page.getByLabel("Trier")).toHaveCount(0);

    revoked = false;
    degradeDeep = false;
    deepItems = [fastItems[0]];
    await page.getByRole("button", { name: "Réessayer" }).click();
    await expect(rows(page)).toHaveCount(1);
    await expect(strip.locator(".photo-card")).toHaveCount(1);
    await expect(page.getByLabel("Trier")).toHaveValue("relevance");
    await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText(fastItems[0].title);
  } finally {
    releaseDeep();
    streamServer.closeAllConnections();
    await new Promise((resolve) => streamServer.close(resolve));
  }
});

test("la transition SSE fast -> deep préserve les nœuds DOM/images, l’aperçu actif et le défilement", async ({ page }) => {
  engine.options.profiles = [
    { name: "deep", aliases: ["deep", "default"], provider: { kind: "plugin" } },
    { name: "default", aliases: ["fast"], provider: { kind: "engine" } },
  ];
  const makeItem = (id: string, title: string, publishedAt: string, score: number, withThumb = false) => ({
    record_id: id,
    version_id: `ver_${id}`,
    corpus_id: "wires",
    namespace: "wire",
    title,
    excerpt: `Texte de ${title}`,
    received_at: publishedAt,
    published_at: publishedAt,
    score,
    metadata: { "metadata.published_at": [publishedAt], "metadata.source_type": ["news_item"] },
    ...(withThumb ? { media: { part_key: "image", media_type: "image/jpeg", width: 640, height: 480 } } : {}),
  });

  // Scenario A: byDay mode — deep prepends a newer day above existing day groups + thumbnails.
  const day2 = daysAgo(2, 12);
  const day3 = daysAgo(3, 12);
  const day1 = daysAgo(1, 12);
  const fastByDay = [
    makeItem("rec_day2", "Dépêche du jour 2", day2, 0.031, true),
    makeItem("rec_day3", "Dépêche du jour 3", day3, 0.025, true),
  ];
  const deepByDay = [
    makeItem("rec_day1", "Dépêche plus récente du jour 1", day1, 0.96, false),
    makeItem("rec_day2", "Dépêche du jour 2", day2, 0.91, true),
    makeItem("rec_day3", "Dépêche du jour 3", day3, 0.84, true),
  ];

  // Scenario B: relevance mode — deep returns the exact same top-N IDs in same order with updated scores.
  const fastSameOrder = [
    makeItem("rec_same_1", "Résultat stable 1", day2, 0.032, true),
    makeItem("rec_same_2", "Résultat stable 2", day3, 0.029, true),
  ];
  const deepSameOrder = [
    makeItem("rec_same_1", "Résultat stable 1", day2, 0.95, true),
    makeItem("rec_same_2", "Résultat stable 2", day3, 0.88, true),
  ];

  // Scenario C: scrolled relevance list — deep prepends 4 new rows above the visible anchor.
  const fastScrolled = Array.from({ length: 40 }, (_, i) =>
    makeItem(`rec_scroll_${i}`, `Document défilé ${i}`, daysAgo(2, 12 - (i % 10)), 0.03 - i * 0.0005),
  );
  const deepScrolled = [
    ...Array.from({ length: 4 }, (_, i) =>
      makeItem(`rec_top_${i}`, `Nouveau premier ${i}`, daysAgo(0, 12 - i), 0.99 - i * 0.01),
    ),
    ...fastScrolled.map((item, i) => ({ ...item, score: 0.9 - i * 0.01 })),
  ];

  let scenario: "byDay" | "sameOrder" | "scrolled" = "byDay";
  let streams = 0;
  let releaseDeep!: () => void;
  let deepPending = new Promise<void>((resolve) => { releaseDeep = resolve; });
  const streamServer = http.createServer(async (_req, res) => {
    const active = scenario;
    streams++;
    const fastPayload = active === "byDay" ? fastByDay : active === "sameOrder" ? fastSameOrder : fastScrolled;
    const deepPayload = active === "byDay" ? deepByDay : active === "sameOrder" ? deepSameOrder : deepScrolled;
    res.writeHead(200, {
      "Content-Type": "text/event-stream; charset=utf-8",
      "Cache-Control": "no-store",
      "X-Accel-Buffering": "no",
      "Access-Control-Allow-Origin": "*",
    });
    res.write(`event: fast\ndata: ${JSON.stringify({ items: fastPayload, timing: { fuse: 15 } })}\n\n`);
    await deepPending;
    if (res.destroyed) return;
    res.write(`event: deep\ndata: ${JSON.stringify({ items: deepPayload, timing: { rerank: 260 } })}\n\n`);
    res.write(`event: done\ndata: ${JSON.stringify({ stage: "deep" })}\n\n`);
    res.end();
  });
  streamServer.listen(0, "127.0.0.1");
  await once(streamServer, "listening");
  const { port } = streamServer.address() as { port: number };
  try {
    const syntheticTitles = new Map([
      ...deepByDay.map((i) => [i.record_id, i] as const),
      ...deepSameOrder.map((i) => [i.record_id, i] as const),
      ...deepScrolled.map((i) => [i.record_id, i] as const),
    ]);
    await page.route("**/demo/explore/records/*", async (route) => {
      const id = decodeURIComponent(new URL(route.request().url()).pathname.split("/").pop() || "");
      const item = syntheticTitles.get(id);
      if (!item) return route.fallback();
      await route.fulfill({
        json: {
          record: {
            record_id: item.record_id,
            source: { corpus_id: "wires", namespace: item.namespace, record_key: item.record_id },
            withdrawn: false,
            current_version_id: item.version_id,
          },
          version: {
            record_id: item.record_id,
            version_id: item.version_id,
            accepted_at: item.published_at,
            manifest: {
              parts: [
                { key: "title", role: "title", content: { kind: "text", text: item.title } },
                { key: "body", role: "body", content: { kind: "text", text: item.excerpt } },
              ],
            },
            extensions: { "quivr.metadata": { data: { published_at: item.published_at } } },
            availability: { state: "retrieval_ready", searchable: true, is_current: true },
          },
          versions: [{ version_id: item.version_id, accepted_at: item.published_at }],
          corpus: engine.ws.corpora.find((c) => c.corpus_id === "wires"),
          blobs: [],
        },
      });
    });
    await page.route("**/demo/explore/stream**", (route) => {
      const target = new URL(route.request().url());
      return route.continue({ url: `http://127.0.0.1:${port}${target.pathname}${target.search}` });
    });

    // 1. Prepending a newer day in date-grouped (sort=recent) mode keeps existing day-group, row & img DOM nodes intact
    //    AND keeps the already-previewed lead anchored without jumping.
    const profilesReq = page.waitForRequest("**/v0/search/profiles");
    await page.goto("/?view=explorer&corpora=wires&modality=text&sort=recent");
    await profilesReq;
    const search = page.getByRole("searchbox", { name: "Chercher dans les documents" });
    await search.fill("jour");
    await expect(headlines(page)).toHaveText(["Dépêche du jour 2", "Dépêche du jour 3"]);
    await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText("Dépêche du jour 2");

    const day2RowBefore = await page.locator('[data-record="rec_day2"]').elementHandle();
    const day2ImgBefore = await page.locator('[data-record="rec_day2"] img').elementHandle();
    const day2GroupBefore = await page.locator('.wire-group:has([data-record="rec_day2"])').elementHandle();

    releaseDeep();
    await expect(headlines(page)).toHaveText([
      "Dépêche plus récente du jour 1",
      "Dépêche du jour 2",
      "Dépêche du jour 3",
    ]);
    await expect(page.locator(".explorer-refining")).toHaveCount(0);
    // Existing day group, row, and thumbnail <img> were NOT torn down or remounted!
    expect(await page.locator('[data-record="rec_day2"]').evaluate((el, prev) => el === prev, day2RowBefore)).toBe(true);
    expect(await page.locator('[data-record="rec_day2"] img').evaluate((el, prev) => el === prev, day2ImgBefore)).toBe(true);
    expect(await page.locator('.wire-group:has([data-record="rec_day2"])').evaluate((el, prev) => el === prev, day2GroupBefore)).toBe(true);
    // Auto-previewed lead stayed anchored on rec_day2 instead of jumping to rec_day1.
    await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText("Dépêche du jour 2");

    // 2. Same top-N IDs in same order (relevance mode) preserves exact row & <img> DOM nodes and updates timing.
    scenario = "sameOrder";
    deepPending = new Promise<void>((resolve) => { releaseDeep = resolve; });
    await page.locator(".explorer-sort select").selectOption("relevance");
    await search.fill("stable");
    await expect(headlines(page)).toHaveText(["Résultat stable 1", "Résultat stable 2"]);
    await expect(pills(page).locator(".explorer-timing")).toHaveText("15 ms");

    const sameRowBefore = await page.locator('[data-record="rec_same_1"]').elementHandle();
    const sameImgBefore = await page.locator('[data-record="rec_same_1"] img').elementHandle();
    releaseDeep();
    await expect(page.locator(".explorer-refining")).toHaveCount(0);
    await expect(pills(page).locator(".explorer-timing")).toHaveText("260 ms");
    expect(await page.locator('[data-record="rec_same_1"]').evaluate((el, prev) => el === prev, sameRowBefore)).toBe(true);
    expect(await page.locator('[data-record="rec_same_1"] img').evaluate((el, prev) => el === prev, sameImgBefore)).toBe(true);

    // 3. Scrolled list stays pixel-locked on its visible anchor when deep prepends new rows above the viewport.
    scenario = "scrolled";
    deepPending = new Promise<void>((resolve) => { releaseDeep = resolve; });
    await search.fill("defile");
    await expect(rows(page)).toHaveCount(40);
    const scroller = page.locator(".explorer-scroll");
    const anchorBefore = await scroller.evaluate((el) => {
      el.scrollTop = 300;
      const box = el.getBoundingClientRect();
      for (const row of el.querySelectorAll<HTMLElement>('[role="option"][data-record]')) {
        const rect = row.getBoundingClientRect();
        if (rect.bottom > box.top + 30) {
          return { recordId: row.dataset.record!, offsetTop: rect.top - box.top, scrollTop: el.scrollTop };
        }
      }
      return null;
    });
    expect(anchorBefore).not.toBeNull();
    expect(anchorBefore!.scrollTop).toBeGreaterThan(0);

    releaseDeep();
    await expect(rows(page)).toHaveCount(44);
    await expect(page.locator(".explorer-refining")).toHaveCount(0);

    const anchorAfter = await scroller.evaluate((el, recordId) => {
      const box = el.getBoundingClientRect();
      const row = el.querySelector<HTMLElement>(`[role="option"][data-record="${CSS.escape(recordId)}"]`);
      return row ? { offsetTop: row.getBoundingClientRect().top - box.top, scrollTop: el.scrollTop } : null;
    }, anchorBefore!.recordId);
    expect(anchorAfter).not.toBeNull();
    expect(anchorAfter!.scrollTop).toBeGreaterThan(anchorBefore!.scrollTop);
    expect(Math.abs(anchorAfter!.offsetTop - anchorBefore!.offsetTop)).toBeLessThanOrEqual(2);

    // A temporary fast-stage anchor belongs to the mounted list. Reopening a
    // warm result uses the deep ranking without another stream.
    const before = streams;
    const nav = page.getByRole("navigation", { name: "Sections" });
    await nav.getByRole("link", { name: "Fil" }).click();
    await expect(rows(page)).toHaveCount(0);
    await nav.getByRole("link", { name: "Explorer" }).click();
    await expect(rows(page).first()).toHaveAttribute("aria-selected", "true");
    await expect(preview(page).getByRole("heading", { level: 2 })).toHaveText("Nouveau premier 0");
    expect(streams).toBe(before);
  } finally {
    releaseDeep();
    streamServer.closeAllConnections();
    await new Promise((resolve) => streamServer.close(resolve));
  }
});

test("la recherche texte en mode Tout et Textes trie par pertinence par défaut et permet de basculer vers Plus récentes", async ({ page }) => {
  // Engine rank order intentionally differs from chronological order (day 2, day 0, day 1).
  answer(["rec_wvote", "rec_wport", "rec_wgrain"]);
  const byRelevance = [
    "Le conseil vote le budget",
    "Port reopens after three-day closure",
    "Récolte de blé : les prix reculent",
  ];
  const byChronology = [
    "Port reopens after three-day closure",
    "Récolte de blé : les prix reculent",
    "Le conseil vote le budget",
  ];

  const list = page.getByRole("listbox", { name: "Documents" });
  const sortSelect = page.getByLabel("Trier");
  const fixedSort = page.locator(".explorer-sort-fixed");
  const search = page.getByRole("searchbox", { name: "Chercher dans les documents" });
  const modality = page.getByRole("group", { name: "Type de contenu" });

  // 1. Browsing starts newest-first with the fixed "Plus récentes" label.
  await page.goto("/?view=explorer&corpora=wires");
  await expect(fixedSort).toHaveText("Plus récentes");
  await expect(sortSelect).toHaveCount(0);
  await expect(list).toHaveAttribute("data-by-day", "true");
  await expect(headlines(page)).toHaveText(byChronology);

  // 2. Searching in Tout defaults to Pertinence (rank order, single group, URL omits sort=relevance).
  await search.fill("budget");
  await expect(headlines(page)).toHaveText(byRelevance);
  await expect(sortSelect).toHaveValue("relevance");
  await expect(sortSelect.locator("option")).toHaveText(["Pertinence", "Plus récentes"]);
  await expect(list).not.toHaveAttribute("data-by-day", "true");
  await expect(list.locator(".wire-day")).toHaveText(["Les plus pertinents d’abord"]);
  await expect(page).toHaveURL(/q=budget/);
  await expect(page).not.toHaveURL(/sort=/);

  // 3. Switching to Textes also defaults to Pertinence in rank order without sort= in URL.
  await modality.getByRole("button", { name: "Textes" }).click();
  await expect(headlines(page)).toHaveText(byRelevance);
  await expect(sortSelect).toHaveValue("relevance");
  await expect(list).not.toHaveAttribute("data-by-day", "true");
  await expect(list.locator(".wire-day")).toHaveText(["Les plus pertinents d’abord"]);
  await expect(page).toHaveURL(/modality=text/);
  await expect(page).not.toHaveURL(/sort=/);

  // 4. Switching dropdown to Plus récentes sorts chronologically grouped by day and persists sort=recent.
  await sortSelect.selectOption("recent");
  await expect(page).toHaveURL(/sort=recent/);
  await expect(list).toHaveAttribute("data-by-day", "true");
  await expect(list.locator(".wire-day")).toHaveCount(3);
  await expect(headlines(page)).toHaveText(byChronology);

  // 5. Clearing the query returns to newest-first browsing with the fixed label and drops sort=recent.
  await search.fill("");
  await expect(fixedSort).toHaveText("Plus récentes");
  await expect(sortSelect).toHaveCount(0);
  await expect(page).not.toHaveURL(/q=/);
  await expect(page).not.toHaveURL(/sort=/);
  await expect(list).toHaveAttribute("data-by-day", "true");
  await expect(headlines(page)).toHaveText(byChronology);

  // 6. Loading a shared URL with ?q=...&sort=recent honors Plus récentes.
  await page.goto("/?view=explorer&corpora=wires&q=budget&sort=recent");
  await expect(sortSelect).toHaveValue("recent");
  await expect(list).toHaveAttribute("data-by-day", "true");
  await expect(list.locator(".wire-day")).toHaveCount(3);
  await expect(headlines(page)).toHaveText(byChronology);
  await expect(page).toHaveURL(/sort=recent/);
});
