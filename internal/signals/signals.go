// Package signals evaluates streaming ingestion signals for one incoming
// record against the records already committed in a bounded time window. It is
// pure Go, deterministic and CPU-only: no GPU, no network, no clock, no global
// mutable state. The same Record, Neighbors and Config always produce the same
// Result, whatever order the neighbors arrive in.
//
// The signals are facts about text, vectors, timestamps and emitters. The
// package never scores truth, credibility or bias.
//
//   - Event clustering (first story detection): a record joins the event of the
//     best neighbor whose cosine similarity, adjusted by a name/number anchor
//     overlap boost, reaches a language-conditional threshold. Otherwise it
//     opens a new event whose ID is the record's own ID.
//   - Relation: breaking_new, update, wire_relay, rewritten_relay,
//     same_emitter_repost or independent_corroboration, from word 5-gram
//     containment against the best neighbor (see shingle.go), emitter identity
//     and, when the caller supplies sentence embeddings, directional sentence
//     coverage. Quoted spans are left out of the 5-grams by default, so two
//     outlets quoting one statement are not read as a relay.
//   - Corroboration: the number of distinct emitters in the event, the earliest
//     record, and a burst flag for many distinct emitters inside a short span.
//   - Editorial noise: a structural classifier (see noise.go).
//   - Slot discrepancy: DetectDiscrepancies (discrepancy.go) compares two texts
//     and reports aligned numeric and date mentions whose approximation-aware
//     intervals are disjoint ("12" against "41", never "more than 20" against
//     "23"). It states what differs, never which text is right. BuildReport
//     runs it between the record and its event's lead record.
//   - Sourcing: ExtractAttributions (attribution.go) lists the direct quotes
//     and reported sources of a record ("according to X", "X said", "selon
//     X", "laut X", "قال X"): who the text says speaks, never whether the
//     source holds. BuildReport attaches them to the record's report.
//
// Two optional layers sit on top. A Framer (framing.go) asks a /v1/classify
// endpoint for the observable tone of the wording (supportive, critical,
// neutral or contested) with one shared-prefix request; it is off unless a
// caller builds one. BuildReport (report.go) wraps Evaluate and the optional
// framing in the versioned SignalReport JSON envelope, and falls back to the
// pure CPU report whenever framing is off or fails.
//
// Evaluate is safe for concurrent use.
package signals

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Relation says how a record relates to the event it joined.
type Relation string

// Relations, in the order Evaluate decides them.
const (
	// RelationBreakingNew: no neighbor matched; the record opens a new event.
	RelationBreakingNew Relation = "breaking_new"
	// RelationUpdate: the same emitter published again on the event with
	// different text (a flash followed by the full story, a development).
	RelationUpdate Relation = "update"
	// RelationSameEmitterRepost: the same emitter republished its own text,
	// typically on another channel. It never counts as corroboration.
	RelationSameEmitterRepost Relation = "same_emitter_repost"
	// RelationWireRelay: another emitter carried the matched text (RelayKind
	// is "verbatim").
	RelationWireRelay Relation = "wire_relay"
	// RelationRewrittenRelay: another emitter carried the matched story in
	// other words or another language: little text in common, but most of its
	// sentences have a close counterpart in the match (RelayKind is
	// "rewritten"). Only reported when both records carry SentenceEmbeddings.
	RelationRewrittenRelay Relation = "rewritten_relay"
	// RelationIndependentCorroboration: another emitter covered the event in
	// its own words.
	RelationIndependentCorroboration Relation = "independent_corroboration"
)

// RelayKind says how a relay carried its source. It is empty unless the
// relation is wire_relay or rewritten_relay.
type RelayKind string

// Relay kinds.
const (
	RelayKindVerbatim  RelayKind = "verbatim"
	RelayKindRewritten RelayKind = "rewritten"
)

// Record is the incoming document and, for Neighbor, a committed one.
type Record struct {
	ID       string
	Title    string
	LeadText string
	// Language is a BCP 47 tag; only its primary subtag, case-folded, is
	// compared ("fr-FR" equals "fr"). Empty means unknown.
	Language    string
	PublishedAt time.Time
	// Emitter identifies who published the record. Records of one emitter on
	// several channels count once toward corroboration.
	Emitter string
	// Channel is provenance only (app, social, regional edition, ...). It never
	// changes a signal.
	Channel string
	// Vector is the record embedding. An empty vector, or one whose length
	// differs from a neighbor's, yields cosine 0 with that neighbor.
	Vector []float32
	// SentenceEmbeddings is optional: one embedding per sentence of the record,
	// in any order, all of one dimension. The caller splits and embeds; the
	// package never does. When both the record and its best match carry them,
	// Evaluate measures sentence coverage and can report rewritten_relay. Nil
	// or empty means the signals are exactly those computed without them, at no
	// extra cost.
	SentenceEmbeddings [][]float32
}

// Neighbor is an already-committed record and the event it belongs to.
type Neighbor struct {
	Record
	// EventID is the event the record was committed under. Empty means the
	// record opened its own event (its ID).
	EventID string
}

func (n *Neighbor) event() string {
	if n.EventID != "" {
		return n.EventID
	}
	return n.ID
}

// Result is the full signal set for one record. The JSON names are the stable
// wire contract of SignalReport (see report.go); match_id is omitted for
// breaking_new, every other field is always present.
type Result struct {
	Relation Relation `json:"relation"`
	// EventID is inherited from the best matching neighbor, else the record's ID.
	EventID string `json:"event_id"`
	// MatchID is the best matching neighbor, empty for breaking_new.
	MatchID string `json:"match_id,omitempty"`
	// Cosine is the raw cosine with the best match; Score is the adjusted value
	// compared with the threshold. Both are 0 without a match.
	Cosine float64 `json:"cosine"`
	Score  float64 `json:"score"`
	// CrossLanguage reports that both languages are known and differ.
	CrossLanguage bool `json:"cross_language"`
	// SameEmitter reports that the best match has the record's emitter.
	SameEmitter bool `json:"same_emitter"`
	// Containment is the share of the record's word 5-grams found in the best
	// match, with quoted spans left out when Config.StripQuotesForRelay is set;
	// Ratio = Containment / (Containment + RelayCosineWeight*Cosine).
	Containment float64 `json:"containment"`
	Ratio       float64 `json:"ratio"`
	// RelayKind is "verbatim" for wire_relay and "rewritten" for
	// rewritten_relay, omitted for every other relation.
	RelayKind RelayKind `json:"relay_kind,omitempty"`
	// SentenceCoverage is the share of the record's sentences with a counterpart
	// at cosine >= Config.SentenceCosine in the best match. It is omitted when
	// the best match is from the same emitter, when either side has no
	// SentenceEmbeddings, and when it is 0.
	SentenceCoverage float64 `json:"sentence_coverage,omitempty"`
	// IndependentEmitters counts distinct emitters in the event, the record
	// included.
	IndependentEmitters int `json:"independent_emitters"`
	// EarliestRecordID is the earliest (PublishedAt, ID) record of the event
	// among the record and the neighbors supplied.
	EarliestRecordID string `json:"earliest_record_id"`
	// DistinctEmittersWindow is the largest number of distinct emitters of the
	// event inside any span of BurstWindowMinutes. Burst is true when it reaches
	// BurstMinEmitters. Both describe the event, not arrival order.
	DistinctEmittersWindow int  `json:"distinct_emitters_window"`
	Burst                  bool `json:"burst"`
	// Noise is the structural editorial class; NoiseScore is the winning score
	// (the best score when substantive).
	Noise      NoiseType `json:"noise"`
	NoiseScore float64   `json:"noise_score"`
}

// Sentinel errors, matched with errors.Is.
var (
	ErrInvalidConfig = errors.New("signals: invalid config")
	ErrInvalidRecord = errors.New("signals: invalid record")
)

// Config tunes Evaluate. Start from DefaultConfig; the zero value is invalid.
type Config struct {
	// WindowHours bounds neighbors: only those published within this many hours
	// of the record, before or after it, are considered.
	WindowHours int
	// ThetaSameLang and ThetaCrossLang are the adjusted-score thresholds when
	// the languages are equal (or either is unknown) and when both are known and
	// differ.
	ThetaSameLang  float64
	ThetaCrossLang float64

	// Anchor overlap adjusts the score of the AnchorTopK neighbors with the
	// highest cosine by AnchorWeight * (Jaccard - AnchorCenter), where Jaccard
	// is over capitalized tokens and numbers of title plus lead, and also over
	// normalized Arabic content words when both sides have some (see
	// normalizeArabic). A pair without comparable anchors gets no adjustment.
	AnchorEnabled bool
	AnchorWeight  float64
	AnchorCenter  float64
	AnchorTopK    int

	// SameEmitterPrecedence stops an emitter from relaying itself: a match from
	// the same emitter is same_emitter_repost when containment reaches
	// RepostContainment, else update.
	SameEmitterPrecedence bool
	RepostContainment     float64
	// RelayRatio is the minimum Ratio for wire_relay between different
	// emitters; RelayCosineWeight is the cosine weight inside Ratio.
	RelayRatio        float64
	RelayCosineWeight float64
	// StripQuotesForRelay leaves quoted spans ("...", «...», “...”, „...“) out
	// of the 5-grams behind Containment, so independent articles that share a
	// long verbatim quote are not read as a relay. It also applies to
	// RepostContainment. A text made only of quotes keeps them.
	StripQuotesForRelay bool

	// Three-way relay, used instead of RelayRatio only when the record and its
	// best match both carry SentenceEmbeddings: Containment >= VerbatimContainment
	// is wire_relay, else SentenceCoverage >= RewrittenCoverage is
	// rewritten_relay, else independent_corroboration. SentenceCosine is the
	// minimum cosine for a sentence to count as covered. All three are in [0, 1];
	// start from DefaultConfig.
	VerbatimContainment float64
	SentenceCosine      float64
	RewrittenCoverage   float64

	// Burst: BurstMinEmitters distinct emitters within BurstWindowMinutes.
	BurstMinEmitters   int
	BurstWindowMinutes int

	Noise NoiseConfig

	// Discrepancies makes BuildReport compare the record's numeric and date
	// slots with the event's lead record (see SignalReport.Discrepancies).
	// Discrepancy tunes that comparison; its zero value selects
	// DefaultDiscrepancyConfig. Evaluate ignores both.
	Discrepancies bool
	Discrepancy   DiscrepancyConfig

	// Attributions makes BuildReport list the record's direct quotes and
	// reported sources (see SignalReport.AttributedSources). Evaluate ignores it.
	Attributions bool
}

// DefaultConfig returns the reference configuration.
func DefaultConfig() Config {
	return Config{
		WindowHours:           72,
		ThetaSameLang:         0.85,
		ThetaCrossLang:        0.75,
		AnchorEnabled:         true,
		AnchorWeight:          0.30,
		AnchorCenter:          0.15,
		AnchorTopK:            16,
		SameEmitterPrecedence: true,
		RepostContainment:     0.50,
		RelayRatio:            0.0852,
		RelayCosineWeight:     0.25,
		StripQuotesForRelay:   true,
		VerbatimContainment:   0.50,
		SentenceCosine:        0.80,
		RewrittenCoverage:     0.82,
		BurstMinEmitters:      5,
		BurstWindowMinutes:    60,
		Noise:                 DefaultNoiseConfig(),
		Discrepancies:         true,
		Discrepancy:           DefaultDiscrepancyConfig(),
		Attributions:          true,
	}
}

// Validate reports the first invalid field.
func (c Config) Validate() error {
	switch {
	case c.WindowHours < 1:
		return invalidConfig("WindowHours must be at least 1, got %d", c.WindowHours)
	case !inRange(c.ThetaSameLang, 0, 1) || c.ThetaSameLang == 0:
		return invalidConfig("ThetaSameLang must be in (0, 1], got %v", c.ThetaSameLang)
	case !inRange(c.ThetaCrossLang, 0, 1) || c.ThetaCrossLang == 0:
		return invalidConfig("ThetaCrossLang must be in (0, 1], got %v", c.ThetaCrossLang)
	case !inRange(c.AnchorWeight, 0, math.MaxFloat64):
		return invalidConfig("AnchorWeight must be a non-negative number, got %v", c.AnchorWeight)
	case !inRange(c.AnchorCenter, 0, 1):
		return invalidConfig("AnchorCenter must be in [0, 1], got %v", c.AnchorCenter)
	case c.AnchorEnabled && c.AnchorTopK < 1:
		return invalidConfig("AnchorTopK must be at least 1 when anchors are enabled, got %d", c.AnchorTopK)
	case !inRange(c.RepostContainment, 0, 1):
		return invalidConfig("RepostContainment must be in [0, 1], got %v", c.RepostContainment)
	case !inRange(c.RelayRatio, 0, 1):
		return invalidConfig("RelayRatio must be in [0, 1], got %v", c.RelayRatio)
	case !inRange(c.RelayCosineWeight, 0, math.MaxFloat64):
		return invalidConfig("RelayCosineWeight must be a non-negative number, got %v", c.RelayCosineWeight)
	case !inRange(c.VerbatimContainment, 0, 1):
		return invalidConfig("VerbatimContainment must be in [0, 1], got %v", c.VerbatimContainment)
	case !inRange(c.SentenceCosine, 0, 1):
		return invalidConfig("SentenceCosine must be in [0, 1], got %v", c.SentenceCosine)
	case !inRange(c.RewrittenCoverage, 0, 1):
		return invalidConfig("RewrittenCoverage must be in [0, 1], got %v", c.RewrittenCoverage)
	case c.BurstMinEmitters < 1:
		return invalidConfig("BurstMinEmitters must be at least 1, got %d", c.BurstMinEmitters)
	case c.BurstWindowMinutes < 1:
		return invalidConfig("BurstWindowMinutes must be at least 1, got %d", c.BurstWindowMinutes)
	}
	return c.Noise.validate()
}

// inRange is false for NaN.
func inRange(v, lo, hi float64) bool { return v >= lo && v <= hi }

func invalidConfig(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidConfig, fmt.Sprintf(format, args...))
}

func (r *Record) validate() (string, error) {
	if r.ID == "" {
		return "", fmt.Errorf("%w: ID is required", ErrInvalidRecord)
	}
	if r.PublishedAt.IsZero() {
		return "", fmt.Errorf("%w: record %q has no PublishedAt", ErrInvalidRecord, r.ID)
	}
	emitter := normEmitter(r.Emitter)
	if emitter == "" {
		return "", fmt.Errorf("%w: record %q has no Emitter", ErrInvalidRecord, r.ID)
	}
	for i, x := range r.Vector {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return "", fmt.Errorf("%w: record %q vector[%d] is not finite", ErrInvalidRecord, r.ID, i)
		}
	}
	for i, s := range r.SentenceEmbeddings {
		for j, x := range s {
			if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
				return "", fmt.Errorf("%w: record %q sentence embedding [%d][%d] is not finite", ErrInvalidRecord, r.ID, i, j)
			}
		}
	}
	return emitter, nil
}

// Evaluate computes the signals for rec against neighbors. It does not modify
// or retain neighbors. Neighbors outside WindowHours and neighbors with rec's
// own ID are ignored, so re-evaluating a committed record is idempotent.
func Evaluate(rec Record, neighbors []Neighbor, cfg Config) (Result, error) {
	if err := cfg.Validate(); err != nil {
		return Result{}, err
	}
	recEmitter, err := rec.validate()
	if err != nil {
		return Result{}, err
	}
	noise, noiseScore, err := classifyNoise(&rec, cfg.Noise)
	if err != nil {
		return Result{}, err
	}

	sorted := windowed(&rec, neighbors, time.Duration(cfg.WindowHours)*time.Hour)
	cands := score(&rec, sorted, &cfg)
	recLang := primaryLanguage(rec.Language)
	best := bestMatch(recLang, cands, &cfg)

	res := Result{Relation: RelationBreakingNew, EventID: rec.ID, Noise: noise, NoiseScore: noiseScore}
	if best >= 0 {
		m := &cands[best]
		res.EventID = m.n.event()
		res.MatchID = m.n.ID
		res.Cosine = m.cos
		res.Score = m.score
		res.CrossLanguage = crossLanguagePrimary(recLang, m.n.Language)
		res.SameEmitter = recEmitter == normEmitter(m.n.Emitter)
		res.Containment = containment(
			relayShingles(rec.Title, rec.LeadText, cfg.StripQuotesForRelay),
			relayShingles(m.n.Title, m.n.LeadText, cfg.StripQuotesForRelay))
		res.Ratio = relayRatio(res.Containment, m.cos, cfg.RelayCosineWeight)
		res.Relation = classifyRelation(&res, &rec, m.n, &cfg)
	}
	summarizeEvent(&res, &rec, recEmitter, sorted, &cfg)
	return res, nil
}

// classifyRelation applies the same-emitter precedence, then the three-way
// relay when both sides carry sentence embeddings, else the relay ratio. It
// sets res.RelayKind and res.SentenceCoverage.
func classifyRelation(res *Result, rec *Record, match *Neighbor, cfg *Config) Relation {
	if cfg.SameEmitterPrecedence && res.SameEmitter {
		if res.Containment >= cfg.RepostContainment {
			return RelationSameEmitterRepost
		}
		return RelationUpdate
	}
	if len(rec.SentenceEmbeddings) > 0 && len(match.SentenceEmbeddings) > 0 {
		res.SentenceCoverage = sentenceCoverage(rec.SentenceEmbeddings, match.SentenceEmbeddings, cfg.SentenceCosine)
		switch {
		case res.Containment >= cfg.VerbatimContainment:
			res.RelayKind = RelayKindVerbatim
			return RelationWireRelay
		case res.SentenceCoverage >= cfg.RewrittenCoverage:
			res.RelayKind = RelayKindRewritten
			return RelationRewrittenRelay
		}
		return RelationIndependentCorroboration
	}
	if res.Ratio >= cfg.RelayRatio {
		res.RelayKind = RelayKindVerbatim
		return RelationWireRelay
	}
	return RelationIndependentCorroboration
}

// relayRatio is c / (c + w*cos): near 1 when the text is carried over, near 0
// when only the meaning is shared. A negative cosine counts as 0.
func relayRatio(c, cos, w float64) float64 {
	d := c + w*math.Max(cos, 0)
	if d <= 0 {
		return 0
	}
	return c / d
}

// compareNeighbors is a total order: (PublishedAt, ID) first, then the other
// fields so that even malformed duplicates sort the same way on every call.
func compareNeighbors(a, b *Neighbor) int {
	return cmp.Or(
		a.PublishedAt.Compare(b.PublishedAt),
		strings.Compare(a.ID, b.ID),
		strings.Compare(a.EventID, b.EventID),
		strings.Compare(a.Emitter, b.Emitter),
		strings.Compare(a.Channel, b.Channel),
		strings.Compare(a.Language, b.Language),
	)
}

// windowed returns the in-window neighbors ordered by (PublishedAt, ID). Every
// later reduction walks this order, never the caller's.
func windowed(rec *Record, neighbors []Neighbor, window time.Duration) []*Neighbor {
	out := make([]*Neighbor, 0, len(neighbors))
	for i := range neighbors {
		n := &neighbors[i]
		if n.ID == rec.ID || n.PublishedAt.Sub(rec.PublishedAt).Abs() > window {
			continue
		}
		out = append(out, n)
	}
	slices.SortFunc(out, compareNeighbors)
	// Drop repeated deliveries of one committed record.
	return slices.CompactFunc(out, func(a, b *Neighbor) bool {
		return a.ID == b.ID && a.PublishedAt.Equal(b.PublishedAt)
	})
}

type candidate struct {
	n     *Neighbor
	cos   float64
	score float64
}

type topCandidate struct {
	idx int
	cos float64
}

// worseTopCandidate reports whether a ranks worse than b in top-K selection:
// lower cosine is worse, and for equal cosines a later index in sorted
// (PublishedAt, ID) order is worse.
func worseTopCandidate(a, b topCandidate) bool {
	if c := cmp.Compare(a.cos, b.cos); c != 0 {
		return c < 0
	}
	return a.idx > b.idx
}

func siftDownTopCandidate(h []topCandidate, i int) {
	for {
		left := 2*i + 1
		if left >= len(h) {
			return
		}
		worst := left
		if right := left + 1; right < len(h) && worseTopCandidate(h[right], h[left]) {
			worst = right
		}
		if !worseTopCandidate(h[worst], h[i]) {
			return
		}
		h[i], h[worst] = h[worst], h[i]
		i = worst
	}
}

func applyAnchorAdjustment(c *candidate, recAnchors anchorSet, cfg *Config) {
	overlap, ok := anchorOverlap(recAnchors, anchors(c.n.Title, c.n.LeadText))
	if !ok {
		return
	}
	c.score += cfg.AnchorWeight * (overlap - cfg.AnchorCenter)
}

// score computes the cosine of every neighbor, then applies the anchor
// adjustment to the AnchorTopK highest cosines (ties keep the sorted order).
func score(rec *Record, sorted []*Neighbor, cfg *Config) []candidate {
	cands := make([]candidate, len(sorted))
	recNorm := vecNorm(rec.Vector)
	for i, n := range sorted {
		c := cosine(rec.Vector, recNorm, n.Vector)
		cands[i] = candidate{n: n, cos: c, score: c}
	}
	if !cfg.AnchorEnabled || len(cands) == 0 || cfg.AnchorTopK <= 0 {
		return cands
	}
	recAnchors := anchors(rec.Title, rec.LeadText)
	if len(recAnchors.base) == 0 && len(recAnchors.arabic) == 0 {
		return cands
	}
	k := cfg.AnchorTopK
	if k >= len(cands) {
		for i := range cands {
			applyAnchorAdjustment(&cands[i], recAnchors, cfg)
		}
		return cands
	}
	if k == 1 {
		best := 0
		bestCos := cands[0].cos
		for i := 1; i < len(cands); i++ {
			if cmp.Compare(cands[i].cos, bestCos) > 0 {
				best = i
				bestCos = cands[i].cos
			}
		}
		applyAnchorAdjustment(&cands[best], recAnchors, cfg)
		return cands
	}
	var topBuf [16]topCandidate
	var top []topCandidate
	if k <= len(topBuf) {
		top = topBuf[:k]
	} else {
		top = make([]topCandidate, k)
	}
	for i := range k {
		top[i] = topCandidate{idx: i, cos: cands[i].cos}
	}
	for p := k/2 - 1; p >= 0; p-- {
		siftDownTopCandidate(top, p)
	}
	// Because i increases strictly, i > top[0].idx always holds, so a cosine tie
	// never displaces the current worst top-K candidate.
	for i := k; i < len(cands); i++ {
		c := cands[i].cos
		if cmp.Compare(c, top[0].cos) > 0 {
			top[0] = topCandidate{idx: i, cos: c}
			siftDownTopCandidate(top, 0)
		}
	}
	for _, tc := range top {
		applyAnchorAdjustment(&cands[tc.idx], recAnchors, cfg)
	}
	return cands
}

// bestMatch returns the candidate with the highest adjusted score among those
// reaching their threshold; the earliest wins a tie. -1 means no match.
// recLang must already be folded with primaryLanguage.
func bestMatch(recLang string, cands []candidate, cfg *Config) int {
	best := -1
	var bestScore float64
	minTheta := min(cfg.ThetaSameLang, cfg.ThetaCrossLang)
	maxTheta := max(cfg.ThetaSameLang, cfg.ThetaCrossLang)
	for i := range cands {
		s := cands[i].score
		if !(s >= minTheta) || (best >= 0 && !(s > bestScore)) {
			continue
		}
		if s < maxTheta {
			theta := cfg.ThetaSameLang
			if crossLanguagePrimary(recLang, cands[i].n.Language) {
				theta = cfg.ThetaCrossLang
			}
			if s < theta {
				continue
			}
		}
		best = i
		bestScore = s
	}
	return best
}

// primaryLanguage is the case-folded primary subtag of a BCP 47 tag.
func primaryLanguage(tag string) string {
	tag = strings.TrimSpace(tag)
	if i := strings.IndexAny(tag, "-_"); i >= 0 {
		tag = tag[:i]
	}
	return strings.ToLower(tag)
}

// crossLanguagePrimary reports whether already-folded primary language a and
// raw BCP 47 tag b are both known and differ. Unknown languages take the
// stricter same-language threshold so they never merge on the looser
// cross-language one.
func crossLanguagePrimary(a, b string) bool {
	if a == "" {
		return false
	}
	b = primaryLanguage(b)
	return b != "" && a != b
}

func normEmitter(e string) string { return strings.ToLower(strings.TrimSpace(e)) }

type member struct {
	id      string
	at      time.Time
	emitter string
}

// summarizeEvent fills the corroboration, chronology and burst signals from the
// record and every in-window neighbor committed under res.EventID. sorted is
// already ordered by (PublishedAt, ID), so rec is merged in a single O(M) pass.
func summarizeEvent(res *Result, rec *Record, recEmitter string, sorted []*Neighbor, cfg *Config) {
	var stackBuf [64]member
	members := stackBuf[:0]
	recInserted := false
	for _, n := range sorted {
		if n.event() != res.EventID {
			continue
		}
		if !recInserted && cmp.Or(rec.PublishedAt.Compare(n.PublishedAt), strings.Compare(rec.ID, n.ID)) <= 0 {
			members = append(members, member{rec.ID, rec.PublishedAt, recEmitter})
			recInserted = true
		}
		members = append(members, member{n.ID, n.PublishedAt, normEmitter(n.Emitter)})
	}
	if len(members) == 0 {
		res.EarliestRecordID = rec.ID
		n := 0
		if recEmitter != "" {
			n = 1
		}
		res.IndependentEmitters = n
		res.DistinctEmittersWindow = n
		res.Burst = n >= cfg.BurstMinEmitters
		return
	}
	if !recInserted {
		members = append(members, member{rec.ID, rec.PublishedAt, recEmitter})
	}
	res.EarliestRecordID = members[0].id

	// Unknown (empty) emitters are never counted: they cannot be told apart.
	// counts keeps every non-empty emitter seen in the event (including ones
	// whose in-window count later drops to zero), so len(counts) equals the
	// total distinct emitters while active tracks those in the current span.
	counts := make(map[string]int, len(members))
	span := time.Duration(cfg.BurstWindowMinutes) * time.Minute
	left, active, widest := 0, 0, 0
	for _, m := range members {
		if m.emitter != "" {
			c := counts[m.emitter]
			if c == 0 {
				active++
			}
			counts[m.emitter] = c + 1
		}
		for ; m.at.Sub(members[left].at) > span; left++ {
			if e := members[left].emitter; e != "" {
				c := counts[e] - 1
				counts[e] = c
				if c == 0 {
					active--
				}
			}
		}
		widest = max(widest, active)
	}
	res.IndependentEmitters = len(counts)
	res.DistinctEmittersWindow = widest
	res.Burst = widest >= cfg.BurstMinEmitters
}

// vecNorm is the Euclidean norm, accumulated in float64.
func vecNorm(v []float32) float64 {
	var s float64
	for _, x := range v {
		f := float64(x)
		s += float64(f * f)
	}
	return math.Sqrt(s)
}

// cosine returns 0 for empty, mismatched or zero vectors. The explicit
// float64 conversions around products forbid fused multiply-add (Go spec), so
// the result is identical on every architecture.
func cosine(a []float32, aNorm float64, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) || aNorm == 0 {
		return 0
	}
	var dot, bb float64
	for i, x := range a {
		fx, fy := float64(x), float64(b[i])
		dot += float64(fx * fy)
		bb += float64(fy * fy)
	}
	if bb == 0 {
		return 0
	}
	return math.Max(-1, math.Min(1, dot/(aNorm*math.Sqrt(bb))))
}

// cosineNorms is cosine with both norms already known, so a caller comparing
// many pairs computes each norm once (one pass instead of two). Both norms must
// be those of a and b. It agrees with cosine to the last bit: same products,
// same summation order, same final division.
func cosineNorms(a []float32, aNorm float64, b []float32, bNorm float64) float64 {
	if len(a) == 0 || len(a) != len(b) || aNorm == 0 || bNorm == 0 {
		return 0
	}
	var dot float64
	for i, x := range a {
		dot += float64(float64(x) * float64(b[i]))
	}
	return math.Max(-1, math.Min(1, dot/(aNorm*bNorm)))
}

// Arabic anchor normalization. Arabic has no letter case, so the capitalized
// token rule behind anchors never fires on it; instead every Arabic content
// word of three runes or more is an anchor once it is folded to one spelling
// across outlets. foldText already drops the tashkeel (harakat, shadda,
// sukun, tanwin, dagger alef), tatweel and the hamza and madda marks that NFKD
// splits off أ إ آ ؤ ئ. normalizeArabic then maps the letter variants left:
// alef wasla ٱ to ا, teh marbuta ة to ه and alef maksura ى to ي.
//
// arabicStem then removes the proclitics و ف ب ل ك and the article ال one
// at a time from the left, each only while at least minArabicStem runes stay,
// and never past a word of arabicRadicalStems. Because a removal never depends
// on what was already removed, a word and the same word with any proclitic
// chain end on one stem: والمجلس, بالمجلس, للمجلس and المجلس all give مجلس,
// while short words such as قال or فوز keep their first letter.
const minArabicStem = 4

var arabicLetters = strings.NewReplacer("ٱ", "ا", "أ", "ا", "إ", "ا", "آ", "ا", "ة", "ه", "ى", "ي")

// normalizeArabic folds an Arabic word: diacritics and tatweel out, letter
// variants mapped. Latin text goes through foldText unchanged.
func normalizeArabic(s string) string { return arabicLetters.Replace(foldText(s)) }

// arabicStem strips proclitics from a word already passed through
// normalizeArabic.
func arabicStem(w string) string {
	stem, _ := arabicStemCount(w)
	return stem
}

// arabicStemCount strips proclitics while tracking the rune count
// incrementally, avoiding repeated O(len(w)) rune scans.
func arabicStemCount(w string) (string, int) {
	n := utf8.RuneCountInString(w)
	for n > minArabicStem {
		if _, keep := arabicRadicalStems[w]; keep {
			return w, n
		}
		if n >= minArabicStem+2 && strings.HasPrefix(w, "ال") {
			w = w[len("ال"):]
			n -= 2
			continue
		}
		r, size := utf8.DecodeRuneInString(w)
		switch r {
		case 'و', 'ف', 'ب', 'ل', 'ك':
			w = w[size:]
			n--
		default:
			return w, n
		}
	}
	return w, n
}

func isArabicRune(r rune) bool { return unicode.Is(unicode.Arabic, r) && unicode.IsLetter(r) }

// arabicKey is the anchor key of an Arabic token, or "" when the token is a
// function word or shorter than three runes once stemmed.
func arabicKey(tok string) string {
	stem, n := arabicStemCount(normalizeArabic(tok))
	if n < 3 {
		return ""
	}
	if _, stop := arabicStopwords[stem]; stop {
		return ""
	}
	return stem
}

// arabicRadicalStems are frequent news words and names whose first letter
// looks like a proclitic but is part of the word (وزارة, بيروت, لبنان):
// stripping stops on them, so والوزارة and الوزارة give وزاره, not زاره.
// Stored after normalizeArabic.
var arabicRadicalStems = func() map[string]struct{} {
	words := []string{
		"وزارة", "وزير", "وزيرة", "وكالة", "ولاية", "واشنطن", "وفد", "وفاة", "وسط", "وضع", "وقت",
		"فرنسا", "فلسطين", "فريق", "بريطانيا", "برلين", "بغداد", "بيروت", "بلدية", "بيان", "برلمان", "بنك",
		"لبنان", "لندن", "ليبيا", "لجنة", "كندا", "كوريا", "كابول", "كييف", "كلمة",
	}
	out := make(map[string]struct{}, len(words))
	for _, w := range words {
		out[normalizeArabic(w)] = struct{}{}
	}
	return out
}()

// arabicStopwords are frequent function words and reporting verbs, stored in
// their arabicStem form so a proclitic never lets one through.
var arabicStopwords = func() map[string]struct{} {
	words := []string{
		"إلى", "على", "عن", "مع", "هذا", "هذه", "ذلك", "تلك", "التي", "الذي", "الذين", "كان", "كانت",
		"يكون", "تكون", "ليس", "أن", "إن", "أنه", "أنها", "إنه", "إنها", "أو", "ثم", "بعد", "قبل", "حتى",
		"عند", "بين", "كل", "يوم", "خلال", "حيث", "منذ", "غير", "أيضا", "لكن", "لدى", "نحو", "ضد", "عبر",
		"قال", "قالت", "وقال", "وقالت", "أعلن", "أعلنت", "أكد", "أكدت", "أضاف", "أضافت", "حسب", "بحسب",
		"اليوم", "أمس", "الثلاثاء", "الاثنين", "الأربعاء", "الخميس", "الجمعة", "السبت", "الأحد",
	}
	out := make(map[string]struct{}, len(words))
	for _, w := range words {
		out[arabicStem(normalizeArabic(w))] = struct{}{}
	}
	return out
}()
