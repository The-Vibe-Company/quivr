package weaviate

import (
	"strconv"
	"strings"
	"sync"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

type vectorNames struct {
	primary, crop string
}

// VectorName returns the primary graph of a recorded space. Generations
// built before named spaces and the unconfigured built-in space share the
// legacy graph. Build and runtime settings never enter a graph's identity.
func (s *Store) VectorName(g content.Generation, space string) string {
	return s.namesForSpace(g, space).primary
}

func generationSpace(g content.Generation, space string) *content.GenerationSpace {
	for i := range g.Spaces {
		if g.Spaces[i].ID == space {
			return &g.Spaces[i]
		}
	}
	return nil
}

// vectorIdentity includes exactly the settings encoded by the two historical
// name formats. An absent index or crop differs from one with empty settings.
type vectorIdentity struct {
	space, quantization, cropQuantization string
	rescoreLimit                          int
	indexed, cropped                      bool
}

func (s *Store) namesForSpace(g content.Generation, space string) vectorNames {
	if !g.SpacesProjected {
		return vectorNames{primary: legacyVector}
	}
	sp := generationSpace(g, space)
	if (sp == nil || sp.Index == nil) && space == s.LegacySpace {
		return vectorNames{primary: legacyVector}
	}
	if sp == nil {
		// A requested space outside the generation never enters the memo.
		return vectorNames{primary: vectorIdentity{space: space}.primary()}
	}
	key := vectorIdentity{space: sp.ID}
	if index := sp.Index; index != nil {
		key.indexed = true
		key.quantization = index.Quantization
		key.rescoreLimit = index.RescoreLimit
		if g.ModalityProjected && index.Crop != nil {
			key.cropped = true
			key.cropQuantization = index.Crop.Quantization
		}
	}
	memo := &s.vectorNames
	memo.mu.RLock()
	names, ok := memo.entries[key]
	full := len(memo.entries) >= maxCachedVectorNames
	memo.mu.RUnlock()
	if ok {
		return names
	}
	names = vectorNames{primary: key.primary(), crop: cropVectorName(g, space)}
	if !full {
		memo.remember(key, names)
	}
	return names
}

func (k vectorIdentity) primary() string {
	if !k.indexed {
		return "s_" + content.Hash([]byte("quivr/named-vector/v1\x00" + k.space))[:24]
	}
	// Keep the historical rescore limit even when runtime tuning changes.
	key := "quivr/named-vector/v2\x00" + k.space + "\x00" + k.quantization + "\x00" + strconv.Itoa(k.rescoreLimit)
	if k.cropped {
		// The primary graph of a crop tier must never share a name with
		// a graph that also holds its labelled regions.
		key += "\x00crop\x00" + k.cropQuantization
	}
	return "s_" + content.Hash([]byte(key))[:24]
}

// The deployment usually has only a handful of graph definitions. Keep
// their bounded, immutable names separate from schema confirmation, which
// belongs to a specific collection and follows a successful readback.
type vectorNameMemo struct {
	mu      sync.RWMutex
	entries map[vectorIdentity]vectorNames
}

const maxCachedVectorNames = 256

func (m *vectorNameMemo) remember(key vectorIdentity, names vectorNames) {
	// Ignore exceptionally large descriptors and leave the working set
	// intact when full. A missed entry only costs the original hashes.
	const maxKeyBytes = 512
	if len(key.space)+len(key.quantization)+len(key.cropQuantization) > maxKeyBytes {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.entries) >= maxCachedVectorNames {
		return
	}
	if m.entries == nil {
		m.entries = make(map[vectorIdentity]vectorNames)
	}
	// Do not retain larger backing strings from the generation snapshot.
	key.space = strings.Clone(key.space)
	key.quantization = strings.Clone(key.quantization)
	key.cropQuantization = strings.Clone(key.cropQuantization)
	m.entries[key] = names
}
