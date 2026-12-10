import { test, expect, type Page } from "@playwright/test";
import { fakeEngine } from "./fake-engine";

const CORPUS = { corpus_id: "demo", name: "Espace démo", demo: true, common: [], own: [] };
const VERSIONS = ["ver_3", "ver_2", "ver_1"];

const version = (versionId: string) => ({
  record_id: "rec_versions",
  version_id: versionId,
  accepted_at: "2026-12-01T12:00:00Z",
  manifest: {
    parts: [
      { key: "title", role: "title", content: { kind: "text", text: `Version ${versionId}` } },
      { key: "body", role: "body", content: { kind: "text", text: `Texte ${versionId}` } },
    ],
  },
  extensions: {},
  provenance: { producer: "rss" },
  availability: { state: "retrieval_ready", searchable: true, is_current: versionId === "ver_3" },
});

const detail = {
  record: {
    record_id: "rec_versions",
    source: { corpus_id: "demo", namespace: "web-demo", record_key: "key-rec_versions" },
    withdrawn: false,
    current_version_id: "ver_3",
  },
  version: version("ver_3"),
  versions: VERSIONS.map((version_id) => ({ version_id, accepted_at: "2026-12-01T12:00:00Z" })),
  corpus: CORPUS,
  blobs: [],
};

const versionIdOf = (url: string) => new URL(url).pathname.split("/").at(-1)!;

async function openRecord(page: Page, hold: Promise<void> = Promise.resolve()) {
  const requested: string[] = [];
  await page.route(/\/demo\/explore\/records\/rec_versions$/, (route) =>
    route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(detail) }),
  );
  await page.route(/\/v0\/records\/rec_versions\/versions\/[\w-]+$/, async (route) => {
    const versionId = versionIdOf(route.request().url());
    requested.push(versionId);
    await hold;
    await route
      .fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(version(versionId)) })
      .catch(() => {});
  });
  await page.goto("/?view=explorer&record=rec_versions");
  return requested;
}

test("la fiche lit chaque version une fois par changement", async ({ page }) => {
  const engine = await fakeEngine(page);
  try {
    const requested = await openRecord(page);
    await expect(page.locator("#record-title")).toHaveText("Version ver_3");
    await expect.poll(() => requested).toEqual(["ver_2"]);

    await page.getByRole("button", { name: /^Version 2/ }).click();
    await expect(page.locator("#record-title")).toHaveText("Version ver_2");
    await expect.poll(() => requested).toEqual(["ver_2", "ver_1"]);

    await page.getByRole("button", { name: /^Version 1/ }).click();
    await expect(page.locator("#record-title")).toHaveText("Version ver_1");
    expect(requested).toEqual(["ver_2", "ver_1"]);

    await page.getByRole("button", { name: /^Version actuelle/ }).click();
    await expect(page.locator("#record-title")).toHaveText("Version ver_3");
    expect(requested).toEqual(["ver_2", "ver_1"]);
  } finally {
    await engine.close();
  }
});

test("la source brute ne se construit qu’une fois dépliée et suit la version lue", async ({ page }) => {
  const engine = await fakeEngine(page);
  try {
    await openRecord(page);
    await expect(page.locator("#record-title")).toHaveText("Version ver_3");
    const raw = page.locator("details.record-raw");
    await expect(raw.locator("pre")).toHaveCount(0);

    await raw.getByText("Source brute").click();
    await expect(raw.locator("pre")).toHaveCount(1);
    await expect(raw.locator("pre")).toContainText('"producer": "rss"');

    await page.getByRole("button", { name: /^Version 2/ }).click();
    await expect(page.locator("#record-title")).toHaveText("Version ver_2");
    await expect(raw.locator("pre")).toHaveCount(1);

    await raw.getByText("Source brute").click();
    await expect(raw.locator("pre")).toHaveCount(0);
  } finally {
    await engine.close();
  }
});

test("quitter la fiche interrompt la lecture d’une version en cours", async ({ page }) => {
  const engine = await fakeEngine(page);
  try {
    let release: () => void = () => {};
    const reading = new Promise<void>((resolve) => {
      release = resolve;
    });
    const requested = await openRecord(page, reading);
    await expect(page.locator("#record-title")).toHaveText("Version ver_3");
    await expect.poll(() => requested).toEqual(["ver_2"]);

    const aborted = page.waitForEvent(
      "requestfailed",
      (request) => versionIdOf(request.url()) === "ver_2",
    );
    await page.getByRole("button", { name: "Tous les documents" }).click();
    expect((await aborted).failure()?.errorText).toMatch(/ABORTED/i);
    release();
  } finally {
    await engine.close();
  }
});
