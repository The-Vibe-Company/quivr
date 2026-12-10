package weaviate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

func (s *Store) grpcPooled() *grpcPooledClient {
	if pooled, ok := s.grpc.(*grpcPooledClient); ok {
		return pooled
	}
	return nil
}

func (s *Store) grpcBreaker(ctx context.Context, collection, operation string) *circuitBreaker {
	if pooled := s.grpcPooled(); pooled != nil {
		return pooled.breakers.forScope(breakerScope{
			collection: collection, tenant: tenantFrom(ctx), operation: operation,
			bulk: workqueue.Class(ctx) == workqueue.Bulk,
		})
	}
	return nil
}

func (s *Store) rpcContext(ctx context.Context, operation string, callerDeadline bool) (context.Context, context.CancelFunc) {
	return s.rpcContextTimeout(ctx, operation, callerDeadline, s.Client.Timeout)
}

func (s *Store) rpcContextTimeout(ctx context.Context, operation string, callerDeadline bool, timeout time.Duration) (context.Context, context.CancelFunc) {
	if metrics := s.metrics.Load(); metrics != nil {
		metrics.Record(telemetry.DependencyWeaviate, telemetry.ProtocolGRPC, operation)
	}
	if s.apiKey != "" {
		md, ok := metadata.FromOutgoingContext(ctx)
		if !ok {
			if pooled := s.grpcPooled(); pooled != nil && pooled.authMD != nil {
				ctx = metadata.NewOutgoingContext(ctx, pooled.authMD)
			} else {
				ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+s.apiKey))
			}
		} else {
			md = md.Copy()
			md.Set("authorization", "Bearer "+s.apiKey)
			ctx = metadata.NewOutgoingContext(ctx, md)
		}
	}
	if _, bounded := ctx.Deadline(); callerDeadline && bounded || timeout == 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func vectorMessage(name string, vector []float32) (*pb.Vectors, error) {
	raw, err := content.VectorBytes(vector)
	if err != nil {
		return nil, err
	}
	return &pb.Vectors{Name: name, VectorBytes: raw, Type: pb.Vectors_VECTOR_TYPE_SINGLE_FP32}, nil
}

func batchObject(object projectionObject) (*pb.BatchObject, error) {
	packed := new(struct {
		object     pb.BatchObject
		properties pb.BatchObject_Properties
		scalars    structpb.Struct
	})
	fields := make(map[string]*structpb.Value, len(object.Properties))
	packed.scalars.Fields = fields
	packed.properties.NonRefProperties = &packed.scalars
	out := &packed.object
	out.Collection, out.Tenant, out.Uuid = object.Class, object.Tenant, object.ID
	out.Properties = &packed.properties
	// Keep text values and their oneof wrappers together. Text accounts for
	// most projected properties and otherwise takes two allocations per key.
	textCount := 0
	for _, value := range object.Properties {
		if _, ok := value.(string); ok {
			textCount++
		}
	}
	text := make([]struct {
		value structpb.Value
		kind  structpb.Value_StringValue
	}, textCount)
	nextText := 0
	for name, value := range object.Properties {
		if !utf8.ValidString(name) {
			return nil, errors.New("invalid projection property name")
		}
		switch value := value.(type) {
		case string:
			if !utf8.ValidString(value) {
				return nil, errors.New("invalid UTF-8 in projection property")
			}
			entry := &text[nextText]
			nextText++
			entry.kind.StringValue = value
			entry.value.Kind = &entry.kind
			fields[name] = &entry.value
		case []string:
			if len(value) == 0 {
				out.Properties.EmptyListProps = append(out.Properties.EmptyListProps, name)
			} else {
				out.Properties.TextArrayProperties = append(out.Properties.TextArrayProperties, &pb.TextArrayProperties{PropName: name, Values: value})
			}
		case bool:
			fields[name] = structpb.NewBoolValue(value)
		case int64:
			fields[name] = structpb.NewNumberValue(float64(value))
		case int:
			fields[name] = structpb.NewNumberValue(float64(value))
		case float64:
			fields[name] = structpb.NewNumberValue(value)
		default:
			// Preserve the protobuf library's representation for other
			// values copied from existing objects, off the scalar path.
			encoded, err := structpb.NewValue(value)
			if err != nil {
				return nil, err
			}
			fields[name] = encoded
		}
	}
	if len(object.Vectors) > 0 {
		out.Vectors = make([]*pb.Vectors, 0, len(object.Vectors))
	}
	for name, vector := range object.Vectors {
		if raw, ok := object.encoded[name]; ok {
			out.Vectors = append(out.Vectors, &pb.Vectors{Name: name, VectorBytes: raw, Type: pb.Vectors_VECTOR_TYPE_SINGLE_FP32})
			continue
		}
		packed, err := vectorMessage(name, vector)
		if err != nil {
			return nil, err
		}
		out.Vectors = append(out.Vectors, packed)
	}
	return out, nil
}

// grpcBatchAttempts bounds the sends of one batch: the first send, then
// re-sends of only the objects the provider rejected in its reply.
const grpcBatchAttempts = 3

var errBatchUnacknowledged = errors.New("projection batch unacknowledged")

// grpcInsertBatch re-sends only the objects a reply rejects and reconciles a
// lost reply by reading back the objects of the send that lost it.
func (s *Store) grpcInsertBatch(ctx context.Context, objects []projectionObject) error {
	packed := make([]*pb.BatchObject, len(objects))
	for i, object := range objects {
		message, err := batchObject(object)
		if err != nil {
			return errors.New("invalid projection batch object")
		}
		packed[i] = message
	}
	for attempt := 1; ; attempt++ {
		rejected, err := s.grpcSendBatch(ctx, packed)
		if errors.Is(err, errBatchUnacknowledged) {
			verified := s.verifyBatch(ctx, objects)
			var cause workqueue.Congestion
			if verified != nil && errors.As(err, &cause) {
				return errors.Join(verified, cause)
			}
			return verified
		}
		if err != nil {
			return err
		}
		if len(rejected) == 0 {
			return nil
		}
		if attempt == grpcBatchAttempts {
			// Provider messages can quote request data; report only the count.
			return fmt.Errorf("projection publication failed (%d objects rejected)", len(rejected))
		}
		retryObjects := make([]projectionObject, len(rejected))
		retryPacked := make([]*pb.BatchObject, len(rejected))
		for j, i := range rejected {
			retryObjects[j], retryPacked[j] = objects[i], packed[i]
		}
		objects, packed = retryObjects, retryPacked
	}
}

// batchSize estimates the encoded size of a batch from what dominates it,
// vector payloads and property text, without walking it through proto.Size.
func batchSize(objects []*pb.BatchObject) int {
	size := 0
	for _, object := range objects {
		size += len(object.GetUuid()) + len(object.GetCollection()) + len(object.GetTenant())
		for _, vector := range object.GetVectors() {
			size += len(vector.GetName()) + len(vector.GetVectorBytes())
		}
		for _, list := range object.GetProperties().GetTextArrayProperties() {
			size += len(list.GetPropName())
			for _, value := range list.GetValues() {
				size += len(value)
			}
		}
		size += structSize(object.GetProperties().GetNonRefProperties())
	}
	return size
}

func structSize(value *structpb.Struct) int {
	size := 0
	for key, field := range value.GetFields() {
		size += len(key) + valueSize(field)
	}
	return size
}

func valueSize(value *structpb.Value) int {
	switch kind := value.GetKind().(type) {
	case *structpb.Value_StringValue:
		return len(kind.StringValue)
	case *structpb.Value_StructValue:
		return structSize(kind.StructValue)
	case *structpb.Value_ListValue:
		size := 0
		for _, item := range kind.ListValue.GetValues() {
			size += valueSize(item)
		}
		return size
	default:
		return 8
	}
}

// bulkWriteConcurrency bounds the bulk-class batch writes in flight per Store,
// one per process, so rebuilds and backfills cannot hold every shard lock and
// gRPC stream that live ingestion and search share. Live writes never take
// this semaphore.
const bulkWriteConcurrency = 12

// admitWrite waits for a bulk write slot when ctx carries the bulk work class.
// Live writes are never queued behind bulk ones. The wait ends with ctx, before
// anything is sent.
func (s *Store) admitWrite(ctx context.Context) (func(), error) {
	if s.bulkWrites == nil || workqueue.Class(ctx) != workqueue.Bulk {
		return func() {}, nil
	}
	if err := s.bulkWrites.Acquire(ctx, 1); err != nil {
		return nil, fmt.Errorf("projection bulk write not admitted: %w", err)
	}
	return func() { s.bulkWrites.Release(1) }, nil
}

// grpcSendBatch sends one batch under a deadline sized to its encoding and
// returns the ascending, distinct indexes of the objects the reply rejects.
// The deadline starts once a bulk write is admitted.
func (s *Store) grpcSendBatch(ctx context.Context, objects []*pb.BatchObject) ([]int, error) {
	release, err := s.admitWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	request := &pb.BatchObjectsRequest{Objects: objects}
	rpcCtx, cancel := s.rpcContextTimeout(ctx, telemetry.OpWrite, false, s.writeTimeout(batchSize(objects)))
	defer cancel()
	reply, err := s.grpc.BatchObjects(rpcCtx, request)
	if err != nil {
		switch status.Code(err) {
		case codes.DeadlineExceeded:
			if ctx.Err() == nil {
				return nil, errors.Join(errBatchUnacknowledged, workqueue.DependencyTimeout)
			}
			return nil, errBatchUnacknowledged
		case codes.ResourceExhausted:
			failure := fmt.Errorf("projection batch request failed (gRPC %s)", codes.ResourceExhausted)
			if strings.Contains(status.Convert(err).Message(), "message larger than max") {
				return nil, failure
			}
			return nil, errors.Join(failure, workqueue.QueueSaturated)
		case codes.Unavailable:
			if ctx.Err() == nil {
				return nil, errors.Join(errBatchUnacknowledged, workqueue.DependencyUnavailable)
			}
			return nil, errBatchUnacknowledged
		case codes.Canceled, codes.Unknown, codes.Internal:
			return nil, errBatchUnacknowledged
		default:
			return nil, fmt.Errorf("projection batch request failed (gRPC %s)", status.Code(err))
		}
	}
	replyErrors := reply.GetErrors()
	if len(replyErrors) == 0 {
		return nil, nil
	}
	failed := make([]bool, len(objects))
	for _, rejected := range replyErrors {
		i := int(rejected.GetIndex())
		if i < 0 || i >= len(objects) {
			return nil, errors.New("projection publication response invalid")
		}
		failed[i] = true
	}
	indexes := make([]int, 0, len(replyErrors))
	for i, bad := range failed {
		if bad {
			indexes = append(indexes, i)
		}
	}
	return indexes, nil
}

// grpcDeletePurgeWindow deletes a previously selected, bounded set of IDs.
// The REST selection still supplies the provider cap and proves completion.
func (s *Store) grpcDeletePurgeWindow(ctx context.Context, collection string, where filter, count int) (retrieval.PurgeResult, error) {
	reply, err := s.grpcPurge(ctx, collection, where)
	if err != nil {
		return retrieval.PurgeResult{}, err
	}
	if reply.GetMatches() > int64(count) {
		return retrieval.PurgeResult{}, errors.New("projection purge result exceeds selection")
	}
	return grpcPurgeResult(reply)
}

func (s *Store) grpcPurge(ctx context.Context, collection string, where filter) (*pb.BatchDeleteReply, error) {
	rpcCtx, cancel := s.rpcContextTimeout(ctx, telemetry.OpWrite, false, s.purgeRequestTimeout())
	defer cancel()
	req := &pb.BatchDeleteRequest{Collection: collection, Filters: where.proto()}
	if tenant := tenantFrom(ctx); tenant != "" {
		req.Tenant = &tenant
	}
	reply, err := s.grpc.BatchDelete(rpcCtx, req)
	if err != nil {
		code := status.Code(err)
		if code == codes.Unimplemented {
			return nil, errBatchDeleteUnavailable
		}
		if code == codes.DeadlineExceeded && ctx.Err() == nil {
			return nil, context.DeadlineExceeded
		}
		// Weaviate also returns Unknown for some application errors when a
		// class has been retired. A separate schema read must confirm absence.
		if code == codes.NotFound || code == codes.Unknown {
			return nil, &purgeRejected{message: "projection purge gRPC " + code.String()}
		}
		return nil, fmt.Errorf("projection purge gRPC %s", code)
	}
	matches, successful, failed := reply.GetMatches(), reply.GetSuccessful(), reply.GetFailed()
	if reply == nil || matches < 0 || int64(int(matches)) != matches ||
		successful < 0 || failed < 0 || successful > matches || failed > matches-successful {
		return nil, errors.New("projection purge result missing or invalid")
	}
	return reply, nil
}

func grpcPurgeResult(reply *pb.BatchDeleteReply) (retrieval.PurgeResult, error) {
	successful, failed := reply.GetSuccessful(), reply.GetFailed()
	result := retrieval.PurgeResult{Deleted: int(successful)}
	if failed > 0 {
		return result, fmt.Errorf("projection delete: %d failed, %d successful", failed, successful)
	}
	return result, nil
}

func searchRequest(collection string, branch searchBranch, where filter, order searchOrder, limit int, fields []string) (*pb.SearchRequest, error) {
	operator, err := keywordOperator(branch.match)
	if err != nil {
		return nil, err
	}
	request := &pb.SearchRequest{
		Collection: collection, Limit: uint32(limit), Filters: where.proto(), Uses_127Api: true,
		Properties: &pb.PropertiesRequest{NonRefProperties: fields},
		Metadata:   &pb.MetadataRequest{},
	}
	if branch.groupBy != "" {
		request.GroupBy = &pb.GroupBy{
			Path: []string{branch.groupBy}, NumberOfGroups: int32(branch.groupCount),
			ObjectsPerGroup: int32(max(1, branch.groupSize)),
		}
	}
	if order.field != "" {
		request.SortBy = []*pb.SortBy{{Path: []string{order.field}, Ascending: !order.desc}}
	}
	if branch.mode == "lexical" {
		request.Metadata.Score = true
		request.Bm25Search = &pb.BM25{Query: branch.query, Properties: branch.properties, SearchOperator: operator}
	}
	if branch.mode == "semantic" || branch.mode == "hybrid" {
		vector, err := vectorMessage("", branch.vector)
		if err != nil {
			return nil, err
		}
		vectors := []*pb.Vectors{vector}
		targets := &pb.Targets{TargetVectors: []string{branch.target}}
		if branch.mode == "semantic" {
			request.Metadata.Distance = true
			request.NearVector = &pb.NearVector{Vectors: vectors, Targets: targets}
		} else {
			fusion := pb.Hybrid_FUSION_TYPE_RELATIVE_SCORE
			if branch.ranked {
				fusion = pb.Hybrid_FUSION_TYPE_RANKED
			}
			alpha := float32(branch.alpha)
			request.Metadata.Score = true
			request.HybridSearch = &pb.Hybrid{
				Query: branch.query, Properties: branch.properties, Vectors: vectors, Targets: targets,
				FusionType: fusion, AlphaParam: &alpha, UseAlphaParam: true, Bm25SearchOperator: operator,
			}
		}
	}
	return request, nil
}

func logRecoveredGRPCPanic(ctx context.Context, path string, recovered any) {
	slog.ErrorContext(ctx, "recovered weaviate gRPC panic",
		"component", "weaviate.grpc",
		"path", path,
		"panic_type", fmt.Sprintf("%T", recovered),
		"stack", string(debug.Stack()),
	)
}

func classifyGRPCError(ctx, rpcCtx context.Context, err error) (classified error, tripBreaker bool) {
	code := status.Code(err)
	if code == codes.ResourceExhausted && strings.Contains(status.Convert(err).Message(), "received message larger than max") {
		return errResponseLimit, false
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("projection query failed (gRPC %s): %w", code, context.Canceled), false
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("projection query failed (gRPC %s): %w", code, context.DeadlineExceeded), false
	}
	if errors.Is(rpcCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || code == codes.DeadlineExceeded {
		return fmt.Errorf("projection query failed (gRPC %s): %w", code, context.DeadlineExceeded), true
	}
	if errors.Is(rpcCtx.Err(), context.Canceled) {
		return fmt.Errorf("projection query failed (gRPC %s): %w", code, context.Canceled), false
	}
	// During a rolling schema update a replica may reject just the
	// optional display property. The caller can retry with required fields.
	if (code == codes.Unknown || code == codes.InvalidArgument) &&
		(strings.Contains(status.Convert(err).Message(), "no such prop with name '"+displayPayload+"'") ||
			strings.Contains(status.Convert(err).Message(), "no such prop with name '"+compactDisplayProperty+"'")) {
		return errDisplayUnavailable, false
	}
	switch code {
	case codes.Unavailable, codes.Internal, codes.Unknown, codes.DataLoss, codes.ResourceExhausted:
		return fmt.Errorf("projection query failed (gRPC %s): %w", code, retrieval.ErrUnavailable), true
	default:
		return fmt.Errorf("projection query failed (gRPC %s)", code), false
	}
}

var errGroupByUnavailable = errors.New("projection version grouping unavailable")

func (s *Store) grpcSearch(ctx context.Context, request *pb.SearchRequest, operation string, responseLimit int, callerDeadline bool) (results []*pb.SearchResult, err error) {
	if shardFanoutFrom(ctx) != nil {
		return nil, errUnshardedRead
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("projection query aborted: %w", ctxErr)
	}
	breaker := s.grpcBreaker(ctx, request.Collection, operation)
	var isProbe bool
	if breaker != nil {
		var allowed bool
		allowed, isProbe = breaker.Allow()
		if !allowed {
			return nil, ErrCircuitOpen
		}
	}
	recorded := false
	defer func() {
		if r := recover(); r != nil {
			logRecoveredGRPCPanic(ctx, "search", r)
			if breaker != nil && !recorded {
				breaker.RecordFailure(isProbe)
				recorded = true
			}
			results = nil
			err = fmt.Errorf("projection query panic: %w", retrieval.ErrUnavailable)
			return
		}
		if breaker != nil && isProbe && !recorded {
			breaker.ReleaseProbe(true)
		}
	}()

	request.Tenant = tenantFrom(ctx)
	rpcCtx, cancel := s.rpcContext(ctx, operation, callerDeadline)
	defer cancel()
	if isProbe {
		if pooled := s.grpcPooled(); pooled != nil {
			pooled.requestPool(rpcCtx, pb.Weaviate_Search_FullMethodName).prepareProbe(rpcCtx)
		}
	}
	reply, callErr := s.grpc.Search(rpcCtx, request, grpc.MaxCallRecvMsgSize(responseLimit))
	if callErr != nil {
		classified, tripBreaker := classifyGRPCError(ctx, rpcCtx, callErr)
		fields := request.GetProperties().GetNonRefProperties()
		if errors.Is(classified, errDisplayUnavailable) && (slices.Contains(fields, compactDisplayProperty) || slices.Contains(fields, displayPayload)) {
			s.invalidateDisplaySchema(request.Collection)
		}
		if breaker != nil {
			if tripBreaker {
				breaker.RecordFailure(isProbe)
				recorded = true
			} else if isProbe {
				breaker.ReleaseProbe(true)
				recorded = true
			}
		}
		if request.GroupBy != nil && status.Code(callErr) == codes.Unimplemented && ctx.Err() == nil {
			return nil, errGroupByUnavailable
		}
		return nil, classified
	}
	if breaker != nil {
		breaker.RecordSuccess(isProbe)
		recorded = true
	}
	if request.GroupBy == nil {
		return reply.GetResults(), nil
	}
	groups := reply.GetGroupByResults()
	if len(reply.GetResults()) != 0 || len(groups) > int(request.GroupBy.NumberOfGroups) {
		return nil, errGroupByUnavailable
	}
	results = make([]*pb.SearchResult, 0, len(groups))
	for _, group := range groups {
		hits := group.GetObjects()
		if len(hits) == 0 || len(hits) > int(request.GroupBy.ObjectsPerGroup) || !hits[0].GetMetadata().GetDistancePresent() {
			return nil, errGroupByUnavailable
		}
		result := hits[0]
		if len(hits) == 2 {
			// The server breaks distance ties before Quivr can order by
			// Segment ID. Read the raw window when the best passage ties.
			next := hits[1].GetMetadata()
			if !next.GetDistancePresent() || 1-float64(next.GetDistance()) >= 1-float64(result.GetMetadata().GetDistance()) {
				return nil, errGroupByUnavailable
			}
		}
		fields := result.GetProperties().GetNonRefProps().GetFields()
		if group.GetName() == "" || fields[request.GroupBy.Path[0]].GetTextValue() != group.GetName() ||
			fields["generationId"].GetTextValue() == "" || fields["segmentId"].GetTextValue() == "" {
			return nil, errGroupByUnavailable
		}
		results = append(results, result)
	}
	return results, nil
}

func (s *Store) grpcSearchRows(ctx context.Context, collection string, branch searchBranch, where filter, order searchOrder, limit int, fields []string, responseLimit int, callerDeadline bool) (rows []itemRow, err error) {
	request, err := searchRequest(collection, branch, where, order, limit, fields)
	if err != nil {
		return nil, err
	}
	operation := telemetry.OpQuery
	if branch.mode == "" {
		operation = telemetry.OpRead
	}
	results, err := s.grpcSearch(ctx, request, operation, responseLimit, callerDeadline)
	if err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			logRecoveredGRPCPanic(ctx, "search_rows", r)
			rows = nil
			err = fmt.Errorf("projection decode panic: %w", retrieval.ErrUnavailable)
		}
	}()
	rows = make([]itemRow, len(results))
	for i, result := range results {
		fields := result.GetProperties().GetNonRefProps().GetFields()
		row := &rows[i]
		row.SegmentID = fields["segmentId"].GetTextValue()
		row.GenerationID = fields["generationId"].GetTextValue()
		row.VersionID = fields["versionId"].GetTextValue()
		row.Text = fields[passageText].GetTextValue()
		row.Display = fields[displayPayload].GetTextValue()
		row.CompactDisplay = fields[compactDisplayProperty].GetTextValue()
		row.Kind = fields[itemKind].GetTextValue()
		row.Modality = fields[modalityProperty].GetTextValue()
		if m := result.GetMetadata(); m != nil {
			row.scoreVal, row.hasScore = float64(m.Score), m.ScorePresent
			row.distanceVal, row.hasDistance = float64(m.Distance), m.DistancePresent
		}
	}
	return rows, nil
}

func (s *Store) grpcProjectionRows(ctx context.Context, collection string, where filter, limit int, order searchOrder, properties []string, created bool, responseLimit int) (rows []projectionRow, err error) {
	request, err := searchRequest(collection, searchBranch{}, where, order, limit, properties)
	if err != nil {
		return nil, err
	}
	request.Metadata.Uuid = true
	request.Metadata.CreationTimeUnix = created
	results, err := s.grpcSearch(ctx, request, telemetry.OpRead, responseLimit, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			logRecoveredGRPCPanic(ctx, "projection_rows", r)
			rows = nil
			err = fmt.Errorf("projection decode panic: %w", retrieval.ErrUnavailable)
		}
	}()
	rows = make([]projectionRow, 0, len(results))
	for _, result := range results {
		fields := result.GetProperties().GetNonRefProps().GetFields()
		row := projectionRow{
			SegmentID: fields["segmentId"].GetTextValue(), Revision: fields[embeddingRevision].GetIntValue(),
			Kind: fields[itemKind].GetTextValue(), LexicalText: fields[lexicalProperty].GetTextValue(),
			RegionLabel: fields[regionLabelProperty].GetTextValue(),
		}
		m := result.GetMetadata()
		row.Additional.ID = m.GetId()
		if id := m.GetIdAsBytes(); len(id) == 16 {
			row.Additional.ID = fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
		}
		if row.Additional.ID == "" {
			return nil, errors.New("projection identity missing")
		}
		row.Additional.Created = m.GetCreationTimeUnix()
		rows = append(rows, row)
	}
	return rows, nil
}

const grpcAnchorBatchLimit = 16 << 20

func (s *Store) grpcAnchorProperties(ctx context.Context, collection string, ids, fields []string) (out map[string]map[string]any, err error) {
	request := &pb.SearchRequest{
		Collection:  collection,
		Limit:       uint32(len(ids)),
		Filters:     containsAny("id", ids).proto(),
		Uses_127Api: true,
		Properties:  &pb.PropertiesRequest{NonRefProperties: fields},
		Metadata:    &pb.MetadataRequest{Uuid: true},
	}
	results, err := s.grpcSearch(ctx, request, telemetry.OpRead, grpcAnchorBatchLimit, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			logRecoveredGRPCPanic(ctx, "anchor_properties", r)
			out = nil
			err = fmt.Errorf("projection decode panic: %w", retrieval.ErrUnavailable)
		}
	}()
	out = make(map[string]map[string]any, len(results))
	for _, result := range results {
		id := grpcObjectID(result.GetMetadata())
		if id == "" {
			return nil, errors.New("projection identity missing")
		}
		out[id] = protoProperties(result.GetProperties().GetNonRefProps())
	}
	return out, nil
}

func grpcObjectID(m *pb.MetadataResult) string {
	if raw := m.GetIdAsBytes(); len(raw) == 16 {
		return fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
	}
	return m.GetId()
}

// grpcVerifyDocumentReplay verifies a single collection and tenant window.
// Select all schema-known properties so a property missing from a legacy
// schema does not make the entire query invalid.
func (s *Store) grpcVerifyDocumentReplay(ctx context.Context, objects []projectionObject) error {
	ids := make([]string, 0, len(objects))
	pending := make(map[string]*projectionObject, len(objects))
	var vectors []string
	for i := range objects {
		object := &objects[i]
		ids = append(ids, object.ID)
		pending[object.ID] = object
		for name := range object.Vectors {
			if !slices.Contains(vectors, name) {
				vectors = append(vectors, name)
			}
		}
	}
	request := &pb.SearchRequest{
		Collection: objects[0].Class, Limit: uint32(len(ids)),
		Filters: containsAny("id", ids).proto(), Uses_127Api: true,
		Properties: &pb.PropertiesRequest{ReturnAllNonrefProperties: true},
		Metadata:   &pb.MetadataRequest{Uuid: true, Vectors: vectors},
	}
	results, err := s.grpcSearch(ctx, request, telemetry.OpRead, grpcAnchorBatchLimit, false)
	if err != nil {
		return err
	}
	if len(results) != len(ids) {
		return errDocumentReplayMismatch
	}
	for _, result := range results {
		metadata := result.GetMetadata()
		id := grpcObjectID(metadata)
		want := pending[id]
		if want == nil || !sameReplayProperties(result.GetProperties().GetNonRefProps(), want.Properties) ||
			!sameReplayVectors(metadata.GetVectors(), want) {
			return errDocumentReplayMismatch
		}
		delete(pending, id)
	}
	return nil
}

func sameReplayProperties(properties *pb.Properties, want map[string]any) bool {
	stored := make(map[string]any, len(want))
	for name := range want {
		if value := properties.GetFields()[name]; value != nil {
			if _, null := value.GetKind().(*pb.Value_NullValue); null {
				continue
			}
			converted, ok := protoValue(value)
			if !ok {
				return false
			}
			stored[name] = converted
		}
	}
	return sameProperties(stored, replayDisplayProperties(stored, want))
}

func sameReplayVectors(stored []*pb.Vectors, want *projectionObject) bool {
	for name, vector := range want.Vectors {
		expected, ok := want.encoded[name]
		if !ok {
			var err error
			expected, err = content.VectorBytes(vector)
			if err != nil {
				return false
			}
		}
		matched := false
		for _, v := range stored {
			if v.GetName() != name {
				continue
			}
			if matched || (v.GetType() != pb.Vectors_VECTOR_TYPE_SINGLE_FP32 && v.GetType() != pb.Vectors_VECTOR_TYPE_UNSPECIFIED) ||
				len(expected) == 0 || !bytes.Equal(v.GetVectorBytes(), expected) {
				return false
			}
			matched = true
		}
		if !matched {
			return false
		}
	}
	return true
}

func protoProperties(props *pb.Properties) map[string]any {
	fields := props.GetFields()
	out := make(map[string]any, len(fields))
	for key, val := range fields {
		if converted, ok := protoValue(val); ok {
			out[key] = converted
		}
	}
	return out
}

func protoValue(v *pb.Value) (any, bool) {
	if v == nil {
		return nil, false
	}
	switch kind := v.GetKind().(type) {
	case *pb.Value_TextValue:
		return kind.TextValue, true
	case *pb.Value_NumberValue:
		return kind.NumberValue, true
	case *pb.Value_IntValue:
		return kind.IntValue, true
	case *pb.Value_BoolValue:
		return kind.BoolValue, true
	case *pb.Value_DateValue:
		return kind.DateValue, true
	case *pb.Value_UuidValue:
		return kind.UuidValue, true
	case *pb.Value_BlobValue:
		return kind.BlobValue, true
	case *pb.Value_ObjectValue:
		return protoProperties(kind.ObjectValue), true
	case *pb.Value_ListValue:
		return protoListValue(kind.ListValue)
	case *pb.Value_NullValue:
		return nil, false
	default:
		return nil, false
	}
}

func protoListValue(list *pb.ListValue) (any, bool) {
	if list == nil {
		return nil, false
	}
	switch kind := list.GetKind().(type) {
	case *pb.ListValue_TextValues:
		return append([]string(nil), kind.TextValues.GetValues()...), true
	case *pb.ListValue_DateValues:
		return append([]string(nil), kind.DateValues.GetValues()...), true
	case *pb.ListValue_UuidValues:
		return append([]string(nil), kind.UuidValues.GetValues()...), true
	case *pb.ListValue_NumberValues:
		vals := kind.NumberValues.GetValues()
		out := make([]any, len(vals))
		for i, n := range vals {
			out[i] = n
		}
		return out, true
	case *pb.ListValue_IntValues:
		vals := kind.IntValues.GetValues()
		out := make([]any, len(vals))
		for i, n := range vals {
			out[i] = n
		}
		return out, true
	case *pb.ListValue_BoolValues:
		vals := kind.BoolValues.GetValues()
		out := make([]any, len(vals))
		for i, b := range vals {
			out[i] = b
		}
		return out, true
	case *pb.ListValue_ObjectValues:
		vals := kind.ObjectValues.GetValues()
		out := make([]any, len(vals))
		for i, o := range vals {
			out[i] = protoProperties(o)
		}
		return out, true
	default:
		return nil, false
	}
}
