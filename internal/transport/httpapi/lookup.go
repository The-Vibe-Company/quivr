package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

// lookupConcurrency bounds the entries of one lookup answered at the same
// time: an answered refusal is audited like the single read's.
const lookupConcurrency = 8

// handleLookupRecords answers POST /v0/records/lookup: each entry runs the
// getRecord read and, when it names a Version, the getVersion read, with the
// caller's scope and principals, so an entry is answered exactly as those
// reads would answer it.
func (a *API) handleLookupRecords(w http.ResponseWriter, r *http.Request, scope corpus.Scope) {
	raw, ok := decodeRequest(w, r, a.schemas["RecordLookupRequest"])
	if !ok {
		return
	}
	// Project the validated document so duplicate JSON members retain the
	// same last-value semantics as schema validation.
	input := raw.(map[string]any)["items"].([]any)
	// A key that may not read Records or Versions is refused whole, as each
	// single read would refuse it, before any entry is attempted.
	if err := scope.Require(corpus.ActionContentRecord); err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	entries := make([]content.LookupEntry, len(input))
	hasVersions := false
	for i, value := range input {
		item := value.(map[string]any)
		version, _ := item["version_id"].(string)
		entries[i] = content.LookupEntry{RecordID: item["record_id"].(string), VersionID: version}
		hasVersions = hasVersions || version != ""
	}
	if hasVersions {
		if err := scope.Require(corpus.ActionContentVersion); err != nil {
			writeError(w, err, publicerr.ContentUnavailable)
			return
		}
	}
	ctx := r.Context()
	results := a.Content.Lookup(ctx, scope, entries)
	items := make([]transport.RecordLookupItem, len(results))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(lookupConcurrency, len(results)) {
		wg.Go(func() {
			for i := range next {
				items[i] = a.recoveredLookupItem(ctx, i, results[i])
			}
		})
	}
	for i := range results {
		next <- i
	}
	close(next)
	wg.Wait()
	send(w, 200, transport.RecordLookupResult{Items: items})
}

// recoveredLookupItem answers one read entry on a worker goroutine, where no
// net/http recovery applies: a panic answers that entry content_unavailable
// instead of crashing the process, and the worker goes on with the next entry.
func (a *API) recoveredLookupItem(ctx context.Context, index int, result content.LookupResult) (item transport.RecordLookupItem) {
	defer func() {
		if r := recover(); r != nil {
			// Never log the panic value itself: it may quote Record
			// identifiers, content or credentials. Log only its type and stack.
			slog.ErrorContext(ctx, "record lookup entry panicked",
				"component", "lookup",
				"panic_type", fmt.Sprintf("%T", r),
				"stack", string(debug.Stack()),
			)
			item = a.lookupFailure(ctx, index, publicerr.ContentUnavailable)
		}
	}()
	return a.lookupItem(ctx, index, result)
}

// lookupFailure answers one entry with err; its refusal is audited like the
// single read's.
func (a *API) lookupFailure(ctx context.Context, index int, err error) transport.RecordLookupItem {
	status, e := errorResponse(err, publicerr.ContentUnavailable)
	if auditErr := a.auditEmbeddedRefusal(ctx, status, e.Code); auditErr != nil {
		_, e = errorResponse(publicerr.StorageUnavailable, nil)
	}
	correlateError(ctx, &e)
	return transport.RecordLookupItem{Index: index, Error: &e}
}

// lookupItem answers one entry from its reads.
func (a *API) lookupItem(ctx context.Context, index int, result content.LookupResult) transport.RecordLookupItem {
	if result.Err != nil {
		return a.lookupFailure(ctx, index, result.Err)
	}
	wire := recordToTransport(result.Record)
	item := transport.RecordLookupItem{Index: index, Record: &wire}
	if result.Version == nil {
		return item
	}
	v, err := versionToTransport(*result.Version)
	if err != nil {
		return a.lookupFailure(ctx, index, err)
	}
	item.Version = &v
	return item
}
