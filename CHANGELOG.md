# Changelog

## [2.30.0](https://github.com/The-Vibe-Company/quivr/compare/v2.29.1...v2.30.0) (2026-12-12)


### Features

* **api,mcp:** serve the read-only MCP catalogue at POST /mcp ([#4750](https://github.com/The-Vibe-Company/quivr/issues/4750)) ([584f8e8](https://github.com/The-Vibe-Company/quivr/commit/584f8e8545c81e0897a6616f1003e7674068d186))
* **eval:** add documentary research agent evaluation ([#4748](https://github.com/The-Vibe-Company/quivr/issues/4748)) ([744b338](https://github.com/The-Vibe-Company/quivr/commit/744b338d11ac626c10b9eb432f0b4d2195156b86))
* **mcp:** enrich read-only MCP catalogue for documentary research ([#4725](https://github.com/The-Vibe-Company/quivr/issues/4725)) ([0445501](https://github.com/The-Vibe-Company/quivr/commit/0445501b3684b6b3a0daaf48537402fe2ee688eb))
* **retrieval:** filter by person across projection upgrades ([#4747](https://github.com/The-Vibe-Company/quivr/issues/4747)) ([0b3620e](https://github.com/The-Vibe-Company/quivr/commit/0b3620ec81a245fdc1747fbd4a7013f520dd5184))
* **web:** add a Vercel AI SDK research agent behind POST /demo/agent/stream ([#4751](https://github.com/The-Vibe-Company/quivr/issues/4751)) ([a6a1b0b](https://github.com/The-Vibe-Company/quivr/commit/a6a1b0b72ce88ec63841437dc86e30f9ce442cb3))
* **web:** add the research agent view with citations and model switcher ([#4749](https://github.com/The-Vibe-Company/quivr/issues/4749)) ([d708567](https://github.com/The-Vibe-Company/quivr/commit/d70856731485aad0c4b1d23638296bf8af84dd5c))
* **web:** choose the corpora the research agent searches ([#4766](https://github.com/The-Vibe-Company/quivr/issues/4766)) ([85ba314](https://github.com/The-Vibe-Company/quivr/commit/85ba314186f089ca283329466597099d779d152e))
* **web:** let the research agent add verified json-render views to its answer ([#4773](https://github.com/The-Vibe-Company/quivr/issues/4773)) ([768e8e4](https://github.com/The-Vibe-Company/quivr/commit/768e8e462a83fbf330b0381750d1e4b5905732c7))
* **web:** say a cut-short search and dropped citations in the research summary, not as boxes ([#4771](https://github.com/The-Vibe-Company/quivr/issues/4771)) ([081d111](https://github.com/The-Vibe-Company/quivr/commit/081d111fe5f9cd491f2e806ff87dc7e99f3bae47))
* **web:** send each citation of the research agent's answer as soon as its claim is published ([#4770](https://github.com/The-Vibe-Company/quivr/issues/4770)) ([43b98e8](https://github.com/The-Vibe-Company/quivr/commit/43b98e8d1547018f160d14db7746c1da8f48e624))
* **web:** show photos beside the research agent's answer, never sent to the model ([#4772](https://github.com/The-Vibe-Company/quivr/issues/4772)) ([c0a53d8](https://github.com/The-Vibe-Company/quivr/commit/c0a53d875f9b96e998245c9c5182b95e32c08e88))
* **web:** show the agent's sources in one scrolling row and its citation pills while the answer streams ([#4769](https://github.com/The-Vibe-Company/quivr/issues/4769)) ([a90c9b6](https://github.com/The-Vibe-Company/quivr/commit/a90c9b6ee63e35a75a1310a0d62fc2fce6a81e0b))
* **web:** show the research agent's work live, with its own sentences and the documents each search finds ([#4774](https://github.com/The-Vibe-Company/quivr/issues/4774)) ([2c51a48](https://github.com/The-Vibe-Company/quivr/commit/2c51a48b64c235928a1fff1f75e0fa545aca2932))


### Bug Fixes

* **ci:** report and bound demo unit tests ([#4742](https://github.com/The-Vibe-Company/quivr/issues/4742)) ([b54ba06](https://github.com/The-Vibe-Company/quivr/commit/b54ba06788b420d710810b1280e840b581b77c40))
* **ci:** restore the live demo performance canary ([#4738](https://github.com/The-Vibe-Company/quivr/issues/4738)) ([5e9da1e](https://github.com/The-Vibe-Company/quivr/commit/5e9da1eb567b251f4678a7737bc062ed3dbc32fe))
* **ci:** retry Docker registry token response deadlines ([#4743](https://github.com/The-Vibe-Company/quivr/issues/4743)) ([128f08f](https://github.com/The-Vibe-Company/quivr/commit/128f08f9ea5619bcbb005f54be2f5fbcebc74c6e))
* **postgres:** bound backfill candidate scans per call ([#4740](https://github.com/The-Vibe-Company/quivr/issues/4740)) ([feeace2](https://github.com/The-Vibe-Company/quivr/commit/feeace2a4891693dc4cda9eea57ed867b5914b78))
* **postgres:** bound serving projection recovery lookups ([#4753](https://github.com/The-Vibe-Company/quivr/issues/4753)) ([95e25e6](https://github.com/The-Vibe-Company/quivr/commit/95e25e6fd375ad3fa572191db2e54c4abedec497))
* **web:** always narrate the research agent's moves, name found documents readably and keep them on one row ([#4777](https://github.com/The-Vibe-Company/quivr/issues/4777)) ([162b711](https://github.com/The-Vibe-Company/quivr/commit/162b711f0287c55e7a5ae5d1560d92e2a048d27c))
* **web:** fill each photo card of the research answer, and say an abstention the photos answer quietly ([#4775](https://github.com/The-Vibe-Company/quivr/issues/4775)) ([95e5677](https://github.com/The-Vibe-Company/quivr/commit/95e5677796e7f1799677b61696cf60d3f527bd85))
* **web:** find the document a question names by its quoted title ([#4761](https://github.com/The-Vibe-Company/quivr/issues/4761)) ([edc9acf](https://github.com/The-Vibe-Company/quivr/commit/edc9acf47cd740aed58e5248347263a6ec43f8a7))
* **web:** give the research agent's tools the valid corpus handles, and bound refusals ([#4755](https://github.com/The-Vibe-Company/quivr/issues/4755)) ([4f8c054](https://github.com/The-Vibe-Company/quivr/commit/4f8c054d796967ba2df5b88ca1bc5df695daf3e6))
* **web:** keep a verbatim quotation the cited passage holds when its attribution closes the marker ([#4764](https://github.com/The-Vibe-Company/quivr/issues/4764)) ([0b539c3](https://github.com/The-Vibe-Company/quivr/commit/0b539c3801faca9ef6cb766c2d7c9d85abdc58fa))
* **web:** link every marker of an adjacent citation series ([#4762](https://github.com/The-Vibe-Company/quivr/issues/4762)) ([e472a9c](https://github.com/The-Vibe-Company/quivr/commit/e472a9c3b76007e80714afa81a4427da5cbd6744))
* **web:** read the body of a document found only as its quoted headline ([#4763](https://github.com/The-Vibe-Company/quivr/issues/4763)) ([6ee5392](https://github.com/The-Vibe-Company/quivr/commit/6ee53922e04f3f8010388bd9755c249b67643c65))
* **web:** respect the provider's safety refusal as its own outcome ([#4759](https://github.com/The-Vibe-Company/quivr/issues/4759)) ([a93d124](https://github.com/The-Vibe-Company/quivr/commit/a93d1246c008f4c676cb050095b5c017fb8e5634))
* **web:** scroll the research conversation in its real scroller ([#4767](https://github.com/The-Vibe-Company/quivr/issues/4767)) ([4535ea8](https://github.com/The-Vibe-Company/quivr/commit/4535ea81bca13a6e7ae8da10644044fe51bfde05))
* **web:** search the user's question as written before the research agent's own queries ([#4758](https://github.com/The-Vibe-Company/quivr/issues/4758)) ([10673fa](https://github.com/The-Vibe-Company/quivr/commit/10673fa5f01e57bf9744b314c12ab70accf7b41a))
* **web:** show photos beside the research answer only when they fit the question ([#4776](https://github.com/The-Vibe-Company/quivr/issues/4776)) ([588645d](https://github.com/The-Vibe-Company/quivr/commit/588645d9f1d26c19688e69658f88acdc07cd7181))
* **web:** show the research agent how to read around a passage ([#4757](https://github.com/The-Vibe-Company/quivr/issues/4757)) ([86658c9](https://github.com/The-Vibe-Company/quivr/commit/86658c95451f451e2f0f8121dfb28c685130b634))


### Performance Improvements

* **engine:** speed up mixed imports and simplify search and indexing ([#4779](https://github.com/The-Vibe-Company/quivr/issues/4779)) ([f3db606](https://github.com/The-Vibe-Company/quivr/commit/f3db6062445656c6353f635a9c1cdcd620dc6693))

## [2.29.1](https://github.com/The-Vibe-Company/quivr/compare/v2.29.0...v2.29.1) (2026-12-10)


### Bug Fixes

* **devhost:** make plugin port reservation handoff exclusive under concurrent tests ([#4729](https://github.com/The-Vibe-Company/quivr/issues/4729)) ([ad02fbb](https://github.com/The-Vibe-Company/quivr/commit/ad02fbbdf16a39c69c5617afc0ecb34835cc6e0d))
* **postgres:** keep a facet snapshot when one field has too many values ([#4741](https://github.com/The-Vibe-Company/quivr/issues/4741)) ([54b36fc](https://github.com/The-Vibe-Company/quivr/commit/54b36fcb6f4dea77b169e299ceb2314efa7ec05e))
* **postgres:** retire unstubbable version repair candidates ([#4739](https://github.com/The-Vibe-Company/quivr/issues/4739)) ([d0865a9](https://github.com/The-Vibe-Company/quivr/commit/d0865a90a36e2b4a6acf3ef097b94b6e0a97d609))


### Performance Improvements

* **ci:** parallelize codegen and roundtrips in contracts.sh ([#4730](https://github.com/The-Vibe-Company/quivr/issues/4730)) ([3ce802c](https://github.com/The-Vibe-Company/quivr/commit/3ce802cd1b5ce0baf87d3b4845c56f5ad91a0d45))
* **postgres:** keep inline quivr.metadata stub on extensions offload to skip cold blob hydration ([#4731](https://github.com/The-Vibe-Company/quivr/issues/4731)) ([c5ef36f](https://github.com/The-Vibe-Company/quivr/commit/c5ef36fb420682d1eadf0c9920da58170a04963d))
* **web:** make Explorer categories instant with SWR facet cache, startup pre-warm, and persistent tab cache ([#4728](https://github.com/The-Vibe-Company/quivr/issues/4728)) ([5e7ba1f](https://github.com/The-Vibe-Company/quivr/commit/5e7ba1fc58740f76d2dae40fd2489e81c0e38e71))

## [2.29.0](https://github.com/The-Vibe-Company/quivr/compare/v2.28.0...v2.29.0) (2026-12-10)


### Features

* **plugins:** fold near-duplicates on fast text retrieval ([#4723](https://github.com/The-Vibe-Company/quivr/issues/4723)) ([59db107](https://github.com/The-Vibe-Company/quivr/commit/59db1072c14e573c750360f41c6bbd144b7f3f16))


### Bug Fixes

* **ci:** make concurrent release scan test order-independent ([#4727](https://github.com/The-Vibe-Company/quivr/issues/4727)) ([20ece42](https://github.com/The-Vibe-Company/quivr/commit/20ece42fedd18a2b0efe29fb863e1020c26dd165))


### Performance Improvements

* **plugins:** cut http-rerank score decoding allocations and drain error bodies ([#4714](https://github.com/The-Vibe-Company/quivr/issues/4714)) ([d74733d](https://github.com/The-Vibe-Company/quivr/commit/d74733dd212d52f376563eb82fc8352d2572d70a))
* **postgres:** bound BackfillCandidates with keyset-windowed index scans for 130M-record scale ([#4721](https://github.com/The-Vibe-Company/quivr/issues/4721)) ([9d7c52c](https://github.com/The-Vibe-Company/quivr/commit/9d7c52cc606e77f86c1f15890b05af6a8f32a975))
* **postgres:** partition facet snapshot refresh across record-id slices with exponential failure backoff ([#4722](https://github.com/The-Vibe-Company/quivr/issues/4722)) ([a529124](https://github.com/The-Vibe-Company/quivr/commit/a529124e955a3f4ac2cfadb0c42adabab66ca043))
* **postgres:** pipeline bulk ingestion group commits, compact coverage, and flat UNNEST publication writes ([#4716](https://github.com/The-Vibe-Company/quivr/issues/4716)) ([8c7767e](https://github.com/The-Vibe-Company/quivr/commit/8c7767ec62b261987d2f1c760c1d23f7c7a9cb67))
* **postgres:** serve multi-corpus facet snapshots per-field with Fagin/top-K merge and field-scoped JSONB reads ([#4724](https://github.com/The-Vibe-Company/quivr/issues/4724)) ([e4a78ef](https://github.com/The-Vibe-Company/quivr/commit/e4a78efcf8c71a32c79fbbd5121f7e34fefad7a1))
* **weaviate:** skip inline passage text and display payloads during multi-shard fanout ranking ([#4719](https://github.com/The-Vibe-Company/quivr/issues/4719)) ([738138c](https://github.com/The-Vibe-Company/quivr/commit/738138cf3d856afac613c4766c30a23df95e5a63))

## [2.28.0](https://github.com/The-Vibe-Company/quivr/compare/v2.27.0...v2.28.0) (2026-12-10)


### Features

* **weaviate:** store visual crops in an opt-in crop vector tier ([#4713](https://github.com/The-Vibe-Company/quivr/issues/4713)) ([be7328e](https://github.com/The-Vibe-Company/quivr/commit/be7328e4a94e1194b74fe4ac873249513d881178))
* **web:** default Explorer text search sort to relevance ([#4717](https://github.com/The-Vibe-Company/quivr/issues/4717)) ([c592e26](https://github.com/The-Vibe-Company/quivr/commit/c592e266474f4da2bbdc5f81fbf53367de1d88a4))
* **web:** support direct presigned thumbnails with strict CSP img-src allowlist and React fallback ([#4707](https://github.com/The-Vibe-Company/quivr/issues/4707)) ([86a8f2a](https://github.com/The-Vibe-Company/quivr/commit/86a8f2a19faf6b9342f91555b7ad908e36970c5c))


### Performance Improvements

* **hydrate:** verify deep leads from Weaviate passage copies before canonical Blob reads ([#4708](https://github.com/The-Vibe-Company/quivr/issues/4708)) ([cc9aaf4](https://github.com/The-Vibe-Company/quivr/commit/cc9aaf437755c88eb1bef9739327c56c4e533f96))
* **plugins:** reduce response buffer, vector slab, and LRU cache churn in multimodal-embed ([#4715](https://github.com/The-Vibe-Company/quivr/issues/4715)) ([ead0efc](https://github.com/The-Vibe-Company/quivr/commit/ead0efcd906e2bfb254c28fd0cd58faeec8ecc7b))
* **postgres:** keep canonical snapshot day text when merging facet timelines ([#4709](https://github.com/The-Vibe-Company/quivr/issues/4709)) ([820c0c0](https://github.com/The-Vibe-Company/quivr/commit/820c0c0a6f95319c9d8319c9225421b5d30ec920))

## [2.27.0](https://github.com/The-Vibe-Company/quivr/compare/v2.26.0...v2.27.0) (2026-12-10)


### Features

* **weaviate:** wire opt-in virtual sub-tenant sharding end-to-end ([#4703](https://github.com/The-Vibe-Company/quivr/issues/4703)) ([0190553](https://github.com/The-Vibe-Company/quivr/commit/0190553824d0e236be8f90b277530a3adcedc3be))


### Bug Fixes

* **eval:** guard keep-alive proxy tunnel reuse, detach in-flight sockets, and reject bool embeddings in direct_bakeoff.py ([#4698](https://github.com/The-Vibe-Company/quivr/issues/4698)) ([2de574d](https://github.com/The-Vibe-Company/quivr/commit/2de574d68f660a92ef2df9f1deac59df74df5cb6))


### Performance Improvements

* **azureblob:** prewarm delegation keys and pool HTTP/1.1 connections ([#4706](https://github.com/The-Vibe-Company/quivr/issues/4706)) ([09884be](https://github.com/The-Vibe-Company/quivr/commit/09884be4890804d18ca31a146d319ef83a212fd3))
* **ci:** cache page reads, parse inventory once, linearize link line counting, and batch git cat-file in docs.py ([#4650](https://github.com/The-Vibe-Company/quivr/issues/4650)) ([e920ea4](https://github.com/The-Vibe-Company/quivr/commit/e920ea40470b96002c80742c96056ccddda6f581))
* **ci:** eliminate O(N^2) backtick slicing, double render, redundant schema reads, and per-link stat syscalls in mintlify_site.py ([#4691](https://github.com/The-Vibe-Company/quivr/issues/4691)) ([cb052eb](https://github.com/The-Vibe-Company/quivr/commit/cb052eb1a89be277b74448a79a0416f2456e8d0f))
* **ci:** precompile forbidden-tool regex, reuse discovery JWT, and throttle docker inspect in image_smoke.py ([#4651](https://github.com/The-Vibe-Company/quivr/issues/4651)) ([df19adb](https://github.com/The-Vibe-Company/quivr/commit/df19adb91d9bdccd69ab52e8951d08ec92d7423c))
* **content:** cache parsed extensions metadata instead of raw blobs ([#4704](https://github.com/The-Vibe-Company/quivr/issues/4704)) ([3e31a4e](https://github.com/The-Vibe-Company/quivr/commit/3e31a4e7942f27f2d6d7e758ca05e101d07a846d))
* **content:** stream StableID JSON into SHA-256, zero-alloc NewerPosition, and O(P) CheckManifest cycle and JSON budget checks ([#4628](https://github.com/The-Vibe-Company/quivr/issues/4628)) ([dd1e2e8](https://github.com/The-Vibe-Company/quivr/commit/dd1e2e8dc78acd3a65431f5bd5b6c5b78c448588))
* **eval:** eliminate duplicate file reads in Results.list, direct-key lookup in get/compare, and O(N log N) Pareto in results.py ([#4687](https://github.com/The-Vibe-Company/quivr/issues/4687)) ([4cad7a7](https://github.com/The-Vibe-Company/quivr/commit/4cad7a73c232de1acc1f2f22ab4839f9da3f00bd))
* **eval:** skip unused shingling, count inverted overlaps without set allocs, and drop retained shingle sets in news_set.py ([#4685](https://github.com/The-Vibe-Company/quivr/issues/4685)) ([7f946b8](https://github.com/The-Vibe-Company/quivr/commit/7f946b82964c4db9ef5b6da3255ac8ce960e02a4))
* **eval:** tie-safe argpartition top-10 in rank, vectorized embed validation, and keep-alive HTTP in direct_bakeoff.py ([#4690](https://github.com/The-Vibe-Company/quivr/issues/4690)) ([5373f89](https://github.com/The-Vibe-Company/quivr/commit/5373f892e476cccad480dee185ccebf033a9a9df))
* **newsroom-retrieve:** speed up rerank payloads and candidate dedup ([#4699](https://github.com/The-Vibe-Company/quivr/issues/4699)) ([b1d9f4a](https://github.com/The-Vibe-Company/quivr/commit/b1d9f4ad67f10d2c19d2c3bd6e7b4eb2ec85880e))
* **plugins:** bitmask EXIF tag dedup, deferred IPTC text decode, and zero-alloc container chunk parsing in image-metadata ([#4649](https://github.com/The-Vibe-Company/quivr/issues/4649)) ([06e6378](https://github.com/The-Vibe-Company/quivr/commit/06e6378295d0cba2c9e67075e26d4c342cefcdbe))
* **plugins:** single-pass CheckConnectorOutput and CheckAttachmentAnswer, streaming compactLen, and cached user schemas in connector ([#4640](https://github.com/The-Vibe-Company/quivr/issues/4640)) ([e9122fe](https://github.com/The-Vibe-Company/quivr/commit/e9122fe3de7caa731ec9440a257cb50e67b52728))
* **postgres:** collapse outbox arrival probe and expired-batch reclaim into one CTE in claimIngestionBatch ([#4654](https://github.com/The-Vibe-Company/quivr/issues/4654)) ([29e2c08](https://github.com/The-Vibe-Company/quivr/commit/29e2c08fc1e2fed0862aca5f9842f86f2469cad1))
* **postgres:** make EnsureIndexes maintenance per-index resumable and raise facet backfill batch size for 130M-doc scale ([#4694](https://github.com/The-Vibe-Company/quivr/issues/4694)) ([976f19c](https://github.com/The-Vibe-Company/quivr/commit/976f19cea83ebc7e11b43b3e7e98c0705d5379bd))
* **postgres:** pipeline checkpoint init/lock and fold cursor update CTE inside mutation in history_retention ([#4661](https://github.com/The-Vibe-Company/quivr/issues/4661)) ([8579d2e](https://github.com/The-Vibe-Company/quivr/commit/8579d2ee9f000c87752f91e5be5d222586054706))
* **postgres:** pipeline locks, generation/digest reads, and journal fences in RebuildStore coverRebuildAttempt ([#4622](https://github.com/The-Vibe-Company/quivr/issues/4622)) ([481f92b](https://github.com/The-Vibe-Company/quivr/commit/481f92bdc8d8024c5b23e82d29dc1490e5323474))
* **postgres:** replace N+1 version_parts insert loop with UNNEST and pipeline reprocess/republish writes in quarantine ([#4659](https://github.com/The-Vibe-Company/quivr/issues/4659)) ([79279cb](https://github.com/The-Vibe-Company/quivr/commit/79279cb401dad0b51cf22cdb1635d2375656cffa))
* **retrieval:** optimize candidate ranks, composition chain, and query vector cache ([#4701](https://github.com/The-Vibe-Company/quivr/issues/4701)) ([00c67db](https://github.com/The-Vibe-Company/quivr/commit/00c67dbba0b62ecb1d3efa3ff0c57395d17d1d63))
* **sdk-go:** zero-alloc streaming compactLen and split-free semver parsing in manifest.go ([#4648](https://github.com/The-Vibe-Company/quivr/issues/4648)) ([4af3eec](https://github.com/The-Vibe-Company/quivr/commit/4af3eec44e9b3a490450a1c46354126aa6213fad))
* **web:** eliminate SSE fast-to-deep DOM/scroll jitter and reuse cached SSE frames ([#4702](https://github.com/The-Vibe-Company/quivr/issues/4702)) ([bbd1d1a](https://github.com/The-Vibe-Company/quivr/commit/bbd1d1ad662e4374fdc469850c130b8fda889428))
* **web:** pass include_media on image searches and use direct thumbnail_url when present in images.mjs ([#4693](https://github.com/The-Vibe-Company/quivr/issues/4693)) ([b5525e0](https://github.com/The-Vibe-Company/quivr/commit/b5525e0fbd3c546e64ee9274296562e8bbbb84c3))

## [2.26.0](https://github.com/The-Vibe-Company/quivr/compare/v2.25.7...v2.26.0) (2026-12-10)


### Features

* **weaviate:** expose HNSW memory/build knobs and centered RQ-1, enable gRPC round_robin LB, and raise maxTenantSearches to 64 ([#4676](https://github.com/The-Vibe-Company/quivr/issues/4676)) ([f721f86](https://github.com/The-Vibe-Company/quivr/commit/f721f86b79ccdfd5147465062a2b76c7f083b781))
* **web:** add progressive two-stage SSE search (/demo/explore/stream) showing fast results immediately before deep rerank ([#4682](https://github.com/The-Vibe-Company/quivr/issues/4682)) ([b622170](https://github.com/The-Vibe-Company/quivr/commit/b622170836e99ad7ff17f1275dec673eb68aa59a))


### Bug Fixes

* **weaviate:** own lexical patch body slice per request and defer catalog probe cleanup ([#4695](https://github.com/The-Vibe-Company/quivr/issues/4695)) ([21b1829](https://github.com/The-Vibe-Company/quivr/commit/21b1829345717f7a8a8e6cae79d60035a1abf533))
* **web:** restore compact image search fast path in images.mjs by reading hit.source.corpus_id ([#4674](https://github.com/The-Vibe-Company/quivr/issues/4674)) ([04a5910](https://github.com/The-Vibe-Company/quivr/commit/04a591057751a5d44fad1949fdac305cd483f175))


### Performance Improvements

* **bff:** enable compact zero-hydration search for inline hits, make corpora counts SWR, and add search LRU/coalescing in explore.mjs ([#4667](https://github.com/The-Vibe-Company/quivr/issues/4667)) ([d2b6eec](https://github.com/The-Vibe-Company/quivr/commit/d2b6eec1d9bcb0d503e2412141f8de03d1305b4b))
* **bff:** make corpora.confirm/readable SWR, propagate search AbortSignal, tune Brotli/keep-alive, and record /demo/explore Server-Timing ([#4664](https://github.com/The-Vibe-Company/quivr/issues/4664)) ([004e9c7](https://github.com/The-Vibe-Company/quivr/commit/004e9c794592aa04d8e882d2d78bc9394c601bf8))
* **content:** shard HydrationBlobCache, raise max cache cap to 16 GiB, and add configurable derivative share ([#4677](https://github.com/The-Vibe-Company/quivr/issues/4677)) ([cc182ea](https://github.com/The-Vibe-Company/quivr/commit/cc182eacb60e0a2b2d2732e6eccf0591a7dfd8ee))
* **eval:** precompute static BM25 posting weights and replace Python tuple sorts with NumPy top-K in search_trial.py ([#4684](https://github.com/The-Vibe-Company/quivr/issues/4684)) ([e9b451d](https://github.com/The-Vibe-Company/quivr/commit/e9b451d2f90a08c62b9e9e1cbcc39ba9c1947c53))
* **httpapi:** honor profile Objective on DefaultProfile in SearchAdmission and emit pre-validated CommonMetadata directly ([#4671](https://github.com/The-Vibe-Company/quivr/issues/4671)) ([509fc37](https://github.com/The-Vibe-Company/quivr/commit/509fc372d1d1eea8e640d84deb7b8681b8b0f35a))
* **newsroom-retrieve:** add org-scoped rerank pairCache and scale default-profile Round-1 candidate K with req.Limit ([#4668](https://github.com/The-Vibe-Company/quivr/issues/4668)) ([9a2109e](https://github.com/The-Vibe-Company/quivr/commit/9a2109e6a9ce9a9379b96d0058d76fcab148398b))
* **postgres,retrieval:** prevent O(N) VectorSpaces full-corpus scan timeouts at 130M-doc scale ([#4686](https://github.com/The-Vibe-Company/quivr/issues/4686)) ([4478149](https://github.com/The-Vibe-Company/quivr/commit/4478149e2e5c125b42804e2bb585d15399919e89))
* **postgres:** handle multi-range lead segments and passageText without compactDisplayPayload in hotHydrate, raise shard floor to 128 ([#4688](https://github.com/The-Vibe-Company/quivr/issues/4688)) ([fabb3f5](https://github.com/The-Vibe-Company/quivr/commit/fabb3f52c64417b9b30116bd329ffbea7152c4b5))
* **postgres:** quantize datetime facet dictionary keys to UTC day and avoid per-batch subtransactions at 130M-doc scale ([#4680](https://github.com/The-Vibe-Company/quivr/issues/4680)) ([61d53fd](https://github.com/The-Vibe-Company/quivr/commit/61d53fd1220196a09bd41995a2fe72a42b7612fe))
* **postgres:** read corpus_record_totals and adaptively narrow prefix in sampleFacets ([#4679](https://github.com/The-Vibe-Company/quivr/issues/4679)) ([40bc3f2](https://github.com/The-Vibe-Company/quivr/commit/40bc3f2d9afb3b6d1ea2037e65f625f3fb8257c3))
* **retrieval:** add opt-in short-TTL singleflight routing cache ([#4666](https://github.com/The-Vibe-Company/quivr/issues/4666)) ([f18220f](https://github.com/The-Vibe-Company/quivr/commit/f18220f3f136eca6838f577ba34987fb6a698cf7))
* **retrieval:** omit redundant modality filter on single-modality corpora to restore pure unfiltered HNSW ([#4678](https://github.com/The-Vibe-Company/quivr/issues/4678)) ([c4506e6](https://github.com/The-Vibe-Company/quivr/commit/c4506e6c816be83d181f5d7be0c5e4a066a6f107))
* **routing:** O(1) static route lookup, stack path split, and zero-map param capture in Mux ([#4662](https://github.com/The-Vibe-Company/quivr/issues/4662)) ([2f2271c](https://github.com/The-Vibe-Company/quivr/commit/2f2271c26898913aad8f1ec766fd32a31b97db84))
* **weaviate:** cache per-generation catalogIndexed readiness in OpenCatalogBrowse and support cluster env keys in infrastructure.py ([#4675](https://github.com/The-Vibe-Company/quivr/issues/4675)) ([c06bb12](https://github.com/The-Vibe-Company/quivr/commit/c06bb123df749c3c369920ef901f72896437b854))
* **weaviate:** eliminate per-object HTTP PATCH overhead and batch lexical updates efficiently in lexical.go ([#4681](https://github.com/The-Vibe-Company/quivr/issues/4681)) ([2773fd8](https://github.com/The-Vibe-Company/quivr/commit/2773fd852b6f840f4d232d05a070d5a2e9a62f6f))
* **weaviate:** skip compactDisplayPayload duplication on visual crops and drop redundant itemKind bitmap in readDisplayRows ([#4683](https://github.com/The-Vibe-Company/quivr/issues/4683)) ([f5cfe8e](https://github.com/The-Vibe-Company/quivr/commit/f5cfe8e0bb233bd84c1fc07e05303e61295cea62))
* **weaviate:** strip 10M-doc itemKind/modality bitmaps from versionId-pinned sparse passage scans and prevent false RQ-8 GroupBy tie fallbacks ([#4673](https://github.com/The-Vibe-Company/quivr/issues/4673)) ([84dee3a](https://github.com/The-Vibe-Company/quivr/commit/84dee3a1672a64d32da95667a78030f0c5e1d8de))
* **web:** cache local-day epoch bounds, eliminate duplicate Date parsing, and memoize day labels in format.ts ([#4660](https://github.com/The-Vibe-Company/quivr/issues/4660)) ([8c1025d](https://github.com/The-Vibe-Company/quivr/commit/8c1025d29fb8590e9253c495efd16e723f5f6afe))
* **web:** defer uncached facet scans while search is active in useFacetCounts ([#4669](https://github.com/The-Vibe-Company/quivr/issues/4669)) ([2590a93](https://github.com/The-Vibe-Company/quivr/commit/2590a9337dd172d0f68e86741d921914426cbbc8))
* **web:** delay auto-Preview detail fetch when inline item exists, wire ref-counted abort in recordCache, and align fetchExplore timeout ([#4670](https://github.com/The-Vibe-Company/quivr/issues/4670)) ([5174e4c](https://github.com/The-Vibe-Company/quivr/commit/5174e4c0e62820898908a560ab41324518bc168d))
* **web:** fix dead recentExplore cache, keep results visible while searching, run Tout image strip on fast profile, and bypass Fil debounce on Enter ([#4665](https://github.com/The-Vibe-Company/quivr/issues/4665)) ([32ec735](https://github.com/The-Vibe-Company/quivr/commit/32ec735b4acae09a22a5698d0fe338bccb43da14))
* **web:** O(1) Set guard and coalesced asynchronous localStorage persistence in readState.ts ([#4655](https://github.com/The-Vibe-Company/quivr/issues/4655)) ([8445fe1](https://github.com/The-Vibe-Company/quivr/commit/8445fe14212e2dfaf4a4c1dff75d12e00f89d10d))

## [2.25.7](https://github.com/The-Vibe-Company/quivr/compare/v2.25.6...v2.25.7) (2026-12-10)


### Bug Fixes

* **ci:** scope tokenizer venv metadata check to active Python minor version and preserve --offline fast-fail ([#4656](https://github.com/The-Vibe-Company/quivr/issues/4656)) ([476484b](https://github.com/The-Vibe-Company/quivr/commit/476484b40afdab73068aadf72e274128dc98cc57))
* **sdk-go:** remove global declaredRouteIndexes sync.Map leak and restore first-wins & non-nil body parity in receive.go ([#4657](https://github.com/The-Vibe-Company/quivr/issues/4657)) ([f5cae1c](https://github.com/The-Vibe-Company/quivr/commit/f5cae1c5bb985e736d2f3aa1a08de671c5220f97))
* **sdk-python:** preserve nested Credential redaction and LogRecord normalization when _secrets is empty ([#4663](https://github.com/The-Vibe-Company/quivr/issues/4663)) ([bb8d566](https://github.com/The-Vibe-Company/quivr/commit/bb8d566fa1ad4d95d0682fabe6a6489a37f23107))
* **web:** clear cachedHistory on 401/403 and wire clearHistoryCache into App onUnauthorized ([#4658](https://github.com/The-Vibe-Company/quivr/issues/4658)) ([b4186fe](https://github.com/The-Vibe-Company/quivr/commit/b4186fe1114b0aa9afff8966456f23e4b39b9056))


### Performance Improvements

* **ci:** compile single-pass secret redaction regex and skip unchanged writes in verify_report.py ([#4633](https://github.com/The-Vibe-Company/quivr/issues/4633)) ([2215429](https://github.com/The-Vibe-Company/quivr/commit/221542951ec637619e380d18ad5e4b765085f828))
* **ci:** hash E5 model assets once and download missing files in parallel ([#4618](https://github.com/The-Vibe-Company/quivr/issues/4618)) ([af7bd38](https://github.com/The-Vibe-Company/quivr/commit/af7bd3838bdef38b32044cc897104a8d2b30e65f))
* **ci:** parallelize tokenizer prefetch, overlap runtime prep, and stream SHA-256 in prepare_tokenizer.py ([#4623](https://github.com/The-Vibe-Company/quivr/issues/4623)) ([aa9392c](https://github.com/The-Vibe-Company/quivr/commit/aa9392c0c2ab9c091512cab42c805b89c111a32d))
* **ci:** precompile OpenAPI route matchers and cache route resolution in api_contract.py ([#4621](https://github.com/The-Vibe-Company/quivr/issues/4621)) ([b8e2f02](https://github.com/The-Vibe-Company/quivr/commit/b8e2f02a69922cee644fc5a4b198c70c05f933b9))
* **eval:** memoize LTT bounds and sweep the conformal grid with prefix sums ([#4632](https://github.com/The-Vibe-Company/quivr/issues/4632)) ([3c374ec](https://github.com/The-Vibe-Company/quivr/commit/3c374ec3dc3e15dbafe691841d3602f379d9c30c))
* **eval:** use O(N log N) rank statistics and prefix-sum Monte-Carlo in qpp_report.py ([#4631](https://github.com/The-Vibe-Company/quivr/issues/4631)) ([1f940d3](https://github.com/The-Vibe-Company/quivr/commit/1f940d3e5c9b542874db2b5c2abf4173bd795b8e))
* **httpapi:** fast-path application/json Content-Type, pre-sized payload reads, and streaming scopeDigest in api ([#4638](https://github.com/The-Vibe-Company/quivr/issues/4638)) ([71a28e4](https://github.com/The-Vibe-Company/quivr/commit/71a28e4fc17e50b6c1ee1f92e04a90d69592a26c))
* **httpapi:** replace generic map/jsonschema reflection with single-pass strict FacetRequest decoder in facets ([#4634](https://github.com/The-Vibe-Company/quivr/issues/4634)) ([6e25347](https://github.com/The-Vibe-Company/quivr/commit/6e253474d72c8753b799020768d2ef4949337c05))
* **plugins:** batch Rust encode_batch, compact JSON stdout, and enlarged zero-copy stdio buffers in core-ingest tokenizer ([#4645](https://github.com/The-Vibe-Company/quivr/issues/4645)) ([30ac442](https://github.com/The-Vibe-Company/quivr/commit/30ac4424e97e9036a025c9c05c82b6d6792afd65))
* **plugins:** eliminate O(P*N) full-document rune copies and double SHA-256 cache-key allocs in multimodal-embed pages ([#4639](https://github.com/The-Vibe-Company/quivr/issues/4639)) ([9fc1112](https://github.com/The-Vibe-Company/quivr/commit/9fc1112158bee2a004952f78df5a992d2470aa36))
* **plugins:** eliminate per-passage byte copies, lazy batch hasher, and direct tenant-list pointer in newsroom-retrieve cache ([#4620](https://github.com/The-Vibe-Company/quivr/issues/4620)) ([9daa6ae](https://github.com/The-Vibe-Company/quivr/commit/9daa6aed563b1a6a421ad9af19eb36f3135f6a40))
* **plugins:** replace encoding/xml Token copies with RawToken namespace stack and reused property scratch in image-metadata XMP ([#4627](https://github.com/The-Vibe-Company/quivr/issues/4627)) ([cf2737c](https://github.com/The-Vibe-Company/quivr/commit/cf2737cdfe73226dd8cb29e6aad2a7904226c16e))
* **plugins:** single-pass CheckSubscriptionOutput, raw-byte details sizing, and cached user schemas in subscription ([#4635](https://github.com/The-Vibe-Company/quivr/issues/4635)) ([823fe8c](https://github.com/The-Vibe-Company/quivr/commit/823fe8c881d919162f4462263878da1d5e383840))
* **plugins:** zero-alloc ASCII RFC3339 parser, streaming metadataTokenSet, and digit fast-skip in newsroom-retrieve metadata ([#4619](https://github.com/The-Vibe-Company/quivr/issues/4619)) ([b48c041](https://github.com/The-Vibe-Company/quivr/commit/b48c041f5c803eb80e3978cce8c2e602dba744a8))
* **postgres:** pipeline Admit and Record single-delivery paths into two pgx.Batches in delivery ([#4647](https://github.com/The-Vibe-Company/quivr/issues/4647)) ([caff75e](https://github.com/The-Vibe-Company/quivr/commit/caff75e2b9ed2faecc16c53f130d5b1e50f3db62))
* **sdk-go:** zero-alloc route path matching, O(1) route lookup, and value-copy elimination in receive.go ([#4641](https://github.com/The-Vibe-Company/quivr/issues/4641)) ([5a1b47c](https://github.com/The-Vibe-Company/quivr/commit/5a1b47cfa08a2f079a3d8fb1bea4403fb7e6b514))
* **sdk-python:** cache record dict, O(N) response_problems, and single-pass _go_json_size in subscription.py ([#4642](https://github.com/The-Vibe-Company/quivr/issues/4642)) ([067eeb1](https://github.com/The-Vibe-Company/quivr/commit/067eeb1dd36726f1ca25257f90e496674a2d5d08))
* **sdk-python:** compile single-pass secret regex and fast-path keyless/non-string LogRecord fields in credential.py ([#4646](https://github.com/The-Vibe-Company/quivr/issues/4646)) ([44fc874](https://github.com/The-Vibe-Company/quivr/commit/44fc874601ead3d3e48dc88f04ee0390e0258c44))
* **signals:** bounded top-K anchor selection, hoisted language folding, and O(M) sorted event merge in signals ([#4643](https://github.com/The-Vibe-Company/quivr/issues/4643)) ([3082c53](https://github.com/The-Vibe-Company/quivr/commit/3082c53cd1f29b9b1d75096fff5c35acda5715fc))
* **telemetry:** eliminate global write-lock serialization in LoadMetrics.Begin and zero-alloc status and method normalization ([#4629](https://github.com/The-Vibe-Company/quivr/issues/4629)) ([6985b19](https://github.com/The-Vibe-Company/quivr/commit/6985b19113b55820c59012c4f32dee1a1a5cd3ea))
* **web:** cache History formatters, add SWR and visibility wake ([#4630](https://github.com/The-Vibe-Company/quivr/issues/4630)) ([c6fa440](https://github.com/The-Vibe-Company/quivr/commit/c6fa440851739c6b6389b6a218aaecce6f57f511))
* **web:** debounce sessionStorage draft writes, avoid per-keystroke Uint8Array alloc, and pause hidden polling in AddText.tsx ([#4636](https://github.com/The-Vibe-Company/quivr/issues/4636)) ([3386fbb](https://github.com/The-Vibe-Company/quivr/commit/3386fbb1467b85aa2e467d7b8d63a6d9073d7d6e))
* **web:** replace feed newestFirst ICU collation with ASCII comparator ([#4626](https://github.com/The-Vibe-Company/quivr/issues/4626)) ([27fda7c](https://github.com/The-Vibe-Company/quivr/commit/27fda7cdc3e3b4f57f32786ce53f2dc6db3b21f5))
* **web:** single-pass transcriptOf speaker indexing, cached speaker/language labels, and alloc-free clock formatting in audio.ts ([#4624](https://github.com/The-Vibe-Company/quivr/issues/4624)) ([63c9583](https://github.com/The-Vibe-Company/quivr/commit/63c958374b695fb5d9d6b71d99b004f6fcd81c89))

## [2.25.6](https://github.com/The-Vibe-Company/quivr/compare/v2.25.5...v2.25.6) (2026-12-10)


### Bug Fixes

* **web:** make audio focus-prefetch order deterministic and reset SourceLogo scratch on error ([#4605](https://github.com/The-Vibe-Company/quivr/issues/4605)) ([3294539](https://github.com/The-Vibe-Company/quivr/commit/3294539ae33295a12e8cfc48799d8c24b6c49451))


### Performance Improvements

* **bff:** use ring buffer, cached summaries, and quote-free fast path in phases.mjs ([#4599](https://github.com/The-Vibe-Company/quivr/issues/4599)) ([a19922e](https://github.com/The-Vibe-Company/quivr/commit/a19922e8ebe514d2cf04b4e64e76601bac8b7106))
* **ci:** batch git blob reads and deduplicate pglast SQL parses in migration_policy.py ([#4596](https://github.com/The-Vibe-Company/quivr/issues/4596)) ([844795a](https://github.com/The-Vibe-Company/quivr/commit/844795adb145c2d875ce4a9f1615147d3ad4af78))
* **ci:** prune skipped dirs in single os.walk and fast-path Go import scanning in plugin_boundary.py ([#4602](https://github.com/The-Vibe-Company/quivr/issues/4602)) ([eb1b7dd](https://github.com/The-Vibe-Company/quivr/commit/eb1b7dd7b0330e7f95c790fd9c6400bc8d0a9404))
* **logging:** guard regex sanitization with fast byte probes, precompile secret replacer, and avoid allocs in sensitiveKey/Handle ([#4606](https://github.com/The-Vibe-Company/quivr/issues/4606)) ([31a68bd](https://github.com/The-Vibe-Company/quivr/commit/31a68bd332adca4a80fff6356087936b4fc07826))
* **newsroom-retrieve:** index compiled genre phrases by first token and eliminate intermediate slice allocs in genre.go ([#4591](https://github.com/The-Vibe-Company/quivr/issues/4591)) ([9fffedd](https://github.com/The-Vibe-Company/quivr/commit/9fffedd565c2493a42dd0f3fe63667250549d6c4))
* **observability:** skip NormalizeQuery when record_query_text is off and eliminate slice/string churn in Key and NormalizeQuery ([#4616](https://github.com/The-Vibe-Company/quivr/issues/4616)) ([5bc6fb8](https://github.com/The-Vibe-Company/quivr/commit/5bc6fb8322196d2884dd0e4fe643a1d655a7927d))
* **plugins:** fuse clean() into a single UTF-8/whitespace pass and use SIMD bytes.IndexByte in image-metadata ([#4595](https://github.com/The-Vibe-Company/quivr/issues/4595)) ([61ee828](https://github.com/The-Vibe-Company/quivr/commit/61ee828bc114736a3b820baf67f4aaa3ff45ffb9))
* **plugins:** single-pass embed_query validation, zero-roundtrip provenance check, and struct-keyed sourceRangeIssues in ingestion ([#4612](https://github.com/The-Vibe-Company/quivr/issues/4612)) ([d08c2f0](https://github.com/The-Vibe-Company/quivr/commit/d08c2f07878327ab63e932a84a862270d94fdf5a))
* **plugins:** single-pass strict search-answer decoding, lazy error paths, and O(1) Served index in retrieval ([#4601](https://github.com/The-Vibe-Company/quivr/issues/4601)) ([ed75f0b](https://github.com/The-Vibe-Company/quivr/commit/ed75f0bb5ab5753e0dbe2e7510a9ab3f9ee943dc))
* **plugins:** validate JSON-safe extension data directly and use RWMutex for the schema cache ([#4604](https://github.com/The-Vibe-Company/quivr/issues/4604)) ([4c94053](https://github.com/The-Vibe-Company/quivr/commit/4c940533a42b19ff1fe18d63440951a80f05bb8d))
* **postgres:** pipeline Withdraw locks, lookup, record update, and durable facts into two pgx.Batches in submissions ([#4615](https://github.com/The-Vibe-Company/quivr/issues/4615)) ([31d3ab8](https://github.com/The-Vibe-Company/quivr/commit/31d3ab8e73bd79feb8c948623571d1825aa7c11a))
* **sdk-go:** avoid rune allocs and O(N^2) JSON budgeting in common metadata ([#4592](https://github.com/The-Vibe-Company/quivr/issues/4592)) ([e298e05](https://github.com/The-Vibe-Company/quivr/commit/e298e05cf5f3935e2f74db0f35dc1d2dfe674383))
* **sdk-go:** cache API feature flags, use typed response struct, and pre-size maps in retrieval.go ([#4594](https://github.com/The-Vibe-Company/quivr/issues/4594)) ([f2bb99e](https://github.com/The-Vibe-Company/quivr/commit/f2bb99ea2bd77f85ed55f8364c6890a3d41c643f))
* **sdk-go:** fast-path keyless credentials and skip redundant JSON escaping in redact.go ([#4598](https://github.com/The-Vibe-Company/quivr/issues/4598)) ([be16e38](https://github.com/The-Vibe-Company/quivr/commit/be16e3801f886dcc84961f816ce8147f6ede09e7))
* **sdk-go:** replace global compiledMu Mutex with lock-free sync.Map in schema.go ([#4611](https://github.com/The-Vibe-Company/quivr/issues/4611)) ([7f07344](https://github.com/The-Vibe-Company/quivr/commit/7f07344a3b828b2856400747082b970b195b1a59))
* **sdk-python:** cache manifest negotiation, digest and validators ([#4608](https://github.com/The-Vibe-Company/quivr/issues/4608)) ([c82b546](https://github.com/The-Vibe-Company/quivr/commit/c82b54653e70400d4a6314b696d86909c126af7f))
* **signals:** add ASCII single-pass fast path in foldText/foldTokens and stream title and lead in shingles ([#4597](https://github.com/The-Vibe-Company/quivr/issues/4597)) ([d256777](https://github.com/The-Vibe-Company/quivr/commit/d256777a1b3ed58401526dec4decb875dcc32b4b))
* **weaviate:** parallelize truncated-segment inventory probes and chunk waves in UpdateLexicalText ([#4593](https://github.com/The-Vibe-Company/quivr/issues/4593)) ([a2b6b6c](https://github.com/The-Vibe-Company/quivr/commit/a2b6b6c6934af5215fd2f369a6f3a57020adabab))
* **web:** eliminate duplicate admin fetch and coalesce stream timers ([#4600](https://github.com/The-Vibe-Company/quivr/issues/4600)) ([d766b46](https://github.com/The-Vibe-Company/quivr/commit/d766b463f835e32ed395746d5cd8a37896c408a1))
* **web:** gate 1Hz clock updates to running timelines and memoize Gantt derivation in TimelinePanel.tsx ([#4610](https://github.com/The-Vibe-Company/quivr/issues/4610)) ([acff436](https://github.com/The-Vibe-Company/quivr/commit/acff436b58ffa6c0dd29ed374ccd9fe91e27c332))
* **web:** memoize AlertForm expression derivations and AlertPreview feed stats with LRU preview cache ([#4617](https://github.com/The-Vibe-Company/quivr/issues/4617)) ([764a4a4](https://github.com/The-Vibe-Company/quivr/commit/764a4a4ad992cb73db000f1ced5f9b568f38a00d))
* **web:** overlap query image upload with data-URL preview read and stabilize drop handlers ([#4614](https://github.com/The-Vibe-Company/quivr/issues/4614)) ([f3e5afb](https://github.com/The-Vibe-Company/quivr/commit/f3e5afb848d707d61285ae6641f76c95fc6f7256))

## [2.25.5](https://github.com/The-Vibe-Company/quivr/compare/v2.25.4...v2.25.5) (2026-12-10)


### Bug Fixes

* **web:** export rememberVersion from recordCache and drop globalThis.fetch patch in RecordPage ([#4603](https://github.com/The-Vibe-Company/quivr/issues/4603)) ([25c0ee2](https://github.com/The-Vibe-Company/quivr/commit/25c0ee22654d0ce6a65a923824ca20d2473a45b7))
* **web:** guard NaN in usage binAt, restore UsageChart table accessibility, and track bars in History highlight effect ([#4577](https://github.com/The-Vibe-Company/quivr/issues/4577)) ([97a40ae](https://github.com/The-Vibe-Company/quivr/commit/97a40aee641b9ad8b0d98e74163173f9c7197e55))


### Performance Improvements

* **bff:** eliminate duplicate admin scans, overlap rollups, and cache day bounds ([#4568](https://github.com/The-Vibe-Company/quivr/issues/4568)) ([e779ddd](https://github.com/The-Vibe-Company/quivr/commit/e779ddda6f3a0d76b12a3b35729544434c461ecd))
* **ci:** hash query encoder assets once and download missing files in parallel ([#4573](https://github.com/The-Vibe-Company/quivr/issues/4573)) ([70d2e1f](https://github.com/The-Vibe-Company/quivr/commit/70d2e1f2b0886cd5dcda5e4187abf3f3f6a23bc5))
* **ci:** share Go module digests across parallel binary ensures ([#4565](https://github.com/The-Vibe-Company/quivr/issues/4565)) ([bb6b552](https://github.com/The-Vibe-Company/quivr/commit/bb6b552ba60d406126f08a96af89bcf23ee7caa9))
* **httpapi:** defer crypto/rand request ID generation until caller headers are absent and hoist method resolution in logRequest ([#4587](https://github.com/The-Vibe-Company/quivr/issues/4587)) ([9a80d07](https://github.com/The-Vibe-Company/quivr/commit/9a80d07d2647159e382e203692802e0f416fde61))
* **modal:** skip nearby scan on full L2 slices, compact JSON, cached /health ([#4572](https://github.com/The-Vibe-Company/quivr/issues/4572)) ([7a7b6a8](https://github.com/The-Vibe-Company/quivr/commit/7a7b6a8c0da776819e9cf3fad68b2e22033eab1f))
* **newsroom-retrieve:** add Jaccard cardinality bounds, early-exit intersection, and zero-concat tokenization in foldNearDuplicates ([#4590](https://github.com/The-Vibe-Company/quivr/issues/4590)) ([10a6e71](https://github.com/The-Vibe-Company/quivr/commit/10a6e71619d51ac400b7c7ca11bb4ca8f10a5ac4))
* **pagetoken:** cache derived AES-GCM AEAD per key and skip redundant expiry JSON unmarshal in Decode/Encode ([#4581](https://github.com/The-Vibe-Company/quivr/issues/4581)) ([3638608](https://github.com/The-Vibe-Company/quivr/commit/363860868076960b7ffb4317f5c61d2b7050fe8e))
* **plugins:** eliminate per-phrase json.Marshal sizing in packTimestamps and fast-path speakerID in audio-transcribe ([#4588](https://github.com/The-Vibe-Company/quivr/issues/4588)) ([5757a85](https://github.com/The-Vibe-Company/quivr/commit/5757a85467e06b5fdbf13cab00ccfd7f1b0605c8))
* **plugins:** fast-path editorial text regexes and stream extractLeadSentence without rune copies in multimodal-embed ([#4570](https://github.com/The-Vibe-Company/quivr/issues/4570)) ([132714a](https://github.com/The-Vibe-Company/quivr/commit/132714a7323feeddb050b50d2866b77d390298d5))
* **plugins:** parallelize pending sidecar media and document reads in object-storage-prefix ([#4571](https://github.com/The-Vibe-Company/quivr/issues/4571)) ([3c71317](https://github.com/The-Vibe-Company/quivr/commit/3c7131753c03da97deb0dd94f9abb7f4b7a5307c))
* **plugins:** specialize 4:2:0/4:2:2 YCbCr chroma-shared decimation and hoist orientation switch in image-metadata ([#4567](https://github.com/The-Vibe-Company/quivr/issues/4567)) ([fff8d50](https://github.com/The-Vibe-Company/quivr/commit/fff8d506fa90f9c7d1982683943a22e1719c185b))
* **postgres:** batch vector_spaces lookup and upserts in registerSpaces to cut 3N+2 RTTs to 2 ([#4586](https://github.com/The-Vibe-Company/quivr/issues/4586)) ([c09991e](https://github.com/The-Vibe-Company/quivr/commit/c09991e537d2a0cfde075825b2622b423dea9439))
* **postgres:** collapse bounded() session setup into BeginQuery and pipeline hashJoinsOnly in facets ([#4564](https://github.com/The-Vibe-Company/quivr/issues/4564)) ([0ae8ad0](https://github.com/The-Vibe-Company/quivr/commit/0ae8ad007a08da4042df4c477984d243c787046e))
* **postgres:** eliminate exclusive mutex serialization on VisibilityStore cache hits and pre-size source partitions ([#4580](https://github.com/The-Vibe-Company/quivr/issues/4580)) ([ea26d53](https://github.com/The-Vibe-Company/quivr/commit/ea26d538827d4b407ad91e4a4d7103d005e83542))
* **postgres:** pipeline evaluation resource locks, publication guard, and match candidate read into one pgx.Batch ([#4578](https://github.com/The-Vibe-Company/quivr/issues/4578)) ([dd217b3](https://github.com/The-Vibe-Company/quivr/commit/dd217b3b0320278b68d8dbb155c2642b15959cec))
* **postgres:** pipeline requirePublishedDeliveries inside deliveryGuardRows in delivery_batch ([#4576](https://github.com/The-Vibe-Company/quivr/issues/4576)) ([46257fa](https://github.com/The-Vibe-Company/quivr/commit/46257fa93954e23c4628e9a87b30739cc5f85cf4))
* **postgres:** skip redundant RELEASE SAVEPOINT on accepted audits ([#4584](https://github.com/The-Vibe-Company/quivr/issues/4584)) ([c065c52](https://github.com/The-Vibe-Company/quivr/commit/c065c52520a1e410bb14aecd3b8c149620ef9c2b))
* **sdk-python:** precompile model field specs and codec fast paths ([#4574](https://github.com/The-Vibe-Company/quivr/issues/4574)) ([52f1245](https://github.com/The-Vibe-Company/quivr/commit/52f1245ff43e596872610bda323140aa544d4ed1))
* **web:** deduplicate concurrent logo Image loads and canvas rounding per connectorId and memoize SourceLogo ([#4579](https://github.com/The-Vibe-Company/quivr/issues/4579)) ([3e10654](https://github.com/The-Vibe-Company/quivr/commit/3e10654f6c7f245adc62a9ec002ca09735bcc8ad))
* **web:** defer closed Source brute JSON.stringify, memoize derived version data, and populate recordCache in RecordPage.tsx ([#4589](https://github.com/The-Vibe-Company/quivr/issues/4589)) ([20ebda2](https://github.com/The-Vibe-Company/quivr/commit/20ebda27e5782d1fb1e5b45826328d434b7241a8))
* **web:** fuse mergePoints into one O(N) pass, pre-index plugin maps, and hoist NumberFormat in health.ts ([#4582](https://github.com/The-Vibe-Company/quivr/issues/4582)) ([8a92cfa](https://github.com/The-Vibe-Company/quivr/commit/8a92cfa9239bbc3121cc366894487c6c2440c3aa))
* **web:** hoist single hover-prefetch timer, O(1) index map, and pre-formatted row dates in WireList.tsx ([#4583](https://github.com/The-Vibe-Company/quivr/issues/4583)) ([7866bc0](https://github.com/The-Vibe-Company/quivr/commit/7866bc02da0b5d2d2b4f135cfb7db3141cea477d))
* **web:** isolate Usage blocks and pause hidden clock ([#4585](https://github.com/The-Vibe-Company/quivr/issues/4585)) ([6938b64](https://github.com/The-Vibe-Company/quivr/commit/6938b64cd04e2d3048dfd02e1e1bc7a9687fd0cd))

## [2.25.4](https://github.com/The-Vibe-Company/quivr/compare/v2.25.3...v2.25.4) (2026-12-10)


### Bug Fixes

* **plugins:** coalesce concurrent 401 OAuth token renewals in m365-mail ([#4544](https://github.com/The-Vibe-Company/quivr/issues/4544)) ([6d4b854](https://github.com/The-Vibe-Company/quivr/commit/6d4b85492f7fcfe35618c310e6a4839dd1ce9d2b))


### Performance Improvements

* **bff:** cache sorted feed snapshots, replace localeCompare with ASCII compare, and remove queue.shift in feed.mjs ([#4559](https://github.com/The-Vibe-Company/quivr/issues/4559)) ([e430d36](https://github.com/The-Vibe-Company/quivr/commit/e430d365cd34b982adc784e0f3921ce175345342))
* **bff:** coalesce record reads, cache blob metadata, and use cursor queues in explore.mjs ([#4557](https://github.com/The-Vibe-Company/quivr/issues/4557)) ([dc073bf](https://github.com/The-Vibe-Company/quivr/commit/dc073bfadc2500aad3a799d758b348dea37fb171))
* **bff:** lazily fold words once with first-word index in alerts.mjs excerpt() and coalesce queryVersion reads ([#4546](https://github.com/The-Vibe-Company/quivr/issues/4546)) ([b2602e3](https://github.com/The-Vibe-Company/quivr/commit/b2602e37c463e88ed0bc07a007c32369deab1d24))
* **ci:** hash denylist candidates inside worker processes and eliminate repo-text IPC snapshots ([#4548](https://github.com/The-Vibe-Company/quivr/issues/4548)) ([25d1156](https://github.com/The-Vibe-Company/quivr/commit/25d1156c332ba68a7aea4f7c26a0bb09fea8c80d))
* **ci:** overlap quivr-search build and Playwright checks with stack.up() ([#4554](https://github.com/The-Vibe-Company/quivr/issues/4554)) ([21f579f](https://github.com/The-Vibe-Company/quivr/commit/21f579f96b8d91fd3212b030a68e784602ee34e5))
* **content:** eliminate float64 casts in putVector/getVector and pre-size maps in CheckCoverage ([#4553](https://github.com/The-Vibe-Company/quivr/issues/4553)) ([e87d5d1](https://github.com/The-Vibe-Company/quivr/commit/e87d5d1031370b3f0379a47980d416faf05eb3ad))
* **cpu-encoder:** pass packed float32 bytes on base64 query responses and cache static health JSON ([#4551](https://github.com/The-Vibe-Company/quivr/issues/4551)) ([86993f8](https://github.com/The-Vibe-Company/quivr/commit/86993f80eea166fb0cf8645aad263eb3d3a09c27))
* **docker:** add BuildKit module and build caches and strip binary in SeaweedFS and autoscaler Dockerfiles ([#4545](https://github.com/The-Vibe-Company/quivr/issues/4545)) ([39859d1](https://github.com/The-Vibe-Company/quivr/commit/39859d14a6052368e3cbc1b6c360668da06c7f35))
* **modal:** eliminate redundant per-alert article tokenization in H100 /v1/classify ([#4550](https://github.com/The-Vibe-Company/quivr/issues/4550)) ([a4e2ccf](https://github.com/The-Vibe-Company/quivr/commit/a4e2ccf1035b97e7ddd94c7bfff4072a5582c3cf))
* **modal:** overlap diarization with vLLM transcription and move mel extraction off GPU lock ([#4547](https://github.com/The-Vibe-Company/quivr/issues/4547)) ([7631303](https://github.com/The-Vibe-Company/quivr/commit/7631303ac098ca9454d96da6027b92df5c0b48f0))
* **plugins:** cache compiled configuration JSON schemas in ValidateConfiguration ([#4538](https://github.com/The-Vibe-Company/quivr/issues/4538)) ([00d90fd](https://github.com/The-Vibe-Company/quivr/commit/00d90fdaeee5c7a109c6ef31101e090ea245935e))
* **plugins:** lazily build WordIndex, cache Article.value, and pool Jev client in alerts ([#4555](https://github.com/The-Vibe-Company/quivr/issues/4555)) ([6e59d18](https://github.com/The-Vibe-Company/quivr/commit/6e59d186391c3c3909acdde108bb59617f0efbba))
* **plugins:** replace per-segment strings.NewReplacer and pre-size paragraphText in multimodal-embed packing ([#4543](https://github.com/The-Vibe-Company/quivr/issues/4543)) ([ab21021](https://github.com/The-Vibe-Company/quivr/commit/ab21021893a91bf69b6dd6f561d93fe7474889cb))
* **postgres:** collapse SaveProjectionMetadataBatch writability check and upsert into one CTE batch ([#4563](https://github.com/The-Vibe-Company/quivr/issues/4563)) ([d2ed2bf](https://github.com/The-Vibe-Company/quivr/commit/d2ed2bf9908ca2e2390b61c25d4d9b0ab8381311))
* **postgres:** merge EmbeddingGroup reads into one query and decode slim derivation fields ([#4541](https://github.com/The-Vibe-Company/quivr/issues/4541)) ([5644273](https://github.com/The-Vibe-Company/quivr/commit/5644273ccadcf347152bff8e66b176cf9ba1f42b))
* **processing:** prefetch page-0 status for fresh versions and skip redundant vector JSON unmarshal in ingestion pages ([#4558](https://github.com/The-Vibe-Company/quivr/issues/4558)) ([2d392bc](https://github.com/The-Vibe-Company/quivr/commit/2d392bcc2dc3a5df585cc40287cfef41e1f82acf))
* **sdk-python:** cache parsed signing key ring and use C-backed regex in base64url verification ([#4549](https://github.com/The-Vibe-Company/quivr/issues/4549)) ([c4c3fc5](https://github.com/The-Vibe-Company/quivr/commit/c4c3fc5059d1def415c42348431da0392c33c099))
* **sdk-python:** drop JSON round-trip in storage_encoded ([#4556](https://github.com/The-Vibe-Company/quivr/issues/4556)) ([671c201](https://github.com/The-Vibe-Company/quivr/commit/671c2011cabf62c13bc88e430424ef925d566528))
* **weaviate:** precompute compactDisplayPayload per document and eliminate per-search allocs in display_payload ([#4562](https://github.com/The-Vibe-Company/quivr/issues/4562)) ([c905656](https://github.com/The-Vibe-Company/quivr/commit/c9056562927027349cad3f04d7bfea90f1ba510f))
* **web:** fuse alertStats into a single pass without ISO round-trips and hoist Intl formatters in images.ts and Plugins.tsx ([#4566](https://github.com/The-Vibe-Company/quivr/issues/4566)) ([e53d0aa](https://github.com/The-Vibe-Company/quivr/commit/e53d0aab4020ff5e92a669d87ae30bafd450c592))
* **web:** memoize Columns chart and use O(1) bin indexing ([#4560](https://github.com/The-Vibe-Company/quivr/issues/4560)) ([c5e187a](https://github.com/The-Vibe-Company/quivr/commit/c5e187a32cd05c09054928fdef3522fc7b9f6598))
* **web:** move read-only access and pages Playwright specs to parallel isolated project ([#4542](https://github.com/The-Vibe-Company/quivr/issues/4542)) ([63ee99d](https://github.com/The-Vibe-Company/quivr/commit/63ee99d28c46e804e869d13ac2477bb71315f037))
* **web:** pause hidden-tab polling in useNumbers and useDayCounts, memoize useLiveSince, and eliminate per-row Date allocs in moments.ts ([#4561](https://github.com/The-Vibe-Company/quivr/issues/4561)) ([a63fd05](https://github.com/The-Vibe-Company/quivr/commit/a63fd05e4dff8ebccd336c374a9330096141bf6a))

## [2.25.3](https://github.com/The-Vibe-Company/quivr/compare/v2.25.2...v2.25.3) (2026-12-10)


### Bug Fixes

* **plugins:** make TestEmbedRegionsReturnsSequentialError deterministic under parallel region dispatch ([#4527](https://github.com/The-Vibe-Company/quivr/issues/4527)) ([36855e6](https://github.com/The-Vibe-Company/quivr/commit/36855e6a0f57c4bac1523c4fdc092bf4f2d007f8))
* **web:** detach shared adminStats AbortSignal, add post-401 epoch guard, and check Bottlenecks 1h window ([#4534](https://github.com/The-Vibe-Company/quivr/issues/4534)) ([eb0d295](https://github.com/The-Vibe-Company/quivr/commit/eb0d2952e3f905d91e82cb22e2f2d8976b840980))


### Performance Improvements

* **bff:** bypass Web stream conversion on JSON upstream calls, fast-path Accept-Encoding, and cache compressed GET JSON ([#4524](https://github.com/The-Vibe-Company/quivr/issues/4524)) ([309ff5a](https://github.com/The-Vibe-Company/quivr/commit/309ff5a222a38878fbf1fcfc2ffb25f005cb5875))
* **bff:** linearize alert arrival counts, coalesce topicsOf, and remove queue.shift in catalog.mjs ([#4531](https://github.com/The-Vibe-Company/quivr/issues/4531)) ([23b4775](https://github.com/The-Vibe-Company/quivr/commit/23b4775e164b9d282d85cc459e30002cc816b98d))
* **bff:** parallelize multi-corpus page hydration, cache merged topics, and hoist SSE serialization in views.mjs ([#4535](https://github.com/The-Vibe-Company/quivr/issues/4535)) ([300ce8f](https://github.com/The-Vibe-Company/quivr/commit/300ce8fd98a5ebc5838be903cc83affd79d58067))
* **ci:** parallelize Go plugin module downloads, tests, and certification in plugin_sdk_go.sh ([#4518](https://github.com/The-Vibe-Company/quivr/issues/4518)) ([a421a9a](https://github.com/The-Vibe-Company/quivr/commit/a421a9a84759a2319e4ade4b8a823c10cc4c6c7a))
* **ci:** parallelize multi-module Go prefetch and verification in ([3ebfd14](https://github.com/The-Vibe-Company/quivr/commit/3ebfd14192367293d7c9bebd42b36315951df1a6))
* **ci:** parallelize multi-module Go prefetch and verification in prepare_release_go.sh ([#4532](https://github.com/The-Vibe-Company/quivr/issues/4532)) ([3ebfd14](https://github.com/The-Vibe-Company/quivr/commit/3ebfd14192367293d7c9bebd42b36315951df1a6))
* **ci:** reuse cached quivr binary, batch editable installs, and parallelize plugin checks in plugin_sdk.sh ([#4522](https://github.com/The-Vibe-Company/quivr/issues/4522)) ([a89775a](https://github.com/The-Vibe-Company/quivr/commit/a89775a1f1fa10425761d7466d6870ee7ce852e9))
* **content:** eliminate full-manifest JSON round trips in ProjectionText, ItemText, and ProjectionMetadata ([#4511](https://github.com/The-Vibe-Company/quivr/issues/4511)) ([cefb8dd](https://github.com/The-Vibe-Company/quivr/commit/cefb8dd79e57d1f4b39d0ed9156ef58724cbbc30))
* **modal:** replace deepcopy KV prefix expansion with stride-0 views and pinned async H2D transfers in reranker ([#4512](https://github.com/The-Vibe-Company/quivr/issues/4512)) ([d41802c](https://github.com/The-Vibe-Company/quivr/commit/d41802cb30fbc313e6217378f2af0effbb074b8a))
* **monitoring:** cancel sibling preview goroutines on first evaluator error and bound worker pool ([#4509](https://github.com/The-Vibe-Company/quivr/issues/4509)) ([ca21b79](https://github.com/The-Vibe-Company/quivr/commit/ca21b799fdfb3c0c58d779a01124de73b7492c85))
* **monitoring:** overlap article loading with ClaimRelated and hash QueryVectors without float JSON formatting ([#4523](https://github.com/The-Vibe-Company/quivr/issues/4523)) ([c399c7a](https://github.com/The-Vibe-Company/quivr/commit/c399c7af389b1cfedf691b0fea3b563e7170ee99))
* **plugins:** defer described alert state construction past Stage-1 vector gate and linearize text budgeting ([#4525](https://github.com/The-Vibe-Company/quivr/issues/4525)) ([5703ea7](https://github.com/The-Vibe-Company/quivr/commit/5703ea792e850cb0194cb3317095a197ce58a7c8))
* **plugins:** fast-path ASCII frenchLightStem and fuse non-ASCII folding in newsroom-retrieve ([#4530](https://github.com/The-Vibe-Company/quivr/issues/4530)) ([46ffcdc](https://github.com/The-Vibe-Company/quivr/commit/46ffcdcbf18157f0182dfbfb1f50be2aa5100611))
* **postgres:** collapse SubscriptionEmbeddings into one snapshot-consistent CTE query ([#4519](https://github.com/The-Vibe-Company/quivr/issues/4519)) ([655a395](https://github.com/The-Vibe-Company/quivr/commit/655a3956f0884043664b5bd679cbe730dc960270))
* **postgres:** pipeline RecordCount timeout setup and CorpusStats histogram/source reads ([#4540](https://github.com/The-Vibe-Company/quivr/issues/4540)) ([4d19926](https://github.com/The-Vibe-Company/quivr/commit/4d1992616a770c935db04ffd50017dac9a9e8c9d))
* **sdk-python:** linearize System One request batching from O(N^2) to O(N) ([#4520](https://github.com/The-Vibe-Company/quivr/issues/4520)) ([ca29e36](https://github.com/The-Vibe-Company/quivr/commit/ca29e367425732af8a7fbb2d93783991f4447c66))
* **weaviate:** cache metadata property names and eliminate json.Marshal in sameMetadata ([#4533](https://github.com/The-Vibe-Company/quivr/issues/4533)) ([6762d58](https://github.com/The-Vibe-Company/quivr/commit/6762d588b25232d27783a1b83a0c5ec1ab719bd5))
* **weaviate:** overlap catalog legacy-item probe with schema and visibility reads ([#4513](https://github.com/The-Vibe-Company/quivr/issues/4513)) ([5ddce66](https://github.com/The-Vibe-Company/quivr/commit/5ddce6677bf8a341643cd0f12b53aa175f234954))
* **web:** cache Intl formatters in explore.ts and eliminate pointer-move reflows and O(N) scans in Timeline.tsx ([#4529](https://github.com/The-Vibe-Company/quivr/issues/4529)) ([71df321](https://github.com/The-Vibe-Company/quivr/commit/71df3211890eaadc0dcfd849f755dafb8abfe907))
* **web:** defer hidden 366-row History table and isolate DayColumns hover ([#4537](https://github.com/The-Vibe-Company/quivr/issues/4537)) ([f3806f1](https://github.com/The-Vibe-Company/quivr/commit/f3806f1dfbfaa21875a41476f01623e273f23adb))
* **web:** eliminate alert-sort waste on SSE updates in App.tsx with dedicated unread catch counter ([#4528](https://github.com/The-Vibe-Company/quivr/issues/4528)) ([f1f156e](https://github.com/The-Vibe-Company/quivr/commit/f1f156e2662a677b2e04aac394d2adee7ebfc9fb))
* **web:** skip redundant daily/hourly scans and memoize SideColumn in Feed ([#4536](https://github.com/The-Vibe-Company/quivr/issues/4536)) ([80204c7](https://github.com/The-Vibe-Company/quivr/commit/80204c7e1853667ef3729c9baf6ac548540f02a5))

## [2.25.2](https://github.com/The-Vibe-Company/quivr/compare/v2.25.1...v2.25.2) (2026-12-10)


### Bug Fixes

* **bff:** settle get() promise on mid-body HTTP timeout in feeds.mjs ([#4517](https://github.com/The-Vibe-Company/quivr/issues/4517)) ([6e0922e](https://github.com/The-Vibe-Company/quivr/commit/6e0922e203d71564ba10a8533b6a8d70064c2315))
* **explorer:** import PhotoGrid eagerly to eliminate Suspense skeleton waterfall on Images view ([#4508](https://github.com/The-Vibe-Company/quivr/issues/4508)) ([cc24847](https://github.com/The-Vibe-Company/quivr/commit/cc248470563c865c531b9baac05180b0a1958b45))
* **web:** fix RecordPage version-fetch cancellation loop and pass AbortSignal ([#4507](https://github.com/The-Vibe-Company/quivr/issues/4507)) ([d521288](https://github.com/The-Vibe-Company/quivr/commit/d5212883cfca71e24edd82c9f790bd0c67e4a483))


### Performance Improvements

* **bff:** probe logo icon candidates in bounded parallel waves and skip UTF-8 decode on binary images ([#4510](https://github.com/The-Vibe-Company/quivr/issues/4510)) ([99810d6](https://github.com/The-Vibe-Company/quivr/commit/99810d6ccf9a063c9d9f66729a5e9a71c258f68e))
* **content:** eliminate zero-row allocation, reflect.DeepEqual, and float64 casts in DecodeEmbeddingFile ([#4496](https://github.com/The-Vibe-Company/quivr/issues/4496)) ([eb3883d](https://github.com/The-Vibe-Company/quivr/commit/eb3883d5377373de837f4814c6ce248e88c2891a))
* **content:** prefetch multi-source packed blobs and verify UTF-8 rune boundaries in cutPackedRange ([#4515](https://github.com/The-Vibe-Company/quivr/issues/4515)) ([dbd6aff](https://github.com/The-Vibe-Company/quivr/commit/dbd6affdc140209cb5f794042e033b706ed073b5))
* **content:** use byte-range reads for packed text blobs during canonical hydration ([#4492](https://github.com/The-Vibe-Company/quivr/issues/4492)) ([3d6474a](https://github.com/The-Vibe-Company/quivr/commit/3d6474a227d634f26f131bd930bc3030dcb06a5b))
* **httpapi:** eliminate double JSON parse and schema reflection in catalog metadata filter parsing ([#4502](https://github.com/The-Vibe-Company/quivr/issues/4502)) ([0a6759a](https://github.com/The-Vibe-Company/quivr/commit/0a6759aa32ee6b149cc6e8a8e2e00439e0c7d7a4))
* **keywords:** eliminate rune-to-string allocs in frenchLightStem and add ASCII fold fast path ([#4485](https://github.com/The-Vibe-Company/quivr/issues/4485)) ([1e7801d](https://github.com/The-Vibe-Company/quivr/commit/1e7801d721520eb79b314177a5f857b22f0afa77))
* **plugins:** configure ONNX CPU thread budget, bounded spinning, and vectorized softmax in alerts title_nli ([#4493](https://github.com/The-Vibe-Company/quivr/issues/4493)) ([d0e1752](https://github.com/The-Vibe-Company/quivr/commit/d0e1752a18bc25bd8003e815e439b8c16bbda9a0))
* **plugins:** fast-path ASCII folding, cache query term tokenization, and rare-term phrase scan in alerts ([#4498](https://github.com/The-Vibe-Company/quivr/issues/4498)) ([a7d7c9c](https://github.com/The-Vibe-Company/quivr/commit/a7d7c9cc0fb3e07d04197691218f844a903290bf))
* **plugins:** parallelize per-message Graph hydration and pool HTTP in m365-mail ([#4488](https://github.com/The-Vibe-Company/quivr/issues/4488)) ([d8b9729](https://github.com/The-Vibe-Company/quivr/commit/d8b9729fe77610167872a4113109032b458eb9ce))
* **plugins:** pool S3 client, cache ZIP directory ranges, and size member buffers in object-storage-archive ([#4481](https://github.com/The-Vibe-Company/quivr/issues/4481)) ([aa0ea26](https://github.com/The-Vibe-Company/quivr/commit/aa0ea26a84e657703438b63fa9fbaa3b28d990ab))
* **plugins:** reuse SystemOne HTTP client, O(N) overlap dedupe, and batch/binary-search trim in jev-rerank ([#4497](https://github.com/The-Vibe-Company/quivr/issues/4497)) ([e7aea91](https://github.com/The-Vibe-Company/quivr/commit/e7aea91738dd801cf22d229fe14f85f0503905e3))
* **plugins:** stream aspect tokens in lexical_coverage without full evidence string concatenation ([#4503](https://github.com/The-Vibe-Company/quivr/issues/4503)) ([cf8782a](https://github.com/The-Vibe-Company/quivr/commit/cf8782a26af6e4c99ac04d605e4b70cccd18fa97))
* **postgres:** batch ClaimPurges collection and version-route lookups ([#4483](https://github.com/The-Vibe-Company/quivr/issues/4483)) ([4c2cfc9](https://github.com/The-Vibe-Company/quivr/commit/4c2cfc99bfc6a9fe6cab4b3bfd23d5aab4b343ea))
* **postgres:** batch concurrent index inspection into one pg_class query on startup ([#4505](https://github.com/The-Vibe-Company/quivr/issues/4505)) ([58bcca4](https://github.com/The-Vibe-Company/quivr/commit/58bcca46b78ae7837175732d68f7bb0e4b4fdad3))
* **postgres:** batch queue metric bootstrap page reads and cursor updates via pgx.Batch and UNNEST ([#4499](https://github.com/The-Vibe-Company/quivr/issues/4499)) ([1ce0d98](https://github.com/The-Vibe-Company/quivr/commit/1ce0d98643a2d3957f4c8f6b7c58d5b48e0d84a0))
* **postgres:** coalesce rebuild validation preamble queries per page ([#4504](https://github.com/The-Vibe-Company/quivr/issues/4504)) ([63752bc](https://github.com/The-Vibe-Company/quivr/commit/63752bc5c8d66fd8389d433dfb3d4a5c46628396))
* **postgres:** guard compact coverage upserts with IS DISTINCT FROM and popcount merges ([#4489](https://github.com/The-Vibe-Company/quivr/issues/4489)) ([a08e0b6](https://github.com/The-Vibe-Company/quivr/commit/a08e0b691a63fbbb936c7f2476aa7a05497f69cc))
* **postgres:** verify multi-range passages inline in hotHydrate, decouple missing leads, and skip redundant TOAST seeks ([#4516](https://github.com/The-Vibe-Company/quivr/issues/4516)) ([f244a08](https://github.com/The-Vibe-Company/quivr/commit/f244a08b2eafd6672ae21709820e19c74bc089d6))
* **processing:** parallelize synthetic query encoding and index synonym rules ([#4486](https://github.com/The-Vibe-Company/quivr/issues/4486)) ([8f22f7d](https://github.com/The-Vibe-Company/quivr/commit/8f22f7d098d93184a939784665c2b3f568951dc3))
* **temporal:** parallelize connector, evaluation, and serving-projection workflow dispatch ([#4501](https://github.com/The-Vibe-Company/quivr/issues/4501)) ([d7c3812](https://github.com/The-Vibe-Company/quivr/commit/d7c381295e457c2c5363ffc03b956fa4bfda7c1f))
* **weaviate:** attach passageText and versionId display copies on sparse lexical hits ([#4494](https://github.com/The-Vibe-Company/quivr/issues/4494)) ([923ed32](https://github.com/The-Vibe-Company/quivr/commit/923ed32bac3cbb6343d1fade678a93fb66be64cb))
* **weaviate:** replace lock-held reflect.DeepEqual with structural equality in publish_coalesce ([#4506](https://github.com/The-Vibe-Company/quivr/issues/4506)) ([4a135b0](https://github.com/The-Vibe-Company/quivr/commit/4a135b027591b27a4f04a88a360d08f554c3802d))
* **web:** deduplicate useAdminStats polling with SWR in Bottlenecks and fix midnight-UTC flake ([#4500](https://github.com/The-Vibe-Company/quivr/issues/4500)) ([edf3bcf](https://github.com/The-Vibe-Company/quivr/commit/edf3bcf455570d4bd762e608514afa03bd4bb876))

## [2.25.1](https://github.com/The-Vibe-Company/quivr/compare/v2.25.0...v2.25.1) (2026-12-09)


### Bug Fixes

* **alerts:** unclip score tooltip on hover/focus and stabilize memoized row callbacks ([#4484](https://github.com/The-Vibe-Company/quivr/issues/4484)) ([191755c](https://github.com/The-Vibe-Company/quivr/commit/191755c64c884a458f3186a726cd2e2df48ae491))
* **ci:** serialize concurrent stack state mutations and write state.json atomically ([#4457](https://github.com/The-Vibe-Company/quivr/issues/4457)) ([7dfeb3c](https://github.com/The-Vibe-Company/quivr/commit/7dfeb3c0d6fc4a796553d45a8cf4479cb5a4dd3e))


### Performance Improvements

* **admin:** isolate flow clock, dedupe plugin polling, and add tablist keys ([#4469](https://github.com/The-Vibe-Company/quivr/issues/4469)) ([74e234b](https://github.com/The-Vibe-Company/quivr/commit/74e234bfba25a754f4db44ba484eacda851e308e))
* **alerts:** stabilize keydown listener, memoize rows, and add reduced-motion CSS ([#4471](https://github.com/The-Vibe-Company/quivr/issues/4471)) ([e5c123f](https://github.com/The-Vibe-Company/quivr/commit/e5c123f554e7929bec481142f0394680059defc6))
* **bff:** fuse feedStats into one pass and linearize topics folding ([#4467](https://github.com/The-Vibe-Company/quivr/issues/4467)) ([9c5ac47](https://github.com/The-Vibe-Company/quivr/commit/9c5ac479944af210d37668ffaedcb5d2407ff991))
* **connectors:** share refcounted pollGate, abort on page-stop, and batch receipt checks ([#4456](https://github.com/The-Vibe-Company/quivr/issues/4456)) ([347cfaa](https://github.com/The-Vibe-Company/quivr/commit/347cfaac484e8eba03accd98afaf749bf38e6037))
* **docker:** add BuildKit caches and strip bloat in embeddings and release Dockerfiles ([#4480](https://github.com/The-Vibe-Company/quivr/issues/4480)) ([a98364b](https://github.com/The-Vibe-Company/quivr/commit/a98364b57035a2f77f5ec93fb77b1b63ae119841))
* **docker:** add BuildKit caches, strip runtime bloat, and isolate Go copies in core.Dockerfile ([#4461](https://github.com/The-Vibe-Company/quivr/issues/4461)) ([9d7e49b](https://github.com/The-Vibe-Company/quivr/commit/9d7e49b75578042016872bfa8c88b1a29ff95839))
* **docker:** strip npm, corepack, and headers from web runtime with npm cache mount ([#4460](https://github.com/The-Vibe-Company/quivr/issues/4460)) ([a7833ea](https://github.com/The-Vibe-Company/quivr/commit/a7833ea4c623e4009a79381b412ebf3e14931de2))
* **explorer:** reset stale preview state, map corpora O(1), and lazy-split PhotoGrid ([#4470](https://github.com/The-Vibe-Company/quivr/issues/4470)) ([e108665](https://github.com/The-Vibe-Company/quivr/commit/e10866574418fce8f75cf004a5997664401de1b2))
* **modal:** share Qwen3 funnel tokenizer, optimize Stage-2 planning, and add M=20 preset ([#4458](https://github.com/The-Vibe-Company/quivr/issues/4458)) ([5fcd880](https://github.com/The-Vibe-Company/quivr/commit/5fcd880b49734dd302728c691a008c3e29c2ae3b))
* **modal:** tune vLLM memory utilization, pool localhost HTTP, and batch diarization sync ([#4459](https://github.com/The-Vibe-Company/quivr/issues/4459)) ([599dfaf](https://github.com/The-Vibe-Company/quivr/commit/599dfaf35800e5d9a27de34f7dd648bb44ad0d47))
* **plugins:** batch cache locks, coalesce reranks, and fast-path truncation in http-rerank ([#4468](https://github.com/The-Vibe-Company/quivr/issues/4468)) ([c6feca8](https://github.com/The-Vibe-Company/quivr/commit/c6feca83a7a4bcca078f7e06b1b7d469020d1220))
* **plugins:** guard PDF size, early-stop extraction, and improve title and line-break quality ([#4455](https://github.com/The-Vibe-Company/quivr/issues/4455)) ([2752c76](https://github.com/The-Vibe-Company/quivr/commit/2752c76f213e50055e309e675f7339dff48256a4))
* **plugins:** linearize newsml-g2 budgeting and vectorize alerts ([cb91afb](https://github.com/The-Vibe-Company/quivr/commit/cb91afb1c7357d192daea1038fced96e8c6f0818))
* **plugins:** linearize newsml-g2 budgeting and vectorize alerts normalization with math.sumprod ([#4478](https://github.com/The-Vibe-Company/quivr/issues/4478)) ([cb91afb](https://github.com/The-Vibe-Company/quivr/commit/cb91afb1c7357d192daea1038fced96e8c6f0818))
* **plugins:** optimize crossmodal-image ingestion and newsroom-retrieve entity gate ([#4479](https://github.com/The-Vibe-Company/quivr/issues/4479)) ([d3ef2da](https://github.com/The-Vibe-Company/quivr/commit/d3ef2dadeca37e8f0df39a54a62b7e0ed97f340e))
* **postgres:** batch evaluation retirement, ingestion promotion, and observability rollups ([#4477](https://github.com/The-Vibe-Company/quivr/issues/4477)) ([d379d28](https://github.com/The-Vibe-Company/quivr/commit/d379d28f98f65c7b948c2cd638a90fbeb3624273))
* **postgres:** cache planIngestionRouting and UNNEST routing_generation_settings ([#4473](https://github.com/The-Vibe-Company/quivr/issues/4473)) ([220d871](https://github.com/The-Vibe-Company/quivr/commit/220d871d9bcbbbc6540d156e822e7bc0c2057b73))
* **postgres:** fold SaveIngestionPage CTE and UNNEST connector push and replay ([#4476](https://github.com/The-Vibe-Company/quivr/issues/4476)) ([b0d5052](https://github.com/The-Vibe-Company/quivr/commit/b0d5052ed1b2078cbd54ab5bb9e8e89eaf9f30b2)), closes [#34176](https://github.com/The-Vibe-Company/quivr/issues/34176)
* **postgres:** skip redundant SELECT and blob read on first-write SaveNormalized ([#4462](https://github.com/The-Vibe-Company/quivr/issues/4462)) ([e8e8680](https://github.com/The-Vibe-Company/quivr/commit/e8e86805e8e3c5ff1c89131ad0072f886e203181))
* **postgres:** UNNEST evaluation intent fan-out in dispatchStep ([#4464](https://github.com/The-Vibe-Company/quivr/issues/4464)) ([f734be3](https://github.com/The-Vibe-Company/quivr/commit/f734be3c7f7899346fe212fda45cdc29559b929a))
* **sources:** lazy-split connector dialogs, abort retry polls, and memoize SourceCard ([#4472](https://github.com/The-Vibe-Company/quivr/issues/4472)) ([6ebaabf](https://github.com/The-Vibe-Company/quivr/commit/6ebaabf5ce4320c2a5c424271a564fc22fa08679))
* **web:** coalesce SSE arrival sorts and accelerate diffWords with Myers diff ([#4475](https://github.com/The-Vibe-Company/quivr/issues/4475)) ([35f543b](https://github.com/The-Vibe-Company/quivr/commit/35f543bc5c26d336b1021fd3a4d14786d940a49d))
* **web:** inline shell icons, scope ChartTip observer, and cache Highlight RegExp ([#4474](https://github.com/The-Vibe-Company/quivr/issues/4474)) ([2d2e825](https://github.com/The-Vibe-Company/quivr/commit/2d2e825505147b4f5fbb6e749563f954b79418fd))

## [2.25.0](https://github.com/The-Vibe-Company/quivr/compare/v2.24.2...v2.25.0) (2026-12-09)


### Features

* **audio:** break transcript paragraphs on speaker turns and pause gaps ([#4443](https://github.com/The-Vibe-Company/quivr/issues/4443)) ([df19f8e](https://github.com/The-Vibe-Company/quivr/commit/df19f8eb1f48c0a9ac22df83352faf9532b8f92c))


### Bug Fixes

* **bff:** decouple cachedImageTotal abort and parallelize capped warmCaptions ([#4440](https://github.com/The-Vibe-Company/quivr/issues/4440)) ([5222fcb](https://github.com/The-Vibe-Company/quivr/commit/5222fcbad0f8e55e74fc04669463251848f17a22))
* **bff:** harden admin and alerts handlers and eliminate sequential fan-out ([#4452](https://github.com/The-Vibe-Company/quivr/issues/4452)) ([384a444](https://github.com/The-Vibe-Company/quivr/commit/384a444c6201b57c5002b16d575dc8193b4aacbc))


### Performance Improvements

* **backfill:** batch derivation prefetch, covered embeddings, and lexical publish ([#4447](https://github.com/The-Vibe-Company/quivr/issues/4447)) ([cea6bbb](https://github.com/The-Vibe-Company/quivr/commit/cea6bbbf3380e5573c2ee8339ca94bdcc2dc2a9f))
* **bff:** batch catalog title reads, list sparse days once, O(N) feed eviction ([#4432](https://github.com/The-Vibe-Company/quivr/issues/4432)) ([48b910d](https://github.com/The-Vibe-Company/quivr/commit/48b910de01afbcdeec953709c61bfd0a91821743))
* **bff:** batch listApart merge reads in one lookup and cache the ?modality= fallback ([#4430](https://github.com/The-Vibe-Company/quivr/issues/4430)) ([ee08d52](https://github.com/The-Vibe-Company/quivr/commit/ee08d52c351c193c3faa323ce77752417b2caf62))
* **bff:** deduplicate thumbnails, cache connector kinds, and share catalog reads ([#4450](https://github.com/The-Vibe-Company/quivr/issues/4450)) ([fae351f](https://github.com/The-Vibe-Company/quivr/commit/fae351fa4d0f3907511a10f06f991e9e75a24768))
* **ci:** catalog each image once and overlap batch scans ([#4429](https://github.com/The-Vibe-Company/quivr/issues/4429)) ([16e4198](https://github.com/The-Vibe-Company/quivr/commit/16e41980842ded29811c090072c0f0ca7a0b67a0))
* **ci:** overlap stack startup and retry Compose pulls ([#4433](https://github.com/The-Vibe-Company/quivr/issues/4433)) ([0465552](https://github.com/The-Vibe-Company/quivr/commit/0465552c66c040b8d40eca81ec01a1f7170ea8d0))
* **ci:** shorten verification setup and parallelize Go scans ([#4431](https://github.com/The-Vibe-Company/quivr/issues/4431)) ([64d10a7](https://github.com/The-Vibe-Company/quivr/commit/64d10a79d62cd905c9a40f2c4cb4dc82b53a763f))
* **ingestion:** batch first-revision acceptance ([#4439](https://github.com/The-Vibe-Company/quivr/issues/4439)) ([9622265](https://github.com/The-Vibe-Company/quivr/commit/962226533eb2798de50321533cd352999059230f))
* **modal:** add opt-in torch.compile and Inductor cache for EmbeddingGemma-2 ([#4441](https://github.com/The-Vibe-Company/quivr/issues/4441)) ([334fd42](https://github.com/The-Vibe-Company/quivr/commit/334fd42c285ecf82ceedd632d7bdabd8bb2c9ef5))
* **plugins:** cache engine signing key rings ([#4437](https://github.com/The-Vibe-Company/quivr/issues/4437)) ([7d3040e](https://github.com/The-Vibe-Company/quivr/commit/7d3040e889ecefa3c4cd3538b4041b68c7d741c6))
* **plugins:** encode requests once and batch blob lookups ([#4438](https://github.com/The-Vibe-Company/quivr/issues/4438)) ([e250aac](https://github.com/The-Vibe-Company/quivr/commit/e250aace65e5f92f3e90b5b5db377baf0c26fb9a))
* **plugins:** parallelize S3 GetObject and reuse storage client in object-storage-prefix ([#4451](https://github.com/The-Vibe-Company/quivr/issues/4451)) ([0c801dd](https://github.com/The-Vibe-Company/quivr/commit/0c801dd4abf93e99ff5916fc64422098d68d02e3))
* **plugins:** parallelize striped Catmull-Rom downscaling in image-metadata ([#4448](https://github.com/The-Vibe-Company/quivr/issues/4448)) ([5312ae1](https://github.com/The-Vibe-Company/quivr/commit/5312ae1a27b001d3719837abd73a093366eafdfd))
* **plugins:** pool HTTP client, cache info, and linearize core-ingest windowing ([#4442](https://github.com/The-Vibe-Company/quivr/issues/4442)) ([828d0fa](https://github.com/The-Vibe-Company/quivr/commit/828d0fab5807a5f40b2c00369cd5f2cc95f946a3))
* **postgres:** batch routing scan, recovery, and serving projection queries ([#4449](https://github.com/The-Vibe-Company/quivr/issues/4449)) ([273a4de](https://github.com/The-Vibe-Company/quivr/commit/273a4de84c84763c7a917bf9c8838fd4413648b1))
* **sdk-go:** cache schemas and signing rings, decode once, and pool blob reads ([#4453](https://github.com/The-Vibe-Company/quivr/issues/4453)) ([72c7e17](https://github.com/The-Vibe-Company/quivr/commit/72c7e17fc480b0a8344aba8d27f92e40ad878b32))
* **sdk-python:** elide vector schema traversal, encode once, and pool blob client ([#4446](https://github.com/The-Vibe-Company/quivr/issues/4446)) ([ea1de37](https://github.com/The-Vibe-Company/quivr/commit/ea1de37aaf86c75b5879df4d60c230d376b8f653))
* **telemetry:** aggregate counters atomically and linearize scrapes ([#4435](https://github.com/The-Vibe-Company/quivr/issues/4435)) ([215e264](https://github.com/The-Vibe-Company/quivr/commit/215e26470e6903995d1166b407bdd01df44a2a69))
* **weaviate:** batch stale enriched deletes and narrow anchor reads ([#4445](https://github.com/The-Vibe-Company/quivr/issues/4445)) ([1fd8e0a](https://github.com/The-Vibe-Company/quivr/commit/1fd8e0af42ba89f72d976d07cc7d98c60c83918f))
* **web:** memoize feed pipelines, attach keydown once, cache reader versions ([#4436](https://github.com/The-Vibe-Company/quivr/issues/4436)) ([baa1699](https://github.com/The-Vibe-Company/quivr/commit/baa169937d9a7d8a0950c234fb62ead2d9e5d2e6))
* **web:** optimize AudioPlayer controls, PhotoGrid renders, and ImageLightbox pre-warming ([#4454](https://github.com/The-Vibe-Company/quivr/issues/4454)) ([3f3406a](https://github.com/The-Vibe-Company/quivr/commit/3f3406a35b81608e2c540c59592dd311af3618a9))

## [2.24.2](https://github.com/The-Vibe-Company/quivr/compare/v2.24.1...v2.24.2) (2026-12-09)


### Bug Fixes

* **ci:** extend Azurite startup timeout ([#4412](https://github.com/The-Vibe-Company/quivr/issues/4412)) ([4c46c7f](https://github.com/The-Vibe-Company/quivr/commit/4c46c7f244923c111096869f591f826e7e1a571a))
* **perf:** harden preview, work pin, and image batching ([#4428](https://github.com/The-Vibe-Company/quivr/issues/4428)) ([0a8ed47](https://github.com/The-Vibe-Company/quivr/commit/0a8ed474e8c8a27b9773aed6447e03c49487781b))


### Performance Improvements

* **alerts:** pool classifier HTTP connections ([#4424](https://github.com/The-Vibe-Company/quivr/issues/4424)) ([3a6ec8e](https://github.com/The-Vibe-Company/quivr/commit/3a6ec8ef59299d6e1441b822e8e55b42d33d79af))
* **audio-transcribe:** reduce multipart and transcript allocations ([#4423](https://github.com/The-Vibe-Company/quivr/issues/4423)) ([8b4f003](https://github.com/The-Vibe-Company/quivr/commit/8b4f0037d693917e7957c2b6b29ec48c9374f7f8))
* **audio:** isolate 10 Hz playback clock from TranscriptPanel, prefetch transcript on hover ([#4406](https://github.com/The-Vibe-Company/quivr/issues/4406)) ([5001354](https://github.com/The-Vibe-Company/quivr/commit/5001354a51be4a635a97384e984f3cfbe47e2be3))
* **azureblob:** streamline SAS signing and object reads ([#4421](https://github.com/The-Vibe-Company/quivr/issues/4421)) ([bb79993](https://github.com/The-Vibe-Company/quivr/commit/bb79993ec5946456597c5d0bf38eec872e0f8c85))
* **bff:** coalesce and cache image previews behind engine revalidation ([#4413](https://github.com/The-Vibe-Company/quivr/issues/4413)) ([b7c7a00](https://github.com/The-Vibe-Company/quivr/commit/b7c7a006faaeb1ec611e9febea0cb94df20ea7f9))
* **ci:** batch image vulnerability scans ([#4395](https://github.com/The-Vibe-Company/quivr/issues/4395)) ([339f652](https://github.com/The-Vibe-Company/quivr/commit/339f65225fde76b6818f902bea88eb20c647f0dc))
* **ci:** tune ephemeral postgres and bound parallelism in adapter-postgres ([#4400](https://github.com/The-Vibe-Company/quivr/issues/4400)) ([e741c5c](https://github.com/The-Vibe-Company/quivr/commit/e741c5c406a91e4285d98db047219432ce827bf6))
* **demo:** batch alert reads and cache search profiles and logo ownership ([#4403](https://github.com/The-Vibe-Company/quivr/issues/4403)) ([7b591f9](https://github.com/The-Vibe-Company/quivr/commit/7b591f9d03cb4e6d4efe0635823f7dd975f76d6f))
* **demo:** parallelize Playwright verification ([#4398](https://github.com/The-Vibe-Company/quivr/issues/4398)) ([9bcb9e0](https://github.com/The-Vibe-Company/quivr/commit/9bcb9e0aee1a17e2fc31ef97849621751b361638))
* **explorer:** drop live facet counts and refinement storms from the sidebar ([#4404](https://github.com/The-Vibe-Company/quivr/issues/4404)) ([e693de2](https://github.com/The-Vibe-Company/quivr/commit/e693de2d3ab4c853c3802f12e34aff310d076016))
* **httpapi:** reduce search and part content allocations ([#4407](https://github.com/The-Vibe-Company/quivr/issues/4407)) ([bf849ab](https://github.com/The-Vibe-Company/quivr/commit/bf849abdff9ad605e4ea307d1bcd9fb73d2048ae))
* **ingestion:** batch pinned progress and reuse publication routes ([#4425](https://github.com/The-Vibe-Company/quivr/issues/4425)) ([4e029b6](https://github.com/The-Vibe-Company/quivr/commit/4e029b6f4bc7ef470a943f4e0aecd700adf8e053))
* **ingestion:** batch work pins and reuse owner bindings ([#4422](https://github.com/The-Vibe-Company/quivr/issues/4422)) ([6be8835](https://github.com/The-Vibe-Company/quivr/commit/6be883525121b1761ae8ee5932e07da79a45a4ff))
* **multimodal-embed:** batch queued images and reuse crop scratch ([#4416](https://github.com/The-Vibe-Company/quivr/issues/4416)) ([5ad9d20](https://github.com/The-Vibe-Company/quivr/commit/5ad9d20f4d3fb95b9685ab8f607e02602eabae93))
* **newsroom-retrieve:** reduce surrogate and rerank request allocations ([#4418](https://github.com/The-Vibe-Company/quivr/issues/4418)) ([333b131](https://github.com/The-Vibe-Company/quivr/commit/333b13161c0ed27a52fb8fec4bcc7792477ec39b))
* **postgres:** reduce facet and corpus summary round trips ([#4414](https://github.com/The-Vibe-Company/quivr/issues/4414)) ([a939172](https://github.com/The-Vibe-Company/quivr/commit/a9391727c9e0381f98827b819e0331d9d62e6baa))
* **postgres:** reduce hydration round trips ([#4405](https://github.com/The-Vibe-Company/quivr/issues/4405)) ([bb023fe](https://github.com/The-Vibe-Company/quivr/commit/bb023feac886df1a5984816ce14993e67720ba41))
* **postgres:** skip compacted metadata reads in fallback hydration ([#4426](https://github.com/The-Vibe-Company/quivr/issues/4426)) ([e008a24](https://github.com/The-Vibe-Company/quivr/commit/e008a241c65038d31f9c1622f1aefc74fea424c1))
* **retrieval:** overlap lead and thumbnail attachment ([#4409](https://github.com/The-Vibe-Company/quivr/issues/4409)) ([06a3454](https://github.com/The-Vibe-Company/quivr/commit/06a3454f16a44d6c7b2d52e74a6e98a30552e53d))
* **retrieval:** shard progressive reranks and reduce fusion allocations ([#4401](https://github.com/The-Vibe-Company/quivr/issues/4401)) ([2c066c8](https://github.com/The-Vibe-Company/quivr/commit/2c066c8faa3086e5d752bb728101a48ff42a4d5c))
* **s3:** trim storage hot path allocations ([#4420](https://github.com/The-Vibe-Company/quivr/issues/4420)) ([8648b3f](https://github.com/The-Vibe-Company/quivr/commit/8648b3f9f31d513579bca2d14ddedfef19dfc895))
* **weaviate:** batch document replay verification ([#4410](https://github.com/The-Vibe-Company/quivr/issues/4410)) ([998b47a](https://github.com/The-Vibe-Company/quivr/commit/998b47aada24fb1f7ae22a733075af0fbbfe1cf7))
* **weaviate:** inline bounded grouped display reads ([#4402](https://github.com/The-Vibe-Company/quivr/issues/4402)) ([4b90aff](https://github.com/The-Vibe-Company/quivr/commit/4b90aff4a4fd0896bc7c43f19cff7eb64572f556))
* **weaviate:** inline display for 200 ranked rows ([#4415](https://github.com/The-Vibe-Company/quivr/issues/4415)) ([b9c927b](https://github.com/The-Vibe-Company/quivr/commit/b9c927b298d3095b3b71fc954af26fa1243754b5))
* **web:** decouple SourceLogo from SourceList and lazy-split AdminView sub-tabs (-32.5% Admin JS gzip) ([#4417](https://github.com/The-Vibe-Company/quivr/issues/4417)) ([9b9de24](https://github.com/The-Vibe-Company/quivr/commit/9b9de24ea458e21e6fcb95ab86095cd496f51cf3))
* **web:** native image listing, parallel SWR totals and compact photo search in images.mjs ([#4427](https://github.com/The-Vibe-Company/quivr/issues/4427)) ([1657366](https://github.com/The-Vibe-Company/quivr/commit/1657366ec0e4adab2285bb8ad5814347b7c29a23))
* **web:** split dashboard.css into per-tab lazy stylesheets (-41% initial CSS gzip) ([#4411](https://github.com/The-Vibe-Company/quivr/issues/4411)) ([ce47602](https://github.com/The-Vibe-Company/quivr/commit/ce47602f62d52a6ffe3d10bec154eade11743297))
* **web:** unblock facet concurrency, cold Explorer waterfall and feed clock ([#4419](https://github.com/The-Vibe-Company/quivr/issues/4419)) ([62ea179](https://github.com/The-Vibe-Company/quivr/commit/62ea179b169a4442c23904cfb5a47b8e36242d26))

## [2.24.1](https://github.com/The-Vibe-Company/quivr/compare/v2.24.0...v2.24.1) (2026-12-09)


### Bug Fixes

* **ci:** grant pull-requests read permission to release-images verification ([#4396](https://github.com/The-Vibe-Company/quivr/issues/4396)) ([c4fd56d](https://github.com/The-Vibe-Company/quivr/commit/c4fd56d77c0c7ec2b27714cdd5866c53b3d04b73))


### Performance Improvements

* **postgres:** parallelize adapter tests with database templates ([#4394](https://github.com/The-Vibe-Company/quivr/issues/4394)) ([39f1aa0](https://github.com/The-Vibe-Company/quivr/commit/39f1aa0bf89804e1874fa28860f84016a80611b3))

## [2.24.0](https://github.com/The-Vibe-Company/quivr/compare/v2.23.5...v2.24.0) (2026-12-09)


### Features

* **bench:** add speaker diarization autoresearch harness and Modal GPU arms ([#4381](https://github.com/The-Vibe-Company/quivr/issues/4381)) ([3845626](https://github.com/The-Vibe-Company/quivr/commit/38456260ccf5233598874d33cfbcbdc423faa197))
* **engine:** expose SearchHit.temporal, audio HitMedia, HTTP Range 206 playback, and audio retrieval branch ([#4380](https://github.com/The-Vibe-Company/quivr/issues/4380)) ([a28ace2](https://github.com/The-Vibe-Company/quivr/commit/a28ace28b0b7ac5d95c87972d55a56557a8339f7))
* **eval:** add ASR and E2E audio retrieval evaluation harness ([#4383](https://github.com/The-Vibe-Company/quivr/issues/4383)) ([fb813c5](https://github.com/The-Vibe-Company/quivr/commit/fb813c54c02c122eef164e75fd5f92116ac99053))
* **explorer:** add Audio section and optimized seekable timestamp player in quivr-search ([#4384](https://github.com/The-Vibe-Company/quivr/issues/4384)) ([8e97974](https://github.com/The-Vibe-Company/quivr/commit/8e979742fae78d7037887aa4bfc292855dc2a864))
* **explorer:** display speaker diarization badges and filter in AudioPlayer ([#4387](https://github.com/The-Vibe-Company/quivr/issues/4387)) ([90c97df](https://github.com/The-Vibe-Company/quivr/commit/90c97dfbdec429677591e1d8d54418ff0085d550))
* **modal:** add scale-to-zero H100 Cohere Transcribe 2 server and offline/benchmark suite ([#4378](https://github.com/The-Vibe-Company/quivr/issues/4378)) ([7e609c8](https://github.com/The-Vibe-Company/quivr/commit/7e609c80b04f3063ea24ed66a0f765060fad9a3c))
* **modal:** co-locate Nemotron-3-Diarization behind opt-in diarize flag in transcribe server ([#4386](https://github.com/The-Vibe-Company/quivr/issues/4386)) ([844be86](https://github.com/The-Vibe-Company/quivr/commit/844be86f7473115ee3a996c1d0277f3ef655e3c7))
* **plugins:** add audio-transcribe normalizer plugin and connector MIME routing ([#4379](https://github.com/The-Vibe-Company/quivr/issues/4379)) ([c5bf5d9](https://github.com/The-Vibe-Company/quivr/commit/c5bf5d952fd47dbc15ee588a7a057d53d15eb378))
* **plugins:** add opt-in diarization and speaker metadata to audio-transcribe ([#4385](https://github.com/The-Vibe-Company/quivr/issues/4385)) ([a8bba0c](https://github.com/The-Vibe-Company/quivr/commit/a8bba0c39c13a77ee07834be676ae26f1f1a5243))


### Bug Fixes

* **audio:** align audio modality indexing/search, bound Range-206 reads, and prove E2E audio flow ([#4388](https://github.com/The-Vibe-Company/quivr/issues/4388)) ([b20fd8e](https://github.com/The-Vibe-Company/quivr/commit/b20fd8e03f9b67ee7d2301da91a290b32c2f2322))
* **catalog:** keep dead Version purges out of record_modality_conflicts ([#4376](https://github.com/The-Vibe-Company/quivr/issues/4376)) ([74f183b](https://github.com/The-Vibe-Company/quivr/commit/74f183b7a79c2df826280ee03280deb565823626))
* **demo:** prevent 413 audio upload hang in quivr-search server and tests ([#4389](https://github.com/The-Vibe-Company/quivr/issues/4389)) ([616eaaa](https://github.com/The-Vibe-Company/quivr/commit/616eaaa1145b7c977538bafbaa8716c1858af157))
* **modal:** symlink python3 in vLLM transcribe image for Modal build ([#4382](https://github.com/The-Vibe-Company/quivr/issues/4382)) ([0e2baea](https://github.com/The-Vibe-Company/quivr/commit/0e2baea374e7a7983c47f1ace07ebd85913e2dc5))


### Performance Improvements

* **ci:** cache cosign and accelerate compose verification ([#4390](https://github.com/The-Vibe-Company/quivr/issues/4390)) ([49ef228](https://github.com/The-Vibe-Company/quivr/commit/49ef2283d33bdf95991abc9391e9991a685a631e))
* **ci:** gate verification jobs and trim image caches ([#4392](https://github.com/The-Vibe-Company/quivr/issues/4392)) ([2da9b9a](https://github.com/The-Vibe-Company/quivr/commit/2da9b9ae835953b370404ca647f3baf43db7eba6))
* **ci:** speed up repository denylist scans ([#4391](https://github.com/The-Vibe-Company/quivr/issues/4391)) ([1b92c04](https://github.com/The-Vibe-Company/quivr/commit/1b92c04d882eeead431a08c7d60dd9cdd8369fd2))

## [2.23.5](https://github.com/The-Vibe-Company/quivr/compare/v2.23.4...v2.23.5) (2026-12-08)


### Bug Fixes

* **retrieval:** use 25s safety cap for all retrieval profile hard deadlines ([#4374](https://github.com/The-Vibe-Company/quivr/issues/4374)) ([a2385f0](https://github.com/The-Vibe-Company/quivr/commit/a2385f0ee5181bb4736748c397746763fffd8ef9))

## [2.23.4](https://github.com/The-Vibe-Company/quivr/compare/v2.23.3...v2.23.4) (2026-12-07)


### Bug Fixes

* **catalog:** bound modality conflict lookups and remove TEMP trigger ([#4368](https://github.com/The-Vibe-Company/quivr/issues/4368)) ([c43e119](https://github.com/The-Vibe-Company/quivr/commit/c43e119730a4b2e46d6e7d2b45cf099b7c7283ae))
* **modal:** fix FA3 wheel ABI and check imports at build time ([#4370](https://github.com/The-Vibe-Company/quivr/issues/4370)) ([672d23c](https://github.com/The-Vibe-Company/quivr/commit/672d23c259f5de88d06dcea8c5924e6d97ca1f27))
* **perf:** harden rollback, single-flight cleanup, multi-corpus conflicts, and H100 compile recipe ([#4373](https://github.com/The-Vibe-Company/quivr/issues/4373)) ([1f16c4b](https://github.com/The-Vibe-Company/quivr/commit/1f16c4b23226cb7229f95802f137003f38fe980c))
* **robustness:** cancel embedding siblings and harden inference metadata and timeouts ([#4365](https://github.com/The-Vibe-Company/quivr/issues/4365)) ([313d752](https://github.com/The-Vibe-Company/quivr/commit/313d7520ebf8f5410c553d2afcb1a9cb104e1a99))


### Performance Improvements

* **catalog:** seek modality pages and bound cold facets ([#4353](https://github.com/The-Vibe-Company/quivr/issues/4353)) ([e9037f2](https://github.com/The-Vibe-Company/quivr/commit/e9037f2438043430edbb9d8ab016a391ed7bbb7a))
* **content:** batch lookup reads and search routing ([#4362](https://github.com/The-Vibe-Company/quivr/issues/4362)) ([a6600a6](https://github.com/The-Vibe-Company/quivr/commit/a6600a62a7de4ef9c686393499f96424751c5806))
* **httpapi:** reduce query mapping allocations ([#4372](https://github.com/The-Vibe-Company/quivr/issues/4372)) ([e10d175](https://github.com/The-Vibe-Company/quivr/commit/e10d175e372cbace0d77cd5cf7885a0e5e791420))
* **image-metadata:** stream box-filtered renditions ([#4359](https://github.com/The-Vibe-Company/quivr/issues/4359)) ([8d43ebe](https://github.com/The-Vibe-Company/quivr/commit/8d43ebeee88e69afec2b0ad57079d7e3558cc7dd))
* **inference:** optimize Qwen rerank preparation and packed batches ([#4354](https://github.com/The-Vibe-Company/quivr/issues/4354)) ([77528d1](https://github.com/The-Vibe-Company/quivr/commit/77528d149f75eb17a57009bddf6a1e29457d27d6))
* **ingest:** batch fresh compact embedding saves ([#4363](https://github.com/The-Vibe-Company/quivr/issues/4363)) ([1ce1aed](https://github.com/The-Vibe-Company/quivr/commit/1ce1aedd84560e34176332704864deadd15f410d))
* **ingest:** batch journal writes and skip enrichment lookup ([#4364](https://github.com/The-Vibe-Company/quivr/issues/4364)) ([d14e00c](https://github.com/The-Vibe-Company/quivr/commit/d14e00cde3d7b9d929bfee0d499217c379f12c7a))
* **ingest:** batch version metadata offloads ([#4355](https://github.com/The-Vibe-Company/quivr/issues/4355)) ([de02b3e](https://github.com/The-Vibe-Company/quivr/commit/de02b3e65460465f4f1d5df8682f378098ac3e7c))
* **ingest:** inline routed normalization in stage one ([#4358](https://github.com/The-Vibe-Company/quivr/issues/4358)) ([7ff8e72](https://github.com/The-Vibe-Company/quivr/commit/7ff8e7226d7a8ed2e846b25c6dc4a762a1d63e58))
* **multimodal-embed:** overlap ingestion and parallelize encoding ([#4360](https://github.com/The-Vibe-Company/quivr/issues/4360)) ([d84f1ae](https://github.com/The-Vibe-Company/quivr/commit/d84f1ae401b2744fd7eb6d4248295cd9cf7b5798))
* **newsroom-retrieve:** coalesce concurrent rerank batches ([#4369](https://github.com/The-Vibe-Company/quivr/issues/4369)) ([fb757b6](https://github.com/The-Vibe-Company/quivr/commit/fb757b6e44e7883b21b9cfbb47f38f56c311e00d))
* **postgres:** batch segmentation finalization and compact encoding ([#4367](https://github.com/The-Vibe-Company/quivr/issues/4367)) ([5f2a826](https://github.com/The-Vibe-Company/quivr/commit/5f2a82651d3f06a6f089b1bee40c022a186e4d4e))
* **query-encoder:** remove loopback keep-alive response stalls ([#4366](https://github.com/The-Vibe-Company/quivr/issues/4366)) ([5d0a33f](https://github.com/The-Vibe-Company/quivr/commit/5d0a33faa98b947514913a66dbcbc68e262eb202))
* **rebuild:** parallelize embedding writes and reuse validated plugin responses ([#4361](https://github.com/The-Vibe-Company/quivr/issues/4361)) ([b7d4cf3](https://github.com/The-Vibe-Company/quivr/commit/b7d4cf37b1f2fcd2439fae8fb223e2b274d2dd4b))
* **retrieval:** cache rerank scores and reduce encoder overhead ([#4351](https://github.com/The-Vibe-Company/quivr/issues/4351)) ([7217289](https://github.com/The-Vibe-Company/quivr/commit/7217289c23ad3e26e5f3d608fdb348fc420fa6b4))
* **retrieval:** hydrate verified passages and media in one lookup ([#4352](https://github.com/The-Vibe-Company/quivr/issues/4352)) ([0ba8abe](https://github.com/The-Vibe-Company/quivr/commit/0ba8abe9536168b13cf37ffff6648c628e9ce6f2))
* **search-ui:** accelerate image search, feed and gallery ([#4350](https://github.com/The-Vibe-Company/quivr/issues/4350)) ([14352b7](https://github.com/The-Vibe-Company/quivr/commit/14352b701835a8761c52ddac59b03529f5510b92))
* **weaviate:** avoid redundant grouped and photo reads ([#4357](https://github.com/The-Vibe-Company/quivr/issues/4357)) ([accb1f8](https://github.com/The-Vibe-Company/quivr/commit/accb1f8faf0fe41d6c7a6e6786655337c974c550))

## [2.23.3](https://github.com/The-Vibe-Company/quivr/compare/v2.23.2...v2.23.3) (2026-12-07)


### Bug Fixes

* **retrieval:** sort image search by relevance and harden photo retrieval ([#4348](https://github.com/The-Vibe-Company/quivr/issues/4348)) ([7672faa](https://github.com/The-Vibe-Company/quivr/commit/7672faaea57e6bafc130337f1eb8fa65e0d5ec74))

## [2.23.2](https://github.com/The-Vibe-Company/quivr/compare/v2.23.1...v2.23.2) (2026-12-07)


### Bug Fixes

* **explorer:** display image title, caption, and common metadata in lightbox ([#4346](https://github.com/The-Vibe-Company/quivr/issues/4346)) ([d6b8ae7](https://github.com/The-Vibe-Company/quivr/commit/d6b8ae7e71f4441ea69cd1a2d8122a3f9cdd0ae1))

## [2.23.1](https://github.com/The-Vibe-Company/quivr/compare/v2.23.0...v2.23.1) (2026-12-06)


### Bug Fixes

* **explorer:** stop reloading facets on query changes and exclude photos from text results ([#4339](https://github.com/The-Vibe-Company/quivr/issues/4339)) ([7bee4c0](https://github.com/The-Vibe-Company/quivr/commit/7bee4c0d7f58a2e3a07735332b3e803b50152667))

## [2.23.0](https://github.com/The-Vibe-Company/quivr/compare/v2.22.0...v2.23.0) (2026-12-06)


### Features

* **explorer:** search modalities in parallel with image strip in Tout view ([#4336](https://github.com/The-Vibe-Company/quivr/issues/4336)) ([ba0eb0c](https://github.com/The-Vibe-Company/quivr/commit/ba0eb0c0559a2303ce3bde99a5e5e73441cd1021))

## [2.22.0](https://github.com/The-Vibe-Company/quivr/compare/v2.21.2...v2.22.0) (2026-12-06)


### Features

* **search:** include optional display metadata on search hits ([#4335](https://github.com/The-Vibe-Company/quivr/issues/4335)) ([b15c1f8](https://github.com/The-Vibe-Company/quivr/commit/b15c1f85fc846b21fdb56216b9469d7253877cb7))


### Bug Fixes

* **explorer:** guard non-JSON facet errors and accelerate BFF search ([#4329](https://github.com/The-Vibe-Company/quivr/issues/4329)) ([7add17b](https://github.com/The-Vibe-Company/quivr/commit/7add17b2d0ad81d66c534934ed50e926590cc3b7))


### Performance Improvements

* **explorer:** reduce startup requests and render work ([#4326](https://github.com/The-Vibe-Company/quivr/issues/4326)) ([7c049dd](https://github.com/The-Vibe-Company/quivr/commit/7c049dd5154410350ebae235f0cdde39832cfcd1))
* **ingestion:** batch publication commits and accelerate Weaviate serving ([#4334](https://github.com/The-Vibe-Company/quivr/issues/4334)) ([929e084](https://github.com/The-Vibe-Company/quivr/commit/929e084bc2b9cbb706ee54ba4258e080156aee8c))
* **postgres:** eliminate facet trigger lock contention and skip no-op upserts ([#4330](https://github.com/The-Vibe-Company/quivr/issues/4330)) ([d68c7bc](https://github.com/The-Vibe-Company/quivr/commit/d68c7bcf8f8a8c582cd8bbb3e21495d64a9830b2))
* **rerank:** compact inner retrieval payloads with opt-in score cache and adaptive depth ([#4328](https://github.com/The-Vibe-Company/quivr/issues/4328)) ([2d49b8e](https://github.com/The-Vibe-Company/quivr/commit/2d49b8e2169ffa5ee861aa1eadb9f4faa36933d9))
* **retrieval:** tune local query encoder concurrency and add fast profile ([#4327](https://github.com/The-Vibe-Company/quivr/issues/4327)) ([8869ed7](https://github.com/The-Vibe-Company/quivr/commit/8869ed7c3a49cbbc8ed377c789f6d21e91f07725))
* **weaviate:** accelerate revision-fenced hybrid retrieval ([#4325](https://github.com/The-Vibe-Company/quivr/issues/4325)) ([7f90ad4](https://github.com/The-Vibe-Company/quivr/commit/7f90ad4b08fe9487267f69ecdc910ec4240cd6e2))
* **weaviate:** compact display payload v2 and collapse sparse item RTTs ([#4333](https://github.com/The-Vibe-Company/quivr/issues/4333)) ([8e92c1f](https://github.com/The-Vibe-Company/quivr/commit/8e92c1f2c8baf29232094c873069f1c09fb5df4b))

## [2.21.2](https://github.com/The-Vibe-Company/quivr/compare/v2.21.1...v2.21.2) (2026-12-06)


### Bug Fixes

* **weaviate:** stop overload retry storms and isolate read/write gRPC pools ([#4318](https://github.com/The-Vibe-Company/quivr/issues/4318)) ([10b986d](https://github.com/The-Vibe-Company/quivr/commit/10b986d1a70d1a6e2b40549fd2a681221aa13873))


### Performance Improvements

* **postgres:** consolidate facet snapshot counts with routing-scoped modality masks ([#4322](https://github.com/The-Vibe-Company/quivr/issues/4322)) ([8b4b834](https://github.com/The-Vibe-Company/quivr/commit/8b4b8347a48ceb1c650d15db50b20dc50bad5f8a))
* **postgres:** move metadata uploads outside compaction transactions ([#4316](https://github.com/The-Vibe-Company/quivr/issues/4316)) ([cb4678c](https://github.com/The-Vibe-Company/quivr/commit/cb4678cda8d37fcd87d4424bbb789e87b4944ce7))
* **postgres:** parallelize compact facet writes and index version purges ([#4319](https://github.com/The-Vibe-Company/quivr/issues/4319)) ([9c39f84](https://github.com/The-Vibe-Company/quivr/commit/9c39f84692fa52086d0c61501373f0f053b2606c))
* **postgres:** scale change-event retention and eliminate observation and shadow churn ([#4323](https://github.com/The-Vibe-Company/quivr/issues/4323)) ([1d8089c](https://github.com/The-Vibe-Company/quivr/commit/1d8089c3886a736a172ec5d8a3c7556f75331243))
* **postgres:** slim segments storage by retiring serving_segment_digests and adding has_image_parts ([#4324](https://github.com/The-Vibe-Company/quivr/issues/4324)) ([bf47dc1](https://github.com/The-Vibe-Company/quivr/commit/bf47dc1b14b740023f8d819d40c0f54a82413b51))
* **weaviate:** cache catalog browse schema readiness ([#4317](https://github.com/The-Vibe-Company/quivr/issues/4317)) ([745594c](https://github.com/The-Vibe-Company/quivr/commit/745594c13bc437b38360da8d4410506856bf1b08))
* **weaviate:** unlock unfiltered 0-ACL HNSW and native pb.GroupBy for small K ([#4321](https://github.com/The-Vibe-Company/quivr/issues/4321)) ([80d26f0](https://github.com/The-Vibe-Company/quivr/commit/80d26f01a8e9ec0224cf39ee15cdeff95de8f0e5))

## [2.21.1](https://github.com/The-Vibe-Company/quivr/compare/v2.21.0...v2.21.1) (2026-12-05)


### Performance Improvements

* **catalog:** browse filtered records with Weaviate keysets ([#4312](https://github.com/The-Vibe-Company/quivr/issues/4312)) ([e1cda45](https://github.com/The-Vibe-Company/quivr/commit/e1cda459d63e002d6a65839a80ccd86cc181c736))
* **postgres:** compact facet postings and serve modality snapshots ([#4313](https://github.com/The-Vibe-Company/quivr/issues/4313)) ([e90b878](https://github.com/The-Vibe-Company/quivr/commit/e90b878e7b70b8b0ed82522f3bcc9b1e34ca6379))
* **postgres:** eliminate redundant PG round trips in count, facets, and catalog control paths ([#4309](https://github.com/The-Vibe-Company/quivr/issues/4309)) ([81c2c2f](https://github.com/The-Vibe-Company/quivr/commit/81c2c2fae18cd3281bee2a05445027e0048546f2))
* **postgres:** offload large version metadata ([#4314](https://github.com/The-Vibe-Company/quivr/issues/4314)) ([7f8f09c](https://github.com/The-Vibe-Company/quivr/commit/7f8f09c90e4ea1ec4a9083cc4c70ff3590fd8038))
* **postgres:** replace segments_lead index with segmentations.lead_segment_id, set HOT fillfactor, and raise change_events prune throughput ([#4307](https://github.com/The-Vibe-Company/quivr/issues/4307)) ([acafa45](https://github.com/The-Vibe-Company/quivr/commit/acafa457eb4615d9809125d9d706d97d00190a74))
* **retrieval:** deduplicate delegated visibility checks, coverage cache, and media rechecks ([#4306](https://github.com/The-Vibe-Company/quivr/issues/4306)) ([1abcc01](https://github.com/The-Vibe-Company/quivr/commit/1abcc01d4e2cc52c0091e68628c15cb85c9cbcea))
* **retrieval:** fence projected passage hydration in postgres ([#4311](https://github.com/The-Vibe-Company/quivr/issues/4311)) ([0c3cc6d](https://github.com/The-Vibe-Company/quivr/commit/0c3cc6d719cbc488cad6892f3744530932be68ed))
* **weaviate:** enable PathSeer and centered RQ-4 ([#4310](https://github.com/The-Vibe-Company/quivr/issues/4310)) ([dfbc3e6](https://github.com/The-Vibe-Company/quivr/commit/dfbc3e6a38212f0aa63ed05212a4649929b1b869))
* **weaviate:** use native GroupBy on dense search, disable wasted full-text filter indexes, and enable number range filters ([#4305](https://github.com/The-Vibe-Company/quivr/issues/4305)) ([2ff44b9](https://github.com/The-Vibe-Company/quivr/commit/2ff44b9a8c26209e005357874d2efef0c68ffdf7))

## [2.21.0](https://github.com/The-Vibe-Company/quivr/compare/v2.20.1...v2.21.0) (2026-12-05)


### Features

* **modal:** support single-GPU SKU allowlist (H100, L40S, A100-40GB, L4) for cost-perf trials ([#4302](https://github.com/The-Vibe-Company/quivr/issues/4302)) ([7f6e554](https://github.com/The-Vibe-Company/quivr/commit/7f6e554ea7257aeaf977291dfbc7803099c84f33))
* **web:** add fast/deep search profile toggle in Explorer ([#4301](https://github.com/The-Vibe-Company/quivr/issues/4301)) ([61ba29c](https://github.com/The-Vibe-Company/quivr/commit/61ba29cdcd8487d1a92a7858d990b0437b8cd8e9))


### Bug Fixes

* **modal:** support regional input-plane deployments without spawn ([#4299](https://github.com/The-Vibe-Company/quivr/issues/4299)) ([8ab8843](https://github.com/The-Vibe-Company/quivr/commit/8ab8843b80f38a274a646822454847210aed1b61))


### Performance Improvements

* **retrieval:** instrument and optimize fast-search hydration tail and remove dead canary cron ([#4303](https://github.com/The-Vibe-Company/quivr/issues/4303)) ([3de99ed](https://github.com/The-Vibe-Company/quivr/commit/3de99eddeb0b3bb1389562a51d3f4a53e9762aba))

## [2.20.1](https://github.com/The-Vibe-Company/quivr/compare/v2.20.0...v2.20.1) (2026-12-04)


### Bug Fixes

* make corpus stats, coverage, connector errors and demo corpora converge ([#4292](https://github.com/The-Vibe-Company/quivr/issues/4292)) ([5ee3861](https://github.com/The-Vibe-Company/quivr/commit/5ee3861ddc43b8b2babe0f6f540eff3636bb0e17))
* **workqueue:** back off only on real congestion ([#4291](https://github.com/The-Vibe-Company/quivr/issues/4291)) ([34ad3b1](https://github.com/The-Vibe-Company/quivr/commit/34ad3b1d86b80b0ec8fa1a77ac738a55961fd694))


### Performance Improvements

* **modal:** keep search ahead of ingestion on the shared GPU ([#4296](https://github.com/The-Vibe-Company/quivr/issues/4296)) ([3357e40](https://github.com/The-Vibe-Company/quivr/commit/3357e4038777d31ed6c89f0df85e1d8b6ac28ed3))
* **postgres:** keep hot tables vacuumed and prune the journal with index seeks ([#4290](https://github.com/The-Vibe-Company/quivr/issues/4290)) ([cea0d36](https://github.com/The-Vibe-Company/quivr/commit/cea0d36072cff437c6884756258a752497c8597a))
* **postgres:** repair only what changed ([#4298](https://github.com/The-Vibe-Company/quivr/issues/4298)) ([df8e874](https://github.com/The-Vibe-Company/quivr/commit/df8e874e894bb645d1198e2c2207063ead89f2fc))

## [2.20.0](https://github.com/The-Vibe-Company/quivr/compare/v2.19.3...v2.20.0) (2026-12-04)


### Features

* **ingestion:** explain slow derive attempts ([#4286](https://github.com/The-Vibe-Company/quivr/issues/4286)) ([139562a](https://github.com/The-Vibe-Company/quivr/commit/139562a5932b894a47e0788763dbb31f01321bb0))


### Bug Fixes

* **connectors:** resume large tar.gz archives within the connector call cap ([#4288](https://github.com/The-Vibe-Company/quivr/issues/4288)) ([648136c](https://github.com/The-Vibe-Company/quivr/commit/648136c60159412da893fd98ec5526f8bb622894))

## [2.19.3](https://github.com/The-Vibe-Company/quivr/compare/v2.19.2...v2.19.3) (2026-12-03)


### Bug Fixes

* **plugins:** isolate role execution settings and recover stale sidecars ([#4280](https://github.com/The-Vibe-Company/quivr/issues/4280)) ([7bbeda4](https://github.com/The-Vibe-Company/quivr/commit/7bbeda4e13e32c4df9a119b08b6ac6b7691fb84c))


### Performance Improvements

* **newsml-g2:** normalize items with less CPU ([#4278](https://github.com/The-Vibe-Company/quivr/issues/4278)) ([0b6395f](https://github.com/The-Vibe-Company/quivr/commit/0b6395f95b5dee04c60406712988eb50b80fb647))
* **storage:** streamline Azure Blob upload verification ([#4279](https://github.com/The-Vibe-Company/quivr/issues/4279)) ([8b5dcad](https://github.com/The-Vibe-Company/quivr/commit/8b5dcad8cfd7df7fe5d0b2660078ff4d78044488))

## [2.19.2](https://github.com/The-Vibe-Company/quivr/compare/v2.19.1...v2.19.2) (2026-12-03)


### Performance Improvements

* **connectors:** accept acquired items in batches ([#4282](https://github.com/The-Vibe-Company/quivr/issues/4282)) ([22e06da](https://github.com/The-Vibe-Company/quivr/commit/22e06da0e6f6f7ec624344364a9df57801c1dfad))
* **connectors:** run archive acquisition concurrently ([#4283](https://github.com/The-Vibe-Company/quivr/issues/4283)) ([40594f6](https://github.com/The-Vibe-Company/quivr/commit/40594f6feb7aa3d0c3e5c93dfd7ddaad1355089c))
* **ingestion:** publish final vectors and fill bulk batches ([#4281](https://github.com/The-Vibe-Company/quivr/issues/4281)) ([8d16d9d](https://github.com/The-Vibe-Company/quivr/commit/8d16d9d7371adb6372971f8b11504b5b2062bd69))

## [2.19.1](https://github.com/The-Vibe-Company/quivr/compare/v2.19.0...v2.19.1) (2026-12-02)


### Performance Improvements

* **modal:** schedule search calls before ingestion batches on the shared GPU ([#4276](https://github.com/The-Vibe-Company/quivr/issues/4276)) ([12d6d51](https://github.com/The-Vibe-Company/quivr/commit/12d6d514b13c8b1f1ff0163d7cf165a44c4eb2df))

## [2.19.0](https://github.com/The-Vibe-Company/quivr/compare/v2.18.0...v2.19.0) (2026-12-02)


### Features

* **storage:** add a native Azure Blob Storage backend ([#4272](https://github.com/The-Vibe-Company/quivr/issues/4272)) ([1c7492b](https://github.com/The-Vibe-Company/quivr/commit/1c7492bc0b07d6db95f15cc4dd87ef216dc12a7a))

## [2.18.0](https://github.com/The-Vibe-Company/quivr/compare/v2.17.1...v2.18.0) (2026-12-02)


### Features

* **modal:** opt in to regional inference placement ([#4271](https://github.com/The-Vibe-Company/quivr/issues/4271)) ([6c9bb1a](https://github.com/The-Vibe-Company/quivr/commit/6c9bb1aa8736168e3eac7b331ba5e0d46dc6dd67))


### Bug Fixes

* **search:** make the Explorer settle on large deep searches ([#4269](https://github.com/The-Vibe-Company/quivr/issues/4269)) ([4c6449d](https://github.com/The-Vibe-Company/quivr/commit/4c6449df5af231bb49c5e695edc0668fcde33ef6))
* **web:** upgrade cross-spawn to clear GHSA-ghv9-86vm-4v8m ([#4273](https://github.com/The-Vibe-Company/quivr/issues/4273)) ([2400f47](https://github.com/The-Vibe-Company/quivr/commit/2400f47cdfa297e3e682d63204fecdd93dff6e05))

## [2.17.1](https://github.com/The-Vibe-Company/quivr/compare/v2.17.0...v2.17.1) (2026-12-02)


### Performance Improvements

* **ingestion:** reuse photo derivatives across segmentation and embedding ([#4264](https://github.com/The-Vibe-Company/quivr/issues/4264)) ([1152e94](https://github.com/The-Vibe-Company/quivr/commit/1152e945f8e55d9b5b68fe002edb70bb42540141))
* **newsroom-retrieve:** skip text-reranker batches fully replaced by the photo reranker (opt-in) ([#4265](https://github.com/The-Vibe-Company/quivr/issues/4265)) ([79b5700](https://github.com/The-Vibe-Company/quivr/commit/79b5700fb090a9ff2d2b30a34a07671392f22376))
* **retrieval:** cut fast-mode hydration latency on large corpora ([#4266](https://github.com/The-Vibe-Company/quivr/issues/4266)) ([c042073](https://github.com/The-Vibe-Company/quivr/commit/c042073ca1c2ec06fefd9631f873b798e54cce58))

## [2.17.0](https://github.com/The-Vibe-Company/quivr/compare/v2.16.0...v2.17.0) (2026-12-02)


### Features

* **embeddings:** opt in to shared vision for paired vectors ([#4261](https://github.com/The-Vibe-Company/quivr/issues/4261)) ([23af215](https://github.com/The-Vibe-Company/quivr/commit/23af215bb1a492bab0f82c0d754a27e6befadde5))
* **newsroom-retrieve:** add opt-in fast photo full-frame fusion ([#4263](https://github.com/The-Vibe-Company/quivr/issues/4263)) ([16de9c8](https://github.com/The-Vibe-Company/quivr/commit/16de9c8fa40b34bb56c8fb880ea417d4459eb0ec))
* **retrieval:** return closest photos flagged low-confidence when deep search abstains (opt-in) ([#4255](https://github.com/The-Vibe-Company/quivr/issues/4255)) ([2097f0f](https://github.com/The-Vibe-Company/quivr/commit/2097f0f973edb821cea9ffe8e5a5a54ea9a56cac))


### Bug Fixes

* **ci:** make the Go plugin SDK gate fail on vet and unit errors ([#4251](https://github.com/The-Vibe-Company/quivr/issues/4251)) ([258a204](https://github.com/The-Vibe-Company/quivr/commit/258a20473798f69b4c81b00e07ae86b59749be2d))


### Performance Improvements

* **ingestion:** reuse scalers and segmentation for photo ingestion ([#4257](https://github.com/The-Vibe-Company/quivr/issues/4257)) ([b000300](https://github.com/The-Vibe-Company/quivr/commit/b000300e8dfa7f1429b453218b64920bb87508db))
* **postgres:** measure bulk-load cost against the parent commit ([#4253](https://github.com/The-Vibe-Company/quivr/issues/4253)) ([b6530c7](https://github.com/The-Vibe-Company/quivr/commit/b6530c724daec9c0c81686347d82029c1aa54586))

## [2.16.0](https://github.com/The-Vibe-Company/quivr/compare/v2.15.1...v2.16.0) (2026-12-01)


### Features

* **retrieval:** fill deep pages cut short by relevance cutoffs (opt-in) ([#4248](https://github.com/The-Vibe-Company/quivr/issues/4248)) ([f1bd2bb](https://github.com/The-Vibe-Company/quivr/commit/f1bd2bb9b3315b9601abc745dd7461fadd7951ae))

## [2.15.1](https://github.com/The-Vibe-Company/quivr/compare/v2.15.0...v2.15.1) (2026-12-01)


### Bug Fixes

* **retrieval:** make visual_regions full keep whole-image segments ([#4233](https://github.com/The-Vibe-Company/quivr/issues/4233)) ([1c2308b](https://github.com/The-Vibe-Company/quivr/commit/1c2308b4597936cadf8ecdff431c626011f82988))


### Performance Improvements

* **postgres:** cut per-record cost and contention of bulk ingestion ([#4231](https://github.com/The-Vibe-Company/quivr/issues/4231)) ([81bdb74](https://github.com/The-Vibe-Company/quivr/commit/81bdb74fd56caa4d69d375bb1818b76d1ecff6bc))

## [2.15.0](https://github.com/The-Vibe-Company/quivr/compare/v2.14.0...v2.15.0) (2026-12-01)


### Features

* **plugins:** make multimodal.embed the default embedding plugin ([#4225](https://github.com/The-Vibe-Company/quivr/issues/4225)) ([1e25628](https://github.com/The-Vibe-Company/quivr/commit/1e25628daf843857220bb717f29363f3b2987983))


### Bug Fixes

* **retrieval:** let reranking correct cross-lingual false friends on photo search ([#4224](https://github.com/The-Vibe-Company/quivr/issues/4224)) ([a1bcf25](https://github.com/The-Vibe-Company/quivr/commit/a1bcf25cf4473cd89db78f184b1ddfae90bd61f0))
* **retrieval:** make query vector cache eviction deterministic ([#4227](https://github.com/The-Vibe-Company/quivr/issues/4227)) ([a67f8bb](https://github.com/The-Vibe-Company/quivr/commit/a67f8bb323f72ad4f5a2b988a4fae0379bd408a5))

## [2.14.0](https://github.com/The-Vibe-Company/quivr/compare/v2.13.0...v2.14.0) (2026-12-01)


### Features

* **ingestion:** attach a referenced media file to its metadata sidecar ([#4223](https://github.com/The-Vibe-Company/quivr/issues/4223)) ([50d15b5](https://github.com/The-Vibe-Company/quivr/commit/50d15b5a2c0ebdd6069c1584d8dbe79bc83c15ee))


### Bug Fixes

* **postgres:** concurrent identical Corpus creation returns the same Corpus ([#4220](https://github.com/The-Vibe-Company/quivr/issues/4220)) ([b012fe2](https://github.com/The-Vibe-Company/quivr/commit/b012fe2de3f89109b2b70e69258e696acbd08bc0))

## [2.13.0](https://github.com/The-Vibe-Company/quivr/compare/v2.12.0...v2.13.0) (2026-12-01)


### Features

* **plugins:** Plugin API 0.25.0 depicted persons in CommonMetadata ([#4213](https://github.com/The-Vibe-Company/quivr/issues/4213)) ([453853c](https://github.com/The-Vibe-Company/quivr/commit/453853cc3a66a137006869365b23c26acac57415))
* **retrieval:** add short-caption image-only routing, image-only bridge and T2I region filter ([#4212](https://github.com/The-Vibe-Company/quivr/issues/4212)) ([ae306a8](https://github.com/The-Vibe-Company/quivr/commit/ae306a855893287dd26b1b0617e3bcdcf8e76f54))


### Bug Fixes

* **ci:** remove recurring age-download and ingestion test flakes at the root ([#4218](https://github.com/The-Vibe-Company/quivr/issues/4218)) ([3713010](https://github.com/The-Vibe-Company/quivr/commit/371301086f2b86f97770bec2c317c0fc67c0fba4))
* **modal:** forward every inference core env knob into the GPU container ([#4211](https://github.com/The-Vibe-Company/quivr/issues/4211)) ([e11fe3c](https://github.com/The-Vibe-Company/quivr/commit/e11fe3c6e4b2867d00a6092c02cfc1291dafaaf0))
* **modal:** per-request opt-in and echo for score-changing VLM modes ([#4214](https://github.com/The-Vibe-Company/quivr/issues/4214)) ([ce666b6](https://github.com/The-Vibe-Company/quivr/commit/ce666b66d650ac66deb54b041fc91b463950c484))
* **weaviate:** gate modality-gap fan-out on ready centroids and harden sampling ([#4215](https://github.com/The-Vibe-Company/quivr/issues/4215)) ([d6ccf95](https://github.com/The-Vibe-Company/quivr/commit/d6ccf9594eb754f83ef0092ec90fdb72ed44b3f1))


### Performance Improvements

* **weaviate:** enable RQ-8 full-precision rescoring and live HNSW recall knobs ([#4216](https://github.com/The-Vibe-Company/quivr/issues/4216)) ([5f263d6](https://github.com/The-Vibe-Company/quivr/commit/5f263d64c81c7e851acefea0bb4b30ec3b40131b))

## [2.12.0](https://github.com/The-Vibe-Company/quivr/compare/v2.11.0...v2.12.0) (2026-12-01)


### Features

* **eval:** add conformal zero-relevance calibration and QPP Pareto diagnostic ([#4205](https://github.com/The-Vibe-Company/quivr/issues/4205)) ([e54a7f6](https://github.com/The-Vibe-Company/quivr/commit/e54a7f68a07143ab7c9181b2f0a140eedcc7e243))
* **retrieval:** add aspect-decomposed VLM entity verification and image-only weak-caption rescue ([#4209](https://github.com/The-Vibe-Company/quivr/issues/4209)) ([3333767](https://github.com/The-Vibe-Company/quivr/commit/33337678c40ef8b6b2368260b3c13bdaf16b01f2))
* **retrieval:** opt-in precision gates and GPU/S3 savings for newsroom.retrieve ([#4201](https://github.com/The-Vibe-Company/quivr/issues/4201)) ([2ac6aaa](https://github.com/The-Vibe-Company/quivr/commit/2ac6aaae60a1f9076c5240dd5451130ae79bd463))
* **retrieval:** wire genre prior, VLM work-shedding/routing, visual reserve, and tail drop gap ([#4210](https://github.com/The-Vibe-Company/quivr/issues/4210)) ([ee22469](https://github.com/The-Vibe-Company/quivr/commit/ee22469ef3429c61419945f3941327dc8621bac4))
* **weaviate:** add opt-in GR-CLIP modality-gap correction across shared-space corpora ([#4208](https://github.com/The-Vibe-Company/quivr/issues/4208)) ([c70ffe4](https://github.com/The-Vibe-Company/quivr/commit/c70ffe42ad000729a71c2fb7531ff02cf4baa4d3))


### Bug Fixes

* **modal:** propagate deploy-time reranker env vars into H100 and web containers ([#4197](https://github.com/The-Vibe-Company/quivr/issues/4197)) ([c83901e](https://github.com/The-Vibe-Company/quivr/commit/c83901e33bc7f0d9785619818dc09e13f33cb2f1))


### Performance Improvements

* **content:** cache Version blobs, batch record lookups, cache thumbnails ([#4202](https://github.com/The-Vibe-Company/quivr/issues/4202)) ([3d86fef](https://github.com/The-Vibe-Company/quivr/commit/3d86fef3a09139802d3313a7a15c093e5ad86023))
* **explorer:** eliminate Explorer BFF and thumbnail proxy waterfalls ([#4204](https://github.com/The-Vibe-Company/quivr/issues/4204)) ([21699be](https://github.com/The-Vibe-Company/quivr/commit/21699be0aadf4b91572583420d543059e29b566a))
* **modal:** optimize 1x H100 VLM and 4B reranker latency ([#4203](https://github.com/The-Vibe-Company/quivr/issues/4203)) ([a82f79f](https://github.com/The-Vibe-Company/quivr/commit/a82f79f0e7a1c2d2bb24af85d178aa11cf53d1a0))
* **retrieval:** keep semantic scores across corpora and skip short-query tokenization ([#4200](https://github.com/The-Vibe-Company/quivr/issues/4200)) ([dc0096a](https://github.com/The-Vibe-Company/quivr/commit/dc0096ae0c756e528f97a0941b90c88f6389c337))

## [2.11.0](https://github.com/The-Vibe-Company/quivr/compare/v2.10.4...v2.11.0) (2026-11-30)


### Features

* **retrieval:** region label filters, BM25 keyword operator and visual query template (Plugin API 0.24) ([#4193](https://github.com/The-Vibe-Company/quivr/issues/4193)) ([bca1e2d](https://github.com/The-Vibe-Company/quivr/commit/bca1e2d73bd248092be60b21b247286da0685fbf))
* **search:** opt-in co-located Qwen3-VL-Reranker-2B multimodal photo reranking ([#4192](https://github.com/The-Vibe-Company/quivr/issues/4192)) ([d9c0193](https://github.com/The-Vibe-Company/quivr/commit/d9c0193c5e4706eeaee76fd0c91635a58c4f39de))


### Bug Fixes

* **image-ingestion:** preview renditions, clean joint text, persons, UTC dates, multilingual XMP and upright WebP crops ([#4191](https://github.com/The-Vibe-Company/quivr/issues/4191)) ([718409f](https://github.com/The-Vibe-Company/quivr/commit/718409f05439e0705482cf3c09e6bf4dddbfb2f5))
* **newsroom-retrieve:** visual-aware photo reranking, depth monotonicity and relevance floor ([#4188](https://github.com/The-Vibe-Company/quivr/issues/4188)) ([728fe0f](https://github.com/The-Vibe-Company/quivr/commit/728fe0fd87f86f4eb3f6fe60825f1bccbcc3f42f))


### Performance Improvements

* **docker:** optimize Dockerfile layer caching and .dockerignore ([#4196](https://github.com/The-Vibe-Company/quivr/issues/4196)) ([f963183](https://github.com/The-Vibe-Company/quivr/commit/f9631836c68329f859832aad6c6548e4e064a889))
* **search:** overlap keyword fallback with vector search and cache absent hydrations ([#4190](https://github.com/The-Vibe-Company/quivr/issues/4190)) ([661c6c2](https://github.com/The-Vibe-Company/quivr/commit/661c6c2ba8c7085a2b7724c69b6bb353232f676b))
* **search:** overlap record lookup reads and keep stale modality rejections ([#4187](https://github.com/The-Vibe-Company/quivr/issues/4187)) ([46f0c4e](https://github.com/The-Vibe-Company/quivr/commit/46f0c4e8a3c174595ffc77eb0d44107f0f08600a))

## [2.10.4](https://github.com/The-Vibe-Company/quivr/compare/v2.10.3...v2.10.4) (2026-11-30)


### Bug Fixes

* **api,explorer:** recover panics in record lookup workers and trim Explorer prefetch requests ([#4185](https://github.com/The-Vibe-Company/quivr/issues/4185)) ([c01848b](https://github.com/The-Vibe-Company/quivr/commit/c01848bfa2cd44c4007bf176ad2d046baf287621))
* **modal:** prevent multi-slice PIL image close while CPU prefetch is active ([#4186](https://github.com/The-Vibe-Company/quivr/issues/4186)) ([5a47772](https://github.com/The-Vibe-Company/quivr/commit/5a477724b8c24bc144eeb613038aa6b4522a7598))
* **weaviate:** treat confirmed-missing legacy collection as purged ([#4181](https://github.com/The-Vibe-Company/quivr/issues/4181)) ([0d11a1a](https://github.com/The-Vibe-Company/quivr/commit/0d11a1ab9e067fd9652ef34a5e4583646249a82c))


### Performance Improvements

* **facets:** merge snapshots when other corpora have empty buckets ([#4182](https://github.com/The-Vibe-Company/quivr/issues/4182)) ([e05a84c](https://github.com/The-Vibe-Company/quivr/commit/e05a84cd12f7dfa2ad21ed134e0a54ddf78e4292))
* **modal:** enable torchvision image processor backend for EmbeddingGemma 2 ([#4180](https://github.com/The-Vibe-Company/quivr/issues/4180)) ([239179f](https://github.com/The-Vibe-Company/quivr/commit/239179fbcaa927772433944bc2ef30bf9efc5900))
* **search:** parallelize cold hydration shards and overlap blob reads ([#4183](https://github.com/The-Vibe-Company/quivr/issues/4183)) ([a4d3a32](https://github.com/The-Vibe-Company/quivr/commit/a4d3a322e6799efad8cecbfe828c5bc2e3320cdc))

## [2.10.3](https://github.com/The-Vibe-Company/quivr/compare/v2.10.2...v2.10.3) (2026-11-30)


### Performance Improvements

* **explorer:** read search and browse rows with one record lookup ([#4178](https://github.com/The-Vibe-Company/quivr/issues/4178)) ([19168b2](https://github.com/The-Vibe-Company/quivr/commit/19168b211e9ce236662c7828d29ff9316c181c00))

## [2.10.2](https://github.com/The-Vibe-Company/quivr/compare/v2.10.1...v2.10.2) (2026-11-30)


### Performance Improvements

* **facets:** count snapshot fields in one filter-values pass ([#4176](https://github.com/The-Vibe-Company/quivr/issues/4176)) ([e249504](https://github.com/The-Vibe-Company/quivr/commit/e249504dba31c37d6fe1ae9838d6fc6e71ef2744))
* **modal:** overlap embed CPU preprocessing with the GPU forward (1-deep prefetch) ([#4171](https://github.com/The-Vibe-Company/quivr/issues/4171)) ([976f392](https://github.com/The-Vibe-Company/quivr/commit/976f392f55eb0b6f8bb32fc43c32cb3ebdb8cbf1))
* **search:** shard cold hydration under one shared snapshot ([#4177](https://github.com/The-Vibe-Company/quivr/issues/4177)) ([951ceec](https://github.com/The-Vibe-Company/quivr/commit/951ceec8108fad1332caf085ae2dfbb76e06e401))
* **text-embed:** send 32-image requests and route live uploads on the live lane ([#4170](https://github.com/The-Vibe-Company/quivr/issues/4170)) ([7570882](https://github.com/The-Vibe-Company/quivr/commit/757088205072634468f1a9af7e80051961a515b5))
* **weaviate:** coalesce concurrent bulk Publish calls into one batch ([#4172](https://github.com/The-Vibe-Company/quivr/issues/4172)) ([64449e8](https://github.com/The-Vibe-Company/quivr/commit/64449e8ae7a55c5cba06fc62c461cebce50b497f))
* **weaviate:** coalesce concurrent bulk PublishEmbeddings calls into one batch ([#4175](https://github.com/The-Vibe-Company/quivr/issues/4175)) ([3266f52](https://github.com/The-Vibe-Company/quivr/commit/3266f520bcec8d70ffe33e8d1f5b3a40d8612347))

## [2.10.1](https://github.com/The-Vibe-Company/quivr/compare/v2.10.0...v2.10.1) (2026-11-30)


### Bug Fixes

* **modal:** preserve float32 pixel_values on CUDA for &gt;=0.999999 multimodal cosine parity ([#4169](https://github.com/The-Vibe-Company/quivr/issues/4169)) ([d50efb4](https://github.com/The-Vibe-Company/quivr/commit/d50efb479f3329ea7fdd94c854a667a4e6dac516))
* **postgres:** short-circuit spaceOwnerPresence when generation lacks owner coverage ([#4168](https://github.com/The-Vibe-Company/quivr/issues/4168)) ([f8fbb0c](https://github.com/The-Vibe-Company/quivr/commit/f8fbb0c2bfddacc572390e2a929f8274c18e3063))


### Performance Improvements

* **bulk-ingest:** raise configurable bulk limiter ceiling, widen commit batching, and remove dispatch ticker stalls ([#4164](https://github.com/The-Vibe-Company/quivr/issues/4164)) ([e488912](https://github.com/The-Vibe-Company/quivr/commit/e48891295a0f36259255c977ab53bc16c2cb966f))
* **ingestion,image-metadata:** cascade thumbnail downscale, cache extension schemas, and eliminate S3 double-upload ([#4165](https://github.com/The-Vibe-Company/quivr/issues/4165)) ([f3abe56](https://github.com/The-Vibe-Company/quivr/commit/f3abe5691450c4fe9d03e8a90ce6c336e8ebca0a))
* **modal:** direct BF16 text forward, 64-item bulk batches, and L0/L2 lane isolation ([#4162](https://github.com/The-Vibe-Company/quivr/issues/4162)) ([b309634](https://github.com/The-Vibe-Company/quivr/commit/b309634012130f32c1dbf6a1024afc8c6020ad7c))
* **modal:** eliminate H100 bulk embedder 640-token AIMD starvation cliff ([#4160](https://github.com/The-Vibe-Company/quivr/issues/4160)) ([01cd58f](https://github.com/The-Vibe-Company/quivr/commit/01cd58f54cff860dafe13fea73815e3fe4837180))
* **modal:** parallelize image prep, direct BF16 multimodal forward, and modality-aware H100 scheduler ([#4163](https://github.com/The-Vibe-Company/quivr/issues/4163)) ([e167b5a](https://github.com/The-Vibe-Company/quivr/commit/e167b5a402fe342c4dee33ce808724fa9515c630))
* **rebuild,weaviate:** unpin gRPC pool with larger HTTP/2 windows, overlap metadata in coverStage, and honor embedding prefetch ([#4166](https://github.com/The-Vibe-Company/quivr/issues/4166)) ([c814753](https://github.com/The-Vibe-Company/quivr/commit/c81475335b4277d8592066e8f3637d11caec3e90))
* **text-embed,sdk:** add cross-version image batcher, priority headers, pooled blob reads, and fast validation ([#4167](https://github.com/The-Vibe-Company/quivr/issues/4167)) ([3cbfa48](https://github.com/The-Vibe-Company/quivr/commit/3cbfa48cbdd9c56d702477745dfed411eb82039b))

## [2.10.0](https://github.com/The-Vibe-Company/quivr/compare/v2.9.0...v2.10.0) (2026-11-30)


### Features

* **alerts:** apply opt-in FP32 title-NLI to standalone described alerts ([#4158](https://github.com/The-Vibe-Company/quivr/issues/4158)) ([967071c](https://github.com/The-Vibe-Company/quivr/commit/967071cedcfb267e8ee6ac2d2d7356c5b0ad5a37))

## [2.9.0](https://github.com/The-Vibe-Company/quivr/compare/v2.8.0...v2.9.0) (2026-11-30)


### Features

* **alerts:** add opt-in CPU FP32 ONNX title-NLI soft features to classify backend ([#4156](https://github.com/The-Vibe-Company/quivr/issues/4156)) ([2a6ab3e](https://github.com/The-Vibe-Company/quivr/commit/2a6ab3eb357e6197c46dbca4f269e54922b74518))
* **alerts:** default to polarity-aware classify rubric and add optional article probes ([#4145](https://github.com/The-Vibe-Company/quivr/issues/4145)) ([596a3dd](https://github.com/The-Vibe-Company/quivr/commit/596a3dd875436035345b9862f866d957067acc7c))
* **newsroom-retrieve:** add gap-gated MOOR, joint/CV progressive depth, and opt-in bimodal interleaving ([#4151](https://github.com/The-Vibe-Company/quivr/issues/4151)) ([5eaeedf](https://github.com/The-Vibe-Company/quivr/commit/5eaeedfdfc79bea3cb0be1dc25a465dd0f18b040))
* **newsroom-retrieve:** add zscore/asinh_rrf fusion, Stage-3 cross-modal symmetry, and CARZ calibration ([#4136](https://github.com/The-Vibe-Company/quivr/issues/4136)) ([6fd1cbf](https://github.com/The-Vibe-Company/quivr/commit/6fd1cbf548da158e22a075ff9b78c6c3955e78e3))
* **railway:** forward EMBED_ENCODING_FORMAT to text.embed ([#4144](https://github.com/The-Vibe-Company/quivr/issues/4144)) ([afd5458](https://github.com/The-Vibe-Company/quivr/commit/afd54589f2705d5c95a7b8e2f05ca5a148940309))
* **signals:** add a pure-Go streaming ingestion signals engine ([#4137](https://github.com/The-Vibe-Company/quivr/issues/4137)) ([0fe989a](https://github.com/The-Vibe-Company/quivr/commit/0fe989a2361591d658431622f7b72d9e6559eaa9))
* **signals:** add approximation-aware numeric and date slot discrepancy detector ([#4148](https://github.com/The-Vibe-Company/quivr/issues/4148)) ([80b74ff](https://github.com/The-Vibe-Company/quivr/commit/80b74ffca984aab38f5740cd8f73bdd28fee2807))
* **signals:** add multilingual quoted-source attribution and Arabic anchor normalization ([#4155](https://github.com/The-Vibe-Company/quivr/issues/4155)) ([5fe4a3c](https://github.com/The-Vibe-Company/quivr/commit/5fe4a3cb68932852f0633a938237d117394078f8))
* **signals:** add quote-stripped and rewritten relay detection ([#4147](https://github.com/The-Vibe-Company/quivr/issues/4147)) ([a8efeef](https://github.com/The-Vibe-Company/quivr/commit/a8efeef9712ec1dfbf651711c88cd3fe1082f6a6))
* **signals:** add shared-prefix framing tone adapter and JSON signal report ([#4141](https://github.com/The-Vibe-Company/quivr/issues/4141)) ([fbb6864](https://github.com/The-Vibe-Company/quivr/commit/fbb686419cb38a76623c1837ffc687dcaa7a3671))
* **signals:** attach cluster lead numeric and date discrepancies to SignalReport ([#4152](https://github.com/The-Vibe-Company/quivr/issues/4152)) ([9e6170f](https://github.com/The-Vibe-Company/quivr/commit/9e6170f99db08fcad63b23a8fec27a198832bb35))


### Bug Fixes

* **modal,text-embed,railway:** fit long classify articles, age L1/L2 past L0, send base64 embeddings, forward classify env ([#4135](https://github.com/The-Vibe-Company/quivr/issues/4135)) ([fda9a57](https://github.com/The-Vibe-Company/quivr/commit/fda9a57c8cbfa185791d7cd5339814b73ce9084c))
* **text-embed:** eliminate flake in batching_disabled_is_never_held test ([#4149](https://github.com/The-Vibe-Company/quivr/issues/4149)) ([67db703](https://github.com/The-Vibe-Company/quivr/commit/67db7039bc250fc7cae67d1492487e1b3239f02b))


### Performance Improvements

* **cpu-embeddings,text-embed:** bound query token cap, warm encoder, pool loopback ([#4140](https://github.com/The-Vibe-Company/quivr/issues/4140)) ([fb24153](https://github.com/The-Vibe-Company/quivr/commit/fb2415344eb00839e32cd318bbb004ec7a269481))
* **postgres:** count dates from the index and keep facet plans on hashes ([#4146](https://github.com/The-Vibe-Company/quivr/issues/4146)) ([bce1bf4](https://github.com/The-Vibe-Company/quivr/commit/bce1bf441ff115a8bb59ea1c145bed58119bb762))
* **postgres:** sync metadata filter entries per statement ([#4139](https://github.com/The-Vibe-Company/quivr/issues/4139)) ([ec46321](https://github.com/The-Vibe-Company/quivr/commit/ec46321c4766edb4eb1e5fe0d94b30be01ea4ced))
* **rebuild:** coalesce per-Version work-lease writes into shared statements ([#4157](https://github.com/The-Vibe-Company/quivr/issues/4157)) ([263fd50](https://github.com/The-Vibe-Company/quivr/commit/263fd504b6b21b5fb4ee3c05d409ead8385416c6))
* **retrieval:** overlap search authorization with routing reads (one fewer Postgres RTT per warm search) ([#4153](https://github.com/The-Vibe-Company/quivr/issues/4153)) ([89cafcf](https://github.com/The-Vibe-Company/quivr/commit/89cafcfbc79eb31d8efd27275f831c676fe7cbe1))
* **search:** read multi-corpus routing concurrently and time the search queue ([#4154](https://github.com/The-Vibe-Company/quivr/issues/4154)) ([6489d41](https://github.com/The-Vibe-Company/quivr/commit/6489d41e80a2e0697368cc2580eb26d2ad939942))
* **text-embed:** coalesce document batches under bulk load ([#4143](https://github.com/The-Vibe-Company/quivr/issues/4143)) ([d355b49](https://github.com/The-Vibe-Company/quivr/commit/d355b495b773bf064a0e145eced38673242880ae))

## [2.8.0](https://github.com/The-Vibe-Company/quivr/compare/v2.7.1...v2.8.0) (2026-11-29)


### Features

* **alerts:** add an open /v1/classify classifier backend ([#4133](https://github.com/The-Vibe-Company/quivr/issues/4133)) ([955ecf4](https://github.com/The-Vibe-Company/quivr/commit/955ecf47339d31793c7a00a64a915cc5bede5a17))
* **modal,http-rerank:** add unified 1x H100 co-located inference server with priority lanes and /v1/classify ([#4128](https://github.com/The-Vibe-Company/quivr/issues/4128)) ([bab2db6](https://github.com/The-Vibe-Company/quivr/commit/bab2db6909bce38af7744ccd8a7c53f92acfebf7))
* **multimodal:** add joint photo embeddings, 2D I2I crops, and photo-aware retrieval ([#4126](https://github.com/The-Vibe-Company/quivr/issues/4126)) ([2caa314](https://github.com/The-Vibe-Company/quivr/commit/2caa314df9ee12bf83b0bdaa9ec4d0f7fca2dad8))
* **newsml-g2:** unify NewsML-G2 2.34 photo extraction and metadata hierarchy ([#4125](https://github.com/The-Vibe-Company/quivr/issues/4125)) ([2bf6858](https://github.com/The-Vibe-Company/quivr/commit/2bf6858aa09ce45489bedb3bd9cb6249787b9fb6))
* **newsroom-retrieve:** unify rerank rubric, gate blend by confidence, add MAP progressive depth ([#4134](https://github.com/The-Vibe-Company/quivr/issues/4134)) ([80f9a06](https://github.com/The-Vibe-Company/quivr/commit/80f9a06c9c7f6e07bc4864d48022b18c5fc08fce))


### Bug Fixes

* **modal:** resolve inference_h100 image build order, pip pin, and bulk budget collapse ([#4132](https://github.com/The-Vibe-Company/quivr/issues/4132)) ([9b52d6d](https://github.com/The-Vibe-Company/quivr/commit/9b52d6d152bdcb10164e796476747a867ab82cd2))
* **postgres:** bind single-field facet placeholders once and speed up facet misses ([#4129](https://github.com/The-Vibe-Company/quivr/issues/4129)) ([59dfb88](https://github.com/The-Vibe-Company/quivr/commit/59dfb88b5d85b2ec3fc6a44104bd4ca640a35dbf))


### Performance Improvements

* **check:** run check groups and guards side by side, add check-changed ([#4123](https://github.com/The-Vibe-Company/quivr/issues/4123)) ([3a00254](https://github.com/The-Vibe-Company/quivr/commit/3a00254c76cd6f5e879c23408984f8bbbbfc8b87))
* **rebuild:** batch rebuild publishing, cache step routing, and collapse per-record N+1 ([#4130](https://github.com/The-Vibe-Company/quivr/issues/4130)) ([9b544f4](https://github.com/The-Vibe-Company/quivr/commit/9b544f4b4d1b85132dc0ce947998b22705deaf43))
* **retrieval,text-embed:** decouple query encoding from ingestion pool and expand query LRU ([#4127](https://github.com/The-Vibe-Company/quivr/issues/4127)) ([f0cb429](https://github.com/The-Vibe-Company/quivr/commit/f0cb4295e401b630ebd4fc2d006f3c8a94bd207d))
* **weaviate,retrieval:** overlap query encoding with the keyword leg and collapse dense depth ladder ([#4131](https://github.com/The-Vibe-Company/quivr/issues/4131)) ([08e7cb4](https://github.com/The-Vibe-Company/quivr/commit/08e7cb4b264bedfaab4e932b4047fd2a4880220d))

## [2.7.1](https://github.com/The-Vibe-Company/quivr/compare/v2.7.0...v2.7.1) (2026-11-29)


### Performance Improvements

* **ingestion:** accelerate float32 plugin decode, tokenizer IPC, page cleanup, and bulk floor ([#4122](https://github.com/The-Vibe-Company/quivr/issues/4122)) ([6c382b7](https://github.com/The-Vibe-Company/quivr/commit/6c382b7e2676131447d849d676c00671023e0424))
* **postgres:** accelerate facets, space coverage, and hydration ([#4120](https://github.com/The-Vibe-Company/quivr/issues/4120)) ([4321d4a](https://github.com/The-Vibe-Company/quivr/commit/4321d4a71e2dbfc0fb5be984a2c8d0a1404f0282))
* **postgres:** fix rebuild auto-activation, validation churn, and lock starvation ([#4118](https://github.com/The-Vibe-Company/quivr/issues/4118)) ([9c19f40](https://github.com/The-Vibe-Company/quivr/commit/9c19f409c425bfb745355b2891edf613f1698001))

## [2.7.0](https://github.com/The-Vibe-Company/quivr/compare/v2.6.1...v2.7.0) (2026-11-29)


### Features

* **web:** add Demo Tester Army endpoint and Playwright canary suite ([#4114](https://github.com/The-Vibe-Company/quivr/issues/4114)) ([123f5c1](https://github.com/The-Vibe-Company/quivr/commit/123f5c1ecf65d9f48fdddc95b282a9e804901a1d))


### Bug Fixes

* **web:** prevent mobile portrait photo overflow and harden tester army rail sweep ([#4116](https://github.com/The-Vibe-Company/quivr/issues/4116)) ([caecc31](https://github.com/The-Vibe-Company/quivr/commit/caecc311135395a6167aacf806812e3956dc6363))

## [2.6.1](https://github.com/The-Vibe-Company/quivr/compare/v2.6.0...v2.6.1) (2026-11-29)


### Bug Fixes

* **web:** polish Explorer after Challenger audit: a11y targets, gallery semantics, dead code ([#4112](https://github.com/The-Vibe-Company/quivr/issues/4112)) ([72e9aec](https://github.com/The-Vibe-Company/quivr/commit/72e9aecb55dedb7f7afda34040f3dd5404354e7a))
* **web:** prevent stale-cursor loadMore on Explorer mode switch and harden cold image browse ([#4111](https://github.com/The-Vibe-Company/quivr/issues/4111)) ([5932b08](https://github.com/The-Vibe-Company/quivr/commit/5932b0896de456b3be0009d1aabc3abebb8f9f65))

## [2.6.0](https://github.com/The-Vibe-Company/quivr/compare/v2.5.2...v2.6.0) (2026-11-29)


### Features

* **web:** integrate redesigned multimodal Explorer and retire Images tab ([#4108](https://github.com/The-Vibe-Company/quivr/issues/4108)) ([2ba3ec9](https://github.com/The-Vibe-Company/quivr/commit/2ba3ec984e4cb4401635d98daab6b2d450db7923))
* **web:** support unified multimodal search in Explorer facade ([#4106](https://github.com/The-Vibe-Company/quivr/issues/4106)) ([c7a9261](https://github.com/The-Vibe-Company/quivr/commit/c7a9261c3e97d138d13759a79574cfd7847da301))


### Bug Fixes

* **retrieval,web:** scope plugin modality checks to target routes and harden mixed-corpus fan-out ([#4109](https://github.com/The-Vibe-Company/quivr/issues/4109)) ([8ceb416](https://github.com/The-Vibe-Company/quivr/commit/8ceb41608a9ac36104c4d0b5874879bffe01100e))

## [2.5.2](https://github.com/The-Vibe-Company/quivr/compare/v2.5.1...v2.5.2) (2026-11-29)


### Bug Fixes

* **retrieval,web:** raise retrieval deadlines and Explorer timeouts ([#4103](https://github.com/The-Vibe-Company/quivr/issues/4103)) ([bb97101](https://github.com/The-Vibe-Company/quivr/commit/bb971014ff702405024706ea5c8a990caef611a8))

## [2.5.1](https://github.com/The-Vibe-Company/quivr/compare/v2.5.0...v2.5.1) (2026-11-29)


### Bug Fixes

* **web:** handle mixed text-only and multimodal corpora on Images page ([#4101](https://github.com/The-Vibe-Company/quivr/issues/4101)) ([3766311](https://github.com/The-Vibe-Company/quivr/commit/3766311271eb5de57e9183d4abd4e594cc15a675))

## [2.5.0](https://github.com/The-Vibe-Company/quivr/compare/v2.4.1...v2.5.0) (2026-11-29)


### Features

* **deploy:** bundle image-metadata and object-storage-prefix in multicall binaries ([#4090](https://github.com/The-Vibe-Company/quivr/issues/4090)) ([270a3ea](https://github.com/The-Vibe-Company/quivr/commit/270a3eadab12f19a5146abdc9c9c70ce865310f5))
* **modal:** enable multimodal image and text encoding on embeddinggemma-2 ([#4089](https://github.com/The-Vibe-Company/quivr/issues/4089)) ([ae00e30](https://github.com/The-Vibe-Company/quivr/commit/ae00e303ab6fb35d85e31fb68e5b40a571c0888a))
* **multimodal:** add HTTP image query, modality filter, and post-recheck media thumbnails ([#4099](https://github.com/The-Vibe-Company/quivr/issues/4099)) ([74d0ed3](https://github.com/The-Vibe-Company/quivr/commit/74d0ed31d989a024ba6db28407f15d6537435168))
* **multimodal:** add image preview derivative, Stage-1 fast lexical, and text-embed image indexing ([#4098](https://github.com/The-Vibe-Company/quivr/issues/4098)) ([164e145](https://github.com/The-Vibe-Company/quivr/commit/164e1458392fef03e4a6cbdf03b700729425e36a))
* **multimodal:** add Plugin API 0.23.0 multimodal contracts and Weaviate modality projection ([#4093](https://github.com/The-Vibe-Company/quivr/issues/4093)) ([4845268](https://github.com/The-Vibe-Company/quivr/commit/484526829f7bb04ed67a7837c44555016601ab44))
* **newsml-g2:** extract photo captions and remoteContent rendition metadata ([#4088](https://github.com/The-Vibe-Company/quivr/issues/4088)) ([3de26e3](https://github.com/The-Vibe-Company/quivr/commit/3de26e34d723b4b1ee16f4f7aaf47135d31cbb72))
* **newsroom-retrieve:** add multimodal v0.3.0 retrieval with per-modality calibration ([#4097](https://github.com/The-Vibe-Company/quivr/issues/4097)) ([553d0e9](https://github.com/The-Vibe-Company/quivr/commit/553d0e900e72dd7ec9b1d6b997766508cbe44c7c))
* **web:** add dedicated Images page with Text-to-Image and Image-to-Image search ([#4100](https://github.com/The-Vibe-Company/quivr/issues/4100)) ([3344109](https://github.com/The-Vibe-Company/quivr/commit/33441095032bee6790e47f1a93381d28bd500d7b))
* **web:** add image upload endpoint, UploadImage modal, and S3 images preset ([#4094](https://github.com/The-Vibe-Company/quivr/issues/4094)) ([0dcaf67](https://github.com/The-Vibe-Company/quivr/commit/0dcaf672d96a529f95a1b8323e1379f1831e0ace))
* **web:** show image thumbnails, EXIF metadata, and modality filter in Explorer ([#4095](https://github.com/The-Vibe-Company/quivr/issues/4095)) ([d44d9e8](https://github.com/The-Vibe-Company/quivr/commit/d44d9e868a66fd39943abb7bbe201f2640773b09))
* **web:** stream image part content and describe image records ([#4091](https://github.com/The-Vibe-Company/quivr/issues/4091)) ([a9bb387](https://github.com/The-Vibe-Company/quivr/commit/a9bb38788528321d001694363b0674d87283e7f4))


### Bug Fixes

* **modal:** unify text and image encoding into single [@modal](https://github.com/modal).batched method ([#4096](https://github.com/The-Vibe-Company/quivr/issues/4096)) ([b28a073](https://github.com/The-Vibe-Company/quivr/commit/b28a0735ddf7ed8f2d6ee264e4ed5ed18a7c5599))

## [2.4.1](https://github.com/The-Vibe-Company/quivr/compare/v2.4.0...v2.4.1) (2026-11-28)


### Bug Fixes

* **web:** fall back to lexical search in Explorer on model_unavailable ([#4086](https://github.com/The-Vibe-Company/quivr/issues/4086)) ([67bba7c](https://github.com/The-Vibe-Company/quivr/commit/67bba7cf9a0df95526ec2c585b68e956017ca9f4))

## [2.4.0](https://github.com/The-Vibe-Company/quivr/compare/v2.3.1...v2.4.0) (2026-11-28)


### Features

* **multimodal:** add image blob parts, engine-owned derivatives, rich image normalizer, and ACL content endpoint ([#4084](https://github.com/The-Vibe-Company/quivr/issues/4084)) ([bd61fd8](https://github.com/The-Vibe-Company/quivr/commit/bd61fd8259d8abdeeb1dff7a4ae22048f60861b9))


### Performance Improvements

* **backfill,workqueue:** batch backfill coverage/publish and add process-wide AIMD BulkLimiter ([#4082](https://github.com/The-Vibe-Company/quivr/issues/4082)) ([ab9635b](https://github.com/The-Vibe-Company/quivr/commit/ab9635b31d26bb3f49a6a6c71f6d94ab55e41474))
* **content:** eliminate vector file S3 readback and add batched canonical version reader ([#4078](https://github.com/The-Vibe-Company/quivr/issues/4078)) ([50fba15](https://github.com/The-Vibe-Company/quivr/commit/50fba1524f1818399238952043ab02c03b0f58d8))
* **modal,eval:** add dynamic rerank batching, fast multilingual rerankers, and Pareto sweep harness ([#4081](https://github.com/The-Vibe-Company/quivr/issues/4081)) ([294cb0b](https://github.com/The-Vibe-Company/quivr/commit/294cb0b5a79ff7a6bf2a5ed44170cc21ee0f49ba))
* **newsroom-retrieve:** gate recall band by limit, add 3-tier adaptive cascade, and bound rerank fallback ([#4074](https://github.com/The-Vibe-Company/quivr/issues/4074)) ([46dd94a](https://github.com/The-Vibe-Company/quivr/commit/46dd94a70505dc21e1c603ef2280fef97a4e1234))
* **rebuild:** pipeline fetch-embed-publish, batch rebuild cover/metadata, and remove 200ms step sleep ([#4083](https://github.com/The-Vibe-Company/quivr/issues/4083)) ([364781d](https://github.com/The-Vibe-Company/quivr/commit/364781dce82a34a11de47042a597344ffb740129))
* **text-embed:** batch paged segments, deduplicate tokenization, reuse HTTP pool, and add query-first AIMD ([#4075](https://github.com/The-Vibe-Company/quivr/issues/4075)) ([d10d8ac](https://github.com/The-Vibe-Company/quivr/commit/d10d8acc6cbf63de7f9e1e3e33c83405aa2cfb6a))
* **weaviate:** add unified PublishDocuments batching and bulk-class gRPC write isolation ([#4076](https://github.com/The-Vibe-Company/quivr/issues/4076)) ([56ce0d9](https://github.com/The-Vibe-Company/quivr/commit/56ce0d9ac400614fe677339f81704a613ef1eb5e))

## [2.3.1](https://github.com/The-Vibe-Company/quivr/compare/v2.3.0...v2.3.1) (2026-11-28)


### Bug Fixes

* **core:** clean up dead ingest mapper, MaxBytesError precedence, racy retry sleep, and zero-delta flush ([#4068](https://github.com/The-Vibe-Company/quivr/issues/4068)) ([ebcb3d5](https://github.com/The-Vibe-Company/quivr/commit/ebcb3d5eac7b5b2579f06af5f3ad24c4ec1aeaed))
* **orchestration:** detach retry context on attempt timeout and bound workqueue pool pressure ([#4067](https://github.com/The-Vibe-Company/quivr/issues/4067)) ([3ee5390](https://github.com/The-Vibe-Company/quivr/commit/3ee5390c56bdcb1b3e518bc6d00796ec973bf293))
* **weaviate:** remove test hook, drop sleeps, and harden jsonStream RFC-8259 parity ([#4072](https://github.com/The-Vibe-Company/quivr/issues/4072)) ([72db75b](https://github.com/The-Vibe-Company/quivr/commit/72db75b34d5d23a1083fee4600e80baf375cbd77))


### Performance Improvements

* **httpapi:** eliminate double search decode, add 503 panic guard, and verify fault matrix ([#4064](https://github.com/The-Vibe-Company/quivr/issues/4064)) ([a9960b5](https://github.com/The-Vibe-Company/quivr/commit/a9960b532be98e669b7b94e1108389f544b37253))
* **httpapi:** single-pass batch decode and bounded ingest admission ([#4056](https://github.com/The-Vibe-Company/quivr/issues/4056)) ([167b871](https://github.com/The-Vibe-Company/quivr/commit/167b871e59ede60379d807401c39f1fdfce54df3))
* **ingestion:** decouple Stage-2 enrichment from Stage-1 receipt slots ([#4054](https://github.com/The-Vibe-Company/quivr/issues/4054)) ([b061669](https://github.com/The-Vibe-Company/quivr/commit/b061669f5b40e414046ec90adadf8153c95c75ad))
* **pluginhttp:** cache incremental search transcripts, presize devhost reads, and add transport breaker ([#4066](https://github.com/The-Vibe-Company/quivr/issues/4066)) ([c6ada4a](https://github.com/The-Vibe-Company/quivr/commit/c6ada4a68cdd1a32e55c297c7e3b12b9fc76ae61))
* **postgres:** batch segment and compact-embedding writes with sorted unnest ([#4063](https://github.com/The-Vibe-Company/quivr/issues/4063)) ([086339b](https://github.com/The-Vibe-Company/quivr/commit/086339b8fe209644df51d08716032138db9442a3))
* **postgres:** collapse search control-plane queries, singleflight visibility snapshots, and harden hydrate shards ([#4070](https://github.com/The-Vibe-Company/quivr/issues/4070)) ([f0e1afa](https://github.com/The-Vibe-Company/quivr/commit/f0e1afa8e4ecc9c2d28b1c9b32cd5455d09439a8))
* **postgres:** cut accept replay round trips and harden deadlock retry ([#4057](https://github.com/The-Vibe-Company/quivr/issues/4057)) ([165b7fb](https://github.com/The-Vibe-Company/quivr/commit/165b7fb615050295ec2f93ae3fd501c7e7fe89f6))
* **retrieval:** parallelize route resolution, add panic recovery, and dedupe ACL fallbacks ([#4062](https://github.com/The-Vibe-Company/quivr/issues/4062)) ([4cd439e](https://github.com/The-Vibe-Company/quivr/commit/4cd439ea9ad1be87ca41d20494207e52e3754d9e))
* **retrieval:** scale QueryVectorCache hit path and harden panic/outage resilience ([#4059](https://github.com/The-Vibe-Company/quivr/issues/4059)) ([008c572](https://github.com/The-Vibe-Company/quivr/commit/008c5728479bdfb46a0aeae814aeb777df4d60f5))
* **s3:** skip redundant readback on verified put and use sized reads ([#4055](https://github.com/The-Vibe-Company/quivr/issues/4055)) ([10c491a](https://github.com/The-Vibe-Company/quivr/commit/10c491a1e91c7ff158b96abf99ef9a5210e6eef6))
* **weaviate:** add gRPC connection pool, error classification, and circuit breaker ([#4058](https://github.com/The-Vibe-Company/quivr/issues/4058)) ([4b442f0](https://github.com/The-Vibe-Company/quivr/commit/4b442f00e0d38f9441bfed17d77fa319245971c3))
* **weaviate:** optimize HTTP decode, filter rendering, parallel visibility, and panic safety ([#4065](https://github.com/The-Vibe-Company/quivr/issues/4065)) ([65bce5d](https://github.com/The-Vibe-Company/quivr/commit/65bce5d723ea51ed310740ec57214adcab5c9ed8))
* **weaviate:** retry only failed batch objects and parallelize lost-response verification ([#4071](https://github.com/The-Vibe-Company/quivr/issues/4071)) ([c01b00a](https://github.com/The-Vibe-Company/quivr/commit/c01b00a282dd9b66a4bdfff8334237c055fd87cd))

## [2.3.0](https://github.com/The-Vibe-Company/quivr/compare/v2.2.0...v2.3.0) (2026-11-28)


### Features

* **core:** harden search reliability, observability, and bulk ingestion ([#4046](https://github.com/The-Vibe-Company/quivr/issues/4046)) ([545ecca](https://github.com/The-Vibe-Company/quivr/commit/545ecca34a5ce30cb4d1a18a95f10da60412c6d7))
* **deploy:** bundle newsroom-retrieve and add generic Modal reranker app ([#4051](https://github.com/The-Vibe-Company/quivr/issues/4051)) ([9ff47d0](https://github.com/The-Vibe-Company/quivr/commit/9ff47d04fc64238efee74d1210fa69070df08601))
* **enrichment:** add opt-in async Phase-2 lexical enrichment ([#4052](https://github.com/The-Vibe-Company/quivr/issues/4052)) ([9ddc9e9](https://github.com/The-Vibe-Company/quivr/commit/9ddc9e9408e582acf171cfb328c9a6ac076b243d))
* **plugins:** add newsroom-retrieve, rename hosted-embed to text-embed with newsroom packing, and add guide ([#4043](https://github.com/The-Vibe-Company/quivr/issues/4043)) ([774957d](https://github.com/The-Vibe-Company/quivr/commit/774957d7cfb97282d21b2ff9778c02bb1582ee65))
* **plugins:** add Plugin API 0.21.0 rich retrieval contract and deep candidate pools ([#4045](https://github.com/The-Vibe-Company/quivr/issues/4045)) ([70d201b](https://github.com/The-Vibe-Company/quivr/commit/70d201b55169d2e774210f519b7b6377d64c37b7))
* **plugins:** upgrade newsroom.retrieve to Plugin API 0.21.0 ([#4053](https://github.com/The-Vibe-Company/quivr/issues/4053)) ([1a53be8](https://github.com/The-Vibe-Company/quivr/commit/1a53be84c34fe530c1715f6097b3fc3dfcb1e237))


### Performance Improvements

* **search:** parallelize multi-request rounds, coalesce hydration, and fix BM25F/rerank quick wins ([#4044](https://github.com/The-Vibe-Company/quivr/issues/4044)) ([217af70](https://github.com/The-Vibe-Company/quivr/commit/217af706f8bd2469b1d172392e691de8b655a32e))

## [2.2.0](https://github.com/The-Vibe-Company/quivr/compare/v2.1.1...v2.2.0) (2026-11-27)


### Features

* **eval:** add TREC scoring and judgment diagnostics ([#4036](https://github.com/The-Vibe-Company/quivr/issues/4036)) ([0acaf49](https://github.com/The-Vibe-Company/quivr/commit/0acaf492c1fe1dcffd69f01b8498e3101d7bce06))
* **eval:** support corpus reuse, corpus config, and multi-plugin retrieval evaluation ([#4040](https://github.com/The-Vibe-Company/quivr/issues/4040)) ([066e78d](https://github.com/The-Vibe-Company/quivr/commit/066e78df719f25b195ccd069c2d232e71c1e0659))
* **plugins:** add generic HTTP cross-encoder reranking retrieval plugin ([#4037](https://github.com/The-Vibe-Company/quivr/issues/4037)) ([85a2f02](https://github.com/The-Vibe-Company/quivr/commit/85a2f028a62357377c5c8d47c0488787bc8209c9))
* **plugins:** add retrieval plugin scaffold template ([#4038](https://github.com/The-Vibe-Company/quivr/issues/4038)) ([0371d46](https://github.com/The-Vibe-Company/quivr/commit/0371d46dbbbc99911ab78c7a672c2df55cb03635))

## [2.1.1](https://github.com/The-Vibe-Company/quivr/compare/v2.1.0...v2.1.1) (2026-11-27)


### Performance Improvements

* **postgres:** shard large hydration batches across pool connections ([#4034](https://github.com/The-Vibe-Company/quivr/issues/4034)) ([e9cbe98](https://github.com/The-Vibe-Company/quivr/commit/e9cbe98f36052a77679524819eefbac1c884b690))
* **retrieval:** coalesce legacy multi-part hydration and back off failed coverage refreshes ([#4032](https://github.com/The-Vibe-Company/quivr/issues/4032)) ([1e5d28c](https://github.com/The-Vibe-Company/quivr/commit/1e5d28c054e615a787aa7d84c294c0622ed71064))

## [2.1.0](https://github.com/The-Vibe-Company/quivr/compare/v2.0.3...v2.1.0) (2026-11-26)


### Features

* **api:** separate /v0/admin/* onto a dedicated internal admin listener ([#4011](https://github.com/The-Vibe-Company/quivr/issues/4011)) ([805021c](https://github.com/The-Vibe-Company/quivr/commit/805021cebeead309f5507d2d4c1d9c270f15cb63))
* **audit:** record access refusals and filter by actor ([#4006](https://github.com/The-Vibe-Company/quivr/issues/4006)) ([290ba33](https://github.com/The-Vibe-Company/quivr/commit/290ba3314df1740cb084f186bdf3db9ec7873c19))
* **bench:** add reproducible cold/warm search and ingestion perf harness ([#4012](https://github.com/The-Vibe-Company/quivr/issues/4012)) ([4af59a4](https://github.com/The-Vibe-Company/quivr/commit/4af59a46b6fa9e25a00f0523f26ddf9aa5d6a914))
* **config:** inject secrets outside runtime JSON ([#4007](https://github.com/The-Vibe-Company/quivr/issues/4007)) ([14518f3](https://github.com/The-Vibe-Company/quivr/commit/14518f3b41ba41ed99953c3d3adccd7c88ac28d0))
* **deploy:** run Temporal on PostgreSQL across production IaC profiles ([#4009](https://github.com/The-Vibe-Company/quivr/issues/4009)) ([31b67b9](https://github.com/The-Vibe-Company/quivr/commit/31b67b9ead4a4c899b0e80eb6885ea8e58d7ba39))
* **plugins:** add object-storage-prefix connector and cross-modal image ([307d8de](https://github.com/The-Vibe-Company/quivr/commit/307d8de192a776eb5ebce9a195591b94184eb79d))
* **plugins:** add object-storage-prefix connector and cross-modal image enrichment ([#4015](https://github.com/The-Vibe-Company/quivr/issues/4015)) ([307d8de](https://github.com/The-Vibe-Company/quivr/commit/307d8de192a776eb5ebce9a195591b94184eb79d))
* **plugins:** harden Go and Python SDK servers and emit manifest digest header ([#4008](https://github.com/The-Vibe-Company/quivr/issues/4008)) ([b2d543f](https://github.com/The-Vibe-Company/quivr/commit/b2d543ff3f7810a04b6cde8879c13d02e1ca6d54))
* **postgres:** support DBA-managed PostgreSQL 17 ([#4004](https://github.com/The-Vibe-Company/quivr/issues/4004)) ([5cf39ee](https://github.com/The-Vibe-Company/quivr/commit/5cf39ee89011ec510ec1d945998104bffff56d71))
* **retrieval:** add AIMD search admission limiter and graceful deep-to-default degradation ([#4021](https://github.com/The-Vibe-Company/quivr/issues/4021)) ([44f359d](https://github.com/The-Vibe-Company/quivr/commit/44f359d593aa70cbc447757182e6ffeaed1bd2d0))
* **search:** expose Server-Timing, X-Correlation-ID and per-phase p50/p95 in Admin ([#4002](https://github.com/The-Vibe-Company/quivr/issues/4002)) ([3811f6f](https://github.com/The-Vibe-Company/quivr/commit/3811f6fc0e60af09470f0760003b8dc6a027183a))
* **visibility:** enforce source grants and record ACL across read routes ([#4030](https://github.com/The-Vibe-Company/quivr/issues/4030)) ([f2b0583](https://github.com/The-Vibe-Company/quivr/commit/f2b0583e3c6188a78eedd2e172c211ec2d79bc6e))
* **weaviate:** add gRPC transport and unified segment objects ([#4026](https://github.com/The-Vibe-Company/quivr/issues/4026)) ([e20bc37](https://github.com/The-Vibe-Company/quivr/commit/e20bc37cb88efba42abf4108e60f4dec7e13609e))
* **weaviate:** add native projection tenants and cross-corpus RRF ([#4029](https://github.com/The-Vibe-Company/quivr/issues/4029)) ([cae9c78](https://github.com/The-Vibe-Company/quivr/commit/cae9c783b55b71abb39b0ad71ec7b29ead39e845))


### Bug Fixes

* **ci:** harden SDK, scripts, workflows and admin search-phases from audit ([#4028](https://github.com/The-Vibe-Company/quivr/issues/4028)) ([4b95ea1](https://github.com/The-Vibe-Company/quivr/commit/4b95ea1e2dd8a437bbfb2c84de22ec804265684a))
* **deploy:** count multi-tenant Weaviate objects in lifecycle and reset ([#4031](https://github.com/The-Vibe-Company/quivr/issues/4031)) ([64e964f](https://github.com/The-Vibe-Company/quivr/commit/64e964f4040243a35e60ce1ff1aa77a8923fffe9))
* **deploy:** reconcile Weaviate drift on Azure vector hosts ([#4005](https://github.com/The-Vibe-Company/quivr/issues/4005)) ([2119e71](https://github.com/The-Vibe-Company/quivr/commit/2119e7185b8404ecb7aa86ce04d358aad52cddad))
* **engine:** harden AIMD admission, multimodal FK, Weaviate replay, security and plugin edge cases ([#4027](https://github.com/The-Vibe-Company/quivr/issues/4027)) ([13c6fcc](https://github.com/The-Vibe-Company/quivr/commit/13c6fcc207940b19e39de1ceab9655dd60a66ae7))
* **retrieval:** score top-K item passages with information density and BM25 ([#4025](https://github.com/The-Vibe-Company/quivr/issues/4025)) ([cc8e28a](https://github.com/The-Vibe-Company/quivr/commit/cc8e28a9982ed428c101685482c97f30e3311c20))


### Performance Improvements

* **devx:** cache local Go plugin binaries and add fast dev profile ([#4010](https://github.com/The-Vibe-Company/quivr/issues/4010)) ([4a12148](https://github.com/The-Vibe-Company/quivr/commit/4a12148ad365bf71f927f975233c826a0785236a))
* **hydration:** add bounded content-addressed text blob LRU cache and merge packed-source SQL ([#4019](https://github.com/The-Vibe-Company/quivr/issues/4019)) ([7aea34c](https://github.com/The-Vibe-Company/quivr/commit/7aea34c336352afdb4b1b425a14a045f18e2ca68))
* **plugins:** cache discovery and raise HTTP idle connection pool ([#4003](https://github.com/The-Vibe-Company/quivr/issues/4003)) ([18efd22](https://github.com/The-Vibe-Company/quivr/commit/18efd22137aff57372f30f658e3c53804abd1b99))
* **query-encoder:** replace PyTorch FP32 CPU encoder with quantized ONNX Runtime ([#4020](https://github.com/The-Vibe-Company/quivr/issues/4020)) ([e9eaf43](https://github.com/The-Vibe-Company/quivr/commit/e9eaf43c89f547d4afac241efade2328beef8888))
* **retrieval:** coalesce and cache query encodings ([#4018](https://github.com/The-Vibe-Company/quivr/issues/4018)) ([2661a93](https://github.com/The-Vibe-Company/quivr/commit/2661a93eb630f7a5aff783e280e89661f3ec0be1))
* **retrieval:** parallelize Weaviate item search ([#4017](https://github.com/The-Vibe-Company/quivr/issues/4017)) ([ec23304](https://github.com/The-Vibe-Company/quivr/commit/ec2330406dd801a2ddee131a84edf44ae41efb0f))
* **storage:** pack normalized text per version ([#4022](https://github.com/The-Vibe-Company/quivr/issues/4022)) ([edb55db](https://github.com/The-Vibe-Company/quivr/commit/edb55dbd46e9e071657198c9660485bbb8228710))
* **weaviate:** batch projection writes and reconciliation ([#4016](https://github.com/The-Vibe-Company/quivr/issues/4016)) ([db300fe](https://github.com/The-Vibe-Company/quivr/commit/db300fe1f747df54d7591d1e163a4e2d2f5b2a1b))

## [2.0.3](https://github.com/The-Vibe-Company/quivr/compare/v2.0.2...v2.0.3) (2026-11-16)


### Bug Fixes

* **demo:** make idempotency keys without crypto.randomUUID over plain HTTP ([#3991](https://github.com/The-Vibe-Company/quivr/issues/3991)) ([890b968](https://github.com/The-Vibe-Company/quivr/commit/890b9689ca5a8b8a422be7017aa29522a259fe5f))
* **demo:** pin alerts to the plugin version the core serves ([#3980](https://github.com/The-Vibe-Company/quivr/issues/3980)) ([25e4edf](https://github.com/The-Vibe-Company/quivr/commit/25e4edf083c0fcd115ee952a048444de646604fd))
* **images:** build on Go 1.27.4 and patch zlib and brotli in Postgres and SeaweedFS ([#3992](https://github.com/The-Vibe-Company/quivr/issues/3992)) ([b29e919](https://github.com/The-Vibe-Company/quivr/commit/b29e91957dfa9f12720478f344f628ea922d0101))

## [2.0.2](https://github.com/The-Vibe-Company/quivr/compare/v2.0.1...v2.0.2) (2026-10-30)


### Bug Fixes

* **deploy:** pin Weaviate 1.39.14 for filtered-search panics and RQ memory ([#3976](https://github.com/The-Vibe-Company/quivr/issues/3976)) ([90d7d88](https://github.com/The-Vibe-Company/quivr/commit/90d7d88e3f4287a0fa648834dbc1546ae2569cd4))

## [2.0.1](https://github.com/The-Vibe-Company/quivr/compare/v2.0.0...v2.0.1) (2026-10-30)


### Bug Fixes

* **deploy:** pin Weaviate 1.39.13 for CVE-2026-111943 ([#3973](https://github.com/The-Vibe-Company/quivr/issues/3973)) ([191d35f](https://github.com/The-Vibe-Company/quivr/commit/191d35f195c087852b5387e0887def9b95435bb8))
* **images:** rebase on Python 3.12.16 and patch brotli in TEI ([#3974](https://github.com/The-Vibe-Company/quivr/issues/3974)) ([84e5c4e](https://github.com/The-Vibe-Company/quivr/commit/84e5c4ec5a45077952326d6387bf434d6dd175f9))

## [2.0.0](https://github.com/The-Vibe-Company/quivr/compare/v2.0.0-alpha.7...v2.0.0) (2026-10-29)


### Features

* **docs-site:** add PostHog analytics to the documentation site ([#3954](https://github.com/The-Vibe-Company/quivr/issues/3954)) ([1f72133](https://github.com/The-Vibe-Company/quivr/commit/1f72133e27e1cc0a7a05fb35a93df0f9e33136c4))


### Bug Fixes

* **autoscaling:** scale bulk workers at connector prefetch bound ([#3952](https://github.com/The-Vibe-Company/quivr/issues/3952)) ([8a58f13](https://github.com/The-Vibe-Company/quivr/commit/8a58f134b60c0ce647b59e95e46458560a52bcbb))
* **queues:** preserve bounded snapshots during continuous imports ([#3951](https://github.com/The-Vibe-Company/quivr/issues/3951)) ([90e7c63](https://github.com/The-Vibe-Company/quivr/commit/90e7c6389610eee01f3786d58f16d3426707a4f1))
* **release:** check out before downloading signed images in publish ([#3971](https://github.com/The-Vibe-Company/quivr/issues/3971)) ([313f51e](https://github.com/The-Vibe-Company/quivr/commit/313f51e361b737f7986522493e26f0f1fa411ef7))
* **search:** restore buffers and bound hydration after restart ([#3953](https://github.com/The-Vibe-Company/quivr/issues/3953)) ([ec80407](https://github.com/The-Vibe-Company/quivr/commit/ec80407fe05828729efb00665d1e026a0a5b1cb2))
* **security:** build with Go 1.27.3 and patch vulnerable dependencies ([#3967](https://github.com/The-Vibe-Company/quivr/issues/3967)) ([426bc62](https://github.com/The-Vibe-Company/quivr/commit/426bc62b4ef368fa858ca6a435133610be3fe954))


### Miscellaneous Chores

* **release:** prepare Quivr 2.0.0 ([#3968](https://github.com/The-Vibe-Company/quivr/issues/3968)) ([5bb5690](https://github.com/The-Vibe-Company/quivr/commit/5bb56905eeaae51e95ad6e5b7822b80220004f2b))

## [2.0.0-alpha.7](https://github.com/The-Vibe-Company/quivr/compare/v2.0.0-alpha.6...v2.0.0-alpha.7) (2026-10-13)


### ⚠ BREAKING CHANGES

* **storage:** In-place upgrades from `2.0.0-alpha.6` and earlier are unsupported. Reset the installation, or export data using the old installation and re-import into a fresh one. The existing Commitizen  footer records this for release-please; CHANGELOG.md is untouched.
* **queues:** In-place upgrades from 2.0.0-alpha.6 and older are unsupported. Reset the installation, or export the data and re-import it. Rebuild operations no longer report `indexed` or `vectors_reused`.
* **routing:** Plugin activation, plan rollback and vector space promotion return `202 Accepted` with an Operation and `Location`, replacing the immediate `200` plan or promotion response. Follow the Operation with the same `plugins:admin` key. Successful results appear in `admin`; background discovery and coverage errors appear in `errors` ([#3910](https://github.com/The-Vibe-Company/quivr/issues/3910)).

### Features

* **admin:** say when no alert applies to a document ([#3872](https://github.com/The-Vibe-Company/quivr/issues/3872)) ([c67f4ac](https://github.com/The-Vibe-Company/quivr/commit/c67f4ac89b0705a576e3e406cf0818cb42a3378c))
* **autoscaler:** select the replica backend from configuration ([#3877](https://github.com/The-Vibe-Company/quivr/issues/3877)) ([e21e84d](https://github.com/The-Vibe-Company/quivr/commit/e21e84d66fa5bbd360123e8426abb7084a6f3b08))
* **changes:** publish independent record writes in parallel ([#3946](https://github.com/The-Vibe-Company/quivr/issues/3946)) ([8c9ec6d](https://github.com/The-Vibe-Company/quivr/commit/8c9ec6daa784c52cfcfe97c433ca675c370e0667))
* **content:** add running corpus document totals ([#3927](https://github.com/The-Vibe-Company/quivr/issues/3927)) ([3a4e626](https://github.com/The-Vibe-Company/quivr/commit/3a4e626d61b39ae31f4df2b9b998e533af96a93b))
* **deploy:** add dedicated Azure vector host ([67a6c0e](https://github.com/The-Vibe-Company/quivr/commit/67a6c0e9f345645bddfaaefbf3445b768b7b18b8))
* **deploy:** reset installations and apply source declarations ([#3911](https://github.com/The-Vibe-Company/quivr/issues/3911)) ([c11a893](https://github.com/The-Vibe-Company/quivr/commit/c11a8930a458a40b1b4a1a02e608727cb0a9c006))
* **deploy:** run a complete CPU stack with Compose ([ea68536](https://github.com/The-Vibe-Company/quivr/commit/ea6853658a1d5d4f09cd20ff42c8d2a92c1e08a9))
* **deploy:** ship declarative infrastructure profiles and drift checks ([#3909](https://github.com/The-Vibe-Company/quivr/issues/3909)) ([a863db8](https://github.com/The-Vibe-Company/quivr/commit/a863db86fbee089e21c79de7838b3b2d7be7761a))
* **explorer:** show each filter as soon as its fast count arrives ([#3904](https://github.com/The-Vibe-Company/quivr/issues/3904)) ([9bfb469](https://github.com/The-Vibe-Company/quivr/commit/9bfb4690185ba06b79623f0026a3ffbcfa511fbd))
* **facets:** answer fast facet counts from snapshots or samples ([#3902](https://github.com/The-Vibe-Company/quivr/issues/3902)) ([8d34e53](https://github.com/The-Vibe-Company/quivr/commit/8d34e53fe40e603ec0f4ce05f9484b814dd88d72))
* **hosted-embed:** configure model prompts explicitly ([#3879](https://github.com/The-Vibe-Company/quivr/issues/3879)) ([135b78a](https://github.com/The-Vibe-Company/quivr/commit/135b78ace7567534b035795b4a4490a32b5d25cb))
* **hosted-embed:** prepare pinned tokenizers for any model ([#3893](https://github.com/The-Vibe-Company/quivr/issues/3893)) ([feeb89a](https://github.com/The-Vibe-Company/quivr/commit/feeb89a388e1abe78296bf85ae506a3b0490ed92))
* **metrics:** expose HTTP load and pool pressure ([#3870](https://github.com/The-Vibe-Company/quivr/issues/3870)) ([77686a5](https://github.com/The-Vibe-Company/quivr/commit/77686a57ebfe9e78a82cfd40f937ddeb2a618453))
* **monitoring:** allow subscriptions without webhook delivery ([#3884](https://github.com/The-Vibe-Company/quivr/issues/3884)) ([f8452a6](https://github.com/The-Vibe-Company/quivr/commit/f8452a6fa4bdcba5ab87f74ff1b2f075211a4c59))
* **postgres:** ship import tuning and configurable pools ([#3881](https://github.com/The-Vibe-Company/quivr/issues/3881)) ([4fbe125](https://github.com/The-Vibe-Company/quivr/commit/4fbe125e6eb7d09cb4070dc2036ec249a751a1e4))
* **queues:** maintain backlog totals with bounded reconciliation ([8e7c966](https://github.com/The-Vibe-Company/quivr/commit/8e7c9665ca9db1bc1d348a9af8e0dabdf4a48b1e))
* **routing:** run plugin switches as background operations ([#3910](https://github.com/The-Vibe-Company/quivr/issues/3910)) ([d89ef17](https://github.com/The-Vibe-Company/quivr/commit/d89ef1705e5c88265af81738fb1b99906d063ba0))
* **search:** choose keyword analyzers by name ([#3875](https://github.com/The-Vibe-Company/quivr/issues/3875)) ([ae97158](https://github.com/The-Vibe-Company/quivr/commit/ae97158fe1d1e5db73802166672fac47c55edb0d))
* **search:** compress every vector index and choose it per space ([#3859](https://github.com/The-Vibe-Company/quivr/issues/3859)) ([eabce1e](https://github.com/The-Vibe-Company/quivr/commit/eabce1edf15c025d8a878418c96346198bf4ef61))
* **weaviate:** support authenticated vector indexes ([dd022b2](https://github.com/The-Vibe-Company/quivr/commit/dd022b2ec7718ed9097f8256c9f60836a2af4dfb))


### Bug Fixes

* **routing:** prepare deployment routing changes in checkpointed batches while imports continue. Publish the final switch through one routing pointer. Rollback accepts missing coverage and retains outgoing searchable projections while recovery completes. Backfill scope counting runs outside the routing lock ([#3910](https://github.com/The-Vibe-Company/quivr/issues/3910)).
* **admin:** tag only versions a newer one replaced ([#3891](https://github.com/The-Vibe-Company/quivr/issues/3891)) ([0a9c0a0](https://github.com/The-Vibe-Company/quivr/commit/0a9c0a03b22a503f136f91fdf0be85088034fb17))
* **autoscaler:** read the Railway target from its own variable ([#3885](https://github.com/The-Vibe-Company/quivr/issues/3885)) ([828ad2b](https://github.com/The-Vibe-Company/quivr/commit/828ad2b69925d38e8ade29572c3585f0948ce4b6))
* **ci:** isolate metadata events from required checks ([#3932](https://github.com/The-Vibe-Company/quivr/issues/3932)) ([73703e1](https://github.com/The-Vibe-Company/quivr/commit/73703e113d51528254ca9b19c7ebad7f2b81c346))
* **ci:** recover existing image signatures and rerun scan caches ([#3944](https://github.com/The-Vibe-Company/quivr/issues/3944)) ([53a3a52](https://github.com/The-Vibe-Company/quivr/commit/53a3a528620cc88a2deceaa72fdb3b7c8630a533))
* **connectors:** drain archive backlogs with ingestion backpressure ([#3899](https://github.com/The-Vibe-Company/quivr/issues/3899)) ([cbc5d3b](https://github.com/The-Vibe-Company/quivr/commit/cbc5d3bc61653a78ce2d89cda83ba7e0f036dcff))
* **connectors:** resume an archive import interrupted mid-verification ([#3871](https://github.com/The-Vibe-Company/quivr/issues/3871)) ([2ef53e1](https://github.com/The-Vibe-Company/quivr/commit/2ef53e1b3e370e94b64d22b5e7cbd0500a5515ce))
* **content:** keep catalog and preview pages on ordered indexes ([#3907](https://github.com/The-Vibe-Company/quivr/issues/3907)) ([fe11102](https://github.com/The-Vibe-Company/quivr/commit/fe1110268dc1528701b9c54f7478a7d66ed775d3))
* **demo:** control polling in the dashboard retry test ([4e1806a](https://github.com/The-Vibe-Company/quivr/commit/4e1806a7db1582bb9b3700549cc010f342acbcc0))
* **demo:** keep the demo working after its databases are reset ([#3876](https://github.com/The-Vibe-Company/quivr/issues/3876)) ([834f8a1](https://github.com/The-Vibe-Company/quivr/commit/834f8a16caedfc4640a8bab0a6679bc8ce56f3f4))
* **deploy:** fall back to other GPU types for hosted embeddings ([5cdfcf7](https://github.com/The-Vibe-Company/quivr/commit/5cdfcf709da533c1a7cfe551dd6cc74e94e9a76b))
* **deploy:** finish Railway resets when stop is ineffective ([#3915](https://github.com/The-Vibe-Company/quivr/issues/3915)) ([dbf673a](https://github.com/The-Vibe-Company/quivr/commit/dbf673a8fc80ef9e8c7ae9f964e4647a19abfa4b))
* **deploy:** handle Azure disk responses and report safe failure context ([0336ffa](https://github.com/The-Vibe-Company/quivr/commit/0336ffa018d394ffe2b23f50c40ce347ed30e8c9))
* **deploy:** handle Railway volume attachment redeploys ([#3917](https://github.com/The-Vibe-Company/quivr/issues/3917)) ([3bb0abc](https://github.com/The-Vibe-Company/quivr/commit/3bb0abcb254875c86b7b2c7ab9e7b5ea03807f00))
* **deploy:** integrate authenticated reset clients ([82bf663](https://github.com/The-Vibe-Company/quivr/commit/82bf663bc921639fac3b62cb5e85ac2815448220))
* **deploy:** patch runtime images and publish loopback ports ([b8990f5](https://github.com/The-Vibe-Company/quivr/commit/b8990f5006ac11f252d604f6597a6a8a5dcd35c6))
* **deploy:** preserve Railway reset volume mount paths ([#3916](https://github.com/The-Vibe-Company/quivr/issues/3916)) ([5277d78](https://github.com/The-Vibe-Company/quivr/commit/5277d785dff9d121f94b762787fe9f69e10efe19))
* **deploy:** preserve selected roles and index node identity ([a57aa34](https://github.com/The-Vibe-Company/quivr/commit/a57aa34784eed8102eefa6b36b3d4381c5f96701))
* **eval:** preserve the first parallel provider failure ([#3858](https://github.com/The-Vibe-Company/quivr/issues/3858)) ([848ef4b](https://github.com/The-Vibe-Company/quivr/commit/848ef4b2ce9a80f3a639d8b8bae1dafaebd253ca))
* **hosted-embed:** keep tokenizer helpers alive after cancellation ([#3896](https://github.com/The-Vibe-Company/quivr/issues/3896)) ([1974e23](https://github.com/The-Vibe-Company/quivr/commit/1974e2331fb954ae274858e7b1f49fe5ac91867f))
* **ingestion:** restore packing across paragraph parts ([#3846](https://github.com/The-Vibe-Company/quivr/issues/3846)) ([db5a5ec](https://github.com/The-Vibe-Company/quivr/commit/db5a5ecfc6ee6ff4c1a8bc091396017e02b9b5f2))
* **ingestion:** retire pages after durable vector storage ([#3850](https://github.com/The-Vibe-Company/quivr/issues/3850)) ([8fc6e62](https://github.com/The-Vibe-Company/quivr/commit/8fc6e621495ea6830f179fd1439a3b10ebfea38f))
* **local:** stop the readiness wait when its process exits ([#3857](https://github.com/The-Vibe-Company/quivr/issues/3857)) ([768add8](https://github.com/The-Vibe-Company/quivr/commit/768add8c753e37e97f57671755af2e0ed41224f8))
* **migrate:** start the API when the schema is current and a lock is held ([#3868](https://github.com/The-Vibe-Company/quivr/issues/3868)) ([17b99d2](https://github.com/The-Vibe-Company/quivr/commit/17b99d25a2c1268ac86e7a3bdb1c9d3b6219a11e))
* **plugins:** calibrate vector alerts and bound rerank batches ([#3883](https://github.com/The-Vibe-Company/quivr/issues/3883)) ([c619c27](https://github.com/The-Vibe-Company/quivr/commit/c619c275a5b8f88ca9e71e3fc91a710c2c4d8628))
* **plugins:** keep pinned work serving through execution updates ([#3900](https://github.com/The-Vibe-Company/quivr/issues/3900)) ([240bcdf](https://github.com/The-Vibe-Company/quivr/commit/240bcdf35003d79eb4c28ecd09419ed83956dfa3))
* **plugins:** reserve the plugin port until the plugin binds it ([#3860](https://github.com/The-Vibe-Company/quivr/issues/3860)) ([2ecd427](https://github.com/The-Vibe-Company/quivr/commit/2ecd427d7f7de04761ad3b975c7388438db40b8e))
* **plugins:** retry pinned imports through upgrade outages ([#3864](https://github.com/The-Vibe-Company/quivr/issues/3864)) ([2137342](https://github.com/The-Vibe-Company/quivr/commit/2137342dc6dedfbd7bd91d720838222f41c916f9))
* **postgres:** bound compact coverage lookups ([#3851](https://github.com/The-Vibe-Company/quivr/issues/3851)) ([3bfe62a](https://github.com/The-Vibe-Company/quivr/commit/3bfe62a9a8cf36d330acfda201f7605ff07416a3))
* **postgres:** bound metadata page predicate work ([16d0909](https://github.com/The-Vibe-Company/quivr/commit/16d09099048a4377859415e7ccd8d41f8d7216e5))
* **postgres:** keep coverage and catalog reads indexed ([#3905](https://github.com/The-Vibe-Company/quivr/issues/3905)) ([53e7e51](https://github.com/The-Vibe-Company/quivr/commit/53e7e5147f9f510a980561ccf4cc19a655fc2adb))
* **postgres:** reduce contention on hot small tables ([#3874](https://github.com/The-Vibe-Company/quivr/issues/3874)) ([980ffec](https://github.com/The-Vibe-Company/quivr/commit/980ffec9e3cc79cc44c389ae0cfc7f8f74782ef9))
* **processing:** preserve baseline retry causes and share overload cooldown ([#3890](https://github.com/The-Vibe-Company/quivr/issues/3890)) ([52bde62](https://github.com/The-Vibe-Company/quivr/commit/52bde62a181ee6e33629d326445d15b8475e8a44))
* **processing:** settle enrichment for unowned routed spaces ([#3855](https://github.com/The-Vibe-Company/quivr/issues/3855)) ([c46b585](https://github.com/The-Vibe-Company/quivr/commit/c46b5853bc8eae63600866007d93bdb4a2a9d095))
* **purge:** reclaim abandoned coverage and orphan pages ([#3901](https://github.com/The-Vibe-Company/quivr/issues/3901)) ([7516d1c](https://github.com/The-Vibe-Company/quivr/commit/7516d1cb6c6c099204fbd98ee6b80275e32b62ea))
* **railway:** drop the core image VOLUME Railway rejects ([8f9f8af](https://github.com/The-Vibe-Company/quivr/commit/8f9f8af183f4f44efd7a7bfb8a5eca52363caaa3))
* **railway:** expose connector minimum polling interval ([#3918](https://github.com/The-Vibe-Company/quivr/issues/3918)) ([2c5241e](https://github.com/The-Vibe-Company/quivr/commit/2c5241e7deeeeec2df129b9d44e106b85a7f8b48))
* **railway:** validate provider caps before applying settings ([#3923](https://github.com/The-Vibe-Company/quivr/issues/3923)) ([e6f4d6d](https://github.com/The-Vibe-Company/quivr/commit/e6f4d6dcca8e9170d6ea5f53135ac4927d0e3adb))
* **railway:** wait for API migrations during worker rollout ([#3938](https://github.com/The-Vibe-Company/quivr/issues/3938)) ([cbef25a](https://github.com/The-Vibe-Company/quivr/commit/cbef25a77a74c14dbb4f7d06a6eaf347397bb3a6))
* **rebuild:** keep sibling Versions when one loses its lease ([#3852](https://github.com/The-Vibe-Company/quivr/issues/3852)) ([f338b78](https://github.com/The-Vibe-Company/quivr/commit/f338b7882ead614c0b62a530cda1df1cefcf3886))
* **retrieval:** adapt generation purge windows to slow indexes ([#3914](https://github.com/The-Vibe-Company/quivr/issues/3914)) ([b72d340](https://github.com/The-Vibe-Company/quivr/commit/b72d3400e1c0ab2fedce11072128a14e969257eb))
* **retrieval:** bound vector-space probes to the searched corpus ([#3906](https://github.com/The-Vibe-Company/quivr/issues/3906)) ([3085b34](https://github.com/The-Vibe-Company/quivr/commit/3085b341c4078403de86afc44cd9798484f0b136))
* **retrieval:** keep hybrid search available during vector rebuilds ([#3898](https://github.com/The-Vibe-Company/quivr/issues/3898)) ([f06f8e2](https://github.com/The-Vibe-Company/quivr/commit/f06f8e2637839ed32fbdfaa49da0c7883dcd72cc))
* **retrieval:** preserve rebuild fences with queue maintenance ([92032b7](https://github.com/The-Vibe-Company/quivr/commit/92032b7e0b46edd7c54396f58b1bd7a3a2c72f58))
* **retrieval:** resume abandoned generation purges in bounded windows ([#3908](https://github.com/The-Vibe-Company/quivr/issues/3908)) ([5368f18](https://github.com/The-Vibe-Company/quivr/commit/5368f1887b208b264b5f894988da7fa64593c52a))
* **retrieval:** resume bounded rebuild activation ([21dc26f](https://github.com/The-Vibe-Company/quivr/commit/21dc26fbec67be9207e79373abe7bf4ac6f0673c))
* **search:** bound hydration work during imports ([c2124c8](https://github.com/The-Vibe-Company/quivr/commit/c2124c89c9dff129ba1335da0d306596b94ab5c3))
* **search:** bound lexical passage retrieval under write load ([#3889](https://github.com/The-Vibe-Company/quivr/issues/3889)) ([653d99a](https://github.com/The-Vibe-Company/quivr/commit/653d99ab74775f2e13c93b6e1bfce0c4944a6525))
* **search:** distinguish query model outages ([#3867](https://github.com/The-Vibe-Company/quivr/issues/3867)) ([eb7efcf](https://github.com/The-Vibe-Company/quivr/commit/eb7efcfada823824082e46f7dcaa5b9925776269))
* **search:** reduce cold index disk reads ([#3921](https://github.com/The-Vibe-Company/quivr/issues/3921)) ([9434251](https://github.com/The-Vibe-Company/quivr/commit/94342513e42b6d6c91532bed64962b662ff0d9f5))
* **storage:** index vector retirement and clarify progress ([#3849](https://github.com/The-Vibe-Company/quivr/issues/3849)) ([8fc7f40](https://github.com/The-Vibe-Company/quivr/commit/8fc7f40e5a60275774f3c97cb349a8c347506f71))
* **workqueue:** keep tracking failures from failing work ([#3882](https://github.com/The-Vibe-Company/quivr/issues/3882)) ([f4660e6](https://github.com/The-Vibe-Company/quivr/commit/f4660e67834704b86a96620a36f328655f2e092e))


### Performance Improvements

* **changes:** read corpus events through an index ([#3925](https://github.com/The-Vibe-Company/quivr/issues/3925)) ([47cf8ca](https://github.com/The-Vibe-Company/quivr/commit/47cf8ca66a9bc1f77187181e4f6de91c1df0b9aa))
* **connectors:** fill archive pages with ordered revisions ([#3920](https://github.com/The-Vibe-Company/quivr/issues/3920)) ([4fff5ab](https://github.com/The-Vibe-Company/quivr/commit/4fff5ab70465e91f89bbcdb95e75612e5606765c))
* **content:** index metadata-filtered document pages ([#3926](https://github.com/The-Vibe-Company/quivr/issues/3926)) ([25bb9ee](https://github.com/The-Vibe-Company/quivr/commit/25bb9eed5a1cff7571c9bc902b30426510634644))
* **eval:** check out each revision once per search confirmation ([#3869](https://github.com/The-Vibe-Company/quivr/issues/3869)) ([33ea597](https://github.com/The-Vibe-Company/quivr/commit/33ea5978153cc8861c1c771f43ddee1ab63edf59))
* **hosted-embed:** pool local tokenizer processes ([#3894](https://github.com/The-Vibe-Company/quivr/issues/3894)) ([2785e9f](https://github.com/The-Vibe-Company/quivr/commit/2785e9fd00eed6cdf3d7e9a449ebf3035f06ae8b))
* **ingestion:** batch archive acceptance database work ([#3919](https://github.com/The-Vibe-Company/quivr/issues/3919)) ([06274ab](https://github.com/The-Vibe-Company/quivr/commit/06274abc51c654107c2450b1262bd9fa3a1ea2b3))
* **ingestion:** batch synchronous bulk journal commits ([#3853](https://github.com/The-Vibe-Company/quivr/issues/3853)) ([2055845](https://github.com/The-Vibe-Company/quivr/commit/20558453c593c2a6162f663e37e15f089a53cefd))
* **ingestion:** group live bursts and drop journal observation round trips ([#3873](https://github.com/The-Vibe-Company/quivr/issues/3873)) ([3350adb](https://github.com/The-Vibe-Company/quivr/commit/3350adb009cd8e4cd7b5111885f596707d95ffc5))
* **ingestion:** pipeline grouped journal commits ([#3888](https://github.com/The-Vibe-Company/quivr/issues/3888)) ([bee6790](https://github.com/The-Vibe-Company/quivr/commit/bee6790b19e0ab5364fb440b09ceb45c4f698366))
* **monitoring:** share match commits across record versions ([#3895](https://github.com/The-Vibe-Company/quivr/issues/3895)) ([c598acd](https://github.com/The-Vibe-Company/quivr/commit/c598acdbe77043407b53281246e10068491272de))
* **postgres:** bound cleanup and compact old history ([#3929](https://github.com/The-Vibe-Company/quivr/issues/3929)) ([9165eb3](https://github.com/The-Vibe-Company/quivr/commit/9165eb31fbc5f6af25b1ef2d6032c394f804af1f))
* **rebuild:** refill document slots across candidate pages ([#3865](https://github.com/The-Vibe-Company/quivr/issues/3865)) ([af24e5e](https://github.com/The-Vibe-Company/quivr/commit/af24e5e7727b7abef6ebcdc2cfe9ed7041c15257))
* **uploads:** verify stored checksums without read-back ([97bf2c0](https://github.com/The-Vibe-Company/quivr/commit/97bf2c0360d0c4a4c97118234d1cff1ca5cdcf21))


### Code Refactoring

* **queues:** remove old queue and workflow upgrade paths ([#3886](https://github.com/The-Vibe-Company/quivr/issues/3886)) ([160d2ce](https://github.com/The-Vibe-Company/quivr/commit/160d2ceb4761a69cb0ab49d70d50f3660db14b14))
* **storage:** store embeddings in packed files only ([#3887](https://github.com/The-Vibe-Company/quivr/issues/3887)) ([d6fe910](https://github.com/The-Vibe-Company/quivr/commit/d6fe91053af2f4af5610d34b46d6048299b7a61d))

## [2.0.0-alpha.6](https://github.com/The-Vibe-Company/quivr/compare/v2.0.0-alpha.5...v2.0.0-alpha.6) (2026-10-08)


### Features

* **autoscaling:** scale bulk workers from queue backlog ([#3818](https://github.com/The-Vibe-Company/quivr/issues/3818)) ([b7267a7](https://github.com/The-Vibe-Company/quivr/commit/b7267a7f52d9c0c275372ddf87db299fd87a0dda))
* **connectors:** pause and resume continuing imports ([#3844](https://github.com/The-Vibe-Company/quivr/issues/3844)) ([fa06fe4](https://github.com/The-Vibe-Company/quivr/commit/fa06fe4cf274a798147929733b6c5da26c0133b6))
* **content:** count metadata values for facets ([#3789](https://github.com/The-Vibe-Company/quivr/issues/3789)) ([63d76a9](https://github.com/The-Vibe-Company/quivr/commit/63d76a953fb3e42beb6fb771e86eec0f0d0fa009))
* **corpora:** add archive, restore and rename ([#3817](https://github.com/The-Vibe-Company/quivr/issues/3817)) ([939e273](https://github.com/The-Vibe-Company/quivr/commit/939e273e61a2bcd28fc809886b18d4c57542d5d8))
* **deploy:** let the Railway demo drop core.ingest when hosted embeddings serve ([#3834](https://github.com/The-Vibe-Company/quivr/issues/3834)) ([782d9d2](https://github.com/The-Vibe-Company/quivr/commit/782d9d270753fd34da0267cde61b80cb2a8aef33))
* **deploy:** serve EmbeddingGemma 2 on Modal ([#3811](https://github.com/The-Vibe-Company/quivr/issues/3811)) ([1bbc9a1](https://github.com/The-Vibe-Company/quivr/commit/1bbc9a18adf70e711dc3fe42d060c7cefe0ae72d))
* **deploy:** set rebuild concurrency from a Railway variable ([#3823](https://github.com/The-Vibe-Company/quivr/issues/3823)) ([7ad49b5](https://github.com/The-Vibe-Company/quivr/commit/7ad49b5e3cbdc034e79bb2353233ea472f22d54f))
* **embeddings:** encode queries beside the API on CPU ([#3830](https://github.com/The-Vibe-Company/quivr/issues/3830)) ([8a9d155](https://github.com/The-Vibe-Company/quivr/commit/8a9d1557db1271c30108d4d277ef68cfdf72fb90))
* **eval:** add text-only EmbeddingGemma 2 bake-off ([#3802](https://github.com/The-Vibe-Company/quivr/issues/3802)) ([9a06b2b](https://github.com/The-Vibe-Company/quivr/commit/9a06b2bd9d9869662abd009d2ffe68ee6bc41e33))
* **ingestion:** pack paragraphs into hosted embedding passages ([#3827](https://github.com/The-Vibe-Company/quivr/issues/3827)) ([1ff2e28](https://github.com/The-Vibe-Company/quivr/commit/1ff2e28673013c0e9249e74b6552bf202385046d))
* **ingestion:** preserve recipes when tuning provider execution ([#3845](https://github.com/The-Vibe-Company/quivr/issues/3845)) ([92de9e8](https://github.com/The-Vibe-Company/quivr/commit/92de9e81d16cf30b44456a5a98059f2ebd593fd3))
* **quarantine:** restart reprocessing from normalization ([#3796](https://github.com/The-Vibe-Company/quivr/issues/3796)) ([f51bfe3](https://github.com/The-Vibe-Company/quivr/commit/f51bfe3147a96424ee245b15cf678eca286ae596))
* **quivr-search:** find sharper source logos, SVG included ([#3785](https://github.com/The-Vibe-Company/quivr/issues/3785)) ([c990d71](https://github.com/The-Vibe-Company/quivr/commit/c990d7130e9325b44444b6b7814a3d8e1d59a998))
* **quivr-search:** open the Explorer from its address only ([#3820](https://github.com/The-Vibe-Company/quivr/issues/3820)) ([7eca7a0](https://github.com/The-Vibe-Company/quivr/commit/7eca7a0f1927e2150eb36fd5ed0d57be8d773a20))
* **quivr-search:** rebuild the Explorer to match the approved layout ([#3804](https://github.com/The-Vibe-Company/quivr/issues/3804)) ([52b939a](https://github.com/The-Vibe-Company/quivr/commit/52b939aa11a93288bb96e8390beddcf17d899ba5))
* **quivr-search:** redesign the Explorer around a timeline and a preview panel ([#3797](https://github.com/The-Vibe-Company/quivr/issues/3797)) ([d753c3c](https://github.com/The-Vibe-Company/quivr/commit/d753c3c884be77efb75fb2f2cbcb9a31fdd708d9))
* **quivr-search:** show counts next to each filter value in the Explorer ([#3793](https://github.com/The-Vibe-Company/quivr/issues/3793)) ([0a0ca1d](https://github.com/The-Vibe-Company/quivr/commit/0a0ca1d1b66ffb7d03cd5c38a59a91dda05a2bf5))
* **retrieval:** rank configurable keywords once per item ([#3829](https://github.com/The-Vibe-Company/quivr/issues/3829)) ([08a63e0](https://github.com/The-Vibe-Company/quivr/commit/08a63e0a3962f13f50134cfc1e33ab846509c095))
* **storage:** compact durable import data ([#3840](https://github.com/The-Vibe-Company/quivr/issues/3840)) ([951edd2](https://github.com/The-Vibe-Company/quivr/commit/951edd274938e34ece4408f8d575d6efe4ddb29f))
* **workers:** isolate live and bulk queues ([#3814](https://github.com/The-Vibe-Company/quivr/issues/3814)) ([5a288ea](https://github.com/The-Vibe-Company/quivr/commit/5a288eaf05f601b8f2d8e8a8f7b65e5cbfe2654f))


### Bug Fixes

* **acceptance:** await collected record retrieval readiness ([#3816](https://github.com/The-Vibe-Company/quivr/issues/3816)) ([254e437](https://github.com/The-Vibe-Company/quivr/commit/254e437941433d314c67a9483e07e85f63c7d295))
* **autoscaling:** deploy Railway regional replica changes ([#3826](https://github.com/The-Vibe-Company/quivr/issues/3826)) ([9e4180e](https://github.com/The-Vibe-Company/quivr/commit/9e4180e32db49e5859b891740c47dcea68af22c3))
* **deploy:** never cap passages per item on the Railway demo ([#3833](https://github.com/The-Vibe-Company/quivr/issues/3833)) ([456f8a1](https://github.com/The-Vibe-Company/quivr/commit/456f8a1384063b3aa08faa7c565de1c473c6626d))
* **deploy:** read the pinned EmbeddingGemma model card by revision on Modal ([#3812](https://github.com/The-Vibe-Company/quivr/issues/3812)) ([c2330d9](https://github.com/The-Vibe-Company/quivr/commit/c2330d9025222f01d6a308a5754f08493550ca13))
* **eval:** bound campaign compute and retain trial evidence ([#3794](https://github.com/The-Vibe-Company/quivr/issues/3794)) ([d75e4fd](https://github.com/The-Vibe-Company/quivr/commit/d75e4fd6a21cd772968ddad1c54486985ec833af))
* **eval:** load EmbeddingGemma 2's model card and processor on Modal ([#3807](https://github.com/The-Vibe-Company/quivr/issues/3807)) ([a990de4](https://github.com/The-Vibe-Company/quivr/commit/a990de409d7a13802f383b9b3a9f6ff8a7de3455))
* **ingestion:** distinguish model settings in derivation identity ([#3813](https://github.com/The-Vibe-Company/quivr/issues/3813)) ([150842e](https://github.com/The-Vibe-Company/quivr/commit/150842ef10571825e0bae27e89e8908f7f565a98))
* **ingestion:** embed complete items and isolate rebuild failures ([#3837](https://github.com/The-Vibe-Company/quivr/issues/3837)) ([d717be3](https://github.com/The-Vibe-Company/quivr/commit/d717be3af155f9da4400fa82c4017b9794412648))
* **modal:** accept packed embedding passages ([#3832](https://github.com/The-Vibe-Company/quivr/issues/3832)) ([116f618](https://github.com/The-Vibe-Company/quivr/commit/116f618517be879b145034367a6500f66f655cf0))
* **newsml-g2:** import messages within extension limits ([#3792](https://github.com/The-Vibe-Company/quivr/issues/3792)) ([6b37e84](https://github.com/The-Vibe-Company/quivr/commit/6b37e84532e3fba8ed257813364ab092845f51bb))
* **postgres:** index segments by segmentation during upgrades ([#3825](https://github.com/The-Vibe-Company/quivr/issues/3825)) ([9e84e3f](https://github.com/The-Vibe-Company/quivr/commit/9e84e3f9665fe8fea29d04611905b67a53f564db))
* **postgres:** keep index builds off the startup path ([#3836](https://github.com/The-Vibe-Company/quivr/issues/3836)) ([564e53b](https://github.com/The-Vibe-Company/quivr/commit/564e53bc2103f1fc187821c86862ccf9beaca84e))
* **processing:** adopt a vector another derivation stored first ([#3824](https://github.com/The-Vibe-Company/quivr/issues/3824)) ([e2805fa](https://github.com/The-Vibe-Company/quivr/commit/e2805faf8953d85990d9a8035af4b4af50c91743))
* **processing:** keep imports searchable during recipe changes ([#3839](https://github.com/The-Vibe-Company/quivr/issues/3839)) ([18c678a](https://github.com/The-Vibe-Company/quivr/commit/18c678a21bcabff36eb97b2677514b02f170dc90))
* **quivr-search:** keep a chart tooltip on its bar when the page moves ([#3790](https://github.com/The-Vibe-Company/quivr/issues/3790)) ([994a317](https://github.com/The-Vibe-Company/quivr/commit/994a31778c33c1a3f981192d6fb5da19e8a936dc))
* **quivr-search:** keep the feed's controls in place while searching or filtering ([#3822](https://github.com/The-Vibe-Company/quivr/issues/3822)) ([f31dd5e](https://github.com/The-Vibe-Company/quivr/commit/f31dd5e013cfd70d27c3f96f65b8cfbdee5d0677))
* **railway:** let the demo operator key archive and rename corpora ([#3821](https://github.com/The-Vibe-Company/quivr/issues/3821)) ([650905e](https://github.com/The-Vibe-Company/quivr/commit/650905e947bf15c80bb2556aa0899864f777bf0c))
* **railway:** make hosted embeddings the ingestion default ([#3798](https://github.com/The-Vibe-Company/quivr/issues/3798)) ([e312794](https://github.com/The-Vibe-Company/quivr/commit/e312794eb2429f3f1691e852e56fc04fd1f74254))
* **rebuild:** keep candidate lookup steady and batch writes ([#3831](https://github.com/The-Vibe-Company/quivr/issues/3831)) ([a8ec70e](https://github.com/The-Vibe-Company/quivr/commit/a8ec70e24f098c050ea90b5256364401e4ca43ee))
* **retrieval:** serve coverage snapshots without blocking search ([#3819](https://github.com/The-Vibe-Company/quivr/issues/3819)) ([1cbd569](https://github.com/The-Vibe-Company/quivr/commit/1cbd5693ddea9b4b4065cf8f2b1a7363dc05b1cf))
* **retrieval:** stop rebuilds that leave coverage unchanged ([#3803](https://github.com/The-Vibe-Company/quivr/issues/3803)) ([c94f1b8](https://github.com/The-Vibe-Company/quivr/commit/c94f1b8a0b8dbecf8ab74378353ce2c54ccfdd91))


### Performance Improvements

* **connectors:** acquire archive pages without interval gaps ([#3838](https://github.com/The-Vibe-Company/quivr/issues/3838)) ([568de15](https://github.com/The-Vibe-Company/quivr/commit/568de1535cb7c9d04b86d5c22d2ec2e470f86172))
* **ingestion:** batch archive embeddings across versions ([#3795](https://github.com/The-Vibe-Company/quivr/issues/3795)) ([62e7c86](https://github.com/The-Vibe-Company/quivr/commit/62e7c865385d55df07192471d099c4576f1b16ac))
* **postgres:** bound queue observations and version purge discovery ([#3841](https://github.com/The-Vibe-Company/quivr/issues/3841)) ([a9e92fb](https://github.com/The-Vibe-Company/quivr/commit/a9e92fb193e6c1f9b4f3673c9abb231014e71adf))
* **postgres:** move writes ahead of journal locks ([#3828](https://github.com/The-Vibe-Company/quivr/issues/3828)) ([03a0c38](https://github.com/The-Vibe-Company/quivr/commit/03a0c388edaf1d7ad393808444af9c593bfdf5fc))
* **queues:** throttle backlog refreshes and use operation counters ([#3843](https://github.com/The-Vibe-Company/quivr/issues/3843)) ([98918e2](https://github.com/The-Vibe-Company/quivr/commit/98918e27356c7fd5a62cd4fb0529064c281e0a15))
* **railway:** increase hosted embedding throughput ([#3799](https://github.com/The-Vibe-Company/quivr/issues/3799)) ([2a3e96d](https://github.com/The-Vibe-Company/quivr/commit/2a3e96def837f1f882a12ed92371663de57bba0d))
* **railway:** send 16 concurrent Gemma embedding requests ([#3847](https://github.com/The-Vibe-Company/quivr/issues/3847)) ([cab7ebd](https://github.com/The-Vibe-Company/quivr/commit/cab7ebdd32f61128f1088059d2efa1aefe7db27f))
* **rebuild:** allow up to 256 versions per rebuild step ([#3842](https://github.com/The-Vibe-Company/quivr/issues/3842)) ([e5dea49](https://github.com/The-Vibe-Company/quivr/commit/e5dea4921f8c8940514e8fc9209c8c0969d77567))
* **retrieval:** re-embed rebuild candidates concurrently ([#3806](https://github.com/The-Vibe-Company/quivr/issues/3806)) ([c3d4340](https://github.com/The-Vibe-Company/quivr/commit/c3d43402cacc767986b5e453d94504acc2a62e86))

## [2.0.0-alpha.5](https://github.com/The-Vibe-Company/quivr/compare/v2.0.0-alpha.4...v2.0.0-alpha.5) (2026-10-06)


### Features

* **connectors:** import object-storage archives resumably ([#3782](https://github.com/The-Vibe-Company/quivr/issues/3782)) ([a77071a](https://github.com/The-Vibe-Company/quivr/commit/a77071a4254008b46af460d3a11b53177cd12188))
* **demo:** explore each corpus with facets and span corpora in the feed ([#3787](https://github.com/The-Vibe-Company/quivr/issues/3787)) ([86216ab](https://github.com/The-Vibe-Company/quivr/commit/86216ab920e50251880017fa3f334e8b188db8cf))
* **quivr-search:** move page actions into the top bar and smooth page switches ([#3751](https://github.com/The-Vibe-Company/quivr/issues/3751)) ([d176389](https://github.com/The-Vibe-Company/quivr/commit/d176389ea84048106d8eb9b5f0094fc976e18602))
* **retrieval:** filter search and catalogs by document metadata ([#3780](https://github.com/The-Vibe-Company/quivr/issues/3780)) ([719f612](https://github.com/The-Vibe-Company/quivr/commit/719f612694b8e707460cb7f158059d92f8a7c8ff))


### Bug Fixes

* **newsml-g2:** emit filterable common metadata ([#3786](https://github.com/The-Vibe-Company/quivr/issues/3786)) ([c884053](https://github.com/The-Vibe-Company/quivr/commit/c8840530e962ea2161d6f5d020073b19d8324188))
* **railway:** run the NewsML-G2 normalizer in the demo ([#3788](https://github.com/The-Vibe-Company/quivr/issues/3788)) ([1c4af0f](https://github.com/The-Vibe-Company/quivr/commit/1c4af0fa77a42150d1fe515ee539674628441a1c))

## [2.0.0-alpha.4](https://github.com/The-Vibe-Company/quivr/compare/v2.0.0-alpha.3...v2.0.0-alpha.4) (2026-10-06)


### Features

* **newsml-g2:** normalize IPTC text news items ([#3778](https://github.com/The-Vibe-Company/quivr/issues/3778)) ([7f3f669](https://github.com/The-Vibe-Company/quivr/commit/7f3f6695a06ae3e06b4a8ce62bf98b7742be27f7))


### Bug Fixes

* **images:** bound signing and verify large SBOMs without log stalls ([#3783](https://github.com/The-Vibe-Company/quivr/issues/3783)) ([4e4b921](https://github.com/The-Vibe-Company/quivr/commit/4e4b92161ae58b21eede6154f6d3e59f454469ce))
* **ops:** restore safe configuration diagnostics and UTC logs ([#3779](https://github.com/The-Vibe-Company/quivr/issues/3779)) ([daa2087](https://github.com/The-Vibe-Company/quivr/commit/daa2087f7ed8450b819693bdd659e9413229f643))

## [2.0.0-alpha.3](https://github.com/The-Vibe-Company/quivr/compare/v2.0.0-alpha.2...v2.0.0-alpha.3) (2026-10-06)


### Bug Fixes

* **images:** update Python runtimes and scan release images before merge ([#3776](https://github.com/The-Vibe-Company/quivr/issues/3776)) ([ae52859](https://github.com/The-Vibe-Company/quivr/commit/ae52859093109ca2fccf87aa16d6e023400c1cfa))

## [2.0.0-alpha.2](https://github.com/The-Vibe-Company/quivr/compare/v2.0.0-alpha.1...v2.0.0-alpha.2) (2026-10-06)


### Features

* **migrations:** preserve rollback during schema upgrades ([#3766](https://github.com/The-Vibe-Company/quivr/issues/3766)) ([9f09a43](https://github.com/The-Vibe-Company/quivr/commit/9f09a433ae52cc041652324ff55c81d45f6eeecf))
* **security:** attest release SBOMs and scan vulnerabilities ([#3767](https://github.com/The-Vibe-Company/quivr/issues/3767)) ([b6e0dd0](https://github.com/The-Vibe-Company/quivr/commit/b6e0dd0f418ea450315a7ece29d212d170e8f7c7))


### Bug Fixes

* **eval:** preserve campaign results through compute cleanup ([#3775](https://github.com/The-Vibe-Company/quivr/issues/3775)) ([3da2945](https://github.com/The-Vibe-Company/quivr/commit/3da29458f5d75f6c76d46bf17972bb81c29788a2))


### Performance Improvements

* **ci:** return quick checks in parallel ([#3773](https://github.com/The-Vibe-Company/quivr/issues/3773)) ([d67da0e](https://github.com/The-Vibe-Company/quivr/commit/d67da0e935badc81d1f36ccb8f141559dd1c9887))

## [2.0.0-alpha.1](https://github.com/The-Vibe-Company/quivr/compare/v2.0.0-alpha.0...v2.0.0-alpha.1) (2026-10-06)


### Features

* **audit:** record sensitive actions atomically ([#3756](https://github.com/The-Vibe-Company/quivr/issues/3756)) ([45d6fce](https://github.com/The-Vibe-Company/quivr/commit/45d6fce17a2d1add79c2b54f23c1f6ffcdc3b547))
* **conformance:** prove requirements with declarative cases ([#3748](https://github.com/The-Vibe-Company/quivr/issues/3748)) ([e2e6230](https://github.com/The-Vibe-Company/quivr/commit/e2e623067b823f5774a28be932e0f0f54dd0b51b))
* **demo:** count the demo's stats over every article, not the latest 300 ([#3743](https://github.com/The-Vibe-Company/quivr/issues/3743)) ([860dff8](https://github.com/The-Vibe-Company/quivr/commit/860dff85d2c5b6d7575a736dca6e8a0308a63b59))
* **load:** measure local load with free model stand-ins ([#3747](https://github.com/The-Vibe-Company/quivr/issues/3747)) ([85a8a74](https://github.com/The-Vibe-Company/quivr/commit/85a8a74c3a32463ff351365d73c96009a9e8fcf7))
* **observability:** trace requests end to end with OpenTelemetry ([#3758](https://github.com/The-Vibe-Company/quivr/issues/3758)) ([93c165e](https://github.com/The-Vibe-Company/quivr/commit/93c165e817dbba2995f084aedf495db6279fa61d))
* **ops:** add configurable structured logs and graceful drain ([#3752](https://github.com/The-Vibe-Company/quivr/issues/3752)) ([e5220d0](https://github.com/The-Vibe-Company/quivr/commit/e5220d07ed121c43f7487df4e6e8bfae46015e03))
* **plugins:** sign engine requests to plugins ([#3749](https://github.com/The-Vibe-Company/quivr/issues/3749)) ([7043fcc](https://github.com/The-Vibe-Company/quivr/commit/7043fccc931a45867c883fab497fcf02860d09d5))
* **release:** publish signed alpha images with release-please ([#3746](https://github.com/The-Vibe-Company/quivr/issues/3746)) ([c28e7b6](https://github.com/The-Vibe-Company/quivr/commit/c28e7b6a904827b526dc1f7efa2ead5e4b89f7ae))
* **tls:** secure outgoing dependency connections ([#3745](https://github.com/The-Vibe-Company/quivr/issues/3745)) ([8f2b092](https://github.com/The-Vibe-Company/quivr/commit/8f2b092508d6a995084951055a923ad19b4800cd))


### Bug Fixes

* **eval:** overlap campaign quality and isolate latency ([#3763](https://github.com/The-Vibe-Company/quivr/issues/3763)) ([f786b80](https://github.com/The-Vibe-Company/quivr/commit/f786b80b41a6f051755aa563494feb37ee4132e3))
* **eval:** pair and isolate campaign latency measurements ([#3755](https://github.com/The-Vibe-Company/quivr/issues/3755)) ([e646f0d](https://github.com/The-Vibe-Company/quivr/commit/e646f0dd7b76528291d84b82cd3f9267a0c60325))
* **monitoring:** keep alert previews within their deadline ([#3742](https://github.com/The-Vibe-Company/quivr/issues/3742)) ([4f57f71](https://github.com/The-Vibe-Company/quivr/commit/4f57f7164597e2697b0bd5b587e67eef42d0059c))
* **sdk:** send plugin replies promptly during article bursts ([#3750](https://github.com/The-Vibe-Company/quivr/issues/3750)) ([f12e22c](https://github.com/The-Vibe-Company/quivr/commit/f12e22c16cc4f9899cebb4babeed9dc229c833fa))
* **search:** reuse canonical storage connections under load ([#3753](https://github.com/The-Vibe-Company/quivr/issues/3753)) ([af22816](https://github.com/The-Vibe-Company/quivr/commit/af22816cf6cf4967114b45c8cbb3c8a35af5cceb))


### Performance Improvements

* **demo:** make the demo fast and keep it fast ([#3744](https://github.com/The-Vibe-Company/quivr/issues/3744)) ([6787871](https://github.com/The-Vibe-Company/quivr/commit/6787871e1feb22880003b2ea8f8390a17c38d9ac))
* **demo:** open an article, filter and switch tabs within 200 ms ([#3754](https://github.com/The-Vibe-Company/quivr/issues/3754)) ([b15342b](https://github.com/The-Vibe-Company/quivr/commit/b15342bf4b798b1b3b146de5f2510967633272ed))
* **ingestion:** reduce burst indexing and alert latency ([#3764](https://github.com/The-Vibe-Company/quivr/issues/3764)) ([eb76cca](https://github.com/The-Vibe-Company/quivr/commit/eb76cca3b82237703aff00470f1d541da2647962))

## Changelog
