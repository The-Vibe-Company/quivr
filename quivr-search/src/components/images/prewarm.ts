// The Lightbox's neighbor pre-warming: the previews either side of the image
// shown are fetched ahead, so ← and → paint at once. Bounded (only the
// neighbors load, and only the last few URLs are remembered), and every load
// still running when the viewer moves away or closes is cancelled. No DOM,
// no React: the image factory is injected, so the unit tests drive it.

/** The neighbors worth warming around index, the next one first: browsing goes forward more often. */
export function neighborIndices(index: number, length: number, radius = 1): number[] {
  const out: number[] = [];
  if (!(length > 0) || index < 0 || index >= length) return out;
  for (let step = 1; step <= radius; step++) {
    if (index + step < length) out.push(index + step);
    if (index - step >= 0) out.push(index - step);
  }
  return out;
}

/** What the prewarmer needs of an HTMLImageElement. */
export interface WarmImage {
  src: string;
  onload: ((this: never, event: never) => unknown) | null;
  onerror: ((this: never, event: never) => unknown) | null;
  removeAttribute(name: string): void;
  fetchPriority?: string;
  decoding?: string;
}

export interface Prewarmer {
  /**
   * Warm these URLs; cancel every other load still running, except those in
   * keep (the image now shown, whose bytes the viewer is reading).
   */
  sync(wanted: readonly string[], keep?: readonly string[]): void;
  /** Cancel every load still running. The prewarmer stays usable. */
  dispose(): void;
  /** Whether the URL finished loading and is still remembered. */
  warmed(url: string): boolean;
  /** The loads still running. */
  pending(): string[];
}

export function createPrewarmer({
  create = () => new Image() as unknown as WarmImage,
  limit = 24,
}: { create?: () => WarmImage; limit?: number } = {}): Prewarmer {
  const done = new Map<string, true>();
  const running = new Map<string, WarmImage>();
  const remember = (url: string) => {
    done.delete(url);
    done.set(url, true);
    while (done.size > limit) done.delete(done.keys().next().value as string);
  };
  const cancel = (url: string, image: WarmImage) => {
    image.onload = null;
    image.onerror = null;
    // Dropping the source aborts the request the browser still has in flight.
    image.removeAttribute("src");
    running.delete(url);
  };
  return {
    sync(wanted, keep = []) {
      const hold = new Set([...wanted, ...keep]);
      for (const [url, image] of [...running]) if (!hold.has(url)) cancel(url, image);
      for (const url of new Set(wanted)) {
        if (!url || running.has(url)) continue;
        if (done.has(url)) {
          remember(url);
          continue;
        }
        const image = create();
        const settle = (ok: boolean) => {
          if (running.get(url) !== image) return;
          running.delete(url);
          image.onload = null;
          image.onerror = null;
          if (ok) remember(url);
        };
        image.onload = () => settle(true);
        image.onerror = () => settle(false);
        image.fetchPriority = "low";
        image.decoding = "async";
        running.set(url, image);
        image.src = url;
      }
    },
    dispose() {
      for (const [url, image] of [...running]) cancel(url, image);
    },
    warmed: (url) => done.has(url),
    pending: () => [...running.keys()],
  };
}

/** Whether the reader asked the browser to save data: then nothing is fetched ahead. */
export function saveData(nav: unknown = typeof navigator === "undefined" ? undefined : navigator): boolean {
  return !!(nav as { connection?: { saveData?: boolean } } | undefined)?.connection?.saveData;
}
