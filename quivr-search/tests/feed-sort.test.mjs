import { test } from "node:test";
import assert from "node:assert/strict";
import { newestFirst } from "../src/lib/feed.ts";

const order = (items) => [...items].sort(newestFirst).map((item) => item.record_id);

test("newestFirst orders RFC 3339 UTC timestamps newest first, falling back to published_at", () => {
  const items = [
    { record_id: "morning", received_at: "2026-03-10T08:00:00.000Z" },
    { record_id: "newest", received_at: "2026-03-10T09:00:00.000Z" },
    { record_id: "published-only", published_at: "2026-03-10T07:00:00.000Z" },
    { record_id: "yesterday", received_at: "2026-03-09T23:59:59.999Z" },
    { record_id: "same-morning", published_at: "2026-03-10T08:00:00.000Z" },
    { record_id: "published-wins", received_at: "", published_at: "2026-03-10T10:00:00.000Z" },
  ];

  assert.deepEqual(order(items), [
    "published-wins",
    "newest",
    "morning",
    "same-morning",
    "published-only",
    "yesterday",
  ]);
});

test("newestFirst sorts undated items last and breaks equal keys by record id", () => {
  const items = [
    { record_id: "undated-2" },
    { record_id: "undated-1" },
    { record_id: "dated", received_at: "2026-03-10T08:00:00.000Z" },
    { record_id: "r0010", received_at: "2026-03-10T08:00:00.000Z" },
    { record_id: "r0001", received_at: "2026-03-10T08:00:00.000Z" },
    { record_id: "r0000a", received_at: "2026-03-10T08:00:00.000Z" },
  ];

  assert.deepEqual(order(items), [
    "dated",
    "r0000a",
    "r0001",
    "r0010",
    "undated-1",
    "undated-2",
  ]);
  assert.equal(newestFirst(items[0], items[0]), 0);
  assert.equal(newestFirst(items[0], items[1]), -newestFirst(items[1], items[0]));
});
