// Cache canonical immutable versions and source identities across BFF readers.
const MAX_ENTRIES = 5000;
const LOOKUP_LIMIT = 100;
const LOOKUP_RETRY_MS = 5 * 60_000;

class Recent extends Map {
  constructor(onRemove = () => {}) {
    super();
    this.onRemove = onRemove;
  }

  get(key) {
    const value = super.get(key);
    if (value !== undefined) {
      super.delete(key);
      super.set(key, value);
    }
    return value;
  }

  delete(key) {
    const value = super.get(key);
    if (!super.delete(key)) return false;
    this.onRemove(key, value);
    return true;
  }

  set(key, value) {
    this.delete(key);
    super.set(key, value);
    if (this.size > MAX_ENTRIES) this.delete(this.keys().next().value);
    return this;
  }
}

export function createRecordReads() {
  const versionsByRecord = new Map();
  const versions = new Recent((id, { recordId }) => {
    const ids = versionsByRecord.get(recordId);
    ids.delete(id);
    if (!ids.size) versionsByRecord.delete(recordId);
  });
  const sources = new Recent();
  const scopes = new Map();
  // A read begun before a withdrawal can still complete on another route.
  // Keep the last invalidation per Record, bounded like the other caches.
  const withdrawals = new Map();
  let revision = 0;
  let oldestTrustedRevision = 0;
  const droppedSince = (recordId, since) => since !== revision &&
    (since < oldestTrustedRevision || (withdrawals.get(recordId) ?? 0) > since);
  let lookupUnsupportedUntil = 0;

  function scopeOf(id) {
    if (!scopes.has(id)) scopes.set(id, new AbortController());
    return scopes.get(id).signal;
  }

  return {
    sources,
    getVersion(recordId, versionId) {
      const entry = versions.get(versionId);
      return entry?.recordId === recordId ? entry.data : undefined;
    },
    setVersion(recordId, versionId, data) {
      const corpusId = sources.get(recordId)?.corpus_id;
      if (!corpusId) return;
      versions.set(versionId, { recordId, corpusId, data });
      if (!versionsByRecord.has(recordId)) versionsByRecord.set(recordId, new Set());
      versionsByRecord.get(recordId).add(versionId);
    },
    dropRecord(recordId) {
      if (!recordId) return;
      sources.delete(recordId);
      for (const id of versionsByRecord.get(recordId) || []) versions.delete(id);
      withdrawals.delete(recordId);
      withdrawals.set(recordId, ++revision);
      if (withdrawals.size > MAX_ENTRIES) {
        const oldest = withdrawals.keys().next().value;
        oldestTrustedRevision = withdrawals.get(oldest);
        withdrawals.delete(oldest);
      }
    },
    get revision() {
      return revision;
    },
    droppedSince,
    // A caller after a withdrawal must not inherit the previous answer. An
    // unrelated withdrawal still allows two readers of this Record to join.
    flightKey(recordId, versionId) {
      return JSON.stringify([recordId, versionId, withdrawals.get(recordId) ?? oldestTrustedRevision]);
    },
    visible(items, since) {
      return since === revision ? items : items.filter((item) => !droppedSince(item?.record_id, since));
    },
    signal(ids, signal) {
      const signals = ids.map(scopeOf);
      if (signal) signals.push(signal);
      return signals.length === 1 ? signals[0] : AbortSignal.any(signals);
    },
    dropCorpora(ids) {
      for (const [id, source] of sources) {
        if (ids.has(source.corpus_id)) sources.delete(id);
      }
      for (const [id, entry] of versions) {
        if (ids.has(entry.corpusId)) versions.delete(id);
      }
      for (const id of ids) {
        const scope = scopes.get(id);
        scopes.delete(id);
        scope?.abort(Object.assign(new Error("La liste des corpus a changé. Réessayez."), { status: 409 }));
      }
    },
    // Retry slices individually on older engines or if a lookup cannot answer.
    async lookup(upstream, wanted, accept, timeout, signal) {
      signal?.throwIfAborted();
      if (!wanted.length || Date.now() < lookupUnsupportedUntil) return;
      for (let at = 0; at < wanted.length; at += LOOKUP_LIMIT) {
        const items = wanted.slice(at, at + LOOKUP_LIMIT);
        let response;
        try {
          response = await upstream("/v0/records/lookup", "POST", { items }, timeout, signal);
        } catch (error) {
          if (signal?.aborted) throw error;
          return;
        }
        signal?.throwIfAborted();
        const answers = response.data?.items;
        if ([404, 405, 501].includes(response.status) ||
            (response.status === 200 && (!Array.isArray(answers) || answers.length !== items.length))) {
          lookupUnsupportedUntil = Date.now() + LOOKUP_RETRY_MS;
          return;
        }
        if (response.status !== 200) return;
        answers.forEach((answer, index) => {
          const position = answer?.index;
          accept(items[Number.isInteger(position) && position >= 0 && position < items.length ? position : index], answer);
        });
      }
    },
  };
}
