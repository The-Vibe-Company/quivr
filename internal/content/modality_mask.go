package content

import "context"

// Modality bit assignments matching segmentations.modality_mask and
// records.current_modality_mask in PostgreSQL.
const (
	ModalityMaskText  uint8 = 1 << 0 // 1
	ModalityMaskImage uint8 = 1 << 1 // 2
	ModalityMaskAudio uint8 = 1 << 2 // 4
	ModalityMaskVideo uint8 = 1 << 3 // 8
)

// ModalityBit returns the canonical bit for a known modality name, or 0 for an
// empty or unknown modality.
func ModalityBit(modality string) uint8 {
	switch modality {
	case ModalityText:
		return ModalityMaskText
	case ModalityImage:
		return ModalityMaskImage
	case ModalityAudio:
		return ModalityMaskAudio
	case ModalityVideo:
		return ModalityMaskVideo
	default:
		return 0
	}
}

// ModalityMaskFromStrings encodes a non-empty list of known modalities as a
// bitmask. It returns (0, false) if modalities is empty or contains any unknown
// or empty entry.
func ModalityMaskFromStrings(modalities []string) (uint8, bool) {
	if len(modalities) == 0 {
		return 0, false
	}
	var mask uint8
	for _, m := range modalities {
		bit := ModalityBit(m)
		if bit == 0 {
			return 0, false
		}
		mask |= bit
	}
	return mask, true
}

// ModalityMaskCovers reports whether requested is a superset of every modality
// present in corpus. An empty or unknown corpus mask (0) is never covered so
// callers conservatively retain the modality filter.
func ModalityMaskCovers(requested, corpus uint8) bool {
	return corpus != 0 && (corpus&^requested) == 0
}

// SegmentationModalityMask returns the union of modality bits present in seg,
// including ModalityMaskAudio when hasAudioPart is true.
func SegmentationModalityMask(seg Segmentation, hasAudioPart bool) uint8 {
	var mask uint8
	for i := range seg.Segments {
		mask |= ModalityBit(seg.Segments[i].Derivation.InferredModality())
	}
	if hasAudioPart {
		mask |= ModalityMaskAudio
	}
	return mask
}

// CorpusModalityState describes the authoritative set of modalities present in
// a Corpus. Known is false whenever completeness cannot be proven (for example,
// unbackfilled/pending records, segmentation conflicts, missing partial indexes
// or triggers, or an empty corpus).
type CorpusModalityState struct {
	Mask  uint8
	Known bool
}

// CorpusModalityResolver reports authoritative per-Corpus modality bitmasks and
// fences searches that omit redundant modality filters against concurrent
// ingestion of a new modality.
type CorpusModalityResolver interface {
	// CorpusModalities returns the Corpus's modality state, possibly served
	// from a short-lived in-process snapshot. Known=false safely retains the
	// modality filter.
	CorpusModalities(ctx context.Context, organization, corpusID string) (CorpusModalityState, error)
	// CorpusModalitiesCurrent checks canonical state directly (bypassing any
	// local cache) to verify that every Corpus in expected still has Known=true
	// and a modality mask covered by expected[corpusID]. Any mismatch
	// invalidates the local cache for that Corpus and returns false.
	CorpusModalitiesCurrent(ctx context.Context, organization string, expected map[string]uint8) (bool, error)
}

// CorpusModalityObserver is an optional capability on a CorpusModalityResolver
// that lets projection writers immediately invalidate a cached mask when a new
// modality is published in-process.
type CorpusModalityObserver interface {
	ObserveCorpusModalities(organization, corpusID string, mask uint8)
}
