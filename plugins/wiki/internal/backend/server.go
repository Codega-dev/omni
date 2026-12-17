package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ServerContentSource reads markdown files from the omni server's Files store
// (B2-backed via GraphQL). It is the "server" backend — the files are the
// same ones visible in garnish's file editor.
//
// List populates an internal path→ID cache so Read can fetch presigned
// download URLs without a second list round-trip.
//
// Write and draft operations are not supported.
//
// **invariant:** endpoint is the full GraphQL URL (e.g. http://localhost:8080/query);
// ids is populated after the first List call and keyed by the slash path
// returned by that same List.
type ServerContentSource struct {
	endpoint string
	apiKey   string
	http     *http.Client

	mu  sync.RWMutex
	ids map[string]string // slash path → file ID, populated by List
}

// NewServerContentSource returns a ContentSource that reads .md files from the
// omni Files GraphQL API at endpoint, authenticated with apiKey.
func NewServerContentSource(endpoint, apiKey string) *ServerContentSource {
	return &ServerContentSource{
		endpoint: endpoint,
		apiKey:   apiKey,
		http:     &http.Client{Timeout: 30 * time.Second},
	}
}

const serverListDoc = `query {
  files(limit: 5000) { id filename confirmedAt folderId }
  folders(limit: 2000) { id parentId name }
}`

const serverDownloadDoc = `query($id: ID!) { filesDownloadURL(id: $id) }`

// List queries the server for all confirmed .md files and caches their IDs
// so Read can download them without a second list call.
func (s *ServerContentSource) List(ctx context.Context) ([]FileMeta, error) {
	raw, err := s.gql(ctx, serverListDoc, nil)
	if err != nil {
		return nil, fmt.Errorf("wikiserver: list: %w", err)
	}
	var out struct {
		Files []struct {
			ID          string  `json:"id"`
			Filename    string  `json:"filename"`
			ConfirmedAt *string `json:"confirmedAt"`
			FolderID    string  `json:"folderId"`
		} `json:"files"`
		Folders []struct {
			ID       string `json:"id"`
			ParentID string `json:"parentId"`
			Name     string `json:"name"`
		} `json:"folders"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("wikiserver: decode list: %w", err)
	}

	// Folder rows carry the human names; the ltree path on a folder is built
	// from row ids, so slugs must come from walking parentId -> name here.
	type folderRow struct{ parent, name string }
	folders := make(map[string]folderRow, len(out.Folders))
	for _, f := range out.Folders {
		folders[f.ID] = folderRow{parent: f.ParentID, name: f.Name}
	}
	folderPath := func(id string) string {
		var segs []string
		for depth := 0; id != "" && depth < 32; depth++ {
			f, ok := folders[id]
			if !ok {
				break
			}
			segs = append([]string{f.name}, segs...)
			id = f.parent
		}
		return strings.Join(segs, "/")
	}

	// Collapse to one row per path. The Files table can hold several confirmed
	// rows at the same folder+filename (a replace that failed to retire the old
	// row, a historical duplicate-upload bug), and each row has a distinct id.
	// If List emitted one FileMeta per ROW, every path with N duplicate rows
	// would present N-1 phantom versions that never match reload's cache — so a
	// reload would re-download the whole duplicate pile from B2 on every
	// filesEvents, turning a 3 MB corpus into gigabytes of transfer. Keep the
	// newest confirmed row per path (by confirmedAt, id as a deterministic
	// tie-break) so a path has exactly one stable version token.
	type winner struct {
		id, confirmedAt string
	}
	best := make(map[string]winner, len(out.Files))
	for _, f := range out.Files {
		if f.ConfirmedAt == nil {
			continue // skip in-flight uploads
		}
		if !strings.HasSuffix(f.Filename, ".md") {
			continue
		}
		p := f.Filename
		if dir := folderPath(f.FolderID); dir != "" {
			p = dir + "/" + f.Filename
		}
		cur, ok := best[p]
		if !ok || newerRow(*f.ConfirmedAt, f.ID, cur.confirmedAt, cur.id) {
			best[p] = winner{id: f.ID, confirmedAt: *f.ConfirmedAt}
		}
	}

	ids := make(map[string]string, len(best))
	metas := make([]FileMeta, 0, len(best))
	for p, w := range best {
		ids[p] = w.id
		// The file id is immutable per uploaded version (each edit is a new
		// row), so it doubles as the content-version token.
		metas = append(metas, FileMeta{Path: p, Version: w.id})
	}

	s.mu.Lock()
	s.ids = ids
	s.mu.Unlock()

	return metas, nil
}

// newerRow reports whether the row (aConfirmed, aID) should win over
// (bConfirmed, bID) when two confirmed rows share a path. confirmedAt is the
// server's RFC3339 UTC timestamp, which sorts lexicographically; the id breaks
// exact ties so the choice is deterministic across List calls (a stable version
// token is what lets reload's cache hold).
func newerRow(aConfirmed, aID, bConfirmed, bID string) bool {
	if aConfirmed != bConfirmed {
		return aConfirmed > bConfirmed
	}
	return aID > bID
}

// Read fetches the content of path via a presigned URL from the server.
func (s *ServerContentSource) Read(ctx context.Context, path string) ([]byte, error) {
	s.mu.RLock()
	id := s.ids[path]
	s.mu.RUnlock()
	if id == "" {
		return nil, fmt.Errorf("wikiserver: no file at %q (call List first)", path)
	}

	raw, err := s.gql(ctx, serverDownloadDoc, map[string]any{"id": id})
	if err != nil {
		return nil, fmt.Errorf("wikiserver: download URL for %s: %w", path, err)
	}
	var resp struct {
		URL string `json:"filesDownloadURL"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.URL == "" {
		return nil, fmt.Errorf("wikiserver: no download URL for %s", path)
	}

	data, err := s.fetch(ctx, resp.URL)
	if err != nil {
		return nil, fmt.Errorf("wikiserver: fetch %s: %w", path, err)
	}
	return data, nil
}

func (s *ServerContentSource) Write(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
	return "", ErrNotSupported
}

func (s *ServerContentSource) Delete(_ context.Context, _ string) error {
	return ErrNotSupported
}

func (s *ServerContentSource) ListDrafts(_ context.Context) ([]Draft, error) {
	return nil, ErrNotSupported
}

func (s *ServerContentSource) CreateDraft(_ context.Context, _ string) (Draft, error) {
	return Draft{}, ErrNotSupported
}

func (s *ServerContentSource) PublishDraft(_ context.Context, _ string) error {
	return ErrNotSupported
}

func (s *ServerContentSource) DiscardDraft(_ context.Context, _ string) error {
	return ErrNotSupported
}

func (s *ServerContentSource) Head(_ context.Context) (string, error) {
	return "", ErrNotSupported
}

func (s *ServerContentSource) ReadVersion(_ context.Context, _ string) ([]byte, error) {
	return nil, ErrNotSupported
}

func (s *ServerContentSource) Commit(_ context.Context, _ CommitRequest) (CommitResult, error) {
	return CommitResult{}, ErrNotSupported
}

func (s *ServerContentSource) History(_ context.Context, _, _ string, _ int) ([]HistoryEntry, error) {
	return nil, ErrNotSupported
}

// gql POSTs a GraphQL document with optional variables to the endpoint and
// returns the raw "data" JSON.
func (s *ServerContentSource) gql(ctx context.Context, doc string, vars map[string]any) (json.RawMessage, error) {
	body, err := json.Marshal(struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables,omitempty"`
	}{Query: doc, Variables: vars})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.apiKey)

	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var gr struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(payload, &gr); err != nil {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(payload)))
	}
	if len(gr.Errors) > 0 {
		return nil, fmt.Errorf("graphql: %s", gr.Errors[0].Message)
	}
	return gr.Data, nil
}

// fetch GETs a URL and returns its body.
func (s *ServerContentSource) fetch(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}
