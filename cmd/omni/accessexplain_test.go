package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
)

type explainMembership struct {
	userID, roleID, roleName, groupID, groupPath, origin string
}

type explainRuleRow struct {
	roleID, roleName, groupID, groupPath string
	resource, action, effect             string
	conditions                           string
}

type explainFakeDB struct {
	groups       map[string]string // id -> path
	users        map[string]bool   // id -> disabled
	memberships  []explainMembership
	rules        []explainRuleRow
	groupColumns map[string]bool // table -> has group_id
}

func (d *explainFakeDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "information_schema.columns"):
		return fakeRow{scan: func(dest ...any) error {
			if d.groupColumns[fmt.Sprint(args[0])] {
				*dest[0].(*int) = 1
				return nil
			}
			return pgx.ErrNoRows
		}}
	case strings.Contains(sql, "permission_version"):
		return fakeRow{scan: func(dest ...any) error {
			disabled, ok := d.users[fmt.Sprint(args[0])]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(*int) = 0
			*dest[1].(*bool) = disabled
			return nil
		}}
	case strings.Contains(sql, "SELECT kind FROM groups"):
		return fakeRow{scan: func(dest ...any) error {
			if _, ok := d.groups[fmt.Sprint(args[0])]; !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(**string) = strp("user")
			return nil
		}}
	case strings.Contains(sql, "path::text") && strings.Contains(sql, "FROM groups"):
		return fakeRow{scan: func(dest ...any) error {
			p, ok := d.groups[fmt.Sprint(args[0])]
			if !ok {
				return pgx.ErrNoRows
			}
			switch d := dest[0].(type) {
			case *string:
				*d = p
			case **string:
				*d = strp(p)
			}
			return nil
		}}
	}
	return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
}

type explainRowsFake struct {
	data [][]any
	idx  int
}

func (r *explainRowsFake) Close()                                       {}
func (r *explainRowsFake) Err() error                                   { return nil }
func (r *explainRowsFake) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *explainRowsFake) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *explainRowsFake) RawValues() [][]byte                          { return nil }
func (r *explainRowsFake) Values() ([]any, error)                       { return r.data[r.idx-1], nil }
func (r *explainRowsFake) Conn() *pgx.Conn                              { return nil }
func (r *explainRowsFake) Next() bool {
	if r.idx >= len(r.data) {
		return false
	}
	r.idx++
	return true
}
func (r *explainRowsFake) Scan(dest ...any) error {
	row := r.data[r.idx-1]
	for i, v := range row {
		switch d := dest[i].(type) {
		case *string:
			*d = v.(string)
		case *int32:
			*d = v.(int32)
		case *[]byte:
			*d = v.([]byte)
		}
	}
	return nil
}

func (d *explainFakeDB) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "COALESCE(m.origin"):
		var data [][]any
		for _, m := range d.memberships {
			if m.userID == fmt.Sprint(args[0]) {
				data = append(data, []any{m.roleID, m.roleName, m.groupID, m.groupPath, m.origin})
			}
		}
		return &explainRowsFake{data: data}, nil
	case strings.Contains(sql, "nlevel(mg.path)"):
		userID, resource, action, target := fmt.Sprint(args[0]), fmt.Sprint(args[1]), fmt.Sprint(args[2]), fmt.Sprint(args[3])
		var data [][]any
		for _, r := range d.rules {
			if r.resource != resource || r.action != action {
				continue
			}
			if !d.holdsRole(userID, r.roleID) {
				continue
			}
			if !fakeSQLReaches(r.groupPath, target) {
				continue
			}
			cond := []byte(nil)
			if r.conditions != "" {
				cond = []byte(r.conditions)
			}
			depth := int32(strings.Count(r.groupPath, ".") + 1)
			data = append(data, []any{r.effect, cond, depth, r.roleID, r.roleName, r.groupID, r.groupPath})
		}
		return &explainRowsFake{data: data}, nil
	}
	return nil, fmt.Errorf("unhandled query: %s", sql)
}

// fakeSQLReaches independently encodes the reach predicate in
// resolvePermissionsSQL ($4::text = ” OR mg.path @> $4::ltree OR
// mg.path = 'system'), so the fake does not reuse the handler's
// explainReaches: a drift in either is caught by the tests.
func fakeSQLReaches(groupPath, target string) bool {
	if target == "" {
		return true
	}
	if groupPath == "system" {
		return true
	}
	// mg.path @> target: groupPath is an ancestor-or-equal of target.
	g, t := strings.Split(groupPath, "."), strings.Split(target, ".")
	if len(g) > len(t) {
		return false
	}
	for i := range g {
		if g[i] != t[i] {
			return false
		}
	}
	return true
}

func (d *explainFakeDB) holdsRole(userID, roleID string) bool {
	for _, m := range d.memberships {
		if m.userID == userID && m.roleID == roleID {
			return true
		}
	}
	return false
}

const (
	exSystem  = "11111111-1111-1111-1111-111111111111"
	exAcme    = "11111111-1111-1111-1111-111111111112"
	exSales   = "11111111-1111-1111-1111-111111111113"
	exSupport = "11111111-1111-1111-1111-111111111114"
	exGlobex  = "11111111-1111-1111-1111-111111111115"

	exAlice = "22222222-2222-2222-2222-222222222221"
	exBob   = "22222222-2222-2222-2222-222222222222"
	exCarol = "22222222-2222-2222-2222-222222222223"
	exDan   = "22222222-2222-2222-2222-222222222224"
	exEve   = "22222222-2222-2222-2222-222222222225"

	exSalesRole   = "33333333-3333-3333-3333-333333333331"
	exAcmeRole    = "33333333-3333-3333-3333-333333333332"
	exSupportRole = "33333333-3333-3333-3333-333333333333"
	exGlobexRole  = "33333333-3333-3333-3333-333333333334"
	exRootRole    = "33333333-3333-3333-3333-333333333335"
)

func explainFixture() *explainFakeDB {
	return &explainFakeDB{
		groups: map[string]string{
			exSystem:  "system",
			exAcme:    "system.acme",
			exSales:   "system.acme.sales",
			exSupport: "system.acme.support",
			exGlobex:  "system.globex",
		},
		users: map[string]bool{exAlice: false, exBob: false, exCarol: false, exDan: false, exEve: true},
		memberships: []explainMembership{
			{exAlice, exSalesRole, "sales-editor", exSales, "system.acme.sales", ""},
			{exBob, exAcmeRole, "acme-editor", exAcme, "system.acme", ""},
			{exCarol, exSupportRole, "support-editor", exSupport, "system.acme.support", ""},
			{exDan, exGlobexRole, "globex-editor", exGlobex, "system.globex", ""},
			{exEve, exSalesRole, "sales-editor", exSales, "system.acme.sales", ""},
		},
		groupColumns: map[string]bool{"invoices": true, "memberships": true, "notes": false},
	}
}

func explainEngine(t *testing.T, db *explainFakeDB) *permissions.Engine {
	t.Helper()
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		var out []permissions.Rule
		for _, r := range db.rules {
			if r.resource != q.ResourceType || r.action != q.Action {
				continue
			}
			if !db.holdsRole(q.UserID, r.roleID) {
				continue
			}
			if !fakeSQLReaches(r.groupPath, q.TargetPath) {
				continue
			}
			cond := json.RawMessage(nil)
			if r.conditions != "" {
				cond = json.RawMessage(r.conditions)
			}
			out = append(out, permissions.Rule{
				Effect:     permissions.Effect(r.effect),
				Conditions: cond,
				Depth:      strings.Count(r.groupPath, ".") + 1,
			})
		}
		return out, nil
	})
}

func explainHandler(t *testing.T, db *explainFakeDB) http.Handler {
	t.Helper()
	x := &accessExplain{
		db:  db,
		eng: explainEngine(t, db),
		schema: ir.Schema{Tables: map[string]ir.TableDef{
			"Invoices": {Name: "Invoices", Directives: ir.TableDirectives{Scoped: true}},
			"Notes":    {Name: "Notes"},
		}},
		groupSetFor: func(_ context.Context, u auth.User) (engine.GroupSet, error) {
			var visible []string
			for gid, path := range db.groups {
				for _, m := range db.memberships {
					if m.userID == u.ID && (path == m.groupPath || strings.HasPrefix(path, m.groupPath+".")) {
						visible = append(visible, gid)
						break
					}
				}
			}
			return engine.GroupSet{Direct: []string{}, Visible: visible, Ancestors: []string{}}, nil
		},
	}
	return accessExplainHandler(x)
}

func explainPost(t *testing.T, h http.Handler, caller, body string) (*httptest.ResponseRecorder, explainResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/access/explain", strings.NewReader(body))
	req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: caller, Kind: "human"}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var resp explainResponse
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v body=%s", err, w.Body.String())
		}
	}
	return w, resp
}

func TestAccessExplain_SelfAsks(t *testing.T) {
	db := explainFixture()
	db.rules = append(db.rules, explainRuleRow{exSalesRole, "sales-editor", exSales, "system.acme.sales", "invoices", "read", "allow", ""})
	w, resp := explainPost(t, explainHandler(t, db), exAlice,
		`{"user_id":"`+exAlice+`","resource":"Invoices","action":"READ","group_id":"`+exSales+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if resp.Verdict != "yes" || resp.Reason != "allowed" {
		t.Fatalf("verdict/reason = %s/%s", resp.Verdict, resp.Reason)
	}
	if resp.AnchoredAt != "" {
		t.Errorf("anchored_at = %q, want empty for read", resp.AnchoredAt)
	}
	if len(resp.Roles) != 1 || resp.Roles[0].RoleName != "sales-editor" || !resp.Roles[0].Reaches {
		t.Errorf("roles = %+v", resp.Roles)
	}
	if len(resp.Rules) != 1 || resp.Rules[0].Effect != "allow" || resp.Rules[0].Conditional {
		t.Errorf("rules = %+v", resp.Rules)
	}
	if !resp.Rows.Scoped || !resp.Rows.Visible || resp.Rows.ThroughRole != "sales-editor" {
		t.Errorf("rows = %+v", resp.Rows)
	}
}

func TestAccessExplain_AgreesWithAuthorize(t *testing.T) {
	cases := []struct {
		name     string
		user     string
		resource string
		action   string
		group    string
		rules    []explainRuleRow
	}{
		{"allow in the group", exAlice, "invoices", "read", exSales,
			[]explainRuleRow{{exSalesRole, "sales-editor", exSales, "system.acme.sales", "invoices", "read", "allow", ""}}},
		{"allow in an ancestor", exBob, "invoices", "read", exSales,
			[]explainRuleRow{{exAcmeRole, "acme-editor", exAcme, "system.acme", "invoices", "read", "allow", ""}}},
		{"allow in a sibling, anchored", exCarol, "memberships", "write", exSales,
			[]explainRuleRow{{exSupportRole, "support-editor", exSupport, "system.acme.support", "memberships", "write", "allow", ""}}},
		{"deny in another group, unanchored", exDan, "invoices", "read", exSales,
			[]explainRuleRow{{exGlobexRole, "globex-editor", exGlobex, "system.globex", "invoices", "read", "deny", ""}}},
		{"no rule", exAlice, "invoices", "read", exSales, nil},
		{"root-group grant", exAlice, "invoices", "read", exSales,
			[]explainRuleRow{{exRootRole, "root", exSystem, "system", "invoices", "read", "allow", ""}}},
		{"write to memberships", exAlice, "memberships", "write", exSales,
			[]explainRuleRow{{exSalesRole, "sales-editor", exSales, "system.acme.sales", "memberships", "write", "allow", ""}}},
		{"write to an ordinary table", exAlice, "invoices", "write", exSales,
			[]explainRuleRow{{exSalesRole, "sales-editor", exSales, "system.acme.sales", "invoices", "write", "allow", ""}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := explainFixture()
			// Root-group case: give Alice the root role too.
			if tc.name == "root-group grant" {
				db.memberships = append(db.memberships, explainMembership{exAlice, exRootRole, "root", exSystem, "system", ""})
			}
			db.rules = append(db.rules, tc.rules...)
			eng := explainEngine(t, db)
			w, resp := explainPost(t, explainHandler(t, db), tc.user,
				`{"user_id":"`+tc.user+`","resource":"`+tc.resource+`","action":"`+tc.action+`","group_id":"`+tc.group+`"}`)
			if w.Code != http.StatusOK {
				t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
			}
			allowed, err := eng.Authorize(context.Background(), permissions.Request{
				UserID: tc.user, ResourceType: tc.resource, Action: tc.action, TargetPath: resp.AnchoredAt,
			})
			if err != nil {
				t.Fatal(err)
			}
			if (resp.Verdict == "yes") != allowed {
				t.Errorf("verdict %s (reason %s, anchored %q) disagrees with Authorize=%v", resp.Verdict, resp.Reason, resp.AnchoredAt, allowed)
			}
		})
	}
}

func TestAccessExplain_EachReason(t *testing.T) {
	db := explainFixture()
	db.rules = []explainRuleRow{
		{exSalesRole, "sales-editor", exSales, "system.acme.sales", "invoices", "read", "allow", ""},
		{exSalesRole, "sales-editor", exSales, "system.acme.sales", "notes", "read", "deny", ""},
		{exSalesRole, "sales-editor", exSales, "system.acme.sales", "notes", "write", "allow", `{"op":"eq","attr":"user.id","value":"x"}`},
		{exGlobexRole, "globex-editor", exGlobex, "system.globex", "invoices", "read", "allow", ""},
		{exSalesRole, "sales-editor", exSales, "system.acme.sales", "notes", "delete", "allow", `{"op":"eq","attr":"user.id","value":"x"}`},
		{exSalesRole, "sales-editor", exSales, "system.acme.sales", "notes", "delete", "deny", `{"op":"eq","attr":"user.id","value":"x"}`},
		{exSalesRole, "sales-editor", exSales, "system.acme.sales", "invoices", "write", "allow", ""},
	}
	cases := []struct {
		name                          string
		user, resource, action, group string
		verdict, reason               string
	}{
		{"allowed", exAlice, "invoices", "read", exSales, "yes", "allowed"},
		{"deny_rule", exAlice, "notes", "read", exSales, "no", "deny_rule"},
		{"depends_on_row conditional-only allow", exAlice, "notes", "write", exSales, "depends", "depends_on_row"},
		{"no_rule", exAlice, "notes", "subscribe", exSales, "no", "no_rule"},
		{"rows_out_of_reach", exDan, "invoices", "read", exSales, "no", "rows_out_of_reach"},
		{"depends_on_row conditional deny", exAlice, "notes", "delete", exSales, "depends", "depends_on_row"},
		{"account_disabled", exEve, "invoices", "write", exSales, "no", "account_disabled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, resp := explainPost(t, explainHandler(t, db), tc.user,
				`{"user_id":"`+tc.user+`","resource":"`+tc.resource+`","action":"`+tc.action+`","group_id":"`+tc.group+`"}`)
			if w.Code != http.StatusOK {
				t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
			}
			if resp.Verdict != tc.verdict || resp.Reason != tc.reason {
				t.Errorf("got %s/%s, want %s/%s", resp.Verdict, resp.Reason, tc.verdict, tc.reason)
			}
		})
	}
}

// TestReachPredicatesAgree guards the two encodings of the resolver's
// reach rule: explainReaches (handler, for roles[].reaches) and
// fakeSQLReaches (the fake's copy of resolvePermissionsSQL's @> filter).
// The fake deliberately does not call explainReaches, so this is the
// one place the two are compared.
func TestReachPredicatesAgree(t *testing.T) {
	paths := []string{"system", "system.acme", "system.acme.sales", "system.acme.support", "system.globex", "system.acme.sales.team"}
	for _, groupPath := range paths {
		for _, target := range append([]string{""}, paths...) {
			if got, want := explainReaches(groupPath, target), fakeSQLReaches(groupPath, target); got != want {
				t.Errorf("group %q target %q: explainReaches=%v fakeSQLReaches=%v", groupPath, target, got, want)
			}
		}
	}
}

func TestAccessExplain_ReachesSibling(t *testing.T) {
	db := explainFixture()
	db.rules = append(db.rules, explainRuleRow{exSupportRole, "support-editor", exSupport, "system.acme.support", "memberships", "write", "allow", ""})
	_, resp := explainPost(t, explainHandler(t, db), exCarol,
		`{"user_id":"`+exCarol+`","resource":"memberships","action":"write","group_id":"`+exSales+`"}`)
	if resp.AnchoredAt != "system.acme.sales" {
		t.Fatalf("anchored_at = %q", resp.AnchoredAt)
	}
	if len(resp.Roles) != 1 || resp.Roles[0].Reaches {
		t.Errorf("roles = %+v, want reaches=false for support membership", resp.Roles)
	}
	_, resp = explainPost(t, explainHandler(t, db), exCarol,
		`{"user_id":"`+exCarol+`","resource":"invoices","action":"read","group_id":"`+exSales+`"}`)
	if len(resp.Roles) != 1 || !resp.Roles[0].Reaches {
		t.Errorf("read roles = %+v, want reaches=true", resp.Roles)
	}
}

func TestAccessExplain_CallerChecks(t *testing.T) {
	db := explainFixture()
	db.memberships = append(db.memberships, explainMembership{exBob, exRootRole, "root", exSystem, "system", ""})
	db.rules = append(db.rules,
		explainRuleRow{exRootRole, "root", exSystem, "system", "memberships", "write", "allow", ""},
		explainRuleRow{exSalesRole, "sales-editor", exSales, "system.acme.sales", "invoices", "read", "allow", ""},
	)
	body := `{"user_id":"` + exAlice + `","resource":"invoices","action":"read","group_id":"` + exSales + `"}`
	// Stranger: not the user, no memberships/write at the group.
	w, _ := explainPost(t, explainHandler(t, db), exDan, body)
	if w.Code != http.StatusForbidden {
		t.Fatalf("stranger code = %d body = %s", w.Code, w.Body.String())
	}
	// Manager: holds write on memberships at the root, which reaches.
	w, _ = explainPost(t, explainHandler(t, db), exBob, body)
	if w.Code != http.StatusOK {
		t.Fatalf("manager code = %d body = %s", w.Code, w.Body.String())
	}
}

func TestAccessExplain_UnknownGroupAndAction(t *testing.T) {
	db := explainFixture()
	w, _ := explainPost(t, explainHandler(t, db), exAlice,
		`{"user_id":"`+exAlice+`","resource":"invoices","action":"read","group_id":"99999999-9999-9999-9999-999999999999"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown group code = %d", w.Code)
	}
	w, _ = explainPost(t, explainHandler(t, db), exAlice,
		`{"user_id":"`+exAlice+`","resource":"invoices","action":"frobnicate","group_id":"`+exSales+`"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "read, write, delete") {
		t.Fatalf("unknown action code = %d body = %s", w.Code, w.Body.String())
	}
}

func TestAccessExplain_ScopedOutOfReach(t *testing.T) {
	db := explainFixture()
	db.rules = append(db.rules, explainRuleRow{exGlobexRole, "globex-editor", exGlobex, "system.globex", "invoices", "read", "allow", ""})
	w, resp := explainPost(t, explainHandler(t, db), exDan,
		`{"user_id":"`+exDan+`","resource":"invoices","action":"read","group_id":"`+exSales+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", w.Code, w.Body.String())
	}
	if !resp.Rows.Scoped || resp.Rows.Visible || resp.Verdict != "no" || resp.Reason != "rows_out_of_reach" {
		t.Errorf("rows = %+v verdict = %s/%s", resp.Rows, resp.Verdict, resp.Reason)
	}
}

func TestAccessExplain_UnscopedRows(t *testing.T) {
	db := explainFixture()
	_, resp := explainPost(t, explainHandler(t, db), exAlice,
		`{"user_id":"`+exAlice+`","resource":"notes","action":"read","group_id":"`+exSales+`"}`)
	if resp.Rows.Scoped || !resp.Rows.Visible || resp.Rows.ThroughRole != "" || resp.Rows.ThroughGroupPath != "" {
		t.Errorf("rows = %+v, want unscoped visible with empty through names", resp.Rows)
	}
}
