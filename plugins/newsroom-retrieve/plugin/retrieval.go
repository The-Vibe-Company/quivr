package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	maxCandidates = 400
	// Maintain the default instruction sent to the text reranker.
	defaultRerankInstruction = "Given a newsroom search query, judge whether the news article directly answers the query"
)

const (
	legDense     = "dense"
	legLexical   = "lex"
	legDenseView = "dense_view"
	legLexView   = "lex_view"
)

type namedRequest struct {
	Name string
	Req  quivrplugin.CandidateRequest
}

type extraLeg struct {
	Name   string
	Weight float64
	Cands  []quivrplugin.Candidate
}

type configuration struct {
	CacheScores                   bool    `json:"cache_scores"`
	CacheMaxEntries               int     `json:"cache_max_entries"`
	CacheTTLSeconds               int     `json:"cache_ttl_seconds"`
	DenseK                        int     `json:"dense_k"`
	LexicalK                      int     `json:"lexical_k"`
	IncludeLead                   *bool   `json:"include_lead"`
	CleanLexicalQuery             bool    `json:"clean_lexical_query"`
	Fusion                        string  `json:"fusion"`
	FastPhotoFullFrameRRF         bool    `json:"fast_photo_full_frame_rrf"`
	RRFK                          float64 `json:"rrf_k"`
	DenseWeight                   float64 `json:"dense_weight"`
	LexicalWeight                 float64 `json:"lexical_weight"`
	DenseViewMode                 string  `json:"dense_view_mode"`
	DenseViewWeight               float64 `json:"dense_view_weight"`
	DenseViewGrouped              bool    `json:"dense_view_grouped"`
	LexicalViewMode               string  `json:"lexical_view_mode"`
	LexicalViewWeight             float64 `json:"lexical_view_weight"`
	TitleLeadWeight               float64 `json:"title_lead_weight"`
	LeadChars                     int     `json:"lead_chars"`
	PassageRatioWeight            float64 `json:"passage_ratio_weight"`
	PassageSupportWeight          float64 `json:"passage_support_weight"`
	MetadataOverlapWeight         float64 `json:"metadata_overlap_weight"`
	DateAlignmentWeight           float64 `json:"date_alignment_weight"`
	RecencyWeight                 float64 `json:"recency_weight"`
	RecencyHalfLifeDays           float64 `json:"recency_half_life_days"`
	RerankEndpoint                string  `json:"rerank_endpoint"`
	RerankProtocol                string  `json:"rerank_protocol"`
	RerankModel                   string  `json:"rerank_model"`
	RerankInstruction             string  `json:"rerank_instruction"`
	RerankTopK                    int     `json:"rerank_top_k"`
	RerankScoreSpace              string  `json:"rerank_score_space"`
	RerankRanking                 string  `json:"rerank_ranking"`
	RerankWeight                  float64 `json:"rerank_weight"`
	RerankMaxDocChars             int     `json:"rerank_max_doc_chars"`
	RerankTimeoutMS               int     `json:"rerank_timeout_ms"`
	RerankParallelRequests        int     `json:"rerank_parallel_requests"`
	RerankBandStart               int     `json:"rerank_band_start"`
	RerankBandEnd                 int     `json:"rerank_band_end"`
	RerankBandMaxChars            int     `json:"rerank_band_max_chars"`
	RerankBandWeight              float64 `json:"rerank_band_weight"`
	RerankConfidenceGateLo        float64 `json:"rerank_confidence_gate_lo"`
	RerankConfidenceGateHi        float64 `json:"rerank_confidence_gate_hi"`
	RerankDepthPolicy             string  `json:"rerank_depth_policy"`
	FallbackOnError               *bool   `json:"fallback_on_error"`
	AdaptiveCascade               bool    `json:"adaptive_cascade"`
	CascadeJaccardThreshold       float64 `json:"cascade_jaccard_threshold"`
	CascadeMarginThreshold        float64 `json:"cascade_margin_threshold"`
	CascadeDGapThreshold          float64 `json:"cascade_dgap_threshold"`
	CascadeMediumTopK             int     `json:"cascade_medium_top_k"`
	CascadeMediumMaxDocChars      int     `json:"cascade_medium_max_doc_chars"`
	CascadeMediumJaccardThreshold float64 `json:"cascade_medium_jaccard_threshold"`
	CascadeMediumMarginThreshold  float64 `json:"cascade_medium_margin_threshold"`
	CascadeMediumDGapThreshold    float64 `json:"cascade_medium_dgap_threshold"`

	VisualQueryPrefix string `json:"visual_query_prefix"`

	AsinhScale            float64 `json:"asinh_scale"`
	AsinhScoreWeight      float64 `json:"asinh_score_weight"`
	PhotoAsinhScoreWeight float64 `json:"photo_asinh_score_weight"`
	PhotoRRFK             float64 `json:"photo_rrf_k"`

	EntityGateStrength float64 `json:"entity_gate_strength"`

	// Calibrated relevance floor & tail drop gap (opt-in: nil / 0 disables).
	RelevanceFloor         *float64 `json:"relevance_floor"`
	RelevanceCutoffConf    float64  `json:"relevance_cutoff_conf"`
	RelevanceCutoffMinKeep int      `json:"relevance_cutoff_min_keep"`
	RelevanceCutoffFill    bool     `json:"relevance_cutoff_fill"`
	RelevanceFillMinPrefix int      `json:"relevance_fill_min_prefix"`
	TailDropGap            float64  `json:"tail_drop_gap"`

	VisualRegions []string `json:"visual_regions"`

	// Structural genre prior for text documents (opt-in: 0 disables it).
	GenrePriorWeight float64  `json:"genre_prior_weight"`
	GenrePhrases     []string `json:"genre_phrases"`

	// Zero-relevance abstention (opt-in: nil disables it).
	AbstentionLogitFloor *float64 `json:"abstention_logit_floor"`

	SoftAbstention bool `json:"soft_abstention"`

	// Query-focused text surrogates (opt-in).
	RerankQuerySnippets  bool `json:"rerank_query_snippets"`
	RerankMetadataHeader bool `json:"rerank_metadata_header"`

	// Soft-AND BM25 keyword match (opt-in: 0 keeps the plain or).
	BM25SoftAndRatio      float64 `json:"bm25_soft_and_ratio"`
	BM25SoftAndMinAspects int     `json:"bm25_soft_and_min_aspects"`

	// Lexical coverage scaling of the BM25 legs (opt-in: 0 disables).
	LexicalCoveragePower float64 `json:"lexical_coverage_power"`

	// Entity gate variant and phrase proximity (opt-in beyond "single").
	EntityGateMode      string  `json:"entity_gate_mode"`
	EntityGateProximity float64 `json:"entity_gate_proximity"`

	// Pre-rerank near-duplicate folding (opt-in: 0 disables it).
	NearDupJaccard float64 `json:"near_dup_jaccard"`

	// Track explicit caller overrides so default-profile K scaling never
	// shrinks an operator-specified dense_k or lexical_k.
	denseKExplicit   bool
	lexicalKExplicit bool
}

// fusionSpec returns the Stage-1 normalization parameters for a leg whose
// Record has the given modality. Photo legs use the photo asinh_rrf knobs.
func (c configuration) fusionSpec(modality string) fusionSpec {
	spec := fusionSpec{
		Mode:        c.Fusion,
		RRFK:        c.RRFK,
		AsinhScale:  c.AsinhScale,
		AsinhWeight: c.AsinhScoreWeight,
		AsinhK:      c.RRFK,
	}
	if modality == "image" {
		spec.AsinhWeight = c.PhotoAsinhScoreWeight
		spec.AsinhK = c.PhotoRRFK
	}
	return spec
}

// scoresOf selects the configured score space from a reranker response.
func (c configuration) scoresOf(rs rerankScores) []float64 {
	if c.RerankScoreSpace == "logit" {
		return rs.logitSpace()
	}
	return rs.Prob
}

func (c configuration) includeLead() bool {
	if c.IncludeLead == nil {
		return true
	}
	return *c.IncludeLead
}

func (c configuration) forFastTextQuery(req *quivrplugin.SearchRequest) configuration {
	lookahead := 2 * min(req.Limit, 40)
	denseCap, lexicalFloor := max(40, lookahead), 30
	if isImageOnlyScope(req.Scope.Modalities) {
		// Keep caption coverage and title scoring for text-to-image queries,
		// and never starve the grouped visual leg below the requested limit.
		denseCap, lexicalFloor = max(photoVisualCap, req.Limit), photoLexicalFloor
	} else if !scopeAllowsImage(req.Scope.Modalities) {
		c.TitleLeadWeight = 0
	}
	c.DenseK = min(clampK(c.DenseK, req.Limit), denseCap)
	c.LexicalK = min(clampK(c.LexicalK, req.Limit), max(lexicalFloor, lookahead))
	c.DenseViewMode, c.LexicalViewMode = "none", "none"
	includeLead := false
	c.IncludeLead = &includeLead
	return c
}

func (c configuration) fallbackOnError() bool {
	if c.FallbackOnError == nil {
		return true
	}
	return *c.FallbackOnError
}

func (c configuration) cascadeThresholds() cascadeThresholds {
	return cascadeThresholds{
		HighJaccard:   c.CascadeJaccardThreshold,
		HighMargin:    c.CascadeMarginThreshold,
		HighDGap:      c.CascadeDGapThreshold,
		MediumEnabled: c.CascadeMediumTopK > 0,
		MediumJaccard: c.CascadeMediumJaccardThreshold,
		MediumMargin:  c.CascadeMediumMarginThreshold,
		MediumDGap:    c.CascadeMediumDGapThreshold,
	}
}

func (c configuration) rerankParams(tier cascadeTier) (topK, maxDocChars int) {
	if tier == cascadeTierFast {
		topK = c.CascadeMediumTopK
		if c.RerankTopK > 0 && topK > c.RerankTopK {
			topK = c.RerankTopK
		}
		maxDocChars = c.CascadeMediumMaxDocChars
		if maxDocChars <= 0 || (c.RerankMaxDocChars > 0 && maxDocChars > c.RerankMaxDocChars) {
			maxDocChars = c.RerankMaxDocChars
		}
		return topK, maxDocChars
	}
	return c.RerankTopK, c.RerankMaxDocChars
}

// readConfig returns the high-performance Grand Champion defaults out of the
// box; callers override individual fields to opt out for lighter cost/latency.
func readConfig(raw json.RawMessage) (configuration, error) {
	cfg := configuration{
		CacheMaxEntries:               defaultCacheMaxEntries,
		CacheTTLSeconds:               defaultCacheTTLSeconds,
		DenseK:                        100,
		LexicalK:                      60,
		CleanLexicalQuery:             true,
		Fusion:                        "convex",
		RRFK:                          60,
		DenseWeight:                   0.65,
		LexicalWeight:                 0.35,
		DenseViewMode:                 "question",
		DenseViewWeight:               0.16,
		DenseViewGrouped:              true,
		LexicalViewMode:               "question",
		LexicalViewWeight:             0.10,
		TitleLeadWeight:               0.12,
		LeadChars:                     250,
		PassageRatioWeight:            0.10,
		PassageSupportWeight:          0.12,
		MetadataOverlapWeight:         0.08,
		DateAlignmentWeight:           0.06,
		RecencyWeight:                 0,
		RecencyHalfLifeDays:           30,
		RerankProtocol:                "tei",
		RerankTopK:                    50,
		RerankScoreSpace:              "logit",
		RerankRanking:                 "zscore",
		RerankWeight:                  0.90,
		RerankMaxDocChars:             2000,
		RerankTimeoutMS:               defaultRerankTimeoutMS,
		RerankParallelRequests:        2,
		RerankBandStart:               30,
		RerankBandEnd:                 80,
		RerankBandMaxChars:            900,
		RerankBandWeight:              0.85,
		RerankInstruction:             defaultRerankInstruction,
		RerankConfidenceGateLo:        -2.2,
		RerankConfidenceGateHi:        2.2,
		RerankDepthPolicy:             depthPolicyFixed,
		AdaptiveCascade:               false,
		CascadeJaccardThreshold:       0.50,
		CascadeMarginThreshold:        0.15,
		CascadeDGapThreshold:          2.25,
		CascadeMediumTopK:             20,
		CascadeMediumMaxDocChars:      1000,
		CascadeMediumJaccardThreshold: 0.30,
		CascadeMediumMarginThreshold:  0.08,
		CascadeMediumDGapThreshold:    1.50,

		VisualQueryPrefix: "",

		AsinhScale:            3.0,
		AsinhScoreWeight:      0.70,
		PhotoAsinhScoreWeight: 0.55,
		PhotoRRFK:             20,

		RelevanceCutoffConf:    2.0,
		RelevanceCutoffMinKeep: 3,

		BM25SoftAndMinAspects: 3,

		EntityGateMode: entityGateSingle,
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return cfg, quivrplugin.TerminalSearchError("invalid_configuration", err.Error())
		}
		if bytes.Contains(raw, []byte("dense_k")) || bytes.Contains(raw, []byte("lexical_k")) || bytes.Contains(raw, []byte(`\u`)) {
			var explicit struct {
				DenseK   *int `json:"dense_k"`
				LexicalK *int `json:"lexical_k"`
			}
			if err := json.Unmarshal(raw, &explicit); err == nil {
				cfg.denseKExplicit = explicit.DenseK != nil
				cfg.lexicalKExplicit = explicit.LexicalK != nil
			}
		}
	}
	if cfg.CacheMaxEntries < 1 || cfg.CacheMaxEntries > maxCacheMaxEntries ||
		cfg.CacheTTLSeconds < 1 || cfg.CacheTTLSeconds > maxCacheTTLSeconds {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "cache_max_entries must be between 1 and 65536 and cache_ttl_seconds between 1 and 86400")
	}
	if cfg.RerankEndpoint != "" {
		u, err := url.Parse(cfg.RerankEndpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_endpoint must be an absolute HTTP(S) URL without embedded credentials or fragment")
		}
	}
	if utf8.RuneCountInString(cfg.VisualQueryPrefix) > maxVisualPrefixRunes {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "visual_query_prefix must be at most 64 characters")
	}
	if !(cfg.AsinhScale > 0) || !(cfg.PhotoRRFK >= 1) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "asinh_scale must be positive and photo_rrf_k at least 1")
	}
	if !(cfg.EntityGateStrength >= 0 && cfg.EntityGateStrength <= 5) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "entity_gate_strength must be between 0 and 5")
	}
	if (cfg.RelevanceFloor != nil && !(*cfg.RelevanceFloor >= -30 && *cfg.RelevanceFloor <= 30)) ||
		!(cfg.RelevanceCutoffConf >= -30 && cfg.RelevanceCutoffConf <= 30) ||
		cfg.RelevanceCutoffMinKeep < 0 || cfg.RelevanceCutoffMinKeep > maxCandidates {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "relevance_floor and relevance_cutoff_conf must be between -30 and 30 and relevance_cutoff_min_keep between 0 and 400")
	}
	if !(cfg.TailDropGap >= 0 && cfg.TailDropGap <= 50) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "tail_drop_gap must be between 0 and 50")
	}
	if cfg.RelevanceFillMinPrefix < 0 || cfg.RelevanceFillMinPrefix > maxCandidates {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "relevance_fill_min_prefix must be between 0 and 400")
	}
	if err := validateVisualRegions(&cfg); err != nil {
		return cfg, err
	}
	if !(cfg.GenrePriorWeight >= 0 && cfg.GenrePriorWeight <= 5) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "genre_prior_weight must be between 0 and 5")
	}
	if len(cfg.GenrePhrases) > maxGenrePhrases {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", fmt.Sprintf("genre_phrases must have at most %d entries", maxGenrePhrases))
	}
	for _, phrase := range cfg.GenrePhrases {
		if len(phrase) > maxGenrePhraseBytes || !utf8.ValidString(phrase) {
			return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "each genre_phrases entry must be valid UTF-8 of at most 128 bytes")
		}
	}
	if err := validatePrecision(&cfg); err != nil {
		return cfg, err
	}
	if cfg.RerankDepthPolicy == "" {
		cfg.RerankDepthPolicy = depthPolicyFixed
	}
	switch cfg.RerankDepthPolicy {
	case depthPolicyFixed, depthPolicyMapSafe, depthPolicyMapFast, depthPolicyJoint1520:
	default:
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_depth_policy must be \"fixed\", \"map_safe\", \"map_fast\", or \"joint_15_20\"")
	}
	return cfg, nil
}

type retriever struct {
	client *http.Client
	apiKey string
	cache  *pairCache
}

// New creates a newsroom retriever for the Quivr plugin SDK.
func New() quivrplugin.Retriever {
	return retriever{
		client: newRerankHTTPClient(),
		apiKey: os.Getenv("RERANKER_API_KEY"),
		cache:  &pairCache{},
	}
}

func (r retriever) Search(ctx context.Context, req *quivrplugin.SearchRequest) (*quivrplugin.SearchAnswer, error) {
	started := time.Now()
	cfg, err := readConfig(req.Configuration)
	if err != nil {
		return nil, err
	}
	if req.Profile == "fast" && !isImageQuery(req) {
		cfg = cfg.forFastTextQuery(req)
	}

	if req.Round == 1 {
		reqs, err := buildRound1Requests(req, cfg)
		if err != nil {
			return nil, err
		}
		if len(reqs) == 0 {
			return quivrplugin.Rank(), nil
		}
		return quivrplugin.Ask(reqs...), nil
	}

	specs, _ := round1Specs(req, cfg)
	var denseUngrouped, lexicalFull []quivrplugin.Candidate
	var fullFrame, jointFrame []quivrplugin.Candidate
	extraByName := map[string]*extraLeg{}
	addExtra := func(name string, weight float64, cands []quivrplugin.Candidate) {
		if weight <= 0 || len(cands) == 0 {
			return
		}
		cp := make([]quivrplugin.Candidate, len(cands))
		copy(cp, cands)
		if el, ok := extraByName[name]; ok {
			el.Cands = append(el.Cands, cp...)
			return
		}
		extraByName[name] = &extraLeg{Name: name, Weight: weight, Cands: cp}
	}
	textOnly := isTextOnlyScope(req.Scope.Modalities)
	audioOnly := isAudioOnlyScope(req.Scope.Modalities)
	for _, s := range req.Served {
		if s.Round != 1 {
			continue
		}
		cands := s.Candidates
		switch {
		case audioOnly:
			cands = slices.DeleteFunc(slices.Clone(cands), func(c quivrplugin.Candidate) bool {
				return candidateModality(c, false) != "audio"
			})
		case textOnly:
			cands = filterTextScopeCandidates(cands)
		case isImageOnlyScope(req.Scope.Modalities) || isImageQuery(req):
			cands = slices.DeleteFunc(slices.Clone(cands), func(c quivrplugin.Candidate) bool {
				return candidateModality(c, false) == "audio"
			})
		}
		name := ""
		if s.RequestIndex >= 0 && s.RequestIndex < len(specs) && requestMatchesSpec(s.Request, specs[s.RequestIndex].Req) {
			name = specs[s.RequestIndex].Name
		}
		switch name {
		case legDense, legVisualDense:
			denseUngrouped = append(denseUngrouped, cands...)
		case legFastPhotoFull:
			fullFrame = append(fullFrame, cands...)
		case legFastPhotoJoint:
			jointFrame = append(jointFrame, cands...)
		case legLexical:
			lexicalFull = cands
		case legDenseView:
			addExtra(legDenseView, cfg.DenseViewWeight, cands)
		case legLexView:
			addExtra(legLexView, cfg.LexicalViewWeight, cands)
		default:
			switch s.Request.Primitive {
			case quivrplugin.PrimitiveNearVector:
				denseUngrouped = append(denseUngrouped, cands...)
			case quivrplugin.PrimitiveBM25:
				if len(lexicalFull) == 0 {
					lexicalFull = cands
				}
			}
		}
	}

	// Path A — Image->Image: deduplicate by record keeping best visual score,
	// skipping text scoring and text cross-encoder reranking.
	if isImageQuery(req) {
		bundles := fuseImageToImage(denseUngrouped)
		if len(bundles) == 0 {
			return quivrplugin.Rank(), nil
		}
		return rankTopBundles(bundles, req.Limit), nil
	}

	extras := make([]extraLeg, 0, len(extraByName))
	for _, name := range []string{legDenseView, legLexView} {
		if el, ok := extraByName[name]; ok {
			extras = append(extras, *el)
		}
	}

	bundles, denseForQPP := fuseAndScore(req, cfg, denseUngrouped, lexicalFull, extras)
	if cfg.fastPhotoFusionActive(req) && len(fullFrame) > 0 {
		return rankTopBundles(fuseFastPhoto(bundles, fullFrame, jointFrame, lexicalFull), req.Limit), nil
	}
	if len(bundles) == 0 || !textRerankActive(req, cfg, bundles) {
		return rankTopBundles(bundles, req.Limit), nil
	}

	var initialPage []*recordBundle
	var softPage *quivrplugin.SearchAnswer
	if cfg.RelevanceCutoffFill && req.Limit > 0 {
		// Snapshot the initial fused page before the text reranker reorders it.
		initialPage = slices.Clone(resultPage(bundles, req.Limit))
	}
	if cfg.SoftAbstention {
		// Save Stage-1 IDs, scores and explanations before reranking mutates the bundles.
		softPage = rankTopBundles(bundles, req.Limit)
	}

	decision := cascadeDecision{Tier: cascadeTierFull}
	if cfg.AdaptiveCascade {
		decision.Confidence = computeStage1Confidence(denseForQPP, lexicalFull, bundles)
		decision.Tier = decideCascadeTier(decision.Confidence, cfg.cascadeThresholds())
	}
	var meta rerankExecMeta
	if decision.Tier == cascadeTierSkip {
		annotateBundleExplanations(bundles, decision.Tier, "")
	} else {
		reranked, rmeta, rerr := r.applyTextRerank(ctx, req, cfg, started, bundles, decision.Tier)
		if rerr != nil {
			logTextRerankDecision(ctx, req, cfg, started, decision, rmeta, rerr)
			return nil, rerr
		}
		bundles = reranked
		meta = rmeta
	}
	logTextRerankDecision(ctx, req, cfg, started, decision, meta, nil)

	return finalizeTextResults(ctx, req, cfg, bundles, initialPage, softPage), nil
}

// isImageRecordCandidate reports whether a candidate belongs to an image or
// photo Record (either an image segment/region or a caption text segment whose
// common metadata identifies the Record as an image or photo).
func isImageRecordCandidate(c quivrplugin.Candidate) bool {
	if candidateModality(c, false) == "audio" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(c.Modality), "image") || c.Region != nil {
		return true
	}
	if c.CommonMetadata != nil {
		switch strings.ToLower(strings.TrimSpace(c.CommonMetadata.SourceType)) {
		case "image", "photo":
			return true
		}
	}
	return false
}

func filterTextScopeCandidates(cands []quivrplugin.Candidate) []quivrplugin.Candidate {
	out := make([]quivrplugin.Candidate, 0, len(cands))
	for _, c := range cands {
		if candidateModality(c, false) != "audio" && !isImageRecordCandidate(c) {
			out = append(out, c)
		}
	}
	return out
}

// textRerankActive allows the text cross-encoder to score text and audio transcripts.
func textRerankActive(req *quivrplugin.SearchRequest, cfg configuration, bundles []*recordBundle) bool {
	if cfg.RerankEndpoint == "" || req.Query.Mode == "lexical" {
		return false
	}
	switch req.Profile {
	case "deep":
		if slices.Contains(req.Scope.Modalities, "image") || slices.Contains(req.Scope.Modalities, "video") {
			return false
		}
	default:
		return false
	}
	for _, b := range bundles {
		switch b.effectiveModality() {
		case "text":
		case "audio":
			if strings.TrimSpace(b.BestSeg.Text) == "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func resultPage(bundles []*recordBundle, limit int) []*recordBundle {
	if limit > 0 && limit < len(bundles) {
		return bundles[:limit]
	}
	return bundles
}

func rankTopBundles(bundles []*recordBundle, reqLimit int) *quivrplugin.SearchAnswer {
	page := resultPage(bundles, reqLimit)
	ranked := make([]quivrplugin.RankedHit, len(page))
	for i, b := range page {
		ranked[i] = quivrplugin.RankedHit{
			SegmentID:   b.BestSeg.SegmentID,
			Score:       b.FinalScore,
			Explanation: b.Explanation,
		}
	}
	return quivrplugin.Rank(ranked...)
}

func appendExplanationTag(b *recordBundle, tag string) {
	if tag == "" {
		return
	}
	if strings.HasSuffix(b.Explanation, ")") {
		b.Explanation = b.Explanation[:len(b.Explanation)-1] + "," + tag + ")"
	} else if b.Explanation != "" {
		b.Explanation = b.Explanation + " (" + tag + ")"
	} else {
		b.Explanation = "newsroom(" + tag + ")"
	}
}

func round1Specs(req *quivrplugin.SearchRequest, cfg configuration) ([]namedRequest, error) {
	// Path A — Image->Image: query by verified BlobID on image-query spaces,
	// skipping BM25 and text query expansion.
	if isImageQuery(req) {
		if isAudioOnlyScope(req.Scope.Modalities) {
			return nil, nil
		}
		imgSpaces := imageQuerySpaces(req)
		if len(imgSpaces) == 0 {
			return nil, quivrplugin.TerminalSearchError("missing_image_space", "image search requires a vector space supporting image queries")
		}
		k := clampK(cfg.DenseK, req.Limit)
		var filter *quivrplugin.CandidateFilter
		if scopeAllowsImage(req.Scope.Modalities) {
			filter = &quivrplugin.CandidateFilter{Modalities: []string{"image"}}
		}
		specs := make([]namedRequest, 0, min(len(imgSpaces), maxRequests))
		for _, sp := range imgSpaces {
			if len(specs) >= maxRequests {
				break
			}
			specs = append(specs, namedRequest{
				Name: legVisualDense,
				Req: quivrplugin.CandidateRequest{
					Primitive:   quivrplugin.PrimitiveNearVector,
					QueryBlobID: req.Query.BlobID,
					Space:       sp.ID,
					K:           k,
					Filter:      filter,
				},
			})
		}
		return specs, nil
	}

	mode := req.Query.Mode
	if mode == "" {
		mode = "hybrid"
	}
	// Fast text-query depths already account for the page limit; non-reranked
	// default queries scale un-overridden depths proportionally with req.Limit.
	lexK, denseK := cfg.LexicalK, cfg.DenseK
	if req.Profile != "fast" {
		denseK, lexK = scaleDefaultRound1K(req, cfg)
	}
	includeLead := cfg.includeLead()

	// Path B — Text->Image: scope.modalities is ["image"]. Issue near_vector
	// against image-indexing spaces (with optional visual_query_prefix) and,
	// when query text is present in lexical/hybrid mode, also issue bm25 for
	// captions/EXIF/XMP text.
	if isImageOnlyScope(req.Scope.Modalities) {
		imgSpaces := textToImageSpaces(req)
		if mode == "semantic" && len(imgSpaces) == 0 {
			return nil, quivrplugin.TerminalSearchError("missing_served_space", "semantic search requires a served vector space")
		}
		wantBM25 := (mode == "lexical" || mode == "hybrid") && strings.TrimSpace(req.Query.Text) != ""
		var specs []namedRequest
		if (mode == "semantic" || mode == "hybrid") && len(imgSpaces) > 0 {
			visQuery := applyVisualQueryPrefix(req.Query.Text, cfg.VisualQueryPrefix)
			maxVisual := maxRequests
			if wantBM25 {
				maxVisual = maxRequests - 1
			}
			var photoLegs []namedRequest
			if cfg.fastPhotoFusionActive(req) && len(imgSpaces) == 1 {
				photoLegs = cfg.fastPhotoLegs(visQuery, imgSpaces[0].ID, denseK)
				if len(imgSpaces)+len(photoLegs) > maxVisual {
					photoLegs = nil
				}
			}
			for _, sp := range imgSpaces {
				if len(specs) >= maxVisual {
					break
				}
				specs = append(specs, namedRequest{
					Name: legVisualDense,
					Req: quivrplugin.CandidateRequest{
						Primitive: quivrplugin.PrimitiveNearVector,
						QueryText: visQuery,
						Space:     sp.ID,
						K:         denseK,
						GroupBy:   "record",
						Filter:    cfg.textToImageVisualFilter(),
					},
				})
			}
			specs = append(specs, photoLegs...)
		}
		if wantBM25 {
			lexQuery := req.Query.Text
			if cfg.CleanLexicalQuery {
				lexQuery = cleanLexicalQuery(req.Query.Text)
			}
			specs = append(specs, namedRequest{
				Name: legLexical,
				Req: quivrplugin.CandidateRequest{
					Primitive:    quivrplugin.PrimitiveBM25,
					QueryText:    lexQuery,
					Field:        quivrplugin.FieldSource,
					K:            lexK,
					GroupBy:      "record",
					Filter:       textToImageFilter(),
					KeywordMatch: cfg.softAndMatch(lexQuery),
				},
			})
		}
		return specs, nil
	}

	// Standard retrieval uses a single text-query space and the caller's scope.
	textSpace := servedQuerySpace(req)
	if mode == "semantic" && textSpace == nil {
		return nil, quivrplugin.TerminalSearchError("missing_served_space", "semantic search requires a served vector space")
	}

	var specs []namedRequest
	if (mode == "semantic" || mode == "hybrid") && textSpace != nil {
		specs = append(specs, namedRequest{
			Name: legDense,
			Req: quivrplugin.CandidateRequest{
				Primitive:   quivrplugin.PrimitiveNearVector,
				QueryText:   req.Query.Text,
				Space:       textSpace.ID,
				K:           denseK,
				IncludeLead: includeLead,
			},
		})
		if viewQ, ok := denseViewQuery(req.Query.Text, cfg); ok {
			gb := ""
			if cfg.DenseViewGrouped {
				gb = "record"
			}
			specs = append(specs, namedRequest{
				Name: legDenseView,
				Req: quivrplugin.CandidateRequest{
					Primitive:   quivrplugin.PrimitiveNearVector,
					QueryText:   viewQ,
					Space:       textSpace.ID,
					K:           denseK,
					GroupBy:     gb,
					IncludeLead: includeLead,
				},
			})
		}
	}
	if mode == "lexical" || mode == "hybrid" {
		lexQuery := req.Query.Text
		if cfg.CleanLexicalQuery {
			lexQuery = cleanLexicalQuery(req.Query.Text)
		}
		specs = append(specs, namedRequest{
			Name: legLexical,
			Req: quivrplugin.CandidateRequest{
				Primitive:    quivrplugin.PrimitiveBM25,
				QueryText:    lexQuery,
				Field:        quivrplugin.FieldSource,
				K:            lexK,
				GroupBy:      "record",
				IncludeLead:  includeLead,
				KeywordMatch: cfg.softAndMatch(lexQuery),
			},
		})
		if viewLex, ok := lexicalViewQuery(req.Query.Text, cfg); ok {
			specs = append(specs, namedRequest{
				Name: legLexView,
				Req: quivrplugin.CandidateRequest{
					Primitive:    quivrplugin.PrimitiveBM25,
					QueryText:    viewLex,
					Field:        quivrplugin.FieldSource,
					K:            lexK,
					GroupBy:      "record",
					IncludeLead:  includeLead,
					KeywordMatch: cfg.softAndMatch(viewLex),
				},
			})
		}
	}
	if isAudioOnlyScope(req.Scope.Modalities) {
		for i := range specs {
			specs[i].Req.Filter = &quivrplugin.CandidateFilter{Modalities: []string{"audio"}}
		}
	}
	return specs, nil
}

func buildRound1Requests(req *quivrplugin.SearchRequest, cfg configuration) ([]quivrplugin.CandidateRequest, error) {
	specs, err := round1Specs(req, cfg)
	if err != nil {
		return nil, err
	}
	reqs := make([]quivrplugin.CandidateRequest, len(specs))
	for i, s := range specs {
		reqs[i] = s.Req
	}
	return reqs, nil
}

const (
	defaultProfileDenseMultiplier   = 3
	defaultProfileDenseFloor        = 40
	defaultProfileLexicalMultiplier = 2
	defaultProfileLexicalFloor      = 30
	photoVisualCap                  = 30
	photoLexicalFloor               = 35
)

// scaleDefaultRound1K returns Round-1 dense and lexical candidate counts for
// non-fast profiles. For the non-reranked default profile with a positive page
// limit, un-overridden dense_k/lexical_k scale proportionally with req.Limit
// (floored at 40/30 and bounded by clampK) to avoid over-fetching 160-320
// hydrated candidates for small pages. Deep image-only queries never run the
// text cross-encoder reranker (textRerankActive is always false), so their
// un-overridden depths cap to the non-reranked photo budget while preserving
// req.Limit. Deep text/audio/unconstrained queries, unbounded limits, large
// pages, and explicit dense_k/lexical_k overrides preserve full depth.
func scaleDefaultRound1K(req *quivrplugin.SearchRequest, cfg configuration) (denseK, lexK int) {
	limit := 0
	if req != nil {
		limit = req.Limit
	}
	denseK = clampK(cfg.DenseK, limit)
	lexK = clampK(cfg.LexicalK, limit)
	if req == nil || limit <= 0 {
		return denseK, lexK
	}
	if req.Profile == "deep" && isImageOnlyScope(req.Scope.Modalities) {
		if !cfg.denseKExplicit {
			if capped := max(photoVisualCap, limit); capped < denseK {
				denseK = capped
			}
		}
		if !cfg.lexicalKExplicit {
			lookahead := 2 * min(limit, 40)
			if capped := max(max(photoLexicalFloor, lookahead), limit); capped < lexK {
				lexK = capped
			}
		}
		return denseK, lexK
	}
	if req.Profile != "" && req.Profile != "default" {
		return denseK, lexK
	}
	if !cfg.denseKExplicit {
		if scaled := max(defaultProfileDenseFloor, defaultProfileDenseMultiplier*limit); scaled < denseK {
			denseK = scaled
		}
	}
	if !cfg.lexicalKExplicit {
		if scaled := max(defaultProfileLexicalFloor, defaultProfileLexicalMultiplier*limit); scaled < lexK {
			lexK = scaled
		}
	}
	return denseK, lexK
}

func clampK(configured, limit int) int {
	k := configured
	if k <= 0 {
		k = 50
	}
	if limit > k {
		k = limit
	}
	if k > maxCandidates {
		k = maxCandidates
	}
	return k
}

// lexicalScaleAt returns the per-Record lexical coverage scale, or the neutral
// scale when text scopes skipped building the photo-only slice.
func lexicalScaleAt(scales []float64, i int) float64 {
	if scales == nil {
		return 1.0
	}
	return scales[i]
}

func fuseAndScore(
	req *quivrplugin.SearchRequest,
	cfg configuration,
	denseUngrouped, lexicalFull []quivrplugin.Candidate,
	extras []extraLeg,
) ([]*recordBundle, []quivrplugin.Candidate) {
	photoScope := req != nil && isImageOnlyScope(req.Scope.Modalities)
	if photoScope {
		denseUngrouped = filterNonCropVisualCandidates(denseUngrouped)
	}
	byRecord := map[string]*recordBundle{}
	// Modality-safe bundle lookup: dense passages always take precedence over
	// lexical passages for LeadSeg/DeepBestSeg so raw BM25 scores (>1) never
	// overwrite dense cosine scores ([0,1]). An empty-text image segment never
	// shadows a text-bearing lead/caption segment on the same Record.
	getBundle := func(c quivrplugin.Candidate, fromDense bool) *recordBundle {
		key := recordKey(c)
		b, ok := byRecord[key]
		if !ok {
			b = &recordBundle{RecordID: key}
			byRecord[key] = b
		}
		if b.Title == "" {
			if t := strings.TrimSpace(c.Title); t != "" {
				b.Title = t
			}
		}
		if b.CommonMetadata == nil && c.CommonMetadata != nil {
			b.CommonMetadata = c.CommonMetadata
		}
		if c.TotalPassages > b.TotalPassages {
			b.TotalPassages = c.TotalPassages
		}
		if lp := strings.TrimSpace(c.LeadPassage); lp != "" {
			if b.LeadPassage == "" || (fromDense && !b.LeadPassageFromDense) {
				b.LeadPassage = lp
				b.LeadPassageFromDense = fromDense
			}
		}
		if isLeadSegment(c) {
			var replace bool
			if b.LeadSeg == nil {
				replace = true
			} else {
				leadHasText := strings.TrimSpace(candidateBodyText(*b.LeadSeg)) != ""
				candHasText := strings.TrimSpace(candidateBodyText(c)) != ""
				switch {
				case !leadHasText && candHasText:
					replace = true
				case leadHasText && !candHasText:
					replace = false
				default:
					replace = (fromDense && !b.LeadFromDense) ||
						(fromDense == b.LeadFromDense && (c.Score > b.LeadSeg.Score || (c.Score == b.LeadSeg.Score && c.SegmentID < b.LeadSeg.SegmentID)))
				}
			}
			if replace {
				cp := c
				b.LeadSeg = &cp
				b.LeadFromDense = fromDense
			}
		} else {
			replace := b.DeepBestSeg == nil ||
				(fromDense && !b.DeepFromDense) ||
				(fromDense == b.DeepFromDense && (c.Score > b.DeepBestSeg.Score || (c.Score == b.DeepBestSeg.Score && c.SegmentID < b.DeepBestSeg.SegmentID)))
			if replace {
				cp := c
				b.DeepBestSeg = &cp
				b.DeepFromDense = fromDense
			}
		}
		return b
	}

	// Track the best dense passage per record and the floor of the dense pool.
	var ungrpFloor float64
	var hasFloor bool
	seenSeg := make(map[string]bool, len(denseUngrouped))
	type passageKey struct {
		recordID string
		ordinal  int
	}
	seenOrdinal := make(map[passageKey]bool)

	ingestDense := func(c quivrplugin.Candidate) {
		mod := candidateModality(c, photoScope)
		if !hasFloor || c.Score < ungrpFloor {
			ungrpFloor, hasFloor = c.Score, true
		}
		b := getBundle(c, true)
		firstTimeSeg := !seenSeg[c.SegmentID]
		if firstTimeSeg {
			seenSeg[c.SegmentID] = true
			// PassageCount counts distinct text passages only: multi-view photo
			// vectors of one image are not corroborating passages, and several
			// segments reporting the same passage_ordinal are one passage.
			if mod == "text" {
				newPassage := true
				if c.PassageOrdinal != nil {
					key := passageKey{b.RecordID, *c.PassageOrdinal}
					newPassage = !seenOrdinal[key]
					seenOrdinal[key] = true
				}
				if newPassage {
					b.PassageCount++
				}
			}
		}
		if !b.HasUngrouped || c.Score > b.MaxP || (c.Score == b.MaxP && c.SegmentID < b.BestSeg.SegmentID) {
			if b.HasUngrouped && b.HasBestSeg && b.BestSeg.SegmentID != c.SegmentID {
				if b.SecondSeg == nil || b.BestSeg.Score > b.SecondSeg.Score || (b.BestSeg.Score == b.SecondSeg.Score && b.BestSeg.SegmentID < b.SecondSeg.SegmentID) {
					prev := b.BestSeg
					b.SecondSeg = &prev
				}
			}
			b.MaxP = c.Score
			b.HasUngrouped = true
			b.DenseScore = c.Score
			b.HasDense = true
			b.BestSeg = c
			b.HasBestSeg = true
			b.Modality = mod
		} else if firstTimeSeg && b.BestSeg.SegmentID != c.SegmentID && (b.SecondSeg == nil || c.Score > b.SecondSeg.Score || (c.Score == b.SecondSeg.Score && c.SegmentID < b.SecondSeg.SegmentID)) {
			cp := c
			b.SecondSeg = &cp
		}
		if isLeadSegment(c) && (!b.HasFirstP || c.Score > b.FirstP) {
			b.FirstP = c.Score
			b.HasFirstP = true
		}
	}
	for _, c := range denseUngrouped {
		ingestDense(c)
	}
	// Build deduplicated primary dense ranking for leg stats & QPP.
	var densePrimary []quivrplugin.Candidate
	if len(denseUngrouped) > 0 {
		dedup := make([]*recordBundle, 0, len(byRecord))
		for _, b := range byRecord {
			if b.HasDense {
				dedup = append(dedup, b)
			}
		}
		sort.Slice(dedup, func(i, j int) bool {
			if dedup[i].DenseScore != dedup[j].DenseScore {
				return dedup[i].DenseScore > dedup[j].DenseScore
			}
			return dedup[i].RecordID < dedup[j].RecordID
		})
		densePrimary = make([]quivrplugin.Candidate, len(dedup))
		for i, b := range dedup {
			b.DenseRank = i + 1
			c := b.BestSeg
			c.Score = b.DenseScore
			densePrimary[i] = c
		}
	}
	denseStats := computeLegStats(densePrimary)

	// Primary BM25 leg.
	lexStats := computeLegStats(lexicalFull)
	lexScale := 1.0
	if req != nil {
		lexScale = cfg.lexicalCoverageScale(req.Query.Text, lexicalFull)
	}
	for i, c := range lexicalFull {
		b := getBundle(c, false)
		if !b.HasLexical || c.Score > b.LexicalScore {
			b.LexicalScore = c.Score
			b.LexicalRank = i + 1
			b.HasLexical = true
			cp := c
			b.LexSeg = &cp
		}
		if !b.HasBestSeg {
			b.BestSeg = c
			b.HasBestSeg = true
			b.Modality = candidateModality(c, false)
		}
	}

	// Secondary query-view legs (question-stripped dense & BM25).
	extraStats := make([]legStats, len(extras))
	for li, el := range extras {
		fromDense := el.Name == legDenseView
		records := dedupByRecord(el.Cands)
		extraStats[li] = computeLegStats(records)
		for i, c := range records {
			b := getBundle(c, fromDense)
			if b.Extra == nil {
				b.Extra = map[string]legHit{}
			}
			if h, ok := b.Extra[el.Name]; !ok || c.Score > h.Score {
				b.Extra[el.Name] = legHit{Score: c.Score, Rank: i + 1}
			}
			if !b.HasBestSeg {
				b.BestSeg = c
				b.HasBestSeg = true
				b.Modality = candidateModality(c, false)
			}
		}
	}

	bundles := make([]*recordBundle, 0, len(byRecord))
	for _, b := range byRecord {
		if b.HasBestSeg {
			bundles = append(bundles, b)
		}
	}
	sort.Slice(bundles, func(i, j int) bool {
		return bundles[i].RecordID < bundles[j].RecordID
	})

	// Stage 1: Calibrated multi-leg fusion.
	activeWeightSum := 0.0
	if len(densePrimary) > 0 {
		activeWeightSum += cfg.DenseWeight
	}
	if len(lexicalFull) > 0 {
		activeWeightSum += cfg.LexicalWeight
	}
	for _, el := range extras {
		if len(el.Cands) > 0 && el.Weight > 0 {
			activeWeightSum += el.Weight
		}
	}
	if activeWeightSum <= 0 {
		activeWeightSum = 1.0
	}

	var aspects []string
	if req != nil && (photoScope || cfg.TitleLeadWeight > 0 || cfg.MetadataOverlapWeight > 0) {
		aspects = queryAspects(req.Query.Text)
	}
	// Photo scopes scale each Record's lexical leg by its query-aspect
	// coverage. Text scopes use a uniform scale, so skip both the slice and the
	// fill loop.
	var candLexScales []float64
	if photoScope && len(aspects) >= 2 {
		candLexScales = make([]float64, len(bundles))
		for i, b := range bundles {
			if b.HasLexical {
				candLexScales[i] = candidateLexicalCoverageScale(aspects, b)
			} else {
				candLexScales[i] = 1.0
			}
		}
	}

	spec := cfg.fusionSpec("text")
	if photoScope {
		spec = cfg.fusionSpec("image")
	}
	for i, b := range bundles {
		fused := 0.0
		legs := 0
		if b.HasDense {
			fused += cfg.DenseWeight * normalizeLegScore(b.DenseScore, b.DenseRank, denseStats, spec)
			legs++
		}
		if b.HasLexical {
			fused += lexScale * lexicalScaleAt(candLexScales, i) * cfg.LexicalWeight * normalizeLegScore(b.LexicalScore, b.LexicalRank, lexStats, spec)
			legs++
		}
		for li, el := range extras {
			if h, ok := b.Extra[el.Name]; ok && el.Weight > 0 {
				w := el.Weight
				if el.Name == legLexView {
					w *= lexScale * lexicalScaleAt(candLexScales, i)
				}
				fused += w * normalizeLegScore(h.Score, h.Rank, extraStats[li], spec)
				legs++
			}
		}
		if cfg.Fusion != fusionRRF {
			fused /= activeWeightSum
		}
		b.LegsMatched = legs
		b.Stage1Score = fused
		b.FinalScore = fused
	}

	// Stage 2: Title + Lead pool-IDF aspect coverage (single-pass tokenization).
	if cfg.TitleLeadWeight > 0 && len(aspects) > 0 {
		coverage := titleLeadCoverage(bundles, aspects, cfg.LeadChars)
		for i, b := range bundles {
			bonusScale := 1.0
			if candLexScales != nil && !b.HasDense && candLexScales[i] < 1.0 {
				bonusScale = candLexScales[i]
			}
			b.FinalScore += bonusScale * cfg.TitleLeadWeight * coverage[i]
		}
	}

	// Stage 3: Inverted-pyramid FirstP/MaxP ratio & multi-passage corroboration.
	// Skipped on image-only scopes where image segments live after caption text
	// segments (Ordinal >= 1) and have no inverted-pyramid lead-vs-body structure.
	if !photoScope && (cfg.PassageRatioWeight > 0 || cfg.PassageSupportWeight > 0) {
		// stage3Bonus returns the FirstP/MaxP ratio and multi-passage support bonuses.
		stage3Bonus := func(b *recordBundle) (ratioBonus, supportBonus float64) {
			if cfg.PassageRatioWeight > 0 {
				var ratio float64
				switch {
				case b.HasUngrouped && b.HasFirstP && b.MaxP > 0:
					ratio = clamp01(b.FirstP / b.MaxP)
				case b.HasUngrouped && b.isSinglePassage() && b.MaxP > 0:
					ratio = 1.0
				case b.HasUngrouped && !b.HasFirstP && b.MaxP > 0:
					ratio = clamp01((ungrpFloor * 0.95) / b.MaxP)
					if depth, ok := passageDepthFactor(b.BestSeg, b.TotalPassages); ok {
						ratio *= 1.0 - 0.25*depth
					}
				default:
					if b.isSinglePassage() || isLeadSegment(b.BestSeg) || b.LeadSeg != nil {
						ratio = 0.85
					} else if depth, ok := passageDepthFactor(b.BestSeg, b.TotalPassages); ok {
						ratio = 0.55 - 0.30*depth
					} else {
						ratio = 0.35
					}
				}
				ratioBonus = cfg.PassageRatioWeight * ratio
			}
			if cfg.PassageSupportWeight > 0 && b.PassageCount >= 2 {
				supportBonus = cfg.PassageSupportWeight * clamp01(math.Log2(float64(b.PassageCount))/2.0)
			}
			return ratioBonus, supportBonus
		}
		for _, b := range bundles {
			rb, sb := stage3Bonus(b)
			b.FinalScore += rb
			b.FinalScore += sb
		}
	}

	// Stage 4: CommonMetadata boosting (query facet overlap, date-mention
	// alignment, and optional deterministic pool-relative recency).
	if cfg.MetadataOverlapWeight > 0 && len(aspects) > 0 {
		metaSets := make([]map[string]bool, len(bundles))
		anyMeta := false
		for i, b := range bundles {
			if ms := metadataTokenSet(b.CommonMetadata); len(ms) > 0 {
				metaSets[i] = ms
				anyMeta = true
			}
		}
		if anyMeta {
			idfs := computePoolIDF(aspects, metaSets)
			for i, b := range bundles {
				if len(metaSets[i]) > 0 {
					bonusScale := 1.0
					if candLexScales != nil && !b.HasDense && candLexScales[i] < 1.0 {
						bonusScale = candLexScales[i]
					}
					b.FinalScore += bonusScale * cfg.MetadataOverlapWeight * scoreAspectCoverage(aspects, idfs, metaSets[i])
				}
			}
		}
	}
	if cfg.DateAlignmentWeight > 0 || cfg.RecencyWeight > 0 {
		var qDates []queryDate
		if cfg.DateAlignmentWeight > 0 && req != nil {
			qDates = extractQueryDates(req.Query.Text)
		}
		if len(qDates) > 0 || cfg.RecencyWeight > 0 {
			pubTimes := make([]time.Time, len(bundles))
			hasPub := make([]bool, len(bundles))
			anyPub := false
			for i, b := range bundles {
				if t, ok := parsePublishedAt(b.CommonMetadata); ok {
					pubTimes[i] = t
					hasPub[i] = true
					anyPub = true
				}
			}
			if anyPub {
				if len(qDates) > 0 {
					for i, b := range bundles {
						if hasPub[i] {
							b.FinalScore += cfg.DateAlignmentWeight * scoreDateAlignment(pubTimes[i], qDates)
						}
					}
				}
				if cfg.RecencyWeight > 0 {
					recency := scorePoolRecency(pubTimes, hasPub, cfg.RecencyHalfLifeDays)
					for i, b := range bundles {
						if recency[i] > 0 {
							b.FinalScore += cfg.RecencyWeight * recency[i]
						}
					}
				}
			}
		}
	}

	for _, b := range bundles {
		b.Explanation = fmt.Sprintf("newsroom(%s,legs=%d)", cfg.Fusion, b.LegsMatched)
	}
	sortBundlesDeterministic(bundles)
	return bundles, densePrimary
}

// titleLeadCoverage records only query-aspect membership. A token that occurs
// in both the title and lead contributes once to document frequency and coverage.
func titleLeadCoverage(bundles []*recordBundle, aspects []string, leadChars int) []float64 {
	aspectIndex := make(map[string]int, len(aspects))
	for i, aspect := range aspects {
		aspectIndex[aspect] = i
	}
	matches := make([]bool, len(bundles)*len(aspects))
	idfs := make([]float64, len(aspects))
	for i, b := range bundles {
		row := matches[i*len(aspects):][:len(aspects)]
		title, lead := extractTitleAndLead(b, leadChars)
		for _, text := range [2]string{title, lead} {
			for word := range strings.FieldsFuncSeq(text, contentSeparator) {
				if j, ok := aspectIndex[contentToken(word)]; ok && !row[j] {
					row[j] = true
					idfs[j]++
				}
			}
		}
	}
	total := 0.0
	for i, df := range idfs {
		idfs[i] = poolIDF(float64(len(bundles)), df)
		total += idfs[i]
	}
	coverage := make([]float64, len(bundles))
	for i := range coverage {
		matched := 0.0
		for j, hasAspect := range matches[i*len(aspects):][:len(aspects)] {
			if hasAspect {
				matched += idfs[j]
			}
		}
		coverage[i] = matched / total
	}
	return coverage
}

type rerankExecMeta struct {
	DocsSent         int
	HeadDocs         int
	BandDocs         int
	BandGatedByLimit bool
	Fallback         bool
	FallbackReason   string
	// Requests counts reranker HTTP requests; PartialReason is set when a
	// progressive extension request failed and the probe logits were kept.
	Requests      int
	PartialReason string
}

func recallBandWindow(tier cascadeTier, cfg configuration, reqLimit, topK, tailLen int) (bandStartIdx, tailOffset, bandN int, gatedByLimit bool) {
	bs := cfg.RerankBandStart
	if bs <= 0 {
		bs = topK
	}
	be := min(cfg.RerankBandEnd, topK+tailLen)
	if tier != cascadeTierFull || be <= topK || be <= bs {
		return bs, 0, 0, false
	}
	// Recall Band only reorders out[bs:be) and never alters ranks 0..bs-1.
	// Use the same effective band start for both limit-gating and reordering so
	// rerank_top_k < rerank_band_start never lets the band alter earlier ranks.
	if reqLimit > 0 && reqLimit <= bs {
		return bs, 0, 0, true
	}
	tailOffset = max(0, bs-topK)
	bandN = be - max(topK, bs)
	return bs, tailOffset, bandN, false
}

func annotateBundleExplanation(b *recordBundle, tier cascadeTier, fallbackReason string) {
	suffix := "tier=" + string(tier)
	if fallbackReason != "" {
		suffix += ",fallback=" + fallbackReason
	}
	if strings.HasSuffix(b.Explanation, ")") {
		b.Explanation = b.Explanation[:len(b.Explanation)-1] + "," + suffix + ")"
	} else if b.Explanation != "" {
		b.Explanation = b.Explanation + " (" + suffix + ")"
	} else {
		b.Explanation = "newsroom(" + suffix + ")"
	}
}

func annotateBundleExplanations(bundles []*recordBundle, tier cascadeTier, fallbackReason string) {
	for _, b := range bundles {
		annotateBundleExplanation(b, tier, fallbackReason)
	}
}

func logTextRerankDecision(
	ctx context.Context,
	req *quivrplugin.SearchRequest,
	cfg configuration,
	started time.Time,
	decision cascadeDecision,
	meta rerankExecMeta,
	err error,
) {
	if req == nil || req.Logger() == nil {
		return
	}
	attrs := []any{
		"component", "newsroom.retrieve",
		"profile", req.Profile,
		"tier", string(decision.Tier),
		"adaptive_cascade", cfg.AdaptiveCascade,
		"jaccard10", decision.Confidence.Jaccard10,
		"score_margin", decision.Confidence.ScoreMargin,
		"dense_gap", decision.Confidence.DenseGap,
		"limit", req.Limit,
		"rerank_docs", meta.DocsSent,
		"head_docs", meta.HeadDocs,
		"band_docs", meta.BandDocs,
		"band_gated_by_limit", meta.BandGatedByLimit,
		"parallel_requests", cfg.RerankParallelRequests,
		"rerank_requests", meta.Requests,
		"depth_policy", cfg.RerankDepthPolicy,
		"partial_reason", meta.PartialReason,
		"fallback", meta.Fallback,
		"fallback_reason", meta.FallbackReason,
		"elapsed_ms", time.Since(started).Milliseconds(),
	}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
		req.Logger().WarnContext(ctx, "newsroom text rerank failed", attrs...)
		return
	}
	if meta.Fallback {
		req.Logger().WarnContext(ctx, "newsroom text rerank degraded to Stage-1", attrs...)
		return
	}
	req.Logger().InfoContext(ctx, "newsroom text rerank decision", attrs...)
}

func (r retriever) applyTextRerank(
	ctx context.Context,
	req *quivrplugin.SearchRequest,
	cfg configuration,
	started time.Time,
	bundles []*recordBundle,
	tier cascadeTier,
) ([]*recordBundle, rerankExecMeta, error) {
	cfgTopK, maxDocChars := cfg.rerankParams(tier)
	topK := min(cfgTopK, len(bundles))
	if topK <= 0 {
		return bundles, rerankExecMeta{}, nil
	}
	// Park near-duplicates beyond the rerank window and recall band.
	horizon := topK
	if tier == cascadeTierFull {
		horizon = max(horizon, cfg.RerankBandEnd)
	}
	bundles = foldNearDuplicates(bundles, topK, horizon, cfg.NearDupJaccard, cfg.LeadChars)
	// A pool no larger than the window would pull the folded Records back in.
	for topK > 1 && bundles[topK-1].NearDup {
		topK--
	}
	head := bundles[:topK]
	tail := bundles[topK:]

	bs, tailOffset, bandN, bandGated := recallBandWindow(tier, cfg, req.Limit, topK, bandTailLen(tail))
	meta := rerankExecMeta{
		HeadDocs:         len(head),
		BandDocs:         bandN,
		BandGatedByLimit: bandGated,
	}

	deadline, ok := computeRerankDeadline(ctx, req.Budget, cfg.RerankTimeoutMS, started, time.Now())
	if !ok {
		meta.Fallback = true
		meta.FallbackReason = "budget"
		if cfg.fallbackOnError() {
			annotateBundleExplanations(bundles, tier, meta.FallbackReason)
			return bundles, meta, nil
		}
		return nil, meta, &quivrplugin.SearchError{Code: "reranker_unavailable", Message: "reranker budget exhausted", Retryable: true}
	}
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	var preRerank map[*recordBundle]float64
	if bandN > 0 || (tier == cascadeTierFull && cfg.RerankDepthPolicy != depthPolicyFixed &&
		cfg.RerankBandEnd > 0 && (req.Limit <= 0 || cfg.RerankBandStart <= 0 || req.Limit > cfg.RerankBandStart)) {
		preRerank = make(map[*recordBundle]float64, len(bundles))
		for _, b := range bundles {
			preRerank[b] = b.FinalScore
		}
	}

	opts := newSurrogateOpts(cfg, req.Query.Text)

	var all []float64
	var err error
	partialReason := ""
	if tier == cascadeTierFull && cfg.RerankDepthPolicy != depthPolicyFixed {
		var pr progressiveResult
		pr, err = r.scoreProgressive(callCtx, req, cfg, opts, bundles, topK, maxDocChars)
		head, tail, all = pr.head, pr.tail, pr.scores
		bs, tailOffset, bandN, bandGated = pr.bs, pr.tailOffset, pr.bandN, pr.bandGated
		partialReason = pr.partialReason
		meta.DocsSent, meta.Requests = pr.docsSent, pr.requests
		meta.HeadDocs, meta.BandDocs, meta.BandGatedByLimit = len(head), bandN, bandGated
		meta.PartialReason = partialReason
	} else {
		docs := make([]string, len(head), len(head)+bandN)
		for i, b := range head {
			docs[i] = opts.rerankDoc(b, maxDocChars, false)
		}
		for i := 0; i < bandN; i++ {
			b := tail[tailOffset+i]
			docs = append(docs, opts.rerankDoc(b, cfg.RerankBandMaxChars, true))
		}
		var scores rerankScores
		scores, meta.DocsSent, err = r.scoreDocuments(callCtx, cfg, req.OrganizationID, req.Query.Text, docs, cfg.RerankParallelRequests)
		all = cfg.scoresOf(scores)
		meta.Requests = shardedRequests(cfg.RerankParallelRequests, meta.DocsSent)
	}

	if err != nil {
		reason := "error"
		if errors.Is(err, errRerankTimeout) {
			reason = "timeout"
		}
		meta.Fallback = true
		meta.FallbackReason = reason
		if cfg.fallbackOnError() {
			annotateBundleExplanations(bundles, tier, reason)
			return bundles, meta, nil
		}
		return nil, meta, &quivrplugin.SearchError{Code: "reranker_unavailable", Message: err.Error(), Retryable: true}
	}
	scores := all[:len(head)]

	reranked := make([]*recordBundle, len(head))
	copy(reranked, head)
	for i, b := range reranked {
		b.RerankScore, b.HasRerankScore = scores[i], true
	}
	for i := 0; i < bandN && len(head)+i < len(all); i++ {
		b := tail[tailOffset+i]
		b.RerankScore, b.HasRerankScore = all[len(head)+i], true
	}

	switch cfg.RerankRanking {
	case "rrf":
		order := make([]int, len(scores))
		for i := range order {
			order[i] = i
		}
		sort.SliceStable(order, func(i, j int) bool { return scores[order[i]] > scores[order[j]] })
		rrank := make([]int, len(scores))
		for pos, idx := range order {
			rrank[idx] = pos + 1
		}
		exp := fmt.Sprintf("newsroom+deep(rrf,tier=%s)", tier)
		for i, b := range reranked {
			b.FinalScore = 1.0/float64(61+i) + 1.0/float64(60+rrank[i])
			b.Explanation = exp
		}
	case "zscore":
		baseScores := make([]float64, len(reranked))
		for i, b := range reranked {
			baseScores[i] = b.FinalScore
		}
		// The confidence gate reads margins, so it only applies in logit space.
		gateLo, gateHi := cfg.RerankConfidenceGateLo, cfg.RerankConfidenceGateHi
		if cfg.RerankScoreSpace != "logit" {
			gateLo, gateHi = 0, 0
		}
		blended, _ := gatedZBlend(scores, baseScores, cfg.RerankWeight, gateLo, gateHi)
		if pen := cfg.entityGate(req.Query.Text, reranked); pen != nil {
			for i := range blended {
				blended[i] -= pen[i]
			}
		}
		exp := fmt.Sprintf("newsroom+deep(zscore,tier=%s)", tier)
		for i, b := range reranked {
			b.FinalScore = blended[i]
			b.Explanation = exp
		}
	case "linear":
		baseScores := make([]float64, len(reranked))
		for i, b := range reranked {
			baseScores[i] = b.FinalScore
		}
		nb := minMaxNormalize(baseScores)
		nr := minMaxNormalize(scores)
		exp := fmt.Sprintf("newsroom+deep(linear,tier=%s)", tier)
		for i, b := range reranked {
			b.FinalScore = cfg.RerankWeight*nr[i] + (1.0-cfg.RerankWeight)*nb[i]
			b.Explanation = exp
		}
	default: // rerank_only
		exp := fmt.Sprintf("newsroom+deep(rerank_only,tier=%s)", tier)
		for i, b := range reranked {
			b.FinalScore = scores[i]
			b.Explanation = exp
		}
	}
	applyGenrePrior(req.Query.Text, reranked, cfg)
	sortBundlesDeterministic(reranked)
	if partialReason != "" {
		for _, b := range reranked {
			b.Explanation = strings.TrimSuffix(b.Explanation, ")") + ",fallback=" + partialReason + ")"
		}
	}

	// Shift head strictly above untouched Stage-1 tail so Recall@50 is never truncated.
	if len(tail) > 0 && len(reranked) > 0 {
		minHead := reranked[len(reranked)-1].FinalScore
		maxTail := tail[0].FinalScore
		if minHead <= maxTail {
			shift := (maxTail - minHead) + 1.0
			for _, b := range reranked {
				b.FinalScore += shift
			}
		}
	}
	out := append(reranked, tail...)

	// Recall Band: re-sort [bs, be) straddling the Recall@50 cut in the
	// configured score space while keeping ranks 0..bs-1 untouched.
	if bandN > 0 {
		be := len(head) + tailOffset + bandN
		bandStart := len(head)
		scoreOf := make(map[*recordBundle]float64, len(head)+bandN)
		for i, b := range head {
			scoreOf[b] = all[i]
		}
		for i := 0; i < bandN; i++ {
			scoreOf[tail[tailOffset+i]] = all[bandStart+i]
		}
		region := out[bs:be]
		origScores := make([]float64, len(region))
		rv := make([]float64, len(region))
		sv := make([]float64, len(region))
		for i, b := range region {
			origScores[i] = b.FinalScore
			rv[i] = scoreOf[b]
			sv[i] = preRerank[b]
		}
		zr, zs := zScores(rv), zScores(sv)
		key := make(map[*recordBundle]float64, len(region))
		for i, b := range region {
			key[b] = cfg.RerankBandWeight*zr[i] + (1-cfg.RerankBandWeight)*zs[i]
		}
		sort.SliceStable(region, func(i, j int) bool {
			if key[region[i]] != key[region[j]] {
				return key[region[i]] > key[region[j]]
			}
			return region[i].RecordID < region[j].RecordID
		})
		bandExp := fmt.Sprintf("newsroom+deep(band,tier=%s)", tier)
		for i, b := range region {
			b.FinalScore = origScores[i]
			if !strings.HasPrefix(b.Explanation, "newsroom+deep") {
				b.Explanation = bandExp
			}
		}
	}
	for _, b := range out {
		if !strings.Contains(b.Explanation, "tier=") {
			annotateBundleExplanation(b, tier, "")
		}
	}
	return out, meta, nil
}
