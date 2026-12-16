package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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

// liveApps holds the directory the root group's app serves from. A
// publish switches it the moment the transaction commits; the "/"
// catch-all reads it on every request, so a publish takes effect
// without a restart. Empty means no published version has gone live on
// this boot.
type liveApps struct {
	mu  sync.RWMutex
	dir string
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

// mainAppHandler serves "/" for the root group's app: the live
// published directory once a publish has flipped the pointer, the
// OMNI_WEBAPP_DIR static directory until then, and 404 when neither is
// set. The live pointer is consulted per request, so a publish takes
// effect without a restart.
func mainAppHandler(live *liveApps, webappDir, apiOrigin string) http.Handler {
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
			cached = webappHandler(dir, apiOrigin)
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
// is where versions are staged (empty disables publishing); live
// switches serving; origin builds the reply URL.
type appPublisher struct {
	db      appPublishDB
	gate    *moduleGate
	store   storage.Storage
	appsDir string
	origin  string
	live    *liveApps
	log     *slog.Logger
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

// appPublishHandler serves POST /apps/publish {"version_id"}: the named
// version of the root group's app goes live. The refusal order is the
// contract:
//
//	401 unauthenticated (the mount's authenticator answers first)
//	503 OMNI_APPS_DIR empty — publishing is disabled on this server
//	400 version_id missing
//	404 unknown version
//	403 no write grant reaching the version's group
//	400 the version's group is not the root group — only the main app
//	    can be published
//	400 the version's files are not publishable: unconfirmed upload,
//	    unsafe path, duplicate path, or no index.html — the message
//	    names the offending path
//
// On success the files are copied out of storage into a staging
// directory under appsDir and renamed into place, one transaction
// flips the live pointer and stamps the version, the trail records
// app.publish, serving switches, and the reply
// {"version_id","group_id","url"} goes out.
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
		if p.appsDir == "" {
			http.Error(w, `{"error":"OMNI_APPS_DIR is not set; publishing is disabled"}`, http.StatusServiceUnavailable)
			return
		}
		if p.store == nil {
			http.Error(w, `{"error":"web app file storage is not configured"}`, http.StatusServiceUnavailable)
			return
		}
		var body struct {
			VersionID string `json:"version_id"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.VersionID == "" {
			http.Error(w, `{"error":"version_id is required"}`, http.StatusBadRequest)
			return
		}
		ctx := req.Context()

		groupID, err := p.versionGroup(ctx, body.VersionID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				http.Error(w, `{"error":"unknown version"}`, http.StatusNotFound)
				return
			}
			http.Error(w, `{"error":"version lookup failed"}`, http.StatusInternalServerError)
			return
		}
		groupPath, err := p.gate.groupPath(ctx, groupID)
		if err != nil {
			http.Error(w, `{"error":"group lookup failed"}`, http.StatusInternalServerError)
			return
		}
		allowed, err := p.gate.authorize(ctx, u.ID, "webapps", "write", groupPath)
		if err != nil {
			http.Error(w, `{"error":"authorization failed"}`, http.StatusInternalServerError)
			return
		}
		if !allowed {
			http.Error(w, `{"error":"no write grant reaching the version's group"}`, http.StatusForbidden)
			return
		}
		if groupPath != rootGroupPath {
			http.Error(w, `{"error":"only the main app can be published"}`, http.StatusBadRequest)
			return
		}

		files, err := queryVersionFiles(ctx, p.db, body.VersionID)
		if err != nil {
			http.Error(w, `{"error":"file lookup failed"}`, http.StatusInternalServerError)
			return
		}
		if err := validateVersionFiles(files); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
			return
		}

		dest, err := stageVersionFiles(ctx, p.appsDir, body.VersionID, files, p.store)
		if err != nil {
			p.log.Error("web app publish: staging failed", "version", body.VersionID, "err", err)
			http.Error(w, `{"error":"staging the version's files failed"}`, http.StatusInternalServerError)
			return
		}
		if err := p.commitPublish(ctx, groupID, body.VersionID); err != nil {
			p.log.Error("web app publish: transaction failed", "version", body.VersionID, "err", err)
			http.Error(w, `{"error":"publish failed"}`, http.StatusInternalServerError)
			return
		}
		p.live.Set(dest)
		auditAdmin(ctx, p.db, p.log, adminAuditEvent{
			Action:       "app.publish",
			ResourceType: "webapps",
			ResourceID:   groupID,
			Message:      "version " + body.VersionID + " published",
			Source:       "admin",
			RequestIP:    req.RemoteAddr,
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version_id": body.VersionID,
			"group_id":   groupID,
			"url":        p.appURL(),
		})
	})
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
func (p *appPublisher) commitPublish(ctx context.Context, groupID, versionID string) error {
	tx, err := p.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO webapps (group_id, live_version_id)
		VALUES ($1::uuid, $2::uuid)
		ON CONFLICT (group_id) DO UPDATE
		SET live_version_id = EXCLUDED.live_version_id, updated_at = now()`,
		groupID, versionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE webappversions SET published_at = now() WHERE id = $1::uuid`,
		versionID); err != nil {
		return err
	}
	return tx.Commit(ctx)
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

// restoreLiveApp flips serving back to the root group's live published
// version at boot. The database's live pointer names the version, and
// the directory the last publish staged usually persists under
// OMNI_APPS_DIR across restarts. When that directory is missing (fresh
// host, wiped disk) the version's files are fetched again from storage
// and staged into place before serving flips to them. The caller runs
// this in the background so neither the lookup nor the fetch can delay
// the listeners — until it finishes, "/" serves the OMNI_WEBAPP_DIR
// fallback (step 5). A failure is logged with the version id and
// retried on the next boot; a failed lookup is logged, not fatal: the
// web app is a convenience, not a boot gate.
func restoreLiveApp(ctx context.Context, db appPublishDB, live *liveApps, appsDir string, store storage.Storage, log *slog.Logger) {
	if appsDir == "" || db == nil || live == nil {
		return
	}
	var versionID string
	err := db.QueryRow(ctx, `
		SELECT wa.live_version_id::text
		FROM webapps wa
		JOIN groups g ON g.id = wa.group_id
		WHERE g.path = 'system' AND wa.live_version_id IS NOT NULL`).Scan(&versionID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			log.Warn("web app restore: live pointer lookup failed", "err", err)
		}
		return
	}
	dir := filepath.Join(appsDir, versionID)
	if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
		live.Set(dir)
		log.Info("web app restore: serving live version", "version_id", versionID, "dir", dir)
		return
	}
	if store == nil {
		log.Warn("web app restore: live version directory missing and file storage not configured; serving falls back",
			"version_id", versionID, "dir", dir)
		return
	}
	log.Info("web app restore: live version directory missing; re-fetching from storage",
		"version_id", versionID, "dir", dir)
	files, err := queryVersionFiles(ctx, db, versionID)
	if err != nil {
		log.Error("web app restore: file lookup failed; retrying on next boot", "version_id", versionID, "err", err)
		return
	}
	if err := validateVersionFiles(files); err != nil {
		log.Error("web app restore: live version's files are not publishable; retrying on next boot",
			"version_id", versionID, "err", err)
		return
	}
	staged, err := stageVersionFiles(ctx, appsDir, versionID, files, store)
	if err != nil {
		log.Error("web app restore: re-fetch failed; retrying on next boot", "version_id", versionID, "err", err)
		return
	}
	live.Set(staged)
	log.Info("web app restore: serving re-fetched live version", "version_id", versionID, "dir", staged)
}
