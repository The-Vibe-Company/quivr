import { expect, test, type Page } from "@playwright/test";
import { daysAgo, fakeEngine, type Engine } from "./fake-engine";

let engine: Engine;
test.beforeEach(async ({ page }) => {
  engine = await fakeEngine(page);
  engine.explorer.listed = ["rec_wport", "rec_wgrain"];
  engine.options.profiles = [{ name: "default", provider: { kind: "engine" } }];
  await page.setViewportSize({ width: 1440, height: 900 });
});
test.afterEach(async () => {
  await engine.close();
});

function gate() {
  let release!: () => void;
  const pending = new Promise<void>((resolve) => { release = resolve; });
  return { pending, release };
}

const pathname = (url: string) => new URL(url).pathname;
const listing = (page: Page) => page.waitForRequest((r) => pathname(r.url()) === "/demo/explore");

for (const view of ["feed", "explorer", "images"]) {
  test(`${view} waits for the session before requesting protected data`, async ({ page }) => {
    const session = gate();
    await page.route("**/demo/session", async (route) => {
      await session.pending;
      await route.fallback();
    });
    let sessionConfirmed = false;
    const premature: string[] = [];
    page.on("response", (response) => {
      if (pathname(response.url()) === "/demo/session" && response.ok()) sessionConfirmed = true;
    });
    page.on("request", (r) => {
      const path = pathname(r.url());
      if (!sessionConfirmed && path !== "/demo/session" && /^\/(demo|v0)\//.test(path)) {
        premature.push(path);
      }
    });
    const corpora = page.waitForRequest("**/demo/corpora");
    const profiles = page.waitForRequest("**/v0/search/profiles");
    try {
      await page.goto(`/?view=${view}`);
      await expect(page.getByRole("status")).toHaveText("Connexion à votre espace…");
    } finally {
      session.release();
    }
    await Promise.all([corpora, profiles]);
    expect(premature).toEqual([]);
  });
}

test("the feed stream opening uses the snapshot already in flight", async ({ page }) => {
  const snapshot = gate();
  let snapshots = 0;
  await page.route((url) => url.pathname === "/demo/feed", async (route) => {
    snapshots++;
    await snapshot.pending;
    await route.fallback();
  });
  try {
    await page.goto("/");
    await expect(page.locator(".bar-live")).toHaveAttribute("data-state", "live");
  } finally {
    snapshot.release();
  }
  await expect(page.locator(".feed-rows .row").first()).toBeVisible();
  expect(snapshots).toBe(1);
});

test("the first feed stream opening recovers a failed snapshot", async ({ page }) => {
  const stream = gate();
  let snapshots = 0;
  await page.route("**/demo/feed/stream", async (route) => {
    await stream.pending;
    await route.fallback();
  });
  await page.route((url) => url.pathname === "/demo/feed", (route) =>
    ++snapshots > 1
      ? route.fallback()
      : route.fulfill({ status: 503, json: { message: "Instantané indisponible." } }),
  );
  try {
    await page.goto("/");
    await expect(page.getByText("Instantané indisponible.")).toBeVisible();
  } finally {
    stream.release();
  }
  await expect(page.locator(".feed-rows .row").first()).toBeVisible();
  expect(snapshots).toBe(2);
});

test("typing stays local until commit and the wire reuses its date formatters", async ({ page }) => {
  await page.clock.install();
  await page.goto("/?view=explorer&corpora=wires&q=port");
  const rows = page.getByRole("listbox", { name: "Documents" }).getByRole("option");
  await expect(rows).toHaveCount(2);
  const field = page.getByRole("searchbox", { name: "Chercher dans les documents" });
  // Freeze the debounce while typing and count the date-format work in the
  // published-date labels. This also catches the implicit Intl calls on Date.
  await page.clock.pauseAt(new Date(Date.now() + 1000));
  await page.evaluate(() => {
    const calls = { locale: 0, allocations: 0 };
    Object.assign(window, { wireDateCalls: calls });
    const proto = Date.prototype;
    const date = proto.toLocaleDateString;
    const time = proto.toLocaleTimeString;
    proto.toLocaleDateString = function (...args: Parameters<typeof date>) { calls.locale++; return date.apply(this, args); };
    proto.toLocaleTimeString = function (...args: Parameters<typeof time>) { calls.locale++; return time.apply(this, args); };
    Intl.DateTimeFormat = new Proxy(Intl.DateTimeFormat, {
      construct(target, args, receiver) {
        calls.allocations++;
        return Reflect.construct(target, args, receiver);
      },
    });
  });
  await field.press("End");
  await field.pressSequentially("abcdefghij");
  await expect(field).toHaveValue("portabcdefghij");
  await expect(page).toHaveURL(/q=port$/);
  expect(await page.evaluate(() => Reflect.get(window, "wireDateCalls"))).toEqual({ locale: 0, allocations: 0 });

  const next = listing(page);
  await field.press("Enter");
  expect(new URL((await next).url()).searchParams.get("q")).toBe("portabcdefghij");
  await expect(page).toHaveURL(/q=portabcdefghij$/);
  await page.clock.resume();
  await rows.nth(1).click();
  await expect(rows.nth(1)).toHaveAttribute("aria-selected", "true");
  expect(await page.evaluate(() => Reflect.get(window, "wireDateCalls"))).toEqual({ locale: 0, allocations: 0 });
});

test("hover shares the pending preview, reads older diffs on demand, and Back keeps the wire", async ({ page }) => {
  const target = engine.ws.wires.find((article) => article.record_id === "rec_wgrain")!;
  engine.explorer.listed = ["rec_wport", target.record_id];
  const recordPath = `/demo/explore/records/${target.record_id}`;
  const versionPath = `/v0/records/${target.record_id}/versions/`;
  const now = new Date().toISOString();
  const version = (id: string, title: string) => ({
    version_id: id,
    accepted_at: now,
    manifest: {
      parts: [{ key: "title", role: "title", content: { kind: "text", text: title } }],
    },
  });
  const details = gate();
  await page.route(`**${recordPath}`, async (route) => {
    await details.pending;
    await route.fulfill({ json: {
      record: { record_id: target.record_id, source: { corpus_id: "wires", namespace: target.namespace, record_key: "grain" } },
      version: version(target.version_id, target.title),
      versions: [target.version_id, "v2", "v1"].map((version_id) => ({ version_id, accepted_at: now })),
      corpus: engine.ws.corpora.find((c) => c.corpus_id === "wires"),
      blobs: [],
    } });
  });
  await page.route(`**${versionPath}*`, async (route) => {
    const id = pathname(route.request().url()).split("/").at(-1)!;
    await route.fulfill({ json: version(id, `Article ${id}`) });
  });
  const lookedUp: string[] = [];
  page.on("request", (r) => lookedUp.push(pathname(r.url())));
  await page.goto("/?view=explorer&corpora=wires&q=grain");
  const row = page.getByRole("option", { name: new RegExp(target.title) });
  const preview = page.getByRole("complementary", { name: "Aperçu" });
  await expect(row).toBeVisible();
  const original = await row.elementHandle();
  const warm = page.waitForRequest((r) => pathname(r.url()) === recordPath);
  try {
    await row.hover();
    await warm;
    await row.click();
    await expect(preview.getByRole("heading", { level: 2 })).toHaveText(target.title);
    await expect(preview.getByText(target.body)).toBeVisible();
    await expect(preview.locator(".preview")).toHaveAttribute("aria-busy", "true");
  } finally {
    details.release();
  }
  await expect(preview.getByText("titre corrigé")).toBeVisible();
  expect(lookedUp.filter((path) => path.startsWith(versionPath))).toEqual([`${versionPath}v2`]);

  await preview.getByRole("button", { name: "Voir les changements" }).click();
  await expect(preview.getByText("titre corrigé")).toHaveCount(2);
  expect(lookedUp.filter((path) => path.startsWith(versionPath))).toEqual([`${versionPath}v2`, `${versionPath}v1`]);

  await preview.getByRole("button", { name: "Ouvrir" }).click();
  await expect(page.locator("#record-title")).toHaveText(target.title);
  await page.getByRole("button", { name: "Tous les documents" }).click();
  await expect(row).toHaveAttribute("aria-selected", "true");
  expect(await row.evaluate((node, first) => node === first, original)).toBe(true);
  expect(lookedUp.filter((path) => path === recordPath || path === "/demo/explore"))
    .toEqual(["/demo/explore", "/demo/explore", recordPath]);
});

test("an open record refreshes when the delayed wire lists a newer version", async ({ page }) => {
  const target = engine.ws.wires.find((article) => article.record_id === "rec_wport")!;
  const wire = gate();
  await page.route((url) => url.pathname === "/demo/explore", async (route) => {
    await wire.pending;
    await route.fallback();
  });
  const title = page.locator("#record-title");
  try {
    await page.goto(`/?view=explorer&corpora=wires&selected=${target.record_id}`);
    const preview = page.getByRole("complementary", { name: "Aperçu" });
    await preview.getByRole("button", { name: "Ouvrir" }).click();
    await expect(title).toHaveText(target.title);
    target.title = "Le port rouvre après inspection";
    target.version_id = "ver_port_corrected";
  } finally {
    wire.release();
  }
  await expect(title).toHaveText("Le port rouvre après inspection");
});

test("Explorer paints with stale counts while the refreshed corpus count is pending", async ({ page }) => {
  const stats = gate();
  await page.route((url) => url.pathname === "/demo/corpora", async (route) => {
    const waiting = new URL(route.request().url()).searchParams.get("counts") === "wait";
    if (waiting) await stats.pending;
    await route.fulfill({ json: {
      items: [
        { corpus_id: "demo", name: "Espace démo", demo: true, common: [], own: [], documents: 1 },
        { corpus_id: "wires", name: "Archive", demo: false, common: [], own: [], documents: waiting ? 15 : 12 },
      ],
      ...(!waiting ? { counts_refreshing: true } : {}),
    } });
  });
  const refreshed = page.waitForResponse("**/demo/corpora?counts=wait");
  try {
    await page.goto("/?view=explorer");
    await expect(page.getByText("Port reopens after three-day closure").first()).toBeVisible();
    await expect(page.getByRole("group", { name: "Corpus" }).getByRole("button", { name: /Archive.*12/ })).toBeVisible();
  } finally {
    stats.release();
  }
  expect((await refreshed).ok()).toBe(true);
  await expect(page.getByRole("group", { name: "Corpus" }).getByRole("button", { name: /Archive.*15/ })).toBeVisible();
});

// OpenBoard #33350: the filters column reads its values once per corpus set.
// A value ticked, another mode or a date span picked asks the facets route
// only for the timeline the user opened, never for the column, never exactly.
test("an Explorer session reads the filters column once, whatever is filtered", async ({ page }) => {
  const day = (n: number) => daysAgo(n, 12).slice(0, 10);
  const facet = (field: string, values: [string, number][], interval?: "day") => ({
    field,
    type: interval ? ("datetime" as const) : ("string" as const),
    ...(interval ? { interval } : {}),
    values: values.map(([value, count]) => ({ value, count })),
  });
  Object.assign(engine.explorer, {
    listed: ["rec_wport", "rec_wgrain"],
    facets: {
      total: 2,
      approximate: true,
      fields: [
        facet("metadata.language", [["en", 1], ["fr", 1]]),
        facet("metadata.published_at", [[day(2), 1], [day(1), 1]], "day"),
        facet("desk", [["economy", 1], ["politics", 1]]),
      ],
    },
  });
  const asked: { field: string; accuracy: string | null }[] = [];
  page.on("request", (r) => {
    const url = new URL(r.url());
    if (url.pathname !== "/demo/explore/facets") return;
    for (const field of (url.searchParams.get("fields") || url.searchParams.get("field") || "").split(","))
      asked.push({ field, accuracy: url.searchParams.get("accuracy") });
  });
  const column = page.getByRole("complementary", { name: "Filtres" });
  const language = column.getByRole("region", { name: "Langue" });
  await page.goto("/?view=explorer&corpora=wires");
  await expect(language.getByRole("button", { name: "anglais" })).toBeVisible();
  await expect(column.getByRole("region", { name: "Desk" }).getByRole("button", { name: "politics" })).toBeVisible();
  const loaded = asked.length;
  expect(asked.map((a) => a.field).sort()).toEqual(["desk", "metadata.country", "metadata.language", "metadata.subjects"]);

  const listed = () => page.waitForRequest((r) => new URL(r.url()).pathname === "/demo/explore");
  let next = listed();
  await language.getByRole("button", { name: "anglais" }).click();
  await next;
  await expect(language.getByRole("button", { name: "anglais" })).toHaveAttribute("aria-pressed", "true");
  const modality = page.getByRole("group", { name: "Type de contenu" });
  next = listed();
  await modality.getByRole("button", { name: "Textes" }).click();
  await next;
  next = listed();
  await modality.getByRole("button", { name: "Tout" }).click();
  await next;
  await expect(language.getByRole("button", { name: "anglais" })).toHaveAttribute("aria-pressed", "true");

  // A date span: the timeline opened is read, the column is not.
  await page.getByRole("button", { name: "Chronologie" }).click();
  const bars = page.getByRole("region", { name: "Chronologie" }).getByRole("group", { name: "Documents par jour" }).getByRole("button");
  await expect(bars).toHaveCount(2);
  next = listed();
  await bars.nth(0).click();
  await next;
  await expect(bars.nth(0)).toHaveAttribute("aria-pressed", "true");
  expect(asked.slice(loaded).filter((a) => a.field !== "metadata.published_at")).toEqual([]);
  expect(asked.filter((a) => a.accuracy !== "fast")).toEqual([]);
  await expect(column).not.toContainText(/\d|estimation|Nombres comptés/);
});
