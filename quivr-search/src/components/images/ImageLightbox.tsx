import { useEffect, useMemo, useRef, useState } from "react";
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
  imageFactRows,
  imageMetadataOf,
  imagePartOf,
  partContentUrl,
  textsOf,
  type VersionDetail,
} from "../../lib/explore";
import {
  formatImageDate,
  formatScore,
  proxyThumbnailUrlOf,
  thumbnailUrlOf,
  type ImageItem,
} from "../../lib/images";
import { loadRecord, loadVersion, peekVersion } from "../../lib/recordCache";
import { APIError } from "../../lib/search";
import { createPrewarmer, neighborIndices, saveData } from "./prewarm";
import "../../images.css";

// Arrow keys held down skip through many images: the neighbors are warmed once the viewer rests.
const PREWARM_DELAY_MS = 120;

const imageUrl = (item: ImageItem, variant: "preview" | "thumbnail" | "original") =>
  partContentUrl(item.record_id, item.version_id, item.media.part_key, variant);

/** The facts beside the image: its EXIF/IPTC rows, then dimensions, format and common metadata, deduplicated by label. */
function factRowsOf(
  item: ImageItem,
  meta: ReturnType<typeof imageMetadataOf>,
  commonMeta: ReturnType<typeof commonMetadataOf>,
): [string, string][] {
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

  return factRows;
}

async function loadImageVersion(recordId: string, versionId: string) {
  const cached = peekVersion(recordId, versionId);
  if (cached) return cached;
  const detail = await loadRecord(recordId, versionId);
  return detail.version?.version_id === versionId ? detail.version : loadVersion(recordId, versionId);
}

function LightboxMedia({ item, headline }: { item: ImageItem; headline: string }) {
  const [preview, setPreview] = useState<"loading" | "ready" | "failed">("loading");
  const [failedUrl, setFailedUrl] = useState<string | null>(null);
  const [failedProxyUrl, setFailedProxyUrl] = useState<string | null>(null);
  const directUrl = thumbnailUrlOf(item);
  const proxyUrl = proxyThumbnailUrlOf(item);
  const usingDirect = directUrl !== proxyUrl && failedUrl !== directUrl;
  const thumbnailSrc = usingDirect ? directUrl : proxyUrl;
  const thumbnailFailed = !usingDirect && failedProxyUrl === proxyUrl;
  if (preview === "failed" && thumbnailFailed) {
    return (
      <div className="img-lightbox-fallback">
        <span>Aperçu indisponible</span>
        <a href={imageUrl(item, "original")} target="_blank" rel="noopener noreferrer" className="button">
          Ouvrir l’original <ArrowSquareOut size={15} aria-hidden="true" />
        </a>
      </div>
    );
  }
  return (
    <div className="img-lightbox-media">
      {preview !== "ready" && !thumbnailFailed && (
        <img
          src={thumbnailSrc}
          alt={headline}
          width={item.media.width}
          height={item.media.height}
          decoding="async"
          onError={() => {
            if (usingDirect) setFailedUrl(directUrl);
            else setFailedProxyUrl(proxyUrl);
          }}
        />
      )}
      {preview !== "failed" && (
        <img
          src={imageUrl(item, "preview")}
          alt={preview === "ready" ? headline : ""}
          width={item.media.width}
          height={item.media.height}
          decoding="async"
          data-loading={preview === "loading" || undefined}
          onLoad={() => setPreview("ready")}
          onError={() => setPreview("failed")}
        />
      )}
    </div>
  );
}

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
  /** Absent, the viewer offers no similar-image search (the Agent's photos). */
  onSimilar?: (item: ImageItem, blobId: string) => void;
  onExplore: (recordId: string, corpusId: string) => void;
  onUnauthorized: () => void;
}) {
  const item = items[index];
  const dialogRef = useRef<HTMLDialogElement>(null);
  const [detail, setDetail] = useState<{ key: string; version?: VersionDetail }>();
  const recordId = item?.record_id;
  const versionId = item?.version_id;
  const detailKey = JSON.stringify([recordId, versionId]);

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
      // Alt+← is the browser's Back, and a field keeps its own arrows.
      if (event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey) return;
      const target = event.target as Element | null;
      if (event.key !== "Escape" && target?.closest?.('input, select, textarea, [contenteditable]:not([contenteditable="false"])')) return;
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

  useEffect(() => {
    if (!recordId || !versionId) return;
    let active = true;
    loadImageVersion(recordId, versionId).then(
      (version) => { if (active) setDetail({ key: detailKey, version }); },
      (error) => {
        if (!active) return;
        if (error instanceof APIError && error.status === 401) onUnauthorized();
        else setDetail({ key: detailKey });
      },
    );
    return () => { active = false; };
  }, [recordId, versionId, detailKey, onUnauthorized]);

  // The previews either side, warmed once the viewer rests on an image: bounded to
  // the two neighbors, and cancelled when the viewer moves on or closes.
  const [prewarmer] = useState(() => createPrewarmer());
  useEffect(() => () => prewarmer.dispose(), [prewarmer]);
  const neighbors = useMemo(
    () => neighborIndices(index, items.length).map((at) => items[at]),
    [items, index],
  );
  const shownPreview = item ? imageUrl(item, "preview") : "";
  useEffect(() => {
    if (!neighbors.length || saveData()) return;
    let active = true;
    const timer = setTimeout(() => {
      prewarmer.sync(neighbors.map((neighbor) => imageUrl(neighbor, "preview")), [shownPreview]);
      for (const neighbor of neighbors) {
        void loadImageVersion(neighbor.record_id, neighbor.version_id).catch((error) => {
          if (active && error instanceof APIError && error.status === 401) onUnauthorized();
        });
      }
    }, PREWARM_DELAY_MS);
    return () => {
      active = false;
      clearTimeout(timer);
    };
  }, [neighbors, shownPreview, prewarmer, onUnauthorized]);

  const version = item
    ? detail?.key === detailKey
      ? detail.version
      : peekVersion(item.record_id, item.version_id)
    : undefined;
  const meta = useMemo(() => imageMetadataOf(version), [version]);
  const commonMeta = useMemo(() => commonMetadataOf(version), [version]);
  const contents = useMemo(() => (version ? textsOf(version) : null), [version]);
  const factRows = useMemo(
    () => (item ? factRowsOf(item, meta, commonMeta) : []),
    [item, meta, commonMeta],
  );

  if (!item) return null;

  const originalUrl = imageUrl(item, "original");
  const loadingDetail = !version && detail?.key !== detailKey;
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

  const resolvedBlobId =
    item.media.blob_id || imagePartOf(version)?.content.blob_id || "";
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
            <span aria-hidden="true">
              {index + 1} / {items.length}
            </span>
            <span className="visually-hidden" aria-live="polite" aria-atomic="true">
              Image {index + 1} sur {items.length}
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
            aria-keyshortcuts="Escape"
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
              aria-keyshortcuts="ArrowLeft"
              title="Image précédente (←)"
            >
              <ArrowLeft size={20} aria-hidden="true" />
            </button>

            <LightboxMedia key={originalUrl} item={item} headline={headline} />

            <button
              type="button"
              className="img-lightbox-nav img-lightbox-next"
              onClick={() => onIndex(index + 1)}
              disabled={!hasNext}
              aria-label="Image suivante"
              aria-keyshortcuts="ArrowRight"
              title="Image suivante (→)"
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
              {resolvedBlobId && onSimilar && (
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
