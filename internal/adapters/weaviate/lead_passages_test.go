package weaviate

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
)

// leadPassagesLog records the tenant of every gRPC read and can fail them.
type leadPassagesLog struct {
	*fakeWeaviate
	mu      sync.Mutex
	tenants []string
	fail    bool
}

func (f *leadPassagesLog) Search(ctx context.Context, req *pb.SearchRequest, opts ...grpc.CallOption) (*pb.SearchReply, error) {
	f.mu.Lock()
	f.tenants = append(f.tenants, req.GetTenant())
	fail := f.fail
	f.mu.Unlock()
	if fail {
		return nil, errors.New("weaviate unavailable")
	}
	return f.fakeWeaviate.Search(ctx, req, opts...)
}

func leadPassagesStore(t *testing.T, g content.Generation, docs []retrieval.DocumentProjection) (*Store, *leadPassagesLog) {
	t.Helper()
	log := &leadPassagesLog{fakeWeaviate: newFakeWeaviate()}
	s := subtenantWireStore(log.fakeWeaviate)
	if err := s.PublishDocuments(t.Context(), g, subtenantWireOrg, subtenantWireCorpus, docs); err != nil {
		t.Fatal(err)
	}
	s.grpc = log
	return s, log
}

func leadPassageOf(d retrieval.DocumentProjection, segment int) content.LeadPassage {
	return content.LeadPassage{CorpusID: subtenantWireCorpus, GenerationID: subtenantWireGen,
		VersionID: d.Version.ID, SegmentID: d.Segmentation.Segments[segment].ID}
}

// Every lead's copy comes back from one batched read that names its Version,
// so a sharded generation reads only the sub-tenants owning those Versions
// and returns exactly what one tenant returns.
func TestReadLeadPassagesReadsOwningShardsInOneBatch(t *testing.T) {
	docs := subtenantWireDocuments(t, subtenantWireGeneration(0, true), 6)
	leads := []content.LeadPassage{
		leadPassageOf(docs[0], 0),
		leadPassageOf(docs[3], 0),
		// Passages of one document share their lead.
		leadPassageOf(docs[0], 0),
		// Absent from the projection: no copy.
		{CorpusID: subtenantWireCorpus, GenerationID: subtenantWireGen, VersionID: docs[1].Version.ID, SegmentID: "missing-segment"},
	}
	want := map[int]string{
		0: docs[0].Segmentation.Segments[0].Text,
		1: docs[3].Segmentation.Segments[0].Text,
		2: docs[0].Segmentation.Segments[0].Text,
	}
	for _, shardCount := range []int{0, 8} {
		t.Run(fmt.Sprintf("shards=%d", shardCount), func(t *testing.T) {
			g := subtenantWireGeneration(shardCount, true)
			s, log := leadPassagesStore(t, g, docs)
			got, err := s.ReadLeadPassages(t.Context(), []retrieval.Route{subtenantWireRoute(g)}, subtenantWireOrg, leads)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("lead copies = %v, %v; want %v", got, err, want)
			}
			owning := map[string]bool{}
			for _, l := range leads {
				owning[subtenantWireTenantOf(shardCount, l.VersionID)] = true
			}
			if len(log.tenants) == 0 || len(log.tenants) > len(owning) {
				t.Fatalf("lead read reached %d tenants, want at most the %d owning ones", len(log.tenants), len(owning))
			}
			for _, tenant := range log.tenants {
				if !owning[tenant] {
					t.Fatalf("lead read reached non-owning tenant %s", tenant)
				}
			}
		})
	}
}

// A copy is read only within the search's routes, and a failed read leaves
// every lead absent rather than failing hydration.
func TestReadLeadPassagesStaysWithinRoutesAndFailsSoft(t *testing.T) {
	docs := subtenantWireDocuments(t, subtenantWireGeneration(0, true), 2)
	g := subtenantWireGeneration(4, true)
	routes := []retrieval.Route{subtenantWireRoute(g)}

	s, log := leadPassagesStore(t, g, docs)
	foreignCorpus := leadPassageOf(docs[0], 0)
	foreignCorpus.CorpusID = "another-corpus"
	foreignGeneration := leadPassageOf(docs[0], 0)
	foreignGeneration.GenerationID = "another-generation"
	unversioned := leadPassageOf(docs[1], 0)
	unversioned.VersionID = ""
	got, err := s.ReadLeadPassages(t.Context(), routes, subtenantWireOrg, []content.LeadPassage{foreignCorpus, foreignGeneration, unversioned})
	if err != nil || len(got) != 0 || len(log.tenants) != 0 {
		t.Fatalf("unrouted leads = %v, %v after %d reads; want none and no read", got, err, len(log.tenants))
	}

	log.fail = true
	got, err = s.ReadLeadPassages(t.Context(), routes, subtenantWireOrg, []content.LeadPassage{leadPassageOf(docs[0], 0), leadPassageOf(docs[1], 0)})
	if err != nil || len(got) != 0 || len(log.tenants) == 0 {
		t.Fatalf("failed read = %v, %v after %d reads; want no copy and no error", got, err, len(log.tenants))
	}
}
