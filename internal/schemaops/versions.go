package schemaops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"
)

// --- schema source of truth: the schema_versions table ---

const schemaVersionsDDL = `create table if not exists schema_versions (
	id          bigserial   primary key,
	dsl         text        not null,
	hash        text        not null,
	applied_by  text,
	applied_at  timestamptz not null default now()
)`

// EnsureSchemaVersions creates the versions table when missing. Like the
// fragments table, it is server-owned infrastructure — never part of the
// DSL schema, never on the GraphQL surface.
func EnsureSchemaVersions(ctx context.Context, db DB) error {
	_, err := db.Exec(ctx, schemaVersionsDDL)
	return err
}

// LatestSchemaDSL returns the most recently recorded DSL, or ok=false when
// no version was ever recorded.
func LatestSchemaDSL(ctx context.Context, db DB) ([]byte, bool, error) {
	var dsl string
	err := db.QueryRow(ctx, `select dsl from schema_versions order by id desc limit 1`).Scan(&dsl)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("load latest schema version: %w", err)
	}
	return []byte(dsl), true, nil
}

// InsertSchemaVersion records DSL as a new version row unconditionally —
// callers compare first (RecordDir does) and skip duplicate inserts for
// identical submits.
func InsertSchemaVersion(ctx context.Context, db DB, dsl, by string) error {
	sum := sha256.Sum256([]byte(dsl))
	_, err := db.Exec(ctx, `insert into schema_versions (dsl, hash, applied_by) values ($1, $2, $3)`,
		dsl, hex.EncodeToString(sum[:]), by)
	return err
}

// RecordDir records a schema directory as the desired state: every *.dsl
// file becomes its fragment (upserted by file name), then a new
// schema_versions row is inserted when the merged text differs from the
// latest recording. It returns whether a new version was recorded.
//
// This is the bookkeeping half of an apply, shared by every path that
// mutates schema state — the server's /schema/apply, boot seeding, and
// the offline CLIs (devops.Apply / cmd/migrate). One implementation is
// what keeps them from disagreeing: a CLI apply that migrated DDL
// without recording used to leave the server serving the older
// recorded DSL on the next boot. Call only after the DDL migrated
// successfully; recording never runs on failure.
func RecordDir(ctx context.Context, db DB, schemaDir, by string) (bool, error) {
	if err := EnsureSchemaVersions(ctx, db); err != nil {
		return false, fmt.Errorf("ensure schema_versions: %w", err)
	}
	if err := EnsureSchemaFragments(ctx, db); err != nil {
		return false, fmt.Errorf("ensure schema_fragments: %w", err)
	}
	files, err := readSchemaDirFiles(schemaDir)
	if err != nil {
		return false, err
	}
	frags := make([]Fragment, 0, len(files))
	for _, f := range files {
		if err := PutSchemaFragment(ctx, db, f.Name, f.DSL); err != nil {
			return false, err
		}
		frags = append(frags, Fragment{Name: f.Name, DSL: f.DSL})
	}
	sort.Slice(frags, func(i, j int) bool { return frags[i].Name < frags[j].Name })
	merged := string(MergeSchemaFragments(frags))
	latest, ok, err := LatestSchemaDSL(ctx, db)
	if err != nil {
		return false, err
	}
	if ok && string(latest) == merged {
		return false, nil
	}
	if err := InsertSchemaVersion(ctx, db, merged, by); err != nil {
		return false, fmt.Errorf("record schema version: %w", err)
	}
	return true, nil
}

// DirDrift compares a schema directory against recorded fragments and
// describes every mismatch: files whose content differs, files with no
// recorded fragment, and recorded fragments with no file on disk. It
// reads only — the caller decides whether a mismatch is worth
// surfacing (boot logs it; offline tools may fail on it).
//
// Comparison is per-file, so the differing banner formats of MergeDir
// ("# --- file.dsl ---" per file) and MergeSchemaFragments never
// produce false positives.
func DirDrift(schemaDir string, frags []Fragment) ([]string, error) {
	files, err := readSchemaDirFiles(schemaDir)
	if err != nil {
		return nil, err
	}
	recorded := make(map[string]string, len(frags))
	for _, f := range frags {
		recorded[f.Name] = f.DSL
	}
	var out []string
	for _, f := range files {
		want, ok := recorded[f.Name]
		if !ok {
			out = append(out, fmt.Sprintf("schema file %s.dsl has no recorded fragment", f.Name))
			continue
		}
		if normalizeFragmentDSL(want) != normalizeFragmentDSL(f.DSL) {
			out = append(out, fmt.Sprintf("schema file %s.dsl differs from its recorded fragment", f.Name))
		}
	}
	names := make(map[string]bool, len(files))
	for _, f := range files {
		names[f.Name] = true
	}
	fragNames := make([]string, 0, len(frags))
	for _, f := range frags {
		if !names[f.Name] {
			fragNames = append(fragNames, f.Name)
		}
	}
	sort.Strings(fragNames)
	for _, n := range fragNames {
		out = append(out, fmt.Sprintf("recorded fragment %q has no file on disk", n))
	}
	return out, nil
}
