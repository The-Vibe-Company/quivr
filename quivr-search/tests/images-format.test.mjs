import assert from "node:assert/strict";
import test from "node:test";
import { formatImageDate, formatImageTiming, formatScore } from "../src/lib/images.ts";

// The gallery's badges and dates (README: images) keep the exact French
// strings they had before the Intl formatters were hoisted: these references
// are the previous `toLocale*` calls.

const referenceScore = (score) => {
  if (typeof score !== "number" || !Number.isFinite(score)) return "";
  if (score >= 0 && score <= 1) return `${Math.round(score * 100)} %`;
  return score.toLocaleString("fr-FR", { maximumFractionDigits: 2 });
};

const referenceDate = (iso) => {
  if (!iso) return "";
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return "";
  return new Date(ts).toLocaleDateString("fr-FR", {
    day: "numeric",
    month: "short",
    year: "numeric",
  });
};

test("formatScore matches the former per-call locale formatting", () => {
  for (const score of [
    undefined,
    Number.NaN,
    Number.POSITIVE_INFINITY,
    -1,
    -0.25,
    0,
    0.004,
    0.005,
    0.5,
    0.999,
    1,
    1.005,
    1.234,
    12.3456,
    1234.5678,
  ])
    assert.equal(formatScore(score), referenceScore(score), String(score));
});

test("formatImageDate matches the former locale date string", () => {
  for (const iso of [
    null,
    undefined,
    "",
    "not-a-date",
    "2026-01-01T00:00:00Z",
    "2026-05-01T08:30:00Z",
    "2026-09-30T23:30:00-04:00",
    "2028-02-29T12:00:00",
    "2026-12-31T23:59:59.999Z",
  ])
    assert.equal(formatImageDate(iso), referenceDate(iso), String(iso));
});

test("formatImageTiming keeps its labels and rounded milliseconds", () => {
  assert.equal(formatImageTiming(undefined, "text_to_image"), "Texte → Image");
  assert.equal(formatImageTiming(undefined, "image_to_image"), "Image → Image");
  assert.equal(formatImageTiming({ total_ms: 41.6 }, "text_to_image"), "42 ms · Texte → Image");
  assert.equal(
    formatImageTiming({ total_ms: 90, core_ms: 12.4 }, "image_to_image"),
    "12 ms · Image → Image",
  );
  assert.equal(formatImageTiming({ total_ms: Number.NaN }, "text_to_image"), "Texte → Image");
});
