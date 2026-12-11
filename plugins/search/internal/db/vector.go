package db

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrVectorExtension is wrapped by every error Open returns because the
// pgvector extension is missing, cannot be created, or is too old. It is a
// fault that never fixes itself, so callers register the plugin unconfigured
// with its message instead of crash-looping.
var ErrVectorExtension = errors.New("pgvector extension unavailable")

// minVector is the oldest pgvector the schema works with: halfvec and bit
// indexing arrived in 0.7.0, iterative index scans in 0.8.0.
var minVector = [2]int{0, 8}

// vectorVersionOK reports whether an extversion string such as "0.10.0" is at
// least 0.8. It compares major and minor numerically, never as strings.
func vectorVersionOK(v string) bool {
	parts := strings.Split(strings.TrimSpace(v), ".")
	if len(parts) < 2 {
		return false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	if maj != minVector[0] {
		return maj > minVector[0]
	}
	return min >= minVector[1]
}

// ensureVector creates the vector extension when absent and checks its
// version. dbName only feeds the error message.
func (d *DB) ensureVector(ctx context.Context, dbName string) error {
	fix := fmt.Sprintf("install pgvector 0.8.0 or later and run CREATE EXTENSION vector in %s as a superuser", dbName)
	if _, err := d.pool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
		return fmt.Errorf("db: %w: cannot create extension in database %s (%v): %s", ErrVectorExtension, dbName, err, fix)
	}
	var ver string
	if err := d.pool.QueryRow(ctx, `SELECT extversion FROM pg_extension WHERE extname = 'vector'`).Scan(&ver); err != nil {
		return fmt.Errorf("db: %w: extension not present in database %s (%v): %s", ErrVectorExtension, dbName, err, fix)
	}
	if !vectorVersionOK(ver) {
		return fmt.Errorf("db: %w: database %s has pgvector %s, need 0.8.0 or later: %s", ErrVectorExtension, dbName, ver, fix)
	}
	return nil
}
