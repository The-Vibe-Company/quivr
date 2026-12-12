import assert from "node:assert/strict";
import test from "node:test";
import {
  explorerProfiles,
  fetchExplore,
  formatTimingDetail,
  imageFactRows,
  imageMetadataOf,
  imagePartOf,
  partContentUrl,
  predicatesOf,
  preserveStageLead,
  rangeLabel,
  readState,
  reconcileExplorePage,
  sameExploreItem,
  searchTimingMs,
  streamExplore,
  textsOf,
  wordCount,
  writeState,
} from "../src/lib/explore.ts";
import { APIError } from "../src/lib/search.ts";

test("Explorer links keep explicit profiles and omit default or invalid values", () => {
  for (const profile of ["fast", "deep"]) {
    const state = readState(new URLSearchParams(`q=port&profile=${profile}`));
    assert.equal(state.profile, profile);
    assert.equal(writeState(state).get("profile"), profile);
    assert.equal(writeState(state, profile).has("profile"), false);
  }
  for (const address of ["q=port", "profile=default", "profile=unknown"]) {
    const state = readState(new URLSearchParams(address));
    assert.equal(state.profile, undefined, address);
    assert.equal(writeState(state).has("profile"), false, address);
  }
});

test("Explorer discovers distinct profiles by name and alias and preserves the engine default", () => {
  const plugin = { kind: "plugin" };
  const engine = { kind: "engine" };
  const deep = { name: "deep", provider: plugin };
  const builtin = { name: "default", provider: engine };
  const cases = [
    {
      profiles: [
        { ...deep, aliases: ["deep", "default"] },
        { ...builtin, aliases: ["fast"] },
      ],
      expected: { targets: { fast: "fast", deep: "deep" }, defaultMode: "deep" },
    },
    {
      profiles: [
        { name: "reranked", aliases: ["deep"], provider: plugin },
        { name: "fast", provider: engine },
      ],
      expected: { targets: { fast: "fast", deep: "deep" }, defaultMode: "fast" },
    },
    {
      profiles: [{ name: "default", aliases: ["deep"], provider: plugin }, { name: "fast", provider: engine }],
      expected: { targets: { fast: "fast", deep: "deep" }, defaultMode: "deep" },
    },
    {
      profiles: [
        { name: "default", aliases: ["deep"], provider: plugin },
        { name: "hybrid", aliases: ["default"], provider: plugin },
      ],
      expected: { targets: { fast: "default", deep: "deep" }, defaultMode: "fast" },
    },
    {
      profiles: [builtin, deep],
      expected: { targets: { fast: "default", deep: "deep" }, defaultMode: "fast" },
    },
    {
      profiles: [
        { ...deep, aliases: ["fast", "default"] },
        { name: "reranked", aliases: ["deep"], provider: plugin },
      ],
      expected: { targets: { fast: "fast", deep: "deep" }, defaultMode: "fast" },
    },
    { profiles: [builtin, { ...deep, provider: engine }], expected: undefined },
    { profiles: [{ ...deep, aliases: ["default", "fast"] }], expected: undefined },
  ];
  for (const { profiles, expected } of cases) assert.deepEqual(explorerProfiles(profiles), expected);
});

// The Explorer's address (THE-1204): what a shared or reloaded link restores.
test("l’adresse de l’Explorer se relit à l’identique, et une date impossible n’est pas une période", () => {
  const address = "q=port&f=metadata.language%3Afr&f=desk%3Asport&range=2026-10-03..2026-10-05&window=2026-09..2026-10&sort=recent&selected=rec_1";
  const state = readState(new URLSearchParams(address));
  assert.deepEqual(state, {
    q: "port",
    selection: { "metadata.language": ["fr"], desk: ["sport"] },
    range: { from: "2026-10-03", to: "2026-10-05" },
    window: { from: "2026-09", to: "2026-10" },
    sort: "recent",
    selected: "rec_1",
  });
  assert.equal(writeState(state).toString(), address);
  for (const range of ["2026-02-31..2026-03-01", "2026-10-05..2026-10-03", "2026-10..2026-10-05"])
    assert.equal(readState(new URLSearchParams({ range })).range, undefined, range);
  assert.equal(rangeLabel({ from: "2026-10-03", to: "2026-10-05" }), "3 – 5 oct. 2026");
});

test("modality round-trips in URL state (omitted for all/invalid), defaults sort to relevance, and adds no predicate", () => {
  for (const modality of [undefined, "text", "image", "audio"]) {
    const suffix = modality ? `&modality=${modality}` : "";
    const omitted = readState(new URLSearchParams(`q=harbor${suffix}`));
    assert.equal(omitted.modality, modality);
    assert.equal(omitted.sort, "relevance");
    assert.equal(writeState(omitted).toString(), `q=harbor${suffix}`);

    const explicitRelevance = readState(new URLSearchParams(`q=harbor&sort=relevance${suffix}`));
    assert.equal(explicitRelevance.sort, "relevance");
    assert.equal(writeState(explicitRelevance).toString(), `q=harbor${suffix}`);

    const invalidSort = readState(new URLSearchParams(`q=harbor&sort=unknown${suffix}`));
    assert.equal(invalidSort.sort, "relevance");
    assert.equal(writeState(invalidSort).toString(), `q=harbor${suffix}`);

    const recent = readState(new URLSearchParams(`q=harbor&sort=recent${suffix}`));
    assert.equal(recent.sort, "recent");
    assert.equal(writeState(recent).toString(), `q=harbor&sort=recent${suffix}`);
  }

  const textBrowse = readState(new URLSearchParams("modality=text"));
  assert.equal(textBrowse.modality, "text");
  assert.equal(textBrowse.sort, "relevance");
  assert.equal(writeState(textBrowse).toString(), "modality=text");

  for (const raw of ["all", "video", ""]) {
    const state = readState(new URLSearchParams(raw ? { modality: raw } : {}));
    assert.equal("modality" in state, false);
    assert.equal(writeState({ ...state, modality: "all" }).has("modality"), false);
  }

  const types = new Map([
    ["metadata.language", "string"],
    ["metadata.source_type", "string"],
  ]);
  // The mode is no predicate: nothing picked filters nothing, and a source
  // type is filtered only when picked as a value.
  assert.deepEqual(predicatesOf({}, types), []);
  assert.deepEqual(predicatesOf({ "metadata.language": ["fr"] }, types), [
    { field: "metadata.language", any_of: ["fr"] },
  ]);
  assert.deepEqual(predicatesOf({ "metadata.source_type": ["photo"] }, types), [
    { field: "metadata.source_type", any_of: ["photo"] },
  ]);
});

test("fetchExplore passes explicit modality query param without forcing metadata.source_type", async () => {
  const urls = [];
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async (url) => {
    urls.push(String(url));
    return new Response(JSON.stringify({ items: [] }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  };
  try {
    const types = new Map([["metadata.language", "string"]]);
    const userPreds = predicatesOf({ "metadata.language": ["fr"] }, types);
    await fetchExplore(["c1", "c2"], userPreds, { q: "harbor", modality: "image" });
    await fetchExplore(["c1"], [], { cursor: "cur_1", modality: "text" });
    await fetchExplore(["c1"], [], { q: "harbor", modality: "all" });
    await fetchExplore(["c1"], [], { q: "harbor" });
  } finally {
    globalThis.fetch = originalFetch;
  }

  const first = new URL(urls[0], "http://local");
  assert.equal(first.pathname, "/demo/explore");
  assert.equal(first.searchParams.get("corpora"), "c1,c2");
  assert.equal(first.searchParams.get("q"), "harbor");
  assert.equal(first.searchParams.get("modality"), "image");
  assert.deepEqual(JSON.parse(first.searchParams.get("metadata")), [
    { field: "metadata.language", any_of: ["fr"] },
  ]);

  const second = new URL(urls[1], "http://local");
  assert.equal(second.searchParams.get("cursor"), "cur_1");
  assert.equal(second.searchParams.get("modality"), "text");
  assert.equal(second.searchParams.has("metadata"), false);

  assert.equal(new URL(urls[2], "http://local").searchParams.has("modality"), false);
  assert.equal(new URL(urls[3], "http://local").searchParams.has("modality"), false);
});

test("partContentUrl encodes segments and defaults to thumbnail variant", () => {
  assert.equal(
    partContentUrl("rec/1", "ver 2", "img#0"),
    "/demo/explore/records/rec%2F1/versions/ver%202/parts/img%230/content?variant=thumbnail",
  );
  assert.equal(
    partContentUrl("rec_1", "ver_1", "image", "preview"),
    "/demo/explore/records/rec_1/versions/ver_1/parts/image/content?variant=preview",
  );
  assert.equal(
    partContentUrl("rec_1", "ver_1", "image", "original"),
    "/demo/explore/records/rec_1/versions/ver_1/parts/image/content?variant=original",
  );
});

test("imageMetadataOf, imagePartOf, imageFactRows, textsOf, and searchTimingMs handle image versions cleanly", () => {
  const version = {
    record_id: "rec_photo",
    version_id: "ver_photo",
    manifest: {
      parts: [
        { key: "image", role: "image", content: { kind: "blob", blob_id: "blob_1", media_type: "image/jpeg" } },
        { key: "title", role: "title", parent_key: "image", content: { kind: "text", text: "Harbor lights" } },
        { key: "caption", role: "caption", parent_key: "image", content: { kind: "text", text: "Boats moored at dusk." } },
        { key: "meta", role: "metadata", parent_key: "image", content: { kind: "text", text: "Camera: ExampleCam\nImage: JPEG, 1600 x 1200" } },
        { key: "raw", role: "source_html", content: { kind: "text", text: "<p>ignored</p>" } },
      ],
    },
    extensions: {
      "image-metadata.image": {
        schema_version: "1",
        data: {
          width: 1600,
          height: 1200,
          format: "jpeg",
          exif_orientation: 1,
          camera: { make: "ExampleCam", model: "ExampleCam M5", lens: "50mm f/1.8" },
          exposure: { focal_length_mm: 50, f_number: 2.8, exposure_time_s: 0.004, iso: 400 },
          location: { sublocation: "Old Pier", city: "Harborville", country: "Exampleland" },
          captured_at: "2026-05-01T18:30:00Z",
          headline: "Harbor lights",
          caption: "Boats moored at dusk.",
          keywords: ["harbor", "dusk"],
          creator: ["Alex Photographer"],
          credit: "Example Photo Pool",
          source: "Example Archive",
          copyright: "CC-BY Example",
        },
      },
    },
    availability: { state: "retrieval_ready", searchable: true, is_current: true },
  };

  assert.equal(imagePartOf(version)?.key, "image");
  const meta = imageMetadataOf(version);
  assert.ok(meta);
  assert.equal(meta.width, 1600);
  assert.equal(meta.height, 1200);
  assert.equal(meta.format, "jpeg");
  assert.deepEqual(meta.camera, { make: "ExampleCam", model: "ExampleCam M5", lens: "50mm f/1.8" });
  assert.equal(meta.credit, "Example Photo Pool");
  assert.deepEqual(meta.creator, ["Alex Photographer"]);
  assert.equal(imageMetadataOf({ ...version, extensions: {} }), null);

  const facts = Object.fromEntries(imageFactRows(meta, { includeKeywords: true }));
  assert.equal(facts.Dimensions, "1\u202f600 × 1\u202f200 px");
  assert.equal(facts.Format, "JPEG");
  assert.equal(facts.Appareil, "ExampleCam M5 · 50mm f/1.8");
  assert.equal(facts.Exposition, "50 mm · f/2,8 · 1/250 s · ISO 400");
  // Non-unit sub-second exposures and >= 1s exposures preserve decimal precision.
  assert.equal(
    Object.fromEntries(imageFactRows({ exposure: { exposure_time_s: 0.4 } })).Exposition,
    "0,4 s",
  );
  assert.equal(
    Object.fromEntries(imageFactRows({ exposure: { exposure_time_s: 1.25 } })).Exposition,
    "1,25 s",
  );
  assert.equal(facts.Lieu, "Old Pier, Harborville, Exampleland");
  assert.equal(facts.Auteur, "Alex Photographer");
  assert.equal(facts.Crédit, "Example Photo Pool");
  assert.equal(facts.Source, "Example Archive");
  assert.equal(facts.Droits, "CC-BY Example");
  assert.equal(facts["Mots-clés"], "harbor, dusk");

  const split = textsOf(version);
  assert.equal(split.title, "Harbor lights");
  assert.deepEqual(split.captions, [{ key: "caption", role: "caption", text: "Boats moored at dusk." }]);
  assert.deepEqual(split.metadata, [{ key: "meta", role: "metadata", text: "Camera: ExampleCam\nImage: JPEG, 1600 x 1200" }]);
  assert.deepEqual(split.texts, []);
  // wordCount includes title + caption, excludes raw technical metadata blob.
  assert.equal(wordCount(version), 6);

  assert.equal(searchTimingMs({ routing: 1.5, encode: 4.25, fuse: 0.8 }), 7);
  assert.equal(searchTimingMs({ total: 42.3, app: 40, encode: 10 }), 42);
  assert.equal(searchTimingMs({ app: 50.2, routing: 3, plugin: 39, encode: 15, index: 20 }), 50);
  assert.equal(searchTimingMs({}), undefined);
  assert.equal(searchTimingMs(undefined), undefined);
  assert.match(formatTimingDetail({ routing: 1.5, encode: 4.2 }), /routing : 1,5 ms · encode : 4,2 ms/);
});

test("fetchExplore gives browsing the 35-second client guideline and searches their own headroom", async (t) => {
  const deadline = t.mock.method(AbortSignal, "timeout", () => new AbortController().signal);
  t.mock.method(globalThis, "fetch", async () => Response.json({ items: [] }));

  await fetchExplore(["c1"], [], { cursor: "cur_1" });
  assert.equal(deadline.mock.calls.at(-1).arguments[0], 35_000);

  await fetchExplore(["c1"], [], { q: "harbor" });
  assert.equal(deadline.mock.calls.at(-1).arguments[0], 40_000);
});

test("streamExplore parses chunked SSE stages, falls back to fetchExplore when unsupported, and handles degraded/error/abort cleanly", async (t) => {
  const encoder = new TextEncoder();
  const streamFrom = (chunks) =>
    new ReadableStream({
      async start(controller) {
        for (const chunk of chunks) {
          controller.enqueue(typeof chunk === "string" ? encoder.encode(chunk) : chunk);
          await Promise.resolve();
        }
        controller.close();
      },
    });

  // 1. Multi-chunk SSE with split UTF-8, CRLF, keepalive comments, fast -> deep -> done.
  const fastPayload = JSON.stringify({ items: [{ record_id: "r1", title: "Café rapide" }], timing: { fuse: 12 } });
  const deepPayload = JSON.stringify({ items: [{ record_id: "r2", title: "Résultat affiné" }], timing: { rerank: 210 } });
  const fastBytes = encoder.encode(`: keepalive\r\nevent: fast\r\ndata: ${fastPayload}\r\n\r\n`);
  const splitAt = fastBytes.indexOf(0xc3) + 1; // Split right in the middle of the 2-byte UTF-8 "é".
  const calls = [];
  t.mock.method(globalThis, "fetch", async (url, init) => {
    calls.push({ url: String(url), accept: init?.headers?.Accept });
    return new Response(
      streamFrom([
        fastBytes.subarray(0, splitAt),
        fastBytes.subarray(splitAt),
        `event: deep\ndata: ${deepPayload}\n\nevent: done\ndata: {"stage":"deep"}\n\n`,
      ]),
      { status: 200, headers: { "Content-Type": "text/event-stream; charset=utf-8" } },
    );
  });

  const stages = [];
  const final = await streamExplore(
    ["c1"],
    [],
    { q: "café", modality: "text", profile: "deep" },
    { onStage: (stage, page) => stages.push({ stage, ids: page.items.map((i) => i.record_id), title: page.items[0]?.title }) },
  );
  assert.equal(calls.length, 1);
  assert.equal(new URL(calls[0].url, "http://local").pathname, "/demo/explore/stream");
  assert.equal(calls[0].accept, "text/event-stream");
  assert.deepEqual(stages, [
    { stage: "fast", ids: ["r1"], title: "Café rapide" },
    { stage: "deep", ids: ["r2"], title: "Résultat affiné" },
  ]);
  assert.deepEqual(final.items.map((i) => i.record_id), ["r2"]);

  // 2. Seamless fallback to fetchExplore JSON on 404 or non-SSE content-type.
  const fallbackUrls = [];
  const deadline = t.mock.method(AbortSignal, "timeout", () => new AbortController().signal);
  t.mock.method(globalThis, "fetch", async (url) => {
    const u = String(url);
    fallbackUrls.push(new URL(u, "http://local").pathname);
    if (u.startsWith("/demo/explore/stream")) {
      return new Response(JSON.stringify({ message: "Not mocked" }), {
        status: 404,
        headers: { "Content-Type": "application/json" },
      });
    }
    return new Response(JSON.stringify({ items: [{ record_id: "r_json" }] }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  });
  const fromFallback = await streamExplore(["c1"], [], { q: "port", modality: "text", profile: "deep" });
  assert.deepEqual(fallbackUrls, ["/demo/explore/stream", "/demo/explore"]);
  assert.deepEqual(deadline.mock.calls.map((call) => call.arguments[0]), [40_000], "a JSON retry shares the SSE deadline");
  deadline.mock.restore();
  assert.deepEqual(fromFallback.items.map((i) => i.record_id), ["r_json"]);

  // 3. HTTP 401/422 does NOT fall back to fetchExplore; throws APIError directly.
  const authUrls = [];
  t.mock.method(globalThis, "fetch", async (url) => {
    authUrls.push(new URL(String(url), "http://local").pathname);
    return new Response(JSON.stringify({ message: "Ouvrez la démo pour continuer." }), {
      status: 401,
      headers: { "Content-Type": "application/json" },
    });
  });
  await assert.rejects(
    streamExplore(["c1"], [], { q: "port" }),
    (err) => err instanceof APIError && err.status === 401,
  );
  assert.deepEqual(authUrls, ["/demo/explore/stream"]);

  // 4. Stream ending with done (or dropping) after fast succeeded keeps fast results cleanly.
  let pullCount = 0;
  t.mock.method(globalThis, "fetch", async () =>
    new Response(
      new ReadableStream({
        pull(controller) {
          if (pullCount++ === 0) controller.enqueue(encoder.encode(`event: fast\ndata: ${fastPayload}\n\n`));
          else controller.error(new Error("connection reset"));
        },
      }),
      { status: 200, headers: { "Content-Type": "text/event-stream" } },
    ),
  );
  const keptFast = await streamExplore(["c1"], [], { q: "port" });
  assert.deepEqual(keptFast.items.map((i) => i.record_id), ["r1"]);

  // A change in the authorized scope supersedes any result already displayed.
  for (const status of [401, 403, 409]) {
    t.mock.method(globalThis, "fetch", async () =>
      new Response(streamFrom([fastBytes, `event: error\ndata: {"status":${status}}\n\n`]), {
        headers: { "Content-Type": "text/event-stream" },
      }),
    );
    await assert.rejects(streamExplore(["c1"], [], { q: "port" }), { status });
  }

  // 5. event: error with no prior stage rejects with APIError.
  t.mock.method(globalThis, "fetch", async () =>
    new Response(
      streamFrom([`event: error\ndata: ${JSON.stringify({ status: 503, code: "demo_unavailable", message: "Indisponible", retryable: true })}\n\n`]),
      { status: 200, headers: { "Content-Type": "text/event-stream" } },
    ),
  );
  await assert.rejects(
    streamExplore(["c1"], [], { q: "port" }),
    (err) => err instanceof APIError && err.status === 503 && err.retryable === true,
  );

  // 6. Client abort cancels stream and rejects with AbortError.
  const controller = new AbortController();
  t.mock.method(globalThis, "fetch", async (_url, init) => {
    const readSignal = init.signal;
    return new Response(
      new ReadableStream({
        start(streamCtrl) {
          readSignal.addEventListener("abort", () => streamCtrl.error(readSignal.reason), { once: true });
        },
      }),
      { status: 200, headers: { "Content-Type": "text/event-stream" } },
    );
  });
  const pending = streamExplore(["c1"], [], { q: "port" }, {}, controller.signal);
  await Promise.resolve();
  controller.abort();
  await assert.rejects(pending, { name: "AbortError" });

  // 7. Split CRLF delimiter across chunk boundary (\r at end of chunk 1, \n at start of chunk 2).
  t.mock.method(globalThis, "fetch", async () =>
    new Response(
      streamFrom([
        `event: fast\r\ndata: ${fastPayload}\r`,
        `\n\r\nevent: done\r\ndata: {"stage":"fast"}\r\n\r\n`,
      ]),
      { status: 200, headers: { "Content-Type": "text/event-stream" } },
    ),
  );
  const splitCrlf = [];
  const splitCrlfFinal = await streamExplore(["c1"], [], { q: "port" }, {
    onStage: (stage, page) => splitCrlf.push({ stage, ids: page.items.map((i) => i.record_id) }),
  });
  assert.deepEqual(splitCrlf, [{ stage: "fast", ids: ["r1"] }]);
  assert.deepEqual(splitCrlfFinal.items.map((i) => i.record_id), ["r1"]);
});

test("reconcileExplorePage and preserveStageLead eliminate redundant churn when deep matches or overlaps fast", () => {
  const makeItem = (id, overrides = {}) => ({
    record_id: id,
    version_id: `ver_${id}`,
    corpus_id: "wires",
    namespace: "wire",
    title: `Headline ${id}`,
    excerpt: `Excerpt ${id}`,
    published_at: "2026-05-02T09:00:00Z",
    metadata: { "metadata.language": ["fr"], "metadata.subjects": ["economie", "port"] },
    version: 1,
    score: 0.03,
    ...overrides,
  });

  const fastA = makeItem("r1", { score: 0.031 });
  const fastB = makeItem("r2", { score: 0.028 });
  const fastPage = { items: [fastA, fastB], timing: { fuse: 14 } };

  // 1. Same top-N IDs in same order (even with updated reranker scores + timing) reuses EXACT items array & item refs!
  const deepSameOrder = {
    items: [makeItem("r1", { score: 0.94 }), makeItem("r2", { score: 0.87 })],
    timing: { rerank: 280 },
  };
  assert.equal(sameExploreItem(fastA, deepSameOrder.items[0]), true);
  const reconciledSame = reconcileExplorePage(fastPage, deepSameOrder);
  assert.equal(reconciledSame.items, fastPage.items, "identical order must reuse previous items array reference");
  assert.equal(reconciledSame.items[0], fastA);
  assert.equal(reconciledSame.items[1], fastB);
  assert.deepEqual(reconciledSame.timing, { rerank: 280 });

  // 2. Reordered + new item preserves exact object references for unchanged rows and swaps modified/new rows.
  const deepReordered = {
    items: [
      makeItem("r3", { score: 0.99 }),
      makeItem("r2", { score: 0.91 }),
      makeItem("r1", { score: 0.82, title: "Updated headline r1" }),
    ],
    timing: { rerank: 310 },
  };
  const reconciledReorder = reconcileExplorePage(fastPage, deepReordered);
  assert.notEqual(reconciledReorder.items, fastPage.items);
  assert.equal(reconciledReorder.items[0].record_id, "r3");
  assert.equal(reconciledReorder.items[1], fastB, "unchanged overlapping item must preserve exact object reference");
  assert.notEqual(reconciledReorder.items[2], fastA, "changed title must use incoming item");
  assert.equal(reconciledReorder.items[2].title, "Updated headline r1");

  // 3. preserveStageLead keeps fast's auto-previewed record anchored when still present, falls back when dropped.
  assert.deepEqual(
    preserveStageLead({ byDate: "r1", byRank: "r1" }, { byDate: "r3", byRank: "r3" }, reconciledReorder.items),
    { byDate: "r1", byRank: "r1" },
  );
  assert.deepEqual(
    preserveStageLead({ byDate: "r_gone", byRank: "r1" }, { byDate: "r3", byRank: "r3" }, reconciledReorder.items),
    { byDate: "r3", byRank: "r1" },
  );
  assert.deepEqual(
    preserveStageLead({ byDate: undefined, byRank: undefined }, { byDate: "r3", byRank: "r3" }, reconciledReorder.items),
    { byDate: "r3", byRank: "r3" },
  );
});
