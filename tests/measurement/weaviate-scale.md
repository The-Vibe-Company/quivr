# Weaviate 1.40.8 streaming and tenant partitioning

The stream increased bulk throughput by 17.53% in the first pair, with a 4.33×
increase in terminal result p95 and a 15.36% increase in client allocations.
Four tenants reduced the largest compressed-vector bucket by 3.92× and met
relative dense recall parity. The warm and process-restart dense p95 ratios
exceeded the 1.35× ceiling. Both production candidates were discarded.

## Setup

The experiment used the published Linux amd64 Weaviate 1.40.8 binary with its
SHA-256 verified, Go 1.27.4, Quivr commit `7f8f09c90`, and the pinned v1.39.14
gRPC wire types. Server and client ran with `GOMAXPROCS=4` on the same Linux
host. Weaviate used `GOMEMLIMIT=1000MiB`, one node, replication factor 1, and
the schema created by the adapter's normal bootstrap, including named cosine
HNSW with RQ8. The benchmark supplies synthetic normalized 768-dimensional
vectors with a fixed random seed and supplies them directly to Weaviate.
The storage and transport measurements describe the sample sizes on one host.

The harness was frozen before the first baseline, and every phase used the same
compiled binary. Its source SHA-256 is
`3ded197bcf217e31dbeffaf8f2b10987336ce81e127fb4275637e95e9e55a3ea`.

## Transport

Each mode ingested 10,000 documents with six segments each into an empty tenant
on a fresh server data directory. The unary baseline uses the existing
`grpcInsertBatch` with one synchronous sender. The experiment uses one
persistent stream, waits for a receipt before the next send, and caps messages
at 100 segments in both modes. It processes server backoff messages and requires
a terminal outcome for every UUID before closing the stream. Timing includes
packing and terminal outcomes. Allocation totals are client-side Go
`TotalAlloc` and `Mallocs` deltas during the timed interval. Input generation
and the count and poison probes run outside that interval.

| Metric | Unary | Stream | Stream / unary |
| --- | ---: | ---: | ---: |
| Documents/s | 727.861166 | 855.487021 | 1.175344× |
| Batch acknowledgement p95, ms | 31.362388 | 37.259805 | 1.188041× |
| Batch terminal result p95, ms | 31.362388 | 135.707760 | 4.327086× |
| Client allocated bytes | 285,714,392 | 297,357,552 | 1.040751× |
| Client allocations | 1,379,824 | 1,591,775 | 1.153607× |

The stream returned 60,000 terminal successes over 600 requests, sent two
pacing updates, closed with EOF, and persisted 60,000 objects. Both transports
rejected one malformed property in a separate three-object batch and persisted
the two valid siblings. The stream identified the rejected UUID. The unary
adapter retried rejected indexes and returned a sanitized rejection count.
Streaming receipts confirm enqueue. Waiting for terminal results includes the
additional queueing delay. The measured transport runs cover a single sender.

A fresh reverse-order pair reproduced the tradeoff. An earlier unary repeat
overlapped a repository scan and was excluded.

| Metric | Unary repeat | Stream repeat | Stream / unary |
| --- | ---: | ---: | ---: |
| Documents/s | 728.848011 | 830.895314 | 1.140012× |
| Batch acknowledgement p95, ms | 31.870817 | 38.191764 | 1.198330× |
| Batch terminal result p95, ms | 31.870817 | 141.475404 | 4.439027× |
| Client allocated bytes | 286,703,496 | 297,410,384 | 1.037345× |
| Client allocations | 1,380,211 | 1,590,235 | 1.152168× |

The repeat verified all counts and both poison probes again.

## Tenant partitioning

The single-tenant control uses the production tenant name. The experiment
hashes the record ID into one of four tenants and keeps all segments of each
record together. Both layouts ingested the same 8,000 records and 40,000
segments with unary writes. Queries issue gRPC requests to all partitions
concurrently and merge segment results by cosine distance or raw BM25 score.
The query interval includes request packing, all RPCs, response decoding, and
the ranking merge. Each pass uses 200 independently seeded held-out queries.
The dense oracle exhaustively scores all 40,000 original vectors in float64 and
takes the exact top ten by cosine similarity.

Ingest went from 869.481979 to 828.434180 documents/s (−4.720949%). Batch p95
went from 31.775571 to 34.474937 ms (+8.495098%). Object counts matched every
route. Exact segment Recall@10 went from 1,973/2,000 (98.65%) to 1,975/2,000
(98.75%) in each pass. P=4 retained 100.101368% of P=1 recall, passing the
99.5% relative floor. Both layouts fell below 99.5% absolute recall.

| Pass | Mode | P=1 p50 / p95, ms | P=4 p50 / p95, ms | p95 ratio |
| --- | --- | ---: | ---: | ---: |
| First after ingest | Dense | 1.547002 / 1.940127 | 1.652642 / 2.032004 | 1.047356× |
| First after ingest | BM25 | 0.824120 / 1.078872 | 0.664760 / 0.972781 | 0.901665× |
| Warm | Dense | 1.490082 / 2.075022 | 1.710663 / 2.970141 | 1.431378× |
| Warm | BM25 | 0.791376 / 1.006152 | 0.709221 / 1.347007 | 1.338771× |
| Process restart | Dense | 1.363980 / 1.801122 | 1.554663 / 2.638868 | 1.465125× |
| Process restart | BM25 | 0.720670 / 1.094034 | 0.666306 / 1.189496 | 1.087257× |

The process-restart pass retained the operating system's file cache. P=1 ran
before P=4 on the same restarted process. File sizes below were measured after
graceful shutdown. The compressed bucket includes LSM metadata, and graph
files include the persisted HNSW commit log, whose size depends on compaction
state. Graph slots are Weaviate's `vector_index_size` metric sampled before
shutdown. The measurements quantify per-shard storage and graph capacity on
one host. Multi-node placement and per-shard RSS require separate measurements.

| Tenant | Segments | Compressed-vector bytes | HNSW file bytes | Combined bytes | Graph slots |
| --- | ---: | ---: | ---: | ---: | ---: |
| P=1 | 40,000 | 34,031,932 | 33,733,048 | 67,764,980 | 42,910 |
| P=4, shard 0 | 9,765 | 8,290,501 | 10,368,430 | 18,658,931 | 11,250 |
| P=4, shard 1 | 9,975 | 8,468,791 | 10,581,476 | 19,050,267 | 11,250 |
| P=4, shard 2 | 10,045 | 8,528,221 | 10,696,624 | 19,224,845 | 11,250 |
| P=4, shard 3 | 10,215 | 8,672,551 | 10,792,646 | 19,465,197 | 11,250 |

The largest partition used 3.924097× fewer compressed-vector bytes,
3.125559× fewer graph file bytes, and 3.481341× fewer combined bytes.
The four partitions had 45,000 total graph slots versus 42,910 for P=1.

For BM25, per-tenant term statistics shift the score scale. On identical
query–segment pairs shared by both top-ten lists, P=4 raw scores changed by
+0.663259% on average, 2.149786% mean absolute relative change, and 13.116775%
maximum absolute relative change. The top ten shared 1,216/2,000 hits, and
the top hit agreed on 158/200 queries. Score differences include local IDF and
length normalization, while ranking overlap also depends on ties. With exact fixture term counts,
the Weaviate IDF formula yields shard-local changes of −8.32% to +13.09%
for topic terms and −5.01% to +6.28% for subset terms. These are calculated
from the synthetic corpus, while the score deltas above come from live
queries. [Weaviate 1.40.8 IDF implementation](https://github.com/weaviate/weaviate/blob/v1.40.8/adapters/repos/db/inverted/terms/terms.go#L67)

## Reproduction

Run the published Weaviate 1.40.8 binary in a separate terminal on an isolated
host with a fresh, absolute `PERSISTENCE_DATA_PATH` for each transport mode.
These commands use anonymous loopback access for the experiment.

```sh
GOMAXPROCS=4 GOMEMLIMIT=1000MiB AUTHENTICATION_ANONYMOUS_ACCESS_ENABLED=true \
  DISABLE_TELEMETRY=true CLUSTER_HOSTNAME=bench GRPC_PORT=50071 \
  PROMETHEUS_MONITORING_ENABLED=true PERSISTENCE_DATA_PATH=/tmp/scale-data \
  weaviate --host 127.0.0.1 --port 18080 --scheme http
```

Build the harness once, then run each phase in the foreground after the
server's `/v1/.well-known/ready` endpoint returns success.

```sh
go test -c -tags weaviate_scale_measurement -o /tmp/weaviate-scale.test ./internal/adapters/weaviate
GOMAXPROCS=4 QUIVR_WEAVIATE_SCALE_PHASE=unary /tmp/weaviate-scale.test -test.v -test.run '^TestWeaviateScale$'
```

Repeat with `stream` against a separate fresh data directory. Run `p1` and
then `p4` on the unary server's data directory. Before shutdown, scrape
`vector_index_size` from port 2112. After a graceful shutdown, sum regular
file lengths under each reported tenant directory in `quivrtextv5`, using
`lsm/vectors_compressed_semantic_text_v1` for the compressed bucket and
`vectors_semantic_text_v1.hnsw.commitlog.d` for the graph log. Restart that
same server data directory and run `cold` for the restart and BM25 comparison.
