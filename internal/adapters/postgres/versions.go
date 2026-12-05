package postgres

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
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
	var row storedVersionRow
	args := []any{org, recordID, id}
	acl := visibilityPredicate(ctx, &args, "r")
	err := s.Pool.QueryRow(ctx, `SELECT `+storedVersionSQL+` FROM record_versions v`+storedVersionJoinsSQL+` WHERE v.organization=$1 AND v.record_id=$2 AND v.id=$3`+acl, args...).Scan(row.targets()...)
	v := row.v
	if err == nil {
		v, err = row.decode()
	}
	var code string
	if err == nil {
		v.Availability, v.Processing, code, err = s.VersionStatus(ctx, org, id)
	}
	if err == nil {
		v.Diagnostics, err = s.versionDiagnostics(ctx, org, id, v.Availability.State == "quarantined", enrichmentBlocked(v.Processing), code)
	}
	return v, notFound(err)
}

// versionsByIDSQL reads, in one statement, what Version reads for many
// Versions of one Organization ($1), named by Record ($2) and Version ($3)
// pairs: the canonical columns, then every status and diagnostic column of
// the Version itself. The served-vector probe runs only for a Version whose
// enrichment awaits a rebuild ($4), as VersionStatus runs it.
var versionsByIDSQL = `SELECT ` + storedVersionSQL + `,
 v.baseline_ready,v.quarantined,` + recordGoneSQL + `,coalesce(r.current_version_id=v.id,false),v.processing,v.error_code,
 v.enrichment_state,v.enrichment_error,
 CASE WHEN v.baseline_ready AND NOT v.quarantined AND v.enrichment_state='blocked' AND v.enrichment_error=$4 THEN ` + servedVectorsCompleteSQL + ` ELSE false END,
 v.enrichment_reason,v.quarantine
 FROM (SELECT DISTINCT * FROM unnest($2::text[],$3::text[]) AS x(record_id,id)) x
 JOIN record_versions v ON v.organization=$1 AND v.record_id=x.record_id AND v.id=x.id` + storedVersionJoinsSQL + `
 WHERE true`

// versionDiagnosticsByIDSQL and versionNormalizationsByIDSQL read the
// diagnostic sources versionDiagnostics reads, for many Versions ($2) of one
// Organization ($1) at once.
const versionDiagnosticsByIDSQL = `SELECT version_id,diagnostic FROM ingestion_evaluations WHERE organization=$1 AND version_id=ANY($2::text[]) AND state='failed' AND diagnostic IS NOT NULL ORDER BY version_id,plugin_id,created_at`

const versionNormalizationsByIDSQL = `SELECT version_id,` + normalizationMetadataColumns + `, '{}'::jsonb, '', '', 0, NULL::jsonb FROM normalizations WHERE organization=$1 AND version_id=ANY($2::text[])`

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

// VersionsByID reads many Versions of one Organization, each exactly as
// Version reads it, in two round trips whatever their number: one statement
// for their canonical and status columns, then one pipelined batch for their
// evaluation diagnostics and normalizations. A Version that is absent, not of
// its named Record, or not visible is omitted; one whose stored JSON does not
// decode fails alone, with the error Version fails with.
func (s VersionStore) VersionsByID(ctx context.Context, org string, refs []content.VersionRef) (map[content.VersionRef]content.VersionRead, error) {
	out := make(map[content.VersionRef]content.VersionRead, len(refs))
	if len(refs) == 0 {
		return out, nil
	}
	recordIDs, ids := make([]string, len(refs)), make([]string, len(refs))
	for i, ref := range refs {
		recordIDs[i], ids[i] = ref.RecordID, ref.ID
	}
	args := []any{org, recordIDs, ids, content.CodeRebuildRequired}
	acl := visibilityPredicate(ctx, &args, "r")
	found, err := s.scanVersionsByID(ctx, versionsByIDSQL+acl, args)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return out, nil
	}
	// A Version ID names one Version of an Organization; its diagnostic
	// sources are keyed by it alone, as versionDiagnostics reads them. Like
	// Version's single-row read, the first row of a Version wins.
	byID := make(map[string]*batchedVersion, len(found))
	foundIDs := make([]string, 0, len(found))
	unique := found[:0]
	for _, f := range found {
		if byID[f.ref.ID] != nil {
			continue
		}
		byID[f.ref.ID] = f
		unique = append(unique, f)
		// An undecodable Version fails alone: its diagnostics are not read.
		if f.err == nil {
			foundIDs = append(foundIDs, f.ref.ID)
		}
	}
	found = unique
	batch := &pgx.Batch{}
	batch.Queue(versionDiagnosticsByIDSQL, org, foundIDs).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var id string
			var raw []byte
			if err := rows.Scan(&id, &raw); err != nil {
				return err
			}
			if f := byID[id]; f != nil {
				f.sources.evaluations = append(f.sources.evaluations, raw)
			}
		}
		return rows.Err()
	})
	normalizations := NormalizationStore{Pool: s.Pool}
	batch.Queue(versionNormalizationsByIDSQL, org, foundIDs).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var id string
			n, err := normalizations.scanNormalization(ctx, keyedRow{rows, &id})
			if err != nil {
				return err
			}
			if f := byID[id]; f != nil {
				f.sources.normalization = &n
			}
		}
		return rows.Err()
	})
	if len(foundIDs) > 0 {
		if err = s.Pool.SendBatch(ctx, batch).Close(); err != nil {
			return nil, err
		}
	}
	for _, f := range found {
		if f.err != nil {
			out[f.ref] = content.VersionRead{Err: f.err}
			continue
		}
		v := f.v
		var code string
		v.Availability, v.Processing, code = f.status.status()
		if v.Diagnostics, err = f.sources.diagnostics(v.Availability.State == "quarantined", enrichmentBlocked(v.Processing), code); err != nil {
			out[f.ref] = content.VersionRead{Err: err}
			continue
		}
		out[f.ref] = content.VersionRead{Version: v}
	}
	return out, nil
}

// scanVersionsByID runs a versionsByIDSQL statement and scans its rows.
func (s VersionStore) scanVersionsByID(ctx context.Context, sql string, args []any) ([]*batchedVersion, error) {
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*batchedVersion
	for rows.Next() {
		f := &batchedVersion{}
		var row storedVersionRow
		st := &f.status
		if err = rows.Scan(append(row.targets(), &st.baseline, &st.quarantined, &st.withdrawn, &st.current, &st.processing, &st.errorCode, &st.enrichmentState, &st.enrichmentError, &st.servedComplete, &f.sources.enrichmentReason, &f.sources.quarantine)...); err != nil {
			return nil, err
		}
		f.ref = content.VersionRef{RecordID: row.v.RecordID, ID: row.v.ID}
		f.v, f.err = row.decode()
		out = append(out, f)
	}
	return out, rows.Err()
}

// keyedRow scans a row whose first column is a key into key, and the rest
// into the targets a single-row scanner passes.
type keyedRow struct {
	rows pgx.Rows
	key  *string
}

func (r keyedRow) Scan(dest ...any) error {
	return r.rows.Scan(append([]any{r.key}, dest...)...)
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

// versionDiagnostics explains a Version: its structured quarantine reason
// (or, for quarantines that predate it, its code) or the reason its
// enrichment stopped with, then the failure a normalizer fallback records and
// a recorded normalizer conflict.
func (s VersionStore) versionDiagnostics(ctx context.Context, org, id string, quarantined, enrichmentStopped bool, code string) ([]content.Diagnostic, error) {
	var src diagnosticSources
	rows, err := s.Pool.Query(ctx, `SELECT diagnostic FROM ingestion_evaluations WHERE organization=$1 AND version_id=$2 AND state='failed' AND diagnostic IS NOT NULL ORDER BY plugin_id,created_at`, org, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, err
		}
		src.evaluations = append(src.evaluations, raw)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if enrichmentStopped {
		if err := s.Pool.QueryRow(ctx, `SELECT enrichment_reason FROM record_versions WHERE organization=$1 AND id=$2`, org, id).Scan(&src.enrichmentReason); err != nil {
			return nil, err
		}
	}
	if quarantined {
		if err := s.Pool.QueryRow(ctx, `SELECT quarantine FROM record_versions WHERE organization=$1 AND id=$2`, org, id).Scan(&src.quarantine); err != nil {
			return nil, err
		}
	}
	n, found, err := (NormalizationStore{Pool: s.Pool}).diagnosticNormalization(ctx, org, id)
	if err != nil {
		out, derr := src.diagnostics(quarantined, enrichmentStopped, code)
		if derr != nil {
			return nil, derr
		}
		return out, err
	}
	if found {
		src.normalization = &n
	}
	return src.diagnostics(quarantined, enrichmentStopped, code)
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
