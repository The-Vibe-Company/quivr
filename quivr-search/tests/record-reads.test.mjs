import assert from "node:assert/strict";
import test from "node:test";
import { createRecordReads } from "../record-reads.mjs";

test("the version LRU evicts old entries and record removal clears its remaining versions", () => {
  const records = createRecordReads();
  records.sources.set("archive", { corpus_id: "demo" });
  records.sources.set("retained", { corpus_id: "demo" });

  const retained = { version_id: "retained-version" };
  records.setVersion("retained", retained.version_id, retained);
  for (let i = 0; i < 4999; i++) {
    const id = `version-${i}`;
    records.setVersion("archive", id, { version_id: id });
  }

  // Keep the oldest entry hot, then exceed the 5,000-entry limit.
  assert.deepEqual(records.getVersion("retained", retained.version_id), retained);
  records.setVersion("archive", "latest", { version_id: "latest" });
  assert.equal(records.getVersion("archive", "version-0"), undefined);
  assert.equal(records.getVersion("archive", "version-1")?.version_id, "version-1");

  records.dropRecord("archive");
  for (let i = 0; i < 4999; i++) {
    assert.equal(records.getVersion("archive", `version-${i}`), undefined);
  }
  assert.equal(records.getVersion("archive", "latest"), undefined);
  assert.deepEqual(records.getVersion("retained", retained.version_id), retained);
});
