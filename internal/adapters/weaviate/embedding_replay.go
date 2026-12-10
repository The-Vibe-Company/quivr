package weaviate

import (
	"context"
	"errors"
	"fmt"
	"slices"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
)

// Stage-2 attach is zero-clobber and replay is zero-write. Each enriched
// object's identity hashes every named-vector payload it carries, so a vector
// set that is already stored is never written again, and an ID is never
// upserted with a different set of named vectors. Weaviate replaces an
// object's whole vector map on a gRPC batch upsert, so this is what keeps an
// upsert from wiping another space.
//
// Weaviate has no tombstone-free way to add a named vector to an existing
// object. Any vector change gives the object a new docID. A REST PATCH or a
// batch upsert then deletes the old docID from the vector index of every
// vector it writes, and an object delete does so in every vector index of the
// shard. So the only write that never tombstones is one that is never issued.
// The attach path already skips identical payloads. This file makes the
// identity check behind that skip cheap at 500M-object scale.
//
// verifyEmbeddingReplay confirms that the enriched objects a Stage-2 attach
// found by identity still hold exactly the requested named vectors. One gRPC
// read per window returns only the named vectors being attached, as raw
// little-endian payloads, plus the properties being compared. The REST
// fallback is one GET per object returning every named vector as JSON floats
// and every property. Any uncertainty (error, response cap, omitted or
// mismatched object) defers that window to the authoritative per-object REST
// reads. Their result and error classification are unchanged.
func (s *Store) verifyEmbeddingReplay(ctx context.Context, objects []projectionObject) error {
	if len(objects) == 0 {
		return nil
	}
	if s.grpc == nil {
		return s.verifyBatch(ctx, objects)
	}
	for _, window := range embeddingReplayWindows(objects) {
		if err := s.grpcVerifyEmbeddingReplay(ctx, window); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err := s.verifyBatch(ctx, window); err != nil {
				return err
			}
		}
	}
	return nil
}

// embeddingReplayResponseBudget keeps a verification window's expected vector
// payload well under the response cap, so a window seldom needs the fallback.
const embeddingReplayResponseBudget = grpcAnchorBatchLimit / 2

// embeddingReplayWindows splits objects into windows of at most
// grpcClassifyBatch objects whose vector payloads fit the response budget.
// The windows are subslices of objects; nothing is copied.
func embeddingReplayWindows(objects []projectionObject) [][]projectionObject {
	var windows [][]projectionObject
	start, size := 0, 0
	for i := range objects {
		bytes := estimatedObjectBytes(objects[i])
		if i > start && (i-start == grpcClassifyBatch || size+bytes > embeddingReplayResponseBudget) {
			windows = append(windows, objects[start:i])
			start, size = i, 0
		}
		size += bytes
	}
	return append(windows, objects[start:])
}

var errEmbeddingReplayUnverified = errors.New("embedding replay not verified by batch read")

// grpcVerifyEmbeddingReplay verifies one window, which shares a collection
// and the tenant of ctx. It reports errEmbeddingReplayUnverified when the
// read cannot prove every object identical.
func (s *Store) grpcVerifyEmbeddingReplay(ctx context.Context, objects []projectionObject) (err error) {
	ids := make([]string, 0, len(objects))
	pending := make(map[string]*projectionObject, len(objects))
	var vectors, properties []string
	for i := range objects {
		object := &objects[i]
		if object.Class != objects[0].Class {
			return errEmbeddingReplayUnverified
		}
		if _, dup := pending[object.ID]; dup {
			return errEmbeddingReplayUnverified
		}
		ids = append(ids, object.ID)
		pending[object.ID] = object
		for name := range object.Vectors {
			if !slices.Contains(vectors, name) {
				vectors = append(vectors, name)
			}
		}
		for name := range object.Properties {
			if !slices.Contains(properties, name) {
				properties = append(properties, name)
			}
		}
	}
	if len(vectors) == 0 {
		return errEmbeddingReplayUnverified
	}
	slices.Sort(vectors)
	slices.Sort(properties)
	request := &pb.SearchRequest{
		Collection: objects[0].Class, Limit: uint32(len(ids)),
		Filters: containsAny("id", ids).proto(), Uses_127Api: true,
		Properties: &pb.PropertiesRequest{NonRefProperties: properties},
		Metadata:   &pb.MetadataRequest{Uuid: true, Vectors: vectors},
	}
	results, err := s.grpcSearch(ctx, request, telemetry.OpRead, grpcAnchorBatchLimit, false)
	if err != nil {
		return err
	}
	defer func() {
		if r := recover(); r != nil {
			logRecoveredGRPCPanic(ctx, "verify_embedding_replay", r)
			err = fmt.Errorf("projection decode panic: %w", retrieval.ErrUnavailable)
		}
	}()
	if len(results) != len(ids) {
		return errEmbeddingReplayUnverified
	}
	for _, result := range results {
		metadata := result.GetMetadata()
		id := grpcObjectID(metadata)
		want := pending[id]
		if want == nil || !sameEmbeddingReplayProperties(result.GetProperties().GetNonRefProps(), want.Properties) ||
			!sameReplayVectors(metadata.GetVectors(), want) {
			return errEmbeddingReplayUnverified
		}
		delete(pending, id)
	}
	return nil
}

// sameEmbeddingReplayProperties applies verifyObject's exact property rule
// to a gRPC result. Unlike a document replay, an attach compares no display
// properties, so there is nothing to tolerate.
func sameEmbeddingReplayProperties(properties *pb.Properties, want map[string]any) bool {
	stored := make(map[string]any, len(want))
	for name := range want {
		value := properties.GetFields()[name]
		if value == nil {
			continue
		}
		if _, null := value.GetKind().(*pb.Value_NullValue); null {
			continue
		}
		converted, ok := protoValue(value)
		if !ok {
			return false
		}
		stored[name] = converted
	}
	return sameProperties(stored, want)
}
