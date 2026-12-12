# Deploy inference on Modal

## Serve EmbeddingGemma 2

Use the shared [H100 inference service](inference_h100.py) for the pinned
`google/embeddinggemma-2` text and image endpoint. It returns 768-dimensional
vectors and shares at most one GPU with the other inference stages.

Create a Modal secret named `quivr-inference` containing
`INFERENCE_API_KEY`, a random ASCII bearer token without whitespace. Supply
the same token to the Quivr API and worker as `EMBED_API_KEY`. Set the API and workers'
`EMBED_URL` to the deployment's HTTPS origin and set
`QUIVR_DEMO_EMBEDDING=gemma`. The entrypoint adds `/v1`, pins the
`multimodal.embed` sidecar and uses the exact EmbeddingGemma 2 tokenizer.

Before rolling out Quivr, check the inference service's authenticated
`POST /v1/embeddings` endpoint with a text input and an image input in
separate requests. Require a 768-value vector for both. The plugin already
uses the service's image input format. For existing Corpora, follow the
[rebuild and compatibility procedure](../railway/hosted-embeddings.md).
Text queries can use the
[pinned CPU encoder](../railway/README.md#optional-cpu-query-encoding).

## Serve a TEI-compatible reranker on Modal

Deploy [the reranker app](reranker.py) from the repository root with Python
3.12 and `modal==1.6.1`. Create a Modal secret called `quivr-reranker` with
`RERANKER_API_KEY`, a random printable ASCII bearer token without spaces.
Use the Modal secret editor or a private dotenv file outside the repository.

```sh
modal secret create quivr-reranker --from-dotenv /private/path/reranker.env
modal deploy deploy/modal/reranker.py
```

The app defaults to [Qwen3-Reranker-4B](https://huggingface.co/Qwen/Qwen3-Reranker-4B/tree/22e683669bc0f0bd69640a1354a6d0aebcfeede5)
(Apache-2.0, 4,096 tokens per pair). Set `RERANKER_MODEL` before deployment to
select [Qwen3-Reranker-0.6B](https://huggingface.co/Qwen/Qwen3-Reranker-0.6B/tree/e61197ed45024b0ed8a2d74b80b4d909f1255473)
(Apache-2.0, 4,096 tokens), [bge-reranker-v2-m3](https://huggingface.co/BAAI/bge-reranker-v2-m3/tree/953dc6f6f85a1b2dbfca4c34a2796e7dde08d41e)
(Apache-2.0, 8,192 tokens), or [bge-reranker-base](https://huggingface.co/BAAI/bge-reranker-base/tree/2cfc18c9415c912f9d8155881c133215df768a70)
(MIT, 512 tokens). The image verifies the pinned model card license, bakes
safetensors weights for offline inference, and enables CPU memory snapshots on
the GPU class (attaching CUDA after restore). Requests use length-sorted dynamic
token-budget batching (`RERANKER_MAX_BATCH_TOKENS=12288`,
`RERANKER_MAX_BATCH_SIZE=32`) and reuse the shared Qwen prompt KV prefix across
batches with automatic standard-pass fallback. GPU capacity falls back from L4
to A10G to L40S. Set `RERANKER_MIN_CONTAINERS=1` to keep both a GPU container
and the CPU gateway warm (defaults: zero warm containers, maximum two via
`RERANKER_MAX_CONTAINERS`, and `RERANKER_SCALEDOWN_WINDOW=300` s). Only the CPU
gateway receives the bearer secret.

Replace the example origin with the HTTPS URL printed by Modal. Load
`RERANKER_API_KEY` into the shell through your secret manager before testing.

```sh
origin=https://reranker.example.org
printf 'Authorization: Bearer %s\n' "$RERANKER_API_KEY" |
  curl --fail-with-body -sS -H @- "$origin/health"
printf 'Authorization: Bearer %s\n' "$RERANKER_API_KEY" |
  curl --fail-with-body -sS -H @- -H 'Content-Type: application/json' \
    --data '{"query":"Which planet is called the Red Planet?","texts":["Venus has a thick atmosphere.","Mars appears red."],"truncate":true,"raw_score":true}' \
    "$origin/rerank"
```

Both routes return HTTP 401 without a valid token. `/health` returns model and revision without starting a
GPU. Each `/rerank` result has zero-based `index`, `score` and unsaturated `raw_score`, sorted by descending
margin. Set `raw_score: true` (alias `raw_scores: true`) for margins in `score` and `return_text: true` to echo texts.
Limits are 1–128 texts, 8 KiB UTF-8 per query or text, 2 KiB per instruction and 8 MiB JSON. Overlong pairs return
HTTP 400 unless `truncate: true` (right-truncation default). Qwen formats instruction, query and document and
scores `yes - no` logits. Sequence classifiers prefix the instruction to the query and score the relevance logit.

Configure `newsroom.retrieve` with `rerank_endpoint` (`/rerank`), `rerank_protocol: tei`, `RERANKER_API_KEY`
and `rerank_score_space: logit`. Set `rerank_ranking` to `zscore` (default), `prob`, `linear`, `rrf` or `rerank_only`.

## Production recipe for one H100

Create the `quivr-inference` Modal secret with `INFERENCE_API_KEY`. From the repository root:

```sh
INFERENCE_MIN_CONTAINERS=1 INFERENCE_MAX_CONTAINERS=1 RERANKER_MODEL=Qwen/Qwen3-Reranker-4B \
  RERANKER_QUANT=bf16 RERANKER_ATTN=sdpa RERANKER_COMPILE=1 RERANKER_FUNNEL='' \
  MM_RERANKER_MODEL=Qwen/Qwen3-VL-Reranker-2B MM_PREFIX_CACHE=0 MM_IMAGE_MAX_EDGE=320 modal deploy deploy/modal/inference_h100.py
```

Set `INFERENCE_GPU` to `H100` (default), `L40S`, `A100-40GB`, or `L4`. The service runs at most one GPU container with one device.
`/health` reports the configured SKU as `gpu` without waking it. FA3 requires H100. Text FP8 requires H100, L40S, or L4.
Use 320 px for speed or the 512 px default for more captionless detail (range 256–1024 px).
The live four-way H100 A/B (OpenBoard #30853) measured **1.94×** and **1.90×** faster warm end-to-end p50
for EN K=20 and K=50, and **1.25×** for long FR K=50, with BF16 + SDPA + `RERANKER_COMPILE=1` versus eager.
The compiled BF16 + SDPA setup reached Spearman 0.99965, 99% mean top-10 overlap, and ~33 s cold start. The text reranker and co-located
`google/embeddinggemma-2` peaked at ~10.9 GiB allocated. Budget ~15–18 GiB with VL-2B also loaded. The code default is `RERANKER_COMPILE=0`.
Keep EmbeddingGemma 2 and VL-2B in BF16. Text reranker FP8 uses `PerTensor` W8A8. `PerRow` produces NaNs.

See the [CPU preparation benchmark](benchmark_reranker_prepare.py) and [isolated H100 score comparison](benchmark_reranker_scores.py).

For shared search and ingestion traffic, deploy the gateway with
`INFERENCE_PRIORITIZE_SEARCH=1` to send paired embeddings and marked ingestion
from the live lane to the existing bulk lane. Search reranking and unmarked live
query embeddings stay in the interactive lane. Bulk work keeps its existing
queue cap and starvation promotion. `INFERENCE_BULK_RPC_LIMIT` caps bulk calls each gateway
waits on (default 8, range 1–32). Excess calls receive HTTP 429 with `Retry-After`.
Scoring yields between forwards to let waiting search encodes run. On the default input plane,
client disconnects cancel queued work after any in-flight forward. Regional input planes use
`remote.aio()`, which gives the gateway no cancellation handle. A disconnect frees the gateway
slot, and any GPU work already submitted may continue until it finishes or times out.
Optional aspect verification returns first-pass margins when its budget expires.
Compare revisions locally with `python3 deploy/modal/measure_scheduler.py`
and `--repo /path/to/checkout`.

To serve paired vectors, also set `PAIRED_IMAGE_EMBEDDINGS=1` on the gateway
before enabling the plugin's `paired_image_vision_reuse` option.

Deploy the gateway first, then generate and deploy a `multimodal.embed`
manifest with `"mark_ingestion_workload": true` to also identify document text
and image requests on `/v1/embeddings`. Both options default off. Older gateways
ignore the marker. To restore the previous routing, redeploy the gateway with
`INFERENCE_PRIORITIZE_SEARCH=0`.

## Scheduled GPU warm window

Set `INFERENCE_WARM_WINDOW_UTC` at deploy time to enable a daily window in
`HH:MM-HH:MM` UTC. The end is exclusive. A window such as `20:00-05:00` spans
midnight. Set `INFERENCE_PREWARM_MINUTES` to a positive integer shorter than the
time between windows. The default is 10 minutes.

```sh
INFERENCE_WARM_WINDOW_UTC=09:00-17:00 INFERENCE_PREWARM_MINUTES=10 \
  modal deploy deploy/modal/inference_h100.py
```

With this configuration, a CPU-only job reconciles the GPU floor every minute.
It requests one container from 08:50 until 17:00 UTC and zero otherwise. Raising
the floor starts the normal model load on the same GPU pool that serves requests.
The deployment starts with a floor of zero until the first successful tick.
Modal scheduling can delay readiness. Off-hours requests can still wake the single GPU,
which scales down after 300 idle seconds. The schedule overrides `INFERENCE_MIN_CONTAINERS`.

An unset or empty window disables the job. To roll back, unset
`INFERENCE_WARM_WINDOW_UTC` and redeploy with `INFERENCE_MIN_CONTAINERS=1`.

An off-hours request to a scaled-to-zero pool waits for GPU provisioning and
the class's model initialization, including any enabled load-time warmup.
Before enabling on a serving deployment, run the [latency probes below](#regional-placement-and-latency-probes)
on an isolated deployment. Compare repeated cold first requests, warm
follow-ups and first requests after scheduled pre-warm. Confirm the container
state in Modal and record latency and timeouts before choosing a lead time.

The example removes 15 h 50 min per day from the configured floor. At
[$4.2912 per H100-hour](https://modal.com/pricing), that represents up to about
$2,038 in GPU charges over 30 days with no off-hours traffic. Actual savings
depend on billed GPU time, including billable startup, requests and idle
scale-down. The estimate excludes CPU, memory, the CPU jobs, regional
pricing and credits.

## Regional placement and latency probes

Set `INFERENCE_REGION` to a [Modal compute region](https://modal.com/docs/guide/region-selection)
such as `eu` to pin both the CPU gateway and GPU containers. Set `INFERENCE_ROUTING_REGION` to
route both the public web request and the gateway's GPU call through a Modal routing region such as
`eu-west`. Each setting is optional. When unset or blank, that setting uses Modal's default.
Compute pinning limits available capacity and can increase cost. Modal selects routing at first
deployment, so use a separate deployment name to try another routing region.
Install the project's Modal SDK with `python -m pip install modal==1.6.1` before using routing.
Modal SDK versions before 1.4.3 support compute placement only.

For an isolated trial, swap `INFERENCE_GPU` per run and keep the model settings fixed:

```sh
INFERENCE_REGION=eu INFERENCE_ROUTING_REGION=eu-west INFERENCE_MIN_CONTAINERS=0 \
  INFERENCE_GPU=L40S INFERENCE_WARM_WINDOW_UTC='' RERANKER_MODEL=Qwen/Qwen3-Reranker-4B \
  RERANKER_QUANT=bf16 RERANKER_ATTN=sdpa RERANKER_COMPILE=1 RERANKER_FUNNEL='' \
  MM_RERANKER_MODEL=Qwen/Qwen3-VL-Reranker-2B MM_PREFIX_CACHE=0 MM_IMAGE_MAX_EDGE=320 \
  modal deploy --name quivr-inference-region-research deploy/modal/inference_h100.py
```

Set `EU_ORIGIN` to the HTTPS origin reported by Modal and load `INFERENCE_API_KEY` from your secret
store before running either probe. This example probes only the EU gateway. Run this client-side probe from the client network with Python 3.9+ and curl 7.72+. This requirement applies only to the probe client; the Modal deployment itself requires Python 3.12. Expect HTTP 200 in each JSON Lines record.

```sh
python3 deploy/modal/probe_inference.py --vantage azure-westeurope \
  --eu-url "$EU_ORIGIN" --health-samples 20 > gateway.jsonl
```

`tcp_rtt_ms` is TCP connect time minus DNS time, an estimate of client-to-proxy RTT.
`starttransfer_ms` also includes DNS, TCP, TLS and request handling. `GET /health` leaves the GPU idle.

Use the same client and directory of 20 JPEG, PNG or WebP photos (up to 256 KiB each,
sorted by filename) for each GPU trial.

```sh
python3 deploy/modal/benchmark_inference.py "$EU_ORIGIN" --photo-dir /path/to/photos \
  --warm-samples 20 --cold-samples 5 > inference.json
```

The report includes HTTPS p50/p95 for query embed, text K=20/50 and photos K=12/20, plus the
actual CUDA device, queue snapshots and PyTorch allocator peaks since worker start. Cold samples
wait 330 seconds each, then check that the request started a new worker. Keep the trial free of
other traffic and scrapes. Five cold samples per workload take over two hours. Omit
`--cold-samples` for warm-only measurements.
