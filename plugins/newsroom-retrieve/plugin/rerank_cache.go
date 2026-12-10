package plugin

import (
	"crypto/sha256"
	"hash"
	"time"
)

// rerankMissSlot maps a cache-miss position in the caller's document slice
// to its deduplicated surrogate index in the upstream reranker batch.
type rerankMissSlot struct {
	resultIndex int
	uniqueIndex int
}

// rerankUniqueMiss identifies one distinct uncached surrogate digest to score
// upstream and publish into the organization-scoped pairCache.
type rerankUniqueMiss struct {
	doc [sha256.Size]byte
}

// rerankMissPlan collects and deduplicates cache misses for one scoreDocuments
// call. Allocated lazily on the first cache miss so warm cache hits perform
// zero extra heap allocations.
type rerankMissPlan struct {
	slots  []rerankMissSlot
	unique []rerankUniqueMiss
	docs   []string
	byDoc  map[[sha256.Size]byte]int
	batch  hash.Hash
}

func newRerankMissPlan(capacity int) *rerankMissPlan {
	return &rerankMissPlan{
		slots:  make([]rerankMissSlot, 0, capacity),
		unique: make([]rerankUniqueMiss, 0, capacity),
		docs:   make([]string, 0, capacity),
		byDoc:  make(map[[sha256.Size]byte]int, capacity),
		batch:  sha256.New(),
	}
}

// add records an uncached surrogate at resultIndex. Identical surrogates in
// the same batch map to the first unique miss slot so the reranker scores each
// distinct (query, surrogate) pair at most once and merges scores back in
// exact original order.
func (p *rerankMissPlan) add(resultIndex int, digest [sha256.Size]byte, doc string) {
	uniqueIdx, seen := p.byDoc[digest]
	if !seen {
		uniqueIdx = len(p.unique)
		p.byDoc[digest] = uniqueIdx
		p.unique = append(p.unique, rerankUniqueMiss{doc: digest})
		p.docs = append(p.docs, doc)
		p.batch.Write(digest[:])
	}
	p.slots = append(p.slots, rerankMissSlot{
		resultIndex: resultIndex,
		uniqueIndex: uniqueIdx,
	})
}

func (p *rerankMissPlan) batchDigest() [sha256.Size]byte {
	var out [sha256.Size]byte
	p.batch.Sum(out[:0])
	return out
}

// apply merges deduplicated upstream scores back into dst in exact original
// shortlist order, fanning shared scores out to any duplicate positions.
func (p *rerankMissPlan) apply(dst rerankScores, fresh rerankScores) {
	for _, slot := range p.slots {
		dst.Prob[slot.resultIndex] = fresh.Prob[slot.uniqueIndex]
		dst.Raw[slot.resultIndex] = fresh.rawAt(slot.uniqueIndex)
	}
}

// populatePairCacheLocked stores each distinct upstream miss score once under
// the organization-scoped pairKey. Caller must hold c.mu.
func populatePairCacheLocked(
	c *pairCache,
	base pairKey,
	unique []rerankUniqueMiss,
	fresh rerankScores,
	now time.Time,
	ttl time.Duration,
	capacity int,
) {
	for i, miss := range unique {
		cacheKey := base
		cacheKey.doc = miss.doc
		score := pairScore{prob: fresh.Prob[i], raw: fresh.rawAt(i)}
		c.putLocked(cacheKey, score, now, ttl, capacity)
	}
}
