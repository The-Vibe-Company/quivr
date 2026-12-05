//go:build weaviate_scale_measurement

package weaviate

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/outbound"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const (
	scaleDimensions = 768
	scaleQueries    = 200
	scaleTopK       = 10
	scaleOrg        = "measurement"
	scaleGeneration = "projection"
)

// TestWeaviateScale measures the live transport and shard layout. Run it only
// against an isolated Weaviate 1.40.8 instance with anonymous loopback access.
// The transport baseline calls grpcInsertBatch, including production packing,
// timeout, retry, and rejection handling. No embedding service is involved.
func TestWeaviateScale(t *testing.T) {
	phase := os.Getenv("QUIVR_WEAVIATE_SCALE_PHASE")
	if phase == "" {
		t.Skip("explicit live measurement phase required")
	}
	if !slices.Contains([]string{"unary", "stream", "p1", "p4", "cold"}, phase) {
		t.Fatal("unknown measurement phase")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()

	const endpoint = "http://127.0.0.1:18080"
	const address = "127.0.0.1:50071"
	store, closeStore, err := NewWithTransport(endpoint, address, outbound.TLS{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore()
	var meta struct{ Version string }
	if _, err := store.call(ctx, "GET", "/v1/meta", nil, &meta); err != nil || meta.Version != "1.40.8" {
		t.Fatalf("expected live Weaviate 1.40.8, got %q: %v", meta.Version, err)
	}
	if err := store.Bootstrap(ctx, InitialCollection); err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := pb.NewWeaviateClient(conn)

	switch phase {
	case "unary", "stream":
		run := os.Getenv("QUIVR_WEAVIATE_SCALE_RUN")
		tenant := tenantName(scaleOrg, phase+run, scaleGeneration)
		scaleProvision(t, ctx, store, []string{tenant})
		data := scaleData(10000, 6, []string{tenant})
		if phase == "unary" {
			scaleUnary(t, ctx, store, data, 6)
		} else {
			scaleStream(t, ctx, client, data, "")
		}
		scaleCheckCount(t, ctx, store, tenant, len(data))
		scalePoison(t, ctx, store, client, phase, tenant)
		return
	case "cold":
		scaleCompareCold(t, ctx, store)
		return
	}

	tenants := scaleTenants(phase)
	scaleProvision(t, ctx, store, tenants)
	data := scaleData(8000, 5, tenants)
	scaleUnary(t, ctx, store, data, 5)
	for _, tenant := range tenants {
		want := 0
		for _, object := range data {
			if object.Tenant == tenant {
				want++
			}
		}
		scaleCheckCount(t, ctx, store, tenant, want)
	}
	for _, pass := range []string{"first", "warm"} {
		scaleSearch(t, ctx, store, data, tenants, pass, false)
	}
}

func scaleTenants(phase string) []string {
	if phase == "p1" {
		return []string{tenantName(scaleOrg, "corpus", scaleGeneration)}
	}
	tenants := make([]string, 4)
	for i := range tenants {
		tenants[i] = tenantName(scaleOrg, "corpus", scaleGeneration+fmt.Sprintf("/%d", i))
	}
	return tenants
}

func scaleProvision(t *testing.T, ctx context.Context, store *Store, tenants []string) {
	t.Helper()
	specs := make([]tenantSpec, len(tenants))
	for i, tenant := range tenants {
		specs[i] = tenantSpec{Name: tenant, ActivityStatus: "ACTIVE"}
	}
	if _, err := store.call(ctx, "POST", tenantsPath(InitialCollection), specs, nil); err != nil {
		t.Fatal(err)
	}
	t.Logf("tenants=%v", tenants)
}

func scaleCheckCount(t *testing.T, ctx context.Context, store *Store, tenant string, want int) {
	t.Helper()
	var result struct {
		Data struct {
			Aggregate map[string][]struct {
				Meta struct{ Count int }
			}
		}
		Errors []any
	}
	query := fmt.Sprintf("{Aggregate{%s(tenant:%q){meta{count}}}}", InitialCollection, tenant)
	_, err := store.call(ctx, "POST", "/v1/graphql", map[string]string{"query": query}, &result)
	rows := result.Data.Aggregate[InitialCollection]
	if err != nil || len(result.Errors) > 0 || len(rows) != 1 || rows[0].Meta.Count != want {
		t.Fatalf("tenant %s count want %d, got %+v (%v)", tenant, want, result, err)
	}
	t.Logf("tenant=%s verified_objects=%d", tenant, want)
}

func scaleVector(rng *rand.Rand, topic int) []float32 {
	values := make([]float32, scaleDimensions)
	var norm float64
	for i := range values {
		v := rng.NormFloat64()
		if i%64 == topic {
			v += 3
		}
		norm += v * v
		values[i] = float32(v)
	}
	for i, v := range values {
		values[i] = float32(float64(v) / math.Sqrt(norm))
	}
	return values
}

func scaleData(docs, segments int, tenants []string) []projectionObject {
	rng := rand.New(rand.NewPCG(1, 2))
	data := make([]projectionObject, 0, docs*segments)
	for record := range docs {
		id := fmt.Sprintf("record-%d", record)
		digest := sha256.Sum256([]byte(id))
		tenant := tenants[binary.BigEndian.Uint64(digest[:8])%uint64(len(tenants))]
		for segment := range segments {
			n := record*segments + segment
			text := fmt.Sprintf("topic%d subset%d %s%s", record%64, n%131,
				strings.Repeat("document ", 1+n%9), strings.Repeat(fmt.Sprintf("topic%d ", record%64), n%5))
			data = append(data, projectionObject{
				Class: InitialCollection, Tenant: tenant, ID: uuidOf(fmt.Sprintf("segment-%d", n)),
				Properties: map[string]any{"segmentId": fmt.Sprintf("%d", n), "versionId": id, lexicalProperty: text},
				Vectors:    map[string][]float32{legacyVector: scaleVector(rng, record%64)},
			})
		}
	}
	return data
}

func scaleP(latencies []time.Duration, percent int) time.Duration {
	slices.Sort(latencies)
	return latencies[(len(latencies)*percent+99)/100-1]
}

func scaleIngestLog(t *testing.T, label string, docs int, started time.Time, before runtime.MemStats, acks, results []time.Duration) {
	t.Helper()
	elapsed := time.Since(started)
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	t.Logf("%s docs=%d elapsed=%s docs_per_s=%.6f batches=%d ack_p95=%s result_p95=%s client_alloc_bytes=%d client_allocations=%d",
		label, docs, elapsed, float64(docs)/elapsed.Seconds(), len(acks), scaleP(acks, 95), scaleP(results, 95),
		after.TotalAlloc-before.TotalAlloc, after.Mallocs-before.Mallocs)
}

func scaleUnary(t *testing.T, ctx context.Context, store *Store, data []projectionObject, segments int) {
	t.Helper()
	acks := make([]time.Duration, 0, (len(data)+projectionBatch-1)/projectionBatch)
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	for batch := range slices.Chunk(data, projectionBatch) {
		begin := time.Now()
		if err := store.grpcInsertBatch(ctx, batch); err != nil {
			t.Fatal(err)
		}
		acks = append(acks, time.Since(begin))
	}
	scaleIngestLog(t, "unary", len(data)/segments, started, before, acks, acks)
}

type scalePending struct {
	started time.Time
	left    int
}

func scaleStream(t *testing.T, ctx context.Context, client pb.WeaviateClient, data []projectionObject, poison string) {
	t.Helper()
	acks := make([]time.Duration, 0, (len(data)+projectionBatch-1)/projectionBatch)
	results := make([]time.Duration, 0, cap(acks))
	pending := make(map[string]*scalePending)
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	stream, err := client.BatchStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&pb.BatchStreamRequest{Message: &pb.BatchStreamRequest_Start_{Start: &pb.BatchStreamRequest_Start{}}}); err != nil {
		t.Fatal(err)
	}
	hello, err := stream.Recv()
	if err != nil || hello.GetStarted() == nil {
		t.Fatalf("stream start: %v", err)
	}
	batchSize, failed, successes, backoffs := projectionBatch, 0, 0, 0
	complete := func(id string) {
		batch, ok := pending[id]
		if !ok {
			t.Fatalf("unknown or duplicate result for %s", id)
		}
		delete(pending, id)
		batch.left--
		if batch.left == 0 {
			results = append(results, time.Since(batch.started))
		}
	}
	recv := func() *pb.BatchStreamReply_Acks {
		reply, err := stream.Recv()
		if err != nil {
			t.Fatalf("stream receive: %v", err)
		}
		switch {
		case reply.GetResults() != nil:
			for _, result := range reply.GetResults().GetErrors() {
				id := result.GetUuid()
				if id != poison {
					t.Fatalf("unexpected rejected object %s", id)
				}
				failed++
				complete(id)
			}
			for _, result := range reply.GetResults().GetSuccesses() {
				id := result.GetUuid()
				if id == poison {
					t.Fatal("poison object accepted")
				}
				successes++
				complete(id)
			}
		case reply.GetBackoff() != nil:
			batchSize = min(projectionBatch, max(1, int(reply.GetBackoff().GetBatchSize())))
			backoffs++
		case reply.GetAcks() != nil:
			return reply.GetAcks()
		default:
			t.Fatalf("unexpected stream response %T", reply.GetMessage())
		}
		return nil
	}

	// The receipt allows the next send. Only terminal per-object results
	// count towards throughput. Half-close after all outcomes are known.
	for offset := 0; offset < len(data); {
		batch := data[offset:min(offset+batchSize, len(data))]
		progress := &scalePending{started: time.Now(), left: len(batch)}
		objects := make([]*pb.BatchObject, len(batch))
		for i, object := range batch {
			objects[i], err = batchObject(object)
			if err != nil {
				t.Fatal(err)
			}
			pending[object.ID] = progress
		}
		msg := &pb.BatchStreamRequest{Message: &pb.BatchStreamRequest_Data_{Data: &pb.BatchStreamRequest_Data{
			Objects: &pb.BatchStreamRequest_Data_Objects{Values: objects},
		}}}
		if err := stream.Send(msg); err != nil {
			t.Fatal(err)
		}
		for {
			ack := recv()
			if ack == nil {
				continue
			}
			if len(ack.GetUuids()) != len(batch) {
				t.Fatalf("receipt has %d UUIDs, sent %d", len(ack.GetUuids()), len(batch))
			}
			for i, id := range ack.GetUuids() {
				if id != batch[i].ID {
					t.Fatalf("receipt UUID %d = %s, sent %s", i, id, batch[i].ID)
				}
			}
			acks = append(acks, time.Since(progress.started))
			break
		}
		offset += len(batch)
	}
	if err := stream.Send(&pb.BatchStreamRequest{Message: &pb.BatchStreamRequest_Stop_{Stop: &pb.BatchStreamRequest_Stop{}}}); err != nil {
		t.Fatal(err)
	}
	for len(pending) > 0 {
		if recv() != nil {
			t.Fatal("unexpected extra acknowledgement")
		}
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected graceful EOF, got %v", err)
	}
	wantFailed := 0
	if poison != "" {
		wantFailed = 1
	}
	if successes != len(data)-wantFailed || failed != wantFailed || len(results) != len(acks) {
		t.Fatalf("incomplete stream results: successes=%d failed=%d results=%d acks=%d", successes, failed, len(results), len(acks))
	}
	t.Logf("stream terminal_successes=%d rejected=%d backoffs=%d", successes, failed, backoffs)
	if poison == "" {
		scaleIngestLog(t, "stream", len(data)/6, started, before, acks, results)
	}
}

func scalePoison(t *testing.T, ctx context.Context, store *Store, client pb.WeaviateClient, phase, original string) {
	t.Helper()
	tenant := tenantName(scaleOrg, original, "poison")
	scaleProvision(t, ctx, store, []string{tenant})
	data := scaleData(1, 3, []string{tenant})
	data[1].Properties[lexicalProperty] = true
	if phase == "stream" {
		scaleStream(t, ctx, client, data, data[1].ID)
	} else {
		err := store.grpcInsertBatch(ctx, data)
		if err == nil || err.Error() != "projection publication failed (1 objects rejected)" {
			t.Fatalf("unary poison expected one rejection, got %v", err)
		}
	}
	scaleCheckCount(t, ctx, store, tenant, 2)
	t.Log("poison: one invalid property rejected and two valid siblings persisted")
}

type scaleHit struct {
	id    string
	score float64
}

func scaleQuery(ctx context.Context, store *Store, tenants []string, query searchBranch) ([]scaleHit, error) {
	byShard := make([][]*pb.SearchResult, len(tenants))
	rpc := func(ctx context.Context, shard int) error {
		req, err := searchRequest(InitialCollection, query, filter{}, searchOrder{}, scaleTopK, nil)
		if err != nil {
			return err
		}
		req.Tenant = tenants[shard]
		req.Metadata.Uuid = true
		reply, err := store.grpc.Search(ctx, req)
		byShard[shard] = reply.GetResults()
		return err
	}
	if len(tenants) == 1 {
		if err := rpc(ctx, 0); err != nil {
			return nil, err
		}
	} else {
		group, child := errgroup.WithContext(ctx)
		for shard := range tenants {
			group.Go(func() error { return rpc(child, shard) })
		}
		if err := group.Wait(); err != nil {
			return nil, err
		}
	}
	var hits []scaleHit
	for _, shard := range byShard {
		for _, result := range shard {
			m := result.GetMetadata()
			id := m.GetId()
			if b := m.GetIdAsBytes(); len(b) == 16 {
				id = fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
			}
			score := float64(m.GetScore())
			if query.mode == "semantic" {
				score = -float64(m.GetDistance())
			}
			hits = append(hits, scaleHit{id, score})
		}
	}
	scaleSort(hits)
	return hits[:min(len(hits), scaleTopK)], nil
}

func scaleSort(hits []scaleHit) {
	slices.SortFunc(hits, func(a, b scaleHit) int {
		if a.score > b.score {
			return -1
		}
		if a.score < b.score {
			return 1
		}
		return strings.Compare(a.id, b.id)
	})
}

func scaleExact(data []projectionObject, query []float32) []scaleHit {
	hits := make([]scaleHit, len(data))
	for i, object := range data {
		var dot, magnitude float64
		for d, v := range object.Vectors[legacyVector] {
			dot += float64(v) * float64(query[d])
			magnitude += float64(v) * float64(v)
		}
		hits[i] = scaleHit{object.ID, dot / math.Sqrt(magnitude)}
	}
	scaleSort(hits)
	return hits[:scaleTopK]
}

func scaleOverlap(first, second []scaleHit) int {
	hits := 0
	for _, a := range first {
		for _, b := range second {
			if a.id == b.id {
				hits++
			}
		}
	}
	return hits
}

func scaleSearch(t *testing.T, ctx context.Context, store *Store, data []projectionObject, tenants []string, pass string, compare bool) {
	t.Helper()
	rng := rand.New(rand.NewPCG(913, 1241))
	denseTimes, lexicalTimes := make([]time.Duration, 0, scaleQueries), make([]time.Duration, 0, scaleQueries)
	total, overlap, sameTop, scores := 0, 0, 0, 0
	var signed, absolute, maximum float64
	for i := range scaleQueries {
		topic := i % 64
		vector := scaleVector(rng, topic)
		dense := searchBranch{mode: "semantic", target: legacyVector, vector: vector}
		lexical := searchBranch{mode: "lexical", query: fmt.Sprintf("topic%d subset%d", topic, (i*47)%131), properties: []string{lexicalProperty}}
		begin := time.Now()
		got, err := scaleQuery(ctx, store, tenants, dense)
		denseTimes = append(denseTimes, time.Since(begin))
		if err != nil || len(got) != scaleTopK {
			t.Fatalf("dense query %d returned %d hits: %v", i, len(got), err)
		}
		begin = time.Now()
		bm25, err := scaleQuery(ctx, store, tenants, lexical)
		lexicalTimes = append(lexicalTimes, time.Since(begin))
		if err != nil || len(bm25) != scaleTopK {
			t.Fatalf("BM25 query %d returned %d hits: %v", i, len(bm25), err)
		}
		total += scaleOverlap(got, scaleExact(data, vector))
		if compare {
			reference, err := scaleQuery(ctx, store, scaleTenants("p1"), lexical)
			if err != nil || len(reference) != scaleTopK {
				t.Fatalf("BM25 reference %d returned %d hits: %v", i, len(reference), err)
			}
			if bm25[0].id == reference[0].id {
				sameTop++
			}
			overlap += scaleOverlap(reference, bm25)
			for _, a := range reference {
				for _, b := range bm25 {
					if a.id == b.id && a.score != 0 {
						delta := (b.score - a.score) / a.score
						scores++
						signed += delta
						absolute += math.Abs(delta)
						maximum = max(maximum, math.Abs(delta))
					}
				}
			}
		}
	}
	t.Logf("P=%d pass=%s queries=%d dense_p50=%s dense_p95=%s BM25_p50=%s BM25_p95=%s exact_segment_recall=%d/%d",
		len(tenants), pass, scaleQueries, scaleP(denseTimes, 50), scaleP(denseTimes, 95),
		scaleP(lexicalTimes, 50), scaleP(lexicalTimes, 95), total, scaleQueries*scaleTopK)
	if compare && scores > 0 {
		t.Logf("BM25 vs P=1 top10_overlap=%d/%d same_top1=%d/%d shared_scores=%d relative_score_delta_mean=%+.6f%% relative_score_abs_mean=%.6f%% relative_score_abs_max=%.6f%%",
			overlap, scaleQueries*scaleTopK, sameTop, scaleQueries, scores, 100*signed/float64(scores), 100*absolute/float64(scores), 100*maximum)
	}
}

func scaleCompareCold(t *testing.T, ctx context.Context, store *Store) {
	t.Helper()
	for _, phase := range []string{"p1", "p4"} {
		tenants := scaleTenants(phase)
		data := scaleData(8000, 5, tenants)
		scaleSearch(t, ctx, store, data, tenants, "process-restart", false)
	}
	tenants := scaleTenants("p4")
	scaleSearch(t, ctx, store, scaleData(8000, 5, tenants), tenants, "calibration", true)
}
