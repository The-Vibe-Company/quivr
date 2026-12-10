<!-- Generated from internal/online/mcp_catalogue.go by `make generate`. Do not edit. -->

# MCP reference

> Generated from `internal/online/mcp_catalogue.go` by `make generate`. Do not edit this page: change the source and regenerate.

`quivr mcp --profile <profile>` serves the tools of one profile to an AI agent over MCP (Model Context Protocol) on stdin and stdout. It needs a running server and an API key, like every online command. How to start it, cite a source and who can see what: [Connect an AI agent](https://docs.quivr.thevibecompany.co/guides/ai-agents). The command itself: [`quivr mcp`](cli.md#quivr-mcp).

`quivr api` also serves the `read` profile over Streamable HTTP at `POST /mcp`, for an MCP client that connects to a URL. The endpoint is stateless and answers JSON: send `Content-Type: application/json` and `Accept: application/json, text/event-stream`; Any other method answers 405. A batch (a JSON array) and `subscriptions/listen` answer 400: each POST carries one message and gets one JSON response. Each request is authorized by its own `Authorization: Bearer` key, as `/v0` requests are: a missing or unknown key answers 401 `invalid_api_key`. A delegated key (visibility `enforce`) must also send exactly one valid `X-Quivr-Actor` and one `X-Quivr-Principals` header, or the request answers 403 `forbidden`; the tools then see only what those principals may. Tools never change data, and `ingest_text` and `read_receipt` are not offered. A refused tool call is a tool error with the public error code. `X-Correlation-Id` is kept on the API calls a tool makes. A request that outlives its 25 second deadline, counted from when it is received and including its body, answers 503 `content_unavailable` and its tool calls stop. A non-loopback `Host` on a loopback connection and a browser request whose `Origin` is not exactly the origin Quivr serves answer 403; for a reverse proxy on the same host and for the checks a gateway must make before it adds a key, see [Configuration](https://docs.quivr.thevibecompany.co/reference/configuration#the-mcp-endpoint-behind-a-gateway).

## Profiles

`--profile` picks one profile. A profile only narrows which tools the agent sees; the API key decides, on the server, what every call may reach.

| Profile | Summary | Tools |
| --- | --- | --- |
| [`read`](#profile-read) | list reachable Corpora and retrieval profiles, search, count and browse them, and read Records; no tool changes data | [`list_corpora`](#tool-list_corpora), [`list_search_profiles`](#tool-list_search_profiles), [`search`](#tool-search), [`facets`](#tool-facets), [`list_records`](#tool-list_records), [`count_records`](#tool-count_records), [`read_record`](#tool-read_record) |
| [`ingest`](#profile-ingest) | the read tools, plus ingest text into a Corpus and follow its Ingestion Receipt; no tool withdraws or deletes | [`list_corpora`](#tool-list_corpora), [`list_search_profiles`](#tool-list_search_profiles), [`search`](#tool-search), [`facets`](#tool-facets), [`list_records`](#tool-list_records), [`count_records`](#tool-count_records), [`read_record`](#tool-read_record), [`ingest_text`](#tool-ingest_text), [`read_receipt`](#tool-read_receipt) |

## Profile read

List reachable Corpora and retrieval profiles, search, count and browse them, and read Records; no tool changes data.

```sh
quivr mcp --profile read
```

| Tool | Title | Read-only |
| --- | --- | --- |
| [`list_corpora`](#tool-list_corpora) | List reachable Corpora | yes |
| [`list_search_profiles`](#tool-list_search_profiles) | List search profiles | yes |
| [`search`](#tool-search) | Search Corpora | yes |
| [`facets`](#tool-facets) | Count values of metadata fields | yes |
| [`list_records`](#tool-list_records) | List Records of Corpora | yes |
| [`count_records`](#tool-count_records) | Count Records of a Corpus | yes |
| [`read_record`](#tool-read_record) | Read a Record | yes |

Instructions the agent receives when it connects:

```text
Quivr stores documents as Records in Corpora and searches them with exact provenance.
Workflow: call list_corpora to learn which Corpora this connection may search, then search with a question and those corpus_ids, and read_record on a hit when you need its context. list_search_profiles names the retrieval profiles search accepts. To scope a search, filter by date, metadata, modality or source: facets shows which metadata values and date buckets exist, count_records and list_records size and browse the Records of a Corpus without a question.
Check every search result for the signals low_confidence (the engine could not find a convincing answer: say so instead of presenting the hits as evidence), degraded (a Corpus was served with a weaker method) and excluded_corpora (a Corpus lacked a filter field and was left out): none of them is an error, and an empty list means nothing was reported.
To cite a hit, give its record_id, version_id, part_key and excerpt offsets [start,end). Offsets count Unicode code points in that Part's text, and the excerpt text is copied exactly from it. read_record accepts max_chars, offset or around_offset to read a bounded window of a long Part in the same code points.
Access is decided by the server from the API key: a Corpus you cannot reach is refused, never silently skipped.
```

## Profile ingest

The read tools, plus ingest text into a Corpus and follow its Ingestion Receipt; no tool withdraws or deletes.

```sh
quivr mcp --profile ingest
```

| Tool | Title | Read-only |
| --- | --- | --- |
| [`list_corpora`](#tool-list_corpora) | List reachable Corpora | yes |
| [`list_search_profiles`](#tool-list_search_profiles) | List search profiles | yes |
| [`search`](#tool-search) | Search Corpora | yes |
| [`facets`](#tool-facets) | Count values of metadata fields | yes |
| [`list_records`](#tool-list_records) | List Records of Corpora | yes |
| [`count_records`](#tool-count_records) | Count Records of a Corpus | yes |
| [`read_record`](#tool-read_record) | Read a Record | yes |
| [`ingest_text`](#tool-ingest_text) | Ingest text into a Corpus | no |
| [`read_receipt`](#tool-read_receipt) | Read an Ingestion Receipt | yes |

Instructions the agent receives when it connects:

```text
Quivr stores documents as Records in Corpora and searches them with exact provenance.
Read workflow: call list_corpora to learn which Corpora this connection may use, then search with a question and those corpus_ids, and read_record on a hit when you need its context. list_search_profiles names the retrieval profiles search accepts. To scope a search, filter by date, metadata, modality or source: facets shows which metadata values and date buckets exist, count_records and list_records size and browse the Records of a Corpus without a question.
Check every search result for the signals low_confidence (the engine could not find a convincing answer: say so instead of presenting the hits as evidence), degraded (a Corpus was served with a weaker method) and excluded_corpora (a Corpus lacked a filter field and was left out): none of them is an error, and an empty list means nothing was reported.
To cite a hit, give its record_id, version_id, part_key and excerpt offsets [start,end). Offsets count Unicode code points in that Part's text, and the excerpt text is copied exactly from it. read_record accepts max_chars, offset or around_offset to read a bounded window of a long Part in the same code points.
Ingest workflow: call ingest_text with a corpus_id, a record_key and the text. Ingestion is asynchronous: the call returns an Ingestion Receipt once the text is accepted, not once it is searchable. Call read_receipt with its receipt_id until state is resolved and availability.searchable is true; only then does search find the text. Stop following and report the diagnostics when outcome is conflict, availability.state is quarantined, processing.state is blocked, or availability.state is retrieval_ready while is_current is false (a newer text replaced it). Retrying ingest_text with the same arguments returns the same Receipt and never creates a duplicate.
Access is decided by the server from the API key: a Corpus you cannot reach, or an ingestion the key may not perform, is refused with a tool error, never silently skipped.
```

## Tools

### Tool list_corpora

**List reachable Corpora**

| Read-only | Idempotent | Profiles |
| --- | --- | --- |
| yes: the tool changes no data | yes: repeating the same call has no further effect | [`read`](#profile-read), [`ingest`](#profile-ingest) |

Description the agent receives:

```text
List the Corpora this connection's API key may read. Call it first to learn which corpus_ids you can pass to search.
Returns {"items": [{"corpus_id", "name", "effective_retrieval"}], "next_page_cursor"}. Only Corpora the key is authorized for appear. When next_page_cursor is present, call again with it as page_cursor to get the next page.
```

| Argument | Type | Required | Description |
| --- | --- | --- | --- |
| `page_cursor` | string | no | next_page_cursor from a previous list_corpora result; omit for the first page<br><br>At least 1 character. |

<details>
<summary>Input schema</summary>

```json
{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "page_cursor": {
      "type": "string",
      "minLength": 1,
      "description": "next_page_cursor from a previous list_corpora result; omit for the first page"
    }
  }
}
```

</details>

### Tool list_search_profiles

**List search profiles**

| Read-only | Idempotent | Profiles |
| --- | --- | --- |
| yes: the tool changes no data | yes: repeating the same call has no further effect | [`read`](#profile-read), [`ingest`](#profile-ingest) |

Description the agent receives:

```text
List the retrieval profiles this deployment answers, to choose the profile argument of search.
Returns {"items": [{"name", "full_name", "aliases", "description", "max_latency_ms", "max_cost_cents", "provider"}]}. Pass name, an alias or full_name (plugin/profile, for example core.retrieve/default) as the profile of search. Omitting profile in search uses the server default.
```

The tool takes no arguments.

<details>
<summary>Input schema</summary>

```json
{
  "type": "object",
  "additionalProperties": false,
  "properties": {}
}
```

</details>

### Tool search

**Search Corpora**

| Read-only | Idempotent | Profiles |
| --- | --- | --- |
| yes: the tool changes no data | yes: repeating the same call has no further effect | [`read`](#profile-read), [`ingest`](#profile-ingest) |

Description the agent receives:

```text
Search one or more Corpora for passages that answer a question. Use it to find evidence before answering or citing.
Returns {"items": [...], "retrieval_profile": {"name", "version"}, "low_confidence", "degraded", "excluded_corpora"}. Each item is a ranked hit: rank, record_id, version_id (the Record Version the passage comes from), part_key (the Part of that Version), and excerpt {text, start, end}, where text is the exact slice [start,end) of that Part's text, counted in Unicode code points. An item may carry an explanation of why it ranks there, and common_metadata (language, published_at, ...). Cite a hit with record_id, version_id, part_key and the offsets. An empty items list means nothing matched; an unauthorized corpus_id is an error, never silently dropped.
Three signals are always present and are not errors. low_confidence: true means the retrieval plugin abstained (it found nothing it judged relevant) and the hits are only its best guesses, each also carrying low_confidence: true; say that nothing convincing was found instead of presenting them as evidence. degraded lists {"reason", "corpus_ids"} for Corpora served by a weaker method, such as vectors_unavailable (keyword results only) or reranker_unavailable; results are usable but may rank worse. excluded_corpora lists {"corpus_id", "fields"} for Corpora left out because they do not declare a filter.metadata field you asked for; the rest were searched.
Narrow the search with filter: filter.metadata (for example published_at gte/lte, language or tags any_of), source_namespaces, modalities, record_ids or version_ids; all conditions must hold. Call facets first to learn which metadata values exist.
```

| Argument | Type | Required | Description |
| --- | --- | --- | --- |
| `query` | string | yes | what to look for, in natural language or keywords<br><br>At least 1 character. At most 8192 characters. |
| `corpus_ids` | array of string | yes | Corpora to search, from list_corpora<br><br>At least 1 item. At most 16 items. Items are unique. Each item: at least 1 character. |
| `mode` | string | no | lexical matches words, semantic matches meaning, hybrid combines both; the server default is hybrid<br><br>One of `lexical`, `semantic`, `hybrid`. |
| `profile` | string | no | search profile: a short name or a full plugin/profile name such as core.retrieve/default; list_search_profiles lists them; the server default is default<br><br>At least 1 character. At most 200 characters. |
| `limit` | integer | no | maximum number of hits; the server default is 10<br><br>Minimum 1. Maximum 50. |
| `include_media` | boolean | no | true adds a short-lived signed media.thumbnail_url to hits whose Version has a thumbnail; the server default is false |
| `filter` | object | no | narrow the search before ranking; every present condition must hold |

<details>
<summary>Input schema</summary>

```json
{
  "type": "object",
  "additionalProperties": false,
  "required": [
    "query",
    "corpus_ids"
  ],
  "properties": {
    "query": {
      "type": "string",
      "minLength": 1,
      "maxLength": 8192,
      "description": "what to look for, in natural language or keywords"
    },
    "corpus_ids": {
      "type": "array",
      "minItems": 1,
      "maxItems": 16,
      "uniqueItems": true,
      "items": {
        "type": "string",
        "minLength": 1
      },
      "description": "Corpora to search, from list_corpora"
    },
    "mode": {
      "type": "string",
      "enum": [
        "lexical",
        "semantic",
        "hybrid"
      ],
      "description": "lexical matches words, semantic matches meaning, hybrid combines both; the server default is hybrid"
    },
    "profile": {
      "type": "string",
      "minLength": 1,
      "maxLength": 200,
      "description": "search profile: a short name or a full plugin/profile name such as core.retrieve/default; list_search_profiles lists them; the server default is default"
    },
    "limit": {
      "type": "integer",
      "minimum": 1,
      "maximum": 50,
      "description": "maximum number of hits; the server default is 10"
    },
    "include_media": {
      "type": "boolean",
      "description": "true adds a short-lived signed media.thumbnail_url to hits whose Version has a thumbnail; the server default is false"
    },
    "filter": {
      "type": "object",
      "additionalProperties": false,
      "minProperties": 1,
      "description": "narrow the search before ranking; every present condition must hold",
      "properties": {
        "source_namespaces": {
          "type": "array",
          "minItems": 1,
          "maxItems": 50,
          "uniqueItems": true,
          "items": {
            "type": "string",
            "minLength": 1,
            "maxLength": 200
          },
          "description": "keep only Records from these Source Namespaces (a Record's source.namespace); the best matches of these sources are returned even when others rank higher"
        },
        "metadata": {
          "type": "array",
          "minItems": 1,
          "maxItems": 16,
          "items": {
            "type": "object",
            "additionalProperties": false,
            "required": [
              "field"
            ],
            "minProperties": 2,
            "properties": {
              "field": {
                "type": "string",
                "pattern": "^(metadata\\.)?[a-z][a-z0-9_]{0,63}$",
                "description": "a common field (metadata.language, metadata.published_at, metadata.source_type, metadata.source, metadata.author, metadata.subjects, metadata.tags, metadata.country, metadata.place) or a field the Corpus mapping declares filterable; facets lists the values that exist"
              },
              "any_of": {
                "type": "array",
                "minItems": 1,
                "maxItems": 50,
                "items": {
                  "anyOf": [
                    {
                      "type": "string",
                      "minLength": 1,
                      "maxLength": 200
                    },
                    {
                      "type": "number"
                    },
                    {
                      "type": "boolean"
                    }
                  ]
                },
                "description": "exact equality with one value, or any of several, for value fields such as metadata.language or metadata.tags; an array field such as metadata.tags matches when any element equals a value. Not for a date range or a date facet bucket: use gte and lte"
              },
              "gte": {
                "type": "string",
                "minLength": 1,
                "description": "inclusive lower bound for a datetime field such as metadata.published_at, an RFC 3339 timestamp with an offset, for example 2026-01-01T00:00:00Z; the server normalizes it to UTC milliseconds, truncating finer digits. For a date facet bucket, the bucket value"
              },
              "lte": {
                "type": "string",
                "minLength": 1,
                "description": "inclusive upper bound for a datetime field, an RFC 3339 timestamp with an offset. For a date facet bucket, one millisecond before the next UTC bucket starts, such as 2026-12-31T23:59:59.999Z for a December bucket"
              }
            }
          },
          "description": "typed predicates, all of which must hold (ANDed), at most one per field. A Corpus without a requested filter field is left out and named in excluded_corpora, not searched unfiltered"
        },
        "modalities": {
          "type": "array",
          "minItems": 1,
          "maxItems": 4,
          "uniqueItems": true,
          "items": {
            "type": "string",
            "enum": [
              "text",
              "image",
              "audio",
              "video"
            ]
          },
          "description": "keep only passages of these modalities"
        },
        "record_ids": {
          "type": "array",
          "minItems": 1,
          "maxItems": 50,
          "uniqueItems": true,
          "items": {
            "type": "string",
            "minLength": 1
          },
          "description": "keep only these Records"
        },
        "version_ids": {
          "type": "array",
          "minItems": 1,
          "maxItems": 50,
          "uniqueItems": true,
          "items": {
            "type": "string",
            "minLength": 1
          },
          "description": "keep only these Versions (currentness and access still apply)"
        }
      }
    }
  }
}
```

</details>

### Tool facets

**Count values of metadata fields**

| Read-only | Idempotent | Profiles |
| --- | --- | --- |
| yes: the tool changes no data | yes: repeating the same call has no further effect | [`read`](#profile-read), [`ingest`](#profile-ingest) |

Description the agent receives:

```text
Count the current documents of Corpora by the values of metadata fields, or by date, to see what a Corpus holds before filtering a search. No question is needed.
Returns {"items": [{"field", "buckets": [{"value", "count"}]}], "excluded_corpora", "as_of", "approximate"}. Each field gives its most frequent values, at most limit (default 20). A datetime field such as metadata.published_at needs interval day, month or year; its bucket values are UTC bucket starts, oldest first, such as 2026-12-01T00:00:00Z for December 2026. An array field counts each element.
To search or browse the documents of a bucket, turn it into a metadata predicate. The predicate goes in a different place per tool: search and facets take it in filter.metadata, list_records takes it in its top-level metadata, and the predicate itself is the same.
A value bucket (a language, a tag, an author) is an any_of predicate: {"field": "metadata.language", "any_of": ["fr"]}.
A date bucket must never be an any_of predicate, which means exact equality and would match only documents published at the very instant of the bucket start. Use gte and lte, which are inclusive and compared in UTC milliseconds: gte is the bucket value and lte is one millisecond before the next UTC bucket starts. A day bucket 2026-02-28T00:00:00Z ends at 2026-02-28T23:59:59.999Z, a month bucket 2026-12-01T00:00:00Z at 2026-12-31T23:59:59.999Z and a year bucket 2026-01-01T00:00:00Z at 2026-12-31T23:59:59.999Z. For the December 2026 bucket:
search arguments: {"query": "ferry", "corpus_ids": ["<corpus_id>"], "filter": {"metadata": [{"field": "metadata.published_at", "gte": "2026-12-01T00:00:00.000Z", "lte": "2026-12-31T23:59:59.999Z"}]}}
list_records arguments: {"corpus_id": "<corpus_id>", "metadata": [{"field": "metadata.published_at", "gte": "2026-12-01T00:00:00.000Z", "lte": "2026-12-31T23:59:59.999Z"}]}
Corpora lacking a requested field are named in excluded_corpora. accuracy fast may answer from snapshots or a sample, marked by as_of or approximate; the default is exact.
```

| Argument | Type | Required | Description |
| --- | --- | --- | --- |
| `corpus_ids` | array of string | yes | Corpora to count, from list_corpora<br><br>At least 1 item. At most 16 items. Items are unique. Each item: at least 1 character. |
| `fields` | array of object | yes | metadata fields to count, in response order<br><br>At least 1 item. At most 16 items. |
| `filter` | object | no | count only documents matching this filter |
| `modality` | string | no | One of `text`, `image`, `audio`, `video`. |
| `accepted_after` | string | no | inclusive lower bound on the time the current Version was accepted by Quivr (not the document's own date; filter metadata.published_at for that); RFC 3339 with an offset, for example 2026-01-01T00:00:00Z<br><br>At least 1 character. |
| `accepted_before` | string | no | exclusive upper bound on the time the current Version was accepted; RFC 3339 with an offset<br><br>At least 1 character. |
| `accuracy` | string | no | exact counts every current document now (the default); fast may answer from stored snapshots or a sample<br><br>One of `exact`, `fast`. |

<details>
<summary>Input schema</summary>

```json
{
  "type": "object",
  "additionalProperties": false,
  "required": [
    "corpus_ids",
    "fields"
  ],
  "properties": {
    "corpus_ids": {
      "type": "array",
      "minItems": 1,
      "maxItems": 16,
      "uniqueItems": true,
      "items": {
        "type": "string",
        "minLength": 1
      },
      "description": "Corpora to count, from list_corpora"
    },
    "fields": {
      "type": "array",
      "minItems": 1,
      "maxItems": 16,
      "description": "metadata fields to count, in response order",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": [
          "field"
        ],
        "properties": {
          "field": {
            "type": "string",
            "pattern": "^(metadata\\.)?[a-z][a-z0-9_]{0,63}$",
            "description": "for example metadata.language, metadata.published_at, metadata.tags"
          },
          "interval": {
            "type": "string",
            "enum": [
              "day",
              "month",
              "year"
            ],
            "description": "bucket size; required for a datetime field and only for it"
          },
          "limit": {
            "type": "integer",
            "minimum": 1,
            "maximum": 100,
            "description": "most buckets for this field; the server default is 20"
          }
        }
      }
    },
    "filter": {
      "type": "object",
      "additionalProperties": false,
      "minProperties": 1,
      "description": "count only documents matching this filter",
      "properties": {
        "source_namespaces": {
          "type": "array",
          "minItems": 1,
          "maxItems": 50,
          "uniqueItems": true,
          "items": {
            "type": "string",
            "minLength": 1,
            "maxLength": 200
          },
          "description": "keep only Records from these Source Namespaces (a Record's source.namespace); the best matches of these sources are returned even when others rank higher"
        },
        "metadata": {
          "type": "array",
          "minItems": 1,
          "maxItems": 16,
          "items": {
            "type": "object",
            "additionalProperties": false,
            "required": [
              "field"
            ],
            "minProperties": 2,
            "properties": {
              "field": {
                "type": "string",
                "pattern": "^(metadata\\.)?[a-z][a-z0-9_]{0,63}$",
                "description": "a common field (metadata.language, metadata.published_at, metadata.source_type, metadata.source, metadata.author, metadata.subjects, metadata.tags, metadata.country, metadata.place) or a field the Corpus mapping declares filterable; facets lists the values that exist"
              },
              "any_of": {
                "type": "array",
                "minItems": 1,
                "maxItems": 50,
                "items": {
                  "anyOf": [
                    {
                      "type": "string",
                      "minLength": 1,
                      "maxLength": 200
                    },
                    {
                      "type": "number"
                    },
                    {
                      "type": "boolean"
                    }
                  ]
                },
                "description": "exact equality with one value, or any of several, for value fields such as metadata.language or metadata.tags; an array field such as metadata.tags matches when any element equals a value. Not for a date range or a date facet bucket: use gte and lte"
              },
              "gte": {
                "type": "string",
                "minLength": 1,
                "description": "inclusive lower bound for a datetime field such as metadata.published_at, an RFC 3339 timestamp with an offset, for example 2026-01-01T00:00:00Z; the server normalizes it to UTC milliseconds, truncating finer digits. For a date facet bucket, the bucket value"
              },
              "lte": {
                "type": "string",
                "minLength": 1,
                "description": "inclusive upper bound for a datetime field, an RFC 3339 timestamp with an offset. For a date facet bucket, one millisecond before the next UTC bucket starts, such as 2026-12-31T23:59:59.999Z for a December bucket"
              }
            }
          },
          "description": "typed predicates, all of which must hold (ANDed), at most one per field. A Corpus without a requested filter field is left out and named in excluded_corpora, not searched unfiltered"
        }
      }
    },
    "modality": {
      "type": "string",
      "enum": [
        "text",
        "image",
        "audio",
        "video"
      ]
    },
    "accepted_after": {
      "type": "string",
      "minLength": 1,
      "description": "inclusive lower bound on the time the current Version was accepted by Quivr (not the document's own date; filter metadata.published_at for that); RFC 3339 with an offset, for example 2026-01-01T00:00:00Z"
    },
    "accepted_before": {
      "type": "string",
      "minLength": 1,
      "description": "exclusive upper bound on the time the current Version was accepted; RFC 3339 with an offset"
    },
    "accuracy": {
      "type": "string",
      "enum": [
        "exact",
        "fast"
      ],
      "description": "exact counts every current document now (the default); fast may answer from stored snapshots or a sample"
    }
  }
}
```

</details>

### Tool list_records

**List Records of Corpora**

| Read-only | Idempotent | Profiles |
| --- | --- | --- |
| yes: the tool changes no data | yes: repeating the same call has no further effect | [`read`](#profile-read), [`ingest`](#profile-ingest) |

Description the agent receives:

```text
Browse the Records of one or more Corpora without a question: by acceptance time, metadata, modality, in a stable order.
Returns {"items": [{"record_id", "source", "current_version_id", "withdrawn"}], "next_page_cursor", "excluded_corpora"}. Pass exactly one of corpus_id or corpus_ids. order record_id (the default) is ascending ID order, order accepted_at_desc lists the most recently accepted first. When next_page_cursor is present, call again with the same arguments and it as page_cursor. Items only name Records: call read_record for their content, or search with filter.record_ids to rank passages inside them. Use count_records for a plain total.
```

| Argument | Type | Required | Description |
| --- | --- | --- | --- |
| `corpus_id` | string | no | one Corpus, from list_corpora; give this or corpus_ids<br><br>At least 1 character. |
| `corpus_ids` | array of string | no | up to 16 Corpora; give this or corpus_id<br><br>At least 1 item. At most 16 items. Items are unique. Each item: at least 1 character. |
| `metadata` | array of object | no | typed predicates, all of which must hold (ANDed), at most one per field. A Corpus without a requested filter field is left out and named in excluded_corpora, not searched unfiltered<br><br>At least 1 item. At most 16 items. |
| `modality` | string | no | One of `text`, `image`, `audio`, `video`. |
| `order` | string | no | record_id is ascending ID order (the default); accepted_at_desc lists the most recently accepted first<br><br>One of `record_id`, `accepted_at_desc`. |
| `accepted_after` | string | no | inclusive lower bound on the time the current Version was accepted by Quivr (not the document's own date; filter metadata.published_at for that); RFC 3339 with an offset, for example 2026-01-01T00:00:00Z<br><br>At least 1 character. |
| `accepted_before` | string | no | exclusive upper bound on the time the current Version was accepted; RFC 3339 with an offset<br><br>At least 1 character. |
| `page_cursor` | string | no | next_page_cursor from a previous call with the same other arguments; omit for the first page<br><br>At least 1 character. |
| `limit` | integer | no | most Records per page; the server default is 100<br><br>Minimum 1. Maximum 100. |

<details>
<summary>Input schema</summary>

```json
{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "corpus_id": {
      "type": "string",
      "minLength": 1,
      "description": "one Corpus, from list_corpora; give this or corpus_ids"
    },
    "corpus_ids": {
      "type": "array",
      "minItems": 1,
      "maxItems": 16,
      "uniqueItems": true,
      "items": {
        "type": "string",
        "minLength": 1
      },
      "description": "up to 16 Corpora; give this or corpus_id"
    },
    "metadata": {
      "type": "array",
      "minItems": 1,
      "maxItems": 16,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": [
          "field"
        ],
        "minProperties": 2,
        "properties": {
          "field": {
            "type": "string",
            "pattern": "^(metadata\\.)?[a-z][a-z0-9_]{0,63}$",
            "description": "a common field (metadata.language, metadata.published_at, metadata.source_type, metadata.source, metadata.author, metadata.subjects, metadata.tags, metadata.country, metadata.place) or a field the Corpus mapping declares filterable; facets lists the values that exist"
          },
          "any_of": {
            "type": "array",
            "minItems": 1,
            "maxItems": 50,
            "items": {
              "anyOf": [
                {
                  "type": "string",
                  "minLength": 1,
                  "maxLength": 200
                },
                {
                  "type": "number"
                },
                {
                  "type": "boolean"
                }
              ]
            },
            "description": "exact equality with one value, or any of several, for value fields such as metadata.language or metadata.tags; an array field such as metadata.tags matches when any element equals a value. Not for a date range or a date facet bucket: use gte and lte"
          },
          "gte": {
            "type": "string",
            "minLength": 1,
            "description": "inclusive lower bound for a datetime field such as metadata.published_at, an RFC 3339 timestamp with an offset, for example 2026-01-01T00:00:00Z; the server normalizes it to UTC milliseconds, truncating finer digits. For a date facet bucket, the bucket value"
          },
          "lte": {
            "type": "string",
            "minLength": 1,
            "description": "inclusive upper bound for a datetime field, an RFC 3339 timestamp with an offset. For a date facet bucket, one millisecond before the next UTC bucket starts, such as 2026-12-31T23:59:59.999Z for a December bucket"
          }
        }
      },
      "description": "typed predicates, all of which must hold (ANDed), at most one per field. A Corpus without a requested filter field is left out and named in excluded_corpora, not searched unfiltered"
    },
    "modality": {
      "type": "string",
      "enum": [
        "text",
        "image",
        "audio",
        "video"
      ]
    },
    "order": {
      "type": "string",
      "enum": [
        "record_id",
        "accepted_at_desc"
      ],
      "description": "record_id is ascending ID order (the default); accepted_at_desc lists the most recently accepted first"
    },
    "accepted_after": {
      "type": "string",
      "minLength": 1,
      "description": "inclusive lower bound on the time the current Version was accepted by Quivr (not the document's own date; filter metadata.published_at for that); RFC 3339 with an offset, for example 2026-01-01T00:00:00Z"
    },
    "accepted_before": {
      "type": "string",
      "minLength": 1,
      "description": "exclusive upper bound on the time the current Version was accepted; RFC 3339 with an offset"
    },
    "page_cursor": {
      "type": "string",
      "minLength": 1,
      "description": "next_page_cursor from a previous call with the same other arguments; omit for the first page"
    },
    "limit": {
      "type": "integer",
      "minimum": 1,
      "maximum": 100,
      "description": "most Records per page; the server default is 100"
    }
  }
}
```

</details>

### Tool count_records

**Count Records of a Corpus**

| Read-only | Idempotent | Profiles |
| --- | --- | --- |
| yes: the tool changes no data | yes: repeating the same call has no further effect | [`read`](#profile-read), [`ingest`](#profile-ingest) |

Description the agent receives:

```text
Count the Records of one Corpus whose current Version was accepted in a time range, or all of them.
Returns {"count", "approximate", "complete", "observed_at"}; approximate or complete false means the count is an estimate. Bounds are RFC 3339 timestamps with an offset, so convert a local day into UTC bounds yourself. For metadata filters use facets.
```

| Argument | Type | Required | Description |
| --- | --- | --- | --- |
| `corpus_id` | string | yes | Corpus to count, from list_corpora<br><br>At least 1 character. |
| `accepted_after` | string | no | inclusive lower bound on the time the current Version was accepted by Quivr (not the document's own date; filter metadata.published_at for that); RFC 3339 with an offset, for example 2026-01-01T00:00:00Z<br><br>At least 1 character. |
| `accepted_before` | string | no | exclusive upper bound on the time the current Version was accepted; RFC 3339 with an offset<br><br>At least 1 character. |

<details>
<summary>Input schema</summary>

```json
{
  "type": "object",
  "additionalProperties": false,
  "required": [
    "corpus_id"
  ],
  "properties": {
    "corpus_id": {
      "type": "string",
      "minLength": 1,
      "description": "Corpus to count, from list_corpora"
    },
    "accepted_after": {
      "type": "string",
      "minLength": 1,
      "description": "inclusive lower bound on the time the current Version was accepted by Quivr (not the document's own date; filter metadata.published_at for that); RFC 3339 with an offset, for example 2026-01-01T00:00:00Z"
    },
    "accepted_before": {
      "type": "string",
      "minLength": 1,
      "description": "exclusive upper bound on the time the current Version was accepted; RFC 3339 with an offset"
    }
  }
}
```

</details>

### Tool read_record

**Read a Record**

| Read-only | Idempotent | Profiles |
| --- | --- | --- |
| yes: the tool changes no data | yes: repeating the same call has no further effect | [`read`](#profile-read), [`ingest`](#profile-ingest) |

Description the agent receives:

```text
Read a Record and one of its Versions, to expand a search hit into its context or check a citation.
Pass the record_id of a hit, and its version_id to read exactly the Version the excerpt came from; omit version_id to read the Record's current Version.
Without any window argument it returns the whole Version: {"record": {"record_id", "source", "current_version_id", "withdrawn"}, "version": {"version_id", "record_id", "availability", "manifest", "processing", "relations", ...}}, where version.manifest.parts holds every Part with its key, role and content, and a hit's excerpt offsets index the text of the Part whose key is the hit's part_key. A long transcript can fill an agent's context, so prefer a window.
Giving any of part_keys, offset, around_offset, max_chars or include_extensions returns a bounded view instead: the same record and version, with each text Part's content.text cut to the window [window_start, window_end) of at most max_chars (default 12000) Unicode code points, the same unit as search excerpt offsets, so window_start + index into text is the offset to cite. Each Part also carries total_codepoints and has_more (true when text continues after window_end). offset starts the window there; around_offset centres it on a search hit's excerpt.start; neither starts at 0; give at most one. An offset past the end gives an empty window. part_keys selects the Parts to return (default every Part; unknown keys are refused). Extension data is left out unless include_extensions is true. The result also has top-level withdrawn (the Record was withdrawn) and is_current (this Version is the Record's current one); when is_current is false a newer Version exists.
```

| Argument | Type | Required | Description |
| --- | --- | --- | --- |
| `record_id` | string | yes | record_id of a search hit<br><br>At least 1 character. |
| `version_id` | string | no | version_id to read; omit for the Record's current Version<br><br>At least 1 character. |
| `part_keys` | array of string | no | keys of the Parts to return (a hit's part_key); omit for every Part<br><br>At least 1 item. At most 64 items. Items are unique. Each item: at least 1 character. |
| `offset` | integer | no | first Unicode code point of the window in each Part's text; omit to start at 0; not with around_offset<br><br>Minimum 0. |
| `around_offset` | integer | no | centre the window on this code point, such as a hit's excerpt.start; not with offset<br><br>Minimum 0. |
| `max_chars` | integer | no | most Unicode code points of text per Part; the default is 12000<br><br>Minimum 1. Maximum 100000. |
| `include_extensions` | boolean | no | true keeps the extensions of the Version and its Parts; the default is false |

<details>
<summary>Input schema</summary>

```json
{
  "type": "object",
  "additionalProperties": false,
  "required": [
    "record_id"
  ],
  "properties": {
    "record_id": {
      "type": "string",
      "minLength": 1,
      "description": "record_id of a search hit"
    },
    "version_id": {
      "type": "string",
      "minLength": 1,
      "description": "version_id to read; omit for the Record's current Version"
    },
    "part_keys": {
      "type": "array",
      "minItems": 1,
      "maxItems": 64,
      "uniqueItems": true,
      "items": {
        "type": "string",
        "minLength": 1
      },
      "description": "keys of the Parts to return (a hit's part_key); omit for every Part"
    },
    "offset": {
      "type": "integer",
      "minimum": 0,
      "description": "first Unicode code point of the window in each Part's text; omit to start at 0; not with around_offset"
    },
    "around_offset": {
      "type": "integer",
      "minimum": 0,
      "description": "centre the window on this code point, such as a hit's excerpt.start; not with offset"
    },
    "max_chars": {
      "type": "integer",
      "minimum": 1,
      "maximum": 100000,
      "description": "most Unicode code points of text per Part; the default is 12000"
    },
    "include_extensions": {
      "type": "boolean",
      "description": "true keeps the extensions of the Version and its Parts; the default is false"
    }
  }
}
```

</details>

### Tool ingest_text

**Ingest text into a Corpus**

| Read-only | Idempotent | Profiles |
| --- | --- | --- |
| no: the tool can change data | yes: repeating the same call has no further effect | [`ingest`](#profile-ingest) |

Description the agent receives:

```text
Add text to a Corpus as a Record, so that search can find it later. Use it to store knowledge worth keeping, such as notes or a document you were given.
record_key is your stable name for the Record within the Corpus and namespace: sending another text with the same record_key corrects the Record with a new Record Version; earlier Versions stay readable. namespace groups your Records; it defaults to "mcp".
Ingestion is asynchronous. The call returns an Ingestion Receipt as soon as the text is accepted: {"receipt_id", "state", "outcome", "record_id", "version_id", "availability", "processing", "diagnostics", "source"}. state is pending, then resolved with an outcome (created, duplicate or conflict). The text is searchable only once availability.searchable is true: call read_receipt with the receipt_id until then.
Retries are safe: idempotency_key defaults to a digest of corpus_id, namespace, record_key and text, so repeating the same call returns the same Receipt instead of a duplicate. When that Receipt's Version has since been replaced by another text for the same record_key, the call ingests the text again so it becomes current once more; to go back while the replacing text is not searchable yet, pass your own idempotency_key. A key you pass controls replay yourself; reusing one with different arguments is refused with idempotency_conflict.
```

| Argument | Type | Required | Description |
| --- | --- | --- | --- |
| `corpus_id` | string | yes | Corpus to add the text to, from list_corpora<br><br>At least 1 character. |
| `record_key` | string | yes | your stable name for this Record; the same record_key corrects the same Record<br><br>At least 1 character. |
| `text` | string | yes | the full text of the Record<br><br>At least 1 character. |
| `namespace` | string | no | source namespace the record_key belongs to; omit to use mcp<br><br>At least 1 character. |
| `idempotency_key` | string | no | retry key; omit to derive it from corpus_id, namespace, record_key and text<br><br>At least 1 character. |

<details>
<summary>Input schema</summary>

```json
{
  "type": "object",
  "additionalProperties": false,
  "required": [
    "corpus_id",
    "record_key",
    "text"
  ],
  "properties": {
    "corpus_id": {
      "type": "string",
      "minLength": 1,
      "description": "Corpus to add the text to, from list_corpora"
    },
    "record_key": {
      "type": "string",
      "minLength": 1,
      "description": "your stable name for this Record; the same record_key corrects the same Record"
    },
    "text": {
      "type": "string",
      "minLength": 1,
      "description": "the full text of the Record"
    },
    "namespace": {
      "type": "string",
      "minLength": 1,
      "description": "source namespace the record_key belongs to; omit to use mcp"
    },
    "idempotency_key": {
      "type": "string",
      "minLength": 1,
      "description": "retry key; omit to derive it from corpus_id, namespace, record_key and text"
    }
  }
}
```

</details>

### Tool read_receipt

**Read an Ingestion Receipt**

| Read-only | Idempotent | Profiles |
| --- | --- | --- |
| yes: the tool changes no data | yes: repeating the same call has no further effect | [`ingest`](#profile-ingest) |

Description the agent receives:

```text
Read the Ingestion Receipt that ingest_text returned, to follow its text until it is searchable.
Returns {"receipt_id", "state", "outcome", "record_id", "version_id", "availability", "processing", "diagnostics", "source"}. state pending means the text is accepted but not yet processed. state resolved carries an outcome: created (a new Record Version), duplicate (the same text was already the Record's content) or conflict (see diagnostics). availability {"state", "is_current", "searchable"} describes the Record Version and appears once it exists: call again until availability.searchable is true, then search finds the text. Stop calling and report the diagnostics when outcome is conflict, availability.state is quarantined, processing.state is blocked (the diagnostics explain what needs attention), or availability.state is retrieval_ready while is_current is false (a newer text for the same record_key replaced this Version). A Version still building reports is_current false until it becomes current: keep following it.
```

| Argument | Type | Required | Description |
| --- | --- | --- | --- |
| `receipt_id` | string | yes | receipt_id returned by ingest_text<br><br>At least 1 character. |

<details>
<summary>Input schema</summary>

```json
{
  "type": "object",
  "additionalProperties": false,
  "required": [
    "receipt_id"
  ],
  "properties": {
    "receipt_id": {
      "type": "string",
      "minLength": 1,
      "description": "receipt_id returned by ingest_text"
    }
  }
}
```

</details>
