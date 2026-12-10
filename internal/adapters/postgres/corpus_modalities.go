package postgres

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	corpusModalityCacheTTL         = 250 * time.Millisecond
	corpusModalityCacheEntries     = 256
	corpusModalityReadyPositiveTTL = 60 * time.Second
	corpusModalityReadyNegativeTTL = 30 * time.Second
)

var errCorpusModalityLoadInterrupted = errors.New("corpus modality load did not complete")

type corpusModalityKey struct {
	organization string
	corpusID     string
}

type corpusModalityEntry struct {
	key        corpusModalityKey
	state      content.CorpusModalityState
	expires    time.Time
	referenced atomic.Bool
}

type corpusModalityFastMap map[corpusModalityKey]*corpusModalityEntry

type corpusModalityFlight struct {
	revision  uint64
	done      chan struct{}
	state     content.CorpusModalityState
	err       error
	current   bool
	abandoned bool
}

type corpusModalityReadyFlight struct {
	done      chan struct{}
	ready     bool
	err       error
	abandoned bool
}

// CorpusModalityStore resolves authoritative per-Corpus modality bitmasks from
// PostgreSQL using the partial indexes and triggers installed by
// scripts/prepare_record_modality_masks.sql. When those indexes or triggers are
// absent, or when any eligible record has an unknown or conflicted mask, it
// conservatively reports Known=false so searches retain the modality filter.
//
// Cache hits read an immutable snapshot map lock-free; concurrent misses share
// one load. CorpusModalitiesCurrent always queries PostgreSQL directly to
// fence unfiltered searches against concurrent ingestion of a new modality.
type CorpusModalityStore struct {
	Pool *pgxpool.Pool

	// Test hooks (nil in production).
	now     func() time.Time
	readyFn func(context.Context) (bool, error)
	loadFn  func(context.Context, string, []string) (map[string]content.CorpusModalityState, error)

	fast          atomic.Pointer[corpusModalityFastMap]
	activeFlights atomic.Int64

	mu           sync.Mutex
	cache        map[corpusModalityKey]*list.Element
	lru          list.List
	flights      map[corpusModalityKey]*corpusModalityFlight
	revision     uint64
	readyChecked time.Time
	ready        bool
	readyFlight  *corpusModalityReadyFlight
}

var (
	_ content.CorpusModalityResolver = (*CorpusModalityStore)(nil)
	_ content.CorpusModalityObserver = (*CorpusModalityStore)(nil)
)

func (s *CorpusModalityStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// CorpusModalities returns the Corpus's modality bitmask, serving warm hits
// lock-free from the short-lived snapshot cache.
func (s *CorpusModalityStore) CorpusModalities(ctx context.Context, org, corpusID string) (content.CorpusModalityState, error) {
	if s == nil || org == "" || corpusID == "" || (s.Pool == nil && s.loadFn == nil) {
		return content.CorpusModalityState{}, nil
	}
	key := corpusModalityKey{organization: org, corpusID: corpusID}
	for {
		now := s.clock()
		if m := s.fast.Load(); m != nil {
			if entry := (*m)[key]; entry != nil && now.Before(entry.expires) {
				if !entry.referenced.Load() {
					entry.referenced.Store(true)
				}
				return entry.state, nil
			}
		}
		ready, err := s.ensureReady(ctx)
		if err != nil {
			return content.CorpusModalityState{}, err
		}
		if !ready {
			return content.CorpusModalityState{}, nil
		}

		s.mu.Lock()
		now = s.clock()
		if e, ok := s.cache[key]; ok {
			if entry := e.Value.(*corpusModalityEntry); now.Before(entry.expires) {
				s.lru.MoveToFront(e)
				s.mu.Unlock()
				return entry.state, nil
			}
		}
		f := s.flights[key]
		lead := f == nil || f.revision != s.revision
		if lead {
			f = &corpusModalityFlight{revision: s.revision, done: make(chan struct{})}
			if s.flights == nil {
				s.flights = make(map[corpusModalityKey]*corpusModalityFlight)
			}
			s.flights[key] = f
			s.activeFlights.Add(1)
		}
		s.mu.Unlock()

		if lead {
			go s.fly(ctx, key, f, now)
		}
		select {
		case <-f.done:
		case <-ctx.Done():
			return content.CorpusModalityState{}, ctx.Err()
		}
		if f.current {
			return f.state, nil
		}
		if f.err != nil && !f.abandoned {
			return content.CorpusModalityState{}, f.err
		}
		if err := ctx.Err(); err != nil {
			return content.CorpusModalityState{}, err
		}
	}
}

// CorpusModalitiesCurrent verifies directly against PostgreSQL that every
// Corpus in expected still has Known=true and a modality mask covered by
// expected[corpusID]. Any mismatch invalidates the local cache entry.
func (s *CorpusModalityStore) CorpusModalitiesCurrent(ctx context.Context, org string, expected map[string]uint8) (bool, error) {
	if len(expected) == 0 {
		return true, nil
	}
	if s == nil || org == "" || (s.Pool == nil && s.loadFn == nil) {
		return false, nil
	}
	ready, err := s.ensureReady(ctx)
	if err != nil {
		return false, err
	}
	if !ready {
		for corpusID := range expected {
			s.invalidate(corpusModalityKey{organization: org, corpusID: corpusID})
		}
		return false, nil
	}
	corpora := make([]string, 0, len(expected))
	for corpusID := range expected {
		corpora = append(corpora, corpusID)
	}
	slices.Sort(corpora)
	live, err := s.loadBatch(ctx, org, corpora)
	if err != nil {
		return false, err
	}
	current := true
	for _, corpusID := range corpora {
		reqMask := expected[corpusID]
		state := live[corpusID]
		if !state.Known || !content.ModalityMaskCovers(reqMask, state.Mask) {
			current = false
			s.invalidate(corpusModalityKey{organization: org, corpusID: corpusID})
		}
	}
	return current, nil
}

// ObserveCorpusModalities immediately invalidates the cached mask for
// (org, corpusID) whenever an in-process projection write introduces a modality
// bit not already present in the cached entry. Common writes of an already
// known modality (e.g., text into a text-only corpus) return lock-free.
func (s *CorpusModalityStore) ObserveCorpusModalities(org, corpusID string, mask uint8) {
	if s == nil || org == "" || corpusID == "" || mask == 0 {
		return
	}
	key := corpusModalityKey{organization: org, corpusID: corpusID}
	if s.activeFlights.Load() == 0 {
		m := s.fast.Load()
		if m == nil {
			return
		}
		entry := (*m)[key]
		if entry == nil || !entry.state.Known || (entry.state.Mask&mask) == mask {
			return
		}
	}
	s.invalidate(key)
}

func (s *CorpusModalityStore) invalidate(key corpusModalityKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revision++
	if e, ok := s.cache[key]; ok {
		s.lru.Remove(e)
		delete(s.cache, key)
		s.publishFast()
	}
}

// InvalidateReadiness clears the cached readiness check so the next query
// re-inspects PostgreSQL's partial indexes and triggers.
func (s *CorpusModalityStore) InvalidateReadiness() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.readyChecked = time.Time{}
	s.ready = false
	s.revision++
	clear(s.cache)
	s.lru.Init()
	s.publishFast()
	s.mu.Unlock()
}

func (s *CorpusModalityStore) fly(ctx context.Context, key corpusModalityKey, f *corpusModalityFlight, start time.Time) {
	panicking := true
	defer func() {
		if panicking {
			r := recover()
			slog.ErrorContext(ctx, "corpus modality load panicked", "panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
			f.state, f.err, f.abandoned = content.CorpusModalityState{}, errCorpusModalityLoadInterrupted, false
		}
		s.mu.Lock()
		if s.flights[key] == f {
			delete(s.flights, key)
		}
		if f.err == nil && s.revision == f.revision {
			f.current = true
			s.storeLocked(key, f.state, start.Add(corpusModalityCacheTTL))
		}
		s.mu.Unlock()
		s.activeFlights.Add(-1)
		close(f.done)
	}()
	loaded, err := s.loadBatch(ctx, key.organization, []string{key.corpusID})
	f.err = err
	if err == nil {
		f.state = loaded[key.corpusID]
	}
	f.abandoned = f.err != nil && ctx.Err() != nil
	panicking = false
}

func (s *CorpusModalityStore) storeLocked(key corpusModalityKey, state content.CorpusModalityState, expires time.Time) {
	entry := &corpusModalityEntry{key: key, state: state, expires: expires}
	if e, ok := s.cache[key]; ok {
		e.Value = entry
		s.lru.MoveToFront(e)
		s.publishFast()
		return
	}
	now := s.clock()
	chances := len(s.cache)
	for e := s.lru.Back(); e != nil; e = s.lru.Back() {
		cold := e.Value.(*corpusModalityEntry)
		if !now.Before(cold.expires) {
			s.lru.Remove(e)
			delete(s.cache, cold.key)
			continue
		}
		if len(s.cache) < corpusModalityCacheEntries {
			break
		}
		if chances > 0 && cold.referenced.Swap(false) {
			chances--
			s.lru.MoveToFront(e)
			continue
		}
		s.lru.Remove(e)
		delete(s.cache, cold.key)
	}
	if s.cache == nil {
		s.cache = make(map[corpusModalityKey]*list.Element)
	}
	s.cache[key] = s.lru.PushFront(entry)
	s.publishFast()
}

func (s *CorpusModalityStore) publishFast() {
	if len(s.cache) == 0 {
		s.fast.Store(nil)
		return
	}
	next := make(corpusModalityFastMap, len(s.cache))
	for k, e := range s.cache {
		next[k] = e.Value.(*corpusModalityEntry)
	}
	s.fast.Store(&next)
}

func (s *CorpusModalityStore) ensureReady(ctx context.Context) (bool, error) {
	for {
		now := s.clock()
		s.mu.Lock()
		if !s.readyChecked.IsZero() {
			ttl := corpusModalityReadyNegativeTTL
			if s.ready {
				ttl = corpusModalityReadyPositiveTTL
			}
			if now.Before(s.readyChecked.Add(ttl)) {
				ready := s.ready
				s.mu.Unlock()
				return ready, nil
			}
		}
		f := s.readyFlight
		lead := f == nil
		if lead {
			f = &corpusModalityReadyFlight{done: make(chan struct{})}
			s.readyFlight = f
		}
		s.mu.Unlock()

		if lead {
			go func() {
				panicking := true
				defer func() {
					if panicking {
						r := recover()
						slog.ErrorContext(ctx, "corpus modality readiness check panicked", "panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
						f.ready, f.err, f.abandoned = false, errCorpusModalityLoadInterrupted, false
					}
					s.mu.Lock()
					if s.readyFlight == f {
						s.readyFlight = nil
					}
					if f.err == nil {
						s.ready = f.ready
						s.readyChecked = s.clock()
					}
					s.mu.Unlock()
					close(f.done)
				}()
				if s.readyFn != nil {
					f.ready, f.err = s.readyFn(ctx)
				} else {
					f.ready, f.err = s.checkModalityIndexesReady(ctx)
				}
				f.abandoned = f.err != nil && ctx.Err() != nil
				panicking = false
			}()
		}
		select {
		case <-f.done:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		if f.err == nil || !f.abandoned {
			return f.ready, f.err
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
}

// corpusModalityReadySQL confirms that all 6 partial indexes and all 6 sync
// triggers from scripts/prepare_record_modality_masks.sql are installed and
// valid in the active schema before any O(1) partial-index probe runs.
const corpusModalityReadySQL = `SELECT
 (SELECT count(*)=6 FROM pg_index i
  JOIN pg_class c ON c.oid=i.indexrelid
  JOIN pg_namespace n ON n.oid=c.relnamespace
  WHERE n.nspname=current_schema()
    AND i.indisvalid AND i.indisready
    AND ((i.indrelid=to_regclass('records') AND c.relname = ANY(ARRAY[
      'records_catalog_text_id',
      'records_catalog_image_id',
      'records_catalog_audio_id',
      'records_catalog_video_id',
      'records_catalog_modality_pending_id'
    ])) OR (i.indrelid=to_regclass('version_blob_parts') AND c.relname='version_blob_parts_catalog_audio')))
 AND
 (SELECT count(*)=6 FROM pg_trigger t
  WHERE t.tgenabled='O' AND NOT t.tgisinternal AND (
    (t.tgrelid=to_regclass('records') AND t.tgname='record_catalog_modality_current')
    OR (t.tgrelid=to_regclass('projection_coverage') AND t.tgname = ANY(ARRAY[
      'record_catalog_modality_collect_insert',
      'record_catalog_modality_collect_delete',
      'record_catalog_modality_collect_update',
      'record_catalog_modality_collect_truncate'
    ]))
    OR (t.tgrelid=to_regclass('record_modality_coverage_batches') AND t.tgname='record_catalog_modality_coverage')
  ))`

func (s *CorpusModalityStore) checkModalityIndexesReady(ctx context.Context) (bool, error) {
	var ready bool
	err := database(ctx, s.Pool).QueryRow(ctx, corpusModalityReadySQL).Scan(&ready)
	return ready, err
}

// corpusModalityProbeSQL computes the authoritative modality bitmask for every
// requested Corpus using strictly bounded O(1) partial-index probes:
//   - records_catalog_modality_pending_id (bounded to 129 rows so a small number
//     of quarantined records with current_version_id IS NULL never disable the
//     optimization, while any live NULL mask or unbackfilled corpus marks Known=false)
//   - record_modality_conflicts (bounded to 129 org entries)
//   - records_catalog_{text,image,audio,video}_id (LIMIT 1 each)
//   - version_blob_parts_catalog_audio (bounded to 129 org entries)
const corpusModalityProbeSQL = `WITH org_conflicts AS MATERIALIZED (
 SELECT version_id FROM record_modality_conflicts
 WHERE organization=$1
 ORDER BY version_id LIMIT 129
), audio_parts AS MATERIALIZED (
 SELECT DISTINCT version_id FROM version_blob_parts
 WHERE organization=$1 AND lower(media_type) LIKE 'audio/%'
 ORDER BY version_id LIMIT 129
), org_flags AS MATERIALIZED (
 SELECT (SELECT count(*)=129 FROM org_conflicts) AS dense_conflicts,
        (SELECT count(*)=129 FROM audio_parts) AS dense_audio
)
SELECT req.corpus_id,
 (SELECT (count(*)=129) OR COALESCE(bool_or(current_version_id IS NOT NULL),false)
  FROM (
   SELECT current_version_id FROM records
   WHERE organization=$1 AND corpus_id=req.corpus_id AND current_modality_mask IS NULL
   ORDER BY id COLLATE "C" LIMIT 129
  ) pending),
 f.dense_conflicts OR EXISTS(
  SELECT 1 FROM org_conflicts oc
  JOIN record_versions v ON (v.organization,v.id)=($1,oc.version_id)
  JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
  WHERE r.corpus_id=req.corpus_id LIMIT 1
 ),
 f.dense_audio,
 EXISTS(SELECT 1 FROM records WHERE organization=$1 AND corpus_id=req.corpus_id AND (current_modality_mask & 1) <> 0 LIMIT 1),
 EXISTS(SELECT 1 FROM records WHERE organization=$1 AND corpus_id=req.corpus_id AND (current_modality_mask & 2) <> 0 LIMIT 1),
 EXISTS(SELECT 1 FROM records WHERE organization=$1 AND corpus_id=req.corpus_id AND (current_modality_mask & 4) <> 0 LIMIT 1),
 EXISTS(SELECT 1 FROM records WHERE organization=$1 AND corpus_id=req.corpus_id AND (current_modality_mask & 8) <> 0 LIMIT 1),
 EXISTS(
  SELECT 1 FROM audio_parts ap
  JOIN record_versions v ON (v.organization,v.id)=($1,ap.version_id)
  JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
  WHERE r.corpus_id=req.corpus_id LIMIT 1
 )
FROM unnest($2::text[]) req(corpus_id)
CROSS JOIN org_flags f`

func (s *CorpusModalityStore) loadBatch(ctx context.Context, org string, corpora []string) (map[string]content.CorpusModalityState, error) {
	if s.loadFn != nil {
		return s.loadFn(ctx, org, corpora)
	}
	rows, err := database(ctx, s.Pool).Query(ctx, corpusModalityProbeSQL, org, corpora)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]content.CorpusModalityState, len(corpora))
	for rows.Next() {
		var (
			corpusID     string
			hasPending   bool
			hasConflicts bool
			denseAudio   bool
			hasText      bool
			hasImage     bool
			hasAudio     bool
			hasVideo     bool
			hasAudioPart bool
		)
		if err := rows.Scan(&corpusID, &hasPending, &hasConflicts, &denseAudio, &hasText, &hasImage, &hasAudio, &hasVideo, &hasAudioPart); err != nil {
			return nil, err
		}
		if hasPending || hasConflicts || denseAudio {
			out[corpusID] = content.CorpusModalityState{Known: false}
			continue
		}
		var mask uint8
		if hasText {
			mask |= content.ModalityMaskText
		}
		if hasImage {
			mask |= content.ModalityMaskImage
		}
		if hasAudio || hasAudioPart {
			mask |= content.ModalityMaskAudio
		}
		if hasVideo {
			mask |= content.ModalityMaskVideo
		}
		out[corpusID] = content.CorpusModalityState{Mask: mask, Known: mask != 0}
	}
	return out, rows.Err()
}
