package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

func TestModalityOmitPerfCorpusModalityStoreUnit(t *testing.T) {
	t.Run("unready database returns Known=false without probing records", func(t *testing.T) {
		var readyCalls, loadCalls atomic.Int32
		now := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		store := &CorpusModalityStore{
			now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			readyFn: func(context.Context) (bool, error) {
				readyCalls.Add(1)
				return false, nil
			},
			loadFn: func(context.Context, string, []string) (map[string]content.CorpusModalityState, error) {
				loadCalls.Add(1)
				return nil, nil
			},
		}
		st, err := store.CorpusModalities(t.Context(), "org", "c1")
		if err != nil || st.Known {
			t.Fatalf("got (%+v, %v), want Known=false, nil", st, err)
		}
		if loadCalls.Load() != 0 {
			t.Fatalf("loadFn called %d times when indexes unready, want 0", loadCalls.Load())
		}
		// Cached negative readiness suppresses repeat catalog checks within TTL.
		if _, err := store.CorpusModalities(t.Context(), "org", "c2"); err != nil {
			t.Fatal(err)
		}
		if readyCalls.Load() != 1 {
			t.Fatalf("readyCalls = %d, want 1 within negative TTL", readyCalls.Load())
		}
		// Advancing past negative TTL triggers a re-check.
		mu.Lock()
		now = now.Add(corpusModalityReadyNegativeTTL + time.Second)
		mu.Unlock()
		if _, err := store.CorpusModalities(t.Context(), "org", "c2"); err != nil {
			t.Fatal(err)
		}
		if readyCalls.Load() != 2 {
			t.Fatalf("readyCalls = %d, want 2 after negative TTL expiry", readyCalls.Load())
		}
	})

	t.Run("cache hit, TTL expiry, singleflight coalescing, and write observation", func(t *testing.T) {
		var loadCalls atomic.Int32
		var mu sync.Mutex
		now := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
		live := map[string]content.CorpusModalityState{
			"c-text":  {Mask: content.ModalityMaskText, Known: true},
			"c-mixed": {Mask: content.ModalityMaskText | content.ModalityMaskImage, Known: true},
		}
		block := make(chan struct{})
		release := make(chan struct{})
		blocking := true
		store := &CorpusModalityStore{
			now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			readyFn: func(context.Context) (bool, error) { return true, nil },
			loadFn: func(_ context.Context, _ string, corpora []string) (map[string]content.CorpusModalityState, error) {
				n := loadCalls.Add(1)
				mu.Lock()
				shouldBlock := blocking && n == 1
				mu.Unlock()
				if shouldBlock {
					close(block)
					<-release
				}
				mu.Lock()
				defer mu.Unlock()
				out := make(map[string]content.CorpusModalityState, len(corpora))
				for _, cid := range corpora {
					out[cid] = live[cid]
				}
				return out, nil
			},
		}

		// Two concurrent misses coalesce into one load.
		var wg sync.WaitGroup
		results := make([]content.CorpusModalityState, 2)
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], errs[idx] = store.CorpusModalities(t.Context(), "org", "c-text")
			}(i)
		}
		<-block
		// Give the second goroutine a brief moment to join the flight or wait cleanly.
		close(release)
		wg.Wait()
		for i := range 2 {
			if errs[i] != nil || !results[i].Known || results[i].Mask != content.ModalityMaskText {
				t.Fatalf("caller %d got (%+v, %v), want text-only known", i, results[i], errs[i])
			}
		}
		mu.Lock()
		blocking = false
		mu.Unlock()

		// Subsequent warm read hits lock-free fast map (no additional load).
		loadsBefore := loadCalls.Load()
		st, err := store.CorpusModalities(t.Context(), "org", "c-text")
		if err != nil || !st.Known || st.Mask != content.ModalityMaskText {
			t.Fatalf("warm hit got (%+v, %v)", st, err)
		}
		if loadCalls.Load() != loadsBefore {
			t.Fatalf("warm hit triggered load (before=%d, after=%d)", loadsBefore, loadCalls.Load())
		}

		// Observing an already-known modality bit (text) is a lock-free no-op.
		store.ObserveCorpusModalities("org", "c-text", content.ModalityMaskText)
		if _, err := store.CorpusModalities(t.Context(), "org", "c-text"); err != nil {
			t.Fatal(err)
		}
		if loadCalls.Load() != loadsBefore {
			t.Fatalf("observing already-known bit should not evict cache")
		}

		// Observing a NEW modality bit (image) immediately invalidates cache!
		mu.Lock()
		live["c-text"] = content.CorpusModalityState{Mask: content.ModalityMaskText | content.ModalityMaskImage, Known: true}
		mu.Unlock()
		store.ObserveCorpusModalities("org", "c-text", content.ModalityMaskImage)
		st, err = store.CorpusModalities(t.Context(), "org", "c-text")
		if err != nil || !st.Known || st.Mask != (content.ModalityMaskText|content.ModalityMaskImage) {
			t.Fatalf("post-observe read got (%+v, %v), want text|image", st, err)
		}
		if loadCalls.Load() != loadsBefore+1 {
			t.Fatalf("expected 1 reload after new-modality observe, got %d", loadCalls.Load()-loadsBefore)
		}

		// Advance clock past cache TTL and verify refresh.
		loadsBefore = loadCalls.Load()
		mu.Lock()
		now = now.Add(corpusModalityCacheTTL + time.Millisecond)
		mu.Unlock()
		if _, err := store.CorpusModalities(t.Context(), "org", "c-text"); err != nil {
			t.Fatal(err)
		}
		if loadCalls.Load() != loadsBefore+1 {
			t.Fatalf("expected reload after cache TTL expiry")
		}
	})

	t.Run("CorpusModalitiesCurrent bypasses cache and invalidates on second modality", func(t *testing.T) {
		var mu sync.Mutex
		live := map[string]content.CorpusModalityState{
			"c1": {Mask: content.ModalityMaskText, Known: true},
		}
		store := &CorpusModalityStore{
			readyFn: func(context.Context) (bool, error) { return true, nil },
			loadFn: func(_ context.Context, _ string, corpora []string) (map[string]content.CorpusModalityState, error) {
				mu.Lock()
				defer mu.Unlock()
				out := make(map[string]content.CorpusModalityState, len(corpora))
				for _, cid := range corpora {
					out[cid] = live[cid]
				}
				return out, nil
			},
		}
		// Warm cache with text-only.
		st, err := store.CorpusModalities(t.Context(), "org", "c1")
		if err != nil || !st.Known || st.Mask != content.ModalityMaskText {
			t.Fatalf("initial state = (%+v, %v)", st, err)
		}
		// Live state still text-only -> Current returns true.
		ok, err := store.CorpusModalitiesCurrent(t.Context(), "org", map[string]uint8{"c1": content.ModalityMaskText})
		if err != nil || !ok {
			t.Fatalf("Current on unchanged text-only = (%t, %v), want (true, nil)", ok, err)
		}
		// Another worker ingests an image into c1 (local cache still holds text-only!).
		mu.Lock()
		live["c1"] = content.CorpusModalityState{Mask: content.ModalityMaskText | content.ModalityMaskImage, Known: true}
		mu.Unlock()
		ok, err = store.CorpusModalitiesCurrent(t.Context(), "org", map[string]uint8{"c1": content.ModalityMaskText})
		if err != nil || ok {
			t.Fatalf("Current after second modality = (%t, %v), want (false, nil)", ok, err)
		}
		// Cache must now be invalidated so the next lookup immediately sees text|image!
		st, err = store.CorpusModalities(t.Context(), "org", "c1")
		if err != nil || !st.Known || st.Mask != (content.ModalityMaskText|content.ModalityMaskImage) {
			t.Fatalf("post-fence lookup = (%+v, %v), want text|image", st, err)
		}
	})

	t.Run("LRU eviction bounds cache to corpusModalityCacheEntries", func(t *testing.T) {
		store := &CorpusModalityStore{
			readyFn: func(context.Context) (bool, error) { return true, nil },
			loadFn: func(_ context.Context, _ string, corpora []string) (map[string]content.CorpusModalityState, error) {
				out := make(map[string]content.CorpusModalityState, len(corpora))
				for _, cid := range corpora {
					out[cid] = content.CorpusModalityState{Mask: content.ModalityMaskText, Known: true}
				}
				return out, nil
			},
		}
		for i := range corpusModalityCacheEntries + 32 {
			cid := fmt.Sprintf("corpus-%04d", i)
			st, err := store.CorpusModalities(t.Context(), "org", cid)
			if err != nil || !st.Known {
				t.Fatalf("corpus %s: (%+v, %v)", cid, st, err)
			}
		}
		store.mu.Lock()
		size := len(store.cache)
		store.mu.Unlock()
		if size > corpusModalityCacheEntries {
			t.Fatalf("cache size = %d, exceeds bound %d", size, corpusModalityCacheEntries)
		}
	})

	t.Run("error propagation and nil safety", func(t *testing.T) {
		var nilStore *CorpusModalityStore
		if st, err := nilStore.CorpusModalities(t.Context(), "org", "c"); err != nil || st.Known {
			t.Fatalf("nil store CorpusModalities = (%+v, %v)", st, err)
		}
		if ok, err := nilStore.CorpusModalitiesCurrent(t.Context(), "org", map[string]uint8{"c": 1}); err != nil || ok {
			t.Fatalf("nil store CorpusModalitiesCurrent = (%t, %v)", ok, err)
		}
		wantErr := errors.New("boom")
		errStore := &CorpusModalityStore{
			readyFn: func(context.Context) (bool, error) { return true, nil },
			loadFn:  func(context.Context, string, []string) (map[string]content.CorpusModalityState, error) { return nil, wantErr },
		}
		if _, err := errStore.CorpusModalities(t.Context(), "org", "c"); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})
}

// Integration test against PostgreSQL (runs when QUIVR_ADAPTER_CONFIG is configured).
func TestModalityOmitPerfPostgresStore(t *testing.T) {
	ctx := t.Context()
	pool := indexedAdapterPool(t, ctx)
	const org, textCorpus, emptyCorpus = "modality-omit-org", "corpus-text", "corpus-empty"

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
 VALUES($1,$2,$2,'','Text','{}'),($1,$3,$3,'','Empty','{}')`, org, textCorpus, emptyCorpus)
	exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
 VALUES($1,'b','modality-omit-blob','modality-omit-blob',1)`, org)

	store := &CorpusModalityStore{Pool: pool}
	// Before prepare_record_modality_masks.sql is installed, CorpusModalityStore
	// must safely report Known=false without scanning records.
	if st, err := store.CorpusModalities(ctx, org, textCorpus); err != nil || st.Known {
		t.Fatalf("before prepare script: got (%+v, %v), want Known=false", st, err)
	}

	// Install the record modality triggers and partial indexes used in production.
	syncSQL, err := os.ReadFile("../../../scripts/record_catalog_modality_sync.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(string(syncSQL))
	for _, ddl := range []string{
		`CREATE INDEX IF NOT EXISTS records_catalog_text_id ON records (organization,corpus_id,id COLLATE "C") INCLUDE (current_version_id) WHERE (current_modality_mask & 1) <> 0`,
		`CREATE INDEX IF NOT EXISTS records_catalog_image_id ON records (organization,corpus_id,id COLLATE "C") INCLUDE (current_version_id) WHERE (current_modality_mask & 2) <> 0`,
		`CREATE INDEX IF NOT EXISTS records_catalog_audio_id ON records (organization,corpus_id,id COLLATE "C") INCLUDE (current_version_id) WHERE (current_modality_mask & 4) <> 0`,
		`CREATE INDEX IF NOT EXISTS records_catalog_video_id ON records (organization,corpus_id,id COLLATE "C") INCLUDE (current_version_id) WHERE (current_modality_mask & 8) <> 0`,
		`CREATE INDEX IF NOT EXISTS records_catalog_modality_pending_id ON records (organization,corpus_id,id COLLATE "C") WHERE current_modality_mask IS NULL`,
		`CREATE INDEX IF NOT EXISTS version_blob_parts_catalog_audio ON version_blob_parts (organization,version_id) WHERE lower(media_type) LIKE 'audio/%'`,
	} {
		exec(ddl)
	}
	store.InvalidateReadiness()

	// Empty corpus stays Known=false (mask 0).
	if st, err := store.CorpusModalities(ctx, org, emptyCorpus); err != nil || st.Known || st.Mask != 0 {
		t.Fatalf("empty corpus: got (%+v, %v), want {Mask:0, Known:false}", st, err)
	}

	routes := ProjectionStore{Pool: pool}
	if err := routes.BootstrapGeneration(ctx, "ModalityOmitGen", "space"); err != nil {
		t.Fatal(err)
	}
	g, err := routes.Generation(ctx, org, textCorpus)
	if err != nil {
		t.Fatal(err)
	}

	// Seed a text-only record plus a quarantined record (current_version_id IS NULL).
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 VALUES($1,'r1',$2,'public','k1',NULL),($1,'r-quarantined',$2,'public','kq',NULL)`, org, textCorpus)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready)
 VALUES($1,'v1','r1','text','v1',1,'','{}','b','b',true)`, org)
	exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest,modality_mask)
 VALUES($1,'s1','v1','fixture','s1',1)`, org)
	exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,role)
 VALUES($1,'v1',$2,'s1','served')`, org, g.ID)
	exec(`UPDATE records SET current_version_id='v1' WHERE organization=$1 AND id='r1'`, org)

	// Text-only corpus with a quarantined unpromoted record still resolves Known=true, Mask=text.
	st, err := store.CorpusModalities(ctx, org, textCorpus)
	if err != nil || !st.Known || st.Mask != content.ModalityMaskText {
		t.Fatalf("text-only corpus: got (%+v, %v), want {Mask:1, Known:true}", st, err)
	}
	ok, err := store.CorpusModalitiesCurrent(ctx, org, map[string]uint8{textCorpus: content.ModalityMaskText})
	if err != nil || !ok {
		t.Fatalf("CorpusModalitiesCurrent on text-only = (%t, %v), want (true, nil)", ok, err)
	}

	// Ingest a second modality (image): trigger sets current_modality_mask=2 immediately.
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 VALUES($1,'r2',$2,'public','k2',NULL)`, org, textCorpus)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready)
 VALUES($1,'v2','r2','text','v2',1,'','{}','b','b',true)`, org)
	exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest,modality_mask)
 VALUES($1,'s2','v2','fixture','s2',2)`, org)
	exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,role)
 VALUES($1,'v2',$2,'s2','served')`, org, g.ID)
	exec(`UPDATE records SET current_version_id='v2' WHERE organization=$1 AND id='r2'`, org)

	// Live fence immediately detects the new image modality and invalidates cache.
	ok, err = store.CorpusModalitiesCurrent(ctx, org, map[string]uint8{textCorpus: content.ModalityMaskText})
	if err != nil || ok {
		t.Fatalf("CorpusModalitiesCurrent after image ingestion = (%t, %v), want (false, nil)", ok, err)
	}
	st, err = store.CorpusModalities(ctx, org, textCorpus)
	if err != nil || !st.Known || st.Mask != (content.ModalityMaskText|content.ModalityMaskImage) {
		t.Fatalf("mixed corpus: got (%+v, %v), want text|image", st, err)
	}

	// Adding an unbackfilled live record (current_version_id != NULL, current_modality_mask IS NULL)
	// immediately forces Known=false.
	exec(`UPDATE records SET current_modality_mask=NULL WHERE organization=$1 AND id='r1'`, org)
	ok, err = store.CorpusModalitiesCurrent(ctx, org, map[string]uint8{textCorpus: content.ModalityMaskText | content.ModalityMaskImage})
	if err != nil || ok {
		t.Fatalf("CorpusModalitiesCurrent with pending NULL mask = (%t, %v), want (false, nil)", ok, err)
	}
	st, err = store.CorpusModalities(ctx, org, textCorpus)
	if err != nil || st.Known {
		t.Fatalf("pending NULL mask: got (%+v, %v), want Known=false", st, err)
	}
}
