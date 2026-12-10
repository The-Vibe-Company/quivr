package plugins

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

// SearchRoute is the route of the retrieval Contribution.
const SearchRoute = "/v0/contributions/retrieval/search"

// DefaultProfile is the deployment alias used by searches that name no profile.
// A single plugin with a local default profile can supply it without a map.
const DefaultProfile = "default"

// Retrieval defaults and engine caps.
const (
	// MaxRetrievalRounds caps the rounds of one search, whatever the manifest
	// declares: the last round must answer a ranking.
	MaxRetrievalRounds               = 3
	DefaultMaxRetrievalRequests      = 4
	DefaultMaxRetrievalCandidates    = 50
	LegacyMaxRetrievalCandidates     = 100
	MaxRetrievalCandidates           = 400
	DefaultRetrievalMaxResponseBytes = 1 << 20
	EngineRetrievalMaxResponseBytes  = 4 << 20
)

// Candidate primitives, fields and fusions a retrieval plugin may request.
const (
	PrimitiveBM25       = "bm25"
	PrimitiveNearVector = "near_vector"
	PrimitiveHybrid     = "hybrid"
	PrimitiveProfile    = "profile"
	FieldSource         = "source"
	FieldLexical        = "lexical"
	FusionRelativeScore = "relative_score"
	FusionRanked        = "ranked"
	GroupByRecord       = "record"
)

// Issue codes for retrieval answers.
const (
	CodeUnservedCandidate  = "unserved_candidate"
	CodeDuplicateHit       = "duplicate_hit"
	CodeTooManyHits        = "too_many_hits"
	CodeTooManyRounds      = "too_many_rounds"
	CodeTooManyRequests    = "too_many_requests"
	CodeCandidateLimit     = "candidate_limit"
	CodeUnknownSpace       = "unknown_space"
	CodeFilterOutsideScope = "filter_outside_scope"
	CodeOverBudget         = "over_budget"
	CodeUnknownQueryBlob   = "unknown_query_blob"
)

// Retrieval answers searches in rounds: each round asks the core for
// candidates or returns the final ranking among served candidates.
type Retrieval struct {
	Profiles map[string]RetrievalProfile `json:"profiles"`
	Limits   RetrievalLimits             `json:"limits"`
}

// RetrievalProfile is one declared search profile and its budgets.
type RetrievalProfile struct {
	Description  string  `json:"description,omitempty"`
	MaxLatencyMS int     `json:"max_latency_ms"`
	MaxCostCents float64 `json:"max_cost_cents"`
}

// Objective is the profile's latency objective, max_latency_ms: a search
// that takes longer still answers, and is reported as over its objective.
func (p RetrievalProfile) Objective() time.Duration {
	return time.Duration(p.MaxLatencyMS) * time.Millisecond
}

// RetrievalDeadlineCap keeps every search bound (including any profile fallback)
// under the api's 30 s HTTP write timeout, so the response always reaches the client.
const RetrievalDeadlineCap = 25 * time.Second

// Deadline is the hard bound of one search under the profile: RetrievalDeadlineCap
// (25 s), keeping every search under the api's 30 s HTTP write timeout without
// failing healthy searches under transient storage or cold-cache load. The
// profile's Objective() (max_latency_ms) remains the latency SLO reported in
// observability.
func (p RetrievalProfile) Deadline() time.Duration {
	return RetrievalDeadlineCap
}

// RetrievalLimits bound one search.
type RetrievalLimits struct {
	MaxRounds        int `json:"max_rounds"`
	MaxRequests      int `json:"max_requests"`
	MaxCandidates    int `json:"max_candidates"`
	MaxResponseBytes int `json:"max_response_bytes"`
}

// ProfileNames lists the declared profiles, default first, then by name.
func (r *Retrieval) ProfileNames() []string {
	if r == nil {
		return nil
	}
	names := make([]string, 0, len(r.Profiles))
	for name := range r.Profiles {
		if name != DefaultProfile {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if _, ok := r.Profiles[DefaultProfile]; ok {
		names = append([]string{DefaultProfile}, names...)
	}
	return names
}

func retrievalOf(m *Manifest) *Retrieval {
	if m == nil {
		return nil
	}
	return m.Contributions.Retrieval
}

// RetrievalMaxResponseBytes is the declared max_response_bytes of the
// retrieval Contribution, capped by EngineRetrievalMaxResponseBytes.
func RetrievalMaxResponseBytes(m *Manifest) int {
	limit := DefaultRetrievalMaxResponseBytes
	if r := retrievalOf(m); r != nil && r.Limits.MaxResponseBytes > 0 {
		limit = r.Limits.MaxResponseBytes
	}
	return min(limit, EngineRetrievalMaxResponseBytes)
}

// RetrievalMaxRounds is the declared max_rounds, capped by MaxRetrievalRounds.
func RetrievalMaxRounds(m *Manifest) int {
	rounds := MaxRetrievalRounds
	if r := retrievalOf(m); r != nil && r.Limits.MaxRounds > 0 {
		rounds = r.Limits.MaxRounds
	}
	return min(rounds, MaxRetrievalRounds)
}

func retrievalMaxRequests(m *Manifest) int {
	if r := retrievalOf(m); r != nil && r.Limits.MaxRequests > 0 {
		return r.Limits.MaxRequests
	}
	return DefaultMaxRetrievalRequests
}

func retrievalMaxCandidates(m *Manifest) int {
	if r := retrievalOf(m); r != nil && r.Limits.MaxCandidates > 0 {
		return r.Limits.MaxCandidates
	}
	return DefaultMaxRetrievalCandidates
}

// CandidateRequest is one request for candidates.
type CandidateRequest struct {
	Primitive   string    `json:"primitive"`
	QueryText   string    `json:"query_text,omitempty"`
	Vector      []float64 `json:"vector,omitempty"`
	QueryBlobID string    `json:"query_blob_id,omitempty"`
	Space       string    `json:"space,omitempty"`
	Field       string    `json:"field,omitempty"`
	Alpha       *float64  `json:"alpha,omitempty"`
	Fusion      string    `json:"fusion,omitempty"`
	// KeywordMatch is an opt-in bm25/hybrid token operator (Plugin API 0.24).
	KeywordMatch *KeywordMatch      `json:"keyword_match,omitempty"`
	K            int                `json:"k,omitempty"`
	Profile      *ProfileCandidates `json:"profile,omitempty"`
	Filter       *CandidateFilter   `json:"filter,omitempty"`
	GroupBy      string             `json:"group_by,omitempty"`
	IncludeLead  bool               `json:"include_lead,omitempty"`
	// Thumbnails asks the core to attach the stored thumbnail bytes of at most
	// this many image candidates of the request, best first (Plugin API 0.24).
	// Zero, the default, attaches none.
	Thumbnails int `json:"thumbnails,omitempty"`
}

// Candidate thumbnail bounds (Plugin API 0.24): a request attaches at most
// MaxCandidateThumbnails thumbnails, each at most MaxCandidateThumbnailBytes.
const (
	MaxCandidateThumbnails     = 30
	MaxCandidateThumbnailBytes = 256 << 10
)

// CandidateThumbnail is the stored thumbnail of an image candidate: an
// immutable, content-addressed derivative (a JPEG of at most 512 px).
type CandidateThumbnail struct {
	MediaType string `json:"media_type"`
	Data      []byte `json:"data"`
}

// ProfileCandidates asks the engine to run a declared full profile name.
type ProfileCandidates struct {
	Name  string `json:"name"`
	Query string `json:"query,omitempty"`
	Mode  string `json:"mode,omitempty"`
	Limit int    `json:"limit"`
}

func (c CandidateRequest) Limit() int {
	if c.Profile != nil {
		return c.Profile.Limit
	}
	return c.K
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

// KeywordMatch tightens how a bm25 or hybrid request combines query tokens:
// Operator "and" requires every token; "or" with MinimumOrTokensMatch
// requires at least that many in one keyword property.
type KeywordMatch struct {
	Operator             string `json:"operator"`
	MinimumOrTokensMatch int    `json:"minimum_or_tokens_match,omitempty"`
}

// EffectiveField is the request's field, source by default.
func (c CandidateRequest) EffectiveField() string {
	if c.Field == "" {
		return FieldSource
	}
	return c.Field
}

// EffectiveAlpha is the hybrid weight of the vector side, 0.5 by default.
func (c CandidateRequest) EffectiveAlpha() float64 {
	if c.Alpha == nil {
		return 0.5
	}
	return *c.Alpha
}

// EffectiveFusion is the hybrid fusion, relative_score by default.
func (c CandidateRequest) EffectiveFusion() string {
	if c.Fusion == "" {
		return FusionRelativeScore
	}
	return c.Fusion
}

// commonMetadataPersons is the common metadata key Plugin API 0.25 added
// (depicted_persons).
const commonMetadataPersons = "persons"

// CandidateCommonMetadata returns the stored common metadata object a retrieval
// plugin may receive on a candidate. The receiver must come from
// Manifest.StrictAPI so a range admitting versions before 0.25 strips persons
// even when the negotiated version supports them. An object left empty is
// omitted. Metadata that is not a JSON object passes through unchanged.
func (a API) CandidateCommonMetadata(raw json.RawMessage) json.RawMessage {
	// Without "persons" or an escape sequence the object cannot hold that key.
	if len(raw) == 0 || (!bytes.Contains(raw, []byte(commonMetadataPersons)) && bytes.IndexByte(raw, '\\') < 0) ||
		a.Speaks(FeatureDepictedPersons) {
		return raw
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return raw
	}
	if _, ok := fields[commonMetadataPersons]; !ok {
		return raw
	}
	delete(fields, commonMetadataPersons)
	if len(fields) == 0 {
		return nil
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

// Candidate is one served candidate: an authorized, current segment.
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
	CommonMetadata  json.RawMessage    `json:"common_metadata,omitempty"`
	PassageOrdinal  *int               `json:"passage_ordinal,omitempty"`
	TotalPassages   int                `json:"total_passages,omitempty"`
	LeadPassage     string             `json:"lead_passage,omitempty"`
	// Thumbnail is set only for an image candidate of a request that asked
	// for thumbnails (Plugin API 0.24).
	Thumbnail *CandidateThumbnail `json:"thumbnail,omitempty"`
}

// CandidateTemporal locates a passage on its media timeline.
type CandidateTemporal struct {
	Unit    string `json:"unit"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
}

// servedCache memoizes the canonical json.Marshal bytes of an immutable
// ServedRequest produced by RetrievalSession.Serve so later rounds do not
// re-encode earlier rounds' candidate transcripts.
type servedCache struct {
	once sync.Once
	raw  []byte
	err  error
}

// ServedRequest is a candidate request of an earlier round with what the core
// served for it.
type ServedRequest struct {
	Round        int              `json:"round"`
	RequestIndex int              `json:"request_index"`
	Request      CandidateRequest `json:"request"`
	Candidates   []Candidate      `json:"candidates"`

	encoded *servedCache
}

// MarshalCachedJSON returns the canonical json.Marshal encoding of s. When s
// was produced by RetrievalSession.Serve, the serialized bytes are cached once
// and reused across subsequent rounds. Callers must treat the returned slice
// as read-only.
func (s ServedRequest) MarshalCachedJSON() ([]byte, error) {
	if s.encoded == nil {
		return marshalServedRequest(s)
	}
	s.encoded.once.Do(func() {
		s.encoded.raw, s.encoded.err = marshalServedRequest(s)
	})
	return s.encoded.raw, s.encoded.err
}

const jsonHex = "0123456789abcdef"

// marshalServedRequest encodes s into bytes identical to json.Marshal(s) using
// a single pre-sized buffer without per-candidate reflection overhead.
func marshalServedRequest(s ServedRequest) ([]byte, error) {
	reqBytes, err := json.Marshal(s.Request)
	if err != nil {
		return nil, err
	}
	est := 64 + len(reqBytes)
	for i := range s.Candidates {
		c := &s.Candidates[i]
		est += 224 + len(c.SegmentID) + len(c.RecordID) + len(c.VersionID) + len(c.PartKey) +
			len(c.Text) + len(c.PassageText) + len(c.Title) + len(c.Explanation) +
			len(c.CommonMetadata) + len(c.LeadPassage)
		if c.Thumbnail != nil {
			est += 64 + len(c.Thumbnail.MediaType) + base64.StdEncoding.EncodedLen(len(c.Thumbnail.Data))
		}
	}
	dst := make([]byte, 0, est)
	dst = append(dst, `{"round":`...)
	dst = strconv.AppendInt(dst, int64(s.Round), 10)
	dst = append(dst, `,"request_index":`...)
	dst = strconv.AppendInt(dst, int64(s.RequestIndex), 10)
	dst = append(dst, `,"request":`...)
	dst = append(dst, reqBytes...)
	dst = append(dst, `,"candidates":`...)
	if s.Candidates == nil {
		dst = append(dst, "null}"...)
		return dst, nil
	}
	dst = append(dst, '[')
	var compactBuf, htmlBuf bytes.Buffer
	for i := range s.Candidates {
		if i > 0 {
			dst = append(dst, ',')
		}
		var ok bool
		dst, ok = appendCandidateJSON(dst, &s.Candidates[i], &compactBuf, &htmlBuf)
		if !ok {
			return json.Marshal(s)
		}
	}
	dst = append(dst, "]}"...)
	return dst, nil
}

func appendCandidateJSON(dst []byte, c *Candidate, compactBuf, htmlBuf *bytes.Buffer) ([]byte, bool) {
	dst = append(dst, `{"segment_id":`...)
	dst = appendJSONString(dst, c.SegmentID)
	dst = append(dst, `,"record_id":`...)
	dst = appendJSONString(dst, c.RecordID)
	dst = append(dst, `,"version_id":`...)
	dst = appendJSONString(dst, c.VersionID)
	dst = append(dst, `,"part_key":`...)
	dst = appendJSONString(dst, c.PartKey)
	dst = append(dst, `,"text":`...)
	dst = appendJSONString(dst, c.Text)
	dst = append(dst, `,"start":`...)
	dst = strconv.AppendInt(dst, int64(c.Start), 10)
	dst = append(dst, `,"end":`...)
	dst = strconv.AppendInt(dst, int64(c.End), 10)
	if c.PassageText != "" {
		dst = append(dst, `,"passage_text":`...)
		dst = appendJSONString(dst, c.PassageText)
	}
	if len(c.SourceRanges) > 0 {
		dst = append(dst, `,"source_ranges":[`...)
		for i, sr := range c.SourceRanges {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = append(dst, `{"part_key":`...)
			dst = appendJSONString(dst, sr.PartKey)
			dst = append(dst, `,"start":`...)
			dst = strconv.AppendInt(dst, int64(sr.Start), 10)
			dst = append(dst, `,"end":`...)
			dst = strconv.AppendInt(dst, int64(sr.End), 10)
			dst = append(dst, '}')
		}
		dst = append(dst, ']')
	}
	if c.SourceSeparator != "" {
		dst = append(dst, `,"source_separator":`...)
		dst = appendJSONString(dst, c.SourceSeparator)
	}
	if c.Region != nil {
		raw, err := json.Marshal(c.Region)
		if err != nil {
			return nil, false
		}
		dst = append(dst, `,"region":`...)
		dst = append(dst, raw...)
	}
	if c.Modality != "" {
		dst = append(dst, `,"modality":`...)
		dst = appendJSONString(dst, c.Modality)
	}
	if c.Temporal != nil {
		raw, err := json.Marshal(c.Temporal)
		if err != nil {
			return nil, false
		}
		dst = append(dst, `,"temporal":`...)
		dst = append(dst, raw...)
	}
	dst = append(dst, `,"score":`...)
	var ok bool
	dst, ok = appendJSONFloat(dst, c.Score)
	if !ok {
		return nil, false
	}
	if c.Explanation != "" {
		dst = append(dst, `,"explanation":`...)
		dst = appendJSONString(dst, c.Explanation)
	}
	if c.Title != "" {
		dst = append(dst, `,"title":`...)
		dst = appendJSONString(dst, c.Title)
	}
	if len(c.CommonMetadata) > 0 {
		compactBuf.Reset()
		if err := json.Compact(compactBuf, c.CommonMetadata); err != nil {
			return nil, false
		}
		raw := compactBuf.Bytes()
		dst = append(dst, `,"common_metadata":`...)
		if needsJSONHTMLEscape(raw) {
			htmlBuf.Reset()
			json.HTMLEscape(htmlBuf, raw)
			dst = append(dst, htmlBuf.Bytes()...)
		} else {
			dst = append(dst, raw...)
		}
	}
	if c.PassageOrdinal != nil {
		dst = append(dst, `,"passage_ordinal":`...)
		dst = strconv.AppendInt(dst, int64(*c.PassageOrdinal), 10)
	}
	if c.TotalPassages != 0 {
		dst = append(dst, `,"total_passages":`...)
		dst = strconv.AppendInt(dst, int64(c.TotalPassages), 10)
	}
	if c.LeadPassage != "" {
		dst = append(dst, `,"lead_passage":`...)
		dst = appendJSONString(dst, c.LeadPassage)
	}
	if c.Thumbnail != nil {
		dst = append(dst, `,"thumbnail":{"media_type":`...)
		dst = appendJSONString(dst, c.Thumbnail.MediaType)
		if c.Thumbnail.Data == nil {
			dst = append(dst, `,"data":null}`...)
		} else {
			dst = append(dst, `,"data":"`...)
			dst = base64.StdEncoding.AppendEncode(dst, c.Thumbnail.Data)
			dst = append(dst, `"}`...)
		}
	}
	dst = append(dst, '}')
	return dst, true
}

var jsonSafeSet = func() [256]bool {
	var t [256]bool
	for i := 0x20; i < utf8.RuneSelf; i++ {
		if i != '\\' && i != '"' && i != '<' && i != '>' && i != '&' {
			t[i] = true
		}
	}
	return t
}()

func needsJSONHTMLEscape(b []byte) bool {
	for _, c := range b {
		if c == '<' || c == '>' || c == '&' || c == 0xe2 {
			return true
		}
	}
	return false
}

func appendJSONFloat(dst []byte, f float64) ([]byte, bool) {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return nil, false
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtByte = 'e'
	}
	start := len(dst)
	dst = strconv.AppendFloat(dst, f, fmtByte, -1, 64)
	if fmtByte == 'e' {
		n := len(dst)
		if n-start >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst, true
}

func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		// Fast path: scan safe ASCII bytes with a single table lookup per byte.
		for i < len(s) && jsonSafeSet[s[i]] {
			i++
		}
		if i >= len(s) {
			break
		}
		b := s[i]
		if b < utf8.RuneSelf {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', jsonHex[b>>4], jsonHex[b&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = utf8.AppendRune(dst, utf8.RuneError)
			i++
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\u202`...)
			dst = append(dst, jsonHex[r&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}

// SpaceOwner is the owner of a search space: the engine or a plugin.
type SpaceOwner struct {
	Kind          string `json:"kind"`
	PluginID      string `json:"plugin_id,omitempty"`
	PluginVersion string `json:"plugin_version,omitempty"`
}

// SpaceCoverage counts current segments with a vector in a space.
type SpaceCoverage struct {
	Segments int64  `json:"segments"`
	Total    int64  `json:"total"`
	Unknown  bool   `json:"unknown,omitempty"`
	AgeMS    *int64 `json:"age_ms,omitempty"`
}

// SearchSpace is a vector space a search may name.
type SearchSpace struct {
	ID              string        `json:"id"`
	Owner           SpaceOwner    `json:"owner"`
	Model           string        `json:"model"`
	Dimensions      int           `json:"dimensions"`
	Metric          string        `json:"metric"`
	Indexes         []string      `json:"indexes"`
	QueryModalities []string      `json:"query_modalities"`
	Role            string        `json:"role"`
	Coverage        SpaceCoverage `json:"coverage"`
}

// SearchQuery is the client's query and mode. Since Plugin API 0.23 an
// image query has Modality image and the verified query Blob's BlobID, which
// a near_vector request names as query_blob_id; Text is then empty.
type SearchQuery struct {
	Text     string `json:"text,omitempty"`
	Mode     string `json:"mode"`
	Modality string `json:"modality,omitempty"`
	BlobID   string `json:"blob_id,omitempty"`
}

// SearchScope is what every candidate stays within.
type SearchScope struct {
	CorpusIDs        []string `json:"corpus_ids"`
	SourceNamespaces []string `json:"source_namespaces,omitempty"`
	// Modalities, when present, keeps every candidate to these segment
	// modalities (Plugin API 0.23).
	Modalities []string `json:"modalities,omitempty"`
}

// SearchRequest is one round of one search.
type SearchRequest struct {
	InvocationID   string          `json:"invocation_id"`
	Contribution   string          `json:"contribution"`
	OrganizationID string          `json:"organization_id"`
	Configuration  json.RawMessage `json:"configuration"`
	Profile        string          `json:"profile"`
	Round          int             `json:"round"`
	Query          SearchQuery     `json:"query"`
	Limit          int             `json:"limit"`
	Scope          SearchScope     `json:"scope"`
	Spaces         []SearchSpace   `json:"spaces"`
	Served         []ServedRequest `json:"served"`
	Budget         *SearchBudget   `json:"budget,omitempty"`
}

// SearchBudget bounds the remaining work of this profile and its dependencies.
type SearchBudget struct {
	RemainingTimeMS    int     `json:"remaining_time_ms"`
	RemainingCostCents float64 `json:"remaining_cost_cents"`
}

// RankedHit is one hit of a ranking.
type RankedHit struct {
	SegmentID   string  `json:"segment_id"`
	Score       float64 `json:"score"`
	Explanation string  `json:"explanation,omitempty"`
}

// SearchUsage is what a round, or a whole search, reports it spent.
type SearchUsage struct {
	PaidCalls int     `json:"paid_calls,omitempty"`
	CostCents float64 `json:"cost_cents,omitempty"`
}

// SearchRanking is the final answer of a search.
type SearchRanking struct {
	Hits []RankedHit `json:"hits"`
}

// SearchAnswer is a decoded answer: requests or a ranking.
type SearchAnswer struct {
	Requests []CandidateRequest `json:"requests,omitempty"`
	Ranking  *SearchRanking     `json:"ranking,omitempty"`
	Usage    *SearchUsage       `json:"usage,omitempty"`
}

// CheckSearchOutput judges a 200 search answer exactly as the engine does:
// the response bound, the schema, then the rules of the round. Requests: not
// in the last round, at most max_requests, k at most max_candidates, spaces
// the request offered, vectors with the space's dimensions, filters inside
// the scope. A ranking: at most limit hits, each a candidate served in an
// earlier round of this search, each once.
func CheckSearchOutput(raw []byte, request SearchRequest, m *Manifest) []Issue {
	_, issues := judgeSearchOutput(raw, request, m, nil)
	return issues
}

// judgeSearchOutput is CheckSearchOutput returning the decoded answer too, so
// RetrievalSession.Judge parses the body once. A ranking answer that the
// strict single-pass decoder accepts is, by construction, schema-valid and
// decodes exactly as json.Unmarshal would; any other body takes the reference
// path (schema validation, then json.Unmarshal), so every Issue is unchanged.
// session, when set, supplies its O(1) index of served segments.
func judgeSearchOutput(raw []byte, request SearchRequest, m *Manifest, session *RetrievalSession) (SearchAnswer, []Issue) {
	if limit := RetrievalMaxResponseBytes(m); len(raw) > limit {
		return SearchAnswer{}, []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; the limit is %d (declared max_response_bytes, capped by the engine at %d)", len(raw), limit, EngineRetrievalMaxResponseBytes)}}
	}
	answer, ok := decodeStrictRanking(raw)
	if !ok {
		if issues := ValidateDocument("retrieval-search-response.schema.json", raw); len(issues) > 0 {
			return SearchAnswer{}, issues
		}
		var err error
		if answer, err = DecodeSearch(raw); err != nil {
			return SearchAnswer{}, []Issue{{Code: CodeSchema, Message: err.Error()}}
		}
	}
	var issues []Issue
	if answer.Ranking != nil {
		var index map[string]servedRef
		if session != nil {
			index = session.servedIndex()
		}
		issues = rankingIssues(answer.Ranking.Hits, request, index)
	} else {
		issues = requestIssues(answer.Requests, request, m)
	}
	return answer, issues
}

// Bounds of retrieval-search-response.schema.json the strict decoder enforces.
const (
	maxRankedHits             = 50
	maxRankedHitExplanationCP = 1024
)

// decodeStrictRanking decodes, in one pass, a ranking answer of the exact
// shape retrieval-search-response.schema.json admits: an object holding
// "ranking" ({"hits": [...]}, at most 50 hits of segment_id, score and an
// optional explanation) and an optional "usage" (paid_calls, cost_cents).
// It reports ok only when the body is valid against the schema and the
// returned answer equals what DecodeSearch returns. Anything else (requests,
// unknown or duplicate keys, wrong types, out-of-range values, numbers that
// need care, invalid UTF-8, trailing bytes) yields ok false, and the caller
// takes the reference path so its Issues stay byte-identical.
func decodeStrictRanking(raw []byte) (SearchAnswer, bool) {
	d := strictDecoder{b: raw}
	var answer SearchAnswer
	if !d.consume('{') {
		return answer, false
	}
	var seenRanking, seenUsage bool
	ok := d.object(func(key []byte) bool {
		switch string(key) {
		case "ranking":
			if seenRanking {
				return false
			}
			seenRanking = true
			hits, ok := d.hits()
			if !ok {
				return false
			}
			answer.Ranking = &SearchRanking{Hits: hits}
			return true
		case "usage":
			if seenUsage {
				return false
			}
			seenUsage = true
			usage, ok := d.usage()
			if !ok {
				return false
			}
			answer.Usage = usage
			return true
		}
		return false
	})
	if !ok || !seenRanking {
		return SearchAnswer{}, false
	}
	d.ws()
	if d.i != len(d.b) {
		return SearchAnswer{}, false
	}
	return answer, true
}

// strictDecoder scans the narrow JSON grammar decodeStrictRanking accepts.
type strictDecoder struct {
	b []byte
	i int
}

func (d *strictDecoder) ws() {
	for d.i < len(d.b) {
		switch d.b[d.i] {
		case ' ', '\t', '\n', '\r':
			d.i++
		default:
			return
		}
	}
}

// consume skips whitespace and then the byte c.
func (d *strictDecoder) consume(c byte) bool {
	d.ws()
	if d.i < len(d.b) && d.b[d.i] == c {
		d.i++
		return true
	}
	return false
}

// object reads the members of an object whose '{' was consumed, calling
// member with each key positioned before its value.
func (d *strictDecoder) object(member func(key []byte) bool) bool {
	if d.consume('}') {
		return true
	}
	for {
		key, ok := d.key()
		if !ok || !d.consume(':') || !member(key) {
			return false
		}
		if d.consume(',') {
			continue
		}
		return d.consume('}')
	}
}

// key reads an object key made of plain ASCII without escapes: every key the
// schema admits is one, and anything else falls back.
func (d *strictDecoder) key() ([]byte, bool) {
	if !d.consume('"') {
		return nil, false
	}
	start := d.i
	for d.i < len(d.b) {
		c := d.b[d.i]
		switch {
		case c == '"':
			d.i++
			return d.b[start : d.i-1], true
		case c < 0x20 || c == '\\' || c >= utf8.RuneSelf:
			return nil, false
		}
		d.i++
	}
	return nil, false
}

// str reads a string value exactly as encoding/json decodes it. Escaped
// strings are decoded by encoding/json itself; invalid UTF-8, which it would
// silently replace, falls back.
func (d *strictDecoder) str() (string, bool) {
	if !d.consume('"') {
		return "", false
	}
	start := d.i
	escaped, ascii := false, true
	for d.i < len(d.b) {
		c := d.b[d.i]
		switch {
		case c == '"':
			d.i++
			body := d.b[start : d.i-1]
			if escaped {
				var s string
				if json.Unmarshal(d.b[start-1:d.i], &s) != nil {
					return "", false
				}
				return s, true
			}
			if !ascii && !utf8.Valid(body) {
				return "", false
			}
			return string(body), true
		case c < 0x20:
			return "", false
		case c == '\\':
			escaped = true
			d.i++ // the escaped byte cannot end the string
		case c >= utf8.RuneSelf:
			ascii = false
		}
		d.i++
	}
	return "", false
}

// number reads a JSON number token, reporting whether it has a sign, a
// fraction or an exponent.
func (d *strictDecoder) number() (tok []byte, plainDigits bool, ok bool) {
	d.ws()
	start := d.i
	b := d.b
	plainDigits = true
	if d.i < len(b) && b[d.i] == '-' {
		plainDigits = false
		d.i++
	}
	switch {
	case d.i < len(b) && b[d.i] == '0':
		d.i++
	case d.i < len(b) && b[d.i] >= '1' && b[d.i] <= '9':
		for d.i < len(b) && b[d.i] >= '0' && b[d.i] <= '9' {
			d.i++
		}
	default:
		return nil, false, false
	}
	if d.i < len(b) && b[d.i] == '.' {
		plainDigits = false
		d.i++
		if d.i >= len(b) || b[d.i] < '0' || b[d.i] > '9' {
			return nil, false, false
		}
		for d.i < len(b) && b[d.i] >= '0' && b[d.i] <= '9' {
			d.i++
		}
	}
	if d.i < len(b) && (b[d.i] == 'e' || b[d.i] == 'E') {
		plainDigits = false
		d.i++
		if d.i < len(b) && (b[d.i] == '+' || b[d.i] == '-') {
			d.i++
		}
		if d.i >= len(b) || b[d.i] < '0' || b[d.i] > '9' {
			return nil, false, false
		}
		for d.i < len(b) && b[d.i] >= '0' && b[d.i] <= '9' {
			d.i++
		}
	}
	return b[start:d.i], plainDigits, true
}

// float reads any JSON number that fits a float64, as encoding/json does.
func (d *strictDecoder) float() (float64, []byte, bool) {
	tok, _, ok := d.number()
	if !ok {
		return 0, nil, false
	}
	f, err := strconv.ParseFloat(string(tok), 64)
	return f, tok, err == nil
}

// hits reads {"hits": [...]}, the ranking object.
func (d *strictDecoder) hits() ([]RankedHit, bool) {
	if !d.consume('{') {
		return nil, false
	}
	var hits []RankedHit
	ok := d.object(func(key []byte) bool {
		if string(key) != "hits" || hits != nil || !d.consume('[') {
			return false
		}
		hits = make([]RankedHit, 0, 16)
		if d.consume(']') {
			return true
		}
		for {
			if len(hits) == maxRankedHits {
				return false
			}
			hit, ok := d.hit()
			if !ok {
				return false
			}
			hits = append(hits, hit)
			if d.consume(',') {
				continue
			}
			return d.consume(']')
		}
	})
	if !ok || hits == nil {
		return nil, false
	}
	return hits, true
}

// hit reads one ranked hit.
func (d *strictDecoder) hit() (RankedHit, bool) {
	var hit RankedHit
	if !d.consume('{') {
		return hit, false
	}
	var seenID, seenScore, seenExplanation bool
	ok := d.object(func(key []byte) bool {
		var ok bool
		switch string(key) {
		case "segment_id":
			if seenID {
				return false
			}
			seenID = true
			hit.SegmentID, ok = d.str()
			return ok && hit.SegmentID != ""
		case "score":
			if seenScore {
				return false
			}
			seenScore = true
			hit.Score, _, ok = d.float()
			return ok
		case "explanation":
			if seenExplanation {
				return false
			}
			seenExplanation = true
			hit.Explanation, ok = d.str()
			if !ok || hit.Explanation == "" {
				return false
			}
			return len(hit.Explanation) <= maxRankedHitExplanationCP || utf8.RuneCountInString(hit.Explanation) <= maxRankedHitExplanationCP
		}
		return false
	})
	return hit, ok && seenID && seenScore
}

// usage reads the optional usage object; only plain non-negative values are
// taken, every other spelling falls back.
func (d *strictDecoder) usage() (*SearchUsage, bool) {
	if !d.consume('{') {
		return nil, false
	}
	usage := &SearchUsage{}
	var seenCalls, seenCost bool
	ok := d.object(func(key []byte) bool {
		switch string(key) {
		case "paid_calls":
			if seenCalls {
				return false
			}
			seenCalls = true
			tok, plain, ok := d.number()
			if !ok || !plain {
				return false
			}
			n, err := strconv.ParseInt(string(tok), 10, strconv.IntSize)
			usage.PaidCalls = int(n)
			return err == nil
		case "cost_cents":
			if seenCost {
				return false
			}
			seenCost = true
			f, tok, ok := d.float()
			usage.CostCents = f
			return ok && tok[0] != '-'
		}
		return false
	})
	return usage, ok
}

func requestIssues(requests []CandidateRequest, request SearchRequest, m *Manifest) []Issue {
	var issues []Issue
	if rounds := RetrievalMaxRounds(m); request.Round >= rounds {
		issues = append(issues, Issue{Code: CodeTooManyRounds, Path: "/requests",
			Message: fmt.Sprintf("round %d of at most %d asks for more candidates; the last round must answer a ranking", request.Round, rounds)})
	}
	if limit := retrievalMaxRequests(m); len(requests) > limit {
		issues = append(issues, Issue{Code: CodeTooManyRequests, Path: "/requests",
			Message: fmt.Sprintf("%d candidate requests; the manifest declares at most %d per round (limits.max_requests)", len(requests), limit)})
	}
	// The offered spaces are indexed only once a request names one.
	var spaces map[string]SearchSpace
	var ids []string
	maxK := retrievalMaxCandidates(m)
	for i, c := range requests {
		// path formats "/requests/<i><suffix>" only when an issue occurs.
		path := func(suffix string) string { return "/requests/" + strconv.Itoa(i) + suffix }
		if c.Limit() > maxK {
			issues = append(issues, Issue{Code: CodeCandidateLimit, Path: path("/k"),
				Message: fmt.Sprintf("limit is %d; the manifest declares at most %d candidates per request (limits.max_candidates)", c.Limit(), maxK)})
		} else if c.K > LegacyMaxRetrievalCandidates {
			if !m.SupportsDeepCandidatePools() {
				issues = append(issues, Issue{Code: CodeCandidateLimit, Path: path("/k"),
					Message: fmt.Sprintf("k above %d requires a plugin_api range admitting only Plugin API %s or later", LegacyMaxRetrievalCandidates, FeatureSince(FeatureDeepCandidatePools))})
			}
		}
		if (c.QueryBlobID != "" || c.Filter != nil && len(c.Filter.Modalities) > 0) && !m.SupportsMultimodalRetrieval() {
			field := "query_blob_id"
			if c.QueryBlobID == "" {
				field = "filter/modalities"
			}
			issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path("/") + field,
				Message: fmt.Sprintf("%s requires a plugin_api range admitting only Plugin API %s or later", field, FeatureSince(FeatureMultimodalRetrieval))})
		}
		if c.Filter != nil && (len(c.Filter.RegionLabels) > 0 || len(c.Filter.ExcludeRegionLabels) > 0) && !m.SupportsRegionFilters() {
			issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path("/filter"),
				Message: fmt.Sprintf("region_labels and exclude_region_labels require a plugin_api range admitting only Plugin API %s or later", FeatureSince(FeatureRegionFilters))})
		}
		if c.Filter != nil && slices.Contains(c.Filter.RegionLabels, "") && !m.strictlySpeaks(FeatureUnlabeledRegionFilter) {
			issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path("/filter/region_labels"),
				Message: fmt.Sprintf("an empty region label requires a plugin_api range admitting only Plugin API %s or later", FeatureSince(FeatureUnlabeledRegionFilter))})
		}
		if c.KeywordMatch != nil && !m.SupportsKeywordMatch() {
			issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path("/keyword_match"),
				Message: fmt.Sprintf("keyword_match requires a plugin_api range admitting only Plugin API %s or later", FeatureSince(FeatureKeywordMatch))})
		}
		if c.QueryBlobID != "" && (request.Query.Modality != QueryModalityImage || c.QueryBlobID != request.Query.BlobID) {
			issues = append(issues, Issue{Code: CodeUnknownQueryBlob, Path: path("/query_blob_id"),
				Message: fmt.Sprintf("query Blob %q is not the search's query Blob; a request may only rank by the Blob the caller searched with", c.QueryBlobID)})
		}
		if c.IncludeLead && !m.SupportsRichRetrievalCandidates() {
			issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path("/include_lead"),
				Message: fmt.Sprintf("include_lead requires a plugin_api range admitting only Plugin API %s or later", FeatureSince(FeatureRichRetrievalCandidates))})
		}
		if c.Thumbnails != 0 {
			switch {
			case !m.SupportsCandidateThumbnails():
				issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path("/thumbnails"),
					Message: fmt.Sprintf("thumbnails requires a plugin_api range admitting only Plugin API %s or later", FeatureSince(FeatureCandidateThumbnails))})
			case c.Thumbnails < 0 || c.Thumbnails > MaxCandidateThumbnails:
				issues = append(issues, Issue{Code: CodeCandidateLimit, Path: path("/thumbnails"),
					Message: fmt.Sprintf("thumbnails is %d; a request attaches 0 to %d thumbnails", c.Thumbnails, MaxCandidateThumbnails)})
			}
		}
		if c.Primitive == PrimitiveProfile {
			r, _ := ParseRange(m.Compatibility.PluginAPI)
			_, admitted := admitsFeature(r, FeatureProfileCandidates)
			if !admitted || c.Profile == nil || !m.RequiresProfile(c.Profile.Name) {
				issues = append(issues, Issue{Code: CodePluginDependency, Path: path("/profile"), Message: "profile candidates require the profile-candidates feature and a full profile name declared in requires"})
			}
			if c.Profile != nil && c.Profile.Mode != "" {
				if _, admitted := admitsFeature(r, FeatureProfileCandidateMode); !admitted {
					issues = append(issues, Issue{Code: CodePluginDependency, Path: path("/profile/mode"), Message: "profile mode requires the profile-candidate-mode feature"})
				}
			}
		}
		if c.Primitive != PrimitiveBM25 && c.Primitive != PrimitiveProfile {
			if spaces == nil {
				spaces = make(map[string]SearchSpace, len(request.Spaces))
				ids = make([]string, 0, len(request.Spaces))
				for _, s := range request.Spaces {
					spaces[s.ID] = s
					ids = append(ids, s.ID)
				}
			}
			space, known := spaces[c.Space]
			switch {
			case !known:
				issues = append(issues, Issue{Code: CodeUnknownSpace, Path: path("/space"),
					Message: fmt.Sprintf("space %q is not one of the spaces this search offers (%v)", c.Space, ids)})
			case c.Vector != nil && len(c.Vector) != space.Dimensions:
				issues = append(issues, Issue{Code: CodeDimensionMismatch, Path: path("/vector"),
					Message: fmt.Sprintf("%d numbers; space %q has %d dimensions", len(c.Vector), c.Space, space.Dimensions)})
			case c.QueryBlobID != "" && !slices.Contains(space.QueryModalities, QueryModalityImage):
				issues = append(issues, Issue{Code: CodeUnknownSpace, Path: path("/space"),
					Message: fmt.Sprintf("space %q encodes no image query (query modalities %v)", c.Space, space.QueryModalities)})
			case c.Vector == nil && c.QueryBlobID == "" && !slices.Contains(space.QueryModalities, QueryModalityText):
				issues = append(issues, Issue{Code: CodeUnknownSpace, Path: path("/space"),
					Message: fmt.Sprintf("space %q encodes no text query (query modalities %v)", c.Space, space.QueryModalities)})
			}
			for j, x := range c.Vector {
				if math.IsInf(float64(float32(x)), 0) {
					issues = append(issues, Issue{Code: CodeInvalidVector, Path: path("/vector/" + strconv.Itoa(j)), Message: fmt.Sprintf("%v does not fit a finite 32-bit float", x)})
					break
				}
			}
		}
		if c.Filter != nil && len(request.Scope.Modalities) > 0 {
			for j, modality := range c.Filter.Modalities {
				if !slices.Contains(request.Scope.Modalities, modality) {
					issues = append(issues, Issue{Code: CodeFilterOutsideScope, Path: path("/filter/modalities/" + strconv.Itoa(j)),
						Message: fmt.Sprintf("modality %q is outside the search's scope %v; a filter narrows the scope, never widens it", modality, request.Scope.Modalities)})
				}
			}
		}
		if c.Filter != nil && len(request.Scope.SourceNamespaces) > 0 {
			for j, ns := range c.Filter.SourceNamespaces {
				if !slices.Contains(request.Scope.SourceNamespaces, ns) {
					issues = append(issues, Issue{Code: CodeFilterOutsideScope, Path: path("/filter/source_namespaces/" + strconv.Itoa(j)),
						Message: fmt.Sprintf("Source Namespace %q is outside the search's scope %v; a filter narrows the scope, never widens it", ns, request.Scope.SourceNamespaces)})
				}
			}
		}
	}
	return issues
}

// rankingIssues checks a ranking against the candidates served so far.
// index, when set, is the session's index of request.Served; otherwise one is
// built for this call.
func rankingIssues(hits []RankedHit, request SearchRequest, index map[string]servedRef) []Issue {
	var issues []Issue
	if len(hits) > request.Limit {
		issues = append(issues, Issue{Code: CodeTooManyHits, Path: "/ranking/hits",
			Message: fmt.Sprintf("%d hits; the search asks for at most %d (limit)", len(hits), request.Limit)})
	}
	if index == nil {
		index = buildServedIndex(request.Served)
	}
	// A ranking holds at most 50 hits, so duplicates are found by a scan of
	// the earlier hits; a larger slice is indexed instead.
	var seen map[string]int
	if len(hits) > maxRankedHits {
		seen = make(map[string]int, len(hits))
	}
	for i, h := range hits {
		first, dup := -1, false
		if seen != nil {
			first, dup = seen[h.SegmentID]
		} else {
			for j := range i {
				if hits[j].SegmentID == h.SegmentID {
					first, dup = j, true
					break
				}
			}
		}
		if dup {
			issues = append(issues, Issue{Code: CodeDuplicateHit, Path: rankedHitPath(i),
				Message: fmt.Sprintf("segment %q repeats /ranking/hits/%d; rank each segment once", h.SegmentID, first)})
			continue
		}
		if seen != nil {
			seen[h.SegmentID] = i
		}
		if _, served := index[h.SegmentID]; !served {
			issues = append(issues, Issue{Code: CodeUnservedCandidate, Path: rankedHitPath(i),
				Message: fmt.Sprintf("segment %q was never served in this search; a ranking holds only candidates the core served, which it has authorized", h.SegmentID)})
		}
	}
	return issues
}

func rankedHitPath(i int) string {
	return "/ranking/hits/" + strconv.Itoa(i) + "/segment_id"
}

// servedRef locates a served candidate: request.Served[r].Candidates[c].
type servedRef struct{ r, c int }

// buildServedIndex indexes every served segment at its first occurrence.
func buildServedIndex(served []ServedRequest) map[string]servedRef {
	n := 0
	for _, r := range served {
		n += len(r.Candidates)
	}
	index := make(map[string]servedRef, n)
	indexServed(index, served, 0)
	return index
}

// indexServed adds served[from:] to index, keeping first occurrences.
func indexServed(index map[string]servedRef, served []ServedRequest, from int) {
	for r := from; r < len(served); r++ {
		for c, cand := range served[r].Candidates {
			if _, ok := index[cand.SegmentID]; !ok {
				index[cand.SegmentID] = servedRef{r, c}
			}
		}
	}
}

// DecodeSearch decodes a search answer.
func DecodeSearch(raw []byte) (SearchAnswer, error) {
	var answer SearchAnswer
	err := json.Unmarshal(raw, &answer)
	return answer, err
}

// RetrievalSession carries one search across its rounds for the engine and
// the Contract Runner: the request of the current round, every candidate
// served so far, and the usage the plugin reported.
type RetrievalSession struct {
	m       *Manifest
	request SearchRequest
	usage   SearchUsage
	cost    SearchCost
	// served indexes request.Served by segment id; built on first use and
	// extended by Serve. Served candidates are immutable once recorded.
	served map[string]servedRef
}

// NewRetrievalSession starts a search at round 1 from its first request.
func NewRetrievalSession(m *Manifest, first SearchRequest) *RetrievalSession {
	first.Contribution, first.Round = "retrieval", 1
	if first.Served == nil {
		first.Served = []ServedRequest{}
	}
	if first.Spaces == nil {
		first.Spaces = []SearchSpace{}
	}
	if len(first.Configuration) == 0 {
		first.Configuration = json.RawMessage(`{}`)
	}
	return &RetrievalSession{m: m, request: first}
}

// Request is the request of the current round.
func (s *RetrievalSession) Request() SearchRequest { return s.request }

// Judge checks the current round's 200 answer and records its usage.
func (s *RetrievalSession) Judge(raw []byte) (SearchAnswer, []Issue) {
	answer, issues := judgeSearchOutput(raw, s.request, s.m, s)
	if len(issues) > 0 {
		return SearchAnswer{}, issues
	}
	if answer.Usage != nil {
		s.usage.PaidCalls += answer.Usage.PaidCalls
		s.cost.Add(answer.Usage.CostCents)
		s.usage.CostCents = s.cost.Cents()
	}
	return answer, nil
}

// Serve records what the core served for the current round's requests, in
// order, and moves to the next round under a new invocation id.
func (s *RetrievalSession) Serve(invocationID string, requests []CandidateRequest, candidates [][]Candidate) {
	served := slices.Clone(s.request.Served)
	from := len(served)
	for i, r := range requests {
		c := candidates[i]
		if c == nil {
			c = []Candidate{}
		}
		served = append(served, ServedRequest{
			Round:        s.request.Round,
			RequestIndex: i,
			Request:      r,
			Candidates:   c,
			encoded:      &servedCache{},
		})
	}
	s.request.Served = served
	if s.served != nil {
		indexServed(s.served, served, from)
	}
	s.request.Round++
	s.request.InvocationID = invocationID
}

// Round is the number of the current round.
func (s *RetrievalSession) Round() int { return s.request.Round }

// Usage is what the plugin reported spending over every round so far.
func (s *RetrievalSession) Usage() SearchUsage { return s.usage }

// Served returns a served candidate by segment id.
func (s *RetrievalSession) Served(segmentID string) (Candidate, bool) {
	ref, ok := s.servedIndex()[segmentID]
	if !ok {
		return Candidate{}, false
	}
	return s.request.Served[ref.r].Candidates[ref.c], true
}

// servedIndex returns the index of every served segment, building it once.
func (s *RetrievalSession) servedIndex() map[string]servedRef {
	if s.served == nil {
		s.served = buildServedIndex(s.request.Served)
	}
	return s.served
}

// Budget reports a declared spend over the profile's max_cost_cents.
func (s *RetrievalSession) Budget() *Issue {
	r := retrievalOf(s.m)
	if r == nil {
		return nil
	}
	profile, ok := r.Profiles[s.request.Profile]
	if !ok || !s.cost.Exceeds(profile.MaxCostCents) {
		return nil
	}
	return &Issue{Code: CodeOverBudget, Path: "/usage/cost_cents",
		Message: fmt.Sprintf("the search reported %.4g cents; profile %q allows at most %.4g (max_cost_cents)", s.usage.CostCents, s.request.Profile, profile.MaxCostCents)}
}
