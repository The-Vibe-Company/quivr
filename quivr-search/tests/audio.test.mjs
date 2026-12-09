import assert from "node:assert/strict";
import test from "node:test";
import {
  activeSegment,
  audioFileProblem,
  clock,
  formatLabel,
  inferAudioType,
  languageLabel,
  overlaps,
  SPEAKER_TONES,
  speakerCountLabel,
  speakerLabel,
  speakerTone,
  spokenClock,
  transcriptOf,
} from "../src/lib/audio.ts";

// The audio-transcribe.transcript extension (schema version 1), as a Version carries it.
const extension = (segments, extra = {}) => ({
  "audio-transcribe.transcript": {
    data: { version: "1", model: "fixture", language: "fr", duration_ms: 296000, transcript_mode: "clean", segments, ...extra },
  },
});
const segment = (start_ms, end_ms, text) => ({ part_key: "body-1", start_rune: 0, end_rune: 1, start_ms, end_ms, text });

test("transcriptOf keeps well-formed segments in time order and leaves out the rest", () => {
  const transcript = transcriptOf(extension([
    segment(8000, 9500, "  Second   passage. "),
    segment(0, 4000, "Bonjour."),
    segment(5000, 4000, "Ends before it starts."),
    segment(-1, 100, "Negative."),
    segment(10000, 11000, "   "),
    { start_ms: 12000, end_ms: 13000 },
  ]));
  assert.deepEqual(transcript, {
    language: "fr",
    duration_ms: 296000,
    segments: [
      { start_ms: 0, end_ms: 4000, text: "Bonjour." },
      { start_ms: 8000, end_ms: 9500, text: "Second passage." },
    ],
  });
  assert.equal(transcriptOf({}), null);
  assert.equal(transcriptOf(undefined), null);
  assert.equal(transcriptOf({ "audio-transcribe.transcript": { data: { segments: "none" } } }), null);
  // At most the schema's 512 segments.
  const many = Array.from({ length: 600 }, (_, i) => segment(i * 1000, i * 1000 + 900, `S${i}`));
  assert.equal(transcriptOf(extension(many)).segments.length, 512);
});

test("transcriptOf keeps who speaks, in the declared order, leaves out speakers never heard, and stays undiarized without them", () => {
  const said = (start_ms, speaker, text) => ({ ...segment(start_ms, start_ms + 900, text), ...(speaker === undefined ? {} : { speaker }) });
  const transcript = transcriptOf(extension(
    [
      said(3000, "speaker_2", "Troisième."),
      said(0, " speaker_0 ", "Ouverture."),
      said(1000, "Marie  Dupont", "Une question."),
      said(2000, "", "Sans nom."),
      said(4000, 7, "Pas un nom."),
    ],
    { speakers: ["speaker_0", "speaker_1", "speaker_0", 3, "  "] },
  ));
  // speaker_1 is declared but takes no turn: nothing to show, filter or count.
  assert.deepEqual(transcript.speakers, ["speaker_0", "Marie Dupont", "speaker_2"]);
  assert.deepEqual(
    transcript.segments.map((s) => [s.start_ms, s.speaker]),
    [[0, "speaker_0"], [1000, "Marie Dupont"], [2000, undefined], [3000, "speaker_2"], [4000, undefined]],
  );
  assert.equal("speaker" in transcript.segments[2], false);
  // Not diarized: no speakers key, segments exactly as before.
  const plain = transcriptOf(extension([segment(0, 900, "Bonjour.")]));
  assert.deepEqual(plain, { language: "fr", duration_ms: 296000, segments: [{ start_ms: 0, end_ms: 900, text: "Bonjour." }] });
  assert.equal(transcriptOf(extension([segment(0, 900, "Bonjour.")], { speakers: [] })).speakers, undefined);
});

test("speakers read as people: raw IDs counted from one, names kept, colours stable and cycling past eight", () => {
  assert.equal(speakerLabel("speaker_0"), "Intervenant 1");
  assert.equal(speakerLabel("SPEAKER_01"), "Intervenant 2");
  assert.equal(speakerLabel("spk-9"), "Intervenant 10");
  assert.equal(speakerLabel("speaker3"), "Intervenant 4");
  // Already readable, kept as given.
  assert.equal(speakerLabel("Speaker 3"), "Speaker 3");
  assert.equal(speakerLabel("Marie Dupont"), "Marie Dupont");
  assert.equal(speakerLabel("speaker_one"), "speaker_one");
  assert.equal(speakerCountLabel(1), "1 intervenant");
  assert.equal(speakerCountLabel(2), "2 intervenants");
  const speakers = Array.from({ length: 10 }, (_, i) => `speaker_${i}`);
  assert.equal(SPEAKER_TONES, 8);
  assert.deepEqual(speakers.map((s) => speakerTone(speakers, s)), [0, 1, 2, 3, 4, 5, 6, 7, 0, 1]);
  assert.equal(speakerTone(speakers, "inconnu"), 0);
});

test("activeSegment lights the last segment started, through a pause, and none before the first", () => {
  const segments = [
    { start_ms: 1000, end_ms: 4000, text: "a" },
    { start_ms: 4000, end_ms: 6000, text: "b" },
    { start_ms: 9000, end_ms: 12000, text: "c" },
  ];
  assert.equal(activeSegment(segments, 0), -1);
  assert.equal(activeSegment(segments, 1000), 0);
  assert.equal(activeSegment(segments, 3999), 0);
  assert.equal(activeSegment(segments, 4000), 1);
  assert.equal(activeSegment(segments, 7500), 1);
  assert.equal(activeSegment(segments, 60000), 2);
  assert.equal(activeSegment([], 500), -1);
});

test("overlaps matches the segments of a range, and the one holding an instant", () => {
  const s = { start_ms: 4000, end_ms: 6000, text: "b" };
  assert.equal(overlaps(s, { start_ms: 5000, end_ms: 9000 }), true);
  assert.equal(overlaps(s, { start_ms: 6000, end_ms: 9000 }), false);
  assert.equal(overlaps(s, { start_ms: 1000, end_ms: 4000 }), false);
  assert.equal(overlaps(s, { start_ms: 4000, end_ms: 4000 }), true);
});

test("clock writes MM:SS, hours past an hour, and reads aloud in words", () => {
  assert.equal(clock(0), "00:00");
  assert.equal(clock(252_999), "04:12");
  assert.equal(clock(3_729_000), "1:02:09");
  assert.equal(clock(-5), "00:00");
  assert.equal(clock(Number.NaN), "00:00");
  assert.equal(spokenClock(252_000), "4 minutes 12 secondes");
  assert.equal(spokenClock(61_000), "1 minute 1 seconde");
  assert.equal(spokenClock(0), "0 seconde");
});

test("audio files are typed by declared type, else extension, and bounded in size", () => {
  assert.equal(inferAudioType({ name: "a.mp3", type: "" }), "audio/mpeg");
  assert.equal(inferAudioType({ name: "a.bin", type: "audio/x-wav" }), "audio/wav");
  assert.equal(inferAudioType({ name: "memo.M4A", type: "" }), "audio/mp4");
  assert.equal(inferAudioType({ name: "a.ogg", type: "" }), "audio/ogg");
  assert.equal(inferAudioType({ name: "a.flac", type: "audio/x-flac" }), "audio/flac");
  assert.equal(inferAudioType({ name: "a.webm", type: "" }), "audio/webm");
  assert.equal(inferAudioType({ name: "a.png", type: "image/png" }), "");
  assert.equal(audioFileProblem({ name: "a.mp3", type: "", size: 1024 }), "");
  assert.match(audioFileProblem({ name: "a.txt", type: "text/plain", size: 10 }), /Format non pris en charge/);
  assert.equal(audioFileProblem({ name: "a.mp3", type: "", size: 0 }), "Ce fichier est vide.");
  assert.match(audioFileProblem({ name: "a.mp3", type: "", size: 25 * 1024 * 1024 + 1 }), /25 Mo/);
});

test("labels name formats and languages for the cards", () => {
  assert.equal(formatLabel("audio/mpeg"), "MP3");
  assert.equal(formatLabel("audio/x-aiff"), "X-AIFF");
  assert.equal(languageLabel("fr"), "Français");
  assert.equal(languageLabel("english"), "English");
  assert.equal(languageLabel("auto"), "");
  assert.equal(languageLabel(undefined), "");
});
