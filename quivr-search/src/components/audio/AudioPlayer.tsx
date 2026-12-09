import {
  memo,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useReducer,
  useRef,
  useState,
  useSyncExternalStore,
  type CSSProperties,
  type KeyboardEvent,
} from "react";
import {
  ArrowClockwise,
  ArrowCounterClockwise,
  ArrowSquareOut,
  CircleNotch,
  Pause,
  Play,
  SpeakerHigh,
  SpeakerLow,
  SpeakerX,
  Waveform,
} from "@phosphor-icons/react";
import {
  activeSegment,
  clock,
  formatLabel,
  languageLabel,
  SPEEDS,
  speedLabel,
  SPEAKER_TONES,
  speakerLabel,
  speakerTone,
  spokenClock,
  transcriptOf,
  type AudioInfo,
  type Transcript,
} from "../../lib/audio";
import { partContentUrl } from "../../lib/explore";
import { loadVersion, peekVersion } from "../../lib/recordCache";
import { APIError, tokenize } from "../../lib/search";
import { Dialog } from "../Dialog";
import { Highlight } from "../Highlight";
import { Notice } from "../ui";
import {
  clampSeek,
  KEY_SKIP_MS,
  keyTarget,
  PAGE_SKIP_MS,
  playerKeyAction,
  scrubPosition,
  transcriptRows,
  visibleRows,
} from "./playerControls";
import "./audio.css";

// The buttons skip 10 s; the arrow keys step 5 s (KEY_SKIP_MS).
const SKIP_MS = 10_000;
// A reader scrolling the transcript keeps their place this long before it follows the playback again.
const FOLLOW_PAUSE_MS = 5_000;

type Status = "loading" | "ready" | "buffering" | "error";

/**
 * The playback position, outside React state: it moves ten times a second, so
 * only the leaves that draw it (the bar, the time) subscribe to every move;
 * the transcript subscribes to the segment playing, which changes every few seconds.
 */
interface PlaybackClock {
  get: () => number;
  set: (ms: number) => void;
  subscribe: (listener: () => void) => () => void;
}

function playbackClock(startMs: number): PlaybackClock {
  let now = startMs;
  const listeners = new Set<() => void>();
  return {
    get: () => now,
    set: (ms) => {
      if (ms === now) return;
      now = ms;
      for (const listener of listeners) listener();
    },
    subscribe: (listener) => {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
  };
}

const usePlaybackTime = (playback: PlaybackClock) => useSyncExternalStore(playback.subscribe, playback.get, playback.get);

export interface AudioTrack {
  record_id: string;
  version_id: string;
  title: string;
  audio: AudioInfo;
}

/**
 * The seekable audio player (THE-32683): the original audio streams from the
 * facade's part content route, which forwards each `Range` the browser asks
 * for and answers 206, so a seek reads the bytes from there on, never the
 * whole file. A scrub bar shows what is played and buffered, where speech
 * is (the transcript's segments) and the passage the search matched; the
 * transcript beside it follows the playback and seeks where clicked.
 *
 * Keys, anywhere in the player but its fields: Space (or K) plays or pauses,
 * ← and → step 5 s back and forward; on the scrub bar, ↓ and ↑ step 5 s too,
 * Page Down and Page Up a minute, Home and End go to either end. The buttons
 * skip 10 s.
 */
export function AudioPlayer({
  track,
  startMs = 0,
  query = "",
  onClose,
  onOpenRecord,
  onUnauthorized,
}: {
  track: AudioTrack;
  /** Where to start: a matched passage's start, else the beginning. */
  startMs?: number;
  /** The search, for highlighting the transcript. */
  query?: string;
  onClose: () => void;
  onOpenRecord?: (id: string) => void;
  onUnauthorized: () => void;
}) {
  const { record_id, version_id, audio } = track;
  const media = useRef<HTMLAudioElement>(null);
  const [status, setStatus] = useState<Status>("loading");
  const [errorText, setErrorText] = useState("");
  const [playing, setPlaying] = useState(false);
  const [playback] = useState(() => playbackClock(startMs));
  const [mediaDuration, setMediaDuration] = useState<number | undefined>(undefined);
  const [buffered, setBuffered] = useState<Array<[number, number]>>([]);
  const [rate, setRate] = useState(1);
  const [volume, setVolume] = useState(1);
  const [muted, setMuted] = useState(false);
  // A Version the results card read on hover is drawn at once, with no skeleton.
  const [transcript, setTranscript] = useState<Transcript | null | undefined>(() => {
    const cached = peekVersion(record_id, version_id);
    return cached ? transcriptOf(cached.extensions) : undefined;
  });
  const seeded = useRef(transcript !== undefined);
  const [transcriptError, setTranscriptError] = useState("");
  const [transcriptAttempt, setTranscriptAttempt] = useState(0);
  // The speaker whose turns the transcript shows alone, if one was picked.
  const [only, setOnly] = useState<string | null>(null);
  // Where playback resumes after the source is reloaded.
  const resumeAt = useRef(startMs);
  const src = partContentUrl(record_id, version_id, audio.part_key, "original");
  const terms = useMemo(() => tokenize(query), [query]);
  const match = audio.match;
  const duration = mediaDuration ?? transcript?.duration_ms ?? audio.duration_ms;

  // The transcript, from the Version's audio-transcribe extension.
  useEffect(() => {
    if (seeded.current) {
      seeded.current = false;
      return;
    }
    let live = true;
    setTranscript(undefined);
    setTranscriptError("");
    setOnly(null);
    loadVersion(record_id, version_id)
      .then((version) => {
        if (live) setTranscript(transcriptOf(version.extensions));
      })
      .catch((error: unknown) => {
        if (!live) return;
        if (error instanceof APIError && error.status === 401) return onUnauthorized();
        setTranscriptError(error instanceof APIError ? error.message : "La transcription ne s’affiche pas.");
      });
    return () => {
      live = false;
    };
  }, [record_id, version_id, transcriptAttempt, onUnauthorized]);

  // The media element's events drive the player's state. Attached before the
  // browser runs another task, so no event of a fast load is missed.
  useLayoutEffect(() => {
    const element = media.current;
    if (!element) return;
    let frame = 0;
    // Every frame reads the position; the player redraws when it moved 100 ms,
    // less than a pixel of the bar for most recordings.
    let drawn = Number.NaN;
    const tick = () => {
      const at = element.currentTime * 1000;
      if (!(Math.abs(at - drawn) < 100)) {
        drawn = at;
        playback.set(at);
      }
      frame = requestAnimationFrame(tick);
    };
    const readBuffered = () => {
      const ranges: Array<[number, number]> = [];
      for (let i = 0; i < element.buffered.length; i++)
        ranges.push([element.buffered.start(i) * 1000, element.buffered.end(i) * 1000]);
      setBuffered(ranges);
    };
    const readDuration = () => {
      if (Number.isFinite(element.duration) && element.duration > 0) setMediaDuration(element.duration * 1000);
    };
    const handlers: Record<string, () => void> = {
      loadedmetadata: () => {
        readDuration();
        // The browser reads the bytes at the start point by a Range request.
        if (resumeAt.current > 0) element.currentTime = resumeAt.current / 1000;
        setStatus("ready");
        element.play().catch(() => setPlaying(false));
      },
      durationchange: readDuration,
      canplay: () => setStatus((s) => (s === "error" ? s : "ready")),
      playing: () => {
        setStatus("ready");
        setPlaying(true);
        cancelAnimationFrame(frame);
        frame = requestAnimationFrame(tick);
      },
      pause: () => {
        setPlaying(false);
        cancelAnimationFrame(frame);
        playback.set(element.currentTime * 1000);
      },
      ended: () => {
        setPlaying(false);
        cancelAnimationFrame(frame);
      },
      waiting: () => setStatus((s) => (s === "error" ? s : "buffering")),
      seeking: () => setStatus((s) => (s === "error" ? s : "buffering")),
      seeked: () => {
        playback.set(element.currentTime * 1000);
        setStatus((s) => (s === "error" ? s : "ready"));
      },
      timeupdate: () => {
        if (element.paused) playback.set(element.currentTime * 1000);
      },
      progress: readBuffered,
      ratechange: () => setRate(element.playbackRate),
      volumechange: () => {
        setVolume(element.volume);
        setMuted(element.muted);
      },
      error: () => {
        cancelAnimationFrame(frame);
        setPlaying(false);
        setStatus("error");
        const code = element.error?.code;
        setErrorText(
          code === 4
            ? "Ce fichier audio ne peut pas être lu : format non pris en charge par ce navigateur, ou contenu indisponible."
            : code === 3
              ? "Ce fichier audio n’a pas pu être décodé."
              : "La lecture a été interrompue. Vérifiez la connexion et réessayez.",
        );
      },
    };
    for (const [name, handler] of Object.entries(handlers)) element.addEventListener(name, handler);
    if (element.error) handlers.error();
    else if (element.readyState >= HTMLMediaElement.HAVE_METADATA) handlers.loadedmetadata();
    return () => {
      cancelAnimationFrame(frame);
      for (const [name, handler] of Object.entries(handlers)) element.removeEventListener(name, handler);
    };
  }, [playback]);

  const seek = useCallback(
    (ms: number) => {
      const element = media.current;
      if (!element) return;
      const to = clampSeek(ms, duration);
      resumeAt.current = to;
      playback.set(to);
      // Before the metadata the start point waits for loadedmetadata.
      if (element.readyState >= HTMLMediaElement.HAVE_METADATA) element.currentTime = to / 1000;
    },
    [duration, playback],
  );
  const toggle = useCallback(() => {
    const element = media.current;
    if (!element || status === "error") return;
    if (element.paused) element.play().catch(() => setPlaying(false));
    else element.pause();
  }, [status]);
  // Before the metadata, currentTime stays 0: repeated skips add up on the start point instead.
  const skip = useCallback(
    (delta: number) => {
      const element = media.current;
      const from =
        element && element.readyState >= HTMLMediaElement.HAVE_METADATA ? element.currentTime * 1000 : resumeAt.current;
      seek(from + delta);
    },
    [seek],
  );
  const playFrom = useCallback(
    (ms: number) => {
      seek(ms);
      media.current?.play().catch(() => setPlaying(false));
    },
    [seek],
  );
  const retry = () => {
    const element = media.current;
    if (!element) return;
    resumeAt.current = playback.get();
    setStatus("loading");
    setErrorText("");
    element.load();
  };
  const retryTranscript = useCallback(() => setTranscriptAttempt((n) => n + 1), []);

  // A focused button keeps its own Space (the play button, focused on opening, plays and pauses).
  // Text fields, selects and editable content keep their own keys.
  const keys = useCallback(
    (event: KeyboardEvent<HTMLDivElement>) => {
      if (event.defaultPrevented) return;
      const action = playerKeyAction({
        key: event.key,
        altKey: event.altKey,
        ctrlKey: event.ctrlKey,
        metaKey: event.metaKey,
        ...keyTarget(event.target),
      });
      if (!action) return;
      event.preventDefault();
      if (action.kind === "toggle") toggle();
      else skip(action.deltaMs);
    },
    [toggle, skip],
  );

  const language = transcript?.language || audio.language;
  const meta = useMemo(
    () => [formatLabel(audio.media_type), duration ? clock(duration) : "", languageLabel(language)].filter(Boolean),
    [audio.media_type, duration, language],
  );

  return (
    <Dialog title="Lecture audio" label={`Lecture audio : ${track.title}`} closeLabel="Fermer le lecteur" onClose={onClose} wide>
      <div className="audio-player" onKeyDown={keys} aria-keyshortcuts="Space K ArrowLeft ArrowRight">
        <header className="audio-player-head">
          <span className="audio-badge">
            <Waveform size={14} weight="bold" aria-hidden="true" />
            Audio
          </span>
          <span className="audio-meta">{meta.join(" · ")}</span>
          {onOpenRecord && (
            <button type="button" className="link-button audio-open" onClick={() => onOpenRecord(record_id)}>
              Ouvrir le document
              <ArrowSquareOut size={14} aria-hidden="true" />
            </button>
          )}
        </header>
        <h2 className="audio-player-title">{track.title}</h2>
        {/* preload="metadata": the browser reads the header, then only the ranges played or sought. */}
        <audio ref={media} src={src} preload="metadata" />
        <Scrubber
          playback={playback}
          duration={duration}
          buffered={buffered}
          match={match}
          speech={transcript?.segments}
          speakers={transcript?.speakers}
          only={only}
          disabled={status === "error"}
          onSeek={seek}
        />
        <div className="audio-controls">
          <div className="audio-transport">
            <button
              type="button"
              className="audio-skip"
              aria-label="Reculer de 10 secondes"
              title="Reculer de 10 s (← : 5 s)"
              disabled={status === "error"}
              onClick={() => skip(-SKIP_MS)}
            >
              <ArrowCounterClockwise size={18} aria-hidden="true" />
              <span aria-hidden="true">10</span>
            </button>
            <button
              type="button"
              className="audio-play"
              data-autofocus
              aria-label={playing ? "Mettre en pause" : "Lire"}
              title={playing ? "Pause (Espace)" : "Lire (Espace)"}
              aria-keyshortcuts="Space K"
              disabled={status === "error"}
              data-busy={status === "loading" || status === "buffering" || undefined}
              onClick={toggle}
            >
              {playing ? <Pause size={22} weight="fill" aria-hidden="true" /> : <Play size={22} weight="fill" aria-hidden="true" />}
              <CircleNotch size={46} className="audio-play-ring" aria-hidden="true" />
            </button>
            <button
              type="button"
              className="audio-skip"
              aria-label="Avancer de 10 secondes"
              title="Avancer de 10 s (→ : 5 s)"
              disabled={status === "error"}
              onClick={() => skip(SKIP_MS)}
            >
              <ArrowClockwise size={18} aria-hidden="true" />
              <span aria-hidden="true">10</span>
            </button>
          </div>
          <p className="audio-time" aria-hidden="true">
            <PlaybackTime playback={playback} />
            <span className="audio-time-sep">/</span>
            <span>{duration ? clock(duration) : "--:--"}</span>
          </p>
          <div className="audio-settings">
            <label className="audio-speed">
              <span className="visually-hidden">Vitesse de lecture</span>
              <select
                value={rate}
                onChange={(event) => {
                  const next = Number(event.target.value);
                  if (media.current) media.current.playbackRate = next;
                  setRate(next);
                }}
              >
                {SPEEDS.map((speed) => (
                  <option key={speed} value={speed}>
                    {speedLabel(speed)}
                  </option>
                ))}
              </select>
            </label>
            <button
              type="button"
              className="audio-mute"
              aria-label={muted || volume === 0 ? "Réactiver le son" : "Couper le son"}
              aria-pressed={muted}
              onClick={() => {
                if (media.current) media.current.muted = !media.current.muted;
              }}
            >
              {muted || volume === 0 ? (
                <SpeakerX size={18} aria-hidden="true" />
              ) : volume < 0.5 ? (
                <SpeakerLow size={18} aria-hidden="true" />
              ) : (
                <SpeakerHigh size={18} aria-hidden="true" />
              )}
            </button>
            <input
              type="range"
              className="audio-volume"
              aria-label="Volume"
              min={0}
              max={1}
              step={0.05}
              value={muted ? 0 : volume}
              style={{ "--fill": `${(muted ? 0 : volume) * 100}%` } as CSSProperties}
              onChange={(event) => {
                const element = media.current;
                if (!element) return;
                element.volume = Number(event.target.value);
                element.muted = element.volume === 0;
              }}
            />
          </div>
        </div>
        <p className="audio-status" role="status" aria-live="polite">
          {status === "loading" ? "Chargement de l’audio…" : status === "buffering" ? "Mise en mémoire tampon…" : ""}
        </p>
        {status === "error" && (
          <Notice title="Lecture impossible." onRetry={retry}>
            {errorText}
          </Notice>
        )}
        <TranscriptPanel
          transcript={transcript}
          error={transcriptError}
          onRetry={retryTranscript}
          playback={playback}
          match={match}
          terms={terms}
          only={only}
          onOnly={setOnly}
          onSeek={playFrom}
        />
      </div>
    </Dialog>
  );
}

/** The time played, redrawn with the clock: a leaf, so the clock redraws nothing else. */
function PlaybackTime({ playback }: { playback: PlaybackClock }) {
  return <span>{clock(usePlaybackTime(playback))}</span>;
}

/**
 * The scrub bar: a slider over the whole duration. A press seeks at once;
 * a drag previews where it will land and seeks on release, so dragging does
 * not send a Range request per pixel. Pointer moves are drawn at most once a
 * frame, against the bar's box read when the pointer comes in.
 */
function Scrubber({
  playback,
  duration,
  buffered,
  match,
  speech,
  speakers,
  only,
  disabled,
  onSeek,
}: {
  playback: PlaybackClock;
  duration?: number;
  buffered: Array<[number, number]>;
  match?: { start_ms: number; end_ms: number };
  speech?: Transcript["segments"];
  speakers?: string[];
  only: string | null;
  disabled: boolean;
  onSeek: (ms: number) => void;
}) {
  const now = usePlaybackTime(playback);
  const bar = useRef<HTMLDivElement>(null);
  const [drag, setDrag] = useState<number | null>(null);
  const [hover, setHover] = useState<number | null>(null);
  const known = !!duration && duration > 0;
  const total = known ? duration : 1;
  const pct = (ms: number) => `${Math.max(0, Math.min(100, (ms / total) * 100))}%`;
  // The bar's box, read once per gesture rather than on every move (a layout read each time).
  const box = useRef<DOMRect | null>(null);
  const measure = () => (box.current = bar.current!.getBoundingClientRect());
  const at = (clientX: number) => scrubPosition(clientX, box.current ?? measure(), total);
  // The pointer's last position, drawn on the next frame: one redraw per frame, however fast it moves.
  const pending = useRef<{ x: number; dragging: boolean } | null>(null);
  const frame = useRef(0);
  useEffect(() => () => cancelAnimationFrame(frame.current), []);
  const flush = () => {
    frame.current = 0;
    const move = pending.current;
    pending.current = null;
    if (!move) return;
    const ms = at(move.x);
    setHover(ms);
    if (move.dragging) setDrag(ms);
  };
  const lastSeek = useRef<number | null>(null);
  const seekTo = (ms: number) => {
    if (lastSeek.current === ms) return;
    lastSeek.current = ms;
    onSeek(ms);
  };
  const shown = drag ?? now;
  const keys = (event: KeyboardEvent<HTMLDivElement>) => {
    if (!known) return;
    const step =
      event.key === "PageUp"
        ? PAGE_SKIP_MS
        : event.key === "PageDown"
          ? -PAGE_SKIP_MS
          : event.key === "ArrowUp"
            ? KEY_SKIP_MS
            : event.key === "ArrowDown"
              ? -KEY_SKIP_MS
              : 0;
    if (event.key === "Home") onSeek(0);
    else if (event.key === "End") onSeek(total);
    else if (step) onSeek(now + step);
    else return;
    event.preventDefault();
  };
  return (
    <div className="audio-scrub">
      <div
        ref={bar}
        className="audio-track"
        role="slider"
        tabIndex={disabled ? -1 : 0}
        aria-label="Position de lecture"
        aria-valuemin={0}
        aria-valuemax={known ? Math.round(total / 1000) : undefined}
        aria-valuenow={Math.round(shown / 1000)}
        aria-valuetext={known ? `${spokenClock(shown)} sur ${spokenClock(total)}` : spokenClock(shown)}
        aria-disabled={disabled || !known || undefined}
        data-dragging={drag !== null || undefined}
        onKeyDown={keys}
        onPointerEnter={() => {
          box.current = null;
        }}
        onPointerDown={(event) => {
          if (disabled || !known || event.button !== 0) return;
          event.currentTarget.setPointerCapture(event.pointerId);
          measure();
          lastSeek.current = null;
          const ms = at(event.clientX);
          setDrag(ms);
          seekTo(ms);
        }}
        onPointerMove={(event) => {
          if (!known) return;
          pending.current = { x: event.clientX, dragging: drag !== null };
          if (!frame.current) frame.current = requestAnimationFrame(flush);
        }}
        onPointerUp={(event) => {
          if (drag === null) return;
          cancelAnimationFrame(frame.current);
          frame.current = 0;
          pending.current = null;
          seekTo(at(event.clientX));
          setDrag(null);
        }}
        onPointerCancel={() => {
          pending.current = null;
          setDrag(null);
        }}
        onPointerLeave={() => {
          cancelAnimationFrame(frame.current);
          frame.current = 0;
          pending.current = null;
          box.current = null;
          setHover(null);
        }}
      >
        <span className="audio-track-rail" aria-hidden="true">
          {known &&
            buffered.map(([from, to]) => (
              <span key={from} className="audio-track-buffered" style={{ left: pct(from), width: `calc(${pct(to)} - ${pct(from)})` }} />
            ))}
          {known && speech && <SpeechMap speech={speech} total={total} speakers={speakers} only={only} />}
          <span className="audio-track-played" style={{ width: known ? pct(shown) : "0%" }} />
          {known && match && (
            <span
              className="audio-track-match"
              title={`Passage trouvé : ${clock(match.start_ms)} – ${clock(match.end_ms)}`}
              style={{ left: pct(match.start_ms), width: `max(4px, calc(${pct(match.end_ms)} - ${pct(match.start_ms)}))` }}
            />
          )}
        </span>
        {known && <span className="audio-track-thumb" aria-hidden="true" style={{ left: pct(shown) }} />}
        {known && hover !== null && (
          <span className="audio-track-hover" aria-hidden="true" style={{ left: pct(drag ?? hover) }}>
            {clock(drag ?? hover)}
          </span>
        )}
      </div>
      {known && match && (
        <p className="audio-scrub-legend" aria-hidden="true">
          <span className="audio-legend-swatch" /> Passage trouvé · {clock(match.start_ms)} – {clock(match.end_ms)}
        </p>
      )}
    </div>
  );
}

/**
 * Where speech is, as the transcript times it: drawn once per transcript, not
 * on every frame. With one speaker picked, their turns take their colour.
 */
const SpeechMap = memo(function SpeechMap({
  speech,
  total,
  speakers = [],
  only,
}: {
  speech: Transcript["segments"];
  total: number;
  speakers?: string[];
  only: string | null;
}) {
  const pct = (ms: number) => `${Math.max(0, Math.min(100, (ms / total) * 100))}%`;
  return (
    <>
      {speech.map((s) => (
        <span
          key={`${s.start_ms}-${s.end_ms}`}
          className="audio-track-speech"
          data-tone={only !== null && s.speaker === only ? speakerTone(speakers, only) : undefined}
          style={{ left: pct(s.start_ms), width: `calc(${pct(s.end_ms)} - ${pct(s.start_ms)})` }}
        />
      ))}
    </>
  );
});

/**
 * The transcript, segment by segment: the one playing lit and kept in view,
 * each a seek to its start. Redrawn when the segment playing changes, not
 * with every move of the clock.
 */
const TranscriptPanel = memo(function TranscriptPanel({
  transcript,
  error,
  onRetry,
  playback,
  match,
  terms,
  only,
  onOnly,
  onSeek,
}: {
  transcript: Transcript | null | undefined;
  error: string;
  onRetry: () => void;
  playback: PlaybackClock;
  match?: { start_ms: number; end_ms: number };
  terms: string[];
  /** The speaker whose turns are shown alone, or every turn. */
  only: string | null;
  onOnly: (speaker: string | null) => void;
  onSeek: (ms: number) => void;
}) {
  const list = useRef<HTMLOListElement>(null);
  const [followAfter, setFollowAfter] = useState(0);
  const segments = transcript?.segments ?? NO_SEGMENTS;
  const activeAt = useCallback(() => activeSegment(segments, playback.get()), [segments, playback]);
  const active = useSyncExternalStore(playback.subscribe, activeAt, activeAt);
  // The speakers who take a turn, in the transcript's order: a filter for each once there are two.
  const speakers = transcript?.speakers ?? NO_SPEAKERS;
  // Each row's tone, turn and match, once per transcript; the filter, once per speaker picked.
  const rows = useMemo(() => transcriptRows(segments, speakers, match), [segments, speakers, match]);
  const listed = useMemo(() => visibleRows(rows, segments, only), [rows, segments, only]);
  const shown = listed.length;
  // Whether the segment playing is listed: a speaker filter may hide it while playback goes on.
  const activeShown = active >= 0 && (only === null || segments[active].speaker === only);
  const following = Date.now() >= followAfter;
  // The panel no longer redraws with the clock: it wakes itself when the pause ends, to offer to follow no more.
  const [, wake] = useReducer((n: number) => n + 1, 0);
  useEffect(() => {
    const left = followAfter - Date.now();
    if (left <= 0) return;
    const timer = setTimeout(wake, left + 1);
    return () => clearTimeout(timer);
  }, [followAfter]);
  const hold = () => setFollowAfter(Date.now() + FOLLOW_PAUSE_MS);
  const filter = (speaker: string | null) => {
    onOnly(speaker);
    setFollowAfter(0);
  };
  const pick = useCallback(
    (ms: number) => {
      setFollowAfter(0);
      onSeek(ms);
    },
    [onSeek],
  );

  useEffect(() => {
    const box = list.current;
    if (!box || active < 0 || Date.now() < followAfter) return;
    const row = box.querySelector<HTMLElement>(`[data-index="${active}"]`);
    if (!row) return;
    const top = row.offsetTop - box.offsetTop;
    if (top < box.scrollTop + 8 || top + row.offsetHeight > box.scrollTop + box.clientHeight - 8) {
      const reduce = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
      box.scrollTo({ top: Math.max(0, top - box.clientHeight / 3), behavior: reduce ? "auto" : "smooth" });
    }
  }, [active, followAfter, only]);

  // A new filter shows the segment playing if it lists it (above), else the first turn listed.
  useEffect(() => {
    if (!activeShown) list.current?.scrollTo({ top: 0 });
    // Only when the filter changes, not as playback moves on.
  }, [only]);

  return (
    <section className="audio-transcript" aria-label="Transcription">
      <header className="audio-transcript-head">
        <h3>Transcription</h3>
        {segments.length > 0 && (
          <span className="audio-transcript-count">
            {only === null ? "" : `${shown} sur `}
            {segments.length} segment{segments.length > 1 ? "s" : ""}
          </span>
        )}
        {!following && activeShown && (
          <button type="button" className="link-button" onClick={() => setFollowAfter(0)}>
            Suivre la lecture
          </button>
        )}
      </header>
      {!error && speakers.length >= 2 && (
        <div className="audio-speakers" role="group" aria-label="Filtrer par intervenant">
          <button type="button" aria-pressed={only === null} onClick={() => filter(null)}>
            Tous les intervenants
          </button>
          {speakers.map((speaker, tone) => (
            <button
              key={speaker}
              type="button"
              data-tone={tone % SPEAKER_TONES}
              aria-pressed={only === speaker}
              title={speakerLabel(speaker)}
              onClick={() => filter(only === speaker ? null : speaker)}
            >
              <span className="audio-speaker-dot" aria-hidden="true" />
              <span className="audio-speaker-name">{speakerLabel(speaker)}</span>
            </button>
          ))}
        </div>
      )}
      {error ? (
        <Notice title="La transcription ne s’affiche pas." onRetry={onRetry}>
          {error}
        </Notice>
      ) : transcript === undefined ? (
        <div className="audio-transcript-skeleton" aria-hidden="true">
          <span />
          <span />
          <span />
        </div>
      ) : segments.length === 0 ? (
        <p className="audio-transcript-empty">Aucune transcription horodatée pour cet enregistrement.</p>
      ) : (
        <ol className="audio-transcript-list" ref={list} onWheel={hold} onTouchMove={hold}>
          {listed.map((row) => (
            <TranscriptRow
              key={`${segments[row.index].start_ms}-${row.index}`}
              segment={segments[row.index]}
              index={row.index}
              tone={row.tone}
              turn={row.turn}
              active={row.index === active}
              matched={row.matched}
              terms={terms}
              onPick={pick}
            />
          ))}
        </ol>
      )}
    </section>
  );
});

const NO_SEGMENTS: Transcript["segments"] = [];
const NO_SPEAKERS: string[] = [];

/** One segment: redrawn only when it starts or stops playing, not on every frame. */
const TranscriptRow = memo(function TranscriptRow({
  segment,
  index,
  tone,
  turn,
  active,
  matched,
  terms,
  onPick,
}: {
  segment: Transcript["segments"][number];
  index: number;
  /** The speaker's colour, when the transcript names who speaks. */
  tone: number;
  /** Whether a new speaker takes the floor here: their pill opens the turn. */
  turn: boolean;
  active: boolean;
  matched: boolean;
  terms: string[];
  onPick: (ms: number) => void;
}) {
  return (
    <li>
      <button
        type="button"
        data-index={index}
        aria-current={active ? "true" : undefined}
        data-match={matched || undefined}
        aria-label={`${spokenClock(segment.start_ms)} : ${segment.speaker ? `${speakerLabel(segment.speaker)}, ` : ""}${segment.text}`}
        onClick={() => onPick(segment.start_ms)}
      >
        <span className="audio-transcript-time">{clock(segment.start_ms)}</span>
        <span className="audio-transcript-text">
          {turn && segment.speaker && (
            <span className="audio-speaker" data-tone={tone} title={speakerLabel(segment.speaker)}>
              <span className="audio-speaker-dot" aria-hidden="true" />
              <span className="audio-speaker-name">{speakerLabel(segment.speaker)}</span>
            </span>
          )}
          <Highlight text={segment.text} terms={terms} />
        </span>
      </button>
    </li>
  );
});
