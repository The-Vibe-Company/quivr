#!/usr/bin/env bash
# Python Plugin SDK checks, run by `make test`:
#  1. the generated models and schema copies match the contracts;
#  2. the SDK unit tests pass;
#  3. a plugin scaffolded by `quivr plugin init` passes inspect and its own tests,
#     `quivr plugin dev --fixture` prints a response the engine accepts,
#     `quivr plugin test` certifies it (JSON report in
#     .scratch/plugin-sdk/contract-report.json), and a discovery digest
#     mismatch is reported;
#  4. an alert-rule plugin scaffolded by `quivr plugin init --kind
#     subscription` passes inspect, its own tests, `quivr plugin dev --fixture`
#     and `quivr plugin test` (JSON report in
#     .scratch/plugin-sdk/subscription-contract-report.json);
#  5. the reference plugin plugins/pdf-text passes its tests and `quivr plugin
#     test` (JSON report in .scratch/plugin-sdk/pdf-text-contract-report.json);
#  6. the alerts plugin plugins/alerts passes its tests, replays its keyword
#     fixture and passes `quivr plugin test` with its keyword and described
#     fixtures, described alerts talking to the fake System One server, never
#     TypeSafe (JSON report in .scratch/plugin-sdk/alerts-contract-report.json).
# Needs Python 3.12+ and network access for pip (like `make contracts`).
set -euo pipefail
cd "$(dirname "$0")/.."
root="$PWD"
GO=${GO:-go}
PYTHON=${PYTHON:-python3}
work="$PWD/.scratch/plugin-sdk"
mkdir -p "$work"

"$PYTHON" sdks/python/scripts/generate.py --check

test -x "$work/venv/bin/python" || "$PYTHON" -m venv "$work/venv"
editable_packages=(
  -e "$root/sdks/python"
  -e "$root/plugins/pdf-text"
  -e "$root/plugins/newsml-g2"
  -e "$root/plugins/alerts"
  -e "$root/plugins/jev-rerank"
)
if [ "${GITHUB_ACTIONS:-}" = true ]; then
  "$PYTHON" "$root/scripts/ci_dependencies.py" --cwd "$root" -- "$work/venv/bin/pip" install -q \
    --disable-pip-version-check --require-hashes -r "$root/scripts/ci-requirements-sdk.txt"
  "$PYTHON" "$root/scripts/ci_dependencies.py" --cwd "$root" -- "$work/venv/bin/pip" install -q \
    --disable-pip-version-check --no-deps --no-build-isolation "${editable_packages[@]}"
else
  # Pin runtime dependencies to the versions the contract checks already use.
  "$work/venv/bin/pip" install -q --disable-pip-version-check \
    -c "$root/contracts/http/v0/checks/requirements.txt" "${editable_packages[@]}"
fi

if [ "${GITHUB_ACTIONS:-}" = true ]; then
  for module in "$root" "$root/plugins/core-ingest"; do
    "$PYTHON" "$root/scripts/ci_dependencies.py" --cwd "$module" -- "$GO" mod download
  done
  export GOPROXY=off
fi

quivr=$(GO="$GO" "$PYTHON" "$root/scripts/go_bin_cache.py" ensure --name quivr --cwd "$root" --package ./cmd/quivr --materialize "$work/quivr")
export PATH="$work/venv/bin:$PATH"

detect_nproc() {
  local count=""
  if command -v nproc >/dev/null 2>&1; then
    count=$(nproc 2>/dev/null || true)
  elif command -v getconf >/dev/null 2>&1; then
    count=$(getconf _NPROCESSORS_ONLN 2>/dev/null || true)
  elif command -v sysctl >/dev/null 2>&1; then
    count=$(sysctl -n hw.ncpu 2>/dev/null || true)
  fi
  case "$count" in
    ''|*[!0-9]*|0) count=1 ;;
  esac
  printf '%s\n' "$count"
}

resolve_jobs() {
  local raw="${QUIVR_SDK_PYTHON_JOBS:-}"
  if [ -n "$raw" ]; then
    case "$raw" in
      *[!0-9]*)
        echo "QUIVR_SDK_PYTHON_JOBS must be a positive integer, got: $raw" >&2
        exit 2
        ;;
    esac
    if [ "$((10#$raw))" -lt 1 ]; then
      echo "QUIVR_SDK_PYTHON_JOBS must be a positive integer, got: $raw" >&2
      exit 2
    fi
    printf '%s\n' "$((10#$raw))"
    return
  fi
  local cpus
  cpus=$(detect_nproc)
  if [ "$cpus" -gt 4 ]; then
    printf '4\n'
  else
    printf '%s\n' "$cpus"
  fi
}

unit_sdk_tests() {
  cd "$root"
  "$work/venv/bin/python" -W error::ResourceWarning "$root/scripts/check.py" --unittest sdks/python/tests
}

unit_sdk_conformance() {
  cd "$root"
  "$work/venv/bin/python" "$root/scripts/plugin_sdk_conformance.py" python "$quivr" "$work/venv/bin/python"
}

unit_scaffold_demo() {
  local unit_dir="$1"
  cd "$unit_dir"
  "$quivr" plugin init demo > init.log
  cd demo

  "$quivr" plugin inspect . > inspect.log
  python3 "$root/scripts/check.py" --unittest tests
  "$quivr" plugin dev --fixture fixtures/sample.json > response.json 2> dev.log || { cat dev.log; exit 1; }
  python3 - <<'EOF'
import json
response = json.load(open("response.json"))
roles = [part["role"] for part in response["manifest"]["parts"]]
assert roles == ["title", "body", "body", "body"], roles
assert response["manifest"]["parts"][0]["content"]["text"] == "Quarterly field report"
assert response["extensions"]["demo.outline"] == {"schema_version": "1", "data": {"heading_count": 3, "heading_levels": ["h1", "h2"]}}, response.get("extensions")
log = open("dev.log").read()
assert "discovery matches quivr-plugin.yaml" in log, log
assert "response valid" in log, log
print("plugin dev replayed the scaffolded fixture:", roles)
EOF

  # Certify the template with the Contract Runner; CI uploads the JSON report.
  "$quivr" plugin test --report "$work/contract-report.json" . > contract.log 2>&1 || { cat contract.log; exit 1; }
  grep -q "^CERTIFIED" contract.log || { cat contract.log; exit 1; }
  echo "quivr plugin test certified the scaffolded template: $work/contract-report.json"

  # Serve a stale copy of the manifest: discovery must no longer match.
  cp quivr-plugin.yaml stale.yaml
  python3 - <<'EOF'
from pathlib import Path
source = Path("demo/normalizer.py")
source.write_text(source.read_text().replace('/ "quivr-plugin.yaml"', '/ "stale.yaml"'))
manifest = Path("quivr-plugin.yaml")
manifest.write_text(manifest.read_text() + "# edited after the plugin was built\n")
EOF
  if "$quivr" plugin dev --fixture fixtures/sample.json > /dev/null 2> mismatch.log; then
    echo "plugin dev accepted a discovery digest mismatch" >&2
    exit 1
  fi
  grep -q "discovery_mismatch  /manifest_digest" mismatch.log || { cat mismatch.log; exit 1; }
  echo "plugin dev reported the discovery digest mismatch"
}

unit_scaffold_subscription() {
  # An alert-rule plugin scaffolded by `quivr plugin init --kind subscription`:
  # inspect, its own tests, a replayed fixture and Contract Runner
  # certification. CI uploads the JSON report.
  local unit_dir="$1"
  cd "$unit_dir"
  "$quivr" plugin init alerts --kind subscription > init-alerts.log
  cd alerts
  "$quivr" plugin inspect . > inspect.log
  python3 "$root/scripts/check.py" --unittest tests
  "$quivr" plugin dev --fixture fixtures/sample.json > response.json 2> dev.log || { cat dev.log; exit 1; }
  python3 - <<'EOF'
import json
response = json.load(open("response.json"))
decisions = [(d["id"], d["decision"]) for d in response["decisions"]]
assert decisions == [("e1", "match"), ("e2", "no_match"), ("e3", "match"), ("e4", "match"), ("e5", "no_match")], decisions
assert response["decisions"][0]["evidence"]["part_keys"] == ["title", "body"], response["decisions"][0]
log = open("dev.log").read()
assert "5 decisions in 1 batches (3 match, 2 no_match, 0 not_ready)" in log, log
print("plugin dev replayed the scaffolded subscription fixture:", decisions)
EOF
  "$quivr" plugin test --report "$work/subscription-contract-report.json" . > contract.log 2>&1 || { cat contract.log; exit 1; }
  grep -q "^CERTIFIED" contract.log || { cat contract.log; exit 1; }
  grep -q "PASS  batch" contract.log || { cat contract.log; exit 1; }
  echo "quivr plugin test certified the scaffolded subscription template: $work/subscription-contract-report.json"
}

unit_scaffold_connector() {
  local unit_dir="$1"
  cd "$unit_dir"
  "$quivr" plugin init source --kind connector > init-source.log
  cd source
  "$quivr" plugin inspect . > inspect.log
  python3 "$root/scripts/check.py" --unittest tests
  "$quivr" plugin test --report "$work/connector-contract-report.json" . > contract.log 2>&1 || { cat contract.log; exit 1; }
  grep -q "^CERTIFIED" contract.log || { cat contract.log; exit 1; }
  echo "quivr plugin test certified the scaffolded connector: $work/connector-contract-report.json"
}

unit_scaffold_push() {
  # Push scaffold, certified without external services.
  local unit_dir="$1"
  cd "$unit_dir"
  "$quivr" plugin init push-demo --kind connector --push > init-push.log
  cd push-demo
  python3 "$root/scripts/check.py" --unittest tests
  "$quivr" plugin test --report "$work/push-scaffold-contract-report.json" . > contract.log 2>&1 || { cat contract.log; exit 1; }
  grep -q "^CERTIFIED" contract.log || { cat contract.log; exit 1; }
  echo "quivr plugin test certified the push scaffold: $work/push-scaffold-contract-report.json"
}

unit_push_source() {
  cd "$root/plugins/push-source"
  python3 "$root/scripts/check.py" --unittest tests
  "$quivr" plugin test --report "$work/push-source-contract-report.json" . > "$work/push-source-contract.log" 2>&1 || { cat "$work/push-source-contract.log"; exit 1; }
  grep -q "^CERTIFIED" "$work/push-source-contract.log" || { cat "$work/push-source-contract.log"; exit 1; }
  echo "quivr plugin test certified plugins/push-source: $work/push-source-contract-report.json"
}

unit_static_source() {
  cd "$root/sdks/python/examples/static-source"
  "$quivr" plugin inspect . > "$work/python-static-source-inspect.log"
  "$quivr" plugin test --report "$work/python-static-source-contract-report.json" . > "$work/python-static-source-contract.log" 2>&1 || { cat "$work/python-static-source-contract.log"; exit 1; }
  grep -q "^CERTIFIED" "$work/python-static-source-contract.log" || { cat "$work/python-static-source-contract.log"; exit 1; }
  echo "quivr plugin test certified the Python static source: $work/python-static-source-contract-report.json"
}

unit_pdf_text() {
  # The reference plugin plugins/pdf-text: unit tests (including fixture
  # reproducibility) and Contract Runner certification. CI uploads the report.
  cd "$root/plugins/pdf-text"
  python3 -W error::ResourceWarning "$root/scripts/check.py" --unittest tests
  "$quivr" plugin inspect . > "$work/pdf-text-inspect.log"
  "$quivr" plugin test --report "$work/pdf-text-contract-report.json" . > "$work/pdf-text-contract.log" 2>&1 || { cat "$work/pdf-text-contract.log"; exit 1; }
  grep -q "^CERTIFIED" "$work/pdf-text-contract.log" || { cat "$work/pdf-text-contract.log"; exit 1; }
  echo "quivr plugin test certified plugins/pdf-text: $work/pdf-text-contract-report.json"
}

unit_newsml_g2() {
  # NewsML-G2 owns field mapping/safety in its invocation tests; the Contract
  # Runner independently certifies both routed media types and deterministic replay.
  cd "$root/plugins/newsml-g2"
  python3 -W error::ResourceWarning "$root/scripts/check.py" --unittest tests
  "$quivr" plugin inspect . > "$work/newsml-g2-inspect.log"
  "$quivr" plugin test --fixture fixtures/sample.json --fixture fixtures/message.json --fixture fixtures/multi-item.json --fixture fixtures/oversized-header.json --fixture fixtures/photo.json --report "$work/newsml-g2-contract-report.json" . > "$work/newsml-g2-contract.log" 2>&1 || { cat "$work/newsml-g2-contract.log"; exit 1; }
  grep -q "^CERTIFIED" "$work/newsml-g2-contract.log" || { cat "$work/newsml-g2-contract.log"; exit 1; }
  echo "quivr plugin test certified plugins/newsml-g2: $work/newsml-g2-contract-report.json"
  # Exercise normalizer output through the real ingestion segmentation recipe.
  (cd "$root/plugins/core-ingest" && QUIVR_NEWSML_TEST_PYTHON="$work/venv/bin/python" "$GO" test -count=1 -run '^TestNewsMLMessagesFitIngestion$' ./plugin)
}

unit_alerts() {
  # The first-party alerts plugin plugins/alerts: unit tests (grammar, matching,
  # evidence, described alerts against the fake System One server), a replayed
  # fixture and Contract Runner certification of both kinds. CI uploads the report.
  local unit_dir="$1"
  local fake_port
  # Subshell-scoped (not local) so the EXIT trap still sees fake_pid after unit_alerts returns.
  fake_pid=""
  cleanup_fake() {
    if [ -n "${fake_pid:-}" ]; then
      kill "$fake_pid" 2>/dev/null || true
      wait "$fake_pid" 2>/dev/null || true
      fake_pid=""
    fi
  }
  trap cleanup_fake EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  cd "$root/plugins/alerts"
  python3 -W error::ResourceWarning "$root/scripts/check.py" --unittest tests
  "$quivr" plugin inspect . > "$work/alerts-inspect.log"
  "$quivr" plugin dev --fixture fixtures/sample.json > "$work/alerts-response.json" 2> "$work/alerts-dev.log" || { cat "$work/alerts-dev.log"; exit 1; }
  grep -q "8 decisions in 1 batches (5 match, 2 no_match, 1 not_ready)" "$work/alerts-dev.log" || { cat "$work/alerts-dev.log"; exit 1; }
  # Described alerts are certified against the fake System One server with a test key.
  fake_port=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
  python3 -m alerts.fake_system_one --port "$fake_port" --key test-key >"$unit_dir/fake-system-one.log" 2>&1 &
  fake_pid=$!
  python3 - "$fake_port" <<'EOF' || { cat "$unit_dir/fake-system-one.log"; exit 1; }
import sys, time, urllib.request
for _ in range(100):
    try:
        urllib.request.urlopen(f"http://127.0.0.1:{sys.argv[1]}/requests", timeout=1).close()
        sys.exit(0)
    except OSError:
        time.sleep(.05)
print(f"fake_system_one did not become ready on port {sys.argv[1]}", file=sys.stderr)
sys.exit(1)
EOF
  TYPESAFE_API_KEY=test-key TYPESAFE_API_URL="http://127.0.0.1:$fake_port/v1/systemone" \
    "$quivr" plugin test --report "$work/alerts-contract-report.json" --fixture fixtures/sample.json --fixture tests/data/described.json --fixture tests/data/vectors.json --fixture tests/data/vectors-not-ready.json . > "$work/alerts-contract.log" 2>&1 || { cat "$work/alerts-contract.log"; exit 1; }
  grep -q "PASS  batch            \[subscription\] tests/data/described.json" "$work/alerts-contract.log" || { cat "$work/alerts-contract.log"; exit 1; }
  grep -q "^CERTIFIED" "$work/alerts-contract.log" || { cat "$work/alerts-contract.log"; exit 1; }
  echo "quivr plugin test certified plugins/alerts: $work/alerts-contract-report.json"
}

unit_jev_rerank() {
  cd "$root/plugins/jev-rerank"
  python3 -W error::ResourceWarning "$root/scripts/check.py" --unittest tests
  "$quivr" plugin inspect . > "$work/jev-rerank-inspect.log"
  env -u TYPESAFE_API_KEY -u TYPESAFE_API_URL "$quivr" plugin test --report "$work/jev-rerank-contract-report.json" . > "$work/jev-rerank-contract.log" 2>&1 || { cat "$work/jev-rerank-contract.log"; exit 1; }
  grep -q "^CERTIFIED" "$work/jev-rerank-contract.log" || { cat "$work/jev-rerank-contract.log"; exit 1; }
  echo "quivr plugin test certified plugins/jev-rerank: $work/jev-rerank-contract-report.json"
}

e2e="$work/e2e"
logs="$work/logs"
rm -rf "$e2e" "$logs"
mkdir -p "$e2e" "$logs"

jobs=$(resolve_jobs)

# Start heavier units first to minimize tail latency, while always replaying logs
# in deterministic declared order.
schedule_units=(
  newsml_g2
  alerts
  sdk_tests
  jev_rerank
  scaffold_demo
  scaffold_subscription
  pdf_text
  sdk_conformance
  scaffold_connector
  scaffold_push
  push_source
  static_source
)

replay_units=(
  sdk_tests
  sdk_conformance
  scaffold_demo
  scaffold_subscription
  scaffold_connector
  scaffold_push
  push_source
  static_source
  pdf_text
  newsml_g2
  alerts
  jev_rerank
)

if [ "$jobs" -gt "${#schedule_units[@]}" ]; then
  jobs="${#schedule_units[@]}"
fi

sem_dir=$(mktemp -d "$work/sem.XXXXXX")
sem_fifo="$sem_dir/fifo"
mkfifo "$sem_fifo"
exec 3<>"$sem_fifo"
rm -rf "$sem_dir"

for ((i = 0; i < jobs; i++)); do
  printf '\n' >&3
done

worker_pids=()
cleanup_workers() {
  local pid
  for pid in ${worker_pids[@]+"${worker_pids[@]}"}; do
    kill "$pid" 2>/dev/null || true
  done
  exec 3>&- 2>/dev/null || true
}
trap cleanup_workers EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

run_unit_worker() {
  local unit="$1"
  local unit_dir="$e2e/$unit"
  local log="$logs/$unit.log"
  local rc_file="$logs/$unit.rc"
  local rc=0
  # Subshell-scoped (not local) so the EXIT trap still sees them after run_unit_worker returns.
  child_pid=""
  token_released=0
  mkdir -p "$unit_dir"
  cleanup_worker() {
    if [ -n "${child_pid:-}" ]; then
      kill "$child_pid" 2>/dev/null || true
      wait "$child_pid" 2>/dev/null || true
      child_pid=""
    fi
    if [ "${token_released:-0}" -eq 0 ]; then
      token_released=1
      printf '\n' >&3 2>/dev/null || true
    fi
  }
  trap cleanup_worker EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  (
    set -euo pipefail
    "unit_${unit}" "$unit_dir"
  ) </dev/null >"$log" 2>&1 3>&- &
  child_pid=$!
  wait "$child_pid" || rc=$?
  child_pid=""
  printf '%s\n' "$rc" > "$rc_file"
  return "$rc"
}

for unit in "${schedule_units[@]}"; do
  read -r _ <&3
  run_unit_worker "$unit" &
  worker_pids+=("$!")
done

wait_rc=0
for idx in "${!worker_pids[@]}"; do
  unit="${schedule_units[$idx]}"
  pid="${worker_pids[$idx]}"
  rc=0
  wait "$pid" || rc=$?
  if [ ! -f "$logs/$unit.rc" ]; then
    printf '%s\n' "$rc" > "$logs/$unit.rc"
  fi
  if [ "$rc" -ne 0 ] && [ "$wait_rc" -eq 0 ]; then
    wait_rc="$rc"
  fi
done
worker_pids=()
exec 3>&-
trap - EXIT INT TERM

first_failure=0
failed_units=()
for unit in "${replay_units[@]}"; do
  rc=1
  if [ -f "$logs/$unit.rc" ]; then
    rc=$(cat "$logs/$unit.rc")
  fi
  echo "=== plugin-sdk: $unit (exit $rc) ==="
  if [ -f "$logs/$unit.log" ]; then
    cat "$logs/$unit.log"
  fi
  if [ "$rc" -ne 0 ]; then
    failed_units+=("$unit($rc)")
    if [ "$first_failure" -eq 0 ]; then
      first_failure="$rc"
    fi
  fi
done

if [ "$first_failure" -ne 0 ]; then
  echo "plugin_sdk.sh failed units: ${failed_units[*]}" >&2
  exit "$first_failure"
fi
if [ "$wait_rc" -ne 0 ]; then
  exit "$wait_rc"
fi
