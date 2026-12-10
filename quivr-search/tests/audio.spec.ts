import { expect, test, type Page, type Route } from "@playwright/test";
import { fakeEngine, type Engine } from "./fake-engine";

// The Explorer's Audio mode (THE-32683): recordings found by their
// transcript, opened in a player that streams the original audio by byte
// ranges and follows its transcript. The facade's audio descriptor and its
// Range forwarding are tested in explore.test.mjs and server.test.mjs; these
// specs check what the page asks and shows. The audio is a real WAV, served
// with 206 answers, so Chromium's own media stack does the seeking.

const SCRATCH = process.env.QUIVR_DEMO_ARTIFACTS || "../.scratch/demo-browser";
const RATE = 8000;
const SECONDS = 300;
const HEADER = 44;
const BYTES_PER_SECOND = RATE * 2;
const CHUNK = 256 * 1024;

/** A quiet 440 Hz tone, mono 16-bit PCM: 5 minutes, about 4.8 MB. */
function wav() {
  const data = RATE * SECONDS * 2;
  const out = Buffer.alloc(HEADER + data);
  out.write("RIFF", 0, "latin1");
  out.writeUInt32LE(36 + data, 4);
  out.write("WAVEfmt ", 8, "latin1");
  out.writeUInt32LE(16, 16);
  out.writeUInt16LE(1, 20);
  out.writeUInt16LE(1, 22);
  out.writeUInt32LE(RATE, 24);
  out.writeUInt32LE(BYTES_PER_SECOND, 28);
  out.writeUInt16LE(2, 32);
  out.writeUInt16LE(16, 34);
  out.write("data", 36, "latin1");
  out.writeUInt32LE(data, 40);
  for (let i = 0; i < RATE * SECONDS; i++) out.writeInt16LE(Math.round(Math.sin((2 * Math.PI * 440 * i) / RATE) * 900), HEADER + i * 2);
  return out;
}
const AUDIO = wav();

const SEGMENTS = [
  { start_ms: 0, end_ms: 4000, text: "Bonjour à tous, la séance est ouverte." },
  { start_ms: 4000, end_ms: 9000, text: "Premier point : l’entretien des quais." },
  { start_ms: 150000, end_ms: 156000, text: "Les travaux de dragage reprendront au printemps." },
  { start_ms: 252000, end_ms: 256500, text: "Le budget du port est voté à l’unanimité." },
  { start_ms: 256500, end_ms: 262000, text: "Merci à toutes et à tous." },
];
const transcript = {
  "audio-transcribe.transcript": {
    schema_version: "1",
    data: {
      version: "1",
      model: "fixture-model",
      language: "fr",
      duration_ms: SECONDS * 1000,
      transcript_mode: "clean",
      segments: SEGMENTS.map((s, i) => ({ part_key: "body-1", start_rune: i * 10, end_rune: i * 10 + 9, ...s })),
    },
  },
};

// A diarized debate: raw speaker IDs and one name, turns of several segments.
const TURNS = [
  { start_ms: 0, end_ms: 5000, speaker: "speaker_0", text: "Bienvenue à ce débat sur le port." },
  { start_ms: 5000, end_ms: 9000, speaker: "speaker_0", text: "Première question sur les quais." },
  { start_ms: 9000, end_ms: 15000, speaker: "speaker_1", text: "Les quais seront rénovés cette année." },
  { start_ms: 15000, end_ms: 21000, speaker: "Marie Dupont", text: "Et le budget du dragage ?" },
  { start_ms: 21000, end_ms: 27000, speaker: "speaker_1", text: "Il est voté pour deux ans." },
  { start_ms: 27000, end_ms: 31000, speaker: "speaker_0", text: "Merci à vous deux." },
];
const debate = {
  "audio-transcribe.transcript": {
    schema_version: "1",
    data: {
      version: "1",
      model: "fixture-model",
      language: "fr",
      duration_ms: SECONDS * 1000,
      transcript_mode: "clean",
      speakers: ["speaker_0", "speaker_1", "Marie Dupont"],
      segments: TURNS.map((s, i) => ({ part_key: "body-1", start_rune: i * 10, end_rune: i * 10 + 9, ...s })),
    },
  },
};

// A long diarized meeting: 400 three-second turns across three speakers, the
// transcript a 30-minute recording gives; the player's frame budget is measured on it.
const LONG_SEGMENTS = Array.from({ length: 400 }, (_, i) => ({
  part_key: "body-1",
  start_rune: i * 10,
  end_rune: i * 10 + 9,
  start_ms: i * 3000,
  end_ms: (i + 1) * 3000,
  speaker: ["speaker_0", "speaker_1", "speaker_2"][Math.floor(i / 4) % 3],
  text: `Segment ${i + 1} : point ${i % 7 === 0 ? "budget" : "quais"} de la séance, avec quelques mots de plus pour la ligne.`,
}));
const long = {
  "audio-transcribe.transcript": {
    schema_version: "1",
    data: {
      version: "1",
      model: "fixture-model",
      language: "fr",
      duration_ms: SECONDS * 1000,
      transcript_mode: "clean",
      speakers: ["speaker_0", "speaker_1", "speaker_2"],
      segments: LONG_SEGMENTS,
    },
  },
};

const recording = (id: string, title: string, extra: Record<string, unknown> = {}) => ({
  record_id: id,
  version_id: `ver_${id}`,
  corpus_id: "demo",
  namespace: "web-demo",
  title,
  excerpt: "Bonjour à tous, la séance est ouverte. Premier point : l’entretien des quais.",
  received_at: "2026-10-05T09:00:00.000Z",
  metadata: { "metadata.language": ["fr"] },
  version: 1,
  modality: "audio",
  audio: { part_key: "audio", media_type: "audio/wav", duration_ms: SECONDS * 1000, language: "fr", segments: SEGMENTS.length },
  ...extra,
});
const TALK = recording("rec_talk", "Conseil portuaire, séance d’octobre");
const MEMO = recording("rec_memo", "Note vocale du chantier", {
  received_at: "2026-10-04T09:00:00.000Z",
  excerpt: "Point d’étape sur le chantier.",
  audio: { part_key: "audio", media_type: "audio/wav", duration_ms: 95_000 },
});
const DEBATE = recording("rec_debate", "Débat sur l’avenir du port", {
  received_at: "2026-10-03T09:00:00.000Z",
  audio: { part_key: "audio", media_type: "audio/wav", duration_ms: SECONDS * 1000, language: "fr", segments: TURNS.length, speakers: 3 },
});
const LONG = recording("rec_long", "Assemblée générale, trente minutes", {
  audio: { part_key: "audio", media_type: "audio/wav", duration_ms: SECONDS * 1000, language: "fr", segments: 400, speakers: 3 },
});
const BROKEN = recording("rec_broken", "Enregistrement indisponible", { audio: { part_key: "audio", media_type: "audio/wav" } });
const FOUND = {
  ...TALK,
  audio: { ...TALK.audio, match: { start_ms: 252000, end_ms: 256500, text: "Le budget du port est voté à l’unanimité." } },
};

let engine: Engine;
let listed: unknown[];
let ranges: string[];
let versionReads: string[];

const lastStart = () => Number((ranges.at(-1) || "bytes=0-").match(/^bytes=(\d+)-/)?.[1] || 0);

test.beforeEach(async ({ page }) => {
  engine = await fakeEngine(page);
  await page.setViewportSize({ width: 1440, height: 900 });
  listed = [TALK, MEMO];
  ranges = [];
  versionReads = [];
  // Registered after the fake engine, these answer first; anything else falls back to it.
  await page.route(
    (url) => url.pathname === "/demo/explore",
    (route) => {
      const url = new URL(route.request().url());
      if (url.searchParams.get("modality") !== "audio") return route.fallback();
      const q = url.searchParams.get("q");
      return route.fulfill({ json: { items: q ? (q.includes("budget") ? [FOUND] : []) : listed } });
    },
  );
  await page.route(/\/v0\/records\/rec_\w+\/versions\/ver_rec_\w+$/, async (route) => {
    const id = new URL(route.request().url()).pathname.split("/")[3];
    versionReads.push(id);
    // The long transcript comes over a slow link: 400 ms, as a 400-segment Version does on a busy engine.
    if (id === "rec_long") await new Promise((resolve) => setTimeout(resolve, 400));
    return route.fulfill({
      json: {
        record_id: id,
        version_id: `ver_${id}`,
        manifest: { parts: [{ key: "audio", role: "source", content: { kind: "blob", media_type: "audio/wav" } }] },
        extensions: id === "rec_talk" ? transcript : id === "rec_debate" ? debate : id === "rec_long" ? long : {},
        availability: { state: "searchable", searchable: true, is_current: true },
      },
    });
  });
  await page.route(/\/demo\/explore\/records\/rec_\w+\/versions\/ver_rec_\w+\/parts\/audio\/content/, (route: Route) =>
    serveAudio(route),
  );
});

test.afterEach(async () => {
  await engine.close();
});

/** The original audio, one byte range at a time, as the engine and facade answer it. */
function serveAudio(route: Route) {
  const request = route.request();
  if (request.url().includes("rec_broken")) return route.fulfill({ status: 404, json: { message: "Contenu introuvable." } });
  const range = request.headers()["range"];
  if (range) ranges.push(range);
  const match = range?.match(/^bytes=(\d+)-(\d*)$/);
  if (!match)
    return route.fulfill({ status: 200, body: AUDIO, headers: { "Content-Type": "audio/wav", "Accept-Ranges": "bytes" } });
  const start = Number(match[1]);
  // A server may answer less than an open-ended range asks: 256 KB at a time,
  // so the browser reads on by further ranges, and a seek reads from its target.
  const end = Math.min(match[2] ? Number(match[2]) : Number.POSITIVE_INFINITY, start + CHUNK - 1, AUDIO.length - 1);
  return route.fulfill({
    status: 206,
    body: AUDIO.subarray(start, end + 1),
    headers: {
      "Content-Type": "audio/wav",
      "Accept-Ranges": "bytes",
      "Content-Range": `bytes ${start}-${end}/${AUDIO.length}`,
    },
  });
}

const modality = (page: Page) => page.getByRole("group", { name: "Type de contenu" });
const results = (page: Page) => page.getByRole("region", { name: "Enregistrements trouvés" });
const player = (page: Page) => page.getByRole("dialog", { name: /^Lecture audio/ });
const position = (page: Page) => player(page).getByRole("slider", { name: "Position de lecture" });
const seconds = async (page: Page) => Number(await position(page).getAttribute("aria-valuenow"));
const explorerRequest = (page: Page) =>
  page
    .waitForRequest((r) => new URL(r.url()).pathname === "/demo/explore")
    .then((r) => new URL(r.url()).searchParams);

test("l’adresse ?view=audio ouvre l’Explorer en mode Audio, et ses enregistrements en cartes", async ({ page }) => {
  const asked = explorerRequest(page);
  await page.goto("/?view=audio");
  expect((await asked).get("modality")).toBe("audio");
  await expect(modality(page).getByRole("button")).toHaveText(["Tout", "Images", "Textes", "Audio"]);
  await expect(modality(page).getByRole("button", { name: "Audio" })).toHaveAttribute("aria-pressed", "true");
  const cards = results(page).locator(".audio-card");
  await expect(cards).toHaveCount(2);
  const talk = cards.first();
  await expect(talk.locator(".audio-badge")).toHaveText("Audio");
  await expect(talk.locator(".audio-card-duration")).toHaveText("05:00");
  await expect(talk.locator(".audio-card-facts")).toContainText("WAV · Français");
  await expect(cards.nth(1).locator(".audio-card-duration")).toHaveText("01:35");
  // Not diarized: no speaker count.
  await expect(results(page).locator(".audio-card-speakers")).toHaveCount(0);
  // No search, no passage: no timestamp chip, the play button starts at the beginning.
  await expect(talk.getByRole("button", { name: /^Aller à/ })).toHaveCount(0);
  await expect(talk.getByRole("button", { name: "Écouter « Conseil portuaire, séance d’octobre »" })).toBeVisible();
  await expect(page.getByRole("status").filter({ hasText: "2 enregistrements" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Importer un fichier audio" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Masquer les filtres" })).toHaveCount(0);
  await page.screenshot({ path: `${SCRATCH}/audio-section.png` });
});

test("une recherche surligne le passage trouvé et « Aller à » ouvre le lecteur à l’instant, par requêtes Range", async ({ page }) => {
  await page.goto("/?view=explorer&modality=audio");
  await expect(results(page).locator(".audio-card")).toHaveCount(2);
  const asked = explorerRequest(page);
  await page.getByRole("searchbox", { name: "Chercher dans les documents" }).fill("budget");
  const params = await asked;
  expect(params.get("q")).toBe("budget");
  expect(params.get("modality")).toBe("audio");
  const card = results(page).locator(".audio-card");
  await expect(card).toHaveCount(1);
  await expect(card.locator(".audio-card-excerpt mark")).toHaveText("budget");
  const jump = card.getByRole("button", { name: "Aller à 4 minutes 12 secondes et écouter" });
  await expect(jump).toHaveText("Aller à 04:12");
  await page.screenshot({ path: `${SCRATCH}/audio-search-card.png` });

  await jump.click();
  await expect(player(page)).toBeVisible();
  await expect(player(page).getByRole("heading", { name: "Conseil portuaire, séance d’octobre" })).toBeVisible();
  // The browser reads the header, then the bytes at 04:12 by a Range request: never the whole file to seek.
  await expect.poll(lastStart).toBeGreaterThanOrEqual(HEADER + 250 * BYTES_PER_SECOND);
  expect(ranges.length).toBeGreaterThan(0);
  expect(ranges.every((r) => /^bytes=\d+-\d*$/.test(r))).toBe(true);
  await expect.poll(() => seconds(page)).toBeGreaterThanOrEqual(252);
  await expect(position(page)).toHaveAttribute("aria-valuemax", "300");
  await expect(player(page).locator(".audio-track-match")).toBeVisible();
  await expect(player(page).locator(".audio-scrub-legend")).toContainText("Passage trouvé · 04:12 – 04:16");
  // The transcript lights the passage playing, marks the one found and highlights the search.
  const lit = player(page).locator('.audio-transcript-list button[aria-current="true"]');
  await expect(lit).toContainText("Le budget du port est voté");
  await expect(lit).toHaveAttribute("data-match", "true");
  await expect(lit.locator("mark")).toHaveText("budget");
  await expect(player(page).locator(".audio-time")).toContainText(/04:1\d\s*\/\s*05:00/);
  // Not diarized: no speaker pill, no speaker filter, every segment listed.
  await expect(player(page).locator(".audio-speaker")).toHaveCount(0);
  await expect(player(page).getByRole("group", { name: "Filtrer par intervenant" })).toHaveCount(0);
  await expect(player(page).locator(".audio-transcript-count")).toHaveText("5 segments");
  await page.screenshot({ path: `${SCRATCH}/audio-player.png` });
});

test("le lecteur se commande au clavier et à la souris : lecture, sauts, vitesse, volume, barre et transcription", async ({ page }) => {
  await page.goto("/?view=explorer&modality=audio");
  await results(page).getByRole("button", { name: "Écouter « Conseil portuaire, séance d’octobre »" }).click();
  await expect(player(page)).toBeVisible();
  const audio = player(page).locator("audio");
  const play = player(page).getByRole("button", { name: /^(Lire|Mettre en pause)$/ });
  await expect.poll(() => audio.evaluate((a: HTMLAudioElement) => a.readyState)).toBeGreaterThanOrEqual(1);

  // Opened, the play button has the focus: Space plays or pauses, never closes the player.
  await expect(play).toBeFocused();
  // The label settles on the element's state (autoplay may still be starting) before the key.
  const label = (paused: boolean) => (paused ? "Lire" : "Mettre en pause");
  await expect.poll(async () => label(await audio.evaluate((a: HTMLAudioElement) => a.paused)) === (await play.getAttribute("aria-label"))).toBe(true);
  const opened = (await play.getAttribute("aria-label"))!;
  await page.keyboard.press("Space");
  await expect(play).toHaveAccessibleName(opened === "Lire" ? "Mettre en pause" : "Lire");
  await expect(player(page)).toBeVisible();

  // Space plays and pauses from the bar too, and anywhere in the player but its fields.
  await audio.evaluate((a: HTMLAudioElement) => a.pause());
  await expect(play).toHaveAccessibleName("Lire");
  await position(page).focus();
  await page.keyboard.press("Space");
  await expect(play).toHaveAccessibleName("Mettre en pause");
  await page.keyboard.press("Space");
  await expect(play).toHaveAccessibleName("Lire");

  // → and ← step 5 s; the buttons skip 10 s.
  const before = await audio.evaluate((a: HTMLAudioElement) => a.currentTime);
  await page.keyboard.press("ArrowRight");
  await expect.poll(() => audio.evaluate((a: HTMLAudioElement) => a.currentTime)).toBeCloseTo(before + 5, 0);
  await page.keyboard.press("ArrowLeft");
  await expect.poll(() => audio.evaluate((a: HTMLAudioElement) => a.currentTime)).toBeCloseTo(before, 0);
  await player(page).getByRole("button", { name: "Avancer de 10 secondes" }).click();
  await expect.poll(() => audio.evaluate((a: HTMLAudioElement) => a.currentTime)).toBeCloseTo(before + 10, 0);

  // A click on the bar seeks there at once: the middle is 02:30.
  const box = (await position(page).boundingBox())!;
  await page.mouse.click(box.x + box.width / 2, box.y + box.height / 2);
  await expect.poll(() => audio.evaluate((a: HTMLAudioElement) => a.currentTime)).toBeCloseTo(150, -1);
  await expect.poll(lastStart).toBeGreaterThanOrEqual(HEADER + 140 * BYTES_PER_SECOND);
  await expect(player(page).locator('.audio-transcript-list button[aria-current="true"]')).toContainText("dragage");

  // Speed and volume.
  await player(page).getByRole("combobox", { name: "Vitesse de lecture" }).selectOption("1.5");
  await expect.poll(() => audio.evaluate((a: HTMLAudioElement) => a.playbackRate)).toBe(1.5);
  await expect(player(page).getByRole("combobox", { name: "Vitesse de lecture" }).locator("option")).toHaveText([
    "0,75×",
    "1×",
    "1,25×",
    "1,5×",
    "2×",
  ]);
  await player(page).getByRole("button", { name: "Couper le son" }).click();
  await expect.poll(() => audio.evaluate((a: HTMLAudioElement) => a.muted)).toBe(true);
  await expect(player(page).getByRole("button", { name: "Réactiver le son" })).toHaveAttribute("aria-pressed", "true");
  await player(page).getByRole("slider", { name: "Volume" }).fill("0.4");
  await expect.poll(() => audio.evaluate((a: HTMLAudioElement) => [a.volume, a.muted])).toEqual([0.4, false]);

  // A transcript segment seeks to its start.
  await player(page).getByRole("button", { name: /^4 secondes : Premier point/ }).click();
  await expect.poll(() => audio.evaluate((a: HTMLAudioElement) => a.currentTime)).toBeCloseTo(4, 0);
  await expect(player(page).locator('.audio-transcript-list button[aria-current="true"]')).toContainText("Premier point");

  // Escape closes it; the card that opened it was marked while it played.
  await expect(results(page).locator(".audio-card[data-active]")).toHaveCount(1);
  await page.keyboard.press("Escape");
  await expect(player(page)).toHaveCount(0);
});

test("une transcription diarisée nomme les intervenants en couleur et se filtre par intervenant", async ({ page }) => {
  listed = [DEBATE, MEMO];
  await page.goto("/?view=explorer&modality=audio");
  const cards = results(page).locator(".audio-card");
  const card = cards.filter({ hasText: "Débat sur l’avenir du port" });
  await expect(card.locator(".audio-card-speakers")).toHaveText("3 intervenants");
  await expect(cards.filter({ hasText: "Note vocale du chantier" })).toBeVisible();
  await expect(results(page).locator(".audio-card-speakers")).toHaveCount(1);
  await page.screenshot({ path: `${SCRATCH}/audio-section-speakers.png` });
  await card.getByRole("button", { name: "Écouter « Débat sur l’avenir du port »" }).click();
  await expect(player(page)).toBeVisible();
  const rows = player(page).locator(".audio-transcript-list button");
  await expect(rows).toHaveCount(6);
  // A pill opens each turn: raw IDs read from one, a name as given, a colour per speaker.
  const pills = player(page).locator(".audio-transcript-list .audio-speaker");
  await expect(pills).toHaveText(["Intervenant 1", "Intervenant 2", "Marie Dupont", "Intervenant 2", "Intervenant 1"]);
  await expect(rows.nth(1).locator(".audio-speaker")).toHaveCount(0);
  const colours = await pills.evaluateAll((all) => all.map((el) => getComputedStyle(el).color));
  expect(colours[0]).toBe(colours[4]);
  expect(colours[1]).toBe(colours[3]);
  expect(new Set(colours.slice(0, 3)).size).toBe(3);
  // Each row still says who speaks to a screen reader, and seeks where clicked.
  await expect(rows.nth(1)).toHaveAccessibleName("5 secondes : Intervenant 1, Première question sur les quais.");

  const filter = player(page).getByRole("group", { name: "Filtrer par intervenant" });
  await expect(filter.getByRole("button")).toHaveText(["Tous les intervenants", "Intervenant 1", "Intervenant 2", "Marie Dupont"]);
  await expect(filter.getByRole("button", { name: "Tous les intervenants" })).toHaveAttribute("aria-pressed", "true");
  await filter.getByRole("button", { name: "Intervenant 2" }).click();
  await expect(filter.getByRole("button", { name: "Intervenant 2" })).toHaveAttribute("aria-pressed", "true");
  await expect(rows).toHaveText([/Les quais seront rénovés/, /Il est voté pour deux ans/]);
  await expect(player(page).locator(".audio-transcript-count")).toHaveText("2 sur 6 segments");
  // The scrub bar colours that speaker's turns.
  await expect(player(page).locator(".audio-track-speech[data-tone]")).toHaveCount(2);
  await page.screenshot({ path: `${SCRATCH}/audio-player-speakers.png` });
  // Jump straight to one of their turns, by keyboard.
  await rows.nth(1).focus();
  await page.keyboard.press("Enter");
  const audio = player(page).locator("audio");
  await expect.poll(() => audio.evaluate((a: HTMLAudioElement) => a.currentTime)).toBeCloseTo(21, 0);
  await expect(player(page).locator('.audio-transcript-list button[aria-current="true"]')).toContainText("deux ans");
  // Paused in that turn, so what follows does not race the playback into the next one.
  await audio.evaluate((a: HTMLAudioElement) => a.pause());
  // A second press on the same speaker, or « Tous les intervenants », shows every turn again.
  await filter.getByRole("button", { name: "Intervenant 2" }).click();
  await expect(rows).toHaveCount(6);
  // A reader scrolling the transcript stops it following the playback…
  await player(page).locator(".audio-transcript-list").hover();
  await page.mouse.wheel(0, 40);
  await expect(player(page).getByRole("button", { name: "Suivre la lecture" })).toBeVisible();
  await filter.getByRole("button", { name: "Marie Dupont" }).click();
  await expect(rows).toHaveText([/budget du dragage/]);
  // …and playback goes on in a turn the filter hides: no row lit, nothing to follow, the list at its first turn.
  await expect(player(page).locator('.audio-transcript-list button[aria-current="true"]')).toHaveCount(0);
  await expect(player(page).getByRole("button", { name: "Suivre la lecture" })).toHaveCount(0);
  await expect.poll(() => player(page).locator(".audio-transcript-list").evaluate((el) => el.scrollTop)).toBe(0);
  // Scrolling the filtered list offers no « Suivre la lecture » to a row it does not show.
  await player(page).locator(".audio-transcript-list").hover();
  await page.mouse.wheel(0, 40);
  await expect(rows).toHaveCount(1);
  // Once the scroll has been drawn (two frames), the button stays absent.
  await page.evaluate(() => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))));
  await expect(player(page).getByRole("button", { name: "Suivre la lecture" })).toHaveCount(0);
  // Back to every turn, the list follows the segment playing again.
  await filter.getByRole("button", { name: "Tous les intervenants" }).click();
  await expect(player(page).locator('.audio-transcript-list button[aria-current="true"]')).toContainText("deux ans");
  await filter.getByRole("button", { name: "Marie Dupont" }).click();
  await expect(rows).toHaveText([/budget du dragage/]);
  await filter.getByRole("button", { name: "Tous les intervenants" }).click();
  await expect(rows).toHaveCount(6);
  await expect(player(page).locator(".audio-track-speech[data-tone]")).toHaveCount(0);
  // A filter picked lasts as long as the recording stays open.
  await filter.getByRole("button", { name: "Intervenant 1" }).click();
  await expect(rows).toHaveCount(3);
  await page.keyboard.press("Escape");
  await card.getByRole("button", { name: "Écouter « Débat sur l’avenir du port »" }).click();
  await expect(rows).toHaveCount(6);
  await expect(filter.getByRole("button", { name: "Tous les intervenants" })).toHaveAttribute("aria-pressed", "true");
});

test("le lecteur dit quand l’audio ne se lit pas, et quand il n’y a pas de transcription", async ({ page }) => {
  listed = [MEMO, BROKEN];
  await page.goto("/?view=explorer&modality=audio");
  await results(page).getByRole("button", { name: "Écouter « Note vocale du chantier »" }).click();
  await expect(player(page).getByText("Aucune transcription horodatée pour cet enregistrement.")).toBeVisible();
  await page.keyboard.press("Escape");

  await results(page).getByRole("button", { name: "Écouter « Enregistrement indisponible »" }).click();
  await expect(player(page).getByRole("alert").filter({ hasText: "Lecture impossible." })).toBeVisible();
  await expect(player(page).getByRole("button", { name: "Lire" })).toBeDisabled();
  await expect(player(page).getByRole("button", { name: "Réessayer" }).first()).toBeVisible();
  await page.screenshot({ path: `${SCRATCH}/audio-player-error.png` });
});

test("sans enregistrement, le mode Audio invite à importer ; une recherche vide le dit", async ({ page }) => {
  listed = [];
  await page.goto("/?view=explorer&modality=audio");
  await expect(results(page).getByText("Aucun enregistrement pour l’instant.")).toBeVisible();
  await expect(results(page).getByRole("button", { name: "Importer un fichier audio" })).toBeVisible();
  await page.screenshot({ path: `${SCRATCH}/audio-empty.png` });
  await page.getByRole("searchbox", { name: "Chercher dans les documents" }).fill("introuvable");
  await expect(results(page).getByText("Aucun passage pour ces critères.")).toBeVisible();
});

test("l’import audio refuse un autre format, montre le fichier, l’envoie puis suit sa transcription", async ({ page }) => {
  let polls = 0;
  const uploads: { type: string; size: number; query: URLSearchParams }[] = [];
  await page.route("**/demo/uploads/audio?*", async (route) => {
    const request = route.request();
    uploads.push({
      type: request.headers()["content-type"],
      size: request.postDataBuffer()?.length || 0,
      query: new URL(request.url()).searchParams,
    });
    await route.fulfill({
      status: 202,
      json: {
        blob_id: "blob_audio",
        record_id: "rec_new",
        receipt: { receipt_id: "rcpt_audio", state: "pending", record_id: "rec_new", processing: { state: "running" }, diagnostics: [] },
      },
    });
  });
  await page.route("**/v0/ingestion-receipts/rcpt_audio", (route) => {
    polls++;
    const done = polls > 1;
    return route.fulfill({
      json: {
        receipt_id: "rcpt_audio",
        state: done ? "resolved" : "pending",
        record_id: "rec_new",
        availability: { state: done ? "searchable" : "pending", searchable: done, is_current: true },
        processing: { state: done ? "idle" : "running" },
        diagnostics: [],
      },
    });
  });
  await page.goto("/?view=explorer&modality=audio");
  await page.getByRole("button", { name: "Importer un fichier audio" }).first().click();
  const dialog = page.getByRole("dialog", { name: "Importer un fichier audio" });
  await expect(dialog.getByText("MP3, WAV, M4A, OGG, FLAC ou WebM · 25 Mo maximum")).toBeVisible();
  await page.screenshot({ path: `${SCRATCH}/audio-upload.png` });
  const input = dialog.getByLabel("Choisir un fichier audio");
  await input.setInputFiles({ name: "notes.txt", mimeType: "text/plain", buffer: Buffer.from("texte") });
  await expect(dialog.getByRole("alert")).toHaveText(
    "Format non pris en charge. Choisissez un fichier MP3, WAV, M4A, OGG, FLAC ou WebM.",
  );
  await input.setInputFiles({ name: "conseil.wav", mimeType: "audio/wav", buffer: AUDIO.subarray(0, HEADER + 2 * BYTES_PER_SECOND) });
  await expect(dialog.locator(".upload-preview-name")).toHaveText("conseil.wav");
  await expect(dialog.locator(".upload-preview-info")).toHaveText("WAV · 32 Ko");
  await expect(dialog.getByRole("alert")).toHaveCount(0);
  await dialog.getByRole("button", { name: "Importer dans la démo" }).click();
  await expect(dialog.getByRole("heading", { name: "Votre enregistrement est prêt." })).toBeVisible();
  await expect(dialog.getByText("Transcrit et disponible pour la recherche")).toBeVisible();
  expect(uploads).toHaveLength(1);
  expect(uploads[0].type).toBe("audio/wav");
  expect(uploads[0].size).toBe(HEADER + 2 * BYTES_PER_SECOND);
  expect(uploads[0].query.get("mode")).toBe("ingest");
  expect(uploads[0].query.get("filename")).toBe("conseil.wav");
  await page.screenshot({ path: `${SCRATCH}/audio-upload-ready.png` });
  await expect(dialog.getByRole("button", { name: /Lire le document/ })).toBeVisible();
});

test("sur mobile, les cartes et le lecteur tiennent dans l’écran, commandes comprises", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/?view=explorer&modality=audio");
  await expect(results(page).locator(".audio-card")).toHaveCount(2);
  await page.screenshot({ path: `${SCRATCH}/audio-section-mobile.png` });
  await page.getByRole("searchbox", { name: "Chercher dans les documents" }).fill("budget");
  const jump = results(page).getByRole("button", { name: "Aller à 4 minutes 12 secondes et écouter" });
  await expect(jump).toBeVisible();
  await page.screenshot({ path: `${SCRATCH}/audio-search-card-mobile.png` });
  await jump.click();
  await expect.poll(() => seconds(page)).toBeGreaterThanOrEqual(252);
  // Nothing of the player overflows the screen sideways.
  for (const name of ["Reculer de 10 secondes", "Avancer de 10 secondes", "Couper le son"]) {
    const box = (await player(page).getByRole("button", { name }).boundingBox())!;
    expect(box.x).toBeGreaterThanOrEqual(0);
    expect(box.x + box.width).toBeLessThanOrEqual(390);
    expect(box.height).toBeGreaterThanOrEqual(44);
  }
  await expect(player(page).locator('.audio-transcript-list button[aria-current="true"]')).toContainText("budget");
  await page.screenshot({ path: `${SCRATCH}/audio-player-mobile.png` });
});

test("sur mobile, les intervenants et leur filtre tiennent dans l’écran et se touchent du doigt", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  listed = [DEBATE];
  await page.goto("/?view=explorer&modality=audio");
  const card = results(page).locator(".audio-card");
  await expect(card.locator(".audio-card-speakers")).toHaveText("3 intervenants");
  const pill = (await card.locator(".audio-card-speakers").boundingBox())!;
  expect(pill.x + pill.width).toBeLessThanOrEqual(390);
  await card.getByRole("button", { name: "Écouter « Débat sur l’avenir du port »" }).click();
  const filter = player(page).getByRole("group", { name: "Filtrer par intervenant" });
  await expect(filter).toBeVisible();
  // The bar stays within the screen (scrolling sideways if it must); each chip is a 44 px target.
  const bar = (await filter.boundingBox())!;
  expect(bar.x).toBeGreaterThanOrEqual(0);
  expect(bar.x + bar.width).toBeLessThanOrEqual(390);
  for (const chip of await filter.getByRole("button").all()) expect((await chip.boundingBox())!.height).toBeGreaterThanOrEqual(44);
  await filter.getByRole("button", { name: "Marie Dupont" }).click();
  await expect(player(page).locator(".audio-transcript-list button")).toHaveText([/budget du dragage/]);
  const row = (await player(page).locator(".audio-transcript-list button").boundingBox())!;
  expect(row.x + row.width).toBeLessThanOrEqual(390);
  await page.screenshot({ path: `${SCRATCH}/audio-player-speakers-mobile.png` });
});

// Counts, per React commit, the components that rendered (not bailed out): a
// stand-in DevTools hook that walks the committed tree while `__counting` is on.
function countRenders() {
  const w = window as unknown as Record<string, unknown>;
  const counts: Record<string, number> = {};
  let previous = new Set<object>();
  type Fiber = { flags: number; type?: { name?: string; displayName?: string } | string | null; child: Fiber | null; sibling: Fiber | null };
  w.__renders = counts;
  w.__REACT_DEVTOOLS_GLOBAL_HOOK__ = {
    supportsFiber: true,
    renderers: new Map(),
    inject: () => 1,
    checkDCE: () => {},
    onScheduleFiberRoot: () => {},
    onCommitFiberUnmount: () => {},
    onPostCommitFiberRoot: () => {},
    onCommitFiberRoot: (_id: number, root: { current: Fiber }) => {
      // "warm" only records the tree, so the first counted commit knows which fibers are new.
      if (!w.__counting) {
        previous = new Set();
        return;
      }
      const counting = w.__counting === "on";
      if (counting) counts.commits = (counts.commits || 0) + 1;
      const seen = new Set<object>();
      const stack: Fiber[] = [root.current];
      while (stack.length) {
        const fiber = stack.pop()!;
        seen.add(fiber);
        const type = fiber.type;
        const name = typeof type === "function" || typeof type === "object" ? type?.displayName || type?.name : undefined;
        // PerformedWork (1) on a fiber cloned this commit: the component ran.
        if (counting && name && fiber.flags & 1 && !previous.has(fiber)) counts[name] = (counts[name] || 0) + 1;
        if (fiber.child) stack.push(fiber.child);
        if (fiber.sibling) stack.push(fiber.sibling);
      }
      previous = seen;
    },
  };
}

test("sur une transcription de 400 segments, la lecture ne redessine pas la transcription et un clic y saute vite", async ({ page }) => {
  test.setTimeout(60_000);
  listed = [LONG];
  await page.addInitScript(countRenders);
  const cdp = await page.context().newCDPSession(page);
  await cdp.send("Performance.enable");
  // A mid-range laptop: four times slower than the runner.
  await cdp.send("Emulation.setCPUThrottlingRate", { rate: 4 });
  await page.goto("/?view=explorer&modality=audio");
  const play = results(page).getByRole("button", { name: "Écouter « Assemblée générale, trente minutes »" });
  await expect(play).toBeVisible();

  // Open: a reader rests on the card (300 ms) then clicks; how long until the 400 turns are listed.
  await page.evaluate(() => {
    const w = window as unknown as Record<string, number>;
    document.addEventListener("click", () => (w.__clicked ??= performance.now()), { capture: true });
    new MutationObserver((_, observer) => {
      if (document.querySelectorAll(".audio-transcript-list li").length === 400) {
        w.__listed = performance.now();
        observer.disconnect();
      }
    }).observe(document.body, { childList: true, subtree: true });
  });
  await play.hover();
  await page.waitForTimeout(300);
  const readsBeforeClick = versionReads.filter((id) => id === "rec_long").length;
  await play.click();
  await expect(player(page).locator(".audio-transcript-list li")).toHaveCount(400);
  const openMs = await page.evaluate(() => {
    const w = window as unknown as Record<string, number>;
    return Math.round(w.__listed - w.__clicked);
  });

  // Playback: 3 s of it, the work it costs the main thread, then what React redrew.
  const audio = player(page).locator("audio");
  await expect.poll(() => audio.evaluate((a: HTMLAudioElement) => !a.paused && a.currentTime > 0)).toBe(true);
  const script = async () =>
    Object.fromEntries((await cdp.send("Performance.getMetrics")).metrics.map((m) => [m.name, m.value]))
      .ScriptDuration as number;
  const scriptBefore = await script();
  await page.waitForTimeout(3000);
  const scriptMs = (await script()) - scriptBefore;
  await page.evaluate(() => ((window as unknown as Record<string, unknown>).__counting = "warm"));
  await page.waitForTimeout(500);
  await page.evaluate(() => ((window as unknown as Record<string, unknown>).__counting = "on"));
  await page.waitForTimeout(3000);
  await page.evaluate(() => ((window as unknown as Record<string, unknown>).__counting = false));
  const renders = await page.evaluate(() => ({ ...((window as unknown as Record<string, Record<string, number>>).__renders) }));

  // Seek: a click on a turn until the next frame is drawn, median of 15.
  const seeks = await page.evaluate(async () => {
    const rows = [...document.querySelectorAll<HTMLButtonElement>(".audio-transcript-list button")];
    const times: number[] = [];
    for (let i = 0; i < 15; i++) {
      const row = rows[(i * 7) % 90];
      const start = performance.now();
      row.click();
      await new Promise((resolve) => requestAnimationFrame(() => setTimeout(resolve)));
      times.push(performance.now() - start);
      await new Promise((resolve) => setTimeout(resolve, 50));
    }
    return times.sort((a, b) => a - b);
  });
  const seekMedian = Math.round(seeks[7] * 10) / 10;
  const report = {
    openMs,
    prefetchedBeforeClick: readsBeforeClick,
    versionReads: versionReads.filter((id) => id === "rec_long").length,
    scriptMsPer3sPlayback: Math.round(scriptMs * 1000),
    rendersPer3sPlayback: renders,
    seekMedianMs: seekMedian,
    seekMaxMs: Math.round(seeks.at(-1)! * 10) / 10,
  };
  console.log(`AUDIO_PERF ${JSON.stringify(report)}`);
  await test.info().attach("audio-perf.json", { body: JSON.stringify(report, null, 2), contentType: "application/json" });

  // The 10 Hz clock redraws the bar and the time, never the 400-turn transcript.
  expect(renders.TranscriptPanel ?? 0).toBeLessThanOrEqual(3);
  expect(renders.TranscriptRow ?? 0).toBeLessThanOrEqual(6);
  expect(renders.AudioPlayer ?? 0).toBeLessThanOrEqual(3);
  // The card's hover read the Version once; the player reused it.
  expect(readsBeforeClick).toBe(1);
  expect(versionReads.filter((id) => id === "rec_long")).toHaveLength(1);
  // Still follows the playback and seeks where clicked.
  await expect(player(page).locator('.audio-transcript-list button[aria-current="true"]')).toHaveCount(1);
});

test("tabber à travers les cartes ne lit pas d’avance les enregistrements quittés", async ({ page }) => {
  await page.clock.install();
  await page.goto("/?view=explorer&modality=audio");
  const cards = results(page).locator(".audio-card");
  await expect(cards).toHaveCount(2);
  // install() lets timers keep running in real time; on a slow runner the
  // 80 ms wait can elapse between two Tab stops and read a card that was left.
  // Fix Date.now() before pausing at the same instant so pauseAt() always has
  // zero delta (never in the past even if IPC lags) and only runFor() moves time.
  const frozen = new Date("2026-10-05T10:00:00.000Z");
  await page.clock.setFixedTime(frozen);
  await page.clock.pauseAt(frozen);
  const play = (n: number) => cards.nth(n).getByRole("button", { name: /^Écouter/ });
  // Each card is left within the 80 ms it waits before reading.
  await play(0).focus();
  await page.clock.runFor(30);
  await play(1).focus();
  await page.clock.runFor(30);
  await page.getByRole("searchbox", { name: "Chercher dans les documents" }).focus();
  await page.clock.runFor(1000);
  // Tabbed straight through: none of the cards left behind read anything.
  expect(versionReads).toEqual([]);
  // Moving inside a card keeps it; resting on it reads its Version.
  await play(1).focus();
  await page.clock.runFor(30);
  await cards.nth(1).getByRole("button", { name: "Note vocale du chantier", exact: true }).focus();
  await page.clock.runFor(1000);
  // The first read is the rested card's, and it settled before the next move.
  await expect.poll(() => versionReads).toEqual(["rec_memo"]);
  // The cards tabbed through read nothing: the only read is the one rested on.
  await play(0).focus();
  await page.clock.runFor(1000);
  await expect.poll(() => versionReads).toEqual(["rec_memo", "rec_talk"]);
});
