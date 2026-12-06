package weaviate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5/pgxpool"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
)

func TestLiveHybridVisibilityFenceOnFirstRecordACL(t *testing.T) {
	writer, reader := realTenantStores(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	config, err := os.ReadFile(os.Getenv("QUIVR_ADAPTER_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		DatabaseURL string `json:"database_url"`
	}
	if err := json.Unmarshal(config, &cfg); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	org := fmt.Sprintf("hybrid-visibility-%d", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org, Corpora: []string{"*"}, Actions: []string{"corpora:write", "content:write"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "visibility", Name: "Visibility"})
	if err != nil {
		t.Fatal(err)
	}
	const namespace = "reports"
	policy := &postgres.VisibilityStore{Pool: pool}
	reader.Visibility = policy
	if err := policy.SetGrant(ctx, org, c.ID, namespace, visibility.Grant{Visibility: visibility.Public}); err != nil {
		t.Fatal(err)
	}
	g := content.Generation{ID: "admission", Collection: InitialCollection, SpaceID: "fixture", ItemKeywordsProjected: true}
	if err := writer.Bootstrap(ctx, g.Collection); err != nil {
		t.Fatal(err)
	}
	if err := writer.EnsureGeneration(ctx, g.Collection, org, c.ID, g.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		defer cancel()
		if _, err := writer.PurgeGeneration(ctx, g.Collection, org, c.ID, g.ID); err != nil {
			t.Error(err)
		}
	})
	submissions := postgres.SubmissionStore{Pool: pool}
	publish := func(ctx context.Context, key string, acl []string, vec []float32) (string, error) {
		const text = "Harbour inspection report for the current season"
		cmd := content.Command{Key: key, Source: content.Source{CorpusID: c.ID, Namespace: namespace, RecordKey: key},
			ACL: acl, Content: content.Text{Kind: "text", Text: text}}
		receipt, err := submissions.Accept(ctx, scope, cmd)
		if err != nil {
			return "", err
		}
		work, _, err := (postgres.MaterializationStore{Pool: pool}).Work(ctx, org, receipt.ID)
		if err != nil {
			return "", err
		}
		v := content.Version{ID: work.VersionID, RecordID: work.RecordID, RecordACL: acl, Manifest: content.ManifestFor(cmd)}
		segID := content.StableID("segment", v.ID)
		seg := content.Segmentation{ID: v.ID, VersionID: v.ID, Segments: []content.Segment{{ID: segID, PartKey: "body", Text: text}}}
		raw, err := content.VectorBytes(vec)
		if err != nil {
			return "", err
		}
		artifact := content.Embedding{Organization: org, CorpusID: c.ID, SegmentID: segID, SpaceID: g.SpaceID, Payload: content.Blob{SHA256: content.Hash(raw)}}
		doc := retrieval.DocumentProjection{Namespace: namespace, Version: v, Segmentation: seg,
			Embeddings: []content.EmbeddingData{{Artifact: artifact, Vector: vec}}}
		return v.ID, writer.PublishDocuments(ctx, g, org, c.ID, []retrieval.DocumentProjection{doc})
	}
	public, err := publish(ctx, "open", nil, []float32{0, 1, 0, 0})
	if err != nil {
		t.Fatal(err)
	}
	request := retrieval.Request{Mode: "hybrid", Query: "harbour inspection", GroupBy: "record", K: 10, Vector: []float32{1, 0, 0, 0}}
	route := []retrieval.Route{{CorpusID: c.ID, Generation: g}}
	caller := visibility.WithPrincipals(ctx, []string{"user:reader"})
	search := func(ctx context.Context) []content.Candidate {
		t.Helper()
		hits, err := reader.Search(ctx, route, scope, request)
		if err != nil {
			t.Fatal(err)
		}
		return hits
	}
	has := func(hits []content.Candidate, version string) bool {
		return slices.ContainsFunc(hits, func(hit content.Candidate) bool { return hit.VersionID == version })
	}
	if !has(search(caller), public) {
		t.Fatal("expected the public control before admission")
	}
	client := reader.grpc
	var restricted string
	var denseCalls int
	reqError := errors.New("unexpected ACL predicate")
	reader.grpc = aclAdmissionClient{WeaviateClient: client, beforeDense: func(_ context.Context, req *pb.SearchRequest) error {
		denseCalls++
		if denseCalls == 1 {
			if req.GetFilters() != nil {
				t.Error("expected an in-flight unfiltered dense request")
				return reqError
			}
			var err error
			restricted, err = publish(ctx, "closed", []string{"user:other"}, request.Vector)
			if err != nil {
				t.Errorf("publish restricted fixture: %v", err)
			}
			return err
		}
		if req.GetFilters() == nil {
			t.Error("expected an ACL filter on retry")
			return reqError
		}
		return nil
	}}
	hits := search(caller)
	reader.grpc = client
	if denseCalls != 2 || !has(hits, public) || has(hits, restricted) ||
		!has(search(visibility.WithPrincipals(ctx, []string{"user:other"})), restricted) {
		t.Fatalf("ACL transition: dense calls=%d, reader candidates=%v, new version=%s", denseCalls, hits, restricted)
	}
}

type aclAdmissionClient struct {
	pb.WeaviateClient
	beforeDense func(context.Context, *pb.SearchRequest) error
}

func (c aclAdmissionClient) Search(ctx context.Context, req *pb.SearchRequest, opts ...grpc.CallOption) (*pb.SearchReply, error) {
	if req.GetNearVector() != nil {
		if err := c.beforeDense(ctx, req); err != nil {
			return nil, err
		}
	}
	return c.WeaviateClient.Search(ctx, req, opts...)
}
