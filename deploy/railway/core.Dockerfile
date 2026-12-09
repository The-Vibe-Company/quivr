# syntax=docker/dockerfile:1
# Select the runtime role built by the default final stage:
#   core   (default) — combined image for single-machine Compose and multi-role use
#   api              — slim API image (only API Go/Python plugins + optional query encoder)
#   worker           — slim worker image (only worker Go/Python plugins; no retrieval or query encoder)
# Builders may also select --target api, --target worker, or --target core directly.
ARG QUIVR_IMAGE_ROLE=core

ARG QUIVR_INPUTS=online

FROM golang:1.27.4-bookworm@sha256:4fa7c968ba93f1635670522dbb01a2c78150443e1385746924566079f36570ea AS go-online

FROM go-online AS go-offline
COPY --from=release-inputs /go /release-go
ENV GOPROXY=file:///release-go GOSUMDB=off GOTOOLCHAIN=local

FROM go-${QUIVR_INPUTS} AS build
WORKDIR /app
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
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X github.com/The-Vibe-Company/quivr/internal/buildinfo.Version=${VERSION} -X github.com/The-Vibe-Company/quivr/internal/buildinfo.Revision=${REVISION}" -o /quivr ./cmd/quivr

# First-party Go plugins built as a stripped (-s -w) multi-call binary with
# /usr/local/bin/quivr-<id> symlinks (core-entrypoint.py CONNECTORS). Every
# plugin module builds only on the Go SDK (make plugin-boundary), which it
# replaces with ../../sdks/go; make image-context builds both the individual
# plugin modules and the multi-call targets from exactly these COPY sources.
FROM go-${QUIVR_INPUTS} AS connectors
WORKDIR /src
COPY sdks/go/go.mod sdks/go/go.sum ./sdks/go/
COPY deploy/plugins/go.mod deploy/plugins/go.sum ./deploy/plugins/
COPY plugins/audio-transcribe/go.mod plugins/audio-transcribe/go.sum ./plugins/audio-transcribe/
COPY plugins/core-ingest/go.mod plugins/core-ingest/go.sum ./plugins/core-ingest/
COPY plugins/core-retrieve/go.mod plugins/core-retrieve/go.sum ./plugins/core-retrieve/
COPY plugins/image-metadata/go.mod plugins/image-metadata/go.sum ./plugins/image-metadata/
COPY plugins/m365-mail/go.mod plugins/m365-mail/go.sum ./plugins/m365-mail/
COPY plugins/newsroom-retrieve/go.mod plugins/newsroom-retrieve/go.sum ./plugins/newsroom-retrieve/
COPY plugins/object-storage-archive/go.mod plugins/object-storage-archive/go.sum ./plugins/object-storage-archive/
COPY plugins/object-storage-prefix/go.mod plugins/object-storage-prefix/go.sum ./plugins/object-storage-prefix/
COPY plugins/rss/go.mod plugins/rss/go.sum ./plugins/rss/
COPY plugins/multimodal-embed/go.mod plugins/multimodal-embed/go.sum ./plugins/multimodal-embed/
COPY plugins/x-list/go.mod plugins/x-list/go.sum ./plugins/x-list/
RUN --mount=type=cache,target=/go/pkg/mod \
    cd deploy/plugins && go mod download
COPY sdks/go ./sdks/go
COPY plugins/audio-transcribe ./plugins/audio-transcribe
COPY plugins/core-ingest ./plugins/core-ingest
COPY plugins/core-retrieve ./plugins/core-retrieve
COPY plugins/crossmodal-image ./plugins/crossmodal-image
COPY plugins/http-rerank ./plugins/http-rerank
COPY plugins/image-metadata ./plugins/image-metadata
COPY plugins/m365-mail ./plugins/m365-mail
COPY plugins/multimodal-embed ./plugins/multimodal-embed
COPY plugins/newsroom-retrieve ./plugins/newsroom-retrieve
COPY plugins/object-storage-archive ./plugins/object-storage-archive
COPY plugins/object-storage-prefix ./plugins/object-storage-prefix
COPY plugins/rss ./plugins/rss
COPY plugins/x-list ./plugins/x-list
COPY deploy/plugins ./deploy/plugins
RUN mkdir -p /out/manifests \
 && for mod in plugins/*/go.mod; do \
      [ -e "$mod" ] || continue; \
      dir=$(dirname "$mod"); id=$(basename "$dir"); \
      mkdir -p "/out/manifests/$id" && cp -p "$dir/quivr-plugin.yaml" "/out/manifests/$id/"; \
    done

FROM connectors AS connectors-core
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /out/bin \
 && (cd deploy/plugins && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/bin/quivr-plugins ./cmd/quivr-plugins) \
 && ids="$(/out/bin/quivr-plugins --list)" \
 && for id in $ids; do \
      ln -s quivr-plugins "/out/bin/quivr-$id"; \
    done

FROM connectors AS connectors-api
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /out/bin \
 && (cd deploy/plugins && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/bin/quivr-plugins ./cmd/quivr-plugins-api) \
 && ids="$(/out/bin/quivr-plugins --list)" \
 && for id in $ids; do \
      ln -s quivr-plugins "/out/bin/quivr-$id"; \
    done

FROM connectors AS connectors-worker
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /out/bin \
 && (cd deploy/plugins && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/bin/quivr-plugins ./cmd/quivr-plugins-worker) \
 && ids="$(/out/bin/quivr-plugins --list)" \
 && for id in $ids; do \
      ln -s quivr-plugins "/out/bin/quivr-$id"; \
    done

# The pinned tokenizer the core.ingest plugin runs (core-entrypoint.py CONNECTORS).
FROM python:3.12-slim-bookworm@sha256:e697c81897302a4c4333bade000d98038fbb21eb064f8ee1fd42d02ebcd9d337 AS tokenizer-online
ENV PYTHONDONTWRITEBYTECODE=1
WORKDIR /app

FROM tokenizer-online AS tokenizer-offline
COPY --from=release-inputs /tokenizers/tokenizer.json /tokenizers/embeddinggemma-2.json .scratch/tokenizer/
COPY --from=release-inputs /tokenizers/wheels/ /tmp/tokenizer-wheels/
ENV PIP_NO_INDEX=1 PIP_FIND_LINKS=/tmp/tokenizer-wheels

FROM tokenizer-${QUIVR_INPUTS} AS tokenizer
COPY third_party/tokenizer/requirements-linux-x86_64.txt ./third_party/tokenizer/requirements-linux-x86_64.txt
COPY plugins/core-ingest/profile.json ./plugins/core-ingest/profile.json
COPY scripts/prepare_tokenizer.py scripts/ci_fetch.py ./scripts/
ARG QUIVR_INPUTS
COPY third_party/query-encoder/model-lock.json ./third_party/query-encoder/model-lock.json
RUN --mount=type=cache,target=/root/.cache/pip \
    set -eu; \
    offline=''; if [ "$QUIVR_INPUTS" = offline ]; then offline=--offline; fi; \
    python scripts/prepare_tokenizer.py $offline \
 && python scripts/prepare_tokenizer.py --gemma $offline \
 && .scratch/tokenizer/venv/bin/pip uninstall -y pip setuptools wheel
COPY third_party/tokenizer/LICENSE.tokenizers third_party/tokenizer/NOTICE.md ./third_party/tokenizer/

# Optional offline text runtime (API only). The default image contains neither
# CPU wheels nor model weights; deployment builders opt in before enabling query routing.
# QUIVR_QUERY_ENCODER_BACKEND selects the default quantized ONNX Runtime (onnx)
# or the legacy PyTorch FP32 fallback (pytorch).
FROM python:3.12-slim-bookworm@sha256:e697c81897302a4c4333bade000d98038fbb21eb064f8ee1fd42d02ebcd9d337 AS query-encoder
ARG QUIVR_BUILD_LOCAL_QUERY_ENCODER=0
ARG QUIVR_QUERY_ENCODER_BACKEND=onnx
ENV PYTHONDONTWRITEBYTECODE=1
WORKDIR /app
COPY third_party/query-encoder/requirements.txt ./third_party/query-encoder/requirements.txt
COPY third_party/query-encoder/requirements-pytorch.txt ./third_party/query-encoder/requirements-pytorch.txt
RUN --mount=type=cache,target=/root/.cache/pip \
    mkdir -p /opt/query-encoder/model /opt/query-encoder/venv \
 && case "$QUIVR_BUILD_LOCAL_QUERY_ENCODER" in \
      0) ;; \
      1) python -m venv /opt/query-encoder/venv \
         && case "$QUIVR_QUERY_ENCODER_BACKEND" in \
              onnx) /opt/query-encoder/venv/bin/pip install --disable-pip-version-check \
                      --only-binary=:all: --no-deps --require-hashes -r third_party/query-encoder/requirements.txt ;; \
              pytorch) /opt/query-encoder/venv/bin/pip install --disable-pip-version-check \
                         --require-hashes -r third_party/query-encoder/requirements-pytorch.txt ;; \
              *) echo 'QUIVR_QUERY_ENCODER_BACKEND must be onnx or pytorch' >&2; exit 1 ;; \
            esac \
         && /opt/query-encoder/venv/bin/pip uninstall -y pip setuptools wheel ;; \
      *) echo 'QUIVR_BUILD_LOCAL_QUERY_ENCODER must be 0 or 1' >&2; exit 1 ;; \
    esac
COPY third_party/query-encoder/model-lock.json ./third_party/query-encoder/model-lock.json
COPY third_party/query-encoder/model-lock-pytorch.json ./third_party/query-encoder/model-lock-pytorch.json
COPY scripts/prepare_query_encoder.py ./scripts/
RUN case "$QUIVR_BUILD_LOCAL_QUERY_ENCODER" in \
      0) ;; \
      1) case "$QUIVR_QUERY_ENCODER_BACKEND" in \
           onnx) python scripts/prepare_query_encoder.py --output /opt/query-encoder/model ;; \
           pytorch) cp third_party/query-encoder/model-lock-pytorch.json third_party/query-encoder/model-lock.json \
                    && python scripts/prepare_query_encoder.py --output /opt/query-encoder/model ;; \
         esac ;; \
    esac
COPY third_party/query-encoder/LICENSE.apache-2.0 third_party/query-encoder/MODEL_CARD.md third_party/query-encoder/NOTICE.md ./third_party/query-encoder/

# First-party Python sidecars: newsml-g2 always runs on worker for archive ingestion;
# alerts/pdf-text use QUIVR_DEMO_PLUGINS=1 (worker runs both, API runs alerts for previews);
# API retrieval uses QUIVR_DEMO_JEV_RERANK=1 and TYPESAFE_API_KEY (core-entrypoint.py).
# Each plugin reads the manifest next to its package, so installed plugins stay in
# editable mode at the path the final image keeps; unrun roles keep manifests only so
# api and worker still reconcile identical startup pins.
FROM python:3.12-slim-bookworm@sha256:e697c81897302a4c4333bade000d98038fbb21eb064f8ee1fd42d02ebcd9d337 AS plugins
ENV PYTHONDONTWRITEBYTECODE=1
COPY contracts/http/v0/checks/requirements.txt /tmp/constraints.txt
COPY sdks/python/pyproject.toml /tmp/sdk/pyproject.toml
COPY plugins/alerts/pyproject.toml /app/plugins/alerts/pyproject.toml
COPY plugins/pdf-text/pyproject.toml /app/plugins/pdf-text/pyproject.toml
COPY plugins/newsml-g2/pyproject.toml /app/plugins/newsml-g2/pyproject.toml
COPY plugins/jev-rerank/pyproject.toml /app/plugins/jev-rerank/pyproject.toml
RUN --mount=type=cache,target=/root/.cache/pip \
    python -m venv /opt/quivr-plugins \
 && python -c "import pathlib, tomllib; deps = [d for p in ('/tmp/sdk', '/app/plugins/alerts', '/app/plugins/pdf-text', '/app/plugins/newsml-g2', '/app/plugins/jev-rerank') for d in tomllib.loads((pathlib.Path(p)/'pyproject.toml').read_text())['project'].get('dependencies', []) if not d.lower().startswith('quivr-plugin-sdk')]; pathlib.Path('/tmp/deps.txt').write_text('\n'.join(deps) + '\n')" \
 && /opt/quivr-plugins/bin/pip install --disable-pip-version-check -c /tmp/constraints.txt -r /tmp/deps.txt
COPY sdks/python /tmp/sdk
COPY plugins/alerts /app/plugins/alerts
COPY plugins/pdf-text /app/plugins/pdf-text
COPY plugins/newsml-g2 /app/plugins/newsml-g2
COPY plugins/jev-rerank /app/plugins/jev-rerank
RUN --mount=type=cache,target=/root/.cache/pip \
    /opt/quivr-plugins/bin/pip install --disable-pip-version-check -c /tmp/constraints.txt \
    /tmp/sdk -e /app/plugins/alerts -e /app/plugins/pdf-text -e /app/plugins/newsml-g2 -e /app/plugins/jev-rerank \
 && /opt/quivr-plugins/bin/pip uninstall -y pip setuptools wheel

FROM python:3.12-slim-bookworm@sha256:e697c81897302a4c4333bade000d98038fbb21eb064f8ee1fd42d02ebcd9d337 AS plugins-api
ENV PYTHONDONTWRITEBYTECODE=1
COPY contracts/http/v0/checks/requirements.txt /tmp/constraints.txt
COPY sdks/python/pyproject.toml /tmp/sdk/pyproject.toml
COPY plugins/alerts/pyproject.toml /app/plugins/alerts/pyproject.toml
COPY plugins/jev-rerank/pyproject.toml /app/plugins/jev-rerank/pyproject.toml
RUN --mount=type=cache,target=/root/.cache/pip \
    python -m venv /opt/quivr-plugins \
 && python -c "import pathlib, tomllib; deps = [d for p in ('/tmp/sdk', '/app/plugins/alerts', '/app/plugins/jev-rerank') for d in tomllib.loads((pathlib.Path(p)/'pyproject.toml').read_text())['project'].get('dependencies', []) if not d.lower().startswith('quivr-plugin-sdk')]; pathlib.Path('/tmp/deps.txt').write_text('\n'.join(deps) + '\n')" \
 && /opt/quivr-plugins/bin/pip install --disable-pip-version-check -c /tmp/constraints.txt -r /tmp/deps.txt
COPY sdks/python /tmp/sdk
COPY plugins/alerts /app/plugins/alerts
COPY plugins/jev-rerank /app/plugins/jev-rerank
RUN --mount=type=cache,target=/root/.cache/pip \
    /opt/quivr-plugins/bin/pip install --disable-pip-version-check -c /tmp/constraints.txt \
    /tmp/sdk -e /app/plugins/alerts -e /app/plugins/jev-rerank \
 && /opt/quivr-plugins/bin/pip uninstall -y pip setuptools wheel
COPY plugins/pdf-text/quivr-plugin.yaml /app/plugins/pdf-text/quivr-plugin.yaml
COPY plugins/newsml-g2/quivr-plugin.yaml /app/plugins/newsml-g2/quivr-plugin.yaml

FROM python:3.12-slim-bookworm@sha256:e697c81897302a4c4333bade000d98038fbb21eb064f8ee1fd42d02ebcd9d337 AS plugins-worker
ENV PYTHONDONTWRITEBYTECODE=1
COPY contracts/http/v0/checks/requirements.txt /tmp/constraints.txt
COPY sdks/python/pyproject.toml /tmp/sdk/pyproject.toml
COPY plugins/alerts/pyproject.toml /app/plugins/alerts/pyproject.toml
COPY plugins/pdf-text/pyproject.toml /app/plugins/pdf-text/pyproject.toml
COPY plugins/newsml-g2/pyproject.toml /app/plugins/newsml-g2/pyproject.toml
RUN --mount=type=cache,target=/root/.cache/pip \
    python -m venv /opt/quivr-plugins \
 && python -c "import pathlib, tomllib; deps = [d for p in ('/tmp/sdk', '/app/plugins/alerts', '/app/plugins/pdf-text', '/app/plugins/newsml-g2') for d in tomllib.loads((pathlib.Path(p)/'pyproject.toml').read_text())['project'].get('dependencies', []) if not d.lower().startswith('quivr-plugin-sdk')]; pathlib.Path('/tmp/deps.txt').write_text('\n'.join(deps) + '\n')" \
 && /opt/quivr-plugins/bin/pip install --disable-pip-version-check -c /tmp/constraints.txt -r /tmp/deps.txt
COPY sdks/python /tmp/sdk
COPY plugins/alerts /app/plugins/alerts
COPY plugins/pdf-text /app/plugins/pdf-text
COPY plugins/newsml-g2 /app/plugins/newsml-g2
RUN --mount=type=cache,target=/root/.cache/pip \
    /opt/quivr-plugins/bin/pip install --disable-pip-version-check -c /tmp/constraints.txt \
    /tmp/sdk -e /app/plugins/alerts -e /app/plugins/pdf-text -e /app/plugins/newsml-g2 \
 && /opt/quivr-plugins/bin/pip uninstall -y pip setuptools wheel
COPY plugins/jev-rerank/quivr-plugin.yaml /app/plugins/jev-rerank/quivr-plugin.yaml

# The interpreter is required at runtime; package installers and headers are not.
FROM python:3.12-slim-bookworm@sha256:e697c81897302a4c4333bade000d98038fbb21eb064f8ee1fd42d02ebcd9d337 AS runtime-base
# Keep /var/lib/dpkg intact so Syft/Grype can still scan OS packages.
RUN rm -rf /var/lib/apt/lists/* \
      /usr/local/lib/python3.12/site-packages/pip* \
      /usr/local/lib/python3.12/site-packages/setuptools* \
      /usr/local/lib/python3.12/site-packages/pkg_resources* \
      /usr/local/lib/python3.12/site-packages/wheel* \
      /usr/local/bin/pip* /usr/local/bin/python*-config \
      /usr/local/lib/python3.12/ensurepip /usr/local/lib/python3.12/config-* \
      /usr/local/lib/pkgconfig /usr/local/include /root/.cache \
      /usr/bin/apt* /usr/bin/dpkg* /usr/sbin/dpkg* /usr/lib/apt
ENV PYTHONDONTWRITEBYTECODE=1
WORKDIR /app
COPY third_party/french-light /usr/share/quivr/notices/french-light
COPY --from=tokenizer /app/.scratch/tokenizer /app/.scratch/tokenizer
COPY --from=tokenizer /app/third_party/tokenizer /app/third_party/tokenizer
COPY --from=connectors /out/manifests/ /app/plugins/
COPY deploy/railway/core-entrypoint.py /app/core-entrypoint.py
USER 10001:10001
# Railway rejects a Dockerfile VOLUME; Compose mounts /tmp as tmpfs instead.
ENTRYPOINT ["python", "/app/core-entrypoint.py"]

FROM runtime-base AS api
ENV QUIVR_IMAGE_ROLE=api
COPY --from=query-encoder /opt/query-encoder /opt/query-encoder
COPY --from=query-encoder /app/scripts/prepare_query_encoder.py /app/scripts/prepare_query_encoder.py
COPY --from=query-encoder /app/third_party/query-encoder /app/third_party/query-encoder
COPY --from=plugins-api /opt/quivr-plugins /opt/quivr-plugins
COPY deploy/cpu /app/deploy/cpu
COPY deploy/modal/embedding_api.py /app/deploy/modal/embedding_api.py
COPY --from=plugins-api /app/plugins /app/plugins
COPY --from=connectors-api /out/bin/ /usr/local/bin/
COPY --from=build /quivr /usr/local/bin/quivr

FROM runtime-base AS worker
ENV QUIVR_IMAGE_ROLE=worker
COPY --from=plugins-worker /opt/quivr-plugins /opt/quivr-plugins
COPY --from=plugins-worker /app/plugins /app/plugins
COPY --from=connectors-worker /out/bin/ /usr/local/bin/
COPY --from=build /quivr /usr/local/bin/quivr

FROM runtime-base AS core
ENV QUIVR_IMAGE_ROLE=core
COPY --from=query-encoder /opt/query-encoder /opt/query-encoder
COPY --from=query-encoder /app/scripts/prepare_query_encoder.py /app/scripts/prepare_query_encoder.py
COPY --from=query-encoder /app/third_party/query-encoder /app/third_party/query-encoder
COPY --from=plugins /opt/quivr-plugins /opt/quivr-plugins
COPY deploy/cpu /app/deploy/cpu
COPY deploy/modal/embedding_api.py /app/deploy/modal/embedding_api.py
COPY --from=plugins /app/plugins /app/plugins
COPY --from=connectors-core /out/bin/ /usr/local/bin/
COPY --from=build /quivr /usr/local/bin/quivr

FROM ${QUIVR_IMAGE_ROLE} AS final
