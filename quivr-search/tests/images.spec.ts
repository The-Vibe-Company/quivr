import { expect, test, type Page } from "@playwright/test";
import { fakeEngine, type Engine } from "./fake-engine";

// The Explorer's Images mode (the former Images tab): a gallery of the
// documents with an image, searched by words through the Explorer's facade
// (?modality=image) and by an image through POST /demo/images/search. What
// the facade answers is set per step; how it searches is tested in
// explore.test.mjs and images.test.mjs. These specs check what the page asks
// and shows.

// Minimal valid 1x1 PNG bytes for client-side image query upload tests.
const TINY_PNG = Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a8b0AAAAASUVORK5CYII=",
  "base64",
);
const PHOTOS = ["rec_photo", "rec_photo_court", "rec_photo_tram"];

let engine: Engine;

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    (window as unknown as { __csp: string[] }).__csp = [];
    document.addEventListener("securitypolicyviolation", (event) => {
      (window as unknown as { __csp: string[] }).__csp.push(`${event.violatedDirective} ${event.blockedURI}`);
    });
  });
  engine = await fakeEngine(page);
  engine.explorer.listed = PHOTOS;
  await page.setViewportSize({ width: 1440, height: 900 });
});

test.afterEach(async () => {
  await engine.close();
});

const cards = (page: Page) => page.getByRole("region", { name: "Images trouvées" }).locator(".photo-card");
const titles = (page: Page) => cards(page).locator(".photo-title");
const modality = (page: Page) => page.getByRole("group", { name: "Type de contenu" });
const visualPill = (page: Page) => page.getByRole("search").getByRole("status");
const timing = (page: Page) => page.getByRole("group", { name: "Filtres actifs" }).locator(".explorer-timing");
const csp = (page: Page) => page.evaluate(() => (window as unknown as { __csp: string[] }).__csp);
// The address of the next Explorer list, its next pages left out. Start it before the action.
const listed = (page: Page) =>
  page
    .waitForRequest(
      (r) => new URL(r.url()).pathname === "/demo/explore" && !new URL(r.url()).searchParams.has("cursor"),
      { timeout: 10_000 },
    )
    .then((r) => new URL(r.url()).searchParams);
// The facets the page asks for, as "field:accuracy", in order.
const askedFacets = (page: Page) => {
  const asked: string[] = [];
  page.on("request", (r) => {
    const url = new URL(r.url());
    if (url.pathname === "/demo/explore/facets") asked.push(`${url.searchParams.get("field")}:${url.searchParams.get("accuracy")}`);
  });
  return asked;
};

test("l’ancienne adresse des Images ouvre l’Explorer en mode Images, avec sa recherche et ses corpus", async ({ page }) => {
  const asked = askedFacets(page);
  const next = listed(page);
  await page.goto("/?view=images&q=harbor&corpora=wires");
  const params = await next;
  // The mode goes to the facade as is: no source_type predicate is added.
  expect([params.get("modality"), params.get("q"), params.get("corpora"), params.has("metadata")]).toEqual([
    "image",
    "harbor",
    "wires",
    false,
  ]);
  await expect(page).toHaveURL(/^[^#]*\/\?view=explorer&corpora=wires&q=harbor&modality=image$/);
  const nav = page.getByRole("navigation", { name: "Sections" });
  await expect(nav.getByRole("link", { name: "Images" })).toHaveCount(0);
  await expect(nav.getByRole("link", { name: "Explorer" })).toHaveAttribute("aria-current", "page");
  await expect(modality(page).getByRole("button", { name: "Images" })).toHaveAttribute("aria-pressed", "true");
  await expect(page.getByRole("searchbox", { name: "Chercher dans les documents" })).toHaveValue("harbor");
  await expect(cards(page)).toHaveCount(3);
  // One gallery landmark; its photos are a list inside it, not a second region.
  await expect(page.getByRole("region", { name: "Images trouvées" })).toHaveCount(1);
  await expect(page.getByRole("list", { name: "Images trouvées" }).getByRole("listitem")).toHaveCount(3);
  // The gallery counts no text field, and the timeline stays folded.
  await expect(page.getByRole("complementary", { name: "Filtres" })).toHaveCount(0);
  expect(asked).toEqual([]);

  // Tout restores the text workspace and its facets.
  engine.explorer.listed = [...PHOTOS, "rec_wport"];
  await modality(page).getByRole("button", { name: "Tout" }).click();
  await expect(page.getByRole("listbox", { name: "Documents" }).getByRole("option")).toContainText(["Port reopens"]);
  await expect(page).not.toHaveURL(/modality=/);
  await expect.poll(() => asked.length).toBeGreaterThan(0);
  expect(asked.filter((a) => a.startsWith("metadata.published_at"))).toEqual([]);
});

test("sur Tous, la galerie dit sans alerte quels corpus n’ont pas d’images", async ({ page }) => {
  engine.explorer.excluded = [{ corpus_id: "demo", fields: [], reason: "modality_filter_unavailable" }];
  const next = listed(page);
  await page.goto("/?view=explorer&modality=image");
  expect((await next).get("corpora")).toBe("*");
  await expect(cards(page)).toHaveCount(3);
  await expect(page.getByRole("note")).toHaveText("Sans image ici : « Espace démo ».");
  await expect(page.getByRole("alert")).toHaveCount(0);
  await expect(page.locator(".notice")).toHaveCount(0);

  // Visual search exclusions from images.mjs carry fields: ["modality"] and stay quiet too.
  engine.explorer.excluded = [{ corpus_id: "demo", fields: ["modality"] }];
  const harbor = cards(page).filter({ hasText: "Harbor at dawn" });
  await harbor.hover();
  await harbor.getByRole("button", { name: "Trouver des images similaires à Harbor at dawn" }).click();
  await expect(visualPill(page)).toContainText("Images similaires à Harbor at dawn");
  await expect(page.getByRole("note")).toHaveText("Sans image ici : « Espace démo ».");
  await expect(page.getByRole("alert")).toHaveCount(0);

  // Operational exclusions (filter_too_broad, unavailable) keep their explicit reason instead of "Sans image ici".
  engine.explorer.excluded = [{ corpus_id: "demo", fields: [], reason: "filter_too_broad" }];
  await page.getByRole("button", { name: "Effacer la recherche par image" }).click();
  await expect(page.getByRole("note")).toHaveText(
    "Le corpus « Espace démo » est exclu : ce filtre y couvre trop de documents, précisez-le.",
  );
  engine.explorer.excluded = [{ corpus_id: "demo", fields: [], reason: "unavailable" }];
  await page.goto("/?view=explorer&modality=image");
  await expect(page.getByRole("note")).toHaveText(
    "Le corpus « Espace démo » est exclu : il ne répond pas pour l’instant.",
  );
  expect(await csp(page)).toEqual([]);
});

test("la galerie conserve une page sans image et reprend au même curseur après un échec", async ({ page }) => {
  const browse = (cursor?: string) => page.waitForResponse((response) => {
    const url = new URL(response.url());
    return url.pathname === "/demo/explore" &&
      (url.searchParams.get("modality") || undefined) === (cursor ? "image" : undefined) &&
      (url.searchParams.get("cursor") || undefined) === cursor;
  });
  const initial = browse();
  await page.goto("/?view=explorer");
  const original = await (await initial).json();
  const [photo] = original.items;
  const caption = { ...photo, record_id: "rec_caption", media: undefined };
  const cursors: string[] = [];
  await page.route("**/demo/explore?**", (route) => {
    const params = new URL(route.request().url()).searchParams;
    if (params.get("modality") !== "image") return route.fallback();
    const cursor = params.get("cursor");
    if (cursor) {
      cursors.push(cursor);
      if (cursors.length === 1) return route.fulfill({ status: 503, json: { message: "Indisponible." } });
    }
    return route.fulfill({
      json: cursor === "with-image"
        ? { items: [photo] }
        : { items: [caption], next_cursor: cursor ? "with-image" : "another-caption" },
    });
  });
  const continued = browse("another-caption");
  await modality(page).getByRole("button", { name: "Images" }).click();
  await continued;
  const emptyPage = page.getByRole("heading", { name: "Aucune image sur cette page." });
  await expect(emptyPage).toBeVisible();
  await expect(page.getByRole("alert")).toHaveText("La suite ne s’affiche pas.");
  await page.getByRole("button", { name: "Réessayer" }).click();
  await page.getByRole("button", { name: "Afficher plus d’images" }).click();
  await expect(cards(page).getByRole("button", { name: `Ouvrir l’image : ${photo.title}` })).toBeVisible();
  await expect(emptyPage).toHaveCount(0);
  expect(cursors).toEqual(["another-caption", "another-caption", "with-image"]);
});

test("the Lightbox reuses hover details, paints the thumbnail first and preloads a neighbor", async ({ page }) => {
  await page.goto("/?view=explorer&modality=image");
  await expect(cards(page)).toHaveCount(3);
  const harbor = cards(page).filter({ hasText: "Harbor at dawn" });
  const details = "**/demo/explore/records/rec_photo";
  const previewPath = "/demo/explore/records/rec_photo/versions/ver_photo/parts/image/content";
  let detailReads = 0;
  await page.route(details, (route) => {
    detailReads++;
    return route.fallback();
  });
  let releasePreview!: () => void;
  const delayedPreview = new Promise<void>((resolve) => { releasePreview = resolve; });
  await page.route((url) => url.pathname === previewPath && url.searchParams.get("variant") === "preview", async (route) => {
    await delayedPreview;
    await route.fallback();
  });
  const warmed = page.waitForResponse(details);
  const adjacent = page.waitForRequest((request) => {
    const url = new URL(request.url());
    return url.pathname !== previewPath && url.pathname.endsWith("/content") && url.searchParams.get("variant") === "preview";
  });
  const opener = harbor.getByRole("button", { name: "Ouvrir l’image : Harbor at dawn" });
  const viewer = page.getByRole("dialog", { name: "Harbor at dawn" });
  try {
    await opener.hover();
    await warmed;
    await opener.click();
    await expect(viewer.getByRole("heading", { level: 2 })).toHaveText("Harbor at dawn");
    await expect(viewer.locator(".img-lightbox-caption")).toHaveText("Fishing boats moored beside the northern pier.");
    await expect(viewer.getByRole("img", { name: "Harbor at dawn" })).toHaveAttribute("src", /variant=thumbnail$/);
    await adjacent;
    expect(detailReads).toBe(1);
  } finally {
    releasePreview();
  }
  await expect(viewer.getByRole("img", { name: "Harbor at dawn" })).toHaveAttribute("src", /variant=preview$/);
});

test("la galerie ouvre la visionneuse au clavier, cherche les Similaires et ouvre la fiche", async ({ page }) => {
  await page.goto("/?view=explorer&modality=image");
  await expect(cards(page)).toHaveCount(3);
  const shown = await titles(page).allTextContents();
  expect([...shown].sort()).toEqual(["Basketball court at dusk", "Harbor at dawn", "Morning tram crossing the bridge"]);

  // The first tiles load eagerly and keep their own shape.
  const first = cards(page).first().locator("img");
  await expect(first).toHaveAttribute("loading", "eager");
  await expect(first).toHaveAttribute("fetchpriority", "high");
  await expect(first).toHaveAttribute("src", /\/parts\/image\/content\?variant=thumbnail$/);
  await expect.poll(() => first.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth > 0)).toBe(true);

  // The viewer: ←/→ move, Échap closes; the facts come from the record.
  const harbor = cards(page).filter({ hasText: "Harbor at dawn" });
  await harbor.getByRole("button", { name: "Ouvrir l’image : Harbor at dawn" }).click();
  const viewer = page.getByRole("dialog", { name: "Harbor at dawn" });
  await expect(viewer.getByRole("heading", { level: 2 })).toHaveText("Harbor at dawn");
  const exif = viewer.getByRole("region", { name: "EXIF / IPTC" });
  await expect(exif).toContainText("ExampleCam M5 · 50mm f/1.8");
  await expect(exif).toContainText("50 mm · f/2,8 · 1/250 s · ISO 400");
  await expect(exif).toContainText("Langue");
  await expect(exif).toContainText("Sujets");
  const at = shown.indexOf("Harbor at dawn");
  const lightbox = page.locator("dialog.img-lightbox");
  if (at < shown.length - 1) {
    await page.keyboard.press("ArrowRight");
    await expect(lightbox.getByRole("heading", { level: 2 })).toHaveText(shown[at + 1]);
    await expect(lightbox.locator(".img-lightbox-counter")).toContainText(`${at + 2} / 3`);
    await page.keyboard.press("ArrowLeft");
  } else {
    await page.keyboard.press("ArrowLeft");
    await expect(lightbox.getByRole("heading", { level: 2 })).toHaveText(shown[at - 1]);
    await page.keyboard.press("ArrowRight");
  }
  await expect(lightbox.getByRole("heading", { level: 2 })).toHaveText("Harbor at dawn");
  await page.keyboard.press("Escape");
  await expect(lightbox).toHaveCount(0);

  // "Similaires" from a photo searches by its image, without sending anything.
  const court = cards(page).filter({ hasText: "Basketball court at dusk" });
  await court.hover();
  await court.getByRole("button", { name: "Trouver des images similaires à Basketball court at dusk" }).click();
  await expect(visualPill(page)).toContainText("Images similaires à Basketball court at dusk");
  await expect(timing(page)).toContainText("Image → Image");
  await expect(page.getByRole("group", { name: "Filtres actifs" }).getByRole("status")).toHaveText("3 images similaires");
  expect(engine.imageSearches.at(-1)).toEqual({ query_blob_id: "blob_rec_photo_court", limit: 48 });
  expect(engine.sent.filter((s) => s.path === "/demo/uploads/image")).toEqual([]);
  await expect(cards(page).first().locator(".photo-score")).toHaveText("96 %");

  // "Similaires" from the viewer too, then "Ouvrir la fiche" opens the document.
  await cards(page).filter({ hasText: "Harbor at dawn" }).getByRole("button", { name: /^Ouvrir l’image/ }).click();
  await lightbox.getByRole("button", { name: "Similaires" }).click();
  await expect(lightbox).toHaveCount(0);
  await expect(visualPill(page)).toContainText("Images similaires à Harbor at dawn");
  expect(engine.imageSearches.at(-1)?.query_blob_id).toBe("blob_rec_photo");
  // The previous gallery stays dimmed until the new results arrive.
  await expect(cards(page).first()).toContainText("Harbor at dawn");
  await cards(page).first().getByRole("button", { name: /^Ouvrir l’image/ }).click();
  const recordLink = lightbox.getByRole("link", { name: "Ouvrir la fiche" });
  await expect(recordLink).toHaveAttribute("href", /^\/\?view=explorer&.*record=rec_photo$/);
  await recordLink.click();
  await expect(page).toHaveURL(/record=rec_photo/);
  await expect(page.getByRole("article").getByRole("heading", { level: 2 })).toHaveText("Harbor at dawn");
  expect(await csp(page)).toEqual([]);
});

test("la recherche par image part du sélecteur ou d’un dépôt, s’affiche en vignette et s’efface", async ({ page }) => {
  // From the Tout search workspace, a search by image turns to the gallery.
  engine.explorer.listed = [...PHOTOS, "rec_wport"];
  await page.goto("/?view=explorer&corpora=wires&q=port");
  await expect(page.getByRole("listbox", { name: "Documents" })).toBeVisible();
  // The camera, an icon alone, says what it takes on hover.
  // (the hidden file input shares its name: the camera is the <button>).
  const camera = page.getByRole("search").locator("button").filter({ hasText: "Rechercher par image" });
  await expect(camera).toHaveAccessibleDescription(
    "Rechercher par image : choisissez ou déposez une photo",
  );
  await page.locator('input[type="file"][aria-label="Rechercher par image"]').setInputFiles({
    name: "query-sample.png",
    mimeType: "image/png",
    buffer: TINY_PNG,
  });
  await expect(visualPill(page)).toContainText("Recherche par image query-sample.png");
  await expect(visualPill(page).locator("img")).toHaveAttribute("src", /^data:image\/png;base64,/);
  await expect(timing(page)).toContainText("Image → Image");
  // The two photos of the corpus picked.
  await expect(cards(page)).toHaveCount(2);
  await expect(modality(page).getByRole("button", { name: "Images" })).toHaveAttribute("aria-pressed", "true");
  // The image searched replaces the words, within the corpus picked.
  await expect(page.getByRole("searchbox", { name: "Chercher dans les documents" })).toHaveValue("");
  await expect(page).not.toHaveURL(/q=/);
  expect(engine.imageSearches.at(-1)).toEqual({ query_blob_id: "blob_uploaded_query", corpora: ["wires"], limit: 48 });
  expect(engine.sent.filter((s) => s.path === "/demo/uploads/image").map((s) => s.body.mode)).toEqual(["query"]);

  // Cleared, the page goes back to the reading room it left. The clear
  // button is a target of at least 24 × 24 px (WCAG 2.5.8).
  const clear = page.getByRole("button", { name: "Effacer la recherche par image" });
  const box = await clear.boundingBox();
  expect([box!.width >= 24, box!.height >= 24]).toEqual([true, true]);
  await clear.click();
  await expect(visualPill(page)).toHaveCount(0);
  await expect(page.getByRole("listbox", { name: "Documents" })).toBeVisible();

  // A file dropped anywhere on the page is searched for as well.
  const searches = engine.imageSearches.length;
  await page.evaluate((b64) => {
    const bin = atob(b64);
    const bytes = Uint8Array.from(bin, (c) => c.charCodeAt(0));
    const dt = new DataTransfer();
    dt.items.add(new File([bytes], "dropped-query.png", { type: "image/png" }));
    const main = document.querySelector("main")!;
    main.dispatchEvent(new DragEvent("dragenter", { bubbles: true, cancelable: true, dataTransfer: dt }));
    main.dispatchEvent(new DragEvent("drop", { bubbles: true, cancelable: true, dataTransfer: dt }));
  }, TINY_PNG.toString("base64"));
  await expect(visualPill(page)).toContainText("dropped-query.png");
  await expect.poll(() => engine.imageSearches.length).toBe(searches + 1);
  await expect(cards(page)).toHaveCount(2);

  // A text search takes over from the image.
  const next = listed(page);
  await page.getByRole("searchbox", { name: "Chercher dans les documents" }).fill("harbor");
  await page.getByRole("searchbox", { name: "Chercher dans les documents" }).press("Enter");
  expect((await next).get("q")).toBe("harbor");
  await expect(visualPill(page)).toHaveCount(0);

  // A file the search cannot take says so quietly, without a search.
  await page.locator('input[type="file"][aria-label="Rechercher par image"]').setInputFiles({
    name: "notes.txt",
    mimeType: "text/plain",
    buffer: Buffer.from("plain text"),
  });
  await expect(page.getByRole("alert")).toContainText("Format non pris en charge.");
  await page.getByRole("alert").getByRole("button", { name: "Fermer" }).click();
  await expect(page.getByRole("alert")).toHaveCount(0);
  expect(await csp(page)).toEqual([]);
});

test("« Importer une image » ouvre le formulaire d’import", async ({ page }) => {
  await page.goto("/?view=explorer");
  await page.getByRole("button", { name: "Importer une image" }).click();
  const dialog = page.getByRole("dialog", { name: "Importer une image" });
  await expect(dialog).toBeVisible();
  // Dropping an image into the import dialog selects it for import without triggering Explorer's visual search.
  await page.evaluate((b64) => {
    const bin = atob(b64);
    const bytes = Uint8Array.from(bin, (c) => c.charCodeAt(0));
    const dt = new DataTransfer();
    dt.items.add(new File([bytes], "import-drop.png", { type: "image/png" }));
    const dropzone = document.querySelector(".upload-dropzone")!;
    dropzone.dispatchEvent(new DragEvent("dragenter", { bubbles: true, cancelable: true, dataTransfer: dt }));
    dropzone.dispatchEvent(new DragEvent("drop", { bubbles: true, cancelable: true, dataTransfer: dt }));
  }, TINY_PNG.toString("base64"));
  await expect(dialog).toContainText("import-drop.png");
  await expect(visualPill(page)).toHaveCount(0);
  // An accidental file drop outside the dropzone while a modal is open still prevents browser navigation
  // without starting a background visual search.
  const prevented = await page.evaluate((b64) => {
    const bin = atob(b64);
    const bytes = Uint8Array.from(bin, (c) => c.charCodeAt(0));
    const dt = new DataTransfer();
    dt.items.add(new File([bytes], "outside-drop.png", { type: "image/png" }));
    const main = document.querySelector("main")!;
    const over = new DragEvent("dragover", { bubbles: true, cancelable: true, dataTransfer: dt });
    const drop = new DragEvent("drop", { bubbles: true, cancelable: true, dataTransfer: dt });
    main.dispatchEvent(over);
    main.dispatchEvent(drop);
    return { over: over.defaultPrevented, drop: drop.defaultPrevented };
  }, TINY_PNG.toString("base64"));
  expect(prevented).toEqual({ over: true, drop: true });
  await expect(visualPill(page)).toHaveCount(0);
  expect(engine.imageSearches).toEqual([]);
  await page.getByRole("button", { name: "Fermer l’import d’image" }).click();
  await expect(dialog).toHaveCount(0);
});

test("la galerie tient sans débordement horizontal à 1440, 900 et 390 px, en clair et en sombre", async ({ page }) => {
  for (const viewport of [
    { width: 1440, height: 900 },
    { width: 900, height: 900 },
    { width: 390, height: 844 },
  ]) {
    await page.setViewportSize(viewport);
    await page.goto("/?view=explorer&modality=image");
    await expect(cards(page)).toHaveCount(3);
    // The import button keeps its accessible name even when collapsed to an icon on mobile.
    await expect(page.getByRole("button", { name: "Importer une image" })).toBeVisible();
    for (const scheme of ["light", "dark"] as const) {
      await page.emulateMedia({ colorScheme: scheme });
      const fits = await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth);
      expect(fits, `${viewport.width}x${viewport.height} ${scheme}`).toBe(true);
    }
  }
  // Portrait photos (shape = 0.6) on 390px mobile must stay at most 2 per row
  // and keep every overlay / "Similaires" button strictly inside the viewport.
  for (const photo of engine.ws.photos) {
    if (photo.media) {
      photo.media.width = 600;
      photo.media.height = 1000;
    }
  }
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/?view=explorer&modality=image");
  await expect(cards(page)).toHaveCount(3);
  const portraitMetrics = await page.evaluate(() => {
    const innerWidth = window.innerWidth;
    const scrollWidth = document.documentElement.scrollWidth;
    const cardEls = Array.from(document.querySelectorAll<HTMLElement>(".photo-card"));
    const rows = new Map<number, number>();
    let maxCardRight = 0;
    for (const el of cardEls) {
      const r = el.getBoundingClientRect();
      maxCardRight = Math.max(maxCardRight, r.right);
      const rowKey = Math.round(r.top / 20);
      rows.set(rowKey, (rows.get(rowKey) || 0) + 1);
    }
    const maxSimilarRight = Math.max(
      0,
      ...Array.from(document.querySelectorAll<HTMLElement>(".photo-similar")).map(
        (el) => el.getBoundingClientRect().right,
      ),
    );
    const maxTagRight = Math.max(
      0,
      ...Array.from(document.querySelectorAll<HTMLElement>(".photo-tag")).map(
        (el) => el.getBoundingClientRect().right,
      ),
    );
    const maxOverlayOverflow = Math.max(
      0,
      ...cardEls.flatMap((card) => {
        const cardRight = card.getBoundingClientRect().right;
        return Array.from(card.querySelectorAll<HTMLElement>(".photo-tag, .photo-similar")).map(
          (el) => el.getBoundingClientRect().right - cardRight,
        );
      }),
    );
    return {
      innerWidth,
      scrollWidth,
      maxCardRight,
      maxSimilarRight,
      maxTagRight,
      maxOverlayOverflow,
      maxPerRow: Math.max(0, ...rows.values()),
    };
  });
  expect(portraitMetrics.scrollWidth).toBeLessThanOrEqual(portraitMetrics.innerWidth);
  expect(portraitMetrics.maxCardRight).toBeLessThanOrEqual(portraitMetrics.innerWidth + 0.5);
  expect(portraitMetrics.maxSimilarRight).toBeLessThanOrEqual(portraitMetrics.innerWidth + 0.5);
  expect(portraitMetrics.maxTagRight).toBeLessThanOrEqual(portraitMetrics.innerWidth + 0.5);
  expect(portraitMetrics.maxOverlayOverflow).toBeLessThanOrEqual(0.5);
  expect(portraitMetrics.maxPerRow).toBeLessThanOrEqual(2);
  // On a short desktop window the gallery scrolls inside the board, never the page,
  // and resets its scroll position when switching corpora.
  await page.setViewportSize({ width: 1440, height: 480 });
  await page.goto("/?view=explorer&modality=image");
  await expect(cards(page)).toHaveCount(3);
  const gallery = page.getByRole("region", { name: "Images trouvées" });
  expect(await gallery.evaluate((el) => el.scrollHeight > el.clientHeight)).toBe(true);
  expect(await page.evaluate(() => document.documentElement.scrollHeight <= window.innerHeight)).toBe(true);
  await gallery.evaluate((el) => {
    el.scrollTop = 120;
  });
  expect(await gallery.evaluate((el) => el.scrollTop)).toBeGreaterThan(0);
  const switched = listed(page);
  await page.getByRole("group", { name: "Corpus" }).getByRole("button", { name: /^Dépêches d’agence/ }).click();
  await switched;
  await expect.poll(() => gallery.evaluate((el) => el.scrollTop)).toBe(0);
  expect(await csp(page)).toEqual([]);
});

test("la visionneuse affiche titre, légende complète et métadonnées quivr.metadata sans extension EXIF", async ({ page }) => {
  await page.route("**/demo/explore?**", (route) => {
    const params = new URL(route.request().url()).searchParams;
    if (params.get("modality") !== "image") return route.fallback();
    return route.fulfill({
      json: {
        items: [
          {
            record_id: "rec_wire_photo",
            version_id: "ver_wire_photo",
            corpus_id: "demo",
            namespace: "wire-photos",
            title: "wire.example:20261101:PH-42",
            excerpt: "",
            metadata: { "metadata.source": ["Example Wire Photo"] },
            media: {
              part_key: "media",
              blob_id: "blob_wire_photo",
              media_type: "image/jpeg",
              width: 1024,
              height: 683,
            },
          },
        ],
      },
    });
  });
  await page.route("**/demo/explore/records/rec_wire_photo", (route) =>
    route.fulfill({
      json: {
        record: {
          record_id: "rec_wire_photo",
          source: { corpus_id: "demo", namespace: "wire-photos", record_key: "wire.example:20261101:PH-42" },
          withdrawn: false,
          current_version_id: "ver_wire_photo",
        },
        version: {
          record_id: "rec_wire_photo",
          version_id: "ver_wire_photo",
          accepted_at: "2026-11-01T12:00:00Z",
          manifest: {
            parts: [
              { key: "slugline-1", role: "body", content: { kind: "text", text: "FESTIVAL-DANCERS-PARADE" } },
              { key: "headline-1", role: "title", content: { kind: "text", text: "Festival dancers perform in town square" } },
              {
                key: "caption-1",
                role: "caption",
                content: {
                  kind: "text",
                  text: "Dancers in traditional dresses celebrate the annual autumn festival in the central square.",
                },
              },
              { key: "media", role: "image", content: { kind: "blob", blob_id: "blob_wire_photo", media_type: "image/jpeg" } },
            ],
          },
          extensions: {
            "quivr.metadata": {
              schema_version: "1",
              data: {
                language: "en",
                published_at: "2026-11-01T00:00:00Z",
                source: "Example Wire Photo",
                source_type: "photo",
                author: ["Jordan Photographer"],
                place: ["River City", "North State"],
                country: ["EXM"],
                subjects: ["culture", "festival"],
                tags: ["AUTUMN", "PARADE"],
              },
            },
          },
          availability: { state: "retrieval_ready", is_current: true, searchable: true },
        },
        versions: [{ version_id: "ver_wire_photo", accepted_at: "2026-11-01T12:00:00Z" }],
        corpus: { corpus_id: "demo", name: "Espace démo", demo: true, common: [], own: [] },
        blobs: [],
      },
    }),
  );

  await page.goto("/?view=explorer&modality=image");
  await expect(cards(page)).toHaveCount(1);
  await cards(page).first().getByRole("button", { name: /^Ouvrir l’image/ }).click();
  const viewer = page.locator("dialog.img-lightbox");
  await expect(viewer.getByRole("heading", { level: 2 })).toHaveText("Festival dancers perform in town square");
  await expect(viewer.locator(".img-lightbox-caption")).toHaveText(
    "Dancers in traditional dresses celebrate the annual autumn festival in the central square.",
  );
  const facts = viewer.getByRole("region", { name: "EXIF / IPTC" });
  await expect(facts).toContainText("1\u202f024 × 683 px");
  await expect(facts).toContainText("JPEG");
  await expect(facts).toContainText("Jordan Photographer");
  await expect(facts).toContainText("River City, North State, EXM");
  await expect(facts).toContainText("anglais");
  await expect(facts).toContainText("Example Wire Photo");
  await expect(facts).toContainText("culture, festival");
  await expect(facts).toContainText("AUTUMN, PARADE");
});

test("la recherche en mode Images trie par pertinence par défaut et permet de basculer vers Plus récentes", async ({ page }) => {
  await page.route("**/demo/explore?**", (route) => {
    const params = new URL(route.request().url()).searchParams;
    if (params.get("modality") !== "image" || params.get("q") !== "moto rouge") return route.fallback();
    return route.fulfill({
      json: {
        items: [
          {
            record_id: "rec_rank1_old",
            version_id: "ver_1",
            corpus_id: "demo",
            namespace: "photos",
            title: "Red motorcycle on track (older, rank 1)",
            excerpt: "Red racing motorcycle leaning into a corner.",
            metadata: { "metadata.published_at": ["2026-10-25T10:00:00Z"] },
            media: { part_key: "media", blob_id: "blob_1", media_type: "image/jpeg", width: 1200, height: 800 },
            score: 0.92,
          },
          {
            record_id: "rec_rank2_mid",
            version_id: "ver_2",
            corpus_id: "demo",
            namespace: "photos",
            title: "Red motorcycle at show (newest, rank 2)",
            excerpt: "Red street motorcycle displayed under bright lights.",
            metadata: { "metadata.published_at": ["2026-11-06T10:00:00Z"] },
            media: { part_key: "media", blob_id: "blob_2", media_type: "image/jpeg", width: 1200, height: 800 },
            score: 0.85,
          },
          {
            record_id: "rec_rank3_tail",
            version_id: "ver_3",
            corpus_id: "demo",
            namespace: "photos",
            title: "Weak tail hit (mid-date, rank 3)",
            excerpt: "Lower relevance hit dated between the two motorcycles.",
            metadata: { "metadata.published_at": ["2026-11-04T10:00:00Z"] },
            media: { part_key: "media", blob_id: "blob_3", media_type: "image/jpeg", width: 1200, height: 800 },
            score: 0.31,
          },
        ],
      },
    });
  });

  await page.goto("/?view=explorer&modality=image&q=moto+rouge");
  await expect(cards(page)).toHaveCount(3);
  const sortSelect = page.getByLabel("Trier");
  await expect(sortSelect).toBeVisible();
  await expect(sortSelect).toHaveValue("relevance");
  // Default search order in Images mode is rank/relevance, NOT chronological.
  expect(await titles(page).allTextContents()).toEqual([
    "Red motorcycle on track (older, rank 1)",
    "Red motorcycle at show (newest, rank 2)",
    "Weak tail hit (mid-date, rank 3)",
  ]);

  // Switching explicitly to Plus récentes re-orders chronologically and persists in URL.
  await sortSelect.selectOption("recent");
  await expect(page).toHaveURL(/sort=recent/);
  expect(await titles(page).allTextContents()).toEqual([
    "Red motorcycle at show (newest, rank 2)",
    "Weak tail hit (mid-date, rank 3)",
    "Red motorcycle on track (older, rank 1)",
  ]);
});
