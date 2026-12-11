// Owner of the photos shown beside an answer (OpenBoard #44496): the harness, not the model, searches
// them with the user's question over the turn's scope and predicates; only convincing matches of that
// scope that fit the question reach the browser, as one `data-images` part after the citations, with no field a browser must
// not get; and nothing of them, caption included, is ever sent to the model. The image search is the
// server's (images.mjs, owned by images.test.mjs); here it is the injected dependency, faked.
import assert from "node:assert/strict";
import test from "node:test";
import { ask, callTool, handleOf, parts, say, seenBy, startAgent } from "./agent-fixture.mjs";

const CANARY = "LÉGENDE-PRIVÉE-DE-LA-PHOTO";
const OPENING = "Le pont à haubans a ouvert";
const synthesis = (body) => !body.tools?.length;
const toolResults = (body) => body.messages.filter((m) => m.role === "tool").length;
const script = ({ body }) =>
  synthesis(body) ? say(`Le pont a ouvert [${handleOf(body, OPENING)}].`) : [callTool("search", { query: "pont haubans" }), say("Fin.")][toolResults(body)];

const photo = (n, extra = {}) => ({
  record_id: `rec_photo_${n}`,
  version_id: `ver_photo_${n}`,
  corpus_id: "crp_a",
  headline: `Le pont à haubans, vue ${n} ${CANARY}`,
  caption: `${CANARY} ${n}`,
  source: "Agence exemple",
  created_at: "2025-03-03T10:00:00Z",
  score: 0.9,
  explanation: "secret ranking",
  media: { part_key: "image", media_type: "image/jpeg", width: 1200, height: 800, thumbnail_url: "https://storage.example/raw.jpg" },
  ...extra,
});

test("shows the convincing photos of the turn's scope after the citations, and never gives them to the model", async (t) => {
  const searched = [];
  const items = [
    photo(1),
    photo(2, { corpus_id: "crp_private" }),
    photo(3, { low_confidence: true }),
    photo(4, { media: { part_key: "clip", media_type: "video/mp4" } }),
    photo(1),
    ...Array.from({ length: 10 }, (_, i) => photo(10 + i)),
  ];
  const { url, modelRequests } = await startAgent(t, {
    script,
    images: async (request) => (searched.push(request), { items }),
  });
  const predicates = [{ field: "language", any_of: ["fr"] }];
  const { message, chunks } = await ask(url, "Quand le pont a-t-il ouvert ?", { corpora: ["crp_a"], predicates });

  assert.equal(searched.length, 1);
  assert.equal(searched[0].query, "Quand le pont a-t-il ouvert ?");
  assert.deepEqual(searched[0].corpora, ["crp_a"]);
  assert.deepEqual(searched[0].predicates, [{ field: "metadata.language", any_of: ["fr"] }]);

  const [images] = parts(message, "data-images");
  assert.ok(images, "a data-images part");
  const shown = images.data.items;
  // One per Record, in scope, image media only, not a guess, at most 8.
  assert.deepEqual(shown.map((i) => i.record_id), ["rec_photo_1", ...Array.from({ length: 7 }, (_, i) => `rec_photo_${10 + i}`)]);
  assert.deepEqual(shown[0], {
    record_id: "rec_photo_1",
    version_id: "ver_photo_1",
    corpus_id: "crp_a",
    part_key: "image",
    media_type: "image/jpeg",
    width: 1200,
    height: 800,
    headline: `Le pont à haubans, vue 1 ${CANARY}`,
    caption: `${CANARY} 1`,
    source: "Agence exemple",
    created_at: "2025-03-03T10:00:00Z",
  });
  // After the citations, and never cited.
  const types = chunks.map((c) => c.type);
  assert.ok(types.lastIndexOf("data-citation") < types.indexOf("data-images"));
  assert.equal(parts(message, "data-citation").length, 1);
  assert.ok(modelRequests.length > 0);
  for (const request of modelRequests) assert.ok(!seenBy(request.body).includes(CANARY), "a photo field reached the model");
});

test("sends no photo part when the image search abstains, fails or finds nothing convincing", async (t) => {
  for (const images of [
    async () => ({ low_confidence: true, items: [photo(1)] }),
    async () => ({ items: [photo(1, { low_confidence: true })] }),
    async () => {
      throw new Error("engine down");
    },
  ]) {
    const { url } = await startAgent(t, { script, images });
    const { message } = await ask(url, "Quand le pont a-t-il ouvert ?");
    assert.deepEqual(parts(message, "data-images"), []);
    assert.equal(parts(message, "data-citation").length, 1, "the answer is unaffected");
  }
});

test("shows only the photos that fit the question, and none when every one is off-topic", async (t) => {
  const market = (n) => photo(n, { headline: `Marché de rue, étal ${n}`, caption: "Des passants entre les étals.", score: 0.95 });
  const items = [market(1), photo(2, { headline: "Courbe de l'inflation", caption: "" }), market(3)];
  const { url } = await startAgent(t, { script, images: async () => ({ items }) });
  const shown = async (question) => parts((await ask(url, question)).message, "data-images")[0]?.data.items.map((i) => i.record_id) ?? [];

  // Only a photo whose headline or caption shares a word with the question ("inflation"), whatever the engine's score;
  // with no such word, no part at all.
  assert.deepEqual(await shown("Quels sont les chiffres mensuels de l'inflation en 2024 ?"), ["rec_photo_2"]);
  assert.deepEqual(await shown("Quels sont les chiffres mensuels des prix en 2024 ?"), []);
  // A question that asks for photos gets the engine's convincing ones.
  assert.deepEqual(await shown("Montre-moi des photos des prix en 2024"), ["rec_photo_1", "rec_photo_2", "rec_photo_3"]);
});
