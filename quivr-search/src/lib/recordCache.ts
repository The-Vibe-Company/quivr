import {
  fetchRecordDetail,
  fetchVersion,
  type ExplorePage,
  type RecordDetail,
  type VersionDetail,
} from "./explore.ts";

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

  clear() {
    this.values.clear();
  }
}

const records = new Recent<RecordDetail>(64, 30_000);
const versions = new Recent<VersionDetail>(26, 60_000);
export const recentExplore = new Recent<{
  page: ExplorePage;
  lead: { byDate?: string; byRank?: string };
  parallel?: { page?: ExplorePage; elapsedMs: number };
}>(10, 15_000);
const pendingRecords = new Map<string, Promise<RecordDetail>>();
const pendingVersions = new Map<string, Promise<VersionDetail>>();

function readShared<T>(
  key: string,
  pending: Map<string, Promise<T>>,
  load: () => Promise<T>,
  store: (value: T) => void,
) {
  const existing = pending.get(key);
  if (existing) return existing;
  // A hover, preview and record page can use the same pending response.
  // Each mounted reader decides for itself when to stop using the result.
  const read = load().then((value) => {
    if (pending.get(key) === read) store(value);
    return value;
  }).finally(() => {
    if (pending.get(key) === read) pending.delete(key);
  });
  pending.set(key, read);
  return read;
}

export function peekRecord(id: string, version?: string) {
  const detail = records.get(id);
  if (!version || detail?.version?.version_id === version) return detail;
}

export function loadRecord(id: string, version?: string) {
  const cached = peekRecord(id, version);
  if (cached) return Promise.resolve(cached);
  return readShared(id, pendingRecords, () => fetchRecordDetail(id), (detail) => {
    records.set(id, detail);
    if (detail.version)
      versions.set(versionKey(id, detail.version.version_id), detail.version);
  });
}

const versionKey = (id: string, version: string) => JSON.stringify([id, version]);

export function peekVersion(id: string, version: string) {
  return versions.get(versionKey(id, version));
}

/** Keep a Version read elsewhere (for instance with its own AbortSignal). */
export function rememberVersion(id: string, value: VersionDetail) {
  versions.set(versionKey(id, value.version_id), value);
}

export function loadVersion(id: string, version: string) {
  const key = versionKey(id, version);
  const cached = versions.get(key);
  return cached
    ? Promise.resolve(cached)
    : readShared(key, pendingVersions, () => fetchVersion(id, version), (value) => versions.set(key, value));
}

export function clearExplorerCache() {
  records.clear();
  versions.clear();
  recentExplore.clear();
  pendingRecords.clear();
  pendingVersions.clear();
}
