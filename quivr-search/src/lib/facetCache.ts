import type { Facets } from "./explore.ts";

export interface CachedFacet {
  at: number;
  data: Facets;
}

// Only values survive an Explorer unmount. Each view owns its reads and queue.
export let browserFacetCache = new Map<string, CachedFacet>();

export function clearFacetCache() {
  browserFacetCache.clear();
  browserFacetCache = new Map();
}
