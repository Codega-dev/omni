package source

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
)

const dslHead = `
table Groups {
  id    uuid  pk  default(gen_random_uuid())
  name  text
}
`

func dslWith(table string) string { return dslHead + table }

const goodTable = `
table acme_Notes {
  id        uuid  pk  default(gen_random_uuid())
  group_id  uuid      ->Groups.id
  title     text  searchable
  secret    text  searchable  hidden
  plain     text
  body      text  ?  searchable

  @scoped
  @timestamps
}
`

// fakeTable is an in-memory GraphQL endpoint for one table.
type fakeTable struct {
	mu      sync.Mutex
	rows    []map[string]any // sorted by id
	queries []string
	err     error
}

var (
	reGT    = regexp.MustCompile(`_gt: "([^"]*)"`)
	reEQ    = regexp.MustCompile(`_eq: "([^"]*)"`)
	reLimit = regexp.MustCompile(`limit: (\d+)`)
)

func (f *fakeTable) query(_ context.Context, q string, _ map[string]any, into any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, q)
	if f.err != nil {
		return f.err
	}
	var out []map[string]any
	limit := 1 << 30
	if m := reLimit.FindStringSubmatch(q); m != nil {
		fmt.Sscan(m[1], &limit)
	}
	for _, r := range f.rows {
		id := r["id"].(string)
		if m := reGT.FindStringSubmatch(q); m != nil && !(id > m[1]) {
			continue
		}
		if m := reEQ.FindStringSubmatch(q); m != nil && id != m[1] {
			continue
		}
		out = append(out, r)
		if len(out) == limit {
			break
		}
	}
	*(into.(*map[string][]map[string]any)) = map[string][]map[string]any{"acme_Notes": out}
	return nil
}

func (f *fakeTable) listCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, q := range f.queries {
		if !strings.Contains(q, "_eq:") {
			n++
		}
	}
	return n
}

func tableSpec() Spec {
	return Spec{ID: "t", Driver: DriverTable, Location: map[string]string{"table": "acme_Notes"}}.WithDefaults()
}

func newTestDriver(dsl string, f *fakeTable) *TableDriver {
	return NewTableDriver(tableSpec(), f.query, func(context.Context) (string, error) { return dsl, nil })
}

func row(id, group, title string) map[string]any {
	r := map[string]any{"id": id, "updatedAt": "2026-01-01T00:00:00Z", "title": title}
	if group != "" {
		r["groupId"] = group
	}
	return r
}

func TestTableRefusals(t *testing.T) {
	cases := []struct {
		name, dsl, want string
	}{
		{"missing", dslWith(""), "does not exist"},
		{"not scoped", dslWith("table acme_Notes {\n id uuid pk default(gen_random_uuid())\n group_id uuid ->Groups.id\n title text searchable\n}\n"), "not @scoped"},
		{"personal", dslWith("table acme_Notes {\n id uuid pk default(gen_random_uuid())\n group_id uuid ->Groups.id\n owner_id uuid ->Groups.id\n title text searchable\n @scoped\n @personal(owner_id)\n}\n"), "@personal"},
		{"permissions", dslWith("table acme_Notes {\n id uuid pk default(gen_random_uuid())\n group_id uuid ->Groups.id\n title text searchable\n @scoped\n @permissions(read: member, write: admin)\n}\n"), "@permissions"},
		{"abac", dslWith("table acme_Notes {\n id uuid pk default(gen_random_uuid())\n group_id uuid ->Groups.id\n amount int abac\n title text searchable\n @scoped\n}\n"), "abac"},
		{"no searchable", dslWith("table acme_Notes {\n id uuid pk default(gen_random_uuid())\n group_id uuid ->Groups.id\n title text\n hid text searchable hidden\n @scoped\n}\n"), "no searchable text column"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := newTestDriver(c.dsl, &fakeTable{}).List(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestTableColumnSelection(t *testing.T) {
	d := newTestDriver(dslWith(goodTable), &fakeTable{})
	sh, err := d.shape(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range sh.columns {
		got = append(got, c.Name)
	}
	if strings.Join(got, ",") != "title,body" {
		t.Fatalf("columns = %v, want title,body (searchable, not hidden, declaration order)", got)
	}
}

func TestTableListPagesAndPrincipals(t *testing.T) {
	f := &fakeTable{}
	n := 2*tablePageSize + 5 // three pages
	for i := 0; i < n; i++ {
		g := "g1"
		if i == 7 {
			g = "" // no group: must be skipped
		}
		f.rows = append(f.rows, row(fmt.Sprintf("id%05d", i), g, "t"))
	}
	items, err := newTestDriver(dslWith(goodTable), f).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(f.queries) != 3 {
		t.Fatalf("%d queries, want 3 pages", len(f.queries))
	}
	for _, q := range f.queries {
		if !strings.Contains(q, "limit: 1000") || !strings.Contains(q, "orderBy: [{field: ID, direction: ASC}]") {
			t.Errorf("query lacks explicit limit/order: %s", q)
		}
	}
	if len(items) != n-1 {
		t.Fatalf("%d items, want %d (one groupless row skipped)", len(items), n-1)
	}
	for _, it := range items {
		if len(it.Principals) == 0 {
			t.Fatalf("item %s has empty principals", it.ID)
		}
		if it.ID == "id00007" {
			t.Fatal("groupless row was listed")
		}
		if it.Type != RowType || it.Version != "2026-01-01T00:00:00Z" || it.Principals[0] != "group:g1" {
			t.Fatalf("item = %+v", it)
		}
	}
}

func TestTableReadRendersBlocks(t *testing.T) {
	f := &fakeTable{rows: []map[string]any{
		{"id": "a", "groupId": "g", "title": "Hello", "body": "World text"},
		{"id": "b", "groupId": "g", "title": "Only title", "body": nil},
	}}
	d := newTestDriver(dslWith(goodTable), f)
	got, err := d.Read(context.Background(), "a")
	if err != nil || string(got) != "title: Hello\n\nbody: World text" {
		t.Fatalf("got %q, %v", got, err)
	}
	got, _ = d.Read(context.Background(), "b")
	if string(got) != "title: Only title" {
		t.Fatalf("empty column not skipped: %q", got)
	}
	got, err = d.Read(context.Background(), "gone")
	if err != nil || len(got) != 0 {
		t.Fatalf("vanished row: %q, %v", got, err)
	}
}

func TestTableDefaultIntervalAndValidate(t *testing.T) {
	if tableSpec().Interval != DefaultTableInterval {
		t.Fatalf("interval = %v", tableSpec().Interval)
	}
	if err := (Spec{ID: "x", Driver: DriverTable}).Validate(); err == nil {
		t.Fatal("table without location.table validated")
	}
	if _, err := NewDriver(tableSpec(), Deps{}); err == nil {
		t.Fatal("NewDriver without deps succeeded")
	}
	if _, err := NewDriver(tableSpec(), Deps{Query: (&fakeTable{}).query, DSL: func(context.Context) (string, error) { return "", nil }}); err != nil {
		t.Fatal(err)
	}
}

func TestParseConfigTable(t *testing.T) {
	specs, err := ParseConfig("table:acme_Notes")
	if err != nil {
		t.Fatal(err)
	}
	s := specs[0]
	if s.Driver != DriverTable || s.Location["table"] != "acme_Notes" || s.Interval != DefaultTableInterval {
		t.Fatalf("spec = %+v", s)
	}
	if _, err := ParseConfig("table:"); err == nil {
		t.Fatal("empty table accepted")
	}
}

// ---- manager: SyncItem and lost access -------------------------------------

type memStore struct{ specs []Spec }

func (m memStore) ListSpecs(context.Context) ([]Spec, error) { return m.specs, nil }

func newTableManager(f *fakeTable, idx Indexer) *Manager {
	return NewManager(memStore{[]Spec{tableSpec()}}, idx, Deps{
		Query: f.query,
		DSL:   func(context.Context) (string, error) { return dslWith(goodTable), nil },
	}, 1)
}

func TestSyncItemIndexesAndDeletesWithoutList(t *testing.T) {
	f := &fakeTable{rows: []map[string]any{{"id": "a", "groupId": "g", "updatedAt": "v2", "title": "Hi"}}}
	idx := newFakeIndexer()
	m := newTableManager(f, idx)
	ctx := context.Background()

	if err := m.SyncItem(ctx, "t", "a"); err != nil {
		t.Fatal(err)
	}
	if len(idx.indexed) != 1 || idx.indexed[0] != "a" || idx.state["a"] != "v2" {
		t.Fatalf("indexed = %v state = %v", idx.indexed, idx.state)
	}
	f.mu.Lock()
	f.rows = nil
	f.mu.Unlock()
	if err := m.SyncItem(ctx, "t", "a"); err != nil {
		t.Fatal(err)
	}
	if len(idx.deleted) != 1 || idx.deleted[0] != "a" {
		t.Fatalf("deleted = %v", idx.deleted)
	}
	if n := f.listCalls(); n != 0 {
		t.Fatalf("SyncItem listed the table %d time(s)", n)
	}
}

// principalsIndexer records the principals a document was indexed with.
type principalsIndexer struct {
	*fakeIndexer
	principals map[string][]string
}

func (p *principalsIndexer) IndexDoc(ctx context.Context, d Doc) error {
	p.mu.Lock()
	p.principals[d.DocID] = d.Principals
	p.mu.Unlock()
	return p.fakeIndexer.IndexDoc(ctx, d)
}

func TestPrincipalsReachIndexDoc(t *testing.T) {
	f := &fakeTable{rows: []map[string]any{{"id": "a", "groupId": "g9", "title": "Hi"}}}
	idx := &principalsIndexer{newFakeIndexer(), map[string][]string{}}
	if _, err := Sync(context.Background(), tableSpec(), newTestDriver(dslWith(goodTable), f), idx); err != nil {
		t.Fatal(err)
	}
	if p := idx.principals["a"]; len(p) != 1 || p[0] != "group:g9" {
		t.Fatalf("principals = %v", p)
	}
}

func TestNotAuthorizedPurgesIndexedSourceOnly(t *testing.T) {
	denied := errors.New("graphql: not authorized to read acme_notes")
	ctx := context.Background()

	f := &fakeTable{err: denied}
	idx := newFakeIndexer()
	idx.state["a"], idx.state["b"] = "v", "v"
	m := newTableManager(f, idx)
	m.SyncOne(ctx, "t")
	if len(idx.deleted) != 2 {
		t.Fatalf("deleted = %v, want both documents", idx.deleted)
	}
	if st := m.Status("t"); !strings.Contains(st.Reason, "not authorized") {
		t.Fatalf("reason = %q", st.Reason)
	}

	idx2 := newFakeIndexer()
	m2 := newTableManager(&fakeTable{err: denied}, idx2)
	m2.SyncOne(ctx, "t")
	if len(idx2.deleted) != 0 {
		t.Fatalf("never-indexed source touched the index: %v", idx2.deleted)
	}
	if st := m2.Status("t"); !strings.Contains(st.Reason, "not authorized") {
		t.Fatalf("reason = %q", st.Reason)
	}
}

func TestSubscriptionStartsOnlyAfterSuccessfulSweep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan string, 4)
	sub := func(ctx context.Context, field string, _ func(context.Context, string), _ func(context.Context)) {
		started <- field
		<-ctx.Done()
	}

	f := &fakeTable{err: errors.New("not authorized to read acme_notes")}
	m := newTableManager(f, newFakeIndexer())
	m.SetSubscribe(sub)
	m.SyncOne(ctx, "t")
	select {
	case field := <-started:
		t.Fatalf("subscribed (%s) before access was granted", field)
	default:
	}

	f.mu.Lock()
	f.err = nil
	f.mu.Unlock()
	m.SyncOne(ctx, "t")
	if field := <-started; field != "acme_NotesEvents" {
		t.Fatalf("field = %q", field)
	}
	m.StopSource("t")
}
