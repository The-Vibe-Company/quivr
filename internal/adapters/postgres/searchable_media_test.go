package postgres_test

import (
	"context"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5/pgxpool"
)

func projectedMediaFixture(tb testing.TB, rtt time.Duration) (leadFixture, content.Service, []content.Candidate, map[int]content.Hydrated, *hydrationReplayTimer) {
	tb.Helper()
	ctx := tb.Context()
	pool := adapterPool(tb, ctx)
	f := newLeadFixture(tb, ctx, pool, 10)
	metrics := &hydrationReplayTimer{rtt: rtt}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = metrics
	observed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(observed.Close)
	blobs := mediaHydrationBlobs{f.objects, metrics}
	reader := content.Service{Baseline: postgres.ProjectionStore{Pool: observed}, Blobs: blobs}
	cs := make([]content.Candidate, 10)
	for i, r := range f.records[:len(cs)] {
		var version string
		if err := pool.QueryRow(ctx, `SELECT current_version_id FROM records WHERE organization=$1 AND id=$2`, f.org, r.id).Scan(&version); err != nil {
			tb.Fatal(err)
		}
		cs[i] = content.Candidate{VersionID: version, SegmentID: r.segments[0].ID, GenerationID: f.generation}
		if i < 2 {
			continue
		}
		// Both a matching Part and an earlier-sorting alternate are present
		// on image hits. Text hits should use the first available image.
		if _, err := pool.Exec(ctx, `INSERT INTO version_blob_parts(organization,version_id,part_key,blob_id,role,media_type,byte_length,sha256,width,height)
 VALUES($1,$2,'photo','image-blob','image','image/png',1,$3,640,480),
       ($1,$2,'alternate','alternate-blob','image','image/jpeg',1,$3,200,100)`, f.org, version, content.Hash([]byte{1})); err != nil {
			tb.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO version_derivatives(organization,version_id,part_key,kind,variant,object_key,media_type,byte_length,sha256,width,height,producer)
 SELECT organization,version_id,part_key,$3,$4,'thumbnail-'||part_key,media_type,byte_length,sha256,width,height,'fixture'
 FROM version_blob_parts WHERE (organization,version_id)=($1,$2)`, f.org, version, content.DerivativeImageRendition, content.VariantThumbnail); err != nil {
			tb.Fatal(err)
		}
		// Simulate a Version published before the image-presence hint.
		if _, err := pool.Exec(ctx, `UPDATE record_versions SET materialized_at=materialized_at + interval '1 microsecond'
 WHERE (organization,id)=($1,$2)`, f.org, version); err != nil {
			tb.Fatal(err)
		}
		if i >= 6 {
			if _, err := pool.Exec(ctx, `UPDATE segments SET part_key='photo', start_offset=0,end_offset=0,text_sha256=$3,
 derivation='{"region":{"coordinate_system":"normalized_bbox","x":0.25,"y":0,"width":0.75,"height":1}}'
 WHERE (organization,id)=($1,$2)`, f.org, cs[i].SegmentID, content.Hash(nil)); err != nil {
				tb.Fatal(err)
			}
		}
	}
	want, err := reader.Hydrate(ctx, f.scope, cs)
	if err != nil || len(want) != len(cs) {
		tb.Fatalf("canonical hydration returned %d/%d matches: %v", len(want), len(cs), err)
	}
	for i := range cs {
		h, ok := want[i]
		if !ok || h.Segment.ID != cs[i].SegmentID || h.VersionID != cs[i].VersionID {
			tb.Fatalf("candidate %d missing canonical identity: %+v", i, h)
		}
		cs[i].Text = h.Segment.Text
		cs[i].DisplayPayload = &content.DisplayPayload{Compact: true, VersionID: cs[i].VersionID}
	}
	return f, reader, cs, want, metrics
}

type mediaHydrationBlobs struct {
	content.Blobs
	metrics *hydrationReplayTimer
}

func (s mediaHydrationBlobs) Read(ctx context.Context, blob content.Blob) ([]byte, error) {
	s.metrics.gets.Add(1)
	return s.Blobs.Read(ctx, blob)
}

func BenchmarkHydrateProjectedMedia(b *testing.B) {
	var rtt time.Duration
	if raw := os.Getenv("QUIVR_HYDRATION_REPLAY_RTT"); raw != "" {
		var err error
		rtt, err = time.ParseDuration(raw)
		if err != nil || rtt < 0 {
			b.Fatalf("invalid QUIVR_HYDRATION_REPLAY_RTT %q", raw)
		}
	}
	f, reader, projected, want, m := projectedMediaFixture(b, rtt)
	b.Run("K10", func(b *testing.B) {
		benchmarkProjectedMedia(b, f, reader, projected, want, m)
	})
	compactProjectedMetadata(b, f, reader, projected, want, false)
	for _, mode := range []string{"K10Compacted", "K10Mixed"} {
		b.Run(mode, func(b *testing.B) {
			if mode == "K10Mixed" {
				projected[2].Text = "unverified projection text"
			}
			benchmarkProjectedMedia(b, f, reader, projected, want, m)
		})
	}
}

func benchmarkProjectedMedia(b *testing.B, f leadFixture, reader content.Service, projected []content.Candidate, want map[int]content.Hydrated, m *hydrationReplayTimer) {
	b.Helper()
	if got, err := reader.Hydrate(b.Context(), f.scope, projected); err != nil || !reflect.DeepEqual(want, got) {
		b.Fatalf("projected hydration diverged from canonical for %d candidates: %v", len(want), err)
	}
	samples := make([]time.Duration, b.N)
	m.exchanges.Store(0)
	m.gets.Store(0)
	b.ResetTimer()
	for i := range samples {
		start := time.Now()
		got, err := reader.Hydrate(b.Context(), f.scope, projected)
		samples[i] = time.Since(start)
		if err != nil || len(got) != len(want) {
			b.Fatalf("hydration returned %d/%d hits: %v", len(got), len(want), err)
		}
	}
	b.StopTimer()
	slices.Sort(samples)
	b.ReportMetric(float64(samples[(len(samples)+1)/2-1].Nanoseconds())/1000, "p50_us")
	b.ReportMetric(float64(samples[(95*len(samples)+99)/100-1].Nanoseconds())/1000, "p95_us")
	b.ReportMetric(float64(m.exchanges.Load())/float64(b.N), "pg_exchange/op")
	b.ReportMetric(float64(m.gets.Load())/float64(b.N), "blob_get/op")
}

// compactProjectedMetadata moves the common metadata of the text and image
// candidates into an extensions object. stub keeps it inline as well.
func compactProjectedMetadata(tb testing.TB, f leadFixture, reader content.Service, projected []content.Candidate, want map[int]content.Hydrated, stub bool) {
	tb.Helper()
	ctx := tb.Context()
	pool := reader.Baseline.(postgres.ProjectionStore).Pool
	blob, err := f.objects.Put(ctx, f.org, []byte(`{"quivr.metadata":{"data":{"language":"en"}}}`))
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
 VALUES($1,'compacted-metadata',$2,$3,$4)`, f.org, blob.Key, blob.SHA256, blob.Size); err != nil {
		tb.Fatal(err)
	}
	for _, i := range []int{0, 6} {
		inline := `{}`
		if stub {
			inline = `{"quivr.metadata":{"data":{"language":"en"}}}`
		}
		updated, err := pool.Exec(ctx, `UPDATE record_versions SET extensions=$3::jsonb,extensions_blob_id='compacted-metadata'
 WHERE (organization,id)=($1,$2)`, f.org, projected[i].VersionID, inline)
		if err != nil || updated.RowsAffected() != 1 {
			tb.Fatalf("compact metadata for candidate %d: %v, %v", i, updated, err)
		}
		h := want[i]
		h.CommonMetadata = []byte(`{"language":"en"}`)
		want[i] = h
	}
}

// Exercise the bounded PostgreSQL path with cold objects and the same
// candidate shape emitted by Weaviate without compactDisplayPayload.
func TestProjectedMediaHydration(t *testing.T) {
	parallelAdapterTest(t)
	// An inline stub spares the extensions object: only the tampered text of
	// the mixed case still reads canonical bytes, and a verified batch reads
	// none and needs no recheck.
	for _, stub := range []bool{false, true} {
		name := "compacted text and image metadata"
		if stub {
			name += " with inline stub"
		}
		t.Run(name, func(t *testing.T) {
			f, reader, projected, want, m := projectedMediaFixture(t, 0)
			compactProjectedMetadata(t, f, reader, projected, want, stub)
			for _, tc := range []struct {
				name                   string
				lookups                int64
				coldGets, coldRechecks int64
				tampered               bool
			}{
				{name: "verified", lookups: 1, coldGets: 1, coldRechecks: 1},
				{name: "mixed fallback", lookups: 2, coldGets: 2, coldRechecks: 1, tampered: true},
			} {
				if stub {
					tc.coldGets--
					tc.coldRechecks = tc.coldGets
				}
				t.Run(tc.name, func(t *testing.T) {
					cs := slices.Clone(projected)
					if tc.tampered {
						cs[2].Text = "unverified projection text"
					}
					reader := reader
					reader.BlobCache = content.NewHydrationBlobCache(1 << 20)
					for _, cold := range []bool{true, false} {
						var gets, rechecks int64
						if cold {
							gets, rechecks = tc.coldGets, tc.coldRechecks
						}
						m.exchanges.Store(0)
						m.gets.Store(0)
						m.rechecks.Store(0)
						got, err := reader.Hydrate(t.Context(), f.scope, cs)
						if err != nil || !reflect.DeepEqual(got, want) {
							t.Fatalf("cold=%t: hydrated %d/%d canonical hits: %v", cold, len(got), len(want), err)
						}
						if pg, blobs, checks := m.exchanges.Load(), m.gets.Load(), m.rechecks.Load(); pg != tc.lookups+rechecks || blobs != gets || checks != rechecks {
							t.Fatalf("cold=%t: %d SQL exchanges, %d Blob GETs, %d rechecks; want %d, %d, %d",
								cold, pg, blobs, checks, tc.lookups+rechecks, gets, rechecks)
						}
					}
				})
			}
			t.Run("image region fallback with projected metadata", func(t *testing.T) {
				version := projected[6].VersionID
				stale := &content.DisplayPayload{Compact: true, VersionID: "old-version", CommonMetadata: []byte(`{"language":"fr"}`)}
				for _, tc := range []struct {
					name, version  string
					display        *content.DisplayPayload
					gets, rechecks int64
				}{
					{"versioned", "", &content.DisplayPayload{Compact: true, VersionID: version, CommonMetadata: want[6].CommonMetadata}, 0, 0},
					{"stale", "", stale, 1, 1},
					{"conflicting versions", version, stale, 1, 1},
					{"empty", "", &content.DisplayPayload{Compact: true, VersionID: version, CommonMetadata: []byte(`{}`)}, 1, 1},
				} {
					t.Run(tc.name, func(t *testing.T) {
						c := projected[6]
						c.VersionID = tc.version
						c.Text = "unverified projection text"
						c.DisplayPayload = tc.display
						m.exchanges.Store(0)
						m.gets.Store(0)
						m.rechecks.Store(0)
						got, err := reader.Hydrate(t.Context(), f.scope, []content.Candidate{c})
						if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], want[6]) {
							t.Fatalf("fallback hydration: got %+v, want %+v, error %v", got, want[6], err)
						}
						if pg, gets, checks := m.exchanges.Load(), m.gets.Load(), m.rechecks.Load(); pg != 2+tc.rechecks || gets != tc.gets || checks != tc.rechecks {
							t.Fatalf("%d SQL exchanges, %d Blob GETs, %d rechecks; want %d, %d, %d",
								pg, gets, checks, 2+tc.rechecks, tc.gets, tc.rechecks)
						}
					})
				}
			})
		})
	}
	f, reader, projected, want, m := projectedMediaFixture(t, 0)
	t.Run("audio and transcript timestamps", func(t *testing.T) {
		c := projected[1]
		pool := reader.Baseline.(postgres.ProjectionStore).Pool
		if _, err := pool.Exec(t.Context(), `INSERT INTO version_blob_parts
 (organization,version_id,part_key,blob_id,role,media_type,byte_length,sha256)
 VALUES($1,$2,'source','audio-blob','source','audio/mpeg',1,$3),
       ($1,$2,'alternate','companion-blob','companion','audio/ogg',1,$3)`, f.org, c.VersionID, content.Hash([]byte{1})); err != nil {
			t.Fatal(err)
		}
		extension := []byte(`{"audio-transcribe.transcript":{"schema_version":"1","data":{"duration_ms":9000,"segments":[
  {"part_key":"body","start_rune":0,"end_rune":4,"start_ms":0,"end_ms":12},
  {"part_key":"body","start_rune":4,"end_rune":10,"start_ms":25,"end_ms":54},
  {"part_key":"other","start_rune":0,"end_rune":50,"start_ms":0,"end_ms":8000},
  {"part_key":"body","start_rune":80,"end_rune":100,"start_ms":6000,"end_ms":9000}
 ]}}}`)
		if _, err := pool.Exec(t.Context(), `UPDATE record_versions SET extensions=$3::jsonb
 WHERE (organization,id)=($1,$2)`, f.org, c.VersionID, extension); err != nil {
			t.Fatal(err)
		}

		canonical := c
		canonical.DisplayPayload = nil
		reader := reader
		reader.BlobCache = content.NewHydrationBlobCache(1 << 20)
		check := func(t *testing.T, wantAnchor content.TemporalAnchor, modality string) {
			t.Helper()
			fallback := c
			fallback.Text = "unverified projection text"
			for _, tc := range []struct {
				name      string
				candidate content.Candidate
			}{
				{"canonical", canonical},
				{"projected", c},
				{"projected fallback", fallback},
			} {
				t.Run(tc.name, func(t *testing.T) {
					m.exchanges.Store(0)
					m.gets.Store(0)
					got, err := reader.Hydrate(t.Context(), f.scope, []content.Candidate{tc.candidate})
					hit := got[0]
					if err != nil || len(got) != 1 || hit.Segment.ID != c.SegmentID || hit.VersionID != c.VersionID {
						t.Fatalf("audio hit %s: %+v, %v", c.SegmentID, got, err)
					}
					if d := hit.Segment.Derivation; d.Temporal == nil || *d.Temporal != wantAnchor || d.InferredModality() != modality {
						t.Fatalf("audio derivation: %+v, want %s anchor %+v", d, modality, wantAnchor)
					}
					if media := hit.Media; media == nil || media.PartKey != "source" || media.MediaType != "audio/mpeg" ||
						media.Modality != "audio" || media.DurationMS == nil || *media.DurationMS != 9000 || media.ThumbnailObjectKey != "" {
						t.Fatalf("audio media: %+v", media)
					}
					if tc.name == "projected" && (m.exchanges.Load() != 1 || m.gets.Load() != 0) {
						t.Fatalf("warm projected audio hydration used %d SQL exchanges and %d blob GETs, want one and zero", m.exchanges.Load(), m.gets.Load())
					}
				})
			}
		}
		wantAnchor := content.TemporalAnchor{Unit: content.TemporalUnit, StartMS: 0, EndMS: 54}
		if _, err := pool.Exec(t.Context(), `INSERT INTO version_blob_parts
(organization,version_id,part_key,blob_id,role,media_type,byte_length,sha256)
VALUES($1,$2,'cover','cover-blob','image','image/png',1,$3)`, f.org, c.VersionID, content.Hash([]byte{2})); err != nil {
			t.Fatal(err)
		}
		t.Run("inline transcript", func(t *testing.T) { check(t, wantAnchor, "audio") })

		t.Run("compacted transcript with cover art", func(t *testing.T) {
			blob, err := f.objects.Put(t.Context(), f.org, extension)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(t.Context(), `INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
 VALUES($1,'transcript',$2,$3,$4)`, f.org, blob.Key, blob.SHA256, blob.Size); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(t.Context(), `UPDATE record_versions SET extensions='{}',extensions_blob_id='transcript'
 WHERE (organization,id)=($1,$2)`, f.org, c.VersionID); err != nil {
				t.Fatal(err)
			}
			c.DisplayPayload.CommonMetadata = []byte(`{"language":"en"}`)
			check(t, wantAnchor, "audio")
		})
		t.Run("explicit audio anchor overrides transcript", func(t *testing.T) {
			if _, err := pool.Exec(t.Context(), `UPDATE segments SET derivation=derivation||
 '{"temporal":{"unit":"milliseconds","start_ms":11,"end_ms":17},"modality":"audio"}'::jsonb
 WHERE (organization,id)=($1,$2)`, f.org, c.SegmentID); err != nil {
				t.Fatal(err)
			}
			check(t, content.TemporalAnchor{Unit: content.TemporalUnit, StartMS: 11, EndMS: 17}, "audio")
		})

		t.Run("compacted transcript without playable media", func(t *testing.T) {
			if _, err := pool.Exec(t.Context(), `DELETE FROM version_blob_parts WHERE (organization,version_id)=($1,$2)`, f.org, c.VersionID); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(t.Context(), `UPDATE segments SET derivation=derivation-'temporal'-'modality'
 WHERE (organization,id)=($1,$2)`, f.org, c.SegmentID); err != nil {
				t.Fatal(err)
			}
			// A compacted transcript can timestamp a plain text excerpt
			// even when neither a playable Part nor an audio MIME identifies it.
			fallback := c
			fallback.Text = "unverified projection text"
			got, err := reader.Hydrate(t.Context(), f.scope, []content.Candidate{fallback})
			hit := got[0]
			if err != nil || len(got) != 1 || hit.Segment.ID != c.SegmentID || hit.Media != nil ||
				hit.Segment.Derivation.Temporal == nil || *hit.Segment.Derivation.Temporal != wantAnchor {
				t.Fatalf("text fallback with a compacted transcript: %+v, %v", got, err)
			}
			changed, err := pool.Exec(t.Context(), `UPDATE accepted_revisions ar SET source_media_type='audio/mpeg'
 FROM record_versions v WHERE (v.organization,v.id)=($1,$2)
 AND (ar.organization,ar.record_id,ar.slot)=(v.organization,v.record_id,v.slot)`, f.org, c.VersionID)
			if err != nil || changed.RowsAffected() != 1 {
				t.Fatalf("attach audio source MIME to fixture: %v, %v", changed, err)
			}
			m.exchanges.Store(0)
			got, err = reader.Hydrate(t.Context(), f.scope, []content.Candidate{c})
			hit = got[0]
			if err != nil || len(got) != 1 || hit.Segment.ID != c.SegmentID || hit.Media != nil ||
				hit.Segment.Derivation.InferredModality() != "text" ||
				hit.Segment.Derivation.Temporal == nil || *hit.Segment.Derivation.Temporal != wantAnchor || m.exchanges.Load() != 1 {
				t.Fatalf("projected transcript without audio media: %+v, %d SQL exchanges, %v", got, m.exchanges.Load(), err)
			}
		})

	})

	for _, tc := range []struct {
		name       string
		partKey    string
		thumbnail  string
		at         int
		withRegion bool
	}{
		{name: "text", at: 0},
		{name: "text with image", at: 2, partKey: "alternate", thumbnail: "thumbnail-alternate"},
		{name: "image", at: 6, partKey: "photo", thumbnail: "thumbnail-photo", withRegion: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := want[tc.at]
			if tc.partKey != "" && (h.Media == nil || h.Media.PartKey != tc.partKey || h.Media.ThumbnailObjectKey != tc.thumbnail) {
				t.Fatalf("%s: incorrect fixture media %+v", h.Segment.ID, h.Media)
			}
			if (h.Segment.Derivation.Region != nil) != tc.withRegion {
				t.Fatalf("%s: incorrect fixture region %+v", h.Segment.ID, h.Segment.Derivation.Region)
			}
			m.exchanges.Store(0)
			m.gets.Store(0)
			got, err := reader.Hydrate(t.Context(), f.scope, projected[tc.at:tc.at+1])
			if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], h) {
				t.Fatalf("%s: projected hit %+v differs from canonical %+v: %v", h.Segment.ID, got[0], h, err)
			}
			if pg, blobs := m.exchanges.Load(), m.gets.Load(); pg != 1 || blobs != 0 {
				t.Fatalf("%s: %d PG exchanges and %d Blob GETs, want 1 and 0", h.Segment.ID, pg, blobs)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		at        int
		exchanges int64
		gets      int64
		rechecks  int64
	}{
		{name: "text digest mismatch", at: 0, exchanges: 3, gets: 1, rechecks: 1},
		{name: "image excerpt mismatch", at: 6, exchanges: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := projected[tc.at]
			candidate.Text = "tampered"
			m.exchanges.Store(0)
			m.gets.Store(0)
			m.rechecks.Store(0)
			got, err := reader.Hydrate(t.Context(), f.scope, []content.Candidate{candidate})
			if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], want[tc.at]) {
				t.Fatalf("mismatched digest must return canonical hit %s: %+v, %v", candidate.SegmentID, got, err)
			}
			if pg, blobs, rechecks := m.exchanges.Load(), m.gets.Load(), m.rechecks.Load(); pg != tc.exchanges || blobs != tc.gets || rechecks != tc.rechecks {
				t.Fatalf("%s: PG exchanges=%d, Blob GETs=%d, rechecks=%d, want %d, %d, %d", candidate.SegmentID, pg, blobs, rechecks, tc.exchanges, tc.gets, tc.rechecks)
			}
		})
	}

	t.Run("legacy image display", func(t *testing.T) {
		c := projected[6]
		pool := reader.Baseline.(postgres.ProjectionStore).Pool
		if _, err := pool.Exec(t.Context(), `UPDATE record_versions SET extensions=jsonb_set(coalesce(extensions,'{}'::jsonb),
 '{quivr.metadata}', '{"data":{"language":"en"}}') WHERE (organization,id)=($1,$2)`, f.org, c.VersionID); err != nil {
			t.Fatal(err)
		}
		c.DisplayPayload = nil
		canonical, err := reader.Hydrate(t.Context(), f.scope, []content.Candidate{c})
		if err != nil || canonical[0].Segment.ID != c.SegmentID || len(canonical[0].CommonMetadata) == 0 {
			t.Fatalf("canonical legacy image fixture: %+v, %v", canonical, err)
		}
		cs := projectedPassages([]content.Candidate{c}, canonical)
		cs[0].DisplayPayload.CommonMetadata = nil
		for _, tc := range []struct {
			name      string
			label     string
			exchanges int64
		}{
			{name: "matching region", exchanges: 1},
			{name: "mismatched region", label: "tampered", exchanges: 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := cs[0]
				display := *c.DisplayPayload
				region := *display.Region
				region.Label = tc.label
				display.Region = &region
				c.DisplayPayload = &display
				m.exchanges.Store(0)
				m.gets.Store(0)
				got, err := reader.Hydrate(t.Context(), f.scope, []content.Candidate{c})
				if err != nil || !reflect.DeepEqual(got, canonical) ||
					m.exchanges.Load() != tc.exchanges || m.gets.Load() != 0 {
					t.Fatalf("legacy image %s: hits=%+v PG exchanges=%d Blob GETs=%d error=%v", c.SegmentID, got, m.exchanges.Load(), m.gets.Load(), err)
				}
			})
		}
	})

	t.Run("several regions in a segmentation without a lead", func(t *testing.T) {
		ctx := t.Context()
		pool := reader.Baseline.(postgres.ProjectionStore).Pool
		r := f.records[6]
		var ids []string
		for _, segment := range r.segments {
			ids = append(ids, segment.ID)
		}
		if _, err := pool.Exec(ctx, `UPDATE segments p SET part_key='photo',start_offset=0,end_offset=0,text_sha256=$4,
 derivation=jsonb_build_object('region',seed.derivation->'region','ordinal',array_position($3::text[],p.id)-1)
 FROM segments seed WHERE (p.organization,p.segmentation_id)=($1,$2) AND p.id=ANY($3::text[])
   AND (seed.organization,seed.id)=($1,($3::text[])[1])`, f.org, r.segmentationID, ids, content.Hash(nil)); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE segmentations SET lead_segment_id=NULL,lead_text_sha256=NULL
 WHERE (organization,id)=($1,$2)`, f.org, r.segmentationID); err != nil {
			t.Fatal(err)
		}
		var cs []content.Candidate
		for _, id := range ids[1:] {
			c := projected[6]
			c.SegmentID, c.IncludeLead, c.DisplayPayload = id, true, nil
			cs = append(cs, c)
		}
		want, err := reader.Hydrate(ctx, f.scope, cs)
		if err != nil || len(want) != len(cs) {
			t.Fatalf("canonical hydration returned %d/%d regions: %v", len(want), len(cs), err)
		}
		for i := range cs {
			if h := want[i]; h.Segment.ID != cs[i].SegmentID || h.Lead == nil || h.Lead.SegmentID != "" {
				t.Fatalf("region %s needs an empty lead: %+v", cs[i].SegmentID, h)
			}
			cs[i].DisplayPayload = projected[6].DisplayPayload
		}
		m.exchanges.Store(0)
		m.gets.Store(0)
		got, err := reader.Hydrate(ctx, f.scope, cs)
		if err != nil || !reflect.DeepEqual(got, want) || m.exchanges.Load() != 1 || m.gets.Load() != 0 {
			t.Fatalf("hydrated %d/%d canonical regions with %d exchanges and %d Blob GETs: %v", len(got), len(want), m.exchanges.Load(), m.gets.Load(), err)
		}
	})

}
