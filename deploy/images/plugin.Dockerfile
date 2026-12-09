# syntax=docker/dockerfile:1
# Select a runtime using the release inventory.
ARG QUIVR_INPUTS=online

FROM golang:1.27.4-bookworm@sha256:4fa7c968ba93f1635670522dbb01a2c78150443e1385746924566079f36570ea AS go-online

FROM go-online AS go-offline
COPY --from=release-inputs /go /release-go
ENV GOPROXY=file:///release-go GOSUMDB=off GOTOOLCHAIN=local

FROM go-${QUIVR_INPUTS} AS go-build
WORKDIR /src
# Satisfy test-only replace directives to ../../tests/fakes without downloading test deps.
RUN mkdir -p /out/runtime/tmp /src/tests/fakes \
 && chmod 1777 /out/runtime/tmp \
 && printf 'module github.com/The-Vibe-Company/quivr/tests/fakes\n\ngo 1.26.0\n' > /src/tests/fakes/go.mod
ARG PLUGIN
COPY sdks/go/go.mod sdks/go/go.sum ./sdks/go/
COPY plugins/${PLUGIN}/go.mod plugins/${PLUGIN}/go.sum ./plugins/${PLUGIN}/
RUN --mount=type=cache,target=/go/pkg/mod \
    cd "plugins/${PLUGIN}" && go mod download
COPY sdks/go ./sdks/go
COPY plugins/${PLUGIN} ./plugins/${PLUGIN}
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    cd "plugins/${PLUGIN}" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/plugin . \
 && cp -p quivr-plugin.yaml /out/quivr-plugin.yaml

FROM scratch AS go-plugin
COPY --from=go-build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=go-build /out/runtime/ /
COPY --from=go-build /out/quivr-plugin.yaml /app/quivr-plugin.yaml
COPY --from=go-build /out/plugin /usr/local/bin/plugin
WORKDIR /app
ENV QUIVR_PLUGIN_HOST=0.0.0.0 QUIVR_PLUGIN_PORT=8080 QUIVR_PLUGIN_MANIFEST=/app/quivr-plugin.yaml TMPDIR=/tmp
VOLUME ["/tmp"]
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/plugin"]
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.source="https://github.com/The-Vibe-Company/quivr" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.licenses="MIT"

FROM python:3.12.16-slim-bookworm@sha256:e697c81897302a4c4333bade000d98038fbb21eb064f8ee1fd42d02ebcd9d337 AS python-build
WORKDIR /src
COPY contracts/http/v0/checks/requirements.txt /tmp/constraints.txt
COPY scripts/ci-constraints.txt /tmp/ci-constraints.txt
ENV PIP_CONSTRAINT=/tmp/ci-constraints.txt \
    PYTHONDONTWRITEBYTECODE=1
ARG PLUGIN
COPY sdks/python/pyproject.toml ./sdks/python/pyproject.toml
COPY plugins/${PLUGIN}/pyproject.toml ./plugins/${PLUGIN}/pyproject.toml
RUN --mount=type=cache,target=/root/.cache/pip \
    python -m venv /opt/venv \
 && python -c "import pathlib, sys, tomllib; deps = [d for p in ('sdks/python', f'plugins/{sys.argv[1]}') for d in tomllib.loads((pathlib.Path(p)/'pyproject.toml').read_text())['project'].get('dependencies', []) if not d.lower().startswith('quivr-plugin-sdk')]; pathlib.Path('/tmp/deps.txt').write_text('\n'.join(deps) + '\n')" "${PLUGIN}" \
 && /opt/venv/bin/pip install --disable-pip-version-check -c /tmp/constraints.txt setuptools -r /tmp/deps.txt
COPY sdks/python ./sdks/python
COPY plugins/${PLUGIN} ./plugins/${PLUGIN}
RUN --mount=type=cache,target=/root/.cache/pip \
    /opt/venv/bin/pip install --disable-pip-version-check --no-build-isolation -c /tmp/constraints.txt ./sdks/python "./plugins/${PLUGIN}" \
 && /opt/venv/bin/pip check \
 && mkdir -p /out && cp -p "plugins/${PLUGIN}/quivr-plugin.yaml" /out/quivr-plugin.yaml \
 && /opt/venv/bin/pip uninstall -y pip setuptools wheel

FROM python:3.12.16-slim-bookworm@sha256:e697c81897302a4c4333bade000d98038fbb21eb064f8ee1fd42d02ebcd9d337 AS tokenizer-wheel-online

FROM tokenizer-wheel-online AS tokenizer-online
WORKDIR /app

FROM tokenizer-wheel-online AS tokenizer-wheel-offline
COPY --from=release-inputs /tokenizers/wheels/ /tmp/tokenizer-wheels/
ENV PIP_NO_INDEX=1 PIP_FIND_LINKS=/tmp/tokenizer-wheels

FROM tokenizer-wheel-offline AS tokenizer-offline
WORKDIR /app
COPY --from=release-inputs /tokenizers/tokenizer.json .scratch/tokenizer/tokenizer.json

FROM tokenizer-${QUIVR_INPUTS} AS tokenizer
ENV PYTHONDONTWRITEBYTECODE=1
COPY third_party/tokenizer/requirements-linux-x86_64.txt ./third_party/tokenizer/requirements-linux-x86_64.txt
COPY plugins/core-ingest/profile.json ./plugins/core-ingest/profile.json
COPY scripts/prepare_tokenizer.py scripts/ci_fetch.py ./scripts/
ARG QUIVR_INPUTS
RUN --mount=type=cache,target=/root/.cache/pip \
    set -eu; \
    offline=''; if [ "$QUIVR_INPUTS" = offline ]; then offline=--offline; fi; \
    python scripts/prepare_tokenizer.py $offline \
 && .scratch/tokenizer/venv/bin/pip uninstall -y pip setuptools wheel

# Hosted models supply their own tokenizer.json through a read-only mount.
FROM tokenizer-wheel-${QUIVR_INPUTS} AS hosted-tokenizer
ENV PYTHONDONTWRITEBYTECODE=1
COPY third_party/tokenizer/requirements-linux-x86_64.txt /tmp/tokenizer-requirements.txt
RUN --mount=type=cache,target=/root/.cache/pip \
    python -m venv /opt/tokenizer \
 && /opt/tokenizer/bin/pip install --only-binary=:all: --no-deps --require-hashes -r /tmp/tokenizer-requirements.txt \
 && /opt/tokenizer/bin/pip uninstall -y pip setuptools wheel

# The interpreter is required at runtime; package installers and headers are not.
FROM python:3.12.16-slim-bookworm@sha256:e697c81897302a4c4333bade000d98038fbb21eb064f8ee1fd42d02ebcd9d337 AS python-runtime
# Security fixes come from reviewed base-digest updates. The current vulnerability
# database still gates every built image; avoid moving apt inputs in required CI.
RUN rm -rf /var/lib/apt/lists/* \
      /usr/local/lib/python3.12/site-packages/pip* \
      /usr/local/lib/python3.12/site-packages/setuptools* \
      /usr/local/lib/python3.12/site-packages/pkg_resources* \
      /usr/local/lib/python3.12/site-packages/wheel* \
      /usr/local/bin/pip* /usr/local/bin/python*-config \
      /usr/local/lib/python3.12/ensurepip /usr/local/lib/python3.12/config-* \
      /usr/local/lib/pkgconfig /usr/local/include /root/.cache \
      /usr/bin/apt* /usr/bin/dpkg* /usr/sbin/dpkg* /usr/lib/apt
WORKDIR /app
ENV QUIVR_PLUGIN_HOST=0.0.0.0 QUIVR_PLUGIN_PORT=8080 QUIVR_PLUGIN_MANIFEST=/app/quivr-plugin.yaml \
    PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 TMPDIR=/tmp
VOLUME ["/tmp"]
USER 10001:10001
EXPOSE 8080

FROM python-runtime AS core-ingest
COPY --from=tokenizer /app/.scratch/tokenizer /app/.scratch/tokenizer
COPY --from=go-build /out/quivr-plugin.yaml /app/quivr-plugin.yaml
COPY --from=go-build /out/plugin /usr/local/bin/plugin
ENTRYPOINT ["/usr/local/bin/plugin"]
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.source="https://github.com/The-Vibe-Company/quivr" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.licenses="MIT"

FROM python-runtime AS multimodal-embed
COPY --from=hosted-tokenizer /opt/tokenizer /opt/tokenizer
COPY --from=go-build /out/quivr-plugin.yaml /app/quivr-plugin.yaml
COPY --chmod=0444 --from=go-build /src/plugins/multimodal-embed/examples/embeddinggemma-2.json /app/configuration.json
COPY --from=go-build /out/plugin /usr/local/bin/plugin
ENTRYPOINT ["/usr/local/bin/plugin"]
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.source="https://github.com/The-Vibe-Company/quivr" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.licenses="MIT"

FROM python-runtime AS python-plugin
ARG PLUGIN
ENV QUIVR_PLUGIN_MODULE=${PLUGIN}
COPY deploy/images/plugin.py /app/plugin.py
COPY --from=python-build /opt/venv /opt/venv
COPY --from=python-build /out/quivr-plugin.yaml /app/quivr-plugin.yaml
# These plugins resolve the manifest beside the installed package. Keep the
# same bytes at both the public extraction path and that runtime lookup path.
COPY --from=python-build /out/quivr-plugin.yaml /opt/venv/lib/python3.12/site-packages/quivr-plugin.yaml
ENTRYPOINT ["/opt/venv/bin/python", "/app/plugin.py"]
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.source="https://github.com/The-Vibe-Company/quivr" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.licenses="MIT"
