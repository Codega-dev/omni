package gitrepo

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// manyRepo opens a partial clone of an origin whose history holds files that
// a later commit removed, so their blobs are not local. It returns the repo
// and the bytes by version.
func manyRepo(t *testing.T, files map[string][]byte) (*Repo, map[string][]byte) {
	t.Helper()
	url, seed := filterOrigin(t)
	want := map[string][]byte{}
	for name, b := range files {
		p := filepath.Join(seed, "many", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		want[Version(b)] = b
	}
	gitOut(t, seed, "add", ".")
	gitOut(t, seed, "commit", "-m", "add many")
	gitOut(t, seed, "rm", "-rq", "many")
	gitOut(t, seed, "commit", "-m", "remove many")
	gitOut(t, seed, "push", "origin", "main")
	r, err := Open(Config{URL: url, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return r, want
}

func ids(m map[string][]byte) []string {
	var out []string
	for id := range m {
		out = append(out, id)
	}
	return sortedStrings(out)
}

// localMissing counts the ids the clone does not hold.
func localMissing(t *testing.T, dir string, list []string) int {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "cat-file", "--batch-check")
	cmd.Stdin = strings.NewReader(idLines(list))
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(out), " missing")
}

func packs(t *testing.T, dir string) int {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, ".git", "objects", "pack", "*.pack"))
	if err != nil {
		t.Fatal(err)
	}
	return len(m)
}

// readAll follows Rest to the end, checking that each call makes progress and
// accounts for every id once.
func readAll(t *testing.T, r *Repo, ask []string) (files map[string][]byte, big []TooLarge, calls int) {
	t.Helper()
	files = map[string][]byte{}
	for len(ask) > 0 {
		res, err := r.ReadMany(ask)
		if err != nil {
			t.Fatalf("ReadMany: %v", err)
		}
		calls++
		if len(res.Files)+len(res.TooLarge) == 0 {
			t.Fatalf("no progress on %d ids", len(ask))
		}
		total := 0
		for id, b := range res.Files {
			if _, dup := files[id]; dup {
				t.Fatalf("%s answered twice", id)
			}
			files[id] = b
			total += len(b)
		}
		if total > ReadManyBudget {
			t.Fatalf("answered %d bytes, budget %d", total, ReadManyBudget)
		}
		big = append(big, res.TooLarge...)
		ask = res.Rest
	}
	return files, big, calls
}

func equalFiles(t *testing.T, got, want map[string][]byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d files, want %d", len(got), len(want))
	}
	for id, b := range want {
		if g, ok := got[id]; !ok || g == nil || !bytes.Equal(g, b) {
			t.Fatalf("%s: wrong bytes (%d, want %d)", id, len(g), len(b))
		}
	}
}

// TestReadMany_PartialCloneFetchesOnce: many blobs a partial clone lacks come
// back byte-exact, fetched in one pack; a repeated id is answered once.
func TestReadMany_PartialCloneFetchesOnce(t *testing.T) {
	src := map[string][]byte{
		"empty":  {},
		"binary": {0x00, 0xff, '\n', 0x80, 0x00},
		"nonl":   []byte("no newline"),
		"crlf":   []byte("a\r\nb\r\n"),
	}
	for i := 0; i < 200; i++ {
		src[fmt.Sprintf("f%03d.md", i)] = []byte(fmt.Sprintf("file %d\n", i))
	}
	r, want := manyRepo(t, src)
	ask := ids(want)
	if n := localMissing(t, r.mainDir, ask); n != len(ask) {
		t.Fatalf("%d of %d blobs missing before the read; the test needs them all", n, len(ask))
	}
	before := packs(t, r.mainDir)
	got, big, calls := readAll(t, r, append(append([]string{}, ask...), ask[0], ask[1]))
	equalFiles(t, got, want)
	if len(big) != 0 || calls != 1 {
		t.Fatalf("too_large %v, calls %d", big, calls)
	}
	if n := packs(t, r.mainDir) - before; n != 1 {
		t.Fatalf("%d packs added, want one fetch", n)
	}
}

// TestReadMany_BudgetAndTooLarge: following Rest returns everything, and a
// blob over the budget is listed, once, wherever it sits.
func TestReadMany_BudgetAndTooLarge(t *testing.T) {
	blob := func(n int) []byte {
		b := make([]byte, n)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	huge := blob(ReadManyBudget + 1)
	src := map[string][]byte{"exact": blob(ReadManyBudget), "huge": huge, "empty": {}}
	for i := 0; i < 7; i++ {
		src[fmt.Sprintf("mb%d", i)] = blob(2 << 20)
	}
	r, want := manyRepo(t, src)
	hugeID := Version(huge)
	delete(want, hugeID)
	ask := append(ids(want), hugeID, hugeID)

	first, err := r.ReadMany(ask)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Rest) == 0 || len(first.TooLarge) != 1 {
		t.Fatalf("first call: rest %d, too_large %v", len(first.Rest), first.TooLarge)
	}
	if rest := first.Rest; rest[0] != ask[len(first.Files)] {
		t.Fatalf("answers do not follow request order")
	}
	got, big, calls := readAll(t, r, ask)
	equalFiles(t, got, want)
	if len(big) != 1 || big[0] != (TooLarge{Version: hugeID, Size: int64(len(huge))}) || calls < 3 {
		t.Fatalf("too_large %v, calls %d", big, calls)
	}
	only, err := r.ReadMany([]string{hugeID})
	if err != nil || len(only.Files) != 0 || len(only.Rest) != 0 || len(only.TooLarge) != 1 {
		t.Fatalf("huge alone: %+v, %v", only, err)
	}
}

// TestReadMany_Refusals: bad, unknown and non-blob ids and too many ids are
// errors naming the problem.
func TestReadMany_Refusals(t *testing.T) {
	r, want := manyRepo(t, map[string][]byte{"a": []byte("a\n"), "b": []byte("b\n")})
	good := ids(want)
	tree := gitOut(t, r.mainDir, "rev-parse", "HEAD^{tree}")
	head := gitOut(t, r.mainDir, "rev-parse", "HEAD")
	unknown := strings.Repeat("0123", 10)
	for _, bad := range []string{
		"", "HEAD", "--batch-all-objects", good[0] + "\n" + good[1], good[0] + "\n", " " + good[0],
		good[0] + " x", strings.ToUpper(tree), good[0][:39], tree, head, unknown,
	} {
		res, err := r.ReadMany([]string{good[0], bad, good[1]})
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", bad)) || len(res.Files) != 0 {
			t.Errorf("ReadMany(%q) = %d files, %v; want an error naming it", bad, len(res.Files), err)
		}
	}
	many := make([]string, ReadManyMaxIDs+1)
	for i := range many {
		many[i] = good[0]
	}
	if _, err := r.ReadMany(many); err == nil || !strings.Contains(err.Error(), "at most 5000") {
		t.Errorf("too many ids: %v", err)
	}
	if res, err := r.ReadMany(many[:ReadManyMaxIDs]); err != nil || len(res.Files) != 1 {
		t.Errorf("at the limit: %d files, %v", len(res.Files), err)
	}
	if res, err := r.ReadMany(nil); err != nil || res.Files == nil || res.Rest == nil || res.TooLarge == nil {
		t.Errorf("empty request: %+v, %v", res, err)
	}
}

// TestReadMany_OriginGone: local blobs still read; a missing one is an error
// that names it.
func TestReadMany_OriginGone(t *testing.T) {
	r, want := manyRepo(t, map[string][]byte{"a": []byte("a\n")})
	gitOut(t, r.mainDir, "remote", "set-url", "origin", "file:///nonexistent/origin.git")
	local := Version([]byte("hello\n"))
	if res, err := r.ReadMany([]string{local}); err != nil || string(res.Files[local]) != "hello\n" {
		t.Fatalf("local blob: %+v, %v", res, err)
	}
	gone := ids(want)[0]
	if _, err := r.ReadMany([]string{local, gone}); err == nil || !strings.Contains(err.Error(), gone) {
		t.Fatalf("missing blob with no origin: %v", err)
	}
}
