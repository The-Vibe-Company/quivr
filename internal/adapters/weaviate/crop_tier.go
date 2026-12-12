package weaviate

import (
	"context"
	"errors"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// A crop tier (content.VectorIndex.Crop) splits one space of a generation
// into two named vectors. Segments with an image region label, such as the
// visual crops of an image, store their vectors in the crop vector; every
// other segment stores them in the primary vector, which therefore holds no
// crop. A search that selects only unlabelled segments ranks the primary
// graph alone and needs no region filter. One that selects only labels ranks
// the crop graph alone. Any other ranks both and merges them.

// errCropTierNativeHybrid rejects Weaviate's own hybrid query over both
// graphs of a crop tier: it fuses within one graph, so callers fuse the
// keyword and vector legs themselves.
var errCropTierNativeHybrid = errors.New("native hybrid query over a crop tier")

// cropLeg is the crop graph a semantic read also ranks, with its filter.
type cropLeg struct {
	target string
	where  filter
}

// cropVectorName is the named vector a crop-tier generation stores the
// vectors of a space's region-labelled segments under, "" when g keeps the
// space in one graph. Like VectorName, it hashes no runtime or build setting.
func cropVectorName(g content.Generation, space string) string {
	crop := cropIndex(g, space)
	if crop == nil {
		return ""
	}
	return "c_" + content.Hash([]byte("quivr/crop-vector/v1\x00" + space + "\x00" + crop.Quantization))[:24]
}

// cropIndex is the crop-tier index setting g records for space. Only a
// modality-projected generation writes the region labels that route a
// vector to it; any other keeps one graph.
func cropIndex(g content.Generation, space string) *content.VectorIndex {
	if !g.SpacesProjected || !g.ModalityProjected {
		return nil
	}
	if sp := generationSpace(g, space); sp != nil && sp.Index != nil {
		return sp.Index.Crop
	}
	return nil
}

// cropRuntimeIndex is runtimeIndex for the crop vector of sp, whose
// generation records a crop tier. The deployment's crop setting supplies the
// query controls; once it records none, the graph keeps its snapshot.
func (s *Store) cropRuntimeIndex(sp content.GenerationSpace) (*content.VectorIndex, bool) {
	index := *sp.Index.Crop
	if index.InitialRescoreLimit != 0 {
		index.RescoreLimit = index.InitialRescoreLimit
	}
	if s.RuntimeIndex == nil {
		return &index, true
	}
	runtime := s.RuntimeIndex(sp.ID).Crop
	if runtime == nil {
		return &index, false
	}
	return withRuntimeSettings(index, *runtime)
}

// cropTiered reports whether g stores any space's crops in a crop tier.
func cropTiered(g content.Generation) bool {
	return slices.ContainsFunc(g.Spaces, func(sp content.GenerationSpace) bool { return cropIndex(g, sp.ID) != nil })
}

// placeCropVectors moves the vectors of a segment with a region label from
// each crop-tier space's primary named vector to its crop vector, so the
// primary graph holds no crop. The object identity hashes payloads by space,
// never by vector name, so it is the same in either tier. Unlabelled
// segments and generations without a crop tier keep their vectors in place.
func (s *Store) placeCropVectors(g content.Generation, object *projectionObject, label string) {
	if label == "" {
		return
	}
	for _, sp := range g.Spaces {
		if cropIndex(g, sp.ID) == nil {
			continue
		}
		names := s.namesForSpace(g, sp.ID)
		primary, crop := names.primary, names.crop
		vector, ok := object.Vectors[primary]
		if !ok {
			continue
		}
		delete(object.Vectors, primary)
		object.Vectors[crop] = vector
		if raw, ok := object.encoded[primary]; ok {
			delete(object.encoded, primary)
			object.encoded[crop] = raw
		}
	}
}

// anchorRegionLabel is the region label an anchor's properties carry.
func anchorRegionLabel(properties map[string]any) string {
	label, _ := properties[regionLabelProperty].(string)
	return label
}

// cropTiers reports which graphs of a crop tier can hold segments a region
// inclusion keeps: unlabelled segments live in the primary graph, labelled
// ones in the crop graph. No inclusion keeps both. Exclusions never drop an
// unlabelled segment, so they leave the choice to the inclusion.
func cropTiers(include []string) (primary, labelled bool) {
	if len(include) == 0 {
		return true, true
	}
	return slices.Contains(include, ""), slices.ContainsFunc(include, func(label string) bool { return label != "" })
}

// cropTierBranch plans a read of branch, whose target is a primary vector,
// with the crop vector crop of a crop-tier generation ("" for none). where is
// the read's whole filter and unlabelled the same filter without its region
// clause, which a semantic read of the primary graph does not need: that
// graph holds only unlabelled segments, which an inclusion of "" and every
// exclusion keep. It returns the branch and the filter of its primary read.
func cropTierBranch(branch searchBranch, crop string, include []string, where, unlabelled filter) (searchBranch, filter) {
	if crop == "" {
		return branch, where
	}
	primary, labelled := cropTiers(include)
	if !primary {
		branch.target = crop
		return branch, where
	}
	if labelled {
		branch.crop = &cropLeg{target: crop, where: where}
	}
	if branch.mode != "semantic" {
		// A hybrid read's keyword leg still applies the region clause.
		return branch, where
	}
	return branch, unlabelled
}

// searchCropTierRows is searchRowFields for a semantic branch with a crop
// leg: the primary vector is ranked with where and the crop vector with the
// leg's filter, each for its own top limit (across sub-tenants when the
// generation is sharded), and the rows merge as one graph holding both would
// rank them: by score, then segment and Version id. Both graphs measure
// distances in the same space. Weaviate-side grouping keeps groups per graph,
// so it reports errGroupByUnavailable and callers read the raw passage window
// instead, which merges exactly.
func (s *Store) searchCropTierRows(ctx context.Context, collection string, branch searchBranch, where filter, order searchOrder, limit int, item, text bool, extra, display []string) ([]itemRow, error) {
	switch {
	case branch.groupBy != "":
		return nil, errGroupByUnavailable
	case branch.mode != "semantic":
		return nil, errCropTierNativeHybrid
	}
	leg := *branch.crop
	primary := branch
	primary.crop = nil
	labelled := primary
	labelled.target = leg.target
	results := make([][]itemRow, 2)
	legs, legCtx := errgroup.WithContext(ctx)
	goRecover(legCtx, legs, "crop_tier_primary", func() (err error) {
		results[0], err = s.searchRowFields(legCtx, collection, primary, where, order, limit, item, text, extra, display)
		return err
	})
	goRecover(legCtx, legs, "crop_tier_crop", func() (err error) {
		results[1], err = s.searchRowFields(legCtx, collection, labelled, leg.where, order, limit, item, text, extra, display)
		return err
	})
	if err := legs.Wait(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// Legs cut off by the caller report transport errors.
			return nil, ctxErr
		}
		return nil, err
	}
	return mergeShardRows(results, branch, order, limit), nil
}
