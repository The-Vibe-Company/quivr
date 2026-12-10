import { test } from "node:test";
import assert from "node:assert/strict";
import http from "node:http";
import { once } from "node:events";
import {
  advertisedFeeds,
  asFeed,
  feedGuard,
  feedLinks,
  imageType,
  pageIcons,
  pageManifest,
  parseSuggestions,
  rasterSize,
  publicAddress,
} from "../feeds.mjs";

// Synthetic documents only; nothing here names a real publisher.
const RSS = `<?xml version="1.0"?><!-- comment --><rss version="2.0"><channel><title>Example &amp; Co <![CDATA[News]]></title><item><title>Item</title></item></channel></rss>`;
const ATOM = `<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom"><title type="text">Atom example</title><entry><title>Entry</title></entry></feed>`;
const SITE = `<!doctype html><html><head><title>Example site</title>
<link rel="stylesheet" href="/style.css">
<link rel="alternate" type="application/rss+xml" title="Main feed" href="/feeds/main.xml">
<link type='application/atom+xml' rel='alternate home' href='https://feeds.example.org/atom'>
<link rel="alternate" type="application/rss+xml" href="/feeds/main.xml">
<link rel="alternate" type="text/html" href="/other">
<link rel="alternate" type="application/rss+xml" href="javascript:alert(1)">
</head><body></body></html>`;

test("only public unicast addresses pass, as in internal/netguard", () => {
  for (const ip of ["93.184.216.34", "8.8.8.8", "2606:4700::1111", "::ffff:8.8.8.8"])
    assert.equal(publicAddress(ip), true, ip);
  for (const ip of [
    "127.0.0.1",
    "10.1.2.3",
    "172.16.0.1",
    "192.168.1.1",
    "169.254.169.254",
    "100.64.0.1",
    "0.0.0.0",
    "198.18.0.1",
    "203.0.113.9",
    "224.0.0.1",
    "255.255.255.255",
    "::",
    "::1",
    "fe80::1",
    "fd00::1",
    "2001:db8::1",
    "ff02::1",
    "::ffff:127.0.0.1",
    "::ffff:7f00:1",
    "[::1]",
    "fe80::1%eth0",
    "not-an-ip",
  ])
    assert.equal(publicAddress(ip), false, ip);
});

test("feed documents are recognised with their title", () => {
  assert.deepEqual(asFeed(RSS), { title: "Example & Co News" });
  assert.deepEqual(asFeed(ATOM), { title: "Atom example" });
  assert.deepEqual(
    asFeed('{"version":"https://jsonfeed.org/version/1.1","title":"JSON example"}', "application/feed+json"),
    { title: "JSON example" },
  );
  assert.equal(asFeed(SITE), null);
  assert.equal(asFeed('{"hello":1}', "application/json"), null);
});

test("advertised feeds are resolved, deduplicated and filtered", () => {
  assert.deepEqual(advertisedFeeds(SITE, new URL("https://www.example.org/news/")), [
    { url: "https://www.example.org/feeds/main.xml", title: "Main feed" },
    { url: "https://feeds.example.org/atom", title: "Example site" },
  ]);
  assert.deepEqual(advertisedFeeds("<html></html>", new URL("https://example.org")), []);
});

test("hostile pages parse in linear time", () => {
  // Unclosed constructs repeated to the 2 MiB body cap used to make the
  // patterns quadratic and block the facade for minutes.
  const size = 2 << 20;
  const base = new URL("https://example.org/");
  for (const unit of ["<link", "<link rel=alternate ", "<title>", "<!--", "<?", "<![CDATA["]) {
    const page = unit.repeat(Math.ceil(size / unit.length));
    const started = performance.now();
    advertisedFeeds(page, base);
    pageIcons(page, base);
    feedLinks(page, "", base);
    feedLinks("<rss>" + page, "", base);
    asFeed(page);
    asFeed("<rss>" + page);
    asFeed("<!--" + page);
    assert.ok(performance.now() - started < 1500, `${unit} took too long`);
  }
});

test("suggestions keep valid entries only", () => {
  const warnings = [];
  const warn = (message) => warnings.push(message);
  assert.deepEqual(parseSuggestions("", warn), []);
  assert.deepEqual(parseSuggestions("nope", warn), []);
  assert.deepEqual(parseSuggestions('{"title":"x"}', warn), []);
  assert.deepEqual(
    parseSuggestions(
      JSON.stringify([
        { title: " Example news ", url: "https://news.example.org/rss" },
        { title: "No url" },
        { title: "Bad scheme", url: "ftp://example.org/feed" },
        { title: "Credentials", url: "https://user:pass@example.org/feed" },
      ]),
      warn,
    ),
    [{ title: "Example news", url: "https://news.example.org/rss" }],
  );
  assert.equal(warnings.length, 5);
});

test("discovery follows the page, refuses private hops and reports clear errors", async (t) => {
  let other;
  const server = http.createServer((req, res) => {
    const send = (status, type, body, headers = {}) => {
      res.writeHead(status, { "Content-Type": type, ...headers });
      res.end(body);
    };
    if (req.url === "/site") send(200, "text/html", SITE.replace("https://feeds.example.org/atom", "/feeds/atom"));
    else if (req.url === "/feeds/main.xml") send(200, "application/rss+xml", RSS);
    else if (req.url === "/moved") send(301, "text/plain", "", { Location: "/feeds/main.xml" });
    else if (req.url === "/to-private") send(302, "text/plain", "", { Location: `http://127.0.0.1:${other}/` });
    else if (req.url === "/to-metadata") send(302, "text/plain", "", { Location: "http://169.254.169.254/latest" });
    else if (req.url === "/loop") send(302, "text/plain", "", { Location: "/loop" });
    else if (req.url === "/nowhere") send(302, "text/plain", "");
    else if (req.url === "/plain") send(200, "text/html", "<html><title>No feed</title></html>");
    else if (req.url === "/broken") send(500, "text/plain", "boom");
    else send(404, "text/plain", "missing");
  });
  const second = http.createServer((req, res) => res.end(RSS));
  server.listen(0, "127.0.0.1");
  second.listen(0, "127.0.0.1");
  await Promise.all([once(server, "listening"), once(second, "listening")]);
  other = second.address().port;
  t.after(() => {
    server.close();
    second.close();
  });
  const base = `http://127.0.0.1:${server.address().port}`;
  const guard = feedGuard({ privateOrigins: [base, "not a url"] });
  const code = async (promise) => {
    try {
      await promise;
    } catch (error) {
      return error.code;
    }
    return "ok";
  };

  assert.deepEqual(await guard.discover(`${base}/site`), {
    feeds: [
      { url: `${base}/feeds/main.xml`, title: "Main feed" },
      { url: `${base}/feeds/atom`, title: "Example site" },
    ],
  });
  assert.deepEqual(await guard.discover(`  ${base}/moved `), {
    feeds: [{ url: `${base}/feeds/main.xml`, title: "Example & Co News" }],
  });
  assert.equal(await code(guard.discover(`${base}/to-private`)), "private_address");
  assert.equal(await code(guard.discover(`${base}/to-metadata`)), "private_address");
  assert.equal(await code(guard.discover(`${base}/loop`)), "unreachable");
  assert.equal(await code(guard.discover(`${base}/nowhere`)), "unreachable");
  assert.equal(await code(guard.discover(`${base}/plain`)), "no_feed");
  assert.equal(await code(guard.discover(`${base}/nothing`)), "not_found");
  assert.equal(await code(guard.discover(`${base}/broken`)), "unreachable");
  assert.equal(await code(guard.discover("example.org")), "invalid_url");
  assert.equal(await code(guard.discover("ftp://example.org/feed")), "invalid_url");
  assert.equal(await code(guard.discover("http://user:pw@example.org/")), "invalid_url");
  for (const target of [
    "http://localhost/feed",
    "http://app.localhost/feed",
    "http://10.0.0.1/feed",
    "http://[::1]/feed",
    "http://[::ffff:127.0.0.1]/feed",
    `http://127.0.0.1:${other}/`,
  ]) {
    assert.equal(await code(guard.discover(target)), "private_address", target);
    assert.equal(await code(guard.check(target)), "private_address", target);
  }
  assert.equal(await code(guard.check(`${base}/feeds/main.xml`)), "ok");
  // Without the exemption, the local server is refused like any private address.
  assert.equal(await code(feedGuard().discover(`${base}/site`)), "private_address");

  // Names are judged on every address they resolve to, when checking and
  // when connecting: one private answer refuses the whole name.
  const answers = {
    "public.test": [{ address: "93.184.216.34", family: 4 }],
    "mixed.test": [
      { address: "93.184.216.34", family: 4 },
      { address: "10.0.0.7", family: 4 },
    ],
    "loop.test": [{ address: "::1", family: 6 }],
  };
  const resolved = feedGuard({
    resolve: (name, options, callback) =>
      answers[name]
        ? callback(null, answers[name])
        : callback(Object.assign(new Error("nx"), { code: "ENOTFOUND" })),
  });
  assert.equal(await code(resolved.check("https://public.test/feed")), "ok");
  assert.equal(await code(resolved.check("https://mixed.test/feed")), "private_address");
  assert.equal(await code(resolved.check("https://loop.test/feed")), "private_address");
  assert.equal(await code(resolved.check("https://missing.test/feed")), "unreachable");
  assert.equal(await code(resolved.discover("http://mixed.test/")), "private_address");
  assert.equal(await code(resolved.discover("http://loop.test/")), "private_address");
});

test("a mid-body stall settles the request instead of hanging", { timeout: 2000 }, async (t) => {
  const server = http.createServer((req, res) => {
    res.writeHead(200, { "Content-Type": "application/rss+xml", "Content-Length": "1000" });
    res.write("<rss>");
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => server.close());
  const base = `http://127.0.0.1:${server.address().port}`;
  const guard = feedGuard({ privateOrigins: [base] });
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const originalGet = http.get;
  let bodyStarted;
  const received = new Promise((resolve) => (bodyStarted = resolve));
  http.get = function (...args) {
    const request = originalGet.apply(this, args);
    request.once("response", (response) => response.once("data", bodyStarted));
    return request;
  };
  const realNow = Date.now;
  let clockReads = 0;
  Date.now = () => (clockReads++ === 0 ? 0 : 9850);
  try {
    const pending = guard.discover(`${base}/feed`);
    await received;
    const started = performance.now();
    t.mock.timers.tick(200);
    await assert.rejects(pending, { code: "unreachable" });
    assert.ok(performance.now() - started < 500, "the timeout must settle the promise");
  } finally {
    Date.now = realNow;
    http.get = originalGet;
  }
});

const PNG = Buffer.from("89504e470d0a1a0a0000000d49484452", "hex");
// A PNG header for the given size.
const png = (width, height) => {
  const bytes = Buffer.alloc(24);
  PNG.copy(bytes);
  bytes.writeUInt32BE(width, 16);
  bytes.writeUInt32BE(height, 20);
  return bytes;
};
const SVG = Buffer.from(`<?xml version="1.0"?>\n<svg xmlns="http://www.w3.org/2000/svg" width="96" height="96"><path d="M0 0h96v96H0z"/></svg>`);

test("a feed names its site and image, and a page its icons, best first", () => {
  const base = new URL("https://news.example.org/feeds/main.xml");
  assert.deepEqual(
    feedLinks(
      `<rss><channel><title>T</title><atom:link rel="self" href="/feeds/main.xml"/><link>https://www.example.org/news/</link><image><url>/img/logo.png</url></image><item><link>https://www.example.org/a</link></item></channel></rss>`,
      "application/rss+xml",
      base,
    ),
    {
      site: new URL("https://www.example.org/news/"),
      image: new URL("https://news.example.org/img/logo.png"),
      article: new URL("https://www.example.org/a"),
    },
  );
  assert.deepEqual(
    feedLinks(`<feed><link rel="self" href="/atom"/><link href="https://example.org/"/><icon>/i.png</icon><entry/></feed>`, "", base),
    { site: new URL("https://example.org/"), image: new URL("https://news.example.org/i.png") },
  );
  assert.deepEqual(
    feedLinks('{"version":"https://jsonfeed.org/version/1.1","home_page_url":"https://example.org/","icon":"javascript:x"}', "application/feed+json", base),
    { site: new URL("https://example.org/") },
  );
  const page = `<head><link rel="icon" href="/favicon.ico"><link rel="icon" type="image/svg+xml" href="/icon.svg">
<link rel="icon" sizes="192x192" href="/icon-192.png"><link rel="apple-touch-icon" href="/touch.png"><link rel="mask-icon" href="/m.svg"></head>`;
  assert.deepEqual(
    pageIcons(page, new URL("https://example.org/")).map((u) => u.pathname),
    ["/touch.png", "/icon.svg", "/icon-192.png", "/favicon.ico"],
  );
  assert.equal(
    pageManifest('<link rel="icon" href="/i.png"><link rel="manifest" href="/app.json?v=2">', new URL("https://example.org/")).href,
    "https://example.org/app.json?v=2",
  );
  assert.equal(imageType(PNG), "image/png");
  assert.deepEqual(rasterSize(png(180, 120), "image/png"), { width: 180, height: 120 });
  // An icon file: its largest image; 0 stands for 256.
  const ico = Buffer.from("0000010002001010000000000000000000000000000000000000000000000000000000000000", "hex");
  assert.deepEqual(rasterSize(ico, "image/x-icon"), { width: 256, height: 256 });
  assert.equal(rasterSize(SVG, "image/svg+xml"), null);
  // An SVG only when served as one, and without anything that could run.
  assert.equal(imageType(SVG, "image/svg+xml"), "image/svg+xml");
  assert.equal(
    imageType(Buffer.from('\uFEFF<!-- c --><!DOCTYPE svg PUBLIC "-//W3C//DTD SVG 1.1//EN" "x"><svg width="9"></svg>'), "image/svg+xml; charset=utf-8"),
    "image/svg+xml",
  );
  assert.equal(imageType(SVG), null);
  assert.equal(imageType(PNG, "image/svg+xml"), null);
  // Many comments ahead of a non-SVG root: read at once, not backtracked over.
  assert.equal(imageType(Buffer.from("<!--a-->".repeat(40) + "<html>"), "image/svg+xml"), null);
  // A stylesheet instruction and an internal subset may precede the root;
  // an unclosed subset ends the scan.
  const svg = (text) => imageType(Buffer.from(text), "image/svg+xml");
  assert.equal(svg('<?xml version="1.0"?><?xml-stylesheet href="a.css"?><!DOCTYPE svg [ <!ENTITY a "b"> ]><svg/>'), "image/svg+xml");
  assert.equal(svg("<?x?><!DOCTYPE svg [ <svg/>"), null);
  // A link scheme hidden behind character references or blanks still counts.
  assert.equal(svg('<svg><a href="&#106;avascript:x()"/></svg>'), null);
  assert.equal(svg('<svg><a href="java\tscript:x()"/></svg>'), null);
  // An entity built from entities, even behind a ">" in a quoted value.
  assert.equal(svg('<!DOCTYPE svg [<!ENTITY a "x"><!ENTITY b ">&a;&a;">]><svg/>'), null);
  assert.equal(imageType(Buffer.from("<svg xmlns='http://www.w3.org/2000/svg' onload='x()'/>"), "image/svg+xml"), null);
  assert.equal(imageType(Buffer.from("<svg><script>x()</script></svg>"), "image/svg+xml"), null);
  assert.equal(imageType(Buffer.from("<html>not an image</html>"), "image/svg+xml"), null);
});

test("a source's logo comes from its site's icons, an SVG only when served as one and inert", async (t) => {
  const server = http.createServer((req, res) => {
    const send = (status, type, body) => {
      res.writeHead(status, { "Content-Type": type });
      res.end(body);
    };
    const host = `http://${req.headers.host}`;
    if (req.url === "/rss") send(200, "application/rss+xml", `<rss><channel><link>${host}/home</link><item/></channel></rss>`);
    else if (req.url === "/home") send(200, "text/html", `<link rel="apple-touch-icon" href="/fake.png"><link rel="icon" sizes="64x64" href="/real.png">`);
    else if (req.url === "/fake.png") send(200, "image/png", "<svg onload=alert(1)>");
    else if (req.url === "/real.png") send(200, "image/png", PNG);
    else if (req.url === "/bare") send(200, "application/rss+xml", "<rss><channel><item/></channel></rss>");
    // A tiny icon first: too small to show sharp, the next one is kept.
    else if (req.url === "/tiny-first") send(200, "application/rss+xml", `<rss><channel><link>${host}/tiny-home</link><item/></channel></rss>`);
    else if (req.url === "/tiny-home") send(200, "text/html", '<link rel="apple-touch-icon" href="/tiny.png"><link rel="icon" sizes="64x64" href="/big.png">');
    else if (req.url === "/tiny.png") send(200, "image/png", png(64, 16));
    else if (req.url === "/big.png") send(200, "image/png", png(64, 64));
    // A home page behind a bot wall: its first article declares a manifest,
    // whose vector icon needs the manifest's own query.
    else if (req.url === "/walled") send(200, "application/rss+xml", `<rss><channel><link>${host}/wall</link><item><link>${host}/article</link></item></channel></rss>`);
    else if (req.url === "/wall") send(403, "text/html", "refused");
    else if (req.url === "/article") send(200, "text/html", '<link rel="icon" href="/tiny.ico"><link rel="manifest" href="/app/manifest.json?d=7">');
    else if (req.url === "/app/manifest.json?d=7")
      send(200, "application/manifest+json", JSON.stringify({ icons: [{ src: "/app/small.png", sizes: "16x16" }, { src: "/app/logo.svg", type: "image/svg+xml", sizes: "512x512" }] }));
    else if (req.url === "/app/logo.svg") send(400, "text/plain", "deployment id is required");
    else if (req.url === "/app/logo.svg?d=7") send(200, "image/svg+xml", SVG);
    else send(404, "text/plain", "missing");
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => server.close());
  const base = `http://127.0.0.1:${server.address().port}`;
  const guard = feedGuard({ privateOrigins: [base] });
  const logo = await guard.logo(`${base}/rss`);
  assert.equal(logo.type, "image/png");
  assert.deepEqual(logo.bytes, PNG);
  assert.equal(await guard.logo(`${base}/bare`), null);
  assert.deepEqual((await guard.logo(`${base}/tiny-first`)).bytes, png(64, 64));
  const vector = await guard.logo(`${base}/walled`);
  assert.equal(vector.type, "image/svg+xml");
  assert.deepEqual(vector.bytes, SVG);
  assert.equal(await guard.logo(`${base}/missing`), null);
  // Without the exemption, the local site is refused like any private address.
  await assert.rejects(feedGuard().logo(`${base}/rss`), { code: "private_address" });
});

test("logo probing runs in bounded parallel waves, preserves priority, aborts losers, and skips lower waves", async (t) => {
  let privateHits = 0;
  const privateServer = http.createServer((req, res) => {
    privateHits += 1;
    res.writeHead(200, { "Content-Type": "image/png" });
    res.end(png(128, 128));
  });
  privateServer.listen(0, "127.0.0.1");
  await once(privateServer, "listening");
  const privatePort = privateServer.address().port;

  let inFlight = 0;
  let maxInFlight = 0;
  const requested = [];
  const aborted = new Set();
  const pendingResponses = new Set();

  // Deterministic gates for Scenario 1 (Wave 1 priority + abort + Wave 2 skip):
  // /w1-p1.png waits until all 4 Wave 1 probes are simultaneously in flight;
  // /w1-p0.png then waits until /w1-p1.png finishes AND /w1-p2.png & /w1-p3.png are aborted.
  let wave1Arrived = 0;
  let releaseP1 = null;
  let p1Sent = false;
  let releaseP0 = null;
  const maybeReleaseP1 = () => {
    if (releaseP1 && wave1Arrived === 4) {
      const fn = releaseP1;
      releaseP1 = null;
      fn();
    }
  };
  const maybeReleaseP0 = () => {
    if (releaseP0 && p1Sent && aborted.has("/w1-p2.png") && aborted.has("/w1-p3.png")) {
      const fn = releaseP0;
      releaseP0 = null;
      fn();
    }
  };

  // Deterministic gates for Scenario 2 (Wave 1 all fail -> Wave 2 redirect + priority):
  // /ok-faster.png waits until /final-64.png and both trailing Wave 2 probes are in flight.
  let wave2Arrived = 0;
  let releaseW2Faster = null;
  let w2FasterSent = false;
  let releaseW2Redirect = null;
  const maybeReleaseW2Faster = () => {
    if (releaseW2Faster && wave2Arrived === 4) {
      const fn = releaseW2Faster;
      releaseW2Faster = null;
      fn();
    }
  };
  const maybeReleaseW2Redirect = () => {
    if (
      releaseW2Redirect &&
      w2FasterSent &&
      aborted.has("/apple-touch-icon.png") &&
      aborted.has("/favicon.ico")
    ) {
      const fn = releaseW2Redirect;
      releaseW2Redirect = null;
      fn();
    }
  };

  const oversizedPng = Buffer.alloc((512 << 10) + 64, 0xaa);
  png(128, 128).copy(oversizedPng);

  const server = http.createServer((req, res) => {
    const send = (status, type, body, headers = {}) => {
      res.writeHead(status, { "Content-Type": type, ...headers });
      res.end(body);
    };
    const host = `http://${req.headers.host}`;
    if (req.url.startsWith("/w1-") || req.url.startsWith("/w2-") || req.url.startsWith("/fail-") || req.url.startsWith("/ok-") || req.url === "/apple-touch-icon.png" || req.url === "/favicon.ico") {
      requested.push(req.url);
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      let countedDown = false;
      const done = () => {
        if (countedDown) return;
        countedDown = true;
        inFlight -= 1;
        pendingResponses.delete(res);
      };
      pendingResponses.add(res);
      res.on("finish", done);
      res.on("close", () => {
        if (!res.writableEnded) {
          aborted.add(req.url);
          maybeReleaseP0();
          maybeReleaseW2Redirect();
        }
        done();
      });
    }

    if (req.url === "/wave1-feed") {
      send(200, "application/rss+xml", `<rss><channel><link>${host}/wave1-home</link><item/></channel></rss>`);
    } else if (req.url === "/wave1-home") {
      send(
        200,
        "text/html",
        [
          '<link rel="apple-touch-icon" sizes="180x180" href="/w1-p0.png">',
          '<link rel="apple-touch-icon" sizes="152x152" href="/w1-p1.png">',
          '<link rel="apple-touch-icon" sizes="120x120" href="/w1-p2.png">',
          '<link rel="icon" sizes="96x96" href="/w1-p3.png">',
          '<link rel="icon" sizes="64x64" href="/w2-p4.png">',
          '<link rel="icon" sizes="48x48" href="/w2-p5.png">',
        ].join(""),
      );
    } else if (req.url === "/w1-p0.png") {
      wave1Arrived += 1;
      releaseP0 = () => send(200, "image/png", png(180, 180));
      maybeReleaseP1();
      maybeReleaseP0();
    } else if (req.url === "/w1-p1.png") {
      wave1Arrived += 1;
      releaseP1 = () => {
        send(200, "image/png", png(152, 152));
        p1Sent = true;
        maybeReleaseP0();
      };
      maybeReleaseP1();
    } else if (req.url === "/w1-p2.png" || req.url === "/w1-p3.png") {
      wave1Arrived += 1;
      // Hold open until the client aborts lower-priority probes.
      res.writeHead(200, { "Content-Type": "image/png" });
      res.flushHeaders();
      maybeReleaseP1();
    } else if (req.url === "/w2-p4.png" || req.url === "/w2-p5.png") {
      send(200, "image/png", png(64, 64));
    } else if (req.url === "/wave2-feed") {
      send(200, "application/rss+xml", `<rss><channel><link>${host}/wave2-home</link><item/></channel></rss>`);
    } else if (req.url === "/wave2-home") {
      send(
        200,
        "text/html",
        [
          '<link rel="apple-touch-icon" sizes="180x180" href="/fail-ssrf.png">',
          '<link rel="apple-touch-icon" sizes="152x152" href="/fail-large.png">',
          '<link rel="apple-touch-icon" sizes="120x120" href="/fail-tiny.png">',
          '<link rel="icon" type="image/svg+xml" href="/fail-svg.svg">',
          '<link rel="icon" sizes="96x96" href="/ok-redirect.png">',
          '<link rel="icon" sizes="64x64" href="/ok-faster.png">',
        ].join(""),
      );
    } else if (req.url === "/fail-ssrf.png") {
      send(302, "text/plain", "", { Location: `http://127.0.0.1:${privatePort}/secret.png` });
    } else if (req.url === "/fail-large.png") {
      send(200, "image/png", oversizedPng);
    } else if (req.url === "/fail-tiny.png") {
      send(200, "image/png", png(16, 16));
    } else if (req.url === "/fail-svg.svg") {
      send(200, "image/svg+xml", '<svg xmlns="http://www.w3.org/2000/svg" onload="x()"/>');
    } else if (req.url === "/ok-redirect.png") {
      send(302, "text/plain", "", { Location: "/final-64.png" });
    } else if (req.url === "/final-64.png") {
      wave2Arrived += 1;
      releaseW2Redirect = () => send(200, "image/png", png(64, 64));
      maybeReleaseW2Faster();
      maybeReleaseW2Redirect();
    } else if (req.url === "/ok-faster.png") {
      wave2Arrived += 1;
      releaseW2Faster = () => {
        send(200, "image/png", png(48, 48));
        w2FasterSent = true;
        maybeReleaseW2Redirect();
      };
      maybeReleaseW2Faster();
    } else if (req.url === "/apple-touch-icon.png" || req.url === "/favicon.ico") {
      wave2Arrived += 1;
      res.writeHead(200, { "Content-Type": "image/png" });
      res.flushHeaders();
      maybeReleaseW2Faster();
    } else {
      send(404, "text/plain", "missing");
    }
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => {
    for (const res of pendingResponses) res.destroy();
    server.close();
    privateServer.close();
  });

  const base = `http://127.0.0.1:${server.address().port}`;
  const guard = feedGuard({ privateOrigins: [base] });

  // Scenario 1: Candidate 1 replies first and aborts candidates 2 & 3, yet slower candidate 0 still wins;
  // Wave 2 candidates are never requested.
  const first = await guard.logo(`${base}/wave1-feed`);
  assert.equal(first.type, "image/png");
  assert.deepEqual(first.bytes, png(180, 180));
  assert.equal(maxInFlight, 4);
  assert.ok(aborted.has("/w1-p2.png"), "lower-priority probe 2 should be aborted");
  assert.ok(aborted.has("/w1-p3.png"), "lower-priority probe 3 should be aborted");
  for (const skipped of ["/w2-p4.png", "/w2-p5.png", "/apple-touch-icon.png", "/favicon.ico"])
    assert.ok(!requested.includes(skipped), `Wave 2 candidate ${skipped} should be skipped`);

  // Scenario 2: All 4 Wave 1 candidates fail (SSRF redirect, >512 KiB, <32 px, unsafe SVG);
  // Wave 2 runs in parallel, follows valid redirect, preserves priority, and aborts trailing probes.
  requested.length = 0;
  aborted.clear();
  maxInFlight = 0;
  const second = await guard.logo(`${base}/wave2-feed`);
  assert.equal(second.type, "image/png");
  assert.deepEqual(second.bytes, png(64, 64));
  assert.equal(privateHits, 0, "SSRF redirect to non-exempt private server must never connect");
  assert.ok(maxInFlight <= 4, `wave concurrency must stay bounded (saw ${maxInFlight})`);
  assert.ok(aborted.has("/apple-touch-icon.png"), "trailing Wave 2 probe should be aborted");
  assert.ok(aborted.has("/favicon.ico"), "trailing Wave 2 probe should be aborted");
});

test("binary image responses skip UTF-8 decoding while preserving SVG and raster validation", async (t) => {
  // 256 KiB binary PNG with non-UTF-8 bytes after the IHDR header.
  const bigPng = Buffer.alloc(256 << 10);
  for (let i = 24; i < bigPng.length; i++) bigPng[i] = 0x80 + (i % 127);
  png(128, 128).copy(bigPng);

  const bigValidSvg = Buffer.from(
    `<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" width="96" height="96">${"<rect width='1' height='1'/>".repeat(3000)}</svg>`,
  );
  const bigUnsafeSvg = Buffer.from(
    `<svg xmlns="http://www.w3.org/2000/svg">${"<rect width='1' height='1'/>".repeat(3000)}<script>alert(1)</script></svg>`,
  );

  const server = http.createServer((req, res) => {
    const send = (status, type, body) => {
      res.writeHead(status, { "Content-Type": type });
      res.end(body);
    };
    const host = `http://${req.headers.host}`;
    if (req.url === "/png-feed")
      send(200, "application/rss+xml", `<rss><channel><link>${host}/png-home</link><item/></channel></rss>`);
    else if (req.url === "/png-home")
      send(200, "text/html", '<link rel="apple-touch-icon" href="/big.png">');
    else if (req.url === "/big.png") send(200, "image/png", bigPng);
    else if (req.url === "/octet-feed")
      send(200, "application/rss+xml", `<rss><channel><link>${host}/octet-home</link><item/></channel></rss>`);
    else if (req.url === "/octet-home")
      send(200, "text/html", '<link rel="apple-touch-icon" href="/big.bin">');
    else if (req.url === "/big.bin") send(200, "application/octet-stream", bigPng);
    else if (req.url === "/svg-feed")
      send(200, "application/rss+xml", `<rss><channel><link>${host}/svg-home</link><item/></channel></rss>`);
    else if (req.url === "/svg-home")
      send(200, "text/html", '<link rel="icon" type="image/svg+xml" href="/big.svg">');
    else if (req.url === "/big.svg") send(200, "image/svg+xml", bigValidSvg);
    else if (req.url === "/unsafe-svg-feed")
      send(200, "application/rss+xml", `<rss><channel><link>${host}/unsafe-svg-home</link><item/></channel></rss>`);
    else if (req.url === "/unsafe-svg-home")
      send(200, "text/html", '<link rel="icon" type="image/svg+xml" href="/unsafe.svg">');
    else if (req.url === "/unsafe.svg") send(200, "image/svg+xml", bigUnsafeSvg);
    else send(404, "text/plain", "missing");
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => server.close());

  const base = `http://127.0.0.1:${server.address().port}`;
  const guard = feedGuard({ privateOrigins: [base] });

  const originalToString = Buffer.prototype.toString;
  let largeUtf8Decodes = 0;
  Buffer.prototype.toString = function patchedToString(encoding, start, end) {
    const enc = (encoding || "utf8").toLowerCase();
    if ((enc === "utf8" || enc === "utf-8") && this.length >= 64 << 10) largeUtf8Decodes += 1;
    return originalToString.call(this, encoding, start, end);
  };
  try {
    // 1. Binary PNG served with image/png skips UTF-8 decode.
    largeUtf8Decodes = 0;
    const pngLogo = await guard.logo(`${base}/png-feed`);
    assert.equal(pngLogo.type, "image/png");
    assert.equal(pngLogo.bytes.length, bigPng.length);
    assert.equal(largeUtf8Decodes, 0, "image/png response must not be UTF-8 decoded");

    // 2. Binary PNG served as application/octet-stream is sniffed from bytes without UTF-8 decode.
    largeUtf8Decodes = 0;
    const octetLogo = await guard.logo(`${base}/octet-feed`);
    assert.equal(octetLogo.type, "image/png");
    assert.equal(octetLogo.bytes.length, bigPng.length);
    assert.equal(largeUtf8Decodes, 0, "octet-stream raster response must not be UTF-8 decoded");

    // 3. discover() pointing directly at a binary image skips UTF-8 decode and still reports no_feed.
    largeUtf8Decodes = 0;
    await assert.rejects(guard.discover(`${base}/big.png`), { code: "no_feed" });
    await assert.rejects(guard.discover(`${base}/big.bin`), { code: "no_feed" });
    assert.equal(largeUtf8Decodes, 0, "discover() on binary images must skip UTF-8 decode");

    // 4. Binary PNG disguised as image/svg+xml is rejected without UTF-8 decode.
    largeUtf8Decodes = 0;
    assert.equal(imageType(bigPng, "image/svg+xml"), null);
    assert.equal(largeUtf8Decodes, 0, "raster bytes declared as SVG must not be UTF-8 decoded");

    // 5. Valid SVG logo is decoded exactly once (in imageType) rather than twice (get + imageType).
    largeUtf8Decodes = 0;
    const svgLogo = await guard.logo(`${base}/svg-feed`);
    assert.equal(svgLogo.type, "image/svg+xml");
    assert.deepEqual(svgLogo.bytes, bigValidSvg);
    assert.equal(largeUtf8Decodes, 1, "valid SVG logo should be UTF-8 decoded once");

    // 6. Unsafe SVG with <script> near the end is still rejected.
    assert.equal(await guard.logo(`${base}/unsafe-svg-feed`), null);
  } finally {
    Buffer.prototype.toString = originalToString;
  }
});

const median = (values) => [...values].sort((a, b) => a - b)[Math.floor(values.length / 2)];
const percentile = (values, p) => {
  const sorted = [...values].sort((a, b) => a - b);
  return sorted[Math.min(sorted.length - 1, Math.ceil((p / 100) * sorted.length) - 1)];
};

test("paired before/after timing: parallel logo waves and skipping binary UTF-8 decode", async (t) => {
  const PER_PROBE_MS = 12;
  const bigPng = Buffer.alloc(384 << 10);
  for (let i = 24; i < bigPng.length; i++) bigPng[i] = 0x80 + (i % 127);
  png(128, 128).copy(bigPng);

  const server = http.createServer((req, res) => {
    const send = (status, type, body) => {
      res.writeHead(status, { "Content-Type": type });
      res.end(body);
    };
    const host = `http://${req.headers.host}`;
    if (req.url === "/bench-feed") {
      send(200, "application/rss+xml", `<rss><channel><link>${host}/bench-home</link><item/></channel></rss>`);
    } else if (req.url === "/bench-home") {
      send(
        200,
        "text/html",
        [
          '<link rel="apple-touch-icon" sizes="180x180" href="/c0.png">',
          '<link rel="apple-touch-icon" sizes="152x152" href="/c1.png">',
          '<link rel="apple-touch-icon" sizes="120x120" href="/c2.png">',
          '<link rel="icon" sizes="96x96" href="/c3.png">',
          '<link rel="icon" sizes="64x64" href="/c4.png">',
          '<link rel="icon" sizes="48x48" href="/c5.png">',
        ].join(""),
      );
    } else {
      // Simulated per-candidate network hop; only the 8th candidate (/favicon.ico) succeeds.
      setTimeout(() => {
        if (req.url === "/favicon.ico") send(200, "image/png", bigPng);
        else send(404, "text/plain", "missing");
      }, PER_PROBE_MS);
    }
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => server.close());

  const base = `http://127.0.0.1:${server.address().port}`;
  const guard = feedGuard({ privateOrigins: [base] });

  // Reference sequential logo probe (the pre-change behaviour: 1-by-1 candidates + UTF-8 decode on every response).
  const fetchRaw = (url) =>
    new Promise((resolve, reject) => {
      http
        .get(url, { agent: false }, (res) => {
          const chunks = [];
          res.on("data", (chunk) => chunks.push(chunk));
          res.on("end", () => {
            const bytes = Buffer.concat(chunks);
            resolve({
              status: res.statusCode || 0,
              type: String(res.headers["content-type"] || "").toLowerCase(),
              bytes,
              body: bytes.toString("utf8"),
            });
          });
        })
        .on("error", reject);
    });
  async function sequentialLogo() {
    await fetchRaw(`${base}/bench-feed`);
    const home = await fetchRaw(`${base}/bench-home`);
    const candidates = [
      ...pageIcons(home.body, new URL(`${base}/bench-home`)),
      new URL("/apple-touch-icon.png", base),
      new URL("/favicon.ico", base),
    ];
    for (const url of candidates.slice(0, 8)) {
      const image = await fetchRaw(url.href);
      const type = image.status < 300 && imageType(image.bytes, image.type);
      const size = type && rasterSize(image.bytes, type);
      if (type && !(size && Math.min(size.width, size.height) < 32)) return { type, bytes: image.bytes };
    }
    return null;
  }

  // Warmup once, then 5 paired runs.
  await sequentialLogo();
  await guard.logo(`${base}/bench-feed`);
  const waveBefore = [];
  const waveAfter = [];
  for (let i = 0; i < 5; i++) {
    let started = performance.now();
    const a = await sequentialLogo();
    waveBefore.push(performance.now() - started);
    started = performance.now();
    const b = await guard.logo(`${base}/bench-feed`);
    waveAfter.push(performance.now() - started);
    assert.deepEqual(b, a);
  }

  // Paired binary decode benchmark: 384 KiB PNG x 40 iterations, 7 paired runs.
  const decodeBefore = [];
  const decodeAfter = [];
  for (let run = 0; run < 8; run++) {
    let started = performance.now();
    for (let i = 0; i < 40; i++) {
      bigPng.toString("utf8");
      const type = imageType(bigPng, "image/png");
      rasterSize(bigPng, type);
    }
    const oldMs = performance.now() - started;
    started = performance.now();
    for (let i = 0; i < 40; i++) {
      const type = imageType(bigPng, "image/png");
      rasterSize(bigPng, type);
    }
    const newMs = performance.now() - started;
    if (run > 0) {
      decodeBefore.push(oldMs);
      decodeAfter.push(newMs);
    }
  }

  const waveP50Before = median(waveBefore);
  const waveP50After = median(waveAfter);
  const decodeP50Before = median(decodeBefore);
  const decodeP50After = median(decodeAfter);
  t.diagnostic(
    `logo 8-candidate probe (${PER_PROBE_MS}ms/hop): before p50 ${waveP50Before.toFixed(2)} ms ` +
      `(p95 ${percentile(waveBefore, 95).toFixed(2)} ms), after p50 ${waveP50After.toFixed(2)} ms ` +
      `(p95 ${percentile(waveAfter, 95).toFixed(2)} ms) (${(waveP50Before / waveP50After).toFixed(2)}x)`,
  );
  t.diagnostic(
    `binary PNG inspect (384 KiB x 40): before p50 ${decodeP50Before.toFixed(2)} ms, ` +
      `after p50 ${decodeP50After.toFixed(3)} ms (${(decodeP50Before / Math.max(decodeP50After, 0.001)).toFixed(1)}x)`,
  );

  assert.ok(
    waveP50After < waveP50Before * 0.6,
    `parallel wave logo probe should beat sequential (before ${waveP50Before.toFixed(2)} ms, after ${waveP50After.toFixed(2)} ms)`,
  );
  assert.ok(
    decodeP50After < decodeP50Before * 0.5,
    `skipping UTF-8 decode on binary PNG should beat decoding (before ${decodeP50Before.toFixed(2)} ms, after ${decodeP50After.toFixed(3)} ms)`,
  );
});
