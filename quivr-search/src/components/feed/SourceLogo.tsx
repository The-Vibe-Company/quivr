import { memo, useEffect, useReducer } from "react";
import { NotePencil } from "@phosphor-icons/react";
import { HAND_NAMESPACE } from "../../lib/feed";
import type { Connector } from "../../lib/connectors";
import { groupSources } from "../connectors/SourceList";
import { displayName } from "../../lib/sourceNames";

// Deep tones for the initial shown until a logo loads, or instead of one.
const TONES = ["#0a3d62", "#b4232c", "#1f2321", "#0f6e8a", "#5b3a8c", "#9a4b16", "#2c6b3f", "#7a2848"];
// Each source's logo, made round once per page; null when it has none, which
// is asked again after a while (the site, or the session, may come back).
const ready = new Map<string, string | null>();
const RETRY_MS = 10 * 60 * 1000;
const SCAN = 64;
const OUT = 96;

// One hidden load per connector, shared by every tile showing it: a source can
// appear many times in a feed, but its logo is fetched and rounded only once.
type Listener = () => void;

interface LogoLoad {
  image: HTMLImageElement;
  listeners: Set<Listener>;
}

const loading = new Map<string, LogoLoad>();
const retries = new Map<string, ReturnType<typeof setTimeout>>();

function tone(name: string) {
  let hash = 0;
  for (const char of name) hash = (hash * 31 + char.codePointAt(0)!) >>> 0;
  return TONES[hash % TONES.length];
}

/** The connector whose site gives each source its logo: RSS sources only. */
export const logoIds = (connectors: Connector[]) =>
  new Map(
    groupSources(connectors)
      .filter((c) => c.kind === "rss")
      .map((c) => [c.source_namespace, c.connector_id]),
  );

/** The first letter of a name, past a leading article. */
export function initial(name: string) {
  const words = name
    .trim()
    .replace(/^(le|la|les|l’|l'|the)\s*/i, "")
    .split(/\s+/);
  return (words[0]?.[0] || "?").toUpperCase();
}

// Two scratch canvases, reused for every icon instead of two new ones each.
let scratch: {
  context: CanvasRenderingContext2D;
  draw: CanvasRenderingContext2D;
} | null = null;

function canvases() {
  if (scratch) return scratch;
  const scan = document.createElement("canvas");
  scan.width = scan.height = SCAN;
  const context = scan.getContext("2d", { willReadFrequently: true });
  const out = document.createElement("canvas");
  out.width = out.height = OUT;
  const draw = out.getContext("2d");
  if (!context || !draw) return null;
  scratch = { context, draw };
  return scratch;
}

/**
 * Fits a site icon in a circle. An icon on a plain background (its four
 * corners share one colour) is trimmed to its mark and centred on that
 * colour. Otherwise transparent margins are trimmed: a tile with solid
 * edges, rounded or not, fills the circle, and a lone mark sits on white.
 * Null for a blank icon.
 */
function round(image: HTMLImageElement) {
  const { naturalWidth: w, naturalHeight: h } = image;
  if (!w || !h) return image.src;
  const canvas = canvases();
  if (!canvas) return image.src;
  const { context, draw } = canvas;
  // The canvases are shared, so clear what a previous icon left behind.
  context.clearRect(0, 0, SCAN, SCAN);
  context.drawImage(image, 0, 0, SCAN, SCAN);
  const data = context.getImageData(0, 0, SCAN, SCAN).data;
  const at = (x: number, y: number) => (y * SCAN + x) * 4;
  const corners = [at(0, 0), at(SCAN - 1, 0), at(0, SCAN - 1), at(SCAN - 1, SCAN - 1)];
  const near = (i: number, j: number, tolerance: number) =>
    Math.abs(data[i] - data[j]) + Math.abs(data[i + 1] - data[j + 1]) + Math.abs(data[i + 2] - data[j + 2]) <
    tolerance;
  const plain =
    corners.every((i) => data[i + 3] > 200) &&
    corners.every((i) => near(i, corners[0], 48));
  const empty = (x: number, y: number) =>
    data[at(x, y) + 3] < 17 || (plain && near(at(x, y), corners[0], 60));
  let [x0, y0, x1, y1] = [SCAN, SCAN, -1, -1];
  for (let y = 0; y < SCAN; y++)
    for (let x = 0; x < SCAN; x++)
      if (!empty(x, y)) {
        x0 = Math.min(x0, x);
        y0 = Math.min(y0, y);
        x1 = Math.max(x1, x);
        y1 = Math.max(y1, y);
      }
  if (x1 < 0) return null;
  // The middle half of each edge, one pixel in from its antialiasing,
  // decides: rounded corners do not count.
  let edge = 0;
  let solid = 0;
  const count = (x: number, y: number) => {
    edge++;
    if (data[at(x, y) + 3] > 160) solid++;
  };
  const [qx, qy] = [(x1 - x0) / 4, (y1 - y0) / 4];
  for (let x = Math.round(x0 + qx); x <= x1 - qx; x++)
    [Math.min(y0 + 1, y1), Math.max(y1 - 1, y0)].forEach((y) => count(x, y));
  for (let y = Math.round(y0 + qy); y <= y1 - qy; y++)
    [Math.min(x0 + 1, x1), Math.max(x1 - 1, x0)].forEach((x) => count(x, y));
  const fill = !plain && edge > 0 && solid / edge >= 0.6;
  const [sx, sy] = [(x0 * w) / SCAN, (y0 * h) / SCAN];
  const [sw, sh] = [((x1 - x0 + 1) * w) / SCAN, ((y1 - y0 + 1) * h) / SCAN];
  draw.clearRect(0, 0, OUT, OUT);
  draw.imageSmoothingQuality = "high";
  if (!fill) {
    const [r, g, b] = plain ? data.slice(corners[0], corners[0] + 3) : [255, 255, 255];
    draw.fillStyle = `rgb(${r} ${g} ${b})`;
    draw.fillRect(0, 0, OUT, OUT);
  }
  // A mark fits inside the circle, corners included, with a margin.
  const scale = fill ? Math.max(OUT / sw, OUT / sh) : (OUT * 0.84) / Math.hypot(sw, sh);
  const [dw, dh] = [sw * scale, sh * scale];
  draw.drawImage(image, sx, sy, sw, sh, (OUT - dw) / 2, (OUT - dh) / 2, dw, dh);
  return draw.canvas.toDataURL("image/png");
}

function settle(connectorId: string, image: HTMLImageElement) {
  if (!ready.has(connectorId)) {
    try {
      ready.set(connectorId, round(image));
    } catch {
      // A tainted canvas (an SVG logo, say) cannot be read again: drop the
      // shared scratch pair so it does not poison the next logo's rounding.
      scratch = null;
      ready.set(connectorId, image.src);
    }
  }
  const load = loading.get(connectorId);
  loading.delete(connectorId);
  if (load) for (const listener of [...load.listeners]) listener();
}

function fail(connectorId: string) {
  if (!ready.has(connectorId)) {
    ready.set(connectorId, null);
    clearTimeout(retries.get(connectorId));
    retries.set(
      connectorId,
      setTimeout(() => {
        retries.delete(connectorId);
        ready.delete(connectorId);
      }, RETRY_MS),
    );
  }
  const load = loading.get(connectorId);
  loading.delete(connectorId);
  if (load) for (const listener of [...load.listeners]) listener();
}

/**
 * Joins the one load of a connector's logo, notifying `listener` when it
 * settles. The returned function leaves the load, so an unmounted tile keeps
 * neither a listener nor work behind.
 */
export function subscribeLogo(connectorId: string, listener: Listener) {
  if (ready.has(connectorId)) return () => {};
  let load = loading.get(connectorId);
  if (load) {
    load.listeners.add(listener);
  } else {
    const image = new Image();
    load = { image, listeners: new Set([listener]) };
    loading.set(connectorId, load);
    image.onload = () => settle(connectorId, image);
    image.onerror = () => fail(connectorId);
    // v=2: logos cached before the server passed over tiny icons are asked again.
    image.decoding = "async";
    image.src = `/demo/sources/logo/${encodeURIComponent(connectorId)}?v=2`;
  }
  return () => load!.listeners.delete(listener);
}

/**
 * A source's logo: the icon of the site behind an RSS source, fetched by the
 * demo server (which keeps none too small to show sharp), over a tile with the
 * source's initial while it loads or when the site has none. Decorative: the
 * source's name is always written beside.
 */
export const SourceLogo = memo(function SourceLogo({
  namespace,
  connectorId,
  size = "large",
}: {
  namespace: string;
  connectorId?: string;
  size?: "large" | "small";
}) {
  const [, changed] = useReducer((n: number) => n + 1, 0);
  const logo = connectorId ? ready.get(connectorId) : null;
  useEffect(() => {
    if (namespace === HAND_NAMESPACE || !connectorId) return;
    // A load may have settled between rendering and this effect: catch up.
    if (ready.has(connectorId)) {
      if (ready.get(connectorId) !== logo) changed();
      return;
    }
    return subscribeLogo(connectorId, changed);
  }, [namespace, connectorId, logo]);
  if (namespace === HAND_NAMESPACE)
    return (
      <span className="logo" data-size={size} data-kind="hand" aria-hidden="true">
        <NotePencil size={size === "large" ? 15 : 13} />
      </span>
    );
  // A search hit older than the feed: its source is not known here.
  if (!namespace)
    return <span className="logo" data-size={size} data-kind="unknown" aria-hidden="true" />;
  return (
    <span
      className="logo"
      data-size={size}
      style={{ background: tone(namespace) }}
      aria-hidden="true"
    >
      {initial(displayName(namespace))}
      {logo && <img src={logo} alt="" />}
    </span>
  );
});
