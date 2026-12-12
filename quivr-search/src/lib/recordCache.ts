import type { ExplorePage, RecordDetail, VersionDetail } from "./explore.ts";
import { onExplorerScopeChange } from "./facetCache.ts";
import { request, requestSignal } from "./search.ts";

class Recent<T> {
  private values = new Map<string, { value: T; expires: number }>();

  private readonly limit: number;
  private readonly lifetime: number;

  constructor(limit: number, lifetime: number) {
    this.limit = limit;
    this.lifetime = lifetime;
  }

  get(key: string) {
    const entry = this.values.get(key);
    if (!entry) return undefined;
    this.values.delete(key);
    if (entry.expires <= Date.now()) return undefined;
    this.values.set(key, entry);
    return entry.value;
  }

  set(key: string, value: T) {
    this.values.delete(key);
    this.values.set(key, { value, expires: Date.now() + this.lifetime });
    if (this.values.size > this.limit) this.values.delete(this.values.keys().next().value!);
  }

  dropWhere(matches: (key: string, value: T) => boolean) {
    for (const [key, entry] of this.values) {
      if (matches(key, entry.value)) this.values.delete(key);
    }
  }

  clear() {
    this.values.clear();
  }
}

const records = new Recent<RecordDetail>(64, 30_000);
const versions = new Recent<VersionDetail>(26, 60_000);
class ExplorerPages extends Recent<{
  page: ExplorePage;
  lead: { byDate?: string; byRank?: string };
  parallel?: { page?: ExplorePage; elapsedMs: number };
}> {
  private scope = new AbortController();
  get signal() { return this.scope.signal; }

  startRead() {
    const read = new AbortController();
    this.signal.addEventListener("abort", () => read.abort(), { signal: read.signal, once: true });
    return read;
  }

  changeScope() {
    this.scope.abort();
    this.scope = new AbortController();
  }
}

export const recentExplore = new ExplorerPages(10, 15_000);

onExplorerScopeChange(() => {
  recentExplore.changeScope();
  clearExplorerCache();
});

export const fetchRecordDetail = (id: string, signal?: AbortSignal) =>
  request<RecordDetail>(`/demo/explore/records/${encodeURIComponent(id)}`, undefined, signal);

// An independently cancelled Version read still belongs to the readable
// scope in which it started, even if its caller hasn't unmounted yet.
export async function fetchVersion(record: string, version: string, signal?: AbortSignal) {
  const { combined, detach } = requestSignal(signal, recentExplore.signal);
  try {
    return await request<VersionDetail>(
      `/v0/records/${encodeURIComponent(record)}/versions/${encodeURIComponent(version)}`,
      undefined,
      combined,
    );
  } finally {
    detach();
  }
}

interface SharedRead<T> {
  promise: Promise<T>;
  controller: AbortController;
  readers: number;
}

const pendingRecords = new Map<string, SharedRead<RecordDetail>>();
const pendingVersions = new Map<string, SharedRead<VersionDetail>>();

function readShared<T>(
  key: string,
  pending: Map<string, SharedRead<T>>,
  load: (signal: AbortSignal) => Promise<T>,
  store: (value: T) => void,
  signal?: AbortSignal,
) {
  if (signal?.aborted) return Promise.reject(signal.reason);
  let shared = pending.get(key);
  if (!shared) {
    // A hover, preview and record page can use the same pending response.
    // The shared read owns its own signal: a caller's unmount never cancels
    // the upstream request while another reader still waits on it.
    const controller = new AbortController();
    const created: SharedRead<T> = {
      controller,
      readers: 0,
      promise: load(controller.signal).then((value) => {
        controller.signal.throwIfAborted();
        if (pending.get(key) === created) store(value);
        return value;
      }).finally(() => {
        if (pending.get(key) === created) pending.delete(key);
      }),
    };
    shared = created;
    pending.set(key, shared);
  }
  shared.readers += 1;
  if (!signal) return shared.promise;

  const current = shared;
  return new Promise<T>((resolve, reject) => {
    let settled = false;
    const detach = () => {
      settled = true;
      signal.removeEventListener("abort", abort);
    };
    const abort = () => {
      if (settled) return;
      detach();
      current.readers -= 1;
      // Only the last active reader removes and cancels the upstream read.
      // Deleting it first guarantees a reader joining right after starts a
      // fresh fetch instead of inheriting the aborted promise.
      if (current.readers === 0) {
        if (pending.get(key) === current) pending.delete(key);
        current.controller.abort();
      }
      reject(signal.reason);
    };
    signal.addEventListener("abort", abort, { once: true });
    current.promise.then(
      (value) => {
        if (settled) return;
        detach();
        resolve(value);
      },
      (error) => {
        if (settled) return;
        detach();
        reject(error);
      },
    );
  });
}

export function peekRecord(id: string, version?: string) {
  const detail = records.get(id);
  if (!version || detail?.version?.version_id === version) return detail;
}

export function loadRecord(id: string, version?: string, signal?: AbortSignal) {
  const cached = peekRecord(id, version);
  if (cached) return Promise.resolve(cached);
  return readShared(id, pendingRecords, (read) => fetchRecordDetail(id, read), (detail) => {
    records.set(id, detail);
    if (detail.version) rememberVersion(id, detail.version);
  }, signal);
}

const versionKey = (id: string, version: string) => JSON.stringify([id, version]);

export function peekVersion(id: string, version: string) {
  return versions.get(versionKey(id, version));
}

/** Keep a Version read elsewhere (for instance with its own AbortSignal). */
export function rememberVersion(id: string, value: VersionDetail) {
  versions.set(versionKey(id, value.version_id), value);
}

export function loadVersion(id: string, version: string, signal?: AbortSignal) {
  const key = versionKey(id, version);
  const cached = versions.get(key);
  return cached
    ? Promise.resolve(cached)
    : readShared(key, pendingVersions, (read) => fetchVersion(id, version, read), (value) => versions.set(key, value), signal);
}

function abortReads<T>(pending: Map<string, SharedRead<T>>, matches?: (key: string) => boolean) {
  for (const [key, read] of pending) {
    if (matches && !matches(key)) continue;
    pending.delete(key);
    read.controller.abort();
  }
}

// A refined result may have moved, changed Version or disappeared entirely.
// Only absence can mean a withdrawal and requires rechecking history too.
export function reconcileRecordCache(previous: ExplorePage, next: ExplorePage) {
  const missing = new Map(previous.items.map((row) => [row.record_id, row.version_id]));
  const corrected = new Map<string, string>();
  for (const { record_id, version_id } of next.items) {
    if (missing.has(record_id) && missing.get(record_id) !== version_id) corrected.set(record_id, version_id);
    missing.delete(record_id);
  }
  if (!missing.size && !corrected.size) return;
  const stale = (id: string, version?: string) =>
    missing.has(id) || (corrected.has(id) && corrected.get(id) !== version);
  const affected = (page?: ExplorePage) => !!page?.items.some((row) => stale(row.record_id, row.version_id));
  records.dropWhere((id, detail) => stale(id, detail.version?.version_id));
  recentExplore.dropWhere((_, { page, parallel }) => affected(page) || affected(parallel?.page));
  // Pending detail reads are shared by Record id alone. A new preview must
  // not join a read started before its correction.
  abortReads(pendingRecords, stale);
  if (!missing.size) return;
  const version = (key: string) => missing.has(JSON.parse(key)[0]);
  versions.dropWhere(version);
  abortReads(pendingVersions, version);
}

export function clearExplorerCache() {
  records.clear();
  versions.clear();
  recentExplore.clear();
  abortReads(pendingRecords);
  abortReads(pendingVersions);
}
