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
  for (const supported of [true, false]) {
    const calls = [];
    const feed = createFeed({
      corpus: "demo",
      upstream: async (path, method = "GET", body) => {
        calls.push(path.split("?")[0]);
        if (path.startsWith("/v0/records?")) return { status: 200, data: { items: listed } };
        if (path === "/v0/records/lookup") {
          assert.equal(method, "POST");
          assert.deepEqual(body.items, [
            { record_id: "two", version_id: "v-two" },
            { record_id: "one", version_id: "v-one" },
          ]);
          if (!supported) return { status: 405, data: {} };
          return { status: 200, data: { items: [
            { index: 1, record: listed[1], version: version("one") },
            { index: 0, record: listed[0], version: version("two") },
          ] } };
        }
        return { status: 200, data: version(path.split("/")[3]) };
      },
    });

    assert.deepEqual((await feed.page(params)).items.map((item) => item.title), ["Article two", "Article one"]);
    assert.deepEqual(calls, ["/v0/records", "/v0/records/lookup", ...(supported ? [] : [
      "/v0/records/two/versions/v-two", "/v0/records/one/versions/v-one",
    ])]);
  }
});
