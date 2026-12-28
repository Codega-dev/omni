package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"example.com/omni/internal/storage"
)

// appVersionInfo is one webappversions row as the retention rule sees it:
// its id, group, label, creation time and last publish time. A zero
// PublishedAt means the version was never published.
type appVersionInfo struct {
	ID          string
	GroupID     string
	Label       string
	CreatedAt   time.Time
	PublishedAt time.Time
}

const appRetentionWindow = 24 * time.Hour

// keepVersionFiles returns the ids of one group's versions that keep their
// files. A version keeps its files when it is the live version, the
// previously live one (of the other published versions, the one with the
// newest published_at), a published version that stopped being live less
// than 24 hours ago, or a never-published version created less than 24
// hours ago. A version stopped being live at the smallest published_at in
// the group later than its own; after republishes that is at worst later
// than the truth, so a version is kept longer, never shorter. A group
// with published versions but no live pointer keeps its two newest
// published ones.
func keepVersionFiles(versions []appVersionInfo, liveID string, now time.Time) map[string]bool {
	keep := map[string]bool{}
	var published []appVersionInfo
	for _, v := range versions {
		if !v.PublishedAt.IsZero() {
			published = append(published, v)
			continue
		}
		if now.Sub(v.CreatedAt) < appRetentionWindow {
			keep[v.ID] = true
		}
	}
	if liveID == "" {
		sort.Slice(published, func(i, j int) bool {
			return published[i].PublishedAt.After(published[j].PublishedAt)
		})
		for i, v := range published {
			if i < 2 {
				keep[v.ID] = true
			}
		}
		return keep
	}
	keep[liveID] = true
	var prev *appVersionInfo
	for i := range published {
		v := published[i]
		if v.ID == liveID {
			continue
		}
		if prev == nil || v.PublishedAt.After(prev.PublishedAt) {
			vv := v
			prev = &vv
		}
	}
	if prev != nil {
		keep[prev.ID] = true
	}
	for _, v := range published {
		if v.ID == liveID {
			continue
		}
		stopped := time.Time{}
		for _, other := range published {
			if other.PublishedAt.After(v.PublishedAt) && (stopped.IsZero() || other.PublishedAt.Before(stopped)) {
				stopped = other.PublishedAt
			}
		}
		if !stopped.IsZero() && now.Sub(stopped) < appRetentionWindow {
			keep[v.ID] = true
		}
	}
	return keep
}

// cleanup deletes the files of versions that no longer keep them: for each
// group, every non-kept version's storage objects (permanently) and
// webappfiles rows, plus its staged directory. The webappversions row
// always stays. A failed version or live-pointer lookup deletes nothing
// in that run. A row whose object could not be deleted stays and is
// logged; disk cleanup runs regardless. With appsDir empty or no storage
// wired it does nothing. Publish and cleanup share p.mu, so they never
// overlap.
func (p *appPublisher) cleanup(ctx context.Context) {
	if p == nil || p.appsDir == "" || p.store == nil || p.db == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cleanupLocked(ctx, time.Now())
}

func (p *appPublisher) cleanupLocked(ctx context.Context, now time.Time) {
	versions, err := queryAppVersions(ctx, p.db)
	if err != nil {
		p.log.Warn("web app cleanup: version lookup failed; deleting nothing", "err", err)
		return
	}
	liveByGroup, err := queryAppLivePointers(ctx, p.db)
	if err != nil {
		p.log.Warn("web app cleanup: live pointer lookup failed; deleting nothing", "err", err)
		return
	}
	byGroup := map[string][]appVersionInfo{}
	for _, v := range versions {
		byGroup[v.GroupID] = append(byGroup[v.GroupID], v)
	}
	nonKept := map[string]bool{}
	for gid, vs := range byGroup {
		keep := keepVersionFiles(vs, liveByGroup[gid], now)
		for _, v := range vs {
			if !keep[v.ID] {
				nonKept[v.ID] = true
			}
		}
	}
	for _, v := range versions {
		if !nonKept[v.ID] {
			continue
		}
		if p.cleanupVersionFiles(ctx, v) {
			msg := "version " + v.ID + " files deleted"
			if v.Label != "" {
				msg += " (label " + v.Label + ")"
			}
			auditAdmin(ctx, p.db, p.log, adminAuditEvent{
				Action:       "app.cleanup",
				ResourceType: "webapps",
				ResourceID:   v.GroupID,
				Message:      msg,
				Source:       "admin",
			})
		}
	}
	cleanupAppDisk(p.appsDir, nonKept, p.live, now)
}

// cleanupVersionFiles deletes one non-kept version's file rows, returning
// true when at least one row was deleted. A row whose object could not be
// deleted stays, is logged with the version id, and is tried again next
// time; other rows of the version are still tried.
func (p *appPublisher) cleanupVersionFiles(ctx context.Context, v appVersionInfo) bool {
	rows, err := queryAppFileRows(ctx, p.db, v.ID)
	if err != nil {
		p.log.Warn("web app cleanup: file lookup failed", "version_id", v.ID, "err", err)
		return false
	}
	deleted := false
	for _, r := range rows {
		if err := storage.DeletePermanently(ctx, p.store, r.StorageKey); err != nil {
			p.log.Warn("web app cleanup: object delete failed; row kept for next run",
				"version_id", v.ID, "storage_key", r.StorageKey, "err", err)
			continue
		}
		if _, err := p.db.Exec(ctx, `DELETE FROM webappfiles WHERE id = $1::uuid`, r.ID); err != nil {
			p.log.Warn("web app cleanup: file row delete failed", "version_id", v.ID, "file_id", r.ID, "err", err)
			continue
		}
		deleted = true
	}
	return deleted
}

type appFileRow struct {
	ID         string
	StorageKey string
}

func queryAppVersions(ctx context.Context, db appPublishDB) ([]appVersionInfo, error) {
	rows, err := db.Query(ctx,
		`SELECT id::text, group_id::text, coalesce(label, ''), created_at, published_at FROM webappversions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []appVersionInfo
	for rows.Next() {
		var v appVersionInfo
		var pub sql.NullTime
		if err := rows.Scan(&v.ID, &v.GroupID, &v.Label, &v.CreatedAt, &pub); err != nil {
			return nil, err
		}
		if pub.Valid {
			v.PublishedAt = pub.Time
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func queryAppLivePointers(ctx context.Context, db appPublishDB) (map[string]string, error) {
	rows, err := db.Query(ctx,
		`SELECT group_id::text, coalesce(live_version_id::text, '') FROM webapps WHERE live_version_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var gid, live string
		if err := rows.Scan(&gid, &live); err != nil {
			return nil, err
		}
		out[gid] = live
	}
	return out, rows.Err()
}

func queryAppFileRows(ctx context.Context, db appPublishDB, versionID string) ([]appFileRow, error) {
	rows, err := db.Query(ctx,
		`SELECT id::text, storage_key FROM webappfiles WHERE version_id = $1::uuid`, versionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []appFileRow
	for rows.Next() {
		var r appFileRow
		if err := rows.Scan(&r.ID, &r.StorageKey); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// cleanupAppDisk removes, from appsDir, the directories of non-kept
// versions and interrupted-publish leftovers (".publish-*" and
// "*.aside-*") older than 24 hours. Any other name is left alone, and a
// directory liveApps is serving right now is never removed.
func cleanupAppDisk(appsDir string, nonKept map[string]bool, live *liveApps, now time.Time) {
	entries, err := os.ReadDir(appsDir)
	if err != nil {
		return
	}
	served := map[string]bool{}
	if live != nil {
		if d := live.Dir(); d != "" {
			served[filepath.Clean(d)] = true
		}
		for _, d := range live.GroupDirs() {
			if d != "" {
				served[filepath.Clean(d)] = true
			}
		}
	}
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(appsDir, name)
		if strings.HasPrefix(name, ".publish-") || strings.HasSuffix(name, ".aside-") || strings.Contains(name, ".aside-") {
			if !e.IsDir() {
				continue
			}
			if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) >= appRetentionWindow {
				_ = os.RemoveAll(path)
			}
			continue
		}
		if !nonKept[name] || !e.IsDir() || served[filepath.Clean(path)] {
			continue
		}
		_ = os.RemoveAll(path)
	}
}

// scheduleCleanup starts a background cleanup after a successful publish,
// so the reply does not wait for it. The cleanup takes p.mu, so it never
// overlaps a publish.
func (p *appPublisher) scheduleCleanup() {
	if p.cleanupHook != nil {
		go p.cleanupHook()
		return
	}
	go p.cleanup(context.Background())
}

// cleanupLoop runs a cleanup once (after the boot restore) and then every
// hour. It blocks; call it in its own goroutine.
func (p *appPublisher) cleanupLoop(ctx context.Context) {
	p.cleanup(ctx)
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.cleanup(ctx)
		}
	}
}

// stagedDirComplete reports whether dest already holds exactly the
// version's files, each at the size its row says, and no other file.
func stagedDirComplete(dest string, files []appFile) bool {
	info, err := os.Stat(dest)
	if err != nil || !info.IsDir() {
		return false
	}
	want := map[string]int64{}
	for _, f := range files {
		want[f.Path] = f.SizeBytes
	}
	seen := map[string]bool{}
	err = filepath.WalkDir(dest, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(dest, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		size, ok := want[rel]
		if !ok || fi.Size() != size {
			return errStagedIncomplete
		}
		seen[rel] = true
		return nil
	})
	if err != nil {
		return false
	}
	return len(seen) == len(want)
}

var errStagedIncomplete = &stagedIncompleteError{}

type stagedIncompleteError struct{}

func (*stagedIncompleteError) Error() string { return "staged directory is incomplete" }
