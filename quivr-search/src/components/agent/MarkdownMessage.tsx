import { memo, useMemo, type ComponentProps } from "react";
import { defaultRehypePlugins, Streamdown, type Components, type StreamdownProps } from "streamdown";
import { citeHandle, linkCitations, type CitationData } from "../../lib/agent";
import { CitationPill, PendingPill } from "./CitationPill";

// The answer's Markdown, without raw HTML (no `raw` plugin), sanitized, and
// hardened: no image of any origin (the CSP forbids them, and an image URL
// is a way out for what the model read), links to http(s) or this page only.
type Pluggable = NonNullable<StreamdownProps["rehypePlugins"]>[number];
type Plugin = Extract<Pluggable, (...args: never[]) => unknown>;
const [harden] = defaultRehypePlugins.harden as [Plugin, unknown];
const safety = (origin: string): Pluggable[] => [
  defaultRehypePlugins.sanitize,
  defaultRehypePlugins.undoubleClobberPrefix,
  [
    harden,
    {
      defaultOrigin: origin,
      allowedLinkPrefixes: ["https://", "http://", origin],
      allowedImagePrefixes: [],
      allowDataImages: false,
      allowedProtocols: ["https", "http", "mailto"],
      blockedImageClass: "agent-blocked-image",
      // A link to anywhere else keeps its words, without the link.
      linkBlockPolicy: "text-only",
    },
  ],
];

/** The handle of a link that names a citation of this page, and no other. */
function citationOf(href: string | undefined) {
  if (!href) return undefined;
  if (href.startsWith("#")) return citeHandle(href);
  try {
    const url = new URL(href);
    return url.origin === location.origin && url.pathname === location.pathname ? citeHandle(url.hash) : undefined;
  } catch {
    return undefined;
  }
}

/**
 * An answer streamed in Markdown by Streamdown, its `[n]` markers drawn as
 * citation pills for the passages the harness verified. While the answer
 * streams, a marker whose citation has not arrived is a pending pill; once
 * it is done, a marker with no verified passage stays plain text.
 */
export const MarkdownMessage = memo(function MarkdownMessage({
  text,
  citations,
  streaming,
  onInspect,
}: {
  text: string;
  citations: Map<number, CitationData>;
  streaming: boolean;
  onInspect: (citation: CitationData, from: HTMLElement | null) => void;
}) {
  const handles = useMemo(() => new Set(citations.keys()), [citations]);
  const markdown = useMemo(() => linkCitations(text, handles, streaming), [text, handles, streaming]);
  const plugins = useMemo(() => safety(location.origin), []);
  const components = useMemo<Components>(
    () => ({
      a: ({ href, children, node: _node, ...rest }: ComponentProps<"a"> & { node?: unknown }) => {
        const handle = citationOf(href);
        const citation = handle === undefined ? undefined : citations.get(handle);
        if (citation) return <CitationPill citation={citation} onOpen={(from) => onInspect(citation, from)} />;
        if (handle !== undefined) return streaming ? <PendingPill handle={handle} /> : <span>{children}</span>;
        return (
          <a {...rest} href={href} target="_blank" rel="noopener noreferrer nofollow">
            {children}
          </a>
        );
      },
      // Where harden took out an image: said in French, never loaded.
      span: ({ className, children, node: _node, ...rest }: ComponentProps<"span"> & { node?: unknown }) =>
        className === "agent-blocked-image" ? (
          <span className="agent-blocked-image" role="note">
            Image externe bloquée
          </span>
        ) : (
          <span className={className} {...rest}>
            {children}
          </span>
        ),
      img: ({ alt }: ComponentProps<"img">) => (
        <span className="agent-blocked-image" role="note">
          Image externe bloquée{alt ? ` : ${alt}` : ""}
        </span>
      ),
    }),
    [citations, onInspect, streaming],
  );
  return (
    <div className="agent-markdown" dir="auto">
      <Streamdown
        mode={streaming ? "streaming" : "static"}
        isAnimating={streaming}
        rehypePlugins={plugins}
        components={components}
        controls={false}
        linkSafety={{ enabled: false }}
        caret={streaming ? "block" : undefined}
      >
        {markdown}
      </Streamdown>
    </div>
  );
});
