package main

import (
	"bufio"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func loadPaths() ([]string, error) {
	confs, err := filepath.Glob(filepath.Join(cfg.PathsDir, "*.conf"))
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, conf := range confs {
		f, err := os.Open(conf)
		if err != nil {
			return nil, err
		}
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line != "" && !strings.HasPrefix(line, "#") {
				paths = append(paths, line)
			}
		}
		f.Close()
	}
	return paths, nil
}

func backupPaths(client blobStore, st *localState, now time.Time) error {
	paths, err := loadPaths()
	if err != nil {
		return err
	}
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			log.Printf("paths: stat %s: %v", p, err)
			continue
		}
		mtime := info.ModTime().UTC().Format(time.RFC3339)
		if st.PathMtimes[p] == mtime {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			log.Printf("paths: read %s: %v", p, err)
			continue
		}
		key := cfg.B2Prefix + "/paths/" + strings.TrimPrefix(p, "/")
		if err := client.Upload(key, data); err != nil {
			log.Printf("paths: upload %s: %v", p, err)
			continue
		}
		st.PathMtimes[p] = mtime
		log.Printf("paths: uploaded %s", p)
	}
	return nil
}

func restorePaths(client blobStore) error {
	paths, err := loadPaths()
	if err != nil {
		return err
	}
	for _, p := range paths {
		// This runs at every start: a file already here may be newer than
		// its backup, so only a missing one is restored.
		if _, err := os.Lstat(p); err == nil {
			continue
		}
		key := cfg.B2Prefix + "/paths/" + strings.TrimPrefix(p, "/")
		data, err := client.Download(key)
		if err != nil {
			log.Printf("restore paths: download %s: %v", p, err)
			continue
		}
		if data == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			log.Printf("restore paths: mkdir %s: %v", filepath.Dir(p), err)
			continue
		}
		if err := os.WriteFile(p, data, 0600); err != nil {
			log.Printf("restore paths: write %s: %v", p, err)
			continue
		}
		log.Printf("restore paths: restored %s", p)
	}
	return nil
}
