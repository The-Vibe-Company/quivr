package weaviate

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// projectionBatch bounds write requests and identity lookups.
const projectionBatch = 100

type projectionObject struct {
	Class      string               `json:"class"`
	Tenant     string               `json:"tenant,omitempty"`
	ID         string               `json:"id"`
	Properties map[string]any       `json:"properties"`
	Vectors    map[string][]float32 `json:"vectors,omitempty"`
	// encoded holds the validated little-endian payload of each named vector,
	// so the gRPC write and verification reuse it instead of encoding again.
	encoded map[string][]byte
	// Legacy item modalities are derived from the canonical segmentation
	// before applying the audio projection. They are only used on replay.
	legacyModalities []string
}

func uuidOf(stable string) string {
	h := content.Hash([]byte(stable))
	return h[:8] + "-" + h[8:12] + "-5" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

// objectID names the lexical object promotion publishes for a segment.
func objectID(org, generation, segment string) string {
	return uuidOf(content.StableID("projection", org, generation, segment))
}

// enrichedID names the object carrying one embedding payload for a segment. It
// is scoped like objectID: segments belong to one Version, and neither another
// generation nor another Version can share the identity.
func enrichedID(org, generation, segment, payloadSHA string) string {
	return uuidOf(content.StableID("projection-embedding", org, generation, segment, payloadSHA))
}

var lexicalProperties = []string{"organization", "corpusId", "generationId", "versionId", "segmentationId", "segmentId", projectionPluginProperty, sourceMediaTypeProperty, sourceNamespaceProperty, recordACLProperty, recordACLRestrictedProperty, "body", "title", lexicalProperty, "recordId", itemKind, passageText, displayPayload, compactDisplayProperty, modalityProperty, regionLabelProperty}

func (s *Store) anchorPropertyNames(g content.Generation) []string {
	fields := make([]string, 0, len(lexicalProperties))
	for _, name := range lexicalProperties {
		switch name {
		case displayPayload, compactDisplayProperty:
			continue
		case "recordId", itemKind, passageText:
			if !g.ItemKeywordsProjected {
				continue
			}
		case modalityProperty, regionLabelProperty:
			if !g.ModalityProjected {
				continue
			}
		}
		fields = append(fields, name)
	}
	fields = append(fields, s.cachedDisplayFields(g.Collection)...)
	if g.MetadataProjected {
		if g.PersonsProjected {
			fields = append(fields, personsCoverageProperty)
		}
		for _, field := range projectedMetadataFields(g) {
			fields = append(fields, metadataPropertyFor(g, field))
		}
	}
	return fields
}

type storedObject struct {
	Properties map[string]any       `json:"properties"`
	Vectors    map[string][]float32 `json:"vectors"`
}

// object reads one object by identity; found is false only on a definite 404.
func (s *Store) object(ctx context.Context, collection, id string) (storedObject, bool, error) {
	var stored storedObject
	status, err := s.call(ctx, "GET", tenantPath(ctx, "/v1/objects/"+collection+"/"+id+"?include=vector"), nil, &stored)
	if status == http.StatusNotFound {
		return stored, false, nil
	}
	return stored, err == nil, err
}

// anchorProperties reads one anchor object's properties without fetching vector payloads.
func (s *Store) anchorProperties(ctx context.Context, collection, id string) (storedObject, bool, error) {
	var stored storedObject
	status, err := s.call(ctx, "GET", tenantPath(ctx, "/v1/objects/"+collection+"/"+id), nil, &stored)
	if status == http.StatusNotFound {
		return stored, false, nil
	}
	return stored, err == nil, err
}

// anchorFetchConcurrency bounds parallel REST fallback reads when gRPC is unavailable.
const anchorFetchConcurrency = 16

// fetchAnchors deduplicates anchor IDs and retrieves their properties in one
// gRPC batch query when available, falling back to bounded parallel REST GETs
// for any IDs not returned or when operating over HTTP only.
func (s *Store) fetchAnchors(ctx context.Context, g content.Generation, ids []string) (map[string]storedObject, error) {
	unique := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	anchors := make(map[string]storedObject, len(unique))
	if len(unique) == 0 {
		return anchors, nil
	}
	missing := unique
	if s.grpc != nil {
		// Weaviate rejects requests for properties absent from the collection.
		// Reconcile the ACL schema even for an unrestricted batch: an anchor
		// may belong to a restricted Record written by another worker.
		if err := s.ensurePublishSchema(ctx, g, true); err != nil {
			return nil, err
		}
		// Collections predating named spaces may also lack these additive
		// lexical fields even though they can already accept vectors.
		if err := s.ensurePropertiesLazy(ctx, g.Collection, legacyAnchorFields, legacyAnchorProperties); err != nil {
			return nil, err
		}
		propsByID, err := s.grpcAnchorProperties(ctx, g.Collection, unique, s.anchorPropertyNames(g))
		if err != nil && !errors.Is(err, errResponseLimit) {
			return nil, err
		}
		if err == nil {
			missing = missing[:0]
			for _, id := range unique {
				if props, ok := propsByID[id]; ok {
					anchors[id] = storedObject{Properties: props}
				} else {
					missing = append(missing, id)
				}
			}
		}
	}
	if len(missing) == 0 {
		return anchors, nil
	}
	var mu sync.Mutex
	workers, gctx := errgroup.WithContext(ctx)
	workers.SetLimit(anchorFetchConcurrency)
	for _, id := range missing {
		goRecover(gctx, workers, "fetch_anchors", func() error {
			anchor, projected, err := s.anchorProperties(gctx, g.Collection, id)
			if err != nil {
				return err
			}
			if !projected {
				return retrieval.ErrProjectionMissing
			}
			mu.Lock()
			anchors[id] = anchor
			mu.Unlock()
			return nil
		})
	}
	if err := workers.Wait(); err != nil {
		return nil, err
	}
	return anchors, nil
}

func sameProperties(stored, want map[string]any) bool {
	for key, value := range want {
		if !sameMetadata(stored[key], value) {
			if strings.HasPrefix(key, "m_") {
				a, aok := stored[key].(string)
				b, bok := value.(string)
				if aok && bok {
					na, aok := corpus.FilterDate(a)
					nb, bok := corpus.FilterDate(b)
					if aok && bok && na == nb {
						continue
					}
				}
			}
			return false
		}
	}
	return true
}

type projectionRow struct {
	SegmentID   string `json:"segmentId"`
	Kind        string `json:"itemKind"`
	Revision    int64  `json:"embeddingRevision"`
	LexicalText string `json:"lexicalText"`
	// RegionLabel is read only by a crop-tier generation's vector inventory.
	RegionLabel string `json:"regionLabel"`
	Additional  struct {
		ID      string `json:"id"`
		Created int64  `json:"creationTimeUnix,string"`
	} `json:"_additional"`
}

// projectionRows lists identities and only the requested properties without
// fetching vectors.
func (s *Store) projectionRows(ctx context.Context, collection string, where filter, limit int, order searchOrder, properties []string, created bool) ([]projectionRow, error) {
	return s.projectionRowsLimit(ctx, collection, where, limit, order, properties, created, 2<<20)
}

func (s *Store) projectionRowsLimit(ctx context.Context, collection string, where filter, limit int, order searchOrder, properties []string, created bool, responseLimit int) ([]projectionRow, error) {
	if s.grpc != nil {
		return s.grpcProjectionRows(ctx, collection, where, limit, order, properties, created, responseLimit)
	}
	qb := make([]byte, 0, len("{Get{(")+len(collection)+where.encodedLen()+order.encodedLen()+len(properties)*16+96)
	qb = append(qb, "{Get{"...)
	qb = append(qb, collection...)
	qb = append(qb, '(')
	if tenantArg := tenantArgument(ctx); tenantArg != "" {
		qb = append(qb, tenantArg...)
	}
	if where.operator != 0 {
		qb = append(qb, "where:"...)
		qb = where.appendGraphQL(qb)
		qb = append(qb, ',')
	}
	qb = append(qb, " limit:"...)
	qb = strconv.AppendInt(qb, int64(limit), 10)
	if order.field != "" {
		qb = append(qb, ',')
		qb = order.appendGraphQL(qb)
		qb = qb[:len(qb)-1]
	}
	qb = append(qb, "){"...)
	for _, prop := range properties {
		qb = append(qb, prop...)
		qb = append(qb, ' ')
	}
	if created {
		qb = append(qb, "_additional{id creationTimeUnix}"...)
	} else {
		qb = append(qb, "_additional{id}"...)
	}
	qb = append(qb, "}}}"...)
	query := ownedBytesToString(qb)
	var response struct {
		Data struct {
			Get map[string][]projectionRow `json:"Get"`
		} `json:"data"`
		Errors []any `json:"errors"`
	}
	if _, err := s.callLimit(ctx, "POST", "/v1/graphql", map[string]any{"query": query}, &response, int64(responseLimit)); err != nil {
		return nil, err
	}
	rows := response.Data.Get[collection]
	if len(response.Errors) > 0 || rows == nil {
		return nil, errors.New("projection query failed")
	}
	for _, row := range rows {
		if row.Additional.ID == "" {
			return nil, errors.New("projection identity missing")
		}
	}
	return rows, nil
}

func (s *Store) verifyObject(ctx context.Context, want projectionObject) error {
	stored, found, err := s.object(ctx, want.Class, want.ID)
	if err != nil {
		return err
	}
	if !found || !sameProperties(stored.Properties, want.Properties) {
		return errors.New("projection verification mismatch")
	}
	if !sameVectors(stored.Vectors, want) {
		return errors.New("embedding projection verification failed")
	}
	return nil
}

// sameVectors reports whether every stored named vector has exactly the bits
// of the wanted one, comparing against the payload encoded at validation.
func sameVectors(stored map[string][]float32, want projectionObject) bool {
	for name, vector := range want.Vectors {
		expected, ok := want.encoded[name]
		if !ok {
			var err error
			if expected, err = content.VectorBytes(vector); err != nil {
				return false
			}
		}
		if !vectorBits(stored[name], expected) {
			return false
		}
	}
	return true
}

// vectorBits compares a decoded vector with a valid little-endian payload.
// The payload holds only finite values, so equal bits also reject NaN and
// infinities, as encoding the stored vector would.
func vectorBits(stored []float32, expected []byte) bool {
	if len(stored) == 0 || len(expected) != 4*len(stored) {
		return false
	}
	for i, x := range stored {
		if math.Float32bits(x) != binary.LittleEndian.Uint32(expected[4*i:]) {
			return false
		}
	}
	return true
}

// verifyConcurrency bounds the parallel identity reads that reconcile a
// batch whose acknowledgement was lost.
const verifyConcurrency = 8

func (s *Store) verifyBatch(ctx context.Context, objects []projectionObject) error {
	if len(objects) == 1 {
		return s.verifyObject(ctx, objects[0])
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(verifyConcurrency)
	for _, object := range objects {
		goRecover(gctx, g, "verify_batch", func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			return s.verifyObject(gctx, object)
		})
	}
	return g.Wait()
}

// insertBatch trusts per-object success and reconciles lost responses by
// deterministic identity. Explicit failures and malformed responses are errors.
func (s *Store) insertBatch(ctx context.Context, objects []projectionObject) error {
	if len(objects) == 0 {
		return nil
	}
	for i := range objects {
		objects[i].Tenant = tenantFrom(ctx)
	}
	if s.grpc != nil {
		return s.grpcInsertBatch(ctx, objects)
	}
	var result []struct {
		ID     string `json:"id"`
		Result struct {
			Status string `json:"status"`
			Errors any    `json:"errors"`
		} `json:"result"`
	}
	// Request only identities; returning properties/vectors can exceed the
	// bounded response decoder even for a modest number of large objects.
	status, err := s.writeCall(ctx, "POST", "/v1/batch/objects", map[string]any{"objects": objects, "fields": []string{"id"}}, &result)
	if err != nil {
		if status == 0 {
			verified := s.verifyBatch(ctx, objects)
			if verified != nil && sharedFailure(err) {
				return errors.Join(verified, err)
			}
			return verified
		}
		if status >= 400 {
			return fmt.Errorf("projection batch request failed (HTTP %d): %w", status, err)
		}
		return errors.New("projection publication response invalid")
	}
	if len(result) != len(objects) {
		return errors.New("projection publication failed")
	}
	for i, r := range result {
		if r.ID != objects[i].ID || r.Result.Status != "SUCCESS" || r.Result.Errors != nil {
			return errors.New("projection publication failed")
		}
	}
	return nil
}
