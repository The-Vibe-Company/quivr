import { test, expect, type Page, type Request } from "@playwright/test";
import http from "node:http";
import type { AddressInfo } from "node:net";
import { fakeEngine, type Engine } from "./fake-engine";

// The research agent's page (OpenBoard #35975) against the fake engine and
// fixed UIMessageStream turns in the wire shape the harness publishes
// (quivr-search/agent/contract.ts). These specs check what the page asks
// and shows; how the harness searches and verifies is tested on its side.

const MODELS = ["gpt-6.2-sol", "DeepSeek-V4.1-Flash-1017", "mistral-large-4-latest"];
const SERVED = { agent_enabled: true, agent_models: MODELS, agent_default_model: MODELS[0] };
const SSE_HEADERS = {
  "Content-Type": "text/event-stream",
  "Cache-Control": "no-store",
  "x-vercel-ai-ui-message-stream": "v1",
  "Access-Control-Allow-Origin": "*",
  "Access-Control-Allow-Headers": "content-type",
};
const sse = (chunks: object[]) => chunks.map((c) => `data: ${JSON.stringify(c)}\n\n`).join("") + "data: [DONE]\n\n";

// Literal passages of the fake engine's records, by Unicode code points.
const STORM_QUOTE = "Des grêlons ont été signalés autour du village";
const CITATIONS = [
  {
    handle: 1,
    record_id: "rec_storm",
    version_id: "ver_storm",
    corpus_id: "demo",
    part_key: "body",
    start: 69,
    end: 115,
    quote: STORM_QUOTE,
    title: "Orages : la grêle frappe les vergers de la vallée",
    source: "Dépêches exemple",
    modality: "text",
    verified: true,
  },
  {
    handle: 2,
    record_id: "rec_match",
    version_id: "ver_match",
    corpus_id: "demo",
    part_key: "body",
    start: 0,
    end: 42,
    quote: "La rencontre prévue ce soir a été reportée",
    title: "Football : le match du soir reporté en raison des orages",
    modality: "text",
    verified: true,
  },
];
const ANSWER = [
  "## Ce que disent les sources",
  "",
  "Des grêlons ont frappé les vergers de la vallée [1], et le match du soir a été reporté [2].",
  "",
  "- Une cellule de crise est active [1].",
  "- Le montant des dégâts n’est pas connu [9].",
  "",
  "![suivi](https://tracker.example/pixel.png?d=vergers)",
].join("\n");
const step = (id: string, data: object) => ({ type: "data-step", id, data });
const phase = (name: string, status: string) => ({ type: "data-phase", id: name, data: { phase: name, status } });
let replies = 0;
const OPENING = (model: string, mode = "fast") => [
  { type: "start", messageId: `msg_${++replies}`, messageMetadata: { model, mode } },
  { type: "start-step" },
  phase("scope", "done"),
  phase("search", "active"),
  step("s1", { kind: "search", status: "running", query: "grêle vergers", mode: "hybrid", corpora: ["demo"], filters: ["Langue : fr"] }),
];
const CLOSING = [
  step("s1", { kind: "search", status: "done", query: "grêle vergers", mode: "hybrid", corpora: ["demo"], filters: ["Langue : fr"], hits: 3, latency_ms: 412 }),
  phase("search", "done"),
  step("s2", { kind: "read", status: "done", record_id: "rec_storm", title: "Orages : la grêle frappe les vergers", latency_ms: 88 }),
  phase("read", "done"),
  phase("verify", "done"),
  phase("synthesize", "active"),
  // A provider's private reasoning must never be drawn, even if a stream carried it.
  { type: "reasoning-start", id: "r1" },
  { type: "reasoning-delta", id: "r1", delta: "RAISONNEMENT PRIVÉ" },
  { type: "reasoning-end", id: "r1" },
  { type: "text-start", id: "t1" },
  { type: "text-delta", id: "t1", delta: ANSWER },
  { type: "text-end", id: "t1" },
  ...CITATIONS.map((data) => ({ type: "data-citation", id: `c${data.handle}`, data })),
  {
    type: "data-caveat",
    id: "excluded_corpora",
    data: { id: "excluded_corpora", kind: "excluded_corpora", message: "Un corpus n’a pas de date de publication et n’a pas été interrogé.", corpora: ["wires"] },
  },
  phase("synthesize", "done"),
  { type: "finish-step" },
  { type: "finish", finishReason: "stop" },
];

let engine: Engine;
let asked: Array<Record<string, unknown>>;
async function serve(page: Page, session: object = SERVED) {
  engine = await fakeEngine(page);
  asked = [];
  await page.route("**/demo/session", (route) => route.fulfill({ json: { corpus_id: "demo", name: "Espace démo", ...session } }));
  await page.route("**/demo/agent/stream", async (route) => {
    const body = route.request().postDataJSON();
    asked.push(body);
    await route.fulfill({ status: 200, headers: SSE_HEADERS, body: sse([...OPENING(body.model, body.mode), ...CLOSING]) });
  });
}
test.beforeEach(async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
});
test.afterEach(async () => {
  await engine.close();
});

const prompt = (page: Page) => page.getByRole("textbox", { name: "Votre question" });
const answer = (page: Page) => page.getByRole("list", { name: "Conversation" }).locator(":scope > li").last();
const turns = (page: Page) => page.getByRole("list", { name: "Conversation" }).locator(":scope > li");
async function ask(page: Page, text: string) {
  const before = await turns(page).count();
  await prompt(page).fill(text);
  await prompt(page).press("Enter");
  await expect(turns(page)).toHaveCount(before + 2);
  await expect(answer(page).getByRole("region", { name: "Sources citées" })).toBeVisible();
}

test("stays out of the app, its code included, when the facade does not serve the agent", async ({ page }) => {
  const loaded: string[] = [];
  page.on("request", (r: Request) => {
    if (/\/components\/agent\/|agent-(sdk|markdown)/.test(r.url())) loaded.push(r.url());
  });
  await serve(page, { agent_enabled: false, agent_models: [], agent_default_model: "" });
  await page.goto("/?view=agent");
  await expect(page.getByRole("link", { name: "Fil" })).toHaveAttribute("aria-current", "page");
  await expect(page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: "Agent" })).toHaveCount(0);
  await page.getByRole("link", { name: "Explorer" }).click();
  await expect(page.locator("#explorer-search")).toBeVisible();
  await expect(page.getByRole("button", { name: "Demander à l’agent" })).toHaveCount(0);
  expect(loaded).toEqual([]);
});

test("switches among the served models by keyboard and sends the one picked, with the mode", async ({ page }) => {
  await serve(page);
  await page.goto("/?view=agent");
  // "/" puts the cursor in the question box, as it does in the other tabs' search.
  await expect(prompt(page)).toBeVisible();
  await page.locator("body").press("/");
  await expect(prompt(page)).toBeFocused();
  const picker = page.getByRole("button", { name: /^Modèle :/ });
  await expect(picker).toHaveAccessibleName("Modèle : gpt-6.2-sol");

  for (const [index, model] of MODELS.entries()) {
    await picker.focus();
    await picker.press("ArrowDown");
    const items = page.getByRole("menu", { name: "Modèles" }).getByRole("menuitemradio");
    await expect(items).toHaveCount(3);
    for (let i = 0; i < index; i++) await page.keyboard.press("ArrowDown");
    await page.keyboard.press("Enter");
    await expect(picker).toBeFocused();
    await expect(page.getByRole("menu", { name: "Modèles" })).toHaveCount(0);
    await ask(page, `Question ${index + 1}`);
    expect(asked.at(-1)).toMatchObject({ model, mode: "fast" });
    await expect(answer(page).locator(".agent-badge").first()).toHaveText(model.replace(/-latest$/, "").replace(/-\d{4}$/, ""));
  }

  await page.getByRole("radio", { name: "Approfondi" }).click();
  await page.getByRole("button", { name: "Régénérer" }).click();
  await expect.poll(() => asked.length).toBe(4);
  expect(asked[3]).toMatchObject({ model: MODELS[2], mode: "deep", trigger: "regenerate-message" });

  // The pick outlives a reload while the facade still offers it.
  await page.reload();
  await expect(page.getByRole("button", { name: /^Modèle :/ })).toHaveAccessibleName("Modèle : mistral-large-4");
});

test("draws the observed research, the answer and only verified citations, without reasoning or remote images", async ({ page }) => {
  const remote: string[] = [];
  page.on("request", (r: Request) => {
    if (r.url().includes("tracker.example")) remote.push(r.url());
  });
  await serve(page);
  await page.goto("/?view=agent");
  await ask(page, "Que s’est-il passé avec la grêle ?");
  const turn = answer(page);

  const timeline = turn.getByRole("button", { name: "1 recherche · 2 étapes · 2 sources vérifiées" });
  await expect(timeline).toHaveAttribute("aria-expanded", "false");
  await timeline.click();
  const steps = turn.getByRole("list", { name: "Recherches et lectures" }).getByRole("listitem");
  await expect(steps).toHaveCount(2);
  await expect(steps.first()).toContainText("« grêle vergers »");
  await expect(steps.first()).toContainText("3 résultats");
  await expect(steps.first()).toContainText("412 ms");
  await expect(steps.first()).toContainText("Langue : fr");

  await expect(turn.getByRole("heading", { name: "Ce que disent les sources" })).toBeVisible();
  await expect(turn.locator(".agent-markdown").getByRole("button", { name: /^Source \d :/ })).toHaveCount(3);
  // [9] names no verified passage: it stays text, not a pill.
  await expect(turn.locator(".agent-markdown")).toContainText("[9]");
  await expect(turn.getByRole("note").filter({ hasText: "Image externe bloquée" })).toBeVisible();
  await expect(turn.locator(".agent-markdown img")).toHaveCount(0);
  await expect(turn.getByRole("note").filter({ hasText: "Corpus écartés" })).toBeVisible();
  await expect(turn).not.toContainText("RAISONNEMENT PRIVÉ");
  await expect(turn.getByRole("region", { name: "Sources citées" }).getByRole("listitem")).toHaveCount(2);

  await turn.getByRole("button", { name: /^Source 1 :/ }).first().hover();
  await expect(page.getByRole("tooltip")).toContainText(STORM_QUOTE);
  expect(remote).toEqual([]);
});

test("streams the research live and stops it on request", async ({ page }) => {
  // A stream the test writes chunk by chunk.
  let res: http.ServerResponse | undefined;
  let closed = false;
  const server = http.createServer((req, response) => {
    if (req.method === "OPTIONS") return response.writeHead(204, SSE_HEADERS).end();
    response.writeHead(200, SSE_HEADERS);
    res = response;
    req.on("close", () => (closed = true));
  });
  const opened = new Promise<void>((resolve) => server.on("request", (req) => req.method === "POST" && resolve()));
  server.listen(0, "127.0.0.1");
  await new Promise((resolve) => server.once("listening", resolve));
  const live = `http://127.0.0.1:${(server.address() as AddressInfo).port}/stream`;
  try {
    await serve(page);
    await page.route("**/demo/agent/stream", (route) => route.continue({ url: live }));
    await page.goto("/?view=agent");
    await prompt(page).fill("Que s’est-il passé avec la grêle ?");
    await prompt(page).press("Enter");
    await opened;
    res!.write(sse(OPENING(MODELS[0])).replace("data: [DONE]\n\n", ""));

    const turn = answer(page);
    await expect(turn.getByRole("button", { name: "Recherche multi-requêtes…" })).toHaveAttribute("aria-expanded", "true");
    await expect(turn.getByRole("listitem").filter({ hasText: "Exploration des facettes" })).toHaveAttribute("data-status", "done");
    await expect(turn.getByRole("status", { name: "En cours" })).toBeVisible();

    await page.getByRole("button", { name: "Arrêter la recherche" }).click();
    await expect.poll(() => closed).toBe(true);
    await expect(page.getByRole("button", { name: "Envoyer la question" })).toBeVisible();
  } finally {
    res?.destroy();
    await new Promise((resolve) => server.close(resolve));
  }
});

test("opens a cited passage in place, marked, and gives the focus back", async ({ page }) => {
  await serve(page);
  await page.goto("/?view=agent");
  await ask(page, "Que s’est-il passé avec la grêle ?");
  const pill = answer(page).locator(".agent-markdown").getByRole("button", { name: /^Source 1 :/ }).first();
  await pill.focus();
  await page.keyboard.press("Enter");

  const drawer = page.getByRole("dialog", { name: "Source 1" });
  await expect(drawer).toBeVisible();
  await expect(drawer.getByRole("heading", { name: "Orages : la grêle frappe les vergers de la vallée" })).toBeVisible();
  const mark = drawer.locator("mark[data-citation]");
  await expect(mark).toHaveText(STORM_QUOTE);
  await expect(mark).toBeInViewport();
  await page.keyboard.press("Escape");
  await expect(page.locator("dialog")).toHaveCount(0);
  await expect(pill).toBeFocused();
  // The conversation is still there.
  await expect(answer(page).getByRole("heading", { name: "Ce que disent les sources" })).toBeVisible();
});

test("opens a citation as a sheet on a narrow screen", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await serve(page);
  await page.goto("/?view=agent");
  await ask(page, "Que s’est-il passé avec la grêle ?");
  const card = answer(page).getByRole("region", { name: "Sources citées" }).getByRole("button", { name: /^Source 2 :/ });
  await card.click();
  const drawer = page.getByRole("dialog", { name: "Source 2" });
  await expect(drawer.locator("mark[data-citation]")).toHaveText("La rencontre prévue ce soir a été reportée");
  const box = await drawer.boundingBox();
  expect(box && Math.round(box.width)).toBe(390);
  await drawer.getByRole("button", { name: "Fermer la source" }).click();
  await expect(card).toBeFocused();
});

test("takes the Explorer's search and filters as removable scope", async ({ page }) => {
  await serve(page);
  Object.assign(engine.explorer, { listed: ["rec_wport"] });
  await page.goto("/?view=explorer&corpora=wires&q=port&f=desk:economy");
  await expect(page.locator("#explorer-search")).toHaveValue("port");
  await page.getByRole("button", { name: "Demander à l’agent" }).click();

  await expect(prompt(page)).toHaveValue("port");
  await expect(prompt(page)).toBeFocused();
  const scope = page.getByRole("group", { name: "Périmètre de la recherche" });
  await expect(scope).toContainText("Dépêches d’agence");
  await expect(scope).toContainText("Desk : economy");
  await scope.getByRole("button", { name: "Retirer filtre Desk : economy" }).click();
  await expect(scope).not.toContainText("Desk : economy");
  await prompt(page).press("Enter");
  await expect.poll(() => asked.length).toBe(1);
  expect(asked[0]).toMatchObject({ corpora: ["wires"] });
  expect(asked[0]).not.toHaveProperty("predicates");

  await scope.getByRole("button", { name: "Revenir à l’Explorer" }).click();
  await expect(page.locator("#explorer-search")).toHaveValue("port");
});
