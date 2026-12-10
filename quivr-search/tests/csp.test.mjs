import assert from "node:assert/strict";
import test from "node:test";
import { buildPageCsp, parseThumbnailImgOrigins } from "../csp.mjs";

const DEFAULT_CSP =
  "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'";

test("parseThumbnailImgOrigins returns empty list for unset or blank inputs without warnings", () => {
  const warnings = [];
  for (const input of [undefined, null, "", "   ", " , , \t "]) {
    assert.deepEqual(parseThumbnailImgOrigins(input, (t) => warnings.push(t)), []);
  }
  assert.deepEqual(warnings, []);
});

test("parseThumbnailImgOrigins accepts strict http(s)://host[:port] origins, canonicalizes, and deduplicates", () => {
  const warnings = [];
  const parsed = parseThumbnailImgOrigins(
    " HTTPS://Storage.Example:443 , http://127.0.0.1:9000 , https://storage.example , http://media.example:80 , http://[::1]:9001 ",
    (token) => warnings.push(token),
  );
  assert.deepEqual(parsed, [
    "https://storage.example",
    "http://127.0.0.1:9000",
    "http://media.example",
    "http://[::1]:9001",
  ]);
  assert.deepEqual(warnings, []);
});

test("parseThumbnailImgOrigins rejects wildcards, schemes, paths, credentials, whitespace, and CSP injection tokens", () => {
  const rejected = [
    "*",
    "https:",
    "http:",
    "https://*",
    "https://*.example.com",
    "javascript:",
    "javascript:alert(1)",
    "data:",
    "data:image/png;base64,AA==",
    "blob:https://storage.example/id",
    "ftp://files.example",
    "file:///etc/passwd",
    "https://storage.example/",
    "https://storage.example/bucket",
    "https://storage.example/bucket/thumb.jpg",
    "https://storage.example?sig=1",
    "https://storage.example#frag",
    "https://user:pass@storage.example",
    "https://storage.example 'unsafe-inline'",
    "https://storage.example; script-src *",
    "https://storage.example\nhttps://other.example",
    "https://storage.example\thttps://other.example",
    "https://a.example,https://b.example",
    "https://storage.example\u0000",
    "https://storage.example\u001f",
    "https://storage.example\u007f",
    "http://127.0.0.1:0",
    "https://",
    "https://:443",
    "https:storage.example",
    "/relative/path",
    "//protocol-relative.example",
    "not-a-url",
  ];
  const warnings = [];
  const parsed = parseThumbnailImgOrigins(
    [...rejected, "https://allowed.example:8443"],
    (token) => warnings.push(token),
  );
  assert.deepEqual(parsed, ["https://allowed.example:8443"]);
  assert.deepEqual(warnings, rejected);

  // Comma-separated string input also rejects all invalid tokens and keeps only exact origins.
  const csvWarnings = [];
  const csvParsed = parseThumbnailImgOrigins(
    "*, https:, javascript:alert(1), data:, https://storage.example/path, https://ok.example",
    (token) => csvWarnings.push(token),
  );
  assert.deepEqual(csvParsed, ["https://ok.example"]);
  assert.deepEqual(csvWarnings, [
    "*",
    "https:",
    "javascript:alert(1)",
    "data:",
    "https://storage.example/path",
  ]);
});

test("buildPageCsp keeps img-src 'self' data: unchanged by default and appends only exact validated origins", () => {
  assert.equal(buildPageCsp(), DEFAULT_CSP);
  assert.equal(buildPageCsp(""), DEFAULT_CSP);
  assert.equal(buildPageCsp(["*", "https:", "https://bad.example/path"]), DEFAULT_CSP);

  assert.equal(
    buildPageCsp("https://storage.example, *, https://bad.example/path, http://127.0.0.1:9000"),
    "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https://storage.example http://127.0.0.1:9000; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'",
  );
});
