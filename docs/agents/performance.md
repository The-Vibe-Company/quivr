# Performance optimization guide

## Measurement discipline

- Run paired before/after benchmarks on fixed fixtures. Keep query seeds, corpus,
  candidate limits, concurrency and cache state comparable. Report p50 and p95
  separately, and record the conditions that produced the result.
- For DB and RPC changes, measure over a container hop or use `tc netem` and
  confirm roughly 1 ms round-trip time (RTT). Loopback hides the cost of
  successive round trips. Count calls alongside latency so added round trips
  are visible even when local timings improve.
- Require Recall and NDCG parity on the same queries. Preserve ACL enforcement,
  withdrawal, tombstone handling and SHA-256 verification on every fast path
  and fallback. Follow the [evaluation guide](evaluation.md) for ranking checks.

## PostgreSQL 17 hot paths and lock hygiene

- Avoid explicit parent-row `FOR KEY SHARE` locks in high-concurrency facet and
  ingestion triggers. Coordinate writers with transaction-scoped
  `pg_advisory_xact_lock` on consistent keys in a fixed order. Background
  pruners should use `pg_try_advisory_xact_lock` and defer work on contention.
- Guard metadata upsert updates with `IS DISTINCT FROM` on the values being
  written. Identical replays should create neither dead tuples nor extra WAL
  from an update.
- Under `REPEATABLE READ` or `SERIALIZABLE`, after
  `INSERT ... ON CONFLICT DO NOTHING` in a dictionary lookup, compare the
  number of locked or returned rows with the number of distinct requested
  keys. Raise SQLSTATE `40001` on any mismatch so the caller retries the
  transaction. A concurrent insert can win the conflict while its row is
  still invisible to the current snapshot, silently dropping postings.
- Replace per-record SQL loops with set-based `UNNEST` or batch statements.
  Keep hydration in one batch for `K < 128`. Sharding with
  `pg_export_snapshot` adds snapshot round trips that can regress p50 even
  when individual reads are faster.
- Prefer query or function optimizations that require no migration. Follow the
  [migration guide](migrations.md) when storage or schema must change.

## Weaviate and retrieval hot paths

- Omit a per-route ACL filter only for a default-field, non-lexical request
  (`q.Mode != "lexical"`). Require `InitialCollection`,
  `ItemKeywordsProjected`, at least one allowed source, no denied principals
  and no record overrides. Fence results on the visibility revision and
  retry with ACL filtering on drift.
- Use `groupSize=2` in native `pb.GroupBy` wherever intra-group ties need
  detection, including 64-passage windows. Fall back automatically to an
  ungrouped read on a tie that can change ranking. Keep the `smallSemantic`
  cutoff at 32 or below and avoid filter-only native grouping on Weaviate 1.40.x.
- Before using an inline compact display payload, verify the passage SHA-256,
  `simple_text` constraints and lead digest against canonical PostgreSQL
  facts. Use canonical hydration if the payload cannot be verified. Select
  display properties from the collection's schema cache to avoid
  unknown-property gRPC errors on fresh collections.
- Use gRPC `BatchDelete` for bulk seed cleanup. Bound hot property-name caches,
  guard them with a mutex and key them on all inputs that affect the name.

## Local ONNX encoder and reranking plugins

- Use `google/embeddinggemma-2` (EmbeddingGemma 2) as the mandatory embedder,
  including for the local ONNX query encoder.
- Before starting the ONNX session or server, clamp
  `effective_max_running <= threads`, then set
  `intra_op_threads = max(1, threads - effective_max_running + 1)`.
  ONNX Runtime uses `N - 1` intra-op workers for `N` intra-op threads, with
  admitted callers sharing the CPU budget.
- Use bounded spinning with `spin_duration_us=1000` and
  `spin_backoff_max=8`. This bounds idle CPU use while giving workers a
  chance to pick up the next operator without the passive wakeup cost.
- Strip ranking-independent fields on internal composed `core.retrieve`
  hops while preserving the data the final response needs. Key opt-in
  rerank score caches by `OrganizationID` plus model, endpoint and protocol
  so one tenant's requests cannot warm another tenant's cache.
- Require opt-in hybrid score margins before query performance prediction
  (QPP) can skip or narrow reranking. Keep complete passages for the
  cross-encoder and avoid trimming them to 256 bytes.

## BFF and web UI performance and browser resilience

- Check the content type before every `response.json()` call and catch parse
  errors. Safari/WebKit can report "The string did not match the expected
  pattern." for HTML proxy errors or empty bodies. Provide an
  `AbortSignal.any` fallback. Set the search fetch timeout above the engine's
  25 s hard cap, for example 35 s.
- Wait for `/demo/session` to confirm authentication before making any
  protected `/demo/*` request. Batch independent fast facets and use
  stale-while-revalidate caching in the BFF, purged on corpus drop. Serve
  scope-sensitive browser responses with `private, no-cache` and revalidate
  with a weak ETag.
- Use native `filter.modalities` and handle `422 modality_filter_unavailable`
  with an explicit fallback. Avoid multi-OR `source_type` predicates, and
  preserve the selected filter in any fallback that returns results.
  Read `Server-Timing` as `total ?? app` without summing overlapping phases.
- In the [web app](../../quivr-search/README.md), keep heavy list views
  mounted across detail navigation. Mark the inactive view `hidden` and keep
  a single accessible `<main>` and `<h1>`. Bound cache size and TTL, and
  clear cached state on `401`.
- For timeline hover, update the affected `data-hover` attributes in
  `useLayoutEffect` to avoid reconciling thousands of bars. Pass a bounded
  `{ timeout }` to `requestIdleCallback` so work cannot wait indefinitely.

## Proven patterns

Set `disable_nagle_algorithm = True` (`TCP_NODELAY`) for loopback HTTP/1.1 keep-alive servers that write headers and body separately. This removed a 42 ms Nagle plus delayed-ACK stall.<br>Use statement transition tables and deferred trigger draining for PG17 writers under `REVOKE TEMP`. Drain without temp tables and take `pg_advisory_xact_lock` in sorted lock-ID order.<br>Bound point probes and switch to ordered catalog index seeks for dense conflicts. This was 57× faster at 10k conflicts and kept the zero-conflict path at 1.4 ms.<br>Coalesce cold rerank cache misses with tenant-scoped single-flight. Burst GPU calls dropped from 8 to 1 with cancellation safety and zero score drift.

## Verified dead-ends

Retry only when the underlying constraint changes. Reproduce the failure on
the same fixture before comparing a new approach.

| Attempt | Observed failure |
| --- | --- |
| Bypass `compact_embeddings` using coverage bitmaps alone | Loses canonical `EmbeddingArtifactId` provenance. |
| Retire `segments_by_version` | Saved about 5% of segment storage and slowed all measured coverage probes. |
| Shard hydration with `pg_export_snapshot` at `K=50` over 1 ms RTT | Text-only adapter p50 rose from 3.80 to 6.92 ms (0.55× baseline speed). |
| Raise the `smallSemantic` native `pb.GroupBy` cutoff from 32 to 64 | Regressed p50 at `K=50`. |
| Use filter-only native Weaviate `GroupBy` on 1.40.x | The server rejected the query. |
| Trim passages to 256 bytes for reranking | NDCG@10 fell 5.36% relative to baseline. |
| CPU encoding, Weaviate, image crops and ingestion | **Preallocate ORT `IOBinding` on CPU EmbeddingGemma 2**. 23.14 → 23.25 ms (0% gain).<br>**Lower Weaviate `flatSearchCutoff` from 40,000 to 0 with PathSeer**. On a 30k photo tenant, 5.79 ms at 100% Recall@50 became 7.73 ms at 93.4%.<br>**Replace negated crop filters with positive `ContainsAny("regionLabel", ...)`**. Lost unlabeled legacy images with no speedup.<br>**Downscale `quads_70` crops to 512 px with lossy JPEG**. Q90 cosine 0.9908 and Q100 4:4:4 cosine 0.9977 both missed the 0.999 EmbeddingGemma 2 floor.<br>**Blind-skip `classifyDocuments` for monotonic Weaviate rebuild batches**. Unsafe after a crash between the Weaviate commit and SQL coverage commit.<br>**Coalesce `SaveEmbeddingGroup` writes for 250 µs**. 4.841 → 5.986 ms (23.7% higher latency).<br>**Use INT4 `model_q4.onnx` or `model_q4f16.onnx` for CPU EmbeddingGemma 2**. Minimum cosine and top-10 overlap fell to 0.968 and 0.930 versus INT8's 0.9995 and 0.994. `q4f16` also ran slower on CPU.<br>**Add an in-process LRU to `text_encoder.py`**. Cold p50 rose from 49.55 to 51.60 ms. |
| Reranking and PostgreSQL writes | **Use a 1,500-rune query window or a dual-leg top-16 confidence cliff for reranking**. Dropped 12/12 hard rescues and lost 33–50 percentage points of NDCG@10.<br>**Write directly with `pgx.CopyFrom` or stage in a `TEMP` table**. Direct COPY broke `23505` idempotent replay. TEMP staging took 5 RTTs and failed under `REVOKE TEMP`.<br>**Finish segmentation in a single CTE**. Broke progress-before-purge visibility.<br>**Migrate TOAST storage to LZ4 broadly**. Read/WAL gains stayed below 2×.<br>**Use FP8 W8A8 + SDPA + compile on H100**. Slower at K=20 and K=50 with Spearman 0.9971 and >90 s cold start. BF16 + SDPA + compile won at 1.30×–1.42× speedup, Spearman 0.99965, 99% top-10 overlap and 34.2 s cold start. |
