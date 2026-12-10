// Audio in the Explorer: what the facade says of a Version's audio, the
// audio-transcribe plugin's timed transcript, the player's clock, and the
// upload of an audio file through the facade's verified upload session.
// Pure helpers first; the upload is the only part that touches the network.
import type { Receipt } from "../types";

/** A matched passage on the audio timeline (SearchHit.temporal), with the words spoken then. */
export interface AudioMatch {
  start_ms: number;
  end_ms: number;
  text?: string;
}

/** The audio a Version carries, as the facade describes it on a list item. */
export interface AudioInfo {
  part_key: string;
  media_type: string;
  duration_ms?: number;
  /** The transcript's language, as the transcription endpoint named it. */
  language?: string;
  /** How many timed segments its transcript holds; read in full when the player opens. */
  segments?: number;
  /** How many speakers its transcript tells apart, when diarized. */
  speakers?: number;
  match?: AudioMatch;
}

/** One timed segment of an audio-transcribe.transcript (schema version 1). */
export interface TranscriptSegment {
  start_ms: number;
  end_ms: number;
  text: string;
  /** Who speaks, when the transcript is diarized: an ID such as "speaker_0", or a name. */
  speaker?: string;
}

export interface Transcript {
  language?: string;
  duration_ms?: number;
  segments: TranscriptSegment[];
  /** The speakers who take a turn: in the declared order, then in order of first turn; absent when not diarized. */
  speakers?: string[];
}

export const TRANSCRIPT_EXTENSION = "audio-transcribe.transcript";
const MAX_SEGMENTS = 512;
const MAX_SPEAKER_CHARS = 64;

/** A speaker as the transcript names it, whitespace collapsed; "" when none. */
const speakerOf = (value: unknown) =>
  typeof value === "string" ? value.replace(/\s+/g, " ").trim().slice(0, MAX_SPEAKER_CHARS) : "";

const wholeMs = (value: unknown): value is number =>
  typeof value === "number" && Number.isSafeInteger(value) && value >= 0;

/**
 * The transcript of a Version's extensions, segments in time order. Malformed
 * segments are left out rather than failing the whole transcript; none at all
 * is `null`, so the player says there is no transcript.
 */
export function transcriptOf(extensions: Record<string, { data?: unknown }> | undefined): Transcript | null {
  const data = extensions?.[TRANSCRIPT_EXTENSION]?.data;
  if (!data || typeof data !== "object") return null;
  const raw = data as { segments?: unknown; language?: unknown; duration_ms?: unknown; speakers?: unknown };
  if (!Array.isArray(raw.segments)) return null;
  const source = raw.segments;
  const segments: TranscriptSegment[] = [];
  // Speakers in turn order; meaningful as-is while the segments stay presorted.
  const heard = new Set<string>();
  let ordered = true;
  let prevStart = 0;
  let prevEnd = 0;
  const limit = Math.min(source.length, MAX_SEGMENTS);
  for (let i = 0; i < limit; i++) {
    const entry = source[i];
    if (!entry || typeof entry !== "object") continue;
    const { start_ms, end_ms, text, speaker } = entry as Record<string, unknown>;
    if (!wholeMs(start_ms) || !wholeMs(end_ms) || end_ms < start_ms || typeof text !== "string") continue;
    const clean = text.replace(/\s+/g, " ").trim();
    if (!clean) continue;
    if (segments.length && (start_ms < prevStart || (start_ms === prevStart && end_ms < prevEnd))) ordered = false;
    const who = speakerOf(speaker);
    segments.push({ start_ms, end_ms, text: clean, ...(who ? { speaker: who } : {}) });
    if (who) heard.add(who);
    prevStart = start_ms;
    prevEnd = end_ms;
  }
  if (!ordered) {
    segments.sort((a, b) => a.start_ms - b.start_ms || a.end_ms - b.end_ms);
    heard.clear();
    for (let i = 0; i < segments.length; i++) {
      const who = segments[i].speaker;
      if (who) heard.add(who);
    }
  }
  // A speaker declared but never heard has no turn to show, filter or count.
  const declared = Array.isArray(raw.speakers) ? raw.speakers : null;
  const speakers = new Set<string>();
  if (declared) {
    const declaredLimit = Math.min(declared.length, MAX_SEGMENTS);
    for (let i = 0; i < declaredLimit; i++) {
      const who = speakerOf(declared[i]);
      if (heard.has(who)) speakers.add(who);
    }
  }
  for (const who of heard) speakers.add(who);
  return {
    segments,
    ...(speakers.size ? { speakers: [...speakers] } : {}),
    ...(typeof raw.language === "string" && raw.language.trim() ? { language: raw.language.trim() } : {}),
    ...(wholeMs(raw.duration_ms) && raw.duration_ms > 0 ? { duration_ms: raw.duration_ms } : {}),
  };
}

/**
 * The segment playing at `ms`: the last one started at or before it, while
 * it lasts or until the next starts (a pause between two keeps the earlier
 * one lit). Binary search: a transcript holds up to 512 segments and the
 * player asks on every frame.
 */
export function activeSegment(segments: TranscriptSegment[], ms: number): number {
  let lo = 0;
  let hi = segments.length - 1;
  let found = -1;
  while (lo <= hi) {
    const mid = (lo + hi) >> 1;
    if (segments[mid].start_ms <= ms) {
      found = mid;
      lo = mid + 1;
    } else hi = mid - 1;
  }
  return found;
}

/** Whether a segment overlaps a matched range; an instant matches the segment holding it. */
export const overlaps = (segment: TranscriptSegment, match: { start_ms: number; end_ms: number }) =>
  segment.start_ms < Math.max(match.end_ms, match.start_ms + 1) && segment.end_ms > match.start_ms;

const LABEL_CACHE_MAX = 512;
const speakerLabels = new Map<string, string>();
const languageLabels = new Map<string, string>();

function rememberLabel(cache: Map<string, string>, key: string, label: string): string {
  if (cache.size >= LABEL_CACHE_MAX) {
    const oldest = cache.keys().next();
    if (!oldest.done) cache.delete(oldest.value);
  }
  cache.set(key, label);
  return label;
}

/**
 * A speaker for display: a diarizer's raw ID ("speaker_0", "SPEAKER_01",
 * "spk-2") reads "Intervenant 1" (counted from one); a name, "Speaker 1"
 * included, is kept as given.
 */
export function speakerLabel(speaker: string): string {
  const key = speaker.trim();
  const cached = speakerLabels.get(key);
  if (cached !== undefined) return cached;
  const id = key.match(/^(?:speaker|spk)[_-]?(\d{1,4})$/i);
  return rememberLabel(speakerLabels, key, id ? `Intervenant ${Number(id[1]) + 1}` : key);
}

/** "2 intervenants", for a recording's card. */
export const speakerCountLabel = (count: number) => `${count} intervenant${count > 1 ? "s" : ""}`;

/** How many colours the speaker pills cycle through; a ninth speaker reuses the first, with its own label. */
export const SPEAKER_TONES = 8;

/** A speaker's colour: its place among the transcript's speakers, so the same speaker keeps it everywhere. */
export const speakerTone = (speakers: readonly string[], speaker: string) =>
  Math.max(0, speakers.indexOf(speaker)) % SPEAKER_TONES;

const CLOCK_DIGITS = Array.from({ length: 60 }, (_, n) => (n < 10 ? "0" : "") + n);

/** "04:12", or "1:02:09" past an hour; never negative, rounded down to the second. */
export function clock(ms: number): string {
  const total = Math.max(0, Math.floor((Number.isFinite(ms) ? ms : 0) / 1000));
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = total % 60;
  return h ? `${h}:${CLOCK_DIGITS[m]}:${CLOCK_DIGITS[s]}` : `${CLOCK_DIGITS[m]}:${CLOCK_DIGITS[s]}`;
}

/** "4 minutes 12 secondes", for screen readers. */
export function spokenClock(ms: number): string {
  const total = Math.max(0, Math.floor((Number.isFinite(ms) ? ms : 0) / 1000));
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = total % 60;
  let words = "";
  if (h) words = `${h} heure${h > 1 ? "s" : ""}`;
  if (m) words += `${words ? " " : ""}${m} minute${m > 1 ? "s" : ""}`;
  if (s) words += `${words ? " " : ""}${s} seconde${s > 1 ? "s" : ""}`;
  return words || "0 seconde";
}

const languageNames = (() => {
  try {
    return new Intl.DisplayNames(["fr"], { type: "language" });
  } catch {
    return null;
  }
})();

/** "Français" for "fr"; a name the endpoint spelled out is kept, "auto" is no language. */
export function languageLabel(language?: string): string {
  const raw = (language || "").trim();
  const cached = languageLabels.get(raw);
  if (cached !== undefined) return cached;
  let label = "";
  if (raw && raw.toLowerCase() !== "auto") {
    label = raw.charAt(0).toUpperCase() + raw.slice(1);
    if (/^[a-z]{2,3}(-[a-z0-9]{2,8})*$/i.test(raw)) {
      const name = languageNames?.of(raw);
      if (name && name.toLowerCase() !== raw.toLowerCase()) label = name.charAt(0).toUpperCase() + name.slice(1);
    }
  }
  return rememberLabel(languageLabels, raw, label);
}

const FORMAT_NAMES: Record<string, string> = {
  "audio/mpeg": "MP3",
  "audio/wav": "WAV",
  "audio/x-wav": "WAV",
  "audio/mp4": "M4A",
  "audio/ogg": "OGG",
  "audio/flac": "FLAC",
  "audio/webm": "WebM",
};

/** "MP3" for audio/mpeg; an unknown audio type shows its subtype. */
export const formatLabel = (mediaType: string) =>
  FORMAT_NAMES[mediaType.toLowerCase()] || mediaType.replace(/^audio\//i, "").toUpperCase();

/** The playback speeds the player offers. */
export const SPEEDS = [0.75, 1, 1.25, 1.5, 2] as const;
export const speedLabel = (speed: number) => `${String(speed).replace(".", ",")}×`;

// Upload --------------------------------------------------------------------

// The facade reads an upload whole within its 70 s request timeout.
export const MAX_AUDIO_BYTES = 25 * 1024 * 1024;
/** The formats the audio-transcribe normalizer accepts, by extension. */
export const AUDIO_TYPES: Record<string, string> = {
  mp3: "audio/mpeg",
  wav: "audio/wav",
  m4a: "audio/mp4",
  ogg: "audio/ogg",
  oga: "audio/ogg",
  flac: "audio/flac",
  webm: "audio/webm",
};
const TYPE_ALIASES: Record<string, string> = {
  "audio/mpeg": "audio/mpeg",
  "audio/mp3": "audio/mpeg",
  "audio/wav": "audio/wav",
  "audio/x-wav": "audio/wav",
  "audio/wave": "audio/wav",
  "audio/vnd.wave": "audio/wav",
  "audio/mp4": "audio/mp4",
  "audio/x-m4a": "audio/mp4",
  "audio/m4a": "audio/mp4",
  "audio/ogg": "audio/ogg",
  "audio/flac": "audio/flac",
  "audio/x-flac": "audio/flac",
  "audio/webm": "audio/webm",
};
export const AUDIO_ACCEPT = [
  ...Object.keys(AUDIO_TYPES).map((ext) => `.${ext}`),
  ...new Set(Object.values(AUDIO_TYPES)),
].join(",");
export const AUDIO_FORMATS_LABEL = "MP3, WAV, M4A, OGG, FLAC ou WebM";

/** The canonical media type of an audio file, from its declared type, else its extension; "" if refused. */
export function inferAudioType(file: { name: string; type: string }): string {
  const declared = TYPE_ALIASES[(file.type || "").split(";", 1)[0].trim().toLowerCase()];
  if (declared) return declared;
  const ext = file.name.toLowerCase().match(/\.([a-z0-9]+)$/)?.[1] || "";
  return AUDIO_TYPES[ext] || "";
}

/** Why a file cannot be imported, or "" when it can. */
export function audioFileProblem(file: { name: string; type: string; size: number }): string {
  if (!inferAudioType(file)) return `Format non pris en charge. Choisissez un fichier ${AUDIO_FORMATS_LABEL}.`;
  if (file.size === 0) return "Ce fichier est vide.";
  if (file.size > MAX_AUDIO_BYTES) return "Ce fichier dépasse la taille maximale de 25 Mo.";
  return "";
}

export interface AudioUploadResult {
  blob_id: string;
  receipt: Receipt;
  record_id: string | null;
}

export class AudioUploadError extends Error {
  readonly status: number;
  readonly retryable: boolean;
  constructor(message: string, status: number, retryable: boolean) {
    super(message);
    this.status = status;
    this.retryable = retryable;
  }
}

/**
 * Sends an audio file to the facade, which runs the engine's upload session
 * (create, transfer, confirm, verify) and ingests the verified Blob. An XHR,
 * not fetch, so the bytes sent report their progress.
 */
export function uploadAudio(
  file: File,
  {
    corpusId,
    idempotencyKey,
    signal,
    onProgress,
  }: {
    corpusId: string;
    idempotencyKey: string;
    signal?: AbortSignal;
    /** The share of the file sent, 0 to 1. */
    onProgress?: (sent: number) => void;
  },
): Promise<AudioUploadResult> {
  const problem = audioFileProblem(file);
  if (problem) return Promise.reject(new AudioUploadError(problem, 415, false));
  const params = new URLSearchParams({ mode: "ingest", corpus_id: corpusId, idempotency_key: idempotencyKey });
  if (file.name) params.set("filename", file.name);
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("POST", `/demo/uploads/audio?${params}`);
    xhr.setRequestHeader("Content-Type", inferAudioType(file));
    xhr.responseType = "text";
    xhr.timeout = 180_000;
    xhr.upload.onprogress = (event) => {
      if (event.lengthComputable && event.total > 0) onProgress?.(Math.min(1, event.loaded / event.total));
    };
    const abort = () => xhr.abort();
    signal?.addEventListener("abort", abort, { once: true });
    const settle = () => signal?.removeEventListener("abort", abort);
    xhr.onabort = () => {
      settle();
      reject(signal?.reason ?? new DOMException("Aborted", "AbortError"));
    };
    xhr.onerror = () => {
      settle();
      reject(new AudioUploadError("Connexion interrompue. Réessayez dans un instant.", 503, true));
    };
    xhr.ontimeout = () => {
      settle();
      reject(new AudioUploadError("L’envoi a pris trop de temps. Réessayez.", 503, true));
    };
    xhr.onload = () => {
      settle();
      let data: Record<string, unknown> = {};
      try {
        data = JSON.parse(xhr.responseText || "{}") as Record<string, unknown>;
      } catch {
        data = {};
      }
      if (xhr.status < 200 || xhr.status >= 300) {
        if (data.code === "demo_corpus_changed") location.reload();
        reject(
          new AudioUploadError(
            typeof data.message === "string" && data.message ? data.message : "L’envoi du fichier audio a échoué.",
            xhr.status,
            data.retryable === true,
          ),
        );
        return;
      }
      if (!data.receipt || typeof data.receipt !== "object") {
        reject(new AudioUploadError("Réponse du serveur incomplète.", 502, false));
        return;
      }
      resolve(data as unknown as AudioUploadResult);
    };
    if (signal?.aborted) {
      abort();
      return;
    }
    xhr.send(file);
  });
}
