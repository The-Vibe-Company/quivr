const SEARCH_BUDGET_MS = 300;

function p95(samples) {
  const sorted = samples.toSorted((a, b) => a - b);
  // Nearest rank retains tail spikes in the fixed five-request sample.
  return sorted[Math.ceil(0.95 * sorted.length) - 1];
}

export function facetFailures(facets) {
  const failures = [];
  const asOf = facets?.as_of;
  if (typeof asOf !== "string" || !Number.isFinite(Date.parse(asOf))) {
    failures.push("Explorer facets response is missing a valid as_of timestamp.");
  }
  if (facets?.approximate === true) {
    failures.push("Explorer facets response reported approximate=true.");
  }
  return failures;
}

export function evaluateSearchLatency(searchSamples) {
  const failures = [];
  const measurements = Object.entries(searchSamples).map(([phase, samples]) => {
    const latency = p95(samples);
    const description = `Explorer search/hydrate ${phase} p95: ${latency.toFixed(2)} ms (${samples.length} requests).`;
    if (latency > SEARCH_BUDGET_MS) {
      failures.push(`${description} Budget exceeded (${SEARCH_BUDGET_MS} ms).`);
    }
    return description;
  });
  return { failures, measurements };
}
