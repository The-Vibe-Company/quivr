package postgres

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// Compaction replaces the inline extensions with '{}' when it records
// extensions_blob_id, so only an uncompacted, non-empty value is de-TOASTed.
const inlineExtensionsSQL = `v.extensions_blob_id IS NULL AND v.extensions<>'{}'::jsonb`

// A compacted Version may keep {"quivr.metadata": node} inline (see
// versionMetadataStub). It is made only when the offloaded object has no
// transcript, so the stub alone settles common metadata and rules a
// transcript out. The full object stays authoritative for every other read.
const inlineStubSQL = `(v.extensions_blob_id IS NOT NULL AND v.extensions ? 'quivr.metadata')`

const inlineTranscriptSQL = `CASE WHEN ` + inlineExtensionsSQL + ` THEN v.extensions->'audio-transcribe.transcript'->'data' END`

// A publication without Blob Parts stamps has_image_parts=false with
// image_parts_materialized_at=materialized_at. Republishing media advances
// materialized_at, which invalidates the flag. An audio-only publication also
// stores false, so the flag alone never rules out an audio Part.
const noImagePartsSQL = `coalesce(v.has_image_parts IS FALSE AND v.image_parts_materialized_at=v.materialized_at,false)`

// Hydration reaches each requested segment, Version and Record by a bounded
// composite-key seek. Empty statistics otherwise let the planner choose an
// Organization-only prefix of an unrelated index and filter every row for
// every candidate. OFFSET 0 on an equality lookup alone does not prevent it.
// Ordering and LIMIT preserve the full key seek; outer equality rejects the
// next row when the key is absent. The same serving predicates fence the
// initial metadata lookup and the post-blob-read recheck.
// Resolve routing overlays once per distinct requested generation, rather than
// repeating their control-table probes for every hit and embedding lookup.
// Each hit's rollback gap and accepted revision are sought once in located
// (resolvedRoutingSQL) and read by both the serving decision and the response.
func hydrationLookupsSQL(response, hot bool) string {
	segmentFields, innerSegmentFields, outerVersionFields, innerVersionFields, generationFields, leadArg, leadField := "", "", "", "", "", "", ""
	recordKey := ""
	if response {
		segmentFields = ",sg.part_key,sg.start_offset,sg.end_offset,sg.text_sha256,sg.derivation"
		innerSegmentFields = segmentFields
		outerVersionFields = ",v.manifest_blob_id,v.common_metadata,v.needs_extensions_blob,v.extensions_blob_id,v.extensions_stub,v.transcript,v.no_image_parts"
		innerVersionFields = `,v.manifest_blob_id,CASE WHEN ` + inlineExtensionsSQL + ` THEN v.extensions->'quivr.metadata'->'data' END AS common_metadata,
		    (c.display_metadata_missing OR c.display_version_id<>v.id) AS needs_extensions_blob,
		    v.extensions_blob_id,` + inlineStubSQL + ` AS extensions_stub,` + inlineTranscriptSQL + ` AS transcript,` + noImagePartsSQL + ` AS no_image_parts`
		generationFields = ",g.spaces,g.space_id," + servedSpacesSQL + " AS served_spaces"
	}
	if response || hot {
		leadArg, leadField = ",$8::boolean[],$9::boolean[]", ",include_lead,display_metadata_missing"
		recordKey = ",r.record_key"
	}
	if response {
		leadArg += ",$10::text[]"
		leadField += ",display_version_id"
	}
	if hot {
		outerVersionFields = ",v.common_metadata,v.needs_extensions_blob,v.extensions_blob_id,v.extensions_stub,v.transcript,v.no_image_parts"
		innerVersionFields = `,CASE WHEN c.display_metadata_missing AND v.extensions ? 'quivr.metadata' THEN v.extensions->'quivr.metadata'->'data' END AS common_metadata,
		    c.display_metadata_missing AND v.extensions_blob_id IS NOT NULL AND NOT (v.extensions ? 'quivr.metadata') AS needs_extensions_blob,
		    v.extensions_blob_id,` + inlineStubSQL + ` AS extensions_stub,` + inlineTranscriptSQL + ` AS transcript,` + noImagePartsSQL + ` AS no_image_parts`
		segmentFields = ",sg.part_key,sg.start_offset,sg.end_offset,sg.text_sha256,sg.ordinal,sg.source_ranges,sg.source_ranges_json,sg.source_separator,sg.simple_text,sg.image_region,sg.temporal,sg.modality"
		innerSegmentFields = `,sg.part_key,sg.start_offset,sg.end_offset,sg.text_sha256,
		    coalesce((sg.derivation->>'ordinal')::int,0) AS ordinal,
		    CASE WHEN jsonb_typeof(sg.derivation->'source_ranges')='array' THEN jsonb_array_length(sg.derivation->'source_ranges') ELSE 0 END AS source_ranges,
		    CASE WHEN jsonb_typeof(sg.derivation->'source_ranges')='array' AND jsonb_array_length(sg.derivation->'source_ranges')>1 THEN sg.derivation->'source_ranges' END AS source_ranges_json,
		    coalesce(sg.derivation->>'source_separator','') AS source_separator,
		    sg.end_offset>sg.start_offset AND sg.derivation->'region' IS NULL AS simple_text,
		    CASE WHEN sg.start_offset=0 AND sg.end_offset=0 AND sg.derivation->'temporal' IS NULL THEN sg.derivation->'region' END AS image_region,
		    sg.derivation->'temporal' AS temporal,coalesce(sg.derivation->>'modality','') AS modality`
		generationFields = ",g.space_id," + servedSpacesSQL + " AS served_spaces"
	}
	routingFields, routingJoins := resolvedRoutingSQL(response || hot)
	seek := func(key, target string) string {
		if hot {
			return "(" + key + ")=(" + target + ") OFFSET 0"
		}
		return "(" + key + ")>=(" + target + ") ORDER BY " + key + " LIMIT 1"
	}
	return `WITH candidates AS MATERIALIZED (
 SELECT * FROM unnest($1::text[],$2::text[],$3::text[],$4::text[],$5::text[]` + leadArg + `) WITH ORDINALITY AS c(organization,segment_id,generation_id,evaluation_plugin,evaluation_space` + leadField + `,n)
), generations AS MATERIALIZED (
 SELECT g.id,g.coverage_routed,g.ingestion_routing` + generationFields + `
 FROM (SELECT DISTINCT generation_id FROM candidates) requested
 JOIN ` + effectiveGenerationsSQL + ` g ON g.id=requested.generation_id
), ` + gapsSQL + `, located AS MATERIALIZED (
 SELECT c.*,sg.version_id,sg.segmentation_id` + segmentFields + `,
 v.record_id,v.slot,v.baseline_ready,v.quarantined` + outerVersionFields + `,r.corpus_id,r.current_version_id,r.withdrawn,r.record_acl,r.namespace` + recordKey + routingFields + `
FROM candidates c JOIN generations g ON g.id=c.generation_id LEFT JOIN gaps ON true
JOIN LATERAL (SELECT sg.organization,sg.id,sg.version_id,sg.segmentation_id` + innerSegmentFields + `
 FROM segments sg WHERE ` + seek("sg.organization,sg.id", "c.organization,c.segment_id") + `) sg ON (sg.organization,sg.id)=(c.organization,c.segment_id)
JOIN LATERAL (SELECT v.organization,v.id,v.record_id,v.slot,v.baseline_ready,v.quarantined` + innerVersionFields + ` FROM record_versions v
 WHERE ` + seek("v.organization,v.id", "c.organization,sg.version_id") + `) v ON (v.organization,v.id)=(c.organization,sg.version_id)
JOIN LATERAL (SELECT r.organization,r.id,r.corpus_id,r.current_version_id,r.withdrawn,r.record_acl,r.namespace` + recordKey + ` FROM records r
 WHERE ` + seek("r.organization,r.id", "c.organization,v.record_id") + `) r ON (r.organization,r.id)=(c.organization,v.record_id)` + routingJoins + `
), routes AS MATERIALIZED (
 SELECT requested.organization,requested.corpus_id,cp.archived,
 ` + routedGenerationSQL("requested.organization", "requested.corpus_id") + ` AS generation_id
 FROM (SELECT DISTINCT organization,corpus_id FROM located WHERE $6::boolean OR corpus_id=ANY($7::text[])) requested
 JOIN LATERAL (SELECT cp.organization,cp.id,cp.archived FROM corpora cp
 WHERE (cp.organization,cp.id)>=(requested.organization,requested.corpus_id)
 ORDER BY cp.organization,cp.id LIMIT 1) cp ON (cp.organization,cp.id)=(requested.organization,requested.corpus_id)
)
`
}

var hydrationCandidatesSQL = `
FROM located c JOIN generations g ON g.id=c.generation_id
JOIN routes route ON (route.organization,route.corpus_id)=(c.organization,c.corpus_id)
CROSS JOIN LATERAL (SELECT c.organization,c.segment_id AS id,c.version_id,c.segmentation_id) sg
CROSS JOIN LATERAL (SELECT c.organization,c.version_id AS id,c.record_id,c.slot,c.baseline_ready,c.quarantined) v
CROSS JOIN LATERAL (SELECT c.organization,c.record_id AS id,c.corpus_id,c.current_version_id,c.withdrawn) r
CROSS JOIN LATERAL (SELECT pc.organization,pc.version_id,pc.plugin_id FROM projection_coverage pc WHERE pc.organization=c.organization AND pc.version_id=sg.version_id AND pc.generation_id=c.generation_id AND pc.segmentation_id=sg.segmentation_id AND ((c.evaluation_plugin='' AND ` + resolvedServingSQL("pc", "g", "c") + `) OR (c.evaluation_plugin<>'' AND pc.plugin_id=c.evaluation_plugin)) OFFSET 0) pc
`

func hydrationArgs(scope corpus.Scope, cs []content.Candidate) []any {
	orgs, segments, generations, evaluations, spaces := make([]string, len(cs)), make([]string, len(cs)), make([]string, len(cs)), make([]string, len(cs)), make([]string, len(cs))
	for i, c := range cs {
		orgs[i], segments[i], generations[i], evaluations[i], spaces[i] = scope.Organization, c.SegmentID, c.GenerationID, c.EvaluationPlugin, c.EvaluationSpace
	}
	allCorpora := scope.AllCorpora()
	corpora := scope.Corpora
	if allCorpora || corpora == nil {
		corpora = []string{}
	}
	return []any{orgs, segments, generations, evaluations, spaces, allCorpora, corpora}
}

// hydrationVisibility applies the canonical access predicate to the Record
// fields from the lookup in located, avoiding a second seek for the same row.
// Only response lookups bind the per-candidate lead and display requests.
func hydrationVisibility(ctx context.Context, scope corpus.Scope, cs []content.Candidate, response, hot bool) (string, []any) {
	args := hydrationArgs(scope, cs)
	if response || hot {
		include := make([]bool, len(cs))
		missing := make([]bool, len(cs))
		var versions []string
		if response {
			versions = make([]string, len(cs))
		}
		for i, c := range cs {
			include[i] = c.IncludeLead
			d := c.DisplayPayload
			if hot {
				missing[i] = (d == nil && c.Text != "") || (d != nil && (d.Compact || d.Region != nil) && len(d.CommonMetadata) == 0)
			} else {
				missing[i] = d == nil || len(commonMetadataObject(d.CommonMetadata)) == 0 ||
					(c.VersionID != "" && d.VersionID != "" && c.VersionID != d.VersionID)
				if !missing[i] {
					versions[i] = cmp.Or(c.VersionID, d.VersionID)
				}
			}
		}
		args = append(args, include, missing)
		if response {
			args = append(args, versions)
		}
	}
	acl := visibilityPredicate(ctx, &args, "c")
	return acl, args
}

var hydrationFenceSQL = `
WHERE c.generation_id=route.generation_id AND r.current_version_id=v.id AND ` + eligibleVersionSQL + ` AND NOT route.archived AND ($6::boolean OR r.corpus_id=ANY($7::text[]))`

var recheckSQL = hydrationLookupsSQL(false, false) + `SELECT c.n,r.corpus_id,c.version_id ` + hydrationCandidatesSQL + hydrationFenceSQL

// hydrateSourcesSQL resolves packed segment source_ranges in the same round-trip
// as hydrateSQL, only for eligible authorized candidates whose derivation carries
// a source_ranges array and is not coalesced into a single legacy Manifest read.
// Ranges on the segment's primary part reuse the already joined blob; other
// parts use bounded composite-key seeks.
var hydrateSourcesSQL = `CASE WHEN jsonb_typeof(c.derivation->'source_ranges')='array' AND (p.pack_offset IS NOT NULL OR jsonb_array_length(CASE WHEN jsonb_typeof(c.derivation->'source_ranges')='array' THEN c.derivation->'source_ranges' ELSE '[]'::jsonb END)<=1 OR mb.blob_id IS NULL) THEN (
 SELECT coalesce(jsonb_agg(jsonb_build_object(
  'part_key',sr.part_key,
  'start',sr.start_offset,
  'end',sr.end_offset,
  'key',CASE WHEN sr.part_key=c.part_key THEN b.object_key ELSE sb.object_key END,
  'sha256',CASE WHEN sr.part_key=c.part_key THEN b.sha256 ELSE sb.sha256 END,
  'size',CASE WHEN sr.part_key=c.part_key THEN b.byte_length ELSE sb.byte_length END,
  'pack_offset',CASE WHEN sr.part_key=c.part_key THEN p.pack_offset ELSE sp.pack_offset END,
  'pack_length',CASE WHEN sr.part_key=c.part_key THEN p.pack_length ELSE sp.pack_length END
 ) ORDER BY sr.ordinality),'[]'::jsonb)
 FROM jsonb_array_elements(c.derivation->'source_ranges') WITH ORDINALITY AS item(value,ordinality)
 CROSS JOIN LATERAL (SELECT item.value->>'part_key' AS part_key,(item.value->>'start')::integer AS start_offset,(item.value->>'end')::integer AS end_offset,item.ordinality) sr
 LEFT JOIN LATERAL (SELECT vp.organization,vp.version_id,vp.part_key,vp.blob_id,vp.pack_offset,vp.pack_length FROM version_parts vp
  WHERE sr.part_key<>c.part_key AND (vp.organization,vp.version_id,vp.part_key)>=(c.organization,c.version_id,sr.part_key)
  ORDER BY vp.organization,vp.version_id,vp.part_key LIMIT 1) sp ON (sp.organization,sp.version_id,sp.part_key)=(c.organization,c.version_id,sr.part_key)
 LEFT JOIN LATERAL (SELECT cb.organization,cb.blob_id,cb.object_key,cb.sha256,cb.byte_length FROM content_blobs cb
  WHERE sr.part_key<>c.part_key AND sp.blob_id IS NOT NULL AND (cb.organization,cb.blob_id)>=(c.organization,sp.blob_id)
  ORDER BY cb.organization,cb.blob_id LIMIT 1) sb ON (sb.organization,sb.blob_id)=(c.organization,sp.blob_id)
 WHERE (sr.part_key=c.part_key AND b.blob_id IS NOT NULL) OR sb.blob_id IS NOT NULL
) END`

// hydrateRowFieldsSQL lists the columns of a hit or lead row of hydrateSQL.
const hydrateRowFieldsSQL = `organization,version_id,segmentation_id,generation_id,evaluation_plugin,record_id,corpus_id,namespace,record_key,accepted_at,manifest_blob_id,common_metadata,needs_extensions_blob,extensions_blob_id,extensions_stub,source_media_type,title,transcript,no_image_parts`

// For pre-expansion writes, sort only the requested segmentation's segments
// to retain the lowest-ordinal, then lowest-ID ordering of the old lead index.
// COALESCE skips that scan when the header already names its lead. Check
// membership after the point lookup so it cannot drive the segment scan.
const leadSegmentLookupSQL = `JOIN LATERAL (
 SELECT sg.id,sg.part_key,sg.start_offset,sg.end_offset,sg.text_sha256,sg.derivation
 FROM segmentations seg
 JOIN LATERAL (
  SELECT sg.id,sg.part_key,sg.start_offset,sg.end_offset,sg.text_sha256,sg.derivation,sg.segmentation_id,sg.version_id
  FROM segments sg WHERE sg.organization=seg.organization AND sg.id=coalesce(seg.lead_segment_id,(
   SELECT legacy.id FROM segments legacy
   WHERE legacy.organization=seg.organization AND legacy.segmentation_id=seg.id AND legacy.version_id=seg.version_id
     AND legacy.derivation->'region' IS NULL
   ORDER BY coalesce((legacy.derivation->>'ordinal')::integer,0),legacy.id LIMIT 1
  ))
  LIMIT 1
 ) sg ON sg.segmentation_id=seg.id AND sg.version_id=seg.version_id
 WHERE seg.organization=req.organization AND seg.id=req.segmentation_id AND seg.version_id=req.version_id
 LIMIT 1
) lead ON true`

// hydrateSQL returns the single-statement hydration of a batch for the
// caller's access predicate acl (hydrationVisibility). hits are the candidates
// that pass every serving, currentness and access fence. Hits that asked for
// their lead ($8) with a positive ordinal add their segmentation's opening
// text segment as a lead row: one seek and one row per segmentation, serving
// every hit of it (a hit that is its own lead has no other one). A lead shares
// its hits' Version, Record and coverage, so it reuses their fences instead
// of hydrating as a candidate of its own. Blob, Manifest and
// packed-source metadata resolve the same way for hits and leads; segment
// counts and embedding coverage only for hits.
func hydrateSQL(acl string) string { return hydrateHeadSQL + acl + hydrateTailSQL }

var hydrateLookupSQL = hydrationLookupsSQL(true, false)
var hydrateHeadSQL = hydrateLookupSQL + ", hits AS MATERIALIZED (" + hydrateEligibleSQL

var hydrateEligibleSQL = `
 SELECT c.*,CASE WHEN c.evaluation_plugin='' THEN ` + resolvedVectorSpaceSQL("pc", "g", "c") + ` ELSE c.evaluation_space END AS embedding_space` + hydrationCandidatesSQL + hydrationFenceSQL

// hydrateNoMediaSQL skips the version_blob_parts seek for a hit whose Version
// has a current no-image flag and no audio evidence: no inline or compacted
// transcript, no temporal or audio anchor, and no audio or video source MIME
// type. A transcript or audio anchor can name an audio Part on a text
// passage, so any of them keeps the seek. A compacted Version with an inline
// stub has no transcript by construction, so it does not keep the seek.
const hydrateNoMediaSQL = `c.no_image_parts AND c.transcript IS NULL AND (c.extensions_blob_id IS NULL OR c.extensions_stub)
 AND c.temporal IS NULL AND c.modality<>'audio' AND lower(coalesce(c.source_media_type,'')) NOT LIKE 'audio/%'
 AND lower(coalesce(c.source_media_type,'')) NOT LIKE 'video/%'`

// With stale statistics, filtering on Version and sorting by Part preference
// in the same query lets PostgreSQL scan the Organization's blob-ID index for
// each hit. Seek the Version prefix first, rejecting the next key on a miss,
// then read that Version's Parts and select the preferred media Part. Keep image priority for legacy hits.
const hydrateMediaPartSQL = `SELECT bp.part_key,bp.media_type,bp.blob_id,bp.width,bp.height,
 CASE WHEN lower(bp.media_type) LIKE 'audio/%' THEN 'audio' ELSE 'image' END AS modality,
 CASE WHEN (c.extensions_blob_id IS NOT NULL OR c.transcript IS NOT NULL OR c.temporal IS NOT NULL) AND c.start_offset<c.end_offset THEN
  first_value(CASE WHEN lower(bp.media_type) LIKE 'audio/%' THEN
   jsonb_build_object('PartKey',bp.part_key,'MediaType',bp.media_type,'BlobID',bp.blob_id,'Modality','audio') END)
  OVER (ORDER BY lower(bp.media_type) NOT LIKE 'audio/%',bp.part_key<>c.part_key,bp.role<>'source',bp.part_key)
 END AS transcript_audio
 FROM (SELECT bp.organization,bp.version_id FROM version_blob_parts bp
  WHERE (bp.organization,bp.version_id)>=(c.organization,c.version_id)
  ORDER BY bp.organization,bp.version_id LIMIT 1) present
 CROSS JOIN LATERAL (SELECT bp.part_key,bp.media_type,bp.blob_id,bp.width,bp.height,bp.role FROM version_blob_parts bp
  WHERE (bp.organization,bp.version_id)>=(present.organization,present.version_id)
  ORDER BY bp.organization,bp.version_id FETCH FIRST 1 ROW WITH TIES) bp
 WHERE (present.organization,present.version_id)=(c.organization,c.version_id) AND (lower(bp.media_type) LIKE 'image/%' OR lower(bp.media_type) LIKE 'audio/%')
 ORDER BY bp.part_key<>c.part_key,
 (lower(bp.media_type) LIKE 'audio/%')<>(c.modality='audio'),
 lower(bp.media_type) LIKE 'audio/%' AND bp.role<>'source',bp.part_key LIMIT 1`

const hydrateMediaFieldsSQL = `coalesce(bp.part_key,''),coalesce(bp.media_type,''),coalesce(bp.blob_id,''),coalesce(bp.width,0),coalesce(bp.height,0),coalesce(bp.thumbnail_object_key,''),CASE WHEN bp.modality='audio' THEN 'audio' ELSE '' END`

// A transcript can identify a text passage as belonging to the
// audio Part even when an image is the Version's default media.
const hydrateTranscriptAudioSQL = `CASE WHEN bp.modality='image' THEN bp.transcript_audio END`

const hydrateThumbnailSQL = `LEFT JOIN LATERAL (SELECT td.organization,td.version_id,td.part_key,td.kind,td.variant,td.object_key FROM version_derivatives td
 WHERE bp.modality='image' AND (td.organization,td.version_id,td.part_key,td.kind,td.variant)>=(c.organization,c.version_id,bp.part_key,'` + content.DerivativeImageRendition + `','` + content.VariantThumbnail + `')
 ORDER BY td.organization,td.version_id,td.part_key,td.kind,td.variant LIMIT 1) td ON (td.organization,td.version_id,td.part_key,td.kind,td.variant)=(c.organization,c.version_id,bp.part_key,'` + content.DerivativeImageRendition + `','` + content.VariantThumbnail + `')`

// Keep the media check above the Part ranking and thumbnail lookup.
// Inside the Part seek, it leaves both sorts and WindowAgg running for
// text-only hits. OFFSET 0 keeps PostgreSQL from flattening this lookup.
const hydrateMediaSQL = `LEFT JOIN LATERAL (
 SELECT bp.*,td.object_key AS thumbnail_object_key FROM (` + hydrateMediaPartSQL + `) bp
 ` + hydrateThumbnailSQL + `
 WHERE NOT c.lead AND NOT (` + hydrateNoMediaSQL + `) OFFSET 0
) bp ON true`

const hydrateEmbeddingSQL = `LEFT JOIN LATERAL (SELECT encode(ce.artifact_sha256,'hex') AS id,c.embedding_space AS space_id
 FROM (SELECT k.organization_id,k.id,k.segment_id FROM storage_segments k
  WHERE NOT c.lead AND so.id IS NOT NULL AND sp.id IS NOT NULL AND (k.organization_id,k.segment_id)>=(so.id,c.segment_id)
  ORDER BY k.organization_id,k.segment_id LIMIT 1) k
 JOIN LATERAL (SELECT ce.organization_id,ce.segment_id,ce.space_id,ce.file_id,ce.ordinal,ce.artifact_sha256 FROM compact_embeddings ce
  WHERE (ce.organization_id,ce.segment_id,ce.space_id)>=(k.organization_id,k.id,sp.id)
  ORDER BY ce.organization_id,ce.segment_id,ce.space_id LIMIT 1) ce
  ON (ce.organization_id,ce.segment_id,ce.space_id)=(k.organization_id,k.id,sp.id)
 JOIN LATERAL (SELECT cc.organization_id,cc.file_id,cc.generation_id,cc.covered FROM compact_embedding_coverage cc
  WHERE (cc.organization_id,cc.file_id,cc.generation_id)>=(ce.organization_id,ce.file_id,c.generation_id)
  ORDER BY cc.organization_id,cc.file_id,cc.generation_id LIMIT 1) cc
  ON (cc.organization_id,cc.file_id,cc.generation_id)=(ce.organization_id,ce.file_id,c.generation_id)
 WHERE (k.organization_id,k.segment_id)=(so.id,c.segment_id) AND get_bit(cc.covered,ce.ordinal)=1) e ON true`

var hydrateTailSQL = hydrateRowsSQL("hits") + ")\n" + hydrateResultSQL

// hydrateRowsSQL reads hit rows from hits and lead requests from leadHits.
func hydrateRowsSQL(leadHits string) string {
	return `
), storage_orgs AS MATERIALIZED (
 SELECT o.organization,o.id FROM storage_organizations o
 WHERE o.organization IN (SELECT DISTINCT organization FROM hits WHERE embedding_space IS NOT NULL AND embedding_space<>'')
), storage_space_ids AS MATERIALIZED (
 SELECT sp.space_id,sp.id FROM storage_spaces sp
 WHERE sp.space_id IN (SELECT DISTINCT embedding_space FROM hits WHERE embedding_space IS NOT NULL AND embedding_space<>'')
), leads AS MATERIALIZED (
 SELECT req.n,lead.id AS segment_id,lead.part_key,lead.start_offset,lead.end_offset,lead.text_sha256,lead.derivation,` + prefixed("req.", hydrateRowFieldsSQL) + `
 FROM (SELECT DISTINCT ON (h.organization,h.version_id,h.segmentation_id,h.generation_id,h.evaluation_plugin) h.n,` + prefixed("h.", hydrateRowFieldsSQL) + `
  FROM ` + leadHits + ` h WHERE h.include_lead AND coalesce((h.derivation->>'ordinal')::integer,0)>0
  ORDER BY h.organization,h.version_id,h.segmentation_id,h.generation_id,h.evaluation_plugin,h.n) req
 ` + leadSegmentLookupSQL + `
), rows AS (
 SELECT h.n,false AS lead,coalesce(h.derivation->>'modality','') AS modality,h.derivation->'temporal' AS temporal,h.segment_id,h.part_key,h.start_offset,h.end_offset,h.text_sha256,h.derivation,h.embedding_space,` + prefixed("h.", hydrateRowFieldsSQL) + ` FROM hits h
 UNION ALL
 SELECT l.n,true,'',NULL,l.segment_id,l.part_key,l.start_offset,l.end_offset,l.text_sha256,l.derivation,NULL,` + prefixed("l.", hydrateRowFieldsSQL) + ` FROM leads l
`
}

// Text ranges may have transcript timestamps even without an audio MIME
// type or a playable Part. A compacted Version without a stub may hold them;
// one with a stub holds none.
const hydrateExtensionsSQL = `NOT c.lead AND c.extensions_blob_id IS NOT NULL AND
 (c.needs_extensions_blob OR ` + hotHydrateAudioExtensionSQL + ` OR
  (c.start_offset<c.end_offset AND NOT c.extensions_stub AND c.derivation->>'region' IS NULL AND c.modality IN ('','text','audio')))`

var hydrateResultSQL = `SELECT c.n,c.lead,c.record_id,c.version_id,c.corpus_id,c.namespace,c.record_key,c.accepted_at,
 c.segmentation_id,c.segment_id,c.part_key,c.start_offset,c.end_offset,c.text_sha256,coalesce(b.object_key,''),coalesce(b.sha256,''),coalesce(b.byte_length,0),p.pack_offset,p.pack_length,coalesce(mb.object_key,''),coalesce(mb.sha256,''),coalesce(mb.byte_length,0),coalesce(e.id,''),coalesce(e.space_id,''),
 jsonb_build_object('source_ranges',c.derivation->'source_ranges','source_separator',c.derivation->'source_separator','region',c.derivation->'region','temporal',c.derivation->'temporal','modality',c.derivation->'modality','ordinal',coalesce((c.derivation->>'ordinal')::integer,0)),
 ` + hydrateSourcesSQL + `,
 coalesce(c.title,''),c.common_metadata,
 NOT c.lead AND c.extensions_blob_id IS NOT NULL,
 CASE WHEN ` + hydrateExtensionsSQL + ` THEN
 jsonb_build_object('key',xb.object_key,'sha256',xb.sha256,'size',xb.byte_length) END,
 coalesce(s.segment_count,0),c.transcript,` + hydrateTranscriptAudioSQL + `,
 ` + hydrateMediaFieldsSQL + `
FROM rows c
LEFT JOIN storage_orgs so ON NOT c.lead AND so.organization=c.organization
LEFT JOIN storage_space_ids sp ON NOT c.lead AND sp.space_id=c.embedding_space
LEFT JOIN LATERAL (SELECT s.organization,s.id,s.segment_count FROM segmentations s
 WHERE NOT c.lead AND (s.organization,s.id)>=(c.organization,c.segmentation_id)
 ORDER BY s.organization,s.id LIMIT 1) s ON (s.organization,s.id)=(c.organization,c.segmentation_id)
LEFT JOIN LATERAL (SELECT p.organization,p.version_id,p.part_key,p.blob_id,p.pack_offset,p.pack_length FROM version_parts p
 WHERE c.derivation->'region' IS NULL AND (p.organization,p.version_id,p.part_key)>=(c.organization,c.version_id,c.part_key)
 ORDER BY p.organization,p.version_id,p.part_key LIMIT 1) p ON (p.organization,p.version_id,p.part_key)=(c.organization,c.version_id,c.part_key)
LEFT JOIN LATERAL (SELECT mb.organization,mb.blob_id,mb.object_key,mb.sha256,mb.byte_length FROM content_blobs mb
 WHERE c.derivation->'region' IS NULL AND p.pack_offset IS NULL AND jsonb_typeof(c.derivation->'source_ranges')='array' AND jsonb_array_length(CASE WHEN jsonb_typeof(c.derivation->'source_ranges')='array' THEN c.derivation->'source_ranges' ELSE '[]'::jsonb END)>1 AND c.manifest_blob_id IS NOT NULL AND (mb.organization,mb.blob_id)>=(c.organization,c.manifest_blob_id)
 ORDER BY mb.organization,mb.blob_id LIMIT 1) mb ON (mb.organization,mb.blob_id)=(c.organization,c.manifest_blob_id)
LEFT JOIN LATERAL (SELECT b.organization,b.blob_id,b.object_key,b.sha256,b.byte_length FROM content_blobs b
 WHERE c.derivation->'region' IS NULL AND mb.blob_id IS NULL AND p.blob_id IS NOT NULL AND (b.organization,b.blob_id)>=(c.organization,p.blob_id)
 ORDER BY b.organization,b.blob_id LIMIT 1) b ON (b.organization,b.blob_id)=(c.organization,p.blob_id)
` + hydrateEmbeddingSQL + `
` + hydrateMediaSQL + `
LEFT JOIN LATERAL (SELECT xb.organization,xb.blob_id,xb.object_key,xb.sha256,xb.byte_length FROM content_blobs xb
 WHERE ` + hydrateExtensionsSQL + ` AND (xb.organization,xb.blob_id)>=(c.organization,c.extensions_blob_id)
 ORDER BY xb.organization,xb.blob_id LIMIT 1) xb ON (xb.organization,xb.blob_id)=(c.organization,c.extensions_blob_id)`

// prefixed qualifies each column of a comma-separated list with prefix.
func prefixed(prefix, columns string) string {
	return prefix + strings.ReplaceAll(columns, ",", ","+prefix)
}

// hydrateBatchQuery keeps positional parameters with the SQL that consumes
// them. The canonical prefix is followed by hot hits that only need a fresh
// visibility check and, in some cases, their canonical lead.
func hydrateBatchQuery(ctx context.Context, scope corpus.Scope, cs []content.Candidate, hot []hotHit) (string, []any, int) {
	acl, args := hydrationVisibility(ctx, scope, cs, true, false)
	if len(hot) == 0 {
		return hydrateSQL(acl), args, len(cs)
	}
	fallbackCount := len(cs) - len(hot)
	include := args[7].([]bool) // $8 is include_lead in hydrationLookupsSQL.
	for j, h := range hot {
		include[fallbackCount+j] = h.lead
	}
	args = append(args, int64(fallbackCount))
	return hydrateMixedSQL(acl, len(args)), args, fallbackCount
}

// hydrateMixedSQL uses the same admission predicates for hot and fallback hits.
// Hot rows return only their fence identities. Canonical parts are assembled
// only for fallback rows; leads for fallback rows and for hot rows whose
// include_lead the caller kept (hydrateBatchQuery). A hot row's lead row carries
// its n but never pairs with its fence row.
func hydrateMixedSQL(acl string, cutoffArg int) string {
	cutoff := fmt.Sprintf("$%d::bigint", cutoffArg)
	return hydrateLookupSQL + ", eligible_hits AS MATERIALIZED (" + hydrateEligibleSQL + acl + `
), hits AS MATERIALIZED (
 SELECT * FROM eligible_hits WHERE n<=` + cutoff + hydrateRowsSQL("eligible_hits") + `), hydrated AS (
` + hydrateResultSQL + `
), fenced AS (
 SELECT n,version_id,corpus_id,false AS lead FROM eligible_hits WHERE n>` + cutoff + `
)
SELECT h.*,f.n,f.version_id,f.corpus_id FROM hydrated h FULL JOIN fenced f ON (h.n,h.lead)=(f.n,f.lead)`
}

// The hot read shares the canonical routing, eligibility and ACL predicates.
// It reads canonical media and thumbnail references but skips excerpt Blob assembly.
var hotHydrateHeadSQL = hydrationLookupsSQL(false, true) + `, hits AS MATERIALIZED (
 SELECT c.*,false AS lead,CASE WHEN c.evaluation_plugin='' THEN ` + resolvedVectorSpaceSQL("pc", "g", "c") + ` ELSE c.evaluation_space END AS embedding_space` + hydrationCandidatesSQL + hydrationFenceSQL

// Read compacted extensions on an audio hit even if display metadata was
// supplied. Audio source MIME can stand in for missing playback Part facts.
const hotHydrateAudioExtensionSQL = `(bp.modality='audio' OR bp.transcript_audio IS NOT NULL
 OR (c.start_offset<c.end_offset AND lower(c.source_media_type) LIKE 'audio/%'))`

const hotHydrateExtensionsSQL = `(c.needs_extensions_blob OR ` + hotHydrateAudioExtensionSQL + `) AND c.extensions_blob_id IS NOT NULL`

var hotHydrateTailSQL = `
), image_leads AS MATERIALIZED (
 SELECT req.organization,req.version_id,req.segmentation_id,NOT EXISTS (
  SELECT FROM segments p WHERE (p.organization,p.segmentation_id,p.version_id)=(req.organization,req.segmentation_id,req.version_id)
    AND p.derivation->'region' IS NULL
 ) AS no_lead
 FROM (SELECT DISTINCT organization,version_id,segmentation_id FROM hits
       WHERE image_region IS NOT NULL AND include_lead AND ordinal>0) req
 JOIN segmentations seg ON (seg.organization,seg.id,seg.version_id)=(req.organization,req.segmentation_id,req.version_id)
 WHERE seg.lead_segment_id IS NULL
)
SELECT c.n,c.corpus_id,c.namespace,c.record_key,c.accepted_at,c.record_id,c.version_id,c.segmentation_id,c.text_sha256,
 c.part_key,c.start_offset,c.end_offset,coalesce(c.title,''),c.common_metadata,c.needs_extensions_blob,c.extensions_stub,coalesce(seg.segment_count,0),
 c.ordinal,c.source_ranges,c.source_ranges_json,c.source_separator,
 c.simple_text,c.image_region,c.temporal,c.modality,c.transcript,
 CASE WHEN bp.part_key IS NOT NULL THEN
  jsonb_build_object('PartKey',bp.part_key,'MediaType',bp.media_type,'BlobID',bp.blob_id,'Modality',CASE WHEN bp.modality='audio' THEN 'audio' ELSE '' END,
    'Width',coalesce(bp.width,0),'Height',coalesce(bp.height,0),'ThumbnailObjectKey',coalesce(bp.thumbnail_object_key,''))
 END,
 ` + hydrateTranscriptAudioSQL + `,
 CASE WHEN ` + hotHydrateExtensionsSQL + ` THEN
  jsonb_build_object('key',xb.object_key,'sha256',xb.sha256,'size',xb.byte_length)
 END,
 coalesce(e.id,''),coalesce(e.space_id,''),
 CASE WHEN c.include_lead AND c.ordinal>0 THEN coalesce(
  CASE WHEN seg.lead_text_sha256 IS NOT NULL THEN seg.lead_segment_id END,ls.id,'') ELSE '' END,
 CASE WHEN c.include_lead AND c.ordinal>0 THEN coalesce(seg.lead_text_sha256,ls.text_sha256,'') ELSE '' END,
 coalesce(il.no_lead,false)
FROM hits c
` + hydrateMediaSQL + `
LEFT JOIN LATERAL (
 SELECT object_key,sha256,byte_length FROM content_blobs xb
 WHERE ` + hotHydrateExtensionsSQL + `
  AND (xb.organization,xb.blob_id)=(c.organization,c.extensions_blob_id) OFFSET 0
) xb ON true
LEFT JOIN image_leads il ON (il.organization,il.version_id,il.segmentation_id)=(c.organization,c.version_id,c.segmentation_id)
LEFT JOIN LATERAL (
 SELECT segment_count,lead_segment_id,lead_text_sha256 FROM segmentations seg
 WHERE (seg.organization,seg.id,seg.version_id)=(c.organization,c.segmentation_id,c.version_id) OFFSET 0
) seg ON true
LEFT JOIN storage_organizations so ON so.organization=c.organization
LEFT JOIN storage_spaces sp ON sp.space_id=c.embedding_space
` + hydrateEmbeddingSQL + `
LEFT JOIN LATERAL (
 SELECT id,text_sha256 FROM segments ls
 WHERE c.include_lead AND c.ordinal>0 AND seg.lead_segment_id IS NOT NULL AND seg.lead_text_sha256 IS NULL
   AND (ls.organization,ls.id,ls.version_id,ls.segmentation_id)=(c.organization,seg.lead_segment_id,c.version_id,c.segmentation_id)
 OFFSET 0
) ls ON true`
