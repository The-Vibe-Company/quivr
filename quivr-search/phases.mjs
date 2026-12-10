// Where a search spends its time: the phases the engine reports in the
// Server-Timing header of each /v0/search answer, kept for the last searches
// the facade relayed. Read-only numbers for the Admin tab; nothing is stored.

const WINDOW = 500;

/** Split `input` on unquoted `delimiter`, respecting W3C/RFC 9110 quoted strings and `\"` escapes. */
function splitUnquoted(input, delimiter) {
  const parts = [];
  let start = 0;
  let inQuotes = false;
  let escaped = false;
  for (let i = 0; i < input.length; i++) {
    const ch = input[i];
    if (escaped) {
      escaped = false;
      continue;
    }
    if (inQuotes) {
      if (ch === "\\") escaped = true;
      else if (ch === '"') inQuotes = false;
      continue;
    }
    if (ch === '"') inQuotes = true;
    else if (ch === delimiter) {
      parts.push(input.slice(start, i));
      start = i + 1;
    }
  }
  parts.push(input.slice(start));
  return parts;
}

/** Split a quote-free input on `delimiter`: no quoted delimiter or escape can occur. */
const splitPlain = (input, delimiter) => input.split(delimiter);

/** Decode a token or quoted-string parameter value, returning null when malformed. */
function parseParamValue(raw) {
  const value = raw.trim();
  if (!value.startsWith('"')) return value;
  let out = "";
  let escaped = false;
  for (let i = 1; i < value.length; i++) {
    const ch = value[i];
    if (escaped) {
      out += ch;
      escaped = false;
      continue;
    }
    if (ch === "\\") {
      escaped = true;
      continue;
    }
    if (ch === '"') {
      return i === value.length - 1 ? out : null;
    }
    out += ch;
  }
  return null;
}

/** `routing;dur=1.5, encode;dur=4` as a null-prototype map { routing: 1.5, encode: 4 }. */
export function parseServerTiming(header) {
  const phases = Object.create(null);
  const text = String(header || "");
  const split = text.includes('"') ? splitUnquoted : splitPlain;
  for (const metric of split(text, ",")) {
    const [rawName, ...params] = split(metric, ";");
    const name = rawName.trim();
    if (!name) continue;
    let durRaw;
    for (const param of params) {
      const eq = param.indexOf("=");
      if (eq === -1) continue;
      if (param.slice(0, eq).trim().toLowerCase() === "dur") {
        durRaw = param.slice(eq + 1);
        break;
      }
    }
    if (durRaw === undefined) continue;
    const decoded = parseParamValue(durRaw);
    if (decoded === null) continue;
    const trimmed = decoded.trim();
    if (!trimmed) continue;
    const ms = Number(trimmed);
    if (Number.isFinite(ms) && ms >= 0) phases[name] = ms;
  }
  return phases;
}

/** Nearest-rank percentile of a sorted list. */
const percentile = (sorted, p) => sorted[Math.ceil(p * sorted.length) - 1];

const copySummary = (summary) => ({
  searches: summary.searches,
  phases: summary.phases.map((phase) => ({ ...phase })),
});

/** The last `size` searches, each phase's p50 and p95 over them. */
export function createPhaseWindow(size = WINDOW) {
  const capacity = Math.max(0, Math.floor(size));
  const searches = capacity > 0 ? new Array(capacity) : [];
  let start = 0;
  let count = 0;
  let revision = 0;
  let cachedRevision = -1;
  let cachedSummary;
  return {
    record(header) {
      const phases = parseServerTiming(header);
      if (!Object.keys(phases).length || capacity === 0) return;
      if (count < capacity) {
        searches[(start + count) % capacity] = phases;
        count++;
      } else {
        searches[start] = phases;
        start = (start + 1) % capacity;
      }
      revision++;
    },
    summary() {
      if (cachedRevision === revision) return copySummary(cachedSummary);
      const names = [];
      const seen = new Set();
      const values = new Map();
      for (let offset = 0; offset < count; offset++) {
        const search = searches[(start + offset) % capacity];
        for (const name of Object.keys(search)) {
          if (!seen.has(name)) {
            seen.add(name);
            names.push(name);
            values.set(name, []);
          }
          values.get(name).push(search[name]);
        }
      }
      cachedSummary = {
        searches: count,
        phases: names.map((name) => {
          const sorted = values.get(name).sort((a, b) => a - b);
          return {
            phase: name,
            p50_ms: percentile(sorted, 0.5),
            p95_ms: percentile(sorted, 0.95),
          };
        }),
      };
      cachedRevision = revision;
      return copySummary(cachedSummary);
    },
  };
}
