package content_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

type batchSubmissionStore struct {
	content.SubmissionStore
	firstRevisions func(context.Context, []content.Command) (content.FirstRevisionBatch, error)
	accept         func(context.Context, content.Command) (content.Receipt, error)
}

func (s batchSubmissionStore) AcceptFirstRevisions(ctx context.Context, _ corpus.Scope, commands []content.Command, _ time.Duration) (content.FirstRevisionBatch, error) {
	return s.firstRevisions(ctx, commands)
}

func (s batchSubmissionStore) Accept(ctx context.Context, _ corpus.Scope, c content.Command) (content.Receipt, error) {
	return s.accept(ctx, c)
}

func TestAcceptBatchFirstRevisionRouting(t *testing.T) {
	for _, tc := range []struct {
		name         string
		count        int
		enforced     bool
		blobs        bool
		repeatSource int
		repeatKey    int
		conflict     string
		misses       [][]bool
		batchError   error
		wantBatches  []int
		wantSingles  []int
	}{
		{name: "bounded independent transactions", count: 27, wantBatches: []int{25, 2}},
		{name: "verified text expands beyond one write", count: 7, blobs: true, wantBatches: []int{5, 2}},
		{name: "verified text flush preserves earlier sources and keys", count: 10, blobs: true,
			repeatSource: 5, repeatKey: 8, conflict: "request-8",
			wantBatches: []int{5, 2}, wantSingles: []int{5, 8, 9}},
		{name: "concurrent winner invalidates candidates", count: 5, conflict: "request-1",
			misses:      [][]bool{{true, false, true, true, true}, {false, true, true}},
			wantBatches: []int{5, 3}, wantSingles: []int{0, 1, 2, 3, 4}},
		{name: "batch error stays isolated", count: 3, conflict: "request-1", batchError: errors.New("batch write failed"),
			wantBatches: []int{3}, wantSingles: []int{0, 1, 2}},
		{name: "repeated source and key keep independent neighbors batched", count: 8, repeatSource: 2, repeatKey: 5, conflict: "request-5",
			wantBatches: []int{2, 2, 2}, wantSingles: []int{2, 5}},
		{name: "enforced visibility uses individual acceptance", count: 2, enforced: true, wantSingles: []int{0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commands := make([]content.Command, tc.count)
			for i := range commands {
				key := fmt.Sprintf("request-%d", i)
				commands[i] = content.Command{
					Key: key, ConnectorInstanceID: "forged",
					Source:  content.Source{CorpusID: "corpus", Namespace: key, RecordKey: key},
					Content: content.Text{Kind: "text", Text: "text"}, Position: "0004",
				}
			}
			if tc.repeatSource > 0 {
				commands[tc.repeatSource].Source = commands[0].Source
			}
			if tc.repeatKey > 0 {
				commands[tc.repeatKey].Key = commands[1].Key
			}
			var batches []int
			var individual, received []string
			accept := func(c content.Command) content.Receipt {
				if c.ConnectorInstanceID != "" || c.Position != "4" {
					t.Fatalf("%s reached storage without public command normalization", c.Key)
				}
				return content.Receipt{ID: c.Key, NewRevision: true, RecordID: "record", VersionID: "version", Availability: &content.Availability{}}
			}
			store := batchSubmissionStore{
				firstRevisions: func(_ context.Context, commands []content.Command) (content.FirstRevisionBatch, error) {
					batches = append(batches, len(commands))
					if tc.batchError != nil {
						return content.FirstRevisionBatch{}, tc.batchError
					}
					if len(batches) <= len(tc.misses) {
						return content.FirstRevisionBatch{Candidates: tc.misses[len(batches)-1]}, nil
					}
					receipts := make([]content.Receipt, len(commands))
					for i, c := range commands {
						receipts[i] = accept(c)
					}
					return content.FirstRevisionBatch{Receipts: receipts}, nil
				},
				accept: func(_ context.Context, c content.Command) (content.Receipt, error) {
					individual = append(individual, c.Key)
					if c.Source.Namespace == tc.conflict {
						return content.Receipt{}, content.ErrConflict
					}
					return accept(c), nil
				},
			}
			service := content.Service{Submissions: store, Received: func(_, namespace string) { received = append(received, namespace) }}
			if tc.blobs {
				// Five verified references fill one 10 MiB transaction.
				data := bytes.Repeat([]byte("x"), 2<<20)
				ref := blobCommand().Content
				service.Blobs = stubBlobs{data: data}
				service.BlobSource = stubSource{verified: content.VerifiedBlob{
					ID: ref.BlobID, MediaType: ref.MediaType,
					Blob: content.Blob{Key: "text", SHA256: content.Hash(data), Size: int64(len(data))},
				}}
				for i := range commands {
					commands[i].Content = ref
				}
			}
			writeOnly := scope()
			writeOnly.Actions = []string{"content:write"}
			ctx := t.Context()
			if tc.enforced {
				ctx = visibility.WithPrincipals(ctx, []string{"user:reader"})
			}
			var results []content.AcceptanceResult
			if err := service.Batch(writeOnly, func(submit content.Submitter) error {
				results = submit.AcceptBatch(ctx, commands)
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(batches, tc.wantBatches) || len(results) != len(commands) {
				t.Fatalf("transactions %v, want %v. Result count %d, want %d", batches, tc.wantBatches, len(results), len(commands))
			}
			var wantIndividual, wantReceived []string
			for _, i := range tc.wantSingles {
				wantIndividual = append(wantIndividual, commands[i].Key)
			}
			for i, result := range results {
				cmd := commands[i]
				if cmd.Source.Namespace == tc.conflict {
					if !errors.Is(result.Err, content.ErrConflict) || result.Receipt.ID != "" {
						t.Fatalf("entry %d: want isolated conflict, got %+v", i, result)
					}
					continue
				}
				wantReceived = append(wantReceived, cmd.Source.Namespace)
				r := result.Receipt
				if result.Err != nil || r.ID != cmd.Key || r.RecordID != "" || r.VersionID != "" || r.Availability != nil {
					t.Fatalf("entry %d: want write-only receipt %q, got %+v", i, cmd.Key, result)
				}
			}
			if !slices.Equal(individual, wantIndividual) || !slices.Equal(received, wantReceived) {
				t.Fatalf("individual writes %v, want %v. Received %v, want %v", individual, wantIndividual, received, wantReceived)
			}
		})
	}
}

// A blocked entry must not get a fresh deadline when speculative
// publication rolls back. An uncontended transaction can spend most of
// the same budget, and one blocked entry must not starve its neighbours.
func TestPublicBatchFallbackKeepsEntryDeadline(t *testing.T) {
	for _, tc := range []struct {
		name       string
		miss       bool
		candidates []bool
		blocked    int
	}{
		{name: "a slow uncontended write fits within the entry budget", blocked: -1},
		{name: "transaction timeout"},
		{name: "middle entry blocks an otherwise healthy transaction", blocked: 1},
		{name: "rollback to single entries", miss: true},
		{name: "rollback to smaller transaction", miss: true, candidates: []bool{true, true, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				blockedUntil := time.Now().Add(6 * time.Second)
				write := func(ctx context.Context, c content.Command) (content.Receipt, error) {
					if c.Source.RecordKey == "a" {
						delay := time.Until(blockedUntil)
						if tc.blocked < 0 {
							// Three seconds of work fit in a single transaction.
							// Restarting halfway through loses the entry.
							delay = 3 * time.Second
						}
						if delay > 0 {
							select {
							case <-ctx.Done():
								return content.Receipt{}, ctx.Err()
							case <-time.After(delay):
							}
						}
					}
					return content.Receipt{ID: c.Key}, nil
				}
				store := batchSubmissionStore{
					accept: write,
					firstRevisions: func(ctx context.Context, commands []content.Command) (content.FirstRevisionBatch, error) {
						if tc.miss && len(commands) == 3 {
							time.Sleep(2 * time.Second) // virtual time spent discovering a replay
							return content.FirstRevisionBatch{Candidates: tc.candidates}, nil
						}
						var receipts []content.Receipt
						for _, c := range commands {
							r, err := write(ctx, c)
							if err != nil {
								return content.FirstRevisionBatch{}, err
							}
							receipts = append(receipts, r)
						}
						return content.FirstRevisionBatch{Receipts: receipts}, nil
					},
				}
				command := func(key, record string) content.Command {
					return content.Command{Key: key, Source: content.Source{CorpusID: "corpus", Namespace: "feed", RecordKey: record}, Content: content.Text{Kind: "text", Text: key}}
				}
				service := content.Service{Submissions: store}
				if err := service.Batch(scope(), func(submit content.Submitter) error {
					commands := []content.Command{command("a1", "a"), command("b1", "b"), command("c1", "c"), command("a2", "a")}
					if tc.blocked > 0 {
						commands[0], commands[tc.blocked] = commands[tc.blocked], commands[0]
					}
					got := submit.AcceptBatch(t.Context(), commands)
					if len(got) != len(commands) {
						t.Fatalf("got %d results for %d commands", len(got), len(commands))
					}
					for i, r := range got {
						if i == tc.blocked {
							if !errors.Is(r.Err, context.DeadlineExceeded) || r.Receipt.ID != "" {
								t.Errorf("blocked entry passed its deadline: receipt %q, err %v", r.Receipt.ID, r.Err)
							}
						} else if r.Err != nil || r.Receipt.ID != commands[i].Key {
							t.Errorf("entry %s lost its budget: receipt %q, err %v", commands[i].Key, r.Receipt.ID, r.Err)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}
