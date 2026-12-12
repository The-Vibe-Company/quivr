package weaviate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// Deletions keep a small adaptive window even when the server admits more IDs.
const (
	generationPurgeBatch  = 256
	generationPurgeFloor  = 16
	maximumPurgeSelection = 10000
)

var errBatchDeleteUnavailable = errors.New("projection gRPC batch delete unavailable")

type purgeResponse struct {
	DryRun  *bool `json:"dryRun"`
	Results *struct {
		Matches    *int `json:"matches"`
		Limit      int  `json:"limit"`
		Successful *int `json:"successful"`
		Failed     *int `json:"failed"`
		Objects    []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Errors *struct {
				Error []struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"errors"`
		} `json:"objects"`
	} `json:"results"`
}

func (s *Store) purgeGenerationWindow(ctx context.Context, collection, org, corpusID, generationID string) (result retrieval.PurgeResult, err error) {
	if !className.MatchString(collection) {
		return result, errors.New("invalid projection collection")
	}
	batch := int(s.purgeBatch.Load())
	if batch == 0 {
		s.purgeBatch.CompareAndSwap(0, generationPurgeBatch)
		batch = int(s.purgeBatch.Load())
	}
	// A cancelled caller cannot teach us about provider capacity. Request timeouts
	// can; keep the learning between sweeps without retaining per-generation keys.
	caller := ctx
	defer func() {
		var timeout net.Error
		if caller.Err() == nil && errors.As(err, &timeout) && timeout.Timeout() {
			s.purgeBatch.CompareAndSwap(int64(batch), int64(max(generationPurgeFloor, batch/2)))
		} else if err == nil && result.Deleted == batch {
			s.purgeBatch.CompareAndSwap(int64(batch), int64(min(generationPurgeBatch, batch+16)))
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 2*s.purgeRequestTimeout()+15*time.Second)
	defer cancel()
	ownership := []any{equalText("organization", org), equalText("corpusId", corpusID), equalText("generationId", generationID)}
	where := map[string]any{"operator": "And", "operands": ownership}
	if s.purgeLimit.Load() == 0 {
		// Read the global cap using at most one UUID, before resolving a generation.
		probe := map[string]any{"operator": "And", "operands": append(append([]any{}, ownership...), equalText("id", "00000000-0000-0000-0000-000000000000"))}
		var capReply purgeResponse
		capReply, err = s.selectPurgeIDs(ctx, collection, probe)
		if err != nil {
			return result, err
		}
		s.purgeLimit.Store(int64(capReply.Results.Limit))
	}
	selection, err := s.selectPurgeIDs(ctx, collection, where)
	if err != nil {
		return result, err
	}
	rows := selection.Results
	if *rows.Matches == 0 {
		return retrieval.PurgeResult{Complete: true}, nil
	}
	objects := rows.Objects[:min(len(rows.Objects), batch)]
	ids := make([]string, 0, len(objects))
	for _, row := range objects {
		ids = append(ids, row.ID)
	}
	// Keep every ownership fence even though selection returned object identities.
	if s.grpc != nil {
		where := and(equal("organization", org), equal("corpusId", corpusID),
			equal("generationId", generationID), containsAny("id", ids))
		result, err = s.grpcDeletePurgeWindow(ctx, collection, where, len(ids))
	}
	if s.grpc == nil || errors.Is(err, errBatchDeleteUnavailable) {
		clauses := make([]any, 0, len(ids))
		for _, id := range ids {
			clauses = append(clauses, equalText("id", id))
		}
		where := map[string]any{"operator": "And", "operands": append(ownership, map[string]any{"operator": "Or", "operands": clauses})}
		result, err = s.deleteWhere(ctx, s.purgeClient(), collection, where)
	}
	// Unknown outcomes may have deleted every attempted slot. Only IDs outside the
	// window establish a remaining lower bound; a capped match count is not a total.
	result.RemainingAtLeast = max(0, *rows.Matches-len(ids))
	// A later zero-match dry run proves completion, including after a lost reply.
	result.Complete = false
	return result, err
}

func (s *Store) selectPurgeIDs(ctx context.Context, collection string, where map[string]any) (purgeResponse, error) {
	var response purgeResponse
	scoped := Store{Endpoint: s.Endpoint, Client: s.purgeClient(), apiKey: s.apiKey}
	if err := scoped.purgeCall(ctx, "DELETE", "/v1/batch/objects", map[string]any{"match": map[string]any{"class": collection, "where": where}, "dryRun": true, "output": "verbose"}, &response); err != nil {
		return response, err
	}
	r := response.Results
	if response.DryRun == nil || !*response.DryRun || r == nil || r.Matches == nil || r.Failed == nil || *r.Failed != 0 || r.Successful == nil || *r.Successful < 0 || *r.Matches < 0 || *r.Successful > *r.Matches {
		return response, errors.New("projection purge selection missing or invalid")
	}
	// The server resolves at most limit+1 per shard, then clamps globally. Reject
	// disabled or unusually large caps; shard count still multiplies selection IO.
	if r.Limit <= 0 || r.Limit > maximumPurgeSelection {
		s.purgeLimit.Store(0)
		return response, errors.New("projection purge selection requires QUERY_MAXIMUM_RESULTS between 1 and 10000")
	}
	if *r.Matches > r.Limit+1 || len(r.Objects) != min(*r.Matches, r.Limit) {
		return response, errors.New("projection purge selection identities missing or invalid")
	}
	seen := make(map[string]bool, len(r.Objects))
	for _, object := range r.Objects {
		if object.ID == "" || seen[object.ID] || object.Status != "DRYRUN" || object.Errors != nil {
			return response, errors.New("projection purge selection identity missing or invalid")
		}
		seen[object.ID] = true
	}
	return response, nil
}

func (s *Store) purgeRequestTimeout() time.Duration {
	if s.PurgeTimeout <= 0 {
		return retrieval.DefaultPurgeTimeout
	}
	return min(s.PurgeTimeout, retrieval.MaximumPurgeTimeout)
}

// purgeCall retains bounded provider explanations. The purge service logs them
// as strings through the normal secret/URL sanitizer, not as opaque errors.
func (s *Store) purgeCall(ctx context.Context, method, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Endpoint+path, bytes.NewReader(body))
	if err != nil {
		return s.safeError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.Client.Do(req)
	if err != nil {
		return fmt.Errorf("projection purge %s: %w", method, s.safeError(err))
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var response struct {
			Error []struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&response) == nil && len(response.Error) > 0 {
			return &purgeRejected{message: fmt.Sprintf("projection purge HTTP %d: %.1024s", res.StatusCode, s.redact(strings.TrimSpace(response.Error[0].Message)))}
		}
		return &purgeRejected{message: fmt.Sprintf("projection purge HTTP %d (%s)", res.StatusCode, http.StatusText(res.StatusCode))}
	}
	if out != nil {
		if err = json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(out); err != nil {
			return fmt.Errorf("projection purge response: %w", s.safeError(err))
		}
	}
	return nil
}

// collectionExists reports whether the class is defined. Only a 404 proves
// absence; any other failure is returned so it is never mistaken for one.
func (s *Store) collectionExists(ctx context.Context, collection string) (bool, error) {
	if !className.MatchString(collection) {
		return false, errors.New("invalid projection collection")
	}
	status, err := s.call(ctx, "GET", "/v1/schema/"+collection, nil, nil)
	if status == http.StatusNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// purgeRejected is a non-2xx provider reply to a purge request.
type purgeRejected struct{ message string }

func (e *purgeRejected) Error() string { return e.message }

// collectionRetired reports whether a legacy purge the provider rejected
// targeted a class an operator has since deleted. Objects of a missing class
// are already gone. Transport failures and malformed replies say nothing about
// the class and are never probed.
func (s *Store) collectionRetired(ctx context.Context, collection string, err error) bool {
	var rejected *purgeRejected
	if !errors.As(err, &rejected) || ctx.Err() != nil || !className.MatchString(collection) {
		return false
	}
	reader := &Store{Endpoint: s.Endpoint, Client: s.purgeClient(), apiKey: s.apiKey}
	exists, err := reader.collectionExists(ctx, collection)
	return err == nil && !exists
}

// deleteWhere runs one batch delete by filter. Weaviate deletes at most its
// configured maximum matches per call; the result is complete only when fewer
// objects matched than that limit and none failed.
func (s *Store) deleteWhere(ctx context.Context, client *http.Client, collection string, where map[string]any) (retrieval.PurgeResult, error) {
	if !className.MatchString(collection) {
		return retrieval.PurgeResult{}, errors.New("invalid projection collection")
	}
	var response purgeResponse

	scoped := Store{Endpoint: s.Endpoint, Client: client, apiKey: s.apiKey}
	if err := scoped.purgeCall(ctx, "DELETE", tenantPath(ctx, "/v1/batch/objects"), map[string]any{"match": map[string]any{"class": collection, "where": where}, "output": "verbose"}, &response); err != nil {
		return retrieval.PurgeResult{}, err
	}
	r := response.Results
	if r == nil || r.Matches == nil || r.Successful == nil || r.Failed == nil || *r.Matches < 0 || *r.Successful < 0 || *r.Successful > *r.Matches || *r.Failed < 0 {
		return retrieval.PurgeResult{}, errors.New("projection purge result missing or invalid")
	}
	result := retrieval.PurgeResult{Deleted: *r.Successful}
	// Failed slots may already have committed tombstones. Only matches beyond
	// the server's admitted delete limit are known to be outside this attempt.
	if r.Limit > 0 {
		result.RemainingAtLeast = max(0, *r.Matches-r.Limit)
	}
	if *r.Failed > 0 {
		reason := "provider reported failed objects"
		for _, object := range r.Objects {
			if object.Errors != nil && len(object.Errors.Error) > 0 {
				reason = object.Errors.Error[0].Message
				break
			}
		}
		return result, fmt.Errorf("projection delete: %d failed, %d successful: %.1024s", *r.Failed, *r.Successful, s.redact(reason))
	}
	// Missing limits or incomplete success counts never prove completion.
	result.Complete = *r.Successful == *r.Matches && (*r.Matches == 0 || (r.Limit > 0 && *r.Matches < r.Limit))
	return result, nil
}

func (s *Store) purgeClient() *http.Client {
	c := *s.Client
	c.Timeout = s.purgeRequestTimeout()
	return &c
}

func equalText(path, value string) map[string]any {
	return map[string]any{"path": []string{path}, "operator": "Equal", "valueText": value}
}

// PurgeGeneration deletes a native tenant, with every sub-tenant of a
// sharded generation, or drains the matching objects of a legacy
// (Organization, Corpus, generation) route.
func (s *Store) PurgeGeneration(ctx context.Context, collection, org, corpusID, generationID string) (retrieval.PurgeResult, error) {
	if org == "" || corpusID == "" || generationID == "" {
		return retrieval.PurgeResult{}, errors.New("incomplete generation purge filter")
	}
	if collection == InitialCollection {
		names, err := s.generationTenants(ctx, collection, org, corpusID, generationID, s.shardsByID)
		if err != nil {
			return retrieval.PurgeResult{}, err
		}
		client := Store{Endpoint: s.Endpoint, Client: s.purgeClient(), apiKey: s.apiKey}
		status, err := client.call(ctx, "DELETE", tenantsPath(collection), names, nil)
		if status == http.StatusNotFound {
			return retrieval.PurgeResult{Complete: true}, nil
		}
		return retrieval.PurgeResult{Complete: err == nil}, err
	}
	result, err := s.purgeGenerationWindow(ctx, collection, org, corpusID, generationID)
	if s.collectionRetired(ctx, collection, err) {
		return retrieval.PurgeResult{Complete: true}, nil
	}
	return result, err
}

// PurgeVersion deletes every object of one Record Version, lexical and
// enriched, in every generation of the collection, by filter.
func (s *Store) PurgeVersion(ctx context.Context, collection, org, versionID string) (retrieval.PurgeResult, error) {
	if collection == InitialCollection || org == "" || versionID == "" {
		return retrieval.PurgeResult{}, errors.New("incomplete version purge filter")
	}
	result, err := s.deleteVersionWhere(ctx, s.purgeClient(), collection,
		and(equal("organization", org), equal("versionId", versionID)),
		map[string]any{"operator": "And", "operands": []any{equalText("organization", org), equalText("versionId", versionID)}})
	if s.collectionRetired(ctx, collection, err) {
		return retrieval.PurgeResult{Complete: true}, nil
	}
	return result, err
}

// PurgeVersionInGeneration deletes one dead Version within a live tenant.
// Generation retirement uses a separate whole-tenant operation.
func (s *Store) PurgeVersionInGeneration(ctx context.Context, collection, org, corpusID, generationID, versionID string, archived bool) (retrieval.PurgeResult, error) {
	if collection != InitialCollection || versionID == "" {
		return retrieval.PurgeResult{}, errors.New("invalid tenant version purge")
	}
	if _, err := tenantContext(ctx, collection, org, corpusID, generationID); err != nil {
		return retrieval.PurgeResult{}, err
	}
	// The Version lives in one sub-tenant of a sharded generation.
	shards, err := s.shardsByID(ctx, collection, generationID)
	if err != nil {
		return retrieval.PurgeResult{}, err
	}
	ctx, err = shardContext(ctx, collection, org, corpusID, generationID, shards, versionShard(versionID, shards))
	if err != nil {
		return retrieval.PurgeResult{}, err
	}
	client := s.purgeClient()
	result, err := s.deleteVersionWhere(ctx, client, collection, equal("versionId", versionID), equalText("versionId", versionID))
	if archived {
		// Batch delete can auto-activate a tenant even with no matches.
		cleanup, cancel := lifecycle.CleanupContext(ctx, 5*time.Second)
		err = errors.Join(err, s.SetGenerationActive(cleanup, collection, org, corpusID, generationID, false))
		cancel()
	}
	if err != nil {
		// A rebuild may have retired this route after the claim. Missing
		// tenants already satisfy the deletion.
		reader := &Store{Endpoint: s.Endpoint, Client: client, apiKey: s.apiKey}
		if exists, check := reader.tenantExists(ctx, collection); check == nil && !exists {
			result.Complete = true
			return result, nil
		}
	}
	return result, err
}

// Version deletes use the provider cap to prove completion. Older servers
// can omit the cap, so REST confirms an otherwise indistinguishable empty
// protobuf reply before a purge becomes terminal.
func (s *Store) deleteVersionWhere(ctx context.Context, client *http.Client, collection string, where filter, restWhere map[string]any) (retrieval.PurgeResult, error) {
	if !className.MatchString(collection) {
		return retrieval.PurgeResult{}, errors.New("invalid projection collection")
	}
	if s.grpc == nil {
		return s.deleteWhere(ctx, client, collection, restWhere)
	}
	reply, err := s.grpcPurge(ctx, collection, where)
	if errors.Is(err, errBatchDeleteUnavailable) {
		return s.deleteWhere(ctx, client, collection, restWhere)
	}
	if err != nil {
		return retrieval.PurgeResult{}, err
	}
	if reply.Limit == nil && reply.GetMatches() == 0 {
		return s.deleteWhere(ctx, client, collection, restWhere)
	}
	result, err := grpcPurgeResult(reply)
	matches, limit := reply.GetMatches(), reply.GetLimit()
	if limit > 0 {
		result.RemainingAtLeast = int(max(0, matches-limit))
	}
	result.Complete = err == nil && reply.GetSuccessful() == matches && (matches == 0 || (limit > 0 && matches < limit))
	return result, err
}

var _ retrieval.PurgeProjection = (*Store)(nil)

// observedDeleteBatch bounds the IDs named by one batch delete request.
const observedDeleteBatch = 250

// removeObserved retires exactly the given observed identities (superseded
// enriched objects and seeds replaced by a confirmed snapshot) through gRPC
// BatchDelete, falling back to the REST batch endpoint on older servers.
func (s *Store) removeObserved(ctx context.Context, collection string, ids []string) error {
	for len(ids) != 0 {
		batchSize := observedDeleteBatch
		if limit := s.purgeLimit.Load(); limit > 0 && limit < observedDeleteBatch {
			batchSize = int(limit)
		}
		window := ids[:min(len(ids), batchSize)]
		remaining := len(window)
		for {
			deleted, complete, err := s.deleteObservedWindow(ctx, collection, window)
			if err != nil {
				return err
			}
			if deleted > remaining || (!complete && deleted == 0) {
				return errors.New("projection stale deletion made invalid progress")
			}
			remaining -= deleted
			if complete {
				break
			}
			// If the provider truncated this request, delete only the same
			// observed IDs again. An absent ID means another call won.
		}
		ids = ids[len(window):]
	}
	return nil
}

func (s *Store) deleteObservedWindow(ctx context.Context, collection string, ids []string) (int, bool, error) {
	if s.grpc != nil {
		reply, err := s.grpcPurge(ctx, collection, containsAny("id", ids))
		if err == nil {
			matches, limit := reply.GetMatches(), reply.GetLimit()
			if limit > 0 {
				s.purgeLimit.Store(limit)
			}
			if matches > int64(len(ids)) {
				return 0, false, errors.New("projection stale deletion exceeded selection")
			}
			result, err := grpcPurgeResult(reply)
			complete := err == nil && reply.GetSuccessful() == matches && (matches == 0 || (limit > 0 && matches < limit))
			return result.Deleted, complete, err
		}
		if !errors.Is(err, errBatchDeleteUnavailable) {
			return 0, false, err
		}
	}
	where := map[string]any{"path": []string{"id"}, "operator": "ContainsAny", "valueTextArray": ids}
	result, err := s.deleteWhere(ctx, s.purgeClient(), collection, where)
	return result.Deleted, result.Complete, err
}
