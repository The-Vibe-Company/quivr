GO ?= go
.PHONY: dev dev-fast env check check-changed verify down reset migrate adapter-postgres test test-go test-python test-eval test-sdk-python test-sdk-go contracts generate demo demo-reset verify-demo demo-perf demo-journeys measure measure-backfill measure-upgrade measure-archive perf-bench eval load docs start-pages docs-site docs-site-check docs-preview denylist migrations migration migration-restamp image-context plugin-boundary conformance conformance-validate migration-compatibility infrastructure-check

dev down reset migrate:
	GO=$(GO) python3 scripts/local.py $@
# Fast local loop: skips TEI/model download and optional sidecars, using cached hash-embedder + core-retrieve.
dev-fast:
	GO=$(GO) QUIVR_DEV_PROFILE=fast python3 scripts/local.py dev
# Prints the export lines of the make dev stack's API address, key and webhook destination: eval "$$(make -s env)".
env:
	@python3 scripts/local.py env
demo:
	GO=$(GO) python3 scripts/demo.py dev
demo-reset:
	GO=$(GO) python3 scripts/demo.py reset
verify-demo:
	GO=$(GO) python3 scripts/demo.py verify
# The demo's speed against quivr-search/perf/budgets.json on a seeded stack of its own (THE-1041); not part of verify.
demo-perf:
	GO=$(GO) python3 scripts/demo.py perf
# The demo's main journeys with the TesterArmy e2e runner on a stack of its own (Spec 26); not part of verify.
demo-journeys:
	GO=$(GO) python3 scripts/demo.py journeys
# Everything that needs no Docker stack; run it before pushing (about two minutes on a laptop).
# Groups, and the read-only guards, run side by side with each log printed when it finishes;
# jobs=1 streams them in order and stops at the first failure, as before.
check:
	GO=$(GO) python3 scripts/check.py $(if $(check-group),--group $(check-group)) $(if $(jobs),--jobs $(jobs))
# Only the check groups CI selects for this branch's changes since base (default origin/main),
# committed or not; an unclassified path runs them all. make check stays the gate before pushing.
check-changed:
	GO=$(GO) python3 scripts/check.py --changed $(or $(base),origin/main) $(if $(jobs),--jobs $(jobs))
# make check, then every part of the stack verification one after another, then the demo.
# make verify part=<name>[,<name>] runs only those parts, without make check; parts are listed
# in scripts/local.py (parts) and CI runs them in parallel.
verify: $(if $(part),,check)
	GO=$(GO) python3 scripts/local.py verify $(if $(part),--part $(part))
# PostgreSQL adapter suite on a bare migrated database (THE-699): make adapter-postgres [args='-run TestX']
adapter-postgres:
	GO=$(GO) python3 scripts/adapter_postgres.py $(args)
test: test-go test-python test-eval test-sdk-python test-sdk-go
test-go:
	$(GO) vet ./...
	GO=$(GO) python3 scripts/check.py --go .
	cd tests/fakes && $(GO) vet ./...
	GO=$(GO) python3 scripts/check.py --go tests/fakes
test-python:
	$(CONFORMANCE_PYTHON) scripts/check.py --unittest conformance --module conformance.test_runner
	python3 scripts/check.py --unittest scripts
	python3 scripts/check.py --unittest deploy/modal
	@for dir in .agents/skills/*/scripts; do \
		set -- "$$dir"/test_*.py; \
		[ -f "$$1" ] || continue; \
		python3 scripts/check.py --unittest "$$dir" || exit $$?; \
	done
test-eval:
	python3 scripts/check.py --unittest scripts/eval --preload ranx $(if $(eval-shard),--shard $(eval-shard))
test-sdk-python:
	GO=$(GO) bash scripts/plugin_sdk.sh
test-sdk-go:
	GO=$(GO) bash scripts/plugin_sdk_go.sh
# Explicit retrieval measurement (THE-661); not part of verify.
measure:
	GO=$(GO) python3 scripts/measure.py
# Live ingestion freshness while a backfill runs (THE-784); not part of verify.
measure-backfill:
	GO=$(GO) python3 scripts/measure_backfill.py
# A live plugin upgrade, drain, rollback and backfill under load, gated on no lost Record and no API failure
# outside api restarts (THE-786); not part of verify.
measure-upgrade:
	GO=$(GO) python3 scripts/measure_upgrade.py
# Synthetic archive throughput on an existing stack; add --hosted-fake for loopback provider measurements. Outside CI.
measure-archive:
	GO=$(GO) python3 scripts/measure_archive.py $(args)
# Reproducible local or remote cold/warm search + ingestion benchmark harness; not part of verify.
perf-bench:
	GO=$(GO) python3 scripts/perf_bench.py $(args)
# Search quality on public evaluation sets (THE-775, docs/agents/evaluation.md); not part of verify.
# Needs scripts/eval/requirements.txt. make eval [args='--sets scifact --baseline <report.json>']
eval:
	GO=$(GO) python3 scripts/eval/run.py $(args)
# Synthetic provider load measurements, local only; never part of check or verify.
load:
	GO=$(GO) python3 scripts/load.py $(args)
generate:
	GO=$(GO) bash scripts/contracts.sh generate
contracts:
	GO=$(GO) bash scripts/contracts.sh check
# Fails on an undeclared or missing doc page, a broken link or a missing path, a page over its line budget,
# a malformed glossary term, a stale start page or documentation site, or an edited dated doc or accepted ADR
# (compared with where the branch forked from origin/main); see docs/inventory.toml and docs/agents/documentation.md.
docs: diagrams-check
	python3 scripts/docs.py
# Diagram rendering needs the pinned Node dependencies and Chromium installed once.
.PHONY: diagrams diagrams-check
diagrams:
	python3 tools/diagrams/build.py
diagrams-check:
	python3 tools/diagrams/build.py --check
# Regenerates the per-reader start pages (docs/start/) from docs/inventory.toml, then checks.
start-pages:
	python3 scripts/docs.py --write-start-pages
# The public documentation site (THE-719): docs-site regenerates docs-site/ from the living pages
# (scripts/mintlify_site.py; needs PyYAML from contracts/http/v0/checks/requirements.txt). docs-site-check runs
# the pinned Mintlify CLI on it as CI does, and docs-preview serves it on http://localhost:3000 (Node 20.17+).
MINT ?= npx --yes mint@4.2.952
docs-site:
	python3 scripts/mintlify_site.py
docs-site-check:
	cd docs-site && $(MINT) validate && $(MINT) broken-links --check-anchors
docs-preview:
	cd docs-site && $(MINT) dev
# Fails when a denylisted (hashed) customer term appears; see scripts/denylist.py.
denylist:
	python3 scripts/denylist.py
infrastructure-check:
	python3 deploy/infrastructure.py generate --check
# Fails when code under plugins/ or sdks/go/ imports the engine's internal/ packages.
plugin-boundary:
	python3 scripts/plugin_boundary.py
# Fails when either core image build stage misses a Go package the binary imports.
image-context:
	$(if $(filter 0,$(QUIVR_CHECK_IMAGE_CONTEXT)),@echo "Image context check skipped by CI path selection",GO=$(GO) python3 scripts/image_context.py)
# Fails when a migration added here sorts before main's latest; see scripts/migrations.py.
migrations:
	python3 scripts/migrations.py check
# Run the previous merge-base binary against the expanded schema (Linux x86_64).
migration-compatibility:
	GO=$(GO) python3 scripts/migration_compatibility.py $(args)
# New migration named by the current UTC time: make migration name=<slug>
migration:
	python3 scripts/migrations.py new $(name)
# Move a migration after main's latest: make migration-restamp file=<name>.sql
migration-restamp:
	python3 scripts/migrations.py restamp $(file)

# Local requirement measurements, never run by CI. Example: make conformance suite=example version=v2.0.0-alpha.1
CONFORMANCE_PYTHON ?= python3
conformance:
	GO=$(GO) $(CONFORMANCE_PYTHON) conformance/runner.py --suite "$(or $(suite),example)" $(if $(version),--version "$(version)") $(args)
# make check needs conformance/requirements.txt (the same pins installed by the CI contract lane).
conformance-validate:
	$(CONFORMANCE_PYTHON) conformance/runner.py --validate
