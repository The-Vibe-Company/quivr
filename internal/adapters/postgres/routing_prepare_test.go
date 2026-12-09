package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins/registry"
	"github.com/The-Vibe-Company/quivr/internal/routing"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type stageGenRow struct {
	id, primary                       string
	spaces                            []content.GenerationSpace
	route                             *content.IngestionRouting
	routed, projected, coverageRouted bool
}

type capturedGenerationUpsert struct {
	sql            string
	epoch          string
	genIDs         []string
	spaceIDs       []string
	spacesJSON     [][]byte
	routesJSON     [][]byte
	coverageRouted []bool
}

type fakeStageTx struct {
	pgx.Tx

	generations []stageGenRow
	planRouting content.IngestionRouting
	planErr     error

	selectQueries      int
	planRoutingQueries int
	planArg            string
	upsertExecs        int
	upserts            []capturedGenerationUpsert
	opUpdateExecs      int
	lastPhase          string
	lastCursor         string
}

func (tx *fakeStageTx) totalQueries() int {
	return tx.selectQueries + tx.planRoutingQueries + tx.upsertExecs + tx.opUpdateExecs
}

func (tx *fakeStageTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	if !strings.Contains(sql, "FROM projection_generations") {
		return nil, fmt.Errorf("unexpected Query SQL: %s", sql)
	}
	tx.selectQueries++
	return &fakeStageRows{rows: tx.generations, idx: -1}, nil
}

func (tx *fakeStageTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if !strings.Contains(sql, "FROM pipeline_plan_roles") {
		return fakeStageRow{err: fmt.Errorf("unexpected QueryRow SQL: %s", sql)}
	}
	tx.planRoutingQueries++
	if len(args) > 0 {
		tx.planArg, _ = args[0].(string)
	}
	if tx.planErr != nil {
		return fakeStageRow{err: tx.planErr}
	}
	raw, err := json.Marshal(tx.planRouting)
	return fakeStageRow{raw: raw, err: err}
}

func (tx *fakeStageTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(sql, "INSERT INTO routing_generation_settings"):
		tx.upsertExecs++
		if !strings.Contains(strings.ToLower(sql), "unnest(") {
			return pgconn.CommandTag{}, fmt.Errorf("expected UNNEST upsert SQL, got: %s", sql)
		}
		if len(args) != 6 {
			return pgconn.CommandTag{}, fmt.Errorf("expected 6 args for UNNEST upsert, got %d", len(args))
		}
		epoch, ok0 := args[0].(string)
		genIDs, ok1 := args[1].([]string)
		spaceIDs, ok2 := args[2].([]string)
		spacesJSON, ok3 := args[3].([][]byte)
		routesJSON, ok4 := args[4].([][]byte)
		covRouted, ok5 := args[5].([]bool)
		if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
			return pgconn.CommandTag{}, fmt.Errorf("unexpected arg types: %T, %T, %T, %T, %T, %T",
				args[0], args[1], args[2], args[3], args[4], args[5])
		}
		tx.upserts = append(tx.upserts, capturedGenerationUpsert{
			sql:            sql,
			epoch:          epoch,
			genIDs:         slices.Clone(genIDs),
			spaceIDs:       slices.Clone(spaceIDs),
			spacesJSON:     cloneByteSlices(spacesJSON),
			routesJSON:     cloneByteSlices(routesJSON),
			coverageRouted: slices.Clone(covRouted),
		})
		return pgconn.NewCommandTag(fmt.Sprintf("INSERT 0 %d", len(genIDs))), nil
	case strings.Contains(sql, "UPDATE routing_operations"):
		tx.opUpdateExecs++
		if len(args) >= 4 {
			tx.lastPhase, _ = args[2].(string)
			tx.lastCursor, _ = args[3].(string)
		}
		return pgconn.NewCommandTag("UPDATE 1"), nil
	default:
		return pgconn.CommandTag{}, fmt.Errorf("unexpected Exec SQL: %s", sql)
	}
}

func cloneByteSlices(in [][]byte) [][]byte {
	out := make([][]byte, len(in))
	for i, b := range in {
		if b != nil {
			out[i] = slices.Clone(b)
		}
	}
	return out
}

type fakeStageRow struct {
	raw []byte
	err error
}

func (r fakeStageRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != 1 {
		return fmt.Errorf("expected 1 scan destination, got %d", len(dest))
	}
	out, ok := dest[0].(*[]byte)
	if !ok {
		return fmt.Errorf("expected *[]byte scan destination, got %T", dest[0])
	}
	*out = slices.Clone(r.raw)
	return nil
}

type fakeStageRows struct {
	rows   []stageGenRow
	idx    int
	closed bool
	err    error
}

func (r *fakeStageRows) Close()                                       { r.closed = true }
func (r *fakeStageRows) Err() error                                   { return r.err }
func (r *fakeStageRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("SELECT") }
func (r *fakeStageRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeStageRows) RawValues() [][]byte                          { return nil }
func (r *fakeStageRows) Conn() *pgx.Conn                              { return nil }
func (r *fakeStageRows) Values() ([]any, error)                       { return nil, nil }
func (r *fakeStageRows) TypeMap() *pgtype.Map                         { return nil }

func (r *fakeStageRows) Next() bool {
	if r.closed {
		return false
	}
	r.idx++
	return r.idx < len(r.rows)
}

func (r *fakeStageRows) Scan(dest ...any) error {
	if len(dest) != 7 {
		return fmt.Errorf("expected 7 scan destinations, got %d", len(dest))
	}
	row := r.rows[r.idx]
	spacesRaw, err := json.Marshal(row.spaces)
	if err != nil {
		return err
	}
	var routeRaw []byte
	if row.route != nil {
		routeRaw, err = json.Marshal(row.route)
		if err != nil {
			return err
		}
	}
	*(dest[0].(*string)) = row.id
	*(dest[1].(*string)) = row.primary
	*(dest[2].(*[]byte)) = spacesRaw
	*(dest[3].(*[]byte)) = routeRaw
	*(dest[4].(*bool)) = row.routed
	*(dest[5].(*bool)) = row.projected
	*(dest[6].(*bool)) = row.coverageRouted
	return nil
}

// verifyJSONBArrayWireRoundTrip proves that pgx encodes [][]byte (including
// nil entries as SQL NULL and non-nil entries as JSONB) in both binary and
// text wire formats for PostgreSQL's jsonb[] OID.
func verifyJSONBArrayWireRoundTrip(t *testing.T, input [][]byte) {
	t.Helper()
	m := pgtype.NewMap()
	for _, format := range []int16{pgtype.BinaryFormatCode, pgtype.TextFormatCode} {
		plan := m.PlanEncode(pgtype.JSONBArrayOID, format, input)
		if plan == nil {
			t.Fatalf("PlanEncode(JSONBArrayOID, format=%d) returned nil", format)
		}
		encoded, err := plan.Encode(input, nil)
		if err != nil {
			t.Fatalf("Encode(JSONBArrayOID, format=%d) failed: %v", format, err)
		}
		var decoded [][]byte
		scanPlan := m.PlanScan(pgtype.JSONBArrayOID, format, &decoded)
		if scanPlan == nil {
			t.Fatalf("PlanScan(JSONBArrayOID, format=%d) returned nil", format)
		}
		if err := scanPlan.Scan(encoded, &decoded); err != nil {
			t.Fatalf("Scan(JSONBArrayOID, format=%d) failed: %v", format, err)
		}
		if len(decoded) != len(input) {
			t.Fatalf("format=%d decoded len = %d, want %d", format, len(decoded), len(input))
		}
		for i := range input {
			if input[i] == nil {
				if decoded[i] != nil {
					t.Fatalf("format=%d elem[%d] = %q, want SQL NULL (nil)", format, i, decoded[i])
				}
				continue
			}
			if decoded[i] == nil {
				t.Fatalf("format=%d elem[%d] = nil, want %q", format, i, input[i])
			}
			if string(decoded[i]) != string(input[i]) {
				t.Fatalf("format=%d elem[%d] = %q, want %q", format, i, decoded[i], input[i])
			}
		}
	}
}

func activationTestWork(cursor string) *routingWork {
	return &routingWork{
		org:              "org-prep",
		id:               "epoch-prep",
		previousPlan:     "plan-prev",
		cursorGeneration: cursor,
		command:          routing.Command{Kind: routing.KindActivation, Target: "reg-b"},
		settings: routingSettings{
			PreviousRouting: &content.IngestionRouting{
				Default: "example.owner_a",
				Routes:  map[string]string{"application/pdf": "example.owner_pdf"},
			},
			Routing: &content.IngestionRouting{
				Default: "example.owner_b",
				Routes:  map[string]string{"application/pdf": "example.owner_pdf"},
			},
			Spaces: []content.RegisteredSpace{
				{ID: "example.owner_a.small@1", OwnerPluginID: "example.owner_a", Role: content.SpaceEvaluation, Metric: "cosine"},
				{ID: "example.owner_b.small@1", OwnerPluginID: "example.owner_b", Role: content.SpaceServed, Metric: "cosine"},
			},
		},
	}
}

// Owns early-return on registry.CoverageError with ZERO partial writes to
// routing_generation_settings and unchanged cursor_generation.
func TestStageRoutingGenerationsCoverageErrorAbort(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fullSpaces := []content.GenerationSpace{
		{ID: "example.owner_a.small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_a"},
		{ID: "example.owner_b.small@1", Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: "example.owner_b"},
	}
	missingBSpaces := []content.GenerationSpace{
		{ID: "example.owner_a.small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_a"},
	}

	t.Run("missing_served_space", func(t *testing.T) {
		t.Parallel()
		tx := &fakeStageTx{
			planRouting: content.IngestionRouting{
				Default: "example.owner_a",
				Routes:  map[string]string{"application/pdf": "example.owner_pdf"},
			},
			generations: []stageGenRow{
				{id: "gen-0001", primary: "example.owner_a.small@1", spaces: slices.Clone(fullSpaces), routed: true, projected: true},
				{id: "gen-0002", primary: "example.owner_a.small@1", spaces: slices.Clone(missingBSpaces), routed: true, projected: true},
				{id: "gen-0003", primary: "example.owner_a.small@1", spaces: slices.Clone(fullSpaces), routed: true, projected: true},
			},
		}
		w := activationTestWork("gen-0000")
		err := (RoutingStore{}).stageRoutingGenerations(ctx, tx, w)
		var covErr *registry.CoverageError
		if !errors.As(err, &covErr) {
			t.Fatalf("err = %v, want *registry.CoverageError", err)
		}
		if len(covErr.Gaps) != 1 || covErr.Gaps[0].Owner != "example.owner_b" || covErr.Gaps[0].Space != "example.owner_b.small@1" || covErr.Gaps[0].MissingGenerations != 1 {
			t.Fatalf("unexpected CoverageError gaps: %+v", covErr.Gaps)
		}
		if tx.upsertExecs != 0 {
			t.Fatalf("upsertExecs = %d, want 0 (zero partial writes on CoverageError)", tx.upsertExecs)
		}
		if tx.opUpdateExecs != 0 {
			t.Fatalf("opUpdateExecs = %d, want 0", tx.opUpdateExecs)
		}
		if tx.planRoutingQueries != 1 {
			t.Fatalf("planRoutingQueries = %d, want 1 (cached across gen-0001 and gen-0002)", tx.planRoutingQueries)
		}
		if w.cursorGeneration != "gen-0000" {
			t.Fatalf("cursorGeneration = %q, want unchanged gen-0000", w.cursorGeneration)
		}
	})

	t.Run("unprojected_spaces", func(t *testing.T) {
		t.Parallel()
		tx := &fakeStageTx{
			planRouting: content.IngestionRouting{Default: "example.owner_a"},
			generations: []stageGenRow{
				{id: "gen-0001", primary: "example.owner_a.small@1", spaces: slices.Clone(fullSpaces), routed: true, projected: true},
				{id: "gen-0002", primary: "example.owner_a.small@1", spaces: slices.Clone(fullSpaces), routed: true, projected: false},
			},
		}
		w := activationTestWork("gen-0000")
		err := (RoutingStore{}).stageRoutingGenerations(ctx, tx, w)
		var covErr *registry.CoverageError
		if !errors.As(err, &covErr) {
			t.Fatalf("err = %v, want *registry.CoverageError", err)
		}
		if tx.upsertExecs != 0 || tx.opUpdateExecs != 0 {
			t.Fatalf("partial writes on unprojected CoverageError: upserts=%d opUpdates=%d", tx.upsertExecs, tx.opUpdateExecs)
		}
		if tx.planRoutingQueries != 1 {
			t.Fatalf("planRoutingQueries = %d, want 1", tx.planRoutingQueries)
		}
		if w.cursorGeneration != "gen-0000" {
			t.Fatalf("cursorGeneration = %q, want unchanged gen-0000", w.cursorGeneration)
		}
	})

	t.Run("plan_routing_query_error", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("plan lookup failed")
		tx := &fakeStageTx{
			planErr: wantErr,
			generations: []stageGenRow{
				{id: "gen-0001", primary: "example.owner_a.small@1", spaces: slices.Clone(fullSpaces), routed: false, projected: true},
				{id: "gen-0002", primary: "example.owner_a.small@1", spaces: slices.Clone(fullSpaces), routed: true, projected: true},
			},
		}
		w := activationTestWork("gen-0000")
		if err := (RoutingStore{}).stageRoutingGenerations(ctx, tx, w); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if tx.upsertExecs != 0 || tx.opUpdateExecs != 0 {
			t.Fatalf("partial writes on planIngestionRouting error: upserts=%d opUpdates=%d", tx.upsertExecs, tx.opUpdateExecs)
		}
		if w.cursorGeneration != "gen-0000" {
			t.Fatalf("cursorGeneration = %q, want unchanged gen-0000", w.cursorGeneration)
		}
	})
}

// Owns NULL vs non-nil ingestion_routing JSONB handling in UNNEST, lazy
// single-load caching and per-generation map cloning of planIngestionRouting,
// stable served-first space ordering, and cursor/phase transitions.
func TestStageRoutingGenerationsNullAndNonNilIngestionRouting(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("mixed_activation_batch", func(t *testing.T) {
		t.Parallel()
		unroutedExisting := &content.IngestionRouting{Default: "example.owner_x"}
		customExisting := &content.IngestionRouting{
			Default: "example.owner_a",
			Routes:  map[string]string{"application/pdf": "example.owner_custom_pdf"},
		}
		tx := &fakeStageTx{
			planRouting: content.IngestionRouting{
				Default: "example.owner_a",
				Routes:  map[string]string{"application/pdf": "example.owner_pdf"},
			},
			generations: []stageGenRow{
				{
					id:      "gen-0001",
					primary: "example.owner_a.small@1",
					spaces: []content.GenerationSpace{
						{ID: "eval-first", Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: "example.owner_a"},
						{ID: "served-first", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_a"},
						{ID: "eval-second", Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: "example.owner_b"},
						{ID: "served-second", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_pdf"},
					},
					route:     nil,
					routed:    false,
					projected: true,
				},
				{
					id:      "gen-0002",
					primary: "example.owner_x.small@1",
					spaces: []content.GenerationSpace{
						{ID: "example.owner_x.small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_x"},
					},
					route:     unroutedExisting,
					routed:    false,
					projected: true,
				},
				{
					id:      "gen-0003",
					primary: "example.owner_a.small@1",
					spaces: []content.GenerationSpace{
						{ID: "example.owner_a.small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_a"},
						{ID: "example.owner_b.small@1", Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: "example.owner_b"},
					},
					route:     nil,
					routed:    true,
					projected: true,
				},
				{
					id:      "gen-0004",
					primary: "example.owner_a.small@1",
					spaces: []content.GenerationSpace{
						{ID: "example.owner_a.small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_a"},
						{ID: "example.owner_pdf.small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_pdf"},
						{ID: "example.owner_b.small@1", Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: "example.owner_b"},
					},
					route:     nil,
					routed:    true,
					projected: true,
				},
				{
					id:      "gen-0005",
					primary: "example.owner_a.small@1",
					spaces: []content.GenerationSpace{
						{ID: "example.owner_a.small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_a"},
						{ID: "example.owner_b.small@1", Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: "example.owner_b"},
					},
					route:     customExisting,
					routed:    true,
					projected: true,
				},
			},
		}

		w := activationTestWork("")
		if err := (RoutingStore{}).stageRoutingGenerations(ctx, tx, w); err != nil {
			t.Fatal(err)
		}
		if tx.planRoutingQueries != 1 {
			t.Fatalf("planRoutingQueries = %d, want 1", tx.planRoutingQueries)
		}
		if tx.planArg != "plan-prev" {
			t.Fatalf("planIngestionRouting plan arg = %q, want plan-prev", tx.planArg)
		}
		if tx.upsertExecs != 1 || len(tx.upserts) != 1 {
			t.Fatalf("upsertExecs = %d, want 1", tx.upsertExecs)
		}
		u := tx.upserts[0]
		if u.epoch != "epoch-prep" {
			t.Fatalf("epoch = %q, want epoch-prep", u.epoch)
		}
		wantIDs := []string{"gen-0001", "gen-0002", "gen-0003", "gen-0004", "gen-0005"}
		if !slices.Equal(u.genIDs, wantIDs) {
			t.Fatalf("genIDs = %v, want %v", u.genIDs, wantIDs)
		}
		wantPrimaries := []string{
			"example.owner_a.small@1",
			"example.owner_x.small@1",
			"example.owner_b.small@1",
			"example.owner_b.small@1",
			"example.owner_b.small@1",
		}
		if !slices.Equal(u.spaceIDs, wantPrimaries) {
			t.Fatalf("spaceIDs = %v, want %v", u.spaceIDs, wantPrimaries)
		}
		wantCov := []bool{false, false, true, true, true}
		if !slices.Equal(u.coverageRouted, wantCov) {
			t.Fatalf("coverageRouted = %v, want %v", u.coverageRouted, wantCov)
		}

		// Verify NULL vs non-nil ingestion_routing JSONB entries and real pgx codec round-trip.
		if u.routesJSON[0] != nil {
			t.Fatalf("gen-0001 route = %q, want nil (SQL NULL)", u.routesJSON[0])
		}
		verifyJSONBArrayWireRoundTrip(t, u.routesJSON)
		verifyJSONBArrayWireRoundTrip(t, u.spacesJSON)

		var r2, r3, r4, r5 content.IngestionRouting
		for idx, dst := range map[int]*content.IngestionRouting{1: &r2, 2: &r3, 3: &r4, 4: &r5} {
			if err := json.Unmarshal(u.routesJSON[idx], dst); err != nil {
				t.Fatalf("unmarshal route[%d]: %v", idx, err)
			}
		}
		if r2.Default != "example.owner_x" || len(r2.Routes) != 0 {
			t.Fatalf("gen-0002 route = %+v, want default=example.owner_x", r2)
		}
		wantPlanDelta := content.IngestionRouting{
			Default: "example.owner_b",
			Routes:  map[string]string{"application/pdf": "example.owner_pdf"},
		}
		if !reflect.DeepEqual(r3, wantPlanDelta) {
			t.Fatalf("gen-0003 route = %+v, want %+v", r3, wantPlanDelta)
		}
		if !reflect.DeepEqual(r4, wantPlanDelta) {
			t.Fatalf("gen-0004 route = %+v, want %+v", r4, wantPlanDelta)
		}
		wantCustomDelta := content.IngestionRouting{
			Default: "example.owner_b",
			Routes:  map[string]string{"application/pdf": "example.owner_custom_pdf"},
		}
		if !reflect.DeepEqual(r5, wantCustomDelta) {
			t.Fatalf("gen-0005 route = %+v, want %+v", r5, wantCustomDelta)
		}

		// Verify slices.SortStableFunc space ordering on gen-0001 (multiple served + eval) and gen-0004.
		var sp1, sp4 []content.GenerationSpace
		if err := json.Unmarshal(u.spacesJSON[0], &sp1); err != nil {
			t.Fatal(err)
		}
		gotOrder1 := []string{sp1[0].ID, sp1[1].ID, sp1[2].ID, sp1[3].ID}
		wantOrder1 := []string{"served-first", "served-second", "eval-first", "eval-second"}
		if !slices.Equal(gotOrder1, wantOrder1) {
			t.Fatalf("gen-0001 space order = %v, want %v (stable served-first)", gotOrder1, wantOrder1)
		}
		if err := json.Unmarshal(u.spacesJSON[3], &sp4); err != nil {
			t.Fatal(err)
		}
		gotOrder4 := []string{sp4[0].ID, sp4[1].ID, sp4[2].ID}
		wantOrder4 := []string{"example.owner_pdf.small@1", "example.owner_b.small@1", "example.owner_a.small@1"}
		if !slices.Equal(gotOrder4, wantOrder4) {
			t.Fatalf("gen-0004 space order = %v, want %v (stable served-first)", gotOrder4, wantOrder4)
		}

		if w.cursorGeneration != "gen-0005" || tx.lastCursor != "gen-0005" || tx.lastPhase != "scan" {
			t.Fatalf("cursor/phase = (%q, %q, %q), want (gen-0005, gen-0005, scan)", w.cursorGeneration, tx.lastCursor, tx.lastPhase)
		}
	})

	t.Run("promotion_all_null_routes_skips_plan_lookup", func(t *testing.T) {
		t.Parallel()
		tx := &fakeStageTx{
			generations: []stageGenRow{
				{
					id:      "gen-0001",
					primary: "example.owner_a.small@1",
					spaces: []content.GenerationSpace{
						{ID: "example.owner_a.small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_a"},
						{ID: "example.owner_a.large@1", Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: "example.owner_a"},
					},
					route:  nil,
					routed: true,
				},
				{
					id:      "gen-0002",
					primary: "example.owner_a.small@1",
					spaces: []content.GenerationSpace{
						{ID: "example.owner_a.small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_a"},
						{ID: "example.owner_a.large@1", Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: "example.owner_a"},
					},
					route:  nil,
					routed: true,
				},
			},
		}
		w := &routingWork{
			org:          "org-promo",
			id:           "epoch-promo",
			previousPlan: "plan-prev",
			command:      routing.Command{Kind: routing.KindPromotion, Target: "example.owner_a.large@1"},
			settings: routingSettings{
				Owner:         "example.owner_a",
				PreviousSpace: "example.owner_a.small@1",
			},
		}
		if err := (RoutingStore{}).stageRoutingGenerations(ctx, tx, w); err != nil {
			t.Fatal(err)
		}
		if tx.planRoutingQueries != 0 {
			t.Fatalf("planRoutingQueries = %d, want 0 for promotion", tx.planRoutingQueries)
		}
		if tx.upsertExecs != 1 {
			t.Fatalf("upsertExecs = %d, want 1", tx.upsertExecs)
		}
		u := tx.upserts[0]
		if u.routesJSON[0] != nil || u.routesJSON[1] != nil {
			t.Fatalf("expected all-NULL routesJSON, got %v", u.routesJSON)
		}
		verifyJSONBArrayWireRoundTrip(t, u.routesJSON)
		if !slices.Equal(u.spaceIDs, []string{"example.owner_a.large@1", "example.owner_a.large@1"}) {
			t.Fatalf("promoted primaries = %v, want both example.owner_a.large@1", u.spaceIDs)
		}
	})

	t.Run("empty_batch_advances_to_scan_without_upsert", func(t *testing.T) {
		t.Parallel()
		tx := &fakeStageTx{}
		w := activationTestWork("gen-last")
		if err := (RoutingStore{}).stageRoutingGenerations(ctx, tx, w); err != nil {
			t.Fatal(err)
		}
		if tx.planRoutingQueries != 0 || tx.upsertExecs != 0 || tx.opUpdateExecs != 1 {
			t.Fatalf("counts = (plan=%d, upsert=%d, opUpdate=%d), want (0, 0, 1)",
				tx.planRoutingQueries, tx.upsertExecs, tx.opUpdateExecs)
		}
		if w.cursorGeneration != "gen-last" || tx.lastCursor != "gen-last" || tx.lastPhase != "scan" {
			t.Fatalf("cursor/phase = (%q, %q, %q), want (gen-last, gen-last, scan)", w.cursorGeneration, tx.lastCursor, tx.lastPhase)
		}
	})
}

// Owns paired query-count reduction: O(2N+2) -> O(4) for routed activation
// batches with NULL ingestion_routing and O(N+2) -> O(3) for promotion batches.
func TestStageRoutingGenerationsPairedQueryCountReduction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	makeRows := func(n int) []stageGenRow {
		rows := make([]stageGenRow, n)
		for i := range n {
			rows[i] = stageGenRow{
				id:      fmt.Sprintf("gen-%04d", i+1),
				primary: "example.owner_a.small@1",
				spaces: []content.GenerationSpace{
					{ID: "example.owner_a.small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.owner_a"},
					{ID: "example.owner_b.small@1", Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: "example.owner_b"},
				},
				route:     nil,
				routed:    true,
				projected: true,
			}
		}
		return rows
	}

	for _, n := range []int{1, 16, 64, routingBatch} {
		tx := &fakeStageTx{
			planRouting: content.IngestionRouting{
				Default: "example.owner_a",
				Routes:  map[string]string{"application/pdf": "example.owner_pdf"},
			},
			generations: makeRows(n),
		}
		w := activationTestWork("")
		if err := (RoutingStore{}).stageRoutingGenerations(ctx, tx, w); err != nil {
			t.Fatalf("activation n=%d: %v", n, err)
		}
		legacyQueries := 2*n + 2 // 1 SELECT + N planIngestionRouting + N INSERT + 1 UPDATE
		gotQueries := tx.totalQueries()
		t.Logf("activation batch=%d: legacy_queries=%d batched_queries=%d (plan=%d upsert=%d)",
			n, legacyQueries, gotQueries, tx.planRoutingQueries, tx.upsertExecs)
		if tx.planRoutingQueries != 1 {
			t.Fatalf("n=%d planRoutingQueries = %d, want 1", n, tx.planRoutingQueries)
		}
		if tx.upsertExecs != 1 {
			t.Fatalf("n=%d upsertExecs = %d, want 1", n, tx.upsertExecs)
		}
		if gotQueries != 4 {
			t.Fatalf("n=%d totalQueries = %d, want 4 (legacy=%d)", n, gotQueries, legacyQueries)
		}
		if n > 1 && gotQueries >= legacyQueries {
			t.Fatalf("n=%d expected strict query reduction: got %d vs legacy %d", n, gotQueries, legacyQueries)
		}
		wantPhase := "scan"
		if n == routingBatch {
			wantPhase = "generations"
		}
		wantCursor := fmt.Sprintf("gen-%04d", n)
		if tx.lastPhase != wantPhase || tx.lastCursor != wantCursor || w.cursorGeneration != wantCursor {
			t.Fatalf("n=%d phase/cursor = (%q, %q, %q), want (%q, %q, %q)",
				n, tx.lastPhase, tx.lastCursor, w.cursorGeneration, wantPhase, wantCursor, wantCursor)
		}
	}

	// Paired promotion batch (routingBatch=256): legacy N+2=258 -> 3 queries.
	promoTx := &fakeStageTx{generations: makeRows(routingBatch)}
	promoWork := &routingWork{
		org:          "org-promo",
		id:           "epoch-promo",
		previousPlan: "plan-prev",
		command:      routing.Command{Kind: routing.KindPromotion, Target: "example.owner_b.small@1"},
		settings: routingSettings{
			Owner:         "example.owner_b",
			PreviousSpace: "example.owner_a.small@1",
		},
	}
	if err := (RoutingStore{}).stageRoutingGenerations(ctx, promoTx, promoWork); err != nil {
		t.Fatalf("promotion n=%d: %v", routingBatch, err)
	}
	legacyPromo := routingBatch + 2
	gotPromo := promoTx.totalQueries()
	t.Logf("promotion batch=%d: legacy_queries=%d batched_queries=%d (plan=%d upsert=%d)",
		routingBatch, legacyPromo, gotPromo, promoTx.planRoutingQueries, promoTx.upsertExecs)
	if promoTx.planRoutingQueries != 0 || promoTx.upsertExecs != 1 || gotPromo != 3 {
		t.Fatalf("promotion counts = (plan=%d upsert=%d total=%d), want (0, 1, 3)",
			promoTx.planRoutingQueries, promoTx.upsertExecs, gotPromo)
	}
}

// Owns real PostgreSQL UNNEST upsert of routing_generation_settings with NULL
// and non-nil jsonb[], ON CONFLICT DO UPDATE replay, CoverageError zero-partial
// writes, and O(1) SQL RTT count on a multi-generation batch.
func TestStageRoutingGenerationsPostgresBatch(t *testing.T) {
	if IsolatedAdapterDatabases() {
		t.Parallel()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	tracer := &routingRTTTracer{}
	traced := tracedPool(t, ctx, pool, tracer)

	const (
		org     = "org-stage-gen"
		planA   = "plan-stage-a"
		pluginA = "example.stage_a"
		pluginB = "example.stage_b"
		spaceA  = "example.stage_a.small@1"
		spaceB  = "example.stage_b.small@1"
	)
	regA, _ := testPluginRegistration(t, pluginA, spaceA, "example.stage_a.large@1")
	regB, _ := testPluginRegistration(t, pluginB, spaceB, "example.stage_b.large@1")
	ps := PluginStore{Pool: pool}
	if _, _, err := ps.RegisterPlugin(ctx, regA, "stage-reg-a"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ps.RegisterPlugin(ctx, regB, "stage-reg-b"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO pipeline_plans(id) VALUES($1)`, planA); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO pipeline_plan_roles(plan_id,role,registration_id) VALUES($1,'ingestion',$2)`, planA, regA.ID); err != nil {
		t.Fatal(err)
	}

	spacesRaw, _ := json.Marshal([]content.GenerationSpace{
		{ID: spaceA, Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: pluginA},
		{ID: spaceB, Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: pluginB},
	})
	const batchSize = 64
	for i := 1; i <= batchSize; i++ {
		genID := fmt.Sprintf("gen-%04d", i)
		// Only one generation may have active=true (one_active_projection);
		// gen-0001 stays unrouted (NULL ingestion_routing preserved), gen-0002
		// is active, and gen-0003..0064 are routed via corpus_projection_routes.
		active := i == 2
		if _, err := pool.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,active,space_id,source_namespace_projected,spaces,spaces_projected,ingestion_routing,coverage_routed)
			VALUES($1,'StageBatch','v1',$2,$3,true,$4,true,NULL,false)`,
			genID, active, spaceA, spacesRaw); err != nil {
			t.Fatal(err)
		}
		if i >= 3 {
			corpusID := fmt.Sprintf("corpus-stage-%04d", i)
			if _, err := pool.Exec(ctx, `INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval) VALUES($1,$2,$3,'{}','Stage Batch','{}')`,
				org, corpusID, "k-"+corpusID); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES($1,$2,$3)`,
				org, corpusID, genID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO routing_operations(organization,id,kind,request_key,request,state,phase) VALUES($1,'op-stage','activation','k1','{}','running','generations')`, org); err != nil {
		t.Fatal(err)
	}

	w := &routingWork{
		org:          org,
		id:           "op-stage",
		previousPlan: planA,
		command:      routing.Command{Kind: routing.KindActivation, Target: regB.ID},
		settings: routingSettings{
			PreviousRouting: &content.IngestionRouting{Default: pluginA},
			Routing:         &content.IngestionRouting{Default: pluginB},
			Spaces: []content.RegisteredSpace{
				{ID: spaceA, OwnerPluginID: pluginA, Role: content.SpaceEvaluation, Metric: "cosine"},
				{ID: spaceB, OwnerPluginID: pluginB, Role: content.SpaceServed, Metric: "cosine"},
			},
		},
	}

	tx, err := traced.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	tracer.reset()
	if err := (RoutingStore{Pool: traced}).stageRoutingGenerations(ctx, tx, w); err != nil {
		t.Fatal(err)
	}
	stats := tracer.take()
	t.Logf("stageRoutingGenerations Postgres batch=%d: sqlRTTs=%d", batchSize, stats.sqlRTTs)
	if stats.sqlRTTs != 4 {
		t.Fatalf("sqlRTTs = %d, want 4 (1 SELECT + 1 planIngestionRouting + 1 UNNEST upsert + 1 UPDATE)", stats.sqlRTTs)
	}

	// Verify NULL ingestion_routing for gen-0001 and non-nil JSONB for gen-0002..0064.
	var totalRows, nullRoutes, nonNullRoutes int
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE ingestion_routing IS NULL), count(*) FILTER (WHERE ingestion_routing IS NOT NULL) FROM routing_generation_settings WHERE epoch=$1`, w.id).Scan(&totalRows, &nullRoutes, &nonNullRoutes); err != nil {
		t.Fatal(err)
	}
	if totalRows != batchSize || nullRoutes != 1 || nonNullRoutes != batchSize-1 {
		t.Fatalf("stored rows = (total=%d null=%d nonNull=%d), want (%d, 1, %d)",
			totalRows, nullRoutes, nonNullRoutes, batchSize, batchSize-1)
	}

	// Verify ON CONFLICT(epoch,generation_id) DO UPDATE idempotency on replay.
	w.cursorGeneration = ""
	if err := (RoutingStore{Pool: traced}).stageRoutingGenerations(ctx, tx, w); err != nil {
		t.Fatalf("replay failed: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// Verify CoverageError aborts with ZERO rows written to routing_generation_settings.
	if _, err := pool.Exec(ctx, `UPDATE projection_generations SET spaces_projected=false WHERE id='gen-0010'`); err != nil {
		t.Fatal(err)
	}
	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback(ctx)
	w.cursorGeneration = ""
	err = (RoutingStore{Pool: pool}).stageRoutingGenerations(ctx, tx2, w)
	var covErr *registry.CoverageError
	if !errors.As(err, &covErr) {
		t.Fatalf("err = %v, want *registry.CoverageError", err)
	}
	var partialCount int
	if err := tx2.QueryRow(ctx, `SELECT count(*) FROM routing_generation_settings WHERE epoch=$1`, w.id).Scan(&partialCount); err != nil {
		t.Fatal(err)
	}
	if partialCount != 0 {
		t.Fatalf("partial routing_generation_settings rows on CoverageError = %d, want 0", partialCount)
	}
}
