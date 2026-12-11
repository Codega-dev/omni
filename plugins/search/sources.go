package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"example.com/omni-plugin-search/internal/db"
	"example.com/omni-plugin-search/internal/source"
	"example.com/omni/plugin"
)

// ---- source.Indexer ----------------------------------------------------------
//
// These three methods are the whole contract a sync needs from the index. They
// delegate to the same code the push handlers use, so a document indexed by a
// source and one pushed by a producer are indistinguishable afterwards.

// IndexedState returns doc_id → change token for everything indexed under a
// source. This is the listing the sync diffs the driver's against.
//
// A document's row, chunks and vectors commit in one transaction, so the
// change token a row carries is never ahead of what is searchable and there is
// nothing to reconcile.
func (s *server) IndexedState(ctx context.Context, sourceID string) (map[string]string, error) {
	return s.db.ListDocStates(ctx, sourceID)
}

// IndexDoc indexes one document pulled by a driver.
func (s *server) IndexDoc(ctx context.Context, doc source.Doc) error {
	_, _, err := s.indexDocument(ctx, indexRequest{
		RepoID:        doc.SourceID,
		DocID:         doc.DocID,
		SourceType:    doc.SourceType,
		Context:       doc.Context,
		Content:       string(doc.Content),
		Path:          doc.DocID,
		SourceVersion: doc.Version,
		DocPrincipals: doc.Principals,
		ModifiedAt:    doc.ModTime,
		FromSweep:     true,
	})
	return err
}

// DeleteDoc removes a document the driver no longer lists.
func (s *server) DeleteDoc(ctx context.Context, sourceID, docID string) error {
	return s.deleteDocument(ctx, sourceID, docID)
}

// ---- SEARCH_SOURCES + SEARCH_KB_ROOTS converge ----------------------------------

// convergeSources makes the declared config sources the truth, idempotently:
// every entry in SEARCH_SOURCES is created or updated, every kb tree found
// under SEARCH_KB_ROOTS is created or updated, and every config- or
// kb-owned source that is no longer wanted is removed along with its corpus.
//
// The removal purges rather than merely unhooking. A config or kb source's
// whole corpus is derived — putting the line back (or the checkout back)
// rebuilds it — so leaving documents behind would mean search results served
// forever from a source nobody sweeps any more, which is the exact failure
// the source registry exists to end.
//
// API-declared sources are untouched in both directions: converge neither
// creates nor deletes them, so a restart cannot silently drop a source somebody
// added at runtime.
func (s *server) convergeSources(ctx context.Context, raw, kbRoots string) error {
	declared, err := source.ParseConfig(raw)
	if err != nil {
		return err
	}

	// A kb tree already swept by a declared folder source gets no second
	// source: the declared listing is authoritative for those files.
	var covered []string
	for _, spec := range declared {
		if spec.Driver == source.DriverFolder {
			covered = append(covered, spec.Location["path"])
		}
	}
	discovered, err := source.DiscoverKBRepos(kbRoots, covered)
	if err != nil {
		return err
	}

	wanted := make(map[string]bool, len(declared)+len(discovered))
	for _, spec := range declared {
		wanted[spec.ID] = true
		if err := s.upsertConvergedSource(ctx, spec, "declared from config ("+describeLocation(spec)+")"); err != nil {
			return err
		}
	}
	for _, spec := range discovered {
		wanted[spec.ID] = true
		if err := s.upsertConvergedSource(ctx, spec, "auto-detected kb ("+describeLocation(spec)+")"); err != nil {
			return err
		}
	}

	existing, err := s.db.ListSpecs(ctx)
	if err != nil {
		return err
	}
	for _, spec := range existing {
		if wanted[spec.ID] {
			continue
		}
		if spec.Origin != source.OriginConfig && spec.Origin != source.OriginKBAuto {
			continue
		}
		log.Printf("search: source %s: no longer wanted — dropping it and its indexed documents", spec.ID)
		if err := s.db.DeleteSpec(ctx, spec.ID); err != nil {
			return fmt.Errorf("converge: drop %q: %w", spec.ID, err)
		}
		if _, err := s.db.GetRepo(ctx, spec.ID); err != nil {
			continue
		}
		if err := s.db.DeleteRepo(ctx, spec.ID); err != nil {
			return fmt.Errorf("converge: drop %q repo: %w", spec.ID, err)
		}
	}
	return nil
}

// upsertConvergedSource creates or updates one converge-owned source (config
// or auto-detected kb) and its repo record. how names the provenance for
// the converge log line.
func (s *server) upsertConvergedSource(ctx context.Context, spec source.Spec, how string) error {
	if existing, err := s.db.GetSpec(ctx, spec.ID); err == nil && existing.Origin == source.OriginAPI {
		log.Printf("search: source %q already exists as a runtime source; "+
			"converge is taking ownership of it", spec.ID)
	}
	// Only create the repo when it is missing. Config declarations cannot
	// express allowed_groups, so re-registering an existing repo here
	// would reset its group list to empty on every restart — silently
	// turning a group-restricted corpus public.
	if _, err := s.db.GetRepo(ctx, spec.ID); err != nil {
		if _, err := s.ensureRepo(ctx, db.Repo{
			RepoID:      spec.ID,
			DisplayName: spec.ID,
		}); err != nil {
			return fmt.Errorf("converge %q: %w", spec.ID, err)
		}
	}
	if err := s.db.UpsertSpec(ctx, spec); err != nil {
		return fmt.Errorf("converge %q: %w", spec.ID, err)
	}
	log.Printf("search: source %s: %s", spec.ID, how)
	return nil
}

func describeLocation(spec source.Spec) string {
	switch spec.Driver {
	case source.DriverFolder:
		return "folder " + spec.Location["path"]
	case source.DriverTable:
		return "table " + spec.Location["table"]
	case source.DriverGit:
		sub := spec.Location["subpath"]
		if sub == "" {
			sub = "<repo root>"
		}
		return "git " + sub
	}
	return spec.Driver
}

// ---- search.source.add -------------------------------------------------------

// sourceAdd declares a source: it registers the repo (idempotently), stores the
// driver configuration, and starts the sync loop. Re-declaring an existing
// source updates it in place and triggers a fresh sync — producers are expected
// to call this on every run rather than tracking whether they already did.
func (s *server) sourceAdd(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		SourceID      string            `json:"source_id"`
		DisplayName   string            `json:"display_name"`
		BaseURL       string            `json:"base_url"`
		AllowedGroups []string          `json:"allowed_groups"`
		Driver        string            `json:"driver"`
		Location      map[string]string `json:"location"`
		Include       []string          `json:"include"`
		Exclude       []string          `json:"exclude"`
		Types         map[string]string `json:"types"`
		Interval      string            `json:"interval"` // Go duration, e.g. "5m"
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}

	spec := source.Spec{
		ID:       req.SourceID,
		Driver:   req.Driver,
		Location: req.Location,
		Include:  req.Include,
		Exclude:  req.Exclude,
		Types:    req.Types,
		Origin:   source.OriginAPI,
	}
	if req.Interval != "" {
		d, err := time.ParseDuration(req.Interval)
		if err != nil {
			return nil, fmt.Errorf("interval %q: %w", req.Interval, err)
		}
		spec.Interval = d
	}
	if err := spec.Validate(); err != nil {
		return nil, err
	}

	// Refuse rather than accept-and-silently-revert: a config-owned source is
	// rewritten from SEARCH_SOURCES on the next converge (and a kb-owned one
	// from SEARCH_KB_ROOTS), so an edit here would appear to work and then
	// vanish at the next restart.
	if existing, err := s.db.GetSpec(ctx, spec.ID); err == nil {
		switch existing.Origin {
		case source.OriginConfig:
			return nil, fmt.Errorf("source %q is declared in SEARCH_SOURCES; edit the plugin config instead", spec.ID)
		case source.OriginKBAuto:
			return nil, fmt.Errorf("source %q is auto-detected from SEARCH_KB_ROOTS; remove the checkout or the root instead", spec.ID)
		}
	}

	displayName := req.DisplayName
	if displayName == "" {
		displayName = req.SourceID
	}
	callerID, _ := plugin.IdentityFromContext(ctx)
	// A table source's repo carries no allowed_groups: the row principals
	// do the filtering, and a repo-level list would only narrow it.
	if spec.Driver == source.DriverTable {
		req.AllowedGroups = nil
	}
	collection, err := s.ensureRepo(ctx, db.Repo{
		RepoID:        spec.ID,
		DisplayName:   displayName,
		BaseURL:       req.BaseURL,
		AllowedGroups: req.AllowedGroups,
		OwnerUserID:   callerID.UserID,
	})
	if err != nil {
		return nil, err
	}
	if err := s.db.UpsertSpec(ctx, spec); err != nil {
		return nil, fmt.Errorf("store source: %w", err)
	}

	// The first sync of a large repo takes minutes, so it runs detached and
	// the caller polls search.source.list. Using the request's context would
	// cancel the sync the moment the RPC returns.
	s.sources.StartSource(s.rootCtx, spec.ID)

	resp := map[string]any{
		"source_id":  spec.ID,
		"collection": collection,
		"syncing":    true,
	}
	// The manifest is announced once, at registration, and the SDK has no way
	// to re-announce it on a live connection. A table the plugin did not
	// declare at startup is therefore ungranted until the next start.
	if spec.Driver == source.DriverTable && !s.declaresTable(spec.Location["table"]) {
		resp["permissions_pending"] = true
		resp["message"] = "the access request for read and subscribe on " +
			strings.ToLower(spec.Location["table"]) + " is filed at the plugin's next start; " +
			"the source indexes nothing until an operator approves it"
	}
	return jsonOK(resp)
}

// ---- search.source.list ------------------------------------------------------

// sourceList reports every source the caller may see, with its current sync
// state and indexed document count.
func (s *server) sourceList(ctx context.Context, body []byte) ([]byte, error) {
	id, hasID := plugin.IdentityFromContext(ctx)

	specs, err := s.db.ListSpecs(ctx)
	if err != nil {
		return nil, err
	}

	type sourceView struct {
		SourceID  string            `json:"source_id"`
		Driver    string            `json:"driver"`
		Origin    string            `json:"origin"`
		Location  map[string]string `json:"location"`
		Interval  string            `json:"interval"`
		Documents int               `json:"documents"`
		source.Status
	}
	views := []sourceView{}
	for _, spec := range specs {
		repo, err := s.db.GetRepo(ctx, spec.ID)
		if err != nil {
			continue
		}
		if !callerCanSee(repo.AllowedGroups, id.GroupIDs, hasID) {
			continue
		}
		docs, err := s.db.CountDocs(ctx, spec.ID)
		if err != nil {
			return nil, err
		}
		views = append(views, sourceView{
			SourceID:  spec.ID,
			Driver:    spec.Driver,
			Origin:    spec.Origin,
			Location:  spec.Location,
			Interval:  spec.Interval.String(),
			Documents: docs,
			Status:    s.sources.Status(spec.ID),
		})
	}
	return jsonOK(map[string]any{"sources": views})
}

// ---- search.source.sync ------------------------------------------------------

// sourceSync forces a sync outside the schedule. It waits for the result by
// default because the caller asked for one; pass "wait": false to fire it off
// and poll search.source.list instead, which is the right choice for a first
// index of a large repo.
func (s *server) sourceSync(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		SourceID string `json:"source_id"`
		Wait     *bool  `json:"wait"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.SourceID == "" {
		return nil, fmt.Errorf("source_id is required")
	}
	if _, err := s.db.GetSpec(ctx, req.SourceID); err != nil {
		return nil, err
	}
	if req.Wait != nil && !*req.Wait {
		go s.sources.SyncOne(s.rootCtx, req.SourceID)
		return jsonOK(map[string]any{"source_id": req.SourceID, "syncing": true})
	}
	res := s.sources.SyncOne(s.rootCtx, req.SourceID)
	return jsonOK(map[string]any{"source_id": req.SourceID, "result": res})
}

// ---- search.source.remove ----------------------------------------------------

// sourceRemove stops auto-syncing a source. The indexed documents survive
// unless purge is set: "stop watching this" and "throw away the corpus" are
// different intentions, and silently doing the second would be unrecoverable.
func (s *server) sourceRemove(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		SourceID string `json:"source_id"`
		Purge    bool   `json:"purge"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.SourceID == "" {
		return nil, fmt.Errorf("source_id is required")
	}
	if existing, err := s.db.GetSpec(ctx, req.SourceID); err == nil {
		switch existing.Origin {
		case source.OriginConfig:
			return nil, fmt.Errorf("source %q is declared in SEARCH_SOURCES; remove its line from the plugin config instead", req.SourceID)
		case source.OriginKBAuto:
			return nil, fmt.Errorf("source %q is auto-detected from SEARCH_KB_ROOTS; remove the checkout or the root instead", req.SourceID)
		}
	}
	if err := s.db.DeleteSpec(ctx, req.SourceID); err != nil {
		return nil, err
	}
	s.sources.StopSource(req.SourceID)
	if !req.Purge {
		return jsonOK(map[string]any{"ok": true, "purged": false})
	}
	if _, err := s.db.GetRepo(ctx, req.SourceID); err != nil {
		return jsonOK(map[string]any{"ok": true, "purged": false})
	}
	if err := s.db.DeleteRepo(ctx, req.SourceID); err != nil {
		return nil, fmt.Errorf("delete repo record: %w", err)
	}
	return jsonOK(map[string]any{"ok": true, "purged": true})
}

// ---- plugin-to-plugin calls --------------------------------------------------

// newPluginCaller builds the caller the git driver uses to reach the git plugin
// through the omni server's proxy. Plugins have no direct address for one
// another by design — every hop goes through the server, which authenticates
// the caller and vouches for its identity.
func newPluginCaller(omniEndpoint, apiKey string) (source.PluginCaller, error) {
	u, err := url.Parse(strings.TrimSpace(omniEndpoint))
	if err != nil {
		return nil, fmt.Errorf("plugin caller: parse endpoint: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("plugin caller: endpoint %q needs a scheme and host", omniEndpoint)
	}
	base := u.Scheme + "://" + u.Host
	client := &http.Client{Timeout: 60 * time.Second}

	return func(ctx context.Context, handler string, body, result any) error {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("%s: encode request: %w", handler, err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			base+"/plugin/"+handler, bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("%s: build request: %w", handler, err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("%s: %w", handler, err)
		}
		defer resp.Body.Close()
		payload, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err != nil {
			return fmt.Errorf("%s: read response: %w", handler, err)
		}
		if resp.StatusCode != http.StatusOK {
			// The proxy reports a downstream plugin's own error as 502 with a
			// message; surface that rather than the generic status line.
			if resp.StatusCode == http.StatusBadGateway {
				var e struct {
					Message string `json:"message"`
				}
				if json.Unmarshal(payload, &e) == nil && e.Message != "" {
					return fmt.Errorf("%s: %s", handler, e.Message)
				}
			}
			return fmt.Errorf("%s: server %d: %s", handler, resp.StatusCode,
				strings.TrimSpace(string(payload)))
		}
		if result != nil {
			if err := json.Unmarshal(payload, result); err != nil {
				return fmt.Errorf("%s: decode response: %w", handler, err)
			}
		}
		return nil
	}, nil
}

// ---- table sources: schema, manifest ------------------------------------------

// newDSLFetcher builds the function a table driver reads the merged schema DSL
// with (GET /schema/dsl, readable by any authenticated client). key is read on
// every call so a refreshed plugin key is picked up.
func newDSLFetcher(omniEndpoint string, key func() string) (source.DSLFunc, error) {
	u, err := url.Parse(strings.TrimSpace(omniEndpoint))
	if err != nil {
		return nil, fmt.Errorf("schema fetcher: parse endpoint: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("schema fetcher: endpoint %q needs a scheme and host", omniEndpoint)
	}
	base := u.Scheme + "://" + u.Host
	client := &http.Client{Timeout: 60 * time.Second}
	return func(ctx context.Context) (string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/schema/dsl", nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+key())
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		payload, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err != nil {
			return "", err
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("GET /schema/dsl: server %d: %s", resp.StatusCode, strings.TrimSpace(string(payload)))
		}
		return string(payload), nil
	}, nil
}

// tableGrants returns base extended with read and subscribe on the lowercased
// table name of every table source, once each. The server files its usual
// access request for an operator from the manifest.
func tableGrants(base []plugin.Grant, specs []source.Spec) []plugin.Grant {
	out := append([]plugin.Grant(nil), base...)
	have := map[plugin.Grant]bool{}
	for _, g := range out {
		have[g] = true
	}
	for _, spec := range specs {
		if spec.Driver != source.DriverTable {
			continue
		}
		res := strings.ToLower(spec.Location["table"])
		for _, action := range []string{"read", "subscribe"} {
			g := plugin.Grant{Action: action, Resource: res}
			if !have[g] {
				have[g] = true
				out = append(out, g)
			}
		}
	}
	return out
}

// declaresTable reports whether the manifest announced at startup covers the
// table.
func (s *server) declaresTable(table string) bool {
	s.tablesMu.Lock()
	defer s.tablesMu.Unlock()
	return s.declaredTables[strings.ToLower(table)]
}
