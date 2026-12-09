import { expect, test } from "@playwright/test";
import { once } from "node:events";
import { createMixedFakeCore, startDemoServer } from "./demo-tester-army-fixture.mjs";

test("text filters recover from a proxy error, list values without counts and never recount", async ({ page }) => {
  const core = createMixedFakeCore();
  let demo: Awaited<ReturnType<typeof startDemoServer>> | undefined;
  try {
    core.server.listen(0, "127.0.0.1");
    await once(core.server, "listening");
    const address = core.server.address();
    if (!address || typeof address === "string") throw new Error("Expected TCP port");
    demo = await startDemoServer(address.port, "");
    const requests: { corpora: string | null; modality: string | null; accuracy: string | null; fields: string[] }[] = [];
    await page.clock.install();
    await page.route("**/demo/explore/facets?*", async (route) => {
      const params = new URL(route.request().url()).searchParams;
      const fields = (params.get("fields") || params.get("field") || "").split(",");
      requests.push({ corpora: params.get("corpora"), modality: params.get("modality"), accuracy: params.get("accuracy"), fields });
      if (requests.length === 1) {
        await route.fulfill({ status: 502, contentType: "text/html", body: "<p>Bad gateway</p>" });
        return;
      }
      // Estimated values once read the old way queued exact recounts; they must not now.
      const value = params.get("corpora") === "archive" ? "presse" : "archive";
      await route.fulfill({ json: {
        approximate: true,
        as_of: new Date(Date.now() - 3 * 60000).toISOString(),
        fields: fields.map((field) => ({ field, type: "string", values: [{ value, count: 579423 }] })),
      } });
    });
    await page.goto(demo.baseUrl + "/?view=explorer&modality=text");
    const column = page.getByRole("complementary", { name: "Filtres" });
    const values = column.locator(".facet .facet-label");
    const localized = page.getByText("Connexion interrompue. Réessayez dans un instant.", { exact: false });
    await expect(localized).toHaveCount(3);
    // The values are the corpora's: the mode shown is not asked.
    expect(requests).toEqual([{
      corpora: "demo,archive,photos", modality: null, accuracy: "fast", fields: ["metadata.language", "metadata.subjects", "metadata.country"],
    }]);
    await page.getByRole("button", { name: "Réessayer Langue" }).click();
    await expect(values.filter({ hasText: /^archive$/ })).toHaveCount(3);
    await expect(column).not.toContainText(/\d/);
    await expect(column).not.toContainText("estimation");
    await expect(column).not.toContainText("Nombres comptés");

    // No snapshot recheck, no exact recount, no age ticking the column again.
    const settled = requests.length;
    await page.clock.fastForward(60_000);
    await expect(values.filter({ hasText: /^archive$/ })).toHaveCount(3);
    expect(requests).toHaveLength(settled);
    expect(requests.every(({ accuracy }) => accuracy === "fast")).toBe(true);

    // Another corpus set reads its values once; coming back reuses the stored ones.
    const corpora = page.getByRole("group", { name: "Corpus", exact: true });
    await corpora.getByRole("button", { name: /^Archive presse/ }).click();
    await expect(values.filter({ hasText: /^presse$/ })).toHaveCount(3);
    expect(requests).toHaveLength(settled + 1);
    await corpora.getByRole("button", { name: /^Tous/ }).click();
    await expect(values.filter({ hasText: /^archive$/ })).toHaveCount(3);
    expect(requests).toHaveLength(settled + 1);
  } finally {
    try {
      await demo?.close();
    } finally {
      core.server.closeAllConnections();
      core.server.close();
    }
  }
});
