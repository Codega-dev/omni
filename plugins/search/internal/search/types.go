// Package search holds the search plugin's queries: PGClient runs both the
// dense vector (k-NN, pgvector) and the BM25 keyword (tsvector) search against
// search_chunks. Callers compose the two and merge results using MergeRRF in
// hybrid.go.
//
// **invariant:** KNNResult.RepoID and DocID are non-empty for every result
// returned by any client method in this package.
package search

import (
	"time"
)

// KNNResult is one hit returned by either a dense or keyword query. The Score
// field carries the raw backend score; after MergeRRF it carries the
// RRF-merged score.
//
// **invariant:** RepoID and DocID are non-empty.
type KNNResult struct {
	ID             string
	Score          float32
	RepoID         string
	DocID          string
	SectionTitle   string
	SectionParents []string
	SectionAnchor  string
	SectionLevel   int
	Filename       string
	Path           string
	Content        string
	ChunkIndex     int

	// StartLine/EndLine locate Content in its source file, 1-based and
	// inclusive. 0 means unknown — never treat it as line zero.
	StartLine int
	EndLine   int

	// Kind/Symbol/Receiver carry the code structure the Go parser
	// recovered: see pipeline.Section for the vocabulary. Empty for prose.
	Kind     string
	Symbol   string
	Receiver string
}

// IndexDoc is one chunk ready for storage. PGClient stores it: the text, the
// keyword index and the embedding live in one search_chunks row.
type IndexDoc struct {
	RepoID         string
	DocID          string
	SourceType     string
	SectionTitle   string
	SectionParents []string
	SectionAnchor  string
	SectionLevel   int
	ChunkIndex     int
	Filename       string
	Path           string
	FolderID       string   // Folders.id of the containing folder; empty = root
	DocPrincipals  []string // principals with ≥ view access; empty = inherits repo visibility
	ModifiedAt     time.Time

	// Content is the display and keyword-search text — the chunk as a
	// reader sees it. EmbedInput is what produced Embedding: the same text
	// with retrieval scaffolding (context description, breadcrumb, doc
	// comment and signature) prepended. They are stored separately so a
	// hit never shows scaffolding and BM25 never indexes it.
	Content    string
	EmbedInput string
	Embedding  []float32 // stored as halfvec(768); nil stores NULL and queues EmbedInput for a worker
	// Backfill marks a chunk of a document a source sweep found new to the
	// index: the embedding queue serves every non-backfill chunk first.
	Backfill bool

	// Source location and code structure; see KNNResult for the contract.
	StartLine int
	EndLine   int
	Kind      string
	Symbol    string
	Receiver  string

	// Keywords holds split identifier forms for BM25 ("sizingRows" ->
	// "sizing rows"): see pipeline.CodeKeywords. Folded into content_fts.
	Keywords string
}
