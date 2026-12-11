package content_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

type batchSubmissionStore struct {
	content.SubmissionStore
	firstRevisions func([]content.Command) (content.FirstRevisionBatch, error)
	accept         func(content.Command) (content.Receipt, error)
}

func (s batchSubmissionStore) AcceptFirstRevisions(_ context.Context, _ corpus.Scope, commands []content.Command) (content.FirstRevisionBatch, error) {
	return s.firstRevisions(commands)
}

func (s batchSubmissionStore) Accept(_ context.Context, _ corpus.Scope, c content.Command) (content.Receipt, error) {
	return s.accept(c)
}

func TestAcceptBatchFirstRevisionRouting(t *testing.T) {
	for _, tc := range []struct {
		name        string
		count       int
		enforced    bool
		repeated    bool
		conflict    string
		misses      [][]bool
		batchError  error
		wantBatches []int
		wantSingles []int
	}{
		{name: "bounded independent transactions", count: 27, wantBatches: []int{25, 2}},
		{name: "concurrent winner invalidates candidates", count: 5, conflict: "request-1",
			misses:      [][]bool{{true, false, true, true, true}, {false, true, true}},
			wantBatches: []int{5, 3}, wantSingles: []int{0, 1, 2, 3, 4}},
		{name: "batch error stays isolated", count: 3, conflict: "request-1", batchError: errors.New("batch write failed"),
			wantBatches: []int{3}, wantSingles: []int{0, 1, 2}},
		{name: "repeated source and key keep independent neighbors batched", count: 8, repeated: true, conflict: "request-5",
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
			if tc.repeated {
				commands[2].Source = commands[0].Source
				commands[5].Key = commands[1].Key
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
				firstRevisions: func(commands []content.Command) (content.FirstRevisionBatch, error) {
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
				accept: func(c content.Command) (content.Receipt, error) {
					individual = append(individual, c.Key)
					if c.Source.Namespace == tc.conflict {
						return content.Receipt{}, content.ErrConflict
					}
					return accept(c), nil
				},
			}
			service := content.Service{Submissions: store, Received: func(_, namespace string) { received = append(received, namespace) }}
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
