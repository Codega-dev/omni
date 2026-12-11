// Package devops orchestrates the schema-update pipeline that
// cmd/codegen-migrate runs: parse the DSL, regenerate the derived
// files (atlas HCL + bootstrap.go) via pipeline.Generate, then shell
// out to atlas to apply the migration. The runtime engine reads the
// IR directly, so there is no Go code to generate per schema change;
// only atlas needs to be on PATH.
//
// **invariant:** Apply does not write the input DSL files — the caller
// places them under <SchemaDir>/ before invoking. Apply only writes the
// derived generated/ tree.
// **invariant:** Apply is not concurrency-safe — it mutates the
// filesystem and the live database. Callers must serialise.
package devops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/migration"
	"example.com/omni/gen/parser"
	"example.com/omni/gen/pipeline"
	"example.com/omni/internal/schemaops"
	"example.com/omni/internal/serverini"
)

// Config controls Apply. Zero values mean "use defaults for a codegen
// module mounted at the current working directory."
type Config struct {
	// SchemaDir defaults to "schema". Every *.dsl in it is the schema —
	// there is no privileged merged file.
	SchemaDir    string
	GeneratedDir string // default: "generated"

	// SkipMigrate lets tests exercise the in-process pipeline
	// without touching a real database (no introspect, no apply).
	SkipMigrate bool

	// DatabaseURL is the database the migration runs against. Empty
	// resolves DATABASE_URL from the omni.ini layers under the working
	// directory (serverini) — never from the environment.
	DatabaseURL string

	// AllowDestructive lets the native migrator emit DROP/ALTER ops
	// that could destroy data or fail on populated tables. Default
	// false — Apply returns a migration.DestructiveError on the first
	// such op, leaving the caller (cmd/codegen-migrate) to surface
	// the refusal and require an explicit opt-in flag.
	AllowDestructive bool
}

func (c *Config) fill() {
	if c.SchemaDir == "" {
		c.SchemaDir = "schema"
	}
	if c.GeneratedDir == "" {
		c.GeneratedDir = "generated"
	}
	if c.DatabaseURL == "" {
		c.DatabaseURL = serverini.Values(".")["DATABASE_URL"]
	}
}

// Result summarises what Apply did so callers can surface it.
type Result struct {
	GeneratedFiles int      // count of files written under GeneratedDir
	Steps          []string // human-readable per-step log lines
}

// WriteSchemaFiles atomically writes the supplied (path → content) map
// into dir. Paths must be plain filenames (no separators); a path
// containing "/" or ".." is rejected — the dir is the trust boundary
// between the host that uploaded the DSL and the server filesystem.
// Pre-existing files in dir that aren't in the map are NOT removed
// (use a separate prune pass if needed; rotation is the caller's job).
func WriteSchemaFiles(dir string, files map[string]string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	for name, content := range files {
		if name == "" || strings.ContainsAny(name, "/\\") || name == ".." {
			return fmt.Errorf("refusing to write %q: schema file names must be plain (no separators)", name)
		}
		dst := filepath.Join(dir, name)
		tmp, err := os.CreateTemp(dir, ".dsl-*")
		if err != nil {
			return fmt.Errorf("tempfile in %s: %w", dir, err)
		}
		tmpPath := tmp.Name()
		if _, err := tmp.WriteString(content); err != nil {
			tmp.Close()
			os.Remove(tmpPath)
			return fmt.Errorf("write %s: %w", name, err)
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmpPath)
			return fmt.Errorf("close %s: %w", name, err)
		}
		if err := os.Rename(tmpPath, dst); err != nil {
			os.Remove(tmpPath)
			return fmt.Errorf("rename to %s: %w", dst, err)
		}
	}
	return nil
}

// Apply runs the full schema-update pipeline. Callers must have placed
// the new DSL files under cfg.SchemaDir (use WriteSchemaFiles) before
// invoking.
func Apply(cfg Config) (*Result, error) {
	cfg.fill()
	res := &Result{}

	// The whole directory is the schema — same merge the server seeds from,
	// so the generated tree can never describe a different schema than the
	// one the engine boots on.
	schema, err := parser.ParseDir(cfg.SchemaDir)
	if err != nil {
		return res, err
	}
	files, err := pipeline.Generate(schema)
	if err != nil {
		return res, fmt.Errorf("pipeline.Generate: %w", err)
	}
	for _, f := range files {
		dst := filepath.Join(cfg.GeneratedDir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return res, fmt.Errorf("mkdir for %s: %w", dst, err)
		}
		if err := os.WriteFile(dst, f.Content, 0o644); err != nil {
			return res, fmt.Errorf("write %s: %w", dst, err)
		}
	}
	res.GeneratedFiles = len(files)
	res.Steps = append(res.Steps, fmt.Sprintf("pipeline: %d files written under %s/", len(files), cfg.GeneratedDir))

	if !cfg.SkipMigrate {
		if err := ensureExtensions(res, cfg.DatabaseURL, schema); err != nil {
			return res, err
		}
		// Covering backup before DDL: without the explicit flag,
		// destructive ops proceed iff one on-demand full backup
		// proves the current bytes are covered. The backup lands
		// before any DDL runs; its key is recorded with the
		// version below, so the apply names its own restore
		// point. No daemon (dev) keeps today's behavior: refuse
		// without the flag.
		allow, err := ensureCoveringBackup(res, cfg)
		if err != nil {
			return res, err
		}
		if err := applyMigration(res, cfg.DatabaseURL, schema, allow); err != nil {
			return res, err
		}
		if err := applySeriesDDL(res, cfg.DatabaseURL, schema); err != nil {
			return res, err
		}
		// Record what was applied, the same bookkeeping the server
		// writes on /schema/apply and first-boot seed
		// (schemaops.RecordDir): one fragment per *.dsl file plus a
		// schema_versions row when the merged text changed. Without
		// this, an offline apply migrates the DDL but the next boot
		// serves the older recorded DSL — the database and the
		// server disagreeing about what is applied. Runs only after
		// every migration step succeeded; recording never runs on
		// failure.
		if err := recordSchemaVersion(res, cfg); err != nil {
			return res, err
		}
	}
	return res, nil
}

// ensureCoveringBackup resolves whether destructive ops may run
// and, on the backup path, takes the covering backup first. It
// returns the effective allow flag for the migration (and records
// the covering key as a result step on the backup path).
// A broken backup subsystem is a hard error — no DDL without the
// promised net. An absent one (dev) falls back to the flag as
// before.
func ensureCoveringBackup(res *Result, cfg Config) (bool, error) {
	decision, err := schemaops.EnsureMigrationBackup(
		context.Background(), cfg.AllowDestructive, schemaops.DefaultBackupPolicy())
	if err != nil {
		return false, err
	}
	if decision.Cover != nil {
		res.Steps = append(res.Steps, "covering backup: "+decision.Reason)
		return true, nil
	}
	return decision.Allow, nil
}

// recordSchemaVersion records the applied schema directory via
// schemaops.RecordDir and reports the outcome as a result step. A
// changed recording means the next boot serves new DSL; unchanged
// means the apply was DDL-convergent against already-recorded state.
func recordSchemaVersion(res *Result, cfg Config) error {
	dsn := cfg.DatabaseURL
	if dsn == "" {
		return fmt.Errorf("record schema: no DATABASE_URL in the omni.ini layers")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("record schema: connect: %w", err)
	}
	defer conn.Close(ctx)
	changed, err := schemaops.RecordDir(ctx, conn, cfg.SchemaDir, "devops.Apply")
	if err != nil {
		return fmt.Errorf("record schema: %w", err)
	}
	if changed {
		res.Steps = append(res.Steps, "recorded schema version from "+cfg.SchemaDir+"/")
	} else {
		res.Steps = append(res.Steps, "recorded schema: unchanged (already recorded)")
	}
	return nil
}

// applyMigration runs the in-process introspect→plan→apply pipeline
// against DATABASE_URL. Replaces the previous `atlas schema apply`
// shell-out. The whole DDL plan executes inside one transaction:
// failure rolls back, success commits.
//
// AllowDestructive flows through to migration.PlanOptions. When false
// (the default), a destructive op in the plan causes Migrate to return
// a migration.DestructiveError; applyMigration logs which op was
// refused and bubbles the error up so cmd/codegen-migrate can exit
// non-zero with a clear "re-run with --allow-destructive" message.
func applyMigration(res *Result, dsn string, s ir.Schema, allowDestructive bool) error {
	if dsn == "" {
		res.Steps = append(res.Steps, "migrate on DATABASE_URL: SKIPPED — no DATABASE_URL in the omni.ini layers")
		return fmt.Errorf("migrate: no DATABASE_URL in the omni.ini layers")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		res.Steps = append(res.Steps, fmt.Sprintf("migrate on DATABASE_URL: FAILED — connect: %v", err))
		return fmt.Errorf("migrate: connect: %w", err)
	}
	defer conn.Close(ctx)

	ops, err := migration.Migrate(ctx, conn, s, migration.PlanOptions{
		AllowDestructive: allowDestructive,
	})
	if err != nil {
		if migration.IsDestructiveError(err) {
			res.Steps = append(res.Steps,
				fmt.Sprintf("migrate on DATABASE_URL: REFUSED — %v", err))
		} else {
			res.Steps = append(res.Steps,
				fmt.Sprintf("migrate on DATABASE_URL: FAILED — %v", err))
		}
		return err
	}
	if len(ops) == 0 {
		res.Steps = append(res.Steps, "migrate on DATABASE_URL: no-op (schema already in sync)")
		return nil
	}
	for _, op := range ops {
		res.Steps = append(res.Steps, "  applied: "+op.Description())
	}
	res.Steps = append(res.Steps,
		fmt.Sprintf("migrate on DATABASE_URL: %d op(s) applied", len(ops)))
	return nil
}

// applySeriesDDL runs migration.GenerateSeriesDDL against the live DB
// after atlas's HCL has been applied. Atlas creates the tables; this
// turns each series table into a TimescaleDB hypertable and installs
// the retention policy. Idempotent — each statement uses
// `if_not_exists` so re-runs are no-ops.
func applySeriesDDL(res *Result, dsn string, s ir.Schema) error {
	sql := migration.GenerateSeriesDDL(s)
	if sql == "" {
		return nil
	}
	if dsn == "" {
		res.Steps = append(res.Steps, "series DDL: no DATABASE_URL in the omni.ini layers, skipped")
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		step := fmt.Sprintf("series DDL on DATABASE_URL: FAILED — connect: %v", err)
		res.Steps = append(res.Steps, step)
		return fmt.Errorf("series DDL: connect: %w", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, sql); err != nil {
		step := fmt.Sprintf("series DDL on DATABASE_URL: FAILED — %v", err)
		res.Steps = append(res.Steps, step)
		return fmt.Errorf("series DDL: exec: %w", err)
	}
	res.Steps = append(res.Steps, "series DDL on DATABASE_URL: applied")
	return nil
}

// ensureExtensions installs every Postgres extension the schema needs
// on the live DB (DATABASE_URL) before the migrator runs. The
// generated DDL references extension-provided types (e.g. `ltree`,
// `vector(N)`) but doesn't declare the extensions themselves — without
// this step, the migrator's first CREATE TABLE on any schema using
// ltree would fail.
//
// Connects with a short timeout; CREATE EXTENSION IF NOT EXISTS is a
// no-op when the extension already exists, so re-running Apply is
// cheap. A missing DATABASE_URL is reported as an error since the
// migrator step right after would fail with the same condition.
func ensureExtensions(res *Result, dsn string, s ir.Schema) error {
	exts := migration.RequiredExtensions(s)
	if len(exts) == 0 {
		return nil
	}
	if dsn == "" {
		res.Steps = append(res.Steps, "extensions: SKIPPED — no DATABASE_URL in the omni.ini layers")
		return nil
	}
	if err := installExtensions(dsn, exts); err != nil {
		step := fmt.Sprintf("extensions on DATABASE_URL: FAILED — %v", err)
		res.Steps = append(res.Steps, step)
		return fmt.Errorf("ensure extensions on DATABASE_URL: %w", err)
	}
	res.Steps = append(res.Steps,
		fmt.Sprintf("extensions on DATABASE_URL: ensured %v", exts))
	return nil
}

// installExtensions opens one short-lived connection to dsn and runs
// `CREATE EXTENSION IF NOT EXISTS` for each name. Postgres requires
// superuser to create most extensions; the dev creds (postgres/postgres)
// satisfy this. Production migrations run under a role that already
// has the extensions, so this is a fast no-op there too.
func installExtensions(dsn string, exts []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	for _, ext := range exts {
		// pgx parameterised queries can't carry an identifier in this
		// position; the ext name comes from RequiredExtensions which
		// returns a closed set of identifiers (currently just "ltree").
		// New entries must be added to that allow-list, not user-supplied.
		if _, err := conn.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS "+ext); err != nil {
			return fmt.Errorf("CREATE EXTENSION %s: %w", ext, err)
		}
	}
	return nil
}
