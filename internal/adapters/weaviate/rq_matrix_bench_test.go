//go:build linux

package weaviate

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/google/uuid"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const matrixCollection = "QuivrRQMatrix"

// BenchmarkRQMatrix starts an isolated Weaviate 1.40.8 process for each arm.
// Use its official Linux binary and a local filesystem with working fadvise.
// Free ports 54397–54402 and 2112 on a dedicated runner before starting.
//
//	QUIVR_INDEX_BENCH_BINARY=/path/to/weaviate go test ./internal/adapters/weaviate \
//	  -run '^$' -bench '^BenchmarkRQMatrix$' -benchtime=1x -timeout=45m -v
//
// QUIVR_INDEX_BENCH_ARM optionally selects one arm (C0 through C3). Compare
// runs on the same idle host. For cold runs we restart at a 256 MiB Go soft
// memory limit, then evict the fixture's object segments before every query.
// The compressed graph and other buckets can remain resident. Linux read_bytes
// reports whether the sweep actually caused reads at the process boundary.
func BenchmarkRQMatrix(b *testing.B) {
	binary := os.Getenv("QUIVR_INDEX_BENCH_BINARY")
	if binary == "" {
		b.Skip("set QUIVR_INDEX_BENCH_BINARY to the Weaviate 1.40.8 Linux binary")
	}
	if b.N != 1 {
		b.Fatal("use -benchtime=1x for one paired sweep")
	}
	b.StopTimer()
	ctx, cancel := context.WithTimeout(b.Context(), 40*time.Minute)
	defer cancel()

	const objects, heldOut = 50_000, 200
	rates := []int{1000, 500, 100, 10, 5}
	rows, queries, ranks := indexBenchData(objects, heldOut)
	truth := indexBenchTruth(b, rows, queries, ranks, rates)
	vectors := make([][]byte, len(queries))
	for i, query := range queries {
		var err error
		vectors[i], err = content.VectorBytes(query)
		if err != nil {
			b.Fatal(err)
		}
	}
	b.Logf("Weaviate 1.40.8; rows=%d held_out=%d dimensions=768; exact dot-product rankings over unit vectors", objects, heldOut)
	b.Log("arm regime selectivity recall ndcg p50_ms p95_ms p99_ms rss_bytes heap_alloc_bytes read_bytes vector_index_bytes object_lsm_bytes")
	selected := os.Getenv("QUIVR_INDEX_BENCH_ARM")
	type arm struct {
		id, quantization        string
		limit, connections, cut int
	}
	arms := []arm{
		{"C0", content.QuantizationRQ8, -1, 32, 40_000},
		{"C1", content.QuantizationRQ4, 64, 32, 40_000},
		{"C2", content.QuantizationRQ4, 64, 16, 10_000},
		{"C3", content.QuantizationRQ4, 128, 16, 10_000},
	}
	if selected != "" && !slices.ContainsFunc(arms, func(a arm) bool { return a.id == selected }) {
		b.Fatalf("unknown arm %q", selected)
	}
	baseline := make(map[string]float64)
	for _, a := range arms {
		if selected != "" && selected != a.id {
			continue
		}
		root := b.TempDir()
		data := filepath.Join(root, "data")
		server := startMatrixServer(b, ctx, binary, data, "768MiB")
		index := &content.VectorIndex{Quantization: a.quantization, RescoreLimit: a.limit}
		vector := vectorConfig("cosine", index, filterPathseer)
		config := vector["vectorIndexConfig"].(map[string]any)
		config["maxConnections"] = a.connections
		config["flatSearchCutoff"] = a.cut
		server.call(b, ctx, http.MethodPost, "/v1/schema", map[string]any{
			"class":        matrixCollection,
			"vectorConfig": map[string]any{legacyVector: vector},
			"properties": []map[string]any{{
				"name": "filterRank", "dataType": []string{"int"},
				"indexFilterable": false, "indexRangeFilters": true,
			}},
		}, nil)
		var schema map[string]any
		server.call(b, ctx, http.MethodGet, "/v1/schema/"+matrixCollection, nil, &schema)
		raw := schema["vectorConfig"].(map[string]any)[legacyVector]
		got := hnswQueryConfig(raw)
		rq, _, valid := rqSetting(raw, index)
		if !valid || rq["rescoreLimit"] != float64(a.limit) ||
			got["maxConnections"] != float64(a.connections) || got["flatSearchCutoff"] != float64(a.cut) ||
			got["filterStrategy"] != filterPathseer {
			b.Fatalf("%s schema mismatch: %v", a.id, got)
		}
		b.Logf("%s schema rq=%v maxConnections=%v flatSearchCutoff=%v filterStrategy=%v", a.id, rq, got["maxConnections"], got["flatSearchCutoff"], got["filterStrategy"])
		indexBenchImport(b, ctx, server.client, matrixCollection, rows, ranks)
		server.stop(b)

		shard, err := filepath.Glob(filepath.Join(data, strings.ToLower(matrixCollection), "*", "lsm"))
		if err != nil || len(shard) != 1 {
			b.Fatalf("%s expected one shard, got %v: %v", a.id, shard, err)
		}
		objectDir := filepath.Join(shard[0], "objects")
		indexBytes := matrixDiskBytes(b, ctx,
			filepath.Join(filepath.Dir(shard[0]), "vectors_"+legacyVector+".hnsw.commitlog.d"),
			filepath.Join(shard[0], "vectors_compressed_"+legacyVector))
		objectBytes := matrixDiskBytes(b, ctx, objectDir)
		for _, regime := range []struct{ name, heapLimit string }{{"warm", "768MiB"}, {"cold", "256MiB"}} {
			server = startMatrixServer(b, ctx, binary, data, regime.heapLimit)
			var evict func()
			if regime.name == "cold" {
				evict = matrixEvictObjects(b, objectDir)
			}
			for _, rate := range rates {
				request := matrixRequest(objects, rate)
				if evict == nil {
					server.measure(b, ctx, request, vectors, truth[rate], nil)
				}
				before := server.readBytes(b)
				stats := server.measure(b, ctx, request, vectors, truth[rate], evict)
				readBytes := server.readBytes(b) - before
				rss, heap := server.memory(b, ctx)
				b.Logf("%s %s %.1f %.5f %.5f %.3f %.3f %.3f %d %d %d %d %d",
					a.id, regime.name, float64(rate)/10, stats.recall, stats.ndcg,
					stats.percentile(.5), stats.percentile(.95), stats.percentile(.99),
					rss, heap, readBytes, indexBytes, objectBytes)
				key := fmt.Sprintf("%s/%d", regime.name, rate)
				if a.id == "C0" {
					baseline[key] = stats.recall
				} else if base, ok := baseline[key]; ok && stats.recall < base*.985 {
					b.Logf("RECALL GUARDRAIL %s %s failed: %.3f%% relative vs C0", a.id, key, 100*(stats.recall/base-1))
				}
			}
			server.stop(b)
		}
	}
}

type matrixServer struct {
	store  *Store
	client pb.WeaviateClient
	cmd    *exec.Cmd
	stopFn func() error
}

func startMatrixServer(b *testing.B, ctx context.Context, binary, data, heapLimit string) *matrixServer {
	b.Helper()
	const endpoint = "http://127.0.0.1:54397"
	log, err := os.CreateTemp(filepath.Dir(data), "weaviate-*.log")
	if err != nil {
		b.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary, "--scheme", "http", "--host", "127.0.0.1", "--port", "54397")
	cmd.Env = []string{
		"AUTHENTICATION_ANONYMOUS_ACCESS_ENABLED=true", "DISABLE_TELEMETRY=true",
		"PERSISTENCE_DATA_PATH=" + data, "PERSISTENCE_LSM_ACCESS_STRATEGY=pread",
		"PERSISTENCE_MAX_REUSE_WAL_SIZE=0", "ASYNC_INDEXING=false",
		"CLUSTER_HOSTNAME=matrix", "CLUSTER_ADVERTISE_ADDR=127.0.0.1",
		"GRPC_PORT=54398", "CLUSTER_GOSSIP_BIND_PORT=54399", "CLUSTER_DATA_BIND_PORT=54400",
		"RAFT_PORT=54401", "RAFT_INTERNAL_RPC_PORT=54402",
		"PROMETHEUS_MONITORING_ENABLED=true", "LOG_LEVEL=warn", "GOMAXPROCS=4",
		"GOMEMLIMIT=" + heapLimit,
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		log.Close()
		b.Fatal(err)
	}
	log.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	server := &matrixServer{store: New(endpoint), cmd: cmd}
	server.stopFn = func() error {
		_ = cmd.Process.Signal(unix.SIGTERM)
		select {
		case err := <-done:
			return err
		case <-time.After(35 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			return fmt.Errorf("Weaviate shutdown timed out")
		}
	}
	b.Cleanup(func() {
		if server.stopFn != nil {
			server.stop(b)
		}
	})
	ready, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		if _, err := server.store.call(ready, http.MethodGet, "/v1/.well-known/ready", nil, nil); err == nil {
			break
		}
		select {
		case err := <-done:
			server.stopFn = nil
			details, _ := os.ReadFile(log.Name())
			b.Fatalf("Weaviate exited: %v\n%s", err, details)
		case <-ready.Done():
			details, _ := os.ReadFile(log.Name())
			b.Fatalf("Weaviate readiness: %v\n%s", ready.Err(), details)
		case <-poll.C:
		}
	}
	var meta struct{ Version string }
	server.call(b, ctx, http.MethodGet, "/v1/meta", nil, &meta)
	if meta.Version != "1.40.8" {
		b.Fatalf("expected Weaviate 1.40.8, got %q", meta.Version)
	}
	conn, err := grpc.NewClient("127.0.0.1:54398", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { conn.Close() })
	server.client = pb.NewWeaviateClient(conn)
	return server
}

func (s *matrixServer) stop(b *testing.B) {
	b.Helper()
	err := s.stopFn()
	s.stopFn = nil
	if err != nil {
		b.Fatal(err)
	}
}

func (s *matrixServer) call(b *testing.B, ctx context.Context, method, path string, in, out any) {
	b.Helper()
	if _, err := s.store.call(ctx, method, path, in, out); err != nil {
		b.Fatalf("%s %s: %v", method, path, err)
	}
}

func matrixRequest(objects, rate int) *pb.SearchRequest {
	request := &pb.SearchRequest{
		Collection: matrixCollection, Limit: indexBenchK, Uses_127Api: true,
		Metadata: &pb.MetadataRequest{Uuid: true},
		NearVector: &pb.NearVector{
			Targets: &pb.Targets{TargetVectors: []string{legacyVector}},
			Vectors: []*pb.Vectors{{Type: pb.Vectors_VECTOR_TYPE_SINGLE_FP32}},
		},
	}
	if rate < 1000 {
		request.Filters = &pb.Filters{
			Operator:  pb.Filters_OPERATOR_LESS_THAN,
			Target:    &pb.FilterTarget{Target: &pb.FilterTarget_Property{Property: "filterRank"}},
			TestValue: &pb.Filters_ValueInt{ValueInt: int64(objects * rate / 1000)},
		}
	}
	return request
}

type matrixStats struct {
	latency      []time.Duration
	recall, ndcg float64
}

func (s *matrixServer) measure(b *testing.B, ctx context.Context, req *pb.SearchRequest, vectors [][]byte, truth [][]uuid.UUID, evict func()) matrixStats {
	b.Helper()
	var idealDCG float64
	for rank := range indexBenchK {
		idealDCG += 1 / math.Log2(float64(rank+2))
	}
	var stats matrixStats
	for i, vector := range vectors {
		if evict != nil {
			evict()
		}
		req.NearVector.Vectors[0].VectorBytes = vector
		start := time.Now()
		reply, err := s.client.Search(ctx, req)
		stats.latency = append(stats.latency, time.Since(start))
		if err != nil || len(reply.GetResults()) != indexBenchK {
			b.Fatalf("query %d: got %d hits: %v", i, len(reply.GetResults()), err)
		}
		seen := make(map[uuid.UUID]bool, indexBenchK)
		for rank, hit := range reply.GetResults() {
			id, err := uuid.FromBytes(hit.GetMetadata().GetIdAsBytes())
			if len(hit.GetMetadata().GetIdAsBytes()) == 0 {
				id, err = uuid.Parse(hit.GetMetadata().GetId())
			}
			if err != nil || seen[id] {
				b.Fatalf("query %d rank %d invalid or duplicate UUID %s: %v", i, rank, id, err)
			}
			seen[id] = true
			if slices.Contains(truth[i], id) {
				stats.recall++
				stats.ndcg += 1 / math.Log2(float64(rank+2))
			}
		}
	}
	stats.recall /= float64(len(vectors) * indexBenchK)
	stats.ndcg /= float64(len(vectors)) * idealDCG
	slices.Sort(stats.latency)
	return stats
}

func (s matrixStats) percentile(q float64) float64 {
	return float64(s.latency[int(math.Ceil(q*float64(len(s.latency))))-1]) / float64(time.Millisecond)
}

func matrixDiskBytes(b *testing.B, ctx context.Context, paths ...string) int64 {
	b.Helper()
	out, err := exec.CommandContext(ctx, "du", append([]string{"-sbc", "--"}, paths...)...).CombinedOutput()
	if err != nil {
		b.Fatalf("du: %v: %s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	total, _, _ := strings.Cut(lines[len(lines)-1], "\t")
	n, err := strconv.ParseInt(total, 10, 64)
	if err != nil {
		b.Fatalf("du total: %v: %s", err, out)
	}
	return n
}

func matrixEvictObjects(b *testing.B, dir string) func() {
	b.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.db"))
	if err != nil || len(paths) == 0 {
		b.Fatalf("find persisted object segments: %v (%v)", paths, err)
	}
	var files []*os.File
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			b.Fatal(err)
		}
		files = append(files, file)
		b.Cleanup(func() { file.Close() })
	}
	return func() {
		for _, file := range files {
			if err := unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_DONTNEED); err != nil {
				b.Fatalf("evict %s: %v", file.Name(), err)
			}
		}
	}
}

func (s *matrixServer) readBytes(b *testing.B) int64 {
	b.Helper()
	return matrixProcStat(b, s.cmd.Process.Pid, "io", "read_bytes:")
}

func matrixProcStat(b *testing.B, pid int, file, key string) int64 {
	b.Helper()
	body, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), file))
	if err != nil {
		b.Fatal(err)
	}
	for line := range strings.SplitSeq(string(body), "\n") {
		if rest, ok := strings.CutPrefix(line, key); ok {
			n, err := strconv.ParseInt(strings.Fields(rest)[0], 10, 64)
			if err != nil {
				b.Fatal(err)
			}
			return n
		}
	}
	b.Fatalf("%s missing from /proc/%d/%s", key, pid, file)
	return 0
}

func (s *matrixServer) memory(b *testing.B, ctx context.Context) (rss, heap int64) {
	b.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:2112/metrics", nil)
	if err != nil {
		b.Fatal(err)
	}
	res, err := s.store.Client.Do(req)
	if err != nil {
		b.Fatal(err)
	}
	defer res.Body.Close()
	metrics, err := io.ReadAll(res.Body)
	if err != nil {
		b.Fatal(err)
	}
	for line := range strings.SplitSeq(string(metrics), "\n") {
		if value, ok := strings.CutPrefix(line, "go_memstats_alloc_bytes "); ok {
			n, err := strconv.ParseFloat(value, 64)
			if err != nil {
				b.Fatal(err)
			}
			return matrixProcStat(b, s.cmd.Process.Pid, "status", "VmRSS:") * 1024, int64(n)
		}
	}
	b.Fatal("missing go_memstats_alloc_bytes")
	return 0, 0
}
