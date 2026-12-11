package content

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Stage1Normalization holds the materialization inputs and durable outcome
// for one execution of the batched processor.
type Stage1Normalization struct {
	Work     Work
	Pending  bool
	Outcome  *Normalized
	Manifest []byte
	Running  bool
}

// ReceiptProgress uses a replay-safe update when the repository supports one.
func (s Service) ReceiptProgress(ctx context.Context, org, id, state, code string) error {
	return GuardReceiptProgress(s.Materialization).Progress(ctx, org, id, state, code)
}

type guardedReceiptProgress struct {
	MaterializationStore
	progress func(context.Context, string, string, string, string) error
}

func (s guardedReceiptProgress) Progress(ctx context.Context, org, id, state, code string) error {
	return s.progress(ctx, org, id, state, code)
}

// GuardReceiptProgress also supplies the guarded writer to prepared publication.
func GuardReceiptProgress(store MaterializationStore) MaterializationStore {
	if distinct, ok := store.(interface {
		ProgressIfChanged(context.Context, string, string, string, string) error
	}); ok {
		return guardedReceiptProgress{MaterializationStore: store, progress: distinct.ProgressIfChanged}
	}
	return store
}

// Materialize performs I/O outside publication's canonical transaction.
func (s Service) Materialize(ctx context.Context, org, receiptID string) error {
	return s.MaterializeStage1(ctx, org, receiptID, nil)
}

// MaterializeStage1 retains Work when inline normalization is needed.
func (s Service) MaterializeStage1(ctx context.Context, org, receiptID string, stage *Stage1Normalization) error {
	var work Work
	var reads *Stage1Reads
	if stage != nil {
		stage.Pending = false
	}
	if stage != nil && stage.Outcome != nil {
		work = stage.Work
		var done bool
		var err error
		if store, ok := s.Materialization.(interface {
			Stage1Resolved(context.Context, string, string) (bool, error)
		}); ok {
			done, err = store.Stage1Resolved(ctx, org, receiptID)
		} else {
			_, done, err = s.Materialization.Work(ctx, org, receiptID)
		}
		if err != nil || done {
			return err
		}
	} else {
		var done bool
		var err error
		work, done, reads, err = s.loadMaterialization(ctx, org, receiptID, stage != nil)
		if err != nil || done {
			return err
		}
	}

	routed := work.Command.Content.Kind == "blob"
	stageRouted := stage != nil && routed
	if !stageRouted {
		if err := s.ReceiptProgress(ctx, org, receiptID, "running", ""); err != nil {
			return err
		}
	}
	routedOutput := routedPublication{manifest: ManifestFor(work.Command)}
	if routed {
		var err error
		routedOutput, err = s.routedManifest(ctx, &work, reads, stage)
		if errors.Is(err, errWithdrawn) {
			// The canonical transaction resolves a withdrawn Record as a
			// conflict without reading any object.
			return s.publishMaterialized(ctx, org, receiptID, work, Publication{})
		}
		if err != nil {
			code := "blob_verification_unavailable"
			if errors.Is(err, ErrNormalizationPending) {
				if stageRouted && s.Normalizations != nil {
					stage.Work, stage.Pending = work, true
					return err
				}
				code = "normalization_pending"
			}
			_ = s.ReceiptProgress(ctx, org, receiptID, "retrying", code)
			return err
		}
	}
	if stageRouted && !stage.Running {
		if err := s.ReceiptProgress(ctx, org, receiptID, "running", ""); err != nil {
			return err
		}
	}
	publication, err := s.objectsWithManifest(ctx, org, routedOutput.manifest, routedOutput.persisted)
	if err != nil {
		_ = s.ReceiptProgress(ctx, org, receiptID, "retrying", "blob_verification_unavailable")
		return err
	}
	publication.Quarantine = routedOutput.quarantine
	publication.withMedia(routedOutput.media)
	return s.publishMaterialized(ctx, org, receiptID, work, publication)
}

func (s Service) publishMaterialized(ctx context.Context, org, receiptID string, work Work, publication Publication) error {
	if err := s.Materialization.Publish(ctx, work, publication); err != nil {
		_ = s.ReceiptProgress(ctx, org, receiptID, "retrying", "publication_unavailable")
		return errors.New("canonical transaction unavailable")
	}
	return nil
}

// objects stores the immutable objects a publication of manifest references:
// its Manifest and the normalized text object shared by its text Parts.
// Blob Parts remain references to their independently verified source objects.
func (s Service) objects(ctx context.Context, org string, manifest Manifest) (Publication, error) {
	return s.objectsWithManifest(ctx, org, manifest, Blob{})
}

func (s Service) objectsWithManifest(ctx context.Context, org string, manifest Manifest, persisted Blob) (Publication, error) {
	var publication Publication
	text := normalizedBytes(manifest, func(part Part, offset, length int64) {
		publication.Parts = append(publication.Parts, PartBlob{
			Key: part.Key, Role: part.Role, Pack: PackRange{Offset: &offset, Length: &length},
		})
	})
	manifestBlob := persisted
	var manifestErr error
	manifestStored := make(chan struct{})
	if manifestBlob.Key != "" {
		close(manifestStored)
	} else {
		manifestBytes, err := json.Marshal(manifest)
		if err != nil {
			return Publication{}, err
		}
		// The two objects are independent; report a text failure first.
		go func() {
			defer close(manifestStored)
			manifestBlob, manifestErr = s.Blobs.Put(ctx, org, manifestBytes)
		}()
	}
	normalized, err := s.Blobs.Put(ctx, org, text)
	<-manifestStored
	if err != nil {
		return Publication{}, errors.New("canonical text publication unavailable")
	}
	if manifestErr != nil {
		return Publication{}, errors.New("canonical manifest publication unavailable")
	}
	publication.Normalized, publication.Manifest = normalized, manifestBlob
	for i := range publication.Parts {
		publication.Parts[i].Blob = normalized
	}
	publication.BlobParts = blobParts(manifest)
	return publication, nil
}

// ErrRepublicationWithdrawn reports a Record withdrawn before a quarantined
// Version could be published again.
var ErrRepublicationWithdrawn = errors.New("record withdrawn")

// Republication decides again what a Version published quarantined at
// either stage publishes, from its normalization outcome recorded since:
// the objects of the normalized (or fallback) Manifest with the Work carrying
// its provenance and extensions, or, when normalization failed again or the
// Version can no longer be normalized, the reason it stays quarantined. It
// never writes the Version; it is ErrNormalizationPending while no outcome is
// recorded and ErrRepublicationWithdrawn for a withdrawn Record.
func (s Service) Republication(ctx context.Context, org, receiptID string) (Work, Publication, *Diagnostic, error) {
	work, _, err := s.Materialization.Work(ctx, org, receiptID)
	if err != nil {
		return work, Publication{}, nil, err
	}
	if work.Command.Content.Kind != "blob" {
		return work, Publication{}, nil, fmt.Errorf("%w: the Version was not published from a Blob", ErrInvalid)
	}
	output, err := s.routedManifest(ctx, &work, nil, nil)
	switch {
	case errors.Is(err, errWithdrawn):
		return work, Publication{}, nil, ErrRepublicationWithdrawn
	case err != nil:
		return work, Publication{}, nil, err
	case output.quarantine != nil:
		return work, Publication{}, output.quarantine, nil
	}
	publication, err := s.objectsWithManifest(ctx, org, output.manifest, output.persisted)
	publication.withMedia(output.media)
	return work, publication, nil, err
}

// Dispatch names one accepted command that still needs a durable workflow start.
type Dispatch struct{ Organization, ReceiptID, TraceContext string }

// DispatchBatch is an immutable, durable group of receipt intents. Its ID
// survives a lost workflow-start acknowledgement and worker restarts.
type DispatchBatch struct {
	ID        string
	WorkQueue string `json:",omitempty"`
	Receipts  []Dispatch
}

var ErrNoDispatch = errors.New("no_pending_dispatch")

// Stage1NormalizationReads lets a durable store batch the reads whose keys
// are already available on Work.
type Stage1NormalizationReads interface {
	LoadStage1(context.Context, string, string, MaterializationStore, Supersession, BlobSource) (Work, bool, *Stage1Reads, bool, error)
	Stage1Reads(context.Context, Work, Supersession, BlobSource) (Stage1Reads, bool, error)
}

type Stage1Reads struct {
	Outcome                                Normalized
	OutcomeErr                             error
	Found, Resolved, Withdrawn, Superseded bool
	Input                                  VerifiedBlob
	InputErr                               error
}

// Stage1Reads rechecks durable eligibility at the normalization step boundary.
// The accepted Work is immutable; receipt state, outcome and desired revision
// may have changed since the first materialization step.
func (s Service) Stage1Reads(ctx context.Context, work Work) (Stage1Reads, bool, error) {
	store, ok := s.Normalizations.(Stage1NormalizationReads)
	if !ok {
		return Stage1Reads{}, false, nil
	}
	return store.Stage1Reads(ctx, work, s.Supersession, s.BlobSource)
}

func (s Service) loadMaterialization(ctx context.Context, org, id string, stage1 bool) (Work, bool, *Stage1Reads, error) {
	if store, ok := s.Normalizations.(Stage1NormalizationReads); ok && stage1 {
		work, done, reads, handled, err := store.LoadStage1(ctx, org, id, s.Materialization, s.Supersession, s.BlobSource)
		if handled || err != nil {
			return work, done, reads, err
		}
	}
	work, done, err := s.Materialization.Work(ctx, org, id)
	return work, done, nil, err
}
