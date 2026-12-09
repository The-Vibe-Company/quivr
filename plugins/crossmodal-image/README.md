# Cross-Modal Image Enrichment and Embedding Plugin

[Operator guide](https://docs.quivr.thevibecompany.co/plugins/crossmodal-image)

First-party Quivr plugin (`crossmodal.image`) that enriches image Blobs and embeds full images or spatial regions into Cross-modal Vector Spaces searchable via natural language.

## Contributions

- **Normalizer** (`image/png`, `image/jpeg`, `image/gif`): verifies the input Blob (including pixel/dimension limits before full pixel decoding), preserves it as an immutable Blob Part (`key: "image", role: "image"`), and records normalized image dimensions and format under the `crossmodal.image.metadata` v1 extension.
- **Ingestion** (512 dimensions, cosine, `indexes: [image]`, `query_modalities: [text]`):
  - `crossmodal.image.vision` (`model: crossmodal/builtin-vision-512`): served exclusively by `backend: builtin`.
  - `crossmodal.image.external` (`model: crossmodal/http-vision-512`): served exclusively by `backend: http`.

  Each space reads verified image Blob Parts by signed reference, produces full-frame or grid spatial regions with normalized `[0, 1]` bounding-box provenance (`region`), and embeds both image regions and natural-language search queries into the same vector space.

  With `backend: http`, the full-frame region sends the original image bytes with their media type; grid regions send PNG crops. All requests share one pooled keep-alive HTTP client that never follows redirects.

## Configuration

| Field | Default | Description |
| --- | --- | --- |
| `backend` | `builtin` | `builtin` deterministic visual/text encoder (`crossmodal.image.vision`), or `http` for an external cross-modal embedding endpoint (`crossmodal.image.external`). |
| `base_url` | — | Required when `backend` is `http`. Valid `http` or `https` URL with a hostname, no userinfo, and no whitespace or control characters. |
| `auth` | `none` | `none`, `bearer`, or `api-key` (reads `CROSSMODAL_API_KEY`). |
| `model` | space default | Optional model identifier; must match the requested space's declared model (`crossmodal/builtin-vision-512` or `crossmodal/http-vision-512`). |
| `region_mode` | `full` | `full` (whole image) or `grid` (full image plus `grid_rows x grid_cols` spatial crops). |
| `grid_rows` | `2` | Grid rows (`1..4`) when `region_mode` is `grid`. |
| `grid_cols` | `2` | Grid columns (`1..4`) when `region_mode` is `grid`. |
| `max_image_bytes` | `10485760` | Maximum raw image size in bytes (`1024..10485760`, 10 MiB max). |
| `request_timeout_ms` | `15000` | Per-attempt HTTP timeout in milliseconds for image-region calls (`500..30000`), bounded by the remaining `timeout_ms: 120000` invocation budget across grid regions (embedded up to 4 at a time, in deterministic segment order). |
| `query_request_timeout_ms` | `4000` | HTTP timeout in milliseconds for fail-fast single-attempt text queries (`500..8000`, strictly within `query_timeout_ms: 10000`). |

## Local certification

```bash
quivr plugin inspect plugins/crossmodal-image
quivr plugin test plugins/crossmodal-image
```
