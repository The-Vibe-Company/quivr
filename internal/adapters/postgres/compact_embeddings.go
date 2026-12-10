package postgres

import (
	"cmp"
	"container/list"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"
	"weak"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// embeddingDerivation holds the only Segment derivation fields a compact
// artifact descriptor reads. Decoding the full content.SegmentDerivation also
// allocates its source ranges, anchors and title digests on every row. The
// tags match content.SegmentDerivation. Invalid JSON or a wrong-typed value in
// one of these fields still fails the read; the other fields are not read.
type embeddingDerivation struct {
	NormalizedSHA256 string `json:"normalized_content_sha256"`
	ModelInput       string `json:"model_input"`
	ModelInputSHA256 string `json:"model_input_sha256"`
}

// EmbeddingGroup reads the embedding file and its ordered compact artifact
// descriptors in one statement. A file without compact rows returns the file
// and no artifacts; an absent file is corpus.ErrNotFound.
func (s EmbeddingStore) EmbeddingGroup(ctx context.Context, org, segmentation, space string) (content.EmbeddingFile, []content.Embedding, error) {
	var f content.EmbeddingFile
	rows, err := s.Pool.Query(ctx, `SELECT f.id,o.organization,f.corpus_id,f.version_id,f.segmentation_id,f.recipe,sp.space_id,
 f.producer,f.object_key,f.sha256,f.byte_length,f.dimensions,f.row_count,f.presence,
 k.segment_id,e.ordinal,e.vector_sha256,e.artifact_sha256,sg.part_key,sg.text_sha256,sg.derivation
 FROM storage_organizations o
 JOIN storage_spaces sp ON sp.space_id=$3
 JOIN embedding_files f ON f.organization_id=o.id AND f.space_id=sp.id AND f.segmentation_id=$2
 LEFT JOIN compact_embeddings e ON e.file_id=f.id
 LEFT JOIN storage_segments k ON (k.organization_id,k.id)=(e.organization_id,e.segment_id)
 LEFT JOIN segments sg ON sg.organization=$1 AND sg.id=k.segment_id
 WHERE o.organization=$1
 ORDER BY e.ordinal`, org, segmentation, space)
	if err != nil {
		return f, nil, err
	}
	defer rows.Close()
	var (
		sha, vectorSHA, artifactSHA, derivation []byte
		segmentID, partKey, sliceSHA            pgtype.Text
		ordinal                                 pgtype.Int4
	)
	// The file columns repeat on every row; decode them from the first only.
	const fileColumns = 14
	dest := []any{&f.ID, &f.Organization, &f.CorpusID, &f.VersionID, &f.SegmentationID, &f.Recipe, &f.SpaceID,
		&f.Producer, &f.Blob.Key, &sha, &f.Blob.Size, &f.Dimensions, &f.RowCount, &f.Presence,
		&segmentID, &ordinal, &vectorSHA, &artifactSHA, &partKey, &sliceSHA, &derivation}
	orgPrefix := content.Hash([]byte(org)) + "/sha256/"
	found := false
	var artifacts []content.Embedding
	for rows.Next() {
		if err = rows.Scan(dest...); err != nil {
			return f, nil, err
		}
		if !found {
			found = true
			f.Blob.SHA256 = hex.EncodeToString(sha)
			clear(dest[:fileColumns])
		}
		if !segmentID.Valid || !ordinal.Valid || !partKey.Valid || !sliceSHA.Valid {
			continue
		}
		var d embeddingDerivation
		if err = json.Unmarshal(derivation, &d); err != nil {
			return f, nil, err
		}
		if artifacts == nil {
			artifacts = make([]content.Embedding, 0, max(f.RowCount, 1))
		}
		vectorHex := hex.EncodeToString(vectorSHA)
		artifacts = append(artifacts, content.Embedding{
			ID:             hex.EncodeToString(artifactSHA),
			Organization:   org,
			CorpusID:       f.CorpusID,
			VersionID:      f.VersionID,
			SegmentationID: f.SegmentationID,
			SegmentID:      segmentID.String,
			PartKey:        partKey.String,
			Recipe:         f.Recipe,
			SpaceID:        f.SpaceID,
			Producer:       f.Producer,
			SliceSHA:       sliceSHA.String,
			SourceSHA:      d.NormalizedSHA256,
			InputSHA:       d.ModelInputSHA256,
			InputBytes:     len(d.ModelInput),
			DerivationID:   content.StableID("embedding-derivation", org, segmentID.String, space, d.ModelInputSHA256, f.Producer),
			Ordinal:        int(ordinal.Int32),
			Payload:        content.Blob{Key: orgPrefix + vectorHex, SHA256: vectorHex, Size: int64(4 * f.Dimensions)},
			File:           &f,
		})
	}
	if err = rows.Err(); err != nil {
		return f, nil, err
	}
	if !found {
		return f, nil, corpus.ErrNotFound
	}
	return f, artifacts, nil
}

// EmbeddingGroups reads the embedding file and ordered compact artifact
// descriptors for many Segmentations of one space in one statement, keyed by
// Segmentation ID.
func (s EmbeddingStore) EmbeddingGroups(ctx context.Context, org string, segmentationIDs []string, space string) (map[string]content.StoredEmbeddingGroup, error) {
	out := map[string]content.StoredEmbeddingGroup{}
	if len(segmentationIDs) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT f.id,o.organization,f.corpus_id,f.version_id,f.segmentation_id,f.recipe,sp.space_id,
 f.producer,f.object_key,f.sha256,f.byte_length,f.dimensions,f.row_count,f.presence,
 k.segment_id,e.ordinal,e.vector_sha256,e.artifact_sha256,sg.part_key,sg.text_sha256,sg.derivation
 FROM storage_organizations o
 JOIN storage_spaces sp ON sp.space_id=$3
 JOIN embedding_files f ON f.organization_id=o.id AND f.space_id=sp.id AND f.segmentation_id=ANY($2::text[])
 LEFT JOIN compact_embeddings e ON e.file_id=f.id
 LEFT JOIN storage_segments k ON (k.organization_id,k.id)=(e.organization_id,e.segment_id)
 LEFT JOIN segments sg ON sg.organization=$1 AND sg.id=k.segment_id
 WHERE o.organization=$1
 ORDER BY f.id,e.ordinal`, org, segmentationIDs, space)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orgPrefix := content.Hash([]byte(org)) + "/sha256/"
	files := map[int64]*content.EmbeddingFile{}
	for rows.Next() {
		var f content.EmbeddingFile
		var sha, vectorSHA, artifactSHA, derivation []byte
		var segmentID, partKey, sliceSHA *string
		var ordinal *int
		if err = rows.Scan(&f.ID, &f.Organization, &f.CorpusID, &f.VersionID, &f.SegmentationID, &f.Recipe, &f.SpaceID,
			&f.Producer, &f.Blob.Key, &sha, &f.Blob.Size, &f.Dimensions, &f.RowCount, &f.Presence,
			&segmentID, &ordinal, &vectorSHA, &artifactSHA, &partKey, &sliceSHA, &derivation); err != nil {
			return nil, err
		}
		fp, ok := files[f.ID]
		if !ok {
			f.Blob.SHA256 = hex.EncodeToString(sha)
			copyFile := f
			fp = &copyFile
			files[f.ID] = fp
			out[fp.SegmentationID] = content.StoredEmbeddingGroup{File: *fp}
		}
		if segmentID != nil && ordinal != nil && partKey != nil && sliceSHA != nil {
			var d embeddingDerivation
			if err = json.Unmarshal(derivation, &d); err != nil {
				return nil, err
			}
			vectorHex := hex.EncodeToString(vectorSHA)
			e := content.Embedding{
				ID:             hex.EncodeToString(artifactSHA),
				Organization:   org,
				CorpusID:       fp.CorpusID,
				VersionID:      fp.VersionID,
				SegmentationID: fp.SegmentationID,
				SegmentID:      *segmentID,
				PartKey:        *partKey,
				Recipe:         fp.Recipe,
				SpaceID:        fp.SpaceID,
				Producer:       fp.Producer,
				SliceSHA:       *sliceSHA,
				SourceSHA:      d.NormalizedSHA256,
				InputSHA:       d.ModelInputSHA256,
				InputBytes:     len(d.ModelInput),
				DerivationID:   content.StableID("embedding-derivation", org, *segmentID, space, d.ModelInputSHA256, fp.Producer),
				Ordinal:        *ordinal,
				Payload:        content.Blob{Key: orgPrefix + vectorHex, SHA256: vectorHex, Size: int64(4 * fp.Dimensions)},
				File:           fp,
			}
			group := out[fp.SegmentationID]
			group.Artifacts = append(group.Artifacts, e)
			out[fp.SegmentationID] = group
		}
	}
	return out, rows.Err()
}

var _ content.BatchEmbeddingFileRepository = EmbeddingStore{}

// internEmbeddingKeysSQL interns shared lookup keys across independent tables
// before lookupEmbeddingGroupStateSQL reads them in a fresh READ COMMITTED
// snapshot.
const internEmbeddingKeysSQL = `WITH vs AS (
 INSERT INTO vector_spaces(id,manifest) VALUES($1,$2) ON CONFLICT DO NOTHING
), org AS (
 INSERT INTO storage_organizations(organization) VALUES($3) ON CONFLICT DO NOTHING
)
INSERT INTO storage_spaces(space_id) VALUES($4) ON CONFLICT DO NOTHING`

const lookupEmbeddingGroupStateSQL = `SELECT vs.manifest=$2::jsonb,
 o.id,
 s.id,
 COALESCE((SELECT encode(ef.sha256,'hex') FROM embedding_files ef WHERE ef.organization_id=o.id AND ef.segmentation_id=$5 AND ef.space_id=s.id), '')
FROM vector_spaces vs
CROSS JOIN storage_organizations o
CROSS JOIN storage_spaces s
WHERE vs.id=$1 AND o.organization=$3 AND s.space_id=$4`

// Cached IDs are hints. Recheck both names in the transaction before using
// numeric IDs, so a reset, pool retarget, or older snapshot cannot misroute a
// write. The vector space manifest is compared on every save.
const lookupCachedEmbeddingGroupStateSQL = lookupEmbeddingGroupStateSQL + ` AND o.id=$6 AND s.id=$7`

const embeddingKeyCacheCapacity = 1024

type embeddingKeyCacheKey struct {
	pool         weak.Pointer[pgxpool.Pool]
	organization string
	space        string
	vectorSpace  string
}

type embeddingKeyIDs struct {
	organization int64
	space        int32
}

type embeddingKeyCacheEntry struct {
	key embeddingKeyCacheKey
	ids embeddingKeyIDs
}

var embeddingKeyCache = struct {
	sync.Mutex
	recent list.List
	keys   map[embeddingKeyCacheKey]*list.Element
}{keys: make(map[embeddingKeyCacheKey]*list.Element)}

func cachedEmbeddingKeys(key embeddingKeyCacheKey) (embeddingKeyIDs, bool) {
	embeddingKeyCache.Lock()
	defer embeddingKeyCache.Unlock()
	if elem := embeddingKeyCache.keys[key]; elem != nil {
		embeddingKeyCache.recent.MoveToFront(elem)
		return elem.Value.(embeddingKeyCacheEntry).ids, true
	}
	return embeddingKeyIDs{}, false
}

func rememberEmbeddingKeys(key embeddingKeyCacheKey, ids embeddingKeyIDs) {
	embeddingKeyCache.Lock()
	defer embeddingKeyCache.Unlock()
	entry := embeddingKeyCacheEntry{key: key, ids: ids}
	if elem := embeddingKeyCache.keys[key]; elem != nil {
		elem.Value = entry
		embeddingKeyCache.recent.MoveToFront(elem)
		return
	}
	if embeddingKeyCache.recent.Len() == embeddingKeyCacheCapacity {
		old := embeddingKeyCache.recent.Back()
		delete(embeddingKeyCache.keys, old.Value.(embeddingKeyCacheEntry).key)
		embeddingKeyCache.recent.Remove(old)
	}
	embeddingKeyCache.keys[key] = embeddingKeyCache.recent.PushFront(entry)
}

// upsertEmbeddingFileAndSegmentsSQL upserts the embedding_files descriptor and
// interns all storage_segments in sorted segment_id order so concurrent writers
// on overlapping segment sets acquire PK locks in the same direction.
// insertCompactEmbeddingsSQL runs in a subsequent statement so READ COMMITTED
// sees storage_segments rows committed concurrently.
const upsertEmbeddingFileAndSegmentsSQL = `WITH ef AS (
 INSERT INTO embedding_files(organization_id,version_id,segmentation_id,space_id,corpus_id,recipe,producer,object_key,sha256,byte_length,dimensions,row_count,presence)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
 ON CONFLICT(organization_id,segmentation_id,space_id) DO UPDATE SET object_key=EXCLUDED.object_key,sha256=EXCLUDED.sha256,byte_length=EXCLUDED.byte_length,presence=EXCLUDED.presence
 WHERE embedding_files.producer=EXCLUDED.producer AND embedding_files.dimensions=EXCLUDED.dimensions AND embedding_files.row_count=EXCLUDED.row_count
 AND (embedding_files.object_key,embedding_files.sha256,embedding_files.byte_length,embedding_files.presence)
 IS DISTINCT FROM (EXCLUDED.object_key,EXCLUDED.sha256,EXCLUDED.byte_length,EXCLUDED.presence)
 RETURNING id
), file AS MATERIALIZED (
 SELECT id FROM ef
 UNION ALL
 SELECT id FROM embedding_files
 WHERE organization_id=$1 AND segmentation_id=$3 AND space_id=$4
 AND (producer,dimensions,row_count)=($7,$11,$12)
 AND (object_key,sha256,byte_length,presence)=($8,$9,$10,$13)
 AND NOT EXISTS (SELECT 1 FROM ef)
), ss AS (
 INSERT INTO storage_segments(organization_id,segment_id)
 SELECT $1,x.segment_id
 FROM file
 CROSS JOIN unnest($14::text[]) AS x(segment_id)
 ORDER BY x.segment_id
 ON CONFLICT(organization_id,segment_id) DO NOTHING
)
SELECT id FROM file`

// insertCompactEmbeddingsSQL maps external segment IDs to interned numeric IDs
// and inserts compact_embeddings in ascending (id, pos) order. The resolved
// keys also witness dictionary visibility, including keys for rows that already
// exist in compact_embeddings.
const insertCompactEmbeddingsSQL = `WITH resolved AS MATERIALIZED (
 SELECT k.id,x.ordinal,x.vector_sha256,x.artifact_sha256,x.pos,f.id AS file_id
 FROM unnest($2::text[],$5::integer[],$6::bytea[],$7::bytea[])
 WITH ORDINALITY AS x(segment_id,ordinal,vector_sha256,artifact_sha256,pos)
 JOIN storage_segments k ON k.organization_id=$1 AND k.segment_id=x.segment_id
 LEFT JOIN embedding_files f ON f.organization_id=$1 AND f.segmentation_id=$4 AND f.space_id=$3
 AND (f.producer,f.dimensions,f.row_count)=($8,$9,$10)
), written AS (
 INSERT INTO compact_embeddings(organization_id,segment_id,space_id,file_id,ordinal,vector_sha256,artifact_sha256)
 SELECT $1,x.id,$3,x.file_id,x.ordinal,x.vector_sha256,x.artifact_sha256
 FROM resolved x
 WHERE x.file_id IS NOT NULL
 ORDER BY x.id, x.pos
 ON CONFLICT(organization_id,segment_id,space_id) DO NOTHING
)
SELECT count(DISTINCT id) FROM resolved`

type compactEmbeddingBatch struct {
	UniqueSegmentIDs []string
	SegmentIDs       []string
	Ordinals         []int
	VectorSHAs       [][]byte
	ArtifactSHAs     [][]byte
}

func prepareCompactEmbeddingBatch(artifacts []content.Embedding) (compactEmbeddingBatch, error) {
	n := len(artifacts)
	if n == 0 {
		return compactEmbeddingBatch{
			UniqueSegmentIDs: []string{},
			SegmentIDs:       []string{},
			Ordinals:         []int{},
			VectorSHAs:       [][]byte{},
			ArtifactSHAs:     [][]byte{},
		}, nil
	}
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Compare(artifacts[a].SegmentID, artifacts[b].SegmentID)
	})
	batch := compactEmbeddingBatch{
		UniqueSegmentIDs: make([]string, 0, n),
		SegmentIDs:       make([]string, n),
		Ordinals:         make([]int, n),
		VectorSHAs:       make([][]byte, n),
		ArtifactSHAs:     make([][]byte, n),
	}
	for dst, src := range order {
		e := artifacts[src]
		vsha, err := hex.DecodeString(e.Payload.SHA256)
		if err != nil || len(vsha) != 32 {
			return compactEmbeddingBatch{}, content.ErrInvalid
		}
		asha, err := hex.DecodeString(e.ID)
		if err != nil || len(asha) != 32 {
			return compactEmbeddingBatch{}, content.ErrInvalid
		}
		if dst == 0 || batch.SegmentIDs[dst-1] != e.SegmentID {
			batch.UniqueSegmentIDs = append(batch.UniqueSegmentIDs, e.SegmentID)
		}
		batch.SegmentIDs[dst] = e.SegmentID
		batch.Ordinals[dst] = e.Ordinal
		batch.VectorSHAs[dst] = vsha
		batch.ArtifactSHAs[dst] = asha
	}
	return batch, nil
}

func (s EmbeddingStore) SaveEmbeddingGroup(ctx context.Context, f content.EmbeddingFile, space content.VectorSpace, artifacts []content.Embedding, expected string) (bool, error) {
	_, saved, err := s.SaveEmbeddingGroupID(ctx, f, space, artifacts, expected)
	return saved, err
}

// SaveEmbeddingGroupID is SaveEmbeddingGroup that also returns the committed
// embedding_files ID its upsert already RETURNs, so the writer need not read
// the group back to learn it. The ID is zero unless saved is true.
func (s EmbeddingStore) SaveEmbeddingGroupID(ctx context.Context, f content.EmbeddingFile, space content.VectorSpace, artifacts []content.Embedding, expected string) (int64, bool, error) {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return 0, false, err
	}
	defer conn.Release()
	// BEGIN travels with the setup batch, so clean up an open transaction
	// before returning the connection to the pool on any unsuccessful save.
	defer func() {
		if conn.Conn().PgConn().TxStatus() != 'I' {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			_, _ = conn.Exec(cleanup, "rollback")
		}
	}()

	key := embeddingKeyCacheKey{weak.Make(s.Pool), f.Organization, f.SpaceID, space.ID}
	cached, hit := cachedEmbeddingKeys(key)
	setup := &pgx.Batch{}
	setup.Queue("begin")
	// Match lockProcessingVersion's route fence and then its Version row lock.
	setup.Queue("SELECT pg_advisory_xact_lock_shared($1)", projectionRoutingLock)
	setup.Queue("SELECT id FROM record_versions WHERE organization=$1 AND id=$2 FOR UPDATE", f.Organization, f.VersionID)
	args := []any{space.ID, space.Manifest, f.Organization, f.SpaceID, f.SegmentationID}
	queueLookup := func(batch *pgx.Batch, useCache bool) *embeddingGroupState {
		if useCache {
			return queueEmbeddingGroupLookup(batch, lookupCachedEmbeddingGroupStateSQL, append(args, cached.organization, cached.space)...)
		}
		batch.Queue(internEmbeddingKeysSQL, args[:4]...)
		return queueEmbeddingGroupLookup(batch, lookupEmbeddingGroupStateSQL, args...)
	}
	state := queueLookup(setup, hit)
	err = conn.SendBatch(ctx, setup).Close()
	if hit && errors.Is(err, pgx.ErrNoRows) {
		// A cached row disappeared or its ID changed. Re-intern by name while
		// holding the same Version lock, then recheck the transaction snapshot.
		setup = &pgx.Batch{}
		state = queueLookup(setup, false)
		err = conn.SendBatch(ctx, setup).Close()
		hit = false
	}
	if errors.Is(err, pgx.ErrNoRows) {
		// One key was requested from each dictionary; each must be visible.
		return 0, false, &pgconn.PgError{Code: "40001", Message: "embedding dictionary keys missing from transaction snapshot"}
	}
	if err != nil {
		return 0, false, err
	}
	if !state.sameManifest {
		return 0, false, content.ErrConflict
	}
	if state.previous != expected {
		return 0, false, nil
	}
	sha, err := hex.DecodeString(f.Blob.SHA256)
	if err != nil || len(sha) != 32 {
		return 0, false, content.ErrInvalid
	}
	batch, err := prepareCompactEmbeddingBatch(artifacts)
	if err != nil {
		return 0, false, err
	}
	ids := state.ids
	writes := &pgx.Batch{}
	var fileID int64
	writes.Queue(upsertEmbeddingFileAndSegmentsSQL,
		ids.organization, f.VersionID, f.SegmentationID, ids.space, f.CorpusID, f.Recipe, f.Producer, f.Blob.Key, sha, f.Blob.Size, f.Dimensions, f.RowCount, f.Presence,
		batch.UniqueSegmentIDs).QueryRow(func(row pgx.Row) error {
		return row.Scan(&fileID)
	})
	if len(batch.SegmentIDs) > 0 {
		writes.Queue(insertCompactEmbeddingsSQL,
			ids.organization, batch.SegmentIDs, ids.space, f.SegmentationID, batch.Ordinals, batch.VectorSHAs, batch.ArtifactSHAs,
			f.Producer, f.Dimensions, f.RowCount).QueryRow(func(row pgx.Row) error {
			var resolved int
			if err := row.Scan(&resolved); err != nil {
				return err
			}
			if resolved != len(batch.UniqueSegmentIDs) {
				return &pgconn.PgError{Code: "40001", Message: "embedding segment keys missing from transaction snapshot"}
			}
			return nil
		})
	}
	if err = conn.SendBatch(ctx, writes).Close(); errors.Is(err, pgx.ErrNoRows) {
		return 0, false, content.ErrConflict
	}
	if err != nil {
		return 0, false, err
	}
	if _, err = conn.Exec(ctx, "commit"); err != nil {
		return 0, false, err
	}
	if !hit {
		rememberEmbeddingKeys(key, ids)
	}
	return fileID, true, nil
}

type embeddingGroupState struct {
	sameManifest bool
	ids          embeddingKeyIDs
	previous     string
}

func queueEmbeddingGroupLookup(batch *pgx.Batch, sql string, args ...any) *embeddingGroupState {
	var state embeddingGroupState
	batch.Queue(sql, args...).QueryRow(func(row pgx.Row) error {
		return row.Scan(&state.sameManifest, &state.ids.organization, &state.ids.space, &state.previous)
	})
	return &state
}

var _ content.EmbeddingFileRepository = EmbeddingStore{}
