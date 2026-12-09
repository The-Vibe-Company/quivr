import assert from "node:assert/strict";
import test from "node:test";
import {
  clampSeek,
  EDITABLE_SELECTOR,
  KEY_SKIP_MS,
  keyTarget,
  playerKeyAction,
  scrubPosition,
  transcriptRows,
  visibleRows,
} from "../src/components/audio/playerControls.ts";
import { speakerTone } from "../src/lib/audio.ts";

test("Space and K play or pause, except on a button, which keeps its own Space", () => {
  assert.deepEqual(playerKeyAction({ key: " " }), { kind: "toggle" });
  assert.deepEqual(playerKeyAction({ key: "k" }), { kind: "toggle" });
  assert.deepEqual(playerKeyAction({ key: "K" }), { kind: "toggle" });
  assert.equal(playerKeyAction({ key: " ", button: true }), null);
});

test("← and → step 5 s back and forward, on buttons and the scrub bar alike", () => {
  assert.equal(KEY_SKIP_MS, 5_000);
  assert.deepEqual(playerKeyAction({ key: "ArrowLeft" }), { kind: "skip", deltaMs: -5_000 });
  assert.deepEqual(playerKeyAction({ key: "ArrowRight", button: true }), { kind: "skip", deltaMs: 5_000 });
});

test("fields and modified keys are never hijacked", () => {
  for (const key of [" ", "k", "ArrowLeft", "ArrowRight"]) {
    assert.equal(playerKeyAction({ key, editable: true }), null, key);
    assert.equal(playerKeyAction({ key, altKey: true }), null, key);
    assert.equal(playerKeyAction({ key, ctrlKey: true }), null, key);
    assert.equal(playerKeyAction({ key, metaKey: true }), null, key);
  }
  assert.equal(playerKeyAction({ key: "ArrowUp" }), null);
  assert.equal(playerKeyAction({ key: "Enter" }), null);
});

test("keyTarget reads editable fields and buttons through closest()", () => {
  const node = (matches) => ({ closest: (selector) => (matches.includes(selector) ? {} : null) });
  assert.deepEqual(keyTarget(node([EDITABLE_SELECTOR])), { editable: true, button: false });
  assert.deepEqual(keyTarget(node(["button"])), { editable: false, button: true });
  assert.deepEqual(keyTarget(node([])), { editable: false, button: false });
  assert.deepEqual(keyTarget(null), { editable: false, button: false });
  assert.deepEqual(keyTarget({}), { editable: false, button: false });
  for (const field of ["input", "select", "textarea", "[contenteditable]"]) assert.ok(EDITABLE_SELECTOR.includes(field), field);
});

test("scrubPosition maps a pointer to the recording, clamped to either end", () => {
  const box = { left: 100, width: 200 };
  assert.equal(scrubPosition(200, box, 60_000), 30_000);
  assert.equal(scrubPosition(50, box, 60_000), 0);
  assert.equal(scrubPosition(900, box, 60_000), 60_000);
  assert.equal(scrubPosition(200, { left: 0, width: 0 }, 60_000), 0);
  assert.equal(scrubPosition(200, box, 0), 0);
});

test("clampSeek keeps a seek inside the recording, short of its very end", () => {
  assert.equal(clampSeek(-5_000, 60_000), 0);
  assert.equal(clampSeek(30_000, 60_000), 30_000);
  assert.equal(clampSeek(90_000, 60_000), 59_950);
  assert.equal(clampSeek(90_000), 90_000);
  assert.equal(clampSeek(Number.NaN, 60_000), 0);
});

const turns = [
  { start_ms: 0, end_ms: 4_000, text: "Bonjour.", speaker: "speaker_0" },
  { start_ms: 4_000, end_ms: 8_000, text: "Suite.", speaker: "speaker_0" },
  { start_ms: 8_000, end_ms: 12_000, text: "Réponse.", speaker: "speaker_1" },
  { start_ms: 12_000, end_ms: 16_000, text: "Sans voix." },
  { start_ms: 16_000, end_ms: 20_000, text: "Retour.", speaker: "speaker_0" },
];
const speakers = ["speaker_0", "speaker_1"];

test("transcriptRows works out each row's tone, turn and match once", () => {
  const rows = transcriptRows(turns, speakers, { start_ms: 9_000, end_ms: 13_000 });
  assert.deepEqual(rows.map((row) => row.index), [0, 1, 2, 3, 4]);
  assert.deepEqual(rows.map((row) => row.turn), [true, false, true, false, true]);
  assert.deepEqual(rows.map((row) => row.matched), [false, false, true, true, false]);
  // The same colours as speakerTone, so the scrub bar and the transcript agree.
  for (const row of rows) {
    const speaker = turns[row.index].speaker;
    assert.equal(row.tone, speaker ? speakerTone(speakers, speaker) : 0);
  }
  assert.deepEqual(transcriptRows(turns, speakers).map((row) => row.matched), [false, false, false, false, false]);
  assert.deepEqual(transcriptRows([], speakers), []);
});

test("visibleRows lists every row, or one speaker's turns, keeping each row's place", () => {
  const rows = transcriptRows(turns, speakers);
  assert.equal(visibleRows(rows, turns, null), rows);
  assert.deepEqual(visibleRows(rows, turns, "speaker_0").map((row) => row.index), [0, 1, 4]);
  // A turn keeps the "new speaker" mark it has in the full transcript.
  assert.deepEqual(visibleRows(rows, turns, "speaker_0").map((row) => row.turn), [true, false, true]);
  assert.deepEqual(visibleRows(rows, turns, "nobody"), []);
});
