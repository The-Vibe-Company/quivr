# multimodal.embed

[Operator guide](https://docs.quivr.thevibecompany.co/plugins/multimodal-embed)

`multimodal.embed` packs text passages and embeds text and images with pinned
`google/embeddinggemma-2`. A Version with both caption or metadata Parts and
image Blob Parts uses the same 768-dimensional cosine space for all its
segments. The plugin declares Plugin API 0.23 by default.

Start from [the EmbeddingGemma 2 configuration](examples/embeddinggemma-2.json).
Set `base_url` to your model server's OpenAI-compatible `/v1` base and
configure the matching tokenizer before generating the manifest. The plugin
appends `/embeddings` and validates the size of every returned vector. It
passes the engine's `X-Quivr-Priority` header to the server so interactive
and bulk work stay in separate batches.

Set `"mark_ingestion_workload": true` in an OpenAI-format configuration and
regenerate the manifest to mark document requests with
`X-Quivr-Embedding-Workload: ingestion`. The marker defaults off and covers
document text, full-frame images and crops. Query embeddings omit it. Enable
search priority on the shared gateway before deploying this configuration.

Deploy the [inference endpoint](../../deploy/modal/README.md) before starting
the plugin. To move existing Corpora from the retired text-only owner, follow
[the Corpus rebuild procedure](../../deploy/railway/hosted-embeddings.md).

## Optional local CPU queries

An OpenAI-format deployment can run a pinned local text encoder beside the API
and set `QUIVR_HOSTED_QUERY_URL=http://127.0.0.1:9995/v1` in the **plugin process**.
Leave the variable unset on workers. Query requests then use that loopback
endpoint without the remote bearer key; documents still use `base_url` and its
existing authentication. Local queries use four request slots, a one-second
total deadline and no retries, independently of the document provider settings.
A local outage returns a bounded query error.

The local `/health` response must advertise `status: "ok"`, the configured
`model`, `model_revision` and `dimensions`, and a full 40-character hexadecimal
`source_revision` starting with `model_revision` (at least 16 characters).
Opt-in requires a lowercase hexadecimal `model_revision` of 16–32 characters;
the remote-only default `"1"` cannot attest the pinned snapshot. Configure an
immutable revision before comparing and enabling a local encoder. Changing a
previously unversioned pin changes its vector space and requires a rebuild.
The plugin refuses mismatches, redirects, non-loopback addresses and Cohere
format. The encoder receives the configured prefix once and must not add its
own prompt. Its OpenAI text interface can accept document-prefixed input too;
this option routes only queries.

This process setting leaves the manifest, installed configuration and vector
space identity unchanged. Before enabling it, compare at least 200 distinct
queries with the remote model: cosine similarity must be at least 0.999 and
ordered evaluation top-10 results must match. Measure query latency under your
CPU allocation and concurrent traffic. The
[Railway instructions](../../deploy/railway/README.md#optional-cpu-query-encoding)
cover the offline image, resource settings, parity CLI and rollback.

## Images

The OpenAI-compatible configuration for `multimodal.embed` indexes image
Blob Parts and supports image queries by default. For a custom `plugin_id`,
set `"enable_images": true` to get the same capabilities. The private CPU-only deployment sets
`"enable_images": false` because its document endpoint accepts only text.
That setting declares a separate text-only space.

| Setting | Default | Meaning |
| --- | --- | --- |
| `enable_images` | `true` | Declare Plugin API 0.23.0 and `indexes`/`query_modalities` `["text", "image"]` |
| `image_max_edge` | `512` | Long edge, in pixels, the model resizes an image to, 64–1024; only with `enable_images`; another value is another space |
| `query_template_visual` | absent | Prompt for a text query aimed only at image segments; only with `enable_images`; set, it is another space and the manifest declares Plugin API 0.24.0 |

- Caption and metadata Parts are indexed as body text (`modality: "text"`).
  Each JPEG, PNG or WebP Blob Part of at most 4 MiB gets one full-frame
  segment (`modality: "image"`, region `0, 0, 1, 1`).
- A segments-only call (`spaces: []`) returns those segments without reading
  any Blob or calling the provider. The engine stores them at once, so the
  caption and metadata are searchable by keyword while vectors are pending.
- The image-enabled manifest declares `max_segments: 512` by default, with
  up to 256 text passages and one segment per Blob Part (at most 256 parts).
  It declares `max_segments: 1024` when `emit_joint_image_vector` is enabled
  or `image_crop_mode` is `quads_70`. Joint mode adds one full-frame joint
  segment per eligible image when editorial text is present. Quad mode adds
  four crop segments per eligible image. A Version past its configured
  segment limit is refused with `segmentation_limit` in both calls.
- An embedding call reads each image from its reference: the engine sends the
  1024px preview, or the thumbnail when there is no preview, or else the original. It sends
  `{"type": "image_base64", "media_type", "data", "max_edge"}` inputs, at most
  32 images and 11 MiB of images per request, to `base_url`; even with the
  longest joint text, the body stays under the service's 16 MiB limit. Full
  batches and idle image requests dispatch immediately. When compatible
  bulk Versions are preparing or queued, the batcher may collect their images
  for up to 1 ms. Setting `batch_wait_ms` to zero disables cross-Version image
  batching. Pure-image and joint image+text inputs use separate requests.
  With `paired_image_vision_reuse` enabled, an uncached full-frame image and
  its uncached joint vector share one image input on
  `/embeddings-paired`. This requires `emit_joint_image_vector`. Turning on
  `emit_joint_image_vector` adds a segment and changes the vector space. For
  that setting, choose a new `plugin_version`, regenerate and certify the
  manifest, then rebuild existing Corpora. The paired flag alone is an
  execution setting and requires no rebuild. Deploy the server with
  `PAIRED_IMAGE_EMBEDDINGS=1` first and verify that authenticated health reports `paired_embeddings: true` before enabling the
  plugin flag. Both flags default off. For rollback, turn off the plugin flag
  before disabling the server route.
- Image queries go to `base_url` too, never to a local CPU query encoder,
  which is text-only.
- Text passages and images share one space, so a text query cannot tell by
  itself whether it ranks passages or images. When a retrieval plugin's
  candidate request filters on modality `image`, the engine names that target
  in `embed_query` (`target_modalities`, Plugin API 0.24.0). With
  `query_template_visual` set, a text query whose targets are only `image`
  renders with it instead of `query_template`; other text queries, including
  those with no targets, keep `query_template`. It must contain `{query}` and
  may omit `{prefix}`, so `"{query}"` sends the raw query text. Engines that
  speak only Plugin API 0.23.0 or older refuse a manifest generated with it;
  omit it to stay on 0.23.0.

## Generate and pin a package

Run from the repository root. Build a persistent executable before generating
its manifest; the manifest's `run.command` points to that executable. Choose
an example and edit its JSON offline. Do not put a key in it.

```sh
mkdir -p .scratch/multimodal-embed/package
(cd plugins/multimodal-embed && go build -o ../../.scratch/multimodal-embed/multimodal-embed .)
cp plugins/multimodal-embed/examples/embeddinggemma-2.json .scratch/multimodal-embed/configuration.json
.scratch/multimodal-embed/multimodal-embed configure .scratch/multimodal-embed/configuration.json \
  > .scratch/multimodal-embed/package/quivr-plugin.yaml
```

For authenticated providers, inject `EMBED_API_KEY` from your secret
manager into the **plugin process** environment. It is a declared plugin
secret, required for `bearer` and `api-key`; `none` sends no credential.
The endpoint is configuration: set `base_url` before generating the manifest.
The plugin refuses redirects and never logs keys, provider bodies or input text.

Run the executable with `QUIVR_PLUGIN_MANIFEST` pointing to the generated
manifest, and `QUIVR_PLUGIN_HOST` / `QUIVR_PLUGIN_PORT` for its HTTP address.
Illustrative engine pin, in each API, worker and migrate configuration:

```json
{"ingestion":{"default":"multimodal.embed"},
 "plugins":[{"manifest":"/opt/multimodal-embed/quivr-plugin.yaml",
             "endpoint":"http://multimodal-embed:8081",
             "configuration":{"format":"openai","base_url":"https://embeddings.example.org/v1",
                              "auth":"bearer","model":"google/embeddinggemma-2",
                              "dimensions":768,"model_revision":"914f7f89142e33e7",
                              "query_template":"task: search result | query: {query}",
                              "document_template":"title: {title} | text: {text}"}}]}
```

The JSON shows the structure of a pin. Copy the complete configuration you
used to generate its manifest, including the endpoint and tokenizer. The generated schema binds settings to the manifest, so an invocation
cannot select a different model behind the same space. For an evaluation
installation beside your existing ingestion plugin, keep this owner's single
space role `served` and list `multimodal.embed` under `ingestion.evaluation` for the
source media types you want to measure. Leave your existing served routing in
place. Evaluation is the additional owner's role; each owner still declares a
primary served space. To run several configurations together, give each a distinct
`plugin_id`, such as `multimodal.embed.pro` and `multimodal.embed.fast`, before generating
its manifest. Pin every package and list those IDs in `ingestion.evaluation`.
The generated space belongs to that ID. See
[ingestion routing](https://docs.quivr.thevibecompany.co/reference/configuration#ingestion-routing)
and [backfill](https://docs.quivr.thevibecompany.co/operate/vector-model#fill-a-vector-space).

Each changed configuration is a new immutable registration. For changes to
vector or segmentation meaning, choose a new `plugin_version` (default `1.2.0`),
regenerate and certify the package, then install it. The space id includes the model, dimensions and a hash of the wire
format, metric, model revision, input templates and full-text context mode.
Changing any of those creates a new space. Set `model_revision` when a deployment name starts serving
new weights; the plugin cannot detect a provider changing weights behind a
stable name. Changing batching or timeouts preserves the vector space.
Running deployments need fresh ingestion or a rebuild when space ids change.
Existing Corpora must carry the new space before you serve it.


## Tune throughput without rebuilding

Keep `plugin_id` and `plugin_version` unchanged when changing only
`max_concurrent_requests`, `batch_size`, `max_batch_tokens`, `request_timeout_ms`,
`call_budget_ms`, `batch_wait_ms`, `max_retries`, `encoding_format`,
`tokenizer_processes`, `paired_image_vision_reuse` or `mark_ingestion_workload`. Regenerate the manifest from
the new configuration, certify it and install the new registration. These keys
are declared in `configuration.execution_keys`; Quivr keeps the active plan's
exact ingestion recipe and derivation provenance. Existing documents keep serving,
and new documents do not require a rebuild for these changes. Defaults are unchanged.

Adding a new execution-only key, such as `tokenizer_processes`, to an existing
execution declaration list also preserves the active recipe when the remaining manifest and semantic settings are
unchanged. Quivr can serve pinned imports, rebuilds and queries through the
active equivalent registration, including an update at the same address.
Requests use its exact manifest and installed execution settings, while the
original work plan, recipe, provenance and invocation keys remain unchanged.
Temporary discovery or transport failures retry with backoff rather than
quarantining documents. An explicit rollback stop still stops that work.

Changes to model, templates, packing, tokenizer or tokens per chunk still create
a new recipe and need the usual rebuild or evaluation cutover. A plugin version
change also creates a new recipe, even when only execution settings differ.
For those changes, keep the previous process reachable at its registered address
until its pinned work drains; Quivr cannot substitute a different output identity.

## Limits and defaults

| Setting | Default | Meaning |
| --- | --- | --- |
| `plugin_id` | `multimodal.embed` | Independent owner ID, lowercase plugin identifier, at most 40 characters |
| `metric` | `cosine` | `cosine`, `dot`, or `l2` |
| `model_revision` | `"1"` | Space version, 1–32 letters, numbers, dots, underscores or hyphens |
| `query_prefix`, `document_prefix` | empty | Text prepended before embedding |
| `send_dimensions` | `true` | Send dimensions to the provider; always validate returned size |
| `encoding_format` | `float` | OpenAI format only. `base64` asks for little-endian float32 vectors as base64 (about 75% fewer response bytes, identical values); keep `float` for servers that ignore it. Both answers decode and are length-checked; it never changes the vector space |
| `max_tokens_per_segment` | `512` | Full input window including title/template and special tokens, 8–32768 |
| `body_tokens` | `512` | Body budget excluding the title prefix |
| `max_chunks` | `4` | Maximum passages returned per bounded work page, 1–256; all remaining text continues in later pages |
| `rebalance_tail` | `true` | Move whole paragraphs between the last two passages to balance a short tail |
| `tail_min_fraction` | `0.25` | Rebalance a tail below this fraction of the body budget, 0–0.5 |
| `title_source` | `title` | `title`, `none`, or `inline`; headline comes from the sole title Part |
| `title_context_parts` | empty | Optional explicit Part keys appended to title context in listed order |
| `document_template` | `{prefix}{text}` | Literal prompt with required `{text}`, optional `{title}` and `{prefix}` |
| `query_template` | `{prefix}{query}` | Literal prompt with required `{query}` and optional `{prefix}` |
| `tokenizer` | absent | Local `python`, `model` path and `sha256` for pinned tokenizers 0.23.2 |
| `tokenizer_processes` | `0` (auto) | Persistent local tokenizer helpers per plugin process, 0–32; auto uses `min(GOMAXPROCS, 4)` |
| `batch_size` | `16` | Most document inputs per provider request, across Versions, 1–128 (1–96 for `cohere`) |
| `batch_wait_ms` | `25` | Text collection window, 0–100 ms and less than `call_budget_ms`; 0 disables cross-Version batching of text and images. While an Organization has a call in flight and more than two full batches of inputs outstanding, a batch keeps collecting until full, a call completes, or `min(call_budget_ms/4, max(4 × window, 150 ms))` |
| `max_batch_tokens` | `8192` | Maximum summed input estimate per request; at least the segment limit |
| `request_timeout_ms` | `4000` | Per-request timeout, 100–30000 ms |
| `call_budget_ms` | `30000` | Document invocation budget, 100–90000 ms |
| `max_concurrent_requests` | `4` | Provider requests in flight per plugin process, shared by document and query calls, 1–64 |
| `max_retries` | `2` | Retries after the first attempt on 429 or 5xx, 0–5 |
| `usd_per_million_tokens` | absent | Optional operator-supplied price for backfill estimates |

With a local `tokenizer`, independent tokenization requests run concurrently up
to `tokenizer_processes`. Each helper starts and loads its tokenizer on first
use, then stays loaded. A crashed, canceled or timed-out helper is reaped and
replaced on its next request; other helpers continue. Calls waiting for a helper
respect cancellation, and each call has a hard 10-second deadline including
queueing and startup. The byte-count fallback starts no helpers.

Each loaded helper holds its own Python runtime and tokenizer vocabulary;
memory grows roughly with the number of loaded helpers. Budget for the runtime,
the parsed vocabulary, the tokenizer JSON during loading and bounded request
buffers per helper. Measure resident memory with your tokenizer under load;
model vocabularies vary, so there is no fixed per-helper memory limit. A local
Linux x86_64 sample with Python 3.12, tokenizers 0.23.2 and EmbeddingGemma 2 used
about 440 MiB resident memory per loaded helper after cutting short articles
(about 1.7 GiB for four); allow extra memory for startup and larger requests. Set
`tokenizer_processes: 1` on memory-limited installations, or increase it when
concurrent document cutting queues and CPU and memory have room. The auto value
is resolved on the running plugin, so generating a manifest on another machine
does not fix the pool to that machine's CPU count.

Concurrent document calls in the same Organization and plugin process share a provider batch.
Each batch respects `batch_size` and `max_batch_tokens`. A batch can keep
collecting while waiting for provider admission; the configured window is
additional collection time, not a bound on provider queueing. Query encoding
bypasses collection and retains its separate retrieval mode. The queue admits
at most `min(256, max_concurrent_requests × batch_size)` document subrequests;
additional callers wait within their invocation deadline. Cancellation drops
inputs that have not reached the provider and does not cancel siblings. A
provider input refusal splits a shared batch to isolate the refused Version;
healthy Versions continue independently. HTTP 413 is a size refusal; HTTP 400
or 422 needs a structured `error.param` targeting `input` or `texts`, or a
recognized input-validation `error.code`. Unknown validation errors and shared
authentication or endpoint failures are not split by Version. Retryable
failures keep the configured retry policy.

Usage logs report `input_count` per provider request. A shared request lists
`invocation_ids`; a single invocation retains `invocation_id`. `input_tokens`
counts the whole provider request once, including retry attempts, rather than
attributing its full usage to every Version. No source text or credentials enter
these logs. Batching preserves vector-space identity and resume-cache keys.

Document authentication, endpoint and model configuration failures retry; they
affect the provider connection and do not quarantine individual items.

A 429 or 503 response shares its `Retry-After` delay across subsequent calls in the
plugin process, including calls from other documents and query encoding.
Already outstanding requests may finish. Without `Retry-After`, the bounded
retry backoff supplies the shared delay. This cap and the engine's evaluation
and backfill concurrency limits apply per process; tune all of them to your
provider's allowance.

For items with several text Parts using the `body`, `title` and `context` roles,
at most 64 Parts and at most 256 KiB of text, the engine first asks for whole-item
segmentation and embedding. Paragraph packing combines consecutive body Parts
within `body_tokens`; when body text is present, the headline supplies the
configured title context. Without body text, a title can become a passage.
Oversized items, custom text roles and whole-item size refusals use durable
paged ingestion without truncation.
Single-text-Part items retain paged segmentation. Pages preserve every text Part,
including titles and context, using windows of at most 4096 Unicode code points.
Larger paragraphs split at model or window boundaries. Paged Parts have separate
passages with no overlap. A final passage below `tail_min_fraction` is rebalanced
with its predecessor by moving whole paragraphs, minimizing token imbalance;
ties move the fewest paragraphs. Each source range remains an exact Unicode
code-point slice of an immutable Part. Search responses expose `passage_text`
and `source_excerpts`; the original `excerpt` remains the first source slice.

Templates are explicit strings and never depend on the model name. `{prefix}`
expands the corresponding `document_prefix` or `query_prefix`. A nonempty prefix
requires `{prefix}` in its template; ignored prefixes, unknown placeholders and
missing `{text}` or `{query}` are rejected. Source text is substituted once,
so braces in a document or query remain literal. `{title}` expands the configured
title, or `none` when absent. With `title_source: "inline"`, title context is
prepended to `{text}`. A template without `{title}` still embeds title-only text
and its selected context, with the headline included once.
Paged inputs embed titles and context independently, with `{title}` set to `none`;
a large headline cannot crowd body text out of every input. Paged provenance
records `context_mode: separate_passages`.

### Prepare a matching tokenizer

From the repository root, prepare any model's Hugging Face `tokenizer.json`
using its repository, full immutable commit revision and expected SHA-256.
Obtain the checksum from a trusted model release or verify the file separately
before pinning it. Preparation installs hash-pinned tokenizers 0.23.2 and
downloads only the requested tokenizer, never weights or model code. It reuses
checksum-valid files under `.scratch/tokenizer/`; no download occurs at startup.

Prepare the pinned EmbeddingGemma 2 tokenizer:

```sh
mkdir -p .scratch/multimodal-embed
python3 scripts/prepare_tokenizer.py --hosted \
  --repository google/embeddinggemma-2 \
  --revision 914f7f89142e33e77833254d9c9b90c3cef7303b \
  --sha256 4d777ef5bdc1aa36227abdfb77c3e49e7b9c892d16e1b6bda41c393504828be4 \
  > .scratch/multimodal-embed/tokenizer-settings.json
```

Add the output object as `tokenizer` in your configuration before generating
the manifest. Its paths must be readable by the plugin process.

### Run the tokenizer in the published image

The `quivr-plugin-multimodal.embed` image includes Python and tokenizers 0.23.2.
Mount your prepared model file read-only, use `/opt/tokenizer/bin/python`,
and set `tokenizer.model` to its path inside the container. The image contains
no model tokenizer and does not install packages or download files at runtime.

For example, after adding the prepared `tokenizer` object to
`.scratch/multimodal-embed/configuration.json`, set a `base_url` reachable from the
container, then generate the exact container configuration and manifest:

```sh
HOSTED_IMAGE='ghcr.io/the-vibe-company/quivr-plugin-multimodal.embed:<release-tag>'
HOSTED_TOKENIZER_FILE=$(jq -r .model .scratch/multimodal-embed/tokenizer-settings.json)
jq '.tokenizer.python = "/opt/tokenizer/bin/python" |
    .tokenizer.model = "/tokenizer/tokenizer.json"' \
  .scratch/multimodal-embed/configuration.json > .scratch/multimodal-embed/image-configuration.json
docker run --rm --network none --read-only \
  --mount "type=bind,src=$PWD/.scratch/multimodal-embed,dst=/config,readonly" \
  "$HOSTED_IMAGE" configure /config/image-configuration.json \
  > .scratch/multimodal-embed/quivr-plugin.yaml
docker run --rm --read-only --tmpfs /tmp:rw,nosuid,nodev,size=64m \
  --mount "type=bind,src=$HOSTED_TOKENIZER_FILE,dst=/tokenizer/tokenizer.json,readonly" \
  --mount "type=bind,src=$PWD/.scratch/multimodal-embed,dst=/config,readonly" \
  -e QUIVR_PLUGIN_MANIFEST=/config/quivr-plugin.yaml \
  -e QUIVR_MULTIMODAL_EMBED_CONFIG=/config/image-configuration.json \
  -e QUIVR_PLUGIN_SIGNING_KEYS \
  -p 8081:8080 "$HOSTED_IMAGE"
```

Replace `<release-tag>` with a pinned release containing this runtime. For
authenticated providers also pass `-e EMBED_API_KEY` from the secret manager's
environment. Supply `QUIVR_PLUGIN_SIGNING_KEYS` from that environment for all
providers: the plugin's signing ring must match its entry in the engine's
`QUIVR_ENGINE_PLUGIN_KEYS`. Discovery and ingestion refuse unsigned requests;
health alone does not establish a working engine connection. Keep key values
out of configuration files. Use `image-configuration.json` in the engine pin too: its settings
must match the generated manifest. The image runs as UID/GID 10001, so mounted
files must be readable by that user.

Keep each role's execution settings in `configuration.json` next to its
manifest, or use `QUIVR_MULTIMODAL_EMBED_CONFIG` to point to the file. The
plugin reads execution settings such as batch size, request concurrency and
wire encoding at startup. These settings can differ across roles with the
same manifest and Pipeline Plan. The semantic configuration still comes from
the manifest. Regenerate the manifest when semantic settings change, and
restart the plugin after local execution changes. A generated manifest without
a local file uses execution defaults. Older const-based manifests continue
to supply their own execution values.

For EmbeddingGemma 2, choose `examples/embeddinggemma-2.json`. It specifies
`title: {title} | text: {text}` and `task: search result | query: {query}`,
768 dimensions, a pinned revision, a 512-token body budget and a 2048-token full
window. Replace its example endpoint with your OpenAI-compatible server and
inject `EMBED_API_KEY` for its bearer authentication. Add the tokenizer settings from the preparation step above.

Every model needs its matching local tokenizer for exact token budgets. Without
one, a UTF-8 byte counts as one conservative token, plus eight reserved special
tokens; this underfills subword models. The full expanded prompt is counted,
including prefixes and title context. Queries over the full window are refused.

Every packing, title, tokenizer and tail option belongs to the immutable
segmentation recipe. Install a new registration and rebuild existing Corpora
when these settings change; a backfill requires matching cuts and cannot
convert old per-Part segments into packed passages. Served segments remain
unchanged until rebuild activation. Batching alone preserves cuts and space
semantics. Core ingestion keeps its existing per-Part behavior.

There is no per-Version passage or text-size cap in paged ingestion. A provider
input-size refusal bisects the source into additional independently embedded
passages; no text is discarded and vectors are never averaged. Unembedded
source is negotiated on the next page; committed cuts and vectors are reused. Each accepted split
cut records `provider_split: true`; structured `hosted_embedding_split` events
record split counts without source text. A provider that rejects even one source
code point, or another terminal per-item failure, quarantines that Version while
other ingestion and rebuild work continues. Rebuild operations count held versions
in `versions_quarantined` and retain up to 20 error samples; activation ignores
quarantined versions. Fix the cause and use the existing quarantine reprocess API.
Transport failures, page deadlines, malformed vectors, 429 and 5xx retry. `Retry-After` seconds and HTTP dates take precedence over exponential
delay. If its delay exceeds the invocation deadline, the call returns control
to the engine without starting another request.

Complete ingestion pages, including their provider-negotiated source cuts and
vectors, are committed to PostgreSQL before the next page is requested. An
activity or process restart reuses those pages. The complete immutable
segmentation is published only after the final page; a new Version waits for its
vectors before keyword readiness. Its keyword representation retains the full text.

Completed document batches stay in a per-organization, per-process LRU cache
(up to 4096 vectors or 32 MiB of vector data). Retryable failures that carry a
provider congestion signal return `provider_throttled`, `provider_timeout`, or
`provider_outage`. Other retryable whole-item failures return
`embedding_incomplete`. A retry on the same process reuses its completed
batches. A process restart, another replica or eviction re-embeds missing inputs.

## Usage and certification

Every provider attempt emits one JSON log record with
`event: "hosted_embedding_usage"`, `invocation_id` (or `invocation_ids` for a
shared request), `space`, `mode`, `attempt`, HTTP `status` (0 for a transport
failure), `input_count`, `input_tokens` and `estimated`.
Successful OpenAI calls use `usage.prompt_tokens`; Cohere uses
`meta.billed_units.input_tokens`. Without provider usage, or on a failed
attempt, the count is the conservative input estimate. Sum these records by
space and mode to account for document and query calls, including retries.
Failed-attempt estimates make this an upper bound on billed input when a
provider rejected the request before processing. Cached document vectors
produce no provider call or token charge. API 0.18 has no ingestion response
usage field; this accounting interface is the plugin's structured log.

`make check` verifies that the committed EmbeddingGemma 2 manifest matches its generator,
then certifies generated packages in both formats against the shared
fake. Reports are written to `.scratch/plugin-sdk/multimodal-embed/multimodal-embed-*-contract-report.json`.
`make verify part=plugins` verifies semantic search before and after rebuilding
a Corpus from the legacy space into the multimodal space. These checks use
local fake inference.
