import { useEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";

/**
 * One tooltip for every small chart of the app. A chart marks itself with
 * `data-tips`, and each of its bars carries its words in `data-tip`. Over the
 * chart, the bar under the pointer shows its words: the whole height of its
 * column counts, so an empty day is as easy to read as the busiest one. From
 * the keyboard, a chart that takes the focus (`tabIndex={0}`) shows its latest
 * bar and ← → Début Fin move along its bars; a bar that is a control of its
 * own shows its words when it takes the focus. In a modal dialog, the words
 * are drawn inside it: anything outside lies under the dialog. While shown,
 * the words follow their bar: new words after a refresh, none once it is gone.
 */
export function ChartTip() {
  const [tip, setTip] = useState<{
    text: string;
    left: number;
    y: number;
    below: boolean;
    host: Element;
  } | null>(null);
  const shown = useRef<Element | null>(null);

  useEffect(() => {
    const readZoom = () =>
      parseFloat(getComputedStyle(document.documentElement).zoom) || 1;
    let zoom = readZoom();
    const place = (bar: Element) => {
      if (!bar.isConnected) return show(null);
      // The page is drawn zoomed on desktop: rectangles come zoomed, fixed
      // positions are zoomed again.
      zoom = readZoom();
      const r = bar.getBoundingClientRect();
      // Above the bar, or below it when the window's top is too close.
      const below = r.top / zoom < 44;
      const x = (r.left + r.width / 2) / zoom;
      // Kept inside the window at both ends: half its widest, plus a margin.
      const width = window.innerWidth / zoom;
      const left = Math.min(Math.max(x, 138), width - 138);
      const next = {
        text: bar.getAttribute("data-tip") || "",
        left,
        y: (below ? r.bottom : r.top) / zoom,
        below,
        host: bar.closest("dialog[open]") || document.body,
      };
      // Unchanged, the tip keeps its state: drawing it is a mutation too.
      setTip((t) =>
        t &&
        t.text === next.text &&
        t.left === next.left &&
        t.y === next.y &&
        t.below === next.below &&
        t.host === next.host
          ? t
          : next,
      );
    };
    // A change inside the chart may move the bar (its own words or height, its
    // chart, or a resized window reflowing the grid) or remove it: the bar is
    // measured again, once a frame at most, however many changes come.
    let frame = 0;
    const measure = () => {
      const bar = shown.current;
      if (!bar) return;
      if (!bar.isConnected) return show(null);
      if (frame) return;
      frame = requestAnimationFrame(() => {
        frame = 0;
        if (!shown.current?.isConnected) return show(null);
        place(shown.current);
      });
    };
    const onResize = () => {
      zoom = readZoom();
      measure();
    };
    const watch = new MutationObserver(() => {
      if (!shown.current?.isConnected) {
        watch.disconnect();
        return show(null);
      }
      measure();
    });
    function show(bar: Element | null) {
      if (bar && !bar.isConnected) bar = null;
      if (bar === shown.current) return;
      shown.current?.removeAttribute("data-hover");
      shown.current = bar;
      watch.disconnect();
      if (!bar) {
        cancelAnimationFrame(frame);
        frame = 0;
        return setTip(null);
      }
      bar.setAttribute("data-hover", "");
      place(bar);
      const scope = bar.closest("[data-tips]");
      if (scope && bar.isConnected) {
        watch.observe(scope, {
          subtree: true,
          childList: true,
          attributes: true,
          attributeFilter: ["data-tip", "style"],
        });
      }
    }
    const bars = (chart: Element) => [...chart.querySelectorAll("[data-tip]")];
    const barAt = (chart: Element, x: number) => {
      let best: Element | null = null;
      let gap = Infinity;
      for (const bar of bars(chart)) {
        const r = bar.getBoundingClientRect();
        const d = x < r.left ? r.left - x : x > r.right ? x - r.right : 0;
        if (d < gap) [best, gap] = [bar, d];
      }
      return best;
    };
    const move = (event: PointerEvent) => {
      const target = event.target as Element;
      const chart = target.closest?.("[data-tips]");
      if (!chart) return show(null);
      // Right on a bar, or still within the one shown: no need to measure them all.
      if (target.matches("[data-tip]")) return show(target);
      const current = shown.current;
      if (current && chart.contains(current)) {
        const r = current.getBoundingClientRect();
        if (event.clientX >= r.left && event.clientX <= r.right) return;
      }
      show(barAt(chart, event.clientX));
    };
    const focus = (event: FocusEvent) => {
      const target = event.target as Element;
      // A click focuses too: only the keyboard's focus shows the words.
      if (!target.matches?.(":focus-visible")) return show(null);
      if (target.matches("[data-tips]")) return show(bars(target).at(-1) || null);
      show(target.matches("[data-tips] [data-tip]") ? target : null);
    };
    const key = (event: KeyboardEvent) => {
      const chart = document.activeElement;
      // With a modifier, the keys stay the browser's (Alt+← goes back).
      if (!chart?.matches("[data-tips]") || event.altKey || event.ctrlKey || event.metaKey) return;
      if (event.key === "Escape") return show(null);
      const list = bars(chart);
      // From the bar shown, unless the pointer moved it to another chart.
      const at = shown.current && list.includes(shown.current) ? list.indexOf(shown.current) : list.length - 1;
      const to: Record<string, number> = {
        ArrowLeft: at - 1,
        ArrowRight: at + 1,
        Home: 0,
        End: list.length - 1,
      };
      if (!(event.key in to) || !list.length) return;
      event.preventDefault();
      show(list[Math.min(list.length - 1, Math.max(0, to[event.key]))]);
    };
    const scroll = () => {
      const bar = shown.current;
      if (!bar || !bar.isConnected) return show(null);
      const active = document.activeElement;
      // Following the keyboard, the words move with their bar (focusing a
      // chart scrolls it into view); under a still pointer, they go.
      if (active?.matches(":focus-visible") && (active === bar || active.contains(bar))) place(bar);
      else show(null);
    };
    const hide = () => show(null);
    // A click may redraw the chart under a still pointer: its words would be stale.
    document.addEventListener("pointermove", move, { passive: true });
    document.addEventListener("pointerdown", hide);
    document.documentElement.addEventListener("pointerleave", hide);
    document.addEventListener("focusin", focus);
    document.addEventListener("focusout", hide);
    document.addEventListener("keydown", key);
    document.addEventListener("scroll", scroll, { capture: true, passive: true });
    window.addEventListener("resize", onResize);
    return () => {
      watch.disconnect();
      cancelAnimationFrame(frame);
      shown.current?.removeAttribute("data-hover");
      shown.current = null;
      document.removeEventListener("pointermove", move);
      document.removeEventListener("pointerdown", hide);
      document.documentElement.removeEventListener("pointerleave", hide);
      document.removeEventListener("focusin", focus);
      document.removeEventListener("focusout", hide);
      document.removeEventListener("keydown", key);
      document.removeEventListener("scroll", scroll, true);
      window.removeEventListener("resize", onResize);
    };
  }, []);

  if (!tip) return null;
  return createPortal(
    <div
      className="chart-tip"
      aria-hidden="true"
      data-below={tip.below || undefined}
      style={{ left: tip.left, top: tip.y }}
    >
      {tip.text}
    </div>,
    tip.host,
  );
}
