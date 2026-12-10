import { memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, type CSSProperties } from "react";
import { Sparkle } from "@phosphor-icons/react";
import { loadRecord } from "../../lib/recordCache";
import { APIError } from "../../lib/search";
import { partContentUrl } from "../../lib/explore";
import { formatImageDate, formatScore, thumbnailUrlOf, type ImageItem } from "../../lib/images";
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

/** What a tile draws, worked out once per photo and corpus names rather than on every render of the grid. */
export interface PhotoTileInfo {
  shape: number;
  score: string;
  corpus: string;
  meta: string;
  thumbnail: string;
}

export function photoTileInfo(
  item: ImageItem,
  corpusName: (id: string) => string,
  thumbnailOf: (item: ImageItem) => string,
): PhotoTileInfo {
  return {
    shape: shapeOf(item),
    score: formatScore(item.score),
    corpus: item.corpus_id ? corpusName(item.corpus_id) : "",
    meta: [item.source || corpusName(item.corpus_id), formatImageDate(item.created_at)].filter(Boolean).join(" · "),
    thumbnail: thumbnailOf(item),
  };
}

const proxyThumbnailOf = (item: ImageItem) =>
  partContentUrl(item.record_id, item.version_id, item.media.part_key, "thumbnail");
const thumbnailOf = (item: ImageItem) => thumbnailUrlOf(item, proxyThumbnailOf(item));

/** Reading a photo's record ahead waits this long on a tile, so sweeping across the grid reads nothing. */
const WARM_DELAY_MS = 80;

/**
 * The gallery (Explorer's Images mode): justified rows where each photo
 * keeps its own shape, a click opens it in the viewer, and the overlay
 * names its corpus and score and offers "Similaires". A labelled list
 * inside the page's gallery region, not a landmark of its own.
 *
 * Each tile is memoized and its handlers are stable, so a new page of
 * results, or a parent's redraw, redraws only the tiles that changed.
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
  // The latest callbacks, read when a tile calls them: the tiles' handlers never change.
  const latest = useRef({ onOpen, onSimilar, onUnauthorized });
  useLayoutEffect(() => {
    latest.current = { onOpen, onSimilar, onUnauthorized };
  });
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const cancelWarm = useCallback(() => clearTimeout(timer.current), []);
  const warm = useCallback((item: ImageItem) => {
    clearTimeout(timer.current);
    if ((navigator as Navigator & { connection?: { saveData?: boolean } }).connection?.saveData) return;
    timer.current = setTimeout(() => {
      void loadRecord(item.record_id, item.version_id).catch((error) => {
        if (error instanceof APIError && error.status === 401) latest.current.onUnauthorized();
      });
    }, WARM_DELAY_MS);
  }, []);
  useEffect(() => () => clearTimeout(timer.current), [items]);
  const open = useCallback((index: number) => latest.current.onOpen(index), []);
  const similar = useCallback((item: ImageItem, blobId: string) => latest.current.onSimilar(item, blobId), []);
  const tiles = useMemo(() => items.map((item) => photoTileInfo(item, corpusName, thumbnailOf)), [items, corpusName]);

  return (
    <ul className="photo-grid" role="list" aria-label={label}>
      {items.map((item, index) => {
        const tile = tiles[index];
        return (
          <PhotoTile
            key={item.record_id}
            item={item}
            index={index}
            shape={tile.shape}
            score={tile.score}
            corpus={tile.corpus}
            meta={tile.meta}
            thumbnail={tile.thumbnail}
            onOpen={open}
            onSimilar={similar}
            onWarm={warm}
            onCancelWarm={cancelWarm}
          />
        );
      })}
    </ul>
  );
}

/** One photo: redrawn only when its own photo, place or labels change. */
const PhotoTile = memo(function PhotoTile({
  item,
  index,
  shape,
  score,
  corpus,
  meta,
  thumbnail,
  onOpen,
  onSimilar,
  onWarm,
  onCancelWarm,
}: {
  item: ImageItem;
  index: number;
  shape: number;
  score: string;
  corpus: string;
  meta: string;
  thumbnail: string;
  onOpen: (index: number) => void;
  onSimilar: (item: ImageItem, blobId: string) => void;
  onWarm: (item: ImageItem) => void;
  onCancelWarm: () => void;
}) {
  const blobId = item.media.blob_id;
  return (
    <li className="photo-card" style={{ "--shape": shape } as CSSProperties}>
      <button
        type="button"
        className="photo-open"
        aria-haspopup="dialog"
        onClick={() => onOpen(index)}
        onPointerEnter={() => onWarm(item)}
        onPointerLeave={onCancelWarm}
        onFocus={() => onWarm(item)}
        onBlur={onCancelWarm}
        aria-label={`Ouvrir l’image : ${item.headline}`}
      >
        <img
          src={thumbnail}
          alt={item.headline}
          width={item.media.width}
          height={item.media.height}
          loading={index < 6 ? "eager" : "lazy"}
          fetchPriority={index < 4 ? "high" : undefined}
          decoding="async"
          onError={(event) => {
            const img = event.currentTarget;
            if (img.dataset.fallback) return;
            const proxy = proxyThumbnailOf(item);
            if (thumbnail !== proxy) {
              img.dataset.fallback = "true";
              img.src = proxy;
            }
          }}
        />
      </button>
      <div className="photo-overlay">
        <span className="photo-tags">
          {corpus && <span className="photo-tag">{corpus}</span>}
          {score && (
            <span className="photo-tag photo-score" title="Score de similarité">
              {score}
            </span>
          )}
        </span>
        {blobId && (
          <button
            type="button"
            className="photo-similar"
            onClick={() => onSimilar(item, blobId)}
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
        {meta && <span className="photo-meta">{meta}</span>}
      </p>
    </li>
  );
});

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
