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

test("All refreshes the active list and preview only when the readable corpora change", async ({ page }) => {
  const counts = gate();
  const kept = engine.ws.articles[0];
  engine.explorer.listed = ["rec_wport", kept.record_id];
  let reads = 0;
  page.on("request", (request) => {
    if (pathname(request.url()) === "/demo/explore") reads++;
  });
  await page.route("**/demo/corpora**", async (route) => {
    if (!new URL(route.request().url()).searchParams.has("counts"))
      return route.fulfill({ json: { items: engine.ws.corpora, counts_refreshing: true } });
    await counts.pending;
    return route.fulfill({ json: { items: engine.ws.corpora.filter((c) => c.demo) } });
  });
  const preview = page.getByRole("complementary", { name: "Aperçu" }).getByRole("heading", { level: 2 });
  try {
    await page.goto("/?view=explorer&modality=text&q=port");
    await expect(preview).toHaveText("Port reopens after three-day closure");
    await expect(page.getByRole("button", { name: /Dépêches d’agence/ })).toBeVisible();
    expect(reads).toBe(1);
    engine.explorer.listed = [kept.record_id];
  } finally {
    counts.release();
  }
  await expect(page.getByRole("listbox", { name: "Documents" }).getByRole("option")).toHaveCount(1);
  await expect(preview).toHaveText(kept.title);
  expect(reads).toBe(2);
});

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
  // Tout was read with this filter already: it comes back from the cache.
  await modality.getByRole("button", { name: "Tout" }).click();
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

test("a held filter batch leaves room for the corpus's own field and the timeline", async ({ page }) => {
  // The three common fields share one request; the engine holds it.
  const batch = gate();
  engine.explorer.hold = new Map([["metadata.language:fast", batch.pending]]);
  const facetPath = (r: { url: () => string }) => pathname(r.url()) === "/demo/explore/facets";
  const sent: string[][] = [];
  let open = 0;
  let most = 0;
  page.on("request", (r) => {
    if (!facetPath(r)) return;
    const params = new URL(r.url()).searchParams;
    sent.push((params.get("fields") || params.get("field") || "").split(","));
    most = Math.max(most, ++open);
  });
  const settled = (r: { url: () => string }) => facetPath(r) && open--;
  page.on("requestfinished", settled);
  page.on("requestfailed", settled);
  const answered = page.waitForResponse((r) => facetPath(r.request()) && new URL(r.url()).searchParams.has("fields"));
  try {
    const own = page.waitForRequest((r) => facetPath(r) && new URL(r.url()).searchParams.get("field") === "desk");
    await page.goto("/?view=explorer&corpora=wires");
    // One request in flight, not three fields: the corpus's own field is read beside the batch.
    await own;
    const timeline = page.waitForRequest((r) => facetPath(r) && new URL(r.url()).searchParams.get("field") === "metadata.published_at");
    await page.getByRole("button", { name: "Chronologie" }).click();
    await timeline;
    expect(sent).toEqual([
      ["metadata.language", "metadata.subjects", "metadata.country"],
      ["desk"],
      ["metadata.published_at"],
    ]);
  } finally {
    batch.release();
  }
  await answered;
  // The view never runs more than its three requests at once.
  expect(most).toBeLessThanOrEqual(3);
});

test("a cold Explorer on Tous lists and counts while the corpora are still read", async ({ page }) => {
  const corpora = gate();
  await page.route("**/demo/corpora", async (route) => {
    await corpora.pending;
    await route.fallback();
  });
  try {
    const list = listing(page);
    const counts = page.waitForRequest((r) => pathname(r.url()) === "/demo/explore/facets");
    await page.goto("/?view=explorer");
    // Neither waits for the corpora: "Tous" names every corpus the facade reads.
    expect(new URL((await list).url()).searchParams.get("corpora")).toBe("*");
    expect(new URL((await counts).url()).searchParams.get("corpora")).toBe("*");
  } finally {
    corpora.release();
  }
  // The corpora arriving ask for neither again.
  const asked: string[] = [];
  page.on("request", (r) => {
    if (["/demo/explore", "/demo/explore/facets"].includes(pathname(r.url()))) asked.push(pathname(r.url()));
  });
  const group = page.getByRole("group", { name: "Corpus", exact: true });
  await expect(group.getByRole("button", { name: /^Dépêches d’agence/ })).toBeVisible();
  await expect(group.getByRole("button", { name: /^Tous/ })).toHaveAttribute("aria-pressed", "true");
  await expect(page.getByRole("listbox", { name: "Documents" }).getByRole("option")).toHaveCount(2);
  expect(asked).toEqual([]);
});

test("the feed's 30 s clock redraws only the rows whose age it changes", async ({ page }) => {
  // A stand-in DevTools hook: counts, per commit, the rows that rendered.
  await page.addInitScript(() => {
    const w = window as unknown as { __rowRenders: number; __counting: boolean; __REACT_DEVTOOLS_GLOBAL_HOOK__: unknown };
    type Fiber = {
      flags: number;
      type?: unknown;
      stateNode?: unknown;
      return: Fiber | null;
      child: Fiber | null;
      sibling: Fiber | null;
    };
    let previous = new Set<object>();
    w.__rowRenders = 0;
    w.__REACT_DEVTOOLS_GLOBAL_HOOK__ = {
      supportsFiber: true,
      renderers: new Map(),
      inject: () => 1,
      checkDCE: () => {},
      onScheduleFiberRoot: () => {},
      onCommitFiberUnmount: () => {},
      onPostCommitFiberRoot: () => {},
      onCommitFiberRoot: (_id: number, root: { current: Fiber }) => {
        const seen = new Set<object>();
        const stack: Fiber[] = [root.current];
        while (stack.length) {
          const fiber = stack.pop()!;
          seen.add(fiber);
          // A row is the component whose output is the feed's <li class="row">:
          // found by what it renders, as the production bundle renames components.
          // PerformedWork (1) on a fiber cloned this commit: the row ran.
          const row = fiber.return;
          if (
            w.__counting && fiber.type === "li" && fiber.stateNode instanceof HTMLElement &&
            fiber.stateNode.classList.contains("row") && row && typeof row.type === "function" &&
            row.flags & 1 && !previous.has(row)
          )
            w.__rowRenders++;
          if (fiber.child) stack.push(fiber.child);
          if (fiber.sibling) stack.push(fiber.sibling);
        }
        previous = seen;
      },
    };
  });
  // Pin the clock to midday UTC and move the fixtures with it: a +60 s tick
  // used to cross midnight near 23:59:40Z, flipping every older row's day
  // label at once so `changed === before.length` and the nightly run flaked.
  const noon = Date.UTC(2026, 5, 15, 12, 0, 0);
  const shift = noon - Date.now();
  const moved = (value?: string) =>
    value === undefined ? value : new Date(Date.parse(value) + shift).toISOString();
  for (const article of [
    ...engine.ws.articles,
    ...engine.ws.incoming,
    ...engine.ws.archive,
    ...engine.ws.wires,
    ...engine.ws.wireIncoming,
    ...engine.ws.photos,
  ]) {
    article.received_at = moved(article.received_at);
    article.published_at = moved(article.published_at);
    article.updated_at = moved(article.updated_at);
  }
  await page.clock.install({ time: noon });
  await page.goto("/");
  const times = page.locator(".feed-rows .row .row-when");
  await expect(times.first()).toBeVisible();
  const before = await times.allTextContents();
  await page.evaluate(() => Object.assign(window, { __counting: true }));
  // Two ticks: a row under an hour old reads one more minute, once; older rows keep their time.
  await page.clock.runFor(60_000);
  await expect.poll(() => times.first().textContent()).not.toBe(before[0]);
  const after = await times.allTextContents();
  const changed = after.filter((text, i) => text !== before[i]).length;
  const renders = await page.evaluate(() => (window as unknown as { __rowRenders: number }).__rowRenders);
  expect(changed).toBeGreaterThan(0);
  expect(changed).toBeLessThan(before.length);
  expect(renders).toBe(changed);
});
