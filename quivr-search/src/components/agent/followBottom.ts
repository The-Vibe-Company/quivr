import { useCallback, useEffect, useRef } from "react";

// Keys that scroll the page up when no field has the focus.
const UP_KEYS = new Set(["ArrowUp", "PageUp", "Home"]);

// The element that actually scrolls `el`: the page on phones, the agent board
// on desktops, where the app shell itself never scrolls.
export function scrollParent(el: Element): Element {
  for (let node = el.parentElement; node; node = node.parentElement) {
    if (/(auto|scroll|overlay)/.test(getComputedStyle(node).overflowY)) return node;
  }
  return document.scrollingElement || document.documentElement;
}

// Keeps growing content in view while the reader stays at its end. A move up
// by the reader (wheel, keys, touch, scrollbar) lets them read in peace until
// they come back to the end or ask again (`follow`). Moves the browser makes
// on its own, such as scroll anchoring when a row is replaced, do not count.
export function useFollowBottom(content: HTMLElement | null) {
  const pinned = useRef(true);
  const follow = useCallback(() => {
    pinned.current = true;
  }, []);

  useEffect(() => {
    if (!content) return;
    let last = scrollParent(content).scrollTop;
    let holding = false;
    // Input inside the conversation's scroller, not in a dialog over it.
    const ours = (target: EventTarget | null) => {
      if (!(target instanceof Node)) return false;
      if (target instanceof Element && target.closest("dialog")) return false;
      const scroller = scrollParent(content);
      return scroller === document.scrollingElement || scroller.contains(target);
    };
    const toBottom = () => {
      if (!pinned.current) return;
      const scroller = scrollParent(content);
      scroller.scrollTop = scroller.scrollHeight;
      last = scroller.scrollTop;
    };
    const onWheel = (event: WheelEvent) => {
      if (event.deltaY < 0 && ours(event.target)) pinned.current = false;
    };
    const onKey = (event: KeyboardEvent) => {
      const field = event.target instanceof Element && event.target.closest("input, textarea, select, [contenteditable]");
      if (UP_KEYS.has(event.key) && !field && ours(event.target)) pinned.current = false;
    };
    const onHold = (event: Event) => {
      holding = event.type === "pointerdown" || event.type === "touchstart" ? ours(event.target) : false;
    };
    // Scroll events do not bubble; capture sees the board's and the page's.
    const onScroll = (event: Event) => {
      const scroller = scrollParent(content);
      const target = event.target === document ? document.scrollingElement : event.target;
      if (target !== scroller) return;
      const top = scroller.scrollTop;
      const below = scroller.scrollHeight - scroller.clientHeight - top;
      // Reaching the end by moving down follows again; a wheel moving up
      // may still be within a pixel or two of it on its first frame.
      if (below <= 2 && top >= last) pinned.current = true;
      else if (holding && top < last && below > 2) pinned.current = false;
      last = top;
    };
    const resized = new ResizeObserver(toBottom);
    resized.observe(content);
    const listeners: Array<[string, EventListener]> = [
      ["scroll", onScroll],
      ["wheel", onWheel as EventListener],
      ["keydown", onKey as EventListener],
      ["pointerdown", onHold],
      ["pointerup", onHold],
      ["pointercancel", onHold],
      ["touchstart", onHold],
      ["touchend", onHold],
      ["touchcancel", onHold],
    ];
    for (const [type, listener] of listeners) document.addEventListener(type, listener, { capture: true, passive: true });
    toBottom();
    return () => {
      resized.disconnect();
      for (const [type, listener] of listeners) document.removeEventListener(type, listener, { capture: true });
    };
  }, [content]);

  return follow;
}
