import assert from "node:assert/strict";
import test from "node:test";
import {
  formatImageDate,
  formatImageTiming,
  formatScore,
  proxyThumbnailUrlOf,
  thumbnailUrlOf,
} from "../src/lib/images.ts";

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

test("thumbnailUrlOf prefers safe direct/same-origin thumbnail_url and falls back to proxy URL otherwise", () => {
  const baseItem = (thumbnailUrl) => ({
    record_id: "rec_1",
    version_id: "ver_1",
    media: {
      part_key: "image:0",
      media_type: "image/jpeg",
      ...(thumbnailUrl !== undefined ? { thumbnail_url: thumbnailUrl } : {}),
    },
  });
  const expectedProxy =
    "/demo/explore/records/rec_1/versions/ver_1/parts/image%3A0/content?variant=thumbnail";

  assert.equal(proxyThumbnailUrlOf(baseItem()), expectedProxy);
  assert.equal(thumbnailUrlOf(baseItem()), expectedProxy);
  assert.equal(thumbnailUrlOf(baseItem("")), expectedProxy);
  assert.equal(thumbnailUrlOf(baseItem("   ")), expectedProxy);

  // Same-origin root-relative paths are allowed; protocol-relative and relative paths fall back.
  assert.equal(thumbnailUrlOf(baseItem(expectedProxy)), expectedProxy);
  assert.equal(thumbnailUrlOf(baseItem(" /demo/thumbs/custom.jpg ")), "/demo/thumbs/custom.jpg");
  assert.equal(thumbnailUrlOf(baseItem("//evil.example/thumb.jpg")), expectedProxy);
  assert.equal(thumbnailUrlOf(baseItem("/\\evil.example/thumb.jpg")), expectedProxy);
  assert.equal(thumbnailUrlOf(baseItem("/demo/has space.jpg")), expectedProxy);
  assert.equal(thumbnailUrlOf(baseItem("relative/thumb.jpg")), expectedProxy);

  // Valid http(s) URLs are accepted; unsafe schemes and credentials fall back.
  assert.equal(
    thumbnailUrlOf(baseItem("  https://storage.example/bucket/thumb.jpg?sig=abc  ")),
    "https://storage.example/bucket/thumb.jpg?sig=abc",
  );
  assert.equal(
    thumbnailUrlOf(baseItem("http://127.0.0.1:9000/thumb.png")),
    "http://127.0.0.1:9000/thumb.png",
  );
  for (const unsafe of [
    "javascript:alert(1)",
    "data:image/png;base64,AA==",
    "blob:https://storage.example/123",
    "ftp://storage.example/thumb.jpg",
    "https://user:pass@storage.example/thumb.jpg",
    "not a url",
  ]) {
    assert.equal(thumbnailUrlOf(baseItem(unsafe)), expectedProxy, unsafe);
  }

  // Explicit allowlist filtering enforces exact origin match and ignores wildcard/path entries.
  const allowlist = [
    "https://storage.example:443",
    "http://127.0.0.1:9000",
    "*",
    "https://*.example.com",
    "https://path.example/bucket",
    "https://comma-a.example,https://comma-b.example",
    "https://ctrl.example\u0000",
  ];
  assert.equal(
    thumbnailUrlOf(baseItem("https://STORAGE.example/bucket/a.jpg?sig=1"), allowlist),
    "https://STORAGE.example/bucket/a.jpg?sig=1",
  );
  assert.equal(
    thumbnailUrlOf(baseItem("http://127.0.0.1:9000/a.jpg"), allowlist),
    "http://127.0.0.1:9000/a.jpg",
  );
  assert.equal(
    thumbnailUrlOf(baseItem("/demo/same-origin/a.jpg"), allowlist),
    "/demo/same-origin/a.jpg",
  );
  for (const blocked of [
    "http://storage.example/bucket/a.jpg",
    "https://storage.example:8443/bucket/a.jpg",
    "https://storage.example.evil.com/a.jpg",
    "https://sub.example.com/a.jpg",
    "https://path.example/bucket/a.jpg",
    "https://comma-a.example/a.jpg",
    "https://ctrl.example/a.jpg",
    "https://other.example/a.jpg",
  ]) {
    assert.equal(thumbnailUrlOf(baseItem(blocked), allowlist), expectedProxy, blocked);
  }
  assert.equal(
    thumbnailUrlOf(baseItem("https://storage.example/bucket/a.jpg"), []),
    expectedProxy,
  );
});
