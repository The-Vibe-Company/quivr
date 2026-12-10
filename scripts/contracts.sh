#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
root="$PWD"
GO=${GO:-go}
work="$root/.scratch/contracts"
checks=contracts/http/v0/checks
generator="$work/bin/oapi-codegen"
generator_package=github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen
generator_version=v2.8.0
generator_image='openapitools/openapi-generator-cli:v7.25.0@sha256:2ab0a9680222de65dc9d3baf861aa02b99e1b80c211d8221ebf3ae8f8a102524'
mkdir -p "$work" internal/transport/generated client

# Each invocation owns the shared scratch files until its jobs have finished.
exec 9>"$work/.lock"
python3 -c 'import fcntl; fcntl.flock(9, fcntl.LOCK_EX)'

requirements="$checks/requirements-lock.txt"
# The local harness owns $work/venv. Install checks into a separate, stable
# path because the venv's entry points embed its install directory.
venv_key=$(python3 -c '
import hashlib, os, sys
with open(sys.argv[1], "rb") as lock:
    digest = hashlib.file_digest(lock, "sha256")
digest.update(os.fsencode(os.path.realpath(sys.executable)) + b"\0" + sys.version.encode())
print(digest.hexdigest())
' "$requirements")
venv="$work/check-venvs/$venv_key"

prepare_venv() {
  local stamp="$venv/.requirements-stamp"
  if [[ -x "$venv/bin/python" && -x "$venv/bin/pip" &&
        -f "$stamp" && $(cat "$stamp") == "$venv_key" ]]; then
    return
  fi
  rm -rf "$venv"
  python3 -m venv "$venv"
  python3 scripts/ci_fetch.py -- "$venv/bin/pip" install -q --disable-pip-version-check \
    --require-hashes -r "$requirements"
  printf '%s\n' "$venv_key" > "$stamp.tmp"
  mv "$stamp.tmp" "$stamp"
}

plugin_api() {
  python3 scripts/ci_fetch.py -- "$GO" mod download
  GOPROXY=off "$GO" run ./cmd/quivr-plugin-api "$@"
}

generate_bindings() {
  prepare_venv
  "$venv/bin/python" contracts/http/v0/client_schema.py > "$work/transport-openapi.yaml"
  "$venv/bin/python" contracts/http/v0/client_schema.py --opaque-plugin-responses > "$work/client-openapi.yaml"
  if [[ ! -x "$generator" ||
        $("$generator" -version 2>/dev/null) != "$generator_package"$'\n'"$generator_version" ]]; then
    GOBIN="$work/bin" python3 scripts/ci_fetch.py -- "$GO" install "$generator_package@$generator_version"
  fi
  "$generator" -config scripts/http-bindings/config.yaml "$work/transport-openapi.yaml" > "$work/transport.gen.go"
  # The Go client (THE-702) comes from the same schema and generator; online commands use it only.
  "$generator" -generate types,client -package client "$work/client-openapi.yaml" > "$work/client.gen.go"
}

if [ "${1:-check}" = generate ]; then
  plugin_api
  generate_bindings
  cp "$work/transport.gen.go" internal/transport/generated/transport.gen.go
  cp "$work/client.gen.go" client/client.gen.go
  GOPROXY=off "$GO" run ./cmd/quivr-reference
  exit
fi

check_contracts() {
  plugin_api -check
  generate_bindings
  cmp "$work/transport.gen.go" internal/transport/generated/transport.gen.go
  cmp "$work/client.gen.go" client/client.gen.go
  # The generated reference pages (THE-707) come from the same contract; see cmd/quivr-reference.
  GOPROXY=off "$GO" run ./cmd/quivr-reference -check
  "$venv/bin/python" "$checks/validate.py"
  "$venv/bin/python" contracts/plugins/v0/checks/validate.py
  node "$checks/webhook.cjs"
}

prepare_typescript() {
  cp "$checks/typescript-package.json" "$work/package.json"
  cp "$checks/typescript-package-lock.json" "$work/package-lock.json"
  python3 scripts/ci_fetch.py -- npm ci --prefix "$work" --ignore-scripts --no-audit --no-fund
}

prepare_go() {
  mkdir -p "$work/go"
  cp "$checks/go.mod" "$checks/go.sum" "$work/go/"
  cd "$work/go"
  python3 "$root/scripts/ci_fetch.py" -- "$GO" mod download
}

generate_sdk() {
  local language=$1 names=()
  # Rename the metadata model so binary responses keep the DOM Blob type.
  if [ "$language" = typescript-fetch ]; then
    names=(--model-name-mappings Blob=ModelBlob)
  fi
  docker run --rm --network none --user "$(id -u):$(id -g)" -v "$work:/out" \
    --pull=never "$generator_image" \
    generate -i /out/client-openapi.yaml -g "$language" -o "/out/$language" \
    --additional-properties packageName=quivr_client,npmName=quivr-client,npmVersion=0.0.0 ${names[@]+"${names[@]}"}
}

roundtrip_python() {
  PYTHONPATH="$work/python" "$venv/bin/python" "$checks/roundtrip.py"
}

roundtrip_typescript() {
  "$work/node_modules/.bin/tsc" --project "$work/typescript-fetch"
  node "$checks/roundtrip.cjs" "$work/typescript-fetch"
}

roundtrip_go() {
  cp "$work/transport.gen.go" "$checks/roundtrip_test.go" "$work/go/"
  cd "$work/go"
  EXAMPLES="$root/contracts/http/v0/examples.json" GOPROXY=off "$GO" test -mod=readonly ./...
}

job_names=()
job_pids=()
start_job() {
  local name=$1
  shift
  # Give each job its own process group so cancellation reaches its children.
  set -m
  "$@" > "$work/$name.log" 2>&1 &
  job_names+=("$name")
  job_pids+=("$!")
  set +m
}

wait_jobs() {
  local index name status failed=0
  # Reap every job and replay its log in launch order, regardless of finish order.
  for index in "${!job_pids[@]}"; do
    name=${job_names[index]}
    if wait "${job_pids[index]}"; then
      if [ "${1:-}" != quiet ]; then
        cat "$work/$name.log" || failed=1
      fi
    else
      status=$?
      printf 'contracts: %s failed (exit %s)\n' "$name" "$status" >&2
      cat "$work/$name.log" >&2 || true
      failed=1
    fi
  done
  job_names=()
  job_pids=()
  return "$failed"
}

cancel_jobs() {
  local pid
  trap '' INT TERM
  for pid in $(jobs -p); do
    kill -TERM -- "-$pid" 2>/dev/null || true
  done
  wait
  exit "$1"
}
trap 'cancel_jobs 130' INT
trap 'cancel_jobs 143' TERM

start_job check-contracts check_contracts
start_job docker-pull python3 scripts/ci_fetch.py -- docker pull "$generator_image"
start_job npm-ci prepare_typescript
start_job go-mod-download prepare_go
wait_jobs

start_job python generate_sdk python
start_job typescript-fetch generate_sdk typescript-fetch
wait_jobs quiet

start_job python-roundtrip roundtrip_python
start_job typescript-roundtrip roundtrip_typescript
start_job go-roundtrip roundtrip_go
wait_jobs
