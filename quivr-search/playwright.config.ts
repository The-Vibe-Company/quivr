import { defineConfig } from "@playwright/test";

// These specs use browser-local mocks, private fixture servers, or no browser.
// The rest share the live demo corpus and can observe each other's writes.
const isolatedSpecs = [
  "access",
  "admin-health",
  "admin-history",
  "admin-search-phases",
  "agent-ui",
  "alertStats",
  "audio",
  "dashboard",
  "deep-search",
  "demo-tester-army",
  "direct-thumbnails-csp",
  "explorer-performance",
  "explorer",
  "facet-counts",
  "health",
  "images",
  "notation",
  "pages",
  "queryBuilder",
  "usage",
].map((name) => `**/${name}.spec.ts`);

export default defineConfig({
  testDir: "./tests",
  testMatch: "**/*.spec.ts",
  // Leave CPU capacity for the live demo stack on four-vCPU runners.
  workers: process.env.CI ? 2 : undefined,
  projects: [
    { name: "live", testIgnore: isolatedSpecs, workers: 1 },
    { name: "isolated", testMatch: isolatedSpecs, fullyParallel: true },
  ],
  timeout: 15000,
  expect: { timeout: 10000 },
  use: {
    baseURL: process.env.QUIVR_DEMO_URL || "http://127.0.0.1:5182",
    trace: "retain-on-failure",
  },
  outputDir: process.env.QUIVR_DEMO_ARTIFACTS || "../.scratch/demo-browser",
  reporter: "list",
});
