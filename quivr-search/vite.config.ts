import { readFile, readdir, writeFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import zlib from "node:zlib";
import { defineConfig, type Plugin } from "vite";
import react from "@vitejs/plugin-react";

// The bundle's brotli and gzip forms, written once by the build next to each
// file server.mjs serves (index.html and assets/), so no server start spends
// seconds of CPU compressing the same bytes again.
const brotli = promisify(zlib.brotliCompress);
const gzip = promisify(zlib.gzip);
function precompress(): Plugin {
  let outDir = "";
  return {
    name: "quivr-precompress",
    apply: "build",
    configResolved(config) {
      outDir = resolve(config.root, config.build.outDir);
    },
    async closeBundle() {
      const assets = await readdir(join(outDir, "assets"));
      const files = [join(outDir, "index.html"), ...assets.map((name) => join(outDir, "assets", name))];
      await Promise.all(
        // Images and fonts are compressed already; server.mjs sends them as they are.
        files.filter((file) => !/\.(png|woff2|br|gz)$/.test(file)).map(async (file) => {
          const raw = await readFile(file);
          await writeFile(file + ".br", await brotli(raw, { params: { [zlib.constants.BROTLI_PARAM_QUALITY]: 11 } }));
          await writeFile(file + ".gz", await gzip(raw, { level: 9 }));
        }),
      );
    },
  };
}

export default defineConfig({
  plugins: [react(), precompress()],
  resolve: {
    // Streamdown imports rehype-raw for raw HTML, which the agent never
    // renders (src/components/agent/MarkdownMessage.tsx), and tailwind-merge
    // for Tailwind classes this app does not have: small stand-ins take their
    // place in the agent's lazy chunk.
    alias: {
      "rehype-raw": fileURLToPath(new URL("./src/components/agent/noRawHtml.ts", import.meta.url)),
      "tailwind-merge": fileURLToPath(new URL("./src/components/agent/plainClassNames.ts", import.meta.url)),
    },
  },
  build: {
    // Browsers of the last few years: regular expressions with \p{…} stay
    // literals, compiled once, instead of a new RegExp on every call.
    target: "es2022",
    rollupOptions: {
      output: {
        // React changes far less often than the app: its own chunk stays cached across deploys.
        // The agent's libraries load with its tab only, in named chunks
        // with their own budget (perf/budgets.json agent_chunk_js_kb). A group
        // also takes the modules its own import, so React goes first, with
        // Vite's preload helper: both load with every page.
        codeSplitting: {
          groups: [
            {
              name: "react",
              test: /node_modules[\\/](react|react-dom|scheduler)[\\/]|vite[\\/]preload-helper/,
              priority: 3,
            },
            {
              name: "agent-sdk",
              test: /node_modules[\\/](ai|@ai-sdk[\\/][^\\/]+|swr|throttleit|use-sync-external-store|@standard-schema[\\/][^\\/]+|@opentelemetry[\\/]api|zod|eventsource-parser)[\\/]/,
              priority: 2,
            },
            {
              name: "agent-markdown",
              test: /node_modules[\\/](streamdown|marked|remend|unified|bail|devlop|extend|is-plain-obj|trough|vfile[^\\/]*|unist-[^\\/]+|mdast-[^\\/]+|micromark[^\\/]*|hast-[^\\/]+|hastscript|rehype-[^\\/]+|remark-[^\\/]+|html-url-attributes|property-information|space-separated-tokens|comma-separated-tokens|decode-named-character-reference|character-entities[^\\/]*|ccount|escape-string-regexp|markdown-table|longest-streak|zwitch|trim-lines|web-namespaces|style-to-js|style-to-object|inline-style-parser|estree-util-[^\\/]+|@ungap[\\/]structured-clone|clsx)[\\/]|src[\\/]components[\\/]agent[\\/](noRawHtml|plainClassNames)\.ts$/,
              priority: 1,
            },
            {
              // The answer's visual view: json-render and the timeline primitive, with the first view only.
              name: "agent-view",
              test: /node_modules[\\/](@json-render[\\/][^\\/]+|@ui-sdk[\\/][^\\/]+)[\\/]/,
              priority: 1,
            },
          ],
        },
      },
    },
  },
  server: {
    port: 5182,
    strictPort: true,
    proxy: { "/v0": "http://127.0.0.1:5183", "/demo": "http://127.0.0.1:5183" },
  },
});
