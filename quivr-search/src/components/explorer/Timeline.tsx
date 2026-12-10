import { memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent, type PointerEvent } from "react";
import {
  ageLabel,
  estimateLabel,
  overlaps,
  periodLabel,
  periodsBetween,
  rangeAt,
  rangeLabel,
  shortPeriod,
  type Facet,
  type Interval,
  type Range,
} from "../../lib/explore";

const STEP: Record<Interval, string> = { day: "par jour", month: "par mois", year: "par année" };
// An axis label needs about this many pixels.
const LABEL_PX = 110;

/** The width an element is drawn at, followed as it changes. */
function useWidth<T extends HTMLElement>(onResize?: () => void) {
  const ref = useRef<T>(null);
  const [width, setWidth] = useState(0);
  const onResizeRef = useRef(onResize);
  onResizeRef.current = onResize;
  useEffect(() => {
    const element = ref.current;
    if (!element) return;
    const observer = new ResizeObserver(([entry]) => {
      onResizeRef.current?.();
      setWidth(entry.contentRect.width);
    });
    observer.observe(element);
    return () => observer.disconnect();
  }, []);
  return [ref, width] as const;
}

/**
 * The periods the axis names: as many as its width holds, on round steps
 * (Mondays or every other day, quarters, decades) so the eye can count.
 */
export function ticksOf(periods: string[], interval: Interval, width: number) {
  const room = Math.max(2, Math.floor(width / LABEL_PX));
  if (periods.length <= room) return periods.map((_, i) => i);
  const every = periods.length / room;
  const steps = interval === "day" ? [2, 7, 14] : interval === "month" ? [3, 6, 12, 24, 60, 120] : [2, 5, 10, 20, 50];
  const step = steps.find((s) => s >= every) || Math.ceil(every);
  const instant = (p: string) => Date.parse(`${p}T00:00:00Z`);
  // Weeks start on Monday; every other week counts weeks since 1970.
  const on = (p: string) =>
    interval === "day"
      ? step < 7
        ? (Number(p.slice(8)) - 1) % step === 0
        : new Date(instant(p)).getUTCDay() === 1 && Math.floor((instant(p) + 3 * 864e5) / 6048e5) % (step / 7) === 0
      : interval === "month"
        ? step < 12
          ? (Number(p.slice(5, 7)) - 1) % step === 0
          : p.endsWith("-01") && Number(p.slice(0, 4)) % (step / 12) === 0
        : Number(p) % step === 0;
  const out = periods.flatMap((p, i) => (on(p) ? [i] : []));
  return out.length >= 2 ? out : periods.flatMap((_, i) => (i % Math.ceil(every) === 0 ? [i] : []));
}

/** An axis label: "14 sept.", "janv. 2026" at a year's start or "mars", "2026". */
function tickLabel(period: string, interval: Interval) {
  if (interval === "year") return period;
  if (interval === "month") return period.endsWith("-01") ? shortPeriod(period) : shortPeriod(period, false);
  return shortPeriod(period, false);
}

/**
 * The timeline (THE-1204, THE-1211): documents per day, month or year under
 * the other filters, across the span shown. Dragging across the bars, or a
 * click and a Shift+click, picks a range of whole periods; the range is
 * tinted, the documents outside it stay drawn quieter. The caption reads
 * the bar under the pointer. "Zoomer" narrows the span shown to the range,
 * and the step follows the span. Estimated counts read "≈".
 */
export const Timeline = memo(function Timeline({
  facet,
  stale,
  approximate,
  asOf,
  now,
  error,
  onRetry,
  range,
  window: shown,
  onRange,
  onWindow,
}: {
  facet?: Facet;
  stale: boolean;
  approximate?: boolean;
  /** When the engine's stored counts drawn were taken, and the time now. */
  asOf?: string;
  now: number;
  /** Why the counts could not be read; the last ones stay drawn. */
  error?: string;
  onRetry: () => void;
  range?: Range;
  window?: Range;
  onRange: (range: Range | undefined) => void;
  onWindow: (window: Range | undefined) => void;
}) {
  const interval = facet?.interval || "day";
  const counts = useMemo(
    () => new Map((facet?.values || []).map(({ value, count }) => [String(value), count])),
    [facet],
  );
  // The span shown: the window, else from the first dated document to the last.
  const span = useMemo(() => shown
    ? rangeAt(shown, interval)
    : facet?.values.length
      ? { from: String(facet.values[0].value), to: String(facet.values.at(-1)!.value) }
      : undefined, [shown, facet, interval]);
  const periods = useMemo(() => span
    ? periodsBetween(span.from, span.to, interval) || (facet?.values || []).map(({ value }) => String(value))
    : [], [span, interval, facet]);
  const most = useMemo(() => Math.max(1, ...counts.values()), [counts]);
  const periodIndex = useMemo(() => {
    const map = new Map<string, number>();
    for (let i = 0; i < periods.length; i++) {
      if (!map.has(periods[i])) map.set(periods[i], i);
    }
    return map;
  }, [periods]);
  const periodLabels = useMemo(() => periods.map(periodLabel), [periods]);
  const prefixCounts = useMemo(() => {
    const prefix = new Array<number>(periods.length + 1);
    prefix[0] = 0;
    for (let i = 0; i < periods.length; i++) {
      prefix[i + 1] = prefix[i] + (counts.get(periods[i]) || 0);
    }
    return prefix;
  }, [periods, counts]);
  const rangeOverlap = useMemo(() => {
    if (!range) return { first: -1, count: 0 };
    let first = -1;
    let count = 0;
    for (let i = 0; i < periods.length; i++) {
      if (overlaps(periods[i], range)) {
        if (first < 0) first = i;
        count++;
      }
    }
    return { first, count };
  }, [periods, range]);

  const boxRef = useRef<{ left: number; width: number } | null>(null);
  const invalidateBox = useCallback(() => {
    boxRef.current = null;
  }, []);
  const [bars, width] = useWidth<HTMLDivElement>(invalidateBox);
  useEffect(() => {
    const onScroll = (event: Event) => {
      const target = event.target;
      const el = bars.current;
      if (
        !el ||
        target === window ||
        target === document ||
        (target instanceof Node && target.contains(el))
      ) {
        invalidateBox();
      }
    };
    window.addEventListener("scroll", onScroll, { capture: true, passive: true });
    window.addEventListener("resize", invalidateBox, { passive: true });
    return () => {
      window.removeEventListener("scroll", onScroll, { capture: true });
      window.removeEventListener("resize", invalidateBox);
    };
  }, [bars, invalidateBox]);
  const measureBox = useCallback(() => {
    const rect = bars.current?.getBoundingClientRect();
    const box = rect && rect.width > 0 ? { left: rect.left, width: rect.width } : null;
    boxRef.current = box;
    return box;
  }, [bars]);

  // A drag in progress: the period it started on and the one under the
  // pointer, by name, so new counts arriving meanwhile cannot shift it.
  const [drag, setDrag] = useState<{ anchor: string; at: string } | null>(null);
  const [focused, setFocused] = useState<string>();
  // The period under the pointer, read out in the caption.
  const [hover, setHover] = useState<string>();

  const between = useCallback((i: number, j: number): Range => ({
    from: periods[Math.min(i, j)],
    to: periods[Math.max(i, j)],
  }), [periods]);
  // A drag over periods no longer drawn is dropped.
  const dragSpan = useMemo(() => {
    if (!drag) return undefined;
    const anchor = periodIndex.get(drag.anchor);
    const at = periodIndex.get(drag.at);
    if (anchor === undefined || at === undefined) return undefined;
    const lo = Math.min(anchor, at);
    const hi = Math.max(anchor, at);
    return { lo, hi, range: { from: periods[lo], to: periods[hi] } };
  }, [drag, periodIndex, periods]);
  const dragged = dragSpan?.range;
  const picked = dragged || range;
  const indexAt = (x: number, fresh = false) => {
    if (!periods.length) return -1;
    const box = fresh ? measureBox() : (boxRef.current ?? measureBox());
    if (!box) return -1;
    return Math.max(0, Math.min(periods.length - 1, Math.floor(((x - box.left) / box.width) * periods.length)));
  };
  // A Shift+click extends the range from its first period.
  const extend = useCallback((i: number) => {
    return rangeOverlap.first >= 0 ? between(rangeOverlap.first, i) : between(i, i);
  }, [rangeOverlap.first, between]);

  const down = (event: PointerEvent<HTMLDivElement>) => {
    if (event.button !== 0) return;
    const i = indexAt(event.clientX, true);
    if (i < 0) return;
    event.currentTarget.setPointerCapture(event.pointerId);
    setDrag({ anchor: periods[i], at: periods[i] });
  };
  const move = (event: PointerEvent<HTMLDivElement>) => {
    const i = indexAt(event.clientX);
    if (i >= 0 && periods[i] !== hover) setHover(periods[i]);
    if (drag && i >= 0 && periods[i] !== drag.at) setDrag({ ...drag, at: periods[i] });
  };
  const up = (event: PointerEvent<HTMLDivElement>) => {
    if (!drag) return;
    setDrag(null);
    if (!dragged) return;
    const at = periodIndex.get(drag.at);
    onRange(event.shiftKey && drag.anchor === drag.at && at !== undefined ? extend(at) : dragged);
  };
  // One stop in the tab order: ← → Début Fin move along the bars.
  const current =
    focused && periodIndex.has(focused)
      ? focused
      : rangeOverlap.first >= 0
        ? periods[rangeOverlap.first]
        : periods.at(-1);
  const keys = (event: KeyboardEvent<HTMLDivElement>) => {
    const buttons = [...event.currentTarget.querySelectorAll<HTMLButtonElement>("button")];
    const at = buttons.indexOf(document.activeElement as HTMLButtonElement);
    const to =
      event.key === "ArrowLeft" ? at - 1
      : event.key === "ArrowRight" ? at + 1
      : event.key === "Home" ? 0
      : event.key === "End" ? buttons.length - 1
      : undefined;
    if (to === undefined || at < 0) return;
    event.preventDefault();
    buttons[Math.max(0, Math.min(buttons.length - 1, to))]?.focus();
  };

  // A range can be zoomed into unless it is one day already drawn alone.
  const zoomable = !!range && (rangeOverlap.count > 1 || interval !== "day");
  // The caption reads the bar under the pointer, else the range being
  // dragged, else the span and its step.
  const readIndex = !drag && hover ? (periodIndex.get(hover) ?? -1) : -1;
  const read = readIndex >= 0 ? periods[readIndex] : undefined;
  const readCount = read ? counts.get(read) || 0 : 0;
  const draggedCount = dragSpan ? prefixCounts[dragSpan.hi + 1] - prefixCounts[dragSpan.lo] : 0;
  const ticks = useMemo(
    () => ticksOf(periods, interval, width).map((i) => ({ index: i, period: periods[i], label: tickLabel(periods[i], interval) })),
    [periods, interval, width],
  );
  // Hover only changes the caption and the highlight on one bar.
  useLayoutEffect(() => {
    const bar = bars.current?.children[readIndex];
    bar?.setAttribute("data-hover", "true");
    return () => bar?.removeAttribute("data-hover");
  }, [bars, readIndex, periods]);

  const barButtons = useMemo(() => periods.map((p, i) => {
    const count = counts.get(p) || 0;
    const documents = `${estimateLabel(count, approximate)} ${count > 1 ? "documents" : "document"}`;
    const inside = dragSpan ? i >= dragSpan.lo && i <= dragSpan.hi : !!range && overlaps(p, range);
    return (
      <button
        key={p}
        type="button"
        className="timeline-bar"
        aria-pressed={inside}
        data-outside={(picked && !inside) || undefined}
        tabIndex={p === current ? 0 : -1}
        onFocus={() => setFocused(p)}
        aria-label={`${periodLabels[i]} : ${documents}`}
        onClick={(event) => {
          // A pointer picks on release, over the whole drag; keys pick here.
          if (event.detail !== 0) return;
          onRange(event.shiftKey ? extend(i) : between(i, i));
        }}
      >
        <span
          className="timeline-fill"
          data-empty={count === 0 || undefined}
          style={count ? { height: `${Math.max(4, (count / most) * 100)}%` } : undefined}
        />
      </button>
    );
  }), [periods, periodLabels, counts, most, approximate, dragSpan, range, picked, current, onRange, extend, between]);
  return (
    <section className="timeline" aria-label="Chronologie" data-stale={stale || undefined}>
      <div className="timeline-head">
        <p className="timeline-caption" aria-hidden={read || dragged ? true : undefined}>
          {read ? (
            <>
              <strong>{periodLabels[readIndex]}</strong>
              <span className="timeline-figure">
                {estimateLabel(readCount, approximate)} document{readCount > 1 ? "s" : ""}
              </span>
            </>
          ) : dragged ? (
            <>
              <strong>{rangeLabel(dragged)}</strong>
              <span className="timeline-figure">
                {estimateLabel(draggedCount, approximate)} document{draggedCount > 1 ? "s" : ""}
              </span>
            </>
          ) : error ? (
            <>
              {error}{" "}
              <button type="button" className="link-button" onClick={onRetry}>
                Réessayer
              </button>
            </>
          ) : span ? (
            <>
              <strong>{rangeLabel(span)}</strong>
              <span>{STEP[interval]}</span>
              {asOf && ageLabel(asOf, now) && <span className="timeline-age">comptés {ageLabel(asOf, now)}</span>}
            </>
          ) : stale ? (
            "Comptage des dates…"
          ) : (
            <>
              Aucun document daté pour ces filtres.
              {asOf && ageLabel(asOf, now) && <span className="timeline-age"> Comptés {ageLabel(asOf, now)}.</span>}
            </>
          )}
        </p>
        <div className="timeline-actions">
          {!range && periods.length > 1 && <span className="timeline-hint">Glissez pour choisir une période</span>}
          {range && zoomable && (!shown || rangeLabel(shown) !== rangeLabel(range)) && (
            <button type="button" className="link-button" onClick={() => onWindow(range)}>
              Zoomer sur la période
            </button>
          )}
          {shown && (
            <button type="button" className="link-button" onClick={() => onWindow(undefined)}>
              Vue d’ensemble
            </button>
          )}
        </div>
      </div>
      <div
        ref={bars}
        className="timeline-bars"
        role="group"
        aria-label={`Documents ${STEP[interval]}`}
        data-empty={!periods.length || undefined}
        data-dense={periods.length > 90 || undefined}
        data-dragging={dragged ? true : undefined}
        onPointerEnter={periods.length ? measureBox : undefined}
        onPointerDown={periods.length ? down : undefined}
        onPointerMove={periods.length ? move : undefined}
        onPointerUp={up}
        onPointerLeave={() => {
          if (!drag) invalidateBox();
          setHover(undefined);
        }}
        onPointerCancel={() => setDrag(null)}
        onKeyDown={keys}
      >
        {barButtons}
      </div>
      <div className="timeline-axis" aria-hidden="true">
        {periods.length > 0 &&
          ticks.map(({ index: i, period, label }) => (
            <span
              key={period}
              style={{ left: `${((i + 0.5) / periods.length) * 100}%` }}
              // Labels at the ends lean inwards rather than overflow.
              data-edge={i / periods.length < 0.04 ? "start" : i / periods.length > 0.94 ? "end" : undefined}
            >
              {label}
            </span>
          ))}
      </div>
    </section>
  );
});
