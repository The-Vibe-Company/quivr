// One bounded cache per facade and modality. An older corpus can refuse
// the whole mixed search even when the other corpora can answer it.
import { rejectionCode } from "./explore-filters.mjs";

const MAX_REFUSALS = 64;
const FRESH_MS = 30_000;
const STALE_MS = 10 * 60_000;

// A metadata refusal or an overly broad filter says nothing about a
// narrower query. Only modality failures can cross predicate boundaries.
const applies = (reason, body) =>
  !body.filter?.metadata?.length || reason === "modality_filter_unavailable";

export function createModalityCache({ upstream, records, refusal, probeTimeout, onRecovery }) {
  const entries = new Map();

  function remember(id, response, body) {
    // The encoder or profile may reject this input while accepting another.
    // Keep this distinction before mapping failures to user-facing reasons.
    if (rejectionCode(response) === "unsupported_search") return false;
    const reason = refusal(response);
    if (!reason || !applies(reason, body)) return false;
    entries.delete(id);
    entries.set(id, { reason, until: Date.now() + FRESH_MS });
    if (entries.size > MAX_REFUSALS) entries.delete(entries.keys().next().value);
    return true;
  }

  // Detached from the browser, but still scoped to the corpus and the
  // request's predicates. A late probe cannot replace a newer decision.
  async function revalidate(id, entry, body) {
    if (entry.probing) return;
    entry.probing = true;
    const scope = records.signal([id]);
    const { include_media: _omit, ...request } = body;
    let response;
    try {
      response = await upstream("/v0/search", "POST", { ...request, corpus_ids: [id], limit: 1 }, probeTimeout, scope);
    } catch {
      // Transport failures do not confirm a capability refusal.
    }
    if (entries.get(id) !== entry) return;
    if (!scope.aborted && response && remember(id, response, body)) return;
    entries.delete(id);
    onRecovery?.(id);
  }

  function split(ids, body) {
    const now = Date.now();
    const candidates = [];
    const skipped = [];
    const stale = [];
    for (const id of ids) {
      const entry = entries.get(id);
      if (!entry || !applies(entry.reason, body)) {
        candidates.push(id);
      } else if (entry.until > now) {
        skipped.push({ corpus_id: id, fields: [], reason: entry.reason });
      } else if (entry.until + STALE_MS > now) {
        stale.push([id, entry]);
      } else {
        entries.delete(id);
        candidates.push(id);
      }
    }
    // A stale hint must never leave the request with no corpus to search.
    if (candidates.length) {
      for (const [id, entry] of stale) {
        void revalidate(id, entry, body);
        skipped.push({ corpus_id: id, fields: [], reason: entry.reason });
      }
    } else {
      for (const [id] of stale) {
        entries.delete(id);
        candidates.push(id);
      }
    }
    return { candidates, skipped };
  }

  return { split, remember, forget: (id) => entries.delete(id) };
}
