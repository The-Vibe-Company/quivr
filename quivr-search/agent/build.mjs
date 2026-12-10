// Bundles the research agent into dist-server/agent.mjs: one ES module for Node 22
// that imports only `node:` built-ins, so the runtime image keeps no node_modules.
// Run by `npm run build` (after the browser build) or on its own: `npm run build:agent`.
import { statSync } from "node:fs";
import { gzipSync } from "node:zlib";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { build } from "vite";

const entry = fileURLToPath(new URL("./index.ts", import.meta.url));
const outDir = fileURLToPath(new URL("../dist-server/", import.meta.url));

await build({
  configFile: false,
  publicDir: false,
  logLevel: "warn",
  ssr: { noExternal: true, target: "node" },
  build: {
    ssr: entry,
    outDir,
    emptyOutDir: true,
    target: "node22",
    minify: false,
    sourcemap: false,
    rollupOptions: { output: { format: "es", entryFileNames: "agent.mjs", codeSplitting: false } },
  },
});

const file = `${outDir}agent.mjs`;
const kb = (n) => (n / 1024).toFixed(0);
console.log(`dist-server/agent.mjs: ${kb(statSync(file).size)} KB (${kb(gzipSync(readFileSync(file), { level: 9 }).length)} KB gzip)`);
