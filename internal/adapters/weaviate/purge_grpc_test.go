package weaviate

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type batchDeleteReplyFixture struct {
	pb.WeaviateClient
	reply *pb.BatchDeleteReply
	err   error
	calls int
}

func (f *batchDeleteReplyFixture) BatchDelete(context.Context, *pb.BatchDeleteRequest, ...grpc.CallOption) (*pb.BatchDeleteReply, error) {
	f.calls++
	return f.reply, f.err
}

func TestVersionPurgeGRPCCompletionAndFallback(t *testing.T) {
	limit := int64(4)
	for _, tc := range []struct {
		name     string
		reply    *pb.BatchDeleteReply
		rpcErr   error
		fallback bool
		want     retrieval.PurgeResult
		wantErr  bool
	}{
		{name: "under cap", reply: &pb.BatchDeleteReply{Matches: 3, Successful: 3, Limit: &limit}, want: retrieval.PurgeResult{Deleted: 3, Complete: true}},
		{name: "capped", reply: &pb.BatchDeleteReply{Matches: 5, Successful: 4, Limit: &limit}, want: retrieval.PurgeResult{Deleted: 4, RemainingAtLeast: 1}},
		{name: "failed objects", reply: &pb.BatchDeleteReply{Matches: 3, Successful: 2, Failed: 1, Limit: &limit}, want: retrieval.PurgeResult{Deleted: 2}, wantErr: true},
		{name: "absent cap", reply: &pb.BatchDeleteReply{Matches: 3, Successful: 3}, want: retrieval.PurgeResult{Deleted: 3}},
		{name: "empty without cap", reply: &pb.BatchDeleteReply{}, fallback: true, want: retrieval.PurgeResult{Complete: true}},
		{name: "unimplemented", rpcErr: status.Error(codes.Unimplemented, "old server"), fallback: true, want: retrieval.PurgeResult{Complete: true}},
		{name: "unknown transport outcome", rpcErr: status.Error(codes.Unavailable, "lost reply"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var restCalls atomic.Int64
			rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				restCalls.Add(1)
				if r.Method != http.MethodDelete || r.URL.Path != "/v1/batch/objects" {
					t.Errorf("unexpected REST request %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, "{\"results\":{\"matches\":0,\"limit\":4,\"successful\":0,\"failed\":0}}")
			}))
			defer rest.Close()
			store := New(rest.URL)
			rpc := &batchDeleteReplyFixture{reply: tc.reply, err: tc.rpcErr}
			store.grpc = rpc
			got, err := store.PurgeVersion(t.Context(), "Fixture", "org", "version")
			if (err != nil) != tc.wantErr || got != tc.want || rpc.calls != 1 ||
				(restCalls.Load() == 1) != tc.fallback || restCalls.Load() > 1 {
				t.Fatalf("result=%+v err=%v gRPC=%d REST=%d", got, err, rpc.calls, restCalls.Load())
			}
		})
	}
}
