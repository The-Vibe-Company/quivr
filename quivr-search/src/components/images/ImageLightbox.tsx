import { useEffect, useRef, useState } from "react";
import {
  ArrowLeft,
  ArrowRight,
  ArrowSquareOut,
  Compass,
  Sparkle,
  X,
} from "@phosphor-icons/react";
import {
  commonMetadataFactRows,
  commonMetadataOf,
  countLabel,
  fetchRecordDetail,
  imageFactRows,
  imageMetadataOf,
  imagePartOf,
  partContentUrl,
  textsOf,
  type RecordDetail,
} from "../../lib/explore";
import {
  formatImageDate,
  formatScore,
  type ImageItem,
} from "../../lib/images";
import { APIError } from "../../lib/search";
import "../../images.css";

export function ImageLightbox({
  items,
  index,
  corpusName,
  onIndex,
  onClose,
  onSimilar,
  onExplore,
  onUnauthorized,
}: {
  items: ImageItem[];
  index: number;
  corpusName: (id: string) => string;
  onIndex: (next: number) => void;
  onClose: () => void;
  onSimilar: (item: ImageItem, blobId: string) => void;
  onExplore: (recordId: string, corpusId: string) => void;
  onUnauthorized: () => void;
}) {
  const item = items[index];
  const dialogRef = useRef<HTMLDialogElement>(null);
  const cacheRef = useRef(new Map<string, RecordDetail>());
  const [stage, setStage] = useState<"preview" | "thumbnail" | "failed">("preview");
  const [detail, setDetail] = useState<RecordDetail | null>(null);
  const [loadingDetail, setLoadingDetail] = useState(false);

  const hasPrev = index > 0;
  const hasNext = index < items.length - 1;

  // Open native top-layer dialog once on mount and restore focus on close.
  useEffect(() => {
    const opener =
      document.activeElement instanceof HTMLElement
        ? document.activeElement
        : null;
    const dialog = dialogRef.current!;
    dialog.showModal();
    const prior = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      if (dialog.open) dialog.close();
      document.body.style.overflow = prior;
      opener?.focus();
    };
  }, []);

  // Keyboard navigation: Escape closes, ArrowLeft/ArrowRight moves prev/next.
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        event.preventDefault();
        onClose();
      } else if (event.key === "ArrowLeft" && hasPrev) {
        event.preventDefault();
        onIndex(index - 1);
      } else if (event.key === "ArrowRight" && hasNext) {
        event.preventDefault();
        onIndex(index + 1);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [hasPrev, hasNext, index, onClose, onIndex]);

  // Reset preview fallback stage when navigating to another image.
  const mediaKey = item
    ? `${item.record_id}:${item.version_id}:${item.media.part_key}`
    : "";
  useEffect(() => {
    setStage("preview");
  }, [mediaKey]);

  // Lazily fetch full record detail (EXIF/IPTC facts) with local cache.
  useEffect(() => {
    if (!item) return;
    const cached = cacheRef.current.get(item.record_id);
    if (cached) {
      setDetail(cached);
      setLoadingDetail(false);
      return;
    }
    const controller = new AbortController();
    setDetail(null);
    setLoadingDetail(true);
    fetchRecordDetail(item.record_id, controller.signal)
      .then((res) => {
        if (controller.signal.aborted) return;
        cacheRef.current.set(item.record_id, res);
        setDetail(res);
        setLoadingDetail(false);
      })
      .catch((error) => {
        if (controller.signal.aborted) return;
        if (error instanceof APIError && error.status === 401) {
          onUnauthorized();
          return;
        }
        setLoadingDetail(false);
      });
    return () => controller.abort();
  }, [item, onUnauthorized]);

  if (!item) return null;

  const originalUrl = partContentUrl(
    item.record_id,
    item.version_id,
    item.media.part_key,
    "original",
  );
  const stageUrl =
    stage === "failed"
      ? undefined
      : partContentUrl(
          item.record_id,
          item.version_id,
          item.media.part_key,
          stage,
        );

  const contents = detail?.version ? textsOf(detail.version) : null;
  const meta = imageMetadataOf(detail?.version);
  const commonMeta = commonMetadataOf(detail?.version);
  const fullCaption =
    contents?.captions
      .map((part) => part.text.trim())
      .filter(Boolean)
      .join("\n\n") ||
    meta?.caption?.trim() ||
    item.caption;
  const headline =
    contents?.title || meta?.headline || meta?.title || item.headline;
  const caption = fullCaption && fullCaption !== headline ? fullCaption : "";
  const sourceText =
    meta?.credit || meta?.source || commonMeta?.source || item.source;

  const factRows: [string, string][] = [];
  const factIndex = new Map<string, number>();
  const addFact = (label: string, value: string) => {
    const trimmed = value.trim();
    if (!trimmed) return;
    const existingAt = factIndex.get(label);
    if (existingAt === undefined) {
      factIndex.set(label, factRows.length);
      factRows.push([label, trimmed]);
      return;
    }
    const existing = factRows[existingAt][1];
    if (existing.toLowerCase() === trimmed.toLowerCase()) return;
    const seen = new Set(
      existing
        .split(",")
        .map((part) => part.trim().toLowerCase())
        .filter(Boolean),
    );
    const extras = trimmed
      .split(",")
      .map((part) => part.trim())
      .filter((part) => part && !seen.has(part.toLowerCase()));
    if (extras.length) {
      factRows[existingAt] = [label, `${existing}, ${extras.join(", ")}`];
    }
  };
  if (meta) {
    for (const [label, value] of imageFactRows(meta, { includeKeywords: true })) {
      addFact(label, value);
    }
  }
  if (!factIndex.has("Dimensions") && item.media.width && item.media.height) {
    addFact(
      "Dimensions",
      `${countLabel(item.media.width)} × ${countLabel(item.media.height)} px`,
    );
  }
  if (!factIndex.has("Format") && item.media.media_type) {
    addFact(
      "Format",
      item.media.media_type.replace(/^image\//i, "").toUpperCase(),
    );
  }
  if (commonMeta) {
    for (const [label, value] of commonMetadataFactRows(commonMeta)) {
      addFact(label, value);
    }
  }

  const resolvedBlobId =
    item.media.blob_id || imagePartOf(detail?.version)?.content.blob_id || "";
  const scoreText = formatScore(item.score);
  const dateText = formatImageDate(
    meta?.captured_at || commonMeta?.published_at || item.created_at,
  );
  const explorerHref = `/?view=explorer&${
    item.corpus_id ? `corpora=${encodeURIComponent(item.corpus_id)}&` : ""
  }record=${encodeURIComponent(item.record_id)}`;

  return (
    <dialog
      ref={dialogRef}
      className="img-lightbox"
      aria-label={headline || "Aperçu de l’image"}
      onCancel={(event) => {
        event.preventDefault();
        onClose();
      }}
      onClick={(event) => {
        if (event.target === dialogRef.current) onClose();
      }}
    >
      <div className="img-lightbox-frame">
        <header className="img-lightbox-head">
          <div className="img-lightbox-counter">
            <span>
              {index + 1} / {items.length}
            </span>
            {item.corpus_id && (
              <span className="img-pill">{corpusName(item.corpus_id)}</span>
            )}
            {scoreText && (
              <span className="img-pill img-pill-accent">{scoreText}</span>
            )}
          </div>
          <button
            type="button"
            className="icon-button"
            onClick={onClose}
            aria-label="Fermer la visionneuse"
          >
            <X size={20} aria-hidden="true" />
          </button>
        </header>

        <div className="img-lightbox-body">
          <div className="img-lightbox-stage">
            <button
              type="button"
              className="img-lightbox-nav img-lightbox-prev"
              onClick={() => onIndex(index - 1)}
              disabled={!hasPrev}
              aria-label="Image précédente"
            >
              <ArrowLeft size={20} aria-hidden="true" />
            </button>

            {stageUrl ? (
              <img
                key={mediaKey + ":" + stage}
                src={stageUrl}
                alt={headline}
                width={item.media.width}
                height={item.media.height}
                decoding="async"
                onError={() =>
                  setStage((current) =>
                    current === "preview" ? "thumbnail" : "failed",
                  )
                }
              />
            ) : (
              <div className="img-lightbox-fallback">
                <span>Aperçu indisponible</span>
                <a
                  href={originalUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="button"
                >
                  Ouvrir l’original{" "}
                  <ArrowSquareOut size={15} aria-hidden="true" />
                </a>
              </div>
            )}

            <button
              type="button"
              className="img-lightbox-nav img-lightbox-next"
              onClick={() => onIndex(index + 1)}
              disabled={!hasNext}
              aria-label="Image suivante"
            >
              <ArrowRight size={20} aria-hidden="true" />
            </button>
          </div>

          <aside className="img-lightbox-aside">
            <div className="img-lightbox-meta">
              <h2>{headline}</h2>
              {caption && (
                <p className="img-lightbox-caption">{caption}</p>
              )}
              {(sourceText || dateText) && (
                <p className="img-lightbox-byline">
                  {[sourceText, dateText].filter(Boolean).join(" · ")}
                </p>
              )}
            </div>

            <div className="img-lightbox-actions">
              {resolvedBlobId && (
                <button
                  type="button"
                  className="button primary"
                  onClick={() => onSimilar(item, resolvedBlobId)}
                >
                  <Sparkle size={16} aria-hidden="true" />
                  Similaires
                </button>
              )}
              <a
                href={originalUrl}
                target="_blank"
                rel="noopener noreferrer"
                className="button"
              >
                Ouvrir l’original{" "}
                <ArrowSquareOut size={15} aria-hidden="true" />
              </a>
              <a
                href={explorerHref}
                className="button"
                onClick={(event) => {
                  if (
                    event.metaKey ||
                    event.ctrlKey ||
                    event.shiftKey ||
                    event.button !== 0
                  )
                    return;
                  event.preventDefault();
                  onClose();
                  onExplore(item.record_id, item.corpus_id);
                }}
              >
                <Compass size={16} aria-hidden="true" />
                Ouvrir la fiche
              </a>
            </div>

            <section
              className="img-lightbox-facts"
              aria-label="EXIF / IPTC"
            >
              <h3>Métadonnées &amp; EXIF / IPTC</h3>
              {loadingDetail && !factRows.length ? (
                <p className="img-lightbox-note">
                  Chargement des métadonnées…
                </p>
              ) : factRows.length ? (
                <dl className="img-facts">
                  {factRows.map(([label, value]) => (
                    <div key={label} className="img-fact-row">
                      <dt>{label}</dt>
                      <dd>{value}</dd>
                    </div>
                  ))}
                </dl>
              ) : (
                <p className="img-lightbox-note">
                  Aucune métadonnée EXIF/IPTC détaillée sur cette image.
                </p>
              )}
            </section>
          </aside>
        </div>
      </div>
    </dialog>
  );
}
