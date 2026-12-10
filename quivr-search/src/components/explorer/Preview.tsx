import { memo, useEffect, useMemo, useRef, useState } from "react";
import { ArrowSquareOut, CaretDown } from "@phosphor-icons/react";
import { APIError } from "../../lib/search";
import {
  changeSummary,
  countLabel,
  fieldValues,
  filenameFrom,
  imageFactRows,
  imageMetadataOf,
  imagePartOf,
  partContentUrl,
  textsOf,
  valueLabel,
  wordCount,
  type ExploreItem,
  type VersionDetail,
} from "../../lib/explore";
import { loadRecord, loadVersion, peekRecord } from "../../lib/recordCache";
import { Notice } from "../ui";
import { ImagePreview } from "./ImagePreview";
import { dateOf, dayLabel, timeLabel } from "./WireList";

// The history shows this many Versions, the newest.
const MAX_VERSIONS = 10;

export const PREVIEW_DETAIL_DELAY_MS = 150;

type ScheduleDetail = (run: () => void, delay: number) => () => void;

const scheduleTimeout: ScheduleDetail = (run, delay) => {
  const timer = setTimeout(run, delay);
  return () => clearTimeout(timer);
};

export function schedulePreviewDetail(
  start: () => void,
  {
    hasItem,
    cached,
    delayMs = PREVIEW_DETAIL_DELAY_MS,
    schedule = scheduleTimeout,
  }: {
    hasItem: boolean;
    cached: boolean;
    delayMs?: number;
    schedule?: ScheduleDetail;
  },
) {
  if (!hasItem || cached || delayMs <= 0) {
    start();
    return () => {};
  }
  let cancelled = false;
  const cancelTimer = schedule(() => {
    if (!cancelled) start();
  }, delayMs);
  return () => {
    cancelled = true;
    cancelTimer();
  };
}

/**
 * The preview panel (THE-1204, THE-1211): the selected document read
 * without leaving the list. Its language, date and whether it was
 * corrected; its headline and lede; a few fields; its Versions on a line,
 * with changes read as they are needed. The row supplies an immediate
 * preview while the full document loads.
 */
export const Preview = memo(function Preview({
  id,
  item,
  onOpen,
  onUnauthorized,
}: {
  id: string;
  item?: ExploreItem;
  onOpen: (id: string) => void;
  onUnauthorized: () => void;
}) {
  const expectedVersion = item?.version_id;
  const [detail, setDetail] = useState(() => peekRecord(id, expectedVersion));
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  const [source, setSource] = useState(false);

  // Another document starts from what the cache holds for it, never from the
  // last one's: a document read a moment ago shows at once, without a flicker.
  const [shownFor, setShownFor] = useState({ id, expectedVersion });
  if (shownFor.id !== id || shownFor.expectedVersion !== expectedVersion) {
    setShownFor({ id, expectedVersion });
    setDetail(peekRecord(id, expectedVersion));
    setSource(false);
  }

  const hasInlineItem = item !== undefined;
  useEffect(() => {
    let active = true;
    const controller = new AbortController();
    setError("");
    const cancel = schedulePreviewDetail(
      () => {
        loadRecord(id, expectedVersion, controller.signal)
          .then((data) => {
            if (active) setDetail(data);
          })
          .catch((e) => {
            if (!active || controller.signal.aborted) return;
            if (e instanceof APIError && e.status === 401) return onUnauthorized();
            setError(e instanceof APIError ? e.message : "Ce document ne s’affiche pas.");
          });
      },
      { hasItem: hasInlineItem, cached: peekRecord(id, expectedVersion) !== undefined },
    );
    return () => {
      active = false;
      cancel();
      controller.abort();
    };
  }, [id, expectedVersion, attempt, onUnauthorized, hasInlineItem]);

  const version = detail?.version;
  const contents = useMemo(() => version && textsOf(version), [version]);
  const imageMeta = useMemo(() => imageMetadataOf(version), [version]);
  const words = useMemo(() => version ? wordCount(version) : 0, [version]);
  // The corpus's fields by name, indexed once per document rather than
  // scanned for every value read.
  const corpus = detail?.corpus;
  const fields = useMemo(() => {
    const byName = new Map<string, NonNullable<typeof corpus>["common"][number]>();
    if (!corpus) return byName;
    // The first field of a name wins, the common ones before the corpus's own.
    for (const f of [...corpus.common, ...corpus.own]) if (!byName.has(f.name)) byName.set(f.name, f);
    return byName;
  }, [corpus]);

  if (error)
    return (
      <Notice title="Ce document ne s’affiche pas." onRetry={() => setAttempt((n) => n + 1)}>
        {error}
      </Notice>
    );
  if (!detail)
    return item ? <InitialPreview item={item} onOpen={onOpen} /> : <PreviewSkeleton />;

  const { record, blobs } = detail;
  if (!version || !contents)
    return <p className="facets-note">Ce document n’a plus de version lisible.</p>;
  const versions = detail.versions.slice(0, MAX_VERSIONS);
  const values = (name: string) => {
    const f = fields.get(name);
    return f ? fieldValues(version, f) : [];
  };
  const { title, texts, captions, metadata } = contents;
  const imagePart = imagePartOf(version);
  const rawCaption = captions[0]?.text.trim() || imageMeta?.caption?.trim();
  const headline =
    title ||
    imageMeta?.headline ||
    imageMeta?.title ||
    rawCaption?.split("\n")[0] ||
    texts[0]?.text.trim().split("\n")[0] ||
    filenameFrom(record.source.record_key) ||
    "Sans titre";
  const captionBody =
    rawCaption && !title && !imageMeta?.headline && !imageMeta?.title
      ? rawCaption.split(/\n+/).slice(1).join(" ").trim()
      : rawCaption;
  const lede =
    captionBody ||
    (title || imageMeta?.headline || imageMeta?.title || rawCaption ? texts[0]?.text : texts[1]?.text)?.trim() ||
    (!imageMeta ? metadata[0]?.text.trim() : undefined);
  const language = String(values("metadata.language")[0] || "");
  const at = String(values("metadata.published_at")[0] || imageMeta?.captured_at || version.accepted_at || "");
  const corrected = detail.versions.length > 1;
  const list = (name: string) => values(name).map((v) => valueLabel(v, undefined, name)).join(", ");
  const rows = [
    ["Lieu", list("metadata.place")],
    ["Pays", list("metadata.country")],
    ["Sujets", list("metadata.subjects")],
    ["Source", list("metadata.source")],
    ...(words > 0 ? [["Mots", countLabel(words)]] : []),
  ].filter(([, v]) => v);
  const exifRows = imageMeta ? imageFactRows(imageMeta) : [];
  const xml = blobs.some((b) => /xml/i.test(b.media_type));
  // A Version's time, with its day when it is not the document's.
  const when = (iso: string) => (
    <>
      {dayLabel(iso) !== dayLabel(at) && `${dayLabel(iso)} `}
      <span className="preview-time">{timeLabel(iso)}</span>
    </>
  );

  return (
    <article className="preview" aria-labelledby="preview-title">
      <p className="preview-meta">
        {language && <span className="wire-lang">{language.slice(0, 3).toUpperCase()}</span>}
        {at && (
          <time dateTime={at}>
            {dayLabel(at)} <span className="preview-time">{timeLabel(at)}</span>
          </time>
        )}
        {corrected && <span className="preview-corrected">corrigée</span>}
        {record.withdrawn && <span className="record-withdrawn">Retiré</span>}
      </p>
      <h2 id="preview-title" dir="auto">
        {headline}
      </h2>
      {imagePart && (
        <ImagePreview
          key={`${record.record_id}:${version.version_id}:${imagePart.key}`}
          compact
          recordId={record.record_id}
          versionId={version.version_id}
          partKey={imagePart.key}
          alt={headline}
          width={imageMeta?.width}
          height={imageMeta?.height}
          format={imageMeta?.format}
        />
      )}
      {lede && (
        <p className="preview-lede" dir="auto">
          {lede}
        </p>
      )}
      {exifRows.length > 0 && (
        <section className="preview-exif" aria-labelledby="preview-exif-title">
          <h3 id="preview-exif-title">EXIF / IPTC</h3>
          <dl className="preview-fields preview-exif-fields">
            {exifRows.map(([label, value]) => (
              <div key={label}>
                <dt>{label}</dt>
                <dd dir="auto">{value}</dd>
              </div>
            ))}
          </dl>
        </section>
      )}
      {rows.length > 0 && (
        <dl className="preview-fields">
          {rows.map(([label, value]) => (
            <div key={label}>
              <dt>{label}</dt>
              <dd dir="auto">{value}</dd>
            </div>
          ))}
        </dl>
      )}
      <section className="preview-versions" aria-labelledby="preview-versions-title">
        <h3 id="preview-versions-title">
          Versions <span className="preview-count">{detail.versions.length}</span>
        </h3>
        <ol>
          {versions.map((v, i) => {
            const before = versions[i + 1];
            const n = detail.versions.length - i;
            return (
              <li key={`${v.version_id}:${before?.version_id || ""}`} data-current={i === 0 || undefined}>
                <span className="preview-version-n">v{n}</span>
                {v.accepted_at && <time dateTime={v.accepted_at}>{when(v.accepted_at)}</time>}
                <span className="preview-version-change">
                  {!before && n === 1 ? (
                    "première version"
                  ) : !before ? (
                    "versions plus anciennes non lues"
                  ) : (
                    <VersionChange
                      id={id}
                      versionId={v.version_id}
                      previousId={before.version_id}
                      current={version}
                      latest={i === 0}
                      onUnauthorized={onUnauthorized}
                    />
                  )}
                </span>
              </li>
            );
          })}
        </ol>
      </section>
      <div className="preview-actions">
        <button type="button" className="button preview-open" onClick={() => onOpen(id)}>
          Ouvrir <ArrowSquareOut size={14} aria-hidden="true" />
        </button>
        <button
          type="button"
          className="preview-source-toggle"
          aria-expanded={source}
          aria-controls={source ? "preview-source" : undefined}
          onClick={() => setSource((open) => !open)}
        >
          {xml ? "Source XML" : "Source brute"}
          <CaretDown size={12} aria-hidden="true" />
        </button>
      </div>
      {source && (
        <section id="preview-source" className="preview-source" aria-label={xml ? "Source XML" : "Source brute"}>
          <p className="facets-note">Ce que Quivr garde de la source : ses extensions, sa provenance et ses parties d’origine.</p>
          <pre>{rawSource(version)}</pre>
        </section>
      )}
    </article>
  );
});

/** What Quivr keeps of a Version's source, as JSON: built only once it is asked for. */
function rawSource(version: VersionDetail) {
  const sourceParts = version.manifest.parts.filter((p) => p.role === "source_html" || p.content.kind === "blob");
  return JSON.stringify(
    {
      extensions: version.extensions || {},
      provenance: version.provenance || {},
      ...(sourceParts.length ? { source_parts: sourceParts } : {}),
    },
    null,
    2,
  );
}

function InitialPreview({ item, onOpen }: { item: ExploreItem; onOpen: (id: string) => void }) {
  const at = dateOf(item);
  const language = String(item.metadata["metadata.language"]?.[0] || "");
  const rows = [
    ["Lieu", "metadata.place"],
    ["Pays", "metadata.country"],
    ["Sujets", "metadata.subjects"],
    ["Source", "metadata.source"],
  ].flatMap(([label, field]) => {
    const values = item.metadata[field];
    return values?.length ? [[label, values.map((value) => valueLabel(value, undefined, field)).join(", ")]] : [];
  });
  const headline = item.title || "Sans titre";
  return (
    <article className="preview" aria-labelledby="preview-title" aria-busy="true">
      <p className="preview-meta">
        {language && <span className="wire-lang">{language.slice(0, 3).toUpperCase()}</span>}
        {at && <time dateTime={at}>{dayLabel(at)} <span className="preview-time">{timeLabel(at)}</span></time>}
        {(item.version || 1) > 1 && <span className="preview-corrected">corrigée</span>}
      </p>
      <h2 id="preview-title" dir="auto">{headline}</h2>
      {item.media?.part_key && item.version_id && (
        <div className="explorer-image" data-compact>
          <div className="explorer-image-trigger" style={{ aspectRatio: item.media.width && item.media.height ? String(Math.max(0.75, Math.min(2.2, item.media.width / item.media.height))) : "3 / 2" }}>
            <img
              src={partContentUrl(item.record_id, item.version_id, item.media.part_key, "thumbnail")}
              alt={headline}
              width={item.media.width}
              height={item.media.height}
              decoding="async"
            />
          </div>
        </div>
      )}
      {item.excerpt && <p className="preview-lede" dir="auto">{item.excerpt}</p>}
      {rows.length > 0 && (
        <dl className="preview-fields">
          {rows.map(([label, value]) => <div key={label}><dt>{label}</dt><dd dir="auto">{value}</dd></div>)}
        </dl>
      )}
      <div className="preview-actions">
        <button type="button" className="button preview-open" onClick={() => onOpen(item.record_id)}>
          Ouvrir <ArrowSquareOut size={14} aria-hidden="true" />
        </button>
      </div>
    </article>
  );
}

function VersionChange({
  id,
  versionId,
  previousId,
  current,
  latest,
  onUnauthorized,
}: {
  id: string;
  versionId: string;
  previousId: string;
  current: VersionDetail;
  latest: boolean;
  onUnauthorized: () => void;
}) {
  const placeholder = useRef<HTMLSpanElement>(null);
  const [requested, setRequested] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [pair, setPair] = useState<[VersionDetail, VersionDetail]>();
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    const target = placeholder.current;
    if (!latest || requested || !target) return;
    const observer = new IntersectionObserver(([entry]) => {
      if (entry.isIntersecting) setRequested(true);
    });
    observer.observe(target);
    return () => observer.disconnect();
  }, [latest, requested]);

  useEffect(() => {
    if (!requested) return;
    let active = true;
    setFailed(false);
    Promise.all([
      loadVersion(id, previousId),
      versionId === current.version_id ? Promise.resolve(current) : loadVersion(id, versionId),
    ]).then((result) => {
      if (active) setPair(result);
    }).catch((e) => {
      if (!active) return;
      if (e instanceof APIError && e.status === 401) return onUnauthorized();
      setFailed(true);
    });
    return () => { active = false; };
  }, [id, previousId, versionId, current, requested, attempt, onUnauthorized]);

  const changes = useMemo(() => pair && changeSummary(...pair), [pair]);
  if (changes !== undefined) return changes;
  if (failed)
    return (
      <>
        changements illisibles pour l’instant{" "}
        <button type="button" className="link-button" onClick={() => setAttempt((n) => n + 1)}>
          Réessayer
        </button>
      </>
    );
  if (!latest && !requested)
    return (
      <button type="button" className="link-button" onClick={() => setRequested(true)}>
        Voir les changements
      </button>
    );
  return <span ref={placeholder}>…</span>;
}


/** The panel's shape while the first document is read. */
function PreviewSkeleton() {
  return (
    <div className="preview preview-skeleton">
      <p role="status" className="visually-hidden">
        Chargement de l’aperçu…
      </p>
      <div aria-hidden="true">
        <span className="skeleton-bar" style={{ width: "40%" }} />
        <span className="skeleton-bar skeleton-title" style={{ width: "92%" }} />
        <span className="skeleton-bar skeleton-title" style={{ width: "70%" }} />
        <span className="skeleton-bar skeleton-soft" style={{ width: "96%" }} />
        <span className="skeleton-bar skeleton-soft" style={{ width: "88%" }} />
        <span className="skeleton-bar skeleton-soft" style={{ width: "60%" }} />
      </div>
    </div>
  );
}
