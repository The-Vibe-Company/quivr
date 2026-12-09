# Object Storage Prefix Connector

Streams individual objects (text, XML, documents, images) under an S3-compatible prefix through Quivr attachment upload grants with resumable checkpoints.

See the [prefix plugin page](https://docs.quivr.thevibecompany.co/plugins/object-storage-prefix) for setup and a photo pairing recipe.

## Modes

- `key` (default): streams objects in lexicographic key order using `ListObjectsV2` `StartAfter`. Best for append-only, backfilled, or large prefixes.
- `timestamp`: orders objects by `(LastModified, Key)` and resumes strictly after `(last_modified, last_key)` so newly uploaded and overwritten objects are picked up incrementally. Because S3 `ListObjectsV2` does not order by `LastModified`, `timestamp` mode scans the prefix into a bounded top-K snapshot (reused across pages within a run); prefer `key` mode for very large prefixes.

## Configuration

| Field | Required | Description |
| --- | --- | --- |
| `bucket` | Yes | S3-compatible bucket name. |
| `prefix` | Yes | Object key prefix (may be empty `""`). |
| `region` | Yes | S3 signing region. |
| `endpoint` | No | Optional HTTP(S) origin for an S3-compatible store (uses path-style addressing). |
| `object_patterns` | No | Slash-aware globs (`**` spans directories). Defaults to `["**"]`. |
| `exclude_patterns` | No | Slash-aware globs to skip. |
| `checkpoint_mode` | No | `key` (default) or `timestamp`. |
| `media_type` | No | Fixed media type override for every matched object. |
| `media_type_by_extension` | No | Map of lowercase file extension (for example `.xml`, `.png`) to media type. |
| `allowed_media_types` | No | Optional allowlist of resolved media types. |
| `record_key_pattern` | No | Go regexp with one capture group on the object key. Defaults to the key relative to `prefix`. |
| `source_position_pattern` | No | Go regexp with one capture group of decimal digits for revision ordering. |
| `batch_size` | No | Objects per page (`1..1000`, default `100`). |
| `concurrency` | No | Concurrent item submissions and parallel object reads (`1..32`, default `1`). The connector prefetches listed objects up to this bound while still emitting items in listing order. |
| `max_object_bytes` | No | Maximum object size in bytes (`1..26214400`, default `26214400`). |
| `skip_oversized` | No | Skip empty or oversized objects instead of failing (default `true`). |
| `sidecars` | No | Pair metadata documents with the media files they name (see below). Needs Plugin API 0.26. |

## Sidecar pairing

Some sources deliver a photo as two objects: the media file, and a metadata
document that describes it, such as a NewsML-G2 picture item. With `sidecars`,
the connector turns each pair into one Record. The document is the item's
`source` attachment, so its normalizer describes the Record (title, caption,
subjects, `common_metadata.persons`). The media file is a `companion`
attachment, published as the `media` Blob Part with the dimensions and
thumbnails of its own normalizer ([ADR 0011](../../docs/adr/0011-companion-blobs-are-published-beside-the-normalized-manifest.md)).

| `sidecars` field | Required | Description |
| --- | --- | --- |
| `patterns` | Yes | Globs of the metadata documents. |
| `reference_pattern` | Yes | Go regexp with one capture group, matched against the document bytes; each match is a reference to a media file. |
| `media_patterns` | Yes | Globs of the objects a document may attach. They must also be objects the connector ingests (`prefix`, `object_patterns`, `exclude_patterns`). |
| `reference_hosts` | No | Host names that serve this bucket's keys at the URL path, such as a custom domain. |
| `wait_seconds` | No | How long a document waits for a media file that is not in the bucket yet (default `0`, at most 7 days). |
| `ingest_lone_media` | No | `false` ingests media files only through a document (default `true`). |

- **Only this bucket.** A reference resolves to a key only when it is a
  relative path, `s3://<bucket>/<key>`, or an http(s) URL of the configured
  bucket: on `endpoint`, on Amazon S3 in path or virtual-hosted style, or on a
  `reference_hosts` name. The URL path is decoded once. Any other reference is
  ignored and never fetched. The media file is read with the connector's own
  credential, like any object.
- **One Record per photo.** The paired item takes the media file's Record Key,
  so set `record_key_pattern` to capture the same key from both object names.
  A media file without a document is ingested alone, as before. A document
  that names no media file of the bucket is ingested as an ordinary object.
- **Either arrival order.** A paired item's Source Position is its usual
  position plus 10^255, and with `sidecars` lone positions are bounded to 255
  digits. A lone media file read before or after its document is therefore
  never the current Version. The checkpoint also remembers the last 64
  attached media files with their documents: their own listing is skipped,
  and a media file overwritten since is paired again with its document while
  that document is unchanged (otherwise it is a lone media file). Document-first
  arrival needs `wait_seconds` to cover the delay between the uploads. A
  document whose media file is missing then waits in the checkpoint until the
  file appears or `wait_seconds` pass, and is then ingested alone under the
  media file's Record Key. With `wait_seconds: 0`, or when 64 documents (32 KiB)
  already wait, it is ingested alone at once. A media file that arrives later
  is then never paired: it is ingested alone as an older Version, or skipped
  when `ingest_lone_media` is false.
- **Backfills.** Set `ingest_lone_media: false` when every media file has a
  document and the media files may be listed after their documents, as in key
  order. Otherwise each such media file also becomes an older, superseded
  Version.
- Page diagnostics report `pairs_done`, `documents_alone` and
  `documents_waiting`.

## Credentials

Deposit a credential with `access_key_id`, `secret_access_key`, and optional `session_token`. Ambient AWS environment credentials are never read.

## Local certification

```bash
quivr plugin inspect plugins/object-storage-prefix
python3 scripts/plugin_object_storage_prefix_fixtures.py /tmp/prefix-fixtures  # key, timestamp and sidecar fixtures
```
