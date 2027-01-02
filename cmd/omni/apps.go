package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/storage"
)

// The web app publish plane: a version of the root group's app goes live
// when POST /apps/publish stages its confirmed files into OMNI_APPS_DIR,
// flips webapps.live_version_id and stamps webappversions.published_at in
// one transaction, records the app.publish trail row, and switches
// serving. The stored model is schema/core-apps.dsl; the served shape and
// the fallback to OMNI_WEBAPP_DIR are documented in docs/kb/web-apps.md.

// liveApps holds the directory the root group's app serves from, plus the
// directory of every group app. A publish switches them the moment the
// transaction commits; the "/" catch-all and the app hosts read them on
// every request, so a publish takes effect without a restart. Empty means
// no published version has gone live on this boot.
type liveApps struct {
	mu    sync.RWMutex
	dir   string
	group map[string]string // group id → staged directory, group apps
}

func (l *liveApps) Dir() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.dir
}

func (l *liveApps) Set(dir string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dir = dir
}

// SetGroup records the directory a group app serves from, keyed by the
// group id. An empty dir removes the entry: the app stops being served.
func (l *liveApps) SetGroup(groupID, dir string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.group == nil {
		l.group = map[string]string{}
	}
	if dir == "" {
		delete(l.group, groupID)
		return
	}
	l.group[groupID] = dir
}

// GroupDir returns the directory the group app serves from, "" when the
// group has no live version on this boot.
func (l *liveApps) GroupDir(groupID string) string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.group[groupID]
}

// GroupDirs returns a copy of the group apps' directories, keyed by group
// id.
func (l *liveApps) GroupDirs() map[string]string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make(map[string]string, len(l.group))
	for k, v := range l.group {
		out[k] = v
	}
	return out
}

// mainAppHandler serves "/" for the root group's app: the live
// published directory once a publish has flipped the pointer, the
// OMNI_WEBAPP_DIR static directory until then, and 404 when neither is
// set. The live pointer is consulted per request, so a publish takes
// effect without a restart.
func mainAppHandler(live *liveApps, webappDir, apiOrigin string, storageOrigins func() []string) http.Handler {
	var mu sync.Mutex
	var cachedDir string
	var cached http.Handler
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dir := ""
		if live != nil {
			dir = live.Dir()
		}
		if dir == "" {
			dir = webappDir
		}
		if dir == "" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		if cached == nil || cachedDir != dir {
			cached = webappHandler(dir, apiOrigin, storageOrigins)
			cachedDir = dir
		}
		h := cached
		mu.Unlock()
		h.ServeHTTP(w, r)
	})
}

// appPublishDB is the slice of pgxpool.Pool the publish route needs: the
// version and file lookups, the publish transaction, and the trail row
// (auditAdmin's adminAuditDB is a subset of Exec/QueryRow). Tests
// substitute a fake.
type appPublishDB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Begin(ctx context.Context) (pgx.Tx, error)
}

// appPublisher publishes web app versions onto the running server.
// gate decides who may publish (write on webapps reaching the version's
// group); store reads the version's bytes out of the app bucket; appsDir
// is where versions are staged (empty disables publishing); origin builds
// the reply URL; live switches serving; hosts is the app host table a
// group publish registers its route in (nil: group apps publish but are
// not routable — tests). appsDomain is OMNI_APPS_DOMAIN: the domain
// group apps take their host from. Empty (the default) turns group apps
// off — only the root group's app can publish, with the Epic 1034
// refusal; set, a version in any group publishes there once its handle
// names a host the public origin and OAUTH_ALLOWED_REDIRECTS do not
// already claim. allowedRedirects is the raw OAUTH_ALLOWED_REDIRECTS
// value, parsed per publish for that check.
type appPublisher struct {
	db               appPublishDB
	gate             *moduleGate
	store            storage.Storage
	appsDir          string
	origin           string
	live             *liveApps
	hosts            *appHosts
	log              *slog.Logger
	appsDomain       string
	allowedRedirects string
	// mu serialises a publish with the cleanup (see appcleanup.go):
	// a cleanup never deletes a version's files while a publish stages
	// them, and a publish never stages while a cleanup runs.
	mu sync.Mutex
	// cleanupHook, when set, replaces the background cleanup a
	// successful publish schedules (tests observe it instead of
	// running a real cleanup).
	cleanupHook func()
}

// appFile is one row of a version's file set as the publish route sees
// it: the path inside the staged directory, the bucket key the bytes
// live under, whether the upload finished (confirmed_at set), and the
// size the written file must have (size_bytes).
type appFile struct {
	Path       string
	StorageKey string
	Confirmed  bool
	SizeBytes  int64
}

// appPublishFailure carries an HTTP status and message for a failed publish.
type appPublishFailure struct {
	Status  int
	Message string
}

func (e *appPublishFailure) Error() string { return e.Message }

// appPublishHandler serves POST /apps/publish {"version_id"}: the named
// version of the group's app goes live. The refusal order is the
// contract:
//
//	401 unauthenticated (the mount's authenticator answers first)
//	503 OMNI_APPS_DIR empty — publishing is disabled on this server
//	400 version_id missing
//	404 unknown version
//	403 no write grant reaching the version's group
//	400 OMNI_APPS_DOMAIN empty and the version's group is not the root
//	    group — only the main app can be published
//	400 the group app's host cannot be named: the group has no handle,
//	    the handle is not a valid DNS label, or the app host equals the
//	    public origin's host or a host of OAUTH_ALLOWED_REDIRECTS — the
//	    message names the reason
//	400 the version's files are not publishable: unconfirmed upload,
//	    unsafe path, duplicate path, or no index.html — the message
//	    names the offending path
//
// On success the files are copied out of storage into a staging
// directory under appsDir and renamed into place, the group app's OAuth
// client is created on the first publish (later publishes keep it), one
// transaction flips the live pointer and stamps the version, the trail
// records app.publish, serving switches, and the reply
// {"version_id","group_id","url"} goes out — the url being the app origin
// plus "/" for a group app.
func appPublishHandler(p *appPublisher) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		u, ok := auth.UserFromContext(req.Context())
		if !ok {
			http.Error(w, `{"error":"sign in required"}`, http.StatusUnauthorized)
			return
		}
		var body struct {
			VersionID string `json:"version_id"`
		}
		// A body that does not decode leaves the id empty: publish refuses
		// it after the 503 checks, which keeps the refusal order.
		if json.NewDecoder(req.Body).Decode(&body) != nil {
			body.VersionID = ""
		}

		versionID, groupID, url, err := p.publish(req.Context(), u.ID, body.VersionID, req.RemoteAddr, "admin")
		if err != nil {
			if pe, ok := err.(*appPublishFailure); ok {
				w.WriteHeader(pe.Status)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": pe.Message})
				return
			}
			http.Error(w, `{"error":"publish failed"}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version_id": versionID,
			"group_id":   groupID,
			"url":        url,
		})
	})
}

// publish is the whole publish after authentication, shared by the route and
// the MCP app_publish tool: userID is the caller, requestAddr the address the
// trail row records and source its audit source ("admin" on the route, "mcp"
// through a tool). It returns the reply values (version id, group id, url) or
// an *appPublishFailure carrying the HTTP status and message, in the refusal
// order documented on appPublishHandler.
func (p *appPublisher) publish(ctx context.Context, userID, versionID, requestAddr, source string) (string, string, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.appsDir == "" {
		return "", "", "", &appPublishFailure{Status: http.StatusServiceUnavailable, Message: "OMNI_APPS_DIR is not set; publishing is disabled"}
	}
	if p.store == nil {
		return "", "", "", &appPublishFailure{Status: http.StatusServiceUnavailable, Message: "web app file storage is not configured"}
	}
	if versionID == "" {
		return "", "", "", &appPublishFailure{Status: http.StatusBadRequest, Message: "version_id is required"}
	}

	groupID, err := p.versionGroup(ctx, versionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", "", &appPublishFailure{Status: http.StatusNotFound, Message: "unknown version"}
		}
		return "", "", "", &appPublishFailure{Status: http.StatusInternalServerError, Message: "version lookup failed"}
	}
	groupPath, err := p.gate.groupPath(ctx, groupID)
	if err != nil {
		return "", "", "", &appPublishFailure{Status: http.StatusInternalServerError, Message: "group lookup failed"}
	}
	allowed, err := p.gate.authorize(ctx, userID, "webapps", "write", groupPath)
	if err != nil {
		return "", "", "", &appPublishFailure{Status: http.StatusInternalServerError, Message: "authorization failed"}
	}
	if !allowed {
		return "", "", "", &appPublishFailure{Status: http.StatusForbidden, Message: "no write grant reaching the version's group"}
	}
	groupApp := p.appsDomain != "" && groupPath != rootGroupPath
	if p.appsDomain == "" && groupPath != rootGroupPath {
		return "", "", "", &appPublishFailure{Status: http.StatusBadRequest, Message: "only the main app can be published"}
	}
	var groupName, appOrigin, handle string
	if groupApp {
		groupName, handle, err = p.groupIdentity(ctx, groupID)
		if err != nil {
			return "", "", "", &appPublishFailure{Status: http.StatusInternalServerError, Message: "group lookup failed"}
		}
		var reason string
		appOrigin, reason = p.groupAppOrigin(handle)
		if reason != "" {
			return "", "", "", &appPublishFailure{Status: http.StatusBadRequest, Message: reason}
		}
	}

	files, err := queryVersionFiles(ctx, p.db, versionID)
	if err != nil {
		return "", "", "", &appPublishFailure{Status: http.StatusInternalServerError, Message: "file lookup failed"}
	}
	if len(files) == 0 {
		return "", "", "", &appPublishFailure{Status: http.StatusBadRequest, Message: "this version's files have been deleted; build the app and upload it again"}
	}
	if err := validateVersionFiles(files); err != nil {
		return "", "", "", &appPublishFailure{Status: http.StatusBadRequest, Message: err.Error()}
	}

	dest, err := stageVersionFiles(ctx, p.appsDir, versionID, files, p.store)
	if err != nil {
		p.log.Error("web app publish: staging failed", "version", versionID, "err", err)
		return "", "", "", &appPublishFailure{Status: http.StatusInternalServerError, Message: "staging the version's files failed"}
	}
	var ensureClient func(context.Context, pgx.Tx) (string, error)
	if groupApp {
		ensureClient = func(ctx context.Context, tx pgx.Tx) (string, error) {
			return p.appClient(ctx, tx, groupID, groupName, appOrigin)
		}
	}
	clientID, err := p.commitPublish(ctx, groupID, versionID, ensureClient)
	if err != nil {
		p.log.Error("web app publish: transaction failed", "version", versionID, "err", err)
		return "", "", "", &appPublishFailure{Status: http.StatusInternalServerError, Message: "publish failed"}
	}
	if groupApp {
		p.live.SetGroup(groupID, dest)
		if p.hosts != nil {
			p.hosts.Set(appRoute{
				groupID:  groupID,
				handle:   handle,
				name:     groupName,
				clientID: clientID,
				origin:   appOrigin,
			})
		}
	} else {
		p.live.Set(dest)
	}
	msg := "version " + versionID + " published"
	if note := mcpClientNote(ctx); note != "" {
		msg += "; " + note
	}
	auditAdmin(ctx, p.db, p.log, adminAuditEvent{
		Action:       "app.publish",
		ResourceType: "webapps",
		ResourceID:   groupID,
		Message:      msg,
		Source:       source,
		RequestIP:    requestAddr,
	})
	replyURL := p.appURL()
	if groupApp {
		replyURL = appOrigin + "/"
	}
	p.scheduleCleanup()
	return versionID, groupID, replyURL, nil
}

// versionGroup reads the group a version belongs to; pgx.ErrNoRows when
// the version does not exist.
func (p *appPublisher) versionGroup(ctx context.Context, versionID string) (string, error) {
	var groupID string
	err := p.db.QueryRow(ctx,
		`SELECT group_id::text FROM webappversions WHERE id = $1::uuid`,
		versionID).Scan(&groupID)
	return groupID, err
}

// groupIdentity reads a group's name and handle for the app host: the
// name becomes the OAuth client's name ("<name> app"), the handle names
// the host. pgx.ErrNoRows when the group does not exist — a version
// cannot outlive its group, so callers treat it as a server error.
func (p *appPublisher) groupIdentity(ctx context.Context, groupID string) (name, handle string, err error) {
	err = p.db.QueryRow(ctx,
		`SELECT name, coalesce(handle, '') FROM groups WHERE id = $1::uuid`,
		groupID).Scan(&name, &handle)
	return name, handle, err
}

// groupAppOrigin builds the origin of the group app whose handle is h:
// the app host — <h>.<appsDomain> — carrying the scheme and port of the
// public origin. The second result is the refusal message when the host
// cannot be named, empty on success: the group has no handle, the handle
// is not a valid DNS label, or the app host equals the public origin's
// host or the host of any OAUTH_ALLOWED_REDIRECTS entry.
func (p *appPublisher) groupAppOrigin(handle string) (string, string) {
	if strings.TrimSpace(handle) == "" {
		return "", "the group has no handle; a group app's host is <handle>." + p.appsDomain
	}
	if !validDNSLabel(handle) {
		return "", fmt.Sprintf("the group handle %q is not a valid DNS label", handle)
	}
	u, err := url.Parse(p.origin)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return "", "the public origin is not configured; the app origin cannot be built"
	}
	host := handle + "." + p.appsDomain
	if strings.EqualFold(u.Hostname(), host) {
		return "", fmt.Sprintf("the app host %q equals the public origin's host", host)
	}
	for _, entry := range splitNonEmpty(p.allowedRedirects) {
		a, err := url.Parse(strings.TrimSpace(entry))
		if err != nil || a.Hostname() == "" {
			continue
		}
		if strings.EqualFold(a.Hostname(), host) {
			return "", fmt.Sprintf("the app host %q equals a host of OAUTH_ALLOWED_REDIRECTS", host)
		}
	}
	return appOrigin(p.origin, handle, p.appsDomain), ""
}

// appOrigin builds the origin of the app host named by handle under
// domain: that host carrying the scheme and port of publicOrigin. "" when
// publicOrigin cannot be parsed.
func appOrigin(publicOrigin, handle, domain string) string {
	u, err := url.Parse(publicOrigin)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return ""
	}
	origin := u.Scheme + "://" + handle + "." + domain
	if port := u.Port(); port != "" {
		origin += ":" + port
	}
	return origin
}

// appClientOriginLookup answers, for an OAuth client id, the origin of the
// group app whose webapps row carries that client_id — the client publish
// created for the app, so an authorize request from it may only ask for
// that app's origin. A client no app row names is not an app's client; so
// is one whose group was deleted or lost its handle: that app is not
// served anywhere and its flow must stop. Group apps off (empty domain)
// answers not ok without touching the database.
func appClientOriginLookup(db appPublishDB, publicOrigin, appsDomain string) func(context.Context, string) (string, bool, error) {
	return func(ctx context.Context, clientID string) (string, bool, error) {
		if appsDomain == "" || clientID == "" {
			return "", false, nil
		}
		var handle string
		err := db.QueryRow(ctx,
			`SELECT coalesce(g.handle, '') FROM webapps wa JOIN groups g ON g.id = wa.group_id WHERE wa.client_id = $1`,
			clientID).Scan(&handle)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("apps: app client lookup: %w", err)
		}
		if handle == "" {
			return "", false, nil
		}
		if origin := appOrigin(publicOrigin, handle, appsDomain); origin != "" {
			return origin, true, nil
		}
		return "", false, nil
	}
}

// appClientGroupLookup answers, for an OAuth client id, the name of the
// group whose app's webapps row carries that client_id — the consent page
// for an app's client names the group the app acts inside. A client no app
// row names is not an app's client. Group apps off (empty domain) answers
// not ok without touching the database.
func appClientGroupLookup(db appPublishDB, appsDomain string) func(context.Context, string) (string, bool, error) {
	return func(ctx context.Context, clientID string) (string, bool, error) {
		if appsDomain == "" || clientID == "" {
			return "", false, nil
		}
		var name string
		err := db.QueryRow(ctx,
			`SELECT coalesce(g.name, '') FROM webapps wa JOIN groups g ON g.id = wa.group_id WHERE wa.client_id = $1`,
			clientID).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("apps: app client group lookup: %w", err)
		}
		if name == "" {
			return "", false, nil
		}
		return name, true, nil
	}
}

// validDNSLabel reports whether h is a valid DNS label: 1-63 characters
// of lowercase letters, digits and interior hyphens (RFC 1035). Group
// handles are constrained further by the groups plane; this is the check
// the app host needs to name one.
func validDNSLabel(h string) bool {
	if h == "" || len(h) > 63 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			continue
		}
		if c == '-' && i > 0 && i < len(h)-1 {
			continue
		}
		return false
	}
	return true
}

// appClient returns the OAuth client the group app signs in with: the
// client_id already stored on the group's WebApps row when there is one,
// and otherwise a freshly registered public client whose name is
// "<group name> app" and whose only redirect address is the app origin
// plus "/". commitPublish runs it inside the publish transaction, which
// stores the id on the WebApps row there: a publish that rolls back
// leaves no registered client behind, and later publishes keep the same
// client.
func (p *appPublisher) appClient(ctx context.Context, tx pgx.Tx, groupID, groupName, appOrigin string) (string, error) {
	var clientID *string
	err := tx.QueryRow(ctx,
		`SELECT client_id FROM webapps WHERE group_id = $1::uuid`,
		groupID).Scan(&clientID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if err == nil && clientID != nil && *clientID != "" {
		return *clientID, nil
	}
	id := randToken()
	uris, err := json.Marshal([]string{appOrigin + "/"})
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO oauthclients (client_id, name, redirect_uris) VALUES ($1, $2, $3)`,
		id, groupName+" app", uris); err != nil {
		return "", err
	}
	return id, nil
}

// queryVersionFiles reads the version's file rows: path, bucket key,
// whether the upload is confirmed, and the size the written file must
// have. The publish route and the boot restore share it.
func queryVersionFiles(ctx context.Context, db appPublishDB, versionID string) ([]appFile, error) {
	rows, err := db.Query(ctx,
		`SELECT path, storage_key, confirmed_at IS NOT NULL, size_bytes FROM webappfiles WHERE version_id = $1::uuid`,
		versionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []appFile
	for rows.Next() {
		var f appFile
		if err := rows.Scan(&f.Path, &f.StorageKey, &f.Confirmed, &f.SizeBytes); err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, rows.Err()
}

// validateVersionFiles refuses a file set the publisher cannot stage:
// an unsafe path (traversal or ambiguous on the serving side), a path
// two rows claim, an unconfirmed upload (the bytes are not in storage
// yet), or a set with no index.html — the app's entry document, without
// which serving the directory 404s on "/". The error names the
// offending path.
func validateVersionFiles(files []appFile) error {
	seen := map[string]bool{}
	for _, f := range files {
		if !appPathSafe(f.Path) {
			return fmt.Errorf("file path %q is not a safe relative path inside the version directory", f.Path)
		}
		if seen[f.Path] {
			return fmt.Errorf("file path %q is claimed by more than one row of the version", f.Path)
		}
		seen[f.Path] = true
		if !f.Confirmed {
			return fmt.Errorf("file %q has not finished uploading (confirmed_at is null)", f.Path)
		}
	}
	if !seen["index.html"] {
		return errors.New("version has no index.html")
	}
	return nil
}

// appPathSafe reports whether a stored file path is safe to stage under
// the version directory: non-empty, forward slashes only, no absolute
// prefix, and no empty, ".", or ".." segment (traversal). Backslashes
// are refused outright — the serving side maps forward-slash paths only.
func appPathSafe(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// stageVersionFiles copies the version's files out of storage into a
// fresh staging directory under appsDir, then renames it into
// appsDir/<version_id>. The rename is the atomic flip: a served
// directory is never half-populated. A republish (the destination
// already exists) swaps the old directory aside first. A failed stage
// leaves nothing behind. appsDir is created when it is missing: no package
// ships it, so a fresh server's first publish finds only its parent. The
// publish route and the boot restore share it.
func stageVersionFiles(ctx context.Context, appsDir, versionID string, files []appFile, st storage.Storage) (string, error) {
	if dest := filepath.Join(appsDir, versionID); stagedDirComplete(dest, files) {
		return dest, nil
	}
	if err := os.MkdirAll(appsDir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(appsDir, ".publish-")
	if err != nil {
		return "", err
	}
	defer func() {
		if _, statErr := os.Stat(tmp); statErr == nil {
			_ = os.RemoveAll(tmp)
		}
	}()
	for _, f := range files {
		if err := fetchAppFile(ctx, st, f, tmp); err != nil {
			return "", fmt.Errorf("file %q: %w", f.Path, err)
		}
	}
	dest := filepath.Join(appsDir, versionID)
	if err := os.Rename(tmp, dest); err != nil {
		aside := fmt.Sprintf("%s.aside-%d", dest, time.Now().UnixNano())
		if rerr := os.Rename(dest, aside); rerr != nil {
			return "", fmt.Errorf("moving %s aside: %w", dest, err)
		}
		if verr := os.Rename(tmp, dest); verr != nil {
			_ = os.Rename(aside, dest)
			return "", verr
		}
		_ = os.RemoveAll(aside)
	}
	return dest, nil
}

// fetchAppFile downloads one file out of the app bucket into the staged
// directory and checks the bytes written against the row's size_bytes:
// a truncated download never goes live. The presigned URL is the only
// credential the server spends; the bytes transit storage → server → disk.
func fetchAppFile(ctx context.Context, st storage.Storage, f appFile, dir string) error {
	dctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	signed, err := st.PresignedDownload(dctx, f.StorageKey, 15*time.Minute)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(dctx, http.MethodGet, signed.URL, nil)
	if err != nil {
		return err
	}
	for k, v := range signed.Headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %q: status %d", f.StorageKey, resp.StatusCode)
	}
	dst := filepath.Join(dir, filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	fh, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer fh.Close()
	n, err := io.Copy(fh, resp.Body)
	if err != nil {
		return err
	}
	if n != f.SizeBytes {
		return fmt.Errorf("download %q: wrote %d bytes, the row's size_bytes is %d", f.StorageKey, n, f.SizeBytes)
	}
	return nil
}

// commitPublish flips the live pointer and stamps the version in one
// transaction: serving never observes a version that is live without
// the row, and the row never claims a publish that is not live. The
// group's WebApps row is created on first publish (group_id is unique).
// ensureClient, when set (a group app), answers the OAuth client the
// row carries inside this same transaction — so a publish that rolls
// back leaves no registered client behind — and is nil for the root
// app, in which case the column stays NULL. A republish keeps the
// client already on the row. It answers the client id the row carries.
func (p *appPublisher) commitPublish(ctx context.Context, groupID, versionID string, ensureClient func(context.Context, pgx.Tx) (string, error)) (string, error) {
	tx, err := p.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	clientID := ""
	if ensureClient != nil {
		if clientID, err = ensureClient(ctx, tx); err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO webapps (group_id, live_version_id, client_id)
		VALUES ($1::uuid, $2::uuid, NULLIF($3, ''))
		ON CONFLICT (group_id) DO UPDATE
		SET live_version_id = EXCLUDED.live_version_id,
		    client_id = COALESCE(webapps.client_id, EXCLUDED.client_id),
		    updated_at = now()`,
		groupID, versionID, clientID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE webappversions SET published_at = now() WHERE id = $1::uuid`,
		versionID); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return clientID, nil
}

// appURL is the origin the root app serves on: the public origin with
// the app at its root. An empty origin (a dev box without a configured
// base) yields the bare path.
func (p *appPublisher) appURL() string {
	if p.origin == "" {
		return "/"
	}
	return strings.TrimRight(p.origin, "/") + "/"
}

// restoreLiveApp flips serving back to the live published versions at
// boot — the root group's app and every group app. The database's live
// pointer names the version, and the directory the last publish staged
// usually persists under OMNI_APPS_DIR across restarts. When that
// directory is missing (fresh host, wiped disk) the version's files are
// fetched again from storage and staged into place before serving flips
// to them. The caller runs this in the background so neither the lookup
// nor the fetch can delay the listeners — until it finishes, "/" serves
// the OMNI_WEBAPP_DIR fallback and an app host 404s (step 5). A failure
// is logged with the version id and retried on the next boot; a failed
// lookup is logged, not fatal: the web app is a convenience, not a boot
// gate.
func restoreLiveApp(ctx context.Context, db appPublishDB, live *liveApps, appsDir string, store storage.Storage, log *slog.Logger, hosts *appHosts, publicOrigin string) {
	if appsDir == "" || db == nil || live == nil {
		return
	}
	var versionID string
	err := db.QueryRow(ctx, `
		SELECT wa.live_version_id::text
		FROM webapps wa
		JOIN groups g ON g.id = wa.group_id
		WHERE g.path = 'system' AND wa.live_version_id IS NOT NULL`).Scan(&versionID)
	if err == nil {
		if dir, ok := stageLiveVersion(ctx, db, appsDir, versionID, store, log, "web app restore"); ok {
			live.Set(dir)
			log.Info("web app restore: serving live version", "version_id", versionID, "dir", dir)
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		log.Warn("web app restore: live pointer lookup failed", "err", err)
	}
	restoreGroupApps(ctx, db, live, appsDir, store, log, hosts, publicOrigin)
}

// restoreGroupApps flips serving back to every group app's live
// published version, the way the root app's is: the same directory-
// persists check, the same re-fetch from storage when the directory is
// missing. Each app whose group still has a handle that names a valid
// app host under the domain is registered in the host table, so its host
// routes to it from this boot on; a group whose handle is gone or invalid
// keeps its directory staged but is not routable, and its tokens stop
// working (step 5).
func restoreGroupApps(ctx context.Context, db appPublishDB, live *liveApps, appsDir string, store storage.Storage, log *slog.Logger, hosts *appHosts, publicOrigin string) {
	rows, err := db.Query(ctx, `
		SELECT wa.group_id::text, wa.live_version_id::text, g.name, coalesce(g.handle, ''), coalesce(wa.client_id, '')
		FROM webapps wa
		JOIN groups g ON g.id = wa.group_id
		WHERE g.path <> 'system' AND wa.live_version_id IS NOT NULL`)
	if err != nil {
		log.Warn("group web app restore: live pointer lookup failed", "err", err)
		return
	}
	defer rows.Close()
	type groupLive struct{ groupID, versionID, name, handle, clientID string }
	var groups []groupLive
	for rows.Next() {
		var g groupLive
		if err := rows.Scan(&g.groupID, &g.versionID, &g.name, &g.handle, &g.clientID); err != nil {
			log.Warn("group web app restore: row scan failed", "err", err)
			return
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		log.Warn("group web app restore: row iteration failed", "err", err)
		return
	}
	for _, g := range groups {
		dir, ok := stageLiveVersion(ctx, db, appsDir, g.versionID, store, log, "group web app restore")
		if !ok {
			continue
		}
		live.SetGroup(g.groupID, dir)
		log.Info("group web app restore: serving live version",
			"group_id", g.groupID, "version_id", g.versionID, "dir", dir)
		if hosts == nil {
			continue
		}
		origin := appOrigin(publicOrigin, g.handle, hosts.domain)
		if origin == "" {
			continue
		}
		hosts.Set(appRoute{
			groupID:  g.groupID,
			handle:   g.handle,
			name:     g.name,
			clientID: g.clientID,
			origin:   origin,
		})
	}
}

// stageLiveVersion returns the directory versionID serves from: the
// staged directory when it persists under appsDir, and otherwise the
// version's files re-fetched from storage and staged into place. The
// second result is false when the directory is missing and the re-fetch
// cannot serve it (no storage configured, lookup or staging failed):
// the caller keeps serving what it serves. every log line names the
// version id so a failure is retried on the next boot.
func stageLiveVersion(ctx context.Context, db appPublishDB, appsDir, versionID string, store storage.Storage, log *slog.Logger, what string) (string, bool) {
	dir := filepath.Join(appsDir, versionID)
	if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
		return dir, true
	}
	if store == nil {
		log.Warn(what+": live version directory missing and file storage not configured; serving falls back",
			"version_id", versionID, "dir", dir)
		return "", false
	}
	log.Info(what+": live version directory missing; re-fetching from storage",
		"version_id", versionID, "dir", dir)
	files, err := queryVersionFiles(ctx, db, versionID)
	if err != nil {
		log.Error(what+": file lookup failed; retrying on next boot", "version_id", versionID, "err", err)
		return "", false
	}
	if err := validateVersionFiles(files); err != nil {
		log.Error(what+": live version's files are not publishable; retrying on next boot",
			"version_id", versionID, "err", err)
		return "", false
	}
	staged, err := stageVersionFiles(ctx, appsDir, versionID, files, store)
	if err != nil {
		log.Error(what+": re-fetch failed; retrying on next boot", "version_id", versionID, "err", err)
		return "", false
	}
	return staged, true
}
