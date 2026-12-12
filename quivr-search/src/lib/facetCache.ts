import type { Facets } from "./explore.ts";

export interface CachedFacet {
  at: number;
  data: Facets;
}

// Only values survive an Explorer unmount. Each view owns its reads and queue.
export let browserFacetCache = new Map<string, CachedFacet>();
let readableScope: string | undefined;
const scopeListeners = new Set<() => void>();

// Lazy Explorer caches register here so the initial page need not load them.
export function onExplorerScopeChange(invalidate: () => void) {
  scopeListeners.add(invalidate);
}

export function syncFacetScope(ids: Iterable<string>) {
  const next = JSON.stringify([...ids].sort());
  const changed = readableScope !== undefined && readableScope !== next;
  if (changed) clearExplorerScope();
  readableScope = next;
  return changed;
}

export function clearFacetCache() {
  browserFacetCache.clear();
  browserFacetCache = new Map();
}

export function clearExplorerScope() {
  readableScope = undefined;
  clearFacetCache();
  for (const invalidate of scopeListeners) invalidate();
}
