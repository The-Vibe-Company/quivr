import { useEffect, useRef, type CSSProperties } from "react";
import { Sparkle } from "@phosphor-icons/react";
import { loadRecord } from "../../lib/recordCache";
import { APIError } from "../../lib/search";
import { partContentUrl } from "../../lib/explore";
import { formatImageDate, formatScore, type ImageItem } from "../../lib/images";
import "../../images.css";

// Panoramas and tall portraits are cropped to these shapes, never beyond.
const WIDEST = 2.2;
const TALLEST = 0.6;

/** A photo's shape, width over height, within the gallery's bounds. */
export function shapeOf(item: Pick<ImageItem, "media">) {
  const { width, height } = item.media;
  const ratio = width && height ? width / height : 4 / 3;
  return Math.min(WIDEST, Math.max(TALLEST, ratio));
}

/**
 * The gallery (Explorer's Images mode): justified rows where each photo
 * keeps its own shape, a click opens it in the viewer, and the overlay
 * names its corpus and score and offers "Similaires". A labelled list
 * inside the page's gallery region, not a landmark of its own.
 */
export function PhotoGrid({
  items,
  label,
  corpusName,
  onOpen,
  onSimilar,
  onUnauthorized,
}: {
  items: ImageItem[];
  label: string;
  corpusName: (id: string) => string;
  onOpen: (index: number) => void;
  onSimilar: (item: ImageItem, blobId: string) => void;
  onUnauthorized: () => void;
}) {
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const cancelWarm = () => clearTimeout(timer.current);
  const warm = (item: ImageItem) => {
    cancelWarm();
    if ((navigator as Navigator & { connection?: { saveData?: boolean } }).connection?.saveData) return;
    timer.current = setTimeout(() => {
      void loadRecord(item.record_id, item.version_id).catch((error) => {
        if (error instanceof APIError && error.status === 401) onUnauthorized();
      });
    }, 80);
  };
  useEffect(() => () => clearTimeout(timer.current), [items]);

  return (
    <ul className="photo-grid" role="list" aria-label={label}>
      {items.map((item, index) => {
        const shape = shapeOf(item);
        const score = formatScore(item.score);
        const meta = [item.source || corpusName(item.corpus_id), formatImageDate(item.created_at)].filter(Boolean);
        return (
          <li
            key={item.record_id}
            className="photo-card"
            style={{ "--shape": shape } as CSSProperties}
          >
            <button
              type="button"
              className="photo-open"
              onClick={() => onOpen(index)}
              onPointerEnter={() => warm(item)}
              onPointerLeave={cancelWarm}
              onFocus={() => warm(item)}
              onBlur={cancelWarm}
              aria-label={`Ouvrir l’image : ${item.headline}`}
            >
              <img
                src={partContentUrl(item.record_id, item.version_id, item.media.part_key, "thumbnail")}
                alt={item.headline}
                width={item.media.width}
                height={item.media.height}
                loading={index < 6 ? "eager" : "lazy"}
                fetchPriority={index < 4 ? "high" : undefined}
                decoding="async"
              />
            </button>
            <div className="photo-overlay">
              <span className="photo-tags">
                {item.corpus_id && <span className="photo-tag">{corpusName(item.corpus_id)}</span>}
                {score && (
                  <span className="photo-tag photo-score" title="Score de similarité">
                    {score}
                  </span>
                )}
              </span>
              {item.media.blob_id && (
                <button
                  type="button"
                  className="photo-similar"
                  onClick={() => onSimilar(item, item.media.blob_id!)}
                  aria-label={`Trouver des images similaires à ${item.headline}`}
                >
                  <Sparkle size={13} aria-hidden="true" />
                  Similaires
                </button>
              )}
            </div>
            <p className="photo-caption">
              <span className="photo-title" dir="auto">
                {item.headline}
              </span>
              {meta.length > 0 && <span className="photo-meta">{meta.join(" · ")}</span>}
            </p>
          </li>
        );
      })}
    </ul>
  );
}

/** Photo-shaped placeholders while the first results load; the label is announced once. */
export function PhotoSkeleton({ count = 10 }: { count?: number }) {
  return (
    <div className="photo-grid" aria-busy="true">
      <p role="status" className="visually-hidden">
        Chargement des images…
      </p>
      {Array.from({ length: count }, (_, i) => {
        const shape = [1.5, 0.75, 1.33, 1, 1.78, 0.8][i % 6];
        return (
          <div
            key={i}
            className="photo-card photo-skeleton"
            aria-hidden="true"
            style={{ "--shape": shape } as CSSProperties}
          >
            <span className="photo-open" />
          </div>
        );
      })}
    </div>
  );
}
