import { memo, useEffect, useMemo, useRef } from "react";
import { Play, Waveform } from "@phosphor-icons/react";
import { clock, formatLabel, languageLabel, speakerCountLabel, spokenClock } from "../../lib/audio";
import type { ExploreItem } from "../../lib/explore";
import { loadVersion } from "../../lib/recordCache";
import { tokenize } from "../../lib/search";
import { Highlight } from "../Highlight";
import { dateOf, dayLabel } from "../explorer/WireList";
import "./audio.css";

/**
 * The Explorer's audio results: one card per recording with its format,
 * duration, language and speaker count, the transcript words a search matched, highlighted,
 * and where they are spoken. The play button and the timestamp chip open the
 * player at the matched passage; the title opens the document. Resting on a
 * card, or focusing it, reads its Version ahead, so the player opens on the
 * whole transcript; leaving it within 80 ms, by pointer or by Tab, reads nothing.
 */
export const AudioResults = memo(function AudioResults({
  items,
  query,
  playing,
  corpusOf,
  onPlay,
  onOpen,
}: {
  items: ExploreItem[];
  query: string;
  /** The recording open in the player, marked on its card. */
  playing: string | null;
  corpusOf: (item: ExploreItem) => string;
  onPlay: (item: ExploreItem, startMs: number) => void;
  onOpen: (id: string) => void;
}) {
  const terms = useMemo(() => tokenize(query), [query]);
  return (
    <ul className="audio-results" aria-label="Enregistrements">
      {items.map((item) => (
        <li key={item.record_id}>
          <AudioCard
            item={item}
            terms={terms}
            active={playing === item.record_id}
            corpus={corpusOf(item)}
            onPlay={onPlay}
            onOpen={onOpen}
          />
        </li>
      ))}
    </ul>
  );
});

function AudioCard({
  item,
  terms,
  active,
  corpus,
  onPlay,
  onOpen,
}: {
  item: ExploreItem;
  terms: string[];
  active: boolean;
  corpus: string;
  onPlay: (item: ExploreItem, startMs: number) => void;
  onOpen: (id: string) => void;
}) {
  const audio = item.audio;
  const match = audio?.match;
  const start = match?.start_ms ?? 0;
  const title = item.title || "Enregistrement sans titre";
  const excerpt = match?.text || item.excerpt;
  const duration = audio?.duration_ms;
  const date = dateOf(item);
  const meta = [
    audio ? formatLabel(audio.media_type) : "",
    languageLabel(audio?.language),
    date ? dayLabel(date) : "",
    corpus,
  ].filter(Boolean);
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const cancelWarm = () => clearTimeout(timer.current);
  const warm = () => {
    cancelWarm();
    if (!audio || !item.version_id) return;
    if ((navigator as Navigator & { connection?: { saveData?: boolean } }).connection?.saveData) return;
    // Shared with the player: one read, cached, whichever asks first.
    timer.current = setTimeout(() => {
      void loadVersion(item.record_id, item.version_id).catch(() => {});
    }, 80);
  };
  useEffect(() => () => clearTimeout(timer.current), [item]);
  const position = match && duration ? Math.min(100, (match.start_ms / duration) * 100) : undefined;
  const span = match && duration ? Math.min(100 - (position ?? 0), ((match.end_ms - match.start_ms) / duration) * 100) : 0;

  return (
    <article
      className="audio-card"
      data-active={active || undefined}
      aria-labelledby={`audio-${item.record_id}`}
      onPointerEnter={warm}
      onPointerLeave={cancelWarm}
      onFocus={warm}
      // Tabbing past a card stops its read; moving between its own buttons keeps it.
      onBlur={(event) => {
        if (!event.currentTarget.contains(event.relatedTarget as Node | null)) cancelWarm();
      }}
    >
      <button
        type="button"
        className="audio-card-play"
        aria-label={match ? `Écouter « ${title} » à partir de ${spokenClock(start)}` : `Écouter « ${title} »`}
        onClick={() => onPlay(item, start)}
      >
        <Play size={18} weight="fill" aria-hidden="true" />
      </button>
      <div className="audio-card-body">
        <p className="audio-card-meta">
          <span className="audio-badge">
            <Waveform size={13} weight="bold" aria-hidden="true" />
            Audio
          </span>
          {duration ? (
            <span className="audio-card-duration" aria-label={`Durée ${spokenClock(duration)}`}>
              {clock(duration)}
            </span>
          ) : null}
          {audio?.speakers ? <span className="audio-card-speakers">{speakerCountLabel(audio.speakers)}</span> : null}
          {meta.length > 0 && <span className="audio-card-facts">{meta.join(" · ")}</span>}
        </p>
        <h3 className="audio-card-title" id={`audio-${item.record_id}`}>
          <button type="button" className="audio-card-open" onClick={() => onOpen(item.record_id)}>
            <Highlight text={title} terms={terms} />
          </button>
        </h3>
        {excerpt && (
          <p className="audio-card-excerpt">
            <Highlight text={excerpt} terms={terms} />
          </p>
        )}
        {(match || position !== undefined) && (
          <div className="audio-card-foot">
            {match && (
              <button
                type="button"
                className="audio-jump"
                aria-label={`Aller à ${spokenClock(match.start_ms)} et écouter`}
                onClick={() => onPlay(item, match.start_ms)}
              >
                <Play size={11} weight="fill" aria-hidden="true" />
                Aller à {clock(match.start_ms)}
              </button>
            )}
            {position !== undefined && (
              <span className="audio-card-map" aria-hidden="true">
                <span style={{ left: `${position}%`, width: `max(3px, ${span}%)` }} />
              </span>
            )}
          </div>
        )}
      </div>
    </article>
  );
}

/** Rows of grey while the recordings load. */
export function AudioSkeleton({ count = 4 }: { count?: number }) {
  return (
    <div className="audio-results audio-skeleton" aria-hidden="true">
      {Array.from({ length: count }, (_, i) => (
        <div key={i} className="audio-card">
          <span className="audio-card-play" />
          <div className="audio-card-body">
            <span className="audio-skeleton-line" style={{ width: "28%" }} />
            <span className="audio-skeleton-line" style={{ width: "62%" }} />
            <span className="audio-skeleton-line" style={{ width: "88%" }} />
          </div>
        </div>
      ))}
    </div>
  );
}
