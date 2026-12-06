import { expect, test } from "@playwright/test";
import { once } from "node:events";
import { createMixedFakeCore, startDemoServer } from "./demo-tester-army-fixture.mjs";

test("text facets recover from a proxy error, recheck snapshots and restore counts", async ({ page }) => {
  const core = createMixedFakeCore();
  let demo: Awaited<ReturnType<typeof startDemoServer>> | undefined;
  try {
    core.server.listen(0, "127.0.0.1");
    await once(core.server, "listening");
    const address = core.server.address();
    if (!address || typeof address === "string") throw new Error("Expected TCP port");
    demo = await startDemoServer(address.port, "");
    const requests: { modality: string | null; accuracy: string | null; fields: string[] }[] = [];
    await page.clock.install();
    await page.route("**/demo/explore/facets?*", async (route) => {
      const params = new URL(route.request().url()).searchParams;
      const modality = params.get("modality");
      const accuracy = params.get("accuracy");
      const fields = (params.get("fields") || params.get("field") || "").split(",");
      requests.push({ modality, accuracy, fields });
      if (requests.length === 1) {
        await route.fulfill({ status: 502, contentType: "text/html", body: "<p>Bad gateway</p>" });
        return;
      }
      const approximate = modality === "text" && requests.length === 2;
      const count = approximate ? 12 : params.get("corpora") === "archive" ? 63 : 48;
      await route.fulfill({ json: {
        approximate,
        fields: fields.map((field) => ({
          field, type: "string", values: [{ value: "archive", count }],
        })),
      } });
    });
    await page.goto(demo.baseUrl + "/?view=explorer&modality=text");
    const facets = page.locator(".facet .menu-count");
    const localized = page.getByText("Connexion interrompue. Réessayez dans un instant.", { exact: false });
    await expect(localized).toHaveCount(3);
    expect(requests).toEqual([{
      modality: "text", accuracy: "fast", fields: ["metadata.language", "metadata.subjects", "metadata.country"],
    }]);
    await page.getByRole("button", { name: "Réessayer Langue" }).click();
    await expect(facets.filter({ hasText: "12" })).toHaveCount(3);

    await page.clock.fastForward(2_000);
    await expect(facets.filter({ hasText: "48" })).toHaveCount(3);
    expect(requests.every(({ accuracy }) => accuracy === "fast")).toBe(true);

    const corpora = page.getByRole("group", { name: "Corpus", exact: true });
    await corpora.getByRole("button", { name: /^Archive presse/ }).click();
    await expect(facets.filter({ hasText: "63" })).toHaveCount(3);
    const before = requests.length;
    await corpora.getByRole("button", { name: /^Tous/ }).click();
    await expect(facets.filter({ hasText: "48" })).toHaveCount(3);
    expect(requests).toHaveLength(before);
  } finally {
    try {
      await demo?.close();
    } finally {
      core.server.closeAllConnections();
      core.server.close();
    }
  }
});
