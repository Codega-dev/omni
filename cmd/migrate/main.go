// Command migrate applies a DSL bundle to the schema directory and runs
// the regen + migrate + record pipeline. It is the elevated counterpart
// to cmd/omni: the server runs as the omni-app user with DML-only
// Postgres credentials, this binary runs as the omni-migrator user with
// DDL credentials. The privilege boundary is at the Postgres role, not
// the OS — the migrator is not setuid.
//
// Usage:
//
//	migrate apply [--allow-destructive] <schema-dir>
//
// The directory may contain *.dsl files; they are concatenated through
// the parser and then re-emitted as the canonical schema/ tree. The
// in-process migrator (gen/migration) then introspects the live
// database, computes the DDL diff against the desired schema, and
// applies it in a single transaction.
//
// A successful apply also records the schema: one fragment per *.dsl
// file plus a schema_versions row when the merged text changed — the
// same bookkeeping the server writes on /schema/apply and first-boot
// seed, so the next boot serves the new DSL instead of the older
// recorded one.
//
// --allow-destructive opts into emitting ops that could destroy data
// or fail on populated tables (DROP TABLE, DROP COLUMN, ALTER TYPE,
// ADD NOT NULL without default). Without it, the migrator refuses on
// the first such op and exits non-zero with the refusal reason.
//
// No HTTP, no admin tokens — invocation is by SSH (prod) or by hand
// (dev).
//
// On success, exit code 0. On any failure (parse, codegen, migrate),
// the per-step log is printed to stderr and exit code is non-zero.
// The server is NOT signalled — the caller is responsible for
// restarting it (typically `systemctl restart omni-server` or
// `docker compose restart server`) so it loads the recorded schema.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"example.com/omni/devops"
	"example.com/omni/gen/migration"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "apply":
		os.Exit(runApply(os.Args[2:]))
	case "-h", "--help", "help":
		usage()
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "migrate: unknown subcommand %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "Usage: migrate apply [--allow-destructive] <schema-dir>")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "  Reads *.dsl from <schema-dir>, regenerates the generated/ tree,")
	fmt.Fprintln(os.Stderr, "  runs the in-process migrator (gen/migration) against the")
	fmt.Fprintln(os.Stderr, "  DATABASE_URL from the omni.ini layers, and records the schema version +")
	fmt.Fprintln(os.Stderr, "  fragments so the next server boot serves the new DSL.")
	fmt.Fprintln(os.Stderr, "  The migrator introspects the live")
	fmt.Fprintln(os.Stderr, "  schema, diffs against the desired state, and applies the DDL")
	fmt.Fprintln(os.Stderr, "  in a single transaction.")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "  --allow-destructive permits DROP TABLE / DROP COLUMN /")
	fmt.Fprintln(os.Stderr, "  ALTER TYPE / ADD NOT NULL without default. Without the flag,")
	fmt.Fprintln(os.Stderr, "  the migrator first asks the omni-backup daemon for one full")
	fmt.Fprintln(os.Stderr, "  pre-migration backup and proceeds iff it succeeds (the")
	fmt.Fprintln(os.Stderr, "  covering backup is logged with the apply); with no daemon")
	fmt.Fprintln(os.Stderr, "  reachable it refuses on the first such op (exit code 1).")
	fmt.Fprintln(os.Stderr, "  Ini (omni.ini): OMNI_BACKUP_SOCK (default /run/omni-backup/omni-backup.sock), OMNI_BACKUP_STATE, OMNI_BACKUP_TIMEOUT.")
}

func runApply(args []string) int {
	// Hand-rolled flag parse: only one positional plus an optional
	// --allow-destructive. The flag package would do this but pulls
	// in std-flag's help text we don't want.
	var (
		allowDestructive bool
		positional       []string
	)
	for _, a := range args {
		switch a {
		case "--allow-destructive":
			allowDestructive = true
		case "-h", "--help":
			usage()
			return 0
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(os.Stderr, "apply: unknown flag %q\n", a)
				return 2
			}
			positional = append(positional, a)
		}
	}
	if len(positional) != 1 {
		fmt.Fprintln(os.Stderr, "apply: expected exactly one positional argument (the schema directory)")
		return 2
	}
	schemaDir, err := filepath.Abs(positional[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "apply: resolving schema dir:", err)
		return 1
	}
	if _, err := os.Stat(schemaDir); err != nil {
		fmt.Fprintln(os.Stderr, "apply: schema dir:", err)
		return 1
	}

	// devops.Apply resolves cfg paths relative to the current working
	// directory, so cd into the codegen module root. The schemaDir we
	// were given may or may not be inside that root; if it isn't, we
	// stage its files into <moduleRoot>/schema before invoking Apply.
	moduleRoot, err := findCodegenModuleRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, "apply:", err)
		return 1
	}
	if err := os.Chdir(moduleRoot); err != nil {
		fmt.Fprintln(os.Stderr, "apply: chdir module root:", err)
		return 1
	}

	cfg := devops.Config{
		SchemaDir:        relOrAbs(moduleRoot, schemaDir),
		AllowDestructive: allowDestructive,
	}
	res, err := devops.Apply(cfg)
	for _, step := range res.Steps {
		fmt.Fprintln(os.Stderr, step)
	}
	if err != nil {
		// Surface destructive-op refusal distinctly so an operator
		// knows to re-run with --allow-destructive (or fix the DSL).
		if migration.IsDestructiveError(err) {
			fmt.Fprintln(os.Stderr, "apply: REFUSED —", err)
			fmt.Fprintln(os.Stderr, "       re-run with --allow-destructive to permit, after confirming the drop is intentional")
			return 1
		}
		fmt.Fprintln(os.Stderr, "apply: FAILED —", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "apply: ok (%d files generated under %s/)\n",
		res.GeneratedFiles, cmpOr(cfg.GeneratedDir, "generated"))
	return 0
}

// findCodegenModuleRoot walks upward from cwd looking for go.mod
// containing module path "example.com/omni". In dev (`go run
// ./cmd/migrate`) cwd is already inside the module.
func findCodegenModuleRoot() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getwd: %w", err)
	}
	for d := cwd; d != filepath.Dir(d); d = filepath.Dir(d) {
		gomod := filepath.Join(d, "go.mod")
		if b, err := os.ReadFile(gomod); err == nil {
			if strings.Contains(string(b), "module example.com/omni") {
				return d, nil
			}
		}
	}
	return "", fmt.Errorf("could not locate the omni module root from %s (run from inside the checkout)", cwd)
}

func relOrAbs(base, target string) string {
	if rel, err := filepath.Rel(base, target); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return target
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
