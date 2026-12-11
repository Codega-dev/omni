package search

import (
	"testing"
)

// Fixture modeling the observed failure: a code-only answer
// (widgets/inspector.go sizingRows) drowned by KB prose (hola.md).
// Dense + BM25 both rank KB hits slightly higher because prose embeds
// well and shares query words ("layout", "fixed"), so plain RRF fills
// topK with one repo and drops the code hit.
func floodFixture() (knn, bm25 []KNNResult) {
	knn = []KNNResult{
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "what-v0-implements"},
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "guarantees"},
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "evidence"},
		{RepoID: "code-garnish", DocID: "widgets/inspector.go", SectionAnchor: "func-inspectorsizingrows"},
		{RepoID: "kb-ariadne", DocID: "pipeline.md", SectionAnchor: "pipeline"},
		{RepoID: "kb-ariadne", DocID: "avoid.md", SectionAnchor: "routing"},
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "see-also"},
	}
	bm25 = []KNNResult{
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "what-v0-implements"},
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "guarantees"},
		{RepoID: "kb-ariadne", DocID: "pipeline.md", SectionAnchor: "pipeline"},
		{RepoID: "kb-ariadne", DocID: "avoid.md", SectionAnchor: "routing"},
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "evidence"},
		{RepoID: "code-garnish", DocID: "widgets/inspector.go", SectionAnchor: "func-inspectorsizingrows"},
	}
	return knn, bm25
}

// cutoffFixture models the real server asymmetry: KNN fans out per repo
// (so code survives as a candidate) but BM25 is one global LIMIT K query
// (so the code BM25 hit at global rank 7 is cut off before merge).
// The code hit therefore has a single-list RRF score while KB hits have
// double-list scores and fill topK.
func cutoffFixture() (knn, bm25 []KNNResult) {
	knn = []KNNResult{
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "what-v0-implements"},
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "guarantees"},
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "evidence"},
		{RepoID: "code-garnish", DocID: "widgets/inspector.go", SectionAnchor: "func-inspectorsizingrows"},
		{RepoID: "kb-ariadne", DocID: "pipeline.md", SectionAnchor: "pipeline"},
		{RepoID: "kb-ariadne", DocID: "avoid.md", SectionAnchor: "routing"},
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "see-also"},
	}
	bm25 = []KNNResult{
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "what-v0-implements"},
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "guarantees"},
		{RepoID: "kb-ariadne", DocID: "pipeline.md", SectionAnchor: "pipeline"},
		{RepoID: "kb-ariadne", DocID: "avoid.md", SectionAnchor: "routing"},
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "evidence"},
		{RepoID: "kb-ariadne", DocID: "hola.md", SectionAnchor: "see-also"},
		// code-garnish BM25 hit was global rank 7: cut off, never merged.
	}
	return knn, bm25
}

func hasCodeHit(out []KNNResult) bool {
	for _, r := range out {
		if len(r.RepoID) >= 5 && r.RepoID[:5] == "code-" {
			return true
		}
	}
	return false
}

func TestMergeRRF_DrownsCodeHit(t *testing.T) {
	knn, bm25 := floodFixture()
	out := MergeRRF(knn, bm25, 6)
	if hasCodeHit(out) {
		t.Logf("plain RRF keeps code hit (no bug in this ordering); diversity must not regress it")
	} else {
		t.Logf("baseline reproduced: plain RRF top-6 has no code-garnish hit")
	}
	for i, r := range out {
		t.Logf("rank %d: %s %s#%s score=%v", i+1, r.RepoID, r.DocID, r.SectionAnchor, r.Score)
	}
}

func TestMergeRRF_CutoffDropsCodeHit(t *testing.T) {
	knn, bm25 := cutoffFixture()
	out := MergeRRF(knn, bm25, 6)
	if hasCodeHit(out) {
		t.Fatalf("expected plain RRF to drop the single-list code hit; got %+v", out)
	}
	t.Logf("baseline reproduced: cutoff BM25 drops code hit from top-6")
	for i, r := range out {
		t.Logf("rank %d: %s %s#%s score=%v", i+1, r.RepoID, r.DocID, r.SectionAnchor, r.Score)
	}
}

func TestMergeRRFWithPerRepoCap_RescuesCodeHit(t *testing.T) {
	knn, bm25 := cutoffFixture()
	out := MergeRRFWithPerRepoCap(knn, bm25, 6, 3)
	if !hasCodeHit(out) {
		t.Fatalf("diversity merge should rescue code hit; got %+v", out)
	}
	// Code must be promoted into the first pass (rank <= 4), not merely
	// appended by the fill pass. With only 2 repos in this fixture the
	// fill pass tops up with kb hits, so total kb exceeds the cap —
	// that is by design (never return short lists).
	codeRank := -1
	for i, r := range out {
		if r.RepoID == "code-garnish" {
			codeRank = i + 1
		}
		t.Logf("rank %d: %s %s#%s score=%v", i+1, r.RepoID, r.DocID, r.SectionAnchor, r.Score)
	}
	if codeRank > 4 {
		t.Errorf("code hit at rank %d, want <= 4 (first-pass rescue)", codeRank)
	}
	if len(out) != 6 {
		t.Errorf("len = %d, want 6 (fill pass must not short-change)", len(out))
	}
}

func TestMergeRRFWithPerRepoCap_CapsDominantRepo(t *testing.T) {
	// Three repos: cap 2 must hold in the final list because there are
	// enough repos to fill without exceeding it.
	knn := []KNNResult{
		{RepoID: "kb-a", DocID: "a.md", SectionAnchor: "s1"},
		{RepoID: "kb-a", DocID: "a.md", SectionAnchor: "s2"},
		{RepoID: "kb-a", DocID: "a.md", SectionAnchor: "s3"},
		{RepoID: "kb-a", DocID: "a.md", SectionAnchor: "s4"},
		{RepoID: "code-g", DocID: "c.go", SectionAnchor: "s1"},
		{RepoID: "kb-b", DocID: "b.md", SectionAnchor: "s1"},
		{RepoID: "kb-b", DocID: "b.md", SectionAnchor: "s2"},
	}
	bm25 := []KNNResult{
		{RepoID: "kb-a", DocID: "a.md", SectionAnchor: "s1"},
		{RepoID: "kb-a", DocID: "a.md", SectionAnchor: "s2"},
		{RepoID: "kb-a", DocID: "a.md", SectionAnchor: "s3"},
		{RepoID: "kb-a", DocID: "a.md", SectionAnchor: "s4"},
		{RepoID: "kb-b", DocID: "b.md", SectionAnchor: "s1"},
		{RepoID: "code-g", DocID: "c.go", SectionAnchor: "s1"},
	}
	out := MergeRRFWithPerRepoCap(knn, bm25, 5, 2)
	counts := map[string]int{}
	for _, r := range out {
		counts[r.RepoID]++
	}
	if counts["kb-a"] > 2 {
		t.Errorf("kb-a has %d hits, over cap 2: %+v", counts["kb-a"], out)
	}
	if !hasCodeHit(out) {
		t.Errorf("code hit lost under cap: %+v", out)
	}
}

func TestMergeRRFWithPerRepoCap_NoRegressionWhenCodeAlreadyKept(t *testing.T) {
	knn, bm25 := floodFixture()
	out := MergeRRFWithPerRepoCap(knn, bm25, 6, 3)
	if !hasCodeHit(out) {
		t.Fatalf("diversity merge dropped a code hit plain RRF kept; got %+v", out)
	}
}

func TestMergeRRF_SingleRepoStillFills(t *testing.T) {
	var knn, bm25 []KNNResult
	for i := 0; i < 6; i++ {
		knn = append(knn, KNNResult{RepoID: "code-garnish", DocID: "a.go", SectionAnchor: string(rune('a' + i))})
		bm25 = append(bm25, KNNResult{RepoID: "code-garnish", DocID: "a.go", SectionAnchor: string(rune('a' + i))})
	}
	out := MergeRRFWithPerRepoCap(knn, bm25, 6, 3)
	if len(out) != 6 {
		t.Fatalf("single-repo query returned %d hits, want 6 (fill pass)", len(out))
	}
}
