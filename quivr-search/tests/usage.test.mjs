import assert from "node:assert/strict";
import test from "node:test";
import { register } from "node:module";

// usage.ts imports its siblings without extensions, as Vite resolves them;
// Node's type stripping needs the extension to load them here.
const loader = `export async function resolve(specifier, context, nextResolve) {
  if (specifier.startsWith(".") && !/\\.[cm]?[jt]s$/.test(specifier)) {
    try { return await nextResolve(specifier + ".ts", context); } catch {}
  }
  return nextResolve(specifier, context);
}`;
register("data:text/javascript," + encodeURIComponent(loader));
const { binAt } = await import("../src/lib/usage.ts");

const HOUR = 3600000;
const bins = [0, 1, 2].map((i) => ({
  start: i * HOUR,
  end: (i + 1) * HOUR,
}));

test("binAt ignores a malformed timestamp instead of indexing NaN", () => {
  assert.equal(binAt(bins, NaN), -1);
  assert.equal(binAt(bins, 1.5 * HOUR), 1);
  assert.equal(binAt(bins, 3 * HOUR), -1);
});
