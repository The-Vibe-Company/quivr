package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/registry"
	"github.com/jackc/pgx/v5"
)

// currentServingRecipe returns the active registration's recipe only when it
// can serve this generation's primary. A retired model waits for rebuild;
// dispatching a current-plan job into that old space would recreate retries.
const currentServingRecipeSQL = `SELECT pr.id,pr.plugin_id,pr.version,pr.endpoint,pr.manifest_digest,pr.manifest,pr.settings,COALESCE(rr.ingestion_recipe,''),rr.ingestion_provenance
 FROM record_versions v JOIN accepted_revisions ar ON (ar.organization,ar.record_id,ar.slot)=(v.organization,v.record_id,v.slot)
 JOIN ` + effectiveGenerationsSQL + ` g ON g.id=$3 JOIN active_pipeline_plan a ON true
 JOIN plugin_registrations pr ON pr.plugin_id=COALESCE(g.ingestion_routing->'routes'->>COALESCE(NULLIF(ar.source_media_type,''),'text/plain'),g.ingestion_routing->>'default','')
 JOIN pipeline_plan_roles rr ON rr.plan_id=a.plan_id AND rr.registration_id=pr.id AND rr.role='ingestion:'||pr.plugin_id
 WHERE v.organization=$1 AND v.id=$2`

func currentServingRecipe(ctx context.Context, q querier, org, versionID string, g content.Generation) (string, error) {
	var row servingRecipeRow
	err := q.QueryRow(ctx, currentServingRecipeSQL, org, versionID, g.ID).Scan(row.destinations(nil)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return row.recipeFor(&g, nil)
}

type servingRegistration struct {
	registrationID, pluginID, regVersion string
	endpoint, manifestDigest             string
	manifest, settings                   []byte
}

func (r *servingRegistration) pin() (*plugins.Pin, error) {
	registration := registry.Registration{
		ID: r.registrationID, PluginID: r.pluginID, Version: r.regVersion, Endpoint: r.endpoint,
		ManifestDigest: r.manifestDigest, Manifest: r.manifest,
	}
	if err := json.Unmarshal(r.settings, &registration.Settings); err != nil {
		return nil, err
	}
	return registration.Pin()
}

type servingRecipeRow struct {
	servingRegistration
	recipe     string
	provenance []byte
}

// The grouped query prefixes the same registration columns with the
// input ordinal. Scan it together with the registration in one pass.
func (r *servingRecipeRow) destinations(ordinal *int) []any {
	dest := []any{ordinal, &r.registrationID, &r.pluginID, &r.regVersion, &r.endpoint, &r.manifestDigest, &r.manifest, &r.settings, &r.recipe, &r.provenance}
	if ordinal == nil {
		dest = dest[1:]
	}
	return dest
}

type servingRecipe struct {
	owner, recipe string
	spaces        []plugins.EnabledSpace
}

// Registrations are immutable within one query result. Cache the
// validated definition only: the routing decision still belongs to g.
func (r *servingRecipeRow) recipeFor(g *content.Generation, byID map[string]servingRecipe) (string, error) {
	recipe, ok := byID[r.registrationID]
	if !ok {
		var err error
		if recipe, err = r.resolve(); err != nil {
			return "", err
		}
		if byID != nil {
			byID[r.registrationID] = recipe
		}
	}
	return recipe.forGeneration(g), nil
}

func (r *servingRecipeRow) resolve() (servingRecipe, error) {
	pin, err := r.pin()
	if err != nil {
		return servingRecipe{}, err
	}
	if r.recipe != "" {
		pin.IngestionDerivation = &plugins.IngestionDerivation{Recipe: r.recipe, Provenance: r.provenance}
	}
	return servingRecipe{owner: r.pluginID, recipe: registry.IngestionRecipe(pin), spaces: pin.EnabledSpaces()}, nil
}

// A legacy primary alone cannot authorize a historical handoff. Even
// two members on the same registration may serve different spaces.
func (r servingRecipe) forGeneration(g *content.Generation) string {
	primary := g.ServedFor(r.owner)
	for i := range g.Spaces {
		sp := &g.Spaces[i]
		if sp.ID != primary || sp.OwnerPluginID != r.owner || sp.Role != content.SpaceServed {
			continue
		}
		for _, enabled := range r.spaces {
			if enabled.Key == primary {
				return r.recipe
			}
		}
		break
	}
	return ""
}
