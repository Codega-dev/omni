package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"example.com/omni-plugin-search/internal/glfm"
	"example.com/omni-plugin-search/internal/search"
	"example.com/omni/plugin"
	"github.com/jackc/pgx/v5"
)

// ---- search.get -------------------------------------------------------------

// getGranularity selects how much of a document search.get returns.
const (
	granularityFile  = "file"  // the whole document
	granularityDecl  = "decl"  // one declaration, addressed by symbol
	granularityChunk = "chunk" // one indexed chunk, addressed by index
)

// get returns document text at a requested granularity. It exists because
// search results are excerpts: once a caller knows which declaration or
// file it wants, it needs the whole thing, not a 300-character window.
//
// Declaration and file text both come from the document body stored at
// index time. Reassembling chunks would not do: they overlap and cap, and
// a pushed document has no source to re-read.
func (s *server) get(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		RepoID      string `json:"repo_id"`
		DocID       string `json:"doc_id"`
		Path        string `json:"path"` // accepted as an alias for doc_id
		Granularity string `json:"granularity"`
		Symbol      string `json:"symbol"`
		ChunkIndex  int    `json:"chunk_index"`
		GLFM        bool   `json:"glfm"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	docID := req.DocID
	if docID == "" {
		docID = req.Path
	}
	if req.RepoID == "" || docID == "" {
		return nil, fmt.Errorf("repo_id and doc_id (or path) are required")
	}
	if req.Granularity == "" {
		req.Granularity = granularityFile
	}

	callerID, hasID := plugin.IdentityFromContext(ctx)
	repo, err := s.db.GetRepo(ctx, req.RepoID)
	if err != nil {
		return nil, fmt.Errorf("unknown repo %q: %w", req.RepoID, err)
	}
	if !callerCanSee(repo.AllowedGroups, callerID.GroupIDs, hasID) {
		// Same text as a genuinely missing repo: whether a repo exists is
		// itself information a caller without access should not learn.
		return nil, fmt.Errorf("unknown repo %q", req.RepoID)
	}
	principals := callerPrincipals(callerID, hasID)

	doc, err := s.db.GetDoc(ctx, req.RepoID, docID)
	if err != nil {
		return nil, fmt.Errorf("unknown document %q: %w", docID, err)
	}
	if !docVisibleTo(doc.DocPrincipals, principals) {
		return nil, fmt.Errorf("unknown document %q", docID)
	}

	switch req.Granularity {
	case granularityChunk:
		chunk, err := s.pgSearch.ChunkByIdentity(ctx, req.RepoID, docID, req.ChunkIndex, principals)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("no chunk %d in %q", req.ChunkIndex, docID)
		}
		if err != nil {
			return nil, err
		}
		return s.getResponse(req.GLFM, doc.SourceType, chunk.Path, chunk.Content,
			chunk.StartLine, chunk.EndLine, req.RepoID, docID)

	case granularityDecl:
		if req.Symbol == "" {
			return nil, fmt.Errorf("symbol is required for granularity %q", granularityDecl)
		}
		hits, err := s.pgSearch.SymbolQuery(ctx, []string{req.RepoID}, principals, req.Symbol, docID, 1)
		if err != nil {
			return nil, err
		}
		if len(hits) == 0 {
			return nil, fmt.Errorf("no symbol %q in %q", req.Symbol, docID)
		}
		h := hits[0]
		// Slice the stored document by the declaration's line range rather
		// than returning the chunk: a long body is capped in the chunk but
		// whole in the document, and the caller asked for the declaration.
		content, err := s.declText(ctx, req.RepoID, docID, h)
		if err != nil {
			return nil, err
		}
		return s.getResponse(req.GLFM, doc.SourceType, h.Path, content,
			h.StartLine, h.EndLine, req.RepoID, docID)

	case granularityFile:
		content, err := s.db.GetDocContent(ctx, req.RepoID, docID)
		if err != nil {
			return nil, fmt.Errorf("read document %q: %w", docID, err)
		}
		if content == "" {
			// Documents indexed before full-content storage have an empty
			// body until their next sweep re-indexes them.
			return nil, fmt.Errorf("document %q has no stored content yet; it re-indexes on the next source sync", docID)
		}
		end := strings.Count(content, "\n") + 1
		return s.getResponse(req.GLFM, doc.SourceType, docPathOf(doc.DocID), content, 1, end, req.RepoID, docID)

	default:
		return nil, fmt.Errorf("unknown granularity %q (want %s, %s, or %s)",
			req.Granularity, granularityFile, granularityDecl, granularityChunk)
	}
}

// getResponse assembles the common response shape, optionally rendering
// the GLFM block a model or a chat surface can display directly.
func (s *server) getResponse(wantGLFM bool, sourceType, docPath, content string, start, end int, repoID, docID string) ([]byte, error) {
	resp := map[string]any{
		"repo_id":     repoID,
		"doc_id":      docID,
		"path":        docPath,
		"source_type": sourceType,
		"content":     content,
		"start_line":  start,
		"end_line":    end,
	}
	if wantGLFM {
		resp["glfm"] = glfm.DeclBlock(fenceLangFor(sourceType, docPath), content, docPath, start, end)
	}
	return jsonOK(resp)
}

// declText returns the full source of the declaration a chunk names, by
// slicing the stored document. Falls back to the chunk's own content when
// the document body or the line range is unavailable.
func (s *server) declText(ctx context.Context, repoID, docID string, h search.KNNResult) (string, error) {
	if h.StartLine <= 0 || h.EndLine < h.StartLine {
		return h.Content, nil
	}
	content, err := s.db.GetDocContent(ctx, repoID, docID)
	if err != nil || content == "" {
		return h.Content, nil
	}
	return sliceLines(content, h.StartLine, h.EndLine), nil
}

// sliceLines returns lines [start, end] of content, 1-based inclusive.
// Out-of-range bounds clamp rather than fail: a stale line range should
// degrade to less text, not to an error.
func sliceLines(content string, start, end int) string {
	lines := strings.Split(content, "\n")
	if start < 1 {
		start = 1
	}
	if end > len(lines) {
		end = len(lines)
	}
	if start > len(lines) || end < start {
		return ""
	}
	return strings.Join(lines[start-1:end], "\n")
}

// docVisibleTo reports whether a document's principals admit the caller.
// An empty principal list means the document inherits its repo's
// visibility, which the caller has already cleared.
func docVisibleTo(docPrincipals, callerPrincipals []string) bool {
	if len(docPrincipals) == 0 {
		return true
	}
	held := make(map[string]bool, len(callerPrincipals))
	for _, p := range callerPrincipals {
		held[p] = true
	}
	for _, p := range docPrincipals {
		if held[p] {
			return true
		}
	}
	return false
}

// docPathOf falls back to the doc ID when a document carries no separate
// path — source-driven documents use the path as their ID.
func docPathOf(docID string) string { return docID }

// fenceLangFor picks the fence info string for retrieved content: the
// source type when it names a language, else the file extension, else
// none.
func fenceLangFor(sourceType, docPath string) string {
	if sourceType == "go" {
		return "go"
	}
	switch ext := strings.TrimPrefix(path.Ext(docPath), "."); ext {
	case "":
		return ""
	case "md", "markdown":
		// A markdown body would need a fence longer than its own fences;
		// leaving the info string empty keeps the block plain.
		return ""
	default:
		return ext
	}
}
