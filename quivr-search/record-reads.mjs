// Cache canonical immutable versions and source identities across BFF readers.
const MAX_ENTRIES = 5000;
const LOOKUP_LIMIT = 100;
const LOOKUP_RETRY_MS = 5 * 60_000;

class Recent extends Map {
  get(key) {
    const value = super.get(key);
    if (value !== undefined) this.set(key, value);
    return value;
  }

  set(key, value) {
    this.delete(key);
    super.set(key, value);
    if (this.size > MAX_ENTRIES) this.delete(this.keys().next().value);
    return this;
  }
}

export function createRecordReads() {
  const versions = new Recent();
  const sources = new Recent();
  let generation = 0;
  let scope = new AbortController();
  let lookupUnsupportedUntil = 0;

  return {
    versions,
    sources,
    generation: () => generation,
    signal: (signal) => signal ? AbortSignal.any([signal, scope.signal]) : scope.signal,
    clear() {
      generation++;
      const previous = scope;
      scope = new AbortController();
      versions.clear();
      sources.clear();
      previous.abort(Object.assign(new Error("La liste des corpus a changé. Réessayez."), { status: 409 }));
    },
    // Retry slices individually on older engines or if a lookup cannot answer.
    async lookup(upstream, wanted, accept, timeout, signal) {
      signal?.throwIfAborted();
      if (!wanted.length || Date.now() < lookupUnsupportedUntil) return;
      const started = generation;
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
        if (generation !== started) return;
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
