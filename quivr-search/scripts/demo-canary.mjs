import { randomUUID } from "node:crypto";
import { appendFileSync } from "node:fs";
import { evaluateFacetSnapshot, evaluateSearchLatency } from "./demo-canary-evaluation.mjs";

const FACETS_PATH = "/demo/explore/facets";
const SEARCH_PATH = "/demo/explore";
const SEARCH_TERMS = ["économie", "culture", "science", "énergie", "sport"];
const REQUEST_TIMEOUT_MS = 10_000;

function demoBase(value) {
  if (!value?.trim()) {
    throw new Error("Missing DEMO_URL. Set the DEMO_URL repository variable in GitHub Actions settings.");
  }
  const url = URL.parse(value);
  if (url?.protocol !== "https:" || url.username || url.password) {
    throw new Error("DEMO_URL must be an HTTPS base URL without credentials.");
  }
  return url;
}

async function runCanary(report) {
  const base = demoBase(process.env.DEMO_URL);
  const password = process.env.DEMO_PASSWORD;
  let cookie;

  async function request(path, params, { cold = false, body } = {}) {
    const url = new URL(base);
    url.pathname = base.pathname.replace(/\/+$/, "") + path;
    url.search = params ? new URLSearchParams(params).toString() : "";
    const headers = { Accept: "application/json" };
    if (cookie) headers.Cookie = cookie;
    if (cold) headers["Cache-Control"] = "no-cache";
    if (body) {
      headers.Origin = base.origin;
      headers["Content-Type"] = "application/json";
    }

    const signal = AbortSignal.timeout(REQUEST_TIMEOUT_MS);
    const started = performance.now();
    let response;
    let text;
    try {
      response = await fetch(url, { method: body ? "POST" : "GET", body, headers, redirect: "manual", signal });
      text = await response.text();
    } catch {
      const reason = signal.aborted ? `timed out after ${REQUEST_TIMEOUT_MS} ms` : "request failed";
      throw new Error(`${path}: ${reason}.`);
    }

    const latency = performance.now() - started;
    if (response.status !== 200) {
      const authHint = response.status === 401 ? " Check the existing DEMO_PASSWORD secret if the demo requires login." : "";
      throw new Error(`${path}: expected HTTP 200, got ${response.status}.${authHint}`);
    }
    try {
      return { data: JSON.parse(text), headers: response.headers, latency };
    } catch {
      throw new Error(`${path}: expected a JSON response.`);
    }
  }

  if (password) {
    const login = await request("/demo/login", undefined, { body: JSON.stringify({ password }) });
    cookie = login.headers.getSetCookie()
      .find((value) => value.startsWith("quivr_demo="))?.split(";", 1)[0];
    if (!login.data?.authenticated || !cookie) throw new Error("/demo/login: missing authenticated demo session.");
  }

  // Match the first unfiltered Explorer batch for the default All corpora view.
  const { data: facets } = await request(FACETS_PATH, {
    corpora: "*",
    fields: "metadata.language,metadata.subjects,metadata.country",
    accuracy: "fast",
  }, { cold: true });
  const snapshot = evaluateFacetSnapshot(facets, Date.now());
  report.failures.push(...snapshot.failures);
  report.measurements.push(...snapshot.measurements);

  const cold = [];
  const warm = [];
  for (const q of SEARCH_TERMS) {
    // The unique URL bypasses HTTP caches. The facade can still reuse its own
    // cached search for the term. Repeat immediately to sample the warm path.
    const params = { corpora: "*", q, _canary: randomUUID() };
    for (const [phase, samples] of [["cold", cold], ["warm", warm]]) {
      const sample = await request(SEARCH_PATH, params, { cold: phase === "cold" });
      if (!Array.isArray(sample.data?.items)) {
        throw new Error(`${SEARCH_PATH}: expected items[] in the ${phase} search response.`);
      }
      samples.push({
        clientMs: sample.latency,
        serverTiming: sample.headers.get("Server-Timing"),
      });
    }
  }

  const search = evaluateSearchLatency({ cold, warm });
  report.failures.push(...search.failures);
  report.measurements.push(...search.measurements);
}

const report = { failures: [], measurements: [] };
try {
  await runCanary(report);
} catch (error) {
  report.failures.push(error.message);
}
const { failures, measurements } = report;
const status = failures.length ? "FAILED" : "PASSED";
const lines = [`Live demo performance canary: ${status}`, ...measurements, ...failures];
console.log(lines.join("\n"));
if (process.env.GITHUB_STEP_SUMMARY) {
  appendFileSync(process.env.GITHUB_STEP_SUMMARY, `## ${lines[0]}\n\n${lines.slice(1).map((line) => `- ${line}`).join("\n")}\n`);
}
if (failures.length) process.exitCode = 1;
