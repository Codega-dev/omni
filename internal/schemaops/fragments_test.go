package schemaops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWithFragment covers the three moves an operator has: approve a new
// fragment, update one, and withdraw one.
func TestWithFragment(t *testing.T) {
	base := []Fragment{{Name: "core", DSL: "table Tickets {\n  id uuid pk\n}\n"}}

	added := WithFragment(base, "mci", "ticket Bugs {\n  severity text\n}\n")
	if len(added) != 2 || added[0].Name != "core" || added[1].Name != "mci" {
		t.Fatalf("approving a new fragment gave %v", added)
	}

	updated := WithFragment(added, "mci", "ticket Bugs {\n  severity text\n  repo text\n}\n")
	if len(updated) != 2 || !strings.Contains(updated[1].DSL, "repo") {
		t.Errorf("update did not replace the fragment: %v", updated)
	}

	withdrawn := WithFragment(added, "mci", "")
	if len(withdrawn) != 1 || withdrawn[0].Name != "core" {
		t.Errorf("withdrawal gave %v, want just core", withdrawn)
	}
}

// TestMergeSchemaFragments_ByteIdentical documents the merge contract the
// first-boot seed depends on: pre-sorted fragments join behind per-file
// banners, exactly like parser.MergeDir lays files out. (Callers sort:
// loadSchemaFragments orders by name, withFragment re-sorts.)
func TestMergeSchemaFragments_ByteIdentical(t *testing.T) {
	got := string(MergeSchemaFragments([]Fragment{
		{Name: "core", DSL: "table Alpha {\n  id uuid pk\n}\n"},
		{Name: "mci", DSL: "table Gamma {\n  id uuid pk\n}\n"},
	}))
	want := "# --- core.dsl ---\ntable Alpha {\n  id uuid pk\n}\n\n" +
		"# --- mci.dsl ---\ntable Gamma {\n  id uuid pk\n}\n\n"
	if got != want {
		t.Errorf("merge =\n%q\nwant\n%q", got, want)
	}
}

func writeTempDSL(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDirDrift_ReportsEveryMismatch: files edited, added, or removed on
// disk versus the recorded fragments each produce one description, and
// identical trees produce none. Boot logs these instead of silently
// serving stale schema.
func TestDirDrift_ReportsEveryMismatch(t *testing.T) {
	dir := t.TempDir()
	writeTempDSL(t, dir, "core.dsl", "table Alpha {\n  id uuid pk\n}\n")
	writeTempDSL(t, dir, "extra.dsl", "table Extra {\n  id uuid pk\n}\n")

	frags := []Fragment{
		{Name: "core", DSL: "table Alpha {\n  id uuid pk\n  drifted text\n}\n"},
		{Name: "gone", DSL: "table Gone {\n  id uuid pk\n}\n"},
	}
	got, err := DirDrift(dir, frags)
	if err != nil {
		t.Fatalf("drift: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("drift = %v, want 3 mismatches (edited, added, removed)", got)
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{"core.dsl differs", "extra.dsl has no recorded fragment", `"gone" has no file`} {
		if !strings.Contains(joined, want) {
			t.Errorf("drift output missing %q:\n%s", want, joined)
		}
	}
}

func TestDirDrift_CleanTreeIsSilent(t *testing.T) {
	dir := t.TempDir()
	writeTempDSL(t, dir, "core.dsl", "table Alpha {\n  id uuid pk\n}\n")
	writeTempDSL(t, dir, "notes.txt", "not a fragment")

	got, err := DirDrift(dir, []Fragment{{Name: "core", DSL: "table Alpha {\n  id uuid pk\n}\n"}})
	if err != nil {
		t.Fatalf("drift: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("clean tree reported drift: %v", got)
	}
}

func TestDirDrift_MissingDir(t *testing.T) {
	if _, err := DirDrift(filepath.Join(t.TempDir(), "nope"), nil); err == nil {
		t.Error("missing directory must error, not report empty drift")
	}
}

func TestAdoptDiskFiles(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	frag := func(name, dsl string, at time.Time) Fragment {
		return Fragment{Name: name, DSL: dsl, UpdatedAt: at}
	}
	file := func(name, dsl string, mod time.Time) DirFragment {
		return DirFragment{Name: name, DSL: dsl, ModTime: mod}
	}
	t.Run("identical is no-op", func(t *testing.T) {
		merged, adopted, _ := AdoptDiskFiles(
			[]Fragment{frag("core", "table A {\n  id uuid pk\n}\n", old)},
			[]DirFragment{file("core", "table A {\n  id uuid pk\n}\n", now)},
		)
		if len(adopted) != 0 {
			t.Errorf("adopted = %v, want none", adopted)
		}
		if len(merged) != 1 || merged[0].DSL != "table A {\n  id uuid pk\n}\n" {
			t.Errorf("merged = %+v", merged)
		}
	})
	t.Run("new file adopted", func(t *testing.T) {
		merged, adopted, _ := AdoptDiskFiles(
			[]Fragment{frag("core", "table A {\n  id uuid pk\n}\n", old)},
			[]DirFragment{
				file("core", "table A {\n  id uuid pk\n}\n", old),
				file("mci", "ticket Bugs {\n  severity text\n}\n", now),
			},
		)
		if len(adopted) != 1 || adopted[0] != "mci" {
			t.Errorf("adopted = %v, want [mci]", adopted)
		}
		if len(merged) != 2 {
			t.Errorf("merged = %+v, want both fragments", merged)
		}
	})
	t.Run("newer file adopts", func(t *testing.T) {
		merged, adopted, _ := AdoptDiskFiles(
			[]Fragment{frag("core", "table A {\n  id uuid pk\n}\n", old)},
			[]DirFragment{file("core", "table A {\n  id uuid pk\n  extra text\n}\n", now)},
		)
		if len(adopted) != 1 || adopted[0] != "core" {
			t.Fatalf("adopted = %v, want [core]", adopted)
		}
		if !strings.Contains(merged[0].DSL, "extra") {
			t.Errorf("merged keeps recorded text: %q", merged[0].DSL)
		}
	})
	t.Run("newer fragment keeps and reports stale", func(t *testing.T) {
		frags := []Fragment{frag("core", "table A {\n  id uuid pk\n  pushed text\n}\n", now)}
		files := []DirFragment{file("core", "table A {\n  id uuid pk\n}\n", old)}
		merged, adopted, _ := AdoptDiskFiles(frags, files)
		if len(adopted) != 0 {
			t.Errorf("adopted = %v, want none (explicit push wins)", adopted)
		}
		if !strings.Contains(merged[0].DSL, "pushed") {
			t.Errorf("merged reverted the push: %q", merged[0].DSL)
		}
		if stale := StaleDiskFiles(frags, files); len(stale) != 1 || stale[0] != "core" {
			t.Errorf("stale = %v, want [core]", stale)
		}
	})
	t.Run("fragment without file kept", func(t *testing.T) {
		merged, adopted, _ := AdoptDiskFiles(
			[]Fragment{
				frag("core", "table A {\n  id uuid pk\n}\n", old),
				frag("plugin-x", "table X {\n  id uuid pk\n}\n", now),
			},
			[]DirFragment{file("core", "table A {\n  id uuid pk\n}\n", old)},
		)
		if len(adopted) != 0 {
			t.Errorf("adopted = %v, want none", adopted)
		}
		if len(merged) != 2 {
			t.Errorf("API-owned fragment dropped: %+v", merged)
		}
	})
	t.Run("keyless pre-upgrade fragment adopts disk", func(t *testing.T) {
		// Zero UpdatedAt (a row predating the column, or any clock
		// anomaly): disk is the only evidence — adopt.
		merged, adopted, _ := AdoptDiskFiles(
			[]Fragment{{Name: "core", DSL: "table A {\n  id uuid pk\n}\n"}},
			[]DirFragment{file("core", "table A {\n  id uuid pk\n  extra text\n}\n", now)},
		)
		if len(adopted) != 1 {
			t.Errorf("adopted = %v, want [core]", adopted)
		}
		if !strings.Contains(merged[0].DSL, "extra") {
			t.Errorf("merged = %q", merged[0].DSL)
		}
	})
}

func TestNormalizeFragmentDSL(t *testing.T) {
	a := "# file header\n\ntable A {\n  id uuid pk\n}\n"
	b := "table A {\n  # inline comment\n  id uuid pk\n}\n\n"
	if normalizeFragmentDSL(a) != normalizeFragmentDSL(b) {
		t.Errorf("comment-only difference must normalize equal:\n%q\n%q",
			normalizeFragmentDSL(a), normalizeFragmentDSL(b))
	}
	c := "table A {\n  id uuid pk\n  extra text\n}\n"
	if normalizeFragmentDSL(a) == normalizeFragmentDSL(c) {
		t.Error("real content difference must not normalize equal")
	}
	// CRLF and indented comments normalize too.
	d := "# header\r\ntable A {\r\n  id uuid pk\r\n}\r\n"
	if normalizeFragmentDSL(a) != normalizeFragmentDSL(d) {
		t.Errorf("CRLF form must normalize equal:\n%q", normalizeFragmentDSL(d))
	}
}

func TestAdoptDiskFiles_CommentsOnlyIsNoOp(t *testing.T) {
	// The whole-schema round-trip re-emits blocks without their
	// file-level comments. Without normalized comparison every
	// commented file would read as perpetual drift — which is
	// exactly what happened on this box (core-auth, core-files).
	now := time.Now()
	old := now.Add(-time.Hour)
	merged, adopted, _ := AdoptDiskFiles(
		[]Fragment{{Name: "core", DSL: "table A {\n  id uuid pk\n}\n", UpdatedAt: now}},
		[]DirFragment{{Name: "core", DSL: "# header\n\ntable A {\n  id uuid pk\n}\n", ModTime: old}},
	)
	if len(adopted) != 0 {
		t.Errorf("adopted = %v, want none for comments-only difference", adopted)
	}
	if len(merged) != 1 {
		t.Errorf("merged = %+v", merged)
	}
	if stale := StaleDiskFiles(
		[]Fragment{{Name: "core", DSL: "table A {\n  id uuid pk\n}\n", UpdatedAt: now}},
		[]DirFragment{{Name: "core", DSL: "# header\n\ntable A {\n  id uuid pk\n}\n", ModTime: old}},
	); len(stale) != 0 {
		t.Errorf("stale = %v, want none for comments-only difference", stale)
	}
}

// TestAdoptDiskFiles_BlockMovesToDeclaringFile: a file that declares a
// block takes it from any other fragment on adoption. Recorded core
// holds ticket Tasks (a push routed it there when nobody owned it);
// a newer mci.dsl declares the same block. The merged result holds
// Tasks once, in mci, core is dropped, and moved names the handoff.
func TestAdoptDiskFiles_BlockMovesToDeclaringFile(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	tasks := "ticket Tasks {\n  title text\n}\n"
	other := "table Other {\n  id uuid pk\n}\n"
	frags := []Fragment{
		{Name: "core", DSL: tasks, UpdatedAt: old},
		{Name: "mci", DSL: other, UpdatedAt: old},
	}
	files := []DirFragment{
		{Name: "mci", DSL: other + "\n" + tasks, ModTime: now},
	}
	merged, adopted, moved := AdoptDiskFiles(frags, files)
	if len(adopted) != 1 || adopted[0] != "mci" {
		t.Fatalf("adopted = %v, want [mci]", adopted)
	}
	byName := map[string]string{}
	for _, f := range merged {
		byName[f.Name] = f.DSL
	}
	if _, ok := byName["core"]; ok {
		t.Errorf("core survived emptied — want it dropped, got %+v", merged)
	}
	mciDSL, ok := byName["mci"]
	if !ok {
		t.Fatalf("mci missing from merged: %+v", merged)
	}
	if !strings.Contains(mciDSL, "ticket Tasks") {
		t.Errorf("mci does not hold Tasks after adoption: %q", mciDSL)
	}
	want := "Tasks: core -> mci"
	found := false
	for _, m := range moved {
		if m == want {
			found = true
		}
	}
	if !found {
		t.Errorf("moved = %v, want it to name %q", moved, want)
	}
}

// TestAdoptDiskFiles_StrippedFragmentKeepsOtherBlocks: the same move,
// but core holds another block as well — core keeps that block instead
// of being dropped.
func TestAdoptDiskFiles_StrippedFragmentKeepsOtherBlocks(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	tasks := "ticket Tasks {\n  title text\n}\n"
	alpha := "table Alpha {\n  id uuid pk\n}\n"
	other := "table Other {\n  id uuid pk\n}\n"
	frags := []Fragment{
		{Name: "core", DSL: tasks + "\n" + alpha, UpdatedAt: old},
		{Name: "mci", DSL: other, UpdatedAt: old},
	}
	files := []DirFragment{
		{Name: "mci", DSL: other + "\n" + tasks, ModTime: now},
	}
	merged, adopted, moved := AdoptDiskFiles(frags, files)
	if len(adopted) != 1 || adopted[0] != "mci" {
		t.Fatalf("adopted = %v, want [mci]", adopted)
	}
	byName := map[string]string{}
	for _, f := range merged {
		byName[f.Name] = f.DSL
	}
	coreDSL, ok := byName["core"]
	if !ok {
		t.Fatalf("core dropped but it still holds Alpha: %+v", merged)
	}
	if strings.Contains(coreDSL, "ticket Tasks") {
		t.Errorf("core still declares Tasks after the move: %q", coreDSL)
	}
	if !strings.Contains(coreDSL, "table Alpha") {
		t.Errorf("core lost its other block in the move: %q", coreDSL)
	}
	if !strings.Contains(byName["mci"], "ticket Tasks") {
		t.Errorf("mci does not hold Tasks after adoption: %q", byName["mci"])
	}
	want := "Tasks: core -> mci"
	found := false
	for _, m := range moved {
		if m == want {
			found = true
		}
	}
	if !found {
		t.Errorf("moved = %v, want it to name %q", moved, want)
	}
}

// TestAdoptDiskFiles_StrictlyNewerFragmentStillWins: the existing
// last-writer-wins rule is unchanged — a fragment strictly newer than
// its file is kept, nothing is adopted, and nothing moves even though
// the stale file declares a block another fragment holds.
func TestAdoptDiskFiles_StrictlyNewerFragmentStillWins(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	tasks := "ticket Tasks {\n  title text\n}\n"
	other := "table Other {\n  id uuid pk\n}\n"
	frags := []Fragment{
		{Name: "core", DSL: tasks, UpdatedAt: now},
		{Name: "mci", DSL: other, UpdatedAt: now},
	}
	files := []DirFragment{
		{Name: "mci", DSL: other + "\n" + tasks, ModTime: old},
	}
	merged, adopted, moved := AdoptDiskFiles(frags, files)
	if len(adopted) != 0 {
		t.Errorf("adopted = %v, want none (explicit push wins)", adopted)
	}
	if len(moved) != 0 {
		t.Errorf("moved = %v, want none when nothing is adopted", moved)
	}
	byName := map[string]string{}
	for _, f := range merged {
		byName[f.Name] = f.DSL
	}
	if !strings.Contains(byName["core"], "ticket Tasks") {
		t.Errorf("newer core push lost Tasks: %+v", merged)
	}
}

// TestCheckNoDuplicateBlocks_NamesBothOwners: a merge input that still
// holds one block in two fragments (only an old database can hold it)
// fails naming both owners instead of a parse error at a line number.
func TestCheckNoDuplicateBlocks_NamesBothOwners(t *testing.T) {
	tasks := "ticket Tasks {\n  title text\n}\n"
	frags := []Fragment{
		{Name: "core", DSL: tasks},
		{Name: "mci", DSL: tasks},
	}
	err := CheckNoDuplicateBlocks(frags)
	if err == nil {
		t.Fatal("want duplicate error, got nil")
	}
	want := `block "Tasks" is declared by fragments core and mci`
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}

// TestWithFragmentExclusive_MovesBlock: a per-fragment apply takes the
// blocks it declares from any other fragment that also holds them.
func TestWithFragmentExclusive_MovesBlock(t *testing.T) {
	tasks := "ticket Tasks {\n  title text\n}\n"
	other := "table Other {\n  id uuid pk\n}\n"
	base := []Fragment{
		{Name: "core", DSL: tasks},
		{Name: "mci", DSL: other},
	}
	next, moved := WithFragmentExclusive(base, "mci", other+"\n"+tasks)
	byName := map[string]string{}
	for _, f := range next {
		byName[f.Name] = f.DSL
	}
	if _, ok := byName["core"]; ok {
		t.Errorf("core survived emptied — want it dropped, got %+v", next)
	}
	if !strings.Contains(byName["mci"], "ticket Tasks") {
		t.Errorf("mci does not hold Tasks: %q", byName["mci"])
	}
	want := "Tasks: core -> mci"
	found := false
	for _, m := range moved {
		if m == want {
			found = true
		}
	}
	if !found {
		t.Errorf("moved = %v, want it to name %q", moved, want)
	}
}
