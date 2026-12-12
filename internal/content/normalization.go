package content

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// NormalizerRoutes reports whether a Blob media type is routed to an external
// normalizer.
type NormalizerRoutes interface {
	Routed(ctx context.Context, mediaType string) bool
}

// Supersession reports, before any external normalization, whether a Record
// was withdrawn or whether a Version can no longer become current because the
// Record desires another accepted revision.
type Supersession interface {
	Superseded(ctx context.Context, org, recordID, versionID string) (withdrawn, superseded bool, err error)
}

// Normalization is the bounded provenance of one external normalization,
// published as the Version's provenance.normalization. producer and
// producer_version keep naming the acquirer.
type Normalization struct {
	PluginID       string `json:"plugin_id"`
	PluginVersion  string `json:"plugin_version"`
	PluginAPI      string `json:"plugin_api"`
	Contribution   string `json:"contribution"`
	InvocationID   string `json:"invocation_id,omitempty"`
	IdempotencyKey string `json:"idempotency_key"`
	InputSHA256    string `json:"input_sha256"`
	// Fallback is set when an optional route's plugin failed and the built-in
	// text path produced the published Manifest; InvocationID then names the
	// failed invocation.
	Fallback *NormalizationFallback `json:"fallback,omitempty"`
}

// NormalizationFallback is the failure an optional route fell back from.
type NormalizationFallback struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Normalization outcomes.
const (
	// OutcomeNormalized publishes the plugin's validated Manifest.
	OutcomeNormalized = "normalized"
	// OutcomeFallback publishes the built-in text path's Manifest after
	// an optional route failed.
	OutcomeFallback = "fallback"
	// OutcomeFailed publishes nothing from the plugin: the Version is
	// published quarantined with its submitted input Manifest.
	OutcomeFailed = "failed"
)

// NormalizationFailure is the structured reason of a failed or fallen-back
// normalization.
type NormalizationFailure struct {
	Code      string
	Message   string
	Retryable bool
	// Plan is the Pipeline Plan of work stopped because its normalizer left
	// the active plan and stayed unreachable.
	Plan string
}

// NormalizationConflict records a divergent output for the recorded
// idempotency key. It never replaces the recorded Manifest.
type NormalizationConflict struct {
	InvocationID   string
	ManifestSHA256 string
}

// Normalized is the durable outcome of one Record Version's external
// normalization: its Manifest object (none when failed), its provenance, the
// extensions it produced, and the failure or conflict it records.
type Normalized struct {
	// Outcome is one of the Outcome* values; empty means normalized.
	Outcome     string
	Manifest    Blob
	Provenance  Normalization
	InputBlobID string
	// Extensions are the top-level extensions the plugin produced in its own
	// declared namespaces, published beside the submitted ones.
	Extensions Extensions
	Failure    *NormalizationFailure
	Conflict   *NormalizationConflict
	// Media is what the normalizer produced beside its Manifest, verified
	// and stored by the engine; nil for a fallback or a failure. It is kept
	// in its own column, never in the compact outcome object.
	Media *NormalizedMedia `json:"-"`
}

// Failed reports whether nothing from the plugin may be published.
func (n Normalized) Failed() bool { return n.Outcome == OutcomeFailed }

// Diagnostics are the public diagnostics a normalization outcome contributes
// to its Version: the failure it quarantined or fell back from, and a recorded
// conflict.
func (n Normalized) Diagnostics() []Diagnostic {
	var out []Diagnostic
	p := n.Provenance
	if n.Failure != nil {
		d := Diagnostic{Code: n.Failure.Code, Message: n.Failure.Message, Retryable: n.Failure.Retryable, Plugin: p.PluginID, Contribution: p.Contribution, InvocationID: p.InvocationID}
		if n.Failure.Plan != "" {
			d.Plan, d.PluginVersion = n.Failure.Plan, p.PluginVersion
		}
		out = append(out, d)
	}
	if n.Conflict != nil {
		out = append(out, Diagnostic{Code: CodeNormalizerConflict, Message: "A later invocation with the same idempotency key returned a different output; the recorded output was kept.", Plugin: p.PluginID, Contribution: p.Contribution, InvocationID: n.Conflict.InvocationID})
	}
	return out
}

// Codes of normalization outcomes that do not come from a plugin answer.
const (
	CodeNormalizerConflict      = "normalizer_conflict"
	CodeNormalizerUnrouted      = "normalizer_unrouted"
	CodeNormalizationSuperseded = "normalization_superseded"
)

// NormalizationStore reads the durable normalization outcome of a Record Version.
type NormalizationStore interface {
	Normalized(ctx context.Context, org, versionID string) (Normalized, bool, error)
}

// ErrNormalizationPending means a routed Version has no durable normalization
// outcome yet; publication retries after normalization.
var ErrNormalizationPending = errors.New("normalization_pending")

// ErrNormalizationRoundsExceeded reports a routed receipt that still has no
// outcome after the bounded inline normalization rounds.
var ErrNormalizationRoundsExceeded = errors.New("normalization recorded no outcome")

// RunNormalizationRounds retries materialization after a normalizer records
// an outcome. Both inline processing and older worker steps use this cap.
func RunNormalizationRounds(ctx context.Context, maxRounds int, run func(int) error, normalize func() error) error {
	for round := 0; ; round++ {
		err := run(round)
		if !errors.Is(err, ErrNormalizationPending) {
			return err
		}
		if round >= maxRounds {
			return ErrNormalizationRoundsExceeded
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := normalize(); err != nil {
			return err
		}
	}
}

var errWithdrawn = errors.New("record withdrawn")

// BuiltinManifest is the built-in text path's Manifest for a text Blob: one
// body Part holding the verified bytes, exactly as an unrouted text Blob is
// accepted. It fails with ErrUnverifiedBlob, ErrUnsupported or ErrInvalid when
// the built-in path cannot take the Blob.
func (s Service) BuiltinManifest(ctx context.Context, org string, ref Text) (Manifest, error) {
	data, err := s.resolveBlob(ctx, org, ref)
	if err != nil {
		return Manifest{}, err
	}
	return ManifestFor(Command{Content: Text{Kind: "text", Text: string(data)}}), nil
}

// BuiltinRefusal reports whether err is the built-in text path refusing a
// Blob's bytes, as opposed to an outage.
func BuiltinRefusal(err error) bool {
	return errors.Is(err, ErrUnverifiedBlob) || errors.Is(err, ErrUnsupported) || errors.Is(err, ErrInvalid)
}

type routedPublication struct {
	manifest   Manifest
	media      *NormalizedMedia
	quarantine *Diagnostic
	persisted  Blob
}

// routedManifest uses the durable outcome first, retaining provenance and
// extensions on Work. Pending work can move directly to normalization.
func (s Service) routedManifest(ctx context.Context, work *Work, loaded *Stage1Reads, stage *Stage1Normalization) (routedPublication, error) {
	if stage != nil && stage.Outcome != nil {
		return s.manifestFromOutcome(ctx, work, *stage.Outcome, stage.Manifest)
	}
	if s.Normalizations == nil {
		return routedPublication{}, ErrNormalizationPending
	}
	var reads Stage1Reads
	if loaded != nil {
		reads = *loaded
		if reads.OutcomeErr != nil {
			return routedPublication{}, reads.OutcomeErr
		}
	} else {
		var err error
		reads.Outcome, reads.Found, err = s.Normalizations.Normalized(ctx, work.Organization, work.VersionID)
		if err != nil {
			return routedPublication{}, err
		}
		if !reads.Found && s.Supersession != nil {
			reads.Withdrawn, reads.Superseded, err = s.Supersession.Superseded(ctx, work.Organization, work.RecordID, work.VersionID)
			if err != nil {
				return routedPublication{}, err
			}
		}
	}
	if reads.Found {
		return s.manifestFromOutcome(ctx, work, reads.Outcome, nil)
	}
	return s.manifestWithoutOutcome(ctx, work, reads.Withdrawn, reads.Superseded)
}

func (s Service) manifestFromOutcome(ctx context.Context, work *Work, n Normalized, raw []byte) (routedPublication, error) {
	if n.Failed() {
		diagnostics := n.Diagnostics()
		return routedPublication{manifest: ManifestFor(work.Command), quarantine: &diagnostics[0]}, nil
	}
	// A concurrent writer may have won SaveNormalized. Reuse the bytes
	// only when they verify against the durable outcome's identity.
	if raw == nil || int64(len(raw)) != n.Manifest.Size || Hash(raw) != n.Manifest.SHA256 {
		var err error
		raw, err = s.Blobs.Read(ctx, n.Manifest)
		if err != nil {
			return routedPublication{}, err
		}
	}
	m, err := decodeNormalizedManifest(work, n, raw)
	if err != nil {
		return routedPublication{}, err
	}
	// Legacy manifests may differ from the canonical encoding that
	// publication has always written. Preserve that encoding on replay.
	canonical, err := json.Marshal(m)
	if err != nil {
		return routedPublication{}, err
	}
	out := routedPublication{manifest: m, media: n.Media}
	if bytes.Equal(canonical, raw) {
		out.persisted = n.Manifest
	}
	return out, nil
}

func (s Service) manifestWithoutOutcome(ctx context.Context, work *Work, withdrawn, superseded bool) (routedPublication, error) {
	c := work.Command
	switch {
	case withdrawn:
		return routedPublication{}, errWithdrawn
	case superseded:
		return routedPublication{manifest: ManifestFor(c), quarantine: &Diagnostic{Code: CodeNormalizationSuperseded, Message: "A newer revision of the Record was accepted before this Version was normalized; the normalizer was not invoked."}}, nil
	case s.Routes != nil && s.Routes.Routed(ctx, c.Content.MediaType):
		return routedPublication{}, ErrNormalizationPending
	}
	// The route was removed after acceptance.
	m, err := s.BuiltinManifest(ctx, work.Organization, c.Content)
	if BuiltinRefusal(err) {
		return routedPublication{manifest: ManifestFor(c), quarantine: &Diagnostic{Code: CodeNormalizerUnrouted, Message: fmt.Sprintf("No normalizer route handles %q any more and the built-in text path cannot read this Blob.", c.Content.MediaType)}}, nil
	}
	if err != nil {
		return routedPublication{}, err
	}
	// The built-in path describes no Companion: each is published bare.
	companions, err := s.StillVerifiedCompanions(ctx, work.Organization, c.Companions)
	m.Parts = append(m.Parts, companions...)
	return routedPublication{manifest: m}, err
}

// decodeNormalizedManifest applies recorded normalization metadata to Work.
func decodeNormalizedManifest(work *Work, n Normalized, data []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("normalized manifest: %w", ErrArtifactCorrupt)
	}
	raw, err := json.Marshal(n.Provenance)
	if err != nil {
		return Manifest{}, err
	}
	var normalization map[string]any
	if err = json.Unmarshal(raw, &normalization); err != nil {
		return Manifest{}, err
	}
	provenance := make(map[string]any, len(work.Command.Provenance)+1)
	for k, v := range work.Command.Provenance {
		provenance[k] = v
	}
	provenance["normalization"] = normalization
	work.Command.Provenance = provenance
	if len(n.Extensions) > 0 {
		// Common metadata is shared by acquirers and normalizers. Overlay only
		// the fields supplied by normalization, preserving the source's other
		// values without mutating the accepted command.
		extensions := make(Extensions, len(work.Command.Extensions)+len(n.Extensions))
		for ns, ext := range work.Command.Extensions {
			extensions[ns] = ext
		}
		for ns, ext := range n.Extensions {
			if ns == CommonMetadataNamespace {
				data := make(map[string]any)
				for key, value := range extensions[ns].Data {
					data[key] = value
				}
				for key, value := range ext.Data {
					data[key] = value
				}
				ext.Data = data
			}
			extensions[ns] = ext
		}
		work.Command.Extensions = extensions
	}
	return m, nil
}
