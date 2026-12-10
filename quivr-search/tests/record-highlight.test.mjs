import assert from "node:assert/strict";
import test from "node:test";
import { highlightRange } from "../src/lib/agent.ts";

// A cited passage is marked by the harness's [start, end) Unicode code
// points in the Part's text, which the document page draws trimmed at its
// start. The emoji outside the BMP is one code point but two UTF-16 units,
// so a UTF-16 slice lands one character late, misses the quote and falls
// back to its first occurrence: the earlier "Le pont".
const TEXT = "  Le pont 🌉 ouvre. Le pont à haubans ouvre le 3 mars.";

test("marks the code points the citation names, after the trimmed lead and an emoji", () => {
  assert.deepEqual(highlightRange(TEXT, { start: 19, end: 26, quote: "Le pont" }), [
    "Le pont 🌉 ouvre. ",
    "Le pont",
    " à haubans ouvre le 3 mars.",
  ]);
});

test("falls back to the quote when the offsets point elsewhere, and marks nothing without either", () => {
  // Offsets of an older Version: the quote still locates the passage.
  assert.deepEqual(highlightRange(TEXT, { start: 2, end: 9, quote: "à haubans" }), [
    "Le pont 🌉 ouvre. Le pont ",
    "à haubans",
    " ouvre le 3 mars.",
  ]);
  assert.equal(highlightRange(TEXT, { start: 2, end: 9, quote: "un tunnel" }), null);
  assert.equal(highlightRange(TEXT, {}), null);
});
