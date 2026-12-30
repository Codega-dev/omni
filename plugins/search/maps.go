package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"example.com/omni-plugin-search/internal/db"
	"example.com/omni-plugin-search/internal/pipeline"
	"example.com/omni-plugin-search/internal/projection"
	"example.com/omni/plugin"
)

// The map of the corpus: its chunks placed in three dimensions so that those
// close in meaning lie together. It shows whoever looks after an index what is
// in it: matters nobody wrote about, pages that say the same, text that landed
// where it does not belong.
//
// Building one takes from seconds to minutes, so it is asked for
// (search.map.build), runs beside the requests and is kept until the next one.

const (
	// maxMapChunks bounds a map. The time to build one grows with the square
	// of the number: at this one it takes minutes, and a larger corpus is
	// shown by an even sample.
	maxMapChunks = 20_000
	// mapBuildTimeout ends a build that will not finish.
	mapBuildTimeout = time.Hour
	// mapPageSize is the most points one answer has: with their excerpts they
	// stay well under what one reply may weigh.
	mapPageSize = 5_000
	mapExcerpt  = 240
	// mapNeighbors is how many chunks say where a text belongs.
	mapNeighbors = 15
)

// mapRequest is the scope every search.map call names.
type mapRequest struct {
	Repos []string `json:"repos"`
	Path  string   `json:"path"`
}

func (r mapRequest) scope() (db.MapScope, error) {
	s := db.MapScope{Repos: r.Repos, Path: r.Path}
	return s, s.Check()
}

// mapBuilds is the one build that may run, and why the last of each scope
// failed.
//
// **invariant:** at most one build runs in the process: each takes a processor
// and the vectors' memory from the searches.
type mapBuilds struct {
	mu      sync.Mutex
	running bool
	key     string
	done    float64
	failed  map[string]string
}

// mapStatus is search.map.status, and what search.map.build answers.
type mapStatus struct {
	// Built says there is a map to show; it stays while a new one is built.
	Built   bool   `json:"built"`
	BuiltAt string `json:"built_at,omitempty"`
	// Chunks is how many passages it places, of the Corpus there is: fewer
	// when the map is a sample. Changed is how many are new or different since.
	// All three count what the caller could find by searching, and nothing else.
	Chunks  int `json:"chunks"`
	Corpus  int `json:"corpus"`
	Changed int `json:"changed"`
	// Building says a map of this scope is being built, Done how far it is,
	// from 0 to 1. Busy says another scope's is.
	Building bool    `json:"building"`
	Done     float64 `json:"done"`
	Busy     bool    `json:"busy,omitempty"`
	// Error is why the last build of this scope failed.
	Error string `json:"error,omitempty"`
}

func (s *server) mapStatusOf(ctx context.Context, scope db.MapScope) (mapStatus, error) {
	// The build first, then the store: a build that ends in between has its map
	// there already, and one read the other way round would be neither.
	st := s.maps.status(scope.Key())
	who, _, err := s.mapViewer(ctx)
	if err != nil {
		return st, err
	}
	info, err := s.db.MapInfo(ctx, scope, who)
	if errors.Is(err, db.ErrNoMap) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.Built, st.BuiltAt = true, info.BuiltAt.UTC().Format(time.RFC3339)
	st.Chunks, st.Corpus, st.Changed = info.Chunks, info.Corpus, info.Changed
	return st, nil
}

// status is what the builds say of a scope.
func (b *mapBuilds) status(key string) mapStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := mapStatus{Building: b.running && b.key == key, Error: b.failed[key]}
	st.Busy = b.running && !st.Building
	if st.Building {
		st.Done = b.done
	}
	return st
}

// mapStatus answers search.map.status.
func (s *server) mapStatus(ctx context.Context, body []byte) ([]byte, error) {
	if raw, isPage, err := mapPage(body, func(scope db.MapScope, w plugin.Window) (any, error) { return s.mapStateOf(ctx, scope, w) }); isPage {
		return raw, err
	}
	var req mapRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	scope, err := req.scope()
	if err != nil {
		return nil, err
	}
	st, err := s.mapStatusOf(ctx, scope)
	if err != nil {
		return nil, err
	}
	return jsonOK(st)
}

// mapBuild answers search.map.build: it starts a build and returns at once.
// Asked again while the same one runs, it only answers how far that is.
func (s *server) mapBuild(ctx context.Context, body []byte) ([]byte, error) {
	var req mapRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	scope, err := req.scope()
	if err != nil {
		return nil, err
	}
	key := scope.Key()
	b := &s.maps
	b.mu.Lock()
	if b.running && b.key != key {
		b.mu.Unlock()
		return nil, fmt.Errorf("another map is being built; try again when it is done")
	}
	if !b.running {
		b.running, b.key, b.done = true, key, 0
		delete(b.failed, key)
		go s.buildMap(scope)
	}
	b.mu.Unlock()
	st, err := s.mapStatusOf(ctx, scope)
	if err != nil {
		return nil, err
	}
	return jsonOK(st)
}

// buildMap runs one build and leaves its outcome in s.maps.
func (s *server) buildMap(scope db.MapScope) {
	ctx, cancel := context.WithTimeout(cmp.Or(s.rootCtx, context.Background()), mapBuildTimeout)
	defer cancel()
	started := time.Now()
	n, total, err := s.buildMapNow(ctx, scope)
	b := &s.maps
	b.mu.Lock()
	defer b.mu.Unlock()
	b.running = false
	if err != nil {
		if b.failed == nil {
			b.failed = map[string]string{}
		}
		b.failed[scope.Key()] = err.Error()
		log.Printf("search: map: %v", err)
		return
	}
	log.Printf("search: map: placed %d of %d passages in %s", n, total, time.Since(started).Round(time.Second))
}

func (s *server) buildMapNow(ctx context.Context, scope db.MapScope) (n, total int, err error) {
	at := time.Now()
	ids, vectors, total, err := s.db.MapVectors(ctx, scope, maxMapChunks)
	if err != nil {
		return 0, 0, err
	}
	points, err := projection.Fit(ctx, vectors, func(done float64) {
		s.maps.mu.Lock()
		s.maps.done = done
		s.maps.mu.Unlock()
	})
	if err != nil {
		return 0, total, err
	}
	return len(ids), total, s.db.SaveMap(ctx, scope, ids, points, total, at)
}

// mapViewer is who asks, as the store wants it, with the repositories they may
// see.
func (s *server) mapViewer(ctx context.Context) (db.MapViewer, []db.Repo, error) {
	id, hasID := plugin.IdentityFromContext(ctx)
	all, err := s.db.ListRepos(ctx)
	if err != nil {
		return db.MapViewer{}, nil, err
	}
	who := db.MapViewer{Principals: callerPrincipals(id, hasID)}
	sees := s.seer(ctx)
	var repos []db.Repo
	for _, r := range all {
		if sees(r) {
			who.Repos = append(who.Repos, r.RepoID)
			repos = append(repos, r)
		}
	}
	return who, repos, nil
}

type mapRepo struct {
	RepoID      string `json:"repo_id"`
	DisplayName string `json:"display_name"`
	BaseURL     string `json:"base_url"`
}

type mapPoint struct {
	RepoID     string  `json:"repo_id"`
	DocID      string  `json:"doc_id"`
	ChunkIndex int     `json:"chunk_index"`
	Path       string  `json:"path"`
	Title      string  `json:"title"`
	Excerpt    string  `json:"excerpt"`
	X          float32 `json:"x"`
	Y          float32 `json:"y"`
	Z          float32 `json:"z"`
}

// mapPoints answers search.map.points: a page of a map's points from offset on,
// next being the offset of the one after, 0 at the end. The whole text of a
// point is search.get's, with granularity "chunk".
func (s *server) mapPoints(ctx context.Context, body []byte) ([]byte, error) {
	if raw, isPage, err := mapPage(body, func(scope db.MapScope, w plugin.Window) (any, error) { return s.mapRows(ctx, scope, w) }); isPage {
		return raw, err
	}
	var req struct {
		mapRequest
		Offset int `json:"offset"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	scope, err := req.scope()
	if err != nil {
		return nil, err
	}
	who, repos, err := s.mapViewer(ctx)
	if err != nil {
		return nil, err
	}
	info, err := s.db.MapInfo(ctx, scope, who)
	if err != nil {
		return nil, err
	}
	offset := max(req.Offset, 0)
	points, total, err := s.db.MapPoints(ctx, scope, who, offset, mapPageSize, mapExcerpt)
	if err != nil {
		return nil, err
	}
	out := struct {
		BuiltAt string     `json:"built_at"`
		Total   int        `json:"total"`
		Next    int        `json:"next"`
		Repos   []mapRepo  `json:"repos"`
		Points  []mapPoint `json:"points"`
	}{BuiltAt: info.BuiltAt.UTC().Format(time.RFC3339), Total: total, Repos: []mapRepo{}, Points: make([]mapPoint, 0, len(points))}
	if end := offset + len(points); len(points) > 0 && end < total {
		out.Next = end
	}
	for _, r := range repos {
		out.Repos = append(out.Repos, mapRepo{r.RepoID, r.DisplayName, r.BaseURL})
	}
	for _, p := range points {
		out.Points = append(out.Points, mapPoint{p.RepoID, p.DocID, p.Index, p.Path, p.Title, p.Excerpt, p.At[0], p.At[1], p.At[2]})
	}
	return jsonOK(out)
}

// mapPlace answers search.map.place: where on the map a text belongs, and how
// far round that place the passages nearest to it in meaning lie. label is the
// beginning of the text, to name the place by.
func (s *server) mapPlace(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		mapRequest
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	scope, err := req.scope()
	if err != nil {
		return nil, err
	}
	if req.Text == "" {
		return nil, fmt.Errorf("text is required")
	}
	if len(req.Text) > pipeline.EmbedBudgetChars {
		return nil, fmt.Errorf("the text is %d bytes, over the %d-byte limit", len(req.Text), pipeline.EmbedBudgetChars)
	}
	who, _, err := s.mapViewer(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.MapInfo(ctx, scope, who); err != nil {
		return nil, err
	}
	vectors, err := s.queryEmbedder.Embed([]string{req.Text})
	if err != nil {
		return nil, fmt.Errorf("embed text via %s: %w", s.embedLabel(), err)
	}
	near, err := s.db.MapNeighbors(ctx, scope, who, vectors[0], mapNeighbors)
	if err != nil {
		return nil, err
	}
	at, radius, err := projection.Place(near)
	if err != nil {
		return nil, err
	}
	return jsonOK(map[string]any{"x": at[0], "y": at[1], "z": at[2], "radius": radius, "label": mapLabel(req.Text)})
}
