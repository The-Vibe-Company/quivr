# Lean Postgres hot fence and Weaviate projection

Date: 2026-12-05

Status: accepted

## Decision

Adopt Option A (Hybrid Lean) in three waves. PostgreSQL remains the system of
record and makes the atomic serving decision. Weaviate serves retrieval,
filtered Catalog browse candidates, and immutable display payloads. Facets
use PostgreSQL snapshots and compact rollups. Retrieval keeps the pinned
`google/embeddinggemma-2` space and local ONNX query encoder.
[ADR 0010](0010-native-multimodal-architecture-on-embeddinggemma-2.md),
[ADR 0012](0012-one-multimodal-embedding-plugin.md).

## Context

Today, the hydration query couples a narrow authorization and Version check
to an 18-table join that also assembles response metadata and locates content.
Even a rejected candidate can incur reads across a working set much larger
than the serving decision requires. The derived
`projection_metadata_filter_values` entity-attribute-value (EAV) index also
expands each projected field or array member and repeats keys across heap
tuples and indexes. Sizing for the current layout puts the duplication at
roughly 5×, with 256-bit text keys repeated about 25 times per document in the
wide EAV layout. Together these costs contribute to an estimated 57 KB of
PostgreSQL storage per Record. Across 1M–50M documents, wide joins and
metadata probes face cold-read cliffs when their working sets exceed memory,
while Weaviate has capacity to serve filter and display reads.
[Hydration](../../internal/adapters/postgres/searchable.go),
[filter index maintenance](../../internal/adapters/postgres/indexes.go).

## Decision 1: PostgreSQL system of record and atomic hot fence

Keep the final serving check as a bounded batch against one PostgreSQL
snapshot. Resolve the Organization, Corpus and served Projection Generation,
then validate the candidate's Record, Version and Segment against canonical
state. Enforce the Record ACL and source-grant precedence, `withdrawn` and
Tombstones, `quarantined`, `baseline_ready`, and `current_version_id`. Read
the authoritative Segment `text_sha256` with that decision. Canonical writes,
identity, content references and lifecycle state remain in PostgreSQL.

The serving decision must observe any ACL or source-grant revocation committed
before the final fence. Recheck after asynchronous payload or content reads
and before returning bytes or issuing media handles. A missing, archived,
denied, stale or mismatched candidate fails closed. Weaviate can receive a
projection write before PostgreSQL commits publication, and stale objects can
remain throughout the default one-hour purge grace. Those windows make
projection-only admission unsafe even with prefiltering and prompt purging.
[Canonical visibility](../../internal/adapters/postgres/visibility.go),
[projection purge](../../internal/retrieval/purge.go).

## Decision 2: Weaviate retrieval, filtered browse and display payload

- Use Weaviate for lexical and vector retrieval. Use native gRPC
  `pb.GroupBy` for grouped dense retrieval once it matches candidate coverage
  and representative passage selection. Use ACORN for filtered HNSW and
  range indexes for numeric predicates. Keep the searchable index on BM25
  fields and disable their filter bitmaps where the fields serve only keyword
  search. [gRPC search protocol](https://github.com/weaviate/weaviate/blob/v1.39.14/grpc/proto/v1/search_get.proto),
  [filter strategies](https://docs.weaviate.io/weaviate/concepts/filtering).
- Project a Catalog item per Record Version. Use a date-typed `acceptedAt`
  with `indexRangeFilters`. Enable `indexNullState` on the Catalog collection
  for native `IsNull` predicates on `acceptedAt`. Publication, replay and
  backfill write the canonical timestamp when present and omit it otherwise.
  Read dated items first, seeking by descending acceptance time, Record ID and
  Version ID. When that bucket is exhausted, seek within the undated bucket by
  descending Record ID and Version ID. The Version ID is the final
  tie-breaker in both buckets so each seek key identifies one projected item.
  Encode and validate the bucket, date when present, Record ID and Version ID
  in the opaque cursor bound to the route and filter selection. Batch
  candidates through the PostgreSQL fence, refill within a work bound when
  candidates are rejected, and advance over examined candidates without
  exposing rejected identities.
  [Null-state filters](https://docs.weaviate.io/weaviate/api/graphql/filters#by-null-state).
- Keep immutable display fields and `passageText` as disk-backed Weaviate
  object properties with `indexFilterable: false` and
  `indexSearchable: false`. Bind payloads to the fenced identities and
  verify the passage bytes against `pg_text_sha256`, the canonical digest
  read by the fence. An absent payload or digest mismatch takes the verified
  canonical content path when available, otherwise the passage is withheld.
  Display copies confer no authority to issue content or media handles.
  [Property indexes](https://docs.weaviate.io/weaviate/concepts/indexing/inverted-index),
  [Record-scoped content delivery](0010-native-multimodal-architecture-on-embeddinggemma-2.md).

## Decision 3: Compact facets and rollups

Extend `facet_snapshots` with native `modality`. Use compact integer-interned
facet storage for exact filtered counts and rollups for eligible snapshot
reads. Store each distinct value in a dictionary and use integer IDs in
postings instead of repeating wide keys per document. Count a Record at most
once per value, retain UTC date buckets, and preserve existing snapshot
freshness and approximation markers. Shared snapshots can serve only
queries for which their membership is valid. Caller-scoped counts apply
the canonical visibility and eligibility predicates before aggregation.
Each Corpus contributes counts exact at its own snapshot time. A merged
result reports the oldest participating snapshot time as `as_of`. Combine
snapshots only when every participating Corpus has a usable snapshot for
its routed Generation and the requested buckets can be merged exactly.
Eligible facet reads trigger bounded refreshes for stale or missing snapshots.
The refresh can finish after the originating read returns.
[Facet snapshots](../../internal/adapters/postgres/facet_snapshots.go).

Weaviate `Aggregate` lacks a DocValues-style columnar aggregation path and
native date histograms. Its group state grows with distinct array members,
so it can exhaust memory on high-cardinality `text[]` at scale. Keeping the
existing wide PostgreSQL EAV for facets would retain the write and storage
amplification even after browse moves. Retire that derived index once compact
facets and filtered browse reach parity.
[Weaviate grouping implementation](https://github.com/weaviate/weaviate/blob/v1.39.14/adapters/repos/db/aggregator/grouper.go),
[PostgreSQL facets](../../internal/adapters/postgres/facets.go).

## Consequences and invariants

| Responsibility | PostgreSQL | Weaviate |
| --- | --- | --- |
| Canonical state and serving | Record and Version identity, routing, lifecycle, readiness, ACL and grant enforcement | Rebuildable routing and visibility prefilters |
| Search and filtered browse | Atomic admission of candidates, canonical fallback | Candidate ranking, dense grouping and Catalog keyset selection |
| Payload and integrity | Canonical content references and checksums | Immutable display copies and passage bytes |
| Facets | `facet_snapshots`, exact filtered counts and compact rollups | Filter predicates for candidates |

This adds projection storage and makes fast browse dependent on projection
coverage. It reduces the PostgreSQL working set required to serve a hit.
Projection rebuilds, partial publication and purge lag may affect recall or
trigger fallback. Every response still depends on canonical authorization,
currentness and passage integrity.

1. **Wave 1 — Control plane and Weaviate hygiene.** Record the decision and
   establish baselines. Remove unused property indexes and validate routing,
   range filters and dense grouping before enabling them on served generations.
2. **Wave 2 — Hot fence, display payload and filtered browse.** Backfill a new
   Generation and compare candidates, page boundaries, display bytes and
   authorization with the canonical paths before cutover. Exercise ACL and
   grant changes, withdrawals, stale Versions and payload corruption. Keep
   the canonical path available during rollout.
3. **Wave 3 — Compact facets and PostgreSQL diet.** Backfill dictionaries and
   modality-aware snapshots, compare exact counts and date buckets, and wait
   until readers can use the new paths before retiring the wide EAV writes
   and indexes. Measure relation size and both warm and cold latency at
   representative corpus sizes before removing the fallback.

## Baseline benchmarks

Run the PostgreSQL benchmark with `QUIVR_ADAPTER_CONFIG` pointing at a local
PostgreSQL login with `CREATEDB`. It creates a disposable 10,000-Record
fixture, warms each path and reports pgx query executions, allocations and
wall time per operation. Run the Weaviate schema check and grouped dense
conversion benchmark offline. These fixtures isolate baseline paths for
repeatable comparisons. Large-corpus storage and cold-read behavior require
separate runs.

```sh
go test ./internal/adapters/postgres -run '^$' -bench '^BenchmarkHybridLeanCatalog$' -benchmem
go test ./internal/adapters/weaviate -run 'HybridLean' -bench '^BenchmarkHybridLeanGroupedDenseCandidates$' -benchmem
```
