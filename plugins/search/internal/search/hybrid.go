package search

import "sort"

// rrfK is the constant used in Reciprocal Rank Fusion score computation.
// k=60 is the standard value from the original RRF paper (Cormack et al.).
const rrfK = 60

// ranked is an intermediate holder for RRF merging.
type ranked struct {
	result KNNResult
	score  float64
}

// MergeRRF combines two result lists (e.g. k-NN and BM25) using Reciprocal
// Rank Fusion and returns at most topK results. Duplicate chunks (same
// repo_id + doc_id + section_anchor) are merged into the highest-scored entry.
//
// RRF score: Σ 1/(k + rank_i(d)) where rank is 1-based and k=60.
func MergeRRF(a, b []KNNResult, topK int) []KNNResult {
	return mergeRRFScored(a, b, topK, 0)
}

// MergeRRFWithPerRepoCap merges like MergeRRF but guarantees cross-repo
// diversity: at most maxPerRepo results from any single repo are returned
// in the first pass. A second fill pass tops up to topK ignoring the cap,
// so single-repo queries never return short lists.
//
// This rescues code-only answers drowned by KB prose: dense + BM25 both
// rank fluent markdown slightly higher, so plain RRF fills topK with one
// repo while the single-list (cut-off) code hit sits at rank topK+1.
func MergeRRFWithPerRepoCap(a, b []KNNResult, topK, maxPerRepo int) []KNNResult {
	if maxPerRepo <= 0 {
		return MergeRRF(a, b, topK)
	}
	return mergeRRFScored(a, b, topK, maxPerRepo)
}

func mergeRRFScored(a, b []KNNResult, topK, maxPerRepo int) []KNNResult {
	scores := map[string]*ranked{}

	addList := func(list []KNNResult) {
		for rank, r := range list {
			key := r.RepoID + "\x00" + r.DocID + "#" + r.SectionAnchor
			rrf := 1.0 / float64(rrfK+rank+1)
			if existing, ok := scores[key]; ok {
				existing.score += rrf
				if r.Score > existing.result.Score {
					existing.result = r
				}
			} else {
				scores[key] = &ranked{result: r, score: rrf}
			}
		}
	}

	addList(a)
	addList(b)

	merged := make([]*ranked, 0, len(scores))
	for _, r := range scores {
		merged = append(merged, r)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].score != merged[j].score {
			return merged[i].score > merged[j].score
		}
		// Deterministic tiebreak: map iteration is random, and RRF ties
		// are common (same single/double-list ranks). Without this the
		// same query returns different orders on different runs.
		ai, aj := merged[i].result, merged[j].result
		if ai.RepoID != aj.RepoID {
			return ai.RepoID < aj.RepoID
		}
		if ai.DocID != aj.DocID {
			return ai.DocID < aj.DocID
		}
		return ai.SectionAnchor < aj.SectionAnchor
	})

	if topK > len(merged) {
		topK = len(merged)
	}
	if maxPerRepo <= 0 {
		out := make([]KNNResult, topK)
		for i := 0; i < topK; i++ {
			out[i] = merged[i].result
			out[i].Score = float32(merged[i].score)
		}
		return out
	}

	// First pass: score order, skipping hits that would exceed the per-repo cap.
	counts := map[string]int{}
	out := make([]KNNResult, 0, topK)
	var deferred []*ranked
	for _, r := range merged {
		if counts[r.result.RepoID] >= maxPerRepo {
			deferred = append(deferred, r)
			continue
		}
		counts[r.result.RepoID]++
		hit := r.result
		hit.Score = float32(r.score)
		out = append(out, hit)
		if len(out) >= topK {
			break
		}
	}
	// Second pass: fill any remaining slots ignoring the cap so short
	// result sets (fewer repos than slots) still return topK hits.
	for _, r := range deferred {
		if len(out) >= topK {
			break
		}
		hit := r.result
		hit.Score = float32(r.score)
		out = append(out, hit)
	}
	return out
}

// DeduplicateByDoc collapses multiple chunks from the same doc_id into the
// single highest-scoring chunk per document, preserving order. Used when the
// caller wants one result per page rather than one per section.
func DeduplicateByDoc(results []KNNResult) []KNNResult {
	seen := map[string]bool{}
	out := results[:0]
	for _, r := range results {
		if !seen[r.DocID] {
			seen[r.DocID] = true
			out = append(out, r)
		}
	}
	return out
}
