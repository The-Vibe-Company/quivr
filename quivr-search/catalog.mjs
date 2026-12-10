// An index of every article of one corpus the demo reads, so the demo's numbers cover
// all of them and not only the latest the feed keeps (THE-1038). It holds
// one small entry per Record: its source, current Version and acceptance
// time. The engine's listing does not return acceptance times, so the index
// lists the catalog one hour at a time (THE-1031's date listing) and dates
// each Record by its hour; the Records the feed reads (its latest articles
// and every live arrival) carry their exact time.
//
// The build is lazy: the first request for a number starts it, once the
// feed has read its latest articles, newest day first, with a few calls at a
// time, and numbers are served from what is indexed meanwhile (`building`). The feed's change stream keeps it current;
// it is rebuilt every few hours, and after the feed had to resynchronize, to
// catch what the stream cannot say.
//
// Topics need titles, which only Versions hold: each is read once, kept by
// Version id (Versions are immutable), and only for the periods asked.
// Versions are read a hundred at a time (POST /v0/records/lookup), and one
// by one on an engine without it.
//
// A day with at most a page of articles is listed in one call; its new
// articles are then dated exactly by one lookup of their Versions, which
// also gives their titles. A fuller day, or one the lookup cannot date, is
// listed one hour at a time.
import { describe, instant } from "./feed.mjs";
import { createRecordReads } from "./record-reads.mjs";
import { feedStats, filterOf, sourceStats } from "./stats.mjs";
import { topics } from "./topics.mjs";

const HOUR = 3600000;
const DAY = 24 * HOUR;
const CONCURRENCY = 4; // calls to the core at a time, as the day counts
const CHUNK_DAYS = 14;
const MAX_DAYS = 366;
const MAX_RECORDS = 200000;
const REBUILD_MS = 6 * HOUR;
const RETRY_MS = 30000;
const MAX_TITLES = 30000;
// Topics count at most the newest titles of a period of at most eight days
// (seven local days and a clock change), so one period never evicts itself.
export const TOPIC_TITLES = 20000;
const MAX_TOPIC_SPAN = 8 * DAY;
// A Version whose title could not be read is tried again after this.
const UNREADABLE_MS = 10 * 60000;
export const TOPICS = 10;
const TOPICS_FRESH_MS = 15000;
const TOPICS_TTL_MS = 60000;
// While titles are still being read, topics are counted again this often.
const TOPICS_PARTIAL_MS = 2000;
const MAX_CACHED = 100;
// Entries in one Record lookup, and in one listing page.
const LOOKUP = 100;
const PAGE = 100;

async function pool(items, limit, fn) {
  const queue = [...items];
  let head = 0;
  const worker = async () => {
    while (head < queue.length) {
      const item = queue[head];
      head += 1;
      if (item === undefined) return;
      await fn(item);
    }
  };
  await Promise.all(Array.from({ length: Math.min(limit, queue.length) }, worker));
  queue.length = 0;
  head = 0;
}

const utcDay = (t) => t - (t % DAY);

// At most `limit` calls at a time, whichever path makes them.
function limiter(limit) {
  let active = 0;
  const queue = [];
  let head = 0;
  const next = () => {
    if (head >= queue.length) {
      if (head) {
        queue.length = 0;
        head = 0;
      }
      return;
    }
    if (active >= limit) return;
    active += 1;
    const { task, resolve, reject } = queue[head];
    queue[head] = undefined;
    head += 1;
    task()
      .then(resolve, reject)
      .finally(() => {
        active -= 1;
        next();
      });
  };
  return (task) =>
    new Promise((resolve, reject) => {
      queue.push({ task, resolve, reject });
      next();
    });
}

// What a browser may ask for. Times are RFC 3339 instants, as for day counts.
const invalid = () =>
  Object.assign(new Error("Cette période n’est pas valide."), { status: 422 });
const time = (value) => {
  const t = instant(value);
  if (!t) throw invalid();
  return Date.parse(t);
};
const strings = (value, max) => {
  if (value === undefined) return [];
  if (
    !Array.isArray(value) ||
    value.length > max ||
    value.some((s) => typeof s !== "string" || !s || s.length > 256)
  )
    throw invalid();
  return value;
};
const MAX_BOUNDS = 26;
const MAX_FACETS = 100;
const MAX_READ = 2000;

/** Instants newest first, as "t0,t1,…" or a list: at most 26, decreasing. */
export function boundsOf(value) {
  if (value === undefined || value === null || value === "") return [];
  const list = typeof value === "string" ? value.split(",") : value;
  if (!Array.isArray(list) || list.length > MAX_BOUNDS) throw invalid();
  const times = list.map(time);
  if (times.some((t, i) => i && t >= times[i - 1])) throw invalid();
  return times;
}
function period(after, before) {
  const out = {};
  if (after !== undefined && after !== null) out.after = time(after);
  if (before !== undefined && before !== null) out.before = time(before);
  if (out.after !== undefined && out.before !== undefined && out.after >= out.before)
    throw invalid();
  return out;
}

/** The body of POST /demo/feed/stats. */
export function statsQuery(body) {
  if (!body || typeof body !== "object") throw invalid();
  if (body.read !== undefined && body.read !== "all" && body.read !== "unread")
    throw invalid();
  return {
    ...period(body.after, body.before),
    buckets: boundsOf(body.buckets),
    sources: strings(body.sources, MAX_FACETS),
    muted: strings(body.muted, MAX_FACETS),
    alerts: strings(body.alerts, MAX_FACETS),
    read: body.read || "all",
    since: body.since === undefined ? undefined : time(body.since),
    readIds: strings(body.read_ids, MAX_READ),
  };
}

/** The query of GET /demo/feed/topics: ?after&before, sources, muted, alerts. */
export function topicsQuery(params) {
  if (!params.get("after") || !params.get("before")) throw invalid();
  const list = (name) => strings(params.getAll(name), MAX_FACETS).sort();
  const span = period(params.get("after"), params.get("before"));
  if (span.before - span.after > MAX_TOPIC_SPAN) throw invalid();
  return {
    ...span,
    sources: list("source"),
    muted: list("muted"),
    alerts: list("alert"),
  };
}

export function createCatalog({ upstream: read, corpus, caught, ready = async () => {}, records }) {
  // The build and the title reader share the same few calls to the core.
  const slot = limiter(CONCURRENCY);
  const upstream = (...args) => slot(() => read(...args));
  // Versions read are shared with the other readers only when given their
  // cache; the catalog itself keeps titles alone.
  const reads = records || createRecordReads();
  // record id → { record_id, version_id, namespace, at, exact, seen }
  const entries = new Map();
  const titles = new Map();
  const wanted = new Map();
  // Versions whose title is being read: not asked for again meanwhile.
  const reading = new Set();
  const unreadable = new Map();
  // Records the stream withdrew, by when: a listing read before must not bring them back.
  const dropped = new Map();
  let generation = 0;
  let build = null;
  let builtAt = 0;
  let failedAt = 0;
  // When the feed last had to resynchronize: a build started before it is stale.
  let staleAt = 0;
  // The index is whole for every article accepted at or after this time.
  let completeAfter = Infinity;
  let pumping = false;
  // The newest MAX_RECORDS are indexed; older ones are left out (`partial`).
  let capped = false;

  const query = (extra) =>
    new URLSearchParams({ corpus_id: corpus, ...extra }).toString();
  const iso = (t) => new Date(t).toISOString();

  async function count(after, before) {
    const extra = {};
    if (after !== undefined) extra.accepted_after = iso(after);
    if (before !== undefined) extra.accepted_before = iso(before);
    const response = await upstream(`/v0/records/count?${query(extra)}`);
    if (response.status !== 200) throw new Error(`count: HTTP ${response.status}`);
    return response.data.count;
  }

  // A listed Record the index must date, or nothing when it is left out
  // or already known. `apply` is false to only look.
  function admit(record, asked, round, apply = true) {
    if (record.source?.corpus_id !== corpus) return;
    // The stream told of a newer state while this page was on its way.
    if ((dropped.get(record.record_id) ?? 0) >= asked) return;
    if (record.withdrawn || !record.current_version_id) {
      if (apply && entries.delete(record.record_id)) generation += 1;
      return;
    }
    const known = entries.get(record.record_id);
    const same = known?.version_id === record.current_version_id || known?.noted >= asked;
    if (!apply) return same ? undefined : record;
    if (round.listed >= MAX_RECORDS) {
      round.skipped += 1;
      return;
    }
    round.listed += 1;
    if (same) {
      known.seen = round.at;
      return;
    }
    return record;
  }
  function place(record, at, exact, round) {
    entries.set(record.record_id, {
      record_id: record.record_id,
      version_id: record.current_version_id,
      namespace: record.source?.namespace || "",
      at,
      exact,
      seen: round.at,
    });
    generation += 1;
  }

  async function list(after, before, cursor) {
    const extra = {
      order: "accepted_at_desc",
      accepted_after: iso(after),
      accepted_before: iso(before),
      limit: String(PAGE),
    };
    if (cursor) extra.page_cursor = cursor;
    const response = await upstream(`/v0/records?${query(extra)}`);
    if (response.status !== 200) throw new Error(`list: HTTP ${response.status}`);
    return response.data;
  }

  // Every Record accepted in one hour, dated by that hour unless the index
  // already knows its exact time for the same Version.
  async function listHour(start, round) {
    let cursor;
    do {
      const asked = Date.now();
      const page = await list(start, start + HOUR, cursor);
      for (const record of page.items) {
        const listed = admit(record, asked, round);
        if (listed) place(listed, start, false, round);
      }
      cursor = page.next_page_cursor;
    } while (cursor);
  }

  // A day of at most a page in one listing, its new Records dated exactly
  // by their Versions; false when the day must be listed by the hour.
  async function listDay(day, round) {
    const asked = Date.now();
    const page = await list(day, day + DAY);
    if (page.next_page_cursor || page.items.length > PAGE) return false;
    const fresh = page.items.filter((record) => admit(record, asked, round, false));
    const dated = new Map();
    for (const { entry, version } of await versions(
      fresh.map((record) => ({ record_id: record.record_id, version_id: record.current_version_id })),
    )) {
      const at = Date.parse(version?.accepted_at);
      if (Number.isNaN(at)) continue;
      dated.set(entry.record_id, at);
      try {
        // Titles are kept for the newest articles, not pushed out by older ones.
        if (titles.size < MAX_TITLES)
          remember(entry.version_id, describe({ record_id: entry.record_id }, version).title);
      } catch {
        // An undescribable Version still dates its Record.
      }
    }
    if (dated.size < fresh.length) return false;
    for (const record of page.items) {
      const listed = admit(record, asked, round);
      if (!listed) continue;
      // Known when looked at, and trimmed since by a live arrival: dated by its day.
      const at = dated.get(listed.record_id);
      place(listed, at ?? day, at !== undefined, round);
    }
    return true;
  }

  // The Versions of entries ({record_id, version_id}) that could be read,
  // as {entry, version}; `error` is set when the engine answered that the
  // entry cannot be read, and `version` is missing when it did not answer.
  async function versions(list) {
    const out = [];
    const pending = [];
    for (const entry of list) {
      const cached = reads.getVersion(entry.record_id, entry.version_id);
      if (cached) out.push({ entry, version: cached });
      else pending.push(entry);
    }
    const chunks = [];
    for (let at = 0; at < pending.length; at += LOOKUP) chunks.push(pending.slice(at, at + LOOKUP));
    await pool(chunks, CONCURRENCY, async (chunk) => {
      const answered = new Set();
      await reads.lookup(upstream, chunk, (entry, item) => {
        if (answered.has(entry)) return;
        answered.add(entry);
        const record = item?.record;
        if (
          record && !record.withdrawn &&
          record.source?.corpus_id === corpus &&
          item.version?.version_id === entry.version_id
        ) {
          if (records) {
            reads.sources.set(entry.record_id, record.source);
            reads.setVersion(entry.record_id, entry.version_id, item.version);
          }
          out.push({ entry, version: item.version });
        } else out.push({ entry, error: true });
      });
      for (const entry of chunk) if (!answered.has(entry)) out.push({ entry });
    });
    return out;
  }

  // Newest day first: a day's hours are listed once Quivr counts articles
  // in it, and the index is whole down to that day once it is done.
  async function run() {
    // The feed's first catalog scan goes first: the page shows sooner, and
    // the index starts with the latest articles' exact times and titles.
    await ready();
    const round = { at: Date.now(), listed: 0, skipped: 0 };
    const first = !builtAt;
    let top = utcDay(round.at) + DAY;
    let older = 0;
    for (let done = 0; done < MAX_DAYS; done += CHUNK_DAYS) {
      const days = Array.from({ length: CHUNK_DAYS }, (_, i) => top - (i + 1) * DAY);
      const counts = new Map();
      await pool([...days, "older"], CONCURRENCY, async (day) => {
        if (day === "older") older = await count(undefined, days.at(-1));
        else counts.set(day, await count(day, day + DAY));
      });
      for (const day of days) {
        const n = counts.get(day);
        if (n && (n > PAGE || !(await listDay(day, round)))) {
          const hours = Array.from({ length: 24 }, (_, i) => day + (23 - i) * HOUR).filter(
            (hour) => hour <= round.at,
          );
          await pool(hours, CONCURRENCY, (hour) => listHour(hour, round));
        }
        if (first) completeAfter = day;
      }
      top = days.at(-1);
      if (!older || round.listed >= MAX_RECORDS) break;
    }
    // Older Records were left out: past the cap, or older than a year.
    capped = round.skipped > 0 || older > 0;
    // What the listing no longer holds, and the feed did not note since,
    // was withdrawn or left the corpus.
    for (const [id, entry] of entries)
      if (entry.seen !== round.at && !(entry.exact && entry.noted >= round.at)) {
        entries.delete(id);
        generation += 1;
      }
    completeAfter = -Infinity;
    builtAt = Date.now();
    if (staleAt < round.at) staleAt = 0;
  }

  /** Starts the build when none ran, or rebuilds an old or stale index. */
  function ensure() {
    const now = Date.now();
    if (build) return;
    if (builtAt && !staleAt && now - builtAt < REBUILD_MS) return;
    if (failedAt && now - failedAt < RETRY_MS) return;
    build = run()
      .catch((error) => {
        failedAt = Date.now();
        console.warn(`Index: build interrupted (${error.message})`);
      })
      .finally(() => {
        build = null;
      });
  }

  // Live arrivals past the cap push the oldest entries out, a batch at a time.
  function trim() {
    if (entries.size <= MAX_RECORDS * 1.05) return;
    const oldest = [...entries.values()].sort((a, b) => a.at - b.at);
    for (const entry of oldest.slice(0, entries.size - MAX_RECORDS)) entries.delete(entry.record_id);
    capped = true;
    generation += 1;
  }

  // Only the first build leaves numbers short: a rebuild keeps serving the
  // index it replaces.
  const status = () => ({
    building: !builtAt,
    partial: capped,
    complete_after: Number.isFinite(completeAfter) ? iso(Math.max(completeAfter, 0)) : null,
  });

  // Titles of the Versions asked for and not known yet, read in the
  // background a few lookups at a time.
  async function pump() {
    if (pumping) return;
    pumping = true;
    try {
      while (wanted.size) {
        const batch = [...wanted.values()].slice(0, CONCURRENCY * LOOKUP);
        for (const entry of batch) {
          wanted.delete(entry.version_id);
          reading.add(entry.version_id);
        }
        try {
          const single = [];
          const read = await versions(
            batch.map(({ record_id, version_id }) => ({ record_id, version_id })),
          );
          for (const { entry, version, error } of read) {
            if (version) learn(entry, version);
            else if (error) unread(entry);
            else single.push(entry);
          }
          // What no lookup answered (an older engine) is read alone.
          await pool(single, CONCURRENCY, async (entry) => {
            const response = await upstream(
              `/v0/records/${encodeURIComponent(entry.record_id)}/versions/${encodeURIComponent(entry.version_id)}`,
            ).catch(() => ({ status: 503 }));
            if (response.status === 200) learn(entry, response.data);
            else unread(entry);
          });
        } finally {
          for (const entry of batch) reading.delete(entry.version_id);
        }
        generation += 1;
      }
    } finally {
      pumping = false;
    }
  }
  // A Version read: its title, and its Record's exact time.
  function learn(entry, version) {
    let title;
    try {
      title = describe({ record_id: entry.record_id }, version).title;
    } catch {
      // A Version that cannot be described counts as unreadable too.
    }
    if (title === undefined) return unread(entry);
    remember(entry.version_id, title);
    const exact = Date.parse(version.accepted_at);
    const known = entries.get(entry.record_id);
    if (known?.version_id === entry.version_id && !Number.isNaN(exact)) {
      known.at = exact;
      known.exact = true;
    }
  }
  function unread(entry) {
    unreadable.delete(entry.version_id);
    unreadable.set(entry.version_id, Date.now());
    if (unreadable.size > MAX_TITLES) unreadable.delete(unreadable.keys().next().value);
  }
  function remember(version, title) {
    titles.delete(version);
    titles.set(version, title);
    if (titles.size > MAX_TITLES) titles.delete(titles.keys().next().value);
  }

  // Matches of the demo's alerts, by record id.
  async function matchedMap() {
    try {
      const map = await caught();
      return map instanceof Map ? map : new Map(Object.entries(map || {}));
    } catch {
      return new Map();
    }
  }

  // The known titles of a period's articles (the newest TOPIC_TITLES) with
  // their times, and
  // whether some are still being read or were left out.
  async function periodTitles(q) {
    const now = Date.now();
    const matched = q.alerts.length ? await matchedMap() : new Map();
    const keep = filterOf({ ...q, read: "all" }, matched);
    let period = [];
    for (const entry of entries.values()) if (keep(entry)) period.push(entry);
    const truncated = period.length > TOPIC_TITLES;
    if (truncated) period = period.sort((a, b) => b.at - a.at).slice(0, TOPIC_TITLES);
    const known = [];
    let missing = 0;
    for (const entry of period) {
      if (now - (unreadable.get(entry.version_id) ?? -Infinity) < UNREADABLE_MS) continue;
      const title = titles.get(entry.version_id);
      if (title !== undefined) known.push({ title, at: entry.at });
      else {
        missing += 1;
        if (wanted.size < MAX_TITLES && !reading.has(entry.version_id))
          wanted.set(entry.version_id, entry);
      }
    }
    if (missing)
      pump().catch((error) => console.warn(`Index: titles not read (${error.message})`));
    return {
      known,
      building: status().building || missing > 0,
      partial: capped || truncated,
    };
  }

  const topicsCache = new Map();
  // Topic reads on their way, so concurrent misses share one run.
  const topicsInFlight = new Map();
  async function topicsOf(q, key) {
    const now = Date.now();
    const hit = topicsCache.get(key);
    const age = hit ? now - hit.at : Infinity;
    if (
      hit &&
      (hit.value.building
        ? age < TOPICS_PARTIAL_MS
        : age < TOPICS_FRESH_MS || (age < TOPICS_TTL_MS && hit.generation === generation))
    )
      return hit.value;
    const pending = topicsInFlight.get(key);
    if (pending) return pending;
    const work = (async () => {
      try {
        const { known, building, partial } = await periodTitles(q);
        const value = {
          items: topics(known.map((k) => k.title), TOPICS),
          ...status(),
          building,
          partial,
          as_of: iso(now),
        };
        topicsCache.delete(key);
        topicsCache.set(key, { at: now, generation, value });
        if (topicsCache.size > MAX_CACHED) topicsCache.delete(topicsCache.keys().next().value);
        return value;
      } finally {
        topicsInFlight.delete(key);
      }
    })();
    topicsInFlight.set(key, work);
    return work;
  }

  return {
    /** An article the feed read: its exact time, title and current Version. */
    note(item) {
      const at = Date.parse(item.received_at || "");
      if (Number.isNaN(at)) return;
      const known = entries.get(item.record_id);
      entries.set(item.record_id, {
        record_id: item.record_id,
        version_id: item.version_id,
        namespace: item.namespace,
        at,
        exact: true,
        noted: Date.now(),
        seen: known?.seen,
      });
      remember(item.version_id, item.title);
      generation += 1;
      trim();
    },
    /** A Record withdrawn, or gone from the corpus. */
    drop(id) {
      dropped.delete(id);
      dropped.set(id, Date.now());
      if (dropped.size > 10000) dropped.delete(dropped.keys().next().value);
      if (entries.delete(id)) generation += 1;
    },
    /** The feed resynchronized: what the stream missed shows at the next rebuild. */
    invalidate() {
      staleAt = Date.now();
    },
    /** POST /demo/feed/stats: the Fil's counts for a filter. */
    async feed(q) {
      ensure();
      const matched = await matchedMap();
      return { ...feedStats(entries.values(), q, matched), ...status() };
    },
    /** GET /demo/feed/topics: the topics of a period. */
    async topics(q) {
      ensure();
      return topicsOf(q, JSON.stringify(q));
    },
    /** The titles topics count for a period, to merge with other corpora's. */
    async titles(q) {
      ensure();
      return { ...status(), ...(await periodTitles(q)) };
    },
    /** GET /demo/sources/stats: each source's numbers. */
    async sources(bounds) {
      ensure();
      const matched = await matchedMap();
      return { sources: sourceStats(entries.values(), bounds, matched), ...status() };
    },
    /**
     * The time and source of each article the alerts caught, and how many
     * articles arrived since each alert started (or since the oldest indexed).
     */
    alerts(list) {
      ensure();
      const namespaces = [];
      const index = new Map();
      const records = {};
      for (const id of Object.keys(list.matched || {})) {
        const entry = entries.get(id);
        if (!entry) continue;
        if (!index.has(entry.namespace)) {
          index.set(entry.namespace, namespaces.length);
          namespaces.push(entry.namespace);
        }
        records[id] = [entry.version_id, index.get(entry.namespace), Math.round(entry.at / 1000)];
      }
      // Alert starts in the order asked; a missing or unusable date counts
      // from the oldest article, as the index does.
      const starts = list.items.map((alert) => Date.parse(alert.created_at || ""));
      // Only finite starts become buckets, ascending and unique. An article
      // counts toward every bucket up to its insertion point, so one binary
      // search per article and a suffix sum over the buckets replace the
      // per-article scan of every alert.
      const sortedStarts = [...new Set(starts.filter(Number.isFinite))].sort((a, b) => a - b);
      const counted = new Array(sortedStarts.length + 1).fill(0);
      let oldest = Infinity;
      for (const entry of entries.values()) {
        if (entry.at < oldest) oldest = entry.at;
        if (!sortedStarts.length || entry.at < sortedStarts[0]) continue;
        let lo = 0;
        let hi = sortedStarts.length;
        while (lo < hi) {
          const mid = (lo + hi) >> 1;
          if (sortedStarts[mid] <= entry.at) lo = mid + 1;
          else hi = mid;
        }
        counted[lo] += 1;
      }
      // arrivedAt[j] counts articles at or after sortedStarts[j].
      const arrivedAt = new Array(sortedStarts.length);
      for (let j = sortedStarts.length - 1; j >= 0; j -= 1) {
        arrivedAt[j] = counted[j + 1];
        counted[j] += counted[j + 1];
      }
      const arrived = starts.map((start) => {
        if (!Number.isFinite(start)) return entries.size;
        let lo = 0;
        let hi = sortedStarts.length;
        while (lo < hi) {
          const mid = (lo + hi) >> 1;
          if (sortedStarts[mid] < start) lo = mid + 1;
          else hi = mid;
        }
        return arrivedAt[lo];
      });
      return {
        ...list,
        items: list.items.map((alert, i) => ({ ...alert, arrived: arrived[i] })),
        dated: {
          namespaces,
          records,
          oldest: Number.isFinite(oldest) ? iso(oldest) : null,
          ...status(),
        },
      };
    },
  };
}
