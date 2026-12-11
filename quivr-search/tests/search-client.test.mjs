import assert from "node:assert/strict";
import test from "node:test";
import { APIError, request, search } from "../src/lib/search.ts";
import { searchImages } from "../src/lib/images.ts";

test("search gives the engine's 25-second cap transport headroom", async (t) => {
  const deadline = t.mock.method(AbortSignal, "timeout", () => new AbortController().signal);
  t.mock.method(globalThis, "fetch", async () => Response.json({ items: [] }));

  await search("harbor", "lexical", "demo");
  await searchImages({ query_blob_id: "blob_seed" });

  assert.deepEqual(deadline.mock.calls.map((call) => call.arguments[0]), [35_000, 40_000]);
});

test("JSON reads localize proxy errors and preserve structured API errors", async (t) => {
  const cases = [
    [502, "text/html", "<p>Bad gateway</p>", 502],
    [504, "application/json", "", 504],
    [408, undefined, null, 408],
    [200, "application/json", "", 503],
    [200, "text/html", "{}", 503],
  ];
  let response;
  t.mock.method(globalThis, "fetch", async () => response);

  for (const [status, contentType, body, expected] of cases) {
    response = new Response(body, { status, headers: contentType ? { "Content-Type": contentType } : {} });
    await assert.rejects(request("/demo/explore/facets"), (error) => {
      assert.ok(error instanceof APIError);
      assert.equal(error.status, expected);
      assert.equal(error.retryable, true);
      assert.equal(error.message, "Connexion interrompue. Réessayez dans un instant.");
      return true;
    });
  }

  response = new Response(JSON.stringify({ code: "query_too_long", field: "query", retryable: false }), {
    status: 422,
    headers: { "Content-Type": "application/problem+json; charset=utf-8" },
  });
  await assert.rejects(request("/v0/search", {}), {
    status: 422,
    code: "query_too_long",
    field: "query",
    retryable: false,
    message: "Cette requête est trop longue. Raccourcissez-la.",
  });
});

test("WebKit body-read failure is localized unless its caller has cancelled", async (t) => {
  const pattern = new SyntaxError("The string did not match the expected pattern.");
  const caller = new AbortController();
  let cancel = false;
  t.mock.method(globalThis, "fetch", async () => {
    const response = Response.json({});
    t.mock.method(response, "json", async () => {
      if (cancel) caller.abort();
      throw pattern;
    });
    return response;
  });

  await assert.rejects(request("/demo/explore/facets"), (error) =>
    error instanceof APIError && error.status === 503 && error.retryable && error.message !== pattern.message);
  cancel = true;
  await assert.rejects(request("/demo/explore/facets", undefined, caller.signal), (error) => error === pattern);
});

test("without AbortSignal.any a JSON read handles both caller abort and deadline", async (t) => {
  // Some runtimes provide AbortSignal.any on the constructor. Mask it without
  // changing the fetch implementation's other uses of AbortSignal.
  const original = Object.getOwnPropertyDescriptor(AbortSignal, "any");
  Object.defineProperty(AbortSignal, "any", { configurable: true, value: undefined });
  t.after(() => Object.defineProperty(AbortSignal, "any", original));

  const deadline = new AbortController();
  t.mock.method(AbortSignal, "timeout", () => deadline.signal);
  const caller = new AbortController();
  let started = Promise.withResolvers();
  t.mock.method(globalThis, "fetch", async (_path, { signal }) =>
    new Promise((_resolve, reject) => {
      signal.addEventListener("abort", () => reject(signal.reason), { once: true });
      started.resolve();
    }),
  );
  const cancelled = request("/demo/explore/facets", undefined, caller.signal);
  await started.promise;
  const reason = new DOMException("Annulé", "AbortError");
  caller.abort(reason);
  await assert.rejects(cancelled, (error) => error === reason);

  started = Promise.withResolvers();
  const expired = request("/demo/explore/facets", undefined, new AbortController().signal);
  await started.promise;
  deadline.abort(new DOMException("Expiré", "TimeoutError"));
  await assert.rejects(expired, (error) => error instanceof APIError && error.status === 503 && error.retryable);
});
