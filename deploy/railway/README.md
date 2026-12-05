# Railway evaluation demo

## Local demo first

`make demo` runs the same web UI against a real local stack at http://127.0.0.1:5183.
It keeps its own data across restarts; `make demo-reset` deletes only that demo's data
and `make verify-demo` runs the browser checks. See
[`quivr-search/README.md`](../../quivr-search/README.md) for prerequisites, frontend
development and the optional shared password.

## Hosted deployment

This deployment runs the [`quivr-search`](../../quivr-search/) UI and V2 core in a dedicated Railway project.
Only `web` is exposed publicly; bulk workers can [scale on backlog](autoscaler/README.md).

| Service | Runtime / responsibility | Persistence |
| --- | --- | --- |
| web | Node facade, static React bundle, shared-password session | Stateless |
| api | Go HTTP API; applies migrations before serving | PostgreSQL/S3 |
| worker | Live Go/Temporal processing, fixed at one replica | PostgreSQL/S3/Temporal |
| worker-bulk | Bulk Go/Temporal processing, one to eight replicas with autoscaling | PostgreSQL/S3/Temporal |
| postgres | Pinned PostgreSQL 17 | `/data/pgdata` on `/data` volume |
| seaweed | Pinned SeaweedFS mini, authenticated S3 | `/data` volume |
| temporal | Pinned Temporal auto-setup server | PostgreSQL (`temporal`, `temporal_visibility`) |
| weaviate | Pinned standalone search projection | `/var/lib/weaviate` volume |
| tei | Pinned CPU E5 inference | Model baked into image; derived artifacts in S3 |

This evaluation deployment uses single-replica dependencies without high availability.
Applying or redeploying volume-backed PostgreSQL or Weaviate can interrupt requests; schedule maintenance and verify readiness before continuing. No public dependency domains are needed.

## Apply shared infrastructure settings

The [shared infrastructure guide](../infrastructure.md) owns the declaration, profiles,
PostgreSQL memory/WAL formulas and override rules. The infrastructure adapter requires an
environment ID, applies the shared variables and limits, and preserves existing replica
counts. A fresh project can use `provision.py` first; otherwise preview and apply the profile:

```sh
python3 deploy/railway/infrastructure.py preview \
  --project-id ID --environment-id ENV_ID --profile large
python3 deploy/railway/infrastructure.py apply \
  --project-id ID --environment-id ENV_ID --profile large
railway up --project ID --environment ID \
  --service POSTGRES_SERVICE_ID --detach
```

The environment-scoped apply/provision step switches PostgreSQL from an image source to `deploy/railway/postgres.Dockerfile` and clears `source.image`; it only stages that change.
For an existing installation, run `railway up` from the repository root; a newly provisioned installation can use the repository deploy helper. This explicit selection changes no replica count. For large, redeploy Weaviate and each changed API, worker, worker-bulk or autoscaler from source with the explicit commands in the [shared guide](../infrastructure.md); replica counts remain unchanged.
On restart, startup command-line settings take precedence over existing `ALTER SYSTEM` values in `postgresql.auto.conf`.

After deploying PostgreSQL and any other changed services, initialize the statistics
extension and check active startup/SQL settings:

```sh
python3 deploy/railway/infrastructure.py initialize-monitoring \
  --project-id ID --environment-id ENV_ID --profile large
python3 deploy/railway/infrastructure.py check \
  --project-id ID --environment-id ENV_ID --profile large
```

For `small`, the infrastructure adapter defaults to PostgreSQL, Temporal and Weaviate. For `large`,
it also selects API, worker and worker-bulk to apply their 32,000,000,000-byte/32-vCPU
limits. Without `--service`, an existing uniquely named `autoscaler` is included; it is
never created or replica-reset. Repeated `--service ROLE=NAME_OR_ID` replaces the defaults
and selects exactly the listed services. Existing replica counts are preserved, and new
services start at one. Large PostgreSQL and Weaviate budgets each plan 500,000,000,000
bytes; check reports filesystem capacity but does not resize volumes or verify shared
filesystem quotas.
The check probes each running replica; a failed or unavailable probe is unknown. The
distroless autoscaler has no shell, so use its startup log for effective policy. Fresh
databases already run `init.sql`; monitoring handles an existing database without a core
migration.

## Upgrade the search database

The template pins Weaviate 1.40.8 by digest. Follow the
[upstream upgrade route](https://docs.weaviate.io/deploy/migration) to keep the
existing search data. Back up the volume, pause writes, upgrade one minor at
a time, then resume writes.
Keep the same `/var/lib/weaviate` volume and `CLUSTER_HOSTNAME` at every step.
Before each clean shutdown, check `/v1/.well-known/ready` and
`/v1/cluster/statistics`: there must be one node and top-level `synchronized: true`.
Stop if a deployment is killed or runs out of memory instead of shutting down cleanly.

Use the pinned intermediate images in [the upgrade check](../../scripts/weaviate_upgrade.py).
A 1.37 deployment must run 1.38.20 and then 1.39.14 before deploying the
1.40.8 image from `deploy/infrastructure.json`. A 1.39 deployment can go directly
to 1.40.8. Check `/v1/meta` at each step. After the final step, exercise lexical,
semantic and hybrid search before resuming writes. Recover from the pre-upgrade
backup if needed. A newer volume may be incompatible with an older server.

Restart the Quivr API and workers after the final Weaviate server is healthy
to clear cached vector settings. Quivr reconciles the legacy HNSW index at
bootstrap and named HNSW indexes on first use. It updates ACORN to PathSeer
in place after confirming support and keeps ACORN on older servers or when
support is uncertain. Existing vector compression stays in place, and RQ-8
is the default for new indexes.
Filtered Catalog browsing falls back to PostgreSQL for older collections
created without `indexNullState`. To use the Weaviate browse index for that
data, populate a new collection with null indexing enabled and route the
projection to it. The image upgrade preserves the old collection's schema.

Set Weaviate overrides in the [shared declaration profile](../infrastructure.md),
then apply and redeploy; avoid a separate set of hand-edited service variables:

| Variable | Purpose |
| --- | --- |
| `RAFT_BOOTSTRAP_TIMEOUT` | Seconds allowed to bootstrap/rejoin while loading the database. The `small` profile defaults to **600 s** and the `large` profile to **3600 s**. Increase the timeout if index loading needs longer and allow the deployment's startup deadline to cover it. |
| `GOMEMLIMIT` | Go runtime soft memory limit, for example `3GiB` on a 4 GiB service. Budget the Go runtime separately from index file cache: the large profile uses `16GiB` within 64 GB. This does not bound total RSS. |

The [pinned configuration source](https://github.com/weaviate/weaviate/blob/v1.40.8/usecases/config/environment.go)
still honors deprecated `HNSW_STARTUP_WAIT_FOR_VECTOR_CACHE`; leave it unset so
shard loading determines prefill behavior. Startup prefill does not keep BM25 and object pages resident after idle periods. The [shared memory profile](../infrastructure.md#profiles) reserves file-cache room; verify RAM and random-read IOPS for your data. `ASYNC_INDEXING_BATCH_SIZE` was removed.
Quivr disables auto-schema and declares named vectors explicitly, so the
1.40 removal of the server-wide default vectorizer has no effect on Quivr
collections. See [memory sizing](https://docs.weaviate.io/weaviate/concepts/resources).

Webhook delivery and the RSS connector refuse private and internal addresses
(checked after DNS resolution, so Railway's private network is unreachable
through them). The generated configuration never sets
`delivery.allow_private_destinations` or the rss pin's `allow_private_addresses`;
operators may enable them for trusted internal receivers or feeds, accepting
the SSRF exposure. The local harness enables them for loopback fixtures.

The generated configuration also sets `observability.record_query_text`, off by default in
the engine, so the admin view can list the most frequent searches: query text is stored,
lowercased and cut to 200 characters, for 7 days. Remove it where queries must not be kept.

The RSS connector is the first-party plugin [`plugins/rss`](../../plugins/rss/README.md),
built into the core image as `/usr/local/bin/quivr-rss`. `core-entrypoint.py` always
pins it and the worker always runs it on `127.0.0.1:9920`, whatever `QUIVR_DEMO_PLUGINS`
says, so feed instances keep polling. It logs `quivr-rss: serving connector.rss@…` at start.

The core image includes the [`NewsML-G2 normalizer`](../../plugins/newsml-g2/README.md), pinned by api and worker
with required routes for `application/vnd.iptc.g2.newsitem+xml` and `application/vnd.iptc.g2.newsmessage+xml`.
The worker runs it on `127.0.0.1:9905`, regardless of `QUIVR_DEMO_PLUGINS`: the always-pinned archive connector needs it. It speaks Plugin API 0.25, so its calls are signed with a ring derived from `QUIVR_CURSOR_KEY` (as for `image-metadata`) unless `QUIVR_ENGINE_PLUGIN_KEYS` names `newsml-g2`.

## Credential key (optional)

The demo runs without `QUIVR_CREDENTIAL_KEY`. Ingestion, search and connectors that
need no credential, such as public RSS feeds, work normally. api and worker each log
`credential deposits disabled` once at startup. Credentialed connectors (Microsoft 365
mail, X lists, authenticated RSS) are then refused: creating one with a `credential`,
or rotating a credential, returns `503 credentials_unavailable`.

To enable them later, set `QUIVR_CREDENTIAL_KEY` (32+ random bytes) to the SAME value
on both api and worker, then restart api and worker. No migration is needed. The one
side effect is that adding, changing or removing the key changes connector request fingerprints. Retrying an earlier Connector creation returns `409 idempotency_conflict`.
Keep the key stable. Changing or removing it makes stored credentials unreadable
(`access_error` / `credential_unreadable`) until they are deposited again. `provision.py` generates this value by default.

## Secret bindings

The core entrypoint keeps credentials in the process environment and writes the nonsecret settings to `QUIVR_CONFIG`. Existing Railway secret variables still work. To use a mounted secret, append `_FILE` to its variable name and set that variable to the readable file path. This applies to `DATABASE_URL`, the S3 and Weaviate keys, the cursor and credential keys, the API keys, the engine signing rings, and the provider keys used by sidecars. The API, workers and migration use the same binding names. Set `QUIVR_API_KEYS` or `QUIVR_API_KEYS_FILE` for an explicit scope map in place of the individual Railway API, operator, and queue key variables. See the [configuration reference](../../docs-site/reference/configuration.mdx#secret-bindings).

`QUIVR_OPERATOR_KEY` on api adds a second key with `projections:rebuild`, `plugins:admin`, `operations:write` and
`observability:read` and `queues:read`; the web app never gets administration or queue grants. Use it from inside the deployment
(`railway ssh --service api`, port 8080) to rebuild a Corpus projection, to follow documents through
their steps (`GET /v0/admin/documents`), or to register and activate plugins ([Switch plugins without restarting](https://docs.quivr.thevibecompany.co/operate/manage-plugins)); a redeploy that changes the plugin pins applies them, even over an earlier activation of the same role. `QUIVR_DEMO_CORE_INGEST=0` on api, worker and worker-bulk drops the E5 `core.ingest` plugin: set it only after every Corpus has been rebuilt onto the hosted space and `core.ingest` pinned work has drained to zero, since generations still serving E5 need it for semantic queries. `QUIVR_REBUILD_CONCURRENCY` on worker sets how many Versions a rebuild step covers in parallel (1–256, default 16); raise it when a large Corpus rebuild is slow while PostgreSQL and Weaviate stay idle.
`QUIVR_CONNECTOR_MIN_INTERVAL` sets the connector polling floor (positive Go duration, default `30s`); set the same value, for example `10s`, on api and every worker (including worker-bulk). Invalid values fail startup.
`QUIVR_QUEUE_KEY` adds a distinct, read-only queue key for the [autoscaler](autoscaler/README.md). `QUIVR_DEMO_ADMIN=1` on api gives the web app's key `observability:read`, which turns on the web app's read-only **Admin** tab (live flow of documents, timelines, throughput).

## Core plugins and the rebuild after THE-777

api and worker run the core.ingest plugin (`127.0.0.1:9950`, `CONNECTORS` in `core-entrypoint.py`),
which segments and embeds with TEI; the api alone runs core.retrieve (`127.0.0.1:9960`), which
ranks every search (THE-779). Neither starts without its plugin. After the first deploy with core.ingest,
rebuild each earlier E5 Corpus once with the operator key. New Corpora use
the deployment's selected ingestion owner:
`POST /v0/corpora/{corpus_id}/rebuilds` with an `idempotency_key`, then poll the Operation.
Until then search works in every mode and new articles are searchable by keyword at once;
their vectors attach at rebuild. On deployments still using `core.ingest`,
that procedure keeps the E5 model. EmbeddingGemma 2 deployments use the
migration procedure below.

## EmbeddingGemma 2 on Modal

Set `QUIVR_DEMO_EMBEDDING=gemma` on the API and all workers. Set
`EMBED_URL` to the HTTPS origin of the [multimodal inference service](../modal/README.md)
and `EMBED_API_KEY` to its bearer secret. The entrypoint selects
`multimodal.embed` as the default for every source. Text passages, images
and paired Versions share its 768-dimensional space.

Deploy the inference endpoint first, then roll out Quivr. For old Corpora,
[keep the prior encoder pinned while you rebuild](hosted-embeddings.md).
`EMBED_ENCODING_FORMAT=base64` requests base64 vectors and preserves the
vector space.

## Optional CPU query encoding

Build the core image with Docker build argument `QUIVR_BUILD_LOCAL_QUERY_ENCODER=1`
to include the pinned INT8 ONNX Runtime text encoder. To use the legacy fp32 fallback,
also pass Docker build argument `QUIVR_QUERY_ENCODER_BACKEND=pytorch`; the runtime
setting must match the baked assets. The default `0` includes neither CPU wheels nor
model weights. The build verifies every file against
`third_party/query-encoder/model-lock.json`; runtime loading stays offline. The model
revision, 768 dimensions, input prefixes and vector space stay unchanged; no rebuild.

Start with **4 CPU cores and 1–2 GB RAM** for ONNX (**4 GB RAM for the PyTorch fallback**),
then measure actual memory and latency. INT8 ONNX text weights and runtime occupy about
420 MB of RAM (~346 MB snapshot, ~190 MB venv) without vision, audio or PyTorch
dependencies. Workers do not load the model.

Set `QUIVR_LOCAL_QUERY_ENCODER=1` on the API only, while retaining
`QUIVR_DEMO_EMBEDDING=gemma`, `EMBED_URL` and `EMBED_API_KEY` on API and workers.
`QUIVR_QUERY_ENCODER_THREADS` defaults to `4` (range `1..32`).
`QUIVR_QUERY_ENCODER_STARTUP_SECONDS` defaults to `120` (range `1..600`). The API
waits for offline loading, warm-up and matching readiness metadata before starting
its other processes. A missing optional image, mismatched model, early encoder
exit or startup timeout refuses startup. Termination also stops the encoder.

The encoder binds `127.0.0.1:9995`, runs one inference at a time and bounds queued
work. Queries receive a one-second total plugin deadline, no remote retry or
fallback, and no remote bearer credential. Saturation or an expired request returns
an error. Document requests still use the remote provider, batching and retries.
API and worker pins remain identical; the local URL exists only in the API's
hosted plugin environment. The text service accepts already-prefixed document
input for future reuse, but this deployment option never routes documents locally.

Before rollout, the coordinator runs `scripts/eval/query_encoder_parity.py` through
its bounded job runner, with the remote bearer key supplied as `EMBED_API_KEY`.
The input JSON contains `queries` (at least 200 distinct `{id, text}` objects)
and `candidates` (at least ten frozen `{id, vector}` document vectors from the
remote model). Keep private data and reports in an ignored directory. For a
measurement through the hosted plugin, also include `plugin.configuration` and
`plugin.space`, taken from that deployment's installed pin. Supply that plugin's
verification ring privately as `QUIVR_PLUGIN_SIGNING_KEYS`; the CLI signs each
request with a fresh invocation ID and never writes keys or tokens to reports.
Use a numeric loopback HTTP origin or HTTPS for remote plugin calls.

Install the CLI numerical dependency with `python3 -m pip install numpy==2.5.3`.
Candidate vectors are normalized once and ranked with float64 matrix operations.

Example command, not run against a live provider here:

```sh
python3 scripts/eval/query_encoder_parity.py \
  --input .scratch/query-parity/input.json --output .scratch/query-parity/report.json \
  --local-url http://127.0.0.1:9995/v1 --remote-url "$EMBED_URL/v1" \
  --plugin-url http://127.0.0.1:9981 --cpu-cores 4 --threads 4 --concurrency 4
```

The CLI records input digest, query length distribution, CPU/thread/concurrency
settings, first-query timing, cosine similarity, ordered top-10 agreement, and
sequential/concurrent p50/p95. It exits unsuccessfully for cosine below `0.999`,
a ranking mismatch, incomplete evidence, errors or local/plugin p95 of `100 ms`
or more. A passing direct-encoder report leaves demo acceptance unmeasured:
require the plugin-boundary comparison and record the deployed demo's
`query_encoding` p50/p95 and cold-start/error observations on the ticket too.
If the local encoder misses the latency or parity target, stop activation and report
the numbers. Unset `QUIVR_LOCAL_QUERY_ENCODER` and redeploy the API to restore
remote queries. Keep the remote document service available throughout rollout and
rollback.

## Jev deep searches (optional)

The core image includes [`jev.rerank`](../../plugins/jev-rerank/README.md).
To enable it, set `QUIVR_DEMO_JEV_RERANK=1` identically on api and worker,
then redeploy both. Set `TYPESAFE_API_KEY` on api for paid re-ranking;
without it Jev returns the hybrid fallback. Both reconcile the shared plugin
registry at startup; matching pins keep a worker restart from undoing the choice.
Enable it after measuring retrieval quality for the
deployment. It runs at `127.0.0.1:9970` beside core.retrieve; the worker runs neither
retrieval sidecar. This switch is independent of `QUIVR_DEMO_PLUGINS`.
The key goes into the Jev sidecar environment, never its pin or the web bundle;
alerts also receives it when separately enabled.

The configured aliases route `default` to `core.retrieve/default` and `deep`
to `jev.rerank/deep`; `GET /v0/search/profiles` lists both providers.
`profile: default` keeps the requested index ranking and makes no paid call.
`profile: deep` re-ranks 30 hybrid candidates with Noul, trims passages to 256
tokens using core.ingest's pinned E5 tokenizer, and caches up to 4096 pairs.
An uncached deep search is estimated at about **0.06 cent**, with a **1-cent
maximum** including retries; actual cost depends on provider input tokens.
Provider failures return hybrid order with an explicit unavailable explanation.
See [Re-rank with Jev](https://docs.quivr.thevibecompany.co/operate/search-profiles#re-rank-with-jev)
for usage reporting, caching and fallback behavior.

To turn it off, unset `QUIVR_DEMO_JEV_RERANK` or set it to `0` on api and worker, then redeploy both.
Only core.retrieve remains pinned for retrieval. No migration or projection rebuild is needed.

## Connectors in the web app (optional)

The web app has a **Sources** view (THE-679, THE-732). By default the demo key cannot use
it, so the view shows "Les connecteurs ne sont pas activés sur ce déploiement". To
enable it, set `QUIVR_DEMO_CONNECTORS=1` on api and worker, then redeploy them. The
demo key then also gets `connectors:read` and `connectors:write`; it always has
`changes:read`, which the live health and the **Veille** feed use. Without `QUIVR_CREDENTIAL_KEY` only credential-free kinds, such as
public RSS, can be created, and the view says so. Unset the variable and redeploy to
turn it off again. Instances created meanwhile keep polling; pause or remove them
first from the view if they should stop.

Optional web variables for the Sources view (see `quivr-search/README.md`):
`DEMO_FEED_SUGGESTIONS` sets the one-click suggested feeds (JSON array of
`{"title", "url"}`), and `DEMO_STATE_FILE` keeps the list of removed sources on a
volume. Without a volume, removed sources come back as paused after a web restart.
Set the real feed list in the Railway variables, never in this repository.

X lists in webhook mode ([guide](https://docs.quivr.thevibecompany.co/guides/connect-a-source#real-time-mode)) need the API's public
address: set `QUIVR_PUBLIC_URL` (for example `https://<api domain>`) on api and
worker. The API service then runs the x-list plugin beside itself to relay X's
deliveries; without the variable, X lists only poll.

## Keyword alerts and PDF text (optional)

The core image bakes in [`alerts`](../../plugins/alerts/README.md), which the **Alertes** tab needs, and [`pdf-text`](../../plugins/pdf-text/README.md).
Set `QUIVR_DEMO_PLUGINS=1` on api and worker, then redeploy them. `core-entrypoint.py`:

- pins pdf-text on `127.0.0.1:9900` (`application/pdf`) and alerts on `127.0.0.1:9910`; worker runs both, api also runs alerts for previews. A sidecar exit stops its container for Railway to restart;
- enables external [described alerts](https://docs.quivr.thevibecompany.co/guides/alerts#meaning-alerts) when `TYPESAFE_API_KEY` is the same on api and worker; alerts receives it, as does the API's Jev sidecar when enabled. Set `DEMO_DESCRIBED_ALERTS=true` on web to offer them. Setting `ALERTS_CLASSIFY_URL` (an open `/v1/classify` server) on api and worker enables them too, and alerts also receives `ALERTS_CLASSIFY_API_KEY`, `_MODEL`, `_ROLE_ORDER`, `_CAL_A`, `_CAL_B`, `_INSTRUCTION`, `_ARTICLE_PROBES`, `_PROBE_INSTRUCTION` and `_PROBE_WEIGHTS` when set (see the [alerts README](../../plugins/alerts/README.md));
- grants the demo key `monitoring:read` and `monitoring:write`.

The web app creates alerts without a delivery destination and reads Matches through the API. No webhook receiver or signing secret is needed.

The worker logs its actual versions in `plugins pinned`. Without a web `DEMO_STATE_FILE` volume, paused alerts leave the list after a web restart; active ones are found through the API.

## Upgrade a bundled alert rule without losing alerts

Use an operator key with `plugins:admin` and the relevant Corpus grants. Call the admin API from inside the deployment; `web` never gets this permission.

1. Keep the exact old implementation A running at a reachable endpoint while starting B at another endpoint. A new image that only contains B cannot serve A: retain and run A's old code separately. Never relabel B as A.
2. [Register, certify and activate B](https://docs.quivr.thevibecompany.co/operate/manage-plugins#upgrade-an-alert-rule). Dry-run `POST /v0/admin/subscriptions/evaluator-migrations`, inspect refusals, then migrate in pages. New Subscription Versions apply only to future changes; queued pins stay on A.
3. Keep A reachable until its registry `subscriptions` and `pinned_work` are both zero, including undispatched old triggers. Only then remove A's endpoint or image.

If A has already disappeared, its missing-evaluator retries continue unchanged. Restore A for zero-loss recovery, or intentionally abandon potential Matches with `POST /v0/admin/subscriptions/evaluation-retirements`.
Follow the [bounded retirement procedure](https://docs.quivr.thevibecompany.co/operate/manage-plugins#retire-alert-evaluations): inspect `GET /v0/admin/subscriptions/evaluation-backlog`, dry-run first, wait for leases and dispatch, then repeat real batches with new keys. Retirement records `evaluator_retired`, never `no_match`, and creates no Match or Delivery.

## Provision and deploy

In-place upgrades from 2.0.0-alpha.6 and older are not supported. Reset the installation, or export its data and re-import it into a fresh installation before following these steps.

Authenticate `railway login`, then create/link a dedicated project in the intended
workspace. The provisioner refuses any project not named `quivr-v2-demo` or whose ID
does not match the explicit argument.

```sh
railway init --name quivr-v2-demo --workspace YOUR_WORKSPACE_ID --json
python3 deploy/railway/provision.py --project-id YOUR_PROJECT_ID --environment-id YOUR_ENVIRONMENT_ID
python3 deploy/railway/provision.py --project-id YOUR_PROJECT_ID --environment-id YOUR_ENVIRONMENT_ID --apply
```

Provisioning previews the service plan by default. Applying creates missing services and volumes and configures runtime variables through stdin, without deploying code or adding public domains.
Generated credentials are kept in Railway and an ignored 0600 file under `.scratch/railway/PROJECT_ID/secrets.json`. Retain this file privately for repeated provisioning; rerunning with a new file against an existing deployment would rotate the database or S3 password.
The web password is `demo_password` in that file, for shared evaluation access.

Workers keep `/readyz` as their deployment gate, with a 900-second healthcheck timeout declared in `services.json`.
The generated core configuration sets `migration_wait` to `10m`, allowing the API time to finish building and migrating; the remaining five minutes allow worker startup and readiness.
Workers start no processing and expose no probe until the schema check passes. Pending migrations after ten minutes still fail startup.
Before the next rollout of an existing installation, rerun the `provision.py --apply` command above with its retained credentials to apply the longer healthchecks, then deploy the new core image.
For longer API builds, change `migration_wait` in `core-entrypoint.py` and rebuild the core image; raise both workers' `healthcheck_timeout` in `services.json` and reapply provisioning, leaving startup headroom. Alternatively, run the new migrator before starting workers.

For a new installation, the deployment helper connects pinned image sources or uploads Dockerfile services from the repository root; it starts deployment without waiting for readiness.
Existing installations can use the environment-scoped `railway up` command above without provisioner state:

```sh
python3 deploy/railway/deploy.py --project-id YOUR_PROJECT_ID --environment-id YOUR_ENVIRONMENT_ID postgres temporal seaweed weaviate tei
# Wait for dependencies to start successfully, then:
python3 deploy/railway/deploy.py --project-id YOUR_PROJECT_ID --environment-id YOUR_ENVIRONMENT_ID api
# Wait for API readiness, then:
python3 deploy/railway/deploy.py --project-id YOUR_PROJECT_ID --environment-id YOUR_ENVIRONMENT_ID worker worker-bulk web
```

The provisioner sets each Dockerfile path. Deploy in order:

1. postgres first (wait until ready), then seaweed, temporal, weaviate and tei; inspect deployment status/logs.
2. api; its startup migration bootstraps schema, bucket and projection, then readiness.
3. worker, worker-bulk and web; verify readiness before publishing.

Core readiness uses `PORT=8081`; internal API traffic uses port 8080. The worker
also probes on 8081. Only the web service uses its port 3000 for public traffic.
All core connections use fixed service DNS names within this project environment.

The tokenizer and model are downloaded and checksum-verified at **build time** from
accepted locks. TEI's image contains the complete snapshot and `HF_HUB_OFFLINE=1`;
runtime startup does not download a model. Startup migration failure exits instead
of exposing a partially initialized API. Logs go to service stdout/stderr; runtime
configuration is generated privately in `/tmp`, never printed. The tokenizer stage
supports x86_64 only: on an arm64 machine, build the core image locally with
`docker build --platform linux/amd64 -f deploy/railway/core.Dockerfile .`.

## Domain and HTTPS

```sh
railway domain --service web --port 3000 --json
railway domain search.example.com --service web --port 3000 --json
railway domain status search.example.com --service web --json
```

Use the exact CNAME and ownership TXT records returned by Railway; do not guess a
`*.up.railway.app` target. Publish both records with the authoritative DNS
provider for your domain.
Keep the facade `DEMO_SECURE_COOKIE=true` for HTTPS and preserve the original Host
header. TLS terminates at Railway; no public API key belongs in the browser bundle.

## Verification and operations

- Inspect `railway service list --json` and scoped logs for readiness/failures.
- Open the public HTTPS URL, sign in, add a unique synthetic text, search in hybrid
  and lexical modes, and read the unchanged source. Check the cookie is Secure and
  HttpOnly. Anonymous `/demo/session` must return 401.
- Save that Record/Version/Receipt identity, restart application and dependency
  services, then repeat search/source reads. Volumes must remain attached; never use
  service/volume deletion for this persistence check.
- Browser checks can target the public deployment with `QUIVR_DEMO_URL` and
  `QUIVR_DEMO_PASSWORD` set in the test process environment. Do not publish traces
  containing passwords or submitted text.
- Inspect actual memory/CPU/storage usage after startup and during an ingestion;
  idle estimates are not a monthly bill. Keep this single-replica demo on only while
  needed. Back up/export valuable content before deleting the demo project.

## Primary references checked

- [Railway private networking](https://docs.railway.com/networking/private-networking/how-it-works): environment-scoped service DNS, private HTTP connections, IPv4/IPv6 for new environments.
- [Railway volumes](https://docs.railway.com/volumes/reference): persistent mounts and deployment behavior.
- [Railway domains](https://docs.railway.com/networking/domains/working-with-domains): custom domain records and automatic TLS.
- [Railway config as code](https://docs.railway.com/config-as-code): deployment configuration.
- Live CLI help and GraphQL schema introspection were used for the installed CLI;
  `Builder` does not include `DOCKERFILE`, so the provisioner sets `dockerfilePath`
  directly rather than supplying an invalid builder enum.

Deployment IDs, final URL/DNS state, restart evidence and observed resource usage
are recorded in the [deployment evidence](../../docs/dated/evidence/) once verified.
