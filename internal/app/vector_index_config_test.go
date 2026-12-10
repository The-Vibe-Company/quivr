package app

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// Literal external keys and omission own the vector index setting a
// deployment registers with its spaces.
func TestVectorIndexConfiguration(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  content.VectorIndex
		valid bool
	}{
		{`{}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1}, true},
		{`{"vector_index":{"rescore_limit":40}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: 40}, true},
		{`{"vector_index":{"rescore_limit":-1,"dynamic_ef_min":100,"dynamic_ef_max":300,"dynamic_ef_factor":4}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1, DynamicEFMin: 100, DynamicEFMax: 300, DynamicEFFactor: 4}, true},
		{`{"vector_index":{"dynamic_ef_min":80,"dynamic_ef_max":300,"dynamic_ef_factor":4,"spaces":{"quivr.e5_small":{"dynamic_ef_factor":0,"dynamic_ef_max":150}}}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1, DynamicEFMin: 80, DynamicEFMax: 150}, true},
		{`{"vector_index":{"rescore_limit":200,"ef":128}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: 200, EF: 128}, true},
		{`{"vector_index":{"ef":-1}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1, EF: -1}, true},
		{`{"vector_index":{"ef":256,"spaces":{"quivr.e5_small":{"ef":0}}}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1}, true},
		{`{"vector_index":{"quantization":"none","ef":128}}`, content.VectorIndex{Quantization: "none", EF: 128}, true},
		{`{"vector_index":{"quantization":"rq-1"}}`, content.VectorIndex{Quantization: "rq-1"}, true},
		{`{"vector_index":{"quantization":"rq-1","rescore_limit":512,"spaces":{"quivr.e5_small":{"quantization":"rq-8"}}}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: 512}, true},
		{`{"vector_index":{"rescore_limit":64,"spaces":{"quivr.e5_small":{"quantization":"none"}}}}`, content.VectorIndex{Quantization: "none"}, true},
		{`{"vector_index":{"rescore_limit":64,"spaces":{"quivr.e5_small":{"rescore_limit":0}}}}`, content.VectorIndex{Quantization: "rq-8"}, true},
		{`{"vector_index":{"spaces":{"another.space":{"quantization":"rq-1"}}}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1}, true},
		{`{"vector_index":{"quantization":"rq-4"}}`, content.VectorIndex{Quantization: "rq-4", RescoreLimit: -1}, true},
		{`{"vector_index":{"spaces":{"quivr.e5_small":{"quantization":"rq-4","rescore_limit":40}}}}`, content.VectorIndex{Quantization: "rq-4", RescoreLimit: 40}, true},
		{`{"vector_index":{"shard_count":0}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1}, true},
		{`{"vector_index":{"shard_count":1}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1}, true},
		{`{"vector_index":{"shard_count":8,"spaces":{"quivr.e5_small":{"quantization":"rq-4"}}}}`, content.VectorIndex{Quantization: "rq-4", RescoreLimit: -1, ShardCount: 8}, true},
		{`{"vector_index":{"shard_count":64}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1, ShardCount: 64}, true},
		{`{"vector_index":{"shard_count":-1}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"shard_count":65}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"spaces":{"quivr.e5_small":{"shard_count":4}}}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"spaces":{"another.space":{"shard_count":1}}}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"quantization":"none","rescore_limit":20}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"quantization":"none","rescore_limit":-1}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"spaces":{"another.space":{"rescore_limit":-2}}}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"dynamic_ef_factor":-1}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"dynamic_ef_min":-10}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"dynamic_ef_max":-10}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"dynamic_ef_min":4097,"dynamic_ef_max":4097}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"dynamic_ef_max":4097}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"dynamic_ef_factor":4097}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"dynamic_ef_min":80,"dynamic_ef_max":79}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"dynamic_ef_min":80,"dynamic_ef_max":80,"dynamic_ef_factor":1}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1, DynamicEFMin: 80, DynamicEFMax: 80, DynamicEFFactor: 1}, true},
		{`{"vector_index":{"dynamic_ef_max":99}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"dynamic_ef_min":501}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"ef":-2}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"ef":4097}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"spaces":{"another.space":{"ef":5000}}}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"quantization":"rq-1","max_connections":16,"ef_construction":96,"flat_search_cutoff":15000,"vector_cache_max_objects":3000000000}}`, content.VectorIndex{Quantization: "rq-1", MaxConnections: 16, EFConstruction: 96, FlatSearchCutoff: 15000, VectorCacheMaxObjects: 3_000_000_000}, true},
		{`{"vector_index":{"max_connections":16,"spaces":{"quivr.e5_small":{"max_connections":0,"ef_construction":64}}}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1, EFConstruction: 64}, true},
		{`{"vector_index":{"max_connections":3}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"max_connections":257}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"ef_construction":3}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"ef_construction":4097}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"flat_search_cutoff":-1}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"flat_search_cutoff":100000001}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"spaces":{"another.space":{"vector_cache_max_objects":-1}}}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"quantization":"rq-4","max_connections":24,"crop":{"quantization":"rq-1","max_connections":16}}}`, content.VectorIndex{Quantization: "rq-4", RescoreLimit: -1, MaxConnections: 24, Crop: &content.VectorIndex{Quantization: "rq-1", MaxConnections: 16}}, true},
		{`{"vector_index":{"crop":{"quantization":"rq-1"},"spaces":{"quivr.e5_small":{"crop":{"ef_construction":64}}}}}`, content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1, Crop: &content.VectorIndex{Quantization: "rq-8", RescoreLimit: -1, EFConstruction: 64}}, true},
		{`{"vector_index":{"crop":{"quantization":"rq-2"}}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"crop":{"shard_count":4}}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"crop":{"shard_count":1}}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"spaces":{"another.space":{"crop":{"shard_count":0}}}}}`, content.VectorIndex{}, false},
		{`{"vector_index":{"spaces":{"another.space":{"crop":{"crop":{}}}}}}`, content.VectorIndex{}, false},
	} {
		var cfg Config
		if err := json.Unmarshal([]byte(tc.input), &cfg); err != nil {
			t.Fatal(err)
		}
		err := cfg.VectorIndex.Validate()
		if (err == nil) != tc.valid {
			t.Fatalf("config %s: error %v, want valid=%v", tc.input, err, tc.valid)
		}
		if !tc.valid {
			continue
		}
		spaces := cfg.DeploymentSpaces(nil)
		if len(spaces) != 1 || spaces[0].Index == nil || !reflect.DeepEqual(*spaces[0].Index, tc.want) {
			t.Fatalf("config %s: registered %+v, want index %+v", tc.input, spaces, tc.want)
		}
	}
}

func TestVectorIndexRuntimeAndProjectionSettings(t *testing.T) {
	var cfg Config
	const settings = `{"vector_index":{"rescore_limit":0,"spaces":{"example.space":{"rescore_limit":128},"example.space@2":{"rescore_limit":64,"dynamic_ef_factor":6},"quivr.e5_small":{"rescore_limit":256,"dynamic_ef_max":300,"max_connections":24,"vector_cache_max_objects":1000000,"crop":{"quantization":"rq-1","rescore_limit":64,"ef":128,"max_connections":16}}}}}`
	if err := json.Unmarshal([]byte(settings), &cfg); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]content.VectorIndex{
		"example.space@1": {Quantization: "rq-8", RescoreLimit: 128},
		"example.space@2": {Quantization: "rq-8", RescoreLimit: 64, DynamicEFFactor: 6},
		BuiltinSpace().ID: {Quantization: "rq-8", RescoreLimit: 256, DynamicEFMax: 300, MaxConnections: 24, VectorCacheMaxObjects: 1_000_000,
			Crop: &content.VectorIndex{Quantization: "rq-1", RescoreLimit: 64, EF: 128, MaxConnections: 16}},
	} {
		if got := cfg.VectorIndex.forKey(key); !reflect.DeepEqual(got, want) {
			t.Errorf("runtime index for %q = %+v, want %+v", key, got, want)
		}
	}
	registered := cfg.projectionSpaces(nil)
	want := content.VectorIndex{Quantization: "rq-8", InitialRescoreLimit: 256, MaxConnections: 24, VectorCacheMaxObjects: 1_000_000,
		Crop: &content.VectorIndex{Quantization: "rq-1", InitialRescoreLimit: 64, MaxConnections: 16}}
	if len(registered) != 1 || registered[0].Index == nil || !reflect.DeepEqual(*registered[0].Index, want) {
		t.Fatalf("registered %+v, want recorded index %+v", registered, want)
	}
}
