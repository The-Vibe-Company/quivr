// What may reach a hosted model. Photos, video and anything derived from them
// (captions, alternative text, OCR, vision descriptions, EXIF/IPTC) stay on the
// server side: they are never sent to the model, in a first turn or a follow-up,
// and never cited. Text and audio transcripts are admitted.
//
// The engine already searches only text and audio (`filter.modalities`), so this
// is the second fence: it drops what a hit or a Part still shows as media.
import { sliceCodePoints } from "./codepoints.ts";
import { asArray, asObject, asString, type Json } from "./util.ts";

/** The modalities every search of the agent is fenced to, whatever the model asks. */
export const ADMITTED_MODALITIES = ["text", "audio"] as const;
type Admitted = (typeof ADMITTED_MODALITIES)[number];

const MEDIA_MODALITIES = new Set(["image", "video"]);
// Roles of Parts that describe or are read out of a picture.
const MEDIA_DERIVED_ROLE = /caption|alt[-_ ]?text|ocr|vision|thumbnail|photo|picture|image|exif|iptc|description|legend/iu;

/**
 * Whether a search hit may be shown to the model: text or audio, no image region, no image
 * media, and inside the turn's scope (`scope` can only narrow the two admitted modalities).
 */
export function admitHit(hit: Json, scope: readonly Admitted[] = ADMITTED_MODALITIES): boolean {
  const modality = asString(hit.modality) ?? "text";
  if (modality !== "text" && modality !== "audio") return false;
  if (!scope.includes(modality)) return false;
  if (hit.region !== undefined) return false;
  const mediaModality = asString(asObject(hit.media)?.modality);
  if (mediaModality && MEDIA_MODALITIES.has(mediaModality)) return false;
  return true;
}

/** Whether a Part is text whose role says it describes or was read out of a picture. */
export function mediaDerivedRole(part: Json): boolean {
  const role = asString(part.role);
  return Boolean(role && MEDIA_DERIVED_ROLE.test(role));
}

/** Whether a Part of a read Record may be shown to the model: text, and not derived from a picture by its role. */
export function admitPart(part: Json): boolean {
  return asString(asObject(part.content)?.kind) === "text" && !mediaDerivedRole(part);
}

export type PartModality = "text" | "audio" | "media" | "unknown";

/**
 * The modality of each Part of a manifest, from the manifest itself: a Part under a blob (through
 * `parent_key`, however deep) is of that blob's kind, so the caption, title and metadata text of a
 * photo are `media` and the transcript of a recording is `audio`, whatever their roles are called
 * and whatever the modality of the hit that led to the Record. A Part under no blob is `text`.
 * A Part is never given the modality of a sibling.
 *
 * A Part whose chain cannot be followed to its end (a parent the manifest does not hold, a loop, a
 * chain too deep) is `unknown`: missing context never authorizes text. A reply narrowed to some Parts
 * leaves out their parents, so the caller completes the manifest before it trusts a classification.
 */
export function classifyParts(parts: unknown): Map<string, PartModality> {
  const byKey = new Map<string, Json>();
  for (const raw of asArray(parts)) {
    const part = asObject(raw);
    const key = asString(part?.key);
    if (part && key) byKey.set(key, part);
  }
  const out = new Map<string, PartModality>();
  for (const [key, part] of byKey) {
    let kind: PartModality = "unknown";
    let at: Json | undefined = part;
    for (let depth = 0; at && depth < 8; depth++) {
      const content = asObject(at.content);
      if (asString(content?.kind) === "blob") {
        const type = asString(content?.media_type) ?? "";
        kind = type.startsWith("audio/") ? "audio" : type.startsWith("image/") || type.startsWith("video/") ? "media" : "text";
        break;
      }
      const parent = asString(at.parent_key);
      // No parent: a root that is not a blob, so a written Part. A parent that is absent: unknown.
      if (!parent) {
        kind = "text";
        break;
      }
      at = byKey.get(parent);
    }
    out.set(key, kind);
  }
  return out;
}

/** The parent keys the manifest refers to but does not hold: what to fetch before classifying. */
export function missingParents(parts: unknown): string[] {
  const held = new Set<string>();
  const wanted = new Set<string>();
  for (const raw of asArray(parts)) {
    const part = asObject(raw);
    const key = asString(part?.key);
    if (key) held.add(key);
    const parent = asString(part?.parent_key);
    if (parent) wanted.add(parent);
  }
  return [...wanted].filter((k) => !held.has(k));
}

// The only common metadata fields the model sees: none can carry a picture's description.
const MODEL_METADATA = ["language", "published_at", "source", "source_type", "author", "country", "place"] as const;

/** `common_metadata` reduced to the fields in {@link MODEL_METADATA}, scalar values only. */
export function modelMetadata(meta: unknown): Record<string, string> {
  const source = asObject(meta) ?? {};
  const out: Record<string, string> = {};
  for (const key of MODEL_METADATA) {
    const value = source[key];
    if (typeof value === "string" && value) out[key] = sliceCodePoints(value, 0, 200);
  }
  return out;
}

/** Whether a read result carries a media-only Record: no admitted text Part at all. */
export function hasAdmittedText(parts: unknown): boolean {
  return asArray(parts).some((p) => {
    const part = asObject(p);
    return part !== undefined && admitPart(part);
  });
}

/**
 * The metadata fields whose counted values the hosted model may read. A corpus can declare any
 * field it likes, including ones that hold what a picture's caption would; only these common
 * descriptive fields are counted for the model.
 */
export const FACET_FIELDS = ["language", "published_at", "subjects", "tags", "country", "place", "source", "source_type", "author"] as const;
