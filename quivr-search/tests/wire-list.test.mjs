import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { transformWithOxc } from "vite";

const source = readFileSync(new URL("../src/components/explorer/WireList.tsx", import.meta.url), "utf8");
let loads = 0;

async function loadWireList() {
  const { code } = await transformWithOxc(source, "WireList.tsx", { lang: "tsx" });
  const body = code.replace(/^import\s+[^;]+;$/gm, "");
  const stubs = `
    const memo = (fn) => fn;
    const useEffect = () => {};
    const useMemo = () => {};
    const useRef = (value) => ({ current: value });
    const useCallback = (fn) => fn;
    const partContentUrl = () => "";
    const loadRecord = () => Promise.resolve({});
    const _jsx = () => null;
    const _jsxs = () => null;
    const Fragment = null;
  `;
  const url = `data:text/javascript;base64,${Buffer.from(`${stubs}${body}\n// ${++loads}`).toString("base64")}`;
  return import(url);
}

const wire = await loadWireList();

const item = (record_id, metadata = {}, extra = {}) => ({
  record_id,
  version_id: `version-${record_id}`,
  namespace: "test",
  title: record_id,
  excerpt: "",
  metadata,
  ...extra,
});

test("byDate puts documents in date order, undated last, keeping ties as listed", () => {
  const items = [
    item("old", { "metadata.published_at": ["2024-01-01T00:00:00Z"] }),
    item("undated"),
    item("new", { "metadata.published_at": ["2026-05-02T00:00:00Z"] }),
    item("tie-a", {}, { received_at: "2026-05-01T00:00:00Z" }),
    item("tie-b", {}, { published_at: "2026-05-01T00:00:00Z" }),
    item("arrived", {}, { received_at: "2026-05-03T00:00:00Z" }),
    item("bad", { "metadata.published_at": ["not-a-date"] }),
    item("also-bad"),
  ];
  assert.deepEqual(
    wire.byDate(items).map((entry) => entry.record_id),
    ["arrived", "new", "tie-a", "tie-b", "old", "undated", "bad", "also-bad"],
  );
});

test("dateOf prefers the publication date in the metadata, then the item's own dates", () => {
  assert.equal(
    wire.dateOf(
      item(
        "preferred",
        { "metadata.published_at": ["2024-03-01T00:00:00Z"] },
        { published_at: "2020-01-01T00:00:00Z", received_at: "2019-01-01T00:00:00Z" },
      ),
    ),
    "2024-03-01T00:00:00Z",
  );
  assert.equal(
    wire.dateOf(item("published", {}, { published_at: "2020-01-01T00:00:00Z", received_at: "2019-01-01T00:00:00Z" })),
    "2020-01-01T00:00:00Z",
  );
});

test("dayLabel and timeLabel keep their French labels and reject invalid dates", () => {
  const year = new Date().getFullYear();
  assert.equal(wire.dayLabel("not-a-date"), "Sans date");
  assert.equal(wire.timeLabel("not-a-date"), "");
  assert.equal(wire.dayLabel(`${year}-12-22T09:41:00`), "22 décembre");
  assert.equal(wire.timeLabel(`${year}-12-22T09:41:00`), "09:41");
  assert.equal(wire.dayLabel(`${year - 1}-12-22T09:41:00`), `22 décembre ${year - 1}`);
});

test("dayLabel parses a date once instead of allocating another to find the current year", () => {
  const RealDate = globalThis.Date;
  let allocations = 0;
  class CountingDate extends RealDate {
    constructor(...args) {
      super(...args);
      allocations++;
    }
    static now() {
      return RealDate.now();
    }
    static parse(value) {
      return RealDate.parse(value);
    }
    static UTC(...args) {
      return RealDate.UTC(...args);
    }
  }
  globalThis.Date = CountingDate;
  try {
    wire.dayLabel("2026-05-02T09:41:00");
    wire.dayLabel("2024-05-02T09:41:00");
    assert.equal(allocations, 2, "one Date per label, none for the current year");
  } finally {
    globalThis.Date = RealDate;
  }
});

test("wireDays labels and reads the corpus once per row, then groups by day", () => {
  const items = [
    item("a", { "metadata.published_at": ["2026-05-02T09:41:00"] }),
    item("b", { "metadata.published_at": ["2026-05-02T08:00:00"] }),
    item("c", { "metadata.published_at": ["2026-05-01T10:00:00"] }),
  ];
  const seen = [];
  const days = wire.wireDays(items, true, (entry) => {
    seen.push(entry.record_id);
    return `corpus-${entry.record_id}`;
  });

  assert.deepEqual(seen, ["a", "b", "c"]);
  assert.equal(days.length, 2);
  assert.deepEqual(
    days.map((day) => day.rows.map((row) => row.item.record_id)),
    [["a", "b"], ["c"]],
  );
  assert.equal(days[0].rows[0].corpus, "corpus-a");
  assert.equal(days[0].rows[0].at, "2026-05-02T09:41:00");
  assert.equal(days[0].rows[0].date, "", "a day-grouped row has no short date to show");
  assert.equal(days[0].rows[0].time, wire.timeLabel("2026-05-02T09:41:00"));

  const ranked = wire.wireDays(items, false, () => "");
  assert.equal(ranked.length, 1);
  assert.equal(ranked[0].label, "Les plus pertinents d’abord");
  assert.deepEqual(
    ranked[0].rows.map((row) => row.item.record_id),
    ["a", "b", "c"],
  );
  assert.equal(
    ranked[0].rows[0].date,
    new Intl.DateTimeFormat("fr-FR", { day: "2-digit", month: "2-digit" }).format(new Date("2026-05-02T09:41:00")),
  );
});

test("wireDays assigns stable day-occurrence IDs independent of group index when a newer day is prepended", () => {
  const base = [
    item("a", { "metadata.published_at": ["2026-05-02T09:41:00"] }),
    item("b", { "metadata.published_at": ["2026-05-01T10:00:00"] }),
  ];
  const withNewerDay = [
    item("z", { "metadata.published_at": ["2026-05-03T11:00:00"] }),
    ...base,
  ];
  const beforeIds = wire.wireDays(base, true, () => "").map((day) => day.id);
  const afterIds = wire.wireDays(withNewerDay, true, () => "").map((day) => day.id);
  assert.deepEqual(beforeIds, ["2026-05-02", "2026-05-01"]);
  assert.deepEqual(afterIds, ["2026-05-03", "2026-05-02", "2026-05-01"]);

  // Non-contiguous duplicate day keys still receive unique IDs without shifting earlier days.
  const nonContiguous = [
    item("a", { "metadata.published_at": ["2026-05-02T09:41:00"] }),
    item("b", { "metadata.published_at": ["2026-05-01T10:00:00"] }),
    item("c", { "metadata.published_at": ["2026-05-02T08:00:00"] }),
  ];
  assert.deepEqual(
    wire.wireDays(nonContiguous, true, () => "").map((day) => day.id),
    ["2026-05-02", "2026-05-01", "2026-05-02#1"],
  );
});
