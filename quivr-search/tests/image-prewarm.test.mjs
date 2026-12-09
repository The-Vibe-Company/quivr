import assert from "node:assert/strict";
import test from "node:test";
import { createPrewarmer, neighborIndices, saveData } from "../src/components/images/prewarm.ts";

/** A stand-in for new Image(): records the URL it loads and whether it was cancelled. */
function fakeImages() {
  const made = [];
  const create = () => {
    const image = {
      src: "",
      onload: null,
      onerror: null,
      cancelled: false,
      removeAttribute(name) {
        if (name === "src") {
          this.src = "";
          this.cancelled = true;
        }
      },
    };
    made.push(image);
    return image;
  };
  return { made, create };
}

test("neighborIndices warms the next image first, then the previous, within the list", () => {
  assert.deepEqual(neighborIndices(2, 5), [3, 1]);
  assert.deepEqual(neighborIndices(0, 5), [1]);
  assert.deepEqual(neighborIndices(4, 5), [3]);
  assert.deepEqual(neighborIndices(0, 1), []);
  assert.deepEqual(neighborIndices(3, 0), []);
  assert.deepEqual(neighborIndices(7, 5), []);
  assert.deepEqual(neighborIndices(2, 5, 2), [3, 1, 4, 0]);
});

test("the prewarmer loads each neighbor once, at low priority", () => {
  const { made, create } = fakeImages();
  const warm = createPrewarmer({ create });
  warm.sync(["/b", "/a"]);
  assert.deepEqual(made.map((image) => image.src), ["/b", "/a"]);
  assert.ok(made.every((image) => image.fetchPriority === "low" && image.decoding === "async"));
  warm.sync(["/b", "/a"]);
  assert.equal(made.length, 2, "a load still running is not started again");
  made[0].onload();
  assert.equal(warm.warmed("/b"), true);
  assert.deepEqual(warm.pending(), ["/a"]);
  warm.sync(["/b"]);
  assert.equal(made.length, 2, "a warmed URL is not fetched again");
});

test("moving on cancels the loads no longer wanted, but keeps the image now shown", () => {
  const { made, create } = fakeImages();
  const warm = createPrewarmer({ create });
  warm.sync(["/2", "/0"]);
  // The viewer moves to /2: its neighbors are /3 and /1, and /2 is now shown.
  warm.sync(["/3", "/1"], ["/2"]);
  assert.equal(made[0].cancelled, false, "the image now shown keeps loading");
  assert.equal(made[1].cancelled, true, "the image left behind is cancelled");
  assert.equal(made[1].onload, null, "a cancelled image reports nothing");
  assert.deepEqual(made.slice(2).map((image) => image.src), ["/3", "/1"]);
  assert.deepEqual(warm.pending().sort(), ["/1", "/2", "/3"]);
  // Once /2 is neither wanted nor shown, it is cancelled too.
  warm.sync(["/3", "/1"]);
  assert.equal(made[0].cancelled, true);
  assert.equal(warm.warmed("/2"), false);
});

test("dispose cancels everything still loading; a failed load is not remembered", () => {
  const { made, create } = fakeImages();
  const warm = createPrewarmer({ create });
  warm.sync(["/a", "/b"]);
  made[0].onerror();
  assert.equal(warm.warmed("/a"), false);
  warm.dispose();
  assert.deepEqual(warm.pending(), []);
  assert.equal(made[1].cancelled, true);
  // Still usable after dispose (React's strict mode re-runs effects).
  warm.sync(["/a"]);
  assert.equal(made.length, 3);
});

test("the prewarmer remembers only the last few URLs", () => {
  const { made, create } = fakeImages();
  const warm = createPrewarmer({ create, limit: 2 });
  for (const url of ["/1", "/2", "/3"]) {
    warm.sync([url]);
    made.at(-1).onload();
  }
  assert.equal(warm.warmed("/1"), false);
  assert.equal(warm.warmed("/2"), true);
  assert.equal(warm.warmed("/3"), true);
  // Revisiting /2 keeps it fresh; /3 is then the oldest.
  warm.sync(["/2"]);
  warm.sync(["/4"]);
  made.at(-1).onload();
  assert.equal(warm.warmed("/2"), true);
  assert.equal(warm.warmed("/3"), false);
});

test("saveData reads the reader's data-saver preference", () => {
  assert.equal(saveData({ connection: { saveData: true } }), true);
  assert.equal(saveData({ connection: { saveData: false } }), false);
  assert.equal(saveData({}), false);
  assert.equal(saveData(undefined), false);
});
