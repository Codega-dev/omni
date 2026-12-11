package schemaops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"example.com/omni/gen/parser"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Schema fragments: the recorded schema as a SET of named parts rather than
// one text.
//
// The directory on disk is already a merge of named *.dsl files (see
// parser.MergeDir); this gives the database the same shape. `core` is omni's
// own vocabulary; a plugin that owns tables owns a fragment named for it. That
// buys three things a single blob cannot:
//
//   - a plugin can deliver its vocabulary without anyone hand-merging it into
//     someone else's text;
//   - the database says who owns what, so an extraction is checkable rather
//     than a matter of remembering;
//   - re-applying after a fragment changes is a re-merge, not a diff-and-patch
//     of one growing string.
//
// schema_versions is unchanged and still holds the history of MERGED results —
// fragments are the desired state, schema_versions the record of what was
// actually applied. Same split as the plugins roster (desired) versus
// Plugins (observed).
//
// Like schema_versions and plugins, this is infrastructure the server manages
// directly: server-owned DDL, deliberately not part of the DSL schema and not
// on the GraphQL surface.
//
// These helpers live here (not in the server command) because every path that
// mutates schema state must share them: the /schema/* endpoints, boot seeding,
// and the offline CLIs (devops.Apply / cmd/migrate). Two writers of this
// bookkeeping once disagreed; one implementation is what keeps them honest.

// DB is the slice of pgx used by the fragment/version helpers. *pgx.Conn,
// *pgxpool.Pool, and pgx.Tx all satisfy it, so the same code runs inside the
// server's pools, inside an apply transaction, and in offline tools.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Transactor is a DB that can open a transaction. Needed only by
// ReplaceAllFragments, which must delete+rewrite atomically.
type Transactor interface {
	DB
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Fragment is one named part of the recorded schema. UpdatedAt is
// the last write time (database clock); boot compares it against
// the disk file's mtime for per-fragment last-writer-wins.
type Fragment struct {
	Name      string
	DSL       string
	UpdatedAt time.Time
	// OwnerKind is core, plugin or group; OwnerID is the group's uuid or the
	// plugin's name (empty for core). Empty columns are a legacy row the
	// boot reconcile has not backfilled yet; FragmentOwner reads them.
	OwnerKind string
	OwnerID   string
}

const schemaFragmentsDDL = `create table if not exists schema_fragments (
	name       text        primary key,
	dsl        text        not null,
	updated_at timestamptz not null default now()
)`

// schemaFragmentsOwnerDDL adds the owner columns to a table that predates
// them. Ownership is read from these columns, never parsed from the name.
const schemaFragmentsOwnerDDL = `alter table schema_fragments
	add column if not exists owner_kind text,
	add column if not exists owner_id   text`

func EnsureSchemaFragments(ctx context.Context, db DB) error {
	if _, err := db.Exec(ctx, schemaFragmentsDDL); err != nil {
		return err
	}
	_, err := db.Exec(ctx, schemaFragmentsOwnerDDL)
	return err
}

// SeedSchemaFragments fills an empty fragment table from the schema directory,
// one fragment per *.dsl file, named for the file. It is a no-op once any
// fragment exists — after first boot the database is authoritative, exactly as
// it is for schema_versions.
//
// The file-per-fragment mapping is the point: `mci.dsl` on disk becomes
// fragment `mci`, so the boundary drawn in the filesystem is the boundary the
// database records, and moving that file out to its plugin later changes who
// supplies the fragment, not what the schema is.
func SeedSchemaFragments(ctx context.Context, db DB, schemaDir string) error {
	var n int
	if err := db.QueryRow(ctx, `select count(*) from schema_fragments`).Scan(&n); err != nil {
		return fmt.Errorf("count schema fragments: %w", err)
	}
	if n > 0 {
		return nil
	}
	files, err := readSchemaDirFiles(schemaDir)
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := PutSchemaFragment(ctx, db, f.Name, f.DSL); err != nil {
			return err
		}
	}
	return nil
}

// DirFragment is one *.dsl file read from a schema directory.
// ModTime is the file's mtime (disk clock); boot compares it
// against the recorded fragment's UpdatedAt for per-fragment
// last-writer-wins.
type DirFragment struct {
	Name    string // file name without the .dsl suffix
	DSL     string
	ModTime time.Time
}

// ReadSchemaDirFiles returns every *.dsl file in dir, sorted by file
// name. Used by RecordDir, SeedSchemaFragments, and the boot
// adoption check — one reader so all three agree on the mapping.
func ReadSchemaDirFiles(schemaDir string) ([]DirFragment, error) {
	entries, err := os.ReadDir(schemaDir)
	if err != nil {
		return nil, fmt.Errorf("read schema dir %s: %w", schemaDir, err)
	}
	var out []DirFragment
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".dsl") {
			continue
		}
		full := filepath.Join(schemaDir, e.Name())
		body, err := os.ReadFile(full)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", e.Name(), err)
		}
		var mod time.Time
		if info, err := os.Stat(full); err == nil {
			mod = info.ModTime()
		}
		out = append(out, DirFragment{Name: strings.TrimSuffix(e.Name(), ".dsl"), DSL: string(body), ModTime: mod})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// readSchemaDirFiles is ReadSchemaDirFiles by its historic name.
func readSchemaDirFiles(schemaDir string) ([]DirFragment, error) {
	return ReadSchemaDirFiles(schemaDir)
}

func PutSchemaFragment(ctx context.Context, db DB, name, dsl string) error {
	return PutOwnedSchemaFragment(ctx, db, Fragment{Name: name, DSL: dsl})
}

// PutOwnedSchemaFragment upserts a fragment with its owner columns. An empty
// owner on f leaves an existing row's owner alone (a re-record of text must
// not erase attribution); a non-empty one sets it.
func PutOwnedSchemaFragment(ctx context.Context, db DB, f Fragment) error {
	name, dsl := f.Name, f.DSL
	// updated_at moves only when the content actually changes: a
	// mechanical re-record of identical text (whole-schema POST,
	// offline apply, boot adopt-commit) must not refresh the
	// timestamp, or every file would read as "stale behind a newer
	// push" on the next boot and the last-writer-wins signal would
	// be meaningless.
	_, err := db.Exec(ctx, `
		insert into schema_fragments (name, dsl, owner_kind, owner_id)
		values ($1, $2, nullif($3, ''), nullif($4, ''))
		on conflict (name) do update set dsl = excluded.dsl,
			owner_kind = coalesce(excluded.owner_kind, schema_fragments.owner_kind),
			owner_id = case when excluded.owner_kind is null then schema_fragments.owner_id
				else excluded.owner_id end,
			updated_at = CASE WHEN schema_fragments.dsl IS DISTINCT FROM excluded.dsl
				THEN now() ELSE schema_fragments.updated_at END`,
		name, dsl, f.OwnerKind, f.OwnerID)
	if err != nil {
		return fmt.Errorf("write schema fragment %q: %w", name, err)
	}
	return nil
}

func DeleteSchemaFragment(ctx context.Context, db DB, name string) error {
	_, err := db.Exec(ctx, `delete from schema_fragments where name = $1`, name)
	return err
}

// LoadSchemaFragments returns every fragment, sorted by name.
func LoadSchemaFragments(ctx context.Context, db DB) ([]Fragment, error) {
	rows, err := db.Query(ctx, `select name, dsl, updated_at, coalesce(owner_kind, ''), coalesce(owner_id, '') from schema_fragments order by name`)
	if err != nil {
		return nil, fmt.Errorf("load schema fragments: %w", err)
	}
	defer rows.Close()
	var out []Fragment
	for rows.Next() {
		var f Fragment
		if err := rows.Scan(&f.Name, &f.DSL, &f.UpdatedAt, &f.OwnerKind, &f.OwnerID); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// normalizeFragmentDSL reduces a fragment body to its semantic
// content: full-line comments and blank lines carry no meaning
// (the lexer ignores both), so two bodies that differ only in
// comments describe the same schema. Comparisons (adoption,
// staleness, drift) all run on this form — otherwise a
// whole-schema round-trip, which re-emits blocks without their
// file-level comments, would read as perpetual drift on every
// commented file.
func normalizeFragmentDSL(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		b.WriteString(t)
		b.WriteByte('\n')
	}
	return b.String()
}

// fragmentBlockKey is the ownership key: kind + name, the same key
// routeWholeSchema uses. A `rename WorkflowStates` block and the
// `table WorkflowStates` block are different owners.
func fragmentBlockKey(kind, name string) string {
	return kind + "\x00" + name
}

// joinBlockTexts re-emits kept blocks the way routeWholeSchema does:
// joined by a blank line with a trailing newline. Callers only rewrite
// fragments that actually lost a block, so untouched fragments keep
// their verbatim text (comments included).
func joinBlockTexts(texts []string) string {
	if len(texts) == 0 {
		return ""
	}
	return strings.Join(texts, "\n\n") + "\n"
}

// stripBlocks removes every block whose key is in remove from dsl,
// returning the rebuilt DSL and the removed blocks. A fragment that
// keeps everything is reported with keptAll so the caller can preserve
// its verbatim text.
func stripBlocks(dsl string, remove map[string]bool) (kept string, keptAll bool, removed []parser.Block) {
	blocks := parser.SplitBlocks([]byte(dsl))
	if len(blocks) == 0 {
		return dsl, true, nil
	}
	var keptTexts []string
	for _, b := range blocks {
		if remove[fragmentBlockKey(b.Kind, b.Name)] {
			removed = append(removed, b)
			continue
		}
		keptTexts = append(keptTexts, b.Text)
	}
	if len(removed) == 0 {
		return dsl, true, nil
	}
	return joinBlockTexts(keptTexts), false, removed
}

// CheckNoDuplicateBlocks reports a block declared by more than one
// fragment, naming both owners: `block "Tasks" is declared by
// fragments core and mci`. Only a database predating single-owner
// enforcement can hold this state; new writes (adoption, fragment
// pushes) strip instead of duplicating, so this is the loud failure
// for the old rows rather than a parse error at a line number in a
// file that does not exist on disk.
func CheckNoDuplicateBlocks(frags []Fragment) error {
	owners := map[string][]string{}
	display := map[string]string{}
	seenInFrag := map[string]map[string]bool{}
	for _, f := range frags {
		for _, b := range parser.SplitBlocks([]byte(f.DSL)) {
			key := fragmentBlockKey(b.Kind, b.Name)
			if display[key] == "" {
				display[key] = b.Name
			}
			if seenInFrag[key] == nil {
				seenInFrag[key] = map[string]bool{}
			}
			if seenInFrag[key][f.Name] {
				continue
			}
			seenInFrag[key][f.Name] = true
			owners[key] = append(owners[key], f.Name)
		}
	}
	var dupKeys []string
	for key, names := range owners {
		if len(names) > 1 {
			dupKeys = append(dupKeys, key)
		}
	}
	if len(dupKeys) == 0 {
		return nil
	}
	sort.Slice(dupKeys, func(i, j int) bool { return display[dupKeys[i]] < display[dupKeys[j]] })
	key := dupKeys[0]
	names := append([]string(nil), owners[key]...)
	sort.Strings(names)
	return fmt.Errorf("block %q is declared by fragments %s", display[key], strings.Join(names, " and "))
}

// WithFragmentExclusive is WithFragment plus the single-owner rule for
// per-fragment writes: every block the submitted fragment declares is
// removed from any other fragment that also holds it. A fragment left
// empty is dropped. It returns the merged set and the moved blocks as
// "Tasks: core -> mci" (sorted). An empty dsl is a withdrawal: the
// fragment is removed and nothing moves.
func WithFragmentExclusive(frags []Fragment, name, dsl string) (next []Fragment, moved []string) {
	if dsl == "" {
		return WithFragment(frags, name, dsl), nil
	}
	claimed := map[string]bool{}
	var order []string
	for _, b := range parser.SplitBlocks([]byte(dsl)) {
		key := fragmentBlockKey(b.Kind, b.Name)
		if !claimed[key] {
			claimed[key] = true
			order = append(order, key)
		}
	}
	_ = order
	next = WithFragment(frags, name, dsl)
	out := make([]Fragment, 0, len(next))
	for _, f := range next {
		if f.Name == name {
			out = append(out, f)
			continue
		}
		kept, keptAll, removed := stripBlocks(f.DSL, claimed)
		if keptAll {
			out = append(out, f)
			continue
		}
		for _, b := range removed {
			moved = append(moved, fmt.Sprintf("%s: %s -> %s", b.Name, f.Name, name))
		}
		if kept == "" {
			continue
		}
		f.DSL = kept
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	sort.Strings(moved)
	return out, moved
}

// AdoptDiskFiles merges recorded fragments with schema-directory
// files under per-fragment last-writer-wins: the two paths from the
// operator model — GUI pushes (batched, explicit, recorded with a
// fresh updated_at) and file edits (dev hands, RPM releases,
// fresh mtimes) — each win where they are newest, and never
// silently clobber the other.
//
//   - file with no fragment (new .dsl): adopted.
//   - same content: kept (no-op regardless of timestamps).
//   - content differs, file mtime >= fragment updated_at: the file
//     is adopted. Covers dev edits, RPM replacements, and the
//     pathological equal-timestamp case (disk is the release).
//   - content differs, fragment strictly newer: kept, and the name
//     is reported as stale (disk is behind an explicit push —
//     worth a warning, not a revert).
//   - fragment with no file (API-owned vocabulary, plugin
//     approvals): always kept. File removal never deletes recorded
//     state; withdrawal stays an explicit apply.
//
// A block has exactly one owning fragment. After choosing each
// fragment's text, every block declared by an adopted file is removed
// from every other fragment: a file that declares a block takes it
// from any other fragment on adoption. A fragment left empty is
// dropped from the result — the caller deletes its row when the
// adoption commits (only on successful migrate; never before).
//
// It returns the merged set (name-sorted, the desired schema), the
// adopted file names in merge order, and the moved blocks as
// "Tasks: core -> mci" (sorted). Pure: no I/O, no DB.
func AdoptDiskFiles(frags []Fragment, files []DirFragment) (merged []Fragment, adopted []string, moved []string) {
	recorded := make(map[string]Fragment, len(frags))
	for _, f := range frags {
		recorded[f.Name] = f
	}
	seen := make(map[string]bool, len(files))
	out := make([]Fragment, 0, len(frags)+len(files))
	for _, file := range files {
		seen[file.Name] = true
		cur, ok := recorded[file.Name]
		if !ok {
			out = append(out, Fragment{Name: file.Name, DSL: file.DSL})
			adopted = append(adopted, file.Name)
			continue
		}
		if normalizeFragmentDSL(cur.DSL) == normalizeFragmentDSL(file.DSL) {
			out = append(out, cur)
			continue
		}
		if file.ModTime.IsZero() || (!cur.UpdatedAt.IsZero() && cur.UpdatedAt.After(file.ModTime)) {
			// Fragment strictly newer, or file undatable:
			// an explicit push wins over disk.
			out = append(out, cur)
			continue
		}
		out = append(out, Fragment{Name: file.Name, DSL: file.DSL, UpdatedAt: cur.UpdatedAt, OwnerKind: cur.OwnerKind, OwnerID: cur.OwnerID})
		adopted = append(adopted, file.Name)
	}
	for _, f := range frags {
		if !seen[f.Name] {
			out = append(out, f)
		}
	}
	// Single owner per block: every block an adopted file declares
	// leaves every other fragment. A file that declares a block takes
	// it — the push that routed the block to another fragment earlier
	// cannot hold it twice after the file catches up.
	adoptedSet := make(map[string]bool, len(adopted))
	fileDSL := make(map[string]string, len(files))
	for _, file := range files {
		fileDSL[file.Name] = file.DSL
	}
	for _, name := range adopted {
		adoptedSet[name] = true
	}
	owner := map[string]string{}
	contested := map[string]bool{}
	blockDisplay := map[string]string{}
	for _, name := range adopted {
		for _, b := range parser.SplitBlocks([]byte(fileDSL[name])) {
			key := fragmentBlockKey(b.Kind, b.Name)
			if blockDisplay[key] == "" {
				blockDisplay[key] = b.Name
			}
			if prev, ok := owner[key]; ok && prev != name {
				contested[key] = true
				continue
			}
			owner[key] = name
		}
	}
	for key := range contested {
		delete(owner, key)
	}
	final := make([]Fragment, 0, len(out))
	for _, f := range out {
		if len(owner) == 0 {
			final = append(final, f)
			continue
		}
		// Blocks owned by this fragment stay; blocks owned by
		// another adopted file leave. Contested blocks (claimed by
		// two adopted files at once) stay everywhere so the
		// duplicate check fails loudly instead of picking a winner.
		remove := map[string]bool{}
		for key, newOwner := range owner {
			if newOwner != f.Name {
				remove[key] = true
			}
		}
		if len(remove) == 0 {
			final = append(final, f)
			continue
		}
		// Adopted fragments already hold exactly their file's
		// blocks; only strip fragments that did not adopt (kept
		// pushes, API-owned vocabulary, unchanged files). An
		// adopted fragment whose file omits a block it used to hold
		// already dropped it by replacing its whole text.
		if adoptedSet[f.Name] {
			final = append(final, f)
			continue
		}
		kept, keptAll, removed := stripBlocks(f.DSL, remove)
		if keptAll {
			final = append(final, f)
			continue
		}
		for _, b := range removed {
			moved = append(moved, fmt.Sprintf("%s: %s -> %s", b.Name, f.Name, owner[fragmentBlockKey(b.Kind, b.Name)]))
		}
		if kept == "" {
			continue
		}
		f.DSL = kept
		final = append(final, f)
	}
	out = final
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	sort.Strings(adopted)
	sort.Strings(moved)
	return out, adopted, moved
}

// StaleDiskFiles names recorded fragments whose disk file exists
// with different content but an older-or-equal mtime — i.e. the
// cases AdoptDiskFiles kept the fragment for. Callers warn on
// these: someone pushed via the API after the file was last
// written, and the file is now stale.
func StaleDiskFiles(frags []Fragment, files []DirFragment) []string {
	recorded := make(map[string]Fragment, len(frags))
	for _, f := range frags {
		recorded[f.Name] = f
	}
	var out []string
	for _, file := range files {
		cur, ok := recorded[file.Name]
		if !ok || normalizeFragmentDSL(cur.DSL) == normalizeFragmentDSL(file.DSL) {
			continue
		}
		if file.ModTime.IsZero() || (!cur.UpdatedAt.IsZero() && cur.UpdatedAt.After(file.ModTime)) {
			out = append(out, file.Name)
		}
	}
	sort.Strings(out)
	return out
}

// MergeSchemaFragments concatenates fragments in name order into the one DSL
// text everything downstream parses. Byte-identical to what parser.MergeDir
// produces for the same content under the same names, so seeding from disk and
// merging from the database agree.
//
// A block must live in exactly one fragment: callers validate the input
// with CheckNoDuplicateBlocks first, so a merge that still holds one block
// in two fragments (only an old database can hold it) fails naming both
// owners instead of surfacing a parse error at a line number in a file
// that does not exist on disk.
func MergeSchemaFragments(frags []Fragment) []byte {
	var buf strings.Builder
	for _, f := range frags {
		fmt.Fprintf(&buf, "# --- %s.dsl ---\n", f.Name)
		buf.WriteString(f.DSL)
		buf.WriteByte('\n')
	}
	return []byte(buf.String())
}

// WithFragment returns the fragment set with `name` set to `dsl`. An empty dsl
// removes the fragment, which is how a withdrawal is expressed — though note
// that dropping a fragment plans as destructive, so it needs allowDestructive
// like any other removal. Uninstalling a plugin does NOT do this: its tables
// and rows outlive it, and removing them is a separate, explicit decision.
func WithFragment(frags []Fragment, name, dsl string) []Fragment {
	out := make([]Fragment, 0, len(frags)+1)
	found := false
	for _, f := range frags {
		if f.Name != name {
			out = append(out, f)
			continue
		}
		found = true
		if dsl != "" {
			out = append(out, Fragment{Name: name, DSL: dsl, UpdatedAt: f.UpdatedAt, OwnerKind: f.OwnerKind, OwnerID: f.OwnerID})
		}
	}
	if !found && dsl != "" {
		out = append(out, Fragment{Name: name, DSL: dsl})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ReplaceAllFragments rewrites the fragment set in one transaction: fragments
// not present in `next` are gone, which is how a whole-schema apply that
// dropped every block of a fragment removes it. Unchanged fragments keep
// their updated_at (same conditional rule as PutSchemaFragment) so an
// endpoint apply that merely re-records the set does not manufacture
// "newer pushes" out of identical text.
func ReplaceAllFragments(ctx context.Context, db Transactor, next []Fragment) error {
	// Reject duplicate names up front: the old wipe-and-reinsert
	// surfaced them as a PK violation mid-transaction (and rolled
	// back); the upsert form would silently collapse them, so the
	// check moves here. Either way a bad set changes nothing.
	seen := make(map[string]bool, len(next))
	for _, f := range next {
		if seen[f.Name] {
			return fmt.Errorf("replace fragments: duplicate fragment %q", f.Name)
		}
		seen[f.Name] = true
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	want := make(map[string]bool, len(next))
	for _, f := range next {
		want[f.Name] = true
		if _, err := tx.Exec(ctx, `
			insert into schema_fragments (name, dsl, owner_kind, owner_id)
			values ($1, $2, nullif($3, ''), nullif($4, ''))
			on conflict (name) do update set dsl = excluded.dsl,
				owner_kind = coalesce(excluded.owner_kind, schema_fragments.owner_kind),
				owner_id = case when excluded.owner_kind is null then schema_fragments.owner_id
					else excluded.owner_id end,
				updated_at = CASE WHEN schema_fragments.dsl IS DISTINCT FROM excluded.dsl
					THEN now() ELSE schema_fragments.updated_at END`,
			f.Name, f.DSL, f.OwnerKind, f.OwnerID); err != nil {
			return err
		}
	}
	// Delete what `next` dropped. Done by name list rather than
	// wipe-and-reinsert so surviving rows keep their timestamps.
	var names []string
	rows, err := tx.Query(ctx, `select name from schema_fragments`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, n := range names {
		if !want[n] {
			if _, err := tx.Exec(ctx, `delete from schema_fragments where name = $1`, n); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}
