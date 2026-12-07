// Package normalization invokes the pinned external normalizer for accepted
// routed Blobs, between acceptance and publication. It validates the output
// with the engine's kind "manifest" rules and records one durable outcome per
// Record Version, so re-running the invocation converges and publication,
// rebuilds and retrieval generations read the stored outcome without ever
// calling the plugin again.
//
// Failures are classified once (see Normalize): plugin unavailability retries
// without limit and never quarantines; plugin-declared retryable errors and
// invocation timeouts retry up to the declared retry budget, capped by the
// engine; terminal errors, invalid output and an exhausted budget record a
// failed outcome, which publication turns into a quarantined Version, or,
// on an optional route, a fallback to the built-in text path.
package normalization

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

// Contribution is the only Contribution Plugin API 0.1 invokes.
const Contribution = "normalizer"

// Engine bounds applied on top of the plugin's declared limits.
const (
	// TimeoutCap bounds one invocation: the deadline is min(declared timeout, TimeoutCap).
	TimeoutCap = plugins.NormalizerTimeoutCap
	// MaxAttemptsCap bounds the declared retry.max_attempts: the number of
	// invocations of one Version that may end in a retryable error or a
	// timeout before it is quarantined.
	MaxAttemptsCap = 5
	// MaxManifestBytes bounds the stored normalized Manifest, like any canonical
	// object the engine reads back.
	MaxManifestBytes = 2 << 20
	// referenceMargin keeps the signed input reference valid past the deadline.
	referenceMargin = time.Minute
)

// Public diagnostic codes of a normalization that could not publish the
// plugin's output. They are documented in contracts/http/v0/openapi.yaml.
const (
	CodeFailed           = "normalizer_failed"
	CodeInvalidOutput    = "normalizer_invalid_output"
	CodeTimeout          = "normalizer_timeout"
	CodeRetriesExhausted = "normalizer_retries_exhausted"
	CodeInputUnverified  = "input_unverified"
	CodeRequestInvalid   = "normalizer_request_invalid"
)

// Receipt progress codes while normalization retries.
const (
	codeUnavailable = "plugin_unavailable"
	codeRetrying    = "normalizer_retrying"
)

// Store keeps the durable normalization outcome of each Record Version.
type Store interface {
	content.NormalizationStore
	// SaveNormalized records n for a Version unless an outcome is already
	// recorded, and returns the recorded outcome.
	SaveNormalized(ctx context.Context, org, versionID string, n content.Normalized) (content.Normalized, error)
	// RecordConflict records, once, a divergent output for the recorded
	// idempotency key. It never changes the recorded outcome.
	RecordConflict(ctx context.Context, org, versionID string, c content.NormalizationConflict) error
	// CountAttempt durably counts one invocation that ended in a retryable
	// error or a timeout and returns the Version's count.
	CountAttempt(ctx context.Context, org, versionID, code, invocationID string) (int, error)
}

// Signer issues a short-lived signed GET reference to a stored object.
type Signer interface {
	PresignGet(ctx context.Context, objectKey string, ttl time.Duration) (string, time.Time, error)
}

// Plugin is the protocol client of the pinned plugin.
type Plugin interface {
	CheckDiscovery(ctx context.Context, pin *plugins.Pin) error
	Normalize(ctx context.Context, pin *plugins.Pin, request []byte, oc plugins.OutputContext) (plugins.NormalizerResponse, error)
}

// Service runs one normalization per accepted routed Blob Version.
type Service struct {
	Content content.Service
	Store   Store
	Signer  Signer
	// Plugin is the invocation port wired by the application for resolved pins.
	Plugin Plugin
	// Pin routes a media type to its normalizer in the plan the work is
	// pinned to (plugins.Live); nil routes none.
	Pin Router
}

// Router resolves the pinned normalizer of an accepted Blob media type, in
// the Pipeline Plan of the work ctx carries (plugins.Live).
type Router interface {
	Normalizer(ctx context.Context, mediaType string) (*plugins.Pin, plugins.RouteConfig, bool)
}

// MaxAttempts is the retry budget of a normalizer: its declared
// retry.max_attempts, capped by MaxAttemptsCap.
func MaxAttempts(n *plugins.Normalizer) int {
	attempts := plugins.DefaultMaxAttempts
	if n != nil && n.Retry.MaxAttempts > 0 {
		attempts = n.Retry.MaxAttempts
	}
	return min(attempts, MaxAttemptsCap)
}

// invocation is one normalization attempt of a Version.
type invocation struct {
	org, receiptID string
	work           content.Work
	stage          *content.Stage1Normalization
	optional       bool
	budget         int
	provenance     content.Normalization
	// plan names the plan of work stopped because the normalizer left it.
	plan string
}

// Normalize invokes the pinned normalizer for the receipt's routed Blob and
// records its outcome. It does nothing for other content, for a resolved
// receipt, for a Version that already has an outcome, and it never calls the
// plugin for a withdrawn Record, a superseded Version or a media type that is
// no longer routed: publication decides those. A nil error means an outcome is
// recorded or none is needed; an error means the activity must retry.
func (s Service) Normalize(ctx context.Context, org, receiptID string) error {
	return s.normalize(ctx, org, receiptID, false)
}

// NormalizeStage1 reuses accepted Work and checks the current eligibility
// before issuing an input reference to the pinned normalizer.
func (s Service) NormalizeStage1(ctx context.Context, org, receiptID string, stage *content.Stage1Normalization) error {
	if stage.Pending {
		reads, handled, err := s.Content.Stage1Reads(ctx, stage.Work)
		if err != nil {
			return err
		}
		if handled {
			switch {
			case reads.Resolved:
				return nil
			case reads.Found:
				stage.Outcome = &reads.Outcome
				return nil
			case reads.Withdrawn || reads.Superseded:
				return nil
			default:
				return s.invoke(ctx, org, receiptID, stage.Work, stage, reads.Input, reads.InputErr)
			}
		}
	}
	return s.normalize(ctx, org, receiptID, false)
}

// Renormalize is Normalize for a Version already published quarantined, whose
// previous outcome a quarantine reprocess moved aside: it records a new outcome
// for it, with the normalizer the plan of ctx routes its media type to.
func (s Service) Renormalize(ctx context.Context, org, receiptID string) error {
	return s.normalize(ctx, org, receiptID, true)
}

func (s Service) normalize(ctx context.Context, org, receiptID string, published bool) error {
	work, done, err := s.Content.Materialization.Work(ctx, org, receiptID)
	if err != nil || (done && !published) {
		return err
	}
	c := work.Command
	if c.Content.Kind != "blob" {
		return nil
	}
	if _, found, err := s.Store.Normalized(ctx, org, work.VersionID); err != nil || found {
		return err
	}
	if s.Content.Supersession != nil {
		withdrawn, superseded, err := s.Content.Supersession.Superseded(ctx, org, work.RecordID, work.VersionID)
		if err != nil {
			return s.retry(ctx, org, receiptID, "normalization_store_unavailable", err)
		}
		if withdrawn || superseded {
			return nil
		}
	}
	return s.invoke(ctx, org, receiptID, work, nil, content.VerifiedBlob{}, nil)
}

func (s Service) invoke(ctx context.Context, org, receiptID string, work content.Work, stage *content.Stage1Normalization, input content.VerifiedBlob, inputErr error) error {
	c := work.Command
	if s.Pin == nil {
		return nil
	}
	pin, route, routed := s.Pin.Normalizer(ctx, c.Content.MediaType)
	if !routed {
		return nil
	}
	plugin := s.Plugin
	normalizer := pin.Manifest.Contributions.Normalizer
	inv := invocation{org: org, receiptID: receiptID, work: work, stage: stage, optional: route.Mode == plugins.RouteOptional, budget: MaxAttempts(normalizer),
		provenance: content.Normalization{PluginID: pin.Manifest.ID, PluginVersion: pin.Manifest.Version, PluginAPI: pin.PluginAPI(), Contribution: Contribution, InvocationID: plugins.InvocationID(),
			IdempotencyKey: plugins.NormalizerKey(pin.Generation(), Contribution, org, work.VersionID, c.Content.BlobSHA256), InputSHA256: c.Content.BlobSHA256}}
	err := inputErr
	if stage == nil {
		input, err = s.Content.BlobSource.VerifiedBlob(ctx, org, c.Content.BlobID)
	}
	if errors.Is(err, content.ErrUnverifiedBlob) || (err == nil && (input.Blob.SHA256 != c.Content.BlobSHA256 || input.MediaType != c.Content.MediaType)) {
		return s.fail(ctx, inv, CodeInputUnverified, "The input Blob is no longer the verified accepted input.", false)
	}
	if err != nil {
		return s.retry(ctx, org, receiptID, "blob_verification_unavailable", err)
	}
	if err := plugin.CheckDiscovery(ctx, pin); err != nil {
		return s.unavailable(ctx, inv, pin, err)
	}
	// Running only once the plugin answers: an outage keeps the receipt's
	// retrying plugin_unavailable diagnostic between attempts.
	if err := s.Content.ReceiptProgress(ctx, org, receiptID, "running", ""); err != nil {
		return err
	}
	if stage != nil {
		stage.Running = true
	}
	timeout := plugins.InvocationTimeout(pin, "normalize")
	signed, expires, err := s.Signer.PresignGet(ctx, input.Blob.Key, timeout+referenceMargin)
	if err != nil {
		return s.retry(ctx, org, receiptID, "blob_reference_unavailable", err)
	}
	request, err := buildRequest(work, input, inv.provenance, signed, expires, pin.Configuration)
	if err != nil {
		return s.fail(ctx, inv, CodeRequestInvalid, err.Error(), false)
	}
	// The plugin output is judged like the Contract Runner does: response
	// bound, schema, kind "manifest" rules, max_parts and input-only Blob Parts.
	// A verification outage is not a verdict on the output: it retries.
	var outage error
	oc := plugins.OutputContext{Manifest: &pin.Manifest, Input: plugins.InputBlob{BlobID: input.ID, MediaType: input.MediaType, SHA256: input.Blob.SHA256},
		VerifyBlob: func(ctx context.Context, id string) (plugins.VerifiedBlob, error) {
			v, err := s.Content.BlobSource.VerifiedBlob(ctx, org, id)
			if err != nil && !errors.Is(err, content.ErrUnverifiedBlob) {
				outage = err
			}
			return plugins.VerifiedBlob{ID: v.ID, MediaType: v.MediaType, SHA256: v.Blob.SHA256}, err
		}}
	response, err := plugin.Normalize(ctx, pin, request, oc)
	if outage != nil {
		return s.retry(ctx, org, receiptID, "blob_verification_unavailable", outage)
	}
	var declared *plugins.PluginError
	var invalid *plugins.InvalidOutput
	switch {
	case errors.As(err, &declared) && declared.Retryable:
		return s.counted(ctx, inv, CodeRetriesExhausted, fmt.Sprintf("The normalizer kept answering the retryable error %s: %s", declared.Code, declared.Message))
	case errors.As(err, &declared):
		return s.fail(ctx, inv, CodeFailed, fmt.Sprintf("The normalizer refused the input with %s: %s", declared.Code, declared.Message), false)
	case errors.As(err, &invalid):
		return s.fail(ctx, inv, CodeInvalidOutput, invalid.Error(), false)
	case errors.Is(err, plugins.ErrCallDeadline):
		return s.counted(ctx, inv, CodeTimeout, fmt.Sprintf("The normalizer did not answer within %s.", timeout))
	case err != nil:
		return s.unavailable(ctx, inv, pin, err)
	}
	// Extensions, top-level and on Parts, were checked against the namespaces,
	// schema versions and schemas the pinned manifest declares: Part ones stay
	// in the Manifest, top-level ones are recorded beside it and published on
	// the Version.
	manifest := response.Manifest
	for i, p := range manifest.Parts {
		if p.Content.Kind == "blob" {
			// Checked to be the input Blob: record its verified checksum.
			manifest.Parts[i].Content.BlobSHA256 = input.Blob.SHA256
		}
	}
	// Companions (ADR 0011): one Blob Part each, with the media facts of the
	// normalizer their own media type routes to.
	keys := make(map[string]bool, len(manifest.Parts))
	for _, p := range manifest.Parts {
		keys[p.Key] = true
	}
	companions, stop, err := s.companions(ctx, inv, keys)
	if stop {
		return err
	}
	for _, c := range companions {
		manifest.Parts = append(manifest.Parts, c.part)
	}
	manifest.Kind = "manifest"
	raw, err := json.Marshal(manifest)
	if err != nil {
		return s.fail(ctx, inv, CodeInvalidOutput, err.Error(), false)
	}
	if len(raw) > MaxManifestBytes {
		return s.fail(ctx, inv, CodeInvalidOutput, fmt.Sprintf("the normalized Manifest exceeds %d bytes", MaxManifestBytes), false)
	}
	// The Manifest and the derivatives are independent immutable objects:
	// write them concurrently, then report a Manifest failure first.
	var blob content.Blob
	var blobErr error
	manifestStored := make(chan struct{})
	go func() {
		defer close(manifestStored)
		blob, blobErr = s.Content.Blobs.Put(ctx, org, raw)
	}()
	media, mediaErr := s.storeMedia(ctx, org, pin, response, companions)
	<-manifestStored
	if blobErr != nil {
		return s.retry(ctx, org, receiptID, "blob_verification_unavailable", blobErr)
	}
	if mediaErr != nil {
		return s.retry(ctx, org, receiptID, "derivative_storage_unavailable", mediaErr)
	}
	stored, err := s.Store.SaveNormalized(ctx, org, work.VersionID, content.Normalized{Outcome: content.OutcomeNormalized, Manifest: blob, Provenance: inv.provenance, InputBlobID: input.ID, Extensions: response.Extensions, Media: media})
	if err != nil {
		return s.retry(ctx, org, receiptID, "normalization_store_unavailable", err)
	}
	// The same logical invocation must converge: divergent output for the same
	// key is a normalizer_conflict. It never overwrites the recorded outcome,
	// which is the one the Version publishes, and it is recorded so that the
	// Version read shows it.
	if stored.Provenance.IdempotencyKey == inv.provenance.IdempotencyKey && stored.Outcome == content.OutcomeNormalized && (stored.Manifest.SHA256 != blob.SHA256 || !sameExtensions(stored.Extensions, response.Extensions) || !sameMedia(stored.Media, media)) {
		slog.Warn("normalizer_conflict: divergent output for one idempotency key; the recorded Manifest is kept", "receipt_id", receiptID, "version_id", work.VersionID, "plugin_id", inv.provenance.PluginID, "invocation_id", inv.provenance.InvocationID)
		if err := s.Store.RecordConflict(ctx, org, work.VersionID, content.NormalizationConflict{InvocationID: inv.provenance.InvocationID, ManifestSHA256: blob.SHA256}); err != nil {
			return s.retry(ctx, org, receiptID, "normalization_store_unavailable", err)
		}
	}
	if stage != nil {
		stage.Outcome, stage.Manifest = &stored, raw
	}
	return nil
}

// storeMedia writes the derivatives of a checked response as immutable
// content-addressed objects of the Organization: plugins.CheckNormalizerOutput
// has already bounded them and verified their bytes against their declared
// checksum, media type and dimensions. Only the engine ever writes them.
// They are written concurrently, each into its own index, so the recorded
// order is the response's whatever order the writes finish in.
func (s Service) storeMedia(ctx context.Context, org string, pin *plugins.Pin, r plugins.NormalizerResponse, companions []companionOutput) (*content.NormalizedMedia, error) {
	media := &content.NormalizedMedia{Parts: r.PartMedia}
	type produced struct {
		plugins.NormalizerDerivative
		producer string
	}
	var all []produced
	for _, d := range r.Derivatives {
		all = append(all, produced{d, pin.Manifest.ID + "@" + pin.Manifest.Version})
	}
	for _, c := range companions {
		media.Parts = append(media.Parts, c.facts...)
		for _, d := range c.derivatives {
			all = append(all, produced{d, c.producer})
		}
	}
	if len(all) > 0 {
		derivatives := make([]content.Derivative, len(all))
		errs := make([]error, len(all))
		var wg sync.WaitGroup
		for i, d := range all {
			wg.Go(func() {
				blob, err := s.Content.Blobs.Put(ctx, org, d.Data)
				if err == nil && (blob.SHA256 != d.SHA256 || blob.Size != int64(len(d.Data))) {
					err = fmt.Errorf("stored derivative differs from its verified bytes: %w", content.ErrArtifactCorrupt)
				}
				errs[i] = err
				derivatives[i] = content.Derivative{PartKey: d.PartKey, Kind: d.Kind, Variant: d.Variant, MediaType: d.MediaType, Width: d.Width, Height: d.Height, Blob: blob, Producer: d.producer}
			})
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				return nil, err
			}
		}
		media.Derivatives = derivatives
	}
	if media.Empty() {
		return nil, nil
	}
	return media, nil
}

// companionOutput is what a Version publishes for one companion Blob: its
// Blob Part and the media facts and derivatives of that Part.
type companionOutput struct {
	part        content.Part
	facts       []content.BlobPartFacts
	derivatives []plugins.NormalizerDerivative
	producer    string
}

// companions builds the output of every companion of the invocation's
// Version (ADR 0011). The source normalizer describes the Record; each
// companion is published as a Blob Part, with only the media facts (Blob
// Part facts and derivatives) of the normalizer its own media type routes
// to. keys are the Part keys already taken. stop is true when the
// invocation must end with err: a retry, or a recorded failure.
func (s Service) companions(ctx context.Context, inv invocation, keys map[string]bool) (out []companionOutput, stop bool, err error) {
	for _, p := range inv.work.Command.Companions {
		if keys[p.Key] {
			return nil, true, s.fail(ctx, inv, CodeInvalidOutput, fmt.Sprintf("the normalizer returned Part %q, which is the key of a companion Blob", p.Key), false)
		}
		keys[p.Key] = true
		input, err := s.Content.BlobSource.VerifiedBlob(ctx, inv.org, p.Content.BlobID)
		if errors.Is(err, content.ErrUnverifiedBlob) || (err == nil && (input.Blob.SHA256 != p.Content.BlobSHA256 || input.MediaType != p.Content.MediaType)) {
			return nil, true, s.fail(ctx, inv, CodeInputUnverified, fmt.Sprintf("The companion Blob %q is no longer the verified accepted input.", p.Key), false)
		}
		if err != nil {
			return nil, true, s.retry(ctx, inv.org, inv.receiptID, "blob_verification_unavailable", err)
		}
		c := companionOutput{part: content.Part{Key: p.Key, Role: content.CompanionRole,
			Content: content.Text{Kind: "blob", BlobID: input.ID, MediaType: input.MediaType, BlobSHA256: input.Blob.SHA256}}}
		if stop, err := s.companionMedia(ctx, inv, input, &c); stop {
			return nil, true, err
		}
		out = append(out, c)
	}
	return out, false, nil
}

// companionMedia asks the normalizer routed for a companion's media type for
// the media facts of its Blob and records them on c under the companion's
// key, with the role its Blob Part declares. Without a route, or when that
// normalizer refuses the Blob, returns invalid output, exhausts its retry
// budget or left the plan, the companion is published without media facts.
// An outage retries, and each retryable error or timeout counts against the
// Version's retry budget like the source normalizer's.
func (s Service) companionMedia(ctx context.Context, inv invocation, input content.VerifiedBlob, c *companionOutput) (bool, error) {
	if s.Pin == nil {
		return false, nil
	}
	pin, _, routed := s.Pin.Normalizer(ctx, input.MediaType)
	if !routed {
		return false, nil
	}
	skip := func(code, message string) (bool, error) {
		slog.Warn("companion published without media facts", "code", code, "message", message, "receipt_id", inv.receiptID, "version_id", inv.work.VersionID, "companion", c.part.Key, "plugin_id", pin.Manifest.ID)
		return false, nil
	}
	counted := func(code, message string) (bool, error) {
		attempts, err := s.Store.CountAttempt(ctx, inv.org, inv.work.VersionID, code, inv.provenance.InvocationID)
		if err != nil {
			return true, s.retry(ctx, inv.org, inv.receiptID, "normalization_store_unavailable", err)
		}
		if attempts < inv.budget {
			return true, s.retry(ctx, inv.org, inv.receiptID, codeRetrying, fmt.Errorf("attempt %d of %d: %s", attempts, inv.budget, message))
		}
		return skip(code, message)
	}
	unavailable := func(err error) (bool, error) {
		reason, countErr := plugins.Unavailable(ctx, pin, Contribution)
		switch {
		case countErr != nil:
			return true, s.retry(ctx, inv.org, inv.receiptID, "normalization_store_unavailable", countErr)
		case reason != nil:
			return skip(reason.Code, reason.Message)
		}
		return true, s.retry(ctx, inv.org, inv.receiptID, codeUnavailable, err)
	}
	if err := s.Plugin.CheckDiscovery(ctx, pin); err != nil {
		return unavailable(err)
	}
	timeout := plugins.InvocationTimeout(pin, "normalize")
	signed, expires, err := s.Signer.PresignGet(ctx, input.Blob.Key, timeout+referenceMargin)
	if err != nil {
		return true, s.retry(ctx, inv.org, inv.receiptID, "blob_reference_unavailable", err)
	}
	provenance := content.Normalization{PluginID: pin.Manifest.ID, PluginVersion: pin.Manifest.Version, PluginAPI: pin.PluginAPI(), Contribution: Contribution, InvocationID: plugins.InvocationID(),
		IdempotencyKey: plugins.NormalizerKey(pin.Generation(), Contribution, inv.org, inv.work.VersionID, input.Blob.SHA256), InputSHA256: input.Blob.SHA256}
	request, err := buildRequest(inv.work, input, provenance, signed, expires, pin.Configuration)
	if err != nil {
		return skip(CodeRequestInvalid, err.Error())
	}
	var outage error
	oc := plugins.OutputContext{Manifest: &pin.Manifest, Input: plugins.InputBlob{BlobID: input.ID, MediaType: input.MediaType, SHA256: input.Blob.SHA256},
		VerifyBlob: func(ctx context.Context, id string) (plugins.VerifiedBlob, error) {
			v, err := s.Content.BlobSource.VerifiedBlob(ctx, inv.org, id)
			if err != nil && !errors.Is(err, content.ErrUnverifiedBlob) {
				outage = err
			}
			return plugins.VerifiedBlob{ID: v.ID, MediaType: v.MediaType, SHA256: v.Blob.SHA256}, err
		}}
	response, err := s.Plugin.Normalize(ctx, pin, request, oc)
	if outage != nil {
		return true, s.retry(ctx, inv.org, inv.receiptID, "blob_verification_unavailable", outage)
	}
	var declared *plugins.PluginError
	var invalid *plugins.InvalidOutput
	switch {
	case errors.As(err, &declared) && declared.Retryable:
		return counted(CodeRetriesExhausted, fmt.Sprintf("The companion normalizer kept answering the retryable error %s: %s", declared.Code, declared.Message))
	case errors.As(err, &declared):
		return skip(CodeFailed, declared.Code+": "+declared.Message)
	case errors.As(err, &invalid):
		return skip(CodeInvalidOutput, invalid.Error())
	case errors.Is(err, plugins.ErrCallDeadline):
		return counted(CodeTimeout, fmt.Sprintf("The companion normalizer did not answer within %s.", timeout))
	case err != nil:
		return unavailable(err)
	}
	// The output was checked to reference only its input Blob: the first
	// Blob Part is the companion. Only its facts and derivatives are kept.
	for _, p := range response.Manifest.Parts {
		if p.Content.Kind != "blob" {
			continue
		}
		if p.Role != "" && p.Role != "source" {
			c.part.Role = p.Role
		}
		for _, f := range response.PartMedia {
			if f.PartKey == p.Key {
				f.PartKey = c.part.Key
				c.facts = append(c.facts, f)
			}
		}
		for _, d := range response.Derivatives {
			if d.PartKey == p.Key {
				d.PartKey = c.part.Key
				c.derivatives = append(c.derivatives, d)
			}
		}
		c.producer = pin.Manifest.ID + "@" + pin.Manifest.Version
		break
	}
	return false, nil
}

// sameMedia compares two outputs' media by their JSON, absent and empty
// being equal.
func sameMedia(a, b *content.NormalizedMedia) bool {
	if a.Empty() || b.Empty() {
		return a.Empty() && b.Empty()
	}
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(x) == string(y)
}

// sameExtensions compares two outputs' top-level extensions by their
// canonical JSON (map keys are sorted), empty and absent being equal.
func sameExtensions(a, b content.Extensions) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(x) == string(y)
}

// maxMessageRunes bounds a stored and published failure message.
const maxMessageRunes = 1000

// boundedMessage makes a failure message, which may quote the plugin's own
// error text, storable and publishable: valid UTF-8 without NUL, at most
// maxMessageRunes characters, never empty.
func boundedMessage(message string) string {
	message = plugins.BoundedDiagnostic(message, maxMessageRunes)
	if strings.TrimSpace(message) == "" {
		message = "The normalizer failed."
	}
	return message
}

// unavailable keeps live imports retrying on their original normalizer even
// after it leaves the active plan. Explicit stops and operation budgets remain.
func (s Service) unavailable(ctx context.Context, inv invocation, pin *plugins.Pin, err error) error {
	reason, countErr := plugins.Unavailable(ctx, pin, Contribution)
	switch {
	case countErr != nil:
		return s.retry(ctx, inv.org, inv.receiptID, "normalization_store_unavailable", countErr)
	case reason != nil:
		inv.plan = reason.Plan
		return s.fail(ctx, inv, reason.Code, reason.Message, true)
	}
	return s.retry(ctx, inv.org, inv.receiptID, codeUnavailable, err)
}

// retry reports a failure that retrying can fix; it never records an outcome.
func (s Service) retry(ctx context.Context, org, receiptID, code string, err error) error {
	_ = s.Content.ReceiptProgress(ctx, org, receiptID, "retrying", code)
	return fmt.Errorf("%s: %w", code, err)
}

// counted counts a retryable error or a timeout against the Version's retry
// budget: the activity retries until the budget is spent, then the failure is
// recorded with code (retryable, since the same input may succeed later).
func (s Service) counted(ctx context.Context, inv invocation, code, message string) error {
	attempts, err := s.Store.CountAttempt(ctx, inv.org, inv.work.VersionID, code, inv.provenance.InvocationID)
	if err != nil {
		return s.retry(ctx, inv.org, inv.receiptID, "normalization_store_unavailable", err)
	}
	if attempts < inv.budget {
		return s.retry(ctx, inv.org, inv.receiptID, codeRetrying, fmt.Errorf("attempt %d of %d: %s", attempts, inv.budget, message))
	}
	return s.fail(ctx, inv, code, fmt.Sprintf("%s (%d attempts)", message, attempts), true)
}

// fail records the outcome of a normalization that cannot publish the
// plugin's output. An optional route falls back to the built-in text path;
// otherwise, or when the built-in path refuses the bytes too, the failure is
// recorded and publication quarantines the Version. Nothing from the plugin
// is stored.
func (s Service) fail(ctx context.Context, inv invocation, code, message string, retryable bool) error {
	message = boundedMessage(message)
	slog.Warn("normalization failed", "code", code, "optional", inv.optional, "receipt_id", inv.receiptID, "version_id", inv.work.VersionID, "plugin_id", inv.provenance.PluginID, "invocation_id", inv.provenance.InvocationID)
	failure := &content.NormalizationFailure{Code: code, Message: message, Retryable: retryable, Plan: inv.plan}
	outcome := content.Normalized{Outcome: content.OutcomeFailed, Provenance: inv.provenance, InputBlobID: inv.work.Command.Content.BlobID, Failure: failure}
	var manifest []byte
	if inv.optional {
		m, err := s.Content.BuiltinManifest(ctx, inv.org, inv.work.Command.Content)
		switch {
		case err == nil:
			// The built-in path describes no Companion: publish each one
			// that is still verified bare.
			companions, err := s.Content.StillVerifiedCompanions(ctx, inv.org, inv.work.Command.Companions)
			if err != nil {
				return s.retry(ctx, inv.org, inv.receiptID, "blob_verification_unavailable", err)
			}
			m.Parts = append(m.Parts, companions...)
			raw, err := json.Marshal(m)
			if err != nil {
				return err
			}
			blob, err := s.Content.Blobs.Put(ctx, inv.org, raw)
			if err != nil {
				return s.retry(ctx, inv.org, inv.receiptID, "blob_verification_unavailable", err)
			}
			outcome.Outcome = content.OutcomeFallback
			outcome.Manifest = blob
			manifest = raw
			outcome.Provenance.Fallback = &content.NormalizationFallback{Code: code, Message: message}
		case !content.BuiltinRefusal(err):
			return s.retry(ctx, inv.org, inv.receiptID, "blob_verification_unavailable", err)
		}
	}
	stored, err := s.Store.SaveNormalized(ctx, inv.org, inv.work.VersionID, outcome)
	if err != nil {
		return s.retry(ctx, inv.org, inv.receiptID, "normalization_store_unavailable", err)
	}
	if inv.stage != nil {
		inv.stage.Outcome, inv.stage.Manifest = &stored, manifest
	}
	return nil
}

// buildRequest builds the immutable invocation context and checks it against
// the Plugin Protocol request schema. The body is never inline.
func buildRequest(work content.Work, input content.VerifiedBlob, p content.Normalization, signed string, expires time.Time, configuration json.RawMessage) ([]byte, error) {
	c := work.Command
	submitted := map[string]any{}
	for _, key := range []string{"source_blob_ids", "producer", "producer_version"} {
		if v, ok := c.Provenance[key]; ok {
			submitted[key] = v
		}
	}
	var extensions, provenance json.RawMessage
	if len(c.Extensions) > 0 {
		var err error
		extensions, err = json.Marshal(c.Extensions)
		if err != nil {
			return nil, err
		}
	}
	if len(submitted) > 0 {
		var err error
		provenance, err = json.Marshal(submitted)
		if err != nil {
			return nil, err
		}
	}
	body, err := plugins.BuildNormalizerRequest(plugins.NormalizerRequest{
		InvocationID: p.InvocationID, IdempotencyKey: p.IdempotencyKey, Contribution: Contribution,
		OrganizationID: work.Organization, CorpusID: c.Source.CorpusID, RecordID: work.RecordID, RecordVersionID: work.VersionID,
		Source: plugins.NormalizerSource{CorpusID: c.Source.CorpusID, Namespace: c.Source.Namespace, RecordKey: c.Source.RecordKey},
		Input: plugins.NormalizerInput{BlobID: input.ID, MediaType: input.MediaType, SizeBytes: input.Blob.Size, SHA256: input.Blob.SHA256,
			Reference: plugins.NormalizerReference{Kind: "signed_url", URL: signed, ExpiresAt: expires.UTC().Format(time.RFC3339)}},
		Extensions: extensions, Provenance: provenance, Configuration: configuration,
	})
	if err != nil {
		return nil, err
	}
	if issues := plugins.ValidateDocument("normalizer-request.schema.json", body); len(issues) > 0 {
		return nil, fmt.Errorf("normalizer request violates the protocol: %s %s: %s", issues[0].Code, issues[0].Path, issues[0].Message)
	}
	return body, nil
}
