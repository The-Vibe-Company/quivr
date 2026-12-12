package content

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// Candidate is one projected object a search found, with the index's score
// for that query (higher is better).
type Candidate struct {
	SegmentID, GenerationID string
	VersionID               string
	Score                   float64
	DisplayPayload          *DisplayPayload
	Text                    string
	// EvaluationPlugin explicitly selects a separate owner's projection.
	EvaluationPlugin string
	EvaluationSpace  string
	// IncludeLead asks a LeadHydrator to resolve, in the same lookup, the
	// opening text segment of the candidate's segmentation (Hydrated.Lead).
	IncludeLead bool
}

// DisplayPayload is an immutable projection copy. Only canonical hydration
// can authorize its use and verify the passage and any requested lead.
type DisplayPayload struct {
	// Compact copies omit segment, generation and record identities plus structural metadata;
	// they keep VersionID. Hydration takes those facts from the authorized segment and
	// verifies both texts. json:"-" keeps stored JSON from setting Compact.
	Compact        bool            `json:"-"`
	GenerationID   string          `json:"generationId"`
	VersionID      string          `json:"versionId"`
	SegmentationID string          `json:"segmentationId"`
	SegmentID      string          `json:"segmentId"`
	RecordID       string          `json:"recordId"`
	Title          string          `json:"title,omitempty"`
	CommonMetadata json.RawMessage `json:"commonMetadata,omitempty"`
	LeadSegmentID  string          `json:"leadSegmentId,omitempty"`
	LeadText       string          `json:"leadText,omitempty"`
	Ordinal        int             `json:"ordinal"`
	TotalPassages  int             `json:"totalPassages"`
	PartKey        string          `json:"partKey"`
	Start          int             `json:"startOffset"`
	End            int             `json:"endOffset"`
	Region         *ImageRegion    `json:"regionJson,omitempty"`
}

type Hydrated struct {
	RecordID, VersionID, SegmentationID string
	CorpusID, Namespace, RecordKey      string
	AcceptedAt                          time.Time
	GenerationID                        string
	TextSHA256                          string
	EmbeddingID, SpaceID                string
	Title                               string
	CommonMetadata                      json.RawMessage
	TotalPassages                       int
	Segment                             Segment
	Availability                        Availability
	// Media is the image Blob Part of the hit's Version, when it has one; the
	// hit's own Part is preferred. Hydration fills only stored facts: a signed
	// thumbnail URL is minted by retrieval after its final recheck, never here.
	Media *HitMedia
	// Lead is set when the candidate asked for its lead (Candidate.IncludeLead),
	// its passage ordinal is positive and the repository is a LeadHydrator.
	// A Lead with an empty SegmentID means the segmentation has no other lead.
	Lead *Lead
}

// Lead is the opening (lowest-ordinal) text segment of a hit's segmentation,
// cut from canonical storage under the hit's own serving and access fences.
type Lead struct {
	SegmentID, Text string
}

// LeadSegmentRef identifies a Version's segmentation whose opening text
// segment should be located when a retrieval plugin opts in to lead passages.
type LeadSegmentRef struct {
	VersionID      string
	SegmentationID string
}

// LeadSegmentLocator resolves the opening (lowest-ordinal) text segment ID for
// each requested segmentation.
type LeadSegmentLocator interface {
	LeadSegments(ctx context.Context, org string, refs []LeadSegmentRef) (map[string]string, error)
}

// LeadHydrator is a BaselineRepository whose Hydrate resolves Candidate.IncludeLead
// inline: a located candidate with a positive ordinal carries, in Located.Lead,
// the opening text segment of its segmentation when that is another segment.
// The lead shares the candidate's Version, Record and projection coverage, so
// it is fenced by the same lookup; candidates sharing a lead may share one
// *Located.
type LeadHydrator interface {
	HydratesLeads() bool
}

// LeadPassage names the lead Segment of a hit that a LeadHydrator fenced:
// the hit's Corpus, Generation and Version route a read of its projected copy.
type LeadPassage struct {
	CorpusID, GenerationID, VersionID, SegmentID string
}

// LeadPassageReader reads projected copies of lead passages and returns, at
// each request's index, the text it found. A copy grants nothing: a
// LeadHydrator uses it only when it has the lead's fenced canonical digest
// (VerifiesPassage), and reads the canonical lead for any copy that is
// absent, does not match, or when the reader fails.
type LeadPassageReader func(context.Context, []LeadPassage) (map[int]string, error)

type leadPassagesKey struct{}

// WithLeadPassages lets a LeadHydrator called with ctx try read before it
// reads leads from canonical storage.
func WithLeadPassages(ctx context.Context, read LeadPassageReader) context.Context {
	return context.WithValue(ctx, leadPassagesKey{}, read)
}

// LeadPassagesFrom returns the reader WithLeadPassages set, or nil.
func LeadPassagesFrom(ctx context.Context) LeadPassageReader {
	read, _ := ctx.Value(leadPassagesKey{}).(LeadPassageReader)
	return read
}

// StreamingHydrator is a BaselineRepository that looks a batch up in parts
// and reports each part as soon as it completes, so Service.Hydrate starts
// reading the part's uncached blobs while the other parts are still looked
// up. ready receives located candidates at their index in cs, with the values
// the returned map holds; it may be called concurrently and must not retain
// or modify the map. The returned map alone is the result: a candidate absent
// from it is not hydrated, whatever ready received.
type StreamingHydrator interface {
	HydrateStreaming(ctx context.Context, scope corpus.Scope, cs []Candidate, ready func(map[int]Located)) (map[int]Located, error)
}

// HydrationStore is the read side of the canonical projection repository.
type HydrationStore interface {
	// Hydrate looks candidates up in one batch: at each candidate's index,
	// its segment and the blob holding its Part text, or nothing when the
	// caller may not read it or it is no longer current and routed.
	Hydrate(context.Context, corpus.Scope, []Candidate) (map[int]Located, error)
}

// HydrationRechecker is an optional narrow serving fence. Repositories that
// provide it avoid loading immutable metadata again after blob reads.
type HydrationRechecker interface {
	RecheckHydration(context.Context, corpus.Scope, []Candidate) (map[int]bool, error)
}

// Located is a candidate's segment as canonical storage records it, with the
// immutable blob holding its Part text. For legacy unpacked multi-part
// segments, ManifestBlob carries the Version's canonical Manifest so hydration
// reads one object per Version instead of one per Part.
type Located struct {
	Hydrated
	// VerifiedText marks an excerpt checked against the fenced Segment digest.
	// Its Segment already carries the excerpt and any source coordinates.
	VerifiedText bool
	Blob         Blob
	Pack         PackRange
	ManifestBlob Blob
	// ExtensionsBlob carries Version extensions whose common metadata is
	// resolved with the excerpt reads before the final serving fence.
	ExtensionsBlob Blob
	// Transcript contains the inline audio-transcribe.transcript extension data.
	Transcript json.RawMessage
	// TranscriptAudio is available when a transcript extension can match a
	// text hit to audio on a Version whose default media is an image.
	TranscriptAudio *HitMedia
	Sources         []LocatedSource
	// Lead is the candidate's inline lead segment (see LeadHydrator).
	Lead *Located
}

type LocatedSource struct {
	Range SourceRange
	Blob  Blob
	Pack  PackRange
}

// HydrationAtomicityChecker reports whether Baseline.Hydrate executes under a
// single consistent visibility fence for a batch of n candidates. Backends that
// shard large batches across independent connections return false so Service.Hydrate
// preserves the post-lookup RecheckHydration fence even when BlobCache serves
// every excerpt locally.
type HydrationAtomicityChecker interface {
	HydrateIsAtomic(ctx context.Context, candidates int) bool
}

// Hydrator reads the canonical text of authorized, current candidates. The
// search path has no submission, materialization or publication capability.
type Hydrator struct {
	Baseline  HydrationStore
	Blobs     BlobReader
	BlobCache *HydrationBlobCache
}

func (s Service) Hydrator() Hydrator {
	return Hydrator{Baseline: s.Baseline, Blobs: s.Blobs, BlobCache: s.BlobCache}
}

func (s Service) Hydrate(ctx context.Context, scope corpus.Scope, cs []Candidate) (map[int]Hydrated, error) {
	return hydrate(ctx, s.Hydrator(), scope, cs, func(h Hydrated) Hydrated { return h })
}

// Hydrate rechecks candidates and reads their excerpts from canonical storage
// as one batch: one lookup, one read per distinct uncached blob, then one recheck
// when any uncached blob was read from canonical storage, while the lookup ran
// (StreamingHydrator) or after it, or the initial lookup
// spanned multiple independent shards, since access and currentness may change
// while bytes are fetched or between shards. When every blob is served
// synchronously from BlobCache under a single atomic lookup, the initial
// Baseline.Hydrate already enforces every visibility and currentness fence.
// A LeadHydrator's inline leads are cut in the same excerpt pass as their
// candidates and share their candidates' fences and recheck.
// Projected lead copies (WithLeadPassages) read after the lookup's fence
// are rechecked like blobs.
// The result holds, at each candidate's index, its hydration, or nothing when
// the caller may not read it or it is no longer current.
// Entries are individually owned so a transcript can keep any subset
// without keeping the other candidates alive.
func (s Hydrator) Hydrate(ctx context.Context, scope corpus.Scope, cs []Candidate) (map[int]*Hydrated, error) {
	return hydrate(ctx, s, scope, cs, func(h Hydrated) *Hydrated { return &h })
}

// Both views use the same lookup and fences. Store each authorized hit
// directly in the requested representation.
func hydrate[T any](ctx context.Context, s Hydrator, scope corpus.Scope, cs []Candidate, store func(Hydrated) T) (map[int]T, error) {
	if err := scope.Require(corpus.ActionContentHydrate); err != nil {
		return nil, err
	}
	if len(cs) == 0 {
		return map[int]T{}, nil
	}
	// Projected lead copies are read after the lookup's fence, like blobs:
	// a lookup that asked for any must recheck before returning them.
	var readLeadCopies atomic.Bool
	if read := LeadPassagesFrom(ctx); read != nil {
		ctx = WithLeadPassages(ctx, func(ctx context.Context, requests []LeadPassage) (map[int]string, error) {
			if len(requests) > 0 {
				readLeadCopies.Store(true)
			}
			return read(ctx, requests)
		})
	}
	// A StreamingHydrator's completed parts start their blob reads while
	// its other parts are still looked up.
	var located map[int]Located
	var pre *blobPrefetch
	var err error
	if streaming, ok := s.Baseline.(StreamingHydrator); ok {
		pre = s.newBlobPrefetch(ctx, scope.Organization)
		defer pre.stop()
		if located, err = streaming.HydrateStreaming(pre.ctx, scope, cs, pre.start); err != nil {
			return nil, pre.failure(err)
		}
	} else if located, err = s.Baseline.Hydrate(ctx, scope, cs); err != nil {
		return nil, err
	}
	inlineLeads := s.HydratesLeads()
	// The store can share one lead across many hits. Keep only the cut
	// text per distinct lead, leaving its canonical descriptor untouched.
	var leadText map[*Located]string
	if inlineLeads {
		for i := range cs {
			lead := located[i].Lead
			if lead == nil {
				continue
			}
			if leadText == nil {
				leadText = make(map[*Located]string)
			}
			leadText[lead] = lead.Segment.Text
		}
	}
	readBlobs, err := s.excerpts(ctx, scope.Organization, located, leadText, pre)
	if err != nil {
		return nil, err
	}
	// A prefetched read may have admitted its blob to BlobCache before the
	// excerpt pass looked it up: it was still read from canonical storage.
	readBlobs = readBlobs || pre.readAny()
	out := make(map[int]T, len(located))
	for i := range cs {
		l, ok := located[i]
		if !ok {
			continue
		}
		l.applyTranscript(decodeTranscript(l.Transcript))
		if inlineLeads && cs[i].IncludeLead && l.Segment.Derivation.Ordinal > 0 {
			lead := &Lead{}
			if l.Lead != nil && l.Lead.Segment.ID != l.Segment.ID {
				lead.SegmentID, lead.Text = l.Lead.Segment.ID, leadText[l.Lead]
			}
			l.Hydrated.Lead = lead
		}
		out[i] = store(l.Hydrated)
	}
	atomicLookup := true
	if checker, ok := s.Baseline.(HydrationAtomicityChecker); ok {
		atomicLookup = checker.HydrateIsAtomic(ctx, len(cs))
	}
	if len(out) == 0 || (!readBlobs && !readLeadCopies.Load() && atomicLookup) {
		return out, nil
	}

	// In a dense result the lookup and recheck share candidate indexes.
	// Allocate a compact request and index map only when some were hidden.
	recheck := cs
	var indexes []int
	if len(out) != len(cs) {
		recheck = make([]Candidate, 0, len(out))
		indexes = make([]int, 0, len(out))
		for i := range cs {
			if _, ok := out[i]; ok {
				indexes = append(indexes, i)
				recheck = append(recheck, cs[i])
			}
		}
	}
	still, err := s.RecheckHydration(ctx, scope, recheck)
	if err != nil {
		return nil, err
	}
	for j := range recheck {
		if !still[j] {
			i := j
			if indexes != nil {
				i = indexes[j]
			}
			delete(out, i)
		}
	}
	return out, nil
}

func (l *Located) applyTranscript(transcript transcriptMetadata) {
	segment := &l.Segment
	audio := l.Media
	if audio == nil || audio.Modality != ModalityAudio {
		audio = l.TranscriptAudio
	}
	if anchor := transcript.audioAnchor(*segment, audio != nil); anchor != nil {
		segment.Derivation.Temporal = anchor
		if audio != nil {
			segment.Derivation.Modality = ModalityAudio
			l.Media = audio
		}
	}
	if l.Media != nil && l.Media.Modality == ModalityAudio && transcript.DurationMS != nil && *transcript.DurationMS > 0 {
		media := *l.Media
		// transcript may be cached: each hydration owns its duration.
		durationMS := *transcript.DurationMS
		media.DurationMS = &durationMS
		l.Media = &media
	}
}

// HydratesLeads reports whether Hydrate resolves Candidate.IncludeLead inline,
// so callers need no separate LeadSegments lookup and lead hydration.
func (s Hydrator) HydratesLeads() bool {
	h, ok := s.Baseline.(LeadHydrator)
	return ok && h.HydratesLeads()
}

// RecheckHydration verifies currentness and access without rereading Parts.
func (s Hydrator) RecheckHydration(ctx context.Context, scope corpus.Scope, candidates []Candidate) (map[int]bool, error) {
	if err := scope.Require(corpus.ActionContentHydrate); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if guard, ok := s.Baseline.(HydrationRechecker); ok {
		return guard.RecheckHydration(ctx, scope, candidates)
	}
	hydrated, err := s.Baseline.Hydrate(ctx, scope, candidates)
	if err != nil {
		return nil, err
	}
	still := make(map[int]bool, len(hydrated))
	for i := range hydrated {
		still[i] = true
	}
	return still, nil
}

// LeadSegments resolves the opening (lowest-ordinal) text segment ID per
// segmentation when the underlying BaselineRepository supports it.
func (s Hydrator) LeadSegments(ctx context.Context, scope corpus.Scope, refs []LeadSegmentRef) (map[string]string, error) {
	if err := scope.Require(corpus.ActionContentHydrate); err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return map[string]string{}, nil
	}
	locator, ok := s.Baseline.(LeadSegmentLocator)
	if !ok {
		return map[string]string{}, nil
	}
	return locator.LeadSegments(ctx, scope.Organization, refs)
}
