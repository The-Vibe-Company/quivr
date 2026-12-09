import assert from "node:assert/strict";
import test from "node:test";
import { diffWords, summarize } from "../src/lib/diff.ts";
import { changeSummary } from "../src/lib/explore.ts";

const render = (before, after) =>
  diffWords(before, after)
    .map((c) => (c.kind === "same" ? c.text : c.kind === "removed" ? `[-${c.text}]` : `{+${c.text}}`))
    .join("");

test("un mot changé au milieu d’un texte est seul marqué, et chaque version se relit à l’identique", () => {
  assert.equal(render("Le délai est de six mois.", "Le délai est de huit mois."), "Le délai est de [-six ]{+huit }mois.");
  const changes = diffWords("un deux trois quatre", "un trois cinq quatre");
  assert.equal(
    changes
      .filter((c) => c.kind !== "removed")
      .map((c) => c.text)
      .join(""),
    "un trois cinq quatre",
  );
  assert.equal(
    changes
      .filter((c) => c.kind !== "added")
      .map((c) => c.text)
      .join(""),
    "un deux trois quatre",
  );
  assert.equal(summarize(changes), "1 mot retiré, 1 mot ajouté.");
  assert.equal(summarize(diffWords("même texte", "même  texte")), "Le texte est identique.");
});

// A Version with a title and paragraphs, as the engine returns its Parts.
const version = (title, ...paragraphs) => ({
  manifest: {
    parts: [
      { key: "title", role: "title", content: { kind: "text", text: title } },
      ...paragraphs.map((text, i) => ({ key: `p${i}`, role: "body", content: { kind: "text", text } })),
    ],
  },
});

test("la ligne d’une version dit ce qui a changé depuis la précédente : titre, paragraphes ou mots", () => {
  const before = version("Le port reste fermé", "Le trafic est arrêté.", "Reprise attendue lundi.");
  assert.equal(
    changeSummary(before, version("Le port rouvre", "Le trafic est arrêté.", "Reprise attendue lundi.", "Bilan.", "Suite.")),
    "titre corrigé · +2 §",
  );
  assert.equal(changeSummary(before, version("Le port reste fermé", "Le trafic est arrêté.")), "−1 §");
  assert.equal(
    changeSummary(before, version("Le port reste fermé", "Le trafic a repris.", "Reprise attendue lundi.")),
    "texte retouché (2 mots)",
  );
  assert.equal(changeSummary(before, before), "sans changement de texte");
});

// Both versions read back from the changes, word by word.
const sides = (changes) => {
  const read = (skip) =>
    changes
      .filter((c) => c.kind !== skip)
      .flatMap((c) => c.text.split(/\s+/).filter(Boolean))
      .join(" ");
  return [read("added"), read("removed")];
};
const plain = (text) => text.split(/\s+/).filter(Boolean).join(" ");

test("un long article retouché par endroits ne marque que les mots changés, vite", () => {
  // 6 000 words, each different, so the smallest set of changes is known.
  const before = Array.from({ length: 6000 }, (_, i) => `mot${i}`);
  const after = before.slice();
  for (let k = 0; k < 60; k++) after[k * 97 + 13] = `neuf${k}`;
  for (let k = 0; k < 40; k++) after.splice(k * 149 + 7, 0, `ajout${k}`);
  const a = before.join(" ");
  const b = after.join(" ");
  const started = performance.now();
  const changes = diffWords(a, b);
  const elapsed = performance.now() - started;
  assert.deepEqual(sides(changes), [a, b]);
  assert.equal(summarize(changes), "60 mots retirés, 100 mots ajoutés.");
  assert.ok(
    changes.every((c, i) => i === 0 || c.kind !== changes[i - 1].kind),
    "runs of one kind are joined",
  );
  assert.ok(elapsed < 1000, `diff took ${elapsed.toFixed(0)} ms`);
});

test("deux longs textes sans rapport : tout l’ancien est retiré puis tout le nouveau ajouté", () => {
  let seed = 3;
  const random = () => (seed = (seed * 1103515245 + 12345) % 2147483648) / 2147483648;
  const text = (prefix) =>
    Array.from({ length: 20000 }, () => `${prefix}${Math.floor(random() * 50)}`).join(" ");
  const a = text("a");
  const b = text("b");
  const changes = diffWords(a, b);
  assert.deepEqual(
    changes.map((c) => c.kind),
    ["removed", "added"],
  );
  assert.deepEqual(sides(changes), [a, b]);
  // Too different to match in full: the middle goes as removed then added.
  const c = text("m");
  const d = text("m");
  const bounded = diffWords(c, d);
  assert.deepEqual(sides(bounded), [c, d]);
  assert.equal(summarize(bounded), "20000 mots retirés, 20000 mots ajoutés.");
});

test("sur des textes courts au hasard, les changements sont toujours les moins nombreux possibles", () => {
  // The longest common subsequence, counted the slow and sure way.
  const common = (a, b) => {
    const row = new Array(b.length + 1).fill(0);
    for (const x of a) {
      let diag = 0;
      for (let j = 1; j <= b.length; j++) {
        const up = row[j];
        row[j] = x === b[j - 1] ? diag + 1 : Math.max(row[j], row[j - 1]);
        diag = up;
      }
    }
    return row[b.length];
  };
  let seed = 11;
  const random = () => (seed = (seed * 1103515245 + 12345) % 2147483648) / 2147483648;
  for (let t = 0; t < 3000; t++) {
    const kinds = 1 + Math.floor(random() * 6);
    const list = () =>
      Array.from({ length: Math.floor(random() * 30) }, () => `w${Math.floor(random() * kinds)}`);
    const a = list();
    const b = list();
    const changes = diffWords(a.join(" "), b.join("  "));
    assert.deepEqual(sides(changes), [plain(a.join(" ")), plain(b.join(" "))]);
    const removed = a.length - common(a, b);
    const expected = summarize([
      { kind: "removed", text: "x ".repeat(removed) },
      { kind: "added", text: "x ".repeat(b.length - common(a, b)) },
    ]);
    assert.equal(summarize(changes), expected, `${a.join(" ")} → ${b.join(" ")}`);
  }
});
