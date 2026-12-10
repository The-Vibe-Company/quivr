package retrieval

import (
	"cmp"
	"slices"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

type candidateRankKey struct {
	generationID string
	segmentID    string
}

const candidateRankLinearLimit = 12

// compareJoinedSlash returns cmp.Compare(a1+"/"+a2, b1+"/"+b2) without
// allocating concatenated strings.
func compareJoinedSlash(a1, a2, b1, b2 string) int {
	if a1 == b1 {
		return cmp.Compare(a2, b2)
	}
	n := min(len(a1), len(b1))
	if a1[:n] != b1[:n] {
		return cmp.Compare(a1[:n], b1[:n])
	}
	la, lb := len(a1)+1+len(a2), len(b1)+1+len(b2)
	m := min(la, lb)
	for i := n; i < m; i++ {
		var ca, cb byte
		if i < len(a1) {
			ca = a1[i]
		} else if i == len(a1) {
			ca = '/'
		} else {
			ca = a2[i-len(a1)-1]
		}
		if i < len(b1) {
			cb = b1[i]
		} else if i == len(b1) {
			cb = '/'
		} else {
			cb = b2[i-len(b1)-1]
		}
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
	}
	return cmp.Compare(la, lb)
}

func compareCandidateRank(a, b content.Candidate) int {
	if c := cmp.Compare(b.Score, a.Score); c != 0 {
		return c
	}
	if c := cmp.Compare(a.SegmentID, b.SegmentID); c != 0 {
		return c
	}
	return compareJoinedSlash(a.GenerationID, a.VersionID, b.GenerationID, b.VersionID)
}

func normalizeCandidateRanksWithSlash(rows []content.Candidate) []content.Candidate {
	out := make([]content.Candidate, 0, len(rows))
	seen := make(map[string]int, len(rows))
	for i := range rows {
		row := &rows[i]
		key := row.GenerationID + "/" + row.SegmentID
		if idx, ok := seen[key]; !ok {
			seen[key] = len(out)
			out = append(out, *row)
		} else if row.Score > out[idx].Score {
			out[idx] = *row
		}
	}
	slices.SortFunc(out, compareCandidateRank)
	for i := range out {
		out[i].Score = 1 / float64(60+i+1)
	}
	return out
}

// NormalizeCandidateRanks puts independent index partitions on the existing
// reciprocal-rank scale before they are merged. Raw BM25 and hybrid scores
// describe different populations. The retrieval plugin still ranks the hits.
// It keeps each generation/segment's best object and leaves rows unchanged.
func NormalizeCandidateRanks(rows []content.Candidate) []content.Candidate {
	if len(rows) == 0 {
		return []content.Candidate{}
	}
	if len(rows) == 1 {
		row := rows[0]
		row.Score = 1 / float64(61)
		return []content.Candidate{row}
	}
	out := make([]content.Candidate, 0, len(rows))
	if len(rows) <= candidateRankLinearLimit {
		for i := range rows {
			row := &rows[i]
			if strings.IndexByte(row.GenerationID, '/') >= 0 {
				return normalizeCandidateRanksWithSlash(rows)
			}
			found := false
			for j := range out {
				if out[j].GenerationID == row.GenerationID && out[j].SegmentID == row.SegmentID {
					if row.Score > out[j].Score {
						out[j] = *row
					}
					found = true
					break
				}
			}
			if !found {
				out = append(out, *row)
			}
		}
	} else {
		seen := make(map[candidateRankKey]int, len(rows))
		for i := range rows {
			row := &rows[i]
			if strings.IndexByte(row.GenerationID, '/') >= 0 {
				return normalizeCandidateRanksWithSlash(rows)
			}
			key := candidateRankKey{generationID: row.GenerationID, segmentID: row.SegmentID}
			if idx, ok := seen[key]; !ok {
				seen[key] = len(out)
				out = append(out, *row)
			} else if row.Score > out[idx].Score {
				out[idx] = *row
			}
		}
	}
	slices.SortFunc(out, compareCandidateRank)
	for i := range out {
		out[i].Score = 1 / float64(60+i+1)
	}
	return out
}
