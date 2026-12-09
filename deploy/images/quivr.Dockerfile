# syntax=docker/dockerfile:1
ARG QUIVR_INPUTS=online

FROM golang:1.27.4-bookworm@sha256:4fa7c968ba93f1635670522dbb01a2c78150443e1385746924566079f36570ea AS go-online

FROM go-online AS go-offline
COPY --from=release-inputs /go /release-go
ENV GOPROXY=file:///release-go GOSUMDB=off GOTOOLCHAIN=local

FROM go-${QUIVR_INPUTS} AS build
WORKDIR /app
RUN mkdir -p /out/runtime/tmp && chmod 1777 /out/runtime/tmp
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY contracts ./contracts
COPY migrations ./migrations
COPY client ./client
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
ARG REVISION=unknown
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X github.com/The-Vibe-Company/quivr/internal/buildinfo.Version=${VERSION} -X github.com/The-Vibe-Company/quivr/internal/buildinfo.Revision=${REVISION}" -o /out/quivr ./cmd/quivr

FROM golang:1.27.4-bookworm@sha256:4fa7c968ba93f1635670522dbb01a2c78150443e1385746924566079f36570ea AS manifests
WORKDIR /app
# Bind the plugin tree instead of copying it so manifest edits do not invalidate
# this layer for every plugin change.
RUN --mount=type=bind,source=plugins,target=/tmp/plugins \
    for manifest in /tmp/plugins/*/quivr-plugin.yaml; do \
      id=$(basename "$(dirname "$manifest")"); \
      mkdir -p "/out/plugins/$id" && cp -p "$manifest" "/out/plugins/$id/"; \
    done

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/runtime/ /
COPY third_party/french-light /usr/share/quivr/notices/french-light
COPY --from=manifests /out/plugins /usr/share/quivr/plugins
COPY --from=build /out/quivr /usr/local/bin/quivr
ENV TMPDIR=/tmp
VOLUME ["/tmp"]
USER 10001:10001
EXPOSE 8080 8081 8082
ENTRYPOINT ["/usr/local/bin/quivr"]
CMD ["api"]
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.source="https://github.com/The-Vibe-Company/quivr" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.licenses="MIT"
