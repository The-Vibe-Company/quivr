package plugin

import (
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
	// defaultRerankInstruction is one rubric for mixed newsroom corpora: it
	// judges articles and photos (via caption and metadata) against the query.
	defaultRerankInstruction = "Given a newsroom search query, judge whether the news article or news photo (described by its caption and metadata) directly answers or illustrates the query"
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
	RerankPhotoMaxChars           int     `json:"rerank_photo_max_chars"`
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
	VisualDenseK                  int     `json:"visual_dense_k"`
	VisualQueryPrefix             string  `json:"visual_query_prefix"`
	ModalityCalibration           string  `json:"modality_calibration"`
	RerankVisualMode              string  `json:"rerank_visual_mode"`

	AsinhScale            float64 `json:"asinh_scale"`
	AsinhScoreWeight      float64 `json:"asinh_score_weight"`
	PhotoAsinhScoreWeight float64 `json:"photo_asinh_score_weight"`
	PhotoRRFK             float64 `json:"photo_rrf_k"`
	CARZTextMu            float64 `json:"carz_text_mu"`
	CARZTextSigma         float64 `json:"carz_text_sigma"`
	CARZImageMu           float64 `json:"carz_image_mu"`
	CARZImageSigma        float64 `json:"carz_image_sigma"`
	MOORPeaknessTau       float64 `json:"moor_peakness_tau"`
	MOORPeaknessGamma     float64 `json:"moor_peakness_gamma"`
	MOORGateFloor         float64 `json:"moor_gate_floor"`
	MOORDeltaGap          float64 `json:"moor_delta_gap"`

	RerankBimodalDivLambda   float64 `json:"rerank_bimodal_div_lambda"`
	RerankBimodalGapLogits   float64 `json:"rerank_bimodal_gap_logits"`
	RerankBimodalFloorLogits float64 `json:"rerank_bimodal_floor_logits"`

	// Visual-aware reranking (all opt-in; zero values keep the pooled blend).
	RerankPhotoWeight         float64 `json:"rerank_photo_weight"`
	RerankPhotoRichRunes      int     `json:"rerank_photo_rich_runes"`
	RerankVisualProtectTau    float64 `json:"rerank_visual_protect_tau"`
	RerankVisualProtect       float64 `json:"rerank_visual_protect"`
	RerankVisualProtectSource string  `json:"rerank_visual_protect_source"`
	EntityGateStrength        float64 `json:"entity_gate_strength"`

	// Calibrated relevance floor & tail drop gap (opt-in: nil / 0 disables).
	RelevanceFloor         *float64 `json:"relevance_floor"`
	RelevanceCutoffConf    float64  `json:"relevance_cutoff_conf"`
	RelevanceCutoffMinKeep int      `json:"relevance_cutoff_min_keep"`
	RelevanceCutoffFill    bool     `json:"relevance_cutoff_fill"`
	RelevanceFillMinPrefix int      `json:"relevance_fill_min_prefix"`
	TailDropGap            float64  `json:"tail_drop_gap"`

	// Multimodal (photo + caption) VLM reranking (opt-in: an empty endpoint
	// disables it and leaves every request and score unchanged).
	RerankMultimodalEndpoint    string `json:"rerank_multimodal_endpoint"`
	RerankMultimodalTopK        int    `json:"rerank_multimodal_top_k"`
	RerankMultimodalTimeoutMS   int    `json:"rerank_multimodal_timeout_ms"`
	RerankMultimodalInstruction string `json:"rerank_multimodal_instruction"`
	RerankMultimodalSendCaption *bool  `json:"rerank_multimodal_send_caption"`
	// Optional affine bridge from VLM margins onto the text reranker's scale
	// for mixed pools (0 keeps the per-reranker z-score mapping).
	RerankMultimodalScale float64 `json:"rerank_multimodal_scale"`
	RerankMultimodalBias  float64 `json:"rerank_multimodal_bias"`
	// Disagreement-based VLM depth routing, rescue floor & conditional skip (opt-in).
	RerankMultimodalDepthPolicy  string  `json:"rerank_multimodal_depth_policy"`
	RerankMultimodalTopKMin      int     `json:"rerank_multimodal_top_k_min"`
	RerankMultimodalAgreeJaccard float64 `json:"rerank_multimodal_agree_jaccard"`
	RerankMultimodalAgreeMargin  float64 `json:"rerank_multimodal_agree_margin"`
	RerankMultimodalRescueFloor  float64 `json:"rerank_multimodal_rescue_floor"`
	RerankMultimodalSkip4BMargin float64 `json:"rerank_multimodal_skip_4b_margin"`
	RerankProgressiveSkipVLText  bool    `json:"rerank_progressive_skip_vl_text"`
	// Opt-in VLM request extensions (default false: the request body is
	// byte-identical for endpoints that reject unknown keys).
	RerankMultimodalWeakCaption bool `json:"rerank_multimodal_weak_caption"`
	RerankMultimodalAspects     bool `json:"rerank_multimodal_aspects"`
	// Short-caption image-only routing, image-only bridge, VLM/text blend and
	// captionless VLM weight (opt-in; see short_caption.go).
	RerankMultimodalShortCapIORunes      int      `json:"rerank_multimodal_short_cap_io_runes"`
	RerankMultimodalShortCapTriggerRunes int      `json:"rerank_multimodal_short_cap_trigger_runes"`
	RerankMultimodalShortCapTriggerVisZ  float64  `json:"rerank_multimodal_short_cap_trigger_vis_z"`
	RerankMultimodalIOScale              float64  `json:"rerank_multimodal_io_scale"`
	RerankMultimodalIOBias               float64  `json:"rerank_multimodal_io_bias"`
	RerankMultimodalAlpha                float64  `json:"rerank_multimodal_alpha"`
	RerankCaptionlessVLMWeight           float64  `json:"rerank_captionless_vlm_weight"`
	VisualRegions                        []string `json:"visual_regions"`

	// Stage-1 pure-visual recall reserve (opt-in: 0 disables it).
	VisualReserveK int `json:"visual_reserve_k"`

	// Structural genre prior for text documents (opt-in: 0 disables it).
	GenrePriorWeight float64  `json:"genre_prior_weight"`
	GenrePhrases     []string `json:"genre_phrases"`

	// Zero-relevance abstention (opt-in: nil disables it).
	AbstentionLogitFloor *float64 `json:"abstention_logit_floor"`
	AbstentionCARZFloor  float64  `json:"abstention_carz_floor"`
	SoftAbstention       bool     `json:"soft_abstention"`

	// Query-focused text surrogates (opt-in).
	RerankQuerySnippets  bool `json:"rerank_query_snippets"`
	RerankMetadataHeader bool `json:"rerank_metadata_header"`

	// Soft-AND BM25 keyword match (opt-in: 0 keeps the plain or).
	BM25SoftAndRatio      float64 `json:"bm25_soft_and_ratio"`
	BM25SoftAndMinAspects int     `json:"bm25_soft_and_min_aspects"`

	// Lexical coverage scaling of the BM25 legs (opt-in: 0 disables).
	LexicalCoveragePower float64 `json:"lexical_coverage_power"`

	// Separate visual_full and joint image calibration buckets (opt-in).
	SplitVisualJointBuckets bool    `json:"split_visual_joint_buckets"`
	CARZJointMu             float64 `json:"carz_joint_mu"`
	CARZJointSigma          float64 `json:"carz_joint_sigma"`

	// Entity gate variant and phrase proximity (opt-in beyond "single").
	EntityGateMode      string  `json:"entity_gate_mode"`
	EntityGateProximity float64 `json:"entity_gate_proximity"`

	// Pre-rerank near-duplicate folding (opt-in: 0 disables it).
	NearDupJaccard float64 `json:"near_dup_jaccard"`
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
	const visualCap = 30
	lookahead := 2 * min(req.Limit, 40)
	denseCap, lexicalFloor := max(40, lookahead), 30
	if isImageOnlyScope(req.Scope.Modalities) {
		// Keep caption coverage and title scoring for text-to-image queries.
		denseCap, lexicalFloor = visualCap, 35
	} else if !scopeAllowsImage(req.Scope.Modalities) {
		c.TitleLeadWeight = 0
	}
	c.DenseK = min(clampK(c.DenseK, req.Limit), denseCap)
	c.LexicalK = min(clampK(c.LexicalK, req.Limit), max(lexicalFloor, lookahead))
	c.VisualDenseK = min(c.VisualDenseK, visualCap)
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
		RerankPhotoMaxChars:           800,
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
		VisualDenseK:                  50,
		VisualQueryPrefix:             "",
		ModalityCalibration:           "minmax",
		RerankVisualMode:              "rerank_all",
		AsinhScale:                    3.0,
		AsinhScoreWeight:              0.70,
		PhotoAsinhScoreWeight:         0.55,
		PhotoRRFK:                     20,
		CARZTextMu:                    0.52,
		CARZTextSigma:                 0.045,
		CARZImageMu:                   0.53,
		CARZImageSigma:                0.032,
		MOORPeaknessTau:               4.2,
		MOORPeaknessGamma:             0.7,
		MOORGateFloor:                 0.70,
		MOORDeltaGap:                  1.5,
		RerankBimodalDivLambda:        0,
		RerankBimodalGapLogits:        6.5,
		RerankBimodalFloorLogits:      -5.5,
		RelevanceCutoffConf:           2.0,
		RelevanceCutoffMinKeep:        3,
		RerankVisualProtectSource:     visualProtectFused,
		RerankMultimodalDepthPolicy:   multimodalDepthFixed,
		RerankMultimodalTopKMin:       defaultRerankMultimodalTopKMin,
		RerankMultimodalAgreeJaccard:  defaultRerankMultimodalAgreeJaccard,
		RerankMultimodalAgreeMargin:   defaultRerankMultimodalAgreeMargin,
		RerankMultimodalAlpha:         1,
		AbstentionCARZFloor:           4.2,
		BM25SoftAndMinAspects:         3,
		CARZJointMu:                   0.53,
		CARZJointSigma:                0.032,
		EntityGateMode:                entityGateSingle,
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return cfg, quivrplugin.TerminalSearchError("invalid_configuration", err.Error())
		}
	}
	if cfg.RerankEndpoint != "" {
		u, err := url.Parse(cfg.RerankEndpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_endpoint must be an absolute HTTP(S) URL without embedded credentials or fragment")
		}
	}
	if err := validateMultimodal(&cfg); err != nil {
		return cfg, err
	}
	if cfg.VisualDenseK < 0 || cfg.VisualDenseK > maxCandidates {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "visual_dense_k must be between 0 and 400")
	}
	if utf8.RuneCountInString(cfg.VisualQueryPrefix) > maxVisualPrefixRunes {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "visual_query_prefix must be at most 64 characters")
	}
	if cfg.ModalityCalibration == "" {
		cfg.ModalityCalibration = calibrationMinMax
	}
	switch cfg.ModalityCalibration {
	case calibrationNone, calibrationMinMax, calibrationCARZStatic, calibrationCARZMOOR, calibrationCARZMOORGap:
	default:
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "modality_calibration must be \"none\", \"minmax\", \"carz_static\", \"carz_moor\", or \"carz_moor_gap\"")
	}
	if !(cfg.MOORDeltaGap >= 0 && cfg.MOORDeltaGap <= 20) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "moor_delta_gap must be between 0 and 20")
	}
	if !(cfg.RerankBimodalDivLambda >= 0 && cfg.RerankBimodalDivLambda <= 5) ||
		!(cfg.RerankBimodalGapLogits >= 0 && cfg.RerankBimodalGapLogits <= 30) ||
		!(cfg.RerankBimodalFloorLogits >= -30 && cfg.RerankBimodalFloorLogits <= 20) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_bimodal_div_lambda must be between 0 and 5, rerank_bimodal_gap_logits between 0 and 30, and rerank_bimodal_floor_logits between -30 and 20")
	}
	if !(cfg.AsinhScale > 0) || !(cfg.PhotoRRFK >= 1) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "asinh_scale must be positive and photo_rrf_k at least 1")
	}
	if !(cfg.CARZTextSigma > 0) || !(cfg.CARZImageSigma > 0) || !(cfg.MOORPeaknessGamma > 0) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "carz_text_sigma, carz_image_sigma and moor_peakness_gamma must be positive")
	}
	if !(cfg.MOORGateFloor >= 0 && cfg.MOORGateFloor <= 1) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "moor_gate_floor must be between 0 and 1")
	}
	if cfg.RerankVisualMode == "" {
		cfg.RerankVisualMode = "rerank_all"
	}
	if cfg.RerankVisualMode != "preserve_rank" && cfg.RerankVisualMode != "rerank_all" && cfg.RerankVisualMode != "skip_rerank" {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_visual_mode must be \"preserve_rank\", \"rerank_all\", or \"skip_rerank\"")
	}
	if cfg.RerankPhotoMaxChars < 200 || cfg.RerankPhotoMaxChars > 4000 {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_photo_max_chars must be between 200 and 4000")
	}
	if !(cfg.RerankPhotoWeight >= 0 && cfg.RerankPhotoWeight <= 1) || cfg.RerankPhotoRichRunes < 0 || cfg.RerankPhotoRichRunes > 4000 {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_photo_weight must be between 0 and 1 and rerank_photo_rich_runes between 0 and 4000")
	}
	if !(cfg.RerankVisualProtectTau >= 0 && cfg.RerankVisualProtectTau <= 10) || !(cfg.RerankVisualProtect >= 0 && cfg.RerankVisualProtect <= 1) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_visual_protect_tau must be between 0 and 10 and rerank_visual_protect between 0 and 1")
	}
	if cfg.RerankVisualProtectSource == "" {
		cfg.RerankVisualProtectSource = visualProtectFused
	}
	if cfg.RerankVisualProtectSource != visualProtectFused && cfg.RerankVisualProtectSource != visualProtectVisualOnly {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_visual_protect_source must be \"fused\" or \"visual_only\"")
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
	if cfg.RerankMultimodalDepthPolicy == "" {
		cfg.RerankMultimodalDepthPolicy = multimodalDepthFixed
	}
	if cfg.RerankMultimodalDepthPolicy != multimodalDepthFixed && cfg.RerankMultimodalDepthPolicy != multimodalDepthDisagreement {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_depth_policy must be \"fixed\" or \"disagreement\"")
	}
	if cfg.RerankMultimodalTopKMin < 1 || cfg.RerankMultimodalTopKMin > quivrplugin.MaxCandidateThumbnails {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", fmt.Sprintf("rerank_multimodal_top_k_min must be between 1 and %d", quivrplugin.MaxCandidateThumbnails))
	}
	if !(cfg.RerankMultimodalAgreeJaccard >= 0 && cfg.RerankMultimodalAgreeJaccard <= 1) ||
		!(cfg.RerankMultimodalAgreeMargin >= 0 && cfg.RerankMultimodalAgreeMargin <= 20) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_agree_jaccard must be between 0 and 1 and rerank_multimodal_agree_margin between 0 and 20")
	}
	if !(cfg.RerankMultimodalRescueFloor >= 0 && cfg.RerankMultimodalRescueFloor <= 30) ||
		!(cfg.RerankMultimodalSkip4BMargin >= 0 && cfg.RerankMultimodalSkip4BMargin <= 30) {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_multimodal_rescue_floor and rerank_multimodal_skip_4b_margin must be between 0 and 30")
	}
	if err := validateShortCaption(&cfg); err != nil {
		return cfg, err
	}
	if cfg.VisualReserveK < 0 || cfg.VisualReserveK > maxCandidates {
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "visual_reserve_k must be between 0 and 400")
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
	case depthPolicyFixed, depthPolicyMapSafe, depthPolicyMapFast, depthPolicyJoint1520, depthPolicyProbeCV:
	default:
		return cfg, quivrplugin.TerminalSearchError("invalid_configuration", "rerank_depth_policy must be \"fixed\", \"map_safe\", \"map_fast\", \"joint_15_20\", or \"probe_cv\"")
	}
	return cfg, nil
}

type retriever struct {
	client *http.Client
	apiKey string
}

// New creates a newsroom retriever for the Quivr plugin SDK.
func New() quivrplugin.Retriever {
	return retriever{
		client: newRerankHTTPClient(),
		apiKey: os.Getenv("RERANKER_API_KEY"),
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

	if cfg.fastPhotoFusionActive(req) && len(textToImageSpaces(req)) > 1 {
		return nil, quivrplugin.TerminalSearchError("fast_photo_multiple_spaces",
			"fast_photo_full_frame_rrf supports one eligible image space per search; disable the flag or search one image space")
	}

	if req.Round == 1 {
		reqs, err := buildRound1Requests(req, cfg)
		if err != nil {
			return nil, err
		}
		return quivrplugin.Ask(reqs...), nil
	}

	specs, _ := round1Specs(req, cfg)
	var denseUngrouped, visualDense, lexicalFull []quivrplugin.Candidate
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
	for _, s := range req.Served {
		if s.Round != 1 {
			continue
		}
		name := ""
		if s.RequestIndex >= 0 && s.RequestIndex < len(specs) && requestMatchesSpec(s.Request, specs[s.RequestIndex].Req) {
			name = specs[s.RequestIndex].Name
		}
		switch name {
		case legDense:
			denseUngrouped = append(denseUngrouped, s.Candidates...)
		case legVisualDense:
			visualDense = append(visualDense, s.Candidates...)
		case legFastPhotoFull:
			fullFrame = append(fullFrame, s.Candidates...)
		case legFastPhotoJoint:
			jointFrame = append(jointFrame, s.Candidates...)
		case legLexical:
			lexicalFull = s.Candidates
		case legDenseView:
			addExtra(legDenseView, cfg.DenseViewWeight, s.Candidates)
		case legLexView:
			addExtra(legLexView, cfg.LexicalViewWeight, s.Candidates)
		default:
			switch s.Request.Primitive {
			case quivrplugin.PrimitiveNearVector:
				if s.Request.QueryBlobID != "" || requestFiltersOnlyImage(s.Request) {
					visualDense = append(visualDense, s.Candidates...)
				} else {
					denseUngrouped = append(denseUngrouped, s.Candidates...)
				}
			case quivrplugin.PrimitiveBM25:
				if len(lexicalFull) == 0 {
					lexicalFull = s.Candidates
				}
			}
		}
	}

	// Path A — Image->Image: deduplicate by record keeping best visual score,
	// skipping text scoring and text cross-encoder reranking.
	if isImageQuery(req) {
		allVisual := visualDense
		if len(allVisual) == 0 {
			allVisual = denseUngrouped
		}
		bundles := fuseImageToImage(allVisual)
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

	bundles, denseForQPP, pureVisual := fuseAndScoreWithVisualDetailed(req, cfg, denseUngrouped, visualDense, lexicalFull, extras)
	if cfg.fastPhotoFusionActive(req) && len(fullFrame) > 0 {
		return rankTopBundles(fuseFastPhoto(bundles, fullFrame, jointFrame, lexicalFull), req.Limit), nil
	}
	if len(bundles) == 0 {
		return quivrplugin.Rank(), nil
	}

	var rawVLM map[*recordBundle]float64
	var fastPage []*recordBundle
	var softPage *quivrplugin.SearchAnswer
	if deepRerankActive(req, cfg) {
		if cfg.RelevanceCutoffFill && req.Limit > 0 {
			// Fast has no reranker scores for abstention or the relevance floor.
			// Snapshot the same fused page fast returns before deep reorders it.
			fastPage = slices.Clone(resultPage(bundles, req.Limit))
		}
		if cfg.SoftAbstention {
			// Save Stage-1 IDs, scores and explanations before reranking mutates the bundles.
			softPage = rankTopBundles(bundles, req.Limit)
		}
		if cfg.RerankVisualMode == "preserve_rank" {
			isPinned, textBundles, pinnedCount := partitionPureVisual(bundles)
			if pinnedCount > 0 {
				if len(textBundles) == 0 {
					for _, b := range bundles {
						appendExplanationTag(b, "visual=preserved")
					}
					logDeepDecision(ctx, req, cfg, started, cascadeDecision{Tier: cascadeTierSkip}, rerankExecMeta{}, nil)
				} else {
					decision := cascadeDecision{Tier: cascadeTierFull}
					if cfg.AdaptiveCascade {
						textDenseQPP := filterQPPForBundles(denseForQPP, textBundles)
						decision.Confidence = computeStage1Confidence(textDenseQPP, lexicalFull, textBundles)
						decision.Tier = decideCascadeTier(decision.Confidence, cfg.cascadeThresholds())
					}
					var meta rerankExecMeta
					if decision.Tier == cascadeTierSkip {
						annotateBundleExplanations(bundles, decision.Tier, "")
					} else {
						rerankedText, rmeta, rVLM, rerr := r.applyDeepRerankWithState(ctx, req, cfg, started, textBundles, decision.Tier, pureVisual)
						if rerr != nil {
							logDeepDecision(ctx, req, cfg, started, decision, rmeta, rerr)
							return nil, rerr
						}
						meta = rmeta
						rawVLM = rVLM
						bundles = reassemblePreservedVisual(bundles, isPinned, rerankedText, rmeta.Fallback)
						for i, b := range bundles {
							if !isPinned[i] {
								continue
							}
							if rmeta.Fallback {
								annotateBundleExplanation(b, decision.Tier, rmeta.FallbackReason)
							} else {
								appendExplanationTag(b, "visual=preserved")
							}
						}
					}
					logDeepDecision(ctx, req, cfg, started, decision, meta, nil)
				}
				pinned := make(map[*recordBundle]bool, pinnedCount)
				for i, b := range bundles {
					if isPinned[i] {
						pinned[b] = true
					}
				}
				return finalizeDeepResults(ctx, req, cfg, bundles, rawVLM, pinned, fastPage, softPage), nil
			}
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
			reranked, rmeta, rVLM, rerr := r.applyDeepRerankWithState(ctx, req, cfg, started, bundles, decision.Tier, pureVisual)
			if rerr != nil {
				logDeepDecision(ctx, req, cfg, started, decision, rmeta, rerr)
				return nil, rerr
			}
			bundles = reranked
			meta = rmeta
			rawVLM = rVLM
		}
		logDeepDecision(ctx, req, cfg, started, decision, meta, nil)
	}

	return finalizeDeepResults(ctx, req, cfg, bundles, rawVLM, nil, fastPage, softPage), nil
}

// deepRerankActive reports whether Round 2 will run the deep cross-encoder
// rerank for req. Round 1 reads it too, so photo legs ask for thumbnails only
// when a multimodal rerank can actually consume them.
func deepRerankActive(req *quivrplugin.SearchRequest, cfg configuration) bool {
	skipImageOnlyRerank := cfg.RerankVisualMode == "skip_rerank" && isImageOnlyScope(req.Scope.Modalities)
	return req.Profile == "deep" && cfg.RerankEndpoint != "" && req.Query.Mode != "lexical" && !skipImageOnlyRerank && !isImageQuery(req)
}

// blendParams returns the visual-aware zscore blend parameters.
func (c configuration) blendParams(gateLo, gateHi float64) blendParams {
	return blendParams{
		W:             c.RerankWeight,
		PhotoW:        c.RerankPhotoWeight,
		Lo:            gateLo,
		Hi:            gateHi,
		RichRunes:     c.RerankPhotoRichRunes,
		ProtectTau:    c.RerankVisualProtectTau,
		Protect:       c.RerankVisualProtect,
		ProtectSource: c.RerankVisualProtectSource,
	}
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
	// Fast text-query depths already account for the page limit.
	lexK, denseK := cfg.LexicalK, cfg.DenseK
	if req.Profile != "fast" {
		lexK = clampK(lexK, req.Limit)
		denseK = clampK(denseK, req.Limit)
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
			if cfg.fastPhotoFusionActive(req) {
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
						Primitive:  quivrplugin.PrimitiveNearVector,
						QueryText:  visQuery,
						Space:      sp.ID,
						K:          denseK,
						Filter:     cfg.textToImageVisualFilter(),
						Thumbnails: cfg.thumbnailsFor(req),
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
					Primitive:  quivrplugin.PrimitiveBM25,
					QueryText:  lexQuery,
					Field:      quivrplugin.FieldSource,
					K:          lexK,
					GroupBy:    "record",
					Thumbnails: cfg.thumbnailsFor(req),
				},
			})
		}
		return specs, nil
	}

	// Path C (Text->Mixed) & Pure-Text Grand Champion path.
	textSpace := servedTextSpace(req)
	var mixedImgSpaces []quivrplugin.SearchSpace
	if scopeAllowsImage(req.Scope.Modalities) {
		mixedImgSpaces = servedImageIndexSpaces(req)
	}
	visK := clampVisualK(cfg.VisualDenseK)
	emitVisual := (mode == "semantic" || mode == "hybrid") && len(mixedImgSpaces) > 0 && visK > 0

	if mode == "semantic" && textSpace == nil && !emitVisual {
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
	if emitVisual {
		visQuery := applyVisualQueryPrefix(req.Query.Text, cfg.VisualQueryPrefix)
		for _, sp := range mixedImgSpaces {
			if len(specs) >= maxRequests {
				break
			}
			specs = append(specs, namedRequest{
				Name: legVisualDense,
				Req: quivrplugin.CandidateRequest{
					Primitive:  quivrplugin.PrimitiveNearVector,
					QueryText:  visQuery,
					Space:      sp.ID,
					K:          visK,
					Filter:     cfg.textToImageVisualFilter(),
					Thumbnails: cfg.thumbnailsFor(req),
				},
			})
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

func fuseAndScore(
	req *quivrplugin.SearchRequest,
	cfg configuration,
	denseUngrouped, lexicalFull []quivrplugin.Candidate,
	extras []extraLeg,
) ([]*recordBundle, []quivrplugin.Candidate) {
	return fuseAndScoreWithVisual(req, cfg, denseUngrouped, nil, lexicalFull, extras)
}

func fuseAndScoreWithVisual(
	req *quivrplugin.SearchRequest,
	cfg configuration,
	denseUngrouped, visualDense, lexicalFull []quivrplugin.Candidate,
	extras []extraLeg,
) ([]*recordBundle, []quivrplugin.Candidate) {
	bundles, denseForQPP, _ := fuseAndScoreWithVisualDetailed(req, cfg, denseUngrouped, visualDense, lexicalFull, extras)
	return bundles, denseForQPP
}

func fuseAndScoreWithVisualDetailed(
	req *quivrplugin.SearchRequest,
	cfg configuration,
	denseUngrouped, visualDense, lexicalFull []quivrplugin.Candidate,
	extras []extraLeg,
) ([]*recordBundle, []quivrplugin.Candidate, map[*recordBundle]float64) {
	// Ignore pure-I2I corner-crop segments during T2I scoring (with safe
	// fallback if only crops were returned) so 2D I2I crops never pollute T2I.
	if req != nil && isImageOnlyScope(req.Scope.Modalities) {
		visualDense = filterNonCropVisualCandidates(visualDense)
		denseUngrouped = filterNonCropVisualCandidates(denseUngrouped)
	} else if len(visualDense) > 0 {
		visualDense = filterNonCropVisualCandidates(visualDense)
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
		if b.Thumbnail == nil && c.Thumbnail != nil && len(c.Thumbnail.Data) > 0 {
			b.Thumbnail = c.Thumbnail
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

	// Primary ungrouped dense leg + optional dedicated visual dense leg:
	// tracks FirstP/MaxP, PassageCount, BestSeg, SecondSeg, per-modality hits,
	// and text-isolated floor so cross-modal image scores never distort text
	// FirstP/MaxP ratios.
	ungrpFloor := 0.0
	textUngrpFloor := 0.0
	hasTextFloor := false
	anyUngrpFloor := 0.0
	hasAnyFloor := false
	denseMods := map[string]bool{}
	seenSeg := make(map[string]bool, len(denseUngrouped)+len(visualDense))
	seenOrdinal := map[string]bool{}
	pureVisual := map[*recordBundle]float64{}

	ingestDense := func(c quivrplugin.Candidate, fromVisual bool) {
		if fromVisual && strings.TrimSpace(c.Modality) == "" {
			c.Modality = "image"
		}
		mod := candidateModality(c, fromVisual)
		// key is the calibration bucket: the modality, or image_joint for joint
		// image+text segments when split_visual_joint_buckets is set.
		key := cfg.denseBucketKey(c, mod)
		denseMods[key] = true
		if !hasAnyFloor || c.Score < anyUngrpFloor {
			anyUngrpFloor = c.Score
			hasAnyFloor = true
		}
		if mod == "text" && (!hasTextFloor || c.Score < textUngrpFloor) {
			textUngrpFloor = c.Score
			hasTextFloor = true
		}
		b := getBundle(c, true)
		if mod == "image" && !isJointImageCandidate(c) && !isVisualCropCandidate(c) {
			if prev, ok := pureVisual[b]; !ok || c.Score > prev {
				pureVisual[b] = c.Score
			}
		}
		if b.DenseByModality == nil {
			b.DenseByModality = map[string]modDenseHit{}
		}
		if prev, ok := b.DenseByModality[key]; !ok || c.Score > prev.Score || (c.Score == prev.Score && c.SegmentID < prev.BestSeg.SegmentID) {
			b.DenseByModality[key] = modDenseHit{BestSeg: c, Score: c.Score}
		}
		firstTimeSeg := !seenSeg[c.SegmentID]
		if firstTimeSeg {
			seenSeg[c.SegmentID] = true
			// PassageCount counts distinct text passages only: multi-view photo
			// vectors of one image are not corroborating passages, and several
			// segments reporting the same passage_ordinal are one passage.
			if mod == "text" {
				newPassage := true
				if c.PassageOrdinal != nil {
					key := fmt.Sprintf("%s#%d", b.RecordID, *c.PassageOrdinal)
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
		ingestDense(c, false)
	}
	for _, c := range visualDense {
		ingestDense(c, true)
	}
	if hasTextFloor {
		ungrpFloor = textUngrpFloor
	} else if hasAnyFloor {
		ungrpFloor = anyUngrpFloor
	}

	// Build deduplicated primary dense ranking for leg stats & QPP.
	var densePrimary []quivrplugin.Candidate
	if len(denseUngrouped) > 0 || len(visualDense) > 0 {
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

	// Per-modality dense calibration stats when dense candidates span >1 modality.
	modKeys := sortedModalityKeys(denseMods)
	multiModalDense := len(modKeys) > 1
	useModalityCal := multiModalDense && cfg.ModalityCalibration != calibrationNone
	var modStats map[string]modalityBucket
	if useModalityCal {
		modStats = make(map[string]modalityBucket, len(modKeys))
		for _, mod := range modKeys {
			var modBundles []*recordBundle
			for _, b := range byRecord {
				if _, ok := b.DenseByModality[mod]; ok {
					modBundles = append(modBundles, b)
				}
			}
			sort.Slice(modBundles, func(i, j int) bool {
				si := modBundles[i].DenseByModality[mod].Score
				sj := modBundles[j].DenseByModality[mod].Score
				if si != sj {
					return si > sj
				}
				return modBundles[i].RecordID < modBundles[j].RecordID
			})
			modCands := make([]quivrplugin.Candidate, len(modBundles))
			for i, b := range modBundles {
				h := b.DenseByModality[mod]
				h.Rank = i + 1
				b.DenseByModality[mod] = h
				c := h.BestSeg
				c.Score = h.Score
				modCands[i] = c
			}
			modStats[mod] = cfg.newModalityBucket(mod, modCands)
		}
		cfg.applyMOORGapGates(modStats)
	}

	// bestModalityHit picks the record's best calibrated modality hit. forQPP
	// selects the bounded scale used for the adaptive-cascade distribution.
	bestModalityHit := func(b *recordBundle, forQPP bool) (cal, raw float64, mod string, seg quivrplugin.Candidate, ok bool) {
		for _, m := range modKeys {
			hit, has := b.DenseByModality[m]
			if !has {
				continue
			}
			c := cfg.calibrateModalityHit(m, hit.Score, hit.Rank, modStats[m], forQPP)
			if !ok || c > cal || (c == cal && (hit.Score > raw || (hit.Score == raw && hit.BestSeg.SegmentID < seg.SegmentID))) {
				cal, raw, mod, seg, ok = c, hit.Score, baseModality(m), hit.BestSeg, true
			}
		}
		return cal, raw, mod, seg, ok
	}

	// Build QPP dense distribution from calibrated modality scores when
	// per-modality calibration is active (minmax or CARZ) so mixed raw cosine
	// scales do not distort distShapeQPP / adaptive cascade tier selection.
	denseForQPP := densePrimary
	if useModalityCal && len(densePrimary) > 0 {
		type qppItem struct {
			recID string
			cand  quivrplugin.Candidate
			cal   float64
		}
		items := make([]qppItem, 0, len(densePrimary))
		for _, b := range byRecord {
			if !b.HasDense {
				continue
			}
			if bestCal, _, _, bestSeg, ok := bestModalityHit(b, true); ok {
				c := bestSeg
				c.Score = bestCal
				items = append(items, qppItem{recID: b.RecordID, cand: c, cal: bestCal})
			}
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].cal != items[j].cal {
				return items[i].cal > items[j].cal
			}
			return items[i].recID < items[j].recID
		})
		denseForQPP = make([]quivrplugin.Candidate, len(items))
		for i, it := range items {
			denseForQPP[i] = it.cand
		}
	}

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
		}
		if !b.HasBestSeg {
			b.BestSeg = c
			b.HasBestSeg = true
			b.Modality = candidateModality(c, false)
		}
	}

	// Secondary query-view legs (question-stripped dense & BM25).
	extraStats := make([]legStats, len(extras))
	extraModStats := make([]map[string]modalityBucket, len(extras))
	extraModKeys := make([][]string, len(extras))
	extraModHits := make([]map[string]map[string]legHit, len(extras))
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
		if fromDense && cfg.ModalityCalibration != calibrationNone {
			// Preserve best hit per (record, modality) before bucketing so a
			// record's lower-raw-score modality is not discarded prior to calibration.
			byRecMod := map[string]map[string]quivrplugin.Candidate{}
			modsSeen := map[string]bool{}
			for _, c := range el.Cands {
				mod := candidateModality(c, false)
				modsSeen[mod] = true
				rk := recordKey(c)
				if byRecMod[mod] == nil {
					byRecMod[mod] = map[string]quivrplugin.Candidate{}
				}
				if prev, ok := byRecMod[mod][rk]; !ok || c.Score > prev.Score || (c.Score == prev.Score && c.SegmentID < prev.SegmentID) {
					byRecMod[mod][rk] = c
				}
			}
			if len(modsSeen) > 1 {
				keys := sortedModalityKeys(modsSeen)
				extraModKeys[li] = keys
				extraModStats[li] = make(map[string]modalityBucket, len(keys))
				extraModHits[li] = make(map[string]map[string]legHit)
				for _, mod := range keys {
					mc := make([]quivrplugin.Candidate, 0, len(byRecMod[mod]))
					for _, c := range byRecMod[mod] {
						mc = append(mc, c)
					}
					sort.Slice(mc, func(i, j int) bool {
						if mc[i].Score != mc[j].Score {
							return mc[i].Score > mc[j].Score
						}
						return recordKey(mc[i]) < recordKey(mc[j])
					})
					extraModStats[li][mod] = cfg.newModalityBucket(mod, mc)
					for idx, c := range mc {
						rk := recordKey(c)
						if extraModHits[li][rk] == nil {
							extraModHits[li][rk] = map[string]legHit{}
						}
						extraModHits[li][rk][mod] = legHit{Score: c.Score, Rank: idx + 1}
					}
				}
				cfg.applyMOORGapGates(extraModStats[li])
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

	for _, b := range bundles {
		fused := 0.0
		legs := 0
		if b.HasDense {
			if useModalityCal {
				if bestCal, _, bestMod, bestSeg, ok := bestModalityHit(b, false); ok {
					b.BestSeg = bestSeg
					b.Modality = bestMod
					fused += cfg.DenseWeight * bestCal
				}
			} else {
				fused += cfg.DenseWeight * normalizeLegScore(b.DenseScore, b.DenseRank, denseStats, cfg.fusionSpec(b.effectiveModality()))
			}
			legs++
		}
		if b.HasLexical {
			fused += lexScale * cfg.LexicalWeight * normalizeLegScore(b.LexicalScore, b.LexicalRank, lexStats, cfg.fusionSpec(b.effectiveModality()))
			legs++
		}
		for li, el := range extras {
			if h, ok := b.Extra[el.Name]; ok && el.Weight > 0 {
				if extraModStats[li] != nil {
					bestCal := -1.0
					hasBest := false
					for _, mod := range extraModKeys[li] {
						mh, ok := extraModHits[li][b.RecordID][mod]
						if !ok {
							continue
						}
						cal := cfg.calibrateModalityHit(mod, mh.Score, mh.Rank, extraModStats[li][mod], false)
						if !hasBest || cal > bestCal {
							bestCal = cal
							hasBest = true
						}
					}
					if hasBest {
						fused += el.Weight * bestCal
					}
				} else {
					w := el.Weight
					if el.Name == legLexView {
						w *= lexScale
					}
					fused += w * normalizeLegScore(h.Score, h.Rank, extraStats[li], cfg.fusionSpec(b.effectiveModality()))
				}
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

	var aspects []string
	if cfg.TitleLeadWeight > 0 || cfg.MetadataOverlapWeight > 0 {
		aspects = queryAspects(req.Query.Text)
	}

	// Stage 2: Title + Lead pool-IDF aspect coverage (single-pass tokenization).
	if cfg.TitleLeadWeight > 0 && len(aspects) > 0 {
		titleLeadSets := make([]map[string]bool, len(bundles))
		for i, b := range bundles {
			t, l := extractTitleAndLead(b, cfg.LeadChars)
			if t != "" && l != "" {
				titleLeadSets[i] = tokenSetOf(t + " " + l)
			} else if t != "" {
				titleLeadSets[i] = tokenSetOf(t)
			} else if l != "" {
				titleLeadSets[i] = tokenSetOf(l)
			}
		}
		idfs := computePoolIDF(aspects, titleLeadSets)
		for i, b := range bundles {
			b.FinalScore += cfg.TitleLeadWeight * scoreAspectCoverage(aspects, idfs, titleLeadSets[i])
		}
	}

	// Stage 3: Inverted-pyramid FirstP/MaxP ratio & multi-passage corroboration.
	if cfg.PassageRatioWeight > 0 || cfg.PassageSupportWeight > 0 {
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
		if useModalityCal {
			// Cross-modal pools: aboutness signals are defined on text passages, so
			// only text Records receive them, and they are zero-centered over the
			// text pool so text never carries an additive offset over photos.
			var textBundles []*recordBundle
			var bonuses []float64
			sum := 0.0
			for _, b := range bundles {
				if b.effectiveModality() != "text" {
					continue
				}
				rb, sb := stage3Bonus(b)
				textBundles = append(textBundles, b)
				bonuses = append(bonuses, rb+sb)
				sum += rb + sb
			}
			for i, b := range textBundles {
				b.FinalScore += bonuses[i] - sum/float64(len(textBundles))
			}
		} else {
			for _, b := range bundles {
				rb, sb := stage3Bonus(b)
				b.FinalScore += rb
				b.FinalScore += sb
			}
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
					b.FinalScore += cfg.MetadataOverlapWeight * scoreAspectCoverage(aspects, idfs, metaSets[i])
				}
			}
		}
	}
	if cfg.DateAlignmentWeight > 0 || cfg.RecencyWeight > 0 {
		var qDates []queryDate
		if cfg.DateAlignmentWeight > 0 {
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
		if useModalityCal {
			b.Explanation = fmt.Sprintf("newsroom(%s,legs=%d,cal=%s)", cfg.Fusion, b.LegsMatched, cfg.ModalityCalibration)
		} else {
			b.Explanation = fmt.Sprintf("newsroom(%s,legs=%d)", cfg.Fusion, b.LegsMatched)
		}
	}
	sortBundlesDeterministic(bundles)
	return bundles, denseForQPP, pureVisual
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
	// MultimodalDocs counts photos scored by the multimodal reranker;
	// MultimodalFallback is set when its call failed and the text margins
	// were kept; MultimodalSkipped is set when the conditional VLM skip fired.
	MultimodalDocs     int
	MultimodalFallback string
	MultimodalSkipped  bool
	// TextSkipped counts VLM photos left out of the text reranker request
	// because their multimodal scores fully replace the text ones.
	TextSkipped int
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

func logDeepDecision(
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
		"multimodal_docs", meta.MultimodalDocs,
		"multimodal_fallback", meta.MultimodalFallback,
		"multimodal_depth_policy", cfg.RerankMultimodalDepthPolicy,
		"multimodal_skipped", meta.MultimodalSkipped,
		"text_skipped", meta.TextSkipped,
		"fallback", meta.Fallback,
		"fallback_reason", meta.FallbackReason,
		"elapsed_ms", time.Since(started).Milliseconds(),
	}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
		req.Logger().WarnContext(ctx, "newsroom deep rerank failed", attrs...)
		return
	}
	if meta.Fallback {
		req.Logger().WarnContext(ctx, "newsroom deep rerank degraded to Stage-1", attrs...)
		return
	}
	req.Logger().InfoContext(ctx, "newsroom deep retrieval decision", attrs...)
}

func (r retriever) applyDeepRerankWithState(
	ctx context.Context,
	req *quivrplugin.SearchRequest,
	cfg configuration,
	started time.Time,
	bundles []*recordBundle,
	tier cascadeTier,
	pureVisual map[*recordBundle]float64,
) ([]*recordBundle, rerankExecMeta, map[*recordBundle]float64, error) {
	cfgTopK, maxDocChars := cfg.rerankParams(tier)
	topK := min(cfgTopK, len(bundles))
	if topK <= 0 {
		return bundles, rerankExecMeta{}, nil, nil
	}
	// Near-duplicate folding works on exactly the list being reranked (the
	// text Records under preserve_rank) and parks duplicates past every
	// document this tier may score: the window and, on the full tier, the
	// Recall Band.
	horizon := topK
	if tier == cascadeTierFull {
		horizon = max(horizon, cfg.RerankBandEnd)
	}
	bundles = foldNearDuplicates(bundles, topK, horizon, cfg.NearDupJaccard, cfg.LeadChars)
	// A pool no larger than the window would pull the folded Records back in.
	for topK > 1 && bundles[topK-1].NearDup {
		topK--
	}
	var reservedSet, promotedSet map[*recordBundle]bool
	if cfg.VisualReserveK > 0 {
		bundles, reservedSet, promotedSet = reserveVisualWindow(bundles, topK, cfg.VisualReserveK, pureVisual)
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
			return bundles, meta, nil, nil
		}
		return nil, meta, nil, &quivrplugin.SearchError{Code: "reranker_unavailable", Message: "reranker budget exhausted", Retryable: true}
	}
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	preRerank := make(map[*recordBundle]float64, len(bundles))
	for _, b := range bundles {
		preRerank[b] = b.FinalScore
	}

	// Compute the policy's reachable scored set before launching the VLM so
	// photos outside head+band are never sent to the VLM (work-shedding), then
	// apply optional disagreement depth routing and visual recall reserve.
	possibleScored := possibleScoredBundles(req, cfg, bundles[:topK], bundles, tier, reservedSet)
	mmPhotos := selectMultimodalPhotos(req, cfg, bundles[:topK], possibleScored, pureVisual, reservedSet)
	var mmAspects []multimodalAspect
	if len(mmPhotos) > 0 {
		mmAspects = cfg.multimodalRequestAspects(req.Query.Text, bundles[:topK])
	}
	deferVLM := cfg.RerankMultimodalSkip4BMargin > 0 && cfg.RerankScoreSpace == "logit" && len(mmPhotos) > 0
	var neutral []int // indices into all of photos given a neutral score
	var mmCh <-chan multimodalResult
	if !deferVLM {
		mmCh = r.startMultimodalRerank(callCtx, cfg, req.Query.Text, mmPhotos, mmAspects)
	}
	var mmRes *multimodalResult
	opts := newSurrogateOpts(cfg, req.Query.Text)

	var all []float64
	var err error
	partialReason := ""
	if tier == cascadeTierFull && cfg.RerankDepthPolicy != depthPolicyFixed {
		var pr progressiveResult
		pr, err = r.scoreProgressive(callCtx, req, cfg, opts, bundles[:topK], bundles, maxDocChars, tier, reservedSet, mmPhotos, mmCh)
		head, tail, all = pr.head, pr.tail, pr.scores
		bs, tailOffset, bandN, bandGated = pr.bs, pr.tailOffset, pr.bandN, pr.bandGated
		partialReason = pr.partialReason
		meta.DocsSent, meta.Requests, meta.TextSkipped = pr.docsSent, pr.requests, pr.textSkipped
		mmRes = pr.mm
		meta.HeadDocs, meta.BandDocs, meta.BandGatedByLimit = len(head), bandN, bandGated
		meta.PartialReason = partialReason
	} else {
		docs := make([]string, len(head), len(head)+bandN)
		scoredSet := make([]*recordBundle, len(head), len(head)+bandN)
		copy(scoredSet, head)
		for i, b := range head {
			docs[i] = opts.rerankDoc(b, maxDocChars, cfg.RerankPhotoMaxChars, false)
		}
		for i := 0; i < bandN; i++ {
			b := tail[tailOffset+i]
			docs = append(docs, opts.rerankDoc(b, cfg.RerankBandMaxChars, cfg.RerankPhotoMaxChars, true))
			scoredSet = append(scoredSet, b)
		}
		var skip []bool
		if !deferVLM {
			skip = textSkipMask(cfg, scoredSet, mmPhotos)
		}
		var fs fixedScores
		fs, err = r.scoreFixedWindow(callCtx, cfg, req.Query.Text, docs, skip, mmCh)
		all, mmRes, neutral = fs.scores, fs.mm, fs.neutral
		meta.DocsSent, meta.Requests, meta.TextSkipped = fs.docsSent, fs.requests, fs.textSkipped
		if fs.neutralReason != "" {
			partialReason = fs.neutralReason
			meta.PartialReason = partialReason
		}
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
			return bundles, meta, nil, nil
		}
		return nil, meta, nil, &quivrplugin.SearchError{Code: "reranker_unavailable", Message: err.Error(), Retryable: true}
	}
	mmTag := ""
	if deferVLM {
		if shouldSkipMultimodal(head, all[:len(head)], mmPhotos, reservedSet, promotedSet, pureVisual, cfg, req.Query.Text, mmAspects) {
			meta.MultimodalSkipped = true
			mmTag = "mm_skip"
		} else {
			mmCh = r.startMultimodalRerank(callCtx, cfg, req.Query.Text, mmPhotos, mmAspects)
		}
	}
	var rawVLM map[*recordBundle]float64
	var vlmScored, vlmImageOnly map[*recordBundle]bool
	if mmCh != nil {
		scored := make([]*recordBundle, 0, len(head)+bandN)
		scored = append(scored, head...)
		for i := 0; i < bandN && len(head)+i < len(all); i++ {
			scored = append(scored, tail[tailOffset+i])
		}
		if mmRes == nil {
			res := <-mmCh
			mmRes = &res
		}
		if mmRes.err != nil {
			meta.MultimodalFallback = "error"
			if errors.Is(mmRes.err, errMultimodalTimeout) {
				meta.MultimodalFallback = "timeout"
			}
			mmTag = "mm_fallback=" + meta.MultimodalFallback
		} else {
			if len(mmRes.margins) > 0 {
				rawVLM = make(map[*recordBundle]float64, len(mmRes.margins))
				for _, b := range scored {
					if m, ok := mmRes.margins[b]; ok {
						rawVLM[b] = m
					}
				}
			}
			if n := applyMultimodalResult(cfg, scored, all[:len(scored)], *mmRes); n > 0 {
				meta.MultimodalDocs = n
				meta.Requests++
				mmTag = "mm"
				vlmScored = make(map[*recordBundle]bool, len(mmRes.margins))
				for b := range mmRes.margins {
					vlmScored[b] = true
				}
				vlmImageOnly = mmRes.imageOnly
			}
		}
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
	for _, i := range neutral {
		if i < len(head) {
			head[i].RerankNeutral = true
		} else if j := tailOffset + i - len(head); j < len(tail) {
			tail[j].RerankNeutral = true
		}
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
		info := make([]blendInfo, len(reranked))
		for i, b := range reranked {
			vis, hasVis := bundlePureVisualScore(b, pureVisual)
			info[i] = blendInfo{
				IsPhoto:        isPhotoBundle(b),
				CaptionRunes:   photoCaptionRunes(b),
				VisualScore:    vis,
				HasVisualScore: hasVis,
			}
		}
		bp := cfg.blendParams(gateLo, gateHi)
		if len(vlmScored) > 0 { // the margins replaced the photos' scores
			bp.ExtraGate = vlmGateMargins(cfg, reranked, rawVLM)
		}
		blended, protected := visualAwareBlend(scores, baseScores, info, bp)
		applyCaptionlessVLMWeight(cfg.RerankCaptionlessVLMWeight, blended, protected, scores, baseScores, reranked, vlmScored, vlmImageOnly)
		if pen := cfg.entityGate(req.Query.Text, reranked); pen != nil {
			for i := range blended {
				blended[i] -= pen[i]
			}
		}
		exp := fmt.Sprintf("newsroom+deep(zscore,tier=%s)", tier)
		for i, b := range reranked {
			b.FinalScore = blended[i]
			b.Explanation = exp
			b.VisualProtected = protected[i]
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
	if applyBimodalAlign(reranked, scores, cfg.RerankBimodalDivLambda, cfg.RerankBimodalGapLogits, cfg.RerankBimodalFloorLogits) {
		for _, b := range reranked {
			b.Explanation = strings.TrimSuffix(b.Explanation, ")") + ",bialign)"
		}
	}
	if mmTag != "" {
		for _, b := range reranked {
			b.Explanation = strings.TrimSuffix(b.Explanation, ")") + "," + mmTag + ")"
		}
	}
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
	return out, meta, rawVLM, nil
}
