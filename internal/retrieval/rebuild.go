package retrieval

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

// RebuildTarget is a running rebuild Operation and its logical target generation.
type RebuildTarget struct {
	Operation  operations.Operation
	Generation content.Generation
	// Cursor is the durable exclusive resume position, independent of dispatch.
	Cursor string
}

// RebuildCandidate is a current eligible Version the target does not yet cover.
// VectorsRequired means the currently routed generation serves its vectors, so
// the target must reuse the stored artifacts rather than degrade to lexical-only.
type RebuildCandidate struct {
	RecordID, VersionID string
	// SourceNamespace is the Record's Source Namespace, projected for filtering.
	SourceNamespace string
	VectorsRequired bool
}

// RebuildStore owns the canonical PostgreSQL side of a rebuild: Operation
// state, target coverage and the atomic route cutover.
type RebuildStore interface {
	// BeginRebuild moves a queued Operation to running and returns its target.
	BeginRebuild(ctx context.Context, org, operationID string) (RebuildTarget, error)
	// RebuildCandidates lists current eligible Versions of the Corpus missing
	// target projection or vector coverage, in stable order. An empty bounded
	// page still requires ActivateRebuild to advance/check final validation.
	RebuildCandidates(ctx context.Context, org, operationID string, limit int) ([]RebuildCandidate, error)
	// RebuildCandidatesAfter lists forward from an explicit exclusive scan cursor.
	// Unlike RebuildCandidates it never wraps to gaps behind the cursor.
	RebuildCandidatesAfter(ctx context.Context, org, operationID, after string, limit int) ([]RebuildCandidate, error)
	// RebuildCandidatePending tests one Version against the canonical gap
	// predicate, even when it is beyond the durable cursor's first page.
	RebuildCandidatePending(ctx context.Context, org, operationID, versionID string) (bool, error)
	// CheckpointRebuild persists a verified exclusive resume position below all
	// unfinished work. Reconciliation may move it below its previous position.
	CheckpointRebuild(ctx context.Context, org, operationID, after string) error
	// CoverRebuild records target coverage for a verified segmentation and its
	// reused artifacts. It returns false when the Version is no longer eligible.
	CoverRebuild(ctx context.Context, org, operationID string, seg content.Segmentation, artifacts []content.Embedding) (bool, error)
	// ActivateRebuild atomically validates coverage, installs the Corpus route
	// and records success. It yields while bounded validation or coverage work
	// remains, or the publication fence is busy, and returns
	// operations.ErrNotRunning when the Operation may no longer take effect.
	ActivateRebuild(ctx context.Context, org, operationID string) (bool, error)
	// FailRebuild records a terminal failure for a queued or running Operation.
	FailRebuild(ctx context.Context, org, operationID string, failure operations.Error) error
	// QuarantineRebuild atomically holds a terminal per-Version failure and
	// records bounded diagnostics. Cancellation fences it like coverage.
	QuarantineRebuild(ctx context.Context, org, operationID, versionID string, reason content.Diagnostic) error
}

// RebuildCoverage is one Version's verified segmentation and the artifacts
// its target coverage reuses, as CoverRebuild takes them.
type RebuildCoverage struct {
	Segmentation content.Segmentation
	Artifacts    []content.Embedding
}

// RebuildCovered is what CoverRebuild returns for one Version of a batch.
type RebuildCovered struct {
	Covered bool
	Err     error
}

// BatchRebuildStore is an optional RebuildStore capability that records the
// coverage of several Versions of one Operation in one canonical transaction.
// The result has one entry per item, in order, equal to what CoverRebuild
// returns for that item.
type BatchRebuildStore interface {
	CoverRebuildBatch(ctx context.Context, org, operationID string, items []RebuildCoverage) []RebuildCovered
}

// RebuildContent reads canonical Versions.
type RebuildContent interface {
	TrustedVersion(ctx context.Context, org, corpusID, recordID, versionID string) (content.Version, error)
}

// BatchRebuildContent is an optional RebuildContent capability that reads the
// canonical content of many Versions of one Corpus at once. A Version absent
// from the result is read again with TrustedVersion, whose error classifies it.
type BatchRebuildContent interface {
	TrustedVersionsContent(ctx context.Context, org, corpusID string, ids []string) (map[string]content.Version, error)
}

// SpaceDeriver derives a Version's segmentation and its vectors through the
// pinned ingestion plugin. It reuses the stored segmentation and artifacts
// and calls the plugin only for what is missing; a terminal refusal is
// content.ErrIngestionRefused.
type SpaceDeriver interface {
	Owns(ctx context.Context, space string) bool
	// Segment returns the Version's segmentation alone.
	Segment(ctx context.Context, org, corpusID string, v content.Version, g content.Generation) (content.Segmentation, error)
	// Derive returns the segmentation and its vectors in the generation's
	// spaces the plugin owns.
	Derive(ctx context.Context, org, corpusID string, v content.Version, g content.Generation) (content.Segmentation, []content.EmbeddingData, error)
	// Gone reports, for a failed call, the diagnostic that stops work pinned
	// to a plan whose ingestion plugin left the active plan and could not be
	// reached, or could no longer serve the work, for the budget; nil keeps
	// retrying.
	Gone(ctx context.Context, cause error) (*content.Diagnostic, error)
}

// DerivationPrefetcher is an optional SpaceDeriver capability that preloads
// immutable stored derivation metadata for a batch of Versions and returns a
// context decorator exposing that batch snapshot to Derive and Segment calls.
type DerivationPrefetcher interface {
	PrefetchDerivation(ctx context.Context, org string, versions []content.Version, g content.Generation) func(context.Context) context.Context
}

// GenerationRouter resolves the generation a Corpus is routed to.
type GenerationRouter interface {
	Generation(ctx context.Context, org, corpusID string) (content.Generation, error)
}

// rebuildBatch bounds candidate buffering, the checkpoint completion interval
// and the Versions one canonical read or one publication batch carries.
const rebuildBatch = 320

// rebuildPipelineDepth is how many batches may wait around the derivation
// stage: read ahead of it, queued for publication, and overlapping projection
// with canonical coverage commits behind it.
const rebuildPipelineDepth = 3

// rebuildCoverDepth bounds how many projected batches may await canonical
// coverage commit while projection already starts the next batch.
const rebuildCoverDepth = 2

// DefaultRebuildStepBudget is the default admission window for one rebuild Step.
const DefaultRebuildStepBudget = time.Minute

// Rebuild concurrency bounds Version work inside one activity. Plugin/provider
// limits remain authoritative; activity slots are configured independently.
const (
	DefaultRebuildConcurrency = 16
	MaxRebuildConcurrency     = 256
)

// Cancellation settles a stopped worker's cancellation request.
type Cancellation interface {
	ConfirmCancel(context.Context, string, string) error
}

// Rebuilder reconstructs a Corpus projection from canonical text and stored
// vectors, then activates it through canonical PostgreSQL routing.
type Rebuilder struct {
	// Concurrency bounds Versions deriving at once per Step; zero selects
	// DefaultRebuildConcurrency (16). The supported range is 1–256; 1 derives
	// one Version at a time. Up to rebuildPipelineDepth batches more are read
	// ahead of derivation or published behind it.
	Concurrency int
	// StepBudget bounds how long one Step admits new Versions before draining
	// in-flight work; zero selects DefaultRebuildStepBudget (1 minute). Always
	// capped to half the remaining parent deadline when bounded.
	StepBudget   time.Duration
	Cancellation Cancellation
	Store        RebuildStore
	Content      RebuildContent
	Projection   Projection
	// Plugin segments and embeds through the pinned ingestion plugin, which
	// must own the target's served space.
	Plugin SpaceDeriver
	// Routing resolves the generation a Corpus is routed to during the rebuild.
	Routing GenerationRouter
}

// terminal is a deterministic failure that retrying cannot repair.
type terminal struct {
	failure operations.Error
	reason  *content.Diagnostic
}

func (t terminal) Error() string { return t.failure.Code }

// errNotStarted reports an admitted Version whose derivation had not started
// when its turn ended. It made no effect and stays unfinished for the next turn.
var errNotStarted = errors.New("rebuild turn ended before the Version started")

// RebuildIdleWait paces the Step after one that found no Version work while
// activation still waits for validation or the publication fence.
const RebuildIdleWait = 200 * time.Millisecond

// RebuildProgress is a Step's outcome with the pause before the next Step:
// none after a page of Version work, RebuildIdleWait after an idle Step.
type RebuildProgress struct {
	Done bool
	Wait time.Duration
}

// Advance runs one Step and reports how long to wait before the next.
func (r Rebuilder) Advance(ctx context.Context, org, operationID string) (RebuildProgress, error) {
	idle := false
	done, err := r.step(ctx, org, operationID, &idle)
	progress := RebuildProgress{Done: done}
	if idle && !done && err == nil {
		progress.Wait = RebuildIdleWait
	}
	return progress, err
}

// Step runs one Step and reports whether the Operation reached a terminal state.
func (r Rebuilder) Step(ctx context.Context, org, operationID string) (bool, error) {
	return r.step(ctx, org, operationID, new(bool))
}

// step streams bounded pages through a sliding window of Version work. The
// durable cursor trails unfinished work while dispatch can continue ahead.
// A turn stops admission after one minute and joins existing document work;
// admitted Versions whose derivation has not started then stay unfinished.
//
// Version work is a three-stage pipeline: canonical content is read in
// batches, Concurrency workers derive segmentations and vectors, and derived
// Versions are published and covered in batches. The stages overlap, while
// every Version still reports its own outcome. It sets idle when the page
// had no Version work to admit.
func (r Rebuilder) step(ctx context.Context, org, operationID string, idle *bool) (bool, error) {
	concurrency := r.Concurrency
	if concurrency == 0 {
		concurrency = DefaultRebuildConcurrency
	}
	if concurrency < 1 || concurrency > MaxRebuildConcurrency {
		return false, fmt.Errorf("rebuild concurrency must be between 1 and %d", MaxRebuildConcurrency)
	}
	work, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	turnEnded := errors.New("rebuild turn ended")
	// Leave half the remaining attempt for cleanup in short/legacy histories.
	budget := r.StepBudget
	if budget <= 0 {
		budget = DefaultRebuildStepBudget
	}
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, max(time.Until(deadline)/2, 0))
	}
	admission, endAdmission := context.WithCancelCause(work)
	defer endAdmission(nil)
	turn := time.AfterFunc(budget, func() { endAdmission(turnEnded) })
	defer turn.Stop()
	interrupted := func(err error) (bool, error) {
		if context.Cause(admission) == turnEnded && errors.Is(err, context.Canceled) && ctx.Err() == nil {
			return false, nil
		}
		return false, err
	}
	target, err := r.Store.BeginRebuild(work, org, operationID)
	if err != nil {
		return interrupted(err)
	}
	if target.Operation.State != operations.StateRunning {
		return r.stop(ctx, org, operationID)
	}
	limit := max(rebuildBatch, concurrency)
	// An admitted completion batch drains beyond admission, under the parent
	// attempt deadline. Its durable progress must not restart at every cutoff.
	page, err := r.Store.RebuildCandidates(work, org, operationID, limit)
	if errors.Is(err, operations.ErrNotRunning) {
		return r.stop(ctx, org, operationID)
	}
	if err != nil {
		return interrupted(err)
	}
	if len(page) == 0 {
		*idle = true
		activated, err := r.Store.ActivateRebuild(work, org, operationID)
		if errors.Is(err, operations.ErrNotRunning) {
			return r.stop(ctx, org, operationID)
		}
		if err != nil {
			return interrupted(err)
		}
		return activated, nil
	}
	initial := slices.Clone(page)
	// A full gap sweep may have wrapped below the durable cursor.
	safe := target.Cursor
	if page[0].VersionID <= safe {
		safe = ""
	}
	scan := safe
	type unfinished struct{ id, before string }
	type result struct {
		candidate unfinished
		err       error
	}
	// Admission keeps the derivation workers busy while a batch is read ahead
	// and another is published behind them.
	window := concurrency + rebuildPipelineDepth*rebuildBatch
	pending := make(map[string]unfinished, window)
	results := make(chan result, window)
	pipe := r.startPipeline(work, admission, cancel, org, target, concurrency, window)
	defer pipe.stop()
	admissionDone := admission.Done()
	checkpoints := time.NewTicker(5 * time.Second)
	defer checkpoints.Stop()
	var barrier unfinished // earliest failed or canceled unfinished Version
	var retry error
	stopped, yielded, notRunning := false, false, false
	completed := 0
	remember := func(c unfinished) {
		if barrier.id == "" || c.id < barrier.id {
			barrier = c
		}
	}
	frontier := func() string {
		lowest := barrier
		for _, c := range pending {
			if lowest.id == "" || c.id < lowest.id {
				lowest = c
			}
		}
		if lowest.id != "" {
			return lowest.before
		}
		return scan
	}
	checkpoint := func(check context.Context, observe bool) error {
		after := frontier()
		if after != safe {
			// A nil document outcome is not proof that every gap disappeared:
			// enrichment or imports may have changed eligibility during work.
			gaps, err := r.Store.RebuildCandidatesAfter(check, org, operationID, safe, 1)
			if err != nil {
				return err
			}
			if len(gaps) > 0 && gaps[0].VersionID <= after {
				remember(unfinished{id: gaps[0].VersionID, before: safe})
				after = safe
			}
		}
		if after == safe && !observe {
			return nil
		}
		if err := r.Store.CheckpointRebuild(check, org, operationID, after); err != nil {
			return err
		}
		safe = after
		return nil
	}
	stop := func(err error) {
		if errors.Is(err, operations.ErrNotRunning) {
			notRunning = true
		}
		// A canceled sibling must not hide the actual outage which canceled it.
		if retry == nil || (errors.Is(retry, context.Canceled) && !errors.Is(err, context.Canceled)) {
			retry = err
		}
		stopped = true
		cancel(err)
	}
	stopAdmission := func(err error) {
		if context.Cause(admission) == turnEnded && (errors.Is(err, context.Canceled) || err == turnEnded) && ctx.Err() == nil {
			yielded, stopped = true, true
			return
		}
		stop(err)
	}

	for {
		if admission.Err() != nil {
			stopped = true
			if context.Cause(admission) == turnEnded {
				yielded = true
			}
		}
		for !stopped && len(pending) < window {
			if admission.Err() != nil {
				stopAdmission(context.Cause(admission))
				break
			}
			if len(page) == 0 {
				page, err = r.Store.RebuildCandidatesAfter(admission, org, operationID, scan, limit)
				if err != nil {
					stopAdmission(err)
					break
				}
				if len(page) == 0 {
					stopped = true
					break
				}
			}
			if admission.Err() != nil {
				stopAdmission(context.Cause(admission))
				break
			}
			c := page[0]
			page = page[1:]
			u := unfinished{id: c.VersionID, before: scan}
			scan = c.VersionID
			pending[u.id] = u
			// Admission order is pipeline order, so Versions derive in order.
			job := pipe.admit(c)
			go func() {
				err := r.coverCandidate(ctx, org, target, c, job)
				if err != nil && !errors.Is(err, errNotStarted) {
					cancel(err)
				}
				results <- result{candidate: u, err: err}
			}()
		}
		if len(pending) == 0 {
			break
		}
		select {
		case out := <-results:
			delete(pending, out.candidate.id)
			switch {
			case errors.Is(out.err, errNotStarted):
				// The turn already yielded; the next one resumes at this Version.
				remember(out.candidate)
			case out.err != nil:
				remember(out.candidate)
				stop(out.err)
			default:
				completed++
			}
			if !stopped && completed >= rebuildBatch {
				if err := checkpoint(admission, false); err != nil {
					stopAdmission(err)
				}
				completed = 0
			}
		case <-checkpoints.C:
			// Observe Operation state even while a slow head prevents advancement.
			if err := checkpoint(work, true); err != nil {
				stop(err)
			}
		case <-admissionDone:
			stopAdmission(context.Cause(admission))
			admissionDone = nil
		case <-ctx.Done():
			stop(ctx.Err())
		}
	}
	// Every admitted candidate has reported after its canonical effects and
	// cleanup joined. Only now may cancellation settle or reconciliation wrap.
	if notRunning {
		return r.stop(ctx, org, operationID)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if retry != nil {
		return false, retry
	}
	// Finish only bounded canonical bookkeeping after all document effects join.
	settle, settleCancel := context.WithTimeout(ctx, 5*time.Second)
	defer settleCancel()
	if !yielded {
		advanced := false
		for _, candidate := range initial {
			pending, err := r.Store.RebuildCandidatePending(settle, org, operationID, candidate.VersionID)
			if err != nil {
				return false, err
			}
			if !pending {
				advanced = true
				break
			}
		}
		if !advanced {
			return false, errors.New("rebuild coverage did not advance; retry after storage or routing recovers")
		}
	}
	if err := checkpoint(settle, false); err != nil {
		if errors.Is(err, operations.ErrNotRunning) {
			return r.stop(ctx, org, operationID)
		}
		return false, err
	}
	return false, nil
}

// coverCandidate isolates a terminal item without canceling healthy siblings.
// Quarantine uses the parent context so another candidate's outage cannot hide
// a deterministic refusal already observed before the join.
func (r Rebuilder) coverCandidate(parent context.Context, org string, target RebuildTarget, c RebuildCandidate, job *rebuildJob) error {
	// The outcome is always the job's own, reported after its effects and its
	// work lease joined: a Version derived before a sibling canceled the work
	// still reports its terminal refusal.
	err := <-job.done
	var item terminal
	if errors.As(err, &item) {
		reason := content.Diagnostic{Code: item.failure.Code, Message: item.failure.Message}
		if item.reason != nil {
			reason = *item.reason
			reason.Code = item.failure.Code
		}
		err = r.Store.QuarantineRebuild(parent, org, target.Operation.ID, c.VersionID, reason)
	}
	return err
}

// stop ends work on an Operation that left the running state. Every canonical
// effect is fenced on running, so a pending cancellation is now safe to settle.
func (r Rebuilder) stop(ctx context.Context, org, operationID string) (bool, error) {
	if err := r.Cancellation.ConfirmCancel(ctx, org, operationID); err != nil {
		return false, err
	}
	return true, nil
}

// rebuildJob is one admitted Version moving through the pipeline. Its outcome
// is reported once on done, after every effect and its work lease joined. A
// published Version receives its publication and coverage outcome on published.
type rebuildJob struct {
	candidate RebuildCandidate
	version   content.Version
	read      bool
	decorate  func(context.Context) context.Context
	seg       content.Segmentation
	data      []content.EmbeddingData
	published chan error
	done      chan error
}

// publishedBatch is a batch of projected Versions awaiting canonical coverage
// commit in coverStage while publishStage projects the next batch.
type publishedBatch struct {
	jobs  []*rebuildJob
	items []RebuildCoverage
	// saveMetadata records the batch's catalog metadata once its search
	// projection succeeded; nil when publication already recorded it.
	saveMetadata func(context.Context) error
}

// rebuildPipeline reads, derives, projects and covers the admitted Versions of
// one Step, in admission order, under the Step's work context. A Version holds
// its work lease (workqueue.Track) from the start of its derivation until it
// is covered, so Versions read ahead of a busy derivation stage stay waiting.
type rebuildPipeline struct {
	r               Rebuilder
	work, admission context.Context
	abort           context.CancelCauseFunc
	org             string
	target          RebuildTarget
	read            chan *rebuildJob
	derive          chan *rebuildJob
	publish         chan *rebuildJob
	coverCh         chan publishedBatch
	stages, tracked sync.WaitGroup
	routeMu         sync.Mutex
	routedOK        bool
	routed          content.Generation
}

// startPipeline starts the stages. window bounds admitted Versions, so
// admission never blocks on the read queue.
func (r Rebuilder) startPipeline(work, admission context.Context, abort context.CancelCauseFunc, org string, target RebuildTarget, concurrency, window int) *rebuildPipeline {
	p := &rebuildPipeline{
		r: r, work: work, admission: admission, abort: abort, org: org, target: target,
		read:    make(chan *rebuildJob, window),
		derive:  make(chan *rebuildJob, rebuildBatch),
		publish: make(chan *rebuildJob, rebuildBatch),
		coverCh: make(chan publishedBatch, rebuildCoverDepth),
	}
	var derivers sync.WaitGroup
	for range concurrency {
		derivers.Go(p.deriveStage)
	}
	p.stages.Go(p.readStage)
	p.stages.Go(func() {
		derivers.Wait()
		close(p.publish)
	})
	p.stages.Go(p.publishStage)
	p.stages.Go(p.coverStage)
	return p
}

// routedGeneration caches the Corpus's currently routed generation once per
// Step so !VectorsRequired Versions do not re-query routing per document.
func (p *rebuildPipeline) routedGeneration(ctx context.Context) (content.Generation, error) {
	p.routeMu.Lock()
	defer p.routeMu.Unlock()
	if p.routedOK {
		return p.routed, nil
	}
	if err := ctx.Err(); err != nil {
		return content.Generation{}, err
	}
	g, err := p.r.Routing.Generation(ctx, p.org, p.target.Operation.CorpusID)
	if err != nil {
		return content.Generation{}, err
	}
	p.routed = g
	p.routedOK = true
	return g, nil
}

// stop joins every stage and lease. Callers stop only after all admitted jobs
// reported.
func (p *rebuildPipeline) stop() {
	close(p.read)
	p.stages.Wait()
	p.tracked.Wait()
}

// admit queues one admitted Version. Its outcome arrives on the job's done
// channel, after all of its effects joined.
func (p *rebuildPipeline) admit(c RebuildCandidate) *rebuildJob {
	job := &rebuildJob{candidate: c, published: make(chan error, 1), done: make(chan error, 1)}
	p.read <- job
	return job
}

// halt stops sibling work on an outage. Like a failed Version before, it runs
// before a free worker can start another Version; terminal items stay isolated.
func (p *rebuildPipeline) halt(err error) {
	var item terminal
	if err != nil && !errors.Is(err, errNotStarted) && !errors.As(err, &item) {
		p.abort(err)
	}
}

// finish reports a job's outcome.
func (p *rebuildPipeline) finish(job *rebuildJob, err error) {
	p.halt(err)
	job.done <- err
}

// takeRebuildBatch receives one job, then whatever is already waiting, up to a batch.
func takeRebuildBatch(first *rebuildJob, queue <-chan *rebuildJob) []*rebuildJob {
	out := []*rebuildJob{first}
	for len(out) < rebuildBatch {
		select {
		case job, ok := <-queue:
			if !ok {
				return out
			}
			out = append(out, job)
		default:
			return out
		}
	}
	return out
}

// readStage reads the canonical content of a batch at once and preloads stored
// derivation metadata when the plugin supports it. A Version the batch omits,
// or a failed batch read, falls back to TrustedVersion during derivation, which
// keeps its error classification exact.
func (p *rebuildPipeline) readStage() {
	defer close(p.derive)
	reader, batched := p.r.Content.(BatchRebuildContent)
	prefetcher, canPrefetch := p.r.Plugin.(DerivationPrefetcher)
	for first := range p.read {
		jobs := takeRebuildBatch(first, p.read)
		if batched && p.admission.Err() == nil {
			ids := make([]string, len(jobs))
			for i, job := range jobs {
				ids[i] = job.candidate.VersionID
			}
			if versions, err := reader.TrustedVersionsContent(p.work, p.org, p.target.Operation.CorpusID, ids); err == nil {
				var prefetched []content.Version
				if canPrefetch {
					prefetched = make([]content.Version, 0, len(versions))
				}
				for _, job := range jobs {
					if v, ok := versions[job.candidate.VersionID]; ok && v.RecordID == job.candidate.RecordID {
						job.version, job.read = v, true
						if canPrefetch {
							prefetched = append(prefetched, v)
						}
					}
				}
				if canPrefetch && len(prefetched) > 0 && p.admission.Err() == nil {
					if decorate := prefetcher.PrefetchDerivation(p.work, p.org, prefetched, p.target.Generation); decorate != nil {
						for _, job := range jobs {
							if job.read {
								job.decorate = decorate
							}
						}
					}
				}
			}
		}
		for _, job := range jobs {
			p.derive <- job
		}
	}
}

// deriveStage starts one Version at a time under its work lease. The worker is
// free again once that Version is derived and handed to publication, or has
// failed; the lease stays held until the Version's coverage is recorded.
func (p *rebuildPipeline) deriveStage() {
	for job := range p.derive {
		if err := p.startable(); err != nil {
			// Not started: no lease, no effects.
			p.finish(job, err)
			continue
		}
		derived := make(chan struct{})
		free := sync.OnceFunc(func() { close(derived) })
		p.tracked.Go(func() {
			ran := false
			err := workqueue.Track(p.work, p.org, "operation", p.target.Operation.ID, job.candidate.VersionID, func(ctx context.Context) error {
				ran = true
				return p.cover(ctx, job, free)
			})
			if !ran {
				p.halt(err)
				free()
			}
			p.finish(job, err)
		})
		<-derived
	}
}

// startable reports why a Version must not start: the work stopped, or its
// turn ended before a worker reached it.
func (p *rebuildPipeline) startable() error {
	if err := p.work.Err(); err != nil {
		return err
	}
	if p.admission.Err() != nil {
		return errNotStarted
	}
	return nil
}

// cover derives one Version, frees its worker and waits for its publication
// and coverage outcome. Claiming the lease can outlast the turn, so the
// Version starts only if its turn is still admitting work.
func (p *rebuildPipeline) cover(ctx context.Context, job *rebuildJob, free func()) error {
	if err := p.startable(); err != nil {
		free()
		return err
	}
	ready, err := p.r.deriveDocument(ctx, p.org, p.target, job, p.routedGeneration)
	if !ready {
		p.halt(err)
		free()
		return err
	}
	p.publish <- job
	free()
	return <-job.published
}

func (p *rebuildPipeline) publishStage() {
	defer close(p.coverCh)
	for first := range p.publish {
		p.publishBatch(takeRebuildBatch(first, p.publish))
	}
}

func (p *rebuildPipeline) settle(job *rebuildJob, err error) {
	p.halt(err)
	job.published <- err
}

func (p *rebuildPipeline) failBatch(jobs []*rebuildJob, err error) {
	for _, job := range jobs {
		p.settle(job, err)
	}
}

// publishBatch projects derived Versions together, then hands the batch to
// coverStage so projection of batch N+1 overlaps canonical coverage commit of
// batch N. A failed publication leaves every Version of the batch unfinished,
// as a failed Publish left its own.
func (p *rebuildPipeline) publishBatch(jobs []*rebuildJob) {
	if err := p.work.Err(); err != nil {
		p.failBatch(jobs, err)
		return
	}
	docs := make([]DocumentProjection, len(jobs))
	items := make([]RebuildCoverage, len(jobs))
	for i, job := range jobs {
		docs[i] = DocumentProjection{Namespace: job.candidate.SourceNamespace, Version: job.version, Segmentation: job.seg, Embeddings: job.data}
		artifacts := make([]content.Embedding, 0, len(job.data))
		for _, d := range job.data {
			artifacts = append(artifacts, d.Artifact)
		}
		items[i] = RebuildCoverage{Segmentation: job.seg, Artifacts: artifacts}
	}
	publishCtx, projection, saveMetadata := deferMetadata(p.work, p.r.Projection, p.target.Generation, p.org, docs)
	if err := PublishDocuments(publishCtx, projection, p.target.Generation, p.org, p.target.Operation.CorpusID, docs); err != nil {
		p.failBatch(jobs, err)
		return
	}
	p.coverCh <- publishedBatch{jobs: jobs, items: items, saveMetadata: saveMetadata}
}

// coverStage records the catalog metadata and then the canonical target
// coverage of projected batches in order, so durable checkpoints only advance
// after projection, metadata and coverage all committed. Batch N's metadata
// and coverage writes overlap batch N+1's projection in publishStage.
func (p *rebuildPipeline) coverStage() {
	for batch := range p.coverCh {
		if err := p.work.Err(); err != nil {
			p.failBatch(batch.jobs, err)
			continue
		}
		if batch.saveMetadata != nil {
			// A failed metadata write leaves the whole batch uncovered, as a
			// failed PublishDocuments did when it recorded metadata itself.
			if err := batch.saveMetadata(p.work); err != nil {
				p.failBatch(batch.jobs, err)
				continue
			}
		}
		for i, out := range p.r.coverRebuild(p.work, p.org, p.target.Operation.ID, batch.items) {
			err := out.Err
			if errors.Is(err, content.ErrConflict) || errors.Is(err, content.ErrInvalid) {
				err = terminal{failure: operations.Error{Code: "segmentation_mismatch", Message: "reconstructed segmentation differs from the durable artifact"}}
			}
			p.settle(batch.jobs[i], err)
		}
	}
}

// coverRebuild records a batch through the store's batch capability when it
// has one and otherwise one Version at a time.
func (r Rebuilder) coverRebuild(ctx context.Context, org, operationID string, items []RebuildCoverage) []RebuildCovered {
	if store, ok := r.Store.(BatchRebuildStore); ok {
		return store.CoverRebuildBatch(ctx, org, operationID, items)
	}
	out := make([]RebuildCovered, len(items))
	for i, item := range items {
		out[i].Covered, out[i].Err = r.Store.CoverRebuild(ctx, org, operationID, item.Segmentation, item.Artifacts)
	}
	return out
}

// deriveDocument reads one Version unless its batch already did, and derives
// its segmentation and vectors. It reports ready when the Version must be
// published and covered; a withdrawn Version is finished without effects.
func (r Rebuilder) deriveDocument(ctx context.Context, org string, target RebuildTarget, job *rebuildJob, routedGeneration func(context.Context) (content.Generation, error)) (bool, error) {
	corpusID := target.Operation.CorpusID
	c := job.candidate
	v := job.version
	if job.decorate != nil {
		ctx = job.decorate(ctx)
		job.decorate = nil
	}
	if !job.read {
		var err error
		v, err = r.Content.TrustedVersion(ctx, org, corpusID, c.RecordID, c.VersionID)
		if errors.Is(err, corpus.ErrNotFound) {
			// A bounded candidate page can exclude this Version; classify against
			// its actual canonical eligibility.
			pending, checkErr := r.Store.RebuildCandidatePending(ctx, org, target.Operation.ID, c.VersionID)
			if checkErr != nil {
				return false, checkErr
			}
			if pending {
				return false, terminal{failure: operations.Error{Code: "canonical_content_unavailable", Message: "an eligible rebuild Version cannot be read from canonical content"}}
			}
			return false, nil
		}
		if errors.Is(err, content.ErrArtifactMissing) || errors.Is(err, content.ErrArtifactCorrupt) {
			return false, terminal{failure: operations.Error{Code: "canonical_content_unavailable", Message: "canonical content artifact is missing or failed verification"}}
		}
		if err != nil {
			return false, err
		}
	}
	if r.Plugin == nil || !r.Plugin.Owns(ctx, target.Generation.SpaceID) {
		return false, processing.ErrSpaceUnowned
	}
	req := processing.DerivationRequest{CorpusID: corpusID, Version: v, Target: target.Generation, Kind: processing.Vectors}
	if !c.VectorsRequired {
		routed, routeErr := routedGeneration(ctx)
		if routeErr != nil {
			return false, routeErr
		}
		// A generation can already carry the next owner's space for
		// evaluation. Only preserve lexical-only readiness when the served
		// ingestion owner is unchanged, not merely when its space is carried.
		currentOwner, targetOwner := "", ""
		if routed.IngestionRouting != nil {
			currentOwner = routed.IngestionRouting.For(v.SourceMediaType)
		}
		if target.Generation.IngestionRouting != nil {
			targetOwner = target.Generation.IngestionRouting.For(v.SourceMediaType)
		}
		// Before source routing was recorded, the primary served space
		// identifies the owner. A carried evaluation owner's space must not
		// be mistaken for that primary space.
		legacyOwner := routed.IngestionRouting == nil && routed.ServedFor(targetOwner) == routed.SpaceID
		if currentOwner == targetOwner || legacyOwner {
			req.Current = &routed
		}
	}
	counter, _ := r.Content.(processing.DeadlineCounter)
	out := processing.Derive(ctx, org, r.Plugin, counter, req)
	if out.Terminal != nil {
		code := out.Terminal.Code
		if code == "derivation_conflict" {
			code = "segmentation_mismatch"
		}
		return false, terminal{failure: operations.Error{Code: code, Message: out.Terminal.Message}, reason: out.Terminal}
	}
	if out.Retry != nil {
		return false, out.Retry
	}
	job.version, job.seg, job.data = v, out.Segmentation, out.Data
	return true, nil
}
