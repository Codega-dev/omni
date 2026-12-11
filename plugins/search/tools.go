package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"example.com/omni-plugin-search/internal/glfm"
	"example.com/omni/plugin"
)

// Model-facing text tools for the search plugin. They wrap the
// program-facing JSON handlers (search.query, search.get, search.symbol)
// and return plain text a model can read. Visibility and quota rules are
// identical because every tool delegates to the handler it wraps with the
// caller's own context.

const searchFindDescription = `Search this deployment's indexed sources (repositories, documents, knowledge-base pages) for a question or keywords. Use it first when you need code, docs or data from this deployment, before guessing. The default mode is hybrid (semantic plus text); narrow with mode, widen with k. Only sources the caller may see are searched. Returns ranked hits with repository id, document id, path, line range, section title and excerpt, plus how to read more. Call search_read with a hit's repo_id and doc_id to read the full file or declaration, or search_symbols to look up a named type or function. Read-only.`

const searchFindSchema = `{"type":"object","properties":{` +
	`"query":{"type":"string","description":"what to look for, in plain words"},` +
	`"k":{"type":"integer","description":"how many hits to return; default 8"},` +
	`"mode":{"type":"string","enum":["hybrid","semantic","text","filename"],"description":"retrieval mode; default hybrid"},` +
	`"repos":{"type":"array","items":{"type":"string"},"description":"restrict the search to these repository ids; omit to search every source you may see"},` +
	`"summary":{"type":"boolean","description":"also return an LLM summary of the hits first; default false"}}` +
	`,"required":["query"]}`

const searchReadDescription = `Read a document found by search_find. Use it when you have a repository and document id (or path) and need the full file, one declaration, or one indexed chunk instead of an excerpt. Returns a one-line header with the path and line range followed by the content as text. Find documents with search_find first; look up names with search_symbols. Read-only.`

const searchReadSchema = `{"type":"object","properties":{` +
	`"repo_id":{"type":"string","description":"repository id of the document, from a search_find hit"},` +
	`"doc_id":{"type":"string","description":"document id, from a search_find hit; one of doc_id or path is required"},` +
	`"path":{"type":"string","description":"alias for doc_id; one of doc_id or path is required"},` +
	`"granularity":{"type":"string","enum":["file","decl","chunk"],"description":"how much to return: file (the whole document, default), decl (one declaration) or chunk (one indexed chunk)"},` +
	`"symbol":{"type":"string","description":"declaration name; required for granularity decl"},` +
	`"chunk_index":{"type":"integer","description":"chunk index; for granularity chunk"}}` +
	`,"required":["repo_id"]}`

const searchSymbolsDescription = `Look up a named declaration (type, function, method) in the indexed sources. Use it when you know the symbol name and want its declaration, fields, methods and neighbours, for example when search_find returned a name worth a closer look. Returns matches with repository, path, line range and declaration as text. Find candidates with search_find first; read full files with search_read. Read-only.`

const searchSymbolsSchema = `{"type":"object","properties":{` +
	`"symbol":{"type":"string","description":"declaration name to look up, e.g. Editor or Editor.Source"},` +
	`"repo_id":{"type":"string","description":"restrict to one repository id; omit to search every source you may see"},` +
	`"view":{"type":"string","enum":["struct","decl","list"],"description":"how much to return: struct (the declaration plus its fields, methods and neighbours, default), decl (just the declaration) or list (names matching a prefix)"},` +
	`"include_unexported":{"type":"boolean","description":"also return unexported fields, methods and functions; default false"}}` +
	`,"required":["symbol"]}`

// searchToolSpecs reports the model-facing tools this plugin advertises.
// Single source for the registration test: registerSearchTools registers
// exactly these names with p.ToolReadOnly.
func searchToolSpecs() []plugin.ToolSpec {
	return []plugin.ToolSpec{
		{Name: "search.find", Description: searchFindDescription, InputSchema: json.RawMessage(searchFindSchema), ReadOnly: true},
		{Name: "search.read", Description: searchReadDescription, InputSchema: json.RawMessage(searchReadSchema), ReadOnly: true},
		{Name: "search.symbols", Description: searchSymbolsDescription, InputSchema: json.RawMessage(searchSymbolsSchema), ReadOnly: true},
	}
}

// registerSearchTools advertises the model-facing text tools.
func registerSearchTools(p *plugin.Plugin, srv *server) {
	p.ToolReadOnly("search.find", searchFindDescription, json.RawMessage(searchFindSchema), srv.find)
	p.ToolReadOnly("search.read", searchReadDescription, json.RawMessage(searchReadSchema), srv.read)
	p.ToolReadOnly("search.symbols", searchSymbolsDescription, json.RawMessage(searchSymbolsSchema), srv.symbols)
}

// findQueryResult is the subset of search.query's JSON response the
// search.find tool renders as text.
type findQueryResult struct {
	Results []struct {
		RepoID       string `json:"repo_id"`
		DocID        string `json:"doc_id"`
		SectionTitle string `json:"section_title"`
		Breadcrumb   string `json:"breadcrumb"`
		Excerpt      string `json:"excerpt"`
		Path         string `json:"path"`
		StartLine    int    `json:"start_line"`
		EndLine      int    `json:"end_line"`
		Rank         int    `json:"rank"`
	} `json:"results"`
	Summary      string `json:"summary"`
	SummaryError string `json:"summary_error"`
}

// find implements search.find: the same retrieval as search.query,
// rendered as text.
func (s *server) find(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Query   string   `json:"query"`
		K       int      `json:"k"`
		Mode    string   `json:"mode"`
		Repos   []string `json:"repos"`
		Summary bool     `json:"summary"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Query) == "" {
		return nil, fmt.Errorf("query is required")
	}
	k := req.K
	if k <= 0 {
		k = 8
	}
	mode := req.Mode
	if mode == "" {
		mode = "hybrid"
	}
	if !validModes[mode] {
		return nil, fmt.Errorf("find: unknown mode %q; want one of hybrid, semantic, text, filename", mode)
	}

	qbody := map[string]any{
		"query": req.Query,
		"k":     k,
		"mode":  mode,
		"include": map[string]any{
			"results": true,
			"summary": req.Summary,
			"content": "excerpt",
		},
	}
	if len(req.Repos) > 0 {
		qbody["allowed_repos"] = req.Repos
	}
	raw, err := json.Marshal(qbody)
	if err != nil {
		return nil, err
	}
	out, err := s.query(ctx, raw)
	if err != nil {
		return nil, err
	}
	var qr findQueryResult
	if err := json.Unmarshal(out, &qr); err != nil {
		return nil, err
	}

	var sb strings.Builder
	if qr.Summary != "" {
		sb.WriteString(strings.TrimSpace(qr.Summary))
		sb.WriteString("\n\n")
	} else if qr.SummaryError != "" {
		sb.WriteString("Summary unavailable: " + qr.SummaryError + "\n\n")
	}
	if len(qr.Results) == 0 {
		fmt.Fprintf(&sb, "No matches for %q.", req.Query)
		return []byte(sb.String()), nil
	}
	for _, r := range qr.Results {
		title := r.Breadcrumb
		if title == "" {
			title = r.SectionTitle
		}
		if title == "" {
			title = r.Path
		}
		fmt.Fprintf(&sb, "### %d. %s\n", r.Rank, title)
		cite := glfm.Citation(r.Path, r.StartLine, r.EndLine)
		if cite == "" {
			cite = "`" + r.Path + "`"
		}
		fmt.Fprintf(&sb, "repo `%s` doc `%s` %s\n", r.RepoID, r.DocID, cite)
		if strings.TrimSpace(r.Excerpt) != "" {
			sb.WriteString(strings.TrimSpace(r.Excerpt) + "\n")
		}
		sb.WriteString("\n")
	}
	fmt.Fprintf(&sb, "Read more with search_read {\"repo_id\": %q, \"doc_id\": %q}.\n",
		qr.Results[0].RepoID, qr.Results[0].DocID)
	return []byte(sb.String()), nil
}

// readDocResult is the subset of search.get's JSON response the
// search.read tool renders as text.
type readDocResult struct {
	RepoID    string `json:"repo_id"`
	DocID     string `json:"doc_id"`
	Path      string `json:"path"`
	Content   string `json:"content"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// read implements search.read: the same retrieval as search.get,
// rendered as a one-line header plus the content as text.
func (s *server) read(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		RepoID      string `json:"repo_id"`
		DocID       string `json:"doc_id"`
		Path        string `json:"path"`
		Granularity string `json:"granularity"`
		Symbol      string `json:"symbol"`
		ChunkIndex  int    `json:"chunk_index"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.RepoID) == "" {
		return nil, fmt.Errorf("repo_id is required")
	}
	docID := req.DocID
	if docID == "" {
		docID = req.Path
	}
	if strings.TrimSpace(docID) == "" {
		return nil, fmt.Errorf("doc_id (or path) is required")
	}
	gran := req.Granularity
	if gran == "" {
		gran = granularityFile
	}
	switch gran {
	case granularityFile, granularityDecl, granularityChunk:
	default:
		return nil, fmt.Errorf("unknown granularity %q (want %s, %s, or %s)",
			req.Granularity, granularityFile, granularityDecl, granularityChunk)
	}

	raw, err := json.Marshal(map[string]any{
		"repo_id":     req.RepoID,
		"doc_id":      docID,
		"path":        req.Path,
		"granularity": gran,
		"symbol":      req.Symbol,
		"chunk_index": req.ChunkIndex,
		"glfm":        false,
	})
	if err != nil {
		return nil, err
	}
	out, err := s.get(ctx, raw)
	if err != nil {
		return nil, err
	}
	var res readDocResult
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	header := glfm.Citation(res.Path, res.StartLine, res.EndLine)
	if header == "" {
		header = "`" + res.Path + "`"
	}
	var sb strings.Builder
	sb.WriteString(header + "\n\n")
	sb.WriteString(res.Content)
	if !strings.HasSuffix(res.Content, "\n") {
		sb.WriteString("\n")
	}
	return []byte(sb.String()), nil
}

// symbols implements search.symbols: the same lookup as search.symbol,
// rendered as text.
func (s *server) symbols(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Symbol            string `json:"symbol"`
		RepoID            string `json:"repo_id"`
		View              string `json:"view"`
		IncludeUnexported bool   `json:"include_unexported"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Symbol) == "" {
		return nil, fmt.Errorf("symbol is required")
	}
	view := req.View
	if view == "" {
		view = viewStruct
	}
	switch view {
	case viewStruct, viewDecl, viewList:
	default:
		return nil, fmt.Errorf("unknown view %q (want %s, %s, or %s)",
			req.View, viewStruct, viewDecl, viewList)
	}

	raw, err := json.Marshal(map[string]any{
		"symbol":             req.Symbol,
		"repo_id":            req.RepoID,
		"view":               view,
		"include_unexported": req.IncludeUnexported,
		"glfm":               false,
	})
	if err != nil {
		return nil, err
	}
	out, err := s.symbol(ctx, raw)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Matches []symbolMatch `json:"matches"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, err
	}
	if len(resp.Matches) == 0 {
		return []byte(fmt.Sprintf("No symbols matching %q.", req.Symbol)), nil
	}
	var sb strings.Builder
	for i, m := range resp.Matches {
		if i > 0 {
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "repo `%s`\n", m.RepoID)
		sb.WriteString(renderSymbolGLFM(m))
		if !strings.HasSuffix(sb.String(), "\n") {
			sb.WriteString("\n")
		}
	}
	return []byte(sb.String()), nil
}
