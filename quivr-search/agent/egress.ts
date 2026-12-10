// What may reach a hosted model. Photos, video and anything derived from them
// (captions, alternative text, OCR, vision descriptions, EXIF/IPTC) stay on the
// server side: they are never sent to the model, in a first turn or a follow-up,
// and never cited. Text and audio transcripts are admitted.
//
// The engine already searches only text and audio (`filter.modalities`), so this
// is the second fence: it drops what a hit or a Part still shows as media.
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

/** Whether a Part of a read Record may be shown to the model: text, and not derived from a picture. */
export function admitPart(part: Json): boolean {
  const content = asObject(part.content);
  if (asString(content?.kind) !== "text") return false;
  const role = asString(part.role);
  return !(role && MEDIA_DERIVED_ROLE.test(role));
}

// The only common metadata fields the model sees: none can carry a picture's description.
const MODEL_METADATA = ["language", "published_at", "source", "source_type", "author", "country", "place"] as const;

/** `common_metadata` reduced to the fields in {@link MODEL_METADATA}, scalar values only. */
export function modelMetadata(meta: unknown): Record<string, string> {
  const source = asObject(meta) ?? {};
  const out: Record<string, string> = {};
  for (const key of MODEL_METADATA) {
    const value = source[key];
    if (typeof value === "string" && value) out[key] = value.slice(0, 200);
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
