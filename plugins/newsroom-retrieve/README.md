# `newsroom.retrieve` — High-Performance Editorial Retrieval Plugin

`newsroom.retrieve` is a Quivr retrieval plugin for editorial archives. It uses
EmbeddingGemma 2 (`google/embeddinggemma-2`) through the engine's vector spaces.
See the [public plugin guide](https://docs.quivr.thevibecompany.co/plugins/newsroom-retrieve).

## Query scope

| Request | Retrieval |
| --- | --- |
| Text query with `scope.modalities: ["text"]` | Dense passages and source BM25 according to query mode. Profiles with query expansion can add views for structured questions. Ranking can use headlines, leads, distinct supporting passages, and metadata. |
| Text query with `scope.modalities: ["image"]` | Lexical mode uses caption BM25, semantic mode uses visual `near_vector` in image-indexing spaces, and hybrid mode uses both when a visual space is available. Use `visual_query_prefix` to prefix visual queries and `visual_regions` to select full-frame or joint image segments. |
| Image blob query | Visual `near_vector` with `query_blob_id` in spaces that accept image queries. Localized crops can match and the best segment represents each photo. |
| Other scopes or no modality filter | Standard dense and lexical retrieval using one served text-query space and the caller's filter. |

Text-to-image visual legs exclude corner crops by default. With a single
eligible image space, `fast_photo_full_frame_rrf` adds grouped full-frame and
joint visual pools and gives short captions less BM25 weight. When using
`asinh_rrf`, image scopes use `photo_asinh_score_weight` and `photo_rrf_k`.
All profiles return the initial image ranking directly.

## Profiles

- `newsroom.retrieve/default` uses editorial hybrid retrieval. Configure
  `dense_k` and `lexical_k` for candidate depth and `dense_view_mode` and
  `lexical_view_mode` for question-based query expansion.
- `newsroom.retrieve/fast` honors `query.mode` for dense (`semantic`), `lexical`,
  and `hybrid` search. It caps candidate depths, uses single-view legs
  (`dense_view_mode` and `lexical_view_mode` are both `"none"`), skips lead hydration,
  and makes zero reranker calls (`max_cost_cents: 0`).
- `newsroom.retrieve/deep` can rerank text result pools using `rerank_endpoint`.
  Configure its main window with `rerank_top_k`. The full tier can also score
  and reorder the Recall Band when the requested limit extends into it. With
  `adaptive_cascade`, retrieval confidence chooses the full tier, the medium
  tier, or the initial ranking.

Use a TEI- or Cohere-compatible service for `rerank_endpoint` and set
`RERANKER_API_KEY` in the plugin process if the service requires a Bearer
token. The default score space reads raw logit margins or converts
probabilities to log-odds. The default confidence-gated z-score blend uses
both cross-encoder and initial ranking scores. An unset endpoint or a
recoverable reranker failure returns the initial ranking by default.

Optional text reranking controls include query-focused snippets, metadata
headers, near-duplicate folding, and entity gates. `abstention_logit_floor`
can omit a page when all scored records fall below the floor, and
`soft_abstention` can return the initial page with a low-confidence marker.
`relevance_cutoff_fill` can fill a nonempty cut-off page from the initial
results. See [the manifest](quivr-plugin.yaml) for all settings and defaults.

## Local verification

```sh
cd plugins/newsroom-retrieve
go vet ./...
go test -race ./...
quivr plugin inspect .
quivr plugin test .
```
