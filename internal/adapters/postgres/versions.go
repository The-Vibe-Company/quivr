package postgres

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// VersionStore reads canonical Versions, availability and processing diagnostics.
type VersionStore struct{ Pool *pgxpool.Pool }

// Probe only this Version's served segmentation and its primary vectors. A
// rebuild can satisfy a settled mismatch without rewriting every Version at
// cutover. Evaluation vectors and vectors for historical cuts do not count.
var servedVectorsCompleteSQL = `EXISTS(SELECT 1 FROM projection_coverage pc
 JOIN ` + effectiveGenerationsSQL + ` g ON g.id=pc.generation_id
 JOIN accepted_revisions ar ON (ar.organization,ar.record_id,ar.slot)=(v.organization,v.record_id,v.slot)
 WHERE pc.organization=v.organization AND pc.version_id=v.id AND ` + effectiveCoverageSQL("pc") + `
 AND g.id=` + routedGenerationSQL("r.organization", "r.corpus_id") + `
 AND EXISTS(SELECT 1 FROM segments sg WHERE sg.organization=v.organization AND sg.segmentation_id=pc.segmentation_id)
 AND NOT EXISTS(SELECT 1 FROM segments sg WHERE sg.organization=v.organization AND sg.segmentation_id=pc.segmentation_id
  AND NOT EXISTS(SELECT 1 FROM ` + embeddingCoverageForSegmentSQL("sg.organization", "sg.id") + ` ec WHERE ec.organization=sg.organization AND ec.segment_id=sg.id AND ec.generation_id=g.id
   AND ec.space_id=` + selectedVectorSpaceSQL("pc", "g") + `)))`

var _ content.VersionReader = VersionStore{}

// storedVersionSQL selects a Version's canonical columns, scanned into
// storedVersionRow.targets, from record_versions v joined by
// storedVersionJoinsSQL.
const storedVersionSQL = `v.record_id,v.id,r.corpus_id,t.object_key,t.sha256,t.byte_length,m.object_key,m.sha256,m.byte_length,` + versionJSONFieldsSQL + `,rc.accepted_at,v.materialized_at,v.segmented_at,v.retrieval_ready_at,v.enriched_at,v.evaluated_at,v.quarantined_at,r.withdrawn_at,COALESCE(ar.source_media_type,'text/plain'),r.record_acl`

const storedVersionJoinsSQL = ` JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id) JOIN content_blobs t ON (t.organization,t.blob_id)=(v.organization,v.text_blob_id) JOIN content_blobs m ON (m.organization,m.blob_id)=(v.organization,v.manifest_blob_id) LEFT JOIN accepted_revisions ar ON (ar.organization,ar.record_id,ar.slot)=(v.organization,v.record_id,v.slot) LEFT JOIN ingestion_receipts rc ON rc.organization=v.organization AND rc.record_id=v.record_id AND rc.acceptance_order=v.acceptance_order` + versionJSONJoinsSQL

// storedVersionRow is one scanned row of storedVersionSQL.
type storedVersionRow struct {
	v        content.StoredVersion
	metadata versionJSON
}

func (r *storedVersionRow) targets() []any {
	v := &r.v
	targets := []any{&v.RecordID, &v.ID, &v.CorpusID, &v.TextBlob.Key, &v.TextBlob.SHA256, &v.TextBlob.Size, &v.ManifestBlob.Key, &v.ManifestBlob.SHA256, &v.ManifestBlob.Size}
	return appendVersionMetadataTargets(targets, v, &r.metadata)
}

func appendVersionMetadataTargets(targets []any, v *content.StoredVersion, metadata *versionJSON) []any {
	return append(append(targets, metadata.targets()...), &v.AcceptedAt, &v.Steps.Materialized, &v.Steps.Segmented, &v.Steps.RetrievalReady, &v.Steps.Enriched, &v.Steps.Evaluated, &v.Steps.Quarantined, &v.Steps.Withdrawn, &v.SourceMediaType, &v.RecordACL)
}

// decode completes the scanned Version: UTC steps, provenance and extensions.
func (r *storedVersionRow) decode() (content.StoredVersion, error) {
	v := r.v
	v.Steps.Accepted = v.AcceptedAt
	v.Steps = utcSteps(v.Steps)
	v.AcceptedAt = v.Steps.Accepted
	// Carry external metadata references into the content service. It reads
	// their bytes only after checking the caller's Corpus and archive scope.
	var err error
	if v.ProvenanceBlob, err = versionJSONBlob(r.metadata.provenanceBlob); err != nil {
		return v, err
	}
	if v.ExtensionsBlob, err = versionJSONBlob(r.metadata.extensionsBlob); err != nil {
		return v, err
	}
	if v.ProvenanceBlob == nil {
		if err = json.Unmarshal(r.metadata.provenance, &v.Provenance); err != nil {
			return v, err
		}
	}
	if v.ExtensionsBlob == nil {
		err = json.Unmarshal(r.metadata.extensions, &v.Extensions)
	}
	return v, err
}

func (s VersionStore) Version(ctx context.Context, org, recordID, id string) (content.StoredVersion, error) {
	ref := content.VersionRef{RecordID: recordID, ID: id}
	found, err := s.VersionsByID(ctx, org, []content.VersionRef{ref})
	if err != nil {
		return content.StoredVersion{}, err
	}
	read, ok := found[ref]
	if !ok {
		return content.StoredVersion{}, notFound(pgx.ErrNoRows)
	}
	return read.Version, read.Err
}

// A generic plan cannot see the length of the arrays passed to unnest.
// A single VALUES row lets PostgreSQL plan a primary key lookup when
// the worker requests one Version.
var (
	singleVersionQueries = newVersionQueries(`(VALUES ($2::text,$3::text)) x(record_id,id)`)
	batchVersionQueries  = newVersionQueries(`(SELECT DISTINCT * FROM unnest($2::text[],$3::text[]) AS x(record_id,id)) x`)
)

type versionQueries struct{ canonical, diagnosticIDs string }

// Keep the status in the canonical statement and fence each diagnostic
// read by the same Record/Version pairs and visibility predicate.
func newVersionQueries(refs string) versionQueries {
	from := refs + `
 JOIN record_versions v ON v.organization=$1 AND v.record_id=x.record_id AND v.id=x.id`
	return versionQueries{
		canonical: `SELECT ` + storedVersionSQL + `,
 v.baseline_ready,v.quarantined,` + recordGoneSQL + `,coalesce(r.current_version_id=v.id,false),v.processing,v.error_code,
 v.enrichment_state,v.enrichment_error,
 CASE WHEN v.baseline_ready AND NOT v.quarantined AND v.enrichment_state='blocked' AND v.enrichment_error=$4 THEN ` + servedVectorsCompleteSQL + ` ELSE false END,
 v.enrichment_reason,v.quarantine
 FROM ` + from + storedVersionJoinsSQL + ` WHERE true`,
		diagnosticIDs: ` AND version_id IN (SELECT v.id FROM ` + from + ` JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id) WHERE true`,
	}
}

func versionQueryArgs(refs []content.VersionRef) (versionQueries, any, any) {
	if len(refs) == 1 {
		return singleVersionQueries, refs[0].RecordID, refs[0].ID
	}
	recordIDs, ids := make([]string, len(refs)), make([]string, len(refs))
	for i, ref := range refs {
		recordIDs[i], ids[i] = ref.RecordID, ref.ID
	}
	return batchVersionQueries, recordIDs, ids
}

const versionDiagnosticsByIDSQL = `SELECT version_id,diagnostic FROM ingestion_evaluations WHERE organization=$1 AND state='failed' AND diagnostic IS NOT NULL`

// These columns are sufficient for Normalized.Diagnostics. In particular,
// diagnostics do not decode normalization artifacts or their metadata.
const versionNormalizationsByIDSQL = `SELECT version_id,outcome,plugin_id,plugin_version,contribution,invocation_id,
 failure_code,failure_message,failure_retryable,coalesce(failure_plan,''),coalesce(conflict_invocation_id,'')
 FROM normalizations WHERE organization=$1`

var _ interface {
	VersionsByID(context.Context, string, []content.VersionRef) (map[content.VersionRef]content.VersionRead, error)
} = VersionStore{}

// batchedVersion is one Version VersionsByID found, with the stored facts its
// availability, processing and diagnostics derive from, or the error decoding
// them.
type batchedVersion struct {
	ref     content.VersionRef
	status  versionStatusRow
	sources diagnosticSources
	v       content.StoredVersion
	err     error
}

// VersionsByID pipelines canonical metadata and both diagnostic reads in one
// batch. Missing or invisible Versions are omitted, and decoding errors are
// returned per Version.
func (s VersionStore) VersionsByID(ctx context.Context, org string, refs []content.VersionRef) (map[content.VersionRef]content.VersionRead, error) {
	out := make(map[content.VersionRef]content.VersionRead, len(refs))
	if len(refs) == 0 {
		return out, nil
	}
	queries, recordIDs, ids := versionQueryArgs(refs)
	args := []any{org, recordIDs, ids, content.CodeRebuildRequired}
	acl := visibilityPredicate(ctx, &args, "r")
	diagArgs := []any{org, recordIDs, ids}
	diagACL := visibilityPredicate(ctx, &diagArgs, "r")
	diagFilter := queries.diagnosticIDs + diagACL + ")"
	byID := make(map[string]*batchedVersion, len(refs))
	batch := &pgx.Batch{}
	batch.Queue(queries.canonical+acl, args...).Query(func(rows pgx.Rows) error {
		return scanVersionsByID(rows, byID)
	})
	batch.Queue(versionDiagnosticsByIDSQL+diagFilter+" ORDER BY version_id,plugin_id,created_at", diagArgs...).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var id string
			var raw []byte
			if err := rows.Scan(&id, &raw); err != nil {
				return err
			}
			if f := byID[id]; f != nil && f.err == nil {
				f.sources.evaluations = append(f.sources.evaluations, raw)
			}
		}
		return rows.Err()
	})
	batch.Queue(versionNormalizationsByIDSQL+diagFilter, diagArgs...).Query(func(rows pgx.Rows) error {
		return scanVersionNormalizations(rows, rows.Conn().TypeMap(), byID)
	})
	if err := s.Pool.SendBatch(ctx, batch).Close(); err != nil {
		return nil, err
	}
	for _, f := range byID {
		if f.err != nil {
			out[f.ref] = content.VersionRead{Version: f.v, Err: f.err}
			continue
		}
		v := f.v
		var code string
		v.Availability, v.Processing, code = f.status.status()
		var err error
		if v.Diagnostics, err = f.sources.diagnostics(v.Availability.State == "quarantined", enrichmentBlocked(v.Processing), code); err != nil {
			out[f.ref] = content.VersionRead{Version: v, Err: err}
			continue
		}
		out[f.ref] = content.VersionRead{Version: v}
	}
	return out, nil
}

// Decode directly from the row buffers. Rows.Scan closes the shared result on
// a conversion failure, which would discard diagnostics for later Versions.
func scanVersionNormalizations(rows pgx.Rows, types *pgtype.Map, byID map[string]*batchedVersion) error {
	fields := rows.FieldDescriptions()
	for rows.Next() {
		values := rows.RawValues()
		var id string
		if err := types.Scan(fields[0].DataTypeOID, fields[0].Format, values[0], &id); err != nil {
			return err
		}
		f := byID[id]
		if f == nil || f.err != nil {
			continue
		}
		var n content.Normalized
		var failure content.NormalizationFailure
		var conflict content.NormalizationConflict
		p := &n.Provenance
		if err := pgx.ScanRow(types, fields, values, nil, &n.Outcome, &p.PluginID, &p.PluginVersion, &p.Contribution, &p.InvocationID,
			&failure.Code, &failure.Message, &failure.Retryable, &failure.Plan, &conflict.InvocationID); err != nil {
			f.err = err
			continue
		}
		if failure.Code != "" {
			n.Failure = &failure
		}
		if conflict.InvocationID != "" {
			n.Conflict = &conflict
		}
		f.sources.normalization = &n
	}
	return rows.Err()
}

func scanVersionsByID(rows pgx.Rows, byID map[string]*batchedVersion) error {
	for rows.Next() {
		f := &batchedVersion{}
		var row storedVersionRow
		st := &f.status
		if err := rows.Scan(append(row.targets(), &st.baseline, &st.quarantined, &st.withdrawn, &st.current, &st.processing, &st.errorCode, &st.enrichmentState, &st.enrichmentError, &st.servedComplete, &f.sources.enrichmentReason, &f.sources.quarantine)...); err != nil {
			return err
		}
		if byID[row.v.ID] != nil {
			continue
		}
		f.ref = content.VersionRef{RecordID: row.v.RecordID, ID: row.v.ID}
		f.v, f.err = row.decode()
		byID[f.ref.ID] = f
	}
	return rows.Err()
}

// canonicalVersionsSQL reads the canonical columns of many Versions of one
// Organization in a single statement. Unlike Version it skips the normalized
// text Blob, availability, processing and diagnostics, which derivation does
// not read. Versions that are absent or not visible produce no row.
const canonicalVersionsSQL = `SELECT v.record_id,v.id,r.corpus_id,m.object_key,m.sha256,m.byte_length,` + versionJSONFieldsSQL + `,rc.accepted_at,v.materialized_at,v.segmented_at,v.retrieval_ready_at,v.enriched_at,v.evaluated_at,v.quarantined_at,r.withdrawn_at,COALESCE(ar.source_media_type,'text/plain'),r.record_acl
 FROM unnest($2::text[]) AS x(id)
 JOIN record_versions v ON v.organization=$1 AND v.id=x.id
 JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
 JOIN content_blobs m ON (m.organization,m.blob_id)=(v.organization,v.manifest_blob_id)
 LEFT JOIN accepted_revisions ar ON (ar.organization,ar.record_id,ar.slot)=(v.organization,v.record_id,v.slot)
 LEFT JOIN ingestion_receipts rc ON rc.organization=v.organization AND rc.record_id=v.record_id AND rc.acceptance_order=v.acceptance_order` + versionJSONJoinsSQL + `
 WHERE true`

// CanonicalVersions reads the canonical content metadata of many Versions in
// one query, in no particular order. A Version that is absent or not visible
// is omitted. TextBlob, Availability, Processing and Diagnostics stay zero:
// callers needing them read Version.
func (s VersionStore) CanonicalVersions(ctx context.Context, org string, versionIDs []string) ([]content.StoredVersion, error) {
	ids := slices.Clone(versionIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) == 0 {
		return nil, nil
	}
	args := []any{org, ids}
	acl := visibilityPredicate(ctx, &args, "r")
	rows, err := s.Pool.Query(ctx, canonicalVersionsSQL+acl, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]content.StoredVersion, 0, len(ids))
	for rows.Next() {
		var row storedVersionRow
		v := &row.v
		targets := []any{&v.RecordID, &v.ID, &v.CorpusID, &v.ManifestBlob.Key, &v.ManifestBlob.SHA256, &v.ManifestBlob.Size}
		if err = rows.Scan(appendVersionMetadataTargets(targets, v, &row.metadata)...); err != nil {
			return nil, err
		}
		decoded, err := row.decode()
		if err != nil {
			return nil, err
		}
		out = append(out, decoded)
	}
	return out, rows.Err()
}

// diagnosticSources holds the stored facts a Version's diagnostics derive
// from: its failed evaluation diagnostics in plugin and creation order, its
// enrichment and quarantine reasons, and its recorded normalization, if any.
type diagnosticSources struct {
	evaluations                  [][]byte
	enrichmentReason, quarantine []byte
	normalization                *content.Normalized
}

// diagnostics maps the sources to a Version's diagnostics, in order: failed
// evaluations, the reason enrichment stopped with, the quarantine reason (or
// its code alone), then a normalization's diagnostics unless it failed.
func (d diagnosticSources) diagnostics(quarantined, enrichmentStopped bool, code string) ([]content.Diagnostic, error) {
	out := []content.Diagnostic{}
	for _, raw := range d.evaluations {
		var diagnostic content.Diagnostic
		if err := json.Unmarshal(raw, &diagnostic); err != nil {
			return nil, err
		}
		out = append(out, diagnostic)
	}
	if enrichmentStopped && len(d.enrichmentReason) > 0 {
		var reason content.Diagnostic
		if err := json.Unmarshal(d.enrichmentReason, &reason); err != nil {
			return nil, err
		}
		out = append(out, reason)
	}
	if quarantined {
		reason := content.Diagnostic{Code: code, Message: "Processing could not complete safely; the Version is withheld from search."}
		if len(d.quarantine) > 0 {
			if err := json.Unmarshal(d.quarantine, &reason); err != nil {
				return nil, err
			}
		}
		if reason.Code != "" {
			out = append(out, reason)
		}
	}
	if d.normalization == nil || d.normalization.Failed() {
		return out, nil
	}
	return append(out, d.normalization.Diagnostics()...), nil
}

// enrichmentBlocked reports a searchable Version whose enrichment stopped.
func enrichmentBlocked(p content.Processing) bool {
	return p.State == "blocked" && p.Phase == "enrichment"
}

func (s VersionStore) VersionStatus(ctx context.Context, org, id string) (content.Availability, content.Processing, string, error) {
	var row versionStatusRow
	err := s.Pool.QueryRow(ctx, `SELECT v.baseline_ready,v.quarantined,`+recordGoneSQL+`,coalesce(r.current_version_id=v.id,false),v.processing,v.error_code FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id) WHERE v.organization=$1 AND v.id=$2`, org, id).Scan(&row.baseline, &row.quarantined, &row.withdrawn, &row.current, &row.processing, &row.errorCode)
	if err == nil && row.enriching() {
		err = s.Pool.QueryRow(ctx, `SELECT enrichment_state,enrichment_error FROM record_versions WHERE organization=$1 AND id=$2`, org, id).Scan(&row.enrichmentState, &row.enrichmentError)
		if err == nil && row.awaitingRebuild() {
			err = s.Pool.QueryRow(ctx, `SELECT `+servedVectorsCompleteSQL+` FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id) WHERE v.organization=$1 AND v.id=$2`, org, id).Scan(&row.servedComplete)
		}
	}
	a, p, code := row.status()
	return a, p, code, err
}

// versionStatusRow holds the stored facts a Version's availability and
// processing derive from. Enrichment facts are read only when enriching
// reports them relevant, and servedComplete only when awaitingRebuild does.
type versionStatusRow struct {
	baseline, quarantined, withdrawn, current bool
	processing, errorCode                     string
	enrichmentState, enrichmentError          string
	servedComplete                            bool
}

// enriching reports a Version past its baseline whose processing state is
// its enrichment's.
func (r versionStatusRow) enriching() bool { return r.baseline && !r.quarantined }

// awaitingRebuild reports enrichment blocked until a rebuild, which the
// served segmentation's complete primary vectors already satisfy.
func (r versionStatusRow) awaitingRebuild() bool {
	return r.enrichmentState == "blocked" && r.enrichmentError == content.CodeRebuildRequired
}

// status maps the row to the Version's availability, processing and the
// error code of its processing state.
func (r versionStatusRow) status() (content.Availability, content.Processing, string) {
	var a content.Availability
	var p content.Processing
	a.State = "materialized"
	if r.processing == "running" || r.processing == "retrying" {
		a.State = "building_baseline"
	}
	if r.baseline {
		a.State = "retrieval_ready"
	}
	if r.quarantined {
		a.State = "quarantined"
	}
	a.Current = r.current && !r.withdrawn && !r.quarantined
	a.Searchable = r.baseline && a.Current
	if r.enriching() {
		code := r.enrichmentError
		p.State = r.enrichmentState
		if r.awaitingRebuild() && r.servedComplete {
			p.State, code = "idle", ""
		}
		if p.State != "idle" {
			p.Phase = "enrichment"
		}
		return a, p, code
	}
	p.State = r.processing
	if p.State != "idle" {
		p.Phase = "baseline"
	}
	return a, p, r.errorCode
}
