// Owner of which `[n]` markers of an answer become links to a verified citation, and which stay as written.
// The server publishes the markers of a claim as one adjacent series (`[1][3]`), so every marker of a series
// has to link, not only the last one. Literal Markdown in, literal Markdown out.
import assert from "node:assert/strict";
import test from "node:test";
import { linkCitations } from "../src/lib/agent.ts";

const verified = new Set([1, 2, 3, 10, 11]);
const link = (text) => linkCitations(text, verified);

test("every verified marker of an adjacent series is linked, whatever follows the series", () => {
  assert.equal(link("Fait [1]."), "Fait [1](#cite-1).");
  assert.equal(link("Fait [1][2]."), "Fait [1](#cite-1)[2](#cite-2).");
  assert.equal(link("Fait [1][2][3] suite."), "Fait [1](#cite-1)[2](#cite-2)[3](#cite-3) suite.");
  assert.equal(link("Fait [10][11], puis [1]."), "Fait [10](#cite-10)[11](#cite-11), puis [1](#cite-1).");
  assert.equal(link("- un fait [1][2]\n- un autre [3]"), "- un fait [1](#cite-1)[2](#cite-2)\n- un autre [3](#cite-3)");
  assert.equal(link("| fait [1][2] |"), "| fait [1](#cite-1)[2](#cite-2) |");
  assert.equal(link("Fait [1] [2]."), "Fait [1](#cite-1) [2](#cite-2).");
});

test("a number that names no verified passage stays text inside a series, and the others still link", () => {
  assert.equal(link("Fait [1][9][2]."), "Fait [1](#cite-1)[9][2](#cite-2).");
  assert.equal(link("Fait [8][9]."), "Fait [8][9].");
  assert.equal(link("Fait [1000][1]."), "Fait [1000][1](#cite-1).");
});

test("code, links, references and other bracket forms are left exactly as written", () => {
  assert.equal(link("`[1][2]` puis [3]."), "`[1][2]` puis [3](#cite-3).");
  assert.equal(link("```\n[1][2]\n```\n[3]"), "```\n[1][2]\n```\n[3](#cite-3)");
  assert.equal(link("~~~\n[1][2]\n~~~"), "~~~\n[1][2]\n~~~");
  assert.equal(link("[1](https://example.com/a)"), "[1](https://example.com/a)");
  assert.equal(link("[doc](https://example.com/a)[1]"), "[doc](https://example.com/a)[1](#cite-1)");
  assert.equal(link("Fait [1][2](https://example.com/a)."), "Fait [1](#cite-1)[2](https://example.com/a).");
  assert.equal(link("[1]: https://example.com/a"), "[1]: https://example.com/a");
  assert.equal(link("Fait [1][note]."), "Fait [1][note].");
  assert.equal(link("Fait [1][2][note]."), "Fait [1](#cite-1)[2][note].");
  assert.equal(link("Fait [1, 2] et [^1]."), "Fait [1, 2] et [^1].");
  assert.equal(link("Fait [1](#cite-1)[2]."), "Fait [1](#cite-1)[2](#cite-2).");
});

test("while streaming, every marker links (pending until its citation arrives) and a cut marker waits", () => {
  const stream = (text) => linkCitations(text, new Set([1]), true);
  assert.equal(stream("Fait [1][9]."), "Fait [1](#cite-1)[9](#cite-9).");
  assert.equal(stream("Fait [1"), "Fait ");
  assert.equal(stream("Fait [12, "), "Fait ");
  assert.equal(stream("Fait ["), "Fait ");
  assert.equal(stream("Fait [1, 2] et `[3]`."), "Fait [1, 2] et `[3]`.");
});
