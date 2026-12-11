import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import http from "node:http";
import test from "node:test";
import { createImages } from "../images.mjs";
import { createRecordReads } from "../record-reads.mjs";

const photoRecord = (id, corpus = "demo", extra = {}) => ({
  record_id: id,
  source: { corpus_id: corpus, namespace: "photo-pool", record_key: `img/${id}.jpg` },
  withdrawn: false,
  current_version_id: `ver_${id}`,
  ...extra,
});

const photoVersion = (id, { headline, caption, blobId = `blob_${id}`, width = 1600, height = 1200, credit = "Example Pool", capturedAt = "2026-05-01T08:30:00Z" } = {}) => ({
  record_id: id,
  version_id: `ver_${id}`,
  accepted_at: "2026-05-01T10:00:00Z",
  manifest: {
    parts: [
      {
        key: "image",
        role: "image",
        content: { kind: "blob", blob_id: blobId, media_type: "image/jpeg" },
      },
      ...(headline
        ? [{ key: "title", role: "title", parent_key: "image", content: { kind: "text", text: headline } }]
        : []),
      ...(caption
        ? [{ key: "caption", role: "caption", parent_key: "image", content: { kind: "text", text: caption } }]
        : []),
    ],
  },
  extensions: {
    "image-metadata.image": {
      schema_version: "1",
      data: {
        width,
        height,
        format: "jpeg",
        headline,
        caption,
        credit,
        captured_at: capturedAt,
      },
    },
  },
});

// A pre-0.23 engine refuses the listing's native modality parameter.
const refusesNativeList = (path) =>
  path.startsWith("/v0/records?") && new URL(path, "http://local").searchParams.has("modality")
    ? { status: 422, data: { code: "invalid_query" } }
    : null;

const textVersion = (id) => ({
  record_id: id,
  version_id: `ver_${id}`,
  accepted_at: "2026-05-01T09:00:00Z",
  manifest: {
    parts: [{ key: "body", role: "body", content: { kind: "text", text: "Text only article" } }],
  },
});

test("GET /demo/images/feed returns recent image items and falls back on metadata_filter_unavailable", async () => {
  const calls = [];
  const images = createImages({
    readable: async () => ["demo", "wires"],
    upstream: async (path) => {
      calls.push(path);
      const refused = refusesNativeList(path);
      if (refused) return refused;
      if (path.startsWith("/v0/records?") && path.includes("metadata=")) {
        return { status: 422, data: { code: "metadata_filter_unavailable" } };
      }
      if (path.startsWith("/v0/records?")) {
        return {
          status: 200,
          data: {
            items: [
              photoRecord("rec_img1", "demo"),
              photoRecord("rec_text", "demo"),
              photoRecord("rec_img2", "wires"),
            ],
          },
        };
      }
      if (path === "/v0/records/rec_img1/versions/ver_rec_img1")
        return { status: 200, data: photoVersion("rec_img1", { headline: "Harbor sunrise", caption: "Boats at dawn" }) };
      if (path === "/v0/records/rec_text/versions/ver_rec_text")
        return { status: 200, data: textVersion("rec_text") };
      if (path === "/v0/records/rec_img2/versions/ver_rec_img2")
        return { status: 200, data: photoVersion("rec_img2", { headline: "Mountain ridge", caption: "Snowy peaks", width: 2000, height: 1333 }) };
      return { status: 404, data: {} };
    },
  });

  const feed = await images.feed(new URLSearchParams({ limit: "20" }));
  assert.equal(calls.filter((p) => p.startsWith("/v0/records?") && !p.includes("modality=")).length, 2);
  assert.deepEqual(feed.corpora, ["demo", "wires"]);
  assert.equal(feed.total, 2);
  assert.equal(feed.items.length, 2);
  assert.equal(feed.items[0].record_id, "rec_img1");
  assert.equal(feed.items[0].headline, "Harbor sunrise");
  assert.equal(feed.items[0].caption, "Boats at dawn");
  assert.equal(feed.items[0].source, "Example Pool");
  assert.equal(feed.items[0].created_at, "2026-05-01T08:30:00Z");
  assert.deepEqual(feed.items[0].media, {
    part_key: "image",
    media_type: "image/jpeg",
    blob_id: "blob_rec_img1",
    width: 1600,
    height: 1200,
    thumbnail_url:
      "/demo/explore/records/rec_img1/versions/ver_rec_img1/parts/image/content?variant=thumbnail",
  });
  assert.equal(feed.items[1].record_id, "rec_img2");
  assert.equal(typeof feed.timing.total_ms, "number");
  assert.equal(typeof feed.timing.core_ms, "number");

  // Unauthorized corpus is refused with 403; invalid limit is refused with 400.
  await assert.rejects(
    images.feed(new URLSearchParams({ corpora: "secret" })),
    (err) => err.status === 403,
  );
  await assert.rejects(
    images.feed(new URLSearchParams({ limit: "0" })),
    (err) => err.status === 400,
  );
});

test("POST /demo/images/search validates query vs query_blob_id and corpus fence", async () => {
  const images = createImages({
    readable: async () => ["demo"],
    upstream: async () => {
      throw new Error("should not call upstream");
    },
  });

  await assert.rejects(images.search({}), (err) => err.status === 400);
  await assert.rejects(
    images.search({ query: "boats", query_blob_id: "blob_1" }),
    (err) => err.status === 400,
  );
  await assert.rejects(
    images.search({ query_blob_id: "../bad" }),
    (err) => err.status === 400,
  );
  await assert.rejects(
    images.search({ query: "boats", corpora: ["other"] }),
    (err) => err.status === 403,
  );
});

test("POST /demo/images/search Text->Image sends modalities with include_media when allowlisted and falls back on modality_filter_unavailable", async () => {
  const sent = [];
  const images = createImages({
    readable: async () => ["demo", "wires"],
    thumbnailOrigins: ["https://storage.example"],
    upstream: async (path, method, body) => {
      if (path === "/v0/search" && method === "POST") {
        sent.push(body);
        if (body.filter?.modalities) {
          return { status: 409, data: { code: "modality_filter_unavailable" } };
        }
        return {
          status: 200,
          serverTiming: "routing;dur=2.1, index;dur=19.4, total;dur=24.0",
          data: {
            items: [
              {
                record_id: "rec_img1",
                version_id: "ver_rec_img1",
                rank: 1,
                score: 0.87,
                modality: "image",
              },
            ],
            retrieval_profile: { name: "default", version: "1" },
          },
        };
      }
      if (path === "/v0/records/rec_img1")
        return { status: 200, data: photoRecord("rec_img1", "wires") };
      if (path === "/v0/records/rec_img1/versions/ver_rec_img1")
        return { status: 200, data: photoVersion("rec_img1", { headline: "Harbor sunrise", caption: "Boats at dawn" }) };
      return { status: 404, data: {} };
    },
  });

  const { data, serverTiming } = await images.search({
    query: "harbor boats",
    corpora: ["wires"],
    limit: 12,
  });

  assert.equal(sent.length, 2);
  assert.deepEqual(sent[0], {
    query: "harbor boats",
    corpus_ids: ["wires"],
    limit: 12,
    include_media: true,
    filter: { modalities: ["image"] },
  });
  assert.deepEqual(sent[1], {
    query: "harbor boats",
    corpus_ids: ["wires"],
    limit: 12,
    include_media: true,
    filter: { metadata: [{ field: "metadata.source_type", any_of: ["image", "photo"] }] },
  });
  assert.equal(data.mode, "text_to_image");
  assert.equal(data.fallback, "source_type_metadata");
  assert.equal(data.items.length, 1);
  assert.equal(data.items[0].headline, "Harbor sunrise");
  assert.equal(data.items[0].score, 0.87);
  assert.equal(data.items[0].modality, "image");
  assert.equal(data.items[0].media.blob_id, "blob_rec_img1");
  assert.equal(
    data.items[0].media.thumbnail_url,
    "/demo/explore/records/rec_img1/versions/ver_rec_img1/parts/image/content?variant=thumbnail",
  );
  assert.equal(data.timing.phases.total, 24);
  assert.equal(serverTiming, "routing;dur=2.1, index;dur=19.4, total;dur=24.0");
});

test("image searches share one deadline across fallback and hydration, and stop on abort", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });
  const calls = [];
  const controller = new AbortController();
  const images = createImages({
    readable: async () => ["photos"],
    upstream: async (path, _method, body, timeout) => {
      calls.push([path, timeout]);
      if (body?.query === "cancel") controller.abort();
      if (body?.filter?.modalities) {
        t.mock.timers.tick(26_000);
        return { status: 422, data: { code: "modality_filter_unavailable" } };
      }
      if (path === "/v0/search") {
        t.mock.timers.tick(7_000);
        return { status: 200, data: { items: [{ record_id: "r", version_id: "v" }] } };
      }
      t.mock.timers.tick(2_000);
      return { status: 503, data: {} };
    },
  });
  await assert.rejects(images.search({ query_blob_id: "blob_seed" }), { status: 503 });
  assert.deepEqual(calls, [
    ["/v0/search", 35_000],
    ["/v0/search", 9_000],
    ["/v0/records/lookup", 2_000],
  ]);
  calls.length = 0;
  await assert.rejects(images.search({ query: "cancel" }, controller.signal), { name: "AbortError" });
  assert.deepEqual(calls, [["/v0/search", 35_000]]);
});

test("a server-side image search keeps the caller's metadata predicates on every engine search and marks the engine's guesses", async () => {
  // The research agent searches photos with its turn's mandatory predicates (OpenBoard #44496): no fallback may drop them,
  // and a hit the engine only guessed at must stay recognizable, since the agent shows convincing matches only.
  const sent = [];
  const images = createImages({
    readable: async () => ["wires"],
    upstream: async (path, method, body) => {
      if (path === "/v0/search" && method === "POST") {
        sent.push(body);
        if (body.filter?.modalities) return { status: 409, data: { code: "modality_filter_unavailable" } };
        if (body.query_blob_id && body.filter?.metadata) return { status: 422, data: { code: "metadata_filter_unavailable" } };
        return {
          status: 200,
          data: {
            low_confidence: true,
            items: [{ record_id: "rec_img1", version_id: "ver_rec_img1", rank: 1, low_confidence: true, source: { corpus_id: "wires" }, headline: "Harbor", media: { part_key: "image", media_type: "image/png" } }],
          },
        };
      }
      return { status: 404, data: {} };
    },
  });
  const metadata = [{ field: "metadata.language", any_of: ["fr"] }];
  const { data } = await images.search({ query: "harbor", corpora: ["wires"], limit: 8 }, new AbortController().signal, { metadata });
  assert.deepEqual(sent.map((b) => b.filter), [
    { modalities: ["image"], metadata },
    { metadata: [{ field: "metadata.source_type", any_of: ["image", "photo"] }, ...metadata] },
  ]);
  assert.equal(data.low_confidence, true);
  assert.deepEqual(data.items.map((i) => [i.record_id, i.low_confidence]), [["rec_img1", true]]);

  // The legacy predicate and a selected source type must intersect in a single field.
  sent.length = 0;
  const selected = [{ field: "metadata.source_type", any_of: ["photo", "text"] }, ...metadata];
  await images.search({ query: "harbor" }, undefined, { metadata: selected });
  assert.deepEqual(sent.map((b) => b.filter), [
    { modalities: ["image"], metadata: selected },
    { metadata: [{ field: "metadata.source_type", any_of: ["photo"] }, ...metadata] },
  ]);
  sent.length = 0;
  const text = [{ field: "metadata.source_type", any_of: ["text"] }];
  const empty = await images.search({ query: "harbor" }, undefined, { metadata: text });
  assert.deepEqual(empty.data.items, []);
  assert.deepEqual(sent.map((b) => b.filter), [{ modalities: ["image"], metadata: text }]);

  // An older engine unable to apply a mandatory predicate must not get an unfiltered retry.
  sent.length = 0;
  await assert.rejects(images.search({ query_blob_id: "blob_seed" }, undefined, { metadata }), {
    status: 422, code: "metadata_filter_unavailable",
  });
  assert.deepEqual(sent.map((b) => b.filter), [
    { modalities: ["image"], metadata },
    { metadata: [{ field: "metadata.source_type", any_of: ["image", "photo"] }, ...metadata] },
  ]);
});

test("POST /demo/images/search requests include_media and uses hydrated hit.media without extra version reads", async () => {
  let versionCalls = 0;
  let hasCaption = true;
  const images = createImages({
    readable: async () => ["wires"],
    thumbnailOrigins: ["https://signed.example"],
    upstream: async (path, method, body) => {
      if (path === "/v0/search" && method === "POST") {
        assert.equal(body.query_blob_id, "blob_seed");
        assert.equal(body.include_media, true);
        assert.deepEqual(body.filter, { modalities: ["image"] });
        return {
          status: 200,
          serverTiming: "encode;dur=35.0, index;dur=12.0",
          data: {
            items: [
              {
                record_id: "rec_match",
                version_id: "ver_match",
                source: { corpus_id: "wires", namespace: "Photo Pool" },
                title: "Similar harbor view",
                excerpt: { text: "A matching passage from another part." },
                common_metadata: {
                  caption: hasCaption ? "Mooring lines in morning mist" : undefined,
                  published_at: "2030-01-02T00:00:00Z",
                },
                rank: 1,
                score: 0.94,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_match",
                  width: 1200,
                  height: 800,
                  thumbnail_url: "https://signed.example/thumb/match.jpg?sig=abc",
                  thumbnail_expires_at: "2030-01-02T03:06:05Z",
                },
              },
            ],
          },
        };
      }
      versionCalls++;
      assert.equal(path, "/v0/records/lookup");
      return {
        status: 200,
        data: {
          items: [{
            version: {
              version_id: "ver_match",
              manifest: { parts: [
                { key: "image", role: "image", content: { kind: "blob", blob_id: "blob_match", media_type: "image/jpeg" } },
                { key: "caption", role: "caption", content: { kind: "text", text: "Full caption from the immutable version." } },
              ] },
            },
          }],
        },
      };
    },
  });

  const { data } = await images.search({ query_blob_id: "blob_seed" });
  assert.equal(versionCalls, 0);
  assert.equal(data.mode, "image_to_image");
  assert.equal(data.items.length, 1);
  assert.equal(data.items[0].media.blob_id, "blob_match");
  assert.equal(
    data.items[0].media.thumbnail_url,
    "https://signed.example/thumb/match.jpg?sig=abc",
  );
  assert.equal(data.items[0].media.thumbnail_expires_at, "2030-01-02T03:06:05Z");
  assert.equal(data.items[0].score, 0.94);
  assert.equal(data.items[0].corpus_id, "wires");
  assert.equal(data.items[0].source, "Photo Pool");
  assert.equal(data.items[0].created_at, "2030-01-02T00:00:00Z");
  assert.equal(data.items[0].caption, "Mooring lines in morning mist");
  assert.equal(data.timing.phases.encode, 35);

  // A hit without a caption is shown from the hit itself; its Version is
  // read once in the background, and the next search shows the canonical
  // caption from that cached Version without another read.
  hasCaption = false;
  const partial = await images.search({ query_blob_id: "blob_seed" });
  assert.equal(partial.data.items[0].caption, "");
  assert.equal(partial.data.items[0].headline, "Similar harbor view");
  assert.equal(partial.data.items[0].media.blob_id, "blob_match");
  await new Promise((done) => setTimeout(done, 10));
  assert.equal(versionCalls, 1);
  const warmed = await images.search({ query_blob_id: "blob_seed" });
  assert.equal(versionCalls, 1);
  assert.equal(warmed.data.items[0].caption, "Full caption from the immutable version.");
});

test("POST /demo/images/search keeps source.corpus_id photo hits on the compact no-lookup path and falls back to top-level corpus_id", async () => {
  const calls = [];
  const images = createImages({
    readable: async () => ["photos"],
    thumbnailOrigins: ["https://signed.example"],
    upstream: async (path, method = "GET") => {
      calls.push(`${method} ${path}`);
      if (path === "/v0/search" && method === "POST") {
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: "rec_inline_source",
                version_id: "ver_inline_source",
                source: { corpus_id: "photos", namespace: "Photo Pool" },
                headline: "Harbor at dawn",
                common_metadata: {
                  source: "Example Wire",
                  credit: "Example Photographer",
                  published_at: "2030-01-02T00:00:00Z",
                  caption: "Boats on calm water",
                },
                rank: 1,
                score: 0.93,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_inline_source",
                  width: 1200,
                  height: 800,
                  thumbnail_url: "https://signed.example/thumb/inline.jpg?sig=1",
                },
              },
              {
                record_id: "rec_top_level",
                version_id: "ver_top_level",
                corpus_id: "photos",
                source: { corpus_id: "  " },
                title: "Mountain ridge",
                common_metadata: {
                  published_at: "2030-01-03T00:00:00Z",
                  caption: "Snowy peaks",
                },
                rank: 2,
                score: 0.9,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_top_level",
                },
              },
            ],
          },
        };
      }
      throw new Error(`unexpected upstream call ${method} ${path}`);
    },
  });

  const { data } = await images.search({ query: "harbor", limit: 10 });
  assert.deepEqual(calls, ["POST /v0/search"]);
  assert.deepEqual(data.items, [
    {
      record_id: "rec_inline_source",
      version_id: "ver_inline_source",
      corpus_id: "photos",
      headline: "Harbor at dawn",
      caption: "Boats on calm water",
      source: "Example Wire",
      created_at: "2030-01-02T00:00:00Z",
      media: {
        part_key: "image",
        media_type: "image/jpeg",
        blob_id: "blob_inline_source",
        width: 1200,
        height: 800,
        thumbnail_url: "https://signed.example/thumb/inline.jpg?sig=1",
      },
      modality: "image",
      rank: 1,
      score: 0.93,
    },
    {
      record_id: "rec_top_level",
      version_id: "ver_top_level",
      corpus_id: "photos",
      headline: "Mountain ridge",
      caption: "Snowy peaks",
      source: "",
      created_at: "2030-01-03T00:00:00Z",
      media: {
        part_key: "image",
        media_type: "image/jpeg",
        blob_id: "blob_top_level",
        thumbnail_url:
          "/demo/explore/records/rec_top_level/versions/ver_top_level/parts/image/content?variant=thumbnail",
      },
      modality: "image",
      rank: 2,
      score: 0.9,
    },
  ]);
});

test("GET /demo/images/feed legacy fallback pages past text-heavy pages and merges excluded corpora newest-first", async () => {
  // 1. Text-heavy legacy corpus: page 1 has only text records + cursor, page 2 has images.
  const pageCalls = [];
  const legacyImages = createImages({
    readable: async () => ["legacy"],
    upstream: async (path) => {
      const refused = refusesNativeList(path);
      if (refused) return refused;
      if (path.startsWith("/v0/records?") && path.includes("metadata=")) {
        return { status: 422, data: { code: "metadata_filter_unavailable" } };
      }
      if (path.startsWith("/v0/records?")) {
        const url = new URL(path, "http://local");
        const cursor = url.searchParams.get("page_cursor") || "";
        pageCalls.push(cursor);
        if (!cursor) {
          return {
            status: 200,
            data: {
              items: [photoRecord("rec_t1", "legacy"), photoRecord("rec_t2", "legacy")],
              next_page_cursor: "p2",
            },
          };
        }
        return {
          status: 200,
          data: {
            items: [photoRecord("rec_i1", "legacy"), photoRecord("rec_i2", "legacy")],
          },
        };
      }
      if (path.includes("rec_t")) return { status: 200, data: textVersion(path.split("/")[3]) };
      if (path.includes("rec_i1"))
        return { status: 200, data: photoVersion("rec_i1", { headline: "Legacy photo 1", capturedAt: "2026-05-02T10:00:00Z" }) };
      if (path.includes("rec_i2"))
        return { status: 200, data: photoVersion("rec_i2", { headline: "Legacy photo 2", capturedAt: "2026-05-01T10:00:00Z" }) };
      return { status: 404, data: {} };
    },
  });
  const paged = await legacyImages.feed(new URLSearchParams({ limit: "2" }));
  assert.deepEqual(pageCalls, ["", "p2"]);
  assert.deepEqual(paged.items.map((i) => i.record_id), ["rec_i1", "rec_i2"]);
  assert.equal(paged.total, 2);

  // 2. Excluded corpus with a newer image merges and sorts newest-first before applying limit.
  const mixed = createImages({
    readable: async () => ["modern", "legacy"],
    upstream: async (path) => {
      const refused = refusesNativeList(path);
      if (refused) return refused;
      if (path.startsWith("/v0/records?") && path.includes("metadata=")) {
        return {
          status: 200,
          data: {
            items: [photoRecord("rec_old1", "modern"), photoRecord("rec_old2", "modern")],
            excluded_corpora: [{ corpus_id: "legacy", fields: ["metadata.source_type"] }],
          },
        };
      }
      if (path.startsWith("/v0/records?")) {
        return {
          status: 200,
          data: { items: [photoRecord("rec_newest", "legacy")] },
        };
      }
      if (path.includes("rec_old1"))
        return { status: 200, data: photoVersion("rec_old1", { headline: "Old 1", capturedAt: "2026-05-01T08:00:00Z" }) };
      if (path.includes("rec_old2"))
        return { status: 200, data: photoVersion("rec_old2", { headline: "Old 2", capturedAt: "2026-05-01T07:00:00Z" }) };
      if (path.includes("rec_newest"))
        return { status: 200, data: photoVersion("rec_newest", { headline: "Newest from excluded", capturedAt: "2026-05-05T12:00:00Z" }) };
      return { status: 404, data: {} };
    },
  });
  const merged = await mixed.feed(new URLSearchParams({ limit: "2" }));
  assert.deepEqual(merged.items.map((i) => i.record_id), ["rec_newest", "rec_old1"]);
  assert.equal(merged.total, 3);
});

test("POST /demo/images/search Image->Image keeps source_type predicate first, over-fetches when unfiltered, and fails fast when query_blob_id is rejected", async () => {
  // 1. Modality unavailable -> tries source_type predicate -> metadata unavailable -> over-fetches unfiltered.
  const sent = [];
  const images = createImages({
    readable: async () => ["demo"],
    upstream: async (path, _method, body) => {
      if (path === "/v0/search") {
        sent.push(body);
        if (body.filter?.modalities) {
          return { status: 409, data: { code: "modality_filter_unavailable" } };
        }
        if (body.filter?.metadata) {
          return { status: 422, data: { code: "metadata_filter_unavailable" } };
        }
        return {
          status: 200,
          data: {
            items: [
              { record_id: "rec_text1", version_id: "ver_rec_text1", rank: 1 },
              { record_id: "rec_img1", version_id: "ver_rec_img1", rank: 2, score: 0.91 },
              { record_id: "rec_img2", version_id: "ver_rec_img2", rank: 3, score: 0.85 },
            ],
          },
        };
      }
      if (path === "/v0/records/rec_text1") return { status: 200, data: photoRecord("rec_text1", "demo") };
      if (path === "/v0/records/rec_text1/versions/ver_rec_text1") return { status: 200, data: textVersion("rec_text1") };
      if (path === "/v0/records/rec_img1") return { status: 200, data: photoRecord("rec_img1", "demo") };
      if (path === "/v0/records/rec_img1/versions/ver_rec_img1") return { status: 200, data: photoVersion("rec_img1", { headline: "Match 1" }) };
      if (path === "/v0/records/rec_img2") return { status: 200, data: photoRecord("rec_img2", "demo") };
      if (path === "/v0/records/rec_img2/versions/ver_rec_img2") return { status: 200, data: photoVersion("rec_img2", { headline: "Match 2" }) };
      return { status: 404, data: {} };
    },
  });

  const { data } = await images.search({ query_blob_id: "blob_seed", limit: 2 });
  assert.equal(sent.length, 3);
  assert.deepEqual(sent[0].filter, { modalities: ["image"] });
  assert.deepEqual(sent[1].filter, {
    metadata: [{ field: "metadata.source_type", any_of: ["image", "photo"] }],
  });
  assert.equal(sent[2].filter, undefined);
  assert.ok(sent[2].limit >= 60, "unfiltered fallback over-fetches to survive non-image filtering");
  assert.equal(data.fallback, "unfiltered_image_query");
  assert.deepEqual(data.items.map((i) => i.record_id), ["rec_img1", "rec_img2"]);

  // 2. Pre-Slice-3 core rejecting query_blob_id itself fails fast with 422 (no wasted retries).
  let calls = 0;
  const legacyCore = createImages({
    readable: async () => ["demo"],
    upstream: async (path) => {
      if (path === "/v0/search") {
        calls++;
        return {
          status: 400,
          data: { code: "invalid_request", field: "/query_blob_id", message: "unknown field query_blob_id" },
        };
      }
      return { status: 404, data: {} };
    },
  });
  await assert.rejects(
    legacyCore.search({ query_blob_id: "blob_seed" }),
    (err) => err.status === 422 && /espace vectoriel image/i.test(err.message),
  );
  assert.equal(calls, 1);

  // 3. Inactive image vectors returns 503 after fallback.
  const inactive = createImages({
    readable: async () => ["demo"],
    upstream: async (path, _method, body) => {
      if (path === "/v0/search") {
        if (body.filter?.modalities) return { status: 400, data: { code: "modality_filter_unavailable" } };
        return { status: 503, data: { code: "model_unavailable" } };
      }
      return { status: 404, data: {} };
    },
  });
  await assert.rejects(
    inactive.search({ query_blob_id: "blob_seed" }),
    (err) => err.status === 503 && /espace vectoriel image/i.test(err.message),
  );
});

test("server.mjs enforces auth, same-origin CSRF, corpus fence, and Server-Timing on /demo/images/*", async (t) => {
  const core = http.createServer(async (req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    if (req.method === "POST" && url.pathname === "/v0/corpora") {
      res.writeHead(201, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({ corpus_id: "demo", name: "Espace démo" }));
    }
    if (req.method === "GET" && url.pathname === "/v0/corpora/demo") {
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({ corpus_id: "demo", name: "Espace démo" }));
    }
    if (req.method === "GET" && url.pathname === "/v0/records") {
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({ items: [photoRecord("rec_p1", "demo")] }));
    }
    if (req.method === "GET" && url.pathname === "/v0/records/rec_p1/versions/ver_rec_p1") {
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end(JSON.stringify(photoVersion("rec_p1", { headline: "City tram", caption: "Evening lights" })));
    }
    if (req.method === "POST" && url.pathname === "/v0/search") {
      res.writeHead(200, {
        "Content-Type": "application/json",
        "Server-Timing": "encode;dur=18.2, index;dur=9.1",
      });
      return res.end(
        JSON.stringify({
          items: [
            {
              record_id: "rec_p1",
              version_id: "ver_rec_p1",
              corpus_id: "demo",
              headline: "City tram",
              caption: "Evening lights",
              rank: 1,
              score: 0.92,
              modality: "image",
              media: { part_key: "image", media_type: "image/jpeg", blob_id: "blob_rec_p1", width: 1600, height: 1200 },
            },
          ],
        }),
      );
    }
    res.writeHead(404, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ message: "not found" }));
  });
  core.listen(0, "127.0.0.1");
  await once(core, "listening");
  t.after(() => {
    core.closeAllConnections();
    core.close();
  });

  const child = spawn(process.execPath, ["server.mjs"], {
    env: {
      ...process.env,
      PORT: "0",
      QUIVR_DEMO_WARM_FACETS: "false",
      HOST: "127.0.0.1",
      QUIVR_API_URL: `http://127.0.0.1:${core.address().port}`,
      QUIVR_API_KEY: "test-key",
      DEMO_PASSWORD: "secret-password",
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  t.after(() => child.kill());

  let base = "";
  await new Promise((resolve, reject) => {
    let out = "";
    let errOut = "";
    const cleanup = () => {
      clearTimeout(timer);
      child.stdout.off("data", onStdout);
      child.stderr.off("data", onStderr);
      child.off("error", onError);
      child.off("exit", onExit);
    };
    const onStdout = (chunk) => {
      out += chunk.toString();
      const match = out.match(/listening on 127\.0\.0\.1:(\d+)/);
      if (match) {
        base = `http://127.0.0.1:${match[1]}`;
        cleanup();
        resolve();
      }
    };
    const onStderr = (chunk) => {
      errOut += chunk.toString();
    };
    const onError = (error) => {
      cleanup();
      reject(error);
    };
    const onExit = (code, signal) => {
      cleanup();
      reject(new Error(`server exited (code=${code}, signal=${signal}): ${errOut.trim()}`));
    };
    const timer = setTimeout(() => {
      cleanup();
      child.kill();
      reject(new Error(`server did not become ready within 10s: ${errOut.trim()}`));
    }, 10000);
    child.stdout.on("data", onStdout);
    child.stderr.on("data", onStderr);
    child.once("error", onError);
    child.once("exit", onExit);
  });

  // 1. Unauthenticated requests are rejected with 401.
  const unauthFeed = await fetch(`${base}/demo/images/feed`);
  assert.equal(unauthFeed.status, 401);

  // 2. Log in to obtain session cookie.
  const loginRes = await fetch(`${base}/demo/login`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ password: "secret-password" }),
  });
  assert.equal(loginRes.status, 200);
  const cookie = loginRes.headers.get("set-cookie").split(";")[0];

  // 3. Cross-origin POST is rejected with 403 (CSRF).
  const csrfRes = await fetch(`${base}/demo/images/search`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Cookie: cookie,
      Origin: "https://evil.example",
    },
    body: JSON.stringify({ query: "tram" }),
  });
  assert.equal(csrfRes.status, 403);

  // 4. Unauthorized corpus is rejected with 403.
  const badCorpus = await fetch(`${base}/demo/images/feed?corpora=forbidden`, {
    headers: { Cookie: cookie },
  });
  assert.equal(badCorpus.status, 403);

  // 5. Authenticated GET /demo/images/feed succeeds.
  const feedRes = await fetch(`${base}/demo/images/feed`, {
    headers: { Cookie: cookie },
  });
  assert.equal(feedRes.status, 200);
  const feedData = await feedRes.json();
  assert.equal(feedData.items.length, 1);
  assert.equal(feedData.items[0].headline, "City tram");

  // 6. Authenticated same-origin POST /demo/images/search returns hits and forwards Server-Timing.
  const searchRes = await fetch(`${base}/demo/images/search`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Cookie: cookie,
      Origin: base,
    },
    body: JSON.stringify({ query: "tram" }),
  });
  assert.equal(searchRes.status, 200);
  assert.match(searchRes.headers.get("server-timing") || "", /encode;dur=18\.2/);
  const searchData = await searchRes.json();
  assert.equal(searchData.mode, "text_to_image");
  assert.equal(searchData.items.length, 1);
  assert.equal(searchData.items[0].score, 0.92);
});

test("GET /demo/images/feed isolates filter_too_broad corpora and scopes total count to matched corpora", async () => {
  const facetCorpora = [];
  const images = createImages({
    readable: async () => ["archive", "photos"],
    upstream: async (path, method, body) => {
      if (path.startsWith("/v0/records?") && path.includes("metadata=")) {
        const url = new URL(path, "http://local");
        const cids = url.searchParams.get("corpus_ids");
        if (cids === "archive,photos" || cids === "archive") {
          return { status: 422, data: { code: "filter_too_broad" } };
        }
        if (cids === "photos") {
          return {
            status: 200,
            data: {
              items: [photoRecord("rec_p1", "photos")],
              next_page_cursor: "next_p",
            },
          };
        }
      }
      if (path === "/v0/records/rec_p1/versions/ver_rec_p1") {
        return {
          status: 200,
          data: photoVersion("rec_p1", { headline: "Press photo 1" }),
        };
      }
      if (path === "/v0/facets" && method === "POST") {
        facetCorpora.push(body.corpus_ids);
        return {
          status: 200,
          data: { items: [{ buckets: [{ value: "image", count: 344 }] }] },
        };
      }
      return { status: 404, data: {} };
    },
  });

  const feed = await images.feed(new URLSearchParams({ limit: "20" }));
  assert.equal(feed.items.length, 1);
  assert.equal(feed.items[0].record_id, "rec_p1");
  assert.equal(feed.total, 344);
  assert.deepEqual(facetCorpora, [["photos"]]);
});

test("POST /demo/images/search fans out across mixed text-only and multimodal corpora for Text->Image and Image->Image", async () => {
  const calls = [];
  const images = createImages({
    readable: async () => ["legacy", "photos"],
    upstream: async (path, method, body) => {
      if (path === "/v0/search" && method === "POST") {
        calls.push({
          corpus_ids: body.corpus_ids,
          query: body.query,
          query_blob_id: body.query_blob_id,
          mode: body.mode,
        });
        if (body.corpus_ids.includes("legacy") && body.query !== "coast") {
          if (body.mode === "lexical") {
            return { status: 200, data: { items: [] } };
          }
          return {
            status: 422,
            data: {
              code: body.query_blob_id
                ? "unsupported_search"
                : "modality_filter_unavailable",
            },
          };
        }
        return {
          status: 200,
          serverTiming: "encode;dur=14.0, index;dur=8.0",
          data: {
            items: [
              {
                record_id: "rec_match",
                version_id: "ver_match",
                corpus_id: "photos",
                headline: "Visual match",
                rank: 1,
                score: 0.91,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_match",
                  width: 1200,
                  height: 800,
                },
              },
            ],
          },
        };
      }
      return { status: 404, data: {} };
    },
  });

  // 1. First Text->Image search across "Tous" fans out, returns Photos hits, excludes legacy.
  const textRes = await images.search({ query: "harbor", limit: 10 });
  assert.equal(textRes.data.mode, "text_to_image");
  assert.equal(textRes.data.items.length, 1);
  assert.equal(textRes.data.items[0].record_id, "rec_match");
  assert.deepEqual(textRes.data.excluded_corpora, [
    { corpus_id: "legacy", fields: ["modality"] },
  ]);

  // 2. Subsequent Image->Image search across "Tous" hits only ["photos"] directly (1 upstream call).
  const beforeImgCalls = calls.length;
  const imgRes = await images.search({ query_blob_id: "blob_seed", limit: 10 });
  assert.equal(calls.length, beforeImgCalls + 1);
  assert.deepEqual(calls.at(-1).corpus_ids, ["photos"]);
  assert.equal(imgRes.data.mode, "image_to_image");
  assert.equal(imgRes.data.items.length, 1);
  assert.deepEqual(imgRes.data.excluded_corpora, [
    { corpus_id: "legacy", fields: ["modality"] },
  ]);

  // 3. Explicit single-corpus Text->Image on "legacy" falls back to lexical cleanly (0 hits, no 422).
  const singleLegacy = await images.search({
    query: "harbor",
    corpora: ["legacy"],
    limit: 10,
  });
  assert.equal(singleLegacy.data.items.length, 0);
  assert.equal(calls.at(-1).mode, "lexical");

  // An unsupported image encoder must not hide a corpus from text searches.
  images.dropCorpora(["legacy"]);
  const byBlob = await images.search({ query_blob_id: "blob_seed" });
  assert.deepEqual(byBlob.data.excluded_corpora, [{ corpus_id: "legacy", fields: ["modality"] }]);
  const byText = await images.search({ query: "coast" });
  assert.deepEqual(calls.at(-1).corpus_ids, ["legacy", "photos"]);
  assert.equal(byText.data.excluded_corpora, undefined);

  // 4. Transport failure on one corpus during fan-out does not abort hits from healthy corpora,
  //    and multi-candidate fast-path preserves true corpus ownership for hits missing corpus_id.
  const multi = createImages({
    readable: async () => ["legacy", "photos_a", "photos_b"],
    upstream: async (path, method, body) => {
      if (path === "/v0/search" && method === "POST") {
        if (body.corpus_ids.includes("legacy")) {
          if (body.corpus_ids.length === 1) throw new Error("timeout");
          return { status: 422, data: { code: "modality_filter_unavailable" } };
        }
        if (body.corpus_ids.length === 2) {
          // Fast path across ["photos_a", "photos_b"] returning hit without corpus_id.
          return {
            status: 200,
            data: { items: [{ record_id: "rec_b", version_id: "ver_rec_b", rank: 1, score: 0.88 }] },
          };
        }
        const cid = body.corpus_ids[0];
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: `rec_${cid}`,
                version_id: `ver_${cid}`,
                corpus_id: cid,
                headline: `Photo from ${cid}`,
                rank: 1,
                score: cid === "photos_b" ? 0.9 : 0.8,
                media: { part_key: "image", media_type: "image/jpeg", blob_id: `blob_${cid}` },
              },
            ],
          },
        };
      }
      if (path === "/v0/records/rec_b") return { status: 200, data: photoRecord("rec_b", "photos_b") };
      if (path === "/v0/records/rec_b/versions/ver_rec_b")
        return { status: 200, data: photoVersion("rec_b", { headline: "From B" }) };
      return { status: 404, data: {} };
    },
  });
  const partial = await multi.search({ query: "sunset", limit: 5 });
  assert.deepEqual(
    partial.data.items.map((i) => i.corpus_id),
    ["photos_b", "photos_a"],
  );
  // Seed negative cache on "legacy" via a clean rejection, then verify multi-candidate fast-path
  // hydrates the true corpus_id ("photos_b") instead of stamping candidates[0] ("photos_a").
  const multiCached = createImages({
    readable: async () => ["legacy", "photos_a", "photos_b"],
    upstream: async (path, method, body) => {
      if (path === "/v0/search" && method === "POST") {
        if (body.corpus_ids.includes("legacy")) {
          return { status: 422, data: { code: "modality_filter_unavailable" } };
        }
        return {
          status: 200,
          data: { items: [{ record_id: "rec_b", version_id: "ver_rec_b", rank: 1, score: 0.88 }] },
        };
      }
      if (path === "/v0/records/rec_b") return { status: 200, data: photoRecord("rec_b", "photos_b") };
      if (path === "/v0/records/rec_b/versions/ver_rec_b")
        return { status: 200, data: photoVersion("rec_b", { headline: "From B" }) };
      return { status: 404, data: {} };
    },
  });
  await multiCached.search({ query: "sunset", limit: 5 });
  const fastRes = await multiCached.search({ query: "sunrise", limit: 5 });
  assert.equal(fastRes.data.items[0].corpus_id, "photos_b");

  // filter_too_broad on one corpus in a mixed search is isolated cleanly too.
  const broadSearches = [];
  const broad = createImages({
    readable: async () => ["archive", "photos"],
    upstream: async (path, method, body) => {
      if (path === "/v0/search" && method === "POST") {
        broadSearches.push(body.corpus_ids);
        const tooBroad = body.query === "pier" ? !!body.filter?.metadata : !body.filter?.metadata;
        if (body.corpus_ids.includes("archive") && tooBroad) {
          return { status: 422, data: { code: "filter_too_broad" } };
        }
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: "rec_p",
                version_id: "ver_p",
                corpus_id: "photos",
                headline: "Harbor pier",
                rank: 1,
                score: 0.9,
                media: { part_key: "image", media_type: "image/jpeg", blob_id: "blob_p" },
              },
            ],
          },
        };
      }
      return { status: 404, data: {} };
    },
  });
  const broadRes = await broad.search({ query: "pier", limit: 5 }, undefined, {
    metadata: [{ field: "metadata.language", any_of: ["fr"] }],
  });
  assert.equal(broadRes.data.items.length, 1);
  assert.equal(broadRes.data.items[0].record_id, "rec_p");
  assert.deepEqual(broadRes.data.excluded_corpora, [
    { corpus_id: "archive", fields: ["modality"] },
  ]);
  // A refusal of this metadata filter must not suppress the next unfiltered query.
  const unfiltered = await broad.search({ query: "pier" });
  assert.deepEqual(broadSearches.at(-1), ["archive", "photos"]);
  assert.equal(unfiltered.data.excluded_corpora, undefined);
  // Likewise a query too broad without filters may succeed once narrowed.
  await broad.search({ query: "coast" });
  const narrowed = await broad.search({ query: "coast" }, undefined, {
    metadata: [{ field: "metadata.language", any_of: ["fr"] }],
  });
  assert.deepEqual(broadSearches.at(-1), ["archive", "photos"]);
  assert.equal(narrowed.data.excluded_corpora, undefined);
});

test("GET /demo/images/feed recovers images via bounded page-1 scan when cold image corpus returns filter_too_broad and fails closed on empty partial 503", async () => {
  // 1. Cold image corpus hits 422 filter_too_broad during per-corpus fan-out: bounded page-1 scan
  //    recovers its images and stops after page 1 even when a continuation cursor is returned.
  let unfilteredPhotosPages = 0;
  const cold = createImages({
    readable: async () => ["text_only", "photos"],
    upstream: async (path) => {
      const refused = refusesNativeList(path);
      if (refused) return refused;
      if (path.startsWith("/v0/records?")) {
        const url = new URL(path, "http://local");
        const cids = url.searchParams.get("corpus_ids");
        const hasFilter = url.searchParams.has("metadata");
        if (hasFilter) {
          if (cids === "text_only") return { status: 200, data: { items: [] } };
          return { status: 422, data: { code: "filter_too_broad" } };
        }
        if (cids === "photos") {
          unfilteredPhotosPages++;
          return {
            status: 200,
            data: {
              items: [photoRecord("rec_cold", "photos")],
              next_page_cursor: "cursor_page_2",
            },
          };
        }
        return { status: 200, data: { items: [] } };
      }
      if (path === "/v0/records/rec_cold/versions/ver_rec_cold") {
        return { status: 200, data: photoVersion("rec_cold", { headline: "Cold start photo" }) };
      }
      return { status: 404, data: {} };
    },
  });
  const coldFeed = await cold.feed(new URLSearchParams({ limit: "10" }));
  assert.equal(coldFeed.items.length, 1);
  assert.equal(coldFeed.items[0].record_id, "rec_cold");
  assert.equal(unfilteredPhotosPages, 1);

  // 2. Cold broad corpus whose bounded page-1 fallback scan fails with 503 fails closed with 503.
  const broadFailed = createImages({
    readable: async () => ["text_only", "photos"],
    upstream: async (path) => {
      const refused = refusesNativeList(path);
      if (refused) return refused;
      if (path.startsWith("/v0/records?")) {
        const url = new URL(path, "http://local");
        const cids = url.searchParams.get("corpus_ids");
        const hasFilter = url.searchParams.has("metadata");
        if (hasFilter) {
          if (cids === "text_only") return { status: 200, data: { items: [] } };
          return { status: 422, data: { code: "filter_too_broad" } };
        }
        return { status: 503, data: { code: "unavailable" } };
      }
      return { status: 404, data: {} };
    },
  });
  await assert.rejects(
    broadFailed.feed(new URLSearchParams({ limit: "10" })),
    (err) => err.status === 503,
  );

  // 3. One corpus returns 200 empty while the other fails with 503: must throw 503 instead of falsely reporting 0 images.
  const transient = createImages({
    readable: async () => ["text_only", "photos"],
    upstream: async (path) => {
      const refused = refusesNativeList(path);
      if (refused) return refused;
      if (path.startsWith("/v0/records?")) {
        const url = new URL(path, "http://local");
        const cids = url.searchParams.get("corpus_ids");
        if (cids === "text_only") return { status: 200, data: { items: [] } };
        return { status: 503, data: { code: "unavailable" } };
      }
      return { status: 404, data: {} };
    },
  });
  await assert.rejects(
    transient.feed(new URLSearchParams({ limit: "10" })),
    (err) => err.status === 503,
  );
});

test("images.mjs batches cold search and feed hydration via POST /v0/records/lookup with clean fallback", async () => {
  function makeEngine({ lookup = "supported", hidden = new Set(), forbidden = new Set() } = {}) {
    const calls = [];
    const lookups = [];
    const ids = Array.from({ length: 100 }, (_, i) => `rec_${String(i).padStart(2, "0")}`);
    const recordOf = new Map(ids.map((id) => [id, photoRecord(id, "photos")]));
    const versionOf = new Map(
      ids.map((id, i) => [
        `ver_${id}`,
        photoVersion(id, {
          headline: `Photo ${id}`,
          caption: `Caption ${id}`,
          capturedAt: `2026-10-${String(1 + (i % 28)).padStart(2, "0")}T08:00:00Z`,
        }),
      ]),
    );
    const images = createImages({
      readable: async () => ["photos"],
      upstream: async (path, method = "GET", body) => {
        calls.push(`${method} ${path.split("?")[0]}`);
        if (path === "/v0/search" && method === "POST") {
          const from = body.query === "second" ? 50 : 0;
          return {
            status: 200,
            data: {
              items: ids.slice(from, from + 50).map((id, idx) => ({
                record_id: id,
                version_id: `ver_${id}`,
                rank: idx + 1,
                score: Number((1 - idx / 100).toFixed(2)),
                modality: "image",
                ...(forbidden.has(id)
                  ? {
                      media: {
                        part_key: "image",
                        media_type: "image/jpeg",
                        blob_id: `blob_${id}`,
                      },
                    }
                  : {}),
              })),
            },
          };
        }
        if (path.startsWith("/v0/records?")) {
          return {
            status: 200,
            data: { items: ids.slice(0, 25).map((id) => recordOf.get(id)) },
          };
        }
        if (path === "/v0/records/lookup" && method === "POST") {
          lookups.push(body);
          if (lookup === "405") {
            return {
              status: 405,
              data: { code: "method_not_allowed", message: "unsupported", retryable: false },
            };
          }
          if (lookup === "503") {
            return {
              status: 503,
              data: { code: "content_unavailable", message: "busy", retryable: true },
            };
          }
          return {
            status: 200,
            data: {
              items: body.items.map((entry, index) => {
                if (forbidden.has(entry.record_id)) {
                  return {
                    index,
                    error: { code: "forbidden", message: "forbidden", retryable: false },
                  };
                }
                if (hidden.has(entry.record_id)) {
                  return {
                    index,
                    error: { code: "not_found", message: "not found", retryable: false },
                  };
                }
                return {
                  index,
                  record: recordOf.get(entry.record_id),
                  ...(entry.version_id ? { version: versionOf.get(entry.version_id) } : {}),
                };
              }),
            },
          };
        }
        const [, , , id, , vid] = path.split("/");
        if (forbidden.has(id)) return { status: 403, data: { code: "forbidden" } };
        if (hidden.has(id)) return { status: 404, data: { code: "not_found" } };
        if (vid) return { status: 200, data: versionOf.get(vid) };
        return { status: 200, data: recordOf.get(id) };
      },
    });
    return { images, calls, lookups };
  }

  // 1. Cold 50-hit search uses 1 batched lookup instead of 100 individual GETs and matches single-read output.
  const batched = makeEngine();
  const { data: batchedSearch } = await batched.images.search({ query: "first", limit: 50 });
  assert.deepEqual(batched.calls, ["POST /v0/search", "POST /v0/records/lookup"]);
  assert.equal(batched.lookups[0].items.length, 50);
  assert.equal(batchedSearch.items.length, 50);

  const single = makeEngine({ lookup: "405" });
  const { data: singleSearch } = await single.images.search({ query: "first", limit: 50 });
  assert.equal(single.calls.length, 102, "search + refused lookup + 50 record GETs + 50 version GETs");
  assert.deepEqual(batchedSearch.items, singleSearch.items);

  // Warm legacy hits recheck live Record access without reading their Versions.
  await batched.images.search({ query: "first", limit: 50 });
  assert.deepEqual(batched.calls.slice(2), ["POST /v0/search", "POST /v0/records/lookup"]);
  assert.equal(batched.lookups[1].items.length, 50);
  assert.ok(batched.lookups[1].items.every((item) => !item.version_id));

  // 2. Cold feed batches 25 version reads into 1 POST /v0/records/lookup call.
  const feedEngine = makeEngine();
  const feed = await feedEngine.images.feed(new URLSearchParams({ limit: "25" }));
  assert.deepEqual(feedEngine.calls, ["GET /v0/records", "POST /v0/records/lookup"]);
  assert.equal(feed.items.length, 25);

  // Older engines still recheck the Record, and reuse its Version after
  // the independently fetched source and Version have been joined.
  const beforeRepeat = single.calls.length;
  await single.images.search({ query: "first", limit: 50 });
  const repeat = single.calls.slice(beforeRepeat);
  assert.equal(repeat.length, 51, "search and 50 Record checks");
  assert.ok(!repeat.some((call) => call.includes("/versions/")));
  assert.equal(single.lookups.length, 1, "405 fallback must suppress lookup for retry window");

  const transient = makeEngine({ lookup: "503" });
  const { data: transientFirst } = await transient.images.search({ query: "first", limit: 50 });
  assert.equal(transientFirst.items.length, 50);
  await transient.images.search({ query: "second", limit: 50 });
  assert.equal(transient.lookups.length, 2, "transient 503 must retry lookup on next request");

  // 4. not_found and forbidden entries do not trigger individual GETs, and forbidden omits even hit.media.
  const fenced = makeEngine({ hidden: new Set(["rec_02"]), forbidden: new Set(["rec_05"]) });
  const { data: fencedSearch } = await fenced.images.search({ query: "first", limit: 50 });
  assert.deepEqual(fenced.calls, ["POST /v0/search", "POST /v0/records/lookup"]);
  assert.equal(fencedSearch.items.length, 48);
  assert.ok(!fencedSearch.items.some((item) => item.record_id === "rec_02" || item.record_id === "rec_05"));
});


test("a withdrawal excludes late image search hits and gallery rows before hydration", async () => {
  const started = Promise.withResolvers();
  const release = Promise.withResolvers();
  const records = createRecordReads();
  let calls = 0;
  const images = createImages({
    readable: async () => ["photos"],
    records,
    upstream: async (path) => {
      if (++calls === 2) started.resolve();
      await release.promise;
      if (path === "/v0/search") return { status: 200, data: { items: [{
        record_id: "photo", version_id: "ver_photo", rank: 1, title: "Harbour", caption: "At dawn",
        source: { corpus_id: "photos" }, media: { part_key: "image", media_type: "image/jpeg" },
      }] } };
      return { status: 200, data: { items: [photoRecord("photo", "photos")] } };
    },
  });
  const feed = images.feed(new URLSearchParams());
  const search = images.search({ query: "harbour" });
  await started.promise;
  records.dropRecord("photo");
  release.resolve();
  assert.deepEqual((await search).data.items, []);
  assert.deepEqual((await feed).items, []);
  assert.equal(calls, 2);
  assert.equal(records.sources.has("photo"), false);
});

test("a corpus drop cancels only image pages that include the dropped corpus", async () => {
  const archive = Promise.withResolvers();
  const retained = Promise.withResolvers();
  const started = Promise.withResolvers();
  const records = createRecordReads();
  let upstreamCalls = 0;
  const images = createImages({
    readable: async () => ["archive", "retained"],
    records,
    upstream: async (path) => {
      if (++upstreamCalls === 2) started.resolve();
      const ids = new URL(path, "http://fixture").searchParams.get("corpus_ids");
      assert.ok(ids === "archive" || ids === "retained");
      return ids === "archive" ? archive.promise : retained.promise;
    },
  });

  const droppedPage = images.feed(new URLSearchParams({ corpora: "archive" }));
  const retainedPage = images.feed(new URLSearchParams({ corpora: "retained" }));
  await started.promise;
  records.dropCorpora(new Set(["archive"]));
  images.dropCorpora(["archive"]);
  archive.resolve({ status: 200, data: { items: [photoRecord("photo", "archive")] } });
  retained.resolve({ status: 200, data: { items: [] } });
  await assert.rejects(droppedPage, { status: 409 });
  assert.deepEqual((await retainedPage).corpora, ["retained"]);
  assert.equal(upstreamCalls, 2, "the dropped listing must not trigger record/version hydration");
});

const settle = () => new Promise((done) => setTimeout(done, 10));

async function withClock(run) {
  const realNow = Date.now;
  let offset = 0;
  Date.now = () => realNow() + offset;
  try {
    await run((ms) => {
      offset += ms;
    });
  } finally {
    Date.now = realNow;
  }
}

test("GET /demo/images/feed lists natively by modality, counts beside hydration and serves totals stale-while-revalidate", async () => {
  await withClock(async (advance) => {
    const calls = [];
    let count = 4200;
    const images = createImages({
      readable: async () => ["photos", "wires"],
      records: createRecordReads(),
      upstream: async (path, method = "GET", body) => {
        calls.push(`${method} ${path}`);
        if (path.startsWith("/v0/records?")) {
          const url = new URL(path, "http://local");
          assert.equal(url.searchParams.get("modality"), "image");
          assert.equal(url.searchParams.has("metadata"), false);
          assert.equal(url.searchParams.get("corpus_ids"), "photos,wires");
          return {
            status: 200,
            data: { items: [photoRecord("rec_a", "photos"), photoRecord("rec_b", "photos")], next_page_cursor: "c2" },
          };
        }
        if (path === "/v0/facets") {
          assert.deepEqual(body.corpus_ids, ["photos"]);
          return { status: 200, data: { items: [{ buckets: [{ value: "photo", count }] }] } };
        }
        if (path === "/v0/records/lookup") return { status: 405, data: {} };
        const [, , , id] = path.split("/");
        return { status: 200, data: photoVersion(id, { headline: `Photo ${id}` }) };
      },
    });
    const feed = () => images.feed(new URLSearchParams({ limit: "2" }));

    const first = await feed();
    assert.deepEqual(first.items.map((i) => i.record_id), ["rec_a", "rec_b"]);
    assert.equal(first.total, 4200);
    assert.equal(calls.filter((c) => c.startsWith("GET /v0/records?")).length, 1);
    // The count is asked before hydration reads a single Version.
    const facetsAt = calls.indexOf("POST /v0/facets");
    const firstRead = calls.findIndex((c) => c.startsWith("POST /v0/records/lookup") || c.includes("/versions/"));
    assert.ok(facetsAt >= 0 && facetsAt < firstRead, calls.join("\n"));

    // Fresh: no count at all.
    calls.length = 0;
    assert.equal((await feed()).total, 4200);
    assert.equal(calls.filter((c) => c === "POST /v0/facets").length, 0);

    // Stale: the old total at once, one background count refreshes it.
    advance(2 * 60_000);
    count = 5000;
    calls.length = 0;
    assert.equal((await feed()).total, 4200);
    await settle();
    assert.equal(calls.filter((c) => c === "POST /v0/facets").length, 1);
    calls.length = 0;
    assert.equal((await feed()).total, 5000);
    assert.equal(calls.filter((c) => c === "POST /v0/facets").length, 0);

    // A dropped corpus takes its totals with it.
    images.dropCorpora(["photos"]);
    count = 6100;
    calls.length = 0;
    assert.equal((await feed()).total, 6100);
    assert.equal(calls.filter((c) => c === "POST /v0/facets").length, 1);

    // Past the stale window the total is counted again in line.
    advance(11 * 60_000);
    count = 7000;
    assert.equal((await feed()).total, 7000);
  });
});

test("GET /demo/images/feed falls back to the metadata predicate when the native image listing is refused", async () => {
  await withClock(async (advance) => {
    let refusal = { status: 422, data: { code: "invalid_query" } };
    const listings = [];
    const images = createImages({
      readable: async () => ["photos"],
      records: createRecordReads(),
      upstream: async (path) => {
        if (path.startsWith("/v0/records?")) {
          const url = new URL(path, "http://local");
          const native = url.searchParams.has("modality");
          listings.push(native ? "native" : url.searchParams.has("metadata") ? "metadata" : "plain");
          if (native && refusal) return refusal;
          return { status: 200, data: { items: [photoRecord("rec_a", "photos")] } };
        }
        if (path === "/v0/records/lookup") return { status: 405, data: {} };
        return { status: 200, data: photoVersion("rec_a", { headline: "Harbor" }) };
      },
    });
    const feed = () => images.feed(new URLSearchParams({ limit: "5" }));

    // An engine that does not know the parameter is read through the
    // metadata predicate, and not asked natively again for a while.
    assert.deepEqual((await feed()).items.map((i) => i.record_id), ["rec_a"]);
    assert.deepEqual(listings, ["native", "metadata"]);
    listings.length = 0;
    await feed();
    assert.deepEqual(listings, ["metadata"]);

    // After the retry window the native filter is tried again.
    advance(11 * 60_000);
    refusal = { status: 422, data: { code: "modality_filter_unavailable" } };
    listings.length = 0;
    assert.equal((await feed()).items.length, 1);
    assert.deepEqual(listings, ["native", "metadata"]);
    // A corpus-level refusal says nothing of the engine: native again next time.
    refusal = null;
    listings.length = 0;
    await feed();
    assert.deepEqual(listings, ["native"]);
  });
});

test("POST /demo/images/search keeps a stale modality refusal for ten minutes while one background probe re-checks it", async () => {
  await withClock(async (advance) => {
    const searches = [];
    let legacyRebuilt = false;
    const images = createImages({
      readable: async () => ["photos", "legacy"],
      records: createRecordReads(),
      upstream: async (path, method, body) => {
        assert.equal(path, "/v0/search");
        searches.push({ corpora: body.corpus_ids.join(","), limit: body.limit });
        if (body.corpus_ids.includes("legacy") && !legacyRebuilt)
          return { status: 422, data: { code: "modality_filter_unavailable" } };
        return {
          status: 200,
          data: {
            items: body.corpus_ids.map((corpus, i) => ({
              record_id: `rec_${corpus}`,
              version_id: `ver_rec_${corpus}`,
              source: { corpus_id: corpus, namespace: "pool" },
              title: `Photo ${corpus}`,
              common_metadata: { caption: `Caption ${corpus}` },
              rank: i + 1,
              modality: "image",
              media: { part_key: "image", media_type: "image/jpeg", blob_id: `blob_${corpus}` },
            })),
          },
        };
      },
    });
    const search = () => images.search({ query: "harbor" });

    await search();
    assert.deepEqual(searches.map((s) => s.corpora), ["photos,legacy", "photos", "legacy"]);

    // Past the 30 s TTL: the search still leaves legacy out at once, and one
    // detached probe of legacy alone refreshes the refusal.
    advance(40_000);
    searches.length = 0;
    const stale = await search();
    assert.deepEqual(stale.data.excluded_corpora, [{ corpus_id: "legacy", fields: ["modality"] }]);
    await settle();
    const byCorpus = (a, b) => a.corpora.localeCompare(b.corpora);
    assert.deepEqual(searches.sort(byCorpus), [
      { corpora: "legacy", limit: 1 },
      { corpora: "photos", limit: 48 },
    ]);

    // Once legacy is rebuilt, the next stale probe clears the refusal and
    // the following search covers both corpora in one request.
    advance(40_000);
    legacyRebuilt = true;
    searches.length = 0;
    await search();
    await settle();
    assert.deepEqual(searches.map((s) => s.corpora).sort(), ["legacy", "photos"]);
    searches.length = 0;
    const both = await search();
    assert.deepEqual(searches.map((s) => s.corpora), ["photos,legacy"]);
    assert.deepEqual(both.data.items.map((i) => i.corpus_id).sort(), ["legacy", "photos"]);
  });
});

async function waitUntil(predicate, timeoutMs = 2000) {
  const deadline = Date.now() + timeoutMs;
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error("timed out waiting for condition");
    await new Promise((done) => setTimeout(done, 1));
  }
}

test("a gallery caller's abort does not fail another caller's shared image count", async () => {
  const facetArrived = Promise.withResolvers();
  const releaseFacet = Promise.withResolvers();
  let facetCalls = 0;
  let listingCalls = 0;
  const count = 4200;
  const images = createImages({
    readable: async () => ["photos"],
    records: createRecordReads(),
    upstream: async (path, method = "GET", body, timeout, signal) => {
      if (path.startsWith("/v0/records?")) {
        listingCalls++;
        return {
          status: 200,
          data: {
            items: [photoRecord("rec_a", "photos")],
            next_page_cursor: "c2",
          },
        };
      }
      if (path === "/v0/facets") {
        facetCalls++;
        facetArrived.resolve();
        // A real upstream rejects a call whose signal aborts; honour the
        // signal here so the test would expose a count tied to caller #1.
        return new Promise((resolve, reject) => {
          const onAbort = () => reject(signal.reason ?? new Error("aborted"));
          if (signal?.aborted) return onAbort();
          signal?.addEventListener("abort", onAbort, { once: true });
          releaseFacet.promise.then(
            (value) => {
              signal?.removeEventListener("abort", onAbort);
              resolve(value);
            },
            (error) => {
              signal?.removeEventListener("abort", onAbort);
              reject(error);
            },
          );
        });
      }
      if (path === "/v0/records/lookup") return { status: 405, data: {} };
      return { status: 200, data: photoVersion("rec_a", { headline: "Photo" }) };
    },
  });

  const first = new AbortController();
  const firstFeed = images.feed(new URLSearchParams({ limit: "1" }), first.signal);
  await facetArrived.promise;
  const secondFeed = images.feed(new URLSearchParams({ limit: "1" }));
  // Let the second gallery load join the in-flight count before caller #1
  // hangs up.
  await waitUntil(() => listingCalls >= 2);
  await settle();
  first.abort();
  releaseFacet.resolve({
    status: 200,
    data: { items: [{ buckets: [{ value: "photo", count }] }] },
  });

  await assert.rejects(firstFeed, (err) => err.name === "AbortError");
  assert.equal(facetCalls, 1, "both callers share one count");
  assert.equal((await secondFeed).total, count);
});

test("warmCaptions never holds more than 256 Records", async () => {
  const gate = Promise.withResolvers();
  const requested = new Set();
  const hit = (batch, i) => ({
    record_id: `${batch}_${i}`,
    version_id: `ver_${batch}_${i}`,
    source: { corpus_id: "photos", namespace: "pool" },
    title: `Photo ${batch} ${i}`,
    modality: "image",
    rank: i + 1,
    media: { part_key: "image", media_type: "image/jpeg", blob_id: `blob_${batch}_${i}` },
  });
  const images = createImages({
    readable: async () => ["photos"],
    records: createRecordReads(),
    upstream: async (path, method = "GET", body) => {
      if (path === "/v0/search" && method === "POST") {
        return {
          status: 200,
          data: { items: Array.from({ length: 100 }, (_, i) => hit(body.query, i)) },
        };
      }
      if (path === "/v0/records/lookup" && method === "POST") {
        for (const entry of body.items) requested.add(entry.record_id);
        await gate.promise;
        return {
          status: 200,
          data: {
            items: body.items.map((entry, index) => ({
              index,
              error: { code: "not_found", message: "not found", retryable: false },
            })),
          },
        };
      }
      throw new Error(`unexpected ${method} ${path}`);
    },
  });

  // Three overlapping 100-Record warm batches: only the first 256 Records may
  // be warming at once.
  for (const batch of ["a", "b", "c"]) {
    await images.search({ query: batch, limit: 100 });
    await settle();
  }
  assert.equal(requested.size, 256);
  gate.resolve();
  await settle();
});

test("warmCaptions hydrates leftover Versions with bounded parallelism", async () => {
  const gate = Promise.withResolvers();
  const total = 12;
  let active = 0;
  let peak = 0;
  let completed = 0;
  const images = createImages({
    readable: async () => ["photos"],
    records: createRecordReads(),
    upstream: async (path, method = "GET", body) => {
      if (path === "/v0/search" && method === "POST") {
        return {
          status: 200,
          data: {
            items: Array.from({ length: total }, (_, i) => ({
              record_id: `rec_${i}`,
              version_id: `ver_${i}`,
              source: { corpus_id: "photos", namespace: "pool" },
              title: `Photo ${i}`,
              modality: "image",
              rank: i + 1,
              media: { part_key: "image", media_type: "image/jpeg", blob_id: `blob_${i}` },
            })),
          },
        };
      }
      if (path === "/v0/records/lookup" && method === "POST") {
        return {
          status: 200,
          data: {
            items: body.items.map((entry, index) => ({
              index,
              record: photoRecord(entry.record_id, "photos"),
            })),
          },
        };
      }
      if (path.includes("/versions/")) {
        active++;
        peak = Math.max(peak, active);
        await gate.promise;
        active--;
        completed++;
        const [, , , id] = path.split("/");
        return { status: 200, data: photoVersion(id, { headline: `Photo ${id}` }) };
      }
      throw new Error(`unexpected ${method} ${path}`);
    },
  });

  await images.search({ query: "warm", limit: total });
  await waitUntil(() => active === 6);
  assert.equal(peak, 6, "hydrates up to HYDRATE_CONCURRENCY at once");
  assert.equal(completed, 0, "the first batch waits on the slow reads");
  gate.resolve();
  await waitUntil(() => completed === total);
  assert.equal(completed, total, "every leftover Version is hydrated");
});

test("POST /demo/images/search sends include_media, prefers allowlisted HTTP(S) thumbnail_url, and falls back to proxy URL otherwise", async () => {
  const sent = [];
  const images = createImages({
    readable: async () => ["photos"],
    records: createRecordReads(),
    thumbnailOrigins: ["https://storage.example", "http://127.0.0.1:9000"],
    upstream: async (path, method = "GET", body) => {
      if (path === "/v0/search" && method === "POST") {
        sent.push(body);
        return {
          status: 200,
          data: {
            items: [
              // 1. Compact hit with valid HTTPS presigned URL + expiry.
              {
                record_id: "rec_https",
                version_id: "ver_https",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "HTTPS signed",
                common_metadata: { caption: "Direct HTTPS thumbnail" },
                rank: 1,
                score: 0.98,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_https",
                  thumbnail_url: "  https://storage.example/bucket/thumb.jpg?X-Amz-Signature=deadbeef  ",
                  thumbnail_expires_at: "2030-01-02T03:06:05Z",
                },
              },
              // 2. Compact hit with valid HTTP URL (e.g. local object store).
              {
                record_id: "rec_http",
                version_id: "ver_http",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "HTTP signed",
                common_metadata: { caption: "Direct HTTP thumbnail" },
                rank: 2,
                score: 0.95,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/webp",
                  blob_id: "blob_http",
                  thumbnail_url: "http://127.0.0.1:9000/thumbs/rec_http.webp?sig=1",
                },
              },
              // 3. Compact hit omitting thumbnail_url -> BFF proxy URL with encoded part_key.
              {
                record_id: "rec_absent",
                version_id: "ver_absent",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "No direct thumbnail",
                common_metadata: { caption: "Proxy fallback" },
                rank: 3,
                score: 0.92,
                modality: "image",
                media: {
                  part_key: "image:0",
                  media_type: "image/jpeg",
                  blob_id: "blob_absent",
                },
              },
              // 4. Compact hits with invalid/non-HTTP(S) thumbnail_url -> rejected and proxy fallback used.
              {
                record_id: "rec_js",
                version_id: "ver_js",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "Unsafe scheme",
                common_metadata: { caption: "Must reject javascript:" },
                rank: 4,
                score: 0.9,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_js",
                  thumbnail_url: "javascript:alert(1)",
                  thumbnail_expires_at: "2030-01-02T03:06:05Z",
                },
              },
              {
                record_id: "rec_relative",
                version_id: "ver_relative",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "Relative path",
                common_metadata: { caption: "Must reject relative URL" },
                rank: 5,
                score: 0.88,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_relative",
                  thumbnail_url: "/internal/path.jpg",
                },
              },
              {
                record_id: "rec_blank",
                version_id: "ver_blank",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "Whitespace URL",
                common_metadata: { caption: "Must reject blank URL" },
                rank: 6,
                score: 0.86,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_blank",
                  thumbnail_url: "   ",
                },
              },
              // 5. Hydrated hit (missing headline -> triggers lookup) keeps direct thumbnail_url after version merge.
              {
                record_id: "rec_hydrated_direct",
                version_id: "ver_rec_hydrated_direct",
                source: { corpus_id: "photos", namespace: "pool" },
                rank: 7,
                score: 0.84,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_hydrated_direct",
                  thumbnail_url: "https://storage.example/bucket/hydrated.jpg?sig=2",
                },
              },
              // 6. Hydrated hit without thumbnail_url uses BFF proxy URL after version merge.
              {
                record_id: "rec_hydrated_proxy",
                version_id: "ver_rec_hydrated_proxy",
                source: { corpus_id: "photos", namespace: "pool" },
                rank: 8,
                score: 0.82,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_hydrated_proxy",
                },
              },
              // 7. Cross-origin thumbnail from an origin NOT in the allowlist -> proxy fallback & expires stripped.
              {
                record_id: "rec_unlisted_origin",
                version_id: "ver_unlisted_origin",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "Unlisted origin",
                common_metadata: { caption: "Must reject non-allowlisted origin" },
                rank: 9,
                score: 0.8,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_unlisted_origin",
                  thumbnail_url: "https://other-bucket.example/thumb.jpg?sig=nope",
                  thumbnail_expires_at: "2030-01-02T03:06:05Z",
                },
              },
              // 8. Scheme/port/credential mismatches -> proxy fallback.
              {
                record_id: "rec_scheme_mismatch",
                version_id: "ver_scheme_mismatch",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "Scheme mismatch",
                common_metadata: { caption: "Must reject http when only https allowlisted" },
                rank: 10,
                score: 0.78,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_scheme_mismatch",
                  thumbnail_url: "http://storage.example/bucket/thumb.jpg?sig=3",
                },
              },
              {
                record_id: "rec_port_mismatch",
                version_id: "ver_port_mismatch",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "Port mismatch",
                common_metadata: { caption: "Must reject non-allowlisted port" },
                rank: 11,
                score: 0.76,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_port_mismatch",
                  thumbnail_url: "https://storage.example:8443/bucket/thumb.jpg?sig=4",
                },
              },
              {
                record_id: "rec_userinfo",
                version_id: "ver_userinfo",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "Userinfo in URL",
                common_metadata: { caption: "Must reject embedded credentials" },
                rank: 12,
                score: 0.74,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_userinfo",
                  thumbnail_url: "https://user:pass@storage.example/bucket/thumb.jpg?sig=5",
                },
              },
            ],
          },
        };
      }
      if (path === "/v0/records/lookup" && method === "POST") {
        return {
          status: 200,
          data: {
            items: body.items.map((entry, index) => ({
              index,
              record: photoRecord(entry.record_id, "photos"),
              version: photoVersion(entry.record_id, {
                headline: `Hydrated ${entry.record_id}`,
                caption: `Caption ${entry.record_id}`,
              }),
            })),
          },
        };
      }
      throw new Error(`unexpected ${method} ${path}`);
    },
  });

  const { data } = await images.search({ query: "harbor", limit: 16 });
  assert.equal(sent.length, 1);
  assert.equal(sent[0].include_media, true);

  const byId = new Map(data.items.map((item) => [item.record_id, item]));
  assert.equal(
    byId.get("rec_https").media.thumbnail_url,
    "https://storage.example/bucket/thumb.jpg?X-Amz-Signature=deadbeef",
  );
  assert.equal(byId.get("rec_https").media.thumbnail_expires_at, "2030-01-02T03:06:05Z");
  assert.equal(
    byId.get("rec_http").media.thumbnail_url,
    "http://127.0.0.1:9000/thumbs/rec_http.webp?sig=1",
  );
  assert.equal(
    byId.get("rec_absent").media.thumbnail_url,
    "/demo/explore/records/rec_absent/versions/ver_absent/parts/image%3A0/content?variant=thumbnail",
  );
  assert.equal(
    byId.get("rec_js").media.thumbnail_url,
    "/demo/explore/records/rec_js/versions/ver_js/parts/image/content?variant=thumbnail",
  );
  assert.equal("thumbnail_expires_at" in byId.get("rec_js").media, false);
  assert.equal(
    byId.get("rec_relative").media.thumbnail_url,
    "/demo/explore/records/rec_relative/versions/ver_relative/parts/image/content?variant=thumbnail",
  );
  assert.equal(
    byId.get("rec_blank").media.thumbnail_url,
    "/demo/explore/records/rec_blank/versions/ver_blank/parts/image/content?variant=thumbnail",
  );
  assert.equal(
    byId.get("rec_hydrated_direct").media.thumbnail_url,
    "https://storage.example/bucket/hydrated.jpg?sig=2",
  );
  assert.equal(
    byId.get("rec_hydrated_proxy").media.thumbnail_url,
    "/demo/explore/records/rec_hydrated_proxy/versions/ver_rec_hydrated_proxy/parts/image/content?variant=thumbnail",
  );
  assert.equal(
    byId.get("rec_unlisted_origin").media.thumbnail_url,
    "/demo/explore/records/rec_unlisted_origin/versions/ver_unlisted_origin/parts/image/content?variant=thumbnail",
  );
  assert.equal("thumbnail_expires_at" in byId.get("rec_unlisted_origin").media, false);
  assert.equal(
    byId.get("rec_scheme_mismatch").media.thumbnail_url,
    "/demo/explore/records/rec_scheme_mismatch/versions/ver_scheme_mismatch/parts/image/content?variant=thumbnail",
  );
  assert.equal(
    byId.get("rec_port_mismatch").media.thumbnail_url,
    "/demo/explore/records/rec_port_mismatch/versions/ver_port_mismatch/parts/image/content?variant=thumbnail",
  );
  assert.equal(
    byId.get("rec_userinfo").media.thumbnail_url,
    "/demo/explore/records/rec_userinfo/versions/ver_userinfo/parts/image/content?variant=thumbnail",
  );
});

test("POST /demo/images/search omits include_media and forces proxy URLs when thumbnailOrigins is not configured", async () => {
  const sent = [];
  const images = createImages({
    readable: async () => ["photos"],
    records: createRecordReads(),
    upstream: async (path, method = "GET", body) => {
      if (path === "/v0/search" && method === "POST") {
        sent.push(body);
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: "rec_default",
                version_id: "ver_default",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "Default CSP mode",
                common_metadata: { caption: "Must never expose cross-origin URL without allowlist" },
                rank: 1,
                score: 0.96,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/jpeg",
                  blob_id: "blob_default",
                  thumbnail_url: "https://storage.example/bucket/thumb.jpg?sig=blocked",
                  thumbnail_expires_at: "2030-01-02T03:06:05Z",
                },
              },
            ],
          },
        };
      }
      throw new Error(`unexpected ${method} ${path}`);
    },
  });

  const { data } = await images.search({ query: "harbor", limit: 5 });
  assert.equal(sent.length, 1);
  assert.equal("include_media" in sent[0], false);
  assert.equal(
    data.items[0].media.thumbnail_url,
    "/demo/explore/records/rec_default/versions/ver_default/parts/image/content?variant=thumbnail",
  );
  assert.equal("thumbnail_expires_at" in data.items[0].media, false);
});

test("POST /demo/images/search retries cleanly without include_media on cores that reject the field", async () => {
  const sent = [];
  const images = createImages({
    readable: async () => ["photos"],
    records: createRecordReads(),
    thumbnailOrigins: ["https://storage.example"],
    upstream: async (path, method = "GET", body) => {
      if (path === "/v0/search" && method === "POST") {
        sent.push(body);
        if (body.include_media) {
          return {
            status: 400,
            data: { code: "unknown_field", field: "/include_media", message: "unknown field include_media" },
          };
        }
        return {
          status: 200,
          data: {
            items: [
              {
                record_id: "rec_legacy",
                version_id: "ver_legacy",
                source: { corpus_id: "photos", namespace: "pool" },
                title: "Legacy core photo",
                common_metadata: { caption: "Served via proxy fallback" },
                rank: 1,
                score: 0.91,
                modality: "image",
                media: { part_key: "image", media_type: "image/jpeg", blob_id: "blob_legacy" },
              },
            ],
          },
        };
      }
      throw new Error(`unexpected ${method} ${path}`);
    },
  });

  const { data } = await images.search({ query: "legacy", limit: 5 });
  assert.equal(sent.length, 2);
  assert.equal(sent[0].include_media, true);
  assert.equal("include_media" in sent[1], false);
  assert.equal(data.items.length, 1);
  assert.equal(
    data.items[0].media.thumbnail_url,
    "/demo/explore/records/rec_legacy/versions/ver_legacy/parts/image/content?variant=thumbnail",
  );
});

test("server.mjs enforces QUIVR_THUMBNAIL_IMG_ORIGINS in both CSP img-src and /demo/images/search", async (t) => {
  const core = http.createServer((req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    if (req.method === "POST" && url.pathname === "/v0/corpora") {
      res.writeHead(201, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({ corpus_id: "demo", name: "Espace démo" }));
    }
    if (req.method === "GET" && url.pathname === "/v0/corpora/demo") {
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end(JSON.stringify({ corpus_id: "demo", name: "Espace démo" }));
    }
    if (req.method === "POST" && url.pathname === "/v0/search") {
      res.writeHead(200, { "Content-Type": "application/json" });
      return res.end(
        JSON.stringify({
          items: [
            {
              record_id: "rec_allowed",
              version_id: "ver_allowed",
              corpus_id: "demo",
              headline: "Allowed origin",
              caption: "Served directly when allowlisted",
              rank: 1,
              score: 0.95,
              modality: "image",
              media: {
                part_key: "image",
                media_type: "image/jpeg",
                blob_id: "blob_allowed",
                thumbnail_url: "https://storage.example/bucket/allowed.jpg?sig=1",
                thumbnail_expires_at: "2030-01-02T03:06:05Z",
              },
            },
            {
              record_id: "rec_other",
              version_id: "ver_other",
              corpus_id: "demo",
              headline: "Unlisted origin",
              caption: "Always proxied",
              rank: 2,
              score: 0.9,
              modality: "image",
              media: {
                part_key: "image",
                media_type: "image/jpeg",
                blob_id: "blob_other",
                thumbnail_url: "https://unlisted.example/bucket/other.jpg?sig=2",
                thumbnail_expires_at: "2030-01-02T03:06:05Z",
              },
            },
          ],
        }),
      );
    }
    res.writeHead(404, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ message: "not found" }));
  });
  core.listen(0, "127.0.0.1");
  await once(core, "listening");
  t.after(() => {
    core.closeAllConnections();
    core.close();
  });

  const launch = async (extraEnv) => {
    const childEnv = {
      ...process.env,
      PORT: "0",
      QUIVR_DEMO_WARM_FACETS: "false",
      HOST: "127.0.0.1",
      QUIVR_API_URL: `http://127.0.0.1:${core.address().port}`,
      QUIVR_API_KEY: "test-key",
      DEMO_PASSWORD: "secret-password",
      ...extraEnv,
    };
    if (!("QUIVR_THUMBNAIL_IMG_ORIGINS" in extraEnv)) {
      delete childEnv.QUIVR_THUMBNAIL_IMG_ORIGINS;
    }
    const child = spawn(process.execPath, ["server.mjs"], {
      env: childEnv,
      stdio: ["ignore", "pipe", "pipe"],
    });
    t.after(() => child.kill());
    const base = await new Promise((resolve, reject) => {
      let out = "";
      let errOut = "";
      const timer = setTimeout(() => {
        child.kill();
        reject(new Error(`server did not start: ${errOut}`));
      }, 10_000);
      child.stdout.on("data", (chunk) => {
        out += chunk.toString();
        const m = out.match(/listening on 127\.0\.0\.1:(\d+)/);
        if (m) {
          clearTimeout(timer);
          resolve(`http://127.0.0.1:${m[1]}`);
        }
      });
      child.stderr.on("data", (chunk) => {
        errOut += chunk.toString();
      });
      child.once("exit", (code) => {
        clearTimeout(timer);
        reject(new Error(`server exited (${code}): ${errOut}`));
      });
    });
    const login = await fetch(`${base}/demo/login`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Origin: base },
      body: JSON.stringify({ password: "secret-password" }),
    });
    assert.equal(login.status, 200);
    const cookie = login.headers.get("set-cookie").split(";")[0];
    return { base, cookie };
  };

  // 1. Default (unset/empty): CSP img-src stays strictly 'self' data: and all thumbnails use BFF proxy.
  const def = await launch({});
  const defRes = await fetch(`${def.base}/demo/images/search`, {
    method: "POST",
    headers: { "Content-Type": "application/json", Origin: def.base, Cookie: def.cookie },
    body: JSON.stringify({ query: "harbor" }),
  });
  assert.equal(defRes.status, 200);
  assert.equal(
    defRes.headers.get("content-security-policy"),
    "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'",
  );
  const defBody = await defRes.json();
  assert.equal(
    defBody.items[0].media.thumbnail_url,
    "/demo/explore/records/rec_allowed/versions/ver_allowed/parts/image/content?variant=thumbnail",
  );
  assert.equal("thumbnail_expires_at" in defBody.items[0].media, false);
  assert.equal(
    defBody.items[1].media.thumbnail_url,
    "/demo/explore/records/rec_other/versions/ver_other/parts/image/content?variant=thumbnail",
  );

  // 2. Configured: CSP img-src appends only exact validated origins; only matching origins expose direct URLs.
  const cfg = await launch({
    QUIVR_THUMBNAIL_IMG_ORIGINS: "https://storage.example, *, https:, https://bad.example/path",
  });
  const cfgRes = await fetch(`${cfg.base}/demo/images/search`, {
    method: "POST",
    headers: { "Content-Type": "application/json", Origin: cfg.base, Cookie: cfg.cookie },
    body: JSON.stringify({ query: "harbor" }),
  });
  assert.equal(cfgRes.status, 200);
  assert.equal(
    cfgRes.headers.get("content-security-policy"),
    "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https://storage.example; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'",
  );
  const cfgBody = await cfgRes.json();
  assert.equal(
    cfgBody.items[0].media.thumbnail_url,
    "https://storage.example/bucket/allowed.jpg?sig=1",
  );
  assert.equal(cfgBody.items[0].media.thumbnail_expires_at, "2030-01-02T03:06:05Z");
  assert.equal(
    cfgBody.items[1].media.thumbnail_url,
    "/demo/explore/records/rec_other/versions/ver_other/parts/image/content?variant=thumbnail",
  );
  assert.equal("thumbnail_expires_at" in cfgBody.items[1].media, false);
});
