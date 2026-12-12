import { test, expect, type Locator, type Page, type Request } from "@playwright/test";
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
    data: { id: "excluded_corpora", kind: "excluded_corpora", message: "Un corpus n’a pas de date de publication et n’a pas été interrogé.", corpora: ["wires"], fields: ["metadata.published_at"] },
  },
  phase("synthesize", "done"),
  { type: "finish-step" },
  { type: "finish", finishReason: "stop" },
];

let engine: Engine;
let asked: Array<Record<string, unknown>>;
async function serve(page: Page, session: object = SERVED, text = ANSWER) {
  engine = await fakeEngine(page);
  asked = [];
  await page.route("**/demo/session", (route) => route.fulfill({ json: { corpus_id: "demo", name: "Espace démo", ...session } }));
  await page.route("**/demo/agent/stream", async (route) => {
    const body = route.request().postDataJSON();
    asked.push(body);
    const closing = CLOSING.map((chunk) => (chunk.type === "text-delta" ? { ...chunk, delta: text } : chunk));
    await route.fulfill({ status: 200, headers: SSE_HEADERS, body: sse([...OPENING(body.model, body.mode), ...closing]) });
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
    // The menu opens on the model in use.
    await expect(page.getByRole("menuitemradio", { checked: true })).toBeFocused();
    await page.keyboard.press("Home");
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

  const timeline = turn.getByRole("button", { name: "1 recherche · 1 document vu · 2 sources vérifiées" });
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
  // With fields: left out for a missing field, not for access.
  await expect(turn.getByRole("note").filter({ hasText: "Corpus écartés" })).toContainText("Non interrogés : Dépêches d’agence (sans ");
  await expect(turn).not.toContainText("RAISONNEMENT PRIVÉ");
  await expect(turn.getByRole("region", { name: "Sources citées" }).getByRole("listitem")).toHaveCount(2);

  await turn.getByRole("button", { name: /^Source 1 :/ }).first().hover();
  await expect(page.getByRole("tooltip")).toContainText(STORM_QUOTE);
  expect(remote).toEqual([]);
});

// What the harness publishes when item 2 of this answer loses its uncited first sentence
// (agent/claims.ts): still item 2, on its own line, with its own citation.
test("draws each cited list item as its own item with its own citation pill", async ({ page }) => {
  await serve(page, SERVED, "1. Des grêlons ont frappé les vergers de la vallée [1]\n2. Le match du soir a été reporté [2]");
  await page.goto("/?view=agent");
  await ask(page, "Que s’est-il passé avec la grêle ?");
  const items = answer(page).locator(".agent-markdown ol > li");
  await expect(items).toHaveCount(2);
  await expect(items.nth(0)).toContainText("Des grêlons ont frappé les vergers de la vallée");
  await expect(items.nth(1)).toContainText("Le match du soir a été reporté");
  // One pill in each, and the right one: the item's citation is not carried by its neighbour.
  await expect(items.nth(0).getByRole("button", { name: /^Source \d :/ })).toHaveCount(1);
  await expect(items.nth(0).getByRole("button", { name: /^Source 1 :/ })).toHaveCount(1);
  await expect(items.nth(1).getByRole("button", { name: /^Source \d :/ })).toHaveCount(1);
  await expect(items.nth(1).getByRole("button", { name: /^Source 2 :/ })).toHaveCount(1);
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

test("shows the research live, its sentences and the documents each search finds, and folds it when the answer starts (390 px)", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  let res: http.ServerResponse | undefined;
  const server = http.createServer((req, response) => {
    if (req.method === "OPTIONS") return response.writeHead(204, SSE_HEADERS).end();
    response.writeHead(200, SSE_HEADERS);
    res = response;
  });
  const opened = new Promise<void>((resolve) => server.on("request", (req) => req.method === "POST" && resolve()));
  server.listen(0, "127.0.0.1");
  await new Promise((resolve) => server.once("listening", resolve));
  const write = (chunks: object[]) => res!.write(sse(chunks).replace("data: [DONE]\n\n", ""));
  const narration = (id: string, text: string) => ({ type: "data-narration", id, data: { text } });
  const found = [
    { record_id: "rec_storm", title: CITATIONS[0].title, source: "Dépêches exemple", published_at: "2025-03-12", modality: "text" },
    { record_id: "rec_other", title: "Bulletin agricole de la vallée", modality: "audio" },
    ...[1, 2, 3, 4].map((n) => ({ record_id: `rec_more_${n}`, title: `Note de suivi des vergers n° ${n}`, modality: "text" })),
  ];
  const search = { kind: "search", query: "grêle vergers", mode: "hybrid", corpora: ["demo"], filters: [] };
  try {
    await serve(page);
    await page.route("**/demo/agent/stream", (route) => route.continue({ url: `http://127.0.0.1:${(server.address() as AddressInfo).port}/stream` }));
    await page.goto("/?view=agent");
    await prompt(page).fill("Que s’est-il passé avec la grêle ?");
    await prompt(page).press("Enter");
    await opened;
    const turn = answer(page);
    const sentence = "Je cherche les dégâts de la grêle dans les vergers pour dater l’épisode.";
    write([
      { type: "start", messageId: `msg_${++replies}`, messageMetadata: { model: MODELS[0], mode: "deep" } },
      phase("search", "active"),
      narration("n1", sentence),
      step("s1", { ...search, status: "running" }),
    ]);
    // Open while live; the agent's sentence is shown and is the only thing announced.
    await expect(turn.getByRole("button", { name: "Recherche multi-requêtes…" })).toHaveAttribute("aria-expanded", "true");
    const trace = turn.getByRole("list", { name: "Recherches et lectures" });
    await expect(trace.getByText(sentence)).toBeVisible();
    await expect(turn.locator("[aria-live]")).toHaveText(sentence);
    await expect(trace.locator(".agent-step").first()).toContainText("« grêle vergers »");

    write([
      step("s1", { ...search, status: "done", hits: 4, latency_ms: 380, found }),
      step("s2", { kind: "read", status: "done", record_id: "rec_storm", title: CITATIONS[0].title, latency_ms: 90 }),
      phase("search", "done"),
      phase("verify", "active"),
      step("s3", { kind: "lookup", status: "done", checked: 12, hits: 9 }),
    ]);
    const chips = trace.getByRole("list", { name: "Documents trouvés" }).getByRole("listitem");
    await expect(chips).toHaveCount(6);
    await expect(chips.first()).toContainText("Dépêches exemple · 12 mars 2025");
    // One row that scrolls sideways, not a column of chips that pushes the trace down.
    const tops = await chips.evaluateAll((items) => items.map((li) => (li as HTMLElement).offsetTop));
    expect(new Set(tops).size).toBe(1);
    const row = trace.getByRole("list", { name: "Documents trouvés" });
    expect(await row.evaluate((el) => el.scrollWidth > el.clientWidth)).toBe(true);
    await expect(trace).toContainText(`Lecture de« ${CITATIONS[0].title} »`);
    await expect(trace).toContainText("12 passages vérifiés, 9 retenus");
    await expect(turn.locator(".agent-activity-stats")).toContainText("1 recherche6 documents vus12 passages vérifiés");
    // Nothing overflows a narrow screen.
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);

    write([
      phase("verify", "done"),
      phase("synthesize", "active"),
      { type: "text-start", id: "t1" },
      { type: "text-delta", id: "t1", delta: "Des grêlons ont frappé les vergers de la vallée [1]." },
      { type: "data-citation", id: "c1", data: CITATIONS[0] },
      { type: "text-end", id: "t1" },
      phase("synthesize", "done"),
      { type: "finish", finishReason: "stop" },
    ]);
    res!.end("data: [DONE]\n\n");
    // The answer folds it into its summary; reopened, a found document that is cited opens its passage.
    const summary = turn.getByRole("button", { name: /^1 recherche · 6 documents vus · 1 source vérifiée/ });
    await expect(summary).toHaveAttribute("aria-expanded", "false");
    await expect(turn.locator("[aria-live]")).toHaveText("");
    await summary.click();
    await expect(chips.nth(1).getByRole("button")).toHaveCount(0);
    await chips.first().getByRole("button").click();
    await expect(page.getByRole("dialog", { name: "Source 1" })).toBeVisible();
  } finally {
    res?.destroy();
    await new Promise((resolve) => server.close(resolve));
  }
});

// Long answers, so that a thread of three turns overflows any screen.
const LONG_ANSWER = [ANSWER, ...Array.from({ length: 24 }, (_, i) => `Paragraphe ${i + 1} : les vergers de la vallée font le compte.`)].join("\n\n");
// The reader sees `target` itself: in the window and not under the composer.
async function expectUncovered(target: Locator, timeout?: number) {
  await expect(target).toBeInViewport({ timeout });
  expect(await target.evaluate((el) => {
    const box = el.getBoundingClientRect();
    const hit = document.elementFromPoint(box.left + box.width / 2, box.top + Math.min(box.height / 2, 12));
    return !!hit && el.contains(hit);
  })).toBe(true);
}
// Scrolls with the wheel, as a reader does, until `target` is in view.
async function wheelTo(page: Page, target: Locator, dy: number) {
  const size = page.viewportSize()!;
  await page.mouse.move(size.width / 2, size.height / 3);
  await expect(async () => {
    await page.mouse.wheel(0, dy);
    await expectUncovered(target, 100);
  }).toPass({ intervals: [0], timeout: 5000 });
}
for (const size of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
  test(`scrolls the whole thread by hand, and keeps the reader's place while an answer streams (${size.width} px)`, async ({ page }) => {
    await page.setViewportSize(size);
    let res: http.ServerResponse | undefined;
    const server = http.createServer((req, response) => {
      if (req.method === "OPTIONS") return response.writeHead(204, SSE_HEADERS).end();
      response.writeHead(200, SSE_HEADERS);
      res = response;
    });
    const opened = new Promise<void>((resolve) => server.on("request", (req) => req.method === "POST" && resolve()));
    server.listen(0, "127.0.0.1");
    await new Promise((resolve) => server.once("listening", resolve));
    try {
      await serve(page, SERVED, LONG_ANSWER);
      await page.goto("/?view=agent");
      await ask(page, "Première question");
      // Scroll and submit in the same frame. The first scroll event can
      // arrive after submission, as when typing shrinks the mobile composer.
      await prompt(page).fill("Deuxième question");
      await expect(page.getByRole("button", { name: "Envoyer la question" })).toBeEnabled();
      await turns(page).first().evaluate((turn) => {
        turn.scrollIntoView({ behavior: "instant", block: "start" });
        document.querySelector<HTMLFormElement>(".agent-composer")!.requestSubmit();
      });
      await expect(turns(page)).toHaveCount(4);
      const composer = page.locator(".agent-composer");
      const lastSources = answer(page).getByRole("region", { name: "Sources citées" });
      // A new answer is followed down to its sources, above the composer.
      await expectUncovered(lastSources.getByRole("button", { name: /^Source 1 :/ }));
      await expectUncovered(prompt(page));

      const first = turns(page).first();
      await wheelTo(page, first.getByText("Première question"), -400);
      await wheelTo(page, turns(page).nth(1).getByRole("region", { name: "Sources citées" }).getByRole("button", { name: /^Source 1 :/ }), 200);

      // The reader scrolls up while the next answer streams: it stays put.
      const live = `http://127.0.0.1:${(server.address() as AddressInfo).port}/stream`;
      await page.route("**/demo/agent/stream", (route) => route.continue({ url: live }));
      await prompt(page).fill("Troisième question");
      await prompt(page).press("Enter");
      await opened;
      res!.write(sse([...OPENING(MODELS[0]), { type: "text-start", id: "t1" }]).replace("data: [DONE]\n\n", ""));
      await expectUncovered(answer(page).getByRole("button", { name: "Recherche multi-requêtes…" }));
      await wheelTo(page, first.getByText("Première question"), -400);
      for (let i = 1; i <= 12; i++) {
        res!.write(sse([{ type: "text-delta", id: "t1", delta: `\n\nSuite ${i} de la réponse en cours.` }]).replace("data: [DONE]\n\n", ""));
        await expect(answer(page).getByText(`Suite ${i} de la réponse en cours.`)).toBeAttached();
      }
      await expectUncovered(first.getByText("Première question"));
      res!.end(sse(CLOSING.slice(-2)));
      await expect(page.getByRole("button", { name: "Envoyer la question" })).toBeVisible();
      await expectUncovered(first.getByText("Première question"));

      // ...and comes back down to the end and the composer.
      await wheelTo(page, answer(page).getByText("Suite 12 de la réponse en cours."), 400);
      await wheelTo(page, prompt(page), 400);
      await expect(composer).toBeInViewport({ ratio: 1 });
    } finally {
      res?.destroy();
      await new Promise((resolve) => server.close(resolve));
    }
  });
}

// An answer citing many passages: its sources are one row that scrolls sideways.
const MANY = Array.from({ length: 33 }, (_, i) => ({ ...CITATIONS[i % 2], handle: i + 1, title: `${CITATIONS[i % 2].title} (${i + 1})` }));
const MANY_ANSWER = [LONG_ANSWER, MANY.map((c) => `Fait ${c.handle} [${c.handle}].`).join(" ")].join("\n\n");
for (const size of [{ width: 1280, height: 720 }, { width: 390, height: 844 }]) {
  test(`draws many sources as one row that scrolls sideways, and a vertical wheel over it scrolls the thread (${size.width} px)`, async ({ page }) => {
    await page.setViewportSize(size);
    await serve(page, SERVED, MANY_ANSWER);
    await page.route("**/demo/agent/stream", (route) => {
      const chunks = CLOSING.flatMap((chunk): object[] =>
        chunk.type === "text-delta"
          ? [{ ...chunk, delta: MANY_ANSWER }]
          : chunk.type === "data-citation"
            ? (chunk as { id: string }).id === "c1" ? MANY.map((data) => ({ type: "data-citation", id: `c${data.handle}`, data })) : []
            : [chunk],
      );
      return route.fulfill({ status: 200, headers: SSE_HEADERS, body: sse([...OPENING(MODELS[0]), ...chunks]) });
    });
    await page.goto("/?view=agent");
    await ask(page, "Que s’est-il passé avec la grêle ?");
    const row = answer(page).getByRole("region", { name: "Sources citées" }).getByRole("list");
    const cards = row.getByRole("listitem");
    await expect(cards).toHaveCount(33);
    const tops = await cards.evaluateAll((els) => els.map((el) => Math.round(el.getBoundingClientRect().top)));
    expect(new Set(tops).size).toBe(1);

    // Over the row once the answer is drawn in full, as a reader's trackpad does.
    await expect(answer(page).locator(".agent-markdown").getByRole("button", { name: /^Source 33 :/ })).toBeAttached();
    await wheelTo(page, row.getByRole("button", { name: /^Source 1 :/ }), 200);
    // Over its upper edge: the composer's dock overlaps the end of the thread.
    const box = (await row.boundingBox())!;
    await page.mouse.move(box.x + box.width / 2, box.y + 12);
    await page.mouse.wheel(400, 0);
    await expect.poll(() => row.evaluate((el) => el.scrollLeft)).toBeGreaterThan(0);
    // A vertical wheel over the row scrolls the conversation, not the row.
    await page.mouse.wheel(0, -300);
    await expect.poll(async () => (await row.boundingBox())!.y).toBeGreaterThan(box.y + 100);

    await row.evaluate((el) => (el.scrollLeft = 0));
    await wheelTo(page, row.getByRole("button", { name: /^Source 1 :/ }), 200);
    await row.getByRole("button", { name: /^Source 1 :/ }).click();
    await expect(page.getByRole("dialog", { name: "Source 1" }).locator("mark[data-citation]")).toHaveText(STORM_QUOTE);
  });
}

test("draws a citation pill as soon as its citation arrives, and a pending pill until then, never the raw marker", async ({ page }) => {
  let res: http.ServerResponse | undefined;
  const server = http.createServer((req, response) => {
    if (req.method === "OPTIONS") return response.writeHead(204, SSE_HEADERS).end();
    response.writeHead(200, SSE_HEADERS);
    res = response;
  });
  const opened = new Promise<void>((resolve) => server.on("request", (req) => req.method === "POST" && resolve()));
  server.listen(0, "127.0.0.1");
  await new Promise((resolve) => server.once("listening", resolve));
  const live = `http://127.0.0.1:${(server.address() as AddressInfo).port}/stream`;
  const write = (chunks: object[]) => res!.write(sse(chunks).replace("data: [DONE]\n\n", ""));
  try {
    await serve(page);
    await page.route("**/demo/agent/stream", (route) => route.continue({ url: live }));
    await page.goto("/?view=agent");
    await prompt(page).fill("Que s’est-il passé avec la grêle ?");
    await prompt(page).press("Enter");
    await opened;
    write([...OPENING(MODELS[0]), { type: "text-start", id: "t1" }, { type: "text-delta", id: "t1", delta: "Des grêlons ont frappé les vergers [1][2], et le match [1" }]);
    write([{ type: "data-citation", id: "c1", data: CITATIONS[0] }]);
    const markdown = answer(page).locator(".agent-markdown");
    await expect(markdown.getByRole("button", { name: /^Source 1 :/ })).toHaveCount(1);
    await expect(markdown).toContainText("et le match");
    await expect(markdown).not.toContainText(/\[\d/);
    await expect(page.getByRole("button", { name: "Arrêter la recherche" })).toBeVisible();
    res!.end(sse([{ type: "text-delta", id: "t1", delta: "] a été reporté [2]." }, { type: "text-end", id: "t1" }, { type: "data-citation", id: "c2", data: CITATIONS[1] }, ...CLOSING.slice(-2)]));
    await expect(markdown.getByRole("button", { name: /^Source \d :/ })).toHaveCount(4);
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
  await page.goto("/?view=explorer&corpora=wires&q=port&f=desk:economy&modality=text");
  await expect(page.locator("#explorer-search")).toHaveValue("port");
  await page.getByRole("button", { name: "Demander à l’agent" }).click();

  await expect(prompt(page)).toHaveValue("port");
  await expect(prompt(page)).toBeFocused();
  const scope = page.getByRole("group", { name: "Périmètre de la recherche" });
  const chooser = page.getByRole("button", { name: /^Corpus :/ });
  await expect(chooser).toHaveAccessibleName("Corpus : Dépêches d’agence");
  await expect(scope).toContainText("Desk : economy");
  await expect(scope).toContainText("Textes");
  await scope.getByRole("button", { name: "Retirer filtre Desk : economy" }).click();
  await expect(scope).not.toContainText("Desk : economy");
  await prompt(page).press("Enter");
  await expect.poll(() => asked.length).toBe(1);
  // The Explorer's text scope narrows the turn; it is never dropped.
  expect(asked[0]).toMatchObject({ corpora: ["wires"], modalities: ["text"] });
  expect(asked[0]).not.toHaveProperty("predicates");

  // Reset to every corpus and type; the way back to the saved search stays.
  await scope.getByRole("button", { name: "Réinitialiser le périmètre" }).click();
  await expect(scope.locator(".agent-chip")).toHaveCount(0);
  await expect(chooser).toHaveAccessibleName("Corpus : Tous les corpus");
  await expect(scope.getByRole("button", { name: "Réinitialiser le périmètre" })).toHaveCount(0);
  await prompt(page).fill("port");
  await prompt(page).press("Enter");
  await expect.poll(() => asked.length).toBe(2);
  expect(asked[1]).not.toHaveProperty("corpora");
  expect(asked[1]).not.toHaveProperty("modalities");
  await scope.getByRole("button", { name: "Revenir à l’Explorer" }).click();
  await expect(page.locator("#explorer-search")).toHaveValue("port");
});

test("searches every corpus until one is picked, resets to all, and retries a question over its own corpus", async ({ page }) => {
  await serve(page);
  await page.goto("/?view=agent");
  const chooser = page.getByRole("button", { name: /^Corpus :/ });
  const items = page.getByRole("menu", { name: "Corpus" }).getByRole("menuitemradio");
  // What the model is given as conversation: the texts of the messages sent.
  const sentTexts = (i: number) =>
    (asked[i].messages as Array<{ parts: Array<{ type: string; text?: string }> }>).map((m) =>
      m.parts.filter((p) => p.type === "text").map((p) => p.text).join(""),
    );
  await expect(chooser).toHaveAccessibleName("Corpus : Tous les corpus");
  await ask(page, "Question 1");
  expect(asked[0]).not.toHaveProperty("corpora");

  // A pick is one corpus, by keyboard, and replaces the previous one.
  await chooser.focus();
  await chooser.press("ArrowDown");
  await expect(items).toHaveText(["Tous les corpus", "Espace démo", "Dépêches d’agence"]);
  await expect(page.getByRole("menuitemradio", { checked: true })).toHaveText(["Tous les corpus"]);
  await page.keyboard.press("End");
  await page.keyboard.press("Enter");
  await expect(chooser).toBeFocused();
  await expect(chooser).toHaveAccessibleName("Corpus : Dépêches d’agence");
  await chooser.click();
  await page.getByRole("menuitemradio", { name: "Espace démo" }).click();
  await expect(chooser).toHaveAccessibleName("Corpus : Espace démo");
  // Reopened, the menu starts on the pick, so Enter keeps it rather than widening to every corpus.
  await chooser.press("ArrowDown");
  await expect(page.getByRole("menuitemradio", { name: "Espace démo" })).toBeFocused();
  await page.keyboard.press("Escape");

  // A question in another scope starts a new conversation: the earlier turn stays on
  // screen, but its answer, drawn from every corpus, is not sent as context.
  await ask(page, "Question 2");
  expect(asked[1]).toMatchObject({ corpora: ["demo"] });
  expect(sentTexts(1)).toEqual(["Question 2"]);
  await expect(turns(page)).toHaveCount(4);

  // Regenerating repeats the question over the corpus and conversation it was asked in,
  // and puts the chooser back on that corpus: nothing is widened behind the reader's back.
  await chooser.click();
  await page.getByRole("menuitemradio", { name: "Tous les corpus" }).click();
  await expect(chooser).toHaveAccessibleName("Corpus : Tous les corpus");
  await page.getByRole("button", { name: "Régénérer" }).click();
  await expect.poll(() => asked.length).toBe(3);
  expect(asked[2]).toMatchObject({ corpora: ["demo"], trigger: "regenerate-message" });
  expect(sentTexts(2)).toEqual(["Question 2"]);
  await expect(chooser).toHaveAccessibleName("Corpus : Espace démo");

  // A follow-up in the same scope carries the conversation on.
  await ask(page, "Question 3");
  expect(asked[3]).toMatchObject({ corpora: ["demo"] });
  expect(sentTexts(3)).toHaveLength(3);
  expect(sentTexts(3)[0]).toBe("Question 2");
  expect(sentTexts(3)[2]).toBe("Question 3");

  // Back to every corpus: a new conversation again, every turn still shown.
  await chooser.click();
  await page.getByRole("menuitemradio", { name: "Tous les corpus" }).click();
  await ask(page, "Question 4");
  expect(asked[4]).not.toHaveProperty("corpora");
  expect(sentTexts(4)).toEqual(["Question 4"]);
  await expect(turns(page)).toHaveCount(8);

  // The scope's reset goes back to every corpus too.
  await chooser.click();
  await page.getByRole("menuitemradio", { name: "Dépêches d’agence" }).click();
  await page.getByRole("button", { name: "Réinitialiser le périmètre" }).click();
  await expect(chooser).toHaveAccessibleName("Corpus : Tous les corpus");
});

test("says it cannot search an Explorer photo scope, and sends nothing until it is removed", async ({ page }) => {
  await serve(page);
  await page.goto("/?view=explorer&modality=image");
  await page.getByRole("button", { name: "Demander à l’agent" }).click();
  const scope = page.getByRole("group", { name: "Périmètre de la recherche" });
  await expect(scope).toContainText("Photos");
  await expect(page.getByRole("alert")).toContainText("L’agent ne lit pas les photos");
  await prompt(page).fill("Que montrent les photos du port ?");
  await expect(page.getByRole("button", { name: "Envoyer la question" })).toBeDisabled();
  await prompt(page).press("Enter");
  await scope.getByRole("button", { name: "Retirer type Photos" }).click();
  await expect(page.getByRole("alert")).toHaveCount(0);
  await prompt(page).press("Enter");
  await expect.poll(() => asked.length).toBe(1);
  // Removed by the reader, not widened by the page: the first Enter sent nothing.
  expect(asked[0]).not.toHaveProperty("modalities");
  expect(asked[0].messages).toHaveLength(1);
});

test("shows the harness's photos in one row under the answer, without the withheld-media box, and opens them in the image viewer", async ({ page }) => {
  await serve(page);
  const thumbnails: string[] = [];
  page.on("request", (r) => {
    if (r.resourceType() === "image" && /\/parts\//.test(r.url())) thumbnails.push(new URL(r.url()).pathname + new URL(r.url()).search);
  });
  const photo = { record_id: "rec_photo", version_id: "ver_photo", corpus_id: "wires", part_key: "image", media_type: "image/png", width: 1600, height: 1200, headline: "Harbor at dawn", caption: "Fishing boats moored beside the northern pier.", source: "Example Archive" };
  await page.route("**/demo/agent/stream", (route) => {
    const withheld = { type: "data-caveat", id: "media_withheld", data: { id: "media_withheld", kind: "media_withheld", message: "Des photos et leurs légendes n’ont pas été transmises au modèle.", count: 2 } };
    const closing = CLOSING.flatMap((chunk) =>
      chunk.type === "finish-step" ? [withheld, { type: "data-images", id: "images", data: { items: [photo] } }, chunk] : [chunk],
    );
    return route.fulfill({ status: 200, headers: SSE_HEADERS, body: sse([...OPENING(MODELS[0]), ...closing]) });
  });
  await page.goto("/?view=agent");
  await ask(page, "Que montrent les photos du port ?");
  const turn = answer(page);
  const row = turn.getByRole("region", { name: "Images" });
  await expect(row.getByRole("listitem")).toHaveCount(1);
  await expect(row.getByRole("img", { name: "Harbor at dawn" })).toBeVisible();
  // Read through the authenticated part route, never a storage URL.
  expect(thumbnails).toContain("/demo/explore/records/rec_photo/versions/ver_photo/parts/image/content?variant=thumbnail");
  await expect(turn.getByRole("note").filter({ hasText: "Images non transmises" })).toHaveCount(0);

  await row.getByRole("button").click();
  const viewer = page.locator("dialog.img-lightbox");
  await expect(viewer.getByRole("heading", { level: 2 })).toHaveText("Harbor at dawn");
  await expect(viewer.locator(".img-lightbox-caption")).toHaveText("Fishing boats moored beside the northern pier.");
  await expect(viewer.getByRole("button", { name: "Similaires" })).toHaveCount(0);
  await page.keyboard.press("Escape");
  await expect(viewer).toHaveCount(0);
});

for (const size of [{ width: 1280, height: 720 }, { width: 390, height: 844 }]) {
  test(`an abstention with photos is a quiet line, not a box, and each thumbnail fills its card (${size.width} px)`, async ({ page }) => {
    await page.setViewportSize(size);
    await serve(page);
    // A tall photo: at its natural width it would leave the card half empty.
    const photo = { record_id: "rec_photo", version_id: "ver_photo", corpus_id: "wires", part_key: "image", media_type: "image/png", width: 600, height: 1200, headline: "Harbor at dawn, seen from the northern pier at low tide", source: "Example Archive" };
    await page.route("**/demo/agent/stream", (route) =>
      route.fulfill({
        status: 200,
        headers: SSE_HEADERS,
        body: sse([
          ...OPENING(MODELS[0]),
          { type: "data-caveat", id: "abstention", data: { id: "abstention", kind: "abstention", message: "Aucune source vérifiée ne permet de répondre à cette question." } },
          { type: "text-start", id: "t1" },
          { type: "text-delta", id: "t1", delta: "Je n’ai trouvé aucune source qui permette de répondre à cette question." },
          { type: "text-end", id: "t1" },
          { type: "data-images", id: "images", data: { items: [photo] } },
          { type: "finish", finishReason: "stop" },
        ]),
      }),
    );
    await page.goto("/?view=agent");
    await prompt(page).fill("Montre-moi le port");
    await prompt(page).press("Enter");
    const turn = answer(page);
    await expect(turn.getByRole("region", { name: "Images" })).toBeVisible();
    await expect(turn.getByRole("note").filter({ hasText: "Pas de réponse sûre" })).toHaveCount(0);
    await expect(turn.getByRole("note").filter({ hasText: "Aucun texte vérifié ne répond directement — voici les photos correspondantes." })).toBeVisible();

    const card = turn.getByRole("region", { name: "Images" }).getByRole("button");
    const img = card.getByRole("img", { name: photo.headline });
    await expect(img).toBeVisible();
    const [cardBox, imgBox] = [(await card.boundingBox())!, (await img.boundingBox())!];
    // Fills the card's width (less its padding), in a 4:3 frame, the caption on one line below.
    expect(cardBox.width - imgBox.width).toBeLessThan(12);
    expect(Math.abs(imgBox.width / imgBox.height - 4 / 3)).toBeLessThan(0.02);
    expect(await card.locator(".agent-image-title").evaluate((el) => el.scrollWidth > el.clientWidth && getComputedStyle(el).whiteSpace === "nowrap")).toBe(true);
  });
}

// One verified view component per case (src/lib/viewCatalog.ts), as the harness sends it: json-render SpecStream patches, after the answer's text.
const PHOTO = { record_id: "rec_photo", version_id: "ver_photo", corpus_id: "wires", part_key: "image", media_type: "image/png", width: 1600, height: 1200, headline: "Harbor at dawn", caption: "Fishing boats moored beside the northern pier." };
/** A verified spec as the harness streams it: one `data-spec` JSON Patch per part, root first. */
const specParts = ({ type, ...props }: { type: string } & Record<string, unknown>) =>
  [
    { op: "add", path: "/root", value: "view" },
    { op: "add", path: "/elements/view", value: { type: "View", props: { title: "Vue" }, children: ["b1"] } },
    { op: "add", path: "/elements/b1", value: { type, props, children: [] } },
  ].map((patch) => ({ type: "data-spec", data: { type: "patch", patch } }));
const VIEW_CASES: Array<{ name: string; block: { type: string } & Record<string, unknown>; check: (view: Locator, page: Page) => Promise<void> }> = [
  {
    name: "a timeline, with its dates and pills",
    block: { type: "Timeline", title: "Les orages", events: [{ date: "2026-05-01", title: "La grêle frappe les vergers", text: "Des grêlons.", handles: [1] }, { date: "2026-05-02", title: "Le match est reporté", handles: [2] }] },
    check: async (view, page) => {
      await expect(view.locator(".agent-timeline-item")).toHaveCount(2);
      await expect(view.locator("time").first()).toHaveAttribute("datetime", "2026-05-01");
      await view.getByRole("button", { name: /^Source 2 :/ }).click();
      await expect(page.getByRole("dialog", { name: "Source 2" })).toBeVisible();
    },
  },
  {
    name: "a chart from counts, with a tooltip per bar and its data table",
    block: {
      type: "Chart",
      title: "Articles par mois",
      mark: "bar",
      facet: "published_at",
      vegaLite: {
        mark: { type: "bar" },
        data: { values: [{ value: "2026-04", count: 3 }, { value: "2026-05", count: 7 }] },
        encoding: { x: { field: "value", type: "ordinal", title: "Mois" }, y: { field: "count", type: "quantitative", title: "Documents" } },
      },
    },
    check: async (view) => {
      await expect(view.locator("rect[data-tip]")).toHaveCount(2);
      await expect(view.locator("rect[data-tip]").last()).toHaveAttribute("data-tip", "2026-05 : 7");
      await view.getByText("Voir les données").click();
      await expect(view.getByRole("row", { name: /2026-05/ })).toContainText("7");
    },
  },
  {
    name: "a comparison table, with pills in its cells",
    block: { type: "Table", title: "Deux événements", columns: ["Événement", "Conséquence"], rows: [{ cells: [{ text: "Grêle", handles: [] }, { text: "Vergers touchés", handles: [1] }] }, { cells: [{ text: "Orage", handles: [] }, { text: "Match reporté", handles: [2] }] }] },
    check: async (view) => {
      await expect(view.getByRole("columnheader")).toHaveText(["Événement", "Conséquence"]);
      await expect(view.getByRole("row", { name: /Orage/ }).getByRole("button", { name: /^Source 2 :/ })).toBeVisible();
    },
  },
  {
    name: "key figures, counted or cited",
    block: { type: "Stats", items: [{ label: "Articles en mai", value: "1234", facet: { field: "published_at", value: "2026-05" } }, { label: "Grêlons", value: "3 cm", handles: [1] }] },
    check: async (view) => {
      await expect(view.locator(".agent-stat-value")).toHaveText(["1 234", "3 cm"]);
      await expect(view.locator(".agent-stat").first()).toContainText("comptage du moteur");
      await expect(view.locator(".agent-stat").last().getByRole("button", { name: /^Source 1 :/ })).toBeVisible();
    },
  },
  {
    name: "a key quotation",
    block: { type: "Quote", text: STORM_QUOTE, handle: 1, attribution: "Dépêches exemple" },
    check: async (view) => {
      await expect(view.locator("blockquote")).toHaveText(`« ${STORM_QUOTE} »`);
      await expect(view.getByRole("button", { name: /^Source 1 :/ })).toBeVisible();
    },
  },
  {
    name: "a callout",
    block: { type: "Callout", tone: "warning", text: "Une seule source pour les dégâts.", handles: [1] },
    check: async (view) => {
      await expect(view.getByRole("note")).toHaveAttribute("data-tone", "warning");
      await expect(view.getByRole("note")).toContainText("Une seule source pour les dégâts.");
    },
  },
  {
    name: "a side-by-side comparison",
    block: { type: "Comparison", title: "Avant, après", items: [{ name: "Avant", points: [{ text: "Vergers intacts", handles: [1] }] }, { name: "Après", points: [{ text: "Match reporté", handles: [2] }] }] },
    check: async (view) => {
      await expect(view.getByRole("region", { name: "Avant", exact: true })).toContainText("Vergers intacts");
      await expect(view.getByRole("region", { name: "Après", exact: true }).getByRole("button", { name: /^Source 2 :/ })).toBeVisible();
    },
  },
  {
    name: "a photo gallery that opens the image viewer, in place of the Images row",
    block: { type: "Gallery", title: "Photos", images: [PHOTO] },
    check: async (view, page) => {
      await expect(page.getByRole("region", { name: "Images" })).toHaveCount(0);
      await view.getByRole("button").click();
      await expect(page.locator("dialog.img-lightbox").getByRole("heading", { level: 2 })).toHaveText("Harbor at dawn");
    },
  },
];
for (const { name, block, check } of VIEW_CASES) {
  test(`draws a verified view: ${name}`, async ({ page }) => {
    await serve(page);
    await page.route("**/demo/agent/stream", (route) => {
      const extra = [...specParts(block), { type: "data-images", id: "images", data: { items: [PHOTO] } }];
      const closing = CLOSING.flatMap((chunk) => (chunk.type === "text-end" ? [chunk, ...extra] : [chunk]));
      return route.fulfill({ status: 200, headers: SSE_HEADERS, body: sse([...OPENING(MODELS[0]), ...closing]) });
    });
    await page.goto("/?view=agent");
    await ask(page, "Que s’est-il passé dans la vallée ?");
    await check(answer(page).getByRole("region", { name: "Vue" }), page);
  });
}

test("names the corpora it may not read, and refuses in the server's words", async ({ page }) => {
  await serve(page);
  await page.route("**/demo/agent/stream", (route) =>
    route.fulfill({
      status: 200,
      headers: SSE_HEADERS,
      body: sse([
        { type: "start", messageId: `msg_${++replies}`, messageMetadata: { model: MODELS[0], mode: "fast" } },
        phase("search", "done"),
        // No fields: left out because the agent's key does not reach the corpus.
        { type: "data-caveat", id: "excluded_corpora", data: { id: "excluded_corpora", kind: "excluded_corpora", message: "Certains corpus n’ont pas été interrogés.", corpora: ["wires"] } },
        { type: "data-caveat", id: "abstention", data: { id: "abstention", kind: "abstention", message: "Aucune source vérifiée ne permet de répondre à cette question." } },
        { type: "text-start", id: "t1" },
        { type: "text-delta", id: "t1", delta: "Je n’ai trouvé aucune source qui permette de répondre à cette question." },
        { type: "text-end", id: "t1" },
        { type: "finish", finishReason: "stop" },
      ]),
    }),
  );
  await page.goto("/?view=agent");
  await prompt(page).fill("Qui a gagné le match ?");
  await prompt(page).press("Enter");
  const turn = answer(page);
  const access = turn.getByRole("note").filter({ hasText: "Corpus inaccessibles" });
  await expect(access).toContainText("Non interrogés, faute d’accès : Dépêches d’agence");
  await expect(turn.getByRole("note").filter({ hasText: "Pas de réponse sûre" })).toBeVisible();
  // The refusal is the caveat; its sentence is not drawn again as an answer.
  await expect(turn).not.toContainText("Je n’ai trouvé aucune source");
  await expect(turn.getByRole("region", { name: "Sources citées" })).toHaveCount(0);
});

test("says a cut-short search and dropped citations in the research summary, not as boxes", async ({ page }) => {
  await serve(page);
  const caveat = (kind: string, message: string, extra = {}) => ({ type: "data-caveat", id: kind, data: { id: kind, kind, message, ...extra } });
  await page.route("**/demo/agent/stream", (route) =>
    route.fulfill({
      status: 200,
      headers: SSE_HEADERS,
      body: sse([
        { type: "start", messageId: `msg_${++replies}`, messageMetadata: { model: MODELS[0], mode: "fast" } },
        phase("search", "done"),
        step("s1", { kind: "search", status: "done", query: "match", mode: "hybrid", corpora: ["demo"], filters: [], hits: 0 }),
        caveat("budget_exhausted", "La recherche a atteint son budget."),
        caveat("unverified_dropped", "Deux citations non vérifiées ont été retirées.", { count: 2 }),
        caveat("unsupported_removed", "Des affirmations sans citation vérifiée ont été retirées de la réponse.", { count: 3 }),
        caveat("abstention", "Aucune source vérifiée ne permet de répondre à cette question."),
        { type: "finish", finishReason: "stop" },
      ]),
    }),
  );
  await page.goto("/?view=agent");
  await prompt(page).fill("Qui a gagné le match ?");
  await prompt(page).press("Enter");
  const turn = answer(page);
  await expect(turn.locator(".agent-timeline-summary")).toContainText("· recherche écourtée · 2 citations non vérifiées retirées · 3 affirmations sans citation retirées");
  await expect(turn.getByTitle("La recherche a atteint son budget.")).toBeVisible();
  await expect(turn.locator(".agent-caveat")).toHaveCount(1);
  await expect(turn.getByRole("note").filter({ hasText: "Pas de réponse sûre" })).toBeVisible();
});

test("a provider's safety refusal is its own caveat, in the server's words, and not the interrupted-search error", async ({ page }) => {
  await serve(page);
  await page.route("**/demo/agent/stream", (route) =>
    route.fulfill({
      status: 200,
      headers: SSE_HEADERS,
      body: sse([
        { type: "start", messageId: `msg_${++replies}`, messageMetadata: { model: MODELS[0], mode: "fast" } },
        { type: "data-caveat", id: "provider_filtered", data: { id: "provider_filtered", kind: "provider_filtered", message: "Le filtre de sécurité du fournisseur a refusé la demande." } },
        { type: "text-start", id: "t1" },
        { type: "text-delta", id: "t1", delta: "Le fournisseur du modèle a refusé de traiter cette demande au titre de ses filtres de sécurité. Aucune réponse n’a été produite." },
        { type: "text-end", id: "t1" },
        { type: "finish", finishReason: "content-filter" },
      ]),
    }),
  );
  await page.goto("/?view=agent");
  await prompt(page).fill("Qui a gagné le match ?");
  await prompt(page).press("Enter");
  const turn = answer(page);
  await expect(turn.getByRole("note").filter({ hasText: "Demande refusée par le fournisseur" })).toContainText("Le filtre de sécurité du fournisseur");
  // Said once, as the caveat; and it is not the transient failure, so there is no alert.
  await expect(turn).not.toContainText("Aucune réponse n’a été produite");
  await expect(page.getByRole("alert")).toHaveCount(0);
});

// A recording with a transcript Part, as the engine stores it.
const RATE = 8000;
function wav(seconds: number) {
  const data = RATE * seconds * 2;
  const out = Buffer.alloc(44 + data);
  out.write("RIFF", 0, "latin1");
  out.writeUInt32LE(36 + data, 4);
  out.write("WAVEfmt ", 8, "latin1");
  out.writeUInt32LE(16, 16);
  out.writeUInt16LE(1, 20);
  out.writeUInt16LE(1, 22);
  out.writeUInt32LE(RATE, 24);
  out.writeUInt32LE(RATE * 2, 28);
  out.writeUInt16LE(2, 32);
  out.writeUInt16LE(16, 34);
  out.write("data", 36, "latin1");
  out.writeUInt32LE(data, 40);
  return out;
}
const TRANSCRIPT = "Intervenant 1 : Bienvenue à tous.\n\nIntervenant 2 : Le pont rouvre lundi, la date est confirmée.";
const SPOKEN = "Le pont rouvre lundi, la date est confirmée.";
async function recording(page: Page, timed: boolean) {
  const at = Array.from(TRANSCRIPT.slice(0, TRANSCRIPT.indexOf(SPOKEN))).length;
  const version = {
    record_id: "rec_talk",
    version_id: "ver_talk",
    accepted_at: new Date().toISOString(),
    manifest: {
      parts: [
        { key: "audio", role: "source", content: { kind: "blob", blob_id: "blob_talk", media_type: "audio/wav" } },
        { key: "title", role: "title", content: { kind: "text", text: "Journal du matin" } },
        { key: "transcript", role: "transcript", content: { kind: "text", text: TRANSCRIPT } },
      ],
    },
    extensions: {},
    availability: { state: "retrieval_ready", searchable: true, is_current: true },
  };
  await page.route("**/v0/records/rec_talk/versions/ver_talk", (route) => route.fulfill({ json: version }));
  await page.route("**/demo/explore/records/rec_talk", (route) =>
    route.fulfill({
      json: {
        record: { record_id: "rec_talk", source: { corpus_id: "demo", namespace: "radio", record_key: "key-rec_talk" }, withdrawn: false, current_version_id: "ver_talk" },
        version,
        versions: [{ version_id: "ver_talk", accepted_at: version.accepted_at }],
        corpus: { corpus_id: "demo", name: "Espace démo", demo: true, common: [], own: [] },
        blobs: [],
      },
    }),
  );
  await page.route("**/demo/explore/records/rec_talk/versions/ver_talk/parts/audio/content", (route) =>
    route.fulfill({ status: 200, body: wav(30), headers: { "Content-Type": "audio/wav", "Accept-Ranges": "bytes" } }),
  );
  const citation = {
    handle: 1, record_id: "rec_talk", version_id: "ver_talk", corpus_id: "demo", part_key: "transcript",
    start: at, end: at + Array.from(SPOKEN).length, quote: SPOKEN, title: "Journal du matin", source: "radio",
    modality: "audio", verified: true, ...(timed ? { start_ms: 12000, end_ms: 15500 } : {}),
  };
  await page.route("**/demo/agent/stream", (route) =>
    route.fulfill({
      status: 200,
      headers: SSE_HEADERS,
      body: sse([
        { type: "start", messageId: `msg_${++replies}`, messageMetadata: { model: MODELS[0], mode: "fast" } },
        { type: "text-start", id: "t1" },
        { type: "text-delta", id: "t1", delta: "Le pont rouvre lundi [1]." },
        { type: "text-end", id: "t1" },
        { type: "data-citation", id: "c1", data: citation },
        { type: "finish", finishReason: "stop" },
      ]),
    }),
  );
}

test("plays a timed audio citation from its start, and opens an untimed one in its transcript", async ({ page }) => {
  await serve(page);
  await recording(page, true);
  await page.goto("/?view=agent");
  await ask(page, "Quand le pont rouvre-t-il ?");
  const pill = answer(page).locator(".agent-markdown").getByRole("button", { name: /^Source 1 :/ });
  await expect(answer(page).getByRole("region", { name: "Sources citées" })).toContainText("Audio · 0:12");
  await pill.click();
  const player = page.getByRole("dialog", { name: /^Lecture audio/ });
  await expect(player.getByRole("slider", { name: "Position de lecture" })).toHaveAttribute("aria-valuenow", "12");
  await page.keyboard.press("Escape");
  await expect(player).toHaveCount(0);
  await expect(pill).toBeFocused();

  // Without a timing the server could check, no seek: the transcript opens at the passage.
  await recording(page, false);
  await ask(page, "Et la date ?");
  await answer(page).locator(".agent-markdown").getByRole("button", { name: /^Source 1 :/ }).click();
  const drawer = page.getByRole("dialog", { name: "Source 1" });
  await expect(drawer.getByRole("note")).toContainText("Minutage indisponible");
  await expect(drawer.locator("mark[data-citation]")).toHaveText(SPOKEN);
  await expect(page.getByRole("dialog", { name: /^Lecture audio/ })).toHaveCount(0);
});

// A citation of an older Version: the document's latest text has changed since.
const OLDER = {
  handle: 1, record_id: "rec_tram", version_id: "ver_tram_0", corpus_id: "demo", part_key: "body",
  start: 37, end: 73, quote: "menacent de cesser le travail demain",
  title: "Les conducteurs de tramway menacent de cesser le travail", modality: "text", verified: true,
};
async function citing(page: Page, citation: object) {
  await page.route("**/demo/agent/stream", (route) =>
    route.fulfill({
      status: 200,
      headers: SSE_HEADERS,
      body: sse([
        { type: "start", messageId: `msg_${++replies}`, messageMetadata: { model: MODELS[0], mode: "fast" } },
        { type: "text-start", id: "t1" },
        { type: "text-delta", id: "t1", delta: "Les conducteurs menaçaient d’arrêter le travail [1]." },
        { type: "text-end", id: "t1" },
        { type: "data-citation", id: "c1", data: citation },
        { type: "finish", finishReason: "stop" },
      ]),
    }),
  );
}

for (const size of [{ width: 1440, height: 900 }, { width: 390, height: 844 }])
  test(`opens the cited Version, not a newer one, in the drawer and in the Explorer (${size.width} px)`, async ({ page }) => {
    await page.setViewportSize(size);
    await serve(page);
    await citing(page, OLDER);
    await page.goto("/?view=agent");
    await ask(page, "Que disaient les conducteurs ?");
    await answer(page).locator(".agent-markdown").getByRole("button", { name: /^Source 1 :/ }).click();
    const drawer = page.getByRole("dialog", { name: "Source 1" });
    await expect(drawer.locator("mark[data-citation]")).toHaveText("menacent de cesser le travail demain");
    await expect(drawer.getByRole("note").filter({ hasText: "Vous lisez la version citée" })).toBeVisible();
    // The latest Version's text, "ont cessé le travail ce matin", is not what is shown.
    await expect(drawer).not.toContainText("ont cessé le travail ce matin");

    // The Explorer action stays reachable on a phone, and keeps the anchor.
    await drawer.getByRole("button", { name: "Ouvrir dans l’Explorer" }).click();
    await expect(page).toHaveURL(/view=explorer.*record=rec_tram/);
    const explored = page.getByRole("article");
    await expect(explored.locator("mark[data-citation]")).toHaveText("menacent de cesser le travail demain");
    await expect(explored).not.toContainText("ont cessé le travail ce matin");
  });

test("says when the cited Version or passage cannot be shown, and marks nothing else", async ({ page }) => {
  await serve(page);
  // The passage's code points no longer read as its quote.
  await citing(page, { ...OLDER, start: 0, end: 36 });
  await page.goto("/?view=agent");
  await ask(page, "Que disaient les conducteurs ?");
  await answer(page).locator(".agent-markdown").getByRole("button", { name: /^Source 1 :/ }).click();
  const drawer = page.getByRole("dialog", { name: "Source 1" });
  await expect(drawer.getByRole("alert")).toContainText("Le passage cité ne se retrouve pas dans cette version");
  await expect(drawer.locator("mark[data-citation]")).toHaveCount(0);
  await page.keyboard.press("Escape");

  // A cited Version the engine no longer serves.
  await page.route("**/v0/records/rec_tram/versions/ver_tram_gone", (route) => route.fulfill({ status: 404, json: { message: "Version introuvable." } }));
  await citing(page, { ...OLDER, version_id: "ver_tram_gone" });
  await ask(page, "Et avant ?");
  await answer(page).locator(".agent-markdown").getByRole("button", { name: /^Source 1 :/ }).click();
  await expect(drawer).toContainText("La version citée ne s’affiche pas.");
  await expect(drawer.locator("mark[data-citation]")).toHaveCount(0);
  await expect(drawer).not.toContainText("ont cessé le travail ce matin");
});

const FILLER = Array.from({ length: 30 }, (_, i) => `Paragraphe ${i + 1} : rappel du contexte, sans le passage cité.`).join("\n\n");
const LONG_BODY = `${FILLER}\n\nLes conducteurs du réseau de tramway menacent de cesser le travail demain. Les lignes restent ouvertes.`;
const LONG_START = Array.from(LONG_BODY.slice(0, LONG_BODY.indexOf("menacent"))).length;
const LONG_OLDER = {
  record_id: "rec_tram",
  version_id: "ver_tram_0",
  manifest: {
    parts: [
      { key: "title", role: "title", content: { kind: "text", text: "Les conducteurs de tramway menacent de cesser le travail" } },
      { key: "body", role: "body", content: { kind: "text", text: LONG_BODY } },
    ],
  },
  extensions: {},
  availability: { state: "retrieval_ready", searchable: true, is_current: false },
};

// Holds every request a pattern matches until released, then lets the fake engine answer.
async function hold(page: Page, pattern: string, json?: object) {
  let release!: () => void;
  const released = new Promise<void>((resolve) => (release = resolve));
  let seen!: () => void;
  const requested = new Promise<void>((resolve) => (seen = resolve));
  await page.route(pattern, async (route) => {
    seen();
    await released;
    await (json ? route.fulfill({ json }) : route.fallback());
  });
  return { requested, release };
}

for (const size of [{ width: 1440, height: 900 }, { width: 390, height: 844 }])
  for (const first of ["cited Version", "record detail"] as const)
    test(`keeps the cited oldest Version whichever answer comes first: ${first} (${size.width} px)`, async ({ page }) => {
      await page.setViewportSize(size);
      await serve(page);
      await citing(page, { ...OLDER, start: LONG_START, end: LONG_START + 36 });
      await page.goto("/?view=agent");
      await ask(page, "Que disaient les conducteurs ?");
      // A cold open: the document's detail (latest Version) and the cited Version, both in flight.
      const detail = await hold(page, "**/demo/explore/records/rec_tram");
      // The cited oldest Version is long: its passage is far below the fold, so only a
      // scroll after the page mounts brings it into view.
      const cited = await hold(page, "**/v0/records/rec_tram/versions/ver_tram_0", LONG_OLDER);
      await answer(page).locator(".agent-markdown").getByRole("button", { name: /^Source 1 :/ }).click();
      await Promise.all([detail.requested, cited.requested]);
      const [early, late] = first === "cited Version" ? [cited, detail] : [detail, cited];
      const earlyUrl = first === "cited Version" ? /versions\/ver_tram_0$/ : /explore\/records\/rec_tram$/;
      const answered = page.waitForResponse(earlyUrl);
      early.release();
      await answered;
      late.release();

      const drawer = page.getByRole("dialog", { name: "Source 1" });
      const mark = drawer.locator("mark[data-citation]");
      await expect(mark).toHaveText("menacent de cesser le travail demain");
      await expect(mark).toBeInViewport();
      await expect(drawer.getByRole("heading", { level: 2 })).toBeFocused();
      await expect(drawer).not.toContainText("Chargement du texte");
      await expect(drawer).not.toContainText("ont cessé le travail ce matin");
    });

test("marks a citation into the title Part, in the drawer and in the Explorer", async ({ page }) => {
  await serve(page);
  await citing(page, { ...OLDER, part_key: "title", start: 0, end: 26, quote: "Les conducteurs de tramway" });
  await page.goto("/?view=agent");
  await ask(page, "Que disaient les conducteurs ?");
  await answer(page).locator(".agent-markdown").getByRole("button", { name: /^Source 1 :/ }).click();
  const drawer = page.getByRole("dialog", { name: "Source 1" });
  const heading = drawer.getByRole("heading", { level: 2 });
  await expect(heading.locator("mark[data-citation]")).toHaveText("Les conducteurs de tramway");
  // The older Version's title, not the newer one's.
  await expect(heading).toHaveText("Les conducteurs de tramway menacent de cesser le travail");
  await expect(drawer.getByRole("alert")).toHaveCount(0);

  await drawer.getByRole("button", { name: "Ouvrir dans l’Explorer" }).click();
  const explored = page.getByRole("article").getByRole("heading", { level: 2 });
  await expect(explored.locator("mark[data-citation]")).toHaveText("Les conducteurs de tramway");
  await expect(page.getByRole("article").getByRole("alert")).toHaveCount(0);
});

// Two title Parts, the first whitespace only: the heading draws the second, and a citation into
// it is marked there. The engine accepts both (distinct keys, nonempty text).
const BLANK_FIRST = {
  ...LONG_OLDER,
  manifest: {
    parts: [
      { key: "title-blank", role: "title", content: { kind: "text", text: "  \n " } },
      { key: "title-main", role: "title", content: { kind: "text", text: "Les conducteurs de tramway menacent de cesser le travail" } },
      { key: "body", role: "body", content: { kind: "text", text: "Les conducteurs du réseau de tramway menacent de cesser le travail demain." } },
    ],
  },
};
for (const size of [{ width: 1440, height: 900 }, { width: 390, height: 844 }])
  test(`marks the displayed title Part when a whitespace-only title Part comes first (${size.width} px)`, async ({ page }) => {
    await page.setViewportSize(size);
    await serve(page);
    await page.route("**/v0/records/rec_tram/versions/ver_tram_0", (route) => route.fulfill({ json: BLANK_FIRST }));
    await citing(page, { ...OLDER, part_key: "title-main", start: 0, end: 26, quote: "Les conducteurs de tramway" });
    await page.goto("/?view=agent");
    await ask(page, "Que disaient les conducteurs ?");
    const pill = answer(page).locator(".agent-markdown").getByRole("button", { name: /^Source 1 :/ });
    await pill.click();
    for (const [where, scope] of [
      ["drawer", page.getByRole("dialog", { name: "Source 1" })],
      ["Explorer", page.getByRole("article")],
    ] as const) {
      const heading = scope.getByRole("heading", { level: 2 });
      await expect(heading, where).toHaveText("Les conducteurs de tramway menacent de cesser le travail");
      await expect(heading.locator("mark[data-citation]"), where).toHaveText("Les conducteurs de tramway");
      await expect(heading.locator("mark[data-citation]"), where).toBeInViewport();
      await expect(scope.getByRole("alert"), where).toHaveCount(0);
      if (where === "drawer") {
        await expect(heading).toBeFocused();
        await scope.getByRole("button", { name: "Ouvrir dans l’Explorer" }).click();
      }
    }
  });

test("keeps the corpus chooser, model and send readable at 390 px with long corpus names, and opens the docked menu above", async ({ page }) => {
  await serve(page);
  const long = [
    "Archives départementales de la presse quotidienne régionale 1945–2025",
    "Comptes rendus des séances du conseil communautaire et des commissions",
    "Enregistrements des émissions radiophoniques locales",
  ].map((name, i) => ({ corpus_id: `c${i}`, name, demo: i === 0, common: [], own: [] }));
  await page.route("**/demo/corpora*", (route) => route.fulfill({ json: { items: long } }));
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/?view=agent");
  const chooser = page.getByRole("button", { name: /^Corpus :/ });
  await chooser.click();
  await page.getByRole("menuitemradio", { name: long[1].name }).click();
  await ask(page, "Question");

  const dock = page.locator(".agent-dock");
  // The first Markdown render can move the whole dock between Playwright calls.
  // Read every rectangle being compared in a single browser task.
  const layout = async (...controls: Locator[]) => {
    const nodes = await Promise.all(controls.map((control) => control.elementHandle()));
    return page.evaluate((elements) => ({
      scrollWidth: document.documentElement.scrollWidth,
      boxes: elements.map((el) => {
        const { x, y, width, height } = el.getBoundingClientRect();
        if (!width || !height) throw new Error("Missing control layout");
        return { x, y, width, height };
      }),
    }), nodes);
  };
  const corpusButton = dock.getByRole("button", { name: /^Corpus :/ });
  const modelButton = dock.getByRole("button", { name: /^Modèle :/ });
  const { scrollWidth, boxes: [picked, model, send] } = await layout(
    corpusButton, modelButton, dock.getByRole("button", { name: "Envoyer la question" }),
  );
  // Nothing scrolls sideways, and every control is inside the screen.
  expect(scrollWidth).toBe(390);
  for (const b of [picked, model, send]) expect(b.x + b.width).toBeLessThanOrEqual(390);
  // The chooser has a row of its own; the model and send share the next one, the model's name shown.
  expect(picked.y + picked.height).toBeLessThanOrEqual(model.y);
  expect(Math.abs(send.y + send.height / 2 - (model.y + model.height / 2))).toBeLessThan(2);
  await expect(modelButton).toContainText("gpt-6.2-sol");
  expect(model.width).toBeGreaterThan(100);

  // Opened from the dock, the menu sits above the chooser, inside the screen, every name whole.
  await corpusButton.click();
  const menu = page.getByRole("menu", { name: "Corpus" });
  await expect(menu.getByRole("menuitemradio")).toHaveText(["Tous les corpus", ...long.map((c) => c.name)]);
  // Measured together once the menu's opening animation has ended: the page may move while it opens.
  await menu.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)));
  const { boxes: [open, anchor] } = await layout(menu, corpusButton);
  expect(open.y + open.height).toBeLessThanOrEqual(anchor.y);
  expect(open.y).toBeGreaterThanOrEqual(0);
  expect(open.x).toBeGreaterThanOrEqual(0);
  expect(open.x + open.width).toBeLessThanOrEqual(390);
});
