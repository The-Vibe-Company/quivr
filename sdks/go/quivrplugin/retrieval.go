package quivrplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
)

// Retriever answers searches in rounds (the retrieval Contribution, Plugin
// API 0.7). Each round it either asks the core for candidates or returns the
// final ranking, chosen among the candidates the core served in this search.
// It must be deterministic: the same request yields the same answer.
type Retriever interface {
	Search(ctx context.Context, req *SearchRequest) (*SearchAnswer, error)
}

// Candidate primitives and fields.
const (
	PrimitiveBM25       = "bm25"
	PrimitiveNearVector = "near_vector"
	PrimitiveHybrid     = "hybrid"
	PrimitiveProfile    = "profile"
	FieldSource         = "source"
	FieldLexical        = "lexical"
)

// CandidateRequest asks the core for candidates.
type CandidateRequest struct {
	Primitive string    `json:"primitive"`
	QueryText string    `json:"query_text,omitempty"`
	Vector    []float32 `json:"vector,omitempty"`
	// QueryBlobID ranks near_vector by the search's query Blob (Plugin API
	// 0.23): it must be req.Query.BlobID of an image query.
	QueryBlobID string   `json:"query_blob_id,omitempty"`
	Space       string   `json:"space,omitempty"`
	Field       string   `json:"field,omitempty"`
	Alpha       *float64 `json:"alpha,omitempty"`
	Fusion      string   `json:"fusion,omitempty"`
	// KeywordMatch tightens how a bm25 or hybrid request combines query
	// tokens (Plugin API 0.24); nil keeps or.
	KeywordMatch *KeywordMatch      `json:"keyword_match,omitempty"`
	K            int                `json:"k,omitempty"`
	Profile      *ProfileCandidates `json:"profile,omitempty"`
	Filter       *CandidateFilter   `json:"filter,omitempty"`
	GroupBy      string             `json:"group_by,omitempty"`
	IncludeLead  bool               `json:"include_lead,omitempty"`
	// Thumbnails asks the core to attach the stored thumbnail of at most this
	// many image candidates of the request, best first (Plugin API 0.24, at
	// most MaxCandidateThumbnails). Zero attaches none.
	Thumbnails int `json:"thumbnails,omitempty"`
}

// Candidate thumbnail bounds (Plugin API 0.24).
const (
	MaxCandidateThumbnails     = 30
	MaxCandidateThumbnailBytes = 256 << 10
)

// CandidateThumbnail is the stored thumbnail of an image candidate (Plugin
// API 0.24): an immutable JPEG, PNG or WebP of at most 512 px and
// MaxCandidateThumbnailBytes, base64 on the wire.
type CandidateThumbnail struct {
	MediaType string `json:"media_type"`
	Data      []byte `json:"data"`
}

// ProfileCandidates asks for a full profile declared in the manifest's requires.
type ProfileCandidates struct {
	Name  string `json:"name"`
	Query string `json:"query,omitempty"`
	Mode  string `json:"mode,omitempty"`
	Limit int    `json:"limit"`
}

// SearchBudget covers this profile and its dependencies. Report this plugin's own usage.
type SearchBudget struct {
	RemainingTimeMS    int     `json:"remaining_time_ms"`
	RemainingCostCents float64 `json:"remaining_cost_cents"`
}

// CandidateFilter narrows a request within the search's scope.
type CandidateFilter struct {
	SourceNamespaces []string `json:"source_namespaces,omitempty"`
	// Modalities keeps segments of these modalities (Plugin API 0.23).
	Modalities []string `json:"modalities,omitempty"`
	// RegionLabels keeps segments with one of these image region labels;
	// ExcludeRegionLabels drops them and keeps unlabelled segments (Plugin
	// API 0.24). An empty string in RegionLabels selects segments without
	// a label (Plugin API 0.27).
	RegionLabels        []string `json:"region_labels,omitempty"`
	ExcludeRegionLabels []string `json:"exclude_region_labels,omitempty"`
}

// KeywordMatch is an opt-in keyword operator (Plugin API 0.24): Operator
// "and" requires every query token; "or" with MinimumOrTokensMatch requires
// at least that many tokens in one keyword property.
type KeywordMatch struct {
	Operator             string `json:"operator"`
	MinimumOrTokensMatch int    `json:"minimum_or_tokens_match,omitempty"`
}

// CandidateTemporal locates a candidate on the media timeline (Plugin API 0.28).
type CandidateTemporal struct {
	Unit    string `json:"unit"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
}

// Candidate is a segment the core served: authorized, current, hydrated.
type Candidate struct {
	SegmentID       string             `json:"segment_id"`
	RecordID        string             `json:"record_id"`
	VersionID       string             `json:"version_id"`
	PartKey         string             `json:"part_key"`
	Text            string             `json:"text"`
	Start           int                `json:"start"`
	End             int                `json:"end"`
	PassageText     string             `json:"passage_text,omitempty"`
	SourceRanges    []SourceRange      `json:"source_ranges,omitempty"`
	SourceSeparator string             `json:"source_separator,omitempty"`
	Region          *ImageRegion       `json:"region,omitempty"`
	Modality        string             `json:"modality,omitempty"`
	Temporal        *CandidateTemporal `json:"temporal,omitempty"`
	Score           float64            `json:"score"`
	Explanation     string             `json:"explanation,omitempty"`
	Title           string             `json:"title,omitempty"`
	CommonMetadata  *CommonMetadata    `json:"common_metadata,omitempty"`
	PassageOrdinal  *int               `json:"passage_ordinal,omitempty"`
	TotalPassages   int                `json:"total_passages,omitempty"`
	LeadPassage     string             `json:"lead_passage,omitempty"`
	// Thumbnail is set only on an image candidate of a request that asked
	// for thumbnails (Plugin API 0.24).
	Thumbnail *CandidateThumbnail `json:"thumbnail,omitempty"`
}

// ServedRequest is a request of an earlier round and what the core served.
type ServedRequest struct {
	Round        int              `json:"round"`
	RequestIndex int              `json:"request_index"`
	Request      CandidateRequest `json:"request"`
	Candidates   []Candidate      `json:"candidates"`
}

// SearchSpace is a vector space the search may name.
type SearchSpace struct {
	ID    string `json:"id"`
	Owner struct {
		Kind          string `json:"kind"`
		PluginID      string `json:"plugin_id,omitempty"`
		PluginVersion string `json:"plugin_version,omitempty"`
	} `json:"owner"`
	Model           string   `json:"model"`
	Dimensions      int      `json:"dimensions"`
	Metric          string   `json:"metric"`
	Indexes         []string `json:"indexes"`
	QueryModalities []string `json:"query_modalities"`
	Role            string   `json:"role"`
	Coverage        struct {
		Segments int64  `json:"segments"`
		Total    int64  `json:"total"`
		Unknown  bool   `json:"unknown,omitempty"`
		AgeMS    *int64 `json:"age_ms,omitempty"`
	} `json:"coverage"`
}

// SearchRequest is a validated round of a search.
type SearchRequest struct {
	InvocationID   string          `json:"invocation_id"`
	Contribution   string          `json:"contribution"`
	OrganizationID string          `json:"organization_id"`
	Configuration  json.RawMessage `json:"configuration"`
	Profile        string          `json:"profile"`
	Round          int             `json:"round"`
	// Query is the client's query. Since Plugin API 0.23 an image query has
	// Modality image and BlobID, the verified query Blob, and may have no Text.
	Query struct {
		Text     string `json:"text,omitempty"`
		Mode     string `json:"mode"`
		Modality string `json:"modality,omitempty"`
		BlobID   string `json:"blob_id,omitempty"`
	} `json:"query"`
	Limit int `json:"limit"`
	Scope struct {
		CorpusIDs        []string `json:"corpus_ids"`
		SourceNamespaces []string `json:"source_namespaces,omitempty"`
		// Modalities, when present, bounds every candidate's modality.
		Modalities []string `json:"modalities,omitempty"`
	} `json:"scope"`
	// Spaces are the vector spaces near_vector and hybrid may name, the
	// served one first.
	Spaces []SearchSpace `json:"spaces"`
	// Served holds every request of earlier rounds with its candidates.
	Served []ServedRequest `json:"served"`
	Budget *SearchBudget   `json:"budget,omitempty"`
	logger *slog.Logger
}

// Logger returns the request logger.
func (r *SearchRequest) Logger() *slog.Logger { return r.logger }

// ServedSpace is the served space, or nil when the search offers none.
func (r *SearchRequest) ServedSpace() *SearchSpace {
	for i := range r.Spaces {
		if r.Spaces[i].Role == "served" {
			return &r.Spaces[i]
		}
	}
	return nil
}

// RankedHit is one hit of the final ranking.
type RankedHit struct {
	SegmentID   string  `json:"segment_id"`
	Score       float64 `json:"score"`
	Explanation string  `json:"explanation,omitempty"`
}

// Usage is what a round spent on paid calls.
type Usage struct {
	PaidCalls int     `json:"paid_calls,omitempty"`
	CostCents float64 `json:"cost_cents,omitempty"`
}

// SearchAnswer is either candidate requests or the final ranking.
type SearchAnswer struct {
	Requests []CandidateRequest
	// Ranking is the final answer, best first; it is used when Requests is
	// empty, and may itself be empty.
	Ranking []RankedHit
	Usage   *Usage
}

// Ask answers a round with candidate requests.
func Ask(requests ...CandidateRequest) *SearchAnswer { return &SearchAnswer{Requests: requests} }

// Rank answers a round with the final ranking.
func Rank(hits ...RankedHit) *SearchAnswer {
	if hits == nil {
		hits = []RankedHit{}
	}
	return &SearchAnswer{Ranking: hits}
}

// SearchError is a failure of a Retriever. A retryable one (a backend
// outage) makes the search unavailable; a terminal one refuses the query.
type SearchError struct {
	Code      string
	Message   string
	Retryable bool
}

func (e *SearchError) Error() string { return e.Code + ": " + e.Message }

// TerminalSearchError reports a query the plugin can never answer.
func TerminalSearchError(code, message string) *SearchError {
	return &SearchError{Code: code, Message: message}
}

// Retrieval registers the implementation of the declared retrieval
// Contribution.
func (p *Plugin) Retrieval(impl Retriever) error {
	if p.m.Retrieval == nil {
		return fmt.Errorf("the manifest declares no retrieval Contribution")
	}
	p.retriever = impl
	return nil
}

func (p *Plugin) serveSearch(w http.ResponseWriter, r *http.Request) {
	var req SearchRequest
	if !p.readIngestion(w, r, "plugins/v0/retrieval-search-request.schema.json", &req) {
		return
	}
	_, ok := p.m.Retrieval.Profiles[req.Profile]
	if !ok {
		refuse(w, 400, "unknown_profile", fmt.Sprintf("profile %q is not declared by %s", req.Profile, p.m.ID), Credential{})
		return
	}
	req.logger = p.requestLogger(r.Context(), Credential{}, req.InvocationID).With("round", req.Round)
	defer p.ingestPanic(w, req.logger)
	// max_latency_ms is the profile's latency objective, not a deadline: the
	// engine ends the request, and so this context, at its hard bound.
	answer, err := p.retriever.Search(r.Context(), &req)
	if err != nil {
		var e *SearchError
		if errors.As(err, &e) {
			status := 422
			if e.Retryable {
				status = 503
			}
			writeJSON(w, status, envelope{Code: e.Code, Message: truncate(e.Message), Retryable: e.Retryable})
			return
		}
		req.logger.Error("search failed with an unclassified error", "error", err.Error())
		writeJSON(w, 503, envelope{Code: "unexpected_error", Message: "the plugin failed with an unclassified error; see the plugin log", Retryable: true})
		return
	}
	body, problem := p.encodeSearch(&req, answer)
	if problem != "" {
		req.logger.Error("the retriever returned an answer the core would refuse", "problem", problem)
		writeJSON(w, 500, envelope{Code: "invalid_response", Message: truncate(problem), Retryable: false})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write(body)
}

// rangeFeatureCache and versionFeatureCache memoize compatibility checks that
// depend only on the manifest's Plugin API range or negotiated version, so a
// search does not repeat regex, split and atoi work on every round.
var (
	rangeFeatureCache   sync.Map // map[string]bool, keyed by range+"\x00"+feature
	versionFeatureCache sync.Map // map[string]bool, keyed by version+"\x00"+feature
)

func cachedStrictlySpeaksRange(r, feature string) bool {
	key := r + "\x00" + feature
	if speaks, ok := rangeFeatureCache.Load(key); ok {
		return speaks.(bool)
	}
	speaks := strictlySpeaksRange(r, feature)
	rangeFeatureCache.Store(key, speaks)
	return speaks
}

func cachedVersionSpeaks(version, feature string) bool {
	key := version + "\x00" + feature
	if speaks, ok := versionFeatureCache.Load(key); ok {
		return speaks.(bool)
	}
	speaks := resolveAPIFeatures(version).speaks(feature)
	versionFeatureCache.Store(key, speaks)
	return speaks
}

// searchResponse is a retrieval search response: candidate requests or the
// final ranking, never both, plus optional usage.
type searchResponse struct {
	Ranking  *rankingResponse   `json:"ranking,omitempty"`
	Requests []CandidateRequest `json:"requests,omitempty"`
	Usage    *Usage             `json:"usage,omitempty"`
}

type rankingResponse struct {
	Hits []RankedHit `json:"hits"`
}

// encodeSearch encodes an answer and checks it the way the core will: no
// requests in the last round, request and k limits, and a ranking of served
// candidates only, each once, at most limit.
func (p *Plugin) encodeSearch(req *SearchRequest, a *SearchAnswer) ([]byte, string) {
	rc := p.m.Retrieval
	if a == nil {
		return nil, "Search returned no answer; return Rank() for an empty ranking"
	}
	response := searchResponse{Usage: a.Usage}
	if len(a.Requests) > 0 {
		if req.Round >= min(rc.Limits.MaxRounds, 3) {
			return nil, fmt.Sprintf("round %d is the last one; answer a ranking", req.Round)
		}
		if len(a.Requests) > rc.Limits.MaxRequests {
			return nil, fmt.Sprintf("%d requests exceed max_requests %d", len(a.Requests), rc.Limits.MaxRequests)
		}
		for i, c := range a.Requests {
			if c.Primitive == PrimitiveProfile {
				declared := false
				if c.Profile != nil {
					for _, r := range p.m.Requires {
						for _, profile := range r.Profiles {
							declared = declared || c.Profile.Name == r.Plugin+"/"+profile
						}
					}
				}
				if !cachedVersionSpeaks(p.m.pluginAPI, "profile_candidates") || !declared {
					return nil, fmt.Sprintf("request %d: profile must be declared in requires and supported by this Plugin API", i)
				}
			}
			limit := c.K
			if c.Profile != nil {
				limit = c.Profile.Limit
			}
			if limit < 1 || limit > rc.Limits.MaxCandidates {
				return nil, fmt.Sprintf("request %d: k %d is outside 1..max_candidates %d", i, c.K, rc.Limits.MaxCandidates)
			}
			if c.K > 100 && !cachedStrictlySpeaksRange(p.m.Compatibility.PluginAPI, "deep_candidate_pools") {
				return nil, fmt.Sprintf("request %d: k above 100 requires a plugin_api range admitting only Plugin API %s or later", i, FeatureSince["deep_candidate_pools"])
			}
			if c.IncludeLead && !cachedStrictlySpeaksRange(p.m.Compatibility.PluginAPI, "rich_retrieval_candidates") {
				return nil, fmt.Sprintf("request %d: include_lead requires a plugin_api range admitting only Plugin API %s or later", i, FeatureSince["rich_retrieval_candidates"])
			}
			if problem := multimodalRequestProblem(p.m.Compatibility.PluginAPI, req, c); problem != "" {
				return nil, fmt.Sprintf("request %d: %s", i, problem)
			}
		}
		response.Requests = a.Requests
	} else {
		servedCount := 0
		for _, s := range req.Served {
			servedCount += len(s.Candidates)
		}
		served := make(map[string]bool, servedCount)
		for _, s := range req.Served {
			for _, c := range s.Candidates {
				served[c.SegmentID] = true
			}
		}
		if len(a.Ranking) > req.Limit {
			return nil, fmt.Sprintf("%d hits exceed the search's limit %d", len(a.Ranking), req.Limit)
		}
		seen := make(map[string]bool, len(a.Ranking))
		for i, h := range a.Ranking {
			if !served[h.SegmentID] || seen[h.SegmentID] {
				return nil, fmt.Sprintf("hit %d: segment %q was not served in this search, or is ranked twice", i, h.SegmentID)
			}
			seen[h.SegmentID] = true
		}
		hits := a.Ranking
		if hits == nil {
			hits = []RankedHit{}
		}
		response.Ranking = &rankingResponse{Hits: hits}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(response); err != nil {
		return nil, "the answer is not JSON-encodable: " + err.Error()
	}
	body := buf.Bytes()
	if len(body) > rc.Limits.MaxResponseBytes {
		return nil, fmt.Sprintf("the response is %d bytes; max_response_bytes is %d", len(body), rc.Limits.MaxResponseBytes)
	}
	if err := validate("plugins/v0/retrieval-search-response.schema.json", body); err != nil {
		return nil, "the answer does not match the response schema: " + err.Error()
	}
	return body, ""
}

// multimodalRequestProblem checks the Plugin API 0.23 fields of a candidate
// request the way the core does: only for a strictly 0.23 range, query_blob_id
// only for the search's image query Blob on a space encoding image queries,
// and modality filters inside the search's scope.
func multimodalRequestProblem(pluginAPI string, req *SearchRequest, c CandidateRequest) string {
	var modalities []string
	if c.Filter != nil {
		modalities = c.Filter.Modalities
	}
	if c.QueryBlobID == "" && len(modalities) == 0 {
		return ""
	}
	if !cachedStrictlySpeaksRange(pluginAPI, "multimodal_retrieval") {
		return fmt.Sprintf("query_blob_id and filter modalities require a plugin_api range admitting only Plugin API %s or later", FeatureSince["multimodal_retrieval"])
	}
	if c.QueryBlobID != "" {
		if c.Primitive != "near_vector" {
			return fmt.Sprintf("query_blob_id applies only to near_vector requests, not %q", c.Primitive)
		}
		if req.Query.Modality != "image" || c.QueryBlobID != req.Query.BlobID {
			return fmt.Sprintf("query Blob %q is not the search's query Blob", c.QueryBlobID)
		}
		image := false
		for _, s := range req.Spaces {
			image = image || s.ID == c.Space && slices.Contains(s.QueryModalities, "image")
		}
		if !image {
			return fmt.Sprintf("space %q encodes no image query", c.Space)
		}
	}
	for _, m := range modalities {
		if len(req.Scope.Modalities) > 0 && !slices.Contains(req.Scope.Modalities, m) {
			return fmt.Sprintf("modality %q is outside the search's scope %v", m, req.Scope.Modalities)
		}
	}
	return ""
}
