package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/jackc/pgx/v5/pgxpool"
)

// VectorIndexSetting is how the search index stores a space's vectors. An
// omitted space setting takes the deployment's, except that a space set to
// "none" has nothing to rescore. A limit of -1 rescores the whole shortlist.
// Zero disables RQ-8 and RQ-4 rescoring or uses the RQ-1 default. EF of -1 selects
// dynamic ef. Zero uses Weaviate's default for EF and the dynamic ef settings.
// MaxConnections, EFConstruction, FlatSearchCutoff, and VectorCacheMaxObjects
// shape newly created graphs only; zero or omitted keeps the index default.
type VectorIndexSetting struct {
	Quantization    string `json:"quantization,omitempty"`
	RescoreLimit    *int   `json:"rescore_limit,omitempty"`
	EF              *int   `json:"ef,omitempty"`
	DynamicEFMin    *int   `json:"dynamic_ef_min,omitempty"`
	DynamicEFMax    *int   `json:"dynamic_ef_max,omitempty"`
	DynamicEFFactor *int   `json:"dynamic_ef_factor,omitempty"`

	MaxConnections        *int `json:"max_connections,omitempty"`
	EFConstruction        *int `json:"ef_construction,omitempty"`
	FlatSearchCutoff      *int `json:"flat_search_cutoff,omitempty"`
	VectorCacheMaxObjects *int `json:"vector_cache_max_objects,omitempty"`

	// ShardCount splits each tenant-backed generation built from now on into
	// that many virtual sub-tenants (2 to content.MaxShardCount); 0 or 1 keeps
	// one tenant. It is deployment-wide: a generation's spaces share their
	// objects, so a space override cannot set it.
	ShardCount *int `json:"shard_count,omitempty"`

	// Crop stores the vectors of segments with an image region label
	// (visual crops) of generations built from now on under a second graph
	// with these settings, rq-8 when its quantization is omitted. A space
	// override's crop replaces the deployment's. Omitted keeps one graph.
	Crop *VectorIndexSetting `json:"crop,omitempty"`
}

// VectorIndexConfig is the deployment's vector index setting, rq-8 when
// omitted, with overrides by space id ("<id>" or "<id>@<version>"). RQ
// rescoring and HNSW query controls apply to existing indexes. A change in
// quantization applies to newly built generations.
type VectorIndexConfig struct {
	VectorIndexSetting
	Spaces map[string]VectorIndexSetting `json:"spaces,omitempty"`
}

// For is the index setting of a space, by its registry key or declared id.
func (c VectorIndexConfig) For(key, id string) content.VectorIndex {
	out := content.DefaultVectorIndex
	// One shard is one tenant: record nothing, as for a generation built
	// before shard counts. Invalid counts stay for Validate to refuse.
	if c.ShardCount != nil && *c.ShardCount != 1 {
		out.ShardCount = *c.ShardCount
	}
	override := c.override(key, id)
	var rescore *int
	for _, setting := range []VectorIndexSetting{c.VectorIndexSetting, override} {
		if setting.Quantization != "" {
			out.Quantization = setting.Quantization
		}
		if setting.RescoreLimit != nil {
			rescore = setting.RescoreLimit
		}
		if setting.EF != nil {
			out.EF = *setting.EF
		}
		if setting.DynamicEFMin != nil {
			out.DynamicEFMin = *setting.DynamicEFMin
		}
		if setting.DynamicEFMax != nil {
			out.DynamicEFMax = *setting.DynamicEFMax
		}
		if setting.DynamicEFFactor != nil {
			out.DynamicEFFactor = *setting.DynamicEFFactor
		}
		if setting.MaxConnections != nil {
			out.MaxConnections = *setting.MaxConnections
		}
		if setting.EFConstruction != nil {
			out.EFConstruction = *setting.EFConstruction
		}
		if setting.FlatSearchCutoff != nil {
			out.FlatSearchCutoff = *setting.FlatSearchCutoff
		}
		if setting.VectorCacheMaxObjects != nil {
			out.VectorCacheMaxObjects = *setting.VectorCacheMaxObjects
		}
	}
	if override.Quantization == content.QuantizationNone && override.RescoreLimit == nil {
		rescore = nil
	}
	if rescore != nil {
		out.RescoreLimit = *rescore
	} else if out.Quantization != content.QuantizationRQ8 && out.Quantization != content.QuantizationRQ4 {
		out.RescoreLimit = 0
	}
	crop := c.Crop
	if override.Crop != nil {
		crop = override.Crop
	}
	if crop != nil {
		// A crop setting resolves alone: it inherits nothing from the
		// primary graph's. Invalid nested settings stay for Validate.
		index := VectorIndexConfig{VectorIndexSetting: *crop}.For("", "")
		out.Crop = &index
	}
	return out
}

func (c VectorIndexConfig) forKey(key string) content.VectorIndex {
	if builtin := BuiltinSpace(); key == builtin.ID {
		return c.For(key, builtin.Name)
	}
	id, _, _ := strings.Cut(key, "@")
	return c.For(key, id)
}

// projectionSpaces records a new graph's index format, HNSW build settings,
// and fallback rescore limit. The deployment separately supplies query
// controls to Weaviate.
func (cfg Config) projectionSpaces(pins *plugins.PinSet) []content.RegisteredSpace {
	spaces := cfg.DeploymentSpaces(pins)
	for i := range spaces {
		index := spaces[i].Index
		index.InitialRescoreLimit = index.RescoreLimit
		index.RescoreLimit = 0
		index.EF = 0
		index.DynamicEFMin = 0
		index.DynamicEFMax = 0
		index.DynamicEFFactor = 0
		if crop := index.Crop; crop != nil {
			crop.InitialRescoreLimit = crop.RescoreLimit
			crop.RescoreLimit = 0
			crop.EF = 0
			crop.DynamicEFMin = 0
			crop.DynamicEFMax = 0
			crop.DynamicEFFactor = 0
		}
	}
	return spaces
}

// vectorSchemaLock serializes Weaviate class updates across API and worker
// processes. Weaviate replaces the full array of named-vector settings on PUT.
func vectorSchemaLock(pool *pgxpool.Pool) func(context.Context, string) (func(), error) {
	return func(ctx context.Context, collection string) (func(), error) {
		acquire, cancelAcquire := context.WithTimeout(ctx, 15*time.Second)
		defer cancelAcquire()
		tx, err := pool.Begin(acquire)
		if err != nil {
			return nil, err
		}
		release := func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			_ = tx.Rollback(cleanup)
		}
		// Keep the lock through the bounded Weaviate requests even when the
		// pool's normal SQL timeout is shorter than a schema round trip.
		if _, err := tx.Exec(acquire, "SET LOCAL transaction_timeout = 0; SET LOCAL idle_in_transaction_session_timeout = 0"); err != nil {
			release()
			return nil, err
		}
		if _, err := tx.Exec(acquire, `SELECT pg_advisory_xact_lock(hashtextextended('quivr.weaviate.vector-config:' || $1, 0))`, collection); err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
}

func (c VectorIndexConfig) override(key, id string) VectorIndexSetting {
	if setting, ok := c.Spaces[key]; ok {
		return setting
	}
	return c.Spaces[id]
}

// Validate refuses a deployment setting or override that resolves to an
// invalid index.
func (c VectorIndexConfig) Validate() error {
	if c.Crop != nil && c.Crop.ShardCount != nil {
		return errors.New("crop.shard_count is not supported; a crop tier shares its generation's sub-tenants")
	}
	if err := c.For("", "").Validate(); err != nil {
		return err
	}
	spaces := make([]string, 0, len(c.Spaces))
	for space := range c.Spaces {
		spaces = append(spaces, space)
	}
	sort.Strings(spaces)
	for _, space := range spaces {
		if c.Spaces[space].ShardCount != nil {
			return fmt.Errorf("space %s: shard_count is deployment-wide; set vector_index.shard_count", space)
		}
		if crop := c.Spaces[space].Crop; crop != nil && crop.ShardCount != nil {
			return fmt.Errorf("space %s: crop.shard_count is not supported; a crop tier shares its generation's sub-tenants", space)
		}
		if err := c.For(space, space).Validate(); err != nil {
			return fmt.Errorf("space %s: %w", space, err)
		}
	}
	return nil
}
