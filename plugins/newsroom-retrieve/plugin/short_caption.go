package plugin

import (
	"fmt"
	"slices"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const weakCaptionMaxRunes = 80

// visualRegionLabels maps the accepted visual_regions values onto the
// labels for whole-image and joint segments. Corner crops are excluded from
// Text->Image scoring when non-crop candidates exist (filterNonCropVisualCandidates).
var visualRegionLabels = map[string]string{
	"full":        "visual_full",
	"visual_full": "visual_full",
	"joint":       "joint",
}

// validateVisualRegions normalizes visual_regions to deduplicated, sorted region labels.
func validateVisualRegions(cfg *configuration) error {
	if cfg.VisualRegions != nil {
		labels := make([]string, 0, len(cfg.VisualRegions))
		for _, v := range cfg.VisualRegions {
			label, ok := visualRegionLabels[v]
			if !ok {
				return quivrplugin.TerminalSearchError("invalid_configuration", fmt.Sprintf("visual_regions entries must be \"full\", \"visual_full\" or \"joint\" (got %q)", v))
			}
			if !slices.Contains(labels, label) {
				labels = append(labels, label)
			}
		}
		if len(labels) == 0 {
			return quivrplugin.TerminalSearchError("invalid_configuration", "visual_regions must name at least one region when set")
		}
		slices.Sort(labels)
		cfg.VisualRegions = labels
	}
	return nil
}

// textToImageVisualFilter keeps only the selected
// regions. Full-frame multimodal-embed segments have no label, so selecting
// visual_full also includes unlabeled images. Otherwise it is textToImageFilter.
// Image->Image legs keep crops for localized image queries.
func (c configuration) textToImageVisualFilter() *quivrplugin.CandidateFilter {
	if len(c.VisualRegions) == 0 {
		return textToImageFilter()
	}
	labels := slices.Clone(c.VisualRegions)
	if slices.Contains(labels, "visual_full") {
		labels = append(labels, "")
	}
	return &quivrplugin.CandidateFilter{Modalities: []string{"image"}, RegionLabels: labels}
}
