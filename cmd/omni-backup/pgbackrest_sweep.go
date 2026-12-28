package main

import (
	"log"
	"strings"

	"example.com/omni/internal/b2"
)

// hiddenVersionStore is the slice of the B2 client the hidden-version
// sweep needs: list every version under a prefix, delete one version.
type hiddenVersionStore interface {
	ListFileVersions(prefix string) ([]b2.FileVersion, error)
	DeleteFile(fileID, fileName string) error
}

// sweepHiddenVersions deletes, for good, the hidden (non-latest) versions
// of objects under prefix. Deleting through S3 only hides an object on B2
// and hidden versions are still billed, so once a day after an expire the
// agent deletes them for real. A visible (latest) version is never
// deleted. The prefix is the only scope: nothing outside it is listed or
// deleted.
func sweepHiddenVersions(store hiddenVersionStore, prefix string) error {
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	versions, err := store.ListFileVersions(prefix)
	if err != nil {
		return err
	}
	visible := b2.VisibleFileVersion(versions)
	deleted := 0
	for _, v := range versions {
		if v.Action != "upload" {
			continue // hide/start markers are not billable uploads
		}
		if cur, ok := visible[v.FileName]; ok && cur.FileID == v.FileID {
			continue // visible version: never deleted
		}
		if !strings.HasPrefix(v.FileName, prefix) {
			continue // defense in depth: never touch anything outside the prefix
		}
		if err := store.DeleteFile(v.FileID, v.FileName); err != nil {
			log.Printf("pgbackrest sweep: delete hidden %s (%s): %v", v.FileName, v.FileID, err)
			continue
		}
		deleted++
	}
	if deleted > 0 {
		log.Printf("pgbackrest sweep: deleted %d hidden versions under %s", deleted, prefix)
	}
	return nil
}
