import { expect, test } from "@playwright/test";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { existsSync } from "node:fs";
import http from "node:http";
import type { AddressInfo } from "node:net";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(HERE, "..");
const SERVER = resolve(ROOT, "server.mjs");

// Minimal valid 1x1 PNG bytes for thumbnail and proxy responses.
const TINY_PNG = Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a8b0AAAAASUVORK5CYII=",
  "base64",
);

function readJson(req: http.IncomingMessage): Promise<Record<string, unknown>> {
  return new Promise((resolveBody, reject) => {
    const chunks: Buffer[] = [];
    req.on("data", (chunk: Buffer) => chunks.push(chunk));
    req.on("end", () => {
      try {
        resolveBody(chunks.length ? JSON.parse(Buffer.concat(chunks).toString("utf8")) : {});
      } catch (err) {
        reject(err);
      }
    });
    req.on("error", reject);
  });
}

async function startServer(
  corePort: number,
  password: string,
  extraEnv: Record<string, string> = {},
) {
  const childEnv: NodeJS.ProcessEnv = {
    ...process.env,
    HOST: "127.0.0.1",
    PORT: "0",
    QUIVR_DEMO_WARM_FACETS: "false",
    QUIVR_API_URL: `http://127.0.0.1:${corePort}`,
    QUIVR_API_KEY: "test-csp-key",
    DEMO_PASSWORD: password,
    ...extraEnv,
  };
  if (!("QUIVR_THUMBNAIL_IMG_ORIGINS" in extraEnv)) {
    delete childEnv.QUIVR_THUMBNAIL_IMG_ORIGINS;
  }
  const child = spawn(process.execPath, [SERVER], {
    cwd: ROOT,
    env: childEnv,
    stdio: ["ignore", "pipe", "pipe"],
  });

  let stderr = "";
  child.stderr.on("data", (chunk: Buffer) => {
    stderr += chunk.toString();
  });

  const baseUrl = await new Promise<string>((resolveUrl, reject) => {
    let stdout = "";
    const timer = setTimeout(() => {
      if (child.exitCode === null) child.kill("SIGKILL");
      reject(new Error(`server.mjs did not start within 10s.\nstdout: ${stdout}\nstderr: ${stderr}`));
    }, 10_000);
    child.stdout.on("data", (chunk: Buffer) => {
      stdout += chunk.toString();
      const match = stdout.match(/listening on ([^:\s]+):(\d+)/);
      if (match) {
        clearTimeout(timer);
        resolveUrl(`http://${match[1]}:${match[2]}`);
      }
    });
    child.once("exit", (code) => {
      clearTimeout(timer);
      reject(new Error(`server.mjs exited early (${code}).\nstderr: ${stderr}`));
    });
  });

  const close = async () => {
    if (child.exitCode === null) {
      child.kill("SIGTERM");
      await Promise.race([once(child, "exit"), new Promise((r) => setTimeout(r, 3000))]);
      if (child.exitCode === null) child.kill("SIGKILL");
    }
  };

  return { baseUrl, close };
}

function makeVersion(recordId: string, versionId: string, blobId: string, headline: string) {
  return {
    record_id: recordId,
    version_id: versionId,
    accepted_at: "2026-05-01T10:00:00Z",
    manifest: {
      parts: [
        { key: "image", role: "image", content: { kind: "blob", blob_id: blobId, media_type: "image/png" } },
        { key: "title", role: "title", parent_key: "image", content: { kind: "text", text: headline } },
      ],
    },
    extensions: {
      "image-metadata.image": {
        schema_version: "1",
        data: { width: 800, height: 600, format: "png", headline },
      },
    },
    availability: { state: "retrieval_ready", is_current: true, searchable: true },
  };
}

function makeRecord(recordId: string, versionId: string) {
  return {
    record_id: recordId,
    source: { corpus_id: "demo", namespace: "photo-pool", record_key: `img/${recordId}.png` },
    withdrawn: false,
    current_version_id: versionId,
  };
}

test.describe("Direct presigned thumbnails with strict CSP img-src allowlist", () => {
  test("loads direct allowlisted thumbnails with zero CSP violations, falls back on 403/404, and recovers on URL refresh", async ({
    page,
  }) => {
    expect(existsSync(resolve(ROOT, "dist/index.html"))).toBe(true);

    // 1. Separate local HTTP server acting as a real cross-origin object store (different port).
    const thumbHits: string[] = [];
    const thumbServer = http.createServer((req, res) => {
      const reqUrl = req.url || "/";
      thumbHits.push(reqUrl);
      if (reqUrl === "/thumbs/direct-ok.png?sig=v1" || reqUrl === "/thumbs/refreshed.png?sig=new") {
        res.writeHead(200, { "Content-Type": "image/png", "Cache-Control": "no-store" });
        return res.end(TINY_PNG);
      }
      if (reqUrl === "/thumbs/expired.png?sig=old") {
        res.writeHead(403, { "Content-Type": "text/plain" });
        return res.end("AccessDenied");
      }
      if (reqUrl === "/thumbs/missing.png?sig=gone") {
        res.writeHead(404, { "Content-Type": "text/plain" });
        return res.end("NoSuchKey");
      }
      res.writeHead(404);
      res.end();
    });
    thumbServer.listen(0, "127.0.0.1");
    await once(thumbServer, "listening");
    const thumbPort = (thumbServer.address() as AddressInfo).port;
    const thumbOrigin = `http://127.0.0.1:${thumbPort}`;

    // 2. Fake Core upstream server tracking proxy thumbnail hops and search bodies.
    const proxyHits: string[] = [];
    const searchBodies: Record<string, unknown>[] = [];
    const versions = new Map<string, ReturnType<typeof makeVersion>>([
      ["rec_seed", makeVersion("rec_seed", "ver_seed", "blob_seed", "Seed harbor photo")],
      ["rec_direct_ok", makeVersion("rec_direct_ok", "ver_direct_ok", "blob_direct_ok", "Direct presigned photo")],
      ["rec_expired", makeVersion("rec_expired", "ver_expired", "blob_expired", "Expired presigned photo")],
      ["rec_missing", makeVersion("rec_missing", "ver_missing", "blob_missing", "Missing presigned photo")],
      ["rec_unlisted", makeVersion("rec_unlisted", "ver_unlisted", "blob_unlisted", "Unlisted origin photo")],
    ]);

    const core = http.createServer(async (req, res) => {
      const url = new URL(req.url || "/", "http://127.0.0.1");
      if (req.method === "POST" && url.pathname === "/v0/corpora") {
        res.writeHead(201, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } }));
      }
      if (req.method === "GET" && url.pathname === "/v0/corpora/demo") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } }));
      }
      if (req.method === "GET" && url.pathname === "/v0/corpora") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(
          JSON.stringify({ items: [{ corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } }] }),
        );
      }
      if (req.method === "GET" && url.pathname === "/v0/search/profiles") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ items: [] }));
      }
      if (req.method === "GET" && url.pathname === "/v0/records/count") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ total: 1 }));
      }
      if (req.method === "GET" && url.pathname === "/v0/records") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ items: [makeRecord("rec_seed", "ver_seed")] }));
      }
      if (req.method === "POST" && url.pathname === "/v0/records/lookup") {
        const body = (await readJson(req)) as { items?: { record_id: string }[] };
        const items = (body.items || []).map((entry, index) => {
          const ver = versions.get(entry.record_id);
          return {
            index,
            record: ver ? makeRecord(ver.record_id, ver.version_id) : undefined,
            version: ver,
          };
        });
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ items }));
      }
      const recordMatch = url.pathname.match(/^\/v0\/records\/([^/]+)$/);
      if (req.method === "GET" && recordMatch) {
        const ver = versions.get(recordMatch[1]);
        if (ver) {
          res.writeHead(200, { "Content-Type": "application/json" });
          return res.end(JSON.stringify(makeRecord(ver.record_id, ver.version_id)));
        }
      }
      const versionMatch = url.pathname.match(/^\/v0\/records\/([^/]+)\/versions\/([^/]+)$/);
      if (req.method === "GET" && versionMatch) {
        const ver = versions.get(versionMatch[1]);
        if (ver) {
          res.writeHead(200, { "Content-Type": "application/json" });
          return res.end(JSON.stringify(ver));
        }
      }
      const versionsListMatch = url.pathname.match(/^\/v0\/records\/([^/]+)\/versions$/);
      if (req.method === "GET" && versionsListMatch) {
        const ver = versions.get(versionsListMatch[1]);
        if (ver) {
          res.writeHead(200, { "Content-Type": "application/json" });
          return res.end(JSON.stringify({ items: [{ version_id: ver.version_id, accepted_at: ver.accepted_at }] }));
        }
      }
      const contentMatch = url.pathname.match(/^\/v0\/records\/([^/]+)\/versions\/([^/]+)\/parts\/([^/]+)\/content$/);
      if (req.method === "GET" && contentMatch) {
        const recordId = contentMatch[1];
        const variant = url.searchParams.get("variant") || "thumbnail";
        proxyHits.push(`${recordId}:${variant}`);
        // Force preview failure on rec_missing so the lightbox exercises direct thumbnail -> proxy fallback.
        if (recordId === "rec_missing" && variant === "preview") {
          res.writeHead(404, { "Content-Type": "application/json" });
          return res.end(JSON.stringify({ code: "not_found", message: "preview missing" }));
        }
        res.writeHead(200, { "Content-Type": "image/png" });
        return res.end(TINY_PNG);
      }
      if (req.method === "POST" && url.pathname === "/v0/search") {
        const body = await readJson(req);
        searchBodies.push(body);
        const queryBlobId = body.query_blob_id;
        if (queryBlobId === "blob_direct_ok") {
          // Round 2: same rec_expired record_id now carries a freshly minted presigned URL.
          res.writeHead(200, { "Content-Type": "application/json" });
          return res.end(
            JSON.stringify({
              items: [
                {
                  record_id: "rec_expired",
                  version_id: "ver_expired",
                  source: { corpus_id: "demo", namespace: "photo-pool" },
                  title: "Expired presigned photo",
                  common_metadata: { caption: "Now refreshed to a new presigned URL" },
                  rank: 1,
                  score: 0.99,
                  modality: "image",
                  media: {
                    part_key: "image",
                    media_type: "image/png",
                    blob_id: "blob_expired",
                    width: 800,
                    height: 600,
                    thumbnail_url: `${thumbOrigin}/thumbs/refreshed.png?sig=new`,
                    thumbnail_expires_at: "2030-01-02T03:06:05Z",
                  },
                },
                {
                  record_id: "rec_direct_ok",
                  version_id: "ver_direct_ok",
                  source: { corpus_id: "demo", namespace: "photo-pool" },
                  title: "Direct presigned photo",
                  common_metadata: { caption: "Direct load with zero BFF proxy hop" },
                  rank: 2,
                  score: 0.95,
                  modality: "image",
                  media: {
                    part_key: "image",
                    media_type: "image/png",
                    blob_id: "blob_direct_ok",
                    width: 800,
                    height: 600,
                    thumbnail_url: `${thumbOrigin}/thumbs/direct-ok.png?sig=v1`,
                    thumbnail_expires_at: "2030-01-02T03:06:05Z",
                  },
                },
              ],
            }),
          );
        }
        // Round 1: valid direct, 403 expired direct, 404 missing direct, and non-allowlisted cross-origin.
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(
          JSON.stringify({
            items: [
              {
                record_id: "rec_direct_ok",
                version_id: "ver_direct_ok",
                source: { corpus_id: "demo", namespace: "photo-pool" },
                title: "Direct presigned photo",
                common_metadata: { caption: "Direct load with zero BFF proxy hop" },
                rank: 1,
                score: 0.97,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/png",
                  blob_id: "blob_direct_ok",
                  width: 800,
                  height: 600,
                  thumbnail_url: `${thumbOrigin}/thumbs/direct-ok.png?sig=v1`,
                  thumbnail_expires_at: "2030-01-02T03:06:05Z",
                },
              },
              {
                record_id: "rec_expired",
                version_id: "ver_expired",
                source: { corpus_id: "demo", namespace: "photo-pool" },
                title: "Expired presigned photo",
                common_metadata: { caption: "Returns 403 on direct URL and falls back to proxy" },
                rank: 2,
                score: 0.93,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/png",
                  blob_id: "blob_expired",
                  width: 800,
                  height: 600,
                  thumbnail_url: `${thumbOrigin}/thumbs/expired.png?sig=old`,
                  thumbnail_expires_at: "2030-01-02T03:06:05Z",
                },
              },
              {
                record_id: "rec_missing",
                version_id: "ver_missing",
                source: { corpus_id: "demo", namespace: "photo-pool" },
                title: "Missing presigned photo",
                common_metadata: { caption: "Returns 404 on direct URL and falls back to proxy" },
                rank: 3,
                score: 0.89,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/png",
                  blob_id: "blob_missing",
                  width: 800,
                  height: 600,
                  thumbnail_url: `${thumbOrigin}/thumbs/missing.png?sig=gone`,
                  thumbnail_expires_at: "2030-01-02T03:06:05Z",
                },
              },
              {
                record_id: "rec_unlisted",
                version_id: "ver_unlisted",
                source: { corpus_id: "demo", namespace: "photo-pool" },
                title: "Unlisted origin photo",
                common_metadata: { caption: "Origin not allowlisted; BFF proxies cleanly" },
                rank: 4,
                score: 0.85,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/png",
                  blob_id: "blob_unlisted",
                  width: 800,
                  height: 600,
                  thumbnail_url: "https://unlisted.example/bucket/blocked.png?sig=nope",
                  thumbnail_expires_at: "2030-01-02T03:06:05Z",
                },
              },
            ],
          }),
        );
      }
      res.writeHead(404, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ message: "not found" }));
    });
    core.listen(0, "127.0.0.1");
    await once(core, "listening");
    const corePort = (core.address() as AddressInfo).port;

    const password = "csp-e2e-password";
    const demo = await startServer(corePort, password, {
      QUIVR_THUMBNAIL_IMG_ORIGINS: thumbOrigin,
    });

    try {
      await page.addInitScript(() => {
        (window as unknown as { __csp: string[] }).__csp = [];
        document.addEventListener("securitypolicyviolation", (event) => {
          (window as unknown as { __csp: string[] }).__csp.push(
            `${event.violatedDirective} ${event.blockedURI}`,
          );
        });
      });
      await page.setViewportSize({ width: 1440, height: 900 });

      const docResponse = await page.goto(`${demo.baseUrl}/?view=explorer&modality=image`);
      expect(docResponse?.headers()["content-security-policy"]).toBe(
        `default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: ${thumbOrigin}; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'`,
      );

      // Sign in through the real login form.
      await page.getByLabel("Mot de passe").fill(password);
      await page.getByRole("button", { name: "Ouvrir la démo" }).click();

      const gallery = page.getByRole("region", { name: "Images trouvées" });
      const seedCard = gallery.locator(".photo-card").filter({ hasText: "Seed harbor photo" });
      await expect(seedCard).toBeVisible();

      // Trigger Round 1 visual search via "Similaires" -> POST /demo/images/search.
      await seedCard.hover();
      await seedCard.getByRole("button", { name: "Trouver des images similaires à Seed harbor photo" }).click();

      const cards = gallery.locator(".photo-card");
      await expect(cards).toHaveCount(4);

      const directCard = cards.filter({ hasText: "Direct presigned photo" });
      const expiredCard = cards.filter({ hasText: "Expired presigned photo" });
      const missingCard = cards.filter({ hasText: "Missing presigned photo" });
      const unlistedCard = cards.filter({ hasText: "Unlisted origin photo" });

      // Wait until every card image has finished loading cleanly (zero wall-clock sleeps).
      for (const card of [directCard, expiredCard, missingCard, unlistedCard]) {
        await expect
          .poll(async () =>
            card.locator("img").evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth > 0),
          )
          .toBe(true);
      }

      // 1. Direct allowlisted URL loaded directly with ZERO BFF proxy hop.
      await expect(directCard.locator("img")).toHaveAttribute("src", `${thumbOrigin}/thumbs/direct-ok.png?sig=v1`);
      expect(thumbHits).toContain("/thumbs/direct-ok.png?sig=v1");
      expect(proxyHits).not.toContain("rec_direct_ok:thumbnail");

      // 2. 403 expired direct URL fell back cleanly to BFF proxy URL.
      await expect(expiredCard.locator("img")).toHaveAttribute(
        "src",
        "/demo/explore/records/rec_expired/versions/ver_expired/parts/image/content?variant=thumbnail",
      );
      expect(thumbHits).toContain("/thumbs/expired.png?sig=old");
      expect(proxyHits).toContain("rec_expired:thumbnail");

      // 3. 404 missing direct URL fell back cleanly to BFF proxy URL.
      await expect(missingCard.locator("img")).toHaveAttribute(
        "src",
        "/demo/explore/records/rec_missing/versions/ver_missing/parts/image/content?variant=thumbnail",
      );
      expect(thumbHits).toContain("/thumbs/missing.png?sig=gone");
      expect(proxyHits).toContain("rec_missing:thumbnail");

      // 4. Non-allowlisted origin was rewritten by BFF to proxy URL before reaching the browser.
      await expect(unlistedCard.locator("img")).toHaveAttribute(
        "src",
        "/demo/explore/records/rec_unlisted/versions/ver_unlisted/parts/image/content?variant=thumbnail",
      );

      // Verify Core received include_media: true on POST /v0/search.
      expect(searchBodies.some((b) => b.query_blob_id === "blob_seed" && b.include_media === true)).toBe(true);

      // 5. ImageLightbox also falls back cleanly from a 404 direct thumbnail to the BFF proxy when preview 404s.
      await missingCard.getByRole("button", { name: "Ouvrir l’image : Missing presigned photo" }).click();
      const lightbox = page.locator("dialog.img-lightbox");
      await expect(lightbox).toBeVisible();
      const lightboxThumb = lightbox.locator(".img-lightbox-media img").first();
      await expect(lightboxThumb).toHaveAttribute(
        "src",
        "/demo/explore/records/rec_missing/versions/ver_missing/parts/image/content?variant=thumbnail",
      );
      await expect
        .poll(async () =>
          lightboxThumb.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth > 0),
        )
        .toBe(true);
      await expect(lightbox.locator(".img-lightbox-fallback")).toHaveCount(0);
      await page.keyboard.press("Escape");
      await expect(lightbox).toHaveCount(0);

      // 6. Refresh recovery: keep the exact same PhotoTile mounted (key=rec_expired) while thumbnail_url updates.
      await expiredCard.evaluate((el) => {
        (el as unknown as { __mountedTile?: string }).__mountedTile = "same-tile-instance";
      });
      proxyHits.length = 0;

      await directCard.hover();
      await directCard.getByRole("button", { name: "Trouver des images similaires à Direct presigned photo" }).click();

      await expect(cards).toHaveCount(2);
      const refreshedCard = cards.filter({ hasText: "Expired presigned photo" });
      await expect(refreshedCard.locator("img")).toHaveAttribute("src", `${thumbOrigin}/thumbs/refreshed.png?sig=new`);
      await expect
        .poll(async () =>
          refreshedCard.locator("img").evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth > 0),
        )
        .toBe(true);
      expect(
        await refreshedCard.evaluate(
          (el) => (el as unknown as { __mountedTile?: string }).__mountedTile,
        ),
      ).toBe("same-tile-instance");
      expect(thumbHits).toContain("/thumbs/refreshed.png?sig=new");
      expect(proxyHits).not.toContain("rec_expired:thumbnail");

      // ZERO Content-Security-Policy violations across direct loads, fallbacks, lightbox, and recovery!
      const violations = await page.evaluate(() => (window as unknown as { __csp: string[] }).__csp);
      expect(violations).toEqual([]);
    } finally {
      await demo.close();
      core.closeAllConnections();
      core.close();
      thumbServer.closeAllConnections();
      thumbServer.close();
    }
  });

  test("default unconfigured server keeps strict img-src 'self' data: and proxies thumbnails with zero CSP violations", async ({
    page,
  }) => {
    expect(existsSync(resolve(ROOT, "dist/index.html"))).toBe(true);

    const core = http.createServer(async (req, res) => {
      const url = new URL(req.url || "/", "http://127.0.0.1");
      if (req.method === "POST" && url.pathname === "/v0/corpora") {
        res.writeHead(201, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } }));
      }
      if (req.method === "GET" && url.pathname === "/v0/corpora/demo") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } }));
      }
      if (req.method === "GET" && url.pathname === "/v0/corpora") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(
          JSON.stringify({ items: [{ corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } }] }),
        );
      }
      if (req.method === "GET" && url.pathname === "/v0/search/profiles") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ items: [] }));
      }
      if (req.method === "GET" && url.pathname === "/v0/records/count") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ total: 1 }));
      }
      if (req.method === "GET" && url.pathname === "/v0/records") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(JSON.stringify({ items: [makeRecord("rec_seed", "ver_seed")] }));
      }
      if (req.method === "POST" && url.pathname === "/v0/records/lookup") {
        const ver = makeVersion("rec_seed", "ver_seed", "blob_seed", "Default CSP photo");
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(
          JSON.stringify({ items: [{ index: 0, record: makeRecord("rec_seed", "ver_seed"), version: ver }] }),
        );
      }
      if (req.method === "GET" && /^\/v0\/records\/[^/]+\/versions\/[^/]+\/parts\/[^/]+\/content$/.test(url.pathname)) {
        res.writeHead(200, { "Content-Type": "image/png" });
        return res.end(TINY_PNG);
      }
      if (req.method === "POST" && url.pathname === "/v0/search") {
        res.writeHead(200, { "Content-Type": "application/json" });
        return res.end(
          JSON.stringify({
            items: [
              {
                record_id: "rec_seed",
                version_id: "ver_seed",
                source: { corpus_id: "demo", namespace: "photo-pool" },
                title: "Default CSP photo",
                common_metadata: { caption: "Cross-origin URL must be proxied under default CSP" },
                rank: 1,
                score: 0.96,
                modality: "image",
                media: {
                  part_key: "image",
                  media_type: "image/png",
                  blob_id: "blob_seed",
                  width: 800,
                  height: 600,
                  thumbnail_url: "https://storage.example/should-be-stripped.png",
                  thumbnail_expires_at: "2030-01-02T03:06:05Z",
                },
              },
            ],
          }),
        );
      }
      res.writeHead(404, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ message: "not found" }));
    });
    core.listen(0, "127.0.0.1");
    await once(core, "listening");
    const corePort = (core.address() as AddressInfo).port;

    const password = "default-csp-password";
    const demo = await startServer(corePort, password);

    try {
      await page.addInitScript(() => {
        (window as unknown as { __csp: string[] }).__csp = [];
        document.addEventListener("securitypolicyviolation", (event) => {
          (window as unknown as { __csp: string[] }).__csp.push(
            `${event.violatedDirective} ${event.blockedURI}`,
          );
        });
      });

      const docResponse = await page.goto(`${demo.baseUrl}/?view=explorer&modality=image`);
      expect(docResponse?.headers()["content-security-policy"]).toBe(
        "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'",
      );

      await page.getByLabel("Mot de passe").fill(password);
      await page.getByRole("button", { name: "Ouvrir la démo" }).click();

      const gallery = page.getByRole("region", { name: "Images trouvées" });
      const card = gallery.locator(".photo-card").filter({ hasText: "Default CSP photo" });
      await expect(card).toBeVisible();
      await card.hover();
      await card.getByRole("button", { name: "Trouver des images similaires à Default CSP photo" }).click();

      await expect(card.locator("img")).toHaveAttribute(
        "src",
        "/demo/explore/records/rec_seed/versions/ver_seed/parts/image/content?variant=thumbnail",
      );
      await expect
        .poll(async () =>
          card.locator("img").evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth > 0),
        )
        .toBe(true);

      const violations = await page.evaluate(() => (window as unknown as { __csp: string[] }).__csp);
      expect(violations).toEqual([]);
    } finally {
      await demo.close();
      core.closeAllConnections();
      core.close();
    }
  });
});
