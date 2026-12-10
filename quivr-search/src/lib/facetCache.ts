import type { Facets } from "./explore.ts";

export interface CachedFacet {
  at: number;
  data: Facets;
}

// Only values survive an Explorer unmount. Each view owns its reads and queue.
export let browserFacetCache = new Map<string, CachedFacet>();
let readableScope: string | undefined;

export function syncFacetScope(ids: Iterable<string>) {
  const next = JSON.stringify([...ids].sort());
  if (readableScope !== undefined && readableScope !== next) clearFacetCache();
  readableScope = next;
}

export function clearFacetCache() {
  readableScope = undefined;
  browserFacetCache.clear();
  browserFacetCache = new Map();
}
