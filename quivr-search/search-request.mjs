// The engine can spend 25 s on a search. Both facades share 35 s across
// all retries, fan-out and hydration, inside the browser's 40 s deadline.
export const SEARCH_TIMEOUT_MS = 35_000;
export const READ_TIMEOUT_MS = 15_000;

export const failure = (status, message, code) =>
  Object.assign(new Error(message), { status, ...(code ? { code } : {}) });

export function serializeError(error) {
  const status = error?.status || 503;
  return {
    status,
    code:
      error?.status && error?.code
        ? error.code
        : status === 503
          ? "demo_unavailable"
          : "demo_request_failed",
    message: error?.status
      ? error.message
      : "Le moteur est momentanément indisponible. Réessayez.",
    retryable: status === 503,
  };
}

export function createSearchBudget(signal) {
  const start = Date.now();
  // Optional work, such as advancing a listing, may end at the last good row.
  function remaining(cap = SEARCH_TIMEOUT_MS) {
    signal?.throwIfAborted();
    const elapsed = Math.max(0, Date.now() - start);
    return Math.max(0, Math.min(cap, SEARCH_TIMEOUT_MS - elapsed));
  }
  // A required request must never start with a fresh (or zero) timeout.
  function timeout(cap) {
    const ms = remaining(cap);
    if (!ms) throw failure(503, "La recherche est momentanément indisponible. Réessayez.");
    return ms;
  }
  return { remaining, timeout };
}

function awaitWaiter(entry, signal, timeout, ceiling = READ_TIMEOUT_MS) {
  if (signal?.aborted) {
    if (entry.waiters === 0 && !entry.done) entry.controller.abort(signal.reason);
    return Promise.reject(signal.reason);
  }
  entry.waiters++;
  let settled = false;
  let timer;
  let rejectWaiter;
  const release = (abortReason) => {
    if (settled) return;
    settled = true;
    if (timer !== undefined) clearTimeout(timer);
    if (signal) signal.removeEventListener("abort", onAbort);
    entry.waiters--;
    if (entry.waiters === 0 && abortReason !== undefined && !entry.done) {
      entry.controller.abort(abortReason);
    }
  };
  const onAbort = () => {
    const reason = signal.reason;
    release(reason);
    rejectWaiter(reason);
  };
  return new Promise((resolve, reject) => {
    rejectWaiter = reject;
    if (signal) signal.addEventListener("abort", onAbort, { once: true });
    if (Number.isFinite(timeout) && timeout < ceiling) {
      timer = setTimeout(() => {
        const err = Object.assign(new Error("timeout"), { name: "TimeoutError" });
        release(err);
        reject(err);
      }, Math.max(1, timeout));
      timer.unref?.();
    }
    entry.promise.then(
      (value) => {
        if (settled) return;
        release();
        resolve(value);
      },
      (error) => {
        if (settled) return;
        release();
        reject(error);
      },
    );
  });
}

// Coalesce concurrent reads under an independent AbortController and shared
// ceiling so one caller's abort or tighter timeout never cancels other joined
// callers. Upstream stops when every waiter detaches or the shared task fails.
export function coalesce(inFlight, key, signal, timeout, run, ceiling = READ_TIMEOUT_MS) {
  signal?.throwIfAborted();
  let entry = inFlight.get(key);
  if (!entry || entry.controller.signal.aborted) {
    const controller = new AbortController();
    entry = { controller, waiters: 0, done: false, promise: null };
    inFlight.set(key, entry);
    entry.promise = (async () => {
      try {
        return await run(controller.signal, ceiling);
      } catch (error) {
        // A failed fan-out can leave sibling reads and queued work behind.
        controller.abort(error);
        throw error;
      } finally {
        entry.done = true;
        if (inFlight.get(key) === entry) inFlight.delete(key);
      }
    })();
    entry.promise.catch(() => {});
  }
  return awaitWaiter(entry, signal, timeout, ceiling);
}

// Search, facet and listing keys all start with the authorized corpus ids.
export function abortCorpusReads(inFlight, ids) {
  for (const [key, entry] of inFlight) {
    const [scope] = JSON.parse(key);
    if (!scope.some((id) => ids.has(id))) continue;
    inFlight.delete(key);
    entry.controller.abort(failure(403, "Corpus non autorisé."));
  }
}
