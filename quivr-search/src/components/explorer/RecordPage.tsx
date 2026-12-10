import { useEffect, useEffectEvent, useMemo, useRef, useState } from "react";
import { ArrowLeft } from "@phosphor-icons/react";
import { APIError } from "../../lib/search";
import { fieldLabel } from "../../lib/corpora";
import {
  fetchVersion,
  fieldValues,
  filenameFrom,
  imageFactRows,
  imageMetadataOf,
  imagePartOf,
  sizeLabel,
  textsOf,
  valueLabel,
  type VersionDetail,
} from "../../lib/explore";
import { diffWords, summarize } from "../../lib/diff";
import { formatAbsolute } from "../../lib/connectors";
import { loadRecord, peekRecord, peekVersion, rememberVersion } from "../../lib/recordCache";
import { displayName } from "../../lib/sourceNames";
import { LoadingState, Notice } from "../ui";
import { ImagePreview } from "./ImagePreview";
import { highlightRange } from "../../lib/agent";

/** A passage to mark in a Part's text, by Unicode code points, else by its words. */
export interface RecordHighlight {
  partKey?: string;
  start?: number;
  end?: number;
  quote?: string;
}

const fullText = (version: VersionDetail) => {
  const { title, captions, texts } = textsOf(version);
  return [title, ...captions.map((c) => c.text), ...texts.map((t) => t.text)].filter(Boolean).join("\n\n");
};

/**
 * One document of the Explorer: its text, every metadata field, the
 * Versions the demo read with what changed from one to the next, and what
 * Quivr keeps of its source in a panel that opens on demand.
 */
export function RecordPage({
  id,
  expectedVersion,
  onBack,
  onUnauthorized,
  version: cited,
  highlight,
}: {
  id: string;
  expectedVersion?: string;
  onBack: () => void;
  onUnauthorized: () => void;
  /**
   * The Version to show first, read by its own id: a citation's, which a
   * newer Version of the document must not replace.
   */
  version?: string;
  /** A cited passage in that Version, marked and scrolled to once its text shows. */
  highlight?: RecordHighlight;
}) {
  const [detail, setDetail] = useState(() => peekRecord(id, expectedVersion));
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  // The Version shown, and the ones read to compare, by id.
  const [shown, setShown] = useState<string | null>(cited || detail?.version?.version_id || null);
  const [read, setRead] = useState(() =>
    new Map<string, VersionDetail>(detail?.version ? [[detail.version.version_id, detail.version]] : []),
  );
  // Versions that could not be read, until asked again.
  const [failed, setFailed] = useState<Set<string>>(new Set());
  const [versionAttempt, setVersionAttempt] = useState(0);
  // The raw source JSON stays folded, and is only built once asked for.
  const [rawOpen, setRawOpen] = useState(false);
  const retryVersion = (versionId: string) => {
    setFailed((known) => {
      const next = new Set(known);
      next.delete(versionId);
      return next;
    });
    setVersionAttempt((n) => n + 1);
  };
  const heading = useRef<HTMLHeadingElement>(null);
  // Focus moves to the document's title once it shows, for keyboard and screen readers.
  const loaded = !!detail;
  // A cited passage takes the scroll instead of the title.
  const marking = !!highlight;
  useEffect(() => {
    if (loaded) heading.current?.focus(marking ? { preventScroll: true } : undefined);
  }, [loaded, marking]);
  // Another document starts with its source folded again.
  useEffect(() => {
    setRawOpen(false);
  }, [id]);

  // A response can be ahead of the listing. Only a change in the requested
  // version or an explicit retry should trigger another read.
  const currentDetail = useEffectEvent(() => detail);
  useEffect(() => {
    const detail = currentDetail();
    if (detail && (!expectedVersion || detail.version?.version_id === expectedVersion)) return;
    let active = true;
    setError("");
    loadRecord(id, expectedVersion)
      .then((data) => {
        if (!active) return;
        setDetail(data);
        setShown(cited || data.version?.version_id || null);
        // Added to what was read meanwhile: a cited Version may have arrived first.
        const latest = data.version;
        if (latest) setRead((known) => (known.has(latest.version_id) ? known : new Map(known).set(latest.version_id, latest)));
      })
      .catch((e) => {
        if (!active) return;
        if (e instanceof APIError && e.status === 401) return onUnauthorized();
        setError(e instanceof APIError ? e.message : "Ce document ne s’affiche pas.");
      });
    return () => { active = false; };
  }, [id, expectedVersion, cited, attempt, onUnauthorized]);

  // The Version shown and the one before it, read when not known yet.
  const versions = detail?.versions || [];
  const at = versions.findIndex((v) => v.version_id === shown);
  const before = at >= 0 ? versions[at + 1] : undefined;
  const wanted = useMemo(() => {
    const ids = new Set<string>();
    if (shown) ids.add(shown);
    if (before?.version_id) ids.add(before.version_id);
    return ids;
  }, [shown, before?.version_id]);
  const requests = useRef(new Map<string, AbortController>());
  const versionState = useEffectEvent(() => ({ read, failed }));
  useEffect(() => {
    for (const [versionId, controller] of requests.current)
      if (!wanted.has(versionId)) {
        controller.abort();
        requests.current.delete(versionId);
      }
  }, [wanted]);
  useEffect(() => () => {
    for (const controller of requests.current.values()) controller.abort();
    requests.current.clear();
  }, [id]);
  useEffect(() => {
    const { read, failed } = versionState();
    for (const versionId of wanted) {
      if (read.has(versionId) || failed.has(versionId) || requests.current.has(versionId)) continue;
      const known = peekVersion(id, versionId);
      if (known) {
        setRead((current) => (current.has(known.version_id) ? current : new Map(current).set(known.version_id, known)));
        continue;
      }
      const controller = new AbortController();
      requests.current.set(versionId, controller);
      // This page reads its Version with its own signal rather than through the
      // shared in-flight read, so leaving the page never aborts a fetch that a
      // Preview, Reader or player is also waiting on.
      fetchVersion(id, versionId, controller.signal)
        .then((v) => {
          // A page left (or a session dropped) meanwhile keeps nothing.
          if (controller.signal.aborted) return;
          rememberVersion(id, v);
          setRead((known) => new Map(known).set(v.version_id, v));
        })
        .catch((e) => {
          if (controller.signal.aborted) return;
          if (e instanceof APIError && e.status === 401) return onUnauthorized();
          setFailed((known) => new Set(known).add(versionId));
        })
        .finally(() => {
          if (requests.current.get(versionId) === controller) requests.current.delete(versionId);
        });
    }
  }, [id, wanted, versionAttempt, onUnauthorized]);

  const version = shown ? read.get(shown) : undefined;
  const previous = before ? read.get(before.version_id) : undefined;
  const changes = useMemo(
    () => (version && previous ? diffWords(fullText(previous), fullText(version)) : null),
    [version, previous],
  );
  const shownText = useMemo(() => (version ? textsOf(version) : null), [version]);
  // The cited passage is marked in the cited Version only, in the Part it
  // names, where its code points must still read as its quote.
  const citing = !!highlight && (!cited || shown === cited);
  // The title Part the heading draws (textsOf's own choice: a whitespace-only
  // title Part before it is skipped): a citation may point into it too.
  const titlePart = useMemo(
    () =>
      version?.manifest.parts.find(
        (p): p is typeof p & { content: { kind: "text"; text: string } } =>
          p.key === shownText?.titleKey && p.content.kind === "text",
      ),
    [version, shownText],
  );
  const markedKey = useMemo(() => {
    if (!citing || !highlight || !shownText) return undefined;
    const named = [
      ...(titlePart ? [{ key: titlePart.key, text: titlePart.content.text }] : []),
      ...shownText.texts,
      ...shownText.metadata,
    ].find((t) => t.key === highlight.partKey);
    return named && highlightRange(named.text, highlight) ? named.key : undefined;
  }, [citing, highlight, shownText, titlePart]);
  // Drawn where the named Part is shown, in the heading or the text.
  const marked = (key: string, text: string) => {
    const range = key === markedKey && highlight ? highlightRange(text, highlight) : null;
    return range ? (
      <>
        {range[0]}
        <mark data-citation="">{range[1]}</mark>
        {range[2]}
      </>
    ) : (
      text.trim()
    );
  };
  const passageMissing = citing && !!shownText && !markedKey;
  const article = useRef<HTMLElement>(null);
  // Once both the passage and the page are there, whichever came first.
  useEffect(() => {
    if (markedKey && loaded) article.current?.querySelector("mark[data-citation]")?.scrollIntoView({ block: "center" });
  }, [markedKey, loaded]);
  const imageMeta = useMemo(() => (version ? imageMetadataOf(version) : null), [version]);
  const imagePart = useMemo(() => (version ? imagePartOf(version) : undefined), [version]);
  const exifRows = useMemo(
    () => (imageMeta ? imageFactRows(imageMeta, { includeKeywords: true }) : []),
    [imageMeta],
  );
  const corpusOf = detail?.corpus;
  const fields = useMemo(() => (corpusOf ? [...corpusOf.common, ...corpusOf.own] : []), [corpusOf]);
  const values = useMemo(
    () =>
      version && corpusOf
        ? fields
            .map((field) => ({ field, values: fieldValues(version, field) }))
            .filter((f) => f.values.length)
        : [],
    [version, corpusOf, fields],
  );
  const raw = useMemo(() => {
    if (!version) return undefined;
    const sourceParts = version.manifest.parts.filter(
      (p) => p.role === "source_html" || p.content.kind === "blob",
    );
    return {
      extensions: version.extensions || {},
      provenance: version.provenance || {},
      ...(sourceParts.length ? { source_parts: sourceParts } : {}),
    };
  }, [version]);
  const rawText = useMemo(
    () => (rawOpen && raw ? JSON.stringify(raw, null, 2) : ""),
    [raw, rawOpen],
  );

  const back = (
    <button type="button" className="link-button explorer-back" onClick={onBack}>
      <ArrowLeft size={14} aria-hidden="true" /> Tous les documents
    </button>
  );
  if (error)
    return (
      <div className="record-page">
        {back}
        <Notice title="Ce document ne s’affiche pas." onRetry={() => setAttempt((n) => n + 1)}>
          {error}
        </Notice>
      </div>
    );
  if (!detail)
    return (
      <div className="record-page">
        {back}
        <LoadingState label="Chargement du document…" rows={4} />
      </div>
    );

  const { record, corpus, blobs } = detail;
  const current = detail.version;
  const displayCaptions = shownText?.captions.length
    ? shownText.captions
    : imageMeta?.caption
      ? [{ key: "image-meta-caption", role: "caption", text: imageMeta.caption }]
      : [];
  // A text without a title Part (one added by hand) is titled by its first line.
  const title =
    shownText?.title ||
    imageMeta?.headline ||
    imageMeta?.title ||
    displayCaptions[0]?.text.trim().split("\n")[0] ||
    shownText?.texts[0]?.text.trim().split("\n")[0] ||
    filenameFrom(record.source.record_key) ||
    "Sans titre";
  const bodyMetadata = !imageMeta ? shownText?.metadata || [] : [];
  const hasReadableContent =
    !!imagePart ||
    !!displayCaptions.length ||
    !!shownText?.texts.length ||
    !!bodyMetadata.length;

  return (
    <article ref={article} className="record-page" aria-labelledby="record-title">
      {back}
      <header className="record-head">
        <p className="row-meta">
          <span className="row-corpus">{corpus.name}</span>
          <span className="row-source">{displayName(record.source.namespace)}</span>
          {current?.accepted_at && (
            <time className="row-when" dateTime={current.accepted_at}>
              {formatAbsolute(current.accepted_at)}
            </time>
          )}
          {record.withdrawn && <span className="record-withdrawn">Retiré</span>}
        </p>
        <h2 id="record-title" ref={heading} tabIndex={-1}>
          {titlePart && title === shownText?.title ? marked(titlePart.key, titlePart.content.text) : title}
        </h2>
        {version && current && version.version_id !== current.version_id && (
          <p className="record-older" role="note">
            {cited && version.version_id === cited
              ? "Vous lisez la version citée ; une version plus récente existe."
              : "Vous lisez une version antérieure."}{" "}
            <button type="button" className="link-button" onClick={() => setShown(current.version_id)}>
              Revenir à la version actuelle
            </button>
          </p>
        )}
      </header>
      <div className="record-grid">
        <section className="panel panel-pad record-text" aria-label={imagePart ? "Image et texte" : "Texte"}>
          {!shown ? (
            <p className="muted">Ce document n’a plus de version lisible.</p>
          ) : failed.has(shown) ? (
            <Notice
              title={shown === cited ? "La version citée ne s’affiche pas." : "Cette version ne s’affiche pas."}
              onRetry={() => retryVersion(shown)}
            >
              Le moteur n’a pas pu la lire. Réessayez dans un instant.
            </Notice>
          ) : !version ? (
            <LoadingState label="Chargement du texte…" rows={3} />
          ) : hasReadableContent ? (
            <>
              {passageMissing && (
                <p className="record-older record-citation-missing" role="alert">
                  Le passage cité ne se retrouve pas dans cette version : rien n’y est surligné.
                </p>
              )}
              {imagePart && (
                <ImagePreview
                  key={`${record.record_id}:${version.version_id}:${imagePart.key}`}
                  recordId={record.record_id}
                  versionId={version.version_id}
                  partKey={imagePart.key}
                  alt={title}
                  width={imageMeta?.width}
                  height={imageMeta?.height}
                  format={imageMeta?.format}
                />
              )}
              {displayCaptions.map((c) => (
                <p key={c.key} className="record-caption" dir="auto">
                  {c.text.trim()}
                </p>
              ))}
              {shownText?.texts.map((t) => (
                <p key={t.key} className="reader-text" dir="auto">
                  {marked(t.key, t.text)}
                </p>
              ))}
              {bodyMetadata.map((m) => (
                <p key={m.key} className="reader-text" dir="auto">
                  {marked(m.key, m.text)}
                </p>
              ))}
            </>
          ) : (
            <p className="muted">Ce document n’a pas de texte en dehors de son titre.</p>
          )}
        </section>
        <div className="record-side">
          <section className="panel panel-pad record-meta" aria-labelledby="meta-title">
            <h3 id="meta-title">Métadonnées</h3>
            <dl>
              {values.map(({ field, values: list }) => (
                <div key={field.name}>
                  <dt>{fieldLabel(field.name)}</dt>
                  <dd>{list.map((v) => valueLabel(v, field.type, field.name)).join(", ")}</dd>
                </div>
              ))}
              <div>
                <dt>Corpus</dt>
                <dd>{corpus.name}</dd>
              </div>
              <div>
                <dt>Clé dans la source</dt>
                <dd className="mono">{record.source.record_key}</dd>
              </div>
              <div>
                <dt>Document</dt>
                <dd className="mono">{record.record_id}</dd>
              </div>
              {version?.provenance?.producer && (
                <div>
                  <dt>Lu par</dt>
                  <dd className="mono">
                    {version.provenance.producer}
                    {version.provenance.producer_version && ` ${version.provenance.producer_version}`}
                  </dd>
                </div>
              )}
            </dl>
          </section>
          {exifRows.length > 0 && (
            <section className="panel panel-pad record-meta record-exif" aria-labelledby="exif-title">
              <h3 id="exif-title">EXIF / IPTC</h3>
              <dl>
                {exifRows.map(([label, value]) => (
                  <div key={label}>
                    <dt>{label}</dt>
                    <dd dir="auto">{value}</dd>
                  </div>
                ))}
              </dl>
            </section>
          )}
          <section className="panel panel-pad record-versions" aria-labelledby="versions-title">
            <h3 id="versions-title">Versions</h3>
            <ol>
              {versions.map((v, i) => (
                <li key={v.version_id}>
                  <button
                    type="button"
                    className="version-pick"
                    aria-pressed={v.version_id === shown}
                    onClick={() => setShown(v.version_id)}
                  >
                    <span>{i === 0 && v.version_id === current?.version_id ? "Version actuelle" : `Version ${versions.length - i}`}</span>
                    {v.accepted_at && (
                      <time dateTime={v.accepted_at}>{formatAbsolute(v.accepted_at)}</time>
                    )}
                  </button>
                </li>
              ))}
            </ol>
            <p className="facets-note">
              Les versions que la démo a lues de ce document, la plus récente en premier.
            </p>
          </section>
        </div>
      </div>
      {before && (
        <section className="panel panel-pad record-changes reader-diff" aria-labelledby="changes-title">
          <h3 id="changes-title">
            Changements depuis la version
            {before.accepted_at ? ` du ${formatAbsolute(before.accepted_at)}` : " précédente"}
          </h3>
          {failed.has(before.version_id) ? (
            <Notice title="La version précédente ne s’affiche pas." onRetry={() => retryVersion(before.version_id)}>
              Les changements s’afficheront quand elle pourra être lue.
            </Notice>
          ) : changes ? (
            <>
              <p className="record-changes-summary">{summarize(changes)}</p>
              <p className="reader-diff-text" aria-label="Texte avec les changements">
                {changes.map((c, i) =>
                  c.kind === "removed" ? (
                    <del key={i}>{c.text}</del>
                  ) : c.kind === "added" ? (
                    <ins key={i}>{c.text}</ins>
                  ) : (
                    <span key={i}>{c.text}</span>
                  ),
                )}
              </p>
            </>
          ) : (
            <LoadingState label="Comparaison des versions…" rows={2} />
          )}
        </section>
      )}
      {raw && (
        <details
          className="panel record-raw"
          open={rawOpen}
          onToggle={(event) => setRawOpen(event.currentTarget.open)}
        >
          <summary>Source brute</summary>
          <div className="record-raw-body">
            {/* The files the current Version was read from; another Version's are not listed. */}
            {blobs.length > 0 && version?.version_id === current?.version_id && (
              <ul className="record-blobs" aria-label="Fichiers sources">
                {blobs.map((b) => (
                  <li key={b.blob_id}>
                    <span className="mono">{b.media_type}</span> · {sizeLabel(b.size_bytes)} ·{" "}
                    <span className="mono" title="Empreinte SHA-256">
                      {b.sha256.slice(0, 12)}…
                    </span>
                  </li>
                ))}
              </ul>
            )}
            <p className="facets-note">
              {imagePart
                ? "Ce que Quivr garde de la source : ses extensions, sa provenance et ses parties d’origine. L’image est servie directement par le proxy de contenu."
                : "Ce que Quivr garde de la source : ses extensions, sa provenance et ses parties d’origine. Quivr ne sert pas encore les octets des fichiers sources."}
            </p>
            {rawOpen && <pre>{rawText}</pre>}
          </div>
        </details>
      )}
    </article>
  );
}
