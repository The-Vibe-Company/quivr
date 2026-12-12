import { memo, useEffect, useRef } from "react";
import type { Corpus } from "../../lib/corpora";
import { countLabel } from "../../lib/explore";

function documentCount(corpora: Corpus[]) {
  let total = 0;
  for (const corpus of corpora) {
    if (corpus.documents === undefined) return undefined;
    total += corpus.documents;
  }
  return total;
}

// A link can name several corpora, including some the list has yet to
// resolve. Show a total only once every selected corpus has a count.
export function corpusSelection(corpora: Corpus[], picked: string[], allPicked: boolean) {
  const ids = new Set(picked);
  const known = corpora.filter((c) => ids.has(c.corpus_id));
  return {
    single: picked.length === 1 ? known[0] : undefined,
    all: allPicked || (corpora.length > 0 && known.length === corpora.length),
    documents: known.length === ids.size ? documentCount(known) : undefined,
  };
}

export const CorpusSwitcher = memo(function CorpusSwitcher({
  corpora, all, selected, onPicked,
}: {
  corpora: Corpus[];
  all: boolean;
  selected?: string;
  onPicked: (ids: string[]) => void;
}) {
  const row = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const element = row.current;
    if (!element) return;
    // The fade is purely visual. Scrolling need not render the buttons or
    // reformat the counts. Fresh counts can change the width of the content.
    const measure = () => {
      const overflow = element.scrollLeft + element.clientWidth < element.scrollWidth - 1;
      if (overflow === element.hasAttribute("data-overflow")) return;
      if (overflow) element.dataset.overflow = "true";
      else delete element.dataset.overflow;
    };
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    element.addEventListener("scroll", measure, { passive: true });
    return () => {
      observer.disconnect();
      element.removeEventListener("scroll", measure);
    };
  }, [corpora]);

  const total = documentCount(corpora);
  return (
    <div className="explorer-switch" role="group" aria-label="Corpus" ref={row}>
      <button type="button" aria-pressed={all} onClick={() => onPicked([])}>
        Tous
        {total !== undefined && <span className="explorer-switch-count">{countLabel(total)}</span>}
      </button>
      {corpora.map((c) => (
        <button
          key={c.corpus_id}
          type="button"
          aria-pressed={!all && selected === c.corpus_id}
          onClick={() => onPicked([c.corpus_id])}
        >
          {c.name}
          {c.documents !== undefined && <span className="explorer-switch-count">{countLabel(c.documents)}</span>}
        </button>
      ))}
    </div>
  );
});
