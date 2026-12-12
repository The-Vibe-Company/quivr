import { useCallback, useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore } from "react";

// Below this width the page scrolls as one column and a row opens its record.
const narrowQuery = () => window.matchMedia("(max-width: 1099px)");
function subscribeNarrow(change: () => void) {
  const query = narrowQuery();
  query.addEventListener("change", change);
  return () => query.removeEventListener("change", change);
}

interface RowAnchor {
  recordId: string;
  offsetTop: number;
}

// Keep the selected row when visible, otherwise the first row below the
// sticky day heading. The top of an unscrolled list follows the new ranking.
function visibleRow(container: HTMLElement | null): RowAnchor | null {
  if (!container || container.scrollTop <= 0) return null;
  const bounds = container.getBoundingClientRect();
  const selected = container.querySelector<HTMLElement>('[role="option"][aria-selected="true"]');
  if (selected?.dataset.record) {
    const rect = selected.getBoundingClientRect();
    if (rect.bottom > bounds.top && rect.top < bounds.bottom) {
      return { recordId: selected.dataset.record, offsetTop: rect.top - bounds.top };
    }
  }
  const stickyTop = bounds.top + 30;
  for (const row of container.querySelectorAll<HTMLElement>('[role="option"][data-record]')) {
    const rect = row.getBoundingClientRect();
    if (rect.bottom > stickyTop && row.dataset.record) {
      return { recordId: row.dataset.record, offsetTop: rect.top - bounds.top };
    }
  }
  return null;
}

/** Entering through a record link defers the list. Once opened, the list
 * stays mounted so Back can restore its scroll position and keyboard focus. */
export function useExplorerNavigation(record: string | null, onRecord: (id: string | null) => void) {
  const narrow = useSyncExternalStore(subscribeNarrow, () => narrowQuery().matches);
  const [listOpened, setListOpened] = useState(!record);
  useEffect(() => {
    if (!record) setListOpened(true);
  }, [record]);

  // The wire has an inner scroller. In the gallery and audio view the
  // containing section itself scrolls.
  const scroller = useRef<HTMLDivElement>(null);
  const listBox = useRef<HTMLElement>(null);
  const position = useRef<{ window: number; list: number; focused: HTMLElement | null }>(null);
  const openRecord = useCallback((id: string) => {
    position.current = {
      window: window.scrollY,
      list: (scroller.current || listBox.current)?.scrollTop || 0,
      focused: document.activeElement instanceof HTMLElement ? document.activeElement : null,
    };
    onRecord(id);
  }, [onRecord]);
  const closeRecord = useCallback(() => onRecord(null), [onRecord]);
  useLayoutEffect(() => {
    if (record) {
      window.scrollTo(0, 0);
      return;
    }
    const old = position.current;
    if (!old) return;
    position.current = null;
    (scroller.current || listBox.current)?.scrollTo({ top: old.list });
    window.scrollTo(0, old.window);
    old.focused?.focus({ preventScroll: true });
  }, [record]);

  const anchor = useRef<RowAnchor | null>(null);
  function resetScroll(revealSection: boolean) {
    anchor.current = null;
    const section = listBox.current;
    (scroller.current || section)?.scrollTo({ top: 0 });
    if (revealSection && section && section.getBoundingClientRect().top < 0) {
      section.scrollIntoView({ block: "start" });
    }
  }
  // The progressive search captures the old DOM just before replacing its
  // rows. Consume it only when the replacement rows have been committed.
  function captureAnchor() {
    anchor.current = visibleRow(scroller.current);
  }
  const restoreAnchor = useCallback(() => {
    const saved = anchor.current;
    if (!saved) return;
    anchor.current = null;
    const container = scroller.current;
    const target = container?.querySelector<HTMLElement>(`[role="option"][data-record="${CSS.escape(saved.recordId)}"]`);
    if (!container || !target) return;
    const zoom = parseFloat(getComputedStyle(document.documentElement).zoom) || 1;
    const delta = target.getBoundingClientRect().top - container.getBoundingClientRect().top - saved.offsetTop;
    if (Math.abs(delta) >= 1) container.scrollTop += delta / zoom;
  }, []);

  return {
    narrow, listActive: listOpened || !record, listBox, scroller, openRecord, closeRecord,
    resetScroll, captureAnchor, restoreAnchor,
  };
}
