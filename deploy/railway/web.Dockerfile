# syntax=docker/dockerfile:1
FROM node:22-bookworm-slim@sha256:4b150b48b4116e2a22f2c39cc27025fbf4f153e2078fd3b14d159fdb5c7279da AS build
WORKDIR /app
COPY quivr-search/package*.json ./
RUN --mount=type=cache,target=/root/.npm npm ci
COPY quivr-search/index.html quivr-search/tsconfig.json quivr-search/vite.config.ts ./
COPY quivr-search/perf/budgets.json quivr-search/perf/bundle-budget.mjs ./perf/
COPY quivr-search/public ./public
COPY quivr-search/src ./src
# The research agent: type-checked and bundled into dist-server/agent.mjs by `npm run build`.
COPY quivr-search/agent ./agent
RUN npm run build

FROM node:22-bookworm-slim@sha256:4b150b48b4116e2a22f2c39cc27025fbf4f153e2078fd3b14d159fdb5c7279da
# Patch the fixed critical perl-base findings in the pinned upstream image, then
# strip what the server never runs: npm/npx, corepack, yarn, Node headers and the
# package managers. /var/lib/dpkg stays so Syft/Grype can still inventory the OS.
RUN apt-get update \
 && apt-get install -y --no-install-recommends perl-base=5.36.0-7+deb12u4 \
 && rm -rf /var/lib/apt/lists/* \
 && rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/corepack \
           /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack \
           /opt/yarn* /usr/local/include/node \
           /usr/bin/apt* /usr/bin/dpkg* /usr/sbin/dpkg* /usr/lib/apt
WORKDIR /app
COPY --from=build /app/dist ./dist
# The bundled research agent: server.mjs imports it, so the image needs no node_modules.
COPY --from=build /app/dist-server ./dist-server
# Every server module: server.mjs imports its siblings (feeds, feed, alerts, ...).
COPY quivr-search/*.mjs ./
ENV HOST=0.0.0.0 PORT=3000 DEMO_SECURE_COOKIE=true
USER node
CMD ["node", "server.mjs"]
