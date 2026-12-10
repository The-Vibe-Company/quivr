// The synthetic waveforms stand in for recordings. Their authored
// transcriptions exercise the audio normalizer without calling a provider.
import { createHash } from "node:crypto";
import { createServer } from "node:http";
import { pathToFileURL } from "node:url";

export const audioMediaType = "audio/wav";

const recordings = {
  crane: {
    frequency: 360,
    utterances: [
      ["The ivory crane was parked before dawn."],
      [
        "I started with a walk along the service rail.",
        ...Array(32).fill("The checklist records the state of the service rail and whether each marker can be seen from the platform."),
        "I locked the western brake, then lowered the hook onto the cradle.",
      ],
    ],
  },
  gate: {
    frequency: 460,
    utterances: [
      ["I checked the flint gate after lunch."],
      ["I left the latch loose so the cart could pass."],
    ],
  },
};

const sampleRate = 16000;
const utteranceSeconds = 4;

function recording(frequency) {
  const samples = 2 * utteranceSeconds * sampleRate;
  const audio = Buffer.alloc(44 + 2 * samples);
  audio.write("RIFF", 0);
  audio.writeUInt32LE(audio.length - 8, 4);
  audio.write("WAVEfmt ", 8);
  audio.writeUInt32LE(16, 16);
  audio.writeUInt16LE(1, 20); // PCM
  audio.writeUInt16LE(1, 22); // mono
  audio.writeUInt32LE(sampleRate, 24);
  audio.writeUInt32LE(2 * sampleRate, 28);
  audio.writeUInt16LE(2, 32);
  audio.writeUInt16LE(16, 34);
  audio.write("data", 36);
  audio.writeUInt32LE(2 * samples, 40);
  for (let i = 0; i < samples; i++) {
    const hz = i < samples / 2 ? frequency : frequency + 70;
    audio.writeInt16LE((hz * i) % sampleRate < sampleRate / 2 ? 1000 : -1000, 44 + i * 2);
  }
  return audio;
}

export const audioFixtures = new Map(Object.entries(recordings).map(([key, { frequency, utterances }]) => {
  const bytes = recording(frequency);
  return [key, {
    bytes,
    sha256: createHash("sha256").update(bytes).digest("hex"),
    durationMs: 2 * utteranceSeconds * 1000,
    transcript: utterances.map((sentences, i) => `Speaker ${i + 1}: ${sentences.join(" ")}`).join("\n\n"),
    response: {
      text: utterances.flat().join(" "),
      language: "en",
      duration: 2 * utteranceSeconds,
      segments: utterances.flatMap((sentences, i) => sentences.map((text, j) => ({
        text, start: utteranceSeconds * (i + j / sentences.length),
        end: utteranceSeconds * (i + (j + 1) / sentences.length), speaker: String(i + 1),
      }))),
    },
  }];
}));

async function fixtureResponse(req, res, token) {
  if (req.method !== "POST" || req.url !== "/v1/audio/transcriptions") return 404;
  if (req.headers.authorization !== `Bearer ${token}`) return 401;
  const chunks = [];
  let size = 0;
  for await (const chunk of req) {
    size += chunk.length;
    if (size > 300000) return 413;
    chunks.push(chunk);
  }
  const body = new Response(Buffer.concat(chunks), { headers: { "Content-Type": req.headers["content-type"] } });
  const form = await body.formData();
  const file = form.get("file");
  if (form.get("diarize") !== "true" || !(file instanceof File)) return 422;
  const digest = createHash("sha256").update(Buffer.from(await file.arrayBuffer())).digest("hex");
  const fixture = [...audioFixtures.values()].find(({ sha256 }) => digest === sha256);
  if (!fixture) return 422;
  res.writeHead(200, { "Content-Type": "application/json" });
  res.end(JSON.stringify(fixture.response));
  return 200;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const token = process.env.RESEARCH_EVAL_TRANSCRIPTION_KEY;
  if (!token) throw new Error("Set RESEARCH_EVAL_TRANSCRIPTION_KEY for the local fixture endpoint");
  const port = Number(process.env.RESEARCH_EVAL_TRANSCRIPTION_PORT ?? 5193);
  createServer(async (req, res) => {
    const status = await fixtureResponse(req, res, token).catch(() => 400);
    if (status !== 200) res.writeHead(status).end();
  }).listen(port, "127.0.0.1", () => console.log(`Audio fixture listening on 127.0.0.1:${port}`));
}
