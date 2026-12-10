#!/usr/bin/env bash
# Go Plugin SDK checks, run by `make test`:
#  1. the SDK's embedded schema copies match the contracts;
#  2. go vet and the SDK unit tests pass (sdks/go is its own module, which the
#     root `go test ./...` does not enter);
#  3. the sample connector sdks/go/examples/static-source, the sample
#     ingestion plugin sdks/go/examples/hash-embedder and the sample retrieval
#     plugin sdks/go/examples/fusion-retriever pass `quivr plugin
#     inspect` and `quivr plugin test` (JSON reports in
#     .scratch/plugin-sdk/<example>-contract-report.json);
#  4. every first-party Go plugin under plugins/ passes its own tests and
#     `quivr plugin test` (plugins/core-retrieve with its per-mode fixtures). A plugin whose source needs a local fake
#     (plugins/x-list) has scripts/plugin_<id>_fixtures.py, which serves the
#     fake and writes the fixtures to certify with. plugins/core-ingest needs
#     TEI and the pinned tokenizer: the verify stack certifies it
#     (scripts/core_ingest_plugin.py), so here it is vetted, tested and inspected;
#  5. the multi-call Go plugins bundle (deploy/plugins) passes go vet and its
#     dispatch and role-build tests.
#
# Examples and first-party plugins run as self-contained worker units in a
# bounded pool (QUIVR_SDK_GO_JOBS, default min(4, nproc)). Each unit writes its
# own log to .scratch/plugin-sdk/<id>.out and its fixture helper server is
# stopped in that worker's trap.
set -euo pipefail
cd "$(dirname "$0")/.."
root="$PWD"
GO=${GO:-go}
work="$PWD/.scratch/plugin-sdk"
mkdir -p "$work"

default_jobs() {
  local n=1
  if command -v nproc >/dev/null 2>&1; then
    n=$(nproc 2>/dev/null || echo 1)
  elif command -v getconf >/dev/null 2>&1; then
    n=$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 1)
  fi
  case "$n" in ''|*[!0-9]*) n=1 ;; esac
  [ "$n" -ge 1 ] 2>/dev/null || n=1
  [ "$n" -le 4 ] || n=4
  printf '%s\n' "$n"
}

jobs=${QUIVR_SDK_GO_JOBS:-$(default_jobs)}
case "$jobs" in ''|*[!0-9]*|0)
  echo "QUIVR_SDK_GO_JOBS must be a positive integer" >&2
  exit 2
  ;;
esac

test -x "$work/venv-go/bin/python" || python3 -m venv "$work/venv-go"
if [ "${GITHUB_ACTIONS:-}" = true ]; then
  python3 "$root/scripts/ci_dependencies.py" --cwd "$root" -- "$work/venv-go/bin/pip" install -q \
    --disable-pip-version-check --require-hashes -r "$root/scripts/ci-requirements-sdk.txt"
else
  "$work/venv-go/bin/pip" install -q --disable-pip-version-check -c contracts/http/v0/checks/requirements.txt PyYAML
fi

if [ "${GITHUB_ACTIONS:-}" = true ]; then
  modules=("$root" "$root/sdks/go" "$root/deploy/plugins")
  for mod in "$root"/plugins/*/go.mod; do
    [ -e "$mod" ] || continue
    modules+=("$(dirname "$mod")")
  done
  # GOMODCACHE serializes its own writes, so downloads can overlap safely.
  printf '%s\0' "${modules[@]}" | xargs -0 -P 4 -I '{}' bash -c '
    python3 "$0/scripts/ci_dependencies.py" --cwd "$1" -- "$2" mod download
  ' "$root" '{}' "$GO"
  export GOPROXY=off
fi

check_go_module() (
  cd "$root/$1"
  echo "Go vet: $1"
  "$GO" vet ./...
  echo "Go unit tests: $1"
  # Emit fresh unit-test execution evidence even when the Go cache is warm.
  # Keep each test process on one P so the worker pool, not intra-test
  # scheduling, bounds concurrency; several plugin suites assert tight timing.
  GO="$GO" GOMAXPROCS="${GOMAXPROCS:-1}" GOFLAGS="${GOFLAGS:+$GOFLAGS }-count=1" python3 "$root/scripts/check.py" --go "$1"
)

python3 sdks/go/scripts/sync_schemas.py --check
check_go_module sdks/go

quivr=$(GO="$GO" python3 "$root/scripts/go_bin_cache.py" ensure --name quivr --cwd "$root" --package ./cmd/quivr --materialize "$work/quivr-go")
(cd "$root/sdks/go" && "$GO" build -o "$work/go-conformance-peer" ./quivrplugin/testdata/conformance)
"$work/venv-go/bin/python" "$root/scripts/plugin_sdk_conformance.py" go "$quivr" "$work/go-conformance-peer"

unit_static_source() {
  cd "$root/sdks/go/examples/static-source"
  # Compile once so the runner's startup wait covers only the start.
  "$GO" build -o /dev/null .
  "$quivr" plugin inspect . > "$work/static-source-inspect.log"
  "$quivr" plugin test --startup-timeout 120s --report "$work/static-source-contract-report.json" . > "$work/static-source-contract.log" 2>&1 || { cat "$work/static-source-contract.log"; exit 1; }
  grep -q "^CERTIFIED" "$work/static-source-contract.log" || { cat "$work/static-source-contract.log"; exit 1; }
  grep -q "PASS  credentials" "$work/static-source-contract.log" || { cat "$work/static-source-contract.log"; exit 1; }
  echo "quivr plugin test certified the Go SDK sample connector: $work/static-source-contract-report.json"
}

unit_hash_embedder() {
  cd "$root/sdks/go/examples/hash-embedder"
  "$GO" build -o /dev/null .
  "$quivr" plugin inspect . > "$work/hash-embedder-inspect.log"
  "$quivr" plugin test --startup-timeout 120s --report "$work/hash-embedder-contract-report.json" . > "$work/hash-embedder-contract.log" 2>&1 || { cat "$work/hash-embedder-contract.log"; exit 1; }
  grep -q "^CERTIFIED" "$work/hash-embedder-contract.log" || { cat "$work/hash-embedder-contract.log"; exit 1; }
  grep -q "PASS  embed_query" "$work/hash-embedder-contract.log" || { cat "$work/hash-embedder-contract.log"; exit 1; }
  echo "quivr plugin test certified the Go SDK sample ingestion plugin: $work/hash-embedder-contract-report.json"
}

unit_fusion_retriever() {
  cd "$root/sdks/go/examples/fusion-retriever"
  "$GO" build -o /dev/null .
  "$quivr" plugin inspect . > "$work/fusion-retriever-inspect.log"
  "$quivr" plugin test --startup-timeout 120s --report "$work/fusion-retriever-contract-report.json" . > "$work/fusion-retriever-contract.log" 2>&1 || { cat "$work/fusion-retriever-contract.log"; exit 1; }
  grep -q "^CERTIFIED" "$work/fusion-retriever-contract.log" || { cat "$work/fusion-retriever-contract.log"; exit 1; }
  grep -q "PASS  replay .*retrieval" "$work/fusion-retriever-contract.log" || { cat "$work/fusion-retriever-contract.log"; exit 1; }
  echo "quivr plugin test certified the Go SDK sample retrieval plugin: $work/fusion-retriever-contract-report.json"
}

# First-party Go connector plugins (plugins/<id> with a go.mod, each its own
# module on the SDK): go vet, their unit tests (parity with the connector they
# replace included), then `quivr plugin test` (JSON report in
# .scratch/plugin-sdk/<id>-contract-report.json). scripts/plugin_<id>_fixtures.py
# (the id with - as _), when present, serves the plugin's fake source until this
# worker ends and prints the fixtures that point at it.
unit_plugin() {
  local id=$1 dir="$root/plugins/$1"
  cd "$dir"
  check_go_module "plugins/$id"
  "$GO" build -o /dev/null .
  if [ "$id" = multimodal-embed ]; then
    python3 "$root/scripts/multimodal_embed_plugin.py" --quivr "$quivr" --out "$work/multimodal-embed"
    return
  fi
  "$quivr" plugin inspect . > "$work/$id-inspect.log"
  if [ "$id" = core-ingest ]; then
    return
  fi
  helper_pid=""
  trap 'if [ -n "${helper_pid:-}" ]; then kill "$helper_pid" 2>/dev/null || true; wait "$helper_pid" 2>/dev/null || true; fi' EXIT
  fixtures=()
  helper="$root/scripts/plugin_${id//-/_}_fixtures.py"
  if [ -e "$helper" ]; then
    rm -f "$work/$id-fixtures.txt"
    python3 "$helper" "$work/$id-fixtures" > "$work/$id-fixtures.txt" &
    helper_pid=$!
    for _ in $(seq 100); do [ -s "$work/$id-fixtures.txt" ] && break; sleep .05; done
    for f in $(cat "$work/$id-fixtures.txt"); do fixtures+=(--fixture "$f"); done
    [ ${#fixtures[@]} -gt 0 ] || { echo "$helper wrote no fixtures" >&2; exit 1; }
  fi
  # scripts/plugin_crossmodal_image_fixtures.py certifies both the builtin space
  # and the authenticated HTTP bearer space (crossmodal.image.external) using
  # CROSSMODAL_API_KEY so the credentials check exercises the live secret path.
  env_prefix=()
  if [ "$id" = crossmodal-image ]; then
    env_prefix=(CROSSMODAL_API_KEY=crossmodal-certify-secret)
  elif [ "$id" = audio-transcribe ]; then
    env_prefix=(AUDIO_TRANSCRIBE_API_KEY=audio-certify-key)
  fi
  env ${env_prefix[@]+"${env_prefix[@]}"} "$quivr" plugin test --startup-timeout 120s --report "$work/$id-contract-report.json" ${fixtures[@]+"${fixtures[@]}"} . > "$work/$id-contract.log" 2>&1 || { cat "$work/$id-contract.log"; exit 1; }
  grep -q "^CERTIFIED" "$work/$id-contract.log" || { cat "$work/$id-contract.log"; exit 1; }
  if [ "$id" = crossmodal-image ]; then
    grep -q "PASS  embed_query .*crossmodal.image.external" "$work/$id-contract.log" || { cat "$work/$id-contract.log"; exit 1; }
  fi
  if [ "$id" = audio-transcribe ]; then
    grep -q "PASS  replay .*normalizer" "$work/$id-contract.log" || { cat "$work/$id-contract.log"; exit 1; }
  fi
  # A retrieval plugin (core-retrieve) declares no secret: its searches must replay instead.
  if grep -q "^  retrieval:" quivr-plugin.yaml; then
    grep -q "PASS  replay .*retrieval" "$work/$id-contract.log" || { cat "$work/$id-contract.log"; exit 1; }
    echo "quivr plugin test certified the $id retrieval plugin: $work/$id-contract-report.json"
    return
  fi
  # A normalizer without a connector or declared secrets (image-metadata) has no credentials to check.
  if ! grep -qE "^  connector:|^secrets:" quivr-plugin.yaml; then
    echo "quivr plugin test certified the $id plugin: $work/$id-contract-report.json"
    return
  fi
  grep -q "PASS  credentials" "$work/$id-contract.log" || { cat "$work/$id-contract.log"; exit 1; }
  # A plugin that declares attachments must have them exchanged, not skipped.
  if grep -q "^    attachments:" quivr-plugin.yaml; then grep -q "PASS  attachments" "$work/$id-contract.log" || { cat "$work/$id-contract.log"; exit 1; }; fi
  echo "quivr plugin test certified the $id connector plugin: $work/$id-contract-report.json"
}

unit_pids=()
unit_ids=()
first_status=0

cleanup_units() {
  for pid in ${unit_pids[@]+"${unit_pids[@]}"}; do
    kill "$pid" 2>/dev/null || true
  done
}
trap cleanup_units EXIT

launch_unit() {
  local id=$1 fn=$2
  ( "$fn" "$id" ) > "$work/$id.out" 2>&1 &
  unit_pids+=("$!")
  unit_ids+=("$id")
}

reap_oldest_unit() {
  local pid=${unit_pids[0]:-}
  local id=${unit_ids[0]:-}
  [ -n "$pid" ] || return 0
  local rc=0
  wait "$pid" || rc=$?
  cat "$work/$id.out" 2>/dev/null || true
  if [ "$rc" -ne 0 ] && [ "$first_status" -eq 0 ]; then
    first_status=$rc
  fi
  unit_pids=("${unit_pids[@]:1}")
  unit_ids=("${unit_ids[@]:1}")
}

enqueue_unit() {
  while [ "${#unit_pids[@]}" -ge "$jobs" ]; do
    reap_oldest_unit
  done
  launch_unit "$@"
}

enqueue_unit static-source unit_static_source
enqueue_unit hash-embedder unit_hash_embedder
enqueue_unit fusion-retriever unit_fusion_retriever

for mod in "$root"/plugins/*/go.mod; do
  [ -e "$mod" ] || continue
  enqueue_unit "$(basename "$(dirname "$mod")")" unit_plugin
done

while [ "${#unit_pids[@]}" -gt 0 ]; do
  reap_oldest_unit
done

if [ "$first_status" -ne 0 ]; then
  exit "$first_status"
fi

# Multi-call Go plugins bundle (deploy/plugins): vet and test role dispatch/builds.
check_go_module deploy/plugins
