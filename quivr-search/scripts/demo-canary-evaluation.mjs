import { parseServerTiming } from "../phases.mjs";

const SEARCH_BUDGET_MS = 300;
const MAX_SNAPSHOT_AGE_DAYS = 7;
const MS_PER_DAY = 86_400_000;
const SNAPSHOT_TIMESTAMP = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;

function p95(samples) {
  const sorted = samples.toSorted((a, b) => a - b);
  // Nearest rank retains tail spikes in the fixed five-request sample.
  return sorted[Math.ceil(0.95 * sorted.length) - 1];
}

function snapshotTime(value) {
  if (typeof value !== "string" || !SNAPSHOT_TIMESTAMP.test(value)) return NaN;
  // Date.parse can normalize impossible calendar dates or an hour of 24.
  const wallTime = value.slice(0, 19);
  const calendar = new Date(`${wallTime}Z`);
  if (!Number.isFinite(calendar.getTime()) || !calendar.toISOString().startsWith(wallTime)) return NaN;
  return Date.parse(value);
}

export function evaluateFacetSnapshot(facets, nowMs) {
  const failures = [];
  const measurements = [`Explorer facets approximate=${facets?.approximate === true}.`];
  const asOf = facets?.as_of;
  const timestamp = snapshotTime(asOf);
  if (!Number.isFinite(timestamp)) {
    failures.push("Explorer facets response is missing a valid as_of timestamp.");
    return { failures, measurements };
  }
  const ageDays = (nowMs - timestamp) / MS_PER_DAY;
  const age = `Explorer facets snapshot age: ${ageDays.toFixed(2)} days (as_of=${asOf}).`;
  measurements.push(age);
  if (ageDays > MAX_SNAPSHOT_AGE_DAYS) {
    failures.push(`Explorer facets snapshot is older than ${MAX_SNAPSHOT_AGE_DAYS} days (as_of=${asOf}).`);
  }
  return { failures, measurements };
}

export function evaluateSearchLatency(searchSamples) {
  const failures = [];
  const measurements = [];
  for (const [phase, samples] of Object.entries(searchSamples)) {
    const label = `Explorer search/hydrate ${phase}`;
    const clientP95 = p95(samples.map(({ clientMs }) => clientMs));
    measurements.push(`${label} client p95: ${clientP95.toFixed(2)} ms (${samples.length} requests).`);

    const coreTimes = [];
    for (const [index, { serverTiming }] of samples.entries()) {
      const { core } = parseServerTiming(serverTiming);
      if (core === undefined) {
        const reason = serverTiming
          ? "Server-Timing is missing a valid core;dur=... metric."
          : "missing Server-Timing header (expected core;dur=...).";
        failures.push(`${label} sample ${index + 1}: ${reason}`);
      } else {
        coreTimes.push(core);
      }
    }
    if (coreTimes.length !== samples.length) continue;

    const serverP95 = p95(coreTimes);
    const description = `${label} server p95 (core): ${serverP95.toFixed(2)} ms (${samples.length} requests).`;
    measurements.push(description);
    if (serverP95 > SEARCH_BUDGET_MS) {
      failures.push(`${description} Budget exceeded (${SEARCH_BUDGET_MS} ms).`);
    }
  }
  return { failures, measurements };
}
