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
