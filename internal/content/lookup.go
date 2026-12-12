package content

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"sync"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
)

// LookupEntry names one Record of a batched lookup and, when VersionID is
// set, one of its Versions.
type LookupEntry struct {
	RecordID, VersionID string
}

// LookupResult answers one LookupEntry exactly as Record, then Version, answer
// it: Err is the Record's error, or else the Version's. Version is set only
// when the entry names one and both reads succeed.
type LookupResult struct {
	Record  Record
	Version *Version
	Err     error
}

// lookupReadConcurrency bounds the per-entry reads of one lookup that run at
// the same time: Version artifact groups, and the Record and Version metadata
// reads of a store without batched reads.
const lookupReadConcurrency = 64

// lookupRelationConcurrency bounds the Versions of one lookup resolving their
// Relations at the same time. Each resolution queries the database, so a
// lookup holds at most as many pool connections for them as the per-entry
// reads it replaces did.
const lookupRelationConcurrency = 8

// Lookup reads many entries with the caller's scope and principals, each
// answered as the single Record and Version reads would answer it, through
// the same scope and archive checks. A store with batched reads costs one
// Record and one Version read for the whole lookup; each distinct Corpus's
// archive visibility is read once; and Version Blobs are read concurrently
// through BlobCache. Version metadata is read beside the Records, but no
// Version Blob is read, nor Relation resolved, for an entry whose Record is
// refused or absent. A read that panics answers the entries depending on it
// content_unavailable.
func (s Service) Lookup(ctx context.Context, scope corpus.Scope, entries []LookupEntry) []LookupResult {
	out := make([]LookupResult, len(entries))
	if err := scope.Require(corpus.ActionContentRecord); err != nil {
		for i := range out {
			out[i].Err = err
		}
		return out
	}
	org := scope.Organization
	recordIDs := make([]string, 0, len(entries))
	var refs []VersionRef
	seenRecord, seenRef := map[string]bool{}, map[VersionRef]bool{}
	for _, e := range entries {
		if !seenRecord[e.RecordID] {
			seenRecord[e.RecordID] = true
			recordIDs = append(recordIDs, e.RecordID)
		}
		if ref := (VersionRef{e.RecordID, e.VersionID}); e.VersionID != "" && !seenRef[ref] {
			seenRef[ref] = true
			refs = append(refs, ref)
		}
	}
	versionErr := scope.Require(corpus.ActionContentVersion)
	if versionErr != nil {
		refs = nil
	}
	// The Record and Version metadata reads are independent: they run at once.
	var records map[string]lookupRead[Record]
	var stored map[VersionRef]lookupRead[StoredVersion]
	var wg sync.WaitGroup
	if len(refs) > 0 {
		wg.Go(func() { stored = s.lookupStoredVersions(ctx, org, refs) })
	}
	records, visible := s.lookupRecords(ctx, org, recordIDs)
	wg.Wait()
	for id, r := range records {
		r.value, r.err = scopedRecord(scope, r.value, r.err)
		records[id] = r
	}
	for ref, v := range stored {
		v.value, v.err = scopedVersion(scope, v.value, v.err)
		stored[ref] = v
	}

	// Read only the Corpora whose visibility was not inlined by the Record store.
	corpora := map[string]bool{}
	for _, r := range records {
		if _, known := visible[r.value.Source.CorpusID]; r.err == nil && !known {
			corpora[r.value.Source.CorpusID] = true
		}
	}
	for ref, v := range stored {
		if _, known := visible[v.value.CorpusID]; !known && records[ref.RecordID].err == nil && v.err == nil {
			corpora[v.value.CorpusID] = true
		}
	}
	if len(corpora) > 0 {
		fallback := s.lookupVisibleCorpora(ctx, org, corpora)
		if visible == nil {
			visible = fallback
		} else {
			maps.Copy(visible, fallback)
		}
	}
	recordErr := func(id string) error {
		if r := records[id]; r.err != nil {
			return r.err
		}
		return visible[records[id].value.Source.CorpusID]
	}

	// Versions of readable Records read their Blobs, once per distinct Version.
	versions := map[VersionRef]*lookupRead[Version]{}
	var pending []VersionRef
	for _, ref := range refs {
		if recordErr(ref.RecordID) != nil {
			continue
		}
		v := stored[ref]
		if v.err == nil {
			v.err = visible[v.value.CorpusID]
		}
		versions[ref] = &lookupRead[Version]{err: v.err}
		if v.err == nil {
			pending = append(pending, ref)
		}
	}
	// Resolvers that support lookup-wide batching get one call after all
	// manifests have been verified. Other resolvers keep per-Version outcomes.
	batch, canBatch := s.Relations.(batchRelationResolver)
	relationSlots := make(chan struct{}, lookupRelationConcurrency)
	var resolving sync.WaitGroup
	forEachBounded(len(pending), func(i int) {
		ref := pending[i]
		read := versions[ref]
		defer recoverLookupRead(ctx, "version", &read.err)
		v, manifest, err := s.readVersionArtifacts(ctx, org, stored[ref].value)
		if err != nil {
			read.err = err
			return
		}
		if canBatch || len(manifest.Relations) == 0 {
			read.value = versionWithRelations(ref.RecordID, ref.ID, v, manifest, []ResolvedRelation{})
			return
		}
		resolving.Go(func() {
			defer recoverLookupRead(ctx, "relations", &read.err)
			select {
			case relationSlots <- struct{}{}:
				defer func() { <-relationSlots }()
			case <-ctx.Done():
				read.err = ctx.Err()
				return
			}
			read.value, read.err = s.finishVersion(ctx, scope, ref.RecordID, ref.ID, v, manifest)
		})
	})
	resolving.Wait()
	if canBatch {
		resolveLookupRelations(ctx, scope, batch, pending, versions)
	}

	for i, e := range entries {
		if err := recordErr(e.RecordID); err != nil {
			out[i].Err = err
			continue
		}
		out[i].Record = records[e.RecordID].value
		if e.VersionID == "" {
			continue
		}
		if versionErr != nil {
			out[i] = LookupResult{Err: versionErr}
			continue
		}
		read := versions[VersionRef{e.RecordID, e.VersionID}]
		if read.err != nil {
			out[i] = LookupResult{Err: read.err}
			continue
		}
		v := read.value
		out[i].Version = &v
	}
	return out
}

func resolveLookupRelations(ctx context.Context, scope corpus.Scope, batch batchRelationResolver, refs []VersionRef, versions map[VersionRef]*lookupRead[Version]) {
	var sources [][]Relation
	var related []*lookupRead[Version]
	for _, ref := range refs {
		read := versions[ref]
		if read.err == nil && len(read.value.Manifest.Relations) > 0 {
			sources = append(sources, read.value.Manifest.Relations)
			related = append(related, read)
		}
	}
	if len(sources) == 0 {
		return
	}
	var resolved []RelationRead
	var err error
	func() {
		defer recoverLookupRead(ctx, "relations batch", &err)
		resolved, err = batch.ResolveBatch(ctx, scope, sources)
		if err == nil && len(resolved) != len(sources) {
			err = errors.New("relation resolution incomplete")
		}
	}()
	for i, read := range related {
		read.err = err
		if err != nil {
			continue
		}
		read.err = resolved[i].Err
		if read.err == nil {
			if len(resolved[i].Relations) != len(sources[i]) {
				read.err = errors.New("relation resolution incomplete")
				continue
			}
			read.value.Relations = resolved[i].Relations
		}
	}
}

// lookupRead is the outcome of one read of a lookup.
type lookupRead[T any] struct {
	value T
	err   error
}

// lookupRecords reads the distinct Records ids, in one batch when the store
// can. An absent Record reads corpus.ErrNotFound, as Record does.
func (s Service) lookupRecords(ctx context.Context, org string, ids []string) (map[string]lookupRead[Record], map[string]error) {
	var visible map[string]error
	var read func() (map[string]Record, error)
	if b, ok := s.RecordStore.(lookupRecordReader); ok && s.Corpora != nil {
		read = func() (map[string]Record, error) {
			found, corpora, err := b.LookupRecordsByID(ctx, s.Corpora, org, ids)
			visible = corpora
			return found, err
		}
	} else if b, ok := s.RecordStore.(batchRecordReader); ok {
		read = func() (map[string]Record, error) { return b.RecordsByID(ctx, org, ids) }
	}
	var batch func() (map[string]lookupRead[Record], error)
	if read != nil {
		batch = func() (map[string]lookupRead[Record], error) {
			found, err := read()
			out := make(map[string]lookupRead[Record], len(found))
			for id, r := range found {
				out[id] = lookupRead[Record]{value: r}
			}
			return out, err
		}
	}
	records := lookupMany(ctx, "record", ids, batch, func(id string) (Record, error) {
		return s.RecordStore.Record(ctx, org, id)
	})
	return records, visible
}

// lookupStoredVersions reads the distinct Versions refs, in one batch when the
// store can. An absent Version reads corpus.ErrNotFound, as Version does.
func (s Service) lookupStoredVersions(ctx context.Context, org string, refs []VersionRef) map[VersionRef]lookupRead[StoredVersion] {
	var batch func() (map[VersionRef]lookupRead[StoredVersion], error)
	if b, ok := s.Versions.(batchVersionReader); ok {
		batch = func() (map[VersionRef]lookupRead[StoredVersion], error) {
			found, err := b.VersionsByID(ctx, org, refs)
			out := make(map[VersionRef]lookupRead[StoredVersion], len(found))
			for ref, v := range found {
				out[ref] = lookupRead[StoredVersion]{value: v.Version, err: v.Err}
			}
			return out, err
		}
	}
	return lookupMany(ctx, "version", refs, batch, func(ref VersionRef) (StoredVersion, error) {
		return s.Versions.Version(ctx, org, ref.RecordID, ref.ID)
	})
}

// lookupMany reads the distinct keys with batch when it is set, else with
// single per key on bounded goroutines. A key the batch omits reads
// corpus.ErrNotFound; a failed or panicking batch fails every key, and a
// panicking single read fails its own key, content_unavailable.
func lookupMany[K comparable, V any](ctx context.Context, read string, keys []K, batch func() (map[K]lookupRead[V], error), single func(K) (V, error)) map[K]lookupRead[V] {
	out := make(map[K]lookupRead[V], len(keys))
	if batch != nil {
		var found map[K]lookupRead[V]
		var err error
		func() {
			defer recoverLookupRead(ctx, read+" batch", &err)
			found, err = batch()
		}()
		for _, k := range keys {
			r, ok := found[k]
			switch {
			case err != nil:
				r = lookupRead[V]{err: err}
			case !ok:
				r = lookupRead[V]{err: corpus.ErrNotFound}
			}
			out[k] = r
		}
		return out
	}
	reads := make([]lookupRead[V], len(keys))
	forEachBounded(len(keys), func(i int) {
		defer recoverLookupRead(ctx, read, &reads[i].err)
		reads[i].value, reads[i].err = single(keys[i])
	})
	for i, k := range keys {
		out[k] = reads[i]
	}
	return out
}

// lookupVisibleCorpora reads the archive visibility of each Corpus once, as
// visibleCorpus does: nil when visible.
func (s Service) lookupVisibleCorpora(ctx context.Context, org string, corpora map[string]bool) map[string]error {
	ids := make([]string, 0, len(corpora))
	for id := range corpora {
		ids = append(ids, id)
	}
	errs := make([]error, len(ids))
	forEachBounded(len(ids), func(i int) {
		defer recoverLookupRead(ctx, "corpus", &errs[i])
		errs[i] = s.visibleCorpus(ctx, org, ids[i])
	})
	out := make(map[string]error, len(ids))
	for i, id := range ids {
		out[id] = errs[i]
	}
	return out
}

// forEachBounded runs f(0..n-1) on at most lookupReadConcurrency goroutines
// and waits for all of them.
func forEachBounded(n int, f func(int)) {
	if n == 1 {
		f(0)
		return
	}
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(lookupReadConcurrency, n) {
		wg.Go(func() {
			for i := range next {
				f(i)
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
}

// recoverLookupRead turns a panicking lookup read into content_unavailable:
// no net/http recovery reaches a lookup's read goroutines. Only the panic's
// type and stack are logged, never its value, which may quote Record
// identifiers, content or credentials.
func recoverLookupRead(ctx context.Context, read string, err *error) {
	if r := recover(); r != nil {
		slog.ErrorContext(ctx, "record lookup read panicked",
			"component", "lookup",
			"read", read,
			"panic_type", fmt.Sprintf("%T", r),
			"stack", string(debug.Stack()),
		)
		*err = publicerr.ContentUnavailable
	}
}
