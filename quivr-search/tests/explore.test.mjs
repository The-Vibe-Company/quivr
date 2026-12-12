import assert from "node:assert/strict";
import test from "node:test";
import {
  createExplorer,
  createHistory,
  FROM_SEARCH_CACHE,
  MAX_BLOB_METADATA,
  MAX_SEARCH_CACHE,
  READ_TIMEOUT_MS,
  SEARCH_CACHE_TTL_MS,
  SEARCH_TIMEOUT_MS,
} from "../explore.mjs";
import { corporaPicker } from "../views.mjs";
import { createRecordReads } from "../record-reads.mjs";

// How the Explorer counts a date (THE-1184): the step of its histogram and
// the filters each count keeps, against a fake engine that answers each
// interval with the buckets given.
const date = { name: "metadata.published_at", type: "datetime" };
const language = { name: "metadata.language", type: "string" };

test("Explorer forwards allowlisted profiles on searches and the image metadata fallback", async () => {
  const searches = [];
  const explorer = createExplorer({
    upstream: async (path, method, body) => {
      if (path === "/v0/search" && method === "POST") {
        searches.push(body);
        if (body.filter?.modalities?.includes("image"))
          return { status: 422, data: { code: "modality_filter_unavailable" } };
        if (searches[0].filter?.modalities?.includes("image") && body.mode !== "lexical")
          return { status: 503, data: { code: "model_unavailable" } };
      }
      return { status: 200, data: { items: [], name: "Example corpus" } };
    },
    picked: async () => ["corpus_a"],
    demo: () => "corpus_a",
  });

  for (const modality of ["all", "image", "text"]) {
    for (const profile of ["fast", "deep", "default"]) {
      searches.length = 0;
      const page = await explorer.page(new URLSearchParams({ q: "harbour", modality, profile }));
      assert.deepEqual(searches.map((body) => body.profile), modality === "image" ? [profile, profile, profile] : [profile],
        `${modality}: ${profile}`);
      if (modality === "image") {
        assert.equal(page.fallback, "source_type_metadata");
        assert.equal(searches[2].mode, "lexical");
      }
    }
  }

  for (const [idx, raw] of ["profile=typo", "profile=deep%20", "profile=deep&profile=fast"].entries()) {
    searches.length = 0;
    await explorer.page(new URLSearchParams(`q=harbour-${idx}&${raw}`));
    assert.equal(searches.length, 1, raw);
    assert.equal(Object.hasOwn(searches[0], "profile"), false, raw);
  }

  searches.length = 0;
  await explorer.page(new URLSearchParams({ q: " ", profile: "deep" }));
  assert.deepEqual(searches, []);
});

// The facade owns relaying the engine's marker, including an empty result,
// and translating a remaining vector refusal without calling it invalid input.
test("Explorer search preserves degradation and explains unsupported_search", async () => {
  for (const response of [
    { status: 200, data: { items: [], retrieval_profile: { name: "default", version: "v", degraded: [{ reason: "vectors_unavailable", corpus_ids: ["corpus_a"] }] } } },
    { status: 200, data: { items: [], retrieval_profile: { name: "default", version: "v" } } },
    { status: 422, data: { code: "unsupported_search" } },
  ]) {
    const explorer = createExplorer({
      upstream: async (path) => path === "/v0/search" ? response : { status: 200, data: { name: "Example corpus" } },
      picked: async () => ["corpus_a"],
      demo: () => "corpus_a",
    });
    if (response.status === 422) {
      await assert.rejects(explorer.page(new URLSearchParams({ q: "harbour" })), (error) =>
        error.code === "unsupported_search" && error.message === "La recherche par sens est indisponible. Réessayez par mots-clés.");
    } else {
      const page = await explorer.page(new URLSearchParams({ q: "harbour" }));
      assert.deepEqual(page.retrieval_profile, response.data.retrieval_profile);
      assert.deepEqual(page.items, []);
    }
  }
});

// A corpus mid-rebuild may lack a query encoder: the facade retries once by
// keywords and marks the answer degraded; other refusals are not retried.
test("Explorer search falls back to lexical once on model_unavailable", async () => {
  const filter = { field: language.name, any_of: ["en"] };
  const run = (answers) => {
    const searches = [];
    const explorer = createExplorer({
      upstream: async (path, _method, body, timeout, signal) => {
        if (path === "/v0/search") {
          searches.push({ body, timeout, signal });
          return answers[searches.length - 1];
        }
        if (path.startsWith("/v0/records/")) return { status: 200, data: { source: { corpus_id: "corpus_a" } } };
        return { status: 200, data: { name: "Example corpus", schema: { fields: [language] } } };
      },
      picked: async () => ["corpus_a", "corpus_b"],
      demo: () => "corpus_a",
      history: { note() {}, of: () => [] },
    });
    return { searches, explorer };
  };
  const unavailable = { status: 503, data: { code: "model_unavailable" } };
  const lexical = { status: 200, data: { items: [{ record_id: "rec-1", version_id: "ver-1", rank: 1 }], retrieval_profile: { name: "default", version: "v" }, excluded_corpora: [{ corpus_id: "corpus_b", fields: [language.name] }] } };
  const params = new URLSearchParams({ q: "harbour", profile: "deep", metadata: JSON.stringify([filter]) });
  const signal = new AbortController().signal;

  const ok = run([unavailable, lexical]);
  const page = await ok.explorer.page(params, signal);
  assert.equal(ok.searches.length, 2);
  assert.equal(ok.searches[0].body.mode, undefined);
  assert.deepEqual(ok.searches[1].body, { ...ok.searches[0].body, mode: "lexical" });
  assert.equal(ok.searches[1].body.query, "harbour");
  assert.equal(ok.searches[1].body.profile, "deep");
  assert.deepEqual(ok.searches[1].body.corpus_ids, ["corpus_a", "corpus_b"]);
  assert.deepEqual(ok.searches[1].body.filter, { metadata: [filter] });
  assert.equal(ok.searches[1].signal.aborted, false);
  assert.ok(ok.searches[0].timeout > 34000 && ok.searches[0].timeout <= 35000);
  assert.ok(ok.searches[1].timeout > 34000 && ok.searches[1].timeout <= 35000);
  assert.deepEqual(page.items.map((i) => i.record_id ?? i.record?.record_id), ["rec-1"]);
  // A corpus the filter excluded was not searched, so it is not marked degraded.
  assert.deepEqual(page.retrieval_profile.degraded, [{ reason: "vectors_unavailable", corpus_ids: ["corpus_a"] }]);

  for (const answers of [[unavailable, unavailable], [{ status: 503, data: { code: "search_unavailable" } }], [{ status: 422, data: { code: "unsupported_search" } }]]) {
    const failing = run(answers);
    await assert.rejects(failing.explorer.page(new URLSearchParams({ q: "harbour" })), (error) =>
      error.status === answers.at(-1).status && (error.status !== 422 || error.code === "unsupported_search"));
    assert.equal(failing.searches.length, answers.length, JSON.stringify(answers));
  }
});

// Exercise the facade with raw engine answers. It selects the histogram,
// filters and batches; the fixture only supplies schema and interval buckets.
async function counted(field, predicates, buckets, window) {
  const sent = [];
  const explorer = createExplorer({
    upstream: async (path, method, body) => {
      if (path !== "/v0/facets")
        return { status: 200, data: { effective_retrieval: { fields: [
          { name: "issued_at", type: "datetime", roles: ["filter"], source_pointer: "/issued_at" },
        ] } } };
      sent.push(body);
      return { status: 200, data: {
        items: body.fields.map((f) => ({ field: f.field, buckets: buckets[f.interval] || [] })),
      } };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
  });
  const params = { field, metadata: JSON.stringify(predicates), ...(window ? { window: `${window.gte},${window.lte}` } : {}) };
  const out = await explorer.facets(new URLSearchParams(params));
  // Another facet keeps the selected date but leaves its own predicate out.
  if (predicates.length) await explorer.facets(new URLSearchParams({ ...params, field: language.name }));
  const histogram = out.fields.find((f) => f.field === field);
  const requests = (name) => sent
    .filter((b) => b.fields.some((f) => f.field === name))
    .map((b) => [b.fields.find((f) => f.field === name).interval, b.filter?.metadata || []]);
  return {
    interval: histogram.interval,
    values: histogram.values.map((v) => `${v.value} ${v.count}`),
    asked: requests(field),
    languageAsked: requests(language.name),
    ...(out.total === undefined ? {} : { total: out.total }),
  };
}

// Requests for distinct counts may start in either order; membership matters.
function sameCounts(actual, want, name) {
  const { asked, languageAsked, ...result } = actual;
  const { asked: expected, languageAsked: other = [], ...output } = want;
  const order = (requests) => requests.toSorted((a, b) => JSON.stringify(a).localeCompare(JSON.stringify(b)));
  assert.deepEqual(result, output, name);
  assert.deepEqual(order(asked), order(expected), `${name}: date requests`);
  assert.deepEqual(languageAsked, other, `${name}: language requests`);
}

const at = (value, count = 1) => ({ value, count });
// n months from January of a year, the i-th counting i + 1 documents.
const months = (first, n) =>
  Array.from({ length: n }, (_, i) => {
    const d = new Date(Date.UTC(first, i, 1));
    return at(d.toISOString().replace(".000", ""), i + 1);
  });
const en = { field: language.name, any_of: ["en"] };

test("a date's histogram steps by the period picked, or by the span of its documents", async () => {
  const year = { field: "issued_at", gte: "2026-01-01T00:00:00.000Z", lte: "2026-12-31T23:59:59.999Z" };
  const day = { field: "issued_at", gte: "2026-10-05T00:00:00.000Z", lte: "2026-10-05T23:59:59.999Z" };
  const month = { field: "issued_at", gte: "2026-10-01T00:00:00.000Z", lte: "2026-10-31T23:59:59.999Z" };
  const cases = [
    {
      name: "unpicked, within two months: counted again by day",
      predicates: [],
      buckets: { month: months(2026, 2), day: [at("2026-01-03T00:00:00Z"), at("2026-02-09T00:00:00Z")] },
      want: { interval: "day", values: ["2026-01-03 1", "2026-02-09 1"], asked: [["month", []], ["day", []]] },
    },
    {
      name: "unpicked, a few years: by month",
      predicates: [],
      buckets: { month: months(2024, 30) },
      want: { interval: "month", values: months(2024, 30).map((b) => `${b.value.slice(0, 7)} ${b.count}`), asked: [["month", []]] },
    },
    {
      name: "unpicked, over three years: the months summed by year",
      predicates: [],
      buckets: { month: months(2020, 60) },
      want: { interval: "year", values: ["2020 78", "2021 222", "2022 366", "2023 510", "2024 654"], asked: [["month", []]] },
    },
    {
      name: "unpicked, months cut at the engine's bound: counted again by year",
      predicates: [],
      buckets: { month: months(2000, 100), year: [at("2000-01-01T00:00:00Z"), at("2008-01-01T00:00:00Z")] },
      want: { interval: "year", values: ["2000 1", "2008 1"], asked: [["month", []], ["year", []]] },
    },
    {
      name: "a year picked: its months, under its own filter",
      predicates: [en, year],
      buckets: { month: [at("2026-03-01T00:00:00Z")] },
      want: {
        interval: "month", values: ["2026-03 1"],
        asked: [["month", [en, year]]], languageAsked: [[undefined, [year]]],
      },
    },
    {
      name: "a day picked: the days of its month, the other facets under the day",
      predicates: [day],
      buckets: { day: [at("2026-10-05T00:00:00Z"), at("2026-10-20T00:00:00Z")] },
      want: {
        interval: "day", values: ["2026-10-05 1", "2026-10-20 1"],
        asked: [["day", [month]]], languageAsked: [[undefined, [day]]],
      },
    },
  ];
  for (const c of cases) sameCounts(await counted("issued_at", c.predicates, c.buckets), c.want, c.name);
});

// The timeline (THE-1204) draws the documents around the range it picks: it
// leaves the range out, keeps the span it shows, and counts the documents
// every filter keeps.
test("the timeline counts outside its range, within its window, and totals what every filter keeps", async () => {
  const range = { field: date.name, gte: "2026-10-03T00:00:00.000Z", lte: "2026-10-04T23:59:59.999Z" };
  const window = { gte: "2026-09-20T00:00:00.000Z", lte: "2026-10-10T23:59:59.999Z" };
  const days = { day: [at("2026-10-01T00:00:00Z", 2), at("2026-10-03T00:00:00Z", 3)] };
  const cases = [
    {
      name: "nothing picked: its months, refined to days, and their sum as the total",
      predicates: [],
      buckets: { month: [at("2026-10-01T00:00:00Z", 5)], ...days },
      want: { interval: "day", values: ["2026-10-01 2", "2026-10-03 3"], asked: [["month", []], ["day", []]], total: 5 },
    },
    {
      name: "a range picked: counted without it, the total from its years under every filter",
      predicates: [en, range],
      buckets: { month: [at("2026-10-01T00:00:00Z", 5)], year: [at("2026-01-01T00:00:00Z", 3)], ...days },
      want: {
        interval: "day", values: ["2026-10-01 2", "2026-10-03 3"], total: 3,
        asked: [["month", [en]], ["year", [en, range]], ["day", [en]]],
        languageAsked: [[undefined, [range]]],
      },
    },
    {
      name: "a window shown: counted within it, by the step its length asks",
      predicates: [range], window,
      buckets: { year: [at("2026-01-01T00:00:00Z", 3)], ...days },
      want: {
        interval: "day", values: ["2026-10-01 2", "2026-10-03 3"], total: 3,
        asked: [["day", [{ field: date.name, ...window }]], ["year", [range]]],
        languageAsked: [[undefined, [range]]],
      },
    },
  ];
  for (const c of cases) sameCounts(await counted(date.name, c.predicates, c.buckets, c.window), c.want, c.name);
});

test("a corpus's own fields are counted apart, at most 16 at a time, and only the common count names exclusions", async () => {
  const own = Array.from({ length: 20 }, (_, i) => ({ name: `f${i}`, type: "string", roles: ["filter"], source_pointer: `/f${i}` }));
  const sent = [];
  const explorer = createExplorer({
    upstream: async (path, method, body) => {
      if (path !== "/v0/facets") return { status: 200, data: { effective_retrieval: { fields: own } } };
      sent.push(body.fields.map((f) => f.field));
      // A field the corpus's index does not serve yet excludes it.
      const missing = body.fields.some((f) => f.field === "f19");
      return { status: 200, data: {
        items: body.fields.map((f) => ({ field: f.field, buckets: missing || f.interval ? [] : [at("x", 3)] })),
        ...(missing ? { excluded_corpora: [{ corpus_id: "c1", fields: ["f19"] }] } : {}),
      } };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
  });
  const out = await explorer.facets(new URLSearchParams());
  const common = sent.filter((names) => names.some((name) => name.startsWith("metadata.")));
  assert.equal(common.length, 1);
  assert.ok(common[0].every((name) => name.startsWith("metadata.")), "common and own fields counted apart");
  const batches = sent.filter((names) => !names.some((name) => name.startsWith("metadata.")));
  assert.ok(batches.every((names) => names.length <= 16), JSON.stringify(batches));
  assert.deepEqual(batches.flat().toSorted(), own.map((f) => f.name).toSorted(), "each own field counted once");
  assert.equal(out.excluded_corpora, undefined);
  assert.deepEqual(out.fields.find((f) => f.field === language.name).values, [{ value: "x", count: 3 }]);
});

test("an explicit common facet honors a single corpus's field type", async () => {
  const explorer = createExplorer({
    upstream: async (path) => path === "/v0/corpora/c1"
      ? { status: 200, data: { effective_retrieval: { fields: [{
        name: "metadata.language", type: "string_array", roles: ["filter"], source_pointer: "/languages",
      }] } } }
      : { status: 200, data: { items: [{ field: "metadata.language", buckets: [at("fr", 3)] }] } },
    picked: async () => ["c1"],
    demo: () => "c1",
  });
  const answer = await explorer.facets(new URLSearchParams({ field: "metadata.language", accuracy: "fast" }));
  assert.deepEqual(answer.fields, [{
    field: "metadata.language", type: "string_array", values: [{ value: "fr", count: 3 }],
  }]);
});

// The browser asks one field at a time (THE-1387). A fast count may come from
// the engine's stored counts or a sample: the facade relays how, the oldest
// date for stored counts and any estimate as approximate, and asks the
// engine for that field alone.
test("one field is counted alone, once, fast when asked, and says how its counts were made", async () => {
  const sent = [];
  // The timeline's counts are dated apart: the earliest instant dates them,
  // though its text sorts after a later one's.
  const answers = [
    { as_of: "2026-10-09T05:00:00Z" },
    { as_of: "2026-10-09T04:00:00.500Z", approximate: true, sample_fraction: 0.05 },
    { as_of: "2026-10-09T04:00:00Z" },
  ];
  const explorer = createExplorer({
    upstream: async (path, method, body) => {
      if (path !== "/v0/facets")
        return { status: 200, data: { name: "Example corpus", effective_retrieval: { fields: [{ name: "desk", type: "string", roles: ["filter"], source_pointer: "/desk" }] } } };
      sent.push(body);
      const marker = answers[sent.length - 1] || {};
      return { status: 200, data: { items: body.fields.map((f) => ({ field: f.field, buckets: f.interval ? [at("2026-10-01T00:00:00Z", 4)] : [at("fr", 3)] })), ...marker } };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
  });
  const ask = (params) => explorer.facets(new URLSearchParams(params));
  const one = await ask({ field: "metadata.language", accuracy: "fast" });
  assert.deepEqual(sent.map((b) => [b.fields.map((f) => f.field), b.accuracy]), [[["metadata.language"], "fast"]]);
  assert.deepEqual(one, { fields: [{ field: "metadata.language", type: "string", values: [at("fr", 3)] }], as_of: "2026-10-09T05:00:00Z" });
  // The timeline also totals its documents; a range picked counts the total apart.
  const range = [{ field: date.name, gte: "2026-10-01T00:00:00.000Z", lte: "2026-10-01T23:59:59.999Z" }];
  const timeline = await ask({ field: date.name, accuracy: "fast", metadata: JSON.stringify(range) });
  assert.ok(sent.slice(1).every((b) => b.fields.length === 1 && b.fields[0].field === date.name && b.accuracy === "fast"));
  assert.deepEqual([timeline.total, timeline.as_of, timeline.approximate], [4, "2026-10-09T04:00:00Z", true]);
  // A field asked alone names the corpora its count excluded.
  const excluded = [{ corpus_id: "c1", fields: ["desk"] }];
  const lone = createExplorer({
    upstream: async (path, method, body) =>
      path === "/v0/facets"
        ? { status: 200, data: { items: body.fields.map((f) => ({ field: f.field, buckets: [] })), excluded_corpora: excluded } }
        : { status: 200, data: { name: "Example corpus", effective_retrieval: { fields: [{ name: "desk", type: "string", roles: ["filter"], source_pointer: "/desk" }] } } },
    picked: async () => ["c1"],
    demo: () => "c1",
  });
  assert.deepEqual((await lone.facets(new URLSearchParams({ field: "desk" }))).excluded_corpora, excluded);
  // Exact counts carry no marker and send none.
  const exact = await ask({ field: "metadata.language" });
  assert.equal(sent.at(-1).accuracy, undefined);
  assert.deepEqual([exact.as_of, exact.approximate], [undefined, undefined]);
  // A deployment may make fast the default; a request's own accuracy still wins, and anything but "fast" stays exact.
  const accuracies = async (facetAccuracy, params) => {
    const asked = [];
    const configured = createExplorer({
      upstream: async (path, method, body) => {
        if (path !== "/v0/facets") return { status: 200, data: { name: "Example corpus", effective_retrieval: { fields: [] } } };
        asked.push(body.accuracy);
        return { status: 200, data: { items: body.fields.map((f) => ({ field: f.field, buckets: [at("fr", 3)] })) } };
      },
      picked: async () => ["c1"],
      demo: () => "c1",
      facetAccuracy,
    });
    await configured.facets(new URLSearchParams({ field: "metadata.language", ...params }));
    return asked;
  };
  assert.deepEqual(await accuracies("fast", {}), ["fast"]);
  assert.deepEqual(await accuracies("fast", { accuracy: "exact" }), [undefined]);
  for (const configured of [undefined, "", "exact", "approximate"])
    assert.deepEqual(await accuracies(configured, {}), [undefined], String(configured));
  // A corpus's own field is counted once too.
  const before = sent.length;
  await ask({ field: "desk" });
  assert.deepEqual(sent.slice(before).map((b) => b.fields.map((f) => f.field)), [["desk"]]);
  for (const params of [{ field: "metadata.unknown" }, { field: "metadata.language", accuracy: "approximate" }])
    await assert.rejects(ask(params), (error) => error.status === 422, JSON.stringify(params));
});

test("facets send native modality alongside explicit predicates and retry on older engines", async () => {
  const sent = [];
  let legacy = false;
  const explorer = createExplorer({
    upstream: async (path, method, body) => {
      if (path !== "/v0/facets") return { status: 200, data: { name: "Example corpus", effective_retrieval: { fields: [] } } };
      sent.push([body.modality, body.filter?.metadata || []]);
      if (legacy && body.modality) return { status: 422, data: { code: "invalid_schema" } };
      return { status: 200, data: { items: body.fields.map((f) => ({ field: f.field, buckets: [at("fr", 2)] })) } };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
  });
  const ask = (params) => explorer.facets(new URLSearchParams({ field: language.name, accuracy: "fast", ...params }));
  const texts = { field: "metadata.source_type", any_of: ["news_item", "rss", "document", "mail", "social", "text", "article", "web"] };
  const picked = { field: "metadata.source_type", any_of: ["rss"] };
  const desk = { field: "desk", any_of: ["economy"] };

  await ask({ modality: "text" });
  await ask({ modality: "text", metadata: JSON.stringify([desk]) });
  await ask({ modality: "text", metadata: JSON.stringify([picked]) });
  await ask({});
  await ask({ modality: "all", metadata: JSON.stringify([desk]) });
  assert.deepEqual(sent, [["text", []], ["text", [desk]], ["text", [picked]], [undefined, []], [undefined, [desk]]]);

  legacy = true;
  await ask({ accuracy: "exact", modality: "text", metadata: JSON.stringify([desk]) });
  assert.deepEqual(sent.slice(-2), [["text", [desk]], [undefined, [desk, texts]]]);
  await assert.rejects(ask({ modality: "video" }), (error) => error.status === 422);
});

test("Explorer page forwards abort signal and stops follow-up hydration when client leaves", async () => {
  const controller = new AbortController();
  const seen = [];
  const explorer = createExplorer({
    upstream: async (path, _method, _body, _timeout, signal) => {
      seen.push({ path, signal });
      if (path === "/v0/search") {
        return {
          status: 200,
          data: {
            items: Array.from({ length: 12 }, (_, i) => ({
              record_id: `rec-${i}`,
              version_id: `ver-${i}`,
              rank: i + 1,
            })),
          },
        };
      }
      if (path.startsWith("/v0/records/")) {
        controller.abort();
        return { status: 200, data: { source: { corpus_id: "c1" } } };
      }
      return { status: 200, data: { name: "Example corpus" } };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
    history: { note() {}, of: () => [] },
  });
  await assert.rejects(
    explorer.page(new URLSearchParams({ q: "harbour" }), controller.signal),
    (error) => error.name === "AbortError",
  );
  assert.equal(seen[0].path, "/v0/search");
  assert.equal(seen[0].signal.aborted, true);
  // Aborting during the first record read prevents all remaining workers and queued records from starting.
  assert.equal(seen.filter((s) => s.path.startsWith("/v0/records/")).length, 1);
});

test("Explorer facets propagates abort signal across multiple corpora without passing array indices", async () => {
  const controller = new AbortController();
  const seenSignals = [];
  const records = createRecordReads();
  const started = Promise.withResolvers();
  let pending;
  const explorer = createExplorer({
    records,
    upstream: async (path, _method, body, _timeout, signal) => {
      seenSignals.push({ path, signal });
      if (path === "/v0/facets") {
        if (pending) {
          started.resolve(signal);
          await pending.promise;
          return { status: 200, data: { items: [{ field: "metadata.source", buckets: [at("old", 3)] }] } };
        }
        return {
          status: 200,
          data: { items: body.fields.map((f) => ({ field: f.field, buckets: [] })) },
        };
      }
      return { status: 200, data: { name: path, effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["c1", "c2"],
    demo: () => "c1",
  });
  await explorer.facets(new URLSearchParams(), controller.signal);
  const corpusCalls = seenSignals.filter((s) => s.path.startsWith("/v0/corpora/"));
  assert.equal(corpusCalls.length, 2);
  assert.ok(corpusCalls.every((c) => c.signal instanceof AbortSignal));

  // The transport can finish after a corpus was removed, even after its
  // signal was cancelled. No exact count from that scope may be delivered.
  pending = Promise.withResolvers();
  const exact = explorer.facets(new URLSearchParams({ field: "metadata.source", accuracy: "exact" }), controller.signal);
  const scope = await started.promise;
  const dropped = new Set(["c2"]);
  records.dropCorpora(dropped);
  explorer.dropCorpora(dropped);
  pending.resolve();
  await assert.rejects(exact, { status: 409 });
  assert.equal(scope.aborted, true);
  assert.equal(controller.signal.aborted, false);

  // Aborting the sole caller propagates abort to in-flight coalesced /v0/corpora/ calls.
  const abortController = new AbortController();
  const abortedSignals = [];
  const bothStarted = Promise.withResolvers();
  let requests = 0;
  const abortExplorer = createExplorer({
    upstream: async (path, _method, _body, _timeout, signal) => {
      if (path.startsWith("/v0/corpora/")) {
        return new Promise((_resolve, reject) => {
          if (++requests === 2) bothStarted.resolve();
          signal.addEventListener("abort", () => {
            abortedSignals.push(path);
            reject(signal.reason);
          });
        });
      }
      return { status: 200, data: { items: [] } };
    },
    picked: async () => ["c1", "c2"],
    demo: () => "c1",
  });
  const pendingFacets = abortExplorer.facets(new URLSearchParams(), abortController.signal);
  await bothStarted.promise;
  abortController.abort();
  await assert.rejects(pendingFacets, (err) => err.name === "AbortError");
  assert.deepEqual(abortedSignals.toSorted(), ["/v0/corpora/c1", "/v0/corpora/c2"]);
});

test("Explorer search propagates image media descriptor on rows and parsed Server-Timing when present", async () => {
  const run = (serverTiming) => {
    const explorer = createExplorer({
      upstream: async (path) => {
        if (path === "/v0/search") {
          return {
            status: 200,
            serverTiming,
            data: {
              items: [{ record_id: "rec-img", version_id: "ver-img", rank: 1 }],
              retrieval_profile: { name: "default", version: "v1" },
            },
          };
        }
        if (path === "/v0/records/rec-img") {
          return {
            status: 200,
            data: {
              record_id: "rec-img",
              source: { corpus_id: "c1", namespace: "photos", record_key: "2026/harbor.jpg" },
            },
          };
        }
        if (path === "/v0/records/rec-img/versions/ver-img") {
          return {
            status: 200,
            data: {
              version_id: "ver-img",
              accepted_at: "2026-10-05T08:00:00Z",
              manifest: {
                parts: [
                  {
                    key: "image",
                    role: "image",
                    content: { kind: "blob", blob_id: "blob-1", media_type: "image/jpeg" },
                  },
                  {
                    key: "title",
                    role: "title",
                    parent_key: "image",
                    content: { kind: "text", text: "Harbor lights" },
                  },
                  {
                    key: "caption",
                    role: "caption",
                    parent_key: "image",
                    content: { kind: "text", text: "Evening reflection on the water" },
                  },
                ],
              },
              extensions: {
                "image-metadata.image": {
                  schema_version: "1",
                  data: { width: 1200, height: 800 },
                },
              },
            },
          };
        }
        return { status: 200, data: { name: "Photos", effective_retrieval: { fields: [] } } };
      },
      picked: async () => ["c1"],
      demo: () => "c1",
      history: { note() {}, of: () => [] },
    });
    return explorer.page(new URLSearchParams({ q: "harbor" }));
  };

  const withTiming = await run("routing;dur=1.5, encode;dur=4.25, fuse;dur=0.8");
  assert.equal(withTiming.items.length, 1);
  assert.equal(withTiming.items[0].title, "Harbor lights");
  assert.equal(withTiming.items[0].excerpt, "Evening reflection on the water");
  assert.deepEqual(withTiming.items[0].media, {
    part_key: "image",
    media_type: "image/jpeg",
    blob_id: "blob-1",
    width: 1200,
    height: 800,
  });
  assert.deepEqual(
    withTiming.timing,
    Object.assign(Object.create(null), { routing: 1.5, encode: 4.25, fuse: 0.8 }),
  );

  // Absent Server-Timing omits the timing property completely.
  const withoutTiming = await run(null);
  assert.equal("timing" in withoutTiming, false);
});

// A fake engine over a few corpora: one listing, Records and Versions, and
// search. A corpus in `tooBroad` refuses metadata listings as too broad;
// one in `down` fails; its page cursors are offsets of the engine's own.
function engine({ corpora, tooBroad = new Set(), down = new Set(), searchRefused = new Set(), calls = [] }) {
  const all = Object.entries(corpora).flatMap(([corpus_id, rows]) => rows.map((r) => ({ ...r, corpus_id })));
  const byId = new Map(all.map((r) => [r.record_id, r]));
  const newestFirst = (a, b) => b.accepted_at.localeCompare(a.accepted_at) || (a.record_id < b.record_id ? 1 : -1);
  return async (path, method, body, timeout, signal) => {
    calls.push({ path, method, body, timeout, signal });
    const url = new URL(path, "http://engine");
    if (url.pathname === "/v0/records") {
      const ids = url.searchParams.get("corpus_ids").split(",");
      if (url.searchParams.get("metadata") && ids.some((id) => tooBroad.has(id)))
        return { status: 422, data: { code: "filter_too_broad", retryable: false } };
      if (ids.some((id) => down.has(id))) throw Object.assign(new Error("timeout"), { name: "TimeoutError" });
      const limit = Number(url.searchParams.get("limit"));
      const from = Number((url.searchParams.get("page_cursor") || "off:0").slice(4));
      const rows = all.filter((r) => ids.includes(r.corpus_id)).sort(newestFirst);
      const items = rows.slice(from, from + limit).map((r) => ({
        record_id: r.record_id,
        source: { corpus_id: r.corpus_id },
        withdrawn: false,
        current_version_id: `ver-${r.record_id}`,
      }));
      return { status: 200, data: { items, ...(from + limit < rows.length ? { next_page_cursor: `off:${from + limit}` } : {}) } };
    }
    if (url.pathname === "/v0/search") {
      if (body.corpus_ids.some((id) => searchRefused.has(id)))
        return { status: 422, data: { code: "modality_filter_unavailable" } };
      if (body.corpus_ids.some((id) => down.has(id)))
        throw Object.assign(new Error("timeout"), { name: "TimeoutError" });
      const items = all
        .filter((r) => body.corpus_ids.includes(r.corpus_id))
        .map((r, i) => ({ record_id: r.record_id, version_id: `ver-${r.record_id}`, rank: i + 1 }));
      return { status: 200, data: { items, retrieval_profile: { name: "default", version: "v" } } };
    }
    const version = url.pathname.match(/^\/v0\/records\/([^/]+)\/versions\/([^/]+)$/);
    if (version) {
      const r = byId.get(decodeURIComponent(version[1]));
      return { status: 200, data: { version_id: version[2], accepted_at: r.accepted_at, manifest: { parts: [] } } };
    }
    const record = url.pathname.match(/^\/v0\/records\/([^/]+)$/);
    if (record) return { status: 200, data: { record_id: record[1], source: { corpus_id: byId.get(record[1]).corpus_id } } };
    return { status: 200, data: { name: url.pathname.split("/").at(-1), effective_retrieval: { fields: [] } } };
  };
}

const rows = (prefix, n, day) =>
  Array.from({ length: n }, (_, i) => ({
    record_id: `${prefix}-${String(i).padStart(2, "0")}`,
    accepted_at: new Date(Date.UTC(2026, 9, day, 0, 0, 0) - i * 3600_000 * (prefix === "img" ? 2 : 3)).toISOString(),
  }));
const imageOnly = JSON.stringify([{ field: "metadata.source_type", any_of: ["image"] }]);
const idsOf = (page) => page.items.map((i) => i.record_id ?? i.record?.record_id);

test("Explorer reads the engine within the raised bounds: 35 s for a search, 15 s for a page, a Record, a Version or a corpus", async () => {
  assert.equal(SEARCH_TIMEOUT_MS, 35000);
  assert.equal(READ_TIMEOUT_MS, 15000);
  const calls = [];
  const explorer = createExplorer({
    upstream: engine({ corpora: { c1: rows("txt", 3, 10) }, calls }),
    picked: async () => ["c1"],
    demo: () => "c1",
    history: { note() {}, of: () => [] },
  });
  await explorer.page(new URLSearchParams({ q: "harbour" }));
  await explorer.page(new URLSearchParams());
  const timeouts = (match) => calls.filter((c) => match(c.path)).map((c) => c.timeout);
  const within = (list, bound) => list.length > 0 && list.every((ms) => ms > bound - 1000 && ms <= bound);
  assert.ok(within(timeouts((p) => p === "/v0/search"), 35000));
  assert.ok(within(timeouts((p) => p.startsWith("/v0/records?")), 15000));
  assert.ok(within(timeouts((p) => /^\/v0\/records\/[^/?]+$/.test(p)), 15000));
  assert.ok(within(timeouts((p) => p.includes("/versions/")), 15000));
  assert.ok(within(timeouts((p) => p.startsWith("/v0/corpora/")), 15000));
});

// A large text corpus next to small image ones: the modality filter is too
// broad for the large one only. The list leaves it out, says so, and pages
// through the others newest first, without asking the large one again.
test("Explorer list leaves out a corpus whose filter is too broad and merges the others newest first", async () => {
  const corpora = { big: rows("txt", 40, 20), img_a: rows("img", 33, 15), img_b: rows("pic", 31, 14) };
  const calls = [];
  const explorer = createExplorer({
    upstream: engine({ corpora, tooBroad: new Set(["big"]), calls }),
    picked: async () => ["big", "img_a", "img_b"],
    demo: () => "big",
    history: { note() {}, of: () => [] },
  });
  const expected = [...corpora.img_a, ...corpora.img_b]
    // Newest first, then by Record id descending on a tie, as the engine orders.
    .sort((a, b) => b.accepted_at.localeCompare(a.accepted_at) || (a.record_id < b.record_id ? 1 : -1))
    .map((r) => r.record_id);

  const seen = [];
  let page = await explorer.page(new URLSearchParams({ metadata: imageOnly }));
  assert.deepEqual(page.excluded_corpora, [{ corpus_id: "big", fields: [], reason: "filter_too_broad" }]);
  seen.push(...idsOf(page));
  assert.ok(page.items.length > 0 && page.items.length <= 25);
  // The same fields with different values belong to a different listing.
  const other = JSON.stringify([{ field: "metadata.source_type", any_of: ["text"] }]);
  await assert.rejects(explorer.page(new URLSearchParams({ metadata: other, cursor: page.next_cursor })), { status: 409 });
  for (let n = 0; page.next_cursor && n < 10; n++) {
    calls.length = 0;
    page = await explorer.page(new URLSearchParams({ metadata: imageOnly, cursor: page.next_cursor }));
    assert.deepEqual(page.excluded_corpora, [{ corpus_id: "big", fields: [], reason: "filter_too_broad" }]);
    // Later pages ask the healthy corpora alone, never the combined listing or the large corpus.
    const listings = calls.filter((c) => c.path.startsWith("/v0/records?")).map((c) => new URL(c.path, "http://e").searchParams.get("corpus_ids"));
    assert.ok(listings.length > 0 && listings.every((ids) => ids === "img_a" || ids === "img_b"), listings.join(" "));
    seen.push(...idsOf(page));
  }
  assert.equal(page.next_cursor, undefined);
  // Every image row once, newest first across pages.
  assert.deepEqual(seen, expected);

  // A cursor tampered with, omitting a selected corpus, or for other corpora, is a list that changed.
  for (const cursor of [
    "split1.not-json",
    `split1.${Buffer.from(JSON.stringify({ l: [["other", null, 0, null]], x: [] })).toString("base64url")}`,
    `split1.${Buffer.from(JSON.stringify({ l: [["img_a", null, 0, null]], x: [["big", "filter_too_broad", []]] })).toString("base64url")}`,
  ])
    await assert.rejects(explorer.page(new URLSearchParams({ metadata: imageOnly, cursor })), (error) => error.status === 409);
});

test("Explorer avoids a repeated broad listing but still reads every corpus and sees its recovery", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  const corpora = { archive: rows("old", 1, 15), recent: rows("new", 1, 16) };
  const tooBroad = new Set(["archive"]);
  const calls = [];
  const explorer = createExplorer({
    upstream: engine({ corpora, tooBroad, calls }),
    picked: async () => ["archive", "recent"],
    demo: () => "recent",
    history: createHistory(),
  });
  const list = async (metadata = imageOnly) => {
    calls.length = 0;
    const page = await explorer.page(new URLSearchParams({ metadata }));
    const listings = calls.filter((c) => c.path.startsWith("/v0/records?"));
    return {
      requested: listings.map((c) => new URL(c.path, "http://engine").searchParams.get("corpus_ids")),
      items: idsOf(page),
      excluded: page.excluded_corpora,
    };
  };
  const cold = await list();
  assert.equal(cold.requested[0], "archive,recent");
  assert.deepEqual(cold.items, ["new-00"]);
  assert.deepEqual(cold.excluded, [{ corpus_id: "archive", fields: [], reason: "filter_too_broad" }]);
  const warm = await list();
  assert.deepEqual(warm.requested.sort(), ["archive", "recent"]);
  assert.deepEqual(warm.items, cold.items);
  assert.deepEqual(warm.excluded, cold.excluded);

  // Neither another filter, expiry nor a change of scope may reuse this hint.
  const other = JSON.stringify([{ field: "metadata.source_type", any_of: ["text"] }]);
  assert.equal((await list(other)).requested[0], "archive,recent");
  t.mock.timers.tick(30_001);
  assert.equal((await list()).requested[0], "archive,recent");
  explorer.dropCorpora(new Set(["archive"]));
  assert.equal((await list()).requested[0], "archive,recent");

  tooBroad.clear();
  const recovered = await list();
  assert.deepEqual(recovered.items, ["new-00", "old-00"]);
  assert.equal(recovered.excluded, undefined);
  assert.deepEqual((await list()).requested, ["archive,recent"]);
});

test("Explorer list answers 422 filter_too_broad only when every corpus is too broad, and leaves out one that fails", async () => {
  const corpora = { big: rows("txt", 5, 20), huge: rows("doc", 5, 19), img_a: rows("img", 3, 15) };
  const make = (options, picked) =>
    createExplorer({
      upstream: engine({ corpora, ...options }),
      picked: async () => picked,
      demo: () => picked[0],
      history: { note() {}, of: () => [] },
    });

  await assert.rejects(
    make({ tooBroad: new Set(["big", "huge"]) }, ["big", "huge"]).page(new URLSearchParams({ metadata: imageOnly })),
    (error) => error.status === 422 && error.code === "filter_too_broad",
  );
  // A single corpus too broad is refused as before, with its reason.
  await assert.rejects(
    make({ tooBroad: new Set(["big"]) }, ["big"]).page(new URLSearchParams({ metadata: imageOnly })),
    (error) => error.status === 422 && error.code === "filter_too_broad",
  );

  // A corpus that does not answer in time is left out, not the list.
  const page = await make({ tooBroad: new Set(["big"]), down: new Set(["huge"]) }, ["big", "huge", "img_a"]).page(
    new URLSearchParams({ metadata: imageOnly }),
  );
  assert.deepEqual(idsOf(page), corpora.img_a.map((r) => r.record_id));
  assert.deepEqual(page.excluded_corpora, [
    { corpus_id: "big", fields: [], reason: "filter_too_broad" },
    { corpus_id: "huge", fields: [], reason: "unavailable" },
  ]);
  assert.equal(page.next_cursor, undefined);

  // Nothing but too broad or failing corpora: unavailable, not invalid.
  await assert.rejects(
    make({ tooBroad: new Set(["big"]), down: new Set(["huge"]) }, ["big", "huge"]).page(new URLSearchParams({ metadata: imageOnly })),
    (error) => error.status === 503,
  );

  // A browser that leaves stops the split listing instead of hiding a corpus.
  const controller = new AbortController();
  const upstream = engine({ corpora, tooBroad: new Set(["big"]) });
  const leaving = createExplorer({
    upstream: async (path, method, body, timeout, signal) => {
      if (path.includes("corpus_ids=img_a")) {
        controller.abort();
        signal.throwIfAborted();
      }
      return upstream(path, method, body, timeout, signal);
    },
    picked: async () => ["big", "img_a"],
    demo: () => "big",
    history: { note() {}, of: () => [] },
  });
  await assert.rejects(leaving.page(new URLSearchParams({ metadata: imageOnly }), controller.signal), (error) => error.name === "AbortError");
});

// A corpus built before modalities were projected cannot take the modality
// filter: the search leaves it out and searches the others, instead of a 422.
test("Explorer search leaves out a corpus that refuses the modality filter", async () => {
  const corpora = { old: rows("txt", 3, 20), img_a: rows("img", 2, 15), img_b: rows("pic", 2, 14) };
  const calls = [];
  const explorer = createExplorer({
    upstream: engine({ corpora, searchRefused: new Set(["old"]), calls }),
    picked: async () => ["old", "img_a", "img_b"],
    demo: () => "old",
    history: { note() {}, of: () => [] },
  });
  const page = await explorer.page(new URLSearchParams({ q: "harbour", profile: "fast", metadata: imageOnly }));
  assert.deepEqual(idsOf(page), ["img-00", "img-01", "pic-00", "pic-01"]);
  assert.deepEqual(page.excluded_corpora, [{ corpus_id: "old", fields: [], reason: "modality_filter_unavailable" }]);
  // The corpora that answer are ranked together, in one last search.
  const searched = calls.filter((c) => c.path === "/v0/search").map((c) => c.body.corpus_ids.join(","));
  assert.deepEqual(searched.at(-1), "img_a,img_b");
  assert.ok(calls.filter((c) => c.path === "/v0/search").every((c) => c.body.profile === "fast"));
  assert.ok(calls.filter((c) => c.path === "/v0/search").every((c) => c.timeout > 0 && c.timeout <= 35000));

  // A transport timeout on one corpus during search fan-out excludes it as unavailable
  // while still returning hits from healthy corpora; if none answer, returns 503.
  const partialSearch = createExplorer({
    upstream: engine({ corpora, searchRefused: new Set(["old"]), down: new Set(["img_b"]) }),
    picked: async () => ["old", "img_a", "img_b"],
    demo: () => "old",
    history: { note() {}, of: () => [] },
  });
  const partialPage = await partialSearch.page(new URLSearchParams({ q: "harbour", metadata: imageOnly }));
  assert.deepEqual(idsOf(partialPage), ["img-00", "img-01"]);
  assert.deepEqual(partialPage.excluded_corpora, [
    { corpus_id: "old", fields: [], reason: "modality_filter_unavailable" },
    { corpus_id: "img_b", fields: [], reason: "unavailable" },
  ]);

  const allDownSearch = createExplorer({
    upstream: engine({ corpora, searchRefused: new Set(["old"]), down: new Set(["img_b"]) }),
    picked: async () => ["old", "img_b"],
    demo: () => "old",
    history: { note() {}, of: () => [] },
  });
  await assert.rejects(
    allDownSearch.page(new URLSearchParams({ q: "harbour", metadata: imageOnly })),
    (error) => error.status === 503,
  );

  // Every corpus refusing it: a clear 422 that names the rebuild.
  const refused = createExplorer({
    upstream: engine({ corpora, searchRefused: new Set(["old", "img_a"]) }),
    picked: async () => ["old", "img_a"],
    demo: () => "old",
    history: { note() {}, of: () => [] },
  });
  await assert.rejects(refused.page(new URLSearchParams({ q: "harbour", metadata: imageOnly })), (error) =>
    error.status === 422 && error.code === "modality_filter_unavailable");
});

const imageRecord = (id, corpus = "photos") => ({
  record_id: id,
  source: { corpus_id: corpus, namespace: "photo-pool", record_key: `img/${id}.jpg` },
  withdrawn: false,
  current_version_id: `ver_${id}`,
});

const imageVersion = (id, title, acceptedAt = "2026-10-05T08:00:00Z", { withBlob = true } = {}) => ({
  version_id: `ver_${id}`,
  accepted_at: acceptedAt,
  manifest: {
    parts: [
      ...(withBlob
        ? [{ key: "image", role: "image", content: { kind: "blob", blob_id: `blob_${id}`, media_type: "image/jpeg" } }]
        : []),
      { key: "title", role: "title", ...(withBlob ? { parent_key: "image" } : {}), content: { kind: "text", text: title } },
    ],
  },
  extensions: withBlob
    ? { "image-metadata.image": { schema_version: "1", data: { width: 1600, height: 1200 } } }
    : {},
});

test("Explorer modality=all search omits include_media, preserves hit media/score/modality, and strips signed thumbnail fields", async () => {
  const sent = [];
  const explorer = createExplorer({
    upstream: async (path, _method, body) => {
      if (path === "/v0/search") {
        sent.push(body);
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: "rec_img",
                version_id: "ver_rec_img",
                rank: 1,
                score: 0.93,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_hit",
                  width: 1920,
                  height: 1080,
                  thumbnail_url: "https://signed.example/must-not-leak",
                  thumbnail_expires_at: "2030-01-02T03:06:05Z",
                },
              },
              {
                record_id: "rec_txt",
                version_id: "ver_rec_txt",
                rank: 2,
                score: 0.81,
                modality: "text",
              },
            ],
          },
        };
      }
      if (path === "/v0/records/rec_img") return { status: 200, data: imageRecord("rec_img", "mixed") };
      if (path === "/v0/records/rec_txt") return { status: 200, data: imageRecord("rec_txt", "mixed") };
      if (path === "/v0/records/rec_img/versions/ver_rec_img")
        return { status: 200, data: imageVersion("rec_img", "Harbor photo", "2026-10-05T08:00:00Z", { withBlob: false }) };
      if (path === "/v0/records/rec_txt/versions/ver_rec_txt")
        return { status: 200, data: imageVersion("rec_txt", "Harbor report", "2026-10-05T07:00:00Z", { withBlob: false }) };
      return { status: 200, data: { name: "Mixed", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["mixed"],
    demo: () => "mixed",
    history: { note() {}, of: () => [] },
  });

  const page = await explorer.page(new URLSearchParams({ q: "harbor", modality: "all" }));
  assert.equal(sent.length, 1);
  assert.equal("include_media" in sent[0], false);
  assert.equal(sent[0].filter, undefined);
  assert.equal(page.items.length, 2);
  assert.deepEqual(page.items[0].media, {
    part_key: "image",
    media_type: "image/jpeg",
    blob_id: "blob_hit",
    width: 1920,
    height: 1080,
  });
  assert.equal("thumbnail_url" in page.items[0].media, false);
  assert.equal("thumbnail_expires_at" in page.items[0].media, false);
  assert.equal(page.items[0].score, 0.93);
  assert.equal(page.items[0].modality, "image");
  assert.equal(page.items[1].modality, "text");
  assert.equal(page.items[1].media, undefined);

  // Invalid modality parameter is rejected with 422.
  await assert.rejects(
    explorer.page(new URLSearchParams({ modality: "video" })),
    (err) => err.status === 422,
  );
});

test("Explorer modality=image search isolates mixed corpora, caches rejections for 30s, and falls back only when all corpora reject", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  const calls = [];
  const explorer = createExplorer({
    upstream: async (path, _method, body) => {
      if (path === "/v0/search") {
        calls.push(body);
        if (body.corpus_ids.includes("legacy")) {
          return { status: 422, data: { code: "modality_filter_unavailable" } };
        }
        return {
          status: 200,
          serverTiming: "encode;dur=12.5, index;dur=6.5",
          data: {
            items: [
              {
                record_id: "rec_photo",
                version_id: "ver_rec_photo",
                corpus_id: "photos",
                rank: 1,
                score: 0.91,
                modality: "image",
                explanation: body.query === "harbor"
                  ? "newsroom(asinh_rrf,legs=1) [newsroom:low_confidence=abstained]"
                  : "newsroom(asinh_rrf,legs=1,tier=full)",
                media: { part_key: "image", media_type: "image/jpeg", blob_id: "blob_rec_photo", width: 1600, height: 1200 },
              },
            ],
          },
        };
      }
      if (path === "/v0/records/rec_photo") return { status: 200, data: imageRecord("rec_photo", "photos") };
      if (path === "/v0/records/rec_photo/versions/ver_rec_photo")
        return { status: 200, data: imageVersion("rec_photo", "Harbor sunrise") };
      return { status: 200, data: { name: path.split("/").at(-1), effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["legacy", "photos"],
    demo: () => "legacy",
    history: { note() {}, of: () => [] },
  });

  // 1. First mixed-corpus search with user metadata filter sends filter.modalities + filter.metadata,
  //    isolates legacy, returns photo hit + excluded_corpora with reason, and caches legacy rejection.
  const userFilter = [{ field: "metadata.language", any_of: ["fr"] }];
  const first = await explorer.page(
    new URLSearchParams({ q: "harbor", modality: "image", metadata: JSON.stringify(userFilter) }),
  );
  assert.equal("include_media" in calls[0], false);
  assert.deepEqual(calls[0].filter, { modalities: ["image"], metadata: userFilter });
  assert.equal(first.items.length, 1);
  assert.equal(first.items[0].record_id, "rec_photo");
  assert.equal(first.items[0].media.blob_id, "blob_rec_photo");
  assert.equal(first.items[0].score, 0.91);
  assert.equal(first.low_confidence, true);
  assert.deepEqual(first.excluded_corpora, [
    { corpus_id: "legacy", fields: [], reason: "modality_filter_unavailable" },
  ]);
  assert.deepEqual(first.timing, Object.assign(Object.create(null), { encode: 12.5, index: 6.5 }));

  // 2. Subsequent search within 30s hits ONLY ["photos"] directly (1 upstream search call)
  //    and preserves excluded_corpora with reason.
  t.mock.timers.tick(15_000);
  const beforeSecond = calls.length;
  const second = await explorer.page(new URLSearchParams({ q: "lighthouse", modality: "image" }));
  assert.equal(calls.length, beforeSecond + 1);
  assert.deepEqual(calls.at(-1).corpus_ids, ["photos"]);
  assert.deepEqual(calls.at(-1).filter, { modalities: ["image"] });
  assert.equal(second.items.length, 1);
  assert.equal(second.low_confidence, undefined);
  assert.deepEqual(second.excluded_corpora, [
    { corpus_id: "legacy", fields: [], reason: "modality_filter_unavailable" },
  ]);

  // 2b. Past the 30s TTL the rejection is stale, not gone: the search still asks ONLY ["photos"]
  //     (no refused search, no per-corpus fan-out, no re-search) and one background probe of
  //     legacy alone re-caches its rejection.
  t.mock.timers.tick(15_001);
  const beforeExpired = calls.length;
  const afterExpiry = await explorer.page(
    new URLSearchParams({ q: "harbor", modality: "image", metadata: JSON.stringify(userFilter) }),
  );
  await new Promise((resolve) => setImmediate(resolve));
  const reprobed = calls.slice(beforeExpired);
  assert.deepEqual(
    reprobed.map((b) => b.corpus_ids),
    [["legacy"], ["photos"]],
    "a stale rejection probes legacy once in the background and searches photos alone",
  );
  // The detached capability check is still a search under the caller's filters.
  assert.deepEqual(reprobed[0], {
    query: "harbor", corpus_ids: ["legacy"], limit: 1, filter: { modalities: ["image"], metadata: userFilter },
  });
  assert.equal(afterExpiry.items.length, 1);
  assert.deepEqual(afterExpiry.excluded_corpora, [
    { corpus_id: "legacy", fields: [], reason: "modality_filter_unavailable" },
  ]);
  const beforeRecached = calls.length;
  await explorer.page(new URLSearchParams({ q: "boats", modality: "image" }));
  assert.equal(calls.length, beforeRecached + 1);
  assert.deepEqual(calls.at(-1).corpus_ids, ["photos"]);

  // 2c. Past the stale window the rejection is forgotten and the full path re-probes legacy in line.
  t.mock.timers.tick(30_000 + 10 * 60_000 + 1);
  const beforeForgotten = calls.length;
  const forgotten = await explorer.page(new URLSearchParams({ q: "harbor", modality: "image" }));
  assert.ok(calls.slice(beforeForgotten).some((b) => b.corpus_ids.length === 2), "a forgotten rejection searches both corpora");
  assert.deepEqual(forgotten.excluded_corpora, [
    { corpus_id: "legacy", fields: [], reason: "modality_filter_unavailable" },
  ]);

  // 3. When ALL corpora reject modality filtering, falls back to metadata.source_type (+ lexical on model_unavailable),
  //    and caches every rejecting corpus so a subsequent multi-corpus request when all are cached returns empty 200
  //    with skipped exclusions without re-probing upstream.
  const fbCalls = [];
  const createLegacyExplorer = () => createExplorer({
    upstream: async (path, _method, body) => {
      if (path === "/v0/search") {
        fbCalls.push(body);
        if (body.filter?.modalities) {
          return { status: 422, data: { code: "modality_filter_unavailable" } };
        }
        if (body.mode !== "lexical") {
          return { status: 503, data: { code: "model_unavailable" } };
        }
        return {
          status: 200,
          data: { items: [{ record_id: "rec_fb", version_id: "ver_rec_fb", rank: 1 }] },
        };
      }
      if (path === "/v0/records/rec_fb") return { status: 200, data: imageRecord("rec_fb", "legacy_a") };
      if (path === "/v0/records/rec_fb/versions/ver_rec_fb")
        return { status: 200, data: imageVersion("rec_fb", "Fallback photo") };
      return { status: 200, data: { name: "Legacy", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["legacy_a", "legacy_b"],
    demo: () => "legacy_a",
    history: { note() {}, of: () => [] },
  });

  const allLegacy = createLegacyExplorer();
  const fbPage = await allLegacy.page(new URLSearchParams({ q: "harbor", modality: "image" }));
  assert.equal(fbPage.fallback, "source_type_metadata");
  assert.equal(fbPage.items.length, 1);
  assert.equal(fbPage.items[0].record_id, "rec_fb");
  assert.deepEqual(fbCalls.at(-1), {
    query: "harbor",
    corpus_ids: ["legacy_a", "legacy_b"],
    limit: 50,
    mode: "lexical",
    filter: { metadata: [{ field: "metadata.source_type", any_of: ["image", "photo"] }] },
  });
  assert.deepEqual(fbPage.retrieval_profile.degraded, [
    { reason: "vectors_unavailable", corpus_ids: ["legacy_a", "legacy_b"] },
  ]);

  // Use a fresh explorer so cached modality rejections do not skip the fallback.
  const boundedPage = await createLegacyExplorer().page(
    new URLSearchParams({ q: "harbor", modality: "image", limit: "1" }),
  );
  assert.equal(boundedPage.fallback, "source_type_metadata");
  assert.equal(boundedPage.bounded, true);
  assert.equal(fbCalls.at(-1).limit, 1);

  // All selected corpora cached as modality-incompatible: returns empty 200 with skipped exclusions and zero upstream calls.
  const callsBeforeAllCached = fbCalls.length;
  const allCachedPage = await allLegacy.page(new URLSearchParams({ q: "harbor", modality: "image" }));
  assert.equal(fbCalls.length, callsBeforeAllCached);
  assert.deepEqual(allCachedPage.items, []);
  assert.deepEqual(allCachedPage.excluded_corpora, [
    { corpus_id: "legacy_a", fields: [], reason: "modality_filter_unavailable" },
    { corpus_id: "legacy_b", fields: [], reason: "modality_filter_unavailable" },
  ]);

  // Real HTTP 409 conflicts are NOT misclassified as unsupported modality and propagate cleanly.
  let conflictCalls = 0;
  const conflictExplorer = createExplorer({
    upstream: async (path) => {
      if (path === "/v0/search") {
        conflictCalls++;
        return { status: 409, data: { code: "generation_conflict", message: "Generation changed" } };
      }
      return { status: 200, data: { name: "Corpus", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["c1", "c2"],
    demo: () => "c1",
    history: { note() {}, of: () => [] },
  });
  await assert.rejects(
    conflictExplorer.page(new URLSearchParams({ q: "harbor", modality: "image" })),
    (err) => err.status === 409 && err.code === "generation_conflict",
  );
  assert.equal(conflictCalls, 1);
});

test("Explorer modality=image search searches a corpus again once its background probe finds it rebuilt", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  const calls = [];
  const records = createRecordReads();
  let probe;
  const started = Promise.withResolvers();
  let rebuilt = false;
  const explorer = createExplorer({
    records,
    upstream: async (path, _method, body, _timeout, signal) => {
      if (path === "/v0/search") {
        calls.push({ corpora: body.corpus_ids, profile: body.profile });
        if (probe && body.limit === 1) {
          started.resolve(signal);
          return probe.promise;
        }
        if (!rebuilt && body.corpus_ids.includes("legacy"))
          return { status: 422, data: { code: "modality_filter_unavailable" } };
        return { status: 200, data: { items: [{ record_id: "rec_photo", version_id: "ver_rec_photo", rank: 1 }] } };
      }
      if (path === "/v0/records/rec_photo") return { status: 200, data: imageRecord("rec_photo", "photos") };
      if (path === "/v0/records/rec_photo/versions/ver_rec_photo")
        return { status: 200, data: imageVersion("rec_photo", "Harbor sunrise") };
      return { status: 200, data: { name: path.split("/").at(-1), effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["legacy", "photos"],
    demo: () => "legacy",
    history: { note() {}, of: () => [] },
  });
  const params = new URLSearchParams({ q: "harbor", modality: "image", profile: "deep" });
  await explorer.page(params);
  rebuilt = true;
  t.mock.timers.tick(30_001);
  calls.length = 0;
  const stale = await explorer.page(params);
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(calls, [
    { corpora: ["legacy"], profile: "deep" },
    { corpora: ["photos"], profile: "deep" },
  ]);
  assert.deepEqual(stale.excluded_corpora, [{ corpus_id: "legacy", fields: [], reason: "modality_filter_unavailable" }]);
  calls.length = 0;
  const fresh = await explorer.page(params);
  assert.deepEqual(calls, [{ corpora: ["legacy", "photos"], profile: "deep" }]);
  assert.equal(fresh.excluded_corpora, undefined);

  // A probe that finishes late cannot put a dropped corpus back on the exclusion list.
  rebuilt = false;
  t.mock.timers.tick(30_001);
  await explorer.page(params);
  probe = Promise.withResolvers();
  t.mock.timers.tick(30_001);
  await explorer.page(params);
  const scope = await started.promise;
  const dropped = new Set(["legacy"]);
  records.dropCorpora(dropped);
  explorer.dropCorpora(dropped);
  assert.ok(scope?.aborted);
  probe.resolve({ status: 422, data: { code: "modality_filter_unavailable" } });
  rebuilt = true;
  calls.length = 0;
  assert.equal((await explorer.page(params)).excluded_corpora, undefined);
  assert.deepEqual(calls, [{ corpora: ["legacy", "photos"], profile: "deep" }]);
});

test("Explorer modality=image browse isolates filter_too_broad/metadata_filter_unavailable via split cursor and scans legacy corpora", async () => {
  const imageBrowse = [];
  const explorer = createExplorer({
    upstream: async (path) => {
      if (path.startsWith("/v0/records?")) {
        const url = new URL(path, "http://local");
        const cids = url.searchParams.get("corpus_ids");
        const metadata = JSON.parse(url.searchParams.get("metadata") || "[]");
        imageBrowse.push(cids);
        assert.equal(url.searchParams.get("modality"), "image");
        assert.deepEqual(metadata, []);
        if (cids.includes("archive")) {
          return { status: 422, data: { code: "filter_too_broad" } };
        }
        if (cids === "legacy") {
          return { status: 422, data: { code: "metadata_filter_unavailable" } };
        }
        if (cids === "photos_a") {
          return {
            status: 200,
            data: { items: [imageRecord("rec_old", "photos_a")] },
          };
        }
        if (cids === "photos_b") {
          return {
            status: 200,
            data: { items: [imageRecord("rec_new", "photos_b")] },
          };
        }
      }
      if (path === "/v0/records/rec_old/versions/ver_rec_old")
        return { status: 200, data: imageVersion("rec_old", "Older photo", "2026-10-01T08:00:00Z") };
      if (path === "/v0/records/rec_new/versions/ver_rec_new")
        return { status: 200, data: imageVersion("rec_new", "Newer photo", "2026-10-06T08:00:00Z") };
      return { status: 200, data: { name: path.split("/").at(-1), effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["archive", "legacy", "photos_a", "photos_b"],
    demo: () => "archive",
    history: { note() {}, of: () => [] },
  });

  const page = await explorer.page(new URLSearchParams({ modality: "image" }));
  assert.ok(imageBrowse.length >= 4);
  assert.deepEqual(page.items.map((i) => i.record_id), ["rec_new", "rec_old"]);
  assert.deepEqual(page.excluded_corpora, [
    { corpus_id: "archive", fields: [], reason: "filter_too_broad" },
    { corpus_id: "legacy", fields: [], reason: "metadata_filter_unavailable" },
  ]);

  // Single pre-0.23 corpus returning metadata_filter_unavailable tries filtered first, then falls back to unfiltered image scan.
  const legacyCalls = [];
  const legacyBrowse = createExplorer({
    upstream: async (path) => {
      if (path.startsWith("/v0/records?")) {
        const url = new URL(path, "http://local");
        const hasMetadata = url.searchParams.has("metadata");
        const parsedMeta = hasMetadata ? JSON.parse(url.searchParams.get("metadata")) : null;
        const modality = url.searchParams.get("modality");
        legacyCalls.push({ modality, metadata: parsedMeta });
        if (modality) return { status: 422, data: { code: "invalid_query" } };
        if (hasMetadata) {
          return { status: 422, data: { code: "metadata_filter_unavailable" } };
        }
        return {
          status: 200,
          data: { items: [imageRecord("rec_txt", "legacy"), imageRecord("rec_img", "legacy")] },
        };
      }
      if (path === "/v0/records/rec_txt/versions/ver_rec_txt")
        return { status: 200, data: imageVersion("rec_txt", "Plain article", "2026-10-05T08:00:00Z", { withBlob: false }) };
      if (path === "/v0/records/rec_img/versions/ver_rec_img")
        return { status: 200, data: imageVersion("rec_img", "Legacy photo", "2026-10-04T08:00:00Z") };
      return { status: 200, data: { name: "Legacy", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["legacy"],
    demo: () => "legacy",
    history: { note() {}, of: () => [] },
  });
  const scanned = await legacyBrowse.page(new URLSearchParams({ modality: "image" }));
  assert.deepEqual(legacyCalls, [
    { modality: "image", metadata: null },
    { modality: null, metadata: [{ field: "metadata.source_type", any_of: ["image", "photo"] }] },
    { modality: null, metadata: null },
  ]);
  assert.deepEqual(scanned.items.map((i) => i.record_id), ["rec_img"]);
  assert.equal("bounded" in scanned, false);

  // When unfiltered fallback scan hits its maxPages bound with a remaining next_page_cursor, marks bounded: true.
  const boundedBrowse = createExplorer({
    upstream: async (path) => {
      if (path.startsWith("/v0/records?")) {
        const url = new URL(path, "http://local");
        if (url.searchParams.get("modality") === "image") {
          return { status: 422, data: { code: "filter_too_broad" } };
        }
        return {
          status: 200,
          data: {
            items: [imageRecord("rec_img", "huge")],
            next_page_cursor: "more_records",
          },
        };
      }
      if (path === "/v0/records/rec_img/versions/ver_rec_img")
        return { status: 200, data: imageVersion("rec_img", "Huge corpus photo", "2026-10-04T08:00:00Z") };
      return { status: 200, data: { name: "Huge", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["huge"],
    demo: () => "huge",
    history: { note() {}, of: () => [] },
  });
  const boundedPage = await boundedBrowse.page(new URLSearchParams({ modality: "image" }));
  assert.deepEqual(boundedPage.items.map((i) => i.record_id), ["rec_img"]);
  assert.equal(boundedPage.bounded, true);
  assert.deepEqual(boundedPage.excluded_corpora, [
    { corpus_id: "huge", fields: [], reason: "filter_too_broad" },
  ]);
});

test("Explorer modality=text keeps per-corpus isolation for search and sends native text modality for browse", async () => {
  const searchCalls = [];
  const browseCalls = [];
  const explorer = createExplorer({
    upstream: async (path, _method, body) => {
      if (path === "/v0/search") {
        searchCalls.push(body);
        if (body.corpus_ids.includes("broken")) {
          return { status: 422, data: { code: "metadata_filter_unavailable" } };
        }
        return {
          status: 200,
          data: { items: [{ record_id: "rec_txt", version_id: "ver_rec_txt", rank: 1, score: 0.85 }] },
        };
      }
      if (path.startsWith("/v0/records?")) {
        const url = new URL(path, "http://local");
        const cids = url.searchParams.get("corpus_ids");
        const metadata = JSON.parse(url.searchParams.get("metadata") || "[]");
        browseCalls.push({ cids, metadata });
        assert.equal(url.searchParams.get("modality"), "text");
        assert.deepEqual(metadata, []);
        if (cids.includes("broken")) {
          return { status: 422, data: { code: "filter_too_broad" } };
        }
        return { status: 200, data: { items: [imageRecord("rec_txt", "news")] } };
      }
      if (path === "/v0/records/rec_txt") return { status: 200, data: imageRecord("rec_txt", "news") };
      if (path === "/v0/records/rec_txt/versions/ver_rec_txt")
        return { status: 200, data: imageVersion("rec_txt", "News article", "2026-10-05T08:00:00Z", { withBlob: false }) };
      return { status: 200, data: { name: path.split("/").at(-1), effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["broken", "news"],
    demo: () => "news",
    history: { note() {}, of: () => [] },
  });

  const searched = await explorer.page(new URLSearchParams({ q: "port", modality: "text" }));
  assert.equal(searched.items.length, 1);
  assert.equal(searched.items[0].record_id, "rec_txt");
  assert.deepEqual(searched.excluded_corpora, [
    { corpus_id: "broken", fields: [], reason: "metadata_filter_unavailable" },
  ]);
  assert.deepEqual(searchCalls[0].filter, { modalities: ["text"] });

  const browsed = await explorer.page(new URLSearchParams({ modality: "text" }));
  assert.ok(browseCalls.length >= 2);
  assert.equal(browsed.items.length, 1);
  assert.deepEqual(browsed.excluded_corpora, [
    { corpus_id: "broken", fields: [], reason: "filter_too_broad" },
  ]);
});

test("Explorer searchApart merges per-corpus hits when all corpora succeed individually after a combined 422", async () => {
  const calls = [];
  const explorer = createExplorer({
    upstream: async (path, _method, body) => {
      if (path === "/v0/search") {
        calls.push(body.corpus_ids);
        if (body.corpus_ids.length > 1) {
          return { status: 422, data: { code: "modality_filter_unavailable" } };
        }
        const cid = body.corpus_ids[0];
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: `rec_${cid}`,
                version_id: `ver_rec_${cid}`,
                // Intentionally give higher raw score to rank-2 item to prove
                // cross-corpus merge orders by rank rather than raw score.
                rank: cid === "photos" ? 1 : 2,
                score: cid === "photos" ? 0.55 : 0.99,
              },
            ],
          },
        };
      }
      if (path.startsWith("/v0/records/rec_") && !path.includes("/versions/")) {
        const rid = path.split("/").at(-1);
        const cid = rid.replace("rec_", "");
        return { status: 200, data: imageRecord(rid, cid) };
      }
      if (path.includes("/versions/ver_rec_")) {
        const rid = path.split("/")[3];
        return {
          status: 200,
          data: imageVersion(rid, `Title ${rid}`, "2026-11-29T08:00:00Z", { withBlob: rid === "rec_photos" }),
        };
      }
      return { status: 200, data: { name: path.split("/").at(-1), effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["legacy", "photos"],
    demo: () => "legacy",
    history: { note() {}, of: () => [] },
  });

  const page = await explorer.page(new URLSearchParams({ q: "voiture" }));
  // Must NOT re-issue the exact same failing combined search after all corpora succeeded alone.
  assert.deepEqual(calls, [["legacy", "photos"], ["legacy"], ["photos"]]);
  assert.deepEqual(
    page.items.map((i) => i.record_id),
    ["rec_photos", "rec_legacy"],
  );
  assert.equal(page.excluded_corpora, undefined);
});

test("Explorer modality=image browse recovers images via bounded page-1 scan newest-first and reports broad/failed exclusions", async () => {
  let unfilteredPhotosPages = 0;
  const explorer = createExplorer({
    upstream: async (path) => {
      if (path.startsWith("/v0/records?")) {
        const url = new URL(path, "http://local");
        const cids = url.searchParams.get("corpus_ids");
        if (url.searchParams.get("modality") === "image") {
          return { status: 422, data: { code: "filter_too_broad" } };
        }
        if (cids === "photos_old") {
          return {
            status: 200,
            data: { items: [imageRecord("rec_old_img", "photos_old")] },
          };
        }
        if (cids === "photos_new") {
          unfilteredPhotosPages++;
          return {
            status: 200,
            data: { items: [imageRecord("rec_new_img", "photos_new")], next_page_cursor: "page_2" },
          };
        }
        if (cids === "flaky") {
          return { status: 503, data: { code: "unavailable" } };
        }
        return { status: 200, data: { items: [] } };
      }
      if (path === "/v0/records/rec_old_img/versions/ver_rec_old_img") {
        return { status: 200, data: imageVersion("rec_old_img", "Old photo", "2026-11-28T08:00:00Z") };
      }
      if (path === "/v0/records/rec_new_img/versions/ver_rec_new_img") {
        return { status: 200, data: imageVersion("rec_new_img", "New photo", "2026-11-29T08:00:00Z") };
      }
      return { status: 200, data: { name: path.split("/").at(-1), effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["photos_old", "archive", "flaky", "photos_new"],
    demo: () => "archive",
    history: { note() {}, of: () => [] },
  });

  const page = await explorer.page(new URLSearchParams({ modality: "image" }));
  assert.deepEqual(
    page.items.map((i) => i.record_id),
    ["rec_new_img", "rec_old_img"],
  );
  assert.equal(unfilteredPhotosPages, 1);
  assert.equal(page.bounded, true);
  assert.deepEqual(page.excluded_corpora, [
    { corpus_id: "flaky", fields: [], reason: "unavailable" },
    { corpus_id: "archive", fields: [], reason: "filter_too_broad" },
  ]);
  assert.equal(page.next_cursor, undefined);
});

test("Explorer coalesces concurrent record/version fetches and reuses versions cached from browse", async () => {
  const counts = new Map();
  let releaseReads;
  const gate = new Promise((resolve) => {
    releaseReads = resolve;
  });
  let inFlightRecords = 0;
  let inFlightVersions = 0;
  let overlappedSourceAndVersion = false;

  const explorer = createExplorer({
    upstream: async (path) => {
      counts.set(path, (counts.get(path) || 0) + 1);
      if (path === "/v0/search") {
        return {
          status: 200,
          data: {
            items: [
              { record_id: "rec_shared", version_id: "ver_shared", rank: 1 },
              { record_id: "rec_browsed", version_id: "ver_browsed", rank: 2 },
            ],
          },
        };
      }
      if (path.startsWith("/v0/records?")) {
        return {
          status: 200,
          data: {
            items: [imageRecord("rec_browsed", "c1")],
          },
        };
      }
      if (path === "/v0/records/rec_shared") {
        inFlightRecords++;
        if (inFlightVersions > 0) overlappedSourceAndVersion = true;
        await gate;
        inFlightRecords--;
        return { status: 200, data: imageRecord("rec_shared", "c1") };
      }
      if (path === "/v0/records/rec_shared/versions/ver_shared") {
        inFlightVersions++;
        if (inFlightRecords > 0) overlappedSourceAndVersion = true;
        await gate;
        inFlightVersions--;
        return { status: 200, data: imageVersion("rec_shared", "Shared doc", "2026-11-29T08:00:00Z", { withBlob: false }) };
      }
      if (path === "/v0/records/rec_browsed") {
        await gate;
        return { status: 200, data: imageRecord("rec_browsed", "c1") };
      }
      if (path === "/v0/records/rec_browsed/versions/ver_browsed") {
        return { status: 200, data: imageVersion("rec_browsed", "Browsed doc", "2026-11-29T07:00:00Z", { withBlob: false }) };
      }
      return { status: 200, data: { name: "Corpus", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
    history: { note() {}, of: () => [] },
  });

  // 1. Browsing caches rec_browsed's source identity and version.
  await explorer.page(new URLSearchParams());

  // 2. Two concurrent searches hitting rec_shared + rec_browsed must coalesce
  //    rec_shared's record and version reads into one upstream call each.
  //    The earlier browse saves the Version read for rec_browsed.
  const pending = Promise.all([
    explorer.page(new URLSearchParams({ q: "shared" })),
    explorer.page(new URLSearchParams({ q: "shared" })),
  ]);
  await new Promise((resolve) => setImmediate(resolve));
  releaseReads();
  const [p1, p2] = await pending;

  assert.deepEqual(p1.items.map((i) => i.record_id), ["rec_shared", "rec_browsed"]);
  assert.deepEqual(p2.items.map((i) => i.record_id), ["rec_shared", "rec_browsed"]);
  assert.equal(counts.get("/v0/records/rec_shared"), 1, "concurrent record reads must coalesce");
  assert.equal(counts.get("/v0/records/rec_shared/versions/ver_shared"), 1, "concurrent version reads must coalesce");
  assert.equal(counts.get("/v0/records/rec_browsed"), 1, "legacy hits must recheck the Record before using its cached Version");
  assert.equal(counts.get("/v0/records/rec_browsed/versions/ver_browsed"), 1, "version cached by browse must not be re-fetched");
  assert.equal(overlappedSourceAndVersion, true, "source and version reads must pipeline concurrently");
});

test("Explorer coalesced reads isolate caller aborts and avoid retrying failed or orphaned version prefetches", async () => {
  // 1. Aborting the first caller of a coalesced read must NOT abort the shared upstream
  //    request for a second joined caller; only aborting all callers cancels upstream.
  let recordUpstreamCalls = 0;
  let versionUpstreamCalls = 0;
  let upstreamAborted = false;
  let releaseShared;
  const sharedGate = new Promise((resolve) => {
    releaseShared = resolve;
  });

  const explorer = createExplorer({
    upstream: async (path, _method, _body, _timeout, signal) => {
      if (path === "/v0/search") {
        return { status: 200, data: { items: [{ record_id: "rec_join", version_id: "ver_join", rank: 1 }] } };
      }
      if (path === "/v0/records/rec_join") {
        recordUpstreamCalls++;
        signal?.addEventListener("abort", () => {
          upstreamAborted = true;
        });
        await sharedGate;
        signal?.throwIfAborted();
        return { status: 200, data: imageRecord("rec_join", "c1") };
      }
      if (path === "/v0/records/rec_join/versions/ver_join") {
        versionUpstreamCalls++;
        await sharedGate;
        signal?.throwIfAborted();
        return { status: 200, data: imageVersion("rec_join", "Joined doc", "2026-11-29T08:00:00Z", { withBlob: false }) };
      }
      return { status: 200, data: { name: "Corpus", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
    history: { note() {}, of: () => [] },
  });

  const firstController = new AbortController();
  const secondController = new AbortController();
  const firstSearch = explorer.page(new URLSearchParams({ q: "shared" }), firstController.signal);
  const secondSearch = explorer.page(new URLSearchParams({ q: "shared" }), secondController.signal);
  await new Promise((resolve) => setImmediate(resolve));
  // Abort caller #1 while caller #2 is still waiting on the coalesced read.
  firstController.abort();
  await assert.rejects(firstSearch, (err) => err.name === "AbortError");
  assert.equal(upstreamAborted, false, "aborting one waiter must not cancel shared upstream read");
  releaseShared();
  const page = await secondSearch;
  assert.deepEqual(page.items.map((i) => i.record_id), ["rec_join"]);
  assert.equal(recordUpstreamCalls, 1);
  assert.equal(versionUpstreamCalls, 1);

  // Concurrent cold corpus reads coalesce into one upstream GET /v0/corpora/{id}.
  let corpusReads = 0;
  let releaseCorpus;
  const corpusGate = new Promise((resolve) => {
    releaseCorpus = resolve;
  });
  const corpusCoalesceExplorer = createExplorer({
    upstream: async (path) => {
      if (path === "/v0/corpora/c_cold") {
        corpusReads++;
        await corpusGate;
        return { status: 200, data: { name: "Cold Corpus", effective_retrieval: { fields: [] } } };
      }
      return { status: 200, data: { items: [{ field: "metadata.language", buckets: [] }] } };
    },
    picked: async () => ["c_cold"],
    demo: () => "c_cold",
  });
  const pendingCorpora = Promise.all([
    corpusCoalesceExplorer.facets(new URLSearchParams()),
    corpusCoalesceExplorer.facets(new URLSearchParams()),
  ]);
  await new Promise((resolve) => setImmediate(resolve));
  releaseCorpus();
  await pendingCorpora;
  assert.equal(corpusReads, 1, "concurrent cold corpus reads must coalesce");

  // 2. A transient 503 on prefetched version is surfaced once (not retried by hydrate),
  //    and a 404 source detaches from its slow version prefetch without waiting for it.
  let failedVersionCalls = 0;
  let orphanedVersionAborted = false;
  const failureExplorer = createExplorer({
    upstream: async (path, _method, _body, _timeout, signal) => {
      if (path === "/v0/search") {
        return { status: 200, data: { items: [{ record_id: "rec_err", version_id: "ver_err", rank: 1 }] } };
      }
      if (path === "/v0/records/rec_err") return { status: 200, data: imageRecord("rec_err", "c1") };
      if (path === "/v0/records/rec_err/versions/ver_err") {
        failedVersionCalls++;
        return { status: 503, data: { code: "unavailable" } };
      }
      return { status: 200, data: { name: "Corpus", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
    history: { note() {}, of: () => [] },
  });
  await assert.rejects(failureExplorer.page(new URLSearchParams({ q: "err" })), (err) => err.status === 503);
  assert.equal(failedVersionCalls, 1, "prefetched version 503 must not be retried a second time in hydrate()");

  const missingSourceExplorer = createExplorer({
    upstream: async (path, _method, _body, _timeout, signal) => {
      if (path === "/v0/search") {
        return {
          status: 200,
          data: {
            items: [{
              record_id: "rec_gone", version_id: "ver_gone", rank: 1,
              explanation: "newsroom(asinh_rrf,legs=1) [newsroom:low_confidence=abstained]",
            }],
          },
        };
      }
      if (path === "/v0/records/rec_gone") return { status: 404, data: { code: "not_found" } };
      if (path === "/v0/records/rec_gone/versions/ver_gone") {
        return new Promise((_resolve, reject) => {
          signal?.addEventListener("abort", () => {
            orphanedVersionAborted = true;
            reject(signal.reason);
          });
        });
      }
      return { status: 200, data: { name: "Corpus", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
    history: { note() {}, of: () => [] },
  });
  const emptyPage = await missingSourceExplorer.page(new URLSearchParams({ q: "gone" }));
  assert.deepEqual(emptyPage.items, []);
  assert.equal(emptyPage.low_confidence, undefined);
  assert.equal(orphanedVersionAborted, true, "missing source must abort orphaned version prefetch instead of waiting");
});

test("Explorer never joins a list or detail read begun before the Record was withdrawn", async () => {
  for (const restored of [false, true]) {
    const started = Promise.withResolvers();
    const release = Promise.withResolvers();
    const records = createRecordReads();
    const item = imageRecord("removed", "c1");
    const fresh = { ...item, current_version_id: "ver_restored" };
    let pending = 0;
    const explorer = createExplorer({
      records,
      picked: async () => ["c1"],
      readable: async () => ["c1"],
      demo: () => "c1",
      history: createHistory(),
      upstream: async (path) => {
        if (path === "/v0/corpora/c1") return { status: 200, data: { name: "Corpus" } };
        if (path.startsWith("/v0/records?") || path === "/v0/records/removed") {
          const listing = path.includes("?");
          if (++pending <= 2) {
            if (pending === 2) started.resolve();
            await release.promise;
            // A late 404 must not invalidate an already restored Record.
            if (restored && !listing) return { status: 404 };
            return { status: 200, data: listing ? { items: [item] } : item };
          }
          if (!restored) return listing ? { status: 200, data: { items: [] } } : { status: 404 };
          return { status: 200, data: listing ? { items: [fresh] } : fresh };
        }
        if (path === "/v0/records/lookup") return { status: 405 };
        return { status: 200, data: imageVersion("restored", "Photo") };
      },
    });
    const read = () => Promise.all([
      explorer.page(new URLSearchParams()).then((page) => page.items.map((row) => row.version_id)),
      explorer.record("removed").then((data) => data.record.current_version_id, (error) => error.status),
    ]);
    const before = read();
    await started.promise;
    records.dropRecord("removed");
    const after = read();
    await new Promise((resolve) => setImmediate(resolve));
    release.resolve();
    assert.deepEqual(await before, [[], 404]);
    assert.deepEqual(await after, restored ? [["ver_restored"], "ver_restored"] : [[], 404]);
    assert.equal(pending, 4);
    assert.equal(records.sources.has("removed"), restored);
    assert.equal(records.getVersion("removed", item.current_version_id), undefined);
  }
});

test("Explorer cancels sibling version reads when a shared listing fails", async () => {
  const started = Promise.withResolvers();
  const release = Promise.withResolvers();
  const records = createRecordReads();
  const items = Array.from({ length: 20 }, (_, i) => imageRecord("r" + i, "c1"));
  const explorer = createExplorer({
    records,
    picked: async () => ["c1"],
    demo: () => "c1",
    history: createHistory(),
    upstream: async (path, _method, _body, _timeout, signal) => {
      if (path.startsWith("/v0/records?")) return { status: 200, data: { items } };
      if (path === "/v0/records/lookup") return { status: 405 };
      if (path === "/v0/records/r0/versions/ver_r0") {
        await started.promise;
        return { status: 503 };
      }
      if (path.includes("/versions/")) {
        started.resolve(signal);
        await release.promise;
        signal.throwIfAborted();
        return { status: 200, data: imageVersion(path.split("/")[3], "Photo") };
      }
      return { status: 200, data: { name: "Corpus" } };
    },
  });
  const page = explorer.page(new URLSearchParams());
  const sibling = await started.promise;
  await assert.rejects(page, { status: 503 });
  release.resolve();
  assert.equal(sibling.aborted, true);
  assert.equal(records.getVersion("r1", "ver_r1"), undefined);
});

// A fake engine of 100 Records in one corpus. Search "a" hits the first 50,
// "b" the next 50. `lookup` says how POST /v0/records/lookup answers:
// "supported", "405" (an engine before it) or "503" (a passing failure).
// Records in `hidden` are absent or inaccessible to the key, as the engine
// answers an ACL-restricted Record.
function lookupEngine({ lookup = "supported", hidden = new Set() } = {}) {
  const calls = [];
  const lookups = [];
  const ids = Array.from({ length: 100 }, (_, i) => `rec_${String(i).padStart(2, "0")}`);
  const record = (id) => imageRecord(id, "c1");
  const version = (id, i) =>
    imageVersion(id, `Title ${id}`, `2026-10-${String(1 + (i % 28)).padStart(2, "0")}T08:00:00Z`, { withBlob: i % 2 === 0 });
  const versionOf = new Map(ids.map((id, i) => [`ver_${id}`, version(id, i)]));
  const notFound = { status: 404, data: { code: "not_found", message: "not found", retryable: false } };
  const upstream = async (path, method = "GET", body) => {
    calls.push(`${method} ${path.split("?")[0]}`);
    if (path === "/v0/corpora/c1") return { status: 200, data: { name: "Corpus", effective_retrieval: { fields: [] } } };
    if (path === "/v0/search") {
      const from = body.query === "b" ? 50 : 0;
      return {
        status: 200,
        data: { items: ids.slice(from, from + 50).map((id, i) => ({ record_id: id, version_id: `ver_${id}`, rank: i + 1, score: 1 - i / 100 })) },
      };
    }
    if (path.startsWith("/v0/records?")) return { status: 200, data: { items: ids.slice(0, 25).map(record) } };
    if (path === "/v0/records/lookup") {
      lookups.push(body);
      if (lookup === "405") return { status: 405, data: { code: "method_not_allowed", message: "method not allowed", retryable: false } };
      if (lookup === "503") return { status: 503, data: { code: "content_unavailable", message: "content unavailable", retryable: true } };
      return {
        status: 200,
        data: {
          items: body.items.map((entry, index) =>
            hidden.has(entry.record_id)
              ? { index, error: notFound.data }
              : { index, record: record(entry.record_id), ...(entry.version_id ? { version: versionOf.get(entry.version_id) } : {}) },
          ),
        },
      };
    }
    const [, , , id, , vid] = path.split("/");
    if (hidden.has(id)) return notFound;
    if (vid) return { status: 200, data: versionOf.get(vid) };
    return { status: 200, data: record(id) };
  };
  const explorer = createExplorer({ upstream, picked: async () => ["c1"], demo: () => "c1", history: createHistory() });
  // Calls a search or a page made to read its documents, the corpus description aside.
  const reads = () => calls.filter((c) => !c.includes("/v0/corpora/"));
  return { explorer, calls, reads, lookups };
}

// A cold 50-hit search reads its rows with one lookup: two calls instead of
// 101, rendering exactly the rows the single reads render.
test("Explorer cold search reads its 50 rows with one lookup and renders the rows the single reads render", async () => {
  const batched = lookupEngine();
  const page = await batched.explorer.page(new URLSearchParams({ q: "a" }));
  assert.deepEqual(batched.reads(), ["POST /v0/search", "POST /v0/records/lookup"]);
  assert.equal(batched.calls.length, 3, "the search, the lookup and the corpus description");
  assert.equal(batched.lookups[0].items.length, 50);
  assert.deepEqual(batched.lookups[0].items[0], { record_id: "rec_00", version_id: "ver_rec_00" });
  assert.equal(page.items.length, 50);

  const single = lookupEngine({ lookup: "405" });
  const before = await single.explorer.page(new URLSearchParams({ q: "a" }));
  assert.equal(single.reads().length, 102, "the search, the refused lookup, then 50 Record and 50 Version reads");
  assert.deepEqual(page, before);

  // Warm legacy hits on a subsequent query only recheck the Records.
  await batched.explorer.page(new URLSearchParams({ q: "a2" }));
  assert.deepEqual(batched.reads().slice(2), ["POST /v0/search", "POST /v0/records/lookup"]);
  assert.equal(batched.lookups[1].items.length, 50);
  assert.ok(batched.lookups[1].items.every((item) => !item.version_id));
});

// An entry the key may not read is left out as its single reads leave it out,
// without reading it again one by one.
test("Explorer lookup leaves out the Records the key may not read, as the single reads do", async () => {
  const hidden = new Set(["rec_03", "rec_07"]);
  const batched = lookupEngine({ hidden });
  const page = await batched.explorer.page(new URLSearchParams({ q: "a" }));
  assert.deepEqual(batched.reads(), ["POST /v0/search", "POST /v0/records/lookup"]);
  assert.equal(page.items.length, 48);
  assert.ok(!page.items.some((item) => hidden.has(item.record_id)));
  const single = lookupEngine({ hidden, lookup: "405" });
  assert.deepEqual(page, await single.explorer.page(new URLSearchParams({ q: "a" })));
});

// An engine without the lookup read (rolling upgrade) is read one by one and
// not asked again for a while; a passing failure is retried on the next page.
test("Explorer falls back to single reads when the engine has no lookup or fails it", async () => {
  const old = lookupEngine({ lookup: "405" });
  await old.explorer.page(new URLSearchParams({ q: "a" }));
  const second = await old.explorer.page(new URLSearchParams({ q: "b" }));
  assert.equal(second.items.length, 50);
  assert.equal(old.lookups.length, 1, "a 405 is remembered");
  assert.equal(old.reads().filter((c) => c.startsWith("GET /v0/records/")).length, 200);

  const failing = lookupEngine({ lookup: "503" });
  const page = await failing.explorer.page(new URLSearchParams({ q: "a" }));
  assert.equal(page.items.length, 50);
  await failing.explorer.page(new URLSearchParams({ q: "b" }));
  assert.equal(failing.lookups.length, 2, "a 503 is not remembered");
});

// Browsing reads a page's 25 Versions with one lookup too.
test("Explorer browse reads a page's Versions with one lookup", async () => {
  const batched = lookupEngine();
  const page = await batched.explorer.page(new URLSearchParams());
  assert.deepEqual(batched.reads(), ["GET /v0/records", "POST /v0/records/lookup"]);
  assert.equal(page.items.length, 25);
  const single = lookupEngine({ lookup: "405" });
  assert.deepEqual(page, await single.explorer.page(new URLSearchParams()));
});

// A fake engine whose search hits `ids` in c1 and whose lookup answers through
// `answer(body)`; every other Record read answers 404.
function cachedVersionEngine(ids, answer) {
  const lookups = [];
  const gets = [];
  const upstream = async (path, method = "GET", body) => {
    if (path === "/v0/corpora/c1") return { status: 200, data: { name: "Corpus", effective_retrieval: { fields: [] } } };
    if (path === "/v0/search")
      return { status: 200, data: { items: ids.map((id, i) => ({ record_id: id, version_id: `ver_${id}`, rank: i + 1 })) } };
    if (path === "/v0/records/lookup") {
      lookups.push(body);
      return { status: 200, data: { items: answer(body) } };
    }
    gets.push(`${method} ${path}`);
    return { status: 404, data: { code: "not_found", message: "not found", retryable: false } };
  };
  const explorer = createExplorer({ upstream, picked: async () => ["c1"], demo: () => "c1", history: createHistory() });
  return { explorer, lookups, gets };
}

const lookupVersion = (id) => imageVersion(id, `Title ${id}`, "2026-10-01T08:00:00Z", { withBlob: false });

test("Explorer rechecks withdrawal before serving a cached Version from a legacy hit", async () => {
  let withdrawn = false;
  const engine = cachedVersionEngine(["rec_a"], (body) =>
    body.items.map((entry, index) => ({
      index,
      record: { ...imageRecord(entry.record_id, "c1"), withdrawn },
      ...(entry.version_id ? { version: lookupVersion(entry.record_id) } : {}),
    })),
  );
  const search = (q) => engine.explorer.page(new URLSearchParams({ q }));
  assert.equal((await search("a")).items.length, 1);
  withdrawn = true;
  assert.equal((await search("b")).items.length, 0);
  assert.deepEqual(engine.lookups[1].items, [{ record_id: "rec_a" }]);
  withdrawn = false;
  assert.equal((await search("c")).items.length, 1);
  assert.deepEqual(engine.lookups[2].items, [{ record_id: "rec_a", version_id: "ver_rec_a" }]);
  assert.deepEqual(engine.gets, []);
});

// An answer whose index is not an in-range integer is matched by its position,
// never to an Array property such as toString.
test("Explorer lookup matches an answer with an invalid index by its position", async () => {
  const ids = ["rec_a", "rec_b", "rec_c", "rec_d", "rec_e", "rec_f"];
  const invalid = ["toString", "__proto__", "1", 99, -1, 1.5];
  const engine = cachedVersionEngine(ids, (body) =>
    body.items.map((entry, position) => ({
      index: invalid[position],
      record: imageRecord(entry.record_id, "c1"),
      version: lookupVersion(entry.record_id),
    })),
  );
  const page = await engine.explorer.page(new URLSearchParams({ q: "a" }));
  assert.deepEqual(engine.gets, [], "every answer must fill the caches of its own entry");
  assert.deepEqual(
    page.items.map((item) => item.record_id),
    ids,
  );
});

test("Explorer page runs corpus() concurrently with search() and avoids duplicate hydration passes", async () => {
  let searchStarted = false;
  let corpusStartedBeforeSearchResolved = false;
  let releaseSearch;
  let releaseCorpus;
  const searchGate = new Promise((resolve) => {
    releaseSearch = resolve;
  });
  const corpusGate = new Promise((resolve) => {
    releaseCorpus = resolve;
  });
  let lookupCalls = 0;
  let singleRecordCalls = 0;

  const explorer = createExplorer({
    upstream: async (path, method, body) => {
      if (path === "/v0/search" && method === "POST") {
        searchStarted = true;
        await searchGate;
        return {
          status: 200,
          data: {
            items: [
              { record_id: "rec_1", version_id: "ver_rec_1", rank: 1, score: 0.9 },
              { record_id: "rec_2", version_id: "ver_rec_2", rank: 2, score: 0.8 },
            ],
          },
        };
      }
      if (path === "/v0/corpora/c1") {
        corpusStartedBeforeSearchResolved = searchStarted;
        await corpusGate;
        return {
          status: 200,
          data: {
            name: "Parallel Corpus",
            effective_retrieval: {
              fields: [{ name: "desk", type: "string", roles: ["filter"], source_pointer: "/extensions/custom/data/desk" }],
            },
          },
        };
      }
      if (path === "/v0/records/lookup" && method === "POST") {
        lookupCalls++;
        return {
          status: 200,
          data: {
            items: body.items.map((entry, index) => ({
              index,
              record: imageRecord(entry.record_id, "c1"),
              version: {
                ...imageVersion(entry.record_id, `Title ${entry.record_id}`),
                extensions: { custom: { data: { desk: "maritime" } } },
              },
            })),
          },
        };
      }
      if (path.startsWith("/v0/records/")) singleRecordCalls++;
      return { status: 404, data: {} };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
    history: createHistory(),
  });

  const pending = explorer.page(new URLSearchParams({ q: "harbor" }));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(searchStarted, true);
  assert.equal(
    corpusStartedBeforeSearchResolved,
    true,
    "corpus(id) must start concurrently with search() instead of waiting for search() to resolve",
  );
  releaseCorpus();
  releaseSearch();
  const page = await pending;
  assert.equal(lookupCalls, 1, "search must hydrate once with a single lookup call");
  assert.equal(singleRecordCalls, 0, "no duplicate single-record hydration calls may run after lookup");
  assert.deepEqual(
    page.items.map((item) => [item.record_id, item.metadata.desk]),
    [
      ["rec_1", ["maritime"]],
      ["rec_2", ["maritime"]],
    ],
  );

  // When search() rejects, its error takes precedence and any in-flight cold corpus() read is aborted.
  let corpusAborted = false;
  const failingExplorer = createExplorer({
    upstream: async (path, _method, _body, _timeout, signal) => {
      if (path === "/v0/search") {
        return { status: 422, data: { code: "filter_too_broad" } };
      }
      if (path === "/v0/corpora/c_slow") {
        return new Promise((_resolve, reject) => {
          signal?.addEventListener("abort", () => {
            corpusAborted = true;
            reject(signal.reason);
          });
        });
      }
      return { status: 404, data: {} };
    },
    picked: async () => ["c_slow"],
    demo: () => "c_slow",
    history: createHistory(),
  });
  await assert.rejects(
    failingExplorer.page(new URLSearchParams({ q: "harbor" })),
    (err) => err.status === 422 && err.code === "filter_too_broad",
  );
  assert.equal(corpusAborted, true, "failing search must abort orphaned in-flight corpus read");
});

test("Explorer resumes a split modality listing through empty upstream pages without reordering corpora", async () => {
  const reads = [];
  const missing = { corpus_id: "unmapped", fields: ["desk"] };
  const explorer = createExplorer({
    upstream: async (path) => {
      if (path.startsWith("/v0/records?")) {
        const query = new URL(path, "http://local").searchParams;
        const corpus = query.get("corpus_ids");
        reads.push(query);
        if (corpus.includes(",") || (corpus === "wide" && query.has("modality")))
          return { status: 422, data: { code: "filter_too_broad" } };
        // A broad corpus has an image, but scanning it too early would
        // replace the pending cursor and make both newer images unreachable.
        if (corpus === "wide") return { status: 200, data: { items: [imageRecord("rec_wide", "wide")] } };
        if (corpus === "unmapped") return { status: 200, data: { items: [], excluded_corpora: [missing] } };
        if (corpus === "unavailable") return { status: 503, data: { code: "unavailable" } };
        if (corpus === "first") {
          const cursor = Number(query.get("page_cursor"));
          if (cursor < 4) return { status: 200, data: { items: [], next_page_cursor: String(cursor + 1) } };
          return { status: 200, data: { items: [imageRecord("rec_new", "first")] } };
        }
        return { status: 200, data: { items: [imageRecord("rec_old", "second")] } };
      }
      if (path === "/v0/records/rec_old/versions/ver_rec_old")
        return { status: 200, data: imageVersion("rec_old", "Old photo", "2026-10-04T08:00:00Z") };
      if (path === "/v0/records/rec_new/versions/ver_rec_new")
        return { status: 200, data: imageVersion("rec_new", "New photo", "2026-10-05T08:00:00Z") };
      if (path === "/v0/records/rec_wide/versions/ver_rec_wide")
        return { status: 200, data: imageVersion("rec_wide", "Archive photo", "2026-10-01T08:00:00Z") };
      return { status: 200, data: { effective_retrieval: { fields: [] } } };
    },
    picked: async (params) => params.get("corpora").split(","),
    demo: () => "first",
    history: { note() {}, of: () => [] },
  });
  for (const { corpora, metadata, excluded } of [
    {
      corpora: "first,second,unavailable,unmapped",
      metadata: [{ field: "desk", any_of: ["news"] }],
      excluded: [missing, { corpus_id: "unavailable", reason: "unavailable", fields: [] }],
    },
    {
      corpora: "wide,first,second",
      excluded: [{ corpus_id: "wide", reason: "filter_too_broad", fields: [] }],
    },
  ]) {
    reads.length = 0;
    const params = new URLSearchParams({ modality: "image", corpora });
    if (metadata) params.set("metadata", JSON.stringify(metadata));
    const first = await explorer.page(params);
    assert.deepEqual(first.items, []);
    assert.ok(first.next_cursor);
    assert.deepEqual(first.excluded_corpora, excluded);
    params.set("cursor", first.next_cursor);
    const next = await explorer.page(params);
    assert.deepEqual(idsOf(next), ["rec_new", "rec_old"]);
    assert.equal(next.next_cursor, undefined);
    assert.deepEqual(next.excluded_corpora, excluded);
    const lane = (id) => reads.filter((query) => query.get("corpus_ids") === id);
    for (const { corpus_id } of excluded) assert.equal(lane(corpus_id).length, 1);
    assert.deepEqual(lane("first").map((query) => query.get("page_cursor")), [null, "1", "2", "3", "4"]);
    for (const query of reads) {
      assert.equal(query.get("modality"), "image");
      assert.deepEqual(JSON.parse(query.get("metadata")), metadata ?? null);
    }
  }
});

test("text search retries only the native modality refusal with legacy source types", async () => {
  const filters = [];
  const explorer = createExplorer({
    upstream: async (path, _method, body) => {
      if (path !== "/v0/search") return { status: 200, data: { name: "Example corpus" } };
      filters.push(body.filter);
      if (body.filter.modalities) return { status: 422, data: { code: "modality_filter_unavailable" } };
      return { status: 200, data: { items: [] } };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
  });
  const predicate = { field: "metadata.language", any_of: ["fr"] };
  const params = new URLSearchParams({ q: "port", modality: "text", metadata: JSON.stringify([predicate]) });
  assert.equal((await explorer.page(params)).fallback, "source_type_metadata");
  assert.deepEqual(filters, [
    { modalities: ["text"], metadata: [predicate] },
    { metadata: [
      predicate,
      { field: "metadata.source_type", any_of: ["news_item", "rss", "document", "mail", "social", "text", "article", "web"] },
    ] },
  ]);
});

test("Explorer search fallback intersects selected source types with the requested modality", async () => {
  const searches = [];
  const explorer = createExplorer({
    upstream: async (path, _method, body) => {
      if (path !== "/v0/search") return { status: 200, data: { name: "Example corpus" } };
      searches.push(body.filter);
      if (body.filter.modalities) return { status: 422, data: { code: "modality_filter_unavailable" } };
      return { status: 200, data: { items: [] } };
    },
    picked: async () => ["c1"],
    demo: () => "c1",
  });
  const ask = (modality, anyOf) => explorer.page(new URLSearchParams({
    q: "port", modality, metadata: JSON.stringify([{ field: "metadata.source_type", any_of: anyOf }]),
  }));
  await ask("text", ["image", "rss"]);
  await ask("image", ["rss", "photo"]);
  const imageOnly = await ask("text", ["image"]);
  const textOnly = await ask("image", ["rss"]);
  assert.deepEqual(searches, [
    { modalities: ["text"], metadata: [{ field: "metadata.source_type", any_of: ["image", "rss"] }] },
    { metadata: [{ field: "metadata.source_type", any_of: ["rss"] }] },
    { modalities: ["image"], metadata: [{ field: "metadata.source_type", any_of: ["rss", "photo"] }] },
    { metadata: [{ field: "metadata.source_type", any_of: ["photo"] }] },
    { modalities: ["text"], metadata: [{ field: "metadata.source_type", any_of: ["image"] }] },
    { modalities: ["image"], metadata: [{ field: "metadata.source_type", any_of: ["rss"] }] },
  ]);
  assert.deepEqual([imageOnly.items, textOnly.items], [[], []]);
});

test("rich hits render Explorer rows, hydrate only legacy hits and fetch manifests on open", async () => {
  const reads = [];
  const source = { corpus_id: "c1", namespace: "example", record_key: "note" };
  const accepted = "2025-06-02T09:00:00Z";
  const manifest = imageVersion("inline", "Manifest title", accepted, { withBlob: false });
  const upstream = async (path, _method, body) => {
    if (path === "/v0/corpora/c1") {
      return { status: 200, data: {
        name: "Example corpus",
        effective_retrieval: { fields: [
          { name: "desk", type: "string", roles: ["filter"], source_pointer: "/extensions/quivr.metadata/data/source" },
        ] },
      } };
    }
    reads.push([path, body]);
    if (path === "/v0/search") {
      const inline = {
        record_id: "inline", version_id: "ver_inline", rank: 2, source, title: " Port  update ",
        text: " Harbor   traffic resumed. ", common_metadata: {
          language: "en", subjects: ["shipping"], published_at: "2025-06-01T08:00:00Z", source: "Dispatch",
        },
        accepted_at: accepted, link: "https://example.org/port", score: 0.8, modality: "text",
        media: { part_key: "photo", blob_id: "blob_inline", media_type: "image/jpeg", width: 640, height: 480 },
      };
      return { status: 200, data: { items: [
        inline,
        { record_id: "legacy", version_id: "ver_legacy", rank: 1 },
        { ...inline, record_id: "private", source: { ...source, corpus_id: "c2" } },
      ] } };
    }
    if (path === "/v0/records/lookup") {
      return { status: 200, data: { items: [{
        record: imageRecord("legacy", "c1"),
        version: imageVersion("legacy", "Legacy item", accepted),
      }] } };
    }
    if (path === "/v0/records/inline") return { status: 200, data: imageRecord("inline", "c1") };
    if (path === "/v0/records/inline/versions/ver_inline") return { status: 200, data: manifest };
    return { status: 404, data: {} };
  };
  const explorer = createExplorer({
    upstream, picked: async () => ["c1"], readable: async () => ["c1"], demo: () => "c1", history: createHistory(),
  });
  const page = await explorer.page(new URLSearchParams({ q: "port" }));
  assert.deepEqual(page.items.map(({ record_id, title }) => [record_id, title]), [
    ["legacy", "Legacy item"], ["inline", "Port update"],
  ]);
  assert.deepEqual(reads, [
    ["/v0/search", { query: "port", corpus_ids: ["c1"], limit: 50 }],
    ["/v0/records/lookup", { items: [{ record_id: "legacy", version_id: "ver_legacy" }] }],
  ]);
  assert.deepEqual(page.items[1], {
    record_id: "inline", version_id: "ver_inline", corpus_id: "c1", namespace: "example",
    title: "Port update", excerpt: "Harbor traffic resumed.",
    published_at: "2025-06-01T08:00:00.000Z", received_at: accepted, link: "https://example.org/port",
    media: { part_key: "photo", blob_id: "blob_inline", media_type: "image/jpeg", width: 640, height: 480 },
    metadata: {
      "metadata.language": ["en"], "metadata.published_at": ["2025-06-01T08:00:00Z"],
      "metadata.source": ["Dispatch"], "metadata.subjects": ["shipping"], desk: ["Dispatch"],
    },
    version: 1, modality: "text", score: 0.8,
  });

  const detail = await explorer.record("inline");
  assert.equal(detail.version.manifest.parts[0].content.text, "Manifest title");
  assert.ok(reads.some(([path]) => path === "/v0/records/inline/versions/ver_inline"));
});

test("inline hits render without lookup even with custom corpus fields, omitted common_metadata, or failed corpus describe", async () => {
  const lookups = [];
  const source = { corpus_id: "c1", namespace: "example", record_key: "note" };
  let corpusStatus = 200;
  const explorer = createExplorer({
    upstream: async (path, method, body) => {
      if (path === "/v0/corpora/c1") {
        if (corpusStatus !== 200) return { status: corpusStatus, data: {} };
        return {
          status: 200,
          data: {
            name: "Custom Corpus",
            effective_retrieval: {
              fields: [
                { name: "desk", type: "string", roles: ["filter"], source_pointer: "/extensions/custom/data/desk" },
              ],
            },
          },
        };
      }
      if (path === "/v0/search") {
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: "inline_custom",
                version_id: "ver_custom",
                rank: 1,
                source,
                title: "Custom corpus headline",
                text: "Lead paragraph rendered inline.",
                common_metadata: { language: "en", source: "Wire" },
              },
              {
                record_id: "inline_no_meta",
                version_id: "ver_no_meta",
                rank: 2,
                source,
                title: "Omitted metadata hit",
                excerpt: { text: "Excerpt text without common_metadata." },
              },
            ],
          },
        };
      }
      if (path === "/v0/records/lookup" && method === "POST") {
        lookups.push(body.items);
        return { status: 200, data: { items: [] } };
      }
      assert.fail(`Unexpected upstream request: ${method} ${path}`);
    },
    picked: async () => ["c1"],
    readable: async () => ["c1"],
    demo: () => "c1",
    history: createHistory(),
  });

  // 1. Custom own filter field outside quivr.metadata + omitted common_metadata both skip lookup.
  const page = await explorer.page(new URLSearchParams({ q: "port" }));
  assert.deepEqual(lookups, []);
  assert.deepEqual(
    page.items.map(({ record_id, title, excerpt, metadata }) => ({ record_id, title, excerpt, metadata })),
    [
      {
        record_id: "inline_custom",
        title: "Custom corpus headline",
        excerpt: "Lead paragraph rendered inline.",
        metadata: { "metadata.language": ["en"], "metadata.source": ["Wire"] },
      },
      {
        record_id: "inline_no_meta",
        title: "Omitted metadata hit",
        excerpt: "Excerpt text without common_metadata.",
        metadata: {},
      },
    ],
  );

  // 2. Even when corpus describe fails (503), inline hits still render without lookup.
  explorer.dropCorpora(new Set(["c1"]));
  corpusStatus = 503;
  const degradedCorpusPage = await explorer.page(new URLSearchParams({ q: "harbor" }));
  assert.deepEqual(lookups, []);
  assert.deepEqual(
    degradedCorpusPage.items.map(({ record_id, title }) => [record_id, title]),
    [
      ["inline_custom", "Custom corpus headline"],
      ["inline_no_meta", "Omitted metadata hit"],
    ],
  );
});

test("fast common facets share a warmed sample across orderings and refresh it without blocking", async (t) => {
  let now = 100_000;
  t.mock.method(Date, "now", () => now);
  const paths = [];
  const posts = [];
  let engine = Promise.withResolvers();
  let started = Promise.withResolvers();
  const explorer = createExplorer({
    upstream: async (path, _method, body) => {
      paths.push(path);
      if (path !== "/v0/facets") return { status: 200, data: { name: "Example corpus" } };
      posts.push(body);
      started.resolve();
      const { count, approximate } = await engine.promise;
      return { status: 200, data: {
        approximate,
        items: body.fields.map(({ field }) => ({ field, buckets: [at("value", count)] })),
      } };
    },
    readable: async () => ["c1", "c2"],
    picked: async (params) => params.get("corpora").split(","),
    demo: () => "c1",
  });
  const params = new URLSearchParams("corpora=c2,c1&fields=metadata.country,metadata.language,metadata.subjects&accuracy=fast");
  const controller = new AbortController();
  const first = explorer.warmDefaultFacets(controller.signal);
  await started.promise;
  const second = explorer.facets(params);
  await new Promise(setImmediate);
  controller.abort();
  await assert.rejects(first, { name: "AbortError" });
  engine.resolve({ count: 42, approximate: true });
  const cold = await second;
  assert.deepEqual(paths, ["/v0/facets"], "common fields must skip corpus descriptions");
  assert.deepEqual(posts, [{
    corpus_ids: ["c1", "c2"], accuracy: "fast",
    fields: [
      { field: "metadata.language", limit: 100 },
      { field: "metadata.subjects", limit: 100 },
      { field: "metadata.country", limit: 100 },
    ],
  }]);
  assert.equal(cold.approximate, true);
  assert.deepEqual(cold.fields.map(({ field, values }) => [field, values[0].count]), [
    ["metadata.country", 42], ["metadata.language", 42], ["metadata.subjects", 42],
  ]);
  assert.deepEqual(await explorer.facets(params), cold);
  assert.equal(posts.length, 1);

  now += 20_001;
  engine = Promise.withResolvers();
  started = Promise.withResolvers();
  const stale = await explorer.facets(params);
  await started.promise;
  assert.deepEqual(stale, cold);
  assert.deepEqual(await explorer.facets(params), cold);
  assert.equal(posts.length, 2);
  engine.resolve({ count: 43, approximate: false });
  // Drain the completed refresh before reading the replacement snapshot.
  await new Promise(setImmediate);
  now += 59_000;
  const snapshot = await explorer.facets(params);
  assert.equal(snapshot.approximate, undefined);
  assert.deepEqual(snapshot.fields.map((f) => f.values[0].count), [43, 43, 43]);
  assert.equal(posts.length, 2);

  const invalid = new URLSearchParams("corpora=c1&fields=metadata.language,metadata.unknown&accuracy=fast");
  await assert.rejects(explorer.facets(invalid), { status: 422 });
  assert.equal(posts.length, 2);

  explorer.dropCorpora(new Set(["c2"]));
  engine = Promise.withResolvers();
  engine.resolve({ count: 44, approximate: false });
  assert.deepEqual((await explorer.facets(params)).fields.map((f) => f.values[0].count), [44, 44, 44]);
});

test("Explorer modality=text excludes captioned image/photo records while preserving pure text articles", async () => {
  const explorer = createExplorer({
    upstream: async (path, _method, _body) => {
      if (path.startsWith("/v0/corpora/")) {
        return { status: 200, data: { name: "Mixed", effective_retrieval: { fields: [] } } };
      }
      if (path === "/v0/search") {
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: "rec_photo_media",
                version_id: "ver_photo_media",
                rank: 1,
                score: 0.95,
                modality: "text",
                title: "Chocolate ganache display",
                text: "This photograph shows chocolate ganaches.",
                source: { corpus_id: "c_mixed" },
                common_metadata: { language: "en", source_type: "photo" },
                media: { part_key: "image", media_type: "image/jpeg" },
              },
              {
                record_id: "rec_photo_source_type",
                version_id: "ver_photo_source_type",
                rank: 2,
                score: 0.90,
                modality: "text",
                title: "Cocoa pods harvest",
                text: "Photo caption without inline media descriptor.",
                source: { corpus_id: "c_mixed" },
                common_metadata: { language: "en", source_type: "image" },
              },
              {
                record_id: "rec_article",
                version_id: "ver_article",
                rank: 3,
                score: 0.85,
                modality: "text",
                title: "Cocoa prices rise after dry season",
                text: "Article body text about cocoa markets.",
                source: { corpus_id: "c_mixed" },
                common_metadata: { language: "fr", source_type: "news_item" },
              },
            ],
          },
        };
      }
      return { status: 200, data: {} };
    },
    picked: async () => ["c_mixed"],
    demo: () => "c_mixed",
    history: { note() {}, of: () => [] },
  });

  const textPage = await explorer.page(new URLSearchParams({ q: "chocolate", modality: "text" }));
  assert.deepEqual(textPage.items.map((item) => item.record_id), ["rec_article"]);
  const allPage = await explorer.page(new URLSearchParams({ q: "chocolate", modality: "all" }));
  assert.equal(allPage.items.length, 3);
});

test("image search hit without inline title or text prefetches Version and prefers caption over slugline body", async () => {
  const lookups = [];
  const source = { corpus_id: "c_photos", namespace: "photos", record_key: "wire%3A2026%3APH-123" };
  const fullVersion = {
    record_id: "rec_img",
    version_id: "ver_img",
    accepted_at: "2026-11-01T10:00:00Z",
    manifest: {
      parts: [
        { key: "slugline-1", role: "body", content: { kind: "text", text: "WIRE-FESTIVAL-DANCERS-PARADE" } },
        { key: "headline-1", role: "title", content: { kind: "text", text: "Dancers celebrate autumn festival" } },
        {
          key: "caption-1",
          role: "caption",
          content: { kind: "text", text: "Performers in colorful dresses dance in the town square during the festival." },
        },
        { key: "media", role: "image", content: { kind: "blob", blob_id: "blob_img", media_type: "image/jpeg" } },
      ],
    },
    extensions: {
      "quivr.metadata": {
        data: {
          language: "en",
          published_at: "2026-11-01T00:00:00Z",
          source: "Example Wire",
          source_type: "photo",
          author: ["Sam Photographer"],
          place: ["River City"],
          country: ["EXM"],
          subjects: ["culture", "festival"],
        },
      },
    },
  };
  const explorer = createExplorer({
    upstream: async (path, method, body) => {
      if (path === "/v0/corpora/c_photos") {
        return { status: 200, data: { name: "Photos", effective_retrieval: { fields: [] } } };
      }
      if (path === "/v0/search") {
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: "rec_img",
                version_id: "ver_img",
                rank: 1,
                modality: "image",
                source,
                excerpt: { text: "" },
                common_metadata: {
                  language: "en",
                  published_at: "2026-11-01T00:00:00Z",
                  source: "Example Wire",
                  source_type: "photo",
                },
                media: { part_key: "media", blob_id: "blob_img", media_type: "image/jpeg", width: 1024, height: 683 },
              },
            ],
          },
        };
      }
      if (path === "/v0/records/lookup" && method === "POST") {
        lookups.push(body.items);
        return { status: 200, data: { items: [{ record: { record_id: "rec_img", source }, version: fullVersion }] } };
      }
      assert.fail(`Unexpected upstream request: ${method} ${path}`);
    },
    picked: async () => ["c_photos"],
    readable: async () => ["c_photos"],
    demo: () => "c_photos",
    history: createHistory(),
  });

  const page = await explorer.page(new URLSearchParams({ q: "dancing", modality: "image" }));
  assert.deepEqual(lookups, [[{ record_id: "rec_img", version_id: "ver_img" }]]);
  assert.equal(page.items.length, 1);
  assert.equal(page.items[0].title, "Dancers celebrate autumn festival");
  assert.equal(
    page.items[0].excerpt,
    "Performers in colorful dresses dance in the town square during the festival.",
  );
  assert.deepEqual(page.items[0].metadata["metadata.author"], ["Sam Photographer"]);
});

test("corpus counts and image capability refresh without blocking the corpus picker", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  let count = Promise.withResolvers();
  let countCalls = 0;
  const explorer = createExplorer({
    readable: async () => ["text"],
    demo: () => "text",
    upstream: async (path) => {
      const url = new URL(path, "http://fixture");
      if (url.pathname === "/v0/records/count") {
        countCalls++;
        return count.promise;
      }
      if (url.pathname === "/v0/records") {
        assert.equal(url.searchParams.get("limit"), "1");
        assert.equal(url.searchParams.get("modality"), "image");
        return { status: 200, data: { items: [] } };
      }
      assert.equal(path, "/v0/corpora/text");
      return { status: 200, data: { name: "Text archive" } };
    },
  });
  const cold = await explorer.corpora();
  assert.equal(cold.items[0].documents, undefined);
  assert.equal(cold.counts_refreshing, true);
  const initial = explorer.corpora({ waitForCounts: true });
  count.resolve({ status: 200, data: { count: 12 } });
  const [first] = (await initial).items;
  assert.equal(first.documents, 12);
  assert.equal(first.has_images, false);

  t.mock.timers.tick(60_000);
  count = Promise.withResolvers();
  const stale = await explorer.corpora();
  assert.equal(stale.items[0].documents, 12);
  assert.equal(stale.counts_refreshing, true);
  const pending = explorer.corpora({ waitForCounts: true });
  count.resolve({ status: 200, data: { count: 15 } });
  assert.equal((await pending).items[0].documents, 15);
  assert.equal(countCalls, 2);

  explorer.dropCorpora(new Set(["text"]));
  count = Promise.withResolvers();
  assert.equal((await explorer.corpora()).items[0].documents, undefined);
  count.resolve({ status: 200, data: { count: 8 } });
});


test("a dropped corpus cannot seed counts after its pending description settles", async () => {
  const description = Promise.withResolvers();
  const started = Promise.withResolvers();
  let ids = ["archive"];
  const explorer = createExplorer({
    readable: async () => ids,
    demo: () => "demo",
    upstream: async (path) => {
      assert.equal(path, "/v0/corpora/archive");
      started.resolve();
      return description.promise;
    },
  });
  const pending = explorer.corpora();
  await started.promise;
  ids = [];
  explorer.dropCorpora(new Set(["archive"]));
  description.resolve({ status: 200, data: { name: "Archive" } });
  assert.deepEqual((await pending).items, []);
});

// Audio (THE-32683): the audio-transcribe plugin's transcript and the
// engine's SearchHit.temporal reach the list as one audio descriptor.
test("Explorer modality=audio searches audio passages and describes the recording apart from image media", async () => {
  const sent = [];
  const audioVersion = {
    version_id: "ver_rec_talk",
    accepted_at: "2026-10-05T08:00:00Z",
    manifest: {
      parts: [
        { key: "audio", role: "source", content: { kind: "blob", blob_id: "blob_talk", media_type: "audio/mpeg" } },
        { key: "body-1", role: "body", parent_key: "audio", content: { kind: "text", text: "Bonjour à tous. Le budget du port est voté. Merci." } },
      ],
    },
    extensions: {
      "audio-transcribe.transcript": {
        schema_version: "1",
        data: {
          version: "1",
          model: "fixture-model",
          language: "fr",
          duration_ms: 296000,
          transcript_mode: "clean",
          segments: [
            { part_key: "body-1", start_rune: 0, end_rune: 15, start_ms: 0, end_ms: 4000, text: "Bonjour à tous." },
            { part_key: "body-1", start_rune: 16, end_rune: 42, start_ms: 252000, end_ms: 256500, text: "Le budget du port est voté." },
            { part_key: "body-1", start_rune: 43, end_rune: 49, start_ms: 256500, end_ms: 258000, text: "Merci." },
          ],
        },
      },
    },
  };
  const explorer = createExplorer({
    upstream: async (path, _method, body) => {
      if (path === "/v0/search") {
        sent.push(body);
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: "rec_talk",
                version_id: "ver_rec_talk",
                rank: 1,
                modality: "audio",
                excerpt: { text: "Le budget du port est voté.", start: 16, end: 42, coordinate_system: "unicode_codepoint" },
                media: {
                  part_key: "audio",
                  media_type: "audio/mpeg",
                  blob_id: "blob_talk",
                  modality: "audio",
                  content_path: "/v0/records/rec_talk/versions/ver_rec_talk/parts/audio/content",
                  duration_ms: 296000,
                },
                temporal: { unit: "milliseconds", start_ms: 252000, end_ms: 256500 },
              },
            ],
          },
        };
      }
      if (path === "/v0/records/rec_talk")
        return {
          status: 200,
          data: {
            record_id: "rec_talk",
            source: { corpus_id: "talks", namespace: "web-demo", record_key: "audio/n/talk.mp3" },
            withdrawn: false,
            current_version_id: "ver_rec_talk",
          },
        };
      if (path === "/v0/records/rec_talk/versions/ver_rec_talk") return { status: 200, data: audioVersion };
      return { status: 200, data: { name: "Talks", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["talks"],
    demo: () => "talks",
    history: { note() {}, of: () => [] },
  });

  const page = await explorer.page(new URLSearchParams({ q: "budget", modality: "audio" }));
  assert.equal(sent.length, 1);
  assert.deepEqual(sent[0].filter, { modalities: ["audio"] });
  assert.equal(page.items.length, 1);
  const [item] = page.items;
  // Audio never stands in for an image: the gallery and the lightbox read media.
  assert.equal(item.media, undefined);
  assert.deepEqual(item.audio, {
    part_key: "audio",
    media_type: "audio/mpeg",
    duration_ms: 296000,
    language: "fr",
    segments: 3,
    match: { start_ms: 252000, end_ms: 256500, text: "Le budget du port est voté." },
  });
  assert.equal(item.modality, "audio");
});

// Diarization: the card counts the speakers who take a turn, as the player's filter lists them.
test("Explorer describes a diarized recording with its speaker count, and an undiarized one without", async () => {
  const transcriptVersion = (id, data) => ({
    version_id: `ver_${id}`,
    accepted_at: "2026-10-05T08:00:00Z",
    manifest: { parts: [{ key: "audio", role: "source", content: { kind: "blob", blob_id: `blob_${id}`, media_type: "audio/wav" } }] },
    extensions: { "audio-transcribe.transcript": { schema_version: "1", data: { version: "1", ...data } } },
  });
  const versions = {
    rec_duo: transcriptVersion("rec_duo", {
      speakers: ["speaker_0", "speaker_1", "speaker_9"],
      segments: [
        { start_ms: 0, end_ms: 1000, text: "Bonjour.", speaker: "speaker_0" },
        { start_ms: 1000, end_ms: 2000, text: "Bonjour à vous.", speaker: "speaker_1" },
        { start_ms: 2000, end_ms: 3000, text: "Commençons.", speaker: " speaker_0 " },
        { start_ms: 3000, end_ms: 4000, text: "Une question.", speaker: "Marie Dupont" },
        // Segments the player leaves out name no speaker it could show.
        { start_ms: 5000, end_ms: 4000, text: "À rebours.", speaker: "speaker_7" },
        { start_ms: 6000, end_ms: 7000, text: "   ", speaker: "speaker_8" },
      ],
    }),
    rec_solo: transcriptVersion("rec_solo", { segments: [{ start_ms: 0, end_ms: 1000, text: "Note." }] }),
  };
  const explorer = createExplorer({
    upstream: async (path) => {
      if (path === "/v0/search")
        return {
          status: 200,
          data: {
            items: Object.keys(versions).map((id, i) => ({
              record_id: id,
              version_id: `ver_${id}`,
              rank: i + 1,
              modality: "audio",
              media: { part_key: "audio", media_type: "audio/wav", modality: "audio" },
            })),
          },
        };
      const record = path.match(/^\/v0\/records\/(rec_\w+)$/)?.[1];
      if (record)
        return {
          status: 200,
          data: {
            record_id: record,
            source: { corpus_id: "talks", namespace: "web-demo", record_key: `audio/${record}.wav` },
            withdrawn: false,
            current_version_id: `ver_${record}`,
          },
        };
      const version = path.match(/^\/v0\/records\/(rec_\w+)\/versions\//)?.[1];
      if (version) return { status: 200, data: versions[version] };
      return { status: 200, data: { name: "Talks", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["talks"],
    demo: () => "talks",
    history: { note() {}, of: () => [] },
  });

  const page = await explorer.page(new URLSearchParams({ q: "bonjour", modality: "audio" }));
  const byId = Object.fromEntries(page.items.map((item) => [item.record_id, item.audio]));
  assert.deepEqual(byId.rec_duo, { part_key: "audio", media_type: "audio/wav", segments: 6, speakers: 3 });
  assert.deepEqual(byId.rec_solo, { part_key: "audio", media_type: "audio/wav", segments: 1 });
});

// "Tous" (?corpora=*) lets a cold Explorer list and count before the browser
// has read the corpora: the facade names every corpus it reads, and those
// ids pass the picker's own checks.
test("Explorer resolves ?corpora=* to every readable corpus through the picker", async () => {
  let readable = ["corpus_a", "corpus_b"];
  const described = [];
  const explorer = createExplorer({
    upstream: async (path) => {
      const id = path.match(/^\/v0\/corpora\/([^/?]+)$/)?.[1];
      if (id) described.push(id);
      return { status: 200, data: { items: [], name: id || "Example corpus", buckets: [] } };
    },
    readable: async () => readable,
    picked: corporaPicker({ readable: async () => readable, demo: () => "corpus_a" }),
    demo: () => "corpus_a",
  });
  await explorer.page(new URLSearchParams({ corpora: "*" }));
  assert.deepEqual(described.sort(), ["corpus_a", "corpus_b"]);
  // More corpora than a request may name are refused as when named one by one.
  readable = Array.from({ length: 17 }, (_, i) => `corpus_${i}`);
  await assert.rejects(explorer.page(new URLSearchParams({ corpora: "*" })), (error) => error.status === 403);
  await assert.rejects(explorer.page(new URLSearchParams({ corpora: "*,corpus_a" })), (error) => error.status === 403);
});

// OpenBoard #33824: the rows a split listing merges are read in one lookup,
// so the merge costs no Version read per emitted row, in the same order.
test("Explorer shares a split listing and a single lookup until its last reader leaves", async () => {
  const corpora = { big: rows("txt", 40, 20), img_a: rows("img", 33, 15), img_b: rows("pic", 31, 14) };
  const calls = [];
  const lookups = [];
  const started = Promise.withResolvers();
  const release = Promise.withResolvers();
  const base = engine({ corpora, tooBroad: new Set(["big"]), calls });
  const acceptedAt = new Map(Object.values(corpora).flat().map((r) => [r.record_id, r.accepted_at]));
  const explorer = createExplorer({
    upstream: async (path, method, body, timeout, signal) => {
      if (path !== "/v0/records/lookup") return base(path, method, body, timeout, signal);
      lookups.push(body.items);
      started.resolve(signal);
      await release.promise;
      return {
        status: 200,
        data: {
          items: body.items.map((entry, index) =>
            ({ index, version: { version_id: entry.version_id, accepted_at: acceptedAt.get(entry.record_id), manifest: { parts: [] } } })),
        },
      };
    },
    picked: async () => ["big", "img_a", "img_b"],
    demo: () => "big",
    history: { note() {}, of: () => [] },
  });
  const params = new URLSearchParams({ metadata: imageOnly });
  const leaving = new AbortController();
  const first = explorer.page(params, leaving.signal);
  const otherReaders = Promise.all([explorer.page(params), explorer.page(params)]);
  const read = await started.promise;
  leaving.abort();
  release.resolve();
  await assert.rejects(first, { name: "AbortError" });
  const [page, second] = await otherReaders;
  assert.equal(read.aborted, false);
  assert.deepEqual(page, second);
  assert.ok(calls.filter(({ path }) => path.startsWith("/v0/records?")).length <= 4);
  assert.deepEqual(page.excluded_corpora, [{ corpus_id: "big", fields: [], reason: "filter_too_broad" }]);
  // One lookup within the engine's bound, covering every row the page shows.
  assert.equal(lookups.length, 1);
  assert.ok(lookups[0].length <= 100);
  const asked = new Set(lookups[0].map((e) => e.record_id));
  assert.ok(page.items.every((i) => asked.has(i.record_id)));
  assert.deepEqual(calls.filter((c) => c.path.includes("/versions/")), []);
  // Newest first across both lanes, as the Version-by-Version merge orders.
  const expected = [...corpora.img_a, ...corpora.img_b]
    .sort((a, b) => b.accepted_at.localeCompare(a.accepted_at) || (a.record_id < b.record_id ? 1 : -1))
    .map((r) => r.record_id);
  assert.deepEqual(idsOf(page), expected.slice(0, 25));
});

// An engine refusing ?modality= on listings is read the legacy way for a
// while, until the readable corpora change.
test("Explorer remembers an engine without the listing modality parameter", async () => {
  const listings = [];
  const explorer = createExplorer({
    upstream: async (path) => {
      if (path.startsWith("/v0/records?")) {
        const url = new URL(path, "http://local");
        listings.push(url.searchParams.get("modality"));
        if (url.searchParams.has("modality")) return { status: 422, data: { code: "invalid_query" } };
        return { status: 200, data: { items: [] } };
      }
      return { status: 200, data: { name: "Legacy", effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["legacy"],
    demo: () => "legacy",
    history: { note() {}, of: () => [] },
  });
  await explorer.page(new URLSearchParams({ modality: "image" }));
  assert.deepEqual(listings, ["image", null]);
  listings.length = 0;
  await explorer.page(new URLSearchParams({ modality: "text" }));
  assert.deepEqual(listings, [null]);
  explorer.dropCorpora(new Set(["legacy"]));
  listings.length = 0;
  await explorer.page(new URLSearchParams({ modality: "image" }));
  assert.deepEqual(listings, ["image", null]);
});

// A document opened twice at once shares its Record read; a failed read is
// shared by its waiters too, then forgotten so the next open reads it again.
test("Explorer record() isolates cancellation of shared reads and never caches a failure", async () => {
  let records = 0;
  let fail = false;
  let gate;
  let started;
  const resetGate = () => {
    gate = Promise.withResolvers();
    started = Promise.withResolvers();
  };
  resetGate();
  const explorer = createExplorer({
    upstream: async (path, _method, _body, _timeout, signal) => {
      if (path === "/v0/records/rec_join") {
        records++;
        started.resolve(signal);
        await gate.promise;
        if (fail) throw Object.assign(new Error("timeout"), { name: "TimeoutError" });
        return {
          status: 200,
          data: { record_id: "rec_join", source: { corpus_id: "c1" }, withdrawn: false, current_version_id: "ver_join" },
        };
      }
      if (path === "/v0/records/rec_join/versions/ver_join")
        return {
          status: 200,
          data: {
            version_id: "ver_join",
            accepted_at: "2026-11-29T08:00:00Z",
            manifest: { parts: [] },
            provenance: { source_blob_ids: [] },
          },
        };
      if (path === "/v0/corpora/c1") return { status: 200, data: { name: "Corpus", effective_retrieval: { fields: [] } } };
      return { status: 404, data: {} };
    },
    picked: async () => ["c1"],
    readable: async () => ["c1"],
    demo: () => "c1",
    history: createHistory(),
  });

  const both = Promise.all([explorer.record("rec_join"), explorer.record("rec_join")]);
  await started.promise;
  gate.resolve();
  const [first, second] = await both;
  assert.equal(records, 1, "concurrent record reads share one upstream call");
  assert.deepEqual(first, second);

  // The shared Record read stays live until its last caller leaves.
  resetGate();
  const firstReader = new AbortController();
  const secondReader = new AbortController();
  const leaving = explorer.record("rec_join", firstReader.signal);
  const last = explorer.record("rec_join", secondReader.signal);
  const shared = await started.promise;
  assert.ok(shared instanceof AbortSignal);
  firstReader.abort();
  assert.equal(shared.aborted, false);
  secondReader.abort();
  assert.equal(shared.aborted, true);
  gate.resolve();
  await assert.rejects(leaving, { name: "AbortError" });
  await assert.rejects(last, { name: "AbortError" });

  // A failed read is shared by its waiters, then its in-flight entry is cleaned
  // up so the next open reads upstream again instead of serving the failure.
  fail = true;
  records = 0;
  resetGate();
  const failing = Promise.allSettled([explorer.record("rec_join"), explorer.record("rec_join")]);
  await started.promise;
  gate.resolve();
  const settled = await failing;
  assert.equal(records, 1, "failed concurrent reads still coalesce");
  assert.ok(settled.every((result) => result.status === "rejected" && result.reason.name === "TimeoutError"));

  fail = false;
  records = 0;
  resetGate();
  const retried = explorer.record("rec_join");
  await started.promise;
  gate.resolve();
  assert.equal((await retried).record.record_id, "rec_join");
  assert.equal(records, 1, "a failed read is not cached");
});

// Blob metadata is content-addressed, so a successful read is kept within a
// bounded cache; a failed read is retried, and the oldest entry is evicted.
function blobExplorer() {
  const blobReads = new Map();
  let flakyFails = 0;
  const explorer = createExplorer({
    upstream: async (path) => {
      const blob = path.match(/^\/v0\/blobs\/([^/]+)$/)?.[1];
      if (blob) {
        const id = decodeURIComponent(blob);
        blobReads.set(id, (blobReads.get(id) || 0) + 1);
        if (id === "blob_flaky" && flakyFails++ === 0) throw Object.assign(new Error("boom"), { name: "TimeoutError" });
        return { status: 200, data: { blob_id: id, media_type: "text/plain" } };
      }
      const version = path.match(/^\/v0\/records\/(rec_[^/]+)\/versions\/(ver_rec_[^/]+)$/);
      if (version) {
        const id = version[1];
        const blob = id === "rec_shared" ? "blob_keep" : id === "rec_flaky" ? "blob_flaky" : `blob_${id.slice(4)}`;
        return {
          status: 200,
          data: {
            version_id: version[2],
            accepted_at: "2026-11-29T08:00:00Z",
            manifest: { parts: [] },
            provenance: { source_blob_ids: [blob] },
          },
        };
      }
      const record = path.match(/^\/v0\/records\/(rec_[^/]+)$/)?.[1];
      if (record)
        return {
          status: 200,
          data: { record_id: record, source: { corpus_id: "c1" }, withdrawn: false, current_version_id: `ver_${record}` },
        };
      if (path === "/v0/corpora/c1") return { status: 200, data: { name: "Corpus", effective_retrieval: { fields: [] } } };
      return { status: 404, data: {} };
    },
    picked: async () => ["c1"],
    readable: async () => ["c1"],
    demo: () => "c1",
    history: createHistory(),
  });
  return { explorer, blobReads };
}

test("Explorer caches immutable blob metadata in a bounded LRU and retries failed reads", async () => {
  const cached = blobExplorer();
  const [first, second] = await Promise.all([cached.explorer.record("rec_shared"), cached.explorer.record("rec_shared")]);
  await cached.explorer.record("rec_shared");
  assert.equal(cached.blobReads.get("blob_keep"), 1, "an immutable blob is read once");
  assert.deepEqual(second.blobs, first.blobs);

  const failed = await cached.explorer.record("rec_flaky");
  assert.deepEqual(failed.blobs, [], "a failed blob read is left out");
  const retried = await cached.explorer.record("rec_flaky");
  assert.deepEqual(retried.blobs.map((blob) => blob.blob_id), ["blob_flaky"], "a failed blob read is retried");
  assert.equal(cached.blobReads.get("blob_flaky"), 2, "a failed blob read is never cached");

  // More distinct blobs than the bound evict the oldest, while the newest stay.
  const bounded = blobExplorer();
  for (let i = 0; i <= MAX_BLOB_METADATA; i++) await bounded.explorer.record(`rec_${i}`);
  assert.equal(bounded.blobReads.get("blob_0"), 1);
  await bounded.explorer.record("rec_0");
  assert.equal(bounded.blobReads.get("blob_0"), 2, "the oldest blob is evicted once the cache is full");
  const newest = `blob_${MAX_BLOB_METADATA}`;
  await bounded.explorer.record(`rec_${MAX_BLOB_METADATA}`);
  assert.equal(bounded.blobReads.get(newest), 1, "the newest blob stays cached");
});

// The hydration workers take queued rows in order through one shared cursor,
// whatever order their reads settle in, for both a search and a browse page.
test("Explorer hydration queues start rows in order and keep the page order", async () => {
  const run = async ({ ids, page: open, makeUpstream }) => {
    const gates = new Map(ids.map((id) => [id, Promise.withResolvers()]));
    const started = [];
    const allStarted = Promise.withResolvers();
    const explorer = createExplorer({
      upstream: makeUpstream({ gates, started, allStarted, ids }),
      picked: async () => ["c1"],
      readable: async () => ["c1"],
      demo: () => "c1",
      history: createHistory(),
    });
    const pending = open(explorer);
    await allStarted.promise;
    assert.deepEqual(started, ids, "queued rows start reads in order");
    for (const id of [...ids].reverse()) gates.get(id).resolve();
    const page = await pending;
    assert.deepEqual(page.items.map((item) => item.record_id), ids, "page order follows the queue");
  };

  const searchIds = Array.from({ length: 6 }, (_, i) => `rec_s${i}`);
  await run({
    ids: searchIds,
    page: (explorer) => explorer.page(new URLSearchParams({ q: "order" })),
    makeUpstream: ({ gates, started, allStarted, ids }) => async (path) => {
      if (path === "/v0/search")
        return {
          status: 200,
          data: {
            items: ids.map((id, i) => ({
              record_id: id,
              version_id: `ver_${id}`,
              rank: i + 1,
              source: { corpus_id: "c1" },
            })),
          },
        };
      if (path === "/v0/records/lookup") return { status: 405, data: { code: "method_not_allowed" } };
      if (path === "/v0/corpora/c1") return { status: 200, data: { name: "Corpus", effective_retrieval: { fields: [] } } };
      const version = path.match(/^\/v0\/records\/(rec_s\d+)\/versions\/(ver_rec_s\d+)$/);
      if (version) {
        started.push(version[1]);
        if (started.length === ids.length) allStarted.resolve();
        await gates.get(version[1]).promise;
        return {
          status: 200,
          data: { version_id: version[2], accepted_at: "2026-11-29T08:00:00Z", manifest: { parts: [] } },
        };
      }
      return { status: 404, data: {} };
    },
  });

  const browseIds = Array.from({ length: 6 }, (_, i) => `rec_b${i}`);
  await run({
    ids: browseIds,
    page: (explorer) => explorer.page(new URLSearchParams()),
    makeUpstream: ({ gates, started, allStarted, ids }) => async (path) => {
      if (path.startsWith("/v0/records?"))
        return {
          status: 200,
          data: {
            items: ids.map((id) => ({
              record_id: id,
              source: { corpus_id: "c1" },
              withdrawn: false,
              current_version_id: `ver_${id}`,
            })),
          },
        };
      if (path === "/v0/records/lookup") return { status: 405, data: { code: "method_not_allowed" } };
      if (path === "/v0/corpora/c1") return { status: 200, data: { name: "Corpus", effective_retrieval: { fields: [] } } };
      const version = path.match(/^\/v0\/records\/(rec_b\d+)\/versions\/(ver_rec_b\d+)$/);
      if (version) {
        started.push(version[1]);
        if (started.length === ids.length) allStarted.resolve();
        await gates.get(version[1]).promise;
        return {
          status: 200,
          data: { version_id: version[2], accepted_at: "2026-11-29T08:00:00Z", manifest: { parts: [] } },
        };
      }
      return { status: 404, data: {} };
    },
  });
});

test("Explorer corpus() serves stale-while-revalidate past CORPUS_TTL_MS, evicts on 404, and aborts on dropCorpora", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  let corpusCalls = 0;
  let gate = Promise.withResolvers();
  let started = Promise.withResolvers();
  let nextResponse = { status: 200, data: { name: "Archive v1", effective_retrieval: { fields: [] } } };
  let abortedRefresh = false;

  const explorer = createExplorer({
    readable: async () => ["c1"],
    demo: () => "c1",
    upstream: async (path, _method, _body, _timeout, signal) => {
      if (path === "/v0/corpora/c1") {
        corpusCalls++;
        started.resolve();
        signal?.addEventListener("abort", () => {
          abortedRefresh = true;
        });
        await gate.promise;
        signal?.throwIfAborted();
        return nextResponse;
      }
      return { status: 200, data: { items: [], count: 1 } };
    },
  });

  // 1. Cold fetch populates cache.
  gate.resolve();
  const cold = await explorer.corpora();
  assert.equal(cold.items[0].name, "Archive v1");
  assert.equal(corpusCalls, 1);

  // 2. Within CORPUS_TTL_MS, cached value is reused with zero upstream calls.
  t.mock.timers.tick(59_000);
  const fresh = await explorer.corpora();
  assert.equal(fresh.items[0].name, "Archive v1");
  assert.equal(corpusCalls, 1);

  // 3. Past CORPUS_TTL_MS (within SWR window), stale value returns immediately
  //    while one background refresh runs (deduped across concurrent callers).
  t.mock.timers.tick(2_000);
  gate = Promise.withResolvers();
  started = Promise.withResolvers();
  nextResponse = { status: 200, data: { name: "Archive v2", effective_retrieval: { fields: [] } } };
  const [stale1, stale2] = await Promise.all([explorer.corpora(), explorer.corpora()]);
  await started.promise;
  assert.equal(stale1.items[0].name, "Archive v1");
  assert.equal(stale2.items[0].name, "Archive v1");
  assert.equal(corpusCalls, 2, "stale SWR triggers a single coalesced background refresh");

  gate.resolve();
  await new Promise((resolve) => setImmediate(resolve));
  const refreshed = await explorer.corpora();
  assert.equal(refreshed.items[0].name, "Archive v2");
  assert.equal(corpusCalls, 2);

  // 4. Background 404 evicts the stale entry so the next request sees the removal.
  t.mock.timers.tick(61_000);
  gate = Promise.withResolvers();
  started = Promise.withResolvers();
  nextResponse = { status: 404, data: { code: "not_found" } };
  const beforeGone = await explorer.corpora();
  assert.equal(beforeGone.items[0].name, "Archive v2");
  await started.promise;
  gate.resolve();
  await new Promise((resolve) => setImmediate(resolve));
  const gone = await explorer.corpora();
  assert.deepEqual(gone.items, []);

  // 5. dropCorpora aborts an in-flight SWR refresh so it cannot repopulate cache.
  nextResponse = { status: 200, data: { name: "Archive v3", effective_retrieval: { fields: [] } } };
  gate = Promise.withResolvers();
  gate.resolve();
  assert.equal((await explorer.corpora()).items[0].name, "Archive v3");
  t.mock.timers.tick(61_000);
  gate = Promise.withResolvers();
  started = Promise.withResolvers();
  nextResponse = { status: 200, data: { name: "Stale resurrect", effective_retrieval: { fields: [] } } };
  await explorer.corpora();
  await started.promise;
  explorer.dropCorpora(new Set(["c1"]));
  gate.resolve();
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(abortedRefresh, true, "dropCorpora must abort in-flight SWR corpus refresh");
});

test("Explorer modality=text caches negative modality support, revalidates in background, and isolates image vs text caches", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  const calls = [];
  let rebuilt = false;
  const explorer = createExplorer({
    upstream: async (path, _method, body) => {
      if (path === "/v0/search") {
        calls.push(body);
        if (!rebuilt && body.corpus_ids.includes("legacy") && body.filter?.modalities?.includes("text")) {
          return { status: 422, data: { code: "modality_filter_unavailable" } };
        }
        if (body.profile !== "deep" && body.corpus_ids.includes("modern") && body.filter?.modalities?.includes("image")) {
          return { status: 422, data: { code: "unsupported_search" } };
        }
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: "rec_txt",
                version_id: "ver_txt",
                rank: 1,
                modality: "text",
                source: { corpus_id: "modern", namespace: "news", record_key: "a1" },
                title: "Port report",
                text: "Shipping traffic summary.",
                common_metadata: { language: "en", source_type: "news_item" },
              },
            ],
          },
        };
      }
      return { status: 200, data: { name: path.split("/").at(-1), effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["legacy", "modern"],
    demo: () => "modern",
    history: createHistory(),
  });

  // 1. First mixed-corpus text search isolates legacy via searchApart without 8-OR fallback.
  const first = await explorer.page(new URLSearchParams({ q: "port", modality: "text" }));
  assert.equal(first.items.length, 1);
  assert.equal(first.fallback, undefined);
  assert.deepEqual(first.excluded_corpora, [
    { corpus_id: "legacy", fields: [], reason: "modality_filter_unavailable" },
  ]);
  assert.ok(
    calls.every((b) => Array.isArray(b.filter?.modalities)),
    "mixed text search must not fall back to 8-OR source_type when a modern corpus answers",
  );

  // 2. Subsequent text search within 30s queries ONLY ["modern"] directly in 1 call.
  t.mock.timers.tick(10_000);
  const beforeSecond = calls.length;
  const second = await explorer.page(new URLSearchParams({ q: "cargo", modality: "text" }));
  assert.equal(calls.length, beforeSecond + 1);
  assert.deepEqual(calls.at(-1).corpus_ids, ["modern"]);
  assert.deepEqual(calls.at(-1).filter, { modalities: ["text"] });
  assert.deepEqual(second.excluded_corpora, [
    { corpus_id: "legacy", fields: [], reason: "modality_filter_unavailable" },
  ]);

  // 3. A search unsupported by one profile can work with another. It
  // also says nothing about the modality cache for a text search.
  await explorer.page(new URLSearchParams({ q: "ships", modality: "image" }));
  const deep = await explorer.page(new URLSearchParams({ q: "ships", modality: "image", profile: "deep" }));
  assert.deepEqual(calls.at(-1).corpus_ids, ["legacy", "modern"]);
  assert.equal(deep.excluded_corpora, undefined);
  const beforeThird = calls.length;
  await explorer.page(new URLSearchParams({ q: "docks", modality: "text" }));
  assert.equal(calls.length, beforeThird + 1);
  assert.deepEqual(calls.at(-1).corpus_ids, ["modern"]);

  // 4. Past 30s TTL, stale entry skips legacy while probing it in the background;
  //    once rebuilt, the next request searches both corpora together again.
  rebuilt = true;
  t.mock.timers.tick(20_001);
  const beforeStale = calls.length;
  const stale = await explorer.page(new URLSearchParams({ q: "harbor", modality: "text" }));
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(
    calls.slice(beforeStale).map((b) => [b.corpus_ids, b.filter]),
    [
      [["legacy"], { modalities: ["text"] }],
      [["modern"], { modalities: ["text"] }],
    ],
  );
  assert.deepEqual(stale.excluded_corpora, [
    { corpus_id: "legacy", fields: [], reason: "modality_filter_unavailable" },
  ]);

  const beforeFresh = calls.length;
  const fresh = await explorer.page(new URLSearchParams({ q: "harbor", modality: "text" }));
  assert.deepEqual(calls.slice(beforeFresh).map((b) => b.corpus_ids), [["legacy", "modern"]]);
  assert.equal(fresh.excluded_corpora, undefined);

  // 5. All-legacy multi-corpus text search falls back to source_type and skips doomed
  //    native probes on the next query within TTL while still returning results.
  const legacyCalls = [];
  const allLegacy = createExplorer({
    upstream: async (path, _method, body) => {
      if (path === "/v0/search") {
        legacyCalls.push(body);
        if (body.filter?.modalities) return { status: 422, data: { code: "modality_filter_unavailable" } };
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: "rec_legacy",
                version_id: "ver_legacy",
                rank: 1,
                source: { corpus_id: "leg_a", namespace: "news", record_key: "l1" },
                title: "Legacy text",
                text: "Returned from source_type fallback.",
                common_metadata: { source_type: "news_item" },
              },
            ],
          },
        };
      }
      return { status: 200, data: { name: path.split("/").at(-1), effective_retrieval: { fields: [] } } };
    },
    picked: async () => ["leg_a", "leg_b"],
    demo: () => "leg_a",
    history: createHistory(),
  });
  const fb1 = await allLegacy.page(new URLSearchParams({ q: "alpha", modality: "text" }));
  assert.equal(fb1.fallback, "source_type_metadata");
  assert.equal(fb1.items.length, 1);
  const beforeFb2 = legacyCalls.length;
  const fb2 = await allLegacy.page(new URLSearchParams({ q: "beta", modality: "text" }));
  assert.equal(fb2.fallback, "source_type_metadata");
  assert.equal(fb2.items.length, 1);
  assert.equal(legacyCalls.length, beforeFb2 + 1, "all-legacy text search skips repeated native probes during TTL");
  assert.equal(legacyCalls.at(-1).filter?.modalities, undefined);
});

test("Explorer search() coalesces concurrent queries with abort isolation, caches in a bounded LRU, and invalidates on dropCorpora or withdrawal", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  const searchCalls = [];
  let searchGate = Promise.withResolvers();
  let searchStarted = Promise.withResolvers();
  let abortedUpstream = false;
  let degradeNext = false;
  let withdrawnRecord = false;
  let activeCorpora = ["c1"];
  const records = createRecordReads();

  const explorer = createExplorer({
    records,
    upstream: async (path, _method, body, _timeout, signal) => {
      if (path === "/v0/search") {
        searchCalls.push(body);
        searchStarted.resolve();
        signal?.addEventListener("abort", () => {
          abortedUpstream = true;
        });
        await searchGate.promise;
        signal?.throwIfAborted();
        if (degradeNext && body.mode !== "lexical") {
          return { status: 503, data: { code: "model_unavailable" } };
        }
        const cid = body.corpus_ids[0];
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: `rec_${body.query}`,
                version_id: `ver_${body.query}`,
                rank: 1,
                source: { corpus_id: cid, namespace: "news", record_key: body.query },
                title: `Title ${body.query}`,
                text: `Body ${body.query}`,
                common_metadata: { language: "en" },
              },
            ],
          },
        };
      }
      if (path.startsWith("/v0/records/")) {
        return {
          status: withdrawnRecord ? 404 : 200,
          data: withdrawnRecord ? { code: "not_found" } : { record_id: "rec_cached", source: { corpus_id: "c1" }, withdrawn: false },
        };
      }
      return { status: 200, data: { name: path.split("/").at(-1), effective_retrieval: { fields: [] } } };
    },
    picked: async () => activeCorpora,
    readable: async () => activeCorpora,
    demo: () => "c1",
    history: createHistory(),
  });

  // 1. Concurrent identical queries coalesce into 1 upstream call; aborting one waiter does not cancel the other.
  const c1 = new AbortController();
  const c2 = new AbortController();
  const p1 = explorer.page(new URLSearchParams({ q: "cached" }), c1.signal);
  const p2 = explorer.page(new URLSearchParams({ q: "cached" }), c2.signal);
  await searchStarted.promise;
  c1.abort();
  await assert.rejects(p1, { name: "AbortError" });
  assert.equal(abortedUpstream, false, "aborting one coalesced search waiter must not abort upstream");
  searchGate.resolve();
  const res2 = await p2;
  assert.equal(searchCalls.length, 1);
  assert.deepEqual(res2.items.map((i) => i.record_id), ["rec_cached"]);

  // 2. Identical query within SEARCH_CACHE_TTL_MS hits the LRU cache (0 upstream calls).
  t.mock.timers.tick(SEARCH_CACHE_TTL_MS - 1);
  const hit = await explorer.page(new URLSearchParams({ q: "cached" }));
  assert.equal(searchCalls.length, 1);
  assert.deepEqual(hit.items.map((i) => i.record_id), ["rec_cached"]);

  // 3. Past SEARCH_CACHE_TTL_MS, cache expires and re-queries upstream.
  t.mock.timers.tick(2);
  searchGate = Promise.withResolvers();
  searchGate.resolve();
  await explorer.page(new URLSearchParams({ q: "cached" }));
  assert.equal(searchCalls.length, 2);

  // 4. Opening a withdrawn/404 record evicts search cache entries containing that record.
  withdrawnRecord = true;
  await assert.rejects(explorer.record("rec_cached"), (err) => err.status === 404);
  await explorer.page(new URLSearchParams({ q: "cached" }));
  assert.equal(searchCalls.length, 3, "withdrawn record read must evict search cache entries carrying it");
  withdrawnRecord = false;

  // 5. Degraded lexical-fallback answers are NOT cached.
  degradeNext = true;
  const degraded = await explorer.page(new URLSearchParams({ q: "degraded" }));
  assert.equal(degraded.retrieval_profile.degraded[0].reason, "vectors_unavailable");
  degradeNext = false;
  const beforeRetry = searchCalls.length;
  const recovered = await explorer.page(new URLSearchParams({ q: "degraded" }));
  assert.equal(searchCalls.length, beforeRetry + 1, "degraded search results must not be cached");
  assert.equal(recovered.retrieval_profile, undefined);

  // 6. dropCorpora evicts cached searches for the dropped corpus (preserving others)
  //    and aborts in-flight searches for the dropped corpus.
  activeCorpora = ["c2"];
  await explorer.page(new URLSearchParams({ q: "other_corpus" }));
  activeCorpora = ["c1"];
  searchGate = Promise.withResolvers();
  searchStarted = Promise.withResolvers();
  abortedUpstream = false;
  const inFlightDropped = explorer.page(new URLSearchParams({ q: "inflight_drop" }));
  await searchStarted.promise;
  explorer.dropCorpora(new Set(["c1"]));
  searchGate.resolve();
  await assert.rejects(inFlightDropped, (err) => err.status === 403);
  assert.equal(abortedUpstream, true, "dropCorpora must abort in-flight searches for dropped corpus");

  // c1 cache was evicted; c2 cache remained intact.
  const beforeScopeCheck = searchCalls.length;
  activeCorpora = ["c2"];
  await explorer.page(new URLSearchParams({ q: "other_corpus" }));
  assert.equal(searchCalls.length, beforeScopeCheck, "unrelated corpus search cache must survive dropCorpora");
  activeCorpora = ["c1"];
  await explorer.page(new URLSearchParams({ q: "cached" }));
  assert.equal(searchCalls.length, beforeScopeCheck + 1, "dropped corpus search cache must be evicted");

  // 7. Bounded LRU (MAX_SEARCH_CACHE): inserting MAX_SEARCH_CACHE + 1 entries evicts
  //    the least recently used entry while preserving touched and newest entries.
  explorer.dropCorpora(new Set(["c1", "c2"]));
  searchCalls.length = 0;
  for (let i = 0; i < MAX_SEARCH_CACHE; i++) {
    await explorer.page(new URLSearchParams({ q: `lru_${i}` }));
  }
  assert.equal(searchCalls.length, MAX_SEARCH_CACHE);
  // Touch lru_0 so lru_1 becomes the least recently used entry.
  await explorer.page(new URLSearchParams({ q: "lru_0" }));
  assert.equal(searchCalls.length, MAX_SEARCH_CACHE, "touching lru_0 hits cache");
  // Insert one more entry to trigger eviction of lru_1.
  await explorer.page(new URLSearchParams({ q: "lru_overflow" }));
  assert.equal(searchCalls.length, MAX_SEARCH_CACHE + 1);
  // lru_0 (touched) and lru_overflow (newest) stay cached; lru_1 was evicted.
  await explorer.page(new URLSearchParams({ q: "lru_0" }));
  await explorer.page(new URLSearchParams({ q: "lru_overflow" }));
  assert.equal(searchCalls.length, MAX_SEARCH_CACHE + 1);
  await explorer.page(new URLSearchParams({ q: "lru_1" }));
  assert.equal(searchCalls.length, MAX_SEARCH_CACHE + 2, "least recently used search entry must be evicted");

  // Even with an empty LRU, a late engine result must not undo a withdrawal.
  explorer.dropCorpora(new Set(["c1"]));
  searchGate = Promise.withResolvers();
  searchStarted = Promise.withResolvers();
  const lateParams = new URLSearchParams({ q: "late" });
  const late = explorer.page(lateParams);
  await searchStarted.promise;
  withdrawnRecord = true;
  await assert.rejects(explorer.record("rec_late"), { status: 404 });
  withdrawnRecord = false;
  const beforeRestore = searchCalls.length;
  const restored = explorer.page(lateParams);
  await new Promise((resolve) => setImmediate(resolve));
  searchGate.resolve();
  assert.deepEqual((await late).items, []);
  assert.deepEqual((await restored).items.map((i) => i.record_id), ["rec_late"]);
  records.dropRecord("unrelated");
  assert.deepEqual((await explorer.page(lateParams)).items.map((i) => i.record_id), ["rec_late"]);
  assert.equal(searchCalls.length, beforeRestore + 1, "only the fresh answer should populate the LRU");
});

const PROFILES_DEFAULT_DEEP = [
  { name: "deep", aliases: ["deep", "default"], provider: { kind: "plugin", plugin_id: "rerank" } },
  { name: "default", aliases: ["fast"], provider: { kind: "engine" } },
];

test("Explorer stream() rechecks queued frames and invalidates fast results on lost access", async () => {
  const records = createRecordReads();
  let releaseDeep = Promise.withResolvers();
  let deepStatus = 200;
  const items = ["rec_a", "rec_b"].map((id, rank) => ({
    record_id: id, rank, version_id: "v_" + id, source: { corpus_id: "c1" }, title: id,
  }));
  const explorer = createExplorer({
    records,
    profiles: async () => ({ status: 200, data: { items: PROFILES_DEFAULT_DEEP } }),
    picked: async () => ["c1"],
    demo: () => "c1",
    history: createHistory(),
    upstream: async (path, _method, body) => {
      if (path === "/v0/corpora/c1") return { status: 200, data: { name: "Corpus" } };
      assert.equal(path, "/v0/search");
      if (body.profile !== "fast") {
        await releaseDeep.promise;
        if (deepStatus !== 200) return { status: deepStatus, data: {} };
      }
      return { status: 200, data: { items } };
    },
  });

  // Let deep complete while the transport is still writing fast.
  const writingFast = Promise.withResolvers();
  const finishFast = Promise.withResolvers();
  const params = new URLSearchParams({ q: "queued", profile: "deep" });
  const queued = [];
  const stream = explorer.stream(params, {
    onEvent(event, data, frame) {
      queued.push({ event, data, frame });
      if (event === "fast") {
        writingFast.resolve();
        return finishFast.promise;
      }
    },
  });
  await writingFast.promise;
  releaseDeep.resolve();
  assert.equal((await explorer.page(params)).items.length, 2);
  records.dropRecord("rec_b");
  finishFast.resolve();
  await stream;
  assert.deepEqual(queued.map((e) => e.event), ["fast", "deep", "done"]);
  assert.deepEqual(queued[1].data.items.map((item) => item.record_id), ["rec_a"]);
  assert.ok(!queued[1].frame.includes("rec_b"));

  for (const [cause, status, expected] of [
    ["scope", 200, 409], ["withdrawal", 503, 409], ["denied", 403, 403], ["conflict", 409, 409],
  ]) {
    releaseDeep = Promise.withResolvers();
    deepStatus = status;
    const events = [];
    await explorer.stream(new URLSearchParams({ q: cause, profile: "deep" }), {
      onEvent(event, data) {
        events.push([event, data.status]);
        if (event !== "fast") return;
        if (cause === "scope") {
          const dropped = new Set(["c1"]);
          records.dropCorpora(dropped);
          explorer.dropCorpora(dropped);
        }
        if (cause === "withdrawal") records.dropRecord("rec_b");
        releaseDeep.resolve();
      },
    });
    assert.deepEqual(events, [["fast", undefined], ["error", expected]], cause);
  }
});

test("Explorer stream() runs progressive fast+deep concurrently, reuses fast hydration, handles deep-first/failures, and cancels both on abort", async () => {
  const PROFILES_SINGLE = [{ name: "default", provider: { kind: "engine" } }];
  let currentProfiles = PROFILES_DEFAULT_DEEP;

  const versions = {
    rec_a: {
      record_id: "rec_a",
      version_id: "ver_a",
      accepted_at: "2026-06-01T10:00:00Z",
      manifest: { parts: [{ key: "title", role: "title", content: { kind: "text", text: "Alpha dispatch" } }] },
      extensions: { "quivr.metadata": { data: { published_at: "2026-06-01T10:00:00Z", source_type: "news_item" } } },
    },
    rec_b: {
      record_id: "rec_b",
      version_id: "ver_b",
      accepted_at: "2026-06-01T11:00:00Z",
      manifest: { parts: [{ key: "title", role: "title", content: { kind: "text", text: "Beta dispatch" } }] },
      extensions: { "quivr.metadata": { data: { published_at: "2026-06-01T11:00:00Z", source_type: "news_item" } } },
    },
    rec_c: {
      record_id: "rec_c",
      version_id: "ver_c",
      accepted_at: "2026-06-01T12:00:00Z",
      manifest: { parts: [{ key: "title", role: "title", content: { kind: "text", text: "Gamma dispatch" } }] },
      extensions: { "quivr.metadata": { data: { published_at: "2026-06-01T12:00:00Z", source_type: "news_item" } } },
    },
  };

  let searchHandler;
  const lookupCalls = [];
  const explorer = createExplorer({
    upstream: async (path, method, body, _timeout, signal) => {
      if (path === "/v0/search") return searchHandler(body, signal);
      if (path === "/v0/records/lookup") {
        lookupCalls.push(body.items.map((x) => ({ record_id: x.record_id, version_id: x.version_id })));
        return {
          status: 200,
          data: {
            items: body.items.map((entry) => ({
              record: { record_id: entry.record_id, source: { corpus_id: "c1", namespace: "wire", record_key: entry.record_id }, withdrawn: false },
              ...(entry.version_id ? { version: versions[entry.record_id] } : {}),
            })),
          },
        };
      }
      return { status: 200, data: { name: "Archive", effective_retrieval: { fields: [] } } };
    },
    profiles: async () => ({ status: 200, data: { items: currentProfiles } }),
    picked: async (params) => {
      const c = params.get("corpora");
      if (c === "forbidden") throw Object.assign(new Error("Corpus non autorisé."), { status: 403 });
      return ["c1"];
    },
    readable: async () => ["c1"],
    demo: () => "c1",
    history: createHistory(),
  });

  // 1. Pre-stream validation rejects BEFORE onStart is invoked.
  let started = false;
  await assert.rejects(
    explorer.stream(new URLSearchParams({ corpora: "forbidden", q: "test" }), {
      onStart: () => { started = true; },
    }),
    (err) => err.status === 403,
  );
  assert.equal(started, false, "403 corpus check must reject before onStart");

  await assert.rejects(
    explorer.stream(new URLSearchParams({ q: "test", limit: "999" }), {
      onStart: () => { started = true; },
    }),
    (err) => err.status === 422,
  );
  assert.equal(started, false, "422 limit check must reject before onStart");

  // 2. Progressive two-stage when default aliases deep (omitted profile):
  //    fast emits immediately while deep is gated; deep reuses hydrated versions/sources from fast.
  const deepGate = Promise.withResolvers();
  const deepStarted = Promise.withResolvers();
  const fastEmitted = Promise.withResolvers();
  const seenProfiles = [];
  searchHandler = async (body) => {
    seenProfiles.push(body.profile ?? null);
    if (body.profile === "fast") {
      return {
        status: 200,
        serverTiming: "routing;dur=2, encode;dur=10, fuse;dur=4",
        data: {
          items: [
            { record_id: "rec_a", version_id: "ver_a", rank: 1, score: 0.9 },
            { record_id: "rec_b", version_id: "ver_b", rank: 2, score: 0.7 },
          ],
        },
      };
    }
    deepStarted.resolve();
    await deepGate.promise;
    return {
      status: 200,
      serverTiming: "routing;dur=2, rerank;dur=420",
      data: {
        items: [
          { record_id: "rec_b", version_id: "ver_b", rank: 1, score: 0.98 },
          { record_id: "rec_c", version_id: "ver_c", rank: 2, score: 0.85 },
          { record_id: "rec_a", version_id: "ver_a", rank: 3, score: 0.65 },
        ],
      },
    };
  };

  const events = [];
  const streamPromise = explorer.stream(new URLSearchParams({ q: "port", modality: "text" }), {
    onStart: () => { started = true; },
    onEvent: (event, data) => {
      events.push({ event, data });
      if (event === "fast") fastEmitted.resolve();
    },
  });

  // Both fast and deep started concurrently; fast arrives BEFORE deepGate is released.
  await Promise.all([deepStarted.promise, fastEmitted.promise]);
  assert.equal(started, true);
  assert.deepEqual(events.map((e) => e.event), ["fast"]);
  assert.deepEqual(events[0].data.items.map((i) => i.record_id), ["rec_a", "rec_b"]);
  assert.deepEqual({ ...events[0].data.timing }, { routing: 2, encode: 10, fuse: 4 });

  // Release deep: only rec_c needs lookup because rec_a and rec_b were hydrated by fast!
  deepGate.resolve();
  await streamPromise;
  assert.deepEqual(seenProfiles.sort(), ["deep", "fast"]);
  assert.deepEqual(events.map((e) => e.event), ["fast", "deep", "done"]);
  assert.deepEqual(events[1].data.items.map((i) => i.record_id), ["rec_b", "rec_c", "rec_a"]);
  assert.deepEqual({ ...events[1].data.timing }, { routing: 2, rerank: 420 });
  assert.deepEqual(events[2].data, { stage: "deep" });
  assert.equal(lookupCalls.length, 2);
  assert.deepEqual(lookupCalls[0], [
    { record_id: "rec_a", version_id: "ver_a" },
    { record_id: "rec_b", version_id: "ver_b" },
  ]);
  assert.deepEqual(
    lookupCalls[1],
    [{ record_id: "rec_c", version_id: "ver_c" }],
    "deep pass must reuse cached versions and record sources hydrated by fast",
  );

  // 3. Warm deep cache hit emits deep+done directly without firing another fast search.
  seenProfiles.length = 0;
  const cachedEvents = [];
  await explorer.stream(new URLSearchParams({ q: "port", modality: "text" }), {
    onEvent: (event, data) => cachedEvents.push({ event, data }),
  });
  assert.deepEqual(seenProfiles, []);
  assert.deepEqual(cachedEvents.map((e) => e.event), ["deep", "done"]);
  assert.deepEqual(cachedEvents[0].data.items.map((i) => i.record_id), ["rec_b", "rec_c", "rec_a"]);

  // 4. Deep finishes BEFORE fast: fast is aborted immediately and NEVER emitted after deep.
  let fastAborted = false;
  const fastHold = Promise.withResolvers();
  searchHandler = async (body, signal) => {
    if (body.profile === "fast") {
      signal.addEventListener("abort", () => {
        fastAborted = true;
        fastHold.resolve();
      }, { once: true });
      await fastHold.promise;
      signal.throwIfAborted();
      return { status: 200, data: { items: [{ record_id: "rec_a", version_id: "ver_a", rank: 1 }] } };
    }
    return { status: 200, data: { items: [{ record_id: "rec_b", version_id: "ver_b", rank: 1 }] } };
  };
  const deepFirstEvents = [];
  await explorer.stream(new URLSearchParams({ q: "deep-beats-fast", profile: "deep" }), {
    onEvent: (event, data) => deepFirstEvents.push({ event, data }),
  });
  assert.equal(fastAborted, true, "fast must be aborted once deep finishes first");
  assert.deepEqual(deepFirstEvents.map((e) => e.event), ["deep", "done"]);
  assert.deepEqual(deepFirstEvents[0].data.items.map((i) => i.record_id), ["rec_b"]);

  // 5. Deep fails after fast succeeded: keep fast results and emit done cleanly (NO error event).
  searchHandler = async (body) => {
    if (body.profile === "fast") {
      return { status: 200, data: { items: [{ record_id: "rec_a", version_id: "ver_a", rank: 1 }] } };
    }
    return { status: 503, data: { code: "dependency_unavailable" } };
  };
  const degradedEvents = [];
  await explorer.stream(new URLSearchParams({ q: "deep-fails", profile: "deep" }), {
    onEvent: (event, data) => degradedEvents.push({ event, data }),
  });
  assert.deepEqual(degradedEvents.map((e) => e.event), ["fast", "done"]);
  assert.deepEqual(degradedEvents[0].data.items.map((i) => i.record_id), ["rec_a"]);
  assert.deepEqual(degradedEvents[1].data, { stage: "fast", degraded: true });

  // 6. Fast fails while deep succeeds: emit deep + done cleanly (NO error event).
  searchHandler = async (body) => {
    if (body.profile === "fast") return { status: 503, data: {} };
    return { status: 200, data: { items: [{ record_id: "rec_b", version_id: "ver_b", rank: 1 }] } };
  };
  const fastFailEvents = [];
  await explorer.stream(new URLSearchParams({ q: "fast-fails", profile: "deep" }), {
    onEvent: (event, data) => fastFailEvents.push({ event, data }),
  });
  assert.deepEqual(fastFailEvents.map((e) => e.event), ["deep", "done"]);
  assert.deepEqual(fastFailEvents[0].data.items.map((i) => i.record_id), ["rec_b"]);

  // 7. Both fast and deep fail: emit event: error with structured status/message.
  searchHandler = async () => ({ status: 503, data: {} });
  const bothFailEvents = [];
  await explorer.stream(new URLSearchParams({ q: "both-fail", profile: "deep" }), {
    onEvent: (event, data) => bothFailEvents.push({ event, data }),
  });
  assert.deepEqual(bothFailEvents.map((e) => e.event), ["error"]);
  assert.equal(bothFailEvents[0].data.status, 503);
  assert.equal(bothFailEvents[0].data.retryable, true);

  // 8. Client abort cancels BOTH upstream searches immediately and emits no trailing events.
  const aborted = { fast: false, deep: false };
  const bothStarted = { fast: Promise.withResolvers(), deep: Promise.withResolvers() };
  const holdBoth = { fast: Promise.withResolvers(), deep: Promise.withResolvers() };
  searchHandler = async (body, signal) => {
    const key = body.profile === "fast" ? "fast" : "deep";
    bothStarted[key].resolve();
    signal.addEventListener("abort", () => {
      aborted[key] = true;
      holdBoth[key].resolve();
    }, { once: true });
    await holdBoth[key].promise;
    signal.throwIfAborted();
    return { status: 200, data: { items: [] } };
  };
  const clientController = new AbortController();
  const abortEvents = [];
  const abortStream = explorer.stream(new URLSearchParams({ q: "cancel-me", profile: "deep" }), {
    signal: clientController.signal,
    onEvent: (event, data) => abortEvents.push({ event, data }),
  });
  await Promise.all([bothStarted.fast.promise, bothStarted.deep.promise]);
  clientController.abort();
  await abortStream;
  assert.deepEqual(aborted, { fast: true, deep: true }, "client abort must cancel both fast and deep upstream searches");
  assert.deepEqual(abortEvents, []);

  // 9. Explicit profile=fast or single-profile engine runs only ONE upstream search.
  seenProfiles.length = 0;
  searchHandler = async (body) => {
    seenProfiles.push(body.profile ?? null);
    return { status: 200, data: { items: [{ record_id: "rec_a", version_id: "ver_a", rank: 1 }] } };
  };
  const fastOnlyEvents = [];
  await explorer.stream(new URLSearchParams({ q: "fast-only", profile: "fast" }), {
    onEvent: (event, data) => fastOnlyEvents.push({ event, data }),
  });
  assert.deepEqual(seenProfiles, ["fast"]);
  assert.deepEqual(fastOnlyEvents.map((e) => e.event), ["fast", "done"]);

  currentProfiles = PROFILES_SINGLE;
  seenProfiles.length = 0;
  const singleEvents = [];
  await explorer.stream(new URLSearchParams({ q: "single-profile" }), {
    onEvent: (event, data) => singleEvents.push({ event, data }),
  });
  assert.deepEqual(seenProfiles, [null]);
  assert.deepEqual(singleEvents.map((e) => e.event), ["deep", "done"]);
});

test("Explorer stream() reuses pre-serialized SSE frames on warm LRU hits, shares default->deep cache, and invalidates on history revision", async () => {
  const PROFILES = [
    { name: "reranked", aliases: ["deep", "default"], provider: { kind: "plugin" } },
    { name: "builtin", aliases: ["fast"], provider: { kind: "engine" } },
  ];
  const history = createHistory();
  let searchCalls = 0;
  const seenProfiles = [];
  const explorer = createExplorer({
    upstream: async (path, _method, body) => {
      if (path === "/v0/search/profiles") return { status: 200, data: { items: PROFILES } };
      if (path === "/v0/corpora/c1") return { status: 200, data: { corpus_id: "c1", name: "C1", effective_retrieval: { fields: [] } } };
      if (path === "/v0/search") {
        searchCalls++;
        seenProfiles.push(body.profile ?? null);
        return {
          status: 200,
          serverTiming: "rerank;dur=210",
          data: {
            items: [
              {
                record_id: "rec_1",
                version_id: "ver_1",
                rank: 1,
                score: 0.92,
                source: { corpus_id: "c1", namespace: "ns", record_key: "k1" },
                title: "Headline",
                text: "Body text",
                common_metadata: { published_at: "2026-05-02T09:00:00Z" },
              },
            ],
          },
        };
      }
      throw new Error(`unexpected ${path}`);
    },
    readable: async () => ["c1"],
    picked: () => ["c1"],
    demo: () => "c1",
    history,
  });

  // 1. Warm the default (= deep) cache via explorer.page() first.
  const pageFromJson = await explorer.page(new URLSearchParams({ q: "harbor", modality: "text" }));
  assert.equal(searchCalls, 1);
  assert.equal(pageFromJson[FROM_SEARCH_CACHE], undefined);

  // 2. stream() for the same query hits the warm default->deep cache with ZERO duplicate upstream fast/deep calls!
  const hit1 = [];
  await explorer.stream(new URLSearchParams({ q: "harbor", modality: "text" }), {
    onEvent: (event, data, frame) => hit1.push({ event, data, frame }),
  });
  assert.equal(searchCalls, 1, "warm default->deep cache must not spawn any upstream fast or deep call");
  assert.deepEqual(hit1.map((e) => e.event), ["deep", "done"]);
  assert.equal(hit1[0].data[FROM_SEARCH_CACHE], true);
  assert.equal(typeof hit1[0].frame, "string");
  assert.equal(hit1[1].frame, 'event: done\ndata: {"stage":"deep"}\n\n');

  // 3. A second warm hit reuses the exact same cached page object and pre-serialized SSE frame string (no re-build / re-stringify).
  const hit2 = [];
  await explorer.stream(new URLSearchParams({ q: "harbor", modality: "text" }), {
    onEvent: (event, data, frame) => hit2.push({ event, data, frame }),
  });
  assert.equal(searchCalls, 1);
  assert.equal(hit2[0].data, hit1[0].data, "cached page reference must be reused without cloning");
  assert.equal(hit2[0].frame, hit1[0].frame, "pre-serialized SSE frame string must be reused");
  assert.equal(hit2[0].data[FROM_SEARCH_CACHE], true);

  // 4. Noting a new version bumps history.revision(), cleanly rebuilding version numbers instead of serving stale metadata.
  const revBefore = history.revision();
  history.note("rec_1", "ver_0", "2026-05-01T08:00:00Z");
  history.note("rec_1", "ver_1", "2026-05-02T09:00:00Z");
  assert.ok(history.revision() > revBefore);

  const hit3 = [];
  await explorer.stream(new URLSearchParams({ q: "harbor", modality: "text" }), {
    onEvent: (event, data, frame) => hit3.push({ event, data, frame }),
  });
  assert.equal(searchCalls, 1, "still served from searchCache without upstream search");
  assert.equal(hit3[0].data.items[0].version, 2, "rebuilt page reflects updated history version count");
  assert.notEqual(hit3[0].frame, hit2[0].frame, "rebuilt page produces updated SSE frame");
  assert.equal(hit3[0].data[FROM_SEARCH_CACHE], true);
});

test("Explorer stream() non-progressive branch starts cold corpus resolution concurrently with search and list", async () => {
  const PROFILES_SINGLE = [
    { name: "builtin", aliases: ["default"], provider: { kind: "engine" } },
  ];
  for (const mode of ["query", "list"]) {
    let corporaStarted = false;
    let releaseWork;
    const workGate = new Promise((resolve) => {
      releaseWork = resolve;
    });
    let corporaStartedBeforeWorkFinished = false;

    const explorer = createExplorer({
      upstream: async (path) => {
        if (path === "/v0/search/profiles") return { status: 200, data: { items: PROFILES_SINGLE } };
        if (path === "/v0/corpora/c1") {
          corporaStarted = true;
          return { status: 200, data: { corpus_id: "c1", name: "C1", effective_retrieval: { fields: [] } } };
        }
        if (path === "/v0/search") {
          await workGate;
          corporaStartedBeforeWorkFinished = corporaStarted;
          return {
            status: 200,
            data: {
              items: [
                {
                  record_id: "rec_1",
                  version_id: "ver_1",
                  rank: 1,
                  score: 0.9,
                  source: { corpus_id: "c1", namespace: "ns", record_key: "k1" },
                  title: "Headline",
                  text: "Body text",
                  common_metadata: { published_at: "2026-05-02T09:00:00Z" },
                },
              ],
            },
          };
        }
        if (path.startsWith("/v0/records?")) {
          await workGate;
          corporaStartedBeforeWorkFinished = corporaStarted;
          return {
            status: 200,
            data: {
              items: [
                {
                  record_id: "rec_1",
                  latest_version_id: "ver_1",
                  corpus_id: "c1",
                  namespace: "ns",
                  record_key: "k1",
                  title: "Headline",
                  excerpt: "Body text",
                  common_metadata: { published_at: "2026-05-02T09:00:00Z" },
                },
              ],
            },
          };
        }
        throw new Error(`unexpected ${path}`);
      },
      readable: async () => ["c1"],
      picked: () => ["c1"],
      demo: () => "c1",
      history: createHistory(),
    });

    const events = [];
    const params = mode === "query" ? new URLSearchParams({ q: "harbor" }) : new URLSearchParams();
    const run = explorer.stream(params, {
      onEvent: (event, data) => events.push({ event, data }),
    });
    // Wait a macrotask so both the primary search/list and concurrent corpus fetch start.
    await new Promise((r) => setTimeout(r, 10));
    releaseWork();
    await run;

    assert.equal(
      corporaStartedBeforeWorkFinished,
      true,
      `cold resolveCorpora() must run concurrently with ${mode} in non-progressive stream()`,
    );
    assert.deepEqual(events.map((e) => e.event), ["deep", "done"]);
  }
});
