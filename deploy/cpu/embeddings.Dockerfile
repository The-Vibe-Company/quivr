# syntax=docker/dockerfile:1
# The digest is the linux/amd64 OCI index returned by the Docker Hub registry
# for python:3.12-slim-bookworm on 2026-10-30.
ARG QUIVR_QUERY_ENCODER_BACKEND=onnx

FROM python:3.12-slim-bookworm@sha256:e697c81897302a4c4333bade000d98038fbb21eb064f8ee1fd42d02ebcd9d337 AS base
WORKDIR /app
RUN mkdir -p /models/gemma /models/e5 \
 && chown -R 10001:10001 /models

# The runtime owns both offline model preparers. The cache wrapper selects one
# model and writes installation-model.json only after its files verify.
# Defaults to the lightweight quantized ONNX Runtime stack; set
# QUIVR_QUERY_ENCODER_BACKEND=pytorch for the legacy PyTorch FP32 fallback.
FROM base AS backend-onnx
COPY third_party/query-encoder/requirements.txt /app/third_party/query-encoder/requirements.txt
RUN --mount=type=cache,target=/root/.cache/pip \
    python -m venv /opt/query-encoder/venv \
 && /opt/query-encoder/venv/bin/pip install --disable-pip-version-check \
      --only-binary=:all: --no-deps --require-hashes -r /app/third_party/query-encoder/requirements.txt \
 && /opt/query-encoder/venv/bin/pip uninstall -y pip setuptools wheel
COPY third_party/query-encoder/model-lock.json /app/third_party/query-encoder/model-lock.json

FROM base AS backend-pytorch
COPY third_party/query-encoder/requirements-pytorch.txt /app/third_party/query-encoder/requirements-pytorch.txt
RUN --mount=type=cache,target=/root/.cache/pip \
    python -m venv /opt/query-encoder/venv \
 && /opt/query-encoder/venv/bin/pip install --disable-pip-version-check \
      --require-hashes -r /app/third_party/query-encoder/requirements-pytorch.txt \
 && /opt/query-encoder/venv/bin/pip uninstall -y pip setuptools wheel
COPY third_party/query-encoder/model-lock-pytorch.json /app/third_party/query-encoder/model-lock.json

FROM backend-${QUIVR_QUERY_ENCODER_BACKEND} AS final
COPY third_party/query-encoder/NOTICE.md third_party/query-encoder/LICENSE.apache-2.0 /usr/share/quivr/notices/embeddinggemma/
COPY third_party/e5/model-lock.json /app/third_party/e5/model-lock.json
COPY scripts/prepare_query_encoder.py /app/scripts/prepare_query_encoder.py
COPY scripts/prepare_embeddings.py /app/scripts/prepare_embeddings.py
COPY deploy/cpu/text_encoder.py /app/deploy/cpu/text_encoder.py
COPY deploy/cpu/embedding_server.py /app/deploy/cpu/embedding_server.py
COPY deploy/modal/embedding_api.py /app/deploy/modal/embedding_api.py
COPY deploy/single-machine/cache.py /app/deploy/single-machine/cache.py

ENV PATH=/opt/query-encoder/venv/bin:$PATH \
    PYTHONPATH=/app \
    PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    HF_HUB_OFFLINE=1 \
    TRANSFORMERS_OFFLINE=1 \
    QUIVR_EMBEDDING_HOST=0.0.0.0 \
    QUIVR_EMBEDDING_PORT=8080 \
    QUIVR_MODEL_DIR=/models/gemma \
    QUIVR_EMBEDDING_THREADS=4

# The interpreter is required at runtime; package installers, headers and OS
# package managers are not. Keep /var/lib/dpkg intact so Syft/Grype can still
# scan the base OS packages.
RUN rm -rf /var/lib/apt/lists/* \
      /usr/local/lib/python3.12/site-packages/pip* \
      /usr/local/lib/python3.12/site-packages/setuptools* \
      /usr/local/lib/python3.12/site-packages/pkg_resources* \
      /usr/local/lib/python3.12/site-packages/wheel* \
      /usr/local/bin/pip* /usr/local/bin/python*-config \
      /usr/local/lib/python3.12/ensurepip /usr/local/lib/python3.12/config-* \
      /usr/local/lib/pkgconfig /usr/local/include /root/.cache \
      /usr/bin/apt* /usr/bin/dpkg* /usr/sbin/dpkg* /usr/lib/apt

USER 10001:10001
ENTRYPOINT ["/opt/query-encoder/venv/bin/python", "-m", "deploy.cpu.embedding_server"]
CMD ["serve"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
  CMD ["/opt/query-encoder/venv/bin/python", "-m", "deploy.cpu.embedding_server", "healthcheck"]
