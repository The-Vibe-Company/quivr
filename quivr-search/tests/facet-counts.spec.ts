import { expect, test } from "@playwright/test";
import { once } from "node:events";
import { createMixedFakeCore, startDemoServer } from "./demo-tester-army-fixture.mjs";

test("text categories survive tab switches and clear after corpus removal or sign-out", async ({ page }) => {
  const core = createMixedFakeCore();
  let demo: Awaited<ReturnType<typeof startDemoServer>> | undefined;
  try {
    core.server.listen(0, "127.0.0.1");
    await once(core.server, "listening");
    const address = core.server.address();
    if (!address || typeof address === "string") throw new Error("Expected TCP port");
    demo = await startDemoServer(address.port, "");
    const requests: { corpora: string | null; modality: string | null; accuracy: string | null; fields: string[] }[] = [];
    let signedOut = false;
    let signedBackIn = false;
    await page.clock.install();
    await page.route("**/demo/explore/facets?*", async (route) => {
      const params = new URL(route.request().url()).searchParams;
      const fields = (params.get("fields") || params.get("field") || "").split(",");
      requests.push({ corpora: params.get("corpora"), modality: params.get("modality"), accuracy: params.get("accuracy"), fields });
      if (requests.length === 1) {
        await route.fulfill({ status: 502, contentType: "text/html", body: "<p>Bad gateway</p>" });
        return;
      }
      if (signedOut) {
        await route.fulfill({ status: 401, json: { message: "Session terminée." } });
        return;
      }
      // Estimated sidebar values stay available for the session.
      const value = signedBackIn ? "revue"
        : core.state.archivedCorpus ? "bulletin"
        : params.get("corpora") === "archive" ? "presse" : "archive";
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
      corpora: "*", modality: null, accuracy: "fast", fields: ["metadata.language", "metadata.subjects", "metadata.country"],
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

    const tabs = page.getByRole("navigation", { name: "Sections" });
    await tabs.getByRole("link", { name: "Sources" }).click();
    await expect(column).toHaveCount(0);
    await tabs.getByRole("link", { name: "Explorer" }).click();
    await expect(values.filter({ hasText: /^archive$/ })).toHaveCount(3);
    await expect(column.locator(".facet[aria-busy=true]")).toHaveCount(0);
    expect(requests).toHaveLength(settled + 1);

    await tabs.getByRole("link", { name: "Sources" }).click();
    await expect(column).toHaveCount(0);
    core.state.archivedCorpus = "archive";
    await tabs.getByRole("link", { name: "Explorer" }).click();
    await expect(corpora.getByRole("button", { name: /^Archive presse/ })).toHaveCount(0);
    await expect(values.filter({ hasText: /^bulletin$/ })).toHaveCount(3);
    expect(requests).toHaveLength(settled + 2);

    signedOut = true;
    await column.getByText("Autres champs", { exact: true }).click();
    await expect(page.getByRole("heading", { name: "Votre espace de démo." })).toBeVisible();
    const beforeLogin = requests.length;

    signedOut = false;
    signedBackIn = true;
    await page.getByLabel("Mot de passe").fill("fixture-password");
    await page.getByRole("button", { name: "Ouvrir la démo" }).click();
    await expect(values.filter({ hasText: /^revue$/ })).toHaveCount(3);
    expect(requests.slice(beforeLogin)).toEqual([{
      corpora: "*", modality: null, accuracy: "fast", fields: ["metadata.language", "metadata.subjects", "metadata.country"],
    }]);
  } finally {
    try {
      await demo?.close();
    } finally {
      core.server.closeAllConnections();
      core.server.close();
    }
  }
});
