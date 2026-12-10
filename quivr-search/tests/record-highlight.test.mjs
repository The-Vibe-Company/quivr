import assert from "node:assert/strict";
import test from "node:test";
import { highlightRange } from "../src/lib/agent.ts";

// A cited passage is marked by the harness's [start, end) Unicode code
// points in the Part's text, which the document page draws trimmed at its
// start. The emoji outside the BMP is one code point but two UTF-16 units,
// so a UTF-16 slice lands one character late and misses the quote, and
// the passage is then left unmarked rather than found elsewhere.
const TEXT = "  Le pont 🌉 ouvre. Le pont à haubans ouvre le 3 mars.";

test("marks the code points the citation names, after the trimmed lead and an emoji", () => {
  assert.deepEqual(highlightRange(TEXT, { start: 19, end: 26, quote: "Le pont" }), [
    "Le pont 🌉 ouvre. ",
    "Le pont",
    " à haubans ouvre le 3 mars.",
  ]);
});

test("marks nothing when the span does not hold the quote, even if the quote is elsewhere", () => {
  // A newer text, or wrong offsets: the earlier "Le pont" must not be marked instead.
  assert.equal(highlightRange(TEXT, { start: 2, end: 9, quote: "à haubans" }), null);
  assert.equal(highlightRange(TEXT, { start: 2, end: 9 + 40, quote: "Le pont" }), null);
  assert.equal(highlightRange(TEXT, {}), null);
});
