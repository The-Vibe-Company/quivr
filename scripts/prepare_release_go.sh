#!/usr/bin/env bash
# Run from the repository root with GOMODCACHE pointing at a dedicated cache.
set -euo pipefail
: "${GOMODCACHE:?Set GOMODCACHE to the release Go cache}"
export GOWORK=off GOTOOLCHAIN=local
repo_root=$PWD

# Each module only shares the Go cache, so four bounded workers can download and
# verify concurrently. xargs waits for every worker, then reports any failure
# through the pipeline status; set -e stops here before the lock check.
export repo_root
printf '%s\0' go.mod deploy/plugins/go.mod plugins/*/go.mod |
    xargs -0 -r -n 1 -P 4 bash -c '
        set -euo pipefail
        module="$1"
        module_dir=$(dirname -- "$module")
        echo "Preparing locked modules for $module_dir"
        (cd "$module_dir" && python3 "$repo_root/scripts/ci_fetch.py" -- go mod download && go mod verify) || {
            status=$?
            printf "Preparing locked modules failed for %s (exit %s)\n" "$module" "$status" >&2
            exit 1
        }
    ' prepare-module

# Downloads must be verifiable against the locks that image builders get.
git diff --exit-code HEAD -- '*.mod' '*.sum'
