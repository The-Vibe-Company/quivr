import { useEffect, useRef, useState, type ReactNode } from "react";

/**
 * Items as one row that scrolls sideways (wheel, trackpad, swipe), its edges
 * faded where more items lie beyond. A vertical wheel over it scrolls the
 * conversation: the row only scrolls on the x axis. When it overflows, the
 * row itself takes the focus, so a keyboard can scroll it too.
 */
export function ScrollRow({ children, className, label }: { children: ReactNode; className: string; label?: string }) {
  const ref = useRef<HTMLOListElement>(null);
  const [edges, setEdges] = useState({ start: false, end: false });
  useEffect(() => {
    const row = ref.current;
    if (!row) return;
    const measure = () => {
      // scrollLeft is negative in a right-to-left row.
      const left = Math.abs(row.scrollLeft);
      const rest = row.scrollWidth - row.clientWidth - left;
      setEdges((was) => {
        const now = { start: left > 1, end: rest > 1 };
        return was.start === now.start && was.end === now.end ? was : now;
      });
    };
    measure();
    row.addEventListener("scroll", measure, { passive: true });
    const resized = new ResizeObserver(measure);
    resized.observe(row);
    return () => {
      row.removeEventListener("scroll", measure);
      resized.disconnect();
    };
  }, []);
  const overflows = edges.start || edges.end;
  return (
    <ol
      ref={ref}
      className={className}
      aria-label={label}
      tabIndex={label && overflows ? 0 : undefined}
      data-more-start={edges.start || undefined}
      data-more-end={edges.end || undefined}
    >
      {children}
    </ol>
  );
}
