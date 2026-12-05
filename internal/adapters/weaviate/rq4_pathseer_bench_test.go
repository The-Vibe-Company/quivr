package weaviate

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/google/uuid"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	indexBenchObjects = 20000
	indexBenchQueries = 128
	indexBenchK       = 10
)

// BenchmarkRQ4PathSeer measures one paired sweep. Use a dedicated Weaviate
// with synchronous indexing, a local bind mount, DEBUG_ENDPOINTS_ENABLED=true
// and PROMETHEUS_MONITORING_ENABLED=true. Export the REST base URL, gRPC
// address, /metrics URL, /debug/pprof/heap URL and host data path as
// QUIVR_INDEX_BENCH_HTTP, _GRPC, _METRICS, _HEAP and _DATA respectively.
// Run: go test ./internal/adapters/weaviate -run '^$' -bench '^BenchmarkRQ4PathSeer$' -benchtime=1x -v
func BenchmarkRQ4PathSeer(b *testing.B) {
	endpoint := os.Getenv("QUIVR_INDEX_BENCH_HTTP")
	if endpoint == "" {
		b.Skip("set QUIVR_INDEX_BENCH_HTTP for a dedicated live Weaviate")
	}
	if b.N != 1 {
		b.Fatal("use -benchtime=1x for one paired sweep")
	}
	grpcAddr := os.Getenv("QUIVR_INDEX_BENCH_GRPC")
	promURL := os.Getenv("QUIVR_INDEX_BENCH_METRICS")
	heapURL := os.Getenv("QUIVR_INDEX_BENCH_HEAP")
	dataDir := os.Getenv("QUIVR_INDEX_BENCH_DATA")
	if grpcAddr == "" || promURL == "" || heapURL == "" || dataDir == "" {
		b.Fatal("the benchmark also requires gRPC, metrics, heap and data-path settings")
	}

	b.StopTimer()
	ctx, cancel := context.WithTimeout(b.Context(), 10*time.Minute)
	defer cancel()
	conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	client := pb.NewWeaviateClient(conn)
	store := New(endpoint)
	call := func(method, path string, value, out any) {
		b.Helper()
		if _, err := store.call(ctx, method, path, value, out); err != nil {
			b.Fatalf("%s %s: %v", method, path, err)
		}
	}
	var meta struct{ Version string }
	call(http.MethodGet, "/v1/meta", nil, &meta)
	b.Logf("Weaviate %s, %d seeded 768-dimensional unit vectors, %d independent queries, k=%d", meta.Version, indexBenchObjects, indexBenchQueries, indexBenchK)

	// Random, nested allow-lists independent of vector similarity.
	selectivity := []int{5, 50, 300, 700, 1000} // per thousand
	rows, queries, ranks := indexBenchData(indexBenchObjects, indexBenchQueries)
	want := indexBenchTruth(b, rows, queries, ranks, selectivity)
	queryBytes := make([][]byte, len(queries))
	for i, query := range queries {
		queryBytes[i], err = content.VectorBytes(query)
		if err != nil {
			b.Fatal(err)
		}
	}

	measure := func(collection string, selectivity int, stats *indexBenchStats) {
		b.Helper()
		request := &pb.SearchRequest{
			Collection: collection, Limit: indexBenchK, Uses_127Api: true,
			Metadata: &pb.MetadataRequest{Uuid: true},
			NearVector: &pb.NearVector{
				Targets: &pb.Targets{TargetVectors: []string{legacyVector}},
				Vectors: []*pb.Vectors{{Type: pb.Vectors_VECTOR_TYPE_SINGLE_FP32}},
			},
		}
		if selectivity < 1000 {
			request.Filters = &pb.Filters{
				Operator:  pb.Filters_OPERATOR_LESS_THAN,
				Target:    &pb.FilterTarget{Target: &pb.FilterTarget_Property{Property: "filterRank"}},
				TestValue: &pb.Filters_ValueInt{ValueInt: int64(indexBenchObjects * selectivity / 1000)},
			}
		}
		// Warm the same batch before timing round trips.
		for pass := range 2 {
			for i, vector := range queryBytes {
				request.NearVector.Vectors[0].VectorBytes = vector
				start := time.Now()
				reply, err := client.Search(ctx, request)
				elapsed := time.Since(start)
				if err != nil || len(reply.GetResults()) != indexBenchK {
					b.Fatalf("%s selectivity %d/1000 query %d returned %d hits: %v", collection, selectivity, i, len(reply.GetResults()), err)
				}
				if pass == 0 {
					continue
				}
				stats.latencies = append(stats.latencies, elapsed)
				for _, hit := range reply.GetResults() {
					id, err := uuid.FromBytes(hit.GetMetadata().GetIdAsBytes())
					if len(hit.GetMetadata().GetIdAsBytes()) == 0 {
						id, err = uuid.Parse(hit.GetMetadata().GetId())
					}
					if err != nil {
						b.Fatalf("search result has no UUID: %v", err)
					}
					if slices.Contains(want[selectivity][i], id) {
						stats.matches++
					}
				}
			}
		}
	}

	quantized := make(map[string]map[int]*indexBenchStats)
	for _, quantization := range []string{content.QuantizationRQ8, content.QuantizationRQ4} {
		baseline := indexBenchMemory(b, ctx, store.Client, promURL, heapURL)
		collection := "QuivrIndexBench" + strconv.FormatInt(time.Now().UnixNano(), 36)
		classPath := "/v1/schema/" + collection
		removed := false
		b.Cleanup(func() {
			if !removed {
				if status, err := store.call(context.WithoutCancel(ctx), http.MethodDelete, classPath, nil, nil); err != nil && status != http.StatusNotFound {
					b.Error(err)
				}
			}
		})
		index := &content.VectorIndex{Quantization: quantization, RescoreLimit: 20, EF: 100}
		vector := vectorConfig("cosine", index, filterAcorn)
		vector["vectorIndexConfig"].(map[string]any)["flatSearchCutoff"] = 0 // Force HNSW at every selectivity.
		call(http.MethodPost, "/v1/schema", map[string]any{
			"class":        collection,
			"vectorConfig": map[string]any{legacyVector: vector},
			"properties": []map[string]any{{
				"name": "filterRank", "dataType": []string{"int"},
				"indexFilterable": false, "indexRangeFilters": true,
			}},
		}, nil)
		indexBenchImport(b, ctx, client, collection, rows, ranks)
		update := func(strategy string, limit int) {
			var schema map[string]any
			call(http.MethodGet, classPath, nil, &schema)
			raw := schema["vectorConfig"].(map[string]any)[legacyVector]
			cfg := hnswQueryConfig(raw)
			rq, _, ok := rqSetting(raw, index)
			if !ok || cfg["flatSearchCutoff"] != float64(0) {
				b.Fatalf("unexpected index configuration: %v", cfg)
			}
			cfg["filterStrategy"], rq["rescoreLimit"] = strategy, limit
			call(http.MethodPut, classPath, schema, nil)
			call(http.MethodGet, classPath, nil, &schema)
			cfg = hnswQueryConfig(schema["vectorConfig"].(map[string]any)[legacyVector])
			if cfg["filterStrategy"] != strategy || cfg["rq"].(map[string]any)["rescoreLimit"] != float64(limit) {
				b.Fatalf("index settings did not take effect: %v", cfg)
			}
		}

		if quantization == content.QuantizationRQ8 {
			// Alternate order on the very same graph to reduce warm-cache bias.
			filtered := make(map[string]map[int]*indexBenchStats)
			for _, strategy := range []string{filterAcorn, filterPathseer, filterPathseer, filterAcorn} {
				update(strategy, 20)
				if filtered[strategy] == nil {
					filtered[strategy] = make(map[int]*indexBenchStats)
				}
				for _, rate := range selectivity[:len(selectivity)-1] {
					if filtered[strategy][rate] == nil {
						filtered[strategy][rate] = &indexBenchStats{}
					}
					measure(collection, rate, filtered[strategy][rate])
				}
			}
			for _, rate := range selectivity[:len(selectivity)-1] {
				for _, strategy := range []string{filterAcorn, filterPathseer} {
					b.Logf("filter %4.1f%% %-8s %s", float64(rate)/10, strategy, filtered[strategy][rate])
				}
			}
		}

		quantized[quantization] = make(map[int]*indexBenchStats)
		for _, limit := range []int{20, 40, 80} {
			update(filterPathseer, limit)
			stats := &indexBenchStats{}
			measure(collection, 1000, stats)
			quantized[quantization][limit] = stats
		}
		mem := indexBenchMemory(b, ctx, store.Client, promURL, heapURL)
		indexBytes, collectionBytes := indexBenchDisk(b, filepath.Join(dataDir, strings.ToLower(collection)))
		b.Logf("%s heap_delta_bytes=%d process_rss_bytes=%d vector_index_bytes=%d collection_bytes=%d", quantization, mem.heap-baseline.heap, mem.rss, indexBytes, collectionBytes)
		if _, err := store.call(ctx, http.MethodDelete, classPath, nil, nil); err != nil {
			b.Fatal(err)
		}
		removed = true
	}
	for _, limit := range []int{20, 40, 80} {
		for _, quantization := range []string{content.QuantizationRQ8, content.QuantizationRQ4} {
			b.Logf("rescoreLimit=%d %s %s", limit, quantization, quantized[quantization][limit])
		}
	}
}

type indexBenchStats struct {
	latencies []time.Duration
	matches   int
}

func (s *indexBenchStats) String() string {
	slices.Sort(s.latencies)
	at := func(q float64) time.Duration {
		return s.latencies[int(math.Ceil(q*float64(len(s.latencies))))-1]
	}
	return fmt.Sprintf("recall@10=%.4f p50=%s p95=%s n=%d", float64(s.matches)/float64(indexBenchK*len(s.latencies)),
		at(.50).Round(time.Microsecond), at(.95).Round(time.Microsecond), len(s.latencies))
}

func indexBenchData(objects, heldOut int) (rows, queries [][]float32, ranks []int) {
	rng := rand.New(rand.NewPCG(742, 184))
	// A shared offset and 32 topics give centering a nonzero mean to learn.
	vector := func(topic int) []float32 {
		v := make([]float32, 768)
		var sum float64
		for j := range v {
			x := rng.NormFloat64() + .5
			if j/24 == topic {
				x += 2
			}
			v[j] = float32(x)
			sum += x * x
		}
		for j := range v {
			v[j] /= float32(math.Sqrt(sum))
		}
		return v
	}
	for i := range objects {
		rows = append(rows, vector(i%32))
	}
	for i := range heldOut {
		queries = append(queries, vector(i%32))
	}
	return rows, queries, rng.Perm(len(rows))
}

func indexBenchID(row int) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, strconv.AppendInt(nil, int64(row), 10))
}

func indexBenchTruth(b *testing.B, rows, queries [][]float32, ranks, selectivities []int) map[int][][]uuid.UUID {
	type result struct {
		row    int
		cosine float64
	}
	want := make(map[int][][]uuid.UUID)
	order := make([]result, len(rows))
	for _, query := range queries {
		for row, vector := range rows {
			var cosine float64
			for j, x := range query {
				cosine += float64(x) * float64(vector[j])
			}
			order[row] = result{row, cosine}
		}
		slices.SortFunc(order, func(a, b result) int {
			return cmp.Or(cmp.Compare(b.cosine, a.cosine), cmp.Compare(a.row, b.row))
		})
		for _, rate := range selectivities {
			best := make([]uuid.UUID, 0, indexBenchK)
			for _, candidate := range order {
				if ranks[candidate.row] < len(rows)*rate/1000 {
					best = append(best, indexBenchID(candidate.row))
					if len(best) == indexBenchK {
						break
					}
				}
			}
			if len(best) != indexBenchK {
				b.Fatalf("filter at %d/1000 has fewer than %d candidates", rate, indexBenchK)
			}
			want[rate] = append(want[rate], best)
		}
	}
	return want
}

func indexBenchImport(b *testing.B, ctx context.Context, client pb.WeaviateClient, collection string, rows [][]float32, ranks []int) {
	b.Helper()
	const batchSize = 256
	for start := 0; start < len(rows); start += batchSize {
		req := &pb.BatchObjectsRequest{}
		for i := start; i < min(start+batchSize, len(rows)); i++ {
			vector, err := content.VectorBytes(rows[i])
			if err != nil {
				b.Fatal(err)
			}
			req.Objects = append(req.Objects, &pb.BatchObject{
				Uuid: indexBenchID(i).String(), Collection: collection,
				Vectors: []*pb.Vectors{{Name: legacyVector, VectorBytes: vector, Type: pb.Vectors_VECTOR_TYPE_SINGLE_FP32}},
				Properties: &pb.BatchObject_Properties{NonRefProperties: &structpb.Struct{
					Fields: map[string]*structpb.Value{"filterRank": structpb.NewNumberValue(float64(ranks[i]))},
				}},
			})
		}
		reply, err := client.BatchObjects(ctx, req)
		if err != nil || len(reply.GetErrors()) != 0 {
			b.Fatalf("import from row %d: %v, %v", start, err, reply.GetErrors())
		}
	}
}

type indexBenchRAM struct{ heap, rss int64 }

func indexBenchMemory(b *testing.B, ctx context.Context, client *http.Client, metrics, heap string) indexBenchRAM {
	b.Helper()
	get := func(url string) []byte {
		b.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			b.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			b.Fatalf("%s returned %s", url, res.Status)
		}
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(res.Body); err != nil {
			b.Fatal(err)
		}
		return buf.Bytes()
	}
	get(heap + "?gc=1")
	var mem indexBenchRAM
	scan := bufio.NewScanner(bytes.NewReader(get(metrics)))
	for scan.Scan() {
		name, value, ok := strings.Cut(scan.Text(), " ")
		if !ok || (name != "go_memstats_heap_alloc_bytes" && name != "process_resident_memory_bytes") {
			continue
		}
		n, err := strconv.ParseFloat(value, 64)
		if err != nil {
			b.Fatal(err)
		}
		if name == "go_memstats_heap_alloc_bytes" {
			mem.heap = int64(n)
		} else {
			mem.rss = int64(n)
		}
	}
	if scan.Err() != nil || mem.heap == 0 || mem.rss == 0 {
		b.Fatalf("missing Weaviate memory metrics: %+v, %v", mem, scan.Err())
	}
	return mem
}

func indexBenchDisk(b *testing.B, path string) (indexBytes, collectionBytes int64) {
	b.Helper()
	err := filepath.WalkDir(path, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		collectionBytes += info.Size()
		if strings.Contains(path, legacyVector) {
			indexBytes += info.Size()
		}
		return nil
	})
	if err != nil || indexBytes == 0 {
		b.Fatalf("read index files in %s: %d bytes, %v", path, indexBytes, err)
	}
	return indexBytes, collectionBytes
}
