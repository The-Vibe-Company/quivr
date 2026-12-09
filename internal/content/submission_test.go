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
	firstRevisions func([]content.Command) ([]content.Receipt, error)
	accept         func(content.Command) (content.Receipt, error)
}

func (s batchSubmissionStore) AcceptFirstRevisions(_ context.Context, _ corpus.Scope, commands []content.Command) ([]content.Receipt, error) {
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
		duplicate   bool
		conflict    bool
		batchError  error
		wantBatches []int
	}{
		{name: "bounded independent transactions", count: 27, wantBatches: []int{25, 2}},
		{name: "miss falls back in order", count: 3, conflict: true, wantBatches: []int{3}},
		{name: "batch error stays isolated", count: 3, conflict: true, batchError: errors.New("batch write failed"), wantBatches: []int{3}},
		{name: "repeated source stays ordered", count: 2, duplicate: true},
		{name: "enforced visibility uses individual acceptance", count: 2, enforced: true},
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
			if tc.duplicate {
				commands[1].Source = commands[0].Source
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
				firstRevisions: func(commands []content.Command) ([]content.Receipt, error) {
					batches = append(batches, len(commands))
					if tc.conflict {
						return nil, tc.batchError
					}
					receipts := make([]content.Receipt, len(commands))
					for i, c := range commands {
						receipts[i] = accept(c)
					}
					return receipts, nil
				},
				accept: func(c content.Command) (content.Receipt, error) {
					individual = append(individual, c.Key)
					if tc.conflict && c.Key == commands[1].Key {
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
			for i, result := range results {
				cmd := commands[i]
				if len(tc.wantBatches) == 0 || tc.conflict {
					wantIndividual = append(wantIndividual, cmd.Key)
				}
				if tc.conflict && i == 1 {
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
