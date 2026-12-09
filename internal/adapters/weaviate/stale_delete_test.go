package weaviate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

const staleSegments = 250

// staleFixture stores one winning and one superseded enriched object for each
// of n segments and returns the inventory rows a publisher would observe.
// The first superseded object is already gone, as if a concurrent publisher
// retired it between the inventory read and the cleanup.
func staleFixture(tb testing.TB, f *fakeWeaviate, g content.Generation, n int) (rows []projectionRow, stale []string) {
	tb.Helper()
	req := &pb.BatchObjectsRequest{}
	for i := range n {
		segment := fmt.Sprintf("segment-%03d", i)
		winner := projectionRow{SegmentID: segment, Kind: segmentKind, Revision: 2}
		winner.Additional.ID = fmt.Sprintf("winner-%03d", i)
		loser := projectionRow{SegmentID: segment, Kind: segmentKind, Revision: 1}
		loser.Additional.ID = fmt.Sprintf("stale-%03d", i)
		rows = append(rows, winner, loser)
		stale = append(stale, loser.Additional.ID)
		req.Objects = append(req.Objects, &pb.BatchObject{Collection: g.Collection, Uuid: winner.Additional.ID})
		if i > 0 {
			req.Objects = append(req.Objects, &pb.BatchObject{Collection: g.Collection, Uuid: loser.Additional.ID})
		}
	}
	if _, err := f.BatchObjects(context.Background(), req); err != nil {
		tb.Fatal(err)
	}
	f.reset()
	f.deleted = 0
	return rows, stale
}

func TestRemoveStaleEnrichedIssuesOneBatchDelete(t *testing.T) {
	for _, tc := range []struct {
		name      string
		deleteErr error
		wantGRPC  int
		wantREST  int
		wantErr   bool
	}{
		{name: "gRPC BatchDelete", wantGRPC: 1},
		{name: "unimplemented gRPC falls back to one REST batch", deleteErr: status.Error(codes.Unimplemented, "old server"), wantGRPC: 1, wantREST: 1},
		{name: "unknown transport outcome fails", deleteErr: status.Error(codes.Unavailable, "lost reply"), wantGRPC: 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeWeaviate()
			g := batchGeneration(true)
			rows, stale := staleFixture(t, f, g, staleSegments)
			f.deleteErr = tc.deleteErr
			s := f.store()
			err := s.removeStaleEnriched(t.Context(), g, batchOrg, rows)
			if (err != nil) != tc.wantErr {
				t.Fatalf("removeStaleEnriched: %v", err)
			}
			if len(stale) != staleSegments || f.deleteCalls != tc.wantGRPC ||
				f.rest["batch-delete"] != tc.wantREST || f.rest["delete"] != 0 || f.restCalls() != tc.wantREST {
				t.Fatalf("%d stale IDs: gRPC BatchDelete=%d REST batch=%d REST per-object=%d REST total=%d, want %d/%d/0/%d",
					len(stale), f.deleteCalls, f.rest["batch-delete"], f.rest["delete"], f.restCalls(), tc.wantGRPC, tc.wantREST, tc.wantREST)
			}
			if tc.wantErr {
				return
			}
			// The already-absent identity is not an error and is not counted.
			if f.deleted != staleSegments-1 {
				t.Fatalf("deleted %d objects, want %d", f.deleted, staleSegments-1)
			}
			for i := range staleSegments {
				if f.objects[fakeKey("", fmt.Sprintf("stale-%03d", i))] != nil {
					t.Fatalf("stale-%03d survived cleanup", i)
				}
				if f.objects[fakeKey("", fmt.Sprintf("winner-%03d", i))] == nil {
					t.Fatalf("winner-%03d was deleted", i)
				}
			}
		})
	}
}

// Stale objects and retired seeds share ID windows bounded by
// observedDeleteBatch and by the provider's reported delete limit.
func TestRemoveStaleEnrichedChunksByBatchAndLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		segments  int
		purgeCap  int64
		wantCalls int
	}{
		{name: "one window", segments: observedDeleteBatch, wantCalls: 1},
		{name: "two windows", segments: observedDeleteBatch + 1, wantCalls: 2},
		// Windows of 4, 4 and 2 IDs; the full second window matches exactly
		// the limit, which never proves completion, so it is confirmed once.
		{name: "provider limit", segments: 10, purgeCap: 4, wantCalls: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeWeaviate()
			g := batchGeneration(true)
			rows, _ := staleFixture(t, f, g, tc.segments)
			f.deleteCap = int(tc.purgeCap)
			s := f.store()
			s.purgeLimit.Store(tc.purgeCap)
			if err := s.removeStaleEnriched(t.Context(), g, batchOrg, rows); err != nil {
				t.Fatal(err)
			}
			if f.deleteCalls != tc.wantCalls || f.restCalls() != 0 || f.deleted != tc.segments-1 {
				t.Fatalf("BatchDelete calls=%d REST=%d deleted=%d, want %d/0/%d", f.deleteCalls, f.restCalls(), f.deleted, tc.wantCalls, tc.segments-1)
			}
		})
	}
}

// Replaying Publish compares the stored anchors' properties only; it must
// not ask Weaviate for the snapshots' vector payloads.
func TestPublishAnchorsReadsPropertiesOnly(t *testing.T) {
	ctx := context.Background()
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 3, 2, 8, 1)
	f := newFakeWeaviate()
	s := f.store()
	for _, d := range docs {
		if err := s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
			t.Fatal(err)
		}
		if err := s.PublishEmbeddings(ctx, g, batchOrg, d.Embeddings); err != nil {
			t.Fatal(err)
		}
	}
	before := f.snapshot(t)
	f.reset()
	for _, d := range docs {
		if err := s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
			t.Fatal(err)
		}
	}
	if f.rest["get"] == 0 || f.vectorGets != 0 {
		t.Fatalf("replay anchor reads=%d, with vectors=%d; want >0 and 0", f.rest["get"], f.vectorGets)
	}
	sameSnapshots(t, f.snapshot(t), before)
}

// legacyRemoveStaleEnriched is the former cleanup: one REST DELETE per
// superseded identity. It is kept only as the benchmark baseline.
func legacyRemoveStaleEnriched(ctx context.Context, s *Store, g content.Generation, org string, rows []projectionRow) error {
	winners := make(map[string]projectionRow)
	for _, row := range rows {
		if winner, ok := winners[row.SegmentID]; !ok || compareEmbeddings(row, winner) > 0 {
			winners[row.SegmentID] = row
		}
	}
	for _, row := range rows {
		id := row.Additional.ID
		if id == winners[row.SegmentID].Additional.ID {
			continue
		}
		if status, err := s.call(ctx, "DELETE", tenantPath(ctx, "/v1/objects/"+g.Collection+"/"+id), nil, nil); err != nil && status != http.StatusNotFound {
			return err
		}
	}
	return nil
}

// latencyTransport adds a modeled round trip to each REST request and
// counts response bytes.
type latencyTransport struct {
	next  http.RoundTripper
	rtt   time.Duration
	bytes atomic.Int64
}

func (l *latencyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	time.Sleep(l.rtt)
	resp, err := l.next.RoundTrip(r)
	if err != nil || resp.Body == nil {
		return resp, err
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	l.bytes.Add(int64(len(raw)))
	resp.Body = io.NopCloser(strings.NewReader(string(raw)))
	return resp, nil
}

type latencyDeletes struct {
	*fakeWeaviate
	rtt time.Duration
}

func (l *latencyDeletes) BatchDelete(ctx context.Context, req *pb.BatchDeleteRequest, opts ...grpc.CallOption) (*pb.BatchDeleteReply, error) {
	time.Sleep(l.rtt)
	return l.fakeWeaviate.BatchDelete(ctx, req, opts...)
}

// BenchmarkRemoveStaleEnriched retires 250 superseded enriched objects with
// a modeled 1 ms round trip per request: the former per-object REST DELETEs
// against one gRPC BatchDelete.
func BenchmarkRemoveStaleEnriched(b *testing.B) {
	g := batchGeneration(true)
	for _, bench := range []struct {
		name   string
		remove func(context.Context, *Store, []projectionRow) error
	}{
		{"before-rest-per-object", func(ctx context.Context, s *Store, rows []projectionRow) error {
			return legacyRemoveStaleEnriched(ctx, s, g, batchOrg, rows)
		}},
		{"after-grpc-batch", func(ctx context.Context, s *Store, rows []projectionRow) error {
			return s.removeStaleEnriched(ctx, g, batchOrg, rows)
		}},
	} {
		b.Run(bench.name, func(b *testing.B) {
			ctx := context.Background()
			var rpcs int
			for b.Loop() {
				b.StopTimer()
				f := newFakeWeaviate()
				rows, _ := staleFixture(b, f, g, staleSegments)
				s := newStore("http://weaviate.invalid", &latencyTransport{next: f, rtt: time.Millisecond}, nil)
				s.grpc = &latencyDeletes{fakeWeaviate: f, rtt: time.Millisecond}
				b.StartTimer()
				if err := bench.remove(ctx, s, rows); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				if f.deleted != staleSegments-1 {
					b.Fatalf("deleted %d, want %d", f.deleted, staleSegments-1)
				}
				rpcs += f.deleteCalls + f.restCalls()
				b.StartTimer()
			}
			b.ReportMetric(float64(rpcs)/float64(b.N), "rpcs/op")
		})
	}
}

// BenchmarkPublishAnchorsReplayRead compares the object read publishAnchors
// issues for an existing 768-dimension snapshot: before with vectors, after
// properties only.
func BenchmarkPublishAnchorsReplayRead(b *testing.B) {
	ctx := context.Background()
	g := batchGeneration(true)
	docs := batchDocuments(b, g, 1, 1, 768, 1)
	f := newFakeWeaviate()
	transport := &latencyTransport{next: f}
	s := newStore("http://weaviate.invalid", transport, nil)
	s.grpc = f
	d := docs[0]
	if err := s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
		b.Fatal(err)
	}
	if err := s.PublishEmbeddings(ctx, g, batchOrg, d.Embeddings); err != nil {
		b.Fatal(err)
	}
	var id string
	for key, object := range f.objects {
		if len(object.message.GetVectors()) > 0 {
			id = strings.TrimPrefix(key, "/")
		}
	}
	if id == "" {
		b.Fatal("no enriched snapshot")
	}
	for _, bench := range []struct {
		name string
		read func() (storedObject, bool, error)
	}{
		{"before-include-vector", func() (storedObject, bool, error) { return s.object(ctx, g.Collection, id) }},
		{"after-properties-only", func() (storedObject, bool, error) { return s.anchorProperties(ctx, g.Collection, id) }},
	} {
		b.Run(bench.name, func(b *testing.B) {
			transport.bytes.Store(0)
			b.ReportAllocs()
			for b.Loop() {
				if _, found, err := bench.read(); err != nil || !found {
					b.Fatal(errors.Join(err, errors.New("anchor missing")))
				}
			}
			b.ReportMetric(float64(transport.bytes.Load())/float64(b.N), "resp-bytes/op")
		})
	}
}
