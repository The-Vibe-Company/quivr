import { memo, useEffect, useMemo, useRef, useState } from "react";
import { APIError, tokenize } from "../../lib/search";
import {
  alertMessage,
  previewAlert,
  sourceLabel,
  type AlertExpression,
  type AlertPreview as Preview,
} from "../../lib/alerts";
import { arrivedAt } from "../../lib/alertStats";
import type { FeedItem } from "../../lib/feed";
import { shortTime } from "../../lib/format";
import { Highlight } from "../Highlight";
import { SourceLogo } from "../feed/SourceLogo";

type State =
  | { state: "idle" }
  | { state: "loading" }
  | { state: "done"; preview: Preview }
  | { state: "error"; message: string };

/** How long typing must pause before a keyword preview is asked for. */
const DEBOUNCE_MS = 600;

/** A preview is kept for a moment, bounded, so returning to it costs nothing. */
export const PREVIEW_CACHE_MAX = 16;
export const PREVIEW_CACHE_TTL_MS = 30_000;

const decimal = new Intl.NumberFormat("fr-FR", { maximumFractionDigits: 1 });

export interface PreviewCache {
  get(key: string): Preview | undefined;
  set(key: string, preview: Preview): void;
  clear(): void;
  readonly size: number;
}

/** A bounded LRU whose entries also expire, so stale engine results are not shown. */
export function createPreviewCache({
  max = PREVIEW_CACHE_MAX,
  ttl = PREVIEW_CACHE_TTL_MS,
  now = Date.now,
}: {
  max?: number;
  ttl?: number;
  now?: () => number;
} = {}): PreviewCache {
  const entries = new Map<string, { preview: Preview; storedAt: number }>();
  return {
    get(key) {
      const entry = entries.get(key);
      if (!entry) return undefined;
      const at = now();
      if (at - entry.storedAt >= ttl) {
        entries.delete(key);
        return undefined;
      }
      // A read makes this entry the newest, so the least recently read one goes first.
      entries.delete(key);
      entries.set(key, entry);
      return entry.preview;
    },
    set(key, preview) {
      const at = now();
      for (const [stale, entry] of entries) {
        if (at - entry.storedAt >= ttl) entries.delete(stale);
      }
      entries.delete(key);
      entries.set(key, { preview, storedAt: at });
      while (entries.size > max) {
        const oldest = entries.keys().next().value;
        if (oldest === undefined) break;
        entries.delete(oldest);
      }
    },
    clear() {
      entries.clear();
    },
    get size() {
      return entries.size;
    },
  };
}

/** The previews shared by every alert form on the page. */
export const previewCache = createPreviewCache();

/**
 * Reads a preview through the cache; only a completed result is stored, so an
 * error or an aborted request is always asked for again.
 */
export async function previewFromCache(
  expression: AlertExpression,
  signal?: AbortSignal,
  {
    cache = previewCache,
    fetch = previewAlert,
  }: {
    cache?: PreviewCache;
    fetch?: (expression: AlertExpression, signal?: AbortSignal) => Promise<Preview>;
  } = {},
): Promise<{ preview: Preview; cached: boolean }> {
  const key = JSON.stringify(expression);
  const cached = cache.get(key);
  if (cached) return { preview: cached, cached: true };
  const preview = await fetch(expression, signal);
  if (!signal?.aborted) cache.set(key, preview);
  return { preview, cached: false };
}

/** The feed rows for the preview's caught records, without mapping the whole feed. */
export function matchedFeedItems(
  feedItems: FeedItem[],
  items: Preview["items"],
): Map<string, FeedItem> {
  const wanted = new Set(items.map((item) => item.record_id));
  const found = new Map<string, FeedItem>();
  if (!wanted.size) return found;
  for (const item of feedItems) {
    const record_id = item.record_id;
    if (wanted.delete(record_id)) {
      found.set(record_id, item);
      if (!wanted.size) break;
    }
  }
  return found;
}

/** How often the alert would fire, from the span of the articles the engine judged. */
export function previewRatePerDay(
  feedItems: FeedItem[],
  evaluated: number,
  matched: number,
  now: number,
): number | null {
  const times = feedItems
    .map((item) => Date.parse(item.published_at || arrivedAt(item)))
    .filter((time) => !Number.isNaN(time))
    .sort((a, b) => b - a)
    .slice(0, evaluated);
  const span = times.length ? now - times[times.length - 1] : 0;
  return span > 0 && matched ? matched / Math.max(span / 86400000, 1 / 24) : null;
}

/**
 * What the alert being written would have caught among the newest articles,
 * judged by the alert engine with the alert's own rules; nothing is saved.
 * A keyword alert is previewed as it is typed. A described alert asks a paid
 * classifier about every article, so it is previewed only on request.
 */
export const AlertPreview = memo(function AlertPreview({
  expression,
  onDemand,
  terms,
  logoOf,
  feedItems,
  onUnauthorized,
}: {
  expression: AlertExpression | null;
  /** Preview only when the button is pressed (described alerts). */
  onDemand: boolean;
  /** Words to highlight in the titles. */
  terms: string[];
  logoOf: Map<string, string>;
  /** The feed's articles: when the judged ones arrived. */
  feedItems: FeedItem[];
  onUnauthorized: () => void;
}) {
  const [status, setStatus] = useState<State>({ state: "idle" });
  const running = useRef<AbortController | null>(null);
  const key = expression ? JSON.stringify(expression) : "";

  const run = (target: AlertExpression) => {
    running.current?.abort();
    const controller = new AbortController();
    running.current = controller;
    const cached = previewCache.get(JSON.stringify(target));
    if (cached) {
      setStatus({ state: "done", preview: cached });
      return;
    }
    setStatus({ state: "loading" });
    previewFromCache(target, controller.signal)
      .then(({ preview }) => {
        if (!controller.signal.aborted) setStatus({ state: "done", preview });
      })
      .catch((error) => {
        if (controller.signal.aborted) return;
        if (error instanceof APIError && error.status === 401) onUnauthorized();
        let message: string;
        if (error instanceof APIError && (error.code === "preview_deadline_exceeded" || error.status === 504)) {
          message = "Le test de l’alerte a pris trop de temps. Réessayez dans un instant.";
        } else if (error instanceof APIError && error.code === "storage_unavailable") {
          message = "Les articles sont temporairement indisponibles. Réessayez dans un instant.";
        } else {
          message = alertMessage(error, target.kind);
        }
        setStatus({ state: "error", message });
      });
  };

  // A changed alert makes the last preview stale; a keyword alert asks again.
  useEffect(() => {
    running.current?.abort();
    setStatus({ state: "idle" });
    if (!expression || onDemand) return;
    const timer = setTimeout(() => run(expression), DEBOUNCE_MS);
    return () => clearTimeout(timer);
  }, [key, onDemand]);
  useEffect(() => () => running.current?.abort(), []);

  if (!expression) return null;
  return (
    <div className="alert-preview" aria-live="polite" aria-busy={status.state === "loading"}>
      {status.state === "idle" && onDemand && (
        <button type="button" className="button small" onClick={() => run(expression)}>
          Tester sur les derniers articles
        </button>
      )}
      {status.state === "loading" && (
        <p className="alert-preview-title" data-empty="true">
          Quivr cherche parmi les derniers articles…
        </p>
      )}
      {status.state === "error" && (
        <p className="alert-preview-title" data-state="error">
          {status.message}
        </p>
      )}
      {status.state === "done" && (
        <Result preview={status.preview} terms={terms} logoOf={logoOf} feedItems={feedItems} />
      )}
    </div>
  );
});

function Result({
  preview,
  terms,
  logoOf,
  feedItems,
}: {
  preview: Preview;
  terms: string[];
  logoOf: Map<string, string>;
  feedItems: FeedItem[];
}) {
  const { evaluated, matched, complete, items } = preview;
  const highlighted = useMemo(() => terms.flatMap((t) => tokenize(t)), [terms]);
  // The judged articles are the newest ones: when they were published says
  // over how long, hence how often the alert would fire (a feed's poll
  // brings many at once, so their arrival says less).
  const byRecord = useMemo(() => matchedFeedItems(feedItems, items), [feedItems, items]);
  const perDay = useMemo(
    () => previewRatePerDay(feedItems, evaluated, matched, Date.now()),
    [feedItems, evaluated, matched],
  );
  if (!evaluated)
    return (
      <p className="alert-preview-title" data-empty="true">
        {complete
          ? "Aucun article récent pour tester l’alerte."
          : "Le moteur n’a pas pu terminer le test à temps. Réessayez dans un instant."}
      </p>
    );
  return (
    <>
      <div className="alert-preview-head">
        <p className="alert-preview-title" data-empty={!matched || undefined}>
          {matched ? (
            <b>
              {matched} article{matched > 1 ? "s" : ""}
            </b>
          ) : (
            <b>Aucun</b>
          )}{" "}
          sur les {evaluated} derniers
        </p>
        {perDay !== null && <span className="alert-preview-rate">≈ {decimal.format(perDay)} par jour</span>}
      </div>
      {items.length > 0 && (
        <ul className="alert-preview-list" aria-label="Articles qui auraient été attrapés">
          {items.map((item) => {
            const arrived = byRecord.get(item.record_id);
            const when = arrived && arrivedAt(arrived);
            return (
              <li key={item.version_id}>
                <SourceLogo namespace={item.source} connectorId={logoOf.get(item.source)} size="small" />
                <span className="alert-preview-body">
                  <span className="alert-preview-article">
                    <Highlight text={item.title || "Article sans titre"} terms={highlighted} />
                  </span>
                  <span className="alert-preview-source">
                    {sourceLabel(item.source)}
                    {when ? ` · ${shortTime(when)}` : ""}
                  </span>
                </span>
              </li>
            );
          })}
        </ul>
      )}
      {!complete && <p className="form-help">Le moteur a manqué de temps : seuls ces articles ont été jugés.</p>}
    </>
  );
}
