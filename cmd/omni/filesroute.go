package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/engine"
)

// filesPathHandler serves GET /files/<folder>/<name> for the `Files` block: it
// resolves a human folder/filename path to the current file row and
// 302-redirects to a freshly presigned download URL. The path is stable across
// edits (a re-upload changes the row id, but the folder+filename path does not),
// which is what makes the URL durable enough to embed in documents.
//
// Permission discipline — this MUST NOT become a back door around @scoped:
//
//   - Resolution runs only through the @scoped `files` query, executed via the
//     engine's own GraphQL with the *request's* authenticated context. So it
//     sees exactly the files the same caller would see at /query — group
//     scoping (BeforeList/AfterRead) and any future ACL filters apply
//     unchanged. We never read storage, never call GetByID, and never trust a
//     client-supplied id.
//   - filesDownloadURL(id) resolves its row through the same permission
//     and scope path as the table's by-id read (BeforeRead for the `read`
//     grant, AfterRead for group scope), so an id the caller can't see
//     answers "not found" here exactly as at /query. scopedDownloadURL
//     still only ever hands it ids already obtained from the scoped query
//     for this caller — defence in depth, not the access check.
//   - The route is mounted behind the same auth middleware as /query, so an
//     unauthenticated request has no group scope and resolves nothing (404).
//
// Folder NAMES are read via an unscoped `folders` query — but Folders is not a
// @scoped table, so that exposes nothing /query doesn't already. We only use
// folder names to disambiguate among the caller's own (scoped) files; folder
// rows never gate file access here. (Scoping the Folders table is a separate
// hardening worth doing, tracked outside this handler.)
func filesPathHandler(eng *engine.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// r.URL.Path is already percent-decoded by net/http.
		slashPath := strings.Trim(strings.TrimPrefix(r.URL.Path, "/files/"), "/")
		if slashPath == "" {
			http.Error(w, "no file path", http.StatusBadRequest)
			return
		}
		folderPath, filename := splitFolderFile(slashPath)

		id, err := resolveScopedFileID(r.Context(), eng, folderPath, filename)
		if err != nil {
			http.Error(w, "resolve file: "+err.Error(), http.StatusBadGateway)
			return
		}
		if id == "" {
			// Either no such file, or the caller isn't scoped to it — do not
			// distinguish the two, so this never confirms a file's existence to
			// someone who can't see it.
			http.NotFound(w, r)
			return
		}

		url, err := scopedDownloadURL(r.Context(), eng, id)
		if err != nil {
			http.Error(w, "presign: "+err.Error(), http.StatusBadGateway)
			return
		}
		// The presigned URL is short-lived; don't let the redirect itself be
		// cached past it. The browser re-resolves through this route each time.
		w.Header().Set("Cache-Control", "private, no-store")
		http.Redirect(w, r, url, http.StatusFound)
	})
}

// splitFolderFile splits "widgets/inputs.md" into ("widgets", "inputs.md") and
// "readme.md" into ("", "readme.md") — "" folder meaning the store root.
func splitFolderFile(slashPath string) (folder, filename string) {
	if i := strings.LastIndexByte(slashPath, '/'); i >= 0 {
		return slashPath[:i], slashPath[i+1:]
	}
	return "", slashPath
}

// resolveScopedFileID returns the id of the caller-visible CURRENT file at
// folderPath/filename, or "" if there is no such file in the caller's scope.
// Every lookup goes through the @scoped `files` query, so access is enforced by
// the engine, not by this handler.
//
// Versioning: several rows may share a path (requestUpdate mints a new row
// per version). Unconfirmed rows (bytes never arrived) are never served, and
// among the confirmed remainder a row another row's supersedes_id points at
// is superseded — the latest uploaded_at of what's left wins.
func resolveScopedFileID(ctx context.Context, eng *engine.Engine, folderPath, filename string) (string, error) {
	data, err := doGraphQL(ctx, eng,
		`query($fn:String!){ files(filter:{filename:{_eq:$fn}}){ id folderId supersedesId uploadedAt confirmedAt } }`,
		map[string]any{"fn": filename})
	if err != nil {
		return "", err
	}
	candidates, _ := data["files"].([]any)

	// Foldered files need the folder tree to compare name-paths. We anchor
	// the walk on the caller's own (scoped) file's folderId, so folder-name
	// collisions across groups can't cross-match.
	var folders map[string]folderNode
	if folderPath != "" {
		folders, err = loadFolderIndex(ctx, eng)
		if err != nil {
			return "", err
		}
	}
	return pickCurrentFileID(candidates, folderPath, folders), nil
}

// pickCurrentFileID selects the servable row from raw query candidates:
// confirmed only, folder-path matched, non-superseded, latest first.
// Pure (no I/O) so versioning policy is unit-testable.
func pickCurrentFileID(candidates []any, folderPath string, folders map[string]folderNode) string {
	supersededBy := map[string]bool{}
	type entry struct {
		id         string
		uploadedAt time.Time
	}
	var entries []entry
	for _, c := range candidates {
		row, _ := c.(map[string]any)
		id := stringOf(row["id"])
		if id == "" {
			continue
		}
		if _, ok := row["confirmedAt"]; !ok || row["confirmedAt"] == nil {
			continue // bytes never arrived; never servable
		}
		if sid := stringOf(row["supersedesId"]); sid != "" {
			supersededBy[sid] = true
		}
		at, _ := time.Parse(time.RFC3339, stringOf(row["uploadedAt"]))
		fid := stringOf(row["folderId"])
		var fp string
		matched := false
		if folderPath == "" {
			matched = fid == ""
		} else if fid != "" {
			fp = folderNamePath(folders, fid)
			matched = fp == folderPath
		}
		if !matched {
			continue
		}
		entries = append(entries, entry{id: id, uploadedAt: at})
	}
	best := ""
	var bestAt time.Time
	first := true
	for _, e := range entries {
		if supersededBy[e.id] {
			continue
		}
		if first || e.uploadedAt.After(bestAt) {
			best, bestAt, first = e.id, e.uploadedAt, false
		}
	}
	return best
}

// folderNode is one Folders row reduced to what name-path resolution needs.
type folderNode struct {
	name, parentID string
}

// loadFolderIndex fetches the folder tree (id → name + parent) so a folder id
// can be expanded to its slash name-path. Folders is unscoped, matching /query.
func loadFolderIndex(ctx context.Context, eng *engine.Engine) (map[string]folderNode, error) {
	data, err := doGraphQL(ctx, eng, `{ folders(limit:10000){ id name parentId } }`, nil)
	if err != nil {
		return nil, err
	}
	rows, _ := data["folders"].([]any)
	idx := make(map[string]folderNode, len(rows))
	for _, r := range rows {
		row, _ := r.(map[string]any)
		idx[stringOf(row["id"])] = folderNode{
			name:     stringOf(row["name"]),
			parentID: stringOf(row["parentId"]),
		}
	}
	return idx, nil
}

// folderNamePath expands a folder id to its slash name-path ("widgets",
// "docs/reports"). Bounded so a malformed parent cycle can't loop forever.
func folderNamePath(idx map[string]folderNode, folderID string) string {
	var segs []string
	for id, depth := folderID, 0; id != "" && depth < 256; depth++ {
		n, ok := idx[id]
		if !ok {
			break
		}
		segs = append([]string{n.name}, segs...)
		id = n.parentID
	}
	return strings.Join(segs, "/")
}

// scopedDownloadURL mints the presigned GET URL for a file id already vetted by
// resolveScopedFileID. Runs through the same resolver /query uses.
func scopedDownloadURL(ctx context.Context, eng *engine.Engine, id string) (string, error) {
	data, err := doGraphQL(ctx, eng,
		`query($id:ID!){ filesDownloadURL(id:$id) }`,
		map[string]any{"id": id})
	if err != nil {
		return "", err
	}
	url := stringOf(data["filesDownloadURL"])
	if url == "" {
		return "", fmt.Errorf("empty download url")
	}
	return url, nil
}

// doGraphQL runs query against the live schema with ctx (carrying the caller's
// identity), so every hook — scoping, permissions, prefetch — fires exactly as
// it would for a /query request.
func doGraphQL(ctx context.Context, eng *engine.Engine, query string, vars map[string]any) (map[string]any, error) {
	res := graphql.Do(graphql.Params{
		Schema:         eng.Schema(),
		RequestString:  query,
		VariableValues: vars,
		Context:        ctx,
	})
	if len(res.Errors) > 0 {
		return nil, fmt.Errorf("%s", res.Errors[0].Message)
	}
	m, _ := res.Data.(map[string]any)
	if m == nil {
		return nil, fmt.Errorf("no data")
	}
	return m, nil
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}
