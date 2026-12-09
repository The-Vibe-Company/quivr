import { test } from "node:test";
import assert from "node:assert/strict";
import { createFeed } from "../feed.mjs";

test("a cold feed page batches versions and uses single reads on an older engine", async () => {
  const params = new URLSearchParams({
    after: "2026-01-01T00:00:00Z", before: "2026-01-02T00:00:00Z",
  });
  const listed = ["two", "one"].map((id) => ({
    record_id: id, current_version_id: `v-${id}`, source: { corpus_id: "demo", namespace: "archive" },
  }));
  const version = (id) => ({
    version_id: `v-${id}`, accepted_at: "2026-01-01T12:00:00Z",
    manifest: { parts: [{ role: "title", content: { kind: "text", text: `Article ${id}` } }] },
  });
  for (const lookup of ["supported", "unsupported", "version-miss"]) {
    const calls = [];
    const feed = createFeed({
      corpus: "demo",
      upstream: async (path, method = "GET", body) => {
        calls.push(path.split("?")[0]);
        if (path.startsWith("/v0/records?")) return { status: 200, data: { items: listed } };
        if (path === "/v0/records/lookup") {
          assert.equal(method, "POST");
          if (lookup === "version-miss" && !body.items[0].version_id) {
            assert.deepEqual(body.items, [{ record_id: "two" }]);
            return { status: 200, data: { items: [{ index: 0, record: listed[0] }] } };
          }
          assert.deepEqual(body.items, [
            { record_id: "two", version_id: "v-two" },
            { record_id: "one", version_id: "v-one" },
          ]);
          if (lookup === "unsupported") return { status: 405, data: {} };
          return { status: 200, data: { items: [
            { index: 1, record: listed[1], version: version("one") },
            lookup === "version-miss"
              ? { index: 0, error: { code: "not_found", retryable: false } }
              : { index: 0, record: listed[0], version: version("two") },
          ] } };
        }
        return { status: 200, data: version(path.split("/")[3]) };
      },
    });

    assert.deepEqual((await feed.page(params)).items.map((item) => item.title), ["Article two", "Article one"]);
    const fallback = {
      supported: [],
      unsupported: ["/v0/records/two/versions/v-two", "/v0/records/one/versions/v-one"],
      "version-miss": ["/v0/records/lookup", "/v0/records/two/versions/v-two"],
    };
    assert.deepEqual(calls, ["/v0/records", "/v0/records/lookup", ...fallback[lookup]]);
  }
});

// /demo/feed/days: counts a minute old answer at once and are counted again
// behind, once; much older ones, or a corpus left, wait for a recount.
test("day counts are served stale while one recount runs, and dropped when the corpus is left", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.parse("2026-03-10T12:00:00Z") });
  let generation = 1;
  let hold = null;
  const asked = [];
  const feed = createFeed({
    corpus: "demo",
    upstream: async (path) => {
      assert.match(path, /^\/v0\/records\/count\?/);
      asked.push(path);
      if (hold) await hold;
      return { status: 200, data: { count: generation } };
    },
  });
  // Two days: the total, two days and what is older.
  const params = new URLSearchParams({
    bounds: ["2026-03-11T00:00:00Z", "2026-03-10T00:00:00Z", "2026-03-09T00:00:00Z"].join(","),
  });
  const counted = (n) => ({ total: n, days: [n, n], older: n });
  const days = async () => {
    const { as_of, ...rest } = await feed.days(params);
    return rest;
  };

  assert.deepEqual(await days(), counted(1));
  assert.equal(asked.length, 4);
  // Within the minute: the same counts, nothing asked.
  generation = 2;
  t.mock.timers.tick(59_000);
  assert.deepEqual(await days(), counted(1));
  assert.equal(asked.length, 4);

  // Past it: answered at once while the engine is held, counted again once.
  let release;
  hold = new Promise((resolve) => (release = resolve));
  t.mock.timers.tick(2_000);
  assert.deepEqual(await days(), counted(1));
  assert.deepEqual(await days(), counted(1));
  assert.equal(asked.length, 8);
  release();
  hold = null;
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(await days(), counted(2));
  assert.equal(asked.length, 8);

  // Ten minutes on, they are too old to show: the request waits for the recount.
  generation = 3;
  t.mock.timers.tick(10 * 60_000);
  assert.deepEqual(await days(), counted(3));
  assert.equal(asked.length, 12);

  // A corpus no longer read keeps nothing.
  generation = 4;
  feed.stop();
  assert.deepEqual(await days(), counted(4));
  assert.equal(asked.length, 16);
});
