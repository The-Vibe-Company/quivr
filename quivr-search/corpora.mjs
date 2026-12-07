// The corpora the demo reads (THE-1335): the demo corpus, created by the
// demo itself, and the corpora QUIVR_DEMO_CORPORA names, found through the
// engine by name or id. Nothing here outlives a reset of the engine's
// databases: a demo corpus that is gone is forgotten and created again, and
// the names are revalidated on explicit refresh or when the cache expires.
const NAME = "Espace démo";
const MAX_PAGES = 50;
const CONFIGURED_TTL_MS = 60_000;
const CHECK_MS = 30_000;
const REFRESH_MS = 25_000;
const RETRY_MS = 2_000;

const failure = (status, message) => Object.assign(new Error(message), { status });

export function demoCorpora({ upstream, configured = "", onDropped = () => {} }) {
  const entries = [...new Set(configured.split(",").map((entry) => entry.trim()).filter(Boolean))];
  let demo;
  // The last successful existence check and any refresh in flight.
  let checked;
  // The configured corpora found, and the lookup that refreshes them.
  let found = [];
  let expiresAt;
  let lookup;

  /** Every corpus the key can read whose id or name is an entry, and the entries that match none. */
  async function resolve() {
    const listed = [];
    let cursor = "";
    for (let page = 0; page < MAX_PAGES; page++) {
      const query = new URLSearchParams({ limit: "100" });
      if (cursor) query.set("page_cursor", cursor);
      const response = await upstream(`/v0/corpora?${query}`);
      if (response.status !== 200) throw failure(503, `HTTP ${response.status}`);
      listed.push(...response.data.items.filter((corpus) => !corpus.archived));
      cursor = response.data.next_page_cursor;
      if (!cursor) break;
    }
    const matches = (entry) => listed.filter((c) => c.corpus_id === entry || c.name === entry);
    return {
      ids: [...new Set(entries.flatMap((entry) => matches(entry).map((c) => c.corpus_id)))],
      missing: entries.filter((entry) => !matches(entry).length),
    };
  }
  function replace(ids) {
    const dropped = found.filter((id) => !ids.includes(id));
    found = ids;
    if (dropped.length) onDropped(dropped);
  }

  function refresh() {
    if (lookup) return lookup;
    const current = resolve()
      .then((result) => {
        // A reset invalidates any lookup started against the old corpus list.
        if (lookup !== current) return refresh();
        expiresAt = Date.now() + CONFIGURED_TTL_MS;
        replace(result.ids);
        return result;
      })
      .finally(() => {
        if (lookup === current) lookup = undefined;
      });
    lookup = current;
    return current;
  }
  function forget(id) {
    if (demo !== id) return;
    demo = undefined;
    checked = undefined;
    // The configured corpora may be gone too: they are looked up again.
    if (expiresAt !== undefined) expiresAt = 0;
    lookup = undefined;
    onDropped([id]);
  }

  return {
    /** The demo corpus's id once known. */
    demo: () => demo,
    /** The demo corpus's id, creating it (idempotently) when it is not known. */
    async ready() {
      if (demo) return demo;
      const response = await upstream("/v0/corpora", "POST", {
        name: NAME,
        idempotency_key: "quivr-web-demo.v1",
      });
      if (response.status !== 201) throw failure(503, "La démo se prépare. Réessayez dans un instant.");
      demo = response.data.corpus_id;
      checked = { at: Date.now() };
      return demo;
    },
    /** The demo corpus first, then the configured ones; fresh looks the names up again. */
    async readable({ fresh = false } = {}) {
      const id = await this.ready();
      if (!entries.length) return [id];
      if (fresh || expiresAt === undefined || Date.now() >= expiresAt) {
        try {
          await refresh();
        } catch (error) {
          if (expiresAt === undefined) throw error;
          if (Date.now() >= expiresAt) replace([]);
        }
      }
      if (demo !== id) return this.readable();
      return [id, ...found.filter((other) => other !== id)];
    },
    /** Refresh during the last five seconds of freshness, then wait at expiry. */
    confirm({ fresh = false } = {}) {
      const id = demo;
      if (!id) return Promise.resolve(true);
      const now = Date.now();
      const check = checked;
      const age = now - check.at;
      const unavailable = () => failure(503, "La démo se prépare. Réessayez dans un instant.");
      if (!fresh && age < REFRESH_MS) return Promise.resolve(true);
      if (!fresh && !check.promise && now < check.retryAt)
        return age >= CHECK_MS ? Promise.reject(unavailable()) : Promise.resolve(true);
      check.promise ??= Promise.resolve()
        .then(() => upstream(`/v0/corpora/${encodeURIComponent(id)}`))
        .catch(() => null)
        .then((response) => {
          if (response?.status === 404) {
            if (checked === check) forget(id);
            return false;
          }
          if (response?.status === 200) {
            check.at = Date.now();
            check.retryAt = undefined;
            return true;
          }
          // Preserve the identity on a transient failure and retry soon.
          check.retryAt = Date.now() + RETRY_MS;
          return null;
        })
        .finally(() => { check.promise = undefined; });
      if (!fresh && age < CHECK_MS) return Promise.resolve(true);
      return check.promise.then((there) => {
        if (there === null && age >= CHECK_MS) throw unavailable();
        return there ?? true;
      });
    },
    /** The startup check: one line naming QUIVR_DEMO_CORPORA when an entry matches no corpus. */
    async check() {
      if (!entries.length) return "";
      try {
        const { missing } = await refresh();
        if (!missing.length) return "";
        const named = missing.map((entry) => JSON.stringify(entry)).join(", ");
        return `QUIVR_DEMO_CORPORA: no corpus readable with QUIVR_API_KEY is named or identified ${named}; the demo leaves them out.`;
      } catch (error) {
        return `QUIVR_DEMO_CORPORA could not be checked: the engine did not list its corpora (${error.message}).`;
      }
    },
  };
}
