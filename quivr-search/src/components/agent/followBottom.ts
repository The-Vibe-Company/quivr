import { useCallback, useEffect, useRef } from "react";

// How far from the end still counts as being at it (fractional zoom pixels).
const AT_END = 4;

// The element that actually scrolls `el`: the page on phones, the agent board
// on desktops, where the app shell itself never scrolls.
export function scrollParent(el: Element): Element {
  for (let node = el.parentElement; node; node = node.parentElement) {
    if (/(auto|scroll|overlay)/.test(getComputedStyle(node).overflowY)) return node;
  }
  return document.scrollingElement || document.documentElement;
}

// Keeps an answer in view while it arrives (`active`) and the reader stays at
// the end. Any move up while the content did not shrink is the reader's, by
// whatever means (wheel, touch, keys, scrollbar, find in page): following
// stops until they come back to the end or ask again (`follow`). A move up
// the browser makes because content above shrank does not count.
export function useFollowBottom(content: HTMLElement | null, active: boolean) {
  const pinned = useRef(true);
  const following = useRef(active);
  const jump = useRef<() => void>(() => {});
  const follow = useCallback(() => {
    pinned.current = true;
    // Measure the current end before the new turn grows. An earlier scroll
    // (e.g. the composer shrinking) can still have its event queued.
    jump.current();
  }, []);

  useEffect(() => {
    if (!content) return;
    let scroller = scrollParent(content);
    let top = scroller.scrollTop;
    let height = scroller.scrollHeight;
    const toBottom = () => {
      if (!pinned.current) return;
      scroller.scrollTop = scroller.scrollHeight;
      top = scroller.scrollTop;
      height = scroller.scrollHeight;
    };
    jump.current = toBottom;
    // Scroll events do not bubble; capture sees the board's and the page's.
    const onScroll = (event: Event) => {
      const target = event.target === document ? document.scrollingElement : event.target;
      if (target !== scroller) return;
      const nextTop = scroller.scrollTop;
      const nextHeight = scroller.scrollHeight;
      if (nextTop < top - 1 && nextHeight >= height) pinned.current = false;
      else if (nextHeight - scroller.clientHeight - nextTop <= AT_END) pinned.current = true;
      top = nextTop;
      height = nextHeight;
    };
    // The scroller changes with the layout: the board on desktops, the page on phones.
    const onResize = () => {
      scroller = scrollParent(content);
      top = scroller.scrollTop;
      height = scroller.scrollHeight;
    };
    const grown = new ResizeObserver(() => {
      if (following.current) toBottom();
    });
    grown.observe(content);
    document.addEventListener("scroll", onScroll, { capture: true, passive: true });
    window.addEventListener("resize", onResize);
    toBottom();
    return () => {
      jump.current = () => {};
      grown.disconnect();
      document.removeEventListener("scroll", onScroll, { capture: true });
      window.removeEventListener("resize", onResize);
    };
  }, [content]);

  // The finished answer shows its sources once: bring them in too.
  useEffect(() => {
    following.current = active;
    if (!active) jump.current();
  }, [active]);

  return follow;
}
